package tck_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
)

type memEntryKind uint8

const (
	memFile memEntryKind = iota + 1
	memDir
	memSymlinkEscape
)

type memEntry struct {
	kind memEntryKind
	data []byte
	perm fs.FileMode
}

type rootEntries map[string]*memEntry

type memFS struct {
	mu            sync.Mutex
	flavor        pathalg.LocalPathFlavor
	volumes       map[string]string
	rootsByRawDir map[string]rootEntries
}

func newMemFS(flavor pathalg.LocalPathFlavor) *memFS {
	return &memFS{
		flavor:        flavor,
		volumes:       make(map[string]string),
		rootsByRawDir: make(map[string]rootEntries),
	}
}

func (m *memFS) LocalPathFlavor() pathalg.LocalPathFlavor { return m.flavor }

func (m *memFS) checkDir(dir pathalg.LocalDir) error {
	if !dir.IsValid() {
		return ports.ErrInvalidArgument
	}
	if dir.Flavor() != m.flavor {
		return ports.ErrFlavorMismatch
	}
	return nil
}

func (m *memFS) checkDest(dest pathalg.LocalRootedDest) error {
	if !dest.IsValid() {
		return ports.ErrInvalidArgument
	}
	if dest.Flavor() != m.flavor {
		return ports.ErrFlavorMismatch
	}
	return nil
}

func (m *memFS) EnsureRoot(dir pathalg.LocalDir, _ fs.FileMode) error {
	if err := m.checkDir(dir); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.rejectParentFileCollisionLocked(dir); err != nil {
		return err
	}
	if _, ok := m.rootsByRawDir[dir.Raw()]; !ok {
		m.rootsByRawDir[dir.Raw()] = make(rootEntries)
	}
	if _, ok := m.volumes[dir.Raw()]; !ok {
		m.volumes[dir.Raw()] = "vol-default"
	}
	return nil
}

func (m *memFS) rejectParentFileCollisionLocked(dir pathalg.LocalDir) error {
	sep := "/"
	if m.flavor == pathalg.LocalPathFlavorWindows {
		sep = `\`
	}
	for rootRaw, entries := range m.rootsByRawDir {
		prefix := strings.TrimRight(rootRaw, sep) + sep
		if rel, ok := strings.CutPrefix(dir.Raw(), prefix); ok && rel != "" {
			slashRel := strings.ReplaceAll(rel, `\`, "/")
			if ent, exists := entries[slashRel]; exists && ent.kind != memDir {
				return ports.ErrAlreadyExists
			}
		}
	}
	return nil
}

func (m *memFS) StatSpace(dir pathalg.LocalDir) (ports.DiskSpaceInfo, error) {
	if err := m.checkDir(dir); err != nil {
		return ports.DiskSpaceInfo{}, err
	}
	return ports.DiskSpaceInfo{
		TotalBytes:     1 << 30,
		FreeBytes:      512 << 20,
		AvailableBytes: 512 << 20,
	}, nil
}

func (m *memFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	if err := m.checkDir(dir); err != nil {
		return err
	}
	if fn == nil {
		return ports.ErrInvalidArgument
	}
	m.mu.Lock()
	_, ok := m.rootsByRawDir[dir.Raw()]
	m.mu.Unlock()
	if !ok {
		return ports.ErrNotFound
	}
	h := &memRootHandle{fs: m, dir: dir}
	defer h.expired.Store(true)
	return fn(h)
}

func (m *memFS) newExpiredHandle(dir pathalg.LocalDir) ports.RootHandle {
	h := &memRootHandle{fs: m, dir: dir}
	h.expired.Store(true)
	return h
}

func (m *memFS) checkEscapeLocked(entries map[string]*memEntry, dest pathalg.LocalRootedDest, followLast bool) error {
	segs := dest.Segments()
	for i := range segs {
		if !followLast && i == len(segs)-1 {
			break
		}
		p := strings.Join(segs[:i+1], "/")
		if ent, ok := entries[p]; ok && ent.kind == memSymlinkEscape {
			return ports.ErrPathEscape
		}
	}
	return nil
}

func (m *memFS) ensureParentsLocked(entries map[string]*memEntry, dest pathalg.LocalRootedDest) {
	segs := dest.DirSegments()
	for i := range segs {
		p := strings.Join(segs[:i+1], "/")
		if _, ok := entries[p]; !ok {
			entries[p] = &memEntry{kind: memDir, perm: 0o755}
		}
	}
}

func (m *memFS) OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.RandomAccessFile, error) {
	if err := m.checkDir(dir); err != nil {
		return nil, err
	}
	if err := m.checkDest(dest); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, ok := m.rootsByRawDir[dir.Raw()]
	if !ok {
		return nil, ports.ErrNotFound
	}
	if err := m.checkEscapeLocked(entries, dest, true); err != nil {
		return nil, err
	}
	m.ensureParentsLocked(entries, dest)
	ent, exists := entries[dest.SlashPath()]
	if !exists {
		ent = &memEntry{kind: memFile, perm: perm}
		entries[dest.SlashPath()] = ent
	} else if ent.kind != memFile {
		return nil, ports.ErrPathEscape
	}
	return &memRAF{fs: m, ent: ent}, nil
}

func (m *memFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	if err := m.checkDir(dir); err != nil {
		return nil, err
	}
	if err := m.checkDest(dest); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, ok := m.rootsByRawDir[dir.Raw()]
	if !ok {
		return nil, ports.ErrNotFound
	}
	if err := m.checkEscapeLocked(entries, dest, true); err != nil {
		return nil, err
	}
	ent, exists := entries[dest.SlashPath()]
	if !exists {
		return nil, ports.ErrNotFound
	}
	if ent.kind == memDir {
		return nil, ports.ErrInvalidArgument
	}
	if ent.kind != memFile {
		return nil, ports.ErrPathEscape
	}
	return &memRAF{fs: m, ent: ent, readOnly: true}, nil
}

func (m *memFS) RenameAcrossDirs(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error {
	if err := m.checkDir(srcDir); err != nil {
		return err
	}
	if err := m.checkDir(dstDir); err != nil {
		return err
	}
	if err := m.checkDest(srcDest); err != nil {
		return err
	}
	if err := m.checkDest(dstDest); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.volumes[srcDir.Raw()] != m.volumes[dstDir.Raw()] {
		return ports.ErrCrossVolume
	}
	srcEntries, ok1 := m.rootsByRawDir[srcDir.Raw()]
	dstEntries, ok2 := m.rootsByRawDir[dstDir.Raw()]
	if !ok1 || !ok2 {
		return ports.ErrNotFound
	}
	if err := m.checkEscapeLocked(srcEntries, srcDest, true); err != nil {
		return err
	}
	if err := m.checkEscapeLocked(dstEntries, dstDest, true); err != nil {
		return err
	}
	ent, ok := srcEntries[srcDest.SlashPath()]
	if !ok {
		return ports.ErrNotFound
	}
	dstEntries[dstDest.SlashPath()] = ent
	delete(srcEntries, srcDest.SlashPath())
	return nil
}

type memRootHandle struct {
	fs      *memFS
	dir     pathalg.LocalDir
	expired atomic.Bool
}

func (h *memRootHandle) Flavor() pathalg.LocalPathFlavor {
	if h.expired.Load() {
		return pathalg.LocalPathFlavorInvalid
	}
	return h.fs.flavor
}

func (h *memRootHandle) guard(dest pathalg.LocalRootedDest) error {
	if h.expired.Load() {
		return ports.ErrHandleExpired
	}
	return h.fs.checkDest(dest)
}

func (h *memRootHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	if err := h.guard(dest); err != nil {
		return ports.FileInfo{}, err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, dest, false); err != nil {
		return ports.FileInfo{}, err
	}
	ent, ok := entries[dest.SlashPath()]
	if !ok {
		return ports.FileInfo{}, ports.ErrNotFound
	}
	mode := ent.perm
	if ent.kind == memDir {
		mode |= fs.ModeDir
	}
	if ent.kind == memSymlinkEscape {
		mode |= fs.ModeSymlink
	}
	return ports.FileInfo{
		Name:      dest.Base(),
		Size:      int64(len(ent.data)),
		Mode:      mode,
		IsDir:     ent.kind == memDir,
		IsSymlink: ent.kind == memSymlinkEscape,
	}, nil
}

func (h *memRootHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	if err := h.guard(dest); err != nil {
		return nil, err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, dest, true); err != nil {
		return nil, err
	}
	ent, ok := entries[dest.SlashPath()]
	if !ok {
		return nil, ports.ErrNotFound
	}
	return bytes.Clone(ent.data), nil
}

func (h *memRootHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	data, err := h.ReadFile(dest)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (h *memRootHandle) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	if err := h.guard(dest); err != nil {
		return nil, err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, dest, true); err != nil {
		return nil, err
	}
	if _, exists := entries[dest.SlashPath()]; exists {
		return nil, ports.ErrAlreadyExists
	}
	ent := &memEntry{kind: memFile, perm: perm}
	entries[dest.SlashPath()] = ent
	return &memWriter{fs: h.fs, ent: ent}, nil
}

func (h *memRootHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	if err := h.guard(dest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, dest, true); err != nil {
		return err
	}
	segs := dest.Segments()
	for i := range segs {
		p := strings.Join(segs[:i+1], "/")
		if ent, ok := entries[p]; ok {
			if ent.kind != memDir {
				return ports.ErrAlreadyExists
			}
			continue
		}
		entries[p] = &memEntry{kind: memDir, perm: perm}
	}
	return nil
}

func (h *memRootHandle) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	if err := h.guard(dest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, dest, false); err != nil {
		return err
	}
	entries[dest.SlashPath()] = &memEntry{kind: memFile, data: bytes.Clone(data), perm: perm}
	return nil
}

func (h *memRootHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	if err := h.guard(src); err != nil {
		return err
	}
	if err := h.guard(dst); err != nil {
		return err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, src, false); err != nil {
		return err
	}
	if err := h.fs.checkEscapeLocked(entries, dst, false); err != nil {
		return err
	}
	ent, ok := entries[src.SlashPath()]
	if !ok {
		return ports.ErrNotFound
	}
	entries[dst.SlashPath()] = ent
	delete(entries, src.SlashPath())
	return nil
}

func (h *memRootHandle) Remove(dest pathalg.LocalRootedDest) error {
	if err := h.guard(dest); err != nil {
		return err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, dest, false); err != nil {
		return err
	}
	ent, ok := entries[dest.SlashPath()]
	if !ok {
		return ports.ErrNotFound
	}
	if ent.kind == memDir {
		prefix := dest.SlashPath() + "/"
		for k := range entries {
			if strings.HasPrefix(k, prefix) {
				return errors.New("directory not empty")
			}
		}
	}
	delete(entries, dest.SlashPath())
	return nil
}

func (h *memRootHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	if h.expired.Load() {
		return ports.ErrHandleExpired
	}
	d, ok := dest.Get()
	if !ok {
		return nil
	}
	if err := h.fs.checkDest(d); err != nil {
		return err
	}
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	entries := h.fs.rootsByRawDir[h.dir.Raw()]
	if err := h.fs.checkEscapeLocked(entries, d, true); err != nil {
		return err
	}
	ent, exists := entries[d.SlashPath()]
	if !exists || ent.kind != memDir {
		return ports.ErrNotFound
	}
	return nil
}

type memWriter struct {
	fs  *memFS
	ent *memEntry
}

func (w *memWriter) Write(p []byte) (int, error) {
	w.fs.mu.Lock()
	defer w.fs.mu.Unlock()
	w.ent.data = append(w.ent.data, p...)
	return len(p), nil
}

func (w *memWriter) Sync() error  { return nil }
func (w *memWriter) Close() error { return nil }

type memRAF struct {
	fs       *memFS
	ent      *memEntry
	readOnly bool
	closed   atomic.Bool
}

func (f *memRAF) ReadAt(p []byte, off int64) (int, error) {
	if f.closed.Load() {
		return 0, errors.New("closed")
	}
	if off < 0 {
		return 0, ports.ErrInvalidArgument
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off >= int64(len(f.ent.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.ent.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *memRAF) WriteAt(p []byte, off int64) (int, error) {
	if f.closed.Load() {
		return 0, errors.New("closed")
	}
	if off < 0 {
		return 0, ports.ErrInvalidArgument
	}
	if f.readOnly {
		return 0, ports.ErrReadOnly
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	end := int(off) + len(p)
	if end > len(f.ent.data) {
		grown := make([]byte, end)
		copy(grown, f.ent.data)
		f.ent.data = grown
	}
	return copy(f.ent.data[off:], p), nil
}

func (f *memRAF) Preallocate(size int64) error {
	if f.closed.Load() {
		return errors.New("closed")
	}
	if size < 0 {
		return ports.ErrInvalidArgument
	}
	if f.readOnly {
		return ports.ErrReadOnly
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if int(size) > len(f.ent.data) {
		grown := make([]byte, size)
		copy(grown, f.ent.data)
		f.ent.data = grown
	}
	return nil
}

func (f *memRAF) Sync() error {
	if f.closed.Load() {
		return errors.New("closed")
	}
	if f.readOnly {
		return ports.ErrReadOnly
	}
	return nil
}

func (f *memRAF) Size() (int64, error) {
	if f.closed.Load() {
		return 0, errors.New("closed")
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	return int64(len(f.ent.data)), nil
}

func (f *memRAF) Close() error {
	f.closed.Store(true)
	return nil
}

type memRepo struct {
	mu         sync.Mutex
	tasks      map[task.TaskID]*task.Task
	categories map[task.CategoryName]task.Category
	tags       map[task.TagName]time.Time
	closed     bool
}

func newMemRepo() *memRepo {
	return &memRepo{
		tasks:      make(map[task.TaskID]*task.Task),
		categories: make(map[task.CategoryName]task.Category),
		tags:       make(map[task.TagName]time.Time),
	}
}

func (r *memRepo) CreateTask(_ context.Context, t *task.Task) error {
	if t == nil || t.Validate() != nil {
		return ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tasks[t.ID]; exists {
		return ports.ErrDuplicateTask
	}
	if cat, ok := t.Category.Get(); ok {
		if _, exists := r.categories[cat]; !exists {
			return ports.ErrNotFound
		}
	}
	cp := memPrepareTask(t)
	r.ensureTaskTagsLocked(cp)
	r.tasks[t.ID] = &cp
	return nil
}

func (r *memRepo) GetTask(_ context.Context, id task.TaskID) (*task.Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tk, ok := r.tasks[id]
	if !ok {
		return nil, ports.ErrNotFound
	}
	cp := tk.Clone()
	return &cp, nil
}

func (r *memRepo) FindByInfoHash(_ context.Context, ih task.InfoHash) ([]*task.Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*task.Task
	for _, tk := range r.tasks {
		if h, ok := tk.InfoHash.Get(); ok && h.Equal(ih) {
			cp := tk.Clone()
			out = append(out, &cp)
		}
	}
	slices.SortFunc(out, func(a, b *task.Task) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (r *memRepo) FindByURI(_ context.Context, uri string) ([]*task.Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*task.Task
	for _, tk := range r.tasks {
		if slices.Contains(tk.URIs, uri) {
			cp := tk.Clone()
			out = append(out, &cp)
		}
	}
	slices.SortFunc(out, func(a, b *task.Task) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (r *memRepo) ListTasks(_ context.Context, q ports.TaskQuery) ([]*task.Task, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*task.Task
	for _, tk := range r.tasks {
		if memMatchesQuery(tk, q) {
			cp := tk.Clone()
			out = append(out, &cp)
		}
	}
	slices.SortFunc(out, func(a, b *task.Task) int {
		switch q.Order {
		case ports.TaskOrderQueueAsc:
			if c := cmp.Compare(a.QueueOrder, b.QueueOrder); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		case ports.TaskOrderCompletedDesc:
			ta := a.CompletedAt.OrElse(a.UpdatedAt)
			tb := b.CompletedAt.OrElse(b.UpdatedAt)
			if c := cmp.Compare(tb.UnixMilli(), ta.UnixMilli()); c != 0 {
				return c
			}
			return cmp.Compare(b.ID, a.ID)
		default:
			return 0
		}
	})
	if q.Offset >= len(out) {
		return nil, nil
	}
	out = out[q.Offset:]
	if q.Limit > 0 && q.Limit < len(out) {
		out = out[:q.Limit]
	}
	return out, nil
}

func (r *memRepo) CountByState(_ context.Context) (map[task.TaskStateKind]int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := make(map[task.TaskStateKind]int)
	for _, tk := range r.tasks {
		counts[tk.State]++
	}
	return counts, nil
}

func (r *memRepo) UpdateTask(_ context.Context, t *task.Task) error {
	if t == nil || t.Validate() != nil {
		return ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tasks[t.ID]; !ok {
		return ports.ErrNotFound
	}
	if cat, ok := t.Category.Get(); ok {
		if _, exists := r.categories[cat]; !exists {
			return ports.ErrNotFound
		}
	}
	cp := memPrepareTask(t)
	r.ensureTaskTagsLocked(cp)
	r.tasks[t.ID] = &cp
	return nil
}

func (r *memRepo) UpdateFinalizingPhase(_ context.Context, id task.TaskID, phase task.FinalizingPhase, updatedAt time.Time) error {
	if !phase.IsValid() {
		return ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	tk, ok := r.tasks[id]
	if !ok {
		return ports.ErrNotFound
	}
	tk.FinalizingPhase = phase
	tk.UpdatedAt = updatedAt
	return nil
}

func (r *memRepo) UpdateQueueOrder(_ context.Context, updates []ports.QueueOrderUpdate, updatedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range updates {
		if _, ok := r.tasks[u.ID]; !ok {
			return ports.ErrNotFound
		}
	}
	for _, u := range updates {
		r.tasks[u.ID].QueueOrder = u.QueueOrder
		r.tasks[u.ID].UpdatedAt = updatedAt
	}
	return nil
}

func (r *memRepo) BatchUpdateProgress(_ context.Context, updates []ports.ProgressUpdate) error {
	for _, u := range updates {
		if !u.ID.IsValid() || u.Progress.Validate() != nil {
			return ports.ErrInvalidArgument
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, u := range updates {
		if tk, ok := r.tasks[u.ID]; ok {
			tk.Progress = u.Progress.Clone()
			tk.UpdatedAt = u.UpdatedAt
		}
	}
	return nil
}

func (r *memRepo) DeleteTask(_ context.Context, id task.TaskID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tasks[id]; !ok {
		return ports.ErrNotFound
	}
	delete(r.tasks, id)
	return nil
}

func (r *memRepo) PurgeStopped(_ context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for id, tk := range r.tasks {
		if tk.State.IsTerminal() {
			delete(r.tasks, id)
			n++
		}
	}
	return n, nil
}

func (r *memRepo) MaxTaskID(_ context.Context) (task.TaskID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var maxID task.TaskID
	for id := range r.tasks {
		if id > maxID {
			maxID = id
		}
	}
	return maxID, nil
}

func (r *memRepo) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

func (r *memRepo) CreateCategory(_ context.Context, cat *task.Category) error {
	if cat == nil || cat.Validate() != nil {
		return ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.categories[cat.Name]; exists {
		return ports.ErrCategoryExists
	}
	r.categories[cat.Name] = cat.Clone()
	return nil
}

func (r *memRepo) GetCategory(_ context.Context, name task.CategoryName) (*task.Category, error) {
	if !name.IsValid() {
		return nil, ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.categories[name]
	if !ok {
		return nil, ports.ErrNotFound
	}
	cp := c.Clone()
	return &cp, nil
}

func (r *memRepo) ListCategories(_ context.Context) ([]*task.Category, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*task.Category, 0, len(r.categories))
	for _, c := range r.categories {
		cp := c.Clone()
		out = append(out, &cp)
	}
	slices.SortFunc(out, func(a, b *task.Category) int { return cmp.Compare(a.Name.String(), b.Name.String()) })
	return out, nil
}

func (r *memRepo) UpdateCategory(_ context.Context, cat *task.Category) error {
	if cat == nil || cat.Validate() != nil {
		return ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prev, ok := r.categories[cat.Name]
	if !ok {
		return ports.ErrNotFound
	}
	cp := cat.Clone()
	cp.CreatedAt = prev.CreatedAt
	r.categories[cat.Name] = cp
	return nil
}

func (r *memRepo) DeleteCategory(_ context.Context, name task.CategoryName) (int64, error) {
	if !name.IsValid() {
		return 0, ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.categories[name]; !ok {
		return 0, ports.ErrNotFound
	}
	delete(r.categories, name)
	var affected int64
	for _, tk := range r.tasks {
		if c, ok := tk.Category.Get(); ok && c.Equal(name) {
			tk.Category = algebraic.None[task.CategoryName]()
			affected++
		}
	}
	return affected, nil
}

func (r *memRepo) CountTasksByCategory(_ context.Context) (map[task.CategoryName]int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := make(map[task.CategoryName]int)
	for _, tk := range r.tasks {
		if c, ok := tk.Category.Get(); ok {
			counts[c]++
		}
	}
	return counts, nil
}

func (r *memRepo) EnsureTags(_ context.Context, names []task.TagName, createdAt time.Time) error {
	for _, n := range names {
		if !n.IsValid() {
			return ports.ErrInvalidArgument
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range names {
		if _, exists := r.tags[n]; !exists {
			r.tags[n] = createdAt
		}
	}
	return nil
}

func (r *memRepo) ListTags(_ context.Context) ([]task.TagSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := make(map[task.TagName]int, len(r.tags))
	for _, tk := range r.tasks {
		for _, tg := range tk.Tags {
			counts[tg]++
		}
	}
	out := make([]task.TagSummary, 0, len(r.tags))
	for name, createdAt := range r.tags {
		out = append(out, task.TagSummary{Name: name, TaskCount: counts[name], CreatedAt: createdAt})
	}
	slices.SortFunc(out, func(a, b task.TagSummary) int { return cmp.Compare(a.Name.String(), b.Name.String()) })
	return out, nil
}

func (r *memRepo) DeleteTag(_ context.Context, name task.TagName) (int64, error) {
	if !name.IsValid() {
		return 0, ports.ErrInvalidArgument
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tags[name]; !ok {
		return 0, ports.ErrNotFound
	}
	delete(r.tags, name)
	var affected int64
	for _, tk := range r.tasks {
		if idx := slices.Index(tk.Tags, name); idx >= 0 {
			tk.Tags = slices.Delete(slices.Clone(tk.Tags), idx, idx+1)
			if len(tk.Tags) == 0 {
				tk.Tags = nil
			}
			affected++
		}
	}
	return affected, nil
}

func memPrepareTask(t *task.Task) task.Task {
	cp := t.Clone()
	cp.Metrics = task.TaskLiveMetrics{}
	if len(cp.Tags) == 0 {
		cp.Tags = nil
	} else {
		slices.SortFunc(cp.Tags, func(a, b task.TagName) int { return cmp.Compare(a.String(), b.String()) })
	}
	return cp
}

func (r *memRepo) ensureTaskTagsLocked(t task.Task) {
	tagTime := t.UpdatedAt
	if tagTime.IsZero() {
		tagTime = t.CreatedAt
	}
	for _, tg := range t.Tags {
		if _, exists := r.tags[tg]; !exists {
			r.tags[tg] = tagTime
		}
	}
}

func memMatchesQuery(tk *task.Task, q ports.TaskQuery) bool {
	if len(q.States) > 0 && !slices.Contains(q.States, tk.State) {
		return false
	}
	if cat, ok := q.Category.Get(); ok {
		tc, has := tk.Category.Get()
		if !has || !tc.Equal(cat) {
			return false
		}
	}
	if q.Uncategorized && tk.Category.IsSome() {
		return false
	}
	for _, want := range q.Tags {
		if !slices.Contains(tk.Tags, want) {
			return false
		}
	}
	if q.Untagged && len(tk.Tags) > 0 {
		return false
	}
	return true
}

func fingerprintRoot(t *testing.T, m *memFS, dir pathalg.LocalDir) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	entries := m.rootsByRawDir[dir.Raw()]
	keys := slices.Sorted(maps.Keys(entries))
	h := sha256.New()
	for _, k := range keys {
		ent := entries[k]
		_, _ = fmt.Fprintf(h, "%s:%d:", k, ent.kind)
		_, _ = h.Write(ent.data)
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func buildMemFSFactory(flavor pathalg.LocalPathFlavor) tck.ScopedRootFSFactory {
	return tck.ScopedRootFSFactory{
		New: func(*testing.T) tck.ScopedRootFSFixture {
			m := newMemFS(flavor)
			rawA, rawB := "/tck/rootA", "/tck/rootB"
			if flavor == pathalg.LocalPathFlavorWindows {
				rawA, rawB = `C:\tck\rootA`, `C:\tck\rootB`
			}
			rootA, _ := pathalg.ParseLocalDirFor(rawA, flavor)
			rootB, _ := pathalg.ParseLocalDirFor(rawB, flavor)
			return tck.ScopedRootFSFixture{FS: m, RootA: rootA, RootB: rootB}
		},
		NewExpiredHandle: func(_ *testing.T, sfs ports.ScopedRootFS, dir pathalg.LocalDir) ports.RootHandle {
			return sfs.(*memFS).newExpiredHandle(dir)
		},
		CreateEscapeSymlink: func(_ *testing.T, fx tck.ScopedRootFSFixture, root pathalg.LocalDir) (tck.EscapeSymlinkFixture, bool, error) {
			return plantMemEscapeSymlink(fx, root, flavor)
		},
		CrossVolumeRoot: func(_ *testing.T, fx tck.ScopedRootFSFixture) (pathalg.LocalDir, bool, error) {
			return makeMemCrossVolumeRoot(fx, flavor)
		},
	}
}

func plantMemEscapeSymlink(fx tck.ScopedRootFSFixture, root pathalg.LocalDir, flavor pathalg.LocalPathFlavor) (tck.EscapeSymlinkFixture, bool, error) {
	m := fx.FS.(*memFS)
	rawOutside := "/tck/outside"
	if flavor == pathalg.LocalPathFlavorWindows {
		rawOutside = `C:\tck\outside`
	}
	outsideDir, err := pathalg.ParseLocalDirFor(rawOutside, flavor)
	if err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}
	if err := m.EnsureRoot(outsideDir, 0o755); err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}
	secret := []byte("outside-secret-payload")
	outDest, err := pathalg.ParseLocalRootedDestFor("secret.txt", flavor)
	if err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}
	if err := m.WithRoot(outsideDir, func(rh ports.RootHandle) error {
		return rh.AtomicReplace(outDest, secret, 0o644)
	}); err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}
	fileLink, err := pathalg.ParseLocalRootedDestFor("escape-file", flavor)
	if err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}
	dirLink, err := pathalg.ParseLocalRootedDestFor("escape-dir", flavor)
	if err != nil {
		return tck.EscapeSymlinkFixture{}, false, err
	}
	m.mu.Lock()
	m.rootsByRawDir[root.Raw()][fileLink.SlashPath()] = &memEntry{kind: memSymlinkEscape, perm: 0o777}
	m.rootsByRawDir[root.Raw()][dirLink.SlashPath()] = &memEntry{kind: memSymlinkEscape, perm: 0o777}
	m.mu.Unlock()
	return tck.EscapeSymlinkFixture{
		FileLink:       fileLink,
		DirLink:        dirLink,
		OutsideName:    "secret.txt",
		OutsideContent: secret,
		OutsideFingerprint: func(t *testing.T) string {
			return fingerprintRoot(t, m, outsideDir)
		},
	}, true, nil
}

func makeMemCrossVolumeRoot(fx tck.ScopedRootFSFixture, flavor pathalg.LocalPathFlavor) (pathalg.LocalDir, bool, error) {
	m := fx.FS.(*memFS)
	raw := "/mnt/xvol-root"
	if flavor == pathalg.LocalPathFlavorWindows {
		raw = `D:\xvol-root`
	}
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		var zero pathalg.LocalDir
		return zero, false, err
	}
	m.mu.Lock()
	m.volumes[d.Raw()] = "vol-secondary"
	m.mu.Unlock()
	return d, true, nil
}

func TestTCK_ScopedRootFSSuite(t *testing.T) {
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		t.Run(flavor.String(), func(t *testing.T) {
			tck.RunScopedRootFSSuite(t, buildMemFSFactory(flavor))
		})
	}
}
