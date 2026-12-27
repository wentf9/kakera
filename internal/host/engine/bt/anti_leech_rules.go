package bt

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/anacrolix/torrent"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const regexPatternPrefix = "re:"

type compiledPattern struct {
	raw    string
	bytes  []byte
	lower  string
	regexp *regexp.Regexp
}

func (p compiledPattern) matchPeerID(rawPeerID [20]byte) bool {
	if p.regexp != nil {
		return p.regexp.Match(rawPeerID[:])
	}
	return bytes.HasPrefix(rawPeerID[:], p.bytes)
}

func (p compiledPattern) matchClientName(clientName, lowerClientName string) bool {
	if p.regexp != nil {
		return p.regexp.MatchString(clientName)
	}
	return strings.Contains(lowerClientName, p.lower)
}

type compiledAntiLeechRules struct {
	useBuiltin         bool
	allowedCIDRs       []netip.Prefix
	blockedCIDRs       []netip.Prefix
	allowedPeerIDs     []compiledPattern
	blockedPeerIDs     []compiledPattern
	allowedClientNames []compiledPattern
	blockedClientNames []compiledPattern
}

func matchBuiltinPeerID(rawPeerID [20]byte) (bool, string) {
	prefixes := [...]string{
		"-XL",
		"-SD",
		"-XF",
		"-QD",
		"-DL",
		"-BD",
		"-BN",
		"-FG",
		"-HP",
		"-DT",
		"caca0",
	}
	for _, prefix := range prefixes {
		if bytes.HasPrefix(rawPeerID[:], []byte(prefix)) {
			return true, "builtin:" + prefix
		}
	}
	return false, ""
}

func matchBuiltinClientName(lowerClientName string) (bool, string) {
	substrings := [...]string{
		"xunlei",
		"thunder",
		"qqdownload",
		"xuanfeng",
		"baidu",
		"flashget",
		"xfplay",
		"taipei-torrent",
		"ghostleech",
		"dt/torrent",
	}
	for _, sub := range substrings {
		if strings.Contains(lowerClientName, sub) {
			return true, "builtin:" + sub
		}
	}
	return false, ""
}

func (r *compiledAntiLeechRules) matchesAllowedAddr(addr netip.Addr) bool {
	if r == nil || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, p := range r.allowedCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (r *compiledAntiLeechRules) matchesBlockedAddr(addr netip.Addr) bool {
	if r == nil || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, p := range r.blockedCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (r *compiledAntiLeechRules) prefixCoveredByAllowed(p netip.Prefix) bool {
	if r == nil || !p.IsValid() {
		return false
	}
	p = unmapPrefix(p)
	for _, allowed := range r.allowedCIDRs {
		if allowed.Contains(p.Addr()) && allowed.Bits() <= p.Bits() {
			return true
		}
	}
	return false
}

func (r *compiledAntiLeechRules) isAddrExempt(addr netip.Addr, ignorePrivate bool) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	if ignorePrivate && isPrivateOrLocal(addr) {
		return true
	}
	return r.matchesAllowedAddr(addr)
}

func (r *compiledAntiLeechRules) matchesAllowedPeerID(rawPeerID [20]byte) bool {
	if r == nil {
		return false
	}
	for _, p := range r.allowedPeerIDs {
		if p.matchPeerID(rawPeerID) {
			return true
		}
	}
	return false
}

func (r *compiledAntiLeechRules) matchesAllowedClientName(clientName string) bool {
	if r == nil || clientName == "" {
		return false
	}
	lower := strings.ToLower(clientName)
	for _, p := range r.allowedClientNames {
		if p.matchClientName(clientName, lower) {
			return true
		}
	}
	return false
}

func (r *compiledAntiLeechRules) matchPeerID(rawPeerID [20]byte) (bool, string) {
	if r == nil || r.matchesAllowedPeerID(rawPeerID) {
		return false, ""
	}
	var zeroPeerID [20]byte
	if r.useBuiltin && rawPeerID != zeroPeerID {
		if matched, rule := matchBuiltinPeerID(rawPeerID); matched {
			return true, rule
		}
	}
	for _, p := range r.blockedPeerIDs {
		if p.matchPeerID(rawPeerID) {
			return true, p.raw
		}
	}
	return false, ""
}

func (r *compiledAntiLeechRules) matchClientName(clientName string) (bool, string) {
	if r == nil || clientName == "" || r.matchesAllowedClientName(clientName) {
		return false, ""
	}
	lower := strings.ToLower(clientName)
	if r.useBuiltin {
		if matched, rule := matchBuiltinClientName(lower); matched {
			return true, rule
		}
	}
	for _, p := range r.blockedClientNames {
		if p.matchClientName(clientName, lower) {
			return true, p.raw
		}
	}
	return false, ""
}

func compileCIDRList(field string, raw []string) ([]string, []netip.Prefix, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	if len(raw) > maxAntiLeechCIDRs {
		return nil, nil, fmt.Errorf("%w: %w: anti_leech.%s exceeds %d entries", ErrInvalidConfig, ports.ErrInvalidArgument, field, maxAntiLeechCIDRs)
	}
	norm := make([]string, len(raw))
	prefixes := make([]netip.Prefix, len(raw))
	for i, s := range raw {
		p, err := parseConfigCIDR(s)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w: anti_leech.%s[%d]: %s", ErrInvalidConfig, ports.ErrInvalidArgument, field, i, redact.Error(err))
		}
		prefixes[i] = p
		norm[i] = p.String()
	}
	return norm, prefixes, nil
}

func compilePeerIDPatterns(field string, raw []string) ([]string, []compiledPattern, error) {
	return compilePatternList(field, raw, false)
}

func compileClientNamePatterns(field string, raw []string) ([]string, []compiledPattern, error) {
	return compilePatternList(field, raw, true)
}

func compilePatternList(field string, raw []string, lowerLiteral bool) ([]string, []compiledPattern, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	if len(raw) > maxAntiLeechPatterns {
		return nil, nil, fmt.Errorf("%w: %w: anti_leech.%s exceeds %d entries", ErrInvalidConfig, ports.ErrInvalidArgument, field, maxAntiLeechPatterns)
	}
	compiled := make([]compiledPattern, len(raw))
	for i, s := range raw {
		pat, err := compileSinglePattern(s, lowerLiteral)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w: anti_leech.%s[%d]: %s", ErrInvalidConfig, ports.ErrInvalidArgument, field, i, redact.Error(err))
		}
		compiled[i] = pat
	}
	return slices.Clone(raw), compiled, nil
}

func compileSinglePattern(s string, lowerLiteral bool) (compiledPattern, error) {
	if s == "" || strings.TrimSpace(s) == "" || hasControlChars(s) {
		return compiledPattern{}, fmt.Errorf("%w: %w: pattern is empty or contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if len(s) > maxAntiLeechPatternBytes {
		return compiledPattern{}, fmt.Errorf("%w: %w: pattern exceeds %d bytes", ErrInvalidConfig, ports.ErrInvalidArgument, maxAntiLeechPatternBytes)
	}
	if expr, isRegex := strings.CutPrefix(s, regexPatternPrefix); isRegex {
		if expr == "" {
			return compiledPattern{}, fmt.Errorf("%w: %w: empty regex pattern", ErrInvalidConfig, ports.ErrInvalidArgument)
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return compiledPattern{}, fmt.Errorf("%w: %w: invalid regex pattern: %s", ErrInvalidConfig, ports.ErrInvalidArgument, redact.Error(err))
		}
		return compiledPattern{raw: s, regexp: re}, nil
	}
	if lowerLiteral {
		return compiledPattern{raw: s, lower: strings.ToLower(s)}, nil
	}
	return compiledPattern{raw: s, bytes: []byte(s)}, nil
}

func parseConfigCIDR(raw string) (netip.Prefix, error) {
	if err := validateIPOrCIDRInput(raw); err != nil {
		return netip.Prefix{}, err
	}
	if strings.ContainsRune(raw, '/') {
		p, err := netip.ParsePrefix(raw)
		if err != nil || !p.IsValid() {
			return netip.Prefix{}, fmt.Errorf("%w: %w: invalid CIDR %q", ErrInvalidConfig, ports.ErrInvalidArgument, redact.Text(raw))
		}
		return unmapPrefix(p), nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || !addr.IsValid() || addr.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("%w: %w: invalid IP %q", ErrInvalidConfig, ports.ErrInvalidArgument, redact.Text(raw))
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()).Masked(), nil
}

func parseManualBanPrefix(raw string) (prefix netip.Prefix, inputAddr netip.Addr, isSingleHost bool, err error) {
	if err := validateIPOrCIDRInput(raw); err != nil {
		return netip.Prefix{}, netip.Addr{}, false, err
	}
	if !strings.ContainsRune(raw, '/') {
		addr, parseErr := netip.ParseAddr(raw)
		if parseErr != nil || !addr.IsValid() || addr.Zone() != "" {
			return netip.Prefix{}, netip.Addr{}, false, fmt.Errorf("%w: %w: invalid manual ban IP %q", ErrInvalidConfig, ports.ErrInvalidArgument, redact.Text(raw))
		}
		addr = addr.Unmap().WithZone("")
		return banPrefix(addr), addr, true, nil
	}
	p, parseErr := netip.ParsePrefix(raw)
	if parseErr != nil || !p.IsValid() {
		return netip.Prefix{}, netip.Addr{}, false, fmt.Errorf("%w: %w: invalid manual ban prefix %q", ErrInvalidConfig, ports.ErrInvalidArgument, redact.Text(raw))
	}
	return normalizeManualBanCIDR(p)
}

func normalizeManualBanCIDR(p netip.Prefix) (netip.Prefix, netip.Addr, bool, error) {
	addr := p.Addr()
	if addr.Is4In6() {
		if p.Bits() < 96 || p.Bits()-96 != 32 {
			return netip.Prefix{}, netip.Addr{}, false, fmt.Errorf(
				"%w: %w: manual ban only supports IPv4 /32 or IPv6 /64-/128; use blocked_cidrs for broader ranges",
				ErrInvalidConfig, ports.ErrInvalidArgument,
			)
		}
		unmapped := addr.Unmap()
		return netip.PrefixFrom(unmapped, 32).Masked(), unmapped, true, nil
	}
	if addr.Is4() {
		if p.Bits() != 32 {
			return netip.Prefix{}, netip.Addr{}, false, fmt.Errorf(
				"%w: %w: manual ban only supports IPv4 /32 or IPv6 /64-/128; use blocked_cidrs for broader ranges",
				ErrInvalidConfig, ports.ErrInvalidArgument,
			)
		}
		return netip.PrefixFrom(addr, 32).Masked(), addr, true, nil
	}
	if p.Bits() < 64 {
		return netip.Prefix{}, netip.Addr{}, false, fmt.Errorf(
			"%w: %w: manual ban only supports IPv4 /32 or IPv6 /64-/128; use blocked_cidrs for broader ranges",
			ErrInvalidConfig, ports.ErrInvalidArgument,
		)
	}
	input := addr.WithZone("")
	return banPrefix(input), input, p.Bits() == 128, nil
}

func validateIPOrCIDRInput(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasControlChars(raw) {
		return fmt.Errorf("%w: %w: IP/CIDR is empty, padded, or contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if strings.ContainsRune(raw, '%') {
		return fmt.Errorf("%w: %w: IPv6 zone identifier is not allowed", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	return nil
}

func unmapPrefix(p netip.Prefix) netip.Prefix {
	if p.Addr().Is4In6() && p.Bits() >= 96 {
		return netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96).Masked()
	}
	return p.Masked()
}

func normalizeAddr(ip net.IP) (netip.Addr, bool) {
	if len(ip) != net.IPv4len && len(ip) != net.IPv6len {
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok || !addr.IsValid() {
		return netip.Addr{}, false
	}
	return addr.Unmap().WithZone(""), true
}

func peerAddrFromRemote(addr torrent.PeerRemoteAddr) (netip.Addr, error) {
	if addr == nil {
		return netip.Addr{}, errors.New("bt: missing peer remote address")
	}
	host, _ := splitPeerAddr(addr)
	if host == "" {
		return netip.Addr{}, errors.New("bt: empty peer remote address")
	}
	parsed, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("bt: invalid peer remote address: %w", err)
	}
	if !parsed.IsValid() {
		return netip.Addr{}, errors.New("bt: invalid peer remote address")
	}
	return parsed.Unmap().WithZone(""), nil
}

func banPrefix(addr netip.Addr) netip.Prefix {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return netip.Prefix{}
	}
	if addr.Is4() {
		return netip.PrefixFrom(addr, 32).Masked()
	}
	return netip.PrefixFrom(addr, 64).Masked()
}

func isPrivateOrLocal(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	// Intentionally excludes RFC 6598 CGNAT (100.64.0.0/10) so ISP carrier-NAT leechers are not exempted.
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsUnspecified()
}

func sanitizePeerText(raw string, maxBytes int) string {
	if maxBytes <= 0 || raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(raw), maxBytes))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		if (r == utf8.RuneError && size == 1) || unicode.IsControl(r) {
			i += size
			continue
		}
		if b.Len()+size > maxBytes {
			break
		}
		b.WriteString(raw[i : i+size])
		i += size
	}
	return b.String()
}

func validateManualBanReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if hasControlChars(reason) {
		return "", fmt.Errorf("%w: %w: manual ban reason contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if len(reason) > maxManualBanReasonBytes {
		return "", fmt.Errorf("%w: %w: manual ban reason exceeds %d bytes", ErrInvalidConfig, ports.ErrInvalidArgument, maxManualBanReasonBytes)
	}
	if reason == "" {
		return string(BanReasonManual), nil
	}
	return reason, nil
}
