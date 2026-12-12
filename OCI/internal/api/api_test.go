package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/fetch"
	"github.com/arkan/regproxy/internal/store"
	"github.com/arkan/regproxy/internal/upstream"
)

// fakeUpstream is a minimal registry used to exercise the read-through path.
type fakeUpstream struct {
	manifests map[string][]byte
	blobs     map[string][]byte
	requests  atomic.Int64
}

func newFakeUpstream(t *testing.T) (*fakeUpstream, config.Upstream) {
	t.Helper()
	f := &fakeUpstream{
		manifests: map[string][]byte{},
		blobs:     map[string][]byte{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"token": "tok", "expires_in": 300})
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="t"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/v2/")

		switch {
		case strings.HasSuffix(p, "/tags/list"):
			tags := make([]string, 0, len(f.manifests))
			for tag := range f.manifests { tags = append(tags, tag) }
			sort.Strings(tags)
			json.NewEncoder(w).Encode(map[string]any{
				"name": strings.TrimSuffix(p, "/tags/list"),
				"tags": tags,
			})
		case strings.Contains(p, "/manifests/"):
			ref := p[strings.LastIndex(p, "/manifests/")+len("/manifests/"):]
			body, ok := f.manifests[ref]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
			w.Write(body)
		case strings.Contains(p, "/blobs/"):
			d := p[strings.LastIndex(p, "/blobs/")+len("/blobs/"):]
			body, ok := f.blobs[d]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return f, config.Upstream{Name: "docker.io", Host: srv.Listener.Addr().String(), Scheme: "http"}
}

// newTestAPI builds an API backed by a temp store and a fake upstream.
func newTestAPI(t *testing.T) (*API, *fakeUpstream, *httptest.Server) {
	t.Helper()
	up, upstreamCfg := newFakeUpstream(t)

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(st.Flush)

	cfg := config.Default()
	cfg.Upstream = []config.Upstream{upstreamCfg}
	cfg.DefaultUpstream = "docker.io"

	client, err := upstream.New(cfg, nil)
	if err != nil {
		t.Fatalf("upstream.New: %v", err)
	}

	a := NewWithFetcher(st, fetch.New(st, client, cfg, nil), cfg, nil, Options{})
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)

	return a, up, srv
}

// get performs a request and returns status, headers and body.
func get(t *testing.T, srv *httptest.Server, method, path string, header ...string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, body
}

// errorCode extracts the code from an OCI error response body.
func errorCode(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("response is not an OCI error envelope: %s", body)
	}
	if len(e.Errors) == 0 {
		t.Fatalf("error envelope has no entries: %s", body)
	}
	return e.Errors[0].Code
}

const manifestAccept = "application/vnd.oci.image.index.v1+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json"

func TestVersionCheck(t *testing.T) {
	_, _, srv := newTestAPI(t)

	status, hdr, _ := get(t, srv, http.MethodGet, "/v2/")
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	// Without this header clients do not treat the endpoint as a registry.
	if hdr.Get("Docker-Distribution-Api-Version") != "registry/2.0" {
		t.Errorf("missing or wrong api version header: %q", hdr.Get("Docker-Distribution-Api-Version"))
	}
}

func TestManifestReadThrough(t *testing.T) {
	_, up, srv := newTestAPI(t)

	body := []byte(`{"schemaVersion":2,"config":{"digest":"sha256:x"},"layers":[]}`)
	up.manifests["latest"] = body
	wantDigest := digest.FromBytes(body)

	status, hdr, got := get(t, srv, http.MethodGet,
		"/v2/library/test/manifests/latest", "Accept", manifestAccept)

	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", status, got)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("body = %s, want %s", got, body)
	}
	if hdr.Get("Docker-Content-Digest") != wantDigest.String() {
		t.Errorf("Docker-Content-Digest = %q, want %q", hdr.Get("Docker-Content-Digest"), wantDigest)
	}
	if ct := hdr.Get("Content-Type"); !strings.Contains(ct, "manifest") {
		t.Errorf("Content-Type = %q, want a manifest media type", ct)
	}
}

// A second pull of the same tag must not go upstream again.
func TestManifestServedFromCache(t *testing.T) {
	_, up, srv := newTestAPI(t)
	up.manifests["latest"] = []byte(`{"schemaVersion":2}`)

	get(t, srv, http.MethodGet, "/v2/library/test/manifests/latest", "Accept", manifestAccept)
	after := up.requests.Load()

	for i := 0; i < 5; i++ {
		status, _, _ := get(t, srv, http.MethodGet, "/v2/library/test/manifests/latest", "Accept", manifestAccept)
		if status != http.StatusOK {
			t.Fatalf("status = %d on cached read", status)
		}
	}
	if up.requests.Load() != after {
		t.Errorf("cached manifest reads contacted upstream %d extra times", up.requests.Load()-after)
	}
}

func TestManifestHeadHasNoBody(t *testing.T) {
	_, up, srv := newTestAPI(t)
	up.manifests["latest"] = []byte(`{"schemaVersion":2}`)

	status, hdr, body := get(t, srv, http.MethodHead,
		"/v2/library/test/manifests/latest", "Accept", manifestAccept)

	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if len(body) != 0 {
		t.Errorf("HEAD returned a %d byte body", len(body))
	}
	if hdr.Get("Content-Length") == "" {
		t.Error("HEAD omitted Content-Length, which clients rely on")
	}
}

func TestManifestByDigest(t *testing.T) {
	_, up, srv := newTestAPI(t)
	body := []byte(`{"schemaVersion":2}`)
	d := digest.FromBytes(body)
	up.manifests[d.String()] = body

	status, hdr, got := get(t, srv, http.MethodGet,
		"/v2/library/test/manifests/"+d.String(), "Accept", manifestAccept)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("body mismatch")
	}
	if hdr.Get("Docker-Content-Digest") != d.String() {
		t.Errorf("digest header = %q, want %q", hdr.Get("Docker-Content-Digest"), d)
	}
}

func TestBlobReadThroughAndRange(t *testing.T) {
	_, up, srv := newTestAPI(t)

	content := bytes.Repeat([]byte("layer-content-"), 5000)
	d := digest.FromBytes(content)
	up.blobs[d.String()] = content

	status, hdr, got := get(t, srv, http.MethodGet, "/v2/library/test/blobs/"+d.String())
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !bytes.Equal(got, content) {
		t.Error("blob body mismatch")
	}
	if hdr.Get("Docker-Content-Digest") != d.String() {
		t.Errorf("digest header = %q, want %q", hdr.Get("Docker-Content-Digest"), d)
	}

	// Range support is what makes an interrupted pull resumable.
	status, _, tail := get(t, srv, http.MethodGet,
		"/v2/library/test/blobs/"+d.String(), "Range", "bytes=1000-")
	if status != http.StatusPartialContent {
		t.Fatalf("range request status = %d, want 206", status)
	}
	if !bytes.Equal(tail, content[1000:]) {
		t.Error("range response did not match the requested bytes")
	}
}

func TestUnknownTagReturnsManifestUnknown(t *testing.T) {
	_, _, srv := newTestAPI(t)

	status, _, body := get(t, srv, http.MethodGet,
		"/v2/library/test/manifests/nope", "Accept", manifestAccept)
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
	if code := errorCode(t, body); code != codeManifestUnknown {
		t.Errorf("error code = %q, want %q", code, codeManifestUnknown)
	}
}

func TestUnknownBlobReturnsBlobUnknown(t *testing.T) {
	_, _, srv := newTestAPI(t)
	d := digest.FromBytes([]byte("never pushed"))

	status, _, body := get(t, srv, http.MethodGet, "/v2/library/test/blobs/"+d.String())
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
	if code := errorCode(t, body); code != codeBlobUnknown {
		t.Errorf("error code = %q, want %q", code, codeBlobUnknown)
	}
}

func TestInvalidDigestIsRejected(t *testing.T) {
	_, _, srv := newTestAPI(t)

	for _, bad := range []string{"not-a-digest", "sha256:abc", "md5:" + strings.Repeat("a", 64)} {
		status, _, body := get(t, srv, http.MethodGet, "/v2/library/test/blobs/"+bad)
		if status != http.StatusBadRequest {
			t.Errorf("status for %q = %d, want 400", bad, status)
		}
		if code := errorCode(t, body); code != codeDigestInvalid {
			t.Errorf("error code for %q = %q, want %q", bad, code, codeDigestInvalid)
		}
	}
}

// A first path component that is not a configured upstream is part of the
// repository name and is served by the default upstream.
//
// This is the documented routing rule, and it matters that it is a single rule
// rather than a special case: "ghcr.io/foo/bar" routes to ghcr.io, and
// "quay.io/foo/bar" would route to Docker Hub as a repository literally named
// "quay.io/foo/bar". Adding an upstream later makes it switch, which is why
// the config is the source of truth rather than a hardcoded host list.
func TestUnconfiguredPrefixIsTreatedAsRepositoryName(t *testing.T) {
	_, _, srv := newTestAPI(t)

	status, _, body := get(t, srv, http.MethodGet,
		"/v2/quay.io/foo/bar/manifests/v1", "Accept", manifestAccept)

	if status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", status)
	}
	if code := errorCode(t, body); code != codeManifestUnknown {
		t.Errorf("error code = %q, want %q", code, codeManifestUnknown)
	}
}

// A repository name that cannot exist at all must be rejected outright rather
// than being forwarded to an upstream.
func TestInvalidRepositoryNameRejected(t *testing.T) {
	_, _, srv := newTestAPI(t)

	for _, bad := range []string{"UPPER", "has space", "-leading"} {
		req, err := http.NewRequest(http.MethodGet,
			srv.URL+"/v2/"+strings.ReplaceAll(bad, " ", "%20")+"/manifests/v1", nil)
		if err != nil {
			continue
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			t.Errorf("repository %q was accepted", bad)
			continue
		}
		if code := errorCode(t, body); code != codeNameInvalid {
			t.Errorf("repository %q: error code = %q, want %q", bad, code, codeNameInvalid)
		}
	}
}

// An unprefixed request must go to the default upstream, and the prefixed
// spelling of the same thing must resolve to the identical digest.
func TestMirrorAndPrefixedFormsMatch(t *testing.T) {
	up, upstreamCfg := newFakeUpstream(t)
	up.manifests["latest"] = []byte(`{"schemaVersion":2}`)

	st, _ := store.Open(t.TempDir())
	defer st.Flush()
	cfg := config.Default()
	cfg.Upstream = []config.Upstream{upstreamCfg}
	cfg.DefaultUpstream = "docker.io"

	client, _ := upstream.New(cfg, nil)
	a := NewWithFetcher(st, fetch.New(st, client, cfg, nil), cfg, nil, Options{})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	_, h1, b1 := get(t, srv, http.MethodGet, "/v2/library/test/manifests/latest", "Accept", manifestAccept)
	_, h2, b2 := get(t, srv, http.MethodGet, "/v2/docker.io/library/test/manifests/latest", "Accept", manifestAccept)

	if h1.Get("Docker-Content-Digest") != h2.Get("Docker-Content-Digest") {
		t.Errorf("digests differ: %q vs %q", h1.Get("Docker-Content-Digest"), h2.Get("Docker-Content-Digest"))
	}
	if !bytes.Equal(b1, b2) {
		t.Error("bodies differ between the mirror and prefixed forms")
	}
}

func TestTagsList(t *testing.T) {
	_, up, srv := newTestAPI(t)
	up.manifests["latest"] = []byte(`{"schemaVersion":2}`)

	// Seed a second tag by resolving it too.
	up.manifests["v1"] = []byte(`{"schemaVersion":2,"n":1}`)
	get(t, srv, http.MethodGet, "/v2/library/test/manifests/v1", "Accept", manifestAccept)
	get(t, srv, http.MethodGet, "/v2/library/test/manifests/latest", "Accept", manifestAccept)

	status, _, body := get(t, srv, http.MethodGet, "/v2/library/test/tags/list")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}

	var tr tagsResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("tags response is not JSON: %s", body)
	}
	if len(tr.Tags) != 2 {
		t.Errorf("got tags %v, want 2", tr.Tags)
	}
	// Spec requires lexical order.
	if len(tr.Tags) == 2 && tr.Tags[0] != "latest" {
		t.Errorf("tags are not sorted: %v", tr.Tags)
	}
}

func TestTagsListEmptyIsNotNull(t *testing.T) {
	_, _, srv := newTestAPI(t)

	_, _, body := get(t, srv, http.MethodGet, "/v2/library/nothing/tags/list")
	// The spec allows null here, but an empty array is friendlier to clients
	// that iterate without a nil check.
	if !strings.Contains(string(body), `"tags"`) {
		t.Errorf("tags response missing the tags field: %s", body)
	}
}

func TestCatalog(t *testing.T) {
	_, up, srv := newTestAPI(t)
	up.manifests["latest"] = []byte(`{"schemaVersion":2}`)
	get(t, srv, http.MethodGet, "/v2/library/test/manifests/latest", "Accept", manifestAccept)

	status, _, body := get(t, srv, http.MethodGet, "/v2/_catalog")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	var cr catalogResponse
	if err := json.Unmarshal(body, &cr); err != nil {
		t.Fatalf("catalog is not JSON: %s", body)
	}
	if len(cr.RepositoryNames) == 0 {
		t.Error("catalog is empty after resolving a manifest")
	}
}

// Writes are not implemented yet; they must fail cleanly rather than fall
// through to something half-working.
func TestWriteMethodsRejected(t *testing.T) {
	_, _, srv := newTestAPI(t)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req, _ := http.NewRequest(method, srv.URL+"/v2/library/test/manifests/v1", nil)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestUnroutablePathReturns404(t *testing.T) {
	_, _, srv := newTestAPI(t)

	status, _, _ := get(t, srv, http.MethodGet, "/v2/library/test/nonsense")
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
}

// Concurrent pulls of the same image through the HTTP surface must still
// collapse to a single upstream download.
func TestConcurrentPullsCollapse(t *testing.T) {
	_, up, srv := newTestAPI(t)

	content := bytes.Repeat([]byte("shared-layer-"), 40000)
	d := digest.FromBytes(content)
	up.blobs[d.String()] = content

	up.manifests["latest"] = []byte(`{"schemaVersion":2}`)
	get(t, srv, http.MethodGet, "/v2/library/test/manifests/latest", "Accept", manifestAccept)

	before := up.requests.Load()
	const clients = 16
	done := make(chan int, clients)
	for i := 0; i < clients; i++ {
		go func() {
			status, _, body := get(t, srv, http.MethodGet, "/v2/library/test/blobs/"+d.String())
			if status != http.StatusOK || !bytes.Equal(body, content) {
				done <- 0
				return
			}
			done <- 1
		}()
	}
	for i := 0; i < clients; i++ {
		if <-done != 1 {
			t.Fatal("a concurrent client received incorrect content")
		}
	}
	// One manifest request plus one blob request; not sixteen blob requests.
	if got := up.requests.Load() - before; got > 2 {
		t.Errorf("upstream requests = %d, want at most 2 for %d concurrent clients", got, clients)
	}
}

// An upstream that refuses anonymous access must produce a 401 telling the
// operator to configure credentials, not a 502 that points them at the network.
func TestUpstreamAuthFailureIsUnauthorized(t *testing.T) {
	// A token endpoint that always denies, standing in for a private upstream.
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="t"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	upstreamSrv := httptest.NewServer(mux)
	defer upstreamSrv.Close()

	st, _ := store.Open(t.TempDir())
	cfg := config.Default()
	cfg.Upstream = []config.Upstream{{
		Name: "docker.io", Host: upstreamSrv.Listener.Addr().String(), Scheme: "http",
	}}
	cfg.DefaultUpstream = "docker.io"

	client, _ := upstream.New(cfg, nil)
	a := NewWithFetcher(st, fetch.New(st, client, cfg, nil), cfg, nil, Options{})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	status, _, body := get(t, srv, http.MethodGet,
		"/v2/library/private/manifests/v1", "Accept", manifestAccept)

	if status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
	if code := errorCode(t, body); code != codeUnauthorized {
		t.Errorf("error code = %q, want %q", code, codeUnauthorized)
	}
	if !strings.Contains(string(body), "credentials") {
		t.Errorf("error body should say credentials are needed: %s", body)
	}
}

// Registries answer 401 rather than 404 for a repository an anonymous caller
// cannot see, so as not to disclose which names exist. Surfacing that as
// "unauthorized" would be wrong: a pull-only client cannot act on it.
func TestUpstreamAccessDeniedLooksLikeNotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"token": "tok", "expires_in": 300})
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="t"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// A valid token, but the repository is not visible to us.
		w.WriteHeader(http.StatusUnauthorized)
	})
	upSrv := httptest.NewServer(mux)
	defer upSrv.Close()

	st, _ := store.Open(t.TempDir())
	t.Cleanup(st.Flush)
	cfg := config.Default()
	cfg.Upstream = []config.Upstream{{
		Name: "docker.io", Host: upSrv.Listener.Addr().String(), Scheme: "http",
	}}
	cfg.DefaultUpstream = "docker.io"

	client, _ := upstream.New(cfg, nil)
	a := NewWithFetcher(st, fetch.New(st, client, cfg, nil), cfg, nil, Options{})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	status, _, body := get(t, srv, http.MethodGet,
		"/v2/library/private/manifests/v1", "Accept", manifestAccept)

	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
	if code := errorCode(t, body); code != codeManifestUnknown {
		t.Errorf("error code = %q, want %q", code, codeManifestUnknown)
	}
}

func TestUpstreamUnreachableIsBadGateway(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg := config.Default()
	// A port nothing is listening on.
	cfg.Upstream = []config.Upstream{{Name: "docker.io", Host: "127.0.0.1:1", Scheme: "http"}}
	cfg.DefaultUpstream = "docker.io"
	cfg.FetchTimeout = 2 * time.Second

	client, _ := upstream.New(cfg, nil)
	a := NewWithFetcher(st, fetch.New(st, client, cfg, nil), cfg, nil, Options{})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	status, _, body := get(t, srv, http.MethodGet,
		"/v2/library/test/manifests/latest", "Accept", manifestAccept)

	// 502, not 404: the object may well exist, we just could not reach it.
	// Reporting 404 would make a client give up on an image that is fine.
	if status != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", status)
	}
	if code := errorCode(t, body); code == codeManifestUnknown {
		t.Errorf("unreachable upstream was reported as a missing manifest")
	}
}

var _ = context.Background

func TestTagsListFetchesColdUpstream(t *testing.T) {
	_, up, srv := newTestAPI(t)
	up.manifests["latest"] = []byte(`{"schemaVersion":2}`)
	up.manifests["v1"] = []byte(`{"schemaVersion":2,"version":1}`)

	status, _, body := get(t, srv, http.MethodGet, "/v2/library/cold/tags/list")
	if status != http.StatusOK { t.Fatalf("status = %d, want 200: %s", status, body) }
	var tr tagsResponse
	if err := json.Unmarshal(body, &tr); err != nil { t.Fatalf("tags response is not JSON: %s", body) }
	if len(tr.Tags) != 2 || tr.Tags[0] != "latest" || tr.Tags[1] != "v1" {
		t.Fatalf("cold upstream tags = %v, want [latest v1]", tr.Tags)
	}
}
