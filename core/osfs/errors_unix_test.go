//go:build unix

package osfs

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"testing"

	"github.com/wentf9/kakera/core/ports"
	"golang.org/x/sys/unix"
)

func TestMapPlatformOSErrorUnix(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want error
	}{
		{name: "EXDEV", in: unix.EXDEV, want: ports.ErrCrossVolume},
		{name: "ELOOP", in: unix.ELOOP, want: ports.ErrPathEscape},
		{name: "EMLINK", in: unix.EMLINK, want: ports.ErrPathEscape},
		{name: "ENOSPC", in: unix.ENOSPC, want: ports.ErrInsufficientSpace},
		{name: "EDQUOT", in: unix.EDQUOT, want: ports.ErrInsufficientSpace},
		{name: "EROFS", in: unix.EROFS, want: ports.ErrReadOnly},
		{name: "EISDIR", in: unix.EISDIR, want: ports.ErrInvalidArgument},
		{name: "EISDIR PathError", in: &os.PathError{Op: "open", Path: "/tmp/dir", Err: unix.EISDIR}, want: ports.ErrInvalidArgument},
		{name: "ENXIO", in: unix.ENXIO, want: ports.ErrInvalidArgument},
		{name: "ENXIO PathError", in: &os.PathError{Op: "open", Path: "/tmp/s.sock", Err: unix.ENXIO}, want: ports.ErrInvalidArgument},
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
		unix.EACCES,
		unix.EPERM,
		&os.PathError{Op: "open", Path: "/denied", Err: unix.EACCES},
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

func TestUnixStatfsArithmeticHelpers(t *testing.T) {
	if got := mulUint64Sat(4096, 10); got != 40960 {
		t.Fatalf("mulUint64Sat(4096, 10) = %d, want 40960", got)
	}
	if got := mulUint64Sat(math.MaxUint64, 2); got != math.MaxUint64 {
		t.Fatalf("mulUint64Sat(MaxUint64, 2) = %d, want MaxUint64", got)
	}
	if got := toNonNegativeUint64(int64(-5)); got != 0 {
		t.Fatalf("toNonNegativeUint64(-5) = %d, want 0", got)
	}
	if got := toNonNegativeUint64(int64(42)); got != 42 {
		t.Fatalf("toNonNegativeUint64(42) = %d, want 42", got)
	}
}
