package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type stubBTSession struct {
	pauseCalls  atomic.Int32
	cancelCalls atomic.Int32
}

func (s *stubBTSession) Pause(context.Context) error             { s.pauseCalls.Add(1); return nil }
func (s *stubBTSession) Cancel(context.Context) error            { s.cancelCalls.Add(1); return nil }
func (s *stubBTSession) UpdateOptions(ports.SessionUpdate) error { return nil }
func (s *stubBTSession) Snapshot() task.TaskProgress             { return task.TaskProgress{} }
func (s *stubBTSession) Peers() []ports.PeerInfo                 { return nil }

func TestRegression_FinalizeExitReleasesSlotsAndRegistersStopBeforeScheduling(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("CommitFinalizeFailed", func(t *testing.T) {
		runBGSCH01OrderCase(t, false)
	})
	t.Run("CommitFinalizeSucceededNoSeed", func(t *testing.T) {
		runBGSCH01OrderCase(t, true)
	})
}

func runBGSCH01OrderCase(t *testing.T, succeeded bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() { _ = s.Shutdown(ctx) }()

		u := newPauseAllWhiteboxUnit(t, s)
		u.finalizer = s.finalizer

		targetDir, err := pathalg.ParseLocalDirFor("/dl", pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			t.Fatal(err)
		}
		rel1, _ := pathalg.ParseLocalRootedDestFor("one.bin", pathalg.LocalPathFlavorPOSIX)
		rel2, _ := pathalg.ParseLocalRootedDestFor("two.bin", pathalg.LocalPathFlavorPOSIX)

		gid1, _ := task.GIDFromTaskID(9901)
		gid2, _ := task.GIDFromTaskID(9902)
		now := u.cfg.clock.Now()

		t1 := &task.Task{
			ID:              9901,
			GID:             gid1,
			Protocol:        task.ProtocolBitTorrent,
			State:           task.StateFinalizing,
			FinalizingPhase: task.FinalizingPhaseCommitted,
			QueueOrder:      1,
			Name:            "one.bin",
			URIs:            []string{"magnet:?xt=urn:btih:5555555555555555555555555555555555555555"},
			TargetDir:       targetDir,
			Files:           []task.TaskFile{{Index: 1, RelPath: rel1, Length: 10, CompletedLength: 10, Selected: true}},
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		t2 := &task.Task{
			ID:         9902,
			GID:        gid2,
			Protocol:   task.ProtocolHTTP,
			State:      task.StatePending,
			QueueOrder: 2,
			Name:       "two.bin",
			URIs:       []string{"https://example.com/two.bin"},
			TargetDir:  targetDir,
			Files:      []task.TaskFile{{Index: 1, RelPath: rel2, Length: 10, Selected: true}},
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		if err := repo.CreateTask(ctx, t1); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateTask(ctx, t2); err != nil {
			t.Fatal(err)
		}

		st1, _ := fsm.RestoreState(task.StateFinalizing, 0, "")
		st2, _ := fsm.RestoreState(task.StatePending, 0, "")
		sess1 := &stubBTSession{}
		e1 := &taskEntry{
			task:              *t1,
			fsmState:          st1,
			session:           sess1,
			activeSessionGen:  7,
			activeFinalizeGen: 3,
		}
		e2 := &taskEntry{
			task:     *t2,
			fsmState: st2,
		}
		u.tasks[t1.ID] = e1
		u.byGID[t1.GID] = t1.ID
		u.tasks[t2.ID] = e2
		u.byGID[t2.GID] = t2.ID
		u.finalizer.ReserveTaskSlots(t1)

		var updates int
		var sawSchedule bool
		var slotsRemaining int
		var t1Draining bool
		var t1Evicted bool
		var t1SessionNil bool

		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op != sim.RepoOpUpdateTask {
				return nil
			}
			updates++
			if updates == 2 {
				sawSchedule = true
				u.finalizer.slotMu.Lock()
				slotsRemaining = len(u.finalizer.taskSlots[t1.ID])
				u.finalizer.slotMu.Unlock()
				t1Draining = u.isTaskDraining(t1.ID)
				t1Evicted = u.isEvictedGen(t1.ID, 7)
				t1SessionNil = e1.session == nil
			}
			return nil
		})

		if succeeded {
			u.commitFinalizeSucceeded(e1, targetDir, false, FinalizeResult{FinalFiles: t1.Files})
		} else {
			u.commitFinalizeFailed(e1, 16, "missing part")
		}
		synctest.Wait()

		if !sawSchedule {
			t.Fatalf("expected tryScheduleNext to persist t2 transition (updates=%d)", updates)
		}
		if slotsRemaining != 0 {
			t.Fatalf("t1 target slots still held when t2 was scheduled: len=%d", slotsRemaining)
		}
		if !t1Draining || !t1Evicted || !t1SessionNil {
			t.Fatalf("t1 session teardown not registered before scheduling t2: draining=%v evicted=%v sessionNil=%v",
				t1Draining, t1Evicted, t1SessionNil)
		}
		if u.suppressSchedule {
			t.Fatal("suppressSchedule leaked as true after commitFinalize exit")
		}
	})
}

type step2WrapErrRepo struct {
	ports.TaskRepo
	err error
}

func (r *step2WrapErrRepo) UpdateFinalizingPhase(
	ctx context.Context,
	id task.TaskID,
	phase task.FinalizingPhase,
	now time.Time,
) error {
	if phase == task.FinalizingPhaseCommitted {
		return r.err
	}
	return r.TaskRepo.UpdateFinalizingPhase(ctx, id, phase, now)
}

func TestFinalizer_Step2ErrorWrapsAndReturnsCleanupPartsForScheduler(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := t.Context()
	clk := sim.NewManualClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
	tempDir, err := pathalg.ParseLocalDirFor("/tmp/dl", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	targetDir, err := pathalg.ParseLocalDirFor("/mnt/out", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")
	baseRepo := sim.NewSimTaskRepo()
	defer func() { _ = baseRepo.Close() }()
	cause := errors.New("transient step2 busy")
	repo := &step2WrapErrRepo{TaskRepo: baseRepo, err: cause}

	rel, _ := pathalg.ParseLocalRootedDestFor("step2-wrap.bin", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")
	payload := []byte("cross-volume-step2-wrap")
	if err := fs.EnsureRoot(tempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fs.WithRoot(tempDir, func(root ports.RootHandle) error {
		return root.AtomicReplace(partRel, payload, 0o644)
	}); err != nil {
		t.Fatal(err)
	}

	gid, _ := task.GIDFromTaskID(9961)
	now := clk.Now()
	tk := &task.Task{
		ID:        9961,
		GID:       gid,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateFinalizing,
		Name:      rel.Base(),
		URIs:      []string{"https://example.com/step2-wrap.bin"},
		TempDir:   algebraic.Some(tempDir),
		TargetDir: targetDir,
		Files:     []task.TaskFile{{Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true}},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := baseRepo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	fin, err := NewFinalizer(fs, repo, clk, ".part")
	if err != nil {
		t.Fatal(err)
	}
	defer fin.ReleaseTaskSlots(tk.ID)
	res, fErr := fin.finalizeForScheduler(ctx, tk, option.EffectiveTaskOptions{}, nil)
	var step2Err *step2CommitError
	if !errors.As(fErr, &step2Err) {
		t.Fatalf("finalizeForScheduler err = %v (%T), want *step2CommitError", fErr, fErr)
	}
	if !errors.Is(fErr, cause) || step2Err.Unwrap() == nil || step2Err.Error() != cause.Error() {
		t.Fatalf("step2CommitError Error()=%q Unwrap()=%v, want %v", step2Err.Error(), step2Err.Unwrap(), cause)
	}
	if len(res.CleanupParts) != 1 || !res.CleanupParts[0].Equal(partRel) {
		t.Fatalf("finalizeForScheduler CleanupParts = %v, want [%s]", res.CleanupParts, partRel)
	}
	if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(rel) {
		t.Fatalf("finalizeForScheduler FinalFiles = %+v, want [%s]", res.FinalFiles, rel)
	}
}
