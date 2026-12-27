package sys

import (
	"context"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.Clock = (*RealClock)(nil)
	_ ports.Timer = (*realTimer)(nil)
)

type RealClock struct{}

func NewRealClock() *RealClock {
	return &RealClock{}
}

func (*RealClock) Now() time.Time {
	return time.Now()
}

func (*RealClock) Since(t time.Time) time.Duration {
	return time.Since(t)
}

func (*RealClock) NewTimer(d time.Duration) ports.Timer {
	return &realTimer{t: time.NewTimer(d)}
}

func (*RealClock) Sleep(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type realTimer struct {
	t *time.Timer
}

func (r *realTimer) C() <-chan time.Time {
	return r.t.C
}

func (r *realTimer) Stop() bool {
	return r.t.Stop()
}

func (r *realTimer) Reset(d time.Duration) bool {
	return r.t.Reset(d)
}
