package hls

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	// DefaultLiveStallTimeout 为直播流无新分片时的默认停更超时时间。
	DefaultLiveStallTimeout = 60 * time.Second
)

// TrackSelectionMode 控制主播放列表外部音轨/字幕轨的选择策略。
//
//kakera:failclosed
type TrackSelectionMode uint8

const (
	TrackSelectionInvalid TrackSelectionMode = iota
	TrackSelectionDefault
	TrackSelectionAll
	TrackSelectionVideoOnly
)

// AllTrackSelectionModes 返回所有合法的轨道选择模式枚举。
func AllTrackSelectionModes() []TrackSelectionMode {
	return []TrackSelectionMode{
		TrackSelectionDefault,
		TrackSelectionAll,
		TrackSelectionVideoOnly,
	}
}

// IsValid 校验轨道选择模式是否为合法非零枚举值。
func (m TrackSelectionMode) IsValid() bool {
	switch m {
	case TrackSelectionDefault, TrackSelectionAll, TrackSelectionVideoOnly:
		return true
	default:
		return false
	}
}

// String 返回轨道选择模式对应的配置字符串。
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

// ParseTrackSelectionMode 将文本配置解析为 fail-closed 的 TrackSelectionMode。
func ParseTrackSelectionMode(raw string) (TrackSelectionMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "default":
		return TrackSelectionDefault, nil
	case "all":
		return TrackSelectionAll, nil
	case "video_only":
		return TrackSelectionVideoOnly, nil
	default:
		return TrackSelectionInvalid, fmt.Errorf("%w: invalid track selection mode %q", ErrInvalidStreamingPolicy, raw)
	}
}

// StreamingPolicy 描述 HLS 多轨道筛选与直播录制的运行时策略。
type StreamingPolicy struct {
	TrackSelection    TrackSelectionMode
	AudioLanguages    []string
	SubtitleLanguages []string
	LiveMaxDuration   time.Duration
	LiveMaxBytes      int64
	LiveStallTimeout  time.Duration
	LiveFromStart     bool
}

// DefaultStreamingPolicy 返回默认流媒体策略（default 选轨 + 60s 停更超时）。
func DefaultStreamingPolicy() StreamingPolicy {
	return StreamingPolicy{
		TrackSelection:   TrackSelectionDefault,
		LiveStallTimeout: DefaultLiveStallTimeout,
	}
}

// Clone 深拷贝策略及其语言偏好切片。
func (p StreamingPolicy) Clone() StreamingPolicy {
	out := p
	if p.AudioLanguages != nil {
		out.AudioLanguages = slices.Clone(p.AudioLanguages)
	}
	if p.SubtitleLanguages != nil {
		out.SubtitleLanguages = slices.Clone(p.SubtitleLanguages)
	}
	return out
}

// Validate 严格校验流媒体策略是否合法（fail-closed）。
func (p StreamingPolicy) Validate() error {
	if !p.TrackSelection.IsValid() {
		return fmt.Errorf("%w: %w: invalid track selection mode %v", ErrInvalidStreamingPolicy, ports.ErrInvalidArgument, p.TrackSelection)
	}
	if p.LiveMaxDuration < 0 {
		return fmt.Errorf("%w: %w: LiveMaxDuration must be >= 0", ErrInvalidStreamingPolicy, ports.ErrInvalidArgument)
	}
	if p.LiveMaxBytes < 0 {
		return fmt.Errorf("%w: %w: LiveMaxBytes must be >= 0", ErrInvalidStreamingPolicy, ports.ErrInvalidArgument)
	}
	if p.LiveStallTimeout < 0 {
		return fmt.Errorf("%w: %w: LiveStallTimeout must be >= 0", ErrInvalidStreamingPolicy, ports.ErrInvalidArgument)
	}
	return nil
}

func (p StreamingPolicy) isZero() bool {
	return p.TrackSelection == TrackSelectionInvalid &&
		len(p.AudioLanguages) == 0 &&
		len(p.SubtitleLanguages) == 0 &&
		p.LiveMaxDuration == 0 &&
		p.LiveMaxBytes == 0 &&
		p.LiveStallTimeout == 0 &&
		!p.LiveFromStart
}

func normalizeStreamingPolicy(p StreamingPolicy, allowZeroDefault bool) (StreamingPolicy, error) {
	if allowZeroDefault && p.isZero() {
		return DefaultStreamingPolicy(), nil
	}
	if err := p.Validate(); err != nil {
		return StreamingPolicy{}, err
	}
	out := p.Clone()
	out.AudioLanguages = normalizeLanguageList(out.AudioLanguages)
	out.SubtitleLanguages = normalizeLanguageList(out.SubtitleLanguages)
	if out.LiveStallTimeout == 0 {
		out.LiveStallTimeout = DefaultLiveStallTimeout
	}
	return out, nil
}

func normalizeLanguageList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// trackKind 标识已选中 HLS 轨道的语义类型。
//
//kakera:failclosed
type trackKind uint8

const (
	trackKindInvalid trackKind = iota
	trackKindPrimary
	trackKindAudio
	trackKindSubtitle
)

func (k trackKind) IsValid() bool {
	switch k {
	case trackKindPrimary, trackKindAudio, trackKindSubtitle:
		return true
	default:
		return false
	}
}

type selectedTrack struct {
	kind      trackKind
	uri       string
	language  string
	name      string
	groupID   string
	isDefault bool
	forced    bool
	codecs    string
}

type resolvedTrackPlan struct {
	index       int // 1-based TaskFile 索引
	kind        trackKind
	playlistURI string
	playlist    *Playlist
	allowCreds  bool
	isWebVTT    bool
	language    string
	name        string
	targetDest  pathalg.LocalRootedDest
	partDest    pathalg.LocalRootedDest
	selected    bool
}

// selectTracks 根据 StreamingPolicy 从主播放列表中选出主视频变体与外部音轨/字幕轨，并按 URI 去重。
func selectTracks(master *Playlist, policy StreamingPolicy) ([]selectedTrack, error) {
	if master == nil || master.Kind != PlaylistKindMaster {
		return nil, fmt.Errorf("%w: selectTracks requires a master playlist", ErrInvalidPlaylist)
	}
	if !policy.TrackSelection.IsValid() {
		return nil, fmt.Errorf("%w: invalid track selection mode %v", ErrInvalidStreamingPolicy, policy.TrackSelection)
	}
	best, ok := master.SelectBestVariant()
	if !ok {
		return nil, fmt.Errorf("%w: master playlist has no selectable variant", ErrInvalidPlaylist)
	}

	tracks := []selectedTrack{{
		kind:      trackKindPrimary,
		uri:       best.URI,
		isDefault: true,
		codecs:    best.Codecs,
	}}
	if policy.TrackSelection == TrackSelectionVideoOnly {
		return tracks, nil
	}

	seenURIs := map[string]struct{}{best.URI: {}}
	if best.AudioGroup != "" {
		audioCands := collectExternalMedia(master.Media, MediaTypeAudio, best.AudioGroup)
		pickedAudio := filterMediaRenditions(audioCands, policy.TrackSelection, policy.AudioLanguages, false)
		tracks = appendUniqueRenditionTracks(tracks, seenURIs, trackKindAudio, pickedAudio)
	}
	if best.SubtitlesGroup != "" {
		subCands := collectExternalMedia(master.Media, MediaTypeSubtitles, best.SubtitlesGroup)
		pickedSubs := filterMediaRenditions(subCands, policy.TrackSelection, policy.SubtitleLanguages, true)
		tracks = appendUniqueRenditionTracks(tracks, seenURIs, trackKindSubtitle, pickedSubs)
	}
	return tracks, nil
}

func collectExternalMedia(media []MediaRendition, kind MediaType, groupID string) []MediaRendition {
	var out []MediaRendition
	for _, r := range media {
		if r.Type == kind && r.GroupID == groupID && r.URI != "" {
			out = append(out, r)
		}
	}
	return out
}

func appendUniqueRenditionTracks(
	tracks []selectedTrack,
	seenURIs map[string]struct{},
	kind trackKind,
	rends []MediaRendition,
) []selectedTrack {
	for _, r := range rends {
		if _, dup := seenURIs[r.URI]; dup {
			continue
		}
		seenURIs[r.URI] = struct{}{}
		tracks = append(tracks, selectedTrack{
			kind:      kind,
			uri:       r.URI,
			language:  r.Language,
			name:      r.Name,
			groupID:   r.GroupID,
			isDefault: r.Default,
			forced:    r.Forced,
		})
	}
	return tracks
}

func filterMediaRenditions(
	cands []MediaRendition,
	mode TrackSelectionMode,
	langs []string,
	isSubtitle bool,
) []MediaRendition {
	if len(cands) == 0 {
		return nil
	}
	switch mode {
	case TrackSelectionVideoOnly:
		return nil
	case TrackSelectionAll:
		return filterRenditionsAllMode(cands, langs)
	case TrackSelectionDefault:
		return filterRenditionsDefaultMode(cands, langs, isSubtitle)
	default:
		return nil
	}
}

func filterRenditionsAllMode(cands []MediaRendition, langs []string) []MediaRendition {
	if len(langs) == 0 || hasWildcardLanguage(langs) {
		return slices.Clone(cands)
	}
	var out []MediaRendition
	for _, c := range cands {
		if matchesAnyLanguage(c, langs) {
			out = append(out, c)
		}
	}
	return out
}

func filterRenditionsDefaultMode(cands []MediaRendition, langs []string, isSubtitle bool) []MediaRendition {
	if hasWildcardLanguage(langs) {
		return slices.Clone(cands)
	}
	if len(langs) > 0 {
		for _, pref := range langs {
			var matched []MediaRendition
			for _, c := range cands {
				if renditionMatchesLanguage(c, pref) {
					matched = append(matched, c)
				}
			}
			if len(matched) > 0 {
				return []MediaRendition{pickBestDefaultRendition(matched, isSubtitle)}
			}
		}
		// 字幕显式指定语言却无命中时避免下载不相关语种；音轨无命中时回退默认音轨避免视频无声。
		if isSubtitle {
			return nil
		}
	}
	return []MediaRendition{pickBestDefaultRendition(cands, isSubtitle)}
}

func pickBestDefaultRendition(cands []MediaRendition, isSubtitle bool) MediaRendition {
	for _, c := range cands {
		if c.Default {
			return c
		}
	}
	if isSubtitle {
		for _, c := range cands {
			if c.Forced {
				return c
			}
		}
	}
	for _, c := range cands {
		if c.AutoSelect {
			return c
		}
	}
	return cands[0]
}

func hasWildcardLanguage(langs []string) bool {
	for _, l := range langs {
		if strings.TrimSpace(l) == "*" {
			return true
		}
	}
	return false
}

func matchesAnyLanguage(r MediaRendition, langs []string) bool {
	for _, pref := range langs {
		if renditionMatchesLanguage(r, pref) {
			return true
		}
	}
	return false
}

func renditionMatchesLanguage(r MediaRendition, pref string) bool {
	if matchesLanguagePref(r.Language, pref) {
		return true
	}
	if r.AssocLanguage != "" && matchesLanguagePref(r.AssocLanguage, pref) {
		return true
	}
	return false
}

// matchesLanguagePref 按 BCP-47 规则执行不区分大小写的精确或主语言子标签前缀匹配（"*" 全通配）。
func matchesLanguagePref(trackLang, pref string) bool {
	p := normalizeBCP47Tag(pref)
	if p == "" {
		return false
	}
	if p == "*" {
		return true
	}
	t := normalizeBCP47Tag(trackLang)
	if t == "" {
		return false
	}
	if t == p {
		return true
	}
	return strings.HasPrefix(t, p+"-")
}

func normalizeBCP47Tag(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	return strings.ReplaceAll(s, "_", "-")
}

// buildTrackPlans 将已解析轨道列表映射为落盘路径计划。
// 单轨时 100% 保持既有单文件命名与 Checksum 行为；多轨时拒收 Checksum 并在 <stem>/ 下生成防冲突路径。
func buildTrackPlans(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	tracks []resolvedTrackPlan,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (plans []resolvedTrackPlan, resolvedName string, err error) {
	if len(tracks) == 0 {
		return nil, "", fmt.Errorf("%w: no playable tracks resolved", ErrInvalidPlaylist)
	}
	out := slices.Clone(tracks)
	if len(out) == 1 {
		return buildSingleTrackPlan(t, opts, sourceURIs, out[0], partSuffix, flavor)
	}
	if opts.Checksum.IsSome() {
		return nil, "", fmt.Errorf("%w: checksum option is not supported for multi-track HLS downloads", ports.ErrInvalidArgument)
	}
	return buildMultiTrackPlans(t, opts, sourceURIs, out, partSuffix, flavor)
}

func buildSingleTrackPlan(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	tr resolvedTrackPlan,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]resolvedTrackPlan, string, error) {
	targetDest, partDest, err := resolveTargetAndPartDest(
		t, opts, sourceURIs, tr.playlist.HasMap(), partSuffix, flavor,
	)
	if err != nil {
		return nil, "", err
	}
	tr.index = 1
	tr.targetDest = targetDest
	tr.partDest = partDest
	tr.selected = true
	if sel, hasSel := opts.SelectFile.Get(); hasSel {
		if !sel.IsValid() {
			return nil, "", fmt.Errorf("%w: invalid select-file specification", ports.ErrInvalidArgument)
		}
		if !sel.Contains(1) {
			return nil, "", fmt.Errorf("%w: select-file %q matched none of 1 tracks", ports.ErrInvalidArgument, sel.String())
		}
	}
	return []resolvedTrackPlan{tr}, targetDest.Base(), nil
}

const maxTrackDedupAttempts = 10000

func buildMultiTrackPlans(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	tracks []resolvedTrackPlan,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]resolvedTrackPlan, string, error) {
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return nil, "", fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	maxBaseBytes := pathalg.MaxComponentBytes - len(partSuffix)

	// 断点恢复时优先复用任务既有合法多轨路径，避免续传路径漂移。
	if reused, name, ok, err := tryReuseExistingMultiTrackFiles(t, opts, tracks, partSuffix, flavor); err != nil {
		return nil, "", err
	} else if ok {
		return reused, name, nil
	}

	rootSegs, err := resolveMultiTrackRootSegments(opts, sourceURIs, flavor)
	if err != nil {
		return nil, "", err
	}

	occupied := make(map[string]struct{}, len(tracks)*2)
	for i := range tracks {
		baseName := deriveTrackLeafFileName(tracks[i], maxBaseBytes, flavor)
		parts := make([]string, 0, len(rootSegs)+1)
		parts = append(parts, rootSegs...)
		parts = append(parts, baseName)

		dest, partDest, aErr := allocateUniqueTrackDest(parts, partSuffix, maxBaseBytes, flavor, occupied)
		if aErr != nil {
			return nil, "", aErr
		}
		tracks[i].index = i + 1
		tracks[i].targetDest = dest
		tracks[i].partDest = partDest
		tracks[i].selected = true
	}

	if err := applyTrackFileSelection(tracks, opts.SelectFile); err != nil {
		return nil, "", err
	}
	return tracks, rootSegs[len(rootSegs)-1], nil
}

func tryReuseExistingMultiTrackFiles(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	tracks []resolvedTrackPlan,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]resolvedTrackPlan, string, bool, error) {
	if t == nil || len(t.Files) != len(tracks) {
		return nil, "", false, nil
	}
	for i, f := range t.Files {
		if !f.RelPath.IsValid() || f.RelPath.Flavor() != flavor {
			return nil, "", false, nil
		}
		partDest, err := f.RelPath.WithSuffix(partSuffix)
		if err != nil {
			return nil, "", false, err
		}
		tracks[i].index = i + 1
		tracks[i].targetDest = f.RelPath
		tracks[i].partDest = partDest
		tracks[i].selected = f.Selected
	}
	if opts.SelectFile.IsSome() {
		if err := applyTrackFileSelection(tracks, opts.SelectFile); err != nil {
			return nil, "", false, err
		}
	} else if countSelectedTracks(tracks) == 0 {
		for i := range tracks {
			tracks[i].selected = true
		}
	}
	name := t.Name
	if name == "" {
		if segs := tracks[0].targetDest.DirSegments(); len(segs) > 0 {
			name = segs[len(segs)-1]
		} else {
			name = tracks[0].targetDest.Base()
		}
	}
	return tracks, name, true, nil
}

func resolveMultiTrackRootSegments(
	opts option.EffectiveTaskOptions,
	sourceURIs []string,
	flavor pathalg.LocalPathFlavor,
) ([]string, error) {
	if outRaw, ok := opts.Out.Get(); ok && strings.TrimSpace(outRaw) != "" {
		dest, err := pathalg.ParseLocalRootedDestFor(outRaw, flavor)
		if err != nil {
			return nil, err
		}
		return dest.Segments(), nil
	}
	stem := deriveStreamStem(sourceURIs)
	sanitized := pathalg.SanitizeFileNameFor(stem, flavor)
	if err := pathalg.ValidateLocalComponentFor(sanitized, flavor); err != nil {
		return nil, err
	}
	return []string{sanitized}, nil
}

func deriveStreamStem(sourceURIs []string) string {
	for _, rawURI := range sourceURIs {
		base := extractPlaylistURLBase(rawURI)
		if base == "" {
			continue
		}
		stem := stripPlaylistExtension(base)
		if stem == "" || stem == "." || stem == ".." {
			continue
		}
		return stem
	}
	return defaultStreamStem
}

func deriveTrackLeafFileName(tr resolvedTrackPlan, maxBaseBytes int, flavor pathalg.LocalPathFlavor) string {
	var raw string
	switch tr.kind {
	case trackKindPrimary:
		raw = "video" + inferPrimaryTrackExt(tr.playlist)
	case trackKindAudio:
		label := trackLabelTag(tr.language, tr.name)
		if label != "" {
			raw = "audio-" + label + inferAudioTrackExt(tr.playlist)
		} else {
			raw = "audio" + inferAudioTrackExt(tr.playlist)
		}
	case trackKindSubtitle:
		label := trackLabelTag(tr.language, tr.name)
		if label != "" {
			raw = "sub-" + label + inferSubtitleTrackExt(tr.playlist, tr.isWebVTT)
		} else {
			raw = "sub" + inferSubtitleTrackExt(tr.playlist, tr.isWebVTT)
		}
	default:
		raw = "track.bin"
	}
	return pathalg.SanitizeFileNameWithMaxBytesFor(raw, maxBaseBytes, flavor)
}

func trackLabelTag(lang, name string) string {
	if s := strings.TrimSpace(lang); s != "" {
		return s
	}
	return strings.TrimSpace(name)
}

func inferPrimaryTrackExt(pl *Playlist) string {
	if pl != nil && (pl.HasMap() || firstSegmentExtMatches(pl, ".m4s", ".mp4", ".m4v")) {
		return ".mp4"
	}
	return ".ts"
}

func inferAudioTrackExt(pl *Playlist) string {
	if pl == nil {
		return ".m4a"
	}
	switch {
	case pl.HasMap() || firstSegmentExtMatches(pl, ".m4s", ".m4a", ".mp4"):
		return ".m4a"
	case firstSegmentExtMatches(pl, ".aac"):
		return ".aac"
	case firstSegmentExtMatches(pl, ".ac3"):
		return ".ac3"
	case firstSegmentExtMatches(pl, ".ec3"):
		return ".ec3"
	default:
		return ".ts"
	}
}

func inferSubtitleTrackExt(pl *Playlist, isWebVTT bool) string {
	if isWebVTT {
		return ".vtt"
	}
	if pl == nil {
		return ".vtt"
	}
	switch {
	case firstSegmentExtMatches(pl, ".ttml", ".xml"):
		return ".ttml"
	case pl.HasMap() || firstSegmentExtMatches(pl, ".m4s", ".mp4"):
		return ".mp4"
	default:
		return ".vtt"
	}
}

func firstSegmentExtMatches(pl *Playlist, exts ...string) bool {
	if pl == nil || len(pl.Segments) == 0 {
		return false
	}
	ext := extractURIPathExt(pl.Segments[0].URI)
	if ext == "" {
		return false
	}
	for _, want := range exts {
		if strings.EqualFold(ext, want) {
			return true
		}
	}
	return false
}

func extractURIPathExt(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil {
		return ""
	}
	p := u.Path
	if slash := strings.LastIndexByte(p, '/'); slash >= 0 {
		p = p[slash+1:]
	}
	dot := strings.LastIndexByte(p, '.')
	if dot <= 0 || dot >= len(p)-1 {
		return ""
	}
	return strings.ToLower(p[dot:])
}

func allocateUniqueTrackDest(
	parts []string,
	partSuffix string,
	maxBaseBytes int,
	flavor pathalg.LocalPathFlavor,
	occupied map[string]struct{},
) (dest, partDest pathalg.LocalRootedDest, err error) {
	var zero pathalg.LocalRootedDest
	baseDest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, parts...)
	if err != nil {
		return zero, zero, err
	}
	basePart, err := baseDest.WithSuffix(partSuffix)
	if err != nil {
		return zero, zero, err
	}
	if !trackDestCollides(baseDest, basePart, flavor, occupied) {
		recordTrackDest(baseDest, basePart, flavor, occupied)
		return baseDest, basePart, nil
	}

	leaf := baseDest.Base()
	for attempt := 1; attempt <= maxTrackDedupAttempts; attempt++ {
		candBase, cErr := pathalg.ResolveConflictNameWithMaxBytesFor(leaf, attempt, maxBaseBytes, flavor)
		if cErr != nil {
			return zero, zero, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, cErr)
		}
		candDest, wErr := baseDest.WithBase(candBase)
		if wErr != nil {
			return zero, zero, wErr
		}
		candPart, sErr := candDest.WithSuffix(partSuffix)
		if sErr != nil {
			return zero, zero, sErr
		}
		if trackDestCollides(candDest, candPart, flavor, occupied) {
			continue
		}
		recordTrackDest(candDest, candPart, flavor, occupied)
		return candDest, candPart, nil
	}
	return zero, zero, fmt.Errorf("%w: too many colliding track paths for %s", ports.ErrInvalidArgument, baseDest.SlashPath())
}

func canonicalTrackKey(dest pathalg.LocalRootedDest, flavor pathalg.LocalPathFlavor) string {
	k := dest.SlashPath()
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(k)
	}
	return k
}

func trackDestCollides(
	dest, partDest pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
	occupied map[string]struct{},
) bool {
	if _, ok := occupied[canonicalTrackKey(dest, flavor)]; ok {
		return true
	}
	_, ok := occupied[canonicalTrackKey(partDest, flavor)]
	return ok
}

func recordTrackDest(
	dest, partDest pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
	occupied map[string]struct{},
) {
	occupied[canonicalTrackKey(dest, flavor)] = struct{}{}
	occupied[canonicalTrackKey(partDest, flavor)] = struct{}{}
}

func applyTrackFileSelection(tracks []resolvedTrackPlan, selOpt algebraic.Option[option.FileSelection]) error {
	sel, hasSel := selOpt.Get()
	if !hasSel {
		return nil
	}
	if !sel.IsValid() {
		return fmt.Errorf("%w: invalid select-file specification", ports.ErrInvalidArgument)
	}
	selectedCount := 0
	for i := range tracks {
		tracks[i].selected = sel.Contains(tracks[i].index)
		if tracks[i].selected {
			selectedCount++
		}
	}
	if selectedCount == 0 {
		return fmt.Errorf("%w: select-file %q matched none of %d tracks", ports.ErrInvalidArgument, sel.String(), len(tracks))
	}
	return nil
}

func countSelectedTracks(tracks []resolvedTrackPlan) int {
	n := 0
	for _, tr := range tracks {
		if tr.selected {
			n++
		}
	}
	return n
}
