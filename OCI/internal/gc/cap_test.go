package gc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
)

// capCollector builds a collector with a size cap and no age floor, so the
// size-enforcement path can be tested without waiting out a TTL.
func capCollector(t *testing.T, st *store.Store, maxSize int64) *Collector {
	t.Helper()
	cfg := config.Default()
	cfg.Store.MaxSize = config.Size(maxSize)
	cfg.Store.UnreferencedTTL = time.Nanosecond
	return New(st, cfg, nil)
}

// putSizedBlob stores content of a given size and returns its digest.
func putSizedBlob(t *testing.T, st *store.Store, size int, tag string) digest.Digest {
	t.Helper()
	content := bytes.Repeat([]byte(tag), size/len(tag)+1)[:size]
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

// The point of a size cap on a small disk: when the store is over the limit,
// unreferenced blobs must go until it fits.
func TestSizeCapEvictsUntilFits(t *testing.T) {
	st := newTestStore(t)

	var digests []digest.Digest
	for i := 0; i < 10; i++ {
		digests = append(digests, putSizedBlob(t, st, 1000, fmt.Sprintf("blob-%d", i)))
	}
	total := int64(10 * 1000)

	// Set the cap below current usage.
	c := capCollector(t, st, total/2)
	res := mustCollect(t, c)

	if res.OverSizeAfter > int64(c.cfg.Store.MaxSize) {
		t.Errorf("store still over cap: %d > %d", res.OverSizeAfter, int64(c.cfg.Store.MaxSize))
	}
	if res.BlobsRemoved == 0 {
		t.Error("nothing was evicted despite being over the cap")
	}

	// Verify against the filesystem rather than only the reported numbers.
	usage, err := st.DiskUsage()
	if err != nil {
		t.Fatalf("DiskUsage: %v", err)
	}
	if usage > total/2 {
		t.Errorf("actual usage %d exceeds cap %d", usage, total/2)
	}
}

// Least-recently-used first: the cold blob must go, the hot one must stay.
// Without access tracking, eviction order is arbitrary and a popular image can
// lose the layers that everyone is pulling.
func TestSizeCapEvictsLeastRecentlyUsed(t *testing.T) {
	st := newTestStore(t)

	cold := putSizedBlob(t, st, 1000, "cold")
	hot := putSizedBlob(t, st, 1000, "hot")

	// The hot blob was served; the cold one never was.
	st.RecordAccess(hot, 1000)
	time.Sleep(2 * time.Millisecond)
	st.RecordAccess(hot, 1000)

	c := capCollector(t, st, 1000)
	mustCollect(t, c)

	if st.HasBlob(cold) {
		t.Error("the never-served blob was kept")
	}
	if !st.HasBlob(hot) {
		t.Error("the recently-served blob was evicted")
	}
}

// A blob that is both over the cap and recently used should outlive one that is
// over the cap and never used.
func TestAccessOrderBeatsWriteOrder(t *testing.T) {
	st := newTestStore(t)

	old := putSizedBlob(t, st, 1000, "old")
	recent := putSizedBlob(t, st, 1000, "recent")

	// "old" was written first, so file mtime would favour evicting it.
	// Only the recorded access time distinguishes them.
	time.Sleep(2 * time.Millisecond)
	st.RecordAccess(recent, 1000)

	c := capCollector(t, st, 1000)
	mustCollect(t, c)

	if st.HasBlob(old) {
		t.Error("the older blob survived while the more recently used one was evicted")
	}
	if !st.HasBlob(recent) {
		t.Error("the recently used blob was evicted")
	}
}

// The cap must never touch content a manifest references, however far over the
// limit the store is. Filling a disk is bad; breaking pulls is worse.
func TestSizeCapNeverEvictsReferencedBlobs(t *testing.T) {
	st := newTestStore(t)

	live := putSizedBlob(t, st, 2000, "live")
	for i := 0; i < 5; i++ {
		putSizedBlob(t, st, 1000, fmt.Sprintf("dead-%d", i))
	}
	putManifest(t, st, live)

	// A cap far below the real size: everything collectable must go.
	c := capCollector(t, st, 1)
	res := mustCollect(t, c)

	if !st.HasBlob(live) {
		t.Fatal("evicted a blob referenced by a manifest")
	}
	if res.BlobsRemoved != 5 {
		t.Errorf("evicted %d blobs, want 5 (the unreferenced ones)", res.BlobsRemoved)
	}
	// Still over the cap, because the referenced blob is bigger than it. That is
	// the correct outcome: it is the operator's problem to fix, not ours to fix
	// by breaking pulls.
	if res.OverSizeAfter <= int64(c.cfg.Store.MaxSize) {
		t.Log("store fit under the cap after eviction")
	}
}

// A blob being streamed right now is not collectable at any pressure.
func TestSizeCapNeverEvictsInFlightBlob(t *testing.T) {
	st := newTestStore(t)
	inFlight := putSizedBlob(t, st, 2000, "inflight")
	for i := 0; i < 5; i++ {
		putSizedBlob(t, st, 1000, fmt.Sprintf("spare-%d", i))
	}

	// A client holds it open.
	release := st.Acquire(inFlight)

	c := capCollector(t, st, 1)
	mustCollect(t, c)

	if !st.HasBlob(inFlight) {
		t.Error("evicted a blob that was being streamed to a client")
	}

	// Once released, it is collectable like anything else.
	release()
	mustCollect(t, c)
	if st.HasBlob(inFlight) {
		t.Error("blob survived after its reader finished")
	}
}

// With no cap configured, nothing is evicted for size reasons.
func TestNoCapMeansNoSizeEviction(t *testing.T) {
	st := newTestStore(t)
	for i := 0; i < 5; i++ {
		putSizedBlob(t, st, 1000, fmt.Sprintf("blob-%d", i))
	}

	cfg := config.Default()
	cfg.Store.MaxSize = 0
	cfg.Store.UnreferencedTTL = time.Nanosecond
	c := New(st, cfg, nil)

	res := mustCollect(t, c)
	if res.OverSizeAfter != 5000 {
		t.Errorf("usage = %d, want 5000 (nothing should be evicted without a cap)", res.OverSizeAfter)
	}
}

// Access times must survive a restart, or eviction order resets and the server
// evicts randomly until it has rebuilt the picture.
func TestAccessPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	blob := putSizedBlob(t, st, 1000, "persisted")
	st.RecordAccess(blob, 1000)

	if err := st.SaveAccess(); err != nil {
		t.Fatalf("SaveAccess: %v", err)
	}

	st2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, ok := st2.LastAccess(blob); !ok {
		t.Error("access time did not survive a restart")
	}
}

// A corrupt access table must not stop the server from starting.
func TestCorruptAccessTableIsRecoverable(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir)
	blob := putSizedBlob(t, st, 1000, "x")
	st.RecordAccess(blob, 1000)
	st.SaveAccess()

	if err := os.WriteFile(filepath.Join(dir, "access.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("corrupt: %v", err)
	}

	st2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("Open with corrupt access table: %v", err)
	}
	if _, ok := st2.LastAccess(blob); ok {
		t.Error("expected a cold table after corruption, not partial data")
	}
}

func TestUsageBreakdown(t *testing.T) {
	st := newTestStore(t)
	putSizedBlob(t, st, 2000, "blob")
	body := []byte(`{"schemaVersion":2}`)
	st.PutManifestVerified(digest.FromBytes(body), "application/json", body)

	blobs, manifests, err := st.UsageBreakdown()
	if err != nil {
		t.Fatalf("UsageBreakdown: %v", err)
	}
	if blobs != 2000 {
		t.Errorf("blobs = %d, want 2000", blobs)
	}
	if manifests < int64(len(body)) {
		t.Errorf("manifests = %d, want at least %d", manifests, len(body))
	}
}

var _ = context.Background
