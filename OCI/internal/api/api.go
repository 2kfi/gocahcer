// Package api implements the OCI Distribution API on top of the local store.
//
// This is the read path: everything is served from disk, and anything absent
// is reported as a miss rather than fetched. The upstream read-through and
// single-flight layers attach behind these same handlers, so adding them does
// not change the routing or response shaping done here.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/arkan/regproxy/internal/auth"
	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/fetch"
	"github.com/arkan/regproxy/internal/metrics"
	"github.com/arkan/regproxy/internal/route"
	"github.com/arkan/regproxy/internal/store"
)

// API serves the distribution API.
type API struct {
	store    *store.Store
	fetcher  *fetch.Fetcher
	router   *route.Upstreams
	cfg      config.Config
	upstream map[string]config.Upstream
	log      *slog.Logger

	// auth guards the write path. Reads are deliberately open; a registry that
	// requires a login to pull defeats the purpose of a shared cache.
	auth *auth.Authenticator
	// uploads tracks in-progress blob upload sessions.
	uploads *uploadStore
	// metrics records request outcomes. Optional.
	metrics *metrics.Metrics
	// now is injectable so upload bookkeeping can be tested without sleeping.
	now func() time.Time
}

// Options configures optional API behaviour.
type Options struct {
	// Auth enables the write path when non-nil.
	Auth *auth.Authenticator
	// Now overrides the clock, for tests.
	Now func() time.Time
	// Metrics records request outcomes. Optional.
	Metrics *metrics.Metrics
}

// New builds an API handler with no upstream fetcher, serving only from the
// store. Useful for testing pure local behaviour.
func New(st *store.Store, cfg config.Config, log *slog.Logger) *API {
	return NewWithFetcher(st, nil, cfg, log, Options{})
}

// NewWithFetcher builds an API handler. A nil fetcher disables upstream
// read-through.
func NewWithFetcher(st *store.Store, f *fetch.Fetcher, cfg config.Config, log *slog.Logger, opts Options) *API {
	ups := make(map[string]config.Upstream, len(cfg.Upstream))
	for _, u := range cfg.Upstream {
		ups[u.Name] = u
		for _, a := range u.PrefixAliases {
			ups[a] = u
		}
	}
	if log == nil {
		log = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	a := &API{
		store:    st,
		fetcher:  f,
		router:   route.NewUpstreams(cfg.DefaultUpstream, cfg.UpstreamNames()),
		cfg:      cfg,
		upstream: ups,
		log:      log,
		auth:     opts.Auth,
		now:      now,
		metrics:  opts.Metrics,
	}
	a.uploads = newUploadStore(st, log, 256, 24*time.Hour, int64(cfg.Limits.MaxBlobBytes))
	return a
}

// SweepUploads expires stale upload sessions. Called periodically by the
// server so an abandoned upload does not leave its temporary file on disk.
func (a *API) SweepUploads() { a.uploads.Sweep() }

// ActiveUploads returns the number of in-progress uploads.
func (a *API) ActiveUploads() int { return a.uploads.Count() }

// Handler returns the HTTP handler for the whole API.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", a.handleV2)
	mux.HandleFunc("/v2", a.handleV2)
	return mux
}

func (a *API) handleV2(w http.ResponseWriter, r *http.Request) {
	rt, err := a.router.Parse(r.URL.Path, r.URL.Query())
	if err != nil {
		var pe *route.ParseError
		if errors.As(err, &pe) {
			writeError(w, r, http.StatusNotFound, codeUnsupported, pe.Reason)
			return
		}
		writeError(w, r, http.StatusBadRequest, codeUnsupported, err.Error())
		return
	}

	switch rt.Kind {
	case route.KindBase:
		a.handleBase(w, r)
	case route.KindCatalog:
		a.handleCatalog(w, r)
	case route.KindTags:
		a.handleTags(w, r, rt)
	case route.KindManifest:
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			a.handleManifest(w, r, rt)
		case http.MethodPut, http.MethodDelete:
			a.handleManifestWrite(w, r, rt)
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
			writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "unsupported method on a manifest")
		}
	case route.KindBlob:
		// GET and HEAD read from the cache; PUT writes through it.
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			a.handleBlob(w, r, rt)
			return
		}
		a.handlePutBlob(w, r, rt)
	case route.KindUploadStart:
		a.handleUploadStart(w, r, rt)
	case route.KindUpload:
		a.handleUpload(w, r, rt)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported,
			"operation not supported by this endpoint")
	}
}

// handleBase is the /v2/ version check every client performs before anything
// else. Answering it with a Docker-Distribution-Api-Version header is what lets
// clients treat this server as a registry at all.
func (a *API) handleBase(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.WriteHeader(http.StatusOK)
}

type catalogResponse struct {
	RepositoryNames []string `json:"repositoryNames"`
}

func (a *API) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "catalog requires GET")
		return
	}
	names, err := a.store.Repositories()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "cannot list repositories")
		return
	}
	if names == nil {
		names = []string{}
	}

	// Spec requires lexical ordering.
	// Spec requires lexical order; clients rely on it to walk the catalog.
	sort.Strings(names)

	names = paginate(names, r.URL.Query().Get("n"), r.URL.Query().Get("last"))

	writeJSON(w, r, http.StatusOK, catalogResponse{RepositoryNames: names})
}

// paginate applies the distribution spec's `last` and `n` parameters to a
// lexically sorted list.
//
// Order matters and is easy to get wrong: `last` selects the starting point,
// and only then is `n` applied to bound the page. Truncating by `n` first
// throws away the entries after the cursor, so a client walking page by page
// would silently skip repositories, or loop forever if the cursor was already
// past the truncation point.
func paginate(names []string, n, last string) []string {
	if last != "" {
		// The cursor is exclusive: resume strictly after it.
		i := 0
		for i < len(names) && names[i] <= last {
			i++
		}
		names = names[i:]
	}
	if n != "" {
		size, err := strconv.Atoi(n)
		if err == nil && size >= 0 && size < len(names) {
			names = names[:size]
		}
	}
	return names
}

type tagsResponse struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

func (a *API) handleTags(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "tags list requires GET")
		return
	}
	repo, err := a.repository(rt)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeNameInvalid, err.Error())
		return
	}

	// TagNames is already sorted; the spec requires lexical ordering.
	tagNames := repo.TagNames()
	if a.fetcher != nil {
		up, ok := a.canonicalUpstream(rt)
		if !ok {
			writeError(w, r, http.StatusBadRequest, codeNameInvalid, "unknown upstream")
			return
		}
		upstreamTags, err := a.fetcher.Tags(r.Context(), up, rt.Repository)
		if err != nil {
			switch {
			case fetch.IsNotFound(err):
				writeError(w, r, http.StatusNotFound, codeNameInvalid, "repository not known to upstream registry")
			case fetch.IsUnauthorized(err):
				writeError(w, r, http.StatusUnauthorized, codeUnauthorized, "upstream registry "+up.Name+" requires credentials that are not configured")
			default:
				a.log.Warn("upstream tag listing failed", "upstream", up.Name, "repo", rt.Repository, "err", err)
				writeError(w, r, http.StatusBadGateway, codeUnsupported, "could not list upstream tags")
			}
			return
		}
		tagNames = upstreamTags
	}
	tags := paginate(tagNames, r.URL.Query().Get("n"), r.URL.Query().Get("last"))
	writeJSON(w, r, http.StatusOK, tagsResponse{Name: a.localName(rt), Tags: tags})
}

// localName returns the client-facing repository name, which includes the
// upstream prefix when the client used the prefixed form.
func (a *API) localName(rt *route.Route) string {
	u, ok := a.upstream[rt.Upstream]
	if !ok {
		return rt.Repository
	}
	// Use the canonical name so that two spellings of the same upstream, such
	// as index.docker.io and docker.io, produce one store entry rather than
	// two that could drift apart.
	if u.Name == a.cfg.DefaultUpstream {
		return rt.Repository
	}
	return u.Name + "/" + rt.Repository
}

// canonicalUpstream resolves a routed prefix to its configured upstream.
// Aliases collapse onto the canonical name here, once, so that every layer
// downstream sees a single spelling of each registry.
func (a *API) canonicalUpstream(rt *route.Route) (config.Upstream, bool) {
	u, ok := a.upstream[rt.Upstream]
	return u, ok
}

// repositoryKey is the store's namespace for a repository: the canonical
// upstream name joined to the repository path. Namespacing is what keeps
// ghcr.io/foo/bar and docker.io/foo/bar, which are unrelated images that
// happen to share a path, from colliding.
func (a *API) repositoryKey(rt *route.Route) (string, error) {
	u, ok := a.canonicalUpstream(rt)
	if !ok {
		return "", fmt.Errorf("no upstream named %q", rt.Upstream)
	}
	key := u.Name + "/" + rt.Repository
	if err := store.ValidateRepository(key); err != nil {
		return "", err
	}
	return key, nil
}

// repository resolves the store handle for a request.
func (a *API) repository(rt *route.Route) (*store.Repository, error) {
	key, err := a.repositoryKey(rt)
	if err != nil {
		return nil, err
	}
	return a.store.Repository(key)
}

func (a *API) handleManifest(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	default:
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "manifest requires GET or HEAD")
		return
	}

	d, mediaType, ok := a.resolve(w, r, rt)
	if !ok {
		return
	}

	_, f, err := a.store.OpenManifest(d)
	if err != nil {
		writeError(w, r, http.StatusNotFound, codeManifestUnknown, "manifest not known to registry")
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "cannot stat manifest")
		return
	}

	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	// Clients pin pulls by digest, so a digest reference must echo back the
	// exact digest that was requested.
	w.Header().Set("Docker-Content-Digest", d.String())
	w.Header().Set("Etag", `"`+d.String()+`"`)

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	http.ServeContent(w, r, "", info.ModTime(), f)
}

// resolve maps a manifest reference to a stored digest and media type,
// consulting upstream on a cache miss.
//
// It returns ok=false after writing the error response itself, so callers have
// one exit path to handle.
func (a *API) resolve(w http.ResponseWriter, r *http.Request, rt *route.Route) (digest.Digest, string, bool) {
	if a.fetcher != nil {
		up, ok := a.canonicalUpstream(rt)
		if !ok {
			writeError(w, r, http.StatusBadRequest, codeNameInvalid, "unknown upstream")
			return "", "", false
		}
		res, err := a.fetcher.Manifest(r.Context(), up, rt.Repository, rt.Reference)
		if err != nil {
			switch {
			case fetch.IsInvalidName(err):
				writeError(w, r, http.StatusBadRequest, codeNameInvalid, err.Error())
				return "", "", false
			case fetch.IsNotFound(err):
				writeError(w, r, http.StatusNotFound, codeManifestUnknown, "manifest not known to registry")
				return "", "", false
			case fetch.IsUnauthorized(err):
				// We could not obtain credentials at all. Say so plainly: an
				// operator reading a 502 would go looking for a network problem
				// instead of the missing token in the config.
				a.log.Error("upstream authorization failed",
					"upstream", up.Name, "repo", rt.Repository, "ref", rt.Reference)
				writeError(w, r, http.StatusUnauthorized, codeUnauthorized,
					"upstream registry "+up.Name+" requires credentials that are not configured")
				return "", "", false
			}
			a.log.Warn("manifest fetch failed",
				"upstream", up.Name, "repo", rt.Repository, "ref", rt.Reference, "err", err)
			writeError(w, r, http.StatusBadGateway, codeUnsupported, "could not reach the upstream registry")
			return "", "", false
		}
		return res.Digest, res.MediaType, true
	}

	repo, err := a.repository(rt)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeNameInvalid, err.Error())
		return "", "", false
	}
	d, mediaType, ok := a.resolveManifest(repo, rt.Reference)
	if !ok {
		writeError(w, r, http.StatusNotFound, codeManifestUnknown, "manifest not known to registry")
		return "", "", false
	}
	return d, mediaType, true
}

// resolveManifest maps a manifest reference to a stored digest and media type.
//
// A digest reference is exact: it either names a manifest we hold or it does
// not. A tag reference is a cache lookup that may be stale, which is why the
// TTL lives here rather than in the store.
func (a *API) resolveManifest(repo *store.Repository, ref string) (digest.Digest, string, bool) {
	if _, err := digest.Parse(ref); err == nil {
		// Digest reference: bypass the tag index entirely.
		if !a.store.HasManifest(digest.Digest(ref)) {
			return "", "", false
		}
		mediaType, f, err := a.store.OpenManifest(digest.Digest(ref))
		if err != nil {
			return "", "", false
		}
		f.Close()
		return digest.Digest(ref), mediaType, true
	}

	entry, ok := repo.Resolve(ref, a.cfg.TagTTL)
	if !ok {
		return "", "", false
	}
	if !a.store.HasManifest(entry.Digest) {
		// The index points at a manifest we no longer hold, which means the
		// index and the store disagree. Drop the stale pointer rather than
		// serving a dangling reference.
		repo.Delete(ref)
		return "", "", false
	}
	if entry.MediaType == "" {
		mediaType, f, err := a.store.OpenManifest(entry.Digest)
		if err != nil {
			return "", "", false
		}
		f.Close()
		return entry.Digest, mediaType, true
	}
	return entry.Digest, entry.MediaType, true
}

func (a *API) handleBlob(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	default:
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "blob requires GET or HEAD")
		return
	}

	d, err := digest.Parse(rt.Reference)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeDigestInvalid, "invalid digest: "+err.Error())
		return
	}

	// Cache miss: fetch once, share the result with every other client pulling
	// the same digest, then serve from disk like any other hit.
	if a.fetcher != nil && !a.store.HasBlob(d) {
		up, ok := a.canonicalUpstream(rt)
		if !ok {
			writeError(w, r, http.StatusBadRequest, codeNameInvalid, "unknown upstream")
			return
		}
		if err := a.fetcher.EnsureBlob(r.Context(), up, rt.Repository, d); err != nil {
			switch {
			case fetch.IsInvalidName(err):
				writeError(w, r, http.StatusBadRequest, codeNameInvalid, err.Error())
				return
			case fetch.IsNotFound(err):
				writeError(w, r, http.StatusNotFound, codeBlobUnknown, "blob unknown to registry")
				return
			case fetch.IsUnauthorized(err):
				a.log.Error("upstream authorization failed",
					"upstream", up.Name, "repo", rt.Repository, "digest", d)
				writeError(w, r, http.StatusUnauthorized, codeUnauthorized,
					"upstream registry "+up.Name+" requires credentials that are not configured")
				return
			}
			a.log.Warn("blob fetch failed",
				"upstream", up.Name, "repo", rt.Repository, "digest", d, "err", err)
			writeError(w, r, http.StatusBadGateway, codeUnsupported, "could not reach the upstream registry")
			return
		}
	}

	// Hold a reference for the whole response so garbage collection cannot
	// remove the file out from under an in-flight read.
	f, release, err := a.store.OpenBlobWithRef(d)
	if err != nil {
		if isNotFound(err) {
			a.store.RecordMiss()
			writeError(w, r, http.StatusNotFound, codeBlobUnknown, "blob unknown to registry")
			return
		}
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "cannot open blob")
		return
	}
	defer release()
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "cannot stat blob")
		return
	}

	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", d.String())
	w.Header().Set("Etag", `"`+d.String()+`"`)
	w.Header().Set("Accept-Ranges", "bytes")

	// ServeContent handles Range requests, conditional requests and HEAD, and
	// is what makes an interrupted pull resumable instead of restartable.
	//
	// Counting the bytes actually written, rather than assuming the whole blob
	// was sent, is what keeps the cache-hit statistics honest for partial and
	// conditional responses.
	cw := &countingWriter{ResponseWriter: w}
	http.ServeContent(cw, r, "", info.ModTime(), f)
	a.store.RecordServed(cw.written)
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, body any) {
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Debug("could not write JSON body", "err", err)
	}
}

// isNotFound reports whether err means "absent from the store", including the
// wrapped form.
func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }
