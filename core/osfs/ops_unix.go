//go:build unix

package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/bits"
	"os"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/unix"
)

// ensureRootOS omits fsync on pre-existing ancestors outside nativeDir because POSIX execute-only parent dirs cannot be opened for fsync.
func ensureRootOS(nativeDir string, perm fs.FileMode) error {
	if fi, err := os.Lstat(nativeDir); err == nil {
		return verifyRootDirInfo(nativeDir, fi)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return mapOSError(err)
	}
	if err := os.MkdirAll(nativeDir, perm); err != nil {
		return mapOSError(err)
	}
	fi, err := os.Lstat(nativeDir)
	if err != nil {
		return mapOSError(err)
	}
	return verifyRootDirInfo(nativeDir, fi)
}

func isSymlinkOrReparseSurrogate(fi fs.FileInfo) bool {
	return fi != nil && fi.Mode()&fs.ModeSymlink != 0
}

func verifyRootDirInfo(nativeDir string, fi fs.FileInfo) error {
	if isSymlinkOrReparseSurrogate(fi) {
		return fmt.Errorf("%w: root directory %q is a symlink", ports.ErrPathEscape, nativeDir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %q exists and is not a directory", ports.ErrInvalidArgument, nativeDir)
	}
	return nil
}

func openFileNoFollowInRootOS(root *os.Root, dest pathalg.LocalRootedDest, flag int, perm fs.FileMode) (*os.File, error) {
	openFlag := flag | unix.O_NOFOLLOW
	if flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		// Prevent O_RDONLY open from blocking indefinitely on a TOCTOU-swapped FIFO.
		openFlag |= unix.O_NONBLOCK
	}
	f, err := root.OpenFile(dest.SlashPath(), openFlag, perm)
	if err != nil {
		return nil, mapOSError(err)
	}
	return f, nil
}

// mapSyncDirErrorUnix degrades EINVAL/EROFS/EBADF/EOPNOTSUPP to nil because FUSE, exFAT, and FAT32 reject directory fsync; real durability errors (e.g. EIO) propagate.
func mapSyncDirErrorUnix(syncErr error) error {
	if errors.Is(syncErr, unix.EINVAL) ||
		errors.Is(syncErr, unix.EROFS) ||
		errors.Is(syncErr, unix.EBADF) ||
		errors.Is(syncErr, unix.EOPNOTSUPP) {
		return nil
	}
	return mapOSError(syncErr)
}

func syncDirFileUnix(dirFile *os.File) error {
	return mapSyncDirErrorUnix(dirFile.Sync())
}

func syncRootDirOS(root *os.Root, rel string) error {
	dirFile, err := root.Open(rel)
	if err != nil {
		return mapOSError(err)
	}
	return errors.Join(syncDirFileUnix(dirFile), mapOSError(dirFile.Close()))
}

func renameAcrossDirsOS(
	_ pathalg.LocalDir,
	srcRoot *os.Root,
	srcDest pathalg.LocalRootedDest,
	_ pathalg.LocalDir,
	dstRoot *os.Root,
	dstDest pathalg.LocalRootedDest,
) error {
	srcParent, err := srcRoot.Open(parentRel(srcDest))
	if err != nil {
		return mapOSError(err)
	}
	defer func() { _ = srcParent.Close() }()

	dstParent, err := dstRoot.Open(parentRel(dstDest))
	if err != nil {
		return mapOSError(err)
	}
	defer func() { _ = dstParent.Close() }()

	if err := renameatBetweenDirFiles(srcParent, srcDest.Base(), dstParent, dstDest.Base()); err != nil {
		return err
	}
	return errors.Join(
		syncDirFileUnix(dstParent),
		syncDirFileUnix(srcParent),
	)
}

func renameatBetweenDirFiles(srcParent *os.File, srcBase string, dstParent *os.File, dstBase string) error {
	srcConn, err := srcParent.SyscallConn()
	if err != nil {
		return mapOSError(err)
	}
	dstConn, err := dstParent.SyscallConn()
	if err != nil {
		return mapOSError(err)
	}
	var renameErr error
	var dstCtrlErr error
	srcCtrlErr := srcConn.Control(func(srcFD uintptr) {
		dstCtrlErr = dstConn.Control(func(dstFD uintptr) {
			renameErr = unix.Renameat(int(srcFD), srcBase, int(dstFD), dstBase)
		})
	})
	if srcCtrlErr != nil {
		return mapOSError(srcCtrlErr)
	}
	if dstCtrlErr != nil {
		return mapOSError(dstCtrlErr)
	}
	return mapOSError(renameErr)
}

func fstatfsRootUnix(root *os.Root) (st unix.Statfs_t, retErr error) {
	dirFile, err := root.Open(".")
	if err != nil {
		return unix.Statfs_t{}, mapOSError(err)
	}
	defer func() {
		if closeErr := dirFile.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			st = unix.Statfs_t{}
			retErr = errors.Join(retErr, mapOSError(closeErr))
		}
	}()
	conn, err := dirFile.SyscallConn()
	if err != nil {
		return unix.Statfs_t{}, mapOSError(err)
	}
	var statErr error
	ctrlErr := conn.Control(func(fd uintptr) {
		for {
			statErr = unix.Fstatfs(int(fd), &st)
			if !errors.Is(statErr, unix.EINTR) {
				break
			}
		}
	})
	if ctrlErr != nil {
		return unix.Statfs_t{}, mapOSError(ctrlErr)
	}
	if statErr != nil {
		return unix.Statfs_t{}, mapOSError(statErr)
	}
	return st, nil
}

func mulUint64Sat(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi != 0 {
		return math.MaxUint64
	}
	return lo
}

func toNonNegativeUint64[T ~int | ~int32 | ~int64 | ~uint | ~uint32 | ~uint64](v T) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}
