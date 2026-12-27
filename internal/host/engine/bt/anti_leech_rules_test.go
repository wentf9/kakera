package bt

import (
	"errors"
	"math"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/ports"
)

type stubRemoteAddr string

func (a stubRemoteAddr) String() string { return string(a) }

func makePeerID(prefix string) [20]byte {
	var id [20]byte
	copy(id[:], prefix)
	return id
}

func assertInvalidAntiLeechErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig in chain, got %v", err)
	}
	if !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("expected ports.ErrInvalidArgument in chain, got %v", err)
	}
}

func TestAntiLeechMode(t *testing.T) {
	if AntiLeechModeInvalid.IsValid() {
		t.Fatalf("zero-value AntiLeechModeInvalid must not be valid")
	}
	if got := AntiLeechModeInvalid.String(); got != "invalid" {
		t.Fatalf("got %q, want invalid", got)
	}
	if got := AntiLeechMode(99).String(); got != "invalid" || AntiLeechMode(99).IsValid() {
		t.Fatalf("unknown mode must be invalid, got %q valid=%v", got, AntiLeechMode(99).IsValid())
	}
	if !AntiLeechModeBan.IsValid() || AntiLeechModeBan.String() != "ban" {
		t.Fatalf("unexpected ban mode: valid=%v str=%q", AntiLeechModeBan.IsValid(), AntiLeechModeBan.String())
	}
	if !AntiLeechModeLogOnly.IsValid() || AntiLeechModeLogOnly.String() != "log_only" {
		t.Fatalf("unexpected log_only mode: valid=%v str=%q", AntiLeechModeLogOnly.IsValid(), AntiLeechModeLogOnly.String())
	}

	validCases := []struct {
		raw  string
		want AntiLeechMode
	}{
		{"ban", AntiLeechModeBan},
		{"  BAN \t", AntiLeechModeBan},
		{"log_only", AntiLeechModeLogOnly},
		{" Log_Only\n", AntiLeechModeLogOnly},
	}
	for _, tc := range validCases {
		got, err := ParseAntiLeechMode(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ParseAntiLeechMode(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}

	for _, raw := range []string{"", "   ", "warn", "drop", "log-only"} {
		got, err := ParseAntiLeechMode(raw)
		if got != AntiLeechModeInvalid {
			t.Fatalf("ParseAntiLeechMode(%q) got mode %v, want invalid", raw, got)
		}
		assertInvalidAntiLeechErr(t, err)
	}
}

func TestAntiLeechConfigDefaultsAndNormalization(t *testing.T) {
	def := DefaultAntiLeechConfig()
	if def.Enabled || def.Mode != AntiLeechModeBan || def.BanTTL != 24*time.Hour {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	if !def.PersistBans || !def.UseBuiltinRules || !def.IgnorePrivateIPs || !def.StrictTitForTat || !def.StallUploadPauseEnabled || !def.ProgressCheatEnabled {
		t.Fatalf("expected conservative default booleans enabled: %+v", def)
	}
	if def.StallUploadTimeout != 10*time.Minute || def.StallUploadMinBytes != 64<<20 {
		t.Fatalf("unexpected stall defaults: %+v", def)
	}
	if def.MinTorrentSize != 32<<20 || def.MinUploadBytes != 32<<20 || def.MaxUnreportedBytes != 64<<20 {
		t.Fatalf("unexpected size defaults: %+v", def)
	}
	if def.MaxProgressDiff != 0.10 || def.MaxRewindDiff != 0.05 || def.MaxUploadRatio != 1.10 {
		t.Fatalf("unexpected float defaults: %+v", def)
	}
	if def.AllowedCIDRs != nil || def.BlockedCIDRs != nil || def.AllowedPeerIDs != nil || def.BlockedPeerIDs != nil || def.AllowedClientNames != nil || def.BlockedClientNames != nil {
		t.Fatalf("expected nil slices in default config: %+v", def)
	}

	norm, rules, err := validateAndNormalizeAntiLeechConfig(AntiLeechConfig{})
	if err != nil {
		t.Fatalf("zero config failed validation: %v", err)
	}
	if !norm.Equal(def) {
		t.Fatalf("zero config normalized to %+v, want %+v", norm, def)
	}
	if !rules.useBuiltin {
		t.Fatalf("expected zero config rules to enable builtins")
	}
}

func TestAntiLeechConfigNormalizationAndEqual(t *testing.T) {
	def := DefaultAntiLeechConfig()
	custom := AntiLeechConfig{
		Enabled:            true,
		MaxProgressDiff:    math.Copysign(0, -1),
		MaxRewindDiff:      math.Copysign(0, -1),
		MaxUploadRatio:     math.Copysign(0, -1),
		AllowedCIDRs:       []string{"1.2.3.4", "::ffff:192.0.2.5", "::ffff:198.51.100.7/120"},
		BlockedCIDRs:       []string{},
		AllowedPeerIDs:     []string{"-UT"},
		BlockedPeerIDs:     []string{},
		AllowedClientNames: []string{},
		BlockedClientNames: []string{"CustomLeech"},
	}
	norm, _, err := validateAndNormalizeAntiLeechConfig(custom)
	if err != nil {
		t.Fatalf("valid custom config rejected: %v", err)
	}
	if norm.Mode != AntiLeechModeBan || norm.BanTTL != 24*time.Hour || norm.StallUploadTimeout != 10*time.Minute {
		t.Fatalf("unexpected normalized scalar defaults: %+v", norm)
	}
	if norm.PersistBans || norm.UseBuiltinRules || norm.IgnorePrivateIPs || norm.StrictTitForTat || norm.StallUploadPauseEnabled || norm.ProgressCheatEnabled {
		t.Fatalf("explicit false bools must be preserved in non-zero struct: %+v", norm)
	}
	if norm.MaxProgressDiff != 0.10 || norm.MaxRewindDiff != 0.05 || norm.MaxUploadRatio != 1.10 {
		t.Fatalf("negative zero floats must normalize to defaults: %+v", norm)
	}
	wantAllowed := []string{"1.2.3.4/32", "192.0.2.5/32", "198.51.100.0/24"}
	if strings.Join(norm.AllowedCIDRs, ",") != strings.Join(wantAllowed, ",") {
		t.Fatalf("AllowedCIDRs = %v, want %v", norm.AllowedCIDRs, wantAllowed)
	}
	if norm.BlockedCIDRs != nil || norm.BlockedPeerIDs != nil || norm.AllowedClientNames != nil {
		t.Fatalf("empty slices must normalize to nil: %+v", norm)
	}

	custom.AllowedPeerIDs[0] = "mutated"
	if norm.AllowedPeerIDs[0] != "-UT" {
		t.Fatalf("normalized config shares backing array with caller: %v", norm.AllowedPeerIDs)
	}

	if !cloneAntiLeechConfig(AntiLeechConfig{AllowedCIDRs: []string{}}).Equal(AntiLeechConfig{}) {
		t.Fatalf("Equal must treat nil and empty slices as equal")
	}
	other := def
	other.PersistBans = false
	if def.Equal(other) {
		t.Fatalf("Equal must detect PersistBans differences")
	}
	other = def
	other.AllowedClientNames = []string{"foo"}
	if def.Equal(other) {
		t.Fatalf("Equal must detect slice differences")
	}
}

func TestAntiLeechConfigValidationBounds(t *testing.T) {
	validCases := []struct {
		name   string
		mutate func(*AntiLeechConfig)
	}{
		{"ban_ttl_min", func(c *AntiLeechConfig) { c.BanTTL = time.Second }},
		{"ban_ttl_max", func(c *AntiLeechConfig) { c.BanTTL = 720 * time.Hour }},
		{"stall_timeout_min", func(c *AntiLeechConfig) { c.StallUploadTimeout = time.Second }},
		{"stall_timeout_max", func(c *AntiLeechConfig) { c.StallUploadTimeout = 24 * time.Hour }},
		{"bytes_min", func(c *AntiLeechConfig) {
			c.StallUploadMinBytes = 16 << 10
			c.MinTorrentSize = 16 << 10
			c.MinUploadBytes = 16 << 10
			c.MaxUnreportedBytes = 16 << 10
		}},
		{"bytes_max", func(c *AntiLeechConfig) {
			c.StallUploadMinBytes = 1 << 40
			c.MinTorrentSize = 1 << 40
			c.MinUploadBytes = 1 << 40
			c.MaxUnreportedBytes = 1 << 40
		}},
		{"floats_max", func(c *AntiLeechConfig) {
			c.MaxProgressDiff = 1.0
			c.MaxRewindDiff = 1.0
			c.MaxUploadRatio = 100.0
		}},
		{"upload_ratio_min", func(c *AntiLeechConfig) { c.MaxUploadRatio = 1.0 }},
		{"cidr_limit_exact", func(c *AntiLeechConfig) {
			c.BlockedCIDRs = make([]string, maxAntiLeechCIDRs)
			for i := range c.BlockedCIDRs {
				c.BlockedCIDRs[i] = "203.0.113.1/32"
			}
		}},
		{"pattern_limit_exact", func(c *AntiLeechConfig) {
			c.BlockedPeerIDs = make([]string, maxAntiLeechPatterns)
			for i := range c.BlockedPeerIDs {
				c.BlockedPeerIDs[i] = "p"
			}
		}},
		{"pattern_256_bytes", func(c *AntiLeechConfig) {
			c.BlockedClientNames = []string{strings.Repeat("a", 256)}
		}},
		{"valid_regex", func(c *AntiLeechConfig) {
			c.BlockedPeerIDs = []string{"re:^-XL\\d{4}-"}
			c.AllowedClientNames = []string{"re:(?i)^aria2/"}
		}},
	}
	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			cfg := DefaultAntiLeechConfig()
			tc.mutate(&cfg)
			if err := ValidateAntiLeechConfig(cfg); err != nil {
				t.Fatalf("expected valid config, got %v", err)
			}
		})
	}

	invalidCases := []struct {
		name   string
		mutate func(*AntiLeechConfig)
	}{
		{"invalid_mode_disabled", func(c *AntiLeechConfig) { c.Enabled = false; c.Mode = AntiLeechMode(7) }},
		{"ban_ttl_negative", func(c *AntiLeechConfig) { c.BanTTL = -time.Second }},
		{"ban_ttl_too_small", func(c *AntiLeechConfig) { c.BanTTL = 999 * time.Millisecond }},
		{"ban_ttl_too_large", func(c *AntiLeechConfig) { c.BanTTL = 720*time.Hour + time.Second }},
		{"stall_timeout_too_small", func(c *AntiLeechConfig) { c.StallUploadTimeout = 500 * time.Millisecond }},
		{"stall_timeout_too_large", func(c *AntiLeechConfig) { c.StallUploadTimeout = 24*time.Hour + time.Second }},
		{"stall_min_bytes_small", func(c *AntiLeechConfig) { c.StallUploadMinBytes = (16 << 10) - 1 }},
		{"min_torrent_size_large", func(c *AntiLeechConfig) { c.MinTorrentSize = (1 << 40) + 1 }},
		{"min_upload_bytes_negative", func(c *AntiLeechConfig) { c.MinUploadBytes = -1 }},
		{"max_unreported_bytes_small", func(c *AntiLeechConfig) { c.MaxUnreportedBytes = 1024 }},
		{"max_progress_diff_nan", func(c *AntiLeechConfig) { c.MaxProgressDiff = math.NaN() }},
		{"max_progress_diff_inf", func(c *AntiLeechConfig) { c.MaxProgressDiff = math.Inf(1) }},
		{"max_progress_diff_negative", func(c *AntiLeechConfig) { c.MaxProgressDiff = -0.1 }},
		{"max_progress_diff_over_one", func(c *AntiLeechConfig) { c.MaxProgressDiff = 1.01 }},
		{"max_rewind_diff_nan", func(c *AntiLeechConfig) { c.MaxRewindDiff = math.NaN() }},
		{"max_rewind_diff_inf", func(c *AntiLeechConfig) { c.MaxRewindDiff = math.Inf(-1) }},
		{"max_rewind_diff_over_one", func(c *AntiLeechConfig) { c.MaxRewindDiff = 1.1 }},
		{"max_upload_ratio_nan", func(c *AntiLeechConfig) { c.MaxUploadRatio = math.NaN() }},
		{"max_upload_ratio_inf", func(c *AntiLeechConfig) { c.MaxUploadRatio = math.Inf(1) }},
		{"max_upload_ratio_below_one", func(c *AntiLeechConfig) { c.MaxUploadRatio = 0.99 }},
		{"max_upload_ratio_over_100", func(c *AntiLeechConfig) { c.MaxUploadRatio = 100.1 }},
		{"cidr_over_limit", func(c *AntiLeechConfig) {
			c.AllowedCIDRs = make([]string, maxAntiLeechCIDRs+1)
			for i := range c.AllowedCIDRs {
				c.AllowedCIDRs[i] = "203.0.113.1/32"
			}
		}},
		{"cidr_zone", func(c *AntiLeechConfig) { c.AllowedCIDRs = []string{"fe80::1%eth0"} }},
		{"cidr_control_char", func(c *AntiLeechConfig) { c.BlockedCIDRs = []string{"1.2.3.4\x00"} }},
		{"cidr_whitespace", func(c *AntiLeechConfig) { c.BlockedCIDRs = []string{" 1.2.3.4"} }},
		{"pattern_over_limit", func(c *AntiLeechConfig) {
			c.AllowedPeerIDs = make([]string, maxAntiLeechPatterns+1)
			for i := range c.AllowedPeerIDs {
				c.AllowedPeerIDs[i] = "p"
			}
		}},
		{"pattern_257_bytes", func(c *AntiLeechConfig) { c.BlockedClientNames = []string{strings.Repeat("a", 257)} }},
		{"pattern_empty", func(c *AntiLeechConfig) { c.BlockedPeerIDs = []string{""} }},
		{"pattern_blank", func(c *AntiLeechConfig) { c.BlockedPeerIDs = []string{"   "} }},
		{"pattern_control", func(c *AntiLeechConfig) { c.AllowedClientNames = []string{"bad\nname"} }},
		{"pattern_empty_regex", func(c *AntiLeechConfig) { c.BlockedPeerIDs = []string{"re:"} }},
		{"pattern_invalid_regex", func(c *AntiLeechConfig) { c.BlockedClientNames = []string{"re:[unclosed"} }},
		{"disabled_still_rejects_invalid", func(c *AntiLeechConfig) {
			c.Enabled = false
			c.BlockedCIDRs = []string{"not-a-cidr"}
		}},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			cfg := DefaultAntiLeechConfig()
			tc.mutate(&cfg)
			assertInvalidAntiLeechErr(t, ValidateAntiLeechConfig(cfg))
		})
	}
}

func TestIPAndCIDRHelpers(t *testing.T) {
	cidrCases := []struct {
		raw  string
		want string
	}{
		{"1.2.3.4", "1.2.3.4/32"},
		{"::ffff:1.2.3.4", "1.2.3.4/32"},
		{"::ffff:1.2.3.0/120", "1.2.3.0/24"},
		{"198.51.100.42/24", "198.51.100.0/24"},
		{"2001:db8:abcd:1234::5/64", "2001:db8:abcd:1234::/64"},
		{"::ffff:0:0/96", "0.0.0.0/0"},
	}
	for _, tc := range cidrCases {
		got, err := parseConfigCIDR(tc.raw)
		if err != nil || got.String() != tc.want {
			t.Fatalf("parseConfigCIDR(%q) = (%v, %v), want %q", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", " 1.2.3.4", "1.2.3.4 ", "1.2.3.4\r", "fe80::1%eth0", "fe80::1%eth0/64", "bad"} {
		_, err := parseConfigCIDR(bad)
		assertInvalidAntiLeechErr(t, err)
	}

	if _, ok := normalizeAddr(nil); ok {
		t.Fatalf("expected nil IP to be invalid")
	}
	if _, ok := normalizeAddr(net.IP{1, 2, 3}); ok {
		t.Fatalf("expected short IP to be invalid")
	}
	addr, ok := normalizeAddr(net.ParseIP("::ffff:203.0.113.9"))
	if !ok || !addr.Is4() || addr.String() != "203.0.113.9" {
		t.Fatalf("normalizeAddr mapped IPv4 got (%v, %v)", addr, ok)
	}

	remote, err := peerAddrFromRemote(nil)
	if err == nil || remote.IsValid() {
		t.Fatalf("expected nil remote addr error, got (%v, %v)", remote, err)
	}
	remote, err = peerAddrFromRemote(stubRemoteAddr("[::ffff:203.0.113.10]:6881"))
	if err != nil || remote.String() != "203.0.113.10" {
		t.Fatalf("peerAddrFromRemote IPv4-mapped got (%v, %v)", remote, err)
	}
	remote, err = peerAddrFromRemote(stubRemoteAddr("[fe80::1%eth0]:6881"))
	if err != nil || remote.Zone() != "" || remote.String() != "fe80::1" {
		t.Fatalf("peerAddrFromRemote zone strip got (%v, %v)", remote, err)
	}
	if _, err := peerAddrFromRemote(stubRemoteAddr("not-an-ip:6881")); err == nil {
		t.Fatalf("expected invalid remote addr error")
	}

	if got := banPrefix(netip.MustParseAddr("203.0.113.7")).String(); got != "203.0.113.7/32" {
		t.Fatalf("IPv4 banPrefix got %q", got)
	}
	if got := banPrefix(netip.MustParseAddr("2001:db8:1:2:3:4:5:6")).String(); got != "2001:db8:1:2::/64" {
		t.Fatalf("IPv6 banPrefix got %q", got)
	}

	privateAddrs := []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.1.1", "224.0.0.1", "0.0.0.0", "::1", "fc00::1", "fe80::1", "::"}
	for _, s := range privateAddrs {
		if !isPrivateOrLocal(netip.MustParseAddr(s)) {
			t.Fatalf("expected %s to be private/local", s)
		}
	}
	publicAddrs := []string{"100.64.0.1", "100.127.255.254", "203.0.113.1", "8.8.8.8", "2001:db8::1"}
	for _, s := range publicAddrs {
		if isPrivateOrLocal(netip.MustParseAddr(s)) {
			t.Fatalf("expected %s NOT to be treated as private/local", s)
		}
	}
}

func TestManualBanPrefixAndReasonAndSanitize(t *testing.T) {
	validCases := []struct {
		raw        string
		wantPrefix string
		wantAddr   string
		wantSingle bool
	}{
		{"203.0.113.4", "203.0.113.4/32", "203.0.113.4", true},
		{"203.0.113.4/32", "203.0.113.4/32", "203.0.113.4", true},
		{"::ffff:203.0.113.5", "203.0.113.5/32", "203.0.113.5", true},
		{"::ffff:203.0.113.5/128", "203.0.113.5/32", "203.0.113.5", true},
		{"2001:db8:1:2::9", "2001:db8:1:2::/64", "2001:db8:1:2::9", true},
		{"2001:db8:1:2::9/128", "2001:db8:1:2::/64", "2001:db8:1:2::9", true},
		{"2001:db8:1:2::9/96", "2001:db8:1:2::/64", "2001:db8:1:2::9", false},
		{"2001:db8:1:2::/64", "2001:db8:1:2::/64", "2001:db8:1:2::", false},
	}
	for _, tc := range validCases {
		p, addr, single, err := parseManualBanPrefix(tc.raw)
		if err != nil {
			t.Fatalf("parseManualBanPrefix(%q) failed: %v", tc.raw, err)
		}
		if p.String() != tc.wantPrefix || addr.String() != tc.wantAddr || single != tc.wantSingle {
			t.Fatalf("parseManualBanPrefix(%q) = (%v, %v, %v), want (%s, %s, %v)", tc.raw, p, addr, single, tc.wantPrefix, tc.wantAddr, tc.wantSingle)
		}
	}

	for _, bad := range []string{"1.2.3.0/24", "2001:db8::/48", "::ffff:1.2.3.0/120", "fe80::1%eth0", " 1.2.3.4", "", "1.2.3.4\n"} {
		_, _, _, err := parseManualBanPrefix(bad)
		assertInvalidAntiLeechErr(t, err)
		if strings.Contains(bad, "/") && !strings.Contains(bad, "%") && !strings.Contains(err.Error(), "blocked_cidrs") {
			t.Fatalf("broader range error for %q should mention blocked_cidrs, got %v", bad, err)
		}
	}

	reason, err := validateManualBanReason("   ")
	if err != nil || reason != "manual" {
		t.Fatalf("empty reason = (%q, %v), want (manual, nil)", reason, err)
	}
	reason, err = validateManualBanReason("  spam peer  ")
	if err != nil || reason != "spam peer" {
		t.Fatalf("trimmed reason = (%q, %v)", reason, err)
	}
	reason, err = validateManualBanReason(strings.Repeat("x", 128))
	if err != nil || len(reason) != 128 {
		t.Fatalf("128B reason should succeed, got len=%d err=%v", len(reason), err)
	}
	_, err = validateManualBanReason(strings.Repeat("x", 129))
	assertInvalidAntiLeechErr(t, err)
	_, err = validateManualBanReason("bad\x00reason")
	assertInvalidAntiLeechErr(t, err)
}

func TestManualBanSanitizePeerText(t *testing.T) {
	sanitized := sanitizePeerText("ab\x00\x1f\x7f中文字", 5)
	if sanitized != "ab中" || !utf8.ValidString(sanitized) {
		t.Fatalf("sanitizePeerText(5) = %q valid=%v", sanitized, utf8.ValidString(sanitized))
	}
	if got := sanitizePeerText("ab中文字", 4); got != "ab" || !utf8.ValidString(got) {
		t.Fatalf("sanitizePeerText(4) = %q valid=%v", got, utf8.ValidString(got))
	}
	if got := sanitizePeerText("XunLei\xff\xfe中", 128); got != "XunLei中" || !utf8.ValidString(got) {
		t.Fatalf("sanitizePeerText invalid UTF-8 = %q valid=%v", got, utf8.ValidString(got))
	}
	if got := sanitizePeerText("ab\xe4\xb8", 128); got != "ab" || !utf8.ValidString(got) {
		t.Fatalf("sanitizePeerText truncated UTF-8 = %q valid=%v", got, utf8.ValidString(got))
	}
	if got := sanitizePeerText("a\xef\xbf\xbd中", 128); got != "a\ufffd中" || !utf8.ValidString(got) {
		t.Fatalf("sanitizePeerText valid U+FFFD = %q valid=%v", got, utf8.ValidString(got))
	}
	if got := sanitizePeerText("a\u009b[31mb", 128); got != "a[31mb" || !utf8.ValidString(got) {
		t.Fatalf("sanitizePeerText C1 control = %q valid=%v", got, utf8.ValidString(got))
	}
	if got := sanitizePeerText("abc", 0); got != "" {
		t.Fatalf("sanitizePeerText(0) = %q, want empty", got)
	}
	if got := sanitizePeerText("abc", -1); got != "" {
		t.Fatalf("sanitizePeerText(-1) = %q, want empty", got)
	}
}

func TestFingerprintAndPrefixMatching(t *testing.T) {
	cfg := DefaultAntiLeechConfig()
	_, rules, err := validateAndNormalizeAntiLeechConfig(cfg)
	if err != nil {
		t.Fatalf("compile defaults: %v", err)
	}

	builtinPeerIDs := []string{"-XL", "-SD", "-XF", "-QD", "-DL", "-BD", "-BN", "-FG", "-HP", "-DT", "caca0"}
	for _, prefix := range builtinPeerIDs {
		matched, rule := rules.matchPeerID(makePeerID(prefix + "1234"))
		if !matched || rule != "builtin:"+prefix {
			t.Fatalf("expected builtin peerID %q to match, got (%v, %q)", prefix, matched, rule)
		}
	}
	if matched, _ := rules.matchPeerID(makePeerID("-xl1234")); matched {
		t.Fatalf("lowercase -xl must not match case-sensitive -XL builtin prefix")
	}
	for _, benign := range []string{"-KK0100-", "-UT3550-", "-TR4000-", "-qB4600-", "-TS0001-", "-GT0002-", "aria2"} {
		if matched, rule := rules.matchPeerID(makePeerID(benign)); matched {
			t.Fatalf("benign peerID %q matched %q", benign, rule)
		}
	}
	if matched, rule := rules.matchPeerID([20]byte{}); matched {
		t.Fatalf("zero peerID matched %q", rule)
	}

	builtinClients := []string{"XunLei", "THUNDER 11", "QQDownload", "xuanfeng", "BaiduNetdisk", "FlashGet", "XFPlay", "Taipei-Torrent", "GhostLeech", "DT/Torrent"}
	for _, name := range builtinClients {
		matched, rule := rules.matchClientName(name)
		if !matched || !strings.HasPrefix(rule, "builtin:") {
			t.Fatalf("expected builtin client %q to match, got (%v, %q)", name, matched, rule)
		}
	}
	for _, benign := range []string{"", "aria2/1.37.0", "qBittorrent/4.6", "Transmission/4.0", "uTorrent/3.5"} {
		if matched, rule := rules.matchClientName(benign); matched {
			t.Fatalf("benign client %q matched %q", benign, rule)
		}
	}
}

func TestCustomFingerprintAndPrefixMatching(t *testing.T) {
	custom := DefaultAntiLeechConfig()
	custom.UseBuiltinRules = false
	custom.AllowedPeerIDs = []string{"-XL001"}
	custom.BlockedPeerIDs = []string{"re:^-XL\\d+"}
	custom.AllowedClientNames = []string{"goodclient"}
	custom.BlockedClientNames = []string{"BadClient", "re:^Evil/\\d+$"}
	custom.AllowedCIDRs = []string{"2001:db8::/48", "198.51.100.1/32", "2001:db8:abcd::/128"}
	custom.BlockedCIDRs = []string{"203.0.113.0/24"}
	_, cRules, err := validateAndNormalizeAntiLeechConfig(custom)
	if err != nil {
		t.Fatalf("compile custom rules: %v", err)
	}
	if matched, _ := cRules.matchPeerID(makePeerID("-SD1234")); matched {
		t.Fatalf("builtin peerID must not fire when UseBuiltinRules=false")
	}
	if matched, _ := cRules.matchClientName("XunLei"); matched {
		t.Fatalf("builtin client name must not fire when UseBuiltinRules=false")
	}
	if matched, _ := cRules.matchPeerID(makePeerID("-XL0019")); matched {
		t.Fatalf("allowed_peer_ids must exempt matching peerID")
	}
	if matched, rule := cRules.matchPeerID(makePeerID("-XL9999")); !matched || rule != "re:^-XL\\d+" {
		t.Fatalf("expected custom peerID regex match, got (%v, %q)", matched, rule)
	}
	if matched, rule := cRules.matchClientName("Evil/2"); !matched || rule != "re:^Evil/\\d+$" {
		t.Fatalf("allowed_peer_ids must not exempt client_name blacklist, got (%v, %q)", matched, rule)
	}
	if matched, rule := cRules.matchPeerID(makePeerID("-XL9999")); !matched || rule != "re:^-XL\\d+" {
		t.Fatalf("allowed_client_names must not exempt peer_id blacklist, got (%v, %q)", matched, rule)
	}
	if matched, _ := cRules.matchClientName("GoodClient/1.0"); matched {
		t.Fatalf("allowed_client_names must exempt matching client name")
	}
	if matched, _ := cRules.matchClientName("evil/2"); matched {
		t.Fatalf("regex without (?i) should remain case-sensitive")
	}
}

func TestFingerprintPrecedenceAndPrefixMatching(t *testing.T) {
	custom := DefaultAntiLeechConfig()
	custom.AllowedCIDRs = []string{"2001:db8::/48", "198.51.100.1/32", "2001:db8:abcd::/128"}
	custom.BlockedCIDRs = []string{"203.0.113.0/24"}
	_, cRules, err := validateAndNormalizeAntiLeechConfig(custom)
	if err != nil {
		t.Fatalf("compile cidr rules: %v", err)
	}
	both := DefaultAntiLeechConfig()
	both.BlockedPeerIDs = []string{"-XL"}
	both.BlockedClientNames = []string{"xunlei"}
	_, bRules, err := validateAndNormalizeAntiLeechConfig(both)
	if err != nil {
		t.Fatalf("compile combined rules: %v", err)
	}
	if matched, rule := bRules.matchPeerID(makePeerID("-XL0012")); !matched || rule != "builtin:-XL" {
		t.Fatalf("expected builtin peer_id precedence, got (%v, %q)", matched, rule)
	}
	if matched, rule := bRules.matchClientName("XunLei 11"); !matched || rule != "builtin:xunlei" {
		t.Fatalf("expected builtin client_name precedence, got (%v, %q)", matched, rule)
	}
	if matched, _ := bRules.matchPeerID([20]byte{}); matched {
		t.Fatalf("zero peerID must not match builtin rules")
	}
	if matched, _ := bRules.matchClientName(""); matched {
		t.Fatalf("empty client name must not match")
	}

	if !cRules.prefixCoveredByAllowed(netip.MustParsePrefix("2001:db8:0:1::/64")) {
		t.Fatalf("expected /48 allowed CIDR to cover /64 subnet")
	}
	if cRules.prefixCoveredByAllowed(netip.MustParsePrefix("2001:db8:1::/64")) {
		t.Fatalf("/48 allowed CIDR must not cover sibling /48")
	}
	if cRules.prefixCoveredByAllowed(netip.MustParsePrefix("2001:db8:abcd::/64")) {
		t.Fatalf("/128 allowed CIDR must not cover /64")
	}
	if !cRules.matchesAllowedAddr(netip.MustParseAddr("198.51.100.1")) || !cRules.matchesBlockedAddr(netip.MustParseAddr("203.0.113.42")) {
		t.Fatalf("expected CIDR membership checks to match")
	}
	if !cRules.isAddrExempt(netip.MustParseAddr("192.168.1.5"), true) || !cRules.isAddrExempt(netip.MustParseAddr("198.51.100.1"), false) {
		t.Fatalf("expected private and allowed CIDR exemption")
	}
	if cRules.isAddrExempt(netip.MustParseAddr("100.64.0.1"), true) {
		t.Fatalf("CGNAT address must not be exempted by ignorePrivate")
	}
}
