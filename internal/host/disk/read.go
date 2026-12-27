package disk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"

	"github.com/wentf9/kakera/core/ports"
)

func (s *BufferedFileSink) Flush(ctx context.Context) error {
	if err := s.checkBasicOpArgs(ctx); err != nil {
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
	return s.flushAndAwaitBarrier(ctx)
}

func (s *BufferedFileSink) ReadAt(ctx context.Context, dst []byte, off int64) (int, error) {
	if err := s.checkBasicOpArgs(ctx); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative read offset %d", ports.ErrInvalidArgument, off)
	}
	if int64(len(dst)) > math.MaxInt64-off {
		return 0, fmt.Errorf("%w: read offset %d + length %d overflows int64", ports.ErrInvalidArgument, off, len(dst))
	}

	s.opMu.RLock()
	defer s.opMu.RUnlock()
	if s.closed.Load() {
		return 0, ports.ErrSinkClosed
	}
	if err := s.stickyWriteErr(); err != nil {
		return 0, err
	}
	if len(dst) == 0 {
		return 0, nil
	}
	if err := s.flushOverlappingForRead(ctx, off, off+int64(len(dst))); err != nil {
		return 0, err
	}
	n, err := s.file.ReadAt(dst, off)
	if err != nil && (errors.Is(err, fs.ErrClosed) || s.closed.Load()) {
		return n, ports.ErrSinkClosed
	}
	return n, err
}

func (s *BufferedFileSink) Size(ctx context.Context) (int64, error) {
	if err := s.checkBasicOpArgs(ctx); err != nil {
		return 0, err
	}

	s.opMu.RLock()
	defer s.opMu.RUnlock()
	if s.closed.Load() {
		return 0, ports.ErrSinkClosed
	}
	if err := s.stickyWriteErr(); err != nil {
		return 0, err
	}
	sz, err := s.file.Size()
	if err != nil {
		if errors.Is(err, fs.ErrClosed) || s.closed.Load() {
			return 0, ports.ErrSinkClosed
		}
		return 0, err
	}
	s.mu.Lock()
	maxEnd := s.maxSubmittedEnd
	s.mu.Unlock()
	return max(sz, maxEnd), nil
}

func (s *BufferedFileSink) checkBasicOpArgs(ctx context.Context) error {
	if !s.IsValid() {
		return fmt.Errorf("%w: disk sink is not initialized", ports.ErrInvalidArgument)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ports.ErrInvalidArgument)
	}
	if s.closed.Load() {
		return ports.ErrSinkClosed
	}
	return ctx.Err()
}

func (s *BufferedFileSink) flushOverlappingForRead(ctx context.Context, start, end int64) error {
	s.mu.Lock()
	if s.closed.Load() || s.writeErr != nil {
		err := s.closedOrWriteErrLocked()
		s.mu.Unlock()
		return err
	}
	moved, _ := s.moveOverlapsToReadyLocked(start, end, -1)
	needBarrier := moved ||
		(s.activeWriteValid && rangesOverlap(start, end, s.activeWriteStart, s.activeWriteEnd)) ||
		s.ready.hasOverlap(start, end)
	if !needBarrier {
		s.mu.Unlock()
		return nil
	}
	barrier := make(chan error, 1)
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
