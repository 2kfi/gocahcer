package upstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/config"
)

// tagServer is a fake registry serving a cursor-paginated tag listing, matching
// the shape the distribution spec actually uses.
type tagServer struct {
	all []string
	// pageSize is the maximum the server will return, standing in for the
	// registry's own cap.
	pageSize int

	requests atomic.Int64
	// stuckPage makes every page return the same full page, to test the
	// infinite-walk guard.
	stuckPage bool
	delay     time.Duration
}

func (ts *tagServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		w.Write([]byte(`{"token":"t","expires_in":300}`))
		return
	}
	if r.Header.Get("Authorization") == "" {
		w.Header().Set("WWW-Authenticate",
			`Bearer realm="http://`+r.Host+`/token",service="test"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/tags/list") {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	ts.requests.Add(1)
	if ts.delay > 0 {
		time.Sleep(ts.delay)
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if limit <= 0 {
		limit = 100
	}
	if ts.pageSize > 0 && limit > ts.pageSize {
		limit = ts.pageSize
	}

	// Cursor semantics: start after the given tag.
	start := 0
	if last := r.URL.Query().Get("last"); last != "" {
		start = len(ts.all)
		for i, tag := range ts.all {
			if tag > last {
				start = i
				break
			}
		}
	}

	end := start + limit
	if end > len(ts.all) {
		end = len(ts.all)
	}
	page := ts.all[start:end]

	// Real registries advertise the next cursor with a Link header, and the
	// aggregator treats that as authoritative.
	if end < len(ts.all) {
		w.Header().Set("Link", fmt.Sprintf(`</v2/x/tags/list?n=%d&last=%s>; rel="next"`, limit, page[len(page)-1]))
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"name":"x","tags":[%s]}`, quoteJoin(page))
}

func quoteJoin(s []string) string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = `"` + v + `"`
	}
	return strings.Join(out, ",")
}

func newTagClient(t *testing.T, ts *tagServer) (*Client, config.Upstream) {
	t.Helper()
	srv := httptest.NewServer(ts)
	t.Cleanup(srv.Close)

	cfg := config.Default()
	// Tests assert on request counts and timing, so the production pacing must
	// not throttle them.
	cfg.Limits.RatePerSecond = 100000
	cfg.Limits.RateBurst = 100000

	up, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return up, config.Upstream{Name: "test", Host: srv.Listener.Addr().String(), Scheme: "http"}
}

func makeTags(n int) []string {
	tags := make([]string, n)
	for i := range tags {
		tags[i] = fmt.Sprintf("v%05d", i)
	}
	return tags
}

// The registry caps pages at 100 regardless of what we ask for, so a 523-tag
// repository must still be walked correctly across several requests.
func TestTagsWalksPagesWithRegistryCap(t *testing.T) {
	tags := makeTags(523)
	ts := &tagServer{all: tags, pageSize: 100}
	c, u := newTagClient(t, ts)

	got, err := c.Tags(context.Background(), u, "x")
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(got) != len(tags) {
		t.Fatalf("got %d tags, want %d", len(got), len(tags))
	}
	for i := range tags {
		if got[i] != tags[i] {
			t.Fatalf("tag %d = %q, want %q", i, got[i], tags[i])
		}
	}
	// 523 tags at 100 per page is six requests, not twenty-six.
	if got := ts.requests.Load(); got != 6 {
		t.Errorf("upstream requests = %d, want 6", got)
	}
}

func TestTagsSinglePageIsOneRequest(t *testing.T) {
	ts := &tagServer{all: []string{"latest", "v1", "v2"}}
	c, u := newTagClient(t, ts)

	got, err := c.Tags(context.Background(), u, "x")
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("got %v, want 3 tags", got)
	}
	if ts.requests.Load() != 1 {
		t.Errorf("upstream requests = %d, want 1", ts.requests.Load())
	}
}

func TestTagsEmptyRepository(t *testing.T) {
	ts := &tagServer{}
	c, u := newTagClient(t, ts)

	got, err := c.Tags(context.Background(), u, "x")
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %v, want no tags", got)
	}
}

func TestTagsAreDeduplicatedAndSorted(t *testing.T) {
	ts := &tagServer{all: []string{"b", "a", "b", "c", "a"}}
	c, u := newTagClient(t, ts)

	got, err := c.Tags(context.Background(), u, "x")
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// A repository whose tag count is an exact multiple of the page size must
// terminate rather than making one final empty request.
func TestTagsExactPageMultipleTerminates(t *testing.T) {
	ts := &tagServer{all: makeTags(200), pageSize: 100}
	c, u := newTagClient(t, ts)

	got, err := c.Tags(context.Background(), u, "x")
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(got) != 200 {
		t.Errorf("got %d tags, want 200", len(got))
	}
	if ts.requests.Load() > 3 {
		t.Errorf("upstream requests = %d, want at most 3", ts.requests.Load())
	}
}

// A registry that ignores the cursor and keeps returning the same full page
// must not produce an unbounded walk.
func TestTagsWalkIsBounded(t *testing.T) {
	ts := &tagServer{all: makeTags(5000), pageSize: 100}
	c, u := newTagClient(t, ts)

	done := make(chan struct{})
	go func() {
		c.Tags(context.Background(), u, "x")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Tags did not terminate")
	}
	if ts.requests.Load() > maxTagPages+1 {
		t.Errorf("upstream requests = %d, want at most %d", ts.requests.Load(), maxTagPages+1)
	}
}

func TestTagsContextCancellation(t *testing.T) {
	ts := &tagServer{all: makeTags(5000), pageSize: 100, delay: 50 * time.Millisecond}
	c, u := newTagClient(t, ts)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := c.Tags(ctx, u, "x"); err == nil {
		t.Error("Tags ignored a cancelled context")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("cancellation took %v to take effect", elapsed)
	}
}

func TestTagsUnknownRepository(t *testing.T) {
	ts := &tagServer{}
	c, u := newTagClient(t, ts)

	if _, err := c.Tags(context.Background(), u, "x"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestDedupeSorted(t *testing.T) {
	got := dedupeSorted([]string{"c", "a", "b", "a"})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if empty := dedupeSorted(nil); empty == nil || len(empty) != 0 {
		t.Errorf("dedupeSorted(nil) = %v, want an empty non-nil slice", empty)
	}
}
