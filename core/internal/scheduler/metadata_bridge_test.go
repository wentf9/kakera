package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func TestSessionBridge_OnMetadataResolvedCtxAndStalledActor(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("NilAndPreCanceledContexts", testSessionBridgeNilAndPreCanceledCtx)
	t.Run("StalledActorUnblocksOnCallerCtxCancel", testSessionBridgeStalledActorCancel)
	t.Run("ActorDoneReturnsSchedulerClosed", testSessionBridgeActorDone)
}

func testSessionBridgeNilAndPreCanceledCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		sessCtx, cancelSess := context.WithCancel(ctx)
		defer cancelSess()
		bridge := &sessionBridge{
			sched:      s,
			taskID:     9801,
			gen:        1,
			sessionCtx: sessCtx,
		}
		meta := ports.ResolvedMetadata{Name: "meta.bin", TotalLength: 1024}

		var nilCtx context.Context
		if err := bridge.OnMetadataResolved(nilCtx, meta); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("nil ctx err = %v, want ErrInvalidArgument", err)
		}

		preCanceled, cancelCall := context.WithCancel(ctx)
		cancelCall()
		if err := bridge.OnMetadataResolved(preCanceled, meta); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled caller ctx err = %v, want context.Canceled", err)
		}

		cancelSess()
		if err := bridge.OnMetadataResolved(ctx, meta); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled sessionCtx err = %v, want context.Canceled", err)
		}
	})
}

func assertMetaErrAfterCancel(t *testing.T, metaErrCh <-chan error, cancelCall context.CancelFunc, sessCtx context.Context) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-metaErrCh:
		t.Fatalf("OnMetadataResolved returned prematurely while actor stalled: %v", err)
	default:
	}

	cancelCall()
	synctest.Wait()

	select {
	case err := <-metaErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("OnMetadataResolved err = %v, want context.Canceled", err)
		}
	default:
		t.Fatal("OnMetadataResolved remained blocked after caller ctx cancellation")
	}
	if sessCtx.Err() != nil {
		t.Fatalf("expected b.sessionCtx to remain live, got %v", sessCtx.Err())
	}
}

func testSessionBridgeStalledActorCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		actorStalled := make(chan struct{})
		releaseActor := make(chan struct{})
		var stallOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseActor) }) }
		defer func() {
			release()
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		var stalled atomic.Bool
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpCreateTask && stalled.CompareAndSwap(false, true) {
				stallOnce.Do(func() { close(actorStalled) })
				<-releaseActor
			}
			return nil
		})

		sessCtx, cancelSess := context.WithCancel(ctx)
		defer cancelSess()
		callCtx, cancelCall := context.WithCancel(ctx)
		defer cancelCall()

		bridge := &sessionBridge{sched: s, taskID: 9802, gen: 1, sessionCtx: sessCtx}
		meta := ports.ResolvedMetadata{Name: "stalled.bin", TotalLength: 2048}
		addErrCh := make(chan error, 1)
		metaErrCh := make(chan error, 1)

		runErr := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
			if err := n.Go(func(gctx context.Context) error {
				_, addErr := s.AddURI(gctx, AddURIRequest{URIs: []string{"https://example.com/stall.bin"}})
				addErrCh <- addErr
				return nil
			}); err != nil {
				return err
			}
			<-actorStalled
			if err := n.Go(func(context.Context) error {
				metaErrCh <- bridge.OnMetadataResolved(callCtx, meta)
				return nil
			}); err != nil {
				return err
			}
			assertMetaErrAfterCancel(t, metaErrCh, cancelCall, sessCtx)
			release()
			if addErr := <-addErrCh; addErr != nil {
				t.Fatalf("AddURI after unstall: %v", addErr)
			}
			return nil
		})
		if runErr != nil {
			t.Fatalf("conc.RunWait: %v", runErr)
		}
	})
}

func testSessionBridgeActorDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() { _ = repo.Close() }()
		if err := s.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}

		bridge := &sessionBridge{
			sched:      s,
			taskID:     9803,
			gen:        1,
			sessionCtx: ctx,
		}
		if err := bridge.OnMetadataResolved(ctx, ports.ResolvedMetadata{Name: "closed.bin", TotalLength: 1}); !errors.Is(err, ErrSchedulerClosed) {
			t.Fatalf("closed actor err = %v, want ErrSchedulerClosed", err)
		}
	})
}
