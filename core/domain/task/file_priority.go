package task

import (
	"fmt"
	"maps"
	"slices"
)

const (
	FilePriorityLow     = -1
	FilePriorityNormal  = 0
	FilePriorityHigh    = 1
	FilePriorityHighest = 2

	// FilePriorityMaxAllowed stays 3 (> FilePriorityHighest=2) for backward compatibility with persisted legacy priority-3 tasks.
	FilePriorityMinAllowed = -1
	FilePriorityMaxAllowed = 3
)

func ApplyTaskFilePriorities(files []TaskFile, meta *TorrentMeta, updates map[int]int) ([]TaskFile, error) {
	if len(updates) == 0 {
		return nil, fmt.Errorf("%w: file priorities update must not be empty", ErrInvalidTask)
	}
	out := slices.Clone(files)
	for _, idx := range slices.Sorted(maps.Keys(updates)) {
		prio := updates[idx]
		if idx < 1 || idx > len(out) {
			return nil, fmt.Errorf("%w: file index %d out of range [1, %d]", ErrInvalidTask, idx, len(out))
		}
		if prio < FilePriorityLow || prio > FilePriorityHighest {
			return nil, fmt.Errorf("%w: file priority %d out of range [%d, %d]", ErrInvalidTask, prio, FilePriorityLow, FilePriorityHighest)
		}
		pos := idx - 1
		if out[pos].Index != idx {
			return nil, fmt.Errorf("%w: non-contiguous file index %d at position %d", ErrInvalidTask, out[pos].Index, pos)
		}
		if meta != nil && pos < len(meta.Files) && meta.Files[pos].Padding && prio != FilePriorityNormal {
			return nil, fmt.Errorf("%w: cannot set non-zero priority %d on padding file %d", ErrInvalidTask, prio, idx)
		}
		out[pos].Priority = prio
	}
	return out, nil
}
