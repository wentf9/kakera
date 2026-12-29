package dash

import (
	"fmt"
	"io/fs"
	"testing"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func TestErrorKindForDASH_PermissionAndReadOnly(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want task.ErrorKind
	}{
		{name: "fs_permission", err: fs.ErrPermission, want: task.ErrorDiskIO},
		{name: "wrapped_fs_permission", err: fmt.Errorf("open track sink: %w", fs.ErrPermission), want: task.ErrorDiskIO},
		{name: "ports_read_only", err: ports.ErrReadOnly, want: task.ErrorDiskIO},
		{name: "wrapped_ports_read_only", err: fmt.Errorf("write track: %w", ports.ErrReadOnly), want: task.ErrorDiskIO},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errorKindForDASH(tc.err); got != tc.want {
				t.Fatalf("errorKindForDASH(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
