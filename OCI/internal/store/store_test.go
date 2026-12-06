package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/digest"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

// writeBlob stores data and returns its digest.
func writeBlob(t *testing.T, s *Store, data []byte) digest.Digest {
	t.Helper()
	d := digest.FromBytes(data)
	w, err := s.CreateBlob(d, 0)
	if err != nil {
		t.Fatalf("CreateBlob: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := w.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return d
}

func TestBlobRoundTrip(t *testing.T) {
	s := newTestStore(t)
	data := bytes.Repeat([]byte("layer"), 1000)
	d := writeBlob(t, s, data)

	if !s.HasBlob(d) {
		t.Fatal("HasBlob = false after commit")
	}
	size, err := s.StatBlob(d)
	if err != nil {
		t.Fatalf("StatBlob: %v", err)
	}
	if size != int64(len(data)) {
		t.Errorf("StatBlob size = %d, want %d", size, len(data))
	}

	f, err := s.OpenBlob(d)
	if err != nil {
		t.Fatalf("OpenBlob: %v", err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("blob content mismatch: got %d bytes, want %d", len(got), len(data))
	}
}

// Content must be immutable: a blob present under one digest is never rewritten.
func TestBlobOverwriteIsIdempotent(t *testing.T) {
	s := newTestStore(t)
	data := []byte("original")
	d := writeBlob(t, s, data)

	if d2 := writeBlob(t, s, data); d2 != d {
		t.Fatalf("second write produced different digest %s vs %s", d2, d)
	}
	f, _ := s.OpenBlob(d)
	defer f.Close()
	got, _ := io.ReadAll(f)
	if !bytes.Equal(got, data) {
		t.Errorf("content changed after rewrite")
	}
}

// The central safety property: bytes that do not hash to the requested digest
// must never become visible in the store.
func TestCommitRejectsDigestMismatch(t *testing.T) {
	s := newTestStore(t)
	claimed := digest.FromBytes([]byte("what we asked for"))

	w, err := s.CreateBlob(claimed, 0)
	if err != nil {
		t.Fatalf("CreateBlob: %v", err)
	}
	w.Write([]byte("something else entirely"))

	if _, err := w.Commit(); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Commit error = %v, want ErrDigestMismatch", err)
	}
	if s.HasBlob(claimed) {
		t.Error("blob is visible in store after a mismatched commit")
	}
	assertNoTempFiles(t, s)
}

func TestAbortLeavesNothingBehind(t *testing.T) {
	s := newTestStore(t)
	d := digest.FromBytes([]byte("never committed"))
	w, err := s.CreateBlob(d, 0)
	if err != nil {
		t.Fatalf("CreateBlob: %v", err)
	}
	w.Write([]byte("never committed"))
	w.Abort()

	if s.HasBlob(d) {
		t.Error("blob visible after Abort")
	}
	assertNoTempFiles(t, s)
}

// A deferred Close must clean up when the caller forgets, so an early return
// cannot leak a temp file that eventually fills the disk.
func TestCloseCleansUpUncommittedWrite(t *testing.T) {
	s := newTestStore(t)
	d := digest.FromBytes([]byte("abandoned"))

	func() {
		w, _ := s.CreateBlob(d, 0)
		defer w.Close()
		w.Write([]byte("partial"))
	}()

	assertNoTempFiles(t, s)
}

func TestMaxSizeEnforced(t *testing.T) {
	s := newTestStore(t)
	d := digest.FromBytes([]byte("x"))
	w, err := s.CreateBlob(d, 4)
	if err != nil {
		t.Fatalf("CreateBlob: %v", err)
	}
	defer w.Close()

	if _, err := w.Write([]byte("too much data")); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Write error = %v, want ErrTooLarge", err)
	}
}

func TestStatMissingBlob(t *testing.T) {
	s := newTestStore(t)
	d := digest.FromBytes([]byte("absent"))
	if _, err := s.StatBlob(d); !errors.Is(err, ErrNotFound) {
		t.Errorf("StatBlob error = %v, want ErrNotFound", err)
	}
	if _, err := s.OpenBlob(d); !errors.Is(err, ErrNotFound) {
		t.Errorf("OpenBlob error = %v, want ErrNotFound", err)
	}
}

func TestDeleteBlob(t *testing.T) {
	s := newTestStore(t)
	d := writeBlob(t, s, []byte("bye"))
	if err := s.DeleteBlob(d); err != nil {
		t.Fatalf("DeleteBlob: %v", err)
	}
	if s.HasBlob(d) {
		t.Error("blob still present after delete")
	}
	if err := s.DeleteBlob(d); err != nil {
		t.Errorf("deleting an absent blob should be a no-op, got %v", err)
	}
}

func TestWalkBlobs(t *testing.T) {
	s := newTestStore(t)
	want := map[digest.Digest]bool{}
	for i := 0; i < 5; i++ {
		d := writeBlob(t, s, []byte{byte(i)})
		want[d] = true
	}

	seen := map[digest.Digest]bool{}
	if err := s.WalkBlobs(func(d digest.Digest, size int64) error {
		if !want[d] {
			t.Errorf("WalkBlobs yielded unexpected digest %s", d)
		}
		seen[d] = true
		return nil
	}); err != nil {
		t.Fatalf("WalkBlobs: %v", err)
	}
	if len(seen) != len(want) {
		t.Errorf("WalkBlobs saw %d blobs, want %d", len(seen), len(want))
	}
}

// WalkBlobs must stop and surface the callback's error, so GC can abort cleanly.
func TestWalkBlobsPropagatesError(t *testing.T) {
	s := newTestStore(t)
	writeBlob(t, s, []byte("a"))
	sentinel := errors.New("stop")
	if err := s.WalkBlobs(func(digest.Digest, int64) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Errorf("WalkBlobs error = %v, want %v", err, sentinel)
	}
}

func TestManifestRoundTrip(t *testing.T) {
	s := newTestStore(t)
	body := []byte(`{"schemaVersion":2}`)
	d := digest.FromBytes(body)
	const mt = "application/vnd.oci.image.manifest.v1+json"

	if err := s.PutManifestVerified(d, mt, body); err != nil {
		t.Fatalf("PutManifestVerified: %v", err)
	}
	if !s.HasManifest(d) {
		t.Error("HasManifest = false after put")
	}

	gotType, f, err := s.OpenManifest(d)
	if err != nil {
		t.Fatalf("OpenManifest: %v", err)
	}
	defer f.Close()
	if gotType != mt {
		t.Errorf("media type = %q, want %q", gotType, mt)
	}
	got, _ := io.ReadAll(f)
	if !bytes.Equal(got, body) {
		t.Errorf("manifest body mismatch: %s", got)
	}
}

func TestPutManifestVerifiedRejectsMismatch(t *testing.T) {
	s := newTestStore(t)
	claimed := digest.FromBytes([]byte("expected"))
	if err := s.PutManifestVerified(claimed, "application/json", []byte("different")); !errors.Is(err, ErrDigestMismatch) {
		t.Errorf("error = %v, want ErrDigestMismatch", err)
	}
	if s.HasManifest(claimed) {
		t.Error("manifest visible after mismatched put")
	}
}

func TestDeleteManifest(t *testing.T) {
	s := newTestStore(t)
	body := []byte(`{"a":1}`)
	d := digest.FromBytes(body)
	s.PutManifestVerified(d, "application/json", body)

	if err := s.DeleteManifest(d); err != nil {
		t.Fatalf("DeleteManifest: %v", err)
	}
	if s.HasManifest(d) {
		t.Error("manifest still present after delete")
	}
	if err := s.DeleteManifest(d); err != nil {
		t.Errorf("deleting an absent manifest should be a no-op, got %v", err)
	}
}

// The refcount exists so a collector cannot delete a blob that is currently
// being streamed to a client.
func TestRefsBlockCollection(t *testing.T) {
	s := newTestStore(t)
	d := writeBlob(t, s, []byte("in use"))

	if s.Referenced(d) {
		t.Fatal("blob reported referenced before Acquire")
	}
	release := s.Acquire(d)
	if !s.Referenced(d) {
		t.Fatal("Referenced = false while a ref is held")
	}

	release()
	if s.Referenced(d) {
		t.Error("Referenced = true after release")
	}
	// Release must be idempotent, since callers defer it on every path.
	release()
	release()
	if s.Referenced(d) {
		t.Error("Referenced = true after repeated release")
	}
}

func TestRefsAreCounted(t *testing.T) {
	s := newTestStore(t)
	d := writeBlob(t, s, []byte("shared"))

	a, b := s.Acquire(d), s.Acquire(d)
	a()
	if !s.Referenced(d) {
		t.Error("refcount dropped to zero while a second ref was held")
	}
	b()
	if s.Referenced(d) {
		t.Error("refcount did not reach zero after all releases")
	}
}

func TestConcurrentRefCounting(t *testing.T) {
	s := newTestStore(t)
	d := writeBlob(t, s, []byte("concurrent"))

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release := s.Acquire(d)
			time.Sleep(time.Millisecond)
			release()
		}()
	}
	wg.Wait()
	if s.Referenced(d) {
		t.Error("refcount leaked under concurrency")
	}
}

// Two clients writing the same blob concurrently must both succeed and leave
// exactly one valid object.
func TestConcurrentWritesSameDigest(t *testing.T) {
	s := newTestStore(t)
	data := bytes.Repeat([]byte("shared layer "), 5000)
	d := digest.FromBytes(data)

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w, err := s.CreateBlob(d, 0)
			if err != nil {
				errs[i] = err
				return
			}
			defer w.Close()
			if _, err := w.Write(data); err != nil {
				errs[i] = err
				return
			}
			_, errs[i] = w.Commit()
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("writer %d: %v", i, err)
		}
	}
	f, err := s.OpenBlob(d)
	if err != nil {
		t.Fatalf("OpenBlob: %v", err)
	}
	defer f.Close()
	got, _ := io.ReadAll(f)
	if !bytes.Equal(got, data) {
		t.Error("concurrent writes produced corrupt content")
	}
	assertNoTempFiles(t, s)
}

// A partial write must never be servable: the object must not exist under its
// digest until the rename completes.
func TestPartialWriteIsInvisible(t *testing.T) {
	s := newTestStore(t)
	full := bytes.Repeat([]byte("layer"), 1000)
	d := digest.FromBytes(full)

	w, err := s.CreateBlob(d, 0)
	if err != nil {
		t.Fatalf("CreateBlob: %v", err)
	}
	if _, err := w.Write(full[:100]); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if s.HasBlob(d) {
		t.Error("blob visible after only a partial write")
	}
	w.Abort()
	assertNoTempFiles(t, s)
}

func TestRepositoryTags(t *testing.T) {
	s := newTestStore(t)
	repo, err := s.Repository("library/python")
	if err != nil {
		t.Fatalf("Repository: %v", err)
	}

	d := digest.FromBytes([]byte("manifest"))
	if err := repo.Set("3.14", d, "application/vnd.oci.image.manifest.v1+json"); err != nil {
		t.Fatalf("Set: %v", err)
	}

	e, ok := repo.Resolve("3.14", time.Minute)
	if !ok {
		t.Fatal("Resolve = miss immediately after Set")
	}
	if e.Digest != d {
		t.Errorf("digest = %s, want %s", e.Digest, d)
	}
	if e.MediaType == "" {
		t.Error("media type not recorded")
	}
}

// This is the property that makes caching safe: a tag entry older than the TTL
// is treated as absent so the upstream gets consulted, while the underlying
// digest-keyed manifest stays cached forever.
func TestTagTTLExpiry(t *testing.T) {
	s := newTestStore(t)
	repo, _ := s.Repository("library/python")
	d := digest.FromBytes([]byte("manifest"))
	repo.Set("latest", d, "application/json")

	if _, ok := repo.Resolve("latest", time.Hour); !ok {
		t.Fatal("Resolve with a long TTL = miss")
	}
	if _, ok := repo.Resolve("latest", 0); ok {
		t.Error("Resolve with a zero TTL = hit, want miss")
	}
	// The stale entry must remain reachable so a caller can decide.
	if e, ok := repo.ResolveStale("latest"); !ok || e.Digest != d {
		t.Error("ResolveStale lost the entry")
	}
}

// Touch extends a tag's life without changing its target, which is what keeps
// a hot tag from being revalidated upstream on every pull.
func TestTouchRefreshesWithoutChangingDigest(t *testing.T) {
	s := newTestStore(t)
	repo, _ := s.Repository("library/python")
	d := digest.FromBytes([]byte("m1"))
	repo.Set("latest", d, "application/json")

	before, _ := repo.ResolveStale("latest")
	time.Sleep(2 * time.Millisecond)
	if err := repo.Touch("latest"); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	after, _ := repo.ResolveStale("latest")

	if after.Digest != before.Digest {
		t.Error("Touch changed the digest")
	}
	if !after.FetchedAt.After(before.FetchedAt) {
		t.Error("Touch did not advance the timestamp")
	}
}

func TestTagIndexPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo, _ := s.Repository("ghcr.io/foo/bar")
	d := digest.FromBytes([]byte("m"))
	repo.Set("v1", d, "application/json")

	// Reopen the same directory: the index must come back from disk.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	repo2, err := s2.Repository("ghcr.io/foo/bar")
	if err != nil {
		t.Fatalf("Repository after reopen: %v", err)
	}
	e, ok := repo2.Resolve("v1", time.Hour)
	if !ok {
		t.Fatal("tag did not survive reopen")
	}
	if e.Digest != d {
		t.Errorf("digest = %s, want %s", e.Digest, d)
	}
}

// A corrupt index must not take the server down; the repository comes back
// empty and repopulates on the next lookup.
func TestCorruptTagIndexRecovers(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	repo, _ := s.Repository("library/python")
	repo.Set("3.14", digest.FromBytes([]byte("m")), "application/json")

	path := filepath.Join(s.Root(), reposDir, "library", "python", tagsFile)
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("corrupt index: %v", err)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("Open with corrupt index: %v", err)
	}
	repo2, err := s2.Repository("library/python")
	if err != nil {
		t.Fatalf("Repository: %v", err)
	}
	if repo2.Count() != 0 {
		t.Errorf("recovered index has %d tags, want 0", repo2.Count())
	}
}

func TestDeleteTag(t *testing.T) {
	s := newTestStore(t)
	repo, _ := s.Repository("library/python")
	d := digest.FromBytes([]byte("m"))
	repo.Set("v1", d, "application/json")

	if err := repo.Delete("v1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := repo.ResolveStale("v1"); ok {
		t.Error("tag still resolvable after Delete")
	}
	if err := repo.Delete("v1"); err != nil {
		t.Errorf("deleting an absent tag should be a no-op, got %v", err)
	}
}

func TestRepositories(t *testing.T) {
	s := newTestStore(t)
	for _, name := range []string{"library/python", "ghcr.io/foo/bar", "ubuntu"} {
		repo, err := s.Repository(name)
		if err != nil {
			t.Fatalf("Repository(%s): %v", name, err)
		}
		repo.Set("latest", digest.FromBytes([]byte(name)), "application/json")
	}

	got, err := s.Repositories()
	if err != nil {
		t.Fatalf("Repositories: %v", err)
	}
	want := []string{"ghcr.io/foo/bar", "library/python", "ubuntu"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
			break
		}
	}
}

// A repository name is attacker-controlled input that reaches the filesystem.
// Rejecting bad names here is what prevents a path traversal out of the store.
func TestValidateRepository(t *testing.T) {
	valid := []string{
		"library/python", "ubuntu", "ghcr.io/foo/bar",
		"my-repo", "my_repo", "my.repo", "a1/b2/c3",
		"foo.bar-zoo_baz/x--y__z",
	}
	for _, name := range valid {
		if err := ValidateRepository(name); err != nil {
			t.Errorf("ValidateRepository(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{
		"", "/", "library//python", "library/python/", "../etc",
		"library/../..", "UPPER/case", "has space/x", "-leading", "_leading",
		".dot", "lib/sym bol", "x\x00y",
	}
	for _, name := range invalid {
		if err := ValidateRepository(name); err == nil {
			t.Errorf("ValidateRepository(%q) = nil, want error", name)
		}
	}
}

func TestValidateTag(t *testing.T) {
	valid := []string{"latest", "3.14", "v1.2.3", "_under", "A-B_c.d", "1"}
	for _, tag := range valid {
		if err := ValidateTag(tag); err != nil {
			t.Errorf("ValidateTag(%q) = %v, want nil", tag, err)
		}
	}
	invalid := []string{"", ".leading", "-leading", "has/slash", "has space", "bad!", ".."}
	for _, tag := range invalid {
		if err := ValidateTag(tag); err == nil {
			t.Errorf("ValidateTag(%q) = nil, want error", tag)
		}
	}
	long := make([]byte, 129)
	for i := range long {
		long[i] = 'a'
	}
	if err := ValidateTag(string(long)); err == nil {
		t.Error("ValidateTag accepted a 129-character tag")
	}
}

// Traversal attempts must be rejected before they can create anything on disk.
func TestTraversalRejectedWithoutSideEffects(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)

	if _, err := s.Repository("../../escape"); err == nil {
		t.Fatal("Repository accepted a traversal name")
	}
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if e.Name() == "escape" {
			t.Fatal("traversal created a directory outside the store")
		}
	}
}

// Sharing one digest across two repositories is the mechanism behind the
// ":latest and :3.14 are the same file" fix.
func TestSameDigestAcrossRepositories(t *testing.T) {
	s := newTestStore(t)
	data := []byte("shared layer")
	d := writeBlob(t, s, data)

	for _, name := range []string{"library/python", "library/ubuntu"} {
		repo, err := s.Repository(name)
		if err != nil {
			t.Fatalf("Repository(%s): %v", name, err)
		}
		if err := repo.Set("latest", d, "application/json"); err != nil {
			t.Fatalf("Set: %v", err)
		}
	}

	// One blob, referenced from two repositories.
	count := 0
	s.WalkBlobs(func(got digest.Digest, _ int64) error {
		if got == d {
			count++
		}
		return nil
	})
	if count != 1 {
		t.Errorf("blob stored %d times, want 1", count)
	}
}

func TestOpenWritesOCILayout(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(dir); err != nil {
		t.Fatalf("Open: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "oci-layout"))
	if err != nil {
		t.Fatalf("read oci-layout: %v", err)
	}
	if !bytes.Contains(data, []byte(`"imageLayoutVersion"`)) {
		t.Errorf("oci-layout = %s, want an imageLayoutVersion marker", data)
	}
}

// Layout matches what oras/crane expect to find, since we advertise the store
// as an OCI layout and operators will inspect it with those tools.
func TestDigestFanoutLayout(t *testing.T) {
	s := newTestStore(t)
	d := digest.FromBytes([]byte("x"))
	writeBlob(t, s, []byte("x"))

	dir, file := digestPath(d.String())
	if len(dir) != 2 || len(file) != 64 {
		t.Fatalf("digestPath = %q/%q, want 2-char dir and 64-char file", dir, file)
	}
	want := filepath.Join(s.Root(), "blobs", "sha256", dir, file)
	if got := s.blobPath(d); got != want {
		t.Errorf("blobPath = %q, want %q", got, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Errorf("blob not at the expected OCI layout path: %v", err)
	}
}

func TestDiskUsage(t *testing.T) {
	s := newTestStore(t)
	body := []byte(`{"manifest":true}`)
	s.PutManifestVerified(digest.FromBytes(body), "application/json", body)
	writeBlob(t, s, bytes.Repeat([]byte("z"), 500))

	used, err := s.diskUsage()
	if err != nil {
		t.Fatalf("diskUsage: %v", err)
	}
	if used < 500 {
		t.Errorf("diskUsage = %d, want at least 500", used)
	}
}

// assertNoTempFiles verifies no partial writes were left behind, which is the
// observable signature of a crash during an upload.
func assertNoTempFiles(t *testing.T, s *Store) {
	t.Helper()
	for _, sub := range []string{"blobs", "manifests", "repositories"} {
		base := filepath.Join(s.Root(), sub)
		err := filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !e.IsDir() && len(e.Name()) > 0 && e.Name()[0] == '.' && e.Name() != ".oci-layout" {
				t.Errorf("leftover temp file: %s", path)
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Errorf("walk %s: %v", sub, err)
		}
	}
}
