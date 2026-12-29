//go:build unix

package osfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
	"golang.org/x/sys/unix"
)

func TestSyncDirErrorMappingUnix(t *testing.T) {
	ignored := []struct {
		name string
		err  error
	}{
		{name: "nil", err: nil},
		{name: "EINVAL", err: unix.EINVAL},
		{name: "EROFS", err: unix.EROFS},
		{name: "EBADF", err: unix.EBADF},
		{name: "EOPNOTSUPP", err: unix.EOPNOTSUPP},
	}
	for _, tc := range ignored {
		if got := mapSyncDirErrorUnix(tc.err); got != nil {
			t.Errorf("mapSyncDirErrorUnix(%s) = %v, want nil", tc.name, got)
		}
	}

	eio := mapSyncDirErrorUnix(unix.EIO)
	if !errors.Is(eio, unix.EIO) {
		t.Fatalf("mapSyncDirErrorUnix(EIO) = %v, want error wrapping EIO", eio)
	}

	dirPath := t.TempDir()
	dirFile, err := os.Open(dirPath)
	if err != nil {
		t.Fatalf("os.Open(%q): %v", dirPath, err)
	}
	defer func() { _ = dirFile.Close() }()
	if err := syncDirFileUnix(dirFile); err != nil {
		t.Fatalf("syncDirFileUnix(real dir): unexpected error: %v", err)
	}
}

func TestOpenReadOnlyRejectsFIFOAndSocketWithoutBlocking(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := NewScopedFS()
	rootRaw := t.TempDir()
	rootDir := mustHostDir(t, rootRaw)
	fifoDest := mustHostDest(t, "pipe.fifo")
	fifoPath := filepath.Join(rootRaw, "pipe.fifo")
	requireNoErr(t, "Mkfifo", unix.Mkfifo(fifoPath, 0o600))

	_, err := sfs.OpenRandomAccessReadOnly(rootDir, fifoDest)
	requireErrIs(t, "OpenRandomAccessReadOnly(fifo)", err, ports.ErrInvalidArgument)
	_, err = sfs.OpenRandomAccess(rootDir, fifoDest, 0o600)
	requireErrIs(t, "OpenRandomAccess(fifo)", err, ports.ErrInvalidArgument)
	_, err = NewRotatingLogWriter(sfs, rootDir, fifoDest, 1024, 1)
	requireErrIs(t, "NewRotatingLogWriter(fifo)", err, ports.ErrInvalidArgument)
	err = sfs.WithRoot(rootDir, func(root ports.RootHandle) error {
		_, rErr := root.OpenRead(fifoDest)
		return rErr
	})
	requireErrIs(t, "WithRoot/OpenRead(fifo)", err, ports.ErrInvalidArgument)

	// Defense-in-depth TOCTOU check: even bypassing rejectNonRegularLeaf, O_NONBLOCK prevents open hang.
	osRoot, err := os.OpenRoot(rootRaw)
	requireNoErr(t, "os.OpenRoot", err)
	defer func() { _ = osRoot.Close() }()
	f, err := openFileNoFollowInRootOS(osRoot, fifoDest, os.O_RDONLY, 0)
	requireNoErr(t, "openFileNoFollowInRootOS(fifo, O_RDONLY)", err)
	st, err := f.Stat()
	requireNoErr(t, "fifo f.Stat", err)
	requireNoErr(t, "fifo f.Close", f.Close())
	if st.Mode().IsRegular() {
		t.Fatalf("expected non-regular mode for FIFO, got %v", st.Mode())
	}

	sockDir, err := os.MkdirTemp("", "k-sock-*")
	requireNoErr(t, "MkdirTemp(sock)", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s.sock")
	sockFD, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	requireNoErr(t, "unix.Socket(AF_UNIX)", err)
	defer func() { _ = unix.Close(sockFD) }()
	requireNoErr(t, "unix.Bind(unix)", unix.Bind(sockFD, &unix.SockaddrUnix{Name: sockPath}))

	sockLocalDir := mustHostDir(t, sockDir)
	sockDest := mustHostDest(t, "s.sock")
	_, err = sfs.OpenRandomAccessReadOnly(sockLocalDir, sockDest)
	requireErrIs(t, "OpenRandomAccessReadOnly(socket)", err, ports.ErrInvalidArgument)
	_, err = sfs.OpenRandomAccess(sockLocalDir, sockDest, 0o600)
	requireErrIs(t, "OpenRandomAccess(socket)", err, ports.ErrInvalidArgument)
	_, err = NewRotatingLogWriter(sfs, sockLocalDir, sockDest, 1024, 1)
	requireErrIs(t, "NewRotatingLogWriter(socket)", err, ports.ErrInvalidArgument)
	err = sfs.WithRoot(sockLocalDir, func(root ports.RootHandle) error {
		_, rErr := root.OpenRead(sockDest)
		return rErr
	})
	requireErrIs(t, "WithRoot/OpenRead(socket)", err, ports.ErrInvalidArgument)

	// Defense-in-depth TOCTOU check: bypassing rejectNonRegularLeaf on a directory (O_WRONLY -> EISDIR)
	// or Unix socket (ENXIO on Linux / EOPNOTSUPP on BSD/macOS) still maps EISDIR/ENXIO cleanly.
	subDirDest := mustHostDest(t, "subdir")
	requireNoErr(t, "Mkdir subdir", os.Mkdir(filepath.Join(rootRaw, "subdir"), 0o700))
	_, err = openFileNoFollowInRootOS(osRoot, subDirDest, os.O_WRONLY, 0)
	requireErrIs(t, "openFileNoFollowInRootOS(dir, O_WRONLY)", err, ports.ErrInvalidArgument)
	requireErrIs(t, "openFileNoFollowInRootOS(dir, O_WRONLY) preserves EISDIR", err, unix.EISDIR)
}

func TestStatSpaceUsesVerifiedRootFDUnix(t *testing.T) {
	defer goleak.VerifyNone(t)

	parent := t.TempDir()
	origPath := filepath.Join(parent, "live-root")
	movedPath := filepath.Join(parent, "moved-root")
	requireNoErr(t, "Mkdir origPath", os.Mkdir(origPath, 0o700))

	osRoot, err := openVerifiedRoot(origPath)
	requireNoErr(t, "openVerifiedRoot", err)
	defer func() { _ = osRoot.Close() }()

	// Move origPath away after openVerifiedRoot; unix.Statfs(origPath) would fail with ENOENT,
	// whereas unix.Fstatfs on the verified root fd must continue succeeding.
	requireNoErr(t, "Rename origPath -> movedPath", os.Rename(origPath, movedPath))

	info, err := statSpaceOS(origPath, osRoot)
	requireNoErr(t, "statSpaceOS after path rename", err)
	if info.TotalBytes == 0 || info.AvailableBytes > info.TotalBytes {
		t.Fatalf("unexpected DiskSpaceInfo via Fstatfs: %+v", info)
	}
}
