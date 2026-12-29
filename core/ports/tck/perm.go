package tck

import (
	"io/fs"
	"testing"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

type PermissionTightenerSymlinks struct {
	FileLink pathalg.LocalRootedDest
	DirLink  pathalg.LocalDir
}

type PermissionTightenerFixture struct {
	FS             ports.ScopedRootFS
	Tightener      ports.PermissionTightener
	Root           pathalg.LocalDir
	CheckModes     bool
	VerifyDirMode  func(t *testing.T, dir pathalg.LocalDir, want fs.FileMode)
	CreateSymlinks func(t *testing.T, root pathalg.LocalDir) (PermissionTightenerSymlinks, bool, error)
}

type PermissionTightenerFactory struct {
	New    func(t *testing.T) PermissionTightenerFixture
	Bubble Bubble
}

func RunPermissionTightenerSuite(t *testing.T, factory PermissionTightenerFactory) {
	t.Helper()
	if factory.New == nil {
		t.Fatal("tck: PermissionTightenerFactory.New is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, PermissionTightenerFactory)
	}{
		{"OwnerOnlyDirAndFile", permOwnerOnlyDirAndFile},
		{"KindMismatchAndMissing", permKindMismatchAndMissing},
		{"InvalidAndFlavorMismatch", permInvalidAndFlavorMismatch},
		{"RejectsSymlinks", permRejectsSymlinks},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func newPermFixture(t *testing.T, f PermissionTightenerFactory) PermissionTightenerFixture {
	t.Helper()
	fx := f.New(t)
	if fx.FS == nil || fx.Tightener == nil || !fx.Root.IsValid() {
		t.Fatal("tck: PermissionTightenerFixture requires FS, Tightener, and valid Root")
	}
	if err := fx.FS.EnsureRoot(fx.Root, tckDirPerm); err != nil {
		t.Fatalf("tck: EnsureRoot(PermissionTightenerFixture.Root): %v", err)
	}
	return fx
}

func permOwnerOnlyDirAndFile(t *testing.T, f PermissionTightenerFactory) {
	fx := newPermFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()

	if err := fx.Tightener.TightenDirOwnerOnly(fx.Root); err != nil {
		t.Fatalf("tck: TightenDirOwnerOnly(Root): %v", err)
	}
	if fx.CheckModes && fx.VerifyDirMode != nil {
		fx.VerifyDirMode(t, fx.Root, 0o700)
	}

	subDir := mustDest(t, "state", flavor)
	fileDest := mustDest(t, "state/kakera.db", flavor)
	err := fx.FS.WithRoot(fx.Root, func(root ports.RootHandle) error {
		if mErr := root.MkdirAll(subDir, tckDirPerm); mErr != nil {
			return mErr
		}
		return root.AtomicReplace(fileDest, []byte("secret-state"), tckFilePerm)
	})
	if err != nil {
		t.Fatalf("tck: seed state file: %v", err)
	}

	if err := fx.Tightener.TightenFileOwnerOnly(fx.Root, fileDest); err != nil {
		t.Fatalf("tck: TightenFileOwnerOnly(%q): %v", fileDest.SlashPath(), err)
	}
	if fx.CheckModes {
		err := fx.FS.WithRoot(fx.Root, func(root ports.RootHandle) error {
			info, lErr := root.Lstat(fileDest)
			if lErr != nil {
				return lErr
			}
			if got := info.Mode.Perm(); got != 0o600 {
				t.Errorf("tck: tightened file mode = %o, want 0600", got)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("tck: Lstat tightened file: %v", err)
		}
	}
}

func permKindMismatchAndMissing(t *testing.T, f PermissionTightenerFactory) {
	fx := newPermFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()

	subDir := mustDest(t, "subdir", flavor)
	regular := mustDest(t, "regular.db", flavor)
	err := fx.FS.WithRoot(fx.Root, func(root ports.RootHandle) error {
		if mErr := root.MkdirAll(subDir, tckDirPerm); mErr != nil {
			return mErr
		}
		return root.AtomicReplace(regular, []byte("data"), tckFilePerm)
	})
	if err != nil {
		t.Fatalf("tck: seed entries: %v", err)
	}

	expectIs(t, "TightenDirOwnerOnly(regular file)", fx.Tightener.TightenDirOwnerOnly(childDir(t, fx.Root, "regular.db")), ports.ErrInvalidArgument)
	expectIs(t, "TightenDirOwnerOnly(missing dir)", fx.Tightener.TightenDirOwnerOnly(childDir(t, fx.Root, "absent")), ports.ErrNotFound)
	expectIs(t, "TightenFileOwnerOnly(directory)", fx.Tightener.TightenFileOwnerOnly(fx.Root, subDir), ports.ErrInvalidArgument)
	expectIs(t, "TightenFileOwnerOnly(missing file)", fx.Tightener.TightenFileOwnerOnly(fx.Root, mustDest(t, "missing.db", flavor)), ports.ErrNotFound)
}

func permInvalidAndFlavorMismatch(t *testing.T, f PermissionTightenerFactory) {
	fx := newPermFixture(t, f)
	flavor := fx.FS.LocalPathFlavor()
	validDest := mustDest(t, "sample.db", flavor)
	writeFile(t, fx.FS, fx.Root, validDest, []byte("ok"))

	var zeroDir pathalg.LocalDir
	var zeroDest pathalg.LocalRootedDest
	expectInvalid(t, "TightenDirOwnerOnly(zero)", fx.Tightener.TightenDirOwnerOnly(zeroDir))
	expectInvalid(t, "TightenFileOwnerOnly(zero dir)", fx.Tightener.TightenFileOwnerOnly(zeroDir, validDest))
	expectInvalid(t, "TightenFileOwnerOnly(zero dest)", fx.Tightener.TightenFileOwnerOnly(fx.Root, zeroDest))

	otherFlavor := oppositeFlavor(flavor)
	foreignDest := mustDest(t, "sample.db", otherFlavor)
	expectIs(t, "TightenDirOwnerOnly(foreign flavor)", fx.Tightener.TightenDirOwnerOnly(foreignDir(t, flavor)), ports.ErrFlavorMismatch)
	expectIs(t, "TightenFileOwnerOnly(foreign dir)", fx.Tightener.TightenFileOwnerOnly(foreignDir(t, flavor), validDest), ports.ErrFlavorMismatch)
	expectIs(t, "TightenFileOwnerOnly(foreign dest)", fx.Tightener.TightenFileOwnerOnly(fx.Root, foreignDest), ports.ErrFlavorMismatch)
}

func permRejectsSymlinks(t *testing.T, f PermissionTightenerFactory) {
	fx := newPermFixture(t, f)
	if fx.CreateSymlinks == nil {
		t.Skip("tck: PermissionTightenerFixture.CreateSymlinks not provided")
	}
	links, ok, err := fx.CreateSymlinks(t, fx.Root)
	if err != nil {
		t.Fatalf("tck: CreateSymlinks: %v", err)
	}
	if !ok {
		t.Skip("tck: symlinks unavailable in this environment")
	}
	validDest := mustDest(t, "target.db", fx.FS.LocalPathFlavor())
	writeFile(t, fx.FS, fx.Root, validDest, []byte("secret-state"))
	expectIs(t, "TightenFileOwnerOnly(symlink)", fx.Tightener.TightenFileOwnerOnly(fx.Root, links.FileLink), ports.ErrPathEscape)
	expectIs(t, "TightenFileOwnerOnly(symlink dir)", fx.Tightener.TightenFileOwnerOnly(links.DirLink, validDest), ports.ErrPathEscape)
	expectIs(t, "TightenDirOwnerOnly(symlink)", fx.Tightener.TightenDirOwnerOnly(links.DirLink), ports.ErrPathEscape)
}
