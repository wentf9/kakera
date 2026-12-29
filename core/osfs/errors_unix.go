//go:build unix

package osfs

import (
	"errors"

	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/unix"
)

func mapPlatformOSError(err error) error {
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.EMLINK):
		return wrapSentinel(ports.ErrPathEscape, err)
	case errors.Is(err, unix.EXDEV):
		return wrapSentinel(ports.ErrCrossVolume, err)
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		return wrapSentinel(ports.ErrInsufficientSpace, err)
	case errors.Is(err, unix.EROFS):
		return wrapSentinel(ports.ErrReadOnly, err)
	case errors.Is(err, unix.EISDIR), errors.Is(err, unix.ENXIO):
		return wrapSentinel(ports.ErrInvalidArgument, err)
	default:
		return nil
	}
}
