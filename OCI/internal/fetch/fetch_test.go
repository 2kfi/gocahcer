package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
	"github.com/arkan/regproxy/internal/upstream"
)

// fakeRegistry is a minimal OCI registry that requires bearer auth and counts
// every request, so tests can assert on upstream traffic directly rather than
// inferring it.
type fakeRegistry struct {
	t *testing.T

	mu        sync.Mutex
	manifests    map[string][]byte // ref -> body
	blobs        map[string][]byte // digest -> content
	mediaType    map[string]string
	missingRepos map[string]bool

	// Request counters.
	blobRequests     atomic.Int64
	manifestRequests atomic.Int64
	// FailNext makes the next N blob requests fail, to exercise retry.
	failNext atomic.Int64
	// Delay slows blob responses, widening the single-flight window.
	delay time.Duration

	server *httptest.Server
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	t.Helper()
	f := &fakeRegistry{
		t:         t,
		manifests: map[string][]byte{},
		blobs:     map[string][]byte{},
		mediaType:    map[string]string{},
		missingRepos: map[string]bool{},
		delay:        50 * time.Millisecond,
	}
	mux := http.NewServeMux()

	// The auth token endpoint, standing in for auth.docker.io.
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"token":      "test-token",
			"expires_in": 300,
		})
	})

	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.Header().Set("WWW-Authenticate",
				`Bearer realm="`+"http://"+r.Host+`/token",service="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		path := r.URL.Path[len("/v2/"):]

		switch {
		case contains(path, "/manifests/"):
			f.manifestRequests.Add(1)
			ref := path[strings.LastIndex(path, "/manifests/")+len("/manifests/"):]
			body, ok := f.manifests[ref]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			mt := f.mediaType[ref]
			if mt == "" {
				mt = "application/vnd.oci.image.manifest.v1+json"
			}
			w.Header().Set("Content-Type", mt)
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
			w.Write(body)

		case contains(path, "/blobs/"):
			f.blobRequests.Add(1)
			if n := f.failNext.Load(); n > 0 {
				f.failNext.Add(-1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if f.delay > 0 {
				time.Sleep(f.delay)
			}
			d := path[strings.LastIndex(path, "/blobs/")+len("/blobs/"):]
			repo := path[:strings.LastIndex(path, "/blobs/")]
			f.mu.Lock()
			missing := f.missingRepos[repo]
			body, ok := f.blobs[d]
			f.mu.Unlock()
			if missing || !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Write(body)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func contains(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }

// upstreamFor builds a config.Upstream pointing at the fake registry.
func (f *fakeRegistry) upstreamFor(t *testing.T) config.Upstream {
	t.Helper()
	return config.Upstream{Name: "test", Host: f.server.Listener.Addr().String(), Scheme: "http"}
}

// addBlob registers content and returns its digest.
func (f *fakeRegistry) addBlob(content []byte) digest.Digest {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := digest.FromBytes(content)
	f.blobs[d.String()] = content
	return d
}

// addManifest registers a manifest under a reference and returns its digest.
func (f *fakeRegistry) addManifest(ref string, body []byte) digest.Digest {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manifests[ref] = body
	f.mediaType[ref] = "application/vnd.oci.image.manifest.v1+json"
	return digest.FromBytes(body)
}

func (f *fakeRegistry) counts() (manifests, blobs int64) {
	return f.manifestRequests.Load(), f.blobRequests.Load()
}

func newTestFetcher(t *testing.T) (*Fetcher, *store.Store, *fakeRegistry) {
	t.Helper()
	reg := newFakeRegistry(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	// Tag timestamps are persisted off the request path; drain them before the
	// temp directory is removed so cleanup cannot race a background write.
	t.Cleanup(st.Flush)
	up, err := upstream.New(config.Default(), nil)
	if err != nil {
		t.Fatalf("upstream.New: %v", err)
	}
	return New(st, up, config.Default(), nil), st, reg
}

// This is the headline behavior: a burst of concurrent pulls of the same layer
// must produce exactly one upstream request.
func TestSingleFlightCollapsesConcurrentBlobs(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)

	// Large enough that the download window is wide, small enough to keep the
	// test fast.
	content := bytes.Repeat([]byte("layer-bytes-"), 20000)
	d := reg.addBlob(content)

	const clients = 32
	var wg sync.WaitGroup
	errs := make([]error, clients)

	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = f.EnsureBlob(context.Background(), u, "library/test", d)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
	}

	if got := reg.blobRequests.Load(); got != 1 {
		t.Errorf("upstream blob requests = %d, want 1 (single-flight did not coalesce)", got)
	}
	if !st.HasBlob(d) {
		t.Error("blob not stored")
	}
}

// Repeated pulls after the first must not touch upstream at all.
func TestCachedBlobDoesNotReachUpstream(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	d := reg.addBlob([]byte("payload"))

	for i := 0; i < 5; i++ {
		if err := f.EnsureBlob(context.Background(), u, "library/test", d); err != nil {
			t.Fatalf("EnsureBlob: %v", err)
		}
	}
	if got := reg.blobRequests.Load(); got != 1 {
		t.Errorf("upstream blob requests = %d, want 1", got)
	}
}

// The same digest reached through two different repositories must be one
// download and one stored object.
func TestBlobSharedAcrossRepositories(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	d := reg.addBlob([]byte("shared"))

	if err := f.EnsureBlob(context.Background(), u, "library/alpine", d); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := f.EnsureBlob(context.Background(), u, "library/ubuntu", d); err != nil {
		t.Fatalf("second: %v", err)
	}
	if got := reg.blobRequests.Load(); got != 1 {
		t.Errorf("upstream blob requests = %d, want 1", got)
	}

	count := 0
	st.WalkBlobs(func(got digest.Digest, _ int64) error {
		if got == d {
			count++
		}
		return nil
	})
	if count != 1 {
		t.Errorf("blob stored %d times, want 1", count)
	}
}

// The digest is verified before anything enters the store, so a misbehaving or
// compromised upstream cannot poison the cache.
func TestBlobDigestMismatchIsRejected(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)

	claimed := digest.FromBytes([]byte("what the client asked for"))
	reg.blobs[claimed.String()] = []byte("what the upstream actually sent")

	err := f.EnsureBlob(context.Background(), u, "library/test", claimed)
	if err == nil {
		t.Fatal("EnsureBlob accepted content that did not match the digest")
	}
	if st.HasBlob(claimed) {
		t.Error("mismatched content was admitted to the store")
	}
}

func TestBlobNotFoundUpstream(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	d := digest.FromBytes([]byte("never uploaded"))

	err := f.EnsureBlob(context.Background(), u, "library/test", d)
	if !IsNotFound(err) {
		t.Errorf("error = %v, want a not-found error", err)
	}
}

// A failed fetch must not leave a partial blob that a later pull would serve.
func TestFailedFetchLeavesNoPartialBlob(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	d := reg.addBlob([]byte("content"))

	// Fail more times than the client retries, so the fetch gives up.
	reg.failNext.Store(99)
	if err := f.EnsureBlob(context.Background(), u, "library/test", d); err == nil {
		t.Fatal("EnsureBlob succeeded despite persistent upstream failures")
	}
	if st.HasBlob(d) {
		t.Error("a partial blob survived a failed fetch")
	}
}

// A transient upstream failure should be ridden out, not surfaced to the client.
func TestTransientFailureIsRetried(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	d := reg.addBlob([]byte("eventually works"))

	reg.failNext.Store(1)
	if err := f.EnsureBlob(context.Background(), u, "library/test", d); err != nil {
		t.Fatalf("EnsureBlob did not survive one transient failure: %v", err)
	}
	if got := reg.blobRequests.Load(); got < 2 {
		t.Errorf("upstream requests = %d, want at least 2 (one failure plus one success)", got)
	}
}

func TestManifestByTag(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)

	body := []byte(`{"schemaVersion":2,"layers":[]}`)
	d := reg.addManifest("v1", body)

	res, err := f.Manifest(context.Background(), u, "library/test", "v1")
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if res.Digest != d {
		t.Errorf("digest = %s, want %s", res.Digest, d)
	}
	if res.FromCache {
		t.Error("first fetch reported FromCache = true")
	}
	if !st.HasManifest(d) {
		t.Error("manifest not stored")
	}

	// Second resolution within the TTL must not reach upstream.
	before := reg.manifestRequests.Load()
	res2, err := f.Manifest(context.Background(), u, "library/test", "v1")
	if err != nil {
		t.Fatalf("second Manifest: %v", err)
	}
	if !res2.FromCache {
		t.Error("cached resolution reported FromCache = false")
	}
	if reg.manifestRequests.Load() != before {
		t.Error("a cached tag resolution contacted upstream")
	}
}

// The two spellings of one image must resolve to one manifest, which is the
// ":latest and :3.14 are the same thing" fix.
func TestLatestAndVersionedTagsShareOneManifest(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)

	body := []byte(`{"schemaVersion":2,"config":{"digest":"sha256:x"}}`)
	d := reg.addManifest("latest", body)
	reg.addManifest("3.14", body)

	latest, err := f.Manifest(context.Background(), u, "library/python", "latest")
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	pinned, err := f.Manifest(context.Background(), u, "library/python", "3.14")
	if err != nil {
		t.Fatalf("3.14: %v", err)
	}

	if latest.Digest != pinned.Digest || latest.Digest != d {
		t.Errorf("tags resolved to different digests: %s vs %s", latest.Digest, pinned.Digest)
	}
	// One stored object despite two tag names.
	if !st.HasManifest(d) {
		t.Error("shared manifest not stored")
	}
}

func TestManifestByDigest(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)

	body := []byte(`{"schemaVersion":2}`)
	d := reg.addManifest(digest.FromBytes(body).String(), body)

	res, err := f.Manifest(context.Background(), u, "library/test", d.String())
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if res.Digest != d {
		t.Errorf("digest = %s, want %s", res.Digest, d)
	}
	// A digest reference is immutable, so the second call is a pure cache hit.
	res2, _ := f.Manifest(context.Background(), u, "library/test", d.String())
	if !res2.FromCache {
		t.Error("digest reference was not served from cache")
	}
}

// Concurrent resolution of the same tag must coalesce, so a burst of CI jobs
// pulling :latest costs one upstream lookup rather than one per job.
func TestSingleFlightCollapsesConcurrentTagResolution(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	reg.addManifest("latest", []byte(`{"schemaVersion":2}`))

	const clients = 24
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.Manifest(context.Background(), u, "library/test", "latest")
		}()
	}
	wg.Wait()

	if got := reg.manifestRequests.Load(); got != 1 {
		t.Errorf("upstream manifest requests = %d, want 1", got)
	}
}

func TestUnknownTag(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)

	if _, err := f.Manifest(context.Background(), u, "library/test", "nope"); !IsNotFound(err) {
		t.Errorf("error = %v, want a not-found error", err)
	}
}

// Context cancellation must propagate rather than hanging a pull.
func TestContextCancellation(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	reg.delay = 2 * time.Second
	d := reg.addBlob(bytes.Repeat([]byte("x"), 1000))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := f.EnsureBlob(ctx, u, "library/test", d)
	if err == nil {
		t.Fatal("EnsureBlob ignored a cancelled context")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("cancellation took %v to take effect", elapsed)
	}
}

// A caller that disconnects mid-download must not abort the shared fetch, since
// the other waiters and the cache both still need it.
func TestInitiatorCancellationDoesNotAbortSharedFetch(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	reg.delay = 200 * time.Millisecond

	content := bytes.Repeat([]byte("y"), 50000)
	d := reg.addBlob(content)

	initiatorCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	// The initiator goes away; a second caller arrives and must still succeed.
	go f.EnsureBlob(initiatorCtx, u, "library/test", d)

	time.Sleep(80 * time.Millisecond)
	if err := f.EnsureBlob(context.Background(), u, "library/test", d); err != nil {
		t.Fatalf("second caller failed after the initiator cancelled: %v", err)
	}

	// Give the detached fetch a moment to finish committing.
	deadline := time.Now().Add(2 * time.Second)
	for !st.HasBlob(d) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !st.HasBlob(d) {
		t.Error("blob was not cached even though the fetch survived the initiator's cancellation")
	}
}

func TestRepositoryNamespacingByUpstream(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	body := []byte(`{"schemaVersion":2,"n":1}`)
	reg.addManifest("v1", body)

	if _, err := f.Manifest(context.Background(), u, "foo/bar", "v1"); err != nil {
		t.Fatalf("Manifest: %v", err)
	}

	// The store key must be namespaced so it cannot collide with another
	// upstream's identically-named repository.
	key, err := f.repositoryKey(u, "foo/bar")
	if err != nil {
		t.Fatalf("repositoryKey: %v", err)
	}
	if key != "test/foo/bar" {
		t.Errorf("store key = %q, want %q", key, "test/foo/bar")
	}
}

func TestInvalidRepositoryRejected(t *testing.T) {
	f, _, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)

	if _, err := f.Manifest(context.Background(), u, "../escape", "v1"); err == nil {
		t.Error("a traversal repository name was accepted")
	}
}

var _ = fmt.Sprintf
var _ io.Reader = (*bytes.Reader)(nil)

func TestBlobNegativeCacheIsScopedToRepository(t *testing.T) {
	f, st, reg := newTestFetcher(t)
	u := reg.upstreamFor(t)
	d := reg.addBlob([]byte("same immutable content in two repositories"))

	reg.mu.Lock()
	reg.missingRepos["library/missing"] = true
	reg.mu.Unlock()

	missingErr := make(chan error, 1)
	presentErr := make(chan error, 1)
	go func() { missingErr <- f.EnsureBlob(context.Background(), u, "library/missing", d) }()
	time.Sleep(5 * time.Millisecond)
	go func() { presentErr <- f.EnsureBlob(context.Background(), u, "library/present", d) }()

	if err := <-missingErr; !IsNotFound(err) { t.Fatalf("missing repo error = %v, want not found", err) }
	if err := <-presentErr; err != nil { t.Fatalf("present repo blocked by another repo's 404: %v", err) }
	if !st.HasBlob(d) { t.Fatal("content available from the second repository was not cached") }
	if got := reg.blobRequests.Load(); got < 2 { t.Fatalf("upstream requests = %d, want independent origin lookups", got) }
}
