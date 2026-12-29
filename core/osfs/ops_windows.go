//go:build windows

package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/windows"
)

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
	return isWindowsSymlinkOrReparseSurrogate(fi)
}

func verifyRootDirInfo(nativeDir string, fi fs.FileInfo) error {
	if isSymlinkOrReparseSurrogate(fi) {
		return fmt.Errorf("%w: root directory %q is a symlink or reparse point", ports.ErrPathEscape, nativeDir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %q exists and is not a directory", ports.ErrInvalidArgument, nativeDir)
	}
	return nil
}

func openFileNoFollowInRootOS(root *os.Root, dest pathalg.LocalRootedDest, flag int, perm fs.FileMode) (*os.File, error) {
	f, err := root.OpenFile(dest.SlashPath(), flag, perm)
	if err != nil {
		return nil, mapOSError(err)
	}
	return f, nil
}

// syncRootDirOS validates existence only: Windows rejects FlushFileBuffers on standard os.Root directory handles, so metadata durability relies on the OS.
func syncRootDirOS(root *os.Root, rel string) error {
	dirFile, err := root.Open(rel)
	if err != nil {
		return mapOSError(err)
	}
	fi, statErr := dirFile.Stat()
	closeErr := dirFile.Close()
	if statErr != nil {
		return mapOSError(statErr)
	}
	if closeErr != nil {
		return mapOSError(closeErr)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, rel)
	}
	return nil
}

func renameAcrossDirsOS(
	srcDir pathalg.LocalDir,
	_ *os.Root,
	srcDest pathalg.LocalRootedDest,
	dstDir pathalg.LocalDir,
	_ *os.Root,
	dstDest pathalg.LocalRootedDest,
) error {
	srcPath, err := JoinHostPath(srcDir, srcDest)
	if err != nil {
		return err
	}
	dstPath, err := JoinHostPath(dstDir, dstDest)
	if err != nil {
		return err
	}
	srcPtr, err := windows.UTF16PtrFromString(normalizeWin32LongPath(srcPath))
	if err != nil {
		return mapOSError(err)
	}
	dstPtr, err := windows.UTF16PtrFromString(normalizeWin32LongPath(dstPath))
	if err != nil {
		return mapOSError(err)
	}
	// Omit MOVEFILE_COPY_ALLOWED so cross-volume moves fail with ERROR_NOT_SAME_DEVICE -> ports.ErrCrossVolume instead of a non-atomic copy.
	if err := windows.MoveFileEx(srcPtr, dstPtr, windows.MOVEFILE_REPLACE_EXISTING); err != nil {
		return mapOSError(err)
	}
	return nil
}

func normalizeWin32LongPath(p string) string {
	const win32MaxPathMargin = 248
	if len(p) < win32MaxPathMargin || strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return p
	}
	return `\\?\` + p
}
