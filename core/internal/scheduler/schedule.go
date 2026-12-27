package scheduler

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) ensureTaskDrain(id task.TaskID) *taskDrainState {
	d, ok := s.taskDrains[id]
	if !ok {
		d = &taskDrainState{}
		s.taskDrains[id] = d
	}
	return d
}

func (s *Scheduler) addInFlightStart(id task.TaskID, gen uint64) {
	d := s.ensureTaskDrain(id)
	if d.inFlightStarts == nil {
		d.inFlightStarts = make(map[uint64]struct{}, 1)
	}
	d.inFlightStarts[gen] = struct{}{}
	if gen > d.lastSessionGen {
		d.lastSessionGen = gen
	}
}

func (s *Scheduler) hasInFlightStart(id task.TaskID, gen uint64) bool {
	d, ok := s.taskDrains[id]
	if !ok {
		return false
	}
	_, exists := d.inFlightStarts[gen]
	return exists
}

func (s *Scheduler) removeInFlightStart(id task.TaskID, gen uint64) bool {
	d, ok := s.taskDrains[id]
	if !ok {
		return false
	}
	if _, exists := d.inFlightStarts[gen]; !exists {
		return false
	}
	delete(d.inFlightStarts, gen)
	s.cleanupTaskDrain(id, d)
	return true
}

func (s *Scheduler) handoffInFlightStartToStop(id task.TaskID, gen uint64, sess ports.ProtocolSession, gracefulPause bool) {
	s.spawnSessionStop(id, gen, sess, nil, gracefulPause, !gracefulPause, s.runCtx)
	s.removeInFlightStart(id, gen)
}

func (s *Scheduler) addStoppingSession(id task.TaskID, gen uint64) {
	d := s.ensureTaskDrain(id)
	if d.stoppingSessions == nil {
		d.stoppingSessions = make(map[uint64]struct{}, 1)
	}
	d.stoppingSessions[gen] = struct{}{}
	if gen > d.lastSessionGen {
		d.lastSessionGen = gen
	}
}

func (s *Scheduler) removeStoppingSession(id task.TaskID, gen uint64) bool {
	d, ok := s.taskDrains[id]
	if !ok {
		return false
	}
	if _, exists := d.stoppingSessions[gen]; !exists {
		return false
	}
	delete(d.stoppingSessions, gen)
	s.cleanupTaskDrain(id, d)
	return true
}

func (s *Scheduler) addInFlightVerifier(id task.TaskID, gen uint64) {
	d := s.ensureTaskDrain(id)
	if d.inFlightVerifiers == nil {
		d.inFlightVerifiers = make(map[uint64]struct{}, 1)
	}
	d.inFlightVerifiers[gen] = struct{}{}
}

func (s *Scheduler) removeInFlightVerifier(id task.TaskID, gen uint64) bool {
	d, ok := s.taskDrains[id]
	if !ok {
		return false
	}
	if _, exists := d.inFlightVerifiers[gen]; !exists {
		return false
	}
	delete(d.inFlightVerifiers, gen)
	s.cleanupTaskDrain(id, d)
	return true
}

func (s *Scheduler) hasInFlightVerifier(id task.TaskID) bool {
	d, ok := s.taskDrains[id]
	return ok && len(d.inFlightVerifiers) > 0
}

func (s *Scheduler) hasInFlightVerifiers() bool {
	for _, d := range s.taskDrains {
		if d != nil && len(d.inFlightVerifiers) > 0 {
			return true
		}
	}
	return false
}

func (s *Scheduler) cleanupTaskDrain(id task.TaskID, d *taskDrainState) {
	if len(d.inFlightStarts) == 0 && len(d.stoppingSessions) == 0 && len(d.inFlightVerifiers) == 0 {
		delete(s.taskDrains, id)
	}
}

func (s *Scheduler) isTaskDraining(id task.TaskID) bool {
	d, ok := s.taskDrains[id]
	return ok && (len(d.inFlightStarts) > 0 || len(d.stoppingSessions) > 0 || len(d.inFlightVerifiers) > 0)
}

func (s *Scheduler) isEvictedGen(id task.TaskID, gen uint64) bool {
	d, ok := s.taskDrains[id]
	return ok && gen <= d.evictedGen
}

func (s *Scheduler) markTaskDrainEvicted(id task.TaskID) {
	if d, exists := s.taskDrains[id]; exists && d.lastSessionGen > d.evictedGen {
		d.evictedGen = d.lastSessionGen
	}
}

func (s *Scheduler) tryScheduleNext() {
	if s.shuttingDown || s.bootstrapMode || s.suppressSchedule || s.cfg.offlineImport {
		return
	}
	s.scheduleRetryPending = false
	pending := s.sortedPendingEntries()
	if len(pending) == 0 {
		return
	}
	maxConcurrent := s.effGlobal.MaxConcurrentDownloads
	reservedSlots := 0
	retryNeeded := false

	for _, entry := range pending {
		if entry.task.State != task.StatePending {
			continue
		}
		stagedRecheckRetry := entry.persistRetry != nil && entry.persistRetry.kind == persistRetryStagedRecheck
		isResumeSeeding := !stagedRecheckRetry && entry.task.CompletedAt.IsSome() && entry.task.Protocol == task.ProtocolBitTorrent
		if s.isTaskDraining(entry.task.ID) || entry.persistRetry != nil || s.hasPendingFileMove(entry.task.ID) {
			if !isResumeSeeding && s.countSlotHolders()+reservedSlots < maxConcurrent {
				reservedSlots++
			}
			continue
		}
		if isResumeSeeding {
			if err := s.applyTransition(entry, &fsm.InputSchedule{ResumeSeeding: true}); err != nil {
				retryNeeded = true
				break
			}
			continue
		}
		if s.countSlotHolders()+reservedSlots >= maxConcurrent {
			continue
		}
		if err := s.applyTransition(entry, &fsm.InputSchedule{}); err != nil {
			retryNeeded = true
			break
		}
	}
	if retryNeeded {
		s.scheduleRetryPending = true
	}
}

func (s *Scheduler) retryPendingSchedule() {
	if s.shuttingDown || s.bootstrapMode || s.suppressSchedule || s.cfg.offlineImport {
		return
	}
	needSchedule := s.scheduleRetryPending
	if s.seedingRetryPending {
		stillDraining, err := s.retrySessionlessSeeding()
		s.seedingRetryPending = stillDraining || err != nil
	}
	if needSchedule {
		s.tryScheduleNext()
	}
}

func (s *Scheduler) retrySessionlessSeeding() (bool, error) {
	var stranded []*taskEntry
	stillDraining := false
	for _, e := range s.tasks {
		if e.task.State != task.StateSeeding || e.session != nil || e.activeSessionGen != 0 {
			continue
		}
		if s.isTaskDraining(e.task.ID) {
			stillDraining = true
			continue
		}
		stranded = append(stranded, e)
	}
	if len(stranded) == 0 {
		return stillDraining, nil
	}
	slices.SortFunc(stranded, compareEntryQueueAsc)
	var errs []error
	for _, e := range stranded {
		if err := s.reconcileRecoveredSeeding(e); err != nil {
			errs = append(errs, err)
		}
	}
	return stillDraining, errors.Join(errs...)
}

func (s *Scheduler) sortedPendingEntries() []*taskEntry {
	var out []*taskEntry
	for _, e := range s.tasks {
		if e.task.State == task.StatePending {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, compareEntryQueueAsc)
	return out
}

func (s *Scheduler) countSlotHolders() int {
	n := 0
	for _, e := range s.tasks {
		if consumesDownloadSlotForEntry(e) {
			n++
		}
	}
	return n
}

func (s *Scheduler) runFlushTimer(_ context.Context) error {
	timer := s.cfg.clock.NewTimer(s.cfg.progressFlushInterval)
	defer timer.Stop()
	for {
		select {
		case <-s.timerCtx.Done():
			return nil
		case <-timer.C():
			if err := s.actor.SendAcquire(s.timerCtx, reqFlushProgress{}); err != nil {
				return nil
			}
			timer.Reset(s.cfg.progressFlushInterval)
		}
	}
}

func (s *Scheduler) flushDirtyProgress(ctx context.Context) error {
	var dirty []*taskEntry
	for _, e := range s.tasks {
		if e.dirtyProgress {
			dirty = append(dirty, e)
		}
	}
	if len(dirty) == 0 {
		return nil
	}
	slices.SortFunc(dirty, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	now := s.cfg.clock.Now()
	updates := make([]ports.ProgressUpdate, 0, len(dirty))
	for _, e := range dirty {
		updates = append(updates, ports.ProgressUpdate{
			ID:        e.task.ID,
			Progress:  e.task.Progress.Clone(),
			UpdatedAt: now,
		})
	}
	if err := s.cfg.repo.BatchUpdateProgress(ctx, updates); err != nil {
		return mapRepoErr(err)
	}
	for _, e := range dirty {
		e.dirtyProgress = false
	}
	if statEv, err := events.NewGlobalStatUpdated(s.nextMeta(), s.computeGlobalStat()); err == nil {
		s.publishEvent(statEv)
	}
	return nil
}

func (s *Scheduler) flushSingleProgress(entry *taskEntry) error {
	if !entry.dirtyProgress {
		return nil
	}
	upd := []ports.ProgressUpdate{{
		ID:        entry.task.ID,
		Progress:  entry.task.Progress.Clone(),
		UpdatedAt: s.cfg.clock.Now(),
	}}
	if err := s.cfg.repo.BatchUpdateProgress(s.persistCtx(), upd); err != nil {
		return mapRepoErr(err)
	}
	entry.dirtyProgress = false
	return nil
}

func (s *Scheduler) persistCtx() context.Context {
	if s.runCtx.Err() == nil {
		return s.runCtx
	}
	return context.Background()
}

func (s *Scheduler) checkDrainComplete() {
	if s.drainWaitCh != nil && !s.drainClosed &&
		s.inFlightStarts == 0 &&
		s.inFlightStops == 0 &&
		s.inFlightFinalizers == 0 &&
		!s.hasInFlightVerifiers() &&
		!s.hasInFlightFileMoves() &&
		!s.hasPendingShutdownPersistRetries() {
		s.drainClosed = true
		close(s.drainWaitCh)
	}
}

func (s *Scheduler) persistRetryInterval() time.Duration {
	if s.cfg.progressFlushInterval > 0 && s.cfg.progressFlushInterval < defaultPersistRetryInterval {
		return s.cfg.progressFlushInterval
	}
	return defaultPersistRetryInterval
}

func (s *Scheduler) hasPendingRetries() bool {
	if len(s.pendingPartCleanups) > 0 {
		return true
	}
	for _, e := range s.tasks {
		if e.persistRetry != nil {
			return true
		}
	}
	return false
}

func (s *Scheduler) hasPendingShutdownPersistRetries() bool {
	for _, e := range s.tasks {
		if e.persistRetry != nil && e.persistRetry.survivesShutdown() {
			return true
		}
	}
	return false
}

func (s *Scheduler) enqueuePersistRetry(entry *taskEntry, state persistRetryState) {
	if entry == nil || state.kind == persistRetryNone {
		return
	}
	cp := state
	cp.finalizeRes = cloneFinalizeResult(state.finalizeRes)
	if entry.persistRetry != nil && entry.persistRetry.kind == state.kind && !entry.persistRetry.startedAt.IsZero() {
		cp.startedAt = entry.persistRetry.startedAt
	} else if s.cfg.clock != nil {
		cp.startedAt = s.cfg.clock.Now()
	}
	entry.persistRetry = &cp
	s.ensureRetryTimer()
}

func (s *Scheduler) buildRuntimeProtectedPartPaths() (map[partPathKey]struct{}, error) {
	if s.cfg.repo == nil || s.runCtx == nil {
		return nil, ErrInvalidConfig
	}
	if err := s.runCtx.Err(); err != nil {
		return nil, err
	}
	errTasks, err := s.cfg.repo.ListTasks(s.runCtx, ports.TaskQuery{
		States: []task.TaskStateKind{task.StateError},
		Order:  ports.TaskOrderQueueAsc,
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return s.buildProtectedPartPaths(errTasks, nil), nil
}

func (s *Scheduler) cleanupOrEnqueueSourceParts(
	id task.TaskID,
	workDir pathalg.LocalDir,
	parts []pathalg.LocalRootedDest,
) {
	if len(parts) == 0 || s.finalizer == nil {
		return
	}
	protected, err := s.buildRuntimeProtectedPartPaths()
	if err != nil {
		s.enqueuePendingPartCleanup(id, workDir, parts)
		return
	}
	unprotected := s.filterUnprotectedParts(workDir, parts, protected)
	if len(unprotected) == 0 {
		delete(s.pendingPartCleanups, id)
		return
	}
	remaining := s.finalizer.cleanupSourcePartsRemaining(workDir, unprotected)
	if len(remaining) == 0 {
		delete(s.pendingPartCleanups, id)
		return
	}
	s.enqueuePendingPartCleanup(id, workDir, remaining)
}

func (s *Scheduler) enqueuePendingPartCleanup(
	id task.TaskID,
	workDir pathalg.LocalDir,
	parts []pathalg.LocalRootedDest,
) {
	if len(parts) == 0 {
		return
	}
	if s.pendingPartCleanups == nil {
		s.pendingPartCleanups = make(map[task.TaskID]pendingPartCleanup)
	}
	if existing, ok := s.pendingPartCleanups[id]; ok && existing.workDir.Equal(workDir) {
		merged := slices.Clone(existing.parts)
		for _, p := range parts {
			if !slices.ContainsFunc(merged, func(cur pathalg.LocalRootedDest) bool { return cur.Equal(p) }) {
				merged = append(merged, p)
			}
		}
		s.pendingPartCleanups[id] = pendingPartCleanup{workDir: workDir, parts: merged}
	} else {
		s.pendingPartCleanups[id] = pendingPartCleanup{
			workDir: workDir,
			parts:   slices.Clone(parts),
		}
	}
	s.ensureRetryTimer()
}

func (s *Scheduler) ensureRetryTimer() {
	if s.retryTimerActive || !s.hasPendingRetries() {
		return
	}
	if s.workerNursery == nil || s.actor == nil || s.cfg.clock == nil || s.runCtx == nil || s.runCtx.Err() != nil {
		return
	}
	s.retryTimerGen++
	gen := s.retryTimerGen
	interval := s.persistRetryInterval()
	retryCtx, retryCancel := context.WithCancel(s.runCtx)
	s.retryTimerActive = true
	s.retryTimerCancel = retryCancel
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer retryCancel()
		timer := s.cfg.clock.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-retryCtx.Done():
			return nil
		case <-timer.C():
			s.actor.SendControl(ctrlRetryPendingOps{gen: gen})
			return nil
		}
	}); err != nil {
		retryCancel()
		s.retryTimerActive = false
		s.retryTimerCancel = nil
	}
}

func (s *Scheduler) stopRetryTimer() {
	s.retryTimerGen++
	if s.retryTimerCancel != nil {
		s.retryTimerCancel()
		s.retryTimerCancel = nil
	}
	s.retryTimerActive = false
}

func (s *Scheduler) handleRetryPendingOps(c ctrlRetryPendingOps) {
	if c.gen != s.retryTimerGen {
		return
	}
	s.retryTimerActive = false
	if s.retryTimerCancel != nil {
		s.retryTimerCancel()
		s.retryTimerCancel = nil
	}
	s.retryFailedPersists()
	s.retryPendingPartCleanups()
	s.checkDrainComplete()
	if s.hasPendingRetries() {
		s.ensureRetryTimer()
	} else {
		s.stopRetryTimer()
	}
}

func (s *Scheduler) retryFailedPersists() {
	var pending []*taskEntry
	for _, e := range s.tasks {
		if e.persistRetry != nil {
			pending = append(pending, e)
		}
	}
	if len(pending) == 0 {
		return
	}
	slices.SortFunc(pending, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	for _, entry := range pending {
		if entry.persistRetry == nil || s.tasks[entry.task.ID] != entry {
			continue
		}
		if s.shuttingDown && !entry.persistRetry.survivesShutdown() {
			entry.persistRetry = nil
			continue
		}
		s.retrySinglePersist(entry)
		if entry.persistRetry != nil && entry.persistRetry.survivesShutdown() && s.shouldAbandonShutdownPersistRetry(entry) {
			isFinalize := entry.persistRetry.isFinalizeRetry()
			entry.persistRetry = nil
			if isFinalize {
				entry.activeFinalizeGen = 0
				s.rejectDeferredControls(entry, ErrSchedulerClosed)
			}
		}
	}
}

func (s *Scheduler) shouldAbandonShutdownPersistRetry(entry *taskEntry) bool {
	if !s.shuttingDown || s.shutdownHasDeadline || s.cfg.clock == nil || entry == nil || entry.persistRetry == nil {
		return false
	}
	anchor := s.shutdownStartedAt
	if entry.persistRetry.startedAt.After(anchor) {
		anchor = entry.persistRetry.startedAt
	}
	return s.cfg.clock.Since(anchor) >= shutdownNoDeadlinePersistCap
}

func (s *Scheduler) retrySinglePersist(entry *taskEntry) {
	retry := *entry.persistRetry
	switch retry.kind {
	case persistRetryStartErr:
		if entry.task.State != task.StateResolving && entry.task.State != task.StateSeeding {
			entry.persistRetry = nil
			return
		}
		_ = s.applyTransition(entry, &fsm.InputFatalError{Code: retry.code, Message: retry.msg})
	case persistRetryDownloadFinished:
		if entry.task.State != task.StateResolving && entry.task.State != task.StateActive && entry.task.State != task.StateSeeding {
			entry.persistRetry = nil
			return
		}
		s.applySessionCompleted(entry, retry.hasVerifyFlag, retry.verifyChecksum)
	case persistRetrySeedingFinished:
		if entry.task.State != task.StateSeeding {
			entry.persistRetry = nil
			return
		}
		_ = s.applyTransition(entry, &fsm.InputSeedingFinished{})
	case persistRetrySessionError:
		if !canRetrySessionTransition(entry.task.State) {
			entry.persistRetry = nil
			return
		}
		_ = s.applyTransition(entry, &fsm.InputFatalError{Code: retry.code, Message: retry.msg})
	case persistRetryVerifyOk:
		if entry.task.State != task.StateVerifying {
			entry.persistRetry = nil
			return
		}
		prev := entry.task.Clone()
		applyRecheckProgress(&entry.task, retry.recheckProgress)
		if err := s.applyTransition(entry, &fsm.InputVerifySucceeded{Outcome: retry.verifyOutcome}); err != nil {
			entry.task = prev
		}
	case persistRetryVerifyFail:
		if entry.task.State != task.StateVerifying {
			entry.persistRetry = nil
			return
		}
		prev := entry.task.Clone()
		applyRecheckProgress(&entry.task, retry.recheckProgress)
		if err := s.applyTransition(entry, &fsm.InputVerifyFailed{Code: retry.code, Message: retry.msg}); err != nil {
			entry.task = prev
		}
	case persistRetryFinalizeOk:
		s.retryFinalizeOk(entry, retry)
	case persistRetryFinalizeFail:
		if entry.task.State != task.StateFinalizing {
			entry.persistRetry = nil
			return
		}
		s.commitFinalizeFailed(entry, retry.code, retry.msg)
	case persistRetryStagedRecheck:
		s.retryStagedRecheck(entry, retry)
	case persistRetryNone:
		entry.persistRetry = nil
	default:
		entry.persistRetry = nil
	}
}

func (s *Scheduler) retryFinalizeOk(entry *taskEntry, retry persistRetryState) {
	if entry.task.State != task.StateFinalizing {
		entry.persistRetry = nil
		return
	}
	if retry.needsStep2Commit {
		if err := s.cfg.repo.UpdateFinalizingPhase(s.runCtx, entry.task.ID, task.FinalizingPhaseCommitted, s.cfg.clock.Now()); err != nil {
			return
		}
		entry.task.FinalizingPhase = task.FinalizingPhaseCommitted
		if entry.persistRetry != nil {
			entry.persistRetry.needsStep2Commit = false
		}
	}
	s.commitFinalizeSucceeded(entry, retry.workDir, retry.seed, retry.finalizeRes)
}

func canRetrySessionTransition(k task.TaskStateKind) bool {
	switch k {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateSeeding:
		return true
	case task.StatePending, task.StateFinalizing, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}

func (s *Scheduler) retryPendingPartCleanups() {
	if len(s.pendingPartCleanups) == 0 || s.finalizer == nil {
		return
	}
	protected, err := s.buildRuntimeProtectedPartPaths()
	if err != nil {
		return
	}
	ids := make([]task.TaskID, 0, len(s.pendingPartCleanups))
	for id := range s.pendingPartCleanups {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		item, ok := s.pendingPartCleanups[id]
		if !ok {
			continue
		}
		unprotected := s.filterUnprotectedParts(item.workDir, item.parts, protected)
		if len(unprotected) == 0 {
			delete(s.pendingPartCleanups, id)
			continue
		}
		remaining := s.finalizer.cleanupSourcePartsRemaining(item.workDir, unprotected)
		if len(remaining) == 0 {
			delete(s.pendingPartCleanups, id)
		} else {
			s.pendingPartCleanups[id] = pendingPartCleanup{workDir: item.workDir, parts: remaining}
		}
	}
}

func consumesDownloadSlot(k task.TaskStateKind) bool {
	switch k {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing:
		return true
	case task.StatePending, task.StateSeeding, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}

func isRunningTransferState(k task.TaskStateKind) bool {
	switch k {
	case task.StateResolving, task.StateActive, task.StateSeeding:
		return true
	case task.StatePending, task.StateVerifying, task.StateFinalizing, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}

func canApplyPauseSnapshot(k task.TaskStateKind) bool {
	switch k {
	case task.StatePending, task.StatePaused, task.StateResolving, task.StateActive:
		return true
	case task.StateVerifying, task.StateFinalizing, task.StateSeeding, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}

func isActiveReportState(k task.TaskStateKind) bool {
	switch k {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
		return true
	case task.StatePending, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}

func isWaitingReportState(k task.TaskStateKind) bool {
	switch k {
	case task.StatePending, task.StatePaused:
		return true
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}

func zeroTransientMetrics(p *task.TaskProgress) {
	p.DownloadSpeed = 0
	p.UploadSpeed = 0
	p.Connections = 0
	p.NumSeeders = 0
	p.FileCompletedLengths = nil
	p.VerifiedLength = 0
}

func compareEntryQueueAsc(a, b *taskEntry) int {
	if c := cmp.Compare(a.task.QueueOrder, b.task.QueueOrder); c != 0 {
		return c
	}
	return cmp.Compare(a.task.ID, b.task.ID)
}
