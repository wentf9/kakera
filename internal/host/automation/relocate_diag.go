package automation

import (
	"context"
	"errors"
	"fmt"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type diagTaskEntry struct {
	idx  int
	task *task.Task
}

type diagErrNote struct {
	hasErr bool
	detail string
}

// TestRule executes a strictly read-only diagnostic evaluation of either an active compiled rule
// (req.RuleID) or an inline draft rule (req.Rule) with optional offline SampleResponse and Hints.
// It never mutates tasks, relocate history, settle state, or controller counters.
func (c *RelocateController) TestRule(ctx context.Context, req RelocateTestRequest) (RelocateTestResult, error) {
	if ctx == nil {
		return RelocateTestResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return RelocateTestResult{}, err
	}
	if c == nil || !c.IsValid() {
		return RelocateTestResult{}, ErrControllerClosed
	}
	if req.TaskID != 0 && !req.TaskID.IsValid() {
		return RelocateTestResult{}, fmt.Errorf("%w: invalid task_id", ErrInvalidArgument)
	}
	if len(req.Hints) > MaxRelocateHintsPerRequest {
		return RelocateTestResult{}, fmt.Errorf("%w: hints count %d exceeds maximum %d", ErrInvalidArgument, len(req.Hints), MaxRelocateHintsPerRequest)
	}

	rule, err := c.resolveDiagRule(req)
	if err != nil {
		return RelocateTestResult{}, err
	}
	preflightWarnings, err := c.runDiagPreflight(ctx, rule, len(req.SampleResponse) > 0)
	if err != nil {
		return RelocateTestResult{}, err
	}
	tasks, err := c.fetchCandidateTasks(ctx, []*CompiledRelocateRule{rule}, req.TaskID)
	if err != nil {
		return RelocateTestResult{}, err
	}

	traces := make([]RelocateTestTaskTrace, len(tasks))
	ready, err := c.diagStage1And2(ctx, rule, tasks, req.TaskID != 0, traces)
	if err != nil {
		return RelocateTestResult{}, err
	}

	if len(ready) > 0 {
		if err := c.diagStage3(ctx, rule, req, ready, traces); err != nil {
			return RelocateTestResult{}, err
		}
	}
	return RelocateTestResult{
		RuleID:            rule.ID,
		PreflightWarnings: preflightWarnings,
		Tasks:             traces,
	}, nil
}

func (c *RelocateController) resolveDiagRule(req RelocateTestRequest) (*CompiledRelocateRule, error) {
	hasID := req.RuleID != ""
	hasDraft := req.Rule != nil
	if hasID == hasDraft {
		return nil, fmt.Errorf("%w: specify exactly one of rule_id or rule", ErrInvalidArgument)
	}
	if hasDraft {
		return CompileRelocateRule(*req.Rule, c.fs.LocalPathFlavor(), c.env)
	}
	rs, ok := c.ruleByID[req.RuleID]
	if !ok {
		return nil, fmt.Errorf("%w: relocate rule %q", ErrNotFound, redact.Text(req.RuleID))
	}
	return rs.compiled, nil
}

func (c *RelocateController) diagStage1And2(
	ctx context.Context,
	rule *CompiledRelocateRule,
	tasks []*task.Task,
	alreadyHydrated bool,
	traces []RelocateTestTaskTrace,
) ([]diagTaskEntry, error) {
	ready := make([]diagTaskEntry, 0, len(tasks))
	for i, t := range tasks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hydrated, ok, err := c.diagEvalTaskStage1And2(ctx, rule, t, alreadyHydrated, &traces[i])
		if err != nil {
			return nil, err
		}
		if ok {
			ready = append(ready, diagTaskEntry{idx: i, task: hydrated})
		}
	}
	return ready, nil
}

func (c *RelocateController) diagEvalTaskStage1And2(
	ctx context.Context,
	rule *CompiledRelocateRule,
	t *task.Task,
	alreadyHydrated bool,
	tr *RelocateTestTaskTrace,
) (*task.Task, bool, error) {
	tr.TaskID = t.ID
	tr.TaskName = redact.Text(t.Name)
	tr.FromDir = taskDirDisplay(t)
	tr.SourceCheck = rule.SourceCheck.String()

	matched, reason := matchRelocateRule(rule, t)
	if !matched {
		markDiagSkipped(tr, false, reason, reason)
		return nil, false, nil
	}
	if !alreadyHydrated && len(t.Files) == 0 {
		full, ok, err := c.diagHydrateTask(ctx, rule, t, reason, tr)
		if err != nil || !ok {
			return nil, false, err
		}
		t = full
	}

	tr.Matched = true
	tr.MatchReason = reason

	srcRes, srcErr := CheckRelocateSourceReady(ctx, c.fs, t, rule.SourceCheck)
	if srcErr != nil {
		if isContextAbort(ctx.Err(), srcErr) {
			return nil, false, srcErr
		}
		tr.SourceReady = false
		tr.Decision = RelocateTestDecisionError
		tr.Action = RelocateActionError
		tr.Detail = "source_check: " + redact.Error(srcErr)
		return nil, false, nil
	}
	tr.SourceReady = srcRes.Ready
	tr.MissingFiles = srcRes.MissingFiles
	if !srcRes.Ready {
		tr.Decision = RelocateTestDecisionSkipped
		tr.Detail = srcRes.Reason
		return nil, false, nil
	}
	return t, true, nil
}

func (c *RelocateController) diagHydrateTask(
	ctx context.Context,
	rule *CompiledRelocateRule,
	t *task.Task,
	matchReason string,
	tr *RelocateTestTaskTrace,
) (*task.Task, bool, error) {
	full, err := c.tasks.GetTask(ctx, t.ID)
	if err != nil {
		if isContextAbort(ctx.Err(), err) {
			return nil, false, err
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ports.ErrNotFound) {
			markDiagSkipped(tr, false, "task_not_found", "task_not_found")
			return nil, false, nil
		}
		tr.Matched = true
		tr.MatchReason = matchReason
		tr.Decision = RelocateTestDecisionError
		tr.Action = RelocateActionError
		tr.Detail = redact.Error(err)
		return nil, false, nil
	}
	if full == nil {
		markDiagSkipped(tr, false, "task_not_found", "task_not_found")
		return nil, false, nil
	}
	tr.TaskName = redact.Text(full.Name)
	tr.FromDir = taskDirDisplay(full)
	if matched, reason := matchRelocateRule(rule, full); !matched {
		markDiagSkipped(tr, false, reason, reason)
		return nil, false, nil
	}
	return full, true, nil
}

func markDiagSkipped(tr *RelocateTestTaskTrace, matched bool, matchReason, detail string) {
	tr.Matched = matched
	tr.MatchReason = matchReason
	tr.Decision = RelocateTestDecisionSkipped
	tr.Detail = detail
}

func (c *RelocateController) diagStage3(
	ctx context.Context,
	rule *CompiledRelocateRule,
	req RelocateTestRequest,
	ready []diagTaskEntry,
	traces []RelocateTestTaskTrace,
) error {
	cache := NewRelocateLocatorPassCache(RelocatePassOptions{
		DefaultHTTPTimeout:      c.httpTimeout,
		DefaultMaxResponseBytes: c.maxResponseBytes,
		SampleResponse:          req.SampleResponse,
		HasSampleResponse:       len(req.SampleResponse) > 0,
	})
	errNotes := make([]diagErrNote, len(traces))
	pending := ready

	if len(req.Hints) > 0 {
		var err error
		pending, err = c.diagEvalHints(ctx, rule, req.Hints, pending, traces, errNotes)
		if err != nil {
			return err
		}
	}

	for locIdx := range rule.Locators {
		if len(pending) == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		loc := &rule.Locators[locIdx]
		var err error
		if loc.Kind == RelocateLocatorLocalScan {
			pending, err = c.diagEvalLocalScan(ctx, rule, locIdx, pending, traces, errNotes)
		} else {
			pending, err = c.diagEvalDirectLocator(ctx, rule, locIdx, pending, cache, traces, errNotes)
		}
		if err != nil {
			return err
		}
	}

	for _, entry := range pending {
		tr := &traces[entry.idx]
		if errNotes[entry.idx].hasErr {
			tr.Decision = RelocateTestDecisionError
			tr.Action = RelocateActionError
			tr.Detail = errNotes[entry.idx].detail
		} else {
			tr.Decision = RelocateTestDecisionNotFound
			tr.Detail = "no matching candidate verified"
		}
	}
	return nil
}

func (c *RelocateController) diagEvalHints(
	ctx context.Context,
	rule *CompiledRelocateRule,
	hints []string,
	pending []diagTaskEntry,
	traces []RelocateTestTaskTrace,
	errNotes []diagErrNote,
) ([]diagTaskEntry, error) {
	allowedRoots := collectRuleAllowedRoots(rule)
	nextPending := make([]diagTaskEntry, 0, len(pending))
	for _, entry := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res := EvaluateHints(ctx, c.fs, entry.task, hints, rule.VerifyMode, rule.Match.SourcePrefixes, allowedRoots)
		resolved, err := applyDiagLocatorResult(ctx, &traces[entry.idx], &errNotes[entry.idx], RelocateLocatorHints, -1, nil, res)
		if err != nil {
			return nil, err
		}
		if !resolved {
			nextPending = append(nextPending, entry)
		}
	}
	return nextPending, nil
}

func (c *RelocateController) diagEvalDirectLocator(
	ctx context.Context,
	rule *CompiledRelocateRule,
	locIdx int,
	pending []diagTaskEntry,
	cache *RelocateLocatorPassCache,
	traces []RelocateTestTaskTrace,
	errNotes []diagErrNote,
) ([]diagTaskEntry, error) {
	loc := &rule.Locators[locIdx]
	nextPending := make([]diagTaskEntry, 0, len(pending))
	for _, entry := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res := EvaluateRelocateLocator(ctx, c.fs, c.http, rule, locIdx, entry.task, cache)
		resolved, err := applyDiagLocatorResult(ctx, &traces[entry.idx], &errNotes[entry.idx], loc.Kind, locIdx, loc, res)
		if err != nil {
			return nil, err
		}
		if !resolved {
			nextPending = append(nextPending, entry)
		}
	}
	return nextPending, nil
}

func (c *RelocateController) diagEvalLocalScan(
	ctx context.Context,
	rule *CompiledRelocateRule,
	locIdx int,
	pending []diagTaskEntry,
	traces []RelocateTestTaskTrace,
	errNotes []diagErrNote,
) ([]diagTaskEntry, error) {
	loc := &rule.Locators[locIdx]
	scanTasks := make([]RelocateScanTask, len(pending))
	for i, entry := range pending {
		scanTasks[i] = RelocateScanTask{
			Task:           entry.task,
			VerifyMode:     rule.VerifyMode,
			SourcePrefixes: rule.Match.SourcePrefixes,
		}
	}
	outcomes, warnings, scanErr := ScanRootsMultiTask(ctx, c.fs, loc.Roots, loc.MaxDepth, loc.IgnoreDirs, scanTasks)
	if scanErr != nil && isContextAbort(ctx.Err(), scanErr) {
		return nil, scanErr
	}
	nextPending := make([]diagTaskEntry, 0, len(pending))
	for _, entry := range pending {
		res := RelocateLocatorResult{
			Warnings: append([]string(nil), warnings...),
			Err:      scanErr,
		}
		if out := outcomes[entry.task.ID]; out != nil {
			res.VerifiedDirs = out.VerifiedDirs
			res.VerifiedTraces = out.VerifiedTraces
			res.EffectiveMode = out.EffectiveMode
			res.Warnings = append(res.Warnings, out.Warnings...)
		}
		resolved, err := applyDiagLocatorResult(ctx, &traces[entry.idx], &errNotes[entry.idx], loc.Kind, locIdx, loc, res)
		if err != nil {
			return nil, err
		}
		if !resolved {
			nextPending = append(nextPending, entry)
		}
	}
	return nextPending, nil
}

func applyDiagLocatorResult(
	ctx context.Context,
	tr *RelocateTestTaskTrace,
	note *diagErrNote,
	kind RelocateLocatorKind,
	locIdx int,
	loc *CompiledRelocateLocator,
	res RelocateLocatorResult,
) (bool, error) {
	if res.Err != nil && isContextAbort(ctx.Err(), res.Err) {
		return false, res.Err
	}
	locTrace := buildRedactedLocatorTrace(kind, locIdx, loc, res)
	tr.Locators = append(tr.Locators, locTrace)

	if res.Err != nil {
		note.hasErr = true
		note.detail = locTrace.Error
		return false, nil
	}
	switch len(res.VerifiedDirs) {
	case 0:
		return false, nil
	case 1:
		tr.Decision = RelocateTestDecisionWouldRelocate
		tr.Action = RelocateActionDryRun
		tr.VerifyMode = res.EffectiveMode
		tr.SelectedDir = res.VerifiedDirs[0]
		if kind == RelocateLocatorHints {
			tr.Detail = "matched via hints"
		} else {
			tr.Detail = fmt.Sprintf("matched via %s[%d]", kind, locIdx)
		}
		return true, nil
	default:
		tr.Decision = RelocateTestDecisionAmbiguous
		tr.Action = RelocateActionAmbiguous
		tr.VerifyMode = res.EffectiveMode
		tr.Detail = formatAmbiguousDetail(res.VerifiedDirs)
		return true, nil
	}
}

func buildRedactedLocatorTrace(
	kind RelocateLocatorKind,
	locIdx int,
	loc *CompiledRelocateLocator,
	res RelocateLocatorResult,
) RelocateTestLocatorTrace {
	scrub := func(s string) string {
		if loc != nil {
			return loc.scrubSecrets(s)
		}
		return redact.Text(s)
	}
	trace := RelocateTestLocatorTrace{
		LocatorIndex: locIdx,
		Kind:         kind,
		Extracted:    scrubCappedStringSlice(res.Extracted, maxRelocateRejectedTraces, scrub),
		Mapped:       scrubCappedStringSlice(res.Mapped, maxRelocateRejectedTraces, scrub),
		Warnings:     scrubCappedStringSlice(res.Warnings, maxRelocateRejectedTraces, scrub),
	}
	if len(res.VerifiedTraces) > 0 {
		trace.Candidates = make([]RelocateTestCandidateTrace, len(res.VerifiedTraces))
		for i, ct := range res.VerifiedTraces {
			trace.Candidates[i] = RelocateTestCandidateTrace{
				Dir:      scrub(ct.Dir),
				Verified: ct.Verified,
				Detail:   scrub(ct.Detail),
			}
		}
	}
	if res.Err != nil {
		trace.Error = scrub(res.Err.Error())
	}
	return trace
}

func scrubCappedStringSlice(in []string, limit int, scrub func(string) string) []string {
	if len(in) == 0 {
		return nil
	}
	if len(in) <= limit {
		out := make([]string, len(in))
		for i, s := range in {
			out[i] = scrub(s)
		}
		return out
	}
	out := make([]string, limit+1)
	for i := range limit {
		out[i] = scrub(in[i])
	}
	out[limit] = fmt.Sprintf("... (%d more omitted)", len(in)-limit)
	return out
}
