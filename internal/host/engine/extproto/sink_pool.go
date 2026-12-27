package extproto

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/ports"
)

type pooledSinkEntry struct {
	sink     ports.DiskSink
	refCount int
	opening  bool
	closing  bool
	readyCh  chan struct{}
	closedCh chan struct{}
}

type fileSinkPool struct {
	sess     *Session
	files    []transferFileItem
	syncBusy atomic.Bool

	mu        sync.Mutex
	finalized bool
	sinks     map[int]*pooledSinkEntry
	opened    []bool
	flushed   []ackRangeTracker
	durable   []ackRangeTracker
}

func newFileSinkPool(sess *Session, files []transferFileItem) *fileSinkPool {
	flushed := make([]ackRangeTracker, len(files))
	durable := make([]ackRangeTracker, len(files))
	for i, f := range files {
		if len(f.InitialCovered) > 0 {
			flushed[i].resetRanges(f.InitialCovered)
			durable[i].resetRanges(f.InitialCovered)
		}
	}
	return &fileSinkPool{
		sess:    sess,
		files:   files,
		sinks:   make(map[int]*pooledSinkEntry),
		opened:  make([]bool, len(files)),
		flushed: flushed,
		durable: durable,
	}
}

func (p *fileSinkPool) openCount() int {
	p.mu.Lock()
	n := len(p.sinks)
	p.mu.Unlock()
	return n
}

func (p *fileSinkPool) acquire(ctx context.Context, fileIdx int) (ports.DiskSink, error) {
	if fileIdx < 0 || fileIdx >= len(p.files) {
		return nil, fmt.Errorf("%w: file index %d out of range", ports.ErrInvalidArgument, fileIdx)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sink, waitCh, placeholder, prealloc, err := p.tryAcquireOrReserve(fileIdx)
		if err != nil {
			return nil, err
		}
		if sink != nil {
			return sink, nil
		}
		if waitCh != nil {
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return p.openReservedSink(ctx, fileIdx, placeholder, prealloc)
	}
}

func (p *fileSinkPool) tryAcquireOrReserve(
	fileIdx int,
) (sink ports.DiskSink, waitCh <-chan struct{}, placeholder *pooledSinkEntry, prealloc bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finalized {
		return nil, nil, nil, false, ports.ErrSinkClosed
	}
	if e := p.sinks[fileIdx]; e != nil {
		if e.opening {
			return nil, e.readyCh, nil, false, nil
		}
		if e.closing {
			return nil, e.closedCh, nil, false, nil
		}
		e.refCount++
		return e.sink, nil, nil, false, nil
	}
	placeholder = &pooledSinkEntry{
		opening: true,
		readyCh: make(chan struct{}),
	}
	p.sinks[fileIdx] = placeholder
	f := p.files[fileIdx]
	prealloc = f.Length > 0 && !p.opened[fileIdx] && len(f.InitialCovered) == 0
	return nil, nil, placeholder, prealloc, nil
}

func (p *fileSinkPool) openReservedSink(
	ctx context.Context,
	fileIdx int,
	placeholder *pooledSinkEntry,
	prealloc bool,
) (ports.DiskSink, error) {
	f := p.files[fileIdx]
	sink, openErr := p.sess.base.SinkFactory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         p.sess.workDir,
		Dest:        f.PartDest,
		TotalLength: f.Length,
		Preallocate: prealloc,
		OnAckFlushed: func(offset, length int64) {
			p.onFileAckFlushed(fileIdx, offset, length)
		},
	})

	p.mu.Lock()
	if openErr != nil {
		delete(p.sinks, fileIdx)
		close(placeholder.readyCh)
		p.mu.Unlock()
		return nil, openErr
	}
	if p.finalized {
		delete(p.sinks, fileIdx)
		close(placeholder.readyCh)
		p.mu.Unlock()
		_ = sink.Close()
		return nil, ports.ErrSinkClosed
	}
	p.opened[fileIdx] = true
	placeholder.sink = sink
	placeholder.opening = false
	placeholder.refCount = 1
	close(placeholder.readyCh)
	p.mu.Unlock()
	return sink, nil
}

func (p *fileSinkPool) release(ctx context.Context, fileIdx int, _ bool) error {
	p.mu.Lock()
	e := p.sinks[fileIdx]
	if e == nil || e.opening || e.closing {
		p.mu.Unlock()
		return nil
	}
	e.refCount--
	if e.refCount > 0 {
		p.mu.Unlock()
		return nil
	}
	if ctx.Err() != nil && p.sess != nil && p.sess.pauseRequested.Load() {
		p.mu.Unlock()
		return nil
	}
	e.closing = true
	e.closedCh = make(chan struct{})
	sink := e.sink
	p.mu.Unlock()

	err := p.flushAndCloseEntry(ctx, fileIdx, sink, ctx.Err() == nil)

	p.mu.Lock()
	delete(p.sinks, fileIdx)
	close(e.closedCh)
	p.mu.Unlock()
	return err
}

func (p *fileSinkPool) flushAndCloseEntry(ctx context.Context, fileIdx int, sink ports.DiskSink, flush bool) error {
	var errs []error
	if flush {
		flushErr := sink.FlushAndSync(ctx)
		if flushErr != nil && ctx.Err() != nil && p.sess != nil && p.sess.pauseRequested.Load() {
			retryCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
			defer cancel()
			flushErr = sink.FlushAndSync(retryCtx)
		}
		if flushErr != nil {
			if !errors.Is(flushErr, ports.ErrSinkClosed) {
				errs = append(errs, flushErr)
			}
		} else {
			p.commitFileDurable(fileIdx, nil)
		}
	}
	if err := sink.Close(); err != nil && !errors.Is(err, ports.ErrSinkClosed) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (p *fileSinkPool) onFileAckFlushed(fileIdx int, localOff, length int64) {
	if fileIdx < 0 || fileIdx >= len(p.files) || localOff < 0 || length <= 0 {
		return
	}
	f := p.files[fileIdx]
	end := localOff + length
	if f.Length >= 0 {
		if localOff >= f.Length {
			return
		}
		if end > f.Length {
			end = f.Length
		}
	}
	clampedLen := end - localOff
	if clampedLen <= 0 {
		return
	}
	p.mu.Lock()
	p.flushed[fileIdx].addFlushed(localOff, clampedLen)
	p.mu.Unlock()
	p.sess.recordFlushedVirtual(f.VirtualStart+localOff, clampedLen)
}

func (p *fileSinkPool) commitFileDurable(fileIdx int, preLocal []interval.Range) {
	if fileIdx < 0 || fileIdx >= len(p.files) {
		return
	}
	p.mu.Lock()
	ranges := preLocal
	if ranges == nil {
		ranges = slices.Clone(p.flushed[fileIdx].ranges)
	}
	p.durable[fileIdx].addRanges(ranges)
	p.mu.Unlock()

	if len(ranges) == 0 {
		return
	}
	f := p.files[fileIdx]
	virtualRanges := make([]interval.Range, 0, len(ranges))
	for _, r := range ranges {
		start := r.Start
		end := r.End
		if f.Length >= 0 {
			if start >= f.Length {
				continue
			}
			if end > f.Length {
				end = f.Length
			}
		}
		if end > start {
			virtualRanges = append(virtualRanges, interval.Range{
				Start: f.VirtualStart + start,
				End:   f.VirtualStart + end,
			})
		}
	}
	p.sess.commitDurableRanges(virtualRanges)
}

type dirtySyncTarget struct {
	fileIdx  int
	sink     ports.DiskSink
	preLocal []interval.Range
}

func (p *fileSinkPool) maybeSyncDirty(ctx context.Context) error {
	now := p.sess.base.Clock.Now()
	if now.Sub(p.sess.lastSyncAtSnapshot()) < defaultCheckpointSyncInterval {
		return nil
	}
	if !p.syncBusy.CompareAndSwap(false, true) {
		return nil
	}
	defer p.syncBusy.Store(false)
	return p.syncDirty(ctx)
}

func (p *fileSinkPool) syncDirty(ctx context.Context) error {
	p.mu.Lock()
	var targets []dirtySyncTarget
	for fileIdx, e := range p.sinks {
		if e == nil || e.opening || e.closing || e.sink == nil {
			continue
		}
		if p.flushed[fileIdx].totalCovered() <= p.durable[fileIdx].totalCovered() {
			continue
		}
		targets = append(targets, dirtySyncTarget{
			fileIdx:  fileIdx,
			sink:     e.sink,
			preLocal: slices.Clone(p.flushed[fileIdx].ranges),
		})
	}
	p.mu.Unlock()

	for _, t := range targets {
		if err := t.sink.Sync(ctx); err != nil {
			if errors.Is(err, ports.ErrSinkClosed) {
				continue
			}
			return err
		}
		p.commitFileDurable(t.fileIdx, t.preLocal)
	}
	p.sess.setLastSyncAt(p.sess.base.Clock.Now())
	return nil
}

func (p *fileSinkPool) finalizeAll(ctx context.Context, flush bool) error {
	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	flushCtx := waitCtx
	var cancel context.CancelFunc
	if flush && waitCtx.Err() != nil {
		flushCtx, cancel = context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()
		waitCtx = flushCtx
	}

	var errs []error
	for {
		waitCh, batch := p.claimFinalizeBatch()
		if len(batch) > 0 {
			for _, item := range batch {
				if err := p.flushAndCloseEntry(flushCtx, item.fileIdx, item.entry.sink, flush); err != nil {
					errs = append(errs, err)
				}
				p.mu.Lock()
				delete(p.sinks, item.fileIdx)
				close(item.entry.closedCh)
				p.mu.Unlock()
			}
			continue
		}
		if waitCh == nil {
			return errors.Join(errs...)
		}
		select {
		case <-waitCh:
		case <-waitCtx.Done():
			errs = append(errs, waitCtx.Err())
			return errors.Join(errs...)
		}
	}
}

type finalizePoolItem struct {
	fileIdx int
	entry   *pooledSinkEntry
}

func (p *fileSinkPool) claimFinalizeBatch() (<-chan struct{}, []finalizePoolItem) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finalized = true

	var batch []finalizePoolItem
	var pendingWait <-chan struct{}
	for fileIdx, e := range p.sinks {
		if e == nil {
			delete(p.sinks, fileIdx)
			continue
		}
		if e.opening {
			pendingWait = e.readyCh
			continue
		}
		if e.closing {
			pendingWait = e.closedCh
			continue
		}
		e.closing = true
		e.closedCh = make(chan struct{})
		batch = append(batch, finalizePoolItem{fileIdx: fileIdx, entry: e})
	}
	if len(batch) > 0 {
		return nil, batch
	}
	return pendingWait, nil
}
