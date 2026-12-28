package api

import (
	"context"
	"encoding/json/jsontext"
)

// RuntimeConfigStore backs /kakera/api/v1/config*. Callers MUST defer non-nil postWrite (after flushing HTTP response) BEFORE checking err != nil so partial-commit errors never strand retired resources.
type RuntimeConfigStore interface {
	GetConfig(ctx context.Context) (RuntimeConfigSnapshotDTO, error)
	PatchConfig(ctx context.Context, patch map[string]jsontext.Value, temporary, callerAuthenticated bool) (RuntimeConfigMutationDTO, func(), error)
	ResetConfig(ctx context.Context, keys []string, scope string, callerAuthenticated bool) (RuntimeConfigMutationDTO, func(), error)
	ReloadConfig(ctx context.Context, force, callerAuthenticated bool) (ReloadResultDTO, func(), error)
}

type PatchConfigRequest struct {
	Patch     map[string]jsontext.Value `json:"patch"`
	Temporary bool                      `json:"temporary,omitempty"`
}

type ResetConfigRequest struct {
	Keys  []string `json:"keys"`
	Scope string   `json:"scope,omitempty"`
}

type ReloadConfigRequest struct {
	Force bool `json:"force,omitempty"`
}

type ReloadResultDTO struct {
	Reloaded          bool     `json:"reloaded"`
	Unchanged         bool     `json:"unchanged"`
	Applied           []string `json:"applied"`
	DeferredUntilIdle []string `json:"deferred_until_idle"`
	RequiresRestart   []string `json:"requires_restart"`
}

type RuntimeConfigMutationDTO struct {
	Result   ReloadResultDTO          `json:"result"`
	Snapshot RuntimeConfigSnapshotDTO `json:"snapshot"`
}

// ConfigSchemaDTO exports structured metadata derived directly from host config.AllFieldSpecs() and DefaultConfig().
type ConfigSchemaDTO struct {
	Version  int                    `json:"version"`
	Sections []string               `json:"sections"`
	Fields   []ConfigFieldSchemaDTO `json:"fields"`
}

// ConfigFieldSchemaDTO describes a single canonical dotted config field.
// SecretKind uses "scalar" | "composite" (empty "" omitted for SecretNone).
type ConfigFieldSchemaDTO struct {
	Key                  string         `json:"key"`
	Section              string         `json:"section"`
	Tier                 string         `json:"tier"`
	ValueKind            string         `json:"value_kind"`
	Default              jsontext.Value `json:"default,omitempty"`
	EnvVar               string         `json:"env_var,omitempty"`
	ReadOnly             bool           `json:"read_only,omitempty"`
	StartupOnly          bool           `json:"startup_only,omitempty"`
	Privileged           bool           `json:"privileged,omitempty"`
	DeferredWhenBTActive bool           `json:"deferred_when_bt_active,omitempty"`
	HasSecret            bool           `json:"has_secret,omitempty"`
	SecretKind           string         `json:"secret_kind,omitempty"`
	EnumValues           []string       `json:"enum_values,omitempty"`
}

type RuntimeConfigSnapshotDTO struct {
	Values           RuntimeConfigDTO  `json:"values"`
	Sources          map[string]string `json:"sources"`
	Schema           ConfigSchemaDTO   `json:"schema"`
	DBOverrides      []string          `json:"db_overrides"`
	RuntimeOverrides []string          `json:"runtime_overrides"`
	PendingFields    []string          `json:"pending_fields"`
	BoundAddr        string            `json:"bound_addr"`
	ConfigFile       string            `json:"config_file"`
	HasSecret        bool              `json:"has_secret"`
}

type RuntimeConfigDTO struct {
	Server     ServerConfigDTO     `json:"server"`
	Storage    StorageConfigDTO    `json:"storage"`
	Log        LogConfigDTO        `json:"log"`
	Proxy      ProxyConfigDTO      `json:"proxy"`
	Schedule   ScheduleConfigDTO   `json:"schedule"`
	Network    NetworkConfigDTO    `json:"network"`
	BT         BitTorrentConfigDTO `json:"bt"`
	Hooks      HooksConfigDTO      `json:"hooks"`
	WebUI      WebUIConfigDTO      `json:"webui"`
	API        APIConfigDTO        `json:"api"`
	Compat     CompatConfigDTO     `json:"compat"`
	Automation AutomationConfigDTO `json:"automation"`
	Streaming  StreamingConfigDTO  `json:"streaming"`
	ExtProto   ExtProtoConfigDTO   `json:"extproto"`
	Download   DownloadConfigDTO   `json:"download"`
}

type ServerConfigDTO struct {
	ListenAddr      string `json:"listen_addr"`
	ListenPort      int    `json:"listen_port"`
	Secret          string `json:"secret"`
	CORSAllowOrigin string `json:"cors_allow_origin"`
	TLSCert         string `json:"tls_cert"`
	TLSKey          string `json:"tls_key"`
}

type StorageConfigDTO struct {
	Dir                    string `json:"dir"`
	TempDir                string `json:"temp_dir"`
	StateDir               string `json:"state_dir"`
	DBName                 string `json:"db_name"`
	PartSuffix             string `json:"part_suffix"`
	DiskBufferBudget       string `json:"disk_buffer_budget"`
	DiskBlockSize          string `json:"disk_block_size"`
	DuplicatePolicy        string `json:"duplicate_policy"`
	AutoResume             bool   `json:"auto_resume"`
	HistoryMaxItems        int    `json:"history_max_items"`
	HistoryMaxAgeDays      int    `json:"history_max_age_days"`
	HistoryCleanupScope    string `json:"history_cleanup_scope"`
	HistoryCleanupInterval string `json:"history_cleanup_interval"`
	DiskSpaceMinFree       string `json:"disk_space_min_free"`
	DiskSpaceCheckInterval string `json:"disk_space_check_interval"`
}

type LogConfigDTO struct {
	Level      string `json:"level"`
	Format     string `json:"format"`
	File       string `json:"file"`
	MaxSize    string `json:"max_size"`
	MaxBackups int    `json:"max_backups"`
}

type ProxyRuleDTO struct {
	Kind     string `json:"kind"`
	Pattern  string `json:"pattern,omitempty"`
	Action   string `json:"action"`
	ProxyURL string `json:"proxy_url,omitempty"`
}

type ProxyConfigDTO struct {
	AllProxy string         `json:"all_proxy"`
	NoProxy  []string       `json:"no_proxy"`
	Rules    []ProxyRuleDTO `json:"rules"`
}

type ScheduleConfigDTO struct {
	Enabled      bool            `json:"enabled"`
	DefaultLimit string          `json:"default_limit"`
	Windows      []RateWindowDTO `json:"windows"`
}

type RateWindowDTO struct {
	Days  []string `json:"days"`
	Start string   `json:"start"`
	End   string   `json:"end"`
	Limit string   `json:"limit"`
}

type NetworkConfigDTO struct {
	DNSServers   []string `json:"dns_servers"`
	DoHURL       string   `json:"doh_url"`
	IPPreference string   `json:"ip_preference"`
	EnableHTTP3  bool     `json:"enable_http3"`
	CookiesFile  string   `json:"cookies_file"`
	NetrcEnabled bool     `json:"netrc_enabled"`
	NetrcPath    string   `json:"netrc_path"`
}

type BitTorrentConfigDTO struct {
	Enabled                bool                         `json:"enabled"`
	ListenPort             int                          `json:"listen_port"`
	EnableDHT              bool                         `json:"enable_dht"`
	EnablePEX              bool                         `json:"enable_pex"`
	EnableLPD              bool                         `json:"enable_lpd"`
	EnablePortForwarding   bool                         `json:"enable_port_forwarding"`
	PeerIDPrefix           string                       `json:"peer_id_prefix"`
	UserAgent              string                       `json:"user_agent"`
	TrackerSubscribeURLs   []string                     `json:"tracker_subscribe_urls"`
	TrackerRefreshInterval string                       `json:"tracker_refresh_interval"`
	AntiLeech              BitTorrentAntiLeechConfigDTO `json:"anti_leech"`
}

type BitTorrentAntiLeechConfigDTO struct {
	Enabled                 bool     `json:"enabled"`
	Mode                    string   `json:"mode"`
	BanTTL                  string   `json:"ban_ttl"`
	PersistBans             bool     `json:"persist_bans"`
	UseBuiltinRules         bool     `json:"use_builtin_rules"`
	IgnorePrivateIPs        bool     `json:"ignore_private_ips"`
	StrictTitForTat         bool     `json:"strict_tit_for_tat"`
	StallUploadPauseEnabled bool     `json:"stall_upload_pause_enabled"`
	StallUploadTimeout      string   `json:"stall_upload_timeout"`
	StallUploadMinBytes     string   `json:"stall_upload_min_bytes"`
	ProgressCheatEnabled    bool     `json:"progress_cheat_enabled"`
	MinTorrentSize          string   `json:"min_torrent_size"`
	MinUploadBytes          string   `json:"min_upload_bytes"`
	MaxUnreportedBytes      string   `json:"max_unreported_bytes"`
	MaxProgressDiff         float64  `json:"max_progress_diff"`
	MaxRewindDiff           float64  `json:"max_rewind_diff"`
	MaxUploadRatio          float64  `json:"max_upload_ratio"`
	AllowedCIDRs            []string `json:"allowed_cidrs"`
	BlockedCIDRs            []string `json:"blocked_cidrs"`
	AllowedPeerIDs          []string `json:"allowed_peer_ids"`
	BlockedPeerIDs          []string `json:"blocked_peer_ids"`
	AllowedClientNames      []string `json:"allowed_client_names"`
	BlockedClientNames      []string `json:"blocked_client_names"`
	RuleSubscribeURLs       []string `json:"rule_subscribe_urls"`
	RuleRefreshInterval     string   `json:"rule_refresh_interval"`
}

type HooksConfigDTO struct {
	OnDownloadStart      string             `json:"on_download_start"`
	OnDownloadPause      string             `json:"on_download_pause"`
	OnDownloadStop       string             `json:"on_download_stop"`
	OnDownloadComplete   string             `json:"on_download_complete"`
	OnDownloadError      string             `json:"on_download_error"`
	OnBTDownloadComplete string             `json:"on_bt_download_complete"`
	ShellTimeout         string             `json:"shell_timeout"`
	Webhooks             []WebhookConfigDTO `json:"webhooks"`
}

type WebhookConfigDTO struct {
	URL           string            `json:"url"`
	Secret        string            `json:"secret"`
	Headers       map[string]string `json:"headers"`
	Events        []string          `json:"events"`
	Timeout       string            `json:"timeout"`
	MaxRetries    *int              `json:"max_retries,omitempty"`
	RetryBaseWait string            `json:"retry_base_wait"`
}

type WebUIConfigDTO struct {
	Enabled bool   `json:"enabled"`
	Dir     string `json:"dir"`
}

type APIConfigDTO struct {
	Enabled       bool `json:"enabled"`
	EnableMetrics bool `json:"enable_metrics"`
	EnablePprof   bool `json:"enable_pprof"`
}

type CompatConfigDTO struct {
	Aria2        CompatAria2ConfigDTO    `json:"aria2"`
	QBittorrent  CompatProtocolConfigDTO `json:"qbittorrent"`
	Transmission CompatProtocolConfigDTO `json:"transmission"`
}

type CompatAria2ConfigDTO struct {
	Enabled       bool   `json:"enabled"`
	PathPrefix    string `json:"path_prefix"`
	Secret        string `json:"secret"`
	AllowShutdown bool   `json:"allow_shutdown"`
}

type CompatProtocolConfigDTO struct {
	Enabled    bool   `json:"enabled"`
	PathPrefix string `json:"path_prefix"`
	Username   string `json:"username"`
	Password   string `json:"password"`
}

type AutomationConfigDTO struct {
	Enabled bool           `json:"enabled"`
	Watch   WatchConfigDTO `json:"watch"`
	RSS     RSSConfigDTO   `json:"rss"`
}

type WatchConfigDTO struct {
	Enabled      bool                `json:"enabled"`
	PollInterval string              `json:"poll_interval"`
	SettleDelay  string              `json:"settle_delay"`
	MaxFileSize  string              `json:"max_file_size"`
	Dirs         []WatchDirConfigDTO `json:"dirs"`
}

type WatchDirConfigDTO struct {
	ID                   string   `json:"id"`
	Path                 string   `json:"path"`
	Enabled              bool     `json:"enabled"`
	Recursive            bool     `json:"recursive"`
	MapSubdirsToCategory bool     `json:"map_subdirs_to_category"`
	AutoCreateCategory   bool     `json:"auto_create_category"`
	Category             string   `json:"category"`
	Tags                 []string `json:"tags"`
	SaveDir              string   `json:"save_dir"`
	Paused               bool     `json:"paused"`
	OnSuccess            string   `json:"on_success"`
	OnError              string   `json:"on_error"`
	Patterns             []string `json:"patterns"`
}

type RSSConfigDTO struct {
	Enabled              bool   `json:"enabled"`
	DefaultInterval      string `json:"default_interval"`
	MinInterval          string `json:"min_interval"`
	FetchTimeout         string `json:"fetch_timeout"`
	MaxFeedBytes         string `json:"max_feed_bytes"`
	MaxConcurrentFetches int    `json:"max_concurrent_fetches"`
	MaxItemsPerFeed      int    `json:"max_items_per_feed"`
	SeenRetentionDays    int    `json:"seen_retention_days"`
}

// StreamingConfigDTO 映射流媒体（HLS / DASH）运行时配置的 API v1 视图。
type StreamingConfigDTO struct {
	DASHEnabled         bool     `json:"dash_enabled"`
	TrackSelection      string   `json:"track_selection"`
	AudioLanguages      []string `json:"audio_languages"`
	SubtitleLanguages   []string `json:"subtitle_languages"`
	HLSLiveMaxDuration  string   `json:"hls_live_max_duration"`
	HLSLiveMaxBytes     string   `json:"hls_live_max_bytes"`
	HLSLiveStallTimeout string   `json:"hls_live_stall_timeout"`
	HLSLiveFromStart    bool     `json:"hls_live_from_start"`
}

type ExtProtoConfigDTO struct {
	S3   S3ConfigDTO   `json:"s3"`
	SFTP SFTPConfigDTO `json:"sftp"`
}

type S3ConfigDTO struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	UsePathStyle    bool   `json:"use_path_style"`
	SkipVerifyTLS   bool   `json:"skip_verify_tls"`
}

type SFTPConfigDTO struct {
	KnownHostsFile string `json:"known_hosts_file"`
	Username       string `json:"username"`
	Password       string `json:"password"`
	PrivateKeyFile string `json:"private_key_file"`
	Passphrase     string `json:"passphrase"`
}

// DownloadConfigDTO 映射全局 download.* 选项的 API v1 视图（23 个字段，与 option.GlobalKeys 一一对应）。
type DownloadConfigDTO struct {
	MaxOverallDownloadLimit string   `json:"max_overall_download_limit"`
	MaxOverallUploadLimit   string   `json:"max_overall_upload_limit"`
	MaxConcurrentDownloads  int      `json:"max_concurrent_downloads"`
	MaxConnectionPerServer  int      `json:"max_connection_per_server"`
	Split                   int      `json:"split"`
	MinSplitSize            string   `json:"min_split_size"`
	MaxDownloadLimit        string   `json:"max_download_limit"`
	MaxUploadLimit          string   `json:"max_upload_limit"`
	Header                  []string `json:"header"`
	UserAgent               string   `json:"user_agent"`
	Referer                 string   `json:"referer"`
	SeedRatio               float64  `json:"seed_ratio"`
	SeedTime                string   `json:"seed_time"`
	MaxTries                int      `json:"max_tries"`
	RetryWait               string   `json:"retry_wait"`
	Timeout                 string   `json:"timeout"`
	ConnectTimeout          string   `json:"connect_timeout"`
	LowestSpeedLimit        string   `json:"lowest_speed_limit"`
	AutoFileRenaming        bool     `json:"auto_file_renaming"`
	AllowOverwrite          bool     `json:"allow_overwrite"`
	Continue                bool     `json:"continue"`
	CheckCertificate        bool     `json:"check_certificate"`
	BTSequential            bool     `json:"bt_sequential"`
}
