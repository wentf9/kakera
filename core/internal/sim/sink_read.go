package sim

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"

	"github.com/wentf9/kakera/core/ports"
)

func (s *SimDiskSink) Flush(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	return s.awaitQueueDrain(ctx)
}

func (s *SimDiskSink) ReadAt(ctx context.Context, dst []byte, off int64) (int, error) {
	if s == nil || ctx == nil {
		return 0, ports.ErrInvalidArgument
	}
	if off < 0 {
		return 0, fmt.Errorf("%w: negative read offset %d", ports.ErrInvalidArgument, off)
	}
	if int64(len(dst)) > math.MaxInt64-off {
		return 0, fmt.Errorf("%w: read offset %d + length %d overflows int64", ports.ErrInvalidArgument, off, len(dst))
	}
	if err := s.awaitQueueDrain(ctx); err != nil {
		return 0, err
	}
	if len(dst) == 0 {
		return 0, nil
	}
	n, err := s.file.ReadAt(dst, off)
	if err != nil && (errors.Is(err, fs.ErrClosed) || s.isClosedOrCrashed()) {
		return n, ports.ErrSinkClosed
	}
	return n, err
}

func (s *SimDiskSink) Size(ctx context.Context) (int64, error) {
	if s == nil || ctx == nil {
		return 0, ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := s.checkWritable(); err != nil {
		return 0, err
	}
	sz, err := s.file.Size()
	if err != nil {
		if errors.Is(err, fs.ErrClosed) || s.isClosedOrCrashed() {
			return 0, ports.ErrSinkClosed
		}
		return 0, err
	}
	s.mu.Lock()
	maxEnd := s.maxSubmittedEnd
	s.mu.Unlock()
	return max(sz, maxEnd), nil
}

func (s *SimDiskSink) awaitQueueDrain(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		if s.closed || s.crashed {
			s.mu.Unlock()
			return ports.ErrSinkClosed
		}
		if s.writeErr != nil {
			err := s.writeErr
			s.mu.Unlock()
			return err
		}
		if len(s.queue) == 0 && !s.writing {
			s.mu.Unlock()
			return nil
		}
		ch := s.drainCh
		s.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.doneCh:
			return ports.ErrSinkClosed
		}
	}
}
