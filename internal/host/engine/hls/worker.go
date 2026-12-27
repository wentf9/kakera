package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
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
	globalSegIdx int
	isMap        bool
	index        int
	sequence     uint64
	uri          string
	br           *ByteRange
	key          KeyInfo
	allowCreds   bool
	dest         pathalg.LocalRootedDest
}

func (s *Session) run(ctx context.Context) error {
	defer close(s.doneCh)
	defer s.markModeReady()
	defer s.nursery.Cancel(nil)
	defer s.engine.unregisterSession(s)
	defer s.keys.Clear()

	for {
		if ctx.Err() != nil || s.stopped.Load() {
			return nil
		}
		uris, gen := s.currentURIsAndGen()
		retryHotSwap, err := s.runGeneration(ctx, uris, gen)
		if retryHotSwap {
			continue
		}
		if err != nil {
			s.reportTerminalError(ctx, err)
		}
		return nil
	}
}

func (s *Session) runGeneration(ctx context.Context, uris []string, gen uint64) (retryHotSwap bool, err error) {
	plans, resolvedName, err := s.resolveTrackPlans(ctx, uris)
	if err != nil {
		if ctx.Err() == nil && s.hasPendingHotSwap(gen) && !s.stopped.Load() {
			return true, nil
		}
		return false, err
	}

	isLive := hasLiveSelectedTrack(plans)
	prevMode := s.liveMode.Load()
	switch prevMode {
	case sessionModeVOD:
		if isLive {
			return false, fmt.Errorf("%w: hot-swapped playlist switched from VOD to live", ports.ErrSourceChanged)
		}
	case sessionModeLive:
		// 直播会话热替换 URI 后即便目标列表已带 ENDLIST，仍延续直播直写 .part 续录并完成交付。
		isLive = true
	default:
		if !isLive && s.currentOptions().Continue {
			resumingLive, rErr := hasLiveStagingResume(s.engine.cfg.FS, s.workDir, s.gidStr)
			if rErr != nil {
				return false, rErr
			}
			isLive = resumingLive
		}
		s.setSessionMode(isLive)
	}

	if err := s.ensureMetadataResolved(ctx, resolvedName, plans); err != nil {
		return false, err
	}

	var hotSwapped bool
	if isLive {
		hotSwapped, err = s.runLiveRecording(ctx, plans, gen)
	} else {
		hotSwapped, err = s.runVODTracks(ctx, plans, gen)
	}
	if hotSwapped || (err != nil && ctx.Err() == nil && s.hasPendingHotSwap(gen) && !s.stopped.Load()) {
		return true, nil
	}
	return false, err
}

func hasLiveSelectedTrack(plans []resolvedTrackPlan) bool {
	for _, p := range plans {
		if p.selected && p.playlist != nil && p.playlist.IsLive() {
			return true
		}
	}
	return false
}

func (s *Session) runVODTracks(ctx context.Context, plans []resolvedTrackPlan, gen uint64) (bool, error) {
	items, err := s.prepareDownloadItems(plans)
	if err != nil {
		return false, err
	}
	hotSwapped, err := s.downloadPendingItems(ctx, items, gen)
	if hotSwapped || err != nil {
		return hotSwapped, err
	}
	if err := s.mergeAndComplete(ctx, plans); err != nil {
		return false, err
	}
	return false, nil
}

func (s *Session) resolveTrackPlans(ctx context.Context, rawURIs []string) ([]resolvedTrackPlan, string, error) {
	pl, entryURI, origin, err := s.fetchAndParseFirstPlaylist(ctx, rawURIs)
	if err != nil {
		return nil, "", err
	}
	s.setPlaylistOrigin(origin)

	var tracks []resolvedTrackPlan
	if pl.Kind == PlaylistKindMedia {
		tracks = []resolvedTrackPlan{{
			kind:        trackKindPrimary,
			playlistURI: entryURI,
			playlist:    pl,
			allowCreds:  true,
			isWebVTT:    isWebVTTPlaylist(trackKindPrimary, pl),
		}}
	} else {
		tracks, err = s.resolveMasterTracks(ctx, pl, origin)
		if err != nil {
			return nil, "", err
		}
	}

	s.mu.RLock()
	alreadyResolved := s.metadataResolved
	lockedName := s.resolvedName
	lockedTargets := slices.Clone(s.targetDests)
	lockedParts := slices.Clone(s.partDests)
	lockedSelected := slices.Clone(s.selectedTracks)
	s.mu.RUnlock()

	if alreadyResolved {
		if len(tracks) != len(lockedTargets) {
			return nil, "", fmt.Errorf(
				"%w: hot-swapped HLS playlist track count %d != locked %d",
				ports.ErrSourceChanged, len(tracks), len(lockedTargets),
			)
		}
		for i := range tracks {
			tracks[i].index = i + 1
			tracks[i].targetDest = lockedTargets[i]
			tracks[i].partDest = lockedParts[i]
			tracks[i].selected = lockedSelected[i]
		}
		return tracks, lockedName, nil
	}

	opts := s.currentOptions()
	return buildTrackPlans(&s.taskSnapshot, opts, rawURIs, tracks, s.engine.cfg.PartSuffix, s.engine.flavor)
}

func (s *Session) resolveMasterTracks(ctx context.Context, master *Playlist, masterOrigin urlOrigin) ([]resolvedTrackPlan, error) {
	policy := s.engine.currentStreamingPolicy()
	selected, err := selectTracks(master, policy)
	if err != nil {
		return nil, err
	}

	s.engine.logger.Debug("hls selected master tracks",
		slog.Int("track_count", len(selected)),
		slog.String("primary_uri", redact.URL(selected[0].uri)),
	)

	resolved := make([]resolvedTrackPlan, len(selected))
	for i, tr := range selected {
		body, fErr := s.fetchBoundedBytesWithRetry(ctx, tr.uri, nil, s.engine.cfg.MaxPlaylistBytes, ErrPlaylistTooLarge, false, true, true)
		if fErr != nil {
			return nil, fErr
		}
		mediaPL, pErr := parsePlaylistBounded(tr.uri, body, s.engine.cfg.MaxPlaylistBytes, s.engine.cfg.MaxSegments, DefaultMaxVariants)
		if pErr != nil {
			return nil, pErr
		}
		if mediaPL.Kind != PlaylistKindMedia {
			return nil, fmt.Errorf("%w: track playlist %s must be a media playlist", ErrInvalidPlaylist, redact.URL(tr.uri))
		}
		trackOrigin, oErr := parseURLOrigin(tr.uri)
		allowCreds := oErr == nil && masterOrigin.allowsCredentials(trackOrigin)
		resolved[i] = resolvedTrackPlan{
			kind:        tr.kind,
			playlistURI: tr.uri,
			playlist:    mediaPL,
			allowCreds:  allowCreds,
			isWebVTT:    isWebVTTPlaylist(tr.kind, mediaPL),
			language:    tr.language,
			name:        tr.name,
		}
	}
	return resolved, nil
}

func (s *Session) fetchAndParseFirstPlaylist(ctx context.Context, rawURIs []string) (*Playlist, string, urlOrigin, error) {
	var lastErr error
	for _, raw := range rawURIs {
		cleanURI, ok := stripHLSSchemePrefix(raw)
		if !ok {
			lastErr = fmt.Errorf("%w: %s", ErrUnsupportedURI, redact.URL(raw))
			continue
		}
		body, err := s.fetchBoundedBytesWithRetry(ctx, cleanURI, nil, s.engine.cfg.MaxPlaylistBytes, ErrPlaylistTooLarge, false, false, true)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", urlOrigin{}, ctx.Err()
			}
			lastErr = err
			continue
		}
		pl, err := parsePlaylistBounded(cleanURI, body, s.engine.cfg.MaxPlaylistBytes, s.engine.cfg.MaxSegments, DefaultMaxVariants)
		if err != nil {
			lastErr = err
			continue
		}
		origin, err := parseURLOrigin(cleanURI)
		if err != nil {
			lastErr = err
			continue
		}
		return pl, cleanURI, origin, nil
	}
	if lastErr == nil {
		return nil, "", urlOrigin{}, fmt.Errorf("%w: no usable HLS playlist URI", ErrUnsupportedURI)
	}
	return nil, "", urlOrigin{}, lastErr
}

func (s *Session) ensureMetadataResolved(ctx context.Context, resolvedName string, plans []resolvedTrackPlan) error {
	s.mu.RLock()
	alreadyResolved := s.metadataResolved
	s.mu.RUnlock()
	if alreadyResolved {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	files := make([]task.TaskFile, len(plans))
	targetDests := make([]pathalg.LocalRootedDest, len(plans))
	partDests := make([]pathalg.LocalRootedDest, len(plans))
	selectedFlags := make([]bool, len(plans))
	for i, p := range plans {
		targetDests[i] = p.targetDest
		partDests[i] = p.partDest
		selectedFlags[i] = p.selected
		fileLen := task.UnknownLength
		if !p.selected {
			fileLen = 0
		}
		files[i] = task.TaskFile{
			Index:    p.index,
			RelPath:  p.targetDest,
			Length:   fileLen,
			Selected: p.selected,
		}
	}

	s.mu.Lock()
	s.resolvedName = resolvedName
	s.multiTrack = len(plans) > 1
	s.trackCount = len(plans)
	s.targetDests = targetDests
	s.partDests = partDests
	s.selectedTracks = selectedFlags
	if len(plans) > 1 {
		s.fileCompleted = make([]int64, len(plans))
	} else {
		s.fileCompleted = nil
	}
	s.metadataResolved = true
	s.mu.Unlock()

	resolved := ports.ResolvedMetadata{
		Name:         resolvedName,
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

func (s *Session) prepareDownloadItems(plans []resolvedTrackPlan) ([]downloadItem, error) {
	opts := s.currentOptions()
	s.mu.RLock()
	alreadyInit := s.stagingInitialized
	s.mu.RUnlock()
	allowContinue := opts.Continue || alreadyInit
	multiTrack := len(plans) > 1

	playlists := make([]*Playlist, len(plans))
	for i, p := range plans {
		if p.selected {
			playlists[i] = p.playlist
		}
	}

	states, err := prepareMultiTrackStagingDir(s.engine.cfg.FS, s.workDir, s.gidStr, playlists, multiTrack, allowContinue)
	if err != nil {
		return nil, err
	}

	pending, stats, err := s.collectPendingTrackItems(plans, states, multiTrack)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.stagingInitialized = true
	s.multiTrack = multiTrack
	s.trackCount = len(plans)
	if !multiTrack && len(plans) == 1 && plans[0].playlist != nil {
		s.mapCount = max(s.mapCount, len(plans[0].playlist.Maps))
		s.segCount = len(plans[0].playlist.Segments)
	}
	for i, pl := range playlists {
		if pl == nil {
			continue
		}
		s.trackMapCounts[i] = max(s.trackMapCounts[i], len(pl.Maps))
		s.trackSegCounts[i] = max(s.trackSegCounts[i], len(pl.Segments))
	}
	s.segDone = stats.segDone
	s.stagedBytes = stats.stagedTotal
	s.completedSegCnt = stats.completedSegCnt
	s.completedSegByte = stats.completedSegBytes
	if multiTrack {
		s.fileCompleted = stats.fileCompleted
	} else {
		s.fileCompleted = nil
	}
	s.mu.Unlock()

	s.refreshSnapshot(true)
	return pending, nil
}

type stagedStats struct {
	stagedTotal       int64
	completedSegCnt   int64
	completedSegBytes int64
	segDone           []bool
	fileCompleted     []int64
}

func (s *Session) collectPendingTrackItems(
	plans []resolvedTrackPlan,
	states []stagedState,
	multiTrack bool,
) ([]downloadItem, stagedStats, error) {
	var pending []downloadItem
	stats := stagedStats{
		fileCompleted: make([]int64, len(plans)),
	}
	for tIdx, p := range plans {
		if !p.selected || p.playlist == nil {
			continue
		}
		st := states[tIdx]
		for i, m := range p.playlist.Maps {
			if st.mapDone[i] {
				stats.stagedTotal += st.mapSize[i]
				stats.fileCompleted[tIdx] += st.mapSize[i]
				continue
			}
			dest, dErr := stageTrackMapDest(s.gidStr, tIdx, i, multiTrack, s.engine.flavor)
			if dErr != nil {
				return nil, stagedStats{}, dErr
			}
			pending = append(pending, downloadItem{
				trackIdx:     tIdx,
				globalSegIdx: -1,
				isMap:        true,
				index:        i,
				uri:          m.URI,
				br:           m.ByteRange,
				key:          m.Key,
				allowCreds:   p.allowCreds,
				dest:         dest,
			})
		}
		for i, seg := range p.playlist.Segments {
			globalIdx := len(stats.segDone)
			stats.segDone = append(stats.segDone, st.segDone[i])
			if st.segDone[i] {
				stats.stagedTotal += st.segSize[i]
				stats.fileCompleted[tIdx] += st.segSize[i]
				stats.completedSegCnt++
				stats.completedSegBytes += st.segSize[i]
				continue
			}
			dest, dErr := stageTrackSegDest(s.gidStr, tIdx, i, multiTrack, s.engine.flavor)
			if dErr != nil {
				return nil, stagedStats{}, dErr
			}
			pending = append(pending, downloadItem{
				trackIdx:     tIdx,
				globalSegIdx: globalIdx,
				isMap:        false,
				index:        i,
				sequence:     seg.Sequence,
				uri:          seg.URI,
				br:           seg.ByteRange,
				key:          seg.Key,
				allowCreds:   p.allowCreds,
				dest:         dest,
			})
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
	raw, err := s.fetchBoundedBytesWithRetry(ctx, item.uri, item.br, s.engine.cfg.MaxSegmentBytes, ErrSegmentTooLarge, true, true, item.allowCreds)
	if err != nil {
		return err
	}
	payload := raw
	if item.key.Method == KeyMethodAES128 {
		decrypted, dErr := s.decryptPayload(ctx, item.key, item.sequence, item.allowCreds, raw)
		if dErr != nil {
			return dErr
		}
		payload = decrypted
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

func (s *Session) decryptPayload(
	ctx context.Context,
	key KeyInfo,
	sequence uint64,
	allowCreds bool,
	ciphertext []byte,
) ([]byte, error) {
	keyBytes, err := s.resolveEncryptionKey(ctx, key.URI, allowCreds)
	if err != nil {
		return nil, err
	}
	defer clear(keyBytes[:])
	iv := DeriveIV(key, sequence)
	return DecryptAES128CBC(ciphertext, keyBytes[:], iv)
}

func (s *Session) resolveEncryptionKey(ctx context.Context, keyURI string, allowCreds bool) ([aesKeySize]byte, error) {
	return s.keys.GetOrFetch(ctx, keyURI, func(fCtx context.Context, uri string) ([aesKeySize]byte, error) {
		return s.fetchAES128KeyWithRetry(fCtx, uri, allowCreds)
	})
}

func (s *Session) fetchAES128KeyWithRetry(ctx context.Context, keyURI string, allowCreds bool) ([aesKeySize]byte, error) {
	var zero [aesKeySize]byte
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		opts := s.currentOptions()
		fetchOpts := s.fetchOptionsForURI(keyURI, true, allowCreds)
		key, err := fetchAES128KeyOnce(ctx, s.engine.cfg.Fetcher, keyURI, fetchOpts)
		if err == nil {
			return key, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if !shouldRetryError(err) || (opts.MaxTries > 0 && attempt >= opts.MaxTries) {
			return zero, err
		}
		backoff := computeRetryBackoff(opts.RetryWait.Std(), attempt, err)
		if sleepErr := s.engine.cfg.Clock.Sleep(ctx, backoff); sleepErr != nil {
			return zero, sleepErr
		}
	}
}

func (s *Session) fetchBoundedBytesWithRetry(
	ctx context.Context,
	uri string,
	br *ByteRange,
	maxBytes int64,
	sizeErr error,
	pace bool,
	enforceOrigin bool,
	allowCreds bool,
) ([]byte, error) {
	start, end := int64(0), int64(-1)
	if br != nil {
		start = br.Offset
		end = br.End()
	}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		opts := s.currentOptions()
		fetchOpts := s.fetchOptionsForURI(uri, enforceOrigin, allowCreds)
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

func (s *Session) mergeAndComplete(ctx context.Context, plans []resolvedTrackPlan) error {
	if ctx.Err() != nil || s.stopped.Load() {
		return nil
	}
	multiTrack := len(plans) > 1
	fileSizes := make([]int64, len(plans))
	var totalMerged int64
	trackMaps := make(map[int]int, len(plans))
	trackSegs := make(map[int]int, len(plans))
	var singleMaps, singleSegs int

	for i, p := range plans {
		if !p.selected || p.playlist == nil {
			continue
		}
		if !multiTrack {
			singleMaps = len(p.playlist.Maps)
			singleSegs = len(p.playlist.Segments)
		} else {
			trackMaps[i] = len(p.playlist.Maps)
			trackSegs[i] = len(p.playlist.Segments)
		}
		mergedSize, err := mergeStagedTrackToPartFile(
			ctx, s.engine.cfg.FS, s.workDir, s.gidStr, i, multiTrack, p.isWebVTT, p.playlist, p.partDest,
		)
		if err != nil {
			return err
		}
		fileSizes[i] = mergedSize
		totalMerged += mergedSize
	}
	if ctx.Err() != nil || s.stopped.Load() {
		return nil
	}

	_ = cleanupStagingFull(s.engine.cfg.FS, s.workDir, s.gidStr, singleMaps, singleSegs, len(plans), trackMaps, trackSegs)

	if multiTrack {
		if err := s.emitFinalResolvedMetadata(ctx, plans, fileSizes, totalMerged); err != nil {
			return err
		}
	}

	s.mu.Lock()
	bf, numPieces := buildSegmentBitfield(s.segDone)
	pieceLen := int64(0)
	if len(s.segDone) > 0 && totalMerged > 0 {
		pieceLen = max(totalMerged/int64(len(s.segDone)), 1)
	}
	s.progress.TotalLength = totalMerged
	s.progress.CompletedLength = totalMerged
	s.progress.DownloadSpeed = 0
	s.progress.UploadSpeed = 0
	s.progress.Connections = 0
	s.progress.NumSeeders = 0
	s.progress.PieceLength = pieceLen
	s.progress.NumPieces = numPieces
	s.progress.Bitfield = bf
	if multiTrack {
		s.progress.FileCompletedLengths = slices.Clone(fileSizes)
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

func (s *Session) emitFinalResolvedMetadata(
	ctx context.Context,
	plans []resolvedTrackPlan,
	fileSizes []int64,
	totalLength int64,
) error {
	s.mu.RLock()
	name := s.resolvedName
	s.mu.RUnlock()

	files := make([]task.TaskFile, len(plans))
	for i, p := range plans {
		sz := int64(0)
		if p.selected {
			sz = fileSizes[i]
		}
		files[i] = task.TaskFile{
			Index:           p.index,
			RelPath:         p.targetDest,
			Length:          sz,
			CompletedLength: sz,
			Selected:        p.selected,
		}
	}
	return s.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name:         name,
		TotalLength:  totalLength,
		Files:        files,
		AcceptRanges: true,
	})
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
