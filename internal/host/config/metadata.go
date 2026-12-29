package config

import (
	"cmp"
	"slices"
	"strings"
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

//kakera:failclosed
type FieldValueKind uint8

const (
	FieldValueInvalid FieldValueKind = iota
	FieldValueString
	FieldValueBool
	FieldValueInt
	FieldValueFloat
	FieldValueDuration
	FieldValueByteSize
	FieldValueByteRate
	FieldValueSeedTime
	FieldValueEnum
	FieldValueStringSlice
	FieldValueJSON
)

func (k FieldValueKind) IsValid() bool {
	return k >= FieldValueString && k <= FieldValueJSON
}

func (k FieldValueKind) String() string {
	switch k {
	case FieldValueString:
		return "string"
	case FieldValueBool:
		return "bool"
	case FieldValueInt:
		return "int"
	case FieldValueFloat:
		return "float"
	case FieldValueDuration:
		return "duration"
	case FieldValueByteSize:
		return "byte_size"
	case FieldValueByteRate:
		return "byte_rate"
	case FieldValueSeedTime:
		return "seed_time"
	case FieldValueEnum:
		return "enum"
	case FieldValueStringSlice:
		return "string_slice"
	case FieldValueJSON:
		return "json"
	default:
		return "invalid"
	}
}

func (k FieldValueKind) WireKind() string {
	if !k.IsValid() {
		return ""
	}
	return k.String()
}

type FieldSpec struct {
	Key                  string
	Tier                 FieldTier
	ValueKind            FieldValueKind
	EnvVar               string
	ReadOnly             bool
	StartupOnly          bool
	Privileged           bool
	DeferredWhenBTActive bool
	HasSecret            bool
	SecretKind           SecretKind
}

func (s FieldSpec) Section() string {
	section, _, _ := strings.Cut(s.Key, ".")
	return section
}

func (s FieldSpec) EnumValues() []string {
	switch s.Key {
	case "bt.anti_leech.mode":
		return []string{"ban", "log_only"}
	case "log.format":
		return []string{"text", "json"}
	case "log.level":
		return []string{"debug", "info", "warn", "error"}
	case "network.ip_preference":
		return []string{"auto", "ipv4_first", "ipv6_first", "ipv4_only", "ipv6_only"}
	case "storage.duplicate_policy":
		return []string{"reject", "skip", "allow"}
	case "storage.history_cleanup_scope":
		return []string{"completed", "all_stopped"}
	case "streaming.track_selection":
		return []string{"default", "all", "video_only"}
	default:
		return nil
	}
}

func AllFieldSpecs() []FieldSpec {
	return []FieldSpec{
		{Key: "api.enable_metrics", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvEnableMetrics},
		{Key: "api.enable_pprof", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvEnablePprof, Privileged: true},
		{Key: "api.enabled", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvAPIEnabled},

		{Key: "automation.enabled", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvAutomationEnabled},
		{Key: "automation.relocate.enabled", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvAutomationRelocateEnabled},
		{Key: "automation.relocate.event_debounce", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationRelocateEventDebounce},
		{Key: "automation.relocate.history_retention_days", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvAutomationRelocateHistoryRetentionDays},
		{Key: "automation.relocate.http_timeout", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationRelocateHTTPTimeout},
		{Key: "automation.relocate.max_response_bytes", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvAutomationRelocateMaxResponseBytes},
		{Key: "automation.relocate.poll_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationRelocatePollInterval},
		{Key: "automation.relocate.rules", Tier: FieldTier2App, ValueKind: FieldValueJSON, Privileged: true, HasSecret: true, SecretKind: SecretComposite},
		{Key: "automation.relocate.settle_delay", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationRelocateSettleDelay},
		{Key: "automation.rss.default_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationRSSDefaultInterval},
		{Key: "automation.rss.enabled", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvAutomationRSSEnabled},
		{Key: "automation.rss.fetch_timeout", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationRSSFetchTimeout},
		{Key: "automation.rss.max_concurrent_fetches", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvAutomationRSSMaxConcurrentFetches},
		{Key: "automation.rss.max_feed_bytes", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvAutomationRSSMaxFeedBytes},
		{Key: "automation.rss.max_items_per_feed", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvAutomationRSSMaxItemsPerFeed},
		{Key: "automation.rss.min_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationRSSMinInterval},
		{Key: "automation.rss.seen_retention_days", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvAutomationRSSSeenRetentionDays},
		{Key: "automation.watch.dirs", Tier: FieldTier1Ops, ValueKind: FieldValueJSON, Privileged: true},
		{Key: "automation.watch.enabled", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvAutomationWatchEnabled},
		{Key: "automation.watch.max_file_size", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvAutomationWatchMaxFileSize},
		{Key: "automation.watch.poll_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationWatchPollInterval},
		{Key: "automation.watch.settle_delay", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvAutomationWatchSettleDelay},

		{Key: "bt.anti_leech.allowed_cidrs", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.anti_leech.allowed_client_names", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.anti_leech.allowed_peer_ids", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.anti_leech.ban_ttl", Tier: FieldTier2App, ValueKind: FieldValueDuration},
		{Key: "bt.anti_leech.blocked_cidrs", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.anti_leech.blocked_client_names", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.anti_leech.blocked_peer_ids", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.anti_leech.enabled", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "bt.anti_leech.ignore_private_ips", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "bt.anti_leech.max_progress_diff", Tier: FieldTier2App, ValueKind: FieldValueFloat},
		{Key: "bt.anti_leech.max_rewind_diff", Tier: FieldTier2App, ValueKind: FieldValueFloat},
		{Key: "bt.anti_leech.max_unreported_bytes", Tier: FieldTier2App, ValueKind: FieldValueByteSize},
		{Key: "bt.anti_leech.max_upload_ratio", Tier: FieldTier2App, ValueKind: FieldValueFloat},
		{Key: "bt.anti_leech.min_torrent_size", Tier: FieldTier2App, ValueKind: FieldValueByteSize},
		{Key: "bt.anti_leech.min_upload_bytes", Tier: FieldTier2App, ValueKind: FieldValueByteSize},
		{Key: "bt.anti_leech.mode", Tier: FieldTier2App, ValueKind: FieldValueEnum},
		{Key: "bt.anti_leech.persist_bans", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "bt.anti_leech.progress_cheat_enabled", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "bt.anti_leech.rule_refresh_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration},
		{Key: "bt.anti_leech.rule_subscribe_urls", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.anti_leech.stall_upload_min_bytes", Tier: FieldTier2App, ValueKind: FieldValueByteSize},
		{Key: "bt.anti_leech.stall_upload_pause_enabled", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "bt.anti_leech.stall_upload_timeout", Tier: FieldTier2App, ValueKind: FieldValueDuration},
		{Key: "bt.anti_leech.strict_tit_for_tat", Tier: FieldTier2App, ValueKind: FieldValueBool, DeferredWhenBTActive: true},
		{Key: "bt.anti_leech.use_builtin_rules", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "bt.enable_dht", Tier: FieldTier2App, ValueKind: FieldValueBool, DeferredWhenBTActive: true},
		{Key: "bt.enable_lpd", Tier: FieldTier2App, ValueKind: FieldValueBool, DeferredWhenBTActive: true},
		{Key: "bt.enable_pex", Tier: FieldTier2App, ValueKind: FieldValueBool, DeferredWhenBTActive: true},
		{Key: "bt.enable_port_forwarding", Tier: FieldTier2App, ValueKind: FieldValueBool, DeferredWhenBTActive: true},
		{Key: "bt.enabled", Tier: FieldTier2App, ValueKind: FieldValueBool, DeferredWhenBTActive: true},
		{Key: "bt.listen_port", Tier: FieldTier2App, ValueKind: FieldValueInt, DeferredWhenBTActive: true},
		{Key: "bt.peer_id_prefix", Tier: FieldTier2App, ValueKind: FieldValueString, DeferredWhenBTActive: true},
		{Key: "bt.tracker_refresh_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration},
		{Key: "bt.tracker_subscribe_urls", Tier: FieldTier2App, ValueKind: FieldValueStringSlice},
		{Key: "bt.user_agent", Tier: FieldTier2App, ValueKind: FieldValueString, DeferredWhenBTActive: true},

		{Key: "compat.aria2.allow_shutdown", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvCompatAria2AllowShutdown, Privileged: true},
		{Key: "compat.aria2.enabled", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvCompatAria2Enabled},
		{Key: "compat.aria2.path_prefix", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatAria2PathPrefix, Privileged: true},
		{Key: "compat.aria2.secret", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatAria2Secret, Privileged: true, HasSecret: true, SecretKind: SecretScalar},
		{Key: "compat.qbittorrent.enabled", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvCompatQBittorrentEnabled},
		{Key: "compat.qbittorrent.password", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatQBittorrentPassword, Privileged: true, HasSecret: true, SecretKind: SecretScalar},
		{Key: "compat.qbittorrent.path_prefix", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatQBittorrentPathPrefix, Privileged: true},
		{Key: "compat.qbittorrent.username", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatQBittorrentUsername},
		{Key: "compat.transmission.enabled", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvCompatTransmissionEnabled},
		{Key: "compat.transmission.password", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatTransmissionPassword, Privileged: true, HasSecret: true, SecretKind: SecretScalar},
		{Key: "compat.transmission.path_prefix", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatTransmissionPathPrefix, Privileged: true},
		{Key: "compat.transmission.username", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCompatTransmissionUsername},

		{Key: "download.allow_overwrite", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvAllowOverwrite},
		{Key: "download.auto_file_renaming", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvAutoFileRenaming},
		{Key: "download.bt_sequential", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvBTSequential},
		{Key: "download.check_certificate", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvCheckCertificate},
		{Key: "download.connect_timeout", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvConnectTimeout},
		{Key: "download.continue", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvContinue},
		{Key: "download.header", Tier: FieldTier2App, ValueKind: FieldValueStringSlice, HasSecret: true, SecretKind: SecretComposite},
		{Key: "download.lowest_speed_limit", Tier: FieldTier2App, ValueKind: FieldValueByteRate, EnvVar: EnvLowestSpeedLimit},
		{Key: "download.max_concurrent_downloads", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvMaxConcurrentDownloads},
		{Key: "download.max_connection_per_server", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvMaxConnectionPerServer},
		{Key: "download.max_download_limit", Tier: FieldTier2App, ValueKind: FieldValueByteRate, EnvVar: EnvMaxDownloadLimit},
		{Key: "download.max_overall_download_limit", Tier: FieldTier2App, ValueKind: FieldValueByteRate, EnvVar: EnvMaxOverallDownloadLimit},
		{Key: "download.max_overall_upload_limit", Tier: FieldTier2App, ValueKind: FieldValueByteRate, EnvVar: EnvMaxOverallUploadLimit},
		{Key: "download.max_tries", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvMaxTries},
		{Key: "download.max_upload_limit", Tier: FieldTier2App, ValueKind: FieldValueByteRate, EnvVar: EnvMaxUploadLimit},
		{Key: "download.min_split_size", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvMinSplitSize},
		{Key: "download.referer", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvReferer, HasSecret: true, SecretKind: SecretComposite},
		{Key: "download.retry_wait", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvRetryWait},
		{Key: "download.seed_ratio", Tier: FieldTier2App, ValueKind: FieldValueFloat, EnvVar: EnvSeedRatio},
		{Key: "download.seed_time", Tier: FieldTier2App, ValueKind: FieldValueSeedTime, EnvVar: EnvSeedTime},
		{Key: "download.split", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvSplit},
		{Key: "download.timeout", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvTimeout},
		{Key: "download.user_agent", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvUserAgent},

		{Key: "extproto.s3.access_key_id", Tier: FieldTier2App, ValueKind: FieldValueString},
		{Key: "extproto.s3.endpoint", Tier: FieldTier2App, ValueKind: FieldValueString},
		{Key: "extproto.s3.region", Tier: FieldTier2App, ValueKind: FieldValueString},
		{Key: "extproto.s3.secret_access_key", Tier: FieldTier2App, ValueKind: FieldValueString, HasSecret: true, SecretKind: SecretScalar},
		{Key: "extproto.s3.skip_verify_tls", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "extproto.s3.use_path_style", Tier: FieldTier2App, ValueKind: FieldValueBool},

		{Key: "extproto.sftp.known_hosts_file", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "extproto.sftp.passphrase", Tier: FieldTier2App, ValueKind: FieldValueString, HasSecret: true, SecretKind: SecretScalar},
		{Key: "extproto.sftp.password", Tier: FieldTier2App, ValueKind: FieldValueString, HasSecret: true, SecretKind: SecretScalar},
		{Key: "extproto.sftp.private_key_file", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "extproto.sftp.username", Tier: FieldTier2App, ValueKind: FieldValueString},

		{Key: "hooks.on_bt_download_complete", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "hooks.on_download_complete", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "hooks.on_download_error", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "hooks.on_download_pause", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "hooks.on_download_start", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "hooks.on_download_stop", Tier: FieldTier2App, ValueKind: FieldValueString, Privileged: true},
		{Key: "hooks.shell_timeout", Tier: FieldTier2App, ValueKind: FieldValueDuration},
		{Key: "hooks.webhooks", Tier: FieldTier2App, ValueKind: FieldValueJSON, HasSecret: true, SecretKind: SecretComposite},

		{Key: "log.file", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvLogFile, Privileged: true},
		{Key: "log.format", Tier: FieldTier2App, ValueKind: FieldValueEnum, EnvVar: EnvLogFormat},
		{Key: "log.level", Tier: FieldTier2App, ValueKind: FieldValueEnum, EnvVar: EnvLogLevel},
		{Key: "log.max_backups", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvLogMaxBackups},
		{Key: "log.max_size", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvLogMaxSize},

		{Key: "network.cookies_file", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvNetworkCookiesFile, Privileged: true},
		{Key: "network.dns_servers", Tier: FieldTier2App, ValueKind: FieldValueStringSlice, EnvVar: EnvDNSServers},
		{Key: "network.doh_url", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvDoHURL},
		{Key: "network.enable_http3", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvEnableHTTP3},
		{Key: "network.ip_preference", Tier: FieldTier2App, ValueKind: FieldValueEnum, EnvVar: EnvIPPreference, DeferredWhenBTActive: true},
		{Key: "network.netrc_enabled", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvNetworkNetrcEnabled},
		{Key: "network.netrc_path", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvNetworkNetrcPath, Privileged: true},

		{Key: "proxy.all_proxy", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvAllProxy, HasSecret: true, SecretKind: SecretComposite},
		{Key: "proxy.no_proxy", Tier: FieldTier2App, ValueKind: FieldValueStringSlice, EnvVar: EnvNoProxy},
		{Key: "proxy.rules", Tier: FieldTier2App, ValueKind: FieldValueJSON, HasSecret: true, SecretKind: SecretComposite},

		{Key: "schedule.default_limit", Tier: FieldTier2App, ValueKind: FieldValueByteRate},
		{Key: "schedule.enabled", Tier: FieldTier2App, ValueKind: FieldValueBool},
		{Key: "schedule.windows", Tier: FieldTier2App, ValueKind: FieldValueJSON},

		{Key: "server.cors_allow_origin", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvCORSAllowOrigin, Privileged: true},
		{Key: "server.listen_addr", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvListenAddr, Privileged: true},
		{Key: "server.listen_port", Tier: FieldTier1Ops, ValueKind: FieldValueInt, EnvVar: EnvListenPort},
		{Key: "server.secret", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvSecret, Privileged: true, HasSecret: true, SecretKind: SecretScalar},
		{Key: "server.tls_cert", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvTLSCert, Privileged: true},
		{Key: "server.tls_key", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvTLSKey, Privileged: true},

		{Key: "storage.auto_resume", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvAutoResume, ReadOnly: true, StartupOnly: true},
		{Key: "storage.db_name", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvDBName, ReadOnly: true},
		{Key: "storage.dir", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvDir},
		{Key: "storage.disk_block_size", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvDiskBlockSize},
		{Key: "storage.disk_buffer_budget", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvDiskBufferBudget},
		{Key: "storage.disk_space_check_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvDiskSpaceCheckInterval},
		{Key: "storage.disk_space_min_free", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvDiskSpaceMinFree},
		{Key: "storage.duplicate_policy", Tier: FieldTier2App, ValueKind: FieldValueEnum, EnvVar: EnvDuplicatePolicy},
		{Key: "storage.history_cleanup_interval", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvHistoryCleanupInterval},
		{Key: "storage.history_cleanup_scope", Tier: FieldTier2App, ValueKind: FieldValueEnum, EnvVar: EnvHistoryCleanupScope},
		{Key: "storage.history_max_age_days", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvHistoryMaxAgeDays},
		{Key: "storage.history_max_items", Tier: FieldTier2App, ValueKind: FieldValueInt, EnvVar: EnvHistoryMaxItems},
		{Key: "storage.part_suffix", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvPartSuffix, ReadOnly: true},
		{Key: "storage.state_dir", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvStateDir, ReadOnly: true},
		{Key: "storage.temp_dir", Tier: FieldTier2App, ValueKind: FieldValueString, EnvVar: EnvTempDir},

		{Key: "streaming.audio_languages", Tier: FieldTier2App, ValueKind: FieldValueStringSlice, EnvVar: EnvStreamingAudioLanguages},
		{Key: "streaming.dash_enabled", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvStreamingDASHEnabled},
		{Key: "streaming.hls_live_from_start", Tier: FieldTier2App, ValueKind: FieldValueBool, EnvVar: EnvStreamingHLSLiveFromStart},
		{Key: "streaming.hls_live_max_bytes", Tier: FieldTier2App, ValueKind: FieldValueByteSize, EnvVar: EnvStreamingHLSLiveMaxBytes},
		{Key: "streaming.hls_live_max_duration", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvStreamingHLSLiveMaxDuration},
		{Key: "streaming.hls_live_stall_timeout", Tier: FieldTier2App, ValueKind: FieldValueDuration, EnvVar: EnvStreamingHLSLiveStallTimeout},
		{Key: "streaming.subtitle_languages", Tier: FieldTier2App, ValueKind: FieldValueStringSlice, EnvVar: EnvStreamingSubtitleLanguages},
		{Key: "streaming.track_selection", Tier: FieldTier2App, ValueKind: FieldValueEnum, EnvVar: EnvStreamingTrackSelection},

		{Key: "webui.dir", Tier: FieldTier1Ops, ValueKind: FieldValueString, EnvVar: EnvWebUIDir, Privileged: true},
		{Key: "webui.enabled", Tier: FieldTier1Ops, ValueKind: FieldValueBool, EnvVar: EnvWebUI},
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
