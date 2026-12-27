package disk_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
)

func TestRegression_Blocker3_DeterministicFlushPoppedInversion(t *testing.T) {
	t.Run("TimerFlushThenOverlappingFullBlock", func(t *testing.T) {
		defer goleak.VerifyNone(t)
		runDeterministicFlushInversionCase(t, false)
	})
	t.Run("PressureFlushThenOverlappingPartialAndFlush", func(t *testing.T) {
		defer goleak.VerifyNone(t)
		runDeterministicFlushInversionCase(t, true)
	})
}

func runDeterministicFlushInversionCase(t *testing.T, viaPressure bool) {
	t.Helper()

	const (
		blockSize = 16 << 10
		gateOff   = 32 << 10
	)
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "repro-blocker3.part", sfs.LocalPathFlavor())

	gateEntered, releaseGate, orderMu, order, hfs := newOrderedGateFS(sfs, gateOff)
	budget := mustNewBudget(t, 8*blockSize)
	cfg := disk.FactoryConfig{FS: hfs, Budget: budget, BlockSize: blockSize}
	var clk *manualClock
	if !viaPressure {
		clk = newManualClock()
		cfg.Clock = clk
		cfg.FlushTimeout = 500 * time.Millisecond
	}
	sink := mustOpenSink(t, mustNewFactory(t, cfg), ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: gateOff + 8,
	})

	ctx := context.Background()
	if err := sink.Submit(ctx, gateOff, bytes.Repeat([]byte{'X'}, 8)); err != nil {
		t.Fatalf("Submit gate chunk: %v", err)
	}
	if err := sink.Submit(ctx, 0, bytes.Repeat([]byte{'A'}, 8)); err != nil {
		t.Fatalf("Submit older A: %v", err)
	}

	var releasePressure func()
	if viaPressure {
		releasePressure = triggerBudgetPressureWaiter(t, budget)
	} else {
		waitUntil(t, 2*time.Second, "flush timer armed", func() bool {
			return clk.ActiveTimers() == 1
		})
		clk.Advance(500 * time.Millisecond)
	}

	<-gateEntered
	if viaPressure {
		releasePressure()
		if err := sink.Submit(ctx, 0, bytes.Repeat([]byte{'B'}, 8)); err != nil {
			t.Fatalf("Submit newer partial B: %v", err)
		}
	} else {
		if err := sink.Submit(ctx, 0, bytes.Repeat([]byte{'B'}, blockSize)); err != nil {
			t.Fatalf("Submit newer full-block B: %v", err)
		}
	}

	close(releaseGate)
	mustFlushAndClose(t, sink)

	assertWriteOrderAndPrefix(t, orderMu, order, "AB", sfs, dir, dest, bytes.Repeat([]byte{'B'}, 8))
	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() = %d, want 0", budget.InFlight())
	}
}

func newOrderedGateFS(
	sfs ports.ScopedRootFS,
	gateOff int64,
) (gateEntered, releaseGate chan struct{}, orderMu *sync.Mutex, order *[]byte, hfs *hookedFS) {
	gateEntered = make(chan struct{})
	releaseGate = make(chan struct{})
	var gateOnce sync.Once
	orderMu = &sync.Mutex{}
	buf := make([]byte, 0, 4)
	order = &buf
	hfs = &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			if off == gateOff {
				gateOnce.Do(func() { close(gateEntered) })
				<-releaseGate
			}
			if off == 0 && len(p) > 0 {
				orderMu.Lock()
				*order = append(*order, p[0])
				orderMu.Unlock()
			}
			return base.WriteAt(p, off)
		},
	}
	return gateEntered, releaseGate, orderMu, order, hfs
}

func assertWriteOrderAndPrefix(
	t *testing.T,
	orderMu *sync.Mutex,
	order *[]byte,
	wantOrder string,
	sfs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	wantPrefix []byte,
) {
	t.Helper()
	orderMu.Lock()
	gotOrder := string(*order)
	orderMu.Unlock()
	if gotOrder != wantOrder {
		t.Fatalf("WriteAt(off=0) order = %q, want %q (write-after-write inversion detected)", gotOrder, wantOrder)
	}
	gotBytes := readFileInFS(t, sfs, dir, dest)
	if len(gotBytes) < len(wantPrefix) || !bytes.Equal(gotBytes[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("on-disk bytes [0:%d] = %q, want %q", len(wantPrefix), gotBytes[:min(len(gotBytes), len(wantPrefix))], wantPrefix)
	}
}

func triggerBudgetPressureWaiter(t *testing.T, budget *disk.GlobalBufferBudget) func() {
	t.Helper()
	rem := budget.Limit() - budget.InFlight()
	if rem > 0 {
		if err := budget.Acquire(context.Background(), rem); err != nil {
			t.Fatalf("Acquire remainder %d: %v", rem, err)
		}
	}
	waitCtx, cancelWait := context.WithCancel(context.Background())
	waitDone := make(chan struct{})
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	if err := n.Go(func(_ context.Context) error {
		defer close(waitDone)
		_ = budget.Acquire(waitCtx, 1)
		return nil
	}); err != nil {
		t.Fatalf("Nursery.Go pressure waiter: %v", err)
	}
	waitUntil(t, 2*time.Second, "pressure waiter registered", func() bool {
		return budget.HasWaiters()
	})
	return func() {
		cancelWait()
		<-waitDone
		_ = n.Close()
		if rem > 0 {
			budget.Release(rem)
		}
	}
}

func TestRegression_Blocker3_MultiOverwriteWithCanceledFlushAndSync(t *testing.T) {
	defer goleak.VerifyNone(t)

	const blockSize = 16 << 10
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "repro-overwrite-fifo.part", sfs.LocalPathFlavor())

	gateEntered, releaseGate, orderMu, order, hfs := newOrderedGateFS(sfs, blockSize)
	budget := mustNewBudget(t, 8*blockSize)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:         hfs,
		Budget:     budget,
		BlockSize:  blockSize,
		QueueDepth: 4,
	})
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: 2 * blockSize,
	})

	ctx := context.Background()
	if err := sink.Submit(ctx, blockSize, bytes.Repeat([]byte{'G'}, blockSize)); err != nil {
		t.Fatalf("Submit gate: %v", err)
	}
	<-gateEntered

	if err := sink.Submit(ctx, 0, bytes.Repeat([]byte{'A'}, 16)); err != nil {
		t.Fatalf("Submit A: %v", err)
	}
	if err := sink.Submit(ctx, 0, bytes.Repeat([]byte{'B'}, 16)); err != nil {
		t.Fatalf("Submit B: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	_ = sink.FlushAndSync(shortCtx)

	if err := sink.Submit(ctx, 0, bytes.Repeat([]byte{'C'}, 16)); err != nil {
		t.Fatalf("Submit C: %v", err)
	}

	close(releaseGate)
	mustFlushAndClose(t, sink)

	assertWriteOrderAndPrefix(t, orderMu, order, "ABC", sfs, dir, dest, bytes.Repeat([]byte{'C'}, 16))
	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() = %d, want 0", budget.InFlight())
	}
}

func TestRegression_Major4_ClockNilPressureFlushNoDeadlock(t *testing.T) {
	t.Run("SingleBlockCrossSinkRace", func(t *testing.T) {
		defer goleak.VerifyNone(t)
		runSingleBlockCrossSinkClockNilRace(t)
	})
	t.Run("ConcurrentClockNilTightBudgetStress", func(t *testing.T) {
		defer goleak.VerifyNone(t)
		runClockNilTightBudgetStress(t)
	})
}

func runSingleBlockCrossSinkClockNilRace(t *testing.T) {
	t.Helper()

	const (
		blockSize = 16 << 10
		rounds    = 200
		chunkSize = 512
	)
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	budget := mustNewBudget(t, blockSize)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:        sfs,
		Clock:     nil,
		Budget:    budget,
		BlockSize: blockSize,
	})
	sinkA := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "repro-major4-a.part", sfs.LocalPathFlavor()),
		TotalLength: rounds * chunkSize,
	})
	sinkB := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "repro-major4-b.part", sfs.LocalPathFlavor()),
		TotalLength: rounds * chunkSize,
	})

	chunk := bytes.Repeat([]byte{'M'}, chunkSize)
	runCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for round := range rounds {
		off := int64(round * chunkSize)
		if err := submitPairConcurrently(runCtx, sinkA, sinkB, off, chunk); err != nil {
			t.Fatalf("round %d Clock==nil 1-block cross-sink partial Submit deadlocked: %v", round, err)
		}
	}
	mustFlushAndClose(t, sinkA)
	mustFlushAndClose(t, sinkB)
	if budget.InFlight() != 0 || budget.HasWaiters() {
		t.Fatalf("post-test budget state: inFlight=%d waiters=%d", budget.InFlight(), budget.WaiterCount())
	}
}

func submitPairConcurrently(ctx context.Context, sinkA, sinkB ports.DiskSink, off int64, chunk []byte) error {
	return conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		startCh := make(chan struct{})
		if err := n.Go(func(c context.Context) error {
			<-startCh
			return sinkA.Submit(c, off, chunk)
		}); err != nil {
			return err
		}
		if err := n.Go(func(c context.Context) error {
			<-startCh
			return sinkB.Submit(c, off, chunk)
		}); err != nil {
			return err
		}
		close(startCh)
		return nil
	})
}

func runClockNilTightBudgetStress(t *testing.T) {
	t.Helper()

	const (
		blockSize   = 16 << 10
		budgetLimit = 2 * blockSize
		numSinks    = 3
		workersEach = 4
		writesEach  = 32
		chunkBytes  = 1024
	)
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	budget := mustNewBudget(t, budgetLimit)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:        sfs,
		Clock:     nil,
		Budget:    budget,
		BlockSize: blockSize,
	})

	sinks := make([]ports.DiskSink, numSinks)
	for i := range numSinks {
		sinks[i] = mustOpenSink(t, factory, ports.DiskSinkConfig{
			Dir:         dir,
			Dest:        mustDest(t, fmt.Sprintf("repro-major4-stress-%d.part", i), sfs.LocalPathFlavor()),
			TotalLength: workersEach * writesEach * chunkBytes,
		})
	}

	payload := bytes.Repeat([]byte{'Z'}, chunkBytes)
	runCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runStridedSubmitStress(runCtx, sinks, workersEach, writesEach, chunkBytes, payload); err != nil {
		t.Fatalf("Clock==nil tight-budget multi-sink stress deadlocked: %v", err)
	}
	for i, sk := range sinks {
		mustFlushAndClose(t, sk)
		got := readFileInFS(t, sfs, dir, mustDest(t, fmt.Sprintf("repro-major4-stress-%d.part", i), sfs.LocalPathFlavor()))
		if len(got) != workersEach*writesEach*chunkBytes {
			t.Fatalf("sink %d file length = %d, want %d", i, len(got), workersEach*writesEach*chunkBytes)
		}
	}
	if budget.PeakInFlight() > budget.Limit() {
		t.Fatalf("PeakInFlight() = %d > Limit() = %d", budget.PeakInFlight(), budget.Limit())
	}
	if budget.InFlight() != 0 || budget.HasWaiters() {
		t.Fatalf("post-stress budget state: inFlight=%d waiters=%d", budget.InFlight(), budget.WaiterCount())
	}
}

func runStridedSubmitStress(
	ctx context.Context,
	sinks []ports.DiskSink,
	workersEach, writesEach, chunkBytes int,
	payload []byte,
) error {
	return conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for _, sk := range sinks {
			for wIdx := range workersEach {
				base := int64(wIdx * writesEach * chunkBytes)
				if err := n.Go(func(workerCtx context.Context) error {
					for k := range writesEach {
						off := base + int64(((k*7)%writesEach)*chunkBytes)
						if subErr := sk.Submit(workerCtx, off, payload); subErr != nil {
							return subErr
						}
					}
					return nil
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func TestRegression_FlushTimeoutTimerReArmsUnderSteadyFullBlockTraffic(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		blockSize    = 16 << 10
		partialBytes = 4 << 10
		flushTimeout = 500 * time.Millisecond
		p1Off        = int64(0)
		p2Off        = int64(blockSize)
		p3Off        = int64(2 * blockSize)
		fullBaseOff  = int64(3 * blockSize)
	)
	sfs := osfs.NewScopedFS()
	clk := newManualClock()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "repro-timer-starvation.part", sfs.LocalPathFlavor())

	var fullWrites atomic.Int64
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			if off >= fullBaseOff {
				fullWrites.Add(1)
			}
			return base.WriteAt(p, off)
		},
	}

	budget := mustNewBudget(t, 16*blockSize)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:           hfs,
		Clock:        clk,
		Budget:       budget,
		BlockSize:    blockSize,
		FlushTimeout: flushTimeout,
		QueueDepth:   4,
	})

	var (
		ackMu  sync.Mutex
		ackSet interval.Set
	)
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: fullBaseOff + 8*blockSize,
		OnAckFlushed: func(off, length int64) {
			ackMu.Lock()
			defer ackMu.Unlock()
			if next, err := ackSet.Add(off, off+length); err == nil {
				ackSet = next
			}
		},
	})

	ctx := context.Background()
	p1 := bytes.Repeat([]byte{'1'}, partialBytes)
	p2 := bytes.Repeat([]byte{'2'}, partialBytes)
	p3 := bytes.Repeat([]byte{'3'}, partialBytes)
	fullBlk := bytes.Repeat([]byte{'F'}, blockSize)

	if err := sink.Submit(ctx, p1Off, p1); err != nil {
		t.Fatalf("Submit P1: %v", err)
	}
	waitUntil(t, 2*time.Second, "flush timer armed for P1", func() bool {
		return clk.ActiveTimers() == 1
	})
	clk.Advance(200 * time.Millisecond)
	if err := sink.Submit(ctx, p2Off, p2); err != nil {
		t.Fatalf("Submit P2: %v", err)
	}
	clk.Advance(200 * time.Millisecond)
	if err := sink.Submit(ctx, p3Off, p3); err != nil {
		t.Fatalf("Submit P3: %v", err)
	}

	trafficCtx, stopTraffic := context.WithCancel(ctx)
	trafficNursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	if err := trafficNursery.Go(func(_ context.Context) error {
		for i := int64(0); trafficCtx.Err() == nil; i++ {
			off := fullBaseOff + (i%8)*blockSize
			if subErr := sink.Submit(trafficCtx, off, fullBlk); subErr != nil {
				return nil
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Nursery.Go traffic: %v", err)
	}
	waitUntil(t, 2*time.Second, "steady full-block writes active", func() bool {
		return fullWrites.Load() >= 4
	})

	clk.Advance(100 * time.Millisecond)
	waitUntil(t, 2*time.Second, "P1 flushed under steady full-block traffic", func() bool {
		return hasAckRange(&ackMu, &ackSet, p1Off, p1Off+partialBytes)
	})

	clk.Advance(200 * time.Millisecond)
	waitUntil(t, 2*time.Second, "P2 flushed under steady full-block traffic", func() bool {
		return hasAckRange(&ackMu, &ackSet, p2Off, p2Off+partialBytes)
	})

	clk.Advance(200 * time.Millisecond)
	waitUntil(t, 2*time.Second, "P3 flushed under steady full-block traffic", func() bool {
		return hasAckRange(&ackMu, &ackSet, p3Off, p3Off+partialBytes)
	})

	stopTraffic()
	if err := trafficNursery.Wait(); err != nil {
		t.Fatalf("trafficNursery.Wait: %v", err)
	}
	mustFlushAndClose(t, sink)

	if clk.ActiveTimers() != 0 {
		t.Fatalf("ActiveTimers after Close = %d, want 0", clk.ActiveTimers())
	}
	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() = %d, want 0", budget.InFlight())
	}
	got := readFileInFS(t, sfs, dir, dest)
	if !bytes.Equal(got[p1Off:p1Off+partialBytes], p1) ||
		!bytes.Equal(got[p2Off:p2Off+partialBytes], p2) ||
		!bytes.Equal(got[p3Off:p3Off+partialBytes], p3) {
		t.Fatal("on-disk partial blocks mismatch expected payloads")
	}
}

func TestRegression_SyncCallOrderAndNonStickyError(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	var (
		ackCount    atomic.Int64
		writeDone   atomic.Int64
		syncOrderOK atomic.Bool
		nextSyncErr atomic.Pointer[error]
		failWrite   atomic.Bool
	)
	syncOrderOK.Store(true)
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			if failWrite.Load() {
				return 0, ports.ErrInsufficientSpace
			}
			n, err := base.WriteAt(p, off)
			if err == nil {
				writeDone.Add(1)
			}
			return n, err
		},
		onSync: func(base ports.RandomAccessFile) error {
			if writeDone.Load() != ackCount.Load() {
				syncOrderOK.Store(false)
			}
			if ep := nextSyncErr.Load(); ep != nil && *ep != nil {
				return *ep
			}
			return base.Sync()
		},
	}

	budget := mustNewBudget(t, 64<<10)
	factory := mustNewFactory(t, disk.FactoryConfig{FS: hfs, Budget: budget, BlockSize: 16 << 10})
	ctx := context.Background()
	sink, err := factory.OpenBufferedSink(ctx, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "sync-order.part", sfs.LocalPathFlavor()),
		TotalLength: 64 << 10,
		OnAckFlushed: func(_, _ int64) {
			ackCount.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("OpenBufferedSink: %v", err)
	}

	if err := sink.Submit(ctx, 0, bytes.Repeat([]byte{'A'}, 4096)); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	if err := sink.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := hfs.syncCalls.Load(); got != 0 {
		t.Fatalf("syncCalls after Flush = %d, want 0", got)
	}

	if err := sink.Submit(ctx, 4096, bytes.Repeat([]byte{'B'}, 4096)); err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	if err := sink.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if got := hfs.syncCalls.Load(); got != 1 {
		t.Fatalf("syncCalls after FlushAndSync = %d, want 1", got)
	}
	if !syncOrderOK.Load() || writeDone.Load() != 2 || ackCount.Load() != 2 {
		t.Fatalf("unexpected sync ordering: ok=%v writes=%d acks=%d", syncOrderOK.Load(), writeDone.Load(), ackCount.Load())
	}

	assertSyncErrorsAndRecovery(t, ctx, sink, hfs, &nextSyncErr)
	assertSyncSkippedAfterWriteErr(t, ctx, sink, hfs, budget, &failWrite)
	assertSyncMapsConcurrentCloseToErrSinkClosed(t, ctx, sfs, dir)
}

func assertSyncErrorsAndRecovery(
	t *testing.T,
	ctx context.Context,
	sink *disk.BufferedFileSink,
	hfs *hookedFS,
	nextSyncErr *atomic.Pointer[error],
) {
	t.Helper()
	ioErr := errors.New("simulated fsync EIO")
	nextSyncErr.Store(&ioErr)
	if err := sink.Sync(ctx); !errors.Is(err, ioErr) {
		t.Fatalf("Sync with injected EIO = %v, want %v", err, ioErr)
	}
	if err := sink.Submit(ctx, 8192, bytes.Repeat([]byte{'C'}, 4096)); err != nil {
		t.Fatalf("Submit after Sync EIO must not fail with sticky error: %v", err)
	}
	if err := sink.FlushAndSync(ctx); !errors.Is(err, ioErr) {
		t.Fatalf("FlushAndSync with injected EIO = %v, want %v", err, ioErr)
	}

	closedErr := fs.ErrClosed
	nextSyncErr.Store(&closedErr)
	if err := sink.Sync(ctx); !errors.Is(err, ports.ErrSinkClosed) {
		t.Fatalf("Sync(fs.ErrClosed) = %v, want ErrSinkClosed", err)
	}
	if err := sink.FlushAndSync(ctx); !errors.Is(err, ports.ErrSinkClosed) {
		t.Fatalf("FlushAndSync(fs.ErrClosed) = %v, want ErrSinkClosed", err)
	}

	nextSyncErr.Store(nil)
	before := hfs.syncCalls.Load()
	if err := sink.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync recovery after transient sync errors: %v", err)
	}
	if got := hfs.syncCalls.Load(); got != before+1 {
		t.Fatalf("syncCalls after recovery = %d, want %d", got, before+1)
	}
}

func assertSyncSkippedAfterWriteErr(
	t *testing.T,
	ctx context.Context,
	sink *disk.BufferedFileSink,
	hfs *hookedFS,
	budget *disk.GlobalBufferBudget,
	failWrite *atomic.Bool,
) {
	t.Helper()
	before := hfs.syncCalls.Load()
	failWrite.Store(true)
	if err := sink.Submit(ctx, 16<<10, bytes.Repeat([]byte{'D'}, 16<<10)); err != nil {
		t.Fatalf("Submit before WriteAt error: %v", err)
	}
	if err := sink.FlushAndSync(ctx); !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("FlushAndSync on WriteAt error = %v, want ErrInsufficientSpace", err)
	}
	if got := hfs.syncCalls.Load(); got != before {
		t.Fatalf("file.Sync called after WriteAt error: got %d, want %d", got, before)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() after Close = %d, want 0", budget.InFlight())
	}
}

func assertSyncMapsConcurrentCloseToErrSinkClosed(
	t *testing.T,
	ctx context.Context,
	sfs ports.ScopedRootFS,
	dir pathalg.LocalDir,
) {
	t.Helper()
	syncEntered := make(chan struct{})
	releaseSync := make(chan struct{})
	var enteredOnce sync.Once
	rawErr := errors.New("sync interrupted by close")
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onSync: func(_ ports.RandomAccessFile) error {
			enteredOnce.Do(func() { close(syncEntered) })
			<-releaseSync
			return rawErr
		},
	}
	factory := mustNewFactory(t, disk.FactoryConfig{FS: hfs, BlockSize: 16 << 10})
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "sync-close-race.part", sfs.LocalPathFlavor()),
		TotalLength: 4096,
	})
	syncErrCh := make(chan error, 1)
	closeErrCh := make(chan error, 1)
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(c context.Context) error {
			syncErrCh <- sink.Sync(c)
			return nil
		}); goErr != nil {
			return goErr
		}
		<-syncEntered
		if goErr := n.Go(func(_ context.Context) error {
			closeErrCh <- sink.Close()
			return nil
		}); goErr != nil {
			return goErr
		}
		if waitErr := waitForSinkClosed(t, sink); waitErr != nil {
			return waitErr
		}
		close(releaseSync)
		awaitErrIs(t, syncErrCh, ports.ErrSinkClosed, "in-flight Sync during Close")
		awaitErrIs(t, closeErrCh, nil, "Close after in-flight Sync")
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	if factory.Budget().InFlight() != 0 {
		t.Fatalf("budget.InFlight() = %d, want 0", factory.Budget().InFlight())
	}
}

func waitForSinkClosed(t *testing.T, sink ports.DiskSink) error {
	t.Helper()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := sink.Sync(canceledCtx)
		if errors.Is(err, ports.ErrSinkClosed) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for Close to mark sink closed: %w", err)
		}
		waitShort(time.Millisecond)
	}
}

func TestRegression_Budget2MultiBlockCloseAndWriteErrCancel(t *testing.T) {
	t.Run("CloseDiscardsPendingAndReadyBlocks", runCloseDiscardsPendingAndReadyBlocks)
	t.Run("WriteErrConcurrentWithWaiterCancel", runWriteErrConcurrentWithWaiterCancel)
	t.Run("TwoSinksConcurrentWriteErrors", runTwoSinksConcurrentWriteErrors)
}

func newTestDiskSink(t *testing.T, factory *disk.SinkFactory, sfs *osfs.ScopedFS, dir pathalg.LocalDir, name string, totalLen int64) *disk.BufferedFileSink {
	t.Helper()
	sink, err := factory.OpenBufferedSink(context.Background(), ports.DiskSinkConfig{
		Dir: dir, Dest: mustDest(t, name, sfs.LocalPathFlavor()), TotalLength: totalLen,
	})
	if err != nil {
		t.Fatalf("OpenBufferedSink %s: %v", name, err)
	}
	return sink
}

func mustSubmitBlock(t *testing.T, sink *disk.BufferedFileSink, offset int64, fill byte, size int, label string) {
	t.Helper()
	if err := sink.Submit(context.Background(), offset, bytes.Repeat([]byte{fill}, size)); err != nil {
		t.Fatalf("Submit %s: %v", label, err)
	}
}

func mustCloseSinksAndCheckIdle(t *testing.T, factory *disk.SinkFactory, budget *disk.GlobalBufferBudget, sinks ...*disk.BufferedFileSink) {
	t.Helper()
	for i, s := range sinks {
		if err := s.Close(); err != nil {
			t.Fatalf("sink[%d].Close: %v", i, err)
		}
	}
	if got := budget.InFlight(); got != 0 {
		t.Fatalf("budget.InFlight() after Close = %d, want 0", got)
	}
	if got := factory.ActiveSinkCount(); got != 0 {
		t.Fatalf("factory.ActiveSinkCount() = %d, want 0", got)
	}
}

func waitForSyncErr(t *testing.T, sink *disk.BufferedFileSink, want error, label string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		lastErr := sink.Sync(context.Background())
		if errors.Is(lastErr, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s Sync error %v (last=%v)", label, want, lastErr)
		}
		waitShort(time.Millisecond)
	}
}

func runCloseDiscardsPendingAndReadyBlocks(t *testing.T) {
	defer goleak.VerifyNone(t)
	const blk = 16 << 10
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unlockWrite := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer unlockWrite()
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			enteredOnce.Do(func() {
				close(writeEntered)
				<-releaseWrite
			})
			return base.WriteAt(p, off)
		},
	}
	budget := mustNewBudget(t, 3*blk)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS: hfs, Budget: budget, BlockSize: blk, QueueDepth: 3, FlushTimeout: time.Hour,
	})
	sink := newTestDiskSink(t, factory, sfs, dir, "multi-close.part", 4*blk)
	mustSubmitBlock(t, sink, 0, 'A', blk, "active full block")
	<-writeEntered
	mustSubmitBlock(t, sink, blk, 'B', blk, "ready full block")
	mustSubmitBlock(t, sink, 2*blk, 'C', 1024, "pending partial block")
	if got := budget.InFlight(); got != 3*blk {
		t.Fatalf("budget.InFlight() before Close = %d, want %d", got, 3*blk)
	}
	closeDone := make(chan error, 1)
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		defer unlockWrite()
		if goErr := n.Go(func(context.Context) error {
			closeDone <- sink.Close()
			return nil
		}); goErr != nil {
			return goErr
		}
		if wErr := waitForSinkClosed(t, sink); wErr != nil {
			return wErr
		}
		unlockWrite()
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	if cErr := <-closeDone; cErr != nil {
		t.Fatalf("Close: %v", cErr)
	}
	mustCloseSinksAndCheckIdle(t, factory, budget)
	if got := hfs.writeCalls.Load(); got != 1 {
		t.Fatalf("hfs.writeCalls = %d, want 1 (ready block must be discarded on Close)", got)
	}
}

func runWriteErrConcurrentWithWaiterCancel(t *testing.T) {
	defer goleak.VerifyNone(t)
	const blk = 16 << 10
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unlockWrite := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer unlockWrite()
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			isFirst := false
			enteredOnce.Do(func() {
				isFirst = true
				close(writeEntered)
				<-releaseWrite
			})
			if isFirst {
				return 0, ports.ErrInsufficientSpace
			}
			return base.WriteAt(p, off)
		},
	}
	budget := mustNewBudget(t, 2*blk)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS: hfs, Budget: budget, BlockSize: blk, QueueDepth: 2, FlushTimeout: time.Hour,
	})
	s1 := newTestDiskSink(t, factory, sfs, dir, "werr-1.part", 4*blk)
	s2 := newTestDiskSink(t, factory, sfs, dir, "werr-2.part", 4*blk)
	mustSubmitBlock(t, s1, 0, 'A', blk, "s1 active block")
	<-writeEntered
	mustSubmitBlock(t, s1, blk, 'B', blk, "s1 ready block")

	wErr := raceWaiterCancelAgainstWriteRelease(t, budget, s2, unlockWrite)
	if wErr != nil && !errors.Is(wErr, context.Canceled) {
		t.Fatalf("s2.Submit = %v, want nil or context.Canceled", wErr)
	}
	expectedInFlight := int64(0)
	if wErr == nil {
		expectedInFlight = blk
	}
	waitUntil(t, 2*time.Second, "s1 pre-close budget release", func() bool {
		return budget.InFlight() == expectedInFlight && !budget.HasWaiters()
	})
	waitForSyncErr(t, s1, ports.ErrInsufficientSpace, "s1")
	if got := hfs.writeCalls.Load(); got != 1 {
		t.Fatalf("hfs.writeCalls before Close = %d, want 1", got)
	}
	if err := s2.Sync(context.Background()); err != nil {
		t.Fatalf("s2.Sync before Close = %v, want nil", err)
	}
	mustCloseSinksAndCheckIdle(t, factory, budget, s1, s2)
}

func raceWaiterCancelAgainstWriteRelease(t *testing.T, budget *disk.GlobalBufferBudget, s2 *disk.BufferedFileSink, unlockWrite func()) error {
	t.Helper()
	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	waitErrCh := make(chan error, 1)
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		defer unlockWrite()
		defer cancelWait()
		if goErr := n.Go(func(context.Context) error {
			waitErrCh <- s2.Submit(waitCtx, 0, bytes.Repeat([]byte{'C'}, 1024))
			return nil
		}); goErr != nil {
			return goErr
		}
		waitUntil(t, 2*time.Second, "s2 waiter to block on budget", budget.HasWaiters)
		unlockWrite()
		cancelWait()
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	return <-waitErrCh
}

func runTwoSinksConcurrentWriteErrors(t *testing.T) {
	defer goleak.VerifyNone(t)
	const blk = 16 << 10
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	bothEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var entered atomic.Int64
	var releaseOnce sync.Once
	unlockWrite := func() { releaseOnce.Do(func() { close(releaseWrite) }) }
	defer unlockWrite()
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(ports.RandomAccessFile, []byte, int64) (int, error) {
			if entered.Add(1) == 2 {
				close(bothEntered)
			}
			<-releaseWrite
			return 0, ports.ErrInsufficientSpace
		},
	}
	budget := mustNewBudget(t, 2*blk)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS: hfs, Budget: budget, BlockSize: blk, QueueDepth: 2, FlushTimeout: time.Hour,
	})
	s1 := newTestDiskSink(t, factory, sfs, dir, "dual-err-1.part", 2*blk)
	s2 := newTestDiskSink(t, factory, sfs, dir, "dual-err-2.part", 2*blk)
	mustSubmitBlock(t, s1, 0, 'A', blk, "s1 block")
	mustSubmitBlock(t, s2, 0, 'B', blk, "s2 block")
	select {
	case <-bothEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for both sinks to enter WriteAt")
	}
	if got := budget.InFlight(); got != 2*blk {
		t.Fatalf("budget.InFlight() during concurrent WriteAt = %d, want %d", got, 2*blk)
	}
	unlockWrite()
	waitUntil(t, 2*time.Second, "both sinks pre-close budget release", func() bool {
		return budget.InFlight() == 0
	})
	waitForSyncErr(t, s1, ports.ErrInsufficientSpace, "s1")
	waitForSyncErr(t, s2, ports.ErrInsufficientSpace, "s2")
	if got := hfs.writeCalls.Load(); got != 2 {
		t.Fatalf("hfs.writeCalls = %d, want 2", got)
	}
	mustCloseSinksAndCheckIdle(t, factory, budget, s1, s2)
}

func TestRegression_BG_DISK_03_HeterogeneousWaitersAndMaxPendingEviction(t *testing.T) {
	t.Run("HeterogeneousBlockSizesSharedBudget", runHeterogeneousBlockSizesSharedBudget)
	t.Run("SingleReleaseWakesMultipleFIFOWaiters", runSingleReleaseWakesMultipleFIFOWaiters)
	t.Run("MaxPendingEvictionClockNil", runMaxPendingEvictionClockNil)
}

func newFirstWriteGateFS(sfs ports.ScopedRootFS) (entered, release chan struct{}, unlock func(), hfs *hookedFS) {
	entered = make(chan struct{})
	release = make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unlock = func() { releaseOnce.Do(func() { close(release) }) }
	hfs = &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			enteredOnce.Do(func() {
				close(entered)
				<-release
			})
			return base.WriteAt(p, off)
		},
	}
	return entered, release, unlock, hfs
}

func spawnSinkSubmit(
	t *testing.T,
	n *conc.Nursery,
	ctx context.Context,
	sink *disk.BufferedFileSink,
	off int64,
	payload []byte,
	budget *disk.GlobalBufferBudget,
	wantWaiters int64,
) <-chan error {
	t.Helper()
	errCh := make(chan error, 1)
	if err := n.Go(func(context.Context) error {
		errCh <- sink.Submit(ctx, off, payload)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(Submit off=%d): %v", off, err)
	}
	waitUntil(t, 2*time.Second, fmt.Sprintf("budget waiter count >= %d", wantWaiters), func() bool {
		return budget.WaiterCount() >= wantWaiters
	})
	return errCh
}

func runHeterogeneousBlockSizesSharedBudget(t *testing.T) {
	defer goleak.VerifyNone(t)
	const (
		largeBlk = 16 << 10
		smallBlk = 4 << 10
		limit    = largeBlk + smallBlk
	)
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	smallEntered, _, unlockSmall, smallFS := newFirstWriteGateFS(sfs)
	largeEntered, _, unlockLarge, largeFS := newFirstWriteGateFS(sfs)
	defer unlockSmall()
	defer unlockLarge()

	budget := mustNewBudget(t, limit)
	largeFactory := mustNewFactory(t, disk.FactoryConfig{FS: largeFS, Clock: nil, Budget: budget, BlockSize: largeBlk})
	smallFactory := mustNewFactory(t, disk.FactoryConfig{FS: smallFS, Clock: nil, Budget: budget, BlockSize: smallBlk})
	sinkLarge := newTestDiskSink(t, largeFactory, sfs, dir, "het-large.part", 2*largeBlk)
	sinkSmall := newTestDiskSink(t, smallFactory, sfs, dir, "het-small.part", 3*smallBlk)

	mustSubmitBlock(t, sinkSmall, 0, 'S', smallBlk, "small gate block")
	<-smallEntered
	mustSubmitBlock(t, sinkLarge, 0, 'L', 2<<10, "large parked partial")
	assertBudgetCounts(t, budget, limit, limit)
	if got := largeFS.writeCalls.Load(); got != 0 {
		t.Fatalf("largeFS.writeCalls before pressure = %d, want 0", got)
	}

	err := conc.RunWait(context.Background(), func(runCtx context.Context, n *conc.Nursery) error {
		defer unlockSmall()
		defer unlockLarge()
		w1 := spawnSinkSubmit(t, n, runCtx, sinkSmall, smallBlk, bytes.Repeat([]byte{'1'}, smallBlk), budget, 1)
		<-largeEntered
		w2 := spawnSinkSubmit(t, n, runCtx, sinkLarge, largeBlk, bytes.Repeat([]byte{'2'}, largeBlk), budget, 2)
		w3 := spawnSinkSubmit(t, n, runCtx, sinkSmall, 2*smallBlk, bytes.Repeat([]byte{'3'}, smallBlk), budget, 3)

		unlockSmall()
		awaitErrIs(t, w1, nil, "W1 (4K) after small gate release")
		waitUntil(t, 2*time.Second, "W1 write completed leaving 16K in-flight", func() bool {
			return budget.InFlight() == largeBlk && smallFS.writeCalls.Load() == 2
		})
		waitShort(10 * time.Millisecond)
		assertNotReady(t, w2, "W2 (16K) blocked while large gate held")
		assertNotReady(t, w3, "W3 (4K) must not bypass FIFO head W2 (16K)")
		if got := budget.WaiterCount(); got != 2 {
			t.Fatalf("WaiterCount while W2/W3 blocked = %d, want 2", got)
		}
		if got := smallFS.writeCalls.Load(); got != 2 {
			t.Fatalf("smallFS.writeCalls before large gate release = %d, want 2", got)
		}

		unlockLarge()
		awaitErrIs(t, w2, nil, "W2 (16K) after large gate release")
		awaitErrIs(t, w3, nil, "W3 (4K) after large gate release")
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	mustFlushAndClose(t, sinkLarge)
	mustFlushAndClose(t, sinkSmall)
	assertBudgetCounts(t, budget, 0, limit)
	if budget.WaiterCount() != 0 || largeFactory.ActiveSinkCount() != 0 || smallFactory.ActiveSinkCount() != 0 {
		t.Fatalf("post-close state: waiters=%d largeActive=%d smallActive=%d",
			budget.WaiterCount(), largeFactory.ActiveSinkCount(), smallFactory.ActiveSinkCount())
	}
	assertHeterogeneousFiles(t, sfs, dir, smallBlk, largeBlk)
}

func assertHeterogeneousFiles(t *testing.T, sfs ports.ScopedRootFS, dir pathalg.LocalDir, smallBlk, largeBlk int) {
	t.Helper()
	gotSmall := readFileInFS(t, sfs, dir, mustDest(t, "het-small.part", sfs.LocalPathFlavor()))
	wantSmall := append(bytes.Repeat([]byte{'S'}, smallBlk), bytes.Repeat([]byte{'1'}, smallBlk)...)
	wantSmall = append(wantSmall, bytes.Repeat([]byte{'3'}, smallBlk)...)
	if !bytes.Equal(gotSmall, wantSmall) {
		t.Fatalf("het-small.part mismatch: len=%d want=%d", len(gotSmall), len(wantSmall))
	}
	gotLarge := readFileInFS(t, sfs, dir, mustDest(t, "het-large.part", sfs.LocalPathFlavor()))
	wantLarge := make([]byte, 2*largeBlk)
	copy(wantLarge[:2<<10], bytes.Repeat([]byte{'L'}, 2<<10))
	copy(wantLarge[largeBlk:], bytes.Repeat([]byte{'2'}, largeBlk))
	if !bytes.Equal(gotLarge, wantLarge) {
		t.Fatalf("het-large.part mismatch: len=%d want=%d", len(gotLarge), len(wantLarge))
	}
}

func runSingleReleaseWakesMultipleFIFOWaiters(t *testing.T) {
	defer goleak.VerifyNone(t)
	const (
		k4  int64 = 4 << 10
		k8  int64 = 8 << 10
		k16 int64 = 16 << 10
	)
	ctx := context.Background()
	b := mustNewBudget(t, k16)
	if err := b.Acquire(ctx, k16); err != nil {
		t.Fatalf("Acquire(16K): %v", err)
	}

	err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		w1 := spawnBudgetWaiter(t, n, runCtx, b, k4, 1)
		w2 := spawnBudgetWaiter(t, n, runCtx, b, k4, 2)
		w3 := spawnBudgetWaiter(t, n, runCtx, b, k4, 3)
		w4 := spawnBudgetWaiter(t, n, runCtx, b, k8, 4)
		w5 := spawnBudgetWaiter(t, n, runCtx, b, k4, 5)

		b.Release(k16)
		assertBudgetCounts(t, b, 3*k4, k16)
		if got := b.WaiterCount(); got != 2 {
			t.Fatalf("WaiterCount after single 16K Release = %d, want 2", got)
		}
		awaitErrIs(t, w1, nil, "w1 (4K) woken by single 16K release")
		awaitErrIs(t, w2, nil, "w2 (4K) woken by single 16K release")
		awaitErrIs(t, w3, nil, "w3 (4K) woken by single 16K release")
		waitShort(10 * time.Millisecond)
		assertNotReady(t, w4, "w4 (8K) blocked with 4K free")
		assertNotReady(t, w5, "w5 (4K) must not bypass w4 (8K)")

		b.Release(k4)
		assertBudgetCounts(t, b, k16, k16)
		if got := b.WaiterCount(); got != 1 {
			t.Fatalf("WaiterCount after freeing 4K for w4 = %d, want 1", got)
		}
		awaitErrIs(t, w4, nil, "w4 (8K) woken once 8K free")
		assertNotReady(t, w5, "w5 (4K) blocked behind granted w4")

		b.Release(k4)
		assertBudgetCounts(t, b, k16, k16)
		if got := b.WaiterCount(); got != 0 {
			t.Fatalf("WaiterCount after freeing 4K for w5 = %d, want 0", got)
		}
		awaitErrIs(t, w5, nil, "w5 (4K) woken once 4K free")
		b.Release(k4 + k8 + k4)
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	assertBudgetCounts(t, b, 0, k16)
	if b.WaiterCount() != 0 {
		t.Fatalf("WaiterCount after test = %d, want 0", b.WaiterCount())
	}
}

type recordedWrite struct {
	off  int64
	data []byte
}

func runMaxPendingEvictionClockNil(t *testing.T) {
	defer goleak.VerifyNone(t)
	const (
		blk        = 16 << 10
		partialLen = 512
	)
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "max-pending-evict.part", sfs.LocalPathFlavor())

	var (
		logMu    sync.Mutex
		writeLog []recordedWrite
	)
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			cp := append([]byte(nil), p...)
			logMu.Lock()
			writeLog = append(writeLog, recordedWrite{off: off, data: cp})
			logMu.Unlock()
			return base.WriteAt(p, off)
		},
	}

	budget := mustNewBudget(t, 4*blk)
	factory := mustNewFactory(t, disk.FactoryConfig{FS: hfs, Clock: nil, Budget: budget, BlockSize: blk})
	sink := newTestDiskSink(t, factory, sfs, dir, "max-pending-evict.part", 6*blk)

	mustSubmitBlock(t, sink, 0, 'A', partialLen, "P0")
	mustSubmitBlock(t, sink, 2*blk, 'B', partialLen, "P1")
	waitShort(10 * time.Millisecond)
	assertBudgetCounts(t, budget, 2*blk, 2*blk)
	if got := hfs.writeCalls.Load(); got != 0 {
		t.Fatalf("writeCalls with 2 parked partials = %d, want 0", got)
	}

	mustSubmitBlock(t, sink, 4*blk, 'C', partialLen, "P2")
	waitUntil(t, 2*time.Second, "P0 evicted to WriteAt", func() bool {
		return hfs.writeCalls.Load() == 1 && budget.InFlight() == 2*blk
	})
	assertRecordedWrite(t, &logMu, &writeLog, 0, 0, 'A', partialLen)

	mustSubmitBlock(t, sink, 0, 'X', partialLen, "overwrite P0")
	waitUntil(t, 2*time.Second, "P1 evicted to WriteAt", func() bool {
		return hfs.writeCalls.Load() == 2 && budget.InFlight() == 2*blk
	})
	assertRecordedWrite(t, &logMu, &writeLog, 1, 2*blk, 'B', partialLen)

	mustFlushAndClose(t, sink)
	assertRecordedWrite(t, &logMu, &writeLog, 2, 4*blk, 'C', partialLen)
	assertRecordedWrite(t, &logMu, &writeLog, 3, 0, 'X', partialLen)

	got := readFileInFS(t, sfs, dir, dest)
	want := make([]byte, 4*blk+partialLen)
	copy(want[0:partialLen], bytes.Repeat([]byte{'X'}, partialLen))
	copy(want[2*blk:2*blk+partialLen], bytes.Repeat([]byte{'B'}, partialLen))
	copy(want[4*blk:4*blk+partialLen], bytes.Repeat([]byte{'C'}, partialLen))
	if !bytes.Equal(got, want) {
		t.Fatalf("on-disk bytes mismatch: len=%d want=%d", len(got), len(want))
	}
	if budget.InFlight() != 0 || factory.ActiveSinkCount() != 0 {
		t.Fatalf("post-close state: inFlight=%d active=%d", budget.InFlight(), factory.ActiveSinkCount())
	}
}

func assertRecordedWrite(t *testing.T, mu *sync.Mutex, log *[]recordedWrite, idx int, wantOff int64, wantFill byte, wantLen int) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if idx >= len(*log) {
		t.Fatalf("writeLog[%d] missing (len=%d)", idx, len(*log))
	}
	entry := (*log)[idx]
	want := bytes.Repeat([]byte{wantFill}, wantLen)
	if entry.off != wantOff || !bytes.Equal(entry.data, want) {
		t.Fatalf("writeLog[%d] = (off=%d len=%d), want (off=%d len=%d fill=%q)",
			idx, entry.off, len(entry.data), wantOff, wantLen, wantFill)
	}
}
