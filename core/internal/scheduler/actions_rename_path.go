package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type RenamePathRequest struct {
	OldPath, NewPath string
	AutoResume       bool
}

type (
	ctrlRenamePath struct {
		ctx   context.Context
		gid   task.GID
		req   RenamePathRequest
		reply chan taskResult
	}
	fileRenamePair struct {
		from, to pathalg.LocalRootedDest
	}
	fileRenamePlan struct {
		gid                      task.GID
		rootDir                  pathalg.LocalDir
		partSuffix               string
		postFinalize, renameDisk bool
		segLenDelta              int
		files                    []task.TaskFile
		updates                  map[int]pathalg.LocalRootedDest
	}
)

func (ctrlRenamePath) isSchedCtrl() {}

func (s *Scheduler) RenamePath(ctx context.Context, gid task.GID, req RenamePathRequest) (*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	res, err := sendCtrlVal(ctx, s, func(reply chan taskResult) schedCtrl {
		return ctrlRenamePath{ctx: ctx, gid: gid, req: req, reply: reply}
	})
	return res.task, firstErr(err, res.err)
}

func (s *Scheduler) addPendingRenameProtection(
	protTargets map[targetSlotKey]struct{}, protParts map[partPathKey]struct{},
	mv *pendingFileMove, flavor pathalg.LocalPathFlavor,
) {
	renamed := mv.task.Clone()
	applyFileRenameUpdates(&renamed, mv.fileUpdates)
	if isPostFinalizeTask(&renamed) || !renamed.State.IsTerminal() {
		addTaskTargetKeys(protTargets, &renamed, flavor)
	}
	if !isPostFinalizeTask(&renamed) {
		s.protectDirectTaskParts(protParts, &renamed, flavor)
	}
}

func (s *Scheduler) handleRenamePath(c ctrlRenamePath) {
	if s.shuttingDown {
		sendTaskResult(c.reply, taskResult{err: ErrSchedulerClosed})
	} else if oldDest, err := pathalg.ParseLocalRootedDestFor(c.req.OldPath, s.cfg.flavor); err != nil {
		sendTaskResult(c.reply, taskResult{err: mapPathErr(err)})
	} else if newDest, err := pathalg.ParseLocalRootedDestFor(c.req.NewPath, s.cfg.flavor); err != nil {
		sendTaskResult(c.reply, taskResult{err: mapPathErr(err)})
	} else if entry, err := s.lookupOrLoadEntry(c.ctx, c.gid); err != nil {
		sendTaskResult(c.reply, taskResult{err: err})
	} else if updates, resumeAfter, samePath, err := s.admitRenamePath(entry, oldDest, newDest, c.req.AutoResume); err != nil {
		sendTaskResult(c.reply, taskResult{err: err})
	} else if samePath {
		cp := entry.task.Clone()
		sendTaskResult(c.reply, taskResult{task: &cp})
	} else {
		p := &pendingFileMove{
			task: entry.task.Clone(), isRename: true,
			segLenDelta: len(newDest.Segments()) - len(oldDest.Segments()),
			fileUpdates: updates, resumeAfter: resumeAfter, reply: c.reply,
		}
		if s.isTaskDraining(entry.task.ID) {
			s.pendingFileMoves[entry.task.ID] = p
			return
		}
		s.launchFileMove(p)
	}
}

func (s *Scheduler) admitRenamePath(
	entry *taskEntry, oldDest, newDest pathalg.LocalRootedDest, autoResume bool,
) (map[int]pathalg.LocalRootedDest, bool, bool, error) {
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return nil, false, false, fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.GID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID, entry.task.GID); err != nil {
		return nil, false, false, err
	}
	if entry.persistRetry != nil {
		return nil, false, false, fmt.Errorf("%w: task %s has pending persistence retry", ErrIllegalState, entry.task.GID)
	}
	isRunning := false
	switch entry.task.State {
	case task.StateFinalizing:
		return nil, false, false, fmt.Errorf("%w: cannot rename path while finalizing", ErrNotInterruptible)
	case task.StateVerifying, task.StateRemoved:
		return nil, false, false, fmt.Errorf("%w: cannot rename path in state %s", ErrIllegalState, entry.task.State)
	case task.StateActive, task.StateResolving, task.StateSeeding:
		isRunning = true
	case task.StatePending, task.StatePaused, task.StateCompleted, task.StateError:
		if entry.hasLiveWorker() {
			return nil, false, false, fmt.Errorf("%w: task %s has an active worker", ErrIllegalState, entry.task.GID)
		}
	default:
		return nil, false, false, fmt.Errorf("%w: cannot rename path in state %s", ErrIllegalState, entry.task.State)
	}
	updates, samePath, err := computeRenamePathUpdates(entry.task.Files, oldDest, newDest, s.cfg.partSuffix, s.cfg.flavor)
	if err != nil || samePath || !isRunning {
		return updates, false, samePath, err
	}
	if !autoResume {
		return nil, false, false, fmt.Errorf("%w: cannot rename path of active task %s without auto-resume", ErrIllegalState, entry.task.GID)
	}
	return updates, true, false, s.applyTransition(entry, &fsm.InputPause{Force: false})
}

func (s *Scheduler) launchFileRename(id task.TaskID, p *pendingFileMove) {
	plan, err := s.buildFileRenamePlan(p)
	if err != nil {
		s.finishFileMove(id, p, nil, err)
		return
	}
	if plan.renameDisk && s.finalizer != nil {
		reserved := p.task.Clone()
		applyFileRenameUpdates(&reserved, p.fileUpdates)
		s.finalizer.ReserveTaskSlots(&reserved)
		p.slotsReserved = true
	}
	p.inFlight = true
	s.pendingFileMoves[id] = p
	if err := s.workerNursery.Go(func(_ context.Context) error {
		renamed, renErr := executeFileRenamePlan(s.runCtx, s.cfg.fs, plan)
		hasCleanup := slices.ContainsFunc(renamed, func(rp fileRenamePair) bool { return len(rp.from.DirSegments()) > 0 })
		ctrl := ctrlFileMoveDone{
			id: id, phase: fileMovePhaseExec, err: renErr, diskChg: len(renamed) > 0, cleanup: hasCleanup,
			postWork: func(rollback bool) {
				if rollback {
					rollbackFileRenamePlan(s.cfg.fs, plan.rootDir, renamed)
					return
				}
				froms := make([]pathalg.LocalRootedDest, len(renamed))
				for i, pair := range renamed {
					froms[i] = pair.from
				}
				RemoveEmptyParentSubdirs(s.cfg.fs, plan.rootDir, froms)
			},
		}
		if !s.actor.SendControl(ctrl) && renErr == nil {
			rollbackFileRenamePlan(s.cfg.fs, plan.rootDir, renamed)
		}
		return nil
	}); err != nil {
		s.finishFileMove(id, p, nil, err)
	}
}

func applyFileRenameUpdates(t *task.Task, updates map[int]pathalg.LocalRootedDest) {
	for idx, nextRel := range updates {
		if idx >= 0 && idx < len(t.Files) {
			t.Files[idx].RelPath = nextRel
		}
	}
	if _, ok := updates[0]; ok && len(t.Files) == 1 && t.Options.Out.IsSome() {
		t.Options.Out = algebraic.Some(t.Files[0].RelPath.SlashPath())
	}
}

func computeRenamePathUpdates(
	files []task.TaskFile, oldDest, newDest pathalg.LocalRootedDest, partSuffix string, flavor pathalg.LocalPathFlavor,
) (map[int]pathalg.LocalRootedDest, bool, error) {
	oldSegs, newSegs := oldDest.Segments(), newDest.Segments()
	updates := make(map[int]pathalg.LocalRootedDest)
	segEq := func(x, y string) bool { return normalizePathKey(x, flavor) == normalizePathKey(y, flavor) }
	for i, tf := range files {
		if !tf.RelPath.IsValid() {
			continue
		}
		segs := tf.RelPath.Segments()
		if len(segs) < len(oldSegs) || !slices.EqualFunc(segs[:len(oldSegs)], oldSegs, segEq) {
			continue
		}
		nextDest := newDest
		if len(segs) > len(oldSegs) {
			var err error
			if nextDest, err = pathalg.LocalRootedDestFromComponentsFor(flavor, append(slices.Clone(newSegs), segs[len(oldSegs):]...)...); err != nil {
				return nil, false, mapPathErr(err)
			}
		}
		if _, err := nextDest.WithSuffix(partSuffix); err != nil {
			return nil, false, mapPathErr(err)
		}
		updates[i] = nextDest
	}
	if len(updates) == 0 {
		return nil, false, fmt.Errorf("%w: path %s not found in task", ErrNotFound, oldDest.SlashPath())
	}
	if oldDest.Equal(newDest) {
		return nil, true, nil
	}
	return updates, false, checkIntraTaskPathConflicts(files, updates, partSuffix, flavor)
}

func checkIntraTaskPathConflicts(files []task.TaskFile, updates map[int]pathalg.LocalRootedDest, partSuffix string, flavor pathalg.LocalPathFlavor) error {
	fileKeys, dirKeys := make(map[string]struct{}, len(files)*2), make(map[string]struct{})
	for i, tf := range files {
		rel := tf.RelPath
		if next, ok := updates[i]; ok {
			rel = next
		}
		if !rel.IsValid() {
			continue
		}
		fk := normalizePathKey(rel.SlashPath(), flavor)
		if _, dup := fileKeys[fk]; dup {
			return fmt.Errorf("%w: %s", ErrFileConflict, rel.SlashPath())
		}
		fileKeys[fk] = struct{}{}
		partDest, err := rel.WithSuffix(partSuffix)
		if err != nil {
			return mapPathErr(err)
		}
		pk := normalizePathKey(partDest.SlashPath(), flavor)
		if _, dup := fileKeys[pk]; dup {
			return fmt.Errorf("%w: %s", ErrFileConflict, partDest.SlashPath())
		}
		fileKeys[pk] = struct{}{}
		segs := rel.DirSegments()
		for j := range segs {
			dirKeys[normalizePathKey(strings.Join(segs[:j+1], "/"), flavor)] = struct{}{}
		}
	}
	for fk := range fileKeys {
		if _, clash := dirKeys[fk]; clash {
			return fmt.Errorf("%w: path %s conflicts with directory", ErrFileConflict, fk)
		}
	}
	return nil
}

func (s *Scheduler) buildFileRenamePlan(p *pendingFileMove) (fileRenamePlan, error) {
	t := &p.task
	postFin := isPostFinalizeTask(t)
	rootDir := t.TargetDir
	if !postFin {
		rootDir = t.TempDir.OrElse(t.TargetDir)
	}
	needsDisk := rootDir.IsValid() && (postFin || hasAnyTaskProgress(t) || t.CompletedAt.IsSome())
	plan := fileRenamePlan{
		gid: t.GID, rootDir: rootDir, partSuffix: s.cfg.partSuffix,
		postFinalize: postFin, renameDisk: needsDisk, segLenDelta: p.segLenDelta,
		files: slices.Clone(t.Files), updates: p.fileUpdates,
	}
	if !needsDisk {
		return plan, nil
	}
	protTargets, protParts, err := s.buildProtectionSetsForRecheck(s.persistCtx(), t.ID)
	if err != nil {
		return fileRenamePlan{}, err
	}
	for idx, nextRel := range p.fileUpdates {
		if idx < 0 || idx >= len(t.Files) || !t.Files[idx].Selected {
			continue
		}
		if postFin {
			if _, clash := protTargets[makeTargetSlotKey(rootDir, nextRel, s.cfg.flavor)]; clash {
				return fileRenamePlan{}, fmt.Errorf("%w: %s", ErrFileConflict, nextRel.SlashPath())
			}
		} else if part, pErr := nextRel.WithSuffix(s.cfg.partSuffix); pErr == nil {
			if _, clash := protParts[makePartPathKey(rootDir, part, s.cfg.flavor)]; clash {
				return fileRenamePlan{}, fmt.Errorf("%w: %s", ErrFileConflict, part.SlashPath())
			}
		}
	}
	return plan, nil
}

func executeFileRenamePlan(ctx context.Context, fs ports.ScopedRootFS, plan fileRenamePlan) ([]fileRenamePair, error) {
	if err := ctx.Err(); err != nil || !plan.renameDisk {
		return nil, err
	}
	pairs, err := collectFileRenamePairs(fs, plan)
	if err != nil || len(pairs) == 0 {
		return nil, err
	}
	sortRenamePairs(pairs, plan.segLenDelta)
	if err := checkRenameDiskConflicts(fs, plan.rootDir, pairs); err != nil {
		return nil, err
	}
	var renamed []fileRenamePair
	for _, pair := range pairs {
		if err := renameSingleFilePair(ctx, fs, plan.rootDir, pair, &renamed); err != nil {
			rollbackFileRenamePlan(fs, plan.rootDir, renamed)
			return nil, err
		}
	}
	touched := make([]pathalg.LocalRootedDest, 0, len(renamed)*2)
	for _, pair := range renamed {
		touched = append(touched, pair.from, pair.to)
	}
	if err := SyncMovedDirs(fs, plan.rootDir, touched); err != nil {
		rollbackFileRenamePlan(fs, plan.rootDir, renamed)
		return nil, err
	}
	return renamed, nil
}

func checkRenameDiskConflicts(fs ports.ScopedRootFS, rootDir pathalg.LocalDir, pairs []fileRenamePair) error {
	flavor := rootDir.Flavor()
	srcKeys := make(map[string]struct{}, len(pairs))
	for _, pair := range pairs {
		srcKeys[normalizePathKey(pair.from.SlashPath(), flavor)] = struct{}{}
	}
	for _, pair := range pairs {
		if _, selfSrc := srcKeys[normalizePathKey(pair.to.SlashPath(), flavor)]; selfSrc {
			continue
		}
		if exists, err := fileExistsInRoot(fs, rootDir, pair.to); err != nil {
			return err
		} else if exists {
			return fmt.Errorf("%w: %s", ErrFileConflict, pair.to.SlashPath())
		}
	}
	return nil
}

func collectFileRenamePairs(fs ports.ScopedRootFS, plan fileRenamePlan) ([]fileRenamePair, error) {
	var pairs []fileRenamePair
	for idx, newRel := range plan.updates {
		if idx < 0 || idx >= len(plan.files) || !plan.files[idx].Selected || !plan.files[idx].RelPath.IsValid() {
			continue
		}
		oldTF := plan.files[idx]
		fromDest, toDest := oldTF.RelPath, newRel
		if !plan.postFinalize {
			partDest, exists, err := resolveTaskPartDest(fs, plan.rootDir, plan.gid, oldTF, plan.partSuffix)
			if err != nil {
				return nil, err
			}
			if !exists {
				continue
			}
			fromDest = partDest
			var toErr error
			if oldStep0, sErr := step0PartDestFor(plan.gid, oldTF.Index, oldTF.RelPath, plan.partSuffix); sErr == nil && partDest.Equal(oldStep0) {
				toDest, toErr = step0PartDestFor(plan.gid, oldTF.Index, newRel, plan.partSuffix)
			} else {
				toDest, toErr = newRel.WithSuffix(plan.partSuffix)
			}
			if toErr != nil {
				return nil, mapPathErr(toErr)
			}
			if fromDest.Equal(toDest) {
				continue
			}
		}
		pairs = append(pairs, fileRenamePair{from: fromDest, to: toDest})
	}
	return pairs, nil
}

func renameSingleFilePair(ctx context.Context, fs ports.ScopedRootFS, rootDir pathalg.LocalDir, pair fileRenamePair, renamed *[]fileRenamePair) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureParentDirs(fs, rootDir, pair.to); err != nil {
		return err
	}
	if err := fs.WithRoot(rootDir, func(root ports.RootHandle) error { return root.Rename(pair.from, pair.to) }); err != nil {
		RemoveEmptyParentSubdirs(fs, rootDir, []pathalg.LocalRootedDest{pair.to})
		return err
	}
	*renamed = append(*renamed, pair)
	return nil
}

func sortRenamePairs(pairs []fileRenamePair, delta int) {
	slices.SortFunc(pairs, func(a, b fileRenamePair) int {
		if d := cmp.Compare(len(a.from.Segments()), len(b.from.Segments())); delta != 0 && d != 0 {
			if delta > 0 {
				return -d
			}
			return d
		}
		return cmp.Compare(a.from.SlashPath(), b.from.SlashPath())
	})
}

func rollbackFileRenamePlan(fs ports.ScopedRootFS, rootDir pathalg.LocalDir, renamed []fileRenamePair) {
	toDests := make([]pathalg.LocalRootedDest, 0, len(renamed))
	for i := len(renamed) - 1; i >= 0; i-- {
		pair := renamed[i]
		toDests = append(toDests, pair.to)
		_ = ensureParentDirs(fs, rootDir, pair.from)
		_ = fs.WithRoot(rootDir, func(root ports.RootHandle) error { return root.Rename(pair.to, pair.from) })
	}
	RemoveEmptyParentSubdirs(fs, rootDir, toDests)
}

func normalizePathKey(s string, flavor pathalg.LocalPathFlavor) string {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(s)
	}
	return s
}
