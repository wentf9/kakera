package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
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

func parseBridgeLocalDirList(flagName string, rawValues []string) ([]string, error) {
	var out []string
	for _, raw := range rawValues {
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

func openListCandidateSuffixes(selected []TaskFileDTO) []string {
	seen := make(map[string]struct{}, len(selected)*2)
	out := make([]string, 0, len(selected)*2)
	for _, sf := range selected {
		for p := sf.Path; p != "" && p != "." && p != "/"; p = path.Dir(p) {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

func openListCandidates(ol openListDir, suffixes []string) []string {
	dir, flavor := cleanLocalDir(ol.dir)
	if dir == "" {
		return nil
	}
	raw := make([]string, 0, 1+len(suffixes))
	raw = append(raw, dir)
	for _, suf := range suffixes {
		if t, ok := cutCandidateSuffix(dir, flavor, suf); ok {
			raw = append(raw, t)
		}
	}
	roots := []string{ol.localRoot}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, c := range raw {
		if !withinPrefixes(c, roots) {
			continue
		}
		key := localDirKey(c)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}

func cutCandidateSuffix(base string, flavor pathalg.LocalPathFlavor, relSuffix string) (string, bool) {
	if relSuffix == "" || relSuffix == "." {
		return "", false
	}
	if flavor == pathalg.LocalPathFlavorWindows {
		return cutWindowsCandidateSuffix(base, relSuffix)
	}
	t, ok := strings.CutSuffix(base, "/"+relSuffix)
	if !ok {
		return "", false
	}
	if t == "" && strings.HasPrefix(base, "/") {
		return "/", true
	}
	return t, t != ""
}

func cutWindowsCandidateSuffix(base, relSuffix string) (string, bool) {
	if len(base) < 3 {
		return "", false
	}
	rest := base[3:]
	if rest == "" {
		return "", false
	}
	baseSegs := strings.Split(rest, "/")
	sufSegs := strings.Split(relSuffix, "/")
	if len(baseSegs) < len(sufSegs) {
		return "", false
	}
	keep := len(baseSegs) - len(sufSegs)
	for i, seg := range sufSegs {
		if !samePathSegment(baseSegs[keep+i], seg, pathalg.LocalPathFlavorWindows) {
			return "", false
		}
	}
	if keep == 0 {
		return base[:3], true
	}
	return base[:3] + strings.Join(baseSegs[:keep], "/"), true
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
		rel, err := extractSelectedFileRelPath(f.Path, dir, prefix, flavor)
		if f.Length < 0 || err != nil {
			return nil
		}
		f.Path = rel
		out = append(out, f)
	}
	return out
}

func extractSelectedFileRelPath(rawPath, cleanDir, dirPrefix string, flavor pathalg.LocalPathFlavor) (string, error) {
	if rawPath == "" {
		return "", pathalg.ErrEmptyPath
	}
	switch flavor {
	case pathalg.LocalPathFlavorPOSIX:
		return extractPOSIXSelectedRelPath(rawPath, dirPrefix)
	case pathalg.LocalPathFlavorWindows:
		return extractWindowsSelectedRelPath(rawPath, cleanDir)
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

func extractWindowsSelectedRelPath(rawPath, cleanDir string) (string, error) {
	if isWindowsDrivePath(rawPath) {
		if strings.HasSuffix(rawPath, "/") || strings.HasSuffix(rawPath, `\`) {
			return "", pathalg.ErrPathTraversal
		}
		d, err := pathalg.ParseLocalDirFor(rawPath, pathalg.LocalPathFlavorWindows)
		if err != nil {
			return "", err
		}
		cf := strings.ReplaceAll(d.Raw(), `\`, "/")
		rel, ok := cutWindowsDirPrefix(cf, cleanDir)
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

func cutWindowsDirPrefix(filePath, cleanDir string) (string, bool) {
	if len(filePath) < 3 || len(cleanDir) < 3 {
		return "", false
	}
	if !samePathSegment(filePath[:3], cleanDir[:3], pathalg.LocalPathFlavorWindows) {
		return "", false
	}
	fileRest, dirRest := filePath[3:], cleanDir[3:]
	if dirRest == "" {
		return fileRest, fileRest != ""
	}
	fileSegs := strings.Split(fileRest, "/")
	dirSegs := strings.Split(dirRest, "/")
	if len(fileSegs) <= len(dirSegs) {
		return "", false
	}
	for i, seg := range dirSegs {
		if !samePathSegment(fileSegs[i], seg, pathalg.LocalPathFlavorWindows) {
			return "", false
		}
	}
	return strings.Join(fileSegs[len(dirSegs):], "/"), true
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
	cd, flavor := cleanLocalDir(dir)
	if cd == "" {
		return false
	}
	dirKey := localPathKey(cd, flavor)
	for _, p := range prefixes {
		cp, pFlavor := cleanLocalDir(p)
		if cp == "" || pFlavor != flavor {
			continue
		}
		pKey := localPathKey(cp, pFlavor)
		if dirKey == pKey || strings.HasPrefix(dirKey, strings.TrimSuffix(pKey, "/")+"/") {
			return true
		}
	}
	return false
}

func localPathKey(cleanPath string, flavor pathalg.LocalPathFlavor) string {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(cleanPath)
	}
	return cleanPath
}

func localDirKey(raw string) string {
	dir, flavor := cleanLocalDir(raw)
	if dir == "" {
		return ""
	}
	return localPathKey(dir, flavor)
}

func sameLocalDir(a, b string) bool {
	ka, kb := localDirKey(a), localDirKey(b)
	return ka != "" && ka == kb
}

func containsLocalDir(dirs []string, target string) bool {
	tk := localDirKey(target)
	if tk == "" {
		return false
	}
	for _, d := range dirs {
		if localDirKey(d) == tk {
			return true
		}
	}
	return false
}

func samePathSegment(a, b string, flavor pathalg.LocalPathFlavor) bool {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.EqualFold(a, b)
	}
	return a == b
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
