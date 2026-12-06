// Package gateway dispatches public requests to the unified proxy backends.
package gateway

import (
	"net/http"
	"strings"
)

// Handler is the top-level public request dispatcher.
type Handler struct {
	OCI    http.Handler
	Pacman http.Handler
}

// New builds the public dispatcher.
func New(oci, pacman http.Handler) *Handler {
	return &Handler{OCI: oci, Pacman: pacman}
}

// ServeHTTP routes requests by their public path.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/v2" || strings.HasPrefix(r.URL.Path, "/v2/"):
		h.OCI.ServeHTTP(w, r)
	case strings.HasPrefix(r.URL.Path, "/pacman/repos/"):
		h.Pacman.ServeHTTP(w, r)
	default:
		http.NotFound(w, r)
	}
}
