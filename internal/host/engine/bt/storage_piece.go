package bt

import (
	"errors"
	"fmt"
	"io"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

type scopedPiece struct {
	s *scopedTorrentStorage
	p metainfo.Piece
}

var _ storage.PieceImpl = (*scopedPiece)(nil)

func (sp *scopedPiece) WriteAt(data []byte, off int64) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if sp.s.dlLimiter != nil {
		if err := sp.s.dlLimiter.WaitN(sp.s.sessionCtx, int64(len(data))); err != nil {
			return 0, err
		}
	}
	if sp.s.globalDownloadLim != nil {
		if gl := sp.s.globalDownloadLim(); gl != nil {
			if err := gl.WaitN(sp.s.sessionCtx, int64(len(data))); err != nil {
				return 0, err
			}
		}
	}
	pieceOff := sp.p.Offset()
	pieceLen := sp.p.Length()
	if off < 0 || off+int64(len(data)) > pieceLen {
		return 0, fmt.Errorf("%w: piece write [%d, %d) out of piece bounds %d", ports.ErrInvalidArgument, off, off+int64(len(data)), pieceLen)
	}

	if n, handled, err := sp.tryWriteFastRLocked(pieceOff, off, data); handled {
		return n, err
	}

	sp.s.mu.Lock()
	defer sp.s.mu.Unlock()
	if sp.s.mode == storageModeClosed {
		return 0, ErrStorageClosed
	}
	if sp.s.mode != storageModeDownloading {
		return 0, ports.ErrReadOnly
	}

	return sp.writeAcrossFilesLocked(pieceOff, off, data)
}

func (sp *scopedPiece) tryWriteFastRLocked(pieceOff, off int64, data []byte) (int, bool, error) {
	sp.s.mu.RLock()
	defer sp.s.mu.RUnlock()

	if sp.s.mode == storageModeClosed {
		return 0, true, ErrStorageClosed
	}
	if sp.s.mode != storageModeDownloading {
		return 0, true, ports.ErrReadOnly
	}
	absStart := pieceOff + off
	absEnd := absStart + int64(len(data))
	idx := sp.s.firstFileIndexLocked(absStart)
	if !sp.canWriteFastRLocked(idx, absStart, absEnd) {
		return 0, false, nil
	}

	absPos := absStart
	remaining := data
	written := 0
	for len(remaining) > 0 && idx < len(sp.s.files) {
		f := &sp.s.files[idx]
		if f.length == 0 {
			idx++
			continue
		}
		if f.offset >= absPos+int64(len(remaining)) {
			break
		}
		fileOff := absPos - f.offset
		segLen := min(int64(len(remaining)), f.length-fileOff)
		chunk := remaining[:segLen]
		if !f.isPadding {
			if err := sp.writeToOpenFileRLocked(f, chunk, fileOff); err != nil {
				return written, true, err
			}
		}
		written += int(segLen)
		absPos += segLen
		remaining = remaining[segLen:]
		if fileOff+segLen >= f.length {
			idx++
		}
	}
	if len(remaining) > 0 {
		return written, true, io.ErrShortWrite
	}
	return written, true, nil
}

func (sp *scopedPiece) writeToOpenFileRLocked(f *scopedFileState, chunk []byte, fileOff int64) error {
	if f.sink != nil {
		return f.sink.Submit(sp.s.sessionCtx, fileOff, chunk)
	}
	n, err := f.raf.WriteAt(chunk, fileOff)
	if err != nil {
		return err
	}
	if n != len(chunk) {
		return io.ErrShortWrite
	}
	return nil
}

func (sp *scopedPiece) canWriteFastRLocked(startIdx int, absStart, absEnd int64) bool {
	pos := absStart
	for i := startIdx; pos < absEnd && i < len(sp.s.files); i++ {
		f := &sp.s.files[i]
		if f.length == 0 {
			continue
		}
		if f.offset >= absEnd {
			break
		}
		if !f.isPadding && !sp.fileReadyForFastWriteRLocked(f) {
			return false
		}
		fileOff := pos - f.offset
		segLen := min(absEnd-pos, f.length-fileOff)
		pos += segLen
	}
	return pos == absEnd
}

func (sp *scopedPiece) fileReadyForFastWriteRLocked(f *scopedFileState) bool {
	if !f.selected {
		return false
	}
	if sp.s.sinkFactory != nil {
		return f.sink != nil
	}
	return f.raf != nil && !f.rafReadOnly
}

func (sp *scopedPiece) writeAcrossFilesLocked(pieceOff, off int64, data []byte) (int, error) {
	absPos := pieceOff + off
	remaining := data
	written := 0
	idx := sp.s.firstFileIndexLocked(absPos)

	for len(remaining) > 0 && idx < len(sp.s.files) {
		f := &sp.s.files[idx]
		if f.length == 0 {
			idx++
			continue
		}
		if f.offset >= absPos+int64(len(remaining)) {
			break
		}
		fileOff := absPos - f.offset
		segLen := min(int64(len(remaining)), f.length-fileOff)
		chunk := remaining[:segLen]

		if err := sp.writeFileSegmentLocked(idx, absPos-pieceOff, fileOff, chunk); err != nil {
			return written, err
		}
		written += int(segLen)
		absPos += segLen
		remaining = remaining[segLen:]
		if fileOff+segLen >= f.length {
			idx++
		}
	}
	if len(remaining) > 0 {
		return written, io.ErrShortWrite
	}
	return written, nil
}

func (sp *scopedPiece) writeFileSegmentLocked(fileIdx int, pieceRelOff, fileOff int64, chunk []byte) error {
	f := &sp.s.files[fileIdx]
	if f.isPadding {
		return nil
	}
	if !f.selected {
		return sp.s.writeBoundaryLocked(sp.p.Index(), pieceRelOff, chunk)
	}
	if sp.s.sinkFactory != nil {
		sink, err := sp.s.openSinkForWriteLocked(fileIdx)
		if err != nil {
			return err
		}
		return sink.Submit(sp.s.sessionCtx, fileOff, chunk)
	}
	raf, err := sp.s.openFileForWriteLocked(fileIdx)
	if err != nil {
		return err
	}
	n, err := raf.WriteAt(chunk, fileOff)
	if err != nil {
		return err
	}
	if n != len(chunk) {
		return io.ErrShortWrite
	}
	return nil
}

func (sp *scopedPiece) ReadAt(dst []byte, off int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	pieceOff := sp.p.Offset()
	pieceLen := sp.p.Length()
	if off < 0 || off >= pieceLen {
		return 0, io.EOF
	}
	if off+int64(len(dst)) > pieceLen {
		dst = dst[:pieceLen-off]
	}

	if n, handled, err := sp.tryReadFastRLocked(pieceOff, off, dst); handled {
		if errors.Is(err, ErrSeedingFileMissing) {
			sp.s.recordSeedingMissing(err)
		}
		return n, err
	}

	sp.s.mu.Lock()
	defer sp.s.mu.Unlock()
	if sp.s.mode == storageModeClosed {
		return 0, ErrStorageClosed
	}
	if sp.s.mode == storageModeFinalizing {
		return 0, io.EOF
	}

	return sp.readAcrossFilesLocked(pieceOff, off, dst)
}

func (sp *scopedPiece) tryReadFastRLocked(pieceOff, off int64, dst []byte) (int, bool, error) {
	sp.s.mu.RLock()
	defer sp.s.mu.RUnlock()

	if sp.s.mode == storageModeClosed {
		return 0, true, ErrStorageClosed
	}
	if sp.s.mode == storageModeFinalizing {
		return 0, true, io.EOF
	}
	absStart := pieceOff + off
	absEnd := absStart + int64(len(dst))
	idx := sp.s.firstFileIndexLocked(absStart)
	if !sp.canReadFastRLocked(idx, absStart, absEnd) {
		return 0, false, nil
	}

	absPos := absStart
	remaining := dst
	totalRead := 0
	for len(remaining) > 0 && idx < len(sp.s.files) {
		f := &sp.s.files[idx]
		if f.length == 0 {
			idx++
			continue
		}
		if f.offset >= absPos+int64(len(remaining)) {
			break
		}
		fileOff := absPos - f.offset
		segLen := min(int64(len(remaining)), f.length-fileOff)
		target := remaining[:segLen]

		n, err := sp.readFileSegmentFastRLocked(f, absPos-pieceOff, fileOff, target)
		totalRead += n
		if missingErr, ok := sp.seedingMissingOnReadErr(f, n, segLen, err); ok {
			return totalRead, true, missingErr
		}
		if err != nil && (!errors.Is(err, io.EOF) || int64(n) < segLen) {
			return totalRead, true, err
		}
		if int64(n) < segLen {
			return totalRead, true, io.EOF
		}
		absPos += segLen
		remaining = remaining[segLen:]
		if fileOff+segLen >= f.length {
			idx++
		}
	}
	if len(remaining) > 0 {
		return totalRead, true, io.EOF
	}
	return totalRead, true, nil
}

func (sp *scopedPiece) canReadFastRLocked(startIdx int, absStart, absEnd int64) bool {
	pos := absStart
	for i := startIdx; pos < absEnd && i < len(sp.s.files); i++ {
		f := &sp.s.files[i]
		if f.length == 0 {
			continue
		}
		if f.offset >= absEnd {
			break
		}
		if !f.isPadding && f.selected && f.sink == nil && f.raf == nil {
			return false
		}
		fileOff := pos - f.offset
		segLen := min(absEnd-pos, f.length-fileOff)
		pos += segLen
	}
	return pos == absEnd
}

func (sp *scopedPiece) readFileSegmentFastRLocked(f *scopedFileState, pieceRelOff, fileOff int64, target []byte) (int, error) {
	if f.isPadding {
		clear(target)
		return len(target), nil
	}
	if !f.selected {
		bp, ok := sp.s.boundaryPieces[sp.p.Index()]
		if !ok {
			return 0, io.EOF
		}
		return bp.readAt(target, pieceRelOff)
	}
	if f.sink != nil {
		return f.sink.ReadAt(sp.s.sessionCtx, target, fileOff)
	}
	return f.raf.ReadAt(target, fileOff)
}

func (sp *scopedPiece) readAcrossFilesLocked(pieceOff, off int64, dst []byte) (int, error) {
	absPos := pieceOff + off
	remaining := dst
	totalRead := 0
	idx := sp.s.firstFileIndexLocked(absPos)

	for len(remaining) > 0 && idx < len(sp.s.files) {
		f := &sp.s.files[idx]
		if f.length == 0 {
			idx++
			continue
		}
		if f.offset >= absPos+int64(len(remaining)) {
			break
		}
		fileOff := absPos - f.offset
		segLen := min(int64(len(remaining)), f.length-fileOff)
		target := remaining[:segLen]

		n, err := sp.readFileSegmentLocked(idx, absPos-pieceOff, fileOff, target)
		totalRead += n
		if missingErr, ok := sp.seedingMissingOnReadErr(f, n, segLen, err); ok {
			sp.s.recordSeedingMissingLocked(missingErr)
			return totalRead, missingErr
		}
		if err != nil && (!errors.Is(err, io.EOF) || int64(n) < segLen) {
			return totalRead, err
		}
		if int64(n) < segLen {
			return totalRead, io.EOF
		}
		absPos += segLen
		remaining = remaining[segLen:]
		if fileOff+segLen >= f.length {
			idx++
		}
	}
	if len(remaining) > 0 {
		return totalRead, io.EOF
	}
	return totalRead, nil
}

func (sp *scopedPiece) readFileSegmentLocked(fileIdx int, pieceRelOff, fileOff int64, target []byte) (int, error) {
	f := &sp.s.files[fileIdx]
	if f.isPadding {
		clear(target)
		return len(target), nil
	}
	if !f.selected {
		bp, ok := sp.s.boundaryPieces[sp.p.Index()]
		if !ok {
			return 0, io.EOF
		}
		return bp.readAt(target, pieceRelOff)
	}
	if f.sink != nil {
		return f.sink.ReadAt(sp.s.sessionCtx, target, fileOff)
	}
	raf, err := sp.s.openFileForReadLocked(fileIdx)
	if err != nil {
		return 0, err
	}
	return raf.ReadAt(target, fileOff)
}

func (sp *scopedPiece) seedingMissingOnReadErr(f *scopedFileState, n int, segLen int64, err error) (error, bool) {
	if sp.s.mode != storageModeSeeding || f.isPadding || !f.selected {
		return nil, false
	}
	if (int64(n) < segLen && (err == nil || errors.Is(err, io.EOF))) || errors.Is(err, ports.ErrNotFound) {
		return seedingMissingErr(f.relPath), true
	}
	return nil, false
}

func (sp *scopedPiece) MarkComplete() error {
	sp.s.mu.Lock()
	defer sp.s.mu.Unlock()
	if sp.s.mode == storageModeClosed {
		return ErrStorageClosed
	}
	idx := sp.p.Index()
	if idx >= 0 && idx < len(sp.s.completed) {
		sp.s.completed[idx] = pieceCompletionComplete
	}
	return nil
}

func (sp *scopedPiece) MarkNotComplete() error {
	sp.s.mu.Lock()
	defer sp.s.mu.Unlock()
	if sp.s.mode == storageModeClosed {
		return ErrStorageClosed
	}
	idx := sp.p.Index()
	if idx >= 0 && idx < len(sp.s.completed) {
		if sp.s.mode == storageModeSeeding && sp.s.completed[idx] == pieceCompletionComplete {
			return nil
		}
		sp.s.completed[idx] = pieceCompletionIncomplete
	}
	return nil
}

func (sp *scopedPiece) Completion() storage.Completion {
	comp, missingErr := sp.completionRLocked()
	if missingErr != nil {
		sp.s.recordSeedingMissing(missingErr)
	}
	return comp
}

func (sp *scopedPiece) completionRLocked() (storage.Completion, error) {
	sp.s.mu.RLock()
	defer sp.s.mu.RUnlock()
	if sp.s.mode == storageModeClosed {
		return storage.Completion{Err: ErrStorageClosed}, nil
	}
	idx := sp.p.Index()
	if idx < 0 || idx >= len(sp.s.completed) {
		return storage.Completion{Ok: true, Complete: false}, nil
	}
	switch sp.s.completed[idx] {
	case pieceCompletionComplete:
		return storage.Completion{Ok: true, Complete: true}, nil
	case pieceCompletionIncomplete:
		return storage.Completion{Ok: true, Complete: false}, nil
	default:
		return sp.probeInitialCompletionRLocked()
	}
}

func (sp *scopedPiece) probeInitialCompletionRLocked() (storage.Completion, error) {
	pStart := sp.p.Offset()
	pEnd := pStart + sp.p.Length()
	if pEnd <= pStart {
		return storage.Completion{Ok: true, Complete: true}, nil
	}
	idx := sp.s.firstFileIndexLocked(pStart)
	hasSelected := false

	for i := idx; i < len(sp.s.files); i++ {
		f := &sp.s.files[i]
		if f.offset >= pEnd {
			break
		}
		if f.length == 0 || f.isPadding {
			continue
		}
		if !f.selected {
			if _, ok := sp.s.boundaryPieces[sp.p.Index()]; !ok {
				return storage.Completion{Ok: true, Complete: false}, nil
			}
			continue
		}
		hasSelected = true
		needEnd := min(pEnd, f.offset+f.length) - f.offset
		sz, exists, err := sp.s.statSelectedFileLocked(i)
		if err != nil {
			return storage.Completion{Err: err}, nil
		}
		if !exists || sz < needEnd {
			if sp.s.mode == storageModeSeeding {
				missingErr := seedingMissingErr(f.relPath)
				return storage.Completion{Err: missingErr}, missingErr
			}
			return storage.Completion{Ok: true, Complete: false}, nil
		}
	}
	if !hasSelected {
		return storage.Completion{Ok: true, Complete: false}, nil
	}
	// anacrolix/torrent contract: Ok=false triggers automatic SHA-1 verification of candidate on-disk data.
	return storage.Completion{Ok: false}, nil
}

func fileExistsAt(fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (bool, error) {
	_, ok, err := statFileSizeAt(fs, dir, dest)
	return ok, err
}

func statFileSizeAt(fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (int64, bool, error) {
	var size int64
	exists := false
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		fi, lErr := root.Lstat(dest)
		if errors.Is(lErr, ports.ErrNotFound) {
			return nil
		}
		if lErr != nil {
			return lErr
		}
		if fi.IsDir || fi.IsSymlink {
			return nil
		}
		size = fi.Size
		exists = true
		return nil
	})
	if errors.Is(err, ports.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return size, exists, nil
}
