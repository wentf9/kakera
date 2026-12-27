package events

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"go.uber.org/goleak"
)

func TestSystemBusFailClosed(t *testing.T) {
	for _, cfg := range []SystemBusConfig{{}, {DefaultSubscriberBuffer: -1}, {DefaultSubscriberBuffer: 1, MaxSubscribers: -1}} {
		if _, err := NewSystemBus(cfg); !errors.Is(err, ErrInvalidBusConfig) {
			t.Fatalf("NewSystemBus(%+v) = %v, want ErrInvalidBusConfig", cfg, err)
		}
	}

	var zero SystemBus
	var nilBus *SystemBus
	for _, b := range []*SystemBus{&zero, nilBus} {
		if err := b.Publish(mustGlobalStat(t, 1, 1)); !errors.Is(err, ErrBusNotInitialized) {
			t.Fatalf("Publish = %v, want ErrBusNotInitialized", err)
		}
		if _, err := b.Subscribe(); !errors.Is(err, ErrBusNotInitialized) {
			t.Fatalf("Subscribe = %v, want ErrBusNotInitialized", err)
		}
		if _, err := b.SubscribeWithBuffer(1); !errors.Is(err, ErrBusNotInitialized) {
			t.Fatalf("SubscribeWithBuffer = %v, want ErrBusNotInitialized", err)
		}
		b.Close()
		if !b.IsClosed() || b.DrainDroppedDelta() != 0 || b.Stats() != (SystemBusStats{Closed: true}) {
			t.Fatal("uninitialized bus must report closed and zero stats")
		}
	}

	var zeroSub SystemSubscription
	var nilSub *SystemSubscription
	for _, s := range []*SystemSubscription{&zeroSub, nilSub} {
		checkUninitializedSubscription(t, s)
	}

	bus, err := NewSystemBus(SystemBusConfig{DefaultSubscriberBuffer: 1})
	if err != nil {
		t.Fatalf("NewSystemBus failed: %v", err)
	}
	defer bus.Close()
	if err := bus.Publish(nil); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("Publish(nil) = %v, want ErrInvalidEvent", err)
	}
	if err := bus.Publish(&TaskCompleted{}); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("Publish(zero) = %v, want ErrInvalidEvent", err)
	}
	if _, err := bus.SubscribeWithBuffer(0); !errors.Is(err, ErrInvalidBusConfig) {
		t.Fatalf("SubscribeWithBuffer(0) = %v, want ErrInvalidBusConfig", err)
	}
	sub, err := bus.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	var nilCtx context.Context
	if _, _, err := sub.Next(nilCtx); !errors.Is(err, ErrNilContext) {
		t.Fatalf("Next(nil) = %v, want ErrNilContext", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := sub.Next(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next(canceled) = %v, want context.Canceled", err)
	}
}

func checkUninitializedSubscription(t *testing.T, s *SystemSubscription) {
	t.Helper()
	if _, _, err := s.Next(context.Background()); !errors.Is(err, ErrSubscriptionNotInitialized) {
		t.Fatalf("Next = %v, want ErrSubscriptionNotInitialized", err)
	}
	s.Close()
	if !s.IsClosed() || s.Delivered() != 0 || s.Dropped() != 0 || s.DrainDroppedDelta() != 0 {
		t.Fatal("uninitialized subscription must report closed and zero counters")
	}
}

func TestSystemBusBroadcastDropAndCount(t *testing.T) {
	bus, err := NewSystemBus(SystemBusConfig{DefaultSubscriberBuffer: 4})
	if err != nil {
		t.Fatalf("NewSystemBus failed: %v", err)
	}
	slow, err := bus.SubscribeWithBuffer(1)
	if err != nil {
		t.Fatalf("SubscribeWithBuffer failed: %v", err)
	}
	fast, err := bus.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}

	id := mustTaskID(t, 9)
	published := []Event{mustAdded(t, 1, id), mustProgress(t, 2, id, 10), mustGlobalStat(t, 3, 1), mustCompleted(t, 4, id)}
	for _, ev := range published {
		if err := bus.Publish(ev); err != nil {
			t.Fatalf("Publish failed: %v", err)
		}
	}

	if slow.Delivered() != 1 || slow.Dropped() != 3 || fast.Delivered() != 4 || fast.Dropped() != 0 {
		t.Fatalf("slow=%d/%d fast=%d/%d", slow.Delivered(), slow.Dropped(), fast.Delivered(), fast.Dropped())
	}
	if d := slow.DrainDroppedDelta(); d != 3 {
		t.Fatalf("slow.DrainDroppedDelta() = %d, want 3", d)
	}
	if d := slow.DrainDroppedDelta(); d != 0 {
		t.Fatalf("second slow.DrainDroppedDelta() = %d, want 0", d)
	}
	if d := bus.DrainDroppedDelta(); d != 3 {
		t.Fatalf("bus.DrainDroppedDelta() = %d, want 3", d)
	}
	if d := bus.DrainDroppedDelta(); d != 0 {
		t.Fatalf("second bus.DrainDroppedDelta() = %d, want 0", d)
	}
	stats := bus.Stats()
	if stats.Published != 4 || stats.Delivered != 5 || stats.Dropped != 3 || stats.ActiveSubscribers != 2 || stats.Closed {
		t.Fatalf("Stats() = %+v", stats)
	}

	ctx := context.Background()
	if ev, ok, err := slow.Next(ctx); err != nil || !ok || ev != published[0] {
		t.Fatalf("slow.Next() = %v, %v, %v", ev, ok, err)
	}
	var got []Event
	bus.Close()
	for ev, err := range fast.All(ctx) {
		if err != nil {
			t.Fatalf("fast.All error: %v", err)
		}
		got = append(got, ev)
	}
	if len(got) != len(published) {
		t.Fatalf("fast drained %d events after Close, want %d", len(got), len(published))
	}
	for i := range got {
		if got[i] != published[i] {
			t.Fatalf("fast[%d] = %v, want %v", i, got[i], published[i])
		}
	}
}

func TestSystemBusSubscriberLimitAndClose(t *testing.T) {
	bus, err := NewSystemBus(SystemBusConfig{DefaultSubscriberBuffer: 2, MaxSubscribers: 1})
	if err != nil {
		t.Fatalf("NewSystemBus failed: %v", err)
	}
	first, err := bus.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	if _, err := bus.Subscribe(); !errors.Is(err, ErrBusSubscriberLimit) {
		t.Fatalf("second Subscribe = %v, want ErrBusSubscriberLimit", err)
	}
	first.Close()
	first.Close()
	if !first.IsClosed() {
		t.Fatal("closed subscription must report IsClosed")
	}
	if ev, ok, err := first.Next(context.Background()); ev != nil || ok || err != nil {
		t.Fatalf("Next on closed subscription = %v, %v, %v", ev, ok, err)
	}
	second, err := bus.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe after Close failed: %v", err)
	}

	bus.Close()
	bus.Close()
	if !bus.IsClosed() || !second.IsClosed() {
		t.Fatal("bus Close must close bus and remaining subscriptions")
	}
	second.Close()
	if err := bus.Publish(mustGlobalStat(t, 1, 1)); !errors.Is(err, ErrBusClosed) {
		t.Fatalf("Publish after Close = %v, want ErrBusClosed", err)
	}
	if _, err := bus.Subscribe(); !errors.Is(err, ErrBusClosed) {
		t.Fatalf("Subscribe after Close = %v, want ErrBusClosed", err)
	}
	if st := bus.Stats(); !st.Closed || st.ActiveSubscribers != 0 {
		t.Fatalf("Stats after Close = %+v", st)
	}
}

func TestSystemBusAllStopsOnContextCancel(t *testing.T) {
	defer goleak.VerifyNone(t)
	bus, err := NewSystemBus(SystemBusConfig{DefaultSubscriberBuffer: 4})
	if err != nil {
		t.Fatalf("NewSystemBus failed: %v", err)
	}
	defer bus.Close()
	sub, err := bus.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	if err := bus.Publish(mustGlobalStat(t, 1, 1)); err != nil {
		t.Fatalf("Publish failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var seen int
	var gotErr error
	for ev, err := range sub.All(ctx) {
		if err != nil {
			gotErr = err
			break
		}
		if ev == nil {
			t.Fatal("All yielded nil event without error")
		}
		seen++
		cancel()
	}
	if seen != 1 || !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("seen=%d err=%v, want 1 and context.Canceled", seen, gotErr)
	}
}

func TestSystemBusConcurrentPublishSubscribeStress(t *testing.T) {
	defer goleak.VerifyNone(t)
	bus, err := NewSystemBus(SystemBusConfig{DefaultSubscriberBuffer: 8})
	if err != nil {
		t.Fatalf("NewSystemBus failed: %v", err)
	}
	const publishers, perPublisher, consumers = 4, 200, 4
	var received atomic.Int64
	id := mustTaskID(t, 77)
	bursts := make([][]Event, publishers)
	for p := range publishers {
		for i := range perPublisher {
			bursts[p] = append(bursts[p], mustProgress(t, uint64(p*perPublisher+i+1), id, int64(i)))
		}
	}

	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if startErr := startBusConsumers(bus, n, consumers, &received); startErr != nil {
			return startErr
		}
		pubErr := conc.RunWait(ctx, func(_ context.Context, pn *conc.Nursery) error {
			for _, burst := range bursts {
				if goErr := pn.Go(func(context.Context) error {
					return publishBurst(bus, burst)
				}); goErr != nil {
					return goErr
				}
			}
			return churnSubscriptions(bus, 50)
		})
		bus.Close()
		return pubErr
	})
	if err != nil {
		t.Fatalf("stress failed: %v", err)
	}
	st := bus.Stats()
	if st.Published != publishers*perPublisher {
		t.Fatalf("Published = %d, want %d", st.Published, publishers*perPublisher)
	}
	if uint64(received.Load()) > st.Delivered {
		t.Fatalf("received %d > delivered %d", received.Load(), st.Delivered)
	}
}

func startBusConsumers(bus *SystemBus, n *conc.Nursery, consumers int, received *atomic.Int64) error {
	for range consumers {
		sub, err := bus.Subscribe()
		if err != nil {
			return err
		}
		if err := n.Go(func(ctx context.Context) error {
			return countSubscription(ctx, sub, received)
		}); err != nil {
			return err
		}
	}
	return nil
}

func countSubscription(ctx context.Context, sub *SystemSubscription, received *atomic.Int64) error {
	for _, err := range sub.All(ctx) {
		if err != nil {
			return err
		}
		received.Add(1)
	}
	return nil
}

func publishBurst(bus *SystemBus, burst []Event) error {
	for _, ev := range burst {
		if err := bus.Publish(ev); err != nil {
			return err
		}
	}
	return nil
}

func churnSubscriptions(bus *SystemBus, rounds int) error {
	for range rounds {
		sub, err := bus.SubscribeWithBuffer(1)
		if err != nil {
			return err
		}
		sub.DrainDroppedDelta()
		sub.Close()
	}
	return nil
}
