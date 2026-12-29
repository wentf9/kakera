package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
)

type StorageMapping struct{ VirtualPrefix, LocalDir string }

type openListDir struct {
	dir       string
	localRoot string
}

func parseBridgeLocalDir(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: directory path must not be empty", ErrInvalidFlag)
	}
	leadTrimmed := strings.TrimLeft(raw, " \t")
	dPOSIX, posixErr := pathalg.ParseLocalDirFor(leadTrimmed, pathalg.LocalPathFlavorPOSIX)
	if posixErr == nil {
		return dPOSIX.Raw(), nil
	}
	dWin, winErr := pathalg.ParseLocalDirFor(leadTrimmed, pathalg.LocalPathFlavorWindows)
	if winErr == nil {
		return strings.ReplaceAll(dWin.Raw(), `\`, "/"), nil
	}
	return "", fmt.Errorf("%w: %w", ErrInvalidFlag, errors.Join(posixErr, winErr))
}

func parseBridgeLocalDirCSV(flagName, raw string) ([]string, error) {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		p, err := parseBridgeLocalDir(part)
		if err != nil {
			return nil, fmt.Errorf("%w: %s entry %q must be an absolute directory path", ErrInvalidFlag, flagName, redactFlagError(strings.TrimSpace(part)))
		}
		out = append(out, p)
	}
	return out, nil
}

func parseBridgeVirtualPrefix(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: virtual prefix must not be empty", ErrInvalidFlag)
	}
	d, err := pathalg.ParseLocalDirFor(strings.TrimLeft(raw, " \t"), pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidFlag, err)
	}
	return d.Raw(), nil
}

func parseTransferText(text string) []string {
	if idx := strings.LastIndex(text, " to ["); idx >= 0 {
		if paths, ok := parseBracketTransferDest(text[idx+len(" to ["):]); ok {
			return paths
		}
	}
	if idx := strings.LastIndex(text, " to "); idx >= 0 {
		if p := cleanVirtualPath(text[idx+len(" to "):]); p != "" {
			return []string{p}
		}
	}
	return nil
}

func parseBracketTransferDest(body string) ([]string, bool) {
	if sep := strings.Index(body, "]("); sep >= 0 && strings.HasSuffix(body, ")") {
		p := cleanVirtualPath(body[:sep])
		if p == "" {
			return nil, false
		}
		sub := body[sep+2 : len(body)-1]
		if strings.IndexByte(sub, 0) >= 0 {
			return nil, false
		}
		joined := path.Join(p, path.Clean("/"+sub))
		if joined == p {
			return []string{p}, true
		}
		return []string{p, joined}, true
	}
	if strings.HasSuffix(body, "]") {
		if p := cleanVirtualPath(body[:len(body)-1]); p != "" {
			return []string{p}, true
		}
	}
	return nil, false
}

func mapVirtualPath(vpath string, mappings []StorageMapping) (string, string, bool) {
	vp := cleanVirtualPath(vpath)
	if vp == "" {
		return "", "", false
	}
	for _, m := range mappings {
		if vp == m.VirtualPrefix {
			return m.LocalDir, m.LocalDir, true
		}
		if tail, ok := strings.CutPrefix(vp, strings.TrimSuffix(m.VirtualPrefix, "/")+"/"); ok {
			return joinSlashDir(m.LocalDir, tail), m.LocalDir, true
		}
	}
	return "", "", false
}

func openListCandidates(ol openListDir, relDir, firstRel, firstTop string, hasSlash bool) []string {
	raw := []string{ol.dir}
	for _, suf := range []string{"/" + relDir, "/" + firstRel} {
		if suf != "/." {
			if t, ok := cutCandidateSuffix(ol.dir, suf); ok {
				raw = append(raw, t)
			}
		}
	}
	if hasSlash {
		if t, ok := cutCandidateSuffix(ol.dir, "/"+firstTop); ok {
			raw = append(raw, t)
		}
	}
	roots := []string{ol.localRoot}
	out := make([]string, 0, len(raw))
	for _, c := range raw {
		if withinPrefixes(c, roots) && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func cutCandidateSuffix(base, suf string) (string, bool) {
	t, ok := strings.CutSuffix(base, suf)
	if !ok {
		return "", false
	}
	if t == "" && strings.HasPrefix(base, "/") {
		return "/", true
	}
	if len(t) == 2 && isASCIIAlphaByte(t[0]) && t[1] == ':' {
		return t + "/", true
	}
	return t, t != ""
}

func extractSelectedFiles(tk TaskDTO) []TaskFileDTO {
	dir, flavor := cleanLocalDir(tk.Dir)
	if dir == "" {
		return nil
	}
	prefix := strings.TrimSuffix(dir, "/") + "/"
	var out []TaskFileDTO
	for _, f := range tk.Files {
		if !f.Selected {
			continue
		}
		rel, err := extractSelectedFileRelPath(f.Path, prefix, flavor)
		if f.Length < 0 || err != nil {
			return nil
		}
		f.Path = rel
		out = append(out, f)
	}
	return out
}

func extractSelectedFileRelPath(rawPath, dirPrefix string, flavor pathalg.LocalPathFlavor) (string, error) {
	if rawPath == "" {
		return "", pathalg.ErrEmptyPath
	}
	switch flavor {
	case pathalg.LocalPathFlavorPOSIX:
		return extractPOSIXSelectedRelPath(rawPath, dirPrefix)
	case pathalg.LocalPathFlavorWindows:
		return extractWindowsSelectedRelPath(rawPath, dirPrefix)
	default:
		return "", pathalg.ErrInvalidFlavor
	}
}

func extractPOSIXSelectedRelPath(rawPath, dirPrefix string) (string, error) {
	if strings.HasPrefix(rawPath, "/") {
		if strings.HasSuffix(rawPath, "/") {
			return "", pathalg.ErrPathTraversal
		}
		d, err := pathalg.ParseLocalDirFor(rawPath, pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			return "", err
		}
		rel, ok := strings.CutPrefix(d.Raw(), dirPrefix)
		if !ok {
			return "", pathalg.ErrInvalidDir
		}
		return validateSelectedRelPath(rel, pathalg.LocalPathFlavorPOSIX)
	}
	if isAbsoluteSlashPath(rawPath) {
		return "", pathalg.ErrInvalidDir
	}
	return validateSelectedRelPath(rawPath, pathalg.LocalPathFlavorPOSIX)
}

func extractWindowsSelectedRelPath(rawPath, dirPrefix string) (string, error) {
	if isWindowsDrivePath(rawPath) {
		if strings.HasSuffix(rawPath, "/") || strings.HasSuffix(rawPath, `\`) {
			return "", pathalg.ErrPathTraversal
		}
		d, err := pathalg.ParseLocalDirFor(rawPath, pathalg.LocalPathFlavorWindows)
		if err != nil {
			return "", err
		}
		cf := strings.ReplaceAll(d.Raw(), `\`, "/")
		rel, ok := strings.CutPrefix(cf, dirPrefix)
		if !ok {
			return "", pathalg.ErrInvalidDir
		}
		return validateSelectedRelPath(rel, pathalg.LocalPathFlavorWindows)
	}
	if strings.HasPrefix(rawPath, "/") || strings.HasPrefix(rawPath, `\`) || isAbsoluteSlashPath(rawPath) {
		return "", pathalg.ErrInvalidDir
	}
	return validateSelectedRelPath(rawPath, pathalg.LocalPathFlavorWindows)
}

func validateSelectedRelPath(rel string, flavor pathalg.LocalPathFlavor) (string, error) {
	dest, err := pathalg.ParseLocalRootedDestFor(rel, flavor)
	if err != nil {
		return "", err
	}
	if !fs.ValidPath(dest.SlashPath()) || dest.SlashPath() == "." {
		return "", pathalg.ErrPathTraversal
	}
	return dest.SlashPath(), nil
}

func isBridgeEligibleTask(tk TaskDTO, tempPrefixes []string) bool {
	return (tk.State == "seeding" || (tk.State == "error" && tk.ErrorKind == "not_found")) &&
		withinPrefixes(tk.Dir, tempPrefixes)
}

func withinPrefixes(dir string, prefixes []string) bool {
	cd := cleanSlash(dir)
	for _, p := range prefixes {
		if cd != "" && p != "" && (cd == p || strings.HasPrefix(cd, strings.TrimSuffix(p, "/")+"/")) {
			return true
		}
	}
	return false
}

func joinSlashDir(base, rel string) string {
	if rel == "" || rel == "." {
		return base
	}
	return path.Join(base, rel)
}

func cleanVirtualPath(raw string) string {
	if !strings.HasPrefix(raw, "/") || strings.IndexByte(raw, 0) >= 0 {
		return ""
	}
	return path.Clean(raw)
}

func cleanLocalDir(raw string) (string, pathalg.LocalPathFlavor) {
	if raw == "" {
		return "", pathalg.LocalPathFlavorInvalid
	}
	if strings.HasPrefix(raw, "/") {
		d, err := pathalg.ParseLocalDirFor(raw, pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			return "", pathalg.LocalPathFlavorInvalid
		}
		return d.Raw(), pathalg.LocalPathFlavorPOSIX
	}
	if isWindowsDrivePath(raw) {
		d, err := pathalg.ParseLocalDirFor(raw, pathalg.LocalPathFlavorWindows)
		if err != nil {
			return "", pathalg.LocalPathFlavorInvalid
		}
		return strings.ReplaceAll(d.Raw(), `\`, "/"), pathalg.LocalPathFlavorWindows
	}
	return "", pathalg.LocalPathFlavorInvalid
}

func cleanSlash(raw string) string {
	dir, _ := cleanLocalDir(raw)
	return dir
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 3 && isASCIIAlphaByte(p[0]) && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

func isAbsoluteSlashPath(p string) bool {
	return strings.HasPrefix(p, "/") || (len(p) >= 3 && isASCIIAlphaByte(p[0]) && p[1] == ':' && p[2] == '/')
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isNotExistOrNonDirFSErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not a directory") ||
		strings.Contains(msg, "escapes from parent") ||
		strings.Contains(msg, "directory name is invalid")
}
