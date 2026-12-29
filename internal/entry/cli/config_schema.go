package cli

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

const downloadHeaderConfigKey = "download.header"

//kakera:failclosed
type ConfigValueKind uint8

const (
	ConfigValueInvalid ConfigValueKind = iota
	ConfigValueString
	ConfigValueBool
	ConfigValueInt
	ConfigValueFloat
	ConfigValueStringSlice
	ConfigValueJSON
)

func (k ConfigValueKind) IsValid() bool {
	switch k {
	case ConfigValueString,
		ConfigValueBool,
		ConfigValueInt,
		ConfigValueFloat,
		ConfigValueStringSlice,
		ConfigValueJSON:
		return true
	default:
		return false
	}
}

func (k ConfigValueKind) String() string {
	switch k {
	case ConfigValueString:
		return "string"
	case ConfigValueBool:
		return "bool"
	case ConfigValueInt:
		return "int"
	case ConfigValueFloat:
		return "float"
	case ConfigValueStringSlice:
		return "string_slice"
	case ConfigValueJSON:
		return "json"
	default:
		return "invalid"
	}
}

type ConfigSecretKind uint8

const (
	ConfigSecretNone ConfigSecretKind = iota
	ConfigSecretScalar
	ConfigSecretComposite
)

func (k ConfigSecretKind) IsValid() bool {
	return k >= ConfigSecretNone && k <= ConfigSecretComposite
}

func (k ConfigSecretKind) String() string {
	switch k {
	case ConfigSecretNone:
		return "none"
	case ConfigSecretScalar:
		return "scalar"
	case ConfigSecretComposite:
		return "composite"
	default:
		return "invalid"
	}
}

type RuntimeConfigFieldMeta struct {
	Key        string
	Kind       ConfigValueKind
	HasSecret  bool
	SecretKind ConfigSecretKind
}

func AllRuntimeConfigFieldMeta() []RuntimeConfigFieldMeta {
	return []RuntimeConfigFieldMeta{
		{Key: "api.enable_metrics", Kind: ConfigValueBool},
		{Key: "api.enable_pprof", Kind: ConfigValueBool},
		{Key: "api.enabled", Kind: ConfigValueBool},

		{Key: "automation.enabled", Kind: ConfigValueBool},
		{Key: "automation.relocate.enabled", Kind: ConfigValueBool},
		{Key: "automation.relocate.event_debounce", Kind: ConfigValueString},
		{Key: "automation.relocate.history_retention_days", Kind: ConfigValueInt},
		{Key: "automation.relocate.http_timeout", Kind: ConfigValueString},
		{Key: "automation.relocate.max_response_bytes", Kind: ConfigValueString},
		{Key: "automation.relocate.poll_interval", Kind: ConfigValueString},
		{Key: "automation.relocate.rules", Kind: ConfigValueJSON, HasSecret: true, SecretKind: ConfigSecretComposite},
		{Key: "automation.relocate.settle_delay", Kind: ConfigValueString},
		{Key: "automation.rss.default_interval", Kind: ConfigValueString},
		{Key: "automation.rss.enabled", Kind: ConfigValueBool},
		{Key: "automation.rss.fetch_timeout", Kind: ConfigValueString},
		{Key: "automation.rss.max_concurrent_fetches", Kind: ConfigValueInt},
		{Key: "automation.rss.max_feed_bytes", Kind: ConfigValueString},
		{Key: "automation.rss.max_items_per_feed", Kind: ConfigValueInt},
		{Key: "automation.rss.min_interval", Kind: ConfigValueString},
		{Key: "automation.rss.seen_retention_days", Kind: ConfigValueInt},
		{Key: "automation.watch.dirs", Kind: ConfigValueJSON},
		{Key: "automation.watch.enabled", Kind: ConfigValueBool},
		{Key: "automation.watch.max_file_size", Kind: ConfigValueString},
		{Key: "automation.watch.poll_interval", Kind: ConfigValueString},
		{Key: "automation.watch.settle_delay", Kind: ConfigValueString},

		{Key: "bt.anti_leech.allowed_cidrs", Kind: ConfigValueStringSlice},
		{Key: "bt.anti_leech.allowed_client_names", Kind: ConfigValueStringSlice},
		{Key: "bt.anti_leech.allowed_peer_ids", Kind: ConfigValueStringSlice},
		{Key: "bt.anti_leech.ban_ttl", Kind: ConfigValueString},
		{Key: "bt.anti_leech.blocked_cidrs", Kind: ConfigValueStringSlice},
		{Key: "bt.anti_leech.blocked_client_names", Kind: ConfigValueStringSlice},
		{Key: "bt.anti_leech.blocked_peer_ids", Kind: ConfigValueStringSlice},
		{Key: "bt.anti_leech.enabled", Kind: ConfigValueBool},
		{Key: "bt.anti_leech.ignore_private_ips", Kind: ConfigValueBool},
		{Key: "bt.anti_leech.max_progress_diff", Kind: ConfigValueFloat},
		{Key: "bt.anti_leech.max_rewind_diff", Kind: ConfigValueFloat},
		{Key: "bt.anti_leech.max_unreported_bytes", Kind: ConfigValueString},
		{Key: "bt.anti_leech.max_upload_ratio", Kind: ConfigValueFloat},
		{Key: "bt.anti_leech.min_torrent_size", Kind: ConfigValueString},
		{Key: "bt.anti_leech.min_upload_bytes", Kind: ConfigValueString},
		{Key: "bt.anti_leech.mode", Kind: ConfigValueString},
		{Key: "bt.anti_leech.persist_bans", Kind: ConfigValueBool},
		{Key: "bt.anti_leech.progress_cheat_enabled", Kind: ConfigValueBool},
		{Key: "bt.anti_leech.rule_refresh_interval", Kind: ConfigValueString},
		{Key: "bt.anti_leech.rule_subscribe_urls", Kind: ConfigValueStringSlice},
		{Key: "bt.anti_leech.stall_upload_min_bytes", Kind: ConfigValueString},
		{Key: "bt.anti_leech.stall_upload_pause_enabled", Kind: ConfigValueBool},
		{Key: "bt.anti_leech.stall_upload_timeout", Kind: ConfigValueString},
		{Key: "bt.anti_leech.strict_tit_for_tat", Kind: ConfigValueBool},
		{Key: "bt.anti_leech.use_builtin_rules", Kind: ConfigValueBool},
		{Key: "bt.enable_dht", Kind: ConfigValueBool},
		{Key: "bt.enable_lpd", Kind: ConfigValueBool},
		{Key: "bt.enable_pex", Kind: ConfigValueBool},
		{Key: "bt.enable_port_forwarding", Kind: ConfigValueBool},
		{Key: "bt.enabled", Kind: ConfigValueBool},
		{Key: "bt.listen_port", Kind: ConfigValueInt},
		{Key: "bt.peer_id_prefix", Kind: ConfigValueString},
		{Key: "bt.tracker_refresh_interval", Kind: ConfigValueString},
		{Key: "bt.tracker_subscribe_urls", Kind: ConfigValueStringSlice},
		{Key: "bt.user_agent", Kind: ConfigValueString},

		{Key: "compat.aria2.allow_shutdown", Kind: ConfigValueBool},
		{Key: "compat.aria2.enabled", Kind: ConfigValueBool},
		{Key: "compat.aria2.path_prefix", Kind: ConfigValueString},
		{Key: "compat.aria2.secret", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretScalar},
		{Key: "compat.qbittorrent.enabled", Kind: ConfigValueBool},
		{Key: "compat.qbittorrent.password", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretScalar},
		{Key: "compat.qbittorrent.path_prefix", Kind: ConfigValueString},
		{Key: "compat.qbittorrent.username", Kind: ConfigValueString},
		{Key: "compat.transmission.enabled", Kind: ConfigValueBool},
		{Key: "compat.transmission.password", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretScalar},
		{Key: "compat.transmission.path_prefix", Kind: ConfigValueString},
		{Key: "compat.transmission.username", Kind: ConfigValueString},

		{Key: "download.allow_overwrite", Kind: ConfigValueBool},
		{Key: "download.auto_file_renaming", Kind: ConfigValueBool},
		{Key: "download.bt_sequential", Kind: ConfigValueBool},
		{Key: "download.check_certificate", Kind: ConfigValueBool},
		{Key: "download.connect_timeout", Kind: ConfigValueString},
		{Key: "download.continue", Kind: ConfigValueBool},
		{Key: "download.header", Kind: ConfigValueStringSlice, HasSecret: true, SecretKind: ConfigSecretComposite},
		{Key: "download.lowest_speed_limit", Kind: ConfigValueString},
		{Key: "download.max_concurrent_downloads", Kind: ConfigValueInt},
		{Key: "download.max_connection_per_server", Kind: ConfigValueInt},
		{Key: "download.max_download_limit", Kind: ConfigValueString},
		{Key: "download.max_overall_download_limit", Kind: ConfigValueString},
		{Key: "download.max_overall_upload_limit", Kind: ConfigValueString},
		{Key: "download.max_tries", Kind: ConfigValueInt},
		{Key: "download.max_upload_limit", Kind: ConfigValueString},
		{Key: "download.min_split_size", Kind: ConfigValueString},
		{Key: "download.referer", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretComposite},
		{Key: "download.retry_wait", Kind: ConfigValueString},
		{Key: "download.seed_ratio", Kind: ConfigValueFloat},
		{Key: "download.seed_time", Kind: ConfigValueString},
		{Key: "download.split", Kind: ConfigValueInt},
		{Key: "download.timeout", Kind: ConfigValueString},
		{Key: "download.user_agent", Kind: ConfigValueString},

		{Key: "extproto.s3.access_key_id", Kind: ConfigValueString},
		{Key: "extproto.s3.endpoint", Kind: ConfigValueString},
		{Key: "extproto.s3.region", Kind: ConfigValueString},
		{Key: "extproto.s3.secret_access_key", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretScalar},
		{Key: "extproto.s3.skip_verify_tls", Kind: ConfigValueBool},
		{Key: "extproto.s3.use_path_style", Kind: ConfigValueBool},

		{Key: "extproto.sftp.known_hosts_file", Kind: ConfigValueString},
		{Key: "extproto.sftp.passphrase", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretScalar},
		{Key: "extproto.sftp.password", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretScalar},
		{Key: "extproto.sftp.private_key_file", Kind: ConfigValueString},
		{Key: "extproto.sftp.username", Kind: ConfigValueString},

		{Key: "hooks.on_bt_download_complete", Kind: ConfigValueString},
		{Key: "hooks.on_download_complete", Kind: ConfigValueString},
		{Key: "hooks.on_download_error", Kind: ConfigValueString},
		{Key: "hooks.on_download_pause", Kind: ConfigValueString},
		{Key: "hooks.on_download_start", Kind: ConfigValueString},
		{Key: "hooks.on_download_stop", Kind: ConfigValueString},
		{Key: "hooks.shell_timeout", Kind: ConfigValueString},
		{Key: "hooks.webhooks", Kind: ConfigValueJSON, HasSecret: true, SecretKind: ConfigSecretComposite},

		{Key: "log.file", Kind: ConfigValueString},
		{Key: "log.format", Kind: ConfigValueString},
		{Key: "log.level", Kind: ConfigValueString},
		{Key: "log.max_backups", Kind: ConfigValueInt},
		{Key: "log.max_size", Kind: ConfigValueString},

		{Key: "network.cookies_file", Kind: ConfigValueString},
		{Key: "network.dns_servers", Kind: ConfigValueStringSlice},
		{Key: "network.doh_url", Kind: ConfigValueString},
		{Key: "network.enable_http3", Kind: ConfigValueBool},
		{Key: "network.ip_preference", Kind: ConfigValueString},
		{Key: "network.netrc_enabled", Kind: ConfigValueBool},
		{Key: "network.netrc_path", Kind: ConfigValueString},

		{Key: "proxy.all_proxy", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretComposite},
		{Key: "proxy.no_proxy", Kind: ConfigValueStringSlice},
		{Key: "proxy.rules", Kind: ConfigValueJSON, HasSecret: true, SecretKind: ConfigSecretComposite},

		{Key: "schedule.default_limit", Kind: ConfigValueString},
		{Key: "schedule.enabled", Kind: ConfigValueBool},
		{Key: "schedule.windows", Kind: ConfigValueJSON},

		{Key: "server.cors_allow_origin", Kind: ConfigValueString},
		{Key: "server.listen_addr", Kind: ConfigValueString},
		{Key: "server.listen_port", Kind: ConfigValueInt},
		{Key: "server.secret", Kind: ConfigValueString, HasSecret: true, SecretKind: ConfigSecretScalar},
		{Key: "server.tls_cert", Kind: ConfigValueString},
		{Key: "server.tls_key", Kind: ConfigValueString},

		{Key: "storage.auto_resume", Kind: ConfigValueBool},
		{Key: "storage.db_name", Kind: ConfigValueString},
		{Key: "storage.dir", Kind: ConfigValueString},
		{Key: "storage.disk_block_size", Kind: ConfigValueString},
		{Key: "storage.disk_buffer_budget", Kind: ConfigValueString},
		{Key: "storage.disk_space_check_interval", Kind: ConfigValueString},
		{Key: "storage.disk_space_min_free", Kind: ConfigValueString},
		{Key: "storage.duplicate_policy", Kind: ConfigValueString},
		{Key: "storage.history_cleanup_interval", Kind: ConfigValueString},
		{Key: "storage.history_cleanup_scope", Kind: ConfigValueString},
		{Key: "storage.history_max_age_days", Kind: ConfigValueInt},
		{Key: "storage.history_max_items", Kind: ConfigValueInt},
		{Key: "storage.part_suffix", Kind: ConfigValueString},
		{Key: "storage.state_dir", Kind: ConfigValueString},
		{Key: "storage.temp_dir", Kind: ConfigValueString},

		{Key: "streaming.audio_languages", Kind: ConfigValueStringSlice},
		{Key: "streaming.dash_enabled", Kind: ConfigValueBool},
		{Key: "streaming.hls_live_from_start", Kind: ConfigValueBool},
		{Key: "streaming.hls_live_max_bytes", Kind: ConfigValueString},
		{Key: "streaming.hls_live_max_duration", Kind: ConfigValueString},
		{Key: "streaming.hls_live_stall_timeout", Kind: ConfigValueString},
		{Key: "streaming.subtitle_languages", Kind: ConfigValueStringSlice},
		{Key: "streaming.track_selection", Kind: ConfigValueString},

		{Key: "webui.dir", Kind: ConfigValueString},
		{Key: "webui.enabled", Kind: ConfigValueBool},
	}
}

func LookupRuntimeConfigFieldMeta(key string) (RuntimeConfigFieldMeta, bool) {
	fields := AllRuntimeConfigFieldMeta()
	idx, ok := slices.BinarySearchFunc(fields, key, func(meta RuntimeConfigFieldMeta, target string) int {
		return cmp.Compare(meta.Key, target)
	})
	if !ok {
		return RuntimeConfigFieldMeta{}, false
	}
	return fields[idx], true
}

func applyRuntimeConfigPatchEntry(dst map[string]jsontext.Value, key, raw string, rawJSON bool) error {
	cleanKey := strings.TrimSpace(key)
	if !rawJSON && cleanKey == downloadHeaderConfigKey {
		return applyDownloadHeaderPatchEntry(dst, raw)
	}
	encoded, err := encodeRuntimeConfigPatchValue(key, raw, rawJSON)
	if err != nil {
		return err
	}
	dst[cleanKey] = encoded
	return nil
}

func applyDownloadHeaderPatchEntry(dst map[string]jsontext.Value, raw string) error {
	items, err := parseDownloadHeaderPatchLines(raw)
	if err != nil {
		return err
	}
	if prevRaw, exists := dst[downloadHeaderConfigKey]; exists && len(items) > 0 {
		var prev []string
		if jsonv2.Unmarshal(prevRaw, &prev) == nil {
			items = append(prev, items...)
		}
	}
	encoded, err := jsonv2.Marshal(items)
	if err != nil {
		return fmt.Errorf("%w: encode %s: invalid header list", ErrInvalidArgs, downloadHeaderConfigKey)
	}
	dst[downloadHeaderConfigKey] = jsontext.Value(encoded)
	return nil
}

func parseDownloadHeaderPatchLines(raw string) ([]string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return nil, fmt.Errorf("%w: %s must not contain control characters", ErrInvalidArgs, downloadHeaderConfigKey)
	}
	if raw == "" {
		return []string{}, nil
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "[") {
		val := jsontext.Value(trimmed)
		var items []string
		if !val.IsValid() || val.Kind() != '[' || jsonv2.Unmarshal([]byte(trimmed), &items) != nil {
			return nil, fmt.Errorf("%w: %s expects a header string or JSON string array", ErrInvalidArgs, downloadHeaderConfigKey)
		}
		if len(items) == 0 {
			return []string{}, nil
		}
		for _, line := range items {
			if strings.ContainsAny(line, "\x00\r\n") {
				return nil, fmt.Errorf("%w: %s must not contain control characters", ErrInvalidArgs, downloadHeaderConfigKey)
			}
		}
		return items, nil
	}
	return []string{raw}, nil
}

func encodeRuntimeConfigPatchValue(key, raw string, rawJSON bool) (jsontext.Value, error) {
	if strings.ContainsAny(key, "\x00\r\n") {
		return nil, fmt.Errorf("%w: config key must not contain control characters", ErrInvalidArgs)
	}
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return nil, fmt.Errorf("%w: config key must not be empty", ErrInvalidArgs)
	}
	meta, ok := LookupRuntimeConfigFieldMeta(cleanKey)
	if !ok {
		return nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidArgs, redactFlagError(cleanKey))
	}
	if rawJSON {
		return validateRawJSONValue(meta.Key, raw)
	}
	return encodeTypedRuntimeValue(meta, raw)
}

func validateRawJSONValue(key, raw string) (jsontext.Value, error) {
	trimmed := bytes.TrimSpace([]byte(raw))
	val := jsontext.Value(trimmed)
	if len(trimmed) == 0 || !val.IsValid() {
		return nil, fmt.Errorf("%w: invalid JSON value for %s", ErrInvalidArgs, key)
	}
	if val.Kind() == 'n' {
		return nil, fmt.Errorf("%w: %s value must not be null", ErrInvalidArgs, key)
	}
	return jsontext.Value(slices.Clone(trimmed)), nil
}

func encodeTypedRuntimeValue(meta RuntimeConfigFieldMeta, raw string) (jsontext.Value, error) {
	switch meta.Kind {
	case ConfigValueString:
		encoded, err := jsonv2.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: encode %s: invalid string value", ErrInvalidArgs, meta.Key)
		}
		return jsontext.Value(encoded), nil
	case ConfigValueBool:
		return encodeBoolPatchValue(meta.Key, raw)
	case ConfigValueInt:
		return encodeIntPatchValue(meta.Key, raw)
	case ConfigValueFloat:
		return encodeFloatPatchValue(meta.Key, raw)
	case ConfigValueStringSlice:
		if meta.Key == downloadHeaderConfigKey {
			return encodeDownloadHeaderPatchValue(meta.Key, raw)
		}
		return encodeStringSlicePatchValue(meta.Key, raw)
	case ConfigValueJSON:
		return encodeJSONPatchValue(meta.Key, raw)
	default:
		return nil, fmt.Errorf("%w: unsupported config value kind for %s", ErrInvalidArgs, meta.Key)
	}
}

func encodeBoolPatchValue(key, raw string) (jsontext.Value, error) {
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %s expects a boolean value (true or false)", ErrInvalidArgs, key)
	}
	if b {
		return jsontext.Value("true"), nil
	}
	return jsontext.Value("false"), nil
}

func encodeIntPatchValue(key, raw string) (jsontext.Value, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < math.MinInt || n > math.MaxInt {
		return nil, fmt.Errorf("%w: %s expects an integer value", ErrInvalidArgs, key)
	}
	return jsontext.Value(strconv.AppendInt(nil, n, 10)), nil
}

func encodeFloatPatchValue(key, raw string) (jsontext.Value, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("%w: %s expects a finite number", ErrInvalidArgs, key)
	}
	if f == 0 {
		f = 0
	}
	encoded, err := jsonv2.Marshal(f)
	if err != nil {
		return nil, fmt.Errorf("%w: %s expects a finite number", ErrInvalidArgs, key)
	}
	return jsontext.Value(encoded), nil
}

func encodeDownloadHeaderPatchValue(key, raw string) (jsontext.Value, error) {
	items, err := parseDownloadHeaderPatchLines(raw)
	if err != nil {
		return nil, err
	}
	encoded, err := jsonv2.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("%w: encode %s: invalid header list", ErrInvalidArgs, key)
	}
	return jsontext.Value(encoded), nil
}

func encodeJSONPatchValue(key, raw string) (jsontext.Value, error) {
	trimmed := bytes.TrimSpace([]byte(raw))
	val := jsontext.Value(trimmed)
	if len(trimmed) == 0 || !val.IsValid() || val.Kind() == 'n' || (val.Kind() != '[' && val.Kind() != '{') {
		return nil, fmt.Errorf("%w: %s requires a valid non-null JSON array or object", ErrInvalidArgs, key)
	}
	return jsontext.Value(slices.Clone(trimmed)), nil
}

func encodeStringSlicePatchValue(key, raw string) (jsontext.Value, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return jsontext.Value("[]"), nil
	}
	if strings.HasPrefix(trimmed, "[") {
		val := jsontext.Value(trimmed)
		var items []string
		if !val.IsValid() || val.Kind() != '[' || jsonv2.Unmarshal([]byte(trimmed), &items) != nil {
			return nil, fmt.Errorf("%w: %s expects a JSON string array or comma-separated list", ErrInvalidArgs, key)
		}
		if items == nil {
			items = []string{}
		}
		encoded, err := jsonv2.Marshal(items)
		if err != nil {
			return nil, fmt.Errorf("%w: encode %s: invalid string array", ErrInvalidArgs, key)
		}
		return jsontext.Value(encoded), nil
	}
	parts := strings.Split(raw, ",")
	items := make([]string, 0, len(parts))
	for _, part := range parts {
		if item := strings.TrimSpace(part); item != "" {
			items = append(items, item)
		}
	}
	encoded, err := jsonv2.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("%w: encode %s: invalid string list", ErrInvalidArgs, key)
	}
	return jsontext.Value(encoded), nil
}

func redactConfigArgError(tok string) string {
	if k, _, hasEq := strings.Cut(tok, "="); hasEq {
		cleanKey := strings.TrimSpace(k)
		if meta, ok := LookupRuntimeConfigFieldMeta(cleanKey); ok && meta.HasSecret {
			return cleanKey + "=" + redact.Placeholder
		}
		return redactFlagError(cleanKey) + "=" + redactFlagError(tok[len(k)+1:])
	}
	return redactFlagError(tok)
}
