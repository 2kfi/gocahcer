// Package metrics exposes Prometheus-format counters about the cache.
//
// Hand-rolled rather than pulling in a client library: the registry's metric
// surface is small and fixed, and the exposition format is a handful of lines.
// A dependency would be more code to audit than the output it produces.
package metrics

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
)

// Metrics collects and renders cache statistics.
type Metrics struct {
	store *store.Store

	upstreamRequests atomic.Int64
	upstreamBytes    atomic.Int64
	upstreamErrors   atomic.Int64
	upstreamRetries  atomic.Int64
	authFailures     atomic.Int64
	gcRuns           atomic.Int64
	gcBytesReclaimed atomic.Int64
	gcBlobsRemoved   atomic.Int64
	prefetched       atomic.Int64
}

// New builds a Metrics collector over a store.
func New(st *store.Store) *Metrics { return &Metrics{store: st} }

// RecordUpstreamRequest notes one completed upstream fetch.
func (m *Metrics) RecordUpstreamRequest(bytes int64, err error) {
	m.upstreamRequests.Add(1)
	if bytes > 0 {
		m.upstreamBytes.Add(bytes)
	}
	if err != nil {
		m.upstreamErrors.Add(1)
	}
}

// RecordUpstreamRetry notes one retried upstream request.
func (m *Metrics) RecordUpstreamRetry() { m.upstreamRetries.Add(1) }

// RecordAuthFailure notes one rejected write attempt.
func (m *Metrics) RecordAuthFailure() { m.authFailures.Add(1) }

// RecordGC notes one collection pass.
func (m *Metrics) RecordGC(blobsRemoved int, bytesReclaimed int64) {
	m.gcRuns.Add(1)
	m.gcBlobsRemoved.Add(int64(blobsRemoved))
	m.gcBytesReclaimed.Add(bytesReclaimed)
}

// RecordPrefetch notes a blob fetched ahead of a client request.
func (m *Metrics) RecordPrefetch() { m.prefetched.Add(1) }

// Handler serves the metrics endpoint.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if _, err := w.Write([]byte(m.Render())); err != nil {
			return
		}
	})
}

// Render produces the Prometheus exposition text.
func (m *Metrics) Render() string {
	var b strings.Builder

	s := m.store.Stats()
	usage, usageErr := m.store.DiskUsage()
	blobBytes, manifestBytes, _ := m.store.UsageBreakdown()
	blobs, manifests := countBlobs(m.store)

	hitRatio := 0.0
	if total := s.BlobHits + s.BlobMisses; total > 0 {
		hitRatio = float64(s.BlobHits) / float64(total)
	}

	metric := func(name, help, typ string, value any) {
		fmt.Fprintf(&b, "# HELP %s %s\n", name, help)
		fmt.Fprintf(&b, "# TYPE %s %s\n", name, typ)
		fmt.Fprintf(&b, "%s %v\n", name, value)
	}

	metric("regproxy_blob_cache_hit_ratio",
		"Fraction of blob requests served from the local store.", "gauge", hitRatio)
	metric("regproxy_blob_cache_hits_total",
		"Blob requests served from the local store.", "counter", s.BlobHits)
	metric("regproxy_blob_cache_misses_total",
		"Blob requests that had to be fetched.", "counter", s.BlobMisses)
	metric("regproxy_blob_bytes_served_total",
		"Body bytes sent to clients from the store.", "counter", s.BytesServed)
	metric("regproxy_blob_bytes_fetched_total",
		"Bytes downloaded from upstream and stored.", "counter", s.BytesFetched)

	metric("regproxy_store_bytes",
		"Total bytes held by the store.", "gauge", usageOrZero(usage, usageErr))
	metric("regproxy_store_blob_bytes", "Bytes held in blobs.", "gauge", blobBytes)
	metric("regproxy_store_manifest_bytes", "Bytes held in manifests and indexes.", "gauge", manifestBytes)
	metric("regproxy_store_blobs", "Number of blobs stored.", "gauge", blobs)
	metric("regproxy_store_manifests", "Number of manifests stored.", "gauge", manifests)

	metric("regproxy_upstream_requests_total",
		"Requests sent to upstream registries.", "counter", m.upstreamRequests.Load())
	metric("regproxy_upstream_bytes_total",
		"Bytes received from upstream registries.", "counter", m.upstreamBytes.Load())
	metric("regproxy_upstream_errors_total",
		"Upstream requests that ended in an error.", "counter", m.upstreamErrors.Load())
	metric("regproxy_upstream_retries_total",
		"Upstream requests retried after a transient failure.", "counter", m.upstreamRetries.Load())
	metric("regproxy_prefetched_blobs_total",
		"Blobs fetched ahead of a client request.", "counter", m.prefetched.Load())

	metric("regproxy_gc_runs_total", "Garbage collection passes.", "counter", m.gcRuns.Load())
	metric("regproxy_gc_blobs_removed_total",
		"Blobs removed by garbage collection.", "counter", m.gcBlobsRemoved.Load())
	metric("regproxy_gc_bytes_reclaimed_total",
		"Bytes reclaimed by garbage collection.", "counter", m.gcBytesReclaimed.Load())

	metric("regproxy_auth_failures_total",
		"Rejected write attempts.", "counter", m.authFailures.Load())

	return b.String()
}

func usageOrZero(v int64, err error) int64 {
	if err != nil {
		return 0
	}
	return v
}

// countBlobs reports how many blobs and manifests are stored.
//
// A directory walk per scrape is acceptable here: the scrape interval is
// seconds, the walk touches inodes rather than file contents, and doing it on
// demand avoids keeping a count that can silently drift out of date.
func countBlobs(st *store.Store) (blobs, manifests int) {
	_ = st.WalkBlobs(func(digest.Digest, int64) error {
		blobs++
		return nil
	})
	_ = st.WalkManifests(func(digest.Digest) error {
		manifests++
		return nil
	})
	return blobs, manifests
}
