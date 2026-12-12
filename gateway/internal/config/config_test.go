package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gocache.yaml")
	raw := `
listen: ":8080"
oci:
  config_file: ../OCI/regproxy.yaml
pacman:
  backend: http://pacoloco:9129
  architectures:
    x86_64:
      pacoloco_repo: archlinux_x86_64
      paths:
        core: core/os/x86_64
        multilib: multilib/os/x86_64
    aarch64:
      pacoloco_repo: archlinux_aarch64
      paths:
        core: core/os/aarch64
  repositories:
    core:
      architectures: [x86_64, aarch64]
    multilib:
      architectures: [x86_64]
apt:
  backend: http://apt-cacher-ng:3142
pypi:
  backend: http://devpi:3141
  outside_url: https://packages.example.test
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8080" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
	if cfg.Pacman.Architectures["aarch64"].Paths["core"] != "core/os/aarch64" {
		t.Fatalf("wrong aarch64 path: %#v", cfg.Pacman.Architectures["aarch64"])
	}
	if cfg.APT.Prefix != "/apt/" || !cfg.APT.StripPrefix {
		t.Fatalf("unexpected APT route defaults: %#v", cfg.APT)
	}
	if cfg.PyPI.Prefix != "/root/pypi/" {
		t.Fatalf("unexpected PyPI route default: %#v", cfg.PyPI)
	}
	if cfg.PyPI.OutsideURL != "https://packages.example.test" {
		t.Fatalf("outside_url = %q", cfg.PyPI.OutsideURL)
	}
}

func TestPackageBackendsAreOptional(t *testing.T) {
	cfg := validConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("optional package backends should be disabled by default: %v", err)
	}
}

func TestValidateRejectsUnavailableRepository(t *testing.T) {
	cfg := Default()
	cfg.OCI.ConfigFile = "oci.yaml"
	cfg.Pacman.Backend = "http://pacoloco:9129"
	cfg.Pacman.Architectures = map[string]Architecture{
		"aarch64": {
			PacolocoRepo: "archlinux_aarch64",
			Paths:        map[string]string{"core": "core/os/aarch64"},
		},
	}
	cfg.Pacman.Repositories = map[string]Repository{
		"multilib": {Architectures: []string{"aarch64"}},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("expected unavailable repository error, got %v", err)
	}
}

func TestValidateRejectsUnsafePackagePrefix(t *testing.T) {
	for _, prefix := range []string{"/", "apt/", "/apt", "/apt//", "/apt/../"} {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: prefix, StripPrefix: true}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted unsafe APT prefix %q", prefix)
		}
	}
}

func TestValidateRejectsReservedAndOverlappingPrefixes(t *testing.T) {
	t.Run("reserved route", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: "/v2/cache/", StripPrefix: true}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected reserved route error, got %v", err)
		}
	})
	t.Run("overlap", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: "/packages/", StripPrefix: true}
		cfg.PyPI = PackageProxy{Backend: "http://devpi:3141", Prefix: "/packages/pypi/"}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("expected overlapping prefix error, got %v", err)
		}
	})
}

func TestValidateRejectsInvalidPackageBackendAndOutsideURL(t *testing.T) {
	t.Run("backend credentials", func(t *testing.T) {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://user:pass@apt-cacher-ng:3142", Prefix: "/apt/", StripPrefix: true}
		if err := cfg.Validate(); err == nil {
			t.Fatal("Validate accepted credentials embedded in backend URL")
		}
	})
	t.Run("outside URL path", func(t *testing.T) {
		cfg := validConfig()
		cfg.PyPI = PackageProxy{Backend: "http://devpi:3141", Prefix: "/root/pypi/", OutsideURL: "https://packages.example.test/subpath"}
		if err := cfg.Validate(); err == nil {
			t.Fatal("Validate accepted an outside_url with a path")
		}
	})
}

func validConfig() Config {
	cfg := Default()
	cfg.OCI.ConfigFile = "oci.yaml"
	cfg.Pacman.Backend = "http://pacoloco:9129"
	cfg.Pacman.Architectures = map[string]Architecture{
		"x86_64": {
			PacolocoRepo: "archlinux_x86_64",
			Paths: map[string]string{
				"core":     "core/os/x86_64",
				"multilib": "multilib/os/x86_64",
			},
		},
	}
	cfg.Pacman.Repositories = map[string]Repository{
		"core":     {Architectures: []string{"x86_64"}},
		"multilib": {Architectures: []string{"x86_64"}},
	}
	return cfg
}

func TestValidateRejectsPrefixesThatNeedEscaping(t *testing.T) {
	for _, prefix := range []string{"/café/", "/apt cache/"} {
		cfg := validConfig()
		cfg.APT = PackageProxy{Backend: "http://apt-cacher-ng:3142", Prefix: prefix, StripPrefix: true}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate accepted prefix %q", prefix)
		}
	}
}
