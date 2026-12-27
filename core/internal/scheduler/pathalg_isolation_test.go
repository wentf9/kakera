package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func TestSchedulerAndFinalizer_PartSuffixValidation(t *testing.T) {
	defer goleak.VerifyNone(t)
	badSuffixes := []string{
		"1.part",
		"n.part",
		"tmp",
		".",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom),
	}
	goodSuffixes := []string{
		".part",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom-1),
	}
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		t.Run(flavor.String(), func(t *testing.T) {
			assertPartSuffixAcceptedAndRejected(t, flavor, badSuffixes, goodSuffixes)
		})
	}
}

func assertPartSuffixAcceptedAndRejected(t *testing.T, flavor pathalg.LocalPathFlavor, badSuffixes, goodSuffixes []string) {
	t.Helper()
	clk := sim.NewManualClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(flavor, clk)
	repo := sim.NewSimTaskRepo()
	dirRaw := "/dl"
	if flavor == pathalg.LocalPathFlavorWindows {
		dirRaw = `C:\dl`
	}
	targetDir := mustDir(t, dirRaw, flavor)

	for _, suf := range badSuffixes {
		if _, err := scheduler.NewFinalizer(fs, repo, clk, suf); !errors.Is(err, scheduler.ErrInvalidConfig) {
			t.Fatalf("NewFinalizer(%s, %q) err = %v, want ErrInvalidConfig", flavor, suf, err)
		}
		cfg := scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(1),
			OfflineImport: true, DefaultTargetDir: targetDir, PartSuffix: suf,
		}
		if _, err := scheduler.New(cfg); !errors.Is(err, scheduler.ErrInvalidConfig) {
			t.Fatalf("scheduler.New(%s, %q) err = %v, want ErrInvalidConfig", flavor, suf, err)
		}
	}
	for _, suf := range goodSuffixes {
		if _, err := scheduler.NewFinalizer(fs, repo, clk, suf); err != nil {
			t.Fatalf("NewFinalizer(%s, %q) unexpected err: %v", flavor, suf, err)
		}
	}
}

type chainFixture struct {
	ctx       context.Context
	clk       ports.Clock
	fs        *sim.SimScopedFS
	repo      *sim.SimTaskRepo
	targetDir pathalg.LocalDir
	fin       *scheduler.Finalizer
}

func newSameDirChainFixture(t *testing.T, flavor pathalg.LocalPathFlavor) *chainFixture {
	t.Helper()
	clk := sim.NewManualClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(flavor, clk)
	repo := sim.NewSimTaskRepo()
	dirRaw := "/dl"
	if flavor == pathalg.LocalPathFlavorWindows {
		dirRaw = `C:\dl`
	}
	targetDir := mustDir(t, dirRaw, flavor)
	if err := fs.EnsureRoot(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
	if err != nil {
		t.Fatal(err)
	}
	return &chainFixture{
		ctx:       context.Background(),
		clk:       clk,
		fs:        fs,
		repo:      repo,
		targetDir: targetDir,
		fin:       fin,
	}
}

func makeSameDirMultiFileTask(
	t *testing.T,
	id task.TaskID,
	targetDir pathalg.LocalDir,
	phase task.FinalizingPhase,
	relPaths []string,
	payloads [][]byte,
) *task.Task {
	t.Helper()
	flavor := targetDir.Flavor()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]task.TaskFile, len(relPaths))
	var total int64
	for i, raw := range relPaths {
		rel := mustDest(t, raw, flavor)
		n := int64(len(payloads[i]))
		total += n
		files[i] = task.TaskFile{Index: i + 1, RelPath: rel, Length: n, CompletedLength: n, Selected: true}
	}
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	return &task.Task{
		ID:              id,
		GID:             gid,
		Protocol:        task.ProtocolBitTorrent,
		State:           task.StateFinalizing,
		FinalizingPhase: phase,
		QueueOrder:      int64(id),
		Name:            "pkg",
		URIs:            []string{"magnet:?xt=urn:btih:abababababababababababababababababababab"},
		TargetDir:       targetDir,
		TempDir:         algebraic.None[pathalg.LocalDir](),
		Files:           files,
		Progress:        task.TaskProgress{TotalLength: total, CompletedLength: total},
		CreatedAt:       now,
		UpdatedAt:       now,
	}
}

func writeInitialParts(t *testing.T, fx *chainFixture, tk *task.Task, payloads [][]byte) {
	t.Helper()
	for i, tf := range tk.Files {
		part, err := tf.RelPath.WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}
		writeDurableFile(t, fx.fs, fx.targetDir, part, payloads[i])
	}
}

func assertFilesPayload(t *testing.T, fx *chainFixture, rels []string, payloads [][]byte) {
	t.Helper()
	flavor := fx.targetDir.Flavor()
	for i, raw := range rels {
		got := readFileMust(t, fx.fs, fx.targetDir, mustDest(t, raw, flavor))
		if !bytes.Equal(got, payloads[i]) {
			t.Fatalf("file %q payload = %q, want %q", raw, got, payloads[i])
		}
	}
}

func TestFinalizer_SameDirIntraTaskTargetPartIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("TwoFile_AllowOverwriteTrue", testSameDirTwoFileOverwriteTrue)
	t.Run("ThreeFileChain_AllowOverwriteTrue", testSameDirThreeFileChainOverwriteTrue)
	t.Run("ThreeFileChain_NoOverwrite_AndConflictRollback", testSameDirThreeFileChainNoOverwrite)
	t.Run("ThreeFileChain_AutoFileRenaming_NoSiblingCollision", testSameDirAutoRenameNoSiblingCollision)
	t.Run("Step0AndOrigPartBothExist_FailClosed", testSameDirStep0AndOrigPartFailClosed)
	t.Run("DirectCopyingEntry_Orders3FileChain", testSameDirDirectCopyingEntry3FileChain)
	t.Run("Step1PartialAndPreStep2AllCommittedCrash_3FileChain", testSameDirStep1AndPreStep2Crash3FileChain)
	t.Run("Step2CommittedAndBootstrapOrphanCleanup_Preserves3FileChain", testSameDirCommittedAndBootstrapOrphanCleanup)
	t.Run("RecoverAlreadyRenamed_DoesNotStealSiblingPart", testRecoverAlreadyRenamedDoesNotStealSiblingPart)
	t.Run("RecoverAlreadyRenamed_RollsBackOnLaterFileFailure", testRecoverAlreadyRenamedRollsBackOnLaterFileFailure)
}

func testSameDirTwoFileOverwriteTrue(t *testing.T) {
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	rels := []string{"pkg/data.bin.part", "pkg/data.bin"}
	payloads := [][]byte{[]byte("PAYLOAD-1"), []byte("PAYLOAD-2")}
	tk := makeSameDirMultiFileTask(t, 8101, fx.targetDir, task.FinalizingPhaseNone, rels, payloads)
	writeInitialParts(t, fx, tk, payloads)
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	opts := defaultEffectiveOpts(t)
	opts.AllowOverwrite = true
	res, err := fx.fin.Finalize(fx.ctx, tk, opts)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if len(res.CleanupParts) != 0 {
		t.Fatalf("unexpected CleanupParts: %v", res.CleanupParts)
	}
	assertFilesPayload(t, fx, rels, payloads)
	assertFileExists(t, fx.fs, fx.targetDir, mustDest(t, "pkg/data.bin.part.part", pathalg.LocalPathFlavorPOSIX), false)
}

func testSameDirThreeFileChainOverwriteTrue(t *testing.T) {
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	rels := []string{"pkg/f.part.part", "pkg/f.part", "pkg/f"}
	payloads := [][]byte{[]byte("P0"), []byte("P1"), []byte("P2")}
	tk := makeSameDirMultiFileTask(t, 8102, fx.targetDir, task.FinalizingPhaseNone, rels, payloads)
	writeInitialParts(t, fx, tk, payloads)
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	opts := defaultEffectiveOpts(t)
	opts.AllowOverwrite = true
	if _, err := fx.fin.Finalize(fx.ctx, tk, opts); err != nil {
		t.Fatalf("Finalize(3-file chain): %v", err)
	}
	assertFilesPayload(t, fx, rels, payloads)
	assertFileExists(t, fx.fs, fx.targetDir, mustDest(t, "pkg/f.part.part.part", pathalg.LocalPathFlavorPOSIX), false)
}

func testSameDirThreeFileChainNoOverwrite(t *testing.T) {
	// Case A: no pre-existing files -> succeeds without spurious conflict.
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	rels := []string{"pkg/f.part.part", "pkg/f.part", "pkg/f"}
	payloads := [][]byte{[]byte("P0"), []byte("P1"), []byte("P2")}
	tk := makeSameDirMultiFileTask(t, 8103, fx.targetDir, task.FinalizingPhaseNone, rels, payloads)
	writeInitialParts(t, fx, tk, payloads)
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	opts := defaultEffectiveOpts(t)
	opts.AllowOverwrite = false
	opts.AutoFileRenaming = false
	if _, err := fx.fin.Finalize(fx.ctx, tk, opts); err != nil {
		t.Fatalf("Finalize(no preexisting): %v", err)
	}
	assertFilesPayload(t, fx, rels, payloads)

	// Case B: pre-existing pkg/f -> ErrFileConflict AND staged step0 parts rolled back to origPart.
	fx2 := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	tk2 := makeSameDirMultiFileTask(t, 8104, fx2.targetDir, task.FinalizingPhaseNone, rels, payloads)
	writeInitialParts(t, fx2, tk2, payloads)
	writeDurableFile(t, fx2.fs, fx2.targetDir, mustDest(t, "pkg/f", pathalg.LocalPathFlavorPOSIX), []byte("PREEXISTING"))
	seedRepoTask(t, fx2.ctx, fx2.repo, tk2)

	if _, err := fx2.fin.Finalize(fx2.ctx, tk2, opts); !errors.Is(err, scheduler.ErrFileConflict) {
		t.Fatalf("Finalize(preexisting) err = %v, want ErrFileConflict", err)
	}
	assertFilesPayload(t, fx2, []string{"pkg/f.part.part.part", "pkg/f.part.part", "pkg/f.part", "pkg/f"},
		[][]byte{[]byte("P0"), []byte("P1"), []byte("P2"), []byte("PREEXISTING")})
}

func testSameDirAutoRenameNoSiblingCollision(t *testing.T) {
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	// pkg/f has a pre-existing file on disk so AutoFileRenaming tries pkg/f (1);
	// meanwhile pkg/f (1) is a sibling whose origPart pkg/f (1).part is staged out of the way by pkg/f (1).part sibling!
	rels := []string{"pkg/f.part.part", "pkg/f.part", "pkg/f", "pkg/f (1).part", "pkg/f (1)"}
	payloads := [][]byte{[]byte("P0"), []byte("P1"), []byte("P2"), []byte("P3"), []byte("P4")}
	tk := makeSameDirMultiFileTask(t, 8105, fx.targetDir, task.FinalizingPhaseNone, rels, payloads)
	writeInitialParts(t, fx, tk, payloads)
	writeDurableFile(t, fx.fs, fx.targetDir, mustDest(t, "pkg/f", pathalg.LocalPathFlavorPOSIX), []byte("PREEXISTING"))
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	opts := defaultEffectiveOpts(t)
	opts.AllowOverwrite = false
	opts.AutoFileRenaming = true
	res, err := fx.fin.Finalize(fx.ctx, tk, opts)
	if err != nil {
		t.Fatalf("Finalize(auto rename): %v", err)
	}
	if res.FinalFiles[2].RelPath.SlashPath() != "pkg/f (2)" {
		t.Fatalf("file 3 resolved = %q, want pkg/f (2) (must skip sibling pkg/f (1))", res.FinalFiles[2].RelPath.SlashPath())
	}
	assertFilesPayload(t, fx,
		[]string{"pkg/f", "pkg/f.part.part", "pkg/f.part", "pkg/f (2)", "pkg/f (1).part", "pkg/f (1)"},
		[][]byte{[]byte("PREEXISTING"), []byte("P0"), []byte("P1"), []byte("P2"), []byte("P3"), []byte("P4")})
}

func testSameDirStep0AndOrigPartFailClosed(t *testing.T) {
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	rels := []string{"pkg/f.part", "pkg/f"}
	payloads := [][]byte{[]byte("P1"), []byte("P2")}
	tk := makeSameDirMultiFileTask(t, 8106, fx.targetDir, task.FinalizingPhaseNone, rels, payloads)
	writeInitialParts(t, fx, tk, payloads)
	step0Stray := mustDest(t, "pkg/.kakera-part-"+tk.GID.String()+"-2.part", pathalg.LocalPathFlavorPOSIX)
	writeDurableFile(t, fx.fs, fx.targetDir, step0Stray, []byte("STRAY-STEP0"))
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	opts := defaultEffectiveOpts(t)
	opts.AllowOverwrite = true
	if _, err := fx.fin.Finalize(fx.ctx, tk, opts); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Fatalf("Finalize(stray step0 + origPart) err = %v, want ErrAlreadyExists", err)
	}
	assertFilesPayload(t, fx, []string{"pkg/f.part.part", "pkg/f.part", step0Stray.SlashPath()},
		[][]byte{[]byte("P1"), []byte("P2"), []byte("STRAY-STEP0")})
}

func testSameDirDirectCopyingEntry3FileChain(t *testing.T) {
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	rels := []string{"pkg/f.part.part", "pkg/f.part", "pkg/f"}
	payloads := [][]byte{[]byte("P0"), []byte("P1"), []byte("P2")}
	tk := makeSameDirMultiFileTask(t, 8107, fx.targetDir, task.FinalizingPhaseCopying, rels, payloads)
	writeInitialParts(t, fx, tk, payloads)
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	if _, err := fx.fin.Finalize(fx.ctx, tk, defaultEffectiveOpts(t)); err != nil {
		t.Fatalf("Finalize(direct Copying): %v", err)
	}
	assertFilesPayload(t, fx, rels, payloads)
}

func testSameDirStep1AndPreStep2Crash3FileChain(t *testing.T) {
	rels := []string{"pkg/f.part.part", "pkg/f.part", "pkg/f"}
	payloads := [][]byte{[]byte("P0"), []byte("P1"), []byte("P2")}

	// Subcase 1: File 3 committed (pkg/f = P2), crash before Files 2 & 1 commit.
	fx1 := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	tk1 := makeSameDirMultiFileTask(t, 8108, fx1.targetDir, task.FinalizingPhaseCopying, rels, payloads)
	writeDurableFile(t, fx1.fs, fx1.targetDir, mustDest(t, "pkg/f.part.part.part", pathalg.LocalPathFlavorPOSIX), payloads[0])
	writeDurableFile(t, fx1.fs, fx1.targetDir, mustDest(t, "pkg/f.part.part", pathalg.LocalPathFlavorPOSIX), payloads[1])
	writeDurableFile(t, fx1.fs, fx1.targetDir, mustDest(t, "pkg/f", pathalg.LocalPathFlavorPOSIX), payloads[2])
	seedRepoTask(t, fx1.ctx, fx1.repo, tk1)
	if _, err := fx1.fin.Finalize(fx1.ctx, tk1, defaultEffectiveOpts(t)); err != nil {
		t.Fatalf("Finalize(1 committed crash): %v", err)
	}
	assertFilesPayload(t, fx1, rels, payloads)

	// Subcase 2: Files 3 & 2 committed (pkg/f = P2, pkg/f.part = P1), crash before File 1 commits.
	fx2 := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	tk2 := makeSameDirMultiFileTask(t, 8109, fx2.targetDir, task.FinalizingPhaseCopying, rels, payloads)
	writeDurableFile(t, fx2.fs, fx2.targetDir, mustDest(t, "pkg/f.part.part.part", pathalg.LocalPathFlavorPOSIX), payloads[0])
	writeDurableFile(t, fx2.fs, fx2.targetDir, mustDest(t, "pkg/f.part", pathalg.LocalPathFlavorPOSIX), payloads[1])
	writeDurableFile(t, fx2.fs, fx2.targetDir, mustDest(t, "pkg/f", pathalg.LocalPathFlavorPOSIX), payloads[2])
	seedRepoTask(t, fx2.ctx, fx2.repo, tk2)
	if _, err := fx2.fin.Finalize(fx2.ctx, tk2, defaultEffectiveOpts(t)); err != nil {
		t.Fatalf("Finalize(2 committed crash): %v", err)
	}
	assertFilesPayload(t, fx2, rels, payloads)

	// Subcase 3: ALL 3 files committed on disk, crash right BEFORE Step 2 (phase still Copying).
	fx3 := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	tk3 := makeSameDirMultiFileTask(t, 8110, fx3.targetDir, task.FinalizingPhaseCopying, rels, payloads)
	for i, raw := range rels {
		writeDurableFile(t, fx3.fs, fx3.targetDir, mustDest(t, raw, pathalg.LocalPathFlavorPOSIX), payloads[i])
	}
	seedRepoTask(t, fx3.ctx, fx3.repo, tk3)
	if _, err := fx3.fin.Finalize(fx3.ctx, tk3, defaultEffectiveOpts(t)); err != nil {
		t.Fatalf("Finalize(all 3 committed pre-Step2 crash): %v", err)
	}
	assertFilesPayload(t, fx3, rels, payloads)

	// Subcase 4: Same pre-Step2 all-committed 3-file chain recovered end-to-end through full scheduler.New Bootstrap.
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		if err := fs.EnsureRoot(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		tk4 := makeSameDirMultiFileTask(t, 8112, targetDir, task.FinalizingPhaseCopying, rels, payloads)
		for i, raw := range rels {
			writeDurableFile(t, fs, targetDir, mustDest(t, raw, pathalg.LocalPathFlavorPOSIX), payloads[i])
		}
		seedRepoTask(t, ctx, repo, tk4)
		eng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(4),
			Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir, PartSuffix: ".part",
		})
		if err != nil {
			t.Fatalf("scheduler.New(pre-Step2 3-file chain): %v", err)
		}
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched, clk, tk4.GID, task.StateCompleted)
		if err := sched.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if got.State != task.StateCompleted {
			t.Fatalf("post-bootstrap state = %s, want Completed", got.State)
		}
		for i, raw := range rels {
			if b := readFileMust(t, fs, targetDir, mustDest(t, raw, pathalg.LocalPathFlavorPOSIX)); !bytes.Equal(b, payloads[i]) {
				t.Fatalf("file %q payload = %q, want %q", raw, b, payloads[i])
			}
		}
	})
}

func testSameDirCommittedAndBootstrapOrphanCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		if err := fs.EnsureRoot(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
		if err != nil {
			t.Fatal(err)
		}
		fx := &chainFixture{ctx: ctx, clk: clk, fs: fs, repo: repo, targetDir: targetDir, fin: fin}

		rels := []string{"pkg/f.part.part", "pkg/f.part", "pkg/f"}
		payloads := [][]byte{[]byte("P0"), []byte("P1"), []byte("P2")}
		tk := makeSameDirMultiFileTask(t, 8111, fx.targetDir, task.FinalizingPhaseCommitted, rels, payloads)
		for i, raw := range rels {
			writeDurableFile(t, fx.fs, fx.targetDir, mustDest(t, raw, pathalg.LocalPathFlavorPOSIX), payloads[i])
		}
		seedRepoTask(t, fx.ctx, fx.repo, tk)

		// 1. Direct handleAlreadyCommitted must NOT include sibling targets in CleanupParts.
		res, err := fx.fin.Finalize(fx.ctx, tk, defaultEffectiveOpts(t))
		if err != nil {
			t.Fatalf("Finalize(already Committed): %v", err)
		}
		if len(res.CleanupParts) != 0 {
			t.Fatalf("handleAlreadyCommitted CleanupParts = %v, want empty", res.CleanupParts)
		}
		assertFilesPayload(t, fx, rels, payloads)

		// 2. First Bootstrap recovers FinalizingPhaseCommitted -> Completed without deleting sibling targets.
		eng1 := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		sched1, err := scheduler.New(scheduler.Config{
			Repo: fx.repo, FS: fx.fs, Clock: clk, Entropy: sim.NewSeededRand(2),
			Engines: []ports.ProtocolEngine{eng1}, DefaultTargetDir: fx.targetDir, PartSuffix: ".part",
		})
		if err != nil {
			t.Fatalf("scheduler.New(bootstrap 1): %v", err)
		}
		if err := sched1.Bootstrap(fx.ctx); err != nil {
			t.Fatalf("Bootstrap(1): %v", err)
		}
		waitTaskState(t, sched1, clk, tk.GID, task.StateCompleted)
		if err := sched1.Shutdown(fx.ctx); err != nil {
			t.Fatalf("Shutdown(1): %v", err)
		}
		assertFilesPayload(t, fx, rels, payloads)

		// 3. Second Bootstrap runs terminal orphan cleanup (appendPostFinalizePartCandidates) — all 3 files survive!
		eng2 := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		sched2, err := scheduler.New(scheduler.Config{
			Repo: fx.repo, FS: fx.fs, Clock: clk, Entropy: sim.NewSeededRand(3),
			Engines: []ports.ProtocolEngine{eng2}, DefaultTargetDir: fx.targetDir, PartSuffix: ".part",
		})
		if err != nil {
			t.Fatalf("scheduler.New(bootstrap 2): %v", err)
		}
		if err := sched2.Bootstrap(fx.ctx); err != nil {
			t.Fatalf("Bootstrap(2): %v", err)
		}
		synctest.Wait()
		if err := sched2.Shutdown(fx.ctx); err != nil {
			t.Fatalf("Shutdown(2): %v", err)
		}
		assertFilesPayload(t, fx, rels, payloads)
	})
}

func testRecoverAlreadyRenamedDoesNotStealSiblingPart(t *testing.T) {
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	rels := []string{"a.txt", "a (1).txt"}
	payloads := [][]byte{[]byte("MISSING-0"), []byte("SIBLING-1")}
	tk := makeSameDirMultiFileTask(t, 8115, fx.targetDir, task.FinalizingPhaseNone, rels, payloads)
	// Only sibling files[1]'s part exists on disk; files[0]'s a.txt.part is missing.
	writeDurableFile(t, fx.fs, fx.targetDir, mustDest(t, "a (1).txt.part", pathalg.LocalPathFlavorPOSIX), payloads[1])
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	opts := defaultEffectiveOpts(t)
	opts.AllowOverwrite = false
	opts.AutoFileRenaming = true
	if _, err := fx.fin.Finalize(fx.ctx, tk, opts); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("Finalize(missing part with sibling a (1).txt.part) err = %v, want ErrNotFound", err)
	}
	assertFilesPayload(t, fx, []string{"a (1).txt.part"}, [][]byte{payloads[1]})
	assertFileExists(t, fx.fs, fx.targetDir, mustDest(t, "a (2).txt.part", pathalg.LocalPathFlavorPOSIX), false)
}

func testRecoverAlreadyRenamedRollsBackOnLaterFileFailure(t *testing.T) {
	fx := newSameDirChainFixture(t, pathalg.LocalPathFlavorPOSIX)
	rels := []string{"a.txt", "b.txt"}
	payloads := [][]byte{[]byte("LEGACY-A"), []byte("MISSING-B")}
	tk := makeSameDirMultiFileTask(t, 8116, fx.targetDir, task.FinalizingPhaseNone, rels, payloads)
	// Pre-existing a.txt & a (1).txt, legacy already-renamed a (1).txt.part present, b.txt.part missing.
	writeDurableFile(t, fx.fs, fx.targetDir, mustDest(t, "a.txt", pathalg.LocalPathFlavorPOSIX), []byte("PRE-A"))
	writeDurableFile(t, fx.fs, fx.targetDir, mustDest(t, "a (1).txt", pathalg.LocalPathFlavorPOSIX), []byte("PRE-A1"))
	writeDurableFile(t, fx.fs, fx.targetDir, mustDest(t, "a (1).txt.part", pathalg.LocalPathFlavorPOSIX), payloads[0])
	seedRepoTask(t, fx.ctx, fx.repo, tk)

	opts := defaultEffectiveOpts(t)
	opts.AllowOverwrite = false
	opts.AutoFileRenaming = true
	if _, err := fx.fin.Finalize(fx.ctx, tk, opts); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("Finalize(legacy rename + later missing part) err = %v, want ErrNotFound", err)
	}
	assertFilesPayload(t, fx, []string{"a (1).txt.part"}, [][]byte{payloads[0]})
	assertFileExists(t, fx.fs, fx.targetDir, mustDest(t, "a (2).txt.part", pathalg.LocalPathFlavorPOSIX), false)
}

func TestRenamePath_RejectsTargetPartCollision(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, nil)
		defer env.close(t)

		tk := env.seedPersistedTask(t, 8120, task.StatePaused, false, []string{"pkg/a.bin", "pkg/b.bin"}, nil)
		if _, err := env.sched.RenamePath(ctx, tk.GID, scheduler.RenamePathRequest{
			OldPath: "pkg/a.bin", NewPath: "pkg/b.bin.part",
		}); !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("RenamePath(a.bin -> b.bin.part) err = %v, want ErrFileConflict", err)
		}

		tk2 := env.seedPersistedTask(t, 8121, task.StatePaused, false, []string{"pkg/a.bin", "pkg/b.bin.part"}, nil)
		if _, err := env.sched.RenamePath(ctx, tk2.GID, scheduler.RenamePathRequest{
			OldPath: "pkg/a.bin", NewPath: "pkg/b.bin",
		}); !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("RenamePath(a.bin -> b.bin while b.bin.part exists) err = %v, want ErrFileConflict", err)
		}
	})
}

func TestPrecheckAddURIs_BatchPathConflictsOrderIndependent(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(5),
			Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir, PartSuffix: ".part",
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		defer func() {
			if err := sched.Shutdown(ctx); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
		}()

		makeReq := func(uri, out, dir, tempDir string) scheduler.AddURIRequest {
			var opts option.TaskOptionLayer
			opts.Out = algebraic.Some(out)
			if dir != "" {
				opts.Dir = algebraic.Some(dir)
			}
			if tempDir != "" {
				opts.TempDir = algebraic.Some(tempDir)
			}
			return scheduler.AddURIRequest{URIs: []string{uri}, Options: opts}
		}

		conflictBatches := []struct {
			name string
			reqs []scheduler.AddURIRequest
		}{
			{
				name: "target_part_forward",
				reqs: []scheduler.AddURIRequest{
					makeReq("https://example.test/1", "data.bin", "", ""),
					makeReq("https://example.test/2", "data.bin.part", "", ""),
				},
			},
			{
				name: "target_part_reverse",
				reqs: []scheduler.AddURIRequest{
					makeReq("https://example.test/1", "data.bin.part", "", ""),
					makeReq("https://example.test/2", "data.bin", "", ""),
				},
			},
			{
				name: "file_dir_forward",
				reqs: []scheduler.AddURIRequest{
					makeReq("https://example.test/1", "sub", "", ""),
					makeReq("https://example.test/2", "sub/a.bin", "", ""),
				},
			},
			{
				name: "file_dir_reverse",
				reqs: []scheduler.AddURIRequest{
					makeReq("https://example.test/1", "sub/a.bin", "", ""),
					makeReq("https://example.test/2", "sub", "", ""),
				},
			},
			{
				name: "cross_item_targetDir_equals_workDir",
				reqs: []scheduler.AddURIRequest{
					makeReq("https://example.test/1", "data.bin.part", "/dirA", "/tmpA"),
					makeReq("https://example.test/2", "data.bin", "/dirB", "/dirA"),
				},
			},
		}

		for _, tc := range conflictBatches {
			if err := sched.PrecheckAddURIs(ctx, tc.reqs); !errors.Is(err, scheduler.ErrFileConflict) {
				t.Fatalf("PrecheckAddURIs(%s) err = %v, want ErrFileConflict", tc.name, err)
			}
		}

		// Disjoint directories and separated TempDir must pass cleanly.
		for _, okReqs := range [][]scheduler.AddURIRequest{
			{
				makeReq("https://example.test/1", "data.bin", "/dirA", ""),
				makeReq("https://example.test/2", "data.bin.part", "/dirB", ""),
			},
			{
				makeReq("https://example.test/1", "data.bin", "/out", "/tmp"),
				makeReq("https://example.test/2", "data.bin.part", "/out", "/tmp"),
			},
		} {
			if err := sched.PrecheckAddURIs(ctx, okReqs); err != nil {
				t.Fatalf("PrecheckAddURIs(non-colliding) unexpected err: %v", err)
			}
		}
	})
}
