package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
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
	if scheduler.DuplicatePolicyInvalid.IsValid() || scheduler.PositionHowInvalid.IsValid() {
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
		Options: option.TaskOptionLayer{Checksum: algebraic.Some(goodCS)},
	})
	if err != nil {
		t.Fatalf("AddURI(ok): %v", err)
	}
	done1 := waitTaskState(t, sched, clk, t1.GID, task.StateCompleted)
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
		Options: option.TaskOptionLayer{Checksum: algebraic.Some(badCS)},
	})
	if err != nil {
		t.Fatalf("AddURI(bad-cs): %v", err)
	}
	errTask := waitTaskState(t, sched, clk, t2.GID, task.StateError)
	if errTask.ErrorCode != 32 {
		t.Fatalf("checksum error code = %d, want 32", errTask.ErrorCode)
	}
	if err := sched.ChangeOption(ctx, t2.GID, option.TaskOptionLayer{Checksum: algebraic.Some(goodCS)}); err != nil {
		t.Fatalf("ChangeOption(fix checksum): %v", err)
	}
	if err := sched.Unpause(ctx, t2.GID); err != nil {
		t.Fatalf("Unpause(retry after error): %v", err)
	}
	waitTaskState(t, sched, clk, t2.GID, task.StateCompleted)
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

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(12),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX),
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(2)},
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		gids := addQueuedBatch(t, ctx, sched, 5)
		waitTaskState(t, sched, clk, gids[0], task.StateActive)
		waitTaskState(t, sched, clk, gids[1], task.StateActive)

		exerciseChangePosition(t, ctx, sched, gids)

		eng.sessionFor(gids[0]).release()
		waitTaskState(t, sched, clk, gids[0], task.StateCompleted)
		waitTaskState(t, sched, clk, gids[4], task.StateActive)

		if err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(4)}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}
		waitTaskState(t, sched, clk, gids[3], task.StateActive)
		waitTaskState(t, sched, clk, gids[2], task.StateActive)

		for _, g := range []task.GID{gids[1], gids[4], gids[3], gids[2]} {
			eng.sessionFor(g).release()
			waitTaskState(t, sched, clk, g, task.StateCompleted)
		}
	})
}

func addQueuedBatch(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, n int) []task.GID {
	t.Helper()
	gids := make([]task.GID, 0, n)
	for i := range n {
		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/file-" + string(rune('a'+i)) + ".bin"},
		})
		if err != nil {
			t.Fatalf("AddURI[%d]: %v", i, err)
		}
		gids = append(gids, tk.GID)
	}
	return gids
}

func exerciseChangePosition(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gids []task.GID) {
	t.Helper()
	if active, err := sched.TellActive(ctx); err != nil || len(active) != 2 {
		t.Fatalf("TellActive = (%d, %v), want 2", len(active), err)
	}
	if waiting, err := sched.TellWaiting(ctx, 0, 10); err != nil || len(waiting) != 3 {
		t.Fatalf("TellWaiting = (%d, %v), want 3", len(waiting), err)
	}
	if pos, err := sched.ChangePosition(ctx, gids[4], 0, scheduler.PositionSet); err != nil || pos != 0 {
		t.Fatalf("ChangePosition(SET 0) = (%d, %v)", pos, err)
	}
	if pos, err := sched.ChangePosition(ctx, gids[4], 1, scheduler.PositionCur); err != nil || pos != 1 {
		t.Fatalf("ChangePosition(CUR +1) = (%d, %v)", pos, err)
	}
	if pos, err := sched.ChangePosition(ctx, gids[2], 0, scheduler.PositionEnd); err != nil || pos != 2 {
		t.Fatalf("ChangePosition(END 0) = (%d, %v)", pos, err)
	}
	if _, err := sched.ChangePosition(ctx, gids[0], 0, scheduler.PositionSet); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("ChangePosition(active) = %v, want ErrIllegalState", err)
	}
	waitingAfter, _ := sched.TellWaiting(ctx, 0, 10)
	if !waitingAfter[0].GID.Equal(gids[4]) || !waitingAfter[1].GID.Equal(gids[3]) || !waitingAfter[2].GID.Equal(gids[2]) {
		t.Fatalf("unexpected waiting order: %v, %v, %v", waitingAfter[0].GID, waitingAfter[1].GID, waitingAfter[2].GID)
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
		waitTaskState(t, sched, clk, t1.GID, task.StateActive)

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
		if err != nil || !t2.GID.Equal(t1.GID) {
			t.Fatalf("DuplicateSkip: got (%v, %v), want existing GID %s", t2, err, t1.GID)
		}
	case scheduler.DuplicateAllow:
		if err != nil || t2.GID.Equal(t1.GID) {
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

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(14),
			Engines:          []ports.ProtocolEngine{eng},
			Bus:              bus,
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			StaticLayers: scheduler.StaticLayers{
				YAML:   option.GlobalOptionLayer{UserAgent: algebraic.Some("yaml-ua"), MaxTries: algebraic.Some(3)},
				EnvCLI: option.GlobalOptionLayer{UserAgent: algebraic.Some("env-ua")},
				DomainResolver: func(uris []string) option.TaskOptionLayer {
					if len(uris) > 0 && uris[0] == "https://fast.example.com/a.bin" {
						return option.TaskOptionLayer{Split: algebraic.Some(32)}
					}
					return option.TaskOptionLayer{}
				},
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://fast.example.com/a.bin"},
			Options: option.TaskOptionLayer{MaxDownloadLimit: algebraic.Some(mustRate(t, 500<<10))},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, tk.GID, task.StateActive)

		assertLayeredAndLiveOptionUpdates(t, ctx, sched, eng, tk.GID)
		assertErrorThenHotSwapRetry(t, ctx, sched, eng, clk, tk.GID)
	})
}

func assertLayeredAndLiveOptionUpdates(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	eng *controlledEngine,
	gid task.GID,
) {
	t.Helper()
	eff, err := sched.GetEffectiveOptions(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	if eff.UserAgent != "env-ua" || eff.MaxTries != 3 || eff.Split != 32 || eff.MaxDownloadLimit.BytesPerSec() != 500<<10 {
		t.Fatalf("unexpected 5-layer effective options: %+v", eff)
	}
	if err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 4<<20)),
		UserAgent:               algebraic.Some("dyn-ua"),
		MaxTries:                algebraic.Some(9),
	}); err != nil {
		t.Fatalf("ChangeGlobalOption: %v", err)
	}
	if got := sched.GlobalLimiter().Limit(); got != 4<<20 {
		t.Fatalf("GlobalLimiter.Limit() = %d, want %d", got, 4<<20)
	}
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{
		MaxDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
	}); err != nil {
		t.Fatalf("ChangeOption: %v", err)
	}
	if eff2, _ := sched.GetEffectiveOptions(ctx, gid); !eff2.MaxDownloadLimit.IsUnlimited() ||
		eff2.Split != 32 || eff2.UserAgent != "env-ua" || eff2.MaxTries != 9 {
		t.Fatalf("ChangeOption/precedence merge mismatch (EnvCLI > globalDyn > YAML): %+v", eff2)
	}
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{Out: algebraic.Some("other.bin")}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("ChangeOption(out on active) = %v, want ErrIllegalState", err)
	}

	newURIs := []string{"https://mirror2.example.com/a.bin"}
	if err := sched.UpdateURIs(ctx, gid, newURIs); err != nil {
		t.Fatalf("UpdateURIs: %v", err)
	}
	upd, ok := eng.sessionFor(gid).lastUpdate()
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
	gid task.GID,
) {
	t.Helper()
	eng.sessionFor(gid).triggerError(22, ports.ErrLinkExpired)
	waitTaskState(t, sched, clk, gid, task.StateError)

	eng.mu.Lock()
	eng.holdStart = false
	eng.mu.Unlock()
	if err := sched.UpdateURIs(ctx, gid, []string{"https://fresh-token.example.com/a.bin"}); err != nil {
		t.Fatalf("UpdateURIs on Error task: %v", err)
	}
	if err := sched.Unpause(ctx, gid); err != nil {
		t.Fatalf("Unpause after Hot-Swap: %v", err)
	}
	waitTaskState(t, sched, clk, gid, task.StateCompleted)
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

		assertFinalizingRejectsMutations(t, ctx, sched, tk.GID)
		runDeferredRemoveAndVerifyCommit(t, ctx, sched, fs, tempDir, targetDir, tk.GID, release, payload)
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

func assertFinalizingRejectsMutations(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gid task.GID) {
	t.Helper()
	if cur, err := sched.GetTask(ctx, gid); err != nil || cur.State != task.StateFinalizing {
		t.Fatalf("expected StateFinalizing while gated, got (%v, %v)", cur, err)
	}
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{MaxTries: algebraic.Some(2)}); !errors.Is(err, scheduler.ErrNotInterruptible) {
		t.Fatalf("ChangeOption during Finalizing = %v, want ErrNotInterruptible", err)
	}
	if err := sched.UpdateURIs(ctx, gid, []string{"https://example.com/other.bin"}); !errors.Is(err, scheduler.ErrNotInterruptible) {
		t.Fatalf("UpdateURIs during Finalizing = %v, want ErrNotInterruptible", err)
	}
}

func runDeferredRemoveAndVerifyCommit(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	fs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	gid task.GID,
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
		removeDone <- sched.Remove(c, gid, true)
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

	if finalTask, err := sched.GetTask(ctx, gid); err != nil || finalTask.State != task.StateRemoved {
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
		waitTaskState(t, sched, clk, tk.GID, task.StateActive)
		synctest.Wait()

		if live, _ := sched.GetTask(ctx, tk.GID); live.Progress.CompletedLength != 4096 {
			t.Fatalf("live CompletedLength = %d, want 4096", live.Progress.CompletedLength)
		}
		if beforeFlush, _ := repo.GetTaskByGID(ctx, tk.GID); beforeFlush.Progress.CompletedLength != 0 {
			t.Fatalf("expected repo CompletedLength = 0 before 1s tick, got %d", beforeFlush.Progress.CompletedLength)
		}

		_ = clk.Sleep(ctx, 1100*time.Millisecond)
		synctest.Wait()

		afterFlush, _ := repo.GetTaskByGID(ctx, tk.GID)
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

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(17),
			Engines:          []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)},
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		btTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		})
		if err != nil {
			t.Fatal(err)
		}
		seeding := waitTaskState(t, sched, clk, btTask.GID, task.StateSeeding)
		origCompletedAt, ok := seeding.CompletedAt.Get()
		if !ok {
			t.Fatal("CompletedAt must be set upon entering Seeding")
		}

		httpTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/occupies-slot.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, httpTask.GID, task.StateActive)

		btEng.mu.Lock()
		btEng.holdStart = true
		btEng.mu.Unlock()

		if err := sched.Pause(ctx, btTask.GID, false); err != nil {
			t.Fatalf("Pause(seeding): %v", err)
		}
		if paused, _ := sched.GetTask(ctx, btTask.GID); paused.State != task.StatePaused || paused.CompletedAt.IsNone() {
			t.Fatalf("Paused seeding task state=%s completedAt=%v", paused.State, paused.CompletedAt)
		}
		if err := sched.Unpause(ctx, btTask.GID); err != nil {
			t.Fatalf("Unpause(seeding): %v", err)
		}
		resumed := waitTaskState(t, sched, clk, btTask.GID, task.StateSeeding)
		if cAt, ok := resumed.CompletedAt.Get(); !ok || !cAt.Equal(origCompletedAt) {
			t.Fatalf("resumed seeding task lost CompletedAt: got %v, want %v", resumed.CompletedAt, origCompletedAt)
		}
		synctest.Wait()
		if peers, err := sched.GetPeers(ctx, btTask.GID); err != nil || len(peers) != 1 {
			t.Fatalf("GetPeers(seeding BT) = (%v, %v), want 1 peer", peers, err)
		}

		btEng.sessionFor(btTask.GID).release()
		waitTaskState(t, sched, clk, btTask.GID, task.StateCompleted)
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

		doneGIDs := completeSequentialTasks(t, ctx, sched, clk, 4)
		assertAria2StoppedPaginationAndPurge(t, ctx, sched, doneGIDs)

		eng.mu.Lock()
		eng.holdStart = true
		eng.mu.Unlock()
		activeTk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/active-during-shutdown.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, activeTk.GID, task.StateActive)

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

func completeSequentialTasks(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, clk *sim.SynctestClock, n int) []task.GID {
	t.Helper()
	var gids []task.GID
	for i := range n {
		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/item-" + string(rune('0'+i)) + ".bin"},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, tk.GID, task.StateCompleted)
		gids = append(gids, tk.GID)
		_ = clk.Sleep(ctx, time.Second)
	}
	return gids
}

func assertAria2StoppedPaginationAndPurge(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, doneGIDs []task.GID) {
	t.Helper()
	if all, err := sched.TellStopped(ctx, 0, 4); err != nil || len(all) != 4 ||
		!all[0].GID.Equal(doneGIDs[0]) || !all[3].GID.Equal(doneGIDs[3]) {
		t.Fatalf("TellStopped(0, 4) mismatch: %v %v", all, err)
	}
	if fwd, err := sched.TellStopped(ctx, 1, 2); err != nil || len(fwd) != 2 || !fwd[0].GID.Equal(doneGIDs[1]) || !fwd[1].GID.Equal(doneGIDs[2]) {
		t.Fatalf("TellStopped(1, 2) mismatch: %v %v", fwd, err)
	}
	if rev, err := sched.TellStopped(ctx, -1, 2); err != nil || len(rev) != 2 || !rev[0].GID.Equal(doneGIDs[3]) || !rev[1].GID.Equal(doneGIDs[2]) {
		t.Fatalf("TellStopped(-1, 2) mismatch: %v %v", rev, err)
	}
	if oob, err := sched.TellStopped(ctx, -99, 5); err != nil || len(oob) != 0 {
		t.Fatalf("TellStopped(-99, 5) = (%d, %v), want empty", len(oob), err)
	}
	if err := sched.RemoveDownloadResult(ctx, doneGIDs[0]); err != nil {
		t.Fatalf("RemoveDownloadResult: %v", err)
	}
	if purged, err := sched.PurgeDownloadResult(ctx); err != nil || purged != 3 {
		t.Fatalf("PurgeDownloadResult = (%d, %v), want (3, nil)", purged, err)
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
		waitTaskState(t, sched, clk, t1.GID, task.StateError)

		eng.mu.Lock()
		eng.panicOnStart = false
		eng.mu.Unlock()

		t2, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/healthy.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, sched, clk, t2.GID, task.StateCompleted)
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
			cancelRemoveErr <- sched.Remove(cancelCtx, tk.GID, false)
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
			pauseErr <- sched.Pause(c, tk.GID, false)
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

		if got, err := sched.GetTask(ctx, tk.GID); err != nil || got.State != task.StatePaused || got.CompletedAt.IsNone() {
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
		waitTaskState(t, sched, clk, t1.GID, task.StateActive)
		if err := sched.RemoveDownloadResult(ctx, t1.GID); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("RemoveDownloadResult(active) = %v, want ErrIllegalState", err)
		}
		if err := sched.Cancel(ctx, t1.GID); err != nil {
			t.Fatalf("Cancel(active): %v", err)
		}
		if got, err := sched.GetTask(ctx, t1.GID); err != nil || got.State != task.StateRemoved {
			t.Fatalf("after Cancel: got (%v, %v), want StateRemoved", got, err)
		}
		if err := sched.Cancel(ctx, t1.GID); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("second Cancel = %v, want ErrIllegalState", err)
		}
		if err := sched.RemoveDownloadResult(ctx, t1.GID); err != nil {
			t.Fatalf("RemoveDownloadResult(removed): %v", err)
		}
		if _, err := sched.GetTask(ctx, t1.GID); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("GetTask after RemoveDownloadResult = %v, want ErrNotFound", err)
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
		Options: option.TaskOptionLayer{Out: algebraic.Some("../escape.bin")},
	}); !errors.Is(err, scheduler.ErrInvalidPath) {
		t.Fatalf("path traversal Out = %v, want ErrInvalidPath", err)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:    []string{"https://example.com/a"},
		Options: option.TaskOptionLayer{MaxConcurrentDownloads: algebraic.Some(2)},
	}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("global option in task layer = %v, want ErrInvalidOption", err)
	}
}

func TestPaginateAria2OverflowAndBoundaries(t *testing.T) {
	defer goleak.VerifyNone(t)

	items := []int{10, 20, 30, 40}
	cases := []struct {
		name   string
		items  []int
		offset int
		num    int
		want   []int
	}{
		{name: "positive offset with MaxInt num", items: items, offset: 1, num: math.MaxInt, want: []int{20, 30, 40}},
		{name: "last index with MaxInt num", items: items, offset: 3, num: math.MaxInt, want: []int{40}},
		{name: "zero offset with MaxInt num", items: items, offset: 0, num: math.MaxInt, want: []int{10, 20, 30, 40}},
		{name: "negative offset -1 with MaxInt num", items: items, offset: -1, num: math.MaxInt, want: []int{40, 30, 20, 10}},
		{name: "negative offset -2 with MaxInt num", items: items, offset: -2, num: math.MaxInt, want: []int{30, 20, 10}},
		{name: "MinInt offset returns empty", items: items, offset: math.MinInt, num: 10, want: []int{}},
		{name: "MaxInt offset returns empty", items: items, offset: math.MaxInt, num: math.MaxInt, want: []int{}},
		{name: "negative num returns empty", items: items, offset: 0, num: -5, want: []int{}},
		{name: "MinInt num returns empty", items: items, offset: 0, num: math.MinInt, want: []int{}},
		{name: "empty slice with MaxInt num", items: nil, offset: 1, num: math.MaxInt, want: []int{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := scheduler.PaginateAria2(tc.items, tc.offset, tc.num)
			if got == nil {
				t.Fatalf("PaginateAria2(%v, %d, %d) returned nil, want non-nil slice", tc.items, tc.offset, tc.num)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("PaginateAria2(%v, %d, %d) = %v, want %v", tc.items, tc.offset, tc.num, got, tc.want)
			}
		})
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

		var opts option.TaskOptionLayer
		wantState := task.StateSeeding
		if seedZero {
			opts.SeedTime = algebraic.Some(algebraic.FromStdDuration(0))
			wantState = task.StateCompleted
		}
		tk, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: buildMinimalTestTorrent("distro.iso", int64(len(btEng.defaultBytes))),
			Options:  opts,
		})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}
		waitTaskState(t, sched, clk, tk.GID, wantState)
		assertHookBTCompleteAndStateEvent(t, ctx, hooks, sub, tk.GID, wantState, seedZero)
	})
}

func assertHookBTCompleteAndStateEvent(
	t *testing.T,
	ctx context.Context,
	hooks *sim.SimHookDispatcher,
	sub *events.SystemSubscription,
	gid task.GID,
	wantState task.TaskStateKind,
	wantCompleteHook bool,
) {
	t.Helper()
	if err := hooks.Flush(ctx); err != nil {
		t.Fatalf("hooks.Flush: %v", err)
	}
	var gotHooks []fsm.HookKind
	for _, ev := range hooks.DeliveredEvents() {
		if ev.GID.Equal(gid) {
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
		if sc, isSC := ev.(*events.TaskStateChanged); isSC && sc.GID().Equal(gid) &&
			sc.From() == task.StateFinalizing && sc.To() == wantState {
			return
		}
	}
	t.Fatalf("missing TaskStateChanged(Finalizing -> %s) on SystemBus", wantState)
}

func TestScheduler_PauseAllUnpauseAllChangeURIAndServers(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(34),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)},
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		t1 := mustAddTestURI(t, ctx, sched, "https://m1.example/a.bin", "https://m2.example/a.bin")
		t2 := mustAddTestURI(t, ctx, sched, "https://m1.example/b.bin")
		t3 := mustAddTestURI(t, ctx, sched, "https://m1.example/c.bin")

		waitTaskState(t, sched, clk, t1.GID, task.StateActive)
		if err := sched.Pause(ctx, t3.GID, false); err != nil {
			t.Fatalf("Pause(t3): %v", err)
		}

		assertChangeURIAndFallbackServers(t, ctx, sched, eng, t1.GID)
		assertPauseAllAndUnpauseAllOrdering(t, ctx, sched, clk, t1.GID, t2.GID, t3.GID)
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

func assertChangeURIAndFallbackServers(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	eng *controlledEngine,
	gid task.GID,
) {
	t.Helper()
	delCnt, addCnt, err := sched.ChangeURI(ctx, gid, 1,
		[]string{"https://m1.example/a.bin", "https://absent.example/x"},
		[]string{"https://m3.example/a.bin"},
		algebraic.Some(0),
	)
	if err != nil || delCnt != 1 || addCnt != 1 {
		t.Fatalf("ChangeURI = (%d, %d, %v), want (1, 1, nil)", delCnt, addCnt, err)
	}
	wantURIs := []string{"https://m3.example/a.bin", "https://m2.example/a.bin"}
	if got, gErr := sched.GetTask(ctx, gid); gErr != nil || !slices.Equal(got.URIs, wantURIs) {
		t.Fatalf("after ChangeURI URIs = (%v, %v), want %v", got, gErr, wantURIs)
	}
	if upd, ok := eng.sessionFor(gid).lastUpdate(); !ok {
		t.Fatal("ChangeURI did not live-forward SessionUpdate to active session")
	} else if u, hasU := upd.URIs.Get(); !hasU || !slices.Equal(u, wantURIs) {
		t.Fatalf("live SessionUpdate.URIs = (%v, %v), want %v", u, hasU, wantURIs)
	}
	if _, _, err := sched.ChangeURI(ctx, gid, 0, nil, nil, algebraic.None[int]()); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("ChangeURI(fileIndex=0) = %v, want ErrInvalidOption", err)
	}
	if _, _, err := sched.ChangeURI(ctx, gid, 2, nil, nil, algebraic.None[int]()); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("ChangeURI(fileIndex=2) = %v, want ErrInvalidOption", err)
	}
	if _, _, err := sched.ChangeURI(ctx, gid, 1, wantURIs, nil, algebraic.None[int]()); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("ChangeURI removing all HTTP URIs = %v, want ErrInvalidURI", err)
	}
	srvs, err := sched.GetServers(ctx, gid)
	if err != nil || len(srvs) != 1 || len(srvs[0].Servers) != 2 || srvs[0].Index != 1 {
		t.Fatalf("GetServers = (%+v, %v)", srvs, err)
	}
	if srvs[0].Servers[0].URI != "https://m3.example/a.bin" || srvs[0].Servers[0].DownloadSpeed != 0 {
		t.Fatalf("unexpected fallback ServerInfo: %+v", srvs[0].Servers[0])
	}
}

func assertPauseAllAndUnpauseAllOrdering(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
	g1, g2, g3 task.GID,
) {
	t.Helper()
	if err := sched.PauseAll(ctx, false); err != nil {
		t.Fatalf("PauseAll: %v", err)
	}
	for _, gid := range []task.GID{g1, g2, g3} {
		if got, err := sched.GetTask(ctx, gid); err != nil || got.State != task.StatePaused {
			t.Fatalf("after PauseAll %s state = (%v, %v), want Paused", gid, got, err)
		}
	}
	if err := sched.UnpauseAll(ctx); err != nil {
		t.Fatalf("UnpauseAll: %v", err)
	}
	waitTaskState(t, sched, clk, g1, task.StateActive)
	if g2Task, err := sched.GetTask(ctx, g2); err != nil || g2Task.State != task.StatePending {
		t.Fatalf("after UnpauseAll t2 = (%v, %v), want Pending", g2Task, err)
	}
}

func TestScheduler_AddPausedAndUnpause(t *testing.T) {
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
		btTask, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: buildMinimalTestTorrent("later.iso", 4096),
			Options:  option.TaskOptionLayer{SeedTime: algebraic.Some(algebraic.ZeroDuration())},
			Position: algebraic.Some(0),
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddTorrent(Paused): %v", err)
		}

		assertPausedAddStateAndNoStart(t, ctx, sched, repo, sub, httpEng, btEng, httpTask, btTask)

		if err := sched.Unpause(ctx, httpTask.GID); err != nil {
			t.Fatalf("Unpause(http): %v", err)
		}
		waitTaskState(t, sched, clk, httpTask.GID, task.StateCompleted)

		if err := sched.Unpause(ctx, btTask.GID); err != nil {
			t.Fatalf("Unpause(bt): %v", err)
		}
		waitTaskState(t, sched, clk, btTask.GID, task.StateCompleted)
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
	if httpEng.sessionFor(httpTask.GID) != nil || btEng.sessionFor(btTask.GID) != nil {
		t.Fatal("paused add must not launch protocol sessions")
	}
	for _, gid := range []task.GID{httpTask.GID, btTask.GID} {
		persisted, err := repo.GetTaskByGID(ctx, gid)
		if err != nil || persisted.State != task.StatePaused {
			t.Fatalf("repo task %s = (%v, %v), want Paused", gid, persisted, err)
		}
	}
	waiting, err := sched.TellWaiting(ctx, 0, 10)
	if err != nil || len(waiting) != 2 || !waiting[0].GID.Equal(btTask.GID) || !waiting[1].GID.Equal(httpTask.GID) {
		t.Fatalf("TellWaiting = (%+v, %v), want [btTask, httpTask]", waiting, err)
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
