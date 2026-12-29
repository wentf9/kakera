//go:build windows

package osfs

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/windows"
)

func TestMapPlatformOSErrorWindows(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want error
	}{
		{name: "STATUS_STOPPED_ON_SYMLINK", in: windows.STATUS_STOPPED_ON_SYMLINK, want: ports.ErrPathEscape},
		{name: "STATUS_REPARSE_POINT_ENCOUNTERED", in: windows.STATUS_REPARSE_POINT_ENCOUNTERED, want: ports.ErrPathEscape},
		{name: "ERROR_CANT_RESOLVE_FILENAME", in: windows.ERROR_CANT_RESOLVE_FILENAME, want: ports.ErrPathEscape},
		{name: "ERROR_NOT_SAME_DEVICE", in: windows.ERROR_NOT_SAME_DEVICE, want: ports.ErrCrossVolume},
		{name: "ERROR_DISK_FULL", in: windows.ERROR_DISK_FULL, want: ports.ErrInsufficientSpace},
		{name: "ERROR_HANDLE_DISK_FULL", in: windows.ERROR_HANDLE_DISK_FULL, want: ports.ErrInsufficientSpace},
		{name: "ERROR_WRITE_PROTECT", in: windows.ERROR_WRITE_PROTECT, want: ports.ErrReadOnly},
		{name: "STATUS_FILE_IS_A_DIRECTORY", in: windows.STATUS_FILE_IS_A_DIRECTORY, want: ports.ErrInvalidArgument},
		{name: "STATUS_FILE_IS_A_DIRECTORY PathError", in: &os.PathError{Op: "open", Path: `C:\tmp\dir`, Err: windows.STATUS_FILE_IS_A_DIRECTORY}, want: ports.ErrInvalidArgument},
		{name: "ERROR_DIRECTORY_NOT_SUPPORTED", in: windows.ERROR_DIRECTORY_NOT_SUPPORTED, want: ports.ErrInvalidArgument},
		{name: "STATUS_OBJECT_NAME_NOT_FOUND", in: windows.STATUS_OBJECT_NAME_NOT_FOUND, want: ports.ErrNotFound},
		{name: "STATUS_OBJECT_PATH_NOT_FOUND", in: windows.STATUS_OBJECT_PATH_NOT_FOUND, want: ports.ErrNotFound},
		{name: "STATUS_OBJECT_NAME_COLLISION", in: windows.STATUS_OBJECT_NAME_COLLISION, want: ports.ErrAlreadyExists},
	}
	for _, tc := range cases {
		got := mapOSError(tc.in)
		if !errors.Is(got, tc.want) {
			t.Errorf("mapOSError(%s) = %v, want %v", tc.name, got, tc.want)
		}
		if !errors.Is(got, tc.in) {
			t.Errorf("mapOSError(%s) dropped original cause %v", tc.name, tc.in)
		}
	}

	for _, permErr := range []error{
		fs.ErrPermission,
		windows.ERROR_ACCESS_DENIED,
		&os.PathError{Op: "open", Path: `C:\denied`, Err: windows.ERROR_ACCESS_DENIED},
	} {
		got := mapOSError(permErr)
		if !errors.Is(got, fs.ErrPermission) {
			t.Errorf("mapOSError(%v) = %v, lost fs.ErrPermission", permErr, got)
		}
		if errors.Is(got, ports.ErrReadOnly) {
			t.Errorf("mapOSError(%v) = %v, must not misclassify permission error as ErrReadOnly", permErr, got)
		}
	}
}
