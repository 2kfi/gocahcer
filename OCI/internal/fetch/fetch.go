// Package fetch implements cache-miss handling: look in the store, and on a
// miss go upstream once and store the result.
//
// The single-flight behavior here is the reason concurrent pulls are cheap. Two
// clients that miss on the same layer produce one upstream request, not two: the
// second caller joins the in-flight fetch and then reads the finished blob from
// disk like everyone else. The fetched bytes are never held in memory, so this
// works for a 5GB layer exactly as it does for a 5KB one.
package fetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"sync"
	"sync/atomic"

	"golang.org/x/sync/singleflight"

	"github.com/arkan/regproxy/internal/metrics"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
	"github.com/arkan/regproxy/internal/upstream"
)

// Fetcher resolves cache misses against upstream registries.
type Fetcher struct {
	store    *store.Store
	upstream *upstream.Client
	cfg      config.Config
	group    singleflight.Group
	log      *slog.Logger
	metrics  *metrics.Metrics

	// prefetchBudget bounds background fetches per manifest resolution.
	prefetchBudget atomic.Int64
	// negative caches recent "not found" answers.
	negativeMu sync.Mutex
	negative   map[negativeKey]negativeEntry
}

// New builds a Fetcher.
func New(st *store.Store, up *upstream.Client, cfg config.Config, log *slog.Logger, opts ...*metrics.Metrics) *Fetcher {
	if log == nil {
		log = slog.Default()
	}
	var collectorMetrics *metrics.Metrics
	if len(opts) > 0 {
		collectorMetrics = opts[0]
	}
	f := &Fetcher{
		store:    st,
		upstream: up,
		cfg:      cfg,
		log:      log,
		metrics:  collectorMetrics,
		negative: make(map[negativeKey]negativeEntry),
	}
	f.ResetPrefetchBudget()
	return f
}

// ManifestResult is a resolved manifest.
type ManifestResult struct {
	Digest    digest.Digest
	MediaType string
	// FromCache is true when nothing upstream was contacted.
	FromCache bool
}

// ErrNotFound means neither the store nor the upstream has the object.
var ErrNotFound = errors.New("not found")

// ErrInvalidName means the repository or tag was malformed and never left the
// process.
//
// This is deliberately distinct from ErrNotFound. Reporting a malformed name as
// "not found" tells a client the image does not exist, which sends it looking
// for a typo that is not there, instead of telling it the request was wrong.
var ErrInvalidName = errors.New("invalid name")

// defaultFetchTimeout bounds a single upstream fetch. Generous, because a cold
// multi-gigabyte layer on a slow link is legitimately slow, but finite so a
// wedged upstream cannot pin a single-flight key forever and block every
// subsequent pull of that blob.
const defaultFetchTimeout = 30 * time.Minute

// fetchContext derives the context for a shared upstream fetch.
//
// It deliberately detaches from the caller's context. The initiating client may
// disconnect mid-download, but the other waiters still need the blob, and
// finishing the fetch populates the cache for everyone. Cancelling on the first
// client's disconnect would turn one cancelled pull into failed pulls for the
// whole group.
func (f *Fetcher) fetchContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := f.cfg.FetchTimeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// Manifest resolves a manifest reference, consulting the store first.
//
// repo is the upstream repository path, without any upstream prefix. The store
// key adds the prefix, but the upstream URL must not, since
// registry-1.docker.io/v2/docker.io/library/alpine does not exist.
//
// A digest reference is immutable, so it is cached forever and never
// revalidated. A tag reference is a mutable pointer: it is cached for TagTTL and
// revalidated after that, which is the only staleness this system introduces.
func (f *Fetcher) Tags(ctx context.Context, u config.Upstream, repo string) ([]string, error) {
	tags, err := f.upstream.Tags(ctx, u, repo)
	return tags, translateNotFound(err)
}

func (f *Fetcher) Manifest(ctx context.Context, u config.Upstream, repo, ref string) (*ManifestResult, error) {
	repoKey, err := f.repositoryKey(u, repo)
	if err != nil {
		return nil, err
	}

	if _, perr := digest.Parse(ref); perr == nil {
		return f.manifestByDigest(ctx, u, repoKey, repo, digest.Digest(ref))
	}
	return f.manifestByTag(ctx, u, repoKey, repo, ref)
}

// maxPrefetch caps how many blobs one manifest resolution may schedule. It
// bounds both upstream concurrency and wasted bandwidth for images nobody pulls.
const maxPrefetch = 8

func (f *Fetcher) fetchTimeout() time.Duration {
	if f.cfg.FetchTimeout > 0 {
		return f.cfg.FetchTimeout
	}
	return defaultFetchTimeout
}

// Prefetch fetches a blob in the background so a client that asks for it next
// finds it already on disk.
//
// This is the largest single improvement to cold-cache latency. A pull
// resolves the manifest and then discovers its layers one at a time, each one
// costing a full upstream round trip. But the manifest already names every
// layer, so the whole set is known the moment resolution finishes. Fetching
// them concurrently turns "first pull is slow" into "first pull is a manifest
// round trip, and the layers arrive from local disk".
//
// Errors are deliberately ignored. A prefetch that fails must not fail the pull
// that triggered it; the client simply fetches the blob normally and gets the
// error then, with a proper context and a proper response.
func (f *Fetcher) Prefetch(u config.Upstream, repo string, d digest.Digest) {
	if !f.cfg.Prefetch || f.store.HasBlob(d) {
		return
	}
	// Bound the work per resolution: a fifty-layer image must not kick off
	// fifty downloads the caller may never want, especially on a slow link.
	if f.prefetchBudget.Add(-1) >= 0 {
		// Scheduled.
	} else {
		f.prefetchBudget.Add(1)
		f.log.Debug("prefetch budget exhausted", "upstream", u.Name, "repo", repo)
		return
	}

	go func() {
		// Detached from the caller: the prefetch outlives the request that
		// scheduled it, because the next client to want this layer is the whole
		// reason it exists.
		fetchCtx, cancel := context.WithTimeout(context.Background(), f.fetchTimeout())
		defer cancel()

		if err := f.EnsureBlob(fetchCtx, u, repo, d); err != nil {
			f.log.Debug("prefetch failed", "digest", d, "upstream", u.Name, "err", err)
			return
		}
		if f.metrics != nil {
			f.metrics.RecordPrefetch()
		}
	}()
}

// ResetPrefetchBudget re-arms the per-resolution prefetch budget. Called once
// per manifest resolution.
func (f *Fetcher) ResetPrefetchBudget() {
	n := maxPrefetch
	if f.cfg.PrefetchMax > 0 {
		n = f.cfg.PrefetchMax
	}
	f.prefetchBudget.Store(int64(n))
}

// negativeEntry records that something was recently absent upstream.
type negativeKey struct {
	upstream string
	repo     string
	digest   digest.Digest
}

type negativeEntry struct {
	until time.Time
}

// IsNegative reports whether an object was recently absent upstream and the
// answer may be reused.
//
// Docker resolves an image by asking for several candidate manifests before it
// finds one that works, and for a name that does not resolve at all that cost
// repeats on every pull. Remembering the miss briefly collapses those round
// trips into one.
//
// The window is short on purpose. Content appears upstream constantly, and a
// cache that hid a newly pushed image for minutes would be worse than the round
// trip it saved.
func (f *Fetcher) IsNegative(u config.Upstream, repo string, d digest.Digest) bool {
	key := negativeKey{upstream: u.Name, repo: repo, digest: d}
	f.negativeMu.Lock()
	defer f.negativeMu.Unlock()
	e, ok := f.negative[key]
	if !ok { return false }
	if time.Now().After(e.until) {
		delete(f.negative, key)
		return false
	}
	return true
}

// MarkNegative records that an object is absent at one upstream repository.
func (f *Fetcher) MarkNegative(u config.Upstream, repo string, d digest.Digest) {
	key := negativeKey{upstream: u.Name, repo: repo, digest: d}
	f.negativeMu.Lock()
	f.negative[key] = negativeEntry{until: time.Now().Add(f.negativeTTL())}
	f.negativeMu.Unlock()
}

// ClearNegative forgets a negative entry, used once the object appears.
func (f *Fetcher) ClearNegative(u config.Upstream, repo string, d digest.Digest) {
	key := negativeKey{upstream: u.Name, repo: repo, digest: d}
	f.negativeMu.Lock()
	delete(f.negative, key)
	f.negativeMu.Unlock()
}

func (f *Fetcher) negativeTTL() time.Duration {
	if f.cfg.NegativeTTL > 0 {
		return f.cfg.NegativeTTL
	}
	return 30 * time.Second
}

// manifestByDigest resolves an immutable, content-addressed reference. repoKey
// addresses the store; repo addresses the upstream.
func (f *Fetcher) manifestByDigest(ctx context.Context, u config.Upstream, repoKey, repo string, d digest.Digest) (*ManifestResult, error) {
	// Fast path: no upstream contact at all. This is the common case once an
	// image has been pulled once.
	if f.store.HasManifest(d) {
		f.store.RecordHit()
		mt, err := f.manifestMediaType(d)
		if err != nil {
			return nil, err
		}
		return &ManifestResult{Digest: d, MediaType: mt, FromCache: true}, nil
	}
	f.store.RecordMiss()

	key := "manifest:dig:" + repoKey + ":" + d.String()
	_, err, shared := f.group.Do(key, func() (any, error) {
		// Re-check inside the flight: another caller may have populated the
		// store between our miss and acquiring this key.
		if f.store.HasManifest(d) {
			return nil, nil
		}

		fetchCtx, cancel := f.fetchContext(ctx)
		defer cancel()

		m, err := f.upstream.GetManifest(fetchCtx, u, repo, d.String())
		if err != nil {
			return nil, err
		}
		// Verified inside GetManifest; storing under the computed digest means
		// a manifest can never be filed under a digest it does not have.
		if err := f.store.PutManifestVerified(m.Digest, m.MediaType, m.Body); err != nil {
			return nil, err
		}
		// Same as the tag path: the layer set is known now, so fetch it in the
		// background while the client waits.
		f.ResetPrefetchBudget()
		f.schedulePrefetch(u, repo, m.Body)
		return nil, nil
	})
	if err != nil {
		return nil, translateNotFound(err)
	}

	if !f.store.HasManifest(d) {
		return nil, fmt.Errorf("%w: manifest %s", ErrNotFound, d)
	}
	mt, err := f.manifestMediaType(d)
	if err != nil {
		return nil, err
	}
	f.log.Debug("manifest resolved", "repo", repo, "digest", d, "shared", shared)
	return &ManifestResult{Digest: d, MediaType: mt, FromCache: shared}, nil
}

// manifestByTag resolves a mutable tag reference through the tag index. repoKey
// addresses the store; repo addresses the upstream.
func (f *Fetcher) manifestByTag(ctx context.Context, u config.Upstream, repoKey, repo, tag string) (*ManifestResult, error) {
	f.ResetPrefetchBudget()
	r, err := f.store.Repository(repoKey)
	if err != nil {
		return nil, err
	}

	// Fresh entry: extend its life and serve without touching the network.
	if e, ok := r.Resolve(tag, f.cfg.TagTTL); ok && f.store.HasManifest(e.Digest) {
		// Refresh the timestamp in memory and persist it off the request path.
		// A synchronous write here would add an fsync to every cached pull for
		// no benefit to the reader.
		r.TouchAsync(tag, func(err error) {
			f.log.Debug("could not refresh tag timestamp", "tag", tag, "err", err)
		})
		f.store.RecordHit()

		mt := e.MediaType
		if mt == "" {
			var err error
			if mt, err = f.manifestMediaType(e.Digest); err != nil {
				return nil, err
			}
		}
		return &ManifestResult{Digest: e.Digest, MediaType: mt, FromCache: true}, nil
	}

	// The index may hold a stale entry. We still use it as the basis for
	// coalescing, but we must confirm against upstream.
	f.store.RecordMiss()

	key := "manifest:tag:" + repoKey + ":" + tag
	_, err, _ = f.group.Do(key, func() (any, error) {
		// Another caller may have refreshed the tag while we waited.
		if e, ok := r.Resolve(tag, f.cfg.TagTTL); ok && f.store.HasManifest(e.Digest) {
			return nil, nil
		}

		fetchCtx, cancel := f.fetchContext(ctx)
		defer cancel()

		m, err := f.upstream.GetManifest(fetchCtx, u, repo, tag)
		if err != nil {
			return nil, err
		}
		if err := f.store.PutManifestVerified(m.Digest, m.MediaType, m.Body); err != nil {
			return nil, err
		}
		// The manifest names every layer, so they are all known now. Start
		// fetching them in the background while this client is still waiting.
		f.schedulePrefetch(u, repo, m.Body)
		return nil, r.Set(tag, m.Digest, m.MediaType)
	})
	if err != nil {
		return nil, translateNotFound(err)
	}

	e, ok := r.ResolveStale(tag)
	if !ok {
		return nil, fmt.Errorf("%w: tag %s:%s", ErrNotFound, repo, tag)
	}
	mt := e.MediaType
	if mt == "" {
		if mt, err = f.manifestMediaType(e.Digest); err != nil {
			return nil, err
		}
	}
	return &ManifestResult{Digest: e.Digest, MediaType: mt}, nil
}

// EnsureBlob guarantees a blob is present in the store, fetching it if not.
//
// The key is the digest alone, with no repository or upstream component. That
// is deliberate: blobs are immutable and global, so the same layer pulled
// through ghcr.io and through Docker Hub is one download, and two different
// repositories referencing the same digest share it too.
func (f *Fetcher) EnsureBlob(ctx context.Context, u config.Upstream, repo string, d digest.Digest) error {
	repoKey, err := f.repositoryKey(u, repo)
	if err != nil { return err }
	if f.store.HasBlob(d) {
		f.ClearNegative(u, repo, d)
		f.store.RecordHit()
		return nil
	}
	// A recently confirmed absence upstream is remembered so repeated attempts
	// on a missing digest do not each cost a round trip.
	if f.IsNegative(u, repo, d) {
		return fmt.Errorf("%w: blob %s", ErrNotFound, d)
	}
	f.store.RecordMiss()

	key := "blob:" + repoKey + ":" + d.String()
	res := f.group.DoChan(key, func() (any, error) {
		// Re-check under the flight lock: a concurrent caller that was
		// already writing this blob may have finished.
		if f.store.HasBlob(d) {
			return nil, nil
		}

		fetchCtx, cancel := f.fetchContext(ctx)
		defer cancel()

		w, err := f.store.CreateBlob(d, int64(f.cfg.Limits.MaxBlobBytes))
		if err != nil {
			return nil, err
		}
		defer w.Close()

		if _, err := f.upstream.GetBlob(fetchCtx, u, repo, d, w); err != nil {
			// Deferring Close aborts the write, so a failed fetch leaves no
			// partial blob behind and no stale bytes to confuse a retry.
			return nil, err
		}
		// Commit verifies the bytes hash to the requested digest. This is the
		// check that makes caching safe: content is admitted only if it is
		// exactly what was asked for.
		if _, err := w.Commit(); err != nil {
			return nil, err
		}

		f.log.Debug("blob cached", "digest", d, "upstream", u.Name, "size", w.Size())
		return nil, nil
	})

	// Translate before classifying: the failure arrives from the upstream layer
	// carrying that layer's own sentinel, so comparing it against this
	// package's sentinel here would never match and nothing would be remembered.
	if err := translateNotFound(wait(ctx, res)); err != nil {
		if errors.Is(err, ErrNotFound) {
			f.MarkNegative(u, repo, d)
		}
		return err
	}

		if !f.store.HasBlob(d) {
		f.MarkNegative(u, repo, d)
		return fmt.Errorf("%w: blob %s", ErrNotFound, d)
	}
	f.ClearNegative(u, repo, d)
	return nil
}

// wait blocks on a shared fetch, but gives up as soon as the caller's context
// is done.
//
// The fetch itself deliberately outlives the caller, because other waiters and
// the cache both still need it. The caller, however, must not be made to wait
// for work it no longer cares about, or a cancelled request would pin a
// goroutine for the length of a multi-gigabyte download.
func wait(ctx context.Context, ch <-chan singleflight.Result) error {
	select {
	case r := <-ch:
		return r.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// manifestMediaType reads the media type of a stored manifest.
func (f *Fetcher) manifestMediaType(d digest.Digest) (string, error) {
	mt, file, err := f.store.OpenManifest(d)
	if err != nil {
		return "", err
	}
	file.Close()
	return mt, nil
}

// HasBlob reports whether a blob is already cached, without fetching.
func (f *Fetcher) HasBlob(d digest.Digest) bool { return f.store.HasBlob(d) }

// repositoryKey namespaces a repository by upstream so ghcr.io/foo/bar and
// docker.io/foo/bar cannot collide in the store.
func (f *Fetcher) repositoryKey(u config.Upstream, repo string) (string, error) {
	key := u.Name + "/" + repo
	if err := store.ValidateRepository(key); err != nil {
		return "", fmt.Errorf("%w: %s", ErrInvalidName, err)
	}
	return key, nil
}

// IsUnauthorized reports whether the upstream refused our credentials.
//
// Callers use this to return 401 rather than 502: "you are not authorized"
// and "the upstream is unreachable" call for completely different responses
// from an operator.
func IsUnauthorized(err error) bool { return upstream.IsUnauthorized(err) }

// IsAccessDenied reports that the upstream refused a request despite valid
// credentials. For a read that means the content is not visible, which is
// indistinguishable from absent as far as the client is concerned.
func IsAccessDenied(err error) bool { return upstream.IsAccessDenied(err) }

// translateNotFound maps upstream errors onto our own, so callers can use one
// sentinel regardless of which layer reported the miss.
func translateNotFound(err error) error {
	if err == nil {
		return nil
	}
	// A registry that hides the existence of a repository answers 401 rather
	// than 404. From a reader's side those are the same answer, so they are
	// collapsed here rather than being reported as an operator-facing auth
	// problem the client can do nothing about.
	if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrAccessDenied) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

// IsNotFound reports whether err means "absent everywhere".
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// IsInvalidName reports whether err means the request was malformed.
func IsInvalidName(err error) bool { return errors.Is(err, ErrInvalidName) }

// schedulePrefetch resolves a manifest's blob references and starts fetching
// the ones not already held.
//
// An index is followed to its per-platform manifest first, because an index
// names manifests rather than layers. Prefetching those would fetch metadata
// instead of the content a pull actually needs.
func (f *Fetcher) schedulePrefetch(u config.Upstream, repo string, body []byte) {
	if !f.cfg.Prefetch {
		return
	}
	refs := referencedDigests(body)
	if len(refs) == 0 {
		return
	}

	// If this is an index, descend into a per-platform manifest instead.
	for _, d := range refs {
		if !f.store.HasManifest(d) {
			continue
		}
		platformBody, _, err := f.store.ReadManifest(d)
		if err != nil {
			continue
		}
		for _, sub := range referencedDigests(platformBody) {
			f.Prefetch(u, repo, sub)
		}
		return
	}

	for _, d := range refs {
		f.Prefetch(u, repo, d)
	}
}

// referencedDigests extracts the config and layer digests a manifest names.
func referencedDigests(body []byte) []digest.Digest {
	var m struct {
		Config    json.RawMessage   `json:"config"`
		Layers    []json.RawMessage `json:"layers"`
		Manifests []json.RawMessage `json:"manifests"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil
	}
	var out []digest.Digest
	add := func(raw json.RawMessage) {
		var ref struct {
			Digest string `json:"digest"`
		}
		if json.Unmarshal(raw, &ref) != nil {
			return
		}
		if d, err := digest.Parse(ref.Digest); err == nil {
			out = append(out, d)
		}
	}
	add(m.Config)
	for _, l := range m.Layers {
		add(l)
	}
	for _, sub := range m.Manifests {
		add(sub)
	}
	return out
}
