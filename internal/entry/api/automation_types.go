package api

import "context"

type AutomationStore interface {
	GetWatchStatus(ctx context.Context) (WatchStatusDTO, error)
	ScanWatch(ctx context.Context, watchID string) (WatchScanResultDTO, error)
	ListWatchHistory(ctx context.Context, query WatchHistoryQuery) (WatchHistoryPageDTO, error)

	ListRSSFeeds(ctx context.Context) ([]RSSFeedDTO, error)
	CreateRSSFeed(ctx context.Context, req CreateRSSFeedRequest) (RSSFeedDTO, error)
	GetRSSFeed(ctx context.Context, id string) (RSSFeedDTO, error)
	PatchRSSFeed(ctx context.Context, id string, req PatchRSSFeedRequest) (RSSFeedDTO, error)
	DeleteRSSFeed(ctx context.Context, id string) error
	RefreshRSSFeed(ctx context.Context, id string) (RSSRefreshSummaryDTO, error)
	RefreshAllRSSFeeds(ctx context.Context) (RSSRefreshAllDTO, error)

	ListRSSRules(ctx context.Context) ([]RSSRuleDTO, error)
	CreateRSSRule(ctx context.Context, req CreateRSSRuleRequest) (RSSRuleDTO, error)
	GetRSSRule(ctx context.Context, id string) (RSSRuleDTO, error)
	PatchRSSRule(ctx context.Context, id string, req PatchRSSRuleRequest) (RSSRuleDTO, error)
	DeleteRSSRule(ctx context.Context, id string) error
	TestRSSRule(ctx context.Context, req TestRSSRuleRequest) (TestRSSRuleResponse, error)
	ResetRSSRuleEpisodes(ctx context.Context, id string) (ResetRSSEpisodesResponse, error)

	ListRSSItems(ctx context.Context, query RSSItemsQuery) (RSSItemsPageDTO, error)

	GetRelocateStatus(ctx context.Context) (RelocateStatusDTO, error)
	ReconcileRelocate(ctx context.Context, req RelocateReconcileRequest) (RelocateReconcileResultDTO, error)
	TestRelocateRule(ctx context.Context, req RelocateTestRequest) (RelocateTestResultDTO, error)
	ListRelocateHistory(ctx context.Context, query RelocateHistoryQuery) (RelocateHistoryPageDTO, error)
}

type WatchStatusDTO struct {
	Enabled          bool                `json:"enabled"`
	WatchEnabled     bool                `json:"watch_enabled"`
	PollInterval     string              `json:"poll_interval"`
	SettleDelay      string              `json:"settle_delay"`
	MaxFileSizeBytes int64               `json:"max_file_size_bytes"`
	ActiveDirs       int                 `json:"active_dirs"`
	ScansTotal       uint64              `json:"scans_total"`
	EnqueuedTotal    uint64              `json:"enqueued_total"`
	DuplicateTotal   uint64              `json:"duplicate_total"`
	ErrorTotal       uint64              `json:"error_total"`
	LastScanAt       string              `json:"last_scan_at,omitempty"`
	Dirs             []WatchDirStatusDTO `json:"dirs"`
}

type WatchDirStatusDTO struct {
	ID                   string   `json:"id"`
	Path                 string   `json:"path"`
	Enabled              bool     `json:"enabled"`
	Recursive            bool     `json:"recursive"`
	MapSubdirsToCategory bool     `json:"map_subdirs_to_category"`
	AutoCreateCategory   bool     `json:"auto_create_category"`
	Category             string   `json:"category,omitempty"`
	Tags                 []string `json:"tags"`
	SaveDir              string   `json:"save_dir,omitempty"`
	Paused               bool     `json:"paused"`
	OnSuccess            string   `json:"on_success"`
	OnError              string   `json:"on_error"`
	Patterns             []string `json:"patterns"`
	PendingFiles         int      `json:"pending_files"`
	EnqueuedTotal        uint64   `json:"enqueued_total"`
	DuplicateTotal       uint64   `json:"duplicate_total"`
	ErrorTotal           uint64   `json:"error_total"`
	LastScanAt           string   `json:"last_scan_at,omitempty"`
	LastError            string   `json:"last_error,omitempty"`
}

type WatchScanRequest struct {
	WatchID string `json:"watch_id,omitempty"`
}

type WatchScanResultDTO struct {
	WatchID        string   `json:"watch_id,omitempty"`
	DirsScanned    int      `json:"dirs_scanned"`
	FilesSeen      int      `json:"files_seen"`
	FilesPending   int      `json:"files_pending"`
	FilesEnqueued  int      `json:"files_enqueued"`
	FilesDuplicate int      `json:"files_duplicate"`
	FilesPartial   int      `json:"files_partial"`
	FilesError     int      `json:"files_error"`
	TasksEnqueued  int      `json:"tasks_enqueued"`
	TaskIDs        []string `json:"task_ids"`
	Errors         []string `json:"errors"`
	ScannedAt      string   `json:"scanned_at,omitempty"`
}

type WatchHistoryQuery struct {
	WatchID string
	Status  string
	Limit   int
	Offset  int
}

type WatchHistoryItemDTO struct {
	ID             int64    `json:"id"`
	WatchID        string   `json:"watch_id"`
	RelPath        string   `json:"rel_path"`
	ContentSHA256  string   `json:"content_sha256,omitempty"`
	FileSize       int64    `json:"file_size"`
	FileMtimeMs    int64    `json:"file_mtime_ms"`
	Kind           string   `json:"kind"`
	Status         string   `json:"status"`
	EnqueuedCount  int      `json:"enqueued_count"`
	DuplicateCount int      `json:"duplicate_count"`
	ErrorCount     int      `json:"error_count"`
	TaskIDs        []string `json:"task_ids"`
	Category       string   `json:"category,omitempty"`
	ErrorMessage   string   `json:"error_message,omitempty"`
	ProcessedAt    string   `json:"processed_at"`
}

type WatchHistoryPageDTO struct {
	Total  int64                 `json:"total"`
	Limit  int                   `json:"limit"`
	Offset int                   `json:"offset"`
	Items  []WatchHistoryItemDTO `json:"items"`
}

type RSSFeedDTO struct {
	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	URL                 string            `json:"url"`
	Enabled             bool              `json:"enabled"`
	PollInterval        string            `json:"poll_interval,omitempty"`
	HasCookie           bool              `json:"has_cookie"`
	Headers             map[string]string `json:"headers"`
	UserAgent           string            `json:"user_agent,omitempty"`
	Backfill            bool              `json:"backfill"`
	DefaultCategory     string            `json:"default_category,omitempty"`
	DefaultTags         []string          `json:"default_tags"`
	ETag                string            `json:"etag,omitempty"`
	LastModified        string            `json:"last_modified,omitempty"`
	Seeded              bool              `json:"seeded"`
	ConsecutiveFailures int               `json:"consecutive_failures"`
	LastAttemptAt       string            `json:"last_attempt_at,omitempty"`
	LastSuccessAt       string            `json:"last_success_at,omitempty"`
	NextPollAt          string            `json:"next_poll_at,omitempty"`
	LastError           string            `json:"last_error,omitempty"`
	LastItemCount       int               `json:"last_item_count"`
	CreatedAt           string            `json:"created_at"`
	UpdatedAt           string            `json:"updated_at"`
}

type RSSFeedListResponse struct {
	Items []RSSFeedDTO `json:"items"`
}

type CreateRSSFeedRequest struct {
	Name            string            `json:"name"`
	URL             string            `json:"url"`
	Enabled         *bool             `json:"enabled,omitempty"`
	PollInterval    string            `json:"poll_interval,omitempty"`
	Cookie          string            `json:"cookie,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	UserAgent       string            `json:"user_agent,omitempty"`
	Backfill        bool              `json:"backfill,omitempty"`
	DefaultCategory string            `json:"default_category,omitempty"`
	DefaultTags     []string          `json:"default_tags,omitempty"`
}

type PatchRSSFeedRequest struct {
	Name            *string            `json:"name,omitempty"`
	URL             *string            `json:"url,omitempty"`
	Enabled         *bool              `json:"enabled,omitempty"`
	PollInterval    *string            `json:"poll_interval,omitempty"`
	Cookie          *string            `json:"cookie,omitempty"`
	ClearCookie     bool               `json:"clear_cookie,omitempty"`
	Headers         *map[string]string `json:"headers,omitempty"`
	ClearHeaders    bool               `json:"clear_headers,omitempty"`
	UserAgent       *string            `json:"user_agent,omitempty"`
	Backfill        *bool              `json:"backfill,omitempty"`
	DefaultCategory *string            `json:"default_category,omitempty"`
	DefaultTags     *[]string          `json:"default_tags,omitempty"`
}

type RSSRefreshSummaryDTO struct {
	FeedID          string   `json:"feed_id"`
	FeedName        string   `json:"feed_name,omitempty"`
	NotModified     bool     `json:"not_modified"`
	Seeded          bool     `json:"seeded"`
	ItemsFetched    int      `json:"items_fetched"`
	ItemsSeeded     int      `json:"items_seeded"`
	ItemsEnqueued   int      `json:"items_enqueued"`
	ItemsDuplicate  int      `json:"items_duplicate"`
	ItemsEpisodeDup int      `json:"items_episode_dup"`
	ItemsFiltered   int      `json:"items_filtered"`
	ItemsError      int      `json:"items_error"`
	TaskIDs         []string `json:"task_ids"`
	Error           string   `json:"error,omitempty"`
	RefreshedAt     string   `json:"refreshed_at,omitempty"`
}

type RSSRefreshAllDTO struct {
	FeedsTotal       int                    `json:"feeds_total"`
	FeedsOK          int                    `json:"feeds_ok"`
	FeedsNotModified int                    `json:"feeds_not_modified"`
	FeedsError       int                    `json:"feeds_error"`
	ItemsEnqueued    int                    `json:"items_enqueued"`
	Results          []RSSRefreshSummaryDTO `json:"results"`
	RefreshedAt      string                 `json:"refreshed_at,omitempty"`
}

type RSSRuleDTO struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Enabled             bool     `json:"enabled"`
	Priority            int      `json:"priority"`
	FeedIDs             []string `json:"feed_ids"`
	IncludeRegex        string   `json:"include_regex,omitempty"`
	ExcludeRegex        string   `json:"exclude_regex,omitempty"`
	CaseSensitive       bool     `json:"case_sensitive"`
	MatchFields         []string `json:"match_fields"`
	MinSizeBytes        int64    `json:"min_size_bytes"`
	MaxSizeBytes        int64    `json:"max_size_bytes"`
	EpisodeFilter       string   `json:"episode_filter,omitempty"`
	SmartEpisode        bool     `json:"smart_episode"`
	Category            string   `json:"category,omitempty"`
	AutoCreateCategory  bool     `json:"auto_create_category"`
	Tags                []string `json:"tags"`
	SaveDir             string   `json:"save_dir,omitempty"`
	Paused              bool     `json:"paused"`
	StopOnMatch         bool     `json:"stop_on_match"`
	MaxDownloadsPerPoll int      `json:"max_downloads_per_poll"`
	MatchedCount        int64    `json:"matched_count"`
	LastMatchedAt       string   `json:"last_matched_at,omitempty"`
	CreatedAt           string   `json:"created_at"`
	UpdatedAt           string   `json:"updated_at"`
}

type RSSRuleListResponse struct {
	Items []RSSRuleDTO `json:"items"`
}

type CreateRSSRuleRequest struct {
	Name                string   `json:"name"`
	Enabled             *bool    `json:"enabled,omitempty"`
	Priority            *int     `json:"priority,omitempty"`
	FeedIDs             []string `json:"feed_ids,omitempty"`
	IncludeRegex        string   `json:"include_regex,omitempty"`
	ExcludeRegex        string   `json:"exclude_regex,omitempty"`
	CaseSensitive       bool     `json:"case_sensitive,omitempty"`
	MatchFields         []string `json:"match_fields,omitempty"`
	MinSizeBytes        int64    `json:"min_size_bytes,omitempty"`
	MaxSizeBytes        int64    `json:"max_size_bytes,omitempty"`
	EpisodeFilter       string   `json:"episode_filter,omitempty"`
	SmartEpisode        bool     `json:"smart_episode,omitempty"`
	Category            string   `json:"category,omitempty"`
	AutoCreateCategory  bool     `json:"auto_create_category,omitempty"`
	Tags                []string `json:"tags,omitempty"`
	SaveDir             string   `json:"save_dir,omitempty"`
	Paused              bool     `json:"paused,omitempty"`
	StopOnMatch         *bool    `json:"stop_on_match,omitempty"`
	MaxDownloadsPerPoll int      `json:"max_downloads_per_poll,omitempty"`
}

type PatchRSSRuleRequest struct {
	Name                *string   `json:"name,omitempty"`
	Enabled             *bool     `json:"enabled,omitempty"`
	Priority            *int      `json:"priority,omitempty"`
	FeedIDs             *[]string `json:"feed_ids,omitempty"`
	IncludeRegex        *string   `json:"include_regex,omitempty"`
	ExcludeRegex        *string   `json:"exclude_regex,omitempty"`
	CaseSensitive       *bool     `json:"case_sensitive,omitempty"`
	MatchFields         *[]string `json:"match_fields,omitempty"`
	MinSizeBytes        *int64    `json:"min_size_bytes,omitempty"`
	MaxSizeBytes        *int64    `json:"max_size_bytes,omitempty"`
	EpisodeFilter       *string   `json:"episode_filter,omitempty"`
	SmartEpisode        *bool     `json:"smart_episode,omitempty"`
	Category            *string   `json:"category,omitempty"`
	AutoCreateCategory  *bool     `json:"auto_create_category,omitempty"`
	Tags                *[]string `json:"tags,omitempty"`
	SaveDir             *string   `json:"save_dir,omitempty"`
	Paused              *bool     `json:"paused,omitempty"`
	StopOnMatch         *bool     `json:"stop_on_match,omitempty"`
	MaxDownloadsPerPoll *int      `json:"max_downloads_per_poll,omitempty"`
}

type TestRSSRuleSampleItem struct {
	GUID        string   `json:"guid,omitempty"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Link        string   `json:"link,omitempty"`
	DownloadURL string   `json:"download_url,omitempty"`
	Categories  []string `json:"categories,omitempty"`
	SizeBytes   int64    `json:"size_bytes,omitempty"`
	InfoHash    string   `json:"info_hash,omitempty"`
	PublishedAt string   `json:"published_at,omitempty"`
}

type TestRSSRuleRequest struct {
	RuleID      string                  `json:"rule_id,omitempty"`
	Rule        *CreateRSSRuleRequest   `json:"rule,omitempty"`
	FeedID      string                  `json:"feed_id,omitempty"`
	SampleItems []TestRSSRuleSampleItem `json:"sample_items,omitempty"`
}

type TestRSSRuleItemDTO struct {
	Title               string   `json:"title"`
	DownloadURLRedacted string   `json:"download_url_redacted,omitempty"`
	SizeBytes           int64    `json:"size_bytes"`
	Matched             bool     `json:"matched"`
	MatchedRuleID       string   `json:"matched_rule_id,omitempty"`
	Reason              string   `json:"reason,omitempty"`
	EpisodeKeys         []string `json:"episode_keys"`
	DedupStatus         string   `json:"dedup_status,omitempty"`
	Category            string   `json:"category,omitempty"`
	Tags                []string `json:"tags"`
}

type TestRSSRuleResponse struct {
	FeedID       string               `json:"feed_id,omitempty"`
	RuleID       string               `json:"rule_id,omitempty"`
	TotalItems   int                  `json:"total_items"`
	MatchedItems int                  `json:"matched_items"`
	Items        []TestRSSRuleItemDTO `json:"items"`
}

type ResetRSSEpisodesResponse struct {
	RuleID  string `json:"rule_id"`
	Deleted int64  `json:"deleted"`
}

type RSSItemsQuery struct {
	FeedID string
	RuleID string
	Status string
	Query  string
	Limit  int
	Offset int
}

type RSSSeenItemDTO struct {
	ID                  int64  `json:"id"`
	FeedID              string `json:"feed_id"`
	ItemKey             string `json:"item_key"`
	GUID                string `json:"guid,omitempty"`
	LinkHash            string `json:"link_hash,omitempty"`
	InfoHash            string `json:"info_hash,omitempty"`
	EpisodeKey          string `json:"episode_key,omitempty"`
	Title               string `json:"title"`
	DownloadURLRedacted string `json:"download_url_redacted,omitempty"`
	SizeBytes           int64  `json:"size_bytes"`
	PublishedAt         string `json:"published_at,omitempty"`
	Status              string `json:"status"`
	RuleID              string `json:"rule_id,omitempty"`
	TaskID              string `json:"task_id,omitempty"`
	ErrorMessage        string `json:"error_message,omitempty"`
	SeenAt              string `json:"seen_at"`
}

type RSSItemsPageDTO struct {
	Total  int64            `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
	Items  []RSSSeenItemDTO `json:"items"`
}

type AutomationMetricsSnapshot struct {
	WatchDirsActive          int
	WatchScansTotal          uint64
	WatchFilesEnqueuedTotal  uint64
	WatchFilesDuplicateTotal uint64
	WatchFilesErrorTotal     uint64
	RSSFeedsActive           int
	RSSRulesActive           int
	RSSPollsOKTotal          uint64
	RSSPollsNotModifiedTotal uint64
	RSSPollsErrorTotal       uint64
	RSSItemsSeededTotal      uint64
	RSSItemsEnqueuedTotal    uint64
	RSSItemsDuplicateTotal   uint64
	RSSItemsEpisodeDupTotal  uint64
	RSSItemsFilteredTotal    uint64
	RSSItemsErrorTotal       uint64
	RelocateRulesActive      int
	RelocateRunsTotal        uint64
	RelocateRelocatedTotal   uint64
	RelocateAmbiguousTotal   uint64
	RelocateSettlingTotal    uint64
	RelocateErrorsTotal      uint64
}
