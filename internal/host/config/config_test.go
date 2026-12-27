package config_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
	"go.yaml.in/yaml/v3"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
)

type fakeEnv map[string]string

func (f fakeEnv) LookupEnv(key string) (string, bool) {
	v, ok := f[key]
	return v, ok
}

func (f fakeEnv) Environ() []string {
	out := make([]string, 0, len(f))
	for k, v := range f {
		out = append(out, k+"="+v)
	}
	return out
}

func TestLoadFromReader_DefaultsAndEmptyYAML(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, raw := range []string{"", "   \n# comment only\n"} {
		cfg, err := config.LoadFromReader(strings.NewReader(raw), nil)
		if err != nil {
			t.Fatalf("LoadFromReader(%q): %v", raw, err)
		}
		assertDefaultConfigValues(t, cfg)
	}

	envCfg, err := config.LoadFromEnv(nil)
	if err != nil {
		t.Fatalf("LoadFromEnv(nil): %v", err)
	}
	assertDefaultConfigValues(t, envCfg)
}

func assertDefaultConfigValues(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.Server.ListenAddr != config.DefaultListenAddr || cfg.Server.ListenPort != config.DefaultListenPort {
		t.Errorf("server listen = %s:%d, want %s:%d", cfg.Server.ListenAddr, cfg.Server.ListenPort, config.DefaultListenAddr, config.DefaultListenPort)
	}
	if cfg.Server.CORSAllowOrigin != "*" || !cfg.Server.AllowOriginAll || cfg.Server.RPCSecret.IsValid() {
		t.Errorf("unexpected server defaults: %+v", cfg.Server)
	}
	if cfg.Storage.DBName != config.DefaultDBName || cfg.Storage.PartSuffix != config.DefaultPartSuffix ||
		cfg.Storage.DiskBufferBudget.Bytes() != config.DefaultDiskBufferBudget ||
		cfg.Storage.DiskBlockSize.Bytes() != config.DefaultDiskBlockSize ||
		cfg.Storage.DuplicatePolicy != "reject" || !cfg.Storage.AutoResume {
		t.Errorf("unexpected storage defaults: %+v", cfg.Storage)
	}
	if cfg.Log.Level != "info" || cfg.Log.Format != "text" || cfg.Log.MaxSize.Bytes() != config.DefaultLogMaxSize || cfg.Log.MaxBackups != 3 {
		t.Errorf("unexpected log defaults: %+v", cfg.Log)
	}
	if cfg.Proxy.Target.Kind != ports.ProxyKindDirect || !cfg.YAMLLayer.IsEmpty() || !cfg.EnvCLILayer.IsEmpty() {
		t.Errorf("unexpected proxy/layer defaults: proxy=%v", cfg.Proxy.Target)
	}
	if cfg.Network.IPPreference != config.DefaultIPPreference || len(cfg.Network.DNSServers) != 0 || cfg.Network.DoHURL != "" {
		t.Errorf("unexpected network defaults: %+v", cfg.Network)
	}
	if !cfg.BT.Enabled || cfg.BT.ListenPort != config.DefaultBTListenPort ||
		!cfg.BT.EnableDHT || !cfg.BT.EnablePEX || cfg.BT.EnableLPD || !cfg.BT.EnablePortForwarding ||
		cfg.BT.PeerIDPrefix != config.DefaultBTPeerIDPrefix || cfg.BT.UserAgent != config.DefaultBTUserAgent {
		t.Errorf("unexpected bt defaults: %+v", cfg.BT)
	}
	if cfg.Hooks.ShellTimeout.Std() != config.DefaultHookShellTimeout || cfg.Hooks.HasTargets() {
		t.Errorf("unexpected hooks defaults: %+v", cfg.Hooks)
	}
	if cfg.WebUI.Enabled != config.DefaultWebUIEnabled || cfg.WebUI.Dir != "" {
		t.Errorf("unexpected webui defaults: %+v", cfg.WebUI)
	}
}

func TestLoadFromReader_FullYAMLAndSecretLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = `
server:
  listen_addr: 0.0.0.0
  listen_port: 7800
  rpc_secret: my-rpc-token-123
  cors_allow_origin: "https://ariang.local"
  tls_cert: /etc/kakera/cert.pem
  tls_key: /etc/kakera/key.pem
storage:
  dir: /downloads
  temp_dir: /tmp/kakera
  state_dir: /var/lib/kakera
  db_name: state.db
  part_suffix: .kakerapart
  disk_buffer_budget: 128M
  disk_block_size: 1M
  duplicate_policy: skip
  auto_resume: false
log:
  level: DEBUG
  format: JSON
  file: /var/log/kakera.log
  max_size: 20M
  max_backups: 0
proxy:
  all_proxy: socks5h://proxyuser:proxypass999@127.0.0.1:1080
  no_proxy:
    - localhost
    - 10.0.0.0/8
    - .internal.lan
download:
  max_concurrent_downloads: 8
  max_connection_per_server: 32
  split: 32
  min_split_size: 4M
  max_download_limit: 10M
  max_overall_download_limit: 0
  max_upload_limit: 512K
  max_overall_upload_limit: 0
  user_agent: custom-agent/1.0
  timeout: 45s
  auto_file_renaming: false
  legacy_passthrough:
    enable-mmap: "false"
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	assertFullYAMLRuntimeValues(t, cfg)
}

func assertFullYAMLRuntimeValues(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.Server.ListenAddr != "0.0.0.0" || cfg.Server.ListenPort != 7800 ||
		cfg.Server.CORSAllowOrigin != "https://ariang.local" || cfg.Server.AllowOriginAll {
		t.Errorf("server = %+v", cfg.Server)
	}
	if !cfg.Server.RPCSecret.EqualString("my-rpc-token-123") {
		t.Fatal("RPCSecret secret.Box missing or mismatched")
	}
	if cfg.Storage.AutoResume || cfg.Storage.DiskBufferBudget.Bytes() != 128<<20 || cfg.Storage.DiskBlockSize.Bytes() != 1<<20 {
		t.Errorf("storage = %+v", cfg.Storage)
	}
	if cfg.Log.Level != "debug" || cfg.Log.Format != "json" || cfg.Log.MaxBackups != 0 {
		t.Errorf("log = %+v", cfg.Log)
	}
	if cfg.Proxy.Target.Kind != ports.ProxyKindSOCKS5 || cfg.Proxy.Target.Address != "127.0.0.1:1080" ||
		cfg.Proxy.Target.Username != "proxyuser" ||
		!cfg.Proxy.Target.Password.EqualString("proxypass999") {
		t.Fatalf("proxy target = %+v", cfg.Proxy.Target)
	}
	if cfg.YAMLLayer.AllProxy.IsSome() || cfg.EnvCLILayer.AllProxy.IsSome() {
		t.Fatal("proxy.all_proxy must never leak into OptionLayer")
	}
	if rate, ok := cfg.YAMLLayer.MaxOverallDownloadLimit.Get(); !ok || !rate.IsUnlimited() {
		t.Errorf("MaxOverallDownloadLimit = (%v, %v), want Some(0)", rate, ok)
	}
	if rate, ok := cfg.YAMLLayer.MaxUploadLimit.Get(); !ok || rate.BytesPerSec() != 512<<10 {
		t.Errorf("MaxUploadLimit = (%v, %v), want Some(512K)", rate, ok)
	}
	if rate, ok := cfg.YAMLLayer.MaxOverallUploadLimit.Get(); !ok || !rate.IsUnlimited() {
		t.Errorf("MaxOverallUploadLimit = (%v, %v), want Some(0)", rate, ok)
	}
	if ren, ok := cfg.YAMLLayer.AutoFileRenaming.Get(); !ok || ren {
		t.Errorf("AutoFileRenaming = (%v, %v), want Some(false)", ren, ok)
	}
}

func TestLoadFromReader_StrictValidationRejectsInvalidInputs(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name      string
		yamlDoc   string
		wantErr   error
		noLeakStr string
	}{
		{
			name:    "unknown-top-level-field",
			yamlDoc: "unknown_key: 123\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "unknown-nested-field",
			yamlDoc: "server:\n  listen_prot: 6800\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "multi-document-rejected",
			yamlDoc: "server:\n  listen_port: 6800\n---\nserver:\n  listen_port: 6801\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-port-negative",
			yamlDoc: "server:\n  listen_port: -1\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-port-above-max",
			yamlDoc: "server:\n  listen_port: 65536\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "tls-cert-without-key",
			yamlDoc: "server:\n  tls_cert: /etc/cert.pem\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "cors-conflict",
			yamlDoc: "server:\n  allow_origin_all: true\n  cors_allow_origin: https://example.com\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "block-larger-than-budget",
			yamlDoc: "storage:\n  disk_buffer_budget: 1M\n  disk_block_size: 2M\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-duplicate-policy",
			yamlDoc: "storage:\n  duplicate_policy: overwrite\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-part-suffix-no-dot-digit",
			yamlDoc: "storage:\n  part_suffix: \"1.part\"\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-part-suffix-no-dot-n",
			yamlDoc: "storage:\n  part_suffix: \"n.part\"\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-part-suffix-no-dot-tmp",
			yamlDoc: "storage:\n  part_suffix: \"tmp\"\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-part-suffix-windows-colon",
			yamlDoc: "storage:\n  part_suffix: \".bad:suffix\"\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-part-suffix-too-long-240b",
			yamlDoc: "storage:\n  part_suffix: \"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom) + "\"\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-log-level",
			yamlDoc: "log:\n  level: trace\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "task-only-option-in-global-yaml",
			yamlDoc: "download:\n  out: file.iso\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "credential-passthrough-rejected",
			yamlDoc: "download:\n  legacy_passthrough:\n    rpc-secret: leaked\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:      "download-all-proxy-with-password-rejected-without-leak",
			yamlDoc:   "download:\n  all_proxy: http://user:HiddenPW777@127.0.0.1:8080\n",
			wantErr:   config.ErrInvalidConfig,
			noLeakStr: "HiddenPW777",
		},
		{
			name:      "download-all-proxy-schemeless-credential-rejected-without-leak",
			yamlDoc:   "download:\n  all_proxy: alice:LeakedPassword999@127.0.0.1:8080\n",
			wantErr:   config.ErrInvalidConfig,
			noLeakStr: "LeakedPassword999",
		},
		{
			name:    "download-all-proxy-username-only-rejected",
			yamlDoc: "download:\n  all_proxy: http://alice@127.0.0.1:8080\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "download-all-proxy-unsupported-scheme-rejected",
			yamlDoc: "download:\n  all_proxy: ftp://127.0.0.1:21\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "download-all-proxy-invalid-port-rejected",
			yamlDoc: "download:\n  all_proxy: http://127.0.0.1:70000\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:      "bad-proxy-url-redacted",
			yamlDoc:   "proxy:\n  all_proxy: socks4://user:HiddenPW888@127.0.0.1:1080\n",
			wantErr:   config.ErrInvalidConfig,
			noLeakStr: "HiddenPW888",
		},
		{
			name:    "invalid-max-upload-limit",
			yamlDoc: "download:\n  max_upload_limit: -10K\n",
			wantErr: config.ErrInvalidConfig,
		},
		{
			name:    "invalid-max-overall-upload-limit",
			yamlDoc: "download:\n  max_overall_upload_limit: not-a-rate\n",
			wantErr: config.ErrInvalidConfig,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.LoadFromReader(strings.NewReader(tc.yamlDoc), nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.noLeakStr != "" && strings.Contains(err.Error(), tc.noLeakStr) {
				t.Fatalf("error leaked secret %q: %v", tc.noLeakStr, err)
			}
		})
	}

	t.Run("oversized-yaml-rejected", func(t *testing.T) {
		big := strings.Repeat(" ", config.MaxConfigFileBytes+16)
		_, err := config.LoadFromReader(strings.NewReader(big), nil)
		if !errors.Is(err, config.ErrConfigTooLarge) {
			t.Fatalf("oversized error = %v, want ErrConfigTooLarge", err)
		}
	})

	t.Run("nil-reader-rejected", func(t *testing.T) {
		if _, err := config.LoadFromReader(nil, nil); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("nil reader error = %v, want ErrInvalidConfig", err)
		}
	})
}

func TestLoadFromScopedFS(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	tmpDir := t.TempDir()
	dir, dest, err := osfs.SplitLocalFile(tmpDir + "/kakera.yaml")
	if err != nil {
		t.Fatalf("SplitLocalFile: %v", err)
	}
	const content = "server:\n  listen_port: 6811\n  rpc_secret: scoped-secret\nstorage:\n  dir: /srv/dl\n"
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, []byte(content), 0o600)
	}); err != nil {
		t.Fatalf("write config file via ScopedFS: %v", err)
	}

	env := fakeEnv{config.EnvLogLevel: "warn"}
	cfg, err := config.LoadFromScopedFS(sfs, dir, dest, env)
	if err != nil {
		t.Fatalf("LoadFromScopedFS: %v", err)
	}

	if cfg.Server.ListenPort != 6811 {
		t.Errorf("ListenPort = %d, want 6811", cfg.Server.ListenPort)
	}
	if !cfg.Server.RPCSecret.EqualString("scoped-secret") {
		t.Error("expected RPCSecret from ScopedFS config")
	}
	if cfg.Storage.Dir != "/srv/dl" || cfg.Log.Level != "warn" {
		t.Errorf("unexpected storage/log: %+v %+v", cfg.Storage, cfg.Log)
	}

	missingDest, err := pathalg.ParseLocalRootedDestFor("missing.yaml", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	if _, err := config.LoadFromScopedFS(sfs, dir, missingDest, nil); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("missing config file error = %v, want ErrNotFound", err)
	}
	if _, err := config.LoadFromScopedFS(nil, dir, dest, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil FS error = %v, want ErrInvalidConfig", err)
	}
}

func TestEnvOverlayAndPrecedence(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = `
server:
  listen_addr: 127.0.0.1
  listen_port: 6800
  rpc_secret: yaml-secret
storage:
  dir: /yaml/dir
  temp_dir: /yaml/tmp
proxy:
  all_proxy: http://yamluser:yamlpass@127.0.0.1:8080
download:
  max_concurrent_downloads: 4
  max_connection_per_server: 8
  split: 8
  min_split_size: 2M
  max_download_limit: 10M
  max_overall_download_limit: 20M
  max_upload_limit: 2M
  max_overall_upload_limit: 8M
  user_agent: yaml-ua
  check_certificate: true
`
	env := fakeEnv{
		config.EnvListenAddr:              "0.0.0.0",
		config.EnvListenPort:              "6900",
		config.EnvRPCSecret:               "env-secret",
		config.EnvDir:                     "/env/dir",
		config.EnvTempDir:                 "/env/tmp",
		config.EnvStateDir:                "/env/state",
		config.EnvLogLevel:                "error",
		config.EnvLogFormat:               "json",
		config.EnvLogFile:                 "/var/log/env.log",
		config.EnvAllProxy:                "socks5://envuser:envpass@127.0.0.1:1081",
		config.EnvNoProxy:                 "localhost, 127.0.0.1",
		config.EnvMaxConcurrentDownloads:  "12",
		config.EnvMaxConnectionPerServer:  "32",
		config.EnvSplit:                   "24",
		config.EnvMinSplitSize:            "4M",
		config.EnvMaxDownloadLimit:        "0",
		config.EnvMaxOverallDownloadLimit: "50M",
		config.EnvMaxUploadLimit:          "0",
		config.EnvMaxOverallUploadLimit:   "16M",
		config.EnvUserAgent:               "env-ua/2.0",
		config.EnvRetryWait:               "0s",
		config.EnvTimeout:                 "30s",
		config.EnvContinue:                "false",
		config.EnvCheckCertificate:        "false",
	}

	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), env)
	if err != nil {
		t.Fatalf("LoadFromReader with env: %v", err)
	}

	if cfg.Server.ListenAddr != "0.0.0.0" || cfg.Server.ListenPort != 6900 {
		t.Errorf("server = %s:%d", cfg.Server.ListenAddr, cfg.Server.ListenPort)
	}
	if !cfg.Server.RPCSecret.EqualString("env-secret") {
		t.Error("KAKERA_RPC_SECRET did not override YAML secret")
	}
	if cfg.Storage.Dir != "/env/dir" || cfg.Storage.TempDir != "/env/tmp" || cfg.Storage.StateDir != "/env/state" {
		t.Errorf("storage = %+v", cfg.Storage)
	}
	if cfg.Log.Level != "error" || cfg.Log.Format != "json" || cfg.Log.File != "/var/log/env.log" {
		t.Errorf("log = %+v", cfg.Log)
	}
	if cfg.Proxy.Target.Kind != ports.ProxyKindSOCKS5 || cfg.Proxy.Target.Address != "127.0.0.1:1081" ||
		!cfg.Proxy.Target.Password.EqualString("envpass") {
		t.Errorf("proxy = %+v", cfg.Proxy.Target)
	}
	if !slices.Equal(cfg.Proxy.NoProxy, []string{"localhost", "127.0.0.1"}) {
		t.Errorf("NoProxy = %v", cfg.Proxy.NoProxy)
	}

	effTask, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, cfg.EnvCLILayer, cfg.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	if !effTask.MaxDownloadLimit.IsUnlimited() {
		t.Errorf("Env MaxDownloadLimit=0 failed to override YAML 10M: got %v", effTask.MaxDownloadLimit)
	}
	if !effTask.MaxUploadLimit.IsUnlimited() {
		t.Errorf("Env MaxUploadLimit=0 failed to override YAML 2M: got %v", effTask.MaxUploadLimit)
	}
	if effTask.MaxConnectionPerServer != 32 || effTask.Split != 24 || effTask.MinSplitSize.Bytes() != 4<<20 {
		t.Errorf("effective task tuning = (%d, %d, %d)", effTask.MaxConnectionPerServer, effTask.Split, effTask.MinSplitSize.Bytes())
	}
	if effTask.UserAgent != "env-ua/2.0" || effTask.RetryWait.Std() != 0 || effTask.Timeout.Std() != 30*time.Second || effTask.Continue || effTask.CheckCertificate {
		t.Errorf("effective task misc = %+v", effTask)
	}
	if d, ok := effTask.Dir.Get(); !ok || d != "/env/dir" {
		t.Errorf("effective Dir = (%q, %v), want /env/dir", d, ok)
	}

	effGlobal, err := option.ResolveEffectiveGlobalOptions(option.OptionLayer{}, cfg.EnvCLILayer, cfg.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions: %v", err)
	}
	if effGlobal.MaxConcurrentDownloads != 12 || effGlobal.MaxOverallDownloadLimit.BytesPerSec() != 50<<20 ||
		effGlobal.MaxOverallUploadLimit.BytesPerSec() != 16<<20 {
		t.Errorf("effective global = %+v", effGlobal)
	}
}

func TestEnvOverlay_EmptyOverridesAndRedactedErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = "server:\n  rpc_secret: keep-secret\nproxy:\n  all_proxy: socks5://u:p@127.0.0.1:1080\n"
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvRPCSecret: "",
		config.EnvAllProxy:  "",
	})
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	if !cfg.Server.RPCSecret.EqualString("keep-secret") {
		t.Fatal("empty KAKERA_RPC_SECRET must not discard YAML RPC secret")
	}
	if cfg.Proxy.Target.Kind != ports.ProxyKindDirect || cfg.Proxy.Target.Password.IsValid() {
		t.Fatalf("empty KAKERA_ALL_PROXY should switch to direct, got %+v", cfg.Proxy.Target)
	}

	const envPW = "EnvBadProxyPass123"
	_, err = config.LoadFromEnv(fakeEnv{
		config.EnvAllProxy: "ftp://u:" + envPW + "@127.0.0.1:21",
	})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("invalid KAKERA_ALL_PROXY error = %v, want ErrInvalidConfig", err)
	}
	if strings.Contains(err.Error(), envPW) {
		t.Fatalf("KAKERA_ALL_PROXY error leaked password: %v", err)
	}

	for _, envKey := range []string{config.EnvMaxUploadLimit, config.EnvMaxOverallUploadLimit} {
		if _, err := config.LoadFromEnv(fakeEnv{envKey: "-5M"}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("invalid %s error = %v, want ErrInvalidConfig", envKey, err)
		}
	}
}

func TestOptionBijection_All29FirstClassKeysAndZeroSemantics(t *testing.T) {
	defer goleak.VerifyNone(t)

	allKeys := option.FirstClassKeys()
	if len(allKeys) != 29 {
		t.Fatalf("expected 29 first-class keys, got %d", len(allKeys))
	}

	t.Run("all-none-stays-none", func(t *testing.T) {
		var empty option.OptionLayer
		got := roundTripOptionLayerYAML(t, empty)
		if !got.IsEmpty() {
			t.Fatalf("expected empty layer after round-trip, got set keys: %v", got.SetKeys())
		}
	})

	t.Run("explicit-zeros-vs-none-never-collapse", testOptionBijectionExplicitZeros)
	t.Run("upload-limits-tristate-yaml-and-env", testUploadLimitsTriStateYAMLAndEnv)
	t.Run("all-29-keys-plus-passthrough-lossless", func(t *testing.T) {
		testOptionBijectionAll29Keys(t, allKeys)
	})
}

func testOptionBijectionExplicitZeros(t *testing.T) {
	zeroLayer := option.OptionLayer{
		MaxDownloadLimit:        algebraic.Some(option.UnlimitedByteRate()),
		MaxOverallDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
		MaxUploadLimit:          algebraic.Some(option.UnlimitedByteRate()),
		MaxOverallUploadLimit:   algebraic.Some(option.UnlimitedByteRate()),
		LowestSpeedLimit:        algebraic.Some(option.UnlimitedByteRate()),
		Header:                  algebraic.Some([]string{}),
		AllProxy:                algebraic.Some(""),
		UserAgent:               algebraic.Some(""),
		Referer:                 algebraic.Some(""),
		SeedRatio:               algebraic.Some(0.0),
		SeedTime:                algebraic.Some(algebraic.ZeroDuration()),
		MaxTries:                algebraic.Some(0),
		RetryWait:               algebraic.Some(algebraic.ZeroDuration()),
		AutoFileRenaming:        algebraic.Some(false),
		AllowOverwrite:          algebraic.Some(false),
		Continue:                algebraic.Some(false),
		CheckCertificate:        algebraic.Some(false),
		SequentialDownload:      algebraic.Some(false),
	}
	got := roundTripOptionLayerYAML(t, zeroLayer)
	if !slices.Equal(got.SetKeys(), zeroLayer.SetKeys()) {
		t.Fatalf("SetKeys mismatch:\ngot:  %v\nwant: %v", got.SetKeys(), zeroLayer.SetKeys())
	}
	assertOptionLayersEqual(t, got, zeroLayer)
}

func testUploadLimitsTriStateYAMLAndEnv(t *testing.T) {
	zeroRate := option.UnlimitedByteRate()
	capRate, err := option.ParseByteRate("256K")
	if err != nil {
		t.Fatalf("ParseByteRate(256K): %v", err)
	}

	if !(config.YAMLDownloadConfig{}).IsZero() {
		t.Fatal("empty YAMLDownloadConfig must report IsZero() == true")
	}
	if (config.YAMLDownloadConfig{MaxUploadLimit: &zeroRate}).IsZero() {
		t.Fatal("MaxUploadLimit=&0 must report IsZero() == false")
	}
	if (config.YAMLDownloadConfig{MaxOverallUploadLimit: &zeroRate}).IsZero() {
		t.Fatal("MaxOverallUploadLimit=&0 must report IsZero() == false")
	}

	rawZero := config.YAMLConfig{
		Download: config.YAMLDownloadConfig{
			MaxUploadLimit:        &zeroRate,
			MaxOverallUploadLimit: &capRate,
		},
	}
	encoded, err := yaml.Marshal(rawZero)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	cfg, err := config.LoadFromReader(bytes.NewReader(encoded), nil)
	if err != nil {
		t.Fatalf("LoadFromReader:\n%s\nerr: %v", string(encoded), err)
	}

	if r, ok := cfg.YAMLLayer.MaxUploadLimit.Get(); !ok || !r.IsUnlimited() {
		t.Fatalf("MaxUploadLimit = (%v, %v), want Some(0)", r, ok)
	}
	if r, ok := cfg.YAMLLayer.MaxOverallUploadLimit.Get(); !ok || r.BytesPerSec() != 256<<10 {
		t.Fatalf("MaxOverallUploadLimit = (%v, %v), want Some(256K)", r, ok)
	}

	cfgEnv, err := config.LoadFromReader(
		strings.NewReader("download:\n  max_overall_upload_limit: 4M\n"),
		fakeEnv{
			config.EnvMaxUploadLimit:        "128K",
			config.EnvMaxOverallUploadLimit: "0",
		},
	)
	if err != nil {
		t.Fatalf("LoadFromReader(env override): %v", err)
	}

	if cfgEnv.YAMLLayer.MaxUploadLimit.IsSome() {
		t.Fatalf("unset YAML MaxUploadLimit must stay None, got %v", cfgEnv.YAMLLayer.MaxUploadLimit)
	}
	effTask, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, cfgEnv.EnvCLILayer, cfgEnv.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	if effTask.MaxUploadLimit.BytesPerSec() != 128<<10 {
		t.Fatalf("effective MaxUploadLimit = %v, want 128K", effTask.MaxUploadLimit)
	}
	effGlobal, err := option.ResolveEffectiveGlobalOptions(option.OptionLayer{}, cfgEnv.EnvCLILayer, cfgEnv.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions: %v", err)
	}
	if !effGlobal.MaxOverallUploadLimit.IsUnlimited() {
		t.Fatalf("Env MaxOverallUploadLimit=0 failed to override YAML 4M: got %v", effGlobal.MaxOverallUploadLimit)
	}
}

func testOptionBijectionAll29Keys(t *testing.T, allKeys []string) {
	minSplit, err := option.ParseByteSize("4M")
	if err != nil {
		t.Fatalf("ParseByteSize: %v", err)
	}
	dlRate, err := option.ParseByteRate("25M")
	if err != nil {
		t.Fatalf("ParseByteRate(25M): %v", err)
	}
	overallRate, err := option.ParseByteRate("100M")
	if err != nil {
		t.Fatalf("ParseByteRate(100M): %v", err)
	}
	ulRate, err := option.ParseByteRate("5M")
	if err != nil {
		t.Fatalf("ParseByteRate(5M): %v", err)
	}
	overallULRate, err := option.ParseByteRate("20M")
	if err != nil {
		t.Fatalf("ParseByteRate(20M): %v", err)
	}
	lowestRate, err := option.ParseByteRate("64K")
	if err != nil {
		t.Fatalf("ParseByteRate(64K): %v", err)
	}
	csum, err := option.ParseChecksum("sha-256=" + strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	sel, err := option.ParseFileSelection("1-3,7,9-10")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}

	full := option.OptionLayer{
		Dir:                     algebraic.Some("/data/downloads"),
		Out:                     algebraic.Some("ubuntu.iso"),
		TempDir:                 algebraic.Some("/data/tmp"),
		MaxConnectionPerServer:  algebraic.Some(32),
		Split:                   algebraic.Some(16),
		MinSplitSize:            algebraic.Some(minSplit),
		MaxDownloadLimit:        algebraic.Some(dlRate),
		MaxOverallDownloadLimit: algebraic.Some(overallRate),
		MaxUploadLimit:          algebraic.Some(ulRate),
		MaxOverallUploadLimit:   algebraic.Some(overallULRate),
		MaxConcurrentDownloads:  algebraic.Some(7),
		Header:                  algebraic.Some([]string{"X-Test: one", "Accept-Language: en-US"}),
		AllProxy:                algebraic.Some("http://127.0.0.1:7890"),
		UserAgent:               algebraic.Some("Kakera-bijection/1.0"),
		Referer:                 algebraic.Some("https://example.org/releases"),
		Checksum:                algebraic.Some(csum),
		SelectFile:              algebraic.Some(sel),
		SeedRatio:               algebraic.Some(2.5),
		SeedTime:                algebraic.Some(algebraic.FromStdDuration(90 * time.Minute)),
		MaxTries:                algebraic.Some(9),
		RetryWait:               algebraic.Some(algebraic.FromStdDuration(15 * time.Second)),
		Timeout:                 algebraic.Some(algebraic.FromStdDuration(120 * time.Second)),
		ConnectTimeout:          algebraic.Some(algebraic.FromStdDuration(20 * time.Second)),
		LowestSpeedLimit:        algebraic.Some(lowestRate),
		AutoFileRenaming:        algebraic.Some(true),
		AllowOverwrite:          algebraic.Some(true),
		Continue:                algebraic.Some(true),
		CheckCertificate:        algebraic.Some(true),
		SequentialDownload:      algebraic.Some(true),
		LegacyPassthrough: map[string]string{
			"enable-mmap":     "false",
			"file-allocation": "falloc",
		},
	}
	if !slices.Equal(full.SetKeys(), allKeys) {
		t.Fatalf("full fixture must set every key in FirstClassKeys():\ngot:  %v\nwant: %v", full.SetKeys(), allKeys)
	}

	got := roundTripOptionLayerYAML(t, full)
	if !slices.Equal(got.SetKeys(), allKeys) {
		t.Fatalf("round-tripped SetKeys mismatch:\ngot:  %v\nwant: %v", got.SetKeys(), allKeys)
	}
	assertOptionLayersEqual(t, got, full)
}

func TestYAMLConfig_MarshalAndReloadPreservesZeroDurations(t *testing.T) {
	defer goleak.VerifyNone(t)

	zero := algebraic.ZeroDuration()
	raw := config.YAMLConfig{
		Download: config.YAMLDownloadConfig{
			SeedTime:  &zero,
			RetryWait: &zero,
		},
	}
	if raw.Download.IsZero() {
		t.Fatal("Download with explicit zero durations must report IsZero() == false")
	}
	encoded, err := yaml.Marshal(raw)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	cfg, err := config.LoadFromReader(bytes.NewReader(encoded), nil)
	if err != nil {
		t.Fatalf("LoadFromReader:\n%s\nerr: %v", string(encoded), err)
	}

	if d, ok := cfg.YAMLLayer.SeedTime.Get(); !ok || d.Std() != 0 {
		t.Errorf("SeedTime = (%v, %v), want Some(0s)", d, ok)
	}
	if d, ok := cfg.YAMLLayer.RetryWait.Get(); !ok || d.Std() != 0 {
		t.Errorf("RetryWait = (%v, %v), want Some(0s)", d, ok)
	}
}

func TestProxyPrecedence_EnvAndProxySectionOverrideYAMLDownloadProxy(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("env-all-proxy-overrides-yaml-download-all-proxy-and-preserves-rpc", testEnvProxyOverridesYAMLDownloadProxy)
	t.Run("env-empty-all-proxy-disables-yaml-download-all-proxy", testEnvEmptyProxyDisablesYAMLDownloadProxy)
	t.Run("yaml-proxy-section-and-no-proxy-override-download-all-proxy", testYAMLProxySectionOverridesDownloadProxy)
	t.Run("env-no-proxy-promotes-yaml-download-all-proxy", testEnvNoProxyPromotesYAMLDownloadProxy)
}

func testEnvProxyOverridesYAMLDownloadProxy(t *testing.T) {
	const yamlDoc = "download:\n  all_proxy: http://yaml-dl-proxy:8080\n"
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvAllProxy: "socks5://envuser:envpass@127.0.0.1:1081",
		config.EnvNoProxy:  "localhost, .internal.lan",
	})
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	eff, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, cfg.EnvCLILayer, cfg.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	if eff.AllProxy.OrElse("") != "" {
		t.Fatalf("effective AllProxy = %q, want empty so requests route through ProxyRouter", eff.AllProxy.OrElse(""))
	}

	router, err := cfg.NewProxyRouter()
	if err != nil {
		t.Fatalf("NewProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	directTarget, err := router.Route(context.Background(), "https://localhost/file.bin")
	if err != nil || directTarget.Kind != ports.ProxyKindDirect {
		t.Fatalf("Route(localhost) = (%+v, %v), want direct", directTarget, err)
	}
	proxiedTarget, err := router.Route(context.Background(), "https://example.org/file.bin")
	if err != nil || proxiedTarget.Kind != ports.ProxyKindSOCKS5 || proxiedTarget.Address != "127.0.0.1:1081" {
		t.Fatalf("Route(example.org) = (%+v, %v), want socks5://127.0.0.1:1081", proxiedTarget, err)
	}

	taskLayer := option.OptionLayer{AllProxy: algebraic.Some("http://task-proxy:3128")}
	effTask, err := option.ResolveEffectiveOptions(taskLayer, option.OptionLayer{}, option.OptionLayer{}, cfg.EnvCLILayer, cfg.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(task): %v", err)
	}
	if effTask.AllProxy.OrElse("") != "http://task-proxy:3128" {
		t.Fatalf("task AllProxy override = %q, want http://task-proxy:3128", effTask.AllProxy.OrElse(""))
	}
}

func testEnvEmptyProxyDisablesYAMLDownloadProxy(t *testing.T) {
	const yamlDoc = "download:\n  all_proxy: http://yaml-dl-proxy:8080\n"
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvAllProxy: "",
	})
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	if cfg.Proxy.Target.Kind != ports.ProxyKindDirect {
		t.Fatalf("Proxy.Target.Kind = %v, want direct", cfg.Proxy.Target.Kind)
	}
	eff, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, cfg.EnvCLILayer, cfg.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	if eff.AllProxy.OrElse("") != "" {
		t.Fatalf("effective AllProxy = %q, want empty", eff.AllProxy.OrElse(""))
	}
}

func testYAMLProxySectionOverridesDownloadProxy(t *testing.T) {
	const yamlBoth = "proxy:\n  all_proxy: socks5://u:p@127.0.0.1:1080\n  no_proxy:\n    - localhost\ndownload:\n  all_proxy: http://yaml-dl-proxy:8080\n"
	cfg, err := config.LoadFromReader(strings.NewReader(yamlBoth), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(both): %v", err)
	}

	if cfg.YAMLLayer.AllProxy.IsSome() {
		t.Fatalf("YAMLLayer.AllProxy must be cleared when proxy.all_proxy is set, got %v", cfg.YAMLLayer.AllProxy)
	}
	if cfg.Proxy.Target.Kind != ports.ProxyKindSOCKS5 || cfg.Proxy.Target.Address != "127.0.0.1:1080" {
		t.Fatalf("Proxy.Target = %+v, want socks5://127.0.0.1:1080", cfg.Proxy.Target)
	}

	const yamlNoProxyOnly = "proxy:\n  no_proxy:\n    - localhost\ndownload:\n  all_proxy: http://yaml-dl-proxy:8080\n"
	cfg2, err := config.LoadFromReader(strings.NewReader(yamlNoProxyOnly), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(no_proxy): %v", err)
	}

	if cfg2.YAMLLayer.AllProxy.IsSome() {
		t.Fatalf("YAMLLayer.AllProxy must be promoted when proxy.no_proxy is set")
	}
	if cfg2.Proxy.Target.Kind != ports.ProxyKindHTTP || cfg2.Proxy.Target.Address != "yaml-dl-proxy:8080" {
		t.Fatalf("promoted Proxy.Target = %+v, want http://yaml-dl-proxy:8080", cfg2.Proxy.Target)
	}
}

func testEnvNoProxyPromotesYAMLDownloadProxy(t *testing.T) {
	const yamlDoc = "download:\n  all_proxy: http://yaml-dl-proxy:8080\n"
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvNoProxy: "localhost,10.0.0.0/8",
	})
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	eff, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, cfg.EnvCLILayer, cfg.YAMLLayer)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	if eff.AllProxy.OrElse("") != "" {
		t.Fatalf("effective AllProxy = %q, want empty so KAKERA_NO_PROXY is honored", eff.AllProxy.OrElse(""))
	}
	if cfg.Proxy.Target.Kind != ports.ProxyKindHTTP || cfg.Proxy.Target.Address != "yaml-dl-proxy:8080" {
		t.Fatalf("promoted Proxy.Target = %+v, want http://yaml-dl-proxy:8080", cfg.Proxy.Target)
	}
}

func TestConfig_ValidateAndSecretOwnershipTransfer(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilCfg *config.Config
	if err := nilCfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil.Validate() = %v, want ErrInvalidConfig", err)
	}

	cfg, err := config.LoadFromReader(strings.NewReader("server:\n  rpc_secret: init-secret\nproxy:\n  all_proxy: socks5://u:proxypw@127.0.0.1:1080\n"), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	cfg.Server.ListenPort = 7070
	cfg.Server.RPCSecret = secret.New("cli-override-secret")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate after valid CLI overlay: %v", err)
	}
	if !cfg.Server.RPCSecret.EqualString("cli-override-secret") {
		t.Fatal("overlaid RPCSecret mismatch")
	}

	router, err := cfg.NewProxyRouter()
	if err != nil {
		t.Fatalf("NewProxyRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	routed, err := router.Route(context.Background(), "https://example.org/file")
	if err != nil || !routed.Password.EqualString("proxypw") {
		t.Fatalf("router secret.Box mismatch: (%+v, %v)", routed, err)
	}

	ephemeralCfg, err := config.LoadFromReader(strings.NewReader("server:\n  listen_port: 0\n"), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(listen_port=0): %v", err)
	}
	if ephemeralCfg.Server.ListenPort != 0 {
		t.Fatalf("ephemeral ListenPort = %d, want 0", ephemeralCfg.Server.ListenPort)
	}

	badCfg := config.DefaultConfig()
	badCfg.Server.ListenPort = 0
	if err := badCfg.Validate(); err != nil {
		t.Fatalf("Validate(port=0) = %v, want nil", err)
	}
	badCfg.Server.ListenPort = -1
	if err := badCfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Validate(port=-1) = %v, want ErrInvalidConfig", err)
	}
	badCfg.Server.ListenPort = 6800
	badCfg.EnvCLILayer.AllProxy = algebraic.Some("alice:pw@127.0.0.1:8080")
	if err := badCfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Validate(env cred proxy) = %v, want ErrInvalidConfig", err)
	}
}

func roundTripOptionLayerYAML(t *testing.T, in option.OptionLayer) option.OptionLayer {
	t.Helper()
	yamlDownload, err := config.OptionLayerToYAML(in)
	if err != nil {
		t.Fatalf("OptionLayerToYAML: %v", err)
	}
	encoded, err := yaml.Marshal(yamlDownload)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	var decoded config.YAMLDownloadConfig
	dec := yaml.NewDecoder(bytes.NewReader(encoded))
	dec.KnownFields(true)
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("strict yaml.Decode:\n%s\nerr: %v", string(encoded), err)
	}
	out, err := config.YAMLToOptionLayer(decoded)
	if err != nil {
		t.Fatalf("YAMLToOptionLayer: %v", err)
	}
	return out
}

func assertOptionLayersEqual(t *testing.T, got, want option.OptionLayer) {
	t.Helper()
	assertOptComparableEqual(t, "Dir", got.Dir, want.Dir)
	assertOptComparableEqual(t, "Out", got.Out, want.Out)
	assertOptComparableEqual(t, "TempDir", got.TempDir, want.TempDir)
	assertOptComparableEqual(t, "MaxConnectionPerServer", got.MaxConnectionPerServer, want.MaxConnectionPerServer)
	assertOptComparableEqual(t, "Split", got.Split, want.Split)
	assertOptCustomEqual(t, "MinSplitSize", got.MinSplitSize, want.MinSplitSize, option.ByteSize.Equal)
	assertOptCustomEqual(t, "MaxDownloadLimit", got.MaxDownloadLimit, want.MaxDownloadLimit, option.ByteRate.Equal)
	assertOptCustomEqual(t, "MaxOverallDownloadLimit", got.MaxOverallDownloadLimit, want.MaxOverallDownloadLimit, option.ByteRate.Equal)
	assertOptCustomEqual(t, "MaxUploadLimit", got.MaxUploadLimit, want.MaxUploadLimit, option.ByteRate.Equal)
	assertOptCustomEqual(t, "MaxOverallUploadLimit", got.MaxOverallUploadLimit, want.MaxOverallUploadLimit, option.ByteRate.Equal)
	assertOptComparableEqual(t, "MaxConcurrentDownloads", got.MaxConcurrentDownloads, want.MaxConcurrentDownloads)
	assertOptCustomEqual(t, "Header", got.Header, want.Header, slices.Equal[[]string])
	assertOptComparableEqual(t, "AllProxy", got.AllProxy, want.AllProxy)
	assertOptComparableEqual(t, "UserAgent", got.UserAgent, want.UserAgent)
	assertOptComparableEqual(t, "Referer", got.Referer, want.Referer)
	assertOptCustomEqual(t, "Checksum", got.Checksum, want.Checksum, option.Checksum.Equal)
	assertOptCustomEqual(t, "SelectFile", got.SelectFile, want.SelectFile, option.FileSelection.Equal)
	assertOptComparableEqual(t, "SeedRatio", got.SeedRatio, want.SeedRatio)
	assertOptCustomEqual(t, "SeedTime", got.SeedTime, want.SeedTime, algebraic.Duration.Equal)
	assertOptComparableEqual(t, "MaxTries", got.MaxTries, want.MaxTries)
	assertOptCustomEqual(t, "RetryWait", got.RetryWait, want.RetryWait, algebraic.Duration.Equal)
	assertOptCustomEqual(t, "Timeout", got.Timeout, want.Timeout, algebraic.Duration.Equal)
	assertOptCustomEqual(t, "ConnectTimeout", got.ConnectTimeout, want.ConnectTimeout, algebraic.Duration.Equal)
	assertOptCustomEqual(t, "LowestSpeedLimit", got.LowestSpeedLimit, want.LowestSpeedLimit, option.ByteRate.Equal)
	assertOptComparableEqual(t, "AutoFileRenaming", got.AutoFileRenaming, want.AutoFileRenaming)
	assertOptComparableEqual(t, "AllowOverwrite", got.AllowOverwrite, want.AllowOverwrite)
	assertOptComparableEqual(t, "Continue", got.Continue, want.Continue)
	assertOptComparableEqual(t, "CheckCertificate", got.CheckCertificate, want.CheckCertificate)
	assertOptComparableEqual(t, "SequentialDownload", got.SequentialDownload, want.SequentialDownload)
	if !maps.Equal(got.LegacyPassthrough, want.LegacyPassthrough) {
		t.Errorf("LegacyPassthrough = %v, want %v", got.LegacyPassthrough, want.LegacyPassthrough)
	}
}

func assertOptComparableEqual[T comparable](t *testing.T, name string, got, want algebraic.Option[T]) {
	t.Helper()
	if !algebraic.EqualOption(got, want) {
		gv, gok := got.Get()
		wv, wok := want.Get()
		t.Errorf("%s = (%v, %v), want (%v, %v)", name, gv, gok, wv, wok)
	}
}

func assertOptCustomEqual[T any](t *testing.T, name string, got, want algebraic.Option[T], eq func(T, T) bool) {
	t.Helper()
	gv, gok := got.Get()
	wv, wok := want.Get()
	if gok != wok || (gok && !eq(gv, wv)) {
		t.Errorf("%s = (%v, %v), want (%v, %v)", name, gv, gok, wv, wok)
	}
}

func TestStorageMaintenanceEnvAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	goodEnv := fakeEnv{
		config.EnvHistoryMaxItems:        "250",
		config.EnvHistoryMaxAgeDays:      "14",
		config.EnvHistoryCleanupScope:    "ALL_STOPPED",
		config.EnvHistoryCleanupInterval: "2h",
		config.EnvDiskSpaceMinFree:       "512M",
		config.EnvDiskSpaceCheckInterval: "45s",
	}
	cfg, err := config.LoadFromEnv(goodEnv)
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.Storage.HistoryMaxItems != 250 ||
		cfg.Storage.HistoryMaxAgeDays != 14 ||
		cfg.Storage.HistoryCleanupScope != "all_stopped" ||
		cfg.Storage.HistoryCleanupInterval.Std() != 2*time.Hour ||
		cfg.Storage.DiskSpaceMinFree.Bytes() != 512<<20 ||
		cfg.Storage.DiskSpaceCheckInterval.Std() != 45*time.Second {
		t.Fatalf("unexpected Storage config from env: %+v", cfg.Storage)
	}

	layer, dl, err := config.ParseEnvToSparse(goodEnv)
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	resolved, err := config.ResolveLayers(config.LayerStack{Env: layer, EnvDownload: dl})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}
	if resolved.Config.Storage != cfg.Storage {
		t.Fatalf("sparse env mismatch: got %+v, want %+v", resolved.Config.Storage, cfg.Storage)
	}

	badEnvs := []fakeEnv{
		{config.EnvHistoryMaxItems: "abc"},
		{config.EnvHistoryMaxItems: "10\n"},
		{config.EnvHistoryMaxAgeDays: "xyz"},
		{config.EnvHistoryMaxAgeDays: "7\r"},
		{config.EnvHistoryCleanupInterval: "not-a-dur"},
		{config.EnvDiskSpaceMinFree: "-1M"},
		{config.EnvDiskSpaceCheckInterval: "bad"},
	}
	for i, env := range badEnvs {
		if _, err := config.LoadFromEnv(env); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("LoadFromEnv bad[%d] (%v) err = %v, want ErrInvalidConfig", i, env, err)
		}
		if _, _, err := config.ParseEnvToSparse(env); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ParseEnvToSparse bad[%d] (%v) err = %v, want ErrInvalidConfig", i, env, err)
		}
	}

	badYAMLs := []string{
		"storage:\n  history_max_items: -1\n",
		"storage:\n  history_max_age_days: -1\n",
		"storage:\n  history_cleanup_scope: invalid\n",
		"storage:\n  history_cleanup_interval: 500ms\n",
		"storage:\n  disk_space_min_free: -5M\n",
		"storage:\n  disk_space_check_interval: 500ms\n",
	}
	for i, doc := range badYAMLs {
		if _, err := config.LoadFromReader(strings.NewReader(doc), nil); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("LoadFromReader bad[%d] (%q) err = %v, want ErrInvalidConfig", i, doc, err)
		}
	}
}
