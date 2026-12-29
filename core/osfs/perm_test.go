package osfs

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func TestTightenOwnerOnlyDirAndFile(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	rootRaw := t.TempDir()
	stateRaw := filepath.Join(rootRaw, "state")
	requireNoErr(t, "MkdirAll", os.MkdirAll(stateRaw, 0o755))
	stateDir := mustHostDir(t, stateRaw)

	if runtime.GOOS != "windows" {
		requireNoErr(t, "Chmod dir", os.Chmod(stateRaw, 0o755))
	}
	requireNoErr(t, "TightenDirOwnerOnly", sfs.TightenDirOwnerOnly(stateDir))
	assertUnixPermIfNotWindows(t, stateRaw, 0o700)

	nestedSub := mustHostDest(t, "db")
	dbFile := mustHostDest(t, "db/kakera.db")
	requireNoErr(t, "seed db", sfs.WithRoot(stateDir, func(root ports.RootHandle) error {
		if err := root.MkdirAll(nestedSub, 0o755); err != nil {
			return err
		}
		return root.AtomicReplace(dbFile, []byte("sqlite-bytes"), 0o644)
	}))

	dbPath, err := JoinHostPath(stateDir, dbFile)
	requireNoErr(t, "JoinHostPath", err)
	if runtime.GOOS != "windows" {
		requireNoErr(t, "Chmod file", os.Chmod(dbPath, 0o644))
	}
	requireNoErr(t, "TightenFileOwnerOnly", sfs.TightenFileOwnerOnly(stateDir, dbFile))
	assertUnixPermIfNotWindows(t, dbPath, 0o600)

	requireErrIs(t, "TightenDirOwnerOnly(file)", sfs.TightenDirOwnerOnly(mustHostDir(t, dbPath)), ports.ErrInvalidArgument)
	requireErrIs(t, "TightenDirOwnerOnly(missing)", sfs.TightenDirOwnerOnly(mustHostDir(t, filepath.Join(rootRaw, "absent"))), ports.ErrNotFound)
	requireErrIs(t, "TightenFileOwnerOnly(dir)", sfs.TightenFileOwnerOnly(stateDir, nestedSub), ports.ErrInvalidArgument)
	requireErrIs(t, "TightenFileOwnerOnly(missing)", sfs.TightenFileOwnerOnly(stateDir, mustHostDest(t, "missing.db")), ports.ErrNotFound)
	requireErrIs(t, "TightenDirOwnerOnly(wrong flavor)", sfs.TightenDirOwnerOnly(oppositeFlavorDir(t)), ports.ErrFlavorMismatch)
	requireErrIs(t, "TightenFileOwnerOnly(wrong flavor)", sfs.TightenFileOwnerOnly(stateDir, oppositeFlavorDest(t)), ports.ErrFlavorMismatch)
}

func TestTightenOwnerOnlyRejectsSymlinks(t *testing.T) {
	defer goleak.VerifyNone(t)

	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires developer mode or elevated privileges on Windows")
	}

	sfs := NewScopedFS()
	rootRaw := t.TempDir()
	stateRaw := filepath.Join(rootRaw, "state")
	requireNoErr(t, "MkdirAll", os.MkdirAll(stateRaw, 0o755))
	stateDir := mustHostDir(t, stateRaw)

	outsideFile := filepath.Join(t.TempDir(), "victim.txt")
	requireNoErr(t, "WriteFile outside", os.WriteFile(outsideFile, []byte("x"), 0o644))
	requireNoErr(t, "Symlink file", os.Symlink(outsideFile, filepath.Join(stateRaw, "link.db")))
	requireErrIs(t, "TightenFileOwnerOnly(symlink)", sfs.TightenFileOwnerOnly(stateDir, mustHostDest(t, "link.db")), ports.ErrPathEscape)

	secretFile := filepath.Join(stateRaw, "secret.db")
	requireNoErr(t, "WriteFile secret", os.WriteFile(secretFile, []byte("secret"), 0o644))
	requireNoErr(t, "Chmod secret", os.Chmod(secretFile, 0o644))

	linkDir := filepath.Join(rootRaw, "dirlink")
	requireNoErr(t, "Symlink dir", os.Symlink(stateRaw, linkDir))
	requireErrIs(t, "TightenDirOwnerOnly(symlink)", sfs.TightenDirOwnerOnly(mustHostDir(t, linkDir)), ports.ErrPathEscape)
	requireErrIs(t, "TightenFileOwnerOnly(symlink dir)", sfs.TightenFileOwnerOnly(mustHostDir(t, linkDir), mustHostDest(t, "secret.db")), ports.ErrPathEscape)
	assertUnixPermIfNotWindows(t, secretFile, 0o644)
}

func assertUnixPermIfNotWindows(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	fi, err := os.Lstat(path)
	requireNoErr(t, "Lstat", err)
	if fi.Mode().Perm() != want {
		t.Fatalf("%s mode = %o, want %o", path, fi.Mode().Perm(), want)
	}
}
