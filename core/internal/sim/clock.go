package sim

import (
	"container/heap"
	"context"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.Clock = (*SynctestClock)(nil)
	_ ports.Timer = (*synctestTimer)(nil)
	_ ports.Timer = (*manualTimer)(nil)
)

type clockMode uint8

const (
	clockModeSynctest clockMode = iota + 1
	clockModeManual
)

func defaultSimBaseTime() time.Time {
	return time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
}

// SynctestClock offsets synctest's 2000-01-01 bubble epoch to post-2026 so Snowflake TaskIDs succeed without wall-clock waits.
type SynctestClock struct {
	mode clockMode

	base   time.Time
	origin time.Time

	mu       sync.Mutex
	now      time.Time
	nextSeq  uint64
	timers   manualTimerHeap
	notifyCh chan struct{}
}

func NewSynctestClock(base time.Time) *SynctestClock {
	if base.IsZero() {
		base = defaultSimBaseTime()
	}
	return &SynctestClock{
		mode:   clockModeSynctest,
		base:   base,
		origin: time.Now(),
	}
}

func NewManualClock(base time.Time) *SynctestClock {
	if base.IsZero() {
		base = defaultSimBaseTime()
	}
	return &SynctestClock{
		mode:     clockModeManual,
		now:      base,
		notifyCh: make(chan struct{}),
	}
}

func (c *SynctestClock) IsManual() bool {
	return c != nil && c.mode == clockModeManual
}

func (c *SynctestClock) Now() time.Time {
	if c == nil {
		return time.Time{}
	}
	if c.mode == clockModeManual {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.now
	}
	return c.base.Add(time.Since(c.origin))
}

func (c *SynctestClock) Since(t time.Time) time.Duration {
	if c == nil {
		return 0
	}
	return c.Now().Sub(t)
}

func (c *SynctestClock) NewTimer(d time.Duration) ports.Timer {
	if c == nil || c.mode != clockModeManual {
		return c.newSynctestTimer(d)
	}
	return c.newManualTimer(d)
}

func (c *SynctestClock) Sleep(ctx context.Context, d time.Duration) error {
	if c == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	if c.mode == clockModeSynctest {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t := c.newManualTimer(d)
	defer t.Stop()
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *SynctestClock) Advance(d time.Duration) {
	if c == nil || c.mode != clockModeManual || d <= 0 {
		return
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.fireDueLocked()
	c.broadcastLocked()
	c.mu.Unlock()
}

func (c *SynctestClock) AdvanceNext() (time.Duration, bool) {
	if c == nil || c.mode != clockModeManual {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		return 0, false
	}
	earliest := c.timers[0].deadline
	delta := earliest.Sub(c.now)
	if delta > 0 {
		c.now = earliest
	}
	c.fireDueLocked()
	c.broadcastLocked()
	return max(delta, 0), true
}

func (c *SynctestClock) SetTime(t time.Time) {
	if c == nil || c.mode != clockModeManual {
		return
	}
	c.mu.Lock()
	c.now = t
	c.fireDueLocked()
	c.broadcastLocked()
	c.mu.Unlock()
}

func (c *SynctestClock) PendingTimers() int {
	if c == nil || c.mode != clockModeManual {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

func (c *SynctestClock) WaitForPendingTimers(ctx context.Context, want int) error {
	if c == nil || ctx == nil || c.mode != clockModeManual {
		return ports.ErrInvalidArgument
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.mu.Lock()
		if len(c.timers) >= want {
			c.mu.Unlock()
			return nil
		}
		ch := c.notifyCh
		c.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *SynctestClock) fireDueLocked() {
	for len(c.timers) > 0 && !c.timers[0].deadline.After(c.now) {
		mt := heap.Pop(&c.timers).(*manualTimer)
		mt.active = false
		mt.index = -1
		select {
		case mt.ch <- mt.deadline:
		default:
		}
	}
}

func (c *SynctestClock) broadcastLocked() {
	close(c.notifyCh)
	c.notifyCh = make(chan struct{})
}

type synctestTimer struct {
	clock  *SynctestClock
	ch     chan time.Time
	mu     sync.Mutex
	timer  *time.Timer
	active bool
	gen    uint64
}

func (c *SynctestClock) newSynctestTimer(d time.Duration) *synctestTimer {
	st := &synctestTimer{
		clock: c,
		ch:    make(chan time.Time, 1),
	}
	st.scheduleLocked(d)
	return st
}

func (t *synctestTimer) scheduleLocked(d time.Duration) {
	t.gen++
	myGen := t.gen
	if d <= 0 {
		t.active = false
		t.timer = nil
		now := t.clock.Now()
		select {
		case t.ch <- now:
		default:
		}
		return
	}
	t.active = true
	t.timer = time.AfterFunc(d, func() {
		t.mu.Lock()
		if !t.active || t.gen != myGen {
			t.mu.Unlock()
			return
		}
		t.active = false
		now := t.clock.Now()
		select {
		case t.ch <- now:
		default:
		}
		t.mu.Unlock()
	})
}

func (t *synctestTimer) C() <-chan time.Time {
	return t.ch
}

func (t *synctestTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	wasActive := t.active
	t.gen++
	t.active = false
	if t.timer != nil {
		if !t.timer.Stop() {
			wasActive = false
		}
		t.timer = nil
	}
	return wasActive
}

func (t *synctestTimer) Reset(d time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	wasActive := t.active
	t.active = false
	if t.timer != nil {
		if !t.timer.Stop() {
			wasActive = false
		}
		t.timer = nil
	}
	select {
	case <-t.ch:
	default:
	}
	t.scheduleLocked(d)
	return wasActive
}

type manualTimer struct {
	clock    *SynctestClock
	ch       chan time.Time
	deadline time.Time
	seq      uint64
	index    int
	active   bool
}

func (c *SynctestClock) newManualTimer(d time.Duration) *manualTimer {
	mt := &manualTimer{
		clock: c,
		ch:    make(chan time.Time, 1),
		index: -1,
	}
	c.mu.Lock()
	if d <= 0 {
		mt.ch <- c.now
	} else {
		c.nextSeq++
		mt.deadline = c.now.Add(d)
		mt.seq = c.nextSeq
		mt.active = true
		heap.Push(&c.timers, mt)
		c.broadcastLocked()
	}
	c.mu.Unlock()
	return mt
}

func (t *manualTimer) C() <-chan time.Time {
	return t.ch
}

func (t *manualTimer) Stop() bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.active {
		return false
	}
	heap.Remove(&c.timers, t.index)
	t.active = false
	t.index = -1
	c.broadcastLocked()
	return true
}

func (t *manualTimer) Reset(d time.Duration) bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := t.active
	if t.active {
		heap.Remove(&c.timers, t.index)
		t.active = false
		t.index = -1
	}
	select {
	case <-t.ch:
	default:
	}
	if d <= 0 {
		t.ch <- c.now
	} else {
		c.nextSeq++
		t.deadline = c.now.Add(d)
		t.seq = c.nextSeq
		t.active = true
		heap.Push(&c.timers, t)
	}
	c.broadcastLocked()
	return wasActive
}

type manualTimerHeap []*manualTimer

func (h manualTimerHeap) Len() int { return len(h) }

func (h manualTimerHeap) Less(i, j int) bool {
	if !h[i].deadline.Equal(h[j].deadline) {
		return h[i].deadline.Before(h[j].deadline)
	}
	return h[i].seq < h[j].seq
}

func (h manualTimerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *manualTimerHeap) Push(x any) {
	mt := x.(*manualTimer)
	mt.index = len(*h)
	*h = append(*h, mt)
}

func (h *manualTimerHeap) Pop() any {
	old := *h
	n := len(old)
	mt := old[n-1]
	old[n-1] = nil
	mt.index = -1
	*h = old[:n-1]
	return mt
}
