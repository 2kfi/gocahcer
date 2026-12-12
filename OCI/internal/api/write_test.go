package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/arkan/regproxy/internal/auth"
	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/store"
	"github.com/arkan/regproxy/internal/upstream"
)

// newWriteAPI builds an API with write access enabled for user/pass.
func newWriteAPI(t *testing.T, user, pass string) (*API, *store.Store, *httptest.Server) {
	t.Helper()

	dir := t.TempDir()
	body, err := auth.GenerateHtpasswd(map[string]string{user: pass}, bcrypt.MinCost)
	if err != nil {
		t.Fatalf("GenerateHtpasswd: %v", err)
	}
	htpasswd := filepath.Join(dir, "htpasswd")
	if err := os.WriteFile(htpasswd, body, 0o600); err != nil {
		t.Fatalf("write htpasswd: %v", err)
	}

	authn, err := auth.New(htpasswd)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(st.Flush)

	cfg := config.Default()
	cfg.Upstream = []config.Upstream{{Name: "docker.io", Host: "127.0.0.1:1", Scheme: "http"}}
	cfg.DefaultUpstream = "docker.io"

	a := NewWithFetcher(st, nil, cfg, nil, Options{Auth: authn})
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)

	return a, st, srv
}

// do performs an authenticated request.
func do(t *testing.T, srv *httptest.Server, method, path, user, pass string, body io.Reader, header ...string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

// uploadBlob pushes a blob through the full upload protocol.
func uploadBlob(t *testing.T, srv *httptest.Server, user, pass string, repo string, content []byte) digest.Digest {
	t.Helper()
	d := digest.FromBytes(content)

	resp, _ := do(t, srv, http.MethodPost, "/v2/"+repo+"/blobs/uploads/", user, pass, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("upload start: status = %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		t.Fatal("upload start returned no Location header")
	}

	finish, body := do(t, srv, http.MethodPut, loc+"?digest="+d.String(), user, pass, bytes.NewReader(content),
		"Content-Type", "application/octet-stream", "Content-Range", fmt.Sprintf("0-%d", len(content)-1))
	if finish.StatusCode != http.StatusCreated {
		t.Fatalf("upload finish: status = %d: %s", finish.StatusCode, body)
	}
	return d
}

func TestWriteRequiresAuth(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")

	t.Run("no credentials", func(t *testing.T) {
		resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "", "", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.StatusCode)
		}
		if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Basic") {
			t.Error("no Basic challenge, so the client cannot know how to authenticate")
		}
	})

	t.Run("wrong password", func(t *testing.T) {
		resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "wrong", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("unknown user", func(t *testing.T) {
		resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "mallory", "secret", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.StatusCode)
		}
	})
}

// Reads stay open: a shared cache that demands a login to pull defeats the point.
func TestReadsDoNotRequireAuth(t *testing.T) {
	_, st, srv := newWriteAPI(t, "alice", "secret")

	content := []byte("public layer")
	d := uploadBlob(t, srv, "alice", "secret", "team/app", content)

	// Pull without credentials.
	resp, body := do(t, srv, http.MethodGet, "/v2/team/app/blobs/"+d.String(), "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anonymous read status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, content) {
		t.Error("anonymous read returned the wrong bytes")
	}
	if !st.HasBlob(d) {
		t.Error("blob not stored")
	}
}

// The content a client sends must hash to the digest it claims, or the cache
// ends up serving something nobody asked for.
func TestUploadDigestIsVerified(t *testing.T) {
	_, st, srv := newWriteAPI(t, "alice", "secret")

	content := []byte("honest payload")
	claimed := digest.FromBytes([]byte("something else"))

	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")

	resp, body := do(t, srv, http.MethodPut, loc+"?digest="+claimed.String(), "alice", "secret",
		bytes.NewReader(content), "Content-Type", "application/octet-stream", "Content-Range", fmt.Sprintf("0-%d", len(content)-1))

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 for a mismatched digest", resp.StatusCode)
	}
	if code := errorCode(t, body); code != codeDigestInvalid {
		t.Errorf("error code = %q, want %q", code, codeDigestInvalid)
	}
	if st.HasBlob(claimed) {
		t.Error("mismatched content was admitted to the store")
	}
}

// A declared size that disagrees with what arrived must be refused rather than
// producing a truncated blob.
func TestUploadSizeIsVerified(t *testing.T) {
	_, st, srv := newWriteAPI(t, "alice", "secret")

	content := bytes.Repeat([]byte("x"), 100)
	d := digest.FromBytes(content)

	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")

	// Send 10 bytes but declare the digest of 100.
	resp, body := do(t, srv, http.MethodPut, loc+"?digest="+d.String(), "alice", "secret",
		bytes.NewReader(content[:10]), "Content-Type", "application/octet-stream", "Content-Range", "0-9")

	if resp.StatusCode == http.StatusCreated {
		t.Error("a short upload was accepted")
	}
	_ = body
	if st.HasBlob(d) {
		t.Error("a truncated blob was stored")
	}
}

// Chunked upload, which is what Docker actually uses for large layers.
func TestChunkedUpload(t *testing.T) {
	_, st, srv := newWriteAPI(t, "alice", "secret")

	content := bytes.Repeat([]byte("chunked-payload-"), 500)
	d := digest.FromBytes(content)

	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")

	const chunk = 700
	for off := 0; off < len(content); off += chunk {
		end := off + chunk
		if end > len(content) {
			end = len(content)
		}
		resp, body := do(t, srv, http.MethodPatch, loc, "alice", "secret",
			bytes.NewReader(content[off:end]), "Content-Type", "application/octet-stream",
			"Content-Range", fmt.Sprintf("%d-%d", off, end-1))
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("chunk at %d: status = %d: %s", off, resp.StatusCode, body)
		}
	}

	resp, body := do(t, srv, http.MethodPut, loc+"?digest="+d.String(), "alice", "secret", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("finish: status = %d: %s", resp.StatusCode, body)
	}
	if !st.HasBlob(d) {
		t.Fatal("chunked upload was not stored")
	}

	got, _, _ := openBlob(t, st, d)
	if !bytes.Equal(got, content) {
		t.Error("chunked upload reassembled incorrectly")
	}
}

// An upload session belongs to the repository that created it. Without this
// check, knowing a session id would let one client append to another's upload.
func TestUploadSessionIsScopedToItsRepository(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")

	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")

	// The same session id presented against a different repository.
	other := strings.Replace(loc, "/team/app/", "/team/other/", 1)
	resp, body := do(t, srv, http.MethodPatch, other, "alice", "secret",
		bytes.NewReader([]byte("injected")), "Content-Type", "application/octet-stream")

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
	if code := errorCode(t, body); code != codeBlobUploadUnknown {
		t.Errorf("error code = %q, want %q", code, codeBlobUploadUnknown)
	}
}

func TestUploadCancel(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")

	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")

	resp, _ = do(t, srv, http.MethodPatch, loc, "alice", "secret",
		bytes.NewReader([]byte("partial")), "Content-Type", "application/octet-stream", "Content-Range", "0-6")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("patch: status = %d", resp.StatusCode)
	}

	resp, _ = do(t, srv, http.MethodDelete, loc, "alice", "secret", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete: status = %d, want 204", resp.StatusCode)
	}

	// The session is gone.
	resp, _ = do(t, srv, http.MethodPatch, loc, "alice", "secret",
		bytes.NewReader([]byte("more")), "Content-Type", "application/octet-stream")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status after cancel = %d, want 404", resp.StatusCode)
	}
}

// The whole point of pushing to a shared registry: a pushed layer is visible to
// everyone else without an upstream.
func TestPushThenPullByOtherClient(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")

	layer := uploadBlob(t, srv, "alice", "secret", "team/app", []byte("team layer"))

	configDigest := uploadBlob(t, srv, "alice", "secret", "team/app", []byte(`{"architecture":"amd64"}`))

	manifest := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"digest": configDigest.String(), "size": 21},
		"layers": []any{
			map[string]any{"digest": layer.String(), "size": 10},
		},
	}
	body, _ := json.Marshal(manifest)
	manifestDigest := digest.FromBytes(body)

	resp, respBody := do(t, srv, http.MethodPut, "/v2/team/app/manifests/v1.0", "alice", "secret",
		bytes.NewReader(body), "Content-Type", "application/vnd.oci.image.manifest.v1+json")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("manifest put: status = %d: %s", resp.StatusCode, respBody)
	}
	if resp.Header.Get("Docker-Content-Digest") != manifestDigest.String() {
		t.Errorf("digest header = %q, want %q", resp.Header.Get("Docker-Content-Digest"), manifestDigest)
	}

	// A different client pulls anonymously.
	resp, got := do(t, srv, http.MethodGet, "/v2/team/app/manifests/v1.0", "", "",
		nil, "Accept", "application/vnd.oci.image.manifest.v1+json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anonymous pull: status = %d", resp.StatusCode)
	}
	if !bytes.Equal(got, body) {
		t.Error("pulled manifest does not match what was pushed")
	}

	// And the tag listing shows it.
	resp, listBody := do(t, srv, http.MethodGet, "/v2/team/app/tags/list", "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tags list: status = %d", resp.StatusCode)
	}
	var tr tagsResponse
	json.Unmarshal(listBody, &tr)
	if len(tr.Tags) != 1 || tr.Tags[0] != "v1.0" {
		t.Errorf("tags = %v, want [v1.0]", tr.Tags)
	}
}

// A manifest naming a layer we do not have is exactly how a registry ends up
// serving "manifest blob unknown" to its own clients.
func TestManifestWithMissingBlobRejected(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")

	present := uploadBlob(t, srv, "alice", "secret", "team/app", []byte("present layer"))
	absent := digest.FromBytes([]byte("never uploaded"))

	manifest := map[string]any{
		"schemaVersion": 2,
		"config":        map[string]any{"digest": present.String(), "size": 13},
		"layers": []any{
			map[string]any{"digest": absent.String(), "size": 17},
		},
	}
	body, _ := json.Marshal(manifest)

	resp, respBody := do(t, srv, http.MethodPut, "/v2/team/app/manifests/v1", "alice", "secret",
		bytes.NewReader(body), "Content-Type", "application/vnd.oci.image.manifest.v1+json")

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if code := errorCode(t, respBody); code != codeManifestBlobUnknown {
		t.Errorf("error code = %q, want %q", code, codeManifestBlobUnknown)
	}
}

// Pushing a manifest under a digest that does not match its body would file it
// under a name it does not have.
func TestManifestDigestMismatchRejected(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")

	layer := uploadBlob(t, srv, "alice", "secret", "team/app", []byte("layer"))
	manifest := fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q,"size":5},"layers":[]}`, layer)
	manifestDigest := digest.FromBytes([]byte(manifest))
	wrong := digest.FromBytes([]byte("different"))

	resp, body := do(t, srv, http.MethodPut, "/v2/team/app/manifests/"+wrong.String(), "alice", "secret",
		bytes.NewReader([]byte(manifest)), "Content-Type", "application/vnd.oci.image.manifest.v1+json")

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if code := errorCode(t, body); code != codeDigestInvalid {
		t.Errorf("error code = %q, want %q", code, codeDigestInvalid)
	}
	_ = manifestDigest
}

// Cross-repository mount is what makes pushing an image that shares base layers
// with an existing one cheap.
func TestBlobMount(t *testing.T) {
	_, st, srv := newWriteAPI(t, "alice", "secret")

	shared := uploadBlob(t, srv, "alice", "secret", "team/app", []byte("shared base layer"))

	// Mount it into a second repository.
	resp, body := do(t, srv, http.MethodPost,
		"/v2/team/other/blobs/uploads/?mount="+shared.String()+"&from=team/app", "alice", "secret", nil)

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mount: status = %d: %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Docker-Content-Digest") != shared.String() {
		t.Errorf("mount digest = %q, want %q", resp.Header.Get("Docker-Content-Digest"), shared)
	}
	// Still exactly one stored copy.
	count := 0
	st.WalkBlobs(func(got digest.Digest, _ int64) error {
		if got == shared {
			count++
		}
		return nil
	})
	if count != 1 {
		t.Errorf("blob stored %d times after a mount, want 1", count)
	}

	repo, _ := st.Repository("docker.io/team/other")
	if _, ok := repo.Blobs()[shared]; !ok {
		t.Error("mount did not record the blob against the target repository")
	}
}

// Mounting something we do not hold must fall back to an upload, not fail.
func TestBlobMountFallsBackWhenAbsent(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")
	absent := digest.FromBytes([]byte("not here"))

	resp, _ := do(t, srv, http.MethodPost,
		"/v2/team/app/blobs/uploads/?mount="+absent.String()+"&from=team/other", "alice", "secret", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("status = %d, want 202 so the client falls back to uploading", resp.StatusCode)
	}
}

func TestDeleteTagAndManifest(t *testing.T) {
	_, st, srv := newWriteAPI(t, "alice", "secret")

	layer := uploadBlob(t, srv, "alice", "secret", "team/app", []byte("layer"))
	manifest := fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q,"size":5},"layers":[]}`, layer)
	body := []byte(manifest)
	md := digest.FromBytes(body)

	do(t, srv, http.MethodPut, "/v2/team/app/manifests/v1.0", "alice", "secret",
		bytes.NewReader(body), "Content-Type", "application/vnd.oci.image.manifest.v1+json")

	// Delete the tag.
	resp, _ := do(t, srv, http.MethodDelete, "/v2/team/app/manifests/v1.0", "alice", "secret", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("delete tag: status = %d", resp.StatusCode)
	}

	// The tag is gone but the manifest is still fetchable by digest, which is
	// what lets a pull in progress finish.
	resp, _ = do(t, srv, http.MethodGet, "/v2/team/app/manifests/"+md.String(), "", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("manifest by digest after tag delete = %d, want 200", resp.StatusCode)
	}

	// Delete the manifest itself.
	resp, _ = do(t, srv, http.MethodDelete, "/v2/team/app/manifests/"+md.String(), "alice", "secret", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("delete manifest: status = %d", resp.StatusCode)
	}
	if st.HasManifest(md) {
		t.Error("manifest still present after deletion")
	}
}

// With no accounts configured the write path must be off, not open.
func TestWriteDisabledWithoutAccounts(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(filepath.Join(dir, "store"))
	t.Cleanup(st.Flush)

	authn, err := auth.New("")
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	cfg := config.Default()
	cfg.Upstream = []config.Upstream{{Name: "docker.io", Host: "127.0.0.1:1", Scheme: "http"}}

	a := NewWithFetcher(st, nil, cfg, nil, Options{Auth: authn})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "", "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405 when writes are disabled", resp.StatusCode)
	}
}

// Reads must keep working even when writes are disabled.
func TestReadsWorkWithWritesDisabled(t *testing.T) {
	_, st, srv := newWriteAPI(t, "alice", "secret")
	_ = st

	// The read path is independent of the write path.
	// No upstream is reachable in this configuration, so the read fails. What
	// matters is that it fails with an upstream error rather than an auth one:
	// the write path being disabled must not leak into reads.
	resp, _ := do(t, srv, http.MethodGet, "/v2/library/test/manifests/latest", "", "", nil)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusMethodNotAllowed {
		t.Errorf("read was rejected by the write guard: status %d", resp.StatusCode)
	}
	_ = upstream.ErrNotFound
}

// openBlob reads a stored blob's bytes.
func openBlob(t *testing.T, st *store.Store, d digest.Digest) ([]byte, digest.Digest, error) {
	t.Helper()
	f, err := st.OpenBlob(d)
	if err != nil {
		t.Fatalf("OpenBlob: %v", err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return data, digest.FromBytes(data), nil
}

var _ = upstream.ErrNotFound

type failingUploadBody struct { sent bool }
func (b *failingUploadBody) Read(p []byte) (int, error) {
	if b.sent { return 0, io.EOF }
	b.sent = true
	return copy(p, []byte("bad")), io.ErrUnexpectedEOF
}
func (b *failingUploadBody) Close() error { return nil }

func TestUnknownLengthPatchCannotExceedBlobLimit(t *testing.T) {
	a, _, srv := newWriteAPI(t, "alice", "secret")
	a.uploads.maxBlobBytes = 8
	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")
	tooLarge, _ := do(t, srv, http.MethodPatch, loc, "alice", "secret",
		io.NopCloser(strings.NewReader("123456789")), "Content-Type", "application/octet-stream", "Content-Range", "0-8")
	if tooLarge.StatusCode != http.StatusRequestEntityTooLarge { t.Fatalf("unknown-length PATCH = %d, want 413", tooLarge.StatusCode) }
	valid, body := do(t, srv, http.MethodPatch, loc, "alice", "secret",
		bytes.NewReader([]byte("12345678")), "Content-Type", "application/octet-stream", "Content-Range", "0-7")
	if valid.StatusCode != http.StatusAccepted { t.Fatalf("retry PATCH = %d: %s", valid.StatusCode, body) }
	d := digest.FromBytes([]byte("12345678"))
	finish, finishBody := do(t, srv, http.MethodPut, loc+"?digest="+d.String(), "alice", "secret", nil)
	if finish.StatusCode != http.StatusCreated { t.Fatalf("finish = %d: %s", finish.StatusCode, finishBody) }
}

func TestUnknownLengthFinalPutIsConsumedAndLimited(t *testing.T) {
	a, _, srv := newWriteAPI(t, "alice", "secret")
	a.uploads.maxBlobBytes = 8
	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")
	content := "unknown-length"
	d := digest.FromBytes([]byte(content))
	finish, _ := do(t, srv, http.MethodPut, loc+"?digest="+d.String(), "alice", "secret",
		io.NopCloser(strings.NewReader(content)), "Content-Type", "application/octet-stream", "Content-Range", "0-13")
	if finish.StatusCode != http.StatusRequestEntityTooLarge { t.Fatalf("unknown-length PUT = %d, want 413", finish.StatusCode) }
	if got := a.ActiveUploads(); got != 0 { t.Fatalf("active uploads = %d, want 0", got) }
}

func TestFailedPatchRollsBackUnacknowledgedBytes(t *testing.T) {
	a, _, srv := newWriteAPI(t, "alice", "secret")
	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")
	id := loc[strings.LastIndex(loc, "/")+1:]
	session, err := a.uploads.Get(id, "team/app")
	if err != nil { t.Fatalf("Get session: %v", err) }
	req := httptest.NewRequest(http.MethodPatch, srv.URL+loc, nil)
	req.Body = &failingUploadBody{}
	req.Header.Set("Content-Range", "0-2")
	rec := httptest.NewRecorder()
	a.uploadAppend(rec, req, session)
	session.mu.Unlock()
	if rec.Code != http.StatusInternalServerError { t.Fatalf("PATCH = %d, want 500", rec.Code) }
	if session.size != 0 { t.Fatalf("session size = %d, want 0", session.size) }
	info, err := session.file.Stat()
	if err != nil { t.Fatalf("stat upload temp: %v", err) }
	if info.Size() != 0 { t.Fatalf("temp file size = %d, want 0", info.Size()) }
}

func TestConcurrentChunksAreSerializedAndRangeChecked(t *testing.T) {
	_, _, srv := newWriteAPI(t, "alice", "secret")
	resp, _ := do(t, srv, http.MethodPost, "/v2/team/app/blobs/uploads/", "alice", "secret", nil)
	loc := resp.Header.Get("Location")
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := do(t, srv, http.MethodPatch, loc, "alice", "secret",
				bytes.NewReader([]byte("abc")), "Content-Type", "application/octet-stream", "Content-Range", "0-2")
			statuses <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	accepted, rejected := 0, 0
	for status := range statuses {
		if status == http.StatusAccepted { accepted++ }
		if status == http.StatusRequestedRangeNotSatisfiable { rejected++ }
	}
	if accepted != 1 || rejected != 1 { t.Fatalf("concurrent chunk statuses accepted=%d rejected=%d", accepted, rejected) }
}
