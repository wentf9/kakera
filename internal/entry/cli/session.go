package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	MaxSessionFileBytes = 16 * mib
	maxSessionKeyLen    = 64
	sessionKeyPause     = "pause"
	sessionKeyHeader    = "header"
)

type SessionEntry struct {
	URIs    []string
	Options map[string][]string
	Paused  bool
	Line    int
}

func (e SessionEntry) ToAria2OptionMap() map[string]any {
	if len(e.Options) == 0 {
		return nil
	}
	out := make(map[string]any, len(e.Options))
	for k, vals := range e.Options {
		if len(vals) == 0 {
			continue
		}
		if k == sessionKeyHeader {
			out[k] = slices.Clone(vals)
			continue
		}
		out[k] = vals[len(vals)-1]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func ParseAria2Session(r io.Reader) ([]SessionEntry, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil session reader", ErrInvalidSession)
	}
	raw, err := readBoundedSession(r)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	raw = stripUTF8BOM(raw)
	lines := splitSessionLines(string(raw))

	var entries []SessionEntry
	for idx, line := range lines {
		lineNum := idx + 1
		if err := validateSessionLineChars(lineNum, line); err != nil {
			return nil, err
		}
		trimmedLeft := strings.TrimLeft(line, " \t")
		if trimmedLeft == "" || strings.HasPrefix(trimmedLeft, "#") {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if len(entries) == 0 {
				return nil, fmt.Errorf("%w: line %d: orphan option line before any URI", ErrInvalidSession, lineNum)
			}
			if err := parseSessionOptionLine(lineNum, trimmedLeft, &entries[len(entries)-1]); err != nil {
				return nil, err
			}
			continue
		}
		uris, err := parseSessionURILine(lineNum, line)
		if err != nil {
			return nil, err
		}
		entries = append(entries, SessionEntry{
			URIs: uris,
			Line: lineNum,
		})
	}
	return entries, nil
}

func readBoundedSession(r io.Reader) ([]byte, error) {
	limited := io.LimitReader(r, MaxSessionFileBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("%w: read session: %s", ErrInvalidSession, redact.Text(err.Error()))
	}
	if len(data) > MaxSessionFileBytes {
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrSessionTooLarge, MaxSessionFileBytes)
	}
	return data, nil
}

func stripUTF8BOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

func splitSessionLines(content string) []string {
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

func validateSessionLineChars(lineNum int, line string) error {
	if !utf8.ValidString(line) {
		return fmt.Errorf("%w: line %d: invalid UTF-8 sequence", ErrInvalidSession, lineNum)
	}
	for i := range len(line) {
		b := line[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return fmt.Errorf("%w: line %d: contains forbidden control character 0x%02x", ErrInvalidSession, lineNum, b)
		}
	}
	return nil
}

func parseSessionURILine(lineNum int, line string) ([]string, error) {
	var uris []string
	for part := range strings.SplitSeq(line, "\t") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			continue
		}
		if err := validateSessionURI(lineNum, tok); err != nil {
			return nil, err
		}
		uris = append(uris, tok)
	}
	if len(uris) == 0 {
		return nil, fmt.Errorf("%w: line %d: empty URI line", ErrInvalidSession, lineNum)
	}
	return uris, nil
}

func validateSessionURI(lineNum int, raw string) error {
	if strings.ContainsAny(raw, " \t") {
		return fmt.Errorf("%w: line %d: URI %q must not contain whitespace", ErrInvalidSession, lineNum, redact.URL(raw))
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: line %d: invalid URI %q", ErrInvalidSession, lineNum, redact.URL(raw))
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "magnet":
		if u.Opaque != "" || strings.TrimSpace(u.RawQuery) == "" {
			return fmt.Errorf("%w: line %d: invalid magnet URI %q", ErrInvalidSession, lineNum, redact.URL(raw))
		}
		return nil
	case "http", "https", "ftp", "ftps", "sftp":
		if u.Opaque != "" || u.Hostname() == "" {
			return fmt.Errorf("%w: line %d: invalid URI %q", ErrInvalidSession, lineNum, redact.URL(raw))
		}
		if port := u.Port(); port != "" {
			portNum, convErr := strconv.Atoi(port)
			if convErr != nil || portNum < 1 || portNum > 65535 {
				return fmt.Errorf("%w: line %d: invalid port in URI %q", ErrInvalidSession, lineNum, redact.URL(raw))
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: line %d: unsupported or missing URI scheme in %q", ErrInvalidSession, lineNum, redact.URL(raw))
	}
}

func parseSessionOptionLine(lineNum int, trimmed string, entry *SessionEntry) error {
	rawKey, rawVal, hasEq := strings.Cut(trimmed, "=")
	if !hasEq {
		return fmt.Errorf("%w: line %d: malformed option line (expected key=value)", ErrInvalidSession, lineNum)
	}
	key := strings.TrimSpace(rawKey)
	if !isSessionOptionKey(key) {
		return fmt.Errorf("%w: line %d: invalid option key %q", ErrInvalidSession, lineNum, redact.Text(key))
	}
	val := strings.TrimSpace(rawVal)
	switch key {
	case sessionKeyPause:
		switch val {
		case "true":
			entry.Paused = true
			return nil
		case "false":
			entry.Paused = false
			return nil
		default:
			return fmt.Errorf("%w: line %d: invalid pause value %q (expected true or false)", ErrInvalidSession, lineNum, redact.Text(val))
		}
	case sessionKeyHeader:
		name, _, hasColon := strings.Cut(val, ":")
		if !hasColon || !isSessionHeaderName(strings.TrimSpace(name)) {
			return fmt.Errorf("%w: line %d: invalid header option (expected \"Name: value\")", ErrInvalidSession, lineNum)
		}
		if entry.Options == nil {
			entry.Options = make(map[string][]string)
		}
		entry.Options[sessionKeyHeader] = append(entry.Options[sessionKeyHeader], val)
		return nil
	default:
		if entry.Options == nil {
			entry.Options = make(map[string][]string)
		}
		entry.Options[key] = []string{val}
		return nil
	}
}

func isSessionOptionKey(k string) bool {
	if k == "" || len(k) > maxSessionKeyLen || k[0] == '-' {
		return false
	}
	for i := range len(k) {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func isSessionHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0 {
			continue
		}
		return false
	}
	return true
}
