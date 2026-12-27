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

func drainGlobalOptionEvents(t *testing.T, sub *events.SystemSubscription) []*events.GlobalOptionsChanged {
	t.Helper()
	var out []*events.GlobalOptionsChanged
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		ev, ok, err := sub.Next(ctx)
		cancel()
		if err != nil || !ok {
			return out
		}
		if goc, isGOC := ev.(*events.GlobalOptionsChanged); isGOC {
			out = append(out, goc)
		}
	}
}

func waitGlobalOptionEvents(t *testing.T, sub *events.SystemSubscription, want int) []*events.GlobalOptionsChanged {
	t.Helper()
	var out []*events.GlobalOptionsChanged
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for len(out) < want {
		ev, ok, err := sub.Next(ctx)
		if err != nil || !ok {
			t.Fatalf("got %d GlobalOptionsChanged events, want %d (err=%v ok=%v)", len(out), want, err, ok)
		}
		if goc, isGOC := ev.(*events.GlobalOptionsChanged); isGOC {
			out = append(out, goc)
		}
	}
	return out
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

func mustUpdateStatic(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, upd scheduler.StaticConfigUpdate) {
	t.Helper()
	if err := sched.UpdateStaticConfig(ctx, upd); err != nil {
		t.Fatalf("UpdateStaticConfig: %v", err)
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

func assertSingleEventKeys(t *testing.T, sub *events.SystemSubscription, want []string) {
	t.Helper()
	evs := drainGlobalOptionEvents(t, sub)
	if len(evs) != 1 || !slices.Equal(evs[0].Keys(), want) {
		t.Fatalf("events = %v, want single event with keys %v", evs, want)
	}
}

func assertNoGlobalOptionEvents(t *testing.T, sub *events.SystemSubscription, reason string) {
	t.Helper()
	if evs := drainGlobalOptionEvents(t, sub); len(evs) != 0 {
		t.Fatalf("%s: expected 0 events, got %v", reason, evs)
	}
}

func assertPrecedenceSnapshot(t *testing.T, snap scheduler.GlobalOptionsSnapshot) {
	t.Helper()
	if snap.Defaults.UserAgent != "env-ua" {
		t.Fatalf("UserAgent = %q, want env-ua (EnvCLI wins)", snap.Defaults.UserAgent)
	}
	if snap.Defaults.Split != 8 {
		t.Fatalf("Split = %d, want 8 (globalDyn wins)", snap.Defaults.Split)
	}
	if snap.Defaults.MaxTries != option.DefaultMaxTries {
		t.Fatalf("MaxTries = %d, want %d (removed YAML falls back to builtin)", snap.Defaults.MaxTries, option.DefaultMaxTries)
	}
	if !slices.Equal(snap.Defaults.Header, []string{"X-Init: 2"}) {
		t.Fatalf("Header = %v, want [X-Init: 2]", snap.Defaults.Header)
	}
	wantPass := map[string]string{"keep-opt": "same", "change-opt": "new", "add-opt": "added"}
	for k, wv := range wantPass {
		if snap.Defaults.LegacyPassthrough[k] != wv {
			t.Fatalf("LegacyPassthrough[%q] = %q, want %q", k, snap.Defaults.LegacyPassthrough[k], wv)
		}
	}
	if _, exists := snap.Defaults.LegacyPassthrough["drop-opt"]; exists {
		t.Fatalf("drop-opt should be removed from LegacyPassthrough: %v", snap.Defaults.LegacyPassthrough)
	}
}

func TestScheduler_UpdateStaticConfig_PrecedenceAndRemoval(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 401, func(cfg *scheduler.Config) {
			cfg.StaticLayers = scheduler.StaticLayers{
				EnvCLI: option.GlobalOptionLayer{
					UserAgent: algebraic.Some("env-ua"),
				},
				YAML: option.GlobalOptionLayer{
					UserAgent: algebraic.Some("yaml-ua-1"),
					Split:     algebraic.Some(4),
					MaxTries:  algebraic.Some(2),
					Header:    algebraic.Some([]string{"X-Init: 1"}),
					LegacyPassthrough: map[string]string{
						"keep-opt":   "same",
						"change-opt": "old",
						"drop-opt":   "gone",
					},
				},
				DomainResolver: func(uris []string) option.TaskOptionLayer {
					return option.TaskOptionLayer{Referer: algebraic.Some("https://domain.example/")}
				},
			}
		})
		if err := h.sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			Split: algebraic.Some(8),
		}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}
		_ = drainGlobalOptionEvents(t, h.sub)

		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			YAMLLayer: option.GlobalOptionLayer{
				UserAgent: algebraic.Some("yaml-ua-2"),
				Split:     algebraic.Some(12),
				Header:    algebraic.Some([]string{"X-Init: 2"}),
				LegacyPassthrough: map[string]string{
					"keep-opt":   "same",
					"change-opt": "new",
					"add-opt":    "added",
				},
			},
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		})

		snap, err := h.sched.GetEffectiveGlobalOptions(ctx)
		if err != nil {
			t.Fatalf("GetEffectiveGlobalOptions: %v", err)
		}
		assertPrecedenceSnapshot(t, snap)

		tk := mustAddPausedURI(t, ctx, h.sched, "https://example.com/a.bin")
		eff, err := h.sched.GetEffectiveOptions(ctx, tk.GID)
		if err != nil {
			t.Fatalf("GetEffectiveOptions: %v", err)
		}
		if ref, ok := eff.Referer.Get(); !ok || ref != "https://domain.example/" {
			t.Fatalf("DomainResolver referer = (%q, %v), want https://domain.example/", ref, ok)
		}
		assertSingleEventKeys(t, h.sub, []string{
			"add-opt", "change-opt", "drop-opt",
			option.KeyHeader, option.KeyMaxTries, option.KeySplit, option.KeyUserAgent,
		})
	})
}

func TestScheduler_UpdateStaticConfig_All26GlobalFieldsDiff(t *testing.T) {
	defer goleak.VerifyNone(t)

	if got := len(option.FirstClassKeys()); got != 29 {
		t.Fatalf("FirstClassKeys count = %d, want 29 (26 global + 3 task-only); update diffGlobalOptionLayerKeys", got)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 402, nil)
		selCases := []struct {
			key   string
			apply func(*option.GlobalOptionLayer)
		}{
			{option.KeyDir, func(l *option.GlobalOptionLayer) { l.Dir = algebraic.Some("/dl2") }},
			{option.KeyTempDir, func(l *option.GlobalOptionLayer) { l.TempDir = algebraic.Some("/tmp2") }},
			{option.KeyMaxConnectionPerServer, func(l *option.GlobalOptionLayer) { l.MaxConnectionPerServer = algebraic.Some(4) }},
			{option.KeySplit, func(l *option.GlobalOptionLayer) { l.Split = algebraic.Some(6) }},
			{option.KeyMinSplitSize, func(l *option.GlobalOptionLayer) { l.MinSplitSize = algebraic.Some(mustByteSize(t, 4<<20)) }},
			{option.KeyMaxDownloadLimit, func(l *option.GlobalOptionLayer) { l.MaxDownloadLimit = algebraic.Some(mustRate(t, 1024)) }},
			{option.KeyMaxOverallDownloadLimit, func(l *option.GlobalOptionLayer) { l.MaxOverallDownloadLimit = algebraic.Some(mustRate(t, 2048)) }},
			{option.KeyMaxUploadLimit, func(l *option.GlobalOptionLayer) { l.MaxUploadLimit = algebraic.Some(mustRate(t, 512)) }},
			{option.KeyMaxOverallUploadLimit, func(l *option.GlobalOptionLayer) { l.MaxOverallUploadLimit = algebraic.Some(mustRate(t, 4096)) }},
			{option.KeyMaxConcurrentDownloads, func(l *option.GlobalOptionLayer) { l.MaxConcurrentDownloads = algebraic.Some(3) }},
			{option.KeyHeader, func(l *option.GlobalOptionLayer) { l.Header = algebraic.Some([]string{}) }},
			{option.KeyAllProxy, func(l *option.GlobalOptionLayer) { l.AllProxy = algebraic.Some("http://127.0.0.1:8080") }},
			{option.KeyUserAgent, func(l *option.GlobalOptionLayer) { l.UserAgent = algebraic.Some("custom-ua") }},
			{option.KeyReferer, func(l *option.GlobalOptionLayer) { l.Referer = algebraic.Some("https://ref.example/") }},
			{option.KeySeedRatio, func(l *option.GlobalOptionLayer) { l.SeedRatio = algebraic.Some(2.5) }},
			{option.KeySeedTime, func(l *option.GlobalOptionLayer) { l.SeedTime = algebraic.Some(algebraic.FromStdDuration(time.Minute)) }},
			{option.KeyMaxTries, func(l *option.GlobalOptionLayer) { l.MaxTries = algebraic.Some(9) }},
			{option.KeyRetryWait, func(l *option.GlobalOptionLayer) {
				l.RetryWait = algebraic.Some(algebraic.FromStdDuration(2 * time.Second))
			}},
			{option.KeyTimeout, func(l *option.GlobalOptionLayer) {
				l.Timeout = algebraic.Some(algebraic.FromStdDuration(10 * time.Second))
			}},
			{option.KeyConnectTimeout, func(l *option.GlobalOptionLayer) {
				l.ConnectTimeout = algebraic.Some(algebraic.FromStdDuration(15 * time.Second))
			}},
			{option.KeyLowestSpeedLimit, func(l *option.GlobalOptionLayer) { l.LowestSpeedLimit = algebraic.Some(mustRate(t, 128)) }},
			{option.KeyAutoFileRenaming, func(l *option.GlobalOptionLayer) { l.AutoFileRenaming = algebraic.Some(false) }},
			{option.KeyAllowOverwrite, func(l *option.GlobalOptionLayer) { l.AllowOverwrite = algebraic.Some(true) }},
			{option.KeyContinue, func(l *option.GlobalOptionLayer) { l.Continue = algebraic.Some(false) }},
			{option.KeyCheckCertificate, func(l *option.GlobalOptionLayer) { l.CheckCertificate = algebraic.Some(false) }},
			{option.KeySequentialDownload, func(l *option.GlobalOptionLayer) { l.SequentialDownload = algebraic.Some(true) }},
		}
		if len(selCases) != 26 {
			t.Fatalf("expected 26 global-scope cases, got %d", len(selCases))
		}
		var cur option.GlobalOptionLayer
		for _, tc := range selCases {
			next := cur.Clone()
			tc.apply(&next)
			if err := h.sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
				YAMLLayer:        next,
				DefaultTargetDir: h.targetDir,
				DefaultTempDir:   algebraic.Some(h.tempDir),
				DuplicatePolicy:  scheduler.DuplicateReject,
			}); err != nil {
				t.Fatalf("UpdateStaticConfig(%s): %v", tc.key, err)
			}
			evs := drainGlobalOptionEvents(t, h.sub)
			if len(evs) != 1 || !slices.Equal(evs[0].Keys(), []string{tc.key}) {
				t.Fatalf("field %s: events = %v, want [%s]", tc.key, evs, tc.key)
			}
			cur = next
		}
		cur.LegacyPassthrough = map[string]string{}
		if err := h.sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
			YAMLLayer:        cur,
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		}); err != nil {
			t.Fatalf("UpdateStaticConfig(empty map): %v", err)
		}
		if evs := drainGlobalOptionEvents(t, h.sub); len(evs) != 0 {
			t.Fatalf("expected zero events for nil vs empty passthrough map, got %v", evs)
		}
	})
}

func TestScheduler_UpdateStaticConfig_MaxConcurrentScheduling(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 403, func(cfg *scheduler.Config) {
			cfg.StaticLayers.YAML.MaxConcurrentDownloads = algebraic.Some(1)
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
		waitTaskState(t, h.sched, h.clk, t1.GID, task.StateActive)
		if got, _ := h.sched.GetTask(ctx, t2.GID); got.State != task.StatePending {
			t.Fatalf("t2 state = %s, want Pending", got.State)
		}

		if err := h.sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
			YAMLLayer:        option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(2)},
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		}); err != nil {
			t.Fatalf("UpdateStaticConfig(2): %v", err)
		}
		waitTaskState(t, h.sched, h.clk, t2.GID, task.StateActive)

		if err := h.sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
			YAMLLayer:        option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)},
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		}); err != nil {
			t.Fatalf("UpdateStaticConfig(1): %v", err)
		}
		synctest.Wait()
		active, err := h.sched.TellActive(ctx)
		if err != nil || len(active) != 2 {
			t.Fatalf("TellActive = %d (err=%v), want 2 (no preemption)", len(active), err)
		}

		if err := h.sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			MaxConcurrentDownloads: algebraic.Some(2),
		}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}
		t3, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/3.bin"}})
		if err != nil {
			t.Fatalf("AddURI 3: %v", err)
		}
		if err := h.sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
			YAMLLayer:        option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(5)},
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		}); err != nil {
			t.Fatalf("UpdateStaticConfig(5): %v", err)
		}
		synctest.Wait()
		if got, _ := h.sched.GetTask(ctx, t3.GID); got.State != task.StatePending {
			t.Fatalf("t3 state = %s, want Pending (shadowed by globalDyn)", got.State)
		}
	})
}

func TestScheduler_UpdateStaticConfig_LimitersAndRollback(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 404, func(cfg *scheduler.Config) {
			cfg.StaticLayers.YAML = option.GlobalOptionLayer{
				MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 1000)),
				MaxOverallUploadLimit:   algebraic.Some(mustRate(t, 500)),
				MaxConcurrentDownloads:  algebraic.Some(1),
			}
		})
		_ = drainGlobalOptionEvents(t, h.sub)
		newDir := mustDir(t, "/downloads-new", pathalg.LocalPathFlavorPOSIX)

		boom := errors.New("bt upload limiter failure")
		h.btEng.ulMu.Lock()
		h.btEng.uploadErr = boom
		h.btEng.ulMu.Unlock()

		err := h.sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
			YAMLLayer: option.GlobalOptionLayer{
				MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 9000)),
				MaxOverallUploadLimit:   algebraic.Some(mustRate(t, 7000)),
				MaxConcurrentDownloads:  algebraic.Some(4),
			},
			DefaultTargetDir: newDir,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		if !errors.Is(err, boom) {
			t.Fatalf("UpdateStaticConfig err = %v, want %v", err, boom)
		}
		if got := h.sched.GlobalLimiter().Limit(); got != 1000 {
			t.Fatalf("globalLimiter.Limit() = %d, want 1000 (rolled back)", got)
		}
		httpLimits := h.httpEng.recordedUploadLimits()
		if !slices.Equal(httpLimits, []int64{500, 7000, 500}) {
			t.Fatalf("httpEng uploadLimits = %v, want [500 7000 500]", httpLimits)
		}
		eff, _, err := h.sched.GetGlobalOptions(ctx)
		if err != nil {
			t.Fatalf("GetGlobalOptions: %v", err)
		}
		if eff.MaxOverallDownloadLimit.BytesPerSec() != 1000 ||
			eff.MaxOverallUploadLimit.BytesPerSec() != 500 ||
			eff.MaxConcurrentDownloads != 1 {
			t.Fatalf("effGlobal mutated on rollback: %+v", eff)
		}
		if evs := drainGlobalOptionEvents(t, h.sub); len(evs) != 0 {
			t.Fatalf("expected 0 events on rollback, got %v", evs)
		}

		err = h.sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
			YAMLLayer: option.GlobalOptionLayer{
				MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 2000)),
				MaxOverallUploadLimit:   algebraic.Some(mustRate(t, 500)),
				MaxConcurrentDownloads:  algebraic.Some(1),
			},
			DefaultTargetDir: newDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateReject,
		})
		if err != nil {
			t.Fatalf("UpdateStaticConfig(unchanged upload): %v", err)
		}
		if got := h.sched.GlobalLimiter().Limit(); got != 2000 {
			t.Fatalf("globalLimiter.Limit() = %d, want 2000", got)
		}
		if got := h.httpEng.recordedUploadLimits(); len(got) != 3 {
			t.Fatalf("httpEng uploadLimits len = %d (%v), want 3 (skipped unchanged upload)", len(got), got)
		}
	})
}

func TestScheduler_UpdateStaticConfig_DirsAndDuplicatePolicy(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 405, nil)
		_ = drainGlobalOptionEvents(t, h.sub)

		dir2 := mustDir(t, "/dl-v2", pathalg.LocalPathFlavorPOSIX)
		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			YAMLLayer:        option.GlobalOptionLayer{Dir: algebraic.Some("/yaml-dir")},
			DefaultTargetDir: dir2,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateSkip,
		})
		assertSingleEventKeys(t, h.sub, []string{option.KeyDir, option.KeyTempDir})

		t1 := mustAddPausedURI(t, ctx, h.sched, "https://example.com/x.bin")
		if t1.TargetDir.Raw() != "/yaml-dir" || t1.TempDir.IsSome() {
			t.Fatalf("t1 dirs = (%s, %v), want (/yaml-dir, None)", t1.TargetDir, t1.TempDir)
		}

		assertDuplicateSkipBehavior(t, ctx, h.sched, t1.GID)

		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			YAMLLayer:        option.GlobalOptionLayer{Dir: algebraic.Some("/yaml-dir")},
			DefaultTargetDir: dir2,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		assertNoGlobalOptionEvents(t, h.sub, "DuplicatePolicy-only change")
		if t2 := mustAddPausedURI(t, ctx, h.sched, "https://example.com/x.bin"); t2.GID == t1.GID {
			t.Fatalf("DuplicateAllow reused GID %s", t1.GID)
		}

		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			DefaultTargetDir: dir2,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicatePolicyInvalid,
		})
		if _, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/x.bin"}, Paused: true}); !errors.Is(err, scheduler.ErrDuplicateTask) {
			t.Fatalf("normalized DuplicateReject err = %v, want ErrDuplicateTask", err)
		}
		if t3 := mustAddPausedURI(t, ctx, h.sched, "https://example.com/y.bin"); t3.TargetDir.Raw() != "/dl-v2" {
			t.Fatalf("t3 TargetDir = %s, want /dl-v2", t3.TargetDir)
		}
	})
}

func assertDuplicateSkipBehavior(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, wantURIGID task.GID) {
	t.Helper()
	if dup := mustAddPausedURI(t, ctx, sched, "https://example.com/x.bin"); dup.GID != wantURIGID {
		t.Fatalf("DuplicateSkip URI GID = %s, want %s", dup.GID, wantURIGID)
	}
	torBlob := singleFileTorrent("a.dat", 16384)
	bt1, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: torBlob, Paused: true})
	if err != nil {
		t.Fatalf("AddTorrent bt1: %v", err)
	}
	btDup, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: torBlob, Paused: true})
	if err != nil || btDup.GID != bt1.GID {
		t.Fatalf("AddTorrent DuplicateSkip = (%v, %v), want GID %s", btDup, err, bt1.GID)
	}
}

func TestScheduler_UpdateStaticConfig_ValidationAndLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var zeroDir pathalg.LocalDir
		h := newStaticReloadHarness(t, 406, func(cfg *scheduler.Config) {
			cfg.DefaultTargetDir = zeroDir
		})
		winDir := mustDir(t, `C:\downloads`, pathalg.LocalPathFlavorWindows)
		sel, err := option.ParseFileSelection("1")
		if err != nil {
			t.Fatalf("ParseFileSelection: %v", err)
		}

		cases := []struct {
			name string
			upd  scheduler.StaticConfigUpdate
			want error
		}{
			{"task-only out", scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Out: algebraic.Some("a")}, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidOption},
			{
				"task-only checksum",
				scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Checksum: algebraic.Some(sha256Checksum(t, []byte("x")))}, DefaultTargetDir: h.targetDir},
				scheduler.ErrInvalidOption,
			},
			{"task-only select-file", scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{SelectFile: algebraic.Some(sel)}, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidOption},
			{"out-of-range split", scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Split: algebraic.Some(0)}, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidOption},
			{
				"read-only passthrough",
				scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{LegacyPassthrough: map[string]string{"log-level": "debug"}}, DefaultTargetDir: h.targetDir},
				scheduler.ErrInvalidOption,
			},
			{"relative yaml dir", scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Dir: algebraic.Some("rel/dir")}, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidPath},
			{"traversal yaml dir", scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Dir: algebraic.Some("/a/../b")}, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidPath},
			{"wrong-flavor yaml dir", scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Dir: algebraic.Some(`C:\dl`)}, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidPath},
			{"relative yaml temp-dir", scheduler.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{TempDir: algebraic.Some("rel/tmp")}, DefaultTargetDir: h.targetDir}, scheduler.ErrInvalidPath},
			{"zero DefaultTargetDir", scheduler.StaticConfigUpdate{DefaultTargetDir: zeroDir}, scheduler.ErrInvalidConfig},
			{"wrong-flavor DefaultTargetDir", scheduler.StaticConfigUpdate{DefaultTargetDir: winDir}, scheduler.ErrInvalidConfig},
			{"Some(zero) DefaultTempDir", scheduler.StaticConfigUpdate{DefaultTargetDir: h.targetDir, DefaultTempDir: algebraic.Some(zeroDir)}, scheduler.ErrInvalidConfig},
			{"wrong-flavor DefaultTempDir", scheduler.StaticConfigUpdate{DefaultTargetDir: h.targetDir, DefaultTempDir: algebraic.Some(winDir)}, scheduler.ErrInvalidConfig},
			{"unknown DuplicatePolicy", scheduler.StaticConfigUpdate{DefaultTargetDir: h.targetDir, DuplicatePolicy: scheduler.DuplicatePolicy(99)}, scheduler.ErrInvalidConfig},
		}
		for _, tc := range cases {
			if got := h.sched.UpdateStaticConfig(ctx, tc.upd); !errors.Is(got, tc.want) {
				t.Errorf("%s: err = %v, want %v", tc.name, got, tc.want)
			}
		}
		assertNoGlobalOptionEvents(t, h.sub, "failed updates")

		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			YAMLLayer:        option.GlobalOptionLayer{UserAgent: algebraic.Some("pre-boot-ua")},
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
		})
		assertSingleEventKeys(t, h.sub, []string{option.KeyDir, option.KeyUserAgent})
		if err := h.sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		snap, err := h.sched.GetEffectiveGlobalOptions(ctx)
		if err != nil || snap.Defaults.UserAgent != "pre-boot-ua" {
			t.Fatalf("post-bootstrap snap = (%+v, %v), want pre-boot-ua", snap, err)
		}
		assertFailClosedStaticConfigLifecycle(t, ctx, h.sched, h.targetDir)
	})
}

func assertFailClosedStaticConfigLifecycle(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, targetDir pathalg.LocalDir) {
	t.Helper()
	var zeroSched scheduler.Scheduler
	var nilSched *scheduler.Scheduler
	var nilCtx context.Context
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := zeroSched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("zero sched err = %v", err)
	}
	if err := nilSched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("nil sched err = %v", err)
	}
	if err := sched.UpdateStaticConfig(nilCtx, scheduler.StaticConfigUpdate{}); !errors.Is(err, scheduler.ErrInvalidConfig) {
		t.Fatalf("nil ctx err = %v", err)
	}
	if err := sched.UpdateStaticConfig(canceledCtx, scheduler.StaticConfigUpdate{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v", err)
	}
	if err := sched.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{DefaultTargetDir: targetDir}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("post-shutdown err = %v, want ErrSchedulerClosed", err)
	}
}

func TestScheduler_UpdateStaticConfig_CloneIsolationAndSessionPush(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 407, nil)
		h.httpEng.holdStart = true

		t1, err := h.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/live.bin"}})
		if err != nil {
			t.Fatalf("AddURI t1: %v", err)
		}
		waitTaskState(t, h.sched, h.clk, t1.GID, task.StateActive)
		sess1 := h.httpEng.sessionFor(t1.GID)

		headers := []string{"X-Test: orig"}
		pass := map[string]string{"x-custom": "orig"}
		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			YAMLLayer: option.GlobalOptionLayer{
				Header:            algebraic.Some(headers),
				UserAgent:         algebraic.Some("ua-live"),
				LegacyPassthrough: pass,
			},
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
		})
		headers[0] = "X-Test: mutated"
		pass["x-custom"] = "mutated"
		pass["x-extra"] = "leaked"

		snap, err := h.sched.GetEffectiveGlobalOptions(ctx)
		if err != nil {
			t.Fatalf("GetEffectiveGlobalOptions: %v", err)
		}
		if !slices.Equal(snap.Defaults.Header, []string{"X-Test: orig"}) ||
			snap.Defaults.LegacyPassthrough["x-custom"] != "orig" ||
			len(snap.Defaults.LegacyPassthrough) != 1 {
			t.Fatalf("caller mutation leaked into scheduler: %+v", snap.Defaults)
		}
		if upd, ok := sess1.lastUpdate(); !ok || upd.Options.UserAgent != "ua-live" {
			t.Fatalf("sess1 lastUpdate = (%+v, %v), want ua-live", upd, ok)
		}
		beforeCnt := sess1.updateCount()

		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			YAMLLayer: option.GlobalOptionLayer{
				Header:            algebraic.Some([]string{"X-Test: orig"}),
				UserAgent:         algebraic.Some("ua-live"),
				LegacyPassthrough: map[string]string{"x-custom": "orig"},
			},
			DefaultTargetDir: mustDir(t, "/dl-other", pathalg.LocalPathFlavorPOSIX),
			DefaultTempDir:   algebraic.Some(h.tempDir),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		if got := sess1.updateCount(); got != beforeCnt {
			t.Fatalf("sess1 updateCount = %d, want %d (no push on non-YAML change)", got, beforeCnt)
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
	mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
		YAMLLayer:        option.GlobalOptionLayer{UserAgent: algebraic.Some("ua-inflight")},
		DefaultTargetDir: h.targetDir,
		DefaultTempDir:   algebraic.Some(h.tempDir),
	})
	close(releaseStart)
	waitTaskState(t, h.sched, h.clk, t2.GID, task.StateActive)
	sess2 := h.httpEng.sessionFor(t2.GID)
	if upd, ok := sess2.lastUpdate(); !ok || upd.Options.UserAgent != "ua-inflight" {
		t.Fatalf("sess2 lastUpdate = (%+v, %v), want ua-inflight", upd, ok)
	}
}

func TestScheduler_UpdateStaticConfig_ChunkedEventsAndConcurrency(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newStaticReloadHarness(t, 408, nil)
		_ = drainGlobalOptionEvents(t, h.sub)

		const totalKeys = events.MaxOptionKeys + 44
		pass := make(map[string]string, totalKeys)
		wantAll := make([]string, 0, totalKeys)
		for i := range totalKeys {
			k := fmt.Sprintf("custom-opt-%03d", i)
			pass[k] = "v1"
			wantAll = append(wantAll, k)
		}
		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			YAMLLayer:        option.GlobalOptionLayer{LegacyPassthrough: pass},
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
		})
		addEvs := waitGlobalOptionEvents(t, h.sub, 2)
		if len(addEvs[0].Keys()) != events.MaxOptionKeys || len(addEvs[1].Keys()) != totalKeys-events.MaxOptionKeys {
			t.Fatalf("chunk sizes = [%d, %d], want [%d, %d]", len(addEvs[0].Keys()), len(addEvs[1].Keys()), events.MaxOptionKeys, totalKeys-events.MaxOptionKeys)
		}
		if gotAdd := append(slices.Clone(addEvs[0].Keys()), addEvs[1].Keys()...); !slices.Equal(gotAdd, wantAll) {
			t.Fatalf("add keys mismatch (len=%d)", len(gotAdd))
		}

		mustUpdateStatic(t, ctx, h.sched, scheduler.StaticConfigUpdate{
			DefaultTargetDir: h.targetDir,
			DefaultTempDir:   algebraic.Some(h.tempDir),
		})
		remEvs := waitGlobalOptionEvents(t, h.sub, 2)
		if gotRem := append(slices.Clone(remEvs[0].Keys()), remEvs[1].Keys()...); !slices.Equal(gotRem, wantAll) {
			t.Fatalf("remove keys mismatch (len=%d)", len(gotRem))
		}
		runConcurrentStaticReloadStress(t, ctx, h.sched)
	})
}

func runConcurrentStaticReloadStress(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	dirs := [2]pathalg.LocalDir{
		mustDir(t, "/race-a", pathalg.LocalPathFlavorPOSIX),
		mustDir(t, "/race-b", pathalg.LocalPathFlavorPOSIX),
	}
	err := conc.RunWait(ctx, func(_ context.Context, nursery *conc.Nursery) error {
		for w := range 4 {
			if goErr := nursery.Go(func(wctx context.Context) error {
				return runStaticReloadWorker(wctx, sched, w, dirs)
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent workload failed: %v", err)
	}
}

func runStaticReloadWorker(ctx context.Context, sched *scheduler.Scheduler, worker int, dirs [2]pathalg.LocalDir) error {
	for i := range 10 {
		hdr := []string{fmt.Sprintf("X-W: %d-%d", worker, i)}
		pm := map[string]string{"race-k": fmt.Sprintf("%d", i)}
		err := sched.UpdateStaticConfig(ctx, scheduler.StaticConfigUpdate{
			YAMLLayer: option.GlobalOptionLayer{
				Split:             algebraic.Some(1 + (i % 4)),
				Header:            algebraic.Some(hdr),
				LegacyPassthrough: pm,
			},
			DefaultTargetDir: dirs[(worker+i)%2],
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  scheduler.DuplicateAllow,
		})
		if err != nil {
			return err
		}
		hdr[0] = "X-W: mutated"
		pm["race-k"] = "mutated"
		if _, err := sched.GetEffectiveGlobalOptions(ctx); err != nil {
			return err
		}
		if _, _, err := sched.GetGlobalOptions(ctx); err != nil {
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
