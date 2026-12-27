package scheduler

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/sim"
	"go.uber.org/goleak"
)

func makeProgressWithLen(t *testing.T, baseTime time.Time, gid task.GID, seq uint64, completed int64) events.Event {
	t.Helper()
	meta, err := events.NewEventMeta(seq, baseTime.Add(time.Duration(seq)*time.Millisecond))
	if err != nil {
		t.Fatalf("NewEventMeta: %v", err)
	}
	ev, err := events.NewTaskProgressUpdated(meta, gid, events.ProgressSnapshot{
		TotalLength:     100_000,
		CompletedLength: completed,
	})
	if err != nil {
		t.Fatalf("NewTaskProgressUpdated(%d): %v", seq, err)
	}
	return ev
}

func makeGlobalStatEv(t *testing.T, baseTime time.Time, seq uint64, speed int64) events.Event {
	t.Helper()
	meta, err := events.NewEventMeta(seq, baseTime.Add(time.Duration(seq)*time.Millisecond))
	if err != nil {
		t.Fatalf("NewEventMeta: %v", err)
	}
	ev, err := events.NewGlobalStatUpdated(meta, events.GlobalStat{DownloadSpeed: speed})
	if err != nil {
		t.Fatalf("NewGlobalStatUpdated(%d): %v", seq, err)
	}
	return ev
}

func makeStateChangedEv(t *testing.T, baseTime time.Time, gid task.GID, seq uint64, from, to task.TaskStateKind) events.Event {
	t.Helper()
	meta, err := events.NewEventMeta(seq, baseTime.Add(time.Duration(seq)*time.Millisecond))
	if err != nil {
		t.Fatalf("NewEventMeta: %v", err)
	}
	ev, err := events.NewTaskStateChanged(meta, gid, from, to)
	if err != nil {
		t.Fatalf("NewTaskStateChanged(%d): %v", seq, err)
	}
	return ev
}

type interleavedCoalesceObservation struct {
	seenCompletedA      bool
	preTerminalProgA    int64
	postReopenProgA     int64
	sawReopenA          bool
	latestProgB         int64
	latestProgC         int64
	latestGlobalSpeed   int64
	causalOrderViolated bool
}

func collectInterleavedEvents(
	ctx context.Context,
	stream *events.OperationStream,
	gidA, gidB, gidC task.GID,
	obs *interleavedCoalesceObservation,
) error {
	for ev, iterErr := range stream.All(ctx) {
		if iterErr != nil {
			return iterErr
		}
		switch e := ev.(type) {
		case *events.TaskProgressUpdated:
			switch {
			case e.GID().Equal(gidA):
				if !obs.seenCompletedA {
					obs.preTerminalProgA = e.Progress().CompletedLength
				} else if obs.sawReopenA {
					obs.postReopenProgA = e.Progress().CompletedLength
				} else {
					obs.causalOrderViolated = true
				}
			case e.GID().Equal(gidB):
				obs.latestProgB = e.Progress().CompletedLength
			case e.GID().Equal(gidC):
				obs.latestProgC = e.Progress().CompletedLength
			}
		case *events.TaskCompleted:
			if e.GID().Equal(gidA) {
				obs.seenCompletedA = true
			}
		case *events.TaskStateChanged:
			if e.GID().Equal(gidA) && e.From() == task.StateError && e.To() == task.StatePending {
				obs.sawReopenA = true
			}
		case *events.GlobalStatUpdated:
			obs.latestGlobalSpeed = e.Stat().DownloadSpeed
		case *events.TaskAdded, *events.TaskErrored, *events.TaskRemoved, *events.GlobalOptionsChanged:
		default:
			return fmt.Errorf("unexpected event variant %T", ev)
		}
	}
	return nil
}

func enqueueInterleavedFloodAndBarrier(
	t *testing.T,
	pump *orderedStreamPump,
	baseTime time.Time,
	gidA, gidB, gidC task.GID,
	rounds int64,
) {
	t.Helper()
	var seq uint64
	for range 3 {
		seq++
		pump.enqueue(makeFloodEvent(t, baseTime, gidB, seq, false))
	}
	synctest.Wait()

	for r := int64(1); r <= rounds; r++ {
		seq++
		pump.enqueue(makeProgressWithLen(t, baseTime, gidA, seq, r))
		seq++
		pump.enqueue(makeProgressWithLen(t, baseTime, gidB, seq, r))
		seq++
		pump.enqueue(makeProgressWithLen(t, baseTime, gidC, seq, r))
		seq++
		pump.enqueue(makeGlobalStatEv(t, baseTime, seq, r))
	}

	pump.mu.Lock()
	ringCount, ringCap := pump.count, len(pump.ring)
	pump.mu.Unlock()
	if ringCount > 4 || ringCap > 16 {
		t.Fatalf("multi-key interleaved progress was not coalesced in ring: count=%d cap=%d (want count<=4 cap<=16)",
			ringCount, ringCap)
	}

	seq++
	pump.enqueue(makeCompletedEvent(t, baseTime, gidA, seq))
	seq++
	pump.enqueue(makeStateChangedEv(t, baseTime, gidA, seq, task.StateError, task.StatePending))
	seq++
	pump.enqueue(makeProgressWithLen(t, baseTime, gidA, seq, 1))
	seq++
	pump.enqueue(makeProgressWithLen(t, baseTime, gidA, seq, 2))
}

func assertInterleavedCoalesceObservation(t *testing.T, pump *orderedStreamPump, obs interleavedCoalesceObservation, rounds int64) {
	t.Helper()
	if obs.causalOrderViolated || !obs.seenCompletedA || !obs.sawReopenA {
		t.Fatalf("unexpected causal observation: %+v", obs)
	}
	if obs.preTerminalProgA != rounds || obs.postReopenProgA != 2 {
		t.Fatalf("gidA progress = (preTerminal=%d, postReopen=%d), want (%d, 2)",
			obs.preTerminalProgA, obs.postReopenProgA, rounds)
	}
	if obs.latestProgB != rounds || obs.latestProgC != rounds || obs.latestGlobalSpeed != rounds {
		t.Fatalf("coalesced latest values = (B=%d, C=%d, global=%d), want (%d, %d, %d)",
			obs.latestProgB, obs.latestProgC, obs.latestGlobalSpeed, rounds, rounds, rounds)
	}
	pump.mu.Lock()
	finalCount, ringNil, coalLen, gidLen := pump.count, pump.ring == nil, len(pump.coalPos), len(pump.coalKeyByGID)
	pump.mu.Unlock()
	if finalCount != 0 || !ringNil || coalLen != 0 || gidLen != 0 {
		t.Fatalf("pump did not release ring/maps after drain: count=%d ringNil=%v coal=%d gid=%d",
			finalCount, ringNil, coalLen, gidLen)
	}
}

func TestOrderedStreamPump_MultiKeyInterleavedCoalescingPreventsOOMAndPreservesCausalOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(baseTime)

		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		pump := newOrderedStreamPump(stream, 2, func() bool { return true }, clk)

		gidA, _ := task.GIDFromTaskID(3001)
		gidB, _ := task.GIDFromTaskID(3002)
		gidC, _ := task.GIDFromTaskID(3003)

		const rounds = 5000
		var obs interleavedCoalesceObservation
		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(pump.run); err != nil {
				return err
			}
			enqueueInterleavedFloodAndBarrier(t, pump, baseTime, gidA, gidB, gidC, rounds)
			if err := n.Go(func(cctx context.Context) error {
				return collectInterleavedEvents(cctx, stream, gidA, gidB, gidC, &obs)
			}); err != nil {
				return err
			}
			if err := pump.finishAndWait(nctx); err != nil {
				return err
			}
			stream.Close()
			return nil
		})
		if runErr != nil {
			t.Fatalf("RunWait: %v", runErr)
		}
		assertInterleavedCoalesceObservation(t, pump, obs, rounds)
	})
}

func TestOrderedStreamPump_FinishAndWaitPropagatesDeadlineExceeded(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 20, 1, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(baseTime)

		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		defer stream.Close()

		pump := newOrderedStreamPump(stream, 0, nil, clk)
		nursery, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatalf("NewNursery: %v", err)
		}
		if err := nursery.Go(pump.run); err != nil {
			t.Fatalf("nursery.Go: %v", err)
		}

		gid, _ := task.GIDFromTaskID(3010)
		pump.enqueue(makeFloodEvent(t, baseTime, gid, 1, false))
		if _, ok, nextErr := stream.Next(ctx); nextErr != nil || !ok {
			t.Fatalf("initial Next = (%v, %v), want event", ok, nextErr)
		}
		for seq := uint64(2); seq <= 10; seq++ {
			pump.enqueue(makeFloodEvent(t, baseTime, gid, seq, false))
		}
		synctest.Wait()

		start := clk.Now()
		deadCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		defer cancel()
		err = pump.finishAndWait(deadCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("finishAndWait(400ms) with abandoned active consumer = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := clk.Since(start); elapsed != 400*time.Millisecond {
			t.Fatalf("finishAndWait elapsed = %v, want 400ms", elapsed)
		}
		if err := nursery.Close(); err != nil {
			t.Fatalf("nursery.Close: %v", err)
		}
	})
}
