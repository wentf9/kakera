package scheduler

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) onControl(ctrl schedCtrl) {
	switch c := ctrl.(type) {
	case ctrlBootstrap:
		c.reply <- s.handleBootstrapWithTaxonomy(c.ctx)
	case ctrlPause:
		s.handlePause(c)
	case ctrlPauseAll:
		c.reply <- s.handlePauseAll(c)
	case ctrlUnpause:
		c.reply <- s.handleUnpause(c.gid)
	case ctrlUnpauseAll:
		c.reply <- s.handleUnpauseAll()
	case ctrlCancel:
		s.handleCancel(c)
	case ctrlRemove:
		s.handleRemove(c)
	case ctrlRemoveWithOptions:
		s.handleRemoveWithOptions(c)
	case ctrlRemoveDownloadResult:
		c.reply <- s.handleRemoveDownloadResult(c.ctx, c.gid)
	case ctrlPurgeDownloadResult:
		n, err := s.handlePurgeDownloadResult(c.ctx)
		c.reply <- int64Result{val: n, err: err}
	case ctrlChangePosition:
		pos, err := s.handleChangePosition(c.ctx, c.gid, c.pos, c.how)
		if err == nil {
			s.tryScheduleNext()
		}
		c.reply <- intResult{val: pos, err: err}
	case ctrlChangeOption:
		c.reply <- s.handleChangeOption(c.ctx, c.gid, c.layer)
	case ctrlRecheck:
		c.reply <- s.handleRecheck(c.ctx, c.gid)
	case ctrlReannounce:
		c.reply <- s.handleResolveReannounce(c.ctx, c.gid)
	case ctrlFinishRecording:
		c.reply <- s.handleResolveFinishRecording(c.ctx, c.gid)
	case ctrlRenameTask:
		t, err := s.handleRenameTask(c.ctx, c.gid, c.name)
		c.reply <- taskResult{task: t, err: err}
	case ctrlMoveLocation:
		s.handleMoveLocation(c)
	case ctrlRenamePath:
		s.handleRenamePath(c)
	case ctrlSetFilePriorities:
		c.reply <- s.handleSetFilePriorities(c.ctx, c.gid, c.priorities)
	case ctrlChangeGlobalOption:
		c.reply <- s.handleChangeGlobalOption(c.ctx, c.layer)
	case ctrlUpdateStaticConfig:
		c.reply <- s.handleUpdateStaticConfig(c.upd)
	case ctrlUpdateURIs:
		c.reply <- s.handleUpdateURIs(c.ctx, c.gid, c.uris)
	case ctrlChangeURI:
		delCnt, addCnt, err := s.handleChangeURI(c.ctx, c.gid, c.fileIndex, c.delURIs, c.addURIs, c.position)
		c.reply <- changeURIResult{deleted: delCnt, added: addCnt, err: err}
	case ctrlBeginShutdown:
		c.reply <- s.handleBeginShutdown(c.ctx)
	case ctrlFinalFlush:
		s.retryPendingPartCleanups()
		if !s.hasPendingRetries() {
			s.stopRetryTimer()
		}
		c.reply <- s.flushDirtyProgress(context.WithoutCancel(c.ctx))
	default:
		s.onInternalControl(ctrl)
	}
}

func (s *Scheduler) onInternalControl(ctrl schedCtrl) {
	switch c := ctrl.(type) {
	case ctrlSessionStarted:
		s.handleSessionStarted(c)
	case ctrlSessionMetadata:
		c.reply <- s.handleSessionMetadata(c)
	case ctrlSessionProgress:
		s.handleSessionProgress(c)
	case ctrlSessionStateHint:
		s.handleSessionStateHint(c)
	case ctrlSessionCompleted:
		s.handleSessionCompleted(c)
	case ctrlSessionError:
		s.handleSessionError(c)
	case ctrlSessionStopped:
		s.handleSessionStopped(c)
	case ctrlVerifyProgress:
		s.handleVerifyProgress(c)
	case ctrlVerifyDone:
		s.handleVerifyDone(c)
	case ctrlVerifyExited:
		s.handleVerifyExited(c)
	case ctrlFileDeleteDone:
		s.handleFileDeleteDone(c)
	case ctrlFileMoveDone:
		s.handleFileMoveDone(c)
	case ctrlFinalizePhaseSync:
		s.handleFinalizePhaseSync(c)
	case ctrlFinalizeDone:
		s.handleFinalizeDone(c)
	case ctrlRetryPendingOps:
		s.handleRetryPendingOps(c)
	default:
		s.onTaxonomyControl(ctrl)
	}
}

func (s *Scheduler) onRequest(req schedReq) {
	if s.shuttingDown {
		s.onDrainRequest(req)
		return
	}
	switch r := req.(type) {
	case reqAddURI:
		t, err := s.handleAddURI(r.ctx, r.req)
		r.reply <- taskResult{task: t, err: err}
	case reqAddTorrent:
		t, err := s.handleAddTorrent(r.ctx, r.req)
		r.reply <- taskResult{task: t, err: err}
	case reqPrecheckAddURIs:
		r.reply <- s.handlePrecheckAddURIs(r.ctx, r.reqs)
	case reqGetTask:
		t, err := s.handleGetTask(r.ctx, r.gid)
		r.reply <- taskResult{task: t, err: err}
	case reqTellActive:
		r.reply <- taskListResult{tasks: s.handleTellActive()}
	case reqTellWaiting:
		r.reply <- taskListResult{tasks: s.handleTellWaiting(r.offset, r.num)}
	case reqTellStopped:
		tasks, err := s.handleTellStopped(r.ctx, r.offset, r.num)
		r.reply <- taskListResult{tasks: tasks, err: err}
	case reqGlobalStat:
		r.reply <- globalStatResult{stat: s.computeGlobalStat()}
	case reqGetGlobalOptions:
		r.reply <- globalOptsResult{eff: s.effGlobal, dyn: s.globalDyn.Clone()}
	case reqGetEffectiveGlobalOptions:
		snap, err := s.handleGetEffectiveGlobalOptions()
		r.reply <- globalOptsSnapshotResult{snap: snap, err: err}
	case reqGetEffectiveOptions:
		opts, err := s.handleGetEffectiveOptions(r.ctx, r.gid)
		r.reply <- effectiveOptsResult{opts: opts, err: err}
	case reqGetPeers:
		peers, err := s.handleGetPeers(r.gid)
		r.reply <- peersResult{peers: peers, err: err}
	case reqGetServers:
		servers, err := s.handleGetServers(r.ctx, r.gid)
		r.reply <- serversResult{servers: servers, err: err}
	case reqGetTrackers:
		r.reply <- s.handleGetTrackers(r.ctx, r.gid)
	case reqSearchTasks:
		res, err := s.handleSearchTasks(r.ctx, r.filter)
		r.reply <- searchResult{res: res, err: err}
	case reqStateCounts:
		counts, err := s.handleStateCounts(r.ctx)
		r.reply <- stateCountsResult{counts: counts, err: err}
	case reqFlushProgress:
		_ = s.flushDirtyProgress(s.runCtx)
		if s.scheduleRetryPending || s.seedingRetryPending {
			s.retryPendingSchedule()
		}
		if s.hasPendingRetries() {
			s.retryFailedPersists()
			s.retryPendingPartCleanups()
			if !s.hasPendingRetries() {
				s.stopRetryTimer()
			}
		}
	default:
		s.onTaxonomyRequest(req)
	}
}

func (s *Scheduler) onDrainRequest(req schedReq) {
	switch r := req.(type) {
	case reqAddURI:
		r.reply <- taskResult{err: ErrSchedulerClosed}
	case reqAddTorrent:
		r.reply <- taskResult{err: ErrSchedulerClosed}
	case reqPrecheckAddURIs:
		r.reply <- ErrSchedulerClosed
	case reqGetTask:
		r.reply <- taskResult{err: ErrSchedulerClosed}
	case reqTellActive:
		r.reply <- taskListResult{err: ErrSchedulerClosed}
	case reqTellWaiting:
		r.reply <- taskListResult{err: ErrSchedulerClosed}
	case reqTellStopped:
		r.reply <- taskListResult{err: ErrSchedulerClosed}
	case reqGlobalStat:
		r.reply <- globalStatResult{err: ErrSchedulerClosed}
	case reqGetGlobalOptions:
		r.reply <- globalOptsResult{err: ErrSchedulerClosed}
	case reqGetEffectiveGlobalOptions:
		r.reply <- globalOptsSnapshotResult{err: ErrSchedulerClosed}
	case reqGetEffectiveOptions:
		r.reply <- effectiveOptsResult{err: ErrSchedulerClosed}
	case reqGetPeers:
		r.reply <- peersResult{err: ErrSchedulerClosed}
	case reqGetServers:
		r.reply <- serversResult{err: ErrSchedulerClosed}
	case reqGetTrackers:
		r.reply <- trackerLookupResult{err: ErrSchedulerClosed}
	case reqSearchTasks:
		r.reply <- searchResult{err: ErrSchedulerClosed}
	case reqStateCounts:
		r.reply <- stateCountsResult{err: ErrSchedulerClosed}
	case reqFlushProgress:
	default:
		s.onTaxonomyDrainRequest(req)
	}
}

func (s *Scheduler) applyTransition(entry *taskEntry, input fsm.TaskInput) error {
	return s.applyTransitionWithRecheck(entry, input, nil)
}

func (s *Scheduler) isPendingScheduleBlocked(entry *taskEntry) bool {
	return entry.task.State == task.StatePending &&
		(s.isTaskDraining(entry.task.ID) || entry.persistRetry != nil || s.hasPendingFileMove(entry.task.ID))
}

func (s *Scheduler) applyTransitionWithRecheck(entry *taskEntry, input fsm.TaskInput, prep *manualRecheckPrep) error {
	nextState, effects, fsmEvents, err := fsm.TransitionTask(entry.fsmState, input)
	if err != nil {
		return mapFSMErr(err)
	}

	prevState := entry.fsmState
	prevTask := entry.task.Clone()
	wasTerminal := prevState.IsTerminal()
	wasBlockedPending := s.isPendingScheduleBlocked(entry)

	applyPendingRecheckOnExit(entry, prevState.Kind(), nextState.Kind())

	needSchedule := false
	for _, eff := range effects {
		if dh, ok := eff.(*fsm.EffectDispatchHook); ok &&
			dh.Hook == fsm.HookComplete &&
			prevState.Kind() == task.StateFinalizing &&
			entry.task.Protocol == task.ProtocolBitTorrent {
			s.execDispatchHook(entry, fsm.HookBtComplete)
		}
		execErr, sched := s.executeEffect(entry, eff, prep)
		if execErr != nil {
			entry.fsmState = prevState
			entry.task = prevTask
			return execErr
		}
		if sched {
			needSchedule = true
		}
	}

	entry.fsmState = nextState
	hadPersistRetry := entry.persistRetry != nil
	entry.persistRetry = nil
	if prevState.Kind() == task.StateFinalizing && nextState.Kind() != task.StateFinalizing {
		entry.activeFinalizeGen = 0
		entry.recheckMode = recheckNone
	}
	if prevState.Kind() == task.StateVerifying && nextState.Kind() != task.StateVerifying {
		entry.activeVerifyGen = 0
		if nextState.Kind() != task.StateFinalizing {
			entry.recheckMode = recheckNone
		}
		if entry.verifyCancel != nil {
			entry.verifyCancel()
			entry.verifyCancel = nil
		}
	}
	if hadPersistRetry && !s.hasPendingRetries() {
		s.stopRetryTimer()
	}
	if !fsm.NeedsRecovery(nextState) {
		entry.needsBootReconcile = false
	}
	s.syncTerminalMembership(entry, wasTerminal, nextState.IsTerminal())

	if wasBlockedPending && nextState.Kind() != task.StatePending && !consumesDownloadSlot(nextState.Kind()) {
		needSchedule = true
	}

	s.publishFSMEvents(entry.task.GID, entry.task.Protocol, fsmEvents)

	if needSchedule && !s.bootstrapMode && !s.shuttingDown && !s.suppressSchedule {
		s.tryScheduleNext()
	}
	return nil
}

func (s *Scheduler) syncTerminalMembership(entry *taskEntry, wasTerminal, nowTerminal bool) {
	if !wasTerminal && nowTerminal {
		s.stoppedCount++
		if s.stoppedCount > s.stoppedTotal {
			s.stoppedTotal = s.stoppedCount
		}
		s.markTaskDrainEvicted(entry.task.ID)
		delete(s.tasks, entry.task.ID)
		delete(s.byGID, entry.task.GID)
		return
	}
	if wasTerminal && !nowTerminal {
		if s.stoppedCount > 0 {
			s.stoppedCount--
		}
		s.tasks[entry.task.ID] = entry
		s.byGID[entry.task.GID] = entry.task.ID
	}
}

func (s *Scheduler) executeEffect(entry *taskEntry, eff fsm.TaskEffect, prep *manualRecheckPrep) (error, bool) {
	switch e := eff.(type) {
	case *fsm.EffectPersistState:
		return s.execPersistState(entry, e.State), false
	case *fsm.EffectStartSession:
		s.execStartSession(entry)
		return nil, false
	case *fsm.EffectPauseSession:
		s.execPauseSession(entry, e.Force)
		return nil, false
	case *fsm.EffectCancelSession:
		s.execCancelSession(entry, e.Force)
		return nil, false
	case *fsm.EffectVerifyChecksum:
		s.execVerifyChecksum(entry, prep)
		return nil, false
	case *fsm.EffectFinalizeFiles:
		s.execFinalizeFiles(entry)
		return nil, false
	case *fsm.EffectResetProgress:
		return s.execResetProgress(entry), false
	case *fsm.EffectDispatchHook:
		s.execDispatchHook(entry, e.Hook)
		return nil, false
	case *fsm.EffectScheduleNext:
		return nil, true
	default:
		return fmt.Errorf("%w: unexpected fsm effect %T", ErrIllegalState, eff), false
	}
}

func (s *Scheduler) execPersistState(entry *taskEntry, nextState fsm.TaskState) error {
	now := s.cfg.clock.Now()
	kind := nextState.Kind()
	entry.task.State = kind
	entry.task.UpdatedAt = now

	if es, ok := nextState.(*fsm.ErrorState); ok {
		entry.task.ErrorCode = es.Code()
		entry.task.ErrorMessage = es.Message()
	} else if kind == task.StatePending || kind == task.StateResolving || kind == task.StateVerifying {
		entry.task.ErrorCode = 0
		entry.task.ErrorMessage = ""
	}
	if kind == task.StateResolving {
		entry.task.CompletedAt = algebraic.None[time.Time]()
	}

	switch kind {
	case task.StateCompleted, task.StateSeeding:
		if entry.task.CompletedAt.IsNone() {
			entry.task.CompletedAt = algebraic.Some(now)
		}
		entry.task.FinalizingPhase = task.FinalizingPhaseNone
	case task.StateError, task.StateRemoved:
		entry.task.FinalizingPhase = task.FinalizingPhaseNone
	}

	if !isRunningTransferState(kind) {
		zeroTransientMetrics(&entry.task.Progress)
	} else if kind == task.StateSeeding {
		entry.task.Progress.DownloadSpeed = 0
	}

	if err := s.cfg.repo.UpdateTask(s.persistCtx(), &entry.task); err != nil {
		return mapRepoErr(err)
	}
	entry.dirtyProgress = false
	return nil
}

func (s *Scheduler) execResetProgress(entry *taskEntry) error {
	clearTaskProgressFields(&entry.task)
	entry.task.UpdatedAt = s.cfg.clock.Now()
	if err := s.cfg.repo.UpdateTask(s.persistCtx(), &entry.task); err != nil {
		return mapRepoErr(err)
	}
	entry.dirtyProgress = false
	return nil
}

func (s *Scheduler) execStartSession(entry *taskEntry) {
	if s.cfg.offlineImport {
		return
	}
	s.nextSessionGen++
	gen := s.nextSessionGen
	entry.activeSessionGen = gen
	entry.lastSessionGen = gen
	entry.needsBootReconcile = false
	entry.session = nil
	entry.sessionCancel = nil
	entry.sessionBridge = nil
	entry.pendingOptsUpdate = false
	entry.pendingURIUpdate = false
	entry.pendingFinalized = false

	eff, err := s.resolveTaskOptions(&entry.task)
	if err != nil {
		s.failEntryAsync(entry.task.ID, gen, errCodeUnknown, err)
		return
	}
	eng := s.findEngineForTask(&entry.task)
	if eng == nil {
		s.failEntryAsync(entry.task.ID, gen, errCodeUnknown, fmt.Errorf("%w: protocol %s", ErrUnsupportedProtocol, entry.task.Protocol))
		return
	}

	sessionCtx, sessionCancel := context.WithCancel(s.runCtx)
	bridge := &sessionBridge{
		sched:      s,
		taskID:     entry.task.ID,
		gen:        gen,
		sessionCtx: sessionCtx,
	}
	entry.sessionCancel = sessionCancel
	entry.sessionBridge = bridge

	taskCopy := entry.task.Clone()
	effCopy := eff.Clone()
	id := entry.task.ID

	s.inFlightStarts++
	s.addInFlightStart(id, gen)
	if err := s.workerNursery.Go(func(_ context.Context) error {
		var sess ports.ProtocolSession
		runErr := conc.RunWait(sessionCtx, func(_ context.Context, _ *conc.Nursery) error {
			var startErr error
			sess, startErr = eng.Start(sessionCtx, &taskCopy, effCopy, bridge)
			return startErr
		})
		if !s.actor.SendControl(ctrlSessionStarted{id: id, gen: gen, sess: sess, err: runErr}) {
			if sess != nil {
				_ = conc.RunWait(context.Background(), func(ctx context.Context, _ *conc.Nursery) error {
					return sess.Cancel(ctx)
				})
			}
		}
		return nil
	}); err != nil {
		s.inFlightStarts--
		s.removeInFlightStart(id, gen)
		sessionCancel()
		entry.activeSessionGen = 0
		entry.sessionCancel = nil
		entry.sessionBridge = nil
		s.checkDrainComplete()
	}
}

func (s *Scheduler) execPauseSession(entry *taskEntry, force bool) {
	if entry.dirtyProgress {
		_ = s.flushSingleProgress(entry)
	}
	zeroTransientMetrics(&entry.task.Progress)
	s.cancelVerifier(entry)
	s.stopSessionAsync(entry, true, force)
}

func (s *Scheduler) execCancelSession(entry *taskEntry, force bool) {
	zeroTransientMetrics(&entry.task.Progress)
	s.cancelVerifier(entry)
	s.stopSessionAsync(entry, false, force)
}

func (s *Scheduler) stopSessionAsync(entry *taskEntry, pause, force bool) {
	gen := entry.activeSessionGen
	entry.activeSessionGen = 0
	entry.sessionBridge = nil
	entry.pendingOptsUpdate = false
	entry.pendingURIUpdate = false
	entry.pendingFinalized = false
	sess := entry.session
	sessCancel := entry.sessionCancel
	entry.session = nil
	entry.sessionCancel = nil

	if sess == nil {
		if sessCancel != nil {
			sessCancel()
		}
		return
	}
	s.spawnSessionStop(entry.task.ID, gen, sess, sessCancel, pause, force, s.runCtx)
}

func (s *Scheduler) spawnSessionStop(
	id task.TaskID,
	gen uint64,
	sess ports.ProtocolSession,
	sessCancel context.CancelFunc,
	pause, force bool,
	stopCtx context.Context,
) {
	if gen == 0 {
		s.nextSessionGen++
		gen = s.nextSessionGen
	}
	if force && sessCancel != nil {
		sessCancel()
		sessCancel = nil
	}
	s.inFlightStops++
	s.addStoppingSession(id, gen)
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer func() {
			if sessCancel != nil {
				sessCancel()
			}
		}()
		callCtx := stopCtx
		if callCtx == nil || callCtx.Err() != nil {
			callCtx = context.Background()
		}
		_ = conc.RunWait(callCtx, func(ctx context.Context, _ *conc.Nursery) error {
			if pause {
				return sess.Pause(ctx)
			}
			return sess.Cancel(ctx)
		})
		var snap task.TaskProgress
		hasSnap := false
		if pause {
			snap = sess.Snapshot()
			if snap.Validate() == nil {
				hasSnap = true
			}
		}
		s.actor.SendControl(ctrlSessionStopped{id: id, gen: gen, hasSnapshot: hasSnap, snap: snap})
		return nil
	}); err != nil {
		s.inFlightStops--
		s.removeStoppingSession(id, gen)
		if sessCancel != nil {
			sessCancel()
		}
		if sess != nil {
			_ = conc.RunWait(context.Background(), func(ctx context.Context, _ *conc.Nursery) error {
				return sess.Cancel(ctx)
			})
		}
		s.checkDrainComplete()
	}
}

func (s *Scheduler) cancelVerifier(entry *taskEntry) {
	entry.activeVerifyGen = 0
	entry.task.Progress.VerifiedLength = 0
	if entry.task.State == task.StateVerifying {
		entry.recheckMode = recheckNone
	}
	if entry.verifyCancel != nil {
		entry.verifyCancel()
		entry.verifyCancel = nil
	}
}

func (s *Scheduler) execVerifyChecksum(entry *taskEntry, prep *manualRecheckPrep) {
	if entry.recheckMode != recheckNone {
		s.execManualRecheck(entry, prep)
		return
	}
	entry.needsBootReconcile = false
	entry.task.Progress.VerifiedLength = 0
	eff, err := s.resolveTaskOptions(&entry.task)
	if err != nil {
		s.nextOpGen++
		gen := s.nextOpGen
		entry.activeVerifyGen = gen
		s.actor.SendControl(ctrlVerifyDone{id: entry.task.ID, gen: gen, err: err})
		return
	}
	cs, hasCS := eff.Checksum.Get()
	if !hasCS {
		s.nextOpGen++
		gen := s.nextOpGen
		entry.activeVerifyGen = gen
		s.actor.SendControl(ctrlVerifyDone{id: entry.task.ID, gen: gen, err: nil})
		return
	}

	s.nextOpGen++
	gen := s.nextOpGen
	verifyCtx, verifyCancel := context.WithCancel(s.runCtx)
	entry.activeVerifyGen = gen
	entry.verifyCancel = verifyCancel

	taskCopy := entry.task.Clone()
	id := entry.task.ID
	gate := &verifyProgressGate{}
	s.addInFlightVerifier(id, gen)
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer s.actor.SendControl(ctrlVerifyExited{id: id, gen: gen})
		defer verifyCancel()
		vErr := conc.RunWait(verifyCtx, func(ctx context.Context, _ *conc.Nursery) error {
			return VerifyTaskChecksumWithProgress(ctx, s.cfg.fs, s.cfg.partSuffix, &taskCopy, cs, func(verified int64) {
				if ctx.Err() == nil && gate.report(verified) {
					s.actor.SendControl(ctrlVerifyProgress{id: id, gen: gen, gate: gate})
				}
			})
		})
		s.actor.SendControl(ctrlVerifyDone{id: id, gen: gen, err: vErr})
		return nil
	}); err != nil {
		s.removeInFlightVerifier(id, gen)
		verifyCancel()
		entry.activeVerifyGen = 0
		entry.verifyCancel = nil
		s.checkDrainComplete()
	}
}

func (s *Scheduler) execFinalizeFiles(entry *taskEntry) {
	if entry.task.Protocol != task.ProtocolBitTorrent {
		entry.activeSessionGen = 0
		entry.sessionBridge = nil
		if entry.sessionCancel != nil {
			entry.sessionCancel()
			entry.sessionCancel = nil
		}
		entry.session = nil
	}

	s.nextOpGen++
	gen := s.nextOpGen
	entry.activeFinalizeGen = gen
	entry.needsBootReconcile = false
	s.inFlightFinalizers++

	eff, err := s.resolveTaskOptions(&entry.task)
	if err != nil {
		if !s.actor.SendControl(ctrlFinalizeDone{id: entry.task.ID, gen: gen, err: err}) {
			s.inFlightFinalizers--
			entry.activeFinalizeGen = 0
			s.finalizer.ReleaseTaskSlots(entry.task.ID)
			s.checkDrainComplete()
		}
		return
	}

	taskCopy := entry.task.Clone()
	effCopy := eff.Clone()
	id := entry.task.ID
	if err := s.workerNursery.Go(func(_ context.Context) error {
		var res FinalizeResult
		finErr := conc.RunWait(s.runCtx, func(ctx context.Context, _ *conc.Nursery) error {
			var fErr error
			res, fErr = s.finalizer.finalizeForScheduler(ctx, &taskCopy, effCopy, func(files []task.TaskFile, phase task.FinalizingPhase) {
				s.actor.SendControl(ctrlFinalizePhaseSync{
					id:    id,
					gen:   gen,
					files: files,
					phase: phase,
				})
			})
			return fErr
		})
		s.actor.SendControl(ctrlFinalizeDone{id: id, gen: gen, res: res, err: finErr})
		return nil
	}); err != nil {
		s.inFlightFinalizers--
		entry.activeFinalizeGen = 0
		s.finalizer.ReleaseTaskSlots(entry.task.ID)
		s.checkDrainComplete()
	}
}

func (s *Scheduler) execDispatchHook(entry *taskEntry, hook fsm.HookKind) {
	if s.cfg.hooks == nil || !hook.IsValid() {
		return
	}
	ev := ports.HookEvent{
		Hook:         hook,
		TaskID:       entry.task.ID,
		GID:          entry.task.GID,
		Name:         entry.task.Name,
		Category:     entry.task.Category,
		Tags:         slices.Clone(entry.task.Tags),
		TargetDir:    entry.task.TargetDir,
		Files:        slices.Clone(entry.task.Files),
		ErrorCode:    entry.task.ErrorCode,
		ErrorMessage: redact.Text(entry.task.ErrorMessage),
		OccurredAt:   s.cfg.clock.Now(),
	}.Redacted()
	_ = s.cfg.hooks.Dispatch(s.persistCtx(), ev)
}

func (s *Scheduler) failEntryAsync(id task.TaskID, gen uint64, code int, err error) {
	s.actor.SendControl(ctrlSessionError{id: id, gen: gen, code: code, err: err})
}

func (s *Scheduler) publishFSMEvents(gid task.GID, protocol task.Protocol, fsmEvents []fsm.TaskEvent) {
	for _, ev := range fsmEvents {
		switch e := ev.(type) {
		case *fsm.EventStateChanged:
			var (
				out *events.TaskStateChanged
				err error
			)
			if protocol.IsValid() {
				out, err = events.NewTaskStateChangedWithProtocol(s.nextMeta(), gid, e.From, e.To, protocol)
			} else {
				out, err = events.NewTaskStateChanged(s.nextMeta(), gid, e.From, e.To)
			}
			if err == nil {
				s.publishEvent(out)
			}
		case *fsm.EventCompleted:
			if out, err := events.NewTaskCompleted(s.nextMeta(), gid); err == nil {
				s.publishEvent(out)
			}
		case *fsm.EventErrored:
			if out, err := events.NewTaskErrored(s.nextMeta(), gid, e.Code, e.Message); err == nil {
				s.publishEvent(out)
			}
		case *fsm.EventRemoved:
			if out, err := events.NewTaskRemoved(s.nextMeta(), gid); err == nil {
				s.publishEvent(out)
			}
		default:
			panic(fmt.Sprintf("scheduler: unexpected fsm event %T", ev))
		}
	}
}
