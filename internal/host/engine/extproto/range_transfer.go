package extproto

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type sliceWriteFunc func(localOff int64, data []byte) error

type sliceWorker interface {
	FetchSlice(ctx context.Context, file *transferFileItem, sl *rangeSlice, write sliceWriteFunc) error
	Close() error
}

type workerFactory func(ctx context.Context, workerID int) (sliceWorker, error)

type singleStreamFallbackFunc func(ctx context.Context) error

func (s *Session) runTransferPlan(
	ctx context.Context,
	plan *transferPlan,
	factory workerFactory,
	fallback singleStreamFallbackFunc,
) error {
	return s.runTransferPlanInternal(ctx, plan, factory, fallback, false)
}

func (s *Session) runTransferPlanInternal(
	ctx context.Context,
	plan *transferPlan,
	factory workerFactory,
	fallback singleStreamFallbackFunc,
	fallbackAttempted bool,
) error {
	if plan == nil || len(plan.Pending) == 0 {
		return nil
	}
	if factory == nil {
		return fmt.Errorf("%w: worker factory is required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	opts := s.currentOptions()
	minSplit := effectiveMinSplitSize(opts)
	maxWorkers := computeWorkerCount(opts, s.base.MaxWorkersCap)
	numWorkers := computeUsefulWorkers(plan, minSplit, maxWorkers)

	specs := make([]rangeFileSpec, len(plan.Files))
	for i, f := range plan.Files {
		specs[i] = rangeFileSpec{
			fileIdx:      i,
			length:       f.Length,
			acceptRanges: f.AcceptRanges,
		}
	}

	sched := newExtRangeScheduler(specs, plan.Pending, numWorkers, minSplit)
	defer sched.close()

	pool := newFileSinkPool(s, plan.Files)
	s.sinkMu.Lock()
	s.sinkPool = pool
	s.sinkClosed = false
	s.sinkMu.Unlock()

	dlCtx, dlCancel := context.WithCancel(ctx)
	defer dlCancel()

	nursery, err := conc.NewNursery(dlCtx)
	if err != nil {
		return err
	}

	var rangeFallback atomic.Bool
	for workerID := range numWorkers {
		wid := workerID
		if spawnErr := nursery.Go(func(wCtx context.Context) error {
			return s.runSliceWorkerLoop(wCtx, dlCancel, wid, plan, sched, pool, factory, fallbackAttempted, &rangeFallback)
		}); spawnErr != nil {
			sched.fail(spawnErr)
			dlCancel()
			_ = nursery.Close()
			return spawnErr
		}
	}

	waitErr := nursery.Wait()
	if rangeFallback.Load() && ctx.Err() == nil && !s.stopped.Load() {
		if !plan.Recursive && len(plan.Files) == 1 {
			return s.handleSingleFileRangeFallback(ctx, plan, factory, fallback, fallbackAttempted)
		}
		return s.handleRecursiveRangeFallback(ctx, plan, factory)
	}
	if waitErr != nil {
		if ctx.Err() != nil || s.stopped.Load() {
			return ctx.Err()
		}
		return waitErr
	}
	return ctx.Err()
}

func (s *Session) handleSingleFileRangeFallback(
	ctx context.Context,
	plan *transferPlan,
	factory workerFactory,
	fallback singleStreamFallbackFunc,
	fallbackAttempted bool,
) error {
	if err := s.finalizeSink(ctx, false); err != nil {
		return err
	}
	f := plan.Files[0]
	s.sinkMu.Lock()
	s.targetDest = f.RelPath
	s.partDest = f.PartDest
	s.sinkMu.Unlock()

	meta := remoteResource{
		SuggestedName: f.RelPath.Base(),
		TotalLength:   f.Length,
		ETag:          f.ETag,
		LastModified:  f.LastModified,
		AcceptRanges:  false,
	}
	if err := s.resetTransferToZero(ctx, meta); err != nil {
		return err
	}
	if fallback != nil {
		return fallback(ctx)
	}
	if fallbackAttempted || f.Length <= 0 {
		return wrapRedactedErr(ports.ErrUnsupportedRange, "remote rejected byte ranges", errRangeNotSupported)
	}
	// Close the single sink opened by resetTransferToZero before re-entering pooled single-worker mode.
	if err := s.finalizeSink(ctx, false); err != nil {
		return err
	}
	f.AcceptRanges = false
	f.InitialCovered = nil
	retryPlan := &transferPlan{
		Name:          plan.Name,
		TotalLength:   f.Length,
		ETag:          f.ETag,
		LastModified:  f.LastModified,
		AcceptRanges:  false,
		ResetProgress: true,
		Recursive:     false,
		Files:         []transferFileItem{f},
		Pending:       []filePendingRange{{fileIdx: 0, r: interval.Range{Start: 0, End: f.Length}}},
	}
	return s.runTransferPlanInternal(ctx, retryPlan, factory, nil, true)
}

func (s *Session) handleRecursiveRangeFallback(
	ctx context.Context,
	plan *transferPlan,
	factory workerFactory,
) error {
	if err := s.finalizeSink(ctx, false); err != nil {
		return err
	}
	updatedFiles, retainedDurable, retryPending, taskFiles, err := s.rebuildNonRangeRecursivePlan(plan)
	if err != nil {
		return err
	}

	s.progMu.Lock()
	s.acceptRanges = false
	s.flushed.resetRanges(retainedDurable)
	s.durable.resetRanges(retainedDurable)
	s.lastAckBytes = s.flushed.totalCovered()
	now := s.base.Clock.Now()
	s.lastSampleAt = now
	s.lastSyncAt = now
	s.progMu.Unlock()

	resolved := ports.ResolvedMetadata{
		Name:          plan.Name,
		TotalLength:   plan.TotalLength,
		ETag:          plan.ETag,
		AcceptRanges:  false,
		ResetProgress: true,
		Files:         taskFiles,
	}
	if err := s.cb.OnMetadataResolved(ctx, resolved); err != nil {
		return err
	}
	if len(retainedDurable) > 0 {
		s.emitProgress(true, false)
	}
	if len(retryPending) == 0 {
		return nil
	}

	retryPlan := &transferPlan{
		Name:          plan.Name,
		TotalLength:   plan.TotalLength,
		ETag:          plan.ETag,
		AcceptRanges:  false,
		ResetProgress: true,
		Recursive:     true,
		Files:         updatedFiles,
		Pending:       retryPending,
	}
	return s.runTransferPlanInternal(ctx, retryPlan, factory, nil, true)
}

func (s *Session) rebuildNonRangeRecursivePlan(
	plan *transferPlan,
) (
	updatedFiles []transferFileItem,
	retainedDurable []interval.Range,
	retryPending []filePendingRange,
	taskFiles []task.TaskFile,
	err error,
) {
	updatedFiles = slices.Clone(plan.Files)
	taskFiles = make([]task.TaskFile, len(updatedFiles))
	var toRemove []int

	s.progMu.Lock()
	for i := range updatedFiles {
		f := &updatedFiles[i]
		if !f.Selected {
			taskFiles[i] = task.TaskFile{Index: f.Index, RelPath: f.RelPath, Length: f.Length, Selected: false}
			continue
		}
		if f.Length == 0 {
			f.AcceptRanges = false
			f.AlreadyDone = true
			taskFiles[i] = task.TaskFile{Index: f.Index, RelPath: f.RelPath, Length: 0, Selected: true}
			continue
		}
		covered := s.durable.coveredInRange(f.VirtualStart, f.VirtualStart+f.Length)
		if covered == f.Length {
			f.AcceptRanges = false
			f.AlreadyDone = true
			f.InitialCovered = []interval.Range{{Start: 0, End: f.Length}}
			retainedDurable = append(retainedDurable, interval.Range{Start: f.VirtualStart, End: f.VirtualStart + f.Length})
			taskFiles[i] = task.TaskFile{Index: f.Index, RelPath: f.RelPath, Length: f.Length, CompletedLength: f.Length, Selected: true}
			continue
		}
		f.AcceptRanges = false
		f.AlreadyDone = false
		f.InitialCovered = nil
		toRemove = append(toRemove, i)
		retryPending = append(retryPending, filePendingRange{fileIdx: i, r: interval.Range{Start: 0, End: f.Length}})
		taskFiles[i] = task.TaskFile{Index: f.Index, RelPath: f.RelPath, Length: f.Length, Selected: true}
	}
	s.progMu.Unlock()

	if len(toRemove) > 0 {
		err = s.base.FS.WithRoot(s.workDir, func(root ports.RootHandle) error {
			for _, idx := range toRemove {
				if rErr := root.Remove(updatedFiles[idx].PartDest); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
					return rErr
				}
			}
			return nil
		})
		if err != nil {
			return nil, nil, nil, nil, err
		}
	}
	return updatedFiles, retainedDurable, retryPending, taskFiles, nil
}

func (s *Session) runSliceWorkerLoop(
	wCtx context.Context,
	dlCancel context.CancelFunc,
	workerID int,
	plan *transferPlan,
	sched *extRangeScheduler,
	pool *fileSinkPool,
	factory workerFactory,
	fallbackAttempted bool,
	rangeFallback *atomic.Bool,
) error {
	var w sliceWorker
	defer func() {
		if w != nil {
			_ = w.Close()
		}
	}()

	consecutiveFailures := 0
	for {
		sl, ok, acqErr := sched.acquire(wCtx, workerID)
		if acqErr != nil {
			if wCtx.Err() != nil || rangeFallback.Load() {
				return nil
			}
			return acqErr
		}
		if !ok {
			return nil
		}

		if w == nil {
			nextW, stopLoop, err := s.initSliceWorker(wCtx, dlCancel, workerID, sl, sched, factory, &consecutiveFailures)
			if err != nil || stopLoop {
				return err
			}
			if nextW == nil {
				continue
			}
			w = nextW
		}

		stopLoop, err := s.executeWorkerSlice(
			wCtx, dlCancel, workerID, &w, plan, sl, sched, pool, fallbackAttempted, rangeFallback, &consecutiveFailures,
		)
		if err != nil || stopLoop {
			return err
		}
	}
}

func (s *Session) initSliceWorker(
	wCtx context.Context,
	dlCancel context.CancelFunc,
	workerID int,
	sl *rangeSlice,
	sched *extRangeScheduler,
	factory workerFactory,
	consecutiveFailures *int,
) (w sliceWorker, stopLoop bool, err error) {
	w, facErr := factory(wCtx, workerID)
	if facErr == nil {
		return w, false, nil
	}
	if wCtx.Err() != nil {
		sched.requeue(workerID, sl, false)
		return nil, true, nil
	}
	if errors.Is(facErr, errConnLimitReached) && workerID > 0 && sched.requeue(workerID, sl, true) {
		return nil, true, nil
	}
	if isTransientTransferErr(facErr) || errors.Is(facErr, errConnLimitReached) {
		sched.requeue(workerID, sl, false)
		stop, retryErr := s.sleepOrFailRetry(wCtx, dlCancel, sched, facErr, consecutiveFailures)
		return nil, stop, retryErr
	}
	sched.requeue(workerID, sl, false)
	sched.fail(facErr)
	dlCancel()
	return nil, true, facErr
}

func (s *Session) executeWorkerSlice(
	wCtx context.Context,
	dlCancel context.CancelFunc,
	workerID int,
	wPtr *sliceWorker,
	plan *transferPlan,
	sl *rangeSlice,
	sched *extRangeScheduler,
	pool *fileSinkPool,
	fallbackAttempted bool,
	rangeFallback *atomic.Bool,
	consecutiveFailures *int,
) (stopLoop bool, err error) {
	sink, sinkErr := pool.acquire(wCtx, sl.fileIdx)
	if sinkErr != nil {
		sched.requeue(workerID, sl, false)
		if wCtx.Err() != nil {
			return true, nil
		}
		sched.fail(sinkErr)
		dlCancel()
		return true, sinkErr
	}

	file := &plan.Files[sl.fileIdx]
	var bytesWritten int64
	writeFn := s.makeSliceWriteFunc(wCtx, file, sl, sink, pool, &bytesWritten, consecutiveFailures)

	s.activeConns.Add(1)
	fetchErr := (*wPtr).FetchSlice(wCtx, file, sl, writeFn)
	s.activeConns.Add(-1)

	if fetchErr == nil {
		if bytesWritten == 0 && sl.readCursor.Load() < sl.end.Load() {
			noProgErr := newTransientTransferErr("slice worker returned without forward progress", nil, 0)
			return s.handleSliceFetchError(
				wCtx, dlCancel, workerID, wPtr, sl, sched, pool, fallbackAttempted, rangeFallback, noProgErr, bytesWritten, consecutiveFailures,
			)
		}
		*consecutiveFailures = 0
		fileDone := sched.complete(workerID, sl)
		if relErr := pool.release(wCtx, sl.fileIdx, fileDone); relErr != nil && wCtx.Err() == nil {
			sched.fail(relErr)
			dlCancel()
			return true, relErr
		}
		if fileDone {
			s.emitProgress(true, false)
		}
		return false, nil
	}
	return s.handleSliceFetchError(
		wCtx, dlCancel, workerID, wPtr, sl, sched, pool, fallbackAttempted, rangeFallback, fetchErr, bytesWritten, consecutiveFailures,
	)
}

func (s *Session) makeSliceWriteFunc(
	wCtx context.Context,
	file *transferFileItem,
	sl *rangeSlice,
	sink ports.DiskSink,
	pool *fileSinkPool,
	bytesWritten *int64,
	consecutiveFailures *int,
) sliceWriteFunc {
	return func(localOff int64, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		chunkLen := int64(len(data))
		if localOff < 0 {
			return wrapRedactedErr(ports.ErrSourceChanged, "remote write at negative offset", nil)
		}
		if file.Length >= 0 && localOff+chunkLen > file.Length {
			return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("remote sent excess bytes past expected length %d", file.Length), nil)
		}
		if err := sink.Submit(wCtx, localOff, data); err != nil {
			return err
		}
		*bytesWritten += chunkLen
		*consecutiveFailures = 0

		// Advance contiguous readCursor only for writes anchored at/overlapping the current cursor;
		// out-of-order pipelined readers (SFTP) track their own contiguous watermark explicitly.
		cur := sl.readCursor.Load()
		if localOff <= cur && localOff+chunkLen > cur {
			sl.readCursor.Store(localOff + chunkLen)
		}

		if err := pool.maybeSyncDirty(wCtx); err != nil {
			return err
		}
		s.emitProgress(false, false)
		return s.paceTransferBytes(wCtx, chunkLen)
	}
}

func (s *Session) paceTransferBytes(ctx context.Context, n int64) error {
	if err := s.dlLimiter.WaitN(ctx, n); err != nil {
		return err
	}
	if s.globalLimit != nil {
		if gl := s.globalLimit(); gl != nil {
			return gl.WaitN(ctx, n)
		}
	}
	return nil
}

func (s *Session) handleSliceFetchError(
	wCtx context.Context,
	dlCancel context.CancelFunc,
	workerID int,
	wPtr *sliceWorker,
	sl *rangeSlice,
	sched *extRangeScheduler,
	pool *fileSinkPool,
	fallbackAttempted bool,
	rangeFallback *atomic.Bool,
	fetchErr error,
	bytesWritten int64,
	consecutiveFailures *int,
) (stopLoop bool, err error) {
	if wCtx.Err() != nil {
		sched.requeue(workerID, sl, false)
		_ = pool.release(wCtx, sl.fileIdx, false)
		return true, nil
	}
	if errors.Is(fetchErr, errRangeNotSupported) {
		sched.requeue(workerID, sl, false)
		_ = pool.release(wCtx, sl.fileIdx, false)
		if !fallbackAttempted {
			rangeFallback.Store(true)
			sched.close()
			dlCancel()
			return true, nil
		}
		fatal := wrapRedactedErr(ports.ErrUnsupportedRange, "remote rejected byte range after fallback", fetchErr)
		sched.fail(fatal)
		dlCancel()
		return true, fatal
	}
	if errors.Is(fetchErr, errConnLimitReached) && workerID > 0 && sched.requeue(workerID, sl, true) {
		_ = pool.release(wCtx, sl.fileIdx, false)
		return true, nil
	}
	if isTransientTransferErr(fetchErr) || errors.Is(fetchErr, errConnLimitReached) {
		sched.requeue(workerID, sl, false)
		if relErr := pool.release(wCtx, sl.fileIdx, false); relErr != nil && wCtx.Err() == nil {
			sched.fail(relErr)
			dlCancel()
			return true, relErr
		}
		if *wPtr != nil {
			_ = (*wPtr).Close()
			*wPtr = nil
		}
		if bytesWritten > 0 {
			*consecutiveFailures = 0
		}
		return s.sleepOrFailRetry(wCtx, dlCancel, sched, fetchErr, consecutiveFailures)
	}
	sched.requeue(workerID, sl, false)
	_ = pool.release(wCtx, sl.fileIdx, false)
	sched.fail(fetchErr)
	dlCancel()
	return true, fetchErr
}

func (s *Session) sleepOrFailRetry(
	wCtx context.Context,
	dlCancel context.CancelFunc,
	sched *extRangeScheduler,
	retryErr error,
	consecutiveFailures *int,
) (stopLoop bool, err error) {
	*consecutiveFailures++
	opts := s.currentOptions()
	if opts.MaxTries > 0 && *consecutiveFailures >= opts.MaxTries {
		sched.fail(retryErr)
		dlCancel()
		return true, retryErr
	}
	backoff := computeRetryBackoff(opts.RetryWait.Std(), *consecutiveFailures, transientRetryAfter(retryErr))
	if backoff > 0 {
		if sleepErr := s.base.Clock.Sleep(wCtx, backoff); sleepErr != nil {
			return true, nil
		}
	}
	return false, nil
}
