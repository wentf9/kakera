package sim

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

func (s *SimScopedFS) OpenHandleCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.openHandles)
}

func (s *SimScopedFS) ReadFileDurable(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) ([]byte, error) {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rootNode, err := s.lookupDirDurableLocked(dir)
	if err != nil {
		return nil, err
	}
	node, err := s.resolveNodeDurableLocked(rootNode, dest)
	if err != nil {
		return nil, err
	}
	if node.kind != inodeFile {
		return nil, fmt.Errorf("%w: %s is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	return bytes.Clone(node.durableData), nil
}

func (s *SimScopedFS) ReadFileVolatile(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) ([]byte, error) {
	if err := s.validateDirAndDest(dir, dest); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rootNode, err := s.lookupDirLocked(dir)
	if err != nil {
		return nil, err
	}
	node, err := s.resolveNodeLocked(rootNode, dest, true)
	if err != nil {
		return nil, err
	}
	if node.kind != inodeFile {
		return nil, fmt.Errorf("%w: %s is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	return bytes.Clone(node.data), nil
}

func (s *SimScopedFS) FileExists(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) bool {
	if s == nil || !dir.IsValid() || !dest.IsValid() || dir.Flavor() != s.flavor || dest.Flavor() != s.flavor {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	node := s.findNodeNoErrLocked(dir, dest, false)
	return node != nil && node.kind == inodeFile
}

func (s *SimScopedFS) FileExistsDurable(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) bool {
	if s == nil || !dir.IsValid() || !dest.IsValid() || dir.Flavor() != s.flavor || dest.Flavor() != s.flavor {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	node := s.findNodeNoErrLocked(dir, dest, true)
	return node != nil && node.kind == inodeFile
}

func (s *SimScopedFS) SHA256File(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) ([32]byte, error) {
	data, err := s.ReadFileVolatile(dir, dest)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(data), nil
}

func (s *SimScopedFS) SHA256FileDurable(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) ([32]byte, error) {
	data, err := s.ReadFileDurable(dir, dest)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(data), nil
}

func (s *SimScopedFS) validateDir(dir pathalg.LocalDir) error {
	if s == nil || !dir.IsValid() {
		return fmt.Errorf("%w: invalid directory", ports.ErrInvalidArgument)
	}
	if dir.Flavor() != s.flavor {
		return fmt.Errorf("%w: dir flavor %s != fs flavor %s", ports.ErrFlavorMismatch, dir.Flavor(), s.flavor)
	}
	return nil
}

func (s *SimScopedFS) validateDest(dest pathalg.LocalRootedDest) error {
	if s == nil || !dest.IsValid() {
		return fmt.Errorf("%w: invalid destination", ports.ErrInvalidArgument)
	}
	if dest.Flavor() != s.flavor {
		return fmt.Errorf("%w: dest flavor %s != fs flavor %s", ports.ErrFlavorMismatch, dest.Flavor(), s.flavor)
	}
	return nil
}

func (s *SimScopedFS) validateDirAndDest(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	if err := s.validateDir(dir); err != nil {
		return err
	}
	return s.validateDest(dest)
}

func (s *SimScopedFS) runDirFaultHook(op FSOp, dir pathalg.LocalDir) error {
	var noDest pathalg.LocalRootedDest
	return s.runFaultHook(op, dir, noDest)
}

func (s *SimScopedFS) runFaultHook(op FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	s.mu.Lock()
	hook := s.faultHook
	s.mu.Unlock()
	if hook == nil {
		return nil
	}
	return hook(op, dir, dest)
}

func (s *SimScopedFS) nextModTimeLocked() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	s.tickSeq++
	return defaultSimBaseTime().Add(time.Duration(s.tickSeq) * time.Millisecond)
}

func (s *SimScopedFS) newDirInodeLocked(mode fs.FileMode, volID string) *simInode {
	s.nextInodeID++
	now := s.nextModTimeLocked()
	m := normalizeDirPerm(mode)
	return &simInode{
		id:             s.nextInodeID,
		kind:           inodeDir,
		mode:           m,
		durableMode:    m,
		modTime:        now,
		durableModTime: now,
		volID:          volID,
		entries:        make(map[string]*simInode),
		durableEntries: make(map[string]*simInode),
	}
}

func (s *SimScopedFS) newFileInodeLocked(mode fs.FileMode, volID string) *simInode {
	s.nextInodeID++
	now := s.nextModTimeLocked()
	m := normalizeFilePerm(mode)
	return &simInode{
		id:             s.nextInodeID,
		kind:           inodeFile,
		mode:           m,
		durableMode:    m,
		modTime:        now,
		durableModTime: now,
		volID:          volID,
		dirtyPages:     make(map[int64]bool),
	}
}

func (s *SimScopedFS) newSymlinkInodeLocked(target string, escapes bool, volID string) *simInode {
	s.nextInodeID++
	now := s.nextModTimeLocked()
	return &simInode{
		id:             s.nextInodeID,
		kind:           inodeSymlink,
		mode:           fs.ModeSymlink | 0o777,
		durableMode:    fs.ModeSymlink | 0o777,
		modTime:        now,
		durableModTime: now,
		volID:          volID,
		symlinkTarget:  target,
		symlinkEscape:  escapes,
	}
}

func (s *SimScopedFS) volumeIDForDirLocked(dir pathalg.LocalDir) string {
	raw := dir.Raw()
	bestID := defaultVolumeID
	bestLen := -1
	for prefix, volID := range s.dirVolumes {
		if pathHasDirPrefix(raw, prefix, s.flavor) && len(prefix) > bestLen {
			bestLen = len(prefix)
			bestID = volID
		}
	}
	return bestID
}

func (s *SimScopedFS) volumeByIDLocked(volID string) *simVolume {
	if volID == "" {
		volID = defaultVolumeID
	}
	v, ok := s.volumes[volID]
	if !ok {
		v = newDefaultVolume(volID)
		s.volumes[volID] = v
	}
	return v
}

func (s *SimScopedFS) volumeForDirLocked(dir pathalg.LocalDir) *simVolume {
	return s.volumeByIDLocked(s.volumeIDForDirLocked(dir))
}

func (s *SimScopedFS) chargeSpaceLocked(inode *simInode, newNeed int64) error {
	if newNeed <= inode.chargedBytes {
		return nil
	}
	delta := uint64(newNeed - inode.chargedBytes)
	v := s.volumeByIDLocked(inode.volID)
	if delta > v.available {
		return fmt.Errorf("%w: need %d bytes, available %d on volume %s", ports.ErrInsufficientSpace, delta, v.available, v.id)
	}
	v.available -= delta
	inode.chargedBytes = newNeed
	return nil
}

func (s *SimScopedFS) writeInodeAtLocked(inode *simInode, p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	end := off + int64(len(p))
	need := max(max(int64(len(inode.data)), inode.prealloc), end)
	if err := s.chargeSpaceLocked(inode, need); err != nil {
		return 0, err
	}
	if int64(len(inode.data)) < end {
		grown := make([]byte, end)
		copy(grown, inode.data)
		inode.data = grown
	}
	copy(inode.data[off:end], p)
	firstPage := off / simPageSize
	lastPage := (end - 1) / simPageSize
	for pg := firstPage; pg <= lastPage; pg++ {
		inode.dirtyPages[pg] = true
	}
	inode.modTime = s.nextModTimeLocked()
	return len(p), nil
}

func syncFileInodeLocked(inode *simInode) {
	inode.durableData = bytes.Clone(inode.data)
	inode.durablePrealloc = inode.prealloc
	inode.durableMode = inode.mode
	inode.durableModTime = inode.modTime
	clear(inode.dirtyPages)
	if inode.createdParent != nil {
		if inode.createdParent.entries[inode.createdName] == inode {
			inode.createdParent.durableEntries[inode.createdName] = inode
		}
		inode.createdParent = nil
		inode.createdName = ""
	}
}

func (s *SimScopedFS) ensureDirChainLocked(dir pathalg.LocalDir, mode fs.FileMode, durable bool) (*simInode, error) {
	rootKey, segs := dirKeyAndSegments(dir)
	volID := s.volumeIDForDirLocked(dir)
	root, ok := s.roots[rootKey]
	if !ok {
		root = s.newDirInodeLocked(defaultSimDirPerm, volID)
		s.roots[rootKey] = root
	}
	cur := root
	for _, seg := range segs {
		child, exists := cur.entries[seg]
		if !exists {
			child = s.newDirInodeLocked(mode, volID)
			cur.entries[seg] = child
			if durable {
				cur.durableEntries[seg] = child
			}
			cur = child
			continue
		}
		if child.kind != inodeDir {
			return nil, fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, seg)
		}
		cur = child
	}
	return cur, nil
}

func (s *SimScopedFS) lookupDirLocked(dir pathalg.LocalDir) (*simInode, error) {
	rootKey, segs := dirKeyAndSegments(dir)
	cur, ok := s.roots[rootKey]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dir.Raw())
	}
	for _, seg := range segs {
		child, exists := cur.entries[seg]
		if !exists {
			return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dir.Raw())
		}
		if child.kind != inodeDir {
			return nil, fmt.Errorf("%w: %s is not a directory", ports.ErrInvalidArgument, dir.Raw())
		}
		cur = child
	}
	return cur, nil
}

func (s *SimScopedFS) lookupDirNoFollowLocked(dir pathalg.LocalDir) (*simInode, error) {
	rootKey, segs := dirKeyAndSegments(dir)
	cur, ok := s.roots[rootKey]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dir.Raw())
	}
	for _, seg := range segs {
		child, exists := cur.entries[seg]
		if !exists {
			return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dir.Raw())
		}
		if child.kind == inodeSymlink {
			return nil, fmt.Errorf("%w: %s is a symlink", ports.ErrPathEscape, dir.Raw())
		}
		if child.kind != inodeDir {
			return nil, fmt.Errorf("%w: %s is not a directory", ports.ErrInvalidArgument, dir.Raw())
		}
		cur = child
	}
	return cur, nil
}

func (s *SimScopedFS) lookupDirDurableLocked(dir pathalg.LocalDir) (*simInode, error) {
	rootKey, segs := dirKeyAndSegments(dir)
	cur, ok := s.roots[rootKey]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dir.Raw())
	}
	for _, seg := range segs {
		child, exists := cur.durableEntries[seg]
		if !exists {
			return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dir.Raw())
		}
		if child.kind != inodeDir {
			return nil, fmt.Errorf("%w: %s is not a directory", ports.ErrInvalidArgument, dir.Raw())
		}
		cur = child
	}
	return cur, nil
}

func (s *SimScopedFS) ensureParentDirsLocked(rootNode *simInode, dest pathalg.LocalRootedDest, volID string) (*simInode, string, error) {
	cur := rootNode
	for _, seg := range dest.DirSegments() {
		next, ok := cur.entries[seg]
		if !ok {
			next = s.newDirInodeLocked(defaultSimDirPerm, volID)
			cur.entries[seg] = next
			cur.durableEntries[seg] = next
			cur = next
			continue
		}
		if next.kind == inodeSymlink {
			if next.symlinkEscape {
				return nil, "", fmt.Errorf("%w: symlink %q escapes root", ports.ErrPathEscape, seg)
			}
			resolved, err := s.followSymlinkLocked(rootNode, cur, next, 0)
			if err != nil {
				return nil, "", err
			}
			next = resolved
		}
		if next.kind != inodeDir {
			return nil, "", fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, seg)
		}
		cur = next
	}
	return cur, dest.Base(), nil
}

func (s *SimScopedFS) resolveParentLocked(rootNode *simInode, dest pathalg.LocalRootedDest) (*simInode, string, error) {
	dirSegs := dest.DirSegments()
	cur := rootNode
	for _, seg := range dirSegs {
		next, ok := cur.entries[seg]
		if !ok {
			return nil, "", fmt.Errorf("%w: missing parent %q", ports.ErrNotFound, seg)
		}
		if next.kind == inodeSymlink {
			if next.symlinkEscape {
				return nil, "", fmt.Errorf("%w: symlink %q escapes root", ports.ErrPathEscape, seg)
			}
			resolved, err := s.followSymlinkLocked(rootNode, cur, next, 0)
			if err != nil {
				return nil, "", err
			}
			next = resolved
		}
		if next.kind != inodeDir {
			return nil, "", fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, seg)
		}
		cur = next
	}
	return cur, dest.Base(), nil
}

func (s *SimScopedFS) resolveNodeLocked(rootNode *simInode, dest pathalg.LocalRootedDest, followLast bool) (*simInode, error) {
	parent, base, err := s.resolveParentLocked(rootNode, dest)
	if err != nil {
		return nil, err
	}
	node, ok := parent.entries[base]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dest.SlashPath())
	}
	if node.kind == inodeSymlink && followLast {
		if node.symlinkEscape {
			return nil, fmt.Errorf("%w: %s", ports.ErrPathEscape, dest.SlashPath())
		}
		return s.followSymlinkLocked(rootNode, parent, node, 0)
	}
	return node, nil
}

func (s *SimScopedFS) resolveNodeDurableLocked(rootNode *simInode, dest pathalg.LocalRootedDest) (*simInode, error) {
	cur := rootNode
	for _, seg := range dest.DirSegments() {
		next, ok := cur.durableEntries[seg]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dest.SlashPath())
		}
		if next.kind == inodeSymlink && next.symlinkEscape {
			return nil, fmt.Errorf("%w: %s", ports.ErrPathEscape, dest.SlashPath())
		}
		if next.kind != inodeDir {
			return nil, fmt.Errorf("%w: %s", ports.ErrInvalidArgument, dest.SlashPath())
		}
		cur = next
	}
	node, ok := cur.durableEntries[dest.Base()]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, dest.SlashPath())
	}
	if node.kind == inodeSymlink && node.symlinkEscape {
		return nil, fmt.Errorf("%w: %s", ports.ErrPathEscape, dest.SlashPath())
	}
	return node, nil
}

func (s *SimScopedFS) followSymlinkLocked(rootNode, parent, link *simInode, depth int) (*simInode, error) {
	if depth >= maxSymlinkHops {
		return nil, fmt.Errorf("%w: too many symlink hops", ports.ErrPathEscape)
	}
	if link.symlinkEscape {
		return nil, fmt.Errorf("%w: symlink escapes root", ports.ErrPathEscape)
	}
	var parts []string
	if s.flavor == pathalg.LocalPathFlavorWindows {
		parts = strings.FieldsFunc(link.symlinkTarget, func(r rune) bool { return r == '/' || r == '\\' })
	} else {
		parts = strings.Split(link.symlinkTarget, "/")
	}
	cur := parent
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return nil, fmt.Errorf("%w: relative symlink traversal", ports.ErrPathEscape)
		}
		next, ok := cur.entries[p]
		if !ok {
			return nil, fmt.Errorf("%w: dangling symlink target %q", ports.ErrNotFound, link.symlinkTarget)
		}
		if next.kind == inodeSymlink {
			resolved, err := s.followSymlinkLocked(rootNode, cur, next, depth+1)
			if err != nil {
				return nil, err
			}
			next = resolved
		}
		cur = next
	}
	return cur, nil
}

func (s *SimScopedFS) openOrCreateFileLocked(parent *simInode, base string, perm fs.FileMode, volID string) (*simInode, error) {
	if existing, ok := parent.entries[base]; ok {
		if existing.kind == inodeSymlink {
			if existing.symlinkEscape {
				return nil, fmt.Errorf("%w: %s", ports.ErrPathEscape, base)
			}
			resolved, err := s.followSymlinkLocked(parent, parent, existing, 0)
			if err != nil {
				return nil, err
			}
			existing = resolved
		}
		if existing.kind != inodeFile {
			return nil, fmt.Errorf("%w: %s is not a regular file", ports.ErrInvalidArgument, base)
		}
		return existing, nil
	}
	node := s.newFileInodeLocked(perm, volID)
	node.createdParent = parent
	node.createdName = base
	parent.entries[base] = node
	return node, nil
}

func (s *SimScopedFS) renameVolatileLocked(
	srcRoot *simInode,
	srcDest pathalg.LocalRootedDest,
	dstRoot *simInode,
	dstDest pathalg.LocalRootedDest,
	rejectSrcEscape bool,
) (*simInode, *simInode, error) {
	srcParent, srcBase, err := s.resolveParentLocked(srcRoot, srcDest)
	if err != nil {
		return nil, nil, err
	}
	dstParent, dstBase, err := s.resolveParentLocked(dstRoot, dstDest)
	if err != nil {
		return nil, nil, err
	}
	srcNode, ok := srcParent.entries[srcBase]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", ports.ErrNotFound, srcDest.SlashPath())
	}
	if rejectSrcEscape && srcNode.kind == inodeSymlink && srcNode.symlinkEscape {
		return nil, nil, fmt.Errorf("%w: %s", ports.ErrPathEscape, srcDest.SlashPath())
	}
	if srcParent == dstParent && srcBase == dstBase {
		return srcParent, dstParent, nil
	}
	if err := s.checkRenameTargetLocked(srcNode, dstParent, dstBase, dstDest); err != nil {
		return nil, nil, err
	}
	delete(srcParent.entries, srcBase)
	dstParent.entries[dstBase] = srcNode
	srcNode.createdParent = nil
	srcNode.createdName = ""
	s.recomputeVolumeSpaceLocked()
	return srcParent, dstParent, nil
}

func (s *SimScopedFS) checkRenameTargetLocked(srcNode, dstParent *simInode, dstBase string, dstDest pathalg.LocalRootedDest) error {
	dstNode, exists := dstParent.entries[dstBase]
	if !exists {
		return nil
	}
	if dstNode.kind == inodeSymlink && dstNode.symlinkEscape {
		return fmt.Errorf("%w: %s", ports.ErrPathEscape, dstDest.SlashPath())
	}
	if dstNode.kind == inodeDir && srcNode.kind != inodeDir {
		return fmt.Errorf("%w: cannot overwrite directory %s with non-directory", ports.ErrInvalidArgument, dstDest.SlashPath())
	}
	if srcNode.kind == inodeDir && dstNode.kind != inodeDir {
		return fmt.Errorf("%w: cannot overwrite non-directory %s with directory", ports.ErrInvalidArgument, dstDest.SlashPath())
	}
	if dstNode.kind == inodeDir && len(dstNode.entries) > 0 {
		return fmt.Errorf("%w: target directory %s is not empty", ports.ErrInvalidArgument, dstDest.SlashPath())
	}
	return nil
}

func (s *SimScopedFS) findNodeNoErrLocked(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, durable bool) *simInode {
	rootKey, dirSegs := dirKeyAndSegments(dir)
	cur, ok := s.roots[rootKey]
	if !ok {
		return nil
	}
	entriesOf := func(n *simInode) map[string]*simInode {
		if durable {
			return n.durableEntries
		}
		return n.entries
	}
	for _, seg := range dirSegs {
		child := entriesOf(cur)[seg]
		if child == nil || child.kind != inodeDir {
			return nil
		}
		cur = child
	}
	for _, seg := range dest.DirSegments() {
		child := entriesOf(cur)[seg]
		if child == nil || child.kind != inodeDir {
			return nil
		}
		cur = child
	}
	return entriesOf(cur)[dest.Base()]
}

func dirKeyAndSegments(dir pathalg.LocalDir) (string, []string) {
	raw := dir.Raw()
	if dir.Flavor() == pathalg.LocalPathFlavorWindows {
		rootKey := raw[:2]
		if len(raw) <= 3 {
			return rootKey, nil
		}
		return rootKey, strings.Split(raw[3:], `\`)
	}
	if raw == "/" {
		return "/", nil
	}
	return "/", strings.Split(raw[1:], "/")
}

func pathHasDirPrefix(raw, prefix string, flavor pathalg.LocalPathFlavor) bool {
	if raw == prefix {
		return true
	}
	if flavor == pathalg.LocalPathFlavorWindows {
		if strings.HasSuffix(prefix, `\`) {
			return strings.HasPrefix(raw, prefix)
		}
		return strings.HasPrefix(raw, prefix+`\`)
	}
	if prefix == "/" {
		return strings.HasPrefix(raw, "/")
	}
	return strings.HasPrefix(raw, prefix+"/")
}

func symlinkEscapesRoot(parentSegs []string, target string, flavor pathalg.LocalPathFlavor) bool {
	if target == "" {
		return false
	}
	if target[0] == '/' || (flavor == pathalg.LocalPathFlavorWindows && isWindowsAbsTarget(target)) {
		return true
	}
	depth := len(parentSegs)
	var parts []string
	if flavor == pathalg.LocalPathFlavorWindows {
		parts = strings.FieldsFunc(target, func(r rune) bool { return r == '/' || r == '\\' })
	} else {
		parts = strings.Split(target, "/")
	}
	for _, p := range parts {
		switch p {
		case "", ".":
			continue
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

func isWindowsAbsTarget(target string) bool {
	if target[0] == '\\' {
		return true
	}
	return len(target) >= 2 && target[1] == ':' && ((target[0] >= 'A' && target[0] <= 'Z') || (target[0] >= 'a' && target[0] <= 'z'))
}

func normalizeDirPerm(perm fs.FileMode) fs.FileMode {
	if perm.Perm() == 0 {
		return defaultSimDirPerm
	}
	return fs.ModeDir | perm.Perm()
}

func normalizeFilePerm(perm fs.FileMode) fs.FileMode {
	if perm.Perm() == 0 {
		return defaultSimFilePerm
	}
	return perm.Perm()
}

func syncDirNodeLocked(dir *simInode) {
	if dir == nil || dir.kind != inodeDir {
		return
	}
	dir.durableEntries = maps.Clone(dir.entries)
	dir.durableMode = dir.mode
	dir.durableModTime = dir.modTime
}
