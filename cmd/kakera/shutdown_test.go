package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestShutdownStack_FailClosedZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero shutdownStack
	if zero.IsValid() {
		t.Fatal("zero shutdownStack must report IsValid() == false")
	}
	called := false
	zero.Add("stage-1", func(context.Context) error {
		called = true
		return nil
	})
	zero.AddBefore("stage-1", "stage-0", func(context.Context) error {
		called = true
		return nil
	})
	zero.SetOnStage(func(string) { called = true })
	if err := zero.Shutdown(context.Background()); err != nil {
		t.Fatalf("zero.Shutdown = %v, want nil", err)
	}
	if called {
		t.Fatal("zero shutdownStack must ignore Add/Shutdown callbacks")
	}

	var nilStack *shutdownStack
	if nilStack.IsValid() {
		t.Fatal("nil shutdownStack must report IsValid() == false")
	}
	if err := nilStack.Shutdown(context.Background()); err != nil {
		t.Fatalf("nil.Shutdown = %v, want nil", err)
	}
}

func TestShutdownStack_LIFOOrderAddBeforeAndErrorAggregation(t *testing.T) {
	defer goleak.VerifyNone(t)

	stack := newShutdownStack(0)
	if !stack.IsValid() {
		t.Fatal("constructed shutdownStack must be valid")
	}
	if stack.timeout != defaultShutdownGrace {
		t.Fatalf("default timeout = %v, want %v", stack.timeout, defaultShutdownGrace)
	}

	var hookOrder []string
	var execOrder []string
	stack.SetOnStage(func(stage string) {
		hookOrder = append(hookOrder, stage)
	})

	errEngine := errors.New("engine drain error")
	errDisk := errors.New("disk flush error")

	stack.Add("sqlite-store", func(ctx context.Context) error {
		if ctx.Err() != nil {
			t.Errorf("sqlite-store received canceled ctx: %v", ctx.Err())
		}
		execOrder = append(execOrder, "sqlite-store")
		return nil
	})
	stack.Add("disk-pipeline", func(context.Context) error {
		execOrder = append(execOrder, "disk-pipeline")
		return errDisk
	})
	stack.Add("core-engine", func(context.Context) error {
		execOrder = append(execOrder, "core-engine")
		return errEngine
	})
	stack.AddBefore("core-engine", "events-and-hooks", func(context.Context) error {
		execOrder = append(execOrder, "events-and-hooks")
		return nil
	})
	stack.Add("entry-servers", func(context.Context) error {
		execOrder = append(execOrder, "entry-servers")
		return nil
	})
	stack.AddBefore("missing-target", "outermost-extra", func(context.Context) error {
		execOrder = append(execOrder, "outermost-extra")
		return nil
	})

	canceledParent, cancel := context.WithCancel(context.Background())
	cancel()

	err := stack.Shutdown(canceledParent)
	if !errors.Is(err, errEngine) || !errors.Is(err, errDisk) {
		t.Fatalf("Shutdown error = %v, want joined errEngine and errDisk", err)
	}
	if !strings.Contains(err.Error(), "shutdown stage core-engine") ||
		!strings.Contains(err.Error(), "shutdown stage disk-pipeline") {
		t.Fatalf("Shutdown error missing stage labels: %v", err)
	}

	wantOrder := []string{
		"outermost-extra",
		"entry-servers",
		"core-engine",
		"events-and-hooks",
		"disk-pipeline",
		"sqlite-store",
	}
	if !slices.Equal(execOrder, wantOrder) {
		t.Fatalf("exec order = %v, want %v", execOrder, wantOrder)
	}
	if !slices.Equal(hookOrder, wantOrder) {
		t.Fatalf("hook order = %v, want %v", hookOrder, wantOrder)
	}

	err2 := stack.Shutdown(context.Background())
	if !errors.Is(err2, errEngine) || !errors.Is(err2, errDisk) {
		t.Fatalf("second Shutdown = %v, want same error", err2)
	}
	if len(execOrder) != len(wantOrder) {
		t.Fatalf("second Shutdown re-executed hooks: got %d calls", len(execOrder))
	}
}

func TestShutdownStack_AbortContextCutsShortWait(t *testing.T) {
	defer goleak.VerifyNone(t)

	stack := newShutdownStack(5 * time.Second)
	abortCtx, cancelAbort := context.WithCancel(context.Background())
	defer cancelAbort()

	started := make(chan struct{})
	stack.Add("slow-stage", func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})

	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	timer := time.AfterFunc(25*time.Millisecond, cancelAbort)
	defer timer.Stop()

	err := stack.ShutdownWithAbort(context.Background(), abortCtx)
	close(doneCh)
	errCh <- err

	<-started
	<-doneCh
	if got := <-errCh; !errors.Is(got, context.Canceled) {
		t.Fatalf("ShutdownWithAbort = %v, want context.Canceled", got)
	}
}

func TestShutdownStack_PanicRecoveryContinuesRemainingStages(t *testing.T) {
	defer goleak.VerifyNone(t)

	stack := newShutdownStack(2 * time.Second)
	var order []string
	errDisk := errors.New("disk sync failed")

	stack.Add("sqlite-store", func(context.Context) error {
		order = append(order, "sqlite-store")
		return nil
	})
	stack.Add("disk-pipeline", func(context.Context) error {
		order = append(order, "disk-pipeline")
		return errDisk
	})
	stack.Add("core-engine", func(context.Context) error {
		order = append(order, "core-engine")
		panic("boom in engine")
	})
	stack.Add("entry-servers", func(context.Context) error {
		order = append(order, "entry-servers")
		return nil
	})

	err := stack.Shutdown(context.Background())
	if err == nil {
		t.Fatal("expected aggregated panic and stage errors, got nil")
	}
	if !strings.Contains(err.Error(), "shutdown stage core-engine panicked: boom in engine") {
		t.Fatalf("missing recovered panic in error: %v", err)
	}
	if !errors.Is(err, errDisk) {
		t.Fatalf("expected errDisk to be preserved alongside panic: %v", err)
	}
	wantOrder := []string{"entry-servers", "core-engine", "disk-pipeline", "sqlite-store"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("stage order = %v, want %v (remaining stages must run after panic)", order, wantOrder)
	}
}

func TestShutdownStack_PreCanceledAbortCtxCancelsSynchronously(t *testing.T) {
	defer goleak.VerifyNone(t)

	stack := newShutdownStack(5 * time.Second)
	abortCtx, cancelAbort := context.WithCancel(context.Background())
	cancelAbort()

	var observedErr error
	stack.Add("first-pop", func(ctx context.Context) error {
		observedErr = ctx.Err()
		return ctx.Err()
	})

	err := stack.ShutdownWithAbort(context.Background(), abortCtx)
	if !errors.Is(observedErr, context.Canceled) {
		t.Fatalf("first-pop observed ctx.Err() = %v, want synchronous context.Canceled", observedErr)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ShutdownWithAbort = %v, want context.Canceled", err)
	}
}
