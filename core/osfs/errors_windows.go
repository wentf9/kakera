//go:build windows

package osfs

import (
	"errors"

	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/windows"
)

func mapPlatformOSError(err error) error {
	switch {
	case errors.Is(err, windows.STATUS_STOPPED_ON_SYMLINK),
		errors.Is(err, windows.STATUS_REPARSE_POINT_ENCOUNTERED),
		errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME):
		return wrapSentinel(ports.ErrPathEscape, err)
	case errors.Is(err, windows.ERROR_NOT_SAME_DEVICE):
		return wrapSentinel(ports.ErrCrossVolume, err)
	case errors.Is(err, windows.ERROR_DISK_FULL),
		errors.Is(err, windows.ERROR_HANDLE_DISK_FULL):
		return wrapSentinel(ports.ErrInsufficientSpace, err)
	case errors.Is(err, windows.ERROR_WRITE_PROTECT):
		return wrapSentinel(ports.ErrReadOnly, err)
	case errors.Is(err, windows.STATUS_FILE_IS_A_DIRECTORY),
		errors.Is(err, windows.ERROR_DIRECTORY_NOT_SUPPORTED):
		return wrapSentinel(ports.ErrInvalidArgument, err)
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND),
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND),
		errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND),
		errors.Is(err, windows.STATUS_OBJECT_PATH_NOT_FOUND):
		return wrapSentinel(ports.ErrNotFound, err)
	case errors.Is(err, windows.ERROR_FILE_EXISTS),
		errors.Is(err, windows.ERROR_ALREADY_EXISTS),
		errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION):
		return wrapSentinel(ports.ErrAlreadyExists, err)
	default:
		return nil
	}
}
