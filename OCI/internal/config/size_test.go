package config

import (
	"encoding/json"
	"testing"

	"gopkg.in/yaml.v3"
)

// The sample configuration advertises "200GB", so the file format has to accept
// it. YAML decodes a bare string into a string, not an integer, which is why
// this needs a real type rather than an int64 with a comment.
func TestSizeFromYAML(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"max_size: 2147483648", 2147483648},
		{"max_size: 500MB", 500_000_000},
		{"max_size: 500MiB", 524_288_000},
		{"max_size: 200GB", 200_000_000_000},
		{"max_size: 200GiB", 214_748_364_800},
		{"max_size: 1TB", 1_000_000_000_000},
		{"max_size: 1.5GB", 1_500_000_000},
		{"max_size: 10G", 10_737_418_240}, // bare letter is binary
		{"max_size: 4096B", 4096},
		{"max_size: 0", 0},
		{"max_size: '0'", 0},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			var v struct {
				MaxSize Size `yaml:"max_size"`
			}
			if err := yaml.Unmarshal([]byte(tc.in), &v); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if int64(v.MaxSize) != tc.want {
				t.Errorf("got %d, want %d", int64(v.MaxSize), tc.want)
			}
		})
	}
}

// A typo should be reported, not silently becoming zero, which would read as
// "unlimited" and quietly disable the very protection the setting exists for.
func TestSizeRejectsGarbage(t *testing.T) {
	for _, in := range []string{
		"max_size: banana",
		"max_size: 12ZZ",
		"max_size: -5GB",
		"max_size: -1",
		"max_size: []",
		"max_size: {}",
	} {
		t.Run(in, func(t *testing.T) {
			var v struct {
				MaxSize Size `yaml:"max_size"`
			}
			err := yaml.Unmarshal([]byte(in), &v)
			if err == nil {
				t.Errorf("accepted %q as %d", in, int64(v.MaxSize))
			}
		})
	}
}

func TestSizeFromJSON(t *testing.T) {
	var v struct {
		MaxSize Size `json:"max_size"`
	}
	if err := json.Unmarshal([]byte(`{"max_size":"200GB"}`), &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if int64(v.MaxSize) != 200_000_000_000 {
		t.Errorf("got %d, want 200000000000", int64(v.MaxSize))
	}

	// A machine consumer gets a plain number back.
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(out) != `{"max_size":200000000000}` {
		t.Errorf("marshalled as %s", out)
	}
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"1024", 1024, false},
		{"1KB", 1000, false},
		{"1KiB", 1024, false},
		{" 2 GB ", 2_000_000_000, false},
		{"1.5MB", 1_500_000, false},
		{"", 0, true},
		{"nonsense", 0, true},
		{"-1", 0, true},
		{"GB", 0, true},
	}
	for _, tc := range tests {
		got, err := ParseSize(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseSize(%q) = %d, want an error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSize(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// The environment and the file must accept identical syntax, or an operator who
// works out the right value in one place cannot use it in the other.
func TestSizeEnvAndFileAgree(t *testing.T) {
	t.Setenv("REGPROXY_STORE_MAX_SIZE", "200GB")

	cfg := Default()
	cfg.Upstream = []Upstream{{Name: "docker.io", Host: "registry-1.docker.io"}}
	if err := cfg.ApplyEnv(); err != nil {
		t.Fatalf("ApplyEnv: %v", err)
	}

	var fromFile Config
	body := "store:\n  root: /x\n  max_size: 200GB\ndefault_upstream: docker.io\nupstreams:\n  - name: docker.io\n    host: registry-1.docker.io\n"
	if err := yaml.Unmarshal([]byte(body), &fromFile); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if cfg.Store.MaxSize != fromFile.Store.MaxSize {
		t.Errorf("env gave %d, file gave %d", int64(cfg.Store.MaxSize), int64(fromFile.Store.MaxSize))
	}
}
