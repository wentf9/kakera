package redact

import "strings"

func Error(err error) string {
	if err == nil {
		return ""
	}
	return Text(err.Error())
}

func Text(s string) string {
	if s == "" {
		return ""
	}
	s = scrubEmbeddedURLs(s)
	s = scrubTextHeaders(s)
	s = scrubTokensAndKeyValues(s)
	return s
}

func scrubEmbeddedURLs(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		start, found := findNextURLStart(s, i)
		if !found {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i:start])
		end := scanURLSpanEnd(s, start)
		b.WriteString(TrackerURL(s[start:end]))
		i = end
	}
	return b.String()
}

func findNextURLStart(s string, from int) (int, bool) {
	best := -1
	if idx := findNextSchemeURLStart(s, from); idx >= 0 {
		best = idx
	}
	if idx := findNextMagnetStart(s, from); idx >= 0 && (best < 0 || idx < best) {
		best = idx
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

func findNextSchemeURLStart(s string, from int) int {
	rel := strings.Index(s[from:], "://")
	if rel < 0 {
		return -1
	}
	sep := from + rel
	return scanSchemeStart(s, sep, from)
}

func scanSchemeStart(s string, sep, floor int) int {
	start := sep
	for start > floor && isSchemeChar(s[start-1]) {
		start--
	}
	if start < sep && isASCIIAlpha(s[start]) {
		return start
	}
	return sep
}

func findNextMagnetStart(s string, from int) int {
	const prefix = "magnet:?"
	for i := from; i+len(prefix) <= len(s); i++ {
		if (s[i] == 'm' || s[i] == 'M') && strings.EqualFold(s[i:i+len(prefix)], prefix) {
			if i == 0 || !isIdentChar(s[i-1]) {
				return i
			}
		}
	}
	return -1
}

func scanURLSpanEnd(s string, start int) int {
	end := start
	for end < len(s) && !isURLTextTerminator(s[end]) {
		end++
	}
	return trimTrailingURLPunct(s, start, end)
}

func isURLTextTerminator(b byte) bool {
	return b <= 0x20 || b == 0x7f || b == '"' || b == '\'' || b == '`' || b == '<' || b == '>'
}

func trimTrailingURLPunct(s string, start, end int) int {
	for end > start {
		last := s[end-1]
		switch last {
		case ',', '.', ':':
			if end-1 > start && s[end-2] == '=' {
				return end
			}
			end--
		case ')':
			if !hasBalancedDelim(s[start:end], '(', ')') {
				end--
			} else {
				return end
			}
		case ']':
			if !hasBalancedDelim(s[start:end], '[', ']') {
				end--
			} else {
				return end
			}
		case '}':
			if !hasBalancedDelim(s[start:end], '{', '}') {
				end--
			} else {
				return end
			}
		default:
			return end
		}
	}
	return end
}

func hasBalancedDelim(s string, open, closeByte byte) bool {
	depth := 0
	for i := range len(s) {
		switch s[i] {
		case open:
			depth++
		case closeByte:
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func scrubTextHeaders(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		lineEnd := len(s)
		if nl := strings.IndexAny(s[i:], "\r\n"); nl >= 0 {
			lineEnd = i + nl
		}
		if lineEnd > i {
			b.WriteString(scrubSingleLineHeaders(s[i:lineEnd]))
		}
		if lineEnd < len(s) {
			b.WriteByte(s[lineEnd])
			i = lineEnd + 1
		} else {
			break
		}
	}
	return b.String()
}

func scrubSingleLineHeaders(line string) string {
	indent := 0
	for indent < len(line) && (line[indent] == ' ' || line[indent] == '\t') {
		indent++
	}
	if name, _, ok := strings.Cut(line[indent:], ":"); ok && IsSensitiveHeader(name) {
		return line[:indent] + strings.TrimRight(name, " \t") + ": " + Placeholder
	}
	return scrubInlineSensitiveHeaders(line)
}

func scrubInlineSensitiveHeaders(line string) string {
	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); {
		hdrName, hdrEnd, ok := matchInlineSensitiveHeaderAt(line, i)
		if !ok {
			b.WriteByte(line[i])
			i++
			continue
		}
		valStart := skipHorizSpace(line, hdrEnd)
		end, matched := scanInlineHeaderValueEnd(strings.ToLower(hdrName), line, valStart)
		if !matched {
			b.WriteString(line[i:hdrEnd])
			i = hdrEnd
			continue
		}
		b.WriteString(line[i:hdrEnd])
		b.WriteByte(' ')
		b.WriteString(Placeholder)
		i = end
	}
	return b.String()
}

func matchInlineSensitiveHeaderAt(s string, i int) (name string, colonEnd int, ok bool) {
	if i > 0 && isHeaderNameChar(s[i-1]) {
		return "", 0, false
	}
	if !isASCIIAlpha(s[i]) {
		return "", 0, false
	}
	j := i
	for j < len(s) && isHeaderNameChar(s[j]) {
		j++
	}
	if j >= len(s) || s[j] != ':' {
		return "", 0, false
	}
	name = s[i:j]
	if !IsSensitiveHeader(name) {
		return "", 0, false
	}
	return name, j + 1, true
}

func scanInlineHeaderValueEnd(hdrLower, s string, valStart int) (int, bool) {
	if valStart >= len(s) {
		return valStart, false
	}
	if strings.HasPrefix(s[valStart:], Placeholder) {
		return valStart + len(Placeholder), true
	}
	switch hdrLower {
	case "authorization", "proxy-authorization":
		return scanAuthSchemeValueEnd(s, valStart)
	case "cookie", "set-cookie":
		return scanInlineCookieValueEnd(s, valStart)
	default:
		return scanInlineOpaqueHeaderValueEnd(s, valStart)
	}
}

func scanAuthSchemeValueEnd(s string, start int) (int, bool) {
	schemeEnd, ok := matchAuthSchemePrefix(s, start)
	if !ok {
		return start, false
	}
	p := skipHorizSpace(s, schemeEnd)
	if p >= len(s) {
		return start, false
	}
	if end, isParams := scanAuthParamListEnd(s, p); isParams {
		return end, true
	}
	end := scanSecretTokenEnd(s, p)
	if end > p {
		return end, true
	}
	return start, false
}

func matchAuthSchemePrefix(s string, start int) (int, bool) {
	schemes := []string{
		"bearer", "basic", "digest", "token", "oauth", "negotiate", "ntlm",
		"hoba", "mutual", "vapid", "aws4-hmac-sha256", "scram-sha-256", "scram-sha-1",
	}
	for _, scheme := range schemes {
		if len(s)-start <= len(scheme) || !strings.EqualFold(s[start:start+len(scheme)], scheme) {
			continue
		}
		after := s[start+len(scheme)]
		if after == ' ' || after == '\t' {
			return start + len(scheme), true
		}
	}
	return start, false
}

func scanAuthParamListEnd(s string, start int) (int, bool) {
	end, ok := scanSingleAuthParamEnd(s, start)
	if !ok {
		return start, false
	}
	for {
		p := skipHorizSpace(s, end)
		if p >= len(s) || s[p] != ',' {
			return end, true
		}
		nextStart := skipHorizSpace(s, p+1)
		nextEnd, hasNext := scanSingleAuthParamEnd(s, nextStart)
		if !hasNext {
			return end, true
		}
		end = nextEnd
	}
}

func scanSingleAuthParamEnd(s string, start int) (int, bool) {
	if start >= len(s) || !isASCIIAlpha(s[start]) {
		return start, false
	}
	eq := start
	for eq < len(s) && isHeaderNameChar(s[eq]) {
		eq++
	}
	if eq >= len(s) || s[eq] != '=' || eq+1 >= len(s) {
		return start, false
	}
	valStart := eq + 1
	if s[valStart] == '"' || s[valStart] == '\'' {
		return scanQuotedValueEnd(s, valStart, s[valStart]), true
	}
	if s[valStart] == '=' || isSecretValueTerminator(s[valStart]) {
		return start, false
	}
	return scanSecretTokenEnd(s, valStart), true
}

func scanInlineCookieValueEnd(s string, start int) (int, bool) {
	if s[start] == '"' || s[start] == '\'' {
		return scanQuotedValueEnd(s, start, s[start]), true
	}
	end := scanCookiePairEnd(s, start)
	if end == start {
		return start, false
	}
	for {
		p := skipHorizSpace(s, end)
		if p >= len(s) || s[p] != ';' {
			return end, true
		}
		nextStart := skipHorizSpace(s, p+1)
		nextEnd := scanCookieSegmentEnd(s, nextStart)
		if nextEnd == nextStart {
			return end, true
		}
		end = nextEnd
	}
}

func scanCookiePairEnd(s string, start int) int {
	eq := start
	for eq < len(s) && !isSecretValueTerminator(s[eq]) && s[eq] != '=' {
		eq++
	}
	if eq < len(s) && s[eq] == '=' && eq+1 < len(s) && (s[eq+1] == '"' || s[eq+1] == '\'') {
		return scanQuotedValueEnd(s, eq+1, s[eq+1])
	}
	return scanSecretTokenEnd(s, start)
}

func scanCookieSegmentEnd(s string, start int) int {
	if start >= len(s) {
		return start
	}
	// RFC 6265 Expires=<HTTP-date> contains spaces and commas, so scan to ';' instead of stopping at token terminators.
	if eq := strings.IndexByte(s[start:], '='); eq > 0 {
		key := s[start : start+eq]
		if isValidCookieAttrName(key) {
			if strings.EqualFold(key, "expires") {
				return scanUntilSemiOrControl(s, start+eq+1)
			}
			return scanCookiePairEnd(s, start)
		}
	}
	end := scanSecretTokenEnd(s, start)
	if isSetCookieFlagAttr(s[start:end]) {
		return end
	}
	return start
}

func isValidCookieAttrName(name string) bool {
	for i := range len(name) {
		if !isHTTPTokenChar(name[i]) {
			return false
		}
	}
	return name != ""
}

func isSetCookieFlagAttr(tok string) bool {
	switch strings.ToLower(tok) {
	case "httponly", "secure", "partitioned":
		return true
	default:
		return false
	}
}

func scanUntilSemiOrControl(s string, start int) int {
	end := start
	for end < len(s) && s[end] > 0x1f && s[end] != 0x7f && s[end] != ';' && s[end] != '"' && s[end] != '\'' {
		end++
	}
	return end
}

func scanInlineOpaqueHeaderValueEnd(s string, start int) (int, bool) {
	if s[start] == '"' || s[start] == '\'' {
		return scanQuotedValueEnd(s, start, s[start]), true
	}
	end := scanSecretTokenEnd(s, start)
	if end > start {
		return end, true
	}
	return start, false
}

func skipHorizSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

func scrubTokensAndKeyValues(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if next, emitted, ok := matchAria2TokenAt(s, i); ok {
			b.WriteString(emitted)
			i = next
			continue
		}
		if next, emitted, ok := matchStandaloneBearerAt(s, i); ok {
			b.WriteString(emitted)
			i = next
			continue
		}
		if next, emitted, ok := matchSensitiveKeyValueAt(s, i); ok {
			b.WriteString(emitted)
			i = next
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func matchStandaloneBearerAt(s string, i int) (int, string, bool) {
	const prefix = "bearer"
	if i > 0 && isIdentChar(s[i-1]) {
		return 0, "", false
	}
	if len(s)-i <= len(prefix) || !strings.EqualFold(s[i:i+len(prefix)], prefix) {
		return 0, "", false
	}
	p := i + len(prefix)
	if s[p] != ' ' && s[p] != '\t' {
		return 0, "", false
	}
	valStart := skipHorizSpace(s, p)
	if valStart >= len(s) {
		return 0, "", false
	}
	if strings.HasPrefix(s[valStart:], Placeholder) {
		return valStart + len(Placeholder), s[i : valStart+len(Placeholder)], true
	}
	end := scanSecretTokenEnd(s, valStart)
	if end == valStart {
		return 0, "", false
	}
	return end, s[i:valStart] + Placeholder, true
}

func matchAria2TokenAt(s string, i int) (int, string, bool) {
	const prefix = "token:"
	if i > 0 && isIdentChar(s[i-1]) {
		return 0, "", false
	}
	if len(s)-i <= len(prefix) || !strings.EqualFold(s[i:i+len(prefix)], prefix) {
		return 0, "", false
	}
	valStart := i + len(prefix)
	if strings.HasPrefix(s[valStart:], Placeholder) {
		return valStart + len(Placeholder), s[i : valStart+len(Placeholder)], true
	}
	end := scanSecretTokenEnd(s, valStart)
	if end == valStart {
		return 0, "", false
	}
	return end, s[i:valStart] + Placeholder, true
}

func matchSensitiveKeyValueAt(s string, i int) (int, string, bool) {
	if i > 0 && isKeyBoundaryChar(s[i-1]) {
		return 0, "", false
	}
	if !isASCIIAlpha(s[i]) {
		return 0, "", false
	}
	keyEnd := i
	for keyEnd < len(s) && isHeaderNameChar(s[keyEnd]) {
		keyEnd++
	}
	if keyEnd >= len(s) || s[keyEnd] != '=' || !isSensitiveFreeTextKey(s[i:keyEnd]) {
		return 0, "", false
	}
	valStart := keyEnd + 1
	if valStart >= len(s) {
		return 0, "", false
	}
	if s[valStart] == '"' || s[valStart] == '\'' {
		quote := s[valStart]
		end, closed := scanQuotedValueSpan(s, valStart, quote)
		if closed {
			return end, s[i:valStart+1] + Placeholder + string(quote), true
		}
		if end == valStart+1 {
			return end, s[i:end], true
		}
		return end, s[i:valStart+1] + Placeholder, true
	}
	if strings.HasPrefix(s[valStart:], Placeholder) {
		return valStart + len(Placeholder), s[i : valStart+len(Placeholder)], true
	}
	end := scanKeyValueEnd(s, valStart)
	if end == valStart {
		return 0, "", false
	}
	return end, s[i:valStart] + Placeholder, true
}

func isSensitiveFreeTextKey(key string) bool {
	switch strings.ToLower(key) {
	case "passkey", "torrent_pass", "torrent-pass", "authkey", "auth_key", "auth-key",
		"rsskey", "rss_key", "rss-key", "dlkey", "dl_key", "dl-key",
		"token", "access_token", "access-token", "refresh_token", "refresh-token",
		"id_token", "id-token", "auth_token", "auth-token", "security_token", "security-token",
		"api_key", "api-key", "apikey", "access_key", "access-key", "secret_key", "secret-key",
		"secret", "client_secret", "client-secret", "rpc_secret", "rpc-secret",
		"password", "passwd", "pwd",
		"credential", "credentials", "authorization",
		"session", "session_id", "session-id", "sessionid",
		"ticket", "jwt", "signature",
		"x-amz-signature", "x-amz-security-token", "x-amz-credential",
		"x-goog-signature", "x-goog-credential",
		"x-oss-signature", "x-oss-security-token":
		return true
	default:
		return false
	}
}

func scanQuotedValueEnd(s string, quoteStart int, quote byte) int {
	end, _ := scanQuotedValueSpan(s, quoteStart, quote)
	return end
}

func scanQuotedValueSpan(s string, quoteStart int, quote byte) (end int, closed bool) {
	for j := quoteStart + 1; j < len(s); j++ {
		if s[j] == '\n' || s[j] == '\r' {
			return j, false
		}
		if s[j] == '\\' && j+1 < len(s) && s[j+1] != '\n' && s[j+1] != '\r' {
			j++
			continue
		}
		if s[j] == quote {
			return j + 1, true
		}
	}
	return len(s), false
}

func scanSecretTokenEnd(s string, start int) int {
	end := start
	for end < len(s) && !isSecretValueTerminator(s[end]) {
		end++
	}
	return end
}

func scanKeyValueEnd(s string, start int) int {
	end := start
	for end < len(s) && !isSecretValueTerminator(s[end]) && s[end] != '&' {
		end++
	}
	return end
}

func isSecretValueTerminator(b byte) bool {
	return b <= 0x20 || b == 0x7f || b == '"' || b == '\'' || b == '`' ||
		b == ',' || b == ';' || b == ')' || b == ']' || b == '}' || b == '<' || b == '>'
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isSchemeChar(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9') || b == '+' || b == '-' || b == '.'
}

func isHeaderNameChar(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9') || b == '-' || b == '_'
}

func isIdentChar(b byte) bool {
	return isHeaderNameChar(b)
}

func isKeyBoundaryChar(b byte) bool {
	return isHeaderNameChar(b) || b == '.'
}
