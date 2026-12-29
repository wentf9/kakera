package tck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

func fsRandomAccess(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	dest := mustDest(t, "random/sub/payload.part", flavor)

	const (
		workerCount = 8
		chunkSize   = 4096
		totalSize   = workerCount * chunkSize
	)
	payload := DeterministicPayload(11, totalSize)

	raf, err := fx.FS.OpenRandomAccess(fx.RootA, dest, tckFilePerm)
	if err != nil {
		t.Fatalf("tck: OpenRandomAccess(%q): %v", dest.SlashPath(), err)
	}
	defer func() { _ = raf.Close() }()

	if err := raf.Preallocate(totalSize); err != nil {
		t.Fatalf("tck: RandomAccessFile.Preallocate(%d): %v", totalSize, err)
	}
	if err := raf.Preallocate(-1); err == nil {
		t.Error("tck: RandomAccessFile.Preallocate(-1) must fail")
	}

	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for i := range workerCount {
			idx := i
			if goErr := n.Go(func(_ context.Context) error {
				off := int64(idx * chunkSize)
				chunk := bytes.Clone(payload[off : off+chunkSize])
				nw, werr := raf.WriteAt(chunk, off)
				if werr != nil {
					return fmt.Errorf("WriteAt(off=%d): %w", off, werr)
				}
				if nw != len(chunk) {
					return fmt.Errorf("WriteAt(off=%d) short write: %d != %d", off, nw, len(chunk))
				}
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tck: concurrent WriteAt via Nursery: %v", err)
	}

	if err := raf.Preallocate(chunkSize); err != nil {
		t.Fatalf("tck: smaller RandomAccessFile.Preallocate(%d): %v", chunkSize, err)
	}
	if err := raf.Preallocate(0); err != nil {
		t.Fatalf("tck: RandomAccessFile.Preallocate(0): %v", err)
	}

	if err := raf.Sync(); err != nil {
		t.Fatalf("tck: RandomAccessFile.Sync(): %v", err)
	}
	sz, err := raf.Size()
	if err != nil {
		t.Fatalf("tck: RandomAccessFile.Size(): %v", err)
	}
	if sz != totalSize {
		t.Errorf("tck: RandomAccessFile.Size() = %d, want %d", sz, totalSize)
	}

	verifyRandomReadAt(t, raf, payload)
	if err := raf.Close(); err != nil {
		t.Fatalf("tck: RandomAccessFile.Close(): %v", err)
	}
	expectFile(t, fx.FS, fx.RootA, dest, payload)
}

func fsRandomAccessReadOnly(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()

	ghost := mustDest(t, "ro-missing/sub/ghost.bin", flavor)
	ghostParent := mustDest(t, "ro-missing", flavor)
	if ro, err := fx.FS.OpenRandomAccessReadOnly(fx.RootA, ghost); ro != nil {
		_ = ro.Close()
		t.Fatal("tck: OpenRandomAccessReadOnly(missing) returned non-nil handle")
	} else {
		expectIs(t, "OpenRandomAccessReadOnly(missing)", err, ports.ErrNotFound)
	}
	expectAbsent(t, fx.FS, fx.RootA, ghost)
	expectAbsent(t, fx.FS, fx.RootA, ghostParent)

	dirTarget := mustDest(t, "ro-dir", flavor)
	if err := fx.FS.WithRoot(fx.RootA, func(root ports.RootHandle) error {
		return root.MkdirAll(dirTarget, tckDirPerm)
	}); err != nil {
		t.Fatalf("tck: MkdirAll(ro-dir): %v", err)
	}
	if ro, err := fx.FS.OpenRandomAccessReadOnly(fx.RootA, dirTarget); ro != nil {
		_ = ro.Close()
		t.Fatal("tck: OpenRandomAccessReadOnly(dir) returned non-nil handle")
	} else {
		expectIs(t, "OpenRandomAccessReadOnly(dir)", err, ports.ErrInvalidArgument)
	}

	dest := mustDest(t, "ro/nested/seed.bin", flavor)
	payload := DeterministicPayload(16, 8192)
	writeFile(t, fx.FS, fx.RootA, dest, payload)

	ro, err := fx.FS.OpenRandomAccessReadOnly(fx.RootA, dest)
	if err != nil {
		t.Fatalf("tck: OpenRandomAccessReadOnly(%q): %v", dest.SlashPath(), err)
	}
	defer func() { _ = ro.Close() }()

	sz, err := ro.Size()
	if err != nil || sz != int64(len(payload)) {
		t.Fatalf("tck: read-only Size() = (%d, %v), want (%d, nil)", sz, err, len(payload))
	}
	verifyRandomReadAt(t, ro, payload)

	if _, err := ro.WriteAt([]byte("nope"), 0); !errors.Is(err, ports.ErrReadOnly) {
		t.Errorf("tck: read-only WriteAt = %v, want ErrReadOnly", err)
	}
	if err := ro.Preallocate(16384); !errors.Is(err, ports.ErrReadOnly) {
		t.Errorf("tck: read-only Preallocate(16384) = %v, want ErrReadOnly", err)
	}
	if err := ro.Preallocate(0); !errors.Is(err, ports.ErrReadOnly) {
		t.Errorf("tck: read-only Preallocate(0) = %v, want ErrReadOnly", err)
	}
	if err := ro.Sync(); !errors.Is(err, ports.ErrReadOnly) {
		t.Errorf("tck: read-only Sync = %v, want ErrReadOnly", err)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("tck: read-only Close: %v", err)
	}
	if err := ro.Close(); err != nil {
		t.Errorf("tck: read-only second Close must be idempotent: %v", err)
	}
	if _, err := ro.ReadAt(make([]byte, 8), 0); err == nil {
		t.Error("tck: read-only ReadAt after Close must fail")
	}
	if _, err := ro.Size(); err == nil {
		t.Error("tck: read-only Size after Close must fail")
	}
	expectFile(t, fx.FS, fx.RootA, dest, payload)
}

func verifyRandomReadAt(t *testing.T, raf ports.RandomAccessFile, payload []byte) {
	t.Helper()
	got := make([]byte, len(payload))
	nr, err := raf.ReadAt(got, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("tck: ReadAt(full): %v", err)
	}
	if nr != len(payload) || !bytes.Equal(got, payload) {
		t.Errorf("tck: ReadAt(full) mismatch: nr=%d sha=%s want sha=%s", nr, sha256Hex(got[:nr]), sha256Hex(payload))
	}

	midOff := int64(1337)
	midLen := 4099
	mid := make([]byte, midLen)
	nr, err = raf.ReadAt(mid, midOff)
	if err != nil {
		t.Fatalf("tck: ReadAt(mid): %v", err)
	}
	if nr != midLen || !bytes.Equal(mid, payload[midOff:midOff+int64(midLen)]) {
		t.Errorf("tck: ReadAt(mid) mismatch")
	}

	tail := make([]byte, 16)
	nr, err = raf.ReadAt(tail, int64(len(payload))-4)
	if nr != 4 || !errors.Is(err, io.EOF) || !bytes.Equal(tail[:4], payload[len(payload)-4:]) {
		t.Errorf("tck: ReadAt(past EOF) = (%d, %v), want (4, io.EOF)", nr, err)
	}
}

func fsRandomAccessCloseAndReopen(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	dest := mustDest(t, "random/close.part", flavor)
	data := DeterministicPayload(12, 2048)

	raf, err := fx.FS.OpenRandomAccess(fx.RootA, dest, tckFilePerm)
	if err != nil {
		t.Fatalf("tck: OpenRandomAccess(%q): %v", dest.SlashPath(), err)
	}
	if _, err := raf.WriteAt(data, 0); err != nil {
		_ = raf.Close()
		t.Fatalf("tck: WriteAt: %v", err)
	}
	if err := raf.Sync(); err != nil {
		_ = raf.Close()
		t.Fatalf("tck: Sync: %v", err)
	}
	if err := raf.Close(); err != nil {
		t.Fatalf("tck: first Close(): %v", err)
	}
	if err := raf.Close(); err != nil {
		t.Errorf("tck: second Close() must be idempotent: %v", err)
	}

	buf := make([]byte, 16)
	if _, err := raf.ReadAt(buf, 0); err == nil {
		t.Error("tck: ReadAt after Close must fail")
	}
	if _, err := raf.WriteAt(buf, 0); err == nil {
		t.Error("tck: WriteAt after Close must fail")
	}
	if err := raf.Preallocate(4096); err == nil {
		t.Error("tck: Preallocate after Close must fail")
	}
	if err := raf.Sync(); err == nil {
		t.Error("tck: Sync after Close must fail")
	}
	if _, err := raf.Size(); err == nil {
		t.Error("tck: Size after Close must fail")
	}

	raf2, err := fx.FS.OpenRandomAccess(fx.RootA, dest, tckFilePerm)
	if err != nil {
		t.Fatalf("tck: reopen OpenRandomAccess: %v", err)
	}
	defer func() { _ = raf2.Close() }()
	sz, err := raf2.Size()
	if err != nil || sz != int64(len(data)) {
		t.Fatalf("tck: reopened Size() = (%d, %v), want (%d, nil)", sz, err, len(data))
	}
	patch := []byte("PATCHED!")
	if _, err := raf2.WriteAt(patch, 64); err != nil {
		t.Fatalf("tck: reopened WriteAt: %v", err)
	}
	if err := raf2.Close(); err != nil {
		t.Fatalf("tck: reopened Close: %v", err)
	}
	want := bytes.Clone(data)
	copy(want[64:], patch)
	expectFile(t, fx.FS, fx.RootA, dest, want)
}

func fsRenameAcrossDirs(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()

	srcSame := mustDest(t, "stage/file.bin.part", flavor)
	dstSame := mustDest(t, "final/file.bin", flavor)
	dataSame := DeterministicPayload(13, 3072)
	writeFile(t, fx.FS, fx.RootA, srcSame, dataSame)
	err := fx.FS.WithRoot(fx.RootA, func(root ports.RootHandle) error {
		return root.MkdirAll(mustDest(t, "final", flavor), tckDirPerm)
	})
	if err != nil {
		t.Fatalf("tck: MkdirAll(final): %v", err)
	}
	if err := fx.FS.RenameAcrossDirs(fx.RootA, srcSame, fx.RootA, dstSame); err != nil {
		t.Fatalf("tck: RenameAcrossDirs(same root): %v", err)
	}
	expectAbsent(t, fx.FS, fx.RootA, srcSame)
	expectFile(t, fx.FS, fx.RootA, dstSame, dataSame)

	srcCrossDir := mustDest(t, "temp/movie.mkv.part", flavor)
	dstCrossDir := mustDest(t, "deliver/movie.mkv", flavor)
	dataCrossDir := DeterministicPayload(14, 8192)
	writeFile(t, fx.FS, fx.RootA, srcCrossDir, dataCrossDir)
	err = fx.FS.WithRoot(fx.RootB, func(root ports.RootHandle) error {
		return root.MkdirAll(mustDest(t, "deliver", flavor), tckDirPerm)
	})
	if err != nil {
		t.Fatalf("tck: MkdirAll(RootB/deliver): %v", err)
	}
	if err := fx.FS.RenameAcrossDirs(fx.RootA, srcCrossDir, fx.RootB, dstCrossDir); err != nil {
		t.Fatalf("tck: RenameAcrossDirs(RootA -> RootB): %v", err)
	}
	expectAbsent(t, fx.FS, fx.RootA, srcCrossDir)
	expectFile(t, fx.FS, fx.RootB, dstCrossDir, dataCrossDir)

	missing := mustDest(t, "temp/does-not-exist.part", flavor)
	if err := fx.FS.RenameAcrossDirs(fx.RootA, missing, fx.RootB, dstCrossDir); err == nil {
		t.Error("tck: RenameAcrossDirs of missing source must fail")
	}
	expectFile(t, fx.FS, fx.RootB, dstCrossDir, dataCrossDir)
}

func fsRenameCrossVolume(t *testing.T, f ScopedRootFSFactory) {
	if f.CrossVolumeRoot == nil {
		t.Skip("tck: ScopedRootFSFactory.CrossVolumeRoot not provided")
	}
	fx := newFSFixture(t, f)
	otherVol, ok, err := f.CrossVolumeRoot(t, fx)
	if err != nil {
		t.Fatalf("tck: CrossVolumeRoot: %v", err)
	}
	if !ok {
		t.Skip("tck: second volume unavailable in this environment")
	}
	flavor := fx.FS.LocalPathFlavor()
	if !otherVol.IsValid() || otherVol.Flavor() != flavor {
		t.Fatalf("tck: CrossVolumeRoot %q invalid or wrong flavor (want %v)", otherVol.Raw(), flavor)
	}
	if err := fx.FS.EnsureRoot(otherVol, tckDirPerm); err != nil {
		t.Fatalf("tck: EnsureRoot(CrossVolumeRoot): %v", err)
	}

	src := mustDest(t, "xvol/source.part", flavor)
	dst := mustDest(t, "target.bin", flavor)
	payload := DeterministicPayload(15, 4096)
	writeFile(t, fx.FS, fx.RootA, src, payload)

	err = fx.FS.RenameAcrossDirs(fx.RootA, src, otherVol, dst)
	expectIs(t, "RenameAcrossDirs(cross volume)", err, ports.ErrCrossVolume)

	expectFile(t, fx.FS, fx.RootA, src, payload)
	expectAbsent(t, fx.FS, otherVol, dst)
}
