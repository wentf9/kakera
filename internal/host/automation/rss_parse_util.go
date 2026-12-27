package automation

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

func computeRSSLinkHash(dlURL, link string) string {
	target := dlURL
	if target == "" {
		target = link
	}
	canon := canonicalizeRSSURL(target)
	if canon == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:])
}

func canonicalizeRSSURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if isMagnetURI(trimmed) {
		if ih, ok := task.ParseMagnetInfoHash(trimmed); ok {
			return "magnet:?xt=urn:btih:" + ih.String()
		}
		return "magnet:" + trimmed[len("magnet:"):]
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" {
		return trimmed
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	hostPort := host
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		hostPort = "[" + host + "]"
	}
	if port != "" {
		hostPort += ":" + port
	}
	u.Scheme = scheme
	u.Host = hostPort
	u.Fragment = ""
	if u.RawQuery != "" {
		u.RawQuery = canonicalizeRSSQuery(u.RawQuery)
	}
	return u.String()
}

func canonicalizeRSSQuery(rawQuery string) string {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawQuery
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vals := slices.Clone(q[k])
		sort.Strings(vals)
		for _, v := range vals {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String()
}

func buildRSSItemKey(guid string, ih task.InfoHash, linkHash, title string, pubAt time.Time) string {
	if clean := sanitizeRSSKeyValue(guid); clean != "" {
		if len(clean) <= maxRSSItemKeyBytes {
			return clean
		}
		sum := sha256.Sum256([]byte(clean))
		return "guid:" + hex.EncodeToString(sum[:])
	}
	if ih.IsValid() {
		return "btih:" + ih.String()
	}
	if linkHash != "" {
		return "link:" + linkHash
	}
	h := sha256.New()
	_, _ = h.Write([]byte(title))
	_, _ = h.Write([]byte{0})
	if !pubAt.IsZero() {
		_, _ = h.Write([]byte(strconv.FormatInt(pubAt.UTC().UnixMilli(), 10)))
	}
	return "title:" + hex.EncodeToString(h.Sum(nil))
}

func sanitizeRSSKeyValue(raw string) string {
	if raw == "" {
		return ""
	}
	redacted := redactRSSIdentifier(raw)
	return strings.TrimSpace(stripASCIIControlChars(redacted))
}

func redactRSSIdentifier(raw string) string {
	if strings.Contains(raw, "://") || isMagnetURI(raw) {
		return redact.URL(raw)
	}
	return redact.Text(raw)
}

func stripASCIIControlChars(s string) string {
	if !hasASCIIControlChar(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		if s[i] >= 0x20 && s[i] != 0x7f {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func stripNULBytes(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

func parsePositiveInt64(raw string) int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func parseRSSDate(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}
	layouts := [...]string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		time.RFC3339Nano,
		time.RFC3339,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2 Jan 2006 15:04:05 -0700",
		"2 Jan 2006 15:04:05 MST",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			utc := parsed.UTC()
			if utc.UnixMilli() < 0 {
				return time.Time{}
			}
			return utc
		}
	}
	return time.Time{}
}

func appendCleanedStrings(dst, src []string) []string {
	for _, s := range src {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			dst = append(dst, trimmed)
		}
	}
	return dst
}

func dedupeStringsPreserveOrder(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func rssCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "latin1", "latin-1", "windows-1252":
		return &latin1Reader{r: input}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported XML charset %q", ErrInvalidArgument, redact.Text(charset))
	}
}

type latin1Reader struct {
	r   io.Reader
	buf []byte
	err error
}

func (l *latin1Reader) Read(p []byte) (int, error) {
	if len(l.buf) > 0 {
		n := copy(p, l.buf)
		l.buf = l.buf[n:]
		if len(l.buf) == 0 && l.err != nil {
			err := l.err
			l.err = nil
			return n, err
		}
		return n, nil
	}
	if l.err != nil {
		err := l.err
		l.err = nil
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	raw := make([]byte, max(len(p)/2, 1))
	n, err := l.r.Read(raw)
	if n == 0 {
		return 0, err
	}
	var out bytes.Buffer
	out.Grow(n * 2)
	for _, b := range raw[:n] {
		var enc [utf8.UTFMax]byte
		sz := utf8.EncodeRune(enc[:], rune(b))
		out.Write(enc[:sz])
	}
	encoded := out.Bytes()
	copied := copy(p, encoded)
	if copied < len(encoded) {
		l.buf = slices.Clone(encoded[copied:])
		l.err = err
		return copied, nil
	}
	return copied, err
}
