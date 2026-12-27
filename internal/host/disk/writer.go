package disk

import (
	"context"
	"io"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

type readyRing struct {
	buf  []writeMsg
	head int
	size int
}

func newReadyRing(initialCap int) readyRing {
	if initialCap < minQueueDepth {
		initialCap = minQueueDepth
	}
	return readyRing{buf: make([]writeMsg, initialCap)}
}

func (r *readyRing) len() int {
	return r.size
}

func (r *readyRing) push(msg writeMsg) {
	if r.size == len(r.buf) {
		r.grow()
	}
	tail := (r.head + r.size) % len(r.buf)
	r.buf[tail] = msg
	r.size++
}

func (r *readyRing) pop() (writeMsg, bool) {
	if r.size == 0 {
		return writeMsg{}, false
	}
	msg := r.buf[r.head]
	r.buf[r.head] = writeMsg{}
	r.head = (r.head + 1) % len(r.buf)
	r.size--
	if r.size == 0 {
		r.head = 0
	}
	return msg, true
}

func (r *readyRing) grow() {
	newCap := max(len(r.buf)*2, minQueueDepth)
	next := make([]writeMsg, newCap)
	if r.size > 0 {
		first := min(r.size, len(r.buf)-r.head)
		copy(next, r.buf[r.head:r.head+first])
		if first < r.size {
			copy(next[first:], r.buf[:r.size-first])
		}
	}
	r.buf = next
	r.head = 0
}

func (r *readyRing) hasOverlap(start, end int64) bool {
	for i := range r.size {
		msg := r.buf[(r.head+i)%len(r.buf)]
		if msg.chunk.block == nil {
			continue
		}
		cStart := msg.chunk.offset
		cEnd := cStart + int64(msg.chunk.block.Len())
		if rangesOverlap(start, end, cStart, cEnd) {
			return true
		}
	}
	return false
}

type writerTimerState struct {
	timer  ports.Timer
	ch     <-chan time.Time
	active bool
}

func (t *writerTimerState) stop() {
	if t.timer != nil {
		t.timer.Stop()
	}
	t.active = false
	t.ch = nil
}

func (s *BufferedFileSink) writerLoop(ctx context.Context) error {
	var ts writerTimerState
	defer ts.stop()

	for {
		if ctx.Err() != nil {
			return nil
		}
		s.pollWriterSignals(ctx, &ts)
		if msg, ok := s.popNextReady(); ok {
			s.handleWriteMsg(msg)
			if msg.barrier != nil {
				_ = s.reconcileFlushTimer(ctx, &ts)
			}
			continue
		}
		if s.reconcileFlushTimer(ctx, &ts) {
			continue
		}
		if !s.waitWriterEvent(ctx, &ts) {
			return nil
		}
	}
}

func (s *BufferedFileSink) pollWriterSignals(ctx context.Context, ts *writerTimerState) {
	select {
	case <-s.flushNowCh:
		s.moveAllPendingToReady()
		_ = s.reconcileFlushTimer(ctx, ts)
	default:
	}
	if ts.active {
		select {
		case <-ts.ch:
			ts.active = false
			ts.ch = nil
			_ = s.moveExpiredPendingToReady()
			_ = s.reconcileFlushTimer(ctx, ts)
		default:
		}
	} else if s.clock != nil && s.flushTimeout > 0 {
		select {
		case <-s.pendingAddedCh:
			_ = s.reconcileFlushTimer(ctx, ts)
		default:
		}
	}
}

func (s *BufferedFileSink) waitWriterEvent(ctx context.Context, ts *writerTimerState) bool {
	select {
	case <-ctx.Done():
		return false
	case <-s.writerWakeCh:
		return true
	case <-s.flushNowCh:
		s.moveAllPendingToReady()
		_ = s.reconcileFlushTimer(ctx, ts)
		return true
	case <-s.pendingAddedCh:
		_ = s.reconcileFlushTimer(ctx, ts)
		return true
	case <-ts.ch:
		ts.active = false
		ts.ch = nil
		_ = s.moveExpiredPendingToReady()
		_ = s.reconcileFlushTimer(ctx, ts)
		return true
	}
}

func (s *BufferedFileSink) popNextReady() (writeMsg, bool) {
	s.mu.Lock()
	msg, ok := s.ready.pop()
	if !ok {
		s.mu.Unlock()
		return writeMsg{}, false
	}
	if msg.chunk.block != nil {
		wasFull := s.readyChunks >= s.queueDepth
		s.readyChunks--
		s.readyCount.Store(int64(s.readyChunks))
		if wasFull && s.readyChunks < s.queueDepth {
			s.broadcastQueueSpaceLocked()
		}
		s.activeWriteValid = true
		s.activeWriteStart = msg.chunk.offset
		s.activeWriteEnd = msg.chunk.offset + int64(msg.chunk.block.Len())
	}
	s.mu.Unlock()
	return msg, true
}

func (s *BufferedFileSink) clearActiveWrite() {
	s.mu.Lock()
	s.activeWriteValid = false
	s.mu.Unlock()
}

func (s *BufferedFileSink) handleWriteMsg(msg writeMsg) {
	if msg.barrier != nil {
		if s.closed.Load() {
			msg.barrier <- ports.ErrSinkClosed
			return
		}
		msg.barrier <- s.stickyWriteErr()
		return
	}
	if msg.chunk.block == nil {
		return
	}
	defer s.clearActiveWrite()
	if s.closed.Load() {
		s.releaseBlock(msg.chunk.block)
		return
	}
	s.executeWriteChunk(msg.chunk)
}

func (s *BufferedFileSink) executeWriteChunk(chunk writeChunk) {
	if chunk.block == nil {
		return
	}
	if s.stickyWriteErr() != nil {
		s.releaseBlock(chunk.block)
		return
	}
	payload := chunk.block.Bytes()
	dataLen := len(payload)
	if dataLen == 0 {
		s.releaseBlock(chunk.block)
		return
	}
	var start time.Time
	if s.clock != nil {
		start = s.clock.Now()
	} else {
		start = time.Now()
	}
	n, err := s.file.WriteAt(payload, chunk.offset)
	var dur time.Duration
	if s.clock != nil {
		dur = s.clock.Since(start)
	} else {
		dur = time.Since(start)
	}
	// Release block and budget before OnAckFlushed so memory is reclaimed immediately and callbacks that acquire budget cannot self-deadlock.
	s.releaseBlock(chunk.block)
	if err == nil && n != dataLen {
		err = io.ErrShortWrite
	}
	if s.factory != nil {
		s.factory.metrics.observeWrite(dur, n, err != nil)
	}
	if err != nil {
		s.recordWriteError(err)
		return
	}
	if s.onAckFlushed != nil && !s.closed.Load() {
		s.onAckFlushed(chunk.offset, int64(dataLen))
	}
}

func (s *BufferedFileSink) recordWriteError(err error) {
	s.mu.Lock()
	if s.writeErr == nil {
		s.writeErr = err
		s.hasWriteErr.Store(true)
	}
	stickyErr := s.writeErr
	pending := s.pending
	s.pending = nil
	drained := s.drainReadyQueueLocked()
	s.mu.Unlock()

	s.signalAbort()
	for i := range pending {
		s.releaseBlock(pending[i].block)
	}
	for i := range drained {
		if drained[i].chunk.block != nil {
			s.releaseBlock(drained[i].chunk.block)
		}
		if drained[i].barrier != nil {
			drained[i].barrier <- stickyErr
		}
	}
}

func (s *BufferedFileSink) moveAllPendingToReady() {
	s.mu.Lock()
	if s.closed.Load() || s.writeErr != nil {
		s.mu.Unlock()
		return
	}
	s.moveAllPendingToReadyLocked()
	s.mu.Unlock()
}

func (s *BufferedFileSink) moveExpiredPendingToReady() bool {
	if s.clock == nil || s.flushTimeout <= 0 {
		return false
	}
	s.mu.Lock()
	if s.closed.Load() || s.writeErr != nil || len(s.pending) == 0 {
		s.mu.Unlock()
		return false
	}
	now := s.clock.Now()
	moved := false
	kept := 0
	for i := range s.pending {
		if now.Sub(s.pending[i].createdAt) >= s.flushTimeout {
			s.pushReadyChunkLocked(writeChunk{
				offset: s.pending[i].offset,
				block:  s.pending[i].block,
			})
			moved = true
			continue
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
	s.mu.Unlock()
	return moved
}

func (s *BufferedFileSink) reconcileFlushTimer(ctx context.Context, ts *writerTimerState) bool {
	if s.clock == nil || s.flushTimeout <= 0 {
		return false
	}
	movedAny := false
	for {
		select {
		case <-ctx.Done():
			return movedAny
		default:
		}
		if s.closed.Load() {
			return movedAny
		}
		oldest, ok := s.oldestPendingCreatedAt()
		if !ok {
			if ts.active && ts.timer != nil {
				ts.timer.Stop()
				ts.active = false
				ts.ch = nil
			}
			return movedAny
		}
		if ts.active {
			return movedAny
		}
		elapsed := max(s.clock.Since(oldest), 0)
		wait := s.flushTimeout - elapsed
		if wait <= 0 {
			if s.moveExpiredPendingToReady() {
				movedAny = true
			}
			continue
		}
		if ts.timer == nil {
			ts.timer = s.clock.NewTimer(wait)
		} else {
			ts.timer.Reset(wait)
		}
		ts.ch = ts.timer.C()
		ts.active = true
		return movedAny
	}
}

func (s *BufferedFileSink) oldestPendingCreatedAt() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return time.Time{}, false
	}
	return s.pending[0].createdAt, true
}
