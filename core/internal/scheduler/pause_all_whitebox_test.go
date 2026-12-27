package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func setBridgeProgress(b *sessionBridge, snap task.TaskProgress, metrics task.TaskLiveMetrics) {
	b.mu.Lock()
	b.latestProg = snap.Clone()
	b.latestMetrics = metrics.Clone()
	b.hasProgress = true
	b.mu.Unlock()
}

func newPauseAllWhiteboxUnit(t *testing.T, s *Scheduler) *Scheduler {
	t.Helper()
	globalOpts := s.globalOpts.Clone()
	globalOpts.MaxConcurrentDownloads = 1
	return &Scheduler{
		cfg:           s.cfg,
		actor:         s.actor,
		workerNursery: s.workerNursery,
		runCtx:        s.runCtx,
		globalOpts:    globalOpts,
		tasks:         make(map[task.TaskID]*taskEntry),
		taskDrains:    make(map[task.TaskID]*taskDrainState),
	}
}

func TestScheduler_HandlePauseAllSessionlessActiveNoStarvation(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("ImmediateSchedule", func(t *testing.T) {
		runHandlePauseAllSessionlessCase(t, false, task.StateResolving, false)
	})
	t.Run("ArmsRetryPendingOnScheduleError", func(t *testing.T) {
		runHandlePauseAllSessionlessCase(t, true, task.StatePending, true)
	})
}

func runHandlePauseAllSessionlessCase(
	t *testing.T,
	failFirstSchedule bool,
	wantState2 task.TaskStateKind,
	wantRetryPending bool,
) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		unit := newPauseAllWhiteboxUnit(t, s)
		e1 := seedWhiteboxEntry(t, unit, repo, 8101, task.StateActive, 0)
		e1.task.QueueOrder = 1
		e2 := seedWhiteboxEntry(t, unit, repo, 8102, task.StatePending, 0)
		e2.task.QueueOrder = 2

		transientErr := errors.New("transient db write error")
		var calls atomic.Int32
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op != sim.RepoOpUpdateTask {
				return nil
			}
			n := calls.Add(1)
			if n == 1 || (failFirstSchedule && n == 3) {
				return transientErr
			}
			return nil
		})

		err := unit.handlePauseAll(ctrlPauseAll{ctx: ctx, force: false})
		if !errors.Is(err, transientErr) {
			t.Fatalf("handlePauseAll err = %v, want %v", err, transientErr)
		}
		if e1.task.State != task.StatePaused {
			t.Fatalf("e1 state = %s, want paused", e1.task.State)
		}
		if e2.task.State != wantState2 {
			t.Fatalf("e2 state = %s, want %s", e2.task.State, wantState2)
		}
		if unit.scheduleRetryPending != wantRetryPending {
			t.Fatalf("scheduleRetryPending = %v, want %v", unit.scheduleRetryPending, wantRetryPending)
		}
	})
}

func TestScheduler_StateVerifyingSessionCallbackGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		unit := newPauseAllWhiteboxUnit(t, s)
		staleSnap := task.TaskProgress{TotalLength: 1000, CompletedLength: 123}
		staleMetrics := task.TaskLiveMetrics{DownloadSpeed: 999}
		entry := seedVerifyingGuardEntry(t, unit, repo, 8201, 2)
		bridge := &sessionBridge{sched: unit, taskID: entry.task.ID, gen: 1, sessionCtx: unit.runCtx}

		assertVerifyingIgnoresMetadataProgressAndCompleted(t, unit, entry, bridge, staleSnap, staleMetrics)
		assertFinalizingIgnoresProgress(t, unit, repo, staleSnap, staleMetrics)
		assertVerifyingSessionErrorPreservesProgress(t, unit, repo, entry, bridge, staleSnap, staleMetrics)
	})
}

func seedVerifyingGuardEntry(t *testing.T, unit *Scheduler, repo *sim.SimTaskRepo, id task.TaskID, verifyGen uint64) *taskEntry {
	t.Helper()
	entry := seedWhiteboxEntry(t, unit, repo, id, task.StateVerifying, 1000)
	entry.activeSessionGen = 1
	entry.lastSessionGen = 1
	entry.activeVerifyGen = verifyGen
	entry.task.Metrics.VerifiedLength = 512
	entry.dirtyProgress = false
	return entry
}

func assertVerifyingIgnoresMetadataProgressAndCompleted(
	t *testing.T,
	unit *Scheduler,
	entry *taskEntry,
	bridge *sessionBridge,
	staleSnap task.TaskProgress,
	staleMetrics task.TaskLiveMetrics,
) {
	t.Helper()
	rel, _ := pathalg.ParseLocalRootedDestFor("clobbered.bin", pathalg.LocalPathFlavorPOSIX)
	metaErr := unit.handleSessionMetadata(ctrlSessionMetadata{
		id:  entry.task.ID,
		gen: 1,
		meta: ports.ResolvedMetadata{
			Name:          "clobbered.bin",
			TotalLength:   500,
			Files:         []task.TaskFile{{Index: 0, RelPath: rel, Length: 500, Selected: true}},
			ResetProgress: true,
		},
	})
	if !errors.Is(metaErr, ErrIllegalState) {
		t.Fatalf("handleSessionMetadata in StateVerifying = %v, want ErrIllegalState", metaErr)
	}
	if entry.task.Name != "wb.bin" || entry.task.Progress.CompletedLength != 1000 || entry.task.Metrics.VerifiedLength != 512 {
		t.Fatalf("handleSessionMetadata mutated verifying task: name=%q completed=%d verified=%d",
			entry.task.Name, entry.task.Progress.CompletedLength, entry.task.Metrics.VerifiedLength)
	}

	setBridgeProgress(bridge, staleSnap, staleMetrics)
	unit.handleSessionProgress(ctrlSessionProgress{id: entry.task.ID, gen: 1, bridge: bridge})
	if entry.task.Progress.CompletedLength != 1000 || entry.task.Metrics.VerifiedLength != 512 || entry.dirtyProgress {
		t.Fatalf("handleSessionProgress mutated StateVerifying: completed=%d verified=%d dirty=%v",
			entry.task.Progress.CompletedLength, entry.task.Metrics.VerifiedLength, entry.dirtyProgress)
	}

	setBridgeProgress(bridge, staleSnap, staleMetrics)
	unit.handleSessionCompleted(ctrlSessionCompleted{id: entry.task.ID, gen: 1, bridge: bridge})
	if entry.task.State != task.StateVerifying || entry.task.Progress.CompletedLength != 1000 ||
		entry.task.Metrics.VerifiedLength != 512 || entry.dirtyProgress {
		t.Fatalf("handleSessionCompleted mutated StateVerifying: state=%s completed=%d verified=%d dirty=%v",
			entry.task.State, entry.task.Progress.CompletedLength, entry.task.Metrics.VerifiedLength, entry.dirtyProgress)
	}
}

func assertFinalizingIgnoresProgress(t *testing.T, unit *Scheduler, repo *sim.SimTaskRepo, staleSnap task.TaskProgress, staleMetrics task.TaskLiveMetrics) {
	t.Helper()
	finEntry := seedWhiteboxEntry(t, unit, repo, 8202, task.StateFinalizing, 1000)
	finEntry.activeSessionGen = 1
	finEntry.lastSessionGen = 1
	finEntry.dirtyProgress = false
	finBridge := &sessionBridge{sched: unit, taskID: finEntry.task.ID, gen: 1, sessionCtx: unit.runCtx}
	setBridgeProgress(finBridge, staleSnap, staleMetrics)
	unit.handleSessionProgress(ctrlSessionProgress{id: finEntry.task.ID, gen: 1, bridge: finBridge})
	if finEntry.task.Progress.CompletedLength != 1000 || finEntry.dirtyProgress {
		t.Fatalf("handleSessionProgress mutated StateFinalizing: completed=%d dirty=%v",
			finEntry.task.Progress.CompletedLength, finEntry.dirtyProgress)
	}
}

func assertVerifyingSessionErrorPreservesProgress(
	t *testing.T,
	unit *Scheduler,
	repo *sim.SimTaskRepo,
	entry *taskEntry,
	bridge *sessionBridge,
	staleSnap task.TaskProgress,
	staleMetrics task.TaskLiveMetrics,
) {
	t.Helper()
	errEntry := seedVerifyingGuardEntry(t, unit, repo, 8203, 3)
	errBridge := &sessionBridge{sched: unit, taskID: errEntry.task.ID, gen: 1, sessionCtx: unit.runCtx}
	setBridgeProgress(errBridge, staleSnap, staleMetrics)
	unit.handleSessionError(ctrlSessionError{
		id:     errEntry.task.ID,
		gen:    1,
		kind:   task.ErrorUnknown,
		err:    errors.New("fatal session error"),
		bridge: errBridge,
	})
	if errEntry.task.State != task.StateError || errEntry.activeVerifyGen != 0 {
		t.Fatalf("handleSessionError state/verifyGen = (%s, %d), want (error, 0)",
			errEntry.task.State, errEntry.activeVerifyGen)
	}
	if errEntry.task.Progress.CompletedLength != 1000 || errEntry.dirtyProgress {
		t.Fatalf("handleSessionError corrupted progress: completed=%d dirty=%v, want (1000, false)",
			errEntry.task.Progress.CompletedLength, errEntry.dirtyProgress)
	}

	setBridgeProgress(bridge, staleSnap, staleMetrics)
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateTask {
			return errors.New("transient error")
		}
		return nil
	})
	unit.handleSessionError(ctrlSessionError{
		id:     entry.task.ID,
		gen:    1,
		kind:   task.ErrorUnknown,
		err:    errors.New("session error"),
		bridge: bridge,
	})
	if entry.task.State != task.StateVerifying || entry.task.Progress.CompletedLength != 1000 ||
		entry.task.Metrics.VerifiedLength != 512 || entry.dirtyProgress {
		t.Fatalf("handleSessionError (failed persist) corrupted StateVerifying: state=%s completed=%d verified=%d dirty=%v",
			entry.task.State, entry.task.Progress.CompletedLength, entry.task.Metrics.VerifiedLength, entry.dirtyProgress)
	}
}
