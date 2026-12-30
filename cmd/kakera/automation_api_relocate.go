package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/automation"
)

func (a *apiAutomationStoreAdapter) GetRelocateStatus(ctx context.Context) (api.RelocateStatusDTO, error) {
	if !a.IsValid() {
		return api.RelocateStatusDTO{}, api.ErrHandlerClosed
	}
	snap, globalEnabled, relocateEnabled, metrics, err := a.holder.RelocateStatus(ctx)
	if err != nil {
		return api.RelocateStatusDTO{}, mapAutomationAPIError(err)
	}
	rules := make([]api.RelocateRuleStatusDTO, len(snap.Rules))
	for i, r := range snap.Rules {
		rules[i] = api.RelocateRuleStatusDTO{
			ID:             r.ID,
			Enabled:        r.Enabled,
			SourceCheck:    enumStringOrEmpty(r.SourceCheck.IsValid(), r.SourceCheck.String()),
			VerifyMode:     enumStringOrEmpty(r.VerifyMode.IsValid(), r.VerifyMode.String()),
			DryRun:         r.DryRun,
			LocatorCount:   r.LocatorCount,
			LastRunAt:      formatAPITimestamp(r.LastRunAt),
			LastError:      r.LastError,
			RelocatedTotal: r.RelocatedTotal,
			AmbiguousTotal: r.AmbiguousTotal,
			SettlingTotal:  r.SettlingTotal,
			ErrorsTotal:    r.ErrorsTotal,
		}
	}
	return api.RelocateStatusDTO{
		Enabled:              globalEnabled,
		RelocateEnabled:      relocateEnabled,
		Running:              snap.Running,
		PollInterval:         snap.PollInterval.String(),
		EventDebounce:        snap.EventDebounce.String(),
		SettleDelay:          snap.SettleDelay.String(),
		HTTPTimeout:          snap.HTTPTimeout.String(),
		MaxResponseBytes:     snap.MaxResponseBytes,
		HistoryRetentionDays: snap.HistoryRetentionDays,
		RulesActive:          metrics.RulesActive,
		RunsTotal:            metrics.RunsTotal,
		RelocatedTotal:       metrics.RelocatedTotal,
		AmbiguousTotal:       metrics.AmbiguousTotal,
		SettlingTotal:        metrics.SettlingTotal,
		ErrorsTotal:          metrics.ErrorsTotal,
		LastRunAt:            formatAPITimestamp(snap.LastRunAt),
		Rules:                rules,
	}, nil
}

func (a *apiAutomationStoreAdapter) ReconcileRelocate(
	ctx context.Context,
	req api.RelocateReconcileRequest,
) (api.RelocateReconcileResultDTO, error) {
	if !a.IsValid() {
		return api.RelocateReconcileResultDTO{}, api.ErrHandlerClosed
	}
	tid, err := parseOptionalRelocateTaskID(req.TaskID)
	if err != nil {
		return api.RelocateReconcileResultDTO{}, err
	}
	res, err := a.holder.ReconcileRelocate(ctx, automation.RelocateReconcileRequest{
		RuleID: req.RuleID,
		TaskID: tid,
		DryRun: req.DryRun,
		Hints:  slices.Clone(req.Hints),
	})
	if err != nil {
		return api.RelocateReconcileResultDTO{}, mapAutomationAPIError(err)
	}
	items := make([]api.RelocateReconcileItemDTO, len(res.Items))
	for i, it := range res.Items {
		items[i] = api.RelocateReconcileItemDTO{
			RuleID:       it.RuleID,
			TaskID:       formatOptionalTaskID(it.TaskID),
			TaskName:     it.TaskName,
			FromDir:      it.FromDir,
			ToDir:        it.ToDir,
			LocatorKind:  enumStringOrEmpty(it.LocatorKind.IsValid(), it.LocatorKind.String()),
			LocatorIndex: it.LocatorIndex,
			VerifyMode:   enumStringOrEmpty(it.VerifyMode.IsValid(), it.VerifyMode.String()),
			Action:       enumStringOrEmpty(it.Action.IsValid(), it.Action.String()),
			Detail:       it.Detail,
		}
	}
	return api.RelocateReconcileResultDTO{
		StartedAt:  formatAPITimestamp(res.StartedAt),
		FinishedAt: formatAPITimestamp(res.FinishedAt),
		Evaluated:  res.Evaluated,
		Relocated:  res.Relocated,
		DryRun:     res.DryRun,
		Ambiguous:  res.Ambiguous,
		Settling:   res.Settling,
		Errors:     res.Errors,
		Items:      items,
	}, nil
}

func (a *apiAutomationStoreAdapter) TestRelocateRule(
	ctx context.Context,
	req api.RelocateTestRequest,
) (api.RelocateTestResultDTO, error) {
	if !a.IsValid() {
		return api.RelocateTestResultDTO{}, api.ErrHandlerClosed
	}
	tid, err := parseOptionalRelocateTaskID(req.TaskID)
	if err != nil {
		return api.RelocateTestResultDTO{}, err
	}
	sampleBytes, err := api.DecodeRelocateSampleResponse(req.SampleResponse)
	if err != nil {
		return api.RelocateTestResultDTO{}, err
	}
	var draft *automation.RelocateRuleConfig
	if req.Rule != nil {
		converted, convErr := relocateRuleFromDTO(req.Rule)
		if convErr != nil {
			return api.RelocateTestResultDTO{}, convErr
		}
		if len(sampleBytes) == 0 {
			if err := rejectRedactedLiveDraftHeaders(&converted); err != nil {
				return api.RelocateTestResultDTO{}, err
			}
		}
		draft = &converted
	}
	res, err := a.holder.TestRelocateRule(ctx, automation.RelocateTestRequest{
		RuleID:         req.RuleID,
		Rule:           draft,
		TaskID:         tid,
		SampleResponse: sampleBytes,
		Hints:          slices.Clone(req.Hints),
	})
	if err != nil {
		return api.RelocateTestResultDTO{}, mapAutomationAPIError(err)
	}
	return relocateTestResultToDTO(res), nil
}

func (a *apiAutomationStoreAdapter) ListRelocateHistory(
	ctx context.Context,
	query api.RelocateHistoryQuery,
) (api.RelocateHistoryPageDTO, error) {
	if !a.IsValid() {
		return api.RelocateHistoryPageDTO{}, api.ErrHandlerClosed
	}
	tid, err := parseOptionalRelocateTaskID(query.TaskID)
	if err != nil {
		return api.RelocateHistoryPageDTO{}, err
	}
	var action automation.RelocateActionKind
	if query.Action != "" {
		parsed, parseErr := automation.ParseRelocateActionKind(query.Action)
		if parseErr != nil {
			return api.RelocateHistoryPageDTO{}, mapAutomationAPIError(parseErr)
		}
		action = parsed
	}
	page, err := a.holder.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{
		RuleID: query.RuleID,
		TaskID: tid,
		Action: action,
		Limit:  query.Limit,
		Offset: query.Offset,
	})
	if err != nil {
		return api.RelocateHistoryPageDTO{}, mapAutomationAPIError(err)
	}
	items := make([]api.RelocateHistoryItemDTO, len(page.Items))
	for i, rec := range page.Items {
		items[i] = api.RelocateHistoryItemDTO{
			ID:           rec.ID,
			RuleID:       rec.RuleID,
			TaskID:       formatOptionalTaskID(rec.TaskID),
			TaskName:     rec.TaskName,
			Protocol:     enumStringOrEmpty(rec.Protocol.IsValid(), rec.Protocol.String()),
			FromDir:      rec.FromDir,
			ToDir:        rec.ToDir,
			LocatorKind:  enumStringOrEmpty(rec.LocatorKind.IsValid(), rec.LocatorKind.String()),
			LocatorIndex: rec.LocatorIndex,
			VerifyMode:   enumStringOrEmpty(rec.VerifyMode.IsValid(), rec.VerifyMode.String()),
			Action:       enumStringOrEmpty(rec.Action.IsValid(), rec.Action.String()),
			Detail:       rec.Detail,
			ProcessedAt:  formatAPITimestamp(rec.ProcessedAt),
		}
	}
	return api.RelocateHistoryPageDTO{
		Total:  page.Total,
		Limit:  query.Limit,
		Offset: query.Offset,
		Items:  items,
	}, nil
}

func parseOptionalRelocateTaskID(raw string) (task.TaskID, error) {
	if raw == "" {
		return 0, nil
	}
	id, err := task.ParseTaskID(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid task_id: %w", api.ErrBadRequest, err)
	}
	return id, nil
}

func formatOptionalTaskID(id task.TaskID) string {
	if !id.IsValid() {
		return ""
	}
	return id.String()
}

func relocateTestResultToDTO(res automation.RelocateTestResult) api.RelocateTestResultDTO {
	preflight := make([]api.RelocateTestPreflightWarningDTO, len(res.PreflightWarnings))
	for i, w := range res.PreflightWarnings {
		preflight[i] = api.RelocateTestPreflightWarningDTO{
			Code:         w.Code,
			LocatorIndex: w.LocatorIndex,
			Detail:       w.Detail,
		}
	}
	tasks := make([]api.RelocateTestTaskTraceDTO, len(res.Tasks))
	for i, tr := range res.Tasks {
		locs := make([]api.RelocateTestLocatorTraceDTO, len(tr.Locators))
		for j, loc := range tr.Locators {
			cands := make([]api.RelocateTestCandidateTraceDTO, len(loc.Candidates))
			for k, c := range loc.Candidates {
				cands[k] = api.RelocateTestCandidateTraceDTO{Dir: c.Dir, Verified: c.Verified, Detail: c.Detail}
			}
			locs[j] = api.RelocateTestLocatorTraceDTO{
				LocatorIndex: loc.LocatorIndex,
				Kind:         enumStringOrEmpty(loc.Kind.IsValid(), loc.Kind.String()),
				Extracted:    nonNilConfigStrings(loc.Extracted),
				Mapped:       nonNilConfigStrings(loc.Mapped),
				Candidates:   cands,
				Warnings:     nonNilConfigStrings(loc.Warnings),
				Error:        loc.Error,
			}
		}
		tasks[i] = api.RelocateTestTaskTraceDTO{
			TaskID:       formatOptionalTaskID(tr.TaskID),
			TaskName:     tr.TaskName,
			FromDir:      tr.FromDir,
			Matched:      tr.Matched,
			MatchReason:  tr.MatchReason,
			SourceReady:  tr.SourceReady,
			SourceCheck:  tr.SourceCheck,
			MissingFiles: nonNilConfigStrings(tr.MissingFiles),
			Locators:     locs,
			Decision:     tr.Decision,
			Action:       enumStringOrEmpty(tr.Action.IsValid(), tr.Action.String()),
			VerifyMode:   enumStringOrEmpty(tr.VerifyMode.IsValid(), tr.VerifyMode.String()),
			SelectedDir:  tr.SelectedDir,
			Detail:       tr.Detail,
		}
	}
	return api.RelocateTestResultDTO{
		RuleID:            res.RuleID,
		PreflightWarnings: preflight,
		Tasks:             tasks,
	}
}

func relocateRuleFromDTO(dto *api.RelocateRuleConfigDTO) (automation.RelocateRuleConfig, error) {
	if dto == nil {
		return automation.RelocateRuleConfig{}, fmt.Errorf("%w: nil rule", api.ErrBadRequest)
	}
	matchCfg, err := relocateMatchFromDTO(&dto.Match)
	if err != nil {
		return automation.RelocateRuleConfig{}, err
	}
	var srcCheck automation.RelocateSourceCheck
	if dto.SourceCheck != "" {
		if srcCheck, err = automation.ParseRelocateSourceCheck(dto.SourceCheck); err != nil {
			return automation.RelocateRuleConfig{}, mapAutomationAPIError(err)
		}
	}
	var verifyMode automation.RelocateVerifyMode
	if dto.VerifyMode != "" {
		if verifyMode, err = automation.ParseRelocateVerifyMode(dto.VerifyMode); err != nil {
			return automation.RelocateRuleConfig{}, mapAutomationAPIError(err)
		}
	}
	var settleDelay *algebraic.Duration
	if dto.SettleDelay != "" {
		d, dErr := algebraic.ParseDuration(dto.SettleDelay)
		if dErr != nil {
			return automation.RelocateRuleConfig{}, fmt.Errorf("%w: invalid settle_delay: %w", api.ErrBadRequest, dErr)
		}
		settleDelay = &d
	}
	locs := make([]automation.RelocateLocatorConfig, len(dto.Locators))
	for i := range dto.Locators {
		loc, locErr := relocateLocatorFromDTO(&dto.Locators[i])
		if locErr != nil {
			return automation.RelocateRuleConfig{}, locErr
		}
		locs[i] = loc
	}
	return automation.RelocateRuleConfig{
		ID:          dto.ID,
		Enabled:     dto.Enabled,
		Match:       matchCfg,
		SourceCheck: srcCheck,
		VerifyMode:  verifyMode,
		SettleDelay: settleDelay,
		Locators:    locs,
		Action: automation.RelocateActionConfig{
			AutoResume: dto.Action.AutoResume,
			Resume:     dto.Action.Resume,
			DryRun:     dto.Action.DryRun,
		},
	}, nil
}

func relocateMatchFromDTO(dto *api.RelocateMatchConfigDTO) (automation.RelocateMatchConfig, error) {
	var protos []task.Protocol
	if len(dto.Protocols) > 0 {
		protos = make([]task.Protocol, len(dto.Protocols))
		for i, raw := range dto.Protocols {
			p, err := task.ParseProtocol(raw)
			if err != nil {
				return automation.RelocateMatchConfig{}, fmt.Errorf("%w: invalid protocol: %w", api.ErrBadRequest, err)
			}
			protos[i] = p
		}
	}
	var states []automation.RelocateMatchState
	if len(dto.States) > 0 {
		states = make([]automation.RelocateMatchState, len(dto.States))
		for i, raw := range dto.States {
			st, err := automation.ParseRelocateMatchState(raw)
			if err != nil {
				return automation.RelocateMatchConfig{}, mapAutomationAPIError(err)
			}
			states[i] = st
		}
	}
	return automation.RelocateMatchConfig{
		SourcePrefixes: slices.Clone(dto.SourcePrefixes),
		Protocols:      protos,
		States:         states,
		Categories:     slices.Clone(dto.Categories),
		Tags:           slices.Clone(dto.Tags),
	}, nil
}

func relocateLocatorFromDTO(dto *api.RelocateLocatorConfigDTO) (automation.RelocateLocatorConfig, error) {
	kind, err := automation.ParseRelocateLocatorKind(dto.Type)
	if err != nil {
		return automation.RelocateLocatorConfig{}, mapAutomationAPIError(err)
	}
	var scope automation.RelocateHTTPScope
	if dto.Scope != "" {
		if scope, err = automation.ParseRelocateHTTPScope(dto.Scope); err != nil {
			return automation.RelocateLocatorConfig{}, mapAutomationAPIError(err)
		}
	}
	var timeout *algebraic.Duration
	if dto.Timeout != "" {
		d, dErr := algebraic.ParseDuration(dto.Timeout)
		if dErr != nil {
			return automation.RelocateLocatorConfig{}, fmt.Errorf("%w: invalid locator timeout: %w", api.ErrBadRequest, dErr)
		}
		timeout = &d
	}
	var format automation.RelocateFileFormat
	if dto.Format != "" {
		if format, err = automation.ParseRelocateFileFormat(dto.Format); err != nil {
			return automation.RelocateLocatorConfig{}, mapAutomationAPIError(err)
		}
	}
	var pathMaps []automation.RelocatePathMap
	if len(dto.PathMaps) > 0 {
		pathMaps = make([]automation.RelocatePathMap, len(dto.PathMaps))
		for i, m := range dto.PathMaps {
			pathMaps[i] = automation.RelocatePathMap{From: m.From, To: m.To}
		}
	}
	return automation.RelocateLocatorConfig{
		Type:               kind,
		FromPrefix:         dto.FromPrefix,
		ToPrefix:           dto.ToPrefix,
		MatchRegex:         dto.MatchRegex,
		Replace:            dto.Replace,
		Dirs:               slices.Clone(dto.Dirs),
		Scope:              scope,
		Method:             dto.Method,
		URL:                dto.URL,
		Query:              maps.Clone(dto.Query),
		QueryEnv:           maps.Clone(dto.QueryEnv),
		Headers:            maps.Clone(dto.Headers),
		HeaderEnv:          maps.Clone(dto.HeaderEnv),
		BodyJSON:           dto.BodyJSON,
		Timeout:            timeout,
		MaxResponseBytes:   dto.MaxResponseBytes,
		MaxRequestsPerPass: dto.MaxRequestsPerPass,
		AllowRedirects:     dto.AllowRedirects,
		Path:               dto.Path,
		Format:             format,
		MaxBytes:           dto.MaxBytes,
		MaxLines:           dto.MaxLines,
		ExtractSpec:        relocateExtractSpecFromDTO(dto.ExtractSpec),
		PathMaps:           pathMaps,
		AllowedRoots:       slices.Clone(dto.AllowedRoots),
		StripFileSuffixes:  dto.StripFileSuffixes,
		Roots:              slices.Clone(dto.Roots),
		MaxDepth:           dto.MaxDepth,
		IgnoreDirs:         slices.Clone(dto.IgnoreDirs),
	}, nil
}

func relocateExtractSpecFromDTO(dto *api.RelocateJSONExtractSpecDTO) *automation.RelocateJSONExtractSpec {
	if dto == nil {
		return nil
	}
	entries := make([]automation.RelocateJSONExtractEntry, len(dto.Extract))
	for i, e := range dto.Extract {
		entries[i] = automation.RelocateJSONExtractEntry{
			Path:            e.Path,
			Regex:           e.Regex,
			Template:        e.Template,
			SubpathTemplate: e.SubpathTemplate,
			EmitBaseAlso:    e.EmitBaseAlso,
		}
	}
	return &automation.RelocateJSONExtractSpec{
		OKPath:         dto.OKPath,
		OKEquals:       dto.OKEquals,
		ItemsPath:      dto.ItemsPath,
		SkipIfNonEmpty: slices.Clone(dto.SkipIfNonEmpty),
		RequireEquals:  maps.Clone(dto.RequireEquals),
		IgnoreCase:     dto.IgnoreCase,
		Extract:        entries,
	}
}

func rejectRedactedLiveDraftHeaders(rule *automation.RelocateRuleConfig) error {
	if rule == nil {
		return nil
	}
	for i := range rule.Locators {
		loc := &rule.Locators[i]
		if loc.Type != automation.RelocateLocatorHTTPJSON {
			continue
		}
		for _, k := range slices.Sorted(maps.Keys(loc.Headers)) {
			if redact.IsSensitiveHeader(k) && strings.TrimSpace(loc.Headers[k]) == redact.Placeholder {
				return fmt.Errorf(
					"%w: rule.locators[%d].headers[%q] contains redacted placeholder; "+
						"test saved credentials via rule_id, provide an explicit header value, use header_env, or supply sample_response for offline testing",
					api.ErrBadRequest, i, redact.Text(k),
				)
			}
		}
	}
	return nil
}
