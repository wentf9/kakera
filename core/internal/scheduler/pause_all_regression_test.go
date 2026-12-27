package scheduler_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

func TestScheduler_PauseAllTransientPendingFailureDoesNotStarve(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("ImmediateRescheduleAfterActivePauses", func(t *testing.T) {
		runPauseAllTransientPendingCase(t, false)
	})
	t.Run("RetryTickRescheduleWhenScheduleAlsoFailsTransiently", func(t *testing.T) {
		runPauseAllTransientPendingCase(t, true)
	})
}

func runPauseAllTransientPendingCase(t *testing.T, failFirstSchedule bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)

		eng := &gatingSinkEngine{
			pauseGate: make(chan struct{}),
			pausedSnapshot: task.TaskProgress{
				TotalLength:  131072,
				AcceptRanges: true,
			},
		}
		var releaseOnce sync.Once
		releaseGate := func() { releaseOnce.Do(func() { close(eng.pauseGate) }) }

		globalOpts := option.DefaultGlobalOptions()
		globalOpts.MaxConcurrentDownloads = 1
		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(901),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 50 * time.Millisecond,
			GlobalOptions:         algebraic.Some(globalOpts),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() {
			releaseGate()
			_ = sched.Shutdown(ctx)
			_ = repo.Close()
		}()

		t1 := mustAddTestURI(t, ctx, sched, "https://example.com/first.bin")
		t2 := mustAddTestURI(t, ctx, sched, "https://example.com/second.bin")
		waitTaskState(t, sched, clk, t1.ID, task.StateActive)
		synctest.Wait()

		got2, err := sched.GetTask(ctx, t2.ID)
		if err != nil || got2.State != task.StatePending {
			t.Fatalf("t2 before PauseAll = (%v, %v), want Pending", got2, err)
		}

		transientErr := errors.New("simulated transient repo error")
		var failedPause, failedSchedule atomic.Bool
		repo.SetUpdateTaskHook(func(tk *task.Task) error {
			if tk.ID == t2.ID && tk.State == task.StatePaused && failedPause.CompareAndSwap(false, true) {
				return transientErr
			}
			if failFirstSchedule && tk.ID == t2.ID && tk.State == task.StateResolving && failedSchedule.CompareAndSwap(false, true) {
				return transientErr
			}
			return nil
		})

		pauseErr := sched.PauseAll(ctx, false)
		if !errors.Is(pauseErr, transientErr) {
			t.Fatalf("PauseAll err = %v, want %v", pauseErr, transientErr)
		}

		got1, err := sched.GetTask(ctx, t1.ID)
		if err != nil || got1.State != task.StatePaused {
			t.Fatalf("t1 after PauseAll = (%v, %v), want Paused", got1, err)
		}

		waitTaskState(t, sched, clk, t2.ID, task.StateActive)
		if starts := eng.startCount.Load(); starts != 2 {
			t.Fatalf("engine startCount = %d, want 2 (t1 then t2)", starts)
		}
	})
}
