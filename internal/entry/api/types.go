package api

import (
	"context"
	"encoding/json/jsontext"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

type ProxyRuleDTO struct {
	Kind     string `json:"kind"`
	Pattern  string `json:"pattern,omitempty"`
	Action   string `json:"action"`
	ProxyURL string `json:"proxy_url,omitempty"`
}

type ProxyRuleStore interface {
	ListRules() []ProxyRuleDTO
	ReplaceRules(ctx context.Context, rules []ProxyRuleDTO) error
}

// HTTPCookieStore 提供运行时内存 HTTP Cookie 的摘要查询、在线导入与清理接口。
// 所有返回值严禁包含明文 Cookie Value。
type HTTPCookieStore interface {
	Summary(ctx context.Context) (CookieStoreSummaryDTO, error)
	ImportRuntimeCookies(ctx context.Context, content string, mode string) (imported int, summary CookieStoreSummaryDTO, err error)
	ClearRuntimeCookies(ctx context.Context, domain string) (cleared int, summary CookieStoreSummaryDTO, err error)
}

// CookieDomainSummaryDTO 描述按域名聚合的 HTTP Cookie 脱敏元数据摘要（绝不含明文值）。
type CookieDomainSummaryDTO struct {
	Domain        string   `json:"domain"`
	Count         int      `json:"count"`
	SecureCount   int      `json:"secure_count"`
	HTTPOnlyCount int      `json:"http_only_count"`
	SessionCount  int      `json:"session_count"`
	ExpiredCount  int      `json:"expired_count"`
	Sources       []string `json:"sources"`
	Names         []string `json:"names"`
}

// CookieStoreSummaryDTO 描述双层 HTTP Cookie 存储的全局脱敏统计摘要（绝不含明文值）。
type CookieStoreSummaryDTO struct {
	FileCount    int                      `json:"file_count"`
	RuntimeCount int                      `json:"runtime_count"`
	TotalCount   int                      `json:"total_count"`
	Domains      []CookieDomainSummaryDTO `json:"domains"`
}

// ImportHTTPCookiesRequest 描述 POST /api/v2/http/cookies/import 的请求体。
type ImportHTTPCookiesRequest struct {
	Content string `json:"content"`
	Mode    string `json:"mode,omitempty"`
}

// ImportHTTPCookiesResponse 描述 POST /api/v2/http/cookies/import 的响应体。
type ImportHTTPCookiesResponse struct {
	Imported int                   `json:"imported"`
	Summary  CookieStoreSummaryDTO `json:"summary"`
}

// ClearHTTPCookiesResponse 描述 DELETE /api/v2/http/cookies 的响应体。
type ClearHTTPCookiesResponse struct {
	Cleared int                   `json:"cleared"`
	Summary CookieStoreSummaryDTO `json:"summary"`
}

type DiskMetricsSnapshot struct {
	WritesTotal                uint64
	BytesWrittenTotal          uint64
	WriteErrorsTotal           uint64
	WriteLatencySumSeconds     float64
	LatencyBucketBoundsSeconds []float64
	LatencyBucketCounts        []uint64
	BufferInFlightBytes        int64
	BufferPeakBytes            int64
	BufferLimitBytes           int64
	BufferWaiters              int64
}

type BTAntiLeechStore interface {
	GetBans(ctx context.Context) (BTAntiLeechBansResponse, error)
	ManualBan(ctx context.Context, req ManualBTBanRequest) (BTBanEntryDTO, error)
	Unban(ctx context.Context, prefix string) (removed bool, err error)
	ClearBans(ctx context.Context) (cleared int, err error)
	RefreshRules(ctx context.Context) (RefreshBTRulesResponse, error)
}

type BTAntiLeechRuleSubscriptionDTO struct {
	URL             string `json:"url"`
	CIDRCount       int    `json:"cidr_count"`
	PeerIDCount     int    `json:"peer_id_count"`
	ClientNameCount int    `json:"client_name_count"`
	LastAttemptAt   string `json:"last_attempt_at,omitempty"`
	LastSuccessAt   string `json:"last_success_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	NotModified     bool   `json:"not_modified,omitempty"`
}

type BTBanEntryDTO struct {
	Prefix        string `json:"prefix"`
	Source        string `json:"source"`
	Reason        string `json:"reason"`
	Rule          string `json:"rule"`
	PeerID        string `json:"peer_id"`
	ClientName    string `json:"client_name"`
	InfoHash      string `json:"info_hash"`
	UploadedBytes int64  `json:"uploaded_bytes"`
	BannedAt      string `json:"banned_at"`
	ExpiresAt     string `json:"expires_at"`
}

type BTAntiLeechBansResponse struct {
	BTEnabled                 bool                             `json:"bt_enabled"`
	AntiLeechEnabled          bool                             `json:"anti_leech_enabled"`
	Mode                      string                           `json:"mode"`
	StaticBlockedCount        int                              `json:"static_blocked_count"`
	SubscribedCIDRCount       int                              `json:"subscribed_cidr_count"`
	SubscribedPeerIDCount     int                              `json:"subscribed_peer_id_count"`
	SubscribedClientNameCount int                              `json:"subscribed_client_name_count"`
	StallPausedCount          int                              `json:"stall_paused_count"`
	Bans                      []BTBanEntryDTO                  `json:"bans"`
	RuleSubscriptions         []BTAntiLeechRuleSubscriptionDTO `json:"rule_subscriptions"`
}

type RefreshBTRulesResponse struct {
	SubscribedCIDRCount       int                              `json:"subscribed_cidr_count"`
	SubscribedPeerIDCount     int                              `json:"subscribed_peer_id_count"`
	SubscribedClientNameCount int                              `json:"subscribed_client_name_count"`
	RuleSubscriptions         []BTAntiLeechRuleSubscriptionDTO `json:"rule_subscriptions"`
}

type ManualBTBanRequest struct {
	Prefix string `json:"prefix"`
	TTL    string `json:"ttl,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type UnbanBTResponse struct {
	Removed bool `json:"removed"`
}

type ClearBTBansResponse struct {
	Cleared int `json:"cleared"`
}

type BTAntiLeechMetricsSnapshot struct {
	ActiveBans              int
	StaticBlockedCIDRs      int
	SubscribedCIDRs         int
	SubscribedPatterns      int
	TrackedPeers            int
	StallPausedTorrents     int
	BlockedConnectionsTotal uint64
	StallPausesTotal        uint64
	BansPeerID              uint64
	BansClientName          uint64
	BansProgressRewind      uint64
	BansProgressStall       uint64
	BansExcessiveUpload     uint64
	BansManual              uint64
	ObservedPeerID          uint64
	ObservedClientName      uint64
	ObservedProgressRewind  uint64
	ObservedProgressStall   uint64
	ObservedExcessiveUpload uint64
	ObservedStallPause      uint64
	RuleRefreshesOK         uint64
	RuleRefreshesError      uint64
	PersistErrorsTotal      uint64
}

type MaintenanceMetricsSnapshot struct {
	HistoryCleanupDeletedTotal uint64
	DiskGuardLowSpace          bool
	DiskGuardMinAvailableBytes uint64
	DiskGuardPausesTotal       uint64
}

type StatusResponse struct {
	Status string `json:"status"`
}

type DeleteTaskResponse struct {
	Status       string   `json:"status"`
	DeletedFiles []string `json:"deleted_files,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

type VersionResponse struct {
	Version   string   `json:"version"`
	Protocols []string `json:"protocols"`
	Features  []string `json:"features"`
}

type StateCountsDTO struct {
	Pending    int `json:"pending"`
	Resolving  int `json:"resolving"`
	Active     int `json:"active"`
	Paused     int `json:"paused"`
	Verifying  int `json:"verifying"`
	Finalizing int `json:"finalizing"`
	Seeding    int `json:"seeding"`
	Completed  int `json:"completed"`
	Error      int `json:"error"`
	Removed    int `json:"removed"`
}

type StatsResponse struct {
	DownloadSpeed     int64          `json:"download_speed"`
	UploadSpeed       int64          `json:"upload_speed"`
	ActiveConnections int            `json:"active_connections"`
	NumActive         int            `json:"num_active"`
	NumWaiting        int            `json:"num_waiting"`
	NumStopped        int            `json:"num_stopped"`
	NumStoppedTotal   int            `json:"num_stopped_total"`
	Counts            StateCountsDTO `json:"counts"`
}

type TaskFileDTO struct {
	Index           int    `json:"index"`
	Path            string `json:"path"`
	Length          int64  `json:"length"`
	CompletedLength int64  `json:"completed_length"`
	Selected        bool   `json:"selected"`
	Priority        int    `json:"priority"`
}

type TaskSegmentDTO struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type TaskPeerDTO struct {
	PeerID        string `json:"peer_id"`
	IP            string `json:"ip"`
	Port          int    `json:"port"`
	Bitfield      string `json:"bitfield,omitempty"`
	AmChoking     bool   `json:"am_choking"`
	PeerChoking   bool   `json:"peer_choking"`
	Seeder        bool   `json:"seeder"`
	DownloadSpeed int64  `json:"download_speed"`
	UploadSpeed   int64  `json:"upload_speed"`
}

type TaskPeersResponse struct {
	GID   string        `json:"gid"`
	Peers []TaskPeerDTO `json:"peers"`
}

type TaskDTO struct {
	GID             string           `json:"gid"`
	Protocol        string           `json:"protocol"`
	State           string           `json:"state"`
	Name            string           `json:"name"`
	Category        string           `json:"category,omitempty"`
	Tags            []string         `json:"tags"`
	URIs            []string         `json:"uris"`
	Dir             string           `json:"dir"`
	InfoHash        string           `json:"info_hash,omitempty"`
	TotalLength     int64            `json:"total_length"`
	CompletedLength int64            `json:"completed_length"`
	VerifiedLength  int64            `json:"verified_length,omitempty"`
	UploadedLength  int64            `json:"uploaded_length"`
	DownloadSpeed   int64            `json:"download_speed"`
	UploadSpeed     int64            `json:"upload_speed"`
	Connections     int              `json:"connections"`
	NumSeeders      int              `json:"num_seeders"`
	ErrorCode       int              `json:"error_code"`
	ErrorMessage    string           `json:"error_message"`
	CreatedAt       string           `json:"created_at"`
	UpdatedAt       string           `json:"updated_at"`
	CompletedAt     string           `json:"completed_at,omitempty"`
	Files           []TaskFileDTO    `json:"files"`
	Bitfield        string           `json:"bitfield,omitempty"`
	PieceLength     int64            `json:"piece_length,omitzero"`
	NumPieces       int              `json:"num_pieces,omitzero"`
	Segments        []TaskSegmentDTO `json:"segments,omitempty"`
}

type TaskListResponse struct {
	Total int       `json:"total"`
	Items []TaskDTO `json:"items"`
}

type AddTaskRequest struct {
	URIs             []string       `json:"uris"`
	Category         *string        `json:"category,omitempty"`
	Tags             []string       `json:"tags,omitempty"`
	Dir              *string        `json:"dir,omitempty"`
	Out              *string        `json:"out,omitempty"`
	Headers          *[]string      `json:"headers,omitempty"`
	Split            *int           `json:"split,omitempty"`
	MaxDownloadLimit jsontext.Value `json:"max_download_limit,omitempty"`
	MaxUploadLimit   jsontext.Value `json:"max_upload_limit,omitempty"`
	AllProxy         *string        `json:"all_proxy,omitempty"`
	CheckCertificate *bool          `json:"check_certificate,omitempty"`
	BTSequential     *bool          `json:"bt_sequential,omitempty"`
	Checksum         *string        `json:"checksum,omitempty"`
	SelectFile       *string        `json:"select_file,omitempty"`
	Position         *int           `json:"position,omitempty"`
	Options          map[string]any `json:"options,omitempty"`
}

type AddTorrentRequest struct {
	TorrentBase64  string         `json:"torrent_base64"`
	URIs           []string       `json:"uris,omitempty"`
	Category       *string        `json:"category,omitempty"`
	Tags           []string       `json:"tags,omitempty"`
	Dir            *string        `json:"dir,omitempty"`
	MaxUploadLimit jsontext.Value `json:"max_upload_limit,omitempty"`
	BTSequential   *bool          `json:"bt_sequential,omitempty"`
	SelectFile     *string        `json:"select_file,omitempty"`
	Position       *int           `json:"position,omitempty"`
	Options        map[string]any `json:"options,omitempty"`
}

// AddMetalinkRequest 描述 POST /api/v2/tasks/metalink 的请求体。
type AddMetalinkRequest struct {
	MetalinkBase64   string         `json:"metalink_base64"`
	Dir              *string        `json:"dir,omitempty"`
	Category         *string        `json:"category,omitempty"`
	Tags             []string       `json:"tags,omitempty"`
	SelectFile       *string        `json:"select_file,omitempty"`
	MaxDownloadLimit jsontext.Value `json:"max_download_limit,omitempty"`
	Position         *int           `json:"position,omitempty"`
	Paused           *bool          `json:"paused,omitempty"`
	Options          map[string]any `json:"options,omitempty"`
}

// AddMetalinkResponse 描述 POST /api/v2/tasks/metalink 的响应体。
type AddMetalinkResponse struct {
	Items []TaskDTO `json:"items"`
}

type HotSwapRequest struct {
	URIs    []string  `json:"uris"`
	Headers *[]string `json:"headers,omitempty"`
}

type ProxyRulesResponse struct {
	Rules []ProxyRuleDTO `json:"rules"`
}

func mapTaskToDTO(t *task.Task) TaskDTO {
	if t == nil {
		return TaskDTO{Tags: []string{}, URIs: []string{}, Files: []TaskFileDTO{}}
	}
	tags := make([]string, len(t.Tags))
	for i, tg := range t.Tags {
		tags[i] = tg.String()
	}
	uris := make([]string, len(t.URIs))
	for i, u := range t.URIs {
		uris[i] = redact.URL(u)
	}
	files := make([]TaskFileDTO, len(t.Files))
	for i, f := range t.Files {
		files[i] = TaskFileDTO{
			Index:           f.Index,
			Path:            joinDirAndDest(t.TargetDir, f.RelPath),
			Length:          f.Length,
			CompletedLength: f.CompletedLength,
			Selected:        f.Selected,
			Priority:        f.Priority,
		}
	}
	dto := TaskDTO{
		GID:             t.GID.String(),
		Protocol:        t.Protocol.String(),
		State:           t.State.String(),
		Name:            t.Name,
		Tags:            tags,
		URIs:            uris,
		Dir:             t.TargetDir.Raw(),
		TotalLength:     t.Progress.TotalLength,
		CompletedLength: t.Progress.CompletedLength,
		UploadedLength:  t.Progress.UploadedLength,
		DownloadSpeed:   t.Progress.DownloadSpeed,
		UploadSpeed:     t.Progress.UploadSpeed,
		Connections:     t.Progress.Connections,
		NumSeeders:      t.Progress.NumSeeders,
		ErrorCode:       t.ErrorCode,
		ErrorMessage:    redact.Text(t.ErrorMessage),
		CreatedAt:       formatTimestamp(t.CreatedAt),
		UpdatedAt:       formatTimestamp(t.UpdatedAt),
		Files:           files,
	}
	if cat, ok := t.Category.Get(); ok && cat.IsValid() {
		dto.Category = cat.String()
	}
	if ih, ok := t.InfoHash.Get(); ok && ih.IsValid() {
		dto.InfoHash = ih.String()
	}
	if completedAt, ok := t.CompletedAt.Get(); ok && !completedAt.IsZero() {
		dto.CompletedAt = formatTimestamp(completedAt)
	}
	if t.State == task.StateVerifying {
		dto.VerifiedLength = t.Progress.VerifiedLength
	}
	return dto
}

func formatTimestamp(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339Nano)
}

func joinDirAndDest(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) string {
	if !dest.IsValid() {
		return dir.Raw()
	}
	if !dir.IsValid() {
		return dest.SlashPath()
	}
	base := dir.Raw()
	if dir.Flavor() == pathalg.LocalPathFlavorWindows {
		rel := strings.ReplaceAll(dest.SlashPath(), "/", `\`)
		if strings.HasSuffix(base, `\`) {
			return base + rel
		}
		return base + `\` + rel
	}
	if base == "/" {
		return "/" + dest.SlashPath()
	}
	return base + "/" + dest.SlashPath()
}
