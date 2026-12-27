package redact

import (
	"net/url"
	"strings"
	"unicode/utf8"
)

const maxNestedURLDepth = 3

func IsSensitiveQueryParam(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "passkey", "torrent_pass", "torrent-pass", "authkey", "auth_key", "auth-key", "pid", "uk",
		"rsskey", "rss_key", "rss-key", "dlkey", "dl_key", "dl-key",
		"token", "access_token", "access-token", "refresh_token", "refresh-token",
		"id_token", "id-token", "auth_token", "auth-token", "security_token", "security-token",
		"sig", "signature", "x-amz-signature", "x-goog-signature", "x-oss-signature",
		"x-amz-security-token", "x-oss-security-token",
		"x-amz-credential", "x-goog-credential",
		"auth", "authorization",
		"key", "apikey", "api_key", "api-key", "access_key", "access-key", "secret_key", "secret-key",
		"secret", "client_secret", "client-secret", "rpc_secret", "rpc-secret",
		"password", "passwd", "pwd",
		"credential", "credentials",
		"session", "session_id", "session-id", "sessionid",
		"ticket",
		"jwt":
		return true
	default:
		return false
	}
}

func URL(raw string) string {
	return redactURL(raw, 0)
}

func TrackerURL(raw string) string {
	return redactTrackerURL(raw, 0)
}

func ProxyURL(raw string) string {
	if raw == "" {
		return ""
	}
	raw = sanitizeUTF8(raw)
	lead, core, trail := splitOuterWhitespace(raw)
	if core == "" {
		return raw
	}
	if hasAuthorityPrefix(core) {
		return lead + redactURL(core, 0) + trail
	}
	authEnd := indexAnyAuthorityEnd(core)
	auth := core[:authEnd]
	if atIdx := strings.LastIndexByte(auth, '@'); atIdx >= 0 {
		redactedAuth := Placeholder + auth[atIdx:]
		return lead + redactedAuth + scrubTail(core[authEnd:], 0) + trail
	}
	return lead + redactURL(core, 0) + trail
}

func redactURL(raw string, depth int) string {
	if raw == "" {
		return ""
	}
	raw = sanitizeUTF8(raw)
	lead, core, trail := splitOuterWhitespace(raw)
	if core == "" {
		return raw
	}
	if hasMagnetScheme(core) {
		return lead + scrubMagnetURI(core, depth) + trail
	}
	prefix, rest, hasAuth := splitAuthorityPrefix(core)
	if !hasAuth {
		return lead + scrubTail(core, depth) + trail
	}
	authEnd := indexAnyAuthorityEnd(rest)
	auth := scrubAuthority(rest[:authEnd])
	tail := scrubTail(rest[authEnd:], depth)
	return lead + prefix + auth + tail + trail
}

func redactTrackerURL(raw string, depth int) string {
	redacted := redactURL(raw, depth)
	if redacted == "" {
		return ""
	}
	lead, core, trail := splitOuterWhitespace(redacted)
	if core == "" || hasMagnetScheme(core) {
		return redacted
	}
	prefix, rest, hasAuth := splitAuthorityPrefix(core)
	if hasAuth {
		authEnd := indexAnyAuthorityEnd(rest)
		auth := rest[:authEnd]
		tail := rest[authEnd:]
		return lead + prefix + auth + scrubTrackerTailPath(tail) + trail
	}
	return lead + scrubTrackerTailPath(core) + trail
}

func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func hasMagnetScheme(s string) bool {
	const scheme = "magnet:"
	return len(s) >= len(scheme) && strings.EqualFold(s[:len(scheme)], scheme)
}

func scrubMagnetURI(core string, depth int) string {
	beforeFrag, frag, hasFrag := strings.Cut(core, "#")
	pathPart, queryPart, hasQuery := strings.Cut(beforeFrag, "?")
	var b strings.Builder
	b.Grow(len(core))
	b.WriteString(pathPart)
	if hasQuery {
		b.WriteByte('?')
		b.WriteString(scrubMagnetQueryString(queryPart, depth))
	}
	if hasFrag {
		b.WriteByte('#')
		b.WriteString(scrubFragment(frag, depth))
	}
	return b.String()
}

func scrubMagnetQueryString(rawQuery string, depth int) string {
	if rawQuery == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(rawQuery))
	for i := 0; i < len(rawQuery); {
		end := i
		for end < len(rawQuery) && rawQuery[end] != '&' && rawQuery[end] != ';' {
			end++
		}
		b.WriteString(scrubMagnetQueryPair(rawQuery[i:end], depth))
		if end < len(rawQuery) {
			b.WriteByte(rawQuery[end])
			i = end + 1
		} else {
			break
		}
	}
	return b.String()
}

func scrubMagnetQueryPair(pair string, depth int) string {
	if pair == "" {
		return ""
	}
	rawKey, rawVal, hasEq := strings.Cut(pair, "=")
	if !hasEq {
		return scrubQueryValue(pair, depth)
	}
	normKey := normalizeQueryKey(rawKey)
	if IsSensitiveQueryParam(normKey) {
		return rawKey + "=" + Placeholder
	}
	switch normKey {
	case "xt", "dn":
		return pair
	case "tr":
		return rawKey + "=" + scrubMagnetURLValue(rawVal, depth, true)
	case "ws", "as", "xs":
		return rawKey + "=" + scrubMagnetURLValue(rawVal, depth, false)
	default:
		return rawKey + "=" + scrubQueryValue(rawVal, depth)
	}
}

func normalizeQueryKey(rawKey string) string {
	key := rawKey
	if strings.IndexByte(key, '%') >= 0 {
		key = decodePercentLenient(key, true)
	}
	return strings.ToLower(strings.TrimSpace(key))
}

func scrubMagnetURLValue(rawVal string, depth int, isTracker bool) string {
	if rawVal == "" || depth >= maxNestedURLDepth {
		return rawVal
	}
	redactFn := redactURL
	if isTracker {
		redactFn = redactTrackerURL
	}
	if strings.Contains(rawVal, "://") || hasMagnetPrefix(rawVal) {
		return redactFn(rawVal, depth+1)
	}
	if strings.IndexByte(rawVal, '%') >= 0 {
		decoded := decodePercentLenient(rawVal, true)
		redacted := redactFn(decoded, depth+1)
		if redacted == decoded {
			return rawVal
		}
		return escapeQueryPreservingPlaceholder(redacted)
	}
	return redactFn(rawVal, depth+1)
}

func scrubTrackerTailPath(tail string) string {
	if tail == "" {
		return ""
	}
	cutIdx := strings.IndexAny(tail, "?#")
	pathPart := tail
	suffix := ""
	if cutIdx >= 0 {
		pathPart = tail[:cutIdx]
		suffix = tail[cutIdx:]
	}
	if pathPart == "" || !strings.Contains(strings.ToLower(pathPart), "announce") {
		return tail
	}
	scrubbed := scrubTrackerPathPasskeys(pathPart)
	if scrubbed == pathPart {
		return tail
	}
	return scrubbed + suffix
}

func scrubTrackerPathPasskeys(pathPart string) string {
	segs := strings.Split(pathPart, "/")
	changed := false
	for i, seg := range segs {
		if !isAnnounceEndpointSegment(seg) {
			continue
		}
		if i > 0 && isLikelyTrackerPasskeySegment(segs[i-1]) {
			segs[i-1] = Placeholder
			changed = true
		}
		if i+1 < len(segs) && isLikelyTrackerPasskeySegment(segs[i+1]) {
			segs[i+1] = Placeholder
			changed = true
		}
	}
	if !changed {
		return pathPart
	}
	return strings.Join(segs, "/")
}

func isAnnounceEndpointSegment(seg string) bool {
	lower := strings.ToLower(seg)
	return lower == "announce" || strings.HasPrefix(lower, "announce.")
}

func isLikelyTrackerPasskeySegment(seg string) bool {
	const minPasskeyLen = 16
	if len(seg) < minPasskeyLen || seg == Placeholder {
		return false
	}
	var digits, lower, upper, nonHexAlpha, hyphens, underscores int
	for i := range len(seg) {
		b := seg[i]
		switch {
		case b >= '0' && b <= '9':
			digits++
		case b >= 'a' && b <= 'f':
			lower++
		case b >= 'A' && b <= 'F':
			upper++
		case b >= 'g' && b <= 'z':
			lower++
			nonHexAlpha++
		case b >= 'G' && b <= 'Z':
			upper++
			nonHexAlpha++
		case b == '-':
			hyphens++
		case b == '_':
			underscores++
		default:
			return false
		}
	}
	if nonHexAlpha == 0 && underscores == 0 && (hyphens == 0 || digits > 0) {
		return true
	}
	if digits > 0 && (lower > 0 || upper > 0) {
		return true
	}
	return len(seg) >= 24 && lower >= 4 && upper >= 4
}

func splitOuterWhitespace(s string) (lead, core, trail string) {
	start := 0
	for start < len(s) && isASCIIWhitespace(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isASCIIWhitespace(s[end-1]) {
		end--
	}
	return s[:start], s[start:end], s[end:]
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\v' || b == '\f'
}

func hasAuthorityPrefix(s string) bool {
	_, _, ok := splitAuthorityPrefix(s)
	return ok
}

func splitAuthorityPrefix(s string) (prefix, rest string, hasAuth bool) {
	if schemeIdx := strings.Index(s, "://"); schemeIdx >= 0 {
		if !containsAnyByte(s[:schemeIdx], '/', '?', '#') {
			return s[:schemeIdx+3], s[schemeIdx+3:], true
		}
	}
	if strings.HasPrefix(s, "//") {
		return "//", s[2:], true
	}
	return "", s, false
}

func containsAnyByte(s string, a, b, c byte) bool {
	for i := range len(s) {
		if s[i] == a || s[i] == b || s[i] == c {
			return true
		}
	}
	return false
}

func indexAnyAuthorityEnd(s string) int {
	for i := range len(s) {
		if s[i] == '/' || s[i] == '?' || s[i] == '#' {
			return i
		}
	}
	return len(s)
}

func scrubAuthority(auth string) string {
	atIdx := strings.LastIndexByte(auth, '@')
	if atIdx < 0 {
		return auth
	}
	return Placeholder + auth[atIdx:]
}

func scrubTail(tail string, depth int) string {
	if tail == "" {
		return ""
	}
	beforeFrag, frag, hasFrag := strings.Cut(tail, "#")
	pathPart, queryPart, hasQuery := strings.Cut(beforeFrag, "?")

	var b strings.Builder
	b.Grow(len(tail))
	b.WriteString(scrubPathEmbeddedURLs(pathPart))
	if hasQuery {
		b.WriteByte('?')
		b.WriteString(scrubQueryString(queryPart, depth))
	}
	if hasFrag {
		b.WriteByte('#')
		b.WriteString(scrubFragment(frag, depth))
	}
	return b.String()
}

func scrubPathEmbeddedURLs(pathPart string) string {
	if !strings.Contains(pathPart, "://") {
		return pathPart
	}
	var b strings.Builder
	b.Grow(len(pathPart))
	for i := 0; i < len(pathPart); {
		rel := strings.Index(pathPart[i:], "://")
		if rel < 0 {
			b.WriteString(pathPart[i:])
			break
		}
		sepEnd := i + rel + 3
		b.WriteString(pathPart[i:sepEnd])
		authEnd := sepEnd + indexAnyAuthorityEnd(pathPart[sepEnd:])
		b.WriteString(scrubAuthority(pathPart[sepEnd:authEnd]))
		i = authEnd
	}
	return b.String()
}

func scrubFragment(frag string, depth int) string {
	if frag == "" {
		return ""
	}
	if left, right, hasQ := strings.Cut(frag, "?"); hasQ {
		return scrubPathEmbeddedURLs(left) + "?" + scrubQueryString(right, depth)
	}
	if strings.IndexByte(frag, '=') >= 0 {
		return scrubQueryString(frag, depth)
	}
	return scrubPathEmbeddedURLs(frag)
}

func scrubQueryString(rawQuery string, depth int) string {
	if rawQuery == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(rawQuery))
	for i := 0; i < len(rawQuery); {
		end := i
		for end < len(rawQuery) && rawQuery[end] != '&' && rawQuery[end] != ';' {
			end++
		}
		b.WriteString(scrubQueryPair(rawQuery[i:end], depth))
		if end < len(rawQuery) {
			b.WriteByte(rawQuery[end])
			i = end + 1
		} else {
			break
		}
	}
	return b.String()
}

func scrubQueryPair(pair string, depth int) string {
	if pair == "" {
		return ""
	}
	rawKey, rawVal, hasEq := strings.Cut(pair, "=")
	if !hasEq {
		return scrubQueryValue(pair, depth)
	}
	if isSensitiveRawQueryKey(rawKey) {
		return rawKey + "=" + Placeholder
	}
	return rawKey + "=" + scrubQueryValue(rawVal, depth)
}

func isSensitiveRawQueryKey(rawKey string) bool {
	if IsSensitiveQueryParam(rawKey) {
		return true
	}
	if strings.IndexByte(rawKey, '%') < 0 {
		return false
	}
	return IsSensitiveQueryParam(decodePercentLenient(rawKey, true))
}

func scrubQueryValue(rawVal string, depth int) string {
	if rawVal == "" || depth >= maxNestedURLDepth {
		return rawVal
	}
	if strings.Contains(rawVal, "://") || hasMagnetPrefix(rawVal) {
		return redactURL(rawVal, depth+1)
	}
	if strings.IndexByte(rawVal, '%') >= 0 {
		if scrubbed := scrubEncodedQueryValue(rawVal, depth); scrubbed != rawVal {
			return scrubbed
		}
	}
	if qIdx := strings.IndexByte(rawVal, '?'); qIdx >= 0 && strings.IndexByte(rawVal[qIdx+1:], '=') >= 0 {
		return rawVal[:qIdx+1] + scrubQueryString(rawVal[qIdx+1:], depth+1)
	}
	return rawVal
}

func scrubEncodedQueryValue(rawVal string, depth int) string {
	decoded := decodePercentLenient(rawVal, true)
	hasQueryAssign := strings.IndexByte(decoded, '?') >= 0 && strings.IndexByte(decoded, '=') >= 0
	if !strings.Contains(decoded, "://") && !hasMagnetPrefix(decoded) && !hasQueryAssign {
		return rawVal
	}
	redacted := redactURL(decoded, depth+1)
	if redacted == decoded {
		return rawVal
	}
	return escapeQueryPreservingPlaceholder(redacted)
}

func escapeQueryPreservingPlaceholder(s string) string {
	const encodedPlaceholder = "%5BREDACTED%5D"
	return strings.ReplaceAll(url.QueryEscape(s), encodedPlaceholder, Placeholder)
}

func hasMagnetPrefix(s string) bool {
	return len(s) >= len("magnet:?") && strings.EqualFold(s[:len("magnet:?")], "magnet:?")
}

func decodePercentLenient(s string, plusAsSpace bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '+' && plusAsSpace {
			b.WriteByte(' ')
			continue
		}
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexVal(s[i+1])
			lo, ok2 := hexVal(s[i+2])
			if ok1 && ok2 {
				b.WriteByte((hi << 4) | lo)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func hexVal(b byte) (byte, bool) {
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
