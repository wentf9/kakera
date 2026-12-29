package automation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func (c *RelocateController) handleLocatorResult(
	ctx context.Context,
	rs *relocateRuleState,
	t *task.Task,
	kind RelocateLocatorKind,
	locIdx int,
	loc *CompiledRelocateLocator,
	res RelocateLocatorResult,
	ps *relocatePassState,
) (bool, error) {
	rule := rs.compiled
	if res.Err != nil {
		if isContextAbort(ctx.Err(), res.Err) {
			return false, res.Err
		}
		errMsg := redact.Error(res.Err)
		if loc != nil {
			errMsg = loc.scrubSecrets(res.Err.Error())
		}
		c.noteLocatorError(rule.ID, kind, locIdx, errMsg, ps)
		ps.deferredFail[t.ID] = relocateDeferredFailure{
			ruleID: rule.ID, task: t, kind: kind, locIdx: locIdx,
			verifyMode: rule.VerifyMode, detail: errMsg,
		}
		return false, nil
	}

	effMode := res.EffectiveMode
	if !effMode.IsValid() {
		effMode = rule.VerifyMode
	}

	switch len(res.VerifiedDirs) {
	case 0:
		return false, nil
	case 1:
		candDir := res.VerifiedDirs[0]
		snaps := res.FileSnapshots[RelocateDirKey(candDir)]
		ps.resolved[t.ID] = true
		delete(ps.deferredFail, t.ID)
		return true, c.applyUniqueMatch(ctx, rs, t, kind, locIdx, effMode, candDir, snaps, ps)
	default:
		ps.resolved[t.ID] = true
		delete(ps.deferredFail, t.ID)
		detail := formatAmbiguousDetail(res.VerifiedDirs)
		return true, c.recordOutcome(ctx, rule.ID, t, "", kind, locIdx, effMode, RelocateActionAmbiguous, detail, ps)
	}
}

func (c *RelocateController) applyUniqueMatch(
	ctx context.Context,
	rs *relocateRuleState,
	t *task.Task,
	kind RelocateLocatorKind,
	locIdx int,
	effMode RelocateVerifyMode,
	candDir string,
	snaps []RelocateFileSnapshot,
	ps *relocatePassState,
) error {
	rule := rs.compiled
	if ps.req.DryRun || rule.DryRun {
		return c.recordOutcome(ctx, rule.ID, t, candDir, kind, locIdx, effMode, RelocateActionDryRun, "dry_run", ps)
	}

	settleDelay := c.effectiveSettleDelay(rule)
	settleKey := relocateSettleKey{ruleID: rule.ID, taskID: t.ID, candKey: RelocateDirKey(candDir)}
	if settleDelay > 0 && !c.checkAndTrackSettle(settleKey, snaps, settleDelay, ps) {
		return c.recordOutcome(ctx, rule.ID, t, candDir, kind, locIdx, effMode, RelocateActionSettling, "waiting for settle_delay", ps)
	}

	if _, err := c.tasks.MoveLocation(ctx, t.ID, candDir, rule.AutoResume, rule.Resume); err != nil {
		if isContextAbort(ctx.Err(), err) {
			return err
		}
		if isConcurrentTaskGoneOrStateErr(err) {
			delete(c.settle, settleKey)
			c.logger.Info("relocate skipped after concurrent task state change",
				slog.String("rule_id", rule.ID),
				slog.String("task_id", t.ID.String()),
				slog.String("error", redact.Error(err)),
			)
			return nil
		}
		detail := "move_location: " + redact.Error(err)
		return c.recordOutcome(ctx, rule.ID, t, candDir, kind, locIdx, effMode, RelocateActionError, detail, ps)
	}

	delete(c.settle, settleKey)
	return c.recordOutcome(ctx, rule.ID, t, candDir, kind, locIdx, effMode, RelocateActionRelocated, "", ps)
}

func (c *RelocateController) effectiveSettleDelay(rule *CompiledRelocateRule) time.Duration {
	if d, ok := rule.SettleDelay.Get(); ok {
		return d.Std()
	}
	return c.settleDelay
}

func (c *RelocateController) checkAndTrackSettle(
	key relocateSettleKey,
	snaps []RelocateFileSnapshot,
	settleDelay time.Duration,
	ps *relocatePassState,
) bool {
	prev, exists := c.settle[key]
	if !exists || !relocateSnapshotsEqual(prev.snapshots, snaps) {
		c.settle[key] = relocateSettleEntry{
			snapshots:   slices.Clone(snaps),
			firstSeenAt: ps.now,
		}
		ps.activeSettle[key] = struct{}{}
		return false
	}
	if ps.now.Sub(prev.firstSeenAt) < settleDelay {
		ps.activeSettle[key] = struct{}{}
		return false
	}
	return true
}

func (c *RelocateController) flushDeferredLocatorFailures(ctx context.Context, ps *relocatePassState) error {
	if len(ps.deferredFail) == 0 {
		return nil
	}
	ids := make([]task.TaskID, 0, len(ps.deferredFail))
	for id := range ps.deferredFail {
		if !ps.resolved[id] {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, cmp.Compare)
	for _, id := range ids {
		df := ps.deferredFail[id]
		if err := c.recordOutcome(
			ctx, df.ruleID, df.task, "", df.kind, df.locIdx, df.verifyMode, RelocateActionError, df.detail, ps,
		); err != nil {
			return err
		}
	}
	return nil
}

func (c *RelocateController) noteLocatorError(
	ruleID string,
	kind RelocateLocatorKind,
	locIdx int,
	errMsg string,
	ps *relocatePassState,
) {
	c.logger.Warn("relocate locator error; continuing to next locator",
		slog.String("rule_id", ruleID),
		slog.String("locator_kind", kind.String()),
		slog.Int("locator_index", locIdx),
		slog.String("error", errMsg),
	)
	if delta := ps.ruleDeltas[ruleID]; delta != nil && delta.lastErr == "" {
		delta.lastErr = errMsg
	}
}

func (c *RelocateController) recordOutcome(
	ctx context.Context,
	ruleID string,
	t *task.Task,
	toDir string,
	kind RelocateLocatorKind,
	locIdx int,
	verifyMode RelocateVerifyMode,
	action RelocateActionKind,
	detail string,
	ps *relocatePassState,
) error {
	fromDir := taskDirDisplay(t)
	cleanDetail := redact.Text(detail)
	item := RelocateReconcileItem{
		RuleID:       ruleID,
		TaskID:       t.ID,
		TaskName:     redact.Text(t.Name),
		FromDir:      fromDir,
		ToDir:        toDir,
		LocatorKind:  kind,
		LocatorIndex: locIdx,
		VerifyMode:   verifyMode,
		Action:       action,
		Detail:       cleanDetail,
	}
	ps.result.Items = append(ps.result.Items, item)
	c.accumulateOutcomeCounters(ruleID, action, cleanDetail, ps)

	if ps.req.DryRun {
		return nil
	}

	trKey := relocateTaskRuleKey{ruleID: ruleID, taskID: t.ID}
	if action == RelocateActionRelocated {
		delete(c.lastNonRelocated, trKey)
	} else {
		ps.activeNonReloc[trKey] = struct{}{}
		sig := relocateOutcomeSig{action: action, toDir: toDir, detail: cleanDetail}
		if prev, exists := c.lastNonRelocated[trKey]; exists && prev == sig {
			return nil
		}
	}

	rec := RelocateHistoryRecord{
		RuleID:       ruleID,
		TaskID:       t.ID,
		TaskName:     item.TaskName,
		Protocol:     t.Protocol,
		FromDir:      fromDir,
		ToDir:        toDir,
		LocatorKind:  kind,
		LocatorIndex: locIdx,
		VerifyMode:   verifyMode,
		Action:       action,
		Detail:       cleanDetail,
		ProcessedAt:  c.clock.Now().UTC(),
	}
	if err := c.store.InsertRelocateHistory(ctx, rec); err != nil {
		if isContextAbort(ctx.Err(), err) {
			return err
		}
		c.logger.Warn("relocate history insert failed",
			slog.String("rule_id", ruleID),
			slog.String("task_id", t.ID.String()),
			slog.String("error", redact.Error(err)),
		)
		return nil
	}
	if action != RelocateActionRelocated {
		c.lastNonRelocated[trKey] = relocateOutcomeSig{action: action, toDir: toDir, detail: cleanDetail}
	}
	return nil
}

func (c *RelocateController) accumulateOutcomeCounters(
	ruleID string,
	action RelocateActionKind,
	detail string,
	ps *relocatePassState,
) {
	delta := ps.ruleDeltas[ruleID]
	switch action {
	case RelocateActionRelocated:
		ps.result.Relocated++
		if delta != nil {
			delta.relocated++
		}
	case RelocateActionDryRun:
		ps.result.DryRun++
	case RelocateActionAmbiguous:
		ps.result.Ambiguous++
		if !ps.req.DryRun && delta != nil {
			delta.ambiguous++
		}
	case RelocateActionSettling:
		ps.result.Settling++
		if !ps.req.DryRun && delta != nil {
			delta.settling++
		}
	case RelocateActionError, RelocateActionKindInvalid:
		ps.result.Errors++
		if !ps.req.DryRun && delta != nil {
			delta.errors++
			if delta.lastErr == "" {
				delta.lastErr = detail
			}
		}
	}
}

func (c *RelocateController) prunePendingTrackers(req RelocateReconcileRequest, ps *relocatePassState) {
	for k := range c.settle {
		if req.RuleID != "" && k.ruleID != req.RuleID {
			continue
		}
		if req.TaskID != 0 && k.taskID != req.TaskID {
			continue
		}
		if _, active := ps.activeSettle[k]; !active {
			delete(c.settle, k)
		}
	}
	for k := range c.lastNonRelocated {
		if req.RuleID != "" && k.ruleID != req.RuleID {
			continue
		}
		if req.TaskID != 0 && k.taskID != req.TaskID {
			continue
		}
		if _, active := ps.activeNonReloc[k]; !active {
			delete(c.lastNonRelocated, k)
		}
	}
}

func (c *RelocateController) commitRuleDeltas(
	targets []*relocateRuleState,
	ps *relocatePassState,
	dryRun bool,
	completed bool,
) {
	if dryRun {
		return
	}
	var addReloc, addAmb, addSettle, addErr uint64
	c.mu.Lock()
	if completed {
		c.lastRunAt = ps.result.FinishedAt
	}
	for _, rs := range targets {
		d := ps.ruleDeltas[rs.compiled.ID]
		if d == nil {
			continue
		}
		if completed {
			rs.lastRunAt = ps.result.FinishedAt
			rs.lastError = d.lastErr
		} else if d.lastErr != "" {
			rs.lastError = d.lastErr
		}
		rs.relocatedTotal += d.relocated
		rs.ambiguousTotal += d.ambiguous
		rs.settlingTotal += d.settling
		rs.errorsTotal += d.errors
		addReloc += d.relocated
		addAmb += d.ambiguous
		addSettle += d.settling
		addErr += d.errors
	}
	c.mu.Unlock()
	if completed {
		c.runsTotal.Add(1)
	}
	if addReloc > 0 {
		c.relocatedTotal.Add(addReloc)
	}
	if addAmb > 0 {
		c.ambiguousTotal.Add(addAmb)
	}
	if addSettle > 0 {
		c.settlingTotal.Add(addSettle)
	}
	if addErr > 0 {
		c.errorsTotal.Add(addErr)
	}
}

func matchRelocateRule(rule *CompiledRelocateRule, t *task.Task) (bool, string) {
	if rule == nil || t == nil {
		return false, "invalid_input"
	}
	if !t.TargetDir.IsValid() || t.TargetDir.Flavor() != rule.Flavor {
		return false, "invalid_task_dir"
	}
	if !slices.Contains(rule.Match.Protocols, t.Protocol) {
		return false, "protocol_mismatch"
	}
	stateMatched := false
	for _, ms := range rule.Match.States {
		if ms.MatchesTask(t) {
			stateMatched = true
			break
		}
	}
	if !stateMatched {
		return false, "state_mismatch"
	}
	if len(rule.Match.SourcePrefixes) > 0 {
		if !WithinRelocatePrefixes(relocateLocalDirSlash(t.TargetDir), rule.Match.SourcePrefixes) {
			return false, "source_prefix_mismatch"
		}
	}
	if len(rule.Match.Categories) > 0 {
		cat, ok := t.Category.Get()
		if !ok || !slices.ContainsFunc(rule.Match.Categories, func(c task.CategoryName) bool { return c.Equal(cat) }) {
			return false, "category_mismatch"
		}
	}
	for _, reqTag := range rule.Match.Tags {
		if !slices.Contains(t.Tags, reqTag) {
			return false, "tag_mismatch"
		}
	}
	return true, "matched"
}

func collectRuleAllowedRoots(rule *CompiledRelocateRule) []string {
	if rule == nil {
		return nil
	}
	var all []string
	for _, loc := range rule.Locators {
		all = append(all, loc.AllowedRoots...)
		for _, m := range loc.PathMaps {
			all = append(all, m.To)
		}
		all = append(all, loc.Roots...)
	}
	return dedupeLocalDirs(all)
}

func relocateSnapshotsEqual(a, b []RelocateFileSnapshot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RelPath != b[i].RelPath || a[i].Size != b[i].Size || !a[i].ModTime.Equal(b[i].ModTime) {
			return false
		}
	}
	return true
}

func formatAmbiguousDetail(dirs []string) string {
	sorted := slices.Clone(dirs)
	slices.Sort(sorted)
	limit := min(len(sorted), 3)
	shown := make([]string, limit)
	for i := range limit {
		shown[i] = redact.Text(sorted[i])
	}
	return fmt.Sprintf("multiple matching candidates (%d): %s", len(sorted), strings.Join(shown, ", "))
}

func taskDirDisplay(t *task.Task) string {
	if t == nil || !t.TargetDir.IsValid() {
		return ""
	}
	return relocateLocalDirSlash(t.TargetDir)
}

func isConcurrentTaskGoneOrStateErr(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, ports.ErrNotFound) || errors.Is(err, ErrIllegalState)
}
