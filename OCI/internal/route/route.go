// Package route parses OCI Distribution API request paths and decides which
// upstream registry serves them.
//
// Clients reach this server two different ways, and both must work:
//
//	mirror   /v2/library/python/manifests/3.14          -> Docker Hub
//	prefixed /v2/ghcr.io/foo/bar/manifests/v1           -> ghcr.io
//
// The rule is one line: if the first path component names a configured
// upstream, that upstream serves the request and the component is stripped
// before the name reaches the store. Otherwise the request belongs to Docker
// Hub and the name is kept as-is. That makes the mirror path a special case of
// the general path rather than a separate code route.
package route

import (
	"fmt"
	"strings"
)

// Kind is the kind of resource a request addresses.
type Kind int

const (
	// KindBase is the /v2/ version check.
	KindBase Kind = iota
	// KindCatalog is /v2/_catalog.
	KindCatalog
	// KindTags is /v2/<name>/tags/list.
	KindTags
	// KindManifest is /v2/<name>/manifests/<ref>, where ref is a tag or digest.
	KindManifest
	// KindBlob is /v2/<name>/blobs/<digest>.
	KindBlob
	// KindUploadStart is POST /v2/<name>/blobs/uploads.
	KindUploadStart
	// KindUpload is any other operation on /v2/<name>/blobs/uploads/<id>.
	KindUpload
	// KindUnknown is anything else, which callers should reject.
	KindUnknown
)

func (k Kind) String() string {
	switch k {
	case KindBase:
		return "base"
	case KindCatalog:
		return "catalog"
	case KindTags:
		return "tags"
	case KindManifest:
		return "manifest"
	case KindBlob:
		return "blob"
	case KindUploadStart:
		return "upload-start"
	case KindUpload:
		return "upload"
	default:
		return "unknown"
	}
}

// Route is a parsed request path.
type Route struct {
	// Kind is the resource being addressed.
	Kind Kind
	// Upstream is the registry host that serves this request, as configured.
	// Empty for requests that are not repository-scoped.
	Upstream string
	// Repository is the name to store and forward upstream, with any upstream
	// prefix already stripped.
	Repository string
	// Reference is the tag or digest for manifest requests.
	Reference string
	// UploadID is the session identifier for upload requests.
	UploadID string
	// Query holds the request's query parameters relevant to routing.
	Query map[string][]string
}

// ParseError describes why a path could not be routed.
type ParseError struct {
	Path   string
	Reason string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("cannot route %q: %s", e.Path, e.Reason)
}

// Upstreams maps an upstream name to its configured entry. A repository whose
// first path component matches a key is served by that upstream; everything
// else falls through to Default.
type Upstreams struct {
	// Default serves requests that name no known upstream.
	Default string
	// names is the set of configured upstream names, precomputed so routing
	// does no linear scan per request.
	names map[string]bool
}

// NewUpstreams builds a lookup set from the default host and all names.
func NewUpstreams(defaultHost string, names []string) *Upstreams {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return &Upstreams{Default: defaultHost, names: set}
}

// Parse decodes a request path into a Route.
func (u *Upstreams) Parse(path string, query map[string][]string) (*Route, error) {
	const prefix = "/v2/"
	if path == "/v2" || path == "/v2/" {
		return &Route{Kind: KindBase, Query: query}, nil
	}
	if !strings.HasPrefix(path, prefix) {
		return nil, &ParseError{Path: path, Reason: "does not start with /v2/"}
	}

	rest := strings.TrimPrefix(path, prefix)
	if rest == "" {
		return &Route{Kind: KindBase, Query: query}, nil
	}
	if rest == "_catalog" {
		return &Route{Kind: KindCatalog, Query: query}, nil
	}

	// Strip a trailing slash before matching. Clients send both spellings:
	// Docker POSTs to "/v2/<name>/blobs/uploads/" with the slash, while some
	// tools omit it. Without normalizing, the trailing-slash form fails the
	// "/blobs/uploads" test and then matches "/blobs/" with a reference of
	// "uploads/", which is not a digest, and the upload never starts.
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return &Route{Kind: KindBase, Query: query}, nil
	}

	// Split the resource selector off the end. Repository names may contain
	// slashes and may even contain these words as components, so the selector
	// has to be found from the right.
	switch {
	case strings.HasSuffix(rest, "/tags/list"):
		name := strings.TrimSuffix(rest, "/tags/list")
		return u.repo(KindTags, name, "", "", query)

	case hasOperation(rest, "/manifests/"):
		name, ref := splitLast(rest, "/manifests/")
		if ref == "" {
			return nil, &ParseError{Path: path, Reason: "manifest request has no reference"}
		}
		return u.repo(KindManifest, name, ref, "", query)

	case strings.HasSuffix(rest, "/blobs/uploads"):
		name := strings.TrimSuffix(rest, "/blobs/uploads")
		return u.repo(KindUploadStart, name, "", "", query)

	case hasOperation(rest, "/blobs/uploads/"):
		name, id := splitLast(rest, "/blobs/uploads/")
		if id == "" {
			return nil, &ParseError{Path: path, Reason: "upload request has no session id"}
		}
		return u.repo(KindUpload, name, "", id, query)

	case hasOperation(rest, "/blobs/"):
		name, dgst := splitLast(rest, "/blobs/")
		if dgst == "" {
			return nil, &ParseError{Path: path, Reason: "blob request has no digest"}
		}
		return u.repo(KindBlob, name, dgst, "", query)
	}

	return nil, &ParseError{Path: path, Reason: "unrecognized resource"}
}

// repo applies upstream resolution to a parsed repository name.
func (u *Upstreams) repo(kind Kind, name, ref, uploadID string, query map[string][]string) (*Route, error) {
	if name == "" {
		return nil, &ParseError{Reason: "repository name is empty"}
	}

	upstream, repo := u.resolve(name)
	return &Route{
		Kind:       kind,
		Upstream:   upstream,
		Repository: repo,
		Reference:  ref,
		UploadID:   uploadID,
		Query:      query,
	}, nil
}

// resolve strips a leading upstream name from the repository path.
//
//	ghcr.io/foo/bar -> upstream ghcr.io,     repository foo/bar
//	library/python   -> upstream <default>,   repository library/python
func (u *Upstreams) resolve(name string) (upstream, repo string) {
	first, rest, found := strings.Cut(name, "/")
	if found && u.names[first] {
		return first, rest
	}
	// A bare upstream name with no path, e.g. "ghcr.io", addresses that
	// upstream's root. There is no repository to serve, so keep it intact and
	// let the caller reject the empty repository.
	if !found && u.names[name] {
		return name, name
	}
	return u.Default, name
}

// hasOperation reports whether path ends with an operation segment followed by
// a non-empty remainder, e.g. "library/python/manifests/3.14".
func hasOperation(path, op string) bool {
	i := strings.LastIndex(path, op)
	return i >= 0 && len(path) > i+len(op)
}

// splitLast splits on the rightmost occurrence of sep.
func splitLast(path, sep string) (before, after string) {
	i := strings.LastIndex(path, sep)
	if i < 0 {
		return path, ""
	}
	return path[:i], path[i+len(sep):]
}

// IsDigest reports whether a reference is a digest rather than a tag. A manifest
// reference is either, and the two are handled very differently: a digest is
// immutable and cached forever, a tag is a mutable pointer that must be
// revalidated.
func IsDigest(ref string) bool {
	return strings.Contains(ref, ":") && !strings.HasPrefix(ref, "sha256:")
}

// LocalReference returns the reference as it should be recorded in the store.
func LocalReference(ref string) string { return ref }
