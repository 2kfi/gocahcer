package upstream

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/metrics"
)

// maxAttempts bounds retries. Four is enough to ride out a transient 503 or a
// rate limit without turning a hard failure into a very long wait.
const maxAttempts = 4

// copyBufferSize is the chunk size used when streaming blobs to disk. Large
// enough that syscall overhead is negligible, small enough that a thousand
// concurrent transfers cost a sane amount of memory: at 256KiB, a thousand
// connections is 250MiB, versus 8MiB each for a 8MiB buffer.
const copyBufferSize = 256 << 10

// Client fetches from upstream registries.
type Client struct {
	http    *http.Client
	cfg     config.Config
	tokens  *tokenCache
	sem     chan struct{}
	log     *slog.Logger
	metrics *metrics.Metrics

	limitersMu sync.Mutex
	limiters   map[string]*rateLimiter
}

func New(cfg config.Config, log *slog.Logger, m ...*metrics.Metrics) (*Client, error) {
	if log == nil {
		log = slog.Default()
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		// Registries are HTTP/1.1 and will happily open a connection per
		// request. This is where most of the win comes from: a warm pooled
		// connection removes a TCP handshake, a TLS handshake and a slow-start
		// penalty from every single blob.
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		WriteBufferSize:       64 << 10,
		ReadBufferSize:        64 << 10,
	}

	// TLS verification is per-upstream, but the transport is shared, so the
	// setting is only meaningful when there is at most one insecure upstream.
	// Refusing to start is better than silently accepting a certificate for
	// every upstream when one of them is misconfigured.
	for _, u := range cfg.Upstream {
		if !u.Insecure {
			continue
		}
		if len(cfg.Upstream) > 1 {
			return nil, fmt.Errorf(
				"upstream %q sets insecure: true, but the transport is shared across upstreams; "+
					"either run it alone or use http:// with a trusted certificate", u.Name)
		}
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}

	maxConcurrent := cfg.Limits.MaxUpstreamConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = 32
	}

	var collector *metrics.Metrics
	if len(m) > 0 {
		collector = m[0]
	}

	c := &Client{
		http: &http.Client{
			Transport: transport,
			// No client timeout. A multi-gigabyte blob on a slow link is a
			// legitimately long request, and cutting it off helps nobody. The
			// per-attempt timeout below handles stalls instead.
		},
		cfg:      cfg,
		tokens:   newTokenCache(),
		sem:      make(chan struct{}, maxConcurrent),
		log:      log,
		limiters: make(map[string]*rateLimiter),
		metrics:  collector,
	}

	for i := range cfg.Upstream {
		if err := c.applyCredentials(&cfg.Upstream[i]); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// applyCredentials resolves an upstream's credentials into the client.
//
// The client is shared across upstreams, so credentials are resolved per
// request rather than stored on it. A single set of fields on the Client would
// mean the last upstream configured silently wins for all of them.
func (c *Client) applyCredentials(u *config.Upstream) error {
	if u.TokenFile != "" {
		data, err := os.ReadFile(u.TokenFile)
		if err != nil {
			return fmt.Errorf("upstream %q: read token_file: %w", u.Name, err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return fmt.Errorf("upstream %q: token_file %s is empty", u.Name, u.TokenFile)
		}
		u.Token = token
	}
	return nil
}

// Errors surfaced to callers.
var (
	// ErrNotFound means the upstream does not have the object.
	ErrNotFound = errors.New("not found upstream")
	// ErrUnauthorized means we could not obtain credentials at all: the token
	// endpoint refused us. That is an operator problem, and the fix is to configure
	// a token.
	ErrUnauthorized = errors.New("unauthorized")

	// ErrAccessDenied means we held a valid token but the registry still
	// refused the request.
	//
	// Registries return this rather than 404 for repositories an anonymous
	// caller cannot see, so as not to disclose which names exist. For a reader
	// the two mean the same thing — the image is not available to them — and
	// reporting "you need credentials" would be both wrong and, for a client
	// that cannot log in, unactionable.
	ErrAccessDenied = errors.New("access denied")
)

// StatusError carries a non-2xx upstream status for callers that need it.
type StatusError struct {
	Status     int
	Body       string
	Upstream   string
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("upstream %s returned %d: %s", e.Upstream, e.Status, truncate(e.Body, 200))
	}
	return fmt.Sprintf("upstream %s returned %d", e.Upstream, e.Status)
}

// Retryable reports whether retrying the request could plausibly succeed.
func (e *StatusError) Retryable() bool { return retryableStatus(e.Status) }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// acquire takes a slot in the upstream concurrency semaphore.
func (c *Client) acquire(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) release() { <-c.sem }

// limiterFor returns the rate limiter for an upstream, creating it on first use.
func (c *Client) limiterFor(name string) *rateLimiter {
	c.limitersMu.Lock()
	defer c.limitersMu.Unlock()
	l, ok := c.limiters[name]
	if !ok {
		l = newRateLimiter(name, c.cfg.Limits.RateBurst, c.cfg.Limits.RatePerSecond, c.log)
		c.limiters[name] = l
	}
	return l
}

// baseURL builds the scheme, host and repository prefix for a request.
func baseURL(u config.Upstream, repo string) string {
	scheme := u.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + u.Host + "/v2/" + repo
}

// requestOptions describes one upstream request.
type requestOptions struct {
	Upstream config.Upstream
	Repo     string
	Method   string
	// Path is relative to /v2/<repo>/, e.g. "blobs/sha256:...".
	Path string
	// Write requests authorization for push scopes as well as pull.
	Write bool
	// Query, if set, is appended to the URL.
	Query  string
	Header http.Header
	// Accept, if set, becomes the Accept header.
	Accept string
	// Body, if set, is the request body. A body may only be sent on a
	// non-retriable request, since a replay would resend a consumed stream.
	Body io.Reader
}

// do performs a request with authentication, retries and backoff.
//
// Authentication is challenge/response: the first unauthenticated attempt comes
// back 401 with a bearer realm, we fetch a token, and replay exactly once. The
// refresh is tracked separately from the retry counter so that "needed auth" and
// "hit a transient error" do not compete for the same budget, and so a registry
// that keeps answering 401 cannot spin forever.
func (c *Client) do(ctx context.Context, opt requestOptions) (*http.Response, error) {
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	defer c.release()

	url := baseURL(opt.Upstream, opt.Repo) + "/" + opt.Path
	if opt.Query != "" {
		url += "?" + opt.Query
	}

	// Only idempotent requests are retried. Replaying a PATCH with a consumed
	// body would corrupt an upload, and a silent retry there is far worse than
	// an error.
	retriable := opt.Method == http.MethodGet || opt.Method == http.MethodHead

	limiter := c.limiterFor(opt.Upstream.Name)

	var (
		lastErr   error
		token     string
		authTried bool
	)

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if c.metrics != nil {
				c.metrics.RecordUpstreamRetry()
			}
			delay := backoff(attempt, lastErr)
			c.log.Debug("retrying upstream request",
				"url", url, "attempt", attempt, "delay", delay, "err", lastErr)
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		if err := limiter.wait(ctx); err != nil {
			return nil, err
		}

		resp, retryAfter, err := c.send(ctx, url, opt, token)
		if err != nil {
			lastErr = err
			if !retriable || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			continue
		}

		if resp.StatusCode == http.StatusUnauthorized {
			// Challenge received. Resolve it once, then replay.
			if !authTried {
				ch, ok := parseChallenge(resp.Header.Get("WWW-Authenticate"))
				if !ok || ch.Scheme != "bearer" {
					drainAndClose(resp)
					return nil, fmt.Errorf("%w: %s issued no usable bearer challenge", ErrUnauthorized, url)
				}

				drainAndClose(resp)
				authTried = true

				tok, err := c.fetchToken(ctx, ch, scope(opt.Repo, opt.Write), opt.Upstream)
				if err != nil {
					return nil, fmt.Errorf("%w: %v", ErrUnauthorized, err)
				}
				// Replay immediately: this is not a transient failure, so it
				// should not wait behind the backoff.
				token = tok
				attempt--
				continue
			}

			drainAndClose(resp)
			lastErr = fmt.Errorf("%w: %s refused a request made with a valid token",
				ErrAccessDenied, opt.Upstream.Name)
			if !retriable {
				return nil, lastErr
			}
			continue
		}

		// A retryable error status is a failed attempt, not a result. Handing a
		// 503 back to the caller here would silently disable every retry,
		// backoff and rate-limit mechanism the client depends on.
		if retryableStatus(resp.StatusCode) {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
			drainAndClose(resp)
			lastErr = &StatusError{
				Status:     resp.StatusCode,
				Body:       strings.TrimSpace(string(body)),
				Upstream:   opt.Upstream.Name,
				RetryAfter: retryAfter,
			}
			c.log.Debug("upstream returned a retryable status",
				"url", url, "status", resp.StatusCode)
			if !retriable {
				return nil, lastErr
			}
			continue
		}

		return resp, nil
	}

	return nil, fmt.Errorf("upstream %s: giving up after %d attempts: %w",
		opt.Upstream.Name, maxAttempts, lastErr)
}

// send performs one HTTP request, attaching a bearer token if one was obtained.
func (c *Client) send(ctx context.Context, url string, opt requestOptions, token string) (*http.Response, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, opt.Method, url, opt.Body)
	if err != nil {
		return nil, 0, err
	}
	for k, vs := range opt.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if opt.Accept != "" {
		req.Header.Set("Accept", opt.Accept)
	}
	req.Header.Set("User-Agent", "regproxy/1.0")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c.setBasicAuth(req, opt.Upstream)

	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("request to %s: %w", url, err)
	}

	c.log.Debug("upstream response",
		"url", url, "status", resp.StatusCode, "duration", time.Since(start), "authed", token != "")

	if c.metrics != nil {
		// Count the body only when it is the whole body: a manifest is read
		// fully, a blob is streamed to the caller afterwards.
		var bytes int64
		if resp.ContentLength > 0 && strings.Contains(url, "/manifests/") {
			bytes = resp.ContentLength
		}
		errForMetrics := error(nil)
		if resp.StatusCode >= 400 {
			errForMetrics = fmt.Errorf("status %d", resp.StatusCode)
		}
		c.metrics.RecordUpstreamRequest(bytes, errForMetrics)
	}

	return resp, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

// backoff computes the delay before attempt n, preferring a server-provided
// Retry-After when one was supplied.
func backoff(attempt int, lastErr error) time.Duration {
	var sa time.Duration
	var se *StatusError
	if errors.As(lastErr, &se) && se.RetryAfter > 0 {
		sa = se.RetryAfter
	}

	base := time.Duration(1<<uint(attempt-1)) * 200 * time.Millisecond
	if base > 10*time.Second {
		base = 10 * time.Second
	}
	// Jitter prevents a thundering herd of retries after a shared failure.
	jittered := base/2 + time.Duration(rand.Int64N(int64(base/2)+1))

	if sa > jittered {
		// Cap the server's demand so a hostile or buggy value cannot hang a pull.
		if sa > 60*time.Second {
			sa = 60 * time.Second
		}
		return sa
	}
	return jittered
}

// retryableStatus reports whether a status is worth another attempt.
//
// 429 and the 5xx family are transient by nature. 4xx generally is not: a
// 404 will still be a 404, and a 401 is handled by the auth path rather than
// here. Retrying those only delays the error the client needs to see.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return false
}

// parseRetryAfter reads the Retry-After header in either supported form.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// IsUnauthorized reports whether credentials could not be obtained. An
// operator has to fix this by configuring a token, so it is worth distinguishing
// from a transport failure: telling them "could not reach the upstream" would
// send them looking at the network instead of the config.
func IsUnauthorized(err error) bool { return errors.Is(err, ErrUnauthorized) }

// IsAccessDenied reports whether the upstream refused a request despite valid
// credentials, which for a reader means the content is not visible to them.
func IsAccessDenied(err error) bool { return errors.Is(err, ErrAccessDenied) }

// checkStatus converts a non-2xx response into an error, draining the body so
// the connection can be reused.
func checkStatus(resp *http.Response, u config.Upstream) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		drainAndClose(resp)
		return fmt.Errorf("%w: %s", ErrNotFound, u.Name)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	drainAndClose(resp)

	return &StatusError{
		Status:   resp.StatusCode,
		Body:     strings.TrimSpace(string(body)),
		Upstream: u.Name,
	}
}

// rateLimiter is a per-upstream token bucket that smooths fetch bursts and
// makes the upstream's rate limit visible to us before it becomes a 429.
//
// Public registries limit anonymous pulls per IP. Absorbing bursts locally is
// much cheaper than discovering the limit by getting rejected, and it keeps
// concurrent cache misses from arriving as a thundering herd.
type rateLimiter struct {
	mu       sync.Mutex
	name     string
	tokens   float64
	capacity float64
	rate     float64 // tokens per second
	last     time.Time
	log      *slog.Logger
}

// Default pacing per upstream. Conservative on purpose: these are the values
// that keep a burst of cache misses from being seen as abuse.
const (
	defaultRateBurst = 8
	defaultRatePerS  = 4
)

func newRateLimiter(name string, burst int, perSecond float64, log *slog.Logger) *rateLimiter {
	if burst <= 0 {
		burst = defaultRateBurst
	}
	if perSecond <= 0 {
		perSecond = defaultRatePerS
	}
	capacity := float64(burst)
	return &rateLimiter{
		name:     name,
		tokens:   capacity,
		capacity: capacity,
		rate:     perSecond,
		last:     time.Now(),
		log:      log,
	}
}

// wait blocks until a token is available or the context is done.
func (l *rateLimiter) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := time.Now()
		l.tokens += now.Sub(l.last).Seconds() * l.rate
		l.last = now
		if l.tokens > l.capacity {
			l.tokens = l.capacity
		}
		if l.tokens >= 1 {
			l.tokens--
			l.mu.Unlock()
			return nil
		}
		needed := (1 - l.tokens) / l.rate
		l.mu.Unlock()

		timer := time.NewTimer(time.Duration(needed * float64(time.Second)))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

// Manifest is a fetched manifest.
type Manifest struct {
	MediaType string
	Digest    digest.Digest
	Body      []byte
}

// Manifest media types a client may ask for. Docker sends an Accept list; we
// send the OCI types first so the upstream prefers them.
const manifestAccept = "application/vnd.oci.image.manifest.v1+json," +
	"application/vnd.oci.image.index.v1+json," +
	"application/vnd.docker.distribution.manifest.v2+json," +
	"application/vnd.docker.distribution.manifest.list.v2+json," +
	"application/vnd.docker.distribution.manifest.v1+json," +
	"application/vnd.docker.distribution.manifest.v1+prettyjws"

// GetManifest fetches a manifest by tag or digest and verifies its digest.
func (c *Client) GetManifest(ctx context.Context, u config.Upstream, repo, ref string) (*Manifest, error) {
	resp, err := c.do(ctx, requestOptions{
		Upstream: u,
		Repo:     repo,
		Method:   http.MethodGet,
		Path:     "manifests/" + ref,
		Accept:   manifestAccept,
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp)

	if err := checkStatus(resp, u); err != nil {
		return nil, err
	}

	// Manifests are small and bounded by the spec; cap the read so a hostile
	// or broken upstream cannot exhaust memory.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}

	computed := digest.FromBytes(body)
	if declared := resp.Header.Get("Docker-Content-Digest"); declared != "" {
		if declared != computed.String() {
			return nil, fmt.Errorf("%w: upstream declared %s but the body hashes to %s",
				errManifestDigest, declared, computed)
		}
	} else if _, err := digest.Parse(ref); err == nil && ref != computed.String() {
		// The reference was a digest and the body does not match it.
		return nil, fmt.Errorf("%w: requested %s but the body hashes to %s",
			errManifestDigest, ref, computed)
	}

	mediaType := resp.Header.Get("Content-Type")
	if mediaType == "" {
		mediaType = detectManifestMediaType(body)
	}

	return &Manifest{MediaType: mediaType, Digest: computed, Body: body}, nil
}

// errManifestDigest is returned when a manifest body does not match its
// declared digest. Failing closed here is what prevents a substituted manifest
// from pinning a client to attacker-chosen layer digests.
var errManifestDigest = errors.New("manifest digest mismatch")

// BlobResult describes a fetched blob.
type BlobResult struct {
	Size int64
}

// GetBlob streams a blob from upstream into w.
//
// The caller is expected to verify the digest: this function does not buffer,
// so it cannot. Verifying while writing to the store costs nothing extra,
// because the store hashes on the way to disk anyway.
func (c *Client) GetBlob(ctx context.Context, u config.Upstream, repo string, d digest.Digest, w io.Writer) (*BlobResult, error) {
	resp, err := c.do(ctx, requestOptions{
		Upstream: u,
		Repo:     repo,
		Method:   http.MethodGet,
		Path:     "blobs/" + d.String(),
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp)

	if err := checkStatus(resp, u); err != nil {
		return nil, err
	}

	buf := make([]byte, copyBufferSize)
	n, err := io.CopyBuffer(w, resp.Body, buf)
	if err != nil {
		return nil, fmt.Errorf("stream blob from %s: %w", u.Name, err)
	}
	return &BlobResult{Size: n}, nil
}

// HeadBlob reports whether a blob exists upstream and its size.
func (c *Client) HeadBlob(ctx context.Context, u config.Upstream, repo string, d digest.Digest) (int64, error) {
	resp, err := c.do(ctx, requestOptions{
		Upstream: u,
		Repo:     repo,
		Method:   http.MethodHead,
		Path:     "blobs/" + d.String(),
	})
	if err != nil {
		return 0, err
	}
	defer drainAndClose(resp)

	if err := checkStatus(resp, u); err != nil {
		return 0, err
	}
	return resp.ContentLength, nil
}

// detectManifestMediaType infers a manifest's type from its shape when the
// upstream did not send a usable Content-Type, since a wrong type makes the
// client's pull fail.
func detectManifestMediaType(body []byte) string {
	if len(body) == 0 {
		return "application/vnd.oci.image.manifest.v1+json"
	}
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
	if len(probe.Layers) > 0 {
		return "application/vnd.oci.image.manifest.v1+json"
	}
	// A schemaVersion of 1 means a legacy Docker v2 schema 1 manifest, which
	// is signed differently and must be labelled correctly.
	if len(body) > 0 && strings.Contains(string(body[:min(200, len(body))]), `"schemaVersion":1`) {
		return "application/vnd.docker.distribution.manifest.v1+prettyjws"
	}
	return "application/vnd.oci.image.manifest.v1+json"
}

// credentialsFor returns the basic-auth pair for an upstream, if any.
func (c *Client) credentialsFor(u config.Upstream) (user, pass string, ok bool) {
	if u.Username == "" && u.Password == "" {
		return "", "", false
	}
	return u.Username, u.Password, true
}

// setBasicAuth attaches upstream credentials when configured. Public
// registries mostly use anonymous bearer tokens, so this is only for a private
// upstream or one that requires a token for every request.
func (c *Client) setBasicAuth(req *http.Request, u config.Upstream) {
	if user, pass, ok := c.credentialsFor(u); ok {
		req.SetBasicAuth(user, pass)
		return
	}
	// A token file may hold a bearer token rather than a password. Attach it
	// directly when the upstream did not issue us a challenge of its own.
	if u.Token != "" && req.Header.Get("Authorization") == "" {
		req.Header.Set("Authorization", "Bearer "+u.Token)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
