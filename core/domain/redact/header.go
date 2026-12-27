package redact

import "strings"

func IsSensitiveHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "authorization",
		"proxy-authorization",
		"cookie",
		"set-cookie",
		"x-api-key",
		"x-auth-token",
		"x-access-token",
		"x-session-token",
		"x-csrf-token",
		"x-xsrf-token",
		"x-amz-security-token",
		"x-secret",
		"x-rpc-secret":
		return true
	default:
		return false
	}
}

func HeaderValue(name, value string) string {
	if IsSensitiveHeader(name) {
		return Placeholder
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "referer", "referrer", "location", "origin":
		return URL(value)
	default:
		return Text(value)
	}
}

func Headers(headers map[string][]string) map[string][]string {
	if headers == nil {
		return nil
	}
	out := make(map[string][]string, len(headers))
	for k, vals := range headers {
		if vals == nil {
			out[k] = nil
			continue
		}
		cp := make([]string, len(vals))
		for i, v := range vals {
			cp[i] = HeaderValue(k, v)
		}
		out[k] = cp
	}
	return out
}

func HeaderLine(line string) string {
	name, rawVal, ok := strings.Cut(line, ":")
	trimmedName := strings.TrimSpace(name)
	if !ok || !isValidHeaderName(trimmedName) {
		return Text(line)
	}
	trimmedVal := strings.TrimSpace(rawVal)
	redacted := HeaderValue(trimmedName, trimmedVal)
	if !IsSensitiveHeader(trimmedName) && redacted == trimmedVal {
		return line
	}
	return strings.TrimRight(name, " \t") + ": " + redacted
}

func isValidHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		if !isHTTPTokenChar(name[i]) {
			return false
		}
	}
	return true
}

func isHTTPTokenChar(b byte) bool {
	if isASCIIAlpha(b) || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func HeaderSlice(lines []string) []string {
	if lines == nil {
		return nil
	}
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = HeaderLine(line)
	}
	return out
}
