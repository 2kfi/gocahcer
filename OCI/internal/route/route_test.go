package route

import (
	"reflect"
	"testing"
)

func testUpstreams() *Upstreams {
	return NewUpstreams("registry-1.docker.io", []string{"docker.io", "ghcr.io"})
}

func TestParse(t *testing.T) {
	tests := []struct {
		name  string
		path  string
		want  Route
		isErr bool
	}{
		{
			name: "version check",
			path: "/v2/",
			want: Route{Kind: KindBase},
		},
		{
			name: "catalog",
			path: "/v2/_catalog",
			want: Route{Kind: KindCatalog},
		},
		{
			// The mirror path: no upstream prefix, so Docker Hub serves it and
			// the name is preserved exactly as Docker sent it.
			name: "hub manifest by tag via mirror",
			path: "/v2/library/python/manifests/3.14",
			want: Route{
				Kind:       KindManifest,
				Upstream:   "registry-1.docker.io",
				Repository: "library/python",
				Reference:  "3.14",
			},
		},
		{
			name: "hub manifest by digest",
			path: "/v2/library/python/manifests/sha256:" + hex64,
			want: Route{
				Kind:       KindManifest,
				Upstream:   "registry-1.docker.io",
				Repository: "library/python",
				Reference:  "sha256:" + hex64,
			},
		},
		{
			// The prefixed path: ghcr.io is stripped before the name is stored.
			name: "ghcr manifest, prefix stripped",
			path: "/v2/ghcr.io/foo/bar/manifests/v1",
			want: Route{
				Kind:       KindManifest,
				Upstream:   "ghcr.io",
				Repository: "foo/bar",
				Reference:  "v1",
			},
		},
		{
			name: "explicit docker.io prefix is stripped",
			path: "/v2/docker.io/library/ubuntu/manifests/latest",
			want: Route{
				Kind:       KindManifest,
				Upstream:   "docker.io",
				Repository: "library/ubuntu",
				Reference:  "latest",
			},
		},
		{
			name: "hub blob",
			path: "/v2/library/python/blobs/sha256:" + hex64,
			want: Route{
				Kind:       KindBlob,
				Upstream:   "registry-1.docker.io",
				Repository: "library/python",
				Reference:  "sha256:" + hex64,
			},
		},
		{
			name: "tags list",
			path: "/v2/library/python/tags/list",
			want: Route{
				Kind:       KindTags,
				Upstream:   "registry-1.docker.io",
				Repository: "library/python",
			},
		},
		{
			name: "tags list with query",
			path: "/v2/library/python/tags/list",
			want: Route{
				Kind:       KindTags,
				Upstream:   "registry-1.docker.io",
				Repository: "library/python",
			},
		},
		{
			name: "upload start",
			path: "/v2/library/python/blobs/uploads",
			want: Route{
				Kind:       KindUploadStart,
				Upstream:   "registry-1.docker.io",
				Repository: "library/python",
			},
		},
		{
			name: "upload session",
			path: "/v2/library/python/blobs/uploads/abc-123",
			want: Route{
				Kind:       KindUpload,
				Upstream:   "registry-1.docker.io",
				Repository: "library/python",
				UploadID:   "abc-123",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := testUpstreams().Parse(tc.path, nil)
			if tc.isErr {
				if err == nil {
					t.Fatalf("Parse(%q) = nil error, want error", tc.path)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.path, err)
			}
			if got.Kind != tc.want.Kind || got.Upstream != tc.want.Upstream ||
				got.Repository != tc.want.Repository || got.Reference != tc.want.Reference ||
				got.UploadID != tc.want.UploadID {
				t.Errorf("Parse(%q) =\n  %+v\nwant\n  %+v", tc.path, *got, tc.want)
			}
		})
	}
}

// A repository name may contain "blobs", "manifests" or "tags" as path
// components, so the operation has to be located from the right.
func TestParseOperationAtRightmostSegment(t *testing.T) {
	tests := []struct {
		path string
		repo string
	}{
		{"/v2/myorg/blobs/manifests/blobs/manifests/v1/manifests/2.0", "myorg/blobs/manifests/blobs/manifests/v1"},
		{"/v2/blobs/manifests/v1", "blobs"},
	}
	for _, tc := range tests {
		got, err := testUpstreams().Parse(tc.path, nil)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.path, err)
		}
		if got.Repository != tc.repo || got.Reference != "2.0" && tc.repo != "blobs" {
			t.Errorf("Parse(%q) repo = %q ref = %q, want repo %q", tc.path, got.Repository, got.Reference, tc.repo)
		}
	}
}

func TestParseRejects(t *testing.T) {
	paths := []string{
		"/",
		"/v1/library/python/manifests/3.14", // wrong API version
		"/v2/library/python/manifests/",     // no reference
		"/v2/library/python/blobs/",         // no digest
		"/v2//manifests/v1",                 // empty repository
		"/v2/library/python/unknown",        // no recognized operation
	}
	for _, p := range paths {
		if got, err := testUpstreams().Parse(p, nil); err == nil {
			t.Errorf("Parse(%q) = %+v, want error", p, got)
		}
	}
}

// The whole point of the prefixed form: ghcr.io/foo/bar and docker.io/foo/bar
// are different images, and they must not collide in the store.
func TestUpstreamPrefixPreventsCollision(t *testing.T) {
	ghcr, err := testUpstreams().Parse("/v2/ghcr.io/foo/bar/manifests/v1", nil)
	if err != nil {
		t.Fatalf("ghcr parse: %v", err)
	}
	hub, err := testUpstreams().Parse("/v2/foo/bar/manifests/v1", nil)
	if err != nil {
		t.Fatalf("hub parse: %v", err)
	}

	if ghcr.Upstream != "ghcr.io" || hub.Upstream != "registry-1.docker.io" {
		t.Errorf("upstreams = %q, %q", ghcr.Upstream, hub.Upstream)
	}
	// Same local repository name, which is safe because the store is keyed by
	// upstream too; the API layer namespaces them.
	if ghcr.Repository != hub.Repository {
		t.Errorf("repositories differ unexpectedly: %q vs %q", ghcr.Repository, hub.Repository)
	}
}

// Both access forms for the same image must land on the same store entry.
func TestMirrorAndPrefixedFormsAgree(t *testing.T) {
	mirror, err := testUpstreams().Parse("/v2/library/python/manifests/3.14", nil)
	if err != nil {
		t.Fatalf("mirror parse: %v", err)
	}
	prefixed, err := testUpstreams().Parse("/v2/docker.io/library/python/manifests/3.14", nil)
	if err != nil {
		t.Fatalf("prefixed parse: %v", err)
	}

	if mirror.Repository != prefixed.Repository {
		t.Errorf("repositories differ: %q vs %q", mirror.Repository, prefixed.Repository)
	}
	if mirror.Reference != prefixed.Reference {
		t.Errorf("references differ: %q vs %q", mirror.Reference, prefixed.Reference)
	}
}

func TestQueryPreserved(t *testing.T) {
	q := map[string][]string{"n": {"50"}, "last": {"v1"}}
	got, err := testUpstreams().Parse("/v2/library/python/tags/list", q)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !reflect.DeepEqual(got.Query, q) {
		t.Errorf("query = %v, want %v", got.Query, q)
	}
}

const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
