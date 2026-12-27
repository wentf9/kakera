package limiter

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeSleeper struct {
	ctx    context.Context
	wakeAt time.Time
	ch     chan struct{}
}

type fakeClock struct {
	mu       sync.Mutex
	now      time.Time
	sleepers []*fakeSleeper
	notifyCh chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		now:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		notifyCh: make(chan struct{}),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}

	c.mu.Lock()
	s := &fakeSleeper{
		ctx:    ctx,
		wakeAt: c.now.Add(d),
		ch:     make(chan struct{}),
	}
	c.sleepers = append(c.sleepers, s)
	c.broadcastLocked()
	c.mu.Unlock()

	select {
	case <-s.ch:
		return nil
	case <-ctx.Done():
		c.removeSleeper(s)
		return ctx.Err()
	}
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.wakeDueLocked()
	c.broadcastLocked()
	c.mu.Unlock()
}

func (c *fakeClock) SetTime(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.wakeDueLocked()
	c.broadcastLocked()
	c.mu.Unlock()
}

func sleeperActive(s *fakeSleeper) bool {
	select {
	case <-s.ctx.Done():
		return false
	default:
		return true
	}
}

func (c *fakeClock) activeSleeperCountLocked() int {
	n := 0
	for _, s := range c.sleepers {
		if sleeperActive(s) {
			n++
		}
	}
	return n
}

func (c *fakeClock) SleeperCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeSleeperCountLocked()
}

func (c *fakeClock) WaitForSleepers(t *testing.T, want int) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		if c.activeSleeperCountLocked() >= want {
			c.mu.Unlock()
			return
		}
		ch := c.notifyCh
		c.mu.Unlock()

		select {
		case <-ch:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d sleepers (have %d)", want, c.SleeperCount())
		}
	}
}

func (c *fakeClock) AdvanceNext() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var earliest time.Time
	found := false
	for _, s := range c.sleepers {
		if !sleeperActive(s) {
			continue
		}
		if !found || s.wakeAt.Before(earliest) {
			earliest = s.wakeAt
			found = true
		}
	}
	if !found {
		return 0, false
	}
	delta := earliest.Sub(c.now)
	if delta > 0 {
		c.now = earliest
	}
	c.wakeDueLocked()
	c.broadcastLocked()
	return delta, true
}

func (c *fakeClock) removeSleeper(target *fakeSleeper) {
	c.mu.Lock()
	for i, s := range c.sleepers {
		if s == target {
			copy(c.sleepers[i:], c.sleepers[i+1:])
			c.sleepers[len(c.sleepers)-1] = nil
			c.sleepers = c.sleepers[:len(c.sleepers)-1]
			c.broadcastLocked()
			break
		}
	}
	c.mu.Unlock()
}

func (c *fakeClock) wakeDueLocked() {
	kept := c.sleepers[:0]
	for _, s := range c.sleepers {
		if !s.wakeAt.After(c.now) {
			close(s.ch)
			continue
		}
		kept = append(kept, s)
	}
	for i := len(kept); i < len(c.sleepers); i++ {
		c.sleepers[i] = nil
	}
	c.sleepers = kept
}

func (c *fakeClock) broadcastLocked() {
	close(c.notifyCh)
	c.notifyCh = make(chan struct{})
}

func driveUntilClosed(t *testing.T, clk *fakeClock, done <-chan struct{}) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-done:
			return
		default:
		}
		if _, ok := clk.AdvanceNext(); ok {
			continue
		}
		clk.mu.Lock()
		if clk.activeSleeperCountLocked() > 0 {
			clk.mu.Unlock()
			continue
		}
		ch := clk.notifyCh
		clk.mu.Unlock()

		select {
		case <-done:
			return
		case <-ch:
		case <-deadline.C:
			t.Fatal("timed out driving fakeClock until completion")
		}
	}
}

type failingClock struct {
	now time.Time
	err error
}

func (c failingClock) Now() time.Time                             { return c.now }
func (c failingClock) Sleep(context.Context, time.Duration) error { return c.err }
