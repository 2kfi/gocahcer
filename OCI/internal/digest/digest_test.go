package digest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

const validHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParse(t *testing.T) {
	got, err := Parse("sha256:" + validHex)
	if err != nil {
		t.Fatalf("Parse(valid) = %v, want no error", err)
	}
	if got.String() != "sha256:"+validHex {
		t.Errorf("Parse round-trip mismatch: %q", got)
	}
	if got.Algorithm() != "sha256" {
		t.Errorf("Algorithm() = %q, want sha256", got.Algorithm())
	}
	if got.Hex() != validHex {
		t.Errorf("Hex() = %q, want %q", got.Hex(), validHex)
	}
}

func TestParseRejects(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr error
	}{
		{"empty", "", ErrInvalidFormat},
		{"no separator", validHex, ErrInvalidFormat},
		{"unknown algorithm", "sha512:" + validHex, ErrUnsupportedAlgorithm},
		{"too short", "sha256:abcd", ErrInvalidFormat},
		{"too long", "sha256:" + validHex + "a", ErrInvalidFormat},
		{"non hex", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdeZ", ErrInvalidFormat},
		{"uppercase hex", "sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef", ErrInvalidFormat},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.input)
			if err == nil {
				t.Fatalf("Parse(%q) = nil error, want %v", tc.input, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Parse(%q) error = %v, want %v", tc.input, err, tc.wantErr)
			}
		})
	}
}

func TestFromBytes(t *testing.T) {
	data := []byte("hello")
	sum := sha256.Sum256(data)
	want := Digest("sha256:" + hex.EncodeToString(sum[:]))
	if got := FromBytes(data); got != want {
		t.Errorf("FromBytes = %q, want %q", got, want)
	}
}

// A digest computed incrementally must equal one computed in a single pass.
func TestIncrementalMatchesSinglePass(t *testing.T) {
	data := make([]byte, 1<<16)
	for i := range data {
		data[i] = byte(i * 7)
	}
	h := New()
	for off := 0; off < len(data); off += 4096 {
		h.Write(data[off : off+4096])
	}
	inc := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if inc != FromBytes(data).String() {
		t.Errorf("incremental = %q, want %q", inc, FromBytes(data))
	}
}
