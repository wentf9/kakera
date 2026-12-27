package scheduler

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const recheckCopyBufBytes = 32 * 1024

type recheckProgressUpdate struct {
	Bitfield             []byte
	PieceLength          int64
	NumPieces            int
	TotalLength          int64
	CompletedLength      int64
	FileCompletedLengths []int64
	ResetSegments        bool
	ClearCompletedAt     bool
}

type recheckReport struct {
	Complete        bool
	StagedForRepair bool
	Progress        *recheckProgressUpdate
	Err             error
	ErrKind         task.ErrorKind
	Message         string
}

type btRecheckFile struct {
	index     int
	offset    int64
	length    int64
	padding   bool
	selected  bool
	relPath   pathalg.LocalRootedDest
	diskDest  pathalg.LocalRootedDest
	exists    bool
	isRegular bool
	size      int64
}

type btPieceReader struct {
	files      []btRecheckFile
	openIdx    int
	openReader io.ReadCloser
	openOffset int64
	buf        []byte
}

func newBTPieceReader(files []btRecheckFile) *btPieceReader {
	return &btPieceReader{files: files, openIdx: -1, buf: make([]byte, recheckCopyBufBytes)}
}

func (r *btPieceReader) Close() {
	if r.openReader != nil {
		_ = r.openReader.Close()
		r.openReader = nil
	}
	r.openIdx, r.openOffset = -1, 0
}

func (r *btPieceReader) hashFileSpan(ctx context.Context, root ports.RootHandle, hasher hash.Hash, fileIdx int, sliceStart, sliceLen int64) error {
	if sliceLen <= 0 {
		return nil
	}
	if r.files[fileIdx].padding {
		return copyExactWithContext(ctx, hasher, zeroReader{}, sliceLen, r.buf)
	}
	if r.openIdx != fileIdx || sliceStart < r.openOffset {
		r.Close()
		rc, err := root.OpenRead(r.files[fileIdx].diskDest)
		if err != nil {
			return err
		}
		r.openReader, r.openIdx, r.openOffset = rc, fileIdx, 0
	}
	if skip := sliceStart - r.openOffset; skip > 0 {
		if err := copyExactWithContext(ctx, io.Discard, r.openReader, skip, r.buf); err != nil {
			r.Close()
			return err
		}
		r.openOffset += skip
	}
	if err := copyExactWithContext(ctx, hasher, r.openReader, sliceLen, r.buf); err != nil {
		r.Close()
		return err
	}
	r.openOffset += sliceLen
	return nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func copyExactWithContext(ctx context.Context, dst io.Writer, src io.Reader, n int64, buf []byte) error {
	for n > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		nr, rErr := src.Read(buf[:min(n, int64(len(buf)))])
		if nr > 0 {
			if _, wErr := dst.Write(buf[:nr]); wErr != nil {
				return wErr
			}
			n -= int64(nr)
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) && n == 0 {
				return nil
			}
			if errors.Is(rErr, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return rErr
		}
	}
	return nil
}

func verifyBitTorrentRecheck(
	ctx context.Context,
	fs ports.ScopedRootFS,
	partSuffix string,
	t *task.Task,
	wasFinalized bool,
	protectedParts map[partPathKey]struct{},
	onProgress func(verified int64),
) recheckReport {
	if ctx == nil || fs == nil || t == nil {
		return recheckFailReport(ErrInvalidConfig, task.ErrorUnknown, "invalid BitTorrent recheck arguments")
	}
	if err := ctx.Err(); err != nil {
		return recheckFailReport(err, errorKindFromErr(err), err.Error())
	}
	meta, err := task.ParseTorrentMeta(t.MetaBlob)
	if err != nil {
		return recheckFailReport(err, errorKindFromErr(err), "invalid torrent metadata: "+err.Error())
	}
	if len(t.Files) != len(meta.Files) {
		return recheckFailReport(ErrInvalidOption, task.ErrorUnknown, fmt.Sprintf("torrent file count mismatch: task=%d meta=%d", len(t.Files), len(meta.Files)))
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	diskDir := workDir
	if wasFinalized {
		diskDir = t.TargetDir
	}
	files, err := buildBTRecheckFiles(fs, diskDir, partSuffix, t, meta, wasFinalized)
	if err != nil {
		return recheckFailReport(err, errorKindFromErr(err), err.Error())
	}
	numPieces := len(meta.Pieces) / 20
	if numPieces == 0 {
		return recheckReport{Complete: true, Progress: &recheckProgressUpdate{PieceLength: meta.PieceLength, TotalLength: meta.TotalLength, FileCompletedLengths: make([]int64, len(files))}}
	}
	validMask, reqCnt, badCnt, err := hashBTPieces(ctx, fs, diskDir, meta, files, numPieces, onProgress)
	if err != nil {
		return recheckFailReport(err, errorKindFromErr(err), err.Error())
	}
	progress := buildBTProgressUpdate(meta, files, validMask)
	if badCnt == 0 {
		return recheckReport{Complete: true, Progress: progress}
	}
	if !wasFinalized {
		msg := fmt.Sprintf("integrity check failed: %d/%d pieces invalid", badCnt, reqCnt)
		return recheckReport{Progress: progress, Err: ErrChecksumMismatch, ErrKind: task.ErrorChecksumMismatch, Message: redact.Text(msg)}
	}
	stagedAny, err := stageBTFilesForRepair(ctx, fs, workDir, partSuffix, t, files, protectedParts)
	if err != nil {
		if stagedAny {
			progress.ClearCompletedAt = true
		}
		return recheckReport{StagedForRepair: stagedAny, Progress: progress, Err: err, ErrKind: errorKindFromErr(err), Message: redact.Text(err.Error())}
	}
	progress.ClearCompletedAt = true
	msg := fmt.Sprintf("integrity check failed: %d/%d pieces invalid; intact data staged for incremental repair", badCnt, reqCnt)
	return recheckReport{StagedForRepair: true, Progress: progress, Err: ErrChecksumMismatch, ErrKind: task.ErrorChecksumMismatch, Message: redact.Text(msg)}
}

func buildBTRecheckFiles(fs ports.ScopedRootFS, diskDir pathalg.LocalDir, partSuffix string, t *task.Task, meta task.TorrentMeta, wasFinalized bool) ([]btRecheckFile, error) {
	files := make([]btRecheckFile, len(meta.Files))
	var offset int64
	for i, mf := range meta.Files {
		tf := t.Files[i]
		rf := btRecheckFile{index: tf.Index, offset: offset, length: mf.Length, padding: mf.Padding, selected: tf.Selected && !mf.Padding, relPath: tf.RelPath}
		offset += mf.Length
		if !mf.Padding {
			if wasFinalized {
				rf.diskDest = tf.RelPath
			} else {
				partDest, _, err := resolveTaskPartDest(fs, diskDir, t.ID, tf, partSuffix)
				if err != nil {
					return nil, err
				}
				rf.diskDest = partDest
			}
			var err error
			if rf.exists, rf.isRegular, rf.size, err = statEntryInRoot(fs, diskDir, rf.diskDest); err != nil {
				return nil, err
			}
		}
		files[i] = rf
	}
	return files, nil
}

func statEntryInRoot(fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (exists, isRegular bool, size int64, err error) {
	err = fs.WithRoot(dir, func(root ports.RootHandle) error {
		fi, lErr := root.Lstat(dest)
		if errors.Is(lErr, ports.ErrNotFound) {
			return nil
		}
		if lErr != nil {
			return lErr
		}
		exists, isRegular, size = true, !fi.IsDir && !fi.IsSymlink && fi.Mode.IsRegular(), fi.Size
		return nil
	})
	if errors.Is(err, ports.ErrNotFound) {
		return false, false, 0, nil
	}
	return exists, isRegular, size, err
}

func hasExistingNonPadFile(files []btRecheckFile) bool {
	for _, f := range files {
		if !f.padding && f.exists {
			return true
		}
	}
	return false
}

func hashBTPieces(
	ctx context.Context, fs ports.ScopedRootFS, diskDir pathalg.LocalDir,
	meta task.TorrentMeta, files []btRecheckFile, numPieces int, onProgress func(verified int64),
) (validMask []bool, requiredCount, invalidCount int, err error) {
	validMask = make([]bool, numPieces)
	var verified, lastReported int64
	report := func(force bool) {
		if onProgress != nil && (force || verified-lastReported >= verifyProgressStepBytes) {
			lastReported = verified
			onProgress(verified)
		}
	}
	run := func(root ports.RootHandle) error {
		reader := newBTPieceReader(files)
		defer reader.Close()
		hasher, startFile := sha1.New(), 0
		for p := range numPieces {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			pStart, pEnd := int64(p)*meta.PieceLength, min(int64(p)*meta.PieceLength+meta.PieceLength, meta.TotalLength)
			for startFile < len(files) && files[startFile].offset+files[startFile].length <= pStart {
				startFile++
			}
			cls := classifyPieceSpans(files, startFile, pStart, pEnd)
			if !cls.hasSelected {
				continue
			}
			requiredCount++
			ok, hErr := verifyOneBTPiece(ctx, root, reader, hasher, meta, p, files, startFile, pStart, pEnd, cls)
			if hErr != nil {
				return hErr
			}
			validMask[p] = ok
			if !ok {
				invalidCount++
			}
			verified += pEnd - pStart
			report(false)
		}
		return nil
	}
	if hasExistingNonPadFile(files) {
		err = fs.WithRoot(diskDir, run)
	} else {
		err = run(nil)
	}
	report(true)
	return validMask, requiredCount, invalidCount, err
}

type pieceSpanClass struct {
	hasSelected, hasUnselectedNonPad, unselectedAllPresent, selectedAllPresent bool
}

func classifyPieceSpans(files []btRecheckFile, startFile int, pStart, pEnd int64) pieceSpanClass {
	cls := pieceSpanClass{unselectedAllPresent: true, selectedAllPresent: true}
	for i := startFile; i < len(files) && files[i].offset < pEnd; i++ {
		f := files[i]
		sliceEnd := min(pEnd, f.offset+f.length) - f.offset
		if f.padding || sliceEnd <= 0 {
			continue
		}
		present := f.exists && f.isRegular && f.size >= sliceEnd
		if f.selected {
			cls.hasSelected = true
			cls.selectedAllPresent = cls.selectedAllPresent && present
		} else {
			cls.hasUnselectedNonPad = true
			cls.unselectedAllPresent = cls.unselectedAllPresent && present
		}
	}
	return cls
}

func verifyOneBTPiece(
	ctx context.Context, root ports.RootHandle, reader *btPieceReader, hasher hash.Hash,
	meta task.TorrentMeta, pieceIdx int, files []btRecheckFile, startFile int, pStart, pEnd int64, cls pieceSpanClass,
) (bool, error) {
	if cls.hasUnselectedNonPad && !cls.unselectedAllPresent {
		return cls.selectedAllPresent, nil
	}
	if !cls.selectedAllPresent {
		return false, nil
	}
	wantHash, ok := meta.PieceHash(pieceIdx)
	if !ok {
		return false, fmt.Errorf("%w: missing hash for piece %d", task.ErrInvalidTorrent, pieceIdx)
	}
	hasher.Reset()
	for i := startFile; i < len(files) && files[i].offset < pEnd; i++ {
		f := files[i]
		spanStart, spanEnd := max(pStart, f.offset), min(pEnd, f.offset+f.length)
		if spanEnd <= spanStart {
			continue
		}
		if err := reader.hashFileSpan(ctx, root, hasher, i, spanStart-f.offset, spanEnd-spanStart); err != nil {
			if ctx.Err() != nil || errors.Is(err, ports.ErrPathEscape) {
				return false, err
			}
			return false, nil
		}
	}
	return bytes.Equal(hasher.Sum(nil), wantHash[:]), nil
}

func buildBTProgressUpdate(meta task.TorrentMeta, files []btRecheckFile, validMask []bool) *recheckProgressUpdate {
	numPieces := len(validMask)
	bitfield := make([]byte, (numPieces+7)/8)
	fileCompleted := make([]int64, len(files))
	startFile := 0
	for p, valid := range validMask {
		if !valid {
			continue
		}
		bitfield[p/8] |= 1 << uint(7-(p%8))
		pStart := int64(p) * meta.PieceLength
		pEnd := min(pStart+meta.PieceLength, meta.TotalLength)
		for startFile < len(files) && files[startFile].offset+files[startFile].length <= pStart {
			startFile++
		}
		for i := startFile; i < len(files) && files[i].offset < pEnd; i++ {
			f := files[i]
			if ov := min(pEnd, f.offset+f.length) - max(pStart, f.offset); f.selected && !f.padding && ov > 0 {
				fileCompleted[i] += ov
			}
		}
	}
	var totalCompleted int64
	for i, f := range files {
		if fileCompleted[i] > f.length {
			fileCompleted[i] = f.length
		}
		if f.selected && !f.padding {
			totalCompleted += fileCompleted[i]
		}
	}
	return &recheckProgressUpdate{
		Bitfield: bitfield, PieceLength: meta.PieceLength, NumPieces: numPieces,
		TotalLength: meta.TotalLength, CompletedLength: totalCompleted, FileCompletedLengths: fileCompleted,
	}
}

type btRepairMove struct {
	file     btRecheckFile
	partDest pathalg.LocalRootedDest
}

func collectBTRepairMoves(
	fs ports.ScopedRootFS, workDir pathalg.LocalDir, partSuffix string,
	files []btRecheckFile, protectedParts map[partPathKey]struct{},
) ([]btRepairMove, error) {
	flavor := fs.LocalPathFlavor()
	var moves []btRepairMove
	for _, f := range files {
		if !f.selected || f.padding {
			continue
		}
		partDest, err := f.relPath.WithSuffix(partSuffix)
		if err != nil {
			return nil, mapPathErr(err)
		}
		if _, protected := protectedParts[makePartPathKey(workDir, partDest, flavor)]; protected {
			return nil, fmt.Errorf("%w: cannot stage %s for repair: .part path is protected by another active task", ErrIllegalState, f.relPath.SlashPath())
		}
		if f.exists && f.isRegular {
			moves = append(moves, btRepairMove{file: f, partDest: partDest})
		}
	}
	return moves, nil
}

func moveBTRepairFile(
	ctx context.Context, fs ports.ScopedRootFS, workDir pathalg.LocalDir, t *task.Task, m btRepairMove,
) (sourceRemoved bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := ensureParentDirs(fs, workDir, m.partDest); err != nil {
		return false, err
	}
	if err := fs.RenameAcrossDirs(t.TargetDir, m.file.relPath, workDir, m.partDest); err == nil {
		return true, nil
	} else if !errors.Is(err, ports.ErrCrossVolume) {
		return false, err
	}
	if err := copyFileCrossVolumeToPart(ctx, fs, t.ID, t.TargetDir, m.file.relPath, workDir, m.partDest, m.file.index); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		_ = removeIfPresent(fs, workDir, m.partDest)
		return false, err
	}
	if err := removeIfPresent(fs, t.TargetDir, m.file.relPath); err != nil {
		if exists, sErr := fileExistsInRoot(fs, t.TargetDir, m.file.relPath); sErr == nil && exists {
			_ = removeIfPresent(fs, workDir, m.partDest)
			return false, err
		}
		return true, err
	}
	return true, nil
}

func stageBTFilesForRepair(
	ctx context.Context, fs ports.ScopedRootFS, workDir pathalg.LocalDir, partSuffix string,
	t *task.Task, files []btRecheckFile, protectedParts map[partPathKey]struct{},
) (bool, error) {
	moves, err := collectBTRepairMoves(fs, workDir, partSuffix, files, protectedParts)
	if err != nil || len(moves) == 0 {
		return false, err
	}
	if err := fs.EnsureRoot(workDir, defaultDirPerm); err != nil {
		return false, err
	}
	var moved []btRepairMove
	for _, m := range moves {
		sourceRemoved, moveErr := moveBTRepairFile(ctx, fs, workDir, t, m)
		if sourceRemoved {
			moved = append(moved, m)
		}
		if moveErr != nil {
			return rollbackStagedBTFiles(fs, workDir, t, moved) != nil, moveErr
		}
	}
	return len(moved) > 0, nil
}

func rollbackStagedBTFiles(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	t *task.Task,
	moved []btRepairMove,
) error {
	if len(moved) == 0 {
		return nil
	}
	var errs []error
	for i := len(moved) - 1; i >= 0; i-- {
		if err := rollbackSingleBTFile(fs, workDir, t, moved[i]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func rollbackSingleBTFile(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	t *task.Task,
	m btRepairMove,
) error {
	targetExists, err := fileExistsInRoot(fs, t.TargetDir, m.file.relPath)
	if err != nil {
		return err
	}
	if targetExists {
		return fmt.Errorf("%w: rollback destination %s already exists", ErrFileConflict, m.file.relPath.SlashPath())
	}
	if err := ensureParentDirs(fs, t.TargetDir, m.file.relPath); err != nil {
		return err
	}
	if err := fs.RenameAcrossDirs(workDir, m.partDest, t.TargetDir, m.file.relPath); err == nil {
		return nil
	} else if !errors.Is(err, ports.ErrCrossVolume) {
		return err
	}
	if err := copyFileCrossVolumeToPart(context.Background(), fs, t.ID, workDir, m.partDest, t.TargetDir, m.file.relPath, m.file.index); err != nil {
		return err
	}
	return removeIfPresent(fs, workDir, m.partDest)
}

func stageSingleBTFileForRepair(
	ctx context.Context,
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	t *task.Task,
	tf task.TaskFile,
	partDest pathalg.LocalRootedDest,
	preserveTarget bool,
) error {
	if err := ensureParentDirs(fs, workDir, partDest); err != nil {
		return err
	}
	if !preserveTarget {
		if err := fs.RenameAcrossDirs(t.TargetDir, tf.RelPath, workDir, partDest); err == nil {
			return nil
		} else if !errors.Is(err, ports.ErrCrossVolume) {
			return err
		}
	}
	if err := copyFileCrossVolumeToPart(ctx, fs, t.ID, t.TargetDir, tf.RelPath, workDir, partDest, tf.Index); err != nil {
		return err
	}
	if preserveTarget {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return removeIfPresent(fs, t.TargetDir, tf.RelPath)
}

func copyFileCrossVolumeToPart(
	ctx context.Context, fs ports.ScopedRootFS, id task.TaskID,
	srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest, fileIndex int,
) error {
	stagingDest, err := stagingDestFor(id, fileIndex, dstDest)
	if err != nil {
		return mapPathErr(err)
	}
	if err := removeIfPresent(fs, dstDir, stagingDest); err != nil {
		return err
	}
	return fs.WithRoot(srcDir, func(srcRoot ports.RootHandle) error {
		src, openErr := srcRoot.OpenRead(srcDest)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = src.Close() }()
		return fs.WithRoot(dstDir, func(dstRoot ports.RootHandle) error {
			return writeSyncRenameInRoot(ctx, src, dstRoot, stagingDest, dstDest)
		})
	})
}

func recheckFailReport(err error, kind task.ErrorKind, msg string) recheckReport {
	return recheckReport{Err: err, ErrKind: kind, Message: redact.Text(msg)}
}
