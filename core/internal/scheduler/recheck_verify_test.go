package scheduler

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type crossVolRenameFS struct {
	*sim.SimScopedFS
}

func (f crossVolRenameFS) RenameAcrossDirs(
	_ pathalg.LocalDir, _ pathalg.LocalRootedDest,
	_ pathalg.LocalDir, _ pathalg.LocalRootedDest,
) error {
	return ports.ErrCrossVolume
}

func buildTestBencodePieces(pieceLen int64, stream []byte) []byte {
	var out []byte
	for off := int64(0); off < int64(len(stream)); off += pieceLen {
		end := min(off+pieceLen, int64(len(stream)))
		sum := sha1.Sum(stream[off:end])
		out = append(out, sum[:]...)
	}
	return out
}

func buildMultiFileTorrentBlob(name string, pieceLen int64, entries []struct {
	path []string
	data []byte
	pad  bool
}) ([]byte, int64) {
	var stream []byte
	var filesBuf bytes.Buffer
	filesBuf.WriteByte('l')
	for _, e := range entries {
		filesBuf.WriteByte('d')
		if e.pad {
			filesBuf.WriteString("4:attr1:p")
			stream = append(stream, make([]byte, len(e.data))...)
		} else {
			stream = append(stream, e.data...)
		}
		fmt.Fprintf(&filesBuf, "6:lengthi%de4:pathl", len(e.data))
		for _, seg := range e.path {
			fmt.Fprintf(&filesBuf, "%d:%s", len(seg), seg)
		}
		filesBuf.WriteString("ee")
	}
	filesBuf.WriteByte('e')
	pieces := buildTestBencodePieces(pieceLen, stream)
	var out bytes.Buffer
	fmt.Fprintf(&out, "d4:infod5:files%s4:name%d:%s12:piece lengthi%de6:pieces%d:",
		filesBuf.String(), len(name), name, pieceLen, len(pieces))
	out.Write(pieces)
	out.WriteString("ee")
	return out.Bytes(), int64(len(stream))
}

func mustRecheckDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mustRecheckDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func writeRecheckFile(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, data []byte) {
	t.Helper()
	if err := ensureParentDirs(fs, dir, dest); err != nil {
		t.Fatal(err)
	}
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, 0o644)
	}); err != nil {
		t.Fatal(err)
	}
}

func makeRecheckBTTask(
	t *testing.T,
	target, work pathalg.LocalDir,
	blob []byte,
	total int64,
	rels []string,
	lens []int64,
	selected []bool,
) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(task.TaskID(99))
	if err != nil {
		t.Fatal(err)
	}
	files := make([]task.TaskFile, len(rels))
	for i := range rels {
		files[i] = task.TaskFile{
			Index:    i + 1,
			RelPath:  mustRecheckDest(t, rels[i]),
			Length:   lens[i],
			Selected: selected[i],
		}
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &task.Task{
		ID: 99, GID: gid, Protocol: task.ProtocolBitTorrent, State: task.StateCompleted,
		TargetDir: target, TempDir: algebraic.Some(work), MetaBlob: blob,
		Files: files, Progress: task.TaskProgress{TotalLength: total},
		CreatedAt: now, UpdatedAt: now, CompletedAt: algebraic.Some(now),
	}
}

func TestVerifyBitTorrentRecheck_MultiFilePaddingAndBoundary(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewSynctestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	target := mustRecheckDir(t, "/dl")
	work := mustRecheckDir(t, "/work")
	if err := fs.EnsureRoot(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fs.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}

	data1 := []byte("0123456789")
	data2 := []byte("abcdefghij")
	data3 := []byte("UVWXYZ")
	blob, total := buildMultiFileTorrentBlob("album", 16, []struct {
		path []string
		data []byte
		pad  bool
	}{
		{path: []string{"a.bin"}, data: data1},
		{path: []string{".pad", "6"}, data: make([]byte, 6), pad: true},
		{path: []string{"b.bin"}, data: data2},
		{path: []string{"c.bin"}, data: data3},
	})
	tk := makeRecheckBTTask(t, target, work, blob, total,
		[]string{"album/a.bin", "album/.pad/6", "album/b.bin", "album/c.bin"},
		[]int64{10, 6, 10, 6},
		[]bool{true, false, true, false},
	)
	writeRecheckFile(t, fs, target, mustRecheckDest(t, "album/a.bin"), data1)
	writeRecheckFile(t, fs, target, mustRecheckDest(t, "album/b.bin"), data2)

	var lastVerified int64
	rep := verifyBitTorrentRecheck(ctx, fs, ".part", tk, true, nil, func(v int64) { lastVerified = v })
	if !rep.Complete || rep.Err != nil || lastVerified != total {
		t.Fatalf("boundary without unselected = %+v (verified=%d), want Complete", rep, lastVerified)
	}
	if rep.Progress.Bitfield[0] != 0b11000000 || rep.Progress.CompletedLength != 20 {
		t.Fatalf("unexpected progress: %+v", rep.Progress)
	}

	writeRecheckFile(t, fs, target, mustRecheckDest(t, "album/c.bin"), []byte("XXXXXX"))
	repBad := verifyBitTorrentRecheck(ctx, fs, ".part", tk, true, nil, nil)
	if repBad.Complete || !errors.Is(repBad.Err, ErrChecksumMismatch) || !repBad.StagedForRepair || !repBad.Progress.ClearCompletedAt {
		t.Fatalf("boundary with corrupt unselected = %+v, want ErrChecksumMismatch + StagedForRepair", repBad)
	}
	if repBad.Progress.Bitfield[0] != 0b10000000 || repBad.Progress.CompletedLength != 10 {
		t.Fatalf("unexpected partial valid progress: %+v", repBad.Progress)
	}
	if ok, _ := fileExistsInRoot(fs, work, mustRecheckDest(t, "album/a.bin.part")); !ok {
		t.Fatal("expected album/a.bin.part staged in workDir")
	}
	if ok, _ := fileExistsInRoot(fs, target, mustRecheckDest(t, "album/a.bin")); ok {
		t.Fatal("expected album/a.bin moved out of targetDir")
	}
}

func TestVerifyBitTorrentRecheck_CrossVolumeProtectedAndMissingSkip(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewSynctestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	fs := crossVolRenameFS{SimScopedFS: baseFS}
	target := mustRecheckDir(t, "/dl")
	work := mustRecheckDir(t, "/work")
	if err := baseFS.EnsureRoot(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := baseFS.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}

	dataA := bytes.Repeat([]byte("A"), 16)
	dataB := bytes.Repeat([]byte("B"), 16)
	blob, total := buildMultiFileTorrentBlob("set", 16, []struct {
		path []string
		data []byte
		pad  bool
	}{
		{path: []string{"a.bin"}, data: dataA},
		{path: []string{"b.bin"}, data: dataB},
	})
	tk := makeRecheckBTTask(t, target, work, blob, total,
		[]string{"set/a.bin", "set/b.bin"}, []int64{16, 16}, []bool{true, true},
	)
	writeRecheckFile(t, baseFS, target, mustRecheckDest(t, "set/a.bin"), dataA)

	prot := map[partPathKey]struct{}{
		makePartPathKey(work, mustRecheckDest(t, "set/a.bin.part"), pathalg.LocalPathFlavorPOSIX): {},
	}
	repProt := verifyBitTorrentRecheck(ctx, fs, ".part", tk, true, prot, nil)
	if repProt.StagedForRepair || !errors.Is(repProt.Err, ErrIllegalState) {
		t.Fatalf("protected collision = %+v, want ErrIllegalState and no staging", repProt)
	}
	if ok, _ := fileExistsInRoot(baseFS, target, mustRecheckDest(t, "set/a.bin")); !ok {
		t.Fatal("a.bin must remain in targetDir when protectedParts collides")
	}

	rep := verifyBitTorrentRecheck(ctx, fs, ".part", tk, true, nil, nil)
	if !rep.StagedForRepair || !errors.Is(rep.Err, ErrChecksumMismatch) {
		t.Fatalf("cross-volume repair = %+v, want StagedForRepair + ErrChecksumMismatch", rep)
	}
	if ok, _ := fileExistsInRoot(baseFS, work, mustRecheckDest(t, "set/a.bin.part")); !ok {
		t.Fatal("expected set/a.bin.part after cross-volume copy")
	}
	if ok, _ := fileExistsInRoot(baseFS, target, mustRecheckDest(t, "set/a.bin")); ok {
		t.Fatal("expected target set/a.bin removed after cross-volume copy")
	}
	if ok, _ := fileExistsInRoot(baseFS, work, mustRecheckDest(t, "set/b.bin.part")); ok {
		t.Fatal("missing b.bin must be skipped during repair staging")
	}
}

func TestVerifyBitTorrentRecheck_MissingTargetDirClearsCompleted(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewSynctestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	missingTarget := mustRecheckDir(t, "/does-not-exist")
	work := mustRecheckDir(t, "/work")
	if err := fs.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("Z"), 16)
	blob, total := buildMultiFileTorrentBlob("gone", 16, []struct {
		path []string
		data []byte
		pad  bool
	}{
		{path: []string{"z.bin"}, data: data},
	})
	tk := makeRecheckBTTask(t, missingTarget, work, blob, total, []string{"gone/z.bin"}, []int64{16}, []bool{true})
	rep := verifyBitTorrentRecheck(ctx, fs, ".part", tk, true, nil, nil)
	if !rep.StagedForRepair || !errors.Is(rep.Err, ErrChecksumMismatch) {
		t.Fatalf("missing targetDir = %+v, want StagedForRepair + ErrChecksumMismatch", rep)
	}
	if rep.Progress == nil || !rep.Progress.ClearCompletedAt || rep.Progress.CompletedLength != 0 || rep.Progress.Bitfield[0] != 0 {
		t.Fatalf("expected zeroed progress + ClearCompletedAt, got %+v", rep.Progress)
	}
}

type stagingHookFS struct {
	ports.ScopedRootFS
	onRename func(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error
	onRemove func(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error
}

func (f *stagingHookFS) RenameAcrossDirs(
	srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest,
	dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest,
) error {
	if f.onRename != nil {
		return f.onRename(srcDir, srcDest, dstDir, dstDest)
	}
	return f.ScopedRootFS.RenameAcrossDirs(srcDir, srcDest, dstDir, dstDest)
}

func (f *stagingHookFS) WithRoot(dir pathalg.LocalDir, fn func(ports.RootHandle) error) error {
	return fn(&stagingHookRoot{parent: f, dir: dir})
}

type stagingHookRoot struct {
	parent *stagingHookFS
	dir    pathalg.LocalDir
}

func (r *stagingHookRoot) Flavor() pathalg.LocalPathFlavor {
	return r.parent.LocalPathFlavor()
}

func (r *stagingHookRoot) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	var fi ports.FileInfo
	err := r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		var lErr error
		fi, lErr = root.Lstat(dest)
		return lErr
	})
	return fi, err
}

func (r *stagingHookRoot) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	var data []byte
	err := r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	return data, err
}

func (r *stagingHookRoot) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		var oErr error
		rc, oErr = root.OpenRead(dest)
		return oErr
	})
	return rc, err
}

func (r *stagingHookRoot) OpenWriteNew(dest pathalg.LocalRootedDest, perm iofs.FileMode) (ports.SyncWriteCloser, error) {
	var wc ports.SyncWriteCloser
	err := r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		var oErr error
		wc, oErr = root.OpenWriteNew(dest, perm)
		return oErr
	})
	return wc, err
}

func (r *stagingHookRoot) MkdirAll(dest pathalg.LocalRootedDest, perm iofs.FileMode) error {
	return r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		return root.MkdirAll(dest, perm)
	})
}

func (r *stagingHookRoot) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm iofs.FileMode) error {
	return r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, perm)
	})
}

func (r *stagingHookRoot) Rename(src, dst pathalg.LocalRootedDest) error {
	return r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		return root.Rename(src, dst)
	})
}

func (r *stagingHookRoot) Remove(dest pathalg.LocalRootedDest) error {
	if r.parent.onRemove != nil {
		if err := r.parent.onRemove(r.dir, dest); err != nil {
			return err
		}
	}
	return r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		return root.Remove(dest)
	})
}

func (r *stagingHookRoot) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	return r.parent.ScopedRootFS.WithRoot(r.dir, func(root ports.RootHandle) error {
		return root.SyncDir(dest)
	})
}

func setupTwoFileCorruptRecheckFixture(t *testing.T, sameWorkDir bool) (*sim.SimScopedFS, pathalg.LocalDir, pathalg.LocalDir, *task.Task, []byte, []byte) {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	target := mustRecheckDir(t, "/dl")
	work := mustRecheckDir(t, "/work")
	if sameWorkDir {
		work = target
	}
	if err := baseFS.EnsureRoot(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := baseFS.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}
	dataA := bytes.Repeat([]byte("A"), 16)
	goodB := bytes.Repeat([]byte("B"), 16)
	corruptB := bytes.Repeat([]byte("X"), 16)
	blob, total := buildMultiFileTorrentBlob("set", 16, []struct {
		path []string
		data []byte
		pad  bool
	}{
		{path: []string{"a.bin"}, data: dataA},
		{path: []string{"b.bin"}, data: goodB},
	})
	tk := makeRecheckBTTask(t, target, work, blob, total,
		[]string{"set/a.bin", "set/b.bin"}, []int64{16, 16}, []bool{true, true},
	)
	if sameWorkDir {
		tk.TempDir = algebraic.None[pathalg.LocalDir]()
	}
	writeRecheckFile(t, baseFS, target, mustRecheckDest(t, "set/a.bin"), dataA)
	writeRecheckFile(t, baseFS, target, mustRecheckDest(t, "set/b.bin"), corruptB)
	return baseFS, target, work, tk, dataA, corruptB
}

func readRecheckFile(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) []byte {
	t.Helper()
	var data []byte
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		var err error
		data, err = root.ReadFile(dest)
		return err
	}); err != nil {
		t.Fatalf("ReadFile(%s/%s): %v", dir, dest, err)
	}
	return data
}

func assertTargetIntactAndPartsAbsent(t *testing.T, fs ports.ScopedRootFS, target, work pathalg.LocalDir, wantA, wantB []byte) {
	t.Helper()
	aDest, bDest := mustRecheckDest(t, "set/a.bin"), mustRecheckDest(t, "set/b.bin")
	aPart, bPart := mustRecheckDest(t, "set/a.bin.part"), mustRecheckDest(t, "set/b.bin.part")
	if got := readRecheckFile(t, fs, target, aDest); !bytes.Equal(got, wantA) {
		t.Fatalf("target a.bin mismatch: got %q, want %q", got, wantA)
	}
	if got := readRecheckFile(t, fs, target, bDest); !bytes.Equal(got, wantB) {
		t.Fatalf("target b.bin mismatch: got %q, want %q", got, wantB)
	}
	if ok, _ := fileExistsInRoot(fs, work, aPart); ok {
		t.Fatal("expected workDir/set/a.bin.part removed after rollback")
	}
	if ok, _ := fileExistsInRoot(fs, work, bPart); ok {
		t.Fatal("expected workDir/set/b.bin.part absent after rollback")
	}
}

func TestStageBTFilesForRepair_MidLoopCancelAndErrorRollback(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("SameVolume_MidLoopCancelRollsBackCleanly", func(t *testing.T) {
		testStageBTFilesMidLoopCancel(t, false)
	})
	t.Run("SameVolume_MidLoopIOErrorRollsBackCleanly", testStageBTFilesMidLoopIOError)
	t.Run("CrossVolume_MidLoopCancelRollsBackCleanly", testStageBTFilesCrossVolCancel)
	t.Run("TempDirEqualsTargetDir_MidLoopCancelRollsBackCleanly", func(t *testing.T) {
		testStageBTFilesMidLoopCancel(t, true)
	})
	t.Run("RollbackSkipsOccupiedTargetAndReturnsStagedTrue", testStageBTFilesRollbackBlocked)
	t.Run("RollbackRenameFailureReturnsStagedTrue", testStageBTFilesRollbackError)
}

func testStageBTFilesMidLoopCancel(t *testing.T, sameWorkDir bool) {
	baseFS, target, work, tk, dataA, corruptB := setupTwoFileCorruptRecheckFixture(t, sameWorkDir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hookFS := &stagingHookFS{
		ScopedRootFS: baseFS,
		onRename: func(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error {
			err := baseFS.RenameAcrossDirs(srcDir, srcDest, dstDir, dstDest)
			if err == nil && srcDest.SlashPath() == "set/a.bin" {
				cancel()
			}
			return err
		},
	}
	rep := verifyBitTorrentRecheck(ctx, hookFS, ".part", tk, true, nil, nil)
	if !errors.Is(rep.Err, context.Canceled) || rep.StagedForRepair || (rep.Progress != nil && rep.Progress.ClearCompletedAt) {
		t.Fatalf("expected clean rollback with Canceled + StagedForRepair=false, got %+v", rep)
	}
	assertTargetIntactAndPartsAbsent(t, baseFS, target, work, dataA, corruptB)
}

func testStageBTFilesMidLoopIOError(t *testing.T) {
	baseFS, target, work, tk, dataA, corruptB := setupTwoFileCorruptRecheckFixture(t, false)
	ioErr := errors.New("injected rename failure on second file")
	hookFS := &stagingHookFS{
		ScopedRootFS: baseFS,
		onRename: func(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error {
			if srcDest.SlashPath() == "set/b.bin" {
				return ioErr
			}
			return baseFS.RenameAcrossDirs(srcDir, srcDest, dstDir, dstDest)
		},
	}
	rep := verifyBitTorrentRecheck(context.Background(), hookFS, ".part", tk, true, nil, nil)
	if !errors.Is(rep.Err, ioErr) || rep.StagedForRepair || (rep.Progress != nil && rep.Progress.ClearCompletedAt) {
		t.Fatalf("expected clean rollback with ioErr + StagedForRepair=false, got %+v", rep)
	}
	assertTargetIntactAndPartsAbsent(t, baseFS, target, work, dataA, corruptB)
}

func testStageBTFilesCrossVolCancel(t *testing.T) {
	baseFS, target, work, tk, dataA, corruptB := setupTwoFileCorruptRecheckFixture(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hookFS := &stagingHookFS{
		ScopedRootFS: crossVolRenameFS{SimScopedFS: baseFS},
		onRemove: func(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
			if dir.Raw() == target.Raw() && dest.SlashPath() == "set/a.bin" {
				cancel()
			}
			return nil
		},
	}
	rep := verifyBitTorrentRecheck(ctx, hookFS, ".part", tk, true, nil, nil)
	if !errors.Is(rep.Err, context.Canceled) || rep.StagedForRepair || (rep.Progress != nil && rep.Progress.ClearCompletedAt) {
		t.Fatalf("expected clean cross-volume rollback with StagedForRepair=false, got %+v", rep)
	}
	assertTargetIntactAndPartsAbsent(t, baseFS, target, work, dataA, corruptB)
}

func testStageBTFilesRollbackBlocked(t *testing.T) {
	baseFS, target, work, tk, dataA, corruptB := setupTwoFileCorruptRecheckFixture(t, false)
	extBytes := []byte("EXTERNAL-DATA!!!")
	ioErr := errors.New("injected failure on b.bin")
	hookFS := &stagingHookFS{
		ScopedRootFS: baseFS,
		onRename: func(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error {
			if srcDest.SlashPath() == "set/b.bin" {
				writeRecheckFile(t, baseFS, target, mustRecheckDest(t, "set/a.bin"), extBytes)
				return ioErr
			}
			return baseFS.RenameAcrossDirs(srcDir, srcDest, dstDir, dstDest)
		},
	}
	rep := verifyBitTorrentRecheck(context.Background(), hookFS, ".part", tk, true, nil, nil)
	if !errors.Is(rep.Err, ioErr) || !rep.StagedForRepair || rep.Progress == nil || !rep.Progress.ClearCompletedAt {
		t.Fatalf("expected StagedForRepair=true + ClearCompletedAt=true when rollback blocked, got %+v", rep)
	}
	if got := readRecheckFile(t, baseFS, target, mustRecheckDest(t, "set/a.bin")); !bytes.Equal(got, extBytes) {
		t.Fatalf("rollback must not overwrite existing target file: got %q, want %q", got, extBytes)
	}
	if got := readRecheckFile(t, baseFS, work, mustRecheckDest(t, "set/a.bin.part")); !bytes.Equal(got, dataA) {
		t.Fatalf("expected a.bin.part preserved: got %q, want %q", got, dataA)
	}
	if got := readRecheckFile(t, baseFS, target, mustRecheckDest(t, "set/b.bin")); !bytes.Equal(got, corruptB) {
		t.Fatalf("expected b.bin unchanged: got %q, want %q", got, corruptB)
	}
}

func testStageBTFilesRollbackError(t *testing.T) {
	baseFS, target, work, tk, dataA, _ := setupTwoFileCorruptRecheckFixture(t, false)
	ioErr := errors.New("injected failure on b.bin")
	rbErr := errors.New("injected rollback failure")
	hookFS := &stagingHookFS{
		ScopedRootFS: baseFS,
		onRename: func(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error {
			if srcDest.SlashPath() == "set/b.bin" {
				return ioErr
			}
			if srcDest.SlashPath() == "set/a.bin.part" {
				return rbErr
			}
			return baseFS.RenameAcrossDirs(srcDir, srcDest, dstDir, dstDest)
		},
	}
	rep := verifyBitTorrentRecheck(context.Background(), hookFS, ".part", tk, true, nil, nil)
	if !errors.Is(rep.Err, ioErr) || !rep.StagedForRepair || rep.Progress == nil || !rep.Progress.ClearCompletedAt {
		t.Fatalf("expected StagedForRepair=true + ClearCompletedAt=true on rollback error, got %+v", rep)
	}
	if ok, _ := fileExistsInRoot(baseFS, target, mustRecheckDest(t, "set/a.bin")); ok {
		t.Fatal("expected target a.bin absent after failed rollback")
	}
	if got := readRecheckFile(t, baseFS, work, mustRecheckDest(t, "set/a.bin.part")); !bytes.Equal(got, dataA) {
		t.Fatalf("expected a.bin.part preserved: got %q, want %q", got, dataA)
	}
}
