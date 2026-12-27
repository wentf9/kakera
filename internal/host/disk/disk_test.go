package disk_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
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
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/disk"
)

func TestGlobalBufferBudget_FailClosedAndFIFO(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertZeroBudgetFailClosed(t)
	b := mustNewBudget(t, 1000)
	if err := b.Acquire(context.Background(), 1001); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Acquire(>limit) = %v, want ErrInvalidArgument", err)
	}
	if err := b.Acquire(context.Background(), -5); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Acquire(<0) = %v, want ErrInvalidArgument", err)
	}
	if err := b.Acquire(context.Background(), 600); err != nil {
		t.Fatalf("Acquire(600): %v", err)
	}
	assertBudgetCounts(t, b, 600, 600)

	assertHeadCancelUnblocksQueuedWaiter(t, b)
	assertBudgetCounts(t, b, 800, 800)

	b.Release(800)
	assertBudgetCounts(t, b, 0, 800)
	if b.HasWaiters() || b.WaiterCount() != 0 {
		t.Fatalf("expected zero waiters after release, got has=%v count=%d", b.HasWaiters(), b.WaiterCount())
	}
	b.ResetPeak()
	assertBudgetCounts(t, b, 0, 0)
}

func TestGlobalBufferBudget_ReleaseUnderflowClampsToZero(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := context.Background()
	b := mustNewBudget(t, 1000)

	b.Release(0)
	b.Release(-100)
	assertBudgetCounts(t, b, 0, 0)

	if err := b.Acquire(ctx, 400); err != nil {
		t.Fatalf("Acquire(400): %v", err)
	}
	b.Release(0)
	b.Release(-50)
	assertBudgetCounts(t, b, 400, 400)

	b.Release(9999)
	assertBudgetCounts(t, b, 0, 400)
	if b.HasWaiters() {
		t.Fatal("expected zero waiters after over-release")
	}

	if err := b.Acquire(ctx, 1000); err != nil {
		t.Fatalf("Acquire(1000): %v", err)
	}
	assertBudgetCounts(t, b, 1000, 1000)

	waiterErrCh := make(chan error, 1)
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(c context.Context) error {
			waiterErrCh <- b.Acquire(c, 700)
			return nil
		}); goErr != nil {
			return goErr
		}
		waitUntil(t, 2*time.Second, "budget waiter queued", b.HasWaiters)
		b.Release(5000)
		awaitErrIs(t, waiterErrCh, nil, "waiter granted after over-release")
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	assertBudgetCounts(t, b, 700, 1000)
	if b.HasWaiters() {
		t.Fatal("expected zero waiters after grant")
	}
	if err := b.Acquire(ctx, 300); err != nil {
		t.Fatalf("Acquire(300) to fill limit: %v", err)
	}
	assertBudgetCounts(t, b, 1000, 1000)
	b.Release(1000)
	assertBudgetCounts(t, b, 0, 1000)
}

func assertZeroBudgetFailClosed(t *testing.T) {
	t.Helper()
	var zero disk.GlobalBufferBudget
	if zero.IsValid() || zero.Limit() != 0 || zero.InFlight() != 0 || zero.PeakInFlight() != 0 {
		t.Fatal("zero GlobalBufferBudget must be fail-closed")
	}
	if err := zero.Acquire(context.Background(), 1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero.Acquire = %v, want ErrInvalidArgument", err)
	}
	zero.Release(10)
	if _, err := disk.NewGlobalBufferBudget(-1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("NewGlobalBufferBudget(-1) = %v, want ErrInvalidArgument", err)
	}
	def := mustNewBudget(t, 0)
	if def.Limit() != disk.DefaultGlobalBufferBudgetBytes {
		t.Fatalf("default Limit() = %d, want %d", def.Limit(), disk.DefaultGlobalBufferBudgetBytes)
	}
}

func assertHeadCancelUnblocksQueuedWaiter(t *testing.T, b *disk.GlobalBufferBudget) {
	t.Helper()
	headCtx, cancelHead := context.WithCancel(context.Background())
	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelHead()
	defer cancelSecond()
	headStarted := make(chan struct{})
	headErrCh := make(chan error, 1)
	secondDone := make(chan error, 1)

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		defer cancelHead()
		defer cancelSecond()
		if goErr := n.Go(func(_ context.Context) error {
			close(headStarted)
			headErrCh <- b.Acquire(headCtx, 500)
			return nil
		}); goErr != nil {
			return goErr
		}
		<-headStarted
		waitUntil(t, 2*time.Second, "head waiter to enqueue", b.HasWaiters)

		if goErr := n.Go(func(_ context.Context) error {
			secondDone <- b.Acquire(secondCtx, 200)
			return nil
		}); goErr != nil {
			return goErr
		}
		deadline := time.Now().Add(2 * time.Second)
		for b.WaiterCount() < 2 {
			select {
			case serr := <-secondDone:
				t.Fatalf("second Acquire returned early (%v) before head waiter canceled (FIFO bypass)", serr)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for second waiter to enqueue (WaiterCount=%d)", b.WaiterCount())
			}
			waitShort(time.Millisecond)
		}
		select {
		case serr := <-secondDone:
			t.Fatalf("second Acquire returned early (%v) before head waiter canceled (FIFO bypass)", serr)
		default:
		}

		cancelHead()
		if herr := <-headErrCh; !errors.Is(herr, context.Canceled) {
			t.Errorf("canceled head Acquire = %v, want context.Canceled", herr)
		}
		if serr := <-secondDone; serr != nil {
			t.Errorf("second Acquire after head cancel = %v, want nil", serr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
}

func TestBlockPool_LifecycleAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroPool disk.BlockPool
	if zeroPool.IsValid() || zeroPool.BlockSize() != 0 || zeroPool.Get() != nil {
		t.Fatal("zero BlockPool must be fail-closed")
	}
	var zeroBlk disk.Block
	if zeroBlk.IsValid() || zeroBlk.Len() != 0 || zeroBlk.Cap() != 0 || zeroBlk.Remaining() != 0 || zeroBlk.Append([]byte("a")) != 0 {
		t.Fatal("zero Block must be fail-closed")
	}
	if _, err := disk.NewBlockPool(-1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("NewBlockPool(-1) = %v, want ErrInvalidArgument", err)
	}

	pool, err := disk.NewBlockPool(0)
	if err != nil {
		t.Fatalf("NewBlockPool(0): %v", err)
	}
	if pool.BlockSize() != disk.DefaultBlockSize {
		t.Fatalf("BlockSize() = %d, want %d", pool.BlockSize(), disk.DefaultBlockSize)
	}
	blk := pool.Get()
	if !blk.IsValid() || blk.Cap() != disk.DefaultBlockSize || blk.Len() != 0 {
		t.Fatalf("leased block invalid: valid=%v cap=%d len=%d", blk.IsValid(), blk.Cap(), blk.Len())
	}
	if got := blk.Append([]byte("hello")); got != 5 || string(blk.Bytes()) != "hello" {
		t.Fatalf("Append = %d (%q), want 5 (hello)", got, string(blk.Bytes()))
	}
	blk.Reset()
	if blk.Len() != 0 {
		t.Fatalf("Len after Reset = %d, want 0", blk.Len())
	}
	pool.Put(blk)
	if blk.IsValid() {
		t.Fatal("returned Block must report IsValid() == false")
	}
	pool.Put(blk)
}

func TestFactoryValidationAndPreallocateFailure(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)

	assertInvalidFactoryConfigs(t, sfs)
	assertZeroFactoryAndSinkFailClosed(t, sfs, dir)

	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onPreallocate: func(_ ports.RandomAccessFile, _ int64) error {
			return ports.ErrInsufficientSpace
		},
	}
	factory := mustNewFactory(t, disk.FactoryConfig{FS: hfs})
	dest := mustDest(t, "prealloc-fail.part", sfs.LocalPathFlavor())
	_, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: 4096,
		Preallocate: true,
	})
	if !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("OpenSink with failing Preallocate = %v, want ErrInsufficientSpace", err)
	}
	if hfs.openCount.Load() != 1 || hfs.closeCount.Load() != 1 {
		t.Fatalf("file close leak on Preallocate failure: opens=%d closes=%d", hfs.openCount.Load(), hfs.closeCount.Load())
	}
}

func assertInvalidFactoryConfigs(t *testing.T, sfs ports.ScopedRootFS) {
	t.Helper()
	var uninitBudget disk.GlobalBufferBudget
	badConfigs := []struct {
		name string
		cfg  disk.FactoryConfig
	}{
		{"nil FS", disk.FactoryConfig{}},
		{"BlockSize<0", disk.FactoryConfig{FS: sfs, BlockSize: -1}},
		{"FlushTimeout<0", disk.FactoryConfig{FS: sfs, FlushTimeout: -1}},
		{"QueueDepth<0", disk.FactoryConfig{FS: sfs, QueueDepth: -1}},
		{"uninitialized Budget", disk.FactoryConfig{FS: sfs, Budget: &uninitBudget}},
	}
	for _, tc := range badConfigs {
		if _, err := disk.NewSinkFactory(tc.cfg); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("NewSinkFactory(%s) = %v, want ErrInvalidArgument", tc.name, err)
		}
	}
}

func assertZeroFactoryAndSinkFailClosed(t *testing.T, sfs ports.ScopedRootFS, dir pathalg.LocalDir) {
	t.Helper()
	var zeroFactory disk.SinkFactory
	if zeroFactory.IsValid() || zeroFactory.Budget() != nil || zeroFactory.BlockSize() != 0 {
		t.Fatal("zero SinkFactory must be fail-closed")
	}
	dest := mustDest(t, "file.part", sfs.LocalPathFlavor())
	if _, err := zeroFactory.OpenSink(context.Background(), ports.DiskSinkConfig{Dir: dir, Dest: dest}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zeroFactory.OpenSink = %v, want ErrInvalidArgument", err)
	}
	var zeroSink disk.BufferedFileSink
	if zeroSink.IsValid() {
		t.Fatal("zero BufferedFileSink must be invalid")
	}
	if err := zeroSink.Submit(context.Background(), 0, []byte("x")); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zeroSink.Submit = %v, want ErrInvalidArgument", err)
	}
	if err := zeroSink.Sync(context.Background()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zeroSink.Sync = %v, want ErrInvalidArgument", err)
	}
	if err := zeroSink.FlushAndSync(context.Background()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zeroSink.FlushAndSync = %v, want ErrInvalidArgument", err)
	}
	if err := zeroSink.Close(); err != nil {
		t.Fatalf("zeroSink.Close = %v, want nil", err)
	}
}

func TestCoalescingAndWriteAfterWriteOrdering(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	hfs := &hookedFS{ScopedRootFS: sfs}
	dir := mustTempLocalDir(t)
	factory := mustNewFactory(t, disk.FactoryConfig{FS: hfs, BlockSize: 512 << 10})

	dest := mustDest(t, "coalesce.part", sfs.LocalPathFlavor())
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{Dir: dir, Dest: dest, TotalLength: 512 << 10})
	payload := tck.DeterministicPayload(42, 512<<10)
	for i := range 8 {
		off := int64(i) * (64 << 10)
		if err := sink.Submit(context.Background(), off, payload[off:off+(64<<10)]); err != nil {
			t.Fatalf("Submit chunk %d: %v", i, err)
		}
	}
	mustFlushAndClose(t, sink)
	if got := hfs.writeCalls.Load(); got != 1 {
		t.Fatalf("WriteAt call count for 8x64KiB contiguous submits = %d, want 1", got)
	}
	if got := readFileInFS(t, sfs, dir, dest); !bytes.Equal(got, payload) {
		t.Fatal("coalesced file payload mismatch")
	}

	assertOverlapWriteOrder(t, factory, sfs, dir)
}

func assertOverlapWriteOrder(t *testing.T, factory *disk.SinkFactory, sfs ports.ScopedRootFS, dir pathalg.LocalDir) {
	t.Helper()
	overlapDest := mustDest(t, "overlap.part", sfs.LocalPathFlavor())
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{Dir: dir, Dest: overlapDest, TotalLength: 200})

	ctx := context.Background()
	a := bytes.Repeat([]byte{'A'}, 100)
	b := bytes.Repeat([]byte{'B'}, 50)
	c := bytes.Repeat([]byte{'C'}, 75)
	if err := sink.Submit(ctx, 0, a); err != nil {
		t.Fatalf("Submit A: %v", err)
	}
	if err := sink.Submit(ctx, 150, b); err != nil {
		t.Fatalf("Submit B: %v", err)
	}
	if err := sink.Submit(ctx, 100, c); err != nil {
		t.Fatalf("Submit C: %v", err)
	}
	mustFlushAndClose(t, sink)

	want := make([]byte, 200)
	copy(want[0:100], a)
	copy(want[100:175], c)
	copy(want[175:200], b[25:])
	if got := readFileInFS(t, sfs, dir, overlapDest); !bytes.Equal(got, want) {
		t.Fatalf("overlap ordering mismatch:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestSubmitExceedsBudgetLimitAndCrossSinkOneBlockBudgetNoDeadlock(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)

	budget := mustNewBudget(t, 32<<10)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:     sfs,
		Budget: budget,
	})
	if factory.BlockSize() != 32<<10 {
		t.Fatalf("clamped BlockSize = %d, want %d", factory.BlockSize(), 32<<10)
	}

	destA := mustDest(t, "clamp-a.part", sfs.LocalPathFlavor())
	destB := mustDest(t, "clamp-b.part", sfs.LocalPathFlavor())
	sinkA := mustOpenSink(t, factory, ports.DiskSinkConfig{Dir: dir, Dest: destA, TotalLength: 128 << 10})
	sinkB := mustOpenSink(t, factory, ports.DiskSinkConfig{Dir: dir, Dest: destB, TotalLength: 16 << 10})

	partA := tck.DeterministicPayload(301, 4096)
	partB := tck.DeterministicPayload(302, 16<<10)
	if err := sinkA.Submit(context.Background(), 0, partA); err != nil {
		t.Fatalf("sinkA partial Submit: %v", err)
	}
	if err := sinkB.Submit(context.Background(), 0, partB); err != nil {
		t.Fatalf("sinkB Submit under 1-block shared budget: %v", err)
	}

	big := tck.DeterministicPayload(303, 128<<10)
	copy(big[:len(partA)], partA)
	scratch := bytes.Clone(big)
	if err := sinkA.Submit(context.Background(), 0, scratch); err != nil {
		t.Fatalf("sinkA oversized Submit: %v", err)
	}
	clear(scratch)

	mustFlushAndClose(t, sinkA)
	mustFlushAndClose(t, sinkB)

	if !bytes.Equal(readFileInFS(t, sfs, dir, destA), big) {
		t.Fatal("destA oversized payload mismatch")
	}
	if !bytes.Equal(readFileInFS(t, sfs, dir, destB), partB) {
		t.Fatal("destB payload mismatch")
	}
	if peak := budget.PeakInFlight(); peak > budget.Limit() {
		t.Fatalf("PeakInFlight() = %d > Limit() = %d", peak, budget.Limit())
	}
	if budget.InFlight() != 0 {
		t.Fatalf("InFlight() after Close = %d, want 0", budget.InFlight())
	}
}

func TestFlushTimeoutTimerFlushesPartialBuffers(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	clk := newManualClock()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "timeout.part", sfs.LocalPathFlavor())

	budget := mustNewBudget(t, 256<<10)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:           sfs,
		Clock:        clk,
		Budget:       budget,
		BlockSize:    64 << 10,
		FlushTimeout: 500 * time.Millisecond,
	})

	var (
		ackMu  sync.Mutex
		ackSet interval.Set
	)
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: 16 << 10,
		OnAckFlushed: func(off, length int64) {
			ackMu.Lock()
			defer ackMu.Unlock()
			if next, err := ackSet.Add(off, off+length); err == nil {
				ackSet = next
			}
		},
	})

	part1 := tck.DeterministicPayload(101, 4096)
	part2 := tck.DeterministicPayload(202, 4096)
	if err := sink.Submit(context.Background(), 0, part1); err != nil {
		t.Fatalf("Submit part1: %v", err)
	}
	waitUntil(t, 2*time.Second, "flush timer armed for part1", func() bool {
		return clk.ActiveTimers() == 1
	})

	clk.Advance(300 * time.Millisecond)
	if err := sink.Submit(context.Background(), 8192, part2); err != nil {
		t.Fatalf("Submit part2: %v", err)
	}
	assertAckCoverage(t, &ackMu, &ackSet, 0, 4096, false)

	clk.Advance(200 * time.Millisecond)
	waitUntil(t, 2*time.Second, "part1 flushed by timer", func() bool {
		return hasAckRange(&ackMu, &ackSet, 0, 4096)
	})
	assertAckCoverage(t, &ackMu, &ackSet, 8192, 8192+4096, false)

	clk.Advance(300 * time.Millisecond)
	waitUntil(t, 2*time.Second, "part2 flushed by timer", func() bool {
		return hasAckRange(&ackMu, &ackSet, 8192, 8192+4096)
	})
	waitUntil(t, 2*time.Second, "budget drained to 0", func() bool {
		return budget.InFlight() == 0
	})

	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if clk.ActiveTimers() != 0 {
		t.Fatalf("ActiveTimers after Close = %d, want 0", clk.ActiveTimers())
	}
}

func TestAckFlushedOrderingAndWriteErrorSuppression(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	var failNext atomic.Bool
	var shortNext atomic.Bool
	var writeDone atomic.Int64

	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			if failNext.Load() {
				return 0, ports.ErrInsufficientSpace
			}
			if shortNext.Load() {
				return len(p) / 2, nil
			}
			n, err := base.WriteAt(p, off)
			if err == nil {
				writeDone.Add(1)
			}
			return n, err
		},
	}

	budget := mustNewBudget(t, 128<<10)
	factory := mustNewFactory(t, disk.FactoryConfig{FS: hfs, Budget: budget, BlockSize: 16 << 10})
	block := tck.DeterministicPayload(55, 16<<10)

	assertWriteErrorSuppressesAck(t, factory, budget, dir, sfs.LocalPathFlavor(), block, &failNext, &writeDone)
	failNext.Store(false)
	shortNext.Store(true)
	assertShortWriteSuppressesAck(t, factory, budget, dir, sfs.LocalPathFlavor(), block)
}

func assertWriteErrorSuppressesAck(
	t *testing.T,
	factory *disk.SinkFactory,
	budget *disk.GlobalBufferBudget,
	dir pathalg.LocalDir,
	flavor pathalg.LocalPathFlavor,
	block []byte,
	failNext *atomic.Bool,
	writeDone *atomic.Int64,
) {
	t.Helper()
	var ackCount atomic.Int64
	var ackErr atomic.Value
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "ack-order.part", flavor),
		TotalLength: 64 << 10,
		OnAckFlushed: func(_, _ int64) {
			if writeDone.Load() <= ackCount.Load() {
				ackErr.Store(fmt.Errorf("OnAckFlushed fired before WriteAt completed"))
			}
			if budget.InFlight() != 0 {
				ackErr.Store(fmt.Errorf("budget.InFlight() = %d during OnAckFlushed, want 0", budget.InFlight()))
			}
			ackCount.Add(1)
		},
	})

	if err := sink.Submit(context.Background(), 0, block); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	if err := sink.FlushAndSync(context.Background()); err != nil {
		t.Fatalf("FlushAndSync 1: %v", err)
	}
	if v := ackErr.Load(); v != nil {
		t.Fatal(v)
	}
	if ackCount.Load() != 1 {
		t.Fatalf("ackCount after first block = %d, want 1", ackCount.Load())
	}

	failNext.Store(true)
	if err := sink.Submit(context.Background(), 16<<10, block); err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	if err := sink.FlushAndSync(context.Background()); !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("FlushAndSync after ENOSPC = %v, want ErrInsufficientSpace", err)
	}
	if ackCount.Load() != 1 {
		t.Fatalf("OnAckFlushed fired on failed WriteAt: ackCount=%d, want 1", ackCount.Load())
	}
	if err := sink.Submit(context.Background(), 32<<10, block); !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("Submit after sticky error = %v, want ErrInsufficientSpace", err)
	}
	if err := sink.Sync(context.Background()); !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("Sync after sticky error = %v, want ErrInsufficientSpace", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close after write error: %v", err)
	}
	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() after Close = %d, want 0", budget.InFlight())
	}
}

func assertShortWriteSuppressesAck(
	t *testing.T,
	factory *disk.SinkFactory,
	budget *disk.GlobalBufferBudget,
	dir pathalg.LocalDir,
	flavor pathalg.LocalPathFlavor,
	block []byte,
) {
	t.Helper()
	var shortAcks atomic.Int64
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "short.part", flavor),
		TotalLength: 16 << 10,
		OnAckFlushed: func(_, _ int64) {
			shortAcks.Add(1)
		},
	})
	if err := sink.Submit(context.Background(), 0, block); err != nil {
		t.Fatalf("Submit short: %v", err)
	}
	if err := sink.FlushAndSync(context.Background()); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("FlushAndSync on short WriteAt = %v, want io.ErrShortWrite", err)
	}
	if shortAcks.Load() != 0 {
		t.Fatalf("OnAckFlushed fired on short WriteAt: %d", shortAcks.Load())
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close short: %v", err)
	}
	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() after short Close = %d, want 0", budget.InFlight())
	}
}

func TestSlowDiskBackpressureCancelSyncAndClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	writeEntered := make(chan struct{})
	releaseWrites := make(chan struct{})
	var enteredOnce sync.Once

	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			enteredOnce.Do(func() { close(writeEntered) })
			<-releaseWrites
			return base.WriteAt(p, off)
		},
	}

	const blockSize = 16 << 10
	const budgetLimit = 4 * blockSize
	budget := mustNewBudget(t, budgetLimit)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:         hfs,
		Budget:     budget,
		BlockSize:  blockSize,
		QueueDepth: 4,
	})
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "slow.part", sfs.LocalPathFlavor()),
		TotalLength: 8 * blockSize,
	})

	chunk := tck.DeterministicPayload(9, blockSize)
	for i := range 4 {
		if err := sink.Submit(context.Background(), int64(i*blockSize), chunk); err != nil {
			t.Fatalf("Submit block %d: %v", i, err)
		}
	}
	<-writeEntered
	assertBudgetCounts(t, budget, budgetLimit, budgetLimit)

	if err := sink.Sync(context.Background()); err != nil {
		t.Fatalf("Sync while WriteAt stalled: %v", err)
	}

	runSlowDiskCancelAndClose(t, sink, blockSize, chunk, releaseWrites)

	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() after Close = %d, want 0", budget.InFlight())
	}
	if peak := budget.PeakInFlight(); peak > budgetLimit {
		t.Fatalf("budget.PeakInFlight() = %d > Limit() = %d", peak, budgetLimit)
	}
	if factory.ActiveSinkCount() != 0 {
		t.Fatalf("ActiveSinkCount() = %d, want 0", factory.ActiveSinkCount())
	}
	if err := sink.FlushAndSync(context.Background()); !errors.Is(err, ports.ErrSinkClosed) {
		t.Fatalf("FlushAndSync after Close = %v, want ErrSinkClosed", err)
	}
}

func runSlowDiskCancelAndClose(
	t *testing.T,
	sink ports.DiskSink,
	blockSize int64,
	chunk []byte,
	releaseWrites chan struct{},
) {
	t.Helper()
	cancelCtx, cancel := context.WithCancel(context.Background())
	submitErrCh := make(chan error, 1)
	bgSubmitErrCh := make(chan error, 1)

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(_ context.Context) error {
			submitErrCh <- sink.Submit(cancelCtx, 4*blockSize, chunk)
			return nil
		}); goErr != nil {
			return goErr
		}
		if goErr := n.Go(func(_ context.Context) error {
			bgSubmitErrCh <- sink.Submit(context.Background(), 5*blockSize, chunk)
			return nil
		}); goErr != nil {
			return goErr
		}

		waitShort(15 * time.Millisecond)
		assertNotReady(t, submitErrCh, "Submit 5 while budget full")

		cancel()
		awaitErrIs(t, submitErrCh, context.Canceled, "canceled Submit")

		closeDone := make(chan error, 1)
		if goErr := n.Go(func(_ context.Context) error {
			closeDone <- sink.Close()
			return nil
		}); goErr != nil {
			return goErr
		}
		awaitErrIs(t, bgSubmitErrCh, ports.ErrSinkClosed, "blocked Submit during Close")

		close(releaseWrites)
		awaitErrIs(t, closeDone, nil, "Close after releasing WriteAt")
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
}

func TestSharedBudget64WorkersAcrossMultipleSinks(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)

	const (
		numSinks        = 4
		workersPerSink  = 16
		sliceBytes      = 256 << 10
		fileBytes       = workersPerSink * sliceBytes
		writeChunkBytes = 32 << 10
		blockSize       = 128 << 10
		budgetLimit     = 2 << 20
	)

	budget := mustNewBudget(t, budgetLimit)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:           sfs,
		Clock:        realTestClock{},
		Budget:       budget,
		BlockSize:    blockSize,
		FlushTimeout: 100 * time.Millisecond,
	})

	fixtures := openMultiSinkFixtures(t, factory, sfs.LocalPathFlavor(), dir, numSinks, fileBytes)
	runMultiSinkWorkers(t, fixtures, workersPerSink, sliceBytes, writeChunkBytes)
	verifyMultiSinkFixtures(t, sfs, dir, fixtures, fileBytes)

	if peak := budget.PeakInFlight(); peak > budget.Limit() {
		t.Fatalf("shared budget PeakInFlight() = %d > Limit() = %d", peak, budget.Limit())
	}
	if budget.InFlight() != 0 {
		t.Fatalf("shared budget InFlight() after all Close = %d, want 0", budget.InFlight())
	}
	if factory.ActiveSinkCount() != 0 {
		t.Fatalf("ActiveSinkCount() = %d, want 0", factory.ActiveSinkCount())
	}
}

type multiSinkFixture struct {
	dest    pathalg.LocalRootedDest
	payload []byte
	sink    ports.DiskSink
	ackMu   sync.Mutex
	ackSet  interval.Set
}

func openMultiSinkFixtures(
	t *testing.T,
	factory *disk.SinkFactory,
	flavor pathalg.LocalPathFlavor,
	dir pathalg.LocalDir,
	numSinks int,
	fileBytes int64,
) []*multiSinkFixture {
	t.Helper()
	fixtures := make([]*multiSinkFixture, numSinks)
	for i := range numSinks {
		fx := &multiSinkFixture{
			dest:    mustDest(t, fmt.Sprintf("multi/task-%d.part", i), flavor),
			payload: tck.DeterministicPayload(uint64(1000+i), int(fileBytes)),
		}
		fx.sink = mustOpenSink(t, factory, ports.DiskSinkConfig{
			Dir:         dir,
			Dest:        fx.dest,
			TotalLength: fileBytes,
			Preallocate: true,
			OnAckFlushed: func(off, length int64) {
				fx.ackMu.Lock()
				defer fx.ackMu.Unlock()
				if next, err := fx.ackSet.Add(off, off+length); err == nil {
					fx.ackSet = next
				}
			},
		})
		fixtures[i] = fx
	}
	return fixtures
}

func runMultiSinkWorkers(t *testing.T, fixtures []*multiSinkFixture, workersPerSink int, sliceBytes, writeChunkBytes int64) {
	t.Helper()
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for _, fx := range fixtures {
			for wIdx := range workersPerSink {
				start := int64(wIdx) * sliceBytes
				end := start + sliceBytes
				if goErr := n.Go(func(workerCtx context.Context) error {
					return submitFixtureSlice(workerCtx, fx, start, end, writeChunkBytes)
				}); goErr != nil {
					return goErr
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("64-worker concurrent submit: %v", err)
	}
}

func submitFixtureSlice(ctx context.Context, fx *multiSinkFixture, start, end, chunkBytes int64) error {
	scratch := make([]byte, chunkBytes)
	for pos := start; pos < end; pos += chunkBytes {
		step := min(chunkBytes, end-pos)
		copy(scratch[:step], fx.payload[pos:pos+step])
		if err := fx.sink.Submit(ctx, pos, scratch[:step]); err != nil {
			return err
		}
		clear(scratch[:step])
	}
	return nil
}

func verifyMultiSinkFixtures(
	t *testing.T,
	sfs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	fixtures []*multiSinkFixture,
	fileBytes int64,
) {
	t.Helper()
	for i, fx := range fixtures {
		mustFlushAndClose(t, fx.sink)
		fx.ackMu.Lock()
		missing := fx.ackSet.Missing(fileBytes)
		fx.ackMu.Unlock()
		if len(missing) != 0 {
			t.Fatalf("sink %d AckFlushed missing ranges: %v", i, missing)
		}
		got := readFileInFS(t, sfs, dir, fx.dest)
		if sha256.Sum256(got) != sha256.Sum256(fx.payload) {
			t.Fatalf("sink %d SHA-256 mismatch", i)
		}
	}
}

func TestDiskSinkThroughputAndMemoryCeiling(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "throughput-64conns.part", sfs.LocalPathFlavor())

	const (
		workers    = 64
		perWorker  = 2 << 20
		totalBytes = workers * perWorker
		readChunk  = 64 << 10
		budgetCap  = 64 << 20
	)

	budget := mustNewBudget(t, budgetCap)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:        sfs,
		Budget:    budget,
		BlockSize: disk.DefaultBlockSize,
	})

	var ackBytes atomic.Int64
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: totalBytes,
		Preallocate: true,
		OnAckFlushed: func(_, length int64) {
			ackBytes.Add(length)
		},
	})

	pattern := tck.DeterministicPayload(2026, readChunk)
	runtime.GC()
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)

	start := time.Now()
	if err := run64WorkerPass(context.Background(), sink, workers, perWorker, readChunk, pattern); err != nil {
		t.Fatalf("64-worker throughput submit: %v", err)
	}
	if err := sink.FlushAndSync(context.Background()); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&afterMem)

	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if ackBytes.Load() != totalBytes {
		t.Fatalf("AckFlushed bytes = %d, want %d", ackBytes.Load(), totalBytes)
	}
	if peak := budget.PeakInFlight(); peak > budget.Limit() {
		t.Fatalf("PeakInFlight() = %d > Limit() = %d", peak, budget.Limit())
	}
	if budget.InFlight() != 0 {
		t.Fatalf("InFlight() after Close = %d, want 0", budget.InFlight())
	}

	verifySampleOffsets(t, sfs, dir, dest, totalBytes, pattern, []int64{0, (workers / 2) * perWorker, totalBytes - readChunk})

	mbPerSec := float64(totalBytes) / (1 << 20) / elapsed.Seconds()
	t.Logf("64-conn 128MiB disk sink: %.1f MB/s (%v), PeakInFlight=%d MiB / %d MiB, HeapInuse=%d MiB (before=%d MiB)",
		mbPerSec, elapsed, budget.PeakInFlight()>>20, budget.Limit()>>20, afterMem.HeapInuse>>20, beforeMem.HeapInuse>>20)
}

func TestConcurrentCloseIsIdempotent(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	factory := mustNewFactory(t, disk.FactoryConfig{FS: sfs, Clock: realTestClock{}})
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        mustDest(t, "concurrent-close.part", sfs.LocalPathFlavor()),
		TotalLength: 4096,
	})
	if err := sink.Submit(context.Background(), math.MaxInt64-2, []byte("overflow")); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Submit(offset overflow) = %v, want ErrInvalidArgument", err)
	}
	if err := sink.Submit(context.Background(), 0, []byte("pending-bytes")); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 8 {
			if goErr := n.Go(func(_ context.Context) error {
				return sink.Close()
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent Close: %v", err)
	}
	if factory.Budget().InFlight() != 0 || factory.ActiveSinkCount() != 0 {
		t.Fatalf("post-close state: inFlight=%d active=%d", factory.Budget().InFlight(), factory.ActiveSinkCount())
	}
}

func TestSmallQueueDepthCancelRetainsPendingData(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "retain-pending.part", sfs.LocalPathFlavor())

	writeEntered := make(chan struct{})
	releaseWrites := make(chan struct{})
	var enteredOnce sync.Once
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			enteredOnce.Do(func() { close(writeEntered) })
			<-releaseWrites
			return base.WriteAt(p, off)
		},
	}

	const blockSize = 16 << 10
	budget := mustNewBudget(t, 16*blockSize)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:         hfs,
		Budget:     budget,
		BlockSize:  blockSize,
		QueueDepth: 2,
	})
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: 4 * blockSize,
	})

	payload := tck.DeterministicPayload(707, 4*blockSize)
	for i := range 2 {
		off := int64(i * blockSize)
		if err := sink.Submit(context.Background(), off, payload[off:off+blockSize]); err != nil {
			t.Fatalf("Submit full block %d: %v", i, err)
		}
	}
	<-writeEntered

	tailOff := int64(3 * blockSize)
	if err := sink.Submit(context.Background(), tailOff, payload[tailOff:tailOff+4096]); err != nil {
		t.Fatalf("Submit tail partial: %v", err)
	}
	if err := sink.Submit(context.Background(), 2*blockSize, payload[2*blockSize:3*blockSize]); err != nil {
		t.Fatalf("Submit full block 2: %v", err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if err := sink.FlushAndSync(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FlushAndSync(shortCtx) = %v, want DeadlineExceeded", err)
	}

	close(releaseWrites)
	if err := sink.Submit(context.Background(), tailOff+4096, payload[tailOff+4096:]); err != nil {
		t.Fatalf("Submit tail remainder: %v", err)
	}
	mustFlushAndClose(t, sink)

	if got := readFileInFS(t, sfs, dir, dest); !bytes.Equal(got, payload) {
		t.Fatal("payload corrupted or lost after canceled FlushAndSync on small QueueDepth")
	}
	if budget.InFlight() != 0 {
		t.Fatalf("budget.InFlight() = %d, want 0", budget.InFlight())
	}
}

func verifySampleOffsets(
	t *testing.T,
	sfs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	wantSize int64,
	pattern []byte,
	offsets []int64,
) {
	t.Helper()
	raf, err := sfs.OpenRandomAccess(dir, dest, disk.DefaultFilePerm)
	if err != nil {
		t.Fatalf("OpenRandomAccess verify: %v", err)
	}
	defer func() { _ = raf.Close() }()
	size, err := raf.Size()
	if err != nil || size != wantSize {
		t.Fatalf("Size() = %d (err=%v), want %d", size, err, wantSize)
	}
	buf := make([]byte, len(pattern))
	for _, off := range offsets {
		if _, err := raf.ReadAt(buf, off); err != nil {
			t.Fatalf("ReadAt(%d): %v", off, err)
		}
		if !bytes.Equal(buf, pattern) {
			t.Fatalf("verified chunk mismatch at offset %d", off)
		}
	}
}

func mustNewBudget(t *testing.T, limit int64) *disk.GlobalBufferBudget {
	t.Helper()
	b, err := disk.NewGlobalBufferBudget(limit)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget(%d): %v", limit, err)
	}
	return b
}

func mustNewFactory(t *testing.T, cfg disk.FactoryConfig) *disk.SinkFactory {
	t.Helper()
	f, err := disk.NewSinkFactory(cfg)
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	return f
}

func mustOpenSink(t *testing.T, f *disk.SinkFactory, cfg ports.DiskSinkConfig) ports.DiskSink {
	t.Helper()
	s, err := f.OpenSink(context.Background(), cfg)
	if err != nil {
		t.Fatalf("OpenSink: %v", err)
	}
	return s
}

func mustFlushAndClose(t *testing.T, s ports.DiskSink) {
	t.Helper()
	if err := s.FlushAndSync(context.Background()); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func assertBudgetCounts(t *testing.T, b *disk.GlobalBufferBudget, wantInFlight, wantPeak int64) {
	t.Helper()
	if b.InFlight() != wantInFlight || b.PeakInFlight() != wantPeak {
		t.Fatalf("budget InFlight=%d Peak=%d, want %d/%d", b.InFlight(), b.PeakInFlight(), wantInFlight, wantPeak)
	}
}

func hasAckRange(mu *sync.Mutex, set *interval.Set, start, end int64) bool {
	mu.Lock()
	defer mu.Unlock()
	return set.ContainsRange(start, end)
}

func assertAckCoverage(t *testing.T, mu *sync.Mutex, set *interval.Set, start, end int64, want bool) {
	t.Helper()
	if got := hasAckRange(mu, set, start, end); got != want {
		t.Fatalf("AckFlushed ContainsRange(%d, %d) = %v, want %v", start, end, got, want)
	}
}

func waitShort(d time.Duration) {
	tm := time.NewTimer(d)
	defer tm.Stop()
	<-tm.C
}

func assertNotReady(t *testing.T, ch <-chan error, label string) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("%s returned prematurely: %v", label, err)
	default:
	}
}

func awaitErrIs(t *testing.T, ch <-chan error, want error, label string) {
	t.Helper()
	select {
	case err := <-ch:
		if want == nil && err != nil {
			t.Errorf("%s = %v, want nil", label, err)
		} else if want != nil && !errors.Is(err, want) {
			t.Errorf("%s = %v, want %v", label, err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}
