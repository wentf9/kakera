package dash

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type downloadItem struct {
	trackIdx     int
	isMap        bool
	itemIdx      int
	globalSegIdx int
	uri          string
	br           *ByteRange
	dest         pathalg.LocalRootedDest
}

func (s *Session) run(ctx context.Context) error {
	defer close(s.doneCh)
	defer s.nursery.Cancel(nil)
	defer s.engine.unregisterSession(s)

	for {
		if ctx.Err() != nil || s.stopped.Load() {
			return nil
		}
		uris, gen := s.currentURIsAndGen()
		tracks, err := s.fetchAndResolveTracks(ctx, uris)
		if err != nil {
			if s.hasPendingHotSwap(gen) && ctx.Err() == nil && !s.stopped.Load() {
				continue
			}
			s.reportTerminalError(ctx, err)
			return nil
		}

		if err := s.ensureMetadataResolved(ctx, uris, tracks); err != nil {
			s.reportTerminalError(ctx, err)
			return nil
		}

		items, err := s.prepareDownloadItems(tracks)
		if err != nil {
			s.reportTerminalError(ctx, err)
			return nil
		}

		hotSwapped, err := s.downloadPendingItems(ctx, items, gen)
		if hotSwapped {
			continue
		}
		if err != nil {
			if s.hasPendingHotSwap(gen) && ctx.Err() == nil && !s.stopped.Load() {
				continue
			}
			s.reportTerminalError(ctx, err)
			return nil
		}

		if err := s.mergeAndComplete(ctx, tracks); err != nil {
			s.reportTerminalError(ctx, err)
		}
		return nil
	}
}

func (s *Session) fetchAndResolveTracks(ctx context.Context, rawURIs []string) ([]*resolvedTrack, error) {
	mpd, manifestURI, origin, err := s.fetchAndParseFirstMPD(ctx, rawURIs)
	if err != nil {
		return nil, err
	}
	s.setManifestOrigin(origin)
	tracks, err := resolveMPDTracks(manifestURI, mpd, s.policy, s.engine.cfg.MaxSegments)
	if err != nil {
		return nil, err
	}
	s.engine.logger.Debug("dash resolved tracks",
		slog.String("uri", redact.URL(manifestURI)),
		slog.Int("tracks", len(tracks)),
	)
	return tracks, nil
}

func (s *Session) fetchAndParseFirstMPD(ctx context.Context, rawURIs []string) (*MPD, string, urlOrigin, error) {
	var lastErr error
	for _, raw := range rawURIs {
		cleanURI, ok := stripDASHSchemePrefix(raw)
		if !ok {
			lastErr = fmt.Errorf("%w: %s", ErrUnsupportedURI, redact.URL(raw))
			continue
		}
		body, err := s.fetchBoundedBytesWithRetry(ctx, cleanURI, nil, s.engine.cfg.MaxManifestBytes, ErrManifestTooLarge, false, false)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", urlOrigin{}, ctx.Err()
			}
			lastErr = err
			continue
		}
		mpd, err := parseMPDBounded(cleanURI, body, s.engine.cfg.MaxManifestBytes)
		if err != nil {
			lastErr = err
			continue
		}
		origin, err := parseURLOrigin(cleanURI)
		if err != nil {
			lastErr = err
			continue
		}
		return mpd, cleanURI, origin, nil
	}
	if lastErr == nil {
		return nil, "", urlOrigin{}, fmt.Errorf("%w: no usable DASH manifest URI", ErrUnsupportedURI)
	}
	return nil, "", urlOrigin{}, lastErr
}

func (s *Session) ensureMetadataResolved(ctx context.Context, sourceURIs []string, tracks []*resolvedTrack) error {
	s.mu.RLock()
	alreadyResolved := s.metadataResolved
	prevFileCount := len(s.taskSnapshot.Files)
	s.mu.RUnlock()
	if alreadyResolved && len(tracks) != prevFileCount {
		return fmt.Errorf("%w: hot-swapped DASH manifest track count changed (%d -> %d)", ports.ErrSourceChanged, prevFileCount, len(tracks))
	}

	opts := s.currentOptions()
	files, err := assignTrackDestinations(&s.taskSnapshot, opts, sourceURIs, tracks, s.engine.cfg.PartSuffix, s.engine.flavor)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	partDests := make([]pathalg.LocalRootedDest, len(tracks))
	for i, tr := range tracks {
		partDests[i] = tr.partDest
	}

	s.mu.Lock()
	wasResolved := s.metadataResolved
	s.partDests = partDests
	if !wasResolved {
		s.taskSnapshot.Files = files
		s.metadataResolved = true
	}
	s.mu.Unlock()

	if wasResolved {
		return nil
	}

	name := files[0].RelPath.Base()
	if len(files) > 1 {
		if dirs := files[0].RelPath.DirSegments(); len(dirs) > 0 {
			name = dirs[0]
		}
	}
	resolved := ports.ResolvedMetadata{
		Name:         name,
		TotalLength:  task.UnknownLength,
		Files:        files,
		AcceptRanges: true,
	}
	if err := s.cb.OnMetadataResolved(ctx, resolved); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.cb.OnStateHint(task.StateActive)
	return nil
}

func (s *Session) prepareDownloadItems(tracks []*resolvedTrack) ([]downloadItem, error) {
	opts := s.currentOptions()
	s.mu.RLock()
	alreadyInit := s.stagingInitialized
	s.mu.RUnlock()
	allowContinue := opts.Continue || alreadyInit

	states, err := prepareMultiTrackStaging(s.engine.cfg.FS, s.workDir, s.gidStr, tracks, allowContinue)
	if err != nil {
		return nil, err
	}

	pending, stats, err := collectPendingTrackItems(s.gidStr, s.engine.flavor, tracks, states)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.stagingInitialized = true
	s.stageMeta = mergeStageIndexMeta(s.stageMeta, buildIndexMetaFromTracks(tracks))
	s.fileBytes = stats.fileBytes
	s.segDone = stats.segDone
	s.stagedBytes = stats.stagedTotal
	s.completedSegCnt = stats.completedSegCnt
	s.completedSegByte = stats.completedSegBytes
	s.mu.Unlock()

	s.refreshSnapshot(true)
	return pending, nil
}

type stagedStats struct {
	fileBytes         []int64
	segDone           []bool
	stagedTotal       int64
	completedSegCnt   int64
	completedSegBytes int64
}

func collectPendingTrackItems(
	gidStr string,
	flavor pathalg.LocalPathFlavor,
	tracks []*resolvedTrack,
	states []trackStagedState,
) ([]downloadItem, stagedStats, error) {
	totalSegs := 0
	for _, tr := range tracks {
		if tr.selected {
			totalSegs += len(tr.segments)
		}
	}
	stats := stagedStats{
		fileBytes: make([]int64, len(tracks)),
		segDone:   make([]bool, totalSegs),
	}
	var pending []downloadItem
	globalSeg := 0

	for tIdx, tr := range tracks {
		if !tr.selected {
			continue
		}
		st := states[tIdx]
		for mIdx, m := range tr.maps {
			if st.mapDone[mIdx] {
				stats.stagedTotal += st.mapSize[mIdx]
				stats.fileBytes[tIdx] += st.mapSize[mIdx]
				continue
			}
			dest, err := stageTrackMapDest(gidStr, tIdx, mIdx, flavor)
			if err != nil {
				return nil, stagedStats{}, err
			}
			pending = append(pending, downloadItem{
				trackIdx:     tIdx,
				isMap:        true,
				itemIdx:      mIdx,
				globalSegIdx: -1,
				uri:          m.uri,
				br:           m.byteRange,
				dest:         dest,
			})
		}
		for sIdx, seg := range tr.segments {
			if st.segDone[sIdx] {
				stats.segDone[globalSeg] = true
				stats.stagedTotal += st.segSize[sIdx]
				stats.fileBytes[tIdx] += st.segSize[sIdx]
				stats.completedSegCnt++
				stats.completedSegBytes += st.segSize[sIdx]
				globalSeg++
				continue
			}
			dest, err := stageTrackSegDest(gidStr, tIdx, sIdx, flavor)
			if err != nil {
				return nil, stagedStats{}, err
			}
			pending = append(pending, downloadItem{
				trackIdx:     tIdx,
				isMap:        false,
				itemIdx:      sIdx,
				globalSegIdx: globalSeg,
				uri:          seg.uri,
				br:           seg.byteRange,
				dest:         dest,
			})
			globalSeg++
		}
	}
	return pending, stats, nil
}

func (s *Session) downloadPendingItems(ctx context.Context, pending []downloadItem, gen uint64) (hotSwapped bool, err error) {
	if len(pending) == 0 {
		return false, nil
	}
	if s.hasPendingHotSwap(gen) {
		return true, nil
	}

	dlCtx, dlCancel := context.WithCancel(ctx)
	defer dlCancel()

	workerNursery, err := conc.NewNursery(dlCtx)
	if err != nil {
		return false, err
	}

	numWorkers := min(s.computeWorkerCount(), len(pending))
	var nextIdx atomic.Int64
	var remaining atomic.Int32
	remaining.Store(int32(numWorkers))
	workersDoneCh := make(chan struct{})

	for range numWorkers {
		spawnErr := workerNursery.Go(func(wCtx context.Context) error {
			defer func() {
				if remaining.Add(-1) == 0 {
					close(workersDoneCh)
				}
			}()
			return s.runSegmentWorker(wCtx, pending, &nextIdx)
		})
		if spawnErr != nil {
			dlCancel()
			_ = workerNursery.Close()
			return false, spawnErr
		}
	}

	return s.waitForWorkersOrHotSwap(ctx, dlCancel, workerNursery, workersDoneCh, gen)
}

func (s *Session) waitForWorkersOrHotSwap(
	ctx context.Context,
	dlCancel context.CancelFunc,
	workerNursery *conc.Nursery,
	workersDoneCh <-chan struct{},
	gen uint64,
) (hotSwapped bool, err error) {
	timer := s.engine.cfg.Clock.NewTimer(s.engine.cfg.ProgressInterval)
	defer timer.Stop()

	for {
		select {
		case <-workersDoneCh:
			waitErr := workerNursery.Wait()
			s.refreshSnapshot(true)
			return false, waitErr
		case <-s.hotSwapCh:
			if s.hasPendingHotSwap(gen) {
				dlCancel()
				_ = workerNursery.Close()
				return true, nil
			}
		case <-s.progressCh:
			s.refreshSnapshot(true)
		case <-timer.C():
			s.refreshSnapshot(true)
			timer.Reset(s.engine.cfg.ProgressInterval)
		case <-ctx.Done():
			dlCancel()
			_ = workerNursery.Close()
			return false, ctx.Err()
		}
	}
}

func (s *Session) runSegmentWorker(ctx context.Context, items []downloadItem, nextIdx *atomic.Int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		idx := int(nextIdx.Add(1) - 1)
		if idx >= len(items) {
			return nil
		}
		if err := s.processDownloadItem(ctx, items[idx]); err != nil {
			return err
		}
	}
}

func (s *Session) processDownloadItem(ctx context.Context, item downloadItem) error {
	payload, err := s.fetchBoundedBytesWithRetry(ctx, item.uri, item.br, s.engine.cfg.MaxSegmentBytes, ErrSegmentTooLarge, true, true)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeStagedItemAtomic(s.engine.cfg.FS, s.workDir, item.dest, payload); err != nil {
		return err
	}
	s.recordStagedItemComplete(item, int64(len(payload)))
	return nil
}

func (s *Session) fetchBoundedBytesWithRetry(
	ctx context.Context,
	uri string,
	br *ByteRange,
	maxBytes int64,
	sizeErr error,
	pace bool,
	enforceOrigin bool,
) ([]byte, error) {
	start, end := int64(0), int64(-1)
	if br != nil {
		start = br.Start
		end = br.ExclusiveEnd()
	}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		opts := s.currentOptions()
		fetchOpts := s.fetchOptionsForURI(uri, enforceOrigin)
		data, err := s.fetchBoundedBytesOnce(ctx, uri, start, end, fetchOpts, maxBytes, sizeErr, pace)
		if err == nil {
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !shouldRetryError(err) || (opts.MaxTries > 0 && attempt >= opts.MaxTries) {
			return nil, err
		}
		backoff := computeRetryBackoff(opts.RetryWait.Std(), attempt, err)
		if sleepErr := s.engine.cfg.Clock.Sleep(ctx, backoff); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (s *Session) fetchBoundedBytesOnce(
	ctx context.Context,
	uri string,
	start, end int64,
	fetchOpts ports.FetchOptions,
	maxBytes int64,
	sizeErr error,
	pace bool,
) ([]byte, error) {
	s.activeConns.Add(1)
	defer s.activeConns.Add(-1)

	rc, err := s.engine.cfg.Fetcher.FetchRange(ctx, uri, start, end, fetchOpts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	return s.readStreamBounded(ctx, rc, maxBytes, sizeErr, pace)
}

func (s *Session) readStreamBounded(
	ctx context.Context,
	r io.Reader,
	maxBytes int64,
	sizeErr error,
	pace bool,
) ([]byte, error) {
	var out bytes.Buffer
	buf := make([]byte, segmentReadChunkSz)
	var total int64

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rErr := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if maxBytes > 0 && total > maxBytes {
				return nil, fmt.Errorf("%w: exceeded %d bytes", sizeErr, maxBytes)
			}
			out.Write(buf[:n])
			if pace {
				if wErr := s.paceDownloadBytes(ctx, int64(n)); wErr != nil {
					return nil, wErr
				}
			}
		}
		if errors.Is(rErr, io.EOF) {
			return out.Bytes(), nil
		}
		if rErr != nil {
			return nil, rErr
		}
	}
}

func (s *Session) paceDownloadBytes(ctx context.Context, n int64) error {
	s.readBytes.Add(n)
	if err := s.dlLimiter.WaitN(ctx, n); err != nil {
		return err
	}
	if gl := s.engine.currentGlobalDownloadLimiter(); gl != nil {
		return gl.WaitN(ctx, n)
	}
	return nil
}

func (s *Session) mergeAndComplete(ctx context.Context, tracks []*resolvedTrack) error {
	if ctx.Err() != nil || s.stopped.Load() {
		return nil
	}

	finalFiles := make([]task.TaskFile, len(tracks))
	fileLens := make([]int64, len(tracks))
	var totalBytes int64

	for i, tr := range tracks {
		if !tr.selected {
			finalFiles[i] = task.TaskFile{
				Index:           i + 1,
				RelPath:         tr.targetDest,
				Length:          0,
				CompletedLength: 0,
				Selected:        false,
			}
			continue
		}
		written, err := mergeTrackStagedToPartFile(ctx, s.engine.cfg.FS, s.workDir, s.gidStr, i, tr)
		if err != nil {
			return err
		}
		totalBytes += written
		fileLens[i] = written
		finalFiles[i] = task.TaskFile{
			Index:           i + 1,
			RelPath:         tr.targetDest,
			Length:          written,
			CompletedLength: written,
			Selected:        true,
		}
	}
	if ctx.Err() != nil || s.stopped.Load() {
		return nil
	}

	_ = cleanupStaging(s.engine.cfg.FS, s.workDir, s.gidStr, buildIndexMetaFromTracks(tracks))

	name := finalFiles[0].RelPath.Base()
	if len(finalFiles) > 1 {
		if dirs := finalFiles[0].RelPath.DirSegments(); len(dirs) > 0 {
			name = dirs[0]
		}
	}
	if err := s.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name:         name,
		TotalLength:  totalBytes,
		Files:        finalFiles,
		AcceptRanges: true,
	}); err != nil {
		return err
	}

	s.mu.Lock()
	bf, numPieces := buildSegmentBitfield(s.segDone)
	var pieceLen int64
	if len(s.segDone) > 0 && totalBytes > 0 {
		pieceLen = max(totalBytes/int64(len(s.segDone)), 1)
	}
	s.progress.TotalLength = totalBytes
	s.progress.CompletedLength = totalBytes
	s.progress.DownloadSpeed = 0
	s.progress.UploadSpeed = 0
	s.progress.Connections = 0
	s.progress.NumSeeders = 0
	s.progress.PieceLength = pieceLen
	s.progress.NumPieces = numPieces
	s.progress.Bitfield = bf
	if len(finalFiles) > 1 {
		s.progress.FileCompletedLengths = fileLens
	} else {
		s.progress.FileCompletedLengths = nil
	}
	finalSnap := s.progress.Clone()
	s.mu.Unlock()

	s.completed.Store(true)
	if !s.stopped.Load() {
		if finalSnap.Validate() == nil {
			s.cb.OnProgress(finalSnap)
		}
		s.cb.OnCompleted()
	}
	return nil
}

func shouldRetryError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ports.ErrTransientRemote) || errors.Is(err, context.DeadlineExceeded)
}

func computeRetryBackoff(base time.Duration, attempt int, err error) time.Duration {
	var retryAfter time.Duration
	if re, ok := errors.AsType[*ports.RemoteError](err); ok && re.RetryAfter > 0 {
		retryAfter = re.RetryAfter
	}
	if base <= 0 {
		return min(retryAfter, maxBackoffCap)
	}
	shift := max(min(attempt-1, 4), 0)
	d := min(base<<uint(shift), maxBackoffCap)
	if retryAfter > d {
		d = min(retryAfter, maxBackoffCap)
	}
	return d
}
