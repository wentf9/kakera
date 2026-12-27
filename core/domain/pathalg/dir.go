package pathalg

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

//kakera:opaque
//kakera:failclosed
type LocalDir struct {
	flavor LocalPathFlavor
	raw    string
}

// ParseLocalDirFor rejects "."/".." instead of collapsing them, and on Windows rejects UNC, Win32/NT device namespaces (\\?\, \\.\, \??\), and drive/root-relative paths to prevent namespace escapes.
func ParseLocalDirFor(raw string, flavor LocalPathFlavor) (LocalDir, error) {
	if !flavor.IsValid() {
		return LocalDir{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
	if raw == "" {
		return LocalDir{}, fmt.Errorf("%w: empty directory path", ErrEmptyPath)
	}
	if !utf8.ValidString(raw) {
		return LocalDir{}, fmt.Errorf("%w: directory path is not valid UTF-8", ErrInvalidUTF8)
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return LocalDir{}, fmt.Errorf("%w: directory path contains NUL byte", ErrContainsNUL)
	}
	switch flavor {
	case LocalPathFlavorPOSIX:
		return parsePOSIXLocalDir(raw)
	case LocalPathFlavorWindows:
		return parseWindowsLocalDir(raw)
	default:
		return LocalDir{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
}

func parsePOSIXLocalDir(raw string) (LocalDir, error) {
	if raw[0] != '/' {
		return LocalDir{}, fmt.Errorf("%w: POSIX directory must start with '/'", ErrNotAbsolute)
	}
	parts := strings.Split(raw[1:], "/")
	segs := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		if err := ValidateLocalComponentFor(seg, LocalPathFlavorPOSIX); err != nil {
			return LocalDir{}, err
		}
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		return LocalDir{flavor: LocalPathFlavorPOSIX, raw: "/"}, nil
	}
	return LocalDir{
		flavor: LocalPathFlavorPOSIX,
		raw:    "/" + strings.Join(segs, "/"),
	}, nil
}

func parseWindowsLocalDir(raw string) (LocalDir, error) {
	if isWindowsDeviceOrUNC(raw) {
		return LocalDir{}, fmt.Errorf("%w: Windows UNC and device namespace paths are forbidden", ErrInvalidDir)
	}
	if len(raw) < 3 || !isASCIIAlpha(raw[0]) || raw[1] != ':' || (raw[2] != '\\' && raw[2] != '/') {
		return LocalDir{}, fmt.Errorf("%w: Windows directory must be a drive-letter absolute path", ErrNotAbsolute)
	}
	drive := toASCIIUpper(raw[0])
	segs, err := splitAndValidateWindowsDirRest(raw[3:])
	if err != nil {
		return LocalDir{}, err
	}
	prefix := string([]byte{drive, ':', '\\'})
	if len(segs) == 0 {
		return LocalDir{flavor: LocalPathFlavorWindows, raw: prefix}, nil
	}
	return LocalDir{
		flavor: LocalPathFlavorWindows,
		raw:    prefix + strings.Join(segs, `\`),
	}, nil
}

func isWindowsDeviceOrUNC(raw string) bool {
	if len(raw) >= 2 && isWindowsSep(raw[0]) && isWindowsSep(raw[1]) {
		return true
	}
	return len(raw) >= 4 && isWindowsSep(raw[0]) && raw[1] == '?' && raw[2] == '?' && isWindowsSep(raw[3])
}

func isWindowsSep(b byte) bool {
	return b == '\\' || b == '/'
}

func splitAndValidateWindowsDirRest(rest string) ([]string, error) {
	var segs []string
	start := 0
	for i := range len(rest) + 1 {
		if i < len(rest) && rest[i] != '\\' && rest[i] != '/' {
			continue
		}
		if i > start {
			seg := rest[start:i]
			if err := ValidateLocalComponentFor(seg, LocalPathFlavorWindows); err != nil {
				return nil, err
			}
			segs = append(segs, seg)
		}
		start = i + 1
	}
	return segs, nil
}

func (d LocalDir) IsValid() bool {
	return d.flavor.IsValid() && d.raw != ""
}

func (d LocalDir) Flavor() LocalPathFlavor {
	return d.flavor
}

func (d LocalDir) Raw() string {
	if !d.IsValid() {
		return ""
	}
	return d.raw
}

func (d LocalDir) String() string {
	return d.Raw()
}

func (d LocalDir) Equal(other LocalDir) bool {
	return d.IsValid() && other.IsValid() && d.flavor == other.flavor && d.raw == other.raw
}

func (d LocalDir) Join(rel LocalRootedDest) (LocalDir, error) {
	if !d.flavor.IsValid() {
		return LocalDir{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, d.flavor)
	}
	if d.raw == "" {
		return LocalDir{}, fmt.Errorf("%w: invalid base directory", ErrInvalidDir)
	}
	if !rel.flavor.IsValid() {
		return LocalDir{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, rel.flavor)
	}
	if rel.slashPath == "" {
		return LocalDir{}, fmt.Errorf("%w: invalid relative path", ErrEmptyPath)
	}
	if d.flavor != rel.flavor {
		return LocalDir{}, fmt.Errorf("%w: cannot join %v directory with %v relative path", ErrInvalidFlavor, d.flavor, rel.flavor)
	}
	switch d.flavor {
	case LocalPathFlavorPOSIX:
		if d.raw == "/" {
			return ParseLocalDirFor("/"+rel.slashPath, LocalPathFlavorPOSIX)
		}
		return ParseLocalDirFor(d.raw+"/"+rel.slashPath, LocalPathFlavorPOSIX)
	case LocalPathFlavorWindows:
		winRel := strings.ReplaceAll(rel.slashPath, "/", `\`)
		if strings.HasSuffix(d.raw, `\`) {
			return ParseLocalDirFor(d.raw+winRel, LocalPathFlavorWindows)
		}
		return ParseLocalDirFor(d.raw+`\`+winRel, LocalPathFlavorWindows)
	default:
		return LocalDir{}, fmt.Errorf("%w: %v", ErrInvalidFlavor, d.flavor)
	}
}
