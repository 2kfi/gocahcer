// Package config loads configuration for the unified gateway.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the unified gateway configuration.
type Config struct {
	Listen string       `yaml:"listen"`
	OCI    OCI          `yaml:"oci"`
	Pacman Pacman       `yaml:"pacman"`
	APT    PackageProxy `yaml:"apt"`
	PyPI   PackageProxy `yaml:"pypi"`
}

// OCI points at the existing regproxy configuration.
type OCI struct {
	ConfigFile string `yaml:"config_file"`
}

// Pacman configures the Pacoloco repository route.
type Pacman struct {
	Backend       string                  `yaml:"backend"`
	Architectures map[string]Architecture `yaml:"architectures"`
	Repositories  map[string]Repository   `yaml:"repositories"`
}

// Architecture maps one architecture to its Pacoloco repository and the
// upstream-relative path of each supported repository.
type Architecture struct {
	PacolocoRepo string            `yaml:"pacoloco_repo"`
	Paths        map[string]string `yaml:"paths"`
}

// Repository lists the architectures for which a repository is valid.
type Repository struct {
	Architectures []string `yaml:"architectures"`
}

// PackageProxy configures an external package-cache backend. Prefix is the
// public path mounted by gocache. StripPrefix removes it before forwarding;
// apt-cacher-ng uses this for mirror-style URLs, while devpi keeps its native
// /root/pypi/... path. OutsideURL is sent as X-outside-url when configured.
type PackageProxy struct {
	Backend     string `yaml:"backend"`
	Prefix      string `yaml:"prefix"`
	StripPrefix bool   `yaml:"strip_prefix"`
	OutsideURL  string `yaml:"outside_url"`
}

// Default returns configuration defaults. APT and PyPI remain disabled until
// their backend URLs are explicitly configured.
func Default() Config {
	return Config{
		Listen: ":8080",
		APT: PackageProxy{
			Prefix:      "/apt/",
			StripPrefix: true,
		},
		PyPI: PackageProxy{
			Prefix: "/root/pypi/",
		},
	}
}

// LoadFile reads and validates a YAML configuration file.
func LoadFile(path string) (Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate checks that all public routes map to explicit backend routes.
func (c *Config) Validate() error {
	if c.Listen == "" {
		return errors.New("listen is required")
	}
	if c.OCI.ConfigFile == "" {
		return errors.New("oci.config_file is required")
	}
	if c.Pacman.Backend == "" {
		return errors.New("pacman.backend is required")
	}
	u, err := url.Parse(c.Pacman.Backend)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("pacman.backend must be an absolute URL: %q", c.Pacman.Backend)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("pacman.backend scheme must be http or https, got %q", u.Scheme)
	}
	if len(c.Pacman.Architectures) == 0 {
		return errors.New("pacman.architectures must not be empty")
	}
	if len(c.Pacman.Repositories) == 0 {
		return errors.New("pacman.repositories must not be empty")
	}
	for arch, a := range c.Pacman.Architectures {
		if a.PacolocoRepo == "" {
			return fmt.Errorf("pacman architecture %q: pacoloco_repo is required", arch)
		}
		for repo, path := range a.Paths {
			if err := validateRelativePath(path); err != nil {
				return fmt.Errorf("pacman architecture %q repository %q: %w", arch, repo, err)
			}
		}
	}
	for repo, r := range c.Pacman.Repositories {
		if len(r.Architectures) == 0 {
			return fmt.Errorf("pacman repository %q has no architectures", repo)
		}
		for _, arch := range r.Architectures {
			a, ok := c.Pacman.Architectures[arch]
			if !ok {
				return fmt.Errorf("pacman repository %q references unknown architecture %q", repo, arch)
			}
			if a.Paths[repo] == "" {
				return fmt.Errorf("pacman repository %q is not available for architecture %q", repo, arch)
			}
		}
	}

	if err := validatePackageProxy("apt", c.APT); err != nil {
		return err
	}
	if err := validatePackageProxy("pypi", c.PyPI); err != nil {
		return err
	}
	if c.APT.Backend != "" && c.PyPI.Backend != "" &&
		prefixesOverlap(c.APT.Prefix, c.PyPI.Prefix) {
		return errors.New("apt.prefix and pypi.prefix must not overlap")
	}
	return nil
}

func validatePackageProxy(name string, p PackageProxy) error {
	if p.Backend == "" {
		if p.OutsideURL != "" {
			return fmt.Errorf("%s.outside_url requires %s.backend", name, name)
		}
		return nil
	}

	u, err := url.Parse(p.Backend)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s.backend must be an absolute HTTP(S) URL without credentials, query, or fragment: %q", name, p.Backend)
	}
	if err := validatePublicPrefix(p.Prefix); err != nil {
		return fmt.Errorf("%s.prefix: %w", name, err)
	}
	if prefixesOverlap(p.Prefix, "/v2/") || prefixesOverlap(p.Prefix, "/pacman/repos/") {
		return fmt.Errorf("%s.prefix overlaps a reserved gateway route", name)
	}
	if p.OutsideURL != "" {
		outside, err := url.Parse(p.OutsideURL)
		if err != nil || (outside.Scheme != "http" && outside.Scheme != "https") ||
			outside.Host == "" || outside.User != nil || outside.RawQuery != "" ||
			outside.Fragment != "" || (outside.Path != "" && outside.Path != "/") {
			return fmt.Errorf("%s.outside_url must be an absolute HTTP(S) origin: %q", name, p.OutsideURL)
		}
	}
	return nil
}

func validatePublicPrefix(prefix string) error {
	if prefix == "" || prefix == "/" ||
		!strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") ||
		strings.Contains(prefix, "//") || strings.ContainsAny(prefix, "\\?#%\x00") {
		return errors.New("must be a clean absolute path ending in /")
	}
	for _, r := range prefix {
		if !isUnescapedPathChar(r) {
			return fmt.Errorf("character %q must be URL-escaped", r)
		}
	}
	for _, segment := range strings.Split(strings.Trim(prefix, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid path segment %q", segment)
		}
	}
	return nil
}

func isUnescapedPathChar(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case 45, 46, 95, 126, 33, 36, 38, 39, 40, 41, 42, 43, 44, 59, 61, 58, 64, 47:
		return true
	default:
		return false
	}
}

func prefixesOverlap(a, b string) bool {
	return a != "" && b != "" && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))
}'()*+,;=:@/", r)
}

func prefixesOverlap(a, b string) bool {
	return a != "" && b != "" && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))
}

func validateRelativePath(path string) error {
	if strings.HasPrefix(path, "/") {
		return errors.New("path must be relative")
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid path segment %q", segment)
		}
	}
	return nil
}
