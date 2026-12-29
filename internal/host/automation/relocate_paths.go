package automation

import (
	"cmp"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

const maxRelocateJSONBodyDepth = 64

// ParseRelocateLocalDir validates and parses an absolute local directory path for flavor.
func ParseRelocateLocalDir(raw string, flavor pathalg.LocalPathFlavor) (pathalg.LocalDir, error) {
	var zero pathalg.LocalDir
	if strings.TrimSpace(raw) == "" || hasASCIIControlChar(raw) {
		return zero, fmt.Errorf("%w: directory path must be non-empty without control characters", ErrInvalidArgument)
	}
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		return zero, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return d, nil
}

// ParseRelocateLocalFile validates an absolute local file path (non-root, no trailing separator) for flavor.
func ParseRelocateLocalFile(raw string, flavor pathalg.LocalPathFlavor) (string, error) {
	if strings.TrimSpace(raw) == "" || hasASCIIControlChar(raw) {
		return "", fmt.Errorf("%w: file path must be non-empty without control characters", ErrInvalidArgument)
	}
	if strings.HasSuffix(raw, "/") || (flavor == pathalg.LocalPathFlavorWindows && strings.HasSuffix(raw, `\`)) {
		return "", fmt.Errorf("%w: file path must not end with path separator", ErrInvalidArgument)
	}
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	clean := relocateLocalDirSlash(d)
	if clean == "/" || (flavor == pathalg.LocalPathFlavorWindows && len(clean) == 3) {
		return "", fmt.Errorf("%w: file path must not be a filesystem root", ErrInvalidArgument)
	}
	return clean, nil
}

func relocateLocalDirSlash(d pathalg.LocalDir) string {
	if d.Flavor() == pathalg.LocalPathFlavorWindows {
		return strings.ReplaceAll(d.Raw(), `\`, "/")
	}
	return d.Raw()
}

// CleanRelocateLocalDir normalizes a POSIX or Windows absolute path to canonical slash form.
func CleanRelocateLocalDir(raw string) (string, pathalg.LocalPathFlavor) {
	if raw == "" || hasASCIIControlChar(raw) {
		return "", pathalg.LocalPathFlavorInvalid
	}
	if strings.HasPrefix(raw, "/") {
		d, err := pathalg.ParseLocalDirFor(raw, pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			return "", pathalg.LocalPathFlavorInvalid
		}
		return d.Raw(), pathalg.LocalPathFlavorPOSIX
	}
	if isRelocateWindowsDrivePath(raw) {
		d, err := pathalg.ParseLocalDirFor(raw, pathalg.LocalPathFlavorWindows)
		if err != nil {
			return "", pathalg.LocalPathFlavorInvalid
		}
		return strings.ReplaceAll(d.Raw(), `\`, "/"), pathalg.LocalPathFlavorWindows
	}
	return "", pathalg.LocalPathFlavorInvalid
}

// RelocateDirKey returns a canonical comparison key (case-folded on Windows, exact on POSIX).
func RelocateDirKey(raw string) string {
	dir, flavor := CleanRelocateLocalDir(raw)
	if dir == "" {
		return ""
	}
	return relocatePathKey(dir, flavor)
}

// SameRelocateLocalDir reports whether a and b refer to the same valid local directory.
func SameRelocateLocalDir(a, b string) bool {
	ka, kb := RelocateDirKey(a), RelocateDirKey(b)
	return ka != "" && ka == kb
}

// WithinRelocatePrefixes reports whether dir lies within at least one allowed prefix of the same flavor.
func WithinRelocatePrefixes(dir string, prefixes []string) bool {
	cd, flavor := CleanRelocateLocalDir(dir)
	if cd == "" {
		return false
	}
	dirKey := relocatePathKey(cd, flavor)
	for _, p := range prefixes {
		cp, pFlavor := CleanRelocateLocalDir(p)
		if cp == "" || pFlavor != flavor {
			continue
		}
		pKey := relocatePathKey(cp, pFlavor)
		if dirKey == pKey || strings.HasPrefix(dirKey, strings.TrimSuffix(pKey, "/")+"/") {
			return true
		}
	}
	return false
}

// CutCandidateSuffix removes a matching relative path suffix from base according to flavor rules.
func CutCandidateSuffix(base string, flavor pathalg.LocalPathFlavor, relSuffix string) (string, bool) {
	if relSuffix == "" || relSuffix == "." || strings.HasPrefix(relSuffix, "/") || strings.HasSuffix(relSuffix, "/") {
		return "", false
	}
	cleanBase, baseFlavor := CleanRelocateLocalDir(base)
	if cleanBase == "" || baseFlavor != flavor {
		return "", false
	}
	if flavor == pathalg.LocalPathFlavorWindows {
		return cutWindowsRelocateSuffix(cleanBase, relSuffix)
	}
	trimmed, ok := strings.CutSuffix(cleanBase, "/"+relSuffix)
	if !ok {
		return "", false
	}
	if trimmed == "" && strings.HasPrefix(cleanBase, "/") {
		return "/", true
	}
	return trimmed, trimmed != ""
}

func cutWindowsRelocateSuffix(base, relSuffix string) (string, bool) {
	if len(base) < 3 || base[3:] == "" {
		return "", false
	}
	baseSegs := strings.Split(base[3:], "/")
	sufSegs := strings.Split(relSuffix, "/")
	if len(baseSegs) < len(sufSegs) {
		return "", false
	}
	keep := len(baseSegs) - len(sufSegs)
	for i, seg := range sufSegs {
		if !strings.EqualFold(baseSegs[keep+i], seg) {
			return "", false
		}
	}
	if keep == 0 {
		return base[:3], true
	}
	return base[:3] + strings.Join(baseSegs[:keep], "/"), true
}

// StripFileSuffixCandidates generates candidate root directories from dir by progressively stripping
// file and parent relative suffixes, strictly confined within allowedRoots.
func StripFileSuffixCandidates(dir string, fileRelPaths []string, allowedRoots []string) []string {
	cleanDir, flavor := CleanRelocateLocalDir(dir)
	if cleanDir == "" || len(allowedRoots) == 0 {
		return nil
	}
	suffixes := collectRelocateSuffixes(fileRelPaths)
	raw := make([]string, 0, 1+len(suffixes))
	raw = append(raw, cleanDir)
	for _, suf := range suffixes {
		if stripped, ok := CutCandidateSuffix(cleanDir, flavor, suf); ok {
			raw = append(raw, stripped)
		}
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, c := range raw {
		if !WithinRelocatePrefixes(c, allowedRoots) {
			continue
		}
		key := RelocateDirKey(c)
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

func collectRelocateSuffixes(fileRelPaths []string) []string {
	seen := make(map[string]struct{}, len(fileRelPaths)*2)
	out := make([]string, 0, len(fileRelPaths)*2)
	for _, rel := range fileRelPaths {
		if !fs.ValidPath(rel) || rel == "." || strings.Contains(rel, `\`) {
			continue
		}
		for p := rel; p != "" && p != "." && p != "/"; p = path.Dir(p) {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// CompileRelocatePathMaps validates and sorts virtual-to-local path mappings longest prefix first.
func CompileRelocatePathMaps(mappings []RelocatePathMap, flavor pathalg.LocalPathFlavor) ([]RelocatePathMap, error) {
	if len(mappings) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(mappings))
	out := make([]RelocatePathMap, 0, len(mappings))
	for _, m := range mappings {
		vp, err := ParseRelocateLocalDir(m.From, pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			return nil, fmt.Errorf("path_map from: %w", err)
		}
		ld, err := ParseRelocateLocalDir(m.To, flavor)
		if err != nil {
			return nil, fmt.Errorf("path_map to: %w", err)
		}
		from := vp.Raw()
		if _, dup := seen[from]; dup {
			return nil, fmt.Errorf("%w: duplicate path_map virtual prefix %q", ErrInvalidArgument, redact.Text(from))
		}
		seen[from] = struct{}{}
		out = append(out, RelocatePathMap{From: from, To: relocateLocalDirSlash(ld)})
	}
	slices.SortFunc(out, func(a, b RelocatePathMap) int {
		if c := cmp.Compare(len(b.From), len(a.From)); c != 0 {
			return c
		}
		return cmp.Compare(a.From, b.From)
	})
	return out, nil
}

// MapRelocateVirtualPath maps a virtual POSIX path to a local directory confined under the longest matching PathMap.
func MapRelocateVirtualPath(vpath string, mappings []RelocatePathMap, flavor pathalg.LocalPathFlavor) (string, string, bool) {
	vp := cleanRelocateVirtualPath(vpath)
	if vp == "" || !flavor.IsValid() {
		return "", "", false
	}
	bestLen := -1
	var bestTo, bestTail string
	for _, m := range mappings {
		from := cleanRelocateVirtualPath(m.From)
		toClean, toFlavor := CleanRelocateLocalDir(m.To)
		if from == "" || toClean == "" || toFlavor != flavor {
			continue
		}
		tail, matched := cutVirtualPrefix(vp, from)
		if matched && len(from) > bestLen {
			bestLen, bestTo, bestTail = len(from), toClean, tail
		}
	}
	if bestLen < 0 {
		return "", "", false
	}
	cand := bestTo
	if bestTail != "" {
		cand = joinRelocateBaseSubpath(bestTo, "/"+bestTail)
	}
	candClean, candFlavor := CleanRelocateLocalDir(cand)
	if candClean == "" || candFlavor != flavor || !WithinRelocatePrefixes(candClean, []string{bestTo}) {
		return "", "", false
	}
	return candClean, bestTo, true
}

func cutVirtualPrefix(vp, prefix string) (string, bool) {
	if vp == prefix {
		return "", true
	}
	return strings.CutPrefix(vp, strings.TrimSuffix(prefix, "/")+"/")
}

func cleanRelocateVirtualPath(raw string) string {
	if !strings.HasPrefix(raw, "/") || hasASCIIControlChar(raw) {
		return ""
	}
	return path.Clean(raw)
}

func joinRelocateBaseSubpath(base, cleanSub string) string {
	if cleanSub == "" || cleanSub == "/" {
		return base
	}
	rel := strings.TrimPrefix(cleanSub, "/")
	if base == "/" {
		return "/" + rel
	}
	return strings.TrimRight(base, `/\`) + "/" + rel
}

func relocatePathKey(cleanPath string, flavor pathalg.LocalPathFlavor) string {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(cleanPath)
	}
	return cleanPath
}

func isRelocateWindowsDrivePath(p string) bool {
	return len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

// RelocateTaskVars holds safe template substitution values extracted from a Task.
type RelocateTaskVars struct {
	ID            string
	Name          string
	Dir           string
	InfoHash      string
	InfoHashUpper string
	Category      string
	Protocol      string
}

// RelocateTaskVarsFromTask builds safe template variables from a Task snapshot.
func RelocateTaskVarsFromTask(t *task.Task) RelocateTaskVars {
	if t == nil {
		return RelocateTaskVars{}
	}
	var ih, ihUpper, cat, proto string
	if h, ok := t.InfoHash.Get(); ok && h.IsValid() {
		ih = h.String()
		ihUpper = strings.ToUpper(ih)
	}
	if c, ok := t.Category.Get(); ok && c.IsValid() {
		cat = c.String()
	}
	if t.Protocol.IsValid() {
		proto = t.Protocol.String()
	}
	return RelocateTaskVars{
		ID:            t.ID.String(),
		Name:          t.Name,
		Dir:           t.TargetDir.Raw(),
		InfoHash:      ih,
		InfoHashUpper: ihUpper,
		Category:      cat,
		Protocol:      proto,
	}
}

func (v RelocateTaskVars) Lookup(key string) (string, bool) {
	switch key {
	case "task.id":
		return v.ID, true
	case "task.name":
		return v.Name, true
	case "task.dir":
		return v.Dir, true
	case "task.info_hash":
		return v.InfoHash, true
	case "task.info_hash_upper":
		return v.InfoHashUpper, true
	case "task.category":
		return v.Category, true
	case "task.protocol":
		return v.Protocol, true
	default:
		return "", false
	}
}

func hasRelocateTaskPlaceholder(tmpl string) bool {
	for rest := tmpl; len(rest) > 0; {
		start := strings.Index(rest, "{{")
		if start < 0 {
			return false
		}
		afterOpen := rest[start+2:]
		end := strings.Index(afterOpen, "}}")
		if end < 0 {
			return false
		}
		if _, ok := (RelocateTaskVars{}).Lookup(strings.TrimSpace(afterOpen[:end])); ok {
			return true
		}
		rest = afterOpen[end+2:]
	}
	return false
}

func expandRelocateTemplateWith(tmpl string, vars RelocateTaskVars, escapeVal func(string) string) string {
	if !strings.Contains(tmpl, "{{") {
		return tmpl
	}
	var b strings.Builder
	b.Grow(len(tmpl))
	for rest := tmpl; len(rest) > 0; {
		start := strings.Index(rest, "{{")
		if start < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:start])
		afterOpen := rest[start+2:]
		end := strings.Index(afterOpen, "}}")
		if end < 0 {
			b.WriteString(rest[start:])
			break
		}
		key := strings.TrimSpace(afterOpen[:end])
		if val, ok := vars.Lookup(key); ok {
			if escapeVal != nil {
				val = escapeVal(val)
			}
			b.WriteString(val)
		} else {
			b.WriteString(rest[start : start+2+end+2])
		}
		rest = afterOpen[end+2:]
	}
	return b.String()
}

// ExpandRelocateTemplate performs single-pass {{task.*}} expansion without recursive re-expansion.
func ExpandRelocateTemplate(tmpl string, vars RelocateTaskVars) string {
	return expandRelocateTemplateWith(tmpl, vars, nil)
}

// ExpandRelocateQuery expands template values into url.Values (safe for url.QueryEscape encoding).
func ExpandRelocateQuery(query map[string]string, vars RelocateTaskVars) url.Values {
	out := make(url.Values, len(query))
	for k, v := range query {
		out.Set(k, ExpandRelocateTemplate(v, vars))
	}
	return out
}

// AppendRelocateQueryParams safely expands path placeholders (via url.PathEscape while preserving
// literal path characters and rejecting empty or dot-segment traversal) and merges query parameters.
func AppendRelocateQueryParams(rawURL string, query, secretQuery map[string]string, vars RelocateTaskVars) (string, error) {
	if err := validateRelocateHTTPURL(rawURL); err != nil {
		return "", err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("%w: invalid url", ErrInvalidArgument)
	}
	if err := expandRelocateURLPath(rawURL, u, vars); err != nil {
		return "", err
	}
	q := u.Query()
	for k, v := range query {
		q.Set(k, ExpandRelocateTemplate(v, vars))
	}
	for k, v := range secretQuery {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func expandRelocateURLPath(rawURL string, u *url.URL, vars RelocateTaskVars) error {
	rawPath := extractRawURLPath(rawURL)
	if !strings.Contains(rawPath, "{{") {
		return nil
	}
	rawSegs := strings.Split(rawPath, "/")
	outRaw := make([]string, len(rawSegs))
	for i, rawSeg := range rawSegs {
		if !strings.Contains(rawSeg, "{{") {
			outRaw[i] = rawSeg
			continue
		}
		expanded := expandRelocateTemplateWith(rawSeg, vars, url.PathEscape)
		if strings.ContainsAny(expanded, "{} ") {
			return fmt.Errorf("%w: unexpanded placeholder or invalid character in url path segment", ErrInvalidArgument)
		}
		unesc, uerr := url.PathUnescape(expanded)
		if uerr != nil || expanded == "" || expanded == "." || expanded == ".." || unesc == "" || unesc == "." || unesc == ".." {
			return fmt.Errorf("%w: unsafe expanded url path segment", ErrInvalidArgument)
		}
		outRaw[i] = expanded
	}
	joinedRaw := strings.Join(outRaw, "/")
	joinedPath, err := url.PathUnescape(joinedRaw)
	if err != nil {
		return fmt.Errorf("%w: invalid expanded url path", ErrInvalidArgument)
	}
	u.RawPath = joinedRaw
	u.Path = joinedPath
	if u.EscapedPath() != joinedRaw {
		return fmt.Errorf("%w: invalid encoded url path", ErrInvalidArgument)
	}
	return nil
}

func extractRawURLPath(rawURL string) string {
	_, rest, ok := strings.Cut(rawURL, "://")
	if !ok {
		return ""
	}
	if idx := strings.IndexByte(rest, '#'); idx >= 0 {
		rest = rest[:idx]
	}
	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		rest = rest[:idx]
	}
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return ""
	}
	return rest[slash:]
}

// ExpandRelocateJSONBody recursively expands {{task.*}} only in string leaf values of a JSON template.
func ExpandRelocateJSONBody(body any, vars RelocateTaskVars) (any, error) {
	return transformRelocateJSONNode(body, vars, true, 0)
}

func cloneRelocateJSONBody(body any) (any, error) {
	return transformRelocateJSONNode(body, RelocateTaskVars{}, false, 0)
}

func jsonNodeHasTaskPlaceholder(node any, depth int) bool {
	if depth > maxRelocateJSONBodyDepth {
		return false
	}
	switch v := node.(type) {
	case string:
		return hasRelocateTaskPlaceholder(v)
	case map[string]any:
		for _, elem := range v {
			if jsonNodeHasTaskPlaceholder(elem, depth+1) {
				return true
			}
		}
	case []any:
		for _, elem := range v {
			if jsonNodeHasTaskPlaceholder(elem, depth+1) {
				return true
			}
		}
	}
	return false
}

func transformRelocateJSONNode(node any, vars RelocateTaskVars, expand bool, depth int) (any, error) {
	if depth > maxRelocateJSONBodyDepth {
		return nil, fmt.Errorf("%w: body_json exceeds maximum nesting depth %d", ErrInvalidArgument, maxRelocateJSONBodyDepth)
	}
	switch v := node.(type) {
	case string:
		if expand {
			return ExpandRelocateTemplate(v, vars), nil
		}
		return v, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, elem := range v {
			exp, err := transformRelocateJSONNode(elem, vars, expand, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = exp
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, elem := range v {
			exp, err := transformRelocateJSONNode(elem, vars, expand, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = exp
		}
		return out, nil
	default:
		return node, nil
	}
}

// MarshalRelocateJSONBody safely expands string leaves and encodes the structured body via encoding/json/v2.
func MarshalRelocateJSONBody(body any, vars RelocateTaskVars) ([]byte, error) {
	expanded, err := ExpandRelocateJSONBody(body, vars)
	if err != nil {
		return nil, err
	}
	return jsonv2.Marshal(expanded)
}
