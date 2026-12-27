package hls

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

// attrValue 表示 M3U8 标签属性列表中解析出的单个属性值。
type attrValue struct {
	value  string
	quoted bool
}

// parseAttributeList 按 RFC 8216 §4.2 严格解析逗号分隔的 KEY=VALUE 属性列表。
func parseAttributeList(raw string) (map[string]attrValue, error) {
	out := make(map[string]attrValue)
	i := 0
	n := len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n {
			return nil, fmt.Errorf("trailing comma in attribute list")
		}
		name, nextIdx, err := scanAttrName(raw, i)
		if err != nil {
			return nil, err
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate attribute %q", name)
		}
		val, endIdx, err := scanAttrValue(raw, nextIdx)
		if err != nil {
			return nil, err
		}
		out[name] = val
		i = endIdx
		if i < n {
			if raw[i] != ',' {
				return nil, fmt.Errorf("expected ',' after attribute %q", name)
			}
			i++
			if i >= n {
				return nil, fmt.Errorf("trailing comma after attribute %q", name)
			}
		}
	}
	return out, nil
}

func scanAttrName(raw string, start int) (string, int, error) {
	i := start
	for i < len(raw) && raw[i] != '=' {
		c := raw[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
			return "", 0, fmt.Errorf("invalid attribute name character %q", c)
		}
		i++
	}
	if i == start || i >= len(raw) || raw[i] != '=' {
		return "", 0, fmt.Errorf("malformed attribute name")
	}
	return raw[start:i], i + 1, nil
}

func scanAttrValue(raw string, start int) (attrValue, int, error) {
	if start >= len(raw) {
		return attrValue{}, 0, fmt.Errorf("missing attribute value")
	}
	if raw[start] == '"' {
		i := start + 1
		for i < len(raw) && raw[i] != '"' {
			if raw[i] == '\r' || raw[i] == '\n' {
				return attrValue{}, 0, fmt.Errorf("newline inside quoted attribute value")
			}
			i++
		}
		if i >= len(raw) {
			return attrValue{}, 0, fmt.Errorf("unterminated quoted attribute value")
		}
		return attrValue{value: raw[start+1 : i], quoted: true}, i + 1, nil
	}
	i := start
	for i < len(raw) && raw[i] != ',' {
		if raw[i] == '"' {
			return attrValue{}, 0, fmt.Errorf("unexpected quote in unquoted attribute value")
		}
		i++
	}
	val := strings.TrimSpace(raw[start:i])
	if val == "" {
		return attrValue{}, 0, fmt.Errorf("empty unquoted attribute value")
	}
	return attrValue{value: val, quoted: false}, i, nil
}

// parseOptionalYesNoAttr 解析 RFC 8216 布尔枚举属性（YES/NO，必须未加引号）。
func parseOptionalYesNoAttr(attrs map[string]attrValue, key string) (val, present bool, err error) {
	attr, ok := attrs[key]
	if !ok {
		return false, false, nil
	}
	if attr.quoted {
		return false, true, fmt.Errorf("%s must be unquoted YES or NO", key)
	}
	switch attr.value {
	case "YES":
		return true, true, nil
	case "NO":
		return false, true, nil
	default:
		return false, true, fmt.Errorf("invalid %s value %q", key, attr.value)
	}
}

// parseOptionalQuotedAttr 解析可选引号字符串属性，若出现则必须带引号。
func parseOptionalQuotedAttr(attrs map[string]attrValue, key string) (string, bool, error) {
	attr, ok := attrs[key]
	if !ok {
		return "", false, nil
	}
	if !attr.quoted {
		return "", true, fmt.Errorf("%s must be a quoted string", key)
	}
	return attr.value, true, nil
}

// parseOptionalPositiveFloatAttr 解析可选未加引号的正浮点数属性（如 FRAME-RATE）。
func parseOptionalPositiveFloatAttr(attrs map[string]attrValue, key string) (float64, error) {
	attr, ok := attrs[key]
	if !ok {
		return 0, nil
	}
	if attr.quoted {
		return 0, fmt.Errorf("%s must be unquoted decimal float", key)
	}
	v, err := strconv.ParseFloat(attr.value, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, fmt.Errorf("invalid %s %q", key, attr.value)
	}
	return v, nil
}

func parseByteRangeSpec(raw string) (pendingByteRange, error) {
	lenStr, offStr, hasOff := strings.Cut(raw, "@")
	length, err := strconv.ParseInt(strings.TrimSpace(lenStr), 10, 64)
	if err != nil || length <= 0 {
		return pendingByteRange{}, fmt.Errorf("byte range length must be > 0")
	}
	if !hasOff {
		return pendingByteRange{length: length}, nil
	}
	offset, err := strconv.ParseInt(strings.TrimSpace(offStr), 10, 64)
	if err != nil || offset < 0 {
		return pendingByteRange{}, fmt.Errorf("byte range offset must be >= 0")
	}
	return pendingByteRange{length: length, hasExplicit: true, offset: offset}, nil
}

func parseHexIV(raw string) ([aesKeySize]byte, error) {
	var out [aesKeySize]byte
	if len(raw) < 3 || (!strings.HasPrefix(raw, "0x") && !strings.HasPrefix(raw, "0X")) {
		return out, fmt.Errorf("IV must begin with 0x")
	}
	hexPart := raw[2:]
	if len(hexPart) == 0 || len(hexPart) > aesKeySize*2 {
		return out, fmt.Errorf("IV hex length %d out of range [1, %d]", len(hexPart), aesKeySize*2)
	}
	if len(hexPart)%2 == 1 {
		hexPart = "0" + hexPart
	}
	decoded, err := hex.DecodeString(hexPart)
	if err != nil {
		return out, fmt.Errorf("malformed hex IV: %w", err)
	}
	copy(out[aesKeySize-len(decoded):], decoded)
	return out, nil
}

func parseStrictHTTPURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return nil, fmt.Errorf("URI is empty or contains control characters")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("URI must be an absolute http:// or https:// URL")
	}
	return u, nil
}

func resolveStrictHTTPURI(base *url.URL, rawRef string) (string, error) {
	trimmed := strings.TrimSpace(rawRef)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", fmt.Errorf("URI reference is empty or contains control characters")
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	resolved := base.ResolveReference(ref)
	scheme := strings.ToLower(resolved.Scheme)
	if (scheme != "http" && scheme != "https") || resolved.Host == "" || resolved.Hostname() == "" {
		return "", fmt.Errorf("resolved URI scheme %q is forbidden", resolved.Scheme)
	}
	return resolved.String(), nil
}

func trimUTF8BOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

func splitPlaylistLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.Split(text, "\n")
}
