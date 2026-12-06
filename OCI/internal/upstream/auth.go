// Package upstream talks to remote OCI registries.
//
// Two things make this layer more than a thin http.Client wrapper:
//
//   - Authentication. Public registries answer every request with 401 and a
//     challenge; without following that, every fetch looks like a hard failure.
//   - Connection behavior. Registries are HTTP/1.1 and open connections per
//     request by default. Reusing connections is a large part of why pulling
//     through this server is faster than pulling directly.
package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/arkan/regproxy/internal/config"
)

// Challenge is a parsed WWW-Authenticate header.
type Challenge struct {
	Scheme string
	Params map[string]string
}

// parseChallenge parses a WWW-Authenticate header value.
//
// The format is a scheme followed by comma-separated key="value" pairs, e.g.
//
//	Bearer realm="https://auth.docker.io/token",service="registry.docker.io"
//
// The auth-param grammar permits spaces around "=" and unquoted tokens, so the
// parser is permissive rather than a strict RFC reader. Whatever the registry
// sends, we want to extract the realm and scope without failing on trivia.
func parseChallenge(header string) (Challenge, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return Challenge{}, false
	}

	scheme, rest, _ := strings.Cut(header, " ")
	ch := Challenge{
		Scheme: strings.ToLower(scheme),
		Params: make(map[string]string),
	}
	if rest == "" {
		return ch, true
	}

	for _, part := range splitParams(rest) {
		key, value, found := strings.Cut(part, "=")
		if !found {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"`)
		if key != "" {
			ch.Params[key] = value
		}
	}
	return ch, true
}

// splitParams splits on commas that separate key/value pairs, ignoring commas
// inside quoted values.
func splitParams(s string) []string {
	var (
		out     []string
		start   int
		inQuote bool
	)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inQuote = !inQuote
		case ',':
			if !inQuote {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

// token is a bearer token plus its expiry.
type token struct {
	value  string
	expiry time.Time
}

// tokenCache stores bearer tokens per realm/service/scope combination.
//
// Without this, every blob request would cost an extra round trip to the auth
// server, which on a large image is a meaningful tax on the whole pull.
type tokenCache struct {
	mu     sync.RWMutex
	tokens map[string]token
	// earlyRefresh is how long before actual expiry a token is considered
	// stale. A token that expires mid-pull would fail that pull.
	earlyRefresh time.Duration
	// margin absorbs clock skew between us and the auth server.
	margin time.Duration
}

func newTokenCache() *tokenCache {
	return &tokenCache{
		tokens:       make(map[string]token),
		earlyRefresh: 60 * time.Second,
		margin:       30 * time.Second,
	}
}

// get returns a cached token if one is present and still comfortably valid.
func (c *tokenCache) get(key string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.tokens[key]
	if !ok {
		return "", false
	}
	if time.Now().Add(c.earlyRefresh + c.margin).After(t.expiry) {
		return "", false
	}
	return t.value, true
}

// put stores a token. The expires_in field is in seconds relative to now.
func (c *tokenCache) put(key, value string, expiresIn time.Duration) {
	expiry := time.Now().Add(expiresIn)
	if expiresIn <= 0 {
		// A token with no stated lifetime: assume short and refresh often.
		expiry = time.Now().Add(5 * time.Minute)
	}
	c.mu.Lock()
	c.tokens[key] = token{value: value, expiry: expiry}
	c.mu.Unlock()
}

func (c *tokenCache) invalidate(key string) {
	c.mu.Lock()
	delete(c.tokens, key)
	c.mu.Unlock()
}

// tokenResponse is the body returned by a token endpoint.
type tokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

// fetchToken obtains a bearer token from a challenge's realm.
func (c *Client) fetchToken(ctx context.Context, ch Challenge, scope string, up config.Upstream) (string, error) {
	realm := ch.Params["realm"]
	if realm == "" {
		return "", fmt.Errorf("challenge has no realm")
	}

	key := realm + "|" + ch.Params["service"] + "|" + scope
	if tok, ok := c.tokens.get(key); ok {
		return tok, nil
	}

	u, err := url.Parse(realm)
	if err != nil {
		return "", fmt.Errorf("parse realm %q: %w", realm, err)
	}
	q := u.Query()
	if svc := ch.Params["service"]; svc != "" {
		q.Set("service", svc)
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()

	// The token endpoint must never receive the registry's bearer token; a
	// cached one for a different scope would be rejected and can mask the
	// real error.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	c.setBasicAuth(req, up)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("token request: %w", err)
	}
	defer drainAndClose(resp)

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint returned %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("parse token response: %w", err)
	}

	tok := tr.Token
	if tok == "" {
		tok = tr.AccessToken
	}
	if tok == "" {
		return "", fmt.Errorf("token response contained no token")
	}

	c.tokens.put(key, tok, time.Duration(tr.ExpiresIn)*time.Second)
	return tok, nil
}

// scope builds an OCI pull scope for a repository. push is appended when write
// access is being requested.
func scope(repository string, push bool) string {
	actions := "pull"
	if push {
		actions = "pull,push"
	}
	return fmt.Sprintf("repository:%s:%s", repository, actions)
}

// drainAndClose releases a response so the connection returns to the pool.
// Draining matters: an unread body forfeits keep-alive, and keeping connections
// alive is the entire reason we tune the transport.
func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}
