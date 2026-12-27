package assembly

import (
	"context"
	"sync"
)

//kakera:opaque
//kakera:failclosed
type OpLifecycle struct {
	opCtx    context.Context
	opCancel context.CancelCauseFunc
	mu       sync.Mutex
	closing  bool
	inflight int
	drainCh  chan struct{}
	valid    bool
}

func NewOpLifecycle() *OpLifecycle {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &OpLifecycle{
		opCtx:    ctx,
		opCancel: cancel,
		valid:    true,
	}
}

func (l *OpLifecycle) IsValid() bool {
	return l != nil && l.valid
}

func (l *OpLifecycle) IsClosed() bool {
	if !l.IsValid() {
		return true
	}
	l.mu.Lock()
	closed := l.closing
	l.mu.Unlock()
	return closed
}

func (l *OpLifecycle) Cancel(cause error) {
	if l != nil && l.opCancel != nil {
		l.opCancel(cause)
	}
}

//kakera:syncclosure
func (l *OpLifecycle) WithLock(fn func(closing bool) error) error {
	if !l.IsValid() {
		return ErrNotInitialized
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return fn(l.closing)
}

//kakera:syncclosure
func (l *OpLifecycle) BeginClose(onClose func()) <-chan struct{} {
	if !l.IsValid() {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closing = true
	if onClose != nil {
		onClose()
	}
	if l.inflight > 0 {
		if l.drainCh == nil {
			l.drainCh = make(chan struct{})
		}
		return l.drainCh
	}
	return nil
}

func (l *OpLifecycle) Close(cause error) <-chan struct{} {
	waitCh := l.BeginClose(nil)
	l.Cancel(cause)
	return waitCh
}

func (l *OpLifecycle) WaitDrain(ctx context.Context, waitCh <-chan struct{}) error {
	if waitCh == nil {
		return nil
	}
	if ctx == nil {
		return ErrNilContext
	}
	select {
	case <-waitCh:
		return nil
	default:
	}
	select {
	case <-waitCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *OpLifecycle) BeginOp(ctx context.Context) (context.Context, func(), error) {
	if !l.IsValid() {
		return nil, nil, ErrNotInitialized
	}
	if ctx == nil {
		if l.IsClosed() {
			return nil, nil, ErrClosed
		}
		return nil, nil, ErrNilContext
	}
	l.mu.Lock()
	if l.closing {
		l.mu.Unlock()
		return nil, nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return nil, nil, err
	}
	l.inflight++
	l.mu.Unlock()

	runCtx, cancelRun := context.WithCancelCause(ctx)
	bridgeDone := make(chan struct{})
	stopBridge := context.AfterFunc(l.opCtx, func() {
		defer close(bridgeDone)
		cancelRun(context.Cause(l.opCtx))
	})

	var once sync.Once
	release := func() {
		once.Do(func() {
			if !stopBridge() {
				<-bridgeDone
			}
			cancelRun(nil)
			l.mu.Lock()
			l.inflight--
			if l.closing && l.inflight == 0 && l.drainCh != nil {
				close(l.drainCh)
				l.drainCh = nil
			}
			l.mu.Unlock()
		})
	}
	return runCtx, release, nil
}
