package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

const (
	defaultShutdownGrace = 10 * time.Second
	apiShutdownGrace     = 1 * time.Second
)

type shutdownEntry struct {
	stage string
	fn    func(context.Context) error
}

//kakera:opaque
//kakera:failclosed
type shutdownStack struct {
	mu      sync.Mutex
	entries []shutdownEntry
	timeout time.Duration
	onStage func(stage string)

	once     sync.Once
	closeErr error
	valid    bool
}

func newShutdownStack(timeout time.Duration) *shutdownStack {
	if timeout <= 0 {
		timeout = defaultShutdownGrace
	}
	return &shutdownStack{
		timeout: timeout,
		valid:   true,
	}
}

func (s *shutdownStack) IsValid() bool {
	return s != nil && s.valid
}

func (s *shutdownStack) SetOnStage(fn func(stage string)) {
	if !s.IsValid() {
		return
	}
	s.mu.Lock()
	s.onStage = fn
	s.mu.Unlock()
}

func (s *shutdownStack) Add(stage string, fn func(context.Context) error) {
	if !s.IsValid() || fn == nil {
		return
	}
	s.mu.Lock()
	s.entries = append(s.entries, shutdownEntry{stage: stage, fn: fn})
	s.mu.Unlock()
}

func (s *shutdownStack) AddBefore(targetStage, stage string, fn func(context.Context) error) {
	if !s.IsValid() || fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := shutdownEntry{stage: stage, fn: fn}
	for i, existing := range s.entries {
		if existing.stage == targetStage {
			s.entries = slices.Insert(s.entries, i, entry)
			return
		}
	}
	s.entries = append(s.entries, entry)
}

func (s *shutdownStack) Shutdown(ctx context.Context) error {
	return s.ShutdownWithAbort(ctx, nil)
}

func (s *shutdownStack) ShutdownWithAbort(ctx, abortCtx context.Context) error {
	if !s.IsValid() {
		return nil
	}
	s.once.Do(func() {
		shutCtx, cancel := deriveShutdownContext(ctx, s.timeout)
		defer cancel()

		cleanupAbort := bindAbortCancel(abortCtx, cancel)
		defer cleanupAbort()

		s.mu.Lock()
		items := slices.Clone(s.entries)
		hook := s.onStage
		s.mu.Unlock()

		var errs []error
		for i := len(items) - 1; i >= 0; i-- {
			if err := runShutdownStage(shutCtx, items[i], hook); err != nil {
				errs = append(errs, err)
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

func bindAbortCancel(abortCtx context.Context, cancel context.CancelFunc) func() {
	if abortCtx == nil {
		return func() {}
	}
	if abortCtx.Err() != nil {
		cancel()
		return func() {}
	}
	abortDone := make(chan struct{})
	stopAbort := context.AfterFunc(abortCtx, func() {
		defer close(abortDone)
		cancel()
	})
	return func() {
		if !stopAbort() {
			<-abortDone
		}
	}
}

func runShutdownStage(shutCtx context.Context, item shutdownEntry, hook func(string)) (retErr error) {
	defer func() {
		if r := recover(); r != nil {
			retErr = fmt.Errorf("shutdown stage %s panicked: %v", item.stage, r)
		}
	}()
	if hook != nil {
		hook(item.stage)
	}
	if err := item.fn(shutCtx); err != nil {
		return fmt.Errorf("shutdown stage %s: %w", item.stage, err)
	}
	return nil
}

func deriveShutdownContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		return context.WithTimeout(context.Background(), timeout)
	}
	base := context.WithoutCancel(parent)
	if dl, ok := parent.Deadline(); ok && parent.Err() == nil {
		return context.WithDeadline(base, dl)
	}
	return context.WithTimeout(base, timeout)
}

func shutdownEntryServers(
	shutCtx context.Context,
	apiGrace time.Duration,
	apiShutdown func(context.Context) error,
	rpcShutdown func(context.Context) error,
	uiCloser io.Closer,
) error {
	var apiErr, rpcErr, uiErr error
	if apiShutdown != nil {
		apiCtx, cancelAPI := deriveBoundedGraceContext(shutCtx, apiGrace)
		apiErr = apiShutdown(apiCtx)
		cancelAPI()
	}
	if rpcShutdown != nil {
		rpcErr = rpcShutdown(shutCtx)
	}
	if uiCloser != nil {
		uiErr = uiCloser.Close()
	}
	return errors.Join(apiErr, rpcErr, uiErr)
}

func deriveBoundedGraceContext(parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if grace <= 0 {
		grace = apiShutdownGrace
	}
	return context.WithTimeout(parent, grace)
}
