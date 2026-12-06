package pacman

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/arkan/regproxy/gateway/internal/config"
)

func TestHandlerTranslatesRepositoryPath(t *testing.T) {
	var gotPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	cfg := testConfig(backend.URL)
	handler, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://cache/pacman/repos/x86_64/core/core.db", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	want := "/repo/archlinux_x86_64/core/os/x86_64/core.db"
	if gotPath != want {
		t.Fatalf("backend path = %q, want %q", gotPath, want)
	}
}

func TestHandlerRejectsUnavailableCombination(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("backend must not be called")
	}))
	defer backend.Close()

	handler, err := New(testConfig(backend.URL))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://cache/pacman/repos/aarch64/multilib/multilib.db", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestHandlerRejectsEncodedTraversal(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("backend must not be called")
	}))
	defer backend.Close()

	handler, err := New(testConfig(backend.URL))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/pacman/repos/x86_64/core/%2e%2e/secret",
		"/pacman/repos/x86_64/core/%2fetc/passwd",
		"/pacman/repos/x86_64/core/..%2fsecret",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://cache"+path, nil)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("path %q: status = %d, want 404", path, rec.Code)
		}
	}
}

func testConfig(backend string) config.Pacman {
	return config.Pacman{
		Backend: backend,
		Architectures: map[string]config.Architecture{
			"x86_64": {
				PacolocoRepo: "archlinux_x86_64",
				Paths: map[string]string{
					"core":     "core/os/x86_64",
					"multilib": "multilib/os/x86_64",
				},
			},
			"aarch64": {
				PacolocoRepo: "archlinux_aarch64",
				Paths:        map[string]string{"core": "core/os/aarch64"},
			},
		},
		Repositories: map[string]config.Repository{
			"core":     {Architectures: []string{"x86_64", "aarch64"}},
			"multilib": {Architectures: []string{"x86_64"}},
		},
	}
}
