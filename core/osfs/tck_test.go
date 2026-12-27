package osfs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
)

func TestScopedFS_TCK(t *testing.T) {
	tck.RunScopedRootFSSuite(t, tck.ScopedRootFSFactory{
		New: func(t *testing.T) tck.ScopedRootFSFixture {
			t.Helper()
			base := t.TempDir()
			return tck.ScopedRootFSFixture{
				FS:    NewScopedFS(),
				RootA: mustHostDir(t, filepath.Join(base, "rootA")),
				RootB: mustHostDir(t, filepath.Join(base, "rootB")),
			}
		},
		NewExpiredHandle: func(t *testing.T, _ ports.ScopedRootFS, dir pathalg.LocalDir) ports.RootHandle {
			t.Helper()
			osRoot, err := os.OpenRoot(dir.Raw())
			requireNoErr(t, "os.OpenRoot for expired handle", err)
			h := &rootHandle{
				root:   osRoot,
				flavor: HostLocalPathFlavor(),
			}
			h.active.Store(true)
			h.active.Store(false)
			requireNoErr(t, "close os.Root for expired handle", osRoot.Close())
			return h
		},
		CreateEscapeSymlink: createOSTCKEscapeSymlink,
	})
}

func TestScopedFS_TCK_PermissionTightener(t *testing.T) {
	tck.RunPermissionTightenerSuite(t, tck.PermissionTightenerFactory{
		New: func(t *testing.T) tck.PermissionTightenerFixture {
			t.Helper()
			sfs := NewScopedFS()
			base := t.TempDir()
			root := mustHostDir(t, filepath.Join(base, "state"))
			return tck.PermissionTightenerFixture{
				FS:         sfs,
				Tightener:  sfs,
				Root:       root,
				CheckModes: runtime.GOOS != "windows",
				VerifyDirMode: func(t *testing.T, dir pathalg.LocalDir, want os.FileMode) {
					t.Helper()
					assertUnixPermIfNotWindows(t, dir.Raw(), want)
				},
				CreateSymlinks: func(t *testing.T, rootDir pathalg.LocalDir) (tck.PermissionTightenerSymlinks, bool, error) {
					t.Helper()
					if runtime.GOOS == "windows" {
						return tck.PermissionTightenerSymlinks{}, false, nil
					}
					outsideFile := filepath.Join(t.TempDir(), "victim.txt")
					if err := os.WriteFile(outsideFile, []byte("x"), 0o644); err != nil {
						return tck.PermissionTightenerSymlinks{}, false, err
					}
					fileLink := mustHostDest(t, "link.db")
					if err := os.Symlink(outsideFile, filepath.Join(rootDir.Raw(), fileLink.SlashPath())); err != nil {
						return tck.PermissionTightenerSymlinks{}, false, err
					}
					dirLinkRaw := filepath.Join(base, "dir-link")
					if err := os.Symlink(rootDir.Raw(), dirLinkRaw); err != nil {
						return tck.PermissionTightenerSymlinks{}, false, err
					}
					return tck.PermissionTightenerSymlinks{
						FileLink: fileLink,
						DirLink:  mustHostDir(t, dirLinkRaw),
					}, true, nil
				},
			}
		},
	})
}

func createOSTCKEscapeSymlink(
	t *testing.T,
	_ tck.ScopedRootFSFixture,
	root pathalg.LocalDir,
) (tck.EscapeSymlinkFixture, bool, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return tck.EscapeSymlinkFixture{}, false, nil
	}

	outsideDir := t.TempDir()
	const outsideName = "secret.txt"
	outsideContent := []byte("outside-secret-payload-do-not-leak")
	outsideFile := filepath.Join(outsideDir, outsideName)
	if err := os.WriteFile(outsideFile, outsideContent, 0o600); err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}

	fileLink := mustHostDest(t, "file-escape")
	dirLink := mustHostDest(t, "dir-escape")
	if err := os.Symlink(outsideFile, filepath.Join(root.Raw(), fileLink.SlashPath())); err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}
	if err := os.Symlink(outsideDir, filepath.Join(root.Raw(), dirLink.SlashPath())); err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}

	return tck.EscapeSymlinkFixture{
		FileLink:       fileLink,
		DirLink:        dirLink,
		OutsideName:    outsideName,
		OutsideContent: outsideContent,
		OutsideFingerprint: func(t *testing.T) string {
			t.Helper()
			return fingerprintDir(t, outsideDir)
		},
	}, true, nil
}

func fingerprintDir(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	requireNoErr(t, "ReadDir outside", err)
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	slices.Sort(names)

	h := sha256.New()
	for _, name := range names {
		full := filepath.Join(dir, name)
		fi, err := os.Lstat(full)
		requireNoErr(t, "Lstat outside entry", err)
		_, _ = fmt.Fprintf(h, "%s|%s|%d\n", name, fi.Mode().Type().String(), fi.Size())
		if fi.Mode().IsRegular() {
			data, err := os.ReadFile(full)
			requireNoErr(t, "ReadFile outside entry", err)
			_, _ = h.Write(data)
			_, _ = h.Write([]byte{'\n'})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
