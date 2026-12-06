package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/arkan/regproxy/internal/config"
)

const (
	// tagsPageSize is the page size requested from upstream. Registries cap
	// the number of tags per response, so a repository with many tags needs
	// several requests regardless.
	tagsPageSize = 1000

	// maxTagPages bounds the walk, so a registry that ignores the pagination
	// parameters cannot spin us forever.
	maxTagPages = 200

	// tagsBodyLimit caps a single page body.
	tagsBodyLimit = 8 << 20
)

// Tags returns every tag for a repository, walking upstream pages as needed.
//
// The pages are walked sequentially, and that is not an oversight. The
// distribution spec paginates with a `last` cursor rather than an offset, so
// the cursor for page N is the last tag of page N-1, which is not known until
// page N-1 has come back. There is no way to request pages out of order, so a
// fan-out is impossible against a conforming registry.
//
// What this does fix is the part that actually hurts. A repository with 2000
// tags used to cost the caller twenty round trips of 100 tags each, and the
// registry throttles concurrent tag lookups per repository, so parallel clients
// queued behind one another. Requesting large pages and merging the result into
// one sorted list collapses that to the minimum number of round trips the API
// allows, and the caller caches the merged result so repeat listings cost
// nothing at all.
func (c *Client) Tags(ctx context.Context, u config.Upstream, repo string) ([]string, error) {
	var (
		all  []string
		last string
	)

	for page := 0; page < maxTagPages; page++ {
		tags, next, hasNext, err := c.tagPage(ctx, u, repo, last, tagsPageSize)
		if err != nil {
			if len(all) > 0 {
				// A partial list still serves the common case of a caller
				// looking for one specific tag. Failing outright would help
				// nobody, so report the error but return what we have.
				return dedupeSorted(all), err
			}
			return nil, err
		}

		all = append(all, tags...)

		if len(tags) == 0 {
			break
		}

		// The Link header is the spec's authoritative signal. Prefer it when
		// the registry provides one.
		if hasNext {
			// The registry told us there is more; believe it.
			if next == "" || (last != "" && next == last) {
				break
			}
			last = next
		} else {
			// No Link header, so fall back to page length. A page shorter than
			// what we asked for is the last one.
			//
			// Note the limitation: a registry that both caps the page size and
			// omits the Link header is indistinguishable from a registry that
			// returned its final short page. We stop rather than risk an
			// unbounded walk. Conforming registries, including Docker Hub and
			// distribution, send the Link header, so this path is a fallback.
			if len(tags) < tagsPageSize {
				break
			}
			if next == "" || (last != "" && next == last) {
				break
			}
			last = next
		}

		if err := ctx.Err(); err != nil {
			return dedupeSorted(all), err
		}
	}

	return dedupeSorted(all), nil
}

// tagPage fetches one page of a tag listing.
//
// It returns the tags, the cursor for the following page, and whether the
// registry indicated that a following page exists.
func (c *Client) tagPage(ctx context.Context, u config.Upstream, repo, last string, limit int) (tags []string, next string, hasNext bool, err error) {
	q := "n=" + strconv.Itoa(limit)
	if last != "" {
		q += "&last=" + url.QueryEscape(last)
	}

	resp, err := c.do(ctx, requestOptions{
		Upstream: u,
		Repo:     repo,
		Method:   http.MethodGet,
		Path:     "tags/list",
		Query:    q,
		Accept:   "application/json",
	})
	if err != nil {
		return nil, "", false, err
	}
	defer drainAndClose(resp)

	if err := checkStatus(resp, u); err != nil {
		return nil, "", false, err
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, tagsBodyLimit))
	if err != nil {
		return nil, "", false, fmt.Errorf("read tags list: %w", err)
	}

	var tr tagsResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, "", false, fmt.Errorf("parse tags list: %w", err)
	}

	if len(tr.Tags) == 0 {
		return tr.Tags, "", false, nil
	}
	next = tr.Tags[len(tr.Tags)-1]

	// hasNext is only meaningful when the registry volunteers it; an absent
	// Link header means the caller should fall back to page-length reasoning.
	hasNext = linkHasNext(resp.Header.Get("Link"))
	return tr.Tags, next, hasNext, nil
}

// linkHasNext reports whether a Link header advertises a following page.
func linkHasNext(header string) bool {
	if header == "" {
		return false
	}
	return strings.Contains(header, `rel="next"`)
}

// tagsResponse is the listing body.
type tagsResponse struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

// dedupeSorted returns a sorted, duplicate-free copy.
func dedupeSorted(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, t := range in {
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

var _ = strings.TrimSpace
