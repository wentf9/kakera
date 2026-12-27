package config_test

import (
	"encoding/json/jsontext"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/host/config"
)

func TestBTAntiLeechDefaultsAndYAMLRoundTrip(t *testing.T) {
	defer goleak.VerifyNone(t)

	def := config.DefaultConfig().BT.AntiLeech
	if def.Enabled || def.Mode != "ban" || def.BanTTL.Std() != 24*time.Hour {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	if !def.PersistBans || def.RuleRefreshInterval.Std() != 6*time.Hour || len(def.RuleSubscribeURLs) != 0 {
		t.Fatalf("unexpected persistence/subscription defaults: %+v", def)
	}
	if !def.UseBuiltinRules || !def.IgnorePrivateIPs || !def.StrictTitForTat || !def.StallUploadPauseEnabled || !def.ProgressCheatEnabled {
		t.Fatalf("expected default booleans true: %+v", def)
	}
	if def.StallUploadTimeout.Std() != 10*time.Minute || def.StallUploadMinBytes.Bytes() != 64<<20 {
		t.Fatalf("unexpected stall defaults: %+v", def)
	}
	if def.MinTorrentSize.Bytes() != 32<<20 || def.MinUploadBytes.Bytes() != 32<<20 || def.MaxUnreportedBytes.Bytes() != 64<<20 {
		t.Fatalf("unexpected size defaults: %+v", def)
	}
	if def.MaxProgressDiff != 0.10 || def.MaxRewindDiff != 0.05 || def.MaxUploadRatio != 1.10 {
		t.Fatalf("unexpected float defaults: %+v", def)
	}

	emptyYAML := `
bt:
  anti_leech:
    mode: ""
    min_torrent_size: ""
    min_upload_bytes: ""
    max_unreported_bytes: ""
    stall_upload_min_bytes: ""
`
	layer, dl, err := config.ParseYAMLBytesToSparse([]byte(emptyYAML))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse(empty): %v", err)
	}
	if layer.Len() != 0 {
		t.Fatalf("expected 5 non-clearable YAML empty strings ignored, got keys=%v", layer.Keys())
	}
	if _, err := config.ResolveLayers(config.LayerStack{YAML: layer, YAMLDownload: dl}); err != nil {
		t.Fatalf("ResolveLayers(empty): %v", err)
	}

	yamlInput := `
bt:
  anti_leech:
    enabled: true
    mode: " Log_Only "
    ban_ttl: "2h"
    persist_bans: false
    stall_upload_timeout: "30m"
    stall_upload_min_bytes: "128M"
    min_torrent_size: "16K"
    min_upload_bytes: "32M"
    max_unreported_bytes: "64M"
    max_progress_diff: 0.2
    max_rewind_diff: 0.1
    max_upload_ratio: 1.5
    allowed_cidrs: ["::ffff:1.2.3.0/120"]
    blocked_peer_ids: ["re:^-XL\\d+"]
    rule_subscribe_urls: ["https://rules.example/list.txt", "http://127.0.0.1:8080/r.txt"]
    rule_refresh_interval: "3h"
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlInput), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	al := cfg.BT.AntiLeech
	if !al.Enabled || al.Mode != "log_only" || al.BanTTL.Std() != 2*time.Hour || al.PersistBans ||
		al.StallUploadTimeout.Std() != 30*time.Minute || al.RuleRefreshInterval.Std() != 3*time.Hour {
		t.Fatalf("unexpected YAML anti_leech values: %+v", al)
	}
	if !slices.Equal(al.AllowedCIDRs, []string{"::ffff:1.2.3.0/120"}) ||
		!slices.Equal(al.BlockedPeerIDs, []string{"re:^-XL\\d+"}) ||
		!slices.Equal(al.RuleSubscribeURLs, []string{"https://rules.example/list.txt", "http://127.0.0.1:8080/r.txt"}) {
		t.Fatalf("unexpected YAML slices: allowed=%v blocked=%v subs=%v", al.AllowedCIDRs, al.BlockedPeerIDs, al.RuleSubscribeURLs)
	}

	paddedYAML := "bt:\n  anti_leech:\n    rule_subscribe_urls: [\" https://rules.example/padded.txt\"]\n"
	if _, err := config.LoadFromReader(strings.NewReader(paddedYAML), nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("padded YAML rule_subscribe_urls err = %v, want ErrInvalidConfig", err)
	}
}

func TestBTAntiLeechLayeredOverridesAndPatchRejections(t *testing.T) {
	defer goleak.VerifyNone(t)

	yamlLayer, dl, err := config.ParseYAMLBytesToSparse([]byte(`
bt:
  anti_leech:
    mode: "log_only"
    ban_ttl: "2h"
    persist_bans: false
    allowed_cidrs: ["198.51.100.0/24"]
    rule_subscribe_urls: ["https://rules.example/yaml.txt"]
    rule_refresh_interval: "2h"
`))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}
	dbLayer := config.NewSparseLayer()
	if err := dbLayer.Set("bt.anti_leech.mode", jsontext.Value(`"ban"`)); err != nil {
		t.Fatalf("db Set: %v", err)
	}
	if err := dbLayer.Set("bt.anti_leech.persist_bans", jsontext.Value(`true`)); err != nil {
		t.Fatalf("db Set persist_bans: %v", err)
	}
	if err := dbLayer.Set("bt.anti_leech.rule_refresh_interval", jsontext.Value(`"4h"`)); err != nil {
		t.Fatalf("db Set rule_refresh_interval: %v", err)
	}
	rtLayer := config.NewSparseLayer()
	if err := rtLayer.Set("bt.anti_leech.allowed_cidrs", jsontext.Value(`["203.0.113.1/32"]`)); err != nil {
		t.Fatalf("rt Set: %v", err)
	}
	if err := rtLayer.Set("bt.anti_leech.rule_subscribe_urls", jsontext.Value(`[]`)); err != nil {
		t.Fatalf("rt Set rule_subscribe_urls: %v", err)
	}

	resolved, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer, DB: dbLayer, Runtime: rtLayer, YAMLDownload: dl})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}
	if resolved.Sources["bt.anti_leech.mode"] != config.SourceDB || resolved.Config.BT.AntiLeech.Mode != "ban" {
		t.Fatalf("DB must override YAML mode: src=%s val=%q", resolved.Sources["bt.anti_leech.mode"], resolved.Config.BT.AntiLeech.Mode)
	}
	if resolved.Sources["bt.anti_leech.persist_bans"] != config.SourceDB || !resolved.Config.BT.AntiLeech.PersistBans {
		t.Fatalf("DB must override YAML persist_bans: src=%s val=%v", resolved.Sources["bt.anti_leech.persist_bans"], resolved.Config.BT.AntiLeech.PersistBans)
	}
	if resolved.Sources["bt.anti_leech.rule_refresh_interval"] != config.SourceDB || resolved.Config.BT.AntiLeech.RuleRefreshInterval.Std() != 4*time.Hour {
		t.Fatalf("DB must override YAML rule_refresh_interval: src=%s val=%s", resolved.Sources["bt.anti_leech.rule_refresh_interval"], resolved.Config.BT.AntiLeech.RuleRefreshInterval)
	}
	if resolved.Sources["bt.anti_leech.ban_ttl"] != config.SourceYAML || resolved.Config.BT.AntiLeech.BanTTL.Std() != 2*time.Hour {
		t.Fatalf("YAML ban_ttl mismatch: src=%s val=%s", resolved.Sources["bt.anti_leech.ban_ttl"], resolved.Config.BT.AntiLeech.BanTTL)
	}
	if resolved.Sources["bt.anti_leech.allowed_cidrs"] != config.SourceRuntime || !slices.Equal(resolved.Config.BT.AntiLeech.AllowedCIDRs, []string{"203.0.113.1/32"}) {
		t.Fatalf("Runtime must override allowed_cidrs: src=%s val=%v", resolved.Sources["bt.anti_leech.allowed_cidrs"], resolved.Config.BT.AntiLeech.AllowedCIDRs)
	}
	if resolved.Sources["bt.anti_leech.rule_subscribe_urls"] != config.SourceRuntime || len(resolved.Config.BT.AntiLeech.RuleSubscribeURLs) != 0 {
		t.Fatalf("Runtime explicit [] clear must override rule_subscribe_urls: src=%s val=%v", resolved.Sources["bt.anti_leech.rule_subscribe_urls"], resolved.Config.BT.AntiLeech.RuleSubscribeURLs)
	}

	rtLayer.Delete("bt.anti_leech.allowed_cidrs")
	rtLayer.Delete("bt.anti_leech.rule_subscribe_urls")
	resolved, err = config.ResolveLayers(config.LayerStack{YAML: yamlLayer, DB: dbLayer, Runtime: rtLayer, YAMLDownload: dl})
	if err != nil {
		t.Fatalf("ResolveLayers after delete: %v", err)
	}
	if resolved.Sources["bt.anti_leech.allowed_cidrs"] != config.SourceYAML || !slices.Equal(resolved.Config.BT.AntiLeech.AllowedCIDRs, []string{"198.51.100.0/24"}) {
		t.Fatalf("delete fallback mismatch: src=%s val=%v", resolved.Sources["bt.anti_leech.allowed_cidrs"], resolved.Config.BT.AntiLeech.AllowedCIDRs)
	}
	if resolved.Sources["bt.anti_leech.rule_subscribe_urls"] != config.SourceYAML || !slices.Equal(resolved.Config.BT.AntiLeech.RuleSubscribeURLs, []string{"https://rules.example/yaml.txt"}) {
		t.Fatalf("rule_subscribe_urls delete fallback mismatch: src=%s val=%v", resolved.Sources["bt.anti_leech.rule_subscribe_urls"], resolved.Config.BT.AntiLeech.RuleSubscribeURLs)
	}

	assertBTAntiLeechBadPatches(t, yamlLayer, dl, resolved)
}

func assertBTAntiLeechBadPatches(
	t *testing.T,
	yamlLayer config.SparseLayer,
	dl option.GlobalOptionLayer,
	resolved config.ResolvedConfig,
) {
	t.Helper()
	badPatches := []struct {
		key string
		raw string
	}{
		{"bt.anti_leech.mode", `""`},
		{"bt.anti_leech.mode", `"ban\n"`},
		{"bt.anti_leech.ban_ttl", `"0s"`},
		{"bt.anti_leech.stall_upload_timeout", `"0s"`},
		{"bt.anti_leech.min_torrent_size", `"0"`},
		{"bt.anti_leech.min_torrent_size", `""`},
		{"bt.anti_leech.max_unreported_bytes", `"64M\n"`},
		{"bt.anti_leech.max_progress_diff", `0`},
		{"bt.anti_leech.max_rewind_diff", `0`},
		{"bt.anti_leech.max_upload_ratio", `0`},
		{"bt.anti_leech.allowed_cidrs", `[" 1.2.3.4"]`},
		{"bt.anti_leech.rule_refresh_interval", `"0s"`},
		{"bt.anti_leech.rule_refresh_interval", `"59s"`},
		{"bt.anti_leech.rule_refresh_interval", `"721h"`},
		{"bt.anti_leech.rule_subscribe_urls", `[" https://rules.example/a.txt"]`},
		{"bt.anti_leech.rule_subscribe_urls", `["ftp://rules.example/a.txt"]`},
		{"bt.anti_leech.rule_subscribe_urls", `["https:///nohost"]`},
	}
	for _, tc := range badPatches {
		bad := config.NewSparseLayer()
		if err := bad.Set(tc.key, jsontext.Value(tc.raw)); err != nil {
			t.Fatalf("Set(%s=%s): %v", tc.key, tc.raw, err)
		}
		if _, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer, Runtime: bad, YAMLDownload: dl}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("ResolveLayers(%s=%s) err = %v, want ErrInvalidConfig", tc.key, tc.raw, err)
		}
	}
	if resolved.Config.BT.AntiLeech.Mode != "ban" {
		t.Fatalf("failed patches must not mutate previous resolved config")
	}
}

func TestBTAntiLeechValidationBounds(t *testing.T) {
	defer goleak.VerifyNone(t)

	minSize, _ := option.NewByteSize(16 << 10)
	maxSize, _ := option.NewByteSize(1 << 40)
	smallSize, _ := option.NewByteSize((16 << 10) - 1)
	hugeSize, _ := option.NewByteSize((1 << 40) + 1)
	zeroSize, _ := option.NewByteSize(0)

	validCases := []struct {
		name   string
		mutate func(*config.BitTorrentAntiLeechConfig)
	}{
		{"ban_ttl_bounds", func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(time.Second) }},
		{"ban_ttl_max", func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(720 * time.Hour) }},
		{"stall_timeout_min", func(c *config.BitTorrentAntiLeechConfig) {
			c.StallUploadTimeout = algebraic.FromStdDuration(time.Second)
		}},
		{"stall_timeout_max", func(c *config.BitTorrentAntiLeechConfig) {
			c.StallUploadTimeout = algebraic.FromStdDuration(24 * time.Hour)
		}},
		{"bytes_min", func(c *config.BitTorrentAntiLeechConfig) {
			c.MinTorrentSize, c.MinUploadBytes, c.MaxUnreportedBytes, c.StallUploadMinBytes = minSize, minSize, minSize, minSize
		}},
		{"bytes_max", func(c *config.BitTorrentAntiLeechConfig) {
			c.MinTorrentSize, c.MinUploadBytes, c.MaxUnreportedBytes, c.StallUploadMinBytes = maxSize, maxSize, maxSize, maxSize
		}},
		{"floats_bounds", func(c *config.BitTorrentAntiLeechConfig) {
			c.MaxProgressDiff, c.MaxRewindDiff, c.MaxUploadRatio = 1, 1, 100
		}},
		{"cidr_4096", func(c *config.BitTorrentAntiLeechConfig) {
			c.AllowedCIDRs = make([]string, 4096)
			for i := range c.AllowedCIDRs {
				c.AllowedCIDRs[i] = "::ffff:1.2.3.0/120"
			}
		}},
		{"pattern_512_256b", func(c *config.BitTorrentAntiLeechConfig) {
			c.BlockedPeerIDs = make([]string, 512)
			for i := range c.BlockedPeerIDs {
				c.BlockedPeerIDs[i] = strings.Repeat("a", 256)
			}
		}},
		{"persist_bans_false", func(c *config.BitTorrentAntiLeechConfig) { c.PersistBans = false }},
		{"rule_refresh_min", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleRefreshInterval = algebraic.FromStdDuration(time.Minute)
		}},
		{"rule_refresh_max", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleRefreshInterval = algebraic.FromStdDuration(720 * time.Hour)
		}},
		{"rule_subscribe_16", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = make([]string, 16)
			for i := range c.RuleSubscribeURLs {
				c.RuleSubscribeURLs[i] = "https://rules.example/list.txt"
			}
		}},
		{"rule_subscribe_http_ipv6", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = []string{"http://rules.example:8080/a.txt", "https://[2001:db8::1]/b.txt"}
		}},
	}
	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(&cfg.BT.AntiLeech)
			if err := cfg.Validate(); err != nil {
				t.Fatalf("expected valid config, got %v", err)
			}
		})
	}

	invalidCases := []struct {
		name   string
		mutate func(*config.BitTorrentAntiLeechConfig)
	}{
		{"mode_invalid", func(c *config.BitTorrentAntiLeechConfig) { c.Mode = "warn" }},
		{"ban_ttl_zero", func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(0) }},
		{"ban_ttl_neg", func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(-time.Second) }},
		{"ban_ttl_over", func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(721 * time.Hour) }},
		{"stall_zero", func(c *config.BitTorrentAntiLeechConfig) { c.StallUploadTimeout = algebraic.FromStdDuration(0) }},
		{"stall_over", func(c *config.BitTorrentAntiLeechConfig) {
			c.StallUploadTimeout = algebraic.FromStdDuration(25 * time.Hour)
		}},
		{"size_zero", func(c *config.BitTorrentAntiLeechConfig) { c.MinTorrentSize = zeroSize }},
		{"size_small", func(c *config.BitTorrentAntiLeechConfig) { c.MinUploadBytes = smallSize }},
		{"size_huge", func(c *config.BitTorrentAntiLeechConfig) { c.MaxUnreportedBytes = hugeSize }},
		{"progress_nan", func(c *config.BitTorrentAntiLeechConfig) { c.MaxProgressDiff = math.NaN() }},
		{"progress_inf", func(c *config.BitTorrentAntiLeechConfig) { c.MaxProgressDiff = math.Inf(1) }},
		{"rewind_zero", func(c *config.BitTorrentAntiLeechConfig) { c.MaxRewindDiff = 0 }},
		{"ratio_low", func(c *config.BitTorrentAntiLeechConfig) { c.MaxUploadRatio = 0.99 }},
		{"ratio_high", func(c *config.BitTorrentAntiLeechConfig) { c.MaxUploadRatio = 100.1 }},
		{"cidr_4097", func(c *config.BitTorrentAntiLeechConfig) {
			c.BlockedCIDRs = make([]string, 4097)
			for i := range c.BlockedCIDRs {
				c.BlockedCIDRs[i] = "203.0.113.1/32"
			}
		}},
		{"cidr_zone", func(c *config.BitTorrentAntiLeechConfig) { c.AllowedCIDRs = []string{"fe80::1%eth0"} }},
		{"cidr_pad", func(c *config.BitTorrentAntiLeechConfig) { c.BlockedCIDRs = []string{"1.2.3.4 "} }},
		{"cidr_ctrl", func(c *config.BitTorrentAntiLeechConfig) { c.BlockedCIDRs = []string{"1.2.3.4\x00"} }},
		{"pattern_513", func(c *config.BitTorrentAntiLeechConfig) {
			c.AllowedClientNames = make([]string, 513)
			for i := range c.AllowedClientNames {
				c.AllowedClientNames[i] = "p"
			}
		}},
		{"pattern_257b", func(c *config.BitTorrentAntiLeechConfig) { c.BlockedClientNames = []string{strings.Repeat("a", 257)} }},
		{"pattern_blank", func(c *config.BitTorrentAntiLeechConfig) { c.AllowedPeerIDs = []string{"   "} }},
		{"pattern_ctrl", func(c *config.BitTorrentAntiLeechConfig) { c.BlockedPeerIDs = []string{"a\nb"} }},
		{"pattern_empty_re", func(c *config.BitTorrentAntiLeechConfig) { c.BlockedPeerIDs = []string{"re:"} }},
		{"pattern_bad_re", func(c *config.BitTorrentAntiLeechConfig) { c.BlockedClientNames = []string{"re:[unclosed"} }},
		{"rule_refresh_zero", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleRefreshInterval = algebraic.FromStdDuration(0)
		}},
		{"rule_refresh_under", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleRefreshInterval = algebraic.FromStdDuration(59 * time.Second)
		}},
		{"rule_refresh_neg", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleRefreshInterval = algebraic.FromStdDuration(-time.Minute)
		}},
		{"rule_refresh_over", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleRefreshInterval = algebraic.FromStdDuration(720*time.Hour + time.Second)
		}},
		{"rule_subscribe_17", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = make([]string, 17)
			for i := range c.RuleSubscribeURLs {
				c.RuleSubscribeURLs[i] = "https://rules.example/list.txt"
			}
		}},
		{"rule_subscribe_empty", func(c *config.BitTorrentAntiLeechConfig) { c.RuleSubscribeURLs = []string{""} }},
		{"rule_subscribe_pad", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = []string{"https://rules.example/list.txt "}
		}},
		{"rule_subscribe_ctrl", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = []string{"https://rules.example/list\x07.txt"}
		}},
		{"rule_subscribe_scheme", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = []string{"ftp://rules.example/list.txt"}
		}},
		{"rule_subscribe_no_host", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = []string{"https:///nohost"}
		}},
		{"rule_subscribe_opaque", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = []string{"https:opaque"}
		}},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(&cfg.BT.AntiLeech)
			if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("expected ErrInvalidConfig, got %v", err)
			}
		})
	}
}
