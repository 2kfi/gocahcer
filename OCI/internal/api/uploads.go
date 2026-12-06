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

// errUploadNotFound is returned for an unknown or expired upload session.
var errUploadNotFound = errors.New("upload session not found")

// errUploadWrongRepo is returned when a session id is presented against a
// different repository than it was created for.
var errUploadWrongRepo = errors.New("upload session belongs to another repository")

// uploadSession is one in-progress blob upload.
//
// The distribution spec's upload protocol is stateful: a client may open a
// session, send the blob in chunks across many requests, and only then finalize
// it. Sessions therefore have to outlive a single request, which means they
// need their own lifetime management.
type uploadSession struct {
	id   string
	repo string
	file *os.File
	path string
	size int64
	// offset is the number of bytes durably written. Docker resumes from here
	// after a dropped connection.
	offset    int64
	createdAt time.Time
	updatedAt time.Time
}

// uploadStore tracks active upload sessions.
type uploadStore struct {
	mu       sync.Mutex
	sessions map[string]*uploadSession
	store    *store.Store
	log      *slog.Logger

	// maxSessions bounds how many concurrent uploads are tracked, so a client
	// that opens sessions and abandons them cannot exhaust memory or inodes.
	maxSessions int
	// maxSessionAge is how long an untouched session survives.
	maxSessionAge time.Duration
	// maxBlobBytes caps a single uploaded blob, 0 for unlimited.
	maxBlobBytes int64
}

func newUploadStore(st *store.Store, log *slog.Logger, maxSessions int, maxAge time.Duration, maxBlobBytes int64) *uploadStore {
	if log == nil {
		log = slog.Default()
	}
	if maxSessions <= 0 {
		maxSessions = 256
	}
	if maxAge <= 0 {
		maxAge = 24 * time.Hour
	}
	return &uploadStore{
		sessions:      make(map[string]*uploadSession),
		store:         st,
		log:           log,
		maxSessions:   maxSessions,
		maxSessionAge: maxAge,
		maxBlobBytes:  maxBlobBytes,
	}
}

// Start opens a new upload session and returns its identifier.
//
// The bytes go to a temporary file rather than into memory: a layer can be
// gigabytes, and the client may take minutes to send it.
func (u *uploadStore) Start(repo string) (*uploadSession, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.expireLocked()

	if len(u.sessions) >= u.maxSessions {
		return nil, fmt.Errorf("%w: %d uploads already in progress", errTooManyUploads, len(u.sessions))
	}

	id, err := randomID()
	if err != nil {
		return nil, err
	}

	f, err := os.CreateTemp(u.store.Root(), ".upload-*")
	if err != nil {
		return nil, fmt.Errorf("create upload temp file: %w", err)
	}

	now := time.Now()
	s := &uploadSession{
		id:        id,
		repo:      repo,
		file:      f,
		path:      f.Name(),
		createdAt: now,
		updatedAt: now,
	}
	u.sessions[id] = s
	return s, nil
}

// Get returns a live session, validating that it belongs to repo.
func (u *uploadStore) Get(id, repo string) (*uploadSession, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	s, ok := u.sessions[id]
	if !ok {
		return nil, errUploadNotFound
	}
	if s.repo != repo {
		// Without this check, knowing an id would let a client append to
		// someone else's upload.
		return nil, errUploadWrongRepo
	}
	if time.Since(s.updatedAt) > u.maxSessionAge {
		s.discardLocked()
		delete(u.sessions, id)
		return nil, errUploadNotFound
	}
	return s, nil
}

// Cancel aborts and removes a session.
func (u *uploadStore) Cancel(id string) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	s, ok := u.sessions[id]
	if !ok {
		return nil
	}
	s.discardLocked()
	delete(u.sessions, id)
	return nil
}

// Commit seals an upload into the blob store under the digest the client
// claimed.
//
// The digest is verified against the bytes actually received, not trusted. A
// client that claims one digest and sends different content gets an error
// rather than a poisoned cache entry.
func (u *uploadStore) Commit(id string, expected digestRef) (digest.Digest, int64, error) {
	u.mu.Lock()
	s, ok := u.sessions[id]
	if !ok {
		u.mu.Unlock()
		return "", 0, errUploadNotFound
	}

	f, err := s.file.Stat()
	if err != nil {
		u.mu.Unlock()
		return "", 0, err
	}
	if f.Size() != expected.size {
		size := f.Size()
		u.mu.Unlock()
		return "", 0, fmt.Errorf("upload is %d bytes but %d were declared", size, expected.size)
	}

	// Seek to the start so the verification reads what we stored.
	if _, err := s.file.Seek(0, 0); err != nil {
		u.mu.Unlock()
		return "", 0, err
	}
	actual, err := digestOfReader(s.file)
	if err != nil {
		u.mu.Unlock()
		return "", 0, err
	}
	if actual != expected.digest {
		u.mu.Unlock()
		u.Cancel(id)
		// Tagged so the caller can answer 400 rather than 500: the bytes are
		// wrong, which is the client's problem, not a server fault.
		return "", 0, fmt.Errorf("%w: upload hashes to %s but %s was declared",
			store.ErrDigestMismatch, actual, expected.digest)
	}

	u.mu.Unlock()

	// Commit through the store so the bytes land atomically, exactly as a
	// fetched blob would.
	committed, err := u.store.CommitUploadFile(expected.digest, s.path)
	size := f.Size()
	if err != nil {
		_ = u.Cancel(id)
		return "", 0, err
	}
	if err := u.Cancel(id); err != nil {
		u.log.Debug("could not remove upload temp file", "err", err)
	}
	return committed, size, nil
}

// expireLocked drops sessions that have gone untouched for too long.
func (u *uploadStore) expireLocked() {
	cutoff := time.Now().Add(-u.maxSessionAge)
	for id, s := range u.sessions {
		if s.updatedAt.Before(cutoff) {
			s.discardLocked()
			delete(u.sessions, id)
		}
	}
}

// Sweep removes expired sessions. Called periodically by the server.
func (u *uploadStore) Sweep() {
	u.mu.Lock()
	defer u.mu.Unlock()
	before := len(u.sessions)
	u.expireLocked()
	if n := before - len(u.sessions); n > 0 {
		u.log.Debug("expired upload sessions", "count", n)
	}
}

// Count returns the number of active sessions.
func (u *uploadStore) Count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.sessions)
}

func (s *uploadSession) discardLocked() {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	if s.path != "" {
		os.Remove(s.path)
	}
}

// errTooManyUploads is returned when the session limit is hit.
var errTooManyUploads = errors.New("too many concurrent uploads")

// randomID returns a random upload session identifier.
func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
