package store

import (
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidName is returned for a repository or tag name that violates the
// OCI distribution spec grammar.
var ErrInvalidName = errors.New("invalid name")

// repository grammar, from the OCI distribution spec:
//
//	component    := [a-z0-9]+(([._]|__|[-]+)[a-z0-9]+)*
//	repository   := component(/component)*
//	tag          := [a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}
//
// Because every character allowed in a name is also a safe filename
// character, and because no name can begin with a dot, we can use nested
// directories directly. That keeps the on-disk store readable and removes any
// possibility of a path escaping the store root via "..".

const maxTagLength = 128

// ValidateRepository reports whether name is a legal repository name.
func ValidateRepository(name string) error {
	if name == "" {
		return fmt.Errorf("%w: repository name is empty", ErrInvalidName)
	}
	if len(name) > 255 {
		return fmt.Errorf("%w: repository name %q exceeds 255 characters", ErrInvalidName, name)
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return fmt.Errorf("%w: repository name %q has a leading or trailing slash", ErrInvalidName, name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" {
			return fmt.Errorf("%w: repository name %q has an empty path component", ErrInvalidName, name)
		}
		if err := validateComponent(part); err != nil {
			return fmt.Errorf("%w: %q: %w", ErrInvalidName, name, err)
		}
	}
	return nil
}

// ValidateTag reports whether tag is a legal tag.
func ValidateTag(tag string) error {
	if tag == "" {
		return fmt.Errorf("%w: tag is empty", ErrInvalidName)
	}
	if len(tag) > maxTagLength {
		return fmt.Errorf("%w: tag %q exceeds %d characters", ErrInvalidName, tag, maxTagLength)
	}
	if !isAlphaNumeric(tag[0]) && tag[0] != '_' {
		return fmt.Errorf("%w: tag %q must begin with an alphanumeric character or underscore", ErrInvalidName, tag)
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if !isAlphaNumeric(c) && c != '_' && c != '.' && c != '-' {
			return fmt.Errorf("%w: tag %q contains illegal character %q", ErrInvalidName, tag, c)
		}
	}
	return nil
}

// validateComponent checks a single path component of a repository name.
//
// Repository components are lowercase-only, unlike tags. That matters here
// beyond spec compliance: accepting "Ubuntu" and "ubuntu" as distinct names
// would give one image two spellings and, on a case-insensitive filesystem,
// two names for one directory.
func validateComponent(c string) error {
	if !isLowerAlphanumeric(c[0]) {
		return fmt.Errorf("component %q must begin with a lowercase alphanumeric character", c)
	}
	for i := 0; i < len(c); i++ {
		if !isLowerAlphanumeric(c[i]) && c[i] != '.' && c[i] != '_' && c[i] != '-' {
			return fmt.Errorf("component %q contains illegal character %q", c, c[i])
		}
	}
	return nil
}

func isLowerAlphanumeric(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// isAlphaNumeric covers the wider charset permitted in tags.
func isAlphaNumeric(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// digestPath splits a digest into its storage directory and filename.
//
//	sha256:abcdef...  ->  ab/abcdef...
//
// The two-character fan-out keeps any single directory from accumulating
// millions of entries, which degrades lookups badly on ext4 and btrfs.
func digestPath(d string) (dir, file string) {
	hex := d
	if i := strings.IndexByte(d, ':'); i >= 0 {
		hex = d[i+1:]
	}
	if len(hex) < 2 {
		return "_", d
	}
	return hex[:2], hex
}
