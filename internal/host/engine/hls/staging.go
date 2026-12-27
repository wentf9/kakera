package hls

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	mergeCopyBufferBytes = 64 * kiB
	defaultStreamStem    = "stream"
	stageDirPrefix       = ".kakera-hls-"
	stageIndexFileName   = "index.txt"
)

type stagedState struct {
	mapDone []bool
	mapSize []int64
	segDone []bool
	segSize []int64
}

type stageIndexMeta struct {
	singleMaps int
	singleSegs int
	trackCount int
	isLive     bool
	trackMaps  map[int]int
	trackSegs  map[int]int
}

// liveTrackState 记录单条直播轨道在 .kakera-hls-<gid>/live-t<k>.state 中的断点续录状态。
type liveTrackState struct {
	offset      int64
	hasLast     bool
	lastDisc    uint64
	lastSeq     uint64
	lastMapKey  string
	vttHeader   bool
	durationMS  int64
	recordedSeg int64
}

func resolveTargetAndPartDest(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	hasMap bool,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (targetDest, partDest pathalg.LocalRootedDest, err error) {
	var zero pathalg.LocalRootedDest
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return zero, zero, err
	}
	maxBaseBytes := pathalg.MaxComponentBytes - len(partSuffix)
	if len(t.Files) > 0 && t.Files[0].RelPath.IsValid() && t.Files[0].RelPath.Flavor() == flavor {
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
		candidate := deriveAutoFileName(sourceURIs, hasMap)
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

func deriveAutoFileName(sourceURIs []string, hasMap bool) string {
	ext := ".ts"
	if hasMap {
		ext = ".mp4"
	}
	return deriveStreamStem(sourceURIs) + ext
}

func extractPlaylistURLBase(rawURI string) string {
	cleanURI, ok := stripHLSSchemePrefix(rawURI)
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

func stripPlaylistExtension(base string) string {
	lower := strings.ToLower(base)
	switch {
	case strings.HasSuffix(lower, ".m3u8"):
		return base[:len(base)-len(".m3u8")]
	case strings.HasSuffix(lower, ".m3u"):
		return base[:len(base)-len(".m3u")]
	default:
		return base
	}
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

func stageMapDest(gid string, idx int, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), fmt.Sprintf("map-%06d.bin", idx))
}

func stageSegDest(gid string, idx int, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), fmt.Sprintf("seg-%06d.bin", idx))
}

func stageTrackMapDest(gid string, trackIdx, idx int, multiTrack bool, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	if !multiTrack {
		return stageMapDest(gid, idx, flavor)
	}
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), fmt.Sprintf("t%d-map-%06d.bin", trackIdx, idx))
}

func stageTrackSegDest(gid string, trackIdx, idx int, multiTrack bool, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	if !multiTrack {
		return stageSegDest(gid, idx, flavor)
	}
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), fmt.Sprintf("t%d-seg-%06d.bin", trackIdx, idx))
}

func stageLiveStateDest(gid string, trackIdx int, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	return pathalg.LocalRootedDestFromComponentsFor(flavor, stageDirName(gid), fmt.Sprintf("live-t%d.state", trackIdx))
}

func mergeTempDest(partDest pathalg.LocalRootedDest, gid string) (pathalg.LocalRootedDest, error) {
	return partDest.WithBase(".kakera-hls-merge-" + gid + ".tmp")
}

func mergeTempDestForTrack(partDest pathalg.LocalRootedDest, gid string, trackIdx int, multiTrack bool) (pathalg.LocalRootedDest, error) {
	if !multiTrack {
		return mergeTempDest(partDest, gid)
	}
	return partDest.WithBase(fmt.Sprintf(".kakera-hls-merge-%s-t%d.tmp", gid, trackIdx))
}

// prepareStagingDir 保留单轨暂存准备入口以完全向后兼容既有单文件调用与测试。
func prepareStagingDir(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	pl *Playlist,
	allowContinue bool,
) (stagedState, error) {
	states, err := prepareMultiTrackStagingDir(fs, workDir, gid, []*Playlist{pl}, false, allowContinue)
	if err != nil {
		return stagedState{}, err
	}
	return states[0], nil
}

// prepareMultiTrackStagingDir 初始化单轨或多轨 VOD 暂存目录，并在续传时扫描已有分片。
func prepareMultiTrackStagingDir(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	playlists []*Playlist,
	multiTrack bool,
	allowContinue bool,
) ([]stagedState, error) {
	if err := fs.EnsureRoot(workDir, defaultDirPerm); err != nil {
		return nil, err
	}
	if !allowContinue {
		_ = cleanupStaging(fs, workDir, gid, 0, 0)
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

	states := make([]stagedState, len(playlists))
	for i, pl := range playlists {
		if pl == nil {
			continue
		}
		states[i] = stagedState{
			mapDone: make([]bool, len(pl.Maps)),
			mapSize: make([]int64, len(pl.Maps)),
			segDone: make([]bool, len(pl.Segments)),
			segSize: make([]int64, len(pl.Segments)),
		}
	}

	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		if mkErr := root.MkdirAll(dirDest, defaultDirPerm); mkErr != nil {
			return mkErr
		}
		prev := readStageIndexMeta(root, idxDest)
		payload := buildStageIndexPayload(prev, playlists, multiTrack, false)
		if repErr := root.AtomicReplace(idxDest, []byte(payload), defaultFilePerm); repErr != nil {
			return repErr
		}
		for i, pl := range playlists {
			if pl == nil {
				continue
			}
			if sErr := scanStagedTrackMaps(root, gid, i, multiTrack, flavor, states[i].mapDone, states[i].mapSize); sErr != nil {
				return sErr
			}
			if sErr := scanStagedTrackSegments(root, gid, i, multiTrack, flavor, states[i].segDone, states[i].segSize); sErr != nil {
				return sErr
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return states, nil
}

// prepareLiveStagingDir 初始化直播模式下的暂存目录并登记轨道数，供断点续录与清理使用。
func prepareLiveStagingDir(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	trackCount int,
	allowContinue bool,
) error {
	if err := fs.EnsureRoot(workDir, defaultDirPerm); err != nil {
		return err
	}
	if !allowContinue {
		_ = cleanupStaging(fs, workDir, gid, 0, 0)
	}
	flavor := fs.LocalPathFlavor()
	dirDest, err := stageDirDest(gid, flavor)
	if err != nil {
		return err
	}
	idxDest, err := stageIndexDest(gid, flavor)
	if err != nil {
		return err
	}
	return fs.WithRoot(workDir, func(root ports.RootHandle) error {
		if mkErr := root.MkdirAll(dirDest, defaultDirPerm); mkErr != nil {
			return mkErr
		}
		prev := readStageIndexMeta(root, idxDest)
		prev.trackCount = max(prev.trackCount, trackCount)
		prev.isLive = true
		payload := formatStageIndexMeta(prev)
		return root.AtomicReplace(idxDest, []byte(payload), defaultFilePerm)
	})
}

func buildStageIndexPayload(prev stageIndexMeta, playlists []*Playlist, multiTrack, isLive bool) string {
	if !multiTrack && !isLive && len(playlists) == 1 && playlists[0] != nil {
		maxMaps := max(prev.singleMaps, len(playlists[0].Maps))
		maxSegs := max(prev.singleSegs, len(playlists[0].Segments))
		return fmt.Sprintf("maps=%d\nsegments=%d\n", maxMaps, maxSegs)
	}
	if prev.trackMaps == nil {
		prev.trackMaps = make(map[int]int)
	}
	if prev.trackSegs == nil {
		prev.trackSegs = make(map[int]int)
	}
	prev.trackCount = max(prev.trackCount, len(playlists))
	if isLive {
		prev.isLive = true
	}
	for i, pl := range playlists {
		if pl == nil {
			continue
		}
		prev.trackMaps[i] = max(prev.trackMaps[i], len(pl.Maps))
		prev.trackSegs[i] = max(prev.trackSegs[i], len(pl.Segments))
	}
	return formatStageIndexMeta(prev)
}

func formatStageIndexMeta(meta stageIndexMeta) string {
	var b strings.Builder
	if meta.singleMaps > 0 || meta.singleSegs > 0 {
		fmt.Fprintf(&b, "maps=%d\nsegments=%d\n", meta.singleMaps, meta.singleSegs)
	}
	if meta.trackCount > 0 {
		fmt.Fprintf(&b, "tracks=%d\n", meta.trackCount)
	}
	if meta.isLive {
		b.WriteString("live=1\n")
	}
	for i := range meta.trackCount {
		if m := meta.trackMaps[i]; m > 0 {
			fmt.Fprintf(&b, "t%d_maps=%d\n", i, m)
		}
		if s := meta.trackSegs[i]; s > 0 {
			fmt.Fprintf(&b, "t%d_segs=%d\n", i, s)
		}
	}
	return b.String()
}

func scanStagedTrackMaps(
	root ports.RootHandle,
	gid string,
	trackIdx int,
	multiTrack bool,
	flavor pathalg.LocalPathFlavor,
	done []bool,
	sizes []int64,
) error {
	for i := range done {
		dest, err := stageTrackMapDest(gid, trackIdx, i, multiTrack, flavor)
		if err != nil {
			return err
		}
		size, ok, err := statStagedRegularFile(root, dest)
		if err != nil {
			return err
		}
		if ok {
			done[i] = true
			sizes[i] = size
		}
	}
	return nil
}

func scanStagedTrackSegments(
	root ports.RootHandle,
	gid string,
	trackIdx int,
	multiTrack bool,
	flavor pathalg.LocalPathFlavor,
	done []bool,
	sizes []int64,
) error {
	for i := range done {
		dest, err := stageTrackSegDest(gid, trackIdx, i, multiTrack, flavor)
		if err != nil {
			return err
		}
		size, ok, err := statStagedRegularFile(root, dest)
		if err != nil {
			return err
		}
		if ok {
			done[i] = true
			sizes[i] = size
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

func hasLiveStagingResume(fs ports.ScopedRootFS, workDir pathalg.LocalDir, gid string) (bool, error) {
	idxDest, err := stageIndexDest(gid, fs.LocalPathFlavor())
	if err != nil {
		return false, err
	}
	isLive := false
	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		meta := readStageIndexMeta(root, idxDest)
		isLive = meta.isLive
		return nil
	})
	if errors.Is(err, ports.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return isLive, nil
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
		applyStageIndexKV(&meta, strings.TrimSpace(k), strings.TrimSpace(v))
	}
	return meta
}

func applyStageIndexKV(meta *stageIndexMeta, k, v string) {
	n, pErr := strconv.Atoi(v)
	if pErr != nil || n < 0 {
		return
	}
	switch k {
	case "maps":
		meta.singleMaps = n
	case "segments":
		meta.singleSegs = n
	case "tracks":
		meta.trackCount = n
	case "live":
		meta.isLive = n != 0
	default:
		parseTrackStageCountKV(meta, k, n)
	}
}

func parseTrackStageCountKV(meta *stageIndexMeta, k string, n int) {
	if !strings.HasPrefix(k, "t") {
		return
	}
	idxPart, suffix, ok := strings.Cut(k[1:], "_")
	if !ok {
		return
	}
	tIdx, err := strconv.Atoi(idxPart)
	if err != nil || tIdx < 0 {
		return
	}
	meta.trackCount = max(meta.trackCount, tIdx+1)
	switch suffix {
	case "maps":
		meta.trackMaps[tIdx] = max(meta.trackMaps[tIdx], n)
	case "segs":
		meta.trackSegs[tIdx] = max(meta.trackSegs[tIdx], n)
	}
}

func readLiveTrackState(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	trackIdx int,
) (liveTrackState, bool, error) {
	dest, err := stageLiveStateDest(gid, trackIdx, fs.LocalPathFlavor())
	if err != nil {
		return liveTrackState{}, false, err
	}
	var raw []byte
	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		var rErr error
		raw, rErr = root.ReadFile(dest)
		return rErr
	})
	if errors.Is(err, ports.ErrNotFound) {
		return liveTrackState{}, false, nil
	}
	if err != nil {
		return liveTrackState{}, false, err
	}
	return parseLiveTrackState(raw)
}

func parseLiveTrackState(raw []byte) (liveTrackState, bool, error) {
	var st liveTrackState
	for line := range strings.SplitSeq(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		applyLiveTrackStateKV(&st, strings.TrimSpace(k), strings.TrimSpace(v))
	}
	if st.offset < 0 || st.durationMS < 0 || st.recordedSeg < 0 {
		return liveTrackState{}, false, nil
	}
	return st, true, nil
}

func applyLiveTrackStateKV(st *liveTrackState, k, v string) {
	switch k {
	case "offset":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			st.offset = n
		}
	case "has_last":
		st.hasLast = v == "true" || v == "1"
	case "last_disc":
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			st.lastDisc = n
		}
	case "last_seq":
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			st.lastSeq = n
		}
	case "last_map":
		st.lastMapKey = v
	case "vtt_header":
		st.vttHeader = v == "true" || v == "1"
	case "duration_ms":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			st.durationMS = n
		}
	case "recorded_segs":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			st.recordedSeg = n
		}
	}
}

func writeLiveTrackState(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	trackIdx int,
	st liveTrackState,
) error {
	dest, err := stageLiveStateDest(gid, trackIdx, fs.LocalPathFlavor())
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "offset=%d\n", st.offset)
	fmt.Fprintf(&b, "has_last=%t\n", st.hasLast)
	fmt.Fprintf(&b, "last_disc=%d\n", st.lastDisc)
	fmt.Fprintf(&b, "last_seq=%d\n", st.lastSeq)
	if st.lastMapKey != "" {
		fmt.Fprintf(&b, "last_map=%s\n", st.lastMapKey)
	}
	fmt.Fprintf(&b, "vtt_header=%t\n", st.vttHeader)
	fmt.Fprintf(&b, "duration_ms=%d\n", st.durationMS)
	fmt.Fprintf(&b, "recorded_segs=%d\n", st.recordedSeg)
	return writeStagedItemAtomic(fs, workDir, dest, []byte(b.String()))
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

func cleanupStaging(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	knownMaps, knownSegs int,
) error {
	return cleanupStagingFull(fs, workDir, gid, knownMaps, knownSegs, 0, nil, nil)
}

func cleanupStagingFull(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	knownMaps, knownSegs int,
	knownTracks int,
	knownTrackMaps map[int]int,
	knownTrackSegs map[int]int,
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
		meta := readStageIndexMeta(root, idxDest)
		var errs []error
		errs = append(errs, removeIndexedStageFiles(root, max(knownMaps, meta.singleMaps), func(i int) (pathalg.LocalRootedDest, error) {
			return stageMapDest(gid, i, flavor)
		})...)
		errs = append(errs, removeIndexedStageFiles(root, max(knownSegs, meta.singleSegs), func(i int) (pathalg.LocalRootedDest, error) {
			return stageSegDest(gid, i, flavor)
		})...)

		totalTracks := max(knownTracks, meta.trackCount)
		for tIdx := range totalTracks {
			mCnt := max(knownTrackMaps[tIdx], meta.trackMaps[tIdx])
			sCnt := max(knownTrackSegs[tIdx], meta.trackSegs[tIdx])
			errs = append(errs, removeIndexedStageFiles(root, mCnt, func(i int) (pathalg.LocalRootedDest, error) {
				return stageTrackMapDest(gid, tIdx, i, true, flavor)
			})...)
			errs = append(errs, removeIndexedStageFiles(root, sCnt, func(i int) (pathalg.LocalRootedDest, error) {
				return stageTrackSegDest(gid, tIdx, i, true, flavor)
			})...)
			if stateDest, sErr := stageLiveStateDest(gid, tIdx, flavor); sErr == nil {
				errs = appendIfRemoveErr(errs, root.Remove(stateDest))
			}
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

func cleanupAllMergeTemps(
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
		seen := make(map[string]struct{})
		removeOnce := func(d pathalg.LocalRootedDest) {
			k := d.SlashPath()
			if _, ok := seen[k]; ok {
				return
			}
			seen[k] = struct{}{}
			errs = appendIfRemoveErr(errs, root.Remove(d))
		}
		for i, d := range dests {
			if !d.IsValid() {
				continue
			}
			if singleTmp, tErr := mergeTempDest(d, gid); tErr == nil {
				removeOnce(singleTmp)
			}
			if trackTmp, tErr := mergeTempDestForTrack(d, gid, i, true); tErr == nil {
				removeOnce(trackTmp)
			}
		}
		return errors.Join(errs...)
	})
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}
