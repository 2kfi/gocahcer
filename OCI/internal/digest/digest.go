// Package digest implements OCI content-addressable digests.
package digest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strings"
)

// Algorithm is the only digest algorithm the OCI spec currently defines.
const Algorithm = "sha256"

// DigestSeparator separates the algorithm from the hex portion.
const DigestSeparator = ":"

// encodedLength is the number of hex characters in a sha256 digest.
const encodedLength = 64

// ErrInvalidFormat is returned for a string that is not a well-formed digest.
var ErrInvalidFormat = errors.New("invalid digest format")

// ErrUnsupportedAlgorithm is returned for a well-formed digest naming an
// algorithm we cannot verify.
var ErrUnsupportedAlgorithm = errors.New("unsupported digest algorithm")

// Digest is an algorithm-qualified content identifier, e.g. "sha256:abc...".
// The zero value is not a valid digest.
type Digest string

// Parse validates s and returns it as a Digest.
func Parse(s string) (Digest, error) {
	alg, hex, found := strings.Cut(s, DigestSeparator)
	if !found {
		return "", fmt.Errorf("%w: missing %q separator", ErrInvalidFormat, DigestSeparator)
	}
	if alg != Algorithm {
		return "", fmt.Errorf("%w: %q (only %q is supported)", ErrUnsupportedAlgorithm, alg, Algorithm)
	}
	if len(hex) != encodedLength {
		return "", fmt.Errorf("%w: %q is %d hex chars, want %d", ErrInvalidFormat, hex, len(hex), encodedLength)
	}
	if !isHex(hex) {
		return "", fmt.Errorf("%w: %q contains non-hex characters", ErrInvalidFormat, hex)
	}
	return Digest(s), nil
}

// FromBytes computes the digest of data.
func FromBytes(data []byte) Digest {
	sum := sha256.Sum256(data)
	return Digest(Algorithm + DigestSeparator + hex.EncodeToString(sum[:]))
}

// New returns a fresh hash for incremental digest computation.
func New() hash.Hash { return sha256.New() }

// Algorithm returns the algorithm portion of the digest.
func (d Digest) Algorithm() string {
	alg, _, _ := strings.Cut(string(d), DigestSeparator)
	return alg
}

// Hex returns the hex portion of the digest, without the algorithm prefix.
func (d Digest) Hex() string {
	_, h, _ := strings.Cut(string(d), DigestSeparator)
	return h
}

func (d Digest) String() string { return string(d) }

// Validate reports whether d is a well-formed, supported digest.
func (d Digest) Validate() error {
	_, err := Parse(string(d))
	return err
}

// isHex reports whether s consists entirely of lowercase hex characters.
// Lowercase only: it is the canonical encoding and accepting uppercase would
// create two spellings of one object.
func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(s) > 0
}
