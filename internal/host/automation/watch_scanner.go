package automation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

// WatchController periodically scans configured directories for torrent, magnet,
// and URL list files and enqueues discovered downloads through injected ports.
//
//kakera:opaque
//kakera:failclosed
type WatchController struct {
	mu           sync.Mutex
	scanMu       *conc.CtxMutex
	valid        bool
	starting     bool
	started      bool
	closed       bool
	enabled      bool
	clock        ports.Clock
	fs           WatchFS
	enqueuer     TaskEnqueuer
	store        WatchStore
	logger       *slog.Logger
	pollInterval time.Duration
	settleDelay  time.Duration
	maxFileSize  int64
	dirs         []*compiledWatchDir
	dirByID      map[string]*compiledWatchDir
	nursery      *conc.Nursery
	lastScanAt   time.Time

	scansTotal          atomic.Uint64
	filesEnqueuedTotal  atomic.Uint64
	filesDuplicateTotal atomic.Uint64
	filesPartialTotal   atomic.Uint64
	filesErrorTotal     atomic.Uint64
}

// NewWatchController validates cfg and constructs a fail-closed WatchController.
func NewWatchController(cfg WatchControllerConfig) (*WatchController, error) {
	if cfg.Clock == nil || cfg.FS == nil || cfg.Enqueuer == nil || cfg.Store == nil {
		return nil, fmt.Errorf("%w: Clock, FS, Enqueuer, and Store are required", ErrInvalidArgument)
	}
	pollInterval, settleDelay, maxFileSize, err := normalizeWatchTimingAndSize(cfg)
	if err != nil {
		return nil, err
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return nil, fmt.Errorf("%w: FS reported invalid path flavor %v", ErrInvalidArgument, flavor)
	}
	dirs, dirByID, err := compileWatchDirs(cfg.Dirs, flavor)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &WatchController{
		scanMu: conc.NewCtxMutex(), valid: true, enabled: cfg.Enabled,
		clock: cfg.Clock, fs: cfg.FS, enqueuer: cfg.Enqueuer, store: cfg.Store, logger: logger,
		pollInterval: pollInterval, settleDelay: settleDelay, maxFileSize: maxFileSize,
		dirs: dirs, dirByID: dirByID,
	}, nil
}

// IsValid reports whether the controller is initialized and not closed.
func (c *WatchController) IsValid() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid && !c.closed
}

// Enabled reports whether the controller is valid and globally enabled.
func (c *WatchController) Enabled() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid && !c.closed && c.enabled
}

// Start begins periodic background directory scanning when enabled.
func (c *WatchController) Start(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return ErrControllerClosed
	}
	if err := c.beginStart(); err != nil {
		return err
	}
	if !c.hasActiveWatchDirs() {
		return c.commitStart(nil, false)
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		c.abortStart()
		return err
	}
	if err := c.commitStart(nursery, true); err != nil {
		_ = nursery.Close()
		return err
	}
	return nil
}

// ScanNow runs an immediate serialized scan of all enabled watch directories or a single watchID.
func (c *WatchController) ScanNow(ctx context.Context, watchID string) (WatchScanSummary, error) {
	if ctx == nil {
		return WatchScanSummary{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return WatchScanSummary{}, err
	}
	if c == nil || !c.IsValid() {
		return WatchScanSummary{}, ErrControllerClosed
	}
	if watchID != "" {
		if _, ok := c.dirByID[watchID]; !ok {
			return WatchScanSummary{}, fmt.Errorf("%w: watch directory %q", ErrNotFound, redact.Text(watchID))
		}
	}
	if !c.enabled {
		now := c.clock.Now()
		return WatchScanSummary{StartedAt: now, FinishedAt: now}, nil
	}
	return c.runScan(ctx, watchID)
}

// Status returns an immutable snapshot of watch configuration and per-directory runtime state.
func (c *WatchController) Status() WatchStatusSnapshot {
	if c == nil {
		return WatchStatusSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid && !c.closed {
		return WatchStatusSnapshot{}
	}
	dirs := make([]WatchDirStatus, len(c.dirs))
	for i, d := range c.dirs {
		dirs[i] = snapshotWatchDirStatus(d)
	}
	return WatchStatusSnapshot{
		Enabled: c.enabled, Running: c.started && !c.closed && c.nursery != nil,
		PollInterval: algebraic.FromStdDuration(c.pollInterval),
		SettleDelay:  algebraic.FromStdDuration(c.settleDelay),
		MaxFileSize:  c.maxFileSize, LastScanAt: c.lastScanAt, Dirs: dirs,
	}
}

// Metrics returns point-in-time Watch Directory counters and active directory gauges.
func (c *WatchController) Metrics() WatchMetricsSnapshot {
	if c == nil {
		return WatchMetricsSnapshot{}
	}
	c.mu.Lock()
	activeDirs := 0
	if c.valid && !c.closed && c.enabled {
		for _, d := range c.dirs {
			if d.cfg.Enabled {
				activeDirs++
			}
		}
	}
	c.mu.Unlock()
	return WatchMetricsSnapshot{
		ActiveDirs: activeDirs, ScansTotal: c.scansTotal.Load(),
		FilesEnqueuedTotal: c.filesEnqueuedTotal.Load(), FilesDuplicateTotal: c.filesDuplicateTotal.Load(),
		FilesPartialTotal: c.filesPartialTotal.Load(), FilesErrorTotal: c.filesErrorTotal.Load(),
	}
}

// Close stops background scanning and waits for all goroutines to exit. Close is idempotent.
func (c *WatchController) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		nursery := c.nursery
		c.mu.Unlock()
		if nursery != nil {
			_ = nursery.Close()
		}
		return nil
	}
	c.closed, c.valid = true, false
	nursery := c.nursery
	c.mu.Unlock()
	if nursery != nil {
		_ = nursery.Close()
	}
	return nil
}

func (c *WatchController) beginStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		return ErrControllerClosed
	}
	if c.started || c.starting {
		return ErrControllerStarted
	}
	c.starting = true
	return nil
}

func (c *WatchController) abortStart() {
	c.mu.Lock()
	c.starting = false
	c.mu.Unlock()
}

func (c *WatchController) commitStart(nursery *conc.Nursery, spawn bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		c.starting = false
		return ErrControllerClosed
	}
	c.nursery, c.started, c.starting = nursery, true, false
	if !spawn {
		return nil
	}
	if err := nursery.Go(func(runCtx context.Context) error { c.runLoop(runCtx); return nil }); err != nil {
		c.started, c.nursery = false, nil
		return err
	}
	return nil
}

func (c *WatchController) hasActiveWatchDirs() bool {
	if !c.enabled {
		return false
	}
	for _, d := range c.dirs {
		if d.cfg.Enabled {
			return true
		}
	}
	return false
}

func (c *WatchController) runLoop(runCtx context.Context) {
	if _, err := c.runScan(runCtx, ""); err != nil && runCtx.Err() == nil {
		c.logger.Warn("watch scan failed", slog.String("error", redact.Error(err)))
	}
	timer := c.clock.NewTimer(c.pollInterval)
	defer timer.Stop()
	for {
		select {
		case <-runCtx.Done():
			return
		case <-timer.C():
		}
		if _, err := c.runScan(runCtx, ""); err != nil && runCtx.Err() == nil {
			c.logger.Warn("watch scan failed", slog.String("error", redact.Error(err)))
		}
		if runCtx.Err() != nil {
			return
		}
		timer.Reset(c.pollInterval)
	}
}

func (c *WatchController) runScan(ctx context.Context, watchID string) (WatchScanSummary, error) {
	if err := c.scanMu.Lock(ctx); err != nil {
		return WatchScanSummary{}, err
	}
	defer c.scanMu.Unlock()
	if !c.IsValid() {
		return WatchScanSummary{}, ErrControllerClosed
	}
	if err := ctx.Err(); err != nil {
		return WatchScanSummary{}, err
	}
	targets := c.selectScanTargets(watchID)
	summary := WatchScanSummary{StartedAt: c.clock.Now(), Dirs: make([]WatchDirScanSummary, 0, len(targets))}
	for _, dir := range targets {
		if err := ctx.Err(); err != nil {
			summary.FinishedAt = c.clock.Now()
			return summary, err
		}
		dirSum, err := c.scanSingleDir(ctx, dir)
		accumulateDirSummary(&summary, dirSum)
		if err != nil && ctx.Err() != nil {
			summary.FinishedAt = c.clock.Now()
			return summary, err
		}
	}
	summary.FinishedAt = c.clock.Now()
	c.scansTotal.Add(1)
	c.mu.Lock()
	c.lastScanAt = summary.FinishedAt
	c.mu.Unlock()
	return summary, nil
}

func (c *WatchController) selectScanTargets(watchID string) []*compiledWatchDir {
	if watchID != "" {
		if dir := c.dirByID[watchID]; dir != nil && dir.cfg.Enabled {
			return []*compiledWatchDir{dir}
		}
		return nil
	}
	targets := make([]*compiledWatchDir, 0, len(c.dirs))
	for _, d := range c.dirs {
		if d.cfg.Enabled {
			targets = append(targets, d)
		}
	}
	return targets
}

func (c *WatchController) scanSingleDir(ctx context.Context, dir *compiledWatchDir) (WatchDirScanSummary, error) {
	sum := WatchDirScanSummary{WatchID: dir.cfg.ID}
	if err := c.fs.EnsureRoot(dir.cfg.Dir, watchDirPerm); err != nil {
		sum.ErrorMessage = redact.Error(err)
		c.recordDirScanState(dir, 0, sum.ErrorMessage, &sum)
		return sum, nil
	}
	candidates, err := c.discoverCandidates(ctx, dir)
	if err != nil {
		if ctx.Err() != nil {
			return sum, err
		}
		sum.ErrorMessage = redact.Error(err)
		c.recordDirScanState(dir, 0, sum.ErrorMessage, &sum)
		return sum, nil
	}
	now := c.clock.Now()
	pruneVanishedPending(dir.pending, candidates)
	var dirErrMsg string
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			c.recordDirScanState(dir, sum.PendingSettle, dirErrMsg, &sum)
			return sum, err
		}
		sum.ScannedFiles++
		if !c.isCandidateSettled(dir, cand, now) {
			sum.PendingSettle++
			continue
		}
		if err := c.processCandidate(ctx, dir, cand, &sum, &dirErrMsg); err != nil && ctx.Err() != nil {
			c.recordDirScanState(dir, sum.PendingSettle, dirErrMsg, &sum)
			return sum, err
		}
	}
	sum.ErrorMessage = dirErrMsg
	c.recordDirScanState(dir, sum.PendingSettle, dirErrMsg, &sum)
	return sum, nil
}

func (c *WatchController) recordDirScanState(dir *compiledWatchDir, pendingCount int, lastErr string, sum *WatchDirScanSummary) {
	now := c.clock.Now()
	c.mu.Lock()
	dir.pendingCount, dir.lastScanAt, dir.lastError = pendingCount, now, lastErr
	dir.scansTotal++
	dir.enqueuedTotal += uint64(sum.EnqueuedFiles)
	dir.duplicateTotal += uint64(sum.DuplicateFiles)
	dir.partialTotal += uint64(sum.PartialFiles)
	dir.errorTotal += uint64(sum.ErrorFiles)
	c.mu.Unlock()
}

func (c *WatchController) discoverCandidates(ctx context.Context, dir *compiledWatchDir) ([]watchCandidate, error) {
	rofs, closer, err := c.fs.OpenReadOnlyFS(dir.cfg.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = closer.Close() }()
	flavor := c.fs.LocalPathFlavor()
	var candidates []watchCandidate
	if err := c.walkWatchFS(ctx, rofs, dir, flavor, ".", 0, &candidates); err != nil {
		return nil, err
	}
	slices.SortFunc(candidates, func(a, b watchCandidate) int { return cmp.Compare(a.relPath, b.relPath) })
	return candidates, nil
}

func (c *WatchController) walkWatchFS(
	ctx context.Context,
	rofs fs.FS,
	dir *compiledWatchDir,
	flavor pathalg.LocalPathFlavor,
	relDir string,
	depth int,
	out *[]watchCandidate,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := fs.ReadDir(rofs, relDir)
	if err != nil {
		return err
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
	for _, entry := range entries {
		if err := c.visitWatchEntry(ctx, rofs, dir, flavor, relDir, depth, entry, out); err != nil {
			return err
		}
	}
	return nil
}

func (c *WatchController) visitWatchEntry(
	ctx context.Context,
	rofs fs.FS,
	dir *compiledWatchDir,
	flavor pathalg.LocalPathFlavor,
	relDir string,
	depth int,
	entry fs.DirEntry,
	out *[]watchCandidate,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.Type()&fs.ModeSymlink != 0 || isIgnoredWatchEntry(entry.Name()) {
		return nil
	}
	relPath := entry.Name()
	if relDir != "." {
		relPath = relDir + "/" + relPath
	}
	if entry.IsDir() {
		return c.descendWatchSubdir(ctx, rofs, dir, flavor, relPath, depth, out)
	}
	c.appendWatchCandidate(dir, flavor, relPath, entry, out)
	return nil
}

func (c *WatchController) descendWatchSubdir(
	ctx context.Context,
	rofs fs.FS,
	dir *compiledWatchDir,
	flavor pathalg.LocalPathFlavor,
	relPath string,
	depth int,
	out *[]watchCandidate,
) error {
	if !dir.cfg.Recursive || depth >= MaxWatchRecursiveDepth {
		return nil
	}
	walkErr := c.walkWatchFS(ctx, rofs, dir, flavor, relPath, depth+1, out)
	if walkErr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return walkErr
	}
	c.warnWatch("watch subdir scan failed", dir.cfg.ID, relPath, redact.Error(walkErr))
	return nil
}

func (c *WatchController) appendWatchCandidate(
	dir *compiledWatchDir,
	flavor pathalg.LocalPathFlavor,
	relPath string,
	entry fs.DirEntry,
	out *[]watchCandidate,
) {
	if entry.Type() != 0 && !entry.Type().IsRegular() {
		return
	}
	kind, matched := matchWatchPattern(entry.Name(), dir.patternSet)
	if !matched {
		return
	}
	info, infoErr := entry.Info()
	if infoErr != nil || info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return
	}
	dest, destErr := pathalg.ParseLocalRootedDestFor(relPath, flavor)
	if destErr != nil {
		c.warnWatch("watch skipped unsafe filename", dir.cfg.ID, relPath, redact.Error(destErr))
		return
	}
	*out = append(*out, watchCandidate{
		relPath: relPath, dest: dest, kind: kind, size: info.Size(), modTime: info.ModTime(),
	})
}

func (c *WatchController) isCandidateSettled(dir *compiledWatchDir, cand watchCandidate, now time.Time) bool {
	if c.settleDelay == 0 {
		delete(dir.pending, cand.relPath)
		return true
	}
	prev, exists := dir.pending[cand.relPath]
	if !exists || prev.size != cand.size || !prev.modTime.Equal(cand.modTime) {
		dir.pending[cand.relPath] = watchPendingFile{size: cand.size, modTime: cand.modTime, firstSeenAt: now}
		return false
	}
	return now.Sub(prev.firstSeenAt) >= c.settleDelay
}

func (c *WatchController) processCandidate(
	ctx context.Context,
	dir *compiledWatchDir,
	cand watchCandidate,
	sum *WatchDirScanSummary,
	dirErrMsg *string,
) error {
	var readRes watchReadResult
	readErr := c.fs.WithRoot(dir.cfg.Dir, func(root ports.RootHandle) error {
		var err error
		readRes, err = readWatchFileInRoot(root, cand, c.settleDelay, c.maxFileSize)
		return err
	})
	if readErr != nil {
		c.recordDirWarning(dirErrMsg, "watch file read failed", dir.cfg.ID, cand.relPath, readErr)
		return nil
	}
	if readRes.vanished || readRes.skipped {
		delete(dir.pending, cand.relPath)
		return nil
	}
	if readRes.unsettled {
		dir.pending[cand.relPath] = watchPendingFile{size: readRes.size, modTime: readRes.modTime, firstSeenAt: c.clock.Now()}
		sum.PendingSettle++
		return nil
	}
	if readRes.tooLarge {
		outcome := watchProcessOutcome{status: WatchResultStatusError, errorCount: 1, errorMessage: readRes.errMessage}
		c.finalizeProcessedCandidate(ctx, dir, cand, readRes, outcome, sum, dirErrMsg)
		return nil
	}
	processed, err := c.store.HasWatchProcessed(ctx, dir.cfg.ID, cand.relPath, readRes.sha256Hex)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		c.recordDirWarning(dirErrMsg, "watch store dedup lookup failed", dir.cfg.ID, cand.relPath, err)
		return nil
	}
	if processed {
		return c.handleAlreadyProcessed(dir, cand, sum, dirErrMsg)
	}
	outcome, err := c.parseAndEnqueueCandidate(ctx, dir, cand, readRes.data)
	if err != nil {
		if isContextAbort(ctx.Err(), err) {
			return err
		}
		outcome = watchProcessOutcome{status: WatchResultStatusError, errorCount: 1, errorMessage: redact.Error(err)}
	}
	c.finalizeProcessedCandidate(ctx, dir, cand, readRes, outcome, sum, dirErrMsg)
	return nil
}

func (c *WatchController) handleAlreadyProcessed(dir *compiledWatchDir, cand watchCandidate, sum *WatchDirScanSummary, dirErrMsg *string) error {
	if dir.cfg.OnSuccess == WatchOnSuccessKeep {
		return nil
	}
	if err := applyWatchSuccessAction(c.fs, dir, cand.dest, c.clock.Now().UTC().UnixMilli()); err != nil {
		c.recordDirWarning(dirErrMsg, "watch post-process on already-processed file failed", dir.cfg.ID, cand.relPath, err)
		return nil
	}
	delete(dir.pending, cand.relPath)
	sum.DuplicateFiles++
	c.filesDuplicateTotal.Add(1)
	return nil
}

func (c *WatchController) parseAndEnqueueCandidate(
	ctx context.Context,
	dir *compiledWatchDir,
	cand watchCandidate,
	data []byte,
) (watchProcessOutcome, error) {
	targetCat, catRaw, catErr := resolveWatchTargetCategory(dir.cfg, cand.dest)
	if catErr != nil {
		return watchProcessOutcome{status: WatchResultStatusError, errorCount: 1, category: catRaw, errorMessage: redact.Error(catErr)}, nil
	}
	parsed, parseErr := ParseWatchFile(cand.kind, data)
	if parseErr != nil {
		return watchProcessOutcome{status: WatchResultStatusError, errorCount: 1, category: catRaw, errorMessage: redact.Error(parseErr)}, nil
	}
	if cat, hasCat := targetCat.Get(); hasCat && dir.cfg.AutoCreateCategory {
		if ensureErr := c.enqueuer.EnsureCategory(ctx, cat); ensureErr != nil {
			if isContextAbort(ctx.Err(), ensureErr) {
				return watchProcessOutcome{}, ensureErr
			}
			return watchProcessOutcome{status: WatchResultStatusError, errorCount: 1, category: catRaw, errorMessage: redact.Error(ensureErr)}, nil
		}
	}
	switch parsed.Kind {
	case WatchFileKindTorrent:
		return c.enqueueTorrentCandidate(ctx, dir, parsed, targetCat, catRaw)
	case WatchFileKindMagnet, WatchFileKindURLs:
		return c.enqueueURICandidate(ctx, dir, parsed, targetCat, catRaw)
	case WatchFileKindInvalid:
		return watchProcessOutcome{}, fmt.Errorf("%w: unsupported watch file kind %q", ErrUnsupportedFile, parsed.Kind)
	default:
		return watchProcessOutcome{}, fmt.Errorf("%w: unsupported watch file kind %q", ErrUnsupportedFile, parsed.Kind)
	}
}

func (c *WatchController) enqueueTorrentCandidate(
	ctx context.Context,
	dir *compiledWatchDir,
	parsed ParsedWatchFile,
	targetCat algebraic.Option[task.CategoryName],
	catRaw string,
) (watchProcessOutcome, error) {
	taskID, err := c.enqueuer.AddTorrent(ctx, EnqueueTorrentRequest{
		MetaBlob: parsed.MetaBlob, Category: targetCat,
		Tags: slices.Clone(dir.cfg.Tags), SaveDir: dir.cfg.SaveDir, Paused: dir.cfg.Paused,
	})
	if err == nil {
		if !taskID.IsValid() {
			return watchProcessOutcome{status: WatchResultStatusError, errorCount: 1, category: catRaw, errorMessage: "enqueuer returned invalid task id"}, nil
		}
		return watchProcessOutcome{
			status: WatchResultStatusEnqueued, enqueuedCount: 1, taskIDs: []task.TaskID{taskID},
			category: catRaw, useOnSuccess: true,
		}, nil
	}
	if errors.Is(err, ErrDuplicateTask) {
		return watchProcessOutcome{status: WatchResultStatusDuplicate, duplicateCount: 1, category: catRaw, useOnSuccess: true}, nil
	}
	if isContextAbort(ctx.Err(), err) {
		return watchProcessOutcome{}, err
	}
	return watchProcessOutcome{status: WatchResultStatusError, errorCount: 1, category: catRaw, errorMessage: redact.Error(err)}, nil
}

func (c *WatchController) enqueueURICandidate(
	ctx context.Context,
	dir *compiledWatchDir,
	parsed ParsedWatchFile,
	targetCat algebraic.Option[task.CategoryName],
	catRaw string,
) (watchProcessOutcome, error) {
	var enqueued, duplicates, errCount int
	var taskIDs []task.TaskID
	var errLines []string
	for i, uri := range parsed.URIs {
		if err := ctx.Err(); err != nil {
			return watchProcessOutcome{}, err
		}
		req := EnqueueURIRequest{
			URIs: []string{uri}, Category: targetCat,
			Tags: slices.Clone(dir.cfg.Tags), SaveDir: dir.cfg.SaveDir, Paused: dir.cfg.Paused,
		}
		if ih, ok := task.ParseMagnetInfoHash(uri); ok {
			req.InfoHash = algebraic.Some(ih)
		}
		taskID, err := c.enqueuer.AddURI(ctx, req)
		if err == nil {
			if !taskID.IsValid() {
				errCount++
				if len(errLines) < maxWatchEntryErrorLines {
					errLines = append(errLines, fmt.Sprintf("entry %d: enqueuer returned invalid task id", i+1))
				}
				continue
			}
			enqueued++
			taskIDs = append(taskIDs, taskID)
			continue
		}
		if errors.Is(err, ErrDuplicateTask) {
			duplicates++
			continue
		}
		if isContextAbort(ctx.Err(), err) {
			return watchProcessOutcome{}, err
		}
		errCount++
		if len(errLines) < maxWatchEntryErrorLines {
			errLines = append(errLines, fmt.Sprintf("entry %d: %s", i+1, redact.Error(err)))
		}
	}
	return classifyURIOutcome(enqueued, duplicates, errCount, taskIDs, catRaw, errLines), nil
}

func (c *WatchController) finalizeProcessedCandidate(
	ctx context.Context,
	dir *compiledWatchDir,
	cand watchCandidate,
	readRes watchReadResult,
	outcome watchProcessOutcome,
	sum *WatchDirScanSummary,
	dirErrMsg *string,
) {
	rec := WatchHistoryRecord{
		WatchID: dir.cfg.ID, RelPath: cand.relPath, ContentSHA256: readRes.sha256Hex,
		FileSize: readRes.size, FileModTime: readRes.modTime, Kind: cand.kind,
		Status: outcome.status, EnqueuedCount: outcome.enqueuedCount,
		DuplicateCount: outcome.duplicateCount, ErrorCount: outcome.errorCount,
		TaskIDs: outcome.taskIDs, Category: outcome.category,
		ErrorMessage: outcome.errorMessage, ProcessedAt: c.clock.Now(),
	}
	if err := c.store.InsertWatchHistory(ctx, rec); err != nil && ctx.Err() == nil {
		c.recordDirWarning(dirErrMsg, "watch history insert failed", dir.cfg.ID, cand.relPath, err)
	}
	var postErr error
	var keptOnDisk bool
	nowMS := c.clock.Now().UTC().UnixMilli()
	if outcome.useOnSuccess {
		keptOnDisk = dir.cfg.OnSuccess == WatchOnSuccessKeep
		postErr = applyWatchSuccessAction(c.fs, dir, cand.dest, nowMS)
	} else {
		keptOnDisk = dir.cfg.OnError == WatchOnErrorKeep
		postErr = applyWatchErrorAction(c.fs, dir, cand.dest, nowMS)
	}
	if postErr != nil {
		c.recordDirWarning(dirErrMsg, "watch post-process failed", dir.cfg.ID, cand.relPath, postErr)
	} else if !keptOnDisk {
		delete(dir.pending, cand.relPath)
	}
	sum.EnqueuedTasks += outcome.enqueuedCount
	sum.TaskIDs = append(sum.TaskIDs, outcome.taskIDs...)
	c.recordOutcomeCounters(outcome.status, sum)
}

func (c *WatchController) recordOutcomeCounters(status WatchResultStatus, sum *WatchDirScanSummary) {
	switch status {
	case WatchResultStatusEnqueued:
		sum.EnqueuedFiles++
		c.filesEnqueuedTotal.Add(1)
	case WatchResultStatusDuplicate:
		sum.DuplicateFiles++
		c.filesDuplicateTotal.Add(1)
	case WatchResultStatusPartial:
		sum.PartialFiles++
		c.filesPartialTotal.Add(1)
	case WatchResultStatusError, WatchResultStatusInvalid:
		sum.ErrorFiles++
		c.filesErrorTotal.Add(1)
	default:
		sum.ErrorFiles++
		c.filesErrorTotal.Add(1)
	}
}

func (c *WatchController) recordDirWarning(dirErrMsg *string, msg, watchID, relPath string, err error) {
	redacted := redact.Error(err)
	if *dirErrMsg == "" {
		*dirErrMsg = redacted
	}
	c.warnWatch(msg, watchID, relPath, redacted)
}

func (c *WatchController) warnWatch(msg, watchID, relPath, errText string) {
	c.logger.Warn(msg,
		slog.String("watch_id", watchID),
		slog.String("rel_path", redact.Text(relPath)),
		slog.String("error", errText),
	)
}
