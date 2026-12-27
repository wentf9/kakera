package pathalg

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

func ValidateLocalComponentFor(name string, flavor LocalPathFlavor) error {
	if !flavor.IsValid() {
		return fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
	if err := validateUniversalComponent(name); err != nil {
		return err
	}
	switch flavor {
	case LocalPathFlavorPOSIX:
		return nil
	case LocalPathFlavorWindows:
		return validateWindowsComponent(name)
	default:
		return fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
}

// ValidatePartSuffixFor validates a temporary .part filename suffix so that appending it
// to any valid component within (MaxComponentBytes - len(suffix)) is universally valid for flavor.
func ValidatePartSuffixFor(suffix string, minHeadroom int, flavor LocalPathFlavor) error {
	if !flavor.IsValid() {
		return fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
	if minHeadroom < 1 || minHeadroom >= MaxComponentBytes {
		return fmt.Errorf("%w: invalid minHeadroom %d", ErrInvalidSuffix, minHeadroom)
	}
	if !strings.HasPrefix(suffix, ".") || len(suffix) < 2 {
		return fmt.Errorf("%w: part suffix %q must start with '.' and have at least 2 bytes", ErrInvalidSuffix, suffix)
	}
	if strings.IndexByte(suffix, 0) >= 0 {
		return fmt.Errorf("%w: %w: part suffix contains NUL byte", ErrInvalidSuffix, ErrContainsNUL)
	}
	if strings.ContainsAny(suffix, `/\`) {
		return fmt.Errorf("%w: part suffix %q must not contain path separators", ErrInvalidSuffix, suffix)
	}
	for i := range len(suffix) {
		if suffix[i] < 0x20 || suffix[i] == 0x7F {
			return fmt.Errorf("%w: part suffix %q contains control byte 0x%02x", ErrInvalidSuffix, suffix, suffix[i])
		}
	}
	maxSuffixBytes := MaxComponentBytes - minHeadroom
	if len(suffix) > maxSuffixBytes {
		return fmt.Errorf("%w: %w: part suffix length %d exceeds max %d (headroom %d)",
			ErrInvalidSuffix, ErrComponentTooLong, len(suffix), maxSuffixBytes, minHeadroom)
	}
	if err := ValidateLocalComponentFor("a"+suffix, flavor); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidSuffix, err)
	}
	return nil
}

func validateUniversalComponent(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty path component", ErrEmptyPath)
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("%w: component is not valid UTF-8", ErrInvalidUTF8)
	}
	if strings.IndexByte(name, 0) >= 0 {
		return fmt.Errorf("%w: component contains NUL byte", ErrContainsNUL)
	}
	if name == "." || name == ".." {
		return fmt.Errorf("%w: traversal segment %q is forbidden", ErrPathTraversal, name)
	}
	if strings.IndexByte(name, '/') >= 0 {
		return fmt.Errorf("%w: component contains '/'", ErrInvalidComponent)
	}
	if len(name) > MaxComponentBytes {
		return fmt.Errorf("%w: %w: %d bytes exceeds %d", ErrInvalidComponent, ErrComponentTooLong, len(name), MaxComponentBytes)
	}
	return nil
}

func validateWindowsComponent(name string) error {
	for i := range len(name) {
		b := name[i]
		if b < 0x20 {
			return fmt.Errorf("%w: Windows component contains control byte 0x%02x", ErrInvalidComponent, b)
		}
		if isWindowsForbiddenByte(b) {
			return fmt.Errorf("%w: Windows component contains forbidden character %q", ErrInvalidComponent, b)
		}
	}
	last := name[len(name)-1]
	if last == '.' || last == ' ' {
		return fmt.Errorf("%w: Windows component cannot end with %q", ErrInvalidComponent, last)
	}
	if isWindowsReservedName(name) {
		return fmt.Errorf("%w: %w: %q", ErrInvalidComponent, ErrReservedName, name)
	}
	return nil
}

func isWindowsForbiddenByte(b byte) bool {
	switch b {
	case '\\', '<', '>', ':', '"', '|', '?', '*':
		return true
	default:
		return false
	}
}

const (
	minReservedStemBytes = len("CON")
	maxReservedStemBytes = len("CONOUT$")

	_ = uint(maxReservedStemBytes - len("COM\u00b9"))
)

// isWindowsReservedName mirrors Win32 trailing-space trimming before '.' and uses ASCII-only folding instead of strings.EqualFold so Unicode Kelvin (U+212A) and long s (U+017F) never false-match.
func isWindowsReservedName(name string) bool {
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.TrimRight(stem, " ")
	if len(stem) < minReservedStemBytes || len(stem) > maxReservedStemBytes {
		return false
	}
	var buf [maxReservedStemBytes]byte
	for i := range len(stem) {
		buf[i] = toASCIIUpper(stem[i])
	}
	folded := string(buf[:len(stem)])
	switch folded {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(folded) < 4 {
		return false
	}
	prefix := folded[:3]
	if prefix != "COM" && prefix != "LPT" {
		return false
	}
	suffix := folded[3:]
	if len(suffix) == 1 && suffix[0] >= '1' && suffix[0] <= '9' {
		return true
	}
	return suffix == "\u00b9" || suffix == "\u00b2" || suffix == "\u00b3"
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func toASCIIUpper(b byte) byte {
	if b >= 'a' && b <= 'z' {
		return b - ('a' - 'A')
	}
	return b
}
