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
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
)

func TestGlobalBufferBudget_SetLimitValidationAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilBudget *disk.GlobalBufferBudget
	if err := nilBudget.SetLimit(1024); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("nil SetLimit = %v, want ErrInvalidArgument", err)
	}
	var zero disk.GlobalBufferBudget
	if err := zero.SetLimit(1024); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero SetLimit = %v, want ErrInvalidArgument", err)
	}
	if zero.Limit() != 0 {
		t.Fatalf("zero Limit() = %d, want 0", zero.Limit())
	}

	b := mustNewBudget(t, 4096)
	if err := b.SetLimit(-1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("SetLimit(-1) = %v, want ErrInvalidArgument", err)
	}
	if got := b.Limit(); got != 4096 {
		t.Fatalf("Limit() after invalid SetLimit = %d, want 4096", got)
	}

	if err := b.SetLimit(4096); err != nil {
		t.Fatalf("SetLimit(4096): %v", err)
	}
	if got := b.Limit(); got != 4096 {
		t.Fatalf("Limit() = %d, want 4096", got)
	}

	if err := b.SetLimit(0); err != nil {
		t.Fatalf("SetLimit(0) grow: %v", err)
	}
	if got := b.Limit(); got != disk.DefaultGlobalBufferBudgetBytes {
		t.Fatalf("Limit() after SetLimit(0) grow = %d, want %d", got, disk.DefaultGlobalBufferBudgetBytes)
	}

	if err := b.SetLimit(2 * disk.DefaultGlobalBufferBudgetBytes); err != nil {
		t.Fatalf("SetLimit(2*default): %v", err)
	}
	if err := b.SetLimit(0); err != nil {
		t.Fatalf("SetLimit(0) shrink: %v", err)
	}
	if got := b.Limit(); got != disk.DefaultGlobalBufferBudgetBytes {
		t.Fatalf("Limit() after SetLimit(0) shrink = %d, want %d", got, disk.DefaultGlobalBufferBudgetBytes)
	}
}

func TestGlobalBufferBudget_AcquireErrorPrecedenceOnCanceledCtx(t *testing.T) {
	defer goleak.VerifyNone(t)

	b := mustNewBudget(t, 1024)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := b.Acquire(canceledCtx, 1025); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Acquire(canceled, >limit) = %v, want ErrInvalidArgument", err)
	}
	if err := b.Acquire(canceledCtx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire(canceled, 0) = %v, want context.Canceled", err)
	}
	if err := b.Acquire(canceledCtx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire(canceled, 1) = %v, want context.Canceled", err)
	}

	if err := b.Acquire(context.Background(), 1024); err != nil {
		t.Fatalf("Acquire(1024): %v", err)
	}
	defer b.Release(1024)
	if err := b.Acquire(context.Background(), 0); err != nil {
		t.Fatalf("Acquire(0) when full: %v", err)
	}
}

func TestGlobalBufferBudget_SetLimitGrowWakesFIFOWaiters(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := context.Background()
	b := mustNewBudget(t, 100)
	if err := b.Acquire(ctx, 100); err != nil {
		t.Fatalf("Acquire(100): %v", err)
	}
	defer b.Release(100)

	err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		w1 := spawnBudgetWaiter(t, n, runCtx, b, 50, 1)
		w2 := spawnBudgetWaiter(t, n, runCtx, b, 30, 2)
		w3 := spawnBudgetWaiter(t, n, runCtx, b, 50, 3)

		if setErr := b.SetLimit(140); setErr != nil {
			t.Fatalf("SetLimit(140): %v", setErr)
		}
		assertNotReady(t, w1, "waiter 1 blocked at limit 140")
		assertNotReady(t, w2, "waiter 2 must not bypass FIFO head w1")
		if got := b.WaiterCount(); got != 3 {
			t.Fatalf("WaiterCount() = %d, want 3", got)
		}

		if setErr := b.SetLimit(180); setErr != nil {
			t.Fatalf("SetLimit(180): %v", setErr)
		}
		awaitErrIs(t, w1, nil, "waiter 1 granted after grow to 180")
		awaitErrIs(t, w2, nil, "waiter 2 granted after grow to 180")
		assertNotReady(t, w3, "waiter 3 remains blocked at limit 180")
		assertBudgetCounts(t, b, 180, 180)
		if got := b.WaiterCount(); got != 1 {
			t.Fatalf("WaiterCount() = %d, want 1", got)
		}

		if setErr := b.SetLimit(230); setErr != nil {
			t.Fatalf("SetLimit(230): %v", setErr)
		}
		awaitErrIs(t, w3, nil, "waiter 3 granted after grow to 230")
		assertBudgetCounts(t, b, 230, 230)
		b.Release(50 + 30 + 50)
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	if b.WaiterCount() != 0 {
		t.Fatalf("WaiterCount() = %d, want 0", b.WaiterCount())
	}
}

func TestGlobalBufferBudget_SetLimitShrinkRejectsBelowQueuedWaiter(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := context.Background()
	b := mustNewBudget(t, 1000)
	if err := b.Acquire(ctx, 600); err != nil {
		t.Fatalf("Acquire(600): %v", err)
	}

	err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		w1 := spawnBudgetWaiter(t, n, runCtx, b, 500, 1)
		w2 := spawnBudgetWaiter(t, n, runCtx, b, 800, 2)

		if setErr := b.SetLimit(700); !errors.Is(setErr, ports.ErrInvalidArgument) {
			t.Fatalf("SetLimit(700) below queued 800 = %v, want ErrInvalidArgument", setErr)
		}
		if got := b.Limit(); got != 1000 {
			t.Fatalf("Limit() after rejected shrink = %d, want 1000", got)
		}
		assertNotReady(t, w1, "w1 after rejected shrink")
		assertNotReady(t, w2, "w2 after rejected shrink")

		if setErr := b.SetLimit(800); setErr != nil {
			t.Fatalf("SetLimit(800): %v", setErr)
		}
		if got := b.Limit(); got != 800 {
			t.Fatalf("Limit() = %d, want 800", got)
		}
		assertNotReady(t, w1, "w1 while cur=600 limit=800")

		b.Release(600)
		awaitErrIs(t, w1, nil, "w1 granted after releasing 600")
		assertNotReady(t, w2, "w2 while cur=500 limit=800")

		b.Release(500)
		awaitErrIs(t, w2, nil, "w2 granted after releasing 500")
		b.Release(800)
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	assertBudgetCounts(t, b, 0, 800)
}

func TestGlobalBufferBudget_SetLimitShrinkNaturalDrainAndPressureFlush(t *testing.T) {
	defer goleak.VerifyNone(t)

	const blockSize = 4096
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "shrink-drain.part", sfs.LocalPathFlavor())

	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	firstWriteStarted := make(chan struct{})
	var writeEntered atomic.Bool
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			if writeEntered.CompareAndSwap(false, true) {
				close(firstWriteStarted)
			}
			<-gate
			return base.WriteAt(p, off)
		},
	}

	b := mustNewBudget(t, 8*blockSize)
	factory := mustNewFactory(t, disk.FactoryConfig{
		FS:        hfs,
		Budget:    b,
		BlockSize: blockSize,
	})
	sink := mustOpenSink(t, factory, ports.DiskSinkConfig{Dir: dir, Dest: dest})
	defer func() { _ = sink.Close() }()
	defer openGate()

	ctx := context.Background()
	for i := range int64(3) {
		if err := sink.Submit(ctx, i*blockSize, []byte("partial")); err != nil {
			t.Fatalf("Submit(%d): %v", i, err)
		}
	}
	assertBudgetCounts(t, b, 3*blockSize, 3*blockSize)

	if err := b.SetLimit(3 * blockSize); err != nil {
		t.Fatalf("SetLimit(3*blockSize): %v", err)
	}
	waitShort(10 * time.Millisecond)
	select {
	case <-firstWriteStarted:
		t.Fatal("WriteAt started before shrinking below in-flight bytes")
	default:
	}
	if got := hfs.writeCalls.Load(); got != 0 {
		t.Fatalf("writeCalls before over-budget shrink = %d, want 0", got)
	}

	if err := b.SetLimit(2 * blockSize); err != nil {
		t.Fatalf("SetLimit(2*blockSize): %v", err)
	}
	select {
	case <-firstWriteStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pressure flush WriteAt after shrink")
	}

	if err := b.Acquire(ctx, 3*blockSize); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Acquire(>newLimit) = %v, want ErrInvalidArgument", err)
	}

	err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		waiter := spawnBudgetWaiter(t, n, runCtx, b, blockSize, 1)
		assertNotReady(t, waiter, "waiter blocked while cur > limit")

		openGate()
		awaitErrIs(t, waiter, nil, "waiter granted once cur drains below new limit")
		b.Release(blockSize)
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	mustFlushAndClose(t, sink)
	assertBudgetCounts(t, b, 0, 3*blockSize)
	if got := b.Limit(); got != 2*blockSize {
		t.Fatalf("Limit() = %d, want %d", got, 2*blockSize)
	}
}

func TestGlobalBufferBudget_SetLimitConcurrentRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	b := mustNewBudget(t, 64)
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for w := range 6 {
			req := int64((w%4 + 1) * 8)
			if goErr := n.Go(func(c context.Context) error {
				runBudgetAcquireLoop(t, c, b, req, 60)
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return n.Go(func(context.Context) error {
			runBudgetSetLimitLoop(t, b, []int64{16, 24, 32, 64, 128, 48, 8}, 120)
			return nil
		})
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	if b.InFlight() != 0 || b.WaiterCount() != 0 {
		t.Fatalf("post-race InFlight=%d WaiterCount=%d, want (0, 0)", b.InFlight(), b.WaiterCount())
	}
	if b.Limit() <= 0 {
		t.Fatalf("Limit() = %d, want > 0", b.Limit())
	}
}

func runBudgetAcquireLoop(t *testing.T, ctx context.Context, b *disk.GlobalBufferBudget, req int64, iters int) {
	t.Helper()
	for range iters {
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Millisecond)
		acqErr := b.Acquire(reqCtx, req)
		cancel()
		if acqErr == nil {
			b.Release(req)
		} else if !errors.Is(acqErr, ports.ErrInvalidArgument) && !errors.Is(acqErr, context.DeadlineExceeded) {
			t.Errorf("unexpected Acquire error: %v", acqErr)
		}
		_ = b.Limit()
	}
}

func runBudgetSetLimitLoop(t *testing.T, b *disk.GlobalBufferBudget, limits []int64, iters int) {
	t.Helper()
	for i := range iters {
		setErr := b.SetLimit(limits[i%len(limits)])
		if setErr != nil && !errors.Is(setErr, ports.ErrInvalidArgument) {
			t.Errorf("unexpected SetLimit error: %v", setErr)
		}
	}
}

func spawnBudgetWaiter(
	t *testing.T,
	n *conc.Nursery,
	ctx context.Context,
	b *disk.GlobalBufferBudget,
	bytes int64,
	wantWaiters int64,
) <-chan error {
	t.Helper()
	errCh := make(chan error, 1)
	if err := n.Go(func(context.Context) error {
		errCh <- b.Acquire(ctx, bytes)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(waiter %d): %v", wantWaiters, err)
	}
	waitUntil(t, 2*time.Second, "budget waiter queued", func() bool {
		return b.WaiterCount() >= wantWaiters
	})
	return errCh
}

func TestSinkFactory_ReconfigureValidationAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilFactory *disk.SinkFactory
	if nilFactory.MaxActiveBlockSize() != 0 {
		t.Fatalf("nil MaxActiveBlockSize() = %d, want 0", nilFactory.MaxActiveBlockSize())
	}
	if err := nilFactory.Reconfigure(4096, 1024); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("nil Reconfigure = %v, want ErrInvalidArgument", err)
	}
	var zero disk.SinkFactory
	if zero.MaxActiveBlockSize() != 0 {
		t.Fatalf("zero MaxActiveBlockSize() = %d, want 0", zero.MaxActiveBlockSize())
	}
	if err := zero.Reconfigure(4096, 1024); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero Reconfigure = %v, want ErrInvalidArgument", err)
	}

	b := mustNewBudget(t, 64<<10)
	f := mustNewFactory(t, disk.FactoryConfig{FS: osfs.NewScopedFS(), Budget: b, BlockSize: 8 << 10})
	cases := []struct {
		name      string
		budget    int64
		blockSize int
	}{
		{"zero budget", 0, 4 << 10},
		{"negative budget", -1, 4 << 10},
		{"zero blockSize", 32 << 10, 0},
		{"negative blockSize", 32 << 10, -4},
		{"blockSize > budget", 16 << 10, 32 << 10},
	}
	for _, tc := range cases {
		if err := f.Reconfigure(tc.budget, tc.blockSize); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("Reconfigure(%s) = %v, want ErrInvalidArgument", tc.name, err)
		}
		assertFactoryState(t, f, 64<<10, 8<<10, 8, 0)
	}
}

func TestSinkFactory_ReconfigureActiveBlockSizeGuardAndIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	d1 := mustDest(t, "s1.part", sfs.LocalPathFlavor())
	d2 := mustDest(t, "s2.part", sfs.LocalPathFlavor())

	b := mustNewBudget(t, 64<<10)
	f := mustNewFactory(t, disk.FactoryConfig{FS: sfs, Budget: b, BlockSize: 16 << 10})
	assertFactoryState(t, f, 64<<10, 16<<10, 4, 0)

	s1 := mustOpenSink(t, f, ports.DiskSinkConfig{Dir: dir, Dest: d1})
	defer func() { _ = s1.Close() }()
	assertFactoryState(t, f, 64<<10, 16<<10, 4, 16<<10)

	if err := f.Reconfigure(8<<10, 4<<10); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Reconfigure(8K, 4K) = %v, want ErrInvalidArgument", err)
	}
	assertFactoryState(t, f, 64<<10, 16<<10, 4, 16<<10)

	if err := f.Reconfigure(16<<10, 4<<10); err != nil {
		t.Fatalf("Reconfigure(16K, 4K): %v", err)
	}
	assertFactoryState(t, f, 16<<10, 4<<10, 4, 16<<10)

	s2 := mustOpenSink(t, f, ports.DiskSinkConfig{Dir: dir, Dest: d2})
	defer func() { _ = s2.Close() }()
	if f.MaxActiveBlockSize() != 16<<10 || f.ActiveSinkCount() != 2 {
		t.Fatalf("active max=%d count=%d, want (16384, 2)", f.MaxActiveBlockSize(), f.ActiveSinkCount())
	}

	assertSinkBlockCharge(t, sfs, dir, d1, b, s1, []byte("from-s1"), 16<<10)
	assertSinkBlockCharge(t, sfs, dir, d2, b, s2, []byte("from-s2"), 4<<10)

	if err := f.Reconfigure(8<<10, 4<<10); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Reconfigure(8K, 4K) with s1 open = %v, want ErrInvalidArgument", err)
	}

	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close(): %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close() second: %v", err)
	}
	assertFactoryState(t, f, 16<<10, 4<<10, 4, 4<<10)

	if err := f.Reconfigure(32<<10, 2<<10); err != nil {
		t.Fatalf("Reconfigure(32K, 2K): %v", err)
	}
	assertFactoryState(t, f, 32<<10, 2<<10, 16, 4<<10)

	if err := s2.Close(); err != nil {
		t.Fatalf("s2.Close(): %v", err)
	}
	if f.MaxActiveBlockSize() != 0 || f.ActiveSinkCount() != 0 {
		t.Fatalf("post-close max=%d count=%d, want (0, 0)", f.MaxActiveBlockSize(), f.ActiveSinkCount())
	}
}

func TestSinkFactory_ReconfigureSharedBudgetQueuedWaiterZeroSideEffects(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := context.Background()
	b := mustNewBudget(t, 1000)
	f := mustNewFactory(t, disk.FactoryConfig{FS: osfs.NewScopedFS(), Budget: b, BlockSize: 100})
	if err := b.Acquire(ctx, 600); err != nil {
		t.Fatalf("Acquire(600): %v", err)
	}

	err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		w := spawnBudgetWaiter(t, n, runCtx, b, 500, 1)
		if recErr := f.Reconfigure(400, 50); !errors.Is(recErr, ports.ErrInvalidArgument) {
			t.Fatalf("Reconfigure(400, 50) below queued 500 = %v, want ErrInvalidArgument", recErr)
		}
		assertFactoryState(t, f, 1000, 100, 10, 0)

		b.Release(600)
		awaitErrIs(t, w, nil, "shared budget waiter granted")
		b.Release(500)
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
}

func TestSinkFactory_ReconfigurePreservesCustomQueueDepth(t *testing.T) {
	defer goleak.VerifyNone(t)

	b := mustNewBudget(t, 64<<10)
	f := mustNewFactory(t, disk.FactoryConfig{
		FS:         osfs.NewScopedFS(),
		Budget:     b,
		BlockSize:  4 << 10,
		QueueDepth: 77,
	})
	if err := f.Reconfigure(128<<10, 2<<10); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	assertFactoryState(t, f, 128<<10, 2<<10, 77, 0)
}

func TestSinkFactory_ReconfigurePanicSafeClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "panic-close.part", sfs.LocalPathFlavor())
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onClose: func(base ports.RandomAccessFile) error {
			_ = base.Close()
			panic("injected close panic")
		},
	}

	b := mustNewBudget(t, 16<<10)
	f := mustNewFactory(t, disk.FactoryConfig{FS: hfs, Budget: b, BlockSize: 8 << 10})
	sink := mustOpenSink(t, f, ports.DiskSinkConfig{Dir: dir, Dest: dest})
	assertFactoryState(t, f, 16<<10, 8<<10, 4, 8<<10)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = sink.Close()
	}()
	if recovered == nil {
		t.Fatal("expected panic from injected Close")
	}
	if f.MaxActiveBlockSize() != 0 || f.ActiveSinkCount() != 0 {
		t.Fatalf("post-panic max=%d count=%d, want (0, 0)", f.MaxActiveBlockSize(), f.ActiveSinkCount())
	}
	if err := f.Reconfigure(4<<10, 4<<10); err != nil {
		t.Fatalf("Reconfigure after panic close: %v", err)
	}
}

func TestSinkFactory_ReconfigureConcurrentRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	b := mustNewBudget(t, 32<<10)
	f := mustNewFactory(t, disk.FactoryConfig{FS: sfs, Budget: b, BlockSize: 4 << 10})

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for w := range 4 {
			dest := mustDest(t, fmt.Sprintf("race-%d.part", w), sfs.LocalPathFlavor())
			if goErr := n.Go(func(c context.Context) error {
				runSinkOpenWriteCloseLoop(t, c, f, dir, dest, 15)
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return n.Go(func(context.Context) error {
			configs := [][2]int{{16 << 10, 2 << 10}, {64 << 10, 8 << 10}, {32 << 10, 4 << 10}, {8 << 10, 2 << 10}}
			for i := range 60 {
				pair := configs[i%len(configs)]
				if recErr := f.Reconfigure(int64(pair[0]), pair[1]); recErr != nil && !errors.Is(recErr, ports.ErrInvalidArgument) {
					t.Errorf("unexpected Reconfigure error: %v", recErr)
				}
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	if f.ActiveSinkCount() != 0 || f.MaxActiveBlockSize() != 0 || b.InFlight() != 0 {
		t.Fatalf("post-race active=%d max=%d inFlight=%d, want (0, 0, 0)",
			f.ActiveSinkCount(), f.MaxActiveBlockSize(), b.InFlight())
	}
}

func runSinkOpenWriteCloseLoop(t *testing.T, ctx context.Context, f *disk.SinkFactory, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, iters int) {
	t.Helper()
	payload := []byte("concurrent-reconfigure-payload")
	for range iters {
		sink, err := f.OpenSink(ctx, ports.DiskSinkConfig{Dir: dir, Dest: dest})
		if err != nil {
			t.Errorf("OpenSink: %v", err)
			return
		}
		if err := sink.Submit(ctx, 0, payload); err != nil {
			t.Errorf("Submit: %v", err)
		}
		if err := sink.FlushAndSync(ctx); err != nil {
			t.Errorf("FlushAndSync: %v", err)
		}
		_ = f.BlockSize()
		_ = f.QueueDepth()
		_ = f.MaxActiveBlockSize()
		_ = f.ActiveSinkCount()
		_ = f.MetricsSnapshot()
		if err := sink.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}
}

func assertFactoryState(t *testing.T, f *disk.SinkFactory, wantBudget int64, wantBlock, wantQueue, wantMaxActive int) {
	t.Helper()
	if got := f.Budget().Limit(); got != wantBudget {
		t.Fatalf("Budget().Limit() = %d, want %d", got, wantBudget)
	}
	if got := f.BlockSize(); got != wantBlock {
		t.Fatalf("BlockSize() = %d, want %d", got, wantBlock)
	}
	if got := f.QueueDepth(); got != wantQueue {
		t.Fatalf("QueueDepth() = %d, want %d", got, wantQueue)
	}
	if got := f.MaxActiveBlockSize(); got != wantMaxActive {
		t.Fatalf("MaxActiveBlockSize() = %d, want %d", got, wantMaxActive)
	}
}

func assertSinkBlockCharge(
	t *testing.T,
	sfs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	b *disk.GlobalBufferBudget,
	sink ports.DiskSink,
	payload []byte,
	wantCharge int64,
) {
	t.Helper()
	ctx := context.Background()
	if err := sink.Submit(ctx, 0, payload); err != nil {
		t.Fatalf("Submit(%s): %v", dest.SlashPath(), err)
	}
	if got := b.InFlight(); got != wantCharge {
		t.Fatalf("InFlight() after Submit(%s) = %d, want %d", dest.SlashPath(), got, wantCharge)
	}
	if err := sink.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync(%s): %v", dest.SlashPath(), err)
	}
	if got := b.InFlight(); got != 0 {
		t.Fatalf("InFlight() after FlushAndSync(%s) = %d, want 0", dest.SlashPath(), got)
	}
	if got := readFileInFS(t, sfs, dir, dest); !bytes.Equal(got, payload) {
		t.Fatalf("file %s = %q, want %q", dest.SlashPath(), got, payload)
	}
}

func TestRegression_BG_DISK_04_DynamicSetLimitAndReconfigureInterleavings(t *testing.T) {
	t.Run("SetLimitShrinkOverBudgetConcurrentClose", runSetLimitShrinkOverBudgetConcurrentClose)
	t.Run("SetLimitShrinkThenGrowWakesWaiterDuringSlowWrite", runSetLimitShrinkThenGrowWakesWaiterDuringSlowWrite)
	t.Run("ReconfigureShrinkGrowInterleavedWithOldAndNewSinks", runReconfigureShrinkGrowInterleavedWithOldAndNewSinks)
}

func runSetLimitShrinkOverBudgetConcurrentClose(t *testing.T) {
	defer goleak.VerifyNone(t)
	const blk = 16 << 10
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	aEntered, _, unlockA, aFS := newFirstWriteGateFS(sfs)
	defer unlockA()
	bFS := &hookedFS{ScopedRootFS: sfs}

	budget := mustNewBudget(t, 3*blk)
	factoryA := mustNewFactory(t, disk.FactoryConfig{FS: aFS, Clock: nil, Budget: budget, BlockSize: blk, QueueDepth: 3, FlushTimeout: time.Hour})
	factoryB := mustNewFactory(t, disk.FactoryConfig{FS: bFS, Clock: nil, Budget: budget, BlockSize: blk, QueueDepth: 3, FlushTimeout: time.Hour})
	sinkA := newTestDiskSink(t, factoryA, sfs, dir, "bg04-close-a.part", 4*blk)
	sinkB := newTestDiskSink(t, factoryB, sfs, dir, "bg04-close-b.part", blk)

	mustSubmitBlock(t, sinkA, 0, 'A', blk, "sinkA active block")
	<-aEntered
	mustSubmitBlock(t, sinkA, blk, 'B', blk, "sinkA ready block")
	mustSubmitBlock(t, sinkA, 2*blk, 'C', 1024, "sinkA pending partial")
	assertBudgetCounts(t, budget, 3*blk, 3*blk)

	if err := budget.SetLimit(2 * blk); err != nil {
		t.Fatalf("SetLimit(2*blk): %v", err)
	}
	if budget.Limit() != 2*blk || budget.InFlight() != 3*blk {
		t.Fatalf("after shrink: limit=%d inFlight=%d, want (2*blk, 3*blk)", budget.Limit(), budget.InFlight())
	}

	payloadB := bytes.Repeat([]byte{'Z'}, blk)
	closeErrCh := make(chan error, 1)
	err := conc.RunWait(context.Background(), func(runCtx context.Context, n *conc.Nursery) error {
		defer unlockA()
		bErrCh := spawnSinkSubmit(t, n, runCtx, sinkB, 0, payloadB, budget, 1)
		assertNotReady(t, bErrCh, "sinkB blocked while cur > limit")
		if got := bFS.writeCalls.Load(); got != 0 {
			t.Fatalf("bFS.writeCalls while blocked = %d, want 0", got)
		}
		if goErr := n.Go(func(context.Context) error {
			closeErrCh <- sinkA.Close()
			return nil
		}); goErr != nil {
			return goErr
		}
		if wErr := waitForSinkClosed(t, sinkA); wErr != nil {
			return wErr
		}
		unlockA()
		awaitErrIs(t, closeErrCh, nil, "sinkA.Close")
		awaitErrIs(t, bErrCh, nil, "sinkB unblocked by sinkA.Close discarding over-budget blocks")
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	mustFlushAndClose(t, sinkB)

	if got := aFS.writeCalls.Load(); got != 1 {
		t.Fatalf("aFS.writeCalls = %d, want 1 (ready/pending blocks must be discarded)", got)
	}
	gotA := readFileInFS(t, sfs, dir, mustDest(t, "bg04-close-a.part", sfs.LocalPathFlavor()))
	if !bytes.Equal(gotA, bytes.Repeat([]byte{'A'}, blk)) {
		t.Fatalf("bg04-close-a.part len=%d, want only block A (%d)", len(gotA), blk)
	}
	gotB := readFileInFS(t, sfs, dir, mustDest(t, "bg04-close-b.part", sfs.LocalPathFlavor()))
	if !bytes.Equal(gotB, payloadB) {
		t.Fatalf("bg04-close-b.part mismatch: len=%d want=%d", len(gotB), len(payloadB))
	}
	assertBudgetCounts(t, budget, 0, 3*blk)
	if budget.WaiterCount() != 0 || factoryA.MaxActiveBlockSize() != 0 || factoryB.MaxActiveBlockSize() != 0 {
		t.Fatalf("post-close state: waiters=%d maxA=%d maxB=%d",
			budget.WaiterCount(), factoryA.MaxActiveBlockSize(), factoryB.MaxActiveBlockSize())
	}
}

func runSetLimitShrinkThenGrowWakesWaiterDuringSlowWrite(t *testing.T) {
	defer goleak.VerifyNone(t)
	const blk = 16 << 10
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	aEntered, _, unlockA, aFS := newFirstWriteGateFS(sfs)
	defer unlockA()
	bFS := &hookedFS{ScopedRootFS: sfs}

	budget := mustNewBudget(t, 4*blk)
	factoryA := mustNewFactory(t, disk.FactoryConfig{FS: aFS, Clock: nil, Budget: budget, BlockSize: blk})
	factoryB := mustNewFactory(t, disk.FactoryConfig{FS: bFS, Clock: nil, Budget: budget, BlockSize: blk})
	sinkA := newTestDiskSink(t, factoryA, sfs, dir, "bg04-grow-a.part", 3*blk)
	sinkB := newTestDiskSink(t, factoryB, sfs, dir, "bg04-grow-b.part", blk)

	mustSubmitBlock(t, sinkA, 0, 'A', blk, "sinkA gate block")
	<-aEntered
	mustSubmitBlock(t, sinkA, blk, 'B', blk, "sinkA ready block 1")
	mustSubmitBlock(t, sinkA, 2*blk, 'C', blk, "sinkA ready block 2")
	assertBudgetCounts(t, budget, 3*blk, 3*blk)

	if err := budget.SetLimit(2 * blk); err != nil {
		t.Fatalf("SetLimit(2*blk): %v", err)
	}
	payloadB := bytes.Repeat([]byte{'G'}, blk)
	err := conc.RunWait(context.Background(), func(runCtx context.Context, n *conc.Nursery) error {
		defer unlockA()
		bErrCh := spawnSinkSubmit(t, n, runCtx, sinkB, 0, payloadB, budget, 1)
		if setErr := budget.SetLimit(3 * blk); setErr != nil {
			t.Fatalf("SetLimit(3*blk): %v", setErr)
		}
		assertNotReady(t, bErrCh, "sinkB blocked when grown limit equals cur")
		if got := budget.WaiterCount(); got != 1 {
			t.Fatalf("WaiterCount at limit==cur = %d, want 1", got)
		}
		if setErr := budget.SetLimit(4 * blk); setErr != nil {
			t.Fatalf("SetLimit(4*blk): %v", setErr)
		}
		awaitErrIs(t, bErrCh, nil, "sinkB immediately woken by SetLimit(4*blk)")
		if fErr := sinkB.FlushAndSync(runCtx); fErr != nil {
			t.Fatalf("sinkB.FlushAndSync while sinkA gated: %v", fErr)
		}
		if got := aFS.writeCalls.Load(); got != 1 {
			t.Fatalf("aFS.writeCalls while still gated = %d, want 1", got)
		}
		assertBudgetCounts(t, budget, 3*blk, 4*blk)
		unlockA()
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	mustFlushAndClose(t, sinkA)
	mustFlushAndClose(t, sinkB)

	wantA := append(bytes.Repeat([]byte{'A'}, blk), bytes.Repeat([]byte{'B'}, blk)...)
	wantA = append(wantA, bytes.Repeat([]byte{'C'}, blk)...)
	if got := readFileInFS(t, sfs, dir, mustDest(t, "bg04-grow-a.part", sfs.LocalPathFlavor())); !bytes.Equal(got, wantA) {
		t.Fatalf("bg04-grow-a.part mismatch: len=%d want=%d", len(got), len(wantA))
	}
	if got := readFileInFS(t, sfs, dir, mustDest(t, "bg04-grow-b.part", sfs.LocalPathFlavor())); !bytes.Equal(got, payloadB) {
		t.Fatalf("bg04-grow-b.part mismatch: len=%d want=%d", len(got), len(payloadB))
	}
	assertBudgetCounts(t, budget, 0, 4*blk)
	if budget.WaiterCount() != 0 || factoryA.MaxActiveBlockSize() != 0 || factoryB.MaxActiveBlockSize() != 0 {
		t.Fatalf("post-close state: waiters=%d maxA=%d maxB=%d",
			budget.WaiterCount(), factoryA.MaxActiveBlockSize(), factoryB.MaxActiveBlockSize())
	}
}

type pathGateFS struct {
	ports.ScopedRootFS
	target  string
	entered chan struct{}
	release chan struct{}
	entOnce sync.Once
	relOnce sync.Once
}

func newPathGateFS(base ports.ScopedRootFS, target string) *pathGateFS {
	return &pathGateFS{
		ScopedRootFS: base,
		target:       target,
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
	}
}

func (g *pathGateFS) unlock() {
	g.relOnce.Do(func() { close(g.release) })
}

func (g *pathGateFS) OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.RandomAccessFile, error) {
	raf, err := g.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	if dest.SlashPath() != g.target {
		return raf, nil
	}
	return &pathGateFile{gate: g, base: raf}, nil
}

func (g *pathGateFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	return g.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
}

type pathGateFile struct {
	gate *pathGateFS
	base ports.RandomAccessFile
}

func (f *pathGateFile) ReadAt(p []byte, off int64) (int, error) { return f.base.ReadAt(p, off) }
func (f *pathGateFile) Preallocate(size int64) error            { return f.base.Preallocate(size) }
func (f *pathGateFile) Sync() error                             { return f.base.Sync() }
func (f *pathGateFile) Size() (int64, error)                    { return f.base.Size() }
func (f *pathGateFile) Close() error                            { return f.base.Close() }

func (f *pathGateFile) WriteAt(p []byte, off int64) (int, error) {
	f.gate.entOnce.Do(func() {
		close(f.gate.entered)
		<-f.gate.release
	})
	return f.base.WriteAt(p, off)
}

func runReconfigureShrinkGrowInterleavedWithOldAndNewSinks(t *testing.T) {
	defer goleak.VerifyNone(t)
	const (
		k4  = 4 << 10
		k8  = 8 << 10
		k16 = 16 << 10
		k32 = 32 << 10
		k64 = 64 << 10
	)
	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	gfs := newPathGateFS(sfs, "bg04-old.part")
	defer gfs.unlock()

	budget := mustNewBudget(t, k64)
	factory := mustNewFactory(t, disk.FactoryConfig{FS: gfs, Clock: nil, Budget: budget, BlockSize: k16})
	sinkOld := newTestDiskSink(t, factory, sfs, dir, "bg04-old.part", k64)

	mustSubmitBlock(t, sinkOld, 0, 'O', k16, "sinkOld block 0")
	<-gfs.entered
	mustSubmitBlock(t, sinkOld, k16, 'P', k16, "sinkOld block 1")
	mustSubmitBlock(t, sinkOld, 2*k16, 'Q', k16, "sinkOld block 2")
	assertBudgetCounts(t, budget, 3*k16, 3*k16)

	if err := factory.Reconfigure(k8, k4); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Reconfigure(8K, 4K) below active 16K = %v, want ErrInvalidArgument", err)
	}
	assertFactoryState(t, factory, k64, k16, 4, k16)
	if err := factory.Reconfigure(k32, k4); err != nil {
		t.Fatalf("Reconfigure(32K, 4K): %v", err)
	}
	sinkNew := newTestDiskSink(t, factory, sfs, dir, "bg04-new.part", k64)
	assertFactoryState(t, factory, k32, k4, 8, k16)

	runReconfigurePhase1Gate(t, factory, budget, sinkOld, sinkNew, gfs)

	if err := sinkOld.Close(); err != nil {
		t.Fatalf("sinkOld.Close: %v", err)
	}
	assertFactoryState(t, factory, k64, k8, 8, k4)
	sinkThird := newTestDiskSink(t, factory, sfs, dir, "bg04-third.part", k64)
	assertFactoryState(t, factory, k64, k8, 8, k8)

	runReconfigureLinearizableChurn(t, factory, budget, sinkNew, sinkThird)

	if err := sinkThird.Close(); err != nil {
		t.Fatalf("sinkThird.Close: %v", err)
	}
	if got := factory.MaxActiveBlockSize(); got != k4 {
		t.Fatalf("MaxActiveBlockSize after closing 8K sink = %d, want %d", got, k4)
	}
	if got := factory.ActiveSinkCount(); got != 1 {
		t.Fatalf("ActiveSinkCount after closing 8K sink = %d, want 1", got)
	}
	if err := factory.Reconfigure(k4, k4); err != nil {
		t.Fatalf("Reconfigure(4K, 4K) after closing 8K sink: %v", err)
	}
	if err := sinkNew.Close(); err != nil {
		t.Fatalf("sinkNew.Close: %v", err)
	}
	if budget.InFlight() != 0 || budget.WaiterCount() != 0 || budget.PeakInFlight() > k64 {
		t.Fatalf("post-close budget: inFlight=%d waiters=%d peak=%d (maxLimit=%d)",
			budget.InFlight(), budget.WaiterCount(), budget.PeakInFlight(), k64)
	}
	if factory.MaxActiveBlockSize() != 0 || factory.ActiveSinkCount() != 0 {
		t.Fatalf("post-close factory: maxActive=%d active=%d", factory.MaxActiveBlockSize(), factory.ActiveSinkCount())
	}
}

func runReconfigurePhase1Gate(
	t *testing.T,
	factory *disk.SinkFactory,
	budget *disk.GlobalBufferBudget,
	sinkOld, sinkNew *disk.BufferedFileSink,
	gfs *pathGateFS,
) {
	t.Helper()
	const (
		k4  = 4 << 10
		k8  = 8 << 10
		k16 = 16 << 10
		k64 = 64 << 10
	)
	payloadNew := bytes.Repeat([]byte{'N'}, 2048)
	err := conc.RunWait(context.Background(), func(runCtx context.Context, n *conc.Nursery) error {
		defer gfs.unlock()
		wNew := spawnSinkSubmit(t, n, runCtx, sinkNew, 0, payloadNew, budget, 1)
		assertNotReady(t, wNew, "sinkNew blocked while sinkOld holds 48K > limit 32K")

		if recErr := factory.Reconfigure(k64, k8); recErr != nil {
			t.Fatalf("Reconfigure(64K, 8K): %v", recErr)
		}
		awaitErrIs(t, wNew, nil, "sinkNew woken immediately by Reconfigure grow")

		gotNew := make([]byte, len(payloadNew))
		rn, rErr := sinkNew.ReadAt(runCtx, gotNew, 0)
		if rErr != nil || rn != len(payloadNew) || !bytes.Equal(gotNew, payloadNew) {
			t.Fatalf("sinkNew.ReadAt = (n=%d err=%v match=%v), want exact payloadNew", rn, rErr, bytes.Equal(gotNew, payloadNew))
		}
		assertFactoryState(t, factory, k64, k8, 8, k16)
		assertBudgetCounts(t, budget, 3*k16, 3*k16+k4)

		gfs.unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait phase 1: %v", err)
	}
	if err := sinkOld.FlushAndSync(context.Background()); err != nil {
		t.Fatalf("sinkOld.FlushAndSync: %v", err)
	}
	gotOld := make([]byte, 3*k16)
	rn, err := sinkOld.ReadAt(context.Background(), gotOld, 0)
	wantOld := append(bytes.Repeat([]byte{'O'}, k16), bytes.Repeat([]byte{'P'}, k16)...)
	wantOld = append(wantOld, bytes.Repeat([]byte{'Q'}, k16)...)
	if err != nil || rn != len(wantOld) || !bytes.Equal(gotOld, wantOld) {
		t.Fatalf("sinkOld.ReadAt = (n=%d err=%v match=%v), want intact O/P/Q", rn, err, bytes.Equal(gotOld, wantOld))
	}
}

type slotGenState struct {
	started atomic.Int64
	done    atomic.Int64
}

func runReconfigureLinearizableChurn(
	t *testing.T,
	factory *disk.SinkFactory,
	budget *disk.GlobalBufferBudget,
	sinkA, sinkB *disk.BufferedFileSink,
) {
	t.Helper()
	const (
		slotBytes = 1024
		rounds    = 24
	)
	states := [2][4]slotGenState{}
	sinks := [2]*disk.BufferedFileSink{sinkA, sinkB}
	ctx := context.Background()
	seedLinearizableSlots(t, ctx, sinks[:], &states, slotBytes)

	stopReaders := make(chan struct{})
	err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		for sIdx, sk := range sinks {
			if goErr := n.Go(func(c context.Context) error {
				readLinearizableSlots(t, c, sk, &states[sIdx], slotBytes, stopReaders)
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		if goErr := n.Go(func(context.Context) error {
			churnReconfigureLoop(t, factory, budget, rounds*3)
			return nil
		}); goErr != nil {
			return goErr
		}
		return writeLinearizableSlots(t, runCtx, sinks[:], &states, slotBytes, rounds, stopReaders)
	})
	if err != nil {
		t.Fatalf("RunWait phase 2: %v", err)
	}
	for sIdx, sk := range sinks {
		verifyFinalSlots(t, ctx, sk, sIdx, slotBytes, byte(rounds+1))
	}
}

func seedLinearizableSlots(
	t *testing.T,
	ctx context.Context,
	sinks []*disk.BufferedFileSink,
	states *[2][4]slotGenState,
	slotBytes int,
) {
	t.Helper()
	for sIdx, sk := range sinks {
		for slot := range len(states[sIdx]) {
			states[sIdx][slot].started.Store(1)
			if err := sk.Submit(ctx, int64(slot*slotBytes), bytes.Repeat([]byte{1}, slotBytes)); err != nil {
				t.Fatalf("seed sink[%d] slot %d: %v", sIdx, slot, err)
			}
			states[sIdx][slot].done.Store(1)
		}
		if err := sk.Flush(ctx); err != nil {
			t.Fatalf("seed flush sink[%d]: %v", sIdx, err)
		}
	}
}

func churnReconfigureLoop(t *testing.T, factory *disk.SinkFactory, budget *disk.GlobalBufferBudget, iters int) {
	t.Helper()
	configs := [][2]int{{8 << 10, 4 << 10}, {32 << 10, 8 << 10}, {16 << 10, 4 << 10}, {64 << 10, 8 << 10}}
	for i := range iters {
		pair := configs[i%len(configs)]
		if recErr := factory.Reconfigure(int64(pair[0]), pair[1]); recErr != nil && !errors.Is(recErr, ports.ErrInvalidArgument) {
			t.Errorf("unexpected Reconfigure(%d, %d): %v", pair[0], pair[1], recErr)
		}
		if budget.InFlight() < 0 || budget.PeakInFlight() > 64<<10 {
			t.Errorf("budget invariant violated: inFlight=%d peak=%d", budget.InFlight(), budget.PeakInFlight())
		}
	}
}

func writeLinearizableSlots(
	t *testing.T,
	ctx context.Context,
	sinks []*disk.BufferedFileSink,
	states *[2][4]slotGenState,
	slotBytes, rounds int,
	stopReaders chan struct{},
) error {
	t.Helper()
	defer close(stopReaders)
	for r := range rounds {
		gen := int64(r + 2)
		payload := bytes.Repeat([]byte{byte(gen)}, slotBytes)
		for sIdx, sk := range sinks {
			for slot := range len(states[sIdx]) {
				states[sIdx][slot].started.Store(gen)
				if err := sk.Submit(ctx, int64(slot*slotBytes), payload); err != nil {
					t.Errorf("sink[%d] Submit gen=%d slot=%d: %v", sIdx, gen, slot, err)
					return nil
				}
				states[sIdx][slot].done.Store(gen)
			}
			switch r % 3 {
			case 0:
				if err := sk.Flush(ctx); err != nil {
					t.Errorf("sink[%d] Flush round=%d: %v", sIdx, r, err)
					return nil
				}
			case 1:
				if err := sk.FlushAndSync(ctx); err != nil {
					t.Errorf("sink[%d] FlushAndSync round=%d: %v", sIdx, r, err)
					return nil
				}
			}
		}
	}
	return nil
}

func readLinearizableSlots(
	t *testing.T,
	ctx context.Context,
	sk *disk.BufferedFileSink,
	states *[4]slotGenState,
	slotBytes int,
	stop <-chan struct{},
) {
	t.Helper()
	buf := make([]byte, slotBytes)
	var lastSeen [4]int64
	for {
		select {
		case <-stop:
			return
		default:
		}
		for slot := range len(states) {
			lo := states[slot].done.Load()
			n, err := sk.ReadAt(ctx, buf, int64(slot*slotBytes))
			hi := states[slot].started.Load()
			if err != nil || n != slotBytes {
				t.Errorf("ReadAt slot=%d: n=%d err=%v", slot, n, err)
				return
			}
			g := int64(buf[0])
			for i := 1; i < slotBytes; i++ {
				if int64(buf[i]) != g {
					t.Errorf("torn ReadAt slot=%d byte[%d]=%d want=%d", slot, i, buf[i], g)
					return
				}
			}
			if g < lo || g > hi || g < lastSeen[slot] {
				t.Errorf("non-linearizable ReadAt slot=%d: got=%d lo=%d hi=%d prev=%d", slot, g, lo, hi, lastSeen[slot])
				return
			}
			lastSeen[slot] = g
		}
	}
}

func verifyFinalSlots(t *testing.T, ctx context.Context, sk *disk.BufferedFileSink, sIdx, slotBytes int, wantGen byte) {
	t.Helper()
	if err := sk.FlushAndSync(ctx); err != nil {
		t.Fatalf("sink[%d] final FlushAndSync: %v", sIdx, err)
	}
	buf := make([]byte, 4*slotBytes)
	n, err := sk.ReadAt(ctx, buf, 0)
	want := bytes.Repeat([]byte{wantGen}, len(buf))
	if err != nil || n != len(buf) || !bytes.Equal(buf, want) {
		t.Fatalf("sink[%d] final ReadAt: n=%d err=%v match=%v", sIdx, n, err, bytes.Equal(buf, want))
	}
}
