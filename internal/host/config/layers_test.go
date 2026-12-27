package config_test

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
)

const full86FieldYAML = `
server:
  listen_addr: "0.0.0.0"
  listen_port: 6900
  rpc_secret: "yaml-secret"
  cors_allow_origin: "*"
  allow_origin_all: true
  tls_cert: "/etc/cert.pem"
  tls_key: "/etc/key.pem"
storage:
  dir: "/data/dl"
  temp_dir: "/data/tmp"
  state_dir: "/data/state"
  db_name: "custom.db"
  part_suffix: ".tmp"
  disk_buffer_budget: "128M"
  disk_block_size: "1M"
  duplicate_policy: "skip"
  auto_resume: false
  history_max_items: 50
  history_max_age_days: 14
  history_cleanup_scope: "all_stopped"
  history_cleanup_interval: "2h"
  disk_space_min_free: "1G"
  disk_space_check_interval: "45s"
log:
  level: "debug"
  format: "json"
  file: "/var/log/kakera.log"
  max_size: "10M"
  max_backups: 5
proxy:
  all_proxy: "http://u:p@127.0.0.1:8080"
  no_proxy: ["localhost", ".lan"]
  rules:
    - kind: "domain_suffix"
      pattern: ".example.com"
      action: "proxy"
      proxy_url: "socks5://ru:rp@127.0.0.1:1080"
schedule:
  enabled: true
  default_limit: "10M"
  windows:
    - days: ["mon", "fri"]
      start: "09:00"
      end: "18:00"
      limit: "2M"
network:
  dns_servers: ["1.1.1.1:53"]
  doh_url: "https://dns.example/dns-query"
  ip_preference: "ipv4_only"
  enable_http3: true
  cookies_file: "/etc/kakera/cookies.txt"
  netrc_enabled: true
  netrc_path: "/etc/kakera/.netrc"
bt:
  enabled: false
  listen_port: 6889
  enable_dht: false
  enable_pex: false
  enable_lpd: true
  enable_port_forwarding: false
  peer_id_prefix: "-KK9999-"
  user_agent: "custom-bt/1"
  tracker_subscribe_urls: ["https://trackers.example/list.txt"]
  tracker_refresh_interval: "12h"
  anti_leech:
    enabled: true
    mode: "log_only"
    ban_ttl: "12h"
    persist_bans: false
    use_builtin_rules: false
    ignore_private_ips: false
    strict_tit_for_tat: false
    stall_upload_pause_enabled: false
    stall_upload_timeout: "5m"
    stall_upload_min_bytes: "16M"
    progress_cheat_enabled: false
    min_torrent_size: "64M"
    min_upload_bytes: "48M"
    max_unreported_bytes: "32M"
    max_progress_diff: 0.25
    max_rewind_diff: 0.15
    max_upload_ratio: 2.5
    allowed_cidrs: ["198.51.100.1/32"]
    blocked_cidrs: ["203.0.113.0/24"]
    allowed_peer_ids: ["-UT"]
    blocked_peer_ids: ["re:^-XL"]
    allowed_client_names: ["aria2"]
    blocked_client_names: ["BadClient"]
    rule_subscribe_urls: ["https://rules.example/blocklist.txt"]
    rule_refresh_interval: "12h"
hooks:
  on_download_start: "/bin/start"
  on_download_pause: "/bin/pause"
  on_download_stop: "/bin/stop"
  on_download_complete: "/bin/complete"
  on_download_error: "/bin/error"
  on_bt_download_complete: "/bin/bt"
  shell_timeout: "45s"
  webhooks:
    - url: "https://hooks.example/ev"
      secret: "wh-secret"
      headers:
        Z-Header: "z"
        Authorization: "Bearer wh-tok"
      events: ["on_download_complete"]
      timeout: "10s"
      max_retries: 0
      retry_base_wait: "2s"
webui:
  enabled: true
  dir: "/srv/webui"
api:
  enabled: false
  enable_metrics: false
  enable_pprof: true
compat:
  qbittorrent:
    enabled: true
    path_prefix: "/qb"
    username: "sonarr"
    password: "qb-yaml-password"
  transmission:
    enabled: true
    path_prefix: "/tr"
    username: "radarr"
    password: "tr-yaml-password"
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "15s"
    settle_delay: "0s"
    max_file_size: "16M"
    dirs:
      - id: "anime-watch"
        path: "/watch/anime"
        enabled: true
        recursive: true
        map_subdirs_to_category: true
        auto_create_category: false
        category: "anime"
        tags: ["pt", "1080p"]
        save_dir: "/downloads/anime"
        paused: false
        on_success: "move"
        on_error: "keep"
        patterns: [".torrent", ".magnet"]
  rss:
    enabled: true
    default_interval: "20m"
    min_interval: "2m"
    fetch_timeout: "45s"
    max_feed_bytes: "8M"
    max_concurrent_fetches: 5
    max_items_per_feed: 500
    seen_retention_days: 120
streaming:
  dash_enabled: false
  track_selection: "all"
  audio_languages: ["en", "ja"]
  subtitle_languages: ["zh-CN", "en"]
  hls_live_max_duration: "2h"
  hls_live_max_bytes: "4G"
  hls_live_stall_timeout: "90s"
  hls_live_from_start: true
extproto:
  s3:
    endpoint: "https://s3.example.com"
    region: "us-east-1"
    access_key_id: "AKIA"
    secret_access_key: "s3-secret"
    use_path_style: true
    skip_verify_tls: true
  sftp:
    known_hosts_file: "/etc/known_hosts"
    username: "sftpuser"
    password: "sftp-password"
    private_key_file: "/etc/id_ed25519"
    passphrase: "sftp-passphrase"
download:
  split: 8
  max_concurrent_downloads: 6
`

func TestParseYAMLBytesToSparse_All86FieldsAndPresence(t *testing.T) {
	defer goleak.VerifyNone(t)

	layer, dl, err := config.ParseYAMLBytesToSparse([]byte(full86FieldYAML))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}
	if layer.Len() != 129 {
		t.Fatalf("layer.Len() = %d, want 129 (keys=%v)", layer.Len(), layer.Keys())
	}
	if dl.Split.OrElse(0) != 8 || dl.MaxConcurrentDownloads.OrElse(0) != 6 {
		t.Fatalf("YAMLDownload mismatch: split=%v conc=%v", dl.Split, dl.MaxConcurrentDownloads)
	}

	resolved, err := config.ResolveLayers(config.LayerStack{YAML: layer, YAMLDownload: dl})
	if err != nil {
		t.Fatalf("ResolveLayers(full86): %v", err)
	}
	for _, spec := range config.AllFieldSpecs() {
		if got := resolved.Sources[spec.Key]; got != config.SourceYAML {
			t.Errorf("source[%q] = %s, want yaml", spec.Key, got)
		}
	}
	if !resolved.Config.Server.RPCSecret.EqualString("yaml-secret") ||
		resolved.Config.Server.ListenPort != 6900 ||
		resolved.Config.BT.UserAgent != "custom-bt/1" ||
		len(resolved.Config.Hooks.Scripts) != 6 ||
		len(resolved.Config.Hooks.Webhooks) != 1 ||
		resolved.Config.Hooks.Webhooks[0].MaxRetries.OrElse(-1) != 0 {
		t.Fatalf("unexpected resolved values: %+v", resolved.Config)
	}
}

func TestParseYAMLBytesToSparse_NullVsExplicitEmptyAndStrictness(t *testing.T) {
	defer goleak.VerifyNone(t)

	const doc = `
server:
  listen_addr: ""
  listen_port: null
  cors_allow_origin: ""
  rpc_secret: ""
storage:
  db_name: ""
  part_suffix: ""
  disk_buffer_budget: ""
  disk_block_size: ""
  duplicate_policy: ""
log:
  level: ""
  format: ""
  max_size: ""
  file: ""
  max_backups: 0
network:
  ip_preference: ""
  dns_servers: []
proxy:
  rules: []
  no_proxy: ~
bt:
  enabled: false
  peer_id_prefix: ""
  user_agent: ""
hooks:
  on_download_start: &cmd "/bin/ok"
  on_download_stop: *cmd
`
	layer, _, err := config.ParseYAMLBytesToSparse([]byte(doc))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}

	mustBePresent := []string{
		"server.cors_allow_origin", "server.rpc_secret",
		"log.file", "log.max_backups",
		"network.dns_servers", "proxy.rules",
		"bt.enabled", "bt.user_agent",
		"hooks.on_download_start", "hooks.on_download_stop",
	}
	for _, k := range mustBePresent {
		if !layer.Has(k) {
			t.Errorf("expected %q to be present in sparse layer", k)
		}
	}
	mustBeAbsent := []string{
		"server.listen_addr", "server.listen_port",
		"storage.db_name", "storage.part_suffix", "storage.disk_buffer_budget",
		"storage.disk_block_size", "storage.disk_space_min_free",
		"storage.duplicate_policy", "storage.history_cleanup_scope",
		"log.level", "log.format", "log.max_size",
		"network.ip_preference", "proxy.no_proxy", "bt.peer_id_prefix",
	}
	for _, k := range mustBeAbsent {
		if layer.Has(k) {
			v, _ := layer.Get(k)
			t.Errorf("expected %q to be absent, got %s", k, v)
		}
	}
	resolved, err := config.ResolveLayers(config.LayerStack{YAML: layer})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}
	if resolved.Config.BT.UserAgent != "" || resolved.Sources["bt.user_agent"] != config.SourceYAML {
		t.Fatalf("bt.user_agent = (%q, %s), want ('', yaml)", resolved.Config.BT.UserAgent, resolved.Sources["bt.user_agent"])
	}
	if resolved.Config.Server.ListenAddr != config.DefaultListenAddr {
		t.Fatalf("listen_addr should keep default, got %q", resolved.Config.Server.ListenAddr)
	}
	if resolved.Config.Hooks.Scripts[fsm.HookStop] != "/bin/ok" {
		t.Fatalf("alias hook script mismatch: %+v", resolved.Config.Hooks.Scripts)
	}

	assertYAMLStrictness(t)
}

func assertYAMLStrictness(t *testing.T) {
	t.Helper()
	for _, emptyDoc := range []string{"", "   \n# comment\n", "null\n", "~\n"} {
		l, _, err := config.ParseYAMLBytesToSparse([]byte(emptyDoc))
		if err != nil || l.Len() != 0 {
			t.Fatalf("emptyDoc %q: (%d, %v)", emptyDoc, l.Len(), err)
		}
	}

	if _, _, err := config.ParseYAMLBytesToSparse([]byte("unknown_key: 1\n")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("unknown key err = %v", err)
	}
	if _, _, err := config.ParseYAMLBytesToSparse([]byte("log:\n  level: debug\n---\nlog:\n  level: info\n")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("multi-doc err = %v", err)
	}
	if _, _, err := config.ParseYAMLBytesToSparse([]byte("download:\n  out: file.bin\n")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("task-only download option err = %v", err)
	}
	oversized := bytes.Repeat([]byte("a"), config.MaxConfigFileBytes+1)
	if _, _, err := config.ParseYAMLBytesToSparse(oversized); !errors.Is(err, config.ErrConfigTooLarge) {
		t.Fatalf("oversized err = %v", err)
	}
	if _, _, err := config.LoadSparseFromReader(nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil reader err = %v", err)
	}
	if _, _, err := config.LoadSparseFromReader(bytes.NewReader(oversized)); !errors.Is(err, config.ErrConfigTooLarge) {
		t.Fatalf("oversized reader err = %v", err)
	}
}

func TestParseYAMLBytesToSparse_MergeKeysAndScopedFS(t *testing.T) {
	defer goleak.VerifyNone(t)

	const doc = `
extproto:
  s3: &s3a
    endpoint: "https://s3.example.com"
    region: "us-west-2"
  sftp:
    username: "alice"
log:
  <<: &logbase
    level: "debug"
    file: "/tmp/a.log"
  file: null
`
	layer, _, err := config.ParseYAMLBytesToSparse([]byte(doc))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse(merge): %v", err)
	}
	if !layer.Has("log.level") || layer.Has("log.file") {
		t.Fatalf("merge presence mismatch: level=%v file=%v", layer.Has("log.level"), layer.Has("log.file"))
	}

	tmpDir := t.TempDir()
	sfs := osfs.NewScopedFS()
	dir, dest, err := osfs.SplitLocalFile(tmpDir + "/kakera.yaml")
	if err != nil {
		t.Fatalf("SplitLocalFile: %v", err)
	}
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, []byte("log:\n  level: warn\n"), 0o600)
	}); err != nil {
		t.Fatalf("AtomicReplace: %v", err)
	}
	loaded, _, err := config.LoadSparseFromScopedFS(sfs, dir, dest)
	if err != nil {
		t.Fatalf("LoadSparseFromScopedFS: %v", err)
	}
	if v, ok := loaded.Get("log.level"); !ok || string(v) != `"warn"` {
		t.Fatalf("loaded log.level = (%s, %v)", v, ok)
	}
	if _, _, err := config.LoadSparseFromScopedFS(nil, dir, dest); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil fs err = %v", err)
	}
	var zeroDir pathalg.LocalDir
	if _, _, err := config.LoadSparseFromScopedFS(sfs, zeroDir, dest); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("invalid dir err = %v", err)
	}
}

func TestParseEnvToSparse_ParityAndEdgeCases(t *testing.T) {
	defer goleak.VerifyNone(t)

	empty, emptyDL, err := config.ParseEnvToSparse(nil)
	if err != nil || empty.Len() != 0 || !emptyDL.IsEmpty() {
		t.Fatalf("ParseEnvToSparse(nil) = (%d, %v, %v)", empty.Len(), emptyDL, err)
	}

	env := fakeEnv{
		config.EnvListenAddr:             "0.0.0.0",
		config.EnvListenPort:             "7000",
		config.EnvRPCSecret:              "",
		config.EnvCORSAllowOrigin:        "",
		config.EnvAllowOriginAll:         "false",
		config.EnvDir:                    "/env/dl",
		config.EnvTempDir:                "/env/tmp",
		config.EnvLogLevel:               "WARN",
		config.EnvLogFile:                "",
		config.EnvAllProxy:               "",
		config.EnvNoProxy:                "localhost, .lan",
		config.EnvDNSServers:             "",
		config.EnvDoHURL:                 "",
		config.EnvIPPreference:           "ipv6_only",
		config.EnvEnableHTTP3:            "true",
		config.EnvWebUIDir:               "",
		config.EnvAPIEnabled:             "false",
		config.EnvMaxConcurrentDownloads: "12",
		config.EnvSplit:                  "16",
	}
	layer, dl, err := config.ParseEnvToSparse(env)
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	if layer.Has("server.rpc_secret") {
		t.Fatal("empty EnvRPCSecret must be ignored")
	}
	for _, k := range []string{
		"server.cors_allow_origin", "log.file", "proxy.all_proxy",
		"proxy.no_proxy", "network.dns_servers", "network.doh_url", "webui.dir",
	} {
		if !layer.Has(k) {
			t.Errorf("expected empty-clearable env key %q to be present", k)
		}
	}
	if dl.Dir.OrElse("") != "/env/dl" || dl.TempDir.OrElse("") != "/env/tmp" ||
		!dl.AllProxy.IsSome() || dl.AllProxy.OrElse("x") != "" ||
		dl.MaxConcurrentDownloads.OrElse(0) != 12 || dl.Split.OrElse(0) != 16 {
		t.Fatalf("envDownload mismatch: %+v", dl)
	}

	if _, _, err := config.ParseEnvToSparse(fakeEnv{config.EnvWebUIDir: "   "}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("whitespace EnvWebUIDir err = %v", err)
	}
	const badPW = "SecretEnvPass99"
	if _, _, err := config.ParseEnvToSparse(fakeEnv{config.EnvAllProxy: "ftp://u:" + badPW + "@host:21"}); !errors.Is(err, config.ErrInvalidConfig) || strings.Contains(err.Error(), badPW) {
		t.Fatalf("bad EnvAllProxy err = %v", err)
	}
}

func TestDBSparse_DecodeEncodeDeterminismAndGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	raw1 := `[{"url":"https://h.example","headers":{"Z":"1","A":"2"},"max_retries":0}]`
	raw2 := `[ { "headers" : { "A" : "2" , "Z" : "1" } , "max_retries" : 0 , "url" : "https://h.example" } ]`
	l1, err := config.DecodeDBSparse(map[string]string{"hooks.webhooks": raw1, "log.level": `"debug"`})
	if err != nil {
		t.Fatalf("DecodeDBSparse(1): %v", err)
	}
	l2, err := config.DecodeDBSparse(map[string]string{"hooks.webhooks": raw2, "log.level": ` "debug" `})
	if err != nil {
		t.Fatalf("DecodeDBSparse(2): %v", err)
	}
	e1, err := config.EncodeDBSparse(l1)
	if err != nil {
		t.Fatalf("EncodeDBSparse(1): %v", err)
	}
	e2, err := config.EncodeDBSparse(l2)
	if err != nil {
		t.Fatalf("EncodeDBSparse(2): %v", err)
	}
	if e1["hooks.webhooks"] != e2["hooks.webhooks"] || e1["log.level"] != `"debug"` {
		t.Fatalf("non-deterministic EncodeDBSparse:\ne1=%v\ne2=%v", e1, e2)
	}
	if strings.Index(e1["hooks.webhooks"], `"A"`) > strings.Index(e1["hooks.webhooks"], `"Z"`) {
		t.Fatalf("headers not sorted: %s", e1["hooks.webhooks"])
	}

	const secretVal = "TopSecretDBRow123"
	for _, bad := range []map[string]string{
		{"server.rpc_secret": `"` + secretVal + `"`},
		{"unknown.key": `"x"`},
		{"log.level": `null`},
		{"log.level": `"` + secretVal},
	} {
		_, err := config.DecodeDBSparse(bad)
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("DecodeDBSparse(%v) err = %v, want ErrInvalidConfig", bad, err)
		} else if strings.Contains(err.Error(), secretVal) {
			t.Errorf("DecodeDBSparse leaked value: %v", err)
		}
	}

	var tier1Layer config.SparseLayer
	if err := tier1Layer.SetSecret("server.rpc_secret", secret.New(secretVal)); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}
	if _, err := config.EncodeDBSparse(tier1Layer); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("EncodeDBSparse(tier1) err = %v, want ErrInvalidConfig", err)
	}
}

func TestResolveLayers_PrecedenceAndExplicitClears(t *testing.T) {
	defer goleak.VerifyNone(t)

	yamlLayer, yamlDL, err := config.ParseYAMLBytesToSparse([]byte(`
log:
  level: "debug"
  file: "/yaml.log"
  max_backups: 5
proxy:
  all_proxy: "http://yaml-proxy:8080"
  no_proxy: ["a.local"]
  rules:
    - kind: "default"
      action: "direct"
hooks:
  on_download_start: "/bin/yaml-start"
  webhooks:
    - url: "https://hooks.example"
bt:
  enabled: true
  user_agent: "yaml-ua"
server:
  rpc_secret: "yaml-sec"
`))
	if err != nil {
		t.Fatalf("parse yaml: %v", err)
	}
	dbLayer := mustSparse(t, map[string]string{
		"log.level":               `"warn"`,
		"log.file":                `""`,
		"log.max_backups":         `0`,
		"proxy.all_proxy":         `""`,
		"proxy.no_proxy":          `[]`,
		"proxy.rules":             `[]`,
		"hooks.on_download_start": `""`,
		"hooks.webhooks":          `[]`,
		"bt.enabled":              `false`,
		"bt.user_agent":           `""`,
	})
	envLayer := mustSparse(t, map[string]string{"log.level": `"error"`})
	cliLayer := mustSparse(t, map[string]string{"log.level": `"info"`})
	if err := cliLayer.SetSecret("server.rpc_secret", secret.None()); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}
	rtLayer := mustSparse(t, map[string]string{"log.level": `"debug"`})

	res, err := config.ResolveLayers(config.LayerStack{
		YAML:         yamlLayer,
		DB:           dbLayer,
		Env:          envLayer,
		CLI:          cliLayer,
		Runtime:      rtLayer,
		YAMLDownload: yamlDL,
		EnvDownload:  option.GlobalOptionLayer{Split: algebraic.Some(4), MaxTries: algebraic.Some(3)},
		CLIDownload:  option.GlobalOptionLayer{Split: algebraic.Some(12)},
	})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}
	cfg := res.Config
	if cfg.Log.Level != "debug" || res.Sources["log.level"] != config.SourceRuntime {
		t.Fatalf("log.level = (%q, %s)", cfg.Log.Level, res.Sources["log.level"])
	}
	if cfg.Log.File != "" || cfg.Log.MaxBackups != 0 ||
		cfg.Proxy.Target.Kind != ports.ProxyKindDirect ||
		len(cfg.Proxy.NoProxy) != 0 || len(cfg.Proxy.Rules) != 0 ||
		len(cfg.Hooks.Scripts) != 0 || len(cfg.Hooks.Webhooks) != 0 ||
		cfg.BT.Enabled || cfg.BT.UserAgent != "" {
		t.Fatalf("explicit DB clears did not take effect: %+v", cfg)
	}
	if cfg.Server.RPCSecret.IsValid() || res.Sources["server.rpc_secret"] != config.SourceCLI {
		t.Fatalf("CLI SetSecret(None) did not clear rpc_secret: valid=%v src=%s", cfg.Server.RPCSecret.IsValid(), res.Sources["server.rpc_secret"])
	}
	if cfg.EnvCLILayer.Split.OrElse(0) != 12 || cfg.EnvCLILayer.MaxTries.OrElse(0) != 3 {
		t.Fatalf("EnvCLILayer merge mismatch: %+v", cfg.EnvCLILayer)
	}
	if res.Sources["api.enabled"] != config.SourceDefault {
		t.Fatalf("unset api.enabled source = %s, want default", res.Sources["api.enabled"])
	}

	_, err = config.ResolveLayers(config.LayerStack{
		DB: mustSparse(t, map[string]string{"server.listen_port": `9000`}),
	})
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("DB tier1 err = %v", err)
	}
}

func TestResolveLayers_CrossLayerRules(t *testing.T) {
	defer goleak.VerifyNone(t)
	assertStorageFallbackRules(t)
	assertProxyPromoAndReconcileRules(t)
	assertWebUIAndCORSRules(t)
	assertNestedRejectAndDBEmptyRules(t)
}

func assertStorageFallbackRules(t *testing.T) {
	t.Helper()
	_, yamlDL, err := config.ParseYAMLBytesToSparse([]byte("download:\n  dir: /yaml-dl\n  temp_dir: /yaml-tmp\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	resFB, err := config.ResolveLayers(config.LayerStack{YAMLDownload: yamlDL})
	if err != nil {
		t.Fatalf("ResolveLayers fallback: %v", err)
	}
	if resFB.Config.Storage.Dir != "/yaml-dl" || resFB.Sources["storage.dir"] != config.SourceYAML ||
		resFB.Config.Storage.TempDir != "/yaml-tmp" || resFB.Sources["storage.temp_dir"] != config.SourceYAML {
		t.Fatalf("fallback mismatch: %+v src=%v", resFB.Config.Storage, resFB.Sources)
	}
	resDBClear, err := config.ResolveLayers(config.LayerStack{
		YAMLDownload: yamlDL,
		DB:           mustSparse(t, map[string]string{"storage.dir": `""`, "storage.temp_dir": `""`}),
	})
	if err != nil {
		t.Fatalf("ResolveLayers db clear: %v", err)
	}
	if resDBClear.Config.Storage.Dir != "" || resDBClear.Sources["storage.dir"] != config.SourceDB ||
		resDBClear.Config.Storage.TempDir != "" || resDBClear.Sources["storage.temp_dir"] != config.SourceDB {
		t.Fatalf("DB explicit empty must override download fallback: %+v", resDBClear.Config.Storage)
	}
}

func assertProxyPromoAndReconcileRules(t *testing.T) {
	t.Helper()
	_, dlProxy, err := config.ParseYAMLBytesToSparse([]byte("download:\n  all_proxy: http://yaml-dl:8080\n"))
	if err != nil {
		t.Fatalf("parse proxy: %v", err)
	}
	envLayer, envDL, err := config.ParseEnvToSparse(fakeEnv{config.EnvNoProxy: "localhost"})
	if err != nil {
		t.Fatalf("parse env: %v", err)
	}
	resPromo, err := config.ResolveLayers(config.LayerStack{YAMLDownload: dlProxy, Env: envLayer, EnvDownload: envDL})
	if err != nil {
		t.Fatalf("ResolveLayers promo: %v", err)
	}
	if resPromo.Config.Proxy.Target.Kind != ports.ProxyKindHTTP || resPromo.Config.Proxy.Target.Address != "yaml-dl:8080" ||
		resPromo.Sources["proxy.all_proxy"] != config.SourceYAML ||
		!resPromo.Config.EnvCLILayer.AllProxy.IsSome() || resPromo.Config.EnvCLILayer.AllProxy.OrElse("x") != "" {
		t.Fatalf("EnvNoProxy promo mismatch: target=%+v envAllProxy=%v", resPromo.Config.Proxy.Target, resPromo.Config.EnvCLILayer.AllProxy)
	}

	yLayer, yDL, err := config.ParseYAMLBytesToSparse([]byte("proxy:\n  all_proxy: http://auth:pw@127.0.0.1:8080\ndownload:\n  all_proxy: http://yaml-dl:8080\n"))
	if err != nil {
		t.Fatalf("parse reconcile: %v", err)
	}
	resRec, err := config.ResolveLayers(config.LayerStack{YAML: yLayer, YAMLDownload: yDL})
	if err != nil || resRec.Config.YAMLLayer.AllProxy.IsSome() || resRec.YAMLDownload.AllProxy.IsSome() {
		t.Fatalf("reconcile YAML proxy failed: err=%v yamlAll=%v", err, resRec.YAMLDownload.AllProxy)
	}
}

func assertWebUIAndCORSRules(t *testing.T) {
	t.Helper()
	resUI, err := config.ResolveLayers(config.LayerStack{
		YAML: mustSparse(t, map[string]string{"webui.dir": `"/srv/ui"`}),
	})
	if err != nil || !resUI.Config.WebUI.Enabled || resUI.Sources["webui.enabled"] != config.SourceYAML {
		t.Fatalf("webui implicit enable: %+v src=%v err=%v", resUI.Config.WebUI, resUI.Sources["webui.enabled"], err)
	}
	resUIDisabled, err := config.ResolveLayers(config.LayerStack{
		YAML: mustSparse(t, map[string]string{"webui.dir": `"/srv/ui"`, "webui.enabled": `false`}),
	})
	if err != nil || resUIDisabled.Config.WebUI.Enabled {
		t.Fatalf("webui explicit false should win: %+v err=%v", resUIDisabled.Config.WebUI, err)
	}

	if _, err := config.ResolveLayers(config.LayerStack{
		YAML: mustSparse(t, map[string]string{"server.cors_allow_origin": `"https://a.com"`, "server.allow_origin_all": `true`}),
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("CORS same-layer conflict err = %v", err)
	}
	resCORSKeep, err := config.ResolveLayers(config.LayerStack{
		YAML: mustSparse(t, map[string]string{"server.cors_allow_origin": `"https://a.com"`}),
		CLI:  mustSparse(t, map[string]string{"server.allow_origin_all": `false`}),
	})
	if err != nil || resCORSKeep.Config.Server.CORSAllowOrigin != "https://a.com" || resCORSKeep.Config.Server.AllowOriginAll ||
		resCORSKeep.Sources["server.cors_allow_origin"] != config.SourceYAML || resCORSKeep.Sources["server.allow_origin_all"] != config.SourceCLI {
		t.Fatalf("CORS preserve non-* mismatch: %+v err=%v", resCORSKeep.Config.Server, err)
	}
	resCORSStar, err := config.ResolveLayers(config.LayerStack{
		CLI: mustSparse(t, map[string]string{"server.allow_origin_all": `false`}),
	})
	if err != nil || resCORSStar.Config.Server.CORSAllowOrigin != "" || resCORSStar.Config.Server.AllowOriginAll {
		t.Fatalf("CORS clear default * mismatch: %+v err=%v", resCORSStar.Config.Server, err)
	}
	resCORSAll, err := config.ResolveLayers(config.LayerStack{
		YAML: mustSparse(t, map[string]string{"server.cors_allow_origin": `"https://a.com"`}),
		CLI:  mustSparse(t, map[string]string{"server.allow_origin_all": `true`}),
	})
	if err != nil || resCORSAll.Config.Server.CORSAllowOrigin != "*" || !resCORSAll.Config.Server.AllowOriginAll {
		t.Fatalf("CORS allow_origin_all=true mismatch: %+v err=%v", resCORSAll.Config.Server, err)
	}
}

func assertNestedRejectAndDBEmptyRules(t *testing.T) {
	t.Helper()
	if _, err := config.ResolveLayers(config.LayerStack{
		DB: mustSparse(t, map[string]string{"proxy.rules": `[{"kind":"default","action":"direct","extra":1}]`}),
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("unknown nested member err = %v", err)
	}
	if _, err := config.ResolveLayers(config.LayerStack{
		DB: mustSparse(t, map[string]string{"storage.disk_buffer_budget": `""`}),
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("DB empty disk_buffer_budget err = %v", err)
	}
}

func TestResolveRedactedPatch_All7SecretsAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	if _, err := config.ResolveRedactedPatch(nil, config.NewSparseLayer()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil current err = %v", err)
	}

	cur := config.DefaultConfig()
	cur.Server.RPCSecret = secret.New("rpc-real")
	cur.Compat.QBittorrent.Password = secret.New("qb-pw")
	cur.Compat.Transmission.Password = secret.New("tr-pw")
	cur.ExtProto.S3.SecretAccessKey = secret.New("s3-real")
	cur.ExtProto.SFTP.Password = secret.New("sftp-pw")
	cur.ExtProto.SFTP.Passphrase = secret.New("sftp-pp")
	cur.Proxy.Target = ports.ProxyTarget{
		Kind:     ports.ProxyKindHTTP,
		Address:  "127.0.0.1:8080",
		Username: "alice",
		Password: secret.New("proxy-pw"),
	}
	cur.Proxy.Rules = []config.ProxyRuleConfig{
		{
			Kind:    sys.ProxyRuleKindDomainSuffix,
			Pattern: ".v6.example",
			Target: ports.ProxyTarget{
				Kind:     ports.ProxyKindSOCKS5,
				Address:  "[::1]:1080",
				Username: "u1",
				Password: secret.New(""),
			},
		},
		{
			Kind:    sys.ProxyRuleKindKeyword,
			Pattern: "useronly",
			Target: ports.ProxyTarget{
				Kind:     ports.ProxyKindHTTP,
				Address:  "[::1]:8081",
				Username: "u2",
			},
		},
	}
	cur.Hooks.Webhooks = []config.WebhookConfig{
		{
			URL:    "https://hooks.example/ev",
			Secret: secret.New("wh-real"),
			Headers: map[string]string{
				"Authorization": "Bearer tok-real",
				"X-Plain":       "ok",
			},
			Timeout:       algebraic.FromStdDuration(5 * time.Second),
			RetryBaseWait: algebraic.FromStdDuration(time.Second),
		},
	}

	patch := mustSparse(t, map[string]string{
		"server.rpc_secret":             `"` + redact.Placeholder + `"`,
		"compat.qbittorrent.password":   `"` + redact.Placeholder + `"`,
		"compat.transmission.password":  `"` + redact.Placeholder + `"`,
		"extproto.s3.secret_access_key": `"` + redact.Placeholder + `"`,
		"extproto.sftp.password":        `"` + redact.Placeholder + `"`,
		"extproto.sftp.passphrase":      `"` + redact.Placeholder + `"`,
		"proxy.all_proxy":               `"http://` + redact.Placeholder + `@127.0.0.1:8080"`,
		"proxy.rules": `[{"kind":"domain_suffix","pattern":".v6.example","action":"proxy","proxy_url":"socks5://` + redact.Placeholder + `@[::1]:1080"},` +
			`{"kind":"keyword","pattern":"useronly","action":"proxy","proxy_url":"http://` + redact.Placeholder + `@[::1]:8081"}]`,
		"hooks.webhooks": `[{"url":" https://hooks.example/ev ","secret":"` + redact.Placeholder + `","headers":{"authorization":"` + redact.Placeholder + `","X-Plain":"ok"}}]`,
		"log.level":      `"debug"`,
	})

	resolved, err := config.ResolveRedactedPatch(cur, patch)
	if err != nil {
		t.Fatalf("ResolveRedactedPatch: %v", err)
	}
	if patch.Len() != 10 || !patch.Has("server.rpc_secret") {
		t.Fatalf("input patch mutated: %v", patch.Keys())
	}
	for _, removed := range []string{
		"server.rpc_secret", "compat.qbittorrent.password", "compat.transmission.password",
		"extproto.s3.secret_access_key",
		"extproto.sftp.password", "extproto.sftp.passphrase", "proxy.all_proxy",
	} {
		if resolved.Has(removed) {
			t.Errorf("expected %q to be removed from resolved patch", removed)
		}
	}
	rawRules, _ := resolved.Get("proxy.rules")
	var gotRules []config.YAMLProxyRuleConfig
	if err := jsonv2.Unmarshal(rawRules, &gotRules); err != nil {
		t.Fatalf("unmarshal rules: %v", err)
	}
	if gotRules[0].ProxyURL != "socks5://u1:@[::1]:1080" || gotRules[1].ProxyURL != "http://u2@[::1]:8081" {
		t.Fatalf("reconstructed proxy_url mismatch: %+v", gotRules)
	}
	rawHooks, _ := resolved.Get("hooks.webhooks")
	var gotHooks []config.YAMLWebhookConfig
	if err := jsonv2.Unmarshal(rawHooks, &gotHooks); err != nil {
		t.Fatalf("unmarshal webhooks: %v", err)
	}
	if gotHooks[0].Secret != "wh-real" || gotHooks[0].Headers["authorization"] != "Bearer tok-real" {
		t.Fatalf("restored webhook mismatch: %+v", gotHooks)
	}

	assertResolveRedactedFailures(t)
}

func assertResolveRedactedFailures(t *testing.T) {
	t.Helper()
	empty := config.DefaultConfig()
	for _, key := range []string{
		"server.rpc_secret", "compat.qbittorrent.password", "compat.transmission.password",
		"extproto.s3.secret_access_key",
		"extproto.sftp.password", "extproto.sftp.passphrase",
	} {
		_, err := config.ResolveRedactedPatch(empty, mustSparse(t, map[string]string{key: `"` + redact.Placeholder + `"`}))
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("%s invalid current err = %v", key, err)
		}
	}
	if _, err := config.ResolveRedactedPatch(empty, mustSparse(t, map[string]string{
		"proxy.all_proxy": `"http://` + redact.Placeholder + `@127.0.0.1:8080"`,
	})); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("unmatched proxy.all_proxy err = %v", err)
	}
	if _, err := config.ResolveRedactedPatch(empty, mustSparse(t, map[string]string{
		"proxy.rules": `[{"kind":"default","action":"proxy","proxy_url":"http://` + redact.Placeholder + `@127.0.0.1:8080"}]`,
	})); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("unmatched proxy.rules err = %v", err)
	}
	ambig := config.DefaultConfig()
	ambig.Proxy.Rules = []config.ProxyRuleConfig{
		{Kind: sys.ProxyRuleKindKeyword, Pattern: "a", Target: ports.ProxyTarget{Kind: ports.ProxyKindHTTP, Address: "127.0.0.1:8080", Username: "u", Password: secret.New("p1")}},
		{Kind: sys.ProxyRuleKindKeyword, Pattern: "b", Target: ports.ProxyTarget{Kind: ports.ProxyKindHTTP, Address: "127.0.0.1:8080", Username: "u", Password: secret.New("p2")}},
	}
	if _, err := config.ResolveRedactedPatch(ambig, mustSparse(t, map[string]string{
		"proxy.rules": `[{"kind":"keyword","pattern":"c","action":"proxy","proxy_url":"http://` + redact.Placeholder + `@127.0.0.1:8080"}]`,
	})); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("ambiguous proxy.rules err = %v", err)
	}
	whCur := config.DefaultConfig()
	whCur.Hooks.Webhooks = []config.WebhookConfig{
		{URL: "https://dup.example", Secret: secret.New("s1")},
		{URL: "https://dup.example", Secret: secret.New("s2")},
		{URL: "https://nosec.example", Headers: map[string]string{"Authorization": "a", "authorization": "b"}},
	}
	for _, raw := range []string{
		`[{"url":"https://missing.example","secret":"[REDACTED]"}]`,
		`[{"url":"https://dup.example","secret":"[REDACTED]"}]`,
		`[{"url":"https://nosec.example","secret":"[REDACTED]"}]`,
		`[{"url":"https://nosec.example","headers":{"X-Api-Key":"[REDACTED]"}}]`,
		`[{"url":"https://nosec.example","headers":{"Authorization":"[REDACTED]"}}]`,
		`[{"url":"https://nosec.example","headers":{"X-Api-Key":"[REDACTED]","x-api-key":"new"}}]`,
	} {
		if _, err := config.ResolveRedactedPatch(whCur, mustSparse(t, map[string]string{"hooks.webhooks": raw})); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("webhook %s err = %v, want ErrInvalidConfig", raw, err)
		}
	}
}

func mustSparse(t *testing.T, entries map[string]string) config.SparseLayer {
	t.Helper()
	raw := make(map[string]jsontext.Value, len(entries))
	for k, v := range entries {
		raw[k] = jsontext.Value(v)
	}
	layer, err := config.FromRawMap(raw)
	if err != nil {
		t.Fatalf("FromRawMap: %v", err)
	}
	return layer
}
