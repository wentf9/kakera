package main

import (
	"encoding/json/jsontext"
	"math"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
)

func TestBTAntiLeechValidationParity(t *testing.T) {
	defer goleak.VerifyNone(t)

	minSize, _ := option.NewByteSize(16 << 10)
	maxSize, _ := option.NewByteSize(1 << 40)
	smallSize, _ := option.NewByteSize((16 << 10) - 1)
	hugeSize, _ := option.NewByteSize((1 << 40) + 1)

	type parityCase struct {
		name      string
		wantValid bool
		mutApp    func(*config.BitTorrentAntiLeechConfig)
		mutBT     func(*bt.AntiLeechConfig)
	}
	cases := []parityCase{
		{"defaults", true, func(*config.BitTorrentAntiLeechConfig) {}, func(*bt.AntiLeechConfig) {}},
		{"mode_log_only", true, func(c *config.BitTorrentAntiLeechConfig) { c.Mode = "log_only" }, func(c *bt.AntiLeechConfig) { c.Mode = bt.AntiLeechModeLogOnly }},
		{"mode_invalid", false, func(c *config.BitTorrentAntiLeechConfig) { c.Mode = "warn" }, func(c *bt.AntiLeechConfig) { c.Mode = bt.AntiLeechMode(9) }},
		{"ban_ttl_min", true, func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(time.Second) }, func(c *bt.AntiLeechConfig) { c.BanTTL = time.Second }},
		{"ban_ttl_max", true, func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(720 * time.Hour) }, func(c *bt.AntiLeechConfig) { c.BanTTL = 720 * time.Hour }},
		{"ban_ttl_neg", false, func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(-time.Second) }, func(c *bt.AntiLeechConfig) { c.BanTTL = -time.Second }},
		{"ban_ttl_over", false, func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(721 * time.Hour) }, func(c *bt.AntiLeechConfig) { c.BanTTL = 721 * time.Hour }},
		{"stall_min", true, func(c *config.BitTorrentAntiLeechConfig) {
			c.StallUploadTimeout = algebraic.FromStdDuration(time.Second)
		}, func(c *bt.AntiLeechConfig) { c.StallUploadTimeout = time.Second }},
		{"stall_max", true, func(c *config.BitTorrentAntiLeechConfig) {
			c.StallUploadTimeout = algebraic.FromStdDuration(24 * time.Hour)
		}, func(c *bt.AntiLeechConfig) { c.StallUploadTimeout = 24 * time.Hour }},
		{"stall_over", false, func(c *config.BitTorrentAntiLeechConfig) {
			c.StallUploadTimeout = algebraic.FromStdDuration(25 * time.Hour)
		}, func(c *bt.AntiLeechConfig) { c.StallUploadTimeout = 25 * time.Hour }},
		{"bytes_min", true, func(c *config.BitTorrentAntiLeechConfig) {
			c.MinTorrentSize, c.MinUploadBytes, c.MaxUnreportedBytes, c.StallUploadMinBytes = minSize, minSize, minSize, minSize
		}, func(c *bt.AntiLeechConfig) {
			c.MinTorrentSize, c.MinUploadBytes, c.MaxUnreportedBytes, c.StallUploadMinBytes = 16<<10, 16<<10, 16<<10, 16<<10
		}},
		{"bytes_max", true, func(c *config.BitTorrentAntiLeechConfig) {
			c.MinTorrentSize, c.MinUploadBytes, c.MaxUnreportedBytes, c.StallUploadMinBytes = maxSize, maxSize, maxSize, maxSize
		}, func(c *bt.AntiLeechConfig) {
			c.MinTorrentSize, c.MinUploadBytes, c.MaxUnreportedBytes, c.StallUploadMinBytes = 1<<40, 1<<40, 1<<40, 1<<40
		}},
		{"bytes_small", false, func(c *config.BitTorrentAntiLeechConfig) { c.MinUploadBytes = smallSize }, func(c *bt.AntiLeechConfig) { c.MinUploadBytes = (16 << 10) - 1 }},
		{"bytes_huge", false, func(c *config.BitTorrentAntiLeechConfig) { c.MaxUnreportedBytes = hugeSize }, func(c *bt.AntiLeechConfig) { c.MaxUnreportedBytes = (1 << 40) + 1 }},
		{"floats_max", true, func(c *config.BitTorrentAntiLeechConfig) {
			c.MaxProgressDiff, c.MaxRewindDiff, c.MaxUploadRatio = 1, 1, 100
		}, func(c *bt.AntiLeechConfig) { c.MaxProgressDiff, c.MaxRewindDiff, c.MaxUploadRatio = 1, 1, 100 }},
		{"progress_nan", false, func(c *config.BitTorrentAntiLeechConfig) { c.MaxProgressDiff = math.NaN() }, func(c *bt.AntiLeechConfig) { c.MaxProgressDiff = math.NaN() }},
		{"rewind_inf", false, func(c *config.BitTorrentAntiLeechConfig) { c.MaxRewindDiff = math.Inf(1) }, func(c *bt.AntiLeechConfig) { c.MaxRewindDiff = math.Inf(1) }},
		{"ratio_low", false, func(c *config.BitTorrentAntiLeechConfig) { c.MaxUploadRatio = 0.99 }, func(c *bt.AntiLeechConfig) { c.MaxUploadRatio = 0.99 }},
		{"ratio_high", false, func(c *config.BitTorrentAntiLeechConfig) { c.MaxUploadRatio = 100.1 }, func(c *bt.AntiLeechConfig) { c.MaxUploadRatio = 100.1 }},
		{
			"cidr_4096_mapped", true,
			func(c *config.BitTorrentAntiLeechConfig) { c.AllowedCIDRs = repeatStr("::ffff:1.2.3.0/120", 4096) },
			func(c *bt.AntiLeechConfig) { c.AllowedCIDRs = repeatStr("::ffff:1.2.3.0/120", 4096) },
		},
		{
			"cidr_4097", false,
			func(c *config.BitTorrentAntiLeechConfig) { c.BlockedCIDRs = repeatStr("203.0.113.1/32", 4097) },
			func(c *bt.AntiLeechConfig) { c.BlockedCIDRs = repeatStr("203.0.113.1/32", 4097) },
		},
		{"cidr_pad", false, func(c *config.BitTorrentAntiLeechConfig) { c.BlockedCIDRs = []string{" 1.2.3.4"} }, func(c *bt.AntiLeechConfig) { c.BlockedCIDRs = []string{" 1.2.3.4"} }},
		{"cidr_ctrl", false, func(c *config.BitTorrentAntiLeechConfig) { c.BlockedCIDRs = []string{"1.2.3.4\x00"} }, func(c *bt.AntiLeechConfig) { c.BlockedCIDRs = []string{"1.2.3.4\x00"} }},
		{"cidr_zone", false, func(c *config.BitTorrentAntiLeechConfig) { c.AllowedCIDRs = []string{"fe80::1%eth0"} }, func(c *bt.AntiLeechConfig) { c.AllowedCIDRs = []string{"fe80::1%eth0"} }},
		{
			"pattern_512_256b", true,
			func(c *config.BitTorrentAntiLeechConfig) { c.BlockedPeerIDs = repeatStr(strings.Repeat("a", 256), 512) },
			func(c *bt.AntiLeechConfig) { c.BlockedPeerIDs = repeatStr(strings.Repeat("a", 256), 512) },
		},
		{"pattern_513", false, func(c *config.BitTorrentAntiLeechConfig) { c.AllowedClientNames = repeatStr("p", 513) }, func(c *bt.AntiLeechConfig) { c.AllowedClientNames = repeatStr("p", 513) }},
		{
			"pattern_257b", false,
			func(c *config.BitTorrentAntiLeechConfig) { c.BlockedClientNames = []string{strings.Repeat("a", 257)} },
			func(c *bt.AntiLeechConfig) { c.BlockedClientNames = []string{strings.Repeat("a", 257)} },
		},
		{"pattern_blank", false, func(c *config.BitTorrentAntiLeechConfig) { c.AllowedPeerIDs = []string{"   "} }, func(c *bt.AntiLeechConfig) { c.AllowedPeerIDs = []string{"   "} }},
		{"pattern_ctrl", false, func(c *config.BitTorrentAntiLeechConfig) { c.BlockedPeerIDs = []string{"a\nb"} }, func(c *bt.AntiLeechConfig) { c.BlockedPeerIDs = []string{"a\nb"} }},
		{"pattern_empty_re", false, func(c *config.BitTorrentAntiLeechConfig) { c.BlockedPeerIDs = []string{"re:"} }, func(c *bt.AntiLeechConfig) { c.BlockedPeerIDs = []string{"re:"} }},
		{"pattern_bad_re", false, func(c *config.BitTorrentAntiLeechConfig) { c.BlockedClientNames = []string{"re:[bad"} }, func(c *bt.AntiLeechConfig) { c.BlockedClientNames = []string{"re:[bad"} }},
		{"persist_bans_false", true, func(c *config.BitTorrentAntiLeechConfig) { c.PersistBans = false }, func(c *bt.AntiLeechConfig) { c.PersistBans = false }},
		{
			"rule_refresh_min", true,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleRefreshInterval = algebraic.FromStdDuration(time.Minute)
			},
			func(c *bt.AntiLeechConfig) { c.RuleRefreshInterval = time.Minute },
		},
		{
			"rule_refresh_max", true,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleRefreshInterval = algebraic.FromStdDuration(720 * time.Hour)
			},
			func(c *bt.AntiLeechConfig) { c.RuleRefreshInterval = 720 * time.Hour },
		},
		{
			"rule_refresh_under", false,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleRefreshInterval = algebraic.FromStdDuration(59 * time.Second)
			},
			func(c *bt.AntiLeechConfig) { c.RuleRefreshInterval = 59 * time.Second },
		},
		{
			"rule_refresh_neg", false,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleRefreshInterval = algebraic.FromStdDuration(-time.Minute)
			},
			func(c *bt.AntiLeechConfig) { c.RuleRefreshInterval = -time.Minute },
		},
		{
			"rule_refresh_over", false,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleRefreshInterval = algebraic.FromStdDuration(720*time.Hour + time.Second)
			},
			func(c *bt.AntiLeechConfig) { c.RuleRefreshInterval = 720*time.Hour + time.Second },
		},
		{
			"rule_subscribe_valid", true,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleSubscribeURLs = []string{"http://rules.example/a.txt", "https://[2001:db8::1]:8443/b.txt"}
			},
			func(c *bt.AntiLeechConfig) {
				c.RuleSubscribeURLs = []string{"http://rules.example/a.txt", "https://[2001:db8::1]:8443/b.txt"}
			},
		},
		{
			"rule_subscribe_16", true,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleSubscribeURLs = repeatStr("https://rules.example/list.txt", 16)
			},
			func(c *bt.AntiLeechConfig) { c.RuleSubscribeURLs = repeatStr("https://rules.example/list.txt", 16) },
		},
		{
			"rule_subscribe_17", false,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleSubscribeURLs = repeatStr("https://rules.example/list.txt", 17)
			},
			func(c *bt.AntiLeechConfig) { c.RuleSubscribeURLs = repeatStr("https://rules.example/list.txt", 17) },
		},
		{
			"rule_subscribe_non_http", false,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleSubscribeURLs = []string{"ftp://rules.example/list.txt"}
			},
			func(c *bt.AntiLeechConfig) { c.RuleSubscribeURLs = []string{"ftp://rules.example/list.txt"} },
		},
		{
			"rule_subscribe_padded", false,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleSubscribeURLs = []string{" https://rules.example/list.txt"}
			},
			func(c *bt.AntiLeechConfig) { c.RuleSubscribeURLs = []string{" https://rules.example/list.txt"} },
		},
		{
			"rule_subscribe_ctrl", false,
			func(c *config.BitTorrentAntiLeechConfig) {
				c.RuleSubscribeURLs = []string{"https://rules.example/list\x00.txt"}
			},
			func(c *bt.AntiLeechConfig) { c.RuleSubscribeURLs = []string{"https://rules.example/list\x00.txt"} },
		},
		{
			"rule_subscribe_no_host", false,
			func(c *config.BitTorrentAntiLeechConfig) { c.RuleSubscribeURLs = []string{"https:///nohost"} },
			func(c *bt.AntiLeechConfig) { c.RuleSubscribeURLs = []string{"https:///nohost"} },
		},
		{
			"rule_subscribe_empty", false,
			func(c *config.BitTorrentAntiLeechConfig) { c.RuleSubscribeURLs = []string{""} },
			func(c *bt.AntiLeechConfig) { c.RuleSubscribeURLs = []string{""} },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			appCfg := config.DefaultConfig()
			tc.mutApp(&appCfg.BT.AntiLeech)
			btCfg := bt.DefaultAntiLeechConfig()
			tc.mutBT(&btCfg)

			appErr := appCfg.Validate()
			btErr := bt.ValidateAntiLeechConfig(btCfg)
			if (appErr == nil) != tc.wantValid || (btErr == nil) != tc.wantValid {
				t.Fatalf("parity mismatch: wantValid=%v appErr=%v btErr=%v", tc.wantValid, appErr, btErr)
			}
		})
	}

	t.Run("config_rejects_explicit_zeros_while_bt_normalizes_struct_zero", func(t *testing.T) {
		for _, tc := range []struct {
			key string
			raw string
		}{
			{"bt.anti_leech.mode", `""`},
			{"bt.anti_leech.ban_ttl", `"0s"`},
			{"bt.anti_leech.stall_upload_timeout", `"0s"`},
			{"bt.anti_leech.min_torrent_size", `"0"`},
			{"bt.anti_leech.max_progress_diff", `0`},
			{"bt.anti_leech.max_rewind_diff", `0`},
			{"bt.anti_leech.max_upload_ratio", `0`},
			{"bt.anti_leech.rule_refresh_interval", `"0s"`},
		} {
			layer := config.NewSparseLayer()
			if err := layer.Set(tc.key, jsontext.Value(tc.raw)); err != nil {
				t.Fatalf("Set(%s=%s): %v", tc.key, tc.raw, err)
			}
			if _, err := config.ResolveLayers(config.LayerStack{Runtime: layer}); err == nil {
				t.Fatalf("stage 02 must reject explicit %s=%s", tc.key, tc.raw)
			}
		}
		if err := bt.ValidateAntiLeechConfig(bt.AntiLeechConfig{}); err != nil {
			t.Fatalf("stage 01 zero AntiLeechConfig must normalize to defaults: %v", err)
		}
	})
}

func repeatStr(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}
