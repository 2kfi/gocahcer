// Package packageproxy provides safe, prefix-mounted reverse proxies for
// external package-cache services such as apt-cacher-ng and devpi.
package packageproxy

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// Handler forwards one configured public path prefix to an HTTP cache backend.
// The backend remains responsible for caching; this handler only routes traffic.
type Handler struct {
	prefix      string
	stripPrefix bool
	proxy       *httputil.ReverseProxy
}

// New creates a package-cache proxy.
//
// When stripPrefix is true, the public prefix is removed before forwarding
// (apt-cacher-ng mirror-style paths). When false, the full request path is
// preserved (devpi's native /root/pypi/... paths).
//
// outsideURL, when set, is sent as X-outside-url for backends such as devpi
// that need to generate links using their public URL behind a reverse proxy.
func New(backend, prefix string, stripPrefix bool, outsideURL string) (*Handler, error) {
	target, err := url.Parse(backend)
	if err != nil {
		return nil, fmt.Errorf("parse package-cache backend: %w", err)
	}
	if (target.Scheme != "http" && target.Scheme != "https") ||
		target.Host == "" || target.User != nil ||
		target.RawQuery != "" || target.Fragment != "" {
		return nil, fmt.Errorf("package-cache backend must be an absolute HTTP(S) URL without credentials, query, or fragment: %q", backend)
	}
	if err := validatePrefix(prefix); err != nil {
		return nil, fmt.Errorf("invalid public prefix: %w", err)
	}
	if outsideURL != "" {
		u, err := url.Parse(outsideURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
			u.Host == "" || u.User != nil || u.RawQuery != "" ||
			u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("outside_url must be an absolute HTTP(S) origin: %q", outsideURL)
		}
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		// Never allow a client-supplied value to control the backend's public
		// URL generation.
		req.Header.Del("X-outside-url")
		if outsideURL != "" {
			req.Header.Set("X-outside-url", outsideURL)
		}
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "package-cache backend unavailable", http.StatusBadGateway)
	}

	return &Handler{
		prefix:      prefix,
		stripPrefix: stripPrefix,
		proxy:       proxy,
	}, nil
}

// ServeHTTP validates and translates the path before forwarding it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	escapedPath := r.URL.EscapedPath()
	if !strings.HasPrefix(escapedPath, h.prefix) {
		http.NotFound(w, r)
		return
	}

	path, err := translatedPath(escapedPath, h.prefix, h.stripPrefix)
	if err != nil {
		http.Error(w, "invalid package-cache path", http.StatusNotFound)
		return
	}
	r.URL.Path = path
	r.URL.RawPath = ""
	h.proxy.ServeHTTP(w, r)
}

func validatePrefix(prefix string) error {
	if prefix == "" || prefix == "/" ||
		!strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") ||
		strings.Contains(prefix, "//") || strings.ContainsAny(prefix, "\\?#%\x00") {
		return errors.New("prefix must be a clean absolute path ending in /")
	}
	for _, r := range prefix {
		if !isUnescapedPathChar(r) {
			return fmt.Errorf("prefix character %q must be URL-escaped", r)
		}
	}
	for _, segment := range strings.Split(strings.Trim(prefix, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid prefix segment %q", segment)
		}
	}
	return nil
}

func isUnescapedPathChar(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case 45, 46, 95, 126, 33, 36, 38, 39, 40, 41, 42, 43, 44, 59, 61, 58, 64, 47:
		return true
	default:
		return false
	}
}

// translatedPath unescapes each path component independently. Encoded'()*+,;=:@/", r)
}

// translatedPath unescapes each path component independently. Encoded
// separators are rejected so an encoded slash cannot smuggle an extra segment
// past the path validation.
func translatedPath(escapedPath, prefix string, stripPrefix bool) (string, error) {
	remainder := escapedPath
	if stripPrefix {
		remainder = strings.TrimPrefix(remainder, prefix)
	} else {
		remainder = strings.TrimPrefix(remainder, "/")
	}

	trailingSlash := strings.HasSuffix(remainder, "/")
	remainder = strings.TrimSuffix(remainder, "/")
	if remainder == "" {
		return "/", nil
	}

	rawSegments := strings.Split(remainder, "/")
	segments := make([]string, len(rawSegments))
	for i, raw := range rawSegments {
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			return "", errors.New("invalid escaped path segment")
		}
		if decoded == "" || decoded == "." || decoded == ".." ||
			strings.ContainsAny(decoded, "/\\\x00") {
			return "", fmt.Errorf("invalid path segment %q", decoded)
		}
		segments[i] = decoded
	}

	path := "/" + strings.Join(segments, "/")
	if trailingSlash {
		path += "/"
	}
	return path, nil
}
