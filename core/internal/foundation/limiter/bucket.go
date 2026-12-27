package limiter

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

var (
	_ Clock             = (ports.Clock)(nil)
	_ ports.RateLimiter = (*Bucket)(nil)
)

const (
	UnlimitedRate int64 = 0
	AutoBurst     int64 = 0

	maxSleepDuration = time.Duration(1 << 62)
)

type bucketWaiter struct {
	need   int64
	cancel context.CancelFunc
	woken  bool
}

//kakera:opaque
//kakera:failclosed
type Bucket struct {
	mu            sync.Mutex
	clk           Clock
	limit         int64
	explicitBurst int64
	tokens        float64
	last          time.Time
	queue         []*bucketWaiter
	queueChanged  chan struct{}
	initialized   bool
}

func NewBucket(clk Clock, bytesPerSec int64, burst int64) (*Bucket, error) {
	if clk == nil {
		return nil, ErrNilClock
	}
	if bytesPerSec < 0 {
		return nil, ErrInvalidLimit
	}
	if burst < 0 {
		return nil, ErrInvalidBurst
	}
	now := clk.Now()
	b := &Bucket{
		clk:           clk,
		limit:         bytesPerSec,
		explicitBurst: burst,
		last:          now,
		queueChanged:  make(chan struct{}),
		initialized:   true,
	}
	if bytesPerSec > 0 {
		b.tokens = float64(b.effectiveBurstLocked())
	}
	return b, nil
}

func (b *Bucket) IsValid() bool {
	return b != nil && b.initialized
}

func (b *Bucket) Limit() int64 {
	if b == nil || !b.initialized {
		return 0
	}
	b.mu.Lock()
	limit := b.limit
	b.mu.Unlock()
	return limit
}

func (b *Bucket) Burst() int64 {
	if b == nil || !b.initialized {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit == UnlimitedRate {
		return b.explicitBurst
	}
	return b.effectiveBurstLocked()
}

func (b *Bucket) SetLimit(bytesPerSec int64) error {
	if b == nil || !b.initialized {
		return ErrBucketNotInitialized
	}
	if bytesPerSec < 0 {
		return ErrInvalidLimit
	}

	b.mu.Lock()
	if b.limit == bytesPerSec {
		b.mu.Unlock()
		return nil
	}
	now := b.clk.Now()
	oldLimit := b.limit
	if oldLimit > 0 {
		b.refillLocked(now)
	} else {
		b.last = now
	}
	b.limit = bytesPerSec
	switch {
	case bytesPerSec == UnlimitedRate:
		b.tokens = 0
	case oldLimit == UnlimitedRate:
		b.tokens = float64(b.effectiveBurstLocked())
	default:
		if eff := float64(b.effectiveBurstLocked()); b.tokens > eff {
			b.tokens = eff
		}
	}
	cancels := b.wakeAllWaitersLocked()
	b.mu.Unlock()

	invokeCancels(cancels)
	return nil
}

func (b *Bucket) SetBurst(burst int64) error {
	if b == nil || !b.initialized {
		return ErrBucketNotInitialized
	}
	if burst < 0 {
		return ErrInvalidBurst
	}

	b.mu.Lock()
	if b.explicitBurst == burst {
		b.mu.Unlock()
		return nil
	}
	if b.limit > 0 {
		b.refillLocked(b.clk.Now())
	}
	b.explicitBurst = burst
	if b.limit > 0 {
		if eff := float64(b.effectiveBurstLocked()); b.tokens > eff {
			b.tokens = eff
		}
	}
	cancels := b.wakeAllWaitersLocked()
	b.mu.Unlock()

	invokeCancels(cancels)
	return nil
}

func (b *Bucket) WaitN(ctx context.Context, n int64) error {
	if b == nil || !b.initialized {
		return ErrBucketNotInitialized
	}
	if ctx == nil {
		return ErrNilContext
	}
	if n < 0 {
		return ErrInvalidAmount
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}

	remaining := n
	var consumedTotal int64
	for remaining > 0 {
		consumed, err := b.waitOneChunk(ctx, remaining)
		if err != nil {
			if consumedTotal > 0 {
				b.refund(consumedTotal)
			}
			return err
		}
		remaining -= consumed
		consumedTotal += consumed
	}
	return nil
}

func (b *Bucket) waitOneChunk(ctx context.Context, remaining int64) (int64, error) {
	var w *bucketWaiter
	defer func() {
		if w != nil {
			b.cleanupAbortedWaiter(w)
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}

		res, nextW := b.tryAcquireOrPlan(ctx, w, remaining)
		w = nextW
		if res.done {
			w = nil
			return res.consumed, nil
		}
		if err := b.awaitStep(ctx, w, res); err != nil {
			return 0, err
		}
	}
}

type acquirePlan struct {
	done        bool
	consumed    int64
	waitDur     time.Duration
	sleepCtx    context.Context
	sleepCancel context.CancelFunc
	queueCh     <-chan struct{}
}

func (b *Bucket) tryAcquireOrPlan(ctx context.Context, w *bucketWaiter, remaining int64) (acquirePlan, *bucketWaiter) {
	b.mu.Lock()
	if b.limit == UnlimitedRate {
		var cancels []context.CancelFunc
		if w != nil {
			cancels = b.removeWaiterLocked(w, false)
		}
		b.mu.Unlock()
		invokeCancels(cancels)
		return acquirePlan{done: true, consumed: remaining}, nil
	}

	b.refillLocked(b.clk.Now())
	effBurst := b.effectiveBurstLocked()
	chunk := min(remaining, effBurst)

	if w == nil && len(b.queue) == 0 && b.tokens >= float64(chunk) {
		b.tokens -= float64(chunk)
		b.mu.Unlock()
		return acquirePlan{done: true, consumed: chunk}, nil
	}

	if w == nil {
		w = &bucketWaiter{need: chunk}
		b.queue = append(b.queue, w)
	} else {
		w.need = chunk
		w.woken = false
	}

	if b.queue[0] == w && b.tokens >= float64(chunk) {
		b.tokens -= float64(chunk)
		cancels := b.removeWaiterLocked(w, true)
		b.mu.Unlock()
		invokeCancels(cancels)
		return acquirePlan{done: true, consumed: chunk}, nil
	}

	waitDur := b.waitDurationLocked(w, effBurst)
	if waitDur <= 0 {
		ch := b.queueChanged
		b.mu.Unlock()
		return acquirePlan{queueCh: ch}, w
	}

	sleepCtx, sleepCancel := context.WithCancel(ctx)
	w.cancel = sleepCancel
	b.mu.Unlock()
	return acquirePlan{waitDur: waitDur, sleepCtx: sleepCtx, sleepCancel: sleepCancel}, w
}

func (b *Bucket) awaitStep(ctx context.Context, w *bucketWaiter, plan acquirePlan) error {
	if plan.queueCh != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-plan.queueCh:
			return nil
		}
	}

	sleepErr := b.clk.Sleep(plan.sleepCtx, plan.waitDur)
	plan.sleepCancel()

	b.mu.Lock()
	w.cancel = nil
	woken := w.woken
	b.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if sleepErr != nil && !woken {
		return sleepErr
	}
	return nil
}

func (b *Bucket) cleanupAbortedWaiter(w *bucketWaiter) {
	b.mu.Lock()
	cancels := b.removeWaiterLocked(w, false)
	b.mu.Unlock()
	invokeCancels(cancels)
}

func (b *Bucket) activeBurst() (int64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit == UnlimitedRate {
		return 0, false
	}
	return b.effectiveBurstLocked(), true
}

func (b *Bucket) refund(amount int64) {
	if b == nil || !b.initialized || amount <= 0 {
		return
	}
	b.mu.Lock()
	if b.limit == UnlimitedRate {
		b.mu.Unlock()
		return
	}
	b.refillLocked(b.clk.Now())
	effBurst := float64(b.effectiveBurstLocked())
	b.tokens = min(effBurst, b.tokens+float64(amount))
	cancels := b.wakeAllWaitersLocked()
	b.mu.Unlock()
	invokeCancels(cancels)
}

func (b *Bucket) effectiveBurstLocked() int64 {
	if b.explicitBurst > AutoBurst {
		return b.explicitBurst
	}
	return max(int64(1), b.limit)
}

func (b *Bucket) refillLocked(now time.Time) {
	if b.limit <= 0 {
		return
	}
	elapsed := now.Sub(b.last)
	if elapsed <= 0 {
		return
	}
	b.last = now
	effBurst := float64(b.effectiveBurstLocked())
	added := (float64(elapsed) * float64(b.limit)) / float64(time.Second)
	if math.IsNaN(added) || added <= 0 {
		return
	}
	b.tokens = min(effBurst, b.tokens+added)
}

func (b *Bucket) waitDurationLocked(target *bucketWaiter, effBurst int64) time.Duration {
	var needed float64
	for _, q := range b.queue {
		needed += float64(min(q.need, effBurst))
		if q == target {
			break
		}
	}
	deficit := needed - b.tokens
	if deficit <= 0 {
		return 0
	}
	waitNs := math.Ceil((deficit / float64(b.limit)) * float64(time.Second))
	if math.IsNaN(waitNs) || waitNs <= 1 {
		return time.Nanosecond
	}
	if waitNs >= float64(maxSleepDuration) {
		return maxSleepDuration
	}
	return time.Duration(waitNs)
}

func (b *Bucket) removeWaiterLocked(target *bucketWaiter, consumed bool) []context.CancelFunc {
	idx := -1
	for i, q := range b.queue {
		if q == target {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	copy(b.queue[idx:], b.queue[idx+1:])
	b.queue[len(b.queue)-1] = nil
	b.queue = b.queue[:len(b.queue)-1]
	b.broadcastQueueChangedLocked()

	if !consumed {
		return b.wakeWaitersFromLocked(idx)
	}
	if len(b.queue) > 0 && b.tokens >= float64(min(b.queue[0].need, b.effectiveBurstLocked())) {
		return b.wakeSingleWaiterLocked(b.queue[0])
	}
	return nil
}

func (b *Bucket) wakeAllWaitersLocked() []context.CancelFunc {
	b.broadcastQueueChangedLocked()
	return b.wakeWaitersFromLocked(0)
}

func (b *Bucket) wakeWaitersFromLocked(start int) []context.CancelFunc {
	if start >= len(b.queue) {
		return nil
	}
	var cancels []context.CancelFunc
	for i := start; i < len(b.queue); i++ {
		q := b.queue[i]
		q.woken = true
		if q.cancel != nil {
			cancels = append(cancels, q.cancel)
			q.cancel = nil
		}
	}
	return cancels
}

func (b *Bucket) wakeSingleWaiterLocked(q *bucketWaiter) []context.CancelFunc {
	q.woken = true
	if q.cancel == nil {
		return nil
	}
	c := q.cancel
	q.cancel = nil
	return []context.CancelFunc{c}
}

func (b *Bucket) broadcastQueueChangedLocked() {
	close(b.queueChanged)
	b.queueChanged = make(chan struct{})
}

func invokeCancels(cancels []context.CancelFunc) {
	for _, c := range cancels {
		c()
	}
}
