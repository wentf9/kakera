package dash

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

//kakera:failclosed
type TrackSelectionMode uint8

const (
	// TrackSelectionInvalid 为 fail-closed 零值，禁止直接作为有效模式。
	TrackSelectionInvalid TrackSelectionMode = iota
	// TrackSelectionDefault 选取主视频轨、主/首选语言音轨与首选字幕轨。
	TrackSelectionDefault
	// TrackSelectionAll 选取主视频轨以及全部（或经语言过滤后的）音轨与字幕轨。
	TrackSelectionAll
	// TrackSelectionVideoOnly 仅选取最佳视频轨，忽略独立音轨与字幕轨。
	TrackSelectionVideoOnly
)

// IsValid 校验轨道选择模式枚举是否有效。
func (m TrackSelectionMode) IsValid() bool {
	return m >= TrackSelectionDefault && m <= TrackSelectionVideoOnly
}

// String 返回轨道选择模式的规范字符串表示。
func (m TrackSelectionMode) String() string {
	switch m {
	case TrackSelectionDefault:
		return "default"
	case TrackSelectionAll:
		return "all"
	case TrackSelectionVideoOnly:
		return "video_only"
	default:
		return "invalid"
	}
}

// ParseTrackSelectionMode 将配置字符串解析为 TrackSelectionMode。
func ParseTrackSelectionMode(raw string) (TrackSelectionMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "default":
		return TrackSelectionDefault, nil
	case "all":
		return TrackSelectionAll, nil
	case "video_only":
		return TrackSelectionVideoOnly, nil
	default:
		return TrackSelectionInvalid, fmt.Errorf("%w: %q", ErrInvalidTrackMode, raw)
	}
}

// StreamingPolicy 控制 DASH 引擎的多轨道选择与语言过滤策略（与 HLS 配置字段语义保持一致）。
type StreamingPolicy struct {
	TrackSelection    TrackSelectionMode
	AudioLanguages    []string
	SubtitleLanguages []string
}

// DefaultStreamingPolicy 返回默认流媒体选轨策略。
func DefaultStreamingPolicy() StreamingPolicy {
	return StreamingPolicy{
		TrackSelection: TrackSelectionDefault,
	}
}

// Clone 深拷贝 StreamingPolicy。
func (p StreamingPolicy) Clone() StreamingPolicy {
	return StreamingPolicy{
		TrackSelection:    p.TrackSelection,
		AudioLanguages:    slices.Clone(p.AudioLanguages),
		SubtitleLanguages: slices.Clone(p.SubtitleLanguages),
	}
}

func normalizeStreamingPolicy(p StreamingPolicy) (StreamingPolicy, error) {
	out := p.Clone()
	if out.TrackSelection == TrackSelectionInvalid {
		out.TrackSelection = TrackSelectionDefault
	}
	if !out.TrackSelection.IsValid() {
		return StreamingPolicy{}, fmt.Errorf("%w: %v", ErrInvalidTrackMode, out.TrackSelection)
	}
	return out, nil
}

type trackRole uint8

const (
	trackRoleUnknown trackRole = iota
	trackRoleVideo
	trackRoleAudio
	trackRoleSubtitle
)

type initSegmentSpec struct {
	uri       string
	byteRange *ByteRange
}

type trackSegmentSpec struct {
	uri       string
	byteRange *ByteRange
	mapIndex  int
}

type resolvedTrack struct {
	key        string
	role       trackRole
	lang       string
	mimeType   string
	ext        string
	isWebVTT   bool
	maps       []initSegmentSpec
	segments   []trackSegmentSpec
	targetDest pathalg.LocalRootedDest
	partDest   pathalg.LocalRootedDest
	selected   bool
}

type trackCandidate struct {
	key      string
	role     trackRole
	lang     string
	mimeType string
	codecs   string
	as       *AdaptationSet
	rep      *Representation
}

// resolveMPDTracks 根据选轨策略展开所有 Period 的轨道、执行 DRM fail-closed 检查并计算落盘路径。
func resolveMPDTracks(
	manifestURI string,
	mpd *MPD,
	policy StreamingPolicy,
	maxSegments int,
) ([]*resolvedTrack, error) {
	periodDurs := computePeriodWindows(mpd)
	tracksByKey := make(map[string]*resolvedTrack)
	var trackOrder []*resolvedTrack
	totalSegs := 0

	for pIdx := range mpd.Periods {
		cands, err := selectPeriodCandidates(&mpd.Periods[pIdx], policy)
		if err != nil {
			return nil, err
		}
		for _, cand := range cands {
			if hasDRMProtection(cand.as, cand.rep) {
				return nil, fmt.Errorf("%w: track %s contains ContentProtection", ErrUnsupportedDRM, cand.key)
			}
			budget := maxSegments - totalSegs
			if budget <= 0 {
				return nil, fmt.Errorf("%w: exceeded %d segments across tracks", ErrTooManySegments, maxSegments)
			}
			segs, err := expandRepresentationSegments(manifestURI, mpd, pIdx, periodDurs[pIdx], cand.as, cand.rep, budget)
			if err != nil {
				return nil, err
			}
			totalSegs += len(segs)
			tr := getOrCreateResolvedTrack(tracksByKey, &trackOrder, cand, segs)
			appendExpandedSegments(tr, segs)
		}
	}

	if len(trackOrder) == 0 {
		return nil, fmt.Errorf("%w: MPD contains no selectable media tracks", ErrInvalidMPD)
	}
	return trackOrder, nil
}

func getOrCreateResolvedTrack(
	byKey map[string]*resolvedTrack,
	order *[]*resolvedTrack,
	cand trackCandidate,
	segs []MediaSegment,
) *resolvedTrack {
	if existing, ok := byKey[cand.key]; ok {
		return existing
	}
	firstURI := ""
	if len(segs) > 0 {
		firstURI = segs[0].URI
	}
	ext, isVTT := deriveTrackExtension(cand.role, cand.mimeType, cand.codecs, firstURI)
	tr := &resolvedTrack{
		key:      cand.key,
		role:     cand.role,
		lang:     cand.lang,
		mimeType: cand.mimeType,
		ext:      ext,
		isWebVTT: isVTT,
		selected: true,
	}
	byKey[cand.key] = tr
	*order = append(*order, tr)
	return tr
}

func appendExpandedSegments(tr *resolvedTrack, segs []MediaSegment) {
	for _, seg := range segs {
		mapIdx := -1
		if seg.InitURI != "" {
			mapIdx = internInitSegment(tr, seg.InitURI, seg.InitRange)
		}
		tr.segments = append(tr.segments, trackSegmentSpec{
			uri:       seg.URI,
			byteRange: seg.ByteRange,
			mapIndex:  mapIdx,
		})
	}
}

func internInitSegment(tr *resolvedTrack, uri string, br *ByteRange) int {
	for i, existing := range tr.maps {
		if existing.uri == uri && equalByteRange(existing.byteRange, br) {
			return i
		}
	}
	tr.maps = append(tr.maps, initSegmentSpec{uri: uri, byteRange: br})
	return len(tr.maps) - 1
}

func equalByteRange(a, b *ByteRange) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Start == b.Start && a.End == b.End
}

func hasDRMProtection(as *AdaptationSet, rep *Representation) bool {
	return len(as.ContentProtections) > 0 || len(rep.ContentProtections) > 0
}

func selectPeriodCandidates(per *Period, policy StreamingPolicy) ([]trackCandidate, error) {
	var videoSets, audioSets, subSets []*AdaptationSet
	for i := range per.AdaptationSets {
		as := &per.AdaptationSets[i]
		if len(as.Representations) == 0 {
			continue
		}
		switch classifyAdaptationSet(as) {
		case trackRoleVideo:
			videoSets = append(videoSets, as)
		case trackRoleAudio:
			audioSets = append(audioSets, as)
		case trackRoleSubtitle:
			subSets = append(subSets, as)
		}
	}

	var out []trackCandidate
	if vCand, ok := pickBestVideoCandidate(videoSets); ok {
		out = append(out, vCand)
	}
	if policy.TrackSelection != TrackSelectionVideoOnly || len(out) == 0 {
		out = append(out, pickAudioOrSubCandidates(audioSets, trackRoleAudio, policy.TrackSelection, policy.AudioLanguages)...)
	}
	if policy.TrackSelection != TrackSelectionVideoOnly {
		out = append(out, pickAudioOrSubCandidates(subSets, trackRoleSubtitle, policy.TrackSelection, policy.SubtitleLanguages)...)
	}
	return out, nil
}

func classifyAdaptationSet(as *AdaptationSet) trackRole {
	switch as.ContentType {
	case "video":
		return trackRoleVideo
	case "audio":
		return trackRoleAudio
	case "text", "subtitles", "subtitle":
		return trackRoleSubtitle
	}
	mime := effectiveMimeType(as, &as.Representations[0])
	codecs := effectiveCodecs(as, &as.Representations[0])
	switch {
	case strings.HasPrefix(mime, "video/"):
		return trackRoleVideo
	case strings.HasPrefix(mime, "audio/"):
		return trackRoleAudio
	case strings.HasPrefix(mime, "text/"), mime == "application/ttml+xml":
		return trackRoleSubtitle
	case mime == "application/mp4" && isSubtitleCodecs(codecs):
		return trackRoleSubtitle
	default:
		return trackRoleUnknown
	}
}

func isSubtitleCodecs(codecs string) bool {
	lower := strings.ToLower(codecs)
	return strings.Contains(lower, "wvtt") || strings.Contains(lower, "stpp") || strings.Contains(lower, "tx3g")
}

func effectiveMimeType(as *AdaptationSet, rep *Representation) string {
	if rep.MimeType != "" {
		return rep.MimeType
	}
	return as.MimeType
}

func effectiveCodecs(as *AdaptationSet, rep *Representation) string {
	if rep.Codecs != "" {
		return rep.Codecs
	}
	return as.Codecs
}

func pickBestVideoCandidate(sets []*AdaptationSet) (trackCandidate, bool) {
	if len(sets) == 0 {
		return trackCandidate{}, false
	}
	var bestAS *AdaptationSet
	var bestRep *Representation
	bestMain := false

	for _, as := range sets {
		isMain := slices.Contains(as.Roles, "main")
		rep := pickHighestBandwidthRep(as)
		if bestRep == nil || (isMain && !bestMain) || (isMain == bestMain && rep.Bandwidth > bestRep.Bandwidth) {
			bestAS = as
			bestRep = rep
			bestMain = isMain
		}
	}
	return trackCandidate{
		key:      "video",
		role:     trackRoleVideo,
		lang:     bestAS.Lang,
		mimeType: effectiveMimeType(bestAS, bestRep),
		codecs:   effectiveCodecs(bestAS, bestRep),
		as:       bestAS,
		rep:      bestRep,
	}, true
}

func pickAudioOrSubCandidates(
	sets []*AdaptationSet,
	role trackRole,
	mode TrackSelectionMode,
	preferredLangs []string,
) []trackCandidate {
	if len(sets) == 0 {
		return nil
	}
	selectedSets := filterAdaptationSetsByPolicy(sets, role, mode, preferredLangs)
	prefix := "audio"
	if role == trackRoleSubtitle {
		prefix = "sub"
	}

	out := make([]trackCandidate, 0, len(selectedSets))
	seenKeys := make(map[string]int, len(selectedSets))
	for _, as := range selectedSets {
		rep := pickHighestBandwidthRep(as)
		baseKey := prefix
		if normLang := normalizeLangTag(as.Lang); normLang != "" {
			baseKey = prefix + ":" + normLang
		}
		seenKeys[baseKey]++
		key := baseKey
		if seenKeys[baseKey] > 1 {
			key = baseKey + "#" + strconv.Itoa(seenKeys[baseKey])
		}
		out = append(out, trackCandidate{
			key:      key,
			role:     role,
			lang:     as.Lang,
			mimeType: effectiveMimeType(as, rep),
			codecs:   effectiveCodecs(as, rep),
			as:       as,
			rep:      rep,
		})
	}
	return out
}

func filterAdaptationSetsByPolicy(
	sets []*AdaptationSet,
	role trackRole,
	mode TrackSelectionMode,
	preferredLangs []string,
) []*AdaptationSet {
	wantsAllLangs := slices.ContainsFunc(preferredLangs, func(l string) bool {
		return strings.TrimSpace(l) == "*"
	})

	if mode == TrackSelectionAll {
		if len(preferredLangs) == 0 || wantsAllLangs {
			return sets
		}
		matched := matchSetsByLanguages(sets, preferredLangs)
		if len(matched) > 0 {
			return matched
		}
		// 字幕配置了指定语言但无命中时允许 0 条；音轨无命中时回退主轨防无声。
		if role == trackRoleSubtitle {
			return nil
		}
		return []*AdaptationSet{pickDefaultAdaptationSet(sets)}
	}

	// TrackSelectionDefault：优先按语言偏好顺序单选，若配置 "*" 则全选。
	if wantsAllLangs {
		return sets
	}
	if len(preferredLangs) > 0 {
		for _, pref := range preferredLangs {
			for _, as := range sets {
				if langMatchesPreference(as.Lang, pref) {
					return []*AdaptationSet{as}
				}
			}
		}
		if role == trackRoleSubtitle {
			return nil
		}
	}
	return []*AdaptationSet{pickDefaultAdaptationSet(sets)}
}

func matchSetsByLanguages(sets []*AdaptationSet, prefs []string) []*AdaptationSet {
	var matched []*AdaptationSet
	for _, as := range sets {
		for _, pref := range prefs {
			if langMatchesPreference(as.Lang, pref) {
				matched = append(matched, as)
				break
			}
		}
	}
	return matched
}

func pickDefaultAdaptationSet(sets []*AdaptationSet) *AdaptationSet {
	for _, as := range sets {
		if slices.Contains(as.Roles, "main") {
			return as
		}
	}
	for _, as := range sets {
		if slices.Contains(as.Roles, "subtitle") {
			return as
		}
	}
	return sets[0]
}

func pickHighestBandwidthRep(as *AdaptationSet) *Representation {
	best := &as.Representations[0]
	for i := 1; i < len(as.Representations); i++ {
		if as.Representations[i].Bandwidth > best.Bandwidth {
			best = &as.Representations[i]
		}
	}
	return best
}

func normalizeLangTag(lang string) string {
	return strings.ToLower(strings.TrimSpace(strings.ReplaceAll(lang, "_", "-")))
}

// langMatchesPreference 按 BCP-47 规则匹配语言（不区分大小写精确匹配或主语言前缀匹配）。
func langMatchesPreference(trackLang, pref string) bool {
	p := normalizeLangTag(pref)
	if p == "" {
		return false
	}
	if p == "*" {
		return true
	}
	t := normalizeLangTag(trackLang)
	if t == "" {
		return false
	}
	if t == p {
		return true
	}
	// 主语言前缀匹配：如配置 "zh" 匹配 "zh-cn" / "zh-hans"。
	return strings.HasPrefix(t, p+"-")
}

func deriveTrackExtension(role trackRole, mimeType, codecs, sampleURI string) (ext string, isVTT bool) {
	mime := strings.ToLower(mimeType)
	lowerURI := strings.ToLower(stripQueryAndFragment(sampleURI))

	switch role {
	case trackRoleSubtitle:
		switch {
		case mime == "text/vtt" || strings.HasSuffix(lowerURI, ".vtt"):
			return ".vtt", true
		case mime == "application/ttml+xml" || strings.HasSuffix(lowerURI, ".ttml") || strings.HasSuffix(lowerURI, ".xml"):
			return ".ttml", false
		default:
			return ".m4s", false
		}
	case trackRoleAudio:
		if strings.Contains(mime, "webm") || strings.HasSuffix(lowerURI, ".webm") {
			return ".webm", false
		}
		return ".m4a", false
	default:
		if strings.Contains(mime, "webm") || strings.HasSuffix(lowerURI, ".webm") {
			return ".webm", false
		}
		_ = codecs
		return ".mp4", false
	}
}

// assignTrackDestinations 为解析后的轨道分配目标路径、.part 路径与选中状态（含多轨 Checksum 防护与 select-file 筛选）。
func assignTrackDestinations(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	tracks []*resolvedTrack,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]task.TaskFile, error) {
	if len(tracks) == 1 {
		return assignSingleTrackDest(t, opts, sourceURIs, tracks[0], partSuffix, flavor)
	}
	if opts.Checksum.IsSome() {
		return nil, fmt.Errorf("%w: single-file checksum is not supported for multi-track DASH tasks", ports.ErrInvalidArgument)
	}
	return assignMultiTrackDests(t, opts, sourceURIs, tracks, partSuffix, flavor)
}

func assignSingleTrackDest(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	tr *resolvedTrack,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]task.TaskFile, error) {
	if sel, hasSel := opts.SelectFile.Get(); hasSel && (!sel.IsValid() || !sel.Contains(1)) {
		return nil, fmt.Errorf("%w: select-file matched zero DASH tracks", ports.ErrInvalidArgument)
	}
	targetDest, partDest, err := resolveSingleTargetAndPartDest(t, opts, sourceURIs, tr.ext, partSuffix, flavor)
	if err != nil {
		return nil, err
	}
	tr.targetDest = targetDest
	tr.partDest = partDest
	tr.selected = true
	return []task.TaskFile{{
		Index:    1,
		RelPath:  targetDest,
		Length:   task.UnknownLength,
		Selected: true,
	}}, nil
}

const (
	maxTrackLangFileBytes = 32
	maxTrackDedupAttempts = 10000
)

func assignMultiTrackDests(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	tracks []*resolvedTrack,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]task.TaskFile, error) {
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return nil, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	sel, hasSel := opts.SelectFile.Get()
	if hasSel && !sel.IsValid() {
		return nil, fmt.Errorf("%w: invalid select-file option", ports.ErrInvalidArgument)
	}

	reuseExisting := len(t.Files) == len(tracks) && allTaskFilesValidForFlavor(t.Files, flavor)
	stem := deriveMultiTrackDirStem(opts, sourceURIs, flavor)
	maxLeafBytes := pathalg.MaxComponentBytes - len(partSuffix)
	occupied := make(map[string]struct{}, len(tracks)*2)
	files := make([]task.TaskFile, 0, len(tracks))
	selectedCount := 0

	for i, tr := range tracks {
		var (
			targetDest pathalg.LocalRootedDest
			partDest   pathalg.LocalRootedDest
			err        error
		)
		if reuseExisting {
			targetDest = t.Files[i].RelPath
			partDest, err = targetDest.WithSuffix(partSuffix)
			if err != nil {
				return nil, err
			}
			recordDashTrackDest(targetDest, partDest, occupied)
		} else {
			targetDest, partDest, err = buildTrackLeafFileName(stem, tr, occupied, maxLeafBytes, partSuffix, flavor)
			if err != nil {
				return nil, err
			}
		}

		selected := true
		if hasSel {
			selected = sel.Contains(i + 1)
		} else if reuseExisting {
			selected = t.Files[i].Selected
		}
		if selected {
			selectedCount++
		}

		tr.targetDest = targetDest
		tr.partDest = partDest
		tr.selected = selected

		length := int64(0)
		if selected {
			length = task.UnknownLength
		}
		files = append(files, task.TaskFile{
			Index:    i + 1,
			RelPath:  targetDest,
			Length:   length,
			Selected: selected,
		})
	}
	if selectedCount == 0 {
		return nil, fmt.Errorf("%w: select-file matched zero DASH tracks", ports.ErrInvalidArgument)
	}
	return files, nil
}

func allTaskFilesValidForFlavor(files []task.TaskFile, flavor pathalg.LocalPathFlavor) bool {
	for _, f := range files {
		if !f.RelPath.IsValid() || f.RelPath.Flavor() != flavor {
			return false
		}
	}
	return len(files) > 0
}

func deriveMultiTrackDirStem(opts option.EffectiveTaskOptions, sourceURIs []string, flavor pathalg.LocalPathFlavor) string {
	if outRaw, ok := opts.Out.Get(); ok && strings.TrimSpace(outRaw) != "" {
		if dest, err := pathalg.ParseLocalRootedDestFor(strings.TrimSpace(outRaw), flavor); err == nil {
			base := stripMPDExtension(dest.Base())
			if clean := pathalg.SanitizeFileNameWithMaxBytesFor(base, pathalg.MaxComponentBytes, flavor); clean != "" {
				return clean
			}
		}
	}
	for _, rawURI := range sourceURIs {
		base := extractManifestURLBase(rawURI)
		if base == "" {
			continue
		}
		stem := stripMPDExtension(base)
		if stem != "" && stem != "." && stem != ".." {
			return pathalg.SanitizeFileNameWithMaxBytesFor(stem, pathalg.MaxComponentBytes, flavor)
		}
	}
	return defaultStreamStem
}

func buildTrackLeafFileName(
	stem string,
	tr *resolvedTrack,
	occupied map[string]struct{},
	maxLeafBytes int,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (targetDest, partDest pathalg.LocalRootedDest, err error) {
	var zero pathalg.LocalRootedDest
	var base string
	switch tr.role {
	case trackRoleVideo:
		base = "video"
	case trackRoleAudio:
		base = "audio"
	case trackRoleSubtitle:
		base = "sub"
	default:
		base = "track"
	}
	if cleanLang := sanitizeLangForFilename(tr.lang); cleanLang != "" && tr.role != trackRoleVideo {
		base += "-" + cleanLang
	}

	candidate := pathalg.SanitizeFileNameWithMaxBytesFor(base+tr.ext, maxLeafBytes, flavor)
	baseDest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, stem, candidate)
	if err != nil {
		return zero, zero, err
	}
	basePart, err := baseDest.WithSuffix(partSuffix)
	if err != nil {
		return zero, zero, err
	}
	if !dashTrackCollides(baseDest, basePart, occupied) {
		recordDashTrackDest(baseDest, basePart, occupied)
		return baseDest, basePart, nil
	}
	for attempt := 1; attempt <= maxTrackDedupAttempts; attempt++ {
		altBase, cErr := pathalg.ResolveConflictNameWithMaxBytesFor(baseDest.Base(), attempt, maxLeafBytes, flavor)
		if cErr != nil {
			return zero, zero, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, cErr)
		}
		altDest, wErr := baseDest.WithBase(altBase)
		if wErr != nil {
			return zero, zero, wErr
		}
		altPart, sErr := altDest.WithSuffix(partSuffix)
		if sErr != nil {
			return zero, zero, sErr
		}
		if dashTrackCollides(altDest, altPart, occupied) {
			continue
		}
		recordDashTrackDest(altDest, altPart, occupied)
		return altDest, altPart, nil
	}
	return zero, zero, fmt.Errorf("%w: too many colliding DASH track paths for %s", ports.ErrInvalidArgument, baseDest.SlashPath())
}

func dashTrackCollides(dest, partDest pathalg.LocalRootedDest, occupied map[string]struct{}) bool {
	if _, dup := occupied[strings.ToLower(dest.SlashPath())]; dup {
		return true
	}
	_, dup := occupied[strings.ToLower(partDest.SlashPath())]
	return dup
}

func recordDashTrackDest(dest, partDest pathalg.LocalRootedDest, occupied map[string]struct{}) {
	occupied[strings.ToLower(dest.SlashPath())] = struct{}{}
	occupied[strings.ToLower(partDest.SlashPath())] = struct{}{}
}

func sanitizeLangForFilename(lang string) string {
	trimmed := strings.TrimSpace(lang)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	for i := range len(trimmed) {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else if c == '_' {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > maxTrackLangFileBytes {
		s = strings.TrimRight(s[:maxTrackLangFileBytes], "-")
	}
	return s
}
