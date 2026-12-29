package config

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	kiB = 1 << 10
	miB = 1 << 20
)

const (
	DefaultListenAddr          = "127.0.0.1"
	DefaultListenPort          = 6800
	DefaultCORSAllowOrigin     = "*"
	DefaultDBName              = "kakera.db"
	DefaultPartSuffix          = ".part"
	DefaultDiskBufferBudget    = 64 * miB
	DefaultDiskBlockSize       = 512 * kiB
	DefaultDuplicatePolicy     = "reject"
	DefaultAutoResume          = true
	DefaultHistoryMaxItems     = 0
	DefaultHistoryMaxAgeDays   = 0
	DefaultHistoryCleanupScope = string(sys.HistoryCleanupScopeCompleted)
	DefaultHistoryCleanupIntvl = time.Hour
	DefaultDiskSpaceMinFree    = int64(0)
	DefaultDiskSpaceCheckIntvl = 30 * time.Second
	DefaultLogLevel            = "info"
	DefaultLogFormat           = "text"
	DefaultLogMaxSize          = 50 * miB
	DefaultLogMaxBackups       = 3

	DefaultIPPreference = sys.IPPreferenceAuto
	DefaultEnableHTTP3  = true

	DefaultBTEnabled                = true
	DefaultBTListenPort             = 26881
	DefaultBTEnableDHT              = true
	DefaultBTEnablePEX              = true
	DefaultBTEnableLPD              = false
	DefaultBTEnablePortForwarding   = true
	DefaultBTPeerIDPrefix           = "-KK0100-"
	DefaultBTUserAgent              = "Kakera/0.1.0"
	DefaultBTTrackerRefreshInterval = 24 * time.Hour

	DefaultBTAntiLeechEnabled                 = false
	DefaultBTAntiLeechMode                    = "ban"
	DefaultBTAntiLeechBanTTL                  = 24 * time.Hour
	DefaultBTAntiLeechPersistBans             = true
	DefaultBTAntiLeechUseBuiltinRules         = true
	DefaultBTAntiLeechIgnorePrivateIPs        = true
	DefaultBTAntiLeechStrictTitForTat         = true
	DefaultBTAntiLeechStallUploadPauseEnabled = true
	DefaultBTAntiLeechStallUploadTimeout      = 10 * time.Minute
	DefaultBTAntiLeechStallUploadMinBytes     = 64 * miB
	DefaultBTAntiLeechProgressCheatEnabled    = true
	DefaultBTAntiLeechMinTorrentSize          = 32 * miB
	DefaultBTAntiLeechMinUploadBytes          = 32 * miB
	DefaultBTAntiLeechMaxUnreportedBytes      = 64 * miB
	DefaultBTAntiLeechMaxProgressDiff         = 0.10
	DefaultBTAntiLeechMaxRewindDiff           = 0.05
	DefaultBTAntiLeechMaxUploadRatio          = 1.10
	DefaultBTAntiLeechRuleRefreshInterval     = 6 * time.Hour

	DefaultScheduleEnabled  = false
	DefaultAPIEnabled       = true
	DefaultAPIEnableMetrics = true
	DefaultAPIEnablePprof   = false

	DefaultHookShellTimeout     = hook.DefaultShellTimeout
	DefaultWebhookTimeout       = hook.DefaultWebhookTimeout
	DefaultWebhookMaxRetries    = hook.DefaultWebhookMaxRetries
	DefaultWebhookRetryBaseWait = hook.DefaultWebhookRetryBaseWait

	DefaultWebUIEnabled                 = true
	DefaultCompatUsername               = "admin"
	DefaultCompatAria2PathPrefix        = ""
	DefaultCompatQBittorrentPathPrefix  = ""
	DefaultCompatTransmissionPathPrefix = ""

	MaxConfigFileBytes = 1 * miB
)

type YAMLConfig struct {
	Server     YAMLServerConfig     `yaml:"server,omitempty"`
	Storage    YAMLStorageConfig    `yaml:"storage,omitempty"`
	Log        YAMLLogConfig        `yaml:"log,omitempty"`
	Proxy      YAMLProxyConfig      `yaml:"proxy,omitempty"`
	Schedule   YAMLScheduleConfig   `yaml:"schedule,omitempty"`
	Network    YAMLNetworkConfig    `yaml:"network,omitempty"`
	BT         YAMLBitTorrentConfig `yaml:"bt,omitempty"`
	Hooks      YAMLHooksConfig      `yaml:"hooks,omitempty"`
	WebUI      YAMLWebUIConfig      `yaml:"webui,omitempty"`
	API        YAMLAPIConfig        `yaml:"api,omitempty"`
	Compat     YAMLCompatConfig     `yaml:"compat,omitempty"`
	Automation YAMLAutomationConfig `yaml:"automation,omitempty"`
	Streaming  YAMLStreamingConfig  `yaml:"streaming,omitempty"`
	ExtProto   YAMLExtProtoConfig   `yaml:"extproto,omitempty"`
	Download   YAMLDownloadConfig   `yaml:"download,omitempty"`
}

type YAMLServerConfig struct {
	ListenAddr      string  `yaml:"listen_addr,omitempty"`
	ListenPort      *int    `yaml:"listen_port,omitempty"`
	Secret          string  `yaml:"secret,omitempty"`
	CORSAllowOrigin *string `yaml:"cors_allow_origin,omitempty"`
	TLSCert         string  `yaml:"tls_cert,omitempty"`
	TLSKey          string  `yaml:"tls_key,omitempty"`
}

type YAMLStorageConfig struct {
	Dir                    string              `yaml:"dir,omitempty"`
	TempDir                string              `yaml:"temp_dir,omitempty"`
	StateDir               string              `yaml:"state_dir,omitempty"`
	DBName                 string              `yaml:"db_name,omitempty"`
	PartSuffix             string              `yaml:"part_suffix,omitempty"`
	DiskBufferBudget       string              `yaml:"disk_buffer_budget,omitempty"`
	DiskBlockSize          string              `yaml:"disk_block_size,omitempty"`
	DuplicatePolicy        string              `yaml:"duplicate_policy,omitempty"`
	AutoResume             *bool               `yaml:"auto_resume,omitempty"`
	HistoryMaxItems        *int                `yaml:"history_max_items,omitempty"`
	HistoryMaxAgeDays      *int                `yaml:"history_max_age_days,omitempty"`
	HistoryCleanupScope    string              `yaml:"history_cleanup_scope,omitempty"`
	HistoryCleanupInterval *algebraic.Duration `yaml:"history_cleanup_interval,omitempty"`
	DiskSpaceMinFree       string              `yaml:"disk_space_min_free,omitempty"`
	DiskSpaceCheckInterval *algebraic.Duration `yaml:"disk_space_check_interval,omitempty"`
}

type YAMLLogConfig struct {
	Level      string `yaml:"level,omitempty"`
	Format     string `yaml:"format,omitempty"`
	File       string `yaml:"file,omitempty"`
	MaxSize    string `yaml:"max_size,omitempty"`
	MaxBackups *int   `yaml:"max_backups,omitempty"`
}

type YAMLProxyConfig struct {
	AllProxy string                `yaml:"all_proxy,omitempty"`
	NoProxy  []string              `yaml:"no_proxy,omitempty"`
	Rules    []YAMLProxyRuleConfig `yaml:"rules,omitempty"`
}

type YAMLProxyRuleConfig struct {
	Kind     string `yaml:"kind" json:"kind"`
	Pattern  string `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	Action   string `yaml:"action" json:"action"`
	ProxyURL string `yaml:"proxy_url,omitempty" json:"proxy_url,omitempty"`
}

type YAMLScheduleConfig struct {
	Enabled      *bool                  `yaml:"enabled,omitempty"`
	DefaultLimit *option.ByteRate       `yaml:"default_limit,omitempty"`
	Windows      []YAMLRateWindowConfig `yaml:"windows,omitempty"`
}

type YAMLRateWindowConfig struct {
	Days  []string         `yaml:"days,omitempty" json:"days,omitempty"`
	Start string           `yaml:"start" json:"start"`
	End   string           `yaml:"end" json:"end"`
	Limit *option.ByteRate `yaml:"limit,omitempty" json:"limit,omitempty"`
}

type YAMLNetworkConfig struct {
	DNSServers   []string `yaml:"dns_servers,omitempty"`
	DoHURL       string   `yaml:"doh_url,omitempty"`
	IPPreference string   `yaml:"ip_preference,omitempty"`
	EnableHTTP3  *bool    `yaml:"enable_http3,omitempty"`
	CookiesFile  string   `yaml:"cookies_file,omitempty"`
	NetrcEnabled *bool    `yaml:"netrc_enabled,omitempty"`
	NetrcPath    string   `yaml:"netrc_path,omitempty"`
}

type YAMLBitTorrentConfig struct {
	Enabled                *bool                         `yaml:"enabled,omitempty"`
	ListenPort             *int                          `yaml:"listen_port,omitempty"`
	EnableDHT              *bool                         `yaml:"enable_dht,omitempty"`
	EnablePEX              *bool                         `yaml:"enable_pex,omitempty"`
	EnableLPD              *bool                         `yaml:"enable_lpd,omitempty"`
	EnablePortForwarding   *bool                         `yaml:"enable_port_forwarding,omitempty"`
	PeerIDPrefix           string                        `yaml:"peer_id_prefix,omitempty"`
	UserAgent              string                        `yaml:"user_agent,omitempty"`
	TrackerSubscribeURLs   []string                      `yaml:"tracker_subscribe_urls,omitempty"`
	TrackerRefreshInterval *algebraic.Duration           `yaml:"tracker_refresh_interval,omitempty"`
	AntiLeech              YAMLBitTorrentAntiLeechConfig `yaml:"anti_leech,omitempty"`
}

type YAMLBitTorrentAntiLeechConfig struct {
	Enabled                 *bool               `yaml:"enabled,omitempty"`
	Mode                    string              `yaml:"mode,omitempty"`
	BanTTL                  *algebraic.Duration `yaml:"ban_ttl,omitempty"`
	PersistBans             *bool               `yaml:"persist_bans,omitempty"`
	UseBuiltinRules         *bool               `yaml:"use_builtin_rules,omitempty"`
	IgnorePrivateIPs        *bool               `yaml:"ignore_private_ips,omitempty"`
	StrictTitForTat         *bool               `yaml:"strict_tit_for_tat,omitempty"`
	StallUploadPauseEnabled *bool               `yaml:"stall_upload_pause_enabled,omitempty"`
	StallUploadTimeout      *algebraic.Duration `yaml:"stall_upload_timeout,omitempty"`
	StallUploadMinBytes     string              `yaml:"stall_upload_min_bytes,omitempty"`
	ProgressCheatEnabled    *bool               `yaml:"progress_cheat_enabled,omitempty"`
	MinTorrentSize          string              `yaml:"min_torrent_size,omitempty"`
	MinUploadBytes          string              `yaml:"min_upload_bytes,omitempty"`
	MaxUnreportedBytes      string              `yaml:"max_unreported_bytes,omitempty"`
	MaxProgressDiff         *float64            `yaml:"max_progress_diff,omitempty"`
	MaxRewindDiff           *float64            `yaml:"max_rewind_diff,omitempty"`
	MaxUploadRatio          *float64            `yaml:"max_upload_ratio,omitempty"`
	AllowedCIDRs            []string            `yaml:"allowed_cidrs,omitempty"`
	BlockedCIDRs            []string            `yaml:"blocked_cidrs,omitempty"`
	AllowedPeerIDs          []string            `yaml:"allowed_peer_ids,omitempty"`
	BlockedPeerIDs          []string            `yaml:"blocked_peer_ids,omitempty"`
	AllowedClientNames      []string            `yaml:"allowed_client_names,omitempty"`
	BlockedClientNames      []string            `yaml:"blocked_client_names,omitempty"`
	RuleSubscribeURLs       []string            `yaml:"rule_subscribe_urls,omitempty"`
	RuleRefreshInterval     *algebraic.Duration `yaml:"rule_refresh_interval,omitempty"`
}

type YAMLHooksConfig struct {
	OnDownloadStart      string              `yaml:"on_download_start,omitempty"`
	OnDownloadPause      string              `yaml:"on_download_pause,omitempty"`
	OnDownloadStop       string              `yaml:"on_download_stop,omitempty"`
	OnDownloadComplete   string              `yaml:"on_download_complete,omitempty"`
	OnDownloadError      string              `yaml:"on_download_error,omitempty"`
	OnBTDownloadComplete string              `yaml:"on_bt_download_complete,omitempty"`
	ShellTimeout         *algebraic.Duration `yaml:"shell_timeout,omitempty"`
	Webhooks             []YAMLWebhookConfig `yaml:"webhooks,omitempty"`
}

type YAMLWebhookConfig struct {
	URL           string              `yaml:"url" json:"url"`
	Secret        string              `yaml:"secret,omitempty" json:"secret,omitempty"`
	Headers       map[string]string   `yaml:"headers,omitempty" json:"headers,omitempty"`
	Events        []string            `yaml:"events,omitempty" json:"events,omitempty"`
	Timeout       *algebraic.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries    *int                `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	RetryBaseWait *algebraic.Duration `yaml:"retry_base_wait,omitempty" json:"retry_base_wait,omitempty"`
}

type YAMLWebUIConfig struct {
	Enabled *bool  `yaml:"enabled,omitempty"`
	Dir     string `yaml:"dir,omitempty"`
}

type YAMLAPIConfig struct {
	Enabled       *bool `yaml:"enabled,omitempty"`
	EnableMetrics *bool `yaml:"enable_metrics,omitempty"`
	EnablePprof   *bool `yaml:"enable_pprof,omitempty"`
}

type YAMLCompatConfig struct {
	Aria2        YAMLCompatAria2Config    `yaml:"aria2,omitempty"`
	QBittorrent  YAMLCompatProtocolConfig `yaml:"qbittorrent,omitempty"`
	Transmission YAMLCompatProtocolConfig `yaml:"transmission,omitempty"`
}

type YAMLCompatAria2Config struct {
	Enabled       *bool  `yaml:"enabled,omitempty"`
	PathPrefix    string `yaml:"path_prefix,omitempty"`
	Secret        string `yaml:"secret,omitempty"`
	AllowShutdown *bool  `yaml:"allow_shutdown,omitempty"`
}

type YAMLCompatProtocolConfig struct {
	Enabled    *bool   `yaml:"enabled,omitempty"`
	PathPrefix string  `yaml:"path_prefix,omitempty"`
	Username   *string `yaml:"username,omitempty"`
	Password   string  `yaml:"password,omitempty"`
}

type YAMLAutomationConfig struct {
	Enabled  *bool              `yaml:"enabled,omitempty"`
	Watch    YAMLWatchConfig    `yaml:"watch,omitempty"`
	RSS      YAMLRSSConfig      `yaml:"rss,omitempty"`
	Relocate YAMLRelocateConfig `yaml:"relocate,omitempty"`
}

type YAMLRelocateConfig struct {
	Enabled              *bool                           `yaml:"enabled,omitempty"`
	PollInterval         *algebraic.Duration             `yaml:"poll_interval,omitempty"`
	EventDebounce        *algebraic.Duration             `yaml:"event_debounce,omitempty"`
	SettleDelay          *algebraic.Duration             `yaml:"settle_delay,omitempty"`
	HTTPTimeout          *algebraic.Duration             `yaml:"http_timeout,omitempty"`
	MaxResponseBytes     string                          `yaml:"max_response_bytes,omitempty"`
	HistoryRetentionDays *int                            `yaml:"history_retention_days,omitempty"`
	Rules                []automation.RelocateRuleConfig `yaml:"rules,omitempty"`
}

type YAMLWatchConfig struct {
	Enabled      *bool                `yaml:"enabled,omitempty"`
	PollInterval *algebraic.Duration  `yaml:"poll_interval,omitempty"`
	SettleDelay  *algebraic.Duration  `yaml:"settle_delay,omitempty"`
	MaxFileSize  string               `yaml:"max_file_size,omitempty"`
	Dirs         []YAMLWatchDirConfig `yaml:"dirs,omitempty"`
}

type YAMLWatchDirConfig struct {
	ID                   string   `yaml:"id" json:"id"`
	Path                 string   `yaml:"path" json:"path"`
	Enabled              *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Recursive            bool     `yaml:"recursive,omitempty" json:"recursive,omitempty"`
	MapSubdirsToCategory bool     `yaml:"map_subdirs_to_category,omitempty" json:"map_subdirs_to_category,omitempty"`
	AutoCreateCategory   bool     `yaml:"auto_create_category,omitempty" json:"auto_create_category,omitempty"`
	Category             string   `yaml:"category,omitempty" json:"category,omitempty"`
	Tags                 []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	SaveDir              string   `yaml:"save_dir,omitempty" json:"save_dir,omitempty"`
	Paused               bool     `yaml:"paused,omitempty" json:"paused,omitempty"`
	OnSuccess            string   `yaml:"on_success,omitempty" json:"on_success,omitempty"`
	OnError              string   `yaml:"on_error,omitempty" json:"on_error,omitempty"`
	Patterns             []string `yaml:"patterns,omitempty" json:"patterns,omitempty"`
}

type YAMLRSSConfig struct {
	Enabled              *bool               `yaml:"enabled,omitempty"`
	DefaultInterval      *algebraic.Duration `yaml:"default_interval,omitempty"`
	MinInterval          *algebraic.Duration `yaml:"min_interval,omitempty"`
	FetchTimeout         *algebraic.Duration `yaml:"fetch_timeout,omitempty"`
	MaxFeedBytes         string              `yaml:"max_feed_bytes,omitempty"`
	MaxConcurrentFetches *int                `yaml:"max_concurrent_fetches,omitempty"`
	MaxItemsPerFeed      *int                `yaml:"max_items_per_feed,omitempty"`
	SeenRetentionDays    *int                `yaml:"seen_retention_days,omitempty"`
}

// YAMLStreamingConfig 映射配置文件中的 streaming.* 字段。
type YAMLStreamingConfig struct {
	DASHEnabled         *bool               `yaml:"dash_enabled,omitempty"`
	TrackSelection      string              `yaml:"track_selection,omitempty"`
	AudioLanguages      []string            `yaml:"audio_languages,omitempty"`
	SubtitleLanguages   []string            `yaml:"subtitle_languages,omitempty"`
	HLSLiveMaxDuration  *algebraic.Duration `yaml:"hls_live_max_duration,omitempty"`
	HLSLiveMaxBytes     string              `yaml:"hls_live_max_bytes,omitempty"`
	HLSLiveStallTimeout *algebraic.Duration `yaml:"hls_live_stall_timeout,omitempty"`
	HLSLiveFromStart    *bool               `yaml:"hls_live_from_start,omitempty"`
}

type YAMLExtProtoConfig struct {
	S3   YAMLS3Config   `yaml:"s3,omitempty"`
	SFTP YAMLSFTPConfig `yaml:"sftp,omitempty"`
}

type YAMLS3Config struct {
	Endpoint        string `yaml:"endpoint,omitempty"`
	Region          string `yaml:"region,omitempty"`
	AccessKeyID     string `yaml:"access_key_id,omitempty"`
	SecretAccessKey string `yaml:"secret_access_key,omitempty"`
	UsePathStyle    *bool  `yaml:"use_path_style,omitempty"`
	SkipVerifyTLS   *bool  `yaml:"skip_verify_tls,omitempty"`
}

type YAMLSFTPConfig struct {
	KnownHostsFile string `yaml:"known_hosts_file,omitempty"`
	Username       string `yaml:"username,omitempty"`
	Password       string `yaml:"password,omitempty"`
	PrivateKeyFile string `yaml:"private_key_file,omitempty"`
	Passphrase     string `yaml:"passphrase,omitempty"`
}

type YAMLDownloadConfig struct {
	MaxConnectionPerServer  *int                `yaml:"max_connection_per_server,omitempty"`
	Split                   *int                `yaml:"split,omitempty"`
	MinSplitSize            *option.ByteSize    `yaml:"min_split_size,omitempty"`
	MaxDownloadLimit        *option.ByteRate    `yaml:"max_download_limit,omitempty"`
	MaxOverallDownloadLimit *option.ByteRate    `yaml:"max_overall_download_limit,omitempty"`
	MaxUploadLimit          *option.ByteRate    `yaml:"max_upload_limit,omitempty"`
	MaxOverallUploadLimit   *option.ByteRate    `yaml:"max_overall_upload_limit,omitempty"`
	MaxConcurrentDownloads  *int                `yaml:"max_concurrent_downloads,omitempty"`
	Header                  *[]string           `yaml:"header,omitempty"`
	UserAgent               *string             `yaml:"user_agent,omitempty"`
	Referer                 *string             `yaml:"referer,omitempty"`
	SeedRatio               *float64            `yaml:"seed_ratio,omitempty"`
	SeedTime                *option.SeedTime    `yaml:"seed_time,omitempty"`
	MaxTries                *int                `yaml:"max_tries,omitempty"`
	RetryWait               *algebraic.Duration `yaml:"retry_wait,omitempty"`
	Timeout                 *algebraic.Duration `yaml:"timeout,omitempty"`
	ConnectTimeout          *algebraic.Duration `yaml:"connect_timeout,omitempty"`
	LowestSpeedLimit        *option.ByteRate    `yaml:"lowest_speed_limit,omitempty"`
	AutoFileRenaming        *bool               `yaml:"auto_file_renaming,omitempty"`
	AllowOverwrite          *bool               `yaml:"allow_overwrite,omitempty"`
	Continue                *bool               `yaml:"continue,omitempty"`
	CheckCertificate        *bool               `yaml:"check_certificate,omitempty"`
	BTSequential            *bool               `yaml:"bt_sequential,omitempty"`
}

type Config struct {
	Server     ServerConfig
	Storage    StorageConfig
	Log        LogConfig
	Proxy      ProxyConfig
	Schedule   ScheduleConfig
	Network    NetworkConfig
	BT         BitTorrentConfig
	Hooks      HooksConfig
	WebUI      WebUIConfig
	API        APIConfig
	Compat     CompatConfig
	Automation AutomationConfig
	Streaming  StreamingConfig
	ExtProto   ExtProtoConfig
	Download   option.GlobalOptions
}

type ServerConfig struct {
	ListenAddr      string
	ListenPort      int
	Secret          secret.Box
	CORSAllowOrigin string
	TLSCert         string
	TLSKey          string
}

type StorageConfig struct {
	Dir                    string
	TempDir                string
	StateDir               string
	DBName                 string
	PartSuffix             string
	DiskBufferBudget       option.ByteSize
	DiskBlockSize          option.ByteSize
	DuplicatePolicy        string
	AutoResume             bool
	HistoryMaxItems        int
	HistoryMaxAgeDays      int
	HistoryCleanupScope    string
	HistoryCleanupInterval algebraic.Duration
	DiskSpaceMinFree       option.ByteSize
	DiskSpaceCheckInterval algebraic.Duration
}

type LogConfig struct {
	Level      string
	Format     string
	File       string
	MaxSize    option.ByteSize
	MaxBackups int
}

type ProxyConfig struct {
	Target  ports.ProxyTarget
	NoProxy []string
	Rules   []ProxyRuleConfig
}

type ProxyRuleConfig struct {
	Kind    sys.ProxyRuleKind
	Pattern string
	Target  ports.ProxyTarget
}

type ScheduleConfig struct {
	Enabled      bool
	DefaultLimit option.ByteRate
	Windows      []RateWindowConfig
}

type RateWindowConfig struct {
	Days        []time.Weekday
	StartMinute int
	EndMinute   int
	Limit       option.ByteRate
}

type NetworkConfig struct {
	DNSServers   []string
	DoHURL       string
	IPPreference sys.IPPreference
	EnableHTTP3  bool
	CookiesFile  string
	NetrcEnabled bool
	NetrcPath    string
}

type BitTorrentConfig struct {
	Enabled                bool
	ListenPort             int
	EnableDHT              bool
	EnablePEX              bool
	EnableLPD              bool
	EnablePortForwarding   bool
	PeerIDPrefix           string
	UserAgent              string
	TrackerSubscribeURLs   []string
	TrackerRefreshInterval algebraic.Duration
	AntiLeech              BitTorrentAntiLeechConfig
}

type BitTorrentAntiLeechConfig struct {
	Enabled                 bool
	Mode                    string
	BanTTL                  algebraic.Duration
	PersistBans             bool
	UseBuiltinRules         bool
	IgnorePrivateIPs        bool
	StrictTitForTat         bool
	StallUploadPauseEnabled bool
	StallUploadTimeout      algebraic.Duration
	StallUploadMinBytes     option.ByteSize
	ProgressCheatEnabled    bool
	MinTorrentSize          option.ByteSize
	MinUploadBytes          option.ByteSize
	MaxUnreportedBytes      option.ByteSize
	MaxProgressDiff         float64
	MaxRewindDiff           float64
	MaxUploadRatio          float64
	AllowedCIDRs            []string
	BlockedCIDRs            []string
	AllowedPeerIDs          []string
	BlockedPeerIDs          []string
	AllowedClientNames      []string
	BlockedClientNames      []string
	RuleSubscribeURLs       []string
	RuleRefreshInterval     algebraic.Duration
}

type HooksConfig struct {
	Scripts      map[fsm.HookKind]string
	ShellTimeout algebraic.Duration
	Webhooks     []WebhookConfig
}

func (h HooksConfig) HasTargets() bool {
	return len(h.Scripts) > 0 || len(h.Webhooks) > 0
}

type WebhookConfig struct {
	URL           string
	Secret        secret.Box
	Headers       map[string]string
	Events        []fsm.HookKind
	Timeout       algebraic.Duration
	MaxRetries    algebraic.Option[int]
	RetryBaseWait algebraic.Duration
}

type WebUIConfig struct {
	Enabled bool
	Dir     string
}

type APIConfig struct {
	Enabled       bool
	EnableMetrics bool
	EnablePprof   bool
}

type ExtProtoConfig struct {
	S3   S3Config
	SFTP SFTPConfig
}

type S3Config struct {
	Endpoint        string
	Region          string
	AccessKeyID     string
	SecretAccessKey secret.Box
	UsePathStyle    bool
	SkipVerifyTLS   bool
}

type SFTPConfig struct {
	KnownHostsFile string
	Username       string
	Password       secret.Box
	PrivateKeyFile string
	Passphrase     secret.Box
}

type ClosableProxyRouter interface {
	ports.ProxyRouter
	io.Closer
}

func DefaultConfig() *Config {
	budget, _ := option.NewByteSize(DefaultDiskBufferBudget)
	block, _ := option.NewByteSize(DefaultDiskBlockSize)
	logMax, _ := option.NewByteSize(DefaultLogMaxSize)
	alStallMin, _ := option.NewByteSize(DefaultBTAntiLeechStallUploadMinBytes)
	alMinTor, _ := option.NewByteSize(DefaultBTAntiLeechMinTorrentSize)
	alMinUp, _ := option.NewByteSize(DefaultBTAntiLeechMinUploadBytes)
	alMaxUnrep, _ := option.NewByteSize(DefaultBTAntiLeechMaxUnreportedBytes)
	return &Config{
		Server: ServerConfig{
			ListenAddr:      DefaultListenAddr,
			ListenPort:      DefaultListenPort,
			CORSAllowOrigin: DefaultCORSAllowOrigin,
		},
		Storage: StorageConfig{
			DBName:                 DefaultDBName,
			PartSuffix:             DefaultPartSuffix,
			DiskBufferBudget:       budget,
			DiskBlockSize:          block,
			DuplicatePolicy:        DefaultDuplicatePolicy,
			AutoResume:             DefaultAutoResume,
			HistoryMaxItems:        DefaultHistoryMaxItems,
			HistoryMaxAgeDays:      DefaultHistoryMaxAgeDays,
			HistoryCleanupScope:    DefaultHistoryCleanupScope,
			HistoryCleanupInterval: algebraic.FromStdDuration(DefaultHistoryCleanupIntvl),
			DiskSpaceCheckInterval: algebraic.FromStdDuration(DefaultDiskSpaceCheckIntvl),
		},
		Log: LogConfig{
			Level:      DefaultLogLevel,
			Format:     DefaultLogFormat,
			MaxSize:    logMax,
			MaxBackups: DefaultLogMaxBackups,
		},
		Proxy: ProxyConfig{
			Target: ports.ProxyTarget{Kind: ports.ProxyKindDirect},
		},
		Schedule: ScheduleConfig{
			Enabled:      DefaultScheduleEnabled,
			DefaultLimit: option.UnlimitedByteRate(),
		},
		Network: NetworkConfig{
			IPPreference: DefaultIPPreference,
			EnableHTTP3:  DefaultEnableHTTP3,
			NetrcEnabled: DefaultNetworkNetrcEnabled,
		},
		BT: BitTorrentConfig{
			Enabled:                DefaultBTEnabled,
			ListenPort:             DefaultBTListenPort,
			EnableDHT:              DefaultBTEnableDHT,
			EnablePEX:              DefaultBTEnablePEX,
			EnableLPD:              DefaultBTEnableLPD,
			EnablePortForwarding:   DefaultBTEnablePortForwarding,
			PeerIDPrefix:           DefaultBTPeerIDPrefix,
			UserAgent:              DefaultBTUserAgent,
			TrackerRefreshInterval: algebraic.FromStdDuration(DefaultBTTrackerRefreshInterval),
			AntiLeech: BitTorrentAntiLeechConfig{
				Enabled:                 DefaultBTAntiLeechEnabled,
				Mode:                    DefaultBTAntiLeechMode,
				BanTTL:                  algebraic.FromStdDuration(DefaultBTAntiLeechBanTTL),
				PersistBans:             DefaultBTAntiLeechPersistBans,
				UseBuiltinRules:         DefaultBTAntiLeechUseBuiltinRules,
				IgnorePrivateIPs:        DefaultBTAntiLeechIgnorePrivateIPs,
				StrictTitForTat:         DefaultBTAntiLeechStrictTitForTat,
				StallUploadPauseEnabled: DefaultBTAntiLeechStallUploadPauseEnabled,
				StallUploadTimeout:      algebraic.FromStdDuration(DefaultBTAntiLeechStallUploadTimeout),
				StallUploadMinBytes:     alStallMin,
				ProgressCheatEnabled:    DefaultBTAntiLeechProgressCheatEnabled,
				MinTorrentSize:          alMinTor,
				MinUploadBytes:          alMinUp,
				MaxUnreportedBytes:      alMaxUnrep,
				MaxProgressDiff:         DefaultBTAntiLeechMaxProgressDiff,
				MaxRewindDiff:           DefaultBTAntiLeechMaxRewindDiff,
				MaxUploadRatio:          DefaultBTAntiLeechMaxUploadRatio,
				RuleRefreshInterval:     algebraic.FromStdDuration(DefaultBTAntiLeechRuleRefreshInterval),
			},
		},
		Hooks: HooksConfig{
			ShellTimeout: algebraic.FromStdDuration(DefaultHookShellTimeout),
		},
		WebUI: WebUIConfig{
			Enabled: DefaultWebUIEnabled,
		},
		API: APIConfig{
			Enabled:       DefaultAPIEnabled,
			EnableMetrics: DefaultAPIEnableMetrics,
			EnablePprof:   DefaultAPIEnablePprof,
		},
		Compat: CompatConfig{
			Aria2: CompatAria2Config{
				PathPrefix: DefaultCompatAria2PathPrefix,
			},
			QBittorrent: CompatProtocolConfig{
				PathPrefix: DefaultCompatQBittorrentPathPrefix,
				Username:   DefaultCompatUsername,
			},
			Transmission: CompatProtocolConfig{
				PathPrefix: DefaultCompatTransmissionPathPrefix,
				Username:   DefaultCompatUsername,
			},
		},
		Automation: defaultAutomationConfig(),
		Streaming:  defaultStreamingConfig(),
		Download:   option.DefaultGlobalOptions(),
	}
}

func (c *Config) GlobalOptions() option.GlobalOptions {
	if c == nil {
		return option.DefaultGlobalOptions()
	}
	return c.Download.Clone()
}

func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	return validateRuntimeConfig(c)
}

func (c *Config) BuildHookConfig() (hook.Config, error) {
	if c == nil {
		return hook.Config{}, fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	if err := validateHooksConfig(&c.Hooks); err != nil {
		return hook.Config{}, err
	}
	var scripts map[fsm.HookKind]string
	if len(c.Hooks.Scripts) > 0 {
		scripts = maps.Clone(c.Hooks.Scripts)
	}
	var webhooks []hook.WebhookTarget
	if len(c.Hooks.Webhooks) > 0 {
		webhooks = make([]hook.WebhookTarget, len(c.Hooks.Webhooks))
		for i, w := range c.Hooks.Webhooks {
			retryPolicy := hook.DefaultRetries()
			if n, ok := w.MaxRetries.Get(); ok {
				if n == 0 {
					retryPolicy = hook.NoRetries()
				} else {
					retryPolicy = hook.FixedRetries(uint(n))
				}
			}
			webhooks[i] = hook.WebhookTarget{
				URL:           w.URL,
				Secret:        w.Secret,
				Headers:       maps.Clone(w.Headers),
				Events:        slices.Clone(w.Events),
				Timeout:       w.Timeout.Std(),
				RetryPolicy:   retryPolicy,
				RetryBaseWait: w.RetryBaseWait.Std(),
			}
		}
	}
	return hook.Config{
		Scripts:      scripts,
		ShellTimeout: c.Hooks.ShellTimeout.Std(),
		Webhooks:     webhooks,
	}, nil
}

func (c *Config) NewDNSResolver() (*sys.CustomDNSResolver, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	if !c.Network.IPPreference.IsValid() {
		return nil, fmt.Errorf("%w: network.ip_preference %q is invalid", ErrInvalidConfig, c.Network.IPPreference)
	}
	resolver, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		Servers:               slices.Clone(c.Network.DNSServers),
		DoHURL:                c.Network.DoHURL,
		AllowInsecureLoopback: true,
		Preference:            c.Network.IPPreference,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: build dns resolver: %w", ErrInvalidConfig, err)
	}
	return resolver, nil
}

func (c *Config) NewProxyRouter(dns ...ports.DNSResolver) (ClosableProxyRouter, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	if len(dns) > 1 {
		return nil, fmt.Errorf("%w: NewProxyRouter accepts at most one DNSResolver", ErrInvalidConfig)
	}
	var resolver ports.DNSResolver
	if len(dns) == 1 {
		resolver = dns[0]
	}
	if len(c.Proxy.Rules) > 0 {
		return c.newProxyRouterFromRules(resolver)
	}
	router, err := sys.NewStaticProxyRouterFromTarget(c.Proxy.Target, c.Proxy.NoProxy)
	if err != nil {
		return nil, fmt.Errorf("%w: build proxy router: %w", ErrInvalidConfig, err)
	}
	return router, nil
}
