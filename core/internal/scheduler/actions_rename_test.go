package scheduler_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

func TestScheduler_RenameTask_ValidationAndStates(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, nil)
		defer env.close(t)

		paused := env.seedPersistedTask(t, 1, task.StatePaused, false, []string{"a.bin"}, nil)
		completed := env.seedPersistedTask(t, 2, task.StateCompleted, true, []string{"b.bin"}, nil)
		errTask := env.seedPersistedTask(t, 3, task.StateError, false, []string{"c.bin"}, nil)
		removed := env.seedPersistedTask(t, 4, task.StateRemoved, false, []string{"d.bin"}, nil)
		finalizing := env.seedPersistedTask(t, 5, task.StateFinalizing, false, []string{"e.bin"}, nil)

		assertRenameValidationRejections(t, ctx, env.sched, paused.GID)
		assertRenameAllowedAndForbiddenStates(t, ctx, env, paused, completed, errTask, removed, finalizing)
	})
}

func assertRenameValidationRejections(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, validGID task.GID) {
	t.Helper()
	var zeroGID task.GID
	if _, err := sched.RenameTask(ctx, zeroGID, "ok"); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("invalid gid err = %v, want ErrNotFound", err)
	}
	unknownGID, _ := task.GIDFromTaskID(task.TaskID(999))
	if _, err := sched.RenameTask(ctx, unknownGID, "ok"); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("unknown gid err = %v, want ErrNotFound", err)
	}
	badNames := []string{
		"",
		"   ",
		string([]byte{0xff, 0xfe}),
		"bad\x00name",
		"bad\nname",
		"bad\rname",
		"bad\tname",
		"bad\x7fname",
		strings.Repeat("x", 513),
	}
	for _, bad := range badNames {
		if _, err := sched.RenameTask(ctx, validGID, bad); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("RenameTask(%q) err = %v, want ErrInvalidOption", bad, err)
		}
	}
}

func assertRenameAllowedAndForbiddenStates(
	t *testing.T,
	ctx context.Context,
	env *deleteTestEnv,
	paused, completed, errTask, removed, finalizing *task.Task,
) {
	t.Helper()
	env.clk.Advance(time.Second)
	maxName := strings.Repeat("a", 512)
	got, err := env.sched.RenameTask(ctx, paused.GID, "  "+maxName+"  ")
	if err != nil || got.Name != maxName || !got.UpdatedAt.Equal(env.clk.Now()) {
		t.Fatalf("maxName rename got=%+v err=%v", got, err)
	}
	gotDone, err := env.sched.RenameTask(ctx, completed.GID, "  电影 2026 [1080p]  ")
	if err != nil || gotDone.Name != "电影 2026 [1080p]" {
		t.Fatalf("completed rename got=%+v err=%v", gotDone, err)
	}
	gotErr, err := env.sched.RenameTask(ctx, errTask.GID, "Retry Me")
	if err != nil || gotErr.Name != "Retry Me" {
		t.Fatalf("error rename got=%+v err=%v", gotErr, err)
	}
	if _, err := env.sched.RenameTask(ctx, removed.GID, "nope"); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("removed rename err = %v, want ErrIllegalState", err)
	}
	if _, err := env.sched.RenameTask(ctx, finalizing.GID, "nope"); !errors.Is(err, scheduler.ErrNotInterruptible) {
		t.Fatalf("finalizing rename err = %v, want ErrNotInterruptible", err)
	}
	reloaded, err := env.sched.GetTask(ctx, completed.GID)
	if err != nil || reloaded.Name != "电影 2026 [1080p]" {
		t.Fatalf("reloaded completed = %+v err=%v", reloaded, err)
	}
}

func TestScheduler_RenameTask_ActivePendingDeleteAndClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var stopEntered atomic.Bool
		releaseStop := make(chan struct{})
		eng := &gatedStopEngine{
			proto:       task.ProtocolBitTorrent,
			schemes:     []string{"magnet:"},
			stopEntered: &stopEntered,
			releaseStop: releaseStop,
		}
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, eng)

		active := env.seedPersistedTask(t, 11, task.StatePending, false, []string{"act.bin"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, active.GID, task.StateResolving)
		synctest.Wait()

		renamed, err := env.sched.RenameTask(ctx, active.GID, "Active Display Name")
		if err != nil || renamed.Name != "Active Display Name" {
			t.Fatalf("active rename got=%+v err=%v", renamed, err)
		}

		delDone := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.RemoveWithOptions(c, active.GID, scheduler.RemoveOptions{DeleteFiles: true})
			delDone <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		synctest.Wait()
		if !stopEntered.Load() {
			t.Fatal("expected session stop to be in progress")
		}
		if _, err := env.sched.RenameTask(ctx, active.GID, "Blocked"); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("rename during pendingFileDeletes err = %v, want ErrIllegalState", err)
		}
		close(releaseStop)
		synctest.Wait()
		if err := <-delDone; err != nil {
			t.Fatalf("RemoveWithOptions: %v", err)
		}

		env.close(t)
		if _, err := env.sched.RenameTask(ctx, active.GID, "After Close"); !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Fatalf("closed rename err = %v, want ErrSchedulerClosed", err)
		}
	})
}
