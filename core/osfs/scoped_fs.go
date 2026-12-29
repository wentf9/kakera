package osfs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ScopedRootFS        = (*ScopedFS)(nil)
	_ ports.PermissionTightener = (*ScopedFS)(nil)
	_ ports.RootHandle          = (*rootHandle)(nil)
	_ ports.SyncWriteCloser     = (*syncFileWriter)(nil)
)

//kakera:opaque
//kakera:failclosed
type ScopedFS struct {
	valid bool
}

func NewScopedFS() *ScopedFS {
	return &ScopedFS{valid: true}
}

func (s *ScopedFS) IsValid() bool {
	return s != nil && s.valid
}

func (s *ScopedFS) LocalPathFlavor() pathalg.LocalPathFlavor {
	if !s.IsValid() {
		return pathalg.LocalPathFlavorInvalid
	}
	return HostLocalPathFlavor()
}

func (s *ScopedFS) EnsureRoot(dir pathalg.LocalDir, perm fs.FileMode) error {
	if err := s.validateDir(dir); err != nil {
		return err
	}
	return ensureRootOS(dir.Raw(), sanitizePerm(perm, defaultDirPerm))
}

func openVerifiedRoot(nativeDir string) (*os.Root, error) {
	return openVerifiedRootWith(nativeDir, os.Lstat, os.OpenRoot)
}

func openVerifiedRootWith(
	nativeDir string,
	lstatFn func(string) (fs.FileInfo, error),
	openRootFn func(string) (*os.Root, error),
) (*os.Root, error) {
	fi, err := lstatFn(nativeDir)
	if err != nil {
		return nil, mapOSError(err)
	}
	if err := verifyRootDirInfo(nativeDir, fi); err != nil {
		return nil, err
	}
	osRoot, err := openRootFn(nativeDir)
	if err != nil {
		return nil, mapRootOpenError(nativeDir, err)
	}
	dotFI, err := osRoot.Stat(".")
	if err != nil {
		return nil, closeRootOnErr(osRoot, mapOSError(err))
	}
	if !os.SameFile(fi, dotFI) {
		return nil, closeRootOnErr(osRoot, fmt.Errorf("%w: root directory %q changed during open", ports.ErrPathEscape, nativeDir))
	}
	return osRoot, nil
}

func closeRootOnErr(osRoot *os.Root, err error) error {
	if osRoot == nil {
		return err
	}
	if closeErr := osRoot.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
		return errors.Join(err, mapOSError(closeErr))
	}
	return err
}

func (s *ScopedFS) StatSpace(dir pathalg.LocalDir) (info ports.DiskSpaceInfo, retErr error) {
	if err := s.validateDir(dir); err != nil {
		return ports.DiskSpaceInfo{}, err
	}
	osRoot, err := openVerifiedRoot(dir.Raw())
	if err != nil {
		return ports.DiskSpaceInfo{}, err
	}
	defer func() {
		if closeErr := osRoot.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			info = ports.DiskSpaceInfo{}
			retErr = errors.Join(retErr, mapOSError(closeErr))
		}
	}()
	return statSpaceOS(dir.Raw(), osRoot)
}

//kakera:syncclosure
//kakera:borrowed
func (s *ScopedFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) (retErr error) {
	if !s.IsValid() {
		return fmt.Errorf("%w: ScopedFS is not initialized", ports.ErrInvalidArgument)
	}
	if fn == nil {
		return fmt.Errorf("%w: WithRoot callback must not be nil", ports.ErrInvalidArgument)
	}
	if err := validateDirFlavor(dir, HostLocalPathFlavor()); err != nil {
		return err
	}
	osRoot, err := openVerifiedRoot(dir.Raw())
	if err != nil {
		return err
	}
	handle := &rootHandle{
		root:   osRoot,
		flavor: HostLocalPathFlavor(),
	}
	handle.active.Store(true)
	defer func() {
		handle.active.Store(false)
		if closeErr := osRoot.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			retErr = errors.Join(retErr, mapOSError(closeErr))
		}
	}()
	return fn(handle)
}

func (s *ScopedFS) OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.RandomAccessFile, error) {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return nil, err
	}
	osRoot, err := openVerifiedRoot(dir.Raw())
	if err != nil {
		return nil, err
	}
	defer func() { _ = osRoot.Close() }()

	return openRandomAccessInRoot(osRoot, dest, perm, syncRootDirOS)
}

func (s *ScopedFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return nil, err
	}
	osRoot, err := openVerifiedRoot(dir.Raw())
	if err != nil {
		return nil, err
	}
	defer func() { _ = osRoot.Close() }()

	return openRandomAccessReadOnlyInRoot(osRoot, dest)
}

// isWindowsSymlinkOrReparseSurrogate classifies symlinks and Windows
// name-surrogate reparse points (such as NTFS directory junctions / mount
// points, which Go 1.23+ Lstat reports with ModeIrregular and ModeDir cleared),
// while keeping non-surrogate reparse directories (e.g. cloud placeholders that
// retain ModeDir) allowed.
func isWindowsSymlinkOrReparseSurrogate(fi fs.FileInfo) bool {
	if fi == nil {
		return false
	}
	mode := fi.Mode()
	return mode&fs.ModeSymlink != 0 || (!fi.IsDir() && mode&fs.ModeIrregular != 0)
}

// rejectNonRegularLeaf rejects directories and POSIX special files (FIFOs,
// sockets, devices) before open so O_RDONLY/O_WRONLY cannot block indefinitely
// on a FIFO or invoke device/socket open. Symlinks and Windows reparse
// surrogates (ModeIrregular) are classified earlier as ports.ErrPathEscape.
func rejectNonRegularLeaf(fi fs.FileInfo, dest pathalg.LocalRootedDest) error {
	if fi == nil {
		return nil
	}
	if fi.IsDir() {
		return fmt.Errorf("%w: %q is a directory", ports.ErrInvalidArgument, dest.SlashPath())
	}
	if fi.Mode()&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice) != 0 {
		return fmt.Errorf("%w: %q is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	return nil
}

func openReadOnlyRegularFileInRoot(osRoot *os.Root, dest pathalg.LocalRootedDest) (*os.File, error) {
	if err := rejectParentSymlinks(osRoot, dest, false); err != nil {
		return nil, err
	}
	fi, err := rejectLeafSymlink(osRoot, dest, false)
	if err != nil {
		return nil, err
	}
	if err := rejectNonRegularLeaf(fi, dest); err != nil {
		return nil, err
	}
	f, err := openFileNoFollowInRootOS(osRoot, dest, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, mapOSError(err)
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	return f, nil
}

func openRandomAccessReadOnlyInRoot(
	osRoot *os.Root,
	dest pathalg.LocalRootedDest,
) (ports.RandomAccessFile, error) {
	f, err := openReadOnlyRegularFileInRoot(osRoot, dest)
	if err != nil {
		return nil, err
	}
	return newReadOnlyRandomAccessFile(f), nil
}

func openRandomAccessInRoot(
	osRoot *os.Root,
	dest pathalg.LocalRootedDest,
	perm fs.FileMode,
	syncDir func(root *os.Root, rel string) error,
) (ports.RandomAccessFile, error) {
	if err := mkdirAllSegmentsInRootWithSync(osRoot, dest.DirSegments(), defaultDirPerm, syncDir); err != nil {
		return nil, err
	}
	fi, err := rejectLeafSymlink(osRoot, dest, true)
	if err != nil {
		return nil, err
	}
	if err := rejectNonRegularLeaf(fi, dest); err != nil {
		return nil, err
	}

	f, err := openFileNoFollowInRootOS(osRoot, dest, os.O_RDWR|os.O_CREATE, sanitizePerm(perm, defaultFilePerm))
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, mapOSError(err)
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	if fi == nil && syncDir != nil {
		if syncErr := syncDir(osRoot, parentRel(dest)); syncErr != nil {
			_ = f.Close()
			return nil, syncErr
		}
	}
	return newRandomAccessFile(f), nil
}

func (s *ScopedFS) RenameAcrossDirs(
	srcDir pathalg.LocalDir,
	srcDest pathalg.LocalRootedDest,
	dstDir pathalg.LocalDir,
	dstDest pathalg.LocalRootedDest,
) error {
	if err := s.validateDirAndDest(srcDir, srcDest); err != nil {
		return err
	}
	if err := s.validateDirAndDest(dstDir, dstDest); err != nil {
		return err
	}
	if srcDir.Equal(dstDir) {
		return s.WithRoot(srcDir, func(root ports.RootHandle) error {
			return root.Rename(srcDest, dstDest)
		})
	}
	srcRoot, err := openVerifiedRoot(srcDir.Raw())
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()

	dstRoot, err := openVerifiedRoot(dstDir.Raw())
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	if err := prepareCrossDirRename(srcRoot, srcDest, dstRoot, dstDest); err != nil {
		return err
	}
	return renameAcrossDirsOS(srcDir, srcRoot, srcDest, dstDir, dstRoot, dstDest)
}

func (s *ScopedFS) TightenDirOwnerOnly(dir pathalg.LocalDir) error {
	if err := s.validateDir(dir); err != nil {
		return err
	}
	return tightenDirOwnerOnlyOS(dir.Raw())
}

func (s *ScopedFS) TightenFileOwnerOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return err
	}
	return tightenFileOwnerOnlyOS(dir.Raw(), dest)
}

func (s *ScopedFS) validateDir(dir pathalg.LocalDir) error {
	if !s.IsValid() {
		return fmt.Errorf("%w: ScopedFS is not initialized", ports.ErrInvalidArgument)
	}
	return validateDirFlavor(dir, HostLocalPathFlavor())
}

func (s *ScopedFS) validateDirAndDest(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	if err := s.validateDir(dir); err != nil {
		return err
	}
	return validateDestFlavor(dest, HostLocalPathFlavor())
}

func validateDirFlavor(dir pathalg.LocalDir, expected pathalg.LocalPathFlavor) error {
	if !dir.IsValid() {
		return fmt.Errorf("%w: invalid local directory", ports.ErrInvalidArgument)
	}
	if dir.Flavor() != expected {
		return fmt.Errorf("%w: directory flavor %s does not match host flavor %s", ports.ErrFlavorMismatch, dir.Flavor(), expected)
	}
	return nil
}

func validateDestFlavor(dest pathalg.LocalRootedDest, expected pathalg.LocalPathFlavor) error {
	if !dest.IsValid() {
		return fmt.Errorf("%w: invalid rooted destination", ports.ErrInvalidArgument)
	}
	if dest.Flavor() != expected {
		return fmt.Errorf("%w: destination flavor %s does not match host flavor %s", ports.ErrFlavorMismatch, dest.Flavor(), expected)
	}
	return nil
}

func prepareCrossDirRename(
	srcRoot *os.Root,
	srcDest pathalg.LocalRootedDest,
	dstRoot *os.Root,
	dstDest pathalg.LocalRootedDest,
) error {
	if err := rejectParentSymlinks(srcRoot, srcDest, true); err != nil {
		return err
	}
	if err := rejectParentSymlinks(dstRoot, dstDest, true); err != nil {
		return err
	}
	srcInfo, err := rejectLeafSymlink(srcRoot, srcDest, false)
	if err != nil {
		return err
	}
	dstInfo, err := rejectLeafSymlink(dstRoot, dstDest, true)
	if err != nil {
		return err
	}
	if dstInfo != nil && dstInfo.IsDir() != srcInfo.IsDir() {
		return fmt.Errorf("%w: cannot rename across file/directory kind mismatch", ports.ErrInvalidArgument)
	}
	return nil
}

type rootHandle struct {
	root   *os.Root
	flavor pathalg.LocalPathFlavor
	active atomic.Bool
}

func (h *rootHandle) checkActive() error {
	if h == nil || !h.active.Load() || h.root == nil {
		return ports.ErrHandleExpired
	}
	return nil
}

func (h *rootHandle) checkActiveDest(dest pathalg.LocalRootedDest) error {
	if err := h.checkActive(); err != nil {
		return err
	}
	return validateDestFlavor(dest, h.flavor)
}

func (h *rootHandle) Flavor() pathalg.LocalPathFlavor {
	if h == nil || !h.active.Load() {
		return pathalg.LocalPathFlavorInvalid
	}
	return h.flavor
}

func (h *rootHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	if err := h.checkActiveDest(dest); err != nil {
		return ports.FileInfo{}, err
	}
	if err := rejectParentSymlinks(h.root, dest, false); err != nil {
		return ports.FileInfo{}, err
	}
	fi, err := h.root.Lstat(dest.SlashPath())
	if err != nil {
		return ports.FileInfo{}, mapOSError(err)
	}
	return ports.FileInfo{
		Name:      dest.Base(),
		Size:      fi.Size(),
		Mode:      fi.Mode(),
		ModTime:   fi.ModTime(),
		IsDir:     fi.IsDir(),
		IsSymlink: isSymlinkOrReparseSurrogate(fi),
	}, nil
}

func (h *rootHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	r, err := h.OpenRead(dest)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(r)
	closeErr := r.Close()
	if readErr != nil {
		return nil, mapOSError(readErr)
	}
	if closeErr != nil {
		return nil, mapOSError(closeErr)
	}
	return data, nil
}

func (h *rootHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	if err := h.checkActiveDest(dest); err != nil {
		return nil, err
	}
	return openReadOnlyRegularFileInRoot(h.root, dest)
}

func (h *rootHandle) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	if err := h.checkActiveDest(dest); err != nil {
		return nil, err
	}
	if err := rejectParentSymlinks(h.root, dest, true); err != nil {
		return nil, err
	}
	if fi, err := rejectLeafSymlink(h.root, dest, true); err != nil {
		return nil, err
	} else if fi != nil {
		return nil, fmt.Errorf("%w: %q already exists", ports.ErrAlreadyExists, dest.SlashPath())
	}
	f, err := openFileNoFollowInRootOS(h.root, dest, os.O_RDWR|os.O_CREATE|os.O_EXCL, sanitizePerm(perm, defaultFilePerm))
	if err != nil {
		return nil, err
	}
	return &syncFileWriter{file: f}, nil
}

func (h *rootHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	if err := h.checkActiveDest(dest); err != nil {
		return err
	}
	return mkdirAllSegmentsInRoot(h.root, dest.Segments(), sanitizePerm(perm, defaultDirPerm))
}

func (h *rootHandle) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	if err := h.checkActiveDest(dest); err != nil {
		return err
	}
	if err := rejectParentSymlinks(h.root, dest, true); err != nil {
		return err
	}
	if fi, err := rejectLeafSymlink(h.root, dest, true); err != nil {
		return err
	} else if fi != nil && fi.IsDir() {
		return fmt.Errorf("%w: cannot atomically replace directory %q", ports.ErrInvalidArgument, dest.SlashPath())
	}
	tmpDest, f, err := createSiblingTempFile(h.root, dest, sanitizePerm(perm, defaultFilePerm))
	if err != nil {
		return err
	}
	committed := false
	openFile := f
	defer func() {
		if openFile != nil {
			_ = openFile.Close()
		}
		if !committed {
			_ = h.root.Remove(tmpDest.SlashPath())
		}
	}()
	if err := writeAll(f, data); err != nil {
		return mapOSError(err)
	}
	syncErr := f.Sync()
	openFile = nil
	if err := errors.Join(syncErr, f.Close()); err != nil {
		return mapOSError(err)
	}
	if err := h.root.Rename(tmpDest.SlashPath(), dest.SlashPath()); err != nil {
		return mapOSError(err)
	}
	committed = true
	return syncRootDirOS(h.root, parentRel(dest))
}

func (h *rootHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	if err := h.checkActiveDest(src); err != nil {
		return err
	}
	if err := h.checkActiveDest(dst); err != nil {
		return err
	}
	if err := prepareCrossDirRename(h.root, src, h.root, dst); err != nil {
		return err
	}
	if err := h.root.Rename(src.SlashPath(), dst.SlashPath()); err != nil {
		return mapOSError(err)
	}
	dstParent := parentRel(dst)
	err := syncRootDirOS(h.root, dstParent)
	if srcParent := parentRel(src); srcParent != dstParent {
		err = errors.Join(err, syncRootDirOS(h.root, srcParent))
	}
	return err
}

func (h *rootHandle) Remove(dest pathalg.LocalRootedDest) error {
	if err := h.checkActiveDest(dest); err != nil {
		return err
	}
	if err := rejectParentSymlinks(h.root, dest, true); err != nil {
		return err
	}
	if _, err := rejectLeafSymlink(h.root, dest, false); err != nil {
		return err
	}
	if err := h.root.Remove(dest.SlashPath()); err != nil {
		return mapOSError(err)
	}
	return syncRootDirOS(h.root, parentRel(dest))
}

func (h *rootHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	if err := h.checkActive(); err != nil {
		return err
	}
	d, ok := dest.Get()
	if !ok {
		return syncRootDirOS(h.root, ".")
	}
	if err := validateDestFlavor(d, h.flavor); err != nil {
		return err
	}
	if err := rejectParentSymlinks(h.root, d, true); err != nil {
		return err
	}
	fi, err := rejectLeafSymlink(h.root, d, false)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, d.SlashPath())
	}
	return syncRootDirOS(h.root, d.SlashPath())
}

type syncFileWriter struct {
	mu     sync.Mutex
	file   *os.File
	closed bool
}

func (w *syncFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return 0, os.ErrClosed
	}
	n, err := w.file.Write(p)
	if err != nil {
		return n, mapOSError(err)
	}
	return n, nil
}

func (w *syncFileWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		return os.ErrClosed
	}
	return mapOSError(w.file.Sync())
}

func (w *syncFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.file == nil {
		w.closed = true
		return nil
	}
	w.closed = true
	f := w.file
	w.file = nil
	return mapOSError(f.Close())
}

func rejectParentSymlinks(root *os.Root, dest pathalg.LocalRootedDest, requireExist bool) error {
	segs := dest.DirSegments()
	for i := range segs {
		sub := strings.Join(segs[:i+1], "/")
		fi, err := root.Lstat(sub)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && !requireExist {
				return nil
			}
			return mapOSError(err)
		}
		if isSymlinkOrReparseSurrogate(fi) {
			return fmt.Errorf("%w: parent component %q is a symlink", ports.ErrPathEscape, sub)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: parent component %q is not a directory", ports.ErrInvalidArgument, sub)
		}
	}
	return nil
}

func rejectLeafSymlink(root *os.Root, dest pathalg.LocalRootedDest, allowMissing bool) (fs.FileInfo, error) {
	fi, err := root.Lstat(dest.SlashPath())
	if err != nil {
		if allowMissing && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, mapOSError(err)
	}
	if isSymlinkOrReparseSurrogate(fi) {
		return nil, fmt.Errorf("%w: %q is a symlink", ports.ErrPathEscape, dest.SlashPath())
	}
	return fi, nil
}

func mkdirAllSegmentsInRoot(root *os.Root, segs []string, mode fs.FileMode) error {
	return mkdirAllSegmentsInRootWithSync(root, segs, mode, syncRootDirOS)
}

func mkdirAllSegmentsInRootWithSync(
	root *os.Root,
	segs []string,
	mode fs.FileMode,
	syncDir func(root *os.Root, rel string) error,
) error {
	for i := range segs {
		sub := strings.Join(segs[:i+1], "/")
		err := root.Mkdir(sub, mode)
		if err == nil {
			if syncDir != nil {
				parent := "."
				if i > 0 {
					parent = strings.Join(segs[:i], "/")
				}
				if syncErr := syncDir(root, parent); syncErr != nil {
					return syncErr
				}
			}
			continue
		}
		if !errors.Is(err, fs.ErrExist) {
			return mapOSError(err)
		}
		fi, lErr := root.Lstat(sub)
		if lErr != nil {
			return mapOSError(lErr)
		}
		if isSymlinkOrReparseSurrogate(fi) {
			return fmt.Errorf("%w: directory component %q is a symlink", ports.ErrPathEscape, sub)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: %q exists and is not a directory", ports.ErrAlreadyExists, sub)
		}
	}
	return nil
}

func createSiblingTempFile(root *os.Root, dest pathalg.LocalRootedDest, mode fs.FileMode) (pathalg.LocalRootedDest, *os.File, error) {
	var zeroDest pathalg.LocalRootedDest
	const maxAttempts = 8
	for range maxAttempts {
		tmpDest, err := makeSiblingTempDest(dest)
		if err != nil {
			return zeroDest, nil, err
		}
		f, err := openFileNoFollowInRootOS(root, tmpDest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err == nil {
			return tmpDest, f, nil
		}
		if errors.Is(err, ports.ErrAlreadyExists) {
			continue
		}
		return zeroDest, nil, err
	}
	return zeroDest, nil, fmt.Errorf("%w: failed to allocate unique sibling temp file for %q", ports.ErrAlreadyExists, dest.SlashPath())
}

func makeSiblingTempDest(dest pathalg.LocalRootedDest) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return zeroDest, fmt.Errorf("osfs: generate temp token: %w", err)
	}
	tmpName := ".kakera-tmp-" + hex.EncodeToString(buf[:])
	tmpDest, err := dest.WithBase(tmpName)
	if err != nil {
		return zeroDest, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	return tmpDest, nil
}

func parentRel(dest pathalg.LocalRootedDest) string {
	dirSegs := dest.DirSegments()
	if len(dirSegs) == 0 {
		return "."
	}
	return strings.Join(dirSegs, "/")
}

func sanitizePerm(perm, fallback fs.FileMode) fs.FileMode {
	if p := perm.Perm(); p != 0 {
		return p
	}
	return fallback
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
