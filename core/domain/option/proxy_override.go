package option

import (
	"encoding"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

var (
	_ encoding.TextAppender    = ProxyOverride{}
	_ encoding.TextMarshaler   = ProxyOverride{}
	_ encoding.TextUnmarshaler = (*ProxyOverride)(nil)
)

const maxSOCKS5CredLen = 255

//kakera:failclosed
type ProxyOverrideKind uint8

const (
	ProxyOverrideInvalid ProxyOverrideKind = iota
	ProxyOverrideDirect
	ProxyOverrideURL
)

func (k ProxyOverrideKind) IsValid() bool {
	return k == ProxyOverrideDirect || k == ProxyOverrideURL
}

func (k ProxyOverrideKind) String() string {
	switch k {
	case ProxyOverrideDirect:
		return "direct"
	case ProxyOverrideURL:
		return "url"
	default:
		return "invalid"
	}
}

//kakera:opaque
//kakera:failclosed
type ProxyOverride struct {
	kind   ProxyOverrideKind
	rawURL string
}

func DirectProxyOverride() ProxyOverride {
	return ProxyOverride{kind: ProxyOverrideDirect}
}

func ParseProxyOverride(raw string) (ProxyOverride, error) {
	if raw == "direct" {
		return DirectProxyOverride(), nil
	}
	if err := validateProxyOverrideRaw(raw); err != nil {
		return ProxyOverride{}, err
	}
	u, err := parseAndValidateProxyURL(raw)
	if err != nil {
		return ProxyOverride{}, err
	}
	if err := validateProxyURLDetails(u, raw); err != nil {
		return ProxyOverride{}, err
	}
	return ProxyOverride{
		kind:   ProxyOverrideURL,
		rawURL: raw,
	}, nil
}

func validateProxyOverrideRaw(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: empty value", ErrInvalidProxyOverride)
	}
	if len(raw) > maxStringOptionLen {
		return fmt.Errorf("%w: exceeds %d bytes", ErrInvalidProxyOverride, maxStringOptionLen)
	}
	if hasASCIIControlChar(raw) {
		return fmt.Errorf("%w: proxy override contains control characters", ErrInvalidProxyOverride)
	}
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("%w: must not have leading or trailing whitespace", ErrInvalidProxyOverride)
	}
	if !strings.Contains(raw, "://") {
		return fmt.Errorf("%w: missing scheme", ErrInvalidProxyOverride)
	}
	return nil
}

func parseAndValidateProxyURL(raw string) (*url.URL, error) {
	rawScheme, _, _ := strings.Cut(raw, "://")
	if strings.ContainsAny(rawScheme, ":/?#@") {
		return nil, fmt.Errorf("%w: opaque or malformed proxy URL is not supported", ErrInvalidProxyOverride)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed URL", ErrInvalidProxyOverride)
	}
	if u.Opaque != "" {
		return nil, fmt.Errorf("%w: opaque proxy URL is not supported", ErrInvalidProxyOverride)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidProxyOverride, redact.Text(u.Scheme))
	}
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("%w: proxy URL must not include a path", ErrInvalidProxyOverride)
	}
	if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(raw, "#") {
		return nil, fmt.Errorf("%w: proxy URL must not include query or fragment", ErrInvalidProxyOverride)
	}
	return u, nil
}

func validateProxyURLDetails(u *url.URL, raw string) error {
	safeURL := redactProxyErrorURL(raw)
	if u.Hostname() == "" {
		return fmt.Errorf("%w: missing host in %q", ErrInvalidProxyOverride, safeURL)
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%w: empty port in %q", ErrInvalidProxyOverride, safeURL)
	}
	if port := u.Port(); port != "" {
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("%w: invalid port %q in %q", ErrInvalidProxyOverride, redact.Text(port), safeURL)
		}
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme == "socks5" || scheme == "socks5h") && u.User != nil {
		username := u.User.Username()
		password, _ := u.User.Password()
		if len(username) > maxSOCKS5CredLen || len(password) > maxSOCKS5CredLen {
			return fmt.Errorf("%w: SOCKS5 credentials exceed %d bytes in %q", ErrInvalidProxyOverride, maxSOCKS5CredLen, safeURL)
		}
	}
	return nil
}

func redactProxyErrorURL(raw string) string {
	redacted := redact.ProxyURL(raw)
	if scheme, rest, ok := strings.Cut(redacted, "://"); ok && !strings.ContainsAny(scheme, ":/?#@") {
		if atIdx := strings.LastIndexByte(rest, '@'); atIdx >= 0 {
			return scheme + "://" + redact.Placeholder + rest[atIdx:]
		}
		return redacted
	}
	if atIdx := strings.LastIndexByte(redacted, '@'); atIdx >= 0 {
		return redact.Placeholder + redacted[atIdx:]
	}
	return redacted
}

func hasASCIIControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func (p ProxyOverride) IsValid() bool {
	switch p.kind {
	case ProxyOverrideDirect:
		return p.rawURL == ""
	case ProxyOverrideURL:
		return p.rawURL != ""
	default:
		return false
	}
}

func (p ProxyOverride) Kind() ProxyOverrideKind {
	if !p.IsValid() {
		return ProxyOverrideInvalid
	}
	return p.kind
}

func (p ProxyOverride) IsDirect() bool {
	return p.kind == ProxyOverrideDirect && p.rawURL == ""
}

func (p ProxyOverride) URL() (string, bool) {
	if p.kind != ProxyOverrideURL || p.rawURL == "" {
		return "", false
	}
	return p.rawURL, true
}

func (p ProxyOverride) Equal(other ProxyOverride) bool {
	if !p.IsValid() || !other.IsValid() || p.kind != other.kind {
		return false
	}
	switch p.kind {
	case ProxyOverrideDirect:
		return true
	case ProxyOverrideURL:
		return p.rawURL == other.rawURL
	default:
		return false
	}
}

func (p ProxyOverride) Redacted() ProxyOverride {
	switch p.kind {
	case ProxyOverrideDirect:
		if p.rawURL != "" {
			return ProxyOverride{}
		}
		return p
	case ProxyOverrideURL:
		if p.rawURL == "" {
			return ProxyOverride{}
		}
		return ProxyOverride{
			kind:   ProxyOverrideURL,
			rawURL: redact.ProxyURL(p.rawURL),
		}
	default:
		return ProxyOverride{}
	}
}

func (p ProxyOverride) String() string {
	switch p.kind {
	case ProxyOverrideDirect:
		if p.rawURL != "" {
			return ""
		}
		return "direct"
	case ProxyOverrideURL:
		if p.rawURL == "" {
			return ""
		}
		return redact.ProxyURL(p.rawURL)
	default:
		return ""
	}
}

func (p ProxyOverride) AppendText(b []byte) ([]byte, error) {
	switch p.kind {
	case ProxyOverrideDirect:
		if p.rawURL != "" {
			return b, ErrInvalidProxyOverride
		}
		return append(b, "direct"...), nil
	case ProxyOverrideURL:
		if p.rawURL == "" {
			return b, ErrInvalidProxyOverride
		}
		return append(b, p.rawURL...), nil
	default:
		return b, ErrInvalidProxyOverride
	}
}

func (p ProxyOverride) MarshalText() ([]byte, error) {
	return p.AppendText(nil)
}

func (p *ProxyOverride) UnmarshalText(text []byte) error {
	if p == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseProxyOverride(string(text))
	*p = parsed
	return err
}
