package scheduler

import (
	"context"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
)

type MoveLocationRequest struct {
	Dir                           string
	MoveFiles, AutoResume, Resume bool
}

type fileMovePhase uint8

const (
	fileMovePhaseExec fileMovePhase = iota + 1
	fileMovePhaseFinish
)

type (
	ctrlMoveLocation struct {
		ctx   context.Context
		id    task.TaskID
		req   MoveLocationRequest
		reply chan taskResult
	}
	ctrlFileMoveDone struct {
		id               task.TaskID
		phase            fileMovePhase
		res              FileMoveExecResult
		task             *task.Task
		err              error
		diskChg, cleanup bool
		postWork         func(rollback bool)
	}
	pendingFileMove struct {
		task                                            task.Task
		dstDir                                          pathalg.LocalDir
		moveFiles, resumeAfter, inFlight, slotsReserved bool
		plan                                            FileMovePlan
		reply                                           chan taskResult
		isRename, diskChg                               bool
		segLenDelta                                     int
		fileUpdates                                     map[int]pathalg.LocalRootedDest
		postWork                                        func(rollback bool)
	}
)

func (ctrlMoveLocation) isSchedCtrl() {}
func (ctrlFileMoveDone) isSchedCtrl() {}

func (s *Scheduler) MoveLocation(ctx context.Context, id task.TaskID, req MoveLocationRequest) (*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !id.IsValid() {
		return nil, fmt.Errorf("%w: invalid task id", ErrNotFound)
	}
	res, err := sendCtrlVal(ctx, s, func(reply chan taskResult) schedCtrl {
		return ctrlMoveLocation{ctx: ctx, id: id, req: req, reply: reply}
	})
	return res.task, firstErr(err, res.err)
}

func (s *Scheduler) rejectIfPendingFileMove(id task.TaskID) error {
	if _, moving := s.pendingFileMoves[id]; moving {
		return fmt.Errorf("%w: task %s is pending file move", ErrIllegalState, id)
	}
	return nil
}

func (s *Scheduler) hasPendingFileMove(id task.TaskID) bool {
	_, moving := s.pendingFileMoves[id]
	return moving
}

func (s *Scheduler) anyPendingFileMove(pred func(*pendingFileMove) bool) bool {
	for _, p := range s.pendingFileMoves {
		if p != nil && pred(p) {
			return true
		}
	}
	return false
}

func (s *Scheduler) hasInFlightFileMoves() bool {
	return s.anyPendingFileMove(func(p *pendingFileMove) bool { return p.inFlight })
}

func (s *Scheduler) hasTerminalPendingFileMove() bool {
	return s.anyPendingFileMove(func(p *pendingFileMove) bool { return p.task.State.IsTerminal() })
}

func (s *Scheduler) clearPendingFileMoveAutoResume(id task.TaskID) {
	if p, ok := s.pendingFileMoves[id]; ok {
		p.resumeAfter = false
	}
}

func (s *Scheduler) clearAllPendingFileMoveAutoResume() {
	for _, p := range s.pendingFileMoves {
		if p != nil {
			p.resumeAfter = false
		}
	}
}

func (s *Scheduler) rejectQueuedFileMovesOnShutdown() {
	for id, p := range s.pendingFileMoves {
		p.resumeAfter = false
		if !p.inFlight {
			delete(s.pendingFileMoves, id)
			sendTaskResult(p.reply, taskResult{err: ErrSchedulerClosed})
		}
	}
}

func (s *Scheduler) addPendingMoveProtection(
	protTargets map[targetSlotKey]struct{}, protParts map[partPathKey]struct{},
	mv *pendingFileMove, flavor pathalg.LocalPathFlavor,
) {
	if mv != nil && mv.isRename {
		s.addPendingRenameProtection(protTargets, protParts, mv, flavor)
		return
	}
	if mv == nil || !mv.dstDir.IsValid() {
		return
	}
	postFin := isPostFinalizeTask(&mv.task)
	for _, tf := range mv.task.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		if postFin || !mv.task.State.IsTerminal() {
			protTargets[makeTargetSlotKey(mv.dstDir, tf.RelPath, flavor)] = struct{}{}
		}
		if !postFin && mv.task.TempDir.IsNone() {
			if p, err := tf.RelPath.WithSuffix(s.cfg.partSuffix); err == nil {
				protParts[makePartPathKey(mv.dstDir, p, flavor)] = struct{}{}
			}
			if mv.task.ID.IsValid() {
				if sp, err := step0PartDestFor(mv.task.ID, tf.Index, tf.RelPath, s.cfg.partSuffix); err == nil {
					protParts[makePartPathKey(mv.dstDir, sp, flavor)] = struct{}{}
				}
			}
		}
	}
}

func (s *Scheduler) handleMoveLocation(c ctrlMoveLocation) {
	if s.shuttingDown {
		sendTaskResult(c.reply, taskResult{err: ErrSchedulerClosed})
	} else if dstDir, err := pathalg.ParseLocalDirFor(c.req.Dir, s.cfg.flavor); err != nil {
		sendTaskResult(c.reply, taskResult{err: mapPathErr(err)})
	} else if entry, err := s.lookupOrLoadEntry(c.ctx, c.id); err != nil {
		sendTaskResult(c.reply, taskResult{err: err})
	} else if resumeAfter, sameDir, err := s.admitMoveLocation(entry, dstDir, c.req.AutoResume, c.req.Resume); err != nil {
		sendTaskResult(c.reply, taskResult{err: err})
	} else if sameDir {
		s.pinSameDirOption(c.ctx, entry, dstDir, resumeAfter, c.reply)
	} else {
		p := &pendingFileMove{
			task: entry.task.Clone(), dstDir: dstDir,
			moveFiles: c.req.MoveFiles, resumeAfter: resumeAfter, reply: c.reply,
		}
		if s.isTaskDraining(entry.task.ID) {
			s.pendingFileMoves[entry.task.ID] = p
			return
		}
		s.launchFileMove(p)
	}
}

func (s *Scheduler) pinSameDirOption(ctx context.Context, entry *taskEntry, dstDir pathalg.LocalDir, resumeAfter bool, reply chan taskResult) {
	if curDir, ok := entry.task.Options.Dir.Get(); !ok || curDir != dstDir.Raw() {
		candidate := entry.task.Clone()
		candidate.Options.Dir, candidate.UpdatedAt = algebraic.Some(dstDir.Raw()), s.cfg.clock.Now()
		if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
			sendTaskResult(reply, taskResult{err: mapRepoErr(err)})
			return
		}
		entry.task = candidate
	}
	if resumeAfter {
		if err := s.applyTransition(entry, &fsm.InputUnpause{}); err != nil {
			sendTaskResult(reply, taskResult{err: err})
			return
		}
	}
	cp := entry.task.Clone()
	sendTaskResult(reply, taskResult{task: &cp})
}

func (s *Scheduler) admitMoveLocation(entry *taskEntry, dstDir pathalg.LocalDir, autoResume, resume bool) (resumeAfter, sameDir bool, err error) {
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return false, false, fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.ID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID); err != nil {
		return false, false, err
	}
	if entry.persistRetry != nil {
		return false, false, fmt.Errorf("%w: task %s has pending persistence retry", ErrIllegalState, entry.task.ID)
	}
	sameDir = entry.task.TargetDir.IsValid() && normalizeDirKey(entry.task.TargetDir, s.cfg.flavor) == normalizeDirKey(dstDir, s.cfg.flavor)
	switch entry.task.State {
	case task.StateFinalizing:
		return false, false, fmt.Errorf("%w: cannot move location while finalizing", ErrNotInterruptible)
	case task.StateVerifying, task.StateRemoved:
		return false, false, fmt.Errorf("%w: cannot move location in state %s", ErrIllegalState, entry.task.State)
	case task.StateActive, task.StateResolving, task.StateSeeding:
		if sameDir {
			return false, true, nil
		}
		if !autoResume {
			return false, false, fmt.Errorf("%w: cannot move active task %s without auto-resume", ErrIllegalState, entry.task.ID)
		}
		return true, false, s.applyTransition(entry, &fsm.InputPause{Force: false})
	case task.StatePaused, task.StateError:
		if entry.hasLiveWorker() {
			return false, false, fmt.Errorf("%w: task %s has an active worker", ErrIllegalState, entry.task.ID)
		}
		return resume, sameDir, nil
	case task.StatePending, task.StateCompleted:
		if entry.hasLiveWorker() {
			return false, false, fmt.Errorf("%w: task %s has an active worker", ErrIllegalState, entry.task.ID)
		}
		return false, sameDir, nil
	default:
		return false, false, fmt.Errorf("%w: cannot move location in state %s", ErrIllegalState, entry.task.State)
	}
}

func (s *Scheduler) maybeStartPendingFileMove(id task.TaskID) {
	if p, ok := s.pendingFileMoves[id]; ok && !p.inFlight && !s.shuttingDown && !s.isTaskDraining(id) {
		s.launchFileMove(p)
	}
}

func (s *Scheduler) launchFileMove(p *pendingFileMove) {
	id := p.task.ID
	if s.shuttingDown {
		s.finishFileMove(id, p, nil, ErrSchedulerClosed)
		return
	}
	if entry, tracked := s.tasks[id]; tracked {
		p.task = entry.task.Clone()
	}
	if p.isRename {
		s.launchFileRename(id, p)
		return
	}
	plan, err := s.buildFileMovePlan(&p.task, p.dstDir, p.moveFiles)
	if err != nil {
		s.finishFileMove(id, p, nil, err)
		return
	}
	if plan.MoveFiles && s.finalizer != nil {
		reserved := p.task.Clone()
		reserved.TargetDir, reserved.TempDir = p.dstDir, algebraic.None[pathalg.LocalDir]()
		s.finalizer.ReserveTaskSlots(&reserved)
		p.slotsReserved = true
	}
	p.plan, p.inFlight = plan, true
	s.pendingFileMoves[id] = p
	if err := s.workerNursery.Go(func(_ context.Context) error {
		execRes, moveErr := ExecuteFileMovePlan(s.runCtx, s.cfg.fs, plan)
		if !s.actor.SendControl(ctrlFileMoveDone{id: id, phase: fileMovePhaseExec, res: execRes, err: moveErr}) && moveErr == nil {
			RollbackFileMovePlan(s.cfg.fs, plan, execRes)
		}
		return nil
	}); err != nil {
		s.finishFileMove(id, p, nil, err)
	}
}

func (s *Scheduler) buildFileMovePlan(t *task.Task, dstDir pathalg.LocalDir, moveFiles bool) (FileMovePlan, error) {
	postFin := isPostFinalizeTask(t)
	needsDiskMove := moveFiles && t.TargetDir.IsValid() &&
		(postFin || (t.TempDir.IsNone() && (hasAnyTaskProgress(t) || t.CompletedAt.IsSome())))
	plan := FileMovePlan{
		TaskID: t.ID, SrcDir: t.TargetDir, DstDir: dstDir,
		PartSuffix: s.cfg.partSuffix, PostFinalize: postFin, MoveFiles: needsDiskMove, CreateDstDir: moveFiles, Files: slices.Clone(t.Files),
	}
	if !needsDiskMove {
		return plan, nil
	}
	protTargets, protParts, err := s.buildProtectionSetsForRecheck(s.persistCtx(), t.ID)
	if err != nil {
		return FileMovePlan{}, err
	}
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		if postFin {
			if _, clash := protTargets[makeTargetSlotKey(dstDir, tf.RelPath, s.cfg.flavor)]; clash {
				return FileMovePlan{}, fmt.Errorf("%w: %s", ErrFileConflict, tf.RelPath.SlashPath())
			}
			continue
		}
		if p, pErr := tf.RelPath.WithSuffix(s.cfg.partSuffix); pErr == nil {
			if _, clash := protParts[makePartPathKey(dstDir, p, s.cfg.flavor)]; clash {
				return FileMovePlan{}, fmt.Errorf("%w: %s", ErrFileConflict, p.SlashPath())
			}
		}
	}
	return plan, nil
}

func (s *Scheduler) handleFileMoveDone(c ctrlFileMoveDone) {
	p, ok := s.pendingFileMoves[c.id]
	if !ok {
		return
	}
	if c.phase == fileMovePhaseFinish || c.err != nil {
		s.finishFileMove(c.id, p, c.task, c.err)
		return
	}
	p.diskChg, p.postWork = c.diskChg, c.postWork
	var candidate task.Task
	entry, tracked := s.tasks[c.id]
	if tracked {
		candidate = entry.task.Clone()
	} else {
		fresh, getErr := s.cfg.repo.GetTask(s.persistCtx(), c.id)
		if getErr != nil {
			s.failFileMoveDB(c.id, p, c.res, mapRepoErr(getErr))
			return
		}
		candidate = fresh.Clone()
	}
	if p.isRename {
		applyFileRenameUpdates(&candidate, p.fileUpdates)
		candidate.UpdatedAt = s.cfg.clock.Now()
	} else {
		candidate.TargetDir, candidate.Options.Dir, candidate.UpdatedAt = p.dstDir, algebraic.Some(p.dstDir.Raw()), s.cfg.clock.Now()
	}
	if err := s.cfg.repo.UpdateTask(s.persistCtx(), &candidate); err != nil {
		s.failFileMoveDB(c.id, p, c.res, mapRepoErr(err))
		return
	}
	if tracked {
		entry.task = candidate
	}
	cp := candidate.Clone()
	if c.cleanup || c.res.HasSourceCleanup() {
		s.spawnFileMovePostWork(c.id, p, c.res, &cp, nil, false)
		return
	}
	s.finishFileMove(c.id, p, &cp, nil)
}

func (s *Scheduler) failFileMoveDB(id task.TaskID, p *pendingFileMove, res FileMoveExecResult, dbErr error) {
	if p.diskChg || res.HasDiskChanges() {
		s.spawnFileMovePostWork(id, p, res, nil, dbErr, true)
		return
	}
	s.finishFileMove(id, p, nil, dbErr)
}

func (s *Scheduler) spawnFileMovePostWork(
	id task.TaskID, p *pendingFileMove, execRes FileMoveExecResult, updated *task.Task, finalErr error, rollback bool,
) {
	plan, postWork := p.plan, p.postWork
	run := func(rb bool) {
		if postWork != nil {
			postWork(rb)
		} else if rb {
			RollbackFileMovePlan(s.cfg.fs, plan, execRes)
		} else {
			CleanupFileMoveSources(s.cfg.fs, plan, execRes)
		}
	}
	if err := s.workerNursery.Go(func(_ context.Context) error {
		run(rollback)
		s.actor.SendControl(ctrlFileMoveDone{id: id, phase: fileMovePhaseFinish, task: updated, err: finalErr})
		return nil
	}); err != nil {
		if rollback {
			run(true)
		}
		s.finishFileMove(id, p, updated, finalErr)
	}
}

func (s *Scheduler) finishFileMove(id task.TaskID, p *pendingFileMove, updated *task.Task, err error) {
	delete(s.pendingFileMoves, id)
	if p.slotsReserved && s.finalizer != nil {
		s.finalizer.ReleaseTaskSlots(id)
	}
	if !s.shuttingDown {
		if err == nil && p.resumeAfter {
			updated, err = s.resumeAfterFileMove(id)
		} else if !s.bootstrapMode {
			s.tryScheduleNext()
			if err == nil {
				if entry, tracked := s.tasks[id]; tracked {
					cp := entry.task.Clone()
					updated = &cp
				}
			}
		}
	}
	sendTaskResult(p.reply, taskResult{task: updated, err: err})
	s.checkDrainComplete()
}

func (s *Scheduler) resumeAfterFileMove(id task.TaskID) (*task.Task, error) {
	entry, err := s.lookupOrLoadEntry(s.persistCtx(), id)
	if err != nil {
		if !s.bootstrapMode {
			s.tryScheduleNext()
		}
		return nil, err
	}
	if entry.task.State != task.StatePaused && entry.task.State != task.StateError {
		if !s.bootstrapMode {
			s.tryScheduleNext()
		}
		cp := entry.task.Clone()
		return &cp, nil
	}
	if err := s.applyTransition(entry, &fsm.InputUnpause{}); err != nil {
		if !s.bootstrapMode {
			s.tryScheduleNext()
		}
		return nil, err
	}
	cp := entry.task.Clone()
	return &cp, nil
}

func sendTaskResult(ch chan taskResult, out taskResult) {
	if ch != nil {
		ch <- out
	}
}
