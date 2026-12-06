package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "regproxy.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

const minimalConfig = `
listen: ":5000"
store:
  root: /var/lib/regproxy
default_upstream: docker.io
upstreams:
  - name: docker.io
    host: registry-1.docker.io
`

func TestLoadMinimal(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimalConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != ":5000" {
		t.Errorf("listen = %q", cfg.Listen)
	}
	if cfg.DefaultUpstream != "docker.io" {
		t.Errorf("default_upstream = %q", cfg.DefaultUpstream)
	}
	// Unset values must fall back to the defaults rather than zero.
	if cfg.TagTTL != 10*time.Second {
		t.Errorf("tag_ttl = %v, want the default", cfg.TagTTL)
	}
	if cfg.Limits.MaxUpstreamConcurrent != 32 {
		t.Errorf("max_upstream_concurrent = %d, want the default", cfg.Limits.MaxUpstreamConcurrent)
	}
}

func TestSchemeDefaultsToHTTPS(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimalConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	u, ok := cfg.UpstreamByName("docker.io")
	if !ok {
		t.Fatal("docker.io upstream not found")
	}
	if u.Scheme != "https" {
		t.Errorf("scheme = %q, want https", u.Scheme)
	}
}

func TestLoadFull(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
listen: "127.0.0.1:8080"
store:
  root: /srv/regproxy
  max_size: 1073741824
  unreferenced_ttl: 48h
tag_ttl: 30s
fetch_timeout: 10m
gc_interval: 1h
default_upstream: docker.io
upstreams:
  - name: docker.io
    host: registry-1.docker.io
    prefix_aliases: [index.docker.io, registry-1.docker.io]
  - name: ghcr.io
    host: ghcr.io
    scheme: https
limits:
  max_blob_bytes: 5368709120
  max_upstream_concurrent: 64
  rate_burst: 16
  rate_per_second: 8
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.TagTTL != 30*time.Second {
		t.Errorf("tag_ttl = %v", cfg.TagTTL)
	}
	if cfg.GCInterval != time.Hour {
		t.Errorf("gc_interval = %v", cfg.GCInterval)
	}
	if cfg.Store.UnreferencedTTL != 48*time.Hour {
		t.Errorf("unreferenced_ttl = %v", cfg.Store.UnreferencedTTL)
	}
	if cfg.Limits.RatePerSecond != 8 {
		t.Errorf("rate_per_second = %v", cfg.Limits.RatePerSecond)
	}

	// An alias must resolve to the same upstream as the canonical name.
	u, ok := cfg.UpstreamByName("index.docker.io")
	if !ok {
		t.Fatal("alias did not resolve")
	}
	if u.Name != "docker.io" {
		t.Errorf("alias resolved to %q, want docker.io", u.Name)
	}
}

func TestUpstreamNamesIncludesAliases(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimalConfig+`
  - name: ghcr.io
    host: ghcr.io
    prefix_aliases: [ghcr.example]
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	names := cfg.UpstreamNames()

	for _, want := range []string{"docker.io", "ghcr.io", "ghcr.example"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("UpstreamNames missing %q: %v", want, names)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "no upstreams",
			body: "listen: \":5000\"\nstore:\n  root: /x\ndefault_upstream: docker.io\nupstreams: []\n",
		},
		{
			name: "default upstream not configured",
			body: "listen: \":5000\"\nstore:\n  root: /x\ndefault_upstream: quay.io\nupstreams:\n  - name: docker.io\n    host: registry-1.docker.io\n",
		},
		{
			name: "upstream without host",
			body: "listen: \":5000\"\nstore:\n  root: /x\ndefault_upstream: docker.io\nupstreams:\n  - name: docker.io\n",
		},
		{
			name: "duplicate upstream names",
			body: "listen: \":5000\"\nstore:\n  root: /x\ndefault_upstream: a\nupstreams:\n  - name: a\n    host: x\n  - name: a\n    host: y\n",
		},
		{
			name: "alias collides with another upstream",
			body: "listen: \":5000\"\nstore:\n  root: /x\ndefault_upstream: a\nupstreams:\n  - name: a\n    host: x\n  - name: b\n    host: y\n    prefix_aliases: [a]\n",
		},
		{
			name: "bad scheme",
			body: "listen: \":5000\"\nstore:\n  root: /x\ndefault_upstream: a\nupstreams:\n  - name: a\n    host: x\n    scheme: ftp\n",
		},
		{
			name: "missing listen",
			body: "listen: \"\"\nstore:\n  root: /x\ndefault_upstream: a\nupstreams:\n  - name: a\n    host: x\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, tc.body)); err == nil {
				t.Fatal("Load accepted an invalid configuration")
			}
		})
	}
}

// A collision between an alias and a real name makes routing ambiguous, so it
// is rejected rather than resolved by precedence.
func TestAliasCollisionIsRejected(t *testing.T) {
	cfg := Default()
	cfg.Upstream = []Upstream{
		{Name: "docker.io", Host: "registry-1.docker.io"},
		{Name: "ghcr.io", Host: "ghcr.io", PrefixAliases: []string{"docker.io"}},
	}
	if err := cfg.Validate(); err == nil {
		t.Error("Validate accepted a colliding prefix alias")
	}
}

func TestMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Error("Load succeeded for a missing file")
	}
}

func TestMalformedYAML(t *testing.T) {
	if _, err := Load(writeConfig(t, "listen: [unclosed\n")); err == nil {
		t.Error("Load accepted malformed YAML")
	}
}

func TestDefaultUpstreamConfig(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimalConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	u, err := cfg.DefaultUpstreamConfig()
	if err != nil {
		t.Fatalf("DefaultUpstreamConfig: %v", err)
	}
	if u.Host != "registry-1.docker.io" {
		t.Errorf("host = %q", u.Host)
	}
}

// An omitted store root falls back to the default rather than failing, so a
// minimal config file is still usable.
func TestStoreRootDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
listen: ":5000"
default_upstream: docker.io
upstreams:
  - name: docker.io
    host: registry-1.docker.io
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Store.Root != "/var/lib/regproxy" {
		t.Errorf("store root = %q, want the default", cfg.Store.Root)
	}
}
