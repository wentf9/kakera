package webui

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	embeddedLocaleManifest = "locales/manifest.json"
	localeFilePrefix       = "/locales/"
	defaultHTMLTag         = `<html lang="en" dir="ltr">`
	maxAcceptLangEntries   = 32
	maxAcceptLangParams    = 8
	maxQValue              = 1000
	maxQFracDigits         = 3
)

type LocaleInfo struct {
	Code       string   `json:"code"`
	Name       string   `json:"name"`
	NativeName string   `json:"nativeName"`
	Dir        string   `json:"dir"`
	File       string   `json:"file"`
	Aliases    []string `json:"aliases,omitempty"`
}

type localeManifest struct {
	DefaultLocale  string       `json:"defaultLocale"`
	FallbackLocale string       `json:"fallbackLocale"`
	Locales        []LocaleInfo `json:"locales"`
}

type localeRegistry struct {
	defaultLocale  LocaleInfo
	fallbackLocale LocaleInfo
	locales        []LocaleInfo
	byNormTag      map[string]int
}

type acceptLangCandidate struct {
	tag   string
	q     int
	order int
}

func validateDefaultLocaleInput(raw string) error {
	if !utf8.ValidString(raw) {
		return fmt.Errorf("%w: default locale is not valid UTF-8", ErrInvalidConfig)
	}
	if containsControlChar(raw) {
		return fmt.Errorf("%w: default locale contains control characters", ErrInvalidConfig)
	}
	return nil
}

func loadLocaleRegistry(sub fs.FS) (*localeRegistry, error) {
	raw, err := fs.ReadFile(sub, embeddedLocaleManifest)
	if err != nil {
		return nil, fmt.Errorf("%w: read embedded %s: %w", ErrInvalidConfig, embeddedLocaleManifest, err)
	}
	var manifest localeManifest
	if err := jsonv2.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("%w: decode %s: %w", ErrInvalidConfig, embeddedLocaleManifest, err)
	}
	return buildLocaleRegistry(sub, manifest)
}

func buildLocaleRegistry(sub fs.FS, manifest localeManifest) (*localeRegistry, error) {
	if len(manifest.Locales) == 0 {
		return nil, fmt.Errorf("%w: locale manifest contains no locales", ErrInvalidConfig)
	}
	reg := &localeRegistry{
		locales:   make([]LocaleInfo, 0, len(manifest.Locales)),
		byNormTag: make(map[string]int, len(manifest.Locales)*3),
	}
	for i, loc := range manifest.Locales {
		if err := validateLocaleInfo(sub, loc); err != nil {
			return nil, fmt.Errorf("%w: locales[%d]: %w", ErrInvalidConfig, i, err)
		}
		if err := reg.registerLocale(loc); err != nil {
			return nil, fmt.Errorf("%w: locales[%d]: %w", ErrInvalidConfig, i, err)
		}
	}
	if !isStrictLocaleTag(manifest.DefaultLocale) {
		return nil, fmt.Errorf("%w: invalid manifest defaultLocale %q", ErrInvalidConfig, manifest.DefaultLocale)
	}
	defLoc, ok := reg.matchTag(manifest.DefaultLocale)
	if !ok {
		return nil, fmt.Errorf("%w: manifest defaultLocale %q is not registered", ErrInvalidConfig, manifest.DefaultLocale)
	}
	if !isStrictLocaleTag(manifest.FallbackLocale) {
		return nil, fmt.Errorf("%w: invalid manifest fallbackLocale %q", ErrInvalidConfig, manifest.FallbackLocale)
	}
	fbLoc, ok := reg.matchTag(manifest.FallbackLocale)
	if !ok {
		return nil, fmt.Errorf("%w: manifest fallbackLocale %q is not registered", ErrInvalidConfig, manifest.FallbackLocale)
	}
	reg.defaultLocale = defLoc
	reg.fallbackLocale = fbLoc
	return reg, nil
}

func isStrictLocaleTag(raw string) bool {
	return raw != "" && strings.TrimSpace(raw) == raw && normalizeLocaleTag(raw) != ""
}

func validateLocaleInfo(sub fs.FS, loc LocaleInfo) error {
	if !isStrictLocaleTag(loc.Code) {
		return fmt.Errorf("invalid locale code %q", loc.Code)
	}
	for _, alias := range loc.Aliases {
		if !isStrictLocaleTag(alias) {
			return fmt.Errorf("locale %q has invalid alias %q", loc.Code, alias)
		}
	}
	if strings.TrimSpace(loc.Name) == "" || strings.TrimSpace(loc.NativeName) == "" {
		return fmt.Errorf("locale %q requires non-empty name and nativeName", loc.Code)
	}
	if !utf8.ValidString(loc.Name) || containsControlChar(loc.Name) ||
		!utf8.ValidString(loc.NativeName) || containsControlChar(loc.NativeName) {
		return fmt.Errorf("locale %q name/nativeName contains invalid characters", loc.Code)
	}
	if loc.Dir != "ltr" && loc.Dir != "rtl" {
		return fmt.Errorf("locale %q has invalid dir %q (want ltr or rtl)", loc.Code, loc.Dir)
	}
	if !strings.HasPrefix(loc.File, localeFilePrefix) || !strings.HasSuffix(loc.File, ".json") {
		return fmt.Errorf("locale %q has invalid file path %q", loc.Code, loc.File)
	}
	rel := strings.TrimPrefix(loc.File, "/")
	if !isValidAssetPath(rel) {
		return fmt.Errorf("locale %q has unsafe file path %q", loc.Code, loc.File)
	}
	info, err := fs.Stat(sub, rel)
	if err != nil || info.IsDir() {
		return fmt.Errorf("locale %q asset %q is missing or not a file", loc.Code, rel)
	}
	return nil
}

func (r *localeRegistry) registerLocale(loc LocaleInfo) error {
	if !isStrictLocaleTag(loc.Code) {
		return fmt.Errorf("invalid locale code %q", loc.Code)
	}
	idx := len(r.locales)
	normCode := normalizeLocaleTag(loc.Code)
	if _, exists := r.byNormTag[normCode]; exists {
		return fmt.Errorf("duplicate locale code %q", loc.Code)
	}
	r.byNormTag[normCode] = idx
	cloned := LocaleInfo{
		Code:       loc.Code,
		Name:       loc.Name,
		NativeName: loc.NativeName,
		Dir:        loc.Dir,
		File:       loc.File,
		Aliases:    slices.Clone(loc.Aliases),
	}
	for _, alias := range loc.Aliases {
		if !isStrictLocaleTag(alias) {
			return fmt.Errorf("locale %q has invalid alias %q", loc.Code, alias)
		}
		normAlias := normalizeLocaleTag(alias)
		if prevIdx, exists := r.byNormTag[normAlias]; exists && prevIdx != idx {
			return fmt.Errorf("locale %q alias %q conflicts with %q", loc.Code, alias, r.locales[prevIdx].Code)
		}
		r.byNormTag[normAlias] = idx
	}
	r.locales = append(r.locales, cloned)
	return nil
}

func (r *localeRegistry) cloneLocales() []LocaleInfo {
	if r == nil || len(r.locales) == 0 {
		return nil
	}
	out := make([]LocaleInfo, len(r.locales))
	for i, loc := range r.locales {
		loc.Aliases = slices.Clone(loc.Aliases)
		out[i] = loc
	}
	return out
}

func (r *localeRegistry) matchTag(raw string) (LocaleInfo, bool) {
	if r == nil {
		return LocaleInfo{}, false
	}
	norm := normalizeLocaleTag(raw)
	if norm == "" {
		return LocaleInfo{}, false
	}
	for tag := norm; tag != ""; {
		if idx, ok := r.byNormTag[tag]; ok {
			return r.locales[idx], true
		}
		cut := strings.LastIndexByte(tag, '-')
		if cut <= 0 {
			break
		}
		tag = tag[:cut]
	}
	return LocaleInfo{}, false
}

func (r *localeRegistry) negotiateAcceptLanguage(header string) (LocaleInfo, bool) {
	if r == nil || strings.TrimSpace(header) == "" {
		return LocaleInfo{}, false
	}
	candidates := parseAcceptLanguage(header)
	for _, c := range candidates {
		if c.tag == "*" {
			return r.defaultLocale, true
		}
		if loc, ok := r.matchTag(c.tag); ok {
			return loc, true
		}
	}
	return LocaleInfo{}, false
}

func parseAcceptLanguage(header string) []acceptLangCandidate {
	var candidates []acceptLangCandidate
	order := 0
	for part := range strings.SplitSeq(header, ",") {
		if order >= maxAcceptLangEntries {
			break
		}
		order++
		cand, ok := parseAcceptLangEntry(part, order)
		if ok {
			candidates = append(candidates, cand)
		}
	}
	slices.SortStableFunc(candidates, func(a, b acceptLangCandidate) int {
		if a.q > b.q {
			return -1
		}
		if a.q < b.q {
			return 1
		}
		return a.order - b.order
	})
	return candidates
}

func parseAcceptLangEntry(entry string, order int) (acceptLangCandidate, bool) {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return acceptLangCandidate{}, false
	}
	tagPart, paramPart, hasParams := strings.Cut(trimmed, ";")
	tag := strings.TrimSpace(tagPart)
	if tag == "" || (tag != "*" && normalizeLocaleTag(tag) == "") {
		return acceptLangCandidate{}, false
	}
	q := maxQValue
	if hasParams {
		parsedQ, ok := parseQualityParam(paramPart)
		if !ok || parsedQ <= 0 {
			return acceptLangCandidate{}, false
		}
		q = parsedQ
	}
	return acceptLangCandidate{tag: tag, q: q, order: order}, true
}

func parseQualityParam(params string) (int, bool) {
	q := maxQValue
	seenQ := false
	count := 0
	for seg := range strings.SplitSeq(params, ";") {
		count++
		if count > maxAcceptLangParams {
			return 0, false
		}
		key, val, ok := parseParamPair(seg)
		if !ok {
			return 0, false
		}
		if !strings.EqualFold(key, "q") {
			continue
		}
		if seenQ {
			return 0, false
		}
		parsed, valid := parseQValue(val)
		if !valid {
			return 0, false
		}
		q = parsed
		seenQ = true
	}
	return q, true
}

func parseParamPair(seg string) (string, string, bool) {
	trimmed := strings.TrimSpace(seg)
	if trimmed == "" {
		return "", "", false
	}
	k, v, ok := strings.Cut(trimmed, "=")
	if !ok {
		return "", "", false
	}
	key := strings.TrimSpace(k)
	if key == "" {
		return "", "", false
	}
	return key, v, true
}

func parseQValue(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	switch {
	case s == "0":
		return 0, true
	case s == "1":
		return maxQValue, true
	case strings.HasPrefix(s, "1."):
		return parseOneQFrac(s[2:])
	case strings.HasPrefix(s, "0."):
		return parseZeroQFrac(s[2:])
	default:
		return 0, false
	}
}

func parseOneQFrac(frac string) (int, bool) {
	if frac == "" || len(frac) > maxQFracDigits {
		return 0, false
	}
	for i := range len(frac) {
		if frac[i] != '0' {
			return 0, false
		}
	}
	return maxQValue, true
}

func parseZeroQFrac(frac string) (int, bool) {
	if frac == "" || len(frac) > maxQFracDigits {
		return 0, false
	}
	val := 0
	scale := maxQValue / 10
	for i := range len(frac) {
		ch := frac[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		val += int(ch-'0') * scale
		scale /= 10
	}
	return val, true
}

func normalizeLocaleTag(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 35 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	prevDash := true
	for i := range len(trimmed) {
		ch := trimmed[i]
		switch {
		case ch >= 'A' && ch <= 'Z':
			b.WriteByte(ch + ('a' - 'A'))
			prevDash = false
		case (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9'):
			b.WriteByte(ch)
			prevDash = false
		case ch == '-' || ch == '_':
			if prevDash {
				return ""
			}
			b.WriteByte('-')
			prevDash = true
		default:
			return ""
		}
	}
	if prevDash {
		return ""
	}
	return b.String()
}

func (h *Handler) resolveRequestLocale(r *http.Request) LocaleInfo {
	if r != nil && r.URL != nil {
		if qLang := strings.TrimSpace(r.URL.Query().Get("lang")); qLang != "" {
			if loc, ok := h.locales.matchTag(qLang); ok {
				return loc
			}
		}
	}
	if r != nil {
		if acceptLang := strings.Join(r.Header.Values("Accept-Language"), ","); acceptLang != "" {
			if loc, ok := h.locales.negotiateAcceptLanguage(acceptLang); ok {
				return loc
			}
		}
	}
	return h.defaultLocale
}

func applyEmbeddedLocaleAttrs(indexHTML []byte, active, fallback LocaleInfo) []byte {
	replacement := fmt.Sprintf(
		`<html lang="%s" dir="%s" data-default-locale="%s">`,
		html.EscapeString(active.Code),
		html.EscapeString(active.Dir),
		html.EscapeString(fallback.Code),
	)
	return bytes.Replace(indexHTML, []byte(defaultHTMLTag), []byte(replacement), 1)
}
