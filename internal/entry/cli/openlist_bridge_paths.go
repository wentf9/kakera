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
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: directory path must not be empty", ErrInvalidFlag)
	}
	dPOSIX, posixErr := pathalg.ParseLocalDirFor(trimmed, pathalg.LocalPathFlavorPOSIX)
	if posixErr == nil {
		return dPOSIX.Raw(), nil
	}
	dWin, winErr := pathalg.ParseLocalDirFor(trimmed, pathalg.LocalPathFlavorWindows)
	if winErr == nil {
		return strings.ReplaceAll(dWin.Raw(), `\`, "/"), nil
	}
	return "", fmt.Errorf("%w: %w", ErrInvalidFlag, errors.Join(posixErr, winErr))
}

func parseBridgeLocalDirCSV(flagName, raw string) ([]string, error) {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		p, err := parseBridgeLocalDir(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%w: %s entry %q must be an absolute directory path", ErrInvalidFlag, flagName, redactFlagError(trimmed))
		}
		out = append(out, p)
	}
	return out, nil
}

func parseBridgeVirtualPrefix(raw string) (string, error) {
	d, err := pathalg.ParseLocalDirFor(strings.TrimSpace(raw), pathalg.LocalPathFlavorPOSIX)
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
		if p := cleanSlash(text[idx+len(" to "):]); p != "" {
			return []string{p}
		}
	}
	return nil
}

func parseBracketTransferDest(body string) ([]string, bool) {
	if sep := strings.Index(body, "]("); sep >= 0 && strings.HasSuffix(body, ")") {
		p := cleanSlash(body[:sep])
		if p == "" {
			return nil, false
		}
		sub := strings.TrimSpace(strings.ReplaceAll(body[sep+2:len(body)-1], `\`, "/"))
		joined := path.Join(p, path.Clean("/"+sub))
		if joined == p {
			return []string{p}, true
		}
		return []string{p, joined}, true
	}
	if strings.HasSuffix(body, "]") {
		if p := cleanSlash(body[:len(body)-1]); p != "" {
			return []string{p}, true
		}
	}
	return nil, false
}

func mapVirtualPath(vpath string, mappings []StorageMapping) (string, string, bool) {
	vp := cleanSlash(vpath)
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
	dir := cleanSlash(tk.Dir)
	var out []TaskFileDTO
	for _, f := range tk.Files {
		if !f.Selected {
			continue
		}
		cf := cleanSlash(f.Path)
		rel, ok := strings.CutPrefix(cf, strings.TrimSuffix(dir, "/")+"/")
		if !ok && !isAbsoluteSlashPath(cf) {
			rel, ok = cf, cf != ""
		}
		if dir == "" || f.Length < 0 || !ok || !fs.ValidPath(rel) || rel == "." {
			return nil
		}
		f.Path = rel
		out = append(out, f)
	}
	return out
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

func cleanSlash(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if len(cleaned) == 2 && isASCIIAlphaByte(cleaned[0]) && cleaned[1] == ':' && strings.HasPrefix(s, cleaned+"/") {
		return strings.ToUpper(cleaned[:1]) + ":/"
	}
	if len(cleaned) >= 3 && isASCIIAlphaByte(cleaned[0]) && cleaned[1] == ':' && cleaned[2] == '/' {
		return strings.ToUpper(cleaned[:1]) + cleaned[1:]
	}
	return cleaned
}

func isAbsoluteSlashPath(p string) bool {
	return strings.HasPrefix(p, "/") || (len(p) >= 2 && isASCIIAlphaByte(p[0]) && p[1] == ':')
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
