package disk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

type writeChunk struct {
	offset int64
	block  *Block
}

type writeMsg struct {
	chunk   writeChunk
	barrier chan error
}

type pendingEntry struct {
	offset    int64
	block     *Block
	createdAt time.Time
}

func (p pendingEntry) end() int64 {
	return p.offset + int64(p.block.Len())
}

func rangesOverlap(aStart, aEnd, bStart, bEnd int64) bool {
	return aStart < bEnd && bStart < aEnd
}

// BufferedFileSink linearizes every pending-to-ready queue transition under mu to prevent write-after-write inversions, and never holds mu across budget Acquire, queue backpressure, or disk I/O to avoid deadlock.
//
//kakera:opaque
//kakera:failclosed
type BufferedFileSink struct {
	initialized  bool
	factory      *SinkFactory
	file         ports.RandomAccessFile
	budget       *GlobalBufferBudget
	pool         *BlockPool
	clock        ports.Clock
	blockSize    int
	flushTimeout time.Duration
	queueDepth   int
	maxPending   int
	onAckFlushed ports.AckFlushedFunc
	nursery      *conc.Nursery
	flusherID    uint64

	writerWakeCh    chan struct{}
	flushNowCh      chan struct{}
	pendingAddedCh  chan struct{}
	abortCh         chan struct{}
	abortOnce       sync.Once
	closeFinishedCh chan struct{}

	closed      atomic.Bool
	hasWriteErr atomic.Bool
	readyCount  atomic.Int64
	pendingSeq  atomic.Int64
	opMu        sync.RWMutex

	mu               sync.Mutex
	pending          []pendingEntry
	ready            readyRing
	readyChunks      int
	queueSpaceCh     chan struct{}
	writeErr         error
	activeWriteValid bool
	activeWriteStart int64
	activeWriteEnd   int64
	maxSubmittedEnd  int64
}

func (s *BufferedFileSink) IsValid() bool {
	return s != nil && s.initialized
}

func (s *BufferedFileSink) Submit(ctx context.Context, offset int64, data []byte) error {
	if !s.IsValid() {
		return fmt.Errorf("%w: disk sink is not initialized", ports.ErrInvalidArgument)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ports.ErrInvalidArgument)
	}
	if offset < 0 {
		return fmt.Errorf("%w: negative submit offset %d", ports.ErrInvalidArgument, offset)
	}
	if int64(len(data)) > math.MaxInt64-offset {
		return fmt.Errorf("%w: offset %d + length %d overflows int64", ports.ErrInvalidArgument, offset, len(data))
	}
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.opMu.RLock()
	defer s.opMu.RUnlock()
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := s.stickyWriteErr(); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	return s.submitLoop(ctx, offset, data)
}

func (s *BufferedFileSink) Sync(ctx context.Context) error {
	if !s.IsValid() {
		return fmt.Errorf("%w: disk sink is not initialized", ports.ErrInvalidArgument)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ports.ErrInvalidArgument)
	}
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.opMu.RLock()
	defer s.opMu.RUnlock()
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := s.stickyWriteErr(); err != nil {
		return err
	}
	return s.syncFile()
}

func (s *BufferedFileSink) FlushAndSync(ctx context.Context) error {
	if !s.IsValid() {
		return fmt.Errorf("%w: disk sink is not initialized", ports.ErrInvalidArgument)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ports.ErrInvalidArgument)
	}
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.opMu.RLock()
	defer s.opMu.RUnlock()
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := s.stickyWriteErr(); err != nil {
		return err
	}
	if err := s.flushAndAwaitBarrier(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := s.stickyWriteErr(); err != nil {
		return err
	}
	return s.syncFile()
}

func (s *BufferedFileSink) Close() error {
	if !s.IsValid() {
		return nil
	}
	if !s.closed.CompareAndSwap(false, true) {
		<-s.closeFinishedCh
		return nil
	}
	defer close(s.closeFinishedCh)

	s.signalAbort()
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.budget.unregisterFlusher(s.flusherID)
	_ = s.nursery.Close()
	s.releaseAllRemainingBuffers()

	if s.factory != nil {
		defer func() {
			s.factory.recordSinkClosed(s.blockSize)
			s.factory.activeSinks.Add(-1)
		}()
	}
	return s.file.Close()
}

func (s *BufferedFileSink) submitLoop(ctx context.Context, offset int64, data []byte) error {
	for len(data) > 0 {
		if err := s.waitQueueRoom(ctx); err != nil {
			return err
		}
		consumed, err := s.tryCoalesceOrPrepare(offset, data)
		if err != nil {
			return err
		}
		if consumed > 0 {
			offset += int64(consumed)
			data = data[consumed:]
			continue
		}
		written, err := s.submitFreshBlock(ctx, offset, data)
		if err != nil {
			return err
		}
		offset += int64(written)
		data = data[written:]
	}
	return nil
}

func (s *BufferedFileSink) waitQueueRoom(ctx context.Context) error {
	if s.readyCount.Load() < int64(s.queueDepth) {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.closed.Load() || s.hasWriteErr.Load() {
			return s.closedOrWriteErr()
		}
		s.mu.Lock()
		if s.readyChunks < s.queueDepth {
			s.mu.Unlock()
			return nil
		}
		ch := s.queueSpaceCh
		s.mu.Unlock()

		select {
		case <-ch:
		case <-s.abortCh:
			return s.closedOrWriteErr()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *BufferedFileSink) tryCoalesceOrPrepare(offset int64, data []byte) (int, error) {
	s.mu.Lock()
	if s.closed.Load() || s.writeErr != nil {
		err := s.closedOrWriteErrLocked()
		s.mu.Unlock()
		return 0, err
	}
	hitIdx := s.findContiguousLocked(offset)
	if hitIdx >= 0 {
		consumed, pushed := s.coalesceAtLocked(hitIdx, offset, data)
		s.mu.Unlock()
		if pushed {
			s.signalWriter()
		} else if s.budget.HasWaiters() {
			s.triggerFlush()
		}
		return consumed, nil
	}
	pushed := s.prepareNonContiguousLocked(offset, data)
	s.mu.Unlock()
	if pushed {
		s.signalWriter()
	}
	return 0, nil
}

func (s *BufferedFileSink) coalesceAtLocked(hitIdx int, offset int64, data []byte) (consumed int, pushed bool) {
	take := min(len(data), s.pending[hitIdx].block.Remaining())
	if moved, newHitIdx := s.moveOverlapsToReadyLocked(offset, offset+int64(take), hitIdx); moved {
		pushed = true
		hitIdx = newHitIdx
	}
	n := s.pending[hitIdx].block.Append(data[:take])
	if end := offset + int64(n); end > s.maxSubmittedEnd {
		s.maxSubmittedEnd = end
	}
	if s.pending[hitIdx].block.Remaining() == 0 {
		full := s.removePendingAtLocked(hitIdx)
		s.pushReadyChunkLocked(full)
		return n, true
	}
	s.pendingSeq.Add(1)
	return n, pushed
}

func (s *BufferedFileSink) prepareNonContiguousLocked(offset int64, data []byte) bool {
	take := min(len(data), s.blockSize)
	pushed, _ := s.moveOverlapsToReadyLocked(offset, offset+int64(take), -1)
	if take < s.blockSize && len(s.pending) >= s.maxPending {
		evict := s.removePendingAtLocked(0)
		s.pushReadyChunkLocked(evict)
		pushed = true
	}
	return pushed
}

func (s *BufferedFileSink) submitFreshBlock(ctx context.Context, offset int64, data []byte) (int, error) {
	if err := s.budget.acquireUntil(ctx, s.abortCh, int64(s.blockSize)); err != nil {
		if errors.Is(err, errAcquireAborted) {
			return 0, s.closedOrWriteErr()
		}
		return 0, err
	}
	if err := s.stickyWriteErr(); err != nil {
		s.budget.Release(int64(s.blockSize))
		return 0, err
	}

	blk := s.pool.Get()
	n := blk.Append(data)
	chunk := writeChunk{offset: offset, block: blk}

	s.mu.Lock()
	if s.closed.Load() || s.writeErr != nil {
		err := s.closedOrWriteErrLocked()
		s.mu.Unlock()
		s.releaseBlock(blk)
		return 0, err
	}
	if end := offset + int64(n); end > s.maxSubmittedEnd {
		s.maxSubmittedEnd = end
	}
	pushed, _ := s.moveOverlapsToReadyLocked(offset, offset+int64(n), -1)
	if blk.Remaining() == 0 {
		s.pushReadyChunkLocked(chunk)
		s.mu.Unlock()
		s.signalWriter()
		return n, nil
	}
	storedPending, pushedPartial := s.commitPartialLocked(chunk)
	s.mu.Unlock()

	if pushed || pushedPartial {
		s.signalWriter()
	}
	if storedPending {
		if s.budget.HasWaiters() {
			s.triggerFlush()
		} else {
			s.notifyPendingAdded()
		}
	}
	return n, nil
}

func (s *BufferedFileSink) commitPartialLocked(chunk writeChunk) (storedPending, pushed bool) {
	if len(s.pending) >= s.maxPending {
		evict := s.removePendingAtLocked(0)
		s.pushReadyChunkLocked(evict)
		pushed = true
	}
	if s.budget.HasWaiters() {
		s.pushReadyChunkLocked(chunk)
		return false, true
	}
	var createdAt time.Time
	if s.clock != nil {
		createdAt = s.clock.Now()
	}
	s.pending = append(s.pending, pendingEntry{
		offset:    chunk.offset,
		block:     chunk.block,
		createdAt: createdAt,
	})
	s.pendingSeq.Add(1)
	return true, pushed
}

func (s *BufferedFileSink) findContiguousLocked(offset int64) int {
	for i := range s.pending {
		if s.pending[i].end() == offset {
			return i
		}
	}
	return -1
}

func (s *BufferedFileSink) moveOverlapsToReadyLocked(start, end int64, skipIdx int) (moved bool, newSkipIdx int) {
	newSkipIdx = -1
	kept := 0
	for i := range s.pending {
		if i != skipIdx && rangesOverlap(start, end, s.pending[i].offset, s.pending[i].end()) {
			s.pushReadyChunkLocked(writeChunk{
				offset: s.pending[i].offset,
				block:  s.pending[i].block,
			})
			moved = true
			continue
		}
		if i == skipIdx {
			newSkipIdx = kept
		}
		if kept != i {
			s.pending[kept] = s.pending[i]
		}
		kept++
	}
	if kept < len(s.pending) {
		clear(s.pending[kept:])
		s.pending = s.pending[:kept]
	}
	return moved, newSkipIdx
}

func (s *BufferedFileSink) removePendingAtLocked(idx int) writeChunk {
	entry := s.pending[idx]
	copy(s.pending[idx:], s.pending[idx+1:])
	last := len(s.pending) - 1
	s.pending[last] = pendingEntry{}
	s.pending = s.pending[:last]
	return writeChunk{offset: entry.offset, block: entry.block}
}

func (s *BufferedFileSink) moveAllPendingToReadyLocked() bool {
	if len(s.pending) == 0 {
		return false
	}
	for i := range s.pending {
		s.pushReadyChunkLocked(writeChunk{
			offset: s.pending[i].offset,
			block:  s.pending[i].block,
		})
	}
	clear(s.pending)
	s.pending = s.pending[:0]
	return true
}

func (s *BufferedFileSink) pushReadyChunkLocked(chunk writeChunk) {
	s.ready.push(writeMsg{chunk: chunk})
	s.readyChunks++
	s.readyCount.Store(int64(s.readyChunks))
}

func (s *BufferedFileSink) flushAndAwaitBarrier(ctx context.Context) error {
	barrier := make(chan error, 1)
	s.mu.Lock()
	if s.closed.Load() || s.writeErr != nil {
		err := s.closedOrWriteErrLocked()
		s.mu.Unlock()
		return err
	}
	s.moveAllPendingToReadyLocked()
	s.ready.push(writeMsg{barrier: barrier})
	s.mu.Unlock()
	s.signalWriter()

	select {
	case err := <-barrier:
		return err
	case <-s.abortCh:
		return s.closedOrWriteErr()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *BufferedFileSink) syncFile() error {
	if err := s.file.Sync(); err != nil {
		if errors.Is(err, fs.ErrClosed) || s.closed.Load() {
			return ports.ErrSinkClosed
		}
		return err
	}
	return nil
}

func (s *BufferedFileSink) stickyWriteErr() error {
	if !s.hasWriteErr.Load() {
		return nil
	}
	s.mu.Lock()
	err := s.writeErr
	s.mu.Unlock()
	return err
}

func (s *BufferedFileSink) signalAbort() {
	s.abortOnce.Do(func() {
		close(s.abortCh)
	})
}

func (s *BufferedFileSink) closedOrWriteErr() error {
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if err := s.stickyWriteErr(); err != nil {
		return err
	}
	return ports.ErrSinkClosed
}

func (s *BufferedFileSink) closedOrWriteErrLocked() error {
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	if s.writeErr != nil {
		return s.writeErr
	}
	return ports.ErrSinkClosed
}

func (s *BufferedFileSink) signalWriter() {
	select {
	case s.writerWakeCh <- struct{}{}:
	default:
	}
}

func (s *BufferedFileSink) triggerFlush() {
	select {
	case s.flushNowCh <- struct{}{}:
	default:
	}
}

func (s *BufferedFileSink) notifyPendingAdded() {
	if s.clock == nil || s.flushTimeout <= 0 {
		return
	}
	select {
	case s.pendingAddedCh <- struct{}{}:
	default:
	}
}

func (s *BufferedFileSink) broadcastQueueSpaceLocked() {
	close(s.queueSpaceCh)
	s.queueSpaceCh = make(chan struct{})
}

func (s *BufferedFileSink) releaseBlock(blk *Block) {
	if blk == nil {
		return
	}
	s.pool.Put(blk)
	s.budget.Release(int64(s.blockSize))
}

func (s *BufferedFileSink) releaseAllRemainingBuffers() {
	s.mu.Lock()
	pending := s.pending
	s.pending = nil
	drained := s.drainReadyQueueLocked()
	s.mu.Unlock()

	for i := range pending {
		s.releaseBlock(pending[i].block)
	}
	for i := range drained {
		if drained[i].chunk.block != nil {
			s.releaseBlock(drained[i].chunk.block)
		}
		if drained[i].barrier != nil {
			drained[i].barrier <- ports.ErrSinkClosed
		}
	}
}

func (s *BufferedFileSink) drainReadyQueueLocked() []writeMsg {
	if s.ready.len() == 0 {
		return nil
	}
	out := make([]writeMsg, 0, s.ready.len())
	for {
		msg, ok := s.ready.pop()
		if !ok {
			break
		}
		out = append(out, msg)
	}
	s.readyChunks = 0
	s.readyCount.Store(0)
	s.broadcastQueueSpaceLocked()
	return out
}
