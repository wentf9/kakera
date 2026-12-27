package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func addClampedInt64(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func segmentsOverlapRange(segs interval.Set, start, end int64) bool {
	if end <= start || segs.IsEmpty() {
		return false
	}
	for _, r := range segs.Ranges() {
		if r.Start >= end {
			break
		}
		if r.End > start {
			return true
		}
	}
	return false
}

func segmentCoverageInRange(segs interval.Set, start, end int64) (covered, localMaxEnd int64) {
	if end <= start || segs.IsEmpty() {
		return 0, 0
	}
	for _, r := range segs.Ranges() {
		if r.Start >= end {
			break
		}
		if r.End <= start {
			continue
		}
		ovStart := max(r.Start, start)
		ovEnd := min(r.End, end)
		covered += ovEnd - ovStart
		if relEnd := ovEnd - start; relEnd > localMaxEnd {
			localMaxEnd = relEnd
		}
	}
	return covered, localMaxEnd
}

func (s *Scheduler) isAnyMultiFileNonBTPartMissing(t *task.Task) (bool, error) {
	workDir := t.TempDir.OrElse(t.TargetDir)
	var vOffset int64
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		vStart := vOffset
		vEnd := vStart
		if tf.Length > 0 {
			vEnd = addClampedInt64(vStart, tf.Length)
			vOffset = vEnd
		}
		if tf.Length >= 0 && tf.CompletedLength == 0 && !segmentsOverlapRange(t.Progress.Segments, vStart, vEnd) {
			continue
		}
		partDest, err := tf.RelPath.WithSuffix(s.cfg.partSuffix)
		if err != nil {
			return false, mapPathErr(err)
		}
		exists, err := fileExistsInRoot(s.cfg.fs, workDir, partDest)
		if err != nil {
			return false, err
		}
		if !exists {
			return true, nil
		}
	}
	return false, nil
}

func resolveNonBTTarget(fs ports.ScopedRootFS, partSuffix string, t *task.Task, wasFinalized bool) (pathalg.LocalDir, pathalg.LocalRootedDest, error) {
	f := t.Files[0]
	if wasFinalized {
		return t.TargetDir, f.RelPath, nil
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	partDest, _, err := resolveTaskPartDest(fs, workDir, t.ID, f, partSuffix)
	return workDir, partDest, err
}

func verifyNonBTRecheck(
	ctx context.Context, fs ports.ScopedRootFS, partSuffix string, t *task.Task,
	eff option.EffectiveTaskOptions, wasFinalized bool, onProgress func(verified int64),
) recheckReport {
	if ctx == nil || fs == nil || t == nil || len(t.Files) == 0 {
		return recheckFailReport(ErrInvalidConfig, task.ErrorUnknown, "invalid recheck arguments")
	}
	if err := ctx.Err(); err != nil {
		return recheckFailReport(err, errorKindFromErr(err), err.Error())
	}
	if len(t.Files) > 1 {
		return verifyMultiFileNonBTRecheck(ctx, fs, partSuffix, t, eff, wasFinalized, onProgress)
	}
	dir, dest, err := resolveNonBTTarget(fs, partSuffix, t, wasFinalized)
	if err != nil {
		return recheckFailReport(err, errorKindFromErr(err), err.Error())
	}
	exists, isRegular, size, err := statEntryInRoot(fs, dir, dest)
	if err != nil {
		return recheckFailReport(err, errorKindFromErr(err), err.Error())
	}
	if !exists || !isRegular {
		return nonBTMissingOrNonRegularReport(dest, exists, t, wasFinalized)
	}
	if cs, ok := eff.Checksum.Get(); ok && cs.IsValid() {
		return checkNonBTWithDigest(ctx, fs, dir, dest, cs, size, t, wasFinalized, onProgress)
	}
	return checkNonBTReadableAndSize(ctx, fs, dir, dest, size, t, wasFinalized, onProgress)
}

func verifyMultiFileNonBTRecheck(
	ctx context.Context, fs ports.ScopedRootFS, partSuffix string, t *task.Task,
	eff option.EffectiveTaskOptions, wasFinalized bool, onProgress func(verified int64),
) recheckReport {
	if eff.Checksum.IsSome() {
		return recheckFailReport(ErrInvalidOption, errorKindFromErr(ErrInvalidOption), "single-file checksum is not supported for multi-file tasks")
	}
	buf := make([]byte, recheckCopyBufBytes)
	prog := cumulativeVerifyProgress{onProgress: onProgress}
	if wasFinalized {
		return verifyMultiFileFinalizedNonBT(ctx, fs, t, buf, &prog)
	}
	return verifyMultiFileUnfinalizedNonBT(ctx, fs, partSuffix, t, buf, &prog)
}

func verifyMultiFileFinalizedNonBT(
	ctx context.Context, fs ports.ScopedRootFS, t *task.Task, buf []byte, prog *cumulativeVerifyProgress,
) recheckReport {
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		if err := ctx.Err(); err != nil {
			return recheckFailReport(err, errorKindFromErr(err), err.Error())
		}
		exists, isRegular, size, err := statEntryInRoot(fs, t.TargetDir, tf.RelPath)
		if err != nil {
			return recheckFailReport(err, errorKindFromErr(err), err.Error())
		}
		if !exists || !isRegular {
			return nonBTMissingOrNonRegularReport(tf.RelPath, exists, t, true)
		}
		if err := verifyFileReadableAccumulating(ctx, fs, t.TargetDir, tf.RelPath, buf, prog); err != nil {
			if ctx.Err() != nil {
				return recheckFailReport(ctx.Err(), errorKindFromErr(ctx.Err()), ctx.Err().Error())
			}
			return nonBTFailReport(err, errorKindFromErr(err), err.Error(), t, true)
		}
		if tf.Length >= 0 && size != tf.Length {
			return nonBTFailReport(
				ErrChecksumMismatch,
				task.ErrorChecksumMismatch,
				fmt.Sprintf("size mismatch for %s: got %d bytes, want %d bytes", tf.RelPath.SlashPath(), size, tf.Length),
				t,
				true,
			)
		}
	}
	prog.flush()
	return recheckReport{Complete: true}
}

func verifyMultiFileUnfinalizedNonBT(
	ctx context.Context, fs ports.ScopedRootFS, partSuffix string, t *task.Task, buf []byte, prog *cumulativeVerifyProgress,
) recheckReport {
	workDir := t.TempDir.OrElse(t.TargetDir)
	allComplete := t.Progress.TotalLength >= 0 && t.Progress.CompletedLength == t.Progress.TotalLength
	hasSegments := !t.Progress.Segments.IsEmpty()
	var vOffset int64
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		if err := ctx.Err(); err != nil {
			return recheckFailReport(err, errorKindFromErr(err), err.Error())
		}
		vStart := vOffset
		vEnd := vStart
		if tf.Length > 0 {
			vEnd = addClampedInt64(vStart, tf.Length)
			vOffset = vEnd
		}
		res := verifySingleUnfinalizedNonBTFile(
			ctx, fs, workDir, partSuffix, t, tf, vStart, vEnd, hasSegments, buf, prog,
		)
		if res.fail != nil {
			return *res.fail
		}
		if !res.complete {
			allComplete = false
		}
	}
	if allComplete && vOffset != t.Progress.TotalLength {
		allComplete = false
	}
	prog.flush()
	return recheckReport{Complete: allComplete}
}

type unfinalizedFileCheckResult struct {
	complete bool
	fail     *recheckReport
}

type partialFileCheckResult struct {
	size int64
	fail *recheckReport
}

func verifySingleUnfinalizedNonBTFile(
	ctx context.Context, fs ports.ScopedRootFS, workDir pathalg.LocalDir, partSuffix string,
	t *task.Task, tf task.TaskFile, vStart, vEnd int64, hasSegments bool, buf []byte, prog *cumulativeVerifyProgress,
) unfinalizedFileCheckResult {
	if tf.Length == 0 {
		return verifyZeroByteUnfinalizedNonBTFile(ctx, fs, workDir, partSuffix, t, tf, buf, prog)
	}
	if tf.Length < 0 {
		if tf.CompletedLength == 0 {
			return unfinalizedFileCheckResult{}
		}
		res := verifyPartialNonBTFileOnDisk(ctx, fs, workDir, partSuffix, t, tf, tf.CompletedLength, buf, prog)
		return unfinalizedFileCheckResult{fail: res.fail}
	}
	localCovered, localMaxEnd := segmentCoverageInRange(t.Progress.Segments, vStart, vEnd)
	if localMaxEnd == 0 && tf.CompletedLength == 0 {
		return unfinalizedFileCheckResult{}
	}
	minSize := max(localMaxEnd, tf.CompletedLength)
	res := verifyPartialNonBTFileOnDisk(ctx, fs, workDir, partSuffix, t, tf, minSize, buf, prog)
	if res.fail != nil {
		return unfinalizedFileCheckResult{fail: res.fail}
	}
	if res.size != tf.Length {
		return unfinalizedFileCheckResult{}
	}
	if hasSegments {
		return unfinalizedFileCheckResult{complete: localCovered == tf.Length}
	}
	return unfinalizedFileCheckResult{complete: tf.CompletedLength == tf.Length}
}

func verifyZeroByteUnfinalizedNonBTFile(
	ctx context.Context, fs ports.ScopedRootFS, workDir pathalg.LocalDir, partSuffix string,
	t *task.Task, tf task.TaskFile, buf []byte, prog *cumulativeVerifyProgress,
) unfinalizedFileCheckResult {
	partDest, _, err := resolveTaskPartDest(fs, workDir, t.ID, tf, partSuffix)
	if err != nil {
		rep := recheckFailReport(err, errorKindFromErr(err), err.Error())
		return unfinalizedFileCheckResult{fail: &rep}
	}
	exists, isRegular, size, err := statEntryInRoot(fs, workDir, partDest)
	if err != nil {
		rep := recheckFailReport(err, errorKindFromErr(err), err.Error())
		return unfinalizedFileCheckResult{fail: &rep}
	}
	if !exists {
		return unfinalizedFileCheckResult{}
	}
	if !isRegular {
		rep := nonBTMissingOrNonRegularReport(partDest, true, t, false)
		return unfinalizedFileCheckResult{fail: &rep}
	}
	if err := verifyFileReadableAccumulating(ctx, fs, workDir, partDest, buf, prog); err != nil {
		if ctx.Err() != nil {
			rep := recheckFailReport(ctx.Err(), errorKindFromErr(ctx.Err()), ctx.Err().Error())
			return unfinalizedFileCheckResult{fail: &rep}
		}
		rep := nonBTFailReport(err, errorKindFromErr(err), err.Error(), t, false)
		return unfinalizedFileCheckResult{fail: &rep}
	}
	return unfinalizedFileCheckResult{complete: size == 0}
}

func verifyPartialNonBTFileOnDisk(
	ctx context.Context, fs ports.ScopedRootFS, workDir pathalg.LocalDir, partSuffix string,
	t *task.Task, tf task.TaskFile, minSize int64, buf []byte, prog *cumulativeVerifyProgress,
) partialFileCheckResult {
	partDest, _, err := resolveTaskPartDest(fs, workDir, t.ID, tf, partSuffix)
	if err != nil {
		rep := recheckFailReport(err, errorKindFromErr(err), err.Error())
		return partialFileCheckResult{fail: &rep}
	}
	exists, isRegular, size, err := statEntryInRoot(fs, workDir, partDest)
	if err != nil {
		rep := recheckFailReport(err, errorKindFromErr(err), err.Error())
		return partialFileCheckResult{fail: &rep}
	}
	if !exists || !isRegular {
		rep := nonBTMissingOrNonRegularReport(partDest, exists, t, false)
		return partialFileCheckResult{fail: &rep}
	}
	if err := verifyFileReadableAccumulating(ctx, fs, workDir, partDest, buf, prog); err != nil {
		if ctx.Err() != nil {
			rep := recheckFailReport(ctx.Err(), errorKindFromErr(ctx.Err()), ctx.Err().Error())
			return partialFileCheckResult{fail: &rep}
		}
		rep := nonBTFailReport(err, errorKindFromErr(err), err.Error(), t, false)
		return partialFileCheckResult{fail: &rep}
	}
	if size < minSize {
		rep := nonBTFailReport(
			ErrChecksumMismatch,
			task.ErrorChecksumMismatch,
			fmt.Sprintf("partial file %s truncated: got %d bytes, need at least %d bytes", partDest.SlashPath(), size, minSize),
			t,
			false,
		)
		return partialFileCheckResult{fail: &rep}
	}
	return partialFileCheckResult{size: size}
}

func nonBTMissingOrNonRegularReport(dest pathalg.LocalRootedDest, exists bool, t *task.Task, wasFinalized bool) recheckReport {
	failErr, msg := ports.ErrNotFound, "file missing on disk: "+dest.SlashPath()
	if exists {
		failErr, msg = ports.ErrInvalidArgument, "target is not a regular file: "+dest.SlashPath()
	}
	return nonBTFailReport(failErr, errorKindFromErr(failErr), msg, t, wasFinalized)
}

type cumulativeVerifyProgress struct {
	onProgress   func(verified int64)
	total        int64
	lastReported int64
}

func (p *cumulativeVerifyProgress) add(delta int64) {
	if delta <= 0 {
		return
	}
	p.total += delta
	if p.onProgress != nil && p.total-p.lastReported >= verifyProgressStepBytes {
		p.lastReported = p.total
		p.onProgress(p.total)
	}
}

func (p *cumulativeVerifyProgress) flush() {
	if p.onProgress != nil && p.total != p.lastReported {
		p.lastReported = p.total
		p.onProgress(p.total)
	}
}

func verifyFileReadableAccumulating(
	ctx context.Context, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest,
	buf []byte, prog *cumulativeVerifyProgress,
) error {
	return fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, err := root.OpenRead(dest)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		for {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			n, rErr := rc.Read(buf)
			if n > 0 {
				prog.add(int64(n))
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) {
					return nil
				}
				return rErr
			}
		}
	})
}

func checkNonBTWithDigest(
	ctx context.Context, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest,
	cs option.Checksum, size int64, t *task.Task, wasFinalized bool, onProgress func(verified int64),
) recheckReport {
	if err := VerifyFileChecksumWithProgress(ctx, fs, dir, dest, cs, onProgress); err != nil {
		if ctx.Err() != nil {
			return recheckFailReport(ctx.Err(), errorKindFromErr(ctx.Err()), ctx.Err().Error())
		}
		return nonBTFailReport(err, errorKindFromErr(err), err.Error(), t, wasFinalized)
	}
	return recheckReport{Complete: isNonBTComplete(t, size, wasFinalized)}
}

func checkNonBTReadableAndSize(
	ctx context.Context, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest,
	size int64, t *task.Task, wasFinalized bool, onProgress func(verified int64),
) recheckReport {
	if err := verifyFileReadableWithProgress(ctx, fs, dir, dest, onProgress); err != nil {
		if ctx.Err() != nil {
			return recheckFailReport(ctx.Err(), errorKindFromErr(ctx.Err()), ctx.Err().Error())
		}
		return nonBTFailReport(err, errorKindFromErr(err), err.Error(), t, wasFinalized)
	}
	if wasFinalized {
		expected := t.Files[0].Length
		if expected < 0 {
			expected = t.Progress.TotalLength
		}
		if expected >= 0 && size != expected {
			return nonBTFailReport(ErrChecksumMismatch, task.ErrorChecksumMismatch, fmt.Sprintf("size mismatch: got %d bytes, want %d bytes", size, expected), t, true)
		}
		return recheckReport{Complete: true}
	}
	if minSize := maxSegmentEnd(t.Progress.Segments); size < minSize {
		return nonBTFailReport(ErrChecksumMismatch, task.ErrorChecksumMismatch, fmt.Sprintf("partial file truncated: got %d bytes, need at least %d bytes", size, minSize), t, false)
	}
	return recheckReport{Complete: isNonBTComplete(t, size, false)}
}

func isNonBTComplete(t *task.Task, size int64, wasFinalized bool) bool {
	return wasFinalized || (t.Progress.TotalLength >= 0 && t.Progress.CompletedLength == t.Progress.TotalLength && size == t.Progress.TotalLength)
}

func verifyFileReadableWithProgress(ctx context.Context, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, onProgress func(verified int64)) error {
	return fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, err := root.OpenRead(dest)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		return drainReaderWithProgress(ctx, rc, onProgress)
	})
}

func drainReaderWithProgress(ctx context.Context, rc io.Reader, onProgress func(verified int64)) error {
	buf := make([]byte, recheckCopyBufBytes)
	var verified, lastReported int64
	for {
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		n, rErr := rc.Read(buf)
		if n > 0 {
			verified += int64(n)
			if onProgress != nil && verified-lastReported >= verifyProgressStepBytes {
				lastReported = verified
				onProgress(verified)
			}
		}
		if rErr != nil {
			if !errors.Is(rErr, io.EOF) {
				return rErr
			}
			if onProgress != nil && verified != lastReported {
				onProgress(verified)
			}
			return nil
		}
	}
}

func maxSegmentEnd(segs interval.Set) int64 {
	var maxEnd int64
	for _, r := range segs.Ranges() {
		if r.End > maxEnd {
			maxEnd = r.End
		}
	}
	return maxEnd
}

func nonBTFailReport(err error, kind task.ErrorKind, msg string, t *task.Task, wasFinalized bool) recheckReport {
	rep := recheckFailReport(err, kind, msg)
	if wasFinalized && t != nil {
		rep.Progress = &recheckProgressUpdate{
			TotalLength: t.Progress.TotalLength, FileCompletedLengths: make([]int64, len(t.Files)),
			ResetSegments: true, ClearCompletedAt: true,
		}
	}
	return rep
}
