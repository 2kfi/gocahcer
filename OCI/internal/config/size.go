package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Size is a byte count that can also be written in human-readable form.
//
// This exists because `max_size: 200GB` is what an operator writes, and
// "214748364800" is what they would otherwise have to be told to write. YAML
// unmarshals a bare string into a string field, not an integer, so a plain
// int64 with a comment does not work; the type has to do the parsing.
type Size int64

// sizeUnits are tried longest-suffix-first, because "GiB" and "GB" are distinct
// and "MB" must not be matched as "B".
var sizeUnits = []struct {
	suffix     string
	multiplier int64
}{
	{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30}, {"TIB", 1 << 40},
	{"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000}, {"TB", 1000 * 1000 * 1000 * 1000},
	{"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"T", 1 << 40},
	{"B", 1},
}

// ParseSize converts a size string to bytes.
//
// Accepted: a plain byte count, or a number with a unit suffix. Suffixes with
// an "i" are powers of 1024; without, powers of 1000. A bare unit letter is
// treated as binary, matching what disk tools usually assume.
func ParseSize(v string) (int64, error) {
	s := strings.TrimSpace(v)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}

	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("size must not be negative")
		}
		return n, nil
	}

	upper := strings.ToUpper(s)
	for _, u := range sizeUnits {
		if !strings.HasSuffix(upper, u.suffix) {
			continue
		}
		num := strings.TrimSpace(strings.TrimSuffix(upper, u.suffix))
		f, err := strconv.ParseFloat(num, 64)
		if err != nil {
			continue
		}
		if f < 0 {
			return 0, fmt.Errorf("size must not be negative")
		}
		return int64(f * float64(u.multiplier)), nil
	}
	return 0, fmt.Errorf("%q is not a size (try 200GB, 512MiB, or a byte count)", v)
}

// String renders the size in bytes, which is what the on-disk representation
// and metrics use.
func (s Size) String() string { return strconv.FormatInt(int64(s), 10) }

// UnmarshalYAML accepts both a number and a human-readable string.
func (s *Size) UnmarshalYAML(unmarshal func(any) error) error {
	var raw any
	if err := unmarshal(&raw); err != nil {
		return err
	}
	return s.fromAny(raw)
}

// UnmarshalJSON accepts both a number and a string, so the same configuration
// can be supplied as JSON.
func (s *Size) UnmarshalJSON(data []byte) error {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	return s.fromAny(raw)
}

// MarshalJSON writes a plain byte count, which is what a machine consumer wants.
func (s Size) MarshalJSON() ([]byte, error) { return json.Marshal(int64(s)) }

func (s *Size) fromAny(raw any) error {
	// A negative size is meaningless and, worse, would read as a limit that is
	// always exceeded, causing eviction pressure on every single pass.
	if isNumeric(raw) {
		n := asInt64(raw)
		if n < 0 {
			return fmt.Errorf("size must not be negative")
		}
		*s = Size(n)
		return nil
	}

	switch v := raw.(type) {
	case nil:
		*s = 0
		return nil
	case string:
		n, err := ParseSize(v)
		if err != nil {
			return err
		}
		*s = Size(n)
		return nil
	default:
		return fmt.Errorf("cannot interpret %T as a size", raw)
	}
}

// asInt64 extracts a byte count from a decoded number.
func asInt64(raw any) int64 {
	switch v := raw.(type) {
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case uint:
		return int64(v)
	case uint32:
		return int64(v)
	case uint64:
		return int64(v)
	case float32:
		return int64(v)
	case float64:
		return int64(v)
	}
	return 0
}

// isNumeric reports whether raw is a decoded number rather than a string.
func isNumeric(raw any) bool {
	switch raw.(type) {
	case int, int32, int64, uint, uint32, uint64, float32, float64:
		return true
	}
	return false
}
