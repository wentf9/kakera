package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type staticReloadHarness struct {
	clk       *sim.SynctestClock
	fs        *sim.SimScopedFS
	repo      *sim.SimTaskRepo
	bus       *events.SystemBus
	sub       *events.SystemSubscription
	httpEng   *uploadAwareTestEngine
	btEng     *uploadAwareTestEngine
	targetDir pathalg.LocalDir
	tempDir   pathalg.LocalDir
	sched     *scheduler.Scheduler
}

func newStaticReloadHarness(t *testing.T, seed uint64, mutate func(*scheduler.Config)) *staticReloadHarness {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 128})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	sub, err := bus.Subscribe()
	if err != nil {
		bus.Close()
		t.Fatalf("Subscribe: %v", err)
	}
	httpEng := &uploadAwareTestEngine{controlledEngine: newControlledEngine(task.ProtocolHTTP, fs, clk)}
	btEng := &uploadAwareTestEngine{controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk)}
	targetDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
	tempDir := mustDir(t, "/tmpdl", pathalg.LocalPathFlavorPOSIX)

	cfg := scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(seed),
		Engines:          []ports.ProtocolEngine{httpEng, btEng},
		Bus:              bus,
		DefaultTargetDir: targetDir,
		DefaultTempDir:   algebraic.Some(tempDir),
		DuplicatePolicy:  scheduler.DuplicateReject,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	sched := mustNewScheduler(t, cfg)
	t.Cleanup(func() {
		_ = sched.Shutdown(context.Background())
		sub.Close()
		bus.Close()
	})
	return &staticReloadHarness{
		clk:       clk,
		fs:        fs,
		repo:      repo,
		bus:       bus,
		sub:       sub,
		httpEng:   httpEng,
		btEng:     btEng,
		targetDir: targetDir,
		tempDir:   tempDir,
		sched:     sched,
	}
}

func mustByteSize(t *testing.T, n int64) option.ByteSize {
	t.Helper()
	sz, err := option.NewByteSize(n)
	if err != nil {
		t.Fatalf("NewByteSize(%d): %v", n, err)
	}
	return sz
}

func mustSeedTimeDur(t *testing.T, d time.Duration) option.SeedTime {
	t.Helper()
	st, err := option.SeedTimeDuration(algebraic.FromStdDuration(d))
	if err != nil {
		t.Fatalf("SeedTimeDuration(%v): %v", d, err)
	}
	return st
}

func drainGlobalConfigEvents(t *testing.T, sub *events.SystemSubscription) ([]*events.GlobalConfigChanged, []*events.GlobalStatUpdated) {
	t.Helper()
	var cfgEvs []*events.GlobalConfigChanged
	var statEvs []*events.GlobalStatUpdated
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		ev, ok, err := sub.Next(ctx)
		cancel()
		if err != nil || !ok {
			return cfgEvs, statEvs
		}
		switch e := ev.(type) {
		case *events.GlobalConfigChanged:
			cfgEvs = append(cfgEvs, e)
		case *events.GlobalStatUpdated:
			statEvs = append(statEvs, e)
		case *events.TaskAdded, *events.TaskStateChanged, *events.TaskProgressUpdated,
			*events.TaskCompleted, *events.TaskErrored, *events.TaskRemoved:
		default:
			t.Fatalf("unexpected event variant %T", ev)
		}
	}
}

func singleFileTorrent(name string, size int64) []byte {
	return buildMultiFileTorrentBlob("bundle", []struct {
		path    []string
		length  int64
		padding bool
	}{{path: []string{name}, length: size}})
}

func (s *controlledSession) updateCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updates)
}

func mustApplyGlobal(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, snap scheduler.GlobalRuntimeSnapshot) {
	t.Helper()
	if err := sched.ApplyGlobalOptions(ctx, snap); err != nil {
		t.Fatalf("ApplyGlobalOptions: %v", err)
	}
}

func mustAddPausedURI(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, uri string) *task.Task {
	t.Helper()
	tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{uri}, Paused: true})
	if err != nil {
		t.Fatalf("AddURI(%s): %v", uri, err)
	}
	return tk
}

func assertSingleConfigEventKeys(t *testing.T, sub *events.SystemSubscription, want []string) {
	t.Helper()
	evs, _ := drainGlobalConfigEvents(t, sub)
	if len(evs) != 1 || !slices.Equal(evs[0].Keys(), want) {
		t.Fatalf("GlobalConfigChanged events = %v, want single event with keys %v", evs, want)
	}
}

func assertNoGlobalConfigEvents(t *testing.T, sub *events.SystemSubscription, reason string) {
	t.Helper()
	if evs, _ := drainGlobalConfigEvents(t, sub); len(evs) != 0 {
		t.Fatalf("%s: expected 0 GlobalConfigChanged events, got %v", reason, evs)
	}
}

func TestScheduler_ApplyGlobalOptions_OneWayPushAndDomainPrecedence(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		initGlobal := option.DefaultGlobalOptions()
		initGlobal.UserAgent = "init-ua"
		initGlobal.Split = 4
		initGlobal.MaxTries = 2
		initGlobal.Header = []string{"X-Init: 1"}

		h := newStaticReloadHarness(t, 401, func(cfg *scheduler.Config) {
			cfg.GlobalOptions = algebraic.Some(initGlobal)
			cfg.DomainResolver = func(uris []string) option.DomainOptions {
				return option.DomainOptions{Referer: algebraic.Some("https://domain.example/")}
			}
		})
		_, _ = drainGlobalConfigEvents(t, h.sub)

		nextGlobal := option.DefaultGlobalOptions()
		nextGlobal.UserAgent = "reloaded-ua"
		nextGlobal.Split = 12
		nextGlobal.Header = []string{"X-Init: 2"}

		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          nextGlobal,
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		})

		snap, err := h.sched.GetGlobalRuntimeSnapshot(ctx)
		if err != nil {
			t.Fatalf("GetGlobalRuntimeSnapshot: %v", err)
		}
		if snap.Options.UserAgent != "reloaded-ua" || snap.Options.Split != 12 ||
			snap.Options.MaxTries != option.DefaultMaxTries ||
			!slices.Equal(snap.Options.Header, []string{"X-Init: 2"}) {
			t.Fatalf("unexpected GlobalRuntimeSnapshot: %+v", snap)
		}

		tk := mustAddPausedURI(t, ctx, h.sched, "https://example.com/a.bin")
		eff, err := h.sched.GetEffectiveOptions(ctx, tk.ID)
		if err != nil {
			t.Fatalf("GetEffectiveOptions: %v", err)
		}
		if eff.Referer != "https://domain.example/" || eff.UserAgent != "reloaded-ua" || eff.Split != 12 {
			t.Fatalf("effective options = %+v", eff)
		}
		assertSingleConfigEventKeys(t, h.sub, []string{
			option.KeyHeader, option.KeyMaxTries, option.KeySplit, option.KeyUserAgent,
		})

		// Re-applying identical snapshot emits zero events.
		mustApplyGlobal(t, ctx, h.sched, snap)
		assertNoGlobalConfigEvents(t, h.sub, "identical snapshot")
	})
}

func TestScheduler_ApplyGlobalOptions_All23GlobalFieldsDiff(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 402, nil)
		_, _ = drainGlobalConfigEvents(t, h.sub)

		cases := []struct {
			key   string
			apply func(*option.GlobalOptions)
		}{
			{option.KeyMaxOverallDownloadLimit, func(g *option.GlobalOptions) { g.MaxOverallDownloadLimit = mustRate(t, 2048) }},
			{option.KeyMaxOverallUploadLimit, func(g *option.GlobalOptions) { g.MaxOverallUploadLimit = mustRate(t, 4096) }},
			{option.KeyMaxConcurrentDownloads, func(g *option.GlobalOptions) { g.MaxConcurrentDownloads = 3 }},
			{option.KeyMaxConnectionPerServer, func(g *option.GlobalOptions) { g.MaxConnectionPerServer = 4 }},
			{option.KeySplit, func(g *option.GlobalOptions) { g.Split = 6 }},
			{option.KeyMinSplitSize, func(g *option.GlobalOptions) { g.MinSplitSize = mustByteSize(t, 4<<20) }},
			{option.KeyMaxDownloadLimit, func(g *option.GlobalOptions) { g.MaxDownloadLimit = mustRate(t, 1024) }},
			{option.KeyMaxUploadLimit, func(g *option.GlobalOptions) { g.MaxUploadLimit = mustRate(t, 512) }},
			{option.KeyHeader, func(g *option.GlobalOptions) { g.Header = []string{"X-Test: 1"} }},
			{option.KeyUserAgent, func(g *option.GlobalOptions) { g.UserAgent = "custom-ua" }},
			{option.KeyReferer, func(g *option.GlobalOptions) { g.Referer = "https://ref.example/" }},
			{option.KeySeedRatio, func(g *option.GlobalOptions) { g.SeedRatio = 2.5 }},
			{option.KeySeedTime, func(g *option.GlobalOptions) { g.SeedTime = mustSeedTimeDur(t, time.Minute) }},
			{option.KeyMaxTries, func(g *option.GlobalOptions) { g.MaxTries = 9 }},
			{option.KeyRetryWait, func(g *option.GlobalOptions) { g.RetryWait = algebraic.FromStdDuration(2 * time.Second) }},
			{option.KeyTimeout, func(g *option.GlobalOptions) { g.Timeout = algebraic.FromStdDuration(10 * time.Second) }},
			{option.KeyConnectTimeout, func(g *option.GlobalOptions) { g.ConnectTimeout = algebraic.FromStdDuration(15 * time.Second) }},
			{option.KeyLowestSpeedLimit, func(g *option.GlobalOptions) { g.LowestSpeedLimit = mustRate(t, 128) }},
			{option.KeyAutoFileRenaming, func(g *option.GlobalOptions) { g.AutoFileRenaming = false }},
			{option.KeyAllowOverwrite, func(g *option.GlobalOptions) { g.AllowOverwrite = true }},
			{option.KeyContinue, func(g *option.GlobalOptions) { g.Continue = false }},
			{option.KeyCheckCertificate, func(g *option.GlobalOptions) { g.CheckCertificate = false }},
			{option.KeySequentialDownload, func(g *option.GlobalOptions) { g.SequentialDownload = true }},
		}
		if len(cases) != 23 {
			t.Fatalf("expected 23 GlobalOptions diff cases, got %d", len(cases))
		}
		cur := option.DefaultGlobalOptions()
		for _, tc := range cases {
			next := cur.Clone()
			tc.apply(&next)
			mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
				Options:          next,
				DefaultTargetDir: h.targetDir,
				DefaultTempDir:   algebraic.Some(h.tempDir),
				DuplicatePolicy:  scheduler.DuplicateReject,
			})
			assertSingleConfigEventKeys(t, h.sub, []string{tc.key})
			cur = next
		}
	})
}

func TestScheduler_SetDynamicDownloadLimit_PersistsAcrossApplyGlobalOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		initGlobal := option.DefaultGlobalOptions()
		initGlobal.MaxOverallDownloadLimit = mustRate(t, 1000)

		h := newStaticReloadHarness(t, 409, func(cfg *scheduler.Config) {
			cfg.GlobalOptions = algebraic.Some(initGlobal)
		})
		_, _ = drainGlobalConfigEvents(t, h.sub)

		if err := h.sched.SetDynamicDownloadLimit(ctx, algebraic.Some(mustRate(t, 500))); err != nil {
			t.Fatalf("SetDynamicDownloadLimit(500): %v", err)
		}
		if got := h.sched.GlobalLimiter().Limit(); got != 500 {
			t.Fatalf("GlobalLimiter.Limit() = %d, want 500", got)
		}
		cfgEvs, statEvs := drainGlobalConfigEvents(t, h.sub)
		if len(cfgEvs) != 0 {
			t.Fatalf("SetDynamicDownloadLimit must not emit GlobalConfigChanged, got %v", cfgEvs)
		}
		if len(statEvs) != 1 || statEvs[0].Stat().EffectiveDownloadLimit != 500 {
			t.Fatalf("SetDynamicDownloadLimit GlobalStatUpdated = %+v, want EffectiveDownloadLimit=500", statEvs)
		}

		// Idempotent SetDynamicDownloadLimit(500) emits no events.
		if err := h.sched.SetDynamicDownloadLimit(ctx, algebraic.Some(mustRate(t, 500))); err != nil {
			t.Fatalf("SetDynamicDownloadLimit(500 repeat): %v", err)
		}
		cfgEvs, statEvs = drainGlobalConfigEvents(t, h.sub)
		if len(cfgEvs) != 0 || len(statEvs) != 0 {
			t.Fatalf("idempotent SetDynamicDownloadLimit emitted events: cfg=%v stat=%v", cfgEvs, statEvs)
		}

		// Changing base MaxOverallDownloadLimit via ApplyGlobalOptions keeps dynamic override active.
		assertDynamicLimitPersistsAcrossApplyAndClear(t, ctx, h, initGlobal)
	})
}

func assertDynamicLimitPersistsAcrossApplyAndClear(t *testing.T, ctx context.Context, h *staticReloadHarness, initGlobal option.GlobalOptions) {
	t.Helper()
	nextGlobal := initGlobal.Clone()
	nextGlobal.MaxOverallDownloadLimit = mustRate(t, 2000)
	mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
		Options:          nextGlobal,
		DefaultTargetDir: h.targetDir,
		DefaultTempDir:   algebraic.Some(h.tempDir),
		DuplicatePolicy:  scheduler.DuplicateReject,
	})
	if got := h.sched.GlobalLimiter().Limit(); got != 500 {
		t.Fatalf("dynamic override lost after ApplyGlobalOptions: got %d, want 500", got)
	}
	if stat, err := h.sched.GlobalStat(ctx); err != nil || stat.EffectiveDownloadLimit != 500 {
		t.Fatalf("GlobalStat = (%+v, %v), want EffectiveDownloadLimit=500", stat, err)
	}
	cfgEvs, statEvs := drainGlobalConfigEvents(t, h.sub)
	if len(cfgEvs) != 1 || !slices.Equal(cfgEvs[0].Keys(), []string{option.KeyMaxOverallDownloadLimit}) {
		t.Fatalf("ApplyGlobalOptions GlobalConfigChanged = %v", cfgEvs)
	}
	if len(statEvs) != 0 {
		t.Fatalf("effective rate unchanged during dynamic override; expected 0 GlobalStatUpdated, got %v", statEvs)
	}

	// Clearing dynamic override restores new base limit (2000) and emits GlobalStatUpdated.
	if err := h.sched.SetDynamicDownloadLimit(ctx, algebraic.None[option.ByteRate]()); err != nil {
		t.Fatalf("SetDynamicDownloadLimit(None): %v", err)
	}
	if got := h.sched.GlobalLimiter().Limit(); got != 2000 {
		t.Fatalf("GlobalLimiter.Limit() after clear = %d, want 2000", got)
	}
	cfgEvs, statEvs = drainGlobalConfigEvents(t, h.sub)
	if len(cfgEvs) != 0 || len(statEvs) != 1 || statEvs[0].Stat().EffectiveDownloadLimit != 2000 {
		t.Fatalf("clear dynamic limit events: cfg=%v stat=%v", cfgEvs, statEvs)
	}
}

func TestScheduler_ApplyGlobalOptions_MaxConcurrentScheduling(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		initGlobal := option.DefaultGlobalOptions()
		initGlobal.MaxConcurrentDownloads = 1
		h := newStaticReloadHarness(t, 403, func(cfg *scheduler.Config) {
			cfg.GlobalOptions = algebraic.Some(initGlobal)
		})
		h.httpEng.holdStart = true

		t1, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/1.bin"}})
		if err != nil {
			t.Fatalf("AddURI 1: %v", err)
		}
		t2, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/2.bin"}})
		if err != nil {
			t.Fatalf("AddURI 2: %v", err)
		}
		waitTaskState(t, h.sched, h.clk, t1.ID, task.StateActive)
		if got, _ := h.sched.GetTask(ctx, t2.ID); got.State != task.StatePending {
			t.Fatalf("t2 state = %s, want Pending", got.State)
		}

		g2 := initGlobal.Clone()
		g2.MaxConcurrentDownloads = 2
		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          g2,
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		})
		waitTaskState(t, h.sched, h.clk, t2.ID, task.StateActive)

		g1 := initGlobal.Clone()
		g1.MaxConcurrentDownloads = 1
		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          g1,
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		})
		synctest.Wait()
		active, err := h.sched.SearchTasks(ctx, scheduler.TaskFilter{States: []task.TaskStateKind{task.StateActive}})
		if err != nil || len(active.Items) != 2 {
			t.Fatalf("SearchTasks(active) = %d (err=%v), want 2 (no preemption)", len(active.Items), err)
		}
	})
}

func TestScheduler_ApplyGlobalOptions_LimitersAndRollback(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		initGlobal := option.DefaultGlobalOptions()
		initGlobal.MaxOverallDownloadLimit = mustRate(t, 1000)
		initGlobal.MaxOverallUploadLimit = mustRate(t, 500)
		initGlobal.MaxConcurrentDownloads = 1

		h := newStaticReloadHarness(t, 404, func(cfg *scheduler.Config) {
			cfg.GlobalOptions = algebraic.Some(initGlobal)
		})
		_, _ = drainGlobalConfigEvents(t, h.sub)
		newDir := mustDir(t, "/downloads-new", pathalg.LocalPathFlavorPOSIX)

		boom := errors.New("bt upload limiter failure")
		h.btEng.ulMu.Lock()
		h.btEng.uploadErr = boom
		h.btEng.ulMu.Unlock()

		failGlobal := initGlobal.Clone()
		failGlobal.MaxOverallDownloadLimit = mustRate(t, 9000)
		failGlobal.MaxOverallUploadLimit = mustRate(t, 7000)
		failGlobal.MaxConcurrentDownloads = 4
		err := h.sched.ApplyGlobalOptions(ctx, scheduler.GlobalRuntimeSnapshot{
			Options:          failGlobal,
			DefaultTargetDir: newDir,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		if !errors.Is(err, boom) {
			t.Fatalf("ApplyGlobalOptions err = %v, want %v", err, boom)
		}
		if got := h.sched.GlobalLimiter().Limit(); got != 1000 {
			t.Fatalf("globalLimiter.Limit() = %d, want 1000 (rolled back)", got)
		}
		httpLimits := h.httpEng.recordedUploadLimits()
		if !slices.Equal(httpLimits, []int64{500, 7000, 500}) {
			t.Fatalf("httpEng uploadLimits = %v, want [500 7000 500]", httpLimits)
		}
		snap, err := h.sched.GetGlobalRuntimeSnapshot(ctx)
		if err != nil {
			t.Fatalf("GetGlobalRuntimeSnapshot: %v", err)
		}
		if snap.Options.MaxOverallDownloadLimit.BytesPerSec() != 1000 ||
			snap.Options.MaxOverallUploadLimit.BytesPerSec() != 500 ||
			snap.Options.MaxConcurrentDownloads != 1 {
			t.Fatalf("globalOpts mutated on rollback: %+v", snap)
		}
		assertNoGlobalConfigEvents(t, h.sub, "rollback")

		okGlobal := initGlobal.Clone()
		okGlobal.MaxOverallDownloadLimit = mustRate(t, 2000)
		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          okGlobal,
			DefaultTargetDir: newDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		})
		if got := h.sched.GlobalLimiter().Limit(); got != 2000 {
			t.Fatalf("globalLimiter.Limit() = %d, want 2000", got)
		}
		if got := h.httpEng.recordedUploadLimits(); len(got) != 3 {
			t.Fatalf("httpEng uploadLimits len = %d (%v), want 3 (skipped unchanged upload)", len(got), got)
		}
	})
}

func TestScheduler_ApplyGlobalOptions_DirsAndDuplicatePolicy(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 405, nil)
		_, _ = drainGlobalConfigEvents(t, h.sub)

		dir2 := mustDir(t, "/dl-v2", pathalg.LocalPathFlavorPOSIX)
		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          option.DefaultGlobalOptions(),
			DefaultTargetDir: dir2,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateSkip,
		})
		assertSingleConfigEventKeys(t, h.sub, []string{option.KeyDir, "duplicate_policy", option.KeyTempDir})

		t1 := mustAddPausedURI(t, ctx, h.sched, "https://example.com/x.bin")
		if t1.TargetDir.Raw() != "/dl-v2" || t1.TempDir.IsSome() {
			t.Fatalf("t1 dirs = (%s, %v), want (/dl-v2, None)", t1.TargetDir, t1.TempDir)
		}

		assertDuplicateSkipBehavior(t, ctx, h.sched, t1.ID)

		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          option.DefaultGlobalOptions(),
			DefaultTargetDir: dir2,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		assertSingleConfigEventKeys(t, h.sub, []string{"duplicate_policy"})
		if t2 := mustAddPausedURI(t, ctx, h.sched, "https://example.com/x.bin"); t2.ID == t1.ID {
			t.Fatalf("DuplicateAllow reused TaskID %s", t1.ID)
		}

		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          option.DefaultGlobalOptions(),
			DefaultTargetDir: dir2,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicatePolicyInvalid,
		})
		if _, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/x.bin"}, Paused: true}); !errors.Is(err, scheduler.ErrDuplicateTask) {
			t.Fatalf("normalized DuplicateReject err = %v, want ErrDuplicateTask", err)
		}
	})
}

func assertDuplicateSkipBehavior(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, wantURIID task.TaskID) {
	t.Helper()
	if dup := mustAddPausedURI(t, ctx, sched, "https://example.com/x.bin"); dup.ID != wantURIID {
		t.Fatalf("DuplicateSkip URI TaskID = %s, want %s", dup.ID, wantURIID)
	}
	torBlob := singleFileTorrent("a.dat", 16384)
	bt1, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: torBlob, Paused: true})
	if err != nil {
		t.Fatalf("AddTorrent bt1: %v", err)
	}
	btDup, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: torBlob, Paused: true})
	if err != nil || btDup.ID != bt1.ID {
		t.Fatalf("AddTorrent DuplicateSkip = (%v, %v), want TaskID %s", btDup, err, bt1.ID)
	}
}

func TestScheduler_ApplyGlobalOptions_ValidationAndLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var zeroDir pathalg.LocalDir
		h := newStaticReloadHarness(t, 406, func(cfg *scheduler.Config) {
			cfg.DefaultTargetDir = zeroDir
		})
		winDir := mustDir(t, `C:\downloads`, pathalg.LocalPathFlavorWindows)
		badSplit := option.DefaultGlobalOptions()
		badSplit.Split = 0

		cases := []struct {
			name string
			snap scheduler.GlobalRuntimeSnapshot
			want error
		}{
			{"zero GlobalOptions", scheduler.GlobalRuntimeSnapshot{DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidOption},
			{"out-of-range split", scheduler.GlobalRuntimeSnapshot{Options: badSplit, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidOption},
			{"zero DefaultTargetDir", scheduler.GlobalRuntimeSnapshot{Options: option.DefaultGlobalOptions(), DefaultTargetDir: zeroDir}, scheduler.ErrInvalidConfig},
			{"wrong-flavor DefaultTargetDir", scheduler.GlobalRuntimeSnapshot{Options: option.DefaultGlobalOptions(), DefaultTargetDir: winDir}, scheduler.ErrInvalidConfig},
			{
				"Some(zero) DefaultTempDir",
				scheduler.GlobalRuntimeSnapshot{
					Options:          option.DefaultGlobalOptions(),
					DefaultTargetDir: h.targetDir,
					DefaultTempDir:   algebraic.Some(zeroDir),
				},
				scheduler.ErrInvalidConfig,
			},
			{
				"wrong-flavor DefaultTempDir",
				scheduler.GlobalRuntimeSnapshot{
					Options:          option.DefaultGlobalOptions(),
					DefaultTargetDir: h.targetDir,
					DefaultTempDir:   algebraic.Some(winDir),
				},
				scheduler.ErrInvalidConfig,
			},
			{
				"unknown DuplicatePolicy",
				scheduler.GlobalRuntimeSnapshot{
					Options:          option.DefaultGlobalOptions(),
					DefaultTargetDir: h.targetDir,
					DuplicatePolicy:  scheduler.DuplicatePolicy(99),
				},
				scheduler.ErrInvalidConfig,
			},
		}
		for _, tc := range cases {
			if got := h.sched.ApplyGlobalOptions(ctx, tc.snap); !errors.Is(got, tc.want) {
				t.Errorf("%s: err = %v, want %v", tc.name, got, tc.want)
			}
		}
		assertNoGlobalConfigEvents(t, h.sub, "failed updates")

		preBoot := option.DefaultGlobalOptions()
		preBoot.UserAgent = "pre-boot-ua"
		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          preBoot,
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
		})
		assertSingleConfigEventKeys(t, h.sub, []string{option.KeyDir, option.KeyUserAgent})
		if err := h.sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		snap, err := h.sched.GetGlobalRuntimeSnapshot(ctx)
		if err != nil || snap.Options.UserAgent != "pre-boot-ua" {
			t.Fatalf("post-bootstrap snap = (%+v, %v), want pre-boot-ua", snap, err)
		}
		assertFailClosedGlobalConfigLifecycle(t, ctx, h.sched, h.targetDir)
	})
}

func assertFailClosedGlobalConfigLifecycle(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, targetDir pathalg.LocalDir) {
	t.Helper()
	var zeroSched scheduler.Scheduler
	var nilSched *scheduler.Scheduler
	var nilCtx context.Context
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	validSnap := scheduler.GlobalRuntimeSnapshot{Options: option.DefaultGlobalOptions(), DefaultTargetDir: targetDir}
	if err := zeroSched.ApplyGlobalOptions(ctx, validSnap); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("zero sched err = %v", err)
	}
	if err := nilSched.ApplyGlobalOptions(ctx, validSnap); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("nil sched err = %v", err)
	}
	if err := sched.ApplyGlobalOptions(nilCtx, validSnap); !errors.Is(err, scheduler.ErrInvalidConfig) {
		t.Fatalf("nil ctx err = %v", err)
	}
	if err := sched.ApplyGlobalOptions(canceledCtx, validSnap); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v", err)
	}
	if err := sched.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := sched.ApplyGlobalOptions(ctx, validSnap); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("post-shutdown ApplyGlobalOptions err = %v, want ErrSchedulerClosed", err)
	}
	if err := sched.SetDynamicDownloadLimit(ctx, algebraic.None[option.ByteRate]()); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("post-shutdown SetDynamicDownloadLimit err = %v, want ErrSchedulerClosed", err)
	}
}

func TestScheduler_ApplyGlobalOptions_CloneIsolationAndSessionPush(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 407, nil)
		h.httpEng.holdStart = true

		t1, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/live.bin"}})
		if err != nil {
			t.Fatalf("AddURI t1: %v", err)
		}
		waitTaskState(t, h.sched, h.clk, t1.ID, task.StateActive)
		sess1 := h.httpEng.sessionFor(t1.ID)

		headers := []string{"X-Test: orig"}
		opts := option.DefaultGlobalOptions()
		opts.Header = headers
		opts.UserAgent = "ua-live"
		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          opts,
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
		})
		headers[0] = "X-Test: mutated"

		snap, err := h.sched.GetGlobalRuntimeSnapshot(ctx)
		if err != nil {
			t.Fatalf("GetGlobalRuntimeSnapshot: %v", err)
		}
		if !slices.Equal(snap.Options.Header, []string{"X-Test: orig"}) {
			t.Fatalf("caller mutation leaked into scheduler: %+v", snap.Options)
		}
		if upd, ok := sess1.lastUpdate(); !ok || upd.Options.UserAgent != "ua-live" {
			t.Fatalf("sess1 lastUpdate = (%+v, %v), want ua-live", upd, ok)
		}
		beforeCnt := sess1.updateCount()

		// Non-option changes (dir/policy only) must not push redundant session updates.
		mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
			Options:          snap.Options,
			DefaultTargetDir: mustDir(t, "/dl-other", pathalg.LocalPathFlavorPOSIX),
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		if got := sess1.updateCount(); got != beforeCnt {
			t.Fatalf("sess1 updateCount = %d, want %d (no push on non-option change)", got, beforeCnt)
		}
		assertInFlightSessionPendingUpdate(t, ctx, h)
	})
}

func assertInFlightSessionPendingUpdate(t *testing.T, ctx context.Context, h *staticReloadHarness) {
	t.Helper()
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	var once sync.Once
	h.httpEng.customStart = func(sctx context.Context, tk *task.Task, opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
		if tk.URIs[0] == "https://example.com/inflight.bin" {
			once.Do(func() { close(startEntered) })
			<-releaseStart
		}
		return h.httpEng.controlledEngine.Start(sctx, tk, opts, cb)
	}
	t2, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/inflight.bin"}})
	if err != nil {
		t.Fatalf("AddURI t2: %v", err)
	}
	<-startEntered
	opts := option.DefaultGlobalOptions()
	opts.UserAgent = "ua-inflight"
	mustApplyGlobal(t, ctx, h.sched, scheduler.GlobalRuntimeSnapshot{
		Options:          opts,
		DefaultTargetDir: h.targetDir,
		DefaultTempDir:   algebraic.Some(h.tempDir),
	})
	close(releaseStart)
	waitTaskState(t, h.sched, h.clk, t2.ID, task.StateActive)
	sess2 := h.httpEng.sessionFor(t2.ID)
	if upd, ok := sess2.lastUpdate(); !ok || upd.Options.UserAgent != "ua-inflight" {
		t.Fatalf("sess2 lastUpdate = (%+v, %v), want ua-inflight", upd, ok)
	}
}

func TestScheduler_ApplyGlobalOptions_ConcurrentStress(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 408, nil)
		dirs := [2]pathalg.LocalDir{
			mustDir(t, "/race-a", pathalg.LocalPathFlavorPOSIX),
			mustDir(t, "/race-b", pathalg.LocalPathFlavorPOSIX),
		}
		err := conc.RunWait(ctx, func(_ context.Context, nursery *conc.Nursery) error {
			for w := range 4 {
				if goErr := nursery.Go(func(wctx context.Context) error {
					return runGlobalReloadWorker(wctx, h.sched, w, dirs)
				}); goErr != nil {
					return goErr
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("concurrent workload failed: %v", err)
		}
	})
}

func runGlobalReloadWorker(ctx context.Context, sched *scheduler.Scheduler, worker int, dirs [2]pathalg.LocalDir) error {
	for i := range 10 {
		hdr := []string{fmt.Sprintf("X-W: %d-%d", worker, i)}
		opts := option.DefaultGlobalOptions()
		opts.Split = 1 + (i % 4)
		opts.Header = hdr
		err := sched.ApplyGlobalOptions(ctx, scheduler.GlobalRuntimeSnapshot{
			Options:          opts,
			DefaultTargetDir: dirs[(worker+i)%2],
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		if err != nil {
			return err
		}
		hdr[0] = "X-W: mutated"
		if i%2 == 0 {
			rate, _ := option.NewByteRate(int64(1024 * (i + 1)))
			if err := sched.SetDynamicDownloadLimit(ctx, algebraic.Some(rate)); err != nil {
				return err
			}
		} else {
			if err := sched.SetDynamicDownloadLimit(ctx, algebraic.None[option.ByteRate]()); err != nil {
				return err
			}
		}
		if _, err := sched.GetGlobalRuntimeSnapshot(ctx); err != nil {
			return err
		}
		if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:   []string{fmt.Sprintf("https://example.com/r-%d-%d.bin", worker, i)},
			Paused: true,
		}); err != nil {
			return err
		}
	}
	return nil
}
