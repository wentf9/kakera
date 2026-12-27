package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func TestVerifyNonBTRecheck_CasesAndCancel(t *testing.T) {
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

	payload := []byte("hello-recheck-world")
	sum := sha256.Sum256(payload)
	cs, err := option.ParseChecksum("sha-256=" + hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	wrongCS, err := option.ParseChecksum("sha-256=" + strings.Repeat("00", 32))
	if err != nil {
		t.Fatal(err)
	}
	rel := mustRecheckDest(t, "file.bin")
	httpGID, err := task.GIDFromTaskID(task.TaskID(1))
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID: 1, GID: httpGID, Protocol: task.ProtocolHTTP,
		TargetDir: target, TempDir: algebraic.Some(work),
		Files:    []task.TaskFile{{Index: 1, RelPath: rel, Length: int64(len(payload)), Selected: true}},
		Progress: task.TaskProgress{TotalLength: int64(len(payload)), CompletedLength: int64(len(payload))},
	}

	repMiss := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil)
	if !errors.Is(repMiss.Err, ports.ErrNotFound) || repMiss.Progress == nil || !repMiss.Progress.ResetSegments || !repMiss.Progress.ClearCompletedAt {
		t.Fatalf("missing finalized = %+v", repMiss)
	}

	writeRecheckFile(t, fs, target, rel, payload)
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{Checksum: algebraic.Some(cs)}, true, nil); !rep.Complete || rep.Err != nil {
		t.Fatalf("valid checksum = %+v", rep)
	}
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil); !rep.Complete || rep.Err != nil {
		t.Fatalf("valid no-checksum = %+v", rep)
	}
	repWrong := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{Checksum: algebraic.Some(wrongCS)}, true, nil)
	if !errors.Is(repWrong.Err, ErrChecksumMismatch) || repWrong.ErrCode != errCodeChecksumMismatch || !repWrong.Progress.ResetSegments {
		t.Fatalf("wrong checksum = %+v", repWrong)
	}

	writeRecheckFile(t, fs, target, rel, payload[:5])
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil); !errors.Is(rep.Err, ErrChecksumMismatch) || !rep.Progress.ClearCompletedAt {
		t.Fatalf("truncated finalized = %+v", rep)
	}

	var segs interval.Set
	segs, err = segs.Add(0, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	tk.Progress.Segments = segs
	writeRecheckFile(t, fs, work, mustRecheckDest(t, "file.bin.part"), payload[:4])
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, false, nil); !errors.Is(rep.Err, ErrChecksumMismatch) {
		t.Fatalf("truncated part = %+v", rep)
	}

	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if rep := verifyNonBTRecheck(cCtx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil); !errors.Is(rep.Err, context.Canceled) {
		t.Fatalf("canceled ctx = %+v, want context.Canceled", rep)
	}
}

func TestSegmentsOverlapAndCoverage(t *testing.T) {
	defer goleak.VerifyNone(t)
	segs, err := interval.New(
		interval.Range{Start: 0, End: 100},
		interval.Range{Start: 120, End: 150},
		interval.Range{Start: 180, End: 250},
	)
	if err != nil {
		t.Fatal(err)
	}

	if segmentsOverlapRange(interval.Empty(), 0, 100) {
		t.Fatal("empty set must not overlap")
	}
	if segmentsOverlapRange(segs, 100, 100) || segmentsOverlapRange(segs, 100, 50) {
		t.Fatal("empty or inverted range must not overlap")
	}
	if segmentsOverlapRange(segs, 100, 120) {
		t.Fatal("gap [100,120) must not overlap")
	}
	if segmentsOverlapRange(segs, 250, 300) {
		t.Fatal("tail [250,300) must not overlap")
	}
	if !segmentsOverlapRange(segs, 100, 200) {
		t.Fatal("[100,200) must overlap")
	}

	covered, maxEnd := segmentCoverageInRange(segs, 100, 200)
	if covered != 50 || maxEnd != 100 {
		t.Fatalf("segmentCoverageInRange([100,200)) = (%d, %d), want (50, 100)", covered, maxEnd)
	}
	covered2, maxEnd2 := segmentCoverageInRange(segs, 0, 100)
	if covered2 != 100 || maxEnd2 != 100 {
		t.Fatalf("segmentCoverageInRange([0,100)) = (%d, %d), want (100, 100)", covered2, maxEnd2)
	}
	covered3, maxEnd3 := segmentCoverageInRange(segs, 100, 120)
	if covered3 != 0 || maxEnd3 != 0 {
		t.Fatalf("segmentCoverageInRange([100,120)) = (%d, %d), want (0, 0)", covered3, maxEnd3)
	}
}

func newMultiFileNonBTTask(
	t *testing.T,
	proto task.Protocol,
	target, work pathalg.LocalDir,
	files []task.TaskFile,
	prog task.TaskProgress,
) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(task.TaskID(42))
	if err != nil {
		t.Fatal(err)
	}
	return &task.Task{
		ID:        42,
		GID:       gid,
		Protocol:  proto,
		TargetDir: target,
		TempDir:   algebraic.Some(work),
		Files:     files,
		Progress:  prog,
	}
}

func assertMonotonicProgress(t *testing.T, seen []int64, wantFinal int64) {
	t.Helper()
	if len(seen) < 2 || seen[len(seen)-1] != wantFinal {
		t.Fatalf("cumulative progress = %v, want >=2 updates ending at %d", seen, wantFinal)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("non-monotonic cumulative progress: %v", seen)
		}
	}
}

func assertFinalizedFailureReset(t *testing.T, label string, rep recheckReport, wantErr error, wantCode int, fileCount int) {
	t.Helper()
	if !errors.Is(rep.Err, wantErr) || (wantCode != 0 && rep.ErrCode != wantCode) {
		t.Fatalf("%s = %+v, want err=%v code=%d", label, rep, wantErr, wantCode)
	}
	if rep.Progress == nil || !rep.Progress.ResetSegments || !rep.Progress.ClearCompletedAt || len(rep.Progress.FileCompletedLengths) != fileCount {
		t.Fatalf("%s progress = %+v, want reset segments + clear completed + %d file lengths", label, rep.Progress, fileCount)
	}
}

func removeRecheckEntry(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) {
	t.Helper()
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error { return root.Remove(dest) }); err != nil {
		t.Fatal(err)
	}
}

func replaceWithDirRecheck(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) {
	t.Helper()
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		if err := root.Remove(dest); err != nil {
			return err
		}
		return root.MkdirAll(dest, 0o755)
	}); err != nil {
		t.Fatal(err)
	}
}

func setupMultiFileRecheckDirs(t *testing.T, clk ports.Clock, targetRaw, workRaw string) (*sim.SimScopedFS, pathalg.LocalDir, pathalg.LocalDir) {
	t.Helper()
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	target := mustRecheckDir(t, targetRaw)
	work := mustRecheckDir(t, workRaw)
	if err := fs.EnsureRoot(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fs.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}
	return fs, target, work
}

func TestVerifyNonBTRecheck_MultiFileFinalized(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewSynctestClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	fs, target, work := setupMultiFileRecheckDirs(t, clk, "/dl-mf", "/work-mf")

	p1 := make([]byte, verifyProgressStepBytes+1024)
	p3 := make([]byte, verifyProgressStepBytes+2048)
	sim.FillDeterministic(11, 0, p1)
	sim.FillDeterministic(22, 0, p3)
	f1 := mustRecheckDest(t, "bucket/a.bin")
	f2 := mustRecheckDest(t, "bucket/skip.bin")
	f3 := mustRecheckDest(t, "bucket/sub/b.bin")
	f4 := mustRecheckDest(t, "bucket/sub/empty.txt")
	totalLen := int64(len(p1) + len(p3))

	tk := newMultiFileNonBTTask(t, task.ProtocolS3, target, work, []task.TaskFile{
		{Index: 1, RelPath: f1, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true},
		{Index: 2, RelPath: f2, Length: 999, Selected: false},
		{Index: 3, RelPath: f3, Length: int64(len(p3)), CompletedLength: int64(len(p3)), Selected: true},
		{Index: 4, RelPath: f4, Length: 0, Selected: true},
	}, task.TaskProgress{TotalLength: totalLen, CompletedLength: totalLen})

	writeRecheckFile(t, fs, target, f1, p1)
	writeRecheckFile(t, fs, target, f3, p3)
	writeRecheckFile(t, fs, target, f4, nil)

	var seen []int64
	rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, func(v int64) {
		seen = append(seen, v)
	})
	if !rep.Complete || rep.Err != nil {
		t.Fatalf("valid finalized multi-file = %+v", rep)
	}
	assertMonotonicProgress(t, seen, totalLen)

	cs, err := option.ParseChecksum("sha-256=" + strings.Repeat("aa", 32))
	if err != nil {
		t.Fatal(err)
	}
	repCS := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{Checksum: algebraic.Some(cs)}, true, nil)
	if !errors.Is(repCS.Err, ErrInvalidOption) || repCS.Progress != nil {
		t.Fatalf("multi-file checksum = %+v, want ErrInvalidOption with nil Progress", repCS)
	}

	writeRecheckFile(t, fs, target, f4, []byte("x"))
	assertFinalizedFailureReset(t, "non-empty 0-byte finalized",
		verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil),
		ErrChecksumMismatch, errCodeChecksumMismatch, len(tk.Files))
	writeRecheckFile(t, fs, target, f4, nil)

	writeRecheckFile(t, fs, target, f3, p3[:10])
	assertFinalizedFailureReset(t, "truncated finalized",
		verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil),
		ErrChecksumMismatch, errCodeChecksumMismatch, len(tk.Files))
	writeRecheckFile(t, fs, target, f3, p3)

	replaceWithDirRecheck(t, fs, target, f3)
	assertFinalizedFailureReset(t, "non-regular finalized",
		verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil),
		ports.ErrInvalidArgument, 0, len(tk.Files))

	removeRecheckEntry(t, fs, target, f3)
	assertFinalizedFailureReset(t, "missing finalized",
		verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, nil),
		ports.ErrNotFound, errCodeFileIO, len(tk.Files))

	writeRecheckFile(t, fs, target, f3, p3)
	midCtx, midCancel := context.WithCancel(ctx)
	repMidCancel := verifyNonBTRecheck(midCtx, fs, ".part", tk, option.EffectiveTaskOptions{}, true, func(_ int64) {
		midCancel()
	})
	if !errors.Is(repMidCancel.Err, context.Canceled) || repMidCancel.Progress != nil {
		t.Fatalf("mid-cancel finalized = %+v, want context.Canceled with nil Progress", repMidCancel)
	}
}

func TestVerifyNonBTRecheck_MultiFileUnfinalized(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewSynctestClock(time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC))
	fs, target, work := setupMultiFileRecheckDirs(t, clk, "/dl-unfin", "/work-unfin")

	p1 := []byte("first-file-payload-1000")
	p3 := []byte("third-file-payload-200000")
	p5 := []byte("fifth-file-untouched-300")
	f1 := mustRecheckDest(t, "dir/f1.bin")
	f2 := mustRecheckDest(t, "dir/unselected.bin")
	f3 := mustRecheckDest(t, "dir/sub/f3.bin")
	f4 := mustRecheckDest(t, "dir/empty.txt")
	f5 := mustRecheckDest(t, "dir/f5.bin")
	f1Part, _ := f1.WithSuffix(".part")
	f3Part, _ := f3.WithSuffix(".part")
	f4Part, _ := f4.WithSuffix(".part")
	f5Part, _ := f5.WithSuffix(".part")

	files := []task.TaskFile{
		{Index: 1, RelPath: f1, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true},
		{Index: 2, RelPath: f2, Length: 500, Selected: false},
		{Index: 3, RelPath: f3, Length: int64(len(p3)), CompletedLength: int64(len(p3)), Selected: true},
		{Index: 4, RelPath: f4, Length: 0, Selected: true},
		{Index: 5, RelPath: f5, Length: int64(len(p5)), CompletedLength: int64(len(p5)), Selected: true},
	}
	totalLen := int64(len(p1) + len(p3) + len(p5))
	fullSegs, err := interval.New(interval.Range{Start: 0, End: totalLen})
	if err != nil {
		t.Fatal(err)
	}
	tk := newMultiFileNonBTTask(t, task.ProtocolSFTP, target, work, files, task.TaskProgress{
		TotalLength: totalLen, CompletedLength: totalLen, Segments: fullSegs,
	})

	writeRecheckFile(t, fs, work, f1Part, p1)
	writeRecheckFile(t, fs, work, f3Part, p3)
	writeRecheckFile(t, fs, work, f4Part, nil)
	writeRecheckFile(t, fs, work, f5Part, p5)

	checkUnfinalizedCompleteAndZeroByteCases(t, ctx, fs, work, tk, f4Part, totalLen)
	checkUnfinalizedPartialAndErrorCases(t, ctx, fs, work, tk, f1Part, f3Part, f5Part, p1, p3)
}

func checkUnfinalizedCompleteAndZeroByteCases(
	t *testing.T, ctx context.Context, fs ports.ScopedRootFS, work pathalg.LocalDir,
	tk *task.Task, f4Part pathalg.LocalRootedDest, totalLen int64,
) {
	t.Helper()
	var verified int64
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, false, func(v int64) {
		verified = v
	}); !rep.Complete || rep.Err != nil {
		t.Fatalf("all complete unfinalized = %+v", rep)
	}
	if verified != totalLen {
		t.Fatalf("verified = %d, want %d", verified, totalLen)
	}

	removeRecheckEntry(t, fs, work, f4Part)
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, false, nil); rep.Complete || rep.Err != nil {
		t.Fatalf("missing 0-byte .part = %+v, want Complete=false Err=nil", rep)
	}

	writeRecheckFile(t, fs, work, f4Part, []byte("extra"))
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, false, nil); rep.Complete || rep.Err != nil {
		t.Fatalf("oversized 0-byte .part = %+v, want Complete=false Err=nil", rep)
	}

	replaceWithDirRecheck(t, fs, work, f4Part)
	if rep := verifyNonBTRecheck(ctx, fs, ".part", tk, option.EffectiveTaskOptions{}, false, nil); !errors.Is(rep.Err, ports.ErrInvalidArgument) {
		t.Fatalf("dir 0-byte .part = %+v, want ErrInvalidArgument", rep)
	}
	removeRecheckEntry(t, fs, work, f4Part)
}

func checkUnfinalizedPartialAndErrorCases(
	t *testing.T, ctx context.Context, fs ports.ScopedRootFS, work pathalg.LocalDir,
	tk *task.Task, f1Part, f3Part, f5Part pathalg.LocalRootedDest, p1, p3 []byte,
) {
	t.Helper()
	removeRecheckEntry(t, fs, work, f5Part)
	v3Start := int64(len(p1))
	v3Mid := v3Start + int64(len(p3))/2
	v3End := v3Start + int64(len(p3))
	partialSegs, err := interval.New(
		interval.Range{Start: 0, End: v3Start},
		interval.Range{Start: v3Mid, End: v3End},
	)
	if err != nil {
		t.Fatal(err)
	}
	partialTask := tk.Clone()
	partialTask.Files[2].CompletedLength = v3End - v3Mid
	partialTask.Files[4].CompletedLength = 0
	partialTask.Progress.Segments = partialSegs
	partialTask.Progress.CompletedLength = partialSegs.TotalCovered()

	if rep := verifyNonBTRecheck(ctx, fs, ".part", &partialTask, option.EffectiveTaskOptions{}, false, nil); rep.Complete || rep.Err != nil {
		t.Fatalf("partial non-contiguous = %+v, want Complete=false Err=nil", rep)
	}

	// Step0 renamed .part file must also be resolved transparently.
	step0F1, err := step0PartDestFor(partialTask.GID, 1, partialTask.Files[0].RelPath, ".part")
	if err != nil {
		t.Fatal(err)
	}
	removeRecheckEntry(t, fs, work, f1Part)
	writeRecheckFile(t, fs, work, step0F1, p1)
	if rep := verifyNonBTRecheck(ctx, fs, ".part", &partialTask, option.EffectiveTaskOptions{}, false, nil); rep.Complete || rep.Err != nil {
		t.Fatalf("step0 part partial = %+v, want Complete=false Err=nil", rep)
	}
	removeRecheckEntry(t, fs, work, step0F1)
	writeRecheckFile(t, fs, work, f1Part, p1)

	writeRecheckFile(t, fs, work, f3Part, p3[:len(p3)-1])
	if rep := verifyNonBTRecheck(ctx, fs, ".part", &partialTask, option.EffectiveTaskOptions{}, false, nil); !errors.Is(rep.Err, ErrChecksumMismatch) || rep.ErrCode != errCodeChecksumMismatch {
		t.Fatalf("truncated non-contiguous .part = %+v, want ErrChecksumMismatch", rep)
	}

	writeRecheckFile(t, fs, work, f3Part, p3)
	removeRecheckEntry(t, fs, work, f1Part)
	if rep := verifyNonBTRecheck(ctx, fs, ".part", &partialTask, option.EffectiveTaskOptions{}, false, nil); !errors.Is(rep.Err, ports.ErrNotFound) || rep.ErrCode != errCodeFileIO {
		t.Fatalf("missing progressed .part = %+v, want ErrNotFound", rep)
	}

	cs, err := option.ParseChecksum("sha-256=" + strings.Repeat("bb", 32))
	if err != nil {
		t.Fatal(err)
	}
	if rep := verifyNonBTRecheck(ctx, fs, ".part", &partialTask, option.EffectiveTaskOptions{Checksum: algebraic.Some(cs)}, false, nil); !errors.Is(rep.Err, ErrInvalidOption) {
		t.Fatalf("unfinalized multi-file checksum = %+v, want ErrInvalidOption", rep)
	}
}
