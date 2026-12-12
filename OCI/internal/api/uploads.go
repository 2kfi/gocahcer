package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
)

var errUploadNotFound = errors.New("upload session not found")
var errUploadWrongRepo = errors.New("upload session belongs to another repository")

type uploadSession struct {
	mu        sync.Mutex
	id        string
	repo      string
	file      *os.File
	path      string
	size      int64
	offset    int64
	createdAt time.Time
	updatedAt time.Time
}

type uploadStore struct {
	mu       sync.Mutex
	sessions map[string]*uploadSession
	store    *store.Store
	log      *slog.Logger
	maxSessions   int
	maxSessionAge time.Duration
	maxBlobBytes  int64
}

func newUploadStore(st *store.Store, log *slog.Logger, maxSessions int, maxAge time.Duration, maxBlobBytes int64) *uploadStore {
	if log == nil { log = slog.Default() }
	if maxSessions <= 0 { maxSessions = 256 }
	if maxAge <= 0 { maxAge = 24 * time.Hour }
	return &uploadStore{
		sessions: make(map[string]*uploadSession),
		store: st, log: log, maxSessions: maxSessions,
		maxSessionAge: maxAge, maxBlobBytes: maxBlobBytes,
	}
}

func (u *uploadStore) Start(repo string) (*uploadSession, error) {
	u.Sweep()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.sessions) >= u.maxSessions {
		return nil, fmt.Errorf("%w: %d uploads already in progress", errTooManyUploads, len(u.sessions))
	}
	id, err := randomID()
	if err != nil { return nil, err }
	f, err := os.CreateTemp(u.store.Root(), ".upload-*")
	if err != nil { return nil, fmt.Errorf("create upload temp file: %w", err) }
	now := time.Now()
	s := &uploadSession{id:id, repo:repo, file:f, path:f.Name(), createdAt:now, updatedAt:now}
	u.sessions[id] = s
	return s, nil
}

// Get returns a session with its per-session mutex held. The caller must unlock
// session.mu after the operation. No global lock is held while waiting for it.
func (u *uploadStore) Get(id, repo string) (*uploadSession, error) {
	u.mu.Lock()
	s := u.sessions[id]
	u.mu.Unlock()
	if s == nil { return nil, errUploadNotFound }

	s.mu.Lock()
	u.mu.Lock()
	stillCurrent := u.sessions[id] == s
	u.mu.Unlock()
	if !stillCurrent {
		s.mu.Unlock()
		return nil, errUploadNotFound
	}
	if s.repo != repo {
		s.mu.Unlock()
		return nil, errUploadWrongRepo
	}
	if time.Since(s.updatedAt) > u.maxSessionAge {
		u.CancelLocked(s)
		s.mu.Unlock()
		return nil, errUploadNotFound
	}
	return s, nil
}

func (u *uploadStore) Cancel(id string) error {
	u.mu.Lock()
	s := u.sessions[id]
	u.mu.Unlock()
	if s == nil { return nil }
	s.mu.Lock()
	u.CancelLocked(s)
	s.mu.Unlock()
	return nil
}

// CancelLocked removes a session when the caller already holds session.mu.
func (u *uploadStore) CancelLocked(s *uploadSession) {
	u.mu.Lock()
	if u.sessions[s.id] == s { delete(u.sessions, s.id) }
	u.mu.Unlock()
	s.discardLocked()
}

// Commit expects the caller to hold session.mu for the entire operation.
func (u *uploadStore) Commit(s *uploadSession, expected digestRef) (digest.Digest, int64, error) {
	u.mu.Lock()
	current := u.sessions[s.id] == s
	u.mu.Unlock()
	if !current { return "", 0, errUploadNotFound }

	info, err := s.file.Stat()
	if err != nil { return "", 0, err }
	if info.Size() != expected.size {
		return "", 0, fmt.Errorf("upload is %d bytes but %d were declared", info.Size(), expected.size)
	}
	if _, err := s.file.Seek(0, 0); err != nil { return "", 0, err }
	actual, err := digestOfReader(s.file)
	if err != nil { return "", 0, err }
	if actual != expected.digest {
		u.CancelLocked(s)
		return "", 0, fmt.Errorf("%w: upload hashes to %s but %s was declared",
			store.ErrDigestMismatch, actual, expected.digest)
	}

	size := info.Size()
	if err := s.file.Sync(); err != nil {
		u.CancelLocked(s)
		return "", 0, err
	}
	if err := s.file.Close(); err != nil {
		s.file = nil
		u.CancelLocked(s)
		return "", 0, err
	}
	s.file = nil
	committed, err := u.store.CommitUploadFile(expected.digest, s.path)
	if err != nil {
		u.CancelLocked(s)
		return "", 0, err
	}
	u.CancelLocked(s)
	return committed, size, nil
}

func (u *uploadStore) Sweep() {
	u.mu.Lock()
	snapshot := make(map[string]*uploadSession, len(u.sessions))
	for id, s := range u.sessions { snapshot[id] = s }
	u.mu.Unlock()

	cutoff := time.Now().Add(-u.maxSessionAge)
	expired := 0
	for id, s := range snapshot {
		s.mu.Lock()
		if s.updatedAt.Before(cutoff) {
			u.mu.Lock()
			removed := u.sessions[id] == s
			if removed { delete(u.sessions, id) }
			u.mu.Unlock()
			if removed { s.discardLocked(); expired++ }
		}
		s.mu.Unlock()
	}
	if expired > 0 { u.log.Debug("expired upload sessions", "count", expired) }
}

func (u *uploadStore) Count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.sessions)
}

func (s *uploadSession) discardLocked() {
	if s.file != nil { _ = s.file.Close(); s.file = nil }
	if s.path != "" { _ = os.Remove(s.path) }
}

var errTooManyUploads = errors.New("too many concurrent uploads")

func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil { return "", err }
	return hex.EncodeToString(b[:]), nil
}
