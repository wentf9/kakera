package sim

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.RootHandle       = (*simRootHandle)(nil)
	_ ports.RandomAccessFile = (*simRandomAccessFile)(nil)
	_ ports.SyncWriteCloser  = (*simSyncWriter)(nil)
	_ io.ReadCloser          = (*simReadCloser)(nil)
)

type simRootHandle struct {
	fs       *SimScopedFS
	rootDir  pathalg.LocalDir
	rootNode *simInode
	expired  atomic.Bool
}

func (h *simRootHandle) Flavor() pathalg.LocalPathFlavor {
	if h == nil || h.fs == nil || h.expired.Load() {
		return pathalg.LocalPathFlavorInvalid
	}
	return h.fs.flavor
}

func (h *simRootHandle) checkActiveAndDest(dest pathalg.LocalRootedDest) error {
	if h == nil || h.fs == nil || h.expired.Load() || h.rootNode == nil {
		return ports.ErrHandleExpired
	}
	return h.fs.validateDest(dest)
}

func (h *simRootHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	if err := h.checkActiveAndDest(dest); err != nil {
		return ports.FileInfo{}, err
	}
	if err := h.fs.runFaultHook(FSOpLstat, h.rootDir, dest); err != nil {
		return ports.FileInfo{}, err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	node, err := h.fs.resolveNodeLocked(h.rootNode, dest, false)
	if err != nil {
		return ports.FileInfo{}, err
	}
	var size int64
	if node.kind == inodeFile {
		size = int64(len(node.data))
	}
	return ports.FileInfo{
		Name:      dest.Base(),
		Size:      size,
		Mode:      node.mode,
		ModTime:   node.modTime,
		IsDir:     node.kind == inodeDir,
		IsSymlink: node.kind == inodeSymlink,
	}, nil
}

func (h *simRootHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	if err := h.checkActiveAndDest(dest); err != nil {
		return nil, err
	}
	if err := h.fs.runFaultHook(FSOpReadFile, h.rootDir, dest); err != nil {
		return nil, err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	node, err := h.fs.resolveNodeLocked(h.rootNode, dest, true)
	if err != nil {
		return nil, err
	}
	if node.kind != inodeFile {
		return nil, fmt.Errorf("%w: %s is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	return bytes.Clone(node.data), nil
}

func (h *simRootHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	if err := h.checkActiveAndDest(dest); err != nil {
		return nil, err
	}
	if err := h.fs.runFaultHook(FSOpOpenRead, h.rootDir, dest); err != nil {
		return nil, err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	node, err := h.fs.resolveNodeLocked(h.rootNode, dest, true)
	if err != nil {
		return nil, err
	}
	if node.kind != inodeFile {
		return nil, fmt.Errorf("%w: %s is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	rc := &simReadCloser{
		fs:   h.fs,
		data: bytes.Clone(node.data),
	}
	h.fs.openHandles[rc] = struct{}{}
	return rc, nil
}

func (h *simRootHandle) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	if err := h.checkActiveAndDest(dest); err != nil {
		return nil, err
	}
	if err := h.fs.runFaultHook(FSOpOpenWriteNew, h.rootDir, dest); err != nil {
		return nil, err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	parent, base, err := h.fs.resolveParentLocked(h.rootNode, dest)
	if err != nil {
		return nil, err
	}
	if existing, ok := parent.entries[base]; ok {
		if existing.kind == inodeSymlink && existing.symlinkEscape {
			return nil, fmt.Errorf("%w: %s", ports.ErrPathEscape, dest.SlashPath())
		}
		return nil, fmt.Errorf("%w: %s", ports.ErrAlreadyExists, dest.SlashPath())
	}
	vol := h.fs.volumeForDirLocked(h.rootDir)
	if vol.constrained && vol.available == 0 {
		return nil, fmt.Errorf("%w: volume %s has zero available space", ports.ErrInsufficientSpace, vol.id)
	}
	node := h.fs.newFileInodeLocked(perm, vol.id)
	node.createdParent = parent
	node.createdName = base
	parent.entries[base] = node
	w := &simSyncWriter{
		fs:    h.fs,
		dir:   h.rootDir,
		dest:  dest,
		inode: node,
	}
	h.fs.openHandles[w] = struct{}{}
	return w, nil
}

func (h *simRootHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	if err := h.checkActiveAndDest(dest); err != nil {
		return err
	}
	if err := h.fs.runFaultHook(FSOpMkdirAll, h.rootDir, dest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	cur := h.rootNode
	volID := h.fs.volumeIDForDirLocked(h.rootDir)
	mode := normalizeDirPerm(perm)
	for _, seg := range dest.Segments() {
		next, ok := cur.entries[seg]
		if !ok {
			next = h.fs.newDirInodeLocked(mode, volID)
			cur.entries[seg] = next
			cur.durableEntries[seg] = next
			cur = next
			continue
		}
		if next.kind == inodeSymlink {
			if next.symlinkEscape {
				return fmt.Errorf("%w: symlink %q escapes root", ports.ErrPathEscape, seg)
			}
			resolved, err := h.fs.followSymlinkLocked(h.rootNode, cur, next, 0)
			if err != nil {
				return err
			}
			next = resolved
		}
		if next.kind != inodeDir {
			return fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, seg)
		}
		cur = next
	}
	return nil
}

func (h *simRootHandle) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	if err := h.checkActiveAndDest(dest); err != nil {
		return err
	}
	if err := h.fs.runFaultHook(FSOpAtomicReplace, h.rootDir, dest); err != nil {
		return err
	}
	if err := h.fs.runFaultHook(FSOpSync, h.rootDir, dest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	parent, base, err := h.fs.resolveParentLocked(h.rootNode, dest)
	if err != nil {
		h.fs.mu.Unlock()
		return err
	}
	oldNode, hadOld := parent.entries[base]
	if hadOld {
		if oldNode.kind == inodeSymlink && oldNode.symlinkEscape {
			h.fs.mu.Unlock()
			return fmt.Errorf("%w: %s", ports.ErrPathEscape, dest.SlashPath())
		}
		if oldNode.kind == inodeDir {
			h.fs.mu.Unlock()
			return fmt.Errorf("%w: cannot replace directory %s", ports.ErrInvalidArgument, dest.SlashPath())
		}
	}
	volID := h.fs.volumeIDForDirLocked(h.rootDir)
	newNode := h.fs.newFileInodeLocked(perm, volID)
	if err := h.fs.chargeSpaceLocked(newNode, int64(len(data))); err != nil {
		h.fs.mu.Unlock()
		return err
	}
	newNode.data = bytes.Clone(data)
	newNode.durableData = bytes.Clone(data)
	parent.entries[base] = newNode
	h.fs.recomputeVolumeSpaceLocked()
	h.fs.mu.Unlock()

	if err := h.fs.runFaultHook(FSOpSyncDir, h.rootDir, dest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	syncDirNodeLocked(parent)
	h.fs.mu.Unlock()
	return nil
}

func (h *simRootHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	if err := h.checkActiveAndDest(src); err != nil {
		return err
	}
	if err := h.fs.validateDest(dst); err != nil {
		return err
	}
	if err := h.fs.runFaultHook(FSOpRename, h.rootDir, dst); err != nil {
		return err
	}
	h.fs.mu.Lock()
	srcParent, dstParent, err := h.fs.renameVolatileLocked(h.rootNode, src, h.rootNode, dst, false)
	autoSync := h.fs.autoSyncDirOnRename
	h.fs.mu.Unlock()
	if err != nil {
		return err
	}
	if err := h.fs.runFaultHook(FSOpSyncDir, h.rootDir, dst); err != nil {
		return err
	}
	if autoSync {
		h.fs.mu.Lock()
		syncDirNodeLocked(srcParent)
		syncDirNodeLocked(dstParent)
		h.fs.mu.Unlock()
	}
	return nil
}

func (h *simRootHandle) Remove(dest pathalg.LocalRootedDest) error {
	if err := h.checkActiveAndDest(dest); err != nil {
		return err
	}
	if err := h.fs.runFaultHook(FSOpRemove, h.rootDir, dest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	parent, base, err := h.fs.resolveParentLocked(h.rootNode, dest)
	if err != nil {
		h.fs.mu.Unlock()
		return err
	}
	node, ok := parent.entries[base]
	if !ok {
		h.fs.mu.Unlock()
		return fmt.Errorf("%w: %s", ports.ErrNotFound, dest.SlashPath())
	}
	if node.kind == inodeDir && len(node.entries) > 0 {
		h.fs.mu.Unlock()
		return fmt.Errorf("%w: directory %s is not empty", ports.ErrInvalidArgument, dest.SlashPath())
	}
	delete(parent.entries, base)
	h.fs.recomputeVolumeSpaceLocked()
	autoSync := h.fs.autoSyncDirOnRename
	h.fs.mu.Unlock()

	if err := h.fs.runFaultHook(FSOpSyncDir, h.rootDir, dest); err != nil {
		return err
	}
	if autoSync {
		h.fs.mu.Lock()
		syncDirNodeLocked(parent)
		h.fs.mu.Unlock()
	}
	return nil
}

func (h *simRootHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	if h == nil || h.fs == nil || h.expired.Load() || h.rootNode == nil {
		return ports.ErrHandleExpired
	}
	targetDest, hasDest := dest.Get()
	if hasDest {
		if err := h.fs.validateDest(targetDest); err != nil {
			return err
		}
	}
	if err := h.fs.runFaultHook(FSOpSyncDir, h.rootDir, targetDest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if !hasDest {
		syncDirNodeLocked(h.rootNode)
		return nil
	}
	node, err := h.fs.resolveNodeLocked(h.rootNode, targetDest, true)
	if err != nil {
		return err
	}
	if node.kind != inodeDir {
		return fmt.Errorf("%w: %s is not a directory", ports.ErrInvalidArgument, targetDest.SlashPath())
	}
	syncDirNodeLocked(node)
	return nil
}

type simRandomAccessFile struct {
	fs       *SimScopedFS
	dir      pathalg.LocalDir
	dest     pathalg.LocalRootedDest
	inode    *simInode
	readOnly bool
	closed   atomic.Bool
}

func (f *simRandomAccessFile) forceClose() {
	f.closed.Store(true)
}

func (f *simRandomAccessFile) ReadAt(p []byte, off int64) (int, error) {
	if f.closed.Load() {
		return 0, fs.ErrClosed
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ports.ErrInvalidArgument, off)
	}
	if err := f.fs.runFaultHook(FSOpReadAt, f.dir, f.dest); err != nil {
		return 0, err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed.Load() {
		return 0, fs.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	size := int64(len(f.inode.data))
	if off >= size {
		return 0, io.EOF
	}
	n := copy(p, f.inode.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *simRandomAccessFile) WriteAt(p []byte, off int64) (int, error) {
	if f.closed.Load() {
		return 0, fs.ErrClosed
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ports.ErrInvalidArgument, off)
	}
	if f.readOnly {
		return 0, ports.ErrReadOnly
	}
	if err := f.fs.runFaultHook(FSOpWriteAt, f.dir, f.dest); err != nil {
		return 0, err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed.Load() {
		return 0, fs.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	return f.fs.writeInodeAtLocked(f.inode, p, off)
}

func (f *simRandomAccessFile) Preallocate(size int64) error {
	if f.closed.Load() {
		return fs.ErrClosed
	}
	if size < 0 {
		return fmt.Errorf("%w: negative preallocate size %d", ports.ErrInvalidArgument, size)
	}
	if f.readOnly {
		return ports.ErrReadOnly
	}
	if err := f.fs.runFaultHook(FSOpPreallocate, f.dir, f.dest); err != nil {
		return err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed.Load() {
		return fs.ErrClosed
	}
	if size <= f.inode.prealloc {
		return nil
	}
	need := max(int64(len(f.inode.data)), size)
	if err := f.fs.chargeSpaceLocked(f.inode, need); err != nil {
		return err
	}
	f.inode.prealloc = size
	return nil
}

func (f *simRandomAccessFile) Sync() error {
	if f.closed.Load() {
		return fs.ErrClosed
	}
	if f.readOnly {
		return ports.ErrReadOnly
	}
	if err := f.fs.runFaultHook(FSOpSync, f.dir, f.dest); err != nil {
		return err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed.Load() {
		return fs.ErrClosed
	}
	syncFileInodeLocked(f.inode)
	return nil
}

func (f *simRandomAccessFile) Size() (int64, error) {
	if f.closed.Load() {
		return 0, fs.ErrClosed
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed.Load() {
		return 0, fs.ErrClosed
	}
	return int64(len(f.inode.data)), nil
}

func (f *simRandomAccessFile) Close() error {
	if f.closed.Swap(true) {
		return nil
	}
	f.fs.mu.Lock()
	delete(f.fs.openHandles, f)
	f.fs.mu.Unlock()
	return nil
}

type simSyncWriter struct {
	fs     *SimScopedFS
	dir    pathalg.LocalDir
	dest   pathalg.LocalRootedDest
	inode  *simInode
	mu     sync.Mutex
	off    int64
	closed atomic.Bool
}

func (w *simSyncWriter) forceClose() {
	w.closed.Store(true)
}

func (w *simSyncWriter) Write(p []byte) (int, error) {
	if w.closed.Load() {
		return 0, fs.ErrClosed
	}
	if err := w.fs.runFaultHook(FSOpWriteAt, w.dir, w.dest); err != nil {
		return 0, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fs.mu.Lock()
	defer w.fs.mu.Unlock()
	if w.closed.Load() {
		return 0, fs.ErrClosed
	}
	n, err := w.fs.writeInodeAtLocked(w.inode, p, w.off)
	w.off += int64(n)
	return n, err
}

func (w *simSyncWriter) Sync() error {
	if w.closed.Load() {
		return fs.ErrClosed
	}
	if err := w.fs.runFaultHook(FSOpSync, w.dir, w.dest); err != nil {
		return err
	}
	w.fs.mu.Lock()
	defer w.fs.mu.Unlock()
	if w.closed.Load() {
		return fs.ErrClosed
	}
	syncFileInodeLocked(w.inode)
	return nil
}

func (w *simSyncWriter) Close() error {
	if w.closed.Swap(true) {
		return nil
	}
	w.fs.mu.Lock()
	delete(w.fs.openHandles, w)
	w.fs.mu.Unlock()
	return nil
}

type simReadCloser struct {
	fs     *SimScopedFS
	mu     sync.Mutex
	data   []byte
	pos    int
	closed atomic.Bool
}

func (r *simReadCloser) forceClose() {
	r.closed.Store(true)
}

func (r *simReadCloser) Read(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, fs.ErrClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed.Load() {
		return 0, fs.ErrClosed
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func (r *simReadCloser) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	r.fs.mu.Lock()
	delete(r.fs.openHandles, r)
	r.fs.mu.Unlock()
	return nil
}
