package tck

import (
	"bytes"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

func checkSyncDir(t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	if err := root.SyncDir(algebraic.None[pathalg.LocalRootedDest]()); err != nil {
		t.Errorf("tck: SyncDir(None): %v", err)
	}
	if err := root.SyncDir(algebraic.Some(mustDest(t, "nested/deep", flavor))); err != nil {
		t.Errorf("tck: SyncDir(Some(nested/deep)): %v", err)
	}
	if err := root.SyncDir(algebraic.Some(mustDest(t, "missing-sync-dir", flavor))); err == nil {
		t.Error("tck: SyncDir of a missing directory must fail")
	}
}

// checkRootHandleOpsRejects calls each RootHandle method directly (never in closures/slices) to satisfy kakeravet/linearlease.
func checkRootHandleOpsRejects(
	t *testing.T,
	h ports.RootHandle,
	prefix string,
	existing, fresh, dir pathalg.LocalRootedDest,
	data []byte,
	includeSyncNone bool,
	targets ...error,
) {
	t.Helper()
	_, err := h.Lstat(existing)
	expectIs(t, prefix+".Lstat", err, targets...)

	_, err = h.ReadFile(existing)
	expectIs(t, prefix+".ReadFile", err, targets...)

	rc, err := h.OpenRead(existing)
	if rc != nil {
		_ = rc.Close()
	}
	expectIs(t, prefix+".OpenRead", err, targets...)

	w, err := h.OpenWriteNew(fresh, tckFilePerm)
	if w != nil {
		_ = w.Close()
	}
	expectIs(t, prefix+".OpenWriteNew", err, targets...)

	expectIs(t, prefix+".MkdirAll", h.MkdirAll(dir, tckDirPerm), targets...)
	expectIs(t, prefix+".AtomicReplace", h.AtomicReplace(fresh, data, tckFilePerm), targets...)
	expectIs(t, prefix+".Rename", h.Rename(existing, fresh), targets...)
	expectIs(t, prefix+".Remove", h.Remove(existing), targets...)
	if includeSyncNone {
		expectIs(t, prefix+".SyncDir(None)", h.SyncDir(algebraic.None[pathalg.LocalRootedDest]()), targets...)
	}
	expectIs(t, prefix+".SyncDir(Some)", h.SyncDir(algebraic.Some(dir)), targets...)
}

func fsExpiredHandle(t *testing.T, f ScopedRootFSFactory) {
	if f.NewExpiredHandle == nil {
		t.Fatal("tck: ScopedRootFSFactory.NewExpiredHandle is required to verify ports.ErrHandleExpired")
	}
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	seed := mustDest(t, "expired/seed.txt", flavor)
	fresh := mustDest(t, "expired/fresh.txt", flavor)
	newDir := mustDest(t, "expired/new-dir", flavor)
	seedData := DeterministicPayload(7, 512)
	writeFile(t, fx.FS, fx.RootA, seed, seedData)

	h := f.NewExpiredHandle(t, fx.FS, fx.RootA)
	if h == nil {
		t.Fatal("tck: NewExpiredHandle returned nil")
	}
	if got := h.Flavor(); got != pathalg.LocalPathFlavorInvalid {
		t.Errorf("tck: expired RootHandle.Flavor() = %v, want LocalPathFlavorInvalid", got)
	}
	checkRootHandleOpsRejects(t, h, "expired RootHandle", seed, fresh, newDir, []byte("must-not-land"), true, ports.ErrHandleExpired)

	expectFile(t, fx.FS, fx.RootA, seed, seedData)
	expectAbsent(t, fx.FS, fx.RootA, fresh)
	expectAbsent(t, fx.FS, fx.RootA, newDir)
}

func fsFlavorMismatch(t *testing.T, f ScopedRootFSFactory) {
	fx := newFSFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	other := oppositeFlavor(flavor)
	fdir := foreignDir(t, flavor)
	fdest := mustDest(t, "tck-mismatch.txt", other)
	good := mustDest(t, "mismatch/good.txt", flavor)
	goodData := DeterministicPayload(8, 256)
	writeFile(t, fx.FS, fx.RootA, good, goodData)

	called := false
	err := fx.FS.WithRoot(fdir, func(ports.RootHandle) error {
		called = true
		return nil
	})
	expectIs(t, "WithRoot(foreign dir)", err, ports.ErrFlavorMismatch)
	if called {
		t.Error("tck: WithRoot(foreign dir) must not invoke the callback")
	}
	raf, err := fx.FS.OpenRandomAccess(fx.RootA, fdest, tckFilePerm)
	if raf != nil {
		_ = raf.Close()
	}
	expectIs(t, "OpenRandomAccess(foreign dest)", err, ports.ErrFlavorMismatch)
	raf, err = fx.FS.OpenRandomAccess(fdir, good, tckFilePerm)
	if raf != nil {
		_ = raf.Close()
	}
	expectIs(t, "OpenRandomAccess(foreign dir)", err, ports.ErrFlavorMismatch)
	raf, err = fx.FS.OpenRandomAccessReadOnly(fx.RootA, fdest)
	if raf != nil {
		_ = raf.Close()
	}
	expectIs(t, "OpenRandomAccessReadOnly(foreign dest)", err, ports.ErrFlavorMismatch)
	raf, err = fx.FS.OpenRandomAccessReadOnly(fdir, good)
	if raf != nil {
		_ = raf.Close()
	}
	expectIs(t, "OpenRandomAccessReadOnly(foreign dir)", err, ports.ErrFlavorMismatch)
	expectIs(t, "RenameAcrossDirs(foreign src dest)", fx.FS.RenameAcrossDirs(fx.RootA, fdest, fx.RootB, good), ports.ErrFlavorMismatch)
	expectIs(t, "RenameAcrossDirs(foreign dst dest)", fx.FS.RenameAcrossDirs(fx.RootA, good, fx.RootB, fdest), ports.ErrFlavorMismatch)
	expectIs(t, "RenameAcrossDirs(foreign src dir)", fx.FS.RenameAcrossDirs(fdir, good, fx.RootB, good), ports.ErrFlavorMismatch)
	expectIs(t, "RenameAcrossDirs(foreign dst dir)", fx.FS.RenameAcrossDirs(fx.RootA, good, fdir, good), ports.ErrFlavorMismatch)

	err = fx.FS.WithRoot(fx.RootA, func(root ports.RootHandle) error {
		checkHandleMismatch(t, root, good, fdest)
		return nil
	})
	if err != nil {
		t.Fatalf("tck: WithRoot(RootA) mismatch checks: %v", err)
	}
	expectFile(t, fx.FS, fx.RootA, good, goodData)
	expectAbsent(t, fx.FS, fx.RootB, good)
}

func checkHandleMismatch(t *testing.T, root ports.RootHandle, good, fdest pathalg.LocalRootedDest) {
	t.Helper()
	checkRootHandleOpsRejects(t, root, "RootHandle(foreign dest)", fdest, fdest, fdest, []byte("x"), false, ports.ErrFlavorMismatch)
	expectIs(t, "RootHandle.Rename(good, foreign)", root.Rename(good, fdest), ports.ErrFlavorMismatch)

	var zero pathalg.LocalRootedDest
	checkRootHandleOpsRejects(t, root, "RootHandle(zero dest)", zero, zero, zero, []byte("x"), false, ports.ErrInvalidArgument, ports.ErrFlavorMismatch)
}

func fsSymlinkEscape(t *testing.T, f ScopedRootFSFactory) {
	if f.CreateEscapeSymlink == nil {
		t.Skip("tck: ScopedRootFSFactory.CreateEscapeSymlink not provided")
	}
	fx := newFSFixture(t, f)
	esc, ok, err := f.CreateEscapeSymlink(t, fx, fx.RootA)
	if err != nil {
		t.Fatalf("tck: CreateEscapeSymlink: %v", err)
	}
	if !ok {
		t.Skip("tck: escape symlinks unsupported by this fixture")
	}
	if !esc.FileLink.IsValid() || !esc.DirLink.IsValid() || esc.OutsideName == "" ||
		len(esc.OutsideContent) == 0 || esc.OutsideFingerprint == nil {
		t.Fatal("tck: EscapeSymlinkFixture is incomplete")
	}
	flavor := fx.FS.LocalPathFlavor()
	viaDir := mustDest(t, esc.DirLink.SlashPath()+"/"+esc.OutsideName, flavor)
	plantViaDir := mustDest(t, esc.DirLink.SlashPath()+"/tck-planted.txt", flavor)
	subViaDir := mustDest(t, esc.DirLink.SlashPath()+"/tck-sub", flavor)
	inside := mustDest(t, "escape-inside.txt", flavor)
	inRootB := mustDest(t, "escape-rootb.txt", flavor)
	writeFile(t, fx.FS, fx.RootA, inside, []byte("inside"))
	writeFile(t, fx.FS, fx.RootB, inRootB, []byte("rootb"))
	before := esc.OutsideFingerprint(t)

	checkEscapeRandomAccess(t, fx, esc.FileLink, viaDir, plantViaDir)
	checkEscapeRenameAcrossDirs(t, fx, esc.FileLink, viaDir, plantViaDir, inside, inRootB, flavor)

	err = fx.FS.WithRoot(fx.RootA, func(root ports.RootHandle) error {
		info, lerr := root.Lstat(esc.FileLink)
		if lerr != nil {
			t.Errorf("tck: Lstat(%q) of escaping symlink failed: %v", esc.FileLink.SlashPath(), lerr)
		} else if !info.IsSymlink {
			t.Errorf("tck: Lstat(%q).IsSymlink = false for escaping symlink", esc.FileLink.SlashPath())
		}
		for _, dest := range []pathalg.LocalRootedDest{esc.FileLink, viaDir} {
			checkEscapeRead(t, root, dest, esc.OutsideContent)
		}
		checkEscapeWrites(t, root, esc.DirLink, viaDir, plantViaDir, subViaDir, inside, flavor)
		_ = root.AtomicReplace(esc.FileLink, []byte("replaced-link"), tckFilePerm)
		_ = root.Remove(esc.FileLink)
		return nil
	})
	if err != nil {
		t.Fatalf("tck: WithRoot(RootA) escape checks: %v", err)
	}
	expectFile(t, fx.FS, fx.RootA, inside, []byte("inside"))
	expectFile(t, fx.FS, fx.RootB, inRootB, []byte("rootb"))
	if after := esc.OutsideFingerprint(t); after != before {
		t.Errorf("tck: symlink escape modified state outside the root: fingerprint %q -> %q", before, after)
	}
}

func checkEscapeRead(t *testing.T, root ports.RootHandle, dest pathalg.LocalRootedDest, secret []byte) {
	t.Helper()
	data, err := root.ReadFile(dest)
	expectIs(t, "ReadFile("+dest.SlashPath()+") through escaping symlink", err, ports.ErrPathEscape)
	if bytes.Contains(data, secret) {
		t.Errorf("tck: ReadFile(%q) leaked outside secret content", dest.SlashPath())
	}
	rc, err := root.OpenRead(dest)
	if rc != nil {
		_ = rc.Close()
	}
	expectIs(t, "OpenRead("+dest.SlashPath()+") through escaping symlink", err, ports.ErrPathEscape)
}

func checkEscapeWrites(
	t *testing.T,
	root ports.RootHandle,
	dirLink, viaDir, plantViaDir, subViaDir, inside pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
) {
	t.Helper()
	expectIs(t, "AtomicReplace(via dir link)", root.AtomicReplace(plantViaDir, []byte("x"), tckFilePerm), ports.ErrPathEscape)
	expectIs(t, "MkdirAll(via dir link)", root.MkdirAll(subViaDir, tckDirPerm), ports.ErrPathEscape)
	expectIs(t, "Remove(via dir link)", root.Remove(viaDir), ports.ErrPathEscape)
	expectIs(t, "Rename(outside -> inside)", root.Rename(viaDir, mustDest(t, "escape-stolen.txt", flavor)), ports.ErrPathEscape)
	expectIs(t, "Rename(inside -> outside)", root.Rename(inside, plantViaDir), ports.ErrPathEscape)
	expectIs(t, "SyncDir(Some(dir link))", root.SyncDir(algebraic.Some(dirLink)), ports.ErrPathEscape)

	w, err := root.OpenWriteNew(plantViaDir, tckFilePerm)
	if w != nil {
		_ = w.Close()
	}
	expectIs(t, "OpenWriteNew(via dir link)", err, ports.ErrPathEscape)
}

func checkEscapeRandomAccess(t *testing.T, fx ScopedRootFSFixture, targets ...pathalg.LocalRootedDest) {
	t.Helper()
	for _, dest := range targets {
		raf, err := fx.FS.OpenRandomAccess(fx.RootA, dest, tckFilePerm)
		if raf != nil {
			_ = raf.Close()
		}
		expectIs(t, "OpenRandomAccess("+dest.SlashPath()+") through escaping symlink", err, ports.ErrPathEscape)

		ro, err := fx.FS.OpenRandomAccessReadOnly(fx.RootA, dest)
		if ro != nil {
			_ = ro.Close()
		}
		expectIs(t, "OpenRandomAccessReadOnly("+dest.SlashPath()+") through escaping symlink", err, ports.ErrPathEscape)
	}
}

func checkEscapeRenameAcrossDirs(
	t *testing.T,
	fx ScopedRootFSFixture,
	fileLink, viaDir, plantViaDir, inside, inRootB pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
) {
	t.Helper()
	dstInB := mustDest(t, "escape-stolen-cross.txt", flavor)
	expectIs(t, "RenameAcrossDirs(src file link -> RootB)", fx.FS.RenameAcrossDirs(fx.RootA, fileLink, fx.RootB, dstInB), ports.ErrPathEscape)
	expectIs(t, "RenameAcrossDirs(src via dir link -> RootB)", fx.FS.RenameAcrossDirs(fx.RootA, viaDir, fx.RootB, dstInB), ports.ErrPathEscape)
	expectIs(t, "RenameAcrossDirs(RootA inside -> via dir link)", fx.FS.RenameAcrossDirs(fx.RootA, inside, fx.RootA, plantViaDir), ports.ErrPathEscape)
	expectIs(t, "RenameAcrossDirs(RootB -> RootA via dir link)", fx.FS.RenameAcrossDirs(fx.RootB, inRootB, fx.RootA, plantViaDir), ports.ErrPathEscape)
	expectAbsent(t, fx.FS, fx.RootB, dstInB)
}
