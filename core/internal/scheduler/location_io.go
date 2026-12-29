package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type FileMovePlan struct {
	TaskID       task.TaskID
	SrcDir       pathalg.LocalDir
	DstDir       pathalg.LocalDir
	PartSuffix   string
	PostFinalize bool
	MoveFiles    bool
	CreateDstDir bool
	Files        []task.TaskFile
}

type FileMoveExecResult struct {
	MovedSameVol   []pathalg.LocalRootedDest
	CopiedCrossVol []pathalg.LocalRootedDest
}

type fileMoveItem struct {
	fileIndex int
	dest      pathalg.LocalRootedDest
}

func (r FileMoveExecResult) HasDiskChanges() bool {
	return len(r.MovedSameVol) > 0 || len(r.CopiedCrossVol) > 0
}

func (r FileMoveExecResult) AllDests() []pathalg.LocalRootedDest {
	out := make([]pathalg.LocalRootedDest, 0, len(r.MovedSameVol)+len(r.CopiedCrossVol))
	return append(append(out, r.MovedSameVol...), r.CopiedCrossVol...)
}

func (r FileMoveExecResult) HasSourceCleanup() bool {
	return len(r.CopiedCrossVol) > 0 || slices.ContainsFunc(r.MovedSameVol, func(d pathalg.LocalRootedDest) bool {
		return len(d.DirSegments()) > 0
	})
}

func ExecuteFileMovePlan(ctx context.Context, fs ports.ScopedRootFS, plan FileMovePlan) (FileMoveExecResult, error) {
	var res FileMoveExecResult
	if fs == nil {
		return res, fmt.Errorf("%w: filesystem is nil", ErrInvalidConfig)
	}
	if !plan.DstDir.IsValid() || (plan.MoveFiles && !plan.SrcDir.IsValid()) {
		return res, fmt.Errorf("%w: invalid move directory", ErrInvalidPath)
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if !plan.MoveFiles && !plan.CreateDstDir {
		return res, verifyExistingDstDir(fs, plan.DstDir)
	}
	if err := fs.EnsureRoot(plan.DstDir, defaultDirPerm); err != nil {
		return res, mapLocationDirErr(err)
	}
	if !plan.MoveFiles {
		return res, mapLocationDirErr(SyncMovedDirs(fs, plan.DstDir, nil))
	}
	items, err := collectFileMoveItems(fs, plan)
	if err != nil {
		return res, err
	}
	for _, it := range items {
		if exists, statErr := fileExistsInRoot(fs, plan.DstDir, it.dest); statErr != nil {
			return res, statErr
		} else if exists {
			return res, fmt.Errorf("%w: %s", ErrFileConflict, it.dest.SlashPath())
		}
	}
	for _, it := range items {
		if err := moveSingleFileItem(ctx, fs, plan, it, &res); err != nil {
			RollbackFileMovePlan(fs, plan, res)
			return FileMoveExecResult{}, err
		}
	}
	if err := SyncMovedDirs(fs, plan.DstDir, res.AllDests()); err != nil {
		RollbackFileMovePlan(fs, plan, res)
		return FileMoveExecResult{}, err
	}
	return res, nil
}

func verifyExistingDstDir(fs ports.ScopedRootFS, dstDir pathalg.LocalDir) error {
	return mapLocationDirErr(fs.WithRoot(dstDir, func(ports.RootHandle) error { return nil }))
}

func mapLocationDirErr(err error) error {
	if err == nil || errors.Is(err, ErrInvalidPath) {
		return err
	}
	if errors.Is(err, ports.ErrPathEscape) || errors.Is(err, ports.ErrFlavorMismatch) || errors.Is(err, ports.ErrInvalidArgument) {
		return fmt.Errorf("%w: %w", ErrInvalidPath, err)
	}
	return err
}

func moveSingleFileItem(ctx context.Context, fs ports.ScopedRootFS, plan FileMovePlan, it fileMoveItem, res *FileMoveExecResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureParentDirs(fs, plan.DstDir, it.dest); err != nil {
		return err
	}
	rErr := fs.RenameAcrossDirs(plan.SrcDir, it.dest, plan.DstDir, it.dest)
	if rErr == nil {
		res.MovedSameVol = append(res.MovedSameVol, it.dest)
		return nil
	}
	if !errors.Is(rErr, ports.ErrCrossVolume) {
		RemoveEmptyParentSubdirs(fs, plan.DstDir, []pathalg.LocalRootedDest{it.dest})
		return rErr
	}
	if err := copyFileAcrossDirs(ctx, fs, plan.TaskID, it.fileIndex, plan.SrcDir, plan.DstDir, it.dest); err != nil {
		RemoveEmptyParentSubdirs(fs, plan.DstDir, []pathalg.LocalRootedDest{it.dest})
		return err
	}
	res.CopiedCrossVol = append(res.CopiedCrossVol, it.dest)
	return nil
}

func collectFileMoveItems(fs ports.ScopedRootFS, plan FileMovePlan) ([]fileMoveItem, error) {
	var items []fileMoveItem
	seen := destSet{}
	for _, tf := range plan.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		dest := tf.RelPath
		if !plan.PostFinalize {
			partDest, exists, err := resolveTaskPartDest(fs, plan.SrcDir, plan.TaskID, tf, plan.PartSuffix)
			if err != nil {
				return nil, err
			}
			if !exists {
				continue
			}
			dest = partDest
		}
		if _, dup := seen[dest]; !dup {
			seen[dest] = struct{}{}
			items = append(items, fileMoveItem{fileIndex: tf.Index, dest: dest})
		}
	}
	return items, nil
}

func copyFileAcrossDirs(
	ctx context.Context, fs ports.ScopedRootFS, id task.TaskID, fileIndex int,
	srcDir, dstDir pathalg.LocalDir, dest pathalg.LocalRootedDest,
) error {
	stagingDest, err := stagingDestFor(id, fileIndex, dest)
	if err != nil {
		return mapPathErr(err)
	}
	if err := removeIfPresent(fs, dstDir, stagingDest); err != nil {
		return err
	}
	return fs.WithRoot(srcDir, func(srcRoot ports.RootHandle) error {
		src, openErr := srcRoot.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = src.Close() }()
		return fs.WithRoot(dstDir, func(dstRoot ports.RootHandle) error {
			return writeSyncRenameInRoot(ctx, src, dstRoot, stagingDest, dest)
		})
	})
}

func sortedParentSubdirs(dests []pathalg.LocalRootedDest) []pathalg.LocalRootedDest {
	var subdirs []pathalg.LocalRootedDest
	seen := destSet{}
	for _, d := range dests {
		collectParentSubdirs(&subdirs, seen, d)
	}
	sortDirsDeepestFirst(subdirs)
	return subdirs
}

func SyncMovedDirs(fs ports.ScopedRootFS, dstDir pathalg.LocalDir, dests []pathalg.LocalRootedDest) error {
	return fs.WithRoot(dstDir, func(root ports.RootHandle) error {
		for _, sub := range sortedParentSubdirs(dests) {
			if err := root.SyncDir(algebraic.Some(sub)); err != nil {
				return err
			}
		}
		return root.SyncDir(algebraic.None[pathalg.LocalRootedDest]())
	})
}

func RollbackFileMovePlan(fs ports.ScopedRootFS, plan FileMovePlan, res FileMoveExecResult) {
	if fs == nil {
		return
	}
	for i := len(res.MovedSameVol) - 1; i >= 0; i-- {
		dest := res.MovedSameVol[i]
		_ = ensureParentDirs(fs, plan.SrcDir, dest)
		_ = fs.RenameAcrossDirs(plan.DstDir, dest, plan.SrcDir, dest)
	}
	for _, dest := range res.CopiedCrossVol {
		_ = removeIfPresent(fs, plan.DstDir, dest)
	}
	RemoveEmptyParentSubdirs(fs, plan.DstDir, res.AllDests())
}

func CleanupFileMoveSources(fs ports.ScopedRootFS, plan FileMovePlan, res FileMoveExecResult) {
	if fs == nil {
		return
	}
	for _, dest := range res.CopiedCrossVol {
		_ = removeIfPresent(fs, plan.SrcDir, dest)
	}
	RemoveEmptyParentSubdirs(fs, plan.SrcDir, res.AllDests())
}

func RemoveEmptyParentSubdirs(fs ports.ScopedRootFS, dir pathalg.LocalDir, dests []pathalg.LocalRootedDest) {
	if fs == nil || !dir.IsValid() {
		return
	}
	subdirs := sortedParentSubdirs(dests)
	if len(subdirs) == 0 {
		return
	}
	_ = fs.WithRoot(dir, func(root ports.RootHandle) error {
		for _, sub := range subdirs {
			_ = root.Remove(sub)
		}
		return nil
	})
}
