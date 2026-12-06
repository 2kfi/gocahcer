package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/arkan/regproxy/internal/digest"
)

// accessFile records blob access times so that eviction order survives a
// restart.
//
// Without it, a restart resets every blob to "never seen", and the first
// collection pass afterwards refuses to collect anything (a digest it has not
// observed gets a full TTL grace period). On a full disk that is the worst
// possible time to be conservative.
const accessFile = "access.json"

// accessEntry is one persisted access record.
type accessEntry struct {
	Digest digest.Digest `json:"digest"`
	At     time.Time     `json:"at"`
	Size   int64         `json:"size"`
}

// RecordAccess notes that a blob of the given size was served.
//
// This is what makes size-capped eviction least-recently-used rather than
// first-written. It runs on every served blob, so it must stay cheap: two map
// assignments and no I/O. Writing file metadata instead would cost an fsync
// per blob read, which on a rotational disk can exceed the read itself.
func (s *Store) RecordAccess(d digest.Digest, size int64) {
	s.accessMu.Lock()
	s.access[d] = time.Now().UTC()
	s.accessSizes[d] = size
	s.accessDirty = true
	s.accessMu.Unlock()
}

// LastAccess returns when a blob was last served, and whether it is known.
func (s *Store) LastAccess(d digest.Digest) (time.Time, bool) {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	t, ok := s.access[d]
	return t, ok
}

// AccessSnapshot returns every recorded access time, for the collector.
func (s *Store) AccessSnapshot() map[digest.Digest]time.Time {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	out := make(map[digest.Digest]time.Time, len(s.access))
	for k, v := range s.access {
		out[k] = v
	}
	return out
}

// ForgetAccess drops tracking for a deleted blob, so the table does not grow
// without bound on a long-running server.
func (s *Store) ForgetAccess(d digest.Digest) {
	s.accessMu.Lock()
	delete(s.access, d)
	delete(s.accessSizes, d)
	s.accessDirty = true
	s.accessMu.Unlock()
}

// SaveAccess persists the access table.
//
// Called on shutdown and periodically rather than on every write: losing the
// tail of the table costs one extra grace period, while writing it per request
// would put an fsync on the hot path.
func (s *Store) SaveAccess() error {
	s.accessMu.Lock()
	if !s.accessDirty {
		s.accessMu.Unlock()
		return nil
	}
	entries := make([]accessEntry, 0, len(s.access))
	for d, at := range s.access {
		entries = append(entries, accessEntry{Digest: d, At: at, Size: s.accessSizes[d]})
	}
	s.accessDirty = false
	s.accessMu.Unlock()

	// Deterministic output keeps restarts and diffs predictable.
	sort.Slice(entries, func(i, j int) bool { return entries[i].Digest < entries[j].Digest })

	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	if err := writeFileAtomicBytes(filepath.Join(s.root, accessFile), data); err != nil {
		// Leave the table dirty so a later save retries rather than losing it.
		s.accessMu.Lock()
		s.accessDirty = true
		s.accessMu.Unlock()
		return err
	}
	return nil
}

// loadAccess restores a previously saved access table.
func (s *Store) loadAccess() error {
	raw, err := os.ReadFile(filepath.Join(s.root, accessFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var entries []accessEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		// A corrupt table is recoverable: start cold and let every blob earn a
		// grace period again.
		return nil
	}

	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	for _, e := range entries {
		if e.Digest.Validate() != nil {
			continue
		}
		s.access[e.Digest] = e.At
		s.accessSizes[e.Digest] = e.Size
	}
	return nil
}

// Flush waits for background tag-index writes and persists the access table.
func (s *Store) Flush() {
	s.reposMu.RLock()
	repos := make([]*Repository, 0, len(s.repos))
	for _, r := range s.repos {
		repos = append(repos, r)
	}
	s.reposMu.RUnlock()

	for _, r := range repos {
		r.Flush()
	}
	// Best effort: the cost of failure is a cold access table after restart.
	_ = s.SaveAccess()
}

// DiskUsage returns the total bytes held by blobs and manifests.
func (s *Store) DiskUsage() (int64, error) { return s.diskUsage() }

// UsageBreakdown splits disk usage into blobs and manifests, which is what an
// operator needs to tell a bloated cache from a bloated tag index.
func (s *Store) UsageBreakdown() (blobs, manifests int64, err error) {
	for _, sub := range []string{blobsDir, manifestsDir} {
		var total int64
		if err := s.walk(sub, func(p string) error {
			fi, statErr := os.Stat(p)
			if statErr != nil {
				return nil
			}
			total += fi.Size()
			return nil
		}); err != nil {
			return blobs, manifests, fmt.Errorf("walking %s: %w", sub, err)
		}
		if sub == blobsDir {
			blobs = total
		} else {
			manifests = total
		}
	}
	return blobs, manifests, nil
}
