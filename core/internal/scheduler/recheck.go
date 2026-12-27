package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type recheckKind uint8

const (
	recheckNone recheckKind = iota
	recheckFromCompleted
	recheckFromError
	recheckFromPaused
)

type manualRecheckPrep struct {
	eff            option.EffectiveTaskOptions
	protectedParts map[partPathKey]struct{}
}

func consumesDownloadSlotForEntry(e *taskEntry) bool {
	if e != nil && e.recheckMode != recheckNone {
		return false
	}
	return consumesDownloadSlot(e.task.State)
}

func (s *Scheduler) handleRecheck(ctx context.Context, gid task.GID) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	entry, err := s.lookupOrLoadEntry(ctx, gid)
	if err != nil {
		return err
	}
	id := entry.task.ID
	if _, deleting := s.pendingFileDeletes[id]; deleting {
		return fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.GID)
	}
	if err := s.rejectIfPendingFileMove(id, entry.task.GID); err != nil {
		return err
	}
	var mode recheckKind
	switch entry.task.State {
	case task.StateFinalizing:
		return fmt.Errorf("%w: cannot recheck task while finalizing", ErrNotInterruptible)
	case task.StateCompleted:
		mode = recheckFromCompleted
	case task.StateError:
		mode = recheckFromError
	case task.StatePaused:
		mode = recheckFromPaused
	case task.StatePending, task.StateResolving, task.StateActive, task.StateVerifying, task.StateSeeding, task.StateRemoved:
		return fmt.Errorf("%w: cannot recheck task in state %s", ErrIllegalState, entry.task.State)
	default:
		return fmt.Errorf("%w: cannot recheck task in state %s", ErrIllegalState, entry.task.State)
	}
	if s.isTaskDraining(id) || entry.hasLiveWorker() {
		return fmt.Errorf("%w: task %s has an active worker", ErrIllegalState, entry.task.GID)
	}
	if len(entry.task.Files) == 0 {
		return fmt.Errorf("%w: task %s has no files to recheck", ErrIllegalState, entry.task.GID)
	}
	if entry.task.Protocol == task.ProtocolBitTorrent && len(entry.task.MetaBlob) == 0 {
		return fmt.Errorf("%w: BitTorrent task %s has no metadata blob", ErrIllegalState, entry.task.GID)
	}
	eff, err := s.resolveTaskOptions(&entry.task)
	if err != nil {
		return err
	}
	var protectedParts map[partPathKey]struct{}
	if entry.task.Protocol == task.ProtocolBitTorrent && entry.task.CompletedAt.IsSome() {
		protectedParts, err = s.buildProtectedPartsForRecheck(ctx, id)
		if err != nil {
			return err
		}
	}
	prep := &manualRecheckPrep{eff: eff, protectedParts: protectedParts}
	_, wasTracked := s.tasks[id]
	if !wasTracked && !entry.fsmState.IsTerminal() {
		s.tasks[id] = entry
		s.byGID[gid] = id
	}
	entry.recheckMode = mode
	if err := s.applyTransitionWithRecheck(entry, &fsm.InputRecheck{}, prep); err != nil {
		entry.recheckMode = recheckNone
		if !wasTracked && !entry.fsmState.IsTerminal() {
			delete(s.tasks, id)
			delete(s.byGID, gid)
		}
		return err
	}
	return nil
}

func (s *Scheduler) buildProtectedPartsForRecheck(ctx context.Context, excludeID task.TaskID) (map[partPathKey]struct{}, error) {
	_, parts, err := s.buildProtectionSetsForRecheck(ctx, excludeID)
	return parts, err
}

func (s *Scheduler) buildProtectionSetsForRecheck(
	ctx context.Context,
	excludeID task.TaskID,
) (map[targetSlotKey]struct{}, map[partPathKey]struct{}, error) {
	terminal, err := s.cfg.repo.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{task.StateCompleted, task.StateError, task.StateRemoved},
		Order:  ports.TaskOrderQueueAsc,
	})
	if err != nil {
		return nil, nil, mapRepoErr(err)
	}
	targets, parts := s.buildDeleteProtectionSets(excludeID, terminal, s.cfg.flavor)
	stagedRemoved, err := s.collectStagedRemovedBTTaskIDs(terminal)
	if err != nil {
		return nil, nil, err
	}
	for _, t := range terminal {
		if t == nil || t.ID == excludeID {
			continue
		}
		if _, ok := stagedRemoved[t.ID]; ok {
			s.protectDirectTaskParts(parts, t, s.cfg.flavor)
		}
	}
	return targets, parts, nil
}

func (s *Scheduler) execManualRecheck(entry *taskEntry, prep *manualRecheckPrep) {
	entry.needsBootReconcile = false
	entry.task.Progress.VerifiedLength = 0
	s.nextOpGen++
	gen := s.nextOpGen
	entry.activeVerifyGen = gen
	id := entry.task.ID
	if prep == nil {
		err := fmt.Errorf("%w: missing manual recheck preparation", ErrIllegalState)
		rep := recheckFailReport(err, errorCodeFromErr(err), err.Error())
		s.actor.SendControl(ctrlVerifyDone{id: id, gen: gen, err: err, report: &rep})
		return
	}
	wasFinalized := entry.task.CompletedAt.IsSome()
	eff := prep.eff
	protectedParts := prep.protectedParts
	verifyCtx, verifyCancel := context.WithCancel(s.runCtx)
	entry.verifyCancel = verifyCancel
	taskCopy := entry.task.Clone()
	gate := &verifyProgressGate{}
	s.addInFlightVerifier(id, gen)
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer s.actor.SendControl(ctrlVerifyExited{id: id, gen: gen})
		defer verifyCancel()
		var rep recheckReport
		_ = conc.RunWait(verifyCtx, func(ctx context.Context, _ *conc.Nursery) error {
			onProg := func(verified int64) {
				if ctx.Err() == nil && gate.report(verified) {
					s.actor.SendControl(ctrlVerifyProgress{id: id, gen: gen, gate: gate})
				}
			}
			if taskCopy.Protocol == task.ProtocolBitTorrent {
				rep = verifyBitTorrentRecheck(ctx, s.cfg.fs, s.cfg.partSuffix, &taskCopy, wasFinalized, protectedParts, onProg)
			} else {
				rep = verifyNonBTRecheck(ctx, s.cfg.fs, s.cfg.partSuffix, &taskCopy, eff, wasFinalized, onProg)
			}
			return nil
		})
		s.actor.SendControl(ctrlVerifyDone{id: id, gen: gen, err: rep.Err, report: &rep})
		return nil
	}); err != nil {
		s.removeInFlightVerifier(id, gen)
		verifyCancel()
		entry.activeVerifyGen = 0
		entry.verifyCancel = nil
		entry.recheckMode = recheckNone
		s.checkDrainComplete()
	}
}

func (s *Scheduler) handleVerifyDoneReport(entry *taskEntry, c ctrlVerifyDone) {
	if s.shuttingDown {
		entry.activeVerifyGen = 0
		entry.verifyCancel = nil
		entry.recheckMode = recheckNone
		entry.task.Progress.VerifiedLength = 0
		return
	}
	if entry.persistRetry != nil {
		return
	}
	if c.report == nil {
		s.handleAutoVerifyDone(entry, c.err)
		return
	}
	rep := *c.report
	prev := entry.task.Clone()
	applyRecheckProgress(&entry.task, rep.Progress)
	if rep.Err != nil || c.err != nil || (!rep.Complete && entry.recheckMode != recheckFromPaused) {
		code, msg := rep.ErrCode, rep.Message
		if code <= 0 {
			code = errorCodeFromErr(c.err)
		}
		if msg == "" {
			msg = redact.Error(c.err)
		}
		if msg == "" {
			msg = "integrity check failed"
		}
		if err := s.applyTransition(entry, &fsm.InputVerifyFailed{Code: code, Message: msg}); err != nil {
			entry.task = prev
			s.enqueuePersistRetry(entry, persistRetryState{kind: persistRetryVerifyFail, code: code, msg: msg, recheckProgress: rep.Progress})
		}
		return
	}
	outcome := fsm.VerifySuccessFinalize
	if entry.task.CompletedAt.IsSome() && rep.Complete {
		outcome = fsm.VerifySuccessCompleted
	} else if !rep.Complete && entry.recheckMode == recheckFromPaused {
		outcome = fsm.VerifySuccessPaused
	}
	if err := s.applyTransition(entry, &fsm.InputVerifySucceeded{Outcome: outcome}); err != nil {
		entry.task = prev
		s.enqueuePersistRetry(entry, persistRetryState{kind: persistRetryVerifyOk, verifyOutcome: outcome, recheckProgress: rep.Progress})
	}
}

func (s *Scheduler) handleAutoVerifyDone(entry *taskEntry, vErr error) {
	if vErr != nil {
		code, msg := errorCodeFromErr(vErr), redact.Error(vErr)
		if err := s.applyTransition(entry, &fsm.InputVerifyFailed{Code: code, Message: msg}); err != nil {
			s.enqueuePersistRetry(entry, persistRetryState{kind: persistRetryVerifyFail, code: code, msg: msg})
		}
		return
	}
	if err := s.applyTransition(entry, &fsm.InputVerifySucceeded{}); err != nil {
		s.enqueuePersistRetry(entry, persistRetryState{kind: persistRetryVerifyOk})
	}
}

func (s *Scheduler) reconcileVerifying(ctx context.Context, entry *taskEntry) error {
	if entry.task.CompletedAt.IsSome() {
		hasStaged, err := s.hasStagedRepairPart(&entry.task)
		if err != nil {
			return err
		}
		if !hasStaged {
			return s.applyTransition(entry, &fsm.InputRecover{RestoreComplete: true})
		}
		if err := s.finishStagingRemainingBTFiles(ctx, &entry.task, nil); err != nil {
			return err
		}
		prevTask := entry.task.Clone()
		entry.task.CompletedAt = algebraic.None[time.Time]()
		clearTaskProgressFields(&entry.task)
		if err := s.applyTransition(entry, &fsm.InputRecover{
			Resume:      s.cfg.autoResumeOnBootstrap,
			PartMissing: false,
		}); err != nil {
			entry.task = prevTask
			return err
		}
		return nil
	}
	partMissing, err := s.isAnyPartMissing(&entry.task)
	if err != nil {
		return err
	}
	return s.applyTransition(entry, &fsm.InputRecover{
		Resume:      s.cfg.autoResumeOnBootstrap,
		PartMissing: partMissing,
	})
}

type pendingBTStageFile struct {
	tf          task.TaskFile
	partDest    pathalg.LocalRootedDest
	partExists  bool
	partRegular bool
}

func (s *Scheduler) collectPendingBTStageFiles(t *task.Task, workDir pathalg.LocalDir) ([]pendingBTStageFile, error) {
	var padMask []bool
	if len(t.MetaBlob) > 0 {
		if meta, err := task.ParseTorrentMeta(t.MetaBlob); err == nil && len(meta.Files) == len(t.Files) {
			padMask = make([]bool, len(meta.Files))
			for i, mf := range meta.Files {
				padMask[i] = mf.Padding
			}
		}
	}
	var pending []pendingBTStageFile
	for i, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() || (i < len(padMask) && padMask[i]) {
			continue
		}
		targetExists, targetRegular, _, err := statEntryInRoot(s.cfg.fs, t.TargetDir, tf.RelPath)
		if err != nil {
			return nil, err
		}
		if !targetExists || !targetRegular {
			continue
		}
		partDest, err := tf.RelPath.WithSuffix(s.cfg.partSuffix)
		if err != nil {
			return nil, mapPathErr(err)
		}
		partExists, partRegular, _, err := statEntryInRoot(s.cfg.fs, workDir, partDest)
		if err != nil {
			return nil, err
		}
		pending = append(pending, pendingBTStageFile{
			tf:          tf,
			partDest:    partDest,
			partExists:  partExists,
			partRegular: partRegular,
		})
	}
	return pending, nil
}

func (s *Scheduler) finishStagingRemainingBTFiles(
	ctx context.Context,
	t *task.Task,
	extraProtParts map[partPathKey]struct{},
) error {
	if t == nil || t.Protocol != task.ProtocolBitTorrent || len(t.Files) == 0 || s.cfg.fs == nil {
		return nil
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	if !workDir.IsValid() || !t.TargetDir.IsValid() {
		return nil
	}
	pending, err := s.collectPendingBTStageFiles(t, workDir)
	if err != nil || len(pending) == 0 {
		return err
	}
	protTargets, protParts, err := s.buildProtectionSetsForRecheck(ctx, t.ID)
	if err != nil {
		return err
	}
	for k := range extraProtParts {
		protParts[k] = struct{}{}
	}
	workDirEnsured := false
	for _, p := range pending {
		if err := s.finishSinglePendingBTStage(ctx, workDir, t, p, protTargets, protParts, &workDirEnsured); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scheduler) finishSinglePendingBTStage(
	ctx context.Context,
	workDir pathalg.LocalDir,
	t *task.Task,
	p pendingBTStageFile,
	protTargets map[targetSlotKey]struct{},
	protParts map[partPathKey]struct{},
	workDirEnsured *bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	flavor := s.cfg.flavor
	if _, protected := protParts[makePartPathKey(workDir, p.partDest, flavor)]; protected {
		return nil
	}
	_, protectedTarget := protTargets[makeTargetSlotKey(t.TargetDir, p.tf.RelPath, flavor)]
	if p.partExists && !p.partRegular {
		return nil
	}
	if !*workDirEnsured {
		if err := s.cfg.fs.EnsureRoot(workDir, defaultDirPerm); err != nil {
			return err
		}
		*workDirEnsured = true
	}
	return stageSingleBTFileForRepair(ctx, s.cfg.fs, workDir, t, p.tf, p.partDest, protectedTarget)
}

func isPostFinalizeTask(t *task.Task) bool {
	if t == nil {
		return false
	}
	switch t.State {
	case task.StateCompleted, task.StateSeeding:
		return true
	case task.StatePending, task.StatePaused, task.StateRemoved, task.StateError, task.StateVerifying:
		return t.CompletedAt.IsSome()
	case task.StateResolving, task.StateActive, task.StateFinalizing:
		return false
	default:
		return false
	}
}

func isUnfinishedPartOwner(t *task.Task) bool {
	if t == nil {
		return false
	}
	return t.State == task.StateVerifying || !isPostFinalizeTask(t)
}

func (s *Scheduler) hasPendingStagedRecheckRetry(id task.TaskID) bool {
	e, ok := s.tasks[id]
	return ok && e.persistRetry != nil && e.persistRetry.kind == persistRetryStagedRecheck
}

func (s *Scheduler) protectsTaskParts(t *task.Task) bool {
	if t == nil {
		return false
	}
	return s.hasInFlightVerifier(t.ID) || s.hasPendingStagedRecheckRetry(t.ID) || isUnfinishedPartOwner(t)
}

func (s *Scheduler) collectStagedRemovedBTTaskIDs(terminalTasks []*task.Task) (map[task.TaskID]struct{}, error) {
	var staged map[task.TaskID]struct{}
	for _, t := range terminalTasks {
		if t == nil || t.State != task.StateRemoved || t.CompletedAt.IsNone() {
			continue
		}
		hasStaged, err := s.hasStagedRepairPart(t)
		if err != nil {
			return nil, err
		}
		if hasStaged {
			if staged == nil {
				staged = make(map[task.TaskID]struct{})
			}
			staged[t.ID] = struct{}{}
		}
	}
	return staged, nil
}

func (s *Scheduler) collectBootstrapStagedBTTasks() ([]*taskEntry, error) {
	var candidates []*taskEntry
	for _, entry := range s.tasks {
		if entry.hasLiveWorker() || s.isTaskDraining(entry.task.ID) {
			continue
		}
		if entry.task.State != task.StatePaused && entry.task.State != task.StatePending {
			continue
		}
		if entry.task.Protocol != task.ProtocolBitTorrent || entry.task.CompletedAt.IsNone() {
			continue
		}
		candidates = append(candidates, entry)
	}
	slices.SortFunc(candidates, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	var staged []*taskEntry
	for _, entry := range candidates {
		hasStaged, err := s.hasStagedRepairPart(&entry.task)
		if err != nil {
			return nil, err
		}
		if hasStaged {
			staged = append(staged, entry)
		}
	}
	return staged, nil
}

func (s *Scheduler) reconcileBootstrapStagedBTParts(ctx context.Context) error {
	if s.cfg.fs == nil || s.cfg.repo == nil {
		return nil
	}
	staged, err := s.collectBootstrapStagedBTTasks()
	if err != nil || len(staged) == 0 {
		return err
	}

	for _, entry := range staged {
		extraProtParts := make(map[partPathKey]struct{})
		for _, other := range staged {
			if other.task.ID != entry.task.ID {
				s.protectDirectTaskParts(extraProtParts, &other.task, s.cfg.flavor)
			}
		}
		if err := s.finishStagingRemainingBTFiles(ctx, &entry.task, extraProtParts); err != nil {
			return err
		}
		candidate := entry.task.Clone()
		clearTaskProgressFields(&candidate)
		candidate.CompletedAt = algebraic.None[time.Time]()
		candidate.UpdatedAt = s.cfg.clock.Now()
		if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
			return mapRepoErr(err)
		}
		entry.task = candidate
		entry.dirtyProgress = false
	}
	return nil
}

func clearTaskProgressFields(t *task.Task) {
	t.Progress.Segments = interval.Empty()
	t.Progress.CompletedLength = 0
	t.Progress.Bitfield = nil
	t.Progress.PieceLength = 0
	t.Progress.NumPieces = 0
	zeroTransientMetrics(&t.Progress)
	for i := range t.Files {
		t.Files[i].CompletedLength = 0
	}
}

func (s *Scheduler) hasStagedRepairPart(t *task.Task) (bool, error) {
	if t == nil || t.Protocol != task.ProtocolBitTorrent || len(t.Files) == 0 || s.cfg.fs == nil {
		return false, nil
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	if !workDir.IsValid() || !t.TargetDir.IsValid() {
		return false, nil
	}
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		_, partExists, err := resolveTaskPartDest(s.cfg.fs, workDir, t.GID, tf, s.cfg.partSuffix)
		if err != nil {
			return false, err
		}
		if !partExists {
			continue
		}
		targetExists, err := fileExistsInRoot(s.cfg.fs, t.TargetDir, tf.RelPath)
		if err != nil {
			return false, err
		}
		if !targetExists {
			return true, nil
		}
	}
	return false, nil
}

func applyPendingRecheckOnExit(entry *taskEntry, from, to task.TaskStateKind) {
	if entry == nil || entry.persistRetry == nil {
		return
	}
	switch entry.persistRetry.kind {
	case persistRetryVerifyFail:
		if from != task.StateVerifying || (to != task.StatePaused && to != task.StateRemoved) {
			return
		}
		if entry.persistRetry.recheckProgress != nil && entry.persistRetry.recheckProgress.ClearCompletedAt {
			applyRecheckProgress(&entry.task, entry.persistRetry.recheckProgress)
		}
	case persistRetryStagedRecheck:
		if (from != task.StatePaused && from != task.StatePending) ||
			(to != task.StatePaused && to != task.StatePending && to != task.StateRemoved) {
			return
		}
		applyRecheckProgress(&entry.task, entry.persistRetry.recheckProgress)
		entry.task.CompletedAt = algebraic.None[time.Time]()
	case persistRetryNone, persistRetryStartErr, persistRetryDownloadFinished,
		persistRetrySeedingFinished, persistRetrySessionError, persistRetryVerifyOk,
		persistRetryFinalizeOk, persistRetryFinalizeFail:
	default:
	}
}

func cloneStagedRecheckProgress(p *recheckProgressUpdate) *recheckProgressUpdate {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Bitfield = slices.Clone(p.Bitfield)
	cp.FileCompletedLengths = slices.Clone(p.FileCompletedLengths)
	cp.ClearCompletedAt = true
	return &cp
}

func (s *Scheduler) persistStagedRecheckClear(entry *taskEntry, progress *recheckProgressUpdate) error {
	candidate := entry.task.Clone()
	applyRecheckProgress(&candidate, progress)
	candidate.CompletedAt = algebraic.None[time.Time]()
	candidate.UpdatedAt = s.cfg.clock.Now()
	if err := s.cfg.repo.UpdateTask(s.persistCtx(), &candidate); err != nil {
		return err
	}
	entry.task = candidate
	entry.dirtyProgress = false
	return nil
}

func (s *Scheduler) reconcileStagedRecheckAfterCancel(entry *taskEntry, rep *recheckReport) {
	if entry == nil || rep == nil || !rep.StagedForRepair || entry.task.CompletedAt.IsNone() {
		return
	}
	if entry.task.State != task.StatePaused && entry.task.State != task.StatePending {
		return
	}
	progress := cloneStagedRecheckProgress(rep.Progress)
	if err := s.persistStagedRecheckClear(entry, progress); err != nil {
		s.enqueuePersistRetry(entry, persistRetryState{
			kind:            persistRetryStagedRecheck,
			recheckProgress: progress,
		})
	}
}

func (s *Scheduler) retryStagedRecheck(entry *taskEntry, retry persistRetryState) {
	if (entry.task.State != task.StatePaused && entry.task.State != task.StatePending) || entry.task.CompletedAt.IsNone() {
		entry.persistRetry = nil
		if !s.shuttingDown && !s.bootstrapMode && !s.suppressSchedule && entry.task.State == task.StatePending {
			s.tryScheduleNext()
		}
		return
	}
	if err := s.persistStagedRecheckClear(entry, retry.recheckProgress); err != nil {
		return
	}
	entry.persistRetry = nil
	if !s.shuttingDown && !s.bootstrapMode && !s.suppressSchedule && entry.task.State == task.StatePending {
		s.tryScheduleNext()
	}
}

func applyRecheckProgress(t *task.Task, p *recheckProgressUpdate) {
	if t == nil || p == nil {
		return
	}
	if p.Bitfield != nil || p.NumPieces > 0 {
		t.Progress.Bitfield = slices.Clone(p.Bitfield)
		t.Progress.PieceLength = p.PieceLength
		t.Progress.NumPieces = p.NumPieces
	}
	if p.TotalLength >= 0 {
		t.Progress.TotalLength = p.TotalLength
	}
	t.Progress.CompletedLength = p.CompletedLength
	for i := range t.Files {
		if i < len(p.FileCompletedLengths) {
			t.Files[i].CompletedLength = p.FileCompletedLengths[i]
		}
	}
	if p.ResetSegments {
		t.Progress.Segments = interval.Empty()
	}
	if p.ClearCompletedAt {
		t.CompletedAt = algebraic.None[time.Time]()
	}
}
