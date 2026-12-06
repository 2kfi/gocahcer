package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/arkan/regproxy/internal/digest"
)

// The distribution spec applies `last` first and `n` second. Getting this
// backwards makes a client walking the catalog page by page skip entries, or
// loop forever when the cursor is already past the truncation point.
func TestPaginateAppliesLastBeforeN(t *testing.T) {
	all := []string{"a", "b", "c", "d", "e"}

	tests := []struct {
		name string
		n    string
		last string
		want []string
	}{
		{"no parameters", "", "", []string{"a", "b", "c", "d", "e"}},
		{"n bounds the page", "2", "", []string{"a", "b"}},
		{"last resumes", "", "c", []string{"d", "e"}},
		{"last is exclusive", "", "a", []string{"b", "c", "d", "e"}},
		{"last then n", "2", "b", []string{"c", "d"}},
		{"last past the end", "2", "e", []string{}},
		{"last before the start", "2", "", []string{"a", "b"}},
		{"n larger than the set", "99", "", []string{"a", "b", "c", "d", "e"}},
		{"n of zero", "0", "", []string{}},
		{"negative n is ignored", "-1", "", []string{"a", "b", "c", "d", "e"}},
		{"unparseable n is ignored", "abc", "", []string{"a", "b", "c", "d", "e"}},
		{"empty last is ignored", "", "", []string{"a", "b", "c", "d", "e"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Copy so a mutation cannot leak between cases.
			in := append([]string(nil), all...)
			got := paginate(in, tc.n, tc.last)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("paginate(%v, n=%q, last=%q) = %v, want %v",
					all, tc.n, tc.last, got, tc.want)
			}
		})
	}
}

// Walking page by page must visit every entry exactly once, which is the
// property the ordering bug above would break.
func TestCatalogPaginationWalkVisitsEverythingOnce(t *testing.T) {
	all := []string{"a", "b", "c", "d", "e", "f", "g"}
	var seen []string
	last := ""
	pages := 0

	for {
		page := paginate(append([]string(nil), all...), "3", last)
		if len(page) == 0 {
			break
		}
		pages++
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		seen = append(seen, page...)
		last = page[len(page)-1]
	}

	if !reflect.DeepEqual(seen, all) {
		t.Errorf("walk visited %v, want %v", seen, all)
	}
	if pages != 3 {
		t.Errorf("took %d pages, want 3", pages)
	}
}

// Tags must honour pagination too, since clients walk them the same way.
func TestTagsListHonoursPagination(t *testing.T) {
	_, up, srv := newTestAPI(t)

	for _, tag := range []string{"v1", "v2", "v3", "v4", "v5"} {
		up.manifests[tag] = []byte(`{"schemaVersion":2,"tag":"` + tag + `"}`)
		get(t, srv, http.MethodGet, "/v2/library/test/manifests/"+tag, "Accept", manifestAccept)
	}

	_, _, body := get(t, srv, http.MethodGet, "/v2/library/test/tags/list?n=2")
	var page tagsResponse
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("tags response is not JSON: %s", body)
	}
	if len(page.Tags) != 2 {
		t.Errorf("got %d tags with n=2, want 2: %v", len(page.Tags), page.Tags)
	}
	// Sorted output, so the cursor walk is well-defined.
	if page.Tags[0] != "v1" || page.Tags[1] != "v2" {
		t.Errorf("first page = %v, want [v1 v2]", page.Tags)
	}

	_, _, body = get(t, srv, http.MethodGet, "/v2/library/test/tags/list?last=v2&n=2")
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("tags response is not JSON: %s", body)
	}
	if len(page.Tags) == 0 || page.Tags[0] != "v3" {
		t.Errorf("second page = %v, want it to start at v3", page.Tags)
	}
}

// Byte accounting must reflect what was actually sent, not the size of the
// blob. Reporting full size for a partial response would claim cache savings
// that never happened.
func TestServedByteAccounting(t *testing.T) {
	a, up, srv := newTestAPI(t)

	content := bytes.Repeat([]byte("0123456789"), 1000) // 10000 bytes
	d := digest.FromBytes(content)
	up.blobs[d.String()] = content

	// Full GET.
	before := a.store.Stats().BytesServed
	get(t, srv, http.MethodGet, "/v2/library/test/blobs/"+d.String())
	waitForServed(t, a, before, int64(len(content)))

	// Partial GET must record only the requested window, not the whole blob.
	before = a.store.Stats().BytesServed
	get(t, srv, http.MethodGet, "/v2/library/test/blobs/"+d.String(), "Range", "bytes=0-99")
	waitForServed(t, a, before, 100)

	// HEAD sends no body at all.
	before = a.store.Stats().BytesServed
	get(t, srv, http.MethodHead, "/v2/library/test/blobs/"+d.String())
	time.Sleep(50 * time.Millisecond)
	if got := a.store.Stats().BytesServed - before; got != 0 {
		t.Errorf("HEAD recorded %d bytes, want 0", got)
	}
}

// waitForServed waits for the served-byte counter to reach the expected delta.
//
// The counter is incremented after the response is written, so a client can
// observe a complete response slightly before the server finishes its
// bookkeeping. Polling makes the assertion deterministic without weakening it:
// if the accounting is wrong, the counter never converges and the test fails on
// the deadline rather than passing by luck.
func waitForServed(t *testing.T, a *API, before, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got := a.store.Stats().BytesServed - before
		if got == want {
			return
		}
		if got > want {
			t.Fatalf("recorded %d bytes, want %d: over-counted", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("recorded %d bytes, want %d: counter never converged",
		a.store.Stats().BytesServed-before, want)
}

// Wrapping the ResponseWriter must not cost the zero-copy path, or every layer
// byte gets copied through userspace and the proxy gets measurably slower.
func TestCountingWriterPreservesReaderFrom(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := &countingWriter{ResponseWriter: rec}

	// ServeContent reaches for io.ReaderFrom; if the wrapper hides it, blobs
	// are copied instead of sent.
	if _, ok := any(cw).(io.ReaderFrom); !ok {
		t.Fatal("countingWriter does not implement io.ReaderFrom")
	}

	n, err := cw.ReadFrom(bytes.NewReader([]byte("payload")))
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if n != 7 {
		t.Errorf("ReadFrom returned %d, want 7", n)
	}
	if cw.written != 7 {
		t.Errorf("recorded %d bytes, want 7", cw.written)
	}
	if !strings.Contains(rec.Body.String(), "payload") {
		t.Errorf("underlying writer got %q", rec.Body.String())
	}
}

func TestCountingWriterRecordsStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := &countingWriter{ResponseWriter: rec}

	cw.WriteHeader(http.StatusPartialContent)
	if cw.status != http.StatusPartialContent {
		t.Errorf("status = %d, want 206", cw.status)
	}
	// A second WriteHeader must not overwrite the recorded first one.
	cw.WriteHeader(http.StatusOK)
	if cw.status != http.StatusPartialContent {
		t.Errorf("status = %d after second WriteHeader, want the first (206)", cw.status)
	}
}
