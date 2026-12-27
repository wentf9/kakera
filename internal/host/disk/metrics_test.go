package disk_test

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
)

func TestDiskMetrics_HistogramBucketsCumulativeCountsAndBytes(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	clk := newManualClock()

	durations := []time.Duration{
		200 * time.Microsecond,
		1 * time.Millisecond,
		10 * time.Millisecond,
		250 * time.Millisecond,
		2500 * time.Millisecond,
		4 * time.Second,
	}
	var idx atomic.Int64
	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			i := int(idx.Add(1) - 1)
			if i < len(durations) {
				clk.Advance(durations[i])
			}
			return base.WriteAt(p, off)
		},
	}

	budget, err := disk.NewGlobalBufferBudget(1 << 20)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	factory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        hfs,
		Clock:     clk,
		Budget:    budget,
		BlockSize: 4096,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	dir := mustTempLocalDir(t)
	dest := mustDest(t, "metrics-hist.part", sfs.LocalPathFlavor())
	sink, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:  dir,
		Dest: dest,
	})
	if err != nil {
		t.Fatalf("OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	block := make([]byte, 4096)
	for i := range durations {
		if err := sink.Submit(context.Background(), int64(i)*4096, block); err != nil {
			t.Fatalf("Submit[%d]: %v", i, err)
		}
	}
	if err := sink.FlushAndSync(context.Background()); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}

	snap := factory.MetricsSnapshot()
	if snap.WritesTotal != uint64(len(durations)) {
		t.Fatalf("WritesTotal = %d, want %d", snap.WritesTotal, len(durations))
	}
	wantBytes := uint64(len(durations) * 4096)
	if snap.BytesWrittenTotal != wantBytes {
		t.Errorf("BytesWrittenTotal = %d, want %d", snap.BytesWrittenTotal, wantBytes)
	}
	if snap.WriteErrorsTotal != 0 {
		t.Errorf("WriteErrorsTotal = %d, want 0", snap.WriteErrorsTotal)
	}

	wantSumSec := (200*time.Microsecond + time.Millisecond + 10*time.Millisecond +
		250*time.Millisecond + 2500*time.Millisecond + 4*time.Second).Seconds()
	if math.Abs(snap.WriteLatencySumSeconds-wantSumSec) > 1e-9 {
		t.Errorf("WriteLatencySumSeconds = %.9f, want %.9f", snap.WriteLatencySumSeconds, wantSumSec)
	}

	wantBounds := []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5}
	if len(snap.LatencyBucketBoundsSeconds) != len(wantBounds) || len(snap.LatencyBucketCounts) != len(wantBounds) {
		t.Fatalf("bucket lengths = (%d, %d), want %d", len(snap.LatencyBucketBoundsSeconds), len(snap.LatencyBucketCounts), len(wantBounds))
	}
	wantCounts := []uint64{1, 2, 2, 2, 3, 3, 3, 3, 4, 4, 4, 5}
	for i := range wantBounds {
		if snap.LatencyBucketBoundsSeconds[i] != wantBounds[i] {
			t.Errorf("bound[%d] = %v, want %v", i, snap.LatencyBucketBoundsSeconds[i], wantBounds[i])
		}
		if snap.LatencyBucketCounts[i] != wantCounts[i] {
			t.Errorf("bucket[%d] (le=%v) = %d, want %d", i, wantBounds[i], snap.LatencyBucketCounts[i], wantCounts[i])
		}
	}

	if snap.BufferLimitBytes != 1<<20 {
		t.Errorf("BufferLimitBytes = %d, want %d", snap.BufferLimitBytes, 1<<20)
	}
	if snap.BufferPeakBytes < 4096 {
		t.Errorf("BufferPeakBytes = %d, want >= 4096", snap.BufferPeakBytes)
	}
	if snap.BufferInFlightBytes != 0 || snap.BufferWaiters != 0 {
		t.Errorf("post-flush buffer state = (inFlight=%d, waiters=%d), want (0, 0)", snap.BufferInFlightBytes, snap.BufferWaiters)
	}
}

func TestDiskMetrics_WriteErrorsAndBufferWatermarks(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	clk := newManualClock()

	unblockWrite := make(chan struct{})
	writeEntered := make(chan struct{}, 1)
	failNext := atomic.Bool{}
	ioErr := errors.New("simulated EIO")

	hfs := &hookedFS{
		ScopedRootFS: sfs,
		onWriteAt: func(base ports.RandomAccessFile, p []byte, off int64) (int, error) {
			if failNext.Load() {
				clk.Advance(5 * time.Millisecond)
				return 0, ioErr
			}
			select {
			case writeEntered <- struct{}{}:
			default:
			}
			<-unblockWrite
			clk.Advance(2 * time.Millisecond)
			return base.WriteAt(p, off)
		},
	}

	const blockSize = 4096
	budget, err := disk.NewGlobalBufferBudget(2 * blockSize)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	factory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        hfs,
		Clock:     clk,
		Budget:    budget,
		BlockSize: blockSize,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	dir := mustTempLocalDir(t)
	sink1, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:  dir,
		Dest: mustDest(t, "watermark.part", sfs.LocalPathFlavor()),
	})
	if err != nil {
		t.Fatalf("OpenSink sink1: %v", err)
	}
	defer func() { _ = sink1.Close() }()

	blk := make([]byte, blockSize)
	if err := sink1.Submit(context.Background(), 0, blk); err != nil {
		t.Fatalf("Submit 0: %v", err)
	}
	<-writeEntered
	if err := sink1.Submit(context.Background(), blockSize, blk); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}

	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(ctx context.Context) error {
			return sink1.Submit(ctx, 2*blockSize, blk)
		}); goErr != nil {
			return goErr
		}
		waitUntil(t, 2*time.Second, "budget waiter visible in MetricsSnapshot", func() bool {
			return factory.MetricsSnapshot().BufferWaiters >= 1
		})
		snap := factory.MetricsSnapshot()
		if snap.BufferInFlightBytes != 2*blockSize || snap.BufferPeakBytes != 2*blockSize || snap.BufferLimitBytes != 2*blockSize {
			t.Errorf("under-pressure watermarks = %+v", snap)
		}
		close(unblockWrite)
		return nil
	})
	if err != nil {
		t.Fatalf("backpressure submit failed: %v", err)
	}
	if err := sink1.FlushAndSync(context.Background()); err != nil {
		t.Fatalf("FlushAndSync sink1: %v", err)
	}

	failNext.Store(true)
	sink2, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:  dir,
		Dest: mustDest(t, "err.part", sfs.LocalPathFlavor()),
	})
	if err != nil {
		t.Fatalf("OpenSink sink2: %v", err)
	}
	defer func() { _ = sink2.Close() }()

	_ = sink2.Submit(context.Background(), 0, blk)
	flushErr := sink2.FlushAndSync(context.Background())
	if !errors.Is(flushErr, ioErr) {
		t.Fatalf("sink2 FlushAndSync err = %v, want %v", flushErr, ioErr)
	}

	snap := factory.MetricsSnapshot()
	if snap.WritesTotal != 4 {
		t.Errorf("WritesTotal = %d, want 4", snap.WritesTotal)
	}
	if snap.WriteErrorsTotal != 1 {
		t.Errorf("WriteErrorsTotal = %d, want 1", snap.WriteErrorsTotal)
	}
	if snap.BytesWrittenTotal != 3*blockSize {
		t.Errorf("BytesWrittenTotal = %d, want %d", snap.BytesWrittenTotal, 3*blockSize)
	}
}

func writeBlocksAndFlush(ctx context.Context, s ports.DiskSink, payload []byte, count int) error {
	for i := range count {
		if err := s.Submit(ctx, int64(i)*int64(len(payload)), payload); err != nil {
			return err
		}
	}
	return s.FlushAndSync(ctx)
}

func assertMonotonicSnapshots(factory *disk.SinkFactory, samples int) error {
	for range samples {
		snap := factory.MetricsSnapshot()
		for i := 1; i < len(snap.LatencyBucketCounts); i++ {
			if snap.LatencyBucketCounts[i] < snap.LatencyBucketCounts[i-1] {
				return errors.New("non-monotonic cumulative histogram bucket")
			}
		}
		if snap.LatencyBucketCounts[len(snap.LatencyBucketCounts)-1] > snap.WritesTotal {
			return errors.New("histogram bucket exceeded WritesTotal")
		}
	}
	return nil
}

func TestDiskMetrics_ConcurrentMultiSinkRaceAndZeroFactory(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroFactory disk.SinkFactory
	zeroSnap := zeroFactory.MetricsSnapshot()
	if len(zeroSnap.LatencyBucketBoundsSeconds) == 0 ||
		len(zeroSnap.LatencyBucketBoundsSeconds) != len(zeroSnap.LatencyBucketCounts) ||
		zeroSnap.WritesTotal != 0 {
		t.Fatalf("zero factory MetricsSnapshot = %+v", zeroSnap)
	}

	sfs := osfs.NewScopedFS()
	factory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        sfs,
		BlockSize: 4096,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	dir := mustTempLocalDir(t)
	s1, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:  dir,
		Dest: mustDest(t, "conc-1.part", sfs.LocalPathFlavor()),
	})
	if err != nil {
		t.Fatalf("OpenSink s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:  dir,
		Dest: mustDest(t, "conc-2.part", sfs.LocalPathFlavor()),
	})
	if err != nil {
		t.Fatalf("OpenSink s2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	payload := make([]byte, 4096)
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(ctx context.Context) error { return writeBlocksAndFlush(ctx, s1, payload, 32) }); goErr != nil {
			return goErr
		}
		if goErr := n.Go(func(ctx context.Context) error { return writeBlocksAndFlush(ctx, s2, payload, 32) }); goErr != nil {
			return goErr
		}
		return n.Go(func(_ context.Context) error { return assertMonotonicSnapshots(factory, 64) })
	})
	if err != nil {
		t.Fatalf("concurrent metrics stress: %v", err)
	}

	finalSnap := factory.MetricsSnapshot()
	if finalSnap.WritesTotal != 64 || finalSnap.BytesWrittenTotal != 64*4096 || finalSnap.WriteErrorsTotal != 0 {
		t.Fatalf("final snapshot mismatch: %+v", finalSnap)
	}
}
