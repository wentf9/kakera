package osfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func requireNoErr(t *testing.T, label string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", label, err)
	}
}

func requireErrIs(t *testing.T, label string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s = %v, want %v", label, err, want)
	}
}

func mustHostDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, HostLocalPathFlavor())
	requireNoErr(t, "ParseLocalDirFor", err)
	return d
}

func mustHostDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, HostLocalPathFlavor())
	requireNoErr(t, "ParseLocalRootedDestFor", err)
	return d
}

func oppositeFlavor() pathalg.LocalPathFlavor {
	if HostLocalPathFlavor() == pathalg.LocalPathFlavorPOSIX {
		return pathalg.LocalPathFlavorWindows
	}
	return pathalg.LocalPathFlavorPOSIX
}

func oppositeFlavorDir(t *testing.T) pathalg.LocalDir {
	t.Helper()
	raw := `C:\kakera-opposite`
	if oppositeFlavor() == pathalg.LocalPathFlavorPOSIX {
		raw = "/kakera-opposite"
	}
	d, err := pathalg.ParseLocalDirFor(raw, oppositeFlavor())
	requireNoErr(t, "ParseLocalDirFor opposite", err)
	return d
}

func oppositeFlavorDest(t *testing.T) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor("opposite.txt", oppositeFlavor())
	requireNoErr(t, "ParseLocalRootedDestFor opposite", err)
	return d
}

func newExpiredRootHandle() ports.RootHandle {
	return &rootHandle{flavor: HostLocalPathFlavor()}
}

func assertExpiredRootHandle(t *testing.T, h ports.RootHandle, dest pathalg.LocalRootedDest) {
	t.Helper()
	if got := h.Flavor(); got != pathalg.LocalPathFlavorInvalid {
		t.Fatalf("expired Flavor() = %v, want %v", got, pathalg.LocalPathFlavorInvalid)
	}
	_, err := h.Lstat(dest)
	requireErrIs(t, "expired Lstat", err, ports.ErrHandleExpired)
	_, err = h.ReadFile(dest)
	requireErrIs(t, "expired ReadFile", err, ports.ErrHandleExpired)
	_, err = h.OpenRead(dest)
	requireErrIs(t, "expired OpenRead", err, ports.ErrHandleExpired)
	_, err = h.OpenWriteNew(dest, 0o600)
	requireErrIs(t, "expired OpenWriteNew", err, ports.ErrHandleExpired)
	requireErrIs(t, "expired MkdirAll", h.MkdirAll(dest, 0o700), ports.ErrHandleExpired)
	requireErrIs(t, "expired AtomicReplace", h.AtomicReplace(dest, []byte("x"), 0o600), ports.ErrHandleExpired)
	requireErrIs(t, "expired Rename", h.Rename(dest, dest), ports.ErrHandleExpired)
	requireErrIs(t, "expired Remove", h.Remove(dest), ports.ErrHandleExpired)
	requireErrIs(t, "expired SyncDir(None)", h.SyncDir(algebraic.None[pathalg.LocalRootedDest]()), ports.ErrHandleExpired)
	requireErrIs(t, "expired SyncDir(Some)", h.SyncDir(algebraic.Some(dest)), ports.ErrHandleExpired)
}

func TestScopedFSFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero ScopedFS
	var nilFS *ScopedFS
	validDir := mustHostDir(t, t.TempDir())
	validDest := mustHostDest(t, "file.txt")

	for _, fsInst := range []*ScopedFS{&zero, nilFS} {
		assertUninitializedScopedFS(t, fsInst, validDir, validDest)
	}
}

func assertUninitializedScopedFS(t *testing.T, fsInst *ScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) {
	t.Helper()
	if fsInst.IsValid() {
		t.Fatalf("expected invalid ScopedFS")
	}
	if got := fsInst.LocalPathFlavor(); got != pathalg.LocalPathFlavorInvalid {
		t.Fatalf("invalid ScopedFS flavor = %v, want invalid", got)
	}
	requireErrIs(t, "EnsureRoot", fsInst.EnsureRoot(dir, 0o700), ports.ErrInvalidArgument)
	_, err := fsInst.StatSpace(dir)
	requireErrIs(t, "StatSpace", err, ports.ErrInvalidArgument)
	requireErrIs(t, "WithRoot", fsInst.WithRoot(dir, func(ports.RootHandle) error { return nil }), ports.ErrInvalidArgument)
	_, err = fsInst.OpenRandomAccess(dir, dest, 0o600)
	requireErrIs(t, "OpenRandomAccess", err, ports.ErrInvalidArgument)
	_, err = fsInst.OpenRandomAccessReadOnly(dir, dest)
	requireErrIs(t, "OpenRandomAccessReadOnly", err, ports.ErrInvalidArgument)
	requireErrIs(t, "RenameAcrossDirs", fsInst.RenameAcrossDirs(dir, dest, dir, dest), ports.ErrInvalidArgument)
	requireErrIs(t, "TightenDirOwnerOnly", fsInst.TightenDirOwnerOnly(dir), ports.ErrInvalidArgument)
	requireErrIs(t, "TightenFileOwnerOnly", fsInst.TightenFileOwnerOnly(dir, dest), ports.ErrInvalidArgument)
}

func TestScopedFSFlavorMismatch(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	if !sfs.IsValid() || sfs.LocalPathFlavor() != HostLocalPathFlavor() {
		t.Fatalf("NewScopedFS() invalid or wrong flavor: %v", sfs.LocalPathFlavor())
	}

	validDir := mustHostDir(t, t.TempDir())
	validDest := mustHostDest(t, "file.txt")
	wrongDir := oppositeFlavorDir(t)
	wrongDest := oppositeFlavorDest(t)
	var zeroDir pathalg.LocalDir
	var zeroDest pathalg.LocalRootedDest

	requireErrIs(t, "EnsureRoot(zeroDir)", sfs.EnsureRoot(zeroDir, 0o700), ports.ErrInvalidArgument)
	requireErrIs(t, "EnsureRoot(wrongDir)", sfs.EnsureRoot(wrongDir, 0o700), ports.ErrFlavorMismatch)
	_, err := sfs.StatSpace(wrongDir)
	requireErrIs(t, "StatSpace(wrongDir)", err, ports.ErrFlavorMismatch)
	requireErrIs(t, "WithRoot(wrongDir)", sfs.WithRoot(wrongDir, func(ports.RootHandle) error { return nil }), ports.ErrFlavorMismatch)
	requireErrIs(t, "WithRoot(nil cb)", sfs.WithRoot(validDir, nil), ports.ErrInvalidArgument)
	_, err = sfs.OpenRandomAccess(validDir, wrongDest, 0o600)
	requireErrIs(t, "OpenRandomAccess(wrongDest)", err, ports.ErrFlavorMismatch)
	_, err = sfs.OpenRandomAccess(validDir, zeroDest, 0o600)
	requireErrIs(t, "OpenRandomAccess(zeroDest)", err, ports.ErrInvalidArgument)
	_, err = sfs.OpenRandomAccessReadOnly(validDir, wrongDest)
	requireErrIs(t, "OpenRandomAccessReadOnly(wrongDest)", err, ports.ErrFlavorMismatch)
	_, err = sfs.OpenRandomAccessReadOnly(validDir, zeroDest)
	requireErrIs(t, "OpenRandomAccessReadOnly(zeroDest)", err, ports.ErrInvalidArgument)
	_, err = sfs.OpenRandomAccessReadOnly(wrongDir, validDest)
	requireErrIs(t, "OpenRandomAccessReadOnly(wrongDir)", err, ports.ErrFlavorMismatch)
	requireErrIs(t, "RenameAcrossDirs(wrongDest)", sfs.RenameAcrossDirs(validDir, validDest, validDir, wrongDest), ports.ErrFlavorMismatch)

	err = sfs.WithRoot(validDir, func(root ports.RootHandle) error {
		assertRootHandleFlavorChecks(t, root, validDest, wrongDest, zeroDest)
		return nil
	})
	requireNoErr(t, "WithRoot flavor checks", err)
}

func assertRootHandleFlavorChecks(t *testing.T, root ports.RootHandle, validDest, wrongDest, zeroDest pathalg.LocalRootedDest) {
	t.Helper()
	_, err := root.Lstat(wrongDest)
	requireErrIs(t, "Lstat(wrongDest)", err, ports.ErrFlavorMismatch)
	_, err = root.Lstat(zeroDest)
	requireErrIs(t, "Lstat(zeroDest)", err, ports.ErrInvalidArgument)
	_, err = root.ReadFile(wrongDest)
	requireErrIs(t, "ReadFile(wrongDest)", err, ports.ErrFlavorMismatch)
	_, err = root.OpenRead(wrongDest)
	requireErrIs(t, "OpenRead(wrongDest)", err, ports.ErrFlavorMismatch)
	_, err = root.OpenWriteNew(wrongDest, 0o600)
	requireErrIs(t, "OpenWriteNew(wrongDest)", err, ports.ErrFlavorMismatch)
	requireErrIs(t, "MkdirAll(wrongDest)", root.MkdirAll(wrongDest, 0o700), ports.ErrFlavorMismatch)
	requireErrIs(t, "AtomicReplace(wrongDest)", root.AtomicReplace(wrongDest, []byte("a"), 0o600), ports.ErrFlavorMismatch)
	requireErrIs(t, "Rename(wrongDest)", root.Rename(validDest, wrongDest), ports.ErrFlavorMismatch)
	requireErrIs(t, "Remove(wrongDest)", root.Remove(wrongDest), ports.ErrFlavorMismatch)
	requireErrIs(t, "SyncDir(wrongDest)", root.SyncDir(algebraic.Some(wrongDest)), ports.ErrFlavorMismatch)
}

func TestScopedFSEnsureRootAndStatSpace(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	base := t.TempDir()
	nestedDir := mustHostDir(t, filepath.Join(base, "a", "b", "root"))

	requireNoErr(t, "EnsureRoot create", sfs.EnsureRoot(nestedDir, 0o750))
	requireNoErr(t, "EnsureRoot idempotent", sfs.EnsureRoot(nestedDir, 0o750))

	info, err := sfs.StatSpace(nestedDir)
	requireNoErr(t, "StatSpace", err)
	if info.TotalBytes == 0 || info.AvailableBytes > info.TotalBytes {
		t.Fatalf("unexpected DiskSpaceInfo: %+v", info)
	}

	missingDir := mustHostDir(t, filepath.Join(base, "does-not-exist"))
	_, err = sfs.StatSpace(missingDir)
	requireErrIs(t, "StatSpace(missing)", err, ports.ErrNotFound)

	filePath := filepath.Join(base, "regular.txt")
	requireNoErr(t, "WriteFile", os.WriteFile(filePath, []byte("hello"), 0o600))
	requireErrIs(t, "EnsureRoot(file)", sfs.EnsureRoot(mustHostDir(t, filePath), 0o700), ports.ErrInvalidArgument)
}

func TestScopedFSRootHandleCRUD(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	dir := mustHostDir(t, t.TempDir())
	subDir := mustHostDest(t, "nested/sub")
	fileA := mustHostDest(t, "nested/sub/a.txt")
	fileB := mustHostDest(t, "nested/sub/b.txt")
	streamDest := mustHostDest(t, "stream.bin")

	err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		if root.Flavor() != HostLocalPathFlavor() {
			t.Fatalf("Flavor() = %v, want %v", root.Flavor(), HostLocalPathFlavor())
		}
		requireNoErr(t, "MkdirAll", root.MkdirAll(subDir, 0o755))
		requireNoErr(t, "MkdirAll idempotent", root.MkdirAll(subDir, 0o755))

		assertAtomicReplaceAndRead(t, root, fileA)
		assertOpenWriteNewLifecycle(t, root, streamDest)

		requireNoErr(t, "Rename", root.Rename(fileA, fileB))
		_, err := root.Lstat(fileA)
		requireErrIs(t, "Lstat old", err, ports.ErrNotFound)
		requireNoErr(t, "SyncDir(None)", root.SyncDir(algebraic.None[pathalg.LocalRootedDest]()))
		requireNoErr(t, "SyncDir(subDir)", root.SyncDir(algebraic.Some(subDir)))
		requireErrIs(t, "SyncDir(file)", root.SyncDir(algebraic.Some(fileB)), ports.ErrInvalidArgument)

		requireNoErr(t, "Remove", root.Remove(fileB))
		requireErrIs(t, "Remove missing", root.Remove(fileB), ports.ErrNotFound)
		return nil
	})
	requireNoErr(t, "WithRoot CRUD", err)
}

func assertAtomicReplaceAndRead(t *testing.T, root ports.RootHandle, dest pathalg.LocalRootedDest) {
	t.Helper()
	requireNoErr(t, "AtomicReplace v1", root.AtomicReplace(dest, []byte("v1"), 0o644))
	requireNoErr(t, "AtomicReplace v2", root.AtomicReplace(dest, []byte("version-2"), 0o644))

	got, err := root.ReadFile(dest)
	requireNoErr(t, "ReadFile", err)
	if !bytes.Equal(got, []byte("version-2")) {
		t.Fatalf("ReadFile = %q, want %q", got, "version-2")
	}

	fi, err := root.Lstat(dest)
	requireNoErr(t, "Lstat", err)
	if fi.Name != dest.Base() || fi.Size != 9 || fi.IsDir || fi.IsSymlink {
		t.Fatalf("unexpected Lstat FileInfo: %+v", fi)
	}

	rc, err := root.OpenRead(dest)
	requireNoErr(t, "OpenRead", err)
	readBytes, err := io.ReadAll(rc)
	requireNoErr(t, "io.ReadAll", err)
	requireNoErr(t, "OpenRead Close", rc.Close())
	if !bytes.Equal(readBytes, []byte("version-2")) {
		t.Fatalf("OpenRead = %q, want %q", readBytes, "version-2")
	}
}

func assertOpenWriteNewLifecycle(t *testing.T, root ports.RootHandle, dest pathalg.LocalRootedDest) {
	t.Helper()
	sw, err := root.OpenWriteNew(dest, 0o600)
	requireNoErr(t, "OpenWriteNew", err)
	_, err = sw.Write([]byte("streaming-data"))
	requireNoErr(t, "Write", err)
	requireNoErr(t, "Sync", sw.Sync())
	requireNoErr(t, "Close", sw.Close())
	requireNoErr(t, "second Close", sw.Close())

	_, err = sw.Write([]byte("late"))
	requireErrIs(t, "post-close Write", err, os.ErrClosed)
	requireErrIs(t, "post-close Sync", sw.Sync(), os.ErrClosed)

	_, err = root.OpenWriteNew(dest, 0o600)
	requireErrIs(t, "duplicate OpenWriteNew", err, ports.ErrAlreadyExists)
}

func TestScopedFSRootHandleExpiry(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	dir := mustHostDir(t, t.TempDir())
	sample := mustHostDest(t, "sample.txt")
	requireNoErr(t, "seed", sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(sample, []byte("data"), 0o600)
	}))

	assertExpiredRootHandle(t, newExpiredRootHandle(), sample)

	osRoot, err := os.OpenRoot(dir.Raw())
	requireNoErr(t, "os.OpenRoot", err)
	h := &rootHandle{root: osRoot, flavor: HostLocalPathFlavor()}
	h.active.Store(true)
	_, err = h.Lstat(sample)
	requireNoErr(t, "active Lstat", err)

	h.active.Store(false)
	_ = osRoot.Close()
	assertExpiredRootHandle(t, h, sample)
}

func TestScopedFSSymlinkEscapeRejected(t *testing.T) {
	defer goleak.VerifyNone(t)

	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires developer mode or elevated privileges on Windows")
	}

	sfs := NewScopedFS()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	requireNoErr(t, "WriteFile outside", os.WriteFile(outsideFile, []byte("top-secret"), 0o600))

	rootRaw := t.TempDir()
	rootDir := mustHostDir(t, rootRaw)
	requireNoErr(t, "Symlink leaf", os.Symlink(outsideFile, filepath.Join(rootRaw, "leaf-escape")))
	requireNoErr(t, "Symlink dir", os.Symlink(outsideDir, filepath.Join(rootRaw, "dir-escape")))
	requireNoErr(t, "Symlink root-link", os.Symlink(outsideDir, filepath.Join(rootRaw, "root-link")))

	rootLinkDir := mustHostDir(t, filepath.Join(rootRaw, "root-link"))
	requireErrIs(t, "EnsureRoot(symlink)", sfs.EnsureRoot(rootLinkDir, 0o700), ports.ErrPathEscape)
	requireErrIs(t, "WithRoot(symlink)", sfs.WithRoot(rootLinkDir, func(ports.RootHandle) error { return nil }), ports.ErrPathEscape)
	_, err := sfs.StatSpace(rootLinkDir)
	requireErrIs(t, "StatSpace(symlink)", err, ports.ErrPathEscape)
	_, err = sfs.OpenRandomAccess(rootLinkDir, mustHostDest(t, "secret.txt"), 0o600)
	requireErrIs(t, "OpenRandomAccess(symlink root)", err, ports.ErrPathEscape)
	_, err = sfs.OpenRandomAccessReadOnly(rootLinkDir, mustHostDest(t, "secret.txt"))
	requireErrIs(t, "OpenRandomAccessReadOnly(symlink root)", err, ports.ErrPathEscape)

	leafDest := mustHostDest(t, "leaf-escape")
	dirFileDest := mustHostDest(t, "dir-escape/secret.txt")

	err = sfs.WithRoot(rootDir, func(root ports.RootHandle) error {
		assertSymlinkEscapeInRoot(t, root, leafDest, dirFileDest)
		return nil
	})
	requireNoErr(t, "WithRoot symlink check", err)

	for _, dest := range []pathalg.LocalRootedDest{leafDest, dirFileDest, mustHostDest(t, "dir-escape/new.txt")} {
		_, err := sfs.OpenRandomAccess(rootDir, dest, 0o600)
		requireErrIs(t, "OpenRandomAccess("+dest.SlashPath()+")", err, ports.ErrPathEscape)
		_, err = sfs.OpenRandomAccessReadOnly(rootDir, dest)
		requireErrIs(t, "OpenRandomAccessReadOnly("+dest.SlashPath()+")", err, ports.ErrPathEscape)
	}
	otherRoot := mustHostDir(t, t.TempDir())
	otherFile := mustHostDest(t, "seed.txt")
	requireNoErr(t, "seed otherRoot", sfs.WithRoot(otherRoot, func(root ports.RootHandle) error {
		return root.AtomicReplace(otherFile, []byte("seed"), 0o600)
	}))
	requireErrIs(t, "RenameAcrossDirs(srcDir=symlink)", sfs.RenameAcrossDirs(rootLinkDir, mustHostDest(t, "secret.txt"), otherRoot, mustHostDest(t, "out.txt")), ports.ErrPathEscape)
	requireErrIs(t, "RenameAcrossDirs(dstDir=symlink)", sfs.RenameAcrossDirs(otherRoot, otherFile, rootLinkDir, mustHostDest(t, "out.txt")), ports.ErrPathEscape)
	requireErrIs(t, "RenameAcrossDirs(src=leaf-escape)", sfs.RenameAcrossDirs(rootDir, leafDest, otherRoot, mustHostDest(t, "out.txt")), ports.ErrPathEscape)
	requireErrIs(t, "RenameAcrossDirs(src=dir-escape/secret.txt)", sfs.RenameAcrossDirs(rootDir, dirFileDest, otherRoot, mustHostDest(t, "out.txt")), ports.ErrPathEscape)
	requireErrIs(t, "RenameAcrossDirs(dst=leaf-escape)", sfs.RenameAcrossDirs(otherRoot, otherFile, rootDir, leafDest), ports.ErrPathEscape)
	requireErrIs(t, "RenameAcrossDirs(dst=dir-escape/new.txt)", sfs.RenameAcrossDirs(otherRoot, otherFile, rootDir, mustHostDest(t, "dir-escape/new.txt")), ports.ErrPathEscape)

	got, err := os.ReadFile(outsideFile)
	requireNoErr(t, "ReadFile outside", err)
	if !bytes.Equal(got, []byte("top-secret")) {
		t.Fatalf("external file modified: %q", got)
	}

	// Intra-root parent symlink must also be rejected with ErrPathEscape (parity with SimScopedFS).
	realSub := filepath.Join(rootRaw, "real-sub")
	requireNoErr(t, "Mkdir real-sub", os.Mkdir(realSub, 0o700))
	requireNoErr(t, "WriteFile real-sub/data.bin", os.WriteFile(filepath.Join(realSub, "data.bin"), []byte("ok"), 0o600))
	requireNoErr(t, "Symlink intra-sub", os.Symlink("real-sub", filepath.Join(rootRaw, "intra-sub")))
	intraDest := mustHostDest(t, "intra-sub/data.bin")
	_, err = sfs.OpenRandomAccessReadOnly(rootDir, intraDest)
	requireErrIs(t, "OpenRandomAccessReadOnly(intra-root parent symlink)", err, ports.ErrPathEscape)
	_, err = sfs.OpenRandomAccess(rootDir, intraDest, 0o600)
	requireErrIs(t, "OpenRandomAccess(intra-root parent symlink)", err, ports.ErrPathEscape)
	err = sfs.WithRoot(rootDir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(intraDest)
		requireErrIs(t, "Lstat(intra-root parent symlink)", lErr, ports.ErrPathEscape)
		return nil
	})
	requireNoErr(t, "WithRoot(intra-root parent symlink)", err)
}

func TestOpenVerifiedRootRejectsTOCTOUSwap(t *testing.T) {
	defer goleak.VerifyNone(t)

	origDir := t.TempDir()
	swappedDir := t.TempDir()

	// Normal open matches Lstat and dotFI.
	okRoot, err := openVerifiedRoot(origDir)
	requireNoErr(t, "openVerifiedRoot(origDir)", err)
	requireNoErr(t, "okRoot.Close", okRoot.Close())

	// Simulate directory swap between os.Lstat(origDir) and os.OpenRoot(origDir):
	// openRootFn opens swappedDir instead of origDir, so os.SameFile(fi, dotFI) fails.
	var opened *os.Root
	gotRoot, err := openVerifiedRootWith(origDir, os.Lstat, func(string) (*os.Root, error) {
		r, oErr := os.OpenRoot(swappedDir)
		opened = r
		return r, oErr
	})
	if gotRoot != nil {
		_ = gotRoot.Close()
		t.Fatalf("openVerifiedRootWith returned non-nil root on TOCTOU swap")
	}
	requireErrIs(t, "openVerifiedRootWith(swapped)", err, ports.ErrPathEscape)
	if opened == nil {
		t.Fatal("expected openRootFn to open swappedDir")
	}
	if _, statErr := opened.Stat("."); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("swapped root was not closed on mismatch: Stat(.) err = %v, want os.ErrClosed", statErr)
	}
}

func assertSymlinkEscapeInRoot(t *testing.T, root ports.RootHandle, leafDest, dirFileDest pathalg.LocalRootedDest) {
	t.Helper()
	normalDest := mustHostDest(t, "normal.txt")
	dirLinkDest := mustHostDest(t, "dir-escape")
	requireNoErr(t, "AtomicReplace normal", root.AtomicReplace(normalDest, []byte("ok"), 0o600))

	fi, err := root.Lstat(leafDest)
	requireNoErr(t, "Lstat(leaf-escape)", err)
	if !fi.IsSymlink {
		t.Fatalf("Lstat(leaf-escape).IsSymlink = false, want true")
	}
	_, err = root.Lstat(dirFileDest)
	requireErrIs(t, "Lstat(dir-escape/secret.txt)", err, ports.ErrPathEscape)

	for _, dest := range []pathalg.LocalRootedDest{leafDest, dirFileDest} {
		_, err = root.ReadFile(dest)
		requireErrIs(t, "ReadFile", err, ports.ErrPathEscape)
		_, err = root.OpenRead(dest)
		requireErrIs(t, "OpenRead", err, ports.ErrPathEscape)
		_, err = root.OpenWriteNew(dest, 0o600)
		requireErrIs(t, "OpenWriteNew", err, ports.ErrPathEscape)
		requireErrIs(t, "AtomicReplace", root.AtomicReplace(dest, []byte("pwned"), 0o600), ports.ErrPathEscape)
		requireErrIs(t, "Remove", root.Remove(dest), ports.ErrPathEscape)
		requireErrIs(t, "Rename src", root.Rename(dest, mustHostDest(t, "stolen.txt")), ports.ErrPathEscape)
		requireErrIs(t, "Rename dst", root.Rename(normalDest, dest), ports.ErrPathEscape)
	}
	_, err = root.OpenWriteNew(mustHostDest(t, "dir-escape/new.txt"), 0o600)
	requireErrIs(t, "OpenWriteNew(dir-escape/new.txt)", err, ports.ErrPathEscape)
	requireErrIs(t, "MkdirAll(leaf-escape)", root.MkdirAll(leafDest, 0o700), ports.ErrPathEscape)
	requireErrIs(t, "MkdirAll(dir-escape)", root.MkdirAll(dirLinkDest, 0o700), ports.ErrPathEscape)
	requireErrIs(t, "MkdirAll(dir-escape/sub)", root.MkdirAll(mustHostDest(t, "dir-escape/sub"), 0o700), ports.ErrPathEscape)
	requireErrIs(t, "SyncDir(dir-escape)", root.SyncDir(algebraic.Some(dirLinkDest)), ports.ErrPathEscape)
	requireErrIs(t, "SyncDir(leaf-escape)", root.SyncDir(algebraic.Some(leafDest)), ports.ErrPathEscape)
}

func TestScopedFSRenameAcrossDirs(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	parent := t.TempDir()
	dirA := mustHostDir(t, filepath.Join(parent, "temp"))
	dirB := mustHostDir(t, filepath.Join(parent, "target"))
	requireNoErr(t, "EnsureRoot dirA", sfs.EnsureRoot(dirA, 0o700))
	requireNoErr(t, "EnsureRoot dirB", sfs.EnsureRoot(dirB, 0o700))

	srcSame := mustHostDest(t, "part1.tmp")
	dstSame := mustHostDest(t, "part1.done")
	requireNoErr(t, "seed", sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		return root.AtomicReplace(srcSame, []byte("same-dir"), 0o600)
	}))
	requireNoErr(t, "RenameAcrossDirs same", sfs.RenameAcrossDirs(dirA, srcSame, dirA, dstSame))

	dstSub := mustHostDest(t, "sub/final.bin")
	requireNoErr(t, "MkdirAll sub", sfs.WithRoot(dirB, func(root ports.RootHandle) error {
		return root.MkdirAll(mustHostDest(t, "sub"), 0o700)
	}))
	requireNoErr(t, "RenameAcrossDirs cross-dir", sfs.RenameAcrossDirs(dirA, dstSame, dirB, dstSub))

	requireNoErr(t, "verify src removed", sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		_, err := root.Lstat(dstSame)
		requireErrIs(t, "src removed", err, ports.ErrNotFound)
		return nil
	}))
	requireNoErr(t, "verify dst content", sfs.WithRoot(dirB, func(root ports.RootHandle) error {
		data, err := root.ReadFile(dstSub)
		requireNoErr(t, "ReadFile dstSub", err)
		if !bytes.Equal(data, []byte("same-dir")) {
			t.Fatalf("moved content = %q, want %q", data, "same-dir")
		}
		return nil
	}))
}

func TestScopedFSMkdirAllAndOpenRandomAccessSyncParentOnCreate(t *testing.T) {
	defer goleak.VerifyNone(t)

	rootRaw := t.TempDir()
	osRoot, err := os.OpenRoot(rootRaw)
	requireNoErr(t, "os.OpenRoot", err)
	defer func() { _ = osRoot.Close() }()

	var synced []string
	recordSync := func(_ *os.Root, rel string) error {
		synced = append(synced, rel)
		return nil
	}
	assertSynced := func(label string, want []string) {
		t.Helper()
		if len(synced) != len(want) {
			t.Fatalf("%s synced = %v, want %v", label, synced, want)
		}
		for i := range want {
			if synced[i] != want[i] {
				t.Fatalf("%s synced[%d] = %q, want %q (all=%v)", label, i, synced[i], want[i], synced)
			}
		}
	}

	nestedDest := mustHostDest(t, "a/b/c")
	requireNoErr(t, "mkdir nested", mkdirAllSegmentsInRootWithSync(osRoot, nestedDest.Segments(), 0o750, recordSync))
	assertSynced("mkdir nested create", []string{".", "a", "a/b"})

	synced = nil
	requireNoErr(t, "mkdir nested idempotent", mkdirAllSegmentsInRootWithSync(osRoot, nestedDest.Segments(), 0o750, recordSync))
	assertSynced("mkdir nested idempotent", nil)

	synced = nil
	nestedFile := mustHostDest(t, "a/b/newdir/file.part")
	raf, err := openRandomAccessInRoot(osRoot, nestedFile, 0o600, recordSync)
	requireNoErr(t, "openRandomAccess nested create", err)
	requireNoErr(t, "close nested raf", raf.Close())
	assertSynced("openRandomAccess nested create", []string{"a/b", "a/b/newdir"})

	synced = nil
	raf2, err := openRandomAccessInRoot(osRoot, nestedFile, 0o600, recordSync)
	requireNoErr(t, "openRandomAccess nested reopen", err)
	requireNoErr(t, "close nested raf2", raf2.Close())
	assertSynced("openRandomAccess nested reopen", nil)

	synced = nil
	topFile := mustHostDest(t, "top.part")
	raf3, err := openRandomAccessInRoot(osRoot, topFile, 0o600, recordSync)
	requireNoErr(t, "openRandomAccess top create", err)
	requireNoErr(t, "close top raf", raf3.Close())
	assertSynced("openRandomAccess top create", []string{"."})

	sentinel := errors.New("sync dir boom")
	err = mkdirAllSegmentsInRootWithSync(osRoot, mustHostDest(t, "errdir/child").Segments(), 0o750, func(_ *os.Root, rel string) error {
		if rel == "." {
			return sentinel
		}
		return nil
	})
	requireErrIs(t, "mkdir sync error", err, sentinel)
	if _, statErr := osRoot.Lstat("errdir/child"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("errdir/child should not be created after parent sync failure, Lstat err = %v", statErr)
	}

	_, err = openRandomAccessInRoot(osRoot, mustHostDest(t, "syncfail.part"), 0o600, func(_ *os.Root, _ string) error {
		return sentinel
	})
	requireErrIs(t, "openRandomAccess sync error", err, sentinel)
	sfs := NewScopedFS()
	realDir := mustHostDir(t, t.TempDir())
	realDest := mustHostDest(t, "real/sub/data.part")
	realRAF, err := sfs.OpenRandomAccess(realDir, realDest, 0o600)
	requireNoErr(t, "real OpenRandomAccess create", err)
	requireNoErr(t, "real Close", realRAF.Close())
	realRAF2, err := sfs.OpenRandomAccess(realDir, realDest, 0o600)
	requireNoErr(t, "real OpenRandomAccess reopen", err)
	requireNoErr(t, "real Close 2", realRAF2.Close())
}

type syntheticFileInfo struct {
	name string
	mode fs.FileMode
}

func (f syntheticFileInfo) Name() string       { return f.name }
func (f syntheticFileInfo) Size() int64        { return 0 }
func (f syntheticFileInfo) Mode() fs.FileMode  { return f.mode }
func (f syntheticFileInfo) ModTime() time.Time { return time.Time{} }
func (f syntheticFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f syntheticFileInfo) Sys() any           { return nil }

func TestSymlinkOrReparseSurrogateClassification(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name        string
		fi          fs.FileInfo
		wantWindows bool
		wantUnix    bool
	}{
		{name: "nil", fi: nil, wantWindows: false, wantUnix: false},
		{name: "regular file", fi: syntheticFileInfo{name: "a.txt", mode: 0o644}, wantWindows: false, wantUnix: false},
		{name: "regular dir", fi: syntheticFileInfo{name: "dir", mode: fs.ModeDir | 0o755}, wantWindows: false, wantUnix: false},
		{name: "symlink", fi: syntheticFileInfo{name: "lnk", mode: fs.ModeSymlink | 0o777}, wantWindows: true, wantUnix: true},
		{name: "windows junction mount point", fi: syntheticFileInfo{name: "junc", mode: fs.ModeIrregular | 0o777}, wantWindows: true, wantUnix: false},
		{name: "windows non-surrogate cloud dir", fi: syntheticFileInfo{name: "cloud", mode: fs.ModeDir | fs.ModeIrregular | 0o755}, wantWindows: false, wantUnix: false},
		{name: "socket", fi: syntheticFileInfo{name: "sock", mode: fs.ModeSocket | 0o600}, wantWindows: false, wantUnix: false},
	}

	for _, tc := range cases {
		if got := isWindowsSymlinkOrReparseSurrogate(tc.fi); got != tc.wantWindows {
			t.Errorf("isWindowsSymlinkOrReparseSurrogate(%s) = %v, want %v", tc.name, got, tc.wantWindows)
		}
		wantHost := tc.wantUnix
		if runtime.GOOS == "windows" {
			wantHost = tc.wantWindows
		}
		if got := isSymlinkOrReparseSurrogate(tc.fi); got != wantHost {
			t.Errorf("isSymlinkOrReparseSurrogate(%s) = %v, want %v", tc.name, got, wantHost)
		}
	}

	requireNoErr(t, "verifyRootDirInfo(regular dir)", verifyRootDirInfo("dir", syntheticFileInfo{name: "dir", mode: fs.ModeDir | 0o755}))
	requireErrIs(t, "verifyRootDirInfo(regular file)", verifyRootDirInfo("f", syntheticFileInfo{name: "f", mode: 0o644}), ports.ErrInvalidArgument)
	requireErrIs(t, "verifyRootDirInfo(symlink)", verifyRootDirInfo("lnk", syntheticFileInfo{name: "lnk", mode: fs.ModeSymlink | 0o777}), ports.ErrPathEscape)
	if runtime.GOOS == "windows" {
		requireNoErr(t, "verifyRootDirInfo(cloud dir)", verifyRootDirInfo("cloud", syntheticFileInfo{name: "cloud", mode: fs.ModeDir | fs.ModeIrregular | 0o755}))
		requireErrIs(t, "verifyRootDirInfo(junction)", verifyRootDirInfo("junc", syntheticFileInfo{name: "junc", mode: fs.ModeIrregular | 0o777}), ports.ErrPathEscape)
	}
}
