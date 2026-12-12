package packageproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestAPTProxyStripsPublicPrefixAndPreservesQuery(t *testing.T) {
	var gotPath, gotQuery string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	handler, err := New(backend.URL, "/apt/", true, "")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"http://cache/apt/deb.debian.org/debian/dists/stable/InRelease?by-hash=1", nil)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if gotPath != "/deb.debian.org/debian/dists/stable/InRelease" {
		t.Fatalf("backend path = %q", gotPath)
	}
	if gotQuery != "by-hash=1" {
		t.Fatalf("backend query = %q", gotQuery)
	}
}

func TestPyPIProxyPreservesDevpiPathAndSetsOutsideURL(t *testing.T) {
	var gotPath, gotOutsideURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotOutsideURL = r.Header.Get("X-outside-url")
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()

	handler, err := New(backend.URL, "/root/pypi/", false, "https://packages.example.test")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"http://cache/root/pypi/+simple/example/", nil)
	req.Header.Set("X-outside-url", "https://attacker.invalid")
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/root/pypi/+simple/example/" {
		t.Fatalf("backend path = %q", gotPath)
	}
	if gotOutsideURL != "https://packages.example.test" {
		t.Fatalf("X-outside-url = %q", gotOutsideURL)
	}
}

func TestRejectsEncodedTraversalAndSeparators(t *testing.T) {
	var called atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	handler, err := New(backend.URL, "/apt/", true, "")
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		"/apt/deb.debian.org/debian/%2e%2e/secret",
		"/apt/deb.debian.org/debian/%2fetc/passwd",
		"/apt/deb.debian.org/debian/..%2fsecret",
		"/apt/deb.debian.org/debian/%5cwindows",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://cache"+path, nil)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("path %q: status = %d, want 404", path, rec.Code)
		}
	}
	if called.Load() {
		t.Fatal("backend received a path rejected by the gateway")
	}
}

func TestRejectsUnsafeConfiguration(t *testing.T) {
	for _, prefix := range []string{"/", "apt/", "/apt", "/apt//", "/apt/../"} {
		if _, err := New("http://backend:3142", prefix, true, ""); err == nil {
			t.Errorf("New accepted unsafe prefix %q", prefix)
		}
	}
	if _, err := New("file:///tmp/cache", "/apt/", true, ""); err == nil {
		t.Error("New accepted a non-HTTP backend")
	}
}

func TestRejectsPrefixesThatNeedEscaping(t *testing.T) {
	for _, prefix := range []string{"/café/", "/apt cache/"} {
		if _, err := New("http://backend:3142", prefix, true, ""); err == nil {
			t.Errorf("New accepted prefix %q", prefix)
		}
	}
}
