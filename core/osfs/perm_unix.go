//go:build unix

package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/unix"
)

func tightenDirOwnerOnlyOS(nativeDir string) error {
	fd, err := openatNoFollowUnix(unix.AT_FDCWD, nativeDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return mapUnixDirOpenError(unix.AT_FDCWD, nativeDir, err)
	}
	defer func() { _ = unix.Close(fd) }()
	return tightenFDUnix(fd, nativeDir, true)
}

func tightenFileOwnerOnlyOS(nativeDir string, dest pathalg.LocalRootedDest) error {
	osRoot, err := os.OpenRoot(nativeDir)
	if err != nil {
		return mapRootOpenError(nativeDir, err)
	}
	defer func() { _ = osRoot.Close() }()

	if err := rejectParentSymlinks(osRoot, dest, true); err != nil {
		return err
	}
	parentFile, err := osRoot.Open(parentRel(dest))
	if err != nil {
		return mapOSError(err)
	}
	defer func() { _ = parentFile.Close() }()

	fd, err := openLeafFDFromParent(parentFile, dest.Base())
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return tightenFDUnix(fd, dest.SlashPath(), false)
}

func openLeafFDFromParent(parentFile *os.File, base string) (int, error) {
	conn, err := parentFile.SyscallConn()
	if err != nil {
		return -1, mapOSError(err)
	}
	fd := -1
	var openErr error
	ctrlErr := conn.Control(func(parentFD uintptr) {
		fd, openErr = openatNoFollowUnix(int(parentFD), base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	})
	if ctrlErr != nil {
		return -1, mapOSError(ctrlErr)
	}
	if openErr != nil {
		return -1, mapOSError(openErr)
	}
	return fd, nil
}

func openatNoFollowUnix(dirFD int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirFD, name, flags, mode)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func mapUnixDirOpenError(dirFD int, name string, err error) error {
	if errors.Is(err, unix.ENOTDIR) {
		var st unix.Stat_t
		if unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil &&
			st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return wrapSentinel(ports.ErrPathEscape, err)
		}
		return wrapSentinel(ports.ErrInvalidArgument, err)
	}
	return mapOSError(err)
}

func tightenFDUnix(fd int, label string, dirOnly bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return mapOSError(err)
	}
	if uint64(st.Uid) != uint64(os.Geteuid()) {
		return fmt.Errorf("%w: refusing to tighten permissions on %q: not owned by current user", fs.ErrPermission, label)
	}
	wantMode, err := ownerOnlyModeForStat(st.Mode, label, dirOnly)
	if err != nil {
		return err
	}
	if err := unix.Fchmod(fd, wantMode); err != nil {
		return mapOSError(fmt.Errorf("osfs: tighten owner-only permissions on %q: %w", label, err))
	}
	return nil
}

func ownerOnlyModeForStat[T ~uint16 | ~uint32](mode T, label string, dirOnly bool) (uint32, error) {
	switch uint32(mode) & unix.S_IFMT {
	case unix.S_IFDIR:
		if !dirOnly {
			return 0, fmt.Errorf("%w: %q is a directory, expected regular file", ports.ErrInvalidArgument, label)
		}
		return 0o700, nil
	case unix.S_IFREG:
		if dirOnly {
			return 0, fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, label)
		}
		return 0o600, nil
	case unix.S_IFLNK:
		return 0, fmt.Errorf("%w: %q is a symlink", ports.ErrPathEscape, label)
	default:
		return 0, fmt.Errorf("%w: %q is neither a regular file nor a directory", ports.ErrInvalidArgument, label)
	}
}
