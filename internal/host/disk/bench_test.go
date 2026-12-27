package disk_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/disk"
)

const (
	benchKiB = 1 << 10
	benchMiB = 1 << 20
)

func BenchmarkDiskSinkThroughput64Conns(b *testing.B) {
	const (
		workers    = 64
		perWorker  = 1 * benchMiB
		totalBytes = workers * perWorker
		readChunk  = 64 * benchKiB
	)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(b)
	budget, err := disk.NewGlobalBufferBudget(disk.DefaultGlobalBufferBudgetBytes)
	if err != nil {
		b.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	factory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        sfs,
		Budget:    budget,
		BlockSize: disk.DefaultBlockSize,
	})
	if err != nil {
		b.Fatalf("NewSinkFactory: %v", err)
	}

	dest := mustDest(b, "bench-64conns.part", sfs.LocalPathFlavor())
	sink, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: totalBytes,
		Preallocate: true,
	})
	if err != nil {
		b.Fatalf("OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	chunk := tck.DeterministicPayload(7, readChunk)

	warmMultiWorkerSinkPool(b, sink, workers, perWorker, readChunk, chunk)
	budget.ResetPeak()

	b.SetBytes(totalBytes)
	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		if err := run64WorkerPass(context.Background(), sink, workers, perWorker, readChunk, chunk); err != nil {
			b.Fatalf("benchmark pass: %v", err)
		}
		if err := sink.FlushAndSync(context.Background()); err != nil {
			b.Fatalf("FlushAndSync: %v", err)
		}
	}

	b.StopTimer()
	if peak := budget.PeakInFlight(); peak > budget.Limit() {
		b.Fatalf("PeakInFlight() = %d > Limit() = %d", peak, budget.Limit())
	}
	b.ReportMetric(float64(budget.PeakInFlight())/benchMiB, "peak-MiB")
}

func BenchmarkDiskSinkCoalescedSingleStream(b *testing.B) {
	const (
		totalBytes = 32 * benchMiB
		readChunk  = 64 * benchKiB
	)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(b)
	factory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        sfs,
		BlockSize: disk.DefaultBlockSize,
	})
	if err != nil {
		b.Fatalf("NewSinkFactory: %v", err)
	}

	dest := mustDest(b, fmt.Sprintf("bench-single-%d.part", b.N), sfs.LocalPathFlavor())
	sink, err := factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: totalBytes,
		Preallocate: true,
	})
	if err != nil {
		b.Fatalf("OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	chunk := tck.DeterministicPayload(13, readChunk)

	warmSingleStreamSinkPool(b, sink, totalBytes, readChunk, chunk)

	b.SetBytes(totalBytes)
	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		for off := int64(0); off < totalBytes; off += readChunk {
			if err := sink.Submit(context.Background(), off, chunk); err != nil {
				b.Fatalf("Submit: %v", err)
			}
		}
		if err := sink.FlushAndSync(context.Background()); err != nil {
			b.Fatalf("FlushAndSync: %v", err)
		}
	}
}

func warmMultiWorkerSinkPool(b *testing.B, sink ports.DiskSink, workers int, perWorker, readChunk int64, chunk []byte) {
	b.Helper()
	if err := run64WorkerPass(context.Background(), sink, workers, perWorker, readChunk, chunk); err != nil {
		b.Fatalf("warmup pass: %v", err)
	}
	if err := sink.FlushAndSync(context.Background()); err != nil {
		b.Fatalf("warmup FlushAndSync: %v", err)
	}
}

func warmSingleStreamSinkPool(b *testing.B, sink ports.DiskSink, totalBytes, readChunk int64, chunk []byte) {
	b.Helper()
	for off := int64(0); off < totalBytes; off += readChunk {
		if err := sink.Submit(context.Background(), off, chunk); err != nil {
			b.Fatalf("warmup Submit: %v", err)
		}
	}
	if err := sink.FlushAndSync(context.Background()); err != nil {
		b.Fatalf("warmup FlushAndSync: %v", err)
	}
}

func run64WorkerPass(
	ctx context.Context,
	sink ports.DiskSink,
	workers int,
	perWorker int64,
	readChunk int64,
	chunk []byte,
) error {
	return conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		for w := range workers {
			baseOff := int64(w) * perWorker
			if goErr := n.Go(func(workerCtx context.Context) error {
				for pos := int64(0); pos < perWorker; pos += readChunk {
					if subErr := sink.Submit(workerCtx, baseOff+pos, chunk); subErr != nil {
						return subErr
					}
				}
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
}
