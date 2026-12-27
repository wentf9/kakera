package scheduler_test

import (
	"context"
	"errors"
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

func mustSeedTime(t *testing.T, d time.Duration) option.SeedTime {
	t.Helper()
	st, err := option.SeedTimeDuration(algebraic.FromStdDuration(d))
	if err != nil {
		t.Fatalf("SeedTimeDuration(%v): %v", d, err)
	}
	return st
}

func TestScheduler_PatchOptionsThreeStateSetClearUnsetAndActivePathGuards(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(9101),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: mustDir(t, "/global/dl", pathalg.LocalPathFlavorPOSIX),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		catName, err := task.ParseCategoryName("videos")
		if err != nil {
			t.Fatal(err)
		}
		catProxy, err := option.ParseProxyOverride("socks5://127.0.0.1:1080")
		if err != nil {
			t.Fatal(err)
		}
		catSeedTime := mustSeedTime(t, 60*time.Minute)
		if _, err := sched.CreateCategory(ctx, catName, option.CategoryOptions{
			Dir:           algebraic.Some("/cat/dl"),
			TempDir:       algebraic.Some("/cat/tmp"),
			ProxyOverride: algebraic.Some(catProxy),
			SeedTime:      algebraic.Some(catSeedTime),
		}); err != nil {
			t.Fatalf("CreateCategory: %v", err)
		}

		blob := buildMultiFileTorrentBlob("pack", []struct {
			path    []string
			length  int64
			padding bool
		}{
			{path: []string{"a.bin"}, length: 1024},
			{path: []string{"b.bin"}, length: 1024},
		})
		tk, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: blob,
			Category: algebraic.Some(catName),
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}

		assertPatchOptionsSetAndUnset(t, ctx, sched, tk.ID)
		assertPatchOptionsClearRestoresCategory(t, ctx, sched, tk.ID, catSeedTime, catProxy)
		assertPatchOptionsActivePathGuards(t, ctx, sched, clk, tk.ID)
	})
}

func assertPatchOptionsSetAndUnset(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, id task.TaskID) {
	t.Helper()
	sel0, err := option.ParseFileSelection("0")
	if err != nil {
		t.Fatal(err)
	}
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{
		Dir:           algebraic.SetPatch("/task/dl"),
		TempDir:       algebraic.SetPatch("/task/tmp"),
		Out:           algebraic.SetPatch("custom.bin"),
		SelectFile:    algebraic.SetPatch(sel0),
		SeedTime:      algebraic.SetPatch(option.SeedTimeUnlimited()),
		ProxyOverride: algebraic.SetPatch(option.DirectProxyOverride()),
		MaxTries:      algebraic.SetPatch(7),
	}); err != nil {
		t.Fatalf("PatchOptions(Set): %v", err)
	}
	effSet, err := sched.GetEffectiveOptions(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := effSet.Dir.Get(); d != "/task/dl" {
		t.Fatalf("after Set Dir = %q, want /task/dl", d)
	}
	if td, _ := effSet.TempDir.Get(); td != "/task/tmp" {
		t.Fatalf("after Set TempDir = %q, want /task/tmp", td)
	}
	if out, _ := effSet.Out.Get(); out != "custom.bin" {
		t.Fatalf("after Set Out = %q, want custom.bin", out)
	}
	if po, ok := effSet.ProxyOverride.Get(); !effSet.SeedTime.IsUnlimited() || !ok || !po.IsDirect() || effSet.MaxTries != 7 {
		t.Fatalf("after Set eff = %+v", effSet)
	}

	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{}); err != nil {
		t.Fatalf("PatchOptions(Unset): %v", err)
	}
	effUnset, err := sched.GetEffectiveOptions(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if effUnset.MaxTries != 7 || !effUnset.SeedTime.IsUnlimited() {
		t.Fatalf("after Unset eff mutated: %+v", effUnset)
	}
}

func assertPatchOptionsClearRestoresCategory(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	id task.TaskID,
	catSeedTime option.SeedTime,
	catProxy option.ProxyOverride,
) {
	t.Helper()
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{
		Dir:           algebraic.ClearPatch[string](),
		TempDir:       algebraic.ClearPatch[string](),
		Out:           algebraic.ClearPatch[string](),
		SelectFile:    algebraic.ClearPatch[option.FileSelection](),
		SeedTime:      algebraic.ClearPatch[option.SeedTime](),
		ProxyOverride: algebraic.ClearPatch[option.ProxyOverride](),
	}); err != nil {
		t.Fatalf("PatchOptions(Clear): %v", err)
	}
	effCleared, err := sched.GetEffectiveOptions(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := effCleared.Dir.Get(); d != "/cat/dl" {
		t.Fatalf("after Clear Dir = %q, want /cat/dl", d)
	}
	if td, _ := effCleared.TempDir.Get(); td != "/cat/tmp" {
		t.Fatalf("after Clear TempDir = %q, want /cat/tmp", td)
	}
	if effCleared.Out.IsSome() || effCleared.SelectFile.IsSome() {
		t.Fatalf("after Clear Out/SelectFile must be None: out=%v sel=%v", effCleared.Out, effCleared.SelectFile)
	}
	if po, ok := effCleared.ProxyOverride.Get(); !effCleared.SeedTime.Equal(catSeedTime) || !ok || !po.Equal(catProxy) || effCleared.MaxTries != 7 {
		t.Fatalf("after Clear inheritance mismatch: seedTime=%v proxy=%v maxTries=%d",
			effCleared.SeedTime, effCleared.ProxyOverride, effCleared.MaxTries)
	}
}

func assertPatchOptionsActivePathGuards(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, clk *sim.SynctestClock, id task.TaskID) {
	t.Helper()
	if err := sched.Resume(ctx, id); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	waitTaskState(t, sched, clk, id, task.StateActive)
	activeRejectPatches := []option.TaskOptionsPatch{
		{Dir: algebraic.SetPatch("/other/dl")},
		{Dir: algebraic.ClearPatch[string]()},
		{TempDir: algebraic.SetPatch("/other/tmp")},
		{TempDir: algebraic.ClearPatch[string]()},
		{Out: algebraic.SetPatch("x.bin")},
		{Out: algebraic.ClearPatch[string]()},
	}
	for i, p := range activeRejectPatches {
		if err := sched.PatchOptions(ctx, id, p); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("active path patch[%d] err = %v, want ErrIllegalState", i, err)
		}
	}
}

func TestScheduler_SeedTimeSemanticsUnlimitedZeroAndDuration(t *testing.T) {
	defer goleak.VerifyNone(t)
	cases := []struct {
		name      string
		seedTime  option.SeedTime
		wantState task.TaskStateKind
	}{
		{name: "Unlimited", seedTime: option.SeedTimeUnlimited(), wantState: task.StateSeeding},
		{name: "Zero", seedTime: mustSeedTime(t, 0), wantState: task.StateCompleted},
		{name: "SixtyMinutes", seedTime: mustSeedTime(t, 60*time.Minute), wantState: task.StateSeeding},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				clk := sim.NewSynctestClock(time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC))
				fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
				repo := sim.NewSimTaskRepo()
				defer func() { _ = repo.Close() }()

				btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
				btEng.defaultBytes = []byte("seedtime-contract-payload")
				sched := mustNewScheduler(t, scheduler.Config{
					Repo:             repo,
					FS:               fs,
					Clock:            clk,
					Entropy:          sim.NewSeededRand(uint64(9200 + i)),
					Engines:          []ports.ProtocolEngine{btEng},
					DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
				})
				defer func() { _ = sched.Shutdown(ctx) }()

				tk, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
					MetaBlob: buildMinimalTestTorrent("seed.iso", int64(len(btEng.defaultBytes))),
					Options:  option.TaskOptions{SeedTime: algebraic.Some(tc.seedTime)},
				})
				if err != nil {
					t.Fatalf("AddTorrent: %v", err)
				}
				waitTaskState(t, sched, clk, tk.ID, tc.wantState)
			})
		})
	}
}

func TestScheduler_FindByInfoHashMergesActiveMetricsAndTerminalRecords(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		btEng := newManualCallbackEngine(task.ProtocolBitTorrent)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(9301),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: targetDir,
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		const hexIH = "0123456789abcdef0123456789abcdef01234567"
		ih, err := task.ParseInfoHash(hexIH)
		if err != nil {
			t.Fatal(err)
		}
		termTask := task.Task{
			ID:          task.TaskID(100),
			Protocol:    task.ProtocolBitTorrent,
			State:       task.StateCompleted,
			QueueOrder:  1,
			Name:        "done.iso",
			InfoHash:    algebraic.Some(ih),
			URIs:        []string{"magnet:?xt=urn:btih:" + hexIH},
			TargetDir:   targetDir,
			CompletedAt: algebraic.Some(clk.Now()),
			CreatedAt:   clk.Now(),
			UpdatedAt:   clk.Now(),
		}
		if err := repo.CreateTask(ctx, &termTask); err != nil {
			t.Fatalf("CreateTask(terminal): %v", err)
		}

		activeTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:" + hexIH},
		})
		if err != nil {
			t.Fatalf("AddURI(active): %v", err)
		}
		sess := btEng.waitSession(t, activeTask.ID)
		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:        "live.iso",
			TotalLength: 4096,
			Files: []task.TaskFile{{
				Index: 0, RelPath: mustDest(t, "live.iso", pathalg.LocalPathFlavorPOSIX), Length: 4096, Selected: true,
			}},
		}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		sess.cb.OnProgress(
			task.TaskProgress{TotalLength: 4096, CompletedLength: 1024},
			task.TaskLiveMetrics{DownloadSpeed: 12345, Connections: 4},
		)
		waitTaskState(t, sched, clk, activeTask.ID, task.StateActive)

		matches, err := sched.FindByInfoHash(ctx, ih)
		if err != nil {
			t.Fatalf("FindByInfoHash: %v", err)
		}
		assertFindByInfoHashActiveAndTerminal(t, matches, activeTask.ID, termTask.ID)
	})
}

func assertFindByInfoHashActiveAndTerminal(t *testing.T, matches []*task.Task, activeID, termID task.TaskID) {
	t.Helper()
	if len(matches) != 2 {
		t.Fatalf("len(FindByInfoHash) = %d, want 2 (%+v)", len(matches), matches)
	}
	var sawActive, sawTerminal bool
	for _, m := range matches {
		switch m.ID {
		case activeID:
			sawActive = true
			if m.Metrics.DownloadSpeed != 12345 || m.Metrics.Connections != 4 {
				t.Fatalf("active match missing live metrics: %+v", m.Metrics)
			}
		case termID:
			sawTerminal = true
			if !m.Metrics.IsZero() {
				t.Fatalf("terminal match has non-zero metrics: %+v", m.Metrics)
			}
		default:
			t.Fatalf("unexpected match ID %s", m.ID)
		}
	}
	if !sawActive || !sawTerminal {
		t.Fatalf("expected both active and terminal matches: sawActive=%v sawTerminal=%v", sawActive, sawTerminal)
	}
}
