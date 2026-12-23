// Package upgrade replaces the running recollect binary with a published
// release after checksum verification and an atomic swap.
package upgrade

import (
	"fmt"
	"strconv"
	"strings"
)

// Version is a SemVer 2.0.0 release version.
type Version struct {
	Major uint64
	Minor uint64
	Patch uint64
	Pre   []string
	Build []string
}

// ParseTag parses a release tag such as v0.5.0, an optional leading v, and
// rejects anything outside the SemVer 2.0.0 grammar. Build metadata does not
// affect precedence but is preserved in the normalized tag.
func ParseTag(text string) (Version, error) {
	rest := strings.TrimPrefix(text, "v")
	if rest == "" {
		return Version{}, fmt.Errorf("invalid version %q", text)
	}
	core := rest
	var pre, build string
	if i := strings.IndexByte(core, '+'); i >= 0 {
		build = core[i+1:]
		core = core[:i]
		if err := validateIdentifiers(build, false); err != nil {
			return Version{}, fmt.Errorf("invalid version %q: %w", text, err)
		}
	}
	if i := strings.IndexByte(core, '-'); i >= 0 {
		pre = core[i+1:]
		core = core[:i]
		if err := validateIdentifiers(pre, true); err != nil {
			return Version{}, fmt.Errorf("invalid version %q: %w", text, err)
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("invalid version %q: want major.minor.patch", text)
	}
	numbers := make([]uint64, 3)
	for i, part := range parts {
		number, err := parseNumericIdentifier(part)
		if err != nil {
			return Version{}, fmt.Errorf("invalid version %q: %w", text, err)
		}
		numbers[i] = number
	}
	return Version{
		Major: numbers[0],
		Minor: numbers[1],
		Patch: numbers[2],
		Pre:   splitIdentifiers(pre),
		Build: splitIdentifiers(build),
	}, nil
}

func splitIdentifiers(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ".")
}

func parseNumericIdentifier(value string) (uint64, error) {
	if value == "" {
		return 0, fmt.Errorf("empty numeric identifier")
	}
	if len(value) > 1 && value[0] == '0' {
		return 0, fmt.Errorf("numeric identifier %q has a leading zero", value)
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, fmt.Errorf("numeric identifier %q is not a number", value)
		}
	}
	number, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("numeric identifier %q is out of range", value)
	}
	return number, nil
}

func validateIdentifiers(value string, prerelease bool) error {
	if value == "" {
		return fmt.Errorf("empty identifier")
	}
	for _, identifier := range strings.Split(value, ".") {
		if identifier == "" {
			return fmt.Errorf("empty identifier")
		}
		numeric := true
		for i := 0; i < len(identifier); i++ {
			c := identifier[i]
			if !isIdentifierByte(c) {
				return fmt.Errorf("identifier %q has an invalid character", identifier)
			}
			if c < '0' || c > '9' {
				numeric = false
			}
		}
		if prerelease && numeric && len(identifier) > 1 && identifier[0] == '0' {
			return fmt.Errorf("numeric identifier %q has a leading zero", identifier)
		}
	}
	return nil
}

func isIdentifierByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-'
}

func isNumericIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// String returns the normalized release tag with a leading v.
func (v Version) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "v%d.%d.%d", v.Major, v.Minor, v.Patch)
	if len(v.Pre) > 0 {
		b.WriteByte('-')
		b.WriteString(strings.Join(v.Pre, "."))
	}
	if len(v.Build) > 0 {
		b.WriteByte('+')
		b.WriteString(strings.Join(v.Build, "."))
	}
	return b.String()
}

// FileVersion returns the tag without its leading v, matching release asset
// names.
func (v Version) FileVersion() string {
	return strings.TrimPrefix(v.String(), "v")
}

// Compare returns -1, 0, or 1 when a sorts before, equal to, or after b by
// SemVer precedence. Build metadata is ignored.
func Compare(a, b Version) int {
	if c := compareUint(a.Major, b.Major); c != 0 {
		return c
	}
	if c := compareUint(a.Minor, b.Minor); c != 0 {
		return c
	}
	if c := compareUint(a.Patch, b.Patch); c != 0 {
		return c
	}
	return comparePrerelease(a.Pre, b.Pre)
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func comparePrerelease(a, b []string) int {
	switch {
	case len(a) == 0 && len(b) == 0:
		return 0
	case len(a) == 0:
		return 1
	case len(b) == 0:
		return -1
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := compareIdentifier(a[i], b[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

func compareIdentifier(a, b string) int {
	aNumeric := isNumericIdentifier(a)
	bNumeric := isNumericIdentifier(b)
	switch {
	case aNumeric && bNumeric:
		if len(a) != len(b) {
			return compareUint(uint64(len(a)), uint64(len(b)))
		}
		return strings.Compare(a, b)
	case aNumeric:
		return -1
	case bNumeric:
		return 1
	}
	return strings.Compare(a, b)
}
