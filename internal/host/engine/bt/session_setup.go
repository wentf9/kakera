package bt

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/anacrolix/torrent"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Session) setupTorrent(ctx context.Context) error {
	if len(s.taskSnapshot.MetaBlob) > 0 {
		return s.setupFromMetaBlob(ctx)
	}
	return s.setupFromMagnet(ctx)
}

func (s *Session) setupFromMetaBlob(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stopped.Load() {
		return context.Canceled
	}
	parsed, err := parseTorrentMetadata(s.taskSnapshot.MetaBlob)
	if err != nil {
		return err
	}
	cl, pt, err := s.engine.getClient(parsed.isPrivate)
	if err != nil {
		return err
	}
	opts := s.currentOptions()
	layout, err := buildTorrentLayout(
		&parsed.info, opts, s.taskSnapshot.Files,
		s.engine.cfg.PartSuffix, s.engine.cfg.FS.LocalPathFlavor(),
	)
	if err != nil {
		return err
	}
	st := newScopedTorrentStorageWithSink(
		ctx, s.engine.cfg.FS, s.engine.cfg.SinkFactory,
		s.workDir, s.targetDir, layout, s.initialSeed, s.dlLimiter,
		s.engine.currentGlobalDownloadLimiter,
	)
	if s.initialSeed {
		if err := st.VerifySeedingFilesPresent(); err != nil {
			return errors.Join(err, st.Close())
		}
	}

	spec, err := torrent.TorrentSpecFromMetaInfoErr(parsed.metaInfo)
	if err != nil {
		_ = st.Close()
		return wrapRedactedErr(ErrInvalidTorrent, "build torrent spec", err)
	}
	spec.Storage = st
	spec.DisallowDataDownload = s.initialSeed
	if extraWS := filterHTTPWebSeedURIs(s.taskSnapshot.URIs); len(extraWS) > 0 {
		spec.Webseeds = mergeUniqueStrings(spec.Webseeds, extraWS)
	}
	var initialSubTrackers []string
	if !parsed.isPrivate {
		initialSubTrackers = s.engine.waitSubscribedTrackers(ctx)
		if len(initialSubTrackers) > 0 {
			spec.Trackers = mergeAnnounceLists(spec.Trackers, singleTrackerTiers(initialSubTrackers))
		}
	}
	if ctx.Err() != nil || s.stopped.Load() {
		_ = st.Close()
		return context.Canceled
	}

	tor, addedNew, err := cl.AddTorrentSpec(spec)
	if err != nil {
		_ = st.Close()
		if ctx.Err() != nil || s.stopped.Load() {
			return context.Canceled
		}
		return wrapRedactedErr(ErrInvalidTorrent, "add torrent to client", err)
	}
	if !addedNew {
		_ = st.Close()
		return fmt.Errorf("%w: torrent %s is already active", ports.ErrDuplicateTask, parsed.taskMeta.InfoHash)
	}
	tor.SetRateLimiters(nil, s.ulLimiter)

	if err := waitGotInfo(ctx, tor); err != nil {
		s.abortSetupTorrent(ctx, cl, tor, st, parsed.taskMeta.Trackers)
		return err
	}
	if err := s.attachAndAnnounceMetadata(ctx, metadataPublishParams{
		cl:                 cl,
		pt:                 pt,
		tor:                tor,
		st:                 st,
		layout:             layout,
		setupOpts:          opts,
		isPrivate:          parsed.isPrivate,
		trackers:           parsed.taskMeta.Trackers,
		initialSubTrackers: initialSubTrackers,
		waitedSubTrackers:  !parsed.isPrivate,
		metaBlob:           s.taskSnapshot.MetaBlob,
	}); err != nil {
		s.abortSetupTorrent(ctx, cl, tor, st, parsed.taskMeta.Trackers)
		return err
	}
	return nil
}

func (s *Session) setupFromMagnet(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stopped.Load() {
		return context.Canceled
	}
	magnetURI := s.engine.firstMagnetURI(s.taskSnapshot.URIs)
	if magnetURI == "" {
		return fmt.Errorf("%w: missing magnet URI", ErrInvalidMagnet)
	}
	spec, err := torrent.TorrentSpecFromMagnetUri(magnetURI)
	if err != nil {
		return wrapRedactedErr(ErrInvalidMagnet, "parse magnet URI", err)
	}
	if extraWS := filterHTTPWebSeedURIs(s.taskSnapshot.URIs); len(extraWS) > 0 {
		spec.Webseeds = mergeUniqueStrings(spec.Webseeds, extraWS)
	}
	spec.DeferStorageOpen = true
	spec.DisallowDataDownload = true
	spec.DisallowDataUpload = true

	pubClient, pubPeers, err := s.engine.getPublicClient()
	if err != nil {
		return err
	}
	if ctx.Err() != nil || s.stopped.Load() {
		return context.Canceled
	}
	tor, addedNew, err := pubClient.AddTorrentSpec(spec)
	if err != nil {
		return wrapRedactedErr(ErrInvalidMagnet, "add magnet to client", err)
	}
	if !addedNew {
		return fmt.Errorf("%w: magnet info-hash is already active", ports.ErrDuplicateTask)
	}

	magTrackers := flattenTrackers(spec.Trackers)
	if err := s.publishResolvingMagnet(ctx, pubClient, pubPeers, tor, magTrackers); err != nil {
		return err
	}

	if err := waitGotInfo(ctx, tor); err != nil {
		s.abortSetupTorrent(ctx, pubClient, tor, nil, magTrackers)
		return err
	}

	metaBlob, err := marshalCanonicalMetainfo(tor, spec.Trackers, spec.Webseeds)
	if err != nil {
		s.abortSetupTorrent(ctx, pubClient, tor, nil, magTrackers)
		return err
	}
	parsed, err := parseTorrentMetadata(metaBlob)
	if err != nil {
		s.abortSetupTorrent(ctx, pubClient, tor, nil, magTrackers)
		return err
	}
	info := tor.Info()
	isPrivate := parsed.isPrivate || (info != nil && info.Private != nil && *info.Private)

	opts := s.currentOptions()
	layout, err := buildTorrentLayout(
		&parsed.info, opts, s.taskSnapshot.Files,
		s.engine.cfg.PartSuffix, s.engine.cfg.FS.LocalPathFlavor(),
	)
	if err != nil {
		s.abortSetupTorrent(ctx, pubClient, tor, nil, magTrackers)
		return err
	}
	st := newScopedTorrentStorageWithSink(
		ctx, s.engine.cfg.FS, s.engine.cfg.SinkFactory,
		s.workDir, s.targetDir, layout, s.initialSeed, s.dlLimiter,
		s.engine.currentGlobalDownloadLimiter,
	)
	if s.initialSeed {
		if err := st.VerifySeedingFilesPresent(); err != nil {
			s.abortSetupTorrent(ctx, pubClient, tor, st, magTrackers)
			return err
		}
	}

	if isPrivate {
		// Private magnet upgrade: drop from publicClient and send event=stopped under publicClient's PeerID to avoid a ghost peer before moving to privateClient.
		if err := s.detachPublicUpgradeTorrent(ctx, pubClient, tor, magTrackers); err != nil {
			s.abortSetupTorrent(ctx, pubClient, tor, st, magTrackers)
			return err
		}
		return s.attachPrivateUpgradedMagnet(ctx, parsed, metaBlob, spec.Trackers, spec.Webseeds, layout, st, opts)
	}

	return s.openAndAttachPublicMagnet(ctx, pubClient, pubPeers, tor, st, layout, opts, magTrackers, parsed, metaBlob)
}

func (s *Session) publishResolvingMagnet(
	ctx context.Context,
	pubClient *torrent.Client,
	pubPeers *peerTracker,
	tor *torrent.Torrent,
	magTrackers []string,
) error {
	s.mu.Lock()
	if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() == phaseClosed {
		s.mu.Unlock()
		s.abortSetupTorrent(ctx, pubClient, tor, nil, magTrackers)
		return context.Canceled
	}
	s.client = pubClient
	s.peerTracker = pubPeers
	s.tor = tor
	s.knownTrackers = magTrackers
	s.mu.Unlock()
	return nil
}

func (s *Session) openAndAttachPublicMagnet(
	ctx context.Context,
	pubClient *torrent.Client,
	pubPeers *peerTracker,
	tor *torrent.Torrent,
	st *scopedTorrentStorage,
	layout *torrentLayout,
	opts option.EffectiveTaskOptions,
	magTrackers []string,
	parsed *parsedTorrentMeta,
	metaBlob []byte,
) error {
	if ctx.Err() != nil || s.stopped.Load() {
		s.abortSetupTorrent(ctx, pubClient, tor, st, magTrackers)
		return context.Canceled
	}
	if err := tor.OpenStorage(ctx, st); err != nil {
		s.abortSetupTorrent(ctx, pubClient, tor, st, magTrackers)
		if ctx.Err() != nil || s.stopped.Load() {
			return context.Canceled
		}
		return wrapRedactedErr(ErrInvalidTorrent, "open scoped storage after magnet resolution", err)
	}
	if ctx.Err() != nil || s.stopped.Load() {
		s.abortSetupTorrent(ctx, pubClient, tor, st, magTrackers)
		return context.Canceled
	}
	if !s.initialSeed {
		tor.AllowDataDownload()
	}
	tor.SetRateLimiters(nil, s.ulLimiter)
	tor.AllowDataUpload()

	trackers := mergeUniqueStrings(magTrackers, parsed.taskMeta.Trackers)
	if err := s.attachAndAnnounceMetadata(ctx, metadataPublishParams{
		cl:        pubClient,
		pt:        pubPeers,
		tor:       tor,
		st:        st,
		layout:    layout,
		setupOpts: opts,
		isPrivate: false,
		trackers:  trackers,
		metaBlob:  metaBlob,
	}); err != nil {
		s.abortSetupTorrent(ctx, pubClient, tor, st, trackers)
		return err
	}
	return nil
}

func (s *Session) attachPrivateUpgradedMagnet(
	ctx context.Context,
	parsed *parsedTorrentMeta,
	metaBlob []byte,
	extraTrackers [][]string,
	extraWebSeeds []string,
	layout *torrentLayout,
	st *scopedTorrentStorage,
	setupOpts option.EffectiveTaskOptions,
) error {
	privClient, privPeers, err := s.engine.getPrivateClient()
	if err != nil {
		_ = st.Close()
		return err
	}
	privSpec, err := torrent.TorrentSpecFromMetaInfoErr(parsed.metaInfo)
	if err != nil {
		_ = st.Close()
		return wrapRedactedErr(ErrInvalidTorrent, "build private torrent spec", err)
	}
	privSpec.Trackers = mergeAnnounceLists(privSpec.Trackers, extraTrackers)
	privSpec.Webseeds = mergeUniqueStrings(privSpec.Webseeds, extraWebSeeds)
	privSpec.Storage = st
	privSpec.DisallowDataDownload = s.initialSeed

	if ctx.Err() != nil || s.stopped.Load() {
		_ = st.Close()
		return context.Canceled
	}

	privTor, addedNew, err := privClient.AddTorrentSpec(privSpec)
	if err != nil {
		_ = st.Close()
		if ctx.Err() != nil || s.stopped.Load() {
			return context.Canceled
		}
		return wrapRedactedErr(ErrInvalidTorrent, "add private torrent to isolated client", err)
	}
	if !addedNew {
		_ = st.Close()
		return fmt.Errorf("%w: private torrent %s is already active", ports.ErrDuplicateTask, parsed.taskMeta.InfoHash)
	}
	privTor.SetRateLimiters(nil, s.ulLimiter)
	trackers := mergeUniqueStrings(flattenTrackers(privSpec.Trackers), parsed.taskMeta.Trackers)
	if err := waitGotInfo(ctx, privTor); err != nil {
		s.abortSetupTorrent(ctx, privClient, privTor, st, trackers)
		return err
	}
	if err := s.attachAndAnnounceMetadata(ctx, metadataPublishParams{
		cl:        privClient,
		pt:        privPeers,
		tor:       privTor,
		st:        st,
		layout:    layout,
		setupOpts: setupOpts,
		isPrivate: true,
		trackers:  trackers,
		metaBlob:  metaBlob,
	}); err != nil {
		s.abortSetupTorrent(ctx, privClient, privTor, st, trackers)
		return err
	}
	return nil
}

func (s *Session) detachPublicUpgradeTorrent(
	ctx context.Context,
	pubClient *torrent.Client,
	tor *torrent.Torrent,
	trackers []string,
) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	claimed := s.tor == tor && !s.stopped.Load() && s.currentPhase() != phaseClosed
	if claimed {
		s.tor = nil
		s.client = nil
		s.peerTracker = nil
	}
	s.mu.Unlock()
	if !claimed {
		return context.Canceled
	}
	s.dropTorrentWithStoppedAnnounce(ctx, pubClient, tor, nil, trackers, false)
	return nil
}

func (s *Session) abortSetupTorrent(
	ctx context.Context,
	cl *torrent.Client,
	tor *torrent.Torrent,
	st *scopedTorrentStorage,
	trackers []string,
) {
	s.drainUpdateOptionsAndMarkClosed()

	s.stopMu.Lock()
	defer s.stopMu.Unlock()

	s.dlEWMA.Reset()
	s.ulEWMA.Reset()

	s.mu.Lock()
	s.markClosedLocked()
	if s.tor == tor {
		s.tor = nil
		s.client = nil
		s.peerTracker = nil
	}
	if st != nil && s.storage == st {
		s.storage = nil
	}
	s.metrics.DownloadSpeed = 0
	s.metrics.UploadSpeed = 0
	s.metrics.Connections = 0
	s.metrics.NumSeeders = 0
	s.mu.Unlock()

	syncFiles := s.syncOnStop.Load()
	if tor != nil && cl != nil && s.stoppedSent.CompareAndSwap(false, true) {
		s.dropTorrentWithStoppedAnnounce(ctx, cl, tor, st, trackers, syncFiles)
		return
	}
	_ = s.syncDropAndCloseStorage(ctx, tor, st, syncFiles)
}

func (s *Session) dropTorrentWithStoppedAnnounce(
	ctx context.Context,
	cl *torrent.Client,
	tor *torrent.Torrent,
	st *scopedTorrentStorage,
	trackers []string,
	syncFiles bool,
) {
	var snap stoppedAnnounceSnapshot
	if cl != nil && tor != nil {
		opts := s.currentOptions()
		completed, total := liveCompletedAndTotal(tor, st)
		snap = captureStoppedSnapshot(
			cl, tor, s.fallbackStopInfoHash(), trackers, completed, total,
			s.engine.activeUserAgent(), !opts.CheckCertificate,
		)
	}
	_ = s.syncDropAndCloseStorage(ctx, tor, st, syncFiles)
	if len(snap.trackers) > 0 {
		boundedCtx, cancel := boundedStopSyncContext(ctx)
		defer cancel()
		sendStoppedAnnounces(boundedCtx, snap, s.engine.logger)
	}
}

type metadataPublishParams struct {
	cl                 *torrent.Client
	pt                 *peerTracker
	tor                *torrent.Torrent
	st                 *scopedTorrentStorage
	layout             *torrentLayout
	setupOpts          option.EffectiveTaskOptions
	isPrivate          bool
	trackers           []string
	initialSubTrackers []string
	waitedSubTrackers  bool
	metaBlob           []byte
}

func (s *Session) attachAndAnnounceMetadata(ctx context.Context, p metadataPublishParams) error {
	if ctx == nil {
		ctx = context.Background()
	}
	meta, announcedSel, err := s.reconcileAndPublishMetadata(ctx, p)
	if err != nil {
		return err
	}
	if !s.initialSeed {
		if err := s.emitMetadataWithReconcile(ctx, p.layout, p.metaBlob, announcedSel, meta); err != nil {
			return err
		}
		if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() != phaseDownloading {
			return context.Canceled
		}
		s.cb.OnStateHint(task.StateActive)
		s.syncPiecePriorities()
	}
	if !p.isPrivate && ctx.Err() == nil && !s.stopped.Load() {
		var subTrackers []string
		if p.waitedSubTrackers {
			subTrackers = s.engine.subscribedTrackers()
		} else {
			subTrackers = s.engine.waitSubscribedTrackers(ctx)
		}
		s.applySubscribedTrackers(subTrackers)
	}
	return nil
}

func (s *Session) reconcileAndPublishMetadata(
	ctx context.Context,
	p metadataPublishParams,
) (ports.ResolvedMetadata, algebraic.Option[option.FileSelection], error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()

	if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() == phaseClosed {
		return ports.ResolvedMetadata{}, algebraic.None[option.FileSelection](), context.Canceled
	}

	latestOpts := s.currentOptions()
	mask, selectedFiles, err := s.reconcileStartupSelectionLocked(p.st, p.layout, p.setupOpts, latestOpts)
	if err != nil {
		return ports.ResolvedMetadata{}, algebraic.None[option.FileSelection](), err
	}
	if s.initialSeed {
		if err := p.st.VerifySeedingFilesPresent(); err != nil {
			return ports.ResolvedMetadata{}, algebraic.None[option.FileSelection](), err
		}
	}

	s.dlLimiter.SetLimit(latestOpts.MaxDownloadLimit.BytesPerSec())
	setUploadRateLimiter(s.ulLimiter, latestOpts.MaxUploadLimit.BytesPerSec())
	p.tor.SetRateLimiters(nil, s.ulLimiter)

	complete := snapshotPieceCompletion(p.tor, p.layout.numPieces)
	bf := buildBitfieldFromMask(complete)
	completed, perFile := p.st.SelectedCompletedBytesByFile(complete)
	completed = clampInt64(completed, 0, p.layout.totalLength)
	seedingMissing := p.st.SeedingMissingErr() != nil

	s.mu.Lock()
	if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() == phaseClosed {
		s.mu.Unlock()
		return ports.ResolvedMetadata{}, algebraic.None[option.FileSelection](), context.Canceled
	}
	if !s.initialSeed && !s.transitionPhaseLocked(phaseDownloading) {
		s.mu.Unlock()
		return ports.ResolvedMetadata{}, algebraic.None[option.FileSelection](), context.Canceled
	}
	s.client = p.cl
	s.peerTracker = p.pt
	s.tor = p.tor
	s.storage = p.st
	s.layout = p.layout
	s.selectedMask = mask
	s.selectedFiles = selectedFiles
	initPrios := resolveInitialFilePriorities(p.layout, s.filePriorities)
	s.filePriorities = initPrios
	s.isPrivate = p.isPrivate
	s.knownTrackers = mergeUniqueStrings(s.knownTrackers, p.trackers)
	if !p.isPrivate && len(p.initialSubTrackers) > 0 {
		if s.injectedSubTrackers == nil {
			s.injectedSubTrackers = make(map[string]struct{}, len(p.initialSubTrackers))
		}
		for _, tr := range p.initialSubTrackers {
			s.injectedSubTrackers[tr] = struct{}{}
		}
	}
	s.progress.TotalLength = p.layout.totalLength
	s.progress.PieceLength = p.layout.pieceLength
	s.progress.NumPieces = p.layout.numPieces
	s.applyCompletionProgressLocked(s.currentPhase(), seedingMissing, completed, bf, perFile)
	s.mu.Unlock()

	if !s.initialSeed {
		meta := buildResolvedMetadata(p.layout, selectedFiles, initPrios, p.metaBlob)
		return meta, latestOpts.SelectFile, nil
	}
	return ports.ResolvedMetadata{}, latestOpts.SelectFile, nil
}

func resolveInitialFilePriorities(layout *torrentLayout, livePrios []int) []int {
	prios := make([]int, len(layout.files))
	useLive := len(livePrios) == len(layout.files)
	for i, lf := range layout.files {
		if lf.isPadding {
			continue
		}
		if useLive {
			prios[i] = livePrios[i]
		} else {
			prios[i] = lf.priority
		}
	}
	return prios
}

func (s *Session) reconcileStartupSelectionLocked(
	st *scopedTorrentStorage,
	layout *torrentLayout,
	setupOpts, latestOpts option.EffectiveTaskOptions,
) ([]bool, []bool, error) {
	if !s.initialSeed && !fileSelectionEqual(latestOpts.SelectFile, setupOpts.SelectFile) {
		mask, selFiles, err := s.reapplySelection(st, layout, latestOpts)
		if err != nil {
			return nil, nil, err
		}
		var totalSelected int64
		for i := range layout.files {
			layout.files[i].selected = selFiles[i]
			layout.taskFiles[i].Selected = selFiles[i]
			if selFiles[i] && !layout.files[i].isPadding {
				totalSelected += layout.files[i].length
			}
		}
		layout.totalSelected = totalSelected
		return mask, selFiles, nil
	}
	mask := st.SelectedPieceMask()
	selectedFiles := make([]bool, len(layout.files))
	for i, lf := range layout.files {
		selectedFiles[i] = lf.selected
	}
	return mask, selectedFiles, nil
}

func (s *Session) emitMetadataWithReconcile(
	ctx context.Context,
	layout *torrentLayout,
	metaBlob []byte,
	announcedSel algebraic.Option[option.FileSelection],
	meta ports.ResolvedMetadata,
) error {
	announcedPrios := make([]int, len(meta.Files))
	for i, f := range meta.Files {
		announcedPrios[i] = f.Priority
	}
	for {
		if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() != phaseDownloading {
			return context.Canceled
		}
		if err := s.cb.OnMetadataResolved(ctx, meta); err != nil {
			return &metadataCallbackError{err: err}
		}
		s.updateMu.Lock()
		if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() != phaseDownloading {
			s.updateMu.Unlock()
			return context.Canceled
		}
		s.mu.RLock()
		curSel := s.opts.SelectFile
		selFiles := slices.Clone(s.selectedFiles)
		curPrios := slices.Clone(s.filePriorities)
		s.mu.RUnlock()
		if fileSelectionEqual(curSel, announcedSel) && slices.Equal(curPrios, announcedPrios) {
			s.updateMu.Unlock()
			return nil
		}
		announcedSel = curSel
		announcedPrios = curPrios
		meta = buildResolvedMetadata(layout, selFiles, curPrios, metaBlob)
		s.updateMu.Unlock()
	}
}

func buildResolvedMetadata(
	layout *torrentLayout,
	selectedFiles []bool,
	filePriorities []int,
	metaBlob []byte,
) ports.ResolvedMetadata {
	files := slices.Clone(layout.taskFiles)
	for i := range files {
		if i < len(selectedFiles) {
			files[i].Selected = selectedFiles[i]
		}
		if i < len(filePriorities) {
			if i < len(layout.files) && layout.files[i].isPadding {
				files[i].Priority = 0
			} else {
				files[i].Priority = filePriorities[i]
			}
		}
	}
	return ports.ResolvedMetadata{
		Name:        layout.name,
		TotalLength: layout.totalLength,
		Files:       files,
		MetaBlob:    slices.Clone(metaBlob),
	}
}

func waitGotInfo(ctx context.Context, tor *torrent.Torrent) error {
	select {
	case <-tor.GotInfo():
		return nil
	case <-tor.Closed():
		return ErrStorageClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func flattenTrackers(tiers [][]string) []string {
	var out []string
	for _, tier := range tiers {
		out = append(out, tier...)
	}
	return out
}

func singleTrackerTiers(trackers []string) [][]string {
	if len(trackers) == 0 {
		return nil
	}
	tiers := make([][]string, len(trackers))
	for i, tr := range trackers {
		tiers[i] = []string{tr}
	}
	return tiers
}

func (s *Session) isGracefulSetupAbortErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrEngineClosed) && s.engine != nil && s.engine.closed.Load() {
		return true
	}
	if errors.Is(err, ErrIllegalState) ||
		errors.Is(err, fsm.ErrIllegalTransition) ||
		errors.Is(err, fsm.ErrAlreadyPaused) ||
		errors.Is(err, fsm.ErrTerminalState) {
		return true
	}
	var cbErr *metadataCallbackError
	if errors.As(err, &cbErr) {
		msg := cbErr.Error()
		return strings.Contains(msg, "scheduler: illegal task state") ||
			strings.Contains(msg, "scheduler: closed")
	}
	return false
}

func initialSeedMetrics(initialSeed bool, files []task.TaskFile) task.TaskLiveMetrics {
	if !initialSeed || len(files) == 0 {
		return task.TaskLiveMetrics{}
	}
	perFile := make([]int64, len(files))
	hasAny := false
	for i, f := range files {
		if f.Selected && f.CompletedLength > 0 {
			perFile[i] = f.CompletedLength
			hasAny = true
		}
	}
	if !hasAny {
		return task.TaskLiveMetrics{}
	}
	return task.TaskLiveMetrics{FileCompletedLengths: perFile}
}

func (s *Session) applyCompletionProgressLocked(
	curPhase btSessionPhase,
	seedingMissing bool,
	completed int64,
	bf []byte,
	perFile []int64,
) {
	if curPhase != phaseSeeding && !s.initialSeed {
		s.progress.CompletedLength = completed
		s.progress.Bitfield = bf
		s.metrics.FileCompletedLengths = perFile
		return
	}
	if seedingMissing {
		return
	}
	if completed > s.progress.CompletedLength ||
		(completed == s.progress.CompletedLength && bitfieldPopCount(bf) >= bitfieldPopCount(s.progress.Bitfield)) {
		s.progress.CompletedLength = completed
		s.progress.Bitfield = bf
		s.metrics.FileCompletedLengths = perFile
		return
	}
	if len(s.progress.Bitfield) != len(bf) {
		s.progress.Bitfield = bf
	}
}

func bitfieldPopCount(bf []byte) int {
	n := 0
	for _, b := range bf {
		n += bits.OnesCount8(b)
	}
	return n
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if hi >= lo && v > hi {
		return hi
	}
	return v
}
