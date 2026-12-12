package gc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(st.Flush)
	return st
}

// mustCollect runs one collection pass and fails the test on error.
func mustCollect(t *testing.T, c *Collector) Result {
	t.Helper()
	res, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return res
}

// putBlob stores content and returns its digest.
func putBlob(t *testing.T, st *store.Store, content []byte) digest.Digest {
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
	return d
}

// putManifest stores an image manifest referencing the given blobs.
func putManifest(t *testing.T, st *store.Store, configDigest digest.Digest, layers ...digest.Digest) digest.Digest {
	t.Helper()
	desc := func(d digest.Digest) map[string]any {
		return map[string]any{"digest": d.String(), "mediaType": "application/vnd.oci.image.layer.v1.tar+gzip"}
	}
	ls := make([]map[string]any, 0, len(layers))
	for _, l := range layers {
		ls = append(ls, desc(l))
	}
	body, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        desc(configDigest),
		"layers":        ls,
	})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	d := digest.FromBytes(body)
	if err := st.PutManifestVerified(d, "application/vnd.oci.image.manifest.v1+json", body); err != nil {
		t.Fatalf("PutManifestVerified: %v", err)
	}
	return d
}

// testCollector builds a collector with a zero age floor, so tests exercise the
// reachability rules without waiting days.
func testCollector(t *testing.T, st *store.Store) *Collector {
	t.Helper()
	cfg := config.Default()
	// A nanosecond is "no age floor" in practice: any measurable gap between
	// two passes exceeds it. Zero cannot be used because it is indistinguishable
	// from unset, which falls back to the seven-day default.
	cfg.Store.UnreferencedTTL = time.Nanosecond
	return New(st, cfg, nil)
}

// A blob referenced by a stored manifest must never be collected, even with
// the age floor at zero. This is the whole point.
func TestReferencedBlobsAreNeverCollected(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)

	cfgBlob := putBlob(t, st, []byte("config"))
	layer := putBlob(t, st, []byte("layer"))
	putManifest(t, st, cfgBlob, layer)

	// Two passes: the first primes the age clock, the second does the work.
	mustCollect(t, c)
	res := mustCollect(t, c)

	if res.BlobsRemoved != 0 {
		t.Errorf("removed %d blobs that a manifest still references", res.BlobsRemoved)
	}
	if !st.HasBlob(cfgBlob) || !st.HasBlob(layer) {
		t.Error("a referenced blob was deleted")
	}
}

// The bug this package exists to prevent: a blob being streamed to a client is
// deleted mid-pull, and the pull fails with "manifest blob unknown".
func TestInFlightBlobIsNeverCollected(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)

	// An orphaned blob: nothing references it, so it is a candidate.
	orphan := putBlob(t, st, []byte("someone is streaming this"))

	// A client opens it and holds a reference for the duration of its read.
	release := st.Acquire(orphan)

	mustCollect(t, c)
	res := mustCollect(t, c)

	if !st.HasBlob(orphan) {
		t.Fatal("deleted a blob that was being streamed to a client")
	}
	if res.Skipped == 0 {
		t.Error("in-use blob was not reported as skipped")
	}

	// Once the reader is done and the age floor passes, it becomes collectable.
	release()
	res = mustCollect(t, c)
	if st.HasBlob(orphan) {
		t.Error("orphan not collected after its reader finished")
	}
	if res.BlobsRemoved != 1 {
		t.Errorf("BlobsRemoved = %d, want 1", res.BlobsRemoved)
	}
}

// A blob that no manifest names is reclaimable once it is old enough.
func TestUnreferencedBlobIsCollected(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)

	live := putBlob(t, st, []byte("referenced"))
	orphan := putBlob(t, st, []byte("not referenced by anything"))
	putManifest(t, st, live)

	mustCollect(t, c)
	mustCollect(t, c)

	if !st.HasBlob(live) {
		t.Error("referenced blob was collected")
	}
	if st.HasBlob(orphan) {
		t.Error("orphan blob was not collected")
	}
}

// The config blob is a reference like any other; forgetting it would delete the
// image configuration and break every pull of that image.
func TestConfigBlobIsMarked(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)

	cfgBlob := putBlob(t, st, []byte("image config json"))
	layer := putBlob(t, st, []byte("layer tarball"))
	putManifest(t, st, cfgBlob, layer)

	mustCollect(t, c)
	mustCollect(t, c)

	if !st.HasBlob(cfgBlob) {
		t.Error("config blob was collected despite being referenced")
	}
}

// An index references per-platform manifests, which reference blobs. All of it
// must be marked, or the layers under a multi-arch image would be collected.
func TestIndexReferencesAreMarkedTransitively(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)

	cfgBlob := putBlob(t, st, []byte("amd64 config"))
	amdLayer := putBlob(t, st, []byte("amd64 layer"))
	amdManifest := putManifest(t, st, cfgBlob, amdLayer)

	armCfg := putBlob(t, st, []byte("arm64 config"))
	armLayer := putBlob(t, st, []byte("arm64 layer"))
	armManifest := putManifest(t, st, armCfg, armLayer)

	index := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{
			{"digest": amdManifest.String(), "mediaType": "application/vnd.oci.image.manifest.v1+json"},
			{"digest": armManifest.String(), "mediaType": "application/vnd.oci.image.manifest.v1+json"},
		},
	}
	body, _ := json.Marshal(index)
	indexDigest := digest.FromBytes(body)
	st.PutManifestVerified(indexDigest, "application/vnd.oci.image.index.v1+json", body)

	mustCollect(t, c)
	res := mustCollect(t, c)

	if res.BlobsRemoved != 0 {
		t.Errorf("collected %d blobs from a live multi-arch image", res.BlobsRemoved)
	}
	for _, d := range []digest.Digest{cfgBlob, amdLayer, armCfg, armLayer} {
		if !st.HasBlob(d) {
			t.Errorf("blob %s was collected despite being reachable from the index", d)
		}
	}
}

// With the age floor in place, a freshly orphaned blob survives the first pass.
// This is the window in which a pull may have resolved a manifest that has not
// been stored yet.
func TestAgeFloorProtectsRecentlyUnreferenced(t *testing.T) {
	st := newTestStore(t)
	cfg := config.Default()
	cfg.Store.UnreferencedTTL = time.Hour
	c := New(st, cfg, nil)

	orphan := putBlob(t, st, []byte("just became orphaned"))

	for i := 0; i < 3; i++ {
		mustCollect(t, c)
	}
	if !st.HasBlob(orphan) {
		t.Error("a recently orphaned blob was collected despite the age floor")
	}

	// Backdate it past the floor.
	c.Backdate(orphan, 2*time.Hour)
	mustCollect(t, c)
	if st.HasBlob(orphan) {
		t.Error("blob older than the age floor was not collected")
	}
}

// Deleting a manifest should make its blobs collectable, which is how deleting
// an image actually reclaims space.
func TestDeletedManifestReleasesBlobs(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)

	cfgBlob := putBlob(t, st, []byte("config"))
	layer := putBlob(t, st, []byte("layer"))
	m := putManifest(t, st, cfgBlob, layer)

	mustCollect(t, c)
	if !st.HasBlob(layer) {
		t.Fatal("layer missing while the manifest still references it")
	}

	if err := st.DeleteManifest(m); err != nil {
		t.Fatalf("DeleteManifest: %v", err)
	}
	mustCollect(t, c)

	if st.HasBlob(layer) {
		t.Error("layer survived the deletion of its manifest")
	}
	if st.HasBlob(cfgBlob) {
		t.Error("config blob survived the deletion of its manifest")
	}
}

func TestCollectOnEmptyStore(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)
	res := mustCollect(t, c)
	if res.Scanned != 0 || res.BlobsRemoved != 0 {
		t.Errorf("unexpected result on an empty store: %+v", res)
	}
}

func TestManifestRefParsing(t *testing.T) {
	// digests must be full-length: the parser rejects anything else, which is
	// the correct behaviour and is asserted separately below.
	d1 := "sha256:" + strings.Repeat("a", 64)
	d2 := "sha256:" + strings.Repeat("b", 64)
	d3 := "sha256:" + strings.Repeat("c", 64)

	tests := []struct {
		name string
		body string
		want int
	}{
		{
			name: "image manifest config plus layers",
			body: fmt.Sprintf(`{"config":{"digest":%q},"layers":[{"digest":%q},{"digest":%q}]}`, d1, d2, d3),
			want: 3,
		},
		{
			name: "index with per-platform manifests",
			body: fmt.Sprintf(`{"manifests":[{"digest":%q},{"digest":%q}]}`, d1, d2),
			want: 2,
		},
		{
			name: "manifest with no references",
			body: `{"schemaVersion":2}`,
			want: 0,
		},
		{
			name: "malformed digests are skipped",
			body: fmt.Sprintf(`{"layers":[{"digest":"not-a-digest"},{"digest":%q}]}`, d1),
			want: 1,
		},
		{
			name: "truncated digests are skipped",
			body: `{"layers":[{"digest":"sha256:abcd"}]}`,
			want: 0,
		},
		{
			name: "invalid json yields nothing",
			body: `{not json`,
			want: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := manifestRefs([]byte(tc.body))
			if len(got) != tc.want {
				t.Errorf("manifestRefs found %d references, want %d: %v", len(got), tc.want, got)
			}
		})
	}
}

// Many blobs under one manifest: the mark pass must find all of them, not just
// the first few, or a large image would slowly lose layers.
func TestLargeManifestAllReferencesMarked(t *testing.T) {
	st := newTestStore(t)
	c := testCollector(t, st)

	cfgBlob := putBlob(t, st, []byte("config"))
	digests := make([]digest.Digest, 0, 40)
	for i := 0; i < 40; i++ {
		digests = append(digests, putBlob(t, st, bytes.Repeat([]byte{byte(i)}, 100)))
	}
	putManifest(t, st, cfgBlob, digests...)

	mustCollect(t, c)
	res := mustCollect(t, c)
	if res.BlobsRemoved != 0 {
		t.Errorf("collected %d of 41 referenced blobs", res.BlobsRemoved)
	}
}

func TestUnreadableManifestAbortsCollection(t *testing.T) {
	st := newTestStore(t)
	configBlob := putBlob(t, st, []byte("config"))
	layer := putBlob(t, st, []byte("referenced layer"))
	manifest := putManifest(t, st, configBlob, layer)
	unreferenced := putBlob(t, st, bytes.Repeat([]byte("unreferenced"), 20))

	manifestType := filepath.Join(st.Root(), "manifests", "sha256", manifest.Hex()[:2], manifest.Hex()+".type")
	if err := os.Remove(manifestType); err != nil { t.Fatalf("remove manifest sidecar: %v", err) }

	cfg := config.Default()
	cfg.Store.MaxSize = 1
	cfg.Store.UnreferencedTTL = time.Nanosecond
	collector := New(st, cfg, nil)
	if _, err := collector.Collect(context.Background()); err == nil { t.Fatal("Collect succeeded despite an unreadable manifest") }
	if !st.HasBlob(layer) || !st.HasBlob(configBlob) { t.Fatal("GC deleted content possibly referenced by unreadable manifest") }
	if !st.HasBlob(unreferenced) { t.Fatal("GC evicted unrelated content after failing to establish reachability") }
}
