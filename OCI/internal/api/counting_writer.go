package api

import (
	"io"
	"net/http"
)

// countingWriter records the status code and the number of body bytes actually
// sent.
//
// The obvious alternative, reading the blob's size after the fact, is wrong:
// a Range request sends only the requested window, a conditional request may
// send a 304 with no body at all, and a HEAD sends nothing. Reporting the full
// blob size in those cases would make cache statistics claim savings that never
// happened, which is worse than having no statistics at all.
//
// The io.ReaderFrom implementation is the reason this is not a plain wrapper.
// http.ServeContent reaches for it to use sendfile, and a wrapper without it
// silently forces a userspace copy for every byte of every layer, which would
// undo a large part of what this server exists to avoid.
type countingWriter struct {
	http.ResponseWriter
	status  int
	written int64
}

// WriteHeader records the first status code written.
func (c *countingWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
	c.ResponseWriter.WriteHeader(code)
}

// Write counts the bytes handed to the underlying writer.
func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.written += int64(n)
	return n, err
}

// ReadFrom preserves the zero-copy path where the underlying writer supports
// it, and counts the bytes either way.
func (c *countingWriter) ReadFrom(r io.Reader) (int64, error) {
	var (
		n   int64
		err error
	)
	if rf, ok := c.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(r)
	} else {
		// Pass the embedded writer, not c, so io.Copy cannot re-enter Write and
		// double-count.
		n, err = io.Copy(c.ResponseWriter, r)
	}
	c.written += n
	return n, err
}

// Flush forwards to the underlying writer when it supports flushing, so
// streaming responses are not delayed by buffering in a proxy in front.
func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

var (
	_ io.Writer     = (*countingWriter)(nil)
	_ io.ReaderFrom = (*countingWriter)(nil)
	_ http.Flusher  = (*countingWriter)(nil)
)
