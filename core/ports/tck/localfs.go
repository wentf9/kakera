package tck

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"testing"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

const (
	tckDirPerm  fs.FileMode = 0o755
	tckFilePerm fs.FileMode = 0o644
)

type ScopedRootFSFixture struct {
	FS    ports.ScopedRootFS
	RootA pathalg.LocalDir
	RootB pathalg.LocalDir
}

type EscapeSymlinkFixture struct {
	FileLink           pathalg.LocalRootedDest
	DirLink            pathalg.LocalRootedDest
	OutsideName        string
	OutsideContent     []byte
	OutsideFingerprint func(t *testing.T) string
}

type ScopedRootFSFactory struct {
	New func(t *testing.T) ScopedRootFSFixture
	// NewExpiredHandle must build an already-expired RootHandle via a white-box helper; kakeravet/linearlease forbids escaping WithRoot's borrowed handle.
	NewExpiredHandle    func(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir) ports.RootHandle
	CreateEscapeSymlink func(t *testing.T, fx ScopedRootFSFixture, root pathalg.LocalDir) (EscapeSymlinkFixture, bool, error)
	CrossVolumeRoot     func(t *testing.T, fx ScopedRootFSFixture) (pathalg.LocalDir, bool, error)
	Bubble              Bubble
}

func RunScopedRootFSSuite(t *testing.T, f ScopedRootFSFactory) {
	t.Helper()
	if f.New == nil {
		t.Fatal("tck: ScopedRootFSFactory.New is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, ScopedRootFSFactory)
	}{
		{"Flavor", fsFlavor},
		{"EnsureRoot", fsEnsureRoot},
		{"StatSpace", fsStatSpace},
		{"HandleFileOps", fsHandleFileOps},
		{"WithRootErrors", fsWithRootErrors},
		{"ExpiredHandle", fsExpiredHandle},
		{"FlavorMismatch", fsFlavorMismatch},
		{"SymlinkEscape", fsSymlinkEscape},
		{"RandomAccess", fsRandomAccess},
		{"RandomAccessReadOnly", fsRandomAccessReadOnly},
		{"RandomAccessCloseAndReopen", fsRandomAccessCloseAndReopen},
		{"RenameAcrossDirs", fsRenameAcrossDirs},
		{"RenameCrossVolume", fsRenameCrossVolume},
	}
	for _, c := range cases {
		runCase(t, f.Bubble, c.name, func(t *testing.T) { c.fn(t, f) })
	}
}

func newFSFixture(t *testing.T, f ScopedRootFSFactory) ScopedRootFSFixture {
	t.Helper()
	fx := f.New(t)
	if fx.FS == nil {
		t.Fatal("tck: ScopedRootFSFixture.FS is nil")
	}
	flavor := fx.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		t.Fatalf("tck: LocalPathFlavor() = %v, want a valid flavor", flavor)
	}
	for _, root := range []pathalg.LocalDir{fx.RootA, fx.RootB} {
		if !root.IsValid() || root.Flavor() != flavor {
			t.Fatalf("tck: fixture root %q must be valid with flavor %v", root.Raw(), flavor)
		}
		if err := fx.FS.EnsureRoot(root, tckDirPerm); err != nil {
			t.Fatalf("tck: EnsureRoot(%q): %v", root.Raw(), err)
		}
	}
	if fx.RootA.Equal(fx.RootB) {
		t.Fatal("tck: fixture RootA and RootB must be distinct")
	}
	return fx
}

func expectIs(t *testing.T, what string, err error, targets ...error) {
	t.Helper()
	for _, target := range targets {
		if errors.Is(err, target) {
			return
		}
	}
	t.Errorf("tck: %s: got error %v, want errors.Is one of %v", what, err, targets)
}

func expectInvalid(t *testing.T, what string, err error) {
	t.Helper()
	expectIs(t, what, err, ports.ErrInvalidArgument, ports.ErrFlavorMismatch)
}

func writeFile(t *testing.T, sfs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, data []byte) {
	t.Helper()
	var parent pathalg.LocalRootedDest
	hasParent := false
	if segs := dest.DirSegments(); len(segs) > 0 {
		var err error
		parent, err = pathalg.LocalRootedDestFromComponentsFor(dest.Flavor(), segs...)
		if err != nil {
			t.Fatalf("tck: parent of %q: %v", dest.SlashPath(), err)
		}
		hasParent = true
	}
	err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		if hasParent {
			if err := root.MkdirAll(parent, tckDirPerm); err != nil {
				return err
			}
		}
		return root.AtomicReplace(dest, data, tckFilePerm)
	})
	if err != nil {
		t.Fatalf("tck: write %q in %q: %v", dest.SlashPath(), dir.Raw(), err)
	}
}

func readFile(t *testing.T, sfs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) ([]byte, error) {
	t.Helper()
	var data []byte
	err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		got, rerr := root.ReadFile(dest)
		data = got
		return rerr
	})
	return data, err
}

func expectFile(t *testing.T, sfs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, want []byte) {
	t.Helper()
	got, err := readFile(t, sfs, dir, dest)
	if err != nil {
		t.Errorf("tck: read %q in %q: %v", dest.SlashPath(), dir.Raw(), err)
		return
	}
	if !bytes.Equal(got, want) {
		t.Errorf("tck: %q in %q: got %d bytes (sha256 %s), want %d bytes (sha256 %s)",
			dest.SlashPath(), dir.Raw(), len(got), sha256Hex(got), len(want), sha256Hex(want))
	}
}

func expectAbsent(t *testing.T, sfs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) {
	t.Helper()
	err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lerr := root.Lstat(dest)
		return lerr
	})
	expectIs(t, "Lstat("+dest.SlashPath()+") of absent entry", err, ports.ErrNotFound)
}

func fsFlavor(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	if got := fx.FS.LocalPathFlavor(); got != flavor {
		t.Errorf("tck: LocalPathFlavor() unstable: %v then %v", flavor, got)
	}
	err := fx.FS.WithRoot(fx.RootA, func(root ports.RootHandle) error {
		if got := root.Flavor(); got != flavor {
			t.Errorf("tck: RootHandle.Flavor() = %v, want %v", got, flavor)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tck: WithRoot(RootA): %v", err)
	}
}

func fsEnsureRoot(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	if err := fx.FS.EnsureRoot(fx.RootA, tckDirPerm); err != nil {
		t.Fatalf("tck: repeated EnsureRoot(RootA) must be idempotent: %v", err)
	}
	nested := childDir(t, fx.RootA, "nested", "deeper")
	for i := range 2 {
		if err := fx.FS.EnsureRoot(nested, tckDirPerm); err != nil {
			t.Fatalf("tck: EnsureRoot(nested) call %d: %v", i+1, err)
		}
	}
	probe := mustDest(t, "probe.txt", flavor)
	writeFile(t, fx.FS, nested, probe, []byte("nested-root"))
	expectFile(t, fx.FS, nested, probe, []byte("nested-root"))

	regular := mustDest(t, "regular.txt", flavor)
	writeFile(t, fx.FS, fx.RootA, regular, []byte("not a directory"))
	if err := fx.FS.EnsureRoot(childDir(t, fx.RootA, "regular.txt"), tckDirPerm); err == nil {
		t.Error("tck: EnsureRoot over an existing regular file must fail")
	}
	expectFile(t, fx.FS, fx.RootA, regular, []byte("not a directory"))

	var zero pathalg.LocalDir
	expectInvalid(t, "EnsureRoot(zero LocalDir)", fx.FS.EnsureRoot(zero, tckDirPerm))
	expectIs(t, "EnsureRoot(foreign flavor)", fx.FS.EnsureRoot(foreignDir(t, flavor), tckDirPerm), ports.ErrFlavorMismatch)
}

func fsStatSpace(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	info, err := fx.FS.StatSpace(fx.RootA)
	if err != nil {
		t.Fatalf("tck: StatSpace(RootA): %v", err)
	}
	switch {
	case info.TotalBytes == 0:
		t.Errorf("tck: StatSpace TotalBytes = 0, want > 0 (%+v)", info)
	case info.AvailableBytes > info.TotalBytes:
		t.Errorf("tck: StatSpace AvailableBytes > TotalBytes (%+v)", info)
	case info.FreeBytes > info.TotalBytes:
		t.Errorf("tck: StatSpace FreeBytes > TotalBytes (%+v)", info)
	case info.AvailableBytes > info.FreeBytes:
		t.Errorf("tck: StatSpace AvailableBytes > FreeBytes (%+v)", info)
	}
	var zero pathalg.LocalDir
	_, err = fx.FS.StatSpace(zero)
	expectInvalid(t, "StatSpace(zero LocalDir)", err)
	_, err = fx.FS.StatSpace(foreignDir(t, fx.FS.LocalPathFlavor()))
	expectIs(t, "StatSpace(foreign flavor)", err, ports.ErrFlavorMismatch)
}

func fsWithRootErrors(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	sentinel := errors.New("tck: callback failure")
	err := fx.FS.WithRoot(fx.RootA, func(ports.RootHandle) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Errorf("tck: WithRoot must propagate the callback error: got %v", err)
	}

	called := false
	err = fx.FS.WithRoot(childDir(t, fx.RootA, "does-not-exist"), func(ports.RootHandle) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Errorf("tck: WithRoot(missing dir) = %v (callback invoked=%v), want error without invoking callback", err, called)
	}

	var zero pathalg.LocalDir
	called = false
	err = fx.FS.WithRoot(zero, func(ports.RootHandle) error {
		called = true
		return nil
	})
	expectInvalid(t, "WithRoot(zero LocalDir)", err)
	if called {
		t.Error("tck: WithRoot(zero LocalDir) must not invoke the callback")
	}
	if err := fx.FS.WithRoot(fx.RootA, nil); err == nil {
		t.Error("tck: WithRoot(dir, nil) must fail")
	}
}

func fsHandleFileOps(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	err := fx.FS.WithRoot(fx.RootA, func(root ports.RootHandle) error {
		checkMkdirAll(t, root, flavor)
		checkAtomicReplace(t, root, flavor)
		checkOpenRead(t, root, flavor)
		checkOpenWriteNew(t, root, flavor)
		checkRenameAndRemove(t, root, flavor)
		checkSyncDir(t, root, flavor)
		checkNotFound(t, root, flavor)
		return nil
	})
	if err != nil {
		t.Fatalf("tck: WithRoot(RootA) file ops: %v", err)
	}
	expectFile(t, fx.FS, fx.RootA, mustDest(t, "nested/deep/dir/file.txt", flavor), DeterministicPayload(2, 1000))
	expectFile(t, fx.FS, fx.RootA, mustDest(t, "nested/stream.bin", flavor), DeterministicPayload(4, 50000))
}

func lstatOK(t *testing.T, root ports.RootHandle, dest pathalg.LocalRootedDest) ports.FileInfo {
	t.Helper()
	info, err := root.Lstat(dest)
	if err != nil {
		t.Fatalf("tck: Lstat(%q): %v", dest.SlashPath(), err)
	}
	if info.Name != dest.Base() {
		t.Errorf("tck: Lstat(%q).Name = %q, want %q", dest.SlashPath(), info.Name, dest.Base())
	}
	if info.IsDir != info.Mode.IsDir() {
		t.Errorf("tck: Lstat(%q) IsDir=%v inconsistent with Mode %v", dest.SlashPath(), info.IsDir, info.Mode)
	}
	if info.IsSymlink {
		t.Errorf("tck: Lstat(%q).IsSymlink = true for a non-symlink entry", dest.SlashPath())
	}
	return info
}

func expectRegular(t *testing.T, root ports.RootHandle, dest pathalg.LocalRootedDest, size int64) {
	t.Helper()
	info := lstatOK(t, root, dest)
	if info.IsDir || !info.Mode.IsRegular() || info.Size != size {
		t.Errorf("tck: Lstat(%q) = {IsDir:%v Mode:%v Size:%d}, want regular file of %d bytes",
			dest.SlashPath(), info.IsDir, info.Mode, info.Size, size)
	}
}

func expectHandleFile(t *testing.T, root ports.RootHandle, dest pathalg.LocalRootedDest, want []byte) {
	t.Helper()
	got, err := root.ReadFile(dest)
	if err != nil {
		t.Errorf("tck: ReadFile(%q): %v", dest.SlashPath(), err)
		return
	}
	if !bytes.Equal(got, want) {
		t.Errorf("tck: ReadFile(%q) returned %d bytes (sha256 %s), want %d bytes (sha256 %s)",
			dest.SlashPath(), len(got), sha256Hex(got), len(want), sha256Hex(want))
	}
}

func checkMkdirAll(t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	dir := mustDest(t, "nested/deep/dir", flavor)
	for i := range 2 {
		if err := root.MkdirAll(dir, tckDirPerm); err != nil {
			t.Fatalf("tck: MkdirAll(%q) call %d: %v", dir.SlashPath(), i+1, err)
		}
	}
	for _, d := range []string{"nested", "nested/deep", "nested/deep/dir"} {
		if info := lstatOK(t, root, mustDest(t, d, flavor)); !info.IsDir {
			t.Errorf("tck: Lstat(%q).IsDir = false after MkdirAll", d)
		}
	}
}

func checkAtomicReplace(t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	dest := mustDest(t, "nested/deep/dir/file.txt", flavor)
	v1 := DeterministicPayload(1, 4096)
	if err := root.AtomicReplace(dest, v1, tckFilePerm); err != nil {
		t.Fatalf("tck: AtomicReplace(%q) create: %v", dest.SlashPath(), err)
	}
	expectHandleFile(t, root, dest, v1)
	expectRegular(t, root, dest, int64(len(v1)))

	v2 := DeterministicPayload(2, 1000)
	if err := root.AtomicReplace(dest, v2, tckFilePerm); err != nil {
		t.Fatalf("tck: AtomicReplace(%q) overwrite: %v", dest.SlashPath(), err)
	}
	for i := range v2 {
		v2[i] ^= 0xff
	}
	expectHandleFile(t, root, dest, DeterministicPayload(2, 1000))
	expectRegular(t, root, dest, 1000)

	empty := mustDest(t, "nested/empty.bin", flavor)
	if err := root.AtomicReplace(empty, []byte{}, tckFilePerm); err != nil {
		t.Fatalf("tck: AtomicReplace(%q) empty: %v", empty.SlashPath(), err)
	}
	expectHandleFile(t, root, empty, []byte{})
	expectRegular(t, root, empty, 0)
}

func checkOpenRead(t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	dest := mustDest(t, "nested/read.bin", flavor)
	data := DeterministicPayload(3, 70000)
	if err := root.AtomicReplace(dest, data, tckFilePerm); err != nil {
		t.Fatalf("tck: AtomicReplace(%q): %v", dest.SlashPath(), err)
	}
	rc, err := root.OpenRead(dest)
	if err != nil {
		t.Fatalf("tck: OpenRead(%q): %v", dest.SlashPath(), err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("tck: OpenRead(%q) read=%v close=%v", dest.SlashPath(), readErr, closeErr)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("tck: OpenRead(%q) returned %d bytes, want %d identical bytes", dest.SlashPath(), len(got), len(data))
	}
}

func checkOpenWriteNew(t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	dest := mustDest(t, "nested/stream.bin", flavor)
	data := DeterministicPayload(4, 50000)
	w, err := root.OpenWriteNew(dest, tckFilePerm)
	if err != nil {
		t.Fatalf("tck: OpenWriteNew(%q): %v", dest.SlashPath(), err)
	}
	for off := 0; off < len(data); off += 7000 {
		chunk := data[off:min(off+7000, len(data))]
		n, werr := w.Write(chunk)
		if werr != nil || n != len(chunk) {
			_ = w.Close()
			t.Fatalf("tck: OpenWriteNew(%q).Write = (%d, %v), want (%d, nil)", dest.SlashPath(), n, werr, len(chunk))
		}
	}
	if err := w.Sync(); err != nil {
		t.Errorf("tck: OpenWriteNew(%q).Sync: %v", dest.SlashPath(), err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("tck: OpenWriteNew(%q).Close: %v", dest.SlashPath(), err)
	}
	expectHandleFile(t, root, dest, data)

	w2, err := root.OpenWriteNew(dest, tckFilePerm)
	if err == nil {
		_ = w2.Close()
		t.Errorf("tck: OpenWriteNew over existing %q must fail with ErrAlreadyExists", dest.SlashPath())
	} else {
		expectIs(t, "OpenWriteNew(existing)", err, ports.ErrAlreadyExists)
	}
	expectHandleFile(t, root, dest, data)
}

func checkRenameAndRemove(t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	src := mustDest(t, "nested/rename-src.txt", flavor)
	dst := mustDest(t, "nested/deep/rename-dst.txt", flavor)
	data := DeterministicPayload(6, 3000)
	if err := root.AtomicReplace(src, data, tckFilePerm); err != nil {
		t.Fatalf("tck: AtomicReplace(%q): %v", src.SlashPath(), err)
	}
	if err := root.Rename(src, dst); err != nil {
		t.Fatalf("tck: Rename(%q, %q): %v", src.SlashPath(), dst.SlashPath(), err)
	}
	_, err := root.Lstat(src)
	expectIs(t, "Lstat(renamed source)", err, ports.ErrNotFound)
	expectHandleFile(t, root, dst, data)
	if err := root.Rename(mustDest(t, "nested/missing-src.txt", flavor), mustDest(t, "nested/never.txt", flavor)); err == nil {
		t.Error("tck: Rename of a missing source must fail")
	}

	if err := root.Remove(dst); err != nil {
		t.Fatalf("tck: Remove(%q): %v", dst.SlashPath(), err)
	}
	_, err = root.Lstat(dst)
	expectIs(t, "Lstat(removed file)", err, ports.ErrNotFound)
	expectIs(t, "Remove(missing file)", root.Remove(dst), ports.ErrNotFound)

	emptyDir := mustDest(t, "nested/empty-dir", flavor)
	if err := root.MkdirAll(emptyDir, tckDirPerm); err != nil {
		t.Fatalf("tck: MkdirAll(%q): %v", emptyDir.SlashPath(), err)
	}
	if err := root.Remove(emptyDir); err != nil {
		t.Errorf("tck: Remove(empty dir %q): %v", emptyDir.SlashPath(), err)
	}
	_, err = root.Lstat(emptyDir)
	expectIs(t, "Lstat(removed dir)", err, ports.ErrNotFound)

	fullDir := mustDest(t, "nested/full-dir", flavor)
	keep := mustDest(t, "nested/full-dir/keep.txt", flavor)
	if err := root.MkdirAll(fullDir, tckDirPerm); err != nil {
		t.Fatalf("tck: MkdirAll(%q): %v", fullDir.SlashPath(), err)
	}
	if err := root.AtomicReplace(keep, []byte("keep"), tckFilePerm); err != nil {
		t.Fatalf("tck: AtomicReplace(%q): %v", keep.SlashPath(), err)
	}
	if err := root.Remove(fullDir); err == nil {
		t.Error("tck: Remove of a non-empty directory must fail")
	}
	expectHandleFile(t, root, keep, []byte("keep"))
}

func checkNotFound(t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	for _, raw := range []string{"nested/none.txt", "missing-dir/none.txt"} {
		dest := mustDest(t, raw, flavor)
		_, err := root.Lstat(dest)
		expectIs(t, "Lstat("+raw+")", err, ports.ErrNotFound)
		data, err := root.ReadFile(dest)
		expectIs(t, "ReadFile("+raw+")", err, ports.ErrNotFound)
		if len(data) != 0 {
			t.Errorf("tck: ReadFile(%q) returned %d bytes alongside an error", raw, len(data))
		}
		rc, err := root.OpenRead(dest)
		if rc != nil {
			_ = rc.Close()
		}
		expectIs(t, "OpenRead("+raw+")", err, ports.ErrNotFound)
	}
}
