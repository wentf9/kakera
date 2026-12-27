package config_test

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
	"go.yaml.in/yaml/v3"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
)

type stubDNSResolver struct {
	records map[string][]netip.Addr
}

func (s stubDNSResolver) LookupIPAddr(_ context.Context, host string) ([]netip.Addr, error) {
	return s.records[host], nil
}

func TestV2Sections_FullYAMLDefaultsAndHelpers(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = `
network:
  enable_http3: true
proxy:
  rules:
    - kind: domain_suffix
      pattern: internal.lan
      action: direct
    - kind: keyword
      pattern: github
      action: proxy
      proxy_url: socks5h://alice:RulePass99@127.0.0.1:1080
    - kind: cidr
      pattern: 10.0.0.0/8
      action: direct
    - kind: default
      action: proxy
      proxy_url: http://bob:DefaultPass88@127.0.0.1:7890
schedule:
  enabled: true
  default_limit: 50M
  windows:
    - days: [mon, tuesday, wed, Thu, fri]
      start: "09:00"
      end: "18:00"
      limit: 5M
    - start: "23:00"
      end: "07:00"
      limit: 0
    - days: [sat, sunday]
      start: "00:00"
      end: "24:00"
      limit: 20M
bt:
  tracker_subscribe_urls:
    - https://trackers.example.org/best.txt
    - http://127.0.0.1:8080/trackers.txt
  tracker_refresh_interval: 6h
api:
  enabled: true
  enable_metrics: false
  enable_pprof: true
extproto:
  s3:
    endpoint: https://s3.example.com:9000
    region: us-east-1
    access_key_id: AKIAEXAMPLE123
    secret_access_key: SuperSecretS3Key!
    use_path_style: true
    skip_verify_tls: true
  sftp:
    known_hosts_file: /etc/kakera/known_hosts
    username: sftpuser
    password: SFTPPassword!42
    private_key_file: /etc/kakera/id_ed25519
    passphrase: KeyPassphrase!99
download:
  bt_sequential: true
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	assertV2NetworkAPIAndBT(t, cfg)
	assertV2Schedule(t, cfg)
	assertV2ProxyRulesAndRouter(t, cfg)
	assertV2ExtProtoSecrets(t, cfg)
	assertV2BTSequential(t, cfg)
}

func assertV2NetworkAPIAndBT(t *testing.T, cfg *config.Config) {
	t.Helper()
	if !cfg.Network.EnableHTTP3 {
		t.Error("Network.EnableHTTP3 = false, want true")
	}
	if !cfg.API.Enabled || cfg.API.EnableMetrics || !cfg.API.EnablePprof {
		t.Errorf("unexpected API config: %+v", cfg.API)
	}
	wantURLs := []string{"https://trackers.example.org/best.txt", "http://127.0.0.1:8080/trackers.txt"}
	if !slices.Equal(cfg.BT.TrackerSubscribeURLs, wantURLs) {
		t.Errorf("BT.TrackerSubscribeURLs = %v, want %v", cfg.BT.TrackerSubscribeURLs, wantURLs)
	}
	if cfg.BT.TrackerRefreshInterval.Std() != 6*time.Hour {
		t.Errorf("BT.TrackerRefreshInterval = %v, want 6h", cfg.BT.TrackerRefreshInterval)
	}
}

func assertV2Schedule(t *testing.T, cfg *config.Config) {
	t.Helper()
	if !cfg.Schedule.Enabled {
		t.Fatal("Schedule.Enabled = false, want true")
	}
	if cfg.Schedule.DefaultLimit.BytesPerSec() != 50<<20 {
		t.Fatalf("Schedule.DefaultLimit = %d, want 50 MiB/s", cfg.Schedule.DefaultLimit.BytesPerSec())
	}
	windows, err := cfg.BuildRateScheduleWindows()
	if err != nil {
		t.Fatalf("BuildRateScheduleWindows: %v", err)
	}
	if len(windows) != 3 {
		t.Fatalf("len(windows) = %d, want 3", len(windows))
	}
	if windows[0].StartMinute != 9*60 || windows[0].EndMinute != 18*60 || windows[0].Limit.BytesPerSec() != 5<<20 || len(windows[0].Days) != 5 {
		t.Fatalf("unexpected window[0]: %+v", windows[0])
	}
	if windows[1].StartMinute != 23*60 || windows[1].EndMinute != 7*60 || !windows[1].Limit.IsUnlimited() || len(windows[1].Days) != 0 {
		t.Fatalf("unexpected overnight window[1]: %+v", windows[1])
	}
	if windows[2].StartMinute != 0 || windows[2].EndMinute != 24*60 || windows[2].Limit.BytesPerSec() != 20<<20 {
		t.Fatalf("unexpected weekend window[2]: %+v", windows[2])
	}
}

func assertV2ProxyRulesAndRouter(t *testing.T, cfg *config.Config) {
	t.Helper()
	if len(cfg.Proxy.Rules) != 4 {
		t.Fatalf("len(Proxy.Rules) = %d, want 4", len(cfg.Proxy.Rules))
	}
	dns := stubDNSResolver{
		records: map[string][]netip.Addr{
			"nas.corp": {netip.MustParseAddr("10.1.2.3")},
		},
	}
	router, err := cfg.NewProxyRouter(dns)
	if err != nil {
		t.Fatalf("NewProxyRouter(dns): %v", err)
	}
	defer func() { _ = router.Close() }()

	ruleRouter, ok := router.(*sys.RuleProxyRouter)
	if !ok {
		t.Fatalf("NewProxyRouter returned %T, want *sys.RuleProxyRouter when rules are configured", router)
	}

	ctx := context.Background()
	if tgt, err := ruleRouter.Route(ctx, "https://dl.internal.lan/file.bin"); err != nil || tgt.Kind != ports.ProxyKindDirect {
		t.Fatalf("domain_suffix route = (%+v, %v), want direct", tgt, err)
	}
	ghTgt, err := ruleRouter.Route(ctx, "https://github.com/org/repo/releases/a.tar.gz")
	if err != nil || ghTgt.Kind != ports.ProxyKindSOCKS5 || ghTgt.Address != "127.0.0.1:1080" ||
		ghTgt.Username != "alice" || !ghTgt.Password.EqualString("RulePass99") {
		t.Fatalf("keyword route = (%+v, %v), want socks5://alice:***@127.0.0.1:1080", ghTgt, err)
	}
	if tgt, err := ruleRouter.Route(ctx, "https://nas.corp/archive.iso"); err != nil || tgt.Kind != ports.ProxyKindDirect {
		t.Fatalf("CIDR DNS route = (%+v, %v), want direct", tgt, err)
	}
	defTgt, err := ruleRouter.Route(ctx, "https://example.org/file.bin")
	if err != nil || defTgt.Kind != ports.ProxyKindHTTP || defTgt.Address != "127.0.0.1:7890" ||
		!defTgt.Password.EqualString("DefaultPass88") {
		t.Fatalf("default route = (%+v, %v), want http://bob:***@127.0.0.1:7890", defTgt, err)
	}
}

func assertV2ExtProtoSecrets(t *testing.T, cfg *config.Config) {
	t.Helper()
	s3 := cfg.ExtProto.S3
	if s3.Endpoint != "https://s3.example.com:9000" || s3.Region != "us-east-1" ||
		s3.AccessKeyID != "AKIAEXAMPLE123" || !s3.UsePathStyle || !s3.SkipVerifyTLS ||
		!s3.SecretAccessKey.EqualString("SuperSecretS3Key!") {
		t.Fatalf("unexpected S3 config: %+v", s3)
	}
	sftp := cfg.ExtProto.SFTP
	if sftp.KnownHostsFile != "/etc/kakera/known_hosts" || sftp.Username != "sftpuser" ||
		sftp.PrivateKeyFile != "/etc/kakera/id_ed25519" ||
		!sftp.Password.EqualString("SFTPPassword!42") ||
		!sftp.Passphrase.EqualString("KeyPassphrase!99") {
		t.Fatalf("unexpected SFTP config: %+v", sftp)
	}
}

func assertV2BTSequential(t *testing.T, cfg *config.Config) {
	t.Helper()
	if !cfg.Download.SequentialDownload {
		t.Fatal("Download.SequentialDownload = false, want true")
	}
}

func TestV2DefaultsAndStaticRouterFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()

	if !cfg.Network.EnableHTTP3 {
		t.Error("default Network.EnableHTTP3 = false, want true")
	}
	if cfg.Schedule.Enabled {
		t.Error("default Schedule.Enabled = true, want false")
	}
	if !cfg.API.Enabled || !cfg.API.EnableMetrics || cfg.API.EnablePprof {
		t.Errorf("default API = %+v, want enabled=true metrics=true pprof=false", cfg.API)
	}
	if cfg.BT.TrackerRefreshInterval.Std() != config.DefaultBTTrackerRefreshInterval {
		t.Errorf("default TrackerRefreshInterval = %v, want %v", cfg.BT.TrackerRefreshInterval, config.DefaultBTTrackerRefreshInterval)
	}

	router, err := cfg.NewProxyRouter(nil)
	if err != nil {
		t.Fatalf("NewProxyRouter(nil): %v", err)
	}
	defer func() { _ = router.Close() }()
	if _, ok := router.(*sys.StaticProxyRouter); !ok {
		t.Fatalf("NewProxyRouter without rules returned %T, want *sys.StaticProxyRouter", router)
	}
	if _, err := cfg.NewProxyRouter(nil, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("NewProxyRouter with >1 resolver = %v, want ErrInvalidConfig", err)
	}
}

func TestV2BTSequential_TriStateAndEnv(t *testing.T) {
	defer goleak.VerifyNone(t)

	omittedLayer, err := config.ParseYAMLBytesToSparse([]byte("download:\n  split: 8\n"))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse(omitted): %v", err)
	}
	if omittedLayer.Has("download.bt_sequential") {
		t.Fatal("omitted bt_sequential must not appear in YAML SparseLayer")
	}

	for _, want := range []bool{false, true} {
		val := want
		rawBytes, err := yaml.Marshal(config.YAMLConfig{
			Download: config.YAMLDownloadConfig{BTSequential: &val},
		})
		if err != nil {
			t.Fatalf("yaml.Marshal(%v): %v", want, err)
		}
		if !strings.Contains(string(rawBytes), "bt_sequential:") {
			t.Fatalf("marshaled YAML missing bt_sequential: %s", string(rawBytes))
		}
		layer, err := config.ParseYAMLBytesToSparse(rawBytes)
		if err != nil {
			t.Fatalf("ParseYAMLBytesToSparse(%v): %v", want, err)
		}
		if !layer.Has("download.bt_sequential") {
			t.Fatalf("explicit bt_sequential=%v missing from SparseLayer", want)
		}
		res, err := config.ResolveLayers(config.LayerStack{YAML: layer})
		if err != nil {
			t.Fatalf("ResolveLayers(%v): %v", want, err)
		}
		if res.Config.Download.SequentialDownload != want || res.Sources["download.bt_sequential"] != config.SourceYAML {
			t.Fatalf("resolved SequentialDownload = (%v, %s), want (%v, yaml)",
				res.Config.Download.SequentialDownload, res.Sources["download.bt_sequential"], want)
		}
	}

	cfg, err := config.LoadFromReader(strings.NewReader("download:\n  bt_sequential: false\n"), fakeEnv{
		config.EnvBTSequential:  "true",
		config.EnvEnableHTTP3:   "true",
		config.EnvEnablePprof:   "true",
		config.EnvEnableMetrics: "false",
		config.EnvAPIEnabled:    "false",
	})
	if err != nil {
		t.Fatalf("LoadFromReader(env): %v", err)
	}

	if !cfg.Network.EnableHTTP3 || !cfg.API.EnablePprof || cfg.API.EnableMetrics || cfg.API.Enabled {
		t.Fatalf("env overrides not applied: net=%+v api=%+v", cfg.Network, cfg.API)
	}
	eff, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, cfg.GlobalOptions())
	if err != nil || !eff.SequentialDownload {
		t.Fatalf("effective SequentialDownload = (%v, %v), want (true, nil)", eff.SequentialDownload, err)
	}
}

func TestV2Secrets_BuildAndRoute(t *testing.T) {
	defer goleak.VerifyNone(t)

	rawYAML := config.YAMLConfig{
		Proxy: config.YAMLProxyConfig{
			Rules: []config.YAMLProxyRuleConfig{{
				Kind:     "default",
				Action:   "proxy",
				ProxyURL: "socks5://u:RuleBoxSecret@127.0.0.1:1080",
			}},
		},
		ExtProto: config.YAMLExtProtoConfig{
			S3: config.YAMLS3Config{
				Endpoint:        "https://minio.local:9000",
				AccessKeyID:     "AKIA",
				SecretAccessKey: "S3BoxSecret",
			},
			SFTP: config.YAMLSFTPConfig{
				Username:   "alice",
				Password:   "SFTPPassSecret",
				Passphrase: "SFTPKeySecret",
			},
		},
	}

	encoded, err := yaml.Marshal(rawYAML)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	cfg, err := config.LoadFromReader(bytes.NewReader(encoded), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	router, err := cfg.NewProxyRouter(nil)
	if err != nil {
		t.Fatalf("NewProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	if !cfg.ExtProto.S3.SecretAccessKey.EqualString("S3BoxSecret") ||
		!cfg.ExtProto.SFTP.Password.EqualString("SFTPPassSecret") ||
		!cfg.ExtProto.SFTP.Passphrase.EqualString("SFTPKeySecret") {
		t.Fatal("extproto secret.Box values mismatch after LoadFromReader")
	}
	tgt, err := router.Route(context.Background(), "https://example.org/x")
	if err != nil || !tgt.Password.EqualString("RuleBoxSecret") {
		t.Fatalf("router secret.Box mismatch: (%+v, %v)", tgt, err)
	}
}

func TestV2ValidationRejectionsAndStrictKnownFields(t *testing.T) {
	defer goleak.VerifyNone(t)

	badYAMLs := []struct {
		name string
		doc  string
	}{
		{"unknown_v2_field", "api:\n  unknown_knob: true\n"},
		{"proxy_rule_bad_kind", "proxy:\n  rules:\n    - kind: regex\n      pattern: foo\n      action: direct\n"},
		{"proxy_rule_default_with_pattern", "proxy:\n  rules:\n    - kind: default\n      pattern: should-not-exist\n      action: direct\n"},
		{"proxy_rule_direct_with_url", "proxy:\n  rules:\n    - kind: default\n      action: direct\n      proxy_url: http://127.0.0.1:8080\n"},
		{"proxy_rule_proxy_without_url", "proxy:\n  rules:\n    - kind: default\n      action: proxy\n"},
		{"proxy_rule_bad_cidr", "proxy:\n  rules:\n    - kind: cidr\n      pattern: not-a-cidr\n      action: direct\n"},
		{"schedule_bad_weekday", "schedule:\n  windows:\n    - days: [funday]\n      start: \"09:00\"\n      end: \"17:00\"\n"},
		{"schedule_bad_start", "schedule:\n  windows:\n    - start: \"24:00\"\n      end: \"01:00\"\n"},
		{"schedule_signed_start", "schedule:\n  windows:\n    - start: \"+1:+2\"\n      end: \"09:00\"\n"},
		{"schedule_signed_end", "schedule:\n  windows:\n    - start: \"09:00\"\n      end: \"+9:+5\"\n"},
		{"schedule_negative_hour", "schedule:\n  windows:\n    - start: \"-1:00\"\n      end: \"09:00\"\n"},
		{"schedule_non_digit_minute", "schedule:\n  windows:\n    - start: \"09:0a\"\n      end: \"10:00\"\n"},
		{"schedule_equal_start_end", "schedule:\n  windows:\n    - start: \"12:00\"\n      end: \"12:00\"\n"},
		{"bt_tracker_non_http", "bt:\n  tracker_subscribe_urls:\n    - ftp://trackers.example.org/list.txt\n"},
		{"bt_tracker_zero_interval", "bt:\n  tracker_refresh_interval: 0s\n"},
		{"s3_bad_endpoint", "extproto:\n  s3:\n    endpoint: ftp://bad-s3.local\n"},
		{"sftp_control_char", "extproto:\n  sftp:\n    username: \"alice\\nroot\"\n"},
	}

	for _, tc := range badYAMLs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.LoadFromReader(strings.NewReader(tc.doc), nil); !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("LoadFromReader(%s) = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}

	for _, key := range []string{config.EnvEnableHTTP3, config.EnvEnablePprof, config.EnvBTSequential} {
		if _, err := config.LoadFromEnv(fakeEnv{key: "notabool"}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("LoadFromEnv(%s=notabool) = %v, want ErrInvalidConfig", key, err)
		}
	}
}

func TestV2ProxyRouter_AllProxyFallbackWithNonDefaultRules(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("yaml_all_proxy_fallback_and_wipe_isolation", testYAMLAllProxyFallbackAndWipeIsolation)
	t.Run("env_all_proxy_fallback_with_non_default_rules", testEnvAllProxyFallbackWithNonDefaultRules)
	t.Run("explicit_default_rule_overrides_all_proxy", testExplicitDefaultRuleOverridesAllProxy)
}

func testYAMLAllProxyFallbackAndWipeIsolation(t *testing.T) {
	const yamlDoc = `
proxy:
  all_proxy: socks5://u:FallbackSecret99@127.0.0.1:1080
  rules:
    - kind: domain_suffix
      pattern: internal.lan
      action: direct
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	router, err := cfg.NewProxyRouter(nil)
	if err != nil {
		t.Fatalf("NewProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	ruleRouter, ok := router.(*sys.RuleProxyRouter)
	if !ok {
		t.Fatalf("NewProxyRouter returned %T, want *sys.RuleProxyRouter", router)
	}

	ctx := context.Background()
	if tgt, err := ruleRouter.Route(ctx, "https://dl.internal.lan/file.bin"); err != nil || tgt.Kind != ports.ProxyKindDirect {
		t.Fatalf("matched domain_suffix route = (%+v, %v), want direct", tgt, err)
	}
	fallbackTgt, err := ruleRouter.Route(ctx, "https://example.org/file.bin")
	if err != nil || fallbackTgt.Kind != ports.ProxyKindSOCKS5 || fallbackTgt.Address != "127.0.0.1:1080" ||
		fallbackTgt.Username != "u" || !fallbackTgt.Password.EqualString("FallbackSecret99") {
		t.Fatalf("fallback route = (%+v, %v), want socks5://u:***@127.0.0.1:1080", fallbackTgt, err)
	}
}

func testEnvAllProxyFallbackWithNonDefaultRules(t *testing.T) {
	const yamlDoc = `
proxy:
  rules:
    - kind: domain_suffix
      pattern: internal.lan
      action: direct
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvAllProxy: "http://envu:EnvSecret77@127.0.0.1:7890",
	})
	if err != nil {
		t.Fatalf("LoadFromReader(env): %v", err)
	}

	router, err := cfg.NewProxyRouter(nil)
	if err != nil {
		t.Fatalf("NewProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	ctx := context.Background()
	if tgt, err := router.Route(ctx, "https://dl.internal.lan/a"); err != nil || tgt.Kind != ports.ProxyKindDirect {
		t.Fatalf("matched domain_suffix route = (%+v, %v), want direct", tgt, err)
	}
	tgt, err := router.Route(ctx, "https://example.org/a")
	if err != nil || tgt.Kind != ports.ProxyKindHTTP || tgt.Address != "127.0.0.1:7890" ||
		tgt.Username != "envu" || !tgt.Password.EqualString("EnvSecret77") {
		t.Fatalf("KAKERA_ALL_PROXY fallback route = (%+v, %v), want http://envu:***@127.0.0.1:7890", tgt, err)
	}
}

func testExplicitDefaultRuleOverridesAllProxy(t *testing.T) {
	const yamlDoc = `
proxy:
  all_proxy: socks5://u:UnusedFallback@127.0.0.1:1080
  rules:
    - kind: domain_suffix
      pattern: internal.lan
      action: direct
    - kind: default
      action: direct
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	router, err := cfg.NewProxyRouter(nil)
	if err != nil {
		t.Fatalf("NewProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	tgt, err := router.Route(context.Background(), "https://example.org/a")
	if err != nil || tgt.Kind != ports.ProxyKindDirect {
		t.Fatalf("explicit default rule route = (%+v, %v), want direct", tgt, err)
	}
}

func TestBuildEffectiveProxyRules(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilCfg *config.Config
	if _, _, err := nilCfg.BuildEffectiveProxyRules(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil Config err = %v, want ErrInvalidConfig", err)
	}

	emptyCfg := config.DefaultConfig()
	if rules, hasFB, err := emptyCfg.BuildEffectiveProxyRules(); err != nil || hasFB || len(rules) != 0 {
		t.Fatalf("empty rules = (%d, %v, %v), want (0, false, nil)", len(rules), hasFB, err)
	}

	directCfg, err := config.LoadFromReader(strings.NewReader(`
proxy:
  rules:
    - kind: domain_suffix
      pattern: internal.lan
      action: direct
`), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(direct): %v", err)
	}
	if rules, hasFB, err := directCfg.BuildEffectiveProxyRules(); err != nil || hasFB || len(rules) != 1 {
		t.Fatalf("direct without default = (%d, %v, %v), want (1, false, nil)", len(rules), hasFB, err)
	}

	fbCfg, err := config.LoadFromReader(strings.NewReader(`
proxy:
  all_proxy: socks5://u:Pass@127.0.0.1:1080
  rules:
    - kind: domain_suffix
      pattern: internal.lan
      action: direct
`), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(fallback): %v", err)
	}
	rules, hasFB, err := fbCfg.BuildEffectiveProxyRules()
	if err != nil || !hasFB || len(rules) != 2 || rules[1].Kind() != sys.ProxyRuleKindDefault {
		t.Fatalf("proxy without default = (%d, %v, %v), want (2, true, nil) ending in default", len(rules), hasFB, err)
	}
	if rules[1].Action().Target().Address != "127.0.0.1:1080" || !rules[1].Action().Target().Password.EqualString("Pass") {
		t.Fatalf("fallback rule target = %+v, want 127.0.0.1:1080 with Pass", rules[1].Action().Target())
	}

	explicitCfg, err := config.LoadFromReader(strings.NewReader(`
proxy:
  all_proxy: socks5://u:Pass@127.0.0.1:1080
  rules:
    - kind: domain_suffix
      pattern: internal.lan
      action: direct
    - kind: default
      action: direct
`), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(explicit): %v", err)
	}
	if rules, hasFB, err := explicitCfg.BuildEffectiveProxyRules(); err != nil || hasFB || len(rules) != 2 {
		t.Fatalf("proxy with explicit default = (%d, %v, %v), want (2, false, nil)", len(rules), hasFB, err)
	}
}
