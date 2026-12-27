package disk

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

func assertBudgetMuUnlocked(b *GlobalBufferBudget) {
	_ = b.Limit()
}

func assertFactoryCfgMuUnlocked(f *SinkFactory) int {
	block := f.BlockSize()
	_ = f.QueueDepth()
	_ = f.MaxActiveBlockSize()
	return block
}

func TestGlobalBufferBudget_SetLimitFlushTriggerGating(t *testing.T) {
	defer goleak.VerifyNone(t)

	b, err := NewGlobalBufferBudget(1000)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	var flushCalls atomic.Int64
	id := b.registerFlusher(func() {
		assertBudgetMuUnlocked(b)
		flushCalls.Add(1)
	})
	defer b.unregisterFlusher(id)

	ctx := context.Background()
	if err := b.Acquire(ctx, 400); err != nil {
		t.Fatalf("Acquire(400): %v", err)
	}

	if err := b.SetLimit(1000); err != nil {
		t.Fatalf("SetLimit(1000): %v", err)
	}
	if err := b.SetLimit(400); err != nil {
		t.Fatalf("SetLimit(400): %v", err)
	}
	if got := flushCalls.Load(); got != 0 {
		t.Fatalf("flushCalls = %d, want 0 when cur <= limit and no waiters", got)
	}

	if err := b.SetLimit(300); err != nil {
		t.Fatalf("SetLimit(300): %v", err)
	}
	if got := flushCalls.Load(); got != 1 {
		t.Fatalf("flushCalls = %d, want 1 when cur > limit", got)
	}

	mustSetLimit(t, b, 1000)
	err = conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		assertShrinkFlushWithQueuedWaiter(t, ctx, n, b, &flushCalls)
		return nil
	})
	if err != nil {
		t.Fatalf("nursery: %v", err)
	}
	b.Release(400)
}

func assertShrinkFlushWithQueuedWaiter(
	t *testing.T,
	ctx context.Context,
	n *conc.Nursery,
	b *GlobalBufferBudget,
	flushCalls *atomic.Int64,
) {
	t.Helper()
	wCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	wDone := make(chan error, 1)
	if goErr := n.Go(func(context.Context) error {
		wDone <- b.Acquire(wCtx, 700)
		return nil
	}); goErr != nil {
		t.Fatalf("nursery.Go: %v", goErr)
	}
	deadline := time.Now().Add(2 * time.Second)
	for b.WaiterCount() < 1 || flushCalls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for waiter enqueue and initial flush (waiters=%d flushes=%d)",
				b.WaiterCount(), flushCalls.Load())
		}
		tm := time.NewTimer(time.Millisecond)
		<-tm.C
	}

	if setErr := b.SetLimit(600); !errors.Is(setErr, ports.ErrInvalidArgument) {
		t.Fatalf("SetLimit(600) = %v, want ErrInvalidArgument", setErr)
	}
	if got := flushCalls.Load(); got != 2 {
		t.Fatalf("flushCalls after rejected shrink = %d, want 2", got)
	}

	mustSetLimit(t, b, 800)
	if got := flushCalls.Load(); got != 3 {
		t.Fatalf("flushCalls after shrink with waiter = %d, want 3", got)
	}
	cancel()
	if wErr := <-wDone; !errors.Is(wErr, context.Canceled) {
		t.Fatalf("canceled waiter = %v, want context.Canceled", wErr)
	}
}

func mustSetLimit(t *testing.T, b *GlobalBufferBudget, limit int64) {
	t.Helper()
	if err := b.SetLimit(limit); err != nil {
		t.Fatalf("SetLimit(%d): %v", limit, err)
	}
}

func TestSinkFactory_ReconfigureFlusherRunsOutsideCfgMu(t *testing.T) {
	defer goleak.VerifyNone(t)

	b, err := NewGlobalBufferBudget(16 << 10)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	f, err := NewSinkFactory(FactoryConfig{FS: osfs.NewScopedFS(), Budget: b, BlockSize: 4 << 10})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	var flushCalls atomic.Int64
	var observedBlock atomic.Int64
	id := b.registerFlusher(func() {
		observedBlock.Store(int64(assertFactoryCfgMuUnlocked(f)))
		flushCalls.Add(1)
	})
	defer b.unregisterFlusher(id)

	if err := b.Acquire(context.Background(), 12<<10); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer b.Release(12 << 10)

	if err := f.Reconfigure(8<<10, 2<<10); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if got := flushCalls.Load(); got != 1 {
		t.Fatalf("flushCalls = %d, want 1", got)
	}
	if got := observedBlock.Load(); got != 2<<10 {
		t.Fatalf("flusher observed BlockSize = %d, want %d", got, 2<<10)
	}
}

func TestSinkFactory_ActiveBlockSizesMapCleanupAndUnderflowSafe(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero SinkFactory
	zero.recordSinkClosed(4096)

	sfs := osfs.NewScopedFS()
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	d1, err := pathalg.ParseLocalRootedDestFor("a.part", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(a): %v", err)
	}
	d2, err := pathalg.ParseLocalRootedDestFor("b.part", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(b): %v", err)
	}

	b, err := NewGlobalBufferBudget(32 << 10)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	f, err := NewSinkFactory(FactoryConfig{FS: sfs, Budget: b, BlockSize: 8 << 10})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	s1, err := f.OpenSink(context.Background(), ports.DiskSinkConfig{Dir: dir, Dest: d1})
	if err != nil {
		t.Fatalf("OpenSink(a): %v", err)
	}
	s2, err := f.OpenSink(context.Background(), ports.DiskSinkConfig{Dir: dir, Dest: d2})
	if err != nil {
		_ = s1.Close()
		t.Fatalf("OpenSink(b): %v", err)
	}

	f.cfgMu.RLock()
	if len(f.activeBlockSizes) != 1 || f.activeBlockSizes[8<<10] != 2 {
		f.cfgMu.RUnlock()
		t.Fatalf("activeBlockSizes = %v, want {8192:2}", f.activeBlockSizes)
	}
	f.cfgMu.RUnlock()

	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close: %v", err)
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("s2.Close: %v", err)
	}
	f.recordSinkClosed(8 << 10)

	f.cfgMu.RLock()
	defer f.cfgMu.RUnlock()
	if len(f.activeBlockSizes) != 0 {
		t.Fatalf("activeBlockSizes after close = %v, want empty", f.activeBlockSizes)
	}
}

func TestMoveOverlapsToReadyLocked_TracksCompactedSkipIdx(t *testing.T) {
	pool, err := NewBlockPool(64)
	if err != nil {
		t.Fatalf("NewBlockPool: %v", err)
	}
	mkEntry := func(offset int64, data string) pendingEntry {
		b := pool.Get()
		b.Append([]byte(data))
		return pendingEntry{offset: offset, block: b}
	}
	s := &BufferedFileSink{
		pending: []pendingEntry{
			mkEntry(100, "aaaa"),
			mkEntry(200, "bbbb"),
			mkEntry(96, "cccc"),
			mkEntry(300, "dddd"),
		},
	}

	moved, newSkipIdx := s.moveOverlapsToReadyLocked(100, 108, 2)
	if !moved {
		t.Fatal("expected overlap at offset 100 to move")
	}
	if newSkipIdx != 1 {
		t.Fatalf("newSkipIdx = %d, want 1", newSkipIdx)
	}
	if len(s.pending) != 3 || s.pending[newSkipIdx].offset != 96 {
		t.Fatalf("compacted pending mismatch: len=%d entry=%+v", len(s.pending), s.pending[newSkipIdx])
	}
	if s.readyChunks != 1 {
		t.Fatalf("readyChunks = %d, want 1", s.readyChunks)
	}
}
