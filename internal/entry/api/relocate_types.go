package api

import "encoding/json/jsontext"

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
