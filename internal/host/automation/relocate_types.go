package automation

import (
	"log/slog"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type RelocatePathMap struct {
	From string `json:"from" yaml:"from"`
	To   string `json:"to" yaml:"to"`
}

type RelocateJSONExtractEntry struct {
	Path            string `json:"path" yaml:"path"`
	Regex           string `json:"regex,omitempty" yaml:"regex,omitempty"`
	Template        string `json:"template,omitempty" yaml:"template,omitempty"`
	SubpathTemplate string `json:"subpath_template,omitempty" yaml:"subpath_template,omitempty"`
	EmitBaseAlso    bool   `json:"emit_base_also,omitzero" yaml:"emit_base_also,omitempty"`
}

type RelocateJSONExtractSpec struct {
	OKPath         string                     `json:"ok_path,omitempty" yaml:"ok_path,omitempty"`
	OKEquals       any                        `json:"ok_equals,omitzero" yaml:"ok_equals,omitempty"`
	ItemsPath      string                     `json:"items_path,omitempty" yaml:"items_path,omitempty"`
	SkipIfNonEmpty []string                   `json:"skip_if_non_empty,omitempty" yaml:"skip_if_non_empty,omitempty"`
	RequireEquals  map[string]any             `json:"require_equals,omitempty" yaml:"require_equals,omitempty"`
	IgnoreCase     bool                       `json:"ignore_case,omitzero" yaml:"ignore_case,omitempty"`
	Extract        []RelocateJSONExtractEntry `json:"extract" yaml:"extract"`
}

type RelocateMatchConfig struct {
	SourcePrefixes []string             `json:"source_prefixes,omitempty" yaml:"source_prefixes,omitempty"`
	Protocols      []task.Protocol      `json:"protocols,omitempty" yaml:"protocols,omitempty"`
	States         []RelocateMatchState `json:"states,omitempty" yaml:"states,omitempty"`
	Categories     []string             `json:"categories,omitempty" yaml:"categories,omitempty"`
	Tags           []string             `json:"tags,omitempty" yaml:"tags,omitempty"`
}

type RelocateLocatorConfig struct {
	Type               RelocateLocatorKind      `json:"type" yaml:"type"`
	FromPrefix         string                   `json:"from_prefix,omitempty" yaml:"from_prefix,omitempty"`
	ToPrefix           string                   `json:"to_prefix,omitempty" yaml:"to_prefix,omitempty"`
	MatchRegex         string                   `json:"match_regex,omitempty" yaml:"match_regex,omitempty"`
	Replace            string                   `json:"replace,omitempty" yaml:"replace,omitempty"`
	Dirs               []string                 `json:"dirs,omitempty" yaml:"dirs,omitempty"`
	Scope              RelocateHTTPScope        `json:"scope,omitzero" yaml:"scope,omitempty"`
	Method             string                   `json:"method,omitempty" yaml:"method,omitempty"`
	URL                string                   `json:"url,omitempty" yaml:"url,omitempty"`
	Query              map[string]string        `json:"query,omitempty" yaml:"query,omitempty"`
	QueryEnv           map[string]string        `json:"query_env,omitempty" yaml:"query_env,omitempty"`
	Headers            map[string]string        `json:"headers,omitempty" yaml:"headers,omitempty"`
	HeaderEnv          map[string]string        `json:"header_env,omitempty" yaml:"header_env,omitempty"`
	BodyJSON           any                      `json:"body_json,omitzero" yaml:"body_json,omitempty"`
	Timeout            *algebraic.Duration      `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	MaxResponseBytes   int64                    `json:"max_response_bytes,omitzero" yaml:"max_response_bytes,omitempty"`
	MaxRequestsPerPass int                      `json:"max_requests_per_pass,omitzero" yaml:"max_requests_per_pass,omitempty"`
	AllowRedirects     bool                     `json:"allow_redirects,omitzero" yaml:"allow_redirects,omitempty"`
	Path               string                   `json:"path,omitempty" yaml:"path,omitempty"`
	Format             RelocateFileFormat       `json:"format,omitzero" yaml:"format,omitempty"`
	MaxBytes           int64                    `json:"max_bytes,omitzero" yaml:"max_bytes,omitempty"`
	MaxLines           int                      `json:"max_lines,omitzero" yaml:"max_lines,omitempty"`
	ExtractSpec        *RelocateJSONExtractSpec `json:"extract_spec,omitempty" yaml:"extract_spec,omitempty"`
	PathMaps           []RelocatePathMap        `json:"path_maps,omitempty" yaml:"path_maps,omitempty"`
	AllowedRoots       []string                 `json:"allowed_roots,omitempty" yaml:"allowed_roots,omitempty"`
	StripFileSuffixes  *bool                    `json:"strip_file_suffixes,omitempty" yaml:"strip_file_suffixes,omitempty"`
	Roots              []string                 `json:"roots,omitempty" yaml:"roots,omitempty"`
	MaxDepth           *int                     `json:"max_depth,omitempty" yaml:"max_depth,omitempty"`
	IgnoreDirs         []string                 `json:"ignore_dirs,omitempty" yaml:"ignore_dirs,omitempty"`
}

type RelocateActionConfig struct {
	AutoResume *bool `json:"auto_resume,omitempty" yaml:"auto_resume,omitempty"`
	Resume     *bool `json:"resume,omitempty" yaml:"resume,omitempty"`
	DryRun     bool  `json:"dry_run,omitzero" yaml:"dry_run,omitempty"`
}

type RelocateRuleConfig struct {
	ID          string                  `json:"id" yaml:"id"`
	Enabled     *bool                   `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	Match       RelocateMatchConfig     `json:"match" yaml:"match"`
	SourceCheck RelocateSourceCheck     `json:"source_check,omitzero" yaml:"source_check,omitempty"`
	VerifyMode  RelocateVerifyMode      `json:"verify_mode,omitzero" yaml:"verify_mode,omitempty"`
	SettleDelay *algebraic.Duration     `json:"settle_delay,omitempty" yaml:"settle_delay,omitempty"`
	Locators    []RelocateLocatorConfig `json:"locators" yaml:"locators"`
	Action      RelocateActionConfig    `json:"action,omitzero" yaml:"action,omitempty"`
}

type RelocateControllerConfig struct {
	Enabled              bool
	PollInterval         algebraic.Duration
	EventDebounce        algebraic.Duration
	SettleDelay          algebraic.Duration
	HTTPTimeout          algebraic.Duration
	MaxResponseBytes     option.ByteSize
	HistoryRetentionDays int
	Rules                []RelocateRuleConfig
	Clock                ports.Clock
	Env                  ports.EnvPort
	FS                   RelocateFS
	HTTP                 HTTPClientProvider
	Tasks                RelocateTaskBackend
	Events               RelocateEventSubscriber
	Store                RelocateStore
	Logger               *slog.Logger
}

type RelocateHistoryRecord struct {
	ID           int64
	RuleID       string
	TaskID       task.TaskID
	TaskName     string
	Protocol     task.Protocol
	FromDir      string
	ToDir        string
	LocatorKind  RelocateLocatorKind
	LocatorIndex int
	VerifyMode   RelocateVerifyMode
	Action       RelocateActionKind
	Detail       string
	ProcessedAt  time.Time
}

type RelocateHistoryFilter struct {
	RuleID string
	TaskID task.TaskID
	Action RelocateActionKind
	Limit  int
	Offset int
}

type RelocateHistoryPage struct {
	Items []RelocateHistoryRecord
	Total int64
}

type RelocateMetricsSnapshot struct {
	RulesActive    int
	RunsTotal      uint64
	RelocatedTotal uint64
	AmbiguousTotal uint64
	SettlingTotal  uint64
	ErrorsTotal    uint64
}

type RelocateRuleStatus struct {
	ID             string
	Enabled        bool
	SourceCheck    RelocateSourceCheck
	VerifyMode     RelocateVerifyMode
	DryRun         bool
	LocatorCount   int
	LastRunAt      time.Time
	LastError      string
	RelocatedTotal uint64
	AmbiguousTotal uint64
	SettlingTotal  uint64
	ErrorsTotal    uint64
}

type RelocateStatusSnapshot struct {
	Enabled              bool
	Running              bool
	PollInterval         algebraic.Duration
	EventDebounce        algebraic.Duration
	SettleDelay          algebraic.Duration
	HTTPTimeout          algebraic.Duration
	MaxResponseBytes     int64
	HistoryRetentionDays int
	LastRunAt            time.Time
	Rules                []RelocateRuleStatus
}

type RelocateReconcileRequest struct {
	RuleID string
	TaskID task.TaskID
	DryRun bool
	Hints  []string
}

type RelocateReconcileItem struct {
	RuleID       string
	TaskID       task.TaskID
	TaskName     string
	FromDir      string
	ToDir        string
	LocatorKind  RelocateLocatorKind
	LocatorIndex int
	VerifyMode   RelocateVerifyMode
	Action       RelocateActionKind
	Detail       string
}

type RelocateReconcileResult struct {
	StartedAt  time.Time
	FinishedAt time.Time
	Evaluated  int
	Relocated  int
	DryRun     int
	Ambiguous  int
	Settling   int
	Errors     int
	Items      []RelocateReconcileItem
}

type RelocateTestRequest struct {
	RuleID         string
	Rule           *RelocateRuleConfig
	TaskID         task.TaskID
	SampleResponse []byte
	Hints          []string
}

type RelocateTestCandidateTrace struct {
	Dir      string
	Verified bool
	Detail   string
}

type RelocateTestLocatorTrace struct {
	LocatorIndex int
	Kind         RelocateLocatorKind
	Extracted    []string
	Mapped       []string
	Candidates   []RelocateTestCandidateTrace
	Warnings     []string
	Error        string
}

const (
	RelocateTestDecisionWouldRelocate = "would_relocate"
	RelocateTestDecisionAmbiguous     = "ambiguous"
	RelocateTestDecisionNotFound      = "not_found"
	RelocateTestDecisionSkipped       = "skipped"
	RelocateTestDecisionError         = "error"
)

const (
	RelocatePreflightSourceTargetOverlap    = "source_target_overlap"
	RelocatePreflightScanRootContainsSource = "scan_root_contains_source"
	RelocatePreflightPathNotFound           = "path_not_found"
	RelocatePreflightPathNotReadable        = "path_not_readable"
	RelocatePreflightPathNotAccessible      = "path_not_accessible"
	RelocatePreflightFileTooLarge           = "file_too_large"
	RelocatePreflightEnvVarUnset            = "env_var_unset"
	RelocatePreflightEnvVarInvalid          = "env_var_invalid"
	RelocatePreflightSizeVerifyZeroSettle   = "size_verify_zero_settle"
	RelocatePreflightHashVerifyNonBT        = "hash_verify_non_bt"
	RelocatePreflightTruncated              = "truncated"
)

type RelocateTestPreflightWarning struct {
	Code         string
	LocatorIndex int
	Detail       string
}

type RelocateTestTaskTrace struct {
	TaskID       task.TaskID
	TaskName     string
	FromDir      string
	Matched      bool
	MatchReason  string
	SourceReady  bool
	SourceCheck  string
	MissingFiles []string
	Locators     []RelocateTestLocatorTrace
	Decision     string
	Action       RelocateActionKind
	VerifyMode   RelocateVerifyMode
	SelectedDir  string
	Detail       string
}

type RelocateTestResult struct {
	RuleID            string
	PreflightWarnings []RelocateTestPreflightWarning
	Tasks             []RelocateTestTaskTrace
}
