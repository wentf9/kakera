package config

import (
	"encoding/json/jsontext"
	"fmt"
	"strings"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/host/sys"
)

func applySparseKey(
	cfg *Config,
	layer SparseLayer,
	src LayerSource,
	sources map[string]LayerSource,
	spec FieldSpec,
	raw jsontext.Value,
) error {
	section, _, _ := strings.Cut(spec.Key, ".")
	switch section {
	case "server":
		return applyServerKey(&cfg.Server, spec, raw)
	case "storage":
		return applyStorageKey(&cfg.Storage, spec, raw)
	case "log":
		return applyLogKey(&cfg.Log, spec, raw)
	case "proxy":
		return applyProxyKey(&cfg.Proxy, spec, raw)
	case "schedule":
		return applyScheduleKey(&cfg.Schedule, spec, raw)
	case "network":
		return applyNetworkKey(&cfg.Network, spec, raw)
	case "bt":
		return applyBTKey(&cfg.BT, spec, raw)
	case "hooks":
		return applyHooksKey(&cfg.Hooks, spec, raw)
	case "webui":
		return applyWebUIKey(&cfg.WebUI, layer, src, sources, spec, raw)
	case "api":
		return applyAPIKey(&cfg.API, spec, raw)
	case "compat":
		return applyCompatKey(&cfg.Compat, spec, raw)
	case "automation":
		return applyAutomationKey(&cfg.Automation, spec, raw)
	case "streaming":
		return applyStreamingKey(&cfg.Streaming, spec, raw)
	case "extproto":
		return applyExtProtoKey(&cfg.ExtProto, spec, raw)
	case "download":
		return applyDownloadKey(&cfg.Download, spec, raw)
	default:
		return fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, redact.Text(spec.Key))
	}
}

func applyServerKey(dst *ServerConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "server.listen_addr":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.ListenAddr)
	case "server.listen_port":
		return decodeSparseJSON(raw, spec.Key, false, &dst.ListenPort)
	case "server.secret":
		return decodeSecretBox(raw, spec.Key, &dst.Secret)
	case "server.cors_allow_origin":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.CORSAllowOrigin)
	case "server.tls_cert":
		return decodeSparseJSON(raw, spec.Key, false, &dst.TLSCert)
	case "server.tls_key":
		return decodeSparseJSON(raw, spec.Key, false, &dst.TLSKey)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyStorageKey(dst *StorageConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "storage.dir":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Dir)
	case "storage.temp_dir":
		return decodeSparseJSON(raw, spec.Key, false, &dst.TempDir)
	case "storage.state_dir":
		return decodeSparseJSON(raw, spec.Key, false, &dst.StateDir)
	case "storage.db_name":
		return decodeSparseJSON(raw, spec.Key, false, &dst.DBName)
	case "storage.part_suffix":
		return decodeSparseJSON(raw, spec.Key, false, &dst.PartSuffix)
	case "storage.disk_buffer_budget":
		return decodeByteSize(raw, spec.Key, &dst.DiskBufferBudget)
	case "storage.disk_block_size":
		return decodeByteSize(raw, spec.Key, &dst.DiskBlockSize)
	case "storage.duplicate_policy":
		return decodeLowerTrimmed(raw, spec.Key, &dst.DuplicatePolicy)
	case "storage.auto_resume":
		return decodeSparseJSON(raw, spec.Key, false, &dst.AutoResume)
	case "storage.history_max_items":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HistoryMaxItems)
	case "storage.history_max_age_days":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HistoryMaxAgeDays)
	case "storage.history_cleanup_scope":
		return decodeLowerTrimmed(raw, spec.Key, &dst.HistoryCleanupScope)
	case "storage.history_cleanup_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HistoryCleanupInterval)
	case "storage.disk_space_min_free":
		return decodeByteSize(raw, spec.Key, &dst.DiskSpaceMinFree)
	case "storage.disk_space_check_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.DiskSpaceCheckInterval)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyLogKey(dst *LogConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "log.level":
		return decodeLowerTrimmed(raw, spec.Key, &dst.Level)
	case "log.format":
		return decodeLowerTrimmed(raw, spec.Key, &dst.Format)
	case "log.file":
		return decodeSparseJSON(raw, spec.Key, false, &dst.File)
	case "log.max_size":
		return decodeByteSize(raw, spec.Key, &dst.MaxSize)
	case "log.max_backups":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxBackups)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyProxyKey(dst *ProxyConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "proxy.all_proxy":
		var rawURL string
		if err := decodeSparseJSON(raw, spec.Key, true, &rawURL); err != nil {
			return err
		}
		target, err := sys.ParseProxyTarget(rawURL)
		if err != nil {
			return fmt.Errorf("%w: proxy.all_proxy: %w", ErrInvalidConfig, err)
		}
		dst.Target = target
		return nil
	case "proxy.no_proxy":
		return decodeStringSlice(raw, spec.Key, &dst.NoProxy)
	case "proxy.rules":
		return applyProxyRulesKey(dst, raw)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyProxyRulesKey(dst *ProxyConfig, raw jsontext.Value) error {
	var rawRules []YAMLProxyRuleConfig
	if err := decodeSparseJSON(raw, "proxy.rules", true, &rawRules); err != nil {
		return err
	}
	if len(rawRules) == 0 {
		dst.Rules = nil
		return nil
	}
	rules := make([]ProxyRuleConfig, 0, len(rawRules))
	for i := range rawRules {
		r, err := convertYAMLProxyRule(i, &rawRules[i])
		if err != nil {
			return err
		}
		rules = append(rules, r)
	}
	dst.Rules = rules
	return nil
}

func applyScheduleKey(dst *ScheduleConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "schedule.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "schedule.default_limit":
		return decodeSparseJSON(raw, spec.Key, false, &dst.DefaultLimit)
	case "schedule.windows":
		return applyScheduleWindowsKey(dst, raw)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyScheduleWindowsKey(dst *ScheduleConfig, raw jsontext.Value) error {
	var rawWindows []YAMLRateWindowConfig
	if err := decodeSparseJSON(raw, "schedule.windows", false, &rawWindows); err != nil {
		return err
	}
	if len(rawWindows) == 0 {
		dst.Windows = nil
		return nil
	}
	windows := make([]RateWindowConfig, 0, len(rawWindows))
	for i, w := range rawWindows {
		conv, err := convertYAMLRateWindow(i, w)
		if err != nil {
			return err
		}
		windows = append(windows, conv)
	}
	dst.Windows = windows
	return nil
}

func applyNetworkKey(dst *NetworkConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "network.dns_servers":
		return decodeStringSlice(raw, spec.Key, &dst.DNSServers)
	case "network.doh_url":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.DoHURL)
	case "network.ip_preference":
		var s string
		if err := decodeSparseJSON(raw, spec.Key, false, &s); err != nil {
			return err
		}
		pref, err := sys.ParseIPPreference(s)
		if err != nil {
			return fmt.Errorf("%w: network.ip_preference: %w", ErrInvalidConfig, err)
		}
		dst.IPPreference = pref
		return nil
	case "network.enable_http3":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EnableHTTP3)
	case "network.cookies_file":
		var rawPath string
		if err := decodeSparseJSON(raw, spec.Key, false, &rawPath); err != nil {
			return err
		}
		clean, err := normalizeOptionalFilePath(spec.Key, rawPath)
		if err != nil {
			return err
		}
		dst.CookiesFile = clean
		return nil
	case "network.netrc_enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.NetrcEnabled)
	case "network.netrc_path":
		var rawPath string
		if err := decodeSparseJSON(raw, spec.Key, false, &rawPath); err != nil {
			return err
		}
		clean, err := normalizeOptionalFilePath(spec.Key, rawPath)
		if err != nil {
			return err
		}
		dst.NetrcPath = clean
		return nil
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyBTKey(dst *BitTorrentConfig, spec FieldSpec, raw jsontext.Value) error {
	if strings.HasPrefix(spec.Key, "bt.anti_leech.") {
		return applyBTAntiLeechKey(&dst.AntiLeech, spec, raw)
	}
	switch spec.Key {
	case "bt.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "bt.listen_port":
		return decodeSparseJSON(raw, spec.Key, false, &dst.ListenPort)
	case "bt.enable_dht":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EnableDHT)
	case "bt.enable_pex":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EnablePEX)
	case "bt.enable_lpd":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EnableLPD)
	case "bt.enable_port_forwarding":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EnablePortForwarding)
	case "bt.peer_id_prefix":
		return decodeBTString(raw, spec.Key, false, &dst.PeerIDPrefix)
	case "bt.user_agent":
		return decodeBTString(raw, spec.Key, true, &dst.UserAgent)
	case "bt.tracker_subscribe_urls":
		return applyBTTrackerURLsKey(dst, raw)
	case "bt.tracker_refresh_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.TrackerRefreshInterval)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyBTAntiLeechKey(dst *BitTorrentAntiLeechConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "bt.anti_leech.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "bt.anti_leech.mode":
		var s string
		if err := decodeSparseJSON(raw, spec.Key, false, &s); err != nil {
			return err
		}
		if hasControlChars(s) {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, spec.Key)
		}
		dst.Mode = strings.ToLower(strings.TrimSpace(s))
		return nil
	case "bt.anti_leech.ban_ttl":
		return decodeSparseJSON(raw, spec.Key, false, &dst.BanTTL)
	case "bt.anti_leech.persist_bans":
		return decodeSparseJSON(raw, spec.Key, false, &dst.PersistBans)
	case "bt.anti_leech.use_builtin_rules":
		return decodeSparseJSON(raw, spec.Key, false, &dst.UseBuiltinRules)
	case "bt.anti_leech.ignore_private_ips":
		return decodeSparseJSON(raw, spec.Key, false, &dst.IgnorePrivateIPs)
	case "bt.anti_leech.strict_tit_for_tat":
		return decodeSparseJSON(raw, spec.Key, false, &dst.StrictTitForTat)
	case "bt.anti_leech.stall_upload_pause_enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.StallUploadPauseEnabled)
	case "bt.anti_leech.stall_upload_timeout":
		return decodeSparseJSON(raw, spec.Key, false, &dst.StallUploadTimeout)
	case "bt.anti_leech.stall_upload_min_bytes":
		return decodeBTAntiLeechByteSize(raw, spec.Key, &dst.StallUploadMinBytes)
	case "bt.anti_leech.progress_cheat_enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.ProgressCheatEnabled)
	case "bt.anti_leech.min_torrent_size":
		return decodeBTAntiLeechByteSize(raw, spec.Key, &dst.MinTorrentSize)
	case "bt.anti_leech.min_upload_bytes":
		return decodeBTAntiLeechByteSize(raw, spec.Key, &dst.MinUploadBytes)
	case "bt.anti_leech.max_unreported_bytes":
		return decodeBTAntiLeechByteSize(raw, spec.Key, &dst.MaxUnreportedBytes)
	case "bt.anti_leech.max_progress_diff":
		return decodeFiniteFloat64(raw, spec.Key, &dst.MaxProgressDiff)
	case "bt.anti_leech.max_rewind_diff":
		return decodeFiniteFloat64(raw, spec.Key, &dst.MaxRewindDiff)
	case "bt.anti_leech.max_upload_ratio":
		return decodeFiniteFloat64(raw, spec.Key, &dst.MaxUploadRatio)
	case "bt.anti_leech.allowed_cidrs":
		return decodeStringSlice(raw, spec.Key, &dst.AllowedCIDRs)
	case "bt.anti_leech.blocked_cidrs":
		return decodeStringSlice(raw, spec.Key, &dst.BlockedCIDRs)
	case "bt.anti_leech.allowed_peer_ids":
		return decodeStringSlice(raw, spec.Key, &dst.AllowedPeerIDs)
	case "bt.anti_leech.blocked_peer_ids":
		return decodeStringSlice(raw, spec.Key, &dst.BlockedPeerIDs)
	case "bt.anti_leech.allowed_client_names":
		return decodeStringSlice(raw, spec.Key, &dst.AllowedClientNames)
	case "bt.anti_leech.blocked_client_names":
		return decodeStringSlice(raw, spec.Key, &dst.BlockedClientNames)
	case "bt.anti_leech.rule_subscribe_urls":
		return decodeStringSlice(raw, spec.Key, &dst.RuleSubscribeURLs)
	case "bt.anti_leech.rule_refresh_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.RuleRefreshInterval)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func decodeBTAntiLeechByteSize(raw jsontext.Value, key string, dst *option.ByteSize) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if hasControlChars(s) {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	return decodeByteSize(raw, key, dst)
}

func applyBTTrackerURLsKey(dst *BitTorrentConfig, raw jsontext.Value) error {
	var rawURLs []string
	if err := decodeSparseJSON(raw, "bt.tracker_subscribe_urls", false, &rawURLs); err != nil {
		return err
	}
	if len(rawURLs) == 0 {
		dst.TrackerSubscribeURLs = nil
		return nil
	}
	urls := make([]string, 0, len(rawURLs))
	for i, u := range rawURLs {
		if strings.ContainsAny(u, "\x00\r\n") {
			return fmt.Errorf("%w: bt.tracker_subscribe_urls[%d] must not contain control characters", ErrInvalidConfig, i)
		}
		urls = append(urls, strings.TrimSpace(u))
	}
	dst.TrackerSubscribeURLs = urls
	return nil
}

func applyHooksKey(dst *HooksConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "hooks.shell_timeout":
		return decodeSparseJSON(raw, spec.Key, false, &dst.ShellTimeout)
	case "hooks.webhooks":
		return applyHooksWebhooks(dst, raw)
	default:
		return applyHookScriptKey(dst, spec.Key, raw)
	}
}

func applyHookScriptKey(dst *HooksConfig, key string, raw jsontext.Value) error {
	kind, err := ParseHookKind(strings.TrimPrefix(key, "hooks."))
	if err != nil {
		return err
	}
	var script string
	if err := decodeSparseJSON(raw, key, false, &script); err != nil {
		return err
	}
	if script == "" {
		delete(dst.Scripts, kind)
		return nil
	}
	if strings.ContainsAny(script, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	trimmed := strings.TrimSpace(script)
	if trimmed == "" {
		return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, key)
	}
	if dst.Scripts == nil {
		dst.Scripts = make(map[fsm.HookKind]string)
	}
	dst.Scripts[kind] = trimmed
	return nil
}

func applyHooksWebhooks(dst *HooksConfig, raw jsontext.Value) error {
	var rawHooks []YAMLWebhookConfig
	if err := decodeSparseJSON(raw, "hooks.webhooks", true, &rawHooks); err != nil {
		return err
	}
	if len(rawHooks) == 0 {
		dst.Webhooks = nil
		return nil
	}
	webhooks := make([]WebhookConfig, 0, len(rawHooks))
	for i := range rawHooks {
		w, err := convertYAMLWebhook(i, &rawHooks[i])
		if err != nil {
			return err
		}
		webhooks = append(webhooks, w)
	}
	dst.Webhooks = webhooks
	return nil
}

func applyWebUIKey(
	dst *WebUIConfig,
	layer SparseLayer,
	src LayerSource,
	sources map[string]LayerSource,
	spec FieldSpec,
	raw jsontext.Value,
) error {
	switch spec.Key {
	case "webui.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "webui.dir":
		var dir string
		if err := decodeSparseJSON(raw, spec.Key, false, &dir); err != nil {
			return err
		}
		if strings.ContainsAny(dir, "\x00\r\n") {
			return fmt.Errorf("%w: webui.dir must not contain control characters", ErrInvalidConfig)
		}
		trimmed := strings.TrimSpace(dir)
		if dir != "" && trimmed == "" {
			return fmt.Errorf("%w: webui.dir must not be whitespace-only", ErrInvalidConfig)
		}
		dst.Dir = trimmed
		if trimmed != "" && !layer.Has("webui.enabled") {
			dst.Enabled = true
			sources["webui.enabled"] = src
		}
		return nil
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyAPIKey(dst *APIConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "api.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "api.enable_metrics":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EnableMetrics)
	case "api.enable_pprof":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EnablePprof)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyExtProtoKey(dst *ExtProtoConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "extproto.s3.endpoint":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.S3.Endpoint)
	case "extproto.s3.region":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.S3.Region)
	case "extproto.s3.access_key_id":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.S3.AccessKeyID)
	case "extproto.s3.secret_access_key":
		return decodeSecretBox(raw, spec.Key, &dst.S3.SecretAccessKey)
	case "extproto.s3.use_path_style":
		return decodeSparseJSON(raw, spec.Key, false, &dst.S3.UsePathStyle)
	case "extproto.s3.skip_verify_tls":
		return decodeSparseJSON(raw, spec.Key, false, &dst.S3.SkipVerifyTLS)
	case "extproto.sftp.known_hosts_file":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.SFTP.KnownHostsFile)
	case "extproto.sftp.username":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.SFTP.Username)
	case "extproto.sftp.password":
		return decodeSecretBox(raw, spec.Key, &dst.SFTP.Password)
	case "extproto.sftp.private_key_file":
		return decodeTrimmedNoCtrl(raw, spec.Key, &dst.SFTP.PrivateKeyFile)
	case "extproto.sftp.passphrase":
		return decodeSecretBox(raw, spec.Key, &dst.SFTP.Passphrase)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}
