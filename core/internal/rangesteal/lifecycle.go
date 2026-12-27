package rangesteal

import (
	"context"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const streamResetPending int64 = -1

func (s *Session) runSession(runCtx context.Context) error {
	defer close(s.doneCh)

	wn, err := conc.NewNursery(runCtx)
	if err != nil {
		s.emitUnexpectedError(runCtx, err)
		return nil
	}
	s.workerNursery = wn
	if err := wn.Go(s.runTimers); err != nil {
		_ = wn.Close()
		s.emitUnexpectedError(runCtx, err)
		return nil
	}

	actorErr := s.actor.Run(wn.Context())
	s.stopPauseFlushBridge()
	workerErr := wn.Close()
	sinkErr := s.closeSinkFinal()

	if s.priorProgressWiped.Load() && !s.metaResolved.Load() {
		s.resetProbedProgress()
	}
	s.finalizeOutcome(runCtx, actorErr, workerErr, sinkErr)
	s.publishSnapshot(true)
	s.emitTerminalCallbacks()
	return nil
}

func (s *Session) runTimers(ctx context.Context) error {
	progTimer := s.engine.clock.NewTimer(s.engine.cfg.ProgressInterval)
	defer progTimer.Stop()
	watchTimer := s.engine.clock.NewTimer(s.engine.cfg.WatchdogInterval)
	defer watchTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.progressNotifyCh:
			if s.metaResolved.Load() && !s.stopRequested.Load() {
				s.cb.OnProgress(s.Snapshot())
			}
		case <-progTimer.C():
			if s.metaResolved.Load() && !s.stopRequested.Load() {
				s.actor.SendControl(&ctrlCheckpointTick{})
				s.cb.OnProgress(s.Snapshot())
			}
			progTimer.Reset(s.engine.cfg.ProgressInterval)
		case <-watchTimer.C():
			s.actor.SendControl(&ctrlWatchdogTick{})
			watchTimer.Reset(s.engine.cfg.WatchdogInterval)
		}
	}
}

func (s *Session) closeSinkFinal() error {
	if s.sink == nil {
		return nil
	}
	sink := s.sink
	s.sink = nil
	return sink.Close()
}

func (s *Session) finalizeOutcome(runCtx context.Context, actorErr, workerErr, sinkErr error) {
	if s.outcome == outcomeCompleted && sinkErr != nil {
		s.outcome = outcomeError
		s.termCode = errorCodeFor(sinkErr)
		s.termErr = sinkErr
		return
	}
	if s.outcome != outcomeNone {
		return
	}
	if workerErr != nil {
		s.outcome = outcomeError
		s.termCode = errorCodeFor(workerErr)
		s.termErr = workerErr
		return
	}
	if actorErr != nil && !s.stopRequested.Load() && runCtx.Err() == nil {
		s.outcome = outcomeError
		s.termCode = errorCodeFor(actorErr)
		s.termErr = actorErr
	}
}

func (s *Session) emitTerminalCallbacks() {
	switch s.outcome {
	case outcomeCompleted:
		s.cb.OnProgress(s.Snapshot())
		s.cb.OnCompleted()
	case outcomeError:
		if (s.metaResolved.Load() && !s.durableSegments.IsEmpty()) || s.priorProgressWiped.Load() {
			s.cb.OnProgress(s.Snapshot())
		}
		s.cb.OnError(s.termCode, s.termErr)
	case outcomePaused, outcomeCanceled, outcomeNone:
	}
}

func (s *Session) emitUnexpectedError(runCtx context.Context, err error) {
	if s.stopRequested.Load() || runCtx.Err() != nil {
		return
	}
	s.publishSnapshot(true)
	s.cb.OnError(errorCodeFor(err), err)
}

func (s *Session) startCompletionFlush() {
	if s.flushingInFlight || s.workerNursery == nil {
		return
	}
	if s.sink == nil {
		s.completeSession()
		return
	}
	s.phase = phaseFlushing
	s.flushingInFlight = true
	s.flushGen++
	gen := s.flushGen
	flushCtx, flushCancel := context.WithCancel(s.workerNursery.Context())
	s.flushCancel = flushCancel
	sink := s.sink
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer flushCancel()
		err := sink.FlushAndSync(flushCtx)
		s.actor.SendControl(&ctrlFlushDone{gen: gen, err: err})
		return nil
	}); err != nil {
		flushCancel()
		s.flushingInFlight = false
		s.flushCancel = nil
		s.abortWithError(err)
	}
}

func (s *Session) startCheckpointSync() {
	if s.syncInFlight || s.sink == nil || s.workerNursery == nil {
		return
	}
	s.syncInFlight = true
	s.syncGen++
	gen := s.syncGen
	cand := s.flushedSegments
	syncCtx, syncCancel := context.WithCancel(s.workerNursery.Context())
	s.syncCancel = syncCancel
	sink := s.sink
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer syncCancel()
		err := sink.Sync(syncCtx)
		s.actor.SendControl(&ctrlAckDurable{gen: gen, segments: cand, err: err})
		return nil
	}); err != nil {
		syncCancel()
		s.syncInFlight = false
		s.syncCancel = nil
	}
}

func (s *Session) cancelCheckpointSync() {
	if s.syncCancel != nil {
		s.syncCancel()
		s.syncCancel = nil
	}
}

func (s *Session) maybeStartTerminalFlush() {
	if (s.phase != phasePausing && s.phase != phaseErrorFlushing) || s.terminalFlushStarted {
		return
	}
	if s.probeActive || s.mirrorProbesInFlight > 0 || len(s.liveWorkers) > 0 || s.flushingInFlight || s.syncInFlight {
		return
	}
	s.terminalFlushStarted = true
	if s.sink == nil || s.workerNursery == nil {
		s.phase = phaseStopping
		s.publishSnapshot(true)
		s.actor.Stop()
		return
	}
	s.flushingInFlight = true
	baseCtx := s.workerNursery.Context()
	if s.phase == phasePausing && s.pauseCtx != nil {
		baseCtx = s.pauseCtx
	}
	flushCtx, flushCancel := context.WithCancel(baseCtx)
	stopBridge := context.AfterFunc(s.workerNursery.Context(), flushCancel)
	s.flushCancel = flushCancel
	sink := s.sink
	if err := s.workerNursery.Go(func(_ context.Context) error {
		defer stopBridge()
		defer flushCancel()
		err := sink.FlushAndSync(flushCtx)
		s.actor.SendControl(&ctrlPauseFlushDone{err: err})
		return nil
	}); err != nil {
		stopBridge()
		flushCancel()
		s.flushingInFlight = false
		s.flushCancel = nil
		s.phase = phaseStopping
		s.publishSnapshot(true)
		s.actor.Stop()
	}
}

func (s *Session) cancelRetryTimer() {
	s.retryGen++
	s.waitingRetry = false
	if s.retryCancel != nil {
		s.retryCancel()
		s.retryCancel = nil
	}
}

func (s *Session) cancelProbeAndRetry() {
	s.reprobeRequested = false
	if s.probeCancel != nil {
		s.probeCancel()
		s.probeCancel = nil
	}
	s.cancelMirrorProbes()
	s.cancelRetryTimer()
}

func (s *Session) ensureMirrorProbeCtx() context.Context {
	if s.mirrorProbeCtx == nil || s.mirrorProbeCtx.Err() != nil {
		s.mirrorProbeCtx, s.mirrorProbeCancel = context.WithCancel(s.workerNursery.Context())
	}
	return s.mirrorProbeCtx
}

func (s *Session) isRunCanceled() bool {
	if s.workerNursery == nil {
		return false
	}
	select {
	case <-s.workerNursery.Context().Done():
		return true
	default:
		return false
	}
}

func (s *Session) stopOnRunCanceled() {
	if s.phase == phaseStopping || s.phase == phasePausing || s.phase == phaseErrorFlushing {
		return
	}
	s.phase = phaseStopping
	s.cancelAllInFlight()
	s.publishSnapshot(true)
	s.actor.Stop()
}

func (s *Session) nonRangedResetPending() bool {
	return !s.rangedMode && !s.streamEOF && s.streamEOFSize == streamResetPending
}

func (s *Session) ensureNonRangedSinkClean() bool {
	if !s.nonRangedResetPending() {
		return true
	}
	if s.syncInFlight {
		s.cancelCheckpointSync()
		return false
	}
	if s.sink != nil {
		s.startNonRangedSinkReset()
		return false
	}
	if len(s.liveWorkers) > 0 {
		return false
	}
	s.flushedSegments = interval.Empty()
	s.durableSegments = interval.Empty()
	s.streamEOFSize = 0
	return true
}

func (s *Session) markNonRangedDirty(bytesRead int64) {
	if s.rangedMode {
		return
	}
	s.streamEOF = false
	if bytesRead > 0 || !s.flushedSegments.IsEmpty() || !s.durableSegments.IsEmpty() {
		s.streamEOFSize = streamResetPending
	} else {
		s.streamEOFSize = 0
	}
}

func (s *Session) handleSinkResetDone(msg *ctrlSinkResetDone) {
	if msg == nil {
		return
	}
	delete(s.liveWorkers, msg.workerID)
	if s.phase == phaseStopping {
		closeSinkBestEffort(msg.sink)
		return
	}
	if s.phase == phasePausing || s.phase == phaseErrorFlushing {
		closeSinkBestEffort(msg.sink)
		s.maybeStartTerminalFlush()
		return
	}
	if s.isRunCanceled() {
		closeSinkBestEffort(msg.sink)
		s.stopOnRunCanceled()
		return
	}
	if msg.err != nil {
		closeSinkBestEffort(msg.sink)
		s.abortWithError(msg.err)
		return
	}
	s.sink = msg.sink
	s.flushedSegments = interval.Empty()
	s.durableSegments = interval.Empty()
	s.streamEOF = false
	s.streamEOFSize = 0
	s.seqPending = true
	s.publishSnapshot(false)
	s.scheduleNext()
}

func (s *Session) verifyCompletionAfterFlush() {
	if s.totalLength == 0 {
		s.durableSegments = s.flushedSegments
		s.completeSession()
		return
	}
	if s.totalLength == task.UnknownLength {
		finalLen := s.streamEOFSize
		if (finalLen == 0 && s.flushedSegments.IsEmpty() && s.flushedSegments.TotalCovered() == 0) ||
			(finalLen > 0 && s.flushedSegments.TotalCovered() == finalLen && s.flushedSegments.ContainsRange(0, finalLen)) {
			s.durableSegments = s.flushedSegments
			s.totalLength = finalLen
			s.completeSession()
			return
		}
		s.abortWithError(ErrFlushIncomplete)
		return
	}
	s.durableSegments = s.flushedSegments
	missing := s.flushedSegments.Missing(s.totalLength)
	if len(missing) == 0 && s.flushedSegments.TotalCovered() == s.totalLength && s.flushedSegments.ContainsRange(0, s.totalLength) {
		s.completeSession()
		return
	}
	s.publishSnapshot(false)
	covered := s.flushedSegments.TotalCovered()
	if covered <= s.lastFlushCovered {
		s.incompleteFlushRepeats++
	} else {
		s.lastFlushCovered = covered
		s.incompleteFlushRepeats = 0
	}
	if s.incompleteFlushRepeats >= maxIncompleteFlushes {
		s.abortWithError(ErrFlushIncomplete)
		return
	}
	s.phase = phaseTransferring
	if s.rangedMode {
		for _, r := range missing {
			s.pendingQueue = enqueueCoalescedPending(s.pendingQueue, r)
		}
	} else {
		s.seqPending = true
		s.markNonRangedDirty(0)
	}
	s.scheduleNext()
}

func (s *Session) startNonRangedSinkReset() {
	if s.sink == nil || s.workerNursery == nil {
		return
	}
	oldSink := s.sink
	s.sink = nil
	s.flushedSegments = interval.Empty()
	s.durableSegments = interval.Empty()
	s.publishSnapshot(false)

	s.nextWorkerID++
	workerID := s.nextWorkerID
	s.liveWorkers[workerID] = struct{}{}

	workDir := s.workDir
	partDest := s.partDest
	totalLength := s.totalLength
	resetCtx := s.workerNursery.Context()
	if err := s.workerNursery.Go(func(_ context.Context) error {
		closeSinkBestEffort(oldSink)
		if s.stopRequested.Load() || resetCtx.Err() != nil {
			s.actor.SendControl(&ctrlSinkResetDone{workerID: workerID, err: context.Canceled})
			return nil
		}
		if rmErr := s.engine.fs.WithRoot(workDir, func(root ports.RootHandle) error {
			return removeIfPresent(root, partDest)
		}); rmErr != nil {
			s.actor.SendControl(&ctrlSinkResetDone{workerID: workerID, err: rmErr})
			return nil
		}
		if s.stopRequested.Load() || resetCtx.Err() != nil {
			s.actor.SendControl(&ctrlSinkResetDone{workerID: workerID, err: context.Canceled})
			return nil
		}
		newSink, openErr := s.engine.sinkFactory.OpenSink(resetCtx, ports.DiskSinkConfig{
			Dir:          workDir,
			Dest:         partDest,
			TotalLength:  totalLength,
			Preallocate:  totalLength > 0,
			OnAckFlushed: s.onAckFlushed,
		})
		if openErr != nil {
			s.actor.SendControl(&ctrlSinkResetDone{workerID: workerID, err: openErr})
			return nil
		}
		if !s.actor.SendControl(&ctrlSinkResetDone{workerID: workerID, sink: newSink}) {
			closeSinkBestEffort(newSink)
		}
		return nil
	}); err != nil {
		delete(s.liveWorkers, workerID)
		s.sink = oldSink
		s.abortWithError(err)
	}
}

func (s *Session) cancelMirrorProbes() {
	if s.mirrors != nil {
		s.mirrors.bumpProbeGen()
	}
	if s.mirrorProbeCancel != nil {
		s.mirrorProbeCancel()
		s.mirrorProbeCancel = nil
	}
	s.mirrorProbeCtx = nil
}

func (s *Session) cancelActiveWorkers() {
	for _, id := range s.sortedActiveWorkerIDs() {
		w := s.activeWorkers[id]
		if w != nil && w.cancel != nil {
			w.cancel()
		}
	}
}

func (s *Session) bridgePauseCtxToInFlightFlush() {
	s.stopPauseFlushBridge()
	if s.pauseCtx == nil || s.flushCancel == nil {
		return
	}
	cancelFlush := s.flushCancel
	s.pauseFlushBridgeStop = context.AfterFunc(s.pauseCtx, cancelFlush)
}

func (s *Session) stopPauseFlushBridge() {
	if s.pauseFlushBridgeStop != nil {
		s.pauseFlushBridgeStop()
		s.pauseFlushBridgeStop = nil
	}
}

func (s *Session) cancelAllInFlight() {
	s.stopPauseFlushBridge()
	s.cancelProbeAndRetry()
	s.cancelActiveWorkers()
	s.cancelCheckpointSync()
	if s.flushCancel != nil {
		s.flushCancel()
		s.flushCancel = nil
	}
}
