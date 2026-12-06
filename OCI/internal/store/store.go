// Package store implements a content-addressed on-disk store for blobs and
// manifests, laid out as an OCI image layout with a per-repository tag index.
//
// Two invariants drive the whole design:
//
//  1. Content is immutable. A blob or manifest is written once, by digest, and
//     never modified. Two clients asking for the same digest always get the
//     same bytes.
//
//  2. Nothing is visible until it is complete. Writes land in a temporary file
//     and are renamed into place only after fsync, so an interrupted write or a
//     crash can never leave a partially-written object that would be served as
//     if it were valid.
package store

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arkan/regproxy/internal/digest"
)

var (
	// ErrNotFound is returned when an object is absent from the store.
	ErrNotFound = errors.New("not found")

	// ErrDigestMismatch is returned when written bytes do not hash to the
	// digest that was requested. This is a correctness failure and, depending
	// on where the bytes came from, a security one too.
	ErrDigestMismatch = errors.New("content does not match digest")

	// ErrTooLarge is returned when a blob exceeds the configured limit.
	ErrTooLarge = errors.New("blob exceeds maximum size")
)

// ociLayout is the marker file identifying the directory as an OCI layout.
const ociLayout = `{"imageLayoutVersion":"1.0.0"}`

const (
	blobsDir     = "blobs"
	manifestsDir = "manifests"
	reposDir     = "repositories"
	tagsFile     = "tags.json"
)

// Store is the content-addressed object store. It is safe for concurrent use.
type Store struct {
	root string

	reposMu sync.RWMutex
	repos   map[string]*Repository

	// refs counts in-flight and recently-active users of each blob. Garbage
	// collection skips any digest with a non-zero count, which is what stops a
	// collector from deleting a layer out from under an active pull.
	refsMu sync.Mutex
	refs   map[digest.Digest]int64

	// accessMu guards access, accessSizes and accessDirty.
	accessMu sync.Mutex
	// access records when each blob was last served, so eviction can prefer
	// cold content.
	//
	// The filesystem cannot answer this question. mtime is when the blob was
	// written, and atime is typically mounted noatime or relatime, so neither
	// reflects actual use. Tracking it in memory is the accurate option; the
	// cost is a map write per served blob, which is trivial next to the read
	// itself, and far cheaper than rewriting file metadata on a spinning disk.
	access map[digest.Digest]time.Time
	// accessSizes caches the size of each tracked blob so eviction can project
	// reclaimed space without a stat per candidate.
	accessSizes map[digest.Digest]int64
	// accessDirty records unsaved changes.
	accessDirty bool

	hits         atomic.Int64
	misses       atomic.Int64
	bytesServed  atomic.Int64
	bytesFetched atomic.Int64
}

// Stats is a snapshot of store counters.
type Stats struct {
	BlobHits     int64
	BlobMisses   int64
	BytesServed  int64
	BytesFetched int64
}

// Open creates or opens a store rooted at dir.
func Open(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	s := &Store{
		root:        abs,
		repos:       make(map[string]*Repository),
		refs:        make(map[digest.Digest]int64),
		access:      make(map[digest.Digest]time.Time),
		accessSizes: make(map[digest.Digest]int64),
	}
	for _, d := range []string{
		abs,
		filepath.Join(abs, blobsDir, digest.Algorithm),
		filepath.Join(abs, manifestsDir, digest.Algorithm),
		filepath.Join(abs, reposDir),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}
	// The layout marker is written every time; it is idempotent and keeps the
	// directory readable by oras/crane even if we crash before finishing init.
	if err := writeFileAtomicBytes(filepath.Join(abs, "oci-layout"), []byte(ociLayout)); err != nil {
		return nil, err
	}
	// Best effort: a missing or corrupt access table is recoverable.
	_ = s.loadAccess()
	return s, nil
}

// Root returns the absolute path of the store.
func (s *Store) Root() string { return s.root }

// Stats returns a snapshot of the store's counters.
func (s *Store) Stats() Stats {
	return Stats{
		BlobHits:     s.hits.Load(),
		BlobMisses:   s.misses.Load(),
		BytesServed:  s.bytesServed.Load(),
		BytesFetched: s.bytesFetched.Load(),
	}
}

// RecordServed adds n bytes to the served-from-cache counter.
func (s *Store) RecordServed(n int64) { s.bytesServed.Add(n) }

// RecordFetched adds n bytes to the fetched-from-upstream counter.
func (s *Store) RecordFetched(n int64) { s.bytesFetched.Add(n) }

// RecordHit and RecordMiss update the cache outcome counters. They are called
// by the read path rather than inferred inside HasBlob, so that a stat for
// another purpose does not skew the hit ratio.
func (s *Store) RecordHit() { s.hits.Add(1) }

// RecordMiss records a cache miss.
func (s *Store) RecordMiss() { s.misses.Add(1) }

// blobPath returns the on-disk path of a blob, creating nothing.
func (s *Store) blobPath(d digest.Digest) string {
	dir, file := digestPath(d.String())
	return filepath.Join(s.root, blobsDir, digest.Algorithm, dir, file)
}

// manifestPaths returns the manifest body path and its media-type sidecar.
func (s *Store) manifestPaths(d digest.Digest) (body, mediaType string) {
	dir, file := digestPath(d.String())
	base := filepath.Join(s.root, manifestsDir, digest.Algorithm, dir, file)
	return base, base + ".type"
}

// -----------------------------------------------------------------------------
// Blobs
// -----------------------------------------------------------------------------

// StatBlob returns metadata for a blob without opening it.
func (s *Store) StatBlob(d digest.Digest) (size int64, err error) {
	if err := d.Validate(); err != nil {
		return 0, err
	}
	fi, err := os.Stat(s.blobPath(d))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, fmt.Errorf("%w: blob %s", ErrNotFound, d)
		}
		return 0, err
	}
	return fi.Size(), nil
}

// HasBlob reports whether a blob is present and complete.
func (s *Store) HasBlob(d digest.Digest) bool {
	_, err := s.StatBlob(d)
	return err == nil
}

// OpenBlob opens a blob for reading. The caller must close the returned file.
func (s *Store) OpenBlob(d digest.Digest) (*os.File, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	f, err := os.Open(s.blobPath(d))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: blob %s", ErrNotFound, d)
		}
		return nil, err
	}
	return f, nil
}

// OpenBlobWithRef opens a blob for reading and takes a reference on it that
// must be released with the returned function. While a reference is held,
// garbage collection will not collect the blob.
//
// The returned bytes count is the size that was actually served, for stats.
func (s *Store) OpenBlobWithRef(d digest.Digest) (f *os.File, release func(), err error) {
	f, err = s.OpenBlob(d)
	if err != nil {
		return nil, nil, err
	}
	// Opening for a read counts as use. Recording it here means every access
	// path is covered, including ones added later, without each having to
	// remember.
	var size int64
	if info, statErr := f.Stat(); statErr == nil {
		size = info.Size()
	}
	s.RecordAccess(d, size)
	return f, s.Acquire(d), nil
}

// CommitUploadFile moves an already-written temporary file into the store under
// a verified digest.
//
// This is how the write path seals an upload. The file arrived from a client
// rather than an upstream, so it is verified here at the same trust boundary:
// content is admitted only if it hashes to the digest that was requested.
func (s *Store) CommitUploadFile(d digest.Digest, tmpPath string) (digest.Digest, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}

	h := digest.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", err
	}

	got := digest.Digest(d.Algorithm() + digest.DigestSeparator + hex.EncodeToString(h.Sum(nil)))
	if got != d {
		return "", fmt.Errorf("%w: upload hashes to %s but %s was declared", ErrDigestMismatch, got, d)
	}

	final := s.blobPath(d)
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, final); err != nil {
		return "", err
	}
	if err := syncDir(filepath.Dir(final)); err != nil {
		return d, fmt.Errorf("blob committed but directory sync failed: %w", err)
	}

	s.RecordFetched(size)
	return d, nil
}

// DeleteBlob removes a blob. Missing blobs are not an error.
func (s *Store) DeleteBlob(d digest.Digest) error {
	err := os.Remove(s.blobPath(d))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// WalkBlobs calls fn for every blob in the store, in sorted digest order.
// If fn returns an error, walking stops and that error is returned.
func (s *Store) WalkBlobs(fn func(d digest.Digest, size int64) error) error {
	return s.walk(blobsDir, func(p string) error {
		name := filepath.Base(p)
		d, err := digest.Parse(digest.Algorithm + ":" + name)
		if err != nil {
			// Not a blob; skip rather than fail the whole sweep.
			return nil
		}
		fi, err := os.Stat(p)
		if err != nil {
			return nil
		}
		return fn(d, fi.Size())
	})
}

// walk visits every regular file under a top-level subdirectory, skipping
// temporary files.
func (s *Store) walk(sub string, fn func(path string) error) error {
	base := filepath.Join(s.root, sub, digest.Algorithm)
	return filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if e.IsDir() {
			return nil
		}
		name := e.Name()
		if strings.HasPrefix(name, ".tmp-") || strings.HasSuffix(name, ".type") {
			return nil
		}
		return fn(path)
	})
}

// -----------------------------------------------------------------------------
// Refs
// -----------------------------------------------------------------------------

// Acquire takes a reference on a digest, preventing collection until the
// returned release function is called. The count is additive across goroutines.
func (s *Store) Acquire(d digest.Digest) func() {
	s.refsMu.Lock()
	s.refs[d]++
	s.refsMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.refsMu.Lock()
			if n := s.refs[d]; n <= 1 {
				delete(s.refs, d)
			} else {
				s.refs[d] = n - 1
			}
			s.refsMu.Unlock()
		})
	}
}

// Referenced reports whether any caller currently holds a reference.
func (s *Store) Referenced(d digest.Digest) bool {
	s.refsMu.Lock()
	defer s.refsMu.Unlock()
	return s.refs[d] > 0
}

// ReferencedDigests returns the set of currently-referenced digests.
func (s *Store) ReferencedDigests() map[digest.Digest]bool {
	s.refsMu.Lock()
	defer s.refsMu.Unlock()
	out := make(map[digest.Digest]bool, len(s.refs))
	for d := range s.refs {
		out[d] = true
	}
	return out
}

// -----------------------------------------------------------------------------
// Manifests
// -----------------------------------------------------------------------------

// PutManifest stores a manifest under an explicit digest together with its
// media type. The digest is trusted here; callers that received the manifest
// from an untrusted source should verify it before calling.
func (s *Store) PutManifest(d digest.Digest, mediaType string, body []byte) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if mediaType == "" {
		return errors.New("manifest media type is required")
	}
	bodyPath, typePath := s.manifestPaths(d)

	// Write the body first. Until it exists, a reader with a digest lookup will
	// miss, which is safe: an absent manifest costs a cache miss, while a
	// manifest whose media type is missing would be served with a wrong
	// Content-Type and rejected by the client.
	if _, err := writeFileAtomic(bodyPath, bytes.NewReader(body)); err != nil {
		return fmt.Errorf("write manifest body: %w", err)
	}
	if err := writeFileAtomicBytes(typePath, []byte(mediaType)); err != nil {
		return fmt.Errorf("write manifest media type: %w", err)
	}
	return nil
}

// PutManifestVerified stores a manifest, first checking that body hashes to d.
// This is the form to use for anything fetched over the network.
func (s *Store) PutManifestVerified(d digest.Digest, mediaType string, body []byte) error {
	if got := digest.FromBytes(body); got != d {
		return fmt.Errorf("%w: manifest is %s but was requested as %s", ErrDigestMismatch, got, d)
	}
	return s.PutManifest(d, mediaType, body)
}

// OpenManifest returns a manifest's media type and an open file for its body.
func (s *Store) OpenManifest(d digest.Digest) (mediaType string, f *os.File, err error) {
	if err := d.Validate(); err != nil {
		return "", nil, err
	}
	bodyPath, typePath := s.manifestPaths(d)

	raw, err := os.ReadFile(typePath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("%w: manifest %s", ErrNotFound, d)
		}
		return "", nil, err
	}
	f, err = os.Open(bodyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("%w: manifest %s", ErrNotFound, d)
		}
		return "", nil, err
	}
	return string(raw), f, nil
}

// HasManifest reports whether a manifest is present.
func (s *Store) HasManifest(d digest.Digest) bool {
	_, _, err := s.OpenManifest(d)
	return err == nil
}

// ReadManifest returns a manifest's full body and media type. Garbage
// collection uses it to walk the reference graph from manifests to blobs.
func (s *Store) ReadManifest(d digest.Digest) ([]byte, string, error) {
	if err := d.Validate(); err != nil {
		return nil, "", err
	}
	bodyPath, typePath := s.manifestPaths(d)
	mediaType, err := os.ReadFile(typePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", fmt.Errorf("%w: manifest %s", ErrNotFound, d)
		}
		return nil, "", err
	}
	body, err := os.ReadFile(bodyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", fmt.Errorf("%w: manifest %s", ErrNotFound, d)
		}
		return nil, "", err
	}
	return body, string(mediaType), nil
}

// DeleteManifest removes a manifest and its media-type sidecar.
func (s *Store) DeleteManifest(d digest.Digest) error {
	bodyPath, typePath := s.manifestPaths(d)
	for _, p := range []string{bodyPath, typePath} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// WalkManifests calls fn for every manifest in the store.
func (s *Store) WalkManifests(fn func(d digest.Digest) error) error {
	return s.walk(manifestsDir, func(p string) error {
		d, err := digest.Parse(digest.Algorithm + ":" + filepath.Base(p))
		if err != nil {
			return nil
		}
		return fn(d)
	})
}

// -----------------------------------------------------------------------------
// Repositories
// -----------------------------------------------------------------------------

// Repository returns the handle for a repository's tag index, creating the
// in-memory handle if needed. The name is validated first: an invalid name must
// never reach the filesystem.
func (s *Store) Repository(name string) (*Repository, error) {
	if err := ValidateRepository(name); err != nil {
		return nil, err
	}
	s.reposMu.RLock()
	r, ok := s.repos[name]
	s.reposMu.RUnlock()
	if ok {
		return r, nil
	}

	s.reposMu.Lock()
	defer s.reposMu.Unlock()
	if r, ok := s.repos[name]; ok { // re-check under the write lock
		return r, nil
	}
	r, err := s.loadRepository(name)
	if err != nil {
		return nil, err
	}
	s.repos[name] = r
	return r, nil
}

// RemoveRepository drops a repository's in-memory handle and deletes its tag
// index. Stored blobs and manifests are left alone; they may be referenced by
// other repositories and are reclaimed by garbage collection.
func (s *Store) RemoveRepository(name string) error {
	s.reposMu.Lock()
	delete(s.repos, name)
	s.reposMu.Unlock()
	return os.RemoveAll(filepath.Join(s.root, reposDir, filepath.FromSlash(name)))
}

// Repositories lists every repository known to the store, sorted.
func (s *Store) Repositories() ([]string, error) {
	base := filepath.Join(s.root, reposDir)
	var out []string
	err := filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if e.IsDir() || e.Name() != tagsFile {
			return nil
		}
		rel, err := filepath.Rel(base, filepath.Dir(path))
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// diskUsage sums the sizes of all blobs and manifests.
func (s *Store) diskUsage() (int64, error) {
	var total int64
	for _, sub := range []string{blobsDir, manifestsDir} {
		err := s.walk(sub, func(p string) error {
			fi, err := os.Stat(p)
			if err != nil {
				return nil
			}
			total += fi.Size()
			return nil
		})
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
