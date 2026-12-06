package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// writeFileAtomic writes the full contents of r to path via a temporary file
// in the same directory, then renames it into place.
//
// The rename is the only externally visible step: before it, the destination
// does not exist; after it, the destination is complete. A crash at any point
// leaves either the previous contents or nothing, never a partial file.
func writeFileAtomic(path string, r io.Reader) (int64, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}

	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()

	// Any failure past this point must not leave the temp file behind.
	defer func() {
		if f != nil {
			f.Close()
		}
		os.Remove(tmp)
	}()

	n, err := io.Copy(f, r)
	if err != nil {
		return n, err
	}

	// Data must be durable before the rename is made visible, otherwise a
	// power loss could leave the name pointing at empty or partial content.
	if err := f.Sync(); err != nil {
		return n, err
	}
	if err := f.Close(); err != nil {
		return n, err
	}
	f = nil

	if err := os.Rename(tmp, path); err != nil {
		return n, err
	}
	if err := syncDir(dir); err != nil {
		return n, err
	}
	return n, nil
}

// writeFileAtomicBytes is writeFileAtomic for an in-memory payload.
func writeFileAtomicBytes(path string, data []byte) error {
	_, err := writeFileAtomic(path, bytes.NewReader(data))
	return err
}

// syncDir fsyncs a directory so that a rename within it survives a power loss.
//
// Some filesystems cannot fsync a directory at all. That weakens durability but
// does not affect correctness, so it is tolerated rather than fatal; failing the
// write here would mean discarding a blob that is already safely on disk.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		if errors.Is(err, os.ErrInvalid) || errors.Is(err, syscall.EINVAL) {
			return nil
		}
		return err
	}
	return nil
}
