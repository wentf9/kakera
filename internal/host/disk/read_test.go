package disk_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
	"go.uber.org/goleak"
)

func TestBufferedFileSink_ReadAtSelectivelyFlushesAndSizeTracksPending(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "bt-readable.part", sfs.LocalPathFlavor())

	clk := newManualClock()
	sf, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           sfs,
		Clock:        clk,
		BlockSize:    512 << 10,
		FlushTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	ctx := context.Background()
	rawSink, err := sf.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: 2 << 20,
	})
	if err != nil {
		t.Fatalf("OpenSink: %v", err)
	}
	sink, ok := rawSink.(ports.ReadableDiskSink)
	if !ok {
		_ = rawSink.Close()
		t.Fatal("BufferedFileSink must implement ports.ReadableDiskSink")
	}
	defer func() { _ = sink.Close() }()

	chunkA := bytes.Repeat([]byte{0xA1}, 64<<10)
	chunkB := bytes.Repeat([]byte{0xB2}, 64<<10)
	const offB = int64(1 << 20)

	if err := sink.Submit(ctx, 0, chunkA); err != nil {
		t.Fatalf("Submit(chunkA): %v", err)
	}
	if err := sink.Submit(ctx, offB, chunkB); err != nil {
		t.Fatalf("Submit(chunkB): %v", err)
	}

	sz, err := sink.Size(ctx)
	if err != nil {
		t.Fatalf("Size: %v", err)
	}
	if wantSz := offB + int64(len(chunkB)); sz != wantSz {
		t.Fatalf("Size() = %d, want %d", sz, wantSz)
	}

	gotA := make([]byte, len(chunkA))
	n, err := sink.ReadAt(ctx, gotA, 0)
	if err != nil || n != len(chunkA) {
		t.Fatalf("ReadAt(chunkA) = (%d, %v), want (%d, nil)", n, err, len(chunkA))
	}
	if !bytes.Equal(gotA, chunkA) {
		t.Fatal("ReadAt(chunkA) data mismatch")
	}
	snap1 := sf.MetricsSnapshot()
	if snap1.WritesTotal != 1 || snap1.BytesWrittenTotal != uint64(len(chunkA)) {
		t.Fatalf("after selective ReadAt(chunkA): WritesTotal=%d BytesWrittenTotal=%d, want (1, %d)",
			snap1.WritesTotal, snap1.BytesWrittenTotal, len(chunkA))
	}

	gotA2 := make([]byte, len(chunkA))
	if n2, err := sink.ReadAt(ctx, gotA2, 0); err != nil || n2 != len(chunkA) || !bytes.Equal(gotA2, chunkA) {
		t.Fatalf("second ReadAt(chunkA) = (%d, %v)", n2, err)
	}
	if snap2 := sf.MetricsSnapshot(); snap2.WritesTotal != 1 {
		t.Fatalf("non-overlapping ReadAt unexpectedly triggered flush: WritesTotal=%d, want 1", snap2.WritesTotal)
	}

	if err := sink.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	snap3 := sf.MetricsSnapshot()
	if snap3.WritesTotal != 2 || snap3.BytesWrittenTotal != uint64(len(chunkA)+len(chunkB)) {
		t.Fatalf("after Flush: WritesTotal=%d BytesWrittenTotal=%d, want (2, %d)",
			snap3.WritesTotal, snap3.BytesWrittenTotal, len(chunkA)+len(chunkB))
	}
	gotB := make([]byte, len(chunkB))
	if nB, err := sink.ReadAt(ctx, gotB, offB); err != nil || nB != len(chunkB) || !bytes.Equal(gotB, chunkB) {
		t.Fatalf("ReadAt(chunkB) = (%d, %v)", nB, err)
	}

	tail := make([]byte, 16)
	if _, err := sink.ReadAt(ctx, tail, offB+int64(len(chunkB))+4096); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt past EOF err = %v, want io.EOF", err)
	}

	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if sf.ActiveSinkCount() != 0 || sf.Budget().InFlight() != 0 {
		t.Fatalf("after Close: ActiveSinkCount=%d InFlight=%d, want (0, 0)", sf.ActiveSinkCount(), sf.Budget().InFlight())
	}
}

func TestBufferedFileSink_ConcurrentWriteAndReadAtLinearizable(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "bt-concurrent.part", sfs.LocalPathFlavor())

	sf, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        sfs,
		Clock:     realTestClock{},
		BlockSize: 64 << 10,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	const (
		numPieces = 16
		pieceLen  = 32 << 10
		halfLen   = pieceLen / 2
	)
	payload := make([]byte, numPieces*pieceLen)
	for i := range payload {
		payload[i] = byte((i*37 + 11) & 0xff)
	}

	ctx := context.Background()
	sink, err := sf.OpenBufferedSink(ctx, ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: int64(len(payload)),
	})
	if err != nil {
		t.Fatalf("OpenBufferedSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	if err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for p := range numPieces {
			pi := p
			base := int64(pi * pieceLen)
			want := payload[pi*pieceLen : (pi+1)*pieceLen]
			if gErr := n.Go(func(gCtx context.Context) error {
				return submitAndReadBackPiece(gCtx, sink, base, want, halfLen)
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("concurrent Submit+ReadAt: %v", err)
	}

	snap := sf.MetricsSnapshot()
	if snap.WritesTotal == 0 || snap.BytesWrittenTotal < uint64(len(payload)) || snap.BufferPeakBytes <= 0 {
		t.Fatalf("unexpected DiskMetricsSnapshot after concurrent writes: %+v", snap)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if sf.Budget().InFlight() != 0 {
		t.Fatalf("InFlight after Close = %d, want 0", sf.Budget().InFlight())
	}
}

func submitAndReadBackPiece(ctx context.Context, sink *disk.BufferedFileSink, base int64, want []byte, halfLen int) error {
	if err := sink.Submit(ctx, base, want[:halfLen]); err != nil {
		return err
	}
	if err := sink.Submit(ctx, base+int64(halfLen), want[halfLen:]); err != nil {
		return err
	}
	got := make([]byte, len(want))
	nr, err := sink.ReadAt(ctx, got, base)
	if err != nil || nr != len(want) {
		return errors.New("concurrent ReadAt failed")
	}
	if !bytes.Equal(got, want) {
		return errors.New("concurrent ReadAt data mismatch")
	}
	return nil
}

func TestBufferedFileSink_ReadAtFlushSizeFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero disk.BufferedFileSink
	ctx := context.Background()
	if err := zero.Flush(ctx); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero.Flush = %v, want ErrInvalidArgument", err)
	}
	if _, err := zero.ReadAt(ctx, make([]byte, 4), 0); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero.ReadAt = %v, want ErrInvalidArgument", err)
	}
	if _, err := zero.Size(ctx); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero.Size = %v, want ErrInvalidArgument", err)
	}

	sfs := osfs.NewScopedFS()
	dir := mustTempLocalDir(t)
	dest := mustDest(t, "failclosed.part", sfs.LocalPathFlavor())
	sf, err := disk.NewSinkFactory(disk.FactoryConfig{FS: sfs, Clock: realTestClock{}})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	sink, err := sf.OpenBufferedSink(ctx, ports.DiskSinkConfig{Dir: dir, Dest: dest, TotalLength: 1024})
	if err != nil {
		t.Fatalf("OpenBufferedSink: %v", err)
	}
	if _, err := sink.ReadAt(ctx, make([]byte, 4), -1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("negative ReadAt err = %v, want ErrInvalidArgument", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sink.Flush(ctx); !errors.Is(err, ports.ErrSinkClosed) {
		t.Fatalf("closed.Flush = %v, want ErrSinkClosed", err)
	}
	if _, err := sink.ReadAt(ctx, make([]byte, 4), 0); !errors.Is(err, ports.ErrSinkClosed) {
		t.Fatalf("closed.ReadAt = %v, want ErrSinkClosed", err)
	}
	if _, err := sink.Size(ctx); !errors.Is(err, ports.ErrSinkClosed) {
		t.Fatalf("closed.Size = %v, want ErrSinkClosed", err)
	}
}
