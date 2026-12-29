package automation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const relocateTaskSearchPageSize = 200

type relocateRuleRunDelta struct {
	relocated uint64
	ambiguous uint64
	settling  uint64
	errors    uint64
	lastErr   string
}

type relocateDeferredFailure struct {
	ruleID     string
	task       *task.Task
	kind       RelocateLocatorKind
	locIdx     int
	verifyMode RelocateVerifyMode
	detail     string
}

type relocatePassState struct {
	req            RelocateReconcileRequest
	now            time.Time
	cache          *RelocateLocatorPassCache
	resolved       map[task.TaskID]bool
	hydrated       map[task.TaskID]*task.Task
	activeSettle   map[relocateSettleKey]struct{}
	activeNonReloc map[relocateTaskRuleKey]struct{}
	deferredFail   map[task.TaskID]relocateDeferredFailure
	ruleDeltas     map[string]*relocateRuleRunDelta
	result         RelocateReconcileResult
}

// ReconcileNow executes a serialized relocation pass over matching enabled rules and tasks.
func (c *RelocateController) ReconcileNow(ctx context.Context, req RelocateReconcileRequest) (RelocateReconcileResult, error) {
	if ctx == nil {
		return RelocateReconcileResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return RelocateReconcileResult{}, err
	}
	if c == nil || !c.IsValid() {
		return RelocateReconcileResult{}, ErrControllerClosed
	}
	if err := c.validateReconcileRequest(req); err != nil {
		return RelocateReconcileResult{}, err
	}
	if !c.enabled {
		now := c.clock.Now()
		return RelocateReconcileResult{StartedAt: now, FinishedAt: now, Items: []RelocateReconcileItem{}}, nil
	}
	return c.runReconcile(ctx, req)
}

func (c *RelocateController) validateReconcileRequest(req RelocateReconcileRequest) error {
	if req.RuleID != "" {
		if _, ok := c.ruleByID[req.RuleID]; !ok {
			return fmt.Errorf("%w: relocate rule %q", ErrNotFound, redact.Text(req.RuleID))
		}
	}
	if req.TaskID != 0 && !req.TaskID.IsValid() {
		return fmt.Errorf("%w: invalid task_id", ErrInvalidArgument)
	}
	if len(req.Hints) > MaxRelocateHintsPerRequest {
		return fmt.Errorf("%w: hints count %d exceeds maximum %d", ErrInvalidArgument, len(req.Hints), MaxRelocateHintsPerRequest)
	}
	return nil
}

func (c *RelocateController) runReconcile(ctx context.Context, req RelocateReconcileRequest) (RelocateReconcileResult, error) {
	if err := c.reconcileMu.Lock(ctx); err != nil {
		return RelocateReconcileResult{}, err
	}
	defer c.reconcileMu.Unlock()
	if !c.IsValid() {
		return RelocateReconcileResult{}, ErrControllerClosed
	}
	if err := ctx.Err(); err != nil {
		return RelocateReconcileResult{}, err
	}

	now := c.clock.Now()
	targets := c.selectReconcileTargets(req.RuleID)
	if len(targets) == 0 {
		return RelocateReconcileResult{StartedAt: now, FinishedAt: now, Items: []RelocateReconcileItem{}}, nil
	}

	compiledTargets := make([]*CompiledRelocateRule, len(targets))
	for i, rs := range targets {
		compiledTargets[i] = rs.compiled
	}
	tasks, err := c.fetchCandidateTasks(ctx, compiledTargets, req.TaskID)
	if err != nil {
		return RelocateReconcileResult{StartedAt: now, FinishedAt: c.clock.Now()}, err
	}

	ps := newRelocatePassState(req, now, c.httpTimeout, c.maxResponseBytes, len(tasks))
	for _, rs := range targets {
		ps.ruleDeltas[rs.compiled.ID] = &relocateRuleRunDelta{}
	}

	for _, rs := range targets {
		if err := ctx.Err(); err != nil {
			ps.result.FinishedAt = c.clock.Now()
			c.commitRuleDeltas(targets, ps, req.DryRun, false)
			return ps.result, err
		}
		if err := c.reconcileRule(ctx, rs, tasks, ps); err != nil {
			ps.result.FinishedAt = c.clock.Now()
			c.commitRuleDeltas(targets, ps, req.DryRun, false)
			return ps.result, err
		}
	}

	if err := c.flushDeferredLocatorFailures(ctx, ps); err != nil {
		ps.result.FinishedAt = c.clock.Now()
		c.commitRuleDeltas(targets, ps, req.DryRun, false)
		return ps.result, err
	}
	if !req.DryRun {
		c.prunePendingTrackers(req, ps)
	}

	ps.result.FinishedAt = c.clock.Now()
	c.commitRuleDeltas(targets, ps, req.DryRun, true)
	return ps.result, nil
}

func newRelocatePassState(
	req RelocateReconcileRequest,
	now time.Time,
	httpTimeout time.Duration,
	maxRespBytes int64,
	evaluated int,
) *relocatePassState {
	return &relocatePassState{
		req: req,
		now: now,
		cache: NewRelocateLocatorPassCache(RelocatePassOptions{
			DefaultHTTPTimeout:      httpTimeout,
			DefaultMaxResponseBytes: maxRespBytes,
		}),
		resolved:       make(map[task.TaskID]bool, evaluated),
		hydrated:       make(map[task.TaskID]*task.Task, evaluated),
		activeSettle:   make(map[relocateSettleKey]struct{}),
		activeNonReloc: make(map[relocateTaskRuleKey]struct{}),
		deferredFail:   make(map[task.TaskID]relocateDeferredFailure),
		ruleDeltas:     make(map[string]*relocateRuleRunDelta),
		result: RelocateReconcileResult{
			StartedAt: now,
			Evaluated: evaluated,
			Items:     make([]RelocateReconcileItem, 0),
		},
	}
}

func (c *RelocateController) selectReconcileTargets(ruleID string) []*relocateRuleState {
	if ruleID != "" {
		if rs := c.ruleByID[ruleID]; rs != nil && rs.compiled.Enabled {
			return []*relocateRuleState{rs}
		}
		return nil
	}
	out := make([]*relocateRuleState, 0, len(c.rules))
	for _, rs := range c.rules {
		if rs.compiled.Enabled {
			out = append(out, rs)
		}
	}
	return out
}

func (c *RelocateController) fetchCandidateTasks(
	ctx context.Context,
	rules []*CompiledRelocateRule,
	taskID task.TaskID,
) ([]*task.Task, error) {
	if taskID != 0 {
		t, err := c.tasks.GetTask(ctx, taskID)
		if err != nil {
			return nil, mapRelocateStoreErr(err)
		}
		if t == nil {
			return nil, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		return []*task.Task{t}, nil
	}
	return c.fetchSearchTasks(ctx, rules)
}

func (c *RelocateController) fetchSearchTasks(ctx context.Context, rules []*CompiledRelocateRule) ([]*task.Task, error) {
	states, protocols := unionRuleSearchFilter(rules)
	seen := make(map[task.TaskID]struct{})
	var all []*task.Task
	for offset := 0; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := c.tasks.SearchTasks(ctx, RelocateTaskFilter{
			States:    states,
			Protocols: protocols,
			Offset:    offset,
			Limit:     relocateTaskSearchPageSize,
		})
		if err != nil {
			return nil, mapRelocateStoreErr(err)
		}
		added := 0
		for _, t := range page {
			if t == nil {
				continue
			}
			if _, dup := seen[t.ID]; dup {
				continue
			}
			seen[t.ID] = struct{}{}
			all = append(all, t)
			added++
		}
		if len(page) < relocateTaskSearchPageSize || added == 0 {
			break
		}
		offset += len(page)
	}
	return all, nil
}

func unionRuleSearchFilter(rules []*CompiledRelocateRule) ([]task.TaskStateKind, []task.Protocol) {
	stateSet := make(map[task.TaskStateKind]struct{})
	protoSet := make(map[task.Protocol]struct{})
	for _, r := range rules {
		for _, ms := range r.Match.States {
			if st, ok := matchStateToTaskState(ms); ok {
				stateSet[st] = struct{}{}
			}
		}
		for _, p := range r.Match.Protocols {
			if p.IsValid() {
				protoSet[p] = struct{}{}
			}
		}
	}
	states := make([]task.TaskStateKind, 0, len(stateSet))
	for st := range stateSet {
		states = append(states, st)
	}
	slices.SortFunc(states, cmp.Compare)
	protos := make([]task.Protocol, 0, len(protoSet))
	for p := range protoSet {
		protos = append(protos, p)
	}
	slices.SortFunc(protos, cmp.Compare)
	return states, protos
}

func matchStateToTaskState(ms RelocateMatchState) (task.TaskStateKind, bool) {
	switch ms {
	case RelocateMatchStateSeeding:
		return task.StateSeeding, true
	case RelocateMatchStateCompleted:
		return task.StateCompleted, true
	case RelocateMatchStatePaused:
		return task.StatePaused, true
	case RelocateMatchStateErrorNotFound:
		return task.StateError, true
	case RelocateMatchStateInvalid:
		return task.StateInvalid, false
	default:
		return task.StateInvalid, false
	}
}

func (c *RelocateController) reconcileRule(
	ctx context.Context,
	rs *relocateRuleState,
	tasks []*task.Task,
	ps *relocatePassState,
) error {
	rule := rs.compiled
	readyTasks, err := c.filterAndCheckSourceReady(ctx, rs, tasks, ps)
	if err != nil || len(readyTasks) == 0 {
		return err
	}

	pending := readyTasks
	if len(ps.req.Hints) > 0 {
		pending, err = c.reconcileRuleHints(ctx, rs, pending, ps)
		if err != nil || len(pending) == 0 {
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
		if loc.Kind == RelocateLocatorLocalScan {
			pending, err = c.reconcileLocalScanLocator(ctx, rs, locIdx, pending, ps)
		} else {
			pending, err = c.reconcileDirectLocator(ctx, rs, locIdx, pending, ps)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *RelocateController) filterAndCheckSourceReady(
	ctx context.Context,
	rs *relocateRuleState,
	tasks []*task.Task,
	ps *relocatePassState,
) ([]*task.Task, error) {
	rule := rs.compiled
	ready := make([]*task.Task, 0, len(tasks))
	for _, rawTask := range tasks {
		if ps.resolved[rawTask.ID] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t, ok, err := c.prepareTaskForRule(ctx, rule, rawTask, ps)
		if err != nil {
			return nil, err
		}
		if ok {
			ready = append(ready, t)
		}
	}
	return ready, nil
}

func (c *RelocateController) prepareTaskForRule(
	ctx context.Context,
	rule *CompiledRelocateRule,
	rawTask *task.Task,
	ps *relocatePassState,
) (*task.Task, bool, error) {
	t := rawTask
	if h, ok := ps.hydrated[rawTask.ID]; ok {
		t = h
	}
	if matched, _ := matchRelocateRule(rule, t); !matched {
		return nil, false, nil
	}
	hydrated, ok, err := c.hydrateTaskIfNeeded(ctx, t, ps)
	if err != nil {
		if isContextAbort(ctx.Err(), err) {
			return nil, false, err
		}
		ps.resolved[t.ID] = true
		detail := "get_task: " + redact.Error(err)
		return nil, false, c.recordOutcome(ctx, rule.ID, t, "", RelocateLocatorKindInvalid, -1, rule.VerifyMode, RelocateActionError, detail, ps)
	}
	if !ok {
		ps.resolved[t.ID] = true
		return nil, false, nil
	}
	t = hydrated
	if matched, _ := matchRelocateRule(rule, t); !matched {
		return nil, false, nil
	}
	srcRes, srcErr := CheckRelocateSourceReady(ctx, c.fs, t, rule.SourceCheck)
	if srcErr != nil {
		if isContextAbort(ctx.Err(), srcErr) {
			return nil, false, srcErr
		}
		ps.resolved[t.ID] = true
		detail := "source_check: " + redact.Error(srcErr)
		return nil, false, c.recordOutcome(ctx, rule.ID, t, "", RelocateLocatorKindInvalid, -1, rule.VerifyMode, RelocateActionError, detail, ps)
	}
	if !srcRes.Ready {
		return nil, false, nil
	}
	return t, true, nil
}

func (c *RelocateController) hydrateTaskIfNeeded(
	ctx context.Context,
	t *task.Task,
	ps *relocatePassState,
) (*task.Task, bool, error) {
	if len(t.Files) > 0 {
		return t, true, nil
	}
	if cached, ok := ps.hydrated[t.ID]; ok {
		return cached, true, nil
	}
	full, err := c.tasks.GetTask(ctx, t.ID)
	if err != nil {
		if isContextAbort(ctx.Err(), err) {
			return nil, false, err
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ports.ErrNotFound) {
			return nil, false, nil
		}
		c.logger.Warn("relocate task hydration failed",
			slog.String("task_id", t.ID.String()),
			slog.String("error", redact.Error(err)),
		)
		return nil, false, err
	}
	if full == nil {
		return nil, false, nil
	}
	ps.hydrated[t.ID] = full
	return full, true, nil
}

func (c *RelocateController) reconcileRuleHints(
	ctx context.Context,
	rs *relocateRuleState,
	pending []*task.Task,
	ps *relocatePassState,
) ([]*task.Task, error) {
	rule := rs.compiled
	allowedRoots := collectRuleAllowedRoots(rule)
	nextPending := make([]*task.Task, 0, len(pending))
	for _, t := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hRes := EvaluateHints(ctx, c.fs, t, ps.req.Hints, rule.VerifyMode, rule.Match.SourcePrefixes, allowedRoots)
		handled, err := c.handleLocatorResult(ctx, rs, t, RelocateLocatorHints, -1, nil, hRes, ps)
		if err != nil {
			return nil, err
		}
		if !handled {
			nextPending = append(nextPending, t)
		}
	}
	return nextPending, nil
}

func (c *RelocateController) reconcileDirectLocator(
	ctx context.Context,
	rs *relocateRuleState,
	locIdx int,
	pending []*task.Task,
	ps *relocatePassState,
) ([]*task.Task, error) {
	rule := rs.compiled
	loc := &rule.Locators[locIdx]
	nextPending := make([]*task.Task, 0, len(pending))
	for _, t := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res := EvaluateRelocateLocator(ctx, c.fs, c.http, rule, locIdx, t, ps.cache)
		handled, err := c.handleLocatorResult(ctx, rs, t, loc.Kind, locIdx, loc, res, ps)
		if err != nil {
			return nil, err
		}
		if !handled {
			nextPending = append(nextPending, t)
		}
	}
	return nextPending, nil
}

func (c *RelocateController) reconcileLocalScanLocator(
	ctx context.Context,
	rs *relocateRuleState,
	locIdx int,
	pending []*task.Task,
	ps *relocatePassState,
) ([]*task.Task, error) {
	rule := rs.compiled
	loc := &rule.Locators[locIdx]
	scanTasks := make([]RelocateScanTask, len(pending))
	for i, t := range pending {
		scanTasks[i] = RelocateScanTask{
			Task:           t,
			VerifyMode:     rule.VerifyMode,
			SourcePrefixes: rule.Match.SourcePrefixes,
		}
	}
	outcomes, warnings, scanErr := ScanRootsMultiTask(ctx, c.fs, loc.Roots, loc.MaxDepth, loc.IgnoreDirs, scanTasks)
	if len(warnings) > 0 {
		c.logger.Warn("relocate local_scan warnings",
			slog.String("rule_id", rule.ID),
			slog.Int("locator_index", locIdx),
			slog.Int("warning_count", len(warnings)),
			slog.String("first_warning", redact.Text(warnings[0])),
		)
	}
	if scanErr != nil {
		if isContextAbort(ctx.Err(), scanErr) {
			return nil, scanErr
		}
		errMsg := redact.Error(scanErr)
		c.noteLocatorError(rule.ID, loc.Kind, locIdx, errMsg, ps)
		for _, t := range pending {
			ps.deferredFail[t.ID] = relocateDeferredFailure{
				ruleID: rule.ID, task: t, kind: loc.Kind, locIdx: locIdx,
				verifyMode: rule.VerifyMode, detail: errMsg,
			}
		}
		return pending, nil
	}

	nextPending := make([]*task.Task, 0, len(pending))
	for _, t := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var res RelocateLocatorResult
		if out := outcomes[t.ID]; out != nil {
			res.VerifiedDirs = out.VerifiedDirs
			res.FileSnapshots = out.FileSnapshots
			res.EffectiveMode = out.EffectiveMode
			res.Warnings = out.Warnings
		}
		handled, err := c.handleLocatorResult(ctx, rs, t, loc.Kind, locIdx, loc, res, ps)
		if err != nil {
			return nil, err
		}
		if !handled {
			nextPending = append(nextPending, t)
		}
	}
	return nextPending, nil
}
