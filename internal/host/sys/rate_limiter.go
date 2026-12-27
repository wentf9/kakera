package sys

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

type byteRateLimiterWaiter struct {
	cancel context.CancelFunc
	woken  bool
}

type ByteRateLimiter struct {
	clock            ports.Clock
	minBurstBytes    int64
	mu               sync.Mutex
	limitBytesPerSec int64
	burst            float64
	tokens           float64
	last             time.Time
	waiters          []*byteRateLimiterWaiter
}

var _ ports.RateLimiter = (*ByteRateLimiter)(nil)

func NewByteRateLimiter(clock ports.Clock, limitBytesPerSec, minBurstBytes int64) *ByteRateLimiter {
	if minBurstBytes < 1 {
		minBurstBytes = 1
	}
	var last time.Time
	if clock != nil {
		last = clock.Now()
	}
	l := &ByteRateLimiter{
		clock:         clock,
		minBurstBytes: minBurstBytes,
		last:          last,
	}
	l.SetLimit(limitBytesPerSec)
	return l
}

func (l *ByteRateLimiter) SetLimit(bps int64) {
	if l == nil || l.clock == nil {
		return
	}
	if bps < 0 {
		bps = 0
	}
	l.mu.Lock()
	now := l.clock.Now()
	oldLimit := l.limitBytesPerSec
	if oldLimit > 0 {
		l.refillLocked(now)
	} else {
		l.last = now
	}
	l.limitBytesPerSec = bps
	shouldWake := false
	if bps == 0 {
		l.burst = 0
		l.tokens = 0
		shouldWake = true
	} else {
		l.burst = float64(max(bps, l.minBurstBytes))
		if oldLimit == 0 || l.tokens > l.burst {
			l.tokens = l.burst
		} else if oldLimit > 0 && bps > oldLimit {
			if l.tokens < 0 {
				l.tokens = 0
			}
			shouldWake = true
		}
	}
	var cancels []context.CancelFunc
	if shouldWake {
		cancels = l.wakeAllWaitersLocked()
	}
	l.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (l *ByteRateLimiter) refillLocked(now time.Time) {
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens = min(l.burst, l.tokens+elapsed.Seconds()*float64(l.limitBytesPerSec))
		l.last = now
	}
}

func (l *ByteRateLimiter) wakeAllWaitersLocked() []context.CancelFunc {
	if len(l.waiters) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(l.waiters))
	for _, w := range l.waiters {
		w.woken = true
		if w.cancel != nil {
			cancels = append(cancels, w.cancel)
			w.cancel = nil
		}
	}
	clear(l.waiters)
	l.waiters = l.waiters[:0]
	return cancels
}

func (l *ByteRateLimiter) removeWaiterLocked(target *byteRateLimiterWaiter) {
	for i, w := range l.waiters {
		if w == target {
			last := len(l.waiters) - 1
			l.waiters[i] = l.waiters[last]
			l.waiters[last] = nil
			l.waiters = l.waiters[:last]
			return
		}
	}
}

func (l *ByteRateLimiter) WaitN(ctx context.Context, n int64) error {
	if l == nil || l.clock == nil || n <= 0 {
		return nil
	}
	remaining := float64(n)
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.mu.Lock()
		if l.limitBytesPerSec <= 0 {
			l.mu.Unlock()
			return nil
		}
		l.refillLocked(l.clock.Now())
		chunk := min(remaining, l.burst)
		l.tokens -= chunk
		remaining -= chunk
		if l.tokens >= 0 {
			l.mu.Unlock()
			continue
		}
		wait := computeByteTokenWait(-l.tokens, l.limitBytesPerSec)
		sleepCtx, sleepCancel := context.WithCancel(ctx)
		w := &byteRateLimiterWaiter{cancel: sleepCancel}
		l.waiters = append(l.waiters, w)
		l.mu.Unlock()

		sleepErr := l.clock.Sleep(sleepCtx, wait)
		sleepCancel()

		l.mu.Lock()
		l.removeWaiterLocked(w)
		woken := w.woken
		if ctx.Err() != nil && l.limitBytesPerSec > 0 {
			l.tokens = min(l.burst, l.tokens+chunk)
		}
		l.mu.Unlock()

		if err := ctx.Err(); err != nil {
			return err
		}
		if sleepErr != nil && !woken {
			return sleepErr
		}
	}
	return nil
}

func computeByteTokenWait(deficit float64, limit int64) time.Duration {
	if deficit <= 0 || limit <= 0 {
		return time.Nanosecond
	}
	waitNs := math.Ceil((deficit / float64(limit)) * float64(time.Second))
	if math.IsNaN(waitNs) || waitNs <= 1 {
		return time.Nanosecond
	}
	const maxWait = float64(time.Duration(1 << 62))
	if waitNs >= maxWait {
		return time.Duration(1 << 62)
	}
	return time.Duration(waitNs)
}
