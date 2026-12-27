package pathalg

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

func SanitizeFileNameFor(raw string, flavor LocalPathFlavor) string {
	return SanitizeFileNameWithMaxBytesFor(raw, MaxComponentBytes, flavor)
}

func SanitizeFileNameWithMaxBytesFor(raw string, maxBytes int, flavor LocalPathFlavor) string {
	if maxBytes < 1 {
		return ""
	}
	limit := min(maxBytes, MaxComponentBytes)
	switch flavor {
	case LocalPathFlavorPOSIX:
		return sanitizePOSIXFileName(raw, limit)
	case LocalPathFlavorWindows:
		return sanitizeWindowsFileName(raw, limit)
	default:
		return ""
	}
}

func fallbackFileName(limit int) string {
	if limit >= len(DefaultSanitizedFileName) {
		return DefaultSanitizedFileName
	}
	return DefaultSanitizedFileName[:limit]
}

func sanitizePOSIXFileName(raw string, limit int) string {
	cleaned := stripInvalidUTF8AndControl(raw)
	cleaned = strings.Trim(cleaned, "/")
	cleaned = strings.ReplaceAll(cleaned, "/", "_")
	if isEmptyOrTraversal(cleaned) {
		return fallbackFileName(limit)
	}
	cleaned = truncateFileName(cleaned, limit)
	if isEmptyOrTraversal(cleaned) {
		return fallbackFileName(limit)
	}
	return cleaned
}

func sanitizeWindowsFileName(raw string, limit int) string {
	cleaned := stripInvalidUTF8AndControl(raw)
	cleaned = strings.Trim(cleaned, `/\`)
	cleaned = replaceWindowsIllegalChars(cleaned)
	cleaned = strings.TrimRight(cleaned, ". ")
	if isEmptyOrTraversal(cleaned) {
		return fallbackFileName(limit)
	}
	if isWindowsReservedName(cleaned) {
		cleaned = "_" + cleaned
	}
	cleaned = truncateFileName(cleaned, limit)
	// Re-apply Windows tail/reserved guards after truncation: cutting can expose trailing spaces/dots or collapse a stem into a reserved DOS name (e.g. "CON" + 252 spaces + "x").
	cleaned = strings.TrimRight(cleaned, ". ")
	if isEmptyOrTraversal(cleaned) {
		return fallbackFileName(limit)
	}
	if isWindowsReservedName(cleaned) {
		cleaned = "_" + truncateFileName(cleaned, limit-1)
		cleaned = strings.TrimRight(cleaned, ". ")
		if isEmptyOrTraversal(cleaned) {
			return fallbackFileName(limit)
		}
	}
	return cleaned
}

func stripInvalidUTF8AndControl(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if r < 0x20 || r == 0x7F {
			i += size
			continue
		}
		b.WriteString(raw[i : i+size])
		i += size
	}
	return b.String()
}

func replaceWindowsIllegalChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		if c == '/' || isWindowsForbiddenByte(c) {
			b.WriteByte('_')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isEmptyOrTraversal(s string) bool {
	return s == "" || s == "." || s == ".."
}

func truncateFileName(name string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(name) <= maxBytes {
		return name
	}
	dot := strings.LastIndexByte(name, '.')
	if dot > 0 && dot < len(name)-1 {
		ext := name[dot:]
		if len(ext) < maxBytes {
			if prefix := truncateUTF8(name[:dot], maxBytes-len(ext)); prefix != "" {
				return prefix + ext
			}
		}
	}
	return truncateUTF8(name, maxBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func ResolveConflictNameFor(base string, attempt int, flavor LocalPathFlavor) (string, error) {
	return ResolveConflictNameWithMaxBytesFor(base, attempt, MaxComponentBytes, flavor)
}

// ResolveConflictNameWithMaxBytesFor generates a valid, non-self-colliding, cross-attempt-injective
// conflict candidate within min(maxBytes, MaxComponentBytes) UTF-8 bytes.
func ResolveConflictNameWithMaxBytesFor(
	base string,
	attempt int,
	maxBytes int,
	flavor LocalPathFlavor,
) (string, error) {
	if !flavor.IsValid() {
		return "", fmt.Errorf("%w: %v", ErrInvalidFlavor, flavor)
	}
	if attempt <= 0 {
		return "", fmt.Errorf("%w: got %d", ErrInvalidConflictAttempt, attempt)
	}
	if err := ValidateLocalComponentFor(base, flavor); err != nil {
		return "", err
	}
	if maxBytes < 1 {
		return "", fmt.Errorf("%w: %w: maxBytes %d must be >= 1", ErrInvalidComponent, ErrComponentTooLong, maxBytes)
	}
	limit := min(maxBytes, MaxComponentBytes)
	tag := " (" + strconv.Itoa(attempt) + ")"
	if limit <= len(tag) {
		return "", fmt.Errorf("%w: %w: maxBytes %d insufficient for conflict tag %q", ErrInvalidComponent, ErrComponentTooLong, maxBytes, tag)
	}
	candidate := buildConflictCandidateWithMaxBytes(base, tag, limit)
	if err := ValidateLocalComponentFor(candidate, flavor); err != nil {
		return "", err
	}
	return candidate, nil
}

func buildConflictCandidateWithMaxBytes(base, tag string, limit int) string {
	stem, ext := splitConflictStemExt(base)
	if len(stem)+len(tag)+len(ext) <= limit {
		return stem + tag + ext
	}
	if ext != "" {
		budget := limit - len(tag) - len(ext)
		if budget > 0 {
			if truncStem := truncateUTF8(stem, budget); truncStem != "" {
				cand := truncStem + tag + ext
				if cand == base {
					cand = dropLastRune(truncStem) + tag + ext
				}
				return cand
			}
		}
	}
	truncBase := truncateUTF8(base, limit-len(tag))
	cand := truncBase + tag
	if cand == base {
		cand = dropLastRune(truncBase) + tag
	}
	return cand
}

func dropLastRune(s string) string {
	if s == "" {
		return ""
	}
	_, size := utf8.DecodeLastRuneInString(s)
	return s[:len(s)-size]
}

func splitConflictStemExt(base string) (stem, ext string) {
	dot := strings.LastIndexByte(base, '.')
	if dot > 0 && dot < len(base)-1 && base[len(base)-1] != ')' {
		return base[:dot], base[dot:]
	}
	return base, ""
}
