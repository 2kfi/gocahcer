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
	Listen string `yaml:"listen"`
	OCI    OCI    `yaml:"oci"`
	Pacman Pacman `yaml:"pacman"`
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

// Default returns configuration defaults.
func Default() Config {
	return Config{Listen: ":8080"}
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
	return nil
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
