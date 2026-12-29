package sim

import (
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ScopedRootFS        = (*SimScopedFS)(nil)
	_ ports.PermissionTightener = (*SimScopedFS)(nil)
)

const (
	TiB uint64 = 1 << 40

	defaultVolumeID           = "default"
	defaultVolumeBytes uint64 = 1 * TiB
	simPageSize        int64  = 4096
	maxSymlinkHops            = 40
	defaultSimDirPerm         = fs.ModeDir | 0o755
	defaultSimFilePerm        = fs.FileMode(0o644)
	ownerOnlyDirPerm          = fs.ModeDir | 0o700
	ownerOnlyFilePerm         = fs.FileMode(0o600)
)

type FSOp uint8

const (
	FSOpEnsureRoot FSOp = iota + 1
	FSOpStatSpace
	FSOpWithRoot
	FSOpLstat
	FSOpReadFile
	FSOpOpenRead
	FSOpOpenWriteNew
	FSOpMkdirAll
	FSOpAtomicReplace
	FSOpRename
	FSOpRenameAcrossDirs
	FSOpRemove
	FSOpSyncDir
	FSOpOpenRandomAccess
	FSOpOpenRandomAccessReadOnly
	FSOpReadAt
	FSOpWriteAt
	FSOpPreallocate
	FSOpSync
	FSOpTightenPerm
)

func (op FSOp) String() string {
	switch op {
	case FSOpEnsureRoot:
		return "ensure-root"
	case FSOpStatSpace:
		return "stat-space"
	case FSOpWithRoot:
		return "with-root"
	case FSOpLstat:
		return "lstat"
	case FSOpReadFile:
		return "read-file"
	case FSOpOpenRead:
		return "open-read"
	case FSOpOpenWriteNew:
		return "open-write-new"
	case FSOpMkdirAll:
		return "mkdir-all"
	case FSOpAtomicReplace:
		return "atomic-replace"
	case FSOpRename:
		return "rename"
	case FSOpRenameAcrossDirs:
		return "rename-across-dirs"
	case FSOpRemove:
		return "remove"
	case FSOpSyncDir:
		return "sync-dir"
	case FSOpOpenRandomAccess:
		return "open-random-access"
	case FSOpOpenRandomAccessReadOnly:
		return "open-random-access-read-only"
	case FSOpReadAt:
		return "read-at"
	case FSOpWriteAt:
		return "write-at"
	case FSOpPreallocate:
		return "preallocate"
	case FSOpSync:
		return "sync"
	case FSOpTightenPerm:
		return "tighten-perm"
	default:
		return "unknown"
	}
}

type FSFaultHook func(op FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error

type inodeKind uint8

const (
	inodeFile inodeKind = iota + 1
	inodeDir
	inodeSymlink
)

type simVolume struct {
	id           string
	total        uint64
	available    uint64
	baselineUsed uint64
	constrained  bool
}

type simInode struct {
	id             uint64
	kind           inodeKind
	mode           fs.FileMode
	durableMode    fs.FileMode
	modTime        time.Time
	durableModTime time.Time
	volID          string
	chargedBytes   int64

	entries        map[string]*simInode
	durableEntries map[string]*simInode

	data            []byte
	durableData     []byte
	prealloc        int64
	durablePrealloc int64
	dirtyPages      map[int64]bool
	createdParent   *simInode
	createdName     string

	symlinkTarget string
	symlinkEscape bool
}

type closableHandle interface {
	forceClose()
}

type SimScopedFS struct {
	flavor pathalg.LocalPathFlavor

	mu                  sync.Mutex
	clock               ports.Clock
	tickSeq             int64
	nextInodeID         uint64
	roots               map[string]*simInode
	volumes             map[string]*simVolume
	dirVolumes          map[string]string
	faultHook           FSFaultHook
	autoSyncDirOnRename bool
	openHandles         map[closableHandle]struct{}
}

func NewSimScopedFS(flavor pathalg.LocalPathFlavor) *SimScopedFS {
	if !flavor.IsValid() {
		flavor = pathalg.LocalPathFlavorPOSIX
	}
	return &SimScopedFS{
		flavor:              flavor,
		roots:               make(map[string]*simInode),
		volumes:             map[string]*simVolume{defaultVolumeID: newDefaultVolume(defaultVolumeID)},
		dirVolumes:          make(map[string]string),
		autoSyncDirOnRename: true,
		openHandles:         make(map[closableHandle]struct{}),
	}
}

func NewSimScopedFSWithClock(flavor pathalg.LocalPathFlavor, clk ports.Clock) *SimScopedFS {
	s := NewSimScopedFS(flavor)
	s.clock = clk
	return s
}

func newDefaultVolume(id string) *simVolume {
	return &simVolume{
		id:        id,
		total:     defaultVolumeBytes,
		available: defaultVolumeBytes,
	}
}

func (s *SimScopedFS) LocalPathFlavor() pathalg.LocalPathFlavor {
	if s == nil {
		return pathalg.LocalPathFlavorInvalid
	}
	return s.flavor
}

func (s *SimScopedFS) SetClock(clk ports.Clock) {
	s.mu.Lock()
	s.clock = clk
	s.mu.Unlock()
}

func (s *SimScopedFS) SetFaultHook(fn FSFaultHook) {
	s.mu.Lock()
	s.faultHook = fn
	s.mu.Unlock()
}

func (s *SimScopedFS) SetAutoSyncDirOnRename(enabled bool) {
	s.mu.Lock()
	s.autoSyncDirOnRename = enabled
	s.mu.Unlock()
}

func (s *SimScopedFS) SetVolume(dir pathalg.LocalDir, volID string) {
	if s == nil || !dir.IsValid() || dir.Flavor() != s.flavor || volID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirVolumes[dir.Raw()] = volID
	if _, ok := s.volumes[volID]; !ok {
		s.volumes[volID] = newDefaultVolume(volID)
	}
}

func (s *SimScopedFS) SetAvailableSpace(volID string, availableBytes uint64) {
	if s == nil {
		return
	}
	if volID == "" {
		volID = defaultVolumeID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.volumes[volID]
	if !ok {
		v = newDefaultVolume(volID)
		s.volumes[volID] = v
	}
	used := s.reachableBytesForVolumeLocked(volID)
	if v.total < used || v.total-used < availableBytes {
		v.total = used + availableBytes
	}
	v.baselineUsed = v.total - used - availableBytes
	v.available = availableBytes
	v.constrained = true
}

func (s *SimScopedFS) SetVolumeCapacity(volID string, totalBytes, availableBytes uint64) {
	if s == nil {
		return
	}
	if volID == "" {
		volID = defaultVolumeID
	}
	if availableBytes > totalBytes {
		totalBytes = availableBytes
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	used := s.reachableBytesForVolumeLocked(volID)
	if totalBytes < used || totalBytes-used < availableBytes {
		totalBytes = used + availableBytes
	}
	s.volumes[volID] = &simVolume{
		id:           volID,
		total:        totalBytes,
		available:    availableBytes,
		baselineUsed: totalBytes - used - availableBytes,
		constrained:  true,
	}
}

func (s *SimScopedFS) InjectSymlink(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, target string) error {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rootNode, err := s.ensureDirChainLocked(dir, defaultSimDirPerm, true)
	if err != nil {
		return err
	}
	parent := rootNode
	dirSegs := dest.DirSegments()
	volID := s.volumeIDForDirLocked(dir)
	for _, seg := range dirSegs {
		child, exists := parent.entries[seg]
		if !exists {
			child = s.newDirInodeLocked(defaultSimDirPerm, volID)
			parent.entries[seg] = child
			parent.durableEntries[seg] = child
		} else if child.kind != inodeDir {
			return fmt.Errorf("%w: parent component %q is not a directory", ports.ErrInvalidArgument, seg)
		}
		parent = child
	}
	escapes := symlinkEscapesRoot(dirSegs, target, s.flavor)
	link := s.newSymlinkInodeLocked(target, escapes, volID)
	base := dest.Base()
	parent.entries[base] = link
	parent.durableEntries[base] = link
	return nil
}

func (s *SimScopedFS) EnsureRoot(dir pathalg.LocalDir, perm fs.FileMode) error {
	if err := s.validateDir(dir); err != nil {
		return err
	}
	if err := s.runDirFaultHook(FSOpEnsureRoot, dir); err != nil {
		return err
	}
	mode := normalizeDirPerm(perm)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.ensureDirChainLocked(dir, mode, true)
	return err
}

func (s *SimScopedFS) StatSpace(dir pathalg.LocalDir) (ports.DiskSpaceInfo, error) {
	if err := s.validateDir(dir); err != nil {
		return ports.DiskSpaceInfo{}, err
	}
	if err := s.runDirFaultHook(FSOpStatSpace, dir); err != nil {
		return ports.DiskSpaceInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.lookupDirLocked(dir); err != nil {
		return ports.DiskSpaceInfo{}, err
	}
	v := s.volumeForDirLocked(dir)
	return ports.DiskSpaceInfo{
		TotalBytes:     v.total,
		AvailableBytes: v.available,
		FreeBytes:      v.available,
	}, nil
}

//kakera:syncclosure
//kakera:borrowed
func (s *SimScopedFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	if err := s.validateDir(dir); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("%w: nil callback", ports.ErrInvalidArgument)
	}
	if err := s.runDirFaultHook(FSOpWithRoot, dir); err != nil {
		return err
	}
	s.mu.Lock()
	rootNode, err := s.lookupDirLocked(dir)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	handle := &simRootHandle{
		fs:       s,
		rootDir:  dir,
		rootNode: rootNode,
	}
	defer handle.expired.Store(true)
	return fn(handle)
}

func (s *SimScopedFS) ExpiredRootHandle(dir pathalg.LocalDir) ports.RootHandle {
	handle := &simRootHandle{
		fs:      s,
		rootDir: dir,
	}
	handle.expired.Store(true)
	return handle
}

func (s *SimScopedFS) OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.RandomAccessFile, error) {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return nil, err
	}
	if err := s.runFaultHook(FSOpOpenRandomAccess, dir, dest); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rootNode, err := s.lookupDirLocked(dir)
	if err != nil {
		return nil, err
	}
	volID := s.volumeIDForDirLocked(dir)
	parent, base, err := s.ensureParentDirsLocked(rootNode, dest, volID)
	if err != nil {
		return nil, err
	}
	inode, err := s.openOrCreateFileLocked(parent, base, normalizeFilePerm(perm), volID)
	if err != nil {
		return nil, err
	}
	raf := &simRandomAccessFile{
		fs:    s,
		dir:   dir,
		dest:  dest,
		inode: inode,
	}
	s.openHandles[raf] = struct{}{}
	return raf, nil
}

func (s *SimScopedFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return nil, err
	}
	if err := s.runFaultHook(FSOpOpenRandomAccessReadOnly, dir, dest); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rootNode, err := s.lookupDirLocked(dir)
	if err != nil {
		return nil, err
	}
	node, err := s.resolveNodeLocked(rootNode, dest, false)
	if err != nil {
		return nil, err
	}
	if node.kind == inodeSymlink {
		return nil, fmt.Errorf("%w: %s is a symlink", ports.ErrPathEscape, dest.SlashPath())
	}
	if node.kind != inodeFile {
		return nil, fmt.Errorf("%w: %s is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	raf := &simRandomAccessFile{
		fs:       s,
		dir:      dir,
		dest:     dest,
		inode:    node,
		readOnly: true,
	}
	s.openHandles[raf] = struct{}{}
	return raf, nil
}

func (s *SimScopedFS) RenameAcrossDirs(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error {
	if err := s.validateDirAndDest(srcDir, srcDest); err != nil {
		return err
	}
	if err := s.validateDirAndDest(dstDir, dstDest); err != nil {
		return err
	}
	if err := s.runFaultHook(FSOpRenameAcrossDirs, dstDir, dstDest); err != nil {
		return err
	}
	s.mu.Lock()
	srcVol := s.volumeIDForDirLocked(srcDir)
	dstVol := s.volumeIDForDirLocked(dstDir)
	if srcVol != dstVol {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s (%s) -> %s (%s)", ports.ErrCrossVolume, srcDir.Raw(), srcVol, dstDir.Raw(), dstVol)
	}
	srcRoot, err := s.lookupDirLocked(srcDir)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	dstRoot, err := s.lookupDirLocked(dstDir)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	srcParent, dstParent, err := s.renameVolatileLocked(srcRoot, srcDest, dstRoot, dstDest, true)
	autoSync := s.autoSyncDirOnRename
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := s.runFaultHook(FSOpSyncDir, dstDir, dstDest); err != nil {
		return err
	}
	if autoSync {
		s.mu.Lock()
		syncDirNodeLocked(srcParent)
		syncDirNodeLocked(dstParent)
		s.mu.Unlock()
	}
	return nil
}

func (s *SimScopedFS) TightenDirOwnerOnly(dir pathalg.LocalDir) error {
	if err := s.validateDir(dir); err != nil {
		return err
	}
	if err := s.runDirFaultHook(FSOpTightenPerm, dir); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	node, err := s.lookupDirNoFollowLocked(dir)
	if err != nil {
		return err
	}
	node.mode = ownerOnlyDirPerm
	node.durableMode = ownerOnlyDirPerm
	return nil
}

func (s *SimScopedFS) TightenFileOwnerOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return err
	}
	if err := s.runFaultHook(FSOpTightenPerm, dir, dest); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rootNode, err := s.lookupDirNoFollowLocked(dir)
	if err != nil {
		return err
	}
	node, err := s.resolveNodeLocked(rootNode, dest, false)
	if err != nil {
		return err
	}
	if node.kind == inodeSymlink {
		return fmt.Errorf("%w: %s is a symlink", ports.ErrPathEscape, dest.SlashPath())
	}
	if node.kind == inodeDir {
		return fmt.Errorf("%w: %s is a directory", ports.ErrInvalidArgument, dest.SlashPath())
	}
	node.mode = ownerOnlyFilePerm
	node.durableMode = ownerOnlyFilePerm
	return nil
}
