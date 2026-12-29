package osfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func TestRandomAccessFileConcurrentWriteReadAndPreallocate(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	dir := mustHostDir(t, t.TempDir())
	dest := mustHostDest(t, "nested/downloads/payload.part")

	raf, err := sfs.OpenRandomAccess(dir, dest, 0o600)
	requireNoErr(t, "OpenRandomAccess", err)
	defer func() { _ = raf.Close() }()

	const (
		workers   = 16
		blockSize = 4096
		totalSize = workers * blockSize
	)

	requireErrIs(t, "Preallocate(-1)", raf.Preallocate(-1), ports.ErrInvalidArgument)
	requireNoErr(t, "Preallocate(0)", raf.Preallocate(0))
	requireNoErr(t, "Preallocate(total)", raf.Preallocate(totalSize))

	requireNoErr(t, "concurrent WriteAt", runConcurrentBlocks(workers, blockSize, raf, true))

	requireNoErr(t, "smaller Preallocate", raf.Preallocate(blockSize))
	requireNoErr(t, "Sync", raf.Sync())

	sz, err := raf.Size()
	requireNoErr(t, "Size", err)
	if sz != totalSize {
		t.Fatalf("Size = %d, want %d", sz, totalSize)
	}

	requireNoErr(t, "concurrent ReadAt", runConcurrentBlocks(workers, blockSize, raf, false))
	assertRandomAccessClosedAndInvalidArgs(t, raf)
}

func runConcurrentBlocks(workers, blockSize int, raf ports.RandomAccessFile, write bool) error {
	return conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for w := range workers {
			if err := n.Go(func(context.Context) error {
				return operateRandomAccessBlock(raf, w, blockSize, write)
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func operateRandomAccessBlock(raf ports.RandomAccessFile, worker, blockSize int, write bool) error {
	want := bytes.Repeat([]byte{byte('a' + worker)}, blockSize)
	off := int64(worker * blockSize)
	if write {
		written, err := raf.WriteAt(want, off)
		if err != nil {
			return err
		}
		if written != blockSize {
			return io.ErrShortWrite
		}
		return nil
	}
	got := make([]byte, blockSize)
	readN, err := raf.ReadAt(got, off)
	if err != nil {
		return err
	}
	if readN != blockSize {
		return io.ErrUnexpectedEOF
	}
	if !bytes.Equal(got, want) {
		return errors.New("block data mismatch")
	}
	return nil
}

func assertRandomAccessClosedAndInvalidArgs(t *testing.T, raf ports.RandomAccessFile) {
	t.Helper()
	_, err := raf.ReadAt(make([]byte, 4), -1)
	requireErrIs(t, "ReadAt(-1)", err, ports.ErrInvalidArgument)
	_, err = raf.WriteAt([]byte("x"), -1)
	requireErrIs(t, "WriteAt(-1)", err, ports.ErrInvalidArgument)

	requireNoErr(t, "Close", raf.Close())
	requireNoErr(t, "second Close", raf.Close())

	_, err = raf.ReadAt(make([]byte, 4), 0)
	requireErrIs(t, "post-close ReadAt", err, os.ErrClosed)
	_, err = raf.WriteAt([]byte("x"), 0)
	requireErrIs(t, "post-close WriteAt", err, os.ErrClosed)
	requireErrIs(t, "post-close Preallocate", raf.Preallocate(16), os.ErrClosed)
	requireErrIs(t, "post-close Sync", raf.Sync(), os.ErrClosed)
	_, err = raf.Size()
	requireErrIs(t, "post-close Size", err, os.ErrClosed)
}

func TestRandomAccessFileRejectsDirectoryTarget(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	dir := mustHostDir(t, t.TempDir())
	sub := mustHostDest(t, "adir")
	requireNoErr(t, "MkdirAll", sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.MkdirAll(sub, 0o700)
	}))
	_, err := sfs.OpenRandomAccess(dir, sub, 0o600)
	requireErrIs(t, "OpenRandomAccess(dir)", err, ports.ErrInvalidArgument)
	_, err = sfs.OpenRandomAccessReadOnly(dir, sub)
	requireErrIs(t, "OpenRandomAccessReadOnly(dir)", err, ports.ErrInvalidArgument)
}

func TestRandomAccessReadOnlyNoCreateAndReadOnlyPermissions(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	rootRaw := t.TempDir()
	dir := mustHostDir(t, rootRaw)

	missing := mustHostDest(t, "phantom/sub/missing.bin")
	_, err := sfs.OpenRandomAccessReadOnly(dir, missing)
	requireErrIs(t, "OpenRandomAccessReadOnly(missing)", err, ports.ErrNotFound)
	if _, statErr := os.Lstat(filepath.Join(rootRaw, "phantom")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("OpenRandomAccessReadOnly created phantom dir: %v", statErr)
	}

	roPath := filepath.Join(rootRaw, "media.bin")
	payload := []byte("read-only-media-content")
	requireNoErr(t, "WriteFile", os.WriteFile(roPath, payload, 0o600))
	requireNoErr(t, "Chmod 0444", os.Chmod(roPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(roPath, 0o600) })

	raf, err := sfs.OpenRandomAccessReadOnly(dir, mustHostDest(t, "media.bin"))
	requireNoErr(t, "OpenRandomAccessReadOnly(0444)", err)
	defer func() { _ = raf.Close() }()

	sz, err := raf.Size()
	requireNoErr(t, "Size", err)
	if sz != int64(len(payload)) {
		t.Fatalf("Size = %d, want %d", sz, len(payload))
	}
	buf := make([]byte, len(payload))
	n, err := raf.ReadAt(buf, 0)
	requireNoErr(t, "ReadAt", err)
	if n != len(payload) || !bytes.Equal(buf, payload) {
		t.Fatalf("ReadAt = (%d, %q), want (%d, %q)", n, buf, len(payload), payload)
	}
	_, err = raf.WriteAt([]byte("x"), 0)
	requireErrIs(t, "WriteAt on read-only", err, ports.ErrReadOnly)
	requireErrIs(t, "Preallocate(16) on read-only", raf.Preallocate(16), ports.ErrReadOnly)
	requireErrIs(t, "Preallocate(0) on read-only", raf.Preallocate(0), ports.ErrReadOnly)
	requireErrIs(t, "Sync on read-only", raf.Sync(), ports.ErrReadOnly)
	assertRandomAccessClosedAndInvalidArgs(t, raf)
}
