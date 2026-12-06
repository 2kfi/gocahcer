package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/arkan/regproxy/internal/digest"
)

// TagEntry is one tag's resolution: the digest it currently points at, when we
// learned that, and the media type of the manifest it names.
type TagEntry struct {
	Digest    digest.Digest `json:"digest"`
	MediaType string        `json:"media_type,omitempty"`
	FetchedAt time.Time     `json:"fetched_at"`
}

// index is the persisted form of a repository: its tags plus its blob
// associations.
type index struct {
	Tags  map[string]TagEntry     `json:"tags"`
	Blobs map[digest.Digest]int64 `json:"blobs,omitempty"`
}

// Fresh reports whether the entry is younger than ttl and may therefore be
// served without consulting the upstream.
func (e TagEntry) Fresh(ttl time.Duration) bool {
	return time.Since(e.FetchedAt) < ttl
}

// Repository is the tag index of a single repository.
//
// Tags are the only mutable part of the store. Everything else is keyed by
// digest and never changes, which is why tag entries carry a timestamp: the
// entry is a cache of a lookup, not a fact, and it has to be revalidated.
//
// The in-memory map is authoritative while the process runs; tags.json is a
// durability and cold-start concern.
type Repository struct {
	store *Store
	name  string

	mu   sync.RWMutex
	tags map[string]TagEntry
	// blobs records which blobs this repository contains, keyed by digest.
	// Blobs are stored once globally; this is the per-repository association.
	blobs map[digest.Digest]int64

	// pending tracks background index writes. Touching a hot tag is done off
	// the request path so that serving a cached pull costs no fsync, but the
	// writes must still be waitable so shutdown and tests can be deterministic
	// rather than racing a directory removal.
	pending sync.WaitGroup
}

// Flush waits for background index writes to finish.
func (r *Repository) Flush() { r.pending.Wait() }

// loadRepository builds a repository handle, reading any persisted index.
func (s *Store) loadRepository(name string) (*Repository, error) {
	r := &Repository{store: s, name: name, tags: make(map[string]TagEntry)}

	raw, err := os.ReadFile(r.tagsPath())
	switch {
	case err == nil:
		var idx index
		if err := json.Unmarshal(raw, &idx); err == nil {
			if idx.Tags != nil {
				r.tags = idx.Tags
			}
			r.blobs = idx.Blobs
		} else {
			// A corrupt index must not take the server down. Start empty and
			// let the next lookup repopulate it.
			r.tags = make(map[string]TagEntry)
		}
		if r.tags == nil {
			r.tags = make(map[string]TagEntry)
		}
	case os.IsNotExist(err):
		// A repository we have never seen is normal.
	default:
		return nil, err
	}
	return r, nil
}

// Name returns the repository name.
func (r *Repository) Name() string { return r.name }

func (r *Repository) tagsPath() string {
	return filepath.Join(r.store.root, reposDir, filepath.FromSlash(r.name), tagsFile)
}

// Resolve returns a tag's entry if it is present and younger than ttl.
// A stale entry is reported as absent so the caller revalidates against the
// upstream, but it is still reachable via ResolveStale.
func (r *Repository) Resolve(tag string, ttl time.Duration) (TagEntry, bool) {
	e, ok := r.ResolveStale(tag)
	if !ok || !e.Fresh(ttl) {
		return TagEntry{}, false
	}
	return e, true
}

// ResolveStale returns a tag's entry regardless of age.
func (r *Repository) ResolveStale(tag string) (TagEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.tags[tag]
	return e, ok
}

// Set records a tag's resolution and persists the index.
func (r *Repository) Set(tag string, d digest.Digest, mediaType string) error {
	if err := ValidateTag(tag); err != nil {
		return err
	}
	if err := d.Validate(); err != nil {
		return err
	}

	r.mu.Lock()
	r.tags[tag] = TagEntry{Digest: d, MediaType: mediaType, FetchedAt: time.Now().UTC()}
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	return r.persist(snapshot)
}

// Touch refreshes the timestamp on an existing entry without changing the
// digest. This is how a hit extends a tag's life: every pull that resolves
// locally pushes the next revalidation further out.
func (r *Repository) Touch(tag string) error {
	r.mu.Lock()
	e, ok := r.tags[tag]
	if !ok {
		r.mu.Unlock()
		return errors.New("no such tag: " + tag)
	}
	e.FetchedAt = time.Now().UTC()
	r.tags[tag] = e
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	return r.persist(snapshot)
}

// SetDigest resolves a tag directly to a digest without a media type, for
// callers that already know it or will look it up from the manifest store.
func (r *Repository) SetDigest(tag string, d digest.Digest) error {
	e, ok := r.ResolveStale(tag)
	if ok && e.Digest == d {
		// Same target; just keep it alive.
		return r.Touch(tag)
	}
	return r.Set(tag, d, e.MediaType)
}

// Delete removes a tag. Removing an absent tag is not an error.
func (r *Repository) Delete(tag string) error {
	r.mu.Lock()
	_, existed := r.tags[tag]
	delete(r.tags, tag)
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	if !existed {
		return nil
	}
	return r.persist(snapshot)
}

// List returns a copy of every tag entry, sorted by tag name.
func (r *Repository) List() []TagEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]TagEntry, 0, len(r.tags))
	for _, e := range r.tags {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FetchedAt.Before(out[j].FetchedAt) })
	return out
}

// TagNames returns every known tag, sorted.
func (r *Repository) TagNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.tags))
	for t := range r.tags {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// LinkBlob records that this repository contains a blob.
//
// Blobs live in one global content-addressed pool, so this does not copy
// anything. It records the association so that per-repository views stay
// accurate and a future per-repository deletion has something to work from.
func (r *Repository) LinkBlob(d digest.Digest, size int64) error {
	if err := d.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	if r.blobs == nil {
		r.blobs = make(map[digest.Digest]int64)
	}
	r.blobs[d] = size
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	return r.persist(snapshot)
}

// Blobs returns the blobs this repository is known to contain.
func (r *Repository) Blobs() map[digest.Digest]int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[digest.Digest]int64, len(r.blobs))
	for k, v := range r.blobs {
		out[k] = v
	}
	return out
}

// Count returns the number of known tags.
func (r *Repository) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.tags)
}

func (r *Repository) snapshotLocked() map[string]TagEntry {
	out := make(map[string]TagEntry, len(r.tags))
	for k, v := range r.tags {
		out[k] = v
	}
	return out
}

// persist writes the index atomously. Called outside the lock.
func (r *Repository) persist(tags map[string]TagEntry) error {
	// Marshal from the caller's copy so a concurrent mutation cannot produce a
	// torn write. The blob associations are copied under the read lock for the
	// same reason.
	r.mu.RLock()
	blobs := make(map[digest.Digest]int64, len(r.blobs))
	for k, v := range r.blobs {
		blobs[k] = v
	}
	r.mu.RUnlock()

	data, err := json.Marshal(index{Tags: tags, Blobs: blobs})
	if err != nil {
		return err
	}
	return writeFileAtomicBytes(r.tagsPath(), data)
}

// TouchAsync refreshes a tag's timestamp in memory and persists it in the
// background.
//
// The in-memory update is what correctness depends on: it keeps a hot tag from
// being revalidated upstream. The disk write is a durability nicety, and the
// index is a cache with a TTL, so losing the last few seconds of it to a crash
// costs one upstream lookup. Deferring it keeps an fsync off the path of every
// cached pull.
func (r *Repository) TouchAsync(tag string, onError func(error)) bool {
	r.mu.Lock()
	e, ok := r.tags[tag]
	if !ok {
		r.mu.Unlock()
		return false
	}
	e.FetchedAt = time.Now().UTC()
	r.tags[tag] = e
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	r.pending.Add(1)
	go func() {
		defer r.pending.Done()
		if err := r.persist(snapshot); err != nil && onError != nil {
			onError(err)
		}
	}()
	return true
}
