package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/route"
	"github.com/arkan/regproxy/internal/store"
)

// digestRef pairs a digest with its declared size.
type digestRef struct {
	digest digest.Digest
	size   int64
}

// digestOfReader computes the digest of everything readable from r.
func digestOfReader(r io.Reader) (digest.Digest, error) {
	h := digest.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return digest.Digest(digest.Algorithm + digest.DigestSeparator + hexEncode(h.Sum(nil))), nil
}

func hexEncode(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0x0f]
	}
	return string(out)
}

// handleUploadStart begins a blob upload.
//
// POST /v2/<name>/blobs/uploads
//
// Also handles cross-repository mounting: ?digest=<d>&from=<other> asks to
// reuse a blob we already hold rather than re-uploading it.
func (a *API) handleUploadStart(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "upload must be started with POST")
		return
	}
	if !a.authorize(w, r) {
		return
	}

	// Cross-repository mount: if we already have the blob, link it instead of
	// accepting the bytes. This is what makes pushing an image that shares base
	// layers with another cheap.
	if mount := r.URL.Query().Get("mount"); mount != "" {
		a.handleBlobMount(w, r, rt, mount, r.URL.Query().Get("from"))
		return
	}

	session, err := a.uploads.Start(rt.Repository)
	if err != nil {
		if err == errTooManyUploads {
			writeError(w, r, http.StatusServiceUnavailable, codeUnsupported, err.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not start upload")
		return
	}

	// The Location header is how the client finds the session for subsequent
	// chunks; without it the upload protocol cannot continue.
	w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%s", rt.Repository, session.id))
	w.Header().Set("Docker-Upload-UUID", session.id)
	w.Header().Set("Range", "0-0")
	w.WriteHeader(http.StatusAccepted)
}

// handleBlobMount links an existing blob into a repository instead of uploading
// it again.
func (a *API) handleBlobMount(w http.ResponseWriter, r *http.Request, rt *route.Route, mountDigest, fromRepo string) {
	d, err := digest.Parse(mountDigest)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeDigestInvalid, "invalid mount digest: "+err.Error())
		return
	}
	// fromRepo is advisory: the spec uses it to check authorization on the
	// source repository. We authorize the current one, which is where the blob
	// will live.

	if !a.store.HasBlob(d) {
		// Not held: the spec says fall back to starting a normal upload, which
		// the client does by retrying without the mount parameter.
		w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/", rt.Repository))
		w.WriteHeader(http.StatusAccepted)
		return
	}

	size, err := a.store.StatBlob(d)
	if err != nil {
		writeError(w, r, http.StatusNotFound, codeBlobUnknown, "blob unknown to registry")
		return
	}

	// Record the association so the blob survives collection for this
	// repository too.
	if err := a.linkBlob(rt.Repository, d, size); err != nil {
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not link blob")
		return
	}

	w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/%s", rt.Repository, d))
	w.Header().Set("Docker-Content-Digest", d.String())
	w.WriteHeader(http.StatusCreated)
}

// handleUpload operates on an existing session: PATCH appends, PUT finalizes,
// DELETE aborts, GET reports progress.
func (a *API) handleUpload(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	if !a.authorize(w, r) { return }
	session, err := a.uploads.Get(rt.UploadID, rt.Repository)
	if err != nil {
		if err == errUploadNotFound || err == errUploadWrongRepo {
			writeError(w, r, http.StatusNotFound, codeBlobUploadUnknown, "upload unknown to registry")
			return
		}
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "upload session error")
		return
	}
	defer session.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Range", fmt.Sprintf("0-%d", session.size-1))
		w.Header().Set("Docker-Upload-UUID", session.id)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		a.uploads.CancelLocked(session)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch:
		a.uploadAppend(w, r, session)
	case http.MethodPut:
		a.uploadFinish(w, r, rt, session)
	default:
		w.Header().Set("Allow", "GET, HEAD, PATCH, PUT, DELETE")
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "unsupported method on an upload")
	}
}

// uploadAppend streams a chunk into the session's temporary file.
func (a *API) uploadAppend(w http.ResponseWriter, r *http.Request, session *uploadSession) {
	originalSize := session.size
	if strings.TrimSpace(r.Header.Get("Content-Range")) == "" {
		writeError(w, r, http.StatusRequestedRangeNotSatisfiable, codeUnsupported, "Content-Range is required for upload chunks")
		return
	}
	expectedChunk, err := parseUploadContentRange(r.Header.Get("Content-Range"), originalSize)
	if err != nil {
		writeError(w, r, http.StatusRequestedRangeNotSatisfiable, codeUnsupported, err.Error())
		return
	}
	reader := io.Reader(r.Body)
	remaining := int64(0)
	limited := a.uploads.maxBlobBytes > 0
	if limited {
		remaining = a.uploads.maxBlobBytes - originalSize
		if remaining < 0 { remaining = 0 }
		reader = &io.LimitedReader{R:r.Body, N:remaining+1}
	}
	n, copyErr := io.Copy(session.file, reader)
	if copyErr != nil {
		if err := rollbackUpload(session, originalSize); err != nil {
			writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not restore upload after a failed chunk")
		} else {
			writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not write upload chunk")
		}
		return
	}
	if limited && n > remaining {
		_ = rollbackUpload(session, originalSize)
		writeError(w, r, http.StatusRequestEntityTooLarge, codeUnsupported, "upload exceeds the configured maximum blob size")
		return
	}
	if n != expectedChunk {
		_ = rollbackUpload(session, originalSize)
		writeError(w, r, http.StatusRequestedRangeNotSatisfiable, codeUnsupported, "chunk size does not match Content-Range")
		return
	}
	session.size = originalSize + n
	session.updatedAt = time.Now()
	w.Header().Set("Location", uploadLocation(r.URL.Path, session.id))
	w.Header().Set("Range", fmt.Sprintf("0-%d", session.size-1))
	w.Header().Set("Docker-Upload-UUID", session.id)
	w.WriteHeader(http.StatusAccepted)
}

// uploadFinish verifies and stores a completed upload.
func (a *API) uploadFinish(w http.ResponseWriter, r *http.Request, rt *route.Route, session *uploadSession) {
	originalSize := session.size
	expectedChunk, err := parseUploadContentRange(r.Header.Get("Content-Range"), originalSize)
	if err != nil {
		writeError(w, r, http.StatusRequestedRangeNotSatisfiable, codeUnsupported, err.Error())
		return
	}
	reader := io.Reader(r.Body)
	remaining := int64(0)
	limited := a.uploads.maxBlobBytes > 0
	if limited {
		remaining = a.uploads.maxBlobBytes - originalSize
		if remaining < 0 { remaining = 0 }
		reader = &io.LimitedReader{R:r.Body, N:remaining+1}
	}
	n, copyErr := io.Copy(session.file, reader)
	if copyErr != nil {
		_ = rollbackUpload(session, originalSize)
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not write upload")
		return
	}
	if limited && n > remaining {
		a.uploads.CancelLocked(session)
		writeError(w, r, http.StatusRequestEntityTooLarge, codeUnsupported, "upload exceeds the configured maximum blob size")
		return
	}
	if expectedChunk < 0 && n > 0 {
		_ = rollbackUpload(session, originalSize)
		writeError(w, r, http.StatusRequestedRangeNotSatisfiable, codeUnsupported, "Content-Range is required when the final PUT carries bytes")
		return
	}
	if expectedChunk >= 0 && n != expectedChunk {
		_ = rollbackUpload(session, originalSize)
		writeError(w, r, http.StatusRequestedRangeNotSatisfiable, codeUnsupported, "final chunk size does not match Content-Range")
		return
	}
	session.size = originalSize + n
	session.updatedAt = time.Now()

	dgstParam := r.URL.Query().Get("digest")
	if dgstParam == "" {
		writeError(w, r, http.StatusBadRequest, codeDigestInvalid, "a digest query parameter is required")
		return
	}
	d, err := digest.Parse(dgstParam)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeDigestInvalid, "invalid digest: "+err.Error())
		return
	}
	committed, size, err := a.uploads.Commit(session, digestRef{digest:d, size:session.size})
	if err != nil {
		if errors.Is(err, store.ErrDigestMismatch) {
			writeError(w, r, http.StatusBadRequest, codeDigestInvalid, err.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not store upload")
		return
	}
	if err := a.linkBlob(rt.Repository, committed, size); err != nil {
		a.log.Warn("could not link uploaded blob", "repo", rt.Repository, "err", err)
	}
	w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/%s", rt.Repository, committed))
	w.Header().Set("Docker-Content-Digest", committed.String())
	w.WriteHeader(http.StatusCreated)
}

func parseUploadContentRange(value string, offset int64) (int64, error) {
	if value == "" { return -1, nil }
	first, last, ok := strings.Cut(value, "-")
	if !ok || strings.Contains(last, "-") || !isDecimal(first) || !isDecimal(last) {
		return -1, fmt.Errorf("invalid Content-Range %q; expected start-end", value)
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil { return -1, fmt.Errorf("invalid Content-Range %q", value) }
	end, err := strconv.ParseInt(last, 10, 64)
	if err != nil || end < start || start != offset {
		return -1, fmt.Errorf("Content-Range must begin at byte %d", offset)
	}
	return end-start+1, nil
}

func isDecimal(value string) bool {
	if value == "" { return false }
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' { return false }
	}
	return true
}

func rollbackUpload(session *uploadSession, size int64) error {
	if err := session.file.Truncate(size); err != nil { return err }
	if _, err := session.file.Seek(size, io.SeekStart); err != nil { return err }
	session.size = size
	return nil
}

// handlePutBlob completes a monolithic upload in one request.
func (a *API) handlePutBlob(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	if !a.authorize(w, r) {
		return
	}
	// PUT /v2/<name>/blobs/uploads/<id>?digest= is the same operation as
	// handleUpload's PUT branch; this path exists so a client that skips the
	// POST still lands somewhere sensible.
	if rt.UploadID != "" {
		a.handleUpload(w, r, rt)
		return
	}
	writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "start an upload with POST")
}

// handleManifestWrite stores or deletes a manifest.
func (a *API) handleManifestWrite(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	if !a.authorize(w, r) {
		return
	}

	switch r.Method {
	case http.MethodPut:
		a.putManifest(w, r, rt)
	case http.MethodDelete:
		a.deleteManifest(w, r, rt)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "unsupported method on a manifest")
	}
}

// putManifest stores a manifest and binds it to a tag or digest.
//
// The manifest is verified before it is stored: its digest must match the
// reference, and every layer and config it names must already be present. A
// manifest pointing at blobs we do not have is exactly how a registry ends up
// serving "manifest blob unknown" to its clients.
func (a *API) putManifest(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	const maxManifest = 32 << 20
	body, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeUnsupported, "could not read manifest")
		return
	}
	if len(body) > maxManifest {
		writeError(w, r, http.StatusRequestEntityTooLarge, codeUnsupported, "manifest is too large")
		return
	}
	if len(body) == 0 {
		writeError(w, r, http.StatusBadRequest, codeUnsupported, "manifest body is empty")
		return
	}

	d := digest.FromBytes(body)

	// A digest reference must match the body.
	if _, err := digest.Parse(rt.Reference); err == nil && rt.Reference != d.String() {
		writeError(w, r, http.StatusBadRequest, codeDigestInvalid,
			fmt.Sprintf("manifest hashes to %s but was pushed as %s", d, rt.Reference))
		return
	}

	mediaType := r.Header.Get("Content-Type")
	if mediaType == "" {
		mediaType = detectMediaType(body)
	}

	// Verify that every referenced blob is present.
	missing, err := a.missingBlobs(body)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeUnsupported, "could not parse manifest: "+err.Error())
		return
	}
	if len(missing) > 0 {
		writeError(w, r, http.StatusBadRequest, codeManifestBlobUnknown,
			fmt.Sprintf("manifest references blobs that are not present: %s", strings.Join(missing, ", ")))
		return
	}

	if err := a.store.PutManifestVerified(d, mediaType, body); err != nil {
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not store manifest")
		return
	}

	repo, err := a.repository(rt)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeNameInvalid, err.Error())
		return
	}
	if _, err := digest.Parse(rt.Reference); err != nil {
		if err := repo.Set(rt.Reference, d, mediaType); err != nil {
			writeError(w, r, http.StatusBadRequest, codeUnsupported, "invalid tag: "+err.Error())
			return
		}
	}

	w.Header().Set("Location", fmt.Sprintf("/v2/%s/manifests/%s", rt.Repository, d))
	w.Header().Set("Docker-Content-Digest", d.String())
	w.WriteHeader(http.StatusCreated)
}

// deleteManifest removes a tag, or a manifest when referenced by digest.
func (a *API) deleteManifest(w http.ResponseWriter, r *http.Request, rt *route.Route) {
	repo, err := a.repository(rt)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeNameInvalid, err.Error())
		return
	}

	if _, err := digest.Parse(rt.Reference); err == nil {
		d := digest.Digest(rt.Reference)
		if !a.store.HasManifest(d) {
			writeError(w, r, http.StatusNotFound, codeManifestUnknown, "manifest unknown to registry")
			return
		}
		if err := a.store.DeleteManifest(d); err != nil {
			writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not delete manifest")
			return
		}
		// Any tag still pointing at it is now dangling and must go too, or a
		// pull would resolve the tag and find nothing.
		for _, name := range repo.TagNames() {
			if e, ok := repo.ResolveStale(name); ok && e.Digest == d {
				_ = repo.Delete(name)
			}
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}

	if _, ok := repo.ResolveStale(rt.Reference); !ok {
		writeError(w, r, http.StatusNotFound, codeManifestUnknown, "manifest unknown to registry")
		return
	}
	if err := repo.Delete(rt.Reference); err != nil {
		writeError(w, r, http.StatusInternalServerError, codeUnsupported, "could not delete tag")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// linkBlob records that a repository contains a blob.
//
// Blobs are stored globally by digest, so "linking" only matters for the
// repository's own view; it keeps the association explicit for future
// per-repository accounting and deletion.
func (a *API) linkBlob(repo string, d digest.Digest, size int64) error {
	repoKey := a.cfg.DefaultUpstream + "/" + repo
	handle, err := a.store.Repository(repoKey)
	if err != nil {
		return err
	}
	// Record the blob so a later collection knows this repository uses it.
	return handle.LinkBlob(d, size)
}

// missingBlobs returns the digests a manifest references that are not present.
func (a *API) missingBlobs(body []byte) ([]string, error) {
	var m struct {
		Config    json.RawMessage   `json:"config"`
		Layers    []json.RawMessage `json:"layers"`
		Manifests []json.RawMessage `json:"manifests"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}

	refs := make([]json.RawMessage, 0, len(m.Layers)+len(m.Manifests)+1)
	if len(m.Config) > 0 {
		refs = append(refs, m.Config)
	}
	refs = append(refs, m.Layers...)
	refs = append(refs, m.Manifests...)

	var missing []string
	for _, raw := range refs {
		var ref struct {
			Digest string `json:"digest"`
		}
		if err := json.Unmarshal(raw, &ref); err != nil || ref.Digest == "" {
			continue
		}
		d, err := digest.Parse(ref.Digest)
		if err != nil {
			return nil, fmt.Errorf("malformed digest %q in manifest", ref.Digest)
		}
		// Sub-manifests of an index are manifests, not blobs.
		if a.store.HasManifest(d) {
			continue
		}
		if !a.store.HasBlob(d) {
			missing = append(missing, d.String())
		}
	}
	return missing, nil
}

// detectMediaType infers a manifest's media type from its shape.
func detectMediaType(body []byte) string {
	var probe struct {
		MediaType string            `json:"mediaType"`
		Manifests json.RawMessage   `json:"manifests"`
		Layers    []json.RawMessage `json:"layers"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return "application/vnd.oci.image.manifest.v1+json"
	}
	if probe.MediaType != "" {
		return probe.MediaType
	}
	if len(probe.Manifests) > 0 {
		return "application/vnd.oci.image.index.v1+json"
	}
	return "application/vnd.oci.image.manifest.v1+json"
}

// authorize gates a write request.
func (a *API) authorize(w http.ResponseWriter, r *http.Request) bool {
	if a.auth == nil {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "write access is disabled", http.StatusMethodNotAllowed)
		return false
	}
	return a.auth.AuthorizeWrite(w, r)
}

// uploadLocation rewrites a session URL to the canonical form.
func uploadLocation(requestPath, id string) string {
	i := strings.LastIndex(requestPath, "/uploads/")
	if i < 0 {
		return "/uploads/" + id
	}
	return requestPath[:i+len("/uploads/")] + id
}
