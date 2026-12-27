package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type finalizingCrashCase struct {
	name            string
	phase           task.FinalizingPhase
	crossVolume     bool
	writePart       bool
	writeTarget     bool
	writeStaleStage bool
	checksum        algebraic.Option[option.Checksum]
	wantState       task.TaskStateKind
	wantErrCode     int
}

func TestBootstrap_ReconcileFinalizingAtEveryStep(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := []byte("crash-recovery-payload-1234567890-abcdef")
	validCS := algebraic.Some(sha256Checksum(t, payload))
	badCS := algebraic.Some(mustChecksum(t, "sha-256=1111111111111111111111111111111111111111111111111111111111111111"))

	cases := []finalizingCrashCase{
		{
			name:      "PhaseNoneWithPart_SameVolume",
			phase:     task.FinalizingPhaseNone,
			writePart: true,
			wantState: task.StateCompleted,
		},
		{
			name:            "PhaseCopyingWithStaleStagingAndPart_CrossVolume",
			phase:           task.FinalizingPhaseCopying,
			crossVolume:     true,
			writePart:       true,
			writeStaleStage: true,
			wantState:       task.StateCompleted,
		},
		{
			name:        "PhaseCopyingAfterSameVolRename_ValidChecksum",
			phase:       task.FinalizingPhaseCopying,
			writeTarget: true,
			checksum:    validCS,
			wantState:   task.StateCompleted,
		},
		{
			name:        "PhaseCopyingAfterSameVolRename_CorruptChecksum",
			phase:       task.FinalizingPhaseCopying,
			writeTarget: true,
			checksum:    badCS,
			wantState:   task.StateError,
			wantErrCode: 32,
		},
		{
			name:        "PhaseCommittedWithLeftoverPart_CrossVolume",
			phase:       task.FinalizingPhaseCommitted,
			crossVolume: true,
			writePart:   true,
			writeTarget: true,
			wantState:   task.StateCompleted,
		},
		{
			name:        "PhaseCopyingMissingBothPartAndTarget",
			phase:       task.FinalizingPhaseCopying,
			wantState:   task.StateError,
			wantErrCode: 16,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runFinalizingCrashCase(t, tc, payload)
		})
	}
}

func runFinalizingCrashCase(t *testing.T, tc finalizingCrashCase, payload []byte) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		if tc.crossVolume {
			fs.SetVolume(tempDir, "ssd")
			fs.SetVolume(targetDir, "hdd")
		}
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		rel := mustDest(t, "video.mp4", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		tk := seedFinalizingTask(t, ctx, repo, tempDir, targetDir, rel, len(payload), tc)
		stageDest := mustDest(t, ".kakera-stage-"+tk.GID.String()+"-1.tmp", pathalg.LocalPathFlavorPOSIX)
		seedCrashFiles(t, fs, tempDir, targetDir, partRel, rel, stageDest, payload, tc)

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(1),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: targetDir,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() {
			if err := sched.Shutdown(ctx); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
		}()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched, clk, tk.GID, tc.wantState)
		verifyFinalizingRecoveryOutcome(t, fs, tempDir, targetDir, partRel, rel, stageDest, payload, got, tc)
	})
}

func seedFinalizingTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	tempDir, targetDir pathalg.LocalDir,
	rel pathalg.LocalRootedDest,
	length int,
	tc finalizingCrashCase,
) *task.Task {
	t.Helper()
	tk := makeFinalizerTask(t, 1001, algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: int64(length), CompletedLength: int64(length), Selected: true,
	})
	tk.FinalizingPhase = tc.phase
	tk.Options.Checksum = tc.checksum
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func seedCrashFiles(
	t *testing.T,
	fs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	partRel, rel, stageDest pathalg.LocalRootedDest,
	payload []byte,
	tc finalizingCrashCase,
) {
	t.Helper()
	if tc.writePart {
		writeDurableFile(t, fs, tempDir, partRel, payload)
	}
	if tc.writeTarget {
		writeDurableFile(t, fs, targetDir, rel, payload)
	}
	if tc.writeStaleStage {
		writeDurableFile(t, fs, targetDir, stageDest, []byte("half-copied-junk"))
	}
}

func verifyFinalizingRecoveryOutcome(
	t *testing.T,
	fs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	partRel, rel, stageDest pathalg.LocalRootedDest,
	payload []byte,
	got *task.Task,
	tc finalizingCrashCase,
) {
	t.Helper()
	if got.FinalizingPhase != task.FinalizingPhaseNone {
		t.Fatalf("FinalizingPhase after recovery = %q, want empty", got.FinalizingPhase)
	}
	if tc.wantState == task.StateCompleted {
		if got.CompletedAt.IsNone() {
			t.Fatal("CompletedAt must be set after recovery completion")
		}
		assertFileExists(t, fs, tempDir, partRel, false)
		assertFileExists(t, fs, targetDir, stageDest, false)
		if actual := readFileMust(t, fs, targetDir, rel); !bytes.Equal(actual, payload) {
			t.Fatalf("final file content mismatch")
		}
		return
	}
	if tc.wantErrCode != 0 && got.ErrorCode != tc.wantErrCode {
		t.Fatalf("ErrorCode = %d, want %d (msg=%q)", got.ErrorCode, tc.wantErrCode, got.ErrorMessage)
	}
}

func TestBootstrap_RecoverInFlightMissingPartAndAutoResumeFlag(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("AutoResumeTrue_MissingPartResetsSegments", testBootstrapMissingPartResetsSegments)
	t.Run("AutoResumeFalse_RecoversToPaused", testBootstrapAutoResumeFalse)
	t.Run("SnowflakeObserveGlobalOptionsAndIdempotentBootstrap", testBootstrapSnowflakeAndGlobalOptions)
}

func testBootstrapMissingPartResetsSegments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		gid := seedActiveTaskInRepo(t, ctx, repo, clk.Now(), 2001, targetDir, "lost-part.bin", 512, 1024)

		var observedSegments interval.Set
		var observedCompleted int64
		simEng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolHTTP,
			Clock:    clk,
			BehaviorHook: func(started *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
				observedSegments = started.Progress.Segments
				observedCompleted = started.Progress.CompletedLength
				return sim.SimSessionBehavior{HoldUntilStopped: true, TotalLength: 1024}
			},
		})

		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(2),
			Engines:               []ports.ProtocolEngine{simEng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		waitTaskState(t, sched, clk, gid, task.StateActive)
		if !observedSegments.IsEmpty() || observedCompleted != 0 {
			t.Fatalf("expected missing .part recovery to reset progress, got segs=%v completed=%d",
				observedSegments.Ranges(), observedCompleted)
		}
	})
}

func testBootstrapAutoResumeFalse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		rel := mustDest(t, "keep.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, make([]byte, 512))
		gid := seedActiveTaskInRepo(t, ctx, repo, clk.Now(), 2002, targetDir, "keep.bin", 512, 1024)

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(3),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(false),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got, err := sched.GetTask(ctx, gid)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != task.StatePaused || got.Progress.CompletedLength != 512 {
			t.Fatalf("unexpected paused recovery task: state=%s completed=%d", got.State, got.Progress.CompletedLength)
		}
		if eng.sessionFor(gid) != nil {
			t.Fatal("AutoResumeOnBootstrap=false must not start session")
		}
	})
}

func testBootstrapSnowflakeAndGlobalOptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(base)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		highID, highGID, btCompletedAt := seedSeedingBTAndGlobals(t, ctx, repo, base, targetDir)

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		httpEng.holdStart = true
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(10),
			Engines:          []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir: targetDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("first Bootstrap: %v", err)
		}
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("second Bootstrap: %v", err)
		}
		if gotLim := sched.GlobalLimiter().Limit(); gotLim != 2<<20 {
			t.Fatalf("GlobalLimiter.Limit() = %d, want %d", gotLim, 2<<20)
		}
		btGot := waitTaskState(t, sched, clk, highGID, task.StateSeeding)
		if comp, ok := btGot.CompletedAt.Get(); !ok || !comp.Equal(btCompletedAt) {
			t.Fatalf("BT CompletedAt not preserved on bootstrap resume: %v", btGot.CompletedAt)
		}
		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/fresh.bin"}})
		if err != nil || added.ID <= highID {
			t.Fatalf("new TaskID after Bootstrap = (%v, %v), want > %d", added, err, highID)
		}
	})
}

func seedActiveTaskInRepo(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	now time.Time,
	id task.TaskID,
	targetDir pathalg.LocalDir,
	name string,
	completed, total int64,
) task.GID {
	t.Helper()
	rel := mustDest(t, name, pathalg.LocalPathFlavorPOSIX)
	segs, _ := interval.New(interval.Range{Start: 0, End: completed})
	gid, _ := task.GIDFromTaskID(id)
	tk := &task.Task{
		ID:         id,
		GID:        gid,
		Protocol:   task.ProtocolHTTP,
		State:      task.StateActive,
		QueueOrder: 1,
		Name:       name,
		URIs:       []string{"https://example.com/" + name},
		TargetDir:  targetDir,
		Files:      []task.TaskFile{{Index: 1, RelPath: rel, Length: total, CompletedLength: completed, Selected: true}},
		Progress:   task.TaskProgress{TotalLength: total, CompletedLength: completed, Segments: segs},
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	return gid
}

func seedSeedingBTAndGlobals(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	base time.Time,
	targetDir pathalg.LocalDir,
) (task.TaskID, task.GID, time.Time) {
	t.Helper()
	highGen := task.NewTaskIDGenerator()
	highID, err := highGen.Next(base.Add(2*time.Hour), sim.NewSeededRand(9))
	if err != nil {
		t.Fatal(err)
	}
	highGID, _ := task.GIDFromTaskID(highID)
	btCompletedAt := base.Add(-10 * time.Minute)
	btTask := &task.Task{
		ID:          highID,
		GID:         highGID,
		Protocol:    task.ProtocolBitTorrent,
		State:       task.StateSeeding,
		QueueOrder:  7,
		Name:        "distro.iso",
		URIs:        []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
		TargetDir:   targetDir,
		CreatedAt:   base.Add(-time.Hour),
		UpdatedAt:   btCompletedAt,
		CompletedAt: algebraic.Some(btCompletedAt),
	}
	if err := repo.CreateTask(ctx, btTask); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveGlobalOptions(ctx, option.GlobalOptionLayer{
		MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 2<<20)),
		MaxConcurrentDownloads:  algebraic.Some(3),
	}, base); err != nil {
		t.Fatal(err)
	}
	return highID, highGID, btCompletedAt
}

var errSimulatedPowerLoss = errors.New("simulated power loss")

func newRecoveryScheduler(
	t *testing.T,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	targetDir pathalg.LocalDir,
	eng ports.ProtocolEngine,
) *scheduler.Scheduler {
	t.Helper()
	sched, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(77),
		Engines:          []ports.ProtocolEngine{eng},
		DefaultTargetDir: targetDir,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	return sched
}

func TestBootstrap_Bug1_AutoRenameCrashBetweenCommittedAndCompleted(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("CrossVolume", func(t *testing.T) {
		runBug1CrashBetweenCommittedAndCompleted(t, true)
	})
	t.Run("SameVolume", func(t *testing.T) {
		runBug1CrashBetweenCommittedAndCompleted(t, false)
	})
}

func runBug1CrashBetweenCommittedAndCompleted(t *testing.T, crossVolume bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		if crossVolume {
			fs.SetVolume(tempDir, "ssd")
			fs.SetVolume(targetDir, "hdd")
		}
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		preExisting := []byte("pre-existing-fin-7-bytes-must-survive")
		downloaded := []byte("downloaded-fin-7-payload-bytes-seed-7")
		origRel := mustDest(t, "fin-7.bin", pathalg.LocalPathFlavorPOSIX)
		origPart, _ := origRel.WithSuffix(".part")
		wantRel := mustDest(t, "fin-7 (1).bin", pathalg.LocalPathFlavorPOSIX)
		wantPart, _ := wantRel.WithSuffix(".part")

		writeDurableFile(t, fs, targetDir, origRel, preExisting)
		writeDurableFile(t, fs, tempDir, origPart, downloaded)

		tk := makeFinalizerTask(t, 7001, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(downloaded)), CompletedLength: int64(len(downloaded)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		tk.Options.AutoFileRenaming = algebraic.Some(true)
		tk.Options.AllowOverwrite = algebraic.Some(false)
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}

		runCrashBetweenCommittedAndCompletedRound(t, ctx, repo, fs, clk, targetDir)

		sched2 := newRecoveryScheduler(t, repo, fs, clk, targetDir, newControlledEngine(task.ProtocolHTTP, fs, clk))
		defer func() { _ = sched2.Shutdown(ctx) }()
		if err := sched2.Bootstrap(ctx); err != nil {
			t.Fatalf("sched2.Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched2, clk, tk.GID, task.StateCompleted)
		verifyBug1Outcome(t, fs, tempDir, targetDir, origRel, origPart, wantRel, wantPart, preExisting, downloaded, got)
	})
}

func runCrashBetweenCommittedAndCompletedRound(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	targetDir pathalg.LocalDir,
) {
	t.Helper()
	committedSeen := false
	var crashSnap *sim.RepoSnapshot
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateFinalizingPhase {
			committedSeen = true
			return nil
		}
		if committedSeen && op == sim.RepoOpUpdateTask {
			if crashSnap == nil {
				crashSnap = repo.CrashSnapshot()
			}
			return errSimulatedPowerLoss
		}
		return nil
	})
	sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, newControlledEngine(task.ProtocolHTTP, fs, clk))
	if err := sched.Bootstrap(ctx); err != nil {
		t.Fatalf("sched1.Bootstrap: %v", err)
	}
	synctest.Wait()
	if err := sched.Shutdown(ctx); err != nil {
		t.Fatalf("sched1.Shutdown: %v", err)
	}
	if crashSnap == nil {
		t.Fatal("expected crash hook to fire between Committed and Completed")
	}
	repo.SetFaultHook(nil)
	repo.RestoreFromCrash(crashSnap)
	fs.CrashAndReopen()
}

func verifyBug1Outcome(
	t *testing.T,
	fs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	origRel, origPart, wantRel, wantPart pathalg.LocalRootedDest,
	preExisting, downloaded []byte,
	got *task.Task,
) {
	t.Helper()
	if got.FinalizingPhase != task.FinalizingPhaseNone {
		t.Fatalf("FinalizingPhase = %q, want none", got.FinalizingPhase)
	}
	if len(got.Files) != 1 || !got.Files[0].RelPath.Equal(wantRel) {
		t.Fatalf("recovered Files = %+v, want %s", got.Files, wantRel)
	}
	if actual := readFileMust(t, fs, targetDir, wantRel); !bytes.Equal(actual, downloaded) {
		t.Fatalf("recovered file bytes mismatch: got %q, want %q", actual, downloaded)
	}
	if actual := readFileMust(t, fs, targetDir, origRel); !bytes.Equal(actual, preExisting) {
		t.Fatalf("pre-existing file corrupted: got %q, want %q", actual, preExisting)
	}
	assertFileExists(t, fs, tempDir, origPart, false)
	assertFileExists(t, fs, tempDir, wantPart, false)
}

func TestBootstrap_Bug1_Step0CrashAfterPartRenameBeforeRepoUpdate(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")

		preExisting := []byte("pre-existing-target-content")
		downloaded := []byte("downloaded-renamed-part-content")
		origRel := mustDest(t, "fin-7.bin", pathalg.LocalPathFlavorPOSIX)
		wantRel := mustDest(t, "fin-7 (1).bin", pathalg.LocalPathFlavorPOSIX)
		wantPart, _ := wantRel.WithSuffix(".part")

		writeDurableFile(t, fs, targetDir, origRel, preExisting)
		writeDurableFile(t, fs, tempDir, wantPart, downloaded)

		tk := makeFinalizerTask(t, 7002, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(downloaded)), CompletedLength: int64(len(downloaded)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		tk.Options.AutoFileRenaming = algebraic.Some(true)
		tk.Options.AllowOverwrite = algebraic.Some(false)
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}

		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, newControlledEngine(task.ProtocolHTTP, fs, clk))
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched, clk, tk.GID, task.StateCompleted)
		if len(got.Files) != 1 || !got.Files[0].RelPath.Equal(wantRel) {
			t.Fatalf("recovered Files = %+v, want %s", got.Files, wantRel)
		}
		if actual := readFileMust(t, fs, targetDir, wantRel); !bytes.Equal(actual, downloaded) {
			t.Fatalf("recovered file bytes mismatch")
		}
		if actual := readFileMust(t, fs, targetDir, origRel); !bytes.Equal(actual, preExisting) {
			t.Fatalf("pre-existing file corrupted")
		}
		assertFileExists(t, fs, tempDir, wantPart, false)
	})
}

type bug2CrashSpec struct {
	name             string
	fileName         string
	autoFileRenaming bool
	preExisting      bool
	crashRounds      int
	wantRel          string
	forbidDupRel     string
}

func TestBootstrap_Bug2_CrossVolumeCrashAfterRenameBeforeCommitted(t *testing.T) {
	defer goleak.VerifyNone(t)
	specs := []bug2CrashSpec{
		{
			name:             "NoOverwriteNoAutoRename",
			fileName:         "fin-6.bin",
			autoFileRenaming: false,
			preExisting:      false,
			crashRounds:      1,
			wantRel:          "fin-6.bin",
			forbidDupRel:     "fin-6 (1).bin",
		},
		{
			name:             "AutoRename_NoDuplicate",
			fileName:         "fin-86.bin",
			autoFileRenaming: true,
			preExisting:      false,
			crashRounds:      1,
			wantRel:          "fin-86.bin",
			forbidDupRel:     "fin-86 (1).bin",
		},
		{
			name:             "AutoRename_WithPreExisting_DoubleCrash",
			fileName:         "fin-183.bin",
			autoFileRenaming: true,
			preExisting:      true,
			crashRounds:      2,
			wantRel:          "fin-183 (1).bin",
			forbidDupRel:     "fin-183 (2).bin",
		},
	}

	for i, spec := range specs {
		t.Run(spec.name, func(t *testing.T) {
			runBug2CrossVolumeCrashCase(t, task.TaskID(8001+i), spec)
		})
	}
}

func runBug2CrossVolumeCrashCase(t *testing.T, id task.TaskID, spec bug2CrashSpec) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		preExistingBytes := []byte("pre-existing-keep-intact")
		downloadedBytes := []byte("cross-volume-downloaded-bytes-for-" + spec.fileName)
		origRel := mustDest(t, spec.fileName, pathalg.LocalPathFlavorPOSIX)
		origPart, _ := origRel.WithSuffix(".part")
		wantRel := mustDest(t, spec.wantRel, pathalg.LocalPathFlavorPOSIX)
		wantPart, _ := wantRel.WithSuffix(".part")
		if spec.preExisting {
			wantPart = mustDest(t, ".kakera-part-"+tkGIDForID(t, id).String()+"-1.part", pathalg.LocalPathFlavorPOSIX)
		}
		forbidDup := mustDest(t, spec.forbidDupRel, pathalg.LocalPathFlavorPOSIX)

		if spec.preExisting {
			writeDurableFile(t, fs, targetDir, origRel, preExistingBytes)
		}
		writeDurableFile(t, fs, tempDir, origPart, downloadedBytes)

		tk := makeFinalizerTask(t, id, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(downloadedBytes)), CompletedLength: int64(len(downloadedBytes)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		tk.Options.AutoFileRenaming = algebraic.Some(spec.autoFileRenaming)
		tk.Options.AllowOverwrite = algebraic.Some(false)
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}

		for round := 0; round < spec.crashRounds; round++ {
			runCrashBeforeCommittedRound(t, ctx, repo, fs, clk, targetDir)
			assertFileExists(t, fs, tempDir, wantPart, true)
			assertFileExists(t, fs, targetDir, wantRel, true)
		}

		schedFinal := newRecoveryScheduler(t, repo, fs, clk, targetDir, newControlledEngine(task.ProtocolHTTP, fs, clk))
		defer func() { _ = schedFinal.Shutdown(ctx) }()
		if err := schedFinal.Bootstrap(ctx); err != nil {
			t.Fatalf("final Bootstrap: %v", err)
		}
		got := waitTaskState(t, schedFinal, clk, tk.GID, task.StateCompleted)
		if got.FinalizingPhase != task.FinalizingPhaseNone {
			t.Fatalf("FinalizingPhase = %q, want none", got.FinalizingPhase)
		}
		if len(got.Files) != 1 || !got.Files[0].RelPath.Equal(wantRel) {
			t.Fatalf("recovered Files = %+v, want %s", got.Files, wantRel)
		}
		if actual := readFileMust(t, fs, targetDir, wantRel); !bytes.Equal(actual, downloadedBytes) {
			t.Fatalf("final file bytes mismatch")
		}
		if spec.preExisting {
			if actual := readFileMust(t, fs, targetDir, origRel); !bytes.Equal(actual, preExistingBytes) {
				t.Fatalf("pre-existing file corrupted")
			}
		}
		assertFileExists(t, fs, targetDir, forbidDup, false)
		assertFileExists(t, fs, tempDir, wantPart, false)
		stageDest := mustDest(t, ".kakera-stage-"+tk.GID.String()+"-1.tmp", pathalg.LocalPathFlavorPOSIX)
		assertFileExists(t, fs, targetDir, stageDest, false)
	})
}

func runCrashBeforeCommittedRound(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	targetDir pathalg.LocalDir,
) {
	t.Helper()
	crashed := false
	var crashSnap *sim.RepoSnapshot
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if crashed {
			return errSimulatedPowerLoss
		}
		if op == sim.RepoOpUpdateFinalizingPhase {
			crashed = true
			crashSnap = repo.CrashSnapshot()
			return errSimulatedPowerLoss
		}
		return nil
	})
	sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, newControlledEngine(task.ProtocolHTTP, fs, clk))
	if err := sched.Bootstrap(ctx); err != nil {
		t.Fatalf("crash-round Bootstrap: %v", err)
	}
	synctest.Wait()
	if err := sched.Shutdown(ctx); err != nil {
		t.Fatalf("crash-round Shutdown: %v", err)
	}
	if crashSnap == nil {
		t.Fatal("expected crash hook to fire on UpdateFinalizingPhase(Committed)")
	}
	repo.SetFaultHook(nil)
	repo.RestoreFromCrash(crashSnap)
	fs.CrashAndReopen()
}

func TestBootstrap_OfflineImportZeroSideEffects(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)

		finRel := mustDest(t, "in-flight.bin", pathalg.LocalPathFlavorPOSIX)
		finPart, _ := finRel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, finPart, []byte("untouched-finalizing-part"))

		finTask := seedOfflinePreExistingTask(t, ctx, repo, 9101, task.ProtocolHTTP, task.StateFinalizing, targetDir,
			[]string{"https://example.com/fin.bin"}, finRel)
		actTask := seedOfflinePreExistingTask(t, ctx, repo, 9102, task.ProtocolHTTP, task.StateActive, targetDir,
			[]string{"https://example.com/act.bin"}, mustDest(t, "act.bin", pathalg.LocalPathFlavorPOSIX))
		pendTask := seedOfflinePreExistingTask(t, ctx, repo, 9103, task.ProtocolBitTorrent, task.StatePending, targetDir,
			[]string{"magnet:?xt=urn:btih:1111111111111111111111111111111111111111"}, mustDest(t, "pend.bin", pathalg.LocalPathFlavorPOSIX))

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(91),
			DefaultTargetDir: targetDir,
			OfflineImport:    true,
		})
		if err != nil {
			t.Fatalf("scheduler.New(OfflineImport): %v", err)
		}
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap(OfflineImport): %v", err)
		}

		if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/act.bin"}}); !errors.Is(err, scheduler.ErrDuplicateTask) {
			t.Fatalf("duplicate AddURI err = %v, want ErrDuplicateTask", err)
		}
		if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"gopher://example.com/bad.bin"}}); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
			t.Fatalf("gopher AddURI err = %v, want ErrUnsupportedProtocol", err)
		}

		addedHTTP, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/new.bin"}})
		if err != nil {
			t.Fatalf("AddURI(http): %v", err)
		}
		addedPaused, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/paused.bin"}})
		if err != nil {
			t.Fatalf("AddURI(paused): %v", err)
		}
		if err := sched.Pause(ctx, addedPaused.GID, false); err != nil {
			t.Fatalf("Pause(imported): %v", err)
		}
		addedMagnet, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:2222222222222222222222222222222222222222"},
		})
		if err != nil {
			t.Fatalf("AddURI(magnet): %v", err)
		}

		synctest.Wait()
		if err := sched.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown(OfflineImport): %v", err)
		}

		assertOfflineTasksUnmodified(t, ctx, repo, fs, targetDir, finPart, finRel, finTask, actTask, pendTask)
		assertRepoTaskState(t, ctx, repo, addedHTTP.ID, task.ProtocolHTTP, task.StatePending)
		assertRepoTaskState(t, ctx, repo, addedPaused.ID, task.ProtocolHTTP, task.StatePaused)
		assertRepoTaskState(t, ctx, repo, addedMagnet.ID, task.ProtocolBitTorrent, task.StatePending)
	})
}

func seedOfflinePreExistingTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	rawID task.TaskID,
	proto task.Protocol,
	state task.TaskStateKind,
	targetDir pathalg.LocalDir,
	uris []string,
	rel pathalg.LocalRootedDest,
) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(rawID)
	if err != nil {
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	tk := &task.Task{
		ID:              rawID,
		GID:             gid,
		Protocol:        proto,
		State:           state,
		FinalizingPhase: task.FinalizingPhaseNone,
		QueueOrder:      int64(rawID),
		Name:            rel.Base(),
		URIs:            uris,
		TargetDir:       targetDir,
		Files: []task.TaskFile{{
			Index:    1,
			RelPath:  rel,
			Length:   1024,
			Selected: true,
		}},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask(%d): %v", rawID, err)
	}
	return tk
}

func assertOfflineTasksUnmodified(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	targetDir pathalg.LocalDir,
	finPart, finRel pathalg.LocalRootedDest,
	finTask, actTask, pendTask *task.Task,
) {
	t.Helper()
	for _, orig := range []*task.Task{finTask, actTask, pendTask} {
		got, err := repo.GetTask(ctx, orig.ID)
		if err != nil {
			t.Fatalf("GetTask(%d): %v", orig.ID, err)
		}
		if got.State != orig.State || !got.UpdatedAt.Equal(orig.UpdatedAt) || got.FinalizingPhase != orig.FinalizingPhase {
			t.Fatalf("pre-existing task %d mutated during OfflineImport: got (state=%s updated=%v phase=%q), want (%s %v %q)",
				orig.ID, got.State, got.UpdatedAt, got.FinalizingPhase, orig.State, orig.UpdatedAt, orig.FinalizingPhase)
		}
	}
	assertFileExists(t, fs, targetDir, finPart, true)
	assertFileExists(t, fs, targetDir, finRel, false)
}

func assertRepoTaskState(t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, id task.TaskID, wantProto task.Protocol, wantState task.TaskStateKind) {
	t.Helper()
	got, err := repo.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("GetTask(%d): %v", id, err)
	}
	if got.Protocol != wantProto || got.State != wantState {
		t.Fatalf("task %d = (proto=%s state=%s), want (%s %s)", id, got.Protocol, got.State, wantProto, wantState)
	}
}

func TestBootstrap_InterruptedFinalizedRecheck(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		hooks, err := sim.NewSimHookDispatcher(clk)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = hooks.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		doneTime := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)

		finRel := mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX)
		finData := bytes.Repeat([]byte("z"), 128)
		writeDurableFile(t, fs, targetDir, finRel, finData)
		finTask := seedOfflinePreExistingTask(t, ctx, repo, 9201, task.ProtocolHTTP, task.StateVerifying, targetDir,
			[]string{"https://example.com/done.bin"}, finRel)
		finTask.Files[0].Length = 128
		finTask.Files[0].CompletedLength = 128
		finTask.Progress.TotalLength = 128
		finTask.Progress.CompletedLength = 128
		finTask.CompletedAt = algebraic.Some(doneTime)
		if err := repo.UpdateTask(ctx, finTask); err != nil {
			t.Fatal(err)
		}

		missRel := mustDest(t, "miss.bin", pathalg.LocalPathFlavorPOSIX)
		missTask := seedOfflinePreExistingTask(t, ctx, repo, 9202, task.ProtocolHTTP, task.StateVerifying, targetDir,
			[]string{"https://example.com/miss.bin"}, missRel)
		missTask.Files[0].CompletedLength = 64
		missTask.Progress.TotalLength = 1024
		missTask.Progress.CompletedLength = 64
		if err := repo.UpdateTask(ctx, missTask); err != nil {
			t.Fatal(err)
		}
		partRel := mustDest(t, "haspart.bin", pathalg.LocalPathFlavorPOSIX)
		partDest, _ := partRel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partDest, []byte("part"))
		partTask := seedOfflinePreExistingTask(t, ctx, repo, 9203, task.ProtocolHTTP, task.StateVerifying, targetDir,
			[]string{"https://example.com/haspart.bin"}, partRel)
		partTask.Files[0].CompletedLength = 64
		partTask.Progress.TotalLength = 1024
		partTask.Progress.CompletedLength = 64
		if err := repo.UpdateTask(ctx, partTask); err != nil {
			t.Fatal(err)
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(92),
			Engines: []ports.ProtocolEngine{newControlledEngine(task.ProtocolHTTP, fs, clk)},
			Hooks:   hooks, DefaultTargetDir: targetDir,
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		assertBootstrapRecheckResults(t, ctx, sched, clk, fs, hooks, targetDir, finTask.GID, missTask.GID, partTask.GID, doneTime)
	})
}

func assertBootstrapRecheckResults(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	hooks *sim.SimHookDispatcher,
	targetDir pathalg.LocalDir,
	finGID, missGID, partGID task.GID,
	doneTime time.Time,
) {
	t.Helper()
	gotFin := waitTaskState(t, sched, clk, finGID, task.StateCompleted)
	if !gotFin.CompletedAt.IsSome() || !gotFin.CompletedAt.OrElse(time.Time{}).Equal(doneTime) {
		t.Fatalf("CompletedAt = %v, want %v", gotFin.CompletedAt, doneTime)
	}
	if gotFin.Files[0].CompletedLength != 128 || gotFin.Progress.CompletedLength != 128 {
		t.Fatalf("progress lost on restore: file=%d prog=%d", gotFin.Files[0].CompletedLength, gotFin.Progress.CompletedLength)
	}
	assertFileExists(t, fs, targetDir, mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX), true)
	gotMiss := waitTaskState(t, sched, clk, missGID, task.StatePaused)
	if gotMiss.Progress.CompletedLength != 0 || gotMiss.Files[0].CompletedLength != 0 {
		t.Fatalf("missing .part verifying task should reset progress, got %+v", gotMiss.Progress)
	}
	gotPart := waitTaskState(t, sched, clk, partGID, task.StatePaused)
	if gotPart.Progress.CompletedLength != 64 || gotPart.Files[0].CompletedLength != 64 {
		t.Fatalf("present .part verifying task should keep progress, got %+v", gotPart.Progress)
	}
	if err := hooks.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ev := range hooks.DeliveredEvents() {
		if ev.GID == finGID && ev.Hook == fsm.HookComplete {
			t.Fatalf("unexpected HookComplete during bootstrap restore for %s", finGID)
		}
	}
}

func TestBootstrap_InterruptedBTRecheckAfterRepairStagingPreservesPartAndClearsCompletedAt(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		workDir := mustDir(t, "/work", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		_ = fs.EnsureRoot(workDir, 0o755)
		doneTime := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

		rel := mustDest(t, "staged.bin", pathalg.LocalPathFlavorPOSIX)
		partDest, _ := rel.WithSuffix(".part")
		partPayload := bytes.Repeat([]byte("A"), 64)
		writeDurableFile(t, fs, workDir, partDest, partPayload)

		tk := seedOfflinePreExistingTask(t, ctx, repo, 9210, task.ProtocolBitTorrent, task.StateVerifying, targetDir,
			[]string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}, rel)
		tk.TempDir = algebraic.Some(workDir)
		tk.Files[0].Length = 64
		tk.Files[0].CompletedLength = 64
		tk.Progress.TotalLength = 64
		tk.Progress.CompletedLength = 64
		tk.Progress.PieceLength = 16
		tk.Progress.NumPieces = 4
		tk.Progress.Bitfield = []byte{0b11110000}
		segs, err := interval.Empty().Add(0, 64)
		if err != nil {
			t.Fatal(err)
		}
		tk.Progress.Segments = segs
		tk.CompletedAt = algebraic.Some(doneTime)
		if err := repo.UpdateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(93),
			Engines:               []ports.ProtocolEngine{newControlledEngine(task.ProtocolBitTorrent, fs, clk)},
			DefaultTargetDir:      targetDir,
			DefaultTempDir:        algebraic.Some(workDir),
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got := waitTaskState(t, sched, clk, tk.GID, task.StatePaused)
		if got.CompletedAt.IsSome() {
			t.Fatalf("expected CompletedAt cleared after staged repair crash recovery, got %v", got.CompletedAt)
		}
		if got.Progress.CompletedLength != 0 || got.Files[0].CompletedLength != 0 ||
			len(got.Progress.Bitfield) != 0 || got.Progress.NumPieces != 0 ||
			got.Progress.PieceLength != 0 || !got.Progress.Segments.IsEmpty() {
			t.Fatalf("expected stale 100%% progress reset after staged repair recovery, got progress=%+v fileDone=%d",
				got.Progress, got.Files[0].CompletedLength)
		}
		assertFileExists(t, fs, workDir, partDest, true)
		if data := readFileMust(t, fs, workDir, partDest); !bytes.Equal(data, partPayload) {
			t.Fatalf("staged .part content lost: got %q, want %q", data, partPayload)
		}
	})
}

func TestBootstrap_MultiFilePartialBTRecheckStagingFinishesStagingAndResetsProgress(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("SameVolume_FinishesRemainingReplacesStalePartAndRespectsProtected", func(t *testing.T) {
		testBootstrapMultiFilePartialBTRecheck(t, false)
	})
	t.Run("CrossVolume_FinishesRemainingAndReplacesStalePartFromTarget", func(t *testing.T) {
		testBootstrapMultiFilePartialBTRecheck(t, true)
	})
}

type multiFilePartialBTFixture struct {
	targetDir, workDir         pathalg.LocalDir
	f1Rel, f2Rel, f3Rel        pathalg.LocalRootedDest
	f4Rel, f5Rel               pathalg.LocalRootedDest
	f1Part, f2Part, f3Part     pathalg.LocalRootedDest
	f4Part, f5Part             pathalg.LocalRootedDest
	p1, p2, p3, p4, p5, p4Keep []byte
	tk                         *task.Task
}

func seedMultiFilePartialBTRecheckFixture(
	t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, fs *sim.SimScopedFS, crossVol bool,
) multiFilePartialBTFixture {
	t.Helper()
	fx := multiFilePartialBTFixture{
		targetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		workDir:   mustDir(t, "/work", pathalg.LocalPathFlavorPOSIX),
		f1Rel:     mustDest(t, "album/f1.bin", pathalg.LocalPathFlavorPOSIX),
		f2Rel:     mustDest(t, "album/f2.bin", pathalg.LocalPathFlavorPOSIX),
		f3Rel:     mustDest(t, "album/unselected.bin", pathalg.LocalPathFlavorPOSIX),
		f4Rel:     mustDest(t, "album/f4.bin", pathalg.LocalPathFlavorPOSIX),
		f5Rel:     mustDest(t, "album/f5.bin", pathalg.LocalPathFlavorPOSIX),
		p1:        bytes.Repeat([]byte("1"), 32),
		p2:        bytes.Repeat([]byte("2"), 32),
		p3:        bytes.Repeat([]byte("3"), 32),
		p4:        bytes.Repeat([]byte("4"), 32),
		p5:        bytes.Repeat([]byte("5"), 32),
		p4Keep:    bytes.Repeat([]byte("O"), 32),
	}
	fx.f1Part, _ = fx.f1Rel.WithSuffix(".part")
	fx.f2Part, _ = fx.f2Rel.WithSuffix(".part")
	fx.f3Part, _ = fx.f3Rel.WithSuffix(".part")
	fx.f4Part, _ = fx.f4Rel.WithSuffix(".part")
	fx.f5Part, _ = fx.f5Rel.WithSuffix(".part")
	_ = fs.EnsureRoot(fx.targetDir, 0o755)
	_ = fs.EnsureRoot(fx.workDir, 0o755)
	if crossVol {
		fs.SetVolume(fx.targetDir, "vol-target")
		fs.SetVolume(fx.workDir, "vol-work")
	}

	doneTime := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	tk := seedOfflinePreExistingTask(t, ctx, repo, 9220, task.ProtocolBitTorrent, task.StateVerifying, fx.targetDir,
		[]string{"magnet:?xt=urn:btih:1111111111111111111111111111111111111111"}, fx.f1Rel)
	tk.TempDir = algebraic.Some(fx.workDir)
	tk.Files = []task.TaskFile{
		{Index: 1, RelPath: fx.f1Rel, Length: 32, CompletedLength: 32, Selected: true},
		{Index: 2, RelPath: fx.f2Rel, Length: 32, CompletedLength: 32, Selected: true},
		{Index: 3, RelPath: fx.f3Rel, Length: 32, CompletedLength: 0, Selected: false},
		{Index: 4, RelPath: fx.f4Rel, Length: 32, CompletedLength: 32, Selected: true},
		{Index: 5, RelPath: fx.f5Rel, Length: 32, CompletedLength: 32, Selected: true},
	}
	tk.Progress.TotalLength = 128
	tk.Progress.CompletedLength = 128
	tk.Progress.PieceLength = 32
	tk.Progress.NumPieces = 4
	tk.Progress.Bitfield = []byte{0b11110000}
	segs, err := interval.Empty().Add(0, 128)
	if err != nil {
		t.Fatal(err)
	}
	tk.Progress.Segments = segs
	tk.CompletedAt = algebraic.Some(doneTime)
	if err := repo.UpdateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	writeDurableFile(t, fs, fx.workDir, fx.f1Part, fx.p1)
	writeDurableFile(t, fs, fx.targetDir, fx.f2Rel, fx.p2)
	f2Step0, err := fx.f2Rel.WithBase(".kakera-part-" + tk.GID.String() + "-2.part")
	if err != nil {
		t.Fatal(err)
	}
	writeDurableFile(t, fs, fx.workDir, f2Step0, []byte("STALE-STEP0"))
	writeDurableFile(t, fs, fx.targetDir, fx.f3Rel, fx.p3)
	writeDurableFile(t, fs, fx.targetDir, fx.f4Rel, fx.p4)
	writeDurableFile(t, fs, fx.targetDir, fx.f5Rel, fx.p5)
	writeDurableFile(t, fs, fx.workDir, fx.f5Part, []byte("STALE-TRUNCATED"))
	if crossVol {
		writeDurableFile(t, fs, fx.workDir, fx.f4Part, []byte("STALE-XVOL"))
	} else {
		writeDurableFile(t, fs, fx.workDir, fx.f4Part, fx.p4Keep)
		other := seedOfflinePreExistingTask(t, ctx, repo, 9221, task.ProtocolHTTP, task.StatePaused, fx.targetDir,
			[]string{"https://example.com/f4.bin"}, fx.f4Rel)
		other.TempDir = algebraic.Some(fx.workDir)
		other.Files[0].Length = 32
		other.Progress.TotalLength = 32
		if err := repo.UpdateTask(ctx, other); err != nil {
			t.Fatal(err)
		}
	}
	fx.tk = tk
	return fx
}

func assertMultiFilePartialBTRecheckResult(t *testing.T, fs *sim.SimScopedFS, fx multiFilePartialBTFixture, got *task.Task, crossVol bool) {
	t.Helper()
	if got.CompletedAt.IsSome() {
		t.Fatalf("expected CompletedAt=None, got %v", got.CompletedAt)
	}
	if got.Progress.CompletedLength != 0 || len(got.Progress.Bitfield) != 0 ||
		got.Progress.NumPieces != 0 || got.Progress.PieceLength != 0 || !got.Progress.Segments.IsEmpty() {
		t.Fatalf("expected stale progress reset, got %+v", got.Progress)
	}
	for i, f := range got.Files {
		if f.CompletedLength != 0 {
			t.Fatalf("file[%d].CompletedLength = %d, want 0", i, f.CompletedLength)
		}
	}
	assertFileExists(t, fs, fx.targetDir, fx.f1Rel, false)
	if got1 := readFileMust(t, fs, fx.workDir, fx.f1Part); !bytes.Equal(got1, fx.p1) {
		t.Fatalf("f1.part mismatch: got %q, want %q", got1, fx.p1)
	}
	assertFileExists(t, fs, fx.targetDir, fx.f2Rel, false)
	if got2 := readFileMust(t, fs, fx.workDir, fx.f2Part); !bytes.Equal(got2, fx.p2) {
		t.Fatalf("f2.part mismatch: got %q, want %q", got2, fx.p2)
	}
	assertFileExists(t, fs, fx.targetDir, fx.f3Rel, true)
	assertFileExists(t, fs, fx.workDir, fx.f3Part, false)
	assertFileExists(t, fs, fx.targetDir, fx.f5Rel, false)
	if got5 := readFileMust(t, fs, fx.workDir, fx.f5Part); !bytes.Equal(got5, fx.p5) {
		t.Fatalf("stale f5.part was not replaced from authoritative TargetDir/f5: got %q, want %q", got5, fx.p5)
	}
	if crossVol {
		assertFileExists(t, fs, fx.targetDir, fx.f4Rel, false)
		if got4 := readFileMust(t, fs, fx.workDir, fx.f4Part); !bytes.Equal(got4, fx.p4) {
			t.Fatalf("stale cross-volume f4.part was not replaced from authoritative TargetDir/f4: got %q, want %q", got4, fx.p4)
		}
		return
	}
	assertFileExists(t, fs, fx.targetDir, fx.f4Rel, true)
	if got4 := readFileMust(t, fs, fx.workDir, fx.f4Part); !bytes.Equal(got4, fx.p4Keep) {
		t.Fatalf("protected f4.part was clobbered: got %q, want %q", got4, fx.p4Keep)
	}
}

func testBootstrapMultiFilePartialBTRecheck(t *testing.T, crossVol bool) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		fx := seedMultiFilePartialBTRecheckFixture(t, ctx, repo, fs, crossVol)
		faultRepo := &oneShotUpdateFailRepo{TaskRepo: repo, targetID: fx.tk.ID, targetState: task.StatePaused}
		faultRepo.armed.Store(true)

		sched, err := scheduler.New(scheduler.Config{
			Repo: faultRepo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(94),
			Engines:               []ports.ProtocolEngine{newControlledEngine(task.ProtocolBitTorrent, fs, clk)},
			DefaultTargetDir:      fx.targetDir,
			DefaultTempDir:        algebraic.Some(fx.workDir),
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("expected first Bootstrap to fail on injected transient DB error")
		}
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("retry Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched, clk, fx.tk.GID, task.StatePaused)
		assertMultiFilePartialBTRecheckResult(t, fs, fx, got, crossVol)
	})
}

func TestBootstrap_RemovedBTTaskStagedRepairPartProtection(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetA := mustDir(t, "/dl-a", pathalg.LocalPathFlavorPOSIX)
		targetOther := mustDir(t, "/dl-other", pathalg.LocalPathFlavorPOSIX)
		workDir := mustDir(t, "/work", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetA, 0o755)
		_ = fs.EnsureRoot(targetOther, 0o755)
		_ = fs.EnsureRoot(workDir, 0o755)
		doneTime := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

		stagedRel := mustDest(t, "staged-removed.bin", pathalg.LocalPathFlavorPOSIX)
		stagedPart, _ := stagedRel.WithSuffix(".part")
		stagedData := bytes.Repeat([]byte("S"), 64)
		writeDurableFile(t, fs, workDir, stagedPart, stagedData)

		tStaged := seedOfflinePreExistingTask(t, ctx, repo, 9230, task.ProtocolBitTorrent, task.StateRemoved, targetA,
			[]string{"magnet:?xt=urn:btih:2222222222222222222222222222222222222222"}, stagedRel)
		tStaged.TempDir = algebraic.Some(workDir)
		tStaged.CompletedAt = algebraic.Some(doneTime)
		if err := repo.UpdateTask(ctx, tStaged); err != nil {
			t.Fatal(err)
		}

		writeDurableFile(t, fs, targetOther, stagedRel, bytes.Repeat([]byte("C"), 64))
		tSibling := seedOfflinePreExistingTask(t, ctx, repo, 9231, task.ProtocolBitTorrent, task.StateCompleted, targetOther,
			[]string{"magnet:?xt=urn:btih:3333333333333333333333333333333333333333"}, stagedRel)
		tSibling.TempDir = algebraic.Some(workDir)
		tSibling.CompletedAt = algebraic.Some(doneTime)
		if err := repo.UpdateTask(ctx, tSibling); err != nil {
			t.Fatal(err)
		}

		normRel := mustDest(t, "normal-removed.bin", pathalg.LocalPathFlavorPOSIX)
		normPart, _ := normRel.WithSuffix(".part")
		writeDurableFile(t, fs, targetA, normRel, bytes.Repeat([]byte("N"), 64))
		writeDurableFile(t, fs, workDir, normPart, bytes.Repeat([]byte("L"), 64))
		tNorm := seedOfflinePreExistingTask(t, ctx, repo, 9232, task.ProtocolBitTorrent, task.StateRemoved, targetA,
			[]string{"magnet:?xt=urn:btih:4444444444444444444444444444444444444444"}, normRel)
		tNorm.TempDir = algebraic.Some(workDir)
		tNorm.CompletedAt = algebraic.Some(doneTime)
		if err := repo.UpdateTask(ctx, tNorm); err != nil {
			t.Fatal(err)
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(95),
			Engines:               []ports.ProtocolEngine{newControlledEngine(task.ProtocolBitTorrent, fs, clk)},
			DefaultTargetDir:      targetA,
			DefaultTempDir:        algebraic.Some(workDir),
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		assertFileExists(t, fs, workDir, stagedPart, true)
		if got := readFileMust(t, fs, workDir, stagedPart); !bytes.Equal(got, stagedData) {
			t.Fatalf("staged removed .part content lost: got %q, want %q", got, stagedData)
		}
		assertFileExists(t, fs, workDir, normPart, false)
		assertFileExists(t, fs, targetA, normRel, true)
	})
}

func TestBootstrap_StagedBTRepairPausedAndPendingCrashRecovery(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PausedAndPendingSeparateAndSharedTempDir", testBootstrapStagedBTRepairPausedAndPending)
	t.Run("SameDirTempEqualsTarget", testBootstrapStagedBTRepairSameDir)
	t.Run("TransientDBErrorFailsClosedWithoutDeletingPart", testBootstrapStagedBTRepairTransientDBFailClosed)
	t.Run("TwoStagedTasksSharedWorkDirOrderIndependentProtection", testBootstrapStagedBTRepairCrossTaskOrderIndependent)
}

func seedCrashStagedBTTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	id task.TaskID,
	state task.TaskStateKind,
	targetDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
	fileName string,
	doneTime time.Time,
) *task.Task {
	t.Helper()
	rel := mustDest(t, fileName, pathalg.LocalPathFlavorPOSIX)
	tk := seedOfflinePreExistingTask(t, ctx, repo, id, task.ProtocolBitTorrent, state, targetDir,
		[]string{fmt.Sprintf("magnet:?xt=urn:btih:%040x", uint64(id))}, rel)
	tk.TempDir = tempDir
	tk.Files[0].Length = 64
	tk.Files[0].CompletedLength = 64
	tk.Progress.TotalLength = 64
	tk.Progress.CompletedLength = 64
	tk.CompletedAt = algebraic.Some(doneTime)
	if err := repo.UpdateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func testBootstrapStagedBTRepairPausedAndPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		workDir := mustDir(t, "/shared/work", pathalg.LocalPathFlavorPOSIX)
		dlPaused := mustDir(t, "/dl/paused", pathalg.LocalPathFlavorPOSIX)
		dlPending := mustDir(t, "/dl/pending", pathalg.LocalPathFlavorPOSIX)
		dlSibling := mustDir(t, "/dl/sibling", pathalg.LocalPathFlavorPOSIX)
		dlNormPaused := mustDir(t, "/dl/norm-paused", pathalg.LocalPathFlavorPOSIX)
		dlNormPending := mustDir(t, "/dl/norm-pending", pathalg.LocalPathFlavorPOSIX)
		for _, d := range []pathalg.LocalDir{workDir, dlPaused, dlPending, dlSibling, dlNormPaused, dlNormPending} {
			_ = fs.EnsureRoot(d, 0o755)
		}
		doneTime := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

		payloadPaused := bytes.Repeat([]byte("P"), 64)
		pausedPart, _ := mustDest(t, "a.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		writeDurableFile(t, fs, workDir, pausedPart, payloadPaused)
		tkPaused := seedCrashStagedBTTask(t, ctx, repo, 9221, task.StatePaused, dlPaused, algebraic.Some(workDir), "a.bin", doneTime)

		payloadPending := bytes.Repeat([]byte("Q"), 64)
		pendingPart, _ := mustDest(t, "b.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		writeDurableFile(t, fs, workDir, pendingPart, payloadPending)
		tkPending := seedCrashStagedBTTask(t, ctx, repo, 9222, task.StatePending, dlPending, algebraic.Some(workDir), "b.bin", doneTime)

		sibRel := mustDest(t, "a.bin", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, dlSibling, sibRel, bytes.Repeat([]byte("S"), 64))
		tkSib := seedOfflinePreExistingTask(t, ctx, repo, 9223, task.ProtocolHTTP, task.StateCompleted, dlSibling,
			[]string{"https://example.com/a.bin"}, sibRel)
		tkSib.TempDir = algebraic.Some(workDir)
		tkSib.CompletedAt = algebraic.Some(doneTime)
		if err := repo.UpdateTask(ctx, tkSib); err != nil {
			t.Fatal(err)
		}

		normPausedRel := mustDest(t, "norm_paused.bin", pathalg.LocalPathFlavorPOSIX)
		normPausedPart, _ := normPausedRel.WithSuffix(".part")
		writeDurableFile(t, fs, dlNormPaused, normPausedRel, bytes.Repeat([]byte("N"), 64))
		writeDurableFile(t, fs, workDir, normPausedPart, bytes.Repeat([]byte("n"), 64))
		tkNormPaused := seedCrashStagedBTTask(t, ctx, repo, 9224, task.StatePaused, dlNormPaused, algebraic.Some(workDir), "norm_paused.bin", doneTime)

		normPendingRel := mustDest(t, "norm_pending.bin", pathalg.LocalPathFlavorPOSIX)
		normPendingPart, _ := normPendingRel.WithSuffix(".part")
		writeDurableFile(t, fs, dlNormPending, normPendingRel, bytes.Repeat([]byte("M"), 64))
		writeDurableFile(t, fs, workDir, normPendingPart, bytes.Repeat([]byte("m"), 64))
		tkNormPending := seedCrashStagedBTTask(t, ctx, repo, 9225, task.StatePending, dlNormPending, algebraic.Some(workDir), "norm_pending.bin", doneTime)

		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(94),
			Engines: []ports.ProtocolEngine{
				newTLATrackedEngine(task.ProtocolBitTorrent),
				newTLATrackedEngine(task.ProtocolHTTP),
			},
			DefaultTargetDir:      dlPaused,
			DefaultTempDir:        algebraic.Some(workDir),
			AutoResumeOnBootstrap: algebraic.Some(false),
			DuplicatePolicy:       scheduler.DuplicateAllow,
			ProgressFlushInterval: 50 * time.Millisecond,
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(4)},
			},
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		assertStagedBTRepairTaskRecovered(t, ctx, sched, repo, clk, fs, workDir, tkPaused, pausedPart, payloadPaused, true)
		assertStagedBTRepairTaskRecovered(t, ctx, sched, repo, clk, fs, workDir, tkPending, pendingPart, payloadPending, false)
		assertNormalPostFinalizeOrphanCleaned(t, sched, clk, fs, workDir, dlNormPaused, tkNormPaused.GID, normPausedRel, normPausedPart, task.StatePaused)
		assertNormalPostFinalizeOrphanCleaned(t, sched, clk, fs, workDir, dlNormPending, tkNormPending.GID, normPendingRel, normPendingPart, task.StateSeeding)
	})
}

func assertStagedBTRepairTaskRecovered(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	repo *sim.SimTaskRepo,
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	workDir pathalg.LocalDir,
	tk *task.Task,
	partDest pathalg.LocalRootedDest,
	wantPayload []byte,
	expectPaused bool,
) {
	t.Helper()
	if expectPaused {
		gotPaused := waitTaskState(t, sched, clk, tk.GID, task.StatePaused)
		if gotPaused.CompletedAt.IsSome() || gotPaused.Progress.CompletedLength != 0 || gotPaused.Files[0].CompletedLength != 0 {
			t.Fatalf("task %d = (CompletedAt=%v done=%d fileDone=%d), want (None, 0, 0)",
				tk.ID, gotPaused.CompletedAt, gotPaused.Progress.CompletedLength, gotPaused.Files[0].CompletedLength)
		}
		if dbTask, err := repo.GetTask(ctx, tk.ID); err != nil || dbTask.CompletedAt.IsSome() || dbTask.Progress.CompletedLength != 0 {
			t.Fatalf("repo task %d = (%+v, %v), want CompletedAt=None and CompletedLength=0", tk.ID, dbTask, err)
		}
		if err := sched.Unpause(ctx, tk.GID); err != nil {
			t.Fatalf("Unpause(%d): %v", tk.ID, err)
		}
	}
	gotResolving := waitTaskState(t, sched, clk, tk.GID, task.StateResolving)
	if gotResolving.CompletedAt.IsSome() {
		t.Fatalf("task %d entered unexpected state/CompletedAt: %+v", tk.ID, gotResolving)
	}
	assertFileExists(t, fs, workDir, partDest, true)
	if data := readFileMust(t, fs, workDir, partDest); !bytes.Equal(data, wantPayload) {
		t.Fatalf("task %d .part corrupted: got %q, want %q", tk.ID, data, wantPayload)
	}
}

func assertNormalPostFinalizeOrphanCleaned(
	t *testing.T,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	workDir, targetDir pathalg.LocalDir,
	gid task.GID,
	rel, partDest pathalg.LocalRootedDest,
	wantState task.TaskStateKind,
) {
	t.Helper()
	got := waitTaskState(t, sched, clk, gid, wantState)
	if got.CompletedAt.IsNone() {
		t.Fatalf("normal post-finalize %s task unexpectedly lost CompletedAt", wantState)
	}
	assertFileExists(t, fs, workDir, partDest, false)
	assertFileExists(t, fs, targetDir, rel, true)
}

func testBootstrapStagedBTRepairSameDir(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 3, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		dlDir := mustDir(t, "/dl/same", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(dlDir, 0o755)
		doneTime := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

		payload := bytes.Repeat([]byte("Z"), 64)
		partDest, _ := mustDest(t, "same.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		writeDurableFile(t, fs, dlDir, partDest, payload)
		tk := seedCrashStagedBTTask(t, ctx, repo, 9226, task.StatePaused, dlDir, algebraic.None[pathalg.LocalDir](), "same.bin", doneTime)

		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(95),
			Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolBitTorrent)},
			DefaultTargetDir:      dlDir,
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got := waitTaskState(t, sched, clk, tk.GID, task.StatePaused)
		if got.CompletedAt.IsSome() || got.Progress.CompletedLength != 0 {
			t.Fatalf("same-dir staged BT task = (CompletedAt=%v done=%d), want (None, 0)", got.CompletedAt, got.Progress.CompletedLength)
		}
		assertFileExists(t, fs, dlDir, partDest, true)
		if data := readFileMust(t, fs, dlDir, partDest); !bytes.Equal(data, payload) {
			t.Fatalf("same-dir staged .part content lost: got %q, want %q", data, payload)
		}
	})
}

func testBootstrapStagedBTRepairTransientDBFailClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 3, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		dlDir := mustDir(t, "/dl/retry", pathalg.LocalPathFlavorPOSIX)
		workDir := mustDir(t, "/work/retry", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(dlDir, 0o755)
		_ = fs.EnsureRoot(workDir, 0o755)
		doneTime := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

		payload := bytes.Repeat([]byte("R"), 64)
		partDest, _ := mustDest(t, "retry.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		writeDurableFile(t, fs, workDir, partDest, payload)
		tk := seedCrashStagedBTTask(t, ctx, repo, 9227, task.StatePaused, dlDir, algebraic.Some(workDir), "retry.bin", doneTime)

		faultRepo := &oneShotUpdateFailRepo{
			TaskRepo:    repo,
			targetID:    tk.ID,
			targetState: task.StatePaused,
		}
		faultRepo.armed.Store(true)

		sched, err := scheduler.New(scheduler.Config{
			Repo: faultRepo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(96),
			Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolBitTorrent)},
			DefaultTargetDir:      dlDir,
			DefaultTempDir:        algebraic.Some(workDir),
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("expected first Bootstrap to return transient DB error")
		}
		if faultRepo.fired.Load() != 1 {
			t.Fatalf("expected 1 transient UpdateTask failure, got %d", faultRepo.fired.Load())
		}
		assertFileExists(t, fs, workDir, partDest, true)
		if data := readFileMust(t, fs, workDir, partDest); !bytes.Equal(data, payload) {
			t.Fatalf("staged .part lost after failed Bootstrap: got %q, want %q", data, payload)
		}

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("retry Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched, clk, tk.GID, task.StatePaused)
		if got.CompletedAt.IsSome() || got.Progress.CompletedLength != 0 {
			t.Fatalf("expected CompletedAt=None and CompletedLength=0 after retry Bootstrap, got %+v", got)
		}
		assertFileExists(t, fs, workDir, partDest, true)
	})
}

func testBootstrapStagedBTRepairCrossTaskOrderIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 3, 3, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		workDir := mustDir(t, "/shared/work-xtask", pathalg.LocalPathFlavorPOSIX)
		targetA := mustDir(t, "/dl/xtask-a", pathalg.LocalPathFlavorPOSIX)
		targetB := mustDir(t, "/dl/xtask-b", pathalg.LocalPathFlavorPOSIX)
		for _, d := range []pathalg.LocalDir{workDir, targetA, targetB} {
			_ = fs.EnsureRoot(d, 0o755)
		}
		doneTime := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

		f1Rel := mustDest(t, "f1.bin", pathalg.LocalPathFlavorPOSIX)
		sharedRel := mustDest(t, "shared.bin", pathalg.LocalPathFlavorPOSIX)
		f1Part, _ := f1Rel.WithSuffix(".part")
		sharedPart, _ := sharedRel.WithSuffix(".part")

		payloadAF1 := bytes.Repeat([]byte("A"), 64)
		payloadAShared := bytes.Repeat([]byte("a"), 64)
		payloadBShared := bytes.Repeat([]byte("B"), 64)

		writeDurableFile(t, fs, workDir, f1Part, payloadAF1)
		writeDurableFile(t, fs, targetA, sharedRel, payloadAShared)
		tkA := seedOfflinePreExistingTask(t, ctx, repo, 9240, task.ProtocolBitTorrent, task.StatePaused, targetA,
			[]string{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, f1Rel)
		tkA.TempDir = algebraic.Some(workDir)
		tkA.Files = []task.TaskFile{
			{Index: 1, RelPath: f1Rel, Length: 64, CompletedLength: 64, Selected: true},
			{Index: 2, RelPath: sharedRel, Length: 64, CompletedLength: 64, Selected: true},
		}
		tkA.Progress.TotalLength = 128
		tkA.Progress.CompletedLength = 128
		tkA.CompletedAt = algebraic.Some(doneTime)
		if err := repo.UpdateTask(ctx, tkA); err != nil {
			t.Fatal(err)
		}

		writeDurableFile(t, fs, workDir, sharedPart, payloadBShared)
		tkB := seedCrashStagedBTTask(t, ctx, repo, 9241, task.StatePaused, targetB, algebraic.Some(workDir), "shared.bin", doneTime)

		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(97),
			Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolBitTorrent)},
			DefaultTargetDir:      targetA,
			DefaultTempDir:        algebraic.Some(workDir),
			AutoResumeOnBootstrap: algebraic.Some(false),
			DuplicatePolicy:       scheduler.DuplicateAllow,
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		gotA := waitTaskState(t, sched, clk, tkA.GID, task.StatePaused)
		if gotA.CompletedAt.IsSome() || gotA.Progress.CompletedLength != 0 || gotA.Files[0].CompletedLength != 0 || gotA.Files[1].CompletedLength != 0 {
			t.Fatalf("task A = (CompletedAt=%v done=%d files=%+v), want cleared", gotA.CompletedAt, gotA.Progress.CompletedLength, gotA.Files)
		}
		gotB := waitTaskState(t, sched, clk, tkB.GID, task.StatePaused)
		if gotB.CompletedAt.IsSome() || gotB.Progress.CompletedLength != 0 || gotB.Files[0].CompletedLength != 0 {
			t.Fatalf("task B = (CompletedAt=%v done=%d files=%+v), want cleared", gotB.CompletedAt, gotB.Progress.CompletedLength, gotB.Files)
		}

		assertFileExists(t, fs, workDir, sharedPart, true)
		if got := readFileMust(t, fs, workDir, sharedPart); !bytes.Equal(got, payloadBShared) {
			t.Fatalf("task B shared.bin.part clobbered by lower-ID task A: got %q, want %q", got, payloadBShared)
		}
		assertFileExists(t, fs, workDir, f1Part, true)
		if got := readFileMust(t, fs, workDir, f1Part); !bytes.Equal(got, payloadAF1) {
			t.Fatalf("task A f1.bin.part lost: got %q, want %q", got, payloadAF1)
		}
		assertFileExists(t, fs, targetA, sharedRel, true)
		if got := readFileMust(t, fs, targetA, sharedRel); !bytes.Equal(got, payloadAShared) {
			t.Fatalf("task A targetA/shared.bin lost: got %q, want %q", got, payloadAShared)
		}
	})
}

func TestBootstrap_MultiFileNonBT_RecoveryMetadataChecksumAndRecheck(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PreservesProgressWhenUntouchedFilesLackPart", testBootstrapMultiFileNonBTPreservesProgress)
	t.Run("ResetsProgressWhenProgressedPartMissing", testBootstrapMultiFileNonBTResetsOnMissingPart)
	t.Run("NonContiguousProgressVirtualOffsetCheck", testBootstrapMultiFileNonBTNonContiguous)
	t.Run("AcceptRangesFalsePreservesMultiFileResumeOnly", testMultiFileNonBTAcceptRangesFalseResume)
	t.Run("MultiFileNonBTChecksumFailClosed", testMultiFileNonBTChecksumFailClosed)
	t.Run("ManualRecheckMultiFileNonBTLifecycle", testMultiFileNonBTManualRecheckLifecycle)
}

func seedMultiFileNonBTActiveTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	now time.Time,
	id task.TaskID,
	proto task.Protocol,
	targetDir pathalg.LocalDir,
	uri string,
	files []task.TaskFile,
	segs interval.Set,
	totalLen, completedLen int64,
	etag string,
) task.GID {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID:         id,
		GID:        gid,
		Protocol:   proto,
		State:      task.StateActive,
		QueueOrder: int64(id),
		Name:       "recursive-dir",
		URIs:       []string{uri},
		TargetDir:  targetDir,
		Files:      files,
		Progress: task.TaskProgress{
			TotalLength:     totalLen,
			CompletedLength: completedLen,
			Segments:        segs,
			ETag:            etag,
			AcceptRanges:    true,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	return gid
}

func testBootstrapMultiFileNonBTPreservesProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl/s3-keep", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		f1 := mustDest(t, "dir/a.bin", pathalg.LocalPathFlavorPOSIX)
		f2 := mustDest(t, "dir/unselected.bin", pathalg.LocalPathFlavorPOSIX)
		f3 := mustDest(t, "dir/empty.txt", pathalg.LocalPathFlavorPOSIX)
		f4 := mustDest(t, "dir/sub/b.bin", pathalg.LocalPathFlavorPOSIX)
		f5 := mustDest(t, "dir/sub/c.bin", pathalg.LocalPathFlavorPOSIX)
		p1, _ := f1.WithSuffix(".part")
		p4, _ := f4.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, p1, make([]byte, 100))
		writeDurableFile(t, fs, targetDir, p4, make([]byte, 80))

		segs, err := interval.New(interval.Range{Start: 0, End: 180})
		if err != nil {
			t.Fatal(err)
		}
		files := []task.TaskFile{
			{Index: 1, RelPath: f1, Length: 100, CompletedLength: 100, Selected: true},
			{Index: 2, RelPath: f2, Length: 500, Selected: false},
			{Index: 3, RelPath: f3, Length: 0, Selected: true},
			{Index: 4, RelPath: f4, Length: 200, CompletedLength: 80, Selected: true},
			{Index: 5, RelPath: f5, Length: 300, Selected: true},
		}
		gid := seedMultiFileNonBTActiveTask(t, ctx, repo, clk.Now(), 9301, task.ProtocolS3, targetDir,
			"s3://bucket/dir/", files, segs, 600, 180, "manifest:sha256:keep")

		var observedSegs interval.Set
		var observedCompleted int64
		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolS3,
			Clock:    clk,
			BehaviorHook: func(started *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
				observedSegs = started.Progress.Segments
				observedCompleted = started.Progress.CompletedLength
				return sim.SimSessionBehavior{HoldUntilStopped: true, TotalLength: 600}
			},
		})
		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(101),
			Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		waitTaskState(t, sched, clk, gid, task.StateActive)
		if !observedSegs.Equal(segs) || observedCompleted != 180 {
			t.Fatalf("expected multi-file progress preserved, got segs=%v completed=%d", observedSegs.Ranges(), observedCompleted)
		}
	})
}

func testBootstrapMultiFileNonBTResetsOnMissingPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 10, 1, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl/s3-reset", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		f1 := mustDest(t, "dir/a.bin", pathalg.LocalPathFlavorPOSIX)
		f2 := mustDest(t, "dir/b.bin", pathalg.LocalPathFlavorPOSIX)
		f3 := mustDest(t, "dir/c.bin", pathalg.LocalPathFlavorPOSIX)
		p1, _ := f1.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, p1, make([]byte, 100))

		// f2 has virtual range [100, 300) overlapping segs [0, 180), but f2.part is missing.
		segs, err := interval.New(interval.Range{Start: 0, End: 180})
		if err != nil {
			t.Fatal(err)
		}
		files := []task.TaskFile{
			{Index: 1, RelPath: f1, Length: 100, CompletedLength: 100, Selected: true},
			{Index: 2, RelPath: f2, Length: 200, CompletedLength: 80, Selected: true},
			{Index: 3, RelPath: f3, Length: 300, Selected: true},
		}
		gid := seedMultiFileNonBTActiveTask(t, ctx, repo, clk.Now(), 9302, task.ProtocolS3, targetDir,
			"s3://bucket/dir/", files, segs, 600, 180, "manifest:sha256:reset")

		var observedSegs interval.Set
		var observedCompleted int64
		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolS3,
			Clock:    clk,
			BehaviorHook: func(started *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
				observedSegs = started.Progress.Segments
				observedCompleted = started.Progress.CompletedLength
				return sim.SimSessionBehavior{HoldUntilStopped: true, TotalLength: 600}
			},
		})
		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(102),
			Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		waitTaskState(t, sched, clk, gid, task.StateActive)
		if !observedSegs.IsEmpty() || observedCompleted != 0 {
			t.Fatalf("expected missing progressed .part to reset progress, got segs=%v completed=%d",
				observedSegs.Ranges(), observedCompleted)
		}
	})
}

func testBootstrapMultiFileNonBTNonContiguous(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl/sftp-noncontig", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		f1 := mustDest(t, "dir/first.bin", pathalg.LocalPathFlavorPOSIX)
		f2 := mustDest(t, "dir/second.bin", pathalg.LocalPathFlavorPOSIX)
		p2, _ := f2.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, p2, make([]byte, 160))

		// Only f2 [100, 300) has progress [120, 160); f1 [0, 100) has not started and lacks .part.
		segs, err := interval.New(interval.Range{Start: 120, End: 160})
		if err != nil {
			t.Fatal(err)
		}
		files := []task.TaskFile{
			{Index: 1, RelPath: f1, Length: 100, Selected: true},
			{Index: 2, RelPath: f2, Length: 200, Selected: true},
		}
		gid := seedMultiFileNonBTActiveTask(t, ctx, repo, clk.Now(), 9303, task.ProtocolSFTP, targetDir,
			"sftp://host/dir/", files, segs, 300, 40, "manifest:sha256:nc")

		var observedSegs interval.Set
		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolSFTP,
			Clock:    clk,
			BehaviorHook: func(started *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
				observedSegs = started.Progress.Segments
				return sim.SimSessionBehavior{HoldUntilStopped: true, TotalLength: 300}
			},
		})
		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(103),
			Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		waitTaskState(t, sched, clk, gid, task.StateActive)
		if !observedSegs.Equal(segs) {
			t.Fatalf("expected non-contiguous f2 progress preserved without f1 .part, got %v", observedSegs.Ranges())
		}
	})
}

func testMultiFileNonBTAcceptRangesFalseResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl/dav-noranges", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		f1 := mustDest(t, "col/a.bin", pathalg.LocalPathFlavorPOSIX)
		f2 := mustDest(t, "col/b.bin", pathalg.LocalPathFlavorPOSIX)
		p1, _ := f1.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, p1, make([]byte, 100))

		segs, err := interval.New(interval.Range{Start: 0, End: 100})
		if err != nil {
			t.Fatal(err)
		}
		multiFiles := []task.TaskFile{
			{Index: 1, RelPath: f1, Length: 100, CompletedLength: 100, Selected: true},
			{Index: 2, RelPath: f2, Length: 200, Selected: true},
		}
		multiGID := seedMultiFileNonBTActiveTask(t, ctx, repo, clk.Now(), 9304, task.ProtocolWebDAV, targetDir,
			"webdav://host/col/", multiFiles, segs, 300, 100, "manifest:sha256:dav")

		singleRel := mustDest(t, "single.bin", pathalg.LocalPathFlavorPOSIX)
		singlePart, _ := singleRel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, singlePart, make([]byte, 100))
		singleFiles := []task.TaskFile{
			{Index: 1, RelPath: singleRel, Length: 300, CompletedLength: 100, Selected: true},
		}
		singleGID := seedMultiFileNonBTActiveTask(t, ctx, repo, clk.Now(), 9305, task.ProtocolWebDAV, targetDir,
			"webdav://host/single.bin", singleFiles, segs, 300, 100, `"etag-single"`)

		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolWebDAV,
			Clock:    clk,
			BehaviorHook: func(started *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
				etag := `"etag-single"`
				if len(started.Files) > 1 {
					etag = "manifest:sha256:dav"
				}
				return sim.SimSessionBehavior{
					HoldUntilStopped: true,
					StepDelay:        time.Hour,
					TotalLength:      300,
					ETag:             etag,
					AcceptRanges:     false,
				}
			},
		})
		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(104),
			Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		gotMulti := waitTaskState(t, sched, clk, multiGID, task.StateActive)
		gotSingle := waitTaskState(t, sched, clk, singleGID, task.StateActive)

		if !gotMulti.Progress.Segments.Equal(segs) || gotMulti.Progress.CompletedLength != 100 {
			t.Fatalf("multi-file AcceptRanges=false lost progress: segs=%v completed=%d",
				gotMulti.Progress.Segments.Ranges(), gotMulti.Progress.CompletedLength)
		}
		if !gotSingle.Progress.Segments.IsEmpty() || gotSingle.Progress.CompletedLength != 0 {
			t.Fatalf("single-file AcceptRanges=false should reset progress: segs=%v completed=%d",
				gotSingle.Progress.Segments.Ranges(), gotSingle.Progress.CompletedLength)
		}
	})
}

func testMultiFileNonBTChecksumFailClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl/s3-cs", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		f1 := mustDest(t, "dir/a.bin", pathalg.LocalPathFlavorPOSIX)
		f2 := mustDest(t, "dir/b.bin", pathalg.LocalPathFlavorPOSIX)
		p1, _ := f1.WithSuffix(".part")
		p2, _ := f2.WithSuffix(".part")
		payloadA := []byte("alpha-data")
		payloadB := []byte("beta-data")
		writeDurableFile(t, fs, targetDir, p1, payloadA)
		writeDurableFile(t, fs, targetDir, p2, payloadB)

		csA := sha256Checksum(t, payloadA)
		gidPaused, err := task.GIDFromTaskID(task.TaskID(9306))
		if err != nil {
			t.Fatal(err)
		}
		pausedTask := &task.Task{
			ID: 9306, GID: gidPaused, Protocol: task.ProtocolS3, State: task.StatePaused,
			QueueOrder: 1, Name: "dir", URIs: []string{"s3://bucket/dir/"}, TargetDir: targetDir,
			Files: []task.TaskFile{
				{Index: 1, RelPath: f1, Length: int64(len(payloadA)), Selected: true},
				{Index: 2, RelPath: f2, Length: int64(len(payloadB)), Selected: true},
			},
			Progress:  task.TaskProgress{TotalLength: int64(len(payloadA) + len(payloadB))},
			CreatedAt: clk.Now(), UpdatedAt: clk.Now(),
		}
		if err := repo.CreateTask(ctx, pausedTask); err != nil {
			t.Fatal(err)
		}

		// Task 9307 already has a pre-existing checksum matching file 1 and finishes immediately -> must fail closed in auto-verify.
		gidAuto, err := task.GIDFromTaskID(task.TaskID(9307))
		if err != nil {
			t.Fatal(err)
		}
		autoTask := pausedTask.Clone()
		autoTask.ID = 9307
		autoTask.GID = gidAuto
		autoTask.State = task.StatePending
		autoTask.QueueOrder = 2
		autoTask.URIs = []string{"s3://bucket/dir-auto/"}
		autoTask.Options.Checksum = algebraic.Some(csA)
		if err := repo.CreateTask(ctx, &autoTask); err != nil {
			t.Fatal(err)
		}

		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolS3,
			Clock:    clk,
			BehaviorHook: func(_ *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
				return sim.SimSessionBehavior{
					TotalLength: int64(len(payloadA) + len(payloadB)),
					Steps:       1,
				}
			},
		})
		sched, err := scheduler.New(scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(105),
			Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir,
			DuplicatePolicy: scheduler.DuplicateAllow,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		if err := sched.ChangeOption(ctx, gidPaused, option.TaskOptionLayer{Checksum: algebraic.Some(csA)}); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("ChangeOption(Checksum) on multi-file S3 = %v, want ErrInvalidOption", err)
		}

		gotAuto := waitTaskState(t, sched, clk, gidAuto, task.StateError)
		if gotAuto.CompletedAt.IsSome() {
			t.Fatalf("expected auto-verify fail-closed on multi-file checksum, got CompletedAt=%v", gotAuto.CompletedAt)
		}
		assertFileExists(t, fs, targetDir, f1, false)
		assertFileExists(t, fs, targetDir, f2, false)
	})
}

func testMultiFileNonBTManualRecheckLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl/sftp-recheck", pathalg.LocalPathFlavorPOSIX)
		workDir := mustDir(t, "/work/sftp-recheck", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		_ = fs.EnsureRoot(workDir, 0o755)

		f1 := mustDest(t, "tree/a.bin", pathalg.LocalPathFlavorPOSIX)
		f2 := mustDest(t, "tree/empty.txt", pathalg.LocalPathFlavorPOSIX)
		f3 := mustDest(t, "tree/sub/b.bin", pathalg.LocalPathFlavorPOSIX)
		p1, _ := f1.WithSuffix(".part")
		p2, _ := f2.WithSuffix(".part")
		p3, _ := f3.WithSuffix(".part")
		dataA := []byte("recheck-file-a-bytes")
		dataB := []byte("recheck-file-b-bytes-extra")
		totalLen := int64(len(dataA) + len(dataB))

		writeDurableFile(t, fs, workDir, p1, dataA)
		tk := seedPausedMultiFileRecheckTask(t, ctx, repo, clk.Now(), targetDir, workDir, f1, f2, f3, int64(len(dataA)), int64(len(dataB)))

		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{Protocol: task.ProtocolSFTP, Clock: clk})
		verifyPartialMultiFileRecheck(t, ctx, repo, fs, clk, eng, targetDir, workDir, tk.GID, int64(len(dataA)))

		writeDurableFile(t, fs, workDir, p2, nil)
		writeDurableFile(t, fs, workDir, p3, dataB)
		fullSegs, err := interval.New(interval.Range{Start: 0, End: totalLen})
		if err != nil {
			t.Fatal(err)
		}
		tk.Files[2].CompletedLength = int64(len(dataB))
		tk.Progress.CompletedLength = totalLen
		tk.Progress.Segments = fullSegs
		if err := repo.UpdateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}

		verifyFinalizedMultiFileRecheckAndCorruption(t, ctx, repo, fs, clk, eng, targetDir, workDir, tk.GID, f1, f2, f3, dataA, dataB)
	})
}

func seedPausedMultiFileRecheckTask(
	t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, now time.Time,
	targetDir, workDir pathalg.LocalDir, f1, f2, f3 pathalg.LocalRootedDest, lenA, lenB int64,
) *task.Task {
	t.Helper()
	partialSegs, err := interval.New(interval.Range{Start: 0, End: lenA})
	if err != nil {
		t.Fatal(err)
	}
	gid, err := task.GIDFromTaskID(task.TaskID(9308))
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID: 9308, GID: gid, Protocol: task.ProtocolSFTP, State: task.StatePaused,
		QueueOrder: 1, Name: "tree", URIs: []string{"sftp://host/tree/"},
		TargetDir: targetDir, TempDir: algebraic.Some(workDir),
		Files: []task.TaskFile{
			{Index: 1, RelPath: f1, Length: lenA, CompletedLength: lenA, Selected: true},
			{Index: 2, RelPath: f2, Length: 0, Selected: true},
			{Index: 3, RelPath: f3, Length: lenB, Selected: true},
		},
		Progress: task.TaskProgress{
			TotalLength: lenA + lenB, CompletedLength: lenA, Segments: partialSegs, AcceptRanges: true,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func verifyPartialMultiFileRecheck(
	t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, fs *sim.SimScopedFS,
	clk *sim.SynctestClock, eng ports.ProtocolEngine, targetDir, workDir pathalg.LocalDir, gid task.GID, wantCompleted int64,
) {
	t.Helper()
	sched, err := scheduler.New(scheduler.Config{
		Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(106),
		Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir, DefaultTempDir: algebraic.Some(workDir),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sched.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()
	if err := sched.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if err := sched.Recheck(ctx, gid); err != nil {
		t.Fatalf("Recheck(partial): %v", err)
	}
	got := waitTaskState(t, sched, clk, gid, task.StatePaused)
	if got.Progress.CompletedLength != wantCompleted {
		t.Fatalf("partial recheck altered progress: %+v", got.Progress)
	}
}

func verifyFinalizedMultiFileRecheckAndCorruption(
	t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, fs *sim.SimScopedFS,
	clk *sim.SynctestClock, eng ports.ProtocolEngine, targetDir, workDir pathalg.LocalDir,
	gid task.GID, f1, f2, f3 pathalg.LocalRootedDest, dataA, dataB []byte,
) {
	t.Helper()
	sched, err := scheduler.New(scheduler.Config{
		Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(107),
		Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: targetDir, DefaultTempDir: algebraic.Some(workDir),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Shutdown(ctx) }()
	if err := sched.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap2: %v", err)
	}
	if err := sched.Recheck(ctx, gid); err != nil {
		t.Fatalf("Recheck(complete): %v", err)
	}
	gotDone := waitTaskState(t, sched, clk, gid, task.StateCompleted)
	if gotDone.CompletedAt.IsNone() {
		t.Fatal("expected CompletedAt after multi-file recheck finalize")
	}
	if !bytes.Equal(readFileMust(t, fs, targetDir, f1), dataA) || len(readFileMust(t, fs, targetDir, f2)) != 0 || !bytes.Equal(readFileMust(t, fs, targetDir, f3), dataB) {
		t.Fatal("finalized multi-file contents mismatch")
	}

	if err := sched.Recheck(ctx, gid); err != nil {
		t.Fatalf("Recheck(completed intact): %v", err)
	}
	waitTaskState(t, sched, clk, gid, task.StateCompleted)

	if err := fs.WithRoot(targetDir, func(root ports.RootHandle) error { return root.Remove(f3) }); err != nil {
		t.Fatal(err)
	}
	if err := sched.Recheck(ctx, gid); err != nil {
		t.Fatalf("Recheck(completed missing): %v", err)
	}
	gotErr := waitTaskState(t, sched, clk, gid, task.StateError)
	if gotErr.CompletedAt.IsSome() || !gotErr.Progress.Segments.IsEmpty() || gotErr.Progress.CompletedLength != 0 {
		t.Fatalf("failed finalized recheck did not reset state: CompletedAt=%v prog=%+v", gotErr.CompletedAt, gotErr.Progress)
	}
	for _, f := range gotErr.Files {
		if f.CompletedLength != 0 {
			t.Fatalf("expected file %d CompletedLength=0 after failed finalized recheck, got %d", f.Index, f.CompletedLength)
		}
	}
}
