package sys_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type stubRuleDNSResolver struct {
	records map[string][]netip.Addr
	errBy   map[string]error
	calls   atomic.Int64
}

func (s *stubRuleDNSResolver) LookupIPAddr(ctx context.Context, host string) ([]netip.Addr, error) {
	s.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err, ok := s.errBy[host]; ok {
		return nil, err
	}
	addrs, ok := s.records[host]
	if !ok {
		return nil, errors.New("dns: host not found")
	}
	return addrs, nil
}

func mustAction(t *testing.T, raw string) sys.ProxyRuleAction {
	t.Helper()
	act, err := sys.ParseProxyRuleAction(raw)
	if err != nil {
		t.Fatalf("ParseProxyRuleAction(%q): %v", raw, err)
	}
	return act
}

func TestProxyRule_AllVariantsPriorityAndBoundaries(t *testing.T) {
	defer goleak.VerifyNone(t)

	direct := sys.NewDirectProxyRuleAction()
	httpProxy := mustAction(t, "http://alice:topsecret1@proxy-a.local:8080")
	socksProxy := mustAction(t, "socks5://bob:topsecret2@127.0.0.1:1080")
	httpsProxy := mustAction(t, "https://carol:topsecret3@fallback.local:8443")

	rDomain, err := sys.NewDomainSuffixRule(".GitHub.COM.", httpProxy)
	if err != nil {
		t.Fatalf("NewDomainSuffixRule: %v", err)
	}
	if rDomain.Suffix() != "github.com" || rDomain.Kind() != sys.ProxyRuleKindDomainSuffix || !rDomain.IsValid() {
		t.Fatalf("unexpected domain rule state: suffix=%q kind=%v valid=%v", rDomain.Suffix(), rDomain.Kind(), rDomain.IsValid())
	}

	rKeyword, err := sys.NewKeywordRule("  ISO-Release ", socksProxy)
	if err != nil {
		t.Fatalf("NewKeywordRule: %v", err)
	}
	if rKeyword.Keyword() != "iso-release" || rKeyword.Kind() != sys.ProxyRuleKindKeyword || !rKeyword.IsValid() {
		t.Fatalf("unexpected keyword rule state: kw=%q kind=%v valid=%v", rKeyword.Keyword(), rKeyword.Kind(), rKeyword.IsValid())
	}

	rCIDR4, err := sys.ParseCIDRRule("10.20.0.5/16", direct)
	if err != nil {
		t.Fatalf("ParseCIDRRule v4: %v", err)
	}
	if rCIDR4.Prefix().String() != "10.20.0.0/16" || rCIDR4.Kind() != sys.ProxyRuleKindCIDR {
		t.Fatalf("unexpected v4 CIDR rule: prefix=%v kind=%v", rCIDR4.Prefix(), rCIDR4.Kind())
	}

	rCIDR6, err := sys.ParseCIDRRule("2001:db8:abcd::1/48", direct)
	if err != nil {
		t.Fatalf("ParseCIDRRule v6: %v", err)
	}
	if rCIDR6.Prefix().String() != "2001:db8:abcd::/48" {
		t.Fatalf("unexpected v6 CIDR prefix: %v", rCIDR6.Prefix())
	}

	rDefault, err := sys.NewDefaultRule(httpsProxy)
	if err != nil {
		t.Fatalf("NewDefaultRule: %v", err)
	}

	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules: []sys.ProxyRule{rDomain, rKeyword, rCIDR4, rCIDR6, rDefault},
	})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}
	defer func() {
		if err := router.Close(); err != nil {
			t.Errorf("router.Close: %v", err)
		}
	}()

	cases := []struct {
		name     string
		target   string
		wantKind ports.ProxyKind
		wantAddr string
	}{
		{
			name:     "exact-domain-match",
			target:   "https://github.com/wentf9/kakera",
			wantKind: ports.ProxyKindHTTP,
			wantAddr: "proxy-a.local:8080",
		},
		{
			name:     "subdomain-match-uppercase-trailing-dot",
			target:   "https://API.GitHub.COM./releases",
			wantKind: ports.ProxyKindHTTP,
			wantAddr: "proxy-a.local:8080",
		},
		{
			name:     "nested-subdomain-match",
			target:   "https://objects.assets.github.com/file.bin",
			wantKind: ports.ProxyKindHTTP,
			wantAddr: "proxy-a.local:8080",
		},
		{
			name:     "subdomain-boundary-safety-evilgithub",
			target:   "https://evilgithub.com/archive.tar.gz",
			wantKind: ports.ProxyKindHTTPS,
			wantAddr: "fallback.local:8443",
		},
		{
			name:     "subdomain-boundary-safety-suffix-in-middle",
			target:   "https://github.com.evil.example/archive.tar.gz",
			wantKind: ports.ProxyKindHTTPS,
			wantAddr: "fallback.local:8443",
		},
		{
			name:     "keyword-match-on-host-case-insensitive",
			target:   "https://mirror-ISO-RELEASE.cdn.example/file.bin",
			wantKind: ports.ProxyKindSOCKS5,
			wantAddr: "127.0.0.1:1080",
		},
		{
			name:     "keyword-match-on-path-case-insensitive",
			target:   "https://cdn.example/files/Iso-Release/disk.img",
			wantKind: ports.ProxyKindSOCKS5,
			wantAddr: "127.0.0.1:1080",
		},
		{
			name:     "keyword-does-not-match-query-or-userinfo",
			target:   "https://iso-release:secret@cdn.example/plain.bin?tag=iso-release",
			wantKind: ports.ProxyKindHTTPS,
			wantAddr: "fallback.local:8443",
		},
		{
			name:     "priority-domain-wins-over-keyword",
			target:   "https://github.com/iso-release/file.bin",
			wantKind: ports.ProxyKindHTTP,
			wantAddr: "proxy-a.local:8080",
		},
		{
			name:     "ipv4-cidr-literal-direct",
			target:   "http://10.20.42.99:9000/blob",
			wantKind: ports.ProxyKindDirect,
		},
		{
			name:     "ipv4-mapped-ipv6-cidr-direct",
			target:   "http://[::ffff:10.20.1.7]:9000/blob",
			wantKind: ports.ProxyKindDirect,
		},
		{
			name:     "ipv6-cidr-literal-direct",
			target:   "https://[2001:db8:abcd:beef::42]/blob",
			wantKind: ports.ProxyKindDirect,
		},
		{
			name:     "ipv6-outside-cidr-hits-default",
			target:   "https://[2001:db8:9999::1]/blob",
			wantKind: ports.ProxyKindHTTPS,
			wantAddr: "fallback.local:8443",
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := router.Route(ctx, tc.target)
			if err != nil {
				t.Fatalf("Route(%q): %v", tc.target, err)
			}
			if got.Kind != tc.wantKind || got.Address != tc.wantAddr {
				t.Errorf("Route(%q) = (%v, %q), want (%v, %q)", tc.target, got.Kind, got.Address, tc.wantKind, tc.wantAddr)
			}
		})
	}
}

func TestRuleProxyRouter_CIDRWithDNSResolverCachingAndFallthrough(t *testing.T) {
	defer goleak.VerifyNone(t)

	resolver := &stubRuleDNSResolver{
		records: map[string][]netip.Addr{
			"intranet.corp": {netip.MustParseAddr("192.168.50.10")},
			"public.site":   {netip.MustParseAddr("93.184.216.34")},
			"v6.corp":       {netip.MustParseAddr("fd12:3456::9")},
		},
		errBy: map[string]error{
			"remote-only.onion": errors.New("nxdomain"),
		},
	}

	r10, err := sys.ParseCIDRRule("10.0.0.0/8", sys.NewDirectProxyRuleAction())
	if err != nil {
		t.Fatalf("ParseCIDRRule 10/8: %v", err)
	}
	r192, err := sys.ParseCIDRRule("192.168.0.0/16", sys.NewDirectProxyRuleAction())
	if err != nil {
		t.Fatalf("ParseCIDRRule 192.168/16: %v", err)
	}
	rULA, err := sys.ParseCIDRRule("fd12:3456::/32", sys.NewDirectProxyRuleAction())
	if err != nil {
		t.Fatalf("ParseCIDRRule ULA: %v", err)
	}
	rDef, err := sys.NewDefaultRule(mustAction(t, "socks5h://127.0.0.1:1080"))
	if err != nil {
		t.Fatalf("NewDefaultRule: %v", err)
	}

	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules:    []sys.ProxyRule{r10, r192, rULA, rDef},
		Resolver: resolver,
	})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	got, err := router.Route(context.Background(), "https://intranet.corp/file")
	if err != nil || got.Kind != ports.ProxyKindDirect {
		t.Fatalf("intranet.corp = (%v, %v), want Direct", got, err)
	}
	if calls := resolver.calls.Load(); calls != 1 {
		t.Errorf("DNS lookup count = %d, want 1 (cached across multiple CIDR rules)", calls)
	}

	got, err = router.Route(context.Background(), "https://v6.corp/file")
	if err != nil || got.Kind != ports.ProxyKindDirect {
		t.Fatalf("v6.corp = (%v, %v), want Direct", got, err)
	}

	got, err = router.Route(context.Background(), "https://public.site/file")
	if err != nil || got.Kind != ports.ProxyKindSOCKS5 {
		t.Fatalf("public.site = (%v, %v), want SOCKS5", got, err)
	}

	got, err = router.Route(context.Background(), "https://remote-only.onion/file")
	if err != nil || got.Kind != ports.ProxyKindSOCKS5 {
		t.Fatalf("remote-only.onion = (%v, %v), want SOCKS5 fallback", got, err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := router.Route(canceledCtx, "https://intranet.corp/file"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Route err = %v, want context.Canceled", err)
	}
}

func TestRuleProxyRouter_RedactedRulesInspection(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secret1 = "ultra-secret-pass-1"
	const secret2 = "ultra-secret-pass-2"

	r1, err := sys.NewDomainSuffixRule("example.org", mustAction(t, "http://user1:"+secret1+"@proxy1.local:8080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule: %v", err)
	}
	r2, err := sys.NewKeywordRule("mirror", sys.NewDirectProxyRuleAction())
	if err != nil {
		t.Fatalf("NewKeywordRule: %v", err)
	}
	r3, err := sys.ParseCIDRRule("172.16.0.0/12", mustAction(t, "socks5://user2:"+secret2+"@127.0.0.1:1080"))
	if err != nil {
		t.Fatalf("ParseCIDRRule: %v", err)
	}
	r4, err := sys.NewDefaultRule(sys.NewDirectProxyRuleAction())
	if err != nil {
		t.Fatalf("NewDefaultRule: %v", err)
	}

	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules: []sys.ProxyRule{r1, r2, r3, r4},
	})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	specs := router.Rules()
	if len(specs) != 4 {
		t.Fatalf("len(Rules()) = %d, want 4", len(specs))
	}
	if specs[0].Kind != sys.ProxyRuleKindDomainSuffix || specs[0].Pattern != "example.org" {
		t.Errorf("spec[0] = %+v", specs[0])
	}
	if specs[1].Kind != sys.ProxyRuleKindKeyword || specs[1].Pattern != "mirror" || specs[1].Target != "direct" {
		t.Errorf("spec[1] = %+v", specs[1])
	}
	if specs[2].Kind != sys.ProxyRuleKindCIDR || specs[2].Pattern != "172.16.0.0/12" {
		t.Errorf("spec[2] = %+v", specs[2])
	}
	if specs[3].Kind != sys.ProxyRuleKindDefault || specs[3].Pattern != "" || specs[3].Target != "direct" {
		t.Errorf("spec[3] = %+v", specs[3])
	}

	rawJSON, err := json.Marshal(specs)
	if err != nil {
		t.Fatalf("json.Marshal(specs): %v", err)
	}
	serialized := string(rawJSON)
	for _, leaked := range []string{secret1, secret2, "user1", "user2"} {
		if strings.Contains(serialized, leaked) {
			t.Fatalf("Rules() JSON leaked credential %q: %s", leaked, serialized)
		}
	}
	if !strings.Contains(serialized, "[REDACTED]") {
		t.Errorf("expected [REDACTED] marker in Rules() JSON: %s", serialized)
	}
}

func mustDomainRuleWithTrackedBox(t *testing.T, suffix, rawProxy string) (*sys.DomainSuffixRule, secret.Box) {
	t.Helper()
	target, err := sys.ParseProxyTarget(rawProxy)
	if err != nil {
		t.Fatalf("ParseProxyTarget(%q): %v", rawProxy, err)
	}
	box := target.Password
	act, err := sys.NewProxyRuleAction(target)
	if err != nil {
		t.Fatalf("NewProxyRuleAction: %v", err)
	}
	rule, err := sys.NewDomainSuffixRule(suffix, act)
	if err != nil {
		t.Fatalf("NewDomainSuffixRule(%q): %v", suffix, err)
	}
	return rule, box
}

func assertClosedRouterFailClosed(t *testing.T, router *sys.RuleProxyRouter) {
	t.Helper()
	if router.IsValid() {
		t.Error("closed router reported IsValid() == true")
	}
	if _, err := router.Route(context.Background(), "https://beta.example/file"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Errorf("Route after Close err = %v, want ErrRouterClosed", err)
	}
	if err := router.ReplaceRules(nil); !errors.Is(err, sys.ErrRouterClosed) {
		t.Errorf("ReplaceRules after Close err = %v, want ErrRouterClosed", err)
	}
	if err := router.UpdateRules(func(cur []sys.ProxyRule) ([]sys.ProxyRule, error) {
		t.Error("UpdateRules builder should not run on closed router")
		return cur, nil
	}); !errors.Is(err, sys.ErrRouterClosed) {
		t.Errorf("UpdateRules after Close err = %v, want ErrRouterClosed", err)
	}
	if got := router.Rules(); got != nil {
		t.Errorf("Rules after Close = %+v, want nil", got)
	}
}

func TestRuleProxyRouter_HotReplaceRulesAndSecretLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	rule1, _ := mustDomainRuleWithTrackedBox(t, "alpha.example", "http://u1:pass-one@proxy1.local:8080")
	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules: []sys.ProxyRule{rule1},
	})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}

	inFlightTarget, err := router.Route(context.Background(), "https://cdn.alpha.example/file")
	if err != nil || inFlightTarget.Address != "proxy1.local:8080" {
		t.Fatalf("Route before replace = (%v, %v)", inFlightTarget, err)
	}

	rule2, _ := mustDomainRuleWithTrackedBox(t, "beta.example", "socks5://u2:pass-two@proxy2.local:1080")
	if err := router.ReplaceRules([]sys.ProxyRule{rule2}); err != nil {
		t.Fatalf("ReplaceRules: %v", err)
	}

	if !inFlightTarget.Password.IsValid() || !inFlightTarget.Password.EqualString("pass-one") {
		t.Fatal("retired secret.Box was invalidated while router is still live")
	}

	gotAlpha, err := router.Route(context.Background(), "https://cdn.alpha.example/file")
	if err != nil || gotAlpha.Kind != ports.ProxyKindDirect {
		t.Fatalf("alpha after replace = (%v, %v), want Direct", gotAlpha, err)
	}
	gotBeta, err := router.Route(context.Background(), "https://beta.example/file")
	if err != nil || gotBeta.Kind != ports.ProxyKindSOCKS5 || gotBeta.Address != "proxy2.local:1080" {
		t.Fatalf("beta after replace = (%v, %v), want SOCKS5 proxy2.local:1080", gotBeta, err)
	}

	var uninitRule *sys.DomainSuffixRule
	if err := router.ReplaceRules([]sys.ProxyRule{rule2, uninitRule}); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("ReplaceRules(invalid) err = %v, want ErrInvalidProxyRule", err)
	}
	if len(router.Rules()) != 1 || router.Rules()[0].Pattern != "beta.example" {
		t.Fatalf("active rules mutated after failed ReplaceRules: %+v", router.Rules())
	}

	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("second router.Close: %v", err)
	}
	assertClosedRouterFailClosed(t, router)
}

func runConcurrentRouteWorker(ctx context.Context, router *sys.RuleProxyRouter, iterations int) error {
	for range iterations {
		target, err := router.Route(ctx, "https://dl.example.com/pkg.tar.zst")
		if err != nil {
			return err
		}
		if !target.IsValid() || !target.Password.IsValid() {
			return errors.New("received invalid target or secret during concurrent replace")
		}
		_ = router.Rules()
	}
	return nil
}

func runConcurrentReplaceWorker(router *sys.RuleProxyRouter, rA, rB sys.ProxyRule, iterations int) error {
	for i := range iterations {
		next := []sys.ProxyRule{rA}
		if i%2 == 1 {
			next = []sys.ProxyRule{rB}
		}
		if err := router.ReplaceRules(next); err != nil {
			return err
		}
	}
	return nil
}

func TestRuleProxyRouter_ConcurrentRouteReplaceAndInspect(t *testing.T) {
	defer goleak.VerifyNone(t)

	rA, err := sys.NewDomainSuffixRule("example.com", mustAction(t, "http://a:pwA@127.0.0.1:8080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule rA: %v", err)
	}
	rB, err := sys.NewDomainSuffixRule("example.com", mustAction(t, "socks5://b:pwB@127.0.0.1:1080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule rB: %v", err)
	}
	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{Rules: []sys.ProxyRule{rA}})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 4 {
			if goErr := n.Go(func(ctx context.Context) error {
				return runConcurrentRouteWorker(ctx, router, 100)
			}); goErr != nil {
				return goErr
			}
		}
		return n.Go(func(_ context.Context) error {
			return runConcurrentReplaceWorker(router, rA, rB, 100)
		})
	})
	if err != nil {
		t.Fatalf("concurrent Route/ReplaceRules: %v", err)
	}
}

func assertInvalidRuleConstructors(t *testing.T) {
	t.Helper()
	var zeroAct sys.ProxyRuleAction
	direct := sys.NewDirectProxyRuleAction()

	for _, badSuffix := range []string{"", "   ", ".", "..", "..github.com", "foo..bar", "bad host", "bad/path", "bad:80", "*.github.com", "a\nb"} {
		if _, err := sys.NewDomainSuffixRule(badSuffix, direct); !errors.Is(err, sys.ErrInvalidProxyRule) {
			t.Errorf("NewDomainSuffixRule(%q) err = %v, want ErrInvalidProxyRule", badSuffix, err)
		}
	}
	if _, err := sys.NewDomainSuffixRule("github.com", zeroAct); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Errorf("NewDomainSuffixRule(zeroAct) err = %v, want ErrInvalidProxyRule", err)
	}
	for _, badKW := range []string{"", "   ", "bad\nkw", "bad\x00kw"} {
		if _, err := sys.NewKeywordRule(badKW, direct); !errors.Is(err, sys.ErrInvalidProxyRule) {
			t.Errorf("NewKeywordRule(%q) err = %v, want ErrInvalidProxyRule", badKW, err)
		}
	}
	if _, err := sys.NewCIDRRule(netip.Prefix{}, direct); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Errorf("NewCIDRRule(zero) err = %v, want ErrInvalidProxyRule", err)
	}
	if _, err := sys.ParseCIDRRule("not-a-cidr", direct); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Errorf("ParseCIDRRule(invalid) err = %v, want ErrInvalidProxyRule", err)
	}
	if _, err := sys.NewDefaultRule(zeroAct); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Errorf("NewDefaultRule(zeroAct) err = %v, want ErrInvalidProxyRule", err)
	}
}

func assertTypedNilAndZeroRouterFailClosed(t *testing.T) {
	t.Helper()
	var (
		nilDomain  *sys.DomainSuffixRule
		nilKeyword *sys.KeywordRule
		nilCIDR    *sys.CIDRRule
		nilDefault *sys.DefaultRule
	)
	for _, r := range []sys.ProxyRule{nilDomain, nilKeyword, nilCIDR, nilDefault} {
		if r.IsValid() || r.Kind() != sys.ProxyRuleKindInvalid || r.Action().IsValid() {
			t.Errorf("typed-nil rule %T did not fail closed", r)
		}
		if _, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{Rules: []sys.ProxyRule{r}}); !errors.Is(err, sys.ErrInvalidProxyRule) {
			t.Errorf("NewRuleProxyRouter(typed-nil %T) err = %v, want ErrInvalidProxyRule", r, err)
		}
	}

	var zeroRouter sys.RuleProxyRouter
	assertClosedRouterFailClosed(t, &zeroRouter)
	if err := zeroRouter.Close(); err != nil {
		t.Errorf("zero RuleProxyRouter.Close err = %v", err)
	}
}

func TestProxyRule_FailClosedZeroValuesAndInvalidInputs(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroKind sys.ProxyRuleKind
	if zeroKind.IsValid() || zeroKind.String() != "invalid" {
		t.Fatalf("zero ProxyRuleKind = (%v, %q)", zeroKind.IsValid(), zeroKind.String())
	}
	if _, err := zeroKind.MarshalText(); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Errorf("zeroKind.MarshalText err = %v, want ErrInvalidProxyRule", err)
	}
	if _, err := sys.ParseProxyRuleKind("regex"); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Errorf("ParseProxyRuleKind(regex) err = %v, want ErrInvalidProxyRule", err)
	}

	var zeroAct sys.ProxyRuleAction
	if zeroAct.IsValid() || zeroAct.Kind() != ports.ProxyKindInvalid || zeroAct.Target().IsValid() || zeroAct.String() != "invalid" {
		t.Fatalf("zero ProxyRuleAction did not fail closed")
	}

	assertInvalidRuleConstructors(t)
	assertTypedNilAndZeroRouterFailClosed(t)

	emptyRouter, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter(empty): %v", err)
	}
	defer func() { _ = emptyRouter.Close() }()
	got, err := emptyRouter.Route(context.Background(), "https://example.com/file")
	if err != nil || got.Kind != ports.ProxyKindDirect {
		t.Fatalf("empty router Route = (%v, %v), want Direct", got, err)
	}
	if _, err := emptyRouter.Route(context.Background(), ""); !errors.Is(err, sys.ErrInvalidTargetAddr) {
		t.Errorf("empty target URL err = %v, want ErrInvalidTargetAddr", err)
	}
}

type hookRuleDNSResolver struct {
	onLookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

func (h hookRuleDNSResolver) LookupIPAddr(ctx context.Context, host string) ([]netip.Addr, error) {
	return h.onLookup(ctx, host)
}

func TestRuleProxyRouter_ConcurrentCloseDuringRouteReturnsErrRouterClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertDeterministicCloseDuringRoute(t, true)
	assertDeterministicCloseDuringRoute(t, false)

	for range 20 {
		runConcurrentRouteAndCloseIteration(t)
	}
}

func assertDeterministicCloseDuringRoute(t *testing.T, matchCIDR bool) {
	t.Helper()
	var router *sys.RuleProxyRouter
	cidrRule, err := sys.ParseCIDRRule("10.0.0.0/8", mustAction(t, "http://u:secret-cidr@proxy-cidr.local:8080"))
	if err != nil {
		t.Fatalf("ParseCIDRRule: %v", err)
	}
	defRule, err := sys.NewDefaultRule(mustAction(t, "socks5://u:secret-def@proxy-def.local:1080"))
	if err != nil {
		t.Fatalf("NewDefaultRule: %v", err)
	}

	res := hookRuleDNSResolver{
		onLookup: func(_ context.Context, _ string) ([]netip.Addr, error) {
			_ = router.Close()
			if matchCIDR {
				return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("198.51.100.7")}, nil
		},
	}
	router, err = sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules:    []sys.ProxyRule{cidrRule, defRule},
		Resolver: res,
	})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}
	if _, routeErr := router.Route(context.Background(), "https://service.internal/file.bin"); !errors.Is(routeErr, sys.ErrRouterClosed) {
		t.Fatalf("Route(matchCIDR=%v) during concurrent Close = %v, want ErrRouterClosed", matchCIDR, routeErr)
	}
}

func runConcurrentRouteAndCloseIteration(t *testing.T) {
	t.Helper()
	otherRule, err := sys.NewDomainSuffixRule("other.example", mustAction(t, "http://o:pwo@proxy-o.local:8080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule other: %v", err)
	}
	rule, err := sys.NewDomainSuffixRule("example.org", mustAction(t, "http://u:pw@proxy.local:8080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule: %v", err)
	}
	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{Rules: []sys.ProxyRule{otherRule, rule}})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}

	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 4 {
			if goErr := n.Go(func(ctx context.Context) error {
				return runRouteLoopUntilClosed(ctx, router, 50)
			}); goErr != nil {
				return goErr
			}
		}
		return n.Go(func(_ context.Context) error {
			return router.Close()
		})
	})
	if err != nil {
		t.Fatalf("concurrent Route/Close race: %v", err)
	}
}

func runRouteLoopUntilClosed(ctx context.Context, router *sys.RuleProxyRouter, iterations int) error {
	for range iterations {
		_, rErr := router.Route(ctx, "https://dl.example.org/file.bin")
		if rErr != nil && !errors.Is(rErr, sys.ErrRouterClosed) {
			return fmt.Errorf("unexpected Route err during Close: %w", rErr)
		}
		_ = router.Rules()
	}
	return nil
}

func TestRuleProxyRouter_UpdateRulesPreservesRedactedBox(t *testing.T) {
	defer goleak.VerifyNone(t)

	rAlpha, boxAlpha := mustDomainRuleWithTrackedBox(t, "alpha.example", "http://alice:pass-alpha@proxy1.local:8080")
	kwAct, err := sys.ParseProxyRuleAction("socks5://bob:pass-beta@[::1]:1080")
	if err != nil {
		t.Fatalf("ParseProxyRuleAction(ipv6): %v", err)
	}
	boxBeta := kwAct.Target().Password
	rBeta, err := sys.NewKeywordRule("mirror", kwAct)
	if err != nil {
		t.Fatalf("NewKeywordRule: %v", err)
	}

	router, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{Rules: []sys.ProxyRule{rAlpha, rBeta}})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}

	assertUpdatePreservesBoxesOnAddReorderDelete(t, router, boxAlpha, boxBeta)
	assertUpdateRejectsTamperedRedactedTargets(t, router, boxAlpha)
	assertUpdateIsolatesSliceAndBuilderErrors(t, router, boxAlpha)
	assertUpdateReplacesWithPlaintextAndClosesAll(t, router)
}

func assertUpdatePreservesBoxesOnAddReorderDelete(t *testing.T, router *sys.RuleProxyRouter, boxAlpha, boxBeta secret.Box) {
	t.Helper()
	ctx := context.Background()

	err := router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
		reusedAct, matched, rErr := sys.ResolveRedactedProxyAction(
			current,
			sys.ProxyRuleKindDomainSuffix,
			".ALPHA.Example.",
			"  http://[REDACTED]@proxy1.local:8080  ",
		)
		if rErr != nil || !matched {
			return nil, fmt.Errorf("expected redacted match: matched=%v err=%w", matched, rErr)
		}
		if !reusedAct.Target().Password.Equal(boxAlpha) {
			return nil, errors.New("ResolveRedactedProxyAction did not preserve secret.Box value")
		}
		cidrDirect, cErr := sys.ParseCIDRRule("10.0.0.0/8", sys.NewDirectProxyRuleAction())
		if cErr != nil {
			return nil, cErr
		}
		rebuiltAlpha, dErr := sys.NewDomainSuffixRule("alpha.example", reusedAct)
		if dErr != nil {
			return nil, dErr
		}
		return []sys.ProxyRule{cidrDirect, rebuiltAlpha}, nil
	})
	if err != nil {
		t.Fatalf("UpdateRules add/reorder/delete: %v", err)
	}
	if !boxAlpha.IsValid() || !boxAlpha.EqualString("pass-alpha") {
		t.Fatal("boxAlpha was corrupted or wiped after redacted round-trip")
	}
	if !boxBeta.IsValid() {
		t.Fatal("retired boxBeta must remain valid while router is open for in-flight callers")
	}
	got, err := router.Route(ctx, "https://dl.alpha.example/file")
	if err != nil || got.Address != "proxy1.local:8080" || got.Username != "alice" || !got.Password.Equal(boxAlpha) {
		t.Fatalf("Route(alpha) = (%+v, %v), want exact preserved boxAlpha", got, err)
	}

	err = router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
		reusedAct, matched, rErr := sys.ResolveRedactedProxyAction(
			current,
			sys.ProxyRuleKindKeyword,
			"gamma-cdn",
			"http://[REDACTED]@proxy1.local:8080",
		)
		if rErr != nil || !matched {
			return nil, fmt.Errorf("pattern-edit redacted match failed: matched=%v err=%w", matched, rErr)
		}
		kwRule, kErr := sys.NewKeywordRule("gamma-cdn", reusedAct)
		if kErr != nil {
			return nil, kErr
		}
		return []sys.ProxyRule{kwRule}, nil
	})
	if err != nil {
		t.Fatalf("UpdateRules pattern edit: %v", err)
	}
	got, err = router.Route(ctx, "https://files.example/gamma-cdn/pkg.bin")
	if err != nil || !got.Password.Equal(boxAlpha) || !got.Password.EqualString("pass-alpha") {
		t.Fatalf("Route(gamma-cdn) = (%+v, %v), want preserved boxAlpha", got, err)
	}
}

func assertUpdateRejectsTamperedRedactedTargets(t *testing.T, router *sys.RuleProxyRouter, boxAlpha secret.Box) {
	t.Helper()
	tampered := []string{
		"http://[REDACTED]@evil.local:8080",
		"http://[REDACTED]@proxy1.local:8081",
		"https://[REDACTED]@proxy1.local:8080",
		"socks5://[REDACTED]@proxy1.local:8080",
		"http://leakuser:[REDACTED]@proxy1.local:8080",
		"http://[REDACTED]@proxy1.local:8080\r\n",
	}
	for _, raw := range tampered {
		err := router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
			_, _, rErr := sys.ResolveRedactedProxyAction(current, sys.ProxyRuleKindKeyword, "gamma-cdn", raw)
			return nil, rErr
		})
		if !errors.Is(err, sys.ErrInvalidProxyRule) {
			t.Errorf("tampered redacted URL %q err = %v, want ErrInvalidProxyRule", raw, err)
		}
		if err != nil && strings.Contains(err.Error(), "leakuser") {
			t.Errorf("error leaked userinfo: %v", err)
		}
	}
	if !boxAlpha.IsValid() || !boxAlpha.EqualString("pass-alpha") {
		t.Fatal("boxAlpha was modified after rejected tampered updates")
	}
}

func assertUpdateIsolatesSliceAndBuilderErrors(t *testing.T, router *sys.RuleProxyRouter, boxAlpha secret.Box) {
	t.Helper()
	sentinel := errors.New("builder aborted")
	err := router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
		if len(current) > 0 {
			current[0] = nil
		}
		return nil, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("UpdateRules builder error = %v, want %v", err, sentinel)
	}
	if err := router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
		return append(current, nil), nil
	}); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("UpdateRules invalid returned slice err = %v, want ErrInvalidProxyRule", err)
	}
	if err := router.UpdateRules(nil); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("UpdateRules(nil) err = %v, want ErrInvalidProxyRule", err)
	}
	if !boxAlpha.IsValid() || len(router.Rules()) != 1 || router.Rules()[0].Pattern != "gamma-cdn" {
		t.Fatalf("router state corrupted after failed UpdateRules: rules=%+v valid=%v", router.Rules(), boxAlpha.IsValid())
	}
}

func assertUpdateReplacesWithPlaintextAndClosesAll(t *testing.T, router *sys.RuleProxyRouter) {
	t.Helper()
	var boxNew secret.Box
	err := router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
		const rawNew = "http://carol:pass-new@proxy1.local:8080"
		_, matched, rErr := sys.ResolveRedactedProxyAction(current, sys.ProxyRuleKindKeyword, "gamma-cdn", rawNew)
		if rErr != nil || matched {
			return nil, fmt.Errorf("plaintext URL unexpectedly resolved as redacted: matched=%v err=%w", matched, rErr)
		}
		act, pErr := sys.ParseProxyRuleAction(rawNew)
		if pErr != nil {
			return nil, pErr
		}
		boxNew = act.Target().Password
		rule, kErr := sys.NewKeywordRule("gamma-cdn", act)
		if kErr != nil {
			return nil, kErr
		}
		return []sys.ProxyRule{rule}, nil
	})
	if err != nil {
		t.Fatalf("UpdateRules plaintext replacement: %v", err)
	}
	got, err := router.Route(context.Background(), "https://files.example/gamma-cdn/pkg.bin")
	if err != nil || got.Username != "carol" || !got.Password.Equal(boxNew) || !got.Password.EqualString("pass-new") {
		t.Fatalf("Route after plaintext replacement = (%+v, %v)", got, err)
	}

	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	assertClosedRouterFailClosed(t, router)
}

func TestResolveRedactedProxyAction_AmbiguityAndEdgeCases(t *testing.T) {
	defer goleak.VerifyNone(t)

	rOne, bOne := mustDomainRuleWithTrackedBox(t, "one.example", "http://u1:secret1@shared.local:8080")
	rTwo, bTwo := mustDomainRuleWithTrackedBox(t, "two.example", "http://u2:secret2@shared.local:8080")
	rKwSamePat, bKw := mustKeywordRuleWithTrackedBox(t, "one.example", "http://u3:secret3@shared.local:8080")

	current := []sys.ProxyRule{rOne, rTwo, rKwSamePat}
	const sharedRedacted = "http://[REDACTED]@shared.local:8080"

	actOne, matched, err := sys.ResolveRedactedProxyAction(current, sys.ProxyRuleKindDomainSuffix, "ONE.EXAMPLE", sharedRedacted)
	if err != nil || !matched || !actOne.Target().Password.Equal(bOne) {
		t.Fatalf("exact domain one.example = (%+v, %v, %v), want bOne", actOne, matched, err)
	}
	actTwo, matched, err := sys.ResolveRedactedProxyAction(current, sys.ProxyRuleKindDomainSuffix, "two.example", sharedRedacted)
	if err != nil || !matched || !actTwo.Target().Password.Equal(bTwo) {
		t.Fatalf("exact domain two.example = (%+v, %v, %v), want bTwo", actTwo, matched, err)
	}
	actKw, matched, err := sys.ResolveRedactedProxyAction(current, sys.ProxyRuleKindKeyword, "one.example", sharedRedacted)
	if err != nil || !matched || !actKw.Target().Password.Equal(bKw) {
		t.Fatalf("exact keyword one.example = (%+v, %v, %v), want bKw", actKw, matched, err)
	}

	if _, _, err := sys.ResolveRedactedProxyAction(current, sys.ProxyRuleKindDomainSuffix, "three.example", sharedRedacted); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("ambiguous target fallback err = %v, want ErrInvalidProxyRule", err)
	}

	rOneDup, _ := mustDomainRuleWithTrackedBox(t, "one.example", "http://u4:secret4@shared.local:8080")
	if _, _, err := sys.ResolveRedactedProxyAction([]sys.ProxyRule{rOne, rOneDup}, sys.ProxyRuleKindDomainSuffix, "one.example", sharedRedacted); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("ambiguous exact match err = %v, want ErrInvalidProxyRule", err)
	}

	rSharedCopy, err := sys.NewKeywordRule("copy-key", rOne.Action())
	if err != nil {
		t.Fatalf("NewKeywordRule(shared): %v", err)
	}
	actShared, matched, err := sys.ResolveRedactedProxyAction([]sys.ProxyRule{rOne, rSharedCopy}, sys.ProxyRuleKindDomainSuffix, "renamed.example", sharedRedacted)
	if err != nil || !matched || !actShared.Target().Password.Equal(bOne) {
		t.Fatalf("shared secret.Box fallback = (%+v, %v, %v), want bOne", actShared, matched, err)
	}

	assertResolveRedactedUsernameOnlyAndInvalidCases(t)
}

func assertResolveRedactedUsernameOnlyAndInvalidCases(t *testing.T) {
	t.Helper()
	u1Rule, err := sys.NewDomainSuffixRule("u1.example", mustAction(t, "http://alice@uonly.local:8080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule u1: %v", err)
	}
	u2Rule, err := sys.NewDomainSuffixRule("u2.example", mustAction(t, "http://bob@uonly.local:8080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule u2: %v", err)
	}
	if _, _, err := sys.ResolveRedactedProxyAction(
		[]sys.ProxyRule{u1Rule, u2Rule},
		sys.ProxyRuleKindDomainSuffix,
		"u3.example",
		"http://[REDACTED]@uonly.local:8080",
	); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("username-only ambiguity err = %v, want ErrInvalidProxyRule", err)
	}

	plainRule, err := sys.NewDomainSuffixRule("plain.example", mustAction(t, "http://plain.local:8080"))
	if err != nil {
		t.Fatalf("NewDomainSuffixRule plain: %v", err)
	}
	if _, _, err := sys.ResolveRedactedProxyAction(
		[]sys.ProxyRule{plainRule},
		sys.ProxyRuleKindDomainSuffix,
		"plain.example",
		"http://[REDACTED]@plain.local:8080",
	); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("unauthenticated rule vs redacted URL err = %v, want ErrInvalidProxyRule", err)
	}

	if _, _, err := sys.ResolveRedactedProxyAction(nil, sys.ProxyRuleKindDomainSuffix, "a.example", "http://[REDACTED]@p:8080"); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("empty current redacted err = %v, want ErrInvalidProxyRule", err)
	}
	if _, _, err := sys.ResolveRedactedProxyAction([]sys.ProxyRule{u1Rule}, sys.ProxyRuleKindInvalid, "u1.example", "http://[REDACTED]@uonly.local:8080"); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("invalid kind redacted err = %v, want ErrInvalidProxyRule", err)
	}
	if act, matched, err := sys.ResolveRedactedProxyAction(nil, sys.ProxyRuleKindDomainSuffix, "a.example", "http://alice:pw@p:8080"); err != nil || matched || act.IsValid() {
		t.Fatalf("plaintext URL = (%+v, %v, %v), want (invalid, false, nil)", act, matched, err)
	}
	var nilRouter *sys.RuleProxyRouter
	if err := nilRouter.UpdateRules(func(c []sys.ProxyRule) ([]sys.ProxyRule, error) { return c, nil }); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("nil router UpdateRules err = %v, want ErrRouterClosed", err)
	}
}

func TestResolveRedactedProxyAction_SeparateBoxInstances(t *testing.T) {
	defer goleak.VerifyNone(t)
	const redacted = "http://[REDACTED]@same.local:8080"
	mkRule := func(suffix, user string, pw secret.Box) sys.ProxyRule {
		t.Helper()
		act, err := sys.NewProxyRuleAction(ports.ProxyTarget{
			Kind:     ports.ProxyKindHTTP,
			Address:  "same.local:8080",
			Username: user,
			Password: pw,
		})
		if err != nil {
			t.Fatalf("NewProxyRuleAction: %v", err)
		}
		r, err := sys.NewDomainSuffixRule(suffix, act)
		if err != nil {
			t.Fatalf("NewDomainSuffixRule: %v", err)
		}
		return r
	}

	same1 := mkRule("a.example", "alice", secret.New("same-pass"))
	same2 := mkRule("b.example", "alice", secret.New("same-pass"))
	act, matched, err := sys.ResolveRedactedProxyAction([]sys.ProxyRule{same1, same2}, sys.ProxyRuleKindDomainSuffix, "c.example", redacted)
	if err != nil || !matched || act.Target().Username != "alice" || !act.Target().Password.EqualString("same-pass") {
		t.Fatalf("identical separate boxes = (%+v, %v, %v), want unambiguous match", act, matched, err)
	}

	diffPass := mkRule("b.example", "alice", secret.New("other-pass"))
	if _, _, err := sys.ResolveRedactedProxyAction([]sys.ProxyRule{same1, diffPass}, sys.ProxyRuleKindDomainSuffix, "c.example", redacted); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("differing password err = %v, want ErrInvalidProxyRule", err)
	}

	diffUser := mkRule("b.example", "bob", secret.New("same-pass"))
	if _, _, err := sys.ResolveRedactedProxyAction([]sys.ProxyRule{same1, diffUser}, sys.ProxyRuleKindDomainSuffix, "c.example", redacted); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("differing username err = %v, want ErrInvalidProxyRule", err)
	}

	nonePW := mkRule("a.example", "alice", secret.None())
	emptyPW := mkRule("b.example", "alice", secret.New(""))
	if _, _, err := sys.ResolveRedactedProxyAction([]sys.ProxyRule{nonePW, emptyPW}, sys.ProxyRuleKindDomainSuffix, "c.example", redacted); !errors.Is(err, sys.ErrInvalidProxyRule) {
		t.Fatalf("None vs empty password err = %v, want ErrInvalidProxyRule", err)
	}
}

func mustKeywordRuleWithTrackedBox(t *testing.T, keyword, rawProxy string) (*sys.KeywordRule, secret.Box) {
	t.Helper()
	act, err := sys.ParseProxyRuleAction(rawProxy)
	if err != nil {
		t.Fatalf("ParseProxyRuleAction(%q): %v", rawProxy, err)
	}
	box := act.Target().Password
	rule, err := sys.NewKeywordRule(keyword, act)
	if err != nil {
		t.Fatalf("NewKeywordRule(%q): %v", keyword, err)
	}
	return rule, box
}
