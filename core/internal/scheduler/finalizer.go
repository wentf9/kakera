package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	verifyChunkBytes        = 64 * 1024
	verifyProgressStepBytes = 256 * 1024
	copyChunkBytes          = 64 * 1024
)

type FinalizeResult struct {
	FinalFiles   []task.TaskFile
	CleanupParts []pathalg.LocalRootedDest
}

type Finalizer struct {
	fs         ports.ScopedRootFS
	repo       ports.TaskRepo
	clock      ports.Clock
	partSuffix string

	slotMu       sync.Mutex
	claimed      map[targetSlotKey]map[task.TaskID]struct{}
	claimedParts map[partPathKey]map[task.TaskID]struct{}
	taskSlots    map[task.TaskID][]slotReservation
}

func NewFinalizer(fs ports.ScopedRootFS, repo ports.TaskRepo, clock ports.Clock, partSuffix string) (*Finalizer, error) {
	if fs == nil || repo == nil || clock == nil {
		return nil, fmt.Errorf("%w: Finalizer requires non-nil FS, Repo, and Clock", ErrInvalidConfig)
	}
	flavor := fs.LocalPathFlavor()
	if !flavor.IsValid() {
		return nil, fmt.Errorf("%w: invalid filesystem flavor %v", ErrInvalidConfig, flavor)
	}
	suffix, err := normalizePartSuffix(partSuffix, flavor)
	if err != nil {
		return nil, err
	}
	return &Finalizer{
		fs:           fs,
		repo:         repo,
		clock:        clock,
		partSuffix:   suffix,
		claimed:      make(map[targetSlotKey]map[task.TaskID]struct{}),
		claimedParts: make(map[partPathKey]map[task.TaskID]struct{}),
		taskSlots:    make(map[task.TaskID][]slotReservation),
	}, nil
}

func VerifyTaskChecksum(
	ctx context.Context,
	fs ports.ScopedRootFS,
	partSuffix string,
	t *task.Task,
	expected option.Checksum,
) error {
	return VerifyTaskChecksumWithProgress(ctx, fs, partSuffix, t, expected, nil)
}

func VerifyTaskChecksumWithProgress(
	ctx context.Context,
	fs ports.ScopedRootFS,
	partSuffix string,
	t *task.Task,
	expected option.Checksum,
	onProgress func(verified int64),
) error {
	if ctx == nil || fs == nil || t == nil {
		return fmt.Errorf("%w: invalid checksum verification arguments", ErrInvalidConfig)
	}
	if !expected.IsValid() {
		return fmt.Errorf("%w: invalid expected checksum", ErrInvalidOption)
	}
	if (len(t.Files) > 1 && t.Protocol != task.ProtocolBitTorrent) || countSelectedFiles(t.Files) > 1 {
		return fmt.Errorf("%w: task %s has multiple files; single-file checksum is not supported", ErrInvalidOption, t.GID)
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	selected, ok := firstSelectedFile(t.Files)
	if !ok {
		return fmt.Errorf("%w: task %s has no selected file to verify", ports.ErrNotFound, t.GID)
	}
	partDest, err := selected.RelPath.WithSuffix(partSuffix)
	if err != nil {
		return mapPathErr(err)
	}
	return VerifyFileChecksumWithProgress(ctx, fs, workDir, partDest, expected, onProgress)
}

func VerifyFileChecksum(
	ctx context.Context,
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	expected option.Checksum,
) error {
	return VerifyFileChecksumWithProgress(ctx, fs, dir, dest, expected, nil)
}

func VerifyFileChecksumWithProgress(
	ctx context.Context,
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	expected option.Checksum,
	onProgress func(verified int64),
) error {
	if ctx == nil || fs == nil {
		return fmt.Errorf("%w: invalid checksum verification arguments", ErrInvalidConfig)
	}
	if !expected.IsValid() {
		return fmt.Errorf("%w: invalid expected checksum", ErrInvalidOption)
	}
	hasher, err := expected.NewHasher()
	if err != nil {
		return mapOptionErr(err)
	}
	err = fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = rc.Close() }()
		return hashReaderWithContext(ctx, hasher, rc, onProgress)
	})
	if err != nil {
		return err
	}
	if !expected.Matches(hasher.Sum(nil)) {
		return fmt.Errorf("%w: %s mismatch for %s", ErrChecksumMismatch, expected.Algorithm(), dest.SlashPath())
	}
	return nil
}

type step2CommitError struct {
	err error
}

func (e *step2CommitError) Error() string {
	return e.err.Error()
}

func (e *step2CommitError) Unwrap() error {
	return e.err
}

type fileCommitPlan struct {
	fileSliceIdx     int
	fileIndex        int
	partDest         pathalg.LocalRootedDest
	finalDest        pathalg.LocalRootedDest
	alreadyCommitted bool
}

func (f *Finalizer) Finalize(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
) (FinalizeResult, error) {
	return f.finalizeWithHook(ctx, t, opts, nil, true)
}

func (f *Finalizer) finalizeForScheduler(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	onStep0 func(files []task.TaskFile, phase task.FinalizingPhase),
) (FinalizeResult, error) {
	return f.finalizeWithHook(ctx, t, opts, onStep0, false)
}

func (f *Finalizer) finalizeWithHook(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	onStep0 func(files []task.TaskFile, phase task.FinalizingPhase),
	releaseOnReturn bool,
) (FinalizeResult, error) {
	if f == nil || f.fs == nil || f.repo == nil || f.clock == nil || ctx == nil || t == nil {
		return FinalizeResult{}, fmt.Errorf("%w: nil finalizer arguments", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return FinalizeResult{}, err
	}

	working := t.Clone()
	workDir := working.TempDir.OrElse(working.TargetDir)
	targetDir := working.TargetDir
	if releaseOnReturn {
		defer f.ReleaseTaskSlots(working.ID)
	}
	if working.FinalizingPhase == task.FinalizingPhaseCopying || working.FinalizingPhase == task.FinalizingPhaseCommitted {
		f.ReserveTaskSlots(&working)
	}

	if working.FinalizingPhase == task.FinalizingPhaseCommitted {
		return f.handleAlreadyCommitted(&working, workDir, slices.Clone(working.Files))
	}
	if err := f.fs.EnsureRoot(targetDir, defaultDirPerm); err != nil {
		return FinalizeResult{}, err
	}

	if working.FinalizingPhase == task.FinalizingPhaseNone {
		resolvedFiles, newlyClaimed, step0Renames, err := f.resolveStep0Conflicts(ctx, &working, workDir, targetDir, opts)
		if err != nil {
			return FinalizeResult{}, err
		}
		working.Files = slices.Clone(resolvedFiles)
		working.FinalizingPhase = task.FinalizingPhaseCopying
		working.UpdatedAt = f.clock.Now()
		if err := f.repo.UpdateTask(ctx, &working); err != nil {
			f.rollbackStep0Renames(workDir, step0Renames)
			f.releaseTaskSlotKeys(working.ID, newlyClaimed)
			return FinalizeResult{}, mapRepoErr(err)
		}
		if onStep0 != nil {
			onStep0(slices.Clone(working.Files), task.FinalizingPhaseCopying)
		}
	}

	committedFiles := slices.Clone(working.Files)
	plans, err := f.planCopyingCommits(ctx, &working, workDir, targetDir, opts)
	if err != nil {
		return FinalizeResult{FinalFiles: committedFiles}, err
	}

	cleanupParts, err := f.executePlans(ctx, &working, workDir, targetDir, plans)
	if err != nil {
		return FinalizeResult{FinalFiles: committedFiles}, err
	}

	if err := f.repo.UpdateFinalizingPhase(ctx, working.ID, task.FinalizingPhaseCommitted, f.clock.Now()); err != nil {
		wrapped := &step2CommitError{err: mapRepoErr(err)}
		if releaseOnReturn {
			return FinalizeResult{FinalFiles: committedFiles}, wrapped
		}
		return FinalizeResult{
			FinalFiles:   committedFiles,
			CleanupParts: cleanupParts,
		}, wrapped
	}

	return FinalizeResult{
		FinalFiles:   committedFiles,
		CleanupParts: cleanupParts,
	}, nil
}

func (f *Finalizer) CleanupSourceParts(workDir pathalg.LocalDir, parts []pathalg.LocalRootedDest) error {
	if f == nil || f.fs == nil || len(parts) == 0 {
		return nil
	}
	return f.fs.WithRoot(workDir, func(root ports.RootHandle) error {
		var errs []error
		for _, part := range parts {
			if err := root.Remove(part); err != nil && !errors.Is(err, ports.ErrNotFound) {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	})
}

func (f *Finalizer) cleanupSourcePartsRemaining(
	workDir pathalg.LocalDir,
	parts []pathalg.LocalRootedDest,
) []pathalg.LocalRootedDest {
	if f == nil || f.fs == nil || len(parts) == 0 {
		return nil
	}
	var remaining []pathalg.LocalRootedDest
	entered := false
	err := f.fs.WithRoot(workDir, func(root ports.RootHandle) error {
		entered = true
		for _, part := range parts {
			if rErr := root.Remove(part); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
				remaining = append(remaining, part)
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return nil
		}
		if !entered {
			return slices.Clone(parts)
		}
	}
	return remaining
}

func (f *Finalizer) CleanupStagingFiles(t *task.Task) error {
	if f == nil || f.fs == nil || t == nil || len(t.Files) == 0 {
		return nil
	}
	err := f.fs.WithRoot(t.TargetDir, func(root ports.RootHandle) error {
		var errs []error
		for _, tf := range t.Files {
			if !tf.Selected {
				continue
			}
			stageDest, sErr := stagingDestFor(t.GID, tf.Index, tf.RelPath)
			if sErr != nil {
				continue
			}
			if rErr := root.Remove(stageDest); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
				errs = append(errs, rErr)
			}
		}
		return errors.Join(errs...)
	})
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func (f *Finalizer) handleAlreadyCommitted(
	t *task.Task,
	workDir pathalg.LocalDir,
	finalFiles []task.TaskFile,
) (FinalizeResult, error) {
	_ = f.CleanupStagingFiles(t)
	flavor := f.fs.LocalPathFlavor()
	var cleanupParts []pathalg.LocalRootedDest
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		partDest, exists, statErr := resolveTaskPartDest(f.fs, workDir, t.GID, tf, f.partSuffix)
		if statErr == nil && exists && !isOwnTaskFinalPath(t, workDir, partDest, flavor) {
			cleanupParts = append(cleanupParts, partDest)
		}
	}
	return FinalizeResult{
		FinalFiles:   finalFiles,
		CleanupParts: cleanupParts,
	}, nil
}

func (f *Finalizer) planCopyingCommits(
	ctx context.Context,
	t *task.Task,
	workDir, targetDir pathalg.LocalDir,
	opts option.EffectiveTaskOptions,
) ([]fileCommitPlan, error) {
	flavor := f.fs.LocalPathFlavor()
	sameDir := workDir.IsValid() && targetDir.IsValid() && normalizeDirKey(workDir, flavor) == normalizeDirKey(targetDir, flavor)
	samples, ownerByTarget, err := f.sampleCopyingFiles(t, workDir, targetDir, flavor)
	if err != nil {
		return nil, err
	}
	committed := computeAlreadyCommittedSet(samples, ownerByTarget, sameDir, flavor)
	selectedCount := len(samples)
	plans := make([]fileCommitPlan, 0, selectedCount)
	for i, s := range samples {
		if committed[i] || !s.partExists {
			plan, err := f.planMissingPartFile(ctx, s.sliceIdx, s.tf, s.partDest, selectedCount, targetDir, committed[i], opts)
			if err != nil {
				return nil, err
			}
			plans = append(plans, plan)
			continue
		}
		plans = append(plans, fileCommitPlan{
			fileSliceIdx: s.sliceIdx,
			fileIndex:    s.tf.Index,
			partDest:     s.partDest,
			finalDest:    s.tf.RelPath,
		})
	}
	return plans, nil
}

type copyingFileSample struct {
	sliceIdx                   int
	tf                         task.TaskFile
	partDest                   pathalg.LocalRootedDest
	partExists, fromStep0, tgt bool
}

func (f *Finalizer) sampleCopyingFiles(t *task.Task, workDir, targetDir pathalg.LocalDir, flavor pathalg.LocalPathFlavor) ([]copyingFileSample, map[string]int, error) {
	n := countSelectedFiles(t.Files)
	samples, ownerByTarget := make([]copyingFileSample, 0, n), make(map[string]int, n)
	for i, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		if err := ensureParentDirs(f.fs, targetDir, tf.RelPath); err != nil {
			return nil, nil, err
		}
		partDest, partExists, fromStep0, pErr := resolveTaskPartDestWithSource(f.fs, workDir, t.GID, tf, f.partSuffix)
		targetExists, tErr := fileExistsInRoot(f.fs, targetDir, tf.RelPath)
		if err := errors.Join(pErr, tErr); err != nil {
			return nil, nil, err
		}
		ownerByTarget[normalizePathKey(tf.RelPath.SlashPath(), flavor)] = len(samples)
		samples = append(samples, copyingFileSample{i, tf, partDest, partExists, fromStep0, targetExists})
	}
	return samples, ownerByTarget, nil
}

func computeAlreadyCommittedSet(samples []copyingFileSample, ownerByTarget map[string]int, sameDir bool, flavor pathalg.LocalPathFlavor) []bool {
	memo, visiting := make(map[int]bool, len(samples)), make(map[int]bool)
	var eval func(int) bool
	eval = func(idx int) bool {
		if res, ok := memo[idx]; ok {
			return res
		}
		if visiting[idx] {
			return false
		}
		visiting[idx] = true
		defer delete(visiting, idx)
		s := samples[idx]
		var committed bool
		switch {
		case s.fromStep0:
		case !s.partExists:
			committed = s.tgt
		case sameDir && s.tgt:
			if owner, ok := ownerByTarget[normalizePathKey(s.partDest.SlashPath(), flavor)]; ok && owner != idx {
				committed = eval(owner)
			}
		}
		memo[idx] = committed
		return committed
	}
	out := make([]bool, len(samples))
	for i := range samples {
		out[i] = eval(i)
	}
	return out
}

func (f *Finalizer) planMissingPartFile(
	ctx context.Context,
	sliceIdx int,
	tf task.TaskFile,
	partDest pathalg.LocalRootedDest,
	selectedCount int,
	targetDir pathalg.LocalDir,
	targetExists bool,
	opts option.EffectiveTaskOptions,
) (fileCommitPlan, error) {
	if !targetExists {
		return fileCommitPlan{}, fmt.Errorf("%w: part file %s missing", ports.ErrNotFound, partDest.SlashPath())
	}
	if selectedCount == 1 {
		if cs, hasCS := opts.Checksum.Get(); hasCS {
			if err := VerifyFileChecksum(ctx, f.fs, targetDir, tf.RelPath, cs); err != nil {
				return fileCommitPlan{}, err
			}
		}
	}
	return fileCommitPlan{
		fileSliceIdx:     sliceIdx,
		fileIndex:        tf.Index,
		partDest:         partDest,
		finalDest:        tf.RelPath,
		alreadyCommitted: true,
	}, nil
}

func orderSameDirPlans(workDir, targetDir pathalg.LocalDir, plans []fileCommitPlan) ([]fileCommitPlan, error) {
	if len(plans) <= 1 || !workDir.IsValid() || !targetDir.IsValid() || normalizeDirKey(workDir, workDir.Flavor()) != normalizeDirKey(targetDir, workDir.Flavor()) {
		return plans, nil
	}
	inDeg, adj := buildSameDirPlanGraph(plans, workDir.Flavor())
	ready := make([]int, 0, len(plans))
	for i, d := range inDeg {
		if d == 0 {
			ready = append(ready, i)
		}
	}
	ordered := make([]fileCommitPlan, 0, len(plans))
	for len(ready) > 0 {
		slices.Sort(ready)
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, plans[cur])
		for _, nxt := range adj[cur] {
			if inDeg[nxt]--; inDeg[nxt] == 0 {
				ready = append(ready, nxt)
			}
		}
	}
	if len(ordered) != len(plans) {
		return nil, fmt.Errorf("%w: cyclic intra-task same-dir rename dependency", ErrFileConflict)
	}
	return ordered, nil
}

func buildSameDirPlanGraph(plans []fileCommitPlan, flavor pathalg.LocalPathFlavor) ([]int, [][]int) {
	partOwners := make(map[string][]int, len(plans))
	for i, p := range plans {
		if !p.alreadyCommitted {
			pk := normalizePathKey(p.partDest.SlashPath(), flavor)
			partOwners[pk] = append(partOwners[pk], i)
		}
	}
	inDeg, adj := make([]int, len(plans)), make([][]int, len(plans))
	for i, p := range plans {
		if p.alreadyCommitted {
			continue
		}
		for _, j := range partOwners[normalizePathKey(p.finalDest.SlashPath(), flavor)] {
			adj[j] = append(adj[j], i)
			inDeg[i]++
		}
	}
	return inDeg, adj
}

func (f *Finalizer) executePlans(
	ctx context.Context,
	t *task.Task,
	workDir, targetDir pathalg.LocalDir,
	plans []fileCommitPlan,
) ([]pathalg.LocalRootedDest, error) {
	ordered, err := orderSameDirPlans(workDir, targetDir, plans)
	if err != nil {
		return nil, err
	}
	var cleanupParts []pathalg.LocalRootedDest
	for _, p := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.alreadyCommitted {
			continue
		}
		if err := f.fs.RenameAcrossDirs(workDir, p.partDest, targetDir, p.finalDest); err == nil {
			continue
		} else if !errors.Is(err, ports.ErrCrossVolume) {
			return nil, err
		}
		if err := f.copyCrossVolume(ctx, t.GID, workDir, targetDir, p); err != nil {
			return nil, err
		}
		cleanupParts = append(cleanupParts, p.partDest)
	}
	return cleanupParts, nil
}

func (f *Finalizer) copyCrossVolume(
	ctx context.Context,
	gid task.GID,
	workDir, targetDir pathalg.LocalDir,
	p fileCommitPlan,
) error {
	stagingDest, err := stagingDestFor(gid, p.fileIndex, p.finalDest)
	if err != nil {
		return mapPathErr(err)
	}
	if err := removeIfPresent(f.fs, targetDir, stagingDest); err != nil {
		return err
	}
	return f.fs.WithRoot(workDir, func(srcRoot ports.RootHandle) error {
		src, openErr := srcRoot.OpenRead(p.partDest)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = src.Close() }()
		return f.fs.WithRoot(targetDir, func(dstRoot ports.RootHandle) error {
			return writeSyncRenameInRoot(ctx, src, dstRoot, stagingDest, p.finalDest)
		})
	})
}

func writeSyncRenameInRoot(
	ctx context.Context,
	src io.Reader,
	dstRoot ports.RootHandle,
	stagingDest, finalDest pathalg.LocalRootedDest,
) error {
	dst, err := dstRoot.OpenWriteNew(stagingDest, defaultFilePerm)
	if err != nil {
		return err
	}
	committed := false
	openDst := dst
	defer func() {
		if openDst != nil {
			_ = openDst.Close()
		}
		if !committed {
			_ = dstRoot.Remove(stagingDest)
		}
	}()
	if err := copyStreamWithContext(ctx, dst, src); err != nil {
		return err
	}
	syncErr := dst.Sync()
	openDst = nil
	if err := errors.Join(syncErr, dst.Close()); err != nil {
		return err
	}
	if err := dstRoot.Rename(stagingDest, finalDest); err != nil {
		return err
	}
	committed = true
	return nil
}

func stagingDestFor(gid task.GID, fileIndex int, dest pathalg.LocalRootedDest) (pathalg.LocalRootedDest, error) {
	name := ".kakera-stage-" + gid.String() + "-" + strconv.Itoa(fileIndex) + ".tmp"
	return dest.WithBase(name)
}

func step0PartDestFor(
	gid task.GID,
	fileIndex int,
	dest pathalg.LocalRootedDest,
	partSuffix string,
) (pathalg.LocalRootedDest, error) {
	prefix := ".kakera-part-" + gid.String() + "-" + strconv.Itoa(fileIndex)
	name := prefix + partSuffix
	if len(name) <= pathalg.MaxComponentBytes {
		if step0Dest, err := dest.WithBase(name); err == nil {
			return step0Dest, nil
		}
	}
	return dest.WithBase(prefix + ".part")
}

func resolveTaskPartDest(fs ports.ScopedRootFS, workDir pathalg.LocalDir, gid task.GID, tf task.TaskFile, partSuffix string) (pathalg.LocalRootedDest, bool, error) {
	partDest, exists, _, err := resolveTaskPartDestWithSource(fs, workDir, gid, tf, partSuffix)
	return partDest, exists, err
}

func resolveTaskPartDestWithSource(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid task.GID,
	tf task.TaskFile,
	partSuffix string,
) (partDest pathalg.LocalRootedDest, exists, fromStep0 bool, err error) {
	if gid.IsValid() {
		if step0Part, sErr := step0PartDestFor(gid, tf.Index, tf.RelPath, partSuffix); sErr == nil {
			sExists, statErr := fileExistsInRoot(fs, workDir, step0Part)
			if statErr != nil {
				return partDest, false, false, statErr
			}
			if sExists {
				return step0Part, true, true, nil
			}
		}
	}
	origPart, err := tf.RelPath.WithSuffix(partSuffix)
	if err != nil {
		return partDest, false, false, mapPathErr(err)
	}
	oExists, err := fileExistsInRoot(fs, workDir, origPart)
	return origPart, oExists, false, err
}

func isOwnTaskFinalPath(t *task.Task, workDir pathalg.LocalDir, cand pathalg.LocalRootedDest, flavor pathalg.LocalPathFlavor) bool {
	if t == nil || !t.TargetDir.IsValid() || !workDir.IsValid() || !cand.IsValid() || normalizeDirKey(workDir, flavor) != normalizeDirKey(t.TargetDir, flavor) {
		return false
	}
	candKey := normalizePathKey(cand.SlashPath(), flavor)
	return slices.ContainsFunc(t.Files, func(tf task.TaskFile) bool {
		return tf.Selected && tf.RelPath.IsValid() && normalizePathKey(tf.RelPath.SlashPath(), flavor) == candKey
	})
}

func skipOrphanPartCandidate(t *task.Task, workDir pathalg.LocalDir, cand pathalg.LocalRootedDest, key partPathKey, protected, seen map[partPathKey]struct{}, flavor pathalg.LocalPathFlavor) bool {
	_, isProtected := protected[key]
	_, dup := seen[key]
	return isProtected || dup || isOwnTaskFinalPath(t, workDir, cand, flavor)
}

func ensureParentDirs(fs ports.ScopedRootFS, rootDir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	dirSegs := dest.DirSegments()
	if len(dirSegs) == 0 {
		return nil
	}
	parentDest, err := pathalg.LocalRootedDestFromComponentsFor(dest.Flavor(), dirSegs...)
	if err != nil {
		return mapPathErr(err)
	}
	return fs.WithRoot(rootDir, func(root ports.RootHandle) error {
		return root.MkdirAll(parentDest, defaultDirPerm)
	})
}

func fileExistsInRoot(fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (bool, error) {
	exists := false
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(dest)
		if errors.Is(lErr, ports.ErrNotFound) {
			return nil
		}
		if lErr != nil {
			return lErr
		}
		exists = true
		return nil
	})
	if errors.Is(err, ports.ErrNotFound) {
		return false, nil
	}
	return exists, err
}

func removeIfPresent(fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		if rErr := root.Remove(dest); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
			return rErr
		}
		return nil
	})
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func copyStreamWithContext(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, copyChunkBytes)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if err := writeAll(dst, buf[:n]); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func hashReaderWithContext(
	ctx context.Context,
	dst io.Writer,
	src io.Reader,
	onProgress func(verified int64),
) error {
	buf := make([]byte, verifyChunkBytes)
	var verified int64
	var lastReported int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if err := writeAll(dst, buf[:n]); err != nil {
				return err
			}
			verified += int64(n)
			if onProgress != nil && verified-lastReported >= verifyProgressStepBytes {
				lastReported = verified
				onProgress(verified)
			}
		}
		if errors.Is(readErr, io.EOF) {
			if onProgress != nil && verified > lastReported {
				onProgress(verified)
			}
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func firstSelectedFile(files []task.TaskFile) (task.TaskFile, bool) {
	for _, f := range files {
		if f.Selected {
			return f, true
		}
	}
	return task.TaskFile{}, false
}

func countSelectedFiles(files []task.TaskFile) int {
	n := 0
	for _, f := range files {
		if f.Selected {
			n++
		}
	}
	return n
}
