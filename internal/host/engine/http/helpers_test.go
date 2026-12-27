package http

import (
	"context"
	"errors"
	"fmt"
	"math"
	nethttp "net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func TestParseContentRangeEdgeCases(t *testing.T) {
	valid := []struct {
		header string
		want   contentRange
	}{
		{"bytes 0-0/1", contentRange{start: 0, endInclusive: 0, total: 1}},
		{"BYTES 100-199/1000", contentRange{start: 100, endInclusive: 199, total: 1000}},
		{"bytes 0-9/*", contentRange{start: 0, endInclusive: 9, total: task.UnknownLength}},
		{"bytes 0-9223372036854775806/*", contentRange{start: 0, endInclusive: math.MaxInt64 - 1, total: task.UnknownLength}},
		{"bytes 0-9223372036854775806/9223372036854775807", contentRange{start: 0, endInclusive: math.MaxInt64 - 1, total: math.MaxInt64}},
		{"bytes */0", contentRange{unsatisfied: true, total: 0}},
		{"bytes */4096", contentRange{unsatisfied: true, total: 4096}},
	}
	for _, tc := range valid {
		got, err := parseContentRange(tc.header)
		if err != nil {
			t.Errorf("parseContentRange(%q) unexpected err: %v", tc.header, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseContentRange(%q) = %+v, want %+v", tc.header, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"items 0-9/10",
		"bytes 0-9",
		"bytes */*",
		"bytes -1-9/10",
		"bytes 10-5/20",
		"bytes 0-10/10",
		"bytes 0-9223372036854775807/*",
		"bytes 1-9223372036854775807/*",
		"bytes 0-9223372036854775807/9223372036854775807",
		"bytes a-b/10",
		"bytes 0-1/-5",
	}
	for _, raw := range invalid {
		if _, err := parseContentRange(raw); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("parseContentRange(%q) err = %v, want ErrInvalidArgument", raw, err)
		}
	}
}

func TestContentRangeSpanOverflowGuard(t *testing.T) {
	tests := []struct {
		name   string
		cr     contentRange
		want   int64
		wantOK bool
	}{
		{name: "single byte", cr: contentRange{start: 0, endInclusive: 0, total: 1}, want: 1, wantOK: true},
		{name: "max representable span", cr: contentRange{start: 0, endInclusive: math.MaxInt64 - 1, total: task.UnknownLength}, want: math.MaxInt64, wantOK: true},
		{name: "offset max span", cr: contentRange{start: 1, endInclusive: math.MaxInt64, total: task.UnknownLength}, want: math.MaxInt64, wantOK: true},
		{name: "int64 span overflow", cr: contentRange{start: 0, endInclusive: math.MaxInt64, total: task.UnknownLength}, want: 0, wantOK: false},
		{name: "unsatisfied", cr: contentRange{unsatisfied: true, total: 0}, want: 0, wantOK: false},
		{name: "inverted", cr: contentRange{start: 10, endInclusive: 5, total: 20}, want: 0, wantOK: false},
		{name: "negative start", cr: contentRange{start: -1, endInclusive: 5, total: 20}, want: 0, wantOK: false},
	}
	for _, tc := range tests {
		got, ok := contentRangeSpan(tc.cr)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("%s: contentRangeSpan(%+v) = (%d, %v), want (%d, %v)", tc.name, tc.cr, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestParseRetryAfterEdgeCases(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		raw  string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"-10", 0},
		{"30", 30 * time.Second},
		{"9223372036854775807", time.Duration(math.MaxInt64)},
		{"99999999999999999999999999999", time.Duration(math.MaxInt64)},
		{"-99999999999999999999999999999", 0},
		{now.Add(90 * time.Second).Format(nethttp.TimeFormat), 90 * time.Second},
		{now.Add(-5 * time.Second).Format(nethttp.TimeFormat), 0},
		{"not-a-date", 0},
	}
	for _, tc := range tests {
		if got := parseRetryAfter(tc.raw, now); got != tc.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestRedirectChainCredentialStrippingEdgeCases(t *testing.T) {
	mustReq := func(raw string) *nethttp.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		return &nethttp.Request{URL: u}
	}

	viaSame := []*nethttp.Request{mustReq("https://cdn.example/a")}
	if redirectChainMustStripCredentials(mustReq("https://CDN.EXAMPLE:443/b").URL, viaSame) {
		t.Error("canonical default :443 redirect should preserve credentials")
	}

	if !redirectChainMustStripCredentials(mustReq("https://cdn.example:8443/b").URL, viaSame) {
		t.Error("port change redirect must strip credentials")
	}

	if !redirectChainMustStripCredentials(mustReq("https://sub.cdn.example/b").URL, viaSame) {
		t.Error("subdomain redirect must strip credentials")
	}

	viaBounce := []*nethttp.Request{
		mustReq("https://cdn.example/a"),
		mustReq("http://cdn.example/b"),
	}
	if !redirectChainMustStripCredentials(mustReq("https://cdn.example/c").URL, viaBounce) {
		t.Error("https->http->https bounce-back redirect must strip credentials")
	}
}

func TestResolveOverrideProxyVariants(t *testing.T) {
	none, err := resolveOverrideProxy(algebraic.None[option.ProxyOverride]())
	if err != nil || none.IsValid() {
		t.Fatalf("None proxy override = (%+v, %v), want invalid zero target", none, err)
	}

	var zeroOverride option.ProxyOverride
	if _, err := resolveOverrideProxy(algebraic.Some(zeroOverride)); !errors.Is(err, ErrInvalidProxy) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero ProxyOverride err = %v, want ErrInvalidProxy + ErrInvalidArgument", err)
	}

	direct, err := resolveOverrideProxy(algebraic.Some(option.DirectProxyOverride()))
	if err != nil || !direct.IsValid() || direct.Kind != ports.ProxyKindDirect {
		t.Fatalf("direct proxy override = (%+v, %v), want ProxyKindDirect", direct, err)
	}

	po, err := option.ParseProxyOverride("http://127.0.0.1:8080")
	if err != nil {
		t.Fatalf("ParseProxyOverride: %v", err)
	}
	target, err := resolveOverrideProxy(algebraic.Some(po))
	if err != nil || target.Kind != ports.ProxyKindHTTP || target.Address != "127.0.0.1:8080" {
		t.Fatalf("http proxy override = (%+v, %v)", target, err)
	}

	if _, err := parseOverrideProxyURL("   "); !errors.Is(err, ErrInvalidProxy) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("empty proxy URL err = %v, want ErrInvalidProxy + ErrInvalidArgument", err)
	}

	target, err = parseOverrideProxyURL("https://alice@proxy.example")
	if err != nil || target.Kind != ports.ProxyKindHTTPS || target.Address != "proxy.example:443" || target.Username != "alice" || target.Password.IsValid() {
		t.Fatalf("https user-only proxy = (%+v, %v)", target, err)
	}

	target, err = parseOverrideProxyURL("socks5://[::1]")
	if err != nil || target.Kind != ports.ProxyKindSOCKS5 || target.Address != "[::1]:1080" {
		t.Fatalf("ipv6 socks5 default port = (%+v, %v)", target, err)
	}

	target, err = parseOverrideProxyURL("socks5h://127.0.0.1:65535/")
	if err != nil || target.Kind != ports.ProxyKindSOCKS5 || target.Address != "127.0.0.1:65535" {
		t.Fatalf("socks5h max valid port = (%+v, %v)", target, err)
	}

	badCases := []string{
		"127.0.0.1:8080",
		"alice:pass@127.0.0.1:8080",
		"http://bad\nproxy:8080",
		"http://",
		"ftp://user:ftpsecret@proxy:21",
		"http://127.0.0.1:0",
		"http://127.0.0.1:65536",
		"http://127.0.0.1:99999",
		"http://127.0.0.1:",
		"http://127.0.0.1:8080/path",
		"http://127.0.0.1:8080?q=1",
		"http://127.0.0.1:8080#frag",
	}
	for _, bad := range badCases {
		_, err := parseOverrideProxyURL(bad)
		if !errors.Is(err, ErrInvalidProxy) || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("parseOverrideProxyURL(%q) err = %v, want ErrInvalidProxy + ErrInvalidArgument", bad, err)
		}
		if err != nil && strings.Contains(err.Error(), "ftpsecret") {
			t.Errorf("parseOverrideProxyURL(%q) leaked password: %q", bad, err.Error())
		}
	}
}

func TestTransportEntryReleaseClosesIdleWhenRetired(t *testing.T) {
	entry := &transportEntry{
		transport: &nethttp.Transport{},
	}
	entry.refs.Store(1)
	entry.retired.Store(true)
	entry.finishRetire()
	entry.release()
	if got := entry.refs.Load(); got != 0 {
		t.Fatalf("entry.refs = %d after release, want 0", got)
	}
}

type failingDNSResolver struct {
	err   error
	addrs []netip.Addr
}

func (r failingDNSResolver) LookupIPAddr(_ context.Context, _ string) ([]netip.Addr, error) {
	return r.addrs, r.err
}

func TestCustomDNSFailureReturnsTransientRemote(t *testing.T) {
	f, err := NewFetcher(Config{
		DNS: failingDNSResolver{err: errors.New("dns server unreachable")},
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	_, err = f.Probe(context.Background(), []string{"http://nonexistent.kakera.test/file.bin"}, ports.FetchOptions{})
	if !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("DNS error Probe = %v, want ErrTransientRemote", err)
	}

	fEmpty, err := NewFetcher(Config{
		DNS: failingDNSResolver{addrs: nil},
	})
	if err != nil {
		t.Fatalf("NewFetcher(empty): %v", err)
	}
	defer func() { _ = fEmpty.Close() }()

	_, err = fEmpty.Probe(context.Background(), []string{"http://empty.kakera.test/file.bin"}, ports.FetchOptions{})
	if !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("empty DNS Probe = %v, want ErrTransientRemote", err)
	}
}

func TestHTTP3CooldownCacheBoundsExpiryAndClose(t *testing.T) {
	if _, err := NewFetcher(Config{HTTP3Cooldown: -time.Second}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative HTTP3Cooldown err = %v, want ErrInvalidConfig", err)
	}

	f, err := NewFetcher(Config{EnableHTTP3: true})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	if f.cfg.HTTP3Cooldown != DefaultHTTP3Cooldown {
		t.Fatalf("default HTTP3Cooldown = %v, want %v", f.cfg.HTTP3Cooldown, DefaultHTTP3Cooldown)
	}

	base := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	f.recordHTTP3FailureAt("cdn.example:443", base)
	if !f.isHTTP3InCooldownAt("cdn.example:443", base.Add(DefaultHTTP3Cooldown-time.Nanosecond)) {
		t.Fatal("authority expected in cooldown right before TTL expiry")
	}
	if f.isHTTP3InCooldownAt("cdn.example:443", base.Add(DefaultHTTP3Cooldown)) {
		t.Fatal("authority expected expired at TTL boundary")
	}

	for i := range maxHTTP3CooldownEntries + 20 {
		host := fmt.Sprintf("host-%03d.example:443", i)
		f.recordHTTP3FailureAt(host, base.Add(time.Duration(i)*time.Second))
	}
	f.h3CooldownMu.Lock()
	cacheLen := len(f.h3Cooldown)
	f.h3CooldownMu.Unlock()
	if cacheLen != maxHTTP3CooldownEntries {
		t.Fatalf("h3Cooldown len = %d, want %d", cacheLen, maxHTTP3CooldownEntries)
	}
	if f.isHTTP3InCooldownAt("host-000.example:443", base.Add(20*time.Second)) {
		t.Error("oldest cooldown entry host-000 should have been evicted")
	}
	if !f.isHTTP3InCooldownAt("host-275.example:443", base.Add(20*time.Second)) {
		t.Error("newest cooldown entry host-275 should still be active")
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.recordHTTP3FailureAt("post-close.example:443", base)
	f.h3CooldownMu.Lock()
	afterCloseLen := len(f.h3Cooldown)
	f.h3CooldownMu.Unlock()
	if afterCloseLen != 0 {
		t.Fatalf("h3Cooldown len after Close = %d, want 0", afterCloseLen)
	}
}
