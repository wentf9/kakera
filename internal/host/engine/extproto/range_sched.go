package extproto

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/pathalg"
)

type transferFileItem struct {
	Index          int
	RelPath        pathalg.LocalRootedDest
	PartDest       pathalg.LocalRootedDest
	RemoteKey      string
	Length         int64
	ETag           string
	LastModified   string
	AcceptRanges   bool
	Selected       bool
	VirtualStart   int64
	InitialCovered []interval.Range
	AlreadyDone    bool
}

type transferPlan struct {
	Name          string
	TotalLength   int64
	ETag          string
	LastModified  string
	AcceptRanges  bool
	ResetProgress bool
	Recursive     bool
	Files         []transferFileItem
	Pending       []filePendingRange
}

func computeUsefulWorkers(plan *transferPlan, minSplit int64, maxWorkers int) int {
	if maxWorkers <= 1 || plan == nil {
		return 1
	}
	if minSplit < fsPageAlignBytes {
		minSplit = fsPageAlignBytes
	}
	useful := 0
	for _, p := range plan.Pending {
		if p.fileIdx < 0 || p.fileIdx >= len(plan.Files) {
			continue
		}
		f := plan.Files[p.fileIdx]
		if !f.AcceptRanges {
			useful++
		} else if p.r.Len() >= minSplit {
			useful = maxWorkers
		} else {
			useful++
		}
		if useful >= maxWorkers {
			return maxWorkers
		}
	}
	return max(useful, 1)
}

type rangeSlice struct {
	id           int
	fileIdx      int
	start        int64
	readCursor   atomic.Int64
	issuedCursor atomic.Int64
	end          atomic.Int64
	stealMu      sync.Mutex
}

func newRangeSlice(id, fileIdx int, start, end int64) *rangeSlice {
	sl := &rangeSlice{
		id:      id,
		fileIdx: fileIdx,
		start:   start,
	}
	sl.readCursor.Store(start)
	sl.issuedCursor.Store(start)
	sl.end.Store(end)
	return sl
}

// tryReserveIssue atomically claims the next [off, off+n) span for pipelined remote readers (SFTP),
// serialized against trySteal so in-flight requests and stolen slices never overlap.
func (sl *rangeSlice) tryReserveIssue(reqLen int64) (off, n int64, ok bool) {
	if sl == nil || reqLen <= 0 {
		return 0, 0, false
	}
	sl.stealMu.Lock()
	defer sl.stealMu.Unlock()
	cur := max(sl.start, sl.readCursor.Load(), sl.issuedCursor.Load())
	curEnd := sl.end.Load()
	if cur >= curEnd {
		return 0, 0, false
	}
	n = min(reqLen, curEnd-cur)
	sl.issuedCursor.Store(cur + n)
	return cur, n, true
}

// claimWriteSpan atomically clamps [offset, offset+n) against sl.end under stealMu
// and advances sl.issuedCursor before DiskSink submission so trySteal never overlaps
// bytes being written by sequential streaming workers (HTTP/WebDAV/FTP).
func (sl *rangeSlice) claimWriteSpan(offset, n int64) (allowed int64, reachedEnd bool) {
	if sl == nil || n <= 0 {
		return 0, false
	}
	sl.stealMu.Lock()
	defer sl.stealMu.Unlock()
	curEnd := sl.end.Load()
	if offset >= curEnd {
		return 0, true
	}
	allowed = n
	if offset+allowed >= curEnd {
		allowed = curEnd - offset
		reachedEnd = true
	}
	newIssued := offset + allowed
	if newIssued > sl.issuedCursor.Load() {
		sl.issuedCursor.Store(newIssued)
	}
	return allowed, reachedEnd
}

func (sl *rangeSlice) stealableRemaining(minSplit int64) (rem int64, ok bool) {
	if sl == nil {
		return 0, false
	}
	lower := max(sl.start, sl.readCursor.Load(), sl.issuedCursor.Load())
	curEnd := sl.end.Load()
	if _, splitOK := computeSplitPoint(lower, curEnd, minSplit); !splitOK {
		return 0, false
	}
	return curEnd - lower, true
}

func (sl *rangeSlice) trySteal(minSplit int64) (interval.Range, bool) {
	if sl == nil {
		return interval.Range{}, false
	}
	sl.stealMu.Lock()
	defer sl.stealMu.Unlock()
	lower := max(sl.start, sl.readCursor.Load(), sl.issuedCursor.Load())
	oldEnd := sl.end.Load()
	mid, ok := computeSplitPoint(lower, oldEnd, minSplit)
	if !ok {
		return interval.Range{}, false
	}
	sl.end.Store(mid)
	return interval.Range{Start: mid, End: oldEnd}, true
}

type rangeFileSpec struct {
	fileIdx      int
	length       int64
	acceptRanges bool
}

type filePendingRange struct {
	fileIdx int
	r       interval.Range
}

type extRangeScheduler struct {
	mu          sync.Mutex
	files       map[int]rangeFileSpec
	pending     []filePendingRange
	active      map[int]*rangeSlice
	retired     map[int]bool
	nextSliceID int
	liveWorkers int
	workerCap   int
	minSplit    int64
	fatalErr    error
	closed      bool
	notifyCh    chan struct{}
}

func newExtRangeScheduler(
	files []rangeFileSpec,
	initialPending []filePendingRange,
	maxWorkers int,
	minSplit int64,
) *extRangeScheduler {
	if maxWorkers < 1 {
		maxWorkers = 1
	}
	if minSplit < fsPageAlignBytes {
		minSplit = fsPageAlignBytes
	}
	fileMap := make(map[int]rangeFileSpec, len(files))
	for _, f := range files {
		fileMap[f.fileIdx] = f
	}
	sched := &extRangeScheduler{
		files:       fileMap,
		active:      make(map[int]*rangeSlice, maxWorkers),
		retired:     make(map[int]bool),
		liveWorkers: maxWorkers,
		workerCap:   maxWorkers,
		minSplit:    minSplit,
		notifyCh:    make(chan struct{}),
	}
	for _, p := range initialPending {
		if p.r.IsValid() {
			sched.pending = enqueuePendingRange(sched.pending, p)
		}
	}
	return sched
}

func (s *extRangeScheduler) acquire(ctx context.Context, workerID int) (*rangeSlice, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		s.mu.Lock()
		if s.retired[workerID] {
			s.mu.Unlock()
			return nil, false, nil
		}
		if s.fatalErr != nil {
			err := s.fatalErr
			s.mu.Unlock()
			return nil, false, err
		}
		if s.closed {
			s.mu.Unlock()
			return nil, false, context.Canceled
		}
		if len(s.pending) == 0 && len(s.active) == 0 {
			s.mu.Unlock()
			return nil, false, nil
		}
		if len(s.active) < s.workerCap {
			if sl, ok := s.tryClaimLocked(workerID); ok {
				if s.isStealableLocked(sl) {
					s.broadcastLocked()
				}
				s.mu.Unlock()
				return sl, true, nil
			}
		}
		waitCh := s.notifyCh
		s.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (s *extRangeScheduler) tryClaimLocked(workerID int) (*rangeSlice, bool) {
	if len(s.pending) > 0 {
		item := s.pending[0]
		copy(s.pending, s.pending[1:])
		s.pending[len(s.pending)-1] = filePendingRange{}
		s.pending = s.pending[:len(s.pending)-1]
		s.nextSliceID++
		sl := newRangeSlice(s.nextSliceID, item.fileIdx, item.r.Start, item.r.End)
		s.active[workerID] = sl
		return sl, true
	}
	return s.tryStealLocked(workerID)
}

func (s *extRangeScheduler) tryStealLocked(workerID int) (*rangeSlice, bool) {
	type candidate struct {
		ownerID int
		sl      *rangeSlice
		rem     int64
	}
	cands := make([]candidate, 0, len(s.active))
	for ownerID, sl := range s.active {
		if sl == nil {
			continue
		}
		spec, ok := s.files[sl.fileIdx]
		if !ok || !spec.acceptRanges {
			continue
		}
		rem, stealable := sl.stealableRemaining(s.minSplit)
		if !stealable {
			continue
		}
		cands = append(cands, candidate{ownerID: ownerID, sl: sl, rem: rem})
	}
	if len(cands) == 0 {
		return nil, false
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		if c := cmp.Compare(b.rem, a.rem); c != 0 {
			return c
		}
		return cmp.Compare(a.ownerID, b.ownerID)
	})
	for _, c := range cands {
		stolen, ok := c.sl.trySteal(s.minSplit)
		if !ok {
			continue
		}
		s.nextSliceID++
		sl := newRangeSlice(s.nextSliceID, c.sl.fileIdx, stolen.Start, stolen.End)
		s.active[workerID] = sl
		return sl, true
	}
	return nil, false
}

func (s *extRangeScheduler) isStealableLocked(sl *rangeSlice) bool {
	if sl == nil {
		return false
	}
	spec, ok := s.files[sl.fileIdx]
	if !ok || !spec.acceptRanges {
		return false
	}
	_, stealable := sl.stealableRemaining(s.minSplit)
	return stealable
}

func (s *extRangeScheduler) complete(workerID int, sl *rangeSlice) (fileDone bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.active[workerID]; ok && (sl == nil || cur == sl) {
		delete(s.active, workerID)
	}
	if sl != nil {
		s.requeueRemainderLocked(sl)
		fileDone = !s.hasRemainingForFileLocked(sl.fileIdx)
	}
	s.broadcastLocked()
	return fileDone
}

// requeue returns the unfinished remainder of sl to pending and optionally retires workerID
// (shrinking workerCap) when at least one other live worker remains.
func (s *extRangeScheduler) requeue(workerID int, sl *rangeSlice, reduceCap bool) (retired bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.active[workerID]; ok && (sl == nil || cur == sl) {
		delete(s.active, workerID)
	}
	if sl != nil {
		s.requeueRemainderLocked(sl)
	}
	if reduceCap && !s.retired[workerID] && s.liveWorkers > 1 {
		s.retired[workerID] = true
		s.liveWorkers--
		s.workerCap = max(1, min(s.workerCap, s.liveWorkers))
		retired = true
	}
	s.broadcastLocked()
	return retired
}

func (s *extRangeScheduler) fail(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.fatalErr == nil {
		s.fatalErr = err
	}
	s.broadcastLocked()
	s.mu.Unlock()
}

func (s *extRangeScheduler) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.broadcastLocked()
	}
	s.mu.Unlock()
}

func (s *extRangeScheduler) currentCap() int {
	s.mu.Lock()
	c := s.workerCap
	s.mu.Unlock()
	return c
}

func (s *extRangeScheduler) requeueRemainderLocked(sl *rangeSlice) {
	cur := max(sl.start, sl.readCursor.Load())
	curEnd := sl.end.Load()
	if cur < curEnd {
		s.pending = enqueuePendingRange(s.pending, filePendingRange{
			fileIdx: sl.fileIdx,
			r:       interval.Range{Start: cur, End: curEnd},
		})
	}
}

func (s *extRangeScheduler) hasRemainingForFileLocked(fileIdx int) bool {
	for _, p := range s.pending {
		if p.fileIdx == fileIdx {
			return true
		}
	}
	for _, sl := range s.active {
		if sl != nil && sl.fileIdx == fileIdx {
			return true
		}
	}
	return false
}

func (s *extRangeScheduler) broadcastLocked() {
	close(s.notifyCh)
	s.notifyCh = make(chan struct{})
}

func enqueuePendingRange(queue []filePendingRange, item filePendingRange) []filePendingRange {
	if !item.r.IsValid() {
		return queue
	}
	queue = append(queue, item)
	slices.SortFunc(queue, func(a, b filePendingRange) int {
		if c := cmp.Compare(a.fileIdx, b.fileIdx); c != 0 {
			return c
		}
		if c := cmp.Compare(a.r.Start, b.r.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.r.End, b.r.End)
	})
	merged := queue[:0]
	for _, cur := range queue {
		if len(merged) == 0 || merged[len(merged)-1].fileIdx != cur.fileIdx || cur.r.Start > merged[len(merged)-1].r.End {
			merged = append(merged, cur)
			continue
		}
		if cur.r.End > merged[len(merged)-1].r.End {
			merged[len(merged)-1].r.End = cur.r.End
		}
	}
	return merged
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

type ackRangeTracker struct {
	ranges []interval.Range
}

func (a *ackRangeTracker) reset(prefixEnd int64) {
	if prefixEnd > 0 {
		a.ranges = []interval.Range{{Start: 0, End: prefixEnd}}
	} else {
		a.ranges = nil
	}
}

func (a *ackRangeTracker) resetRanges(ranges []interval.Range) {
	a.ranges = nil
	a.addRanges(ranges)
}

func (a *ackRangeTracker) addFlushed(offset, length int64) {
	if offset < 0 || length <= 0 {
		return
	}
	a.addRanges([]interval.Range{{Start: offset, End: offset + length}})
}

func (a *ackRangeTracker) addRanges(incoming []interval.Range) {
	if len(incoming) == 0 {
		return
	}
	for _, r := range incoming {
		if r.IsValid() {
			a.ranges = append(a.ranges, r)
		}
	}
	if len(a.ranges) <= 1 {
		return
	}
	slices.SortFunc(a.ranges, func(x, y interval.Range) int {
		if c := cmp.Compare(x.Start, y.Start); c != 0 {
			return c
		}
		return cmp.Compare(x.End, y.End)
	})
	merged := a.ranges[:0]
	cur := a.ranges[0]
	for _, r := range a.ranges[1:] {
		if r.Start <= cur.End {
			if r.End > cur.End {
				cur.End = r.End
			}
			continue
		}
		merged = append(merged, cur)
		cur = r
	}
	a.ranges = append(merged, cur)
}

func (a *ackRangeTracker) totalCovered() int64 {
	var total int64
	for _, r := range a.ranges {
		total += r.End - r.Start
	}
	return total
}

func (a *ackRangeTracker) coveredInRange(start, end int64) int64 {
	if end <= start || len(a.ranges) == 0 {
		return 0
	}
	var covered int64
	for _, r := range a.ranges {
		if r.End <= start {
			continue
		}
		if r.Start >= end {
			break
		}
		lo := max(r.Start, start)
		hi := min(r.End, end)
		if hi > lo {
			covered += hi - lo
		}
	}
	return covered
}

func (a *ackRangeTracker) intervalSet(totalLimit int64) interval.Set {
	if len(a.ranges) == 0 {
		return interval.Empty()
	}
	clamped := make([]interval.Range, 0, len(a.ranges))
	for _, r := range a.ranges {
		if totalLimit >= 0 && r.Start >= totalLimit {
			continue
		}
		end := r.End
		if totalLimit >= 0 && end > totalLimit {
			end = totalLimit
		}
		if end > r.Start {
			clamped = append(clamped, interval.Range{Start: r.Start, End: end})
		}
	}
	set, err := interval.New(clamped...)
	if err != nil {
		return interval.Empty()
	}
	return set
}
