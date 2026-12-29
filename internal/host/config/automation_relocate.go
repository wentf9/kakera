package config

import (
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
)

const (
	DefaultAutomationRelocateEnabled              = false
	DefaultAutomationRelocatePollInterval         = automation.DefaultRelocatePollInterval
	MinAutomationRelocatePollInterval             = automation.MinRelocatePollInterval
	MaxAutomationRelocatePollInterval             = automation.MaxRelocatePollInterval
	DefaultAutomationRelocateEventDebounce        = automation.DefaultRelocateEventDebounce
	MaxAutomationRelocateEventDebounce            = automation.MaxRelocateEventDebounce
	DefaultAutomationRelocateSettleDelay          = automation.DefaultRelocateSettleDelay
	MaxAutomationRelocateSettleDelay              = automation.MaxRelocateSettleDelay
	DefaultAutomationRelocateHTTPTimeout          = automation.DefaultRelocateHTTPTimeout
	MinAutomationRelocateHTTPTimeout              = automation.MinRelocateHTTPTimeout
	MaxAutomationRelocateHTTPTimeout              = automation.MaxRelocateHTTPTimeout
	DefaultAutomationRelocateMaxResponseBytes     = automation.DefaultRelocateMaxResponseBytes
	MaxAutomationRelocateResponseBytes            = automation.MaxRelocateResponseBytes
	DefaultAutomationRelocateHistoryRetentionDays = automation.DefaultRelocateHistoryRetentionDays
	MinAutomationRelocateHistoryRetentionDays     = automation.MinRelocateHistoryRetentionDays
	MaxAutomationRelocateHistoryRetentionDays     = automation.MaxRelocateHistoryRetentionDays
)

const (
	EnvAutomationRelocateEnabled              = "KAKERA_AUTOMATION_RELOCATE_ENABLED"
	EnvAutomationRelocatePollInterval         = "KAKERA_AUTOMATION_RELOCATE_POLL_INTERVAL"
	EnvAutomationRelocateEventDebounce        = "KAKERA_AUTOMATION_RELOCATE_EVENT_DEBOUNCE"
	EnvAutomationRelocateSettleDelay          = "KAKERA_AUTOMATION_RELOCATE_SETTLE_DELAY"
	EnvAutomationRelocateHTTPTimeout          = "KAKERA_AUTOMATION_RELOCATE_HTTP_TIMEOUT"
	EnvAutomationRelocateMaxResponseBytes     = "KAKERA_AUTOMATION_RELOCATE_MAX_RESPONSE_BYTES"
	EnvAutomationRelocateHistoryRetentionDays = "KAKERA_AUTOMATION_RELOCATE_HISTORY_RETENTION_DAYS"
)

type RelocateConfig struct {
	Enabled              bool
	PollInterval         algebraic.Duration
	EventDebounce        algebraic.Duration
	SettleDelay          algebraic.Duration
	HTTPTimeout          algebraic.Duration
	MaxResponseBytes     option.ByteSize
	HistoryRetentionDays int
	Rules                []automation.RelocateRuleConfig
}

func defaultRelocateConfig() RelocateConfig {
	maxResp, _ := option.NewByteSize(DefaultAutomationRelocateMaxResponseBytes)
	return RelocateConfig{
		Enabled:              DefaultAutomationRelocateEnabled,
		PollInterval:         algebraic.FromStdDuration(DefaultAutomationRelocatePollInterval),
		EventDebounce:        algebraic.FromStdDuration(DefaultAutomationRelocateEventDebounce),
		SettleDelay:          algebraic.FromStdDuration(DefaultAutomationRelocateSettleDelay),
		HTTPTimeout:          algebraic.FromStdDuration(DefaultAutomationRelocateHTTPTimeout),
		MaxResponseBytes:     maxResp,
		HistoryRetentionDays: DefaultAutomationRelocateHistoryRetentionDays,
	}
}

// Redacted returns a deep copy of RelocateConfig with sensitive HTTP headers masked.
// Env var names in header_env and query_env are preserved because they are references, not secret values.
func (r RelocateConfig) Redacted() RelocateConfig {
	cp := r
	cp.Rules = RedactedRelocateRules(r.Rules)
	return cp
}

// RedactedRelocateRules returns a deep copy of rules with sensitive locator HTTP headers masked to [REDACTED].
func RedactedRelocateRules(rules []automation.RelocateRuleConfig) []automation.RelocateRuleConfig {
	cp := CloneRelocateRules(rules)
	for i := range cp {
		for j := range cp[i].Locators {
			hdrs := cp[i].Locators[j].Headers
			for k := range hdrs {
				if redact.IsSensitiveHeader(k) {
					hdrs[k] = redact.Placeholder
				}
			}
		}
	}
	return cp
}

// CloneRelocateRules returns a deep copy of rules with no shared mutable slices, maps, or pointers.
func CloneRelocateRules(rules []automation.RelocateRuleConfig) []automation.RelocateRuleConfig {
	if rules == nil {
		return nil
	}
	out := make([]automation.RelocateRuleConfig, len(rules))
	for i := range rules {
		out[i] = cloneRelocateRule(&rules[i])
	}
	return out
}

func cloneRelocateRule(src *automation.RelocateRuleConfig) automation.RelocateRuleConfig {
	cp := *src
	cp.Enabled = cloneBoolPtr(src.Enabled)
	cp.SettleDelay = cloneDurationPtr(src.SettleDelay)
	cp.Match = automation.RelocateMatchConfig{
		SourcePrefixes: slices.Clone(src.Match.SourcePrefixes),
		Protocols:      slices.Clone(src.Match.Protocols),
		States:         slices.Clone(src.Match.States),
		Categories:     slices.Clone(src.Match.Categories),
		Tags:           slices.Clone(src.Match.Tags),
	}
	if src.Locators != nil {
		locs := make([]automation.RelocateLocatorConfig, len(src.Locators))
		for i := range src.Locators {
			locs[i] = cloneRelocateLocator(&src.Locators[i])
		}
		cp.Locators = locs
	}
	cp.Action = automation.RelocateActionConfig{
		AutoResume: cloneBoolPtr(src.Action.AutoResume),
		Resume:     cloneBoolPtr(src.Action.Resume),
		DryRun:     src.Action.DryRun,
	}
	return cp
}

func cloneRelocateLocator(src *automation.RelocateLocatorConfig) automation.RelocateLocatorConfig {
	cp := *src
	cp.Dirs = slices.Clone(src.Dirs)
	cp.Query = maps.Clone(src.Query)
	cp.QueryEnv = maps.Clone(src.QueryEnv)
	cp.Headers = maps.Clone(src.Headers)
	cp.HeaderEnv = maps.Clone(src.HeaderEnv)
	cp.BodyJSON = cloneRelocateAny(src.BodyJSON)
	cp.Timeout = cloneDurationPtr(src.Timeout)
	if src.ExtractSpec != nil {
		spec := *src.ExtractSpec
		spec.OKEquals = cloneRelocateAny(src.ExtractSpec.OKEquals)
		spec.SkipIfNonEmpty = slices.Clone(src.ExtractSpec.SkipIfNonEmpty)
		if src.ExtractSpec.RequireEquals != nil {
			req := make(map[string]any, len(src.ExtractSpec.RequireEquals))
			for k, v := range src.ExtractSpec.RequireEquals {
				req[k] = cloneRelocateAny(v)
			}
			spec.RequireEquals = req
		}
		spec.Extract = slices.Clone(src.ExtractSpec.Extract)
		cp.ExtractSpec = &spec
	}
	cp.PathMaps = slices.Clone(src.PathMaps)
	cp.AllowedRoots = slices.Clone(src.AllowedRoots)
	cp.StripFileSuffixes = cloneBoolPtr(src.StripFileSuffixes)
	cp.Roots = slices.Clone(src.Roots)
	cp.MaxDepth = cloneIntPtr(src.MaxDepth)
	cp.IgnoreDirs = slices.Clone(src.IgnoreDirs)
	return cp
}

func cloneRelocateAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, elem := range x {
			out[k] = cloneRelocateAny(elem)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = cloneRelocateAny(elem)
		}
		return out
	default:
		return v
	}
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneDurationPtr(p *algebraic.Duration) *algebraic.Duration {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// RelocateRulesEqual reports deep structural equality between two relocate rule slices without reflection.
func RelocateRulesEqual(a, b []automation.RelocateRuleConfig) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !relocateRuleEqual(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

func relocateRuleEqual(a, b *automation.RelocateRuleConfig) bool {
	if a.ID != b.ID ||
		!boolPtrEqual(a.Enabled, b.Enabled) ||
		!relocateMatchEqual(&a.Match, &b.Match) ||
		a.SourceCheck != b.SourceCheck ||
		a.VerifyMode != b.VerifyMode ||
		!durationPtrEqual(a.SettleDelay, b.SettleDelay) ||
		!relocateActionEqual(a.Action, b.Action) ||
		len(a.Locators) != len(b.Locators) {
		return false
	}
	for i := range a.Locators {
		if !relocateLocatorEqual(&a.Locators[i], &b.Locators[i]) {
			return false
		}
	}
	return true
}

func relocateMatchEqual(a, b *automation.RelocateMatchConfig) bool {
	return slices.Equal(a.SourcePrefixes, b.SourcePrefixes) &&
		slices.Equal(a.Protocols, b.Protocols) &&
		slices.Equal(a.States, b.States) &&
		slices.Equal(a.Categories, b.Categories) &&
		slices.Equal(a.Tags, b.Tags)
}

func relocateActionEqual(a, b automation.RelocateActionConfig) bool {
	return boolPtrEqual(a.AutoResume, b.AutoResume) &&
		boolPtrEqual(a.Resume, b.Resume) &&
		a.DryRun == b.DryRun
}

func relocateLocatorEqual(a, b *automation.RelocateLocatorConfig) bool {
	return a.Type == b.Type &&
		a.FromPrefix == b.FromPrefix &&
		a.ToPrefix == b.ToPrefix &&
		a.MatchRegex == b.MatchRegex &&
		a.Replace == b.Replace &&
		slices.Equal(a.Dirs, b.Dirs) &&
		a.Scope == b.Scope &&
		a.Method == b.Method &&
		a.URL == b.URL &&
		maps.Equal(a.Query, b.Query) &&
		maps.Equal(a.QueryEnv, b.QueryEnv) &&
		maps.Equal(a.Headers, b.Headers) &&
		maps.Equal(a.HeaderEnv, b.HeaderEnv) &&
		relocateAnyEqual(a.BodyJSON, b.BodyJSON) &&
		durationPtrEqual(a.Timeout, b.Timeout) &&
		a.MaxResponseBytes == b.MaxResponseBytes &&
		a.MaxRequestsPerPass == b.MaxRequestsPerPass &&
		a.AllowRedirects == b.AllowRedirects &&
		a.Path == b.Path &&
		a.Format == b.Format &&
		a.MaxBytes == b.MaxBytes &&
		a.MaxLines == b.MaxLines &&
		relocateExtractSpecEqual(a.ExtractSpec, b.ExtractSpec) &&
		slices.Equal(a.PathMaps, b.PathMaps) &&
		slices.Equal(a.AllowedRoots, b.AllowedRoots) &&
		boolPtrEqual(a.StripFileSuffixes, b.StripFileSuffixes) &&
		slices.Equal(a.Roots, b.Roots) &&
		intPtrEqual(a.MaxDepth, b.MaxDepth) &&
		slices.Equal(a.IgnoreDirs, b.IgnoreDirs)
}

func relocateExtractSpecEqual(a, b *automation.RelocateJSONExtractSpec) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.OKPath == b.OKPath &&
		relocateAnyEqual(a.OKEquals, b.OKEquals) &&
		a.ItemsPath == b.ItemsPath &&
		slices.Equal(a.SkipIfNonEmpty, b.SkipIfNonEmpty) &&
		relocateAnyMapEqual(a.RequireEquals, b.RequireEquals) &&
		a.IgnoreCase == b.IgnoreCase &&
		slices.Equal(a.Extract, b.Extract)
}

func relocateAnyMapEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !relocateAnyEqual(va, vb) {
			return false
		}
	}
	return true
}

func relocateAnyEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	if fa, aok := relocateNumericFloat64(a); aok {
		fb, bok := relocateNumericFloat64(b)
		return bok && fa == fb
	}
	switch xa := a.(type) {
	case string:
		xb, ok := b.(string)
		return ok && xa == xb
	case bool:
		xb, ok := b.(bool)
		return ok && xa == xb
	case []any:
		xb, ok := b.([]any)
		if !ok || len(xa) != len(xb) {
			return false
		}
		for i := range xa {
			if !relocateAnyEqual(xa[i], xb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		xb, ok := b.(map[string]any)
		return ok && relocateAnyMapEqual(xa, xb)
	default:
		return false
	}
}

func relocateNumericFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	default:
		return 0, false
	}
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func durationPtrEqual(a, b *algebraic.Duration) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Std() == b.Std()
}

func validateRelocateConfig(r *RelocateConfig) error {
	if err := validateRelocateScalars(r); err != nil {
		return err
	}
	if len(r.Rules) > automation.MaxRelocateRules {
		return fmt.Errorf("%w: automation.relocate.rules exceeds maximum of %d entries", ErrInvalidConfig, automation.MaxRelocateRules)
	}
	if len(r.Rules) == 0 {
		return nil
	}
	flavor := detectRelocateRulesFlavor(r.Rules)
	seenIDs := make(map[string]struct{}, len(r.Rules))
	for i := range r.Rules {
		rule := r.Rules[i]
		if _, dup := seenIDs[rule.ID]; dup && rule.ID != "" {
			return fmt.Errorf("%w: automation.relocate.rules[%d].id %q duplicates an earlier relocate rule", ErrInvalidConfig, i, redact.Text(rule.ID))
		}
		if rule.ID != "" {
			seenIDs[rule.ID] = struct{}{}
		}
		if _, err := automation.CompileRelocateRule(rule, flavor, nil); err != nil {
			return fmt.Errorf("%w: automation.relocate.rules[%d]: %w", ErrInvalidConfig, i, err)
		}
	}
	return nil
}

func validateRelocateScalars(r *RelocateConfig) error {
	if d := r.PollInterval.Std(); d < MinAutomationRelocatePollInterval || d > MaxAutomationRelocatePollInterval {
		return fmt.Errorf("%w: automation.relocate.poll_interval %s out of range [%s, %s]",
			ErrInvalidConfig, r.PollInterval, MinAutomationRelocatePollInterval, MaxAutomationRelocatePollInterval)
	}
	if d := r.EventDebounce.Std(); d < 0 || d > MaxAutomationRelocateEventDebounce {
		return fmt.Errorf("%w: automation.relocate.event_debounce %s out of range [0s, %s]",
			ErrInvalidConfig, r.EventDebounce, MaxAutomationRelocateEventDebounce)
	}
	if d := r.SettleDelay.Std(); d < 0 || d > MaxAutomationRelocateSettleDelay {
		return fmt.Errorf("%w: automation.relocate.settle_delay %s out of range [0s, %s]",
			ErrInvalidConfig, r.SettleDelay, MaxAutomationRelocateSettleDelay)
	}
	if d := r.HTTPTimeout.Std(); d < MinAutomationRelocateHTTPTimeout || d > MaxAutomationRelocateHTTPTimeout {
		return fmt.Errorf("%w: automation.relocate.http_timeout %s out of range [%s, %s]",
			ErrInvalidConfig, r.HTTPTimeout, MinAutomationRelocateHTTPTimeout, MaxAutomationRelocateHTTPTimeout)
	}
	if maxBytes := r.MaxResponseBytes.Bytes(); maxBytes <= 0 || maxBytes > MaxAutomationRelocateResponseBytes {
		return fmt.Errorf("%w: automation.relocate.max_response_bytes %d out of range (0, %d]",
			ErrInvalidConfig, maxBytes, MaxAutomationRelocateResponseBytes)
	}
	if r.HistoryRetentionDays < MinAutomationRelocateHistoryRetentionDays || r.HistoryRetentionDays > MaxAutomationRelocateHistoryRetentionDays {
		return fmt.Errorf("%w: automation.relocate.history_retention_days %d out of range [%d, %d]",
			ErrInvalidConfig, r.HistoryRetentionDays, MinAutomationRelocateHistoryRetentionDays, MaxAutomationRelocateHistoryRetentionDays)
	}
	return nil
}

// detectRelocateRulesFlavor infers a single consistent pathalg.LocalPathFlavor across all configured rules.
// If any local path uses a Windows drive prefix (e.g. C:\ or C:/), Windows flavor is selected so
// mixed POSIX/Windows paths inside a rule set still fail closed in CompileRelocateRule.
func detectRelocateRulesFlavor(rules []automation.RelocateRuleConfig) pathalg.LocalPathFlavor {
	for i := range rules {
		if relocateRuleUsesWindowsPaths(&rules[i]) {
			return pathalg.LocalPathFlavorWindows
		}
	}
	return pathalg.LocalPathFlavorPOSIX
}

func relocateRuleUsesWindowsPaths(rule *automation.RelocateRuleConfig) bool {
	if slices.ContainsFunc(rule.Match.SourcePrefixes, isWindowsDriveAbsPath) {
		return true
	}
	for i := range rule.Locators {
		if relocateLocatorUsesWindowsPaths(&rule.Locators[i]) {
			return true
		}
	}
	return false
}

func relocateLocatorUsesWindowsPaths(loc *automation.RelocateLocatorConfig) bool {
	if isWindowsDriveAbsPath(loc.FromPrefix) || isWindowsDriveAbsPath(loc.ToPrefix) || isWindowsDriveAbsPath(loc.Path) {
		return true
	}
	if slices.ContainsFunc(loc.Dirs, isWindowsDriveAbsPath) ||
		slices.ContainsFunc(loc.AllowedRoots, isWindowsDriveAbsPath) ||
		slices.ContainsFunc(loc.Roots, isWindowsDriveAbsPath) {
		return true
	}
	for _, m := range loc.PathMaps {
		if isWindowsDriveAbsPath(m.To) {
			return true
		}
	}
	return false
}

func isWindowsDriveAbsPath(p string) bool {
	return len(p) >= 3 &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' &&
		(p[2] == '/' || p[2] == '\\')
}

func populateYAMLRelocate(b *yamlSparseBuilder, r *YAMLRelocateConfig) {
	addYAMLPtr(b, "automation.relocate.enabled", r.Enabled)
	addYAMLPtr(b, "automation.relocate.poll_interval", r.PollInterval)
	addYAMLPtr(b, "automation.relocate.event_debounce", r.EventDebounce)
	addYAMLPtr(b, "automation.relocate.settle_delay", r.SettleDelay)
	addYAMLPtr(b, "automation.relocate.http_timeout", r.HTTPTimeout)
	b.addStr("automation.relocate.max_response_bytes", r.MaxResponseBytes)
	addYAMLPtr(b, "automation.relocate.history_retention_days", r.HistoryRetentionDays)
	addYAMLSlice(b, "automation.relocate.rules", r.Rules)
}

func applyAutomationRelocateKey(dst *RelocateConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "automation.relocate.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "automation.relocate.poll_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.PollInterval)
	case "automation.relocate.event_debounce":
		return decodeSparseJSON(raw, spec.Key, false, &dst.EventDebounce)
	case "automation.relocate.settle_delay":
		return decodeSparseJSON(raw, spec.Key, false, &dst.SettleDelay)
	case "automation.relocate.http_timeout":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HTTPTimeout)
	case "automation.relocate.max_response_bytes":
		return decodeAutomationByteSize(raw, spec.Key, &dst.MaxResponseBytes)
	case "automation.relocate.history_retention_days":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HistoryRetentionDays)
	case "automation.relocate.rules":
		return applyAutomationRelocateRulesKey(dst, raw)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyAutomationRelocateRulesKey(dst *RelocateConfig, raw jsontext.Value) error {
	var rawRules []automation.RelocateRuleConfig
	if err := decodeSparseJSON(raw, "automation.relocate.rules", true, &rawRules); err != nil {
		return err
	}
	if len(rawRules) == 0 {
		dst.Rules = nil
		return nil
	}
	dst.Rules = rawRules
	return nil
}

func parseAutomationRelocateEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if err := parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationRelocateEnabled, "automation.relocate.enabled"},
	}, func(v string) (any, error) { return strconv.ParseBool(v) }); err != nil {
		return err
	}
	if err := parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationRelocatePollInterval, "automation.relocate.poll_interval"},
		{EnvAutomationRelocateEventDebounce, "automation.relocate.event_debounce"},
		{EnvAutomationRelocateSettleDelay, "automation.relocate.settle_delay"},
		{EnvAutomationRelocateHTTPTimeout, "automation.relocate.http_timeout"},
	}, func(v string) (any, error) {
		d, err := algebraic.ParseDuration(v)
		if err != nil {
			return nil, err
		}
		return d.String(), nil
	}); err != nil {
		return err
	}
	if err := parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationRelocateMaxResponseBytes, "automation.relocate.max_response_bytes"},
	}, func(v string) (any, error) {
		if _, err := option.ParseByteSize(v); err != nil {
			return nil, err
		}
		return v, nil
	}); err != nil {
		return err
	}
	return parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationRelocateHistoryRetentionDays, "automation.relocate.history_retention_days"},
	}, func(v string) (any, error) { return strconv.Atoi(v) })
}

func resolveRedactedRelocateRules(current []automation.RelocateRuleConfig, raw jsontext.Value, out *SparseLayer) error {
	var rules []automation.RelocateRuleConfig
	if err := decodeSparseJSON(raw, "automation.relocate.rules", true, &rules); err != nil {
		return err
	}
	patchIDCounts := make(map[string]int, len(rules))
	for i := range rules {
		if rules[i].ID != "" {
			patchIDCounts[rules[i].ID]++
		}
	}
	modified := false
	for i := range rules {
		if !relocateRuleNeedsRedactionResolve(&rules[i]) {
			continue
		}
		matched, err := matchSingleRelocateRuleByID(current, patchIDCounts, i, rules[i].ID)
		if err != nil {
			return err
		}
		if err := restoreRelocateRuleHeaders(&matched, i, &rules[i]); err != nil {
			return err
		}
		modified = true
	}
	if !modified {
		return nil
	}
	return setSparseJSON(out, "automation.relocate.rules", rules)
}

func relocateRuleNeedsRedactionResolve(rule *automation.RelocateRuleConfig) bool {
	for i := range rule.Locators {
		if relocateLocatorNeedsRedactionResolve(&rule.Locators[i]) {
			return true
		}
	}
	return false
}

func relocateLocatorNeedsRedactionResolve(loc *automation.RelocateLocatorConfig) bool {
	for k, v := range loc.Headers {
		if redact.IsSensitiveHeader(k) && v == redact.Placeholder {
			return true
		}
	}
	return false
}

func matchSingleRelocateRuleByID(
	current []automation.RelocateRuleConfig,
	patchIDCounts map[string]int,
	idx int,
	id string,
) (automation.RelocateRuleConfig, error) {
	if strings.TrimSpace(id) == "" {
		return automation.RelocateRuleConfig{}, fmt.Errorf("%w: automation.relocate.rules[%d].id is empty", ErrInvalidConfig, idx)
	}
	if patchIDCounts[id] > 1 {
		return automation.RelocateRuleConfig{}, fmt.Errorf("%w: automation.relocate.rules[%d] (%q) appears multiple times; re-enter credentials",
			ErrInvalidConfig, idx, redact.Text(id))
	}
	var matched automation.RelocateRuleConfig
	count := 0
	for i := range current {
		if current[i].ID == id {
			matched = current[i]
			count++
		}
	}
	if count == 0 {
		return automation.RelocateRuleConfig{}, fmt.Errorf("%w: automation.relocate.rules[%d] (%q) does not match any active relocate rule",
			ErrInvalidConfig, idx, redact.Text(id))
	}
	if count > 1 {
		return automation.RelocateRuleConfig{}, fmt.Errorf("%w: automation.relocate.rules[%d] (%q) matches multiple active relocate rules; re-enter credentials",
			ErrInvalidConfig, idx, redact.Text(id))
	}
	return matched, nil
}

func restoreRelocateRuleHeaders(curRule *automation.RelocateRuleConfig, ruleIdx int, patchRule *automation.RelocateRuleConfig) error {
	for locIdx := range patchRule.Locators {
		loc := &patchRule.Locators[locIdx]
		if !relocateLocatorNeedsRedactionResolve(loc) {
			continue
		}
		if loc.Type != automation.RelocateLocatorHTTPJSON {
			return fmt.Errorf("%w: automation.relocate.rules[%d].locators[%d] contains redacted header on non-http_json locator",
				ErrInvalidConfig, ruleIdx, locIdx)
		}
		if locIdx >= len(curRule.Locators) || curRule.Locators[locIdx].Type != automation.RelocateLocatorHTTPJSON {
			return fmt.Errorf("%w: automation.relocate.rules[%d].locators[%d] does not match active http_json locator; re-enter credentials",
				ErrInvalidConfig, ruleIdx, locIdx)
		}
		if strings.TrimSpace(loc.URL) != strings.TrimSpace(curRule.Locators[locIdx].URL) {
			return fmt.Errorf("%w: automation.relocate.rules[%d].locators[%d] URL changed while keeping redacted header; re-enter credentials",
				ErrInvalidConfig, ruleIdx, locIdx)
		}
		if err := restoreRelocateLocatorHeaders(curRule.Locators[locIdx].Headers, ruleIdx, locIdx, loc.Headers); err != nil {
			return err
		}
	}
	return nil
}

func restoreRelocateLocatorHeaders(curHeaders map[string]string, ruleIdx, locIdx int, patchHeaders map[string]string) error {
	patchCounts := make(map[string]int, len(patchHeaders))
	for k := range patchHeaders {
		patchCounts[strings.ToLower(strings.TrimSpace(k))]++
	}
	for _, key := range slices.Sorted(maps.Keys(patchHeaders)) {
		if !redact.IsSensitiveHeader(key) || patchHeaders[key] != redact.Placeholder {
			continue
		}
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey == "" {
			return fmt.Errorf("%w: automation.relocate.rules[%d].locators[%d].headers contains empty header name",
				ErrInvalidConfig, ruleIdx, locIdx)
		}
		if patchCounts[strings.ToLower(trimmedKey)] > 1 {
			return fmt.Errorf("%w: automation.relocate.rules[%d].locators[%d].headers[%q] appears multiple times; re-enter value",
				ErrInvalidConfig, ruleIdx, locIdx, redact.Text(trimmedKey))
		}
		var matchedVal string
		count := 0
		for _, ck := range slices.Sorted(maps.Keys(curHeaders)) {
			if strings.EqualFold(strings.TrimSpace(ck), trimmedKey) {
				matchedVal = curHeaders[ck]
				count++
			}
		}
		if count == 0 || matchedVal == "" {
			return fmt.Errorf("%w: automation.relocate.rules[%d].locators[%d].headers[%q] contains redacted placeholder with no matching active header",
				ErrInvalidConfig, ruleIdx, locIdx, redact.Text(trimmedKey))
		}
		if count > 1 {
			return fmt.Errorf("%w: automation.relocate.rules[%d].locators[%d].headers[%q] matches multiple active headers; re-enter value",
				ErrInvalidConfig, ruleIdx, locIdx, redact.Text(trimmedKey))
		}
		patchHeaders[key] = matchedVal
	}
	return nil
}
