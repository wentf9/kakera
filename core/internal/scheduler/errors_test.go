package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func TestErrorKindFromErrPermissionAndPrecedence(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want task.ErrorKind
	}{
		{name: "PermissionBare", err: fs.ErrPermission, want: task.ErrorDiskIO},
		{name: "PermissionPathError", err: &os.PathError{Op: "open", Path: "/dl/file.bin", Err: fs.ErrPermission}, want: task.ErrorDiskIO},
		{name: "PermissionWrapped", err: fmt.Errorf("verify seeding file: %w", fs.ErrPermission), want: task.ErrorDiskIO},
		{name: "ReadOnly", err: ports.ErrReadOnly, want: task.ErrorDiskIO},
		{name: "Precedence_NotFoundOverPermission", err: errors.Join(ports.ErrNotFound, fs.ErrPermission), want: task.ErrorNotFound},
		{name: "Precedence_InvalidPathOverPermission", err: errors.Join(ErrInvalidPath, fs.ErrPermission), want: task.ErrorInvalidInput},
		{name: "Precedence_InsufficientSpaceOverPermission", err: errors.Join(ports.ErrInsufficientSpace, fs.ErrPermission), want: task.ErrorInsufficientSpace},
		{name: "Precedence_FileConflictOverPermission", err: errors.Join(ports.ErrAlreadyExists, fs.ErrPermission), want: task.ErrorFileConflict},
		{name: "Precedence_ChecksumOverPermission", err: errors.Join(ErrChecksumMismatch, fs.ErrPermission), want: task.ErrorChecksumMismatch},
		{name: "Precedence_CanceledOverPermission", err: errors.Join(context.Canceled, fs.ErrPermission), want: task.ErrorCanceled},
		{name: "Precedence_DeadlineOverPermission", err: errors.Join(context.DeadlineExceeded, fs.ErrPermission), want: task.ErrorTimeout},
	}

	for _, tc := range cases {
		if got := errorKindFromErr(tc.err); got != tc.want {
			t.Errorf("%s: errorKindFromErr(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
