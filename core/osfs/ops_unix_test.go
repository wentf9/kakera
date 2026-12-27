//go:build unix

package osfs

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSyncDirErrorMappingUnix(t *testing.T) {
	ignored := []struct {
		name string
		err  error
	}{
		{name: "nil", err: nil},
		{name: "EINVAL", err: unix.EINVAL},
		{name: "EROFS", err: unix.EROFS},
		{name: "EBADF", err: unix.EBADF},
		{name: "EOPNOTSUPP", err: unix.EOPNOTSUPP},
	}
	for _, tc := range ignored {
		if got := mapSyncDirErrorUnix(tc.err); got != nil {
			t.Errorf("mapSyncDirErrorUnix(%s) = %v, want nil", tc.name, got)
		}
	}

	eio := mapSyncDirErrorUnix(unix.EIO)
	if !errors.Is(eio, unix.EIO) {
		t.Fatalf("mapSyncDirErrorUnix(EIO) = %v, want error wrapping EIO", eio)
	}

	dirPath := t.TempDir()
	dirFile, err := os.Open(dirPath)
	if err != nil {
		t.Fatalf("os.Open(%q): %v", dirPath, err)
	}
	defer func() { _ = dirFile.Close() }()
	if err := syncDirFileUnix(dirFile); err != nil {
		t.Fatalf("syncDirFileUnix(real dir): unexpected error: %v", err)
	}
}
