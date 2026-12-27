package events

import (
	"context"
	"fmt"
	"iter"
	"sync"
	"sync/atomic"
)

const UnlimitedSubscribers = 0

type SystemBusConfig struct {
	DefaultSubscriberBuffer int
	MaxSubscribers          int
}

type SystemBusStats struct {
	Published, Delivered, Dropped uint64
	ActiveSubscribers             int
	Closed                        bool
}

//kakera:opaque
//kakera:failclosed
type SystemBus struct {
	defaultBuf, maxSubs         int
	mu                          sync.RWMutex
	initialized, closed         bool
	nextSubID                   uint64
	subs                        map[uint64]*SystemSubscription
	published, delivered, drops atomic.Uint64
	lastDropReport              atomic.Uint64
}

//kakera:opaque
//kakera:failclosed
type SystemSubscription struct {
	id                             uint64
	bus                            *SystemBus
	ch                             chan Event
	initialized, closed            bool
	delivered, dropped, lastReport atomic.Uint64
}

func NewSystemBus(cfg SystemBusConfig) (*SystemBus, error) {
	if cfg.DefaultSubscriberBuffer <= 0 || cfg.MaxSubscribers < 0 {
		return nil, ErrInvalidBusConfig
	}
	return &SystemBus{
		defaultBuf:  cfg.DefaultSubscriberBuffer,
		maxSubs:     cfg.MaxSubscribers,
		initialized: true,
		subs:        make(map[uint64]*SystemSubscription),
	}, nil
}

func (b *SystemBus) Publish(ev Event) error {
	if b == nil || !b.initialized {
		return ErrBusNotInitialized
	}
	if ev == nil || !ev.IsValid() {
		return ErrInvalidEvent
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return ErrBusClosed
	}
	b.published.Add(1)
	for _, sub := range b.subs {
		select {
		case sub.ch <- ev:
			sub.delivered.Add(1)
			b.delivered.Add(1)
		default:
			sub.dropped.Add(1)
			b.drops.Add(1)
		}
	}
	return nil
}

func (b *SystemBus) Subscribe() (*SystemSubscription, error) {
	if b == nil || !b.initialized {
		return nil, ErrBusNotInitialized
	}
	return b.SubscribeWithBuffer(b.defaultBuf)
}

func (b *SystemBus) SubscribeWithBuffer(buffer int) (*SystemSubscription, error) {
	if b == nil || !b.initialized {
		return nil, ErrBusNotInitialized
	}
	if buffer <= 0 {
		return nil, fmt.Errorf("%w: buffer must be positive", ErrInvalidBusConfig)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrBusClosed
	}
	if b.maxSubs > 0 && len(b.subs) >= b.maxSubs {
		return nil, fmt.Errorf("%w: subscribers count %d reached limit %d", ErrBusSubscriberLimit, len(b.subs), b.maxSubs)
	}
	b.nextSubID++
	sub := &SystemSubscription{id: b.nextSubID, bus: b, ch: make(chan Event, buffer), initialized: true}
	b.subs[sub.id] = sub
	return sub, nil
}

func (b *SystemBus) Close() {
	if b == nil || !b.initialized {
		return
	}
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		for _, sub := range b.subs {
			if !sub.closed {
				sub.closed = true
				close(sub.ch)
			}
		}
		clear(b.subs)
	}
	b.mu.Unlock()
}

func (b *SystemBus) IsClosed() bool {
	if b == nil || !b.initialized {
		return true
	}
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	return closed
}

func (b *SystemBus) DrainDroppedDelta() uint64 {
	if b == nil || !b.initialized {
		return 0
	}
	return drainDelta(&b.drops, &b.lastDropReport)
}

func (b *SystemBus) Stats() SystemBusStats {
	if b == nil || !b.initialized {
		return SystemBusStats{Closed: true}
	}
	b.mu.RLock()
	active, closed := len(b.subs), b.closed
	b.mu.RUnlock()
	return SystemBusStats{
		Published:         b.published.Load(),
		Delivered:         b.delivered.Load(),
		Dropped:           b.drops.Load(),
		ActiveSubscribers: active,
		Closed:            closed,
	}
}

func (s *SystemSubscription) Next(ctx context.Context) (Event, bool, error) {
	if s == nil || !s.initialized {
		return nil, false, ErrSubscriptionNotInitialized
	}
	if ctx == nil {
		return nil, false, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	select {
	case ev, ok := <-s.ch:
		if !ok {
			return nil, false, nil
		}
		return ev, true, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

func (s *SystemSubscription) All(ctx context.Context) iter.Seq2[Event, error] {
	return iterNextStream(ctx, s.Next)
}

func (s *SystemSubscription) Delivered() uint64 {
	if s == nil || !s.initialized {
		return 0
	}
	return s.delivered.Load()
}

func (s *SystemSubscription) Dropped() uint64 {
	if s == nil || !s.initialized {
		return 0
	}
	return s.dropped.Load()
}

// DrainDroppedDelta signals missed broadcasts; a non-zero delta requires callers to trigger a full state resync.
func (s *SystemSubscription) DrainDroppedDelta() uint64 {
	if s == nil || !s.initialized {
		return 0
	}
	return drainDelta(&s.dropped, &s.lastReport)
}

func (s *SystemSubscription) Close() {
	if s == nil || !s.initialized || s.bus == nil {
		return
	}
	b := s.bus
	b.mu.Lock()
	if !s.closed {
		s.closed = true
		delete(b.subs, s.id)
		close(s.ch)
	}
	b.mu.Unlock()
}

func (s *SystemSubscription) IsClosed() bool {
	if s == nil || !s.initialized || s.bus == nil {
		return true
	}
	s.bus.mu.RLock()
	closed := s.closed
	s.bus.mu.RUnlock()
	return closed
}

func drainDelta(total, last *atomic.Uint64) uint64 {
	for {
		cur, prev := total.Load(), last.Load()
		if cur <= prev {
			return 0
		}
		if last.CompareAndSwap(prev, cur) {
			return cur - prev
		}
	}
}
