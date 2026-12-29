package automation

import (
	"encoding"
	"fmt"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

var (
	_ encoding.TextAppender    = RelocateLocatorKindInvalid
	_ encoding.TextMarshaler   = RelocateLocatorKindInvalid
	_ encoding.TextUnmarshaler = (*RelocateLocatorKind)(nil)
	_ encoding.TextAppender    = RelocateSourceCheckInvalid
	_ encoding.TextMarshaler   = RelocateSourceCheckInvalid
	_ encoding.TextUnmarshaler = (*RelocateSourceCheck)(nil)
	_ encoding.TextAppender    = RelocateHTTPScopeInvalid
	_ encoding.TextMarshaler   = RelocateHTTPScopeInvalid
	_ encoding.TextUnmarshaler = (*RelocateHTTPScope)(nil)
	_ encoding.TextAppender    = RelocateVerifyModeInvalid
	_ encoding.TextMarshaler   = RelocateVerifyModeInvalid
	_ encoding.TextUnmarshaler = (*RelocateVerifyMode)(nil)
	_ encoding.TextAppender    = RelocateActionKindInvalid
	_ encoding.TextMarshaler   = RelocateActionKindInvalid
	_ encoding.TextUnmarshaler = (*RelocateActionKind)(nil)
	_ encoding.TextAppender    = RelocateMatchStateInvalid
	_ encoding.TextMarshaler   = RelocateMatchStateInvalid
	_ encoding.TextUnmarshaler = (*RelocateMatchState)(nil)
	_ encoding.TextAppender    = RelocateFileFormatInvalid
	_ encoding.TextMarshaler   = RelocateFileFormatInvalid
	_ encoding.TextUnmarshaler = (*RelocateFileFormat)(nil)
)

const (
	DefaultRelocatePollInterval         = 15 * time.Second
	MinRelocatePollInterval             = time.Second
	MaxRelocatePollInterval             = 24 * time.Hour
	DefaultRelocateEventDebounce        = 2 * time.Second
	MaxRelocateEventDebounce            = 5 * time.Minute
	DefaultRelocateSettleDelay          = time.Duration(0)
	MaxRelocateSettleDelay              = 10 * time.Minute
	DefaultRelocateHTTPTimeout          = 15 * time.Second
	MinRelocateHTTPTimeout              = time.Second
	MaxRelocateHTTPTimeout              = 5 * time.Minute
	DefaultRelocateMaxResponseBytes     = int64(4 << 20)
	MaxRelocateResponseBytes            = int64(16 << 20)
	DefaultRelocateHistoryRetentionDays = 90
	MinRelocateHistoryRetentionDays     = 1
	MaxRelocateHistoryRetentionDays     = 3650
	RelocatePruneInterval               = 24 * time.Hour
	MaxRelocateHintsPerRequest          = 256
	DefaultRelocateScanDepth            = 6
	MaxRelocateScanDepth                = 32
	DefaultRelocateNDJSONMaxLines       = 1000
	MaxRelocateNDJSONMaxLines           = 10000
	MaxRelocateNDJSONWarnings           = 50
	DefaultRelocateTaskHTTPMaxRequests  = 50
	MaxRelocateTaskHTTPMaxRequests      = 500
	MaxRelocateRules                    = 64
	MaxRelocateLocatorsPerRule          = 16
	MaxRelocateRuleIDBytes              = 64
	MaxRelocateRegexBytes               = 1024
	MaxRelocateSecretEnvNameBytes       = 128
	MaxRelocateRedirects                = 5
	RelocateSecretEnvPrefix             = "KAKERA_RELOCATE_SECRET_"
)

type relocateEnum interface {
	~uint8
	IsValid() bool
	String() string
}

func appendRelocateEnumText[T relocateEnum](b []byte, v T, label string) ([]byte, error) {
	if !v.IsValid() {
		return b, fmt.Errorf("%w: invalid %s %d", ErrInvalidArgument, label, uint8(v))
	}
	return append(b, v.String()...), nil
}

func parseRelocateEnum[T relocateEnum](raw string, invalid T, all []T, label string) (T, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	for _, v := range all {
		if v.String() == norm {
			return v, nil
		}
	}
	return invalid, fmt.Errorf("%w: invalid %s %q", ErrInvalidArgument, label, redact.Text(raw))
}

func unmarshalRelocateEnumText[T any](dst *T, text []byte, parse func(string) (T, error), label string) error {
	if dst == nil {
		return fmt.Errorf("%w: nil %s receiver", ErrInvalidArgument, label)
	}
	parsed, err := parse(string(text))
	*dst = parsed
	return err
}

//kakera:failclosed
type RelocateLocatorKind uint8

const (
	RelocateLocatorKindInvalid RelocateLocatorKind = iota
	RelocateLocatorPathRewrite
	RelocateLocatorHTTPJSON
	RelocateLocatorFileJSON
	RelocateLocatorLocalScan
	RelocateLocatorHints
)

func AllRelocateLocatorKinds() []RelocateLocatorKind {
	return []RelocateLocatorKind{
		RelocateLocatorPathRewrite,
		RelocateLocatorHTTPJSON,
		RelocateLocatorFileJSON,
		RelocateLocatorLocalScan,
		RelocateLocatorHints,
	}
}

func (k RelocateLocatorKind) IsValid() bool {
	return k >= RelocateLocatorPathRewrite && k <= RelocateLocatorHints
}

func (k RelocateLocatorKind) String() string {
	switch k {
	case RelocateLocatorPathRewrite:
		return "path_rewrite"
	case RelocateLocatorHTTPJSON:
		return "http_json"
	case RelocateLocatorFileJSON:
		return "file_json"
	case RelocateLocatorLocalScan:
		return "local_scan"
	case RelocateLocatorHints:
		return "hints"
	case RelocateLocatorKindInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (k RelocateLocatorKind) AppendText(b []byte) ([]byte, error) {
	return appendRelocateEnumText(b, k, "relocate locator kind")
}

func (k RelocateLocatorKind) MarshalText() ([]byte, error) { return k.AppendText(nil) }

func (k *RelocateLocatorKind) UnmarshalText(text []byte) error {
	return unmarshalRelocateEnumText(k, text, ParseRelocateLocatorKind, "RelocateLocatorKind")
}

func ParseRelocateLocatorKind(raw string) (RelocateLocatorKind, error) {
	return parseRelocateEnum(raw, RelocateLocatorKindInvalid, AllRelocateLocatorKinds(), "relocate locator kind")
}

//kakera:failclosed
type RelocateSourceCheck uint8

const (
	RelocateSourceCheckInvalid RelocateSourceCheck = iota
	RelocateSourceCheckAnyMissing
	RelocateSourceCheckAllMissing
	RelocateSourceCheckAlways
)

func AllRelocateSourceChecks() []RelocateSourceCheck {
	return []RelocateSourceCheck{RelocateSourceCheckAnyMissing, RelocateSourceCheckAllMissing, RelocateSourceCheckAlways}
}

func (c RelocateSourceCheck) IsValid() bool {
	return c >= RelocateSourceCheckAnyMissing && c <= RelocateSourceCheckAlways
}

func (c RelocateSourceCheck) String() string {
	switch c {
	case RelocateSourceCheckAnyMissing:
		return "any_missing"
	case RelocateSourceCheckAllMissing:
		return "all_missing"
	case RelocateSourceCheckAlways:
		return "always"
	case RelocateSourceCheckInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (c RelocateSourceCheck) AppendText(b []byte) ([]byte, error) {
	return appendRelocateEnumText(b, c, "relocate source check")
}

func (c RelocateSourceCheck) MarshalText() ([]byte, error) { return c.AppendText(nil) }

func (c *RelocateSourceCheck) UnmarshalText(text []byte) error {
	return unmarshalRelocateEnumText(c, text, ParseRelocateSourceCheck, "RelocateSourceCheck")
}

func ParseRelocateSourceCheck(raw string) (RelocateSourceCheck, error) {
	return parseRelocateEnum(raw, RelocateSourceCheckInvalid, AllRelocateSourceChecks(), "relocate source check")
}

//kakera:failclosed
type RelocateHTTPScope uint8

const (
	RelocateHTTPScopeInvalid RelocateHTTPScope = iota
	RelocateHTTPScopePass
	RelocateHTTPScopeTask
)

func AllRelocateHTTPScopes() []RelocateHTTPScope {
	return []RelocateHTTPScope{RelocateHTTPScopePass, RelocateHTTPScopeTask}
}

func (s RelocateHTTPScope) IsValid() bool {
	return s >= RelocateHTTPScopePass && s <= RelocateHTTPScopeTask
}

func (s RelocateHTTPScope) String() string {
	switch s {
	case RelocateHTTPScopePass:
		return "pass"
	case RelocateHTTPScopeTask:
		return "task"
	case RelocateHTTPScopeInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (s RelocateHTTPScope) AppendText(b []byte) ([]byte, error) {
	return appendRelocateEnumText(b, s, "relocate http scope")
}

func (s RelocateHTTPScope) MarshalText() ([]byte, error) { return s.AppendText(nil) }

func (s *RelocateHTTPScope) UnmarshalText(text []byte) error {
	return unmarshalRelocateEnumText(s, text, ParseRelocateHTTPScope, "RelocateHTTPScope")
}

func ParseRelocateHTTPScope(raw string) (RelocateHTTPScope, error) {
	return parseRelocateEnum(raw, RelocateHTTPScopeInvalid, AllRelocateHTTPScopes(), "relocate http scope")
}

//kakera:failclosed
type RelocateVerifyMode uint8

const (
	RelocateVerifyModeInvalid RelocateVerifyMode = iota
	RelocateVerifyModeAuto
	RelocateVerifyModeQuickHash
	RelocateVerifyModeFullHash
	RelocateVerifyModeSize
)

func AllRelocateVerifyModes() []RelocateVerifyMode {
	return []RelocateVerifyMode{RelocateVerifyModeAuto, RelocateVerifyModeQuickHash, RelocateVerifyModeFullHash, RelocateVerifyModeSize}
}

func (m RelocateVerifyMode) IsValid() bool {
	return m >= RelocateVerifyModeAuto && m <= RelocateVerifyModeSize
}

func (m RelocateVerifyMode) String() string {
	switch m {
	case RelocateVerifyModeAuto:
		return "auto"
	case RelocateVerifyModeQuickHash:
		return "quick_hash"
	case RelocateVerifyModeFullHash:
		return "full_hash"
	case RelocateVerifyModeSize:
		return "size"
	case RelocateVerifyModeInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (m RelocateVerifyMode) AppendText(b []byte) ([]byte, error) {
	return appendRelocateEnumText(b, m, "relocate verify mode")
}

func (m RelocateVerifyMode) MarshalText() ([]byte, error) { return m.AppendText(nil) }

func (m *RelocateVerifyMode) UnmarshalText(text []byte) error {
	return unmarshalRelocateEnumText(m, text, ParseRelocateVerifyMode, "RelocateVerifyMode")
}

func ParseRelocateVerifyMode(raw string) (RelocateVerifyMode, error) {
	return parseRelocateEnum(raw, RelocateVerifyModeInvalid, AllRelocateVerifyModes(), "relocate verify mode")
}

//kakera:failclosed
type RelocateActionKind uint8

const (
	RelocateActionKindInvalid RelocateActionKind = iota
	RelocateActionRelocated
	RelocateActionDryRun
	RelocateActionAmbiguous
	RelocateActionSettling
	RelocateActionError
)

func AllRelocateActionKinds() []RelocateActionKind {
	return []RelocateActionKind{RelocateActionRelocated, RelocateActionDryRun, RelocateActionAmbiguous, RelocateActionSettling, RelocateActionError}
}

func (a RelocateActionKind) IsValid() bool {
	return a >= RelocateActionRelocated && a <= RelocateActionError
}

func (a RelocateActionKind) String() string {
	switch a {
	case RelocateActionRelocated:
		return "relocated"
	case RelocateActionDryRun:
		return "dry_run"
	case RelocateActionAmbiguous:
		return "ambiguous"
	case RelocateActionSettling:
		return "settling"
	case RelocateActionError:
		return "error"
	case RelocateActionKindInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (a RelocateActionKind) AppendText(b []byte) ([]byte, error) {
	return appendRelocateEnumText(b, a, "relocate action kind")
}

func (a RelocateActionKind) MarshalText() ([]byte, error) { return a.AppendText(nil) }

func (a *RelocateActionKind) UnmarshalText(text []byte) error {
	return unmarshalRelocateEnumText(a, text, ParseRelocateActionKind, "RelocateActionKind")
}

func ParseRelocateActionKind(raw string) (RelocateActionKind, error) {
	return parseRelocateEnum(raw, RelocateActionKindInvalid, AllRelocateActionKinds(), "relocate action kind")
}

//kakera:failclosed
type RelocateMatchState uint8

const (
	RelocateMatchStateInvalid RelocateMatchState = iota
	RelocateMatchStateSeeding
	RelocateMatchStateCompleted
	RelocateMatchStatePaused
	RelocateMatchStateErrorNotFound
)

func AllRelocateMatchStates() []RelocateMatchState {
	return []RelocateMatchState{RelocateMatchStateSeeding, RelocateMatchStateCompleted, RelocateMatchStatePaused, RelocateMatchStateErrorNotFound}
}

func (s RelocateMatchState) IsValid() bool {
	return s >= RelocateMatchStateSeeding && s <= RelocateMatchStateErrorNotFound
}

func (s RelocateMatchState) String() string {
	switch s {
	case RelocateMatchStateSeeding:
		return "seeding"
	case RelocateMatchStateCompleted:
		return "completed"
	case RelocateMatchStatePaused:
		return "paused"
	case RelocateMatchStateErrorNotFound:
		return "error:not_found"
	case RelocateMatchStateInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (s RelocateMatchState) AppendText(b []byte) ([]byte, error) {
	return appendRelocateEnumText(b, s, "relocate match state")
}

func (s RelocateMatchState) MarshalText() ([]byte, error) { return s.AppendText(nil) }

func (s *RelocateMatchState) UnmarshalText(text []byte) error {
	return unmarshalRelocateEnumText(s, text, ParseRelocateMatchState, "RelocateMatchState")
}

func ParseRelocateMatchState(raw string) (RelocateMatchState, error) {
	return parseRelocateEnum(raw, RelocateMatchStateInvalid, AllRelocateMatchStates(), "relocate match state")
}

// MatchesTask reports whether t satisfies this match state selector.
func (s RelocateMatchState) MatchesTask(t *task.Task) bool {
	if t == nil {
		return false
	}
	switch s {
	case RelocateMatchStateSeeding:
		return t.State == task.StateSeeding
	case RelocateMatchStateCompleted:
		return t.State == task.StateCompleted
	case RelocateMatchStatePaused:
		return t.State == task.StatePaused
	case RelocateMatchStateErrorNotFound:
		return t.State == task.StateError && t.ErrorKind == task.ErrorNotFound
	case RelocateMatchStateInvalid:
		return false
	default:
		return false
	}
}

//kakera:failclosed
type RelocateFileFormat uint8

const (
	RelocateFileFormatInvalid RelocateFileFormat = iota
	RelocateFileFormatJSON
	RelocateFileFormatNDJSON
)

func AllRelocateFileFormats() []RelocateFileFormat {
	return []RelocateFileFormat{RelocateFileFormatJSON, RelocateFileFormatNDJSON}
}

func (f RelocateFileFormat) IsValid() bool {
	return f >= RelocateFileFormatJSON && f <= RelocateFileFormatNDJSON
}

func (f RelocateFileFormat) String() string {
	switch f {
	case RelocateFileFormatJSON:
		return "json"
	case RelocateFileFormatNDJSON:
		return "ndjson"
	case RelocateFileFormatInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (f RelocateFileFormat) AppendText(b []byte) ([]byte, error) {
	return appendRelocateEnumText(b, f, "relocate file format")
}

func (f RelocateFileFormat) MarshalText() ([]byte, error) { return f.AppendText(nil) }

func (f *RelocateFileFormat) UnmarshalText(text []byte) error {
	return unmarshalRelocateEnumText(f, text, ParseRelocateFileFormat, "RelocateFileFormat")
}

func ParseRelocateFileFormat(raw string) (RelocateFileFormat, error) {
	return parseRelocateEnum(raw, RelocateFileFormatInvalid, AllRelocateFileFormats(), "relocate file format")
}

// ValidateRelocateRuleID validates a relocate rule identifier.
func ValidateRelocateRuleID(id string) error {
	if id == "" || len(id) > MaxRelocateRuleIDBytes || id == "." || id == ".." {
		return fmt.Errorf("%w: invalid relocate rule id", ErrInvalidArgument)
	}
	for i := range len(id) {
		b := id[i]
		ok := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '.' || b == '_' || b == '-'
		if !ok {
			return fmt.Errorf("%w: relocate rule id %q must match [a-zA-Z0-9._-]+", ErrInvalidArgument, redact.Text(id))
		}
	}
	return nil
}

// ValidateRelocateSecretEnvName enforces ^KAKERA_RELOCATE_SECRET_[A-Z0-9_]+$ with bounded length.
func ValidateRelocateSecretEnvName(name string) error {
	if !strings.HasPrefix(name, RelocateSecretEnvPrefix) {
		return fmt.Errorf("%w: secret env var must start with %s", ErrInvalidArgument, RelocateSecretEnvPrefix)
	}
	if len(name) <= len(RelocateSecretEnvPrefix) || len(name) > MaxRelocateSecretEnvNameBytes {
		return fmt.Errorf("%w: secret env var name length out of range", ErrInvalidArgument)
	}
	for i := len(RelocateSecretEnvPrefix); i < len(name); i++ {
		b := name[i]
		if (b < 'A' || b > 'Z') && (b < '0' || b > '9') && b != '_' {
			return fmt.Errorf("%w: secret env var name contains invalid character", ErrInvalidArgument)
		}
	}
	return nil
}
