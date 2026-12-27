package rangesteal_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"go.uber.org/goleak"
)

func TestHighConcurrencyExceeds16Threads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/high-conc.bin"
			totalLen = 4 << 20
		)
		payload := tck.DeterministicPayload(2001, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"hc-v1"`,
		})

		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{
					Latency:        2 * time.Millisecond,
					BytesPerSecond: 128 << 10,
					ReadChunkSize:  16 << 10,
				}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 32
		opts.MaxConnectionPerServer = 32
		opts.MinSplitSize = mustByteSize(t, 64<<10)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 200, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		if err := env.clk.Sleep(context.Background(), 100*time.Millisecond); err != nil {
			t.Fatalf("Sleep: %v", err)
		}
		_, midMetrics := sess.Snapshot()
		activeConns := midMetrics.Connections
		openStreams := env.fetcher.OpenStreamCount()
		cb.waitDone(t)
		if activeConns <= 16 || openStreams <= 16 {
			t.Fatalf("expected > 16 concurrent streams (no 16-thread hard cap), got connections=%d openStreams=%d fetchCount=%d",
				activeConns, openStreams, env.fetcher.FetchCount())
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "high-conc.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestTempDirSpacePreCheckAccountsForExistingPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		tempDir := mustDir(t, "/fast-ssd/temp", pathalg.LocalPathFlavorPOSIX)
		env.sfs.SetVolume(tempDir, "vol-temp")
		if err := env.sfs.EnsureRoot(tempDir, 0o755); err != nil {
			t.Fatalf("EnsureRoot(tempDir): %v", err)
		}

		const uri = "https://cdn.test/temp-resume.bin"
		payload := tck.DeterministicPayload(2002, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:              []string{uri},
			TotalLength:       int64(len(payload)),
			Body:              payload,
			AcceptRanges:      true,
			ETag:              `"temp-v1"`,
			SuggestedFileName: "ignored-name.bin",
		})

		preservedRel := mustDest(t, "preserved.bin", pathalg.LocalPathFlavorPOSIX)
		partDest := mustDest(t, "preserved.bin.dl", pathalg.LocalPathFlavorPOSIX)
		if err := env.sfs.WithRoot(tempDir, func(root ports.RootHandle) error {
			return root.AtomicReplace(partDest, payload[:48<<10], 0o644)
		}); err != nil {
			t.Fatalf("seed part: %v", err)
		}
		env.sfs.SetAvailableSpace("vol-temp", 20<<10)

		priorSegs, err := interval.New(interval.Range{Start: 0, End: 48 << 10})
		if err != nil {
			t.Fatalf("interval.New: %v", err)
		}
		tk := makeHTTPTask(t, 201, env.dir, []string{uri})
		tk.TempDir = algebraic.Some(tempDir)
		tk.Files = []task.TaskFile{{
			Index:           0,
			RelPath:         preservedRel,
			Length:          int64(len(payload)),
			CompletedLength: 48 << 10,
			Selected:        true,
		}}
		tk.Progress = task.TaskProgress{
			TotalLength:     int64(len(payload)),
			CompletedLength: 48 << 10,
			Segments:        priorSegs,
			ETag:            `"temp-v1"`,
			AcceptRanges:    true,
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.PartSuffix = ".dl"
		})
		opts := defaultEffectiveOptions(t)
		opts.Out = algebraic.Some("should-not-override-preserved.bin")
		cb := newTestCallbacks()
		_, err = eng.Start(context.Background(), tk, opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if cb.lastMeta.ResetProgress {
			t.Fatal("valid resume with matching ETag and intact .part must emit ResetProgress = false")
		}
		if cb.lastMeta.Files[0].RelPath != preservedRel {
			t.Fatalf("RelPath = %v, want preserved %v", cb.lastMeta.Files[0].RelPath, preservedRel)
		}
		assertPartFileEquals(t, env.sfs, tempDir, partDest, payload)
		goleak.VerifyNone(t, before)
	})
}

func TestUpdateOptionsLiveSplitIncreaseAndHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/live-opts.bin"
		payload := tck.DeterministicPayload(2003, 1<<20)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"opts-v1"`,
		})

		firstStarted := make(chan struct{})
		var firstOnce sync.Once
		var mu sync.Mutex
		var sawUpdatedHeader bool
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op != sim.FetchOpRange {
				return sim.SimFetchFault{}
			}
			firstOnce.Do(func() { close(firstStarted) })
			if vals := call.Options.Headers["X-Custom-Auth"]; len(vals) > 0 && vals[0] == "updated" && call.Options.UserAgent == "CustomUA/2" {
				mu.Lock()
				sawUpdatedHeader = true
				mu.Unlock()
			}
			return sim.SimFetchFault{BytesPerSecond: 128 << 10, ReadChunkSize: 16 << 10}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1
		opts.MinSplitSize = mustByteSize(t, 64<<10)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 202, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-firstStarted

		nextOpts := opts.Clone()
		nextOpts.Split = 4
		nextOpts.MaxConnectionPerServer = 4
		nextOpts.Header = []string{"X-Custom-Auth: updated"}
		nextOpts.UserAgent = "CustomUA/2"
		if err := sess.UpdateOptions(ports.SessionUpdate{Options: nextOpts}); err != nil {
			t.Fatalf("UpdateOptions: %v", err)
		}
		cb.waitDone(t)

		mu.Lock()
		gotUpdated := sawUpdatedHeader
		mu.Unlock()
		if !gotUpdated {
			t.Fatal("newly spawned work-stealing workers did not receive updated headers/UserAgent")
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "live-opts.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestUnlimitedMaxTriesAndAlreadyCompleteResume(t *testing.T) {
	t.Run("MaxTriesZeroRetriesBeyondDefaultFive", testMaxTriesZeroUnlimited)
	t.Run("AlreadyFullyFlushedResumeSkipsFetch", testAlreadyFullyFlushedResume)
	t.Run("UnknownLengthZeroByteStream", testUnknownLengthZeroByteStream)
}

func testMaxTriesZeroUnlimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/flaky-unlimited.bin"
		payload := tck.DeterministicPayload(2004, 32<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		var attempts atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange && attempts.Add(1) <= 8 {
				return sim.SimFetchFault{HTTPStatus: 503}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.MaxTries = 0
		opts.RetryWait = algebraic.FromStdDuration(20 * time.Millisecond)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 203, env.dir, []string{uri}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if attempts.Load() != 9 {
			t.Fatalf("attempts = %d, want 9", attempts.Load())
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "flaky-unlimited.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func testAlreadyFullyFlushedResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/done.bin"
		payload := tck.DeterministicPayload(2005, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"done-v1"`,
		})
		if err := env.sfs.EnsureRoot(env.dir, 0o755); err != nil {
			t.Fatalf("EnsureRoot: %v", err)
		}
		partDest := mustDest(t, "done.bin.part", pathalg.LocalPathFlavorPOSIX)
		if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
			return root.AtomicReplace(partDest, payload, 0o644)
		}); err != nil {
			t.Fatalf("seed part: %v", err)
		}
		fullSegs, err := interval.New(interval.Range{Start: 0, End: int64(len(payload))})
		if err != nil {
			t.Fatalf("interval.New: %v", err)
		}
		tk := makeHTTPTask(t, 204, env.dir, []string{uri})
		tk.Files = []task.TaskFile{{
			Index:           0,
			RelPath:         mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX),
			Length:          int64(len(payload)),
			CompletedLength: int64(len(payload)),
			Selected:        true,
		}}
		tk.Progress = task.TaskProgress{
			TotalLength:     int64(len(payload)),
			CompletedLength: int64(len(payload)),
			Segments:        fullSegs,
			ETag:            `"done-v1"`,
			AcceptRanges:    true,
		}

		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if env.fetcher.FetchCount() != 0 {
			t.Fatalf("already-complete resume called FetchRange %d times, want 0", env.fetcher.FetchCount())
		}
		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload)
		goleak.VerifyNone(t, before)
	})
}

func testUnknownLengthZeroByteStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/empty-stream.bin"
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:               []string{uri},
			TotalLength:        task.UnknownLength,
			UnknownLengthBytes: 0,
			AcceptRanges:       false,
		})
		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 205, env.dir, []string{uri}), defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		snap, _ := sess.Snapshot()
		if snap.TotalLength != 0 || snap.CompletedLength != 0 {
			t.Fatalf("empty unknown stream snapshot = %+v, want 0/0", snap)
		}
		goleak.VerifyNone(t, before)
	})
}

type blockingSyncSink struct {
	ports.DiskSink
	syncEntered chan struct{}
	enterOnce   sync.Once
	releaseSync chan struct{}
}

func (s *blockingSyncSink) Sync(ctx context.Context) error {
	s.enterOnce.Do(func() { close(s.syncEntered) })
	select {
	case <-s.releaseSync:
		return s.DiskSink.Sync(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

type blockingSyncSinkFactory struct {
	inner       ports.DiskSinkFactory
	syncEntered chan struct{}
	releaseSync chan struct{}
}

func (f *blockingSyncSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	inner, err := f.inner.OpenSink(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &blockingSyncSink{
		DiskSink:    inner,
		syncEntered: f.syncEntered,
		releaseSync: f.releaseSync,
	}, nil
}

func TestCancelWhileCheckpointSyncBlockedZeroLeaks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/blocked-sync-cancel.bin"
		payload := tck.DeterministicPayload(2006, 256<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{BytesPerSecond: 64 << 10, ReadChunkSize: 8 << 10}
			}
			return sim.SimFetchFault{}
		})

		sf := &blockingSyncSinkFactory{
			inner:       env.sinkFactory,
			syncEntered: make(chan struct{}),
			releaseSync: make(chan struct{}),
		}
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = sf
			cfg.ProgressInterval = 50 * time.Millisecond
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 206, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-sf.syncEntered
		if snap, _ := sess.Snapshot(); !snap.Segments.IsEmpty() {
			t.Fatalf("durableSegments advanced while Sync was still blocked: %+v", snap)
		}
		if err := sess.Cancel(context.Background()); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		assertNoLeakedHandles(t, env, "Cancel-during-Sync")
		goleak.VerifyNone(t, before)
	})
}

func TestResumeMissingAndTruncatedPartResetsProgress(t *testing.T) {
	t.Run("MissingPartFileResetsProgressNoHole", testResumeMissingPartResetsProgress)
	t.Run("TruncatedPartFileResetsProgressNoHole", testResumeTruncatedPartResetsProgress)
}

func testResumeMissingPartResetsProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/paused-missing.bin"
			totalLen = 128 << 10
		)
		payload := tck.DeterministicPayload(3001, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"missing-v1"`,
		})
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

		priorSegs, err := interval.New(interval.Range{Start: 0, End: 64 << 10})
		if err != nil {
			t.Fatalf("interval.New: %v", err)
		}
		rel := mustDest(t, "paused-missing.bin", pathalg.LocalPathFlavorPOSIX)
		tk := makeHTTPTask(t, 301, env.dir, []string{uri})
		tk.Files = []task.TaskFile{{
			Index:           0,
			RelPath:         rel,
			Length:          totalLen,
			CompletedLength: 64 << 10,
			Selected:        true,
		}}
		tk.Progress = task.TaskProgress{
			TotalLength:     totalLen,
			CompletedLength: 64 << 10,
			Segments:        priorSegs,
			ETag:            `"missing-v1"`,
			AcceptRanges:    true,
		}

		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)

		if !cb.lastMeta.ResetProgress {
			t.Fatal("missing .part on resume must set ResolvedMetadata.ResetProgress = true")
		}
		if len(cb.lastMeta.Files) != 1 || cb.lastMeta.Files[0].CompletedLength != 0 {
			t.Fatalf("missing .part on resume must zero Files[0].CompletedLength, got %+v", cb.lastMeta.Files)
		}
		assertFetchedFromOffsetZero(t, seenStarts)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "paused-missing.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func testResumeTruncatedPartResetsProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uri      = "https://cdn.test/paused-truncated.bin"
			totalLen = 128 << 10
		)
		payload := tck.DeterministicPayload(3002, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"trunc-v1"`,
		})
		if err := env.sfs.EnsureRoot(env.dir, 0o755); err != nil {
			t.Fatalf("EnsureRoot: %v", err)
		}
		partDest := mustDest(t, "paused-truncated.bin.part", pathalg.LocalPathFlavorPOSIX)
		if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
			return root.AtomicReplace(partDest, payload[:32<<10], 0o644)
		}); err != nil {
			t.Fatalf("seed truncated part: %v", err)
		}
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

		priorSegs, err := interval.New(interval.Range{Start: 0, End: 64 << 10})
		if err != nil {
			t.Fatalf("interval.New: %v", err)
		}
		tk := makeHTTPTask(t, 302, env.dir, []string{uri})
		tk.Files = []task.TaskFile{{
			Index:           0,
			RelPath:         mustDest(t, "paused-truncated.bin", pathalg.LocalPathFlavorPOSIX),
			Length:          totalLen,
			CompletedLength: 64 << 10,
			Selected:        true,
		}}
		tk.Progress = task.TaskProgress{
			TotalLength:     totalLen,
			CompletedLength: 64 << 10,
			Segments:        priorSegs,
			ETag:            `"trunc-v1"`,
			AcceptRanges:    true,
		}

		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)

		if !cb.lastMeta.ResetProgress {
			t.Fatal("truncated .part on resume must set ResolvedMetadata.ResetProgress = true")
		}
		assertFetchedFromOffsetZero(t, seenStarts)
		assertPartFileEquals(t, env.sfs, env.dir, partDest, payload)
		goleak.VerifyNone(t, before)
	})
}

func assertFetchedFromOffsetZero(t *testing.T, starts []int64) {
	t.Helper()
	for _, st := range starts {
		if st == 0 {
			return
		}
	}
	t.Fatalf("expected full re-download starting at offset 0, got FetchRange starts %v", starts)
}

type blockingFlushSink struct {
	ports.DiskSink
	flushCalls   *atomic.Int64
	flushEntered chan struct{}
	enterOnce    sync.Once
	releaseFlush chan struct{}
}

func (s *blockingFlushSink) FlushAndSync(ctx context.Context) error {
	s.flushCalls.Add(1)
	s.enterOnce.Do(func() { close(s.flushEntered) })
	select {
	case <-s.releaseFlush:
		return s.DiskSink.FlushAndSync(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

type blockingFlushSinkFactory struct {
	inner        ports.DiskSinkFactory
	flushCalls   atomic.Int64
	flushEntered chan struct{}
	releaseFlush chan struct{}
}

func (f *blockingFlushSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	inner, err := f.inner.OpenSink(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &blockingFlushSink{
		DiskSink:     inner,
		flushCalls:   &f.flushCalls,
		flushEntered: f.flushEntered,
		releaseFlush: f.releaseFlush,
	}, nil
}

func TestPauseDuringSlowCompletionFlush(t *testing.T) {
	t.Run("ShortCtxCancelsInFlightCompletionFlushPromptly", testPauseShortCtxCancelsCompletionFlush)
	t.Run("CompletedFlushDoesNotTriggerRedundantSecondFlush", testPauseAfterFlushCompletesSingleFlush)
}

func testPauseShortCtxCancelsCompletionFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/slow-flush-pause.bin"
		payload := tck.DeterministicPayload(3003, 32<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		sf := &blockingFlushSinkFactory{
			inner:        env.sinkFactory,
			flushEntered: make(chan struct{}),
			releaseFlush: make(chan struct{}),
		}
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = sf
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 303, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-sf.flushEntered

		pauseCtx, cancelPause := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancelPause()
		start := env.clk.Now()
		if err := sess.Pause(pauseCtx); err != nil {
			t.Fatalf("Pause(shortCtx): %v", err)
		}
		if elapsed := env.clk.Since(start); elapsed > time.Second {
			t.Fatalf("Pause(shortCtx) took %v, expected prompt cancellation around 100ms", elapsed)
		}
		if got := sf.flushCalls.Load(); got != 1 {
			t.Fatalf("FlushAndSync call count = %d, want 1", got)
		}
		assertNoLeakedHandles(t, env, "Pause-shortCtx-during-Flush")
		goleak.VerifyNone(t, before)
	})
}

func testPauseAfterFlushCompletesSingleFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/single-flush-pause.bin"
		payload := tck.DeterministicPayload(3004, 32<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		sf := &blockingFlushSinkFactory{
			inner:        env.sinkFactory,
			flushEntered: make(chan struct{}),
			releaseFlush: make(chan struct{}),
		}
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = sf
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 304, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-sf.flushEntered

		err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
			if goErr := n.Go(func(_ context.Context) error {
				return sess.Pause(context.Background())
			}); goErr != nil {
				return goErr
			}
			if sleepErr := env.clk.Sleep(context.Background(), 20*time.Millisecond); sleepErr != nil {
				return sleepErr
			}
			close(sf.releaseFlush)
			return nil
		})
		if err != nil {
			t.Fatalf("Pause while releasing FlushAndSync: %v", err)
		}
		if got := sf.flushCalls.Load(); got != 1 {
			t.Fatalf("FlushAndSync call count = %d, want 1 (no redundant second flush)", got)
		}
		if snap, _ := sess.Snapshot(); !snap.Segments.ContainsRange(0, int64(len(payload))) {
			t.Fatalf("expected full durable segments after FlushAndSync succeeded, got %+v", snap)
		}
		assertNoLeakedHandles(t, env, "Pause-single-Flush")
		goleak.VerifyNone(t, before)
	})
}
