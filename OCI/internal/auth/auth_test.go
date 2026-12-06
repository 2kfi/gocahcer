package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// writeHtpasswd writes an htpasswd file and returns its path.
func writeHtpasswd(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "htpasswd")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write htpasswd: %v", err)
	}
	return path
}

func TestBcryptAuthenticate(t *testing.T) {
	generated, err := GenerateHtpasswd(map[string]string{"alice": "correct horse"}, bcrypt.MinCost)
	if err != nil {
		t.Fatalf("GenerateHtpasswd: %v", err)
	}
	path := writeHtpasswd(t, string(generated))

	a, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !a.Authenticate("alice", "correct horse") {
		t.Error("valid credentials rejected")
	}
	if a.Authenticate("alice", "wrong") {
		t.Error("wrong password accepted")
	}
	if a.Authenticate("mallory", "correct horse") {
		t.Error("unknown user accepted")
	}
	if a.Authenticate("", "") {
		t.Error("empty credentials accepted")
	}
}

func TestLegacySHA1Hashes(t *testing.T) {
	// {SHA}base64(sha1("secret"))
	path := writeHtpasswd(t, "legacy:{SHA}5en6G6MezRroT3XKqkdPOmY/BfQ=\n")

	a, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !a.Authenticate("legacy", "secret") {
		t.Error("SHA-1 hash did not verify")
	}
	if a.Authenticate("legacy", "wrong") {
		t.Error("SHA-1 accepted a wrong password")
	}
}

func TestMalformedHtpasswdRejected(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"no colon", "justausername\n"},
		{"bad bcrypt prefix", "u:$2z$10$notarealhash\n"},
		{"bad base64", "u:!!!notbase64!!!\n"},
		{"wrong hash length", "u:YWJj\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeHtpasswd(t, tc.body)
			if _, err := New(path); err == nil {
				t.Error("New accepted a malformed htpasswd file")
			}
		})
	}
}

func TestCommentsAndBlankLines(t *testing.T) {
	path := writeHtpasswd(t, "# a comment\n\n   \n"+"user:{SHA}5en6G6MezRroT3XKqkdPOmY/BfQ=\n")

	a, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !a.Authenticate("user", "secret") {
		t.Error("valid account after comments was not loaded")
	}
	if a.Authenticate("# a comment", "") {
		t.Error("a comment was parsed as an account")
	}
}

// With no accounts configured, writes must be off. Defaulting to open would let
// anyone who reaches the port publish images.
func TestNoAccountsDisablesWrites(t *testing.T) {
	a, err := New("")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.Enabled() {
		t.Error("Enabled = true with no file")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/v2/x/manifests/y", nil)
	if a.AuthorizeWrite(rec, req) {
		t.Error("AuthorizeWrite allowed a write with no accounts configured")
	}
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}

func TestAuthorizeWriteFlow(t *testing.T) {
	generated, _ := GenerateHtpasswd(map[string]string{"bob": "hunter2"}, bcrypt.MinCost)
	a, err := New(writeHtpasswd(t, string(generated)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Run("no credentials", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if a.AuthorizeWrite(rec, httptest.NewRequest(http.MethodPut, "/v2/x", nil)) {
			t.Error("allowed a write with no credentials")
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
		if !strings.Contains(rec.Header().Get("WWW-Authenticate"), "Basic") {
			t.Error("missing Basic challenge, so a client cannot know how to authenticate")
		}
	})

	t.Run("wrong credentials", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/v2/x", nil)
		req.SetBasicAuth("bob", "wrong")
		if a.AuthorizeWrite(rec, req) {
			t.Error("allowed a write with a wrong password")
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("valid credentials", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/v2/x", nil)
		req.SetBasicAuth("bob", "hunter2")
		if !a.AuthorizeWrite(rec, req) {
			t.Errorf("rejected valid credentials: %d %s", rec.Code, rec.Body)
		}
	})
}

// Adding a teammate should not require restarting the server.
func TestReloadPicksUpNewUsers(t *testing.T) {
	path := writeHtpasswd(t, "")
	a, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if a.Enabled() {
		t.Fatal("expected no accounts initially")
	}

	generated, _ := GenerateHtpasswd(map[string]string{"carol": "pw"}, bcrypt.MinCost)
	if err := os.WriteFile(path, generated, 0o600); err != nil {
		t.Fatalf("update: %v", err)
	}

	// Far enough past ReloadInterval to force a check.
	a.MaybeReload(time.Now().Add(2 * ReloadInterval))

	if !a.Enabled() {
		t.Fatal("new account was not picked up")
	}
	if !a.Authenticate("carol", "pw") {
		t.Error("reloaded account does not authenticate")
	}
}

// A stat failure must not lock everyone out; the last good credentials stay.
func TestReloadFailureKeepsExistingUsers(t *testing.T) {
	path := writeHtpasswd(t, "dave:{SHA}5en6G6MezRroT3XKqkdPOmY/BfQ=\n")
	a, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	os.Remove(path)
	a.MaybeReload(time.Now().Add(2 * ReloadInterval))

	if !a.Authenticate("dave", "secret") {
		t.Error("removing the file locked out a working account")
	}
}

func TestMissingFileIsAnError(t *testing.T) {
	if _, err := New(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("New succeeded for a missing file")
	}
}

func TestGenerateHtpasswdRoundTrip(t *testing.T) {
	body, err := GenerateHtpasswd(map[string]string{
		"zed":   "zpass",
		"alice": "apass",
		"bob":   "bpass",
	}, bcrypt.MinCost)
	if err != nil {
		t.Fatalf("GenerateHtpasswd: %v", err)
	}

	// Output must be sorted so regenerating the file produces no diff.
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(lines))
	}
	if !strings.HasPrefix(lines[0], "alice:") {
		t.Errorf("first line = %q, want alice (output should be sorted)", lines[0])
	}

	a, err := New(writeHtpasswd(t, string(body)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for name, pass := range map[string]string{"zed": "zpass", "alice": "apass", "bob": "bpass"} {
		if !a.Authenticate(name, pass) {
			t.Errorf("%s cannot authenticate after a round trip", name)
		}
	}
}

// A missing htpasswd file is an expected state, not a fatal fault: the
// container image ships pointing at a path the operator mounts later.
func TestMissingFileIsDistinguishable(t *testing.T) {
	_, err := New(filepath.Join(t.TempDir(), "absent"))
	if err == nil {
		t.Fatal("New succeeded for a missing file")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("error = %v, want one wrapping os.ErrNotExist so callers can tell it apart from a malformed file", err)
	}
}

// A malformed file must stay distinguishable: it is a real configuration error
// worth reporting loudly, unlike a file that simply is not there yet.
func TestMalformedFileIsNotReportedAsMissing(t *testing.T) {
	_, err := New(writeHtpasswd(t, "nocolon\n"))
	if err == nil {
		t.Fatal("New accepted a malformed file")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Errorf("malformed file reported as missing: %v", err)
	}
}

// Disabled() lets the server run its read path with writes refused, which is
// what an unusable auth file should degrade to.
func TestDisabledRefusesWrites(t *testing.T) {
	a := Disabled()
	if a.Enabled() {
		t.Error("Enabled = true with no accounts")
	}
	if a.Authenticate("anyone", "anything") {
		t.Error("Disabled authenticator accepted credentials")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/v2/x", nil)
	if a.AuthorizeWrite(rec, req) {
		t.Error("Disabled authenticator allowed a write")
	}
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}
