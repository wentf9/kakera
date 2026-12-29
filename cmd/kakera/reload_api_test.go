package main

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

func newTestRuntimeConfigStore(r *configReloader) api.RuntimeConfigStore {
	slot := &reloaderSlot{}
	slot.store(r)
	return newRuntimeConfigStore(slot)
}

func rawPatchFromJSON(t *testing.T, body string) map[string]jsontext.Value {
	t.Helper()
	var m map[string]jsontext.Value
	if err := jsonv2.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("unmarshal patch %s: %v", body, err)
	}
	return m
}

func collectDTOJSONLeafKeys(t *testing.T, dto api.RuntimeConfigDTO) []string {
	t.Helper()
	raw, err := jsonv2.Marshal(dto)
	if err != nil {
		t.Fatalf("marshal dto: %v", err)
	}
	var tree map[string]any
	if err := jsonv2.Unmarshal(raw, &tree); err != nil {
		t.Fatalf("unmarshal tree: %v", err)
	}
	var got []string
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			full := k
			if prefix != "" {
				full = prefix + "." + k
			}
			if sub, ok := v.(map[string]any); ok {
				walk(full, sub)
				continue
			}
			got = append(got, full)
		}
	}
	walk("", tree)
	slices.Sort(got)
	return got
}

func TestRuntimeConfigStore_GetRedactionAndAll163Fields(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	dir := t.TempDir()
	yamlBody := fmt.Sprintf(`
server:
  secret: "plain-server-secret-01"
  listen_port: 6801
proxy:
  all_proxy: "http://alice:plain-proxy-pw@proxy.example.com:8080"
  no_proxy: ["localhost", "127.0.0.1"]
  rules:
    - kind: domain_suffix
      pattern: "direct.example.com"
      action: direct
    - kind: keyword
      pattern: "corp"
      action: proxy
      proxy_url: "socks5://bob:plain-rule-pw@10.0.0.2:1080"
schedule:
  enabled: true
  default_limit: "10M"
  windows:
    - days: ["mon", "fri"]
      start: "09:00"
      end: "24:00"
      limit: "2M"
hooks:
  on_download_complete: "%s"
  on_bt_download_complete: "%s"
  webhooks:
    - url: "https://hooks.example.com/kakera?env=prod"
      secret: "plain-webhook-sec"
      headers:
        Authorization: "Bearer plain-hdr-tok"
        X-Custom: "keep-me"
        Referer: "https://ui.example.com/ref"
      events: ["on-download-complete"]
      timeout: "15s"
      max_retries: 0
      retry_base_wait: "2s"
    - url: "https://hooks.example.com/default-retries"
extproto:
  s3:
    endpoint: "https://s3.example.com"
    region: "us-west-2"
    access_key_id: "AKIAEXAMPLE"
    secret_access_key: "plain-s3-secret"
    use_path_style: true
  sftp:
    known_hosts_file: "%s"
    username: "ops"
    password: "plain-sftp-password"
    private_key_file: "%s"
    passphrase: "plain-sftp-passphrase"
compat:
  aria2:
    enabled: true
    path_prefix: "/compat/aria2"
    secret: "plain-aria2-secret"
  qbittorrent:
    enabled: true
    path_prefix: "/qb"
    username: "sonarr"
    password: "plain-qb-password"
  transmission:
    enabled: true
    path_prefix: "/tr"
    username: "radarr"
    password: "plain-tr-password"
automation:
  relocate:
    enabled: true
    rules:
      - id: "media-rule"
        enabled: true
        match:
          source_prefixes: ["/downloads/media"]
          categories: ["media"]
        locators:
          - type: "http_json"
            url: "https://catalog.example.com/api/item"
            method: "GET"
            headers:
              Authorization: "Bearer plain-relocate-secret-tok"
              X-Catalog: "keep-catalog"
            header_env:
              X-API-Key: "KAKERA_RELOCATE_SECRET_API"
            extract_spec:
              items_path: "items"
              extract:
                - path: "path"
            path_maps:
              - from: "/remote/media"
                to: "/mnt/media"
        action:
          dry_run: false
`, filepath.Join(dir, "done.sh"), filepath.Join(dir, "bt.sh"), filepath.Join(dir, "kh"), filepath.Join(dir, "id"))

	h := newTestReloader(t, &yamlBody, nil, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)

	snap, err := store.GetConfig(context.Background())
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	assertSnapshotNoLeakedSecrets(t, snap)
	assertSnapshotMetadataMatchesSpecs(t, snap)
	assertSnapshotRedactedProjections(t, snap)
	assertDefaultSnapshotEmptyCollections(t)
}

func assertSnapshotNoLeakedSecrets(t *testing.T, snap api.RuntimeConfigSnapshotDTO) {
	t.Helper()
	raw, err := jsonv2.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snap: %v", err)
	}
	rawStr := string(raw)
	for _, leaked := range []string{
		"plain-server-secret-01",
		"plain-aria2-secret",
		"plain-proxy-pw",
		"plain-rule-pw",
		"plain-webhook-sec",
		"plain-hdr-tok",
		"plain-s3-secret",
		"plain-sftp-password",
		"plain-sftp-passphrase",
		"plain-qb-password",
		"plain-tr-password",
		"plain-relocate-secret-tok",
	} {
		if strings.Contains(rawStr, leaked) {
			t.Errorf("GetConfig JSON leaked plaintext secret %q", leaked)
		}
	}
}

func assertSnapshotMetadataMatchesSpecs(t *testing.T, snap api.RuntimeConfigSnapshotDTO) {
	t.Helper()
	specs := config.AllFieldSpecs()
	wantKeys := make([]string, len(specs))
	for i, sp := range specs {
		wantKeys[i] = sp.Key
	}
	if gotKeys := collectDTOJSONLeafKeys(t, snap.Values); !slices.Equal(gotKeys, wantKeys) {
		t.Errorf("DTO keys mismatch: got=%v want=%v", gotKeys, wantKeys)
	}
	if len(snap.Sources) != 163 {
		t.Errorf("len(Sources) = %d, want 163", len(snap.Sources))
	}
	if snap.Schema.Version != 1 || len(snap.Schema.Fields) != 163 || len(snap.Schema.Sections) == 0 {
		t.Errorf("Schema mismatch: version=%d fields=%d sections=%d",
			snap.Schema.Version, len(snap.Schema.Fields), len(snap.Schema.Sections))
	}
}

func assertSnapshotRedactedProjections(t *testing.T, snap api.RuntimeConfigSnapshotDTO) {
	t.Helper()
	if !snap.HasSecret || snap.Values.Server.Secret != redact.Placeholder {
		t.Errorf("server.secret = %q has=%v", snap.Values.Server.Secret, snap.HasSecret)
	}
	if snap.Values.Proxy.AllProxy != "http://"+redact.Placeholder+"@proxy.example.com:8080" {
		t.Errorf("all_proxy = %q", snap.Values.Proxy.AllProxy)
	}
	rules := snap.Values.Proxy.Rules
	if len(rules) != 2 ||
		rules[0].Action != "direct" || rules[0].ProxyURL != "" ||
		rules[1].Action != "proxy" || rules[1].ProxyURL != "socks5://"+redact.Placeholder+"@10.0.0.2:1080" {
		t.Errorf("rules = %+v", rules)
	}
	wins := snap.Values.Schedule.Windows
	if len(wins) != 1 || wins[0].Start != "09:00" || wins[0].End != "24:00" {
		t.Errorf("windows = %+v", wins)
	}
	if len(snap.Values.Hooks.Webhooks) != 2 {
		t.Fatalf("webhooks len = %d", len(snap.Values.Hooks.Webhooks))
	}
	wh0 := snap.Values.Hooks.Webhooks[0]
	if wh0.URL != "https://hooks.example.com/kakera?env=prod" ||
		wh0.Secret != redact.Placeholder ||
		wh0.Headers["Authorization"] != redact.Placeholder ||
		wh0.Headers["X-Custom"] != "keep-me" ||
		wh0.Headers["Referer"] != "https://ui.example.com/ref" ||
		wh0.MaxRetries == nil || *wh0.MaxRetries != 0 ||
		wh0.Timeout != "15s" || wh0.RetryBaseWait != "2s" {
		t.Errorf("wh0 = %+v", wh0)
	}
	if wh1 := snap.Values.Hooks.Webhooks[1]; wh1.MaxRetries != nil || wh1.Secret != "" {
		t.Errorf("wh1 = %+v", wh1)
	}
	if snap.Values.ExtProto.S3.SecretAccessKey != redact.Placeholder ||
		snap.Values.ExtProto.SFTP.Password != redact.Placeholder ||
		snap.Values.ExtProto.SFTP.Passphrase != redact.Placeholder {
		t.Errorf("extproto secret redaction mismatch: s3=%+v sftp=%+v", snap.Values.ExtProto.S3, snap.Values.ExtProto.SFTP)
	}
	if snap.Values.Compat.Aria2.Secret != redact.Placeholder ||
		snap.Values.Compat.QBittorrent.Password != redact.Placeholder ||
		snap.Values.Compat.Transmission.Password != redact.Placeholder {
		t.Errorf("compat secret redaction mismatch: aria2=%+v qb=%+v tr=%+v",
			snap.Values.Compat.Aria2, snap.Values.Compat.QBittorrent, snap.Values.Compat.Transmission)
	}
	if len(snap.Values.Automation.Relocate.Rules) != 1 {
		t.Fatalf("automation.relocate.rules len = %d, want 1", len(snap.Values.Automation.Relocate.Rules))
	}
	relLoc := snap.Values.Automation.Relocate.Rules[0].Locators[0]
	if relLoc.Headers["Authorization"] != redact.Placeholder ||
		relLoc.Headers["X-Catalog"] != "keep-catalog" ||
		relLoc.HeaderEnv["X-API-Key"] != "KAKERA_RELOCATE_SECRET_API" {
		t.Errorf("relocate locator redaction mismatch: headers=%v header_env=%v", relLoc.Headers, relLoc.HeaderEnv)
	}
	if snap.DBOverrides == nil || snap.RuntimeOverrides == nil || snap.PendingFields == nil {
		t.Errorf("expected non-nil empty override slices")
	}
}

func assertDefaultSnapshotEmptyCollections(t *testing.T) {
	t.Helper()
	hDef := newTestReloader(t, nil, nil, nil, nil)
	defSnap, err := newTestRuntimeConfigStore(hDef.reloader).GetConfig(context.Background())
	if err != nil {
		t.Fatalf("default GetConfig: %v", err)
	}
	if defSnap.Values.Proxy.AllProxy != "" {
		t.Errorf("default all_proxy = %q, want empty", defSnap.Values.Proxy.AllProxy)
	}
	if defSnap.Values.Automation.Relocate.Rules == nil || len(defSnap.Values.Automation.Relocate.Rules) != 0 {
		t.Errorf("default automation.relocate.rules = %#v, want non-nil empty slice", defSnap.Values.Automation.Relocate.Rules)
	}
	defRaw, _ := jsonv2.Marshal(defSnap)
	emptyTokens := []string{
		`"db_overrides":[]`,
		`"runtime_overrides":[]`,
		`"pending_fields":[]`,
		`"header":[]`,
		`"rules":[]`,
		`"windows":[]`,
		`"webhooks":[]`,
		`"dirs":[]`,
		`"dns_servers":[]`,
		`"no_proxy":[]`,
		`"tracker_subscribe_urls":[]`,
		`"allowed_cidrs":[]`,
		`"blocked_cidrs":[]`,
		`"allowed_peer_ids":[]`,
		`"blocked_peer_ids":[]`,
		`"allowed_client_names":[]`,
		`"blocked_client_names":[]`,
		`"rule_subscribe_urls":[]`,
		`"audio_languages":[]`,
		`"subtitle_languages":[]`,
	}
	for _, emptyToken := range emptyTokens {
		if !strings.Contains(string(defRaw), emptyToken) {
			t.Errorf("default snapshot missing %s", emptyToken)
		}
	}
}

func TestRuntimeConfigStore_PatchKeysAndWebhookZeroDurationRoundTrip(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	dir := t.TempDir()
	yamlBody := `
server:
  secret: "auth-token-01"
`
	h := newTestReloader(t, &yamlBody, nil, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)

	patchObj := map[string]any{
		"server": map[string]any{
			"listen_addr":       "0.0.0.0",
			"listen_port":       6900,
			"secret":            "auth-token-02",
			"cors_allow_origin": "https://panel.example.com",
			"tls_cert":          filepath.Join(dir, "cert.pem"),
			"tls_key":           filepath.Join(dir, "key.pem"),
		},
		"storage": map[string]any{
			"dir":                       filepath.Join(dir, "dl"),
			"temp_dir":                  filepath.Join(dir, "tmp"),
			"disk_buffer_budget":        "128M",
			"disk_block_size":           "1M",
			"duplicate_policy":          "skip",
			"history_max_items":         100,
			"history_max_age_days":      30,
			"history_cleanup_scope":     "all_stopped",
			"history_cleanup_interval":  "2h",
			"disk_space_min_free":       "512M",
			"disk_space_check_interval": "15s",
		},
		"download": map[string]any{
			"max_concurrent_downloads":   8,
			"max_connection_per_server":  8,
			"split":                      8,
			"min_split_size":             "2M",
			"max_overall_download_limit": "20M",
			"max_overall_upload_limit":   "5M",
			"max_download_limit":         "10M",
			"max_upload_limit":           "2M",
			"lowest_speed_limit":         "1K",
			"max_tries":                  6,
			"retry_wait":                 "3s",
			"timeout":                    "45s",
			"connect_timeout":            "15s",
			"user_agent":                 "KakeraTest/1",
			"referer":                    "https://ref.example",
			"header":                     []string{"X-Test: 1"},
			"allow_overwrite":            true,
			"auto_file_renaming":         false,
			"continue":                   false,
			"check_certificate":          false,
			"bt_sequential":              true,
			"seed_ratio":                 1.5,
			"seed_time":                  "10m",
		},
		"log": map[string]any{
			"level":       "debug",
			"format":      "json",
			"file":        filepath.Join(dir, "kakera.log"),
			"max_size":    "20M",
			"max_backups": 5,
		},
		"proxy": map[string]any{
			"all_proxy": "http://u:p@proxy.local:8080",
			"no_proxy":  []string{"localhost", "10.0.0.0/8"},
			"rules": []map[string]any{
				{"kind": "domain_suffix", "pattern": "a.test", "action": "direct"},
				{"kind": "keyword", "pattern": "btest", "action": "proxy", "proxy_url": "http://ru:rp@127.0.0.1:9000"},
			},
		},
		"schedule": map[string]any{
			"enabled":       true,
			"default_limit": "5M",
			"windows": []map[string]any{
				{"days": []string{"monday", "sunday"}, "start": "00:00", "end": "24:00", "limit": "1M"},
			},
		},
		"network": map[string]any{
			"dns_servers":   []string{"1.1.1.1", "8.8.8.8"},
			"doh_url":       "https://dns.example.com/dns-query",
			"ip_preference": "ipv4_first",
			"enable_http3":  true,
		},
		"bt": map[string]any{
			"enabled":                  false,
			"listen_port":              6890,
			"enable_dht":               false,
			"enable_pex":               false,
			"enable_lpd":               true,
			"peer_id_prefix":           "-KK0200-",
			"user_agent":               "Kakera/2.0",
			"tracker_subscribe_urls":   []string{"https://trackers.example.com/list.txt"},
			"tracker_refresh_interval": "12h",
			"anti_leech": map[string]any{
				"enabled":                    true,
				"mode":                       "log_only",
				"ban_ttl":                    "12h",
				"persist_bans":               false,
				"use_builtin_rules":          false,
				"ignore_private_ips":         false,
				"strict_tit_for_tat":         false,
				"stall_upload_pause_enabled": false,
				"stall_upload_timeout":       "5m",
				"stall_upload_min_bytes":     "16M",
				"progress_cheat_enabled":     false,
				"min_torrent_size":           "64M",
				"min_upload_bytes":           "48M",
				"max_unreported_bytes":       "32M",
				"max_progress_diff":          0.25,
				"max_rewind_diff":            0.15,
				"max_upload_ratio":           2.5,
				"allowed_cidrs":              []string{"198.51.100.1/32"},
				"blocked_cidrs":              []string{"203.0.113.0/24"},
				"allowed_peer_ids":           []string{"-UT"},
				"blocked_peer_ids":           []string{"re:^-XL"},
				"allowed_client_names":       []string{"aria2"},
				"blocked_client_names":       []string{"BadClient"},
				"rule_subscribe_urls":        []string{"https://rules.example.com/list.txt"},
				"rule_refresh_interval":      "12h",
			},
		},
		"hooks": map[string]any{
			"on_download_start":       filepath.Join(dir, "start.sh"),
			"on_download_pause":       filepath.Join(dir, "pause.sh"),
			"on_download_stop":        filepath.Join(dir, "stop.sh"),
			"on_download_complete":    filepath.Join(dir, "complete.sh"),
			"on_download_error":       filepath.Join(dir, "error.sh"),
			"on_bt_download_complete": filepath.Join(dir, "bt.sh"),
			"shell_timeout":           "45s",
			"webhooks": []map[string]any{
				{
					"url":             "https://wh.example.com/1",
					"secret":          "wh-sec-1",
					"headers":         map[string]string{"Authorization": "Bearer wh-tok-1", "X-Tag": "v1"},
					"events":          []string{"on-download-complete"},
					"timeout":         "12s",
					"max_retries":     0,
					"retry_base_wait": "3s",
				},
				{
					"url":         "https://wh.example.com/2",
					"max_retries": 3,
				},
				{
					"url": "https://wh.example.com/3",
				},
			},
		},
		"webui": map[string]any{
			"enabled": true,
			"dir":     filepath.Join(dir, "webui"),
		},
		"api": map[string]any{
			"enabled":        true,
			"enable_metrics": false,
			"enable_pprof":   true,
		},
		"compat": map[string]any{
			"aria2": map[string]any{
				"enabled":        true,
				"path_prefix":    "/compat/aria2",
				"secret":         "aria2-sec-02",
				"allow_shutdown": true,
			},
		},
		"extproto": map[string]any{
			"s3": map[string]any{
				"endpoint":          "https://s3.local",
				"region":            "eu-central-1",
				"access_key_id":     "AKIA2",
				"secret_access_key": "s3-sec-2",
				"use_path_style":    true,
				"skip_verify_tls":   true,
			},
			"sftp": map[string]any{
				"known_hosts_file": filepath.Join(dir, "known_hosts"),
				"username":         "sftpuser",
				"password":         "sftp-pw-2",
				"private_key_file": filepath.Join(dir, "id_ed25519"),
				"passphrase":       "sftp-pp-2",
			},
		},
	}
	rawBytes, err := jsonv2.Marshal(patchObj)
	if err != nil {
		t.Fatalf("marshal patchObj: %v", err)
	}
	rawMap := rawPatchFromJSON(t, string(rawBytes))
	sparse, err := flattenConfigPatch(rawMap)
	if err != nil {
		t.Fatalf("flattenConfigPatch: %v", err)
	}
	if sparse.Len() != 117 {
		t.Fatalf("flattened count = %d, want 117", sparse.Len())
	}

	mut, pw, err := store.PatchConfig(context.Background(), rawMap, false, true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("PatchConfig(117 keys): %v", err)
	}
	if !mut.Result.Reloaded {
		t.Errorf("expected Reloaded=true")
	}

	cfgRaw, err := jsonv2.Marshal(mut.Snapshot.Values)
	if err != nil {
		t.Fatalf("marshal snapshot config: %v", err)
	}
	var cfgMap map[string]any
	if err := jsonv2.Unmarshal(cfgRaw, &cfgMap); err != nil {
		t.Fatalf("unmarshal snapshot config: %v", err)
	}
	storageMap := cfgMap["storage"].(map[string]any)
	for _, ro := range []string{"auto_resume", "db_name", "part_suffix", "state_dir"} {
		delete(storageMap, ro)
	}
	echoBytes, _ := jsonv2.Marshal(cfgMap)
	echoMut, pw2, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, string(echoBytes)), false, true)
	if pw2 != nil {
		pw2()
	}
	if err != nil {
		t.Fatalf("echo round-trip PatchConfig failed: %v", err)
	}
	if !echoMut.Snapshot.HasSecret || echoMut.Snapshot.Values.ExtProto.S3.SecretAccessKey != redact.Placeholder {
		t.Errorf("secrets not preserved after redacted echo round-trip")
	}
	if !h.reloader.Snapshot().Config.Server.Secret.EqualString("auth-token-02") {
		t.Errorf("server.secret plaintext changed on redacted echo")
	}
	if !h.reloader.Snapshot().Config.Compat.Aria2.Secret.EqualString("aria2-sec-02") {
		t.Errorf("compat.aria2.secret plaintext changed on redacted echo")
	}
	alDTO := echoMut.Snapshot.Values.BT.AntiLeech
	if alDTO.PersistBans || alDTO.RuleRefreshInterval != "12h0m0s" ||
		!slices.Equal(alDTO.RuleSubscribeURLs, []string{"https://rules.example.com/list.txt"}) {
		t.Errorf("bt.anti_leech Stage 4 round-trip mismatch: %+v", alDTO)
	}

	whs := echoMut.Snapshot.Values.Hooks.Webhooks
	if len(whs) != 3 || whs[0].MaxRetries == nil || *whs[0].MaxRetries != 0 ||
		whs[1].MaxRetries == nil || *whs[1].MaxRetries != 3 ||
		whs[2].MaxRetries != nil {
		t.Errorf("max_retries round-trip mismatch: %+v", whs)
	}

	zeroCfg := config.DefaultConfig()
	zeroCfg.Hooks.Webhooks = []config.WebhookConfig{{
		URL:           "https://wh.example.com/zero-dur",
		Events:        []fsm.HookKind{fsm.HookComplete},
		Timeout:       algebraic.ZeroDuration(),
		RetryBaseWait: algebraic.ZeroDuration(),
	}}
	zeroSnapDTO, err := buildRuntimeConfigSnapshotDTO(&ConfigSnapshot{
		Config:  *zeroCfg,
		Sources: map[string]config.LayerSource{"hooks.webhooks": config.SourceDefault},
	})
	if err != nil {
		t.Fatalf("buildRuntimeConfigSnapshotDTO zero webhook: %v", err)
	}
	whZeroBytes, _ := jsonv2.Marshal(map[string]any{"hooks.webhooks": zeroSnapDTO.Values.Hooks.Webhooks})
	if _, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, string(whZeroBytes)), false, true); err != nil {
		t.Fatalf("zero webhook duration DTO round-trip failed: %v", err)
	}
}

func TestRuntimeConfigStore_FlattenValidationAndSecretSafety(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	h := newTestReloader(t, nil, nil, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)
	const canary = "canary-secret-token-7788"

	badCases := []struct {
		name  string
		patch map[string]jsontext.Value
	}{
		{"nil_map", nil},
		{"empty_map", map[string]jsontext.Value{}},
		{"null_section", map[string]jsontext.Value{"log": jsontext.Value("null")}},
		{"null_leaf", map[string]jsontext.Value{"log.level": jsontext.Value("null")}},
		{"null_nested_leaf", map[string]jsontext.Value{"log": jsontext.Value(`{"level":null}`)}},
		{"empty_known_section", map[string]jsontext.Value{"log": jsontext.Value(`{}`)}},
		{"empty_unknown_section", map[string]jsontext.Value{"bogus": jsontext.Value(`{}`)}},
		{"empty_extproto_sub", map[string]jsontext.Value{"extproto": jsontext.Value(`{"s3":{}}`)}},
		{"non_object_section", map[string]jsontext.Value{"log": jsontext.Value(`"` + canary + `"`)}},
		{"non_object_extproto", map[string]jsontext.Value{"extproto": jsontext.Value(`123`)}},
		{"conflict_2lvl", map[string]jsontext.Value{"log": jsontext.Value(`{"level":"debug"}`), "log.level": jsontext.Value(`"info"`)}},
		{"conflict_3lvl", map[string]jsontext.Value{"extproto": jsontext.Value(`{"s3":{"region":"a"}}`), "extproto.s3.region": jsontext.Value(`"b"`)}},
		{"dup_nested_json_key", map[string]jsontext.Value{"log": jsontext.Value(`{"level":"a","level":"` + canary + `"}`)}},
		{"unknown_key_canary", map[string]jsontext.Value{canary: jsontext.Value(`true`)}},
		{"unknown_nested", map[string]jsontext.Value{"log": jsontext.Value(`{"` + canary + `":"x"}`)}},
		{"empty_segment", map[string]jsontext.Value{"": jsontext.Value(`1`)}},
		{"trailing_dot", map[string]jsontext.Value{"log.": jsontext.Value(`{"level":"info"}`)}},
		{"double_dot", map[string]jsontext.Value{"log..level": jsontext.Value(`"info"`)}},
		{"invalid_json", map[string]jsontext.Value{"log.level": jsontext.Value(`"` + canary)}},
		{"trailing_data", map[string]jsontext.Value{"log.level": jsontext.Value(`"info" "` + canary + `"`)}},
		{"leaf_object_wrong_type", map[string]jsontext.Value{"log.level": jsontext.Value(`{"bad":1}`)}},
		{"read_only_auto_resume", map[string]jsontext.Value{"storage.auto_resume": jsontext.Value(`false`)}},
		{"read_only_db_name", map[string]jsontext.Value{"storage.db_name": jsontext.Value(`"x.db"`)}},
		{"read_only_part_suffix", map[string]jsontext.Value{"storage.part_suffix": jsontext.Value(`".tmp"`)}},
		{"read_only_state_dir", map[string]jsontext.Value{"storage.state_dir": jsontext.Value(`"/tmp/x"`)}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := store.PatchConfig(context.Background(), tc.patch, false, true)
			if !errors.Is(err, api.ErrBadRequest) {
				t.Errorf("err = %v, want api.ErrBadRequest", err)
			}
			if err != nil && strings.Contains(err.Error(), canary) {
				t.Errorf("error leaked canary: %v", err)
			}
		})
	}
}

func TestRuntimeConfigStore_RedactedAmbiguityClearAndPrecedence(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	yamlBody := `
extproto:
  s3:
    secret_access_key: "existing-s3-secret"
hooks:
  webhooks:
    - url: "https://dup.example.com/hook"
      secret: "s1"
    - url: "https://dup.example.com/hook"
      secret: "s2"
`
	env := staticEnv{
		"KAKERA_LOG_LEVEL":          "warn",
		"KAKERA_API_ENABLE_METRICS": "true",
	}
	h := newTestReloader(t, &yamlBody, env, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)

	_, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"server.secret":"[REDACTED]","api.enable_pprof":true}`), false, false)
	if !errors.Is(err, api.ErrBadRequest) {
		t.Errorf("redacted server.secret without secret: err = %v, want ErrBadRequest (400)", err)
	}

	if _, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"extproto.s3.secret_access_key":"[REDACTED]"}`), false, false); err != nil {
		t.Errorf("unchanged S3 [REDACTED] failed: %v", err)
	}

	_, _, err = store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"hooks.webhooks":[{"url":"https://dup.example.com/hook","secret":"[REDACTED]"}]}`), false, false)
	if !errors.Is(err, api.ErrBadRequest) {
		t.Errorf("ambiguous webhook [REDACTED]: err = %v, want ErrBadRequest", err)
	}

	mut, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"extproto.s3.secret_access_key":""}`), false, false)
	if err != nil {
		t.Fatalf("clear S3 secret: %v", err)
	}
	if mut.Snapshot.Values.ExtProto.S3.SecretAccessKey != "" {
		t.Errorf("expected cleared S3 secret, got %q", mut.Snapshot.Values.ExtProto.S3.SecretAccessKey)
	}

	for _, body := range []string{
		`{"api.enable_pprof":true}`,
		`{"server.secret":"new-secret"}`,
	} {
		if _, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, body), false, false); !errors.Is(err, api.ErrForbidden) {
			t.Errorf("unauthed %s: err = %v, want ErrForbidden", body, err)
		}
	}

	_, _, err = store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"log.level":"debug","api.enable_pprof":true}`), false, false)
	if !errors.Is(err, api.ErrConfigLocked) {
		t.Errorf("locked+privileged precedence: err = %v, want ErrConfigLocked (409)", err)
	}

	if _, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"log.level":"debug"}`), true, false); err != nil {
		t.Fatalf("temporary override of env-locked key: %v", err)
	}
	if _, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"log.level":"error"}`), false, false); !errors.Is(err, api.ErrConfigLocked) {
		t.Errorf("shadowed env-locked key permanent patch: err = %v, want ErrConfigLocked", err)
	}

	t1Mut, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"api.enable_metrics":false}`), false, true)
	if err != nil {
		t.Fatalf("tier1 patch: %v", err)
	}
	if !slices.Contains(t1Mut.Snapshot.RuntimeOverrides, "api.enable_metrics") || slices.Contains(t1Mut.Snapshot.DBOverrides, "api.enable_metrics") {
		t.Errorf("tier1 override layer wrong: db=%v rt=%v", t1Mut.Snapshot.DBOverrides, t1Mut.Snapshot.RuntimeOverrides)
	}
}

func TestRuntimeConfigStore_ResetAndReload(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	dir := t.TempDir()
	yamlBody := `
log:
  level: info
`
	env := staticEnv{
		"KAKERA_LOG_FILE": filepath.Join(dir, "env.log"),
	}
	h := newTestReloader(t, &yamlBody, env, nil, map[string]string{
		"log.level":       `"debug"`,
		"log.file":        `"/tmp/db.log"`,
		"log.max_backups": `9`,
	})
	store := newTestRuntimeConfigStore(h.reloader)

	if _, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"log.format":"json"}`), true, false); err != nil {
		t.Fatalf("seed runtime override: %v", err)
	}

	if _, _, err := store.ResetConfig(context.Background(), nil, "all", true); !errors.Is(err, api.ErrBadRequest) {
		t.Errorf("empty keys: err = %v", err)
	}
	if _, _, err := store.ResetConfig(context.Background(), []string{"log.level"}, "bogus", true); !errors.Is(err, api.ErrBadRequest) {
		t.Errorf("bad scope: err = %v", err)
	}
	if _, _, err := store.ResetConfig(context.Background(), []string{"storage.state_dir"}, "all", true); !errors.Is(err, api.ErrBadRequest) {
		t.Errorf("exact read-only: err = %v", err)
	}
	if _, _, err := store.ResetConfig(context.Background(), []string{"nope.key"}, "all", true); !errors.Is(err, api.ErrBadRequest) {
		t.Errorf("unknown key: err = %v", err)
	}

	if _, _, err := store.ResetConfig(context.Background(), []string{"log.file"}, "db", false); err != nil {
		t.Errorf("reset shadowed privileged DB key failed: %v", err)
	}

	hPriv := newTestReloader(t, nil, nil, nil, map[string]string{
		"hooks.on_download_start": fmt.Sprintf("%q", filepath.Join(dir, "hook.sh")),
	})
	if _, _, err := newTestRuntimeConfigStore(hPriv.reloader).ResetConfig(context.Background(), []string{"hooks.on_download_start"}, "db", false); !errors.Is(err, api.ErrForbidden) {
		t.Errorf("reset unshadowed privileged DB key unauthenticated: err = %v, want ErrForbidden", err)
	}

	if _, _, err := store.ResetConfig(context.Background(), []string{"storage.*"}, "db", true); err != nil {
		t.Errorf("wildcard storage.* db reset failed: %v", err)
	}

	updatedYAML := "log:\n  level: warn\n"
	if err := os.WriteFile(h.cfgFile, []byte(updatedYAML), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	if _, _, err := store.ReloadConfig(context.Background(), false, false); err != nil {
		t.Fatalf("reload force=false: %v", err)
	}
	s1, _ := store.GetConfig(context.Background())
	if !slices.Contains(s1.RuntimeOverrides, "log.format") || !slices.Contains(s1.DBOverrides, "log.max_backups") {
		t.Errorf("reload force=false dropped overrides: rt=%v db=%v", s1.RuntimeOverrides, s1.DBOverrides)
	}

	if _, _, err := store.ReloadConfig(context.Background(), true, false); err != nil {
		t.Fatalf("reload force=true (non-privileged runtime override): %v", err)
	}
	s2, _ := store.GetConfig(context.Background())
	if len(s2.RuntimeOverrides) != 0 || !slices.Contains(s2.DBOverrides, "log.max_backups") {
		t.Errorf("reload force=true wrong layers: rt=%v db=%v", s2.RuntimeOverrides, s2.DBOverrides)
	}

	s3, _, err := store.ResetConfig(context.Background(), []string{"log.max_backups"}, "", false)
	if err != nil {
		t.Fatalf("reset default scope: %v", err)
	}
	if slices.Contains(s3.Snapshot.DBOverrides, "log.max_backups") {
		t.Errorf("log.max_backups not cleared: %v", s3.Snapshot.DBOverrides)
	}

	huge := "# " + strings.Repeat("x", config.MaxConfigFileBytes+16) + "\n"
	if err := os.WriteFile(h.cfgFile, []byte(huge), 0o600); err != nil {
		t.Fatalf("write huge yaml: %v", err)
	}
	if _, _, err := store.ReloadConfig(context.Background(), false, true); !errors.Is(err, api.ErrBadRequest) {
		t.Errorf("oversized YAML reload: err = %v, want ErrBadRequest", err)
	}
}

func TestRuntimeConfigStore_LifecycleAndErrorMapping(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	if newRuntimeConfigStore(nil) != nil {
		t.Fatalf("newRuntimeConfigStore(nil) must return untyped nil")
	}
	var zero runtimeConfigStoreAdapter
	if zero.IsValid() {
		t.Fatalf("zero adapter must be invalid")
	}
	if _, err := zero.GetConfig(context.Background()); !errors.Is(err, api.ErrHandlerClosed) {
		t.Errorf("zero GetConfig err = %v", err)
	}

	emptyStore := newRuntimeConfigStore(&reloaderSlot{})
	if _, err := emptyStore.GetConfig(context.Background()); !errors.Is(err, api.ErrHandlerClosed) {
		t.Errorf("empty slot GetConfig = %v", err)
	}
	if _, _, err := emptyStore.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"log.level":"debug"}`), false, false); !errors.Is(err, api.ErrHandlerClosed) {
		t.Errorf("empty slot PatchConfig = %v", err)
	}
	if _, _, err := emptyStore.ResetConfig(context.Background(), []string{"log.level"}, "all", false); !errors.Is(err, api.ErrHandlerClosed) {
		t.Errorf("empty slot ResetConfig = %v", err)
	}
	if _, _, err := emptyStore.ReloadConfig(context.Background(), false, false); !errors.Is(err, api.ErrHandlerClosed) {
		t.Errorf("empty slot ReloadConfig = %v", err)
	}

	h := newTestReloader(t, nil, nil, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)
	h.reloader.Close()
	if _, err := store.GetConfig(context.Background()); !errors.Is(err, api.ErrHandlerClosed) {
		t.Errorf("closed GetConfig = %v", err)
	}
	if _, _, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"log.level":"debug"}`), false, false); !errors.Is(err, api.ErrHandlerClosed) {
		t.Errorf("closed PatchConfig = %v", err)
	}

	if mapRuntimeConfigError(nil) != nil {
		t.Errorf("nil error must stay nil")
	}
	if got := mapRuntimeConfigError(engine.ErrEngineClosed); !errors.Is(got, engine.ErrEngineClosed) {
		t.Errorf("ErrEngineClosed = %v", got)
	}
	status, code, _ := api.MapEngineError(mapRuntimeConfigError(engine.ErrEngineClosed))
	if status != http.StatusServiceUnavailable || code != api.CodeEngineClosed {
		t.Errorf("ErrEngineClosed mapped to %d/%s", status, code)
	}
	assertClosedRuntimeConfigErrorMapping(t)
	for _, tc := range []struct {
		err      error
		want     int
		wantCode string
	}{
		{config.ErrReadOnlyField, http.StatusBadRequest, api.CodeBadRequest},
		{errConfigReadOnly, http.StatusBadRequest, api.CodeBadRequest},
		{config.ErrInvalidConfig, http.StatusBadRequest, api.CodeBadRequest},
		{config.ErrConfigTooLarge, http.StatusBadRequest, api.CodeBadRequest},
		{errConfigLocked, http.StatusConflict, api.CodeConfigLocked},
		{errConfigForbidden, http.StatusForbidden, api.CodeForbidden},
		{fmt.Errorf("save http://user:pw@host/cfg: %w", engine.ErrPermissionDenied), http.StatusForbidden, api.CodePermissionDenied},
		{fmt.Errorf("save http://user:pw@host/cfg: %w", ports.ErrReadOnly), http.StatusForbidden, api.CodePermissionDenied},
		{fmt.Errorf("save http://user:pw@host/cfg: %w", fs.ErrPermission), http.StatusForbidden, api.CodePermissionDenied},
		{context.DeadlineExceeded, http.StatusGatewayTimeout, api.CodeRequestTimeout},
		{context.Canceled, http.StatusRequestTimeout, api.CodeRequestCanceled},
		{errors.New("http://user:pw@host/db"), http.StatusInternalServerError, api.CodeInternalError},
	} {
		mapped := mapRuntimeConfigError(tc.err)
		st, code, msg := api.MapEngineError(mapped)
		if st != tc.want || code != tc.wantCode {
			t.Errorf("%v -> (%d, %q), want (%d, %q)", tc.err, st, code, tc.want, tc.wantCode)
		}
		if strings.Contains(msg, "user:pw") || strings.Contains(mapped.Error(), "user:pw") {
			t.Errorf("mapped error leaked credentials: err=%q msg=%q", mapped.Error(), msg)
		}
	}
}

func assertClosedRuntimeConfigErrorMapping(t *testing.T) {
	t.Helper()
	closedErrs := []error{
		errReloaderClosed,
		httpserver.ErrServerClosed,
		httpserver.ErrServerInvalid,
		api.ErrHandlerClosed,
		api.ErrHandlerInvalid,
		aria2rpc.ErrHandlerClosed,
		aria2rpc.ErrHandlerInvalid,
		qbittorrent.ErrHandlerClosed,
		qbittorrent.ErrHandlerInvalid,
		transmission.ErrHandlerClosed,
		transmission.ErrHandlerInvalid,
		sys.ErrSchedulerClosed,
		sys.ErrRouterClosed,
		sys.ErrInvalidDNSResolver,
		bt.ErrEngineClosed,
		bt.ErrInvalidEngine,
		extproto.ErrEngineClosed,
		extproto.ErrInvalidEngine,
		hook.ErrDispatcherClosed,
		hook.ErrInvalidDispatcher,
	}
	for _, closedErr := range closedErrs {
		for _, candidate := range []error{closedErr, fmt.Errorf("wrapped: %w", closedErr)} {
			mapped := mapRuntimeConfigError(candidate)
			st, c, _ := api.MapEngineError(mapped)
			if st != http.StatusServiceUnavailable || c != api.CodeServiceUnavailable {
				t.Errorf("%v mapped to %d/%s, want 503/%s", candidate, st, c, api.CodeServiceUnavailable)
			}
			compatMapped := mapCompatConfigError(candidate)
			if !errors.Is(compatMapped, compat.ErrConfigBridgeClosed) {
				t.Errorf("mapCompatConfigError(%v) = %v, want compat.ErrConfigBridgeClosed", candidate, compatMapped)
			}
		}
	}
}

type onSaveRuntimeConfigRepo struct {
	runtimeConfigRepo
	onSave func()
}

func (r *onSaveRuntimeConfigRepo) SaveRuntimeConfig(ctx context.Context, entries map[string]string, updatedAt time.Time) error {
	err := r.runtimeConfigRepo.SaveRuntimeConfig(ctx, entries, updatedAt)
	if err == nil && r.onSave != nil {
		r.onSave()
	}
	return err
}

func TestRuntimeConfigStore_PostWriteOnPartialCommitError(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	rawDNS, err := config.DefaultConfig().NewDNSResolver()
	if err != nil {
		t.Fatalf("NewDNSResolver: %v", err)
	}
	defer func() { _ = rawDNS.Close() }()
	proxy, err := newSwappableProxyRouter(config.DefaultConfig(), rawDNS)
	if err != nil {
		t.Fatalf("proxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	yamlBody := "server:\n  listen_addr: \"127.0.0.1\"\n  listen_port: 0\n  secret: \"tok\"\nbt:\n  enabled: false\napi:\n  enabled: true\n"
	fx := startEntryDaemon(t, yamlBody, nil, true)
	fx.daemon.reloader.mu.Lock()
	origProxy := fx.daemon.reloader.proxyWrapper
	origStore := fx.daemon.reloader.store
	fx.daemon.reloader.proxyWrapper = proxy
	fx.daemon.reloader.store = &onSaveRuntimeConfigRepo{
		runtimeConfigRepo: origStore,
		onSave:            func() { _ = proxy.Close() },
	}
	fx.daemon.reloader.mu.Unlock()
	t.Cleanup(func() {
		fx.daemon.reloader.mu.Lock()
		fx.daemon.reloader.proxyWrapper = origProxy
		fx.daemon.reloader.store = origStore
		fx.daemon.reloader.mu.Unlock()
	})

	store := newTestRuntimeConfigStore(fx.daemon.reloader)
	_, pw, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"api":{"enabled":false},"proxy":{"no_proxy":["example.com"]}}`), false, true)
	if !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("expected ErrHandlerClosed on closed proxyWrapper, got %v", err)
	}
	if pw == nil {
		t.Fatalf("expected non-nil PostWrite on partial-commit error")
	}
	pw()
}

func TestRuntimeConfigStore_LiveDaemonToggleAndRebind(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	yamlBody := `
server:
  listen_addr: "127.0.0.1"
  listen_port: 0
  secret: "live-tok-01"
bt:
  enabled: false
api:
  enabled: true
`
	fx := startEntryDaemon(t, yamlBody, nil, true)
	baseURL := "http://" + fx.daemon.addr

	doReq := func(method, url, body string) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(context.Background(), method, url, rdr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer live-tok-01")
		resp, err := fx.client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, url, err)
		}
		return resp
	}

	verResp := doReq(http.MethodGet, baseURL+"/kakera/api/v1/version", "")
	verBytes, _ := io.ReadAll(verResp.Body)
	_ = verResp.Body.Close()
	if verResp.StatusCode != http.StatusOK {
		t.Fatalf("version status = %d", verResp.StatusCode)
	}
	var ver api.VersionResponse
	if err := jsonv2.Unmarshal(verBytes, &ver); err != nil {
		t.Fatalf("unmarshal version: %v", err)
	}
	if !slices.Contains(ver.Features, "runtime-config") || !slices.Contains(ver.Features, "config-reload") {
		t.Fatalf("missing version flags: %v", ver.Features)
	}

	disResp := doReq(http.MethodPatch, baseURL+"/kakera/api/v1/config", `{"patch":{"api":{"enabled":false}}}`)
	disBytes, _ := io.ReadAll(disResp.Body)
	_ = disResp.Body.Close()
	if disResp.StatusCode != http.StatusOK {
		t.Fatalf("disable api status = %d, want 200 (body=%s)", disResp.StatusCode, disBytes)
	}

	goneResp := doReq(http.MethodGet, baseURL+"/kakera/api/v1/config", "")
	_ = goneResp.Body.Close()
	if goneResp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled GET status = %d, want 404", goneResp.StatusCode)
	}

	if _, err := fx.daemon.reloader.ApplyPatch(context.Background(), makeSparse(t, map[string]any{"api.enabled": true}), false, true); err != nil {
		t.Fatalf("re-enable api: %v", err)
	}
	backResp := doReq(http.MethodGet, baseURL+"/kakera/api/v1/config", "")
	backBytes, _ := io.ReadAll(backResp.Body)
	_ = backResp.Body.Close()
	if backResp.StatusCode != http.StatusOK {
		t.Fatalf("re-enabled GET status = %d, want 200 (body=%s)", backResp.StatusCode, backBytes)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	nextPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	rebindResp := doReq(http.MethodPatch, baseURL+"/kakera/api/v1/config", fmt.Sprintf(`{"patch":{"server":{"listen_port":%d}}}`, nextPort))
	rebindBytes, _ := io.ReadAll(rebindResp.Body)
	_ = rebindResp.Body.Close()
	if rebindResp.StatusCode != http.StatusOK {
		t.Fatalf("rebind status = %d, want 200 (body=%s)", rebindResp.StatusCode, rebindBytes)
	}
}

func TestRuntimeConfigStore_RestartPersistence(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	root := t.TempDir()
	sfs := osfs.NewScopedFS()
	stateDir, err := osfs.ResolveLocalDir(root)
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	dbDest, err := pathalg.ParseLocalRootedDestFor(config.DefaultDBName, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	st, err := sqlite.Open(context.Background(), sqlite.Config{FS: sfs, Dir: stateDir, DBName: dbDest})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgFile := filepath.Join(root, "kakera.yaml")
	if err := os.WriteFile(cfgFile, []byte("server:\n  secret: \"boot-sec\"\n"), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	openReloader := func() *configReloader {
		t.Helper()
		boot, err := bootstrapLayeredConfig(sfs, nil, &cli.ServeFlags{ConfigPath: algebraic.Some(cfgFile)})
		if err != nil {
			t.Fatalf("bootstrapLayeredConfig: %v", err)
		}
		dbLayer, active, err := loadAndResolveWithDB(context.Background(), st, boot)
		if err != nil {
			t.Fatalf("loadAndResolveWithDB: %v", err)
		}
		stderr := &lockedBuffer{}
		logger, logCtrl, err := setupReloadableLogger(sfs, active.Config.Log, stderr)
		if err != nil {
			t.Fatalf("setupReloadableLogger: %v", err)
		}
		t.Cleanup(func() { _ = logCtrl.Close() })
		r, err := newConfigReloader(reloaderDeps{
			sfs:       sfs,
			store:     st,
			clk:       stubClock{now: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)},
			cfgPath:   boot.cfgPath,
			stderr:    stderr,
			logger:    logger,
			logCtrl:   logCtrl,
			boundAddr: "127.0.0.1:6800",
			yamlLayer: boot.yamlLayer,
			dbLayer:   dbLayer,
			envLayer:  boot.envLayer,
			cliLayer:  boot.cliLayer,
			active:    active,
		})
		if err != nil {
			t.Fatalf("newConfigReloader: %v", err)
		}
		return r
	}

	r1 := openReloader()
	store1 := newTestRuntimeConfigStore(r1)
	if _, _, err := store1.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"log":{"level":"debug"},
		"extproto":{"s3":{"secret_access_key":"persisted-s3-secret"}},
		"api":{"enable_metrics":false}
	}`), false, true); err != nil {
		t.Fatalf("patch r1: %v", err)
	}
	if _, _, err := store1.PatchConfig(context.Background(), rawPatchFromJSON(t, `{"log":{"format":"json"}}`), true, true); err != nil {
		t.Fatalf("temp patch r1: %v", err)
	}
	r1.Close()

	r2 := openReloader()
	defer r2.Close()
	snap2 := r2.Snapshot()
	if snap2.Config.Log.Level != "debug" {
		t.Errorf("Tier 2 log.level = %q, want debug", snap2.Config.Log.Level)
	}
	if !snap2.Config.ExtProto.S3.SecretAccessKey.EqualString("persisted-s3-secret") {
		t.Errorf("Tier 2 S3 secret did not persist across restart")
	}
	if !snap2.Config.API.EnableMetrics {
		t.Errorf("Tier 1 api.enable_metrics should restore to default true on restart")
	}
	if snap2.Config.Log.Format != config.DefaultLogFormat {
		t.Errorf("temporary log.format = %q, want default %q", snap2.Config.Log.Format, config.DefaultLogFormat)
	}
}

func TestRuntimeConfigStore_AutomationPatchResetAndPrivilegedGuard(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// Unauthenticated caller patching privileged automation.watch.dirs must fail closed with 403.
	hNoSecret := newTestReloader(t, nil, nil, nil, nil)
	storeNoSecret := newTestRuntimeConfigStore(hNoSecret.reloader)
	_, pw, err := storeNoSecret.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"automation.watch.dirs": [{"id": "main", "path": "/watch/main"}]
	}`), false, false)
	if pw != nil {
		pw()
	}
	if !errors.Is(err, api.ErrForbidden) {
		t.Fatalf("PatchConfig(automation.watch.dirs unauthenticated) err = %v, want api.ErrForbidden", err)
	}

	// Non-privileged Tier 2 automation fields can still be patched unauthenticated.
	mutT2, pw, err := storeNoSecret.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"automation.enabled": true,
		"automation.watch.settle_delay": "0s",
		"automation.rss.default_interval": "10m",
		"automation.rss.min_interval": "2m"
	}`), false, false)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("PatchConfig(tier2 automation): %v", err)
	}
	if !mutT2.Result.Reloaded || !mutT2.Snapshot.Values.Automation.Enabled ||
		mutT2.Snapshot.Values.Automation.Watch.SettleDelay != "0s" ||
		mutT2.Snapshot.Values.Automation.RSS.DefaultInterval != "10m0s" ||
		mutT2.Snapshot.Values.Automation.RSS.MinInterval != "2m0s" {
		t.Fatalf("unexpected tier2 automation mutation: %+v", mutT2)
	}

	// Authenticated caller can patch and reset all 14 automation keys (including Tier 1 privileged watch.dirs).
	yamlBody := "server:\n  secret: \"auto-secret-01\"\n"
	h := newTestReloader(t, &yamlBody, nil, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)

	mut, pw, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"automation": {
			"enabled": true,
			"watch": {
				"enabled": true,
				"poll_interval": "5s",
				"settle_delay": "0s",
				"max_file_size": "16M",
				"dirs": [
					{
						"id": "anime-1",
						"path": "/watch/anime",
						"enabled": true,
						"recursive": true,
						"map_subdirs_to_category": true,
						"auto_create_category": true,
						"category": "anime",
						"tags": ["pt", "4k"],
						"save_dir": "/dl/anime",
						"paused": true,
						"on_success": "move",
						"on_error": "keep",
						"patterns": [".torrent", ".magnet"]
					}
				]
			},
			"rss": {
				"enabled": true,
				"default_interval": "20m",
				"min_interval": "2m",
				"fetch_timeout": "45s",
				"max_feed_bytes": "8M",
				"max_concurrent_fetches": 6,
				"max_items_per_feed": 500,
				"seen_retention_days": 180
			}
		}
	}`), false, true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("PatchConfig(all 14 automation keys): %v", err)
	}
	if len(mut.Result.Applied) != 14 {
		t.Fatalf("Applied len = %d (%v), want 14", len(mut.Result.Applied), mut.Result.Applied)
	}
	if !slices.Contains(mut.Snapshot.RuntimeOverrides, "automation.watch.dirs") ||
		slices.Contains(mut.Snapshot.DBOverrides, "automation.watch.dirs") {
		t.Fatalf("automation.watch.dirs must be Tier 1 runtime override only: db=%v rt=%v",
			mut.Snapshot.DBOverrides, mut.Snapshot.RuntimeOverrides)
	}
	if len(mut.Snapshot.Values.Automation.Watch.Dirs) != 1 {
		t.Fatalf("Watch.Dirs len = %d, want 1", len(mut.Snapshot.Values.Automation.Watch.Dirs))
	}
	wd := mut.Snapshot.Values.Automation.Watch.Dirs[0]
	if wd.ID != "anime-1" || wd.Path != "/watch/anime" || !wd.Recursive || !wd.MapSubdirsToCategory ||
		!wd.AutoCreateCategory || wd.Category != "anime" || !slices.Equal(wd.Tags, []string{"pt", "4k"}) ||
		wd.SaveDir != "/dl/anime" || !wd.Paused || wd.OnSuccess != "move" || wd.OnError != "keep" ||
		!slices.Equal(wd.Patterns, []string{".torrent", ".magnet"}) {
		t.Fatalf("Watch.Dirs[0] mismatch: %+v", wd)
	}

	// Resetting automation.* reverts all 14 keys to defaults.
	resetMut, pw, err := store.ResetConfig(context.Background(), []string{"automation.*"}, "all", true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("ResetConfig(automation.*): %v", err)
	}
	if resetMut.Snapshot.Values.Automation.Enabled ||
		len(resetMut.Snapshot.Values.Automation.Watch.Dirs) != 0 ||
		resetMut.Snapshot.Values.Automation.RSS.DefaultInterval != "15m0s" {
		t.Fatalf("unexpected automation state after reset: %+v", resetMut.Snapshot.Values.Automation)
	}
}

func TestRuntimeConfigStore_StreamingAndNetworkAuthPatchResetAndPrivilegedGuard(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// Unauthenticated caller patching privileged network.cookies_file or network.netrc_path must return 403.
	hNoSecret := newTestReloader(t, nil, nil, nil, nil)
	storeNoSecret := newTestRuntimeConfigStore(hNoSecret.reloader)
	for _, privPatch := range []string{
		`{"network.cookies_file": "/etc/kakera/cookies.txt"}`,
		`{"network.netrc_path": "/etc/kakera/.netrc"}`,
	} {
		_, pw, err := storeNoSecret.PatchConfig(context.Background(), rawPatchFromJSON(t, privPatch), false, false)
		if pw != nil {
			pw()
		}
		if !errors.Is(err, api.ErrForbidden) {
			t.Fatalf("PatchConfig(%s unauthenticated) err = %v, want api.ErrForbidden", privPatch, err)
		}
	}

	// Non-privileged Tier 2 fields (network.netrc_enabled + all 8 streaming.*) work unauthenticated.
	mutT2, pw, err := storeNoSecret.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"network": {"netrc_enabled": true},
		"streaming": {
			"dash_enabled": false,
			"track_selection": "all",
			"audio_languages": ["en", "ja"],
			"subtitle_languages": ["zh-CN"],
			"hls_live_max_duration": "2h",
			"hls_live_max_bytes": "4G",
			"hls_live_stall_timeout": "15s",
			"hls_live_from_start": true
		}
	}`), false, false)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("PatchConfig(tier2 streaming + netrc_enabled): %v", err)
	}
	if len(mutT2.Result.Applied) != 9 || !mutT2.Snapshot.Values.Network.NetrcEnabled {
		t.Fatalf("unexpected tier2 streaming/network mutation: applied=%v net=%+v", mutT2.Result.Applied, mutT2.Snapshot.Values.Network)
	}
	stDTO := mutT2.Snapshot.Values.Streaming
	if stDTO.DASHEnabled || stDTO.TrackSelection != "all" ||
		!slices.Equal(stDTO.AudioLanguages, []string{"en", "ja"}) ||
		!slices.Equal(stDTO.SubtitleLanguages, []string{"zh-CN"}) ||
		stDTO.HLSLiveMaxDuration != "2h0m0s" || stDTO.HLSLiveMaxBytes != "4294967296" ||
		stDTO.HLSLiveStallTimeout != "15s" || !stDTO.HLSLiveFromStart {
		t.Fatalf("unexpected streaming DTO: %+v", stDTO)
	}
	if !slices.Contains(mutT2.Snapshot.DBOverrides, "streaming.track_selection") ||
		slices.Contains(mutT2.Snapshot.RuntimeOverrides, "streaming.track_selection") {
		t.Fatalf("streaming.track_selection must persist as Tier 2 DB override: db=%v rt=%v",
			mutT2.Snapshot.DBOverrides, mutT2.Snapshot.RuntimeOverrides)
	}

	// Authenticated caller can persist all 11 fields and reset them back to defaults.
	yamlBody := "server:\n  secret: \"stream-secret-01\"\n"
	h := newTestReloader(t, &yamlBody, nil, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)
	mutAll, pw, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"network": {
			"cookies_file": "/etc/kakera/cookies.txt",
			"netrc_enabled": true,
			"netrc_path": "/etc/kakera/.netrc"
		},
		"streaming": {
			"dash_enabled": false,
			"track_selection": "video_only",
			"audio_languages": ["en"],
			"subtitle_languages": ["*"],
			"hls_live_max_duration": "30m",
			"hls_live_max_bytes": "512M",
			"hls_live_stall_timeout": "20s",
			"hls_live_from_start": true
		}
	}`), false, true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("PatchConfig(all 11 network auth + streaming): %v", err)
	}
	if len(mutAll.Result.Applied) != 11 ||
		mutAll.Snapshot.Values.Network.CookiesFile != "/etc/kakera/cookies.txt" ||
		mutAll.Snapshot.Values.Network.NetrcPath != "/etc/kakera/.netrc" {
		t.Fatalf("unexpected full mutation: applied=%v net=%+v", mutAll.Result.Applied, mutAll.Snapshot.Values.Network)
	}
	if !slices.Contains(mutAll.Snapshot.DBOverrides, "network.cookies_file") ||
		!slices.Contains(mutAll.Snapshot.DBOverrides, "network.netrc_path") {
		t.Fatalf("privileged Tier 2 network paths must persist to DBOverrides: %v", mutAll.Snapshot.DBOverrides)
	}

	resetMut, pw, err := store.ResetConfig(context.Background(), []string{"network.*", "streaming.*"}, "all", true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("ResetConfig(network.*, streaming.*): %v", err)
	}
	if resetMut.Snapshot.Values.Network.CookiesFile != "" ||
		resetMut.Snapshot.Values.Network.NetrcEnabled ||
		resetMut.Snapshot.Values.Network.NetrcPath != "" ||
		!resetMut.Snapshot.Values.Streaming.DASHEnabled ||
		resetMut.Snapshot.Values.Streaming.TrackSelection != "default" ||
		len(resetMut.Snapshot.Values.Streaming.AudioLanguages) != 0 ||
		len(resetMut.Snapshot.Values.Streaming.SubtitleLanguages) != 0 ||
		resetMut.Snapshot.Values.Streaming.HLSLiveMaxDuration != "0s" ||
		resetMut.Snapshot.Values.Streaming.HLSLiveMaxBytes != "0" ||
		resetMut.Snapshot.Values.Streaming.HLSLiveStallTimeout != "1m0s" ||
		resetMut.Snapshot.Values.Streaming.HLSLiveFromStart {
		t.Fatalf("unexpected state after reset: net=%+v stream=%+v",
			resetMut.Snapshot.Values.Network, resetMut.Snapshot.Values.Streaming)
	}
}

func TestRuntimeConfigStore_RelocatePrivilegedGuardAndTier2Scalars(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// Unauthenticated caller patching privileged automation.relocate.rules must fail closed with 403.
	hNoSecret := newTestReloader(t, nil, nil, nil, nil)
	storeNoSecret := newTestRuntimeConfigStore(hNoSecret.reloader)
	_, pw, err := storeNoSecret.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"automation.relocate.rules": [
			{
				"id": "r1",
				"match": {"source_prefixes": ["/downloads"]},
				"locators": [{"type": "local_scan", "roots": ["/library"]}]
			}
		]
	}`), false, false)
	if pw != nil {
		pw()
	}
	if !errors.Is(err, api.ErrForbidden) {
		t.Fatalf("PatchConfig(automation.relocate.rules unauthenticated) err = %v, want api.ErrForbidden", err)
	}

	// Non-privileged Tier 2 automation.relocate.* scalar fields work unauthenticated and persist to DBOverrides.
	mutT2, pw, err := storeNoSecret.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"automation": {
			"relocate": {
				"enabled": true,
				"poll_interval": "30s",
				"event_debounce": "5s",
				"settle_delay": "10s",
				"http_timeout": "20s",
				"max_response_bytes": "8M",
				"history_retention_days": 120
			}
		}
	}`), false, false)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("PatchConfig(tier2 relocate scalars): %v", err)
	}
	rel := mutT2.Snapshot.Values.Automation.Relocate
	if len(mutT2.Result.Applied) != 7 || !rel.Enabled ||
		rel.PollInterval != "30s" || rel.EventDebounce != "5s" || rel.SettleDelay != "10s" ||
		rel.HTTPTimeout != "20s" || rel.MaxResponseBytes != "8388608" || rel.HistoryRetentionDays != 120 {
		t.Fatalf("unexpected tier2 relocate mutation: applied=%v rel=%+v", mutT2.Result.Applied, rel)
	}
	if !slices.Contains(mutT2.Snapshot.DBOverrides, "automation.relocate.poll_interval") ||
		slices.Contains(mutT2.Snapshot.RuntimeOverrides, "automation.relocate.poll_interval") {
		t.Fatalf("relocate scalars must persist to DBOverrides: db=%v rt=%v",
			mutT2.Snapshot.DBOverrides, mutT2.Snapshot.RuntimeOverrides)
	}
}

func TestRuntimeConfigStore_RelocateRulesRedactEchoAndReset(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// Authenticated caller patches all 8 relocate fields including a sensitive HTTP header in rules.
	yamlBody := "server:\n  secret: \"relocate-secret-01\"\n"
	h := newTestReloader(t, &yamlBody, nil, nil, nil)
	store := newTestRuntimeConfigStore(h.reloader)

	mutAll, pw, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, `{
		"automation": {
			"relocate": {
				"enabled": true,
				"poll_interval": "25s",
				"event_debounce": "3s",
				"settle_delay": "5s",
				"http_timeout": "25s",
				"max_response_bytes": "6M",
				"history_retention_days": 60,
				"rules": [
					{
						"id": "catalog-sync",
						"enabled": true,
						"match": {
							"source_prefixes": ["/downloads/media"],
							"categories": ["media"]
						},
						"locators": [
							{
								"type": "http_json",
								"url": "https://catalog.example.com/v1/lookup",
								"method": "GET",
								"headers": {
									"Authorization": "Bearer super-secret-relocate-99",
									"X-Source": "v1"
								},
								"header_env": {
									"X-API-Key": "KAKERA_RELOCATE_SECRET_API"
								},
								"extract_spec": {
									"items_path": "items",
									"extract": [{"path": "path"}]
								},
								"path_maps": [{"from": "/remote", "to": "/mnt/media"}]
							}
						],
						"action": {
							"dry_run": false
						}
					}
				]
			}
		}
	}`), false, true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("PatchConfig(all 8 relocate fields): %v", err)
	}
	if len(mutAll.Result.Applied) != 8 ||
		!slices.Contains(mutAll.Snapshot.DBOverrides, "automation.relocate.rules") ||
		slices.Contains(mutAll.Snapshot.RuntimeOverrides, "automation.relocate.rules") {
		t.Fatalf("unexpected relocate apply/tier: applied=%v db=%v rt=%v",
			mutAll.Result.Applied, mutAll.Snapshot.DBOverrides, mutAll.Snapshot.RuntimeOverrides)
	}
	rawSnap, _ := jsonv2.Marshal(mutAll.Snapshot)
	if strings.Contains(string(rawSnap), "super-secret-relocate-99") {
		t.Fatalf("snapshot leaked plaintext relocate header secret")
	}
	gotLoc := mutAll.Snapshot.Values.Automation.Relocate.Rules[0].Locators[0]
	if gotLoc.Headers["Authorization"] != redact.Placeholder ||
		gotLoc.Headers["X-Source"] != "v1" ||
		gotLoc.HeaderEnv["X-API-Key"] != "KAKERA_RELOCATE_SECRET_API" {
		t.Fatalf("unexpected redacted relocate locator DTO: %+v", gotLoc)
	}
	assertActiveRelocateAuth := func(ctx string) {
		t.Helper()
		if got := h.reloader.Snapshot().Config.Automation.Relocate.Rules[0].Locators[0].Headers["Authorization"]; got != "Bearer super-secret-relocate-99" {
			t.Fatalf("%s: active secret mismatch: got %q", ctx, got)
		}
	}
	assertActiveRelocateAuth("initial patch")

	// Echoing the redacted rule DTO back while editing non-secret fields preserves the active secret.
	echoRules := mutAll.Snapshot.Values.Automation.Relocate.Rules
	echoRules[0].Locators[0].Headers["X-Source"] = "v2"
	echoRules[0].Action.DryRun = true
	echoBytes, err := jsonv2.Marshal(map[string]any{"automation.relocate.rules": echoRules})
	if err != nil {
		t.Fatalf("marshal echo rules: %v", err)
	}
	mutEcho, pw, err := store.PatchConfig(context.Background(), rawPatchFromJSON(t, string(echoBytes)), false, true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("redacted relocate rules echo round-trip failed: %v", err)
	}
	echoed := mutEcho.Snapshot.Values.Automation.Relocate.Rules[0]
	if echoed.Locators[0].Headers["X-Source"] != "v2" ||
		echoed.Locators[0].Headers["Authorization"] != redact.Placeholder ||
		!echoed.Action.DryRun {
		t.Fatalf("unexpected echoed relocate DTO: %+v", echoed)
	}
	assertActiveRelocateAuth("echo round-trip")

	// Renaming the rule ID while leaving [REDACTED] must fail closed with ErrBadRequest without corrupting active secret.
	echoRules[0].ID = "renamed-rule"
	badEchoBytes, err := jsonv2.Marshal(map[string]any{"automation.relocate.rules": echoRules})
	if err != nil {
		t.Fatalf("marshal bad echo rules: %v", err)
	}
	_, pw, err = store.PatchConfig(context.Background(), rawPatchFromJSON(t, string(badEchoBytes)), false, true)
	if pw != nil {
		pw()
	}
	if !errors.Is(err, api.ErrBadRequest) {
		t.Fatalf("renamed rule with [REDACTED] err = %v, want api.ErrBadRequest", err)
	}
	assertActiveRelocateAuth("after rejected rename")

	// Resetting automation.relocate.* reverts all 8 fields cleanly to defaults.
	resetMut, pw, err := store.ResetConfig(context.Background(), []string{"automation.relocate.*"}, "all", true)
	if pw != nil {
		pw()
	}
	if err != nil {
		t.Fatalf("ResetConfig(automation.relocate.*): %v", err)
	}
	relAfter := resetMut.Snapshot.Values.Automation.Relocate
	if relAfter.Enabled || relAfter.PollInterval != "15s" || relAfter.EventDebounce != "2s" ||
		relAfter.SettleDelay != "0s" || relAfter.HTTPTimeout != "15s" ||
		relAfter.MaxResponseBytes != "4194304" || relAfter.HistoryRetentionDays != 90 ||
		len(relAfter.Rules) != 0 {
		t.Fatalf("unexpected relocate state after reset: %+v", relAfter)
	}
}
