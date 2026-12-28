package routeprefix_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/routeprefix"
)

func TestReservedPrefixesFreshCopy(t *testing.T) {
	want := []string{"/kakera", "/healthz", "/metrics", "/debug"}
	got := routeprefix.ReservedPrefixes()
	if !slices.Equal(got, want) {
		t.Fatalf("ReservedPrefixes() = %v, want %v", got, want)
	}
	got[0] = "/mutated"
	got2 := routeprefix.ReservedPrefixes()
	if !slices.Equal(got2, want) {
		t.Fatalf("mutating ReservedPrefixes() leaked into subsequent call: %v, want %v", got2, want)
	}
}

func TestValidateCompatPrefix(t *testing.T) {
	maxLenValid := "/" + strings.Repeat("a", routeprefix.MaxPrefixBytes-1)
	overMaxLen := "/" + strings.Repeat("a", routeprefix.MaxPrefixBytes)

	valid := []string{
		"",
		"/compat/aria2",
		"/compat/qbittorrent",
		"/compat/transmission",
		"/jsonrpc",
		"/jsonrpc/v1",
		"/api",
		"/api/v1",
		"/api/v2",
		"/transmission/rpc",
		"/kakerav2",
		"/kakera-compat",
		"/healthz2",
		"/metrics_v1",
		"/debugger",
		"/compat/kakera",
		"/compat/healthz",
		"/v1.2_beta~test-0",
		"/a",
		"/A/B/C",
		"/...",
		"/compat/.../x",
		"/.well-known",
		"/a..b",
		maxLenValid,
	}
	for _, p := range valid {
		if err := routeprefix.ValidateCompatPrefix(p); err != nil {
			t.Errorf("ValidateCompatPrefix(%q) unexpected error: %v", p, err)
		}
		if p == "" {
			if err := routeprefix.ValidateNonEmptyCompatPrefix(p); !errors.Is(err, routeprefix.ErrInvalidPrefix) {
				t.Errorf("ValidateNonEmptyCompatPrefix(%q) = %v, want ErrInvalidPrefix", p, err)
			}
		} else if err := routeprefix.ValidateNonEmptyCompatPrefix(p); err != nil {
			t.Errorf("ValidateNonEmptyCompatPrefix(%q) unexpected error: %v", p, err)
		}
	}

	invalid := []struct {
		name   string
		prefix string
	}{
		{name: "root_slash", prefix: "/"},
		{name: "double_slash_only", prefix: "//"},
		{name: "missing_leading_slash", prefix: "compat/aria2"},
		{name: "trailing_slash", prefix: "/compat/aria2/"},
		{name: "empty_inner_segment", prefix: "/compat//aria2"},
		{name: "dot_segment", prefix: "/."},
		{name: "dot_inner_segment", prefix: "/compat/./aria2"},
		{name: "dotdot_segment", prefix: "/.."},
		{name: "dotdot_inner_segment", prefix: "/compat/../aria2"},
		{name: "space", prefix: "/compat/aria 2"},
		{name: "percent_encoded", prefix: "/compat/%2e%2e"},
		{name: "query", prefix: "/compat/aria2?a=1"},
		{name: "fragment", prefix: "/compat/aria2#x"},
		{name: "semicolon", prefix: "/compat/aria2;path=/"},
		{name: "backslash", prefix: `/compat\aria2`},
		{name: "colon", prefix: "/compat/a:b"},
		{name: "non_ascii_utf8", prefix: "/compat/中文"},
		{name: "invalid_utf8_byte", prefix: "/compat/\xff"},
		{name: "c1_control_unicode", prefix: "/compat/\u0085"},
		{name: "nul_control", prefix: "/compat/a\x00b"},
		{name: "tab_control", prefix: "/compat/a\tb"},
		{name: "lf_control", prefix: "/compat/a\nb"},
		{name: "cr_control", prefix: "/compat/a\rb"},
		{name: "esc_control", prefix: "/compat/\x1b[31m"},
		{name: "del_control", prefix: "/compat/a\x7fb"},
		{name: "exceeds_max_bytes", prefix: overMaxLen},
		{name: "exceeds_max_bytes_with_control", prefix: "/\x00" + strings.Repeat("a", routeprefix.MaxPrefixBytes)},
		{name: "reserved_kakera", prefix: "/kakera"},
		{name: "reserved_kakera_upper", prefix: "/KAKERA"},
		{name: "reserved_kakera_subpath", prefix: "/kakera/api/v1"},
		{name: "reserved_kakera_mixed_subpath", prefix: "/Kakera/api/v1/tasks"},
		{name: "reserved_healthz", prefix: "/healthz"},
		{name: "reserved_healthz_mixed_subpath", prefix: "/Healthz/live"},
		{name: "reserved_metrics", prefix: "/metrics"},
		{name: "reserved_metrics_upper_subpath", prefix: "/METRICS/prom"},
		{name: "reserved_debug", prefix: "/debug"},
		{name: "reserved_debug_subpath", prefix: "/Debug/pprof"},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := routeprefix.ValidateCompatPrefix(tc.prefix)
			if err == nil {
				t.Fatalf("ValidateCompatPrefix(%q) = nil, want ErrInvalidPrefix", tc.prefix)
			}
			if !errors.Is(err, routeprefix.ErrInvalidPrefix) {
				t.Fatalf("ValidateCompatPrefix(%q) err = %v, want ErrInvalidPrefix", tc.prefix, err)
			}
			if containsASCIIControl(err.Error()) {
				t.Fatalf("ValidateCompatPrefix(%q) echoed raw control character in error %q", tc.prefix, err.Error())
			}
		})
	}
}

func TestValidateCompatPrefixControlCharsNotEchoedAndSecretsRedacted(t *testing.T) {
	err := routeprefix.ValidateCompatPrefix("/compat/secret-leak\r\nX-Injected: 1")
	if !errors.Is(err, routeprefix.ErrInvalidPrefix) {
		t.Fatalf("expected ErrInvalidPrefix, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-leak") || strings.Contains(err.Error(), "X-Injected") {
		t.Fatalf("control-char error must not echo input, got %q", err.Error())
	}

	secretPrefix := "https://alice:hunter2@example.com/compat"
	err = routeprefix.ValidateCompatPrefix(secretPrefix)
	if !errors.Is(err, routeprefix.ErrInvalidPrefix) {
		t.Fatalf("expected ErrInvalidPrefix, got %v", err)
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error leaked unredacted credential: %q", err.Error())
	}
	if !strings.Contains(err.Error(), redact.Placeholder) {
		t.Fatalf("error missing redaction placeholder %q: %q", redact.Placeholder, err.Error())
	}

	tokenPrefix := "/compat/a token=supersecretvalue"
	err = routeprefix.ValidateCompatPrefix(tokenPrefix)
	if !errors.Is(err, routeprefix.ErrInvalidPrefix) {
		t.Fatalf("expected ErrInvalidPrefix, got %v", err)
	}
	if strings.Contains(err.Error(), "supersecretvalue") {
		t.Fatalf("error leaked unredacted token: %q", err.Error())
	}
}

func TestPrefixesOverlap(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "empty_left_fail_closed", a: "", b: "/compat/aria2", want: true},
		{name: "empty_right_fail_closed", a: "/compat/aria2", b: "", want: true},
		{name: "both_empty_fail_closed", a: "", b: "", want: true},
		{name: "root_slash_fail_closed", a: "/", b: "/compat/aria2", want: true},
		{name: "trailing_slash_fail_closed", a: "/compat/", b: "/compat/aria2", want: true},
		{name: "missing_leading_slash_fail_closed", a: "compat/aria2", b: "/compat/qbittorrent", want: true},
		{name: "identical", a: "/compat/aria2", b: "/compat/aria2", want: true},
		{name: "case_insensitive_identical", a: "/compat/aria2", b: "/COMPAT/Aria2", want: true},
		{name: "parent_child", a: "/compat", b: "/compat/aria2", want: true},
		{name: "child_parent", a: "/compat/aria2", b: "/compat", want: true},
		{name: "case_insensitive_parent_child", a: "/COMPAT", b: "/compat/aria2/v1", want: true},
		{name: "sibling_shared_string_prefix", a: "/compat/aria2", b: "/compat/aria20", want: false},
		{name: "sibling_reverse", a: "/compat/aria20", b: "/compat/aria2", want: false},
		{name: "distinct_defaults", a: "/compat/aria2", b: "/compat/qbittorrent", want: false},
		{name: "api_vs_apiv2", a: "/api", b: "/apiv2", want: false},
		{name: "api_vs_api_sub", a: "/api", b: "/API/v2", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := routeprefix.PrefixesOverlap(tc.a, tc.b); got != tc.want {
				t.Fatalf("PrefixesOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			if sym := routeprefix.PrefixesOverlap(tc.b, tc.a); sym != tc.want {
				t.Fatalf("PrefixesOverlap(%q, %q) symmetry mismatch = %v, want %v", tc.b, tc.a, sym, tc.want)
			}
		})
	}
}

func TestPrefixesDisjoint(t *testing.T) {
	if err := routeprefix.PrefixesDisjoint(); err != nil {
		t.Fatalf("PrefixesDisjoint() empty call failed: %v", err)
	}
	if err := routeprefix.PrefixesDisjoint("/compat/aria2"); err != nil {
		t.Fatalf("PrefixesDisjoint single valid prefix failed: %v", err)
	}
	if err := routeprefix.PrefixesDisjoint("/compat/aria2", "/compat/qbittorrent", "/compat/transmission"); err != nil {
		t.Fatalf("PrefixesDisjoint default compat prefixes failed: %v", err)
	}
	if err := routeprefix.PrefixesDisjoint("/compat/aria2", "/compat/aria20", "/jsonrpc"); err != nil {
		t.Fatalf("PrefixesDisjoint non-overlapping sibling prefixes failed: %v", err)
	}

	invalidCases := [][]string{
		{""},
		{"/compat/aria2", ""},
		{"/compat/aria2", "/kakera"},
		{"/compat/aria2", "/compat/aria2", ""},
		{"/compat/aria2", "/compat/bad/"},
	}
	for _, inputs := range invalidCases {
		err := routeprefix.PrefixesDisjoint(inputs...)
		if !errors.Is(err, routeprefix.ErrInvalidPrefix) {
			t.Errorf("PrefixesDisjoint(%v) err = %v, want ErrInvalidPrefix", inputs, err)
		}
	}

	conflictCases := [][]string{
		{"/compat/aria2", "/compat/aria2"},
		{"/compat/aria2", "/COMPAT/ARIA2"},
		{"/compat", "/compat/aria2"},
		{"/compat/aria2", "/compat"},
		{"/compat/qbittorrent", "/compat/aria2", "/compat/aria2/v2"},
	}
	for _, inputs := range conflictCases {
		err := routeprefix.PrefixesDisjoint(inputs...)
		if !errors.Is(err, routeprefix.ErrPrefixConflict) {
			t.Errorf("PrefixesDisjoint(%v) err = %v, want ErrPrefixConflict", inputs, err)
		}
	}
	if err := routeprefix.CompatRoutesDisjoint(); err != nil {
		t.Fatalf("CompatRoutesDisjoint() empty call failed: %v", err)
	}
	unprefixedAll := []routeprefix.CompatRoute{
		{Prefix: "", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
		{Prefix: "", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
		{Prefix: "", IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute},
	}
	if err := routeprefix.CompatRoutesDisjoint(unprefixedAll...); err != nil {
		t.Fatalf("CompatRoutesDisjoint(all unprefixed defaults) failed: %v", err)
	}
	mixedOK := [][]routeprefix.CompatRoute{
		{
			{Prefix: "", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "/qb", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
			{Prefix: "", IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute},
		},
		{
			{Prefix: "/api/v1", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
			{Prefix: "/transmission/other", IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute},
		},
	}
	for _, routes := range mixedOK {
		if err := routeprefix.CompatRoutesDisjoint(routes...); err != nil {
			t.Errorf("CompatRoutesDisjoint(%+v) unexpected error: %v", routes, err)
		}
	}
	compatConflicts := [][]routeprefix.CompatRoute{
		{
			{Prefix: "", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "/jsonrpc", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
		},
		{
			{Prefix: "", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "/JSONRPC/sub", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
		},
		{
			{Prefix: "/api", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
		},
		{
			{Prefix: "/api/v2/extra", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
		},
		{
			{Prefix: "/transmission", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "", IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute},
		},
		{
			{Prefix: "/compat", IntrinsicRoute: routeprefix.Aria2IntrinsicRoute},
			{Prefix: "/compat", IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute},
		},
	}
	for _, routes := range compatConflicts {
		if err := routeprefix.CompatRoutesDisjoint(routes...); !errors.Is(err, routeprefix.ErrPrefixConflict) {
			t.Errorf("CompatRoutesDisjoint(%+v) = %v, want ErrPrefixConflict", routes, err)
		}
	}
	if err := routeprefix.CompatRoutesDisjoint(routeprefix.CompatRoute{Prefix: "", IntrinsicRoute: ""}); !errors.Is(err, routeprefix.ErrInvalidPrefix) {
		t.Fatalf("CompatRoutesDisjoint(empty intrinsic) = %v, want ErrInvalidPrefix", err)
	}
}

func TestMatchSegmentPrefix(t *testing.T) {
	cases := []struct {
		name     string
		reqPath  string
		prefix   string
		wantRest string
		wantOK   bool
	}{
		{name: "exact_match", reqPath: "/compat/aria2", prefix: "/compat/aria2", wantRest: "", wantOK: true},
		{name: "subpath_match", reqPath: "/compat/aria2/jsonrpc", prefix: "/compat/aria2", wantRest: "/jsonrpc", wantOK: true},
		{name: "trailing_slash_subpath", reqPath: "/compat/aria2/", prefix: "/compat/aria2", wantRest: "/", wantOK: true},
		{name: "nested_subpath", reqPath: "/compat/qbittorrent/api/v2/auth/login", prefix: "/compat/qbittorrent", wantRest: "/api/v2/auth/login", wantOK: true},
		{name: "non_boundary_sibling_rejected", reqPath: "/compat/aria20", prefix: "/compat/aria2", wantRest: "", wantOK: false},
		{name: "non_boundary_sibling_subpath_rejected", reqPath: "/compat/aria20/jsonrpc", prefix: "/compat/aria2", wantRest: "", wantOK: false},
		{name: "case_sensitive_mismatch", reqPath: "/COMPAT/aria2/jsonrpc", prefix: "/compat/aria2", wantRest: "", wantOK: false},
		{name: "shorter_req_path", reqPath: "/compat", prefix: "/compat/aria2", wantRest: "", wantOK: false},
		{name: "empty_req_path", reqPath: "", prefix: "/compat/aria2", wantRest: "", wantOK: false},
		{name: "empty_prefix_fail_closed", reqPath: "/compat/aria2", prefix: "", wantRest: "", wantOK: false},
		{name: "root_prefix_fail_closed", reqPath: "/compat/aria2", prefix: "/", wantRest: "", wantOK: false},
		{name: "root_on_root_fail_closed", reqPath: "/", prefix: "/", wantRest: "", wantOK: false},
		{name: "trailing_slash_prefix_fail_closed", reqPath: "/compat/aria2/jsonrpc", prefix: "/compat/aria2/", wantRest: "", wantOK: false},
		{name: "missing_leading_slash_prefix_fail_closed", reqPath: "compat/aria2/jsonrpc", prefix: "compat/aria2", wantRest: "", wantOK: false},
		{name: "native_api_prefix_supported", reqPath: "/kakera/api/v1/tasks", prefix: "/kakera/api/v1", wantRest: "/tasks", wantOK: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rest, ok := routeprefix.MatchSegmentPrefix(tc.reqPath, tc.prefix)
			if rest != tc.wantRest || ok != tc.wantOK {
				t.Fatalf("MatchSegmentPrefix(%q, %q) = (%q, %v), want (%q, %v)",
					tc.reqPath, tc.prefix, rest, ok, tc.wantRest, tc.wantOK)
			}
		})
	}
}

func TestCookiePath(t *testing.T) {
	got, err := routeprefix.CookiePath("/compat/qbittorrent")
	if err != nil || got != "/compat/qbittorrent/" {
		t.Fatalf("CookiePath(/compat/qbittorrent) = (%q, %v), want (\"/compat/qbittorrent/\", nil)", got, err)
	}

	bad := []string{"", "/", "/kakera", "/KAKERA/api", "/compat/qb/", "/compat/qb;Path=/", "/compat/qb\r\nX: 1"}
	for _, p := range bad {
		got, err := routeprefix.CookiePath(p)
		if !errors.Is(err, routeprefix.ErrInvalidPrefix) || got != "" {
			t.Errorf("CookiePath(%q) = (%q, %v), want (\"\", ErrInvalidPrefix)", p, got, err)
		}
	}

	gotUnprefixed, err := routeprefix.CompatCookiePath("", routeprefix.QBittorrentIntrinsicRoute)
	if err != nil || gotUnprefixed != "/api/v2/" {
		t.Fatalf("CompatCookiePath(\"\", /api/v2) = (%q, %v), want (\"/api/v2/\", nil)", gotUnprefixed, err)
	}
	gotPrefixed, err := routeprefix.CompatCookiePath("/qb", routeprefix.QBittorrentIntrinsicRoute)
	if err != nil || gotPrefixed != "/qb/" {
		t.Fatalf("CompatCookiePath(/qb, /api/v2) = (%q, %v), want (\"/qb/\", nil)", gotPrefixed, err)
	}
	if _, err := routeprefix.CompatCookiePath("/", routeprefix.QBittorrentIntrinsicRoute); !errors.Is(err, routeprefix.ErrInvalidPrefix) {
		t.Fatalf("CompatCookiePath(\"/\", /api/v2) err = %v, want ErrInvalidPrefix", err)
	}
}

func FuzzValidateCompatPrefix(f *testing.F) {
	seeds := []string{
		"",
		"/",
		"//",
		"/kakera",
		"/KAKERA/api/v1",
		"/api",
		"/api/v2",
		"/healthz",
		"/metrics",
		"/debug",
		"/jsonrpc",
		"/transmission/rpc",
		"/compat/aria2",
		"/compat/qbittorrent",
		"/compat/transmission",
		"/compat/aria2/",
		"/compat//aria2",
		"/compat/./aria2",
		"/compat/../aria2",
		"/compat/\x00",
		"/compat/\x7f",
		"/compat/a;b",
		"/" + strings.Repeat("a", routeprefix.MaxPrefixBytes-1),
		"/" + strings.Repeat("a", routeprefix.MaxPrefixBytes),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, prefix string) {
		err := routeprefix.ValidateCompatPrefix(prefix)
		if err != nil {
			if !errors.Is(err, routeprefix.ErrInvalidPrefix) {
				t.Fatalf("ValidateCompatPrefix(%q) returned non-ErrInvalidPrefix: %v", prefix, err)
			}
			if containsASCIIControl(err.Error()) {
				t.Fatalf("ValidateCompatPrefix(%q) echoed raw control byte in %q", prefix, err.Error())
			}
			if _, cookieErr := routeprefix.CookiePath(prefix); !errors.Is(cookieErr, routeprefix.ErrInvalidPrefix) {
				t.Fatalf("CookiePath(%q) err = %v, want ErrInvalidPrefix", prefix, cookieErr)
			}
			if _, compatCookieErr := routeprefix.CompatCookiePath(prefix, routeprefix.QBittorrentIntrinsicRoute); !errors.Is(compatCookieErr, routeprefix.ErrInvalidPrefix) {
				t.Fatalf("CompatCookiePath(%q) err = %v, want ErrInvalidPrefix", prefix, compatCookieErr)
			}
			return
		}
		if prefix == "" {
			if _, cookieErr := routeprefix.CookiePath(prefix); !errors.Is(cookieErr, routeprefix.ErrInvalidPrefix) {
				t.Fatalf("CookiePath(\"\") err = %v, want ErrInvalidPrefix", cookieErr)
			}
			cp, err := routeprefix.CompatCookiePath(prefix, routeprefix.QBittorrentIntrinsicRoute)
			if err != nil || cp != "/api/v2/" {
				t.Fatalf("CompatCookiePath(\"\", /api/v2) = (%q, %v), want (\"/api/v2/\", nil)", cp, err)
			}
			return
		}
		assertValidCompatPrefixInvariants(t, prefix)
	})
}

func assertValidCompatPrefixInvariants(t *testing.T, prefix string) {
	t.Helper()
	if len(prefix) < 2 || len(prefix) > routeprefix.MaxPrefixBytes {
		t.Fatalf("accepted out-of-range length prefix %q (%d)", prefix, len(prefix))
	}
	if prefix[0] != '/' || prefix[len(prefix)-1] == '/' {
		t.Fatalf("accepted malformed slash shape %q", prefix)
	}
	if containsASCIIControl(prefix) || strings.Contains(prefix, "//") {
		t.Fatalf("accepted forbidden bytes or empty segment in %q", prefix)
	}
	for seg := range strings.SplitSeq(prefix[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			t.Fatalf("accepted forbidden dot/empty segment %q in %q", seg, prefix)
		}
	}
	for _, reserved := range routeprefix.ReservedPrefixes() {
		if routeprefix.PrefixesOverlap(prefix, reserved) {
			t.Fatalf("accepted reserved-overlapping prefix %q (reserved %q)", prefix, reserved)
		}
	}
	cp, err := routeprefix.CookiePath(prefix)
	if err != nil || cp != prefix+"/" {
		t.Fatalf("CookiePath(%q) = (%q, %v), want (%q, nil)", prefix, cp, err, prefix+"/")
	}
	if rest, ok := routeprefix.MatchSegmentPrefix(prefix, prefix); !ok || rest != "" {
		t.Fatalf("MatchSegmentPrefix(%q, %q) = (%q, %v), want (\"\", true)", prefix, prefix, rest, ok)
	}
	if rest, ok := routeprefix.MatchSegmentPrefix(prefix+"/sub", prefix); !ok || rest != "/sub" {
		t.Fatalf("MatchSegmentPrefix(%q, %q) = (%q, %v), want (\"/sub\", true)", prefix+"/sub", prefix, rest, ok)
	}
	if rest, ok := routeprefix.MatchSegmentPrefix(prefix+"x", prefix); ok || rest != "" {
		t.Fatalf("MatchSegmentPrefix(%q, %q) = (%q, %v), want (\"\", false)", prefix+"x", prefix, rest, ok)
	}
	if !routeprefix.PrefixesOverlap(prefix, strings.ToUpper(prefix)) {
		t.Fatalf("PrefixesOverlap(%q, upper) = false, want true", prefix)
	}
	if err := routeprefix.PrefixesDisjoint(prefix); err != nil {
		t.Fatalf("PrefixesDisjoint(%q) = %v, want nil", prefix, err)
	}
	if err := routeprefix.PrefixesDisjoint(prefix, prefix); !errors.Is(err, routeprefix.ErrPrefixConflict) {
		t.Fatalf("PrefixesDisjoint(%q, %q) = %v, want ErrPrefixConflict", prefix, prefix, err)
	}
}

func containsASCIIControl(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
