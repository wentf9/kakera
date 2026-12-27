package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type RemoveOptions struct{ Force, Purge, DeleteFiles, OnlyIfStopped bool }

type RemoveResult struct{ DeletedFiles, Warnings []string }

type removeResult struct {
	res RemoveResult
	err error
}
type pendingFileDeleteWaiter struct {
	reply chan removeResult
	purge bool
}
type pendingFileDelete struct {
	task     task.Task
	purge    bool
	inFlight bool
	waiters  []pendingFileDeleteWaiter
}
type ctrlRemove struct {
	ctx   context.Context
	id    task.TaskID
	opts  RemoveOptions
	reply chan removeResult
}
type ctrlFileDeleteDone struct {
	id  task.TaskID
	res RemoveResult
}

func (ctrlRemove) isSchedCtrl()         {}
func (ctrlFileDeleteDone) isSchedCtrl() {}

type destSet = map[pathalg.LocalRootedDest]struct{}
type deleteRootBatch struct {
	dir         pathalg.LocalDir
	files, dirs []pathalg.LocalRootedDest
}
type fileDeletePlan struct {
	task         task.Task
	work, target deleteRootBatch
	cleaner      ports.TaskArtifactCleaner
}

func (s *Scheduler) Remove(ctx context.Context, id task.TaskID, opts RemoveOptions) (RemoveResult, error) {
	if err := s.checkOpen(ctx); err != nil {
		return RemoveResult{}, err
	}
	if !id.IsValid() {
		return RemoveResult{}, fmt.Errorf("%w: invalid task id", ErrNotFound)
	}
	reply := make(chan removeResult, 1)
	if !s.actor.SendControl(ctrlRemove{ctx: ctx, id: id, opts: opts, reply: reply}) {
		return RemoveResult{}, ErrSchedulerClosed
	}
	select {
	case out := <-reply:
		return out.res, out.err
	case <-s.actor.Done():
		return RemoveResult{}, ErrSchedulerClosed
	case <-ctx.Done():
		return RemoveResult{}, ctx.Err()
	}
}

func (s *Scheduler) handleRemove(c ctrlRemove) {
	if s.shuttingDown {
		sendRemoveResult(c.reply, removeResult{err: ErrSchedulerClosed})
	} else if entry, err := s.lookupOrLoadEntry(c.ctx, c.id); err != nil {
		sendRemoveResult(c.reply, removeResult{err: err})
	} else if err := s.rejectIfPendingFileMove(entry.task.ID); err != nil {
		sendRemoveResult(c.reply, removeResult{err: err})
	} else if c.opts.OnlyIfStopped && !entry.task.State.IsTerminal() {
		sendRemoveResult(c.reply, removeResult{
			err: fmt.Errorf("%w: task %s in state %s is not stopped", ErrIllegalState, entry.task.ID, entry.task.State),
		})
	} else if s.canDeferFinalizingControl(entry) {
		entry.deferredControls = append(entry.deferredControls, deferredControl{
			kind: deferredRemove, force: c.opts.Force, ctx: c.ctx,
			removeOpts: c.opts, removeReply: c.reply,
		})
	} else {
		s.executeRemove(entry, c.ctx, c.opts, c.reply)
	}
}

func (s *Scheduler) dispatchDeferredRemove(entry *taskEntry, d deferredControl) {
	if s.shuttingDown {
		sendRemoveResult(d.removeReply, removeResult{err: ErrSchedulerClosed})
	} else if d.ctx != nil && d.ctx.Err() != nil {
		sendRemoveResult(d.removeReply, removeResult{err: d.ctx.Err()})
	} else {
		s.executeRemove(entry, d.ctx, d.removeOpts, d.removeReply)
	}
}

func (s *Scheduler) executeRemove(entry *taskEntry, ctx context.Context, opts RemoveOptions, reply chan removeResult) {
	pre := entry.task.Clone()
	if opts.DeleteFiles {
		if ex, ok := s.pendingFileDeletes[pre.ID]; ok {
			if !ex.inFlight && isPostFinalizeTask(&pre) && !isPostFinalizeTask(&ex.task) {
				ex.task = pre
			}
			ex.purge = ex.purge || opts.Purge
			ex.waiters = append(ex.waiters, pendingFileDeleteWaiter{reply: reply, purge: opts.Purge})
			return
		}
	}
	if !entry.task.State.IsTerminal() || (!opts.Purge && entry.task.State != task.StateRemoved) {
		if err := s.applyTransition(entry, &fsm.InputRemove{Force: opts.Force}); err != nil {
			sendRemoveResult(reply, removeResult{err: err})
			return
		}
	} else if !opts.Purge && entry.task.State == task.StateRemoved && !opts.DeleteFiles {
		sendRemoveResult(reply, removeResult{err: fmt.Errorf("%w: task %s is already removed", ErrIllegalState, entry.task.ID)})
		return
	}
	if !opts.DeleteFiles {
		var err error
		if opts.Purge {
			if ctx == nil || ctx.Err() != nil {
				ctx = s.persistCtx()
			}
			err = s.purgeTaskRecord(ctx, pre.ID, false)
		}
		sendRemoveResult(reply, removeResult{err: err})
		return
	}
	delete(s.pendingPartCleanups, pre.ID)
	p := &pendingFileDelete{task: pre, purge: opts.Purge, waiters: []pendingFileDeleteWaiter{{reply: reply, purge: opts.Purge}}}
	if s.isTaskDraining(pre.ID) {
		if s.pendingFileDeletes == nil {
			s.pendingFileDeletes = map[task.TaskID]*pendingFileDelete{}
		}
		s.pendingFileDeletes[pre.ID] = p
		return
	}
	s.launchFileDelete(p)
}

func (s *Scheduler) maybeStartPendingFileDelete(id task.TaskID) {
	if p, ok := s.pendingFileDeletes[id]; ok && !p.inFlight && !s.shuttingDown && !s.isTaskDraining(id) {
		s.launchFileDelete(p)
	}
}

func (s *Scheduler) rejectPendingFileDeletes(err error) {
	for id, p := range s.pendingFileDeletes {
		delete(s.pendingFileDeletes, id)
		replyAllRemoveWaiters(p.waiters, RemoveResult{}, err)
	}
}

func (s *Scheduler) launchFileDelete(p *pendingFileDelete) {
	if s.shuttingDown {
		delete(s.pendingFileDeletes, p.task.ID)
		replyAllRemoveWaiters(p.waiters, RemoveResult{}, ErrSchedulerClosed)
		return
	}
	plan, err := s.buildFileDeletePlan(&p.task)
	if err != nil {
		delete(s.pendingFileDeletes, p.task.ID)
		replyAllRemoveWaiters(p.waiters, RemoveResult{}, err)
		return
	}
	if s.pendingFileDeletes == nil {
		s.pendingFileDeletes = map[task.TaskID]*pendingFileDelete{}
	}
	p.inFlight = true
	s.pendingFileDeletes[p.task.ID] = p
	id := p.task.ID
	if err := s.workerNursery.Go(func(_ context.Context) error {
		res := executeFileDeletePlan(s.runCtx, s.cfg.fs, plan)
		s.actor.SendControl(ctrlFileDeleteDone{id: id, res: res})
		return nil
	}); err != nil {
		delete(s.pendingFileDeletes, id)
		replyAllRemoveWaiters(p.waiters, RemoveResult{}, err)
	}
}

func (s *Scheduler) handleFileDeleteDone(c ctrlFileDeleteDone) {
	p, ok := s.pendingFileDeletes[c.id]
	if !ok {
		return
	}
	delete(s.pendingFileDeletes, c.id)
	if !p.purge {
		replyAllRemoveWaiters(p.waiters, c.res, nil)
		return
	}
	purgeErr := ErrSchedulerClosed
	if !s.shuttingDown {
		purgeErr = s.purgeTaskRecord(s.persistCtx(), c.id, true)
	}
	for _, w := range p.waiters {
		var err error
		if w.purge {
			err = purgeErr
		}
		sendRemoveResult(w.reply, removeResult{res: c.res, err: err})
	}
}

func (s *Scheduler) purgeTaskRecord(ctx context.Context, id task.TaskID, ignoreNotFound bool) error {
	if err := s.cfg.repo.DeleteTask(ctx, id); err != nil {
		if ignoreNotFound && errors.Is(err, ports.ErrNotFound) {
			return nil
		}
		return mapRepoErr(err)
	}
	delete(s.tasks, id)
	if s.stoppedCount > 0 {
		s.stoppedCount--
	}
	return nil
}

func (s *Scheduler) buildFileDeletePlan(t *task.Task) (fileDeletePlan, error) {
	terminal, err := s.cfg.repo.ListTasks(s.persistCtx(), ports.TaskQuery{
		States: []task.TaskStateKind{task.StateCompleted, task.StateError, task.StateRemoved},
		Order:  ports.TaskOrderQueueAsc,
	})
	if err != nil {
		return fileDeletePlan{}, mapRepoErr(err)
	}
	flavor, workDir := s.cfg.flavor, t.TempDir.OrElse(t.TargetDir)
	sameDir := workDir.IsValid() && t.TargetDir.IsValid() && normalizeDirKey(workDir, flavor) == normalizeDirKey(t.TargetDir, flavor)
	delTarget := isPostFinalizeTask(t)
	protTargets, protParts := s.buildDeleteProtectionSets(t.ID, terminal, flavor)
	plan := fileDeletePlan{task: t.Clone(), work: deleteRootBatch{dir: workDir}, target: deleteRootBatch{dir: t.TargetDir}}
	if cleaner, ok := s.findEngineForTask(t).(ports.TaskArtifactCleaner); ok {
		plan.cleaner = cleaner
	}
	wF, tF, wD, tD := destSet{}, destSet{}, destSet{}, destSet{}
	dst := &plan.target
	if sameDir {
		tF, tD, dst = wF, wD, &plan.work
	}
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		if workDir.IsValid() {
			s.appendDeleteWorkParts(&plan.work.files, t.ID, tf, workDir, protParts, wF, flavor)
			collectParentSubdirs(&plan.work.dirs, wD, tf.RelPath)
		}
		if t.TargetDir.IsValid() {
			appendDeleteTargetFiles(&dst.files, t.ID, tf, t.TargetDir, delTarget, protTargets, tF, flavor)
			collectParentSubdirs(&dst.dirs, tD, tf.RelPath)
		}
	}
	sortDirsDeepestFirst(plan.work.dirs)
	sortDirsDeepestFirst(plan.target.dirs)
	return plan, nil
}

func (s *Scheduler) appendDeleteWorkParts(
	dst *[]pathalg.LocalRootedDest, id task.TaskID, tf task.TaskFile, workDir pathalg.LocalDir,
	prot map[partPathKey]struct{}, seen destSet, flavor pathalg.LocalPathFlavor,
) {
	if p, err := tf.RelPath.WithSuffix(s.cfg.partSuffix); err == nil {
		if _, ok := prot[makePartPathKey(workDir, p, flavor)]; !ok {
			appendUniqueDest(dst, seen, p)
		}
	}
	if id.IsValid() {
		if sp, err := step0PartDestFor(id, tf.Index, tf.RelPath, s.cfg.partSuffix); err == nil {
			if _, ok := prot[makePartPathKey(workDir, sp, flavor)]; !ok {
				appendUniqueDest(dst, seen, sp)
			}
		}
	}
}

func appendDeleteTargetFiles(
	dst *[]pathalg.LocalRootedDest, id task.TaskID, tf task.TaskFile, targetDir pathalg.LocalDir,
	delTarget bool, prot map[targetSlotKey]struct{}, seen destSet, flavor pathalg.LocalPathFlavor,
) {
	if id.IsValid() {
		if st, err := stagingDestFor(id, tf.Index, tf.RelPath); err == nil {
			appendUniqueDest(dst, seen, st)
		}
	}
	if delTarget {
		if _, ok := prot[makeTargetSlotKey(targetDir, tf.RelPath, flavor)]; !ok {
			appendUniqueDest(dst, seen, tf.RelPath)
		}
	}
}

func (s *Scheduler) buildDeleteProtectionSets(excludeID task.TaskID, terminal []*task.Task, flavor pathalg.LocalPathFlavor) (map[targetSlotKey]struct{}, map[partPathKey]struct{}) {
	protTargets, protParts := s.finalizer.ClaimedTargetsSnapshot(excludeID), s.finalizer.ClaimedPartsSnapshot(excludeID)
	if protTargets == nil {
		protTargets = map[targetSlotKey]struct{}{}
	}
	if protParts == nil {
		protParts = map[partPathKey]struct{}{}
	}
	for _, other := range s.tasks {
		if other == nil || other.task.ID == excludeID {
			continue
		}
		if _, deleting := s.pendingFileDeletes[other.task.ID]; deleting {
			continue
		}
		addTaskTargetKeys(protTargets, &other.task, flavor)
		if s.protectsTaskParts(&other.task) {
			s.protectDirectTaskParts(protParts, &other.task, flavor)
		}
	}
	for _, other := range terminal {
		if other == nil || other.ID == excludeID {
			continue
		}
		if _, deleting := s.pendingFileDeletes[other.ID]; deleting {
			continue
		}
		if other.State == task.StateCompleted || (other.State == task.StateError && other.CompletedAt.IsSome()) {
			addTaskTargetKeys(protTargets, other, flavor)
		} else if other.State == task.StateError && other.CompletedAt.IsNone() {
			s.protectDirectTaskParts(protParts, other, flavor)
		}
	}
	for id, mv := range s.pendingFileMoves {
		if id == excludeID {
			continue
		}
		s.addPendingMoveProtection(protTargets, protParts, mv, flavor)
	}
	return protTargets, protParts
}

func addTaskTargetKeys(out map[targetSlotKey]struct{}, t *task.Task, flavor pathalg.LocalPathFlavor) {
	if t != nil && t.TargetDir.IsValid() {
		for _, tf := range t.Files {
			if tf.Selected && tf.RelPath.IsValid() {
				out[makeTargetSlotKey(t.TargetDir, tf.RelPath, flavor)] = struct{}{}
			}
		}
	}
}

func appendUniqueDest(dst *[]pathalg.LocalRootedDest, seen destSet, d pathalg.LocalRootedDest) {
	if _, dup := seen[d]; !dup {
		seen[d] = struct{}{}
		*dst = append(*dst, d)
	}
}

func collectParentSubdirs(out *[]pathalg.LocalRootedDest, seen destSet, rel pathalg.LocalRootedDest) {
	segs := rel.DirSegments()
	for i := range segs {
		if d, err := pathalg.LocalRootedDestFromComponentsFor(rel.Flavor(), segs[:i+1]...); err == nil {
			appendUniqueDest(out, seen, d)
		}
	}
}

func sortDirsDeepestFirst(dirs []pathalg.LocalRootedDest) {
	slices.SortFunc(dirs, func(a, b pathalg.LocalRootedDest) int {
		if c := cmp.Compare(len(b.Segments()), len(a.Segments())); c != 0 {
			return c
		}
		return cmp.Compare(b.SlashPath(), a.SlashPath())
	})
}

func executeFileDeletePlan(ctx context.Context, fs ports.ScopedRootFS, plan fileDeletePlan) RemoveResult {
	var res RemoveResult
	if plan.cleaner != nil {
		if err := plan.cleaner.CleanupTaskArtifacts(ctx, &plan.task); err != nil {
			res.Warnings = append(res.Warnings, redact.Text("cleanup artifacts: "+redact.Error(err)))
		}
	}
	deleteScopedEntries(fs, plan.work, &res)
	deleteScopedEntries(fs, plan.target, &res)
	return res
}

func deleteScopedEntries(fs ports.ScopedRootFS, batch deleteRootBatch, res *RemoveResult) {
	if fs == nil || !batch.dir.IsValid() || (len(batch.files) == 0 && len(batch.dirs) == 0) {
		return
	}
	err := fs.WithRoot(batch.dir, func(root ports.RootHandle) error {
		for _, dest := range batch.files {
			if rErr := root.Remove(dest); rErr == nil {
				res.DeletedFiles = append(res.DeletedFiles, formatDeletedPath(batch.dir, dest))
			} else if !errors.Is(rErr, ports.ErrNotFound) {
				res.Warnings = append(res.Warnings, redact.Text(formatDeletedPath(batch.dir, dest)+": "+redact.Error(rErr)))
			}
		}
		for _, subDir := range batch.dirs {
			if rErr := root.Remove(subDir); rErr != nil && errors.Is(rErr, ports.ErrPathEscape) {
				res.Warnings = append(res.Warnings, redact.Text(formatDeletedPath(batch.dir, subDir)+": "+redact.Error(rErr)))
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, ports.ErrNotFound) {
		res.Warnings = append(res.Warnings, redact.Text(batch.dir.Raw()+": "+redact.Error(err)))
	}
}

func formatDeletedPath(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) string {
	sep, rel := "/", dest.SlashPath()
	if dir.Flavor() == pathalg.LocalPathFlavorWindows {
		sep, rel = `\`, strings.ReplaceAll(rel, "/", `\`)
	}
	base := dir.Raw()
	if !strings.HasSuffix(base, sep) && !strings.HasSuffix(base, "/") {
		base += sep
	}
	return base + rel
}

func sendRemoveResult(ch chan removeResult, out removeResult) {
	if ch != nil {
		ch <- out
	}
}
func replyAllRemoveWaiters(waiters []pendingFileDeleteWaiter, res RemoveResult, err error) {
	for _, w := range waiters {
		sendRemoveResult(w.reply, removeResult{res: res, err: err})
	}
}
