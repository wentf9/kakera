package cli

import "encoding/json/jsontext"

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
	Enabled         *bool             `json:"enabled,omitzero"`
	PollInterval    string            `json:"poll_interval,omitempty"`
	Cookie          string            `json:"cookie,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	UserAgent       string            `json:"user_agent,omitempty"`
	Backfill        bool              `json:"backfill,omitzero"`
	DefaultCategory string            `json:"default_category,omitempty"`
	DefaultTags     []string          `json:"default_tags,omitempty"`
}

type PatchRSSFeedRequest struct {
	Name            *string            `json:"name,omitzero"`
	URL             *string            `json:"url,omitzero"`
	Enabled         *bool              `json:"enabled,omitzero"`
	PollInterval    *string            `json:"poll_interval,omitzero"`
	Cookie          *string            `json:"cookie,omitzero"`
	ClearCookie     bool               `json:"clear_cookie,omitzero"`
	Headers         *map[string]string `json:"headers,omitzero"`
	ClearHeaders    bool               `json:"clear_headers,omitzero"`
	UserAgent       *string            `json:"user_agent,omitzero"`
	Backfill        *bool              `json:"backfill,omitzero"`
	DefaultCategory *string            `json:"default_category,omitzero"`
	DefaultTags     *[]string          `json:"default_tags,omitzero"`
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
	Enabled             *bool    `json:"enabled,omitzero"`
	Priority            *int     `json:"priority,omitzero"`
	FeedIDs             []string `json:"feed_ids,omitempty"`
	IncludeRegex        string   `json:"include_regex,omitempty"`
	ExcludeRegex        string   `json:"exclude_regex,omitempty"`
	CaseSensitive       bool     `json:"case_sensitive,omitzero"`
	MatchFields         []string `json:"match_fields,omitempty"`
	MinSizeBytes        int64    `json:"min_size_bytes,omitzero"`
	MaxSizeBytes        int64    `json:"max_size_bytes,omitzero"`
	EpisodeFilter       string   `json:"episode_filter,omitempty"`
	SmartEpisode        bool     `json:"smart_episode,omitzero"`
	Category            string   `json:"category,omitempty"`
	AutoCreateCategory  bool     `json:"auto_create_category,omitzero"`
	Tags                []string `json:"tags,omitempty"`
	SaveDir             string   `json:"save_dir,omitempty"`
	Paused              bool     `json:"paused,omitzero"`
	StopOnMatch         *bool    `json:"stop_on_match,omitzero"`
	MaxDownloadsPerPoll int      `json:"max_downloads_per_poll,omitzero"`
}

type PatchRSSRuleRequest struct {
	Name                *string   `json:"name,omitzero"`
	Enabled             *bool     `json:"enabled,omitzero"`
	Priority            *int      `json:"priority,omitzero"`
	FeedIDs             *[]string `json:"feed_ids,omitzero"`
	IncludeRegex        *string   `json:"include_regex,omitzero"`
	ExcludeRegex        *string   `json:"exclude_regex,omitzero"`
	CaseSensitive       *bool     `json:"case_sensitive,omitzero"`
	MatchFields         *[]string `json:"match_fields,omitzero"`
	MinSizeBytes        *int64    `json:"min_size_bytes,omitzero"`
	MaxSizeBytes        *int64    `json:"max_size_bytes,omitzero"`
	EpisodeFilter       *string   `json:"episode_filter,omitzero"`
	SmartEpisode        *bool     `json:"smart_episode,omitzero"`
	Category            *string   `json:"category,omitzero"`
	AutoCreateCategory  *bool     `json:"auto_create_category,omitzero"`
	Tags                *[]string `json:"tags,omitzero"`
	SaveDir             *string   `json:"save_dir,omitzero"`
	Paused              *bool     `json:"paused,omitzero"`
	StopOnMatch         *bool     `json:"stop_on_match,omitzero"`
	MaxDownloadsPerPoll *int      `json:"max_downloads_per_poll,omitzero"`
}

type TestRSSRuleSampleItem struct {
	GUID        string   `json:"guid,omitempty"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Link        string   `json:"link,omitempty"`
	DownloadURL string   `json:"download_url,omitempty"`
	Categories  []string `json:"categories,omitempty"`
	SizeBytes   int64    `json:"size_bytes,omitzero"`
	InfoHash    string   `json:"info_hash,omitempty"`
	PublishedAt string   `json:"published_at,omitempty"`
}

type TestRSSRuleRequest struct {
	RuleID      string                  `json:"rule_id,omitempty"`
	Rule        *CreateRSSRuleRequest   `json:"rule,omitzero"`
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

type RelocateStatusDTO struct {
	Enabled              bool                    `json:"enabled"`
	RelocateEnabled      bool                    `json:"relocate_enabled"`
	Running              bool                    `json:"running"`
	PollInterval         string                  `json:"poll_interval"`
	EventDebounce        string                  `json:"event_debounce"`
	SettleDelay          string                  `json:"settle_delay"`
	HTTPTimeout          string                  `json:"http_timeout"`
	MaxResponseBytes     int64                   `json:"max_response_bytes"`
	HistoryRetentionDays int                     `json:"history_retention_days"`
	RulesActive          int                     `json:"rules_active"`
	RunsTotal            uint64                  `json:"runs_total"`
	RelocatedTotal       uint64                  `json:"relocated_total"`
	AmbiguousTotal       uint64                  `json:"ambiguous_total"`
	SettlingTotal        uint64                  `json:"settling_total"`
	ErrorsTotal          uint64                  `json:"errors_total"`
	LastRunAt            string                  `json:"last_run_at,omitempty"`
	Rules                []RelocateRuleStatusDTO `json:"rules"`
}

type RelocateRuleStatusDTO struct {
	ID             string `json:"id"`
	Enabled        bool   `json:"enabled"`
	SourceCheck    string `json:"source_check"`
	VerifyMode     string `json:"verify_mode"`
	DryRun         bool   `json:"dry_run"`
	LocatorCount   int    `json:"locator_count"`
	LastRunAt      string `json:"last_run_at,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	RelocatedTotal uint64 `json:"relocated_total"`
	AmbiguousTotal uint64 `json:"ambiguous_total"`
	SettlingTotal  uint64 `json:"settling_total"`
	ErrorsTotal    uint64 `json:"errors_total"`
}

type RelocateReconcileRequest struct {
	RuleID string   `json:"rule_id,omitempty"`
	TaskID string   `json:"task_id,omitempty"`
	DryRun bool     `json:"dry_run,omitzero"`
	Hints  []string `json:"hints,omitempty"`
}

type RelocateReconcileItemDTO struct {
	RuleID       string `json:"rule_id"`
	TaskID       string `json:"task_id"`
	TaskName     string `json:"task_name"`
	FromDir      string `json:"from_dir"`
	ToDir        string `json:"to_dir,omitempty"`
	LocatorKind  string `json:"locator_kind,omitempty"`
	LocatorIndex int    `json:"locator_index"`
	VerifyMode   string `json:"verify_mode,omitempty"`
	Action       string `json:"action"`
	Detail       string `json:"detail,omitempty"`
}

type RelocateReconcileResultDTO struct {
	StartedAt  string                     `json:"started_at,omitempty"`
	FinishedAt string                     `json:"finished_at,omitempty"`
	Evaluated  int                        `json:"evaluated"`
	Relocated  int                        `json:"relocated"`
	DryRun     int                        `json:"dry_run"`
	Ambiguous  int                        `json:"ambiguous"`
	Settling   int                        `json:"settling"`
	Errors     int                        `json:"errors"`
	Items      []RelocateReconcileItemDTO `json:"items"`
}

type RelocatePathMapDTO struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type RelocateJSONExtractEntryDTO struct {
	Path            string `json:"path"`
	Regex           string `json:"regex,omitempty"`
	Template        string `json:"template,omitempty"`
	SubpathTemplate string `json:"subpath_template,omitempty"`
	EmitBaseAlso    bool   `json:"emit_base_also,omitzero"`
}

type RelocateJSONExtractSpecDTO struct {
	OKPath         string                        `json:"ok_path,omitempty"`
	OKEquals       any                           `json:"ok_equals,omitzero"`
	ItemsPath      string                        `json:"items_path,omitempty"`
	SkipIfNonEmpty []string                      `json:"skip_if_non_empty,omitempty"`
	RequireEquals  map[string]any                `json:"require_equals,omitempty"`
	IgnoreCase     bool                          `json:"ignore_case,omitzero"`
	Extract        []RelocateJSONExtractEntryDTO `json:"extract"`
}

type RelocateMatchConfigDTO struct {
	SourcePrefixes []string `json:"source_prefixes,omitempty"`
	Protocols      []string `json:"protocols,omitempty"`
	States         []string `json:"states,omitempty"`
	Categories     []string `json:"categories,omitempty"`
	Tags           []string `json:"tags,omitempty"`
}

type RelocateLocatorConfigDTO struct {
	Type               string                      `json:"type"`
	FromPrefix         string                      `json:"from_prefix,omitempty"`
	ToPrefix           string                      `json:"to_prefix,omitempty"`
	MatchRegex         string                      `json:"match_regex,omitempty"`
	Replace            string                      `json:"replace,omitempty"`
	Dirs               []string                    `json:"dirs,omitempty"`
	Scope              string                      `json:"scope,omitempty"`
	Method             string                      `json:"method,omitempty"`
	URL                string                      `json:"url,omitempty"`
	Query              map[string]string           `json:"query,omitempty"`
	QueryEnv           map[string]string           `json:"query_env,omitempty"`
	Headers            map[string]string           `json:"headers,omitempty"`
	HeaderEnv          map[string]string           `json:"header_env,omitempty"`
	BodyJSON           any                         `json:"body_json,omitzero"`
	Timeout            string                      `json:"timeout,omitempty"`
	MaxResponseBytes   int64                       `json:"max_response_bytes,omitzero"`
	MaxRequestsPerPass int                         `json:"max_requests_per_pass,omitzero"`
	AllowRedirects     bool                        `json:"allow_redirects,omitzero"`
	Path               string                      `json:"path,omitempty"`
	Format             string                      `json:"format,omitempty"`
	MaxBytes           int64                       `json:"max_bytes,omitzero"`
	MaxLines           int                         `json:"max_lines,omitzero"`
	ExtractSpec        *RelocateJSONExtractSpecDTO `json:"extract_spec,omitempty"`
	PathMaps           []RelocatePathMapDTO        `json:"path_maps,omitempty"`
	AllowedRoots       []string                    `json:"allowed_roots,omitempty"`
	StripFileSuffixes  *bool                       `json:"strip_file_suffixes,omitempty"`
	Roots              []string                    `json:"roots,omitempty"`
	MaxDepth           *int                        `json:"max_depth,omitempty"`
	IgnoreDirs         []string                    `json:"ignore_dirs,omitempty"`
}

type RelocateActionConfigDTO struct {
	AutoResume *bool `json:"auto_resume,omitempty"`
	Resume     *bool `json:"resume,omitempty"`
	DryRun     bool  `json:"dry_run,omitzero"`
}

type RelocateRuleConfigDTO struct {
	ID          string                     `json:"id"`
	Enabled     *bool                      `json:"enabled,omitempty"`
	Match       RelocateMatchConfigDTO     `json:"match"`
	SourceCheck string                     `json:"source_check,omitempty"`
	VerifyMode  string                     `json:"verify_mode,omitempty"`
	SettleDelay string                     `json:"settle_delay,omitempty"`
	Locators    []RelocateLocatorConfigDTO `json:"locators"`
	Action      RelocateActionConfigDTO    `json:"action,omitzero"`
}

type RelocateTestRequest struct {
	RuleID         string                 `json:"rule_id,omitempty"`
	Rule           *RelocateRuleConfigDTO `json:"rule,omitempty"`
	TaskID         string                 `json:"task_id,omitempty"`
	Hints          []string               `json:"hints,omitempty"`
	SampleResponse jsontext.Value         `json:"sample_response,omitempty"`
}

type RelocateTestCandidateTraceDTO struct {
	Dir      string `json:"dir"`
	Verified bool   `json:"verified"`
	Detail   string `json:"detail,omitempty"`
}

type RelocateTestLocatorTraceDTO struct {
	LocatorIndex int                             `json:"locator_index"`
	Kind         string                          `json:"kind"`
	Extracted    []string                        `json:"extracted"`
	Mapped       []string                        `json:"mapped"`
	Candidates   []RelocateTestCandidateTraceDTO `json:"candidates"`
	Warnings     []string                        `json:"warnings"`
	Error        string                          `json:"error,omitempty"`
}

type RelocateTestTaskTraceDTO struct {
	TaskID       string                        `json:"task_id"`
	TaskName     string                        `json:"task_name"`
	FromDir      string                        `json:"from_dir"`
	Matched      bool                          `json:"matched"`
	MatchReason  string                        `json:"match_reason,omitempty"`
	SourceReady  bool                          `json:"source_ready"`
	SourceCheck  string                        `json:"source_check,omitempty"`
	MissingFiles []string                      `json:"missing_files"`
	Locators     []RelocateTestLocatorTraceDTO `json:"locators"`
	Decision     string                        `json:"decision"`
	Action       string                        `json:"action,omitempty"`
	VerifyMode   string                        `json:"verify_mode,omitempty"`
	SelectedDir  string                        `json:"selected_dir,omitempty"`
	Detail       string                        `json:"detail,omitempty"`
}

type RelocateTestPreflightWarningDTO struct {
	Code         string `json:"code"`
	LocatorIndex int    `json:"locator_index"`
	Detail       string `json:"detail"`
}

type RelocateTestResultDTO struct {
	RuleID            string                            `json:"rule_id"`
	PreflightWarnings []RelocateTestPreflightWarningDTO `json:"preflight_warnings"`
	Tasks             []RelocateTestTaskTraceDTO        `json:"tasks"`
}

type RelocateHistoryQuery struct {
	RuleID string
	TaskID string
	Action string
	Limit  int
	Offset int
}

type RelocateHistoryItemDTO struct {
	ID           int64  `json:"id"`
	RuleID       string `json:"rule_id"`
	TaskID       string `json:"task_id,omitempty"`
	TaskName     string `json:"task_name"`
	Protocol     string `json:"protocol,omitempty"`
	FromDir      string `json:"from_dir"`
	ToDir        string `json:"to_dir,omitempty"`
	LocatorKind  string `json:"locator_kind,omitempty"`
	LocatorIndex int    `json:"locator_index"`
	VerifyMode   string `json:"verify_mode,omitempty"`
	Action       string `json:"action"`
	Detail       string `json:"detail,omitempty"`
	ProcessedAt  string `json:"processed_at"`
}

type RelocateHistoryPageDTO struct {
	Total  int64                    `json:"total"`
	Limit  int                      `json:"limit"`
	Offset int                      `json:"offset"`
	Items  []RelocateHistoryItemDTO `json:"items"`
}
