package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDispatchesConfiguredBackends(t *testing.T) {
	makeHandler := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Backend", name)
			w.WriteHeader(http.StatusNoContent)
		})
	}
	h := New(Routes{
		OCI:        makeHandler("oci"),
		Pacman:     makeHandler("pacman"),
		APT:        makeHandler("apt"),
		PyPI:       makeHandler("pypi"),
		APTPrefix:  "/apt/",
		PyPIPrefix: "/root/pypi/",
	})

	tests := []struct {
		path string
		want string
	}{
		{"/v2/", "oci"},
		{"/pacman/repos/x86_64/core/core.db", "pacman"},
		{"/apt/deb.debian.org/debian/dists/stable/InRelease", "apt"},
		{"/root/pypi/+simple/example/", "pypi"},
	}
	for _, test := range tests {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://cache"+test.path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s: status = %d, want 204", test.path, rec.Code)
		}
		if got := rec.Header().Get("X-Backend"); got != test.want {
			t.Errorf("%s: backend = %q, want %q", test.path, got, test.want)
		}
	}
}

func TestDisabledPackageBackendsReturnNotFound(t *testing.T) {
	h := New(Routes{
		OCI:    http.NotFoundHandler(),
		Pacman: http.NotFoundHandler(),
	})
	for _, path := range []string{
		"/apt/deb.debian.org/debian/dists/stable/InRelease",
		"/root/pypi/+simple/example/",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://cache"+path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, rec.Code)
		}
	}
}
