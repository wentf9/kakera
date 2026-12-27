package dash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	mergeCopyBufferBytes = 64 * kiB
	defaultStreamStem    = "stream"
	stageDirPrefix       = ".kakera-dash-"
	stageIndexFileName   = "index.txt"
)

type trackStagedState struct {
	mapDone []bool
	mapSize []int64
	segDone []bool
	segSize []int64
}

type stageIndexMeta struct {
	trackCount int
	trackMaps  map[int]int
	trackSegs  map[int]int
}

func resolveSingleTargetAndPartDest(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	ext string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (targetDest, partDest pathalg.LocalRootedDest, err error) {
	var zero pathalg.LocalRootedDest
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return zero, zero, err
	}
	maxBaseBytes := pathalg.MaxComponentBytes - len(partSuffix)
	if len(t.Files) == 1 && t.Files[0].RelPath.IsValid() && t.Files[0].RelPath.Flavor() == flavor {
		targetDest = t.Files[0].RelPath
		partDest, err = targetDest.WithSuffix(partSuffix)
		if err != nil {
			return zero, zero, err
		}
		return targetDest, partDest, nil
	}

	if outRaw, ok := opts.Out.Get(); ok && strings.TrimSpace(outRaw) != "" {
		targetDest, err = resolveExplicitOutDest(outRaw, maxBaseBytes, partSuffix, flavor)
		if err != nil {
			return zero, zero, err
		}
	} else {
		candidate := deriveAutoFileName(sourceURIs, ext)
		sanitized := pathalg.SanitizeFileNameWithMaxBytesFor(candidate, maxBaseBytes, flavor)
		targetDest, err = pathalg.LocalRootedDestFromComponentsFor(flavor, sanitized)
		if err != nil {
			return zero, zero, err
		}
	}

	partDest, err = targetDest.WithSuffix(partSuffix)
	if err != nil {
		return zero, zero, err
	}
	return targetDest, partDest, nil
}

func resolveExplicitOutDest(
	outRaw string,
	maxBaseBytes int,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, error) {
	var zero pathalg.LocalRootedDest
	dest, err := pathalg.ParseLocalRootedDestFor(outRaw, flavor)
	if err == nil {
		if _, sufErr := dest.WithSuffix(partSuffix); sufErr == nil {
			return dest, nil
		}
		sanitizedBase := pathalg.SanitizeFileNameWithMaxBytesFor(dest.Base(), maxBaseBytes, flavor)
		return dest.WithBase(sanitizedBase)
	}
	if errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		strings.ContainsAny(outRaw, `/\`) {
		return zero, err
	}
	sanitized := pathalg.SanitizeFileNameWithMaxBytesFor(outRaw, maxBaseBytes, flavor)
	return pathalg.LocalRootedDestFromComponentsFor(flavor, sanitized)
}

func deriveAutoFileName(sourceURIs []string, ext string) string {
	if ext == "" {
		ext = ".mp4"
	}
	for _, rawURI := range sourceURIs {
		base := extractManifestURLBase(rawURI)
		if base == "" {
			continue
		}
		stem := stripMPDExtension(base)
		if stem == "" || stem == "." || stem == ".." {
			continue
		}
		return stem + ext
	}
	return defaultStreamStem + ext
}

func extractManifestURLBase(rawURI string) string {
	cleanURI, ok := stripDASHSchemePrefix(rawURI)
	if !ok {
		cleanURI = rawURI
	}
	u, err := url.Parse(cleanURI)
	if err != nil {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return ""
	}
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		p = p[idx+1:]
	}
	if decoded, decErr := url.PathUnescape(p); decErr == nil && decoded != "" {
		p = decoded
	}
	return extractUntrustedBase(p)
}

func extractUntrustedBase(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndexAny(trimmed, `/\`); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return ""
	}
	return trimmed
}

func stripMPDExtension(base string) string {
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, ".mpd") {
		return base[:len(base)-len(".mpd")]
	}
	return base
}

func stageDirName(gid string) string {
	return stageDirPrefix + gid
}

func stageDirDest(gid string, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid))
}

func stageIndexDest(gid string, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), stageIndexFileName)
}

func stageTrackMapDest(gid string, trackIdx, mapIdx int, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), fmt.Sprintf("t%d-map-%06d.bin", trackIdx, mapIdx))
}

func stageTrackSegDest(gid string, trackIdx, segIdx int, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), fmt.Sprintf("t%d-seg-%06d.bin", trackIdx, segIdx))
}

func mergeTrackTempDest(partDest pathalg.LocalRootedDest, gid string, trackIdx int) (pathalg.LocalRootedDest, error) {
	return partDest.WithBase(fmt.Sprintf(".kakera-dash-merge-%s-t%d.tmp", gid, trackIdx))
}

func prepareMultiTrackStaging(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	tracks []*resolvedTrack,
	allowContinue bool,
) ([]trackStagedState, error) {
	if err := fs.EnsureRoot(workDir, defaultDirPerm); err != nil {
		return nil, err
	}
	if !allowContinue {
		_ = cleanupStaging(fs, workDir, gid, buildIndexMetaFromTracks(tracks))
	}

	flavor := fs.LocalPathFlavor()
	dirDest, err := stageDirDest(gid, flavor)
	if err != nil {
		return nil, err
	}
	idxDest, err := stageIndexDest(gid, flavor)
	if err != nil {
		return nil, err
	}

	states := make([]trackStagedState, len(tracks))
	for i, tr := range tracks {
		states[i] = trackStagedState{
			mapDone: make([]bool, len(tr.maps)),
			mapSize: make([]int64, len(tr.maps)),
			segDone: make([]bool, len(tr.segments)),
			segSize: make([]int64, len(tr.segments)),
		}
	}

	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		if mkErr := root.MkdirAll(dirDest, defaultDirPerm); mkErr != nil {
			return mkErr
		}
		prev := readStageIndexMeta(root, idxDest)
		merged := mergeStageIndexMeta(prev, buildIndexMetaFromTracks(tracks))
		if repErr := root.AtomicReplace(idxDest, []byte(formatStageIndexMeta(merged)), defaultFilePerm); repErr != nil {
			return repErr
		}
		for i, tr := range tracks {
			if !tr.selected {
				continue
			}
			if err := scanStagedTrackFiles(root, gid, i, flavor, &states[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return states, nil
}

func scanStagedTrackFiles(
	root ports.RootHandle,
	gid string,
	trackIdx int,
	flavor pathalg.LocalPathFlavor,
	st *trackStagedState,
) error {
	for mIdx := range st.mapDone {
		dest, err := stageTrackMapDest(gid, trackIdx, mIdx, flavor)
		if err != nil {
			return err
		}
		sz, ok, err := statStagedRegularFile(root, dest)
		if err != nil {
			return err
		}
		if ok {
			st.mapDone[mIdx] = true
			st.mapSize[mIdx] = sz
		}
	}
	for sIdx := range st.segDone {
		dest, err := stageTrackSegDest(gid, trackIdx, sIdx, flavor)
		if err != nil {
			return err
		}
		sz, ok, err := statStagedRegularFile(root, dest)
		if err != nil {
			return err
		}
		if ok {
			st.segDone[sIdx] = true
			st.segSize[sIdx] = sz
		}
	}
	return nil
}

func statStagedRegularFile(root ports.RootHandle, dest pathalg.LocalRootedDest) (size int64, exists bool, err error) {
	info, lErr := root.Lstat(dest)
	if errors.Is(lErr, ports.ErrNotFound) {
		return 0, false, nil
	}
	if lErr != nil {
		return 0, false, lErr
	}
	if info.IsDir || info.IsSymlink {
		return 0, false, fmt.Errorf("%w: staged path %s is not a regular file", ports.ErrInvalidArgument, dest.SlashPath())
	}
	return info.Size, true, nil
}

func buildIndexMetaFromTracks(tracks []*resolvedTrack) stageIndexMeta {
	meta := stageIndexMeta{
		trackCount: len(tracks),
		trackMaps:  make(map[int]int, len(tracks)),
		trackSegs:  make(map[int]int, len(tracks)),
	}
	for i, tr := range tracks {
		meta.trackMaps[i] = len(tr.maps)
		meta.trackSegs[i] = len(tr.segments)
	}
	return meta
}

func mergeStageIndexMeta(a, b stageIndexMeta) stageIndexMeta {
	out := stageIndexMeta{
		trackCount: max(a.trackCount, b.trackCount),
		trackMaps:  make(map[int]int),
		trackSegs:  make(map[int]int),
	}
	for k, v := range a.trackMaps {
		out.trackMaps[k] = v
	}
	for k, v := range b.trackMaps {
		out.trackMaps[k] = max(out.trackMaps[k], v)
	}
	for k, v := range a.trackSegs {
		out.trackSegs[k] = v
	}
	for k, v := range b.trackSegs {
		out.trackSegs[k] = max(out.trackSegs[k], v)
	}
	return out
}

func formatStageIndexMeta(meta stageIndexMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "tracks=%d\n", meta.trackCount)
	for i := range meta.trackCount {
		fmt.Fprintf(&b, "t%d_maps=%d\n", i, meta.trackMaps[i])
		fmt.Fprintf(&b, "t%d_segs=%d\n", i, meta.trackSegs[i])
	}
	return b.String()
}

func readStageIndexMeta(root ports.RootHandle, idxDest pathalg.LocalRootedDest) stageIndexMeta {
	meta := stageIndexMeta{
		trackMaps: make(map[int]int),
		trackSegs: make(map[int]int),
	}
	data, err := root.ReadFile(idxDest)
	if err != nil {
		return meta
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		n, pErr := strconv.Atoi(strings.TrimSpace(v))
		if pErr != nil || n < 0 {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "tracks" {
			meta.trackCount = max(meta.trackCount, n)
			continue
		}
		parseTrackIndexKey(&meta, key, n)
	}
	return meta
}

func parseTrackIndexKey(meta *stageIndexMeta, key string, n int) {
	if !strings.HasPrefix(key, "t") {
		return
	}
	if idxStr, ok := strings.CutSuffix(key[1:], "_maps"); ok {
		if idx, err := strconv.Atoi(idxStr); err == nil && idx >= 0 {
			meta.trackMaps[idx] = max(meta.trackMaps[idx], n)
			meta.trackCount = max(meta.trackCount, idx+1)
		}
		return
	}
	if idxStr, ok := strings.CutSuffix(key[1:], "_segs"); ok {
		if idx, err := strconv.Atoi(idxStr); err == nil && idx >= 0 {
			meta.trackSegs[idx] = max(meta.trackSegs[idx], n)
			meta.trackCount = max(meta.trackCount, idx+1)
		}
	}
}

func writeStagedItemAtomic(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	data []byte,
) error {
	return fs.WithRoot(workDir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, defaultFilePerm)
	})
}

func mergeTrackStagedToPartFile(
	ctx context.Context,
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	trackIdx int,
	tr *resolvedTrack,
) (int64, error) {
	flavor := fs.LocalPathFlavor()
	if err := ensureParentDirs(fs, workDir, tr.partDest); err != nil {
		return 0, err
	}
	tmpDest, err := mergeTrackTempDest(tr.partDest, gid, trackIdx)
	if err != nil {
		return 0, err
	}

	var totalWritten int64
	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		written, wErr := writeAndCommitMergedTrack(ctx, root, tmpDest, gid, trackIdx, flavor, tr)
		if wErr != nil {
			return wErr
		}
		totalWritten = written
		return nil
	})
	if err != nil {
		return 0, err
	}
	return totalWritten, nil
}

func writeAndCommitMergedTrack(
	ctx context.Context,
	root ports.RootHandle,
	tmpDest pathalg.LocalRootedDest,
	gid string,
	trackIdx int,
	flavor pathalg.LocalPathFlavor,
	tr *resolvedTrack,
) (int64, error) {
	if rErr := root.Remove(tmpDest); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
		return 0, rErr
	}
	dst, oErr := root.OpenWriteNew(tmpDest, defaultFilePerm)
	if oErr != nil {
		return 0, oErr
	}
	committed := false
	openDst := dst
	defer func() {
		if openDst != nil {
			_ = openDst.Close()
		}
		if !committed {
			_ = root.Remove(tmpDest)
		}
	}()

	var (
		written int64
		cErr    error
	)
	if tr.isWebVTT {
		written, cErr = streamMergeWebVTTTrack(ctx, root, dst, gid, trackIdx, flavor, tr)
	} else {
		written, cErr = streamMergeBinaryTrack(ctx, root, dst, gid, trackIdx, flavor, tr)
	}
	if cErr != nil {
		return 0, cErr
	}

	syncErr := dst.Sync()
	openDst = nil
	if closeErr := errors.Join(syncErr, dst.Close()); closeErr != nil {
		return 0, closeErr
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if renErr := root.Rename(tmpDest, tr.partDest); renErr != nil {
		return 0, renErr
	}
	if syncDirErr := syncPartParentDir(root, tr.partDest); syncDirErr != nil {
		return 0, syncDirErr
	}
	committed = true
	return written, nil
}

func syncPartParentDir(root ports.RootHandle, partDest pathalg.LocalRootedDest) error {
	dirSegs := partDest.DirSegments()
	if len(dirSegs) == 0 {
		return root.SyncDir(algebraic.None[pathalg.LocalRootedDest]())
	}
	parentDest, err := pathalg.LocalRootedDestFromComponentsFor(partDest.Flavor(), dirSegs...)
	if err != nil {
		return err
	}
	return root.SyncDir(algebraic.Some(parentDest))
}

func streamMergeBinaryTrack(
	ctx context.Context,
	root ports.RootHandle,
	dst io.Writer,
	gid string,
	trackIdx int,
	flavor pathalg.LocalPathFlavor,
	tr *resolvedTrack,
) (int64, error) {
	buf := make([]byte, mergeCopyBufferBytes)
	var total int64
	lastWrittenMap := -1

	for segIdx, seg := range tr.segments {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		if seg.mapIndex >= 0 && seg.mapIndex != lastWrittenMap {
			mDest, err := stageTrackMapDest(gid, trackIdx, seg.mapIndex, flavor)
			if err != nil {
				return total, err
			}
			n, err := copyScopedFile(ctx, root, mDest, dst, buf)
			if err != nil {
				return total, err
			}
			total += n
			lastWrittenMap = seg.mapIndex
		}
		sDest, err := stageTrackSegDest(gid, trackIdx, segIdx, flavor)
		if err != nil {
			return total, err
		}
		n, err := copyScopedFile(ctx, root, sDest, dst, buf)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func streamMergeWebVTTTrack(
	ctx context.Context,
	root ports.RootHandle,
	dst io.Writer,
	gid string,
	trackIdx int,
	flavor pathalg.LocalPathFlavor,
	tr *resolvedTrack,
) (int64, error) {
	merger := NewWebVTTMerger(dst)
	for segIdx := range tr.segments {
		if err := ctx.Err(); err != nil {
			return merger.Written(), err
		}
		sDest, err := stageTrackSegDest(gid, trackIdx, segIdx, flavor)
		if err != nil {
			return merger.Written(), err
		}
		raw, err := root.ReadFile(sDest)
		if err != nil {
			return merger.Written(), err
		}
		if err := merger.WriteSegment(raw); err != nil {
			return merger.Written(), err
		}
	}
	return merger.Written(), nil
}

func copyScopedFile(
	ctx context.Context,
	root ports.RootHandle,
	srcDest pathalg.LocalRootedDest,
	dst io.Writer,
	buf []byte,
) (int64, error) {
	rc, err := root.OpenRead(srcDest)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rc.Close() }()

	var copied int64
	for {
		if err := ctx.Err(); err != nil {
			return copied, err
		}
		n, rErr := rc.Read(buf)
		if n > 0 {
			if wErr := writeAll(dst, buf[:n]); wErr != nil {
				return copied, wErr
			}
			copied += int64(n)
		}
		if errors.Is(rErr, io.EOF) {
			return copied, nil
		}
		if rErr != nil {
			return copied, rErr
		}
	}
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func ensureParentDirs(fs ports.ScopedRootFS, workDir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	dirSegs := dest.DirSegments()
	if len(dirSegs) == 0 {
		return nil
	}
	parentDest, err := pathalg.LocalRootedDestFromComponentsFor(dest.Flavor(), dirSegs...)
	if err != nil {
		return err
	}
	return fs.WithRoot(workDir, func(root ports.RootHandle) error {
		return root.MkdirAll(parentDest, defaultDirPerm)
	})
}

func cleanupStaging(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	known stageIndexMeta,
) error {
	flavor := fs.LocalPathFlavor()
	dirDest, err := stageDirDest(gid, flavor)
	if err != nil {
		return err
	}
	idxDest, err := stageIndexDest(gid, flavor)
	if err != nil {
		return err
	}

	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		onDisk := readStageIndexMeta(root, idxDest)
		combined := mergeStageIndexMeta(known, onDisk)
		var errs []error
		for tIdx := range combined.trackCount {
			errs = append(errs, removeIndexedStageFiles(root, combined.trackMaps[tIdx], func(i int) (pathalg.LocalRootedDest, error) {
				return stageTrackMapDest(gid, tIdx, i, flavor)
			})...)
			errs = append(errs, removeIndexedStageFiles(root, combined.trackSegs[tIdx], func(i int) (pathalg.LocalRootedDest, error) {
				return stageTrackSegDest(gid, tIdx, i, flavor)
			})...)
		}
		errs = appendIfRemoveErr(errs, root.Remove(idxDest))
		errs = appendIfRemoveErr(errs, root.Remove(dirDest))
		return errors.Join(errs...)
	})
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func removeIndexedStageFiles(
	root ports.RootHandle,
	count int,
	destAt func(int) (pathalg.LocalRootedDest, error),
) []error {
	var errs []error
	for i := range count {
		d, err := destAt(i)
		if err != nil {
			continue
		}
		errs = appendIfRemoveErr(errs, root.Remove(d))
	}
	return errs
}

func appendIfRemoveErr(errs []error, err error) []error {
	if err != nil && !errors.Is(err, ports.ErrNotFound) {
		return append(errs, err)
	}
	return errs
}

func cleanupMergeTemps(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	dests []pathalg.LocalRootedDest,
) error {
	if len(dests) == 0 {
		return nil
	}
	err := fs.WithRoot(workDir, func(root ports.RootHandle) error {
		var errs []error
		for i, dest := range dests {
			if !dest.IsValid() {
				continue
			}
			tmpDest, tErr := mergeTrackTempDest(dest, gid, i)
			if tErr != nil {
				continue
			}
			errs = appendIfRemoveErr(errs, root.Remove(tmpDest))
		}
		return errors.Join(errs...)
	})
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}
