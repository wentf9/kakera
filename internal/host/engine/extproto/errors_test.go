package extproto

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func TestErrorKindForExtProto_PermissionAndReadOnly(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want task.ErrorKind
	}{
		{name: "fs_permission", err: fs.ErrPermission, want: task.ErrorDiskIO},
		{name: "wrapped_fs_permission", err: fmt.Errorf("open local target: %w", fs.ErrPermission), want: task.ErrorDiskIO},
		{name: "ports_read_only", err: ports.ErrReadOnly, want: task.ErrorDiskIO},
		{name: "wrapped_ports_read_only", err: fmt.Errorf("write local target: %w", ports.ErrReadOnly), want: task.ErrorDiskIO},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errorKindForExtProto(tc.err); got != tc.want {
				t.Fatalf("errorKindForExtProto(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}

	// Redacting credentials in an error wrapping fs.ErrPermission or ports.ErrReadOnly must preserve ErrorDiskIO.
	for _, sentinel := range []error{fs.ErrPermission, ports.ErrReadOnly, ports.ErrPathEscape} {
		raw := fmt.Errorf("sync ftp://alice:SuperSecretPass99@files.example.com/a.bin: %w", sentinel)
		clean := redactExternalErr(raw)
		if strings.Contains(clean.Error(), "SuperSecretPass99") {
			t.Fatalf("redactExternalErr leaked credential: %q", clean.Error())
		}
		if got := errorKindForExtProto(clean); got != task.ErrorDiskIO {
			t.Fatalf("errorKindForExtProto(redactExternalErr(%v)) = %v, want %v", sentinel, got, task.ErrorDiskIO)
		}
	}
}
