package bt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultDirPerm                  = 0o755
	defaultFilePerm                 = 0o644
	maxUnselectedBoundaryCacheBytes = 32 << 20
)

// disabledStorageClient overrides ClientConfig.DefaultStorage so anacrolix/torrent never falls back to host-OS BoltDB/file storage outside ScopedRootFS.
type disabledStorageClient struct{}

func (disabledStorageClient) OpenTorrent(context.Context, *metainfo.Info, metainfo.Hash) (storage.TorrentImpl, error) {
	return storage.TorrentImpl{}, fmt.Errorf("%w: default host storage is disabled; explicit ScopedRootFS storage required", ErrStorageClosed)
}

type storageMode uint8

const (
	storageModeDownloading storageMode = iota + 1
	storageModeFinalizing
	storageModeSeeding
	storageModeClosed
)

type pieceCompletionState uint8

const (
	pieceCompletionUnknown pieceCompletionState = iota
	pieceCompletionIncomplete
	pieceCompletionComplete
)

type boundarySpan struct {
	start int64
	data  []byte
}

type boundaryPieceBuf struct {
	spans []boundarySpan
	bytes int64
}

func newBoundaryPieceBuf() *boundaryPieceBuf {
	return &boundaryPieceBuf{}
}

func (b *boundaryPieceBuf) additionalBytes(off, length int64) int64 {
	if length <= 0 {
		return 0
	}
	end := off + length
	var covered int64
	for _, sp := range b.spans {
		spEnd := sp.start + int64(len(sp.data))
		if spEnd <= off {
			continue
		}
		if sp.start >= end {
			break
		}
		ovStart := max(off, sp.start)
		ovEnd := min(end, spEnd)
		if ovEnd > ovStart {
			covered += ovEnd - ovStart
		}
	}
	return length - covered
}

func (b *boundaryPieceBuf) writeAt(p []byte, off int64) int64 {
	if len(p) == 0 {
		return 0
	}
	oldBytes := b.bytes
	newStart := off
	newEnd := off + int64(len(p))

	first := len(b.spans)
	last := -1
	for i, sp := range b.spans {
		spEnd := sp.start + int64(len(sp.data))
		if spEnd < newStart {
			continue
		}
		if sp.start > newEnd {
			break
		}
		if first == len(b.spans) {
			first = i
		}
		last = i
	}

	if last < first {
		insertAt := len(b.spans)
		for i, sp := range b.spans {
			if sp.start > newStart {
				insertAt = i
				break
			}
		}
		cp := make([]byte, len(p))
		copy(cp, p)
		b.spans = slices.Insert(b.spans, insertAt, boundarySpan{start: newStart, data: cp})
		b.bytes += int64(len(cp))
		return b.bytes - oldBytes
	}

	mergedStart := min(newStart, b.spans[first].start)
	mergedEnd := max(newEnd, b.spans[last].start+int64(len(b.spans[last].data)))
	merged := make([]byte, mergedEnd-mergedStart)
	var removedBytes int64
	for i := first; i <= last; i++ {
		sp := b.spans[i]
		copy(merged[sp.start-mergedStart:], sp.data)
		removedBytes += int64(len(sp.data))
	}
	copy(merged[newStart-mergedStart:], p)

	b.spans = slices.Replace(b.spans, first, last+1, boundarySpan{start: mergedStart, data: merged})
	b.bytes = b.bytes - removedBytes + int64(len(merged))
	return b.bytes - oldBytes
}

func (b *boundaryPieceBuf) readAt(dst []byte, off int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	end := off + int64(len(dst))
	for _, sp := range b.spans {
		spEnd := sp.start + int64(len(sp.data))
		if sp.start <= off && spEnd >= end {
			n := copy(dst, sp.data[off-sp.start:end-sp.start])
			return n, nil
		}
		if sp.start > off {
			break
		}
	}
	return 0, io.EOF
}

type scopedFileState struct {
	layoutFile
	raf         ports.RandomAccessFile
	rafReadOnly bool
	sink        ports.ReadableDiskSink
}

type scopedTorrentStorage struct {
	fs                ports.ScopedRootFS
	sinkFactory       ports.DiskSinkFactory
	workDir           pathalg.LocalDir
	targetDir         pathalg.LocalDir
	dlLimiter         *byteRateLimiter
	globalDownloadLim func() ports.RateLimiter
	sessionCtx        context.Context

	missingOnce sync.Once
	missingCh   chan struct{}

	mu               sync.RWMutex
	mode             storageMode
	missingErr       error
	syncOnClose      bool
	pieceLength      int64
	numPieces        int
	totalLength      int64
	files            []scopedFileState
	completed        []pieceCompletionState
	boundaryPieces   map[int]*boundaryPieceBuf
	boundaryBytes    int64
	maxBoundaryBytes int64
	workDirEnsured   bool
}

var _ storage.ClientImpl = (*scopedTorrentStorage)(nil)

func newScopedTorrentStorage(
	sessionCtx context.Context,
	fs ports.ScopedRootFS,
	workDir, targetDir pathalg.LocalDir,
	layout *torrentLayout,
	seeding bool,
	dlLimiter *byteRateLimiter,
) *scopedTorrentStorage {
	return newScopedTorrentStorageWithSink(sessionCtx, fs, nil, workDir, targetDir, layout, seeding, dlLimiter, nil)
}

func newScopedTorrentStorageWithSink(
	sessionCtx context.Context,
	fs ports.ScopedRootFS,
	sinkFactory ports.DiskSinkFactory,
	workDir, targetDir pathalg.LocalDir,
	layout *torrentLayout,
	seeding bool,
	dlLimiter *byteRateLimiter,
	globalDownloadLim func() ports.RateLimiter,
) *scopedTorrentStorage {
	if sessionCtx == nil {
		sessionCtx = context.Background()
	}
	mode := storageModeDownloading
	if seeding {
		mode = storageModeSeeding
	}
	files := make([]scopedFileState, len(layout.files))
	for i, lf := range layout.files {
		files[i] = scopedFileState{layoutFile: lf}
	}
	return &scopedTorrentStorage{
		fs:                fs,
		sinkFactory:       sinkFactory,
		workDir:           workDir,
		targetDir:         targetDir,
		dlLimiter:         dlLimiter,
		globalDownloadLim: globalDownloadLim,
		sessionCtx:        sessionCtx,
		missingCh:         make(chan struct{}),
		mode:              mode,
		pieceLength:       layout.pieceLength,
		numPieces:         layout.numPieces,
		totalLength:       layout.totalLength,
		files:             files,
		completed:         make([]pieceCompletionState, layout.numPieces),
		boundaryPieces:    make(map[int]*boundaryPieceBuf),
		maxBoundaryBytes:  maxUnselectedBoundaryCacheBytes,
	}
}

func (s *scopedTorrentStorage) fallbackSessionCtx() context.Context {
	if s.sessionCtx != nil {
		return s.sessionCtx
	}
	return context.Background()
}

func seedingMissingErr(relPath pathalg.LocalRootedDest) error {
	return fmt.Errorf("%w: %s", ErrSeedingFileMissing, redact.Text(relPath.SlashPath()))
}

func (s *scopedTorrentStorage) recordSeedingMissingLocked(err error) {
	if err == nil {
		return
	}
	if s.missingErr == nil {
		s.missingErr = err
	}
	if s.missingCh != nil {
		s.missingOnce.Do(func() { close(s.missingCh) })
	}
}

func (s *scopedTorrentStorage) recordSeedingMissing(err error) {
	s.mu.Lock()
	s.recordSeedingMissingLocked(err)
	s.mu.Unlock()
}

func (s *scopedTorrentStorage) SeedingMissingCh() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.missingCh
}

func (s *scopedTorrentStorage) SeedingMissingErr() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.missingErr
}

func (s *scopedTorrentStorage) VerifySeedingFilesPresent() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	closed, missingErr, fs, targetDir := s.mode == storageModeClosed, s.missingErr, s.fs, s.targetDir
	var checks []layoutFile
	if !closed && missingErr == nil {
		checks = make([]layoutFile, 0, len(s.files))
		for _, f := range s.files {
			if f.selected && !f.isPadding {
				checks = append(checks, f.layoutFile)
			}
		}
	}
	s.mu.RUnlock()
	if closed {
		return ErrStorageClosed
	}
	if missingErr != nil {
		return missingErr
	}
	for _, f := range checks {
		sz, exists, err := statFileSizeAt(fs, targetDir, f.relPath)
		if err != nil {
			return err
		}
		if !exists || (f.length > 0 && sz < f.length) {
			missingErr = seedingMissingErr(f.relPath)
			s.recordSeedingMissing(missingErr)
			return missingErr
		}
	}
	return nil
}

func (s *scopedTorrentStorage) OpenTorrent(ctx context.Context, _ *metainfo.Info, _ metainfo.Hash) (storage.TorrentImpl, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return storage.TorrentImpl{}, err
		}
	}
	if s.sessionCtx != nil {
		if err := s.sessionCtx.Err(); err != nil {
			return storage.TorrentImpl{}, err
		}
	}
	s.mu.RLock()
	closed := s.mode == storageModeClosed
	s.mu.RUnlock()
	if closed {
		return storage.TorrentImpl{}, ErrStorageClosed
	}
	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl {
			return &scopedPiece{s: s, p: p}
		},
		Close:        s.Close,
		CloseWriters: s.CloseOpenHandles,
	}, nil
}

func (s *scopedTorrentStorage) ApplySelection(selected []bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == storageModeClosed {
		return ErrStorageClosed
	}
	if s.mode != storageModeDownloading {
		return ports.ErrReadOnly
	}
	if len(selected) != len(s.files) {
		return fmt.Errorf("%w: selection length mismatch", ports.ErrInvalidArgument)
	}
	selectedCount := 0
	for i, want := range selected {
		if s.files[i].isPadding {
			continue
		}
		if want {
			selectedCount++
		}
	}
	if selectedCount == 0 {
		return fmt.Errorf("%w: %w", ErrEmptySelection, ports.ErrInvalidArgument)
	}

	var toClose []ports.RandomAccessFile
	var toCloseSinks []ports.ReadableDiskSink
	for i, want := range selected {
		if s.files[i].isPadding {
			continue
		}
		if s.files[i].selected && !want {
			if s.files[i].raf != nil {
				toClose = append(toClose, s.files[i].raf)
				s.files[i].raf = nil
				s.files[i].rafReadOnly = false
			}
			if s.files[i].sink != nil {
				toCloseSinks = append(toCloseSinks, s.files[i].sink)
				s.files[i].sink = nil
			}
		}
		s.files[i].selected = want
	}
	if len(toCloseSinks) > 0 {
		flushCtx, cancel := context.WithTimeout(s.fallbackSessionCtx(), defaultStopAnnounceCap)
		for _, sink := range toCloseSinks {
			_ = sink.Flush(flushCtx)
			_ = sink.Close()
		}
		cancel()
	}
	for _, raf := range toClose {
		_ = raf.Close()
	}
	return nil
}

func (s *scopedTorrentStorage) SelectedPieceMask() []bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	mask := make([]bool, s.numPieces)
	if s.pieceLength <= 0 {
		return mask
	}
	for _, f := range s.files {
		if !f.selected || f.isPadding || f.length == 0 {
			continue
		}
		begin := int(f.offset / s.pieceLength)
		end := int((f.offset + f.length - 1) / s.pieceLength)
		for p := begin; p <= end && p < s.numPieces; p++ {
			mask[p] = true
		}
	}
	return mask
}

func (s *scopedTorrentStorage) TotalSelectedBytes() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var total int64
	for _, f := range s.files {
		if f.selected && !f.isPadding {
			total += f.length
		}
	}
	return total
}

// SelectedCompletedBytesByFile accepts a pre-snapshotted completion mask so callers never invoke torrent.Client callbacks under s.mu (ABBA lock order).
func (s *scopedTorrentStorage) SelectedCompletedBytesByFile(complete []bool) (int64, []int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	perFile := make([]int64, len(s.files))
	if s.pieceLength <= 0 {
		return 0, perFile
	}
	var total int64
	limit := min(s.numPieces, len(complete))
	for i, f := range s.files {
		if !f.selected || f.isPadding || f.length <= 0 {
			continue
		}
		var fileDone int64
		begin := int(f.offset / s.pieceLength)
		end := int((f.offset + f.length - 1) / s.pieceLength)
		for pi := begin; pi <= end && pi < limit; pi++ {
			if !complete[pi] {
				continue
			}
			pStart := int64(pi) * s.pieceLength
			pEnd := min(pStart+s.pieceLength, s.totalLength)
			oStart := max(pStart, f.offset)
			oEnd := min(pEnd, f.offset+f.length)
			if oEnd > oStart {
				fileDone += oEnd - oStart
			}
		}
		fileDone = clampInt64(fileDone, 0, f.length)
		perFile[i] = fileDone
		total += fileDone
	}
	return total, perFile
}

func (s *scopedTorrentStorage) SelectedCompletedBytes(complete []bool) int64 {
	total, _ := s.SelectedCompletedBytesByFile(complete)
	return total
}

func (s *scopedTorrentStorage) SyncAndReleaseForFinalize() error {
	return s.SyncAndReleaseForFinalizeContext(s.fallbackSessionCtx())
}

// SyncAndReleaseForFinalizeContext flushes/syncs and closes all .part handles (creating zero-length selected files) so scheduler.Finalizer can rename on Windows; nil ctx uses s.sessionCtx.
func (s *scopedTorrentStorage) SyncAndReleaseForFinalizeContext(ctx context.Context) error {
	if ctx == nil {
		ctx = s.fallbackSessionCtx()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == storageModeClosed {
		return ErrStorageClosed
	}
	var errs []error
	for i := range s.files {
		f := &s.files[i]
		if f.sink != nil || f.raf != nil {
			errs = append(errs, closeFileStateHandlesLocked(ctx, f, true)...)
			continue
		}
		if f.selected && !f.isPadding && f.length == 0 && s.mode == storageModeDownloading {
			errs = append(errs, s.ensureEmptyPartFileLocked(f.partDest))
		}
	}
	if s.mode == storageModeDownloading {
		s.mode = storageModeFinalizing
	}
	return errors.Join(errs...)
}

func (s *scopedTorrentStorage) ensureEmptyPartFileLocked(partDest pathalg.LocalRootedDest) error {
	if !s.workDirEnsured {
		if err := s.fs.EnsureRoot(s.workDir, defaultDirPerm); err != nil {
			return err
		}
		s.workDirEnsured = true
	}
	raf, err := s.fs.OpenRandomAccess(s.workDir, partDest, defaultFilePerm)
	if err != nil {
		return err
	}
	return errors.Join(raf.Sync(), raf.Close())
}

func (s *scopedTorrentStorage) SetSyncOnClose(sync bool) {
	s.mu.Lock()
	s.syncOnClose = sync
	s.mu.Unlock()
}

func (s *scopedTorrentStorage) SyncAndCloseWriters() error {
	return s.SyncAndCloseWritersContext(s.fallbackSessionCtx())
}

func (s *scopedTorrentStorage) SyncAndCloseWritersContext(ctx context.Context) error {
	if ctx == nil {
		ctx = s.fallbackSessionCtx()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == storageModeClosed {
		return nil
	}
	shouldSync := s.mode == storageModeDownloading
	var errs []error
	for i := range s.files {
		errs = append(errs, closeFileStateHandlesLocked(ctx, &s.files[i], shouldSync)...)
	}
	return errors.Join(errs...)
}

func closeFileStateHandlesLocked(ctx context.Context, f *scopedFileState, shouldSync bool) []error {
	var errs []error
	if f.sink != nil {
		if shouldSync {
			if ctx == nil {
				ctx = context.Background()
			}
			errs = append(errs, f.sink.FlushAndSync(ctx))
		}
		errs = append(errs, f.sink.Close())
		f.sink = nil
	}
	if f.raf != nil {
		if shouldSync && !f.rafReadOnly {
			errs = append(errs, f.raf.Sync())
		}
		errs = append(errs, f.raf.Close())
		f.raf = nil
		f.rafReadOnly = false
	}
	return errs
}

func (s *scopedTorrentStorage) ApplyFinalizedAndEnterSeeding(finalFiles []task.TaskFile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == storageModeClosed {
		return ErrStorageClosed
	}
	if len(finalFiles) > 0 {
		byIndex := make(map[int]task.TaskFile, len(finalFiles))
		for _, tf := range finalFiles {
			if tf.Index < 0 || !tf.RelPath.IsValid() {
				return fmt.Errorf("%w: invalid finalized task file index=%d", ports.ErrInvalidArgument, tf.Index)
			}
			byIndex[tf.Index] = tf
		}
		for i := range s.files {
			f := &s.files[i]
			if f.isPadding {
				continue
			}
			if tf, ok := byIndex[f.index]; ok {
				f.relPath = tf.RelPath
			}
		}
	}
	var errs []error
	for i := range s.files {
		errs = append(errs, closeFileStateHandlesLocked(s.fallbackSessionCtx(), &s.files[i], false)...)
	}
	s.mode = storageModeSeeding
	return errors.Join(errs...)
}

func (s *scopedTorrentStorage) EnterSeedingMode() error {
	return s.ApplyFinalizedAndEnterSeeding(nil)
}

func (s *scopedTorrentStorage) CloseOpenHandles() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	shouldFlush := s.mode == storageModeDownloading
	var errs []error
	for i := range s.files {
		f := &s.files[i]
		if f.sink != nil {
			if shouldFlush {
				errs = append(errs, f.sink.Flush(s.fallbackSessionCtx()))
			}
			errs = append(errs, f.sink.Close())
			f.sink = nil
		}
		if f.raf != nil {
			errs = append(errs, f.raf.Close())
			f.raf = nil
			f.rafReadOnly = false
		}
	}
	return errors.Join(errs...)
}

func (s *scopedTorrentStorage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	shouldSync := s.syncOnClose && s.mode == storageModeDownloading
	s.mode = storageModeClosed
	var syncCtx context.Context
	var cancel context.CancelFunc
	if shouldSync {
		syncCtx, cancel = context.WithTimeout(context.WithoutCancel(s.fallbackSessionCtx()), defaultStopAnnounceCap)
		defer cancel()
	}
	var errs []error
	for i := range s.files {
		errs = append(errs, closeFileStateHandlesLocked(syncCtx, &s.files[i], shouldSync)...)
	}
	clear(s.boundaryPieces)
	s.boundaryBytes = 0
	return errors.Join(errs...)
}

func (s *scopedTorrentStorage) firstFileIndexLocked(absOff int64) int {
	lo, hi := 0, len(s.files)
	for lo < hi {
		mid := lo + (hi-lo)/2
		f := s.files[mid]
		if f.offset+f.length <= absOff {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func (s *scopedTorrentStorage) openSinkForWriteLocked(idx int) (ports.ReadableDiskSink, error) {
	f := &s.files[idx]
	if f.sink != nil {
		return f.sink, nil
	}
	if f.raf != nil {
		closeErr := f.raf.Close()
		f.raf = nil
		f.rafReadOnly = false
		if closeErr != nil {
			return nil, closeErr
		}
	}
	rawSink, err := s.sinkFactory.OpenSink(s.sessionCtx, ports.DiskSinkConfig{
		Dir:         s.workDir,
		Dest:        f.partDest,
		TotalLength: f.length,
		Preallocate: false,
	})
	if err != nil {
		return nil, err
	}
	readable, ok := rawSink.(ports.ReadableDiskSink)
	if !ok {
		_ = rawSink.Close()
		return nil, fmt.Errorf("%w: disk sink does not support ReadableDiskSink", ports.ErrInvalidArgument)
	}
	s.workDirEnsured = true
	f.sink = readable
	return readable, nil
}

func (s *scopedTorrentStorage) openFileForWriteLocked(idx int) (ports.RandomAccessFile, error) {
	f := &s.files[idx]
	if f.raf != nil {
		if !f.rafReadOnly {
			return f.raf, nil
		}
		closeErr := f.raf.Close()
		f.raf = nil
		f.rafReadOnly = false
		if closeErr != nil {
			return nil, closeErr
		}
	}
	if !s.workDirEnsured {
		if err := s.fs.EnsureRoot(s.workDir, defaultDirPerm); err != nil {
			return nil, err
		}
		s.workDirEnsured = true
	}
	raf, err := s.fs.OpenRandomAccess(s.workDir, f.partDest, defaultFilePerm)
	if err != nil {
		return nil, err
	}
	f.raf = raf
	f.rafReadOnly = false
	return raf, nil
}

func (s *scopedTorrentStorage) openFileForReadLocked(idx int) (ports.RandomAccessFile, error) {
	f := &s.files[idx]
	if f.raf != nil {
		return f.raf, nil
	}
	dir := s.workDir
	dest := f.partDest
	if s.mode == storageModeSeeding {
		dir = s.targetDir
		dest = f.relPath
	}
	// Open strictly read-only without creating missing files or parent directories; return io.EOF while downloading
	// so anacrolix/torrent treats missing .part files as incomplete, or ErrSeedingFileMissing while seeding.
	raf, err := s.fs.OpenRandomAccessReadOnly(dir, dest)
	if errors.Is(err, ports.ErrNotFound) {
		if s.mode == storageModeSeeding {
			missingErr := seedingMissingErr(f.relPath)
			s.recordSeedingMissingLocked(missingErr)
			return nil, missingErr
		}
		return nil, io.EOF
	}
	if err != nil {
		return nil, err
	}
	f.raf = raf
	f.rafReadOnly = true
	return raf, nil
}

func (s *scopedTorrentStorage) writeBoundaryLocked(pieceIdx int, pieceRelOff int64, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	bp := s.boundaryPieces[pieceIdx]
	need := int64(len(data))
	if bp != nil {
		need = bp.additionalBytes(pieceRelOff, int64(len(data)))
	}
	if err := s.evictBoundaryCacheLocked(pieceIdx, need); err != nil {
		return err
	}
	if bp == nil {
		bp = newBoundaryPieceBuf()
		s.boundaryPieces[pieceIdx] = bp
	}
	s.boundaryBytes += bp.writeAt(data, pieceRelOff)
	return nil
}

func (s *scopedTorrentStorage) evictBoundaryCacheLocked(keepPieceIdx int, need int64) error {
	capBytes := s.maxBoundaryBytes
	if capBytes <= 0 {
		capBytes = maxUnselectedBoundaryCacheBytes
	}
	if s.boundaryBytes+need <= capBytes {
		return nil
	}
	for pi, bp := range s.boundaryPieces {
		if s.boundaryBytes+need <= capBytes {
			return nil
		}
		if pi == keepPieceIdx {
			continue
		}
		if pi >= 0 && pi < len(s.completed) && s.completed[pi] == pieceCompletionComplete {
			s.evictSingleBoundaryPieceLocked(pi, bp)
		}
	}
	for pi, bp := range s.boundaryPieces {
		if s.boundaryBytes+need <= capBytes {
			return nil
		}
		if pi == keepPieceIdx {
			continue
		}
		s.evictSingleBoundaryPieceLocked(pi, bp)
	}
	if s.boundaryBytes+need > capBytes {
		return fmt.Errorf("%w: cross-file boundary cache exceeds %d byte cap", ports.ErrInsufficientSpace, capBytes)
	}
	return nil
}

func (s *scopedTorrentStorage) evictSingleBoundaryPieceLocked(pi int, bp *boundaryPieceBuf) {
	s.boundaryBytes -= bp.bytes
	if s.boundaryBytes < 0 {
		s.boundaryBytes = 0
	}
	delete(s.boundaryPieces, pi)
	if pi >= 0 && pi < len(s.completed) {
		s.completed[pi] = pieceCompletionIncomplete
	}
}

func (s *scopedTorrentStorage) statSelectedFileLocked(idx int) (int64, bool, error) {
	f := &s.files[idx]
	if f.sink != nil {
		sz, err := f.sink.Size(s.fallbackSessionCtx())
		if err != nil {
			return 0, false, err
		}
		return sz, true, nil
	}
	if f.raf != nil {
		sz, err := f.raf.Size()
		if err != nil {
			return 0, false, err
		}
		return sz, true, nil
	}
	dir := s.workDir
	dest := f.partDest
	if s.mode == storageModeSeeding {
		dir = s.targetDir
		dest = f.relPath
	}
	return statFileSizeAt(s.fs, dir, dest)
}
