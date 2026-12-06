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
