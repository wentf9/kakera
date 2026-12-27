package tck

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

func RunReadableDiskSinkSuite(t *testing.T, factory DiskSinkFactoryFixture) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: DiskSinkFactoryFixture.NewCase is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, DiskSinkFactoryFixture)
	}{
		{"ReadAfterWriteAndSize", readableSinkReadAfterWriteAndSize},
		{"FlushWithoutFsyncAndConcurrentReadAt", readableSinkFlushAndConcurrentReadAt},
		{"ClosedAndCanceledRejectReadableOps", readableSinkClosedAndCanceled},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func sinkReadableExtensionIfSupported(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	dest := mustDest(t, "sink/readable-probe.part", c.FS.LocalPathFlavor())
	raw, err := c.Factory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         c.Dir,
		Dest:        dest,
		TotalLength: 16384,
	})
	if err != nil {
		t.Fatalf("tck: OpenSink(readable probe): %v", err)
	}
	readable, ok := raw.(ports.ReadableDiskSink)
	if !ok {
		_ = raw.Close()
		return
	}
	defer func() { _ = readable.Close() }()
	exerciseReadableSinkReadAfterWrite(t, ctx, readable)
}

func openReadableSink(t *testing.T, c DiskSinkCase, name string, total int64) ports.ReadableDiskSink {
	t.Helper()
	dest := mustDest(t, name, c.FS.LocalPathFlavor())
	raw, err := c.Factory.OpenSink(context.Background(), ports.DiskSinkConfig{
		Dir:         c.Dir,
		Dest:        dest,
		TotalLength: total,
	})
	if err != nil {
		t.Fatalf("tck: OpenSink(%s): %v", name, err)
	}
	readable, ok := raw.(ports.ReadableDiskSink)
	if !ok {
		_ = raw.Close()
		t.Fatalf("tck: DiskSink %T does not implement ports.ReadableDiskSink", raw)
	}
	return readable
}

func readableSinkReadAfterWriteAndSize(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	sink := openReadableSink(t, c, "readable/raw.part", 16384)
	defer func() { _ = sink.Close() }()
	exerciseReadableSinkReadAfterWrite(t, ctx, sink)
}

func exerciseReadableSinkReadAfterWrite(t *testing.T, ctx context.Context, sink ports.ReadableDiskSink) {
	t.Helper()
	chunkA := DeterministicPayload(101, 4096)
	chunkB := DeterministicPayload(202, 4096)
	const offB int64 = 12288

	if err := sink.Submit(ctx, 0, chunkA); err != nil {
		t.Fatalf("tck: Submit(chunkA): %v", err)
	}
	if err := sink.Submit(ctx, offB, chunkB); err != nil {
		t.Fatalf("tck: Submit(chunkB): %v", err)
	}

	sz, err := sink.Size(ctx)
	if err != nil {
		t.Fatalf("tck: ReadableDiskSink.Size: %v", err)
	}
	if want := offB + int64(len(chunkB)); sz != want {
		t.Errorf("tck: ReadableDiskSink.Size() = %d, want %d", sz, want)
	}

	gotA := make([]byte, len(chunkA))
	n, err := sink.ReadAt(ctx, gotA, 0)
	if err != nil || n != len(chunkA) || !bytes.Equal(gotA, chunkA) {
		t.Fatalf("tck: ReadAt(chunkA) = (%d, %v, match=%v), want (%d, nil, true)", n, err, bytes.Equal(gotA, chunkA), len(chunkA))
	}

	if err := sink.Flush(ctx); err != nil {
		t.Fatalf("tck: ReadableDiskSink.Flush: %v", err)
	}

	gotB := make([]byte, len(chunkB))
	n, err = sink.ReadAt(ctx, gotB, offB)
	if err != nil || n != len(chunkB) || !bytes.Equal(gotB, chunkB) {
		t.Fatalf("tck: ReadAt(chunkB) = (%d, %v, match=%v), want (%d, nil, true)", n, err, bytes.Equal(gotB, chunkB), len(chunkB))
	}

	if _, err := sink.ReadAt(ctx, make([]byte, 8), -1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Errorf("tck: ReadAt(negative offset) = %v, want ErrInvalidArgument", err)
	}
	if _, err := sink.ReadAt(ctx, make([]byte, 16), offB+int64(len(chunkB))+4096); !errors.Is(err, io.EOF) {
		t.Errorf("tck: ReadAt(past EOF) = %v, want io.EOF", err)
	}
}

func readableSinkFlushAndConcurrentReadAt(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	const (
		parts   = 4
		partLen = 4096
		total   = parts * partLen
	)
	payload := DeterministicPayload(303, total)
	sink := openReadableSink(t, c, "readable/concurrent.part", total)
	defer func() { _ = sink.Close() }()

	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for i := range parts {
			idx := i
			if goErr := n.Go(func(childCtx context.Context) error {
				off := int64(idx * partLen)
				want := payload[idx*partLen : (idx+1)*partLen]
				if sErr := sink.Submit(childCtx, off, want); sErr != nil {
					return sErr
				}
				got := make([]byte, partLen)
				nr, rErr := sink.ReadAt(childCtx, got, off)
				if rErr != nil || nr != partLen || !bytes.Equal(got, want) {
					return errors.New("tck: concurrent Submit+ReadAt mismatch")
				}
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tck: concurrent ReadableDiskSink: %v", err)
	}
	if err := sink.Flush(ctx); err != nil {
		t.Fatalf("tck: ReadableDiskSink.Flush: %v", err)
	}
	sz, err := sink.Size(ctx)
	if err != nil || sz != total {
		t.Errorf("tck: Size after concurrent Submit = (%d, %v), want (%d, nil)", sz, err, total)
	}
}

func readableSinkClosedAndCanceled(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	sink := openReadableSink(t, c, "readable/closed.part", 4096)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := sink.Flush(canceled); !errorsIsCanceled(err) {
		t.Errorf("tck: Flush(canceled) = %v, want context cancellation", err)
	}
	if _, err := sink.ReadAt(canceled, make([]byte, 8), 0); !errorsIsCanceled(err) {
		t.Errorf("tck: ReadAt(canceled) = %v, want context cancellation", err)
	}
	if _, err := sink.Size(canceled); !errorsIsCanceled(err) {
		t.Errorf("tck: Size(canceled) = %v, want context cancellation", err)
	}

	if err := sink.Close(); err != nil {
		t.Fatalf("tck: Close: %v", err)
	}
	expectIs(t, "Flush after Close", sink.Flush(ctx), ports.ErrSinkClosed)
	_, err := sink.ReadAt(ctx, make([]byte, 8), 0)
	expectIs(t, "ReadAt after Close", err, ports.ErrSinkClosed)
	_, err = sink.Size(ctx)
	expectIs(t, "Size after Close", err, ports.ErrSinkClosed)
}
