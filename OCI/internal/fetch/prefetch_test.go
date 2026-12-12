package fetch

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
)

// manifestBody builds a manifest referencing the given layer digests.
func manifestBody(t *testing.T, layers ...digest.Digest) []byte {
	t.Helper()
	ls := make([]map[string]any, 0, len(layers))
	for _, l := range layers {
		ls = append(ls, map[string]any{"digest": l.String(), "size": 10})
	}
	body, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"config":        map[string]any{"digest": digest.FromBytes([]byte("cfg")).String(), "size": 3},
		"layers":        ls,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return body
}

// waitFor polls until cond holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Resolving a manifest should fetch its layers in the background, so the next
// client to ask finds them on disk.
func TestPrefetchFetchesLayersAfterManifest(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	cfg := config.Default()
	cfg.Prefetch = true
	f.cfg = cfg
	f.ResetPrefetchBudget()

	u := reg.upstreamFor(t)
	layerA := reg.addBlob(bytesRepeat("layer-a", 500))
	layerB := reg.addBlob(bytesRepeat("layer-b", 500))
	body := manifestBody(t, layerA, layerB)
	reg.addManifest("latest", body)

	if _, err := f.Manifest(context.Background(), u, "library/test", "latest"); err != nil {
		t.Fatalf("Manifest: %v", err)
	}

	waitFor(t, "both layers to be prefetched", func() bool {
		return st.HasBlob(layerA) && st.HasBlob(layerB)
	})
}

// The background fetch must not be attempted through the request path, so a
// prefetch failure can never surface as a pull failure.
func TestPrefetchFailureDoesNotBreakResolution(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	cfg := config.Default()
	cfg.Prefetch = true
	f.cfg = cfg
	f.ResetPrefetchBudget()

	u := reg.upstreamFor(t)
	// The manifest names a blob the upstream does not have.
	missing := digest.FromBytes([]byte("missing layer"))
	reg.addManifest("latest", manifestBody(t, missing))

	res, err := f.Manifest(context.Background(), u, "library/test", "latest")
	if err != nil {
		t.Fatalf("Manifest should succeed even though a layer cannot be prefetched: %v", err)
	}
	if res.Digest.String() == "" {
		t.Error("no digest resolved")
	}
	_ = st
}

// With prefetch disabled, resolution must not start background downloads.
func TestPrefetchDisabled(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	cfg := config.Default()
	cfg.Prefetch = false
	f.cfg = cfg
	f.ResetPrefetchBudget()

	u := reg.upstreamFor(t)
	layer := reg.addBlob(bytesRepeat("layer", 500))
	reg.addManifest("latest", manifestBody(t, layer))

	if _, err := f.Manifest(context.Background(), u, "library/test", "latest"); err != nil {
		t.Fatalf("Manifest: %v", err)
	}

	// Give any background work a chance to appear, then confirm none did.
	time.Sleep(150 * time.Millisecond)
	if st.HasBlob(layer) {
		t.Error("a layer was fetched even though prefetch is disabled")
	}
}

// An index names manifests, not layers. Prefetching those would fetch metadata
// instead of the content a pull needs.
func TestPrefetchFollowsIndexToPlatformManifest(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	cfg := config.Default()
	cfg.Prefetch = true
	f.cfg = cfg
	f.ResetPrefetchBudget()

	u := reg.upstreamFor(t)

	// A per-platform manifest and the layer it names.
	layer := reg.addBlob(bytesRepeat("amd64-layer", 500))
	platform := manifestBody(t, layer)
	platformDigest := reg.addManifest(digest.FromBytes(platform).String(), platform)
	if err := st.PutManifestVerified(platformDigest, "application/vnd.oci.image.manifest.v1+json", platform); err != nil {
		t.Fatalf("store platform manifest: %v", err)
	}

	// An index naming that manifest.
	index := fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"digest":%q,"mediaType":"application/vnd.oci.image.manifest.v1+json"}]}`, platformDigest)
	reg.addManifest("latest", []byte(index))

	if _, err := f.Manifest(context.Background(), u, "library/test", "latest"); err != nil {
		t.Fatalf("Manifest: %v", err)
	}

	waitFor(t, "the platform layer to be prefetched", func() bool {
		return st.HasBlob(layer)
	})
}

// The prefetch budget bounds background work so a fifty-layer image cannot
// kick off fifty downloads nobody asked for.
func TestPrefetchBudgetIsBounded(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	cfg := config.Default()
	cfg.Prefetch = true
	cfg.PrefetchMax = 2
	f.cfg = cfg
	f.ResetPrefetchBudget()

	u := reg.upstreamFor(t)

	// The config blob is a prefetch target too, so register it; otherwise it
	// burns a budget slot on a 404 and the accounting gets confusing.
	configDigest := digest.FromBytes([]byte("cfg"))
	reg.addBlob([]byte("cfg"))

	layers := make([]digest.Digest, 0, 6)
	for i := 0; i < 6; i++ {
		layers = append(layers, reg.addBlob(bytesRepeat(fmt.Sprintf("layer-%d", i), 200)))
	}
	reg.addManifest("latest", manifestBody(t, layers...))

	if _, err := f.Manifest(context.Background(), u, "library/test", "latest"); err != nil {
		t.Fatalf("Manifest: %v", err)
	}

	// The budget is 2: the config plus the first layer.
	waitFor(t, "the budgeted prefetches to land", func() bool {
		return st.HasBlob(configDigest) && st.HasBlob(layers[0])
	})

	// Give any excess time to appear; there should be none.
	time.Sleep(300 * time.Millisecond)
	n := 0
	st.WalkBlobs(func(digest.Digest, int64) error { n++; return nil })
	if n > 2 {
		t.Errorf("prefetched %d blobs, want at most 2", n)
	}
	if !st.HasBlob(layers[0]) {
		t.Error("the first layer was not prefetched")
	}
}

// A confirmed absence upstream should be remembered so repeated attempts do not
// each cost a round trip.
func TestNegativeCacheAbsorbsRepeatedMisses(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	d := digest.FromBytes([]byte("never existed"))

	before := reg.blobRequests.Load()
	for i := 0; i < 5; i++ {
		if err := f.EnsureBlob(context.Background(), u, "library/test", d); err == nil {
			t.Fatal("EnsureBlob succeeded for a blob that does not exist")
		}
	}
	// One real lookup; the rest answered from the negative cache.
	if got := reg.blobRequests.Load() - before; got != 1 {
		t.Errorf("upstream requests = %d, want 1 (negative cache did not absorb the repeats)", got)
	}
}

// Content appears upstream all the time, so the negative window must expire.
func TestNegativeCacheExpires(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	cfg := config.Default()
	cfg.NegativeTTL = 50 * time.Millisecond
	f.cfg = cfg

	u := reg.upstreamFor(t)
	d := digest.FromBytes([]byte("late arrival"))

	if err := f.EnsureBlob(context.Background(), u, "library/test", d); err == nil {
		t.Fatal("expected a miss before the blob exists")
	}

	// The blob shows up upstream shortly afterwards.
	reg.addBlob([]byte("late arrival"))

	// Still negative, so still a miss.
	if err := f.EnsureBlob(context.Background(), u, "library/test", d); err == nil {
		t.Error("negative entry should have masked the newly available blob")
	}

	// After the window it is found.
	time.Sleep(80 * time.Millisecond)
	if err := f.EnsureBlob(context.Background(), u, "library/test", d); err != nil {
		t.Errorf("blob was not picked up after the negative window expired: %v", err)
	}
}

// Once the object exists locally, no negative entry should linger to mask it.
func TestNegativeCacheClearedOnHit(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	content := []byte("content")
	d := reg.addBlob(content)

	// A negative entry for a digest we already hold locally. The blob must be
	// in the local store for this to be meaningful: addBlob only populates the
	// fake upstream.
	f.MarkNegative(u, "library/test", d)
	storeBlob(t, st, content)

	if err := f.EnsureBlob(context.Background(), u, "library/test", d); err != nil {
		t.Fatalf("a stored blob was masked by a negative entry: %v", err)
	}
	if f.IsNegative(u, "library/test", d) {
		t.Error("negative entry survived a successful hit")
	}
}

// storeBlob writes content into the local store.
func storeBlob(t *testing.T, st *store.Store, content []byte) {
	t.Helper()
	d := digest.FromBytes(content)
	w, err := st.CreateBlob(d, 0)
	if err != nil {
		t.Fatalf("CreateBlob: %v", err)
	}
	defer w.Close()
	if _, err := w.Write(content); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := w.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func bytesRepeat(s string, n int) []byte {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return out
}
