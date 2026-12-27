package bt

import (
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/types"
)

const (
	sequentialNextWindow      = 2
	sequentialReadaheadWindow = 4
)

func computePiecePriorities(
	layout *torrentLayout,
	selectedMask []bool,
	selectedFiles []bool,
	filePriorities []int,
	complete []bool,
	sequential bool,
) []types.PiecePriority {
	if layout == nil || layout.numPieces <= 0 {
		return nil
	}
	numPieces := layout.numPieces
	prios := make([]types.PiecePriority, numPieces)
	pieceTier := computePieceTiers(layout, selectedMask, selectedFiles, filePriorities)
	if !sequential || layout.pieceLength <= 0 {
		applyNonSequentialPriorities(prios, selectedMask, pieceTier)
		return prios
	}
	for i := range numPieces {
		if i < len(selectedMask) && selectedMask[i] {
			prios[i] = types.PiecePriorityNormal
		}
	}
	topActiveTier, hasLowerActive := findActiveTierBounds(numPieces, selectedMask, pieceTier, complete)
	if topActiveTier < 0 {
		return prios
	}
	if hasLowerActive {
		for i := range numPieces {
			if isIncompleteSelected(i, numPieces, selectedMask, complete) && pieceTier[i] == topActiveTier {
				prios[i] = types.PiecePriorityHigh
			}
		}
	}
	raiseFileBoundaryPriorities(prios, layout, selectedMask, selectedFiles, filePriorities, complete, topActiveTier)
	applySequentialSlidingWindow(prios, selectedMask, pieceTier, complete, topActiveTier)
	return prios
}

func normalizeFilePriorityTier(prio int) int {
	switch {
	case prio < 0:
		return 0
	case prio == 0:
		return 1
	case prio == 1:
		return 2
	default:
		return 3
	}
}

func filePriorityAt(lf layoutFile, idx int, filePriorities []int) int {
	if idx < len(filePriorities) {
		return filePriorities[idx]
	}
	return lf.priority
}

func fileSelectedAt(lf layoutFile, idx int, selectedFiles []bool) bool {
	if idx < len(selectedFiles) {
		return selectedFiles[idx]
	}
	return lf.selected
}

func computePieceTiers(
	layout *torrentLayout,
	selectedMask []bool,
	selectedFiles []bool,
	filePriorities []int,
) []int {
	numPieces := layout.numPieces
	tiers := make([]int, numPieces)
	for i := range tiers {
		tiers[i] = -1
	}
	if layout.pieceLength > 0 {
		for i, lf := range layout.files {
			if !fileSelectedAt(lf, i, selectedFiles) || lf.isPadding || lf.length <= 0 {
				continue
			}
			first := max(int(lf.offset/layout.pieceLength), 0)
			last := min(int((lf.offset+lf.length-1)/layout.pieceLength), numPieces-1)
			tier := normalizeFilePriorityTier(filePriorityAt(lf, i, filePriorities))
			for p := first; p <= last; p++ {
				if p < len(selectedMask) && selectedMask[p] && tier > tiers[p] {
					tiers[p] = tier
				}
			}
		}
	}
	for p := range numPieces {
		if p < len(selectedMask) && selectedMask[p] && tiers[p] < 0 {
			tiers[p] = 1
		}
	}
	return tiers
}

func applyNonSequentialPriorities(prios []types.PiecePriority, selectedMask []bool, pieceTier []int) {
	hasLow := false
	for i := range prios {
		if i < len(selectedMask) && selectedMask[i] && pieceTier[i] == 0 {
			hasLow = true
			break
		}
	}
	for i := range prios {
		if i >= len(selectedMask) || !selectedMask[i] {
			continue
		}
		prios[i] = nonSeqTierPriority(pieceTier[i], hasLow)
	}
}

func nonSeqTierPriority(tier int, hasLow bool) types.PiecePriority {
	if hasLow {
		switch tier {
		case 0:
			return types.PiecePriorityNormal
		case 1:
			return types.PiecePriorityHigh
		case 2:
			return types.PiecePriorityNext
		default:
			return types.PiecePriorityNow
		}
	}
	switch tier {
	case 2:
		return types.PiecePriorityHigh
	case 3:
		return types.PiecePriorityNext
	default:
		return types.PiecePriorityNormal
	}
}

func findActiveTierBounds(numPieces int, selectedMask []bool, pieceTier []int, complete []bool) (int, bool) {
	top := -1
	minTier := 4
	for i := range numPieces {
		if !isIncompleteSelected(i, numPieces, selectedMask, complete) {
			continue
		}
		t := pieceTier[i]
		if t > top {
			top = t
		}
		if t < minTier {
			minTier = t
		}
	}
	return top, top >= 0 && minTier < top
}

func raiseFileBoundaryPriorities(
	prios []types.PiecePriority,
	layout *torrentLayout,
	selectedMask []bool,
	selectedFiles []bool,
	filePriorities []int,
	complete []bool,
	topActiveTier int,
) {
	numPieces := len(prios)
	for i, lf := range layout.files {
		if !fileSelectedAt(lf, i, selectedFiles) || lf.isPadding || lf.length <= 0 {
			continue
		}
		if normalizeFilePriorityTier(filePriorityAt(lf, i, filePriorities)) != topActiveTier {
			continue
		}
		first := int(lf.offset / layout.pieceLength)
		last := int((lf.offset + lf.length - 1) / layout.pieceLength)
		if isIncompleteSelected(first, numPieces, selectedMask, complete) {
			prios[first].Raise(types.PiecePriorityNow)
		}
		if isIncompleteSelected(last, numPieces, selectedMask, complete) {
			prios[last].Raise(types.PiecePriorityNow)
		}
	}
}

func applySequentialSlidingWindow(
	prios []types.PiecePriority,
	selectedMask []bool,
	pieceTier []int,
	complete []bool,
	topActiveTier int,
) {
	numPieces := len(prios)
	rank := 0
	for i := range numPieces {
		if !isIncompleteSelected(i, numPieces, selectedMask, complete) || pieceTier[i] != topActiveTier {
			continue
		}
		switch {
		case rank == 0:
			prios[i].Raise(types.PiecePriorityNow)
		case rank <= sequentialNextWindow:
			prios[i].Raise(types.PiecePriorityNext)
		case rank <= sequentialNextWindow+sequentialReadaheadWindow:
			prios[i].Raise(types.PiecePriorityReadahead)
		}
		rank++
	}
}

func isIncompleteSelected(idx, numPieces int, selectedMask, complete []bool) bool {
	if idx < 0 || idx >= numPieces {
		return false
	}
	if idx >= len(selectedMask) || !selectedMask[idx] {
		return false
	}
	return idx >= len(complete) || !complete[idx]
}

// applyComputedPiecePriorities diffs against prev to avoid redundant per-piece Client._mu acquisitions on every 200ms tick.
func applyComputedPiecePriorities(
	tor *torrent.Torrent,
	desired []types.PiecePriority,
	prev []types.PiecePriority,
) []types.PiecePriority {
	if tor == nil || tor.Info() == nil {
		return prev
	}
	n := min(len(desired), tor.NumPieces())
	if len(prev) != n {
		prev = make([]types.PiecePriority, n)
		for i := range n {
			tor.Piece(i).SetPriority(desired[i])
			prev[i] = desired[i]
		}
		return prev
	}
	for i := range n {
		if prev[i] != desired[i] {
			tor.Piece(i).SetPriority(desired[i])
			prev[i] = desired[i]
		}
	}
	return prev
}
