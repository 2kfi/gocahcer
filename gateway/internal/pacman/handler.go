// Package pacman translates the public pacman repository namespace to
// Pacoloco's native /repo/ routes.
package pacman

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/arkan/regproxy/gateway/internal/config"
)

// Handler serves public /pacman/repos/{arch}/{repo}/... requests.
type Handler struct {
	backend       *url.URL
	proxy         *httputil.ReverseProxy
	architectures map[string]config.Architecture
	repositories  map[string]config.Repository
}

// New builds a Pacman handler.
func New(cfg config.Pacman) (*Handler, error) {
	backend, err := url.Parse(cfg.Backend)
	if err != nil {
		return nil, err
	}
	h := &Handler{
		backend:       backend,
		architectures: cfg.Architectures,
		repositories:  cfg.Repositories,
	}
	h.proxy = httputil.NewSingleHostReverseProxy(backend)
	h.proxy.Director = h.director
	return h, nil
}

func (h *Handler) director(req *http.Request) {
	req.URL.Scheme = h.backend.Scheme
	req.URL.Host = h.backend.Host
	req.Host = h.backend.Host
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	arch, repo, rest, err := parsePublicPath(r.URL.EscapedPath())
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	repository, ok := h.repositories[repo]
	if !ok {
		http.Error(w, "unknown repository", http.StatusNotFound)
		return
	}
	if !contains(repository.Architectures, arch) {
		http.Error(w, "repository is not available for architecture", http.StatusNotFound)
		return
	}
	architecture, ok := h.architectures[arch]
	if !ok {
		http.Error(w, "unknown architecture", http.StatusNotFound)
		return
	}
	upstreamPath, ok := architecture.Paths[repo]
	if !ok || upstreamPath == "" {
		http.Error(w, "repository is not available for architecture", http.StatusNotFound)
		return
	}

	filename, err := safeFilename(rest)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	backendPath := "/repo/" + url.PathEscape(architecture.PacolocoRepo) + "/" +
		upstreamPath + "/" + filename
	r.URL.Path = backendPath
	r.URL.RawPath = ""
	h.proxy.ServeHTTP(w, r)
}

func parsePublicPath(path string) (arch, repo, rest string, err error) {
	const prefix = "/pacman/repos/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", "", errors.New("not a pacman repository path")
	}
	parts := strings.Split(strings.TrimPrefix(path, prefix), "/")
	if len(parts) < 3 {
		return "", "", "", errors.New("pacman repository path is incomplete")
	}
	arch, err = decodeSegment(parts[0])
	if err != nil {
		return "", "", "", err
	}
	repo, err = decodeSegment(parts[1])
	if err != nil {
		return "", "", "", err
	}
	rest = strings.Join(parts[2:], "/")
	return arch, repo, rest, nil
}

func safeFilename(path string) (string, error) {
	parts := strings.Split(path, "/")
	if len(parts) == 0 {
		return "", errors.New("package filename is missing")
	}
	for i, part := range parts {
		decoded, err := decodeSegment(part)
		if err != nil {
			return "", err
		}
		if decoded == "" || decoded == "." || decoded == ".." {
			return "", fmt.Errorf("invalid package path segment %q", decoded)
		}
		parts[i] = decoded
	}
	return strings.Join(parts, "/"), nil
}

func decodeSegment(segment string) (string, error) {
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		return "", errors.New("invalid escaped path")
	}
	if strings.ContainsAny(decoded, "/\\\x00") {
		return "", errors.New("invalid escaped path")
	}
	return decoded, nil
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
