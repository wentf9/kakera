package events

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/task"
	"go.uber.org/goleak"
)

func newTestStream(t *testing.T, buffer, maxKeys int) *OperationStream {
	t.Helper()
	s, err := NewOperationStream(OperationStreamConfig{Buffer: buffer, MaxCoalesceKeys: maxKeys})
	if err != nil {
		t.Fatalf("NewOperationStream failed: %v", err)
	}
	return s
}

func mustEmit(t *testing.T, s *OperationStream, evs ...Event) {
	t.Helper()
	for _, ev := range evs {
		if err := s.Emit(context.Background(), ev); err != nil {
			t.Fatalf("Emit(%s) failed: %v", eventLabel(t, ev), err)
		}
	}
}

func drainLabels(t *testing.T, s *OperationStream, n int) []string {
	t.Helper()
	out := make([]string, 0, n)
	for range n {
		ev, ok, err := s.Next(context.Background())
		if err != nil || !ok {
			t.Fatalf("Next() = %v, %v, %v after %v", ev, ok, err, out)
		}
		out = append(out, eventLabel(t, ev))
	}
	return out
}

func assertLabels(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
}

func TestOperationStreamFailClosed(t *testing.T) {
	for _, cfg := range []OperationStreamConfig{{}, {Buffer: -1}, {Buffer: 1, MaxCoalesceKeys: -1}} {
		if _, err := NewOperationStream(cfg); !errors.Is(err, ErrInvalidStreamConfig) {
			t.Fatalf("NewOperationStream(%+v) = %v, want ErrInvalidStreamConfig", cfg, err)
		}
	}
	var zero OperationStream
	var nilStream *OperationStream
	for _, s := range []*OperationStream{&zero, nilStream} {
		if err := s.Emit(context.Background(), mustGlobalStat(t, 1, 1)); !errors.Is(err, ErrStreamNotInitialized) {
			t.Fatalf("Emit = %v, want ErrStreamNotInitialized", err)
		}
		if _, _, err := s.Next(context.Background()); !errors.Is(err, ErrStreamNotInitialized) {
			t.Fatalf("Next = %v, want ErrStreamNotInitialized", err)
		}
		s.Close()
		if !s.IsClosed() || s.Stats() != (OperationStreamStats{Closed: true}) {
			t.Fatal("uninitialized stream must report closed")
		}
	}

	s := newTestStream(t, 2, 0)
	var nilCtx context.Context
	if err := s.Emit(nilCtx, mustGlobalStat(t, 1, 1)); !errors.Is(err, ErrNilContext) {
		t.Fatalf("Emit(nil ctx) = %v, want ErrNilContext", err)
	}
	if err := s.Emit(context.Background(), nil); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("Emit(nil) = %v, want ErrInvalidEvent", err)
	}
	if err := s.Emit(context.Background(), &TaskProgressUpdated{}); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("Emit(zero) = %v, want ErrInvalidEvent", err)
	}
	if _, _, err := s.Next(nilCtx); !errors.Is(err, ErrNilContext) {
		t.Fatalf("Next(nil ctx) = %v, want ErrNilContext", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Emit(canceled, mustGlobalStat(t, 1, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("coalesced Emit(canceled) = %v, want context.Canceled", err)
	}
	if err := s.Emit(canceled, mustAdded(t, 1, mustTaskID(t, 1))); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocking Emit(canceled) = %v, want context.Canceled", err)
	}
	if _, _, err := s.Next(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next(canceled) = %v, want context.Canceled", err)
	}
	if st := s.Stats(); st.Published != 0 || st.Closed {
		t.Fatalf("Stats after rejected emits = %+v", st)
	}
}

func TestOperationStreamCoalescesProgressByTaskIDAndGlobalStat(t *testing.T) {
	s := newTestStream(t, 4, 0)
	a, b := mustTaskID(t, 0xa), mustTaskID(t, 0xb)
	mustEmit(t, s,
		mustProgress(t, 1, a, 10), mustProgress(t, 2, b, 20), mustProgress(t, 3, a, 11),
		mustGlobalStat(t, 4, 1), mustProgress(t, 5, a, 12), mustProgress(t, 6, b, 21), mustGlobalStat(t, 7, 2),
	)
	st := s.Stats()
	if st.Published != 7 || st.Coalesced != 4 || st.PendingCoalescedKeys != 3 {
		t.Fatalf("Stats = %+v", st)
	}
	assertLabels(t, drainLabels(t, s, 3), "progress:12", "progress:21", "stat:2")
	if st := s.Stats(); st.Delivered != 3 || st.PendingCoalescedKeys != 0 {
		t.Fatalf("Stats after drain = %+v", st)
	}
}

func TestOperationStreamFlushesLastProgressBeforeTerminal(t *testing.T) {
	id := mustTaskID(t, 0xc)
	terminals := []struct {
		name  string
		ev    Event
		label string
	}{
		{"completed", mustCompleted(t, 10, id), "completed"},
		{"errored", mustErrored(t, 10, id), "errored:network"},
		{"removed", mustRemoved(t, 10, id), "removed"},
		{"state_to_completed", mustStateChanged(t, 10, id, task.StateFinalizing, task.StateCompleted), "state:finalizing->completed"},
	}
	for _, tc := range terminals {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStream(t, 4, 0)
			other := mustTaskID(t, 0xd)
			mustEmit(t, s,
				mustStateChanged(t, 1, id, task.StatePending, task.StateActive),
				mustProgress(t, 2, id, 100), mustProgress(t, 3, other, 7), mustProgress(t, 4, id, 200),
				tc.ev,
			)
			assertLabels(t, drainLabels(t, s, 4), "state:pending->active", "progress:200", "progress:7", tc.label)
		})
	}
}

func TestOperationStreamDropsStaleProgressWhileTerminalQueued(t *testing.T) {
	s := newTestStream(t, 8, 0)
	id := mustTaskID(t, 0xe)
	mustEmit(t, s, mustProgress(t, 1, id, 50), mustErrored(t, 2, id), mustProgress(t, 3, id, 51))
	if st := s.Stats(); st.StaleDropped != 1 || st.PendingCoalescedKeys != 0 {
		t.Fatalf("Stats = %+v", st)
	}

	mustEmit(t, s, mustStateChanged(t, 4, id, task.StateError, task.StatePending), mustProgress(t, 5, id, 0))
	assertLabels(t, drainLabels(t, s, 4), "progress:50", "errored:network", "state:error->pending", "progress:0")

	other := mustTaskID(t, 0xf)
	mustEmit(t, s, mustCompleted(t, 6, other))
	assertLabels(t, drainLabels(t, s, 1), "completed")
	mustEmit(t, s, mustProgress(t, 7, other, 9))
	assertLabels(t, drainLabels(t, s, 1), "progress:9")
	if st := s.Stats(); st.StaleDropped != 1 || st.BufferedStateEvents != 0 || st.PendingCoalescedKeys != 0 {
		t.Fatalf("final Stats = %+v", st)
	}
}

func TestOperationStreamEvictsOldestCoalesceKey(t *testing.T) {
	s := newTestStream(t, 2, 2)
	mustEmit(t, s, mustProgress(t, 1, mustTaskID(t, 1), 1), mustProgress(t, 2, mustTaskID(t, 2), 2), mustProgress(t, 3, mustTaskID(t, 3), 3))
	if st := s.Stats(); st.Evicted != 1 || st.PendingCoalescedKeys != 2 {
		t.Fatalf("Stats = %+v", st)
	}
	assertLabels(t, drainLabels(t, s, 2), "progress:2", "progress:3")
}

func TestOperationStreamBlockingBackpressure(t *testing.T) {
	defer goleak.VerifyNone(t)
	s := newTestStream(t, 1, 0)
	id := mustTaskID(t, 0x10)
	mustEmit(t, s, mustAdded(t, 1, id))
	second := mustStateChanged(t, 2, id, task.StatePending, task.StateActive)

	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		emitted := make(chan error, 1)
		if goErr := n.Go(func(childCtx context.Context) error {
			emitted <- s.Emit(childCtx, second)
			return nil
		}); goErr != nil {
			return goErr
		}
		select {
		case err := <-emitted:
			return fmt.Errorf("blocking Emit returned early: %w", err)
		case <-time.After(20 * time.Millisecond):
		}
		if err := s.Emit(ctx, mustProgress(t, 3, id, 5)); err != nil {
			return err
		}
		assertLabels(t, drainLabels(t, s, 1), "added:http")
		if err := <-emitted; err != nil {
			return err
		}
		assertLabels(t, drainLabels(t, s, 2), "progress:5", "state:pending->active")
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
}

func TestOperationStreamBlockedEmitHonorsContextAndClose(t *testing.T) {
	defer goleak.VerifyNone(t)
	s := newTestStream(t, 1, 0)
	id := mustTaskID(t, 0x11)
	mustEmit(t, s, mustAdded(t, 1, id))

	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceledErr := make(chan error, 1)
	closedErr := make(chan error, 1)
	completed, removed := mustCompleted(t, 2, id), mustRemoved(t, 3, id)
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(context.Context) error {
			canceledErr <- s.Emit(cancelCtx, completed)
			return nil
		}); goErr != nil {
			return goErr
		}
		if goErr := n.Go(func(childCtx context.Context) error {
			closedErr <- s.Emit(childCtx, removed)
			return nil
		}); goErr != nil {
			return goErr
		}
		cancel()
		if got := <-canceledErr; !errors.Is(got, context.Canceled) {
			return fmt.Errorf("canceled emitter = %w, want context.Canceled", got)
		}
		s.Close()
		if got := <-closedErr; !errors.Is(got, ErrStreamClosed) {
			return fmt.Errorf("closed emitter = %w, want ErrStreamClosed", got)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
	assertLabels(t, drainLabels(t, s, 1), "added:http")
	if ev, ok, err := s.Next(context.Background()); ev != nil || ok || err != nil {
		t.Fatalf("Next after drain = %v, %v, %v; want EOF", ev, ok, err)
	}
}

func TestOperationStreamCloseDrainsResidualThenEOF(t *testing.T) {
	s := newTestStream(t, 4, 0)
	id := mustTaskID(t, 0x12)
	mustEmit(t, s, mustAdded(t, 1, id), mustProgress(t, 2, id, 1), mustProgress(t, 3, id, 2), mustCompleted(t, 4, id), mustGlobalStat(t, 5, 0))
	s.Close()
	s.Close()
	if err := s.Emit(context.Background(), mustAdded(t, 6, mustTaskID(t, 0x13))); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Emit after Close = %v, want ErrStreamClosed", err)
	}
	if err := s.Emit(context.Background(), mustGlobalStat(t, 7, 1)); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("coalesced Emit after Close = %v, want ErrStreamClosed", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Emit(canceled, mustAdded(t, 8, mustTaskID(t, 0x13))); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("blocking Emit(closed, canceled) = %v, want ErrStreamClosed", err)
	}
	if err := s.Emit(canceled, mustGlobalStat(t, 9, 1)); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("coalesced Emit(closed, canceled) = %v, want ErrStreamClosed", err)
	}
	var got []string
	for ev, err := range s.All(context.Background()) {
		if err != nil {
			t.Fatalf("All error: %v", err)
		}
		got = append(got, eventLabel(t, ev))
	}
	assertLabels(t, got, "added:http", "progress:2", "stat:0", "completed")
	if st := s.Stats(); !st.Closed || st.Delivered != 4 || st.Published != 5 {
		t.Fatalf("Stats = %+v", st)
	}
}

func TestOperationStreamAllPropagatesContextError(t *testing.T) {
	defer goleak.VerifyNone(t)
	s := newTestStream(t, 2, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mustEmit(t, s, mustGlobalStat(t, 1, 1))
	var seen int
	var gotErr error
	for _, err := range s.All(ctx) {
		if err != nil {
			gotErr = err
			break
		}
		seen++
		cancel()
	}
	if seen != 1 || !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("seen=%d err=%v", seen, gotErr)
	}
}

func TestOperationStreamConcurrentProducersPreserveTerminalOrdering(t *testing.T) {
	defer goleak.VerifyNone(t)
	const producers, frames = 6, 40
	s := newTestStream(t, 2, 0)
	scripts := make([][]Event, producers)
	ids := make([]task.TaskID, producers)
	for p := range producers {
		ids[p] = mustTaskID(t, int64(0x100+p))
		seq := uint64(p * 1000)
		scripts[p] = append(scripts[p], mustAdded(t, seq+1, ids[p]))
		for f := range frames {
			scripts[p] = append(scripts[p], mustProgress(t, seq+uint64(f)+2, ids[p], int64(f+1)))
		}
		scripts[p] = append(scripts[p], mustCompleted(t, seq+frames+2, ids[p]))
	}

	var delivered []Event
	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			return collectStream(childCtx, s, &delivered)
		}); goErr != nil {
			return goErr
		}
		err := conc.RunWait(ctx, func(_ context.Context, pn *conc.Nursery) error {
			for _, script := range scripts {
				if goErr := pn.Go(func(pctx context.Context) error {
					return emitScript(pctx, s, script)
				}); goErr != nil {
					return goErr
				}
			}
			return nil
		})
		s.Close()
		return err
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
	verifyTerminalOrdering(t, delivered, ids, frames)
}

func collectStream(ctx context.Context, s *OperationStream, out *[]Event) error {
	for ev, err := range s.All(ctx) {
		if err != nil {
			return err
		}
		*out = append(*out, ev)
	}
	return nil
}

func emitScript(ctx context.Context, s *OperationStream, script []Event) error {
	for _, ev := range script {
		if err := s.Emit(ctx, ev); err != nil {
			return err
		}
	}
	return nil
}

func verifyTerminalOrdering(t *testing.T, delivered []Event, ids []task.TaskID, frames int) {
	t.Helper()
	for _, id := range ids {
		var lastProgress int64 = -1
		completedAt := -1
		for i, ev := range delivered {
			if ev.TaskID() != id {
				continue
			}
			switch {
			case ev.Kind() == EventKindTaskProgressUpdated:
				if completedAt >= 0 {
					t.Fatalf("task %s: progress delivered after terminal at %d", id, i)
				}
				lastProgress = ev.(*TaskProgressUpdated).Progress().CompletedLength
			case ev.IsTerminal():
				completedAt = i
			}
		}
		if completedAt < 0 {
			t.Fatalf("task %s: terminal event never delivered", id)
		}
		if lastProgress != int64(frames) {
			t.Fatalf("task %s: last progress before terminal = %d, want %d", id, lastProgress, frames)
		}
	}
}

func TestOperationStreamHasReaderAndCapacity(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero OperationStream
	var nilStream *OperationStream
	for _, s := range []*OperationStream{&zero, nilStream} {
		if s.HasReader() || s.Capacity() != 0 {
			t.Fatalf("invalid stream reported HasReader=%v Capacity=%d, want (false, 0)", s.HasReader(), s.Capacity())
		}
	}

	s := newTestStream(t, 4, 0)
	defer s.Close()
	if s.Capacity() != 4 || s.HasReader() || s.Stats().NextCalls != 0 {
		t.Fatalf("fresh stream Capacity=%d HasReader=%v Stats=%+v", s.Capacity(), s.HasReader(), s.Stats())
	}

	_ = s.IsClosed()
	_ = s.Stats()
	mustEmit(t, s, mustGlobalStat(t, 1, 1))
	var nilCtx context.Context
	if _, _, err := s.Next(nilCtx); !errors.Is(err, ErrNilContext) {
		t.Fatalf("Next(nil) = %v, want ErrNilContext", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.Next(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next(canceled) = %v, want context.Canceled", err)
	}
	if s.HasReader() || s.Stats().NextCalls != 0 {
		t.Fatalf("read-only/rejected calls flipped HasReader: hasReader=%v stats=%+v", s.HasReader(), s.Stats())
	}

	assertBlockedNextFlipsHasReader(t)

	if ev, ok, nextErr := s.Next(context.Background()); nextErr != nil || !ok || ev == nil {
		t.Fatalf("Next = (%v, %v, %v), want event", ev, ok, nextErr)
	}
	if st := s.Stats(); !s.HasReader() || st.NextCalls != 1 || st.Delivered != 1 {
		t.Fatalf("after 1 read HasReader=%v Stats=%+v", s.HasReader(), st)
	}
}

func assertBlockedNextFlipsHasReader(t *testing.T) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		empty := newTestStream(t, 2, 0)
		defer empty.Close()
		readerCtx, readerCancel := context.WithCancel(context.Background())
		defer readerCancel()
		err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
			if goErr := n.Go(func(context.Context) error {
				_, _, _ = empty.Next(readerCtx)
				return nil
			}); goErr != nil {
				return goErr
			}
			synctest.Wait()
			if !empty.HasReader() {
				return errors.New("blocked reader must flip HasReader immediately")
			}
			st := empty.Stats()
			if st.NextCalls != 1 || st.Delivered != 0 {
				return fmt.Errorf("blocked reader Stats = %+v, want NextCalls=1 Delivered=0", st)
			}
			readerCancel()
			return nil
		})
		if err != nil {
			t.Fatalf("blocked reader check failed: %v", err)
		}
	})
}

func runTwoBlockedReadersCancelCase(t *testing.T, s *OperationStream) {
	t.Helper()
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	err1 := make(chan error, 1)
	err2 := make(chan error, 1)
	runErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			_, _, err := s.Next(ctx1)
			err1 <- err
			return nil
		}); err != nil {
			return err
		}
		if err := n.Go(func(context.Context) error {
			_, _, err := s.Next(ctx2)
			err2 <- err
			return nil
		}); err != nil {
			return err
		}
		synctest.Wait()
		if !s.HasReader() {
			return errors.New("expected HasReader()==true with active blocked Next callers")
		}
		cancel1()
		if got := <-err1; !errors.Is(got, context.Canceled) {
			return fmt.Errorf("first Next err = %w, want context.Canceled", got)
		}
		if !s.HasReader() {
			return errors.New("expected HasReader()==true while second blocked Next remains")
		}
		cancel2()
		if got := <-err2; !errors.Is(got, context.Canceled) {
			return fmt.Errorf("second Next err = %w, want context.Canceled", got)
		}
		return nil
	})
	if runErr != nil {
		t.Fatal(runErr)
	}
}

func TestOperationStreamZeroDeliveryCancelRevertsHasReader(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		s := newTestStream(t, 2, 0)
		defer s.Close()

		runTwoBlockedReadersCancelCase(t, s)
		if st := s.Stats(); s.HasReader() || st.NextCalls != 2 || st.Delivered != 0 {
			t.Fatalf("after zero-delivery cancels: hasReader=%v stats=%+v, want (false, NextCalls=2, Delivered=0)",
				s.HasReader(), st)
		}

		mustEmit(t, s, mustGlobalStat(t, 1, 1))
		if ev, ok, err := s.Next(context.Background()); err != nil || !ok || ev == nil {
			t.Fatalf("Next after emit = (%v, %v, %v), want event", ev, ok, err)
		}
		if st := s.Stats(); !s.HasReader() || st.NextCalls != 3 || st.Delivered != 1 {
			t.Fatalf("after delivery: hasReader=%v stats=%+v, want (true, NextCalls=3, Delivered=1)",
				s.HasReader(), st)
		}

		empty := newTestStream(t, 2, 0)
		empty.Close()
		if ev, ok, err := empty.Next(context.Background()); ev != nil || ok || err != nil {
			t.Fatalf("Next on closed empty stream = (%v, %v, %v), want EOF", ev, ok, err)
		}
		if st := empty.Stats(); empty.HasReader() || st.NextCalls != 1 || st.Delivered != 0 {
			t.Fatalf("after zero-delivery EOF: hasReader=%v stats=%+v, want (false, NextCalls=1, Delivered=0)",
				empty.HasReader(), st)
		}
	})
}

func mustGlobalConfig(t testing.TB, seq uint64, keys ...string) *GlobalConfigChanged {
	t.Helper()
	ev, err := NewGlobalConfigChanged(mustMeta(t, seq), keys)
	if err != nil {
		t.Fatalf("NewGlobalConfigChanged failed: %v", err)
	}
	return ev
}

func drainEvents(t *testing.T, s *OperationStream, n int) []Event {
	t.Helper()
	out := make([]Event, 0, n)
	for range n {
		ev, ok, err := s.Next(context.Background())
		if err != nil || !ok {
			t.Fatalf("Next() = %v, %v, %v after %d events", ev, ok, err, len(out))
		}
		out = append(out, ev)
	}
	return out
}

func drainAllEvents(t *testing.T, s *OperationStream) []Event {
	t.Helper()
	var out []Event
	for ev, err := range s.All(context.Background()) {
		if err != nil {
			t.Fatalf("All() error: %v", err)
		}
		out = append(out, ev)
	}
	return out
}

func eventLabels(t *testing.T, evs []Event) []string {
	t.Helper()
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, eventLabel(t, ev))
	}
	return out
}

func assertPerTaskIDCausalSeq(t *testing.T, evs []Event) {
	t.Helper()
	lastSeq := make(map[string]uint64)
	for i, ev := range evs {
		key := progressCoalesceKey(ev.TaskID())
		if key == "" {
			continue
		}
		seq := ev.Meta().Seq()
		if prev, ok := lastSeq[key]; ok && seq <= prev {
			t.Fatalf("per-TaskID causal order violated for %s at index %d (%s): seq %d <= prev %d", key, i, eventLabel(t, ev), seq, prev)
		}
		lastSeq[key] = seq
	}
}

func assertCounterConservation(t *testing.T, s *OperationStream) {
	t.Helper()
	s.mu.Lock()
	var prefaces uint64
	var queuedTaskStates int
	for i := range s.count {
		entry := s.queue[(s.head+i)%s.capacity]
		if entry.preface != nil {
			prefaces++
		}
		if entry.stateKey != "" {
			queuedTaskStates++
		}
	}
	published := s.published
	delivered := s.delivered.Load()
	coalesced := s.coalesced
	evicted := s.evicted
	buffered := uint64(s.count)
	pendingCoal := uint64(len(s.coalLatest))
	orderLen := len(s.coalOrder)
	stateCountSum := 0
	leakedKey := ""
	leakedVal := 0
	for k, n := range s.queuedStateCounts {
		if n <= 0 {
			leakedKey, leakedVal = k, n
			break
		}
		stateCountSum += n
	}
	s.mu.Unlock()

	if leakedKey != "" {
		t.Fatalf("queuedStateCounts[%q] = %d, want > 0 (map leak)", leakedKey, leakedVal)
	}
	if stateCountSum != queuedTaskStates {
		t.Fatalf("queuedStateCounts sum = %d, want %d", stateCountSum, queuedTaskStates)
	}
	if orderLen != int(pendingCoal) {
		t.Fatalf("len(coalOrder) = %d != len(coalLatest) = %d", orderLen, pendingCoal)
	}
	if got := delivered + coalesced + evicted + buffered + pendingCoal + prefaces; got != published {
		t.Fatalf(
			"counter conservation violated: delivered(%d)+coalesced(%d)+evicted(%d)+buffered(%d)+pendingCoal(%d)+prefaces(%d)=%d != published(%d)",
			delivered, coalesced, evicted, buffered, pendingCoal, prefaces, got, published,
		)
	}
}

func TestOperationStreamNonTerminalStateExtractsPrefaceCausalOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("minimal_preface_before_non_terminal", func(t *testing.T) {
		s := newTestStream(t, 4, 4)
		defer s.Close()
		id := mustTaskID(t, 0x20)
		mustEmit(t, s,
			mustProgress(t, 1, id, 10),
			mustStateChanged(t, 2, id, task.StateActive, task.StatePaused),
		)
		assertCounterConservation(t, s)

		got := drainEvents(t, s, 2)
		assertLabels(t, eventLabels(t, got), "progress:10", "state:active->paused")
		assertPerTaskIDCausalSeq(t, got)
		assertCounterConservation(t, s)
	})

	t.Run("chained_prefaces_and_close_drain", func(t *testing.T) {
		s := newTestStream(t, 8, 4)
		id := mustTaskID(t, 0x21)
		mustEmit(t, s,
			mustProgress(t, 1, id, 10),
			mustProgress(t, 2, id, 25),
			mustStateChanged(t, 3, id, task.StateActive, task.StatePaused),
			mustProgress(t, 4, id, 30),
			mustStateChanged(t, 5, id, task.StatePaused, task.StatePending),
			mustProgress(t, 6, id, 40),
			mustGlobalConfig(t, 7, "max-concurrent-downloads"),
		)
		if st := s.Stats(); st.Published != 7 || st.Coalesced != 1 || st.BufferedStateEvents != 3 || st.PendingCoalescedKeys != 1 {
			t.Fatalf("mid-flight Stats = %+v", st)
		}
		assertCounterConservation(t, s)

		s.Close()
		got := drainAllEvents(t, s)
		assertLabels(t, eventLabels(t, got),
			"progress:25",
			"state:active->paused",
			"progress:30",
			"state:paused->pending",
			"progress:40",
			"config:max-concurrent-downloads",
		)
		assertPerTaskIDCausalSeq(t, got)
		assertCounterConservation(t, s)
		if st := s.Stats(); !st.Closed || st.Published != 7 || st.Delivered != 6 || st.Coalesced != 1 ||
			st.Evicted != 0 || st.StaleDropped != 0 || st.BufferedStateEvents != 0 || st.PendingCoalescedKeys != 0 {
			t.Fatalf("final Stats = %+v", st)
		}
	})
}

func TestOperationStreamRetryProgressNeverOvertakesQueuedTerminal(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("fair_unrelated_pop_without_same_task_overtake", func(t *testing.T) {
		s := newTestStream(t, 8, 4)
		defer s.Close()
		t1, t2 := mustTaskID(t, 0x31), mustTaskID(t, 0x32)

		delivered := primePreferCoalesced(t, s, t1)

		mustEmit(t, s,
			mustErrored(t, 2, t1),
			mustProgress(t, 3, t1, 99),
			mustStateChanged(t, 4, t1, task.StateError, task.StatePending),
			mustProgress(t, 5, t1, 1),
			mustProgress(t, 6, t2, 42),
		)
		if st := s.Stats(); st.StaleDropped != 1 || st.BufferedStateEvents != 2 || st.PendingCoalescedKeys != 2 {
			t.Fatalf("mid-flight Stats = %+v", st)
		}
		assertCounterConservation(t, s)

		step1 := drainEvents(t, s, 2)
		assertLabels(t, eventLabels(t, step1), "progress:42", "errored:network")
		delivered = append(delivered, step1...)
		assertCounterConservation(t, s)

		mustEmit(t, s, mustGlobalStat(t, 7, 3))
		step2 := drainEvents(t, s, 3)
		assertLabels(t, eventLabels(t, step2), "stat:3", "state:error->pending", "progress:1")
		delivered = append(delivered, step2...)

		assertPerTaskIDCausalSeq(t, delivered)
		assertCounterConservation(t, s)
		if st := s.Stats(); st.Published != 6 || st.Delivered != 6 || st.Coalesced != 0 ||
			st.Evicted != 0 || st.StaleDropped != 1 || st.BufferedStateEvents != 0 || st.PendingCoalescedKeys != 0 {
			t.Fatalf("final Stats = %+v", st)
		}
	})

	t.Run("oldest_key_fifo_eviction_while_head_ineligible", func(t *testing.T) {
		s := newTestStream(t, 4, 2)
		t1, t2, t3 := mustTaskID(t, 0x41), mustTaskID(t, 0x42), mustTaskID(t, 0x43)

		mustEmit(t, s,
			mustErrored(t, 1, t1),
			mustStateChanged(t, 2, t1, task.StateError, task.StatePending),
			mustProgress(t, 3, t1, 10),
			mustProgress(t, 4, t2, 20),
			mustProgress(t, 5, t1, 11),
			mustProgress(t, 6, t3, 30),
		)
		if st := s.Stats(); st.Published != 6 || st.Delivered != 0 || st.Coalesced != 1 ||
			st.Evicted != 1 || st.StaleDropped != 0 || st.BufferedStateEvents != 2 || st.PendingCoalescedKeys != 2 {
			t.Fatalf("mid-flight Stats = %+v", st)
		}
		assertCounterConservation(t, s)

		s.Close()
		got := drainAllEvents(t, s)
		assertLabels(t, eventLabels(t, got), "errored:network", "progress:20", "state:error->pending", "progress:30")
		assertPerTaskIDCausalSeq(t, got)
		assertCounterConservation(t, s)
		if st := s.Stats(); !st.Closed || st.Published != 6 || st.Delivered != 4 || st.Coalesced != 1 ||
			st.Evicted != 1 || st.StaleDropped != 0 || st.BufferedStateEvents != 0 || st.PendingCoalescedKeys != 0 {
			t.Fatalf("final Stats = %+v", st)
		}
	})
}

func primePreferCoalesced(t *testing.T, s *OperationStream, id task.TaskID) []Event {
	t.Helper()
	mustEmit(t, s, mustAdded(t, 1, id))
	delivered := drainEvents(t, s, 1)
	assertLabels(t, eventLabels(t, delivered), "added:http")
	s.mu.Lock()
	prefer := s.preferCoalesced
	s.mu.Unlock()
	if !prefer {
		t.Fatal("expected preferCoalesced == true after draining initial state event")
	}
	return delivered
}
