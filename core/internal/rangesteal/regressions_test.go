package rangesteal_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"go.uber.org/goleak"
)

type gatedOpenSinkFactory struct {
	inner     ports.DiskSinkFactory
	openCalls atomic.Int64
	onOpen    func(call int64, ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error)
}

func (f *gatedOpenSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	n := f.openCalls.Add(1)
	if f.onOpen != nil {
		return f.onOpen(n, ctx, cfg)
	}
	return f.inner.OpenSink(ctx, cfg)
}

func seedResumableTask(
	t *testing.T,
	env *testEnv,
	id int64,
	uri, fileName, priorETag string,
	payload []byte,
	priorEnd int64,
) (*task.Task, pathalg.LocalRootedDest) {
	t.Helper()
	if err := env.sfs.EnsureRoot(env.dir, 0o755); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	rel := mustDest(t, fileName, pathalg.LocalPathFlavorPOSIX)
	partDest := mustDest(t, fileName+rangesteal.DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX)
	if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(partDest, payload[:priorEnd], 0o644)
	}); err != nil {
		t.Fatalf("seed part: %v", err)
	}
	priorSegs, err := interval.New(interval.Range{Start: 0, End: priorEnd})
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	tk := makeHTTPTask(t, id, env.dir, []string{uri})
	tk.Files = []task.TaskFile{{
		Index:           0,
		RelPath:         rel,
		Length:          int64(len(payload)),
		CompletedLength: priorEnd,
		Selected:        true,
	}}
	tk.Progress = task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: priorEnd,
		Segments:        priorSegs,
		ETag:            priorETag,
		AcceptRanges:    true,
	}
	return tk, partDest
}

func TestRegression_ReprobeWipeResetsProgressAndPreventsZeroCorruption(t *testing.T) {
	t.Run("HotSwapReprobeAfterPartWipeAndPrealloc", testReprobeAfterPartWipeAndPrealloc)
	t.Run("PauseAfterProbeWipePublishesEmptySegments", testPauseAfterProbeWipePublishesEmptySegments)
	t.Run("ErrorAfterProbeWipePublishesEmptySegments", testErrorAfterProbeWipePublishesEmptySegments)
}

func testReprobeAfterPartWipeAndPrealloc(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uriA     = "https://mirror-a.test/reprobe-wipe.bin"
			uriB     = "https://mirror-b.test/reprobe-wipe.bin"
			totalLen = 128 << 10
			priorEnd = 64 << 10
		)
		payload := tck.DeterministicPayload(4101, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uriA},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"v2"`,
		})
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uriB},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"v1"`,
		})

		tk, partDest := seedResumableTask(t, env, 410, uriA, "reprobe-wipe.bin", `"v1"`, payload, priorEnd)

		var (
			mu         sync.Mutex
			seenStarts []int64
		)
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				mu.Lock()
				seenStarts = append(seenStarts, call.Start)
				mu.Unlock()
			}
			return sim.SimFetchFault{}
		})

		preallocDone := make(chan struct{})
		sf := &gatedOpenSinkFactory{
			inner: env.sinkFactory,
			onOpen: func(call int64, ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
				sink, err := env.sinkFactory.OpenSink(ctx, cfg)
				if err != nil {
					return nil, err
				}
				if call == 1 {
					close(preallocDone)
					<-ctx.Done()
					_ = sink.Close()
					return nil, ctx.Err()
				}
				return sink, nil
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = sf
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), tk, opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-preallocDone

		if err := sess.UpdateOptions(ports.SessionUpdate{
			Options: opts,
			URIs:    algebraic.Some([]string{uriB}),
		}); err != nil {
			t.Fatalf("UpdateOptions(HotSwap): %v", err)
		}
		cb.waitDone(t)

		if !cb.lastMeta.ResetProgress {
			t.Fatal("Probe #2 after Probe #1 wipe must emit ResetProgress = true")
		}
		assertFetchedFromOffsetZero(t, seenStarts)
		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload)
		assertNoLeakedHandles(t, env, "reprobe-after-wipe")
		goleak.VerifyNone(t, before)
	})
}

func testPauseAfterProbeWipePublishesEmptySegments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://mirror-a.test/pause-wipe.bin"
			totalLen = 128 << 10
			priorEnd = 64 << 10
		)
		payload := tck.DeterministicPayload(4102, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"v2"`,
		})
		tk, _ := seedResumableTask(t, env, 411, uri, "pause-wipe.bin", `"v1"`, payload, priorEnd)
		tk.Progress.LastModified = "Mon, 01 Jan 2024 00:00:00 GMT"

		preallocDone := make(chan struct{})
		sf := &gatedOpenSinkFactory{
			inner: env.sinkFactory,
			onOpen: func(_ int64, ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
				sink, err := env.sinkFactory.OpenSink(ctx, cfg)
				if err != nil {
					return nil, err
				}
				close(preallocDone)
				<-ctx.Done()
				_ = sink.Close()
				return nil, ctx.Err()
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = sf
		})
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-preallocDone

		if err := sess.Pause(context.Background()); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		snap, _ := sess.Snapshot()
		if !snap.Segments.IsEmpty() || snap.CompletedLength != 0 ||
			snap.ETag != "" || snap.LastModified != "" || snap.AcceptRanges {
			t.Fatalf("Pause after probe wipe retained stale segments/validators: %+v", snap)
		}
		assertNoLeakedHandles(t, env, "pause-after-probe-wipe")
		goleak.VerifyNone(t, before)
	})
}

func testErrorAfterProbeWipePublishesEmptySegments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://mirror-a.test/err-wipe.bin"
			totalLen = 128 << 10
			priorEnd = 64 << 10
		)
		payload := tck.DeterministicPayload(4103, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"v2"`,
		})
		tk, _ := seedResumableTask(t, env, 412, uri, "err-wipe.bin", `"v1"`, payload, priorEnd)

		openErr := errors.New("simulated disk open failure")
		sf := &gatedOpenSinkFactory{
			inner: env.sinkFactory,
			onOpen: func(_ int64, _ context.Context, _ ports.DiskSinkConfig) (ports.DiskSink, error) {
				return nil, openErr
			},
		}
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = sf
		})
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, errVal := cb.waitError(t)
		if !errors.Is(errVal, openErr) {
			t.Fatalf("error = %v, want %v", errVal, openErr)
		}
		snap, _ := sess.Snapshot()
		if !snap.Segments.IsEmpty() || snap.CompletedLength != 0 {
			t.Fatalf("Error after probe wipe retained stale segments: %+v", snap)
		}
		assertNoLeakedHandles(t, env, "error-after-probe-wipe")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_DualStalledMirrorsExhaustRetriesWithoutPingPong(t *testing.T) {
	t.Run("SingleWorkerDualStallTerminates", func(t *testing.T) {
		runDualStalledMirrorsCase(t, 1, 4)
	})
	t.Run("MultiWorkerStaggeredDualStallTerminates", func(t *testing.T) {
		runDualStalledMirrorsCase(t, 2, 4)
	})
	t.Run("StalledMirrorStillFailsOverToUntriedHealthyMirrorAtMaxTriesOne", testStalledMirrorFailoverAtMaxTriesOne)
}

func runDualStalledMirrorsCase(t *testing.T, split, maxTries int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uriA     = "https://stall-a.test/pingpong.bin"
			uriB     = "https://stall-b.test/pingpong.bin"
			totalLen = 256 << 10
		)
		payload := tck.DeterministicPayload(4201, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uriA, uriB},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"pp-v1"`,
		})

		var hitsA, hitsB atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe {
				if call.URI == uriA {
					return sim.SimFetchFault{Latency: 10 * time.Millisecond}
				}
				return sim.SimFetchFault{Latency: 20 * time.Millisecond}
			}
			var lat time.Duration
			if call.URI == uriA {
				hitsA.Add(1)
			} else {
				hitsB.Add(1)
				if split > 1 {
					lat = 7 * time.Second
				}
			}
			return sim.SimFetchFault{
				Latency:         lat,
				HasStallAfter:   true,
				StallAfterBytes: 0,
				StallForever:    true,
			}
		})

		const (
			retryWait                 = 5 * time.Second
			stallTimeoutExceedingWait = 3 * retryWait
		)
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.WatchdogInterval = time.Second
			cfg.StallTimeout = stallTimeoutExceedingWait
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = split
		opts.MaxConnectionPerServer = split
		opts.MinSplitSize = mustByteSize(t, 64*rangesteal.KiB)
		opts.MaxTries = maxTries
		opts.RetryWait = algebraic.FromStdDuration(retryWait)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 420, env.dir, []string{uriA, uriB}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		if kind != task.ErrorTimeout || !errors.Is(errVal, context.DeadlineExceeded) {
			t.Fatalf("dual stalled mirror error = (%v, %v), want (%v, DeadlineExceeded)", kind, errVal, task.ErrorTimeout)
		}
		if hitsA.Load() == 0 || hitsB.Load() == 0 {
			t.Fatalf("expected failover across both mirrors before exhaustion, got hitsA=%d hitsB=%d", hitsA.Load(), hitsB.Load())
		}
		if total := hitsA.Load() + hitsB.Load(); total > int64(maxTries+split) {
			t.Fatalf("excessive stall retries = %d (maxTries=%d split=%d)", total, maxTries, split)
		}
		assertNoLeakedHandles(t, env, "dual-stalled-mirrors")
		goleak.VerifyNone(t, before)
	})
}

func testStalledMirrorFailoverAtMaxTriesOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			badURI   = "https://stall-bad.test/failover.bin"
			goodURI  = "https://fast-good.test/failover.bin"
			totalLen = 128 << 10
		)
		payload := tck.DeterministicPayload(4202, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{badURI, goodURI},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"fo-v1"`,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe {
				if call.URI == badURI {
					return sim.SimFetchFault{Latency: 5 * time.Millisecond}
				}
				return sim.SimFetchFault{Latency: 30 * time.Millisecond}
			}
			if call.URI == badURI {
				return sim.SimFetchFault{HasStallAfter: true, StallAfterBytes: 0, StallForever: true}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.WatchdogInterval = 100 * time.Millisecond
			cfg.StallTimeout = 500 * time.Millisecond
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1
		opts.MaxTries = 1
		opts.RetryWait = algebraic.FromStdDuration(time.Second)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 421, env.dir, []string{badURI, goodURI}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "failover.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		assertNoLeakedHandles(t, env, "failover-maxtries-one")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_ObsoleteRetryTimerDoesNotStallCompletionFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/retry-after-complete.bin"
			totalLen = 256 << 10
		)
		payload := tck.DeterministicPayload(4301, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"ra-v1"`,
		})

		var rangeCalls atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op != sim.FetchOpRange {
				return sim.SimFetchFault{}
			}
			switch rangeCalls.Add(1) {
			case 1:
				return sim.SimFetchFault{BytesPerSecond: 256 << 10, ReadChunkSize: 16 << 10}
			case 2:
				return sim.SimFetchFault{HTTPStatus: 429, RetryAfter: 60 * time.Second}
			default:
				return sim.SimFetchFault{}
			}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 2
		opts.MaxConnectionPerServer = 2
		opts.MinSplitSize = mustByteSize(t, 64<<10)
		opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)

		startAt := env.clk.Now()
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 430, env.dir, []string{uri}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		elapsed := env.clk.Since(startAt)
		if rangeCalls.Load() < 3 {
			t.Fatalf("expected >= 3 FetchRange calls (including 429 retry), got %d", rangeCalls.Load())
		}
		if elapsed >= 10*time.Second {
			t.Fatalf("completion flush stalled on obsolete Retry-After timer: elapsed=%v", elapsed)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "retry-after-complete.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		assertNoLeakedHandles(t, env, "obsolete-retry-timer")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_ProbePhasePausePreservesResumedValidators(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri          = "https://mirror-a.test/probe-pause-validators.bin"
			totalLen     = 128 << 10
			priorEnd     = 64 << 10
			priorETag    = `"v1"`
			priorLastMod = "Mon, 01 Jan 2024 00:00:00 GMT"
		)
		payload := tck.DeterministicPayload(4401, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         priorETag,
			LastModified: priorLastMod,
		})
		tk, partDest := seedResumableTask(t, env, 440, uri, "probe-pause-validators.bin", priorETag, payload, priorEnd)
		tk.Progress.LastModified = priorLastMod

		probeStarted := make(chan struct{})
		var probeOnce sync.Once
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe {
				probeOnce.Do(func() { close(probeStarted) })
				return sim.SimFetchFault{Latency: time.Hour}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-probeStarted

		if err := sess.Pause(context.Background()); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		snap, _ := sess.Snapshot()
		if snap.ETag != priorETag || snap.LastModified != priorLastMod || !snap.AcceptRanges {
			t.Fatalf("probe-phase Pause erased validators: ETag=%q LastModified=%q AcceptRanges=%v, want (%q, %q, true)",
				snap.ETag, snap.LastModified, snap.AcceptRanges, priorETag, priorLastMod)
		}
		if !snap.Segments.Equal(tk.Progress.Segments) || snap.CompletedLength != priorEnd || snap.TotalLength != totalLen {
			t.Fatalf("probe-phase Pause altered resumed segments: got=%+v want segs=%v completed=%d total=%d",
				snap, tk.Progress.Segments, priorEnd, totalLen)
		}
		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload[:priorEnd])
		assertNoLeakedHandles(t, env, "probe-pause-preserve-validators")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_PartWipeBeforeResolvedEmitsEmptyProgressOnENOSPC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://mirror-a.test/wipe-enospc.bin"
			totalLen = 128 << 10
			priorEnd = 64 << 10
		)
		payload := tck.DeterministicPayload(4402, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"v2"`,
		})
		tk, partDest := seedResumableTask(t, env, 441, uri, "wipe-enospc.bin", `"v1"`, payload, priorEnd)
		tk.Progress.LastModified = "Mon, 01 Jan 2024 00:00:00 GMT"
		env.sfs.SetAvailableSpace("", 4096)

		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		synctest.Wait()

		if kind != task.ErrorInsufficientSpace || !errors.Is(errVal, ports.ErrInsufficientSpace) {
			t.Fatalf("ENOSPC error = (%v, %v), want (ErrorInsufficientSpace, ErrInsufficientSpace)", kind, errVal)
		}
		cb.mu.Lock()
		metaCount := cb.metaCount
		progCount := cb.progressCnt
		lastProg := cb.lastProgress.Clone()
		cb.mu.Unlock()

		if metaCount != 0 {
			t.Fatalf("expected error before OnMetadataResolved, got metaCount=%d", metaCount)
		}
		if progCount == 0 {
			t.Fatal("expected OnProgress callback after .part wipe before ErrInsufficientSpace")
		}
		assertClearedProgressSnapshot(t, "OnProgress", lastProg)
		snap, _ := sess.Snapshot()
		assertClearedProgressSnapshot(t, "Session.Snapshot", snap)

		if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
			_, statErr := root.Lstat(partDest)
			if !errors.Is(statErr, ports.ErrNotFound) {
				t.Fatalf("expected wiped .part file to be removed, Lstat err=%v", statErr)
			}
			return nil
		}); err != nil {
			t.Fatalf("WithRoot: %v", err)
		}
		assertNoLeakedHandles(t, env, "wipe-enospc")
		goleak.VerifyNone(t, before)
	})
}

func assertClearedProgressSnapshot(t *testing.T, label string, snap task.TaskProgress) {
	t.Helper()
	if err := snap.Validate(); err != nil {
		t.Fatalf("%s invalid TaskProgress: %v (%+v)", label, err, snap)
	}
	if !snap.Segments.IsEmpty() || snap.CompletedLength != 0 ||
		snap.ETag != "" || snap.LastModified != "" || snap.AcceptRanges {
		t.Fatalf("%s retained stale progress/validators after wipe: %+v", label, snap)
	}
}

func TestRegression_ForcePauseAfterProbeWipePublishesEmptySegments(t *testing.T) {
	t.Run("ETagMismatch", func(t *testing.T) {
		testForcePauseAfterProbeWipeCase(t, false)
	})
	t.Run("TruncatedPartSameETag", func(t *testing.T) {
		testForcePauseAfterProbeWipeCase(t, true)
	})
}

func testForcePauseAfterProbeWipeCase(t *testing.T, truncatePart bool) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri          = "https://mirror-a.test/force-pause-wipe.bin"
			fileName     = "force-pause-wipe.bin"
			totalLen     = 128 << 10
			priorEnd     = 64 << 10
			priorETag    = `"v1"`
			priorLastMod = "Mon, 01 Jan 2024 00:00:00 GMT"
		)
		payload := tck.DeterministicPayload(4501, totalLen)
		probeETag := `"v2"`
		if truncatePart {
			probeETag = priorETag
		}
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         probeETag,
			LastModified: priorLastMod,
		})

		tk, partDest := seedResumableTask(t, env, 450, uri, fileName, priorETag, payload, priorEnd)
		tk.Progress.LastModified = priorLastMod
		if truncatePart {
			if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
				return root.AtomicReplace(partDest, payload[:priorEnd/2], 0o644)
			}); err != nil {
				t.Fatalf("truncate seeded part: %v", err)
			}
		}

		preallocDone := make(chan struct{})
		releaseOpen := make(chan struct{})
		sf := &gatedOpenSinkFactory{
			inner: env.sinkFactory,
			onOpen: func(_ int64, ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
				sink, err := env.sinkFactory.OpenSink(ctx, cfg)
				if err != nil {
					return nil, err
				}
				close(preallocDone)
				<-releaseOpen
				return sink, nil
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = sf
		})
		cb := newTestCallbacks()
		runCtx, cancelRun := context.WithCancel(context.Background())
		defer cancelRun()

		sess, err := eng.Start(runCtx, tk, defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-preallocDone

		cancelRun()
		synctest.Wait()
		close(releaseOpen)
		synctest.Wait()

		if err := sess.Pause(context.Background()); err != nil {
			t.Fatalf("Pause after runCtx cancel: %v", err)
		}

		snap, _ := sess.Snapshot()
		assertClearedProgressSnapshot(t, "forcePause Session.Snapshot", snap)
		if snap.TotalLength != task.UnknownLength {
			t.Fatalf("forcePause Session.Snapshot TotalLength = %d, want %d", snap.TotalLength, task.UnknownLength)
		}
		assertPartFileEquals(t, env.sfs, env.dir, partDest, nil)

		if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
			return root.AtomicReplace(partDest, make([]byte, totalLen), 0o644)
		}); err != nil {
			t.Fatalf("seed zero-filled preallocated part: %v", err)
		}
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         priorETag,
			LastModified: priorLastMod,
		})
		tk2 := tk.Clone()
		tk2.Progress = snap
		eng2 := env.newEngine(t, nil)
		cb2 := newTestCallbacks()
		if _, err := eng2.Start(context.Background(), &tk2, defaultEffectiveOptions(t), cb2); err != nil {
			t.Fatalf("Start(resume after forcePause): %v", err)
		}
		cb2.waitDone(t)
		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload)
		assertNoLeakedHandles(t, env, "force-pause-after-probe-wipe")
		goleak.VerifyNone(t, before)
	})
}

type toctouSteppedClock struct {
	*sim.SynctestClock

	mu                  sync.Mutex
	offset              time.Duration
	armOnNextSleep      bool
	stepNextPair        bool
	sawFirstInPair      bool
	earlyWake           time.Duration
	stepJump            time.Duration
	retrySleepTriggered bool
}

func (c *toctouSteppedClock) armNextRetrySleep() {
	c.mu.Lock()
	c.armOnNextSleep = true
	c.mu.Unlock()
}

func (c *toctouSteppedClock) triggered() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.retrySleepTriggered
}

func (c *toctouSteppedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stepNextPair {
		if !c.sawFirstInPair {
			c.sawFirstInPair = true
		} else {
			c.stepNextPair = false
			c.offset += c.stepJump
		}
	}
	return c.SynctestClock.Now().Add(c.offset)
}

func (c *toctouSteppedClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *toctouSteppedClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	shouldArm := c.armOnNextSleep && d > c.earlyWake
	if shouldArm {
		c.armOnNextSleep = false
		c.retrySleepTriggered = true
	}
	early := c.earlyWake
	c.mu.Unlock()

	if !shouldArm {
		return c.SynctestClock.Sleep(ctx, d)
	}
	if err := c.SynctestClock.Sleep(ctx, d-early); err != nil {
		return err
	}
	c.mu.Lock()
	c.stepNextPair = true
	c.sawFirstInPair = false
	c.mu.Unlock()
	return nil
}

func TestRegression_ScheduleNextDualClockTOCTOU(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uriA     = "https://mirror-a.test/toctou.bin"
			uriB     = "https://mirror-b.test/toctou.bin"
			totalLen = 64 << 10
		)
		payload := tck.DeterministicPayload(4601, totalLen)
		for _, u := range []string{uriA, uriB} {
			env.fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{u},
				TotalLength:  totalLen,
				Body:         payload,
				AcceptRanges: true,
				ETag:         `"v-toctou"`,
			})
		}

		stepClk := &toctouSteppedClock{
			SynctestClock: env.clk,
			earlyWake:     2 * time.Millisecond,
			stepJump:      5 * time.Millisecond,
		}

		var probeBCount atomic.Int32
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe && call.URI == uriB && probeBCount.Add(1) == 1 {
				return sim.SimFetchFault{Err: ports.ErrTransientRemote}
			}
			if call.Op == sim.FetchOpRange && call.URI == uriA {
				stepClk.armNextRetrySleep()
				return sim.SimFetchFault{Err: ports.ErrFatalRemote}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Clock = stepClk
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 10 * time.Second
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1
		opts.MaxTries = 5
		opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)

		tk := makeHTTPTask(t, 460, env.dir, []string{uriA, uriB})
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), tk, opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		timeout := env.clk.NewTimer(5 * time.Second)
		defer timeout.Stop()
		select {
		case <-cb.doneCh:
		case <-cb.errCh:
			cb.mu.Lock()
			kind, errVal := cb.errKind, cb.errVal
			cb.mu.Unlock()
			t.Fatalf("unexpected OnError(%v, %v)", kind, errVal)
		case <-timeout.C():
			_ = sess.Cancel(context.Background())
			t.Fatal("session hung across penalizedUntil boundary due to scheduleNext dual-clock TOCTOU")
		}

		if !stepClk.triggered() {
			t.Fatal("test did not exercise stepped retry wakeup clock")
		}
		if got := probeBCount.Load(); got < 2 {
			t.Fatalf("mirror B probe count = %d, want >= 2 (initial transient + dynamic probe)", got)
		}
		partDest := mustDest(t, "toctou.bin"+rangesteal.DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX)
		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload)
		assertNoLeakedHandles(t, env, "schedule-next-dual-clock-toctou")
		goleak.VerifyNone(t, before)
	})
}

type faultDiskSink struct {
	ports.DiskSink
	submitErr       error
	flushAndSyncErr error
	closeErr        error
	submitFaults    atomic.Int64
	flushFaults     atomic.Int64
	closeFaults     atomic.Int64
}

func (s *faultDiskSink) Submit(ctx context.Context, offset int64, data []byte) error {
	if s.submitErr != nil {
		s.submitFaults.Add(1)
		return s.submitErr
	}
	return s.DiskSink.Submit(ctx, offset, data)
}

func (s *faultDiskSink) FlushAndSync(ctx context.Context) error {
	if s.flushAndSyncErr != nil {
		s.flushFaults.Add(1)
		return s.flushAndSyncErr
	}
	return s.DiskSink.FlushAndSync(ctx)
}

func (s *faultDiskSink) Close() error {
	baseErr := s.DiskSink.Close()
	if s.closeErr != nil {
		s.closeFaults.Add(1)
		return s.closeErr
	}
	return baseErr
}

type diskSinkIOErrCase struct {
	name             string
	submitErr        error
	flushErr         error
	closeErr         error
	wantSubmitFaults int64
	wantFlushFaults  int64
	wantCloseFaults  int64
	wantDurableFull  bool
	wantSingleFetch  bool
}

func TestRegression_DiskSinkCallerIOErrors(t *testing.T) {
	ioErr := errors.New("injected disk sink EIO")
	cases := []diskSinkIOErrCase{
		{name: "SubmitIOError", submitErr: ioErr, wantSubmitFaults: 1, wantSingleFetch: true},
		{name: "FlushAndSyncIOError", flushErr: ioErr, wantFlushFaults: 1},
		{name: "CloseIOError", closeErr: ioErr, wantCloseFaults: 1, wantDurableFull: true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runDiskSinkCallerIOErrorCase(t, i, tc, ioErr)
			})
		})
	}
}

func runDiskSinkCallerIOErrorCase(t *testing.T, idx int, tc diskSinkIOErrCase, wantErr error) {
	t.Helper()
	before := goleak.IgnoreCurrent()
	env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
	uri := "https://cdn.test/" + tc.name + ".bin"
	payload := tck.DeterministicPayload(uint64(9000+idx), 64<<10)
	env.fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		TotalLength:  int64(len(payload)),
		Body:         payload,
		AcceptRanges: true,
		ETag:         `"sink-io-v1"`,
	})
	var openedSink atomic.Pointer[faultDiskSink]
	eng := env.newEngine(t, func(cfg *rangesteal.Config) {
		cfg.SinkFactory = &gatedOpenSinkFactory{
			inner: env.sinkFactory,
			onOpen: func(_ int64, ctx context.Context, scfg ports.DiskSinkConfig) (ports.DiskSink, error) {
				inner, err := env.sinkFactory.OpenSink(ctx, scfg)
				if err != nil {
					return nil, err
				}
				wrapped := &faultDiskSink{
					DiskSink:        inner,
					submitErr:       tc.submitErr,
					flushAndSyncErr: tc.flushErr,
					closeErr:        tc.closeErr,
				}
				openedSink.Store(wrapped)
				return wrapped, nil
			},
		}
	})
	opts := defaultEffectiveOptions(t)
	opts.Split = 1
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeHTTPTask(t, int64(9000+idx), env.dir, []string{uri}), opts, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	timeout := env.clk.NewTimer(10 * time.Second)
	defer timeout.Stop()
	select {
	case <-cb.errCh:
	case <-cb.doneCh:
		t.Fatalf("%s unexpectedly reported OnCompleted", tc.name)
	case <-timeout.C():
		_ = sess.Cancel(context.Background())
		t.Fatalf("%s hung waiting for OnError", tc.name)
	}
	synctest.Wait()
	assertDiskSinkIOErrorOutcome(t, tc, wantErr, cb, openedSink.Load(), env, sess, len(payload))
	assertNoLeakedHandles(t, env, tc.name)
	goleak.VerifyNone(t, before)
}

func assertDiskSinkIOErrorOutcome(
	t *testing.T,
	tc diskSinkIOErrCase,
	wantErr error,
	cb *testCallbacks,
	sink *faultDiskSink,
	env *testEnv,
	sess ports.ProtocolSession,
	payloadLen int,
) {
	t.Helper()
	cb.mu.Lock()
	gotErr := cb.errVal
	cb.mu.Unlock()
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("%s OnError = %v, want errors.Is(_, %v)", tc.name, gotErr, wantErr)
	}
	if sink == nil {
		t.Fatalf("%s never opened DiskSink", tc.name)
	}
	if got := sink.submitFaults.Load(); got != tc.wantSubmitFaults {
		t.Fatalf("%s submitFaults = %d, want %d", tc.name, got, tc.wantSubmitFaults)
	}
	if got := sink.flushFaults.Load(); got != tc.wantFlushFaults {
		t.Fatalf("%s flushFaults = %d, want %d", tc.name, got, tc.wantFlushFaults)
	}
	if got := sink.closeFaults.Load(); got != tc.wantCloseFaults {
		t.Fatalf("%s closeFaults = %d, want %d", tc.name, got, tc.wantCloseFaults)
	}
	if tc.wantSingleFetch && env.fetcher.FetchCount() != 1 {
		t.Fatalf("%s FetchCount = %d, want 1 (must fail fast without retrying disk error)", tc.name, env.fetcher.FetchCount())
	}
	snap, _ := sess.Snapshot()
	segs := snap.Segments
	if tc.wantDurableFull {
		if got := segs.TotalCovered(); got != int64(payloadLen) {
			t.Fatalf("%s durable TotalCovered = %d, want %d", tc.name, got, payloadLen)
		}
		return
	}
	if !segs.IsEmpty() {
		t.Fatalf("%s durable Segments unexpectedly non-empty: %d bytes", tc.name, segs.TotalCovered())
	}
}

type errorFlushSpySink struct {
	ports.DiskSink
	onFlush      func(ctx context.Context) (bool, error)
	flushCalls   atomic.Int64
	flushStarted chan struct{}
	flushOnce    sync.Once
}

func (s *errorFlushSpySink) FlushAndSync(ctx context.Context) error {
	s.flushCalls.Add(1)
	s.flushOnce.Do(func() {
		if s.flushStarted != nil {
			close(s.flushStarted)
		}
	})
	if s.onFlush != nil {
		if handled, err := s.onFlush(ctx); handled {
			return err
		}
	}
	return s.DiskSink.FlushAndSync(ctx)
}

type bgRS04Harness struct {
	env       *testEnv
	eng       *rangesteal.Engine
	opts      option.EffectiveTaskOptions
	tk        *task.Task
	partDest  pathalg.LocalRootedDest
	payload   []byte
	tailAcked chan struct{}
	spy       atomic.Pointer[errorFlushSpySink]
}

func newBGRS04Harness(
	t *testing.T,
	id int64,
	fileName, uri, etag string,
	priorEnd int64,
	onFlush func(ctx context.Context) (bool, error),
	flushStarted chan struct{},
) *bgRS04Harness {
	t.Helper()
	const (
		totalLen = 128 << 10
		tailStep = 32 << 10
	)
	env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
	payload := tck.DeterministicPayload(uint64(id), totalLen)
	env.fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		TotalLength:  totalLen,
		Body:         payload,
		AcceptRanges: true,
		ETag:         etag,
	})

	var (
		tk       *task.Task
		partDest pathalg.LocalRootedDest
	)
	if priorEnd > 0 {
		tk, partDest = seedResumableTask(t, env, id, uri, fileName, etag, payload, priorEnd)
	} else {
		tk = makeHTTPTask(t, id, env.dir, []string{uri})
		partDest = mustDest(t, fileName+rangesteal.DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX)
	}

	tailAcked := make(chan struct{})
	var ackOnce sync.Once
	ackTarget := priorEnd + tailStep

	var rangeCalls atomic.Int64
	env.fetcher.SetFaultHook(func(ctx context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op != sim.FetchOpRange {
			return sim.SimFetchFault{}
		}
		if rangeCalls.Add(1) == 1 {
			return sim.SimFetchFault{
				HasResetAfter:   true,
				ResetAfterBytes: tailStep,
				ReadChunkSize:   tailStep,
			}
		}
		select {
		case <-tailAcked:
		case <-ctx.Done():
		}
		return sim.SimFetchFault{HTTPStatus: 403}
	})

	h := &bgRS04Harness{
		env:       env,
		tk:        tk,
		partDest:  partDest,
		payload:   payload,
		tailAcked: tailAcked,
	}
	h.eng = env.newEngine(t, func(cfg *rangesteal.Config) {
		cfg.ProgressInterval = 10 * time.Second
		cfg.WatchdogInterval = 10 * time.Second
		cfg.SinkFactory = &gatedOpenSinkFactory{
			inner: env.sinkFactory,
			onOpen: func(_ int64, ctx context.Context, scfg ports.DiskSinkConfig) (ports.DiskSink, error) {
				origAck := scfg.OnAckFlushed
				scfg.OnAckFlushed = func(offset, length int64) {
					if origAck != nil {
						origAck(offset, length)
					}
					if offset+length >= ackTarget {
						ackOnce.Do(func() { close(tailAcked) })
					}
				}
				inner, err := env.sinkFactory.OpenSink(ctx, scfg)
				if err != nil {
					return nil, err
				}
				wrapped := &errorFlushSpySink{
					DiskSink:     inner,
					onFlush:      onFlush,
					flushStarted: flushStarted,
				}
				h.spy.Store(wrapped)
				return wrapped, nil
			},
		}
	})
	h.opts = defaultEffectiveOptions(t)
	h.opts.Split = 1
	h.opts.MaxConnectionPerServer = 1
	h.opts.MaxTries = 3
	h.opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)
	return h
}

func TestRegression_BG_RS_04_ErrorFlushingIOErrorAndRunCtxCancel(t *testing.T) {
	t.Run("IOErrorWithPriorCheckpoint", testBGRS04IOErrorWithPriorCheckpoint)
	t.Run("IOErrorWithoutPriorCheckpoint", testBGRS04IOErrorWithoutPriorCheckpoint)
	t.Run("RunCtxCancelDuringErrorFlushing", testBGRS04RunCtxCancelDuringErrorFlushing)
}

func testBGRS04IOErrorWithPriorCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		const (
			uri      = "https://cdn.test/rs04-ckpt.bin"
			freshURI = "https://cdn.test/rs04-ckpt-fresh.bin"
			priorEnd = 64 << 10
		)
		h := newBGRS04Harness(t, 9101, "rs04-ckpt.bin", uri, `"rs04-v1"`, priorEnd, nil, nil)
		ioErr := errors.New("injected errorFlushing sync EIO")
		var syncFaults atomic.Int64
		h.env.sinkFactory.SetFaultHook(func(op sim.SinkOp, _, _ int64) error {
			if op == sim.SinkOpSync {
				syncFaults.Add(1)
				return ioErr
			}
			return nil
		})

		cb := newTestCallbacks()
		sess, err := h.eng.Start(context.Background(), h.tk, h.opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		synctest.Wait()

		if got := syncFaults.Load(); got != 1 {
			t.Fatalf("SinkOpSync faults = %d, want 1", got)
		}
		assertBGRS04Terminal(t, h, sess, cb, kind, errVal, priorEnd, true)
		assertNoLeakedHandles(t, h.env, "bg-rs-04-io-err-ckpt")

		h.env.sinkFactory.SetFaultHook(nil)
		h.env.sfs.CrashAndReopen()
		h.env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{freshURI},
			TotalLength:  int64(len(h.payload)),
			Body:         h.payload,
			AcceptRanges: true,
			ETag:         `"rs04-v1"`,
		})
		var resumedStarts []int64
		h.env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				resumedStarts = append(resumedStarts, call.Start)
			}
			return sim.SimFetchFault{}
		})
		tk2 := makeHTTPTask(t, 9111, h.env.dir, []string{freshURI})
		tk2.Files = cb.lastMeta.Files
		tk2.Progress, _ = sess.Snapshot()
		cb2 := newTestCallbacks()
		eng2 := h.env.newEngine(t, nil)
		if _, err := eng2.Start(context.Background(), tk2, h.opts, cb2); err != nil {
			t.Fatalf("Start(resume): %v", err)
		}
		cb2.waitDone(t)
		if len(resumedStarts) == 0 || resumedStarts[0] != priorEnd {
			t.Fatalf("resumed range starts = %v, want first start == %d", resumedStarts, priorEnd)
		}
		assertPartFileEquals(t, h.env.sfs, h.env.dir, h.partDest, h.payload)
		assertNoLeakedHandles(t, h.env, "bg-rs-04-io-err-ckpt-resume")
		goleak.VerifyNone(t, before)
	})
}

func testBGRS04IOErrorWithoutPriorCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		h := newBGRS04Harness(t, 9102, "rs04-empty.bin", "https://cdn.test/rs04-empty.bin", `"rs04-v2"`, 0, nil, nil)
		ioErr := errors.New("injected errorFlushing sync EIO (no checkpoint)")
		var syncFaults atomic.Int64
		h.env.sinkFactory.SetFaultHook(func(op sim.SinkOp, _, _ int64) error {
			if op == sim.SinkOpSync {
				syncFaults.Add(1)
				return ioErr
			}
			return nil
		})

		cb := newTestCallbacks()
		sess, err := h.eng.Start(context.Background(), h.tk, h.opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		synctest.Wait()

		if got := syncFaults.Load(); got != 1 {
			t.Fatalf("SinkOpSync faults = %d, want 1", got)
		}
		assertBGRS04Terminal(t, h, sess, cb, kind, errVal, 0, false)
		assertNoLeakedHandles(t, h.env, "bg-rs-04-io-err-empty")
		goleak.VerifyNone(t, before)
	})
}

func testBGRS04RunCtxCancelDuringErrorFlushing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		const priorEnd = 64 << 10
		flushStarted := make(chan struct{})
		flushCanceled := make(chan struct{})
		h := newBGRS04Harness(
			t,
			9103,
			"rs04-cancel.bin",
			"https://cdn.test/rs04-cancel.bin",
			`"rs04-v3"`,
			priorEnd,
			func(ctx context.Context) (bool, error) {
				<-ctx.Done()
				close(flushCanceled)
				return true, ctx.Err()
			},
			flushStarted,
		)

		runCtx, cancelRun := context.WithCancel(context.Background())
		defer cancelRun()
		cb := newTestCallbacks()
		sess, err := h.eng.Start(runCtx, h.tk, h.opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-flushStarted
		synctest.Wait()
		select {
		case <-h.tailAcked:
		default:
			t.Fatal("expected unsynced tail AckFlushed before entering phaseErrorFlushing FlushAndSync")
		}
		cancelRun()
		<-flushCanceled

		kind, errVal := cb.waitError(t)
		synctest.Wait()

		assertBGRS04Terminal(t, h, sess, cb, kind, errVal, priorEnd, true)
		assertNoLeakedHandles(t, h.env, "bg-rs-04-runctx-cancel")
		goleak.VerifyNone(t, before)
	})
}

func assertBGRS04Terminal(
	t *testing.T,
	h *bgRS04Harness,
	sess ports.ProtocolSession,
	cb *testCallbacks,
	kind task.ErrorKind,
	errVal error,
	wantDurable int64,
	wantProgressCallback bool,
) {
	t.Helper()
	if kind != task.ErrorAuthFailed || !errors.Is(errVal, ports.ErrLinkExpired) {
		t.Fatalf("OnError = (%v, %v), want (ErrorAuthFailed, ErrLinkExpired)", kind, errVal)
	}
	spy := h.spy.Load()
	if spy == nil || spy.flushCalls.Load() != 1 {
		t.Fatalf("FlushAndSync calls = %v, want 1", spy)
	}
	snap, _ := sess.Snapshot()
	if snap.CompletedLength != wantDurable || snap.Segments.TotalCovered() != wantDurable {
		t.Fatalf("Snapshot durable progress = (completed=%d segs=%d), want %d",
			snap.CompletedLength, snap.Segments.TotalCovered(), wantDurable)
	}
	cb.mu.Lock()
	progCnt := cb.progressCnt
	lastProg := cb.lastProgress.Clone()
	cb.mu.Unlock()
	if wantProgressCallback {
		if progCnt == 0 || !lastProg.Segments.Equal(h.tk.Progress.Segments) {
			t.Fatalf("OnProgress = (cnt=%d segs=%v), want checkpoint %v",
				progCnt, lastProg.Segments.Ranges(), h.tk.Progress.Segments.Ranges())
		}
		durable, err := h.env.sfs.ReadFileDurable(h.env.dir, h.partDest)
		if err != nil {
			t.Fatalf("ReadFileDurable: %v", err)
		}
		if len(durable) != int(wantDurable) || sha256Hex(durable) != sha256Hex(h.payload[:wantDurable]) {
			t.Fatalf("durable disk bytes = %d (%s), want %d (%s)",
				len(durable), sha256Hex(durable), wantDurable, sha256Hex(h.payload[:wantDurable]))
		}
		return
	}
	if progCnt != 0 {
		t.Fatalf("expected no OnProgress without prior checkpoint, got %d (%+v)", progCnt, lastProg)
	}
	durable, err := h.env.sfs.ReadFileDurable(h.env.dir, h.partDest)
	if !errors.Is(err, ports.ErrNotFound) && len(durable) != 0 {
		t.Fatalf("expected 0 durable bytes without checkpoint, got len=%d err=%v", len(durable), err)
	}
}

type hookRangeFetcher struct {
	inner        ports.RangeFetcher
	onProbe      func(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error, bool)
	onFetchRange func(ctx context.Context, uri string, start, end int64, opts ports.FetchOptions) (io.ReadCloser, error, bool)
}

func (f *hookRangeFetcher) Probe(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error) {
	if f.onProbe != nil {
		if meta, err, handled := f.onProbe(ctx, uris, opts); handled {
			return meta, err
		}
	}
	return f.inner.Probe(ctx, uris, opts)
}

func (f *hookRangeFetcher) FetchRange(ctx context.Context, uri string, start, end int64, opts ports.FetchOptions) (io.ReadCloser, error) {
	if f.onFetchRange != nil {
		if rc, err, handled := f.onFetchRange(ctx, uri, start, end, opts); handled {
			return rc, err
		}
	}
	return f.inner.FetchRange(ctx, uri, start, end, opts)
}

type scriptedReader struct {
	readFn  func(p []byte) (int, error)
	onClose func()
	once    sync.Once
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	return r.readFn(p)
}

func (r *scriptedReader) Close() error {
	r.once.Do(func() {
		if r.onClose != nil {
			r.onClose()
		}
	})
	return nil
}

type gateClock struct {
	ports.Clock
	armNow  atomic.Bool
	paused  chan struct{}
	release chan struct{}
}

func newGateClock(inner ports.Clock) *gateClock {
	return &gateClock{
		Clock:   inner,
		paused:  make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *gateClock) Now() time.Time {
	if c.armNow.CompareAndSwap(true, false) {
		close(c.paused)
		<-c.release
	}
	return c.Clock.Now()
}

func waitSignalOrCtx(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func makeRS01ExpiredReader(
	ctx context.Context,
	chunk []byte,
	ackedCh, peerCh <-chan struct{},
	msg string,
	onClose func(),
) *scriptedReader {
	var sent bool
	return &scriptedReader{
		readFn: func(p []byte) (int, error) {
			if !sent {
				sent = true
				return copy(p, chunk), nil
			}
			if err := waitSignalOrCtx(ctx, ackedCh); err != nil {
				return 0, err
			}
			if err := waitSignalOrCtx(ctx, peerCh); err != nil {
				return 0, err
			}
			return 0, &ports.RemoteError{Kind: ports.ErrLinkExpired, HTTPStatus: 403, Message: msg}
		},
		onClose: onClose,
	}
}

func assertRS01ExpiredFlushPreserved(
	t *testing.T,
	sess ports.ProtocolSession,
	spyPtr *atomic.Pointer[errorFlushSpySink],
	kind task.ErrorKind,
	errVal error,
	wantStart, chunkLen int64,
) {
	t.Helper()
	if kind != task.ErrorAuthFailed || !errors.Is(errVal, ports.ErrLinkExpired) {
		t.Fatalf("OnError = (%v, %v), want (ErrorAuthFailed, ErrLinkExpired)", kind, errVal)
	}
	var flushCalls int64
	if spy := spyPtr.Load(); spy != nil {
		flushCalls = spy.flushCalls.Load()
	}
	if flushCalls < 1 {
		t.Fatalf("FlushAndSync calls = %d, want >= 1", flushCalls)
	}
	snap, _ := sess.Snapshot()
	if snap.CompletedLength < chunkLen || !snap.Segments.ContainsRange(wantStart, wantStart+chunkLen) {
		t.Fatalf("terminal Snapshot dropped flushed bytes: completed=%d segs=%v, want [%d,%d)",
			snap.CompletedLength, snap.Segments.Ranges(), wantStart, wantStart+chunkLen)
	}
}

func newRS01SpySinkFactory(
	inner ports.DiskSinkFactory,
	chunkLen int64,
	ackedCh chan struct{},
	spyPtr *atomic.Pointer[errorFlushSpySink],
) ports.DiskSinkFactory {
	var ackOnce sync.Once
	return &gatedOpenSinkFactory{
		inner: inner,
		onOpen: func(_ int64, ctx context.Context, scfg ports.DiskSinkConfig) (ports.DiskSink, error) {
			origAck := scfg.OnAckFlushed
			scfg.OnAckFlushed = func(offset, length int64) {
				if origAck != nil {
					origAck(offset, length)
				}
				if offset+length >= chunkLen {
					ackOnce.Do(func() { close(ackedCh) })
				}
			}
			sink, err := inner.OpenSink(ctx, scfg)
			if err != nil {
				return nil, err
			}
			spy := &errorFlushSpySink{DiskSink: sink}
			spyPtr.Store(spy)
			return spy, nil
		},
	}
}

func TestRegression_RS01_MirrorLastErrOverwrite(t *testing.T) {
	t.Run("TransientPeerOverwritesExpiredAndSkipsErrorFlush", testRS01TransientPeer)
	t.Run("EvictedPeerOverwritesExpiredAndSkipsErrorFlush", testRS01EvictedPeer)
	t.Run("DeadMirrorPeerTransientBurnsViableMirrorBudget", testRS01BurnsViableBudget)
}

func testRS01TransientPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs01-transient.bin"
			totalLen = 256 << 10
			chunkLen = 32 << 10
		)
		payload := tck.DeterministicPayload(7101, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs01-t"`,
		})

		w1Acked, w2Started, w1Closed, releaseW2 := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls, w1Start atomic.Int64
		var spyPtr atomic.Pointer[errorFlushSpySink]

		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onFetchRange: func(ctx context.Context, _ string, start, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				switch calls.Add(1) {
				case 1:
					w1Start.Store(start)
					return makeRS01ExpiredReader(ctx, payload[start:start+chunkLen], w1Acked, w2Started, "signed link expired", func() { close(w1Closed) }), nil, true
				case 2:
					close(w2Started)
					if err := waitSignalOrCtx(ctx, releaseW2); err != nil {
						return nil, err, true
					}
					return nil, &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, Message: "peer worker transient"}, true
				default:
					return nil, nil, false
				}
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.ReadBufferSize = chunkLen
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 10 * time.Second
			cfg.SinkFactory = newRS01SpySinkFactory(env.sinkFactory, chunkLen, w1Acked, &spyPtr)
		})
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 2, 2
		opts.MinSplitSize = mustByteSize(t, 64<<10)
		opts.MaxTries = 5
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 7101, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-w1Closed
		synctest.Wait()
		close(releaseW2)

		kind, errVal := cb.waitError(t)
		synctest.Wait()
		assertRS01ExpiredFlushPreserved(t, sess, &spyPtr, kind, errVal, w1Start.Load(), chunkLen)
		assertNoLeakedHandles(t, env, "rs01-transient")
		goleak.VerifyNone(t, before)
	})
}

func testRS01EvictedPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs01-evict.bin"
			totalLen = 256 << 10
			chunkLen = 32 << 10
		)
		payload := tck.DeterministicPayload(7102, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs01-e"`,
		})

		w1Acked, w2Started := make(chan struct{}), make(chan struct{})
		var calls, w1Start atomic.Int64
		var spyPtr atomic.Pointer[errorFlushSpySink]

		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onFetchRange: func(ctx context.Context, _ string, start, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				switch calls.Add(1) {
				case 1:
					w1Start.Store(start)
					return makeRS01ExpiredReader(ctx, payload[start:start+chunkLen], w1Acked, w2Started, "signed link expired", nil), nil, true
				case 2:
					close(w2Started)
					return &scriptedReader{readFn: func(_ []byte) (int, error) { <-ctx.Done(); return 0, ctx.Err() }}, nil, true
				default:
					return nil, nil, false
				}
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.ReadBufferSize = chunkLen
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 50 * time.Millisecond
			cfg.StallTimeout = 200 * time.Millisecond
			cfg.SinkFactory = newRS01SpySinkFactory(env.sinkFactory, chunkLen, w1Acked, &spyPtr)
		})
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 2, 2
		opts.MinSplitSize = mustByteSize(t, 64<<10)
		opts.MaxTries = 5

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 7102, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		synctest.Wait()
		assertRS01ExpiredFlushPreserved(t, sess, &spyPtr, kind, errVal, w1Start.Load(), chunkLen)
		assertNoLeakedHandles(t, env, "rs01-evict")
		goleak.VerifyNone(t, before)
	})
}

func makeUnknownLenResetReader(ctx context.Context, payload []byte, ackedCh <-chan struct{}, msg string) *scriptedReader {
	var sent bool
	return &scriptedReader{
		readFn: func(p []byte) (int, error) {
			if !sent {
				sent = true
				return copy(p, payload), nil
			}
			if err := waitSignalOrCtx(ctx, ackedCh); err != nil {
				return 0, err
			}
			return 0, &ports.RemoteError{Kind: ports.ErrTransientRemote, Message: msg, Cause: io.ErrUnexpectedEOF}
		},
	}
}

func newRS01BudgetFetcher(
	env *testEnv,
	uri0, uri1 string,
	payload []byte,
	chunkLen int64,
	m0W1Acked, m0W2Started, m0W1Closed, m1FailedOnce, releaseM0W2 chan struct{},
) ports.RangeFetcher {
	var m0Calls, m1Calls atomic.Int64
	return &hookRangeFetcher{
		inner: env.fetcher,
		onProbe: func(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error, bool) {
			delay := time.Millisecond
			if len(uris) > 0 && uris[0] == uri1 {
				delay = 20 * time.Millisecond
			}
			if err := env.clk.Sleep(ctx, delay); err != nil {
				return ports.ResourceMeta{}, err, true
			}
			meta, err := env.fetcher.Probe(ctx, uris, opts)
			return meta, err, true
		},
		onFetchRange: func(ctx context.Context, uri string, start, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
			if uri == uri0 {
				switch m0Calls.Add(1) {
				case 1:
					return makeRS01ExpiredReader(ctx, payload[start:start+chunkLen], m0W1Acked, m0W2Started, "m0 expired", func() { close(m0W1Closed) }), nil, true
				case 2:
					close(m0W2Started)
					if err := waitSignalOrCtx(ctx, releaseM0W2); err != nil {
						return nil, err, true
					}
					return nil, &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, Message: "m0 peer transient"}, true
				}
			}
			if uri == uri1 && m1Calls.Add(1) == 1 {
				close(m1FailedOnce)
				return nil, &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, Message: "m1 single transient"}, true
			}
			return nil, nil, false
		},
	}
}

func testRS01BurnsViableBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri0     = "https://m0.test/rs01-budget.bin"
			uri1     = "https://m1.test/rs01-budget.bin"
			totalLen = 128 << 10
			chunkLen = 32 << 10
		)
		payload := tck.DeterministicPayload(7103, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri0, uri1}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs01-b"`,
		})

		m0W1Acked, m0W2Started, m0W1Closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		m1FailedOnce, releaseM0W2 := make(chan struct{}), make(chan struct{})
		var ackOnce sync.Once
		fetcher := newRS01BudgetFetcher(env, uri0, uri1, payload, chunkLen, m0W1Acked, m0W2Started, m0W1Closed, m1FailedOnce, releaseM0W2)

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.ReadBufferSize = chunkLen
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 10 * time.Second
			cfg.SinkFactory = &ackObservingSinkFactory{
				inner: env.sinkFactory,
				onAck: func(offset, length int64) {
					if offset+length >= chunkLen {
						ackOnce.Do(func() { close(m0W1Acked) })
					}
				},
			}
		})
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 2, 2
		opts.MinSplitSize = mustByteSize(t, 64<<10)
		opts.MaxTries = 2
		opts.RetryWait = algebraic.FromStdDuration(20 * time.Millisecond)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 7103, env.dir, []string{uri0, uri1}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-m0W1Closed
		<-m1FailedOnce
		synctest.Wait()
		close(releaseM0W2)

		cb.waitDone(t)
		synctest.Wait()
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "rs01-budget.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		assertNoLeakedHandles(t, env, "rs01-budget")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS02_UnknownLengthRetryZeroByteEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri       = "https://cdn.test/rs02-unknown.bin"
			firstSize = 400
		)
		firstPayload := tck.DeterministicPayload(7201, firstSize)
		partDest := mustDest(t, "rs02-unknown.bin.part", pathalg.LocalPathFlavorPOSIX)

		firstAcked := make(chan struct{})
		var ackOnce sync.Once
		var calls atomic.Int64

		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(_ context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				return ports.ResourceMeta{FinalURI: uri, ContentLength: task.UnknownLength, AcceptRanges: false}, nil, true
			},
			onFetchRange: func(ctx context.Context, _ string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if calls.Add(1) == 1 {
					return makeUnknownLenResetReader(ctx, firstPayload, firstAcked, "mid-stream reset"), nil, true
				}
				return &scriptedReader{readFn: func(_ []byte) (int, error) { return 0, io.EOF }}, nil, true
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.SinkFactory = &ackObservingSinkFactory{
				inner: env.sinkFactory,
				onAck: func(offset, length int64) {
					if offset+length >= firstSize {
						ackOnce.Do(func() { close(firstAcked) })
					}
				},
			}
		})
		opts := defaultEffectiveOptions(t)
		opts.MaxTries = 3
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 7201, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		synctest.Wait()

		snap, _ := sess.Snapshot()
		if err := snap.Validate(); err != nil {
			t.Fatalf("OnCompleted emitted invalid Snapshot (%+v): Validate() = %v", snap, err)
		}
		if snap.TotalLength != 0 || snap.CompletedLength != 0 || !snap.Segments.IsEmpty() {
			t.Fatalf("unexpected 0-byte completion Snapshot: %+v", snap)
		}
		assertPartFileEquals(t, env.sfs, env.dir, partDest, nil)
		assertNoLeakedHandles(t, env, "rs02-unknown-eof")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_G3_UnknownLenShorterEOFCleanRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri       = "https://cdn.test/g3-shorter.bin"
			firstLen  = 4096
			secondLen = 2048
		)
		payload1 := bytes.Repeat([]byte{0x11}, firstLen)
		payload2 := bytes.Repeat([]byte{0x22}, secondLen)
		partDest := mustDest(t, "g3-shorter.bin.part", pathalg.LocalPathFlavorPOSIX)

		firstAcked := make(chan struct{})
		var ackOnce sync.Once
		var calls atomic.Int64

		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(_ context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				return ports.ResourceMeta{FinalURI: uri, ContentLength: task.UnknownLength, AcceptRanges: false}, nil, true
			},
			onFetchRange: func(ctx context.Context, _ string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if calls.Add(1) == 1 {
					return makeUnknownLenResetReader(ctx, payload1, firstAcked, "attempt 1 reset"), nil, true
				}
				return io.NopCloser(bytes.NewReader(payload2)), nil, true
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 10 * time.Second
			cfg.SinkFactory = &ackObservingSinkFactory{
				inner: env.sinkFactory,
				onAck: func(offset, length int64) {
					if offset+length >= firstLen {
						ackOnce.Do(func() { close(firstAcked) })
					}
				},
			}
		})
		opts := defaultEffectiveOptions(t)
		opts.MaxTries = 3
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 8951, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		synctest.Wait()

		snap, _ := sess.Snapshot()
		if err := snap.Validate(); err != nil {
			t.Fatalf("Snapshot.Validate(): %v", err)
		}
		if snap.TotalLength != secondLen || snap.CompletedLength != secondLen || snap.Segments.TotalCovered() != secondLen {
			t.Fatalf("Snapshot = %+v, want clean %dB", snap, secondLen)
		}
		cb.mu.Lock()
		lastProg := cb.lastProgress.Clone()
		cb.mu.Unlock()
		if lastProg.Segments.TotalCovered() != secondLen {
			t.Fatalf("OnProgress segments covered = %d, want %d", lastProg.Segments.TotalCovered(), secondLen)
		}
		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload2)
		assertNoLeakedHandles(t, env, "g3-shorter-eof")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS03_OversizedPartResumeResetsPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri        = "https://cdn.test/rs03-oversized.bin"
			totalLen   = 100
			priorEnd   = 50
			garbageLen = 400
		)
		payload := tck.DeterministicPayload(8101, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"v1"`,
		})

		if err := env.sfs.EnsureRoot(env.dir, 0o755); err != nil {
			t.Fatalf("EnsureRoot: %v", err)
		}
		rel := mustDest(t, "rs03-oversized.bin", pathalg.LocalPathFlavorPOSIX)
		partDest := mustDest(t, "rs03-oversized.bin.part", pathalg.LocalPathFlavorPOSIX)
		oversized := append(append([]byte(nil), payload...), bytes.Repeat([]byte{0xAA}, garbageLen)...)
		if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
			return root.AtomicReplace(partDest, oversized, 0o644)
		}); err != nil {
			t.Fatalf("seed oversized part: %v", err)
		}

		priorSegs, err := interval.New(interval.Range{Start: 0, End: priorEnd})
		if err != nil {
			t.Fatalf("interval.New: %v", err)
		}
		tk := makeHTTPTask(t, 8101, env.dir, []string{uri})
		tk.Files = []task.TaskFile{{Index: 0, RelPath: rel, Length: totalLen, CompletedLength: priorEnd, Selected: true}}
		tk.Progress = task.TaskProgress{TotalLength: totalLen, CompletedLength: priorEnd, Segments: priorSegs, ETag: `"v1"`, AcceptRanges: true}

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		synctest.Wait()

		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload)
		assertNoLeakedHandles(t, env, "rs03-oversized")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS05_PauseAndCancelWithCanceledCtx(t *testing.T) {
	t.Run("PauseWithCanceledCtxDrainsSession", func(t *testing.T) {
		testRS05CanceledCtx(t, true)
	})
	t.Run("CancelWithCanceledCtxDrainsSession", func(t *testing.T) {
		testRS05CanceledCtx(t, false)
	})
}

func testRS05CanceledCtx(t *testing.T, pause bool) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs05-drain.bin"
			totalLen = 1 << 20
		)
		payload := tck.DeterministicPayload(7301, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs05"`,
		})

		fetchStarted := make(chan struct{})
		var fetchOnce sync.Once
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				fetchOnce.Do(func() { close(fetchStarted) })
				return sim.SimFetchFault{BytesPerSecond: 32 << 10, ReadChunkSize: 4 << 10}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 7301, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		<-fetchStarted

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		if pause {
			if err := sess.Pause(canceledCtx); err != nil {
				t.Fatalf("Pause(canceledCtx): %v", err)
			}
		} else {
			if err := sess.Cancel(canceledCtx); err != nil {
				t.Fatalf("Cancel(canceledCtx): %v", err)
			}
		}
		assertNoLeakedHandles(t, env, "rs05-canceled-ctx")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS07_SelfCanceledProbeOnLaggingFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uriInit  = "https://init.test/rs07.bin"
			uri0     = "https://m0.test/rs07.bin"
			uri1     = "https://m1.test/rs07.bin"
			totalLen = 64 << 10
			chunkLen = 32 << 10
		)
		payload := tck.DeterministicPayload(7401, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uriInit, uri0, uri1}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs07"`,
		})

		initFetchStarted, m1ProbeCanceled, releaseM1Probe := make(chan struct{}), make(chan struct{}), make(chan struct{})
		m0RetryStarted, releaseM0Retry := make(chan struct{}), make(chan struct{})
		var initOnce sync.Once
		var m1ProbeCalls, m0FetchCalls atomic.Int64
		var droppedOnce atomic.Bool

		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(ctx context.Context, uris []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				if len(uris) > 0 && uris[0] == uri1 && m1ProbeCalls.Add(1) == 1 {
					<-ctx.Done()
					close(m1ProbeCanceled)
					<-releaseM1Probe
					return ports.ResourceMeta{}, ctx.Err(), true
				}
				return ports.ResourceMeta{}, nil, false
			},
			onFetchRange: func(ctx context.Context, uri string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if uri == uriInit {
					initOnce.Do(func() { close(initFetchStarted) })
					return &scriptedReader{readFn: func(_ []byte) (int, error) { <-ctx.Done(); return 0, ctx.Err() }}, nil, true
				}
				if uri == uri0 && m0FetchCalls.Add(1) == 2 {
					close(m0RetryStarted)
					if err := waitSignalOrCtx(ctx, releaseM0Retry); err != nil {
						return nil, err, true
					}
					return nil, &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, Message: "m0 transient on retry"}, true
				}
				return nil, nil, false
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.ReadBufferSize = chunkLen
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 10 * time.Second
			cfg.SinkFactory = &ackDroppingSinkFactory{
				inner: env.sinkFactory,
				dropFilter: func(offset, _ int64) bool {
					return offset >= chunkLen && droppedOnce.CompareAndSwap(false, true)
				},
			}
		})
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1
		opts.MaxTries = 1
		opts.RetryWait = algebraic.FromStdDuration(50 * time.Millisecond)
		opts.ConnectTimeout = algebraic.FromStdDuration(10 * time.Second)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 7401, env.dir, []string{uriInit}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-initFetchStarted

		if err := sess.UpdateOptions(ports.SessionUpdate{Options: opts, URIs: algebraic.Some([]string{uri0, uri1})}); err != nil {
			t.Fatalf("UpdateOptions(HotSwap): %v", err)
		}
		<-m1ProbeCanceled
		<-m0RetryStarted
		synctest.Wait()

		close(releaseM1Probe)
		synctest.Wait()
		close(releaseM0Retry)

		cb.waitDone(t)
		synctest.Wait()
		if m1ProbeCalls.Load() < 2 {
			t.Fatalf("m1ProbeCalls = %d, want >= 2", m1ProbeCalls.Load())
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "rs07.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		assertNoLeakedHandles(t, env, "rs07-self-cancel-probe")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS08_RunCtxCancelNoSpuriousOnError(t *testing.T) {
	t.Run("PhaseProbing", testRS08PhaseProbing)
	t.Run("PhaseFlushing", testRS08PhaseFlushing)
}

func pauseActorAndCancelRunCtx(
	t *testing.T,
	gateClk *gateClock,
	sess ports.ProtocolSession,
	opts option.EffectiveTaskOptions,
	cancelRun context.CancelFunc,
) {
	t.Helper()
	gateClk.armNow.Store(true)
	nextOpts := opts.Clone()
	nextOpts.MaxDownloadLimit = mustByteRate(t, 1024)
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(_ context.Context) error {
			_ = sess.UpdateOptions(ports.SessionUpdate{Options: nextOpts})
			return nil
		}); err != nil {
			return err
		}
		<-gateClk.paused
		cancelRun()
		synctest.Wait()
		close(gateClk.release)
		return nil
	}); err != nil {
		t.Fatalf("pauseActorAndCancelRunCtx: %v", err)
	}
	synctest.Wait()
}

func testRS08PhaseProbing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		gateClk := newGateClock(env.clk)
		probeStarted := make(chan struct{})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Clock = gateClk
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 10 * time.Second
			cfg.Fetcher = &hookRangeFetcher{
				inner: env.fetcher,
				onProbe: func(ctx context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
					close(probeStarted)
					<-ctx.Done()
					return ports.ResourceMeta{}, ctx.Err(), true
				},
			}
		})

		runCtx, cancelRun := context.WithCancel(context.Background())
		defer cancelRun()
		opts := defaultEffectiveOptions(t)
		cb := newTestCallbacks()
		sess, err := eng.Start(runCtx, makeHTTPTask(t, 7501, env.dir, []string{"https://cdn.test/rs08-probe.bin"}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-probeStarted
		synctest.Wait()

		pauseActorAndCancelRunCtx(t, gateClk, sess, opts, cancelRun)

		cb.mu.Lock()
		gotKind, gotErr := cb.errKind, cb.errVal
		cb.mu.Unlock()
		if gotErr != nil || gotKind != task.ErrorNone {
			t.Fatalf("pure runCtx cancellation during phaseProbing emitted spurious OnError(%v, %v)", gotKind, gotErr)
		}
		assertNoLeakedHandles(t, env, "rs08-probing")
		goleak.VerifyNone(t, before)
	})
}

func testRS08PhaseFlushing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs08-flush.bin"
			totalLen = 64 << 10
		)
		payload := tck.DeterministicPayload(7502, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs08-f"`,
		})

		gateClk := newGateClock(env.clk)
		flushStarted := make(chan struct{})
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Clock = gateClk
			cfg.ProgressInterval = 10 * time.Second
			cfg.WatchdogInterval = 10 * time.Second
			cfg.SinkFactory = &gatedOpenSinkFactory{
				inner: env.sinkFactory,
				onOpen: func(_ int64, ctx context.Context, scfg ports.DiskSinkConfig) (ports.DiskSink, error) {
					inner, err := env.sinkFactory.OpenSink(ctx, scfg)
					if err != nil {
						return nil, err
					}
					return &errorFlushSpySink{
						DiskSink:     inner,
						flushStarted: flushStarted,
						onFlush: func(fctx context.Context) (bool, error) {
							<-fctx.Done()
							return true, fctx.Err()
						},
					}, nil
				},
			}
		})

		runCtx, cancelRun := context.WithCancel(context.Background())
		defer cancelRun()
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1
		cb := newTestCallbacks()
		sess, err := eng.Start(runCtx, makeHTTPTask(t, 7502, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-flushStarted
		synctest.Wait()

		pauseActorAndCancelRunCtx(t, gateClk, sess, opts, cancelRun)

		cb.mu.Lock()
		gotKind, gotErr := cb.errKind, cb.errVal
		cb.mu.Unlock()
		if gotErr != nil || gotKind != task.ErrorNone {
			t.Fatalf("pure runCtx cancellation during phaseFlushing emitted spurious OnError(%v, %v)", gotKind, gotErr)
		}
		assertNoLeakedHandles(t, env, "rs08-flushing")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS06_ThawedMirrorNotStarvedByDynamicProbe(t *testing.T) {
	t.Run("ConnectTimeout60s_ResumesPromptly", func(t *testing.T) {
		testRS06ThawedMirror(t, 60*time.Second, 30*time.Second)
	})
	t.Run("ConnectTimeoutZero_NoPermanentStall", func(t *testing.T) {
		testRS06ThawedMirror(t, 0, 0)
	})
}

func testRS06ThawedMirror(t *testing.T, connectTimeout, probeHangDur time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri0     = "https://m0.test/rs06.bin"
			uri1     = "https://m1.test/rs06.bin"
			totalLen = 64 << 10
		)
		payload := tck.DeterministicPayload(7601, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri0, uri1}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs06"`,
		})

		m1DynProbeStarted := make(chan struct{})
		var m1ProbeCalls, m0FetchCalls atomic.Int64
		var m0ErrAtMu sync.Mutex
		var m0ErrAt time.Time

		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				if len(uris) == 0 || uris[0] != uri1 {
					return ports.ResourceMeta{}, nil, false
				}
				if m1ProbeCalls.Add(1) == 1 {
					<-ctx.Done()
					return ports.ResourceMeta{}, ctx.Err(), true
				}
				close(m1DynProbeStarted)
				if probeHangDur > 0 {
					if err := env.clk.Sleep(ctx, probeHangDur); err != nil {
						return ports.ResourceMeta{}, err, true
					}
					meta, err := env.fetcher.Probe(ctx, uris, opts)
					return meta, err, true
				}
				<-ctx.Done()
				return ports.ResourceMeta{}, ctx.Err(), true
			},
			onFetchRange: func(ctx context.Context, uri string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if uri != uri0 || m0FetchCalls.Add(1) != 1 {
					return nil, nil, false
				}
				if err := waitSignalOrCtx(ctx, m1DynProbeStarted); err != nil {
					return nil, err, true
				}
				m0ErrAtMu.Lock()
				m0ErrAt = env.clk.Now()
				m0ErrAtMu.Unlock()
				return nil, &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, Message: "m0 transient blip"}, true
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.WatchdogInterval = 100 * time.Millisecond
			cfg.ProgressInterval = 10 * time.Second
		})
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1
		opts.MaxTries = 5
		opts.RetryWait = algebraic.FromStdDuration(50 * time.Millisecond)
		opts.ConnectTimeout = algebraic.FromStdDuration(connectTimeout)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 7601, env.dir, []string{uri0, uri1}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-m1DynProbeStarted
		cb.waitDone(t)
		synctest.Wait()

		m0ErrAtMu.Lock()
		errAt := m0ErrAt
		m0ErrAtMu.Unlock()
		if elapsed := env.clk.Now().Sub(errAt); elapsed >= 2*time.Second {
			t.Fatalf("download resumed after %v, want < 2s (m0 thawed at 50ms)", elapsed)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "rs06.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		assertNoLeakedHandles(t, env, "rs06-starved")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS04_ConcurrencyTargetRespectsMin(t *testing.T) {
	t.Run("Split1_MaxConn16_CapsAt1", func(t *testing.T) {
		testRS04ConcurrencyCap(t, 1, 16)
	})
	t.Run("Split16_MaxConn1_CapsAt1", func(t *testing.T) {
		testRS04ConcurrencyCap(t, 16, 1)
	})
}

func testRS04ConcurrencyCap(t *testing.T, split, maxConn int) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs04-cap.bin"
			totalLen = 4 << 20
		)
		payload := tck.DeterministicPayload(8201, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs04"`,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{Latency: 2 * time.Millisecond, BytesPerSecond: 128 << 10, ReadChunkSize: 16 << 10}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = split, maxConn
		opts.MinSplitSize = mustByteSize(t, 64<<10)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 8201, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		if err := env.clk.Sleep(context.Background(), 150*time.Millisecond); err != nil {
			t.Fatalf("Sleep: %v", err)
		}
		_, midMetrics := sess.Snapshot()
		activeConns := midMetrics.Connections
		openStreams := env.fetcher.OpenStreamCount()
		cb.waitDone(t)
		synctest.Wait()

		wantMax := min(split, maxConn)
		if activeConns > wantMax || openStreams > wantMax {
			t.Fatalf("Split=%d MaxConn=%d: observed connections=%d openStreams=%d, want <= %d",
				split, maxConn, activeConns, openStreams, wantMax)
		}
		assertNoLeakedHandles(t, env, "rs04-cap")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS09_RetryAfterCappedAgainstDoS(t *testing.T) {
	t.Run("ProbeRetryAfterMaxInt64", func(t *testing.T) {
		testRS09RetryAfterCapped(t, true)
	})
	t.Run("TransferRetryAfterMaxInt64", func(t *testing.T) {
		testRS09RetryAfterCapped(t, false)
	})
}

func testRS09RetryAfterCapped(t *testing.T, onProbe bool) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs09-retry-after.bin"
			totalLen = 16 << 10
		)
		payload := tck.DeterministicPayload(8301, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs09"`,
		})

		hugeRetryErr := &ports.RemoteError{
			Kind: ports.ErrTransientRemote, HTTPStatus: 503, RetryAfter: time.Duration(math.MaxInt64), Message: "huge retry-after",
		}
		faultReturned := make(chan struct{})
		var probeCalls, fetchCalls atomic.Int64
		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(_ context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				if onProbe && probeCalls.Add(1) == 1 {
					close(faultReturned)
					return ports.ResourceMeta{}, hugeRetryErr, true
				}
				return ports.ResourceMeta{}, nil, false
			},
			onFetchRange: func(_ context.Context, _ string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if !onProbe && fetchCalls.Add(1) == 1 {
					close(faultReturned)
					return nil, hugeRetryErr, true
				}
				return nil, nil, false
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) { cfg.Fetcher = fetcher })
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1
		opts.MaxTries = 3
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 8301, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-faultReturned

		deadline := env.clk.NewTimer(15 * time.Minute)
		defer deadline.Stop()
		select {
		case <-cb.doneCh:
			synctest.Wait()
		case <-cb.errCh:
			cb.mu.Lock()
			t.Fatalf("unexpected OnError(%v, %v)", cb.errKind, cb.errVal)
			cb.mu.Unlock()
		case <-deadline.C():
			_ = sess.Cancel(context.Background())
			synctest.Wait()
			t.Fatalf("Retry-After=MaxInt64 stalled session >= 15m (onProbe=%v)", onProbe)
		}
		assertNoLeakedHandles(t, env, "rs09-retry-after")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS10_StragglerGraceSecondarySurvivesMaxTriesOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri0     = "https://m0.test/rs10.bin"
			uri1     = "https://m1.test/rs10.bin"
			totalLen = 64 << 10
		)
		payload := tck.DeterministicPayload(8401, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri0, uri1}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs10"`,
		})

		var m1ProbeCalls atomic.Int64
		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				if len(uris) == 0 {
					return ports.ResourceMeta{}, nil, false
				}
				delay := time.Duration(0)
				if uris[0] == uri0 {
					delay = 5 * time.Millisecond
				} else if uris[0] == uri1 && m1ProbeCalls.Add(1) == 1 {
					delay = 300 * time.Millisecond
				}
				if delay > 0 {
					if err := env.clk.Sleep(ctx, delay); err != nil {
						return ports.ResourceMeta{}, err, true
					}
				}
				meta, err := env.fetcher.Probe(ctx, uris, opts)
				return meta, err, true
			},
			onFetchRange: func(ctx context.Context, uri string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if uri != uri0 {
					return nil, nil, false
				}
				if err := env.clk.Sleep(ctx, 150*time.Millisecond); err != nil {
					return nil, err, true
				}
				return nil, &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, Message: "m0 transient"}, true
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.WatchdogInterval = time.Second
			cfg.ProgressInterval = 10 * time.Second
		})
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1
		opts.MaxTries = 1
		opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)
		opts.ConnectTimeout = algebraic.FromStdDuration(60 * time.Second)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 8401, env.dir, []string{uri0, uri1}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		synctest.Wait()

		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "rs10.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		assertNoLeakedHandles(t, env, "rs10-straggler")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS11_PermanentProbeAndLocalErrorsNoInfiniteRetry(t *testing.T) {
	t.Run("Probe416UnsupportedRange", func(t *testing.T) {
		testRS11PermanentNoLoop(t, true, &ports.RemoteError{Kind: ports.ErrUnsupportedRange, HTTPStatus: 416, Message: "range not satisfiable"})
	})
	t.Run("ProbeInvalidArgument", func(t *testing.T) {
		testRS11PermanentNoLoop(t, true, fmt.Errorf("%w: bad proxy", ports.ErrInvalidArgument))
	})
	t.Run("FetchInvalidArgument", func(t *testing.T) {
		testRS11PermanentNoLoop(t, false, fmt.Errorf("%w: bad proxy", ports.ErrInvalidArgument))
	})
}

func testRS11PermanentNoLoop(t *testing.T, onProbe bool, permErr error) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs11-perm.bin"
			totalLen = 16 << 10
		)
		payload := tck.DeterministicPayload(8502, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs11"`,
		})

		var calls atomic.Int64
		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(_ context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				if onProbe {
					calls.Add(1)
					return ports.ResourceMeta{}, permErr, true
				}
				return ports.ResourceMeta{}, nil, false
			},
			onFetchRange: func(_ context.Context, _ string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if !onProbe {
					calls.Add(1)
					return nil, permErr, true
				}
				return nil, nil, false
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) { cfg.Fetcher = fetcher })
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1
		opts.MaxTries = 0
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 8502, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		deadline := env.clk.NewTimer(5 * time.Second)
		defer deadline.Stop()
		select {
		case <-cb.errCh:
			synctest.Wait()
			if c := calls.Load(); c != 1 {
				t.Fatalf("calls = %d, want 1 (permanent error must fail fast at MaxTries=0)", c)
			}
		case <-cb.doneCh:
			t.Fatal("unexpected OnCompleted")
		case <-deadline.C():
			_ = sess.Cancel(context.Background())
			synctest.Wait()
			t.Fatalf("permanent error %v looped (%d calls in 5s) with MaxTries=0", permErr, calls.Load())
		}
		assertNoLeakedHandles(t, env, "rs11-perm")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS12_StalePriorAndContinueFalseFallbackToConsensus(t *testing.T) {
	t.Run("UnmatchedPriorFallsBackToConsensus", func(t *testing.T) {
		testRS12Consensus(t, 500, 1000, true)
	})
	t.Run("ContinueFalseUsesConsensusOverStalePrior", func(t *testing.T) {
		testRS12Consensus(t, 1000, 1000, false)
	})
}

func testRS12Consensus(t *testing.T, rogueSize, priorTotal int64, allowContinue bool) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uriRogue      = "https://m0-rogue.test/rs12.bin"
			uriCons1      = "https://m1-cons.test/rs12.bin"
			uriCons2      = "https://m2-cons.test/rs12.bin"
			consensusSize = 2000
		)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uriRogue}, TotalLength: rogueSize, Body: tck.DeterministicPayload(8601, int(rogueSize)), AcceptRanges: true, ETag: `"rogue"`,
		})
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uriCons1, uriCons2}, TotalLength: consensusSize, Body: tck.DeterministicPayload(8602, consensusSize), AcceptRanges: true, ETag: `"cons"`,
		})

		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				delay := time.Millisecond
				if len(uris) > 0 && uris[0] == uriCons1 {
					delay = 20 * time.Millisecond
				} else if len(uris) > 0 && uris[0] == uriCons2 {
					delay = 25 * time.Millisecond
				}
				if err := env.clk.Sleep(ctx, delay); err != nil {
					return ports.ResourceMeta{}, err, true
				}
				meta, err := env.fetcher.Probe(ctx, uris, opts)
				return meta, err, true
			},
		}

		priorSegs, err := interval.New(interval.Range{Start: 0, End: 100})
		if err != nil {
			t.Fatalf("interval.New: %v", err)
		}
		tk := makeHTTPTask(t, 8601, env.dir, []string{uriRogue, uriCons1, uriCons2})
		tk.Progress = task.TaskProgress{TotalLength: priorTotal, CompletedLength: 100, Segments: priorSegs, AcceptRanges: true}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) { cfg.Fetcher = fetcher })
		opts := defaultEffectiveOptions(t)
		opts.Continue = allowContinue
		opts.Split, opts.MaxConnectionPerServer = 1, 1

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		synctest.Wait()

		cb.mu.Lock()
		gotLen := cb.lastMeta.TotalLength
		cb.mu.Unlock()
		if gotLen != consensusSize {
			t.Fatalf("resolved TotalLength = %d, want consensus %d", gotLen, consensusSize)
		}
		assertNoLeakedHandles(t, env, "rs12-consensus")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS13_MultiRoundProbePreservesEarlierLinkExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri0 = "https://m0.test/rs13.bin"
			uri1 = "https://m1.test/rs13.bin"
		)
		var m1Calls atomic.Int64
		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(_ context.Context, uris []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				if len(uris) > 0 && uris[0] == uri0 {
					return ports.ResourceMeta{}, &ports.RemoteError{Kind: ports.ErrLinkExpired, HTTPStatus: 403, Message: "m0 expired round 1"}, true
				}
				if len(uris) > 0 && uris[0] == uri1 {
					if m1Calls.Add(1) == 1 {
						return ports.ResourceMeta{}, &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, Message: "m1 transient round 1"}, true
					}
					return ports.ResourceMeta{}, &ports.RemoteError{Kind: ports.ErrFatalRemote, HTTPStatus: 404, Message: "m1 404 round 2"}, true
				}
				return ports.ResourceMeta{}, nil, false
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) { cfg.Fetcher = fetcher })
		opts := defaultEffectiveOptions(t)
		opts.MaxTries = 3
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 8701, env.dir, []string{uri0, uri1}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		synctest.Wait()
		if kind != task.ErrorAuthFailed || !errors.Is(errVal, ports.ErrLinkExpired) {
			t.Fatalf("OnError = (%v, %v), want (ErrorAuthFailed, ErrLinkExpired)", kind, errVal)
		}
		assertNoLeakedHandles(t, env, "rs13-multi-round")
		goleak.VerifyNone(t, before)
	})
}

func newRS14Fetcher(
	env *testEnv,
	uri0, uri1 string,
	m1Payload []byte,
	m1DynProbeDone chan struct{},
	m1FetchCalls *atomic.Int64,
) ports.RangeFetcher {
	var m1ProbeCalls atomic.Int64
	return &hookRangeFetcher{
		inner: env.fetcher,
		onProbe: func(ctx context.Context, uris []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
			if len(uris) == 0 {
				return ports.ResourceMeta{}, nil, false
			}
			if uris[0] == uri0 {
				return ports.ResourceMeta{FinalURI: uri0, ContentLength: task.UnknownLength, AcceptRanges: false}, nil, true
			}
			if uris[0] != uri1 {
				return ports.ResourceMeta{}, nil, false
			}
			if m1ProbeCalls.Add(1) == 1 {
				<-ctx.Done()
				return ports.ResourceMeta{}, ctx.Err(), true
			}
			close(m1DynProbeDone)
			return ports.ResourceMeta{FinalURI: uri1, ContentLength: int64(len(m1Payload)), AcceptRanges: false}, nil, true
		},
		onFetchRange: func(ctx context.Context, uri string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
			if uri == uri0 {
				if err := waitSignalOrCtx(ctx, m1DynProbeDone); err != nil {
					return nil, err, true
				}
				_ = env.clk.Sleep(ctx, 10*time.Millisecond)
				return nil, &ports.RemoteError{Kind: ports.ErrFatalRemote, HTTPStatus: 404, Message: "m0 gone"}, true
			}
			if uri == uri1 {
				m1FetchCalls.Add(1)
				return io.NopCloser(bytes.NewReader(m1Payload)), nil, true
			}
			return nil, nil, false
		},
	}
}

func TestRegression_RS14_DynamicProbeUnknownLenSymmetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri0        = "https://m0.test/rs14.bin"
			uri1        = "https://m1.test/rs14.bin"
			mismatchLen = 500
		)
		m1Payload := tck.DeterministicPayload(8801, mismatchLen)
		m1DynProbeDone := make(chan struct{})
		var m1FetchCalls atomic.Int64
		fetcher := newRS14Fetcher(env, uri0, uri1, m1Payload, m1DynProbeDone, &m1FetchCalls)

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.Fetcher = fetcher
			cfg.WatchdogInterval = 50 * time.Millisecond
			cfg.ProgressInterval = 10 * time.Second
		})
		opts := defaultEffectiveOptions(t)
		opts.MaxTries = 3
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)
		opts.ConnectTimeout = algebraic.FromStdDuration(60 * time.Second)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 8801, env.dir, []string{uri0, uri1}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, errVal := cb.waitError(t)
		synctest.Wait()
		if errVal == nil || m1FetchCalls.Load() != 0 {
			t.Fatalf("expected error without fetching incompatible dynamic mirror: err=%v m1FetchCalls=%d", errVal, m1FetchCalls.Load())
		}
		assertNoLeakedHandles(t, env, "rs14-dyn-unknown")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_G1_G2_URIParsingParityAndNoDoubleUnescape(t *testing.T) {
	t.Run("G1_CanHandleRejectsMalformedAndAcceptsRFC3986EmptyPort", func(t *testing.T) {
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		eng := env.newEngine(t, nil)
		for _, bad := range []string{
			"http://example.com/%ZZ",
			"http://[[[a]/file",
			"http://[not-ipv6]/file",
			"http://example.com/a#%ZZ",
			"http://bad%ZZ@example.com/file",
		} {
			if eng.CanHandle(bad) {
				t.Errorf("CanHandle(%q) = true, want false", bad)
			}
		}
		for _, good := range []string{
			"http://example.com:/file",
			"http://[::1]:/file",
			"https://[2001:db8::1]:443/v6",
		} {
			if !eng.CanHandle(good) {
				t.Errorf("CanHandle(%q) = false, want true", good)
			}
		}
	})

	t.Run("G2_NoDoublePercentUnescapeInAutoFileName", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			before := goleak.IgnoreCurrent()
			env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
			const uri = "https://example.com/dir/foo%252Fbar.zip"
			payload := tck.DeterministicPayload(8901, 256)
			env.fetcher.RegisterResource(sim.SimResource{
				URIs: []string{uri}, FinalURI: uri, TotalLength: int64(len(payload)), Body: payload, AcceptRanges: true,
			})

			eng := env.newEngine(t, nil)
			opts := defaultEffectiveOptions(t)
			opts.Split, opts.MaxConnectionPerServer = 1, 1

			cb := newTestCallbacks()
			if _, err := eng.Start(context.Background(), makeHTTPTask(t, 8901, env.dir, []string{uri}), opts, cb); err != nil {
				t.Fatalf("Start: %v", err)
			}
			cb.waitDone(t)
			synctest.Wait()

			cb.mu.Lock()
			gotName := cb.lastMeta.Name
			cb.mu.Unlock()
			if gotName != "foo%2Fbar.zip" {
				t.Fatalf("auto-resolved filename = %q, want %q", gotName, "foo%2Fbar.zip")
			}
			assertNoLeakedHandles(t, env, "g2-double-unescape")
			goleak.VerifyNone(t, before)
		})
	})
}

func TestRegression_RS11_FetcherClosedPermanentAbortsWithExplicitCode(t *testing.T) {
	closedErr := fmt.Errorf("http: fetcher closed: %w", ports.ErrFetcherClosed)
	t.Run("ProbeFetcherClosed", func(t *testing.T) {
		testRS11FetcherClosed(t, true, closedErr)
	})
	t.Run("FetchRangeFetcherClosed", func(t *testing.T) {
		testRS11FetcherClosed(t, false, closedErr)
	})
}

func testRS11FetcherClosed(t *testing.T, onProbe bool, closedErr error) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/rs11-fetcher-closed.bin"
			totalLen = 16 << 10
		)
		payload := tck.DeterministicPayload(8511, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs: []string{uri}, TotalLength: totalLen, Body: payload, AcceptRanges: true, ETag: `"rs11c"`,
		})

		var calls atomic.Int64
		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(_ context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				if onProbe {
					calls.Add(1)
					return ports.ResourceMeta{}, closedErr, true
				}
				return ports.ResourceMeta{}, nil, false
			},
			onFetchRange: func(_ context.Context, _ string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error, bool) {
				if !onProbe {
					calls.Add(1)
					return nil, closedErr, true
				}
				return nil, nil, false
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) { cfg.Fetcher = fetcher })
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1
		opts.MaxTries = 0
		opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 8511, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		deadline := env.clk.NewTimer(5 * time.Second)
		defer deadline.Stop()
		select {
		case <-cb.errCh:
			synctest.Wait()
			cb.mu.Lock()
			gotKind, gotErr := cb.errKind, cb.errVal
			cb.mu.Unlock()
			if c := calls.Load(); c != 1 {
				t.Fatalf("calls = %d, want 1 (ErrFetcherClosed must abort immediately at MaxTries=0)", c)
			}
			if gotKind != task.ErrorNetwork || !errors.Is(gotErr, ports.ErrFetcherClosed) {
				t.Fatalf("OnError = (%v, %v), want (ErrorNetwork, ports.ErrFetcherClosed)", gotKind, gotErr)
			}
		case <-cb.doneCh:
			t.Fatal("unexpected OnCompleted")
		case <-deadline.C():
			_ = sess.Cancel(context.Background())
			synctest.Wait()
			t.Fatalf("ErrFetcherClosed looped (%d calls in 5s) with MaxTries=0", calls.Load())
		}
		assertNoLeakedHandles(t, env, "rs11-fetcher-closed")
		goleak.VerifyNone(t, before)
	})
}

func TestRegression_RS15_ExpectedTotalLengthWiredToFetchRange(t *testing.T) {
	t.Run("RangedKnownLength", func(t *testing.T) {
		testRS15ExpectedTotalLength(t, 16<<10, true, 16<<10)
	})
	t.Run("NonRangedKnownLength", func(t *testing.T) {
		testRS15ExpectedTotalLength(t, 8<<10, false, 8<<10)
	})
	t.Run("UnknownLengthDisabled", func(t *testing.T) {
		testRS15ExpectedTotalLength(t, task.UnknownLength, false, 0)
	})
}

func testRS15ExpectedTotalLength(t *testing.T, totalLen int64, acceptRanges bool, wantExpected int64) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/rs15-expected-len.bin"
		bodyLen := int(totalLen)
		if bodyLen < 0 {
			bodyLen = 4 << 10
		}
		payload := tck.DeterministicPayload(8515, bodyLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: acceptRanges,
		})

		var (
			mu          sync.Mutex
			seenLengths []int64
		)
		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onFetchRange: func(ctx context.Context, u string, start, end int64, opts ports.FetchOptions) (io.ReadCloser, error, bool) {
				mu.Lock()
				seenLengths = append(seenLengths, opts.ExpectedTotalLength)
				mu.Unlock()
				rc, err := env.fetcher.FetchRange(ctx, u, start, end, opts)
				return rc, err, true
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) { cfg.Fetcher = fetcher })
		opts := defaultEffectiveOptions(t)
		opts.Split, opts.MaxConnectionPerServer = 1, 1

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 8515, env.dir, []string{uri}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		synctest.Wait()

		mu.Lock()
		got := append([]int64(nil), seenLengths...)
		mu.Unlock()
		if len(got) == 0 {
			t.Fatal("expected at least one FetchRange call")
		}
		for i, v := range got {
			if v != wantExpected {
				t.Fatalf("FetchRange[%d] ExpectedTotalLength = %d, want %d", i, v, wantExpected)
			}
		}
		assertNoLeakedHandles(t, env, "rs15-expected-len")
		goleak.VerifyNone(t, before)
	})
}
