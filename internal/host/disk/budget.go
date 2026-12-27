package disk

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/ports"
)

var errAcquireAborted = errors.New("disk: acquire aborted")

const DefaultGlobalBufferBudgetBytes int64 = 64 << 20

type budgetWaiter struct {
	n       int64
	ready   chan struct{}
	granted bool
	inQueue bool
	prev    *budgetWaiter
	next    *budgetWaiter
}

type pressureFlusher struct {
	id uint64
	fn func()
}

//kakera:opaque
//kakera:failclosed
type GlobalBufferBudget struct {
	initialized bool
	inFlight    atomic.Int64
	peak        atomic.Int64
	waiterCount atomic.Int64

	mu          sync.Mutex
	limit       int64
	cur         int64
	peakVal     int64
	waitHead    *budgetWaiter
	waitTail    *budgetWaiter
	nextFlusher uint64
	flushers    []pressureFlusher
}

func NewGlobalBufferBudget(limitBytes int64) (*GlobalBufferBudget, error) {
	if limitBytes < 0 {
		return nil, fmt.Errorf("%w: buffer budget limit must be >= 0, got %d", ports.ErrInvalidArgument, limitBytes)
	}
	if limitBytes == 0 {
		limitBytes = DefaultGlobalBufferBudgetBytes
	}
	return &GlobalBufferBudget{
		initialized: true,
		limit:       limitBytes,
	}, nil
}

func (b *GlobalBufferBudget) IsValid() bool {
	return b != nil && b.initialized
}

func (b *GlobalBufferBudget) Limit() int64 {
	if !b.IsValid() {
		return 0
	}
	b.mu.Lock()
	limit := b.limit
	b.mu.Unlock()
	return limit
}

// SetLimit rejects shrinking below any queued waiter's request to prevent permanent FIFO head-of-line deadlock, and invokes pressure flushers outside b.mu to prevent re-entrant lock deadlock; over-limit bytes drain best-effort as in-flight blocks flush.
func (b *GlobalBufferBudget) SetLimit(limitBytes int64) error {
	flushers, err := b.setLimit(limitBytes)
	if err != nil {
		return err
	}
	triggerPressureFlushers(flushers)
	return nil
}

func (b *GlobalBufferBudget) setLimit(limitBytes int64) ([]func(), error) {
	if !b.IsValid() {
		return nil, fmt.Errorf("%w: GlobalBufferBudget is not initialized", ports.ErrInvalidArgument)
	}
	if limitBytes < 0 {
		return nil, fmt.Errorf("%w: buffer budget limit must be >= 0, got %d", ports.ErrInvalidArgument, limitBytes)
	}
	if limitBytes == 0 {
		limitBytes = DefaultGlobalBufferBudgetBytes
	}

	b.mu.Lock()
	oldLimit := b.limit
	if limitBytes == oldLimit {
		b.mu.Unlock()
		return nil, nil
	}
	if limitBytes < oldLimit {
		if maxWait := b.maxQueuedWaiterLocked(); limitBytes < maxWait {
			b.mu.Unlock()
			return nil, fmt.Errorf("%w: buffer budget limit %d is below queued waiter request %d",
				ports.ErrInvalidArgument, limitBytes, maxWait)
		}
		b.limit = limitBytes
		var flushers []func()
		if b.cur > b.limit || b.waitHead != nil {
			flushers = b.snapshotFlushersLocked()
		}
		b.mu.Unlock()
		return flushers, nil
	}
	b.limit = limitBytes
	b.notifyWaitersLocked()
	b.mu.Unlock()
	return nil, nil
}

func (b *GlobalBufferBudget) InFlight() int64 {
	if !b.IsValid() {
		return 0
	}
	return b.inFlight.Load()
}

func (b *GlobalBufferBudget) PeakInFlight() int64 {
	if !b.IsValid() {
		return 0
	}
	return b.peak.Load()
}

func (b *GlobalBufferBudget) HasWaiters() bool {
	if !b.IsValid() {
		return false
	}
	return b.waiterCount.Load() > 0
}

func (b *GlobalBufferBudget) WaiterCount() int64 {
	if !b.IsValid() {
		return 0
	}
	return b.waiterCount.Load()
}

func (b *GlobalBufferBudget) ResetPeak() {
	if !b.IsValid() {
		return
	}
	b.mu.Lock()
	b.peakVal = b.cur
	b.peak.Store(b.cur)
	b.mu.Unlock()
}

func (b *GlobalBufferBudget) Acquire(ctx context.Context, bytes int64) error {
	return b.acquireUntil(ctx, nil, bytes)
}

func (b *GlobalBufferBudget) acquireUntil(ctx context.Context, stopCh <-chan struct{}, bytes int64) error {
	if err := b.validateAcquireArgs(ctx, bytes); err != nil {
		return err
	}
	if bytes == 0 {
		return checkAcquireAborted(ctx, stopCh)
	}

	b.mu.Lock()
	if bytes > b.limit {
		limit := b.limit
		b.mu.Unlock()
		return fmt.Errorf("%w: requested %d bytes exceeds budget limit %d", ports.ErrInvalidArgument, bytes, limit)
	}
	if err := checkAcquireAborted(ctx, stopCh); err != nil {
		b.mu.Unlock()
		return err
	}
	if b.waitHead == nil && bytes <= b.limit-b.cur {
		b.cur += bytes
		b.recordInFlightLocked()
		b.mu.Unlock()
		return nil
	}
	w := &budgetWaiter{
		n:     bytes,
		ready: make(chan struct{}),
	}
	b.pushTailLocked(w)
	flushers := b.snapshotFlushersLocked()
	b.mu.Unlock()

	triggerPressureFlushers(flushers)
	return b.awaitWaiter(ctx, stopCh, w)
}

func (b *GlobalBufferBudget) Release(bytes int64) {
	if !b.IsValid() || bytes <= 0 {
		return
	}
	b.mu.Lock()
	b.releaseLocked(bytes)
	b.mu.Unlock()
}

func (b *GlobalBufferBudget) registerFlusher(fn func()) uint64 {
	if !b.IsValid() || fn == nil {
		return 0
	}
	b.mu.Lock()
	b.nextFlusher++
	id := b.nextFlusher
	b.flushers = append(b.flushers, pressureFlusher{id: id, fn: fn})
	b.mu.Unlock()
	return id
}

func (b *GlobalBufferBudget) unregisterFlusher(id uint64) {
	if !b.IsValid() || id == 0 {
		return
	}
	b.mu.Lock()
	for i := range b.flushers {
		if b.flushers[i].id == id {
			last := len(b.flushers) - 1
			b.flushers[i] = b.flushers[last]
			b.flushers[last] = pressureFlusher{}
			b.flushers = b.flushers[:last]
			break
		}
	}
	b.mu.Unlock()
}

func (b *GlobalBufferBudget) validateAcquireArgs(ctx context.Context, bytes int64) error {
	if !b.IsValid() {
		return fmt.Errorf("%w: GlobalBufferBudget is not initialized", ports.ErrInvalidArgument)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ports.ErrInvalidArgument)
	}
	if bytes < 0 {
		return fmt.Errorf("%w: acquire bytes must be >= 0, got %d", ports.ErrInvalidArgument, bytes)
	}
	return nil
}

func checkAcquireAborted(ctx context.Context, stopCh <-chan struct{}) error {
	select {
	case <-stopCh:
		return errAcquireAborted
	default:
	}
	return ctx.Err()
}

func (b *GlobalBufferBudget) awaitWaiter(ctx context.Context, stopCh <-chan struct{}, w *budgetWaiter) error {
	select {
	case <-w.ready:
		if err := checkAcquireAborted(ctx, stopCh); err != nil {
			b.Release(w.n)
			return err
		}
		return nil
	case <-stopCh:
		return b.cancelWaiter(w, errAcquireAborted)
	case <-ctx.Done():
		return b.cancelWaiter(w, ctx.Err())
	}
}

func (b *GlobalBufferBudget) cancelWaiter(w *budgetWaiter, cancelErr error) error {
	b.mu.Lock()
	if w.granted {
		b.releaseLocked(w.n)
		b.mu.Unlock()
		return cancelErr
	}
	b.removeWaiterLocked(w)
	b.notifyWaitersLocked()
	b.mu.Unlock()
	return cancelErr
}

func (b *GlobalBufferBudget) releaseLocked(bytes int64) {
	b.cur -= bytes
	if b.cur < 0 {
		b.cur = 0
	}
	b.inFlight.Store(b.cur)
	b.notifyWaitersLocked()
}

func (b *GlobalBufferBudget) maxQueuedWaiterLocked() int64 {
	var maxN int64
	for w := b.waitHead; w != nil; w = w.next {
		if w.n > maxN {
			maxN = w.n
		}
	}
	return maxN
}

func (b *GlobalBufferBudget) notifyWaitersLocked() {
	for b.waitHead != nil {
		w := b.waitHead
		if w.n > b.limit-b.cur {
			break
		}
		b.removeWaiterLocked(w)
		b.cur += w.n
		b.recordInFlightLocked()
		w.granted = true
		close(w.ready)
	}
}

func (b *GlobalBufferBudget) recordInFlightLocked() {
	b.inFlight.Store(b.cur)
	if b.cur > b.peakVal {
		b.peakVal = b.cur
		b.peak.Store(b.cur)
	}
}

func (b *GlobalBufferBudget) pushTailLocked(w *budgetWaiter) {
	w.prev = b.waitTail
	w.next = nil
	w.inQueue = true
	if b.waitTail != nil {
		b.waitTail.next = w
	} else {
		b.waitHead = w
	}
	b.waitTail = w
	b.waiterCount.Add(1)
}

func (b *GlobalBufferBudget) removeWaiterLocked(w *budgetWaiter) {
	if !w.inQueue {
		return
	}
	w.inQueue = false
	if w.prev != nil {
		w.prev.next = w.next
	} else if b.waitHead == w {
		b.waitHead = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else if b.waitTail == w {
		b.waitTail = w.prev
	}
	w.prev = nil
	w.next = nil
	b.waiterCount.Add(-1)
}

func (b *GlobalBufferBudget) snapshotFlushersLocked() []func() {
	if len(b.flushers) == 0 {
		return nil
	}
	out := make([]func(), len(b.flushers))
	for i := range b.flushers {
		out[i] = b.flushers[i].fn
	}
	return out
}

func triggerPressureFlushers(flushers []func()) {
	for _, fn := range flushers {
		if fn != nil {
			fn()
		}
	}
}
