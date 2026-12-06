package store

import (
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	"github.com/arkan/regproxy/internal/digest"
)

// BlobWriter incrementally writes a blob to the store, verifying as it goes.
//
// The expected digest is supplied up front because the caller usually knows it
// already, having read it from the request path. Verification happens at Commit
// against the bytes actually written, not against any earlier claim, so a
// truncated or substituted upstream response cannot enter the store.
//
// A BlobWriter is not safe for concurrent use.
type BlobWriter struct {
	store    *Store
	file     *os.File
	tmpPath  string
	expected digest.Digest

	h       hash.Hash
	written int64
	maxSize int64

	committed bool
	closed    bool
}

// CreateBlob starts writing a blob whose content must hash to expected.
//
// maxSize caps the number of bytes accepted; pass 0 for no limit. The limit is
// enforced during Write rather than after, so an oversized upstream cannot
// fill the disk before it is rejected.
func (s *Store) CreateBlob(expected digest.Digest, maxSize int64) (*BlobWriter, error) {
	if err := expected.Validate(); err != nil {
		return nil, err
	}
	dir := filepath.Dir(s.blobPath(expected))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return nil, err
	}
	return &BlobWriter{
		store:    s,
		file:     f,
		tmpPath:  f.Name(),
		expected: expected,
		h:        digest.New(),
		maxSize:  maxSize,
	}, nil
}

// Write buffers bytes into the blob and advances the running digest.
func (w *BlobWriter) Write(p []byte) (int, error) {
	if w.committed || w.closed {
		return 0, fmt.Errorf("%w: blob writer is closed", os.ErrClosed)
	}
	if w.maxSize > 0 && w.written+int64(len(p)) > w.maxSize {
		return 0, fmt.Errorf("%w: %d bytes exceeds limit of %d", ErrTooLarge, w.written+int64(len(p)), w.maxSize)
	}
	n, err := w.file.Write(p)
	if n > 0 {
		w.h.Write(p[:n])
		w.written += int64(n)
	}
	if err != nil {
		return n, err
	}
	// A short write with no error violates the io.Writer contract and would
	// silently truncate the blob, so treat it as a failure.
	if n != len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

// Digest returns the digest of everything written so far. It is not final
// until Commit returns successfully.
func (w *BlobWriter) Digest() digest.Digest {
	return digest.Digest(w.expected.Algorithm() + digest.DigestSeparator + fmt.Sprintf("%x", w.h.Sum(nil)))
}

// Size returns the number of bytes written so far.
func (w *BlobWriter) Size() int64 { return w.written }

// Commit seals the blob: it verifies the digest, flushes to disk, and atomically
// moves the object into place. On any error the blob is left absent, and the
// temporary file is removed.
func (w *BlobWriter) Commit() (digest.Digest, error) {
	if w.committed {
		return w.expected, fmt.Errorf("%w: blob already committed", os.ErrInvalid)
	}
	if w.closed {
		return "", fmt.Errorf("%w: blob writer is closed", os.ErrClosed)
	}

	got := w.Digest()
	if got != w.expected {
		w.Abort()
		return "", fmt.Errorf("%w: wrote %d bytes hashing to %s, expected %s",
			ErrDigestMismatch, w.written, got, w.expected)
	}

	if err := w.file.Sync(); err != nil {
		w.Abort()
		return "", err
	}
	if err := w.file.Close(); err != nil {
		w.file = nil
		w.Abort()
		return "", err
	}
	w.file = nil
	w.closed = true

	final := w.store.blobPath(w.expected)
	if err := os.Rename(w.tmpPath, final); err != nil {
		w.Abort()
		return "", err
	}
	if err := syncDir(filepath.Dir(final)); err != nil {
		// The blob is in place and valid; a failure to fsync the directory only
		// weakens durability across power loss, so report it but keep the blob.
		return w.expected, fmt.Errorf("blob committed but directory sync failed: %w", err)
	}

	w.committed = true
	w.store.RecordFetched(w.written)
	return w.expected, nil
}

// Abort discards the write and removes the temporary file. It is safe to call
// after Commit, where it does nothing.
func (w *BlobWriter) Abort() {
	if w.committed {
		return
	}
	if w.file != nil {
		w.file.Close()
		w.file = nil
	}
	if w.tmpPath != "" {
		os.Remove(w.tmpPath)
	}
	w.closed = true
}

// Close aborts an uncommitted write and cleans up the temporary file, so a
// caller can use defer w.Close() and be correct whether it commits or not.
// Closing after a successful Commit is a no-op.
func (w *BlobWriter) Close() error {
	if w.committed {
		return nil
	}
	w.Abort()
	return nil
}

// Ensure the writer satisfies the interfaces callers expect.
var (
	_ io.WriteCloser = (*BlobWriter)(nil)
)
