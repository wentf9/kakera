//go:build windows

package osfs_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
	"golang.org/x/sys/windows"
)

func TestWindowsNTFSJunctionRejectedAsPathEscape(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("WriteFile outside: %v", err)
	}

	baseDir := t.TempDir()
	rootJunctionPath := filepath.Join(baseDir, "root-junction")
	createWindowsJunction(t, rootJunctionPath, outsideDir)
	rootJunctionDir := mustWindowsDir(t, rootJunctionPath)
	secretDest := mustWindowsDest(t, "secret.txt")

	assertErrIsPathEscape(t, "EnsureRoot(junction)", sfs.EnsureRoot(rootJunctionDir, 0o700))
	assertErrIsPathEscape(t, "WithRoot(junction)", sfs.WithRoot(rootJunctionDir, func(ports.RootHandle) error { return nil }))
	_, err := sfs.StatSpace(rootJunctionDir)
	assertErrIsPathEscape(t, "StatSpace(junction)", err)
	_, err = sfs.OpenRandomAccess(rootJunctionDir, secretDest, 0o600)
	assertErrIsPathEscape(t, "OpenRandomAccess(junction root)", err)
	_, err = sfs.OpenRandomAccessReadOnly(rootJunctionDir, secretDest)
	assertErrIsPathEscape(t, "OpenRandomAccessReadOnly(junction root)", err)
	assertErrIsPathEscape(t, "TightenDirOwnerOnly(junction)", sfs.TightenDirOwnerOnly(rootJunctionDir))
	assertErrIsPathEscape(t, "TightenFileOwnerOnly(junction root)", sfs.TightenFileOwnerOnly(rootJunctionDir, secretDest))
	_, _, err = osfs.OpenReadOnlyFS(rootJunctionDir)
	assertErrIsPathEscape(t, "OpenReadOnlyFS(junction root)", err)
	_, err = osfs.NewRotatingLogWriter(sfs, rootJunctionDir, mustWindowsDest(t, "app.log"), 1024, 1)
	assertErrIsPathEscape(t, "NewRotatingLogWriter(junction root)", err)

	otherRoot := mustWindowsDir(t, t.TempDir())
	seedDest := mustWindowsDest(t, "seed.txt")
	if err := sfs.WithRoot(otherRoot, func(root ports.RootHandle) error {
		return root.AtomicReplace(seedDest, []byte("seed"), 0o600)
	}); err != nil {
		t.Fatalf("seed otherRoot: %v", err)
	}
	assertErrIsPathEscape(t, "RenameAcrossDirs(srcDir=junction)", sfs.RenameAcrossDirs(rootJunctionDir, secretDest, otherRoot, mustWindowsDest(t, "out.txt")))
	assertErrIsPathEscape(t, "RenameAcrossDirs(dstDir=junction)", sfs.RenameAcrossDirs(otherRoot, seedDest, rootJunctionDir, mustWindowsDest(t, "out.txt")))

	assertInRootWindowsJunctionRejected(t, sfs, outsideDir)

	got, err := os.ReadFile(outsideFile)
	if err != nil {
		t.Fatalf("ReadFile outside: %v", err)
	}
	if !bytes.Equal(got, []byte("top-secret")) {
		t.Fatalf("outside file modified: %q", got)
	}
}

func assertInRootWindowsJunctionRejected(t *testing.T, sfs *osfs.ScopedFS, outsideDir string) {
	t.Helper()

	rootRaw := t.TempDir()
	rootDir := mustWindowsDir(t, rootRaw)
	inRootJunction := filepath.Join(rootRaw, "junc-escape")
	createWindowsJunction(t, inRootJunction, outsideDir)

	juncDest := mustWindowsDest(t, "junc-escape")
	nestedDest := mustWindowsDest(t, "junc-escape/secret.txt")
	nestedNewDest := mustWindowsDest(t, "junc-escape/new.txt")
	normalDest := mustWindowsDest(t, "normal.txt")

	err := sfs.WithRoot(rootDir, func(root ports.RootHandle) error {
		if err := root.AtomicReplace(normalDest, []byte("ok"), 0o600); err != nil {
			t.Fatalf("AtomicReplace normal: %v", err)
		}
		fi, err := root.Lstat(juncDest)
		if err != nil {
			t.Fatalf("Lstat(junc): %v", err)
		}
		if !fi.IsSymlink {
			t.Fatalf("Lstat(junc).IsSymlink = false, want true")
		}
		_, err = root.Lstat(nestedDest)
		assertErrIsPathEscape(t, "Lstat(junc/secret.txt)", err)
		for _, dest := range []pathalg.LocalRootedDest{juncDest, nestedDest} {
			_, err = root.ReadFile(dest)
			assertErrIsPathEscape(t, "ReadFile("+dest.SlashPath()+")", err)
			_, err = root.OpenRead(dest)
			assertErrIsPathEscape(t, "OpenRead("+dest.SlashPath()+")", err)
			_, err = root.OpenWriteNew(dest, 0o600)
			assertErrIsPathEscape(t, "OpenWriteNew("+dest.SlashPath()+")", err)
			assertErrIsPathEscape(t, "AtomicReplace("+dest.SlashPath()+")", root.AtomicReplace(dest, []byte("x"), 0o600))
			assertErrIsPathEscape(t, "Remove("+dest.SlashPath()+")", root.Remove(dest))
			assertErrIsPathEscape(t, "Rename src("+dest.SlashPath()+")", root.Rename(dest, mustWindowsDest(t, "stolen.txt")))
			assertErrIsPathEscape(t, "Rename dst("+dest.SlashPath()+")", root.Rename(normalDest, dest))
		}
		_, err = root.OpenWriteNew(nestedNewDest, 0o600)
		assertErrIsPathEscape(t, "OpenWriteNew(junc/new.txt)", err)
		assertErrIsPathEscape(t, "MkdirAll(junc)", root.MkdirAll(juncDest, 0o700))
		assertErrIsPathEscape(t, "MkdirAll(junc/sub)", root.MkdirAll(mustWindowsDest(t, "junc-escape/sub"), 0o700))
		assertErrIsPathEscape(t, "SyncDir(junc)", root.SyncDir(algebraic.Some(juncDest)))
		return nil
	})
	if err != nil {
		t.Fatalf("WithRoot junction checks: %v", err)
	}

	for _, dest := range []pathalg.LocalRootedDest{juncDest, nestedDest, nestedNewDest} {
		_, err := sfs.OpenRandomAccess(rootDir, dest, 0o600)
		assertErrIsPathEscape(t, "OpenRandomAccess("+dest.SlashPath()+")", err)
		_, err = sfs.OpenRandomAccessReadOnly(rootDir, dest)
		assertErrIsPathEscape(t, "OpenRandomAccessReadOnly("+dest.SlashPath()+")", err)
	}
}

// createWindowsJunction creates an unprivileged NTFS directory junction
// (IO_REPARSE_TAG_MOUNT_POINT, matching `mklink /J`) via FSCTL_SET_REPARSE_POINT.
func createWindowsJunction(t *testing.T, junctionPath, targetDir string) {
	t.Helper()
	const (
		fsctlSetReparsePoint   uint32 = 0x000900A4
		ioReparseTagMountPoint uint32 = 0xA0000003
	)
	if err := os.Mkdir(junctionPath, 0o777); err != nil {
		t.Fatalf("os.Mkdir(%q): %v", junctionPath, err)
	}
	subUTF16, err := windows.UTF16FromString(`\??\` + targetDir)
	if err != nil {
		t.Fatalf("UTF16FromString substitute: %v", err)
	}
	printUTF16, err := windows.UTF16FromString(targetDir)
	if err != nil {
		t.Fatalf("UTF16FromString print: %v", err)
	}
	reparseDataLen := uint16(8 + (len(subUTF16)+len(printUTF16))*2)
	buf := make([]byte, 8+int(reparseDataLen))
	binary.LittleEndian.PutUint32(buf[0:4], ioReparseTagMountPoint)
	binary.LittleEndian.PutUint16(buf[4:6], reparseDataLen)
	binary.LittleEndian.PutUint16(buf[6:8], 0)
	binary.LittleEndian.PutUint16(buf[8:10], 0)
	binary.LittleEndian.PutUint16(buf[10:12], uint16((len(subUTF16)-1)*2))
	binary.LittleEndian.PutUint16(buf[12:14], uint16(len(subUTF16)*2))
	binary.LittleEndian.PutUint16(buf[14:16], uint16((len(printUTF16)-1)*2))
	off := 16
	for _, u := range subUTF16 {
		binary.LittleEndian.PutUint16(buf[off:off+2], u)
		off += 2
	}
	for _, u := range printUTF16 {
		binary.LittleEndian.PutUint16(buf[off:off+2], u)
		off += 2
	}

	linkPtr, err := windows.UTF16PtrFromString(junctionPath)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(%q): %v", junctionPath, err)
	}
	h, err := windows.CreateFile(
		linkPtr,
		windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile(%q): %v", junctionPath, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var bytesReturned uint32
	if err := windows.DeviceIoControl(h, fsctlSetReparsePoint, &buf[0], uint32(len(buf)), nil, 0, &bytesReturned, nil); err != nil {
		t.Fatalf("DeviceIoControl(FSCTL_SET_REPARSE_POINT, %q -> %q): %v", junctionPath, targetDir, err)
	}
}

func mustWindowsDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q): %v", raw, err)
	}
	return d
}

func mustWindowsDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func assertErrIsPathEscape(t *testing.T, label string, err error) {
	t.Helper()
	if !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("%s = %v, want %v", label, err, ports.ErrPathEscape)
	}
}
