//go:build linux

package osfs

import (
	"errors"
	"fmt"
	"os"

	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/unix"
)

func statSpaceOS(nativeDir string) (ports.DiskSpaceInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(nativeDir, &st); err != nil {
		return ports.DiskSpaceInfo{}, mapOSError(err)
	}
	bsize := toNonNegativeUint64(st.Frsize)
	if bsize == 0 {
		bsize = toNonNegativeUint64(st.Bsize)
	}
	if bsize == 0 {
		return ports.DiskSpaceInfo{}, fmt.Errorf("%w: filesystem reported non-positive block size", ports.ErrInvalidArgument)
	}
	return ports.DiskSpaceInfo{
		TotalBytes:     mulUint64Sat(toNonNegativeUint64(st.Blocks), bsize),
		AvailableBytes: mulUint64Sat(toNonNegativeUint64(st.Bavail), bsize),
		FreeBytes:      mulUint64Sat(toNonNegativeUint64(st.Bfree), bsize),
	}, nil
}

func preallocateFileOS(f *os.File, size int64) error {
	rawConn, err := f.SyscallConn()
	if err != nil {
		return mapOSError(err)
	}
	var allocErr error
	ctrlErr := rawConn.Control(func(fd uintptr) {
		for {
			allocErr = unix.Fallocate(int(fd), unix.FALLOC_FL_KEEP_SIZE, 0, size)
			if !errors.Is(allocErr, unix.EINTR) {
				break
			}
		}
	})
	if ctrlErr != nil {
		return mapOSError(ctrlErr)
	}
	if allocErr == nil {
		return nil
	}
	if errors.Is(allocErr, unix.EOPNOTSUPP) ||
		errors.Is(allocErr, unix.ENOSYS) ||
		errors.Is(allocErr, unix.EINVAL) {
		return ensureFileSizeFallback(f, size)
	}
	return mapOSError(allocErr)
}
