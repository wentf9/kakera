package http

import (
	"strings"
	"unicode/utf8"
)

func ParseContentDispositionFilename(header string) string {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return ""
	}

	var extFilename string
	var plainFilename string
	for pos := 0; pos < len(trimmed); {
		seg, next := scanDispositionSegment(trimmed, pos)
		pos = next

		rawKey, rawVal, hasEq := strings.Cut(seg, "=")
		if !hasEq {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(rawKey))
		val := strings.TrimSpace(rawVal)
		switch key {
		case "filename*":
			if extFilename == "" {
				if decoded, ok := parseRFC5987ExtValue(val); ok {
					extFilename = cleanDispositionFileName(decoded)
				}
			}
		case "filename":
			if plainFilename == "" {
				parsed := parseDispositionParamValue(val)
				plainFilename = cleanDispositionFileName(parsed)
			}
		}
	}

	if extFilename != "" {
		return extFilename
	}
	return plainFilename
}

func scanDispositionSegment(s string, start int) (seg string, next int) {
	inQuotes := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inQuotes {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '"' {
				inQuotes = false
			}
			continue
		}
		switch c {
		case '"':
			inQuotes = true
		case ';':
			return strings.TrimSpace(s[start:i]), i + 1
		}
	}
	return strings.TrimSpace(s[start:]), len(s)
}

func parseDispositionParamValue(raw string) string {
	if raw == "" {
		return ""
	}
	if raw[0] != '"' {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 1; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			i++
			b.WriteByte(raw[i])
			continue
		}
		if raw[i] == '"' {
			return b.String()
		}
		b.WriteByte(raw[i])
	}
	// Real-world servers emit unclosed quotes; degrade to best-effort text instead of dropping the filename.
	return b.String()
}

func parseRFC5987ExtValue(raw string) (string, bool) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = raw[1 : len(raw)-1]
	}
	firstQuote := strings.IndexByte(raw, '\'')
	if firstQuote <= 0 {
		return "", false
	}
	rest := raw[firstQuote+1:]
	secondQuote := strings.IndexByte(rest, '\'')
	if secondQuote < 0 {
		return "", false
	}
	charset := strings.ToLower(strings.TrimSpace(raw[:firstQuote]))
	encoded := rest[secondQuote+1:]
	if encoded == "" {
		return "", false
	}

	rawBytes, ok := decodePercentBytes(encoded)
	if !ok {
		return "", false
	}
	switch charset {
	case "utf-8", "utf8":
		if !utf8.Valid(rawBytes) {
			return "", false
		}
		return string(rawBytes), true
	case "iso-8859-1", "iso_8859-1", "latin1", "latin-1", "us-ascii", "ascii":
		return decodeLatin1(rawBytes), true
	default:
		return "", false
	}
}

func decodePercentBytes(s string) ([]byte, bool) {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			out = append(out, s[i])
			continue
		}
		if i+2 >= len(s) {
			return nil, false
		}
		hi, ok1 := parseHexNibble(s[i+1])
		lo, ok2 := parseHexNibble(s[i+2])
		if !ok1 || !ok2 {
			return nil, false
		}
		out = append(out, (hi<<4)|lo)
		i += 2
	}
	return out, true
}

func parseHexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func decodeLatin1(raw []byte) string {
	var b strings.Builder
	b.Grow(len(raw) * 2)
	for _, ch := range raw {
		b.WriteRune(rune(ch))
	}
	return b.String()
}

func cleanDispositionFileName(name string) string {
	if name == "" || strings.IndexByte(name, 0) >= 0 {
		return ""
	}
	name = strings.ReplaceAll(name, "\r", "")
	name = strings.ReplaceAll(name, "\n", "")
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}
