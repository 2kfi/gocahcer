// Package gateway dispatches public requests to the unified proxy backends.
package gateway

import (
	"net/http"
	"strings"
)

// Routes contains the handlers and public prefixes enabled by the gateway.
type Routes struct {
	OCI        http.Handler
	Pacman     http.Handler
	APT        http.Handler
	PyPI       http.Handler
	APTPrefix  string
	PyPIPrefix string
}

// Handler is the top-level public request dispatcher.
type Handler struct {
	routes Routes
}

// New builds the public dispatcher.
func New(routes Routes) *Handler {
	return &Handler{routes: routes}
}

// ServeHTTP routes requests by their public path.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	switch {
	case path == "/v2" || strings.HasPrefix(path, "/v2/"):
		if h.routes.OCI != nil {
			h.routes.OCI.ServeHTTP(w, r)
			return
		}
	case strings.HasPrefix(path, "/pacman/repos/"):
		if h.routes.Pacman != nil {
			h.routes.Pacman.ServeHTTP(w, r)
			return
		}
	case h.routes.APT != nil && h.routes.APTPrefix != "" &&
		strings.HasPrefix(path, h.routes.APTPrefix):
		h.routes.APT.ServeHTTP(w, r)
		return
	case h.routes.PyPI != nil && h.routes.PyPIPrefix != "" &&
		strings.HasPrefix(path, h.routes.PyPIPrefix):
		h.routes.PyPI.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}
