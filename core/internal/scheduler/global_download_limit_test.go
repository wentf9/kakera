package scheduler_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type downloadLimiterAwareTestEngine struct {
	*controlledEngine
	mu      sync.Mutex
	limiter ports.RateLimiter
	setErr  error
}

var _ ports.GlobalDownloadLimiterAwareEngine = (*downloadLimiterAwareTestEngine)(nil)

func (e *downloadLimiterAwareTestEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.setErr != nil {
		return e.setErr
	}
	e.limiter = lim
	return nil
}

func (e *downloadLimiterAwareTestEngine) attachedLimiter() ports.RateLimiter {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.limiter
}

func TestScheduler_AttachesSharedGlobalDownloadLimiterToExtraEngines(t *testing.T) {
	defer goleak.VerifyNone(t)

	fs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	repo := sim.NewSimTaskRepo()
	clk := sim.NewSynctestClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))

	eng := &downloadLimiterAwareTestEngine{
		controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk),
	}
	targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
	sched, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(42),
		Engines:          []ports.ProtocolEngine{eng},
		DefaultTargetDir: targetDir,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sched.Shutdown(ctx) }()

	lim := eng.attachedLimiter()
	if lim == nil {
		t.Fatal("scheduler.New must attach shared global download limiter to GlobalDownloadLimiterAwareEngine")
	}
	if lim != sched.GlobalLimiter() {
		t.Fatal("attached engine limiter must be the exact same shared Scheduler.GlobalLimiter instance")
	}

	nextGlobal := option.DefaultGlobalOptions()
	nextGlobal.MaxOverallDownloadLimit = mustRate(t, 64<<10)
	if err := sched.ApplyGlobalOptions(ctx, scheduler.GlobalRuntimeSnapshot{
		Options:          nextGlobal,
		DefaultTargetDir: targetDir,
		DuplicatePolicy:  scheduler.DuplicateReject,
	}); err != nil {
		t.Fatalf("ApplyGlobalOptions: %v", err)
	}
	if got := sched.GlobalLimiter().Limit(); got != 64<<10 {
		t.Fatalf("GlobalLimiter().Limit() = %d, want %d", got, 64<<10)
	}
	if err := sched.SetDynamicDownloadLimit(ctx, algebraic.Some(mustRate(t, 32<<10))); err != nil {
		t.Fatalf("SetDynamicDownloadLimit: %v", err)
	}
	if got := sched.GlobalLimiter().Limit(); got != 32<<10 {
		t.Fatalf("GlobalLimiter().Limit() after dynamic override = %d, want %d", got, 32<<10)
	}
	if err := lim.WaitN(ctx, 1024); err != nil {
		t.Fatalf("attached limiter WaitN(1024): %v", err)
	}

	badEng := &downloadLimiterAwareTestEngine{
		controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk),
		setErr:           errors.New("rejected limiter"),
	}
	if _, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(43),
		Engines:          []ports.ProtocolEngine{badEng},
		DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
	}); err == nil {
		t.Fatal("scheduler.New must fail closed when SetGlobalDownloadLimiter returns an error")
	}
}

func TestScheduler_SeedingStateClampsDownloadSpeedToZero(t *testing.T) {
	defer goleak.VerifyNone(t)

	fs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	repo := sim.NewSimTaskRepo()
	clk := sim.NewSynctestClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))

	metaBlob := buildMultiFileTorrentBlob("seed-zero-speed", []struct {
		path    []string
		length  int64
		padding bool
	}{{path: []string{"file.bin"}, length: 16 << 10}})
	sessCh := make(chan *hookableSession, 1)
	btEng := &uploadAwareTestEngine{
		controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk),
		customStart: func(_ context.Context, _ *task.Task, opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
			hs := newHookableSession(opts, cb)
			sessCh <- hs
			return hs, nil
		},
	}

	sched, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(44),
		Engines:          []ports.ProtocolEngine{btEng},
		DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = sched.Shutdown(ctx) }()

	added, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
		MetaBlob: metaBlob,
		Options:  option.TaskOptions{SeedRatio: algebraic.Some(0.0)},
	})
	if err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}

	var sess *hookableSession
	select {
	case sess = <-sessCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for BT session start")
	}

	dest := mustDest(t, "seed-zero-speed/file.bin", pathalg.LocalPathFlavorPOSIX)
	partDest, err := dest.WithSuffix(".part")
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	writeDurableFile(t, fs, added.TargetDir, partDest, make([]byte, 16<<10))
	sess.cb.OnProgress(
		task.TaskProgress{TotalLength: 16 << 10, CompletedLength: 16 << 10},
		task.TaskLiveMetrics{DownloadSpeed: 5_000_000, UploadSpeed: 200_000},
	)
	sess.cb.OnCompleted()

	select {
	case <-sess.finalizedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for BT session finalized into StateSeeding")
	}

	sess.cb.OnProgress(
		task.TaskProgress{TotalLength: 16 << 10, CompletedLength: 16 << 10},
		task.TaskLiveMetrics{DownloadSpeed: 123_456, UploadSpeed: 654_321},
	)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, gErr := sched.GetTask(ctx, added.ID)
		if gErr == nil && got.State == task.StateSeeding && got.Metrics.UploadSpeed == 654_321 {
			if got.Metrics.DownloadSpeed != 0 {
				t.Fatalf("seeding task DownloadSpeed = %d, want 0", got.Metrics.DownloadSpeed)
			}
			stat, sErr := sched.GlobalStat(ctx)
			if sErr != nil {
				t.Fatalf("GlobalStat: %v", sErr)
			}
			if stat.DownloadSpeed != 0 || stat.UploadSpeed != 654_321 {
				t.Fatalf("GlobalStat while seeding = (dl=%d, ul=%d), want (0, 654321)", stat.DownloadSpeed, stat.UploadSpeed)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for seeding progress snapshot")
}
