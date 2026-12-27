package sys

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
)

var _ ports.ProxyRouter = (*StaticProxyRouter)(nil)

const maxSOCKS5CredLen = 255

func ParseProxyTarget(raw string) (ports.ProxyTarget, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return ports.ProxyTarget{}, fmt.Errorf("%w: proxy URL contains control characters", ErrInvalidProxyURL)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ports.ProxyTarget{Kind: ports.ProxyKindDirect}, nil
	}
	if !strings.Contains(trimmed, "://") {
		return ports.ProxyTarget{}, fmt.Errorf("%w: missing scheme in %q", ErrInvalidProxyURL, redact.ProxyURL(trimmed))
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		reason := "malformed URL"
		if uErr, ok := errors.AsType[*url.Error](err); ok && uErr.Err != nil {
			reason = redact.Text(uErr.Err.Error())
		}
		return ports.ProxyTarget{}, fmt.Errorf("%w: %s: %s", ErrInvalidProxyURL, redact.ProxyURL(trimmed), reason)
	}
	kind, defaultPort, err := parseProxyScheme(u.Scheme, trimmed)
	if err != nil {
		return ports.ProxyTarget{}, err
	}
	if err := validateProxyURLComponents(u, trimmed); err != nil {
		return ports.ProxyTarget{}, err
	}
	addr, err := normalizeProxyAddress(u, defaultPort, trimmed)
	if err != nil {
		return ports.ProxyTarget{}, err
	}
	username, pwBox, err := extractProxyCredentials(u.User, kind)
	if err != nil {
		return ports.ProxyTarget{}, err
	}
	return ports.ProxyTarget{
		Kind:     kind,
		Address:  addr,
		Username: username,
		Password: pwBox,
	}, nil
}

func parseProxyScheme(scheme, raw string) (ports.ProxyKind, string, error) {
	switch strings.ToLower(scheme) {
	case "":
		return ports.ProxyKindInvalid, "", fmt.Errorf("%w: missing scheme in %q", ErrInvalidProxyURL, redact.ProxyURL(raw))
	case "http":
		return ports.ProxyKindHTTP, "80", nil
	case "https":
		return ports.ProxyKindHTTPS, "443", nil
	case "socks5", "socks5h":
		return ports.ProxyKindSOCKS5, "1080", nil
	default:
		return ports.ProxyKindInvalid, "", fmt.Errorf("%w: %q", ErrUnsupportedProxyScheme, redact.Text(scheme))
	}
}

func validateProxyURLComponents(u *url.URL, raw string) error {
	if u.Opaque != "" {
		return fmt.Errorf("%w: opaque proxy URL %q is not supported", ErrInvalidProxyURL, redact.ProxyURL(raw))
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("%w: proxy URL %q must not include a path", ErrInvalidProxyURL, redact.ProxyURL(raw))
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: proxy URL %q must not include query or fragment", ErrInvalidProxyURL, redact.ProxyURL(raw))
	}
	return nil
}

func normalizeProxyAddress(u *url.URL, defaultPort, raw string) (string, error) {
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("%w: missing host in %q", ErrInvalidProxyURL, redact.ProxyURL(raw))
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return "", fmt.Errorf("%w: invalid port %q in %q", ErrInvalidProxyURL, redact.Text(port), redact.ProxyURL(raw))
	}
	return net.JoinHostPort(host, strconv.Itoa(portNum)), nil
}

func extractProxyCredentials(user *url.Userinfo, kind ports.ProxyKind) (string, secret.Box, error) {
	if user == nil {
		return "", secret.None(), nil
	}
	username := user.Username()
	pwBox := secret.None()
	if pw, hasPW := user.Password(); hasPW {
		pwBox = secret.New(pw)
	}
	if kind == ports.ProxyKindSOCKS5 {
		if len(username) > maxSOCKS5CredLen || pwBox.Len() > maxSOCKS5CredLen {
			return "", secret.None(), fmt.Errorf("%w: SOCKS5 credentials exceed %d bytes", ErrSOCKS5Auth, maxSOCKS5CredLen)
		}
	}
	return username, pwBox, nil
}

//kakera:opaque
//kakera:failclosed
type StaticProxyRouter struct {
	mu      sync.RWMutex
	valid   bool
	closed  bool
	target  ports.ProxyTarget
	noProxy noProxyMatcher
}

func NewStaticProxyRouter(rawProxy string, noProxy []string) (*StaticProxyRouter, error) {
	target, err := ParseProxyTarget(rawProxy)
	if err != nil {
		return nil, err
	}
	router, err := NewStaticProxyRouterFromTarget(target, noProxy)
	if err != nil {
		return nil, err
	}
	return router, nil
}

func NewStaticProxyRouterFromTarget(target ports.ProxyTarget, noProxy []string) (*StaticProxyRouter, error) {
	if !target.IsValid() {
		return nil, fmt.Errorf("%w: invalid proxy target", ErrInvalidProxyURL)
	}
	matcher, err := compileNoProxy(noProxy)
	if err != nil {
		return nil, err
	}
	return &StaticProxyRouter{
		valid:   true,
		target:  target,
		noProxy: matcher,
	}, nil
}

func (r *StaticProxyRouter) IsValid() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.valid && !r.closed
}

func (r *StaticProxyRouter) Route(ctx context.Context, targetURL string) (ports.ProxyTarget, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ports.ProxyTarget{}, err
		}
	}
	if r == nil {
		return ports.ProxyTarget{}, ErrRouterClosed
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.valid || r.closed {
		return ports.ProxyTarget{}, ErrRouterClosed
	}
	if r.target.Kind == ports.ProxyKindDirect {
		return r.target, nil
	}
	host, port, addr, hasAddr, err := extractTargetEndpoint(targetURL)
	if err != nil {
		return ports.ProxyTarget{}, err
	}
	if r.noProxy.matches(host, port, addr, hasAddr) {
		return ports.ProxyTarget{Kind: ports.ProxyKindDirect}, nil
	}
	return r.target, nil
}

func (r *StaticProxyRouter) Update(target ports.ProxyTarget, noProxy []string) error {
	if r == nil {
		return ErrRouterClosed
	}
	if !target.IsValid() {
		return fmt.Errorf("%w: invalid proxy target", ErrInvalidProxyURL)
	}
	matcher, err := compileNoProxy(noProxy)
	if err != nil {
		return err
	}
	if target.Kind == ports.ProxyKindDirect {
		target = ports.ProxyTarget{Kind: ports.ProxyKindDirect}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.valid || r.closed {
		return ErrRouterClosed
	}
	r.target = target
	r.noProxy = matcher
	return nil
}

func (r *StaticProxyRouter) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.valid = false
	r.target = ports.ProxyTarget{}
	return nil
}

type noProxyIPRule struct {
	addr netip.Addr
	port string
}

type noProxyHostRule struct {
	host       string
	suffixOnly bool
	port       string
}

type noProxyMatcher struct {
	matchAll bool
	cidrs    []netip.Prefix
	ips      []noProxyIPRule
	hosts    []noProxyHostRule
}

func NormalizeNoProxyEntries(entries []string) []string {
	var normalized []string
	for _, rawEntry := range entries {
		for part := range strings.SplitSeq(rawEntry, ",") {
			token := strings.TrimSpace(part)
			if token == "" {
				continue
			}
			normalized = append(normalized, token)
		}
	}
	return normalized
}

func ValidateNoProxy(entries []string) error {
	_, err := compileNoProxy(entries)
	return err
}

func compileNoProxy(entries []string) (noProxyMatcher, error) {
	var m noProxyMatcher
	for _, token := range NormalizeNoProxyEntries(entries) {
		if err := addNoProxyToken(&m, token); err != nil {
			return noProxyMatcher{}, err
		}
	}
	return m, nil
}

func addNoProxyToken(m *noProxyMatcher, token string) error {
	if hasASCIIControlChar(token) {
		return fmt.Errorf("%w: invalid no_proxy entry %q", ErrInvalidProxyURL, redact.Text(token))
	}
	if token == "*" {
		m.matchAll = true
		return nil
	}
	if strings.Contains(token, "/") {
		prefix, err := netip.ParsePrefix(token)
		if err != nil {
			return fmt.Errorf("%w: invalid no_proxy CIDR %q", ErrInvalidProxyURL, redact.Text(token))
		}
		m.cidrs = append(m.cidrs, normalizePrefix(prefix))
		return nil
	}
	if addr, err := netip.ParseAddr(token); err == nil {
		m.ips = append(m.ips, noProxyIPRule{addr: addr.Unmap()})
		return nil
	}
	host, port, err := splitNoProxyHostPort(token)
	if err != nil {
		return err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		m.ips = append(m.ips, noProxyIPRule{addr: addr.Unmap(), port: port})
		return nil
	}
	rule, err := buildHostRule(host, port, token)
	if err != nil {
		return err
	}
	m.hosts = append(m.hosts, rule)
	return nil
}

func normalizePrefix(p netip.Prefix) netip.Prefix {
	addr := p.Addr()
	if addr.Is4In6() {
		unmapped := addr.Unmap()
		bits := p.Bits() - 96
		if bits < 0 {
			bits = 0
		}
		return netip.PrefixFrom(unmapped, bits).Masked()
	}
	return p.Masked()
}

func splitNoProxyHostPort(token string) (string, string, error) {
	if strings.HasPrefix(token, "[") && strings.HasSuffix(token, "]") {
		return token[1 : len(token)-1], "", nil
	}
	if strings.Contains(token, ":") {
		host, port, err := net.SplitHostPort(token)
		if err != nil {
			return "", "", fmt.Errorf("%w: invalid no_proxy entry %q", ErrInvalidProxyURL, redact.Text(token))
		}
		if port != "" {
			n, convErr := strconv.Atoi(port)
			if convErr != nil || n < 1 || n > 65535 {
				return "", "", fmt.Errorf("%w: invalid no_proxy port in %q", ErrInvalidProxyURL, redact.Text(token))
			}
			port = strconv.Itoa(n)
		}
		return host, port, nil
	}
	return token, "", nil
}

func buildHostRule(host, port, rawToken string) (noProxyHostRule, error) {
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	suffixOnly := false
	switch {
	case strings.HasPrefix(lower, "*."):
		lower = lower[2:]
		suffixOnly = true
	case strings.HasPrefix(lower, "."):
		lower = lower[1:]
		suffixOnly = true
	}
	if lower == "" || strings.Contains(lower, " ") || hasASCIIControlChar(lower) {
		return noProxyHostRule{}, fmt.Errorf("%w: invalid no_proxy host %q", ErrInvalidProxyURL, redact.Text(rawToken))
	}
	return noProxyHostRule{host: lower, suffixOnly: suffixOnly, port: port}, nil
}

func hasASCIIControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func extractTargetEndpoint(targetURL string) (host, port string, addr netip.Addr, hasAddr bool, err error) {
	trimmed := strings.TrimSpace(targetURL)
	if trimmed == "" {
		return "", "", netip.Addr{}, false, fmt.Errorf("%w: empty target URL", ErrInvalidTargetAddr)
	}
	if strings.Contains(trimmed, "://") {
		u, parseErr := url.Parse(trimmed)
		if parseErr != nil || u.Hostname() == "" {
			return "", "", netip.Addr{}, false, fmt.Errorf("%w: %q", ErrInvalidTargetAddr, redact.URL(trimmed))
		}
		host = strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		port = u.Port()
		if port == "" {
			port = defaultPortForScheme(u.Scheme)
		}
	} else {
		h, p, splitErr := splitTargetHostPort(trimmed)
		if splitErr != nil {
			return "", "", netip.Addr{}, false, splitErr
		}
		host = strings.ToLower(strings.TrimSuffix(h, "."))
		port = p
	}
	if parsed, parseErr := netip.ParseAddr(host); parseErr == nil {
		return host, port, parsed.Unmap(), true, nil
	}
	return host, port, netip.Addr{}, false, nil
}

func splitTargetHostPort(raw string) (string, string, error) {
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		return raw[1 : len(raw)-1], "", nil
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		return addr.Unmap().String(), "", nil
	}
	if strings.Contains(raw, ":") {
		h, p, err := net.SplitHostPort(raw)
		if err != nil || h == "" {
			return "", "", fmt.Errorf("%w: %q", ErrInvalidTargetAddr, redact.Text(raw))
		}
		return h, p, nil
	}
	return raw, "", nil
}

func defaultPortForScheme(scheme string) string {
	switch strings.ToLower(scheme) {
	case "http", "ws":
		return "80"
	case "https", "wss":
		return "443"
	default:
		return ""
	}
}

func (m noProxyMatcher) matches(host, port string, addr netip.Addr, hasAddr bool) bool {
	if m.matchAll {
		return true
	}
	if hasAddr {
		for _, prefix := range m.cidrs {
			if prefix.Contains(addr) {
				return true
			}
		}
		for _, rule := range m.ips {
			if rule.addr == addr && (rule.port == "" || rule.port == port) {
				return true
			}
		}
		return false
	}
	for _, rule := range m.hosts {
		if rule.port != "" && rule.port != port {
			continue
		}
		if !rule.suffixOnly && host == rule.host {
			return true
		}
		if strings.HasSuffix(host, "."+rule.host) {
			return true
		}
	}
	return false
}
