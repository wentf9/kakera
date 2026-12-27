package sim

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.DiskSink         = (*SimDiskSink)(nil)
	_ ports.ReadableDiskSink = (*SimDiskSink)(nil)
	_ ports.DiskSinkFactory  = (*SimDiskSinkFactory)(nil)
)

const (
	MiB int64 = 1 << 20

	defaultSimBufferBudgetBytes int64 = 64 * MiB
)

type SinkOp uint8

const (
	SinkOpOpen SinkOp = iota + 1
	SinkOpWrite
	SinkOpSync
)

type SinkFaultHook func(op SinkOp, offset, length int64) error

type SinkDelayHook func(offset, length int64) time.Duration

type SimBufferBudget struct {
	limit    int64
	mu       sync.Mutex
	current  int64
	peak     int64
	notifyCh chan struct{}
}

func NewSimBufferBudget(limitBytes int64) *SimBufferBudget {
	if limitBytes <= 0 {
		limitBytes = defaultSimBufferBudgetBytes
	}
	return &SimBufferBudget{
		limit:    limitBytes,
		notifyCh: make(chan struct{}),
	}
}

func (b *SimBufferBudget) Limit() int64 {
	if b == nil {
		return 0
	}
	return b.limit
}

func (b *SimBufferBudget) CurrentBufferedBytes() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current
}

func (b *SimBufferBudget) PeakBufferedBytes() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.peak
}

func (b *SimBufferBudget) ResetPeak() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.peak = b.current
	b.mu.Unlock()
}

func (b *SimBufferBudget) Acquire(ctx context.Context, n int64) error {
	return b.acquireUntil(ctx, nil, n)
}

func (b *SimBufferBudget) acquireUntil(ctx context.Context, closedCh <-chan struct{}, n int64) error {
	if b == nil || ctx == nil || n < 0 {
		return ports.ErrInvalidArgument
	}
	if n == 0 {
		return ctx.Err()
	}
	if n > b.limit {
		return fmt.Errorf("%w: chunk size %d exceeds budget limit %d", ports.ErrInvalidArgument, n, b.limit)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-closedCh:
			return ports.ErrSinkClosed
		default:
		}
		b.mu.Lock()
		if b.current+n <= b.limit {
			b.current += n
			if b.current > b.peak {
				b.peak = b.current
			}
			b.mu.Unlock()
			return nil
		}
		ch := b.notifyCh
		b.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-closedCh:
			return ports.ErrSinkClosed
		}
	}
}

func (b *SimBufferBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	b.current -= n
	if b.current < 0 {
		b.current = 0
	}
	close(b.notifyCh)
	b.notifyCh = make(chan struct{})
	b.mu.Unlock()
}

type SimDiskSinkOptions struct {
	Budget          *SimBufferBudget
	Clock           ports.Clock
	Rand            *SeededRand
	WriteLatency    time.Duration
	BytesPerSecond  int64
	OutOfOrderFlush bool
	DelayHook       SinkDelayHook
	FaultHook       SinkFaultHook
}

type SimDiskSinkFactory struct {
	fs     ports.ScopedRootFS
	budget *SimBufferBudget

	mu         sync.Mutex
	opts       SimDiskSinkOptions
	nextSinkID uint64
	sinks      map[*SimDiskSink]struct{}
}

func NewSimDiskSinkFactory(fs ports.ScopedRootFS, opts SimDiskSinkOptions) *SimDiskSinkFactory {
	budget := opts.Budget
	if budget == nil {
		budget = NewSimBufferBudget(defaultSimBufferBudgetBytes)
	}
	opts.Budget = budget
	return &SimDiskSinkFactory{
		fs:     fs,
		budget: budget,
		opts:   opts,
		sinks:  make(map[*SimDiskSink]struct{}),
	}
}

func (f *SimDiskSinkFactory) Budget() *SimBufferBudget {
	if f == nil {
		return nil
	}
	return f.budget
}

func (f *SimDiskSinkFactory) PeakBufferedBytes() int64 {
	return f.budget.PeakBufferedBytes()
}

func (f *SimDiskSinkFactory) CurrentBufferedBytes() int64 {
	return f.budget.CurrentBufferedBytes()
}

func (f *SimDiskSinkFactory) SetWriteLatency(d time.Duration) {
	f.mu.Lock()
	f.opts.WriteLatency = d
	f.mu.Unlock()
}

func (f *SimDiskSinkFactory) SetBytesPerSecond(bps int64) {
	f.mu.Lock()
	f.opts.BytesPerSecond = bps
	f.mu.Unlock()
}

func (f *SimDiskSinkFactory) SetFaultHook(fn SinkFaultHook) {
	f.mu.Lock()
	f.opts.FaultHook = fn
	f.mu.Unlock()
}

func (f *SimDiskSinkFactory) SimulateCrashAll() {
	if f == nil {
		return
	}
	f.mu.Lock()
	active := make([]*SimDiskSink, 0, len(f.sinks))
	for s := range f.sinks {
		active = append(active, s)
	}
	f.mu.Unlock()
	slices.SortFunc(active, func(a, b *SimDiskSink) int {
		return cmp.Compare(a.id, b.id)
	})
	for _, s := range active {
		s.SimulateCrash()
	}
}

func (f *SimDiskSinkFactory) ActiveSinkCount() int {
	if f == nil {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sinks)
}

func (f *SimDiskSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	return f.OpenSimSink(ctx, cfg)
}

func (f *SimDiskSinkFactory) OpenSimSink(ctx context.Context, cfg ports.DiskSinkConfig) (*SimDiskSink, error) {
	if f == nil || f.fs == nil || ctx == nil {
		return nil, ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !cfg.Dir.IsValid() || !cfg.Dest.IsValid() || cfg.TotalLength < task.UnknownLength {
		return nil, ports.ErrInvalidArgument
	}
	f.mu.Lock()
	opts := f.opts
	f.mu.Unlock()
	if opts.FaultHook != nil {
		if err := opts.FaultHook(SinkOpOpen, 0, cfg.TotalLength); err != nil {
			return nil, err
		}
	}
	raf, err := f.fs.OpenRandomAccess(cfg.Dir, cfg.Dest, defaultSimFilePerm)
	if err != nil {
		return nil, err
	}
	if cfg.Preallocate && cfg.TotalLength > 0 {
		if err := raf.Preallocate(cfg.TotalLength); err != nil {
			_ = raf.Close()
			return nil, err
		}
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = raf.Close()
		return nil, err
	}
	sink := &SimDiskSink{
		factory:      f,
		file:         raf,
		budget:       f.budget,
		clock:        opts.Clock,
		rng:          opts.Rand,
		outOfOrder:   opts.OutOfOrderFlush,
		onAckFlushed: cfg.OnAckFlushed,
		nursery:      nursery,
		wakeCh:       make(chan struct{}, 1),
		drainCh:      make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	if err := nursery.Go(sink.writerLoop); err != nil {
		_ = nursery.Close()
		_ = raf.Close()
		return nil, err
	}
	f.mu.Lock()
	f.nextSinkID++
	sink.id = f.nextSinkID
	f.sinks[sink] = struct{}{}
	f.mu.Unlock()
	return sink, nil
}

func (f *SimDiskSinkFactory) unregisterSink(s *SimDiskSink) {
	if f == nil {
		return
	}
	f.mu.Lock()
	delete(f.sinks, s)
	f.mu.Unlock()
}

func (f *SimDiskSinkFactory) snapshotOpts() SimDiskSinkOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opts
}

type sinkChunk struct {
	offset int64
	data   []byte
}

type SimDiskSink struct {
	id           uint64
	factory      *SimDiskSinkFactory
	file         ports.RandomAccessFile
	budget       *SimBufferBudget
	clock        ports.Clock
	rng          *SeededRand
	outOfOrder   bool
	onAckFlushed ports.AckFlushedFunc
	nursery      *conc.Nursery
	wakeCh       chan struct{}
	doneCh       chan struct{}

	mu              sync.Mutex
	queue           []sinkChunk
	writing         bool
	closed          bool
	crashed         bool
	writeErr        error
	drainCh         chan struct{}
	maxSubmittedEnd int64
}

func (s *SimDiskSink) PeakBufferedBytes() int64 {
	if s == nil {
		return 0
	}
	return s.budget.PeakBufferedBytes()
}

func (s *SimDiskSink) CurrentBufferedBytes() int64 {
	if s == nil {
		return 0
	}
	return s.budget.CurrentBufferedBytes()
}

func (s *SimDiskSink) Submit(ctx context.Context, offset int64, data []byte) error {
	if s == nil || ctx == nil || offset < 0 {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkWritable(); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	maxChunk := s.budget.Limit()
	pos := 0
	for pos < len(data) {
		end := min(len(data), pos+int(maxChunk))
		part := data[pos:end]
		if err := s.submitChunk(ctx, offset+int64(pos), part); err != nil {
			return err
		}
		pos = end
	}
	return nil
}

func (s *SimDiskSink) submitChunk(ctx context.Context, offset int64, part []byte) error {
	n := int64(len(part))
	if err := s.budget.acquireUntil(ctx, s.doneCh, n); err != nil {
		return err
	}
	copied := bytes.Clone(part)
	s.mu.Lock()
	if s.closed || s.crashed {
		s.mu.Unlock()
		s.budget.Release(n)
		return ports.ErrSinkClosed
	}
	if s.writeErr != nil {
		err := s.writeErr
		s.mu.Unlock()
		s.budget.Release(n)
		return err
	}
	s.queue = append(s.queue, sinkChunk{offset: offset, data: copied})
	if end := offset + n; end > s.maxSubmittedEnd {
		s.maxSubmittedEnd = end
	}
	s.mu.Unlock()

	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
	return nil
}

func (s *SimDiskSink) Sync(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkWritable(); err != nil {
		return err
	}
	opts := s.factory.snapshotOpts()
	if opts.FaultHook != nil {
		if err := opts.FaultHook(SinkOpSync, 0, 0); err != nil {
			return err
		}
	}
	if err := s.file.Sync(); err != nil {
		if errors.Is(err, fs.ErrClosed) || s.isClosedOrCrashed() {
			return ports.ErrSinkClosed
		}
		return err
	}
	return nil
}

func (s *SimDiskSink) FlushAndSync(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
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
			break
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
	opts := s.factory.snapshotOpts()
	if opts.FaultHook != nil {
		if err := opts.FaultHook(SinkOpSync, 0, 0); err != nil {
			return err
		}
	}
	if err := s.file.Sync(); err != nil {
		if errors.Is(err, fs.ErrClosed) || s.isClosedOrCrashed() {
			return ports.ErrSinkClosed
		}
		return err
	}
	return nil
}

func (s *SimDiskSink) Close() error {
	if s == nil {
		return nil
	}
	return s.shutdown(false)
}

func (s *SimDiskSink) SimulateCrash() {
	if s == nil {
		return
	}
	_ = s.shutdown(true)
}

func (s *SimDiskSink) shutdown(crash bool) error {
	var dropped int64
	alreadyClosed := false
	s.mu.Lock()
	if crash {
		s.crashed = true
	}
	if s.closed {
		alreadyClosed = true
	} else {
		s.closed = true
		close(s.doneCh)
		for _, c := range s.queue {
			dropped += int64(len(c.data))
		}
		s.queue = nil
		s.broadcastDrainLocked()
	}
	s.mu.Unlock()

	if dropped > 0 {
		s.budget.Release(dropped)
	}
	if alreadyClosed {
		return nil
	}
	_ = s.nursery.Close()
	err := s.file.Close()
	s.factory.unregisterSink(s)
	return err
}

func (s *SimDiskSink) checkWritable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.crashed {
		return ports.ErrSinkClosed
	}
	return s.writeErr
}

func (s *SimDiskSink) isClosedOrCrashed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || s.crashed
}

func (s *SimDiskSink) isCrashed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.crashed
}

func (s *SimDiskSink) broadcastDrainLocked() {
	close(s.drainCh)
	s.drainCh = make(chan struct{})
}

func (s *SimDiskSink) writerLoop(runCtx context.Context) error {
	for {
		chunk, err := s.popNextChunk(runCtx)
		if err != nil {
			return nil
		}
		if err := s.processChunk(runCtx, chunk); err != nil {
			return nil
		}
	}
}

func (s *SimDiskSink) popNextChunk(runCtx context.Context) (sinkChunk, error) {
	for {
		s.mu.Lock()
		if s.closed || s.crashed {
			s.writing = false
			s.broadcastDrainLocked()
			s.mu.Unlock()
			return sinkChunk{}, ports.ErrSinkClosed
		}
		if err := runCtx.Err(); err != nil {
			s.writing = false
			s.broadcastDrainLocked()
			s.mu.Unlock()
			return sinkChunk{}, err
		}
		if len(s.queue) > 0 {
			idx := 0
			if s.outOfOrder && s.rng != nil && len(s.queue) > 1 {
				idx = s.rng.IntN(len(s.queue))
			}
			chunk := s.queue[idx]
			copy(s.queue[idx:], s.queue[idx+1:])
			s.queue[len(s.queue)-1] = sinkChunk{}
			s.queue = s.queue[:len(s.queue)-1]
			s.writing = true
			s.mu.Unlock()
			return chunk, nil
		}
		s.writing = false
		s.broadcastDrainLocked()
		s.mu.Unlock()

		select {
		case <-s.wakeCh:
		case <-runCtx.Done():
			return sinkChunk{}, runCtx.Err()
		case <-s.doneCh:
			return sinkChunk{}, ports.ErrSinkClosed
		}
	}
}

func (s *SimDiskSink) processChunk(runCtx context.Context, chunk sinkChunk) error {
	chunkLen := int64(len(chunk.data))
	opts := s.factory.snapshotOpts()
	if delay := computeSinkDelay(opts, chunk.offset, chunkLen); delay > 0 && s.clock != nil {
		if err := s.clock.Sleep(runCtx, delay); err != nil {
			s.budget.Release(chunkLen)
			s.finishWriting(nil)
			return err
		}
	}
	if s.isClosedOrCrashed() {
		s.budget.Release(chunkLen)
		s.finishWriting(nil)
		return ports.ErrSinkClosed
	}
	if opts.FaultHook != nil {
		if err := opts.FaultHook(SinkOpWrite, chunk.offset, chunkLen); err != nil {
			s.budget.Release(chunkLen)
			s.finishWriting(err)
			return err
		}
	}
	n, err := s.file.WriteAt(chunk.data, chunk.offset)
	s.budget.Release(chunkLen)
	if err == nil && n != len(chunk.data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.finishWriting(err)
		return err
	}
	if s.onAckFlushed != nil && !s.isCrashed() {
		s.onAckFlushed(chunk.offset, chunkLen)
	}
	s.finishWriting(nil)
	return nil
}

func (s *SimDiskSink) finishWriting(writeErr error) {
	var dropped int64
	s.mu.Lock()
	if writeErr != nil {
		if s.writeErr == nil {
			s.writeErr = writeErr
		}
		for _, c := range s.queue {
			dropped += int64(len(c.data))
		}
		s.queue = nil
	}
	s.writing = false
	if len(s.queue) == 0 || writeErr != nil {
		s.broadcastDrainLocked()
	}
	s.mu.Unlock()
	if dropped > 0 {
		s.budget.Release(dropped)
	}
}

func computeSinkDelay(opts SimDiskSinkOptions, offset, length int64) time.Duration {
	if opts.DelayHook != nil {
		return opts.DelayHook(offset, length)
	}
	delay := opts.WriteLatency
	if opts.BytesPerSecond > 0 && length > 0 {
		delay += durationForBytesAtRate(length, opts.BytesPerSecond)
	}
	return delay
}
