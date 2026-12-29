package osfs

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func TestResolveLocalDirSplitLocalFileAndJoinHostPath(t *testing.T) {
	defer goleak.VerifyNone(t)

	dir, err := ResolveLocalDir(".")
	requireNoErr(t, "ResolveLocalDir(.)", err)
	if !dir.IsValid() || dir.Flavor() != HostLocalPathFlavor() {
		t.Fatalf("ResolveLocalDir(.) = %+v", dir)
	}

	tmp := t.TempDir()
	absDir, err := ResolveLocalDir(tmp)
	requireNoErr(t, "ResolveLocalDir(tmp)", err)
	if absDir.Raw() != filepath.Clean(tmp) {
		t.Fatalf("ResolveLocalDir(tmp) = %q, want %q", absDir.Raw(), filepath.Clean(tmp))
	}

	for _, bad := range []string{"", "bad\x00path", string([]byte{0xff, 0xfe})} {
		_, err = ResolveLocalDir(bad)
		requireErrIs(t, "ResolveLocalDir bad", err, ports.ErrInvalidArgument)
		_, _, err = SplitLocalFile(bad)
		requireErrIs(t, "SplitLocalFile bad", err, ports.ErrInvalidArgument)
	}
	for _, badFile := range []string{".", "..", filepath.Join(tmp, ".") + string(os.PathSeparator), tmp + string(os.PathSeparator)} {
		_, _, err = SplitLocalFile(badFile)
		requireErrIs(t, "SplitLocalFile badFile", err, ports.ErrInvalidArgument)
	}

	gotDir, gotDest, err := SplitLocalFile(filepath.Join(tmp, "config.yaml"))
	requireNoErr(t, "SplitLocalFile", err)
	if !gotDir.Equal(absDir) || gotDest.SlashPath() != "config.yaml" {
		t.Fatalf("SplitLocalFile = (%q, %q)", gotDir, gotDest)
	}

	nestedDest := mustHostDest(t, "sub/db.sqlite")
	joined, err := JoinHostPath(absDir, nestedDest)
	requireNoErr(t, "JoinHostPath", err)
	if want := filepath.Join(absDir.Raw(), "sub", "db.sqlite"); joined != want {
		t.Fatalf("JoinHostPath = %q, want %q", joined, want)
	}

	_, err = JoinHostPath(oppositeFlavorDir(t), nestedDest)
	requireErrIs(t, "JoinHostPath wrong dir flavor", err, ports.ErrFlavorMismatch)
	_, err = JoinHostPath(absDir, oppositeFlavorDest(t))
	requireErrIs(t, "JoinHostPath wrong dest flavor", err, ports.ErrFlavorMismatch)
	var zeroDir pathalg.LocalDir
	_, err = JoinHostPath(zeroDir, nestedDest)
	requireErrIs(t, "JoinHostPath zero dir", err, ports.ErrInvalidArgument)
}

func TestOpenReadOnlyFS(t *testing.T) {
	defer goleak.VerifyNone(t)

	rootRaw := t.TempDir()
	requireNoErr(t, "MkdirAll", os.MkdirAll(filepath.Join(rootRaw, "assets"), 0o700))
	requireNoErr(t, "WriteFile", os.WriteFile(filepath.Join(rootRaw, "assets", "index.html"), []byte("<h1>Kakera</h1>"), 0o600))

	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "secret.txt")
		requireNoErr(t, "WriteFile outside", os.WriteFile(outside, []byte("secret"), 0o600))
		requireNoErr(t, "Symlink", os.Symlink(outside, filepath.Join(rootRaw, "escape.txt")))

		rootLink := filepath.Join(t.TempDir(), "root-link")
		requireNoErr(t, "Symlink root", os.Symlink(rootRaw, rootLink))
		_, _, symErr := OpenReadOnlyFS(mustHostDir(t, rootLink))
		requireErrIs(t, "OpenReadOnlyFS symlink root", symErr, ports.ErrPathEscape)
	}

	_, _, err := OpenReadOnlyFS(oppositeFlavorDir(t))
	requireErrIs(t, "OpenReadOnlyFS wrong flavor", err, ports.ErrFlavorMismatch)

	roFS, closer, err := OpenReadOnlyFS(mustHostDir(t, rootRaw))
	requireNoErr(t, "OpenReadOnlyFS", err)
	data, err := fs.ReadFile(roFS, "assets/index.html")
	requireNoErr(t, "fs.ReadFile", err)
	if !bytes.Equal(data, []byte("<h1>Kakera</h1>")) {
		t.Fatalf("ReadFile = %q", data)
	}
	if runtime.GOOS != "windows" {
		if _, err := fs.ReadFile(roFS, "escape.txt"); err == nil {
			t.Fatalf("expected escaping symlink read to fail in OpenReadOnlyFS")
		}
	}
	requireNoErr(t, "Close", closer.Close())
	requireNoErr(t, "second Close", closer.Close())
	if _, err := fs.ReadFile(roFS, "assets/index.html"); err == nil {
		t.Fatalf("expected read after Close to fail")
	}
}

func TestRotatingLogWriterValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	dir := mustHostDir(t, t.TempDir())
	dest := mustHostDest(t, "logs/kakera.log")

	_, err := NewRotatingLogWriter(nil, dir, dest, 100, 2)
	requireErrIs(t, "nil sfs", err, ports.ErrInvalidArgument)
	_, err = NewRotatingLogWriter(sfs, dir, dest, 0, 2)
	requireErrIs(t, "maxBytes=0", err, ports.ErrInvalidArgument)
	_, err = NewRotatingLogWriter(sfs, dir, dest, 100, -1)
	requireErrIs(t, "maxBackups=-1", err, ports.ErrInvalidArgument)
	_, err = NewRotatingLogWriter(sfs, dir, oppositeFlavorDest(t), 100, 2)
	requireErrIs(t, "wrong flavor", err, ports.ErrFlavorMismatch)

	longBase := mustHostDest(t, strings.Repeat("a", pathalg.MaxComponentBytes))
	_, err = NewRotatingLogWriter(sfs, dir, longBase, 100, 1)
	requireErrIs(t, "overlong backup filename", err, ports.ErrInvalidArgument)
}

func TestRotatingLogWriterRejectsSymlinkRootAndNonRegularTargets(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	rootRaw := t.TempDir()
	rootDir := mustHostDir(t, rootRaw)

	dirTarget := mustHostDest(t, "logs/existing-dir")
	requireNoErr(t, "MkdirAll dir target", os.MkdirAll(filepath.Join(rootRaw, "logs", "existing-dir"), 0o700))
	_, err := NewRotatingLogWriter(sfs, rootDir, dirTarget, 1024, 1)
	requireErrIs(t, "directory log target", err, ports.ErrInvalidArgument)

	if runtime.GOOS == "windows" {
		return
	}

	rootLinkRaw := filepath.Join(t.TempDir(), "log-root-link")
	requireNoErr(t, "Symlink log root", os.Symlink(rootRaw, rootLinkRaw))
	rootLinkDir := mustHostDir(t, rootLinkRaw)

	_, err = NewRotatingLogWriter(sfs, rootLinkDir, mustHostDest(t, "app.log"), 1024, 1)
	requireErrIs(t, "NewRotatingLogWriter symlink root", err, ports.ErrPathEscape)

	// Verify openLocked itself rejects a symlink root (e.g. if root is swapped before rotation).
	w := &rotatingLogWriter{
		sfs:        sfs,
		dir:        rootLinkDir,
		dest:       mustHostDest(t, "app.log"),
		maxBytes:   1024,
		maxBackups: 1,
	}
	requireErrIs(t, "openLocked symlink root", w.openLocked(), ports.ErrPathEscape)

	outside := filepath.Join(t.TempDir(), "outside.log")
	requireNoErr(t, "WriteFile outside", os.WriteFile(outside, []byte("outside"), 0o600))
	requireNoErr(t, "Symlink log leaf", os.Symlink(outside, filepath.Join(rootRaw, "escape.log")))
	_, err = NewRotatingLogWriter(sfs, rootDir, mustHostDest(t, "escape.log"), 1024, 1)
	requireErrIs(t, "NewRotatingLogWriter symlink leaf", err, ports.ErrPathEscape)
}

func TestRotatingLogWriterRotationAndConcurrency(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	dir := mustHostDir(t, t.TempDir())
	dest := mustHostDest(t, "logs/kakera.log")

	w, err := NewRotatingLogWriter(sfs, dir, dest, 20, 2)
	requireNoErr(t, "NewRotatingLogWriter", err)

	for _, ln := range []string{"line-000001\n", "line-000002\n", "line-000003\n", "line-000004\n"} {
		n, wErr := w.Write([]byte(ln))
		requireNoErr(t, "Write", wErr)
		if n != len(ln) {
			t.Fatalf("Write len = %d, want %d", n, len(ln))
		}
	}
	requireNoErr(t, "Close", w.Close())
	requireNoErr(t, "second Close", w.Close())
	_, err = w.Write([]byte("after-close\n"))
	requireErrIs(t, "Write after close", err, os.ErrClosed)

	requireNoErr(t, "verify rotated files", sfs.WithRoot(dir, func(root ports.RootHandle) error {
		assertLogContents(t, root, dest, "line-000004\n")
		assertLogContents(t, root, mustHostDest(t, "logs/kakera.log.1"), "line-000003\n")
		assertLogContents(t, root, mustHostDest(t, "logs/kakera.log.2"), "line-000002\n")
		_, lErr := root.Lstat(mustHostDest(t, "logs/kakera.log.3"))
		requireErrIs(t, "backup .3 absent", lErr, ports.ErrNotFound)
		return nil
	}))

	assertRotatingLogZeroBackups(t, sfs, dir)
	assertRotatingLogConcurrent(t, sfs, dir)
}

func assertLogContents(t *testing.T, root ports.RootHandle, dest pathalg.LocalRootedDest, want string) {
	t.Helper()
	got, err := root.ReadFile(dest)
	requireNoErr(t, "ReadFile("+dest.SlashPath()+")", err)
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", dest.SlashPath(), got, want)
	}
}

func assertRotatingLogZeroBackups(t *testing.T, sfs *ScopedFS, dir pathalg.LocalDir) {
	t.Helper()
	noBackupDest := mustHostDest(t, "logs/nobackup.log")
	w0, err := NewRotatingLogWriter(sfs, dir, noBackupDest, 10, 0)
	requireNoErr(t, "NewRotatingLogWriter(0)", err)
	_, err = w0.Write([]byte("12345678"))
	requireNoErr(t, "Write 1", err)
	_, err = w0.Write([]byte("abcdefgh"))
	requireNoErr(t, "Write 2", err)
	requireNoErr(t, "Close w0", w0.Close())

	requireNoErr(t, "verify nobackup", sfs.WithRoot(dir, func(root ports.RootHandle) error {
		assertLogContents(t, root, noBackupDest, "abcdefgh")
		_, lErr := root.Lstat(mustHostDest(t, "logs/nobackup.log.1"))
		requireErrIs(t, "no .1 backup", lErr, ports.ErrNotFound)
		return nil
	}))
}

func assertRotatingLogConcurrent(t *testing.T, sfs *ScopedFS, dir pathalg.LocalDir) {
	t.Helper()
	concDest := mustHostDest(t, "logs/concurrent.log")
	wc, err := NewRotatingLogWriter(sfs, dir, concDest, 64, 3)
	requireNoErr(t, "NewRotatingLogWriter(concurrent)", err)
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 8 {
			if gErr := n.Go(func(context.Context) error {
				for range 10 {
					if _, wErr := wc.Write([]byte("0123456789abcdef\n")); wErr != nil {
						return wErr
					}
				}
				return nil
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
	requireNoErr(t, "concurrent log writes", err)
	requireNoErr(t, "Close wc", wc.Close())
}

func TestCreateTempDirLifecycleAndPermissions(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	dir, cleanup, err := CreateTempDir("kakera-direct-*")
	requireNoErr(t, "CreateTempDir(wildcard)", err)
	t.Cleanup(func() { _ = cleanup() })

	if !dir.IsValid() || dir.Flavor() != HostLocalPathFlavor() {
		t.Fatalf("CreateTempDir returned invalid dir: %+v", dir)
	}
	fi, err := os.Lstat(dir.Raw())
	requireNoErr(t, "Lstat temp dir", err)
	if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		t.Fatalf("temp dir mode = %v, want real directory", fi.Mode())
	}
	if !strings.HasPrefix(filepath.Base(dir.Raw()), "kakera-direct-") {
		t.Fatalf("temp dir base = %q, want prefix %q", filepath.Base(dir.Raw()), "kakera-direct-")
	}
	assertUnixPermIfNotWindows(t, dir.Raw(), 0o700)

	nestedDir := mustHostDest(t, "nested/state")
	nestedFile := mustHostDest(t, "nested/state/kakera.db")
	requireNoErr(t, "populate temp dir via ScopedFS", sfs.WithRoot(dir, func(root ports.RootHandle) error {
		if err := root.MkdirAll(nestedDir, 0o700); err != nil {
			return err
		}
		return root.AtomicReplace(nestedFile, []byte("ephemeral-db"), 0o600)
	}))

	requireNoErr(t, "first cleanup", cleanup())
	if _, statErr := os.Lstat(dir.Raw()); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("Lstat after cleanup = %v, want fs.ErrNotExist", statErr)
	}
	requireNoErr(t, "second idempotent cleanup", cleanup())

	dir2, cleanup2, err := CreateTempDir("kakera-plain-")
	requireNoErr(t, "CreateTempDir(plain)", err)
	t.Cleanup(func() { _ = cleanup2() })
	assertUnixPermIfNotWindows(t, dir2.Raw(), 0o700)
	requireNoErr(t, "external RemoveAll", os.RemoveAll(dir2.Raw()))
	requireNoErr(t, "cleanup already removed", cleanup2())
	requireNoErr(t, "cleanup already removed again", cleanup2())

	dir3, cleanup3, err := CreateTempDir("kakera-concurrent-*")
	requireNoErr(t, "CreateTempDir(concurrent)", err)
	t.Cleanup(func() { _ = cleanup3() })
	requireNoErr(t, "seed concurrent dir", sfs.WithRoot(dir3, func(root ports.RootHandle) error {
		return root.AtomicReplace(mustHostDest(t, "file.txt"), []byte("data"), 0o600)
	}))
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 8 {
			if gErr := n.Go(func(context.Context) error {
				return cleanup3()
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
	requireNoErr(t, "concurrent cleanup", err)
	if _, statErr := os.Lstat(dir3.Raw()); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("Lstat after concurrent cleanup = %v, want fs.ErrNotExist", statErr)
	}
}

func TestCreateTempDirValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	invalidPatterns := []struct {
		name    string
		pattern string
	}{
		{name: "empty", pattern: ""},
		{name: "spaces only", pattern: "   "},
		{name: "tab only", pattern: "\t"},
		{name: "invalid utf8", pattern: string([]byte{0xff, 0xfe})},
		{name: "nul byte", pattern: "kakera\x00tmp"},
		{name: "carriage return", pattern: "kakera\rtmp"},
		{name: "newline", pattern: "kakera\ntmp"},
		{name: "escape control", pattern: "kakera\x1btmp"},
		{name: "del control", pattern: "kakera\x7ftmp"},
		{name: "forward slash", pattern: "sub/dir"},
		{name: "leading slash", pattern: "/abs"},
		{name: "backslash", pattern: `sub\dir`},
		{name: "single dot", pattern: "."},
		{name: "double dot", pattern: ".."},
		{name: "padded dot", pattern: " . "},
		{name: "padded double dot", pattern: " .. "},
		{name: "traversal slash", pattern: "../escape"},
		{name: "traversal backslash", pattern: `..\escape`},
	}

	for _, tc := range invalidPatterns {
		t.Run(tc.name, func(t *testing.T) {
			dir, cleanup, err := CreateTempDir(tc.pattern)
			requireErrIs(t, "CreateTempDir("+tc.name+")", err, ports.ErrInvalidArgument)
			if dir.IsValid() {
				t.Fatalf("expected zero LocalDir on error, got %+v", dir)
			}
			if cleanup != nil {
				t.Fatalf("expected nil cleanup on error")
			}
		})
	}
}

func TestCreateTempDirCleanupOnSetupFailure(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("resolve failure removes created dir", func(t *testing.T) {
		sentinel := errors.New("resolve failed")
		var createdRaw string
		dir, cleanup, err := createTempDirWith(
			"kakera-resolve-fail-*",
			func(raw string) (pathalg.LocalDir, error) {
				createdRaw = raw
				var zero pathalg.LocalDir
				return zero, sentinel
			},
			tightenDirOwnerOnlyOS,
		)
		requireErrIs(t, "resolve failure", err, sentinel)
		if dir.IsValid() || cleanup != nil {
			t.Fatalf("expected zero dir and nil cleanup on resolve failure")
		}
		if createdRaw == "" {
			t.Fatalf("expected resolve callback to receive created dir path")
		}
		if _, statErr := os.Lstat(createdRaw); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("expected created dir %q to be cleaned up, got stat err: %v", createdRaw, statErr)
		}
	})

	t.Run("tighten failure removes created dir", func(t *testing.T) {
		sentinel := errors.New("tighten failed")
		var createdRaw string
		dir, cleanup, err := createTempDirWith(
			"kakera-tighten-fail-*",
			ResolveLocalDir,
			func(raw string) error {
				createdRaw = raw
				return sentinel
			},
		)
		requireErrIs(t, "tighten failure", err, sentinel)
		if dir.IsValid() || cleanup != nil {
			t.Fatalf("expected zero dir and nil cleanup on tighten failure")
		}
		if createdRaw == "" {
			t.Fatalf("expected tighten callback to receive created dir path")
		}
		if _, statErr := os.Lstat(createdRaw); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("expected created dir %q to be cleaned up, got stat err: %v", createdRaw, statErr)
		}
	})

	t.Run("mkdir temp failure maps OS error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("TMPDIR override behavior is Unix-specific")
		}
		missingBase := filepath.Join(t.TempDir(), "does-not-exist")
		t.Setenv("TMPDIR", missingBase)
		dir, cleanup, err := CreateTempDir("kakera-missing-base-*")
		requireErrIs(t, "missing TMPDIR", err, ports.ErrNotFound)
		if dir.IsValid() || cleanup != nil {
			t.Fatalf("expected zero dir and nil cleanup on MkdirTemp failure")
		}
	})
}
