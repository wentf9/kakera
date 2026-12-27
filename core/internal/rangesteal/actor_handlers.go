package rangesteal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Session) handleControl(ctrl actorCtrl) {
	switch msg := ctrl.(type) {
	case *ctrlStart:
		s.handleStart()
	case *ctrlProbeDone:
		s.handleProbeDone(msg)
	case *ctrlMirrorProbed:
		s.handleMirrorProbed(msg)
	case *ctrlSinkResetDone:
		s.handleSinkResetDone(msg)
	case *ctrlAckFlushed:
		s.handleAckFlushed(msg)
	case *ctrlSliceDone:
		s.handleSliceDone(msg)
	case *ctrlWorkerExit:
		s.handleWorkerExit(msg)
	case *ctrlFlushDone:
		s.handleFlushDone(msg)
	case *ctrlPauseFlushDone:
		s.handlePauseFlushDone(msg)
	case *ctrlWatchdogTick:
		s.handleWatchdogTick()
	case *ctrlCheckpointTick:
		s.handleCheckpointTick()
	case *ctrlAckDurable:
		s.handleAckDurable(msg)
	case *ctrlRetryWakeup:
		s.handleRetryWakeup(msg)
	case *ctrlUpdateOptions:
		s.handleUpdateOptions(msg)
	case *ctrlStop:
		s.handleStop(msg)
	default:
		s.abortWithError(fmt.Errorf("%w: unexpected control message %T", ports.ErrInvalidArgument, ctrl))
	}
}

func (s *Session) handleStart() {
	if s.phase != 0 || s.stopRequested.Load() {
		return
	}
	s.phase = phaseProbing
	s.launchProbe()
}

func (s *Session) handleAckFlushed(msg *ctrlAckFlushed) {
	if msg == nil || s.phase == phaseStopping || s.nonRangedResetPending() || msg.offset < 0 || msg.length <= 0 {
		return
	}
	var end int64
	if msg.length > math.MaxInt64-msg.offset {
		end = math.MaxInt64
	} else {
		end = msg.offset + msg.length
	}
	if s.totalLength >= 0 {
		if msg.offset >= s.totalLength {
			return
		}
		if end > s.totalLength {
			end = s.totalLength
		}
	}
	if end <= msg.offset {
		return
	}
	prevCovered := s.flushedSegments.TotalCovered()
	next, err := s.flushedSegments.Add(msg.offset, end)
	if err != nil {
		return
	}
	s.flushedSegments = next
	reschedule := false
	if s.rangedMode && s.flushedSegments.TotalCovered() > prevCovered {
		reschedule = s.mirrors.isExhausted(s.opts.MaxTries)
		s.mirrors.resetSessionTransient()
	}
	if s.flushedSegments.TotalCovered() > s.lastFlushCovered {
		s.incompleteFlushRepeats = 0
	}
	s.publishSnapshot(false)
	if reschedule && s.phase == phaseTransferring {
		s.scheduleNext()
	}
}

func (s *Session) handleProbeDone(msg *ctrlProbeDone) {
	if msg == nil {
		return
	}
	if msg.probeGen != s.probeGen {
		closeSinkBestEffort(msg.sink)
		return
	}
	s.probeActive = false
	s.probeCancel = nil
	if msg.partWiped {
		s.resetProbedProgress()
	}

	if s.phase == phaseStopping {
		closeSinkBestEffort(msg.sink)
		return
	}
	if s.phase == phasePausing || s.phase == phaseErrorFlushing {
		if msg.sink != nil && s.sink == nil {
			s.sink = msg.sink
		} else {
			closeSinkBestEffort(msg.sink)
		}
		s.maybeStartTerminalFlush()
		return
	}
	if s.isRunCanceled() {
		closeSinkBestEffort(msg.sink)
		s.stopOnRunCanceled()
		return
	}
	if s.reprobeRequested || msg.mirrorGen != s.mirrors.gen {
		closeSinkBestEffort(msg.sink)
		s.reprobeRequested = false
		s.launchProbe()
		return
	}
	if msg.err != nil {
		if len(msg.probeOutcomes) > 0 {
			s.mirrors.applyProbeOutcomes(msg.probeOutcomes, -1, s.engine.clock.Now(), s.opts.RetryWait.Std(), msg.mirrorGen)
			s.publishServerEntries()
		}
		closeSinkBestEffort(msg.sink)
		s.abortWithError(msg.err)
		return
	}
	s.enterTransferPhase(msg)
}

func (s *Session) resetProbedProgress() {
	s.priorProgressWiped.Store(true)
	s.task.Progress.Segments = interval.Empty()
	s.task.Progress.CompletedLength = 0
	s.task.Progress.ETag = ""
	s.task.Progress.LastModified = ""
	s.task.Progress.AcceptRanges = false
	s.task.Progress.TotalLength = task.UnknownLength
	for i := range s.task.Files {
		s.task.Files[i].CompletedLength = 0
	}
	s.meta = ports.ResourceMeta{}
	s.flushedSegments = interval.Empty()
	s.durableSegments = interval.Empty()
	s.totalLength = task.UnknownLength
	s.publishSnapshot(false)
}

func (s *Session) enterTransferPhase(msg *ctrlProbeDone) {
	s.meta = msg.meta
	s.targetDest = msg.targetDest
	s.partDest = msg.partDest
	s.totalLength = msg.meta.ContentLength
	s.rangedMode = msg.meta.AcceptRanges && msg.meta.ContentLength > 0
	s.sink = msg.sink
	s.flushedSegments = msg.initialSegs
	s.durableSegments = msg.initialSegs
	s.fetchOpts = buildFetchOptions(s.opts, s.meta.ETag, s.meta.LastModified, s.totalLength)
	s.mirrors.applyProbeOutcomes(msg.probeOutcomes, msg.primaryIdx, s.engine.clock.Now(), s.opts.RetryWait.Std(), msg.mirrorGen)
	s.publishServerEntries()
	s.phase = phaseTransferring
	s.publishSnapshot(false)
	s.metaResolved.Store(true)

	if s.totalLength == 0 {
		s.startCompletionFlush()
		return
	}
	if s.rangedMode {
		s.pendingQueue = s.flushedSegments.Missing(s.totalLength)
		s.scheduleNext()
		return
	}
	s.seqPending = true
	s.scheduleNext()
}

func (s *Session) handleRequest(req actorReq) {
	req.reply <- s.allocateSliceForWorker(req.workerID)
}

func (s *Session) handleDrainRequest(req actorReq) {
	req.reply <- sliceGrant{stop: true}
}

func (s *Session) allocateSliceForWorker(workerID int) sliceGrant {
	if s.phase != phaseTransferring || s.sink == nil || s.nonRangedResetPending() || len(s.activeWorkers) >= s.effectiveMaxWorkers() || !s.hasAssignableWork() {
		return sliceGrant{stop: true}
	}
	now := s.engine.clock.Now()
	sel, probing, waitDur, err := s.mirrors.selectForWorker(now, s.opts.MaxTries)
	if err != nil {
		if len(s.activeWorkers) == 0 {
			s.abortWithError(err)
		}
		return sliceGrant{stop: true}
	}
	if sel.idx < 0 {
		if probing {
			s.maybeProbeReadyMirrors(now)
			if (waitDur > 0 || s.mirrorProbesInFlight == 0) && len(s.activeWorkers) == 0 {
				s.scheduleRetryTimer(waitDur)
			}
			return sliceGrant{stop: true}
		}
		s.scheduleRetryTimer(waitDur)
		return sliceGrant{stop: true}
	}

	slice, ok := s.claimNextSlice()
	if !ok {
		s.mirrors.releaseInFlight(sel.idx, sel.gen)
		return sliceGrant{stop: true}
	}

	sliceCtx, sliceCancel := context.WithCancel(s.workerNursery.Context())
	wEWMA := limiter.NewEWMA(s.engine.clock, workerEWMAWindow(s.engine.cfg.SlowGracePeriod))
	s.activeWorkers[workerID] = &workerState{
		id:             workerID,
		slice:          slice,
		mirrorIdx:      sel.idx,
		mirrorGen:      sel.gen,
		cancel:         sliceCancel,
		ewma:           wEWMA,
		startedAt:      now,
		lastProgressAt: now,
		lastCursor:     slice.Start,
	}
	s.publishSnapshot(false)
	s.maybeSpawnWorkers(now)

	fetchOpts := s.fetchOpts.Clone()
	fetchOpts.ExpectedETag = sel.etag
	fetchOpts.ExpectedLastModified = sel.lastModified
	fetchOpts.ExpectedTotalLength = max(s.totalLength, 0)

	return sliceGrant{
		rangedMode:  s.rangedMode,
		knownTotal:  s.totalLength,
		slice:       slice,
		uri:         sel.uri,
		mirrorIdx:   sel.idx,
		mirrorGen:   sel.gen,
		mirrorEWMA:  sel.ewma,
		mirrorBytes: sel.bytesObserved,
		fetchOpts:   fetchOpts,
		sliceCtx:    sliceCtx,
		sink:        s.sink,
		ewma:        wEWMA,
	}
}

func (s *Session) claimNextSlice() (*ActiveSlice, bool) {
	if !s.rangedMode {
		if !s.seqPending {
			return nil, false
		}
		s.seqPending = false
		s.nextSliceID++
		return newActiveSlice(s.nextSliceID, 0, s.totalLength), true
	}
	if r, nextQ, ok := popPending(s.pendingQueue); ok {
		s.pendingQueue = nextQ
		s.nextSliceID++
		return newActiveSlice(s.nextSliceID, r.Start, r.End), true
	}
	if stolen, ok := stealFromActive(s.activeWorkers, s.minSplitSize); ok {
		s.nextSliceID++
		return newActiveSlice(s.nextSliceID, stolen.Start, stolen.End), true
	}
	return nil, false
}

func (s *Session) handleSliceDone(msg *ctrlSliceDone) {
	if msg == nil {
		return
	}
	w, exists := s.activeWorkers[msg.workerID]
	if exists {
		w.cancel()
		delete(s.activeWorkers, msg.workerID)
	}
	s.mirrors.releaseInFlight(msg.mirrorIdx, msg.mirrorGen)

	if s.phase == phaseStopping {
		return
	}
	if s.phase == phasePausing || s.phase == phaseErrorFlushing {
		s.publishSnapshot(false)
		return
	}
	if s.isRunCanceled() {
		s.stopOnRunCanceled()
		return
	}
	if msg.diskErr {
		s.abortWithError(msg.err)
		return
	}
	if errors.Is(msg.err, ports.ErrSourceChanged) && (!exists || !w.evicted) && msg.mirrorGen == s.mirrors.gen {
		s.recycleSliceRemainder(msg.slice)
		s.markNonRangedDirty(msg.bytesRead)
		now := s.engine.clock.Now()
		if s.mirrors.recordFailure(msg.mirrorIdx, msg.mirrorGen, msg.err, now, s.opts.RetryWait.Std(), false) {
			s.publishServerEntries()
		}
		if !s.mirrors.hasViableMirror() {
			s.abortWithError(s.mirrors.terminalDeadError())
			return
		}
		s.evictWorkersOnMirror(msg.mirrorIdx, msg.mirrorGen)
		s.publishSnapshot(false)
		s.scheduleNext()
		return
	}
	s.processSliceResult(w, exists, msg)
	s.publishSnapshot(false)
	s.scheduleNext()
}

func (s *Session) processSliceResult(w *workerState, exists bool, msg *ctrlSliceDone) {
	if exists && w.evicted {
		s.recycleSliceRemainder(msg.slice)
		s.markNonRangedDirty(msg.bytesRead)
		s.recordEvictedWorker(w, msg)
		return
	}
	if msg.err == nil {
		s.mirrors.recordSuccess(msg.mirrorIdx, msg.mirrorGen)
		if !s.rangedMode {
			if msg.reachedEOF {
				s.streamEOF = true
				s.streamEOFSize = msg.bytesRead
			} else {
				s.seqPending = true
				s.markNonRangedDirty(msg.bytesRead)
			}
			return
		}
		s.recycleSliceRemainder(msg.slice)
		return
	}
	s.recycleSliceRemainder(msg.slice)
	s.markNonRangedDirty(msg.bytesRead)
	now := s.engine.clock.Now()
	if s.rangedMode && msg.bytesRead > 0 {
		s.mirrors.recordForwardProgress(msg.mirrorIdx, msg.mirrorGen)
	}
	countSession := !s.rangedMode || msg.bytesRead <= 0
	if s.mirrors.recordFailure(msg.mirrorIdx, msg.mirrorGen, msg.err, now, s.opts.RetryWait.Std(), countSession) {
		s.publishServerEntries()
	}
}

func (s *Session) recordEvictedWorker(w *workerState, msg *ctrlSliceDone) {
	if w.evictReason == evictHotSwap {
		return
	}
	now := s.engine.clock.Now()
	evictErr := context.DeadlineExceeded
	if w.evictReason == evictSlow {
		evictErr = ports.ErrTransientRemote
	}
	if s.rangedMode && msg.bytesRead > 0 {
		s.mirrors.resetSessionTransient()
	}
	hasAlt := s.mirrors.hasHealthyAlternative(msg.mirrorIdx, now)
	countSession := !s.rangedMode || msg.bytesRead <= 0
	basePenalty := s.opts.RetryWait.Std()
	if !hasAlt && basePenalty > time.Second {
		basePenalty = time.Second
	}
	s.mirrors.recordEvictionPenalty(msg.mirrorIdx, msg.mirrorGen, evictErr, now, basePenalty, countSession)
}

func (s *Session) recycleSliceRemainder(sl *ActiveSlice) {
	if !s.rangedMode {
		s.seqPending = true
		return
	}
	if sl == nil {
		return
	}
	cur := max(sl.Start, sl.ReadCursor.Load())
	end := sl.End.Load()
	if cur < end {
		s.pendingQueue = enqueueCoalescedPending(s.pendingQueue, interval.Range{Start: cur, End: end})
	}
}

func (s *Session) handleWorkerExit(msg *ctrlWorkerExit) {
	if msg == nil {
		return
	}
	delete(s.liveWorkers, msg.workerID)
	if s.phase == phasePausing || s.phase == phaseErrorFlushing {
		s.maybeStartTerminalFlush()
		return
	}
	if s.phase == phaseTransferring {
		s.scheduleNext()
	}
}

func (s *Session) handleCheckpointTick() {
	if s.phase != phaseTransferring || s.sink == nil || s.syncInFlight || s.nonRangedResetPending() {
		return
	}
	if s.flushedSegments.Equal(s.durableSegments) {
		return
	}
	s.startCheckpointSync()
}

func (s *Session) handleAckDurable(msg *ctrlAckDurable) {
	if msg == nil {
		return
	}
	if msg.gen == s.syncGen {
		s.syncInFlight = false
		s.syncCancel = nil
	}
	if s.phase == phaseStopping {
		return
	}
	if msg.err == nil && msg.gen == s.syncGen && !s.nonRangedResetPending() && msg.segments.TotalCovered() >= s.durableSegments.TotalCovered() {
		s.durableSegments = msg.segments
		s.publishSnapshot(false)
		s.notifyProgress()
	}
	if s.phase == phasePausing || s.phase == phaseErrorFlushing {
		s.maybeStartTerminalFlush()
		return
	}
	if s.phase == phaseTransferring {
		s.scheduleNext()
	}
}

func (s *Session) handleWatchdogTick() {
	if s.phase != phaseTransferring || len(s.activeWorkers) == 0 {
		return
	}
	now := s.engine.clock.Now()
	s.maybeProbeReadyMirrors(now)
	lowestSpeed := s.opts.LowestSpeedLimit.BytesPerSec()
	for _, id := range s.sortedActiveWorkerIDs() {
		s.checkWorkerHealth(s.activeWorkers[id], now, lowestSpeed)
	}
}

func (s *Session) sortedActiveWorkerIDs() []int {
	ids := make([]int, 0, len(s.activeWorkers))
	for id := range s.activeWorkers {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, cmp.Compare)
	return ids
}

func (s *Session) checkWorkerHealth(w *workerState, now time.Time, lowestSpeed int64) {
	if w == nil || w.evicted {
		return
	}
	cur := w.slice.ReadCursor.Load()
	if cur > w.lastCursor {
		w.lastCursor = cur
		w.lastProgressAt = now
		if s.rangedMode {
			s.mirrors.resetSessionTransient()
		}
	}
	if s.engine.cfg.StallTimeout > 0 && now.Sub(w.lastProgressAt) >= s.engine.cfg.StallTimeout {
		w.evicted = true
		w.evictReason = evictStall
		w.cancel()
		return
	}
	if lowestSpeed > 0 && now.Sub(w.startedAt) >= s.engine.cfg.SlowGracePeriod && w.ewma.Rate() < lowestSpeed {
		w.evicted = true
		w.evictReason = evictSlow
		w.cancel()
	}
}

func (s *Session) handleRetryWakeup(msg *ctrlRetryWakeup) {
	if msg == nil || msg.gen != s.retryGen {
		return
	}
	s.waitingRetry = false
	s.retryCancel = nil
	if s.phase == phaseTransferring {
		s.scheduleNext()
	}
}

func (s *Session) handleUpdateOptions(msg *ctrlUpdateOptions) {
	if msg == nil {
		return
	}
	if s.phase == phasePausing || s.phase == phaseErrorFlushing || s.phase == phaseStopping {
		msg.reply <- ErrSessionClosed
		return
	}
	if err := s.taskBucket.SetLimit(msg.update.Options.MaxDownloadLimit.BytesPerSec()); err != nil {
		msg.reply <- err
		return
	}
	s.opts = msg.update.Options.Clone()
	s.maxWorkers = computeConcurrencyTarget(s.opts, s.engine.cfg.MaxConnectionsCap)
	s.minSplitSize = effectiveMinSplitSize(s.opts)
	if s.metaResolved.Load() {
		s.fetchOpts = buildFetchOptions(s.opts, s.meta.ETag, s.meta.LastModified, s.totalLength)
	} else {
		s.fetchOpts = buildFetchOptions(s.opts, "", "", 0)
	}

	if uris, ok := msg.update.URIs.Get(); ok {
		s.applyHotSwapURIs(uris)
	}
	if s.phase == phaseTransferring {
		s.scheduleNext()
	}
	msg.reply <- nil
}

func (s *Session) applyHotSwapURIs(uris []string) {
	s.cancelMirrorProbes()
	s.mirrors.replace(uris)
	s.publishServerEntries()
	s.cancelRetryTimer()
	if s.phase == phaseProbing {
		s.reprobeRequested = true
		if s.probeCancel != nil {
			s.probeCancel()
		}
		return
	}
	if s.phase == phaseTransferring {
		for _, id := range s.sortedActiveWorkerIDs() {
			w := s.activeWorkers[id]
			if w != nil && !w.evicted && w.mirrorGen != s.mirrors.gen {
				w.evicted = true
				w.evictReason = evictHotSwap
				w.cancel()
			}
		}
	}
}

func (s *Session) handleStop(msg *ctrlStop) {
	if msg == nil || s.phase == phaseStopping {
		return
	}
	if !msg.pause {
		s.phase = phaseStopping
		s.outcome = outcomeCanceled
		s.termKind = task.ErrorNone
		s.termErr = nil
		s.cancelAllInFlight()
		s.publishSnapshot(true)
		s.actor.Stop()
		return
	}
	if s.phase == phasePausing {
		return
	}
	s.phase = phasePausing
	s.outcome = outcomePaused
	s.termKind = task.ErrorNone
	s.termErr = nil
	s.pauseCtx = msg.ctx
	s.cancelProbeAndRetry()
	s.cancelActiveWorkers()
	s.cancelCheckpointSync()
	if s.flushingInFlight {
		s.bridgePauseCtxToInFlightFlush()
	}
	s.maybeStartTerminalFlush()
}

func (s *Session) handleFlushDone(msg *ctrlFlushDone) {
	if msg == nil {
		return
	}
	s.stopPauseFlushBridge()
	s.flushingInFlight = false
	s.flushCancel = nil

	if s.phase == phaseStopping {
		return
	}
	if s.phase == phasePausing || s.phase == phaseErrorFlushing {
		if msg.err == nil {
			s.durableSegments = s.flushedSegments
		}
		if !s.probeActive && s.mirrorProbesInFlight == 0 && len(s.liveWorkers) == 0 && !s.syncInFlight {
			s.terminalFlushStarted = true
			s.phase = phaseStopping
			s.publishSnapshot(true)
			s.actor.Stop()
			return
		}
		s.maybeStartTerminalFlush()
		return
	}
	if s.phase != phaseFlushing || msg.gen != s.flushGen {
		return
	}
	if msg.err != nil {
		if s.isRunCanceled() {
			s.stopOnRunCanceled()
			return
		}
		s.abortWithError(msg.err)
		return
	}
	s.verifyCompletionAfterFlush()
}

func (s *Session) handlePauseFlushDone(msg *ctrlPauseFlushDone) {
	s.stopPauseFlushBridge()
	s.flushingInFlight = false
	s.flushCancel = nil
	if s.phase == phaseStopping {
		return
	}
	if msg != nil && msg.err == nil {
		s.durableSegments = s.flushedSegments
	}
	s.phase = phaseStopping
	s.publishSnapshot(true)
	s.actor.Stop()
}

func (s *Session) completeSession() {
	s.phase = phaseStopping
	s.outcome = outcomeCompleted
	s.publishSnapshot(true)
	s.actor.Stop()
}

func (s *Session) abortWithError(err error) {
	if s.phase == phaseStopping || s.phase == phasePausing || s.phase == phaseErrorFlushing {
		return
	}
	if s.isRunCanceled() {
		s.stopOnRunCanceled()
		return
	}
	if errors.Is(err, ports.ErrLinkExpired) && s.sink != nil {
		s.phase = phaseErrorFlushing
		s.outcome = outcomeError
		s.termKind = errorKindFor(err)
		s.termErr = err
		s.cancelProbeAndRetry()
		s.cancelActiveWorkers()
		s.cancelCheckpointSync()
		s.maybeStartTerminalFlush()
		return
	}
	s.phase = phaseStopping
	s.outcome = outcomeError
	s.termKind = errorKindFor(err)
	s.termErr = err
	s.cancelAllInFlight()
	s.publishSnapshot(true)
	s.actor.Stop()
}

func (s *Session) scheduleNext() {
	if s.phase != phaseTransferring {
		return
	}
	if !s.hasRemainingWork() {
		if s.waitingRetry {
			s.cancelRetryTimer()
		}
		if len(s.activeWorkers) == 0 && len(s.liveWorkers) == 0 && !s.flushingInFlight {
			if s.syncInFlight {
				s.cancelCheckpointSync()
				return
			}
			s.cancelMirrorProbes()
			s.startCompletionFlush()
		}
		return
	}
	now := s.engine.clock.Now()
	s.maybeProbeReadyMirrors(now)
	s.maybeSpawnWorkers(now)
}

func (s *Session) maybeSpawnWorkers(now time.Time) {
	if s.phase != phaseTransferring {
		return
	}
	hasHealthy, probing, waitDur, err := s.mirrors.checkAvailability(now, s.opts.MaxTries)
	if err != nil {
		if len(s.activeWorkers) == 0 {
			s.abortWithError(err)
		}
		return
	}
	if !s.ensureNonRangedSinkClean() {
		return
	}
	if probing && s.mirrorProbesInFlight == 0 {
		s.maybeProbeReadyMirrors(now)
	}
	if probing && s.mirrorProbesInFlight > 0 {
		if waitDur > 0 && len(s.activeWorkers) == 0 {
			s.scheduleRetryTimer(waitDur)
		}
		return
	}
	if !hasHealthy {
		if len(s.activeWorkers) == 0 {
			s.scheduleRetryTimer(waitDur)
		}
		return
	}
	maxW := s.effectiveMaxWorkers()
	if len(s.liveWorkers) >= maxW {
		return
	}

	idle := len(s.liveWorkers) - len(s.activeWorkers)
	if !s.rangedMode {
		if s.seqPending && len(s.liveWorkers) == 0 {
			s.spawnWorker()
		}
		return
	}
	for len(s.liveWorkers) < maxW && idle < len(s.pendingQueue) {
		s.spawnWorker()
		idle++
	}
	if len(s.liveWorkers) < maxW && idle == 0 && hasStealableSlice(s.activeWorkers, s.minSplitSize) {
		s.spawnWorker()
	}
}

func (s *Session) hasRemainingWork() bool {
	if !s.rangedMode {
		return s.seqPending || len(s.activeWorkers) > 0
	}
	return len(s.pendingQueue) > 0 || len(s.activeWorkers) > 0
}

func (s *Session) hasAssignableWork() bool {
	if !s.rangedMode {
		return s.seqPending
	}
	return len(s.pendingQueue) > 0 || hasStealableSlice(s.activeWorkers, s.minSplitSize)
}

func (s *Session) effectiveMaxWorkers() int {
	if !s.rangedMode {
		return 1
	}
	return max(s.maxWorkers, 1)
}

func (s *Session) publishSnapshot(final bool) {
	completed := s.durableSegments.TotalCovered()
	if s.totalLength >= 0 && completed > s.totalLength {
		completed = s.totalLength
	}
	var metrics task.TaskLiveMetrics
	if !final && s.phase == phaseTransferring {
		metrics.DownloadSpeed = s.sessionEWMA.Rate()
		metrics.Connections = len(s.activeWorkers)
	}
	snap := task.TaskProgress{
		TotalLength:     s.totalLength,
		CompletedLength: completed,
		Segments:        s.durableSegments,
		ETag:            s.meta.ETag,
		LastModified:    s.meta.LastModified,
		AcceptRanges:    s.meta.AcceptRanges,
	}
	s.snapMu.Lock()
	s.snapshot = snap
	s.snapshotMetrics = metrics
	if final {
		s.snapshotDone = true
	}
	s.snapMu.Unlock()
}

func (s *Session) notifyProgress() {
	select {
	case s.progressNotifyCh <- struct{}{}:
	default:
	}
}
