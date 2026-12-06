package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// Error codes from the OCI distribution spec. Clients match on these strings,
// so they must not be reworded.
const (
	codeBlobUnknown         = "BLOB_UNKNOWN"
	codeDigestInvalid       = "DIGEST_INVALID"
	codeManifestUnknown     = "MANIFEST_UNKNOWN"
	codeManifestInvalid     = "MANIFEST_INVALID"
	codeNameInvalid         = "NAME_INVALID"
	codeUnsupported         = "UNSUPPORTED"
	codeUnauthorized        = "UNAUTHORIZED"
	codeBlobUploadInvalid   = "BLOB_UPLOAD_INVALID"
	codeBlobUploadUnknown   = "BLOB_UPLOAD_UNKNOWN"
	codeManifestBlobUnknown = "MANIFEST_BLOB_UNKNOWN"
)

// errorBody is the envelope every error response uses. Docker's client parses
// this shape specifically; a plain-text error makes pulls fail with an opaque
// message instead of a usable one.
type errorBody struct {
	Errors []errorDetail `json:"errors"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Detail  any    `json:"detail,omitempty"`
}

// writeError emits an OCI-compliant error response.
func writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	if status >= 500 {
		slog.Error("request failed",
			"method", r.Method, "path", r.URL.Path, "status", status, "code", code, "err", msg)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(errorBody{
		Errors: []errorDetail{{Code: code, Message: msg}},
	}); err != nil {
		slog.Debug("could not write error body", "err", err)
	}
}
