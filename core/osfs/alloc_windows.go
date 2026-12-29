//go:build windows

package osfs

import (
	"errors"
	"os"
	"unsafe"

	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/windows"
)

func statSpaceOS(nativeDir string, _ *os.Root) (ports.DiskSpaceInfo, error) {
	pathPtr, err := windows.UTF16PtrFromString(normalizeWin32LongPath(nativeDir))
	if err != nil {
		return ports.DiskSpaceInfo{}, mapOSError(err)
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(pathPtr, &avail, &total, &free); err != nil {
		return ports.DiskSpaceInfo{}, mapOSError(err)
	}
	return ports.DiskSpaceInfo{
		TotalBytes:     total,
		AvailableBytes: avail,
		FreeBytes:      free,
	}, nil
}

func preallocateFileOS(f *os.File, size int64) error {
	fi, err := f.Stat()
	if err != nil {
		return mapOSError(err)
	}
	if fi.Size() >= size {
		return nil
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return mapOSError(err)
	}
	var setErr error
	ctrlErr := rawConn.Control(func(fd uintptr) {
		info := struct{ AllocationSize int64 }{AllocationSize: size}
		setErr = windows.SetFileInformationByHandle(
			windows.Handle(fd),
			windows.FileAllocationInfo,
			(*byte)(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		)
	})
	if ctrlErr != nil {
		return mapOSError(ctrlErr)
	}
	if setErr == nil {
		return nil
	}
	if errors.Is(setErr, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(setErr, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(setErr, windows.ERROR_INVALID_PARAMETER) {
		return ensureFileSizeFallback(f, size)
	}
	return mapOSError(setErr)
}
