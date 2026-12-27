package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) handleSessionStarted(c ctrlSessionStarted) {
	evicted := s.isEvictedGen(c.id, c.gen)
	if !s.hasInFlightStart(c.id, c.gen) {
		if c.sess != nil {
			s.spawnSessionStop(c.id, c.gen, c.sess, nil, false, true, s.runCtx)
		}
		return
	}
	if s.inFlightStarts > 0 {
		s.inFlightStarts--
	}
	defer s.checkDrainComplete()

	entry, ok := s.tasks[c.id]
	if !ok || entry.activeSessionGen != c.gen || s.shuttingDown {
		if c.sess != nil {
			gracefulPause := ok && !s.shuttingDown && !evicted && c.gen > entry.evictedGen &&
				(entry.task.State == task.StatePaused || entry.task.State == task.StatePending)
			s.handoffInFlightStartToStop(c.id, c.gen, c.sess, gracefulPause)
			return
		}
		s.removeInFlightStart(c.id, c.gen)
		if !s.shuttingDown && !s.isTaskDraining(c.id) {
			s.maybeStartPendingFileDelete(c.id)
			s.maybeStartPendingFileMove(c.id)
		}
		if ok && !s.shuttingDown && !s.bootstrapMode && !s.isTaskDraining(c.id) {
			s.tryScheduleNext()
		}
		return
	}
	s.removeInFlightStart(c.id, c.gen)
	if c.err != nil {
		kind := errorKindFromErr(c.err)
		msg := redact.Error(c.err)
		if err := s.applyTransition(entry, &fsm.InputFatalError{
			Kind:    kind,
			Message: msg,
		}); err != nil {
			s.enqueuePersistRetry(entry, persistRetryState{
				kind:    persistRetryStartErr,
				errKind: kind,
				msg:     msg,
			})
		}
		return
	}
	entry.session = c.sess
	if c.sess != nil {
		if entry.task.State == task.StateSeeding {
			if _, ok := c.sess.(ports.FinalizedAwareSession); !ok {
				entry.pendingFinalized = false
				s.failSeedingSession(entry, missingFinalizedAwareErr(entry.task.Protocol))
				return
			}
		}
		s.flushPendingSessionUpdates(entry)
	}
}

func (s *Scheduler) flushPendingSessionUpdates(entry *taskEntry) {
	if entry.pendingFinalized {
		entry.pendingFinalized = false
		s.notifySessionFinalized(entry)
	}
	if entry.session == nil || (!entry.pendingOptsUpdate && !entry.pendingURIUpdate) {
		return
	}
	updURIs := entry.pendingURIUpdate
	entry.pendingOptsUpdate = false
	entry.pendingURIUpdate = false
	if eff, err := s.resolveTaskOptions(&entry.task); err == nil {
		upd := ports.SessionUpdate{Options: eff}
		if updURIs {
			upd.URIs = algebraic.Some(slices.Clone(entry.task.URIs))
		}
		if shouldFlushFilePriorities(entry) {
			upd.FilePriorities = algebraic.Some(extractFilePriorities(entry.task.Files))
		}
		_ = entry.session.UpdateOptions(upd)
	}
}

func (s *Scheduler) handleSessionMetadata(c ctrlSessionMetadata) error {
	entry, ok := s.tasks[c.id]
	if !ok || entry.activeSessionGen != c.gen || s.shuttingDown || entry.persistRetry != nil {
		return ErrIllegalState
	}
	if entry.task.State == task.StateVerifying || entry.task.State == task.StateFinalizing {
		return ErrIllegalState
	}
	if c.meta.TotalLength < task.UnknownLength {
		return fmt.Errorf("%w: negative total length %d", ErrInvalidOption, c.meta.TotalLength)
	}
	eff, err := s.resolveTaskOptions(&entry.task)
	if err != nil {
		return err
	}
	files, err := s.resolveMetadataFiles(&entry.task, c.meta, eff)
	if err != nil {
		return err
	}

	prev := entry.task.Clone()
	resetProg := shouldResetProgressOnMetadata(&entry.task, c.meta, eff)
	if c.meta.Name != "" {
		entry.task.Name = c.meta.Name
	}
	entry.task.Files = files
	if len(entry.task.Metrics.FileCompletedLengths) > 0 && len(entry.task.Metrics.FileCompletedLengths) != len(files) {
		entry.task.Metrics.FileCompletedLengths = nil
	}
	entry.task.Progress.TotalLength = c.meta.TotalLength
	entry.task.Progress.ETag = c.meta.ETag
	entry.task.Progress.LastModified = c.meta.LastModified
	entry.task.Progress.AcceptRanges = c.meta.AcceptRanges
	if resetProg {
		clearTaskProgress(&entry.task)
	}
	if len(c.meta.MetaBlob) > 0 {
		entry.task.MetaBlob = slices.Clone(c.meta.MetaBlob)
	}
	entry.task.UpdatedAt = s.cfg.clock.Now()

	if entry.task.State == task.StateResolving {
		if tErr := s.applyTransition(entry, &fsm.InputMetadataResolved{}); tErr != nil {
			entry.task = prev
			return tErr
		}
		return nil
	}
	if uErr := s.cfg.repo.UpdateTask(s.persistCtx(), &entry.task); uErr != nil {
		entry.task = prev
		return mapRepoErr(uErr)
	}
	entry.dirtyProgress = false
	return nil
}

func shouldResetProgressOnMetadata(
	t *task.Task,
	meta ports.ResolvedMetadata,
	eff option.EffectiveTaskOptions,
) bool {
	if meta.ResetProgress {
		return true
	}
	if t.Progress.ETag != "" && meta.ETag != t.Progress.ETag {
		return true
	}
	if t.Progress.LastModified != "" && meta.LastModified != t.Progress.LastModified {
		return true
	}
	if t.Progress.TotalLength >= 0 && meta.TotalLength != t.Progress.TotalLength {
		return true
	}
	if meta.TotalLength < 0 || !eff.Continue {
		return true
	}
	if t.Protocol != task.ProtocolBitTorrent && len(meta.Files) <= 1 && len(t.Files) <= 1 && !meta.AcceptRanges {
		return true
	}
	if meta.TotalLength >= 0 {
		if t.Progress.CompletedLength > meta.TotalLength {
			return true
		}
		for _, r := range t.Progress.Segments.Ranges() {
			if r.End > meta.TotalLength {
				return true
			}
		}
	}
	return false
}

func clearTaskProgress(t *task.Task) {
	t.Progress.Segments = interval.Empty()
	t.Progress.CompletedLength = 0
	t.Progress.Bitfield = nil
	t.Progress.PieceLength = 0
	t.Progress.NumPieces = 0
	t.Metrics.FileCompletedLengths = nil
	t.Metrics.VerifiedLength = 0
	for i := range t.Files {
		t.Files[i].CompletedLength = 0
	}
}

func syncFileProgress(t *task.Task) {
	if len(t.Files) == 1 {
		if t.Files[0].Length == task.UnknownLength && t.Progress.TotalLength >= 0 {
			t.Files[0].Length = t.Progress.TotalLength
		}
		if !t.Files[0].Selected {
			t.Files[0].CompletedLength = 0
			return
		}
		completed := max(t.Progress.CompletedLength, 0)
		if t.Files[0].Length >= 0 && completed > t.Files[0].Length {
			completed = t.Files[0].Length
		}
		t.Files[0].CompletedLength = completed
		return
	}
	if len(t.Files) > 1 && len(t.Metrics.FileCompletedLengths) == len(t.Files) {
		for i := range t.Files {
			if !t.Files[i].Selected {
				t.Files[i].CompletedLength = 0
				continue
			}
			completed := max(t.Metrics.FileCompletedLengths[i], 0)
			if t.Files[i].Length >= 0 && completed > t.Files[i].Length {
				completed = t.Files[i].Length
			}
			t.Files[i].CompletedLength = completed
		}
	}
}

func markSelectedFilesCompleted(files []task.TaskFile) {
	for i := range files {
		if !files[i].Selected {
			files[i].CompletedLength = 0
			continue
		}
		if files[i].Length >= 0 {
			files[i].CompletedLength = files[i].Length
		}
	}
}

func (s *Scheduler) resolveMetadataFiles(
	t *task.Task,
	meta ports.ResolvedMetadata,
	eff option.EffectiveTaskOptions,
) ([]task.TaskFile, error) {
	if len(meta.Files) > 0 {
		files := slices.Clone(meta.Files)
		for i, f := range files {
			if err := f.Validate(); err != nil {
				return nil, mapPathErr(err)
			}
			if f.Index != i {
				return nil, fmt.Errorf("%w: non-contiguous file index %d", ErrInvalidPath, f.Index)
			}
			if f.RelPath.Flavor() != s.cfg.flavor {
				return nil, fmt.Errorf("%w: file %d flavor mismatch", ErrInvalidPath, f.Index)
			}
		}
		preserveExistingFilePriorities(files, t.Files)
		return files, nil
	}
	if len(t.Files) > 0 {
		files := slices.Clone(t.Files)
		if len(files) == 1 && meta.TotalLength >= task.UnknownLength {
			files[0].Length = meta.TotalLength
			if meta.TotalLength >= 0 && files[0].CompletedLength > meta.TotalLength {
				files[0].CompletedLength = 0
			}
		}
		return files, nil
	}
	dest, err := s.synthesizeDefaultDest(t, meta, eff)
	if err != nil {
		return nil, err
	}
	length := meta.TotalLength
	if length < task.UnknownLength {
		length = task.UnknownLength
	}
	return []task.TaskFile{{
		Index:    0,
		RelPath:  dest,
		Length:   length,
		Selected: true,
	}}, nil
}

func (s *Scheduler) synthesizeDefaultDest(
	t *task.Task,
	meta ports.ResolvedMetadata,
	eff option.EffectiveTaskOptions,
) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	if outRaw, ok := eff.Out.Get(); ok {
		dest, err := pathalg.ParseLocalRootedDestFor(outRaw, s.cfg.flavor)
		if err != nil {
			return zeroDest, mapPathErr(err)
		}
		if _, err := dest.WithSuffix(s.cfg.partSuffix); err != nil {
			return zeroDest, mapPathErr(err)
		}
		return dest, nil
	}
	rawName := meta.Name
	if rawName == "" {
		rawName = t.Name
	}
	if rawName == "" {
		rawName = task.DeriveInitialName("", algebraic.None[string](), t.URIs, s.cfg.flavor, s.cfg.partSuffix)
	}
	maxBytes := pathalg.MaxComponentBytes - len(s.cfg.partSuffix)
	sanitized := pathalg.SanitizeFileNameWithMaxBytesFor(rawName, maxBytes, s.cfg.flavor)
	dest, err := pathalg.LocalRootedDestFromComponentsFor(s.cfg.flavor, sanitized)
	if err != nil {
		return zeroDest, mapPathErr(err)
	}
	return dest, nil
}

func (s *Scheduler) handleSessionProgress(c ctrlSessionProgress) {
	if c.bridge == nil {
		return
	}
	snap, metrics, ok := c.bridge.takeProgress()
	if !ok {
		return
	}
	entry, exists := s.tasks[c.id]
	if !exists || entry.activeSessionGen != c.gen || s.shuttingDown ||
		!isRunningTransferState(entry.task.State) || entry.persistRetry != nil {
		return
	}
	s.applyProgressSnapshot(entry, snap, metrics)
}

func (s *Scheduler) applyProgressSnapshot(entry *taskEntry, snap task.TaskProgress, metrics task.TaskLiveMetrics) {
	if snap.Validate() != nil {
		return
	}
	metrics = metrics.Clone()
	metrics.VerifiedLength = 0
	if entry.task.State == task.StateSeeding {
		metrics.DownloadSpeed = 0
	}
	if len(metrics.FileCompletedLengths) > 0 && len(metrics.FileCompletedLengths) != len(entry.task.Files) {
		metrics.FileCompletedLengths = nil
	}
	if metrics.Validate(len(entry.task.Files), entry.task.State) != nil {
		return
	}
	entry.task.Progress = snap.Clone()
	entry.task.Metrics = metrics
	syncFileProgress(&entry.task)
	entry.dirtyProgress = true

	evSnap := events.ProgressSnapshot{
		TotalLength:     snap.TotalLength,
		CompletedLength: snap.CompletedLength,
		UploadedLength:  snap.UploadedLength,
		DownloadSpeed:   metrics.DownloadSpeed,
		UploadSpeed:     metrics.UploadSpeed,
		Connections:     metrics.Connections,
		NumSeeders:      metrics.NumSeeders,
	}
	if ev, err := events.NewTaskProgressUpdated(s.nextMeta(), entry.task.ID, evSnap); err == nil {
		s.publishEvent(ev)
	}
}

func (s *Scheduler) handleSessionStateHint(c ctrlSessionStateHint) {
	entry, ok := s.tasks[c.id]
	if !ok || entry.activeSessionGen != c.gen || s.shuttingDown || entry.persistRetry != nil ||
		entry.task.State == task.StateVerifying || entry.task.State == task.StateFinalizing {
		return
	}
	switch c.state {
	case task.StateActive:
		if entry.task.State == task.StateResolving {
			_ = s.applyTransition(entry, &fsm.InputMetadataResolved{})
		}
	case task.StateCompleted:
		if entry.task.State == task.StateSeeding {
			if err := s.applyTransition(entry, &fsm.InputSeedingFinished{}); err != nil {
				s.enqueuePersistRetry(entry, persistRetryState{
					kind: persistRetrySeedingFinished,
				})
			}
		}
	case task.StatePending, task.StateResolving, task.StateVerifying, task.StateFinalizing,
		task.StateSeeding, task.StatePaused, task.StateError, task.StateRemoved:
	default:
	}
}

func (s *Scheduler) handleSessionCompleted(c ctrlSessionCompleted) {
	entry, ok := s.tasks[c.id]
	if !ok || entry.activeSessionGen != c.gen || s.shuttingDown || entry.persistRetry != nil ||
		entry.task.State == task.StateVerifying || entry.task.State == task.StateFinalizing {
		return
	}
	if isRunningTransferState(entry.task.State) {
		if c.bridge != nil {
			if snap, metrics, hasSnap := c.bridge.takeProgress(); hasSnap {
				s.applyProgressSnapshot(entry, snap, metrics)
			}
		}
		_ = s.flushSingleProgress(entry)
	}
	s.applySessionCompleted(entry, false, false)
}

func (s *Scheduler) applySessionCompleted(entry *taskEntry, hasVerifyFlag, verifyChecksum bool) {
	if entry.task.State == task.StateSeeding {
		if err := s.applyTransition(entry, &fsm.InputSeedingFinished{}); err != nil {
			s.enqueuePersistRetry(entry, persistRetryState{
				kind: persistRetrySeedingFinished,
			})
		}
		return
	}
	if entry.task.State == task.StateResolving {
		if err := s.applyTransition(entry, &fsm.InputMetadataResolved{}); err != nil {
			s.enqueuePersistRetry(entry, persistRetryState{
				kind:           persistRetryDownloadFinished,
				hasVerifyFlag:  hasVerifyFlag,
				verifyChecksum: verifyChecksum,
			})
			return
		}
	}
	if entry.task.State != task.StateActive {
		return
	}

	if !hasVerifyFlag {
		eff, err := s.resolveTaskOptions(&entry.task)
		if err != nil {
			kind := errorKindFromErr(err)
			msg := redact.Error(err)
			if tErr := s.applyTransition(entry, &fsm.InputFatalError{
				Kind:    kind,
				Message: msg,
			}); tErr != nil {
				s.enqueuePersistRetry(entry, persistRetryState{
					kind:    persistRetrySessionError,
					errKind: kind,
					msg:     msg,
				})
			}
			return
		}
		verifyChecksum = eff.Checksum.IsSome()
	}
	if err := s.applyTransition(entry, &fsm.InputDownloadFinished{
		VerifyChecksum: verifyChecksum,
	}); err != nil {
		s.enqueuePersistRetry(entry, persistRetryState{
			kind:           persistRetryDownloadFinished,
			hasVerifyFlag:  true,
			verifyChecksum: verifyChecksum,
		})
	}
}

func (s *Scheduler) handleSessionError(c ctrlSessionError) {
	entry, ok := s.tasks[c.id]
	if !ok || s.shuttingDown || entry.task.State == task.StateFinalizing || entry.persistRetry != nil {
		return
	}
	if c.gen == 0 || entry.activeSessionGen != c.gen {
		return
	}
	if isRunningTransferState(entry.task.State) {
		if c.bridge != nil {
			if snap, metrics, hasSnap := c.bridge.takeProgress(); hasSnap {
				s.applyProgressSnapshot(entry, snap, metrics)
			}
		}
		_ = s.flushSingleProgress(entry)
	}

	kind := c.kind
	if !kind.IsError() {
		kind = errorKindFromErr(c.err)
	}
	msg := redact.Error(c.err)
	if msg == "" {
		msg = "session error"
	}
	if err := s.applyTransition(entry, &fsm.InputFatalError{Kind: kind, Message: msg}); err != nil {
		s.enqueuePersistRetry(entry, persistRetryState{
			kind:    persistRetrySessionError,
			errKind: kind,
			msg:     msg,
		})
	}
}

func (s *Scheduler) handleSessionStopped(c ctrlSessionStopped) {
	evicted := s.isEvictedGen(c.id, c.gen)
	if !s.removeStoppingSession(c.id, c.gen) {
		return
	}
	if s.inFlightStops > 0 {
		s.inFlightStops--
	}
	defer s.checkDrainComplete()

	if !s.shuttingDown && !s.isTaskDraining(c.id) {
		s.maybeStartPendingFileDelete(c.id)
	}

	entry, ok := s.tasks[c.id]
	if !ok {
		if !s.shuttingDown && !s.isTaskDraining(c.id) {
			s.maybeStartPendingFileMove(c.id)
		}
		return
	}
	if c.hasSnapshot && !evicted && c.gen != 0 && c.gen > entry.evictedGen &&
		c.gen == entry.lastSessionGen && entry.activeSessionGen == 0 &&
		canApplyPauseSnapshot(entry.task.State) {
		entry.task.Progress = c.snap.Clone()
		entry.task.Metrics = task.TaskLiveMetrics{
			FileCompletedLengths: slices.Clone(c.fileCompletedLengths),
		}
		syncFileProgress(&entry.task)
		entry.task.Metrics = task.TaskLiveMetrics{}
		entry.dirtyProgress = true
		entry.task.UpdatedAt = s.cfg.clock.Now()
		if err := s.cfg.repo.UpdateTask(s.persistCtx(), &entry.task); err == nil {
			entry.dirtyProgress = false
		} else {
			_ = s.flushSingleProgress(entry)
		}
	}
	if !s.shuttingDown && !s.isTaskDraining(c.id) {
		s.maybeStartPendingFileMove(c.id)
	}
	if !s.shuttingDown && !s.bootstrapMode && !s.isTaskDraining(c.id) {
		s.tryScheduleNext()
	}
}

func (s *Scheduler) handleVerifyProgress(c ctrlVerifyProgress) {
	if s.shuttingDown || c.gate == nil {
		return
	}
	verified := c.gate.take()
	if verified < 0 {
		return
	}
	entry, ok := s.tasks[c.id]
	if !ok || entry.activeVerifyGen != c.gen || entry.task.State != task.StateVerifying || entry.persistRetry != nil {
		return
	}
	if entry.task.Progress.TotalLength >= 0 && verified > entry.task.Progress.TotalLength {
		verified = entry.task.Progress.TotalLength
	}
	entry.task.Metrics.VerifiedLength = verified
}

func (s *Scheduler) handleVerifyDone(c ctrlVerifyDone) {
	entry, ok := s.tasks[c.id]
	if !ok {
		return
	}
	if entry.activeVerifyGen != c.gen {
		if c.report != nil && c.report.StagedForRepair {
			s.reconcileStagedRecheckAfterCancel(entry, c.report)
		}
		return
	}
	s.handleVerifyDoneReport(entry, c)
}

func (s *Scheduler) handleVerifyExited(c ctrlVerifyExited) {
	if !s.removeInFlightVerifier(c.id, c.gen) {
		return
	}
	defer s.checkDrainComplete()
	if s.shuttingDown || s.isTaskDraining(c.id) {
		return
	}
	s.maybeStartPendingFileDelete(c.id)
	s.maybeStartPendingFileMove(c.id)
	if _, ok := s.tasks[c.id]; ok && !s.bootstrapMode {
		s.tryScheduleNext()
	}
}

func (s *Scheduler) handleFinalizePhaseSync(c ctrlFinalizePhaseSync) {
	entry, ok := s.tasks[c.id]
	if !ok || entry.activeFinalizeGen != c.gen {
		return
	}
	if len(c.files) > 0 {
		entry.task.Files = slices.Clone(c.files)
	}
	if c.phase.IsValid() {
		entry.task.FinalizingPhase = c.phase
	}
}

func (s *Scheduler) handleFinalizeDone(c ctrlFinalizeDone) {
	if s.inFlightFinalizers > 0 {
		s.inFlightFinalizers--
	}
	defer s.checkDrainComplete()

	entry, ok := s.tasks[c.id]
	if !ok || entry.activeFinalizeGen != c.gen {
		return
	}
	if entry.persistRetry != nil {
		return
	}

	if c.err != nil {
		if s.shuttingDown && (s.runCtx.Err() != nil || errors.Is(c.err, context.Canceled)) {
			entry.activeFinalizeGen = 0
			s.rejectDeferredControls(entry, ErrSchedulerClosed)
			return
		}
		if len(c.res.FinalFiles) > 0 {
			entry.task.Files = slices.Clone(c.res.FinalFiles)
		}
		var step2Err *step2CommitError
		if errors.As(c.err, &step2Err) {
			workDir := entry.task.TempDir.OrElse(entry.task.TargetDir)
			seed := false
			if eff, err := s.resolveTaskOptions(&entry.task); err == nil {
				seed = shouldSeedTask(&entry.task, eff)
			}
			s.enqueuePersistRetry(entry, persistRetryState{
				kind:             persistRetryFinalizeOk,
				workDir:          workDir,
				seed:             seed,
				finalizeRes:      cloneFinalizeResult(c.res),
				needsStep2Commit: true,
			})
			return
		}
		s.commitFinalizeFailed(entry, errorKindFromErr(c.err), redact.Error(c.err))
		return
	}

	workDir := entry.task.TempDir.OrElse(entry.task.TargetDir)
	seed := false
	if eff, err := s.resolveTaskOptions(&entry.task); err == nil {
		seed = shouldSeedTask(&entry.task, eff)
	}
	s.commitFinalizeSucceeded(entry, workDir, seed, c.res)
}

func (s *Scheduler) commitFinalizeFailed(entry *taskEntry, kind task.ErrorKind, msg string) {
	prevSuppress := s.suppressSchedule
	s.suppressSchedule = true
	if err := s.applyTransition(entry, &fsm.InputFatalError{
		Kind:    kind,
		Message: msg,
	}); err != nil {
		s.suppressSchedule = prevSuppress
		s.enqueuePersistRetry(entry, persistRetryState{
			kind:    persistRetryFinalizeFail,
			errKind: kind,
			msg:     msg,
		})
		return
	}
	s.finalizer.ReleaseTaskSlots(entry.task.ID)
	if entry.session != nil || entry.sessionCancel != nil || entry.activeSessionGen != 0 {
		s.stopSessionAsync(entry, false, true)
		s.markTaskDrainEvicted(entry.task.ID)
	}
	s.processDeferredControls(entry)
	s.suppressSchedule = prevSuppress
	s.tryScheduleNext()
}

func (s *Scheduler) commitFinalizeSucceeded(
	entry *taskEntry,
	workDir pathalg.LocalDir,
	seed bool,
	res FinalizeResult,
) {
	if len(res.FinalFiles) > 0 {
		entry.task.Files = slices.Clone(res.FinalFiles)
	}
	entry.task.FinalizingPhase = task.FinalizingPhaseCommitted
	prevFiles := slices.Clone(entry.task.Files)
	markSelectedFilesCompleted(entry.task.Files)
	prevSuppress := s.suppressSchedule
	s.suppressSchedule = true
	if err := s.applyTransition(entry, &fsm.InputFinalizeSucceeded{Seed: seed}); err != nil {
		s.suppressSchedule = prevSuppress
		entry.task.Files = prevFiles
		s.enqueuePersistRetry(entry, persistRetryState{
			kind:        persistRetryFinalizeOk,
			workDir:     workDir,
			seed:        seed,
			finalizeRes: cloneFinalizeResult(res),
		})
		return
	}
	// Delete .part only after Step 6 commits terminal state and before releasing slots, so sibling PhaseNone recovery cannot claim it.
	s.cleanupOrEnqueueSourceParts(entry.task.ID, workDir, res.CleanupParts)
	s.finalizer.ReleaseTaskSlots(entry.task.ID)
	if !seed && entry.task.Protocol == task.ProtocolBitTorrent &&
		(entry.session != nil || entry.sessionCancel != nil || entry.activeSessionGen != 0) {
		s.stopSessionAsync(entry, false, false)
		s.markTaskDrainEvicted(entry.task.ID)
	}

	if seed {
		s.notifySessionFinalized(entry)
	}

	s.processDeferredControls(entry)

	if seed && !s.shuttingDown && entry.task.State == task.StateSeeding &&
		entry.session == nil && entry.activeSessionGen == 0 {
		if err := s.reconcileRecoveredSeeding(entry); err != nil {
			s.seedingRetryPending = true
		}
	}
	s.suppressSchedule = prevSuppress
	s.tryScheduleNext()
}

func cloneFinalizeResult(res FinalizeResult) FinalizeResult {
	return FinalizeResult{
		FinalFiles:   slices.Clone(res.FinalFiles),
		CleanupParts: slices.Clone(res.CleanupParts),
	}
}

func (s *Scheduler) notifySessionFinalized(entry *taskEntry) {
	if s.shuttingDown || entry.task.State != task.StateSeeding {
		return
	}
	if entry.session == nil {
		if entry.activeSessionGen != 0 {
			entry.pendingFinalized = true
		}
		return
	}
	fa, ok := entry.session.(ports.FinalizedAwareSession)
	if !ok {
		s.failSeedingSession(entry, missingFinalizedAwareErr(entry.task.Protocol))
		return
	}
	if err := fa.OnFinalized(slices.Clone(entry.task.Files)); err != nil {
		s.failSeedingSession(entry, err)
	}
}

func missingFinalizedAwareErr(proto task.Protocol) error {
	return fmt.Errorf("%w: protocol %s seeding session does not implement FinalizedAwareSession", ErrIllegalState, proto)
}

func (s *Scheduler) failSeedingSession(entry *taskEntry, err error) {
	kind := errorKindFromErr(err)
	msg := redact.Error(err)
	if tErr := s.applyTransition(entry, &fsm.InputFatalError{
		Kind:    kind,
		Message: msg,
	}); tErr != nil {
		s.enqueuePersistRetry(entry, persistRetryState{
			kind:    persistRetrySessionError,
			errKind: kind,
			msg:     msg,
		})
	}
}

func (s *Scheduler) processDeferredControls(entry *taskEntry) {
	queued := entry.deferredControls
	entry.deferredControls = nil
	for _, d := range queued {
		if d.kind == deferredRemove {
			s.dispatchDeferredRemove(entry, d)
			continue
		}
		if s.shuttingDown {
			if d.reply != nil {
				d.reply <- ErrSchedulerClosed
			}
			continue
		}
		if d.ctx != nil && d.ctx.Err() != nil {
			if d.reply != nil {
				d.reply <- d.ctx.Err()
			}
			continue
		}
		err := s.applyDeferredControl(entry, d)
		if d.reply != nil {
			d.reply <- err
		}
	}
}

func (s *Scheduler) applyDeferredControl(entry *taskEntry, d deferredControl) error {
	switch d.kind {
	case deferredPause:
		return s.applyTransition(entry, &fsm.InputPause{Force: d.force})
	case deferredPauseBestEffort:
		if !entry.task.State.IsTerminal() && entry.task.State != task.StatePaused {
			_ = s.applyTransition(entry, &fsm.InputPause{Force: d.force})
		}
		return nil
	default:
		return ErrIllegalState
	}
}

func (s *Scheduler) rejectDeferredControls(entry *taskEntry, err error) {
	queued := entry.deferredControls
	entry.deferredControls = nil
	for _, d := range queued {
		if d.kind == deferredRemove {
			sendRemoveResult(d.removeReply, removeResult{err: err})
			continue
		}
		if d.reply != nil {
			d.reply <- err
		}
	}
}
