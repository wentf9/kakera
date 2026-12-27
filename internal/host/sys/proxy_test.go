package sys_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type proxyParseCase struct {
	name     string
	raw      string
	wantKind ports.ProxyKind
	wantAddr string
	wantUser string
	wantPass string
	hasPass  bool
}

func assertParsedProxyTarget(t *testing.T, tc proxyParseCase) {
	t.Helper()
	target, err := sys.ParseProxyTarget(tc.raw)
	if err != nil {
		t.Fatalf("ParseProxyTarget(%q): %v", tc.raw, err)
	}

	if !target.IsValid() {
		t.Fatalf("target.IsValid() = false for %q", tc.raw)
	}
	if target.Kind != tc.wantKind {
		t.Errorf("Kind = %v, want %v", target.Kind, tc.wantKind)
	}
	if target.Address != tc.wantAddr {
		t.Errorf("Address = %q, want %q", target.Address, tc.wantAddr)
	}
	if target.Username != tc.wantUser {
		t.Errorf("Username = %q, want %q", target.Username, tc.wantUser)
	}
	if !tc.hasPass {
		if target.Password.IsValid() {
			t.Fatalf("expected invalid/unset Password, got valid=%v", target.Password.IsValid())
		}
		return
	}
	if !target.Password.IsValid() {
		t.Fatalf("expected valid Password secret.Box")
	}
	if !target.Password.EqualString(tc.wantPass) {
		t.Error("Password secret.Box did not match expected password")
	}
	if strings.Contains(target.String(), tc.wantPass) {
		t.Fatalf("target.String() leaked password: %s", target.String())
	}
}

func TestParseProxyTarget_ValidSchemesAndCredentials(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []proxyParseCase{
		{
			name:     "empty-direct",
			raw:      "   ",
			wantKind: ports.ProxyKindDirect,
		},
		{
			name:     "http-explicit-port",
			raw:      "http://proxy.local:8080",
			wantKind: ports.ProxyKindHTTP,
			wantAddr: "proxy.local:8080",
		},
		{
			name:     "http-default-port-trailing-slash",
			raw:      "HTTP://proxy.local/",
			wantKind: ports.ProxyKindHTTP,
			wantAddr: "proxy.local:80",
		},
		{
			name:     "https-default-port-with-auth",
			raw:      "https://alice:s3cr3t@proxy.example.com",
			wantKind: ports.ProxyKindHTTPS,
			wantAddr: "proxy.example.com:443",
			wantUser: "alice",
			wantPass: "s3cr3t",
			hasPass:  true,
		},
		{
			name:     "socks5-ipv6-with-auth",
			raw:      "socks5://bob:p%40ssword@[::1]:1080",
			wantKind: ports.ProxyKindSOCKS5,
			wantAddr: "[::1]:1080",
			wantUser: "bob",
			wantPass: "p@ssword",
			hasPass:  true,
		},
		{
			name:     "socks5h-default-port",
			raw:      "socks5h://127.0.0.1",
			wantKind: ports.ProxyKindSOCKS5,
			wantAddr: "127.0.0.1:1080",
		},
		{
			name:     "socks5-username-only",
			raw:      "socks5://onlyuser@127.0.0.1:1080",
			wantKind: ports.ProxyKindSOCKS5,
			wantAddr: "127.0.0.1:1080",
			wantUser: "onlyuser",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertParsedProxyTarget(t, tc)
		})
	}
}

func TestParseProxyTarget_ErrorsAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretPW = "SuperSecretProxyPass987"
	cases := []struct {
		name    string
		raw     string
		wantErr error
	}{
		{
			name:    "missing-scheme",
			raw:     "user:" + secretPW + "@127.0.0.1:8080",
			wantErr: sys.ErrInvalidProxyURL,
		},
		{
			name:    "unsupported-scheme-socks4",
			raw:     "socks4://user:" + secretPW + "@127.0.0.1:1080",
			wantErr: sys.ErrUnsupportedProxyScheme,
		},
		{
			name:    "invalid-port",
			raw:     "http://user:" + secretPW + "@127.0.0.1:99999",
			wantErr: sys.ErrInvalidProxyURL,
		},
		{
			name:    "non-empty-path",
			raw:     "http://user:" + secretPW + "@127.0.0.1:8080/proxy",
			wantErr: sys.ErrInvalidProxyURL,
		},
		{
			name:    "query-rejected",
			raw:     "http://user:" + secretPW + "@127.0.0.1:8080?token=" + secretPW,
			wantErr: sys.ErrInvalidProxyURL,
		},
		{
			name:    "control-char-rejected",
			raw:     "http://user:" + secretPW + "@127.0.0.1:8080\r\n",
			wantErr: sys.ErrInvalidProxyURL,
		},
		{
			name:    "missing-host",
			raw:     "socks5://user:" + secretPW + "@:1080",
			wantErr: sys.ErrInvalidProxyURL,
		},
		{
			name:    "space-in-password-still-redacted",
			raw:     "http://user:Sec " + secretPW + "@127.0.0.1:8080",
			wantErr: sys.ErrInvalidProxyURL,
		},
		{
			name:    "socks5-password-too-long",
			raw:     "socks5://u:" + strings.Repeat("a", 256) + "@127.0.0.1:1080",
			wantErr: sys.ErrSOCKS5Auth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sys.ParseProxyTarget(tc.raw)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseProxyTarget error = %v, want %v", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), secretPW) {
				t.Fatalf("ParseProxyTarget error leaked password: %v", err)
			}
		})
	}
}

func TestStaticProxyRouter_NoProxyAndWipeOnClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	router, err := sys.NewStaticProxyRouter(
		"socks5://alice:mysecret@127.0.0.1:1080",
		[]string{
			"localhost, 127.0.0.1, ::1",
			".internal.lan",
			"*.corp.example",
			"exact.example.com",
			"portonly.example.com:8443",
			"10.0.0.0/8, fd00::/8",
		},
	)
	if err != nil {
		t.Fatalf("NewStaticProxyRouter: %v", err)
	}
	if !router.IsValid() {
		t.Fatal("expected router.IsValid() == true")
	}

	ctx := context.Background()
	bypassCases := []string{
		"http://localhost/file.bin",
		"https://127.0.0.1:8080/a",
		"http://[::1]/a",
		"https://api.internal.lan/v1",
		"https://sub.corp.example/v1",
		"https://exact.example.com/v1",
		"https://sub.exact.example.com/v1",
		"https://portonly.example.com:8443/v1",
		"http://10.12.34.56/iso",
		"http://[fd12::1]:9000/iso",
	}
	for _, u := range bypassCases {
		got, routeErr := router.Route(ctx, u)
		if routeErr != nil {
			t.Fatalf("Route(%q): %v", u, routeErr)
		}
		if got.Kind != ports.ProxyKindDirect {
			t.Errorf("Route(%q) = %v, want direct", u, got)
		}
	}

	proxiedCases := []string{
		"https://example.org/file.iso",
		"https://notexact.example.com/file.iso",
		"https://internal.lan/file.iso",
		"https://portonly.example.com:443/v1",
		"http://192.168.1.10/file.iso",
	}
	for _, u := range proxiedCases {
		got, routeErr := router.Route(ctx, u)
		if routeErr != nil {
			t.Fatalf("Route(%q): %v", u, routeErr)
		}
		if got.Kind != ports.ProxyKindSOCKS5 || got.Address != "127.0.0.1:1080" || got.Username != "alice" {
			t.Errorf("Route(%q) = %+v, want socks5://alice@127.0.0.1:1080", u, got)
		}
		if !got.Password.EqualString("mysecret") {
			t.Errorf("Route(%q) missing expected password secret.Box", u)
		}
	}

	if err := router.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("second Close(): %v", err)
	}
	if router.IsValid() {
		t.Fatal("router.IsValid() must be false after Close")
	}
	if _, err := router.Route(ctx, "https://example.org/file"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("Route after Close = %v, want ErrRouterClosed", err)
	}
}

func TestStaticProxyRouter_WildcardAndFailClosedZero(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilRouter *sys.StaticProxyRouter
	if nilRouter.IsValid() {
		t.Fatal("nil StaticProxyRouter must not be valid")
	}
	if _, err := nilRouter.Route(context.Background(), "https://example.com"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("nil router Route = %v, want ErrRouterClosed", err)
	}

	router, err := sys.NewStaticProxyRouter("http://127.0.0.1:8080", []string{"*"})
	if err != nil {
		t.Fatalf("NewStaticProxyRouter wildcard: %v", err)
	}
	defer func() { _ = router.Close() }()

	got, err := router.Route(context.Background(), "https://anything.example.com/file")
	if err != nil {
		t.Fatalf("Route wildcard: %v", err)
	}
	if got.Kind != ports.ProxyKindDirect {
		t.Fatalf("Route wildcard = %v, want direct", got)
	}

	if _, err := sys.NewStaticProxyRouter("http://127.0.0.1:8080", []string{"10.0.0.0/99"}); !errors.Is(err, sys.ErrInvalidProxyURL) {
		t.Fatalf("malformed no_proxy CIDR error = %v, want ErrInvalidProxyURL", err)
	}
}

func TestNormalizeNoProxyEntries(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name    string
		entries []string
		want    []string
	}{
		{
			name:    "nil-input",
			entries: nil,
			want:    nil,
		},
		{
			name:    "empty-slice",
			entries: []string{},
			want:    nil,
		},
		{
			name:    "yaml-block-scalar-trailing-newline",
			entries: []string{"localhost,127.0.0.1\n"},
			want:    []string{"localhost", "127.0.0.1"},
		},
		{
			name:    "yaml-multiline-block-scalar",
			entries: []string{"localhost,\n127.0.0.1,\r\n.internal.lan\n"},
			want:    []string{"localhost", "127.0.0.1", ".internal.lan"},
		},
		{
			name:    "tabs-spaces-and-empty-tokens",
			entries: []string{"\t localhost \r\n", "  , 127.0.0.1 \t\n ", "   ", "\t\r\n", " , , "},
			want:    []string{"localhost", "127.0.0.1"},
		},
		{
			name:    "all-whitespace-and-commas-dropped",
			entries: []string{"", "   ", "\t\r\n", " , , \n\t "},
			want:    nil,
		},
		{
			name:    "mixed-comma-and-slice-forms",
			entries: []string{"localhost, 127.0.0.1", ".internal.lan", "*.corp.example, 10.0.0.0/8\n", "[::1]:8080"},
			want:    []string{"localhost", "127.0.0.1", ".internal.lan", "*.corp.example", "10.0.0.0/8", "[::1]:8080"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origCopy := slices.Clone(tc.entries)
			got := sys.NormalizeNoProxyEntries(tc.entries)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("NormalizeNoProxyEntries(%q) = %q, want %q", tc.entries, got, tc.want)
			}
			if !slices.Equal(tc.entries, origCopy) {
				t.Fatalf("NormalizeNoProxyEntries mutated input slice: got %q, want %q", tc.entries, origCopy)
			}
		})
	}
}

func TestStaticProxyRouter_NoProxyNormalizationAndControlCharRejection(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("yaml-block-scalar-and-padded-no-proxy-matches", testStaticProxyRouterBlockScalarNoProxy)
	t.Run("all-empty-no-proxy-entries-valid-and-proxies", testStaticProxyRouterEmptyNoProxyTokens)
	t.Run("embedded-ascii-control-chars-rejected", testStaticProxyRouterRejectsControlChars)
}

func testStaticProxyRouterBlockScalarNoProxy(t *testing.T) {
	router, err := sys.NewStaticProxyRouter(
		"http://127.0.0.1:8080",
		[]string{"localhost,127.0.0.1\n", "  , .internal.lan \t\n ", "   "},
	)
	if err != nil {
		t.Fatalf("NewStaticProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	ctx := context.Background()
	for _, directURL := range []string{
		"http://localhost/file",
		"https://127.0.0.1:9000/file",
		"https://api.internal.lan/file",
	} {
		got, routeErr := router.Route(ctx, directURL)
		if routeErr != nil {
			t.Fatalf("Route(%q): %v", directURL, routeErr)
		}
		if got.Kind != ports.ProxyKindDirect {
			t.Errorf("Route(%q) = %v, want direct", directURL, got)
		}
	}

	proxied, routeErr := router.Route(ctx, "https://example.org/file")
	if routeErr != nil {
		t.Fatalf("Route(proxied): %v", routeErr)
	}
	if proxied.Kind != ports.ProxyKindHTTP || proxied.Address != "127.0.0.1:8080" {
		t.Fatalf("Route(proxied) = %+v, want http://127.0.0.1:8080", proxied)
	}
}

func testStaticProxyRouterEmptyNoProxyTokens(t *testing.T) {
	router, err := sys.NewStaticProxyRouter("http://127.0.0.1:8080", []string{"   ", "\t\n", " , , "})
	if err != nil {
		t.Fatalf("NewStaticProxyRouter(empty tokens): %v", err)
	}
	defer func() { _ = router.Close() }()

	got, err := router.Route(context.Background(), "http://localhost/file")
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if got.Kind != ports.ProxyKindHTTP {
		t.Fatalf("Route(localhost) = %+v, want http proxy when no_proxy has only empty tokens", got)
	}
}

func testStaticProxyRouterRejectsControlChars(t *testing.T) {
	badEntries := []string{
		"bad\nhost",
		"bad\rhost",
		"bad\thost",
		"bad\x00host",
		"bad\x07host",
		"bad\x1bhost",
		"bad\x7fhost",
		"fe80::1%\x1b",
	}
	for _, bad := range badEntries {
		if _, err := sys.NewStaticProxyRouter("http://127.0.0.1:8080", []string{bad}); !errors.Is(err, sys.ErrInvalidProxyURL) {
			t.Errorf("NewStaticProxyRouter(%q) err = %v, want ErrInvalidProxyURL", bad, err)
		}
	}
}

func assertRouteEquals(t *testing.T, router *sys.StaticProxyRouter, rawURL string, want ports.ProxyTarget) {
	t.Helper()
	got, err := router.Route(context.Background(), rawURL)
	if err != nil {
		t.Fatalf("Route(%q): %v", rawURL, err)
	}
	if !got.Equal(want) {
		t.Fatalf("Route(%q) = %s (user=%q hasPass=%v), want %s (user=%q hasPass=%v)",
			rawURL, got.String(), got.Username, got.Password.IsValid(),
			want.String(), want.Username, want.Password.IsValid())
	}
}

func mustParseProxyTarget(t *testing.T, raw string) ports.ProxyTarget {
	t.Helper()
	target, err := sys.ParseProxyTarget(raw)
	if err != nil {
		t.Fatalf("ParseProxyTarget(%q): %v", raw, err)
	}
	return target
}

func TestStaticProxyRouter_Update_SwitchAndNoProxy(t *testing.T) {
	defer goleak.VerifyNone(t)

	direct := ports.ProxyTarget{Kind: ports.ProxyKindDirect}
	httpTarget := mustParseProxyTarget(t, "http://alice:pw1@127.0.0.1:8080")
	socksTarget := mustParseProxyTarget(t, "socks5://bob:pw2@[::1]:1080")
	httpsNoPass := mustParseProxyTarget(t, "https://proxy.example.com:8443")

	router, err := sys.NewStaticProxyRouter("", nil)
	if err != nil {
		t.Fatalf("NewStaticProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	assertRouteEquals(t, router, "https://example.com/a", direct)

	if err := router.Update(httpTarget, []string{"localhost", ".internal.lan"}); err != nil {
		t.Fatalf("Update(http): %v", err)
	}
	assertRouteEquals(t, router, "https://example.com/a", httpTarget)
	assertRouteEquals(t, router, "http://localhost/a", direct)
	assertRouteEquals(t, router, "https://api.internal.lan/a", direct)

	if err := router.Update(socksTarget, []string{"10.0.0.0/8", "example.org"}); err != nil {
		t.Fatalf("Update(socks5): %v", err)
	}
	assertRouteEquals(t, router, "https://example.com/a", socksTarget)
	assertRouteEquals(t, router, "http://localhost/a", socksTarget)
	assertRouteEquals(t, router, "https://api.internal.lan/a", socksTarget)
	assertRouteEquals(t, router, "http://10.1.2.3/a", direct)
	assertRouteEquals(t, router, "https://example.org/a", direct)

	if err := router.Update(httpsNoPass, nil); err != nil {
		t.Fatalf("Update(https no pass): %v", err)
	}
	assertRouteEquals(t, router, "https://example.org/a", httpsNoPass)
	got, err := router.Route(context.Background(), "https://example.org/a")
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if got.Password.IsValid() {
		t.Fatal("expected Password to be unset after updating to passwordless target")
	}

	if err := router.Update(direct, []string{"localhost"}); err != nil {
		t.Fatalf("Update(direct): %v", err)
	}
	if !router.IsValid() {
		t.Fatal("router.IsValid() must stay true after Update(direct)")
	}
	assertRouteEquals(t, router, "https://example.com/a", direct)
}

func TestStaticProxyRouter_Update_DirectNormalizationAndAliasing(t *testing.T) {
	defer goleak.VerifyNone(t)

	httpTarget := mustParseProxyTarget(t, "http://127.0.0.1:8080")
	router, err := sys.NewStaticProxyRouterFromTarget(httpTarget, nil)
	if err != nil {
		t.Fatalf("NewStaticProxyRouterFromTarget: %v", err)
	}
	defer func() { _ = router.Close() }()

	noProxy := []string{"bypass.example.com"}
	if err := router.Update(httpTarget, noProxy); err != nil {
		t.Fatalf("Update(http, noProxy): %v", err)
	}
	noProxy[0] = "other.example.com"
	assertRouteEquals(t, router, "https://bypass.example.com/file", ports.ProxyTarget{Kind: ports.ProxyKindDirect})
	assertRouteEquals(t, router, "https://other.example.com/file", httpTarget)

	dirtyDirect := ports.ProxyTarget{
		Kind:     ports.ProxyKindDirect,
		Address:  "127.0.0.1:8080",
		Username: "alice",
		Password: secret.New("stray-secret"),
	}
	if err := router.Update(dirtyDirect, nil); err != nil {
		t.Fatalf("Update(dirtyDirect): %v", err)
	}
	got, err := router.Route(context.Background(), "https://example.com/file")
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if got.Kind != ports.ProxyKindDirect || got.Address != "" || got.Username != "" || got.Password.IsValid() {
		t.Fatalf("dirty direct target was not normalized: kind=%v addr=%q user=%q hasPass=%v",
			got.Kind, got.Address, got.Username, got.Password.IsValid())
	}
}

func TestStaticProxyRouter_Update_FailClosedAndZeroSideEffects(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := context.Background()
	direct := ports.ProxyTarget{Kind: ports.ProxyKindDirect}

	var nilRouter *sys.StaticProxyRouter
	if err := nilRouter.Update(direct, nil); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("nil router Update(direct) = %v, want ErrRouterClosed", err)
	}
	if err := nilRouter.Update(ports.ProxyTarget{}, nil); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("nil router Update(invalid) = %v, want ErrRouterClosed", err)
	}
	if nilRouter.IsValid() {
		t.Fatal("nil router must remain invalid")
	}

	var zeroRouter sys.StaticProxyRouter
	if err := zeroRouter.Update(direct, nil); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("zero router Update = %v, want ErrRouterClosed", err)
	}
	if zeroRouter.IsValid() {
		t.Fatal("zero router must remain invalid after Update")
	}
	if _, err := zeroRouter.Route(ctx, "https://example.com"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("zero router Route = %v, want ErrRouterClosed", err)
	}

	initialTarget := mustParseProxyTarget(t, "http://alice:keep@127.0.0.1:8080")
	router, err := sys.NewStaticProxyRouterFromTarget(initialTarget, []string{"keep.local"})
	if err != nil {
		t.Fatalf("NewStaticProxyRouterFromTarget: %v", err)
	}

	invalidCases := []struct {
		name    string
		target  ports.ProxyTarget
		noProxy []string
	}{
		{name: "zero-target"},
		{name: "missing-address", target: ports.ProxyTarget{Kind: ports.ProxyKindHTTP}},
		{name: "unknown-kind", target: ports.ProxyTarget{Kind: ports.ProxyKind(99), Address: "127.0.0.1:8080"}},
		{name: "invalid-no-proxy-http", target: mustParseProxyTarget(t, "http://127.0.0.1:9090"), noProxy: []string{"10.0.0.0/99"}},
		{name: "invalid-no-proxy-direct", target: direct, noProxy: []string{"bad\nhost"}},
	}
	for _, tc := range invalidCases {
		if updateErr := router.Update(tc.target, tc.noProxy); !errors.Is(updateErr, sys.ErrInvalidProxyURL) {
			t.Fatalf("%s: Update error = %v, want ErrInvalidProxyURL", tc.name, updateErr)
		}
		assertRouteEquals(t, router, "https://example.com/file", initialTarget)
		assertRouteEquals(t, router, "https://keep.local/file", direct)
	}

	if err := router.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := router.Update(direct, nil); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("closed router Update = %v, want ErrRouterClosed", err)
	}
	if router.IsValid() {
		t.Fatal("closed router must remain invalid after Update")
	}
	if _, err := router.Route(ctx, "https://example.com"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("closed router Route = %v, want ErrRouterClosed", err)
	}
}

func runConcurrentStaticRouteWorker(
	ctx context.Context,
	router *sys.StaticProxyRouter,
	direct, targetA, targetB ports.ProxyTarget,
	iters int,
) error {
	for range iters {
		gotExt, err := router.Route(ctx, "https://example.com/file")
		if err != nil {
			return err
		}
		if !gotExt.Equal(direct) && !gotExt.Equal(targetA) && !gotExt.Equal(targetB) {
			return fmt.Errorf("unexpected external route: %s", gotExt.String())
		}
		gotA, err := router.Route(ctx, "https://a.local/file")
		if err != nil {
			return err
		}
		if !gotA.Equal(direct) && !gotA.Equal(targetB) {
			return fmt.Errorf("unexpected a.local route (target/no_proxy mismatch): %s", gotA.String())
		}
		gotB, err := router.Route(ctx, "https://b.local/file")
		if err != nil {
			return err
		}
		if !gotB.Equal(direct) && !gotB.Equal(targetA) {
			return fmt.Errorf("unexpected b.local route (target/no_proxy mismatch): %s", gotB.String())
		}
	}
	return nil
}

func TestStaticProxyRouter_Update_ConcurrentRoute(t *testing.T) {
	defer goleak.VerifyNone(t)

	direct := ports.ProxyTarget{Kind: ports.ProxyKindDirect}
	targetA := mustParseProxyTarget(t, "http://127.0.0.1:8080")
	targetB := mustParseProxyTarget(t, "socks5://u:pw@127.0.0.1:1080")

	router, err := sys.NewStaticProxyRouterFromTarget(targetA, []string{"a.local"})
	if err != nil {
		t.Fatalf("NewStaticProxyRouterFromTarget: %v", err)
	}
	defer func() { _ = router.Close() }()

	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		for range 4 {
			if goErr := n.Go(func(workerCtx context.Context) error {
				return runConcurrentStaticRouteWorker(workerCtx, router, direct, targetA, targetB, 200)
			}); goErr != nil {
				return goErr
			}
		}
		return n.Go(func(_ context.Context) error {
			for i := range 200 {
				var updateErr error
				switch i % 4 {
				case 0:
					updateErr = router.Update(targetA, []string{"a.local"})
				case 1:
					updateErr = router.Update(targetB, []string{"b.local"})
				case 2:
					updateErr = router.Update(direct, nil)
				default:
					if badErr := router.Update(ports.ProxyTarget{}, nil); !errors.Is(badErr, sys.ErrInvalidProxyURL) {
						return fmt.Errorf("expected ErrInvalidProxyURL, got %w", badErr)
					}
				}
				if updateErr != nil {
					return updateErr
				}
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("concurrent Route/Update: %v", err)
	}
}

func TestValidateNoProxy(t *testing.T) {
	defer goleak.VerifyNone(t)

	validCases := []struct {
		name    string
		entries []string
	}{
		{name: "nil", entries: nil},
		{name: "empty-tokens", entries: []string{"  ", ", ,"}},
		{name: "mixed-valid", entries: []string{"localhost, 127.0.0.1", ".internal.lan", "*.corp.example", "10.0.0.0/8", "[::1]:8080", "*"}},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := sys.ValidateNoProxy(tc.entries); err != nil {
				t.Fatalf("ValidateNoProxy(%q) = %v, want nil", tc.entries, err)
			}
		})
	}

	invalidCases := []struct {
		name    string
		entries []string
	}{
		{name: "bad-cidr", entries: []string{"10.0.0.0/99"}},
		{name: "bad-port", entries: []string{"example.com:99999"}},
		{name: "control-char", entries: []string{"bad\nhost"}},
		{name: "empty-host", entries: []string{"."}},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if err := sys.ValidateNoProxy(tc.entries); !errors.Is(err, sys.ErrInvalidProxyURL) {
				t.Fatalf("ValidateNoProxy(%q) = %v, want ErrInvalidProxyURL", tc.entries, err)
			}
		})
	}
}
