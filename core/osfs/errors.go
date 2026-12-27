package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/ports"
)

func wrapSentinel(sentinel, cause error) error {
	if cause == nil {
		return sentinel
	}
	if sentinel == nil {
		return cause
	}
	return fmt.Errorf("%w: %w", sentinel, cause)
}

func isAlreadyMappedError(err error) bool {
	return slices.ContainsFunc([]error{
		ports.ErrNotFound,
		ports.ErrAlreadyExists,
		ports.ErrHandleExpired,
		ports.ErrFlavorMismatch,
		ports.ErrPathEscape,
		ports.ErrInsufficientSpace,
		ports.ErrInvalidArgument,
		ports.ErrReadOnly,
		ports.ErrCrossVolume,
	}, func(target error) bool {
		return errors.Is(err, target)
	})
}

func mapOSError(err error) error {
	if err == nil || isAlreadyMappedError(err) {
		return err
	}
	if isRootEscapeMessage(err) {
		return wrapSentinel(ports.ErrPathEscape, err)
	}
	if mapped := mapPlatformOSError(err); mapped != nil {
		return mapped
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return wrapSentinel(ports.ErrNotFound, err)
	case errors.Is(err, fs.ErrExist):
		return wrapSentinel(ports.ErrAlreadyExists, err)
	default:
		return err
	}
}

func mapRootOpenError(nativeDir string, err error) error {
	if err == nil {
		return nil
	}
	mapped := mapOSError(err)
	if isAlreadyMappedError(mapped) {
		return mapped
	}
	fi, stErr := os.Stat(nativeDir)
	if stErr == nil && !fi.IsDir() {
		return wrapSentinel(ports.ErrInvalidArgument, err)
	}
	if errors.Is(stErr, fs.ErrNotExist) {
		return wrapSentinel(ports.ErrNotFound, err)
	}
	return mapped
}

func isRootEscapeMessage(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "path escapes from parent") ||
		strings.Contains(msg, "escapes from parent")
}
