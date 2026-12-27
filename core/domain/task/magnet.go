package task

import (
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

const (
	btihPrefix    = "urn:btih:"
	btihHexLen    = infoHashV1Bytes * 2
	btihBase32Len = 32
)

func ParseMagnetInfoHash(uri string) (InfoHash, bool) {
	rawQuery, ok := magnetRawQuery(uri)
	if !ok {
		return InfoHash{}, false
	}
	for part := range strings.SplitSeq(rawQuery, "&") {
		if part == "" {
			continue
		}
		rawKey, rawVal, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key, kOK := unescapeQueryToken(rawKey)
		if !kOK || !strings.EqualFold(key, "xt") {
			continue
		}
		val, vOK := unescapeQueryToken(rawVal)
		if !vOK {
			continue
		}
		if ih, matched := parseBTIHValue(val); matched {
			return ih, true
		}
	}
	return InfoHash{}, false
}

func ParseMagnetTrackers(uri string) [][]string {
	rawQuery, ok := magnetRawQuery(uri)
	if !ok {
		return nil
	}
	var tiers [][]string
	seen := make(map[string]struct{})
	for part := range strings.SplitSeq(rawQuery, "&") {
		tr, matched := parseMagnetTrackerParam(part)
		if !matched {
			continue
		}
		if _, dup := seen[tr]; dup {
			continue
		}
		seen[tr] = struct{}{}
		tiers = append(tiers, []string{tr})
	}
	return tiers
}

func magnetRawQuery(uri string) (string, bool) {
	if uri == "" || strings.ContainsAny(uri, "\x00\r\n") {
		return "", false
	}
	const scheme = "magnet:"
	if len(uri) <= len(scheme) || !strings.EqualFold(uri[:len(scheme)], scheme) {
		return "", false
	}
	rest := uri[len(scheme):]
	if frag := strings.IndexByte(rest, '#'); frag >= 0 {
		rest = rest[:frag]
	}
	_, rawQuery, hasQuery := strings.Cut(rest, "?")
	if !hasQuery || rawQuery == "" {
		return "", false
	}
	return rawQuery, true
}

func parseMagnetTrackerParam(part string) (string, bool) {
	if part == "" {
		return "", false
	}
	rawKey, rawVal, ok := strings.Cut(part, "=")
	if !ok {
		return "", false
	}
	key, kOK := unescapeQueryToken(rawKey)
	if !kOK || !strings.EqualFold(key, "tr") {
		return "", false
	}
	val, vOK := unescapeQueryToken(rawVal)
	if !vOK || !utf8.ValidString(val) || hasASCIIControlChar(val) {
		return "", false
	}
	tr := strings.TrimSpace(val)
	if tr == "" {
		return "", false
	}
	return tr, true
}

func parseBTIHValue(val string) (InfoHash, bool) {
	if len(val) <= len(btihPrefix) || !strings.EqualFold(val[:len(btihPrefix)], btihPrefix) {
		return InfoHash{}, false
	}
	rawHash := val[len(btihPrefix):]
	switch len(rawHash) {
	case btihHexLen:
		return decodeBTIHHex(rawHash)
	case btihBase32Len:
		return decodeBTIHBase32(rawHash)
	default:
		return InfoHash{}, false
	}
}

func decodeBTIHHex(raw string) (InfoHash, bool) {
	var digest [infoHashV1Bytes]byte
	allZero := true
	for i := range infoHashV1Bytes {
		hi, ok1 := decodeHexNibble(raw[2*i])
		lo, ok2 := decodeHexNibble(raw[2*i+1])
		if !ok1 || !ok2 {
			return InfoHash{}, false
		}
		b := hi<<4 | lo
		digest[i] = b
		if b != 0 {
			allZero = false
		}
	}
	if allZero {
		return InfoHash{}, false
	}
	return InfoHash{hex: hex.EncodeToString(digest[:])}, true
}

func decodeBTIHBase32(raw string) (InfoHash, bool) {
	var digest [infoHashV1Bytes]byte
	var bitBuf uint32
	var bits uint
	outIdx := 0
	allZero := true
	for i := range len(raw) {
		v, ok := decodeBase32Char(raw[i])
		if !ok {
			return InfoHash{}, false
		}
		bitBuf = (bitBuf << 5) | uint32(v)
		bits += 5
		if bits >= 8 {
			bits -= 8
			b := byte(bitBuf >> bits)
			digest[outIdx] = b
			outIdx++
			if b != 0 {
				allZero = false
			}
		}
	}
	if outIdx != infoHashV1Bytes || bits != 0 || allZero {
		return InfoHash{}, false
	}
	return InfoHash{hex: hex.EncodeToString(digest[:])}, true
}

func unescapeQueryToken(s string) (string, bool) {
	if !strings.ContainsAny(s, "%+") {
		return s, true
	}
	buf := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '+':
			buf = append(buf, ' ')
		case '%':
			if i+2 >= len(s) {
				return "", false
			}
			hi, ok1 := decodeHexNibble(s[i+1])
			lo, ok2 := decodeHexNibble(s[i+2])
			if !ok1 || !ok2 {
				return "", false
			}
			buf = append(buf, hi<<4|lo)
			i += 2
		default:
			buf = append(buf, s[i])
		}
	}
	return string(buf), true
}

func decodeHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func decodeBase32Char(c byte) (byte, bool) {
	switch {
	case c >= 'A' && c <= 'Z':
		return c - 'A', true
	case c >= 'a' && c <= 'z':
		return c - 'a', true
	case c >= '2' && c <= '7':
		return c - '2' + 26, true
	default:
		return 0, false
	}
}
