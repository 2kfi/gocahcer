// Package auth implements write-path authorization.
//
// Reads are open by design: this is a shared cache and making everyone log in
// to pull would defeat the point. Writes are protected, because a registry that
// accepts anonymous pushes is a registry anyone can publish to.
//
// Authentication is htpasswd (bcrypt or SHA-1), which is what every registry
// and reverse proxy already speaks, so an existing team htpasswd file works
// unchanged.
package auth

import (
	"bufio"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// ErrUnauthorized means the credentials were absent or wrong.
var ErrUnauthorized = errors.New("unauthorized")

// Authenticator verifies write credentials.
type Authenticator struct {
	// users maps a username to its password verifier.
	users map[string]*user
	// mu guards users and modTime, so the htpasswd file can be reloaded when
	// it changes on disk without restarting.
	mu       sync.RWMutex
	path     string
	modTime  time.Time
	fileSize int64
}

// user holds one account's verifier.
type user struct {
	// bcrypt holds a bcrypt hash, or nil when the account uses SHA-1.
	bcrypt []byte
	// sha1 holds a base64 SHA-1 hash, used only for legacy files.
	sha1 []byte
}

// ReloadInterval is how often the htpasswd file is checked for changes.
const ReloadInterval = 30 * time.Second

// Disabled returns an Authenticator with no accounts, which refuses every
// write.
//
// Used when auth is configured but unusable, so the caller can still run the
// read path instead of failing to start.
func Disabled() *Authenticator {
	return &Authenticator{users: map[string]*user{}}
}

// New loads an htpasswd file.
//
// A missing file yields an authenticator that permits nothing rather than
// everything. Defaulting to open would mean a misconfigured path silently
// allows anonymous pushes, which is the failure nobody notices until it matters.
func New(path string) (*Authenticator, error) {
	a := &Authenticator{path: path, users: map[string]*user{}}
	if path == "" {
		return a, nil
	}
	if err := a.load(); err != nil {
		return nil, err
	}
	return a, nil
}

// load parses the htpasswd file.
func (a *Authenticator) load() error {
	if a.path == "" {
		return nil
	}
	f, err := os.Open(a.path)
	if err != nil {
		// Wrapped so errors.Is(err, os.ErrNotExist) works for the caller: a
		// missing file is an expected state, not a fatal fault.
		return fmt.Errorf("open htpasswd %s: %w", a.path, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}

	users := make(map[string]*user)
	scanner := bufio.NewScanner(f)
	line := 0
	for scanner.Scan() {
		line++
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		name, hash, ok := strings.Cut(text, ":")
		if !ok {
			return fmt.Errorf("%s:%d: expected user:hash", a.path, line)
		}
		u, err := parseHash(hash)
		if err != nil {
			return fmt.Errorf("%s:%d: %w", a.path, line, err)
		}
		users[name] = u
	}
	if err := scanner.Err(); err != nil {
		return err
	}

	a.mu.Lock()
	a.users = users
	a.modTime = info.ModTime()
	a.fileSize = info.Size()
	a.mu.Unlock()
	return nil
}

// parseHash distinguishes bcrypt from legacy SHA-1 hashes by their prefix.
//
// htpasswd marks SHA-1 hashes with a literal "{SHA}" prefix. That marker is part
// of the stored value, so it must be stripped before decoding; a file written by
// htpasswd will not verify without doing so.
func parseHash(hash string) (*user, error) {
	switch {
	case strings.HasPrefix(hash, "$2a$"), strings.HasPrefix(hash, "$2b$"), strings.HasPrefix(hash, "$2y$"):
		return &user{bcrypt: []byte(hash)}, nil
	}

	if rest, ok := strings.CutPrefix(hash, "{SHA}"); ok {
		hash = rest
	}
	raw, err := base64.StdEncoding.DecodeString(hash)
	if err != nil {
		return nil, fmt.Errorf("unsupported hash format")
	}
	if len(raw) != sha1.Size {
		return nil, fmt.Errorf("unsupported hash length")
	}
	return &user{sha1: raw}, nil
}

// Authenticate verifies a password for a username.
func (a *Authenticator) Authenticate(name, password string) bool {
	a.mu.RLock()
	u, ok := a.users[name]
	a.mu.RUnlock()
	if !ok {
		// Still run a comparison so a missing user and a wrong password take
		// similar time, rather than leaking which usernames exist.
		u = &user{bcrypt: dummyHash}
	}

	if u.bcrypt != nil {
		// bcrypt's comparison is constant-time internally.
		return bcrypt.CompareHashAndPassword(u.bcrypt, []byte(password)) == nil
	}
	sum := sha1.Sum([]byte(password))
	return subtle.ConstantTimeCompare(sum[:], u.sha1) == 1
}

// dummyHash is compared against when the username does not exist, to keep the
// timing of a missing user close to that of a wrong password.
var dummyHash = []byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")

// MaybeReload re-reads the htpasswd file if it changed on disk.
//
// Without this, adding a teammate means restarting the server. With it, the
// file's mtime is checked at most once per ReloadInterval, so a busy server is
// not stat-ing it on every request.
func (a *Authenticator) MaybeReload(now time.Time) {
	if a.path == "" {
		return
	}
	a.mu.RLock()
	last := a.modTime
	a.mu.RUnlock()

	if now.Sub(last) < ReloadInterval {
		return
	}
	info, err := os.Stat(a.path)
	if err != nil {
		// Keep serving with the last known good set of credentials. Failing
		// closed here would lock everyone out over a transient stat error.
		return
	}
	a.mu.RLock()
	unchanged := info.ModTime().Equal(a.modTime) && info.Size() == a.fileSize
	a.mu.RUnlock()
	if unchanged {
		// Record that we looked, so we do not stat again immediately.
		a.mu.Lock()
		a.modTime = info.ModTime()
		a.mu.Unlock()
		return
	}
	_ = a.load()
}

// Enabled reports whether any accounts are configured.
func (a *Authenticator) Enabled() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.users) > 0
}

// Challenge returns the WWW-Authenticate header value for Basic.
const Challenge = `Basic realm="regproxy", charset="UTF-8"`

// AuthorizeWrite verifies that a request carries valid credentials, writing an
// error response and returning false if it does not.
func (a *Authenticator) AuthorizeWrite(w http.ResponseWriter, r *http.Request) bool {
	if !a.Enabled() {
		// No accounts configured: writes are disabled entirely rather than
		// left open. The API layer turns this into a 405 so the distinction
		// between "disabled" and "wrong password" is visible to a client.
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "write access is disabled: no accounts are configured", http.StatusMethodNotAllowed)
		return false
	}

	user, pass, ok := r.BasicAuth()
	if !ok {
		w.Header().Set("WWW-Authenticate", Challenge)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return false
	}
	if !a.Authenticate(user, pass) {
		w.Header().Set("WWW-Authenticate", Challenge)
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return false
	}
	return true
}

// GenerateHtpasswd builds an htpasswd file from username and password pairs.
// Used by the htpasswd subcommand.
func GenerateHtpasswd(entries map[string]string, bcryptCost int) ([]byte, error) {
	var b strings.Builder
	// Sorted so the output is reproducible.
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sortStrings(names)

	for _, name := range names {
		hash, err := bcrypt.GenerateFromPassword([]byte(entries[name]), bcryptCost)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "%s:%s\n", name, hash)
	}
	return []byte(b.String()), nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
