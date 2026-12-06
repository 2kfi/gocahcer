// Package config loads and validates regproxy's configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the full configuration.
type Config struct {
	// Listen is the address the HTTP server binds, e.g. ":5000".
	Listen string `yaml:"listen"`

	Store    Store      `yaml:"store"`
	Upstream []Upstream `yaml:"upstreams"`

	// DefaultUpstream names the upstream that serves requests whose path
	// carries no recognized upstream prefix. It is how Docker Hub traffic
	// arrives from a configured registry mirror.
	DefaultUpstream string `yaml:"default_upstream"`

	// TagTTL is how long a tag-to-digest resolution may be served without
	// revalidating upstream. Short by design: it bounds how long a moved tag
	// stays invisible, and it is the only staleness the cache introduces.
	TagTTL time.Duration `yaml:"tag_ttl"`

	// FetchTimeout bounds one upstream fetch. Generous, because a cold
	// multi-gigabyte layer on a slow link is legitimately slow, but finite so a
	// wedged upstream cannot hold a single-flight key forever and block every
	// later pull of the same blob.
	FetchTimeout time.Duration `yaml:"fetch_timeout"`

	// GCInterval is how often background garbage collection runs.
	GCInterval time.Duration `yaml:"gc_interval"`

	// NegativeTTL is how long an upstream "not found" answer is remembered.
	//
	// Short by default. Clients resolve an image by trying several candidate
	// manifests, and a name that does not resolve repeats that cost on every
	// pull. Remembering the miss collapses it, but content is created upstream
	// constantly, so the window has to stay small.
	NegativeTTL time.Duration `yaml:"negative_ttl"`

	// Prefetch enables fetching a manifest's blobs in the background so the
	// next request for them finds them on disk.
	Prefetch bool `yaml:"prefetch"`

	// PrefetchMax bounds background fetches per manifest resolution.
	PrefetchMax int `yaml:"prefetch_max"`

	// Metrics configures the Prometheus endpoint.
	Metrics Metrics `yaml:"metrics"`

	// Auth configures write-path authentication.
	Auth Auth `yaml:"auth"`

	Limits Limits `yaml:"limits"`
}

// Metrics configures the Prometheus endpoint.
type Metrics struct {
	// Listen is the address for /metrics. Empty disables it.
	//
	// It is a separate listener from the registry so metrics are never exposed
	// on the same port as the registry protocol.
	Listen string `yaml:"listen"`
}

// Auth configures write-path authentication.
type Auth struct {
	// HtpasswdFile is the path to an htpasswd file. With no file or no
	// accounts in it, the write path is disabled rather than left open.
	//
	// The file is re-read when it changes, so adding a teammate does not need a
	// restart.
	HtpasswdFile string `yaml:"htpasswd_file"`
}

// Store configures the on-disk cache.
type Store struct {
	Root string `yaml:"root"`
	// MaxSize caps total store bytes, 0 for unlimited.
	//
	// This is the setting that matters on a rotational disk. An age floor alone
	// cannot save a small volume: a burst of pulls can fill it long before
	// anything is old enough to collect. When the store exceeds this size,
	// collection evicts least-recently-used unreferenced blobs until it fits.
	MaxSize Size `yaml:"max_size"`
	// UnreferencedTTL is how long a blob must have been unreferenced by any
	// stored manifest before garbage collection may remove it. The window
	// exists because a pull can be mid-resolution: the manifest has named the
	// blob but the manifest itself has not been stored yet.
	UnreferencedTTL time.Duration `yaml:"unreferenced_ttl"`
}

// GCInterval is how often background garbage collection runs. Zero disables it.
type GCInterval = time.Duration

// Upstream is one remote registry regproxy can pull from.
type Upstream struct {
	// Name is the local namespace and the path prefix clients use,
	// e.g. "ghcr.io". It is also the directory namespace in the store, which
	// is what keeps ghcr.io/foo/bar and docker.io/foo/bar from colliding.
	Name string `yaml:"name"`
	// Host is the actual registry to contact.
	Host string `yaml:"host"`
	// Scheme is https unless there is a reason to use http.
	Scheme string `yaml:"scheme"`
	// PrefixAliases are additional path prefixes that map to this upstream, so
	// "index.docker.io" and "registry-1.docker.io" resolve to the same place.
	PrefixAliases []string `yaml:"prefix_aliases"`
	// Insecure disables TLS verification. For a registry on a private network
	// with a self-signed certificate.
	Insecure bool `yaml:"insecure"`

	// Username and Password authenticate to this upstream. Public registries
	// use anonymous bearer tokens and leave these empty; a private registry, or
	// ghcr.io for a private package, needs them.
	//
	// Prefer TokenFile over inline credentials: a config file is often readable
	// by more than its owner.
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// TokenFile is a path to a file holding the password or a bearer token.
	// The file's contents are read at startup.
	TokenFile string `yaml:"token_file"`

	// Token is resolved from TokenFile at startup and used as a bearer token
	// when the registry issues a bearer challenge. It is not meant to be set
	// directly in the config file.
	Token string `yaml:"-"`
}

// Limits bounds resource usage.
type Limits struct {
	// MaxBlobBytes caps a single blob, 0 for unlimited.
	MaxBlobBytes Size `yaml:"max_blob_bytes"`
	// MaxUpstreamConcurrent caps simultaneous upstream fetches, so a burst of
	// cache misses cannot open an unbounded number of upstream connections.
	MaxUpstreamConcurrent int `yaml:"max_upstream_concurrent"`
	// MaxClientConcurrent caps simultaneous in-flight client responses.
	MaxClientConcurrent int `yaml:"max_client_concurrent"`
	// RateBurst and RatePerSecond pace upstream fetches. Local pacing keeps a
	// burst of cache misses from being seen as abuse by a public registry,
	// which is much cheaper than discovering the limit by getting rejected.
	RateBurst     int     `yaml:"rate_burst"`
	RatePerSecond float64 `yaml:"rate_per_second"`
}

// Default returns a configuration with sensible values filled in.
func Default() Config {
	return Config{
		Listen:          ":5000",
		Store:           Store{Root: "/var/lib/regproxy", UnreferencedTTL: 7 * 24 * time.Hour},
		DefaultUpstream: "docker.io",
		TagTTL:          10 * time.Second,
		FetchTimeout:    30 * time.Minute,
		GCInterval:      6 * time.Hour,
		NegativeTTL:     30 * time.Second,
		Prefetch:        true,
		PrefetchMax:     8,
		Metrics:         Metrics{Listen: "127.0.0.1:9090"},
		Limits: Limits{
			MaxBlobBytes:          0,
			MaxUpstreamConcurrent: 32,
			MaxClientConcurrent:   512,
			RateBurst:             8,
			RatePerSecond:         4,
		},
	}
}

// Load reads a YAML configuration file, applies environment overrides, then
// fills in defaults for anything still unset.
//
// Order matters: defaults first, then the file on top, then the environment on
// top of that. The environment wins because it is what a deployment can change
// without rewriting the file baked into the image.
func Load(path string) (Config, error) {
	cfg := Default()

	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.ApplyEnv(); err != nil {
		return cfg, err
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// LoadFileOrEnv is Load, but tolerates a missing config file so a container
// can be configured entirely from the environment.
func LoadFileOrEnv(path string) (Config, error) {
	cfg := Default()

	if raw, err := os.ReadFile(path); err == nil {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return cfg, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return cfg, err
	}

	if err := cfg.ApplyEnv(); err != nil {
		return cfg, err
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate checks the configuration for internal consistency.
func (c *Config) Validate() error {
	if c.Listen == "" {
		return errors.New("listen address is required")
	}
	if c.Store.Root == "" {
		return errors.New("store.root is required")
	}
	if len(c.Upstream) == 0 {
		return errors.New("at least one upstream must be configured")
	}
	if c.TagTTL <= 0 {
		return errors.New("tag_ttl must be positive")
	}

	seen := make(map[string]bool, len(c.Upstream))
	for i := range c.Upstream {
		u := &c.Upstream[i]
		if u.Name == "" {
			return fmt.Errorf("upstream %d: name is required", i)
		}
		if u.Host == "" {
			return fmt.Errorf("upstream %q: host is required", u.Name)
		}
		if u.Scheme == "" {
			u.Scheme = "https"
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("upstream %q: scheme must be http or https, got %q", u.Name, u.Scheme)
		}
		if seen[u.Name] {
			return fmt.Errorf("duplicate upstream name %q", u.Name)
		}
		seen[u.Name] = true

		// An alias colliding with a real name would make routing ambiguous.
		for _, a := range u.PrefixAliases {
			if seen[a] {
				return fmt.Errorf("upstream %q: prefix alias %q collides with another upstream", u.Name, a)
			}
		}
	}

	if !seen[c.DefaultUpstream] {
		return fmt.Errorf("default_upstream %q is not among the configured upstreams", c.DefaultUpstream)
	}
	return nil
}

// UpstreamNames returns every accepted path prefix, including aliases, which is
// the set the router needs to recognize a prefixed request.
func (c *Config) UpstreamNames() []string {
	names := make([]string, 0, len(c.Upstream)*2)
	for _, u := range c.Upstream {
		names = append(names, u.Name)
		names = append(names, u.PrefixAliases...)
	}
	return names
}

// UpstreamByName finds an upstream by name or prefix alias.
func (c *Config) UpstreamByName(name string) (Upstream, bool) {
	for _, u := range c.Upstream {
		if u.Name == name {
			return u, true
		}
		for _, a := range u.PrefixAliases {
			if a == name {
				return u, true
			}
		}
	}
	return Upstream{}, false
}

// DefaultUpstreamConfig returns the upstream used for unprefixed requests.
func (c *Config) DefaultUpstreamConfig() (Upstream, error) {
	u, ok := c.UpstreamByName(c.DefaultUpstream)
	if !ok {
		return Upstream{}, fmt.Errorf("default_upstream %q is not configured", c.DefaultUpstream)
	}
	return u, nil
}
