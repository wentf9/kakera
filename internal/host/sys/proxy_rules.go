package sys

import (
	"context"
	"encoding"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ProxyRouter        = (*RuleProxyRouter)(nil)
	_ ProxyRule                = (*DomainSuffixRule)(nil)
	_ ProxyRule                = (*KeywordRule)(nil)
	_ ProxyRule                = (*CIDRRule)(nil)
	_ ProxyRule                = (*DefaultRule)(nil)
	_ encoding.TextAppender    = ProxyRuleKindInvalid
	_ encoding.TextMarshaler   = ProxyRuleKindInvalid
	_ encoding.TextUnmarshaler = (*ProxyRuleKind)(nil)
)

//kakera:failclosed
type ProxyRuleKind uint8

const (
	ProxyRuleKindInvalid ProxyRuleKind = iota
	ProxyRuleKindDomainSuffix
	ProxyRuleKindKeyword
	ProxyRuleKindCIDR
	ProxyRuleKindDefault
)

func (k ProxyRuleKind) IsValid() bool {
	switch k {
	case ProxyRuleKindDomainSuffix, ProxyRuleKindKeyword, ProxyRuleKindCIDR, ProxyRuleKindDefault:
		return true
	default:
		return false
	}
}

func (k ProxyRuleKind) String() string {
	switch k {
	case ProxyRuleKindDomainSuffix:
		return "domain_suffix"
	case ProxyRuleKindKeyword:
		return "keyword"
	case ProxyRuleKindCIDR:
		return "cidr"
	case ProxyRuleKindDefault:
		return "default"
	default:
		return "invalid"
	}
}

func ParseProxyRuleKind(raw string) (ProxyRuleKind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "domain_suffix", "domain-suffix":
		return ProxyRuleKindDomainSuffix, nil
	case "keyword":
		return ProxyRuleKindKeyword, nil
	case "cidr":
		return ProxyRuleKindCIDR, nil
	case "default":
		return ProxyRuleKindDefault, nil
	default:
		return ProxyRuleKindInvalid, fmt.Errorf("%w: unknown rule kind %q", ErrInvalidProxyRule, redact.Text(raw))
	}
}

func (k ProxyRuleKind) AppendText(b []byte) ([]byte, error) {
	if !k.IsValid() {
		return nil, fmt.Errorf("%w: invalid proxy rule kind", ErrInvalidProxyRule)
	}
	return append(b, k.String()...), nil
}

func (k ProxyRuleKind) MarshalText() ([]byte, error) {
	return k.AppendText(nil)
}

func (k *ProxyRuleKind) UnmarshalText(text []byte) error {
	if k == nil {
		return fmt.Errorf("%w: nil ProxyRuleKind receiver", ErrInvalidProxyRule)
	}
	parsed, err := ParseProxyRuleKind(string(text))
	if err != nil {
		*k = ProxyRuleKindInvalid
		return err
	}
	*k = parsed
	return nil
}

//kakera:opaque
//kakera:failclosed
type ProxyRuleAction struct {
	valid  bool
	target ports.ProxyTarget
}

func NewDirectProxyRuleAction() ProxyRuleAction {
	return ProxyRuleAction{valid: true, target: ports.ProxyTarget{Kind: ports.ProxyKindDirect}}
}

func NewProxyRuleAction(target ports.ProxyTarget) (ProxyRuleAction, error) {
	if !target.IsValid() {
		return ProxyRuleAction{}, fmt.Errorf("%w: invalid proxy target", ErrInvalidProxyRule)
	}
	if target.Kind == ports.ProxyKindDirect {
		return NewDirectProxyRuleAction(), nil
	}
	return ProxyRuleAction{valid: true, target: target}, nil
}

func ParseProxyRuleAction(rawProxy string) (ProxyRuleAction, error) {
	target, err := ParseProxyTarget(rawProxy)
	if err != nil {
		return ProxyRuleAction{}, fmt.Errorf("%w: %w", ErrInvalidProxyRule, err)
	}
	act, err := NewProxyRuleAction(target)
	if err != nil {
		return ProxyRuleAction{}, err
	}
	return act, nil
}

func (a ProxyRuleAction) IsValid() bool {
	return a.valid && a.target.IsValid()
}

func (a ProxyRuleAction) Kind() ports.ProxyKind {
	if !a.IsValid() {
		return ports.ProxyKindInvalid
	}
	return a.target.Kind
}

func (a ProxyRuleAction) Target() ports.ProxyTarget {
	if !a.IsValid() {
		return ports.ProxyTarget{}
	}
	return a.target
}

func (a ProxyRuleAction) RedactedTarget() string {
	if !a.IsValid() {
		return "invalid"
	}
	return a.target.String()
}

func (a ProxyRuleAction) String() string {
	return a.RedactedTarget()
}

//kakera:failclosed
type ProxyRule interface {
	sealedProxyRule()
	IsValid() bool
	Kind() ProxyRuleKind
	Action() ProxyRuleAction
}

type sealedProxyRuleMarker struct{}

func (*sealedProxyRuleMarker) sealedProxyRule() {}

type proxyRuleMeta struct {
	valid  bool
	kind   ProxyRuleKind
	action ProxyRuleAction
}

func (m *proxyRuleMeta) metaValid(expected ProxyRuleKind) bool {
	return m != nil && m.valid && m.kind == expected && m.action.IsValid()
}

//kakera:opaque
//kakera:failclosed
type DomainSuffixRule struct {
	sealedProxyRuleMarker
	meta   proxyRuleMeta
	suffix string
}

func NewDomainSuffixRule(suffix string, action ProxyRuleAction) (*DomainSuffixRule, error) {
	if !action.IsValid() {
		return nil, fmt.Errorf("%w: domain suffix rule requires a valid action", ErrInvalidProxyRule)
	}
	norm, err := normalizeDomainSuffix(suffix)
	if err != nil {
		return nil, err
	}
	return &DomainSuffixRule{
		meta:   proxyRuleMeta{valid: true, kind: ProxyRuleKindDomainSuffix, action: action},
		suffix: norm,
	}, nil
}

func (r *DomainSuffixRule) IsValid() bool {
	return r != nil && r.meta.metaValid(ProxyRuleKindDomainSuffix) && r.suffix != ""
}

func (r *DomainSuffixRule) Kind() ProxyRuleKind {
	if !r.IsValid() {
		return ProxyRuleKindInvalid
	}
	return ProxyRuleKindDomainSuffix
}

func (r *DomainSuffixRule) Action() ProxyRuleAction {
	if !r.IsValid() {
		return ProxyRuleAction{}
	}
	return r.meta.action
}

func (r *DomainSuffixRule) Suffix() string {
	if !r.IsValid() {
		return ""
	}
	return r.suffix
}

//kakera:opaque
//kakera:failclosed
type KeywordRule struct {
	sealedProxyRuleMarker
	meta    proxyRuleMeta
	keyword string
}

func NewKeywordRule(keyword string, action ProxyRuleAction) (*KeywordRule, error) {
	if !action.IsValid() {
		return nil, fmt.Errorf("%w: keyword rule requires a valid action", ErrInvalidProxyRule)
	}
	norm, err := normalizeKeyword(keyword)
	if err != nil {
		return nil, err
	}
	return &KeywordRule{
		meta:    proxyRuleMeta{valid: true, kind: ProxyRuleKindKeyword, action: action},
		keyword: norm,
	}, nil
}

func (r *KeywordRule) IsValid() bool {
	return r != nil && r.meta.metaValid(ProxyRuleKindKeyword) && r.keyword != ""
}

func (r *KeywordRule) Kind() ProxyRuleKind {
	if !r.IsValid() {
		return ProxyRuleKindInvalid
	}
	return ProxyRuleKindKeyword
}

func (r *KeywordRule) Action() ProxyRuleAction {
	if !r.IsValid() {
		return ProxyRuleAction{}
	}
	return r.meta.action
}

func (r *KeywordRule) Keyword() string {
	if !r.IsValid() {
		return ""
	}
	return r.keyword
}

//kakera:opaque
//kakera:failclosed
type CIDRRule struct {
	sealedProxyRuleMarker
	meta   proxyRuleMeta
	prefix netip.Prefix
}

func NewCIDRRule(prefix netip.Prefix, action ProxyRuleAction) (*CIDRRule, error) {
	if !action.IsValid() {
		return nil, fmt.Errorf("%w: CIDR rule requires a valid action", ErrInvalidProxyRule)
	}
	if !prefix.IsValid() {
		return nil, fmt.Errorf("%w: invalid CIDR prefix", ErrInvalidProxyRule)
	}
	return &CIDRRule{
		meta:   proxyRuleMeta{valid: true, kind: ProxyRuleKindCIDR, action: action},
		prefix: normalizePrefix(prefix),
	}, nil
}

func ParseCIDRRule(rawCIDR string, action ProxyRuleAction) (*CIDRRule, error) {
	trimmed := strings.TrimSpace(rawCIDR)
	prefix, err := netip.ParsePrefix(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid CIDR %q", ErrInvalidProxyRule, redact.Text(trimmed))
	}
	return NewCIDRRule(prefix, action)
}

func (r *CIDRRule) IsValid() bool {
	return r != nil && r.meta.metaValid(ProxyRuleKindCIDR) && r.prefix.IsValid()
}

func (r *CIDRRule) Kind() ProxyRuleKind {
	if !r.IsValid() {
		return ProxyRuleKindInvalid
	}
	return ProxyRuleKindCIDR
}

func (r *CIDRRule) Action() ProxyRuleAction {
	if !r.IsValid() {
		return ProxyRuleAction{}
	}
	return r.meta.action
}

func (r *CIDRRule) Prefix() netip.Prefix {
	if !r.IsValid() {
		return netip.Prefix{}
	}
	return r.prefix
}

//kakera:opaque
//kakera:failclosed
type DefaultRule struct {
	sealedProxyRuleMarker
	meta proxyRuleMeta
}

func NewDefaultRule(action ProxyRuleAction) (*DefaultRule, error) {
	if !action.IsValid() {
		return nil, fmt.Errorf("%w: default rule requires a valid action", ErrInvalidProxyRule)
	}
	return &DefaultRule{
		meta: proxyRuleMeta{valid: true, kind: ProxyRuleKindDefault, action: action},
	}, nil
}

func (r *DefaultRule) IsValid() bool {
	return r != nil && r.meta.metaValid(ProxyRuleKindDefault)
}

func (r *DefaultRule) Kind() ProxyRuleKind {
	if !r.IsValid() {
		return ProxyRuleKindInvalid
	}
	return ProxyRuleKindDefault
}

func (r *DefaultRule) Action() ProxyRuleAction {
	if !r.IsValid() {
		return ProxyRuleAction{}
	}
	return r.meta.action
}

type RedactedProxyRuleSpec struct {
	Kind    ProxyRuleKind `json:"kind"`
	Pattern string        `json:"pattern,omitempty"`
	Target  string        `json:"target"`
}

type RuleProxyRouterConfig struct {
	Rules    []ProxyRule
	Resolver ports.DNSResolver
}

//kakera:opaque
//kakera:failclosed
type RuleProxyRouter struct {
	mu       sync.RWMutex
	valid    bool
	closed   bool
	resolver ports.DNSResolver
	rules    []ProxyRule
}

func NewRuleProxyRouter(cfg RuleProxyRouterConfig) (*RuleProxyRouter, error) {
	validated, err := validateProxyRuleSlice(cfg.Rules)
	if err != nil {
		return nil, err
	}
	return &RuleProxyRouter{valid: true, resolver: cfg.Resolver, rules: validated}, nil
}

func (r *RuleProxyRouter) IsValid() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.valid && !r.closed
}

func (r *RuleProxyRouter) Route(ctx context.Context, targetURL string) (ports.ProxyTarget, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ports.ProxyTarget{}, err
		}
	}
	if r == nil {
		return ports.ProxyTarget{}, ErrRouterClosed
	}

	r.mu.RLock()
	if !r.valid || r.closed {
		r.mu.RUnlock()
		return ports.ProxyTarget{}, ErrRouterClosed
	}
	rules := r.rules
	resolver := r.resolver
	r.mu.RUnlock()

	ep, err := extractRuleTargetEndpoint(targetURL)
	if err != nil {
		return ports.ProxyTarget{}, err
	}
	if len(rules) == 0 {
		return ports.ProxyTarget{Kind: ports.ProxyKindDirect}, nil
	}

	var dnsState ruleDNSCache
	for _, rule := range rules {
		matched, matchErr := matchProxyRule(ctx, rule, ep, resolver, &dnsState)
		if matchErr != nil {
			if errors.Is(matchErr, ErrInvalidProxyRule) && !r.IsValid() {
				return ports.ProxyTarget{}, ErrRouterClosed
			}
			return ports.ProxyTarget{}, matchErr
		}
		if matched {
			r.mu.RLock()
			if !r.valid || r.closed {
				r.mu.RUnlock()
				return ports.ProxyTarget{}, ErrRouterClosed
			}
			target := rule.Action().Target()
			r.mu.RUnlock()
			if !target.IsValid() {
				return ports.ProxyTarget{}, ErrInvalidProxyRule
			}
			return target, nil
		}
	}
	if !r.IsValid() {
		return ports.ProxyTarget{}, ErrRouterClosed
	}
	return ports.ProxyTarget{Kind: ports.ProxyKindDirect}, nil
}

func (r *RuleProxyRouter) Rules() []RedactedProxyRuleSpec {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.valid || r.closed || len(r.rules) == 0 {
		return nil
	}
	specs := make([]RedactedProxyRuleSpec, 0, len(r.rules))
	for _, rule := range r.rules {
		spec, err := redactedSpecForRule(rule)
		if err != nil {
			continue
		}
		specs = append(specs, spec)
	}
	return specs
}

func (r *RuleProxyRouter) ReplaceRules(rules []ProxyRule) error {
	if r == nil {
		return ErrRouterClosed
	}
	validated, err := validateProxyRuleSlice(rules)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.valid || r.closed {
		return ErrRouterClosed
	}
	r.rules = validated
	return nil
}

// UpdateRules holds r.mu across build; callers must not re-enter RuleProxyRouter methods from build (deadlock).
func (r *RuleProxyRouter) UpdateRules(build func(current []ProxyRule) ([]ProxyRule, error)) error {
	if r == nil {
		return ErrRouterClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.valid || r.closed {
		return ErrRouterClosed
	}
	if build == nil {
		return fmt.Errorf("%w: nil rule update callback", ErrInvalidProxyRule)
	}
	next, err := build(slices.Clone(r.rules))
	if err != nil {
		return err
	}
	validated, err := validateProxyRuleSlice(next)
	if err != nil {
		return err
	}
	r.rules = validated
	return nil
}

type redactedActionMatch struct {
	matched, ambiguous bool
	action             ProxyRuleAction
}

func (m *redactedActionMatch) record(act ProxyRuleAction) {
	if !m.matched {
		m.matched, m.action = true, act
		return
	}
	if !m.action.target.Equal(act.target) {
		m.ambiguous = true
	}
}

func ResolveRedactedProxyAction(current []ProxyRule, kind ProxyRuleKind, pattern, rawProxyURL string) (ProxyRuleAction, bool, error) {
	if !strings.Contains(rawProxyURL, redact.Placeholder) {
		return ProxyRuleAction{}, false, nil
	}
	if strings.ContainsAny(rawProxyURL, "\x00\r\n") {
		return ProxyRuleAction{}, false, fmt.Errorf("%w: proxy URL contains control characters", ErrInvalidProxyRule)
	}
	if !kind.IsValid() {
		return ProxyRuleAction{}, false, fmt.Errorf("%w: invalid proxy rule kind", ErrInvalidProxyRule)
	}
	trimmed := strings.TrimSpace(rawProxyURL)
	canonPattern, canonErr := canonicalProxyRulePattern(kind, pattern)
	var exact, byTarget redactedActionMatch
	for _, rule := range current {
		spec, err := redactedSpecForRule(rule)
		if err != nil || spec.Target != trimmed {
			continue
		}
		act := rule.Action()
		byTarget.record(act)
		if canonErr == nil && spec.Kind == kind && spec.Pattern == canonPattern {
			exact.record(act)
		}
	}
	return pickRedactedActionMatch(exact, byTarget, trimmed)
}

func pickRedactedActionMatch(exact, byTarget redactedActionMatch, trimmed string) (ProxyRuleAction, bool, error) {
	redacted := redact.ProxyURL(trimmed)
	if exact.matched {
		if exact.ambiguous {
			return ProxyRuleAction{}, false, fmt.Errorf("%w: redacted credentials for %s are ambiguous; re-enter full proxy URL", ErrInvalidProxyRule, redacted)
		}
		return exact.action, true, nil
	}
	if !byTarget.matched {
		return ProxyRuleAction{}, false, fmt.Errorf("%w: redacted credentials for %s do not match any active rule; re-enter full proxy URL", ErrInvalidProxyRule, redacted)
	}
	if byTarget.ambiguous {
		return ProxyRuleAction{}, false, fmt.Errorf("%w: redacted credentials for %s match multiple distinct rules; re-enter full proxy URL", ErrInvalidProxyRule, redacted)
	}
	return byTarget.action, true, nil
}

func canonicalProxyRulePattern(kind ProxyRuleKind, pattern string) (string, error) {
	switch kind {
	case ProxyRuleKindDomainSuffix:
		return normalizeDomainSuffix(pattern)
	case ProxyRuleKindKeyword:
		return normalizeKeyword(pattern)
	case ProxyRuleKindCIDR:
		p, err := netip.ParsePrefix(strings.TrimSpace(pattern))
		if err != nil || !p.IsValid() {
			return "", ErrInvalidProxyRule
		}
		return normalizePrefix(p).String(), nil
	case ProxyRuleKindDefault:
		if strings.TrimSpace(pattern) != "" {
			return "", ErrInvalidProxyRule
		}
		return "", nil
	default:
		return "", ErrInvalidProxyRule
	}
}

// Close drops r.rules without clear(r.rules) because Route iterates a copied slice header after RUnlock.
func (r *RuleProxyRouter) Close() error {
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
	r.rules = nil
	return nil
}

type ruleTargetEndpoint struct {
	host      string
	lowerPath string
	addr      netip.Addr
	hasAddr   bool
}

type ruleDNSCache struct {
	lookedUp bool
	addrs    []netip.Addr
}

func extractRuleTargetEndpoint(targetURL string) (ruleTargetEndpoint, error) {
	host, _, addr, hasAddr, err := extractTargetEndpoint(targetURL)
	if err != nil {
		return ruleTargetEndpoint{}, err
	}
	var lowerPath string
	trimmed := strings.TrimSpace(targetURL)
	if strings.Contains(trimmed, "://") {
		if u, parseErr := url.Parse(trimmed); parseErr == nil {
			lowerPath = strings.ToLower(u.Path)
		}
	}
	return ruleTargetEndpoint{host: host, lowerPath: lowerPath, addr: addr, hasAddr: hasAddr}, nil
}

func matchProxyRule(
	ctx context.Context,
	rule ProxyRule,
	ep ruleTargetEndpoint,
	resolver ports.DNSResolver,
	dnsCache *ruleDNSCache,
) (bool, error) {
	if rule == nil {
		return false, ErrInvalidProxyRule
	}
	switch typed := rule.(type) {
	case *DomainSuffixRule:
		if typed == nil || !typed.meta.valid || typed.meta.kind != ProxyRuleKindDomainSuffix || typed.suffix == "" {
			return false, ErrInvalidProxyRule
		}
		return matchDomainSuffix(ep.host, typed.suffix), nil
	case *KeywordRule:
		if typed == nil || !typed.meta.valid || typed.meta.kind != ProxyRuleKindKeyword || typed.keyword == "" {
			return false, ErrInvalidProxyRule
		}
		return strings.Contains(ep.host, typed.keyword) || strings.Contains(ep.lowerPath, typed.keyword), nil
	case *CIDRRule:
		if typed == nil || !typed.meta.valid || typed.meta.kind != ProxyRuleKindCIDR || !typed.prefix.IsValid() {
			return false, ErrInvalidProxyRule
		}
		return matchCIDRRule(ctx, typed.prefix, ep, resolver, dnsCache)
	case *DefaultRule:
		if typed == nil || !typed.meta.valid || typed.meta.kind != ProxyRuleKindDefault {
			return false, ErrInvalidProxyRule
		}
		return true, nil
	default:
		return false, ErrInvalidProxyRule
	}
}

func matchDomainSuffix(host, suffix string) bool {
	if host == "" || suffix == "" {
		return false
	}
	if host == suffix {
		return true
	}
	return len(host) > len(suffix)+1 &&
		host[len(host)-len(suffix)-1] == '.' &&
		strings.HasSuffix(host, suffix)
}

func matchCIDRRule(
	ctx context.Context,
	prefix netip.Prefix,
	ep ruleTargetEndpoint,
	resolver ports.DNSResolver,
	dnsCache *ruleDNSCache,
) (bool, error) {
	if ep.hasAddr {
		return prefix.Contains(ep.addr), nil
	}
	if resolver == nil {
		return false, nil
	}
	if !dnsCache.lookedUp {
		dnsCache.lookedUp = true
		lookupCtx := ctx
		if lookupCtx == nil {
			lookupCtx = context.Background()
		}
		addrs, err := resolver.LookupIPAddr(lookupCtx, ep.host)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}
		dnsCache.addrs = addrs
	}
	for _, a := range dnsCache.addrs {
		if a.IsValid() && prefix.Contains(a.Unmap()) {
			return true, nil
		}
	}
	return false, nil
}

func redactedSpecForRule(rule ProxyRule) (RedactedProxyRuleSpec, error) {
	if rule == nil || !rule.IsValid() {
		return RedactedProxyRuleSpec{}, ErrInvalidProxyRule
	}
	target := rule.Action().RedactedTarget()
	switch typed := rule.(type) {
	case *DomainSuffixRule:
		return RedactedProxyRuleSpec{Kind: ProxyRuleKindDomainSuffix, Pattern: typed.suffix, Target: target}, nil
	case *KeywordRule:
		return RedactedProxyRuleSpec{Kind: ProxyRuleKindKeyword, Pattern: typed.keyword, Target: target}, nil
	case *CIDRRule:
		return RedactedProxyRuleSpec{Kind: ProxyRuleKindCIDR, Pattern: typed.prefix.String(), Target: target}, nil
	case *DefaultRule:
		return RedactedProxyRuleSpec{Kind: ProxyRuleKindDefault, Target: target}, nil
	default:
		return RedactedProxyRuleSpec{}, ErrInvalidProxyRule
	}
}

func validateProxyRuleSlice(rules []ProxyRule) ([]ProxyRule, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	copied := slices.Clone(rules)
	for i, rule := range copied {
		if rule == nil || !rule.IsValid() {
			return nil, fmt.Errorf("%w: rule at index %d is nil or invalid", ErrInvalidProxyRule, i)
		}
		if _, err := redactedSpecForRule(rule); err != nil {
			return nil, fmt.Errorf("%w: rule at index %d: %w", ErrInvalidProxyRule, i, err)
		}
	}
	return copied, nil
}

func normalizeKeyword(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: keyword contains control characters", ErrInvalidProxyRule)
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return "", fmt.Errorf("%w: keyword must not be empty", ErrInvalidProxyRule)
	}
	return norm, nil
}

func normalizeDomainSuffix(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: domain suffix contains control characters", ErrInvalidProxyRule)
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.TrimPrefix(norm, ".")
	norm = strings.TrimSuffix(norm, ".")
	if norm == "" {
		return "", fmt.Errorf("%w: domain suffix must not be empty", ErrInvalidProxyRule)
	}
	if strings.HasPrefix(norm, ".") || strings.HasSuffix(norm, ".") || strings.Contains(norm, "..") {
		return "", fmt.Errorf("%w: malformed domain suffix %q", ErrInvalidProxyRule, redact.Text(raw))
	}
	if strings.ContainsAny(norm, " \t/:*?#@[]") {
		return "", fmt.Errorf("%w: invalid character in domain suffix %q", ErrInvalidProxyRule, redact.Text(raw))
	}
	return norm, nil
}
