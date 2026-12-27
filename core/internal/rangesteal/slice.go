package rangesteal

import (
	"cmp"
	"slices"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/interval"
)

type ActiveSlice struct {
	ID         int
	Start      int64
	ReadCursor atomic.Int64
	End        atomic.Int64
}

func newActiveSlice(id int, start, end int64) *ActiveSlice {
	s := &ActiveSlice{
		ID:    id,
		Start: start,
	}
	s.ReadCursor.Store(start)
	s.End.Store(end)
	return s
}

func alignDown(v, align int64) int64 {
	return (v / align) * align
}

func alignUp(v, align int64) int64 {
	return ((v + align - 1) / align) * align
}

func computeSplitPoint(cursor, end, minSplit int64) (int64, bool) {
	if minSplit < fsPageAlignBytes {
		minSplit = fsPageAlignBytes
	}
	rem := end - cursor
	if rem < minSplit {
		return 0, false
	}
	rawMid := cursor + rem/2
	mid := alignDown(rawMid, fsPageAlignBytes)
	if mid <= cursor {
		mid = alignUp(rawMid, fsPageAlignBytes)
	}
	if mid <= cursor || mid >= end {
		return 0, false
	}
	return mid, true
}

type stealCandidate struct {
	worker *workerState
	rem    int64
	mid    int64
	oldEnd int64
}

func findStealCandidate(active map[int]*workerState, minSplit int64) (stealCandidate, bool) {
	var best stealCandidate
	found := false
	for _, w := range active {
		if w.evicted || w.slice == nil {
			continue
		}
		cursor := max(w.slice.Start, w.slice.ReadCursor.Load())
		oldEnd := w.slice.End.Load()
		mid, ok := computeSplitPoint(cursor, oldEnd, minSplit)
		if !ok {
			continue
		}
		rem := oldEnd - cursor
		if !found || rem > best.rem || (rem == best.rem && w.id < best.worker.id) {
			best = stealCandidate{
				worker: w,
				rem:    rem,
				mid:    mid,
				oldEnd: oldEnd,
			}
			found = true
		}
	}
	return best, found
}

func stealFromActive(active map[int]*workerState, minSplit int64) (interval.Range, bool) {
	cand, ok := findStealCandidate(active, minSplit)
	if !ok {
		return interval.Range{}, false
	}
	cand.worker.slice.End.Store(cand.mid)
	return interval.Range{Start: cand.mid, End: cand.oldEnd}, true
}

func hasStealableSlice(active map[int]*workerState, minSplit int64) bool {
	_, ok := findStealCandidate(active, minSplit)
	return ok
}

func enqueueCoalescedPending(queue []interval.Range, r interval.Range) []interval.Range {
	if !r.IsValid() {
		return queue
	}
	queue = append(queue, r)
	slices.SortFunc(queue, func(a, b interval.Range) int {
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.End, b.End)
	})
	merged := queue[:0]
	for _, cur := range queue {
		if len(merged) == 0 || cur.Start > merged[len(merged)-1].End {
			merged = append(merged, cur)
			continue
		}
		if cur.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = cur.End
		}
	}
	return merged
}

func popPending(queue []interval.Range) (interval.Range, []interval.Range, bool) {
	if len(queue) == 0 {
		return interval.Range{}, queue, false
	}
	r := queue[0]
	copy(queue, queue[1:])
	queue[len(queue)-1] = interval.Range{}
	return r, queue[:len(queue)-1], true
}
