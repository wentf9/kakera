//go:build darwin || freebsd

package osfs

import (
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
	bsize := toNonNegativeUint64(st.Bsize)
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
	return ensureFileSizeFallback(f, size)
}
