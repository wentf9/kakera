package pathalg

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

//kakera:opaque
//kakera:failclosed
type LocalRootedDest struct {
	flavor    LocalPathFlavor
	slashPath string
}

func ParseLocalRootedDestFor(raw string, flavor LocalPathFlavor) (LocalRootedDest, error) {
	if !flavor.IsValid() {
		return LocalRootedDest{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
	if raw == "" {
		return LocalRootedDest{}, fmt.Errorf("%w: empty rooted destination", ErrEmptyPath)
	}
	if !utf8.ValidString(raw) {
		return LocalRootedDest{}, fmt.Errorf("%w: rooted destination is not valid UTF-8", ErrInvalidUTF8)
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return LocalRootedDest{}, fmt.Errorf("%w: rooted destination contains NUL byte", ErrContainsNUL)
	}
	switch flavor {
	case LocalPathFlavorPOSIX:
		return parsePOSIXRootedDest(raw)
	case LocalPathFlavorWindows:
		return parseWindowsRootedDest(raw)
	default:
		return LocalRootedDest{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
}

func parsePOSIXRootedDest(raw string) (LocalRootedDest, error) {
	if raw[0] == '/' || raw[len(raw)-1] == '/' {
		return LocalRootedDest{}, fmt.Errorf("%w: leading or trailing '/' is forbidden", ErrPathTraversal)
	}
	parts := strings.Split(raw, "/")
	for _, seg := range parts {
		if seg == "" {
			return LocalRootedDest{}, fmt.Errorf("%w: empty path segment", ErrPathTraversal)
		}
		if err := ValidateLocalComponentFor(seg, LocalPathFlavorPOSIX); err != nil {
			return LocalRootedDest{}, err
		}
	}
	return LocalRootedDest{
		flavor:    LocalPathFlavorPOSIX,
		slashPath: raw,
	}, nil
}

func parseWindowsRootedDest(raw string) (LocalRootedDest, error) {
	first, last := raw[0], raw[len(raw)-1]
	if first == '/' || first == '\\' || last == '/' || last == '\\' {
		return LocalRootedDest{}, fmt.Errorf("%w: leading or trailing path separator is forbidden", ErrPathTraversal)
	}
	parts := splitWindowsRelativeSegments(raw)
	for _, seg := range parts {
		if seg == "" {
			return LocalRootedDest{}, fmt.Errorf("%w: empty path segment", ErrPathTraversal)
		}
		if err := ValidateLocalComponentFor(seg, LocalPathFlavorWindows); err != nil {
			return LocalRootedDest{}, err
		}
	}
	return LocalRootedDest{
		flavor:    LocalPathFlavorWindows,
		slashPath: strings.Join(parts, "/"),
	}, nil
}

func splitWindowsRelativeSegments(raw string) []string {
	var parts []string
	start := 0
	for i := range len(raw) {
		if raw[i] == '/' || raw[i] == '\\' {
			parts = append(parts, raw[start:i])
			start = i + 1
		}
	}
	parts = append(parts, raw[start:])
	return parts
}

func LocalRootedDestFromComponentsFor(flavor LocalPathFlavor, parts ...string) (LocalRootedDest, error) {
	if !flavor.IsValid() {
		return LocalRootedDest{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
	if len(parts) == 0 {
		return LocalRootedDest{}, fmt.Errorf("%w: at least one component is required", ErrEmptyPath)
	}
	for _, seg := range parts {
		if err := ValidateLocalComponentFor(seg, flavor); err != nil {
			return LocalRootedDest{}, err
		}
	}
	return LocalRootedDest{
		flavor:    flavor,
		slashPath: strings.Join(parts, "/"),
	}, nil
}

func (d LocalRootedDest) IsValid() bool {
	return d.flavor.IsValid() && d.slashPath != ""
}

func (d LocalRootedDest) Flavor() LocalPathFlavor {
	return d.flavor
}

func (d LocalRootedDest) SlashPath() string {
	if !d.IsValid() {
		return ""
	}
	return d.slashPath
}

func (d LocalRootedDest) String() string {
	return d.SlashPath()
}

func (d LocalRootedDest) Segments() []string {
	if !d.IsValid() {
		return nil
	}
	return strings.Split(d.slashPath, "/")
}

func (d LocalRootedDest) Base() string {
	if !d.IsValid() {
		return ""
	}
	idx := strings.LastIndexByte(d.slashPath, '/')
	if idx < 0 {
		return d.slashPath
	}
	return d.slashPath[idx+1:]
}

func (d LocalRootedDest) DirSegments() []string {
	if !d.IsValid() {
		return nil
	}
	idx := strings.LastIndexByte(d.slashPath, '/')
	if idx < 0 {
		return nil
	}
	return strings.Split(d.slashPath[:idx], "/")
}

func (d LocalRootedDest) WithSuffix(suffix string) (LocalRootedDest, error) {
	if !d.flavor.IsValid() {
		return LocalRootedDest{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, d.flavor)
	}
	if d.slashPath == "" {
		return LocalRootedDest{}, fmt.Errorf("%w: invalid rooted destination", ErrEmptyPath)
	}
	if suffix == "" {
		return LocalRootedDest{}, fmt.Errorf("%w: suffix must not be empty", ErrInvalidSuffix)
	}
	newBase := d.Base() + suffix
	if err := ValidateLocalComponentFor(newBase, d.flavor); err != nil {
		return LocalRootedDest{}, fmt.Errorf("%w: %w", ErrInvalidSuffix, err)
	}
	return d.replaceBaseUnchecked(newBase), nil
}

func (d LocalRootedDest) WithBase(newBase string) (LocalRootedDest, error) {
	if !d.flavor.IsValid() {
		return LocalRootedDest{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, d.flavor)
	}
	if d.slashPath == "" {
		return LocalRootedDest{}, fmt.Errorf("%w: invalid rooted destination", ErrEmptyPath)
	}
	if err := ValidateLocalComponentFor(newBase, d.flavor); err != nil {
		return LocalRootedDest{}, err
	}
	return d.replaceBaseUnchecked(newBase), nil
}

func (d LocalRootedDest) replaceBaseUnchecked(newBase string) LocalRootedDest {
	idx := strings.LastIndexByte(d.slashPath, '/')
	if idx < 0 {
		return LocalRootedDest{flavor: d.flavor, slashPath: newBase}
	}
	return LocalRootedDest{
		flavor:    d.flavor,
		slashPath: d.slashPath[:idx+1] + newBase,
	}
}

func (d LocalRootedDest) Equal(other LocalRootedDest) bool {
	return d.IsValid() && other.IsValid() && d.flavor == other.flavor && d.slashPath == other.slashPath
}
