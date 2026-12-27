package sim

import (
	"bytes"
	"maps"
	"slices"
)

func (s *SimScopedFS) CrashAndReopen() {
	s.CrashAndReopenPartial(nil)
}

func (s *SimScopedFS) CrashAndReopenPartial(rng *SeededRand) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for h := range s.openHandles {
		h.forceClose()
	}
	clear(s.openHandles)

	visitedDirs := make(map[uint64]bool)
	visitedFiles := make(map[uint64]bool)
	for _, rootKey := range slices.Sorted(maps.Keys(s.roots)) {
		s.recoverDirLocked(s.roots[rootKey], rng, visitedDirs, visitedFiles)
	}
	s.recomputeVolumeSpaceLocked()
}

func (s *SimScopedFS) SimulateProcessCrash() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for h := range s.openHandles {
		h.forceClose()
	}
	clear(s.openHandles)
}

func (s *SimScopedFS) recoverDirLocked(dir *simInode, rng *SeededRand, visitedDirs, visitedFiles map[uint64]bool) {
	if dir == nil || dir.kind != inodeDir || visitedDirs[dir.id] {
		return
	}
	visitedDirs[dir.id] = true
	dir.mode = dir.durableMode
	dir.modTime = dir.durableModTime

	if rng == nil {
		dir.entries = maps.Clone(dir.durableEntries)
	} else {
		dir.entries = recoverDirEntriesPartial(dir.durableEntries, dir.entries, rng)
		dir.durableEntries = maps.Clone(dir.entries)
	}

	for _, name := range slices.Sorted(maps.Keys(dir.entries)) {
		child := dir.entries[name]
		switch child.kind {
		case inodeDir:
			s.recoverDirLocked(child, rng, visitedDirs, visitedFiles)
		case inodeFile:
			recoverFileLocked(child, rng, visitedFiles)
		}
	}
}

func recoverDirEntriesPartial(durable, volatile map[string]*simInode, rng *SeededRand) map[string]*simInode {
	next := maps.Clone(durable)
	names := make(map[string]struct{}, len(durable)+len(volatile))
	for k := range durable {
		names[k] = struct{}{}
	}
	for k := range volatile {
		names[k] = struct{}{}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		dNode, inDurable := durable[name]
		vNode, inVolatile := volatile[name]
		if inDurable && inVolatile && dNode == vNode {
			continue
		}
		if rng.Bool() {
			if inVolatile {
				next[name] = vNode
			} else {
				delete(next, name)
			}
		}
	}
	return next
}

func recoverFileLocked(file *simInode, rng *SeededRand, visitedFiles map[uint64]bool) {
	if file == nil || visitedFiles[file.id] {
		return
	}
	visitedFiles[file.id] = true
	file.mode = file.durableMode
	file.modTime = file.durableModTime
	file.prealloc = file.durablePrealloc
	file.createdParent = nil
	file.createdName = ""
	if rng == nil {
		file.data = bytes.Clone(file.durableData)
		clear(file.dirtyPages)
		return
	}
	base := bytes.Clone(file.durableData)
	for _, pg := range slices.Sorted(maps.Keys(file.dirtyPages)) {
		if !rng.Bool() {
			continue
		}
		start := pg * simPageSize
		if start >= int64(len(file.data)) {
			continue
		}
		end := min(start+simPageSize, int64(len(file.data)))
		if int64(len(base)) < end {
			grown := make([]byte, end)
			copy(grown, base)
			base = grown
		}
		copy(base[start:end], file.data[start:end])
	}
	file.data = base
	file.durableData = bytes.Clone(base)
	file.durablePrealloc = file.prealloc
	clear(file.dirtyPages)
}

func (s *SimScopedFS) recomputeVolumeSpaceLocked() {
	usedByVol := s.collectReachableVolumeUsageLocked(true)
	for volID, v := range s.volumes {
		used := usedByVol[volID]
		if used >= v.total || v.baselineUsed >= v.total-used {
			v.available = 0
		} else {
			v.available = v.total - used - v.baselineUsed
		}
	}
}

func (s *SimScopedFS) reachableBytesForVolumeLocked(volID string) uint64 {
	return s.collectReachableVolumeUsageLocked(false)[volID]
}

func (s *SimScopedFS) collectReachableVolumeUsageLocked(syncCharged bool) map[string]uint64 {
	usedByVol := make(map[string]uint64, len(s.volumes))
	seen := make(map[uint64]bool)
	var walk func(n *simInode)
	walk = func(n *simInode) {
		if n == nil || seen[n.id] {
			return
		}
		seen[n.id] = true
		if n.kind == inodeFile {
			needed := max(int64(len(n.data)), n.prealloc)
			if syncCharged {
				n.chargedBytes = needed
			}
			if needed > 0 {
				volID := n.volID
				if volID == "" {
					volID = defaultVolumeID
				}
				usedByVol[volID] += uint64(needed)
			}
			return
		}
		if n.kind == inodeDir {
			for _, child := range n.entries {
				walk(child)
			}
		}
	}
	for _, root := range s.roots {
		walk(root)
	}
	return usedByVol
}
