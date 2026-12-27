package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func TestScheduler_ConfigValidationAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()
	eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
	ent := sim.NewSeededRand(1)

	var uninitLim limiter.Bucket
	badConfigs := []struct {
		name string
		cfg  scheduler.Config
	}{
		{"nil repo", scheduler.Config{FS: fs, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{eng}}},
		{"nil fs", scheduler.Config{Repo: repo, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{eng}}},
		{"nil clock", scheduler.Config{Repo: repo, FS: fs, Entropy: ent, Engines: []ports.ProtocolEngine{eng}}},
		{"nil entropy", scheduler.Config{Repo: repo, FS: fs, Clock: clk, Engines: []ports.ProtocolEngine{eng}}},
		{"no engines", scheduler.Config{Repo: repo, FS: fs, Clock: clk, Entropy: ent}},
		{"nil engine entry", scheduler.Config{Repo: repo, FS: fs, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{nil}}},
		{"bad duplicate policy", scheduler.Config{Repo: repo, FS: fs, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{eng}, DuplicatePolicy: scheduler.DuplicatePolicy(99)}},
		{"negative flush interval", scheduler.Config{Repo: repo, FS: fs, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{eng}, ProgressFlushInterval: -time.Second}},
		{"bad part suffix", scheduler.Config{Repo: repo, FS: fs, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{eng}, PartSuffix: "/bad"}},
		{"flavor mismatch target dir", scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, `C:\dl`, pathalg.LocalPathFlavorWindows),
		}},
		{"uninitialized global limiter", scheduler.Config{
			Repo: repo, FS: fs, Clock: clk, Entropy: ent, Engines: []ports.ProtocolEngine{eng},
			GlobalLimiter: &uninitLim,
		}},
	}
	for _, tc := range badConfigs {
		if _, err := scheduler.New(tc.cfg); !errors.Is(err, scheduler.ErrInvalidConfig) {
			t.Errorf("%s: New() = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	var zeroSched scheduler.Scheduler
	if zeroSched.IsValid() || zeroSched.GlobalLimiter() != nil {
		t.Fatal("zero Scheduler must be fail-closed")
	}
	if err := zeroSched.Shutdown(ctx); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("zero Shutdown = %v, want ErrSchedulerClosed", err)
	}
	if scheduler.DuplicatePolicyInvalid.IsValid() || scheduler.QueueMoveOriginInvalid.IsValid() {
		t.Fatal("enum zero values must be fail-closed")
	}
}

func TestScheduler_FullLifecycleChecksumHooksAndEvents(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		bus, sub, stream, hooks := newEventObservability(t, clk)
		defer bus.Close()
		defer sub.Close()
		defer stream.Close()
		defer func() { _ = hooks.Close() }()

		targetDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		goodPayload := []byte("verified-full-lifecycle-payload-content")
		eng.setPayload("https://cdn.example.com/ok.bin", goodPayload)
		eng.setPayload("https://cdn.example.com/bad-cs.bin", goodPayload)

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(11),
			Engines:          []ports.ProtocolEngine{eng},
			Bus:              bus,
			Stream:           stream,
			Hooks:            hooks,
			DefaultTargetDir: targetDir,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		goodCS := sha256Checksum(t, goodPayload)
		verifyGoodChecksumDownload(t, ctx, sched, fs, clk, targetDir, goodPayload, goodCS)
		verifyBadChecksumThenRetry(t, ctx, sched, clk, goodCS)
		assertLifecycleHooksAndStreams(t, ctx, hooks, bus, stream)
	})
}

func newEventObservability(
	t *testing.T,
	clk ports.Clock,
) (*events.SystemBus, *events.SystemSubscription, *events.OperationStream, *sim.SimHookDispatcher) {
	t.Helper()
	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 128})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := bus.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 128})
	if err != nil {
		t.Fatal(err)
	}
	hooks, err := sim.NewSimHookDispatcher(clk)
	if err != nil {
		t.Fatal(err)
	}
	return bus, sub, stream, hooks
}

func mustNewScheduler(t *testing.T, cfg scheduler.Config) *scheduler.Scheduler {
	t.Helper()
	sched, err := scheduler.New(cfg)
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	return sched
}

func verifyGoodChecksumDownload(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	fs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	targetDir pathalg.LocalDir,
	payload []byte,
	goodCS option.Checksum,
) {
	t.Helper()
	t1, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:    []string{"https://cdn.example.com/ok.bin"},
		Options: option.TaskOptions{Checksum: algebraic.Some(goodCS)},
	})
	if err != nil {
		t.Fatalf("AddURI(ok): %v", err)
	}
	done1 := waitTaskState(t, sched, clk, t1.ID, task.StateCompleted)
	if done1.CompletedAt.IsNone() {
		t.Fatal("CompletedAt must be set on completed task")
	}
	dest1 := mustDest(t, "ok.bin", pathalg.LocalPathFlavorPOSIX)
	if got := readFileMust(t, fs, targetDir, dest1); !bytes.Equal(got, payload) {
		t.Fatalf("final file content mismatch")
	}
	part1, _ := dest1.WithSuffix(".part")
	assertFileExists(t, fs, targetDir, part1, false)
}

func verifyBadChecksumThenRetry(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
	goodCS option.Checksum,
) {
	t.Helper()
	badCS := mustChecksum(t, "sha-256=ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff")
	t2, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:    []string{"https://cdn.example.com/bad-cs.bin"},
		Options: option.TaskOptions{Checksum: algebraic.Some(badCS)},
	})
	if err != nil {
		t.Fatalf("AddURI(bad-cs): %v", err)
	}
	errTask := waitTaskState(t, sched, clk, t2.ID, task.StateError)
	if errTask.ErrorKind != task.ErrorChecksumMismatch {
		t.Fatalf("checksum error kind = %s, want %s", errTask.ErrorKind, task.ErrorChecksumMismatch)
	}
	if err := sched.PatchOptions(ctx, t2.ID, option.TaskOptionsPatch{Checksum: algebraic.SetPatch(goodCS)}); err != nil {
		t.Fatalf("PatchOptions(fix checksum): %v", err)
	}
	if err := sched.Resume(ctx, t2.ID); err != nil {
		t.Fatalf("Resume(retry after error): %v", err)
	}
	waitTaskState(t, sched, clk, t2.ID, task.StateCompleted)
}

func assertLifecycleHooksAndStreams(
	t *testing.T,
	ctx context.Context,
	hooks *sim.SimHookDispatcher,
	bus *events.SystemBus,
	stream *events.OperationStream,
) {
	t.Helper()
	if err := hooks.Flush(ctx); err != nil {
		t.Fatalf("hooks.Flush: %v", err)
	}
	var gotHookKinds []fsm.HookKind
	for _, h := range hooks.DeliveredEvents() {
		gotHookKinds = append(gotHookKinds, h.Hook)
	}
	for _, wantHook := range []fsm.HookKind{fsm.HookStart, fsm.HookComplete, fsm.HookError} {
		if !slices.Contains(gotHookKinds, wantHook) {
			t.Fatalf("expected hook %s in %v", wantHook, gotHookKinds)
		}
	}
	synctest.Wait()
	if bus.Stats().Published == 0 || stream.Stats().Published == 0 {
		t.Fatal("expected SystemBus and OperationStream to publish lifecycle events")
	}
}

func TestScheduler_MaxConcurrentDownloadsAndChangePosition(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true

		targetDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
		globalOpts := option.DefaultGlobalOptions()
		globalOpts.MaxConcurrentDownloads = 2
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(12),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: targetDir,
			GlobalOptions:    algebraic.Some(globalOpts),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		ids := addQueuedBatch(t, ctx, sched, 5)
		waitTaskState(t, sched, clk, ids[0], task.StateActive)
		waitTaskState(t, sched, clk, ids[1], task.StateActive)

		exerciseChangePosition(t, ctx, sched, ids)

		eng.sessionFor(ids[0]).release()
		waitTaskState(t, sched, clk, ids[0], task.StateCompleted)
		waitTaskState(t, sched, clk, ids[4], task.StateActive)

		nextGlobal := globalOpts.Clone()
		nextGlobal.MaxConcurrentDownloads = 4
		if err := sched.ApplyGlobalOptions(ctx, scheduler.GlobalRuntimeSnapshot{
			Options:          nextGlobal,
			DefaultTargetDir: targetDir,
			DuplicatePolicy:  scheduler.DuplicateReject,
		}); err != nil {
			t.Fatalf("ApplyGlobalOptions: %v", err)
		}
		waitTaskState(t, sched, clk, ids[3], task.StateActive)
		waitTaskState(t, sched, clk, ids[2], task.StateActive)

		for _, id := range []task.TaskID{ids[1], ids[4], ids[3], ids[2]} {
			eng.sessionFor(id).release()
			waitTaskState(t, sched, clk, id, task.StateCompleted)
		}
	})
}

func addQueuedBatch(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, n int) []task.TaskID {
	t.Helper()
	ids := make([]task.TaskID, 0, n)
	for i := range n {
		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/file-" + string(rune('a'+i)) + ".bin"},
		})
		if err != nil {
			t.Fatalf("AddURI[%d]: %v", i, err)
		}
		ids = append(ids, tk.ID)
	}
	return ids
}

func exerciseChangePosition(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, ids []task.TaskID) {
	t.Helper()
	if active, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		States: []task.TaskStateKind{task.StateActive},
	}); err != nil || len(active.Items) != 2 {
		t.Fatalf("SearchTasks(active) = (%d, %v), want 2", len(active.Items), err)
	}
	if waiting, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		States: []task.TaskStateKind{task.StatePending, task.StatePaused},
	}); err != nil || len(waiting.Items) != 3 {
		t.Fatalf("SearchTasks(waiting) = (%d, %v), want 3", len(waiting.Items), err)
	}
	if pos, err := sched.MovePosition(ctx, ids[4], 0, scheduler.QueueStart); err != nil || pos != 0 {
		t.Fatalf("MovePosition(Start 0) = (%d, %v)", pos, err)
	}
	if pos, err := sched.MovePosition(ctx, ids[4], 1, scheduler.QueueCurrent); err != nil || pos != 1 {
		t.Fatalf("MovePosition(Current +1) = (%d, %v)", pos, err)
	}
	if pos, err := sched.MovePosition(ctx, ids[2], 0, scheduler.QueueEnd); err != nil || pos != 2 {
		t.Fatalf("MovePosition(End 0) = (%d, %v)", pos, err)
	}
	if _, err := sched.MovePosition(ctx, ids[0], 0, scheduler.QueueStart); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("MovePosition(active) = %v, want ErrIllegalState", err)
	}
	waitingAfter, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		States: []task.TaskStateKind{task.StatePending, task.StatePaused},
	})
	if err != nil || len(waitingAfter.Items) != 3 {
		t.Fatalf("SearchTasks(waitingAfter) = (%+v, %v)", waitingAfter, err)
	}
	if waitingAfter.Items[0].ID != ids[4] || waitingAfter.Items[1].ID != ids[3] || waitingAfter.Items[2].ID != ids[2] {
		t.Fatalf("unexpected waiting order: %v, %v, %v", waitingAfter.Items[0].ID, waitingAfter.Items[1].ID, waitingAfter.Items[2].ID)
	}
}

func TestScheduler_DuplicatePolicies(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, policy := range []scheduler.DuplicatePolicy{
		scheduler.DuplicateReject,
		scheduler.DuplicateSkip,
		scheduler.DuplicateAllow,
	} {
		t.Run(policy.String(), func(t *testing.T) {
			runDuplicatePolicyCase(t, policy)
		})
	}
}

func runDuplicatePolicyCase(t *testing.T, policy scheduler.DuplicatePolicy) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(13),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			DuplicatePolicy:  policy,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		req := scheduler.AddURIRequest{URIs: []string{"https://example.com/same.iso"}}
		t1, err := sched.AddURI(ctx, req)
		if err != nil {
			t.Fatalf("first AddURI: %v", err)
		}
		waitTaskState(t, sched, clk, t1.ID, task.StateActive)

		t2, err := sched.AddURI(ctx, req)
		assertDuplicateOutcome(t, policy, t1, t2, err)
	})
}

func assertDuplicateOutcome(t *testing.T, policy scheduler.DuplicatePolicy, t1, t2 *task.Task, err error) {
	t.Helper()
	switch policy {
	case scheduler.DuplicateReject:
		if !errors.Is(err, scheduler.ErrDuplicateTask) {
			t.Fatalf("DuplicateReject: err = %v, want ErrDuplicateTask", err)
		}
	case scheduler.DuplicateSkip:
		if err != nil || t2.ID != t1.ID {
			t.Fatalf("DuplicateSkip: got (%v, %v), want existing ID %s", t2, err, t1.ID)
		}
	case scheduler.DuplicateAllow:
		if err != nil || t2.ID == t1.ID {
			t.Fatalf("DuplicateAllow: expected distinct new task, got (%v, %v)", t2, err)
		}
	default:
		t.Fatalf("unexpected policy %v", policy)
	}
}

func TestScheduler_LiveOptionsLimiterAndHotSwapURL(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		bus, _ := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 64})
		defer bus.Close()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		globalOpts := option.DefaultGlobalOptions()
		globalOpts.UserAgent = "env-ua"
		globalOpts.MaxTries = 3

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(14),
			Engines:          []ports.ProtocolEngine{eng},
			Bus:              bus,
			DefaultTargetDir: targetDir,
			GlobalOptions:    algebraic.Some(globalOpts),
			DomainResolver: func(uris []string) option.DomainOptions {
				if len(uris) > 0 && uris[0] == "https://fast.example.com/a.bin" {
					return option.DomainOptions{Split: algebraic.Some(32)}
				}
				return option.DomainOptions{}
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://fast.example.com/a.bin"},
			Options: option.TaskOptions{MaxDownloadLimit: algebraic.Some(mustRate(t, 500<<10))},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, tk.ID, task.StateActive)

		assertLayeredAndLiveOptionUpdates(t, ctx, sched, eng, targetDir, globalOpts, tk.ID)
		assertErrorThenHotSwapRetry(t, ctx, sched, eng, clk, tk.ID)
	})
}

func assertLayeredAndLiveOptionUpdates(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	eng *controlledEngine,
	targetDir pathalg.LocalDir,
	baseGlobal option.GlobalOptions,
	id task.TaskID,
) {
	t.Helper()
	eff, err := sched.GetEffectiveOptions(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if eff.UserAgent != "env-ua" || eff.MaxTries != 3 || eff.Split != 32 || eff.MaxDownloadLimit.BytesPerSec() != 500<<10 {
		t.Fatalf("unexpected 4-layer effective options: %+v", eff)
	}
	nextGlobal := baseGlobal.Clone()
	nextGlobal.MaxOverallDownloadLimit = mustRate(t, 4<<20)
	nextGlobal.UserAgent = "dyn-ua"
	nextGlobal.MaxTries = 9
	if err := sched.ApplyGlobalOptions(ctx, scheduler.GlobalRuntimeSnapshot{
		Options:          nextGlobal,
		DefaultTargetDir: targetDir,
		DuplicatePolicy:  scheduler.DuplicateReject,
	}); err != nil {
		t.Fatalf("ApplyGlobalOptions: %v", err)
	}
	if got := sched.GlobalLimiter().Limit(); got != 4<<20 {
		t.Fatalf("GlobalLimiter.Limit() = %d, want %d", got, 4<<20)
	}
	if stat, err := sched.GlobalStat(ctx); err != nil || stat.EffectiveDownloadLimit != 4<<20 {
		t.Fatalf("GlobalStat = (%+v, %v), want EffectiveDownloadLimit=%d", stat, err, 4<<20)
	}
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{
		MaxDownloadLimit: algebraic.SetPatch(option.UnlimitedByteRate()),
	}); err != nil {
		t.Fatalf("PatchOptions: %v", err)
	}
	if eff2, _ := sched.GetEffectiveOptions(ctx, id); !eff2.MaxDownloadLimit.IsUnlimited() ||
		eff2.Split != 32 || eff2.UserAgent != "dyn-ua" || eff2.MaxTries != 9 {
		t.Fatalf("PatchOptions/precedence merge mismatch: %+v", eff2)
	}
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{Out: algebraic.SetPatch("other.bin")}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("PatchOptions(set out on active) = %v, want ErrIllegalState", err)
	}
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{Out: algebraic.ClearPatch[string]()}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("PatchOptions(clear out on active) = %v, want ErrIllegalState", err)
	}

	newURIs := []string{"https://mirror2.example.com/a.bin"}
	if err := sched.UpdateURIs(ctx, id, newURIs); err != nil {
		t.Fatalf("UpdateURIs: %v", err)
	}
	upd, ok := eng.sessionFor(id).lastUpdate()
	gotURIs, hasURIs := upd.URIs.Get()
	if !ok || !hasURIs || !slices.Equal(gotURIs, newURIs) {
		t.Fatalf("Hot-Swap URIs = (%v, %v, %v), want %v", ok, gotURIs, hasURIs, newURIs)
	}
}

func assertErrorThenHotSwapRetry(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	eng *controlledEngine,
	clk *sim.SynctestClock,
	id task.TaskID,
) {
	t.Helper()
	eng.sessionFor(id).triggerError(task.ErrorLinkExpired, ports.ErrLinkExpired)
	waitTaskState(t, sched, clk, id, task.StateError)

	eng.mu.Lock()
	eng.holdStart = false
	eng.mu.Unlock()
	if err := sched.UpdateURIs(ctx, id, []string{"https://fresh-token.example.com/a.bin"}); err != nil {
		t.Fatalf("UpdateURIs on Error task: %v", err)
	}
	if err := sched.Resume(ctx, id); err != nil {
		t.Fatalf("Resume after Hot-Swap: %v", err)
	}
	waitTaskState(t, sched, clk, id, task.StateCompleted)
}

func TestScheduler_NonInterruptibleFinalizingDeferredControl(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 6, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")

		entered, release := installOpenWriteGate(fs)

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		payload := []byte("non-interruptible-finalizing-data")
		httpEng.setPayload("https://example.com/atomic.bin", payload)

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(15),
			Engines:          []ports.ProtocolEngine{httpEng},
			DefaultTargetDir: targetDir,
			DefaultTempDir:   algebraic.Some(tempDir),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/atomic.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		synctest.Wait()

		assertFinalizingRejectsMutations(t, ctx, sched, tk.ID)
		runDeferredRemoveAndVerifyCommit(t, ctx, sched, fs, tempDir, targetDir, tk.ID, release, payload)
	})
}

func installOpenWriteGate(fs *sim.SimScopedFS) (entered <-chan struct{}, release chan struct{}) {
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var once sync.Once
	fs.SetFaultHook(func(op sim.FSOp, _ pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
		if op == sim.FSOpOpenWriteNew {
			once.Do(func() { close(enteredCh) })
			<-releaseCh
		}
		return nil
	})
	return enteredCh, releaseCh
}

func assertFinalizingRejectsMutations(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, id task.TaskID) {
	t.Helper()
	if cur, err := sched.GetTask(ctx, id); err != nil || cur.State != task.StateFinalizing {
		t.Fatalf("expected StateFinalizing while gated, got (%v, %v)", cur, err)
	}
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{MaxTries: algebraic.SetPatch(2)}); !errors.Is(err, scheduler.ErrNotInterruptible) {
		t.Fatalf("PatchOptions during Finalizing = %v, want ErrNotInterruptible", err)
	}
	if err := sched.UpdateURIs(ctx, id, []string{"https://example.com/other.bin"}); !errors.Is(err, scheduler.ErrNotInterruptible) {
		t.Fatalf("UpdateURIs during Finalizing = %v, want ErrNotInterruptible", err)
	}
}

func runDeferredRemoveAndVerifyCommit(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	fs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	id task.TaskID,
	release chan struct{},
	payload []byte,
) {
	t.Helper()
	removeDone := make(chan error, 1)
	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Go(func(c context.Context) error {
		_, rErr := sched.Remove(c, id, scheduler.RemoveOptions{Force: true})
		removeDone <- rErr
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	synctest.Wait()
	select {
	case rErr := <-removeDone:
		t.Fatalf("Remove returned prematurely during Finalizing: %v", rErr)
	default:
	}

	close(release)
	if rErr := <-removeDone; rErr != nil {
		t.Fatalf("deferred Remove failed: %v", rErr)
	}
	if err := n.Wait(); err != nil {
		t.Fatal(err)
	}

	if finalTask, err := sched.GetTask(ctx, id); err != nil || finalTask.State != task.StateRemoved {
		t.Fatalf("expected StateRemoved after deferred Remove, got (%v, %v)", finalTask, err)
	}
	dest := mustDest(t, "atomic.bin", pathalg.LocalPathFlavorPOSIX)
	if got := readFileMust(t, fs, targetDir, dest); !bytes.Equal(got, payload) {
		t.Fatal("target file damaged after deferred Remove during Finalizing")
	}
	partDest, _ := dest.WithSuffix(".part")
	assertFileExists(t, fs, tempDir, partDest, false)
}

func TestScheduler_PeriodicProgressFlush1s(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 7, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true
		eng.steps = 1
		eng.setPayload("https://example.com/progress.bin", make([]byte, 4096))

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(16),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			ProgressFlushInterval: time.Second,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/progress.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, tk.ID, task.StateActive)
		synctest.Wait()

		if live, _ := sched.GetTask(ctx, tk.ID); live.Progress.CompletedLength != 4096 {
			t.Fatalf("live CompletedLength = %d, want 4096", live.Progress.CompletedLength)
		}
		if beforeFlush, _ := repo.GetTask(ctx, tk.ID); beforeFlush.Progress.CompletedLength != 0 {
			t.Fatalf("expected repo CompletedLength = 0 before 1s tick, got %d", beforeFlush.Progress.CompletedLength)
		}

		_ = clk.Sleep(ctx, 1100*time.Millisecond)
		synctest.Wait()

		afterFlush, _ := repo.GetTask(ctx, tk.ID)
		if afterFlush.Progress.CompletedLength != 4096 || afterFlush.Progress.Segments.TotalCovered() != 4096 {
			t.Fatalf("expected flushed repo progress 4096 after 1s tick, got %+v", afterFlush.Progress)
		}
	})
}

func TestScheduler_BTPostFinalizeResumeAndSlotIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 8, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		httpEng.holdStart = true
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)

		globalOpts := option.DefaultGlobalOptions()
		globalOpts.MaxConcurrentDownloads = 1
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(17),
			Engines:          []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			GlobalOptions:    algebraic.Some(globalOpts),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		btTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		})
		if err != nil {
			t.Fatal(err)
		}
		seeding := waitTaskState(t, sched, clk, btTask.ID, task.StateSeeding)
		origCompletedAt, ok := seeding.CompletedAt.Get()
		if !ok {
			t.Fatal("CompletedAt must be set upon entering Seeding")
		}

		httpTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/occupies-slot.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, httpTask.ID, task.StateActive)

		btEng.mu.Lock()
		btEng.holdStart = true
		btEng.mu.Unlock()

		if err := sched.Pause(ctx, btTask.ID, false); err != nil {
			t.Fatalf("Pause(seeding): %v", err)
		}
		if paused, _ := sched.GetTask(ctx, btTask.ID); paused.State != task.StatePaused || paused.CompletedAt.IsNone() {
			t.Fatalf("Paused seeding task state=%s completedAt=%v", paused.State, paused.CompletedAt)
		}
		if err := sched.Resume(ctx, btTask.ID); err != nil {
			t.Fatalf("Resume(seeding): %v", err)
		}
		resumed := waitTaskState(t, sched, clk, btTask.ID, task.StateSeeding)
		if cAt, ok := resumed.CompletedAt.Get(); !ok || !cAt.Equal(origCompletedAt) {
			t.Fatalf("resumed seeding task lost CompletedAt: got %v, want %v", resumed.CompletedAt, origCompletedAt)
		}
		synctest.Wait()
		if peers, err := sched.GetPeers(ctx, btTask.ID); err != nil || len(peers) != 1 {
			t.Fatalf("GetPeers(seeding BT) = (%v, %v), want 1 peer", peers, err)
		}

		btEng.sessionFor(btTask.ID).release()
		waitTaskState(t, sched, clk, btTask.ID, task.StateCompleted)
	})
}

func TestScheduler_Aria2PaginationPurgeAndGracefulShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 9, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		stream, _ := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		defer stream.Close()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(18),
			Engines:          []ports.ProtocolEngine{eng},
			Stream:           stream,
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		doneIDs := completeSequentialTasks(t, ctx, sched, clk, 4)
		assertStoppedPaginationAndPurge(t, ctx, sched, doneIDs)

		eng.mu.Lock()
		eng.holdStart = true
		eng.mu.Unlock()
		activeTk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/active-during-shutdown.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, activeTk.ID, task.StateActive)

		shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := sched.Shutdown(shutCtx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if err := sched.Shutdown(ctx); err != nil {
			t.Fatalf("second Shutdown: %v", err)
		}
		if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/after.bin"}}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Fatalf("AddURI after Shutdown = %v, want ErrSchedulerClosed", err)
		}
	})
}

func completeSequentialTasks(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, clk *sim.SynctestClock, n int) []task.TaskID {
	t.Helper()
	var ids []task.TaskID
	for i := range n {
		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/item-" + string(rune('0'+i)) + ".bin"},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, tk.ID, task.StateCompleted)
		ids = append(ids, tk.ID)
		_ = clk.Sleep(ctx, time.Second)
	}
	return ids
}

func assertStoppedPaginationAndPurge(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, doneIDs []task.TaskID) {
	t.Helper()
	stoppedStates := []task.TaskStateKind{task.StateCompleted, task.StateError, task.StateRemoved}
	if all, err := sched.SearchTasks(ctx, scheduler.TaskFilter{States: stoppedStates, Offset: 0, Limit: 4}); err != nil ||
		all.Total != 4 || len(all.Items) != 4 || all.Items[0].ID != doneIDs[0] || all.Items[3].ID != doneIDs[3] {
		t.Fatalf("SearchTasks(0, 4) mismatch: %+v %v", all, err)
	}
	if fwd, err := sched.SearchTasks(ctx, scheduler.TaskFilter{States: stoppedStates, Offset: 1, Limit: 2}); err != nil ||
		len(fwd.Items) != 2 || fwd.Items[0].ID != doneIDs[1] || fwd.Items[1].ID != doneIDs[2] {
		t.Fatalf("SearchTasks(1, 2) mismatch: %+v %v", fwd, err)
	}
	if oob, err := sched.SearchTasks(ctx, scheduler.TaskFilter{States: stoppedStates, Offset: 99, Limit: 5}); err != nil || len(oob.Items) != 0 {
		t.Fatalf("SearchTasks(99, 5) = (%d, %v), want empty", len(oob.Items), err)
	}
	if _, err := sched.Remove(ctx, doneIDs[0], scheduler.RemoveOptions{OnlyIfStopped: true, Purge: true}); err != nil {
		t.Fatalf("Remove(OnlyIfStopped, Purge): %v", err)
	}
	if purged, err := sched.PurgeStopped(ctx); err != nil || purged != 3 {
		t.Fatalf("PurgeStopped = (%d, %v), want (3, nil)", purged, err)
	}
	if stat, err := sched.GlobalStat(ctx); err != nil || stat.NumStopped != 0 || stat.NumStoppedTotal < 4 {
		t.Fatalf("GlobalStat after purge = (%+v, %v)", stat, err)
	}
}

func TestScheduler_PanicIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.panicOnStart = true

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(19),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		t1, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/panics.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, t1.ID, task.StateError)

		eng.mu.Lock()
		eng.panicOnStart = false
		eng.mu.Unlock()

		t2, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/healthy.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, t2.ID, task.StateCompleted)
	})
}

func TestScheduler_DeferredPauseBTAndCallerCtxCancel(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/bt", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/bt", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")

		entered, release := installOpenWriteGate(fs)

		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(20),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: targetDir,
			DefaultTempDir:   algebraic.Some(tempDir),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		})
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		synctest.Wait()

		cancelCtx, cancel := context.WithCancel(ctx)
		n, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cancelRemoveErr := make(chan error, 1)
		if err := n.Go(func(_ context.Context) error {
			_, rErr := sched.Remove(cancelCtx, tk.ID, scheduler.RemoveOptions{})
			cancelRemoveErr <- rErr
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		cancel()
		if err := <-cancelRemoveErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled deferred Remove = %v, want context.Canceled", err)
		}

		pauseErr := make(chan error, 1)
		if err := n.Go(func(c context.Context) error {
			pauseErr <- sched.Pause(c, tk.ID, false)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		close(release)
		if err := <-pauseErr; err != nil {
			t.Fatalf("deferred Pause on BT task: %v", err)
		}
		if err := n.Wait(); err != nil {
			t.Fatal(err)
		}

		if got, err := sched.GetTask(ctx, tk.ID); err != nil || got.State != task.StatePaused || got.CompletedAt.IsNone() {
			t.Fatalf("expected Paused with CompletedAt set, got (%v, %v)", got, err)
		}
	})
}

func TestScheduler_CancelRemoveAndValidationErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 4, 12, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(21),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		assertAddURIRejections(t, ctx, sched)

		t1, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/cancelme.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, t1.ID, task.StateActive)
		if _, err := sched.Remove(ctx, t1.ID, scheduler.RemoveOptions{OnlyIfStopped: true, Purge: true}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Remove(OnlyIfStopped on active) = %v, want ErrIllegalState", err)
		}
		if _, err := sched.Remove(ctx, t1.ID, scheduler.RemoveOptions{}); err != nil {
			t.Fatalf("Remove(active): %v", err)
		}
		if got, err := sched.GetTask(ctx, t1.ID); err != nil || got.State != task.StateRemoved {
			t.Fatalf("after Remove: got (%v, %v), want StateRemoved", got, err)
		}
		if _, err := sched.Remove(ctx, t1.ID, scheduler.RemoveOptions{}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("second Remove(non-purge) = %v, want ErrIllegalState", err)
		}
		if _, err := sched.Remove(ctx, t1.ID, scheduler.RemoveOptions{OnlyIfStopped: true, Purge: true}); err != nil {
			t.Fatalf("Remove(OnlyIfStopped, Purge on removed): %v", err)
		}
		if _, err := sched.GetTask(ctx, t1.ID); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("GetTask after Remove(Purge) = %v, want ErrNotFound", err)
		}
	})
}

func assertAddURIRejections(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{}); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("empty URIs = %v, want ErrInvalidURI", err)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"ftp://example.com/a"}}); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
		t.Fatalf("unsupported protocol = %v, want ErrUnsupportedProtocol", err)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:    []string{"https://example.com/a"},
		Options: option.TaskOptions{Out: algebraic.Some("../escape.bin")},
	}); !errors.Is(err, scheduler.ErrInvalidPath) {
		t.Fatalf("path traversal Out = %v, want ErrInvalidPath", err)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:    []string{"https://example.com/a"},
		Options: option.TaskOptions{MaxTries: algebraic.Some(-1)},
	}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("negative MaxTries in task options = %v, want ErrInvalidOption", err)
	}
}

func buildMinimalTestTorrent(name string, length int64) []byte {
	const pieceLen = 16384
	numPieces := 0
	if length > 0 {
		numPieces = int((length-1)/pieceLen + 1)
	}
	pieces := strings.Repeat("\xab", numPieces*20)
	info := fmt.Sprintf(
		"d6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces%d:%se",
		length, len(name), name, pieceLen, len(pieces), pieces,
	)
	return []byte("d4:info" + info + "e")
}

func TestScheduler_AddTorrentAndMagnetAutoInfoHashDedupe(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		httpEng.holdStart = true
		validBlob := buildMinimalTestTorrent("linux.iso", 4096)

		assertAddTorrentRejectionsWithoutBT(t, ctx, repo, fs, clk, httpEng, validBlob)

		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(32),
			Engines:          []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			DuplicatePolicy:  scheduler.DuplicateReject,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		assertTorrentAndMagnetDeduplication(t, ctx, sched, validBlob)
	})
}

func assertAddTorrentRejectionsWithoutBT(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	httpEng *controlledEngine,
	validBlob []byte,
) {
	t.Helper()
	schedNoBT := mustNewScheduler(t, scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(31),
		Engines:          []ports.ProtocolEngine{httpEng},
		DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
	})
	defer func() { _ = schedNoBT.Shutdown(ctx) }()

	if _, err := schedNoBT.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: []byte("not-bencode")}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("malformed torrent = %v, want ErrInvalidOption", err)
	}
	if _, err := schedNoBT.AddTorrent(ctx, scheduler.AddTorrentRequest{
		MetaBlob: validBlob,
		URIs:     []string{"ftp://bad-webseed.example/linux.iso"},
	}); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("bad webseed = %v, want ErrInvalidURI", err)
	}
	if _, err := schedNoBT.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: validBlob}); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
		t.Fatalf("AddTorrent without BT engine = %v, want ErrUnsupportedProtocol", err)
	}
}

func assertTorrentAndMagnetDeduplication(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, validBlob []byte) {
	t.Helper()
	meta, err := task.ParseTorrentMeta(validBlob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	added, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
		MetaBlob: validBlob,
		URIs:     []string{"https://seed.example/linux.iso"},
	})
	if err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}
	if added.Protocol != task.ProtocolBitTorrent || added.Name != "linux.iso" || len(added.MetaBlob) != len(validBlob) {
		t.Fatalf("unexpected torrent task: %+v", added)
	}
	if ih, ok := added.InfoHash.Get(); !ok || !ih.Equal(meta.InfoHash) {
		t.Fatalf("torrent InfoHash = (%v, %v), want %v", ih, ok, meta.InfoHash)
	}
	if !slices.Equal(added.URIs, []string{"https://seed.example/linux.iso"}) {
		t.Fatalf("torrent WebSeeds = %v", added.URIs)
	}
	if matches, err := sched.FindByInfoHash(ctx, meta.InfoHash); err != nil || len(matches) != 1 || matches[0].ID != added.ID {
		t.Fatalf("FindByInfoHash = (%+v, %v), want [%s]", matches, err, added.ID)
	}
	if _, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: validBlob}); !errors.Is(err, scheduler.ErrDuplicateTask) {
		t.Fatalf("duplicate torrent = %v, want ErrDuplicateTask", err)
	}
	sameMagnet := "magnet:?xt=urn:btih:" + strings.ToUpper(meta.InfoHash.String()) + "&tr=https://t.example/ann"
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{sameMagnet}}); !errors.Is(err, scheduler.ErrDuplicateTask) {
		t.Fatalf("magnet matching active torrent InfoHash = %v, want ErrDuplicateTask", err)
	}

	const magHex = "0123456789abcdef0123456789abcdef01234567"
	mag1, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:" + magHex + "&tr=https://t1.example"},
	})
	if err != nil {
		t.Fatalf("AddURI(magnet1): %v", err)
	}
	if ih, ok := mag1.InfoHash.Get(); !ok || ih.String() != magHex {
		t.Fatalf("magnet auto-extracted InfoHash = (%q, %v), want %q", ih.String(), ok, magHex)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:" + strings.ToUpper(magHex) + "&tr=https://t2.example"},
	}); !errors.Is(err, scheduler.ErrDuplicateTask) {
		t.Fatalf("duplicate magnet (different case/tracker) = %v, want ErrDuplicateTask", err)
	}
}

func TestScheduler_HookBTCompleteForSeedingAndCompleted(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("FinalizingToSeeding", func(t *testing.T) {
		runHookBTCompleteCase(t, false)
	})
	t.Run("FinalizingToCompleted", func(t *testing.T) {
		runHookBTCompleteCase(t, true)
	})
}

func runHookBTCompleteCase(t *testing.T, seedZero bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		bus, sub, stream, hooks := newEventObservability(t, clk)
		defer sub.Close()
		defer stream.Close()
		defer bus.Close()
		defer func() { _ = hooks.Close() }()

		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.defaultBytes = []byte("bt-hook-payload")

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(33),
			Engines:          []ports.ProtocolEngine{btEng},
			Bus:              bus,
			Hooks:            hooks,
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		var opts option.TaskOptions
		wantState := task.StateSeeding
		if seedZero {
			zeroST, stErr := option.SeedTimeDuration(algebraic.ZeroDuration())
			if stErr != nil {
				t.Fatalf("SeedTimeDuration(0): %v", stErr)
			}
			opts.SeedTime = algebraic.Some(zeroST)
			wantState = task.StateCompleted
		}
		tk, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: buildMinimalTestTorrent("distro.iso", int64(len(btEng.defaultBytes))),
			Options:  opts,
		})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}
		waitTaskState(t, sched, clk, tk.ID, wantState)
		assertHookBTCompleteAndStateEvent(t, ctx, hooks, sub, tk.ID, wantState, seedZero)
	})
}

func assertHookBTCompleteAndStateEvent(
	t *testing.T,
	ctx context.Context,
	hooks *sim.SimHookDispatcher,
	sub *events.SystemSubscription,
	id task.TaskID,
	wantState task.TaskStateKind,
	wantCompleteHook bool,
) {
	t.Helper()
	if err := hooks.Flush(ctx); err != nil {
		t.Fatalf("hooks.Flush: %v", err)
	}
	var gotHooks []fsm.HookKind
	for _, ev := range hooks.DeliveredEvents() {
		if ev.TaskID == id {
			gotHooks = append(gotHooks, ev.Hook)
		}
	}
	if !slices.Contains(gotHooks, fsm.HookBtComplete) {
		t.Fatalf("expected HookBtComplete in %v", gotHooks)
	}
	if wantCompleteHook && !slices.Contains(gotHooks, fsm.HookComplete) {
		t.Fatalf("expected HookComplete alongside HookBtComplete in %v", gotHooks)
	}
	sub.Close()
	for ev, evErr := range sub.All(ctx) {
		if evErr != nil {
			t.Fatalf("sub.All: %v", evErr)
		}
		if sc, isSC := ev.(*events.TaskStateChanged); isSC && sc.TaskID() == id &&
			sc.From() == task.StateFinalizing && sc.To() == wantState {
			return
		}
	}
	t.Fatalf("missing TaskStateChanged(Finalizing -> %s) on SystemBus", wantState)
}

func TestScheduler_PauseAllResumeAllUpdateURIsAndServers(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true

		globalOpts := option.DefaultGlobalOptions()
		globalOpts.MaxConcurrentDownloads = 1
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(34),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			GlobalOptions:    algebraic.Some(globalOpts),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		t1 := mustAddTestURI(t, ctx, sched, "https://m1.example/a.bin", "https://m2.example/a.bin")
		t2 := mustAddTestURI(t, ctx, sched, "https://m1.example/b.bin")
		t3 := mustAddTestURI(t, ctx, sched, "https://m1.example/c.bin")

		waitTaskState(t, sched, clk, t1.ID, task.StateActive)
		if err := sched.Pause(ctx, t3.ID, false); err != nil {
			t.Fatalf("Pause(t3): %v", err)
		}

		assertUpdateURIsAndFallbackServers(t, ctx, sched, eng, t1.ID)
		assertPauseAllAndResumeAllOrdering(t, ctx, sched, clk, t1.ID, t2.ID, t3.ID)
	})
}

func mustAddTestURI(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, uris ...string) *task.Task {
	t.Helper()
	tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: uris})
	if err != nil {
		t.Fatalf("AddURI(%v): %v", uris, err)
	}
	return tk
}

func assertUpdateURIsAndFallbackServers(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	eng *controlledEngine,
	id task.TaskID,
) {
	t.Helper()
	wantURIs := []string{"https://m3.example/a.bin", "https://m2.example/a.bin"}
	if err := sched.UpdateURIs(ctx, id, wantURIs); err != nil {
		t.Fatalf("UpdateURIs: %v", err)
	}
	if got, gErr := sched.GetTask(ctx, id); gErr != nil || !slices.Equal(got.URIs, wantURIs) {
		t.Fatalf("after UpdateURIs URIs = (%v, %v), want %v", got, gErr, wantURIs)
	}
	if upd, ok := eng.sessionFor(id).lastUpdate(); !ok {
		t.Fatal("UpdateURIs did not live-forward SessionUpdate to active session")
	} else if u, hasU := upd.URIs.Get(); !hasU || !slices.Equal(u, wantURIs) {
		t.Fatalf("live SessionUpdate.URIs = (%v, %v), want %v", u, hasU, wantURIs)
	}
	if err := sched.UpdateURIs(ctx, id, nil); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("UpdateURIs removing all HTTP URIs = %v, want ErrInvalidURI", err)
	}
	srvs, err := sched.GetServers(ctx, id)
	if err != nil || len(srvs) != 2 {
		t.Fatalf("GetServers = (%+v, %v), want 2 servers", srvs, err)
	}
	if srvs[0].URI != "https://m3.example/a.bin" || srvs[0].DownloadSpeed != 0 {
		t.Fatalf("unexpected fallback ServerInfo: %+v", srvs[0])
	}
}

func assertPauseAllAndResumeAllOrdering(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
	id1, id2, id3 task.TaskID,
) {
	t.Helper()
	if err := sched.PauseAll(ctx, false); err != nil {
		t.Fatalf("PauseAll: %v", err)
	}
	for _, id := range []task.TaskID{id1, id2, id3} {
		if got, err := sched.GetTask(ctx, id); err != nil || got.State != task.StatePaused {
			t.Fatalf("after PauseAll %s state = (%v, %v), want Paused", id, got, err)
		}
	}
	if err := sched.ResumeAll(ctx); err != nil {
		t.Fatalf("ResumeAll: %v", err)
	}
	waitTaskState(t, sched, clk, id1, task.StateActive)
	if t2Task, err := sched.GetTask(ctx, id2); err != nil || t2Task.State != task.StatePending {
		t.Fatalf("after ResumeAll t2 = (%v, %v), want Pending", t2Task, err)
	}
}

func TestScheduler_AddPausedAndResume(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 64})
		if err != nil {
			t.Fatal(err)
		}
		defer bus.Close()
		sub, err := bus.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(77),
			Engines:          []ports.ProtocolEngine{httpEng, btEng},
			Bus:              bus,
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		httpTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:   []string{"https://example.com/later.bin"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI(Paused): %v", err)
		}
		zeroST, stErr := option.SeedTimeDuration(algebraic.ZeroDuration())
		if stErr != nil {
			t.Fatalf("SeedTimeDuration(0): %v", stErr)
		}
		btTask, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: buildMinimalTestTorrent("later.iso", 4096),
			Options:  option.TaskOptions{SeedTime: algebraic.Some(zeroST)},
			Position: algebraic.Some(0),
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddTorrent(Paused): %v", err)
		}

		assertPausedAddStateAndNoStart(t, ctx, sched, repo, sub, httpEng, btEng, httpTask, btTask)

		if err := sched.Resume(ctx, httpTask.ID); err != nil {
			t.Fatalf("Resume(http): %v", err)
		}
		waitTaskState(t, sched, clk, httpTask.ID, task.StateCompleted)

		if err := sched.Resume(ctx, btTask.ID); err != nil {
			t.Fatalf("Resume(bt): %v", err)
		}
		waitTaskState(t, sched, clk, btTask.ID, task.StateCompleted)
	})
}

func assertPausedAddStateAndNoStart(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	repo *sim.SimTaskRepo,
	sub *events.SystemSubscription,
	httpEng, btEng *controlledEngine,
	httpTask, btTask *task.Task,
) {
	t.Helper()
	if httpTask.State != task.StatePaused || btTask.State != task.StatePaused {
		t.Fatalf("initial states = (%s, %s), want (Paused, Paused)", httpTask.State, btTask.State)
	}
	if httpEng.sessionFor(httpTask.ID) != nil || btEng.sessionFor(btTask.ID) != nil {
		t.Fatal("paused add must not launch protocol sessions")
	}
	for _, id := range []task.TaskID{httpTask.ID, btTask.ID} {
		persisted, err := repo.GetTask(ctx, id)
		if err != nil || persisted.State != task.StatePaused {
			t.Fatalf("repo task %s = (%v, %v), want Paused", id, persisted, err)
		}
	}
	waiting, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		States: []task.TaskStateKind{task.StatePending, task.StatePaused},
	})
	if err != nil || len(waiting.Items) != 2 || waiting.Items[0].ID != btTask.ID || waiting.Items[1].ID != httpTask.ID {
		t.Fatalf("SearchTasks(waiting) = (%+v, %v), want [btTask, httpTask]", waiting, err)
	}
	drainAssertOnlyTaskAddedEvents(t, ctx, sub, 2)
}

func drainAssertOnlyTaskAddedEvents(t *testing.T, ctx context.Context, sub *events.SystemSubscription, wantAdded int) {
	t.Helper()
	sub.Close()
	added := 0
	for ev, err := range sub.All(ctx) {
		if err != nil {
			t.Fatalf("sub.All: %v", err)
		}
		if _, isAdded := ev.(*events.TaskAdded); isAdded {
			added++
			continue
		}
		t.Fatalf("unexpected non-TaskAdded event on paused creation: %T", ev)
	}
	if added != wantAdded {
		t.Fatalf("TaskAdded events = %d, want %d", added, wantAdded)
	}
}
