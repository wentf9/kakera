package httpserver

import (
	"fmt"
	"net/http"
	"strings"
)

// DefaultCORSAllowOrigin is the default Access-Control-Allow-Origin policy.
const DefaultCORSAllowOrigin = "*"

func normalizeCORSAllowOrigin(raw string) (string, error) {
	for i := range len(raw) {
		b := raw[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return "", fmt.Errorf("%w: CORSAllowOrigin contains control characters", ErrInvalidConfig)
		}
	}
	origin := strings.TrimSpace(raw)
	if strings.ContainsRune(origin, '\t') {
		return "", fmt.Errorf("%w: CORSAllowOrigin contains control characters", ErrInvalidConfig)
	}
	return origin, nil
}

func applyCORSOrigin(w http.ResponseWriter, origin string) {
	if origin == "" {
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	if origin != "*" {
		appendVaryHeader(w.Header(), "Origin")
	}
}

func appendVaryHeader(h http.Header, token string) {
	for _, v := range h.Values("Vary") {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

func isWebSocketUpgrade(r *http.Request) bool {
	if r == nil {
		return false
	}
	return headerHasToken(r.Header, "Connection", "upgrade") &&
		headerHasToken(r.Header, "Upgrade", "websocket")
}

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
