package tck

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type SessionCallbacksCase struct {
	Callbacks           ports.SessionCallbacks
	SampleMeta          ports.ResolvedMetadata
	VerifyResetProgress func(t *testing.T)
}

type SessionCallbacksFactory struct {
	NewCase func(t *testing.T) SessionCallbacksCase
	Bubble  Bubble
}

func RunSessionCallbacksSuite(t *testing.T, factory SessionCallbacksFactory) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: SessionCallbacksFactory.NewCase is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, SessionCallbacksFactory)
	}{
		{"MetadataContextChecks", sessionCallbacksContextChecks},
		{"MetadataResetProgress", sessionCallbacksResetProgress},
		{"ConcurrentInvocationRaceFree", sessionCallbacksConcurrent},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func makeSessionCallbacksCase(t *testing.T, f SessionCallbacksFactory) SessionCallbacksCase {
	t.Helper()
	c := f.NewCase(t)
	if c.Callbacks == nil {
		t.Fatal("tck: SessionCallbacksCase.Callbacks is required")
	}
	if c.SampleMeta.Name == "" {
		c.SampleMeta = ports.ResolvedMetadata{
			Name:         "sample.bin",
			TotalLength:  4096,
			AcceptRanges: true,
		}
	}
	return c
}

func sessionCallbacksContextChecks(t *testing.T, f SessionCallbacksFactory) {
	c := makeSessionCallbacksCase(t, f)
	var nilCtx context.Context
	if err := c.Callbacks.OnMetadataResolved(nilCtx, c.SampleMeta); err == nil {
		t.Error("tck: OnMetadataResolved(nil ctx) must fail closed")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Callbacks.OnMetadataResolved(canceled, c.SampleMeta); !errorsIsCanceled(err) {
		t.Errorf("tck: OnMetadataResolved(canceled) = %v, want context cancellation", err)
	}
}

func sessionCallbacksResetProgress(t *testing.T, f SessionCallbacksFactory) {
	c := makeSessionCallbacksCase(t, f)
	meta := c.SampleMeta.Clone()
	meta.ResetProgress = true
	if err := c.Callbacks.OnMetadataResolved(context.Background(), meta); err != nil {
		t.Fatalf("tck: OnMetadataResolved(ResetProgress=true): %v", err)
	}
	if c.VerifyResetProgress != nil {
		c.VerifyResetProgress(t)
	}
}

func sessionCallbacksConcurrent(t *testing.T, f SessionCallbacksFactory) {
	c := makeSessionCallbacksCase(t, f)
	ctx := context.Background()
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for w := range 4 {
			workerIdx := w
			if goErr := n.Go(func(childCtx context.Context) error {
				for i := range 16 {
					_ = c.Callbacks.OnMetadataResolved(childCtx, c.SampleMeta.Clone())
					c.Callbacks.OnProgress(task.TaskProgress{
						TotalLength:     4096,
						CompletedLength: int64((workerIdx*16 + i) % 4096),
					}, task.TaskLiveMetrics{})
					c.Callbacks.OnStateHint(task.StateActive)
				}
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tck: concurrent SessionCallbacks nursery: %v", err)
	}
}

type OptionalProtocolEngineCase struct {
	Engine     ports.ProtocolEngine
	Optional   ports.OptionalProtocolEngine
	SetEnabled func(enabled bool)
}

type OptionalProtocolEngineFactory struct {
	NewCase func(t *testing.T) OptionalProtocolEngineCase
	Bubble  Bubble
}

func RunOptionalProtocolEngineSuite(t *testing.T, factory OptionalProtocolEngineFactory) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: OptionalProtocolEngineFactory.NewCase is required")
	}
	runCase(t, factory.Bubble, "ToggleAndConcurrentReads", func(t *testing.T) {
		optionalEngineToggleAndConcurrentReads(t, factory)
	})
}

func optionalEngineToggleAndConcurrentReads(t *testing.T, factory OptionalProtocolEngineFactory) {
	c := factory.NewCase(t)
	if c.Engine == nil || c.Optional == nil || c.SetEnabled == nil {
		t.Fatal("tck: OptionalProtocolEngineCase requires Engine, Optional, and SetEnabled")
	}
	c.SetEnabled(false)
	if c.Optional.IsEnabled() {
		t.Error("tck: OptionalProtocolEngine.IsEnabled() = true after SetEnabled(false)")
	}
	if !c.Engine.Protocol().IsValid() {
		t.Errorf("tck: OptionalProtocolEngine.Protocol() = %v while disabled, want valid", c.Engine.Protocol())
	}
	c.SetEnabled(true)
	if !c.Optional.IsEnabled() {
		t.Error("tck: OptionalProtocolEngine.IsEnabled() = false after SetEnabled(true)")
	}
	verifyOptionalEngineConcurrentToggle(t, c)
}

func verifyOptionalEngineConcurrentToggle(t *testing.T, c OptionalProtocolEngineCase) {
	t.Helper()
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(_ context.Context) error {
			for i := range 64 {
				c.SetEnabled(i%2 == 0)
			}
			return nil
		}); goErr != nil {
			return goErr
		}
		for range 4 {
			if goErr := n.Go(func(_ context.Context) error {
				pollOptionalEngineProtocol(t, c.Engine, c.Optional)
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tck: concurrent OptionalProtocolEngine toggle: %v", err)
	}
}

func pollOptionalEngineProtocol(t *testing.T, eng ports.ProtocolEngine, opt ports.OptionalProtocolEngine) {
	t.Helper()
	for range 64 {
		_ = opt.IsEnabled()
		if !eng.Protocol().IsValid() {
			t.Errorf("tck: Protocol() became invalid during concurrent toggle")
			return
		}
	}
}

type GlobalDownloadLimiterEngineCase struct {
	Engine       ports.ProtocolEngine
	Aware        ports.GlobalDownloadLimiterAwareEngine
	CompleteTask func(t *testing.T) (*task.Task, option.EffectiveTaskOptions)
	Pacer        Pacer
}

type GlobalDownloadLimiterEngineFactory struct {
	NewCase func(t *testing.T) GlobalDownloadLimiterEngineCase
	Bubble  Bubble
}

type countingRateLimiter struct {
	calls atomic.Int64
	bytes atomic.Int64
}

func (l *countingRateLimiter) WaitN(ctx context.Context, n int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.calls.Add(1)
	l.bytes.Add(n)
	return nil
}

func RunGlobalDownloadLimiterAwareEngineSuite(t *testing.T, factory GlobalDownloadLimiterEngineFactory) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: GlobalDownloadLimiterEngineFactory.NewCase is required")
	}
	runCase(t, factory.Bubble, "AttachAndEnforceDuringTransfer", func(t *testing.T) {
		c := factory.NewCase(t)
		if c.Engine == nil || c.Aware == nil || c.CompleteTask == nil {
			t.Fatal("tck: GlobalDownloadLimiterEngineCase requires Engine, Aware, and CompleteTask")
		}
		if err := c.Aware.SetGlobalDownloadLimiter(nil); err != nil {
			t.Fatalf("tck: SetGlobalDownloadLimiter(nil): %v", err)
		}
		lim := &countingRateLimiter{}
		if err := c.Aware.SetGlobalDownloadLimiter(lim); err != nil {
			t.Fatalf("tck: SetGlobalDownloadLimiter(limiter): %v", err)
		}

		tk, opts := c.CompleteTask(t)
		cb := newRecordedCallbacks()
		beforeSession := goleak.IgnoreCurrent()

		sess, err := c.Engine.Start(context.Background(), tk, opts, cb)
		if err != nil {
			t.Fatalf("tck: Start with global limiter: %v", err)
		}
		if sess == nil {
			t.Fatal("tck: Start returned nil session")
		}
		await(t, c.Pacer, cb.doneCh, "GlobalDownloadLimiterAwareEngine OnCompleted")
		if lim.calls.Load() == 0 || lim.bytes.Load() <= 0 {
			t.Errorf("tck: installed global download limiter was not invoked during transfer (calls=%d, bytes=%d)",
				lim.calls.Load(), lim.bytes.Load())
		}
		if err := c.Aware.SetGlobalDownloadLimiter(nil); err != nil {
			t.Fatalf("tck: clear SetGlobalDownloadLimiter(nil): %v", err)
		}
		goleak.VerifyNone(t, beforeSession)
	})
}
