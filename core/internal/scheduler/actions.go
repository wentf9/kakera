package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) handleAddURI(ctx context.Context, req AddURIRequest) (*task.Task, error) {
	if s.shuttingDown {
		return nil, ErrSchedulerClosed
	}
	proto, err := s.validateURIsAndSelectProtocol(req.URIs)
	if err != nil {
		return nil, err
	}
	if err := req.Options.Validate(); err != nil {
		return nil, mapOptionErr(err)
	}
	normTags, err := s.validateAndNormalizeTaskTaxonomy(req.Category, req.Tags)
	if err != nil {
		return nil, err
	}
	req.Tags = normTags
	if ih, ok := req.InfoHash.Get(); ok && !ih.IsValid() {
		return nil, fmt.Errorf("%w: invalid info hash", ErrInvalidOption)
	}
	if req.InfoHash.IsNone() && len(req.URIs) > 0 {
		if ih, ok := task.ParseMagnetInfoHash(req.URIs[0]); ok {
			req.InfoHash = algebraic.Some(ih)
		}
	}

	catOpts, domOpts, err := s.resolveCategoryAndDomainOptions(req.Category, req.URIs)
	if err != nil {
		return nil, err
	}
	eff, err := option.Resolve(req.Options, catOpts, domOpts, s.globalOpts)
	if err != nil {
		return nil, mapOptionErr(err)
	}
	if _, _, err := s.resolveTaskDirs(eff); err != nil {
		return nil, err
	}
	if outRaw, ok := eff.Out.Get(); ok {
		if err := s.validateOutputPath(outRaw); err != nil {
			return nil, err
		}
	}

	dupTask, err := s.checkDuplicates(ctx, req.URIs, req.InfoHash)
	if err != nil {
		return nil, err
	}
	if dupTask != nil {
		return dupTask, nil
	}

	return s.createAndScheduleTask(ctx, req, proto, catOpts, domOpts)
}

func (s *Scheduler) createAndScheduleTask(
	ctx context.Context,
	req AddURIRequest,
	proto task.Protocol,
	catOpts option.CategoryOptions,
	domOpts option.DomainOptions,
) (*task.Task, error) {
	now := s.cfg.clock.Now()
	id, err := s.idGen.Next(now, s.cfg.entropy)
	if err != nil {
		return nil, fmt.Errorf("scheduler: generate task id: %w", err)
	}

	qOrder := s.nextQueueOrder
	s.nextQueueOrder++
	_, initFSM := initialTaskState(req.Paused)

	newTask, err := task.BuildInitialURITask(task.InitialURITaskSpec{
		ID:               id,
		Protocol:         proto,
		QueueOrder:       qOrder,
		Name:             req.Name,
		URIs:             req.URIs,
		InfoHash:         req.InfoHash,
		MetaBlob:         req.MetaBlob,
		Options:          req.Options,
		Category:         req.Category,
		CategoryOptions:  catOpts,
		DomainOptions:    domOpts,
		GlobalOptions:    s.globalOpts,
		Tags:             req.Tags,
		DefaultTargetDir: s.cfg.defaultTargetDir,
		DefaultTempDir:   s.cfg.defaultTempDir,
		Flavor:           s.cfg.flavor,
		PartSuffix:       s.cfg.partSuffix,
		Paused:           req.Paused,
		Now:              now,
	})
	if err != nil {
		return nil, mapTaskErr(err)
	}

	if err := s.cfg.repo.CreateTask(ctx, &newTask); err != nil {
		return nil, mapRepoErr(err)
	}

	entry := &taskEntry{
		task:     newTask,
		fsmState: initFSM,
	}
	s.tasks[id] = entry

	if pos, hasPos := req.Position.Get(); hasPos {
		_, _ = s.handleMovePosition(ctx, id, pos, QueueStart)
	}

	if ev, evErr := events.NewTaskAdded(s.nextMeta(), id, newTask.Protocol); evErr == nil {
		s.publishEvent(ev)
	}

	if !req.Paused {
		s.tryScheduleNext()
	}

	cp := entry.task.Clone()
	return &cp, nil
}

func (s *Scheduler) validateURIsAndSelectProtocol(uris []string) (task.Protocol, error) {
	if len(uris) == 0 {
		return task.ProtocolInvalid, fmt.Errorf("%w: at least one URI is required", ErrInvalidURI)
	}
	for i, u := range uris {
		if err := task.ValidateRawURI(u); err != nil {
			return task.ProtocolInvalid, fmt.Errorf("%w: uris[%d]: %w", ErrInvalidURI, i, err)
		}
	}
	var selected ports.ProtocolEngine
	for _, eng := range s.cfg.engines {
		if isEngineEnabled(eng) && eng.CanHandle(uris[0]) {
			selected = eng
			break
		}
	}
	if selected == nil {
		return task.ProtocolInvalid, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, redact.URL(uris[0]))
	}
	for i := 1; i < len(uris); i++ {
		if !selected.CanHandle(uris[i]) {
			return task.ProtocolInvalid, fmt.Errorf("%w: uris[%d] is incompatible with protocol %s", ErrInvalidURI, i, selected.Protocol())
		}
	}
	return selected.Protocol(), nil
}

func (s *Scheduler) checkDuplicates(
	ctx context.Context,
	uris []string,
	infoHash algebraic.Option[task.InfoHash],
) (*task.Task, error) {
	switch s.cfg.duplicatePolicy {
	case DuplicateAllow:
		return nil, nil
	case DuplicateReject, DuplicateSkip:
	default:
		return nil, fmt.Errorf("%w: invalid duplicate policy %v", ErrInvalidConfig, s.cfg.duplicatePolicy)
	}

	existing, err := s.findActiveDuplicate(ctx, uris, infoHash)
	if err != nil || existing == nil {
		return nil, err
	}
	if s.cfg.duplicatePolicy == DuplicateSkip {
		return existing, nil
	}
	return nil, fmt.Errorf("%w: active task %s already matches source", ErrDuplicateTask, existing.ID)
}

func (s *Scheduler) findActiveDuplicate(
	ctx context.Context,
	uris []string,
	infoHash algebraic.Option[task.InfoHash],
) (*task.Task, error) {
	if ih, ok := infoHash.Get(); ok {
		matches, err := s.cfg.repo.FindByInfoHash(ctx, ih)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		for _, m := range matches {
			if !m.State.IsTerminal() {
				return m, nil
			}
		}
	}
	for _, u := range uris {
		matches, err := s.cfg.repo.FindByURI(ctx, u)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		for _, m := range matches {
			if !m.State.IsTerminal() {
				return m, nil
			}
		}
	}
	return nil, nil
}

func (s *Scheduler) canDeferFinalizingControl(entry *taskEntry) bool {
	if entry == nil || entry.task.State != task.StateFinalizing {
		return false
	}
	return entry.activeFinalizeGen != 0 ||
		(s.tasks[entry.task.ID] == entry && entry.needsBootReconcile)
}

func (s *Scheduler) handlePause(c ctrlPause) {
	if s.shuttingDown {
		c.reply <- ErrSchedulerClosed
		return
	}
	entry, err := s.lookupOrLoadEntry(c.ctx, c.id)
	if err != nil {
		c.reply <- err
		return
	}
	if s.canDeferFinalizingControl(entry) {
		entry.deferredControls = append(entry.deferredControls, deferredControl{
			kind:  deferredPause,
			force: c.force,
			ctx:   c.ctx,
			reply: c.reply,
		})
		return
	}
	s.clearPendingFileMoveAutoResume(entry.task.ID)
	c.reply <- s.applyTransition(entry, &fsm.InputPause{Force: c.force})
}

func (s *Scheduler) handleResume(id task.TaskID) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	entry, err := s.lookupOrLoadEntry(s.persistCtx(), id)
	if err != nil {
		return err
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.ID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID); err != nil {
		return err
	}
	return s.applyTransition(entry, &fsm.InputUnpause{})
}

func (s *Scheduler) handlePurgeStopped(ctx context.Context) (int64, error) {
	if s.shuttingDown {
		return 0, ErrSchedulerClosed
	}
	if s.hasTerminalPendingFileMove() {
		return 0, fmt.Errorf("%w: terminal task is pending file move", ErrIllegalState)
	}
	removed, err := s.cfg.repo.PurgeStopped(ctx)
	if err != nil {
		return 0, mapRepoErr(err)
	}
	s.stoppedCount = 0
	return removed, nil
}

func (s *Scheduler) handleMovePosition(ctx context.Context, id task.TaskID, pos int, origin QueueMoveOrigin) (int, error) {
	if s.shuttingDown {
		return 0, ErrSchedulerClosed
	}
	entry, err := s.lookupOrLoadEntry(ctx, id)
	if err != nil {
		return 0, err
	}
	if !isWaitingReportState(entry.task.State) {
		return 0, fmt.Errorf("%w: movePosition requires pending or paused state, got %s", ErrIllegalState, entry.task.State)
	}

	waiting := s.sortedWaitingEntries()
	curIdx := slices.IndexFunc(waiting, func(e *taskEntry) bool { return e.task.ID == entry.task.ID })
	if curIdx < 0 {
		return 0, ErrNotFound
	}
	targetIdx, err := computeTargetPosition(curIdx, len(waiting), pos, origin)
	if err != nil {
		return 0, err
	}
	if targetIdx == curIdx {
		return curIdx, nil
	}

	reordered := moveEntry(waiting, curIdx, targetIdx)
	now := s.cfg.clock.Now()
	updates := make([]ports.QueueOrderUpdate, 0, len(reordered))
	for i, e := range reordered {
		newOrder := int64(i + 1)
		if e.task.QueueOrder != newOrder {
			updates = append(updates, ports.QueueOrderUpdate{ID: e.task.ID, QueueOrder: newOrder})
		}
	}
	if len(updates) > 0 {
		if err := s.cfg.repo.UpdateQueueOrder(ctx, updates, now); err != nil {
			return 0, mapRepoErr(err)
		}
		for i, e := range reordered {
			newOrder := int64(i + 1)
			if e.task.QueueOrder != newOrder {
				e.task.QueueOrder = newOrder
				e.task.UpdatedAt = now
			}
		}
		if int64(len(reordered))+1 > s.nextQueueOrder {
			s.nextQueueOrder = int64(len(reordered)) + 1
		}
	}
	return targetIdx, nil
}

func (s *Scheduler) handleUpdateURIs(ctx context.Context, id task.TaskID, uris []string) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	entry, err := s.lookupOrLoadEntry(ctx, id)
	if err != nil {
		return err
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.ID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID); err != nil {
		return err
	}
	if entry.task.State == task.StateFinalizing {
		return fmt.Errorf("%w: cannot update URIs while finalizing", ErrNotInterruptible)
	}
	if entry.task.State == task.StateCompleted || entry.task.State == task.StateRemoved {
		return fmt.Errorf("%w: cannot update URIs in state %s", ErrIllegalState, entry.task.State)
	}
	eng := s.findEngineForTask(&entry.task)
	if eng == nil {
		return fmt.Errorf("%w: protocol %s", ErrUnsupportedProtocol, entry.task.Protocol)
	}
	if len(uris) == 0 {
		return fmt.Errorf("%w: at least one URI is required", ErrInvalidURI)
	}
	for i, u := range uris {
		if err := task.ValidateRawURI(u); err != nil {
			return fmt.Errorf("%w: uris[%d]: %w", ErrInvalidURI, i, err)
		}
		if !eng.CanHandle(u) {
			return fmt.Errorf("%w: uris[%d] is incompatible with protocol %s", ErrInvalidURI, i, eng.Protocol())
		}
	}

	eff, err := s.resolveOptionsForTaskLayers(entry.task.Options, entry.task.Category, uris)
	if err != nil {
		return err
	}
	candidate := entry.task.Clone()
	candidate.URIs = slices.Clone(uris)
	candidate.UpdatedAt = s.cfg.clock.Now()
	if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
		return mapRepoErr(err)
	}
	entry.task = candidate

	if entry.session != nil {
		_ = entry.session.UpdateOptions(ports.SessionUpdate{
			Options: eff,
			URIs:    algebraic.Some(slices.Clone(uris)),
		})
	} else if entry.activeSessionGen != 0 {
		entry.pendingOptsUpdate = true
		entry.pendingURIUpdate = true
	}
	return nil
}

func (s *Scheduler) handleBeginShutdown(stopCtx context.Context) chan struct{} {
	s.shuttingDown = true
	if stopCtx != nil {
		_, s.shutdownHasDeadline = stopCtx.Deadline()
	} else {
		s.shutdownHasDeadline = false
	}
	if s.cfg.clock != nil {
		s.shutdownStartedAt = s.cfg.clock.Now()
	}
	if s.drainWaitCh == nil {
		s.drainWaitCh = make(chan struct{})
	}
	var entries []*taskEntry
	for _, e := range s.tasks {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	for _, e := range entries {
		s.cancelVerifier(e)
		if e.persistRetry != nil && !e.persistRetry.survivesShutdown() {
			e.persistRetry = nil
		}
		if e.task.State != task.StateFinalizing || e.activeFinalizeGen == 0 {
			s.rejectDeferredControls(e, ErrSchedulerClosed)
		}
		gen := e.activeSessionGen
		e.activeSessionGen = 0
		e.sessionBridge = nil
		e.pendingOptsUpdate = false
		e.pendingURIUpdate = false
		e.pendingFinalized = false
		sess := e.session
		sessCancel := e.sessionCancel
		e.session = nil
		e.sessionCancel = nil
		if sess != nil {
			s.spawnSessionStop(e.task.ID, gen, sess, sessCancel, true, false, stopCtx)
		} else if sessCancel != nil {
			sessCancel()
		}
	}
	if s.hasPendingRetries() {
		s.ensureRetryTimer()
	} else {
		s.stopRetryTimer()
	}
	s.rejectPendingFileDeletes(ErrSchedulerClosed)
	s.rejectQueuedFileMovesOnShutdown()
	s.checkDrainComplete()
	return s.drainWaitCh
}

func (s *Scheduler) resolveTaskOptions(t *task.Task) (option.EffectiveTaskOptions, error) {
	return s.resolveOptionsForTaskLayers(t.Options, t.Category, t.URIs)
}

func (s *Scheduler) resolveTaskDirs(eff option.EffectiveTaskOptions) (pathalg.LocalDir, algebraic.Option[pathalg.LocalDir], error) {
	var zeroDir pathalg.LocalDir
	dirs, err := task.ResolveTaskDirs(eff, s.cfg.defaultTargetDir, s.cfg.defaultTempDir, s.cfg.flavor)
	if err != nil {
		return zeroDir, algebraic.None[pathalg.LocalDir](), mapPathErr(err)
	}
	return dirs.TargetDir, dirs.TempDir, nil
}

func (s *Scheduler) validateOutputPath(rawOut string) error {
	if _, err := task.ValidateOutputPath(rawOut, s.cfg.partSuffix, s.cfg.flavor); err != nil {
		return mapPathErr(err)
	}
	return nil
}

func isEngineEnabled(eng ports.ProtocolEngine) bool {
	if eng == nil {
		return false
	}
	if opt, ok := eng.(ports.OptionalProtocolEngine); ok {
		return opt.IsEnabled()
	}
	return true
}

func (s *Scheduler) findEngineForTask(t *task.Task) ports.ProtocolEngine {
	if len(t.URIs) > 0 {
		for _, eng := range s.cfg.engines {
			if isEngineEnabled(eng) && eng.Protocol() == t.Protocol && eng.CanHandle(t.URIs[0]) {
				return eng
			}
		}
	}
	for _, eng := range s.cfg.engines {
		if isEngineEnabled(eng) && eng.Protocol() == t.Protocol {
			return eng
		}
	}
	return nil
}

func shouldSeedTask(t *task.Task, eff option.EffectiveTaskOptions) bool {
	if t.Protocol != task.ProtocolBitTorrent {
		return false
	}
	if dur, ok := eff.SeedTime.Duration(); ok && dur.Std() == 0 {
		return false
	}
	return true
}

func computeTargetPosition(curIdx, total, pos int, origin QueueMoveOrigin) (int, error) {
	var target int
	switch origin {
	case QueueStart:
		target = pos
	case QueueCurrent:
		target = curIdx + pos
	case QueueEnd:
		target = (total - 1) + pos
	default:
		return 0, fmt.Errorf("%w: invalid queue move origin %v", ErrInvalidOption, origin)
	}
	if target < 0 {
		return 0, nil
	}
	if target >= total {
		return total - 1, nil
	}
	return target, nil
}

func moveEntry(entries []*taskEntry, from, to int) []*taskEntry {
	out := slices.Clone(entries)
	item := out[from]
	if from < to {
		copy(out[from:to], out[from+1:to+1])
	} else {
		copy(out[to+1:from+1], out[to:from])
	}
	out[to] = item
	return out
}
