package scheduler_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type moveHookFS struct {
	base            *sim.SimScopedFS
	renameAcrossErr func(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error
	syncDirErr      func(dir pathalg.LocalDir, dest algebraic.Option[pathalg.LocalRootedDest]) error
}

func (f *moveHookFS) LocalPathFlavor() pathalg.LocalPathFlavor { return f.base.LocalPathFlavor() }
func (f *moveHookFS) EnsureRoot(dir pathalg.LocalDir, perm fs.FileMode) error {
	return f.base.EnsureRoot(dir, perm)
}
func (f *moveHookFS) StatSpace(dir pathalg.LocalDir) (ports.DiskSpaceInfo, error) {
	return f.base.StatSpace(dir)
}
func (f *moveHookFS) OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.RandomAccessFile, error) {
	return f.base.OpenRandomAccess(dir, dest, perm)
}
func (f *moveHookFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	return f.base.OpenRandomAccessReadOnly(dir, dest)
}
func (f *moveHookFS) RenameAcrossDirs(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error {
	if f.renameAcrossErr != nil {
		if err := f.renameAcrossErr(srcDir, srcDest, dstDir, dstDest); err != nil {
			return err
		}
	}
	return f.base.RenameAcrossDirs(srcDir, srcDest, dstDir, dstDest)
}
func (f *moveHookFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	return f.base.WithRoot(dir, func(_ ports.RootHandle) error {
		return fn(&moveHookRoot{fs: f, dir: dir})
	})
}

type moveHookRoot struct {
	fs  *moveHookFS
	dir pathalg.LocalDir
}

func (r *moveHookRoot) Flavor() pathalg.LocalPathFlavor { return r.fs.base.LocalPathFlavor() }
func (r *moveHookRoot) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	var fi ports.FileInfo
	err := r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error {
		var lErr error
		fi, lErr = root.Lstat(dest)
		return lErr
	})
	return fi, err
}
func (r *moveHookRoot) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	var data []byte
	err := r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	return data, err
}
func (r *moveHookRoot) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error {
		var oErr error
		rc, oErr = root.OpenRead(dest)
		return oErr
	})
	return rc, err
}
func (r *moveHookRoot) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	var wc ports.SyncWriteCloser
	err := r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error {
		var oErr error
		wc, oErr = root.OpenWriteNew(dest, perm)
		return oErr
	})
	return wc, err
}
func (r *moveHookRoot) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	return r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error { return root.MkdirAll(dest, perm) })
}
func (r *moveHookRoot) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	return r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error { return root.AtomicReplace(dest, data, perm) })
}
func (r *moveHookRoot) Rename(src, dst pathalg.LocalRootedDest) error {
	return r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error { return root.Rename(src, dst) })
}
func (r *moveHookRoot) Remove(dest pathalg.LocalRootedDest) error {
	return r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error { return root.Remove(dest) })
}
func (r *moveHookRoot) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	if r.fs.syncDirErr != nil {
		if err := r.fs.syncDirErr(r.dir, dest); err != nil {
			return err
		}
	}
	return r.fs.base.WithRoot(r.dir, func(root ports.RootHandle) error { return root.SyncDir(dest) })
}

func newLocationIOTestFS(t *testing.T, flavor pathalg.LocalPathFlavor) (*sim.SimScopedFS, pathalg.LocalDir, pathalg.LocalDir) {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimScopedFSWithClock(flavor, clk)
	srcRaw, dstRaw := "/mnt/src", "/mnt/dst"
	if flavor == pathalg.LocalPathFlavorWindows {
		srcRaw, dstRaw = `C:\Src`, `C:\Dst`
	}
	srcDir := mustDir(t, srcRaw, flavor)
	dstDir := mustDir(t, dstRaw, flavor)
	if err := baseFS.EnsureRoot(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return baseFS, srcDir, dstDir
}

func readLocationFileMust(t *testing.T, fsImpl ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) string {
	t.Helper()
	var data []byte
	err := fsImpl.WithRoot(dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	if err != nil {
		t.Fatalf("ReadFile(%s/%s): %v", dir.Raw(), dest.SlashPath(), err)
	}
	return string(data)
}

func TestLocationIO_SameVolumeAndParentCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	flavor := pathalg.LocalPathFlavorPOSIX
	baseFS, srcDir, dstDir := newLocationIOTestFS(t, flavor)
	id := task.TaskID(10)

	f1 := mustDest(t, "show/s1/ep1.mkv", flavor)
	f2 := mustDest(t, "show/s1/ep2.mkv", flavor)
	keepSibling := mustDest(t, "show/keep.txt", flavor)
	writeDurableFile(t, baseFS, srcDir, f1, []byte("episode-1"))
	writeDurableFile(t, baseFS, srcDir, f2, []byte("episode-2"))
	writeDurableFile(t, baseFS, srcDir, keepSibling, []byte("sibling"))

	plan := scheduler.FileMovePlan{
		TaskID: id, SrcDir: srcDir, DstDir: dstDir, PartSuffix: ".kakerapart",
		PostFinalize: true, MoveFiles: true,
		Files: []task.TaskFile{
			{Index: 0, RelPath: f1, Selected: true},
			{Index: 1, RelPath: f2, Selected: true},
		},
	}
	res, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, plan)
	if err != nil {
		t.Fatalf("ExecuteFileMovePlan: %v", err)
	}
	if len(res.MovedSameVol) != 2 || len(res.CopiedCrossVol) != 0 || !res.HasDiskChanges() || !res.HasSourceCleanup() {
		t.Fatalf("unexpected res: %+v", res)
	}
	if got := readLocationFileMust(t, baseFS, dstDir, f1); got != "episode-1" {
		t.Fatalf("dst f1 = %q", got)
	}
	assertFileExists(t, baseFS, srcDir, f1, false)
	assertFileExists(t, baseFS, srcDir, f2, false)

	scheduler.CleanupFileMoveSources(baseFS, plan, res)
	assertFileExists(t, baseFS, srcDir, mustDest(t, "show/s1", flavor), false)
	assertFileExists(t, baseFS, srcDir, keepSibling, true)
}

func TestLocationIO_CrossVolumeRollbackAndCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	flavor := pathalg.LocalPathFlavorPOSIX
	baseFS, srcDir, dstDir := newLocationIOTestFS(t, flavor)
	id := task.TaskID(20)

	f1 := mustDest(t, "album/track1.flac", flavor)
	f2 := mustDest(t, "album/track2.flac", flavor)
	writeDurableFile(t, baseFS, srcDir, f1, []byte("audio-1"))
	writeDurableFile(t, baseFS, srcDir, f2, []byte("audio-2"))

	xvolFS := &moveHookFS{
		base: baseFS,
		renameAcrossErr: func(pathalg.LocalDir, pathalg.LocalRootedDest, pathalg.LocalDir, pathalg.LocalRootedDest) error {
			return ports.ErrCrossVolume
		},
	}
	plan := scheduler.FileMovePlan{
		TaskID: id, SrcDir: srcDir, DstDir: dstDir, PartSuffix: ".kakerapart",
		PostFinalize: true, MoveFiles: true,
		Files: []task.TaskFile{
			{Index: 0, RelPath: f1, Selected: true},
			{Index: 1, RelPath: f2, Selected: true},
		},
	}
	res, err := scheduler.ExecuteFileMovePlan(ctx, xvolFS, plan)
	if err != nil {
		t.Fatalf("cross-volume ExecuteFileMovePlan: %v", err)
	}
	if len(res.MovedSameVol) != 0 || len(res.CopiedCrossVol) != 2 || !res.HasSourceCleanup() {
		t.Fatalf("unexpected xvol res: %+v", res)
	}
	// Originals must remain intact before DB commit + CleanupFileMoveSources.
	assertFileExists(t, baseFS, srcDir, f1, true)
	assertFileExists(t, baseFS, srcDir, f2, true)
	if got := readLocationFileMust(t, baseFS, dstDir, f2); got != "audio-2" {
		t.Fatalf("dst f2 = %q", got)
	}

	// Simulate DB commit failure -> rollback removes dst copies and empty parent subdirs, keeps sources.
	scheduler.RollbackFileMovePlan(xvolFS, plan, res)
	assertFileExists(t, baseFS, dstDir, f1, false)
	assertFileExists(t, baseFS, dstDir, f2, false)
	assertFileExists(t, baseFS, dstDir, mustDest(t, "album", flavor), false)
	assertFileExists(t, baseFS, srcDir, f1, true)
	assertFileExists(t, baseFS, srcDir, f2, true)

	// Re-run and simulate DB commit success -> cleanup removes originals and empty subdirs.
	res, err = scheduler.ExecuteFileMovePlan(ctx, xvolFS, plan)
	if err != nil {
		t.Fatalf("retry ExecuteFileMovePlan: %v", err)
	}
	scheduler.CleanupFileMoveSources(xvolFS, plan, res)
	assertFileExists(t, baseFS, srcDir, f1, false)
	assertFileExists(t, baseFS, srcDir, f2, false)
	assertFileExists(t, baseFS, srcDir, mustDest(t, "album", flavor), false)
	assertFileExists(t, baseFS, dstDir, f1, true)
	assertFileExists(t, baseFS, dstDir, f2, true)
}

func TestLocationIO_ConflictPartialFailureAndSyncDirRollback(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	flavor := pathalg.LocalPathFlavorPOSIX
	baseFS, srcDir, dstDir := newLocationIOTestFS(t, flavor)
	id := task.TaskID(30)

	f1 := mustDest(t, "pkg/a.bin", flavor)
	f2 := mustDest(t, "pkg/b.bin", flavor)
	writeDurableFile(t, baseFS, srcDir, f1, []byte("aaa"))
	writeDurableFile(t, baseFS, srcDir, f2, []byte("bbb"))
	if err := baseFS.EnsureRoot(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeDurableFile(t, baseFS, dstDir, f2, []byte("existing"))

	plan := scheduler.FileMovePlan{
		TaskID: id, SrcDir: srcDir, DstDir: dstDir, PartSuffix: ".kakerapart",
		PostFinalize: true, MoveFiles: true,
		Files: []task.TaskFile{
			{Index: 0, RelPath: f1, Selected: true},
			{Index: 1, RelPath: f2, Selected: true},
		},
	}
	if _, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, plan); !errors.Is(err, scheduler.ErrFileConflict) {
		t.Fatalf("conflict err = %v, want ErrFileConflict", err)
	}
	assertFileExists(t, baseFS, srcDir, f1, true)
	if got := readLocationFileMust(t, baseFS, dstDir, f2); got != "existing" {
		t.Fatalf("existing file overwritten: %q", got)
	}

	// Remove conflict, fail RenameAcrossDirs on f2 -> f1 must roll back to srcDir.
	_ = baseFS.WithRoot(dstDir, func(root ports.RootHandle) error { return root.Remove(f2) })
	boom := errors.New("disk io fault")
	failSecond := &moveHookFS{
		base: baseFS,
		renameAcrossErr: func(_ pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dst pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
			if dst.Equal(dstDir) && srcDest == f2 {
				return boom
			}
			return nil
		},
	}
	if _, err := scheduler.ExecuteFileMovePlan(ctx, failSecond, plan); !errors.Is(err, boom) {
		t.Fatalf("second-file err = %v, want boom", err)
	}
	assertFileExists(t, baseFS, srcDir, f1, true)
	assertFileExists(t, baseFS, srcDir, f2, true)
	assertFileExists(t, baseFS, dstDir, f1, false)
	assertFileExists(t, baseFS, dstDir, mustDest(t, "pkg", flavor), false)

	// Fail SyncDir -> both moved files must roll back to srcDir.
	syncFail := &moveHookFS{
		base: baseFS,
		syncDirErr: func(dir pathalg.LocalDir, _ algebraic.Option[pathalg.LocalRootedDest]) error {
			if dir.Equal(dstDir) {
				return boom
			}
			return nil
		},
	}
	if _, err := scheduler.ExecuteFileMovePlan(ctx, syncFail, plan); !errors.Is(err, boom) {
		t.Fatalf("syncDir err = %v, want boom", err)
	}
	assertFileExists(t, baseFS, srcDir, f1, true)
	assertFileExists(t, baseFS, srcDir, f2, true)
	assertFileExists(t, baseFS, dstDir, f1, false)
	assertFileExists(t, baseFS, dstDir, mustDest(t, "pkg", flavor), false)
	assertFileExists(t, baseFS, dstDir, f2, false)
}

func TestLocationIO_PartialPartsMetadataOnlyAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	flavor := pathalg.LocalPathFlavorWindows
	baseFS, srcDir, dstDir := newLocationIOTestFS(t, flavor)
	id := task.TaskID(40)

	f1 := mustDest(t, `dir\one.bin`, flavor)
	f2 := mustDest(t, `dir\two.bin`, flavor)
	f3 := mustDest(t, `dir\unselected.bin`, flavor)
	part1 := mustDest(t, `dir\one.bin.kakerapart`, flavor)
	step0Part2 := mustDest(t, `dir\.kakera-part-`+id.String()+`-1.kakerapart`, flavor)
	writeDurableFile(t, baseFS, srcDir, part1, []byte("part-1"))
	writeDurableFile(t, baseFS, srcDir, step0Part2, []byte("step0-part-2"))

	plan := scheduler.FileMovePlan{
		TaskID: id, SrcDir: srcDir, DstDir: dstDir, PartSuffix: ".kakerapart",
		PostFinalize: false, MoveFiles: true,
		Files: []task.TaskFile{
			{Index: 0, RelPath: f1, Selected: true},
			{Index: 1, RelPath: f2, Selected: true},
			{Index: 2, RelPath: f3, Selected: false},
			{Index: 3, RelPath: mustDest(t, `dir\missing.bin`, flavor), Selected: true},
		},
	}
	res, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, plan)
	if err != nil {
		t.Fatalf("partial ExecuteFileMovePlan: %v", err)
	}
	if len(res.MovedSameVol) != 2 {
		t.Fatalf("MovedSameVol = %v, want 2", res.MovedSameVol)
	}
	assertFileExists(t, baseFS, dstDir, part1, true)
	assertFileExists(t, baseFS, dstDir, step0Part2, true)
	assertFileExists(t, baseFS, srcDir, part1, false)
	assertFileExists(t, baseFS, srcDir, step0Part2, false)

	// Metadata-only mode requires dstDir to exist and must NOT create missing directories.
	metaDst := mustDir(t, `C:\MetaOnly`, flavor)
	if _, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, scheduler.FileMovePlan{
		DstDir: metaDst, MoveFiles: false,
	}); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("meta-only missing dstDir err = %v, want ports.ErrNotFound", err)
	}
	if err := baseFS.WithRoot(metaDst, func(ports.RootHandle) error { return nil }); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("meta-only unexpectedly created missing dstDir: WithRoot err = %v", err)
	}

	if err := baseFS.EnsureRoot(metaDst, 0o755); err != nil {
		t.Fatal(err)
	}
	metaRes, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, scheduler.FileMovePlan{
		DstDir: metaDst, MoveFiles: false,
	})
	if err != nil || metaRes.HasDiskChanges() {
		t.Fatalf("meta-only existing dstDir res=%+v err=%v", metaRes, err)
	}

	// Fail-closed validation checks.
	if _, err := scheduler.ExecuteFileMovePlan(ctx, nil, plan); !errors.Is(err, scheduler.ErrInvalidConfig) {
		t.Fatalf("nil fs err = %v, want ErrInvalidConfig", err)
	}
	if _, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, scheduler.FileMovePlan{}); !errors.Is(err, scheduler.ErrInvalidPath) {
		t.Fatalf("invalid dstDir err = %v, want ErrInvalidPath", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := scheduler.ExecuteFileMovePlan(canceledCtx, baseFS, scheduler.FileMovePlan{DstDir: metaDst}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
}

func TestLocationIO_MoveFilesFalseRejectsFileSymlinkAndPreservesPermissionErrors(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	flavor := pathalg.LocalPathFlavorPOSIX
	baseFS, srcDir, _ := newLocationIOTestFS(t, flavor)

	// Regular file at dstDir -> ErrInvalidPath wrapping ports.ErrInvalidArgument (both MoveFiles=false and MoveFiles=true).
	fileDest := mustDest(t, "notadir.mkv", flavor)
	writeDurableFile(t, baseFS, srcDir, fileDest, []byte("payload"))
	fileAsDir := mustDir(t, "/mnt/src/notadir.mkv", flavor)
	for _, tc := range []struct {
		name         string
		moveFiles    bool
		createDstDir bool
	}{
		{name: "MoveFiles=false,CreateDstDir=false", moveFiles: false, createDstDir: false},
		{name: "MoveFiles=false,CreateDstDir=true", moveFiles: false, createDstDir: true},
		{name: "MoveFiles=true,CreateDstDir=true", moveFiles: true, createDstDir: true},
	} {
		if _, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, scheduler.FileMovePlan{
			SrcDir: srcDir, DstDir: fileAsDir, MoveFiles: tc.moveFiles, CreateDstDir: tc.createDstDir,
		}); !errors.Is(err, scheduler.ErrInvalidPath) || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("regular file dstDir (%s) err = %v, want ErrInvalidPath + ports.ErrInvalidArgument", tc.name, err)
		}
	}

	// Symlink directory at dstDir -> ErrInvalidPath wrapping ports.ErrPathEscape (both MoveFiles=false and MoveFiles=true).
	if err := baseFS.InjectSymlink(srcDir, mustDest(t, "linkdir", flavor), "/mnt/outside"); err != nil {
		t.Fatalf("InjectSymlink: %v", err)
	}
	linkDir := mustDir(t, "/mnt/src/linkdir", flavor)
	for _, tc := range []struct {
		name         string
		moveFiles    bool
		createDstDir bool
	}{
		{name: "MoveFiles=false,CreateDstDir=false", moveFiles: false, createDstDir: false},
		{name: "MoveFiles=true,CreateDstDir=true", moveFiles: true, createDstDir: true},
	} {
		if _, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, scheduler.FileMovePlan{
			SrcDir: srcDir, DstDir: linkDir, MoveFiles: tc.moveFiles, CreateDstDir: tc.createDstDir,
		}); !errors.Is(err, scheduler.ErrInvalidPath) || !errors.Is(err, ports.ErrPathEscape) {
			t.Fatalf("symlink dstDir (%s) err = %v, want ErrInvalidPath + ports.ErrPathEscape", tc.name, err)
		}
	}

	// Permission denied on WithRoot (MoveFiles=false) and ErrReadOnly on EnsureRoot (MoveFiles=true) propagate intact.
	baseFS.SetFaultHook(func(op sim.FSOp, _ pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
		switch op {
		case sim.FSOpWithRoot:
			return fs.ErrPermission
		case sim.FSOpEnsureRoot:
			return ports.ErrReadOnly
		default:
			return nil
		}
	})
	if _, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, scheduler.FileMovePlan{
		DstDir: srcDir, MoveFiles: false,
	}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("WithRoot permission err = %v, want fs.ErrPermission", err)
	}
	if _, err := scheduler.ExecuteFileMovePlan(ctx, baseFS, scheduler.FileMovePlan{
		SrcDir: srcDir, DstDir: mustDir(t, "/mnt/ro", flavor), MoveFiles: true,
	}); !errors.Is(err, ports.ErrReadOnly) {
		t.Fatalf("EnsureRoot read-only err = %v, want ports.ErrReadOnly", err)
	}
}
