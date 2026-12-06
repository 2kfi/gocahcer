package gc

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/arkan/regproxy/internal/digest"
)

// manifestRefs extracts every blob digest a manifest refers to.
//
// Two shapes must be handled, and missing either one would orphan the config
// blob or an index's per-platform manifests:
//
//   - image manifest: "config" plus every entry in "layers"
//   - image index:    every entry in "manifests"
func manifestRefs(body []byte) []digest.Digest {
	var m struct {
		Config    json.RawMessage   `json:"config"`
		Layers    []json.RawMessage `json:"layers"`
		Manifests []json.RawMessage `json:"manifests"`
		Subject   json.RawMessage   `json:"subject"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil
	}

	var out []digest.Digest
	add := func(raw json.RawMessage) {
		var ref struct {
			Digest string `json:"digest"`
		}
		if err := json.Unmarshal(raw, &ref); err != nil {
			return
		}
		d, err := digest.Parse(ref.Digest)
		if err != nil {
			return
		}
		out = append(out, d)
	}

	add(m.Config)
	for _, l := range m.Layers {
		add(l)
	}
	for _, sub := range m.Manifests {
		add(sub)
	}
	return out
}

// referencedDigests is manifestRefs for a whole manifest body.
func referencedDigests(body []byte) []digest.Digest { return manifestRefs(body) }

func formatInt(n int64) string { return strconv.FormatInt(n, 10) }

var _ = fmt.Sprintf
var _ = time.Now
