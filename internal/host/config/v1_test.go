package config_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
	"go.yaml.in/yaml/v3"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestV1Sections_FullYAMLAndDefaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = `
network:
  dns_servers:
    - 1.1.1.1
    - 8.8.8.8:53
    - "[2606:4700:4700::1111]:53"
  doh_url: https://cloudflare-dns.com/dns-query
  ip_preference: ipv4_first
bt:
  enabled: false
  listen_port: 51413
  enable_dht: false
  enable_pex: false
  enable_lpd: true
  peer_id_prefix: "-KK1000-"
  user_agent: "Kakera-BT/1.0"
hooks:
  on_download_start: /usr/local/bin/on-start.sh
  on_download_pause: /usr/local/bin/on-pause.sh
  on_download_stop: /usr/local/bin/on-stop.sh
  on_download_complete: /usr/local/bin/on-complete.sh
  on_download_error: /usr/local/bin/on-error.sh
  on_bt_download_complete: /usr/local/bin/on-bt.sh
  shell_timeout: 45s
  webhooks:
    - url: https://hooks.example.com/kakera
      secret: webhook-hmac-secret-01
      headers:
        X-Source: nas-1
      events:
        - on-download-complete
        - on_download_error
        - on-download-complete
      timeout: 15s
      max_retries: 5
      retry_base_wait: 1s
    - url: http://127.0.0.1:9090/events
webui:
  enabled: true
  dir: /srv/ariang
download:
  check_certificate: false
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	assertV1NetworkAndBT(t, cfg)
	assertV1HooksAndWebUI(t, cfg)
	assertV1CheckCertificate(t, cfg)
}

func assertV1NetworkAndBT(t *testing.T, cfg *config.Config) {
	t.Helper()
	wantDNS := []string{"1.1.1.1", "8.8.8.8:53", "[2606:4700:4700::1111]:53"}
	if !slices.Equal(cfg.Network.DNSServers, wantDNS) {
		t.Errorf("Network.DNSServers = %v, want %v", cfg.Network.DNSServers, wantDNS)
	}
	if cfg.Network.DoHURL != "https://cloudflare-dns.com/dns-query" {
		t.Errorf("Network.DoHURL = %q", cfg.Network.DoHURL)
	}
	if cfg.Network.IPPreference != sys.IPPreferenceIPv4First {
		t.Errorf("Network.IPPreference = %v, want ipv4_first", cfg.Network.IPPreference)
	}
	resolver, err := cfg.NewDNSResolver()
	if err != nil {
		t.Fatalf("NewDNSResolver: %v", err)
	}
	if resolver.Preference() != sys.IPPreferenceIPv4First {
		t.Errorf("resolver.Preference() = %v, want ipv4_first", resolver.Preference())
	}
	_ = resolver.Close()

	if cfg.BT.Enabled || cfg.BT.ListenPort != 51413 ||
		cfg.BT.EnableDHT || cfg.BT.EnablePEX || !cfg.BT.EnableLPD ||
		cfg.BT.PeerIDPrefix != "-KK1000-" || cfg.BT.UserAgent != "Kakera-BT/1.0" {
		t.Errorf("unexpected BT config: %+v", cfg.BT)
	}
}

func assertV1HooksAndWebUI(t *testing.T, cfg *config.Config) {
	t.Helper()
	if !cfg.Hooks.HasTargets() {
		t.Fatal("Hooks.HasTargets() = false, want true")
	}
	if cfg.Hooks.ShellTimeout.Std() != 45*time.Second {
		t.Errorf("Hooks.ShellTimeout = %v, want 45s", cfg.Hooks.ShellTimeout)
	}
	if len(cfg.Hooks.Scripts) != 6 ||
		cfg.Hooks.Scripts[fsm.HookStart] != "/usr/local/bin/on-start.sh" ||
		cfg.Hooks.Scripts[fsm.HookPause] != "/usr/local/bin/on-pause.sh" ||
		cfg.Hooks.Scripts[fsm.HookStop] != "/usr/local/bin/on-stop.sh" ||
		cfg.Hooks.Scripts[fsm.HookComplete] != "/usr/local/bin/on-complete.sh" ||
		cfg.Hooks.Scripts[fsm.HookError] != "/usr/local/bin/on-error.sh" ||
		cfg.Hooks.Scripts[fsm.HookBtComplete] != "/usr/local/bin/on-bt.sh" {
		t.Errorf("unexpected Hooks.Scripts: %+v", cfg.Hooks.Scripts)
	}
	if len(cfg.Hooks.Webhooks) != 2 {
		t.Fatalf("len(Hooks.Webhooks) = %d, want 2", len(cfg.Hooks.Webhooks))
	}
	w0 := cfg.Hooks.Webhooks[0]
	w0Retries, w0HasRetries := w0.MaxRetries.Get()
	if w0.URL != "https://hooks.example.com/kakera" ||
		!w0.Secret.EqualString("webhook-hmac-secret-01") ||
		w0.Headers["X-Source"] != "nas-1" ||
		!slices.Equal(w0.Events, []fsm.HookKind{fsm.HookComplete, fsm.HookError}) ||
		w0.Timeout.Std() != 15*time.Second || !w0HasRetries || w0Retries != 5 || w0.RetryBaseWait.Std() != time.Second {
		t.Errorf("unexpected webhook[0]: %+v", w0)
	}
	w1 := cfg.Hooks.Webhooks[1]
	if w1.URL != "http://127.0.0.1:9090/events" ||
		w1.Secret.IsValid() || len(w1.Events) != 0 ||
		w1.Timeout.Std() != config.DefaultWebhookTimeout ||
		w1.MaxRetries.IsSome() ||
		w1.RetryBaseWait.Std() != config.DefaultWebhookRetryBaseWait {
		t.Errorf("unexpected webhook[1]: %+v", w1)
	}
	if !cfg.WebUI.Enabled || cfg.WebUI.Dir != "/srv/ariang" {
		t.Errorf("unexpected WebUI: %+v", cfg.WebUI)
	}
}

func assertV1CheckCertificate(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.Download.CheckCertificate {
		t.Errorf("Download.CheckCertificate = true, want false")
	}
	eff, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, cfg.GlobalOptions())
	if err != nil {
		t.Fatalf("option.Resolve: %v", err)
	}
	if eff.CheckCertificate {
		t.Error("effective CheckCertificate = true, want false from YAML")
	}
}

func TestV1CheckCertificate_NoneVsFalseVsTrue(t *testing.T) {
	defer goleak.VerifyNone(t)

	yamlNone, err := config.ParseYAMLBytesToSparse([]byte("download:\n  split: 8\n"))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse(none): %v", err)
	}
	if yamlNone.Has("download.check_certificate") {
		t.Fatal("unset check_certificate must remain absent from YAML SparseLayer")
	}
	resNone, err := config.ResolveLayers(config.LayerStack{YAML: yamlNone})
	if err != nil {
		t.Fatalf("ResolveLayers(none): %v", err)
	}
	if resNone.Sources["download.check_certificate"] != config.SourceDefault || !resNone.Config.Download.CheckCertificate {
		t.Fatalf("default CheckCertificate = (%v, %s), want (true, default)", resNone.Config.Download.CheckCertificate, resNone.Sources["download.check_certificate"])
	}
	effNone, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, resNone.Config.GlobalOptions())
	if err != nil || !effNone.CheckCertificate {
		t.Fatalf("effective None CheckCertificate = (%v, %v), want (true, nil)", effNone.CheckCertificate, err)
	}

	cfgTrue, err := config.LoadFromReader(strings.NewReader("download:\n  check_certificate: false\n"), fakeEnv{
		config.EnvCheckCertificate: "true",
	})
	if err != nil {
		t.Fatalf("LoadFromReader(env true): %v", err)
	}
	if !cfgTrue.Download.CheckCertificate {
		t.Fatal("Env CheckCertificate=true failed to override YAML false")
	}
	effTrue, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, cfgTrue.GlobalOptions())
	if err != nil || !effTrue.CheckCertificate {
		t.Fatalf("effective env true CheckCertificate = (%v, %v), want (true, nil)", effTrue.CheckCertificate, err)
	}
}

func TestV1EnvOverrides_NetworkAndWebUI(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = `
network:
  dns_servers:
    - 8.8.8.8
  doh_url: https://dns.google/dns-query
  ip_preference: ipv6_first
webui:
  enabled: false
  dir: /old/ariang
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvDNSServers:   "9.9.9.9, 1.1.1.1:5353",
		config.EnvDoHURL:       "http://127.0.0.1:8053/dns-query",
		config.EnvIPPreference: "ipv6-only",
		config.EnvWebUIDir:     "/env/ariang",
	})
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	if !slices.Equal(cfg.Network.DNSServers, []string{"9.9.9.9", "1.1.1.1:5353"}) {
		t.Errorf("Network.DNSServers = %v", cfg.Network.DNSServers)
	}
	if cfg.Network.DoHURL != "http://127.0.0.1:8053/dns-query" {
		t.Errorf("Network.DoHURL = %q", cfg.Network.DoHURL)
	}
	if cfg.Network.IPPreference != sys.IPPreferenceIPv6Only {
		t.Errorf("Network.IPPreference = %v, want ipv6_only", cfg.Network.IPPreference)
	}
	if !cfg.WebUI.Enabled || cfg.WebUI.Dir != "/env/ariang" {
		t.Errorf("WebUI = %+v, want enabled=true dir=/env/ariang", cfg.WebUI)
	}

	cfg2, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvDNSServers: "",
		config.EnvDoHURL:     "",
		config.EnvWebUIDir:   "/env/ariang",
		config.EnvWebUI:      "false",
	})
	if err != nil {
		t.Fatalf("LoadFromReader(clear): %v", err)
	}

	if len(cfg2.Network.DNSServers) != 0 || cfg2.Network.DoHURL != "" {
		t.Errorf("empty env should clear DNS/DoH, got %+v", cfg2.Network)
	}
	if cfg2.WebUI.Enabled || cfg2.WebUI.Dir != "/env/ariang" {
		t.Errorf("explicit KAKERA_WEB_UI=false should keep disabled, got %+v", cfg2.WebUI)
	}

	cfgDirOnly, err := config.LoadFromReader(strings.NewReader("webui:\n  dir: /srv/ariang\n"), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(webui.dir only): %v", err)
	}
	if !cfgDirOnly.WebUI.Enabled || cfgDirOnly.WebUI.Dir != "/srv/ariang" {
		t.Errorf("webui.dir only = %+v, want enabled=true dir=/srv/ariang", cfgDirOnly.WebUI)
	}
}

func TestV1Hooks_SecretLifecycleAndBuildHookConfig(t *testing.T) {
	defer goleak.VerifyNone(t)

	rawYAML := config.YAMLConfig{
		Hooks: config.YAMLHooksConfig{
			OnDownloadComplete: "/bin/echo",
			Webhooks: []config.YAMLWebhookConfig{
				{
					URL:    "https://hooks.example.com/a",
					Secret: "secret-alpha-111",
					Events: []string{"on-download-complete"},
				},
				{
					URL: "https://hooks.example.com/b",
				},
				{
					URL:    "https://hooks.example.com/c",
					Secret: "secret-gamma-333",
				},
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
	sec0 := cfg.Hooks.Webhooks[0].Secret
	sec2 := cfg.Hooks.Webhooks[2].Secret
	if !sec0.EqualString("secret-alpha-111") {
		t.Fatal("webhook[0] secret.Box mismatch")
	}
	if cfg.Hooks.Webhooks[1].Secret.IsValid() {
		t.Fatal("webhook[1] should not have a secret.Box")
	}
	if !sec2.EqualString("secret-gamma-333") {
		t.Fatal("webhook[2] secret.Box mismatch")
	}

	hookCfg, err := cfg.BuildHookConfig()
	if err != nil {
		t.Fatalf("BuildHookConfig: %v", err)
	}
	if len(hookCfg.Webhooks) != 3 || hookCfg.Webhooks[1].Secret.IsValid() {
		t.Fatalf("unexpected hookCfg.Webhooks: len=%d", len(hookCfg.Webhooks))
	}
	hookCfg.Clock = sys.NewRealClock()
	disp, err := hook.NewDispatcher(hookCfg)
	if err != nil {
		t.Fatalf("hook.NewDispatcher: %v", err)
	}
	defer func() { _ = disp.Close() }()
	if !disp.IsValid() {
		t.Fatal("hook.Dispatcher should be valid")
	}
}

func TestV1Validation_FailClosedCases(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name      string
		yamlDoc   string
		env       fakeEnv
		noLeakStr string
	}{
		{
			name:    "invalid-ip-preference-yaml",
			yamlDoc: "network:\n  ip_preference: ipv5_only\n",
		},
		{
			name: "invalid-ip-preference-env",
			env:  fakeEnv{config.EnvIPPreference: "bogus"},
		},
		{
			name:      "non-loopback-http-doh-rejected-without-leak",
			yamlDoc:   "network:\n  doh_url: http://user:DoHSecret77@dns.example.com/dns-query?token=DoHTok88\n",
			noLeakStr: "DoHSecret77",
		},
		{
			name:    "ftp-doh-rejected",
			yamlDoc: "network:\n  doh_url: ftp://dns.example.com/dns-query\n",
		},
		{
			name:    "malformed-doh-missing-host",
			yamlDoc: "network:\n  doh_url: https:///dns-query\n",
		},
		{
			name:    "malformed-doh-bad-port",
			yamlDoc: "network:\n  doh_url: https://dns.example.com:70000/dns-query\n",
		},
		{
			name:    "bad-dns-server-scheme",
			yamlDoc: "network:\n  dns_servers:\n    - https://1.1.1.1\n",
		},
		{
			name:    "bad-dns-server-port",
			yamlDoc: "network:\n  dns_servers:\n    - 8.8.8.8:70000\n",
		},
		{
			name:    "unknown-field-in-network",
			yamlDoc: "network:\n  doh_server: https://1.1.1.1/dns-query\n",
		},
		{
			name:    "bt-listen-port-negative",
			yamlDoc: "bt:\n  listen_port: -1\n",
		},
		{
			name:    "bt-listen-port-above-max",
			yamlDoc: "bt:\n  listen_port: 65536\n",
		},
		{
			name:    "bt-peer-id-too-long",
			yamlDoc: "bt:\n  peer_id_prefix: \"-KK01234567890123456789-\"\n",
		},
		{
			name:    "bt-peer-id-whitespace",
			yamlDoc: "bt:\n  peer_id_prefix: \"   \"\n",
		},
		{
			name:    "bt-user-agent-whitespace",
			yamlDoc: "bt:\n  user_agent: \"   \"\n",
		},
		{
			name:    "hooks-shell-timeout-zero",
			yamlDoc: "hooks:\n  shell_timeout: 0s\n",
		},
		{
			name:    "hooks-shell-timeout-negative",
			yamlDoc: "hooks:\n  shell_timeout: -5s\n",
		},
		{
			name:    "hooks-script-whitespace",
			yamlDoc: "hooks:\n  on_download_complete: \"   \"\n",
		},
		{
			name:    "hooks-webhook-empty-url",
			yamlDoc: "hooks:\n  webhooks:\n    - url: \"\"\n",
		},
		{
			name:      "hooks-webhook-bad-scheme-redacted",
			yamlDoc:   "hooks:\n  webhooks:\n    - url: ftp://alice:HookPass99@hooks.example.com/cb?token=HookTok88\n",
			noLeakStr: "HookPass99",
		},
		{
			name:      "hooks-webhook-secret-crlf-no-leak",
			yamlDoc:   "hooks:\n  webhooks:\n    - url: https://hooks.example.com/cb\n      secret: \"HookSecretLeak42\\r\\nbad\"\n",
			noLeakStr: "HookSecretLeak42",
		},
		{
			name:    "hooks-webhook-unknown-event",
			yamlDoc: "hooks:\n  webhooks:\n    - url: https://hooks.example.com/cb\n      events:\n        - on-download-magic\n",
		},
		{
			name:    "hooks-webhook-negative-retries",
			yamlDoc: "hooks:\n  webhooks:\n    - url: https://hooks.example.com/cb\n      max_retries: -1\n",
		},
		{
			name:    "hooks-webhook-zero-timeout",
			yamlDoc: "hooks:\n  webhooks:\n    - url: https://hooks.example.com/cb\n      timeout: 0s\n",
		},
		{
			name:    "hooks-webhook-zero-retry-base-wait",
			yamlDoc: "hooks:\n  webhooks:\n    - url: https://hooks.example.com/cb\n      retry_base_wait: 0s\n",
		},
		{
			name:    "hooks-webhook-bad-header-colon",
			yamlDoc: "hooks:\n  webhooks:\n    - url: https://hooks.example.com/cb\n      headers:\n        \"X:Bad\": val\n",
		},
		{
			name:    "webui-dir-whitespace",
			yamlDoc: "webui:\n  dir: \"   \"\n",
		},
		{
			name: "invalid-webui-env-bool",
			env:  fakeEnv{config.EnvWebUI: "maybe"},
		},
		{
			name: "invalid-check-certificate-env-bool",
			env:  fakeEnv{config.EnvCheckCertificate: "notabool"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.LoadFromReader(strings.NewReader(tc.yamlDoc), tc.env)
			if err == nil {
				t.Fatalf("expected ErrInvalidConfig, got nil")
			}
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("error = %v, want ErrInvalidConfig", err)
			}
			if tc.noLeakStr != "" && strings.Contains(err.Error(), tc.noLeakStr) {
				t.Fatalf("error leaked secret %q: %v", tc.noLeakStr, err)
			}
		})
	}
}

func TestV1Validation_RuntimeDirectMutationsFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()
	cfg.Network.IPPreference = sys.IPPreferenceInvalid
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Validate(IPPreferenceInvalid) = %v, want ErrInvalidConfig", err)
	}
	if _, err := cfg.NewDNSResolver(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("NewDNSResolver(IPPreferenceInvalid) = %v, want ErrInvalidConfig", err)
	}

	for _, loopbackURL := range []string{
		"http://127.0.0.1:8053/dns-query",
		"http://localhost:8053/dns-query",
		"http://[::1]:8053/dns-query",
	} {
		c := config.DefaultConfig()
		c.Network.DoHURL = loopbackURL
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate(%q) = %v, want nil", loopbackURL, err)
		}
		r, err := c.NewDNSResolver()
		if err != nil {
			t.Fatalf("NewDNSResolver(%q) = %v, want nil", loopbackURL, err)
		}
		_ = r.Close()
	}

	for _, port := range []int{0, 65535} {
		c := config.DefaultConfig()
		c.BT.ListenPort = port
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate(bt.listen_port=%d) = %v, want nil", port, err)
		}
	}

	for _, kind := range []fsm.HookKind{
		fsm.HookStart, fsm.HookPause, fsm.HookStop,
		fsm.HookComplete, fsm.HookError, fsm.HookBtComplete,
	} {
		got, err := config.ParseHookKind(kind.String())
		if err != nil || got != kind {
			t.Fatalf("ParseHookKind(%q) = (%v, %v), want (%v, nil)", kind.String(), got, err, kind)
		}
		snake := strings.ReplaceAll(kind.String(), "-", "_")
		gotSnake, err := config.ParseHookKind(snake)
		if err != nil || gotSnake != kind {
			t.Fatalf("ParseHookKind(%q) = (%v, %v), want (%v, nil)", snake, gotSnake, err, kind)
		}
	}
	if _, err := config.ParseHookKind(""); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ParseHookKind(\"\") = %v, want ErrInvalidConfig", err)
	}
}

type instantSleepClock struct {
	base ports.Clock
}

func (c instantSleepClock) Now() time.Time                       { return c.base.Now() }
func (c instantSleepClock) Since(t time.Time) time.Duration      { return c.base.Since(t) }
func (c instantSleepClock) NewTimer(d time.Duration) ports.Timer { return c.base.NewTimer(d) }
func (c instantSleepClock) Sleep(ctx context.Context, _ time.Duration) error {
	return ctx.Err()
}

func TestV1Hooks_WebhookMaxRetriesZeroVsOmitted(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroAttempts atomic.Int32
	var defaultAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zero":
			zeroAttempts.Add(1)
		case "/default":
			defaultAttempts.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	yamlDoc := "hooks:\n  webhooks:\n" +
		"    - url: " + srv.URL + "/zero\n      max_retries: 0\n" +
		"    - url: " + srv.URL + "/default\n"

	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	if len(cfg.Hooks.Webhooks) != 2 {
		t.Fatalf("len(Webhooks) = %d, want 2", len(cfg.Hooks.Webhooks))
	}
	if v, ok := cfg.Hooks.Webhooks[0].MaxRetries.Get(); !ok || v != 0 {
		t.Fatalf("webhook[0].MaxRetries = (%d, %v), want Some(0)", v, ok)
	}
	if cfg.Hooks.Webhooks[1].MaxRetries.IsSome() {
		t.Fatalf("webhook[1].MaxRetries = %v, want None", cfg.Hooks.Webhooks[1].MaxRetries)
	}

	hookCfg, err := cfg.BuildHookConfig()
	if err != nil {
		t.Fatalf("BuildHookConfig: %v", err)
	}
	if hookCfg.Webhooks[0].RetryPolicy.IsDefault() || hookCfg.Webhooks[0].RetryPolicy.Retries() != 0 {
		t.Fatalf("hookCfg.Webhooks[0].RetryPolicy = (default=%v, retries=%d), want NoRetries",
			hookCfg.Webhooks[0].RetryPolicy.IsDefault(), hookCfg.Webhooks[0].RetryPolicy.Retries())
	}
	if !hookCfg.Webhooks[1].RetryPolicy.IsDefault() || hookCfg.Webhooks[1].RetryPolicy.Retries() != hook.DefaultWebhookMaxRetries {
		t.Fatalf("hookCfg.Webhooks[1].RetryPolicy = (default=%v, retries=%d), want DefaultRetries",
			hookCfg.Webhooks[1].RetryPolicy.IsDefault(), hookCfg.Webhooks[1].RetryPolicy.Retries())
	}

	hookCfg.Clock = instantSleepClock{base: sys.NewRealClock()}
	hookCfg.HTTPClient = srv.Client()
	disp, err := hook.NewDispatcher(hookCfg)
	if err != nil {
		t.Fatalf("hook.NewDispatcher: %v", err)
	}
	defer func() { _ = disp.Close() }()

	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	rel, err := pathalg.ParseLocalRootedDestFor("file.bin", osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	ev := ports.HookEvent{
		Hook:       fsm.HookComplete,
		TaskID:     task.TaskID(0x0123456789abcdef),
		Name:       "file.bin",
		TargetDir:  dir,
		Files:      []task.TaskFile{{Index: 0, RelPath: rel, Length: 16, CompletedLength: 16, Selected: true}},
		OccurredAt: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
	}
	if err := disp.Dispatch(context.Background(), ev); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if err := disp.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	if got := zeroAttempts.Load(); got != 1 {
		t.Fatalf("max_retries=0 attempts = %d, want 1 (0 retries)", got)
	}
	wantDefaultAttempts := int32(1 + config.DefaultWebhookMaxRetries)
	if got := defaultAttempts.Load(); got != wantDefaultAttempts {
		t.Fatalf("omitted max_retries attempts = %d, want %d (1 + DefaultWebhookMaxRetries)", got, wantDefaultAttempts)
	}
}
