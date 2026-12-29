//go:build darwin || freebsd

package osfs

import (
	"fmt"
	"os"

	"github.com/wentf9/kakera/core/ports"
)

func statSpaceOS(_ string, root *os.Root) (ports.DiskSpaceInfo, error) {
	st, err := fstatfsRootUnix(root)
	if err != nil {
		return ports.DiskSpaceInfo{}, err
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
