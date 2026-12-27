package config

import (
	"cmp"
	"slices"
)

//kakera:failclosed
type FieldTier uint8

const (
	FieldTierInvalid FieldTier = iota
	FieldTier1Ops
	FieldTier2App
)

func (t FieldTier) IsValid() bool {
	return t == FieldTier1Ops || t == FieldTier2App
}

func (t FieldTier) String() string {
	switch t {
	case FieldTier1Ops:
		return "tier1"
	case FieldTier2App:
		return "tier2"
	default:
		return "invalid"
	}
}

//kakera:failclosed
type LayerSource uint8

const (
	SourceInvalid LayerSource = iota
	SourceDefault
	SourceYAML
	SourceDB
	SourceEnv
	SourceCLI
	SourceRuntime
)

func (s LayerSource) IsValid() bool {
	return s >= SourceDefault && s <= SourceRuntime
}

func (s LayerSource) String() string {
	switch s {
	case SourceDefault:
		return "default"
	case SourceYAML:
		return "yaml"
	case SourceDB:
		return "db"
	case SourceEnv:
		return "env"
	case SourceCLI:
		return "cli"
	case SourceRuntime:
		return "runtime"
	default:
		return "invalid"
	}
}

type SecretKind uint8

const (
	SecretNone SecretKind = iota
	SecretScalar
	SecretComposite
)

func (k SecretKind) IsValid() bool {
	return k >= SecretNone && k <= SecretComposite
}

func (k SecretKind) String() string {
	switch k {
	case SecretNone:
		return "none"
	case SecretScalar:
		return "scalar"
	case SecretComposite:
		return "composite"
	default:
		return "invalid"
	}
}

type FieldSpec struct {
	Key                  string
	Tier                 FieldTier
	ReadOnly             bool
	StartupOnly          bool
	Privileged           bool
	DeferredWhenBTActive bool
	HasSecret            bool
	SecretKind           SecretKind
}

func AllFieldSpecs() []FieldSpec {
	return []FieldSpec{
		{Key: "api.enable_metrics", Tier: FieldTier1Ops},
		{Key: "api.enable_pprof", Tier: FieldTier1Ops, Privileged: true},
		{Key: "api.enabled", Tier: FieldTier1Ops},

		{Key: "automation.enabled", Tier: FieldTier2App},
		{Key: "automation.rss.default_interval", Tier: FieldTier2App},
		{Key: "automation.rss.enabled", Tier: FieldTier2App},
		{Key: "automation.rss.fetch_timeout", Tier: FieldTier2App},
		{Key: "automation.rss.max_concurrent_fetches", Tier: FieldTier2App},
		{Key: "automation.rss.max_feed_bytes", Tier: FieldTier2App},
		{Key: "automation.rss.max_items_per_feed", Tier: FieldTier2App},
		{Key: "automation.rss.min_interval", Tier: FieldTier2App},
		{Key: "automation.rss.seen_retention_days", Tier: FieldTier2App},
		{Key: "automation.watch.dirs", Tier: FieldTier1Ops, Privileged: true},
		{Key: "automation.watch.enabled", Tier: FieldTier2App},
		{Key: "automation.watch.max_file_size", Tier: FieldTier2App},
		{Key: "automation.watch.poll_interval", Tier: FieldTier2App},
		{Key: "automation.watch.settle_delay", Tier: FieldTier2App},

		{Key: "bt.anti_leech.allowed_cidrs", Tier: FieldTier2App},
		{Key: "bt.anti_leech.allowed_client_names", Tier: FieldTier2App},
		{Key: "bt.anti_leech.allowed_peer_ids", Tier: FieldTier2App},
		{Key: "bt.anti_leech.ban_ttl", Tier: FieldTier2App},
		{Key: "bt.anti_leech.blocked_cidrs", Tier: FieldTier2App},
		{Key: "bt.anti_leech.blocked_client_names", Tier: FieldTier2App},
		{Key: "bt.anti_leech.blocked_peer_ids", Tier: FieldTier2App},
		{Key: "bt.anti_leech.enabled", Tier: FieldTier2App},
		{Key: "bt.anti_leech.ignore_private_ips", Tier: FieldTier2App},
		{Key: "bt.anti_leech.max_progress_diff", Tier: FieldTier2App},
		{Key: "bt.anti_leech.max_rewind_diff", Tier: FieldTier2App},
		{Key: "bt.anti_leech.max_unreported_bytes", Tier: FieldTier2App},
		{Key: "bt.anti_leech.max_upload_ratio", Tier: FieldTier2App},
		{Key: "bt.anti_leech.min_torrent_size", Tier: FieldTier2App},
		{Key: "bt.anti_leech.min_upload_bytes", Tier: FieldTier2App},
		{Key: "bt.anti_leech.mode", Tier: FieldTier2App},
		{Key: "bt.anti_leech.persist_bans", Tier: FieldTier2App},
		{Key: "bt.anti_leech.progress_cheat_enabled", Tier: FieldTier2App},
		{Key: "bt.anti_leech.rule_refresh_interval", Tier: FieldTier2App},
		{Key: "bt.anti_leech.rule_subscribe_urls", Tier: FieldTier2App},
		{Key: "bt.anti_leech.stall_upload_min_bytes", Tier: FieldTier2App},
		{Key: "bt.anti_leech.stall_upload_pause_enabled", Tier: FieldTier2App},
		{Key: "bt.anti_leech.stall_upload_timeout", Tier: FieldTier2App},
		{Key: "bt.anti_leech.strict_tit_for_tat", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.anti_leech.use_builtin_rules", Tier: FieldTier2App},
		{Key: "bt.enable_dht", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.enable_lpd", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.enable_pex", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.enable_port_forwarding", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.enabled", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.listen_port", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.peer_id_prefix", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "bt.tracker_refresh_interval", Tier: FieldTier2App},
		{Key: "bt.tracker_subscribe_urls", Tier: FieldTier2App},
		{Key: "bt.user_agent", Tier: FieldTier2App, DeferredWhenBTActive: true},

		{Key: "compat.qbittorrent.enabled", Tier: FieldTier1Ops},
		{Key: "compat.qbittorrent.password", Tier: FieldTier1Ops, Privileged: true, HasSecret: true, SecretKind: SecretScalar},
		{Key: "compat.qbittorrent.path_prefix", Tier: FieldTier1Ops, Privileged: true},
		{Key: "compat.qbittorrent.username", Tier: FieldTier1Ops},
		{Key: "compat.transmission.enabled", Tier: FieldTier1Ops},
		{Key: "compat.transmission.password", Tier: FieldTier1Ops, Privileged: true, HasSecret: true, SecretKind: SecretScalar},
		{Key: "compat.transmission.path_prefix", Tier: FieldTier1Ops, Privileged: true},
		{Key: "compat.transmission.username", Tier: FieldTier1Ops},

		{Key: "extproto.s3.access_key_id", Tier: FieldTier2App},
		{Key: "extproto.s3.endpoint", Tier: FieldTier2App},
		{Key: "extproto.s3.region", Tier: FieldTier2App},
		{Key: "extproto.s3.secret_access_key", Tier: FieldTier2App, HasSecret: true, SecretKind: SecretScalar},
		{Key: "extproto.s3.skip_verify_tls", Tier: FieldTier2App},
		{Key: "extproto.s3.use_path_style", Tier: FieldTier2App},

		{Key: "extproto.sftp.known_hosts_file", Tier: FieldTier2App, Privileged: true},
		{Key: "extproto.sftp.passphrase", Tier: FieldTier2App, HasSecret: true, SecretKind: SecretScalar},
		{Key: "extproto.sftp.password", Tier: FieldTier2App, HasSecret: true, SecretKind: SecretScalar},
		{Key: "extproto.sftp.private_key_file", Tier: FieldTier2App, Privileged: true},
		{Key: "extproto.sftp.username", Tier: FieldTier2App},

		{Key: "hooks.on_bt_download_complete", Tier: FieldTier2App, Privileged: true},
		{Key: "hooks.on_download_complete", Tier: FieldTier2App, Privileged: true},
		{Key: "hooks.on_download_error", Tier: FieldTier2App, Privileged: true},
		{Key: "hooks.on_download_pause", Tier: FieldTier2App, Privileged: true},
		{Key: "hooks.on_download_start", Tier: FieldTier2App, Privileged: true},
		{Key: "hooks.on_download_stop", Tier: FieldTier2App, Privileged: true},
		{Key: "hooks.shell_timeout", Tier: FieldTier2App},
		{Key: "hooks.webhooks", Tier: FieldTier2App, HasSecret: true, SecretKind: SecretComposite},

		{Key: "log.file", Tier: FieldTier2App, Privileged: true},
		{Key: "log.format", Tier: FieldTier2App},
		{Key: "log.level", Tier: FieldTier2App},
		{Key: "log.max_backups", Tier: FieldTier2App},
		{Key: "log.max_size", Tier: FieldTier2App},

		{Key: "network.cookies_file", Tier: FieldTier2App, Privileged: true},
		{Key: "network.dns_servers", Tier: FieldTier2App},
		{Key: "network.doh_url", Tier: FieldTier2App},
		{Key: "network.enable_http3", Tier: FieldTier2App},
		{Key: "network.ip_preference", Tier: FieldTier2App, DeferredWhenBTActive: true},
		{Key: "network.netrc_enabled", Tier: FieldTier2App},
		{Key: "network.netrc_path", Tier: FieldTier2App, Privileged: true},

		{Key: "proxy.all_proxy", Tier: FieldTier2App, HasSecret: true, SecretKind: SecretComposite},
		{Key: "proxy.no_proxy", Tier: FieldTier2App},
		{Key: "proxy.rules", Tier: FieldTier2App, HasSecret: true, SecretKind: SecretComposite},

		{Key: "schedule.default_limit", Tier: FieldTier2App},
		{Key: "schedule.enabled", Tier: FieldTier2App},
		{Key: "schedule.windows", Tier: FieldTier2App},

		{Key: "server.allow_origin_all", Tier: FieldTier1Ops, Privileged: true},
		{Key: "server.cors_allow_origin", Tier: FieldTier1Ops, Privileged: true},
		{Key: "server.listen_addr", Tier: FieldTier1Ops, Privileged: true},
		{Key: "server.listen_port", Tier: FieldTier1Ops},
		{Key: "server.rpc_secret", Tier: FieldTier1Ops, Privileged: true, HasSecret: true, SecretKind: SecretScalar},
		{Key: "server.tls_cert", Tier: FieldTier1Ops, Privileged: true},
		{Key: "server.tls_key", Tier: FieldTier1Ops, Privileged: true},

		{Key: "storage.auto_resume", Tier: FieldTier1Ops, ReadOnly: true, StartupOnly: true},
		{Key: "storage.db_name", Tier: FieldTier1Ops, ReadOnly: true},
		{Key: "storage.dir", Tier: FieldTier2App},
		{Key: "storage.disk_block_size", Tier: FieldTier2App},
		{Key: "storage.disk_buffer_budget", Tier: FieldTier2App},
		{Key: "storage.disk_space_check_interval", Tier: FieldTier2App},
		{Key: "storage.disk_space_min_free", Tier: FieldTier2App},
		{Key: "storage.duplicate_policy", Tier: FieldTier2App},
		{Key: "storage.history_cleanup_interval", Tier: FieldTier2App},
		{Key: "storage.history_cleanup_scope", Tier: FieldTier2App},
		{Key: "storage.history_max_age_days", Tier: FieldTier2App},
		{Key: "storage.history_max_items", Tier: FieldTier2App},
		{Key: "storage.part_suffix", Tier: FieldTier1Ops, ReadOnly: true},
		{Key: "storage.state_dir", Tier: FieldTier1Ops, ReadOnly: true},
		{Key: "storage.temp_dir", Tier: FieldTier2App},

		{Key: "streaming.audio_languages", Tier: FieldTier2App},
		{Key: "streaming.dash_enabled", Tier: FieldTier2App},
		{Key: "streaming.hls_live_from_start", Tier: FieldTier2App},
		{Key: "streaming.hls_live_max_bytes", Tier: FieldTier2App},
		{Key: "streaming.hls_live_max_duration", Tier: FieldTier2App},
		{Key: "streaming.hls_live_stall_timeout", Tier: FieldTier2App},
		{Key: "streaming.subtitle_languages", Tier: FieldTier2App},
		{Key: "streaming.track_selection", Tier: FieldTier2App},

		{Key: "webui.dir", Tier: FieldTier1Ops, Privileged: true},
		{Key: "webui.enabled", Tier: FieldTier1Ops},
	}
}

func LookupFieldSpec(key string) (FieldSpec, bool) {
	specs := AllFieldSpecs()
	idx, ok := slices.BinarySearchFunc(specs, key, func(spec FieldSpec, target string) int {
		return cmp.Compare(spec.Key, target)
	})
	if !ok {
		return FieldSpec{}, false
	}
	return specs[idx], true
}
