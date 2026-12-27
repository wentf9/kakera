package config_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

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
	if cfg.Server.CORSAllowOrigin != "*" || cfg.Server.Secret.IsValid() {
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
	if cfg.Proxy.Target.Kind != ports.ProxyKindDirect || !cfg.Download.Equal(option.DefaultGlobalOptions()) {
		t.Errorf("unexpected proxy/download defaults: proxy=%v", cfg.Proxy.Target)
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
  secret: my-api-token-123
  cors_allow_origin: "https://ui.local"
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
		cfg.Server.CORSAllowOrigin != "https://ui.local" {
		t.Errorf("server = %+v", cfg.Server)
	}
	if !cfg.Server.Secret.EqualString("my-api-token-123") {
		t.Fatal("Server.Secret secret.Box missing or mismatched")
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
	if !cfg.Download.MaxOverallDownloadLimit.IsUnlimited() {
		t.Errorf("MaxOverallDownloadLimit = %v, want 0", cfg.Download.MaxOverallDownloadLimit)
	}
	if cfg.Download.MaxUploadLimit.BytesPerSec() != 512<<10 {
		t.Errorf("MaxUploadLimit = %v, want 512K", cfg.Download.MaxUploadLimit)
	}
	if !cfg.Download.MaxOverallUploadLimit.IsUnlimited() {
		t.Errorf("MaxOverallUploadLimit = %v, want 0", cfg.Download.MaxOverallUploadLimit)
	}
	if cfg.Download.AutoFileRenaming {
		t.Errorf("AutoFileRenaming = true, want false")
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
		{"unknown-top-level-field", "unknown_key: 123\n", config.ErrInvalidConfig, ""},
		{"unknown-nested-field", "server:\n  listen_prot: 6800\n", config.ErrInvalidConfig, ""},
		{"removed-rpc-secret", "server:\n  rpc_secret: tok\n", config.ErrInvalidConfig, ""},
		{"removed-allow-origin-all", "server:\n  allow_origin_all: true\n", config.ErrInvalidConfig, ""},
		{"multi-document-rejected", "server:\n  listen_port: 6800\n---\nserver:\n  listen_port: 6801\n", config.ErrInvalidConfig, ""},
		{"invalid-port-negative", "server:\n  listen_port: -1\n", config.ErrInvalidConfig, ""},
		{"invalid-port-above-max", "server:\n  listen_port: 65536\n", config.ErrInvalidConfig, ""},
		{"tls-cert-without-key", "server:\n  tls_cert: /etc/cert.pem\n", config.ErrInvalidConfig, ""},
		{"block-larger-than-budget", "storage:\n  disk_buffer_budget: 1M\n  disk_block_size: 2M\n", config.ErrInvalidConfig, ""},
		{"invalid-duplicate-policy", "storage:\n  duplicate_policy: overwrite\n", config.ErrInvalidConfig, ""},
		{"invalid-part-suffix-no-dot-digit", "storage:\n  part_suffix: \"1.part\"\n", config.ErrInvalidConfig, ""},
		{"invalid-part-suffix-no-dot-n", "storage:\n  part_suffix: \"n.part\"\n", config.ErrInvalidConfig, ""},
		{"invalid-part-suffix-no-dot-tmp", "storage:\n  part_suffix: \"tmp\"\n", config.ErrInvalidConfig, ""},
		{"invalid-part-suffix-windows-colon", "storage:\n  part_suffix: \".bad:suffix\"\n", config.ErrInvalidConfig, ""},
		{"invalid-part-suffix-too-long-240b", "storage:\n  part_suffix: \"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom) + "\"\n", config.ErrInvalidConfig, ""},
		{"invalid-log-level", "log:\n  level: trace\n", config.ErrInvalidConfig, ""},
		{"task-only-option-in-global-yaml", "download:\n  out: file.iso\n", config.ErrInvalidConfig, ""},
		{"removed-download-dir", "download:\n  dir: /tmp\n", config.ErrInvalidConfig, ""},
		{"removed-download-all-proxy", "download:\n  all_proxy: http://127.0.0.1:8080\n", config.ErrInvalidConfig, ""},
		{"removed-legacy-passthrough", "download:\n  legacy_passthrough:\n    enable-mmap: \"false\"\n", config.ErrInvalidConfig, ""},
		{"bad-proxy-url-redacted", "proxy:\n  all_proxy: socks4://user:HiddenPW888@127.0.0.1:1080\n", config.ErrInvalidConfig, "HiddenPW888"},
		{"invalid-max-upload-limit", "download:\n  max_upload_limit: -10K\n", config.ErrInvalidConfig, ""},
		{"invalid-max-overall-upload-limit", "download:\n  max_overall_upload_limit: not-a-rate\n", config.ErrInvalidConfig, ""},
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
	const content = "server:\n  listen_port: 6811\n  secret: scoped-secret\nstorage:\n  dir: /srv/dl\n"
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
	if !cfg.Server.Secret.EqualString("scoped-secret") {
		t.Error("expected Server.Secret from ScopedFS config")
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
  secret: yaml-secret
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
		config.EnvSecret:                  "env-secret",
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
	if !cfg.Server.Secret.EqualString("env-secret") {
		t.Error("KAKERA_SECRET did not override YAML secret")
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

	effTask, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, cfg.GlobalOptions())
	if err != nil {
		t.Fatalf("option.Resolve: %v", err)
	}
	if !effTask.MaxDownloadLimit.IsUnlimited() || !effTask.MaxUploadLimit.IsUnlimited() {
		t.Errorf("Env rate=0 failed to override YAML: dl=%v ul=%v", effTask.MaxDownloadLimit, effTask.MaxUploadLimit)
	}
	if effTask.MaxConnectionPerServer != 32 || effTask.Split != 24 || effTask.MinSplitSize.Bytes() != 4<<20 {
		t.Errorf("effective task tuning = (%d, %d, %d)", effTask.MaxConnectionPerServer, effTask.Split, effTask.MinSplitSize.Bytes())
	}
	if effTask.UserAgent != "env-ua/2.0" || effTask.RetryWait.Std() != 0 || effTask.Timeout.Std() != 30*time.Second || effTask.Continue || effTask.CheckCertificate {
		t.Errorf("effective task misc = %+v", effTask)
	}
	if cfg.Download.MaxConcurrentDownloads != 12 || cfg.Download.MaxOverallDownloadLimit.BytesPerSec() != 50<<20 ||
		cfg.Download.MaxOverallUploadLimit.BytesPerSec() != 16<<20 {
		t.Errorf("global download = %+v", cfg.Download)
	}
}

func TestEnvOverlay_EmptyOverridesAndRedactedErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = "server:\n  secret: keep-secret\nproxy:\n  all_proxy: socks5://u:p@127.0.0.1:1080\n"
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), fakeEnv{
		config.EnvSecret:   "",
		config.EnvAllProxy: "",
	})
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	if !cfg.Server.Secret.EqualString("keep-secret") {
		t.Fatal("empty KAKERA_SECRET must not discard YAML secret")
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

func TestConfig_ValidateAndSecretOwnershipTransfer(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilCfg *config.Config
	if err := nilCfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil.Validate() = %v, want ErrInvalidConfig", err)
	}

	cfg, err := config.LoadFromReader(strings.NewReader("server:\n  secret: init-secret\nproxy:\n  all_proxy: socks5://u:proxypw@127.0.0.1:1080\n"), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	cfg.Server.ListenPort = 7070
	cfg.Server.Secret = secret.New("cli-override-secret")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate after valid CLI overlay: %v", err)
	}
	if !cfg.Server.Secret.EqualString("cli-override-secret") {
		t.Fatal("overlaid Secret mismatch")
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
	badCfg.Download.Split = 0
	if err := badCfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Validate(download.split=0) = %v, want ErrInvalidConfig", err)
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

	layer, err := config.ParseEnvToSparse(goodEnv)
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	resolved, err := config.ResolveLayers(config.LayerStack{Env: layer})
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
		if _, err := config.ParseEnvToSparse(env); !errors.Is(err, config.ErrInvalidConfig) {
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
