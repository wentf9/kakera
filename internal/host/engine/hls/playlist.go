package hls

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	// DefaultMaxPlaylistBytes 为单个播放列表的最大解析字节数上限。
	DefaultMaxPlaylistBytes int64 = 8 * miB
	// DefaultMaxSegments 为单个媒体播放列表允许的最大分片数上限。
	DefaultMaxSegments = 65536
	// DefaultMaxVariants 为主播放列表允许的最大变体数上限。
	DefaultMaxVariants = 1024
	// DefaultMaxMediaRenditions 为主播放列表允许的最大 #EXT-X-MEDIA 轨道数上限。
	DefaultMaxMediaRenditions = 4096
	// NoMapIndex 表示分片不关联任何 #EXT-X-MAP 初始化段。
	NoMapIndex = -1
)

// PlaylistKind 标识播放列表是主播放列表还是媒体播放列表。
//
//kakera:failclosed
type PlaylistKind uint8

const (
	PlaylistKindInvalid PlaylistKind = iota
	PlaylistKindMaster
	PlaylistKindMedia
)

// IsValid 校验播放列表种类是否为合法非零枚举值。
func (k PlaylistKind) IsValid() bool {
	return k == PlaylistKindMaster || k == PlaylistKindMedia
}

// PlaylistType 标识媒体播放列表的 #EXT-X-PLAYLIST-TYPE 枚举值。
//
//kakera:failclosed
type PlaylistType uint8

const (
	PlaylistTypeInvalid PlaylistType = iota
	PlaylistTypeVOD
	PlaylistTypeEVENT
)

// IsValid 校验播放列表类型是否为合法的 VOD 或 EVENT 枚举值。
func (t PlaylistType) IsValid() bool {
	switch t {
	case PlaylistTypeVOD, PlaylistTypeEVENT:
		return true
	default:
		return false
	}
}

// String 返回播放列表类型对应的标准 HLS 枚举文本。
func (t PlaylistType) String() string {
	switch t {
	case PlaylistTypeVOD:
		return "VOD"
	case PlaylistTypeEVENT:
		return "EVENT"
	default:
		return "invalid"
	}
}

// MediaType 标识 #EXT-X-MEDIA 中的 TYPE 枚举值。
//
//kakera:failclosed
type MediaType uint8

const (
	MediaTypeInvalid MediaType = iota
	MediaTypeAudio
	MediaTypeVideo
	MediaTypeSubtitles
	MediaTypeClosedCaptions
)

// IsValid 校验媒体轨道类型是否为合法非零枚举值。
func (m MediaType) IsValid() bool {
	switch m {
	case MediaTypeAudio, MediaTypeVideo, MediaTypeSubtitles, MediaTypeClosedCaptions:
		return true
	default:
		return false
	}
}

// String 返回媒体轨道类型对应的标准 HLS 枚举文本。
func (m MediaType) String() string {
	switch m {
	case MediaTypeAudio:
		return "AUDIO"
	case MediaTypeVideo:
		return "VIDEO"
	case MediaTypeSubtitles:
		return "SUBTITLES"
	case MediaTypeClosedCaptions:
		return "CLOSED-CAPTIONS"
	default:
		return "invalid"
	}
}

// KeyMethod 标识 #EXT-X-KEY 中支持的加密方式。
//
//kakera:failclosed
type KeyMethod uint8

const (
	KeyMethodInvalid KeyMethod = iota
	KeyMethodNone
	KeyMethodAES128
)

// IsValid 校验加密方式是否为合法受支持的枚举值。
func (m KeyMethod) IsValid() bool {
	return m == KeyMethodNone || m == KeyMethodAES128
}

// ByteRange 描述分片或初始化段在资源中的字节区间 [Offset, Offset+Length)。
type ByteRange struct {
	Offset int64
	Length int64
}

// End 返回半开区间的结束偏移。
func (b ByteRange) End() int64 {
	return b.Offset + b.Length
}

// KeyInfo 描述当前生效的分片解密参数。
type KeyInfo struct {
	Method        KeyMethod
	URI           string
	HasExplicitIV bool
	IV            [aesKeySize]byte
}

// MapSection 描述一个 #EXT-X-MAP 初始化段。
type MapSection struct {
	URI       string
	ByteRange *ByteRange
	Key       KeyInfo
}

// MediaRendition 描述主播放列表中的一条 #EXT-X-MEDIA 独立轨道定义。
type MediaRendition struct {
	Type            MediaType
	GroupID         string
	Name            string
	Language        string
	AssocLanguage   string
	URI             string
	Default         bool
	AutoSelect      bool
	Forced          bool
	Channels        string
	Characteristics string
}

// Variant 描述主播放列表中的一条 #EXT-X-STREAM-INF 码率变体。
type Variant struct {
	URI              string
	Bandwidth        int64
	AverageBandwidth int64
	Resolution       string
	Codecs           string
	FrameRate        float64
	AudioGroup       string
	VideoGroup       string
	SubtitlesGroup   string
	ClosedCaptions   string
}

// MediaSegment 描述媒体播放列表中的单个分片。
type MediaSegment struct {
	Index            int
	Sequence         uint64
	Discontinuity    bool
	DiscontinuitySeq uint64
	Duration         float64
	Title            string
	URI              string
	ByteRange        *ByteRange
	Key              KeyInfo
	MapIndex         int
}

// Playlist 表示解析后的 HLS 主播放列表或媒体播放列表。
type Playlist struct {
	Kind                  PlaylistKind
	PlaylistType          PlaylistType
	Version               int
	TargetDuration        float64
	MediaSequence         uint64
	DiscontinuitySequence uint64
	EndList               bool
	Media                 []MediaRendition
	Variants              []Variant
	Maps                  []MapSection
	Segments              []MediaSegment
}

// HasMap 返回播放列表是否包含至少一个 #EXT-X-MAP 初始化段。
func (p *Playlist) HasMap() bool {
	return p != nil && len(p.Maps) > 0
}

// IsLive 判断媒体播放列表是否为未完结的直播或 Event 流。
func (p *Playlist) IsLive() bool {
	return p != nil && p.Kind == PlaylistKindMedia && !p.EndList && p.PlaylistType != PlaylistTypeVOD
}

// SelectBestVariant 按带宽降序选出主播放列表中的最佳变体（相同带宽先出现者胜出）。
func (p *Playlist) SelectBestVariant() (Variant, bool) {
	if p == nil || p.Kind != PlaylistKindMaster || len(p.Variants) == 0 {
		return Variant{}, false
	}
	best := p.Variants[0]
	for _, v := range p.Variants[1:] {
		if v.Bandwidth > best.Bandwidth {
			best = v
		}
	}
	return best, true
}

// ParsePlaylist 使用默认上下界解析 M3U8 播放列表。
func ParsePlaylist(baseURI string, raw []byte) (*Playlist, error) {
	return parsePlaylistBounded(baseURI, raw, DefaultMaxPlaylistBytes, DefaultMaxSegments, DefaultMaxVariants)
}

func parsePlaylistBounded(
	baseURI string,
	raw []byte,
	maxBytes int64,
	maxSegments int,
	maxVariants int,
) (*Playlist, error) {
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%w: %d bytes exceeds limit %d", ErrPlaylistTooLarge, len(raw), maxBytes)
	}
	baseURL, err := parseStrictHTTPURL(baseURI)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid base URI %s: %w", ErrInvalidPlaylist, redact.URL(baseURI), err)
	}
	cleaned := trimUTF8BOM(raw)
	lines := splitPlaylistLines(cleaned)
	if len(lines) == 0 || lines[0] != "#EXTM3U" {
		return nil, fmt.Errorf("%w: missing required #EXTM3U header on first line", ErrInvalidPlaylist)
	}

	st := &playlistParserState{
		baseURL:     baseURL,
		maxSegments: maxSegments,
		maxVariants: maxVariants,
		activeKey:   KeyInfo{Method: KeyMethodNone},
		activeMap:   NoMapIndex,
		playlist:    &Playlist{Version: 1},
	}
	for i := 1; i < len(lines); i++ {
		if err := st.processLine(i+1, lines[i]); err != nil {
			return nil, err
		}
	}
	return st.finalize()
}

type pendingByteRange struct {
	length      int64
	hasExplicit bool
	offset      int64
}

type playlistParserState struct {
	baseURL     *url.URL
	maxSegments int
	maxVariants int

	playlist             *Playlist
	hasMediaSeqTag       bool
	hasDiscSeqTag        bool
	hasPlaylistTypeTag   bool
	hasVariantTag        bool
	hasMediaTag          bool
	activeKey            KeyInfo
	activeMap            int
	curDiscontinuitySeq  uint64
	pendingDiscontinuity bool
	seenDiscontinuity    bool
	pendingVariant       *Variant
	hasPendingExtInf     bool
	pendingDuration      float64
	pendingTitle         string
	pendingRange         *pendingByteRange

	prevSegHasRange bool
	prevSegURI      string
	prevSegEnd      int64
}

func (s *playlistParserState) processLine(lineNum int, line string) error {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "#") {
		return s.processCommentOrTag(lineNum, trimmed)
	}
	return s.processURILine(lineNum, trimmed)
}

func (s *playlistParserState) processCommentOrTag(lineNum int, line string) error {
	if !strings.HasPrefix(line, "#EXT") {
		return nil
	}
	tag, val, hasVal := strings.Cut(line, ":")
	switch tag {
	case "#EXTM3U":
		return nil
	case "#EXT-X-VERSION":
		return s.handleVersion(lineNum, val, hasVal)
	case "#EXT-X-MEDIA":
		return s.handleMedia(lineNum, val, hasVal)
	case "#EXT-X-STREAM-INF":
		return s.handleStreamInf(lineNum, val, hasVal)
	case "#EXT-X-PLAYLIST-TYPE":
		return s.handlePlaylistType(lineNum, val, hasVal)
	case "#EXT-X-TARGETDURATION":
		return s.handleTargetDuration(lineNum, val, hasVal)
	case "#EXT-X-MEDIA-SEQUENCE":
		return s.handleMediaSequence(lineNum, val, hasVal)
	case "#EXT-X-DISCONTINUITY-SEQUENCE":
		return s.handleDiscontinuitySequence(lineNum, val, hasVal)
	case "#EXT-X-DISCONTINUITY":
		return s.handleDiscontinuity(lineNum)
	case "#EXT-X-KEY":
		return s.handleKey(lineNum, val, hasVal)
	case "#EXT-X-MAP":
		return s.handleMap(lineNum, val, hasVal)
	case "#EXTINF":
		return s.handleExtInf(lineNum, val, hasVal)
	case "#EXT-X-BYTERANGE":
		return s.handleByteRange(lineNum, val, hasVal)
	case "#EXT-X-ENDLIST":
		return s.handleEndList(lineNum)
	default:
		// 按 RFC 8216 §6.3.1 忽略未知 #EXT 标签以保持向前兼容。
		return nil
	}
}

func (s *playlistParserState) markMaster(lineNum int) error {
	if s.hasMediaTag {
		return fmt.Errorf("%w: line %d mixes master and media playlist tags", ErrInvalidPlaylist, lineNum)
	}
	s.hasVariantTag = true
	return nil
}

func (s *playlistParserState) markMedia(lineNum int) error {
	if s.hasVariantTag {
		return fmt.Errorf("%w: line %d mixes media and master playlist tags", ErrInvalidPlaylist, lineNum)
	}
	s.hasMediaTag = true
	return nil
}

func (s *playlistParserState) handleVersion(lineNum int, val string, hasVal bool) error {
	if !hasVal {
		return fmt.Errorf("%w: line %d malformed #EXT-X-VERSION", ErrInvalidPlaylist, lineNum)
	}
	v, err := strconv.Atoi(strings.TrimSpace(val))
	if err != nil || v <= 0 {
		return fmt.Errorf("%w: line %d invalid #EXT-X-VERSION %q", ErrInvalidPlaylist, lineNum, val)
	}
	s.playlist.Version = v
	return nil
}

func (s *playlistParserState) handlePlaylistType(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal || s.hasPlaylistTypeTag {
		return fmt.Errorf("%w: line %d malformed or duplicate #EXT-X-PLAYLIST-TYPE", ErrInvalidPlaylist, lineNum)
	}
	switch strings.TrimSpace(val) {
	case "VOD":
		s.playlist.PlaylistType = PlaylistTypeVOD
	case "EVENT":
		s.playlist.PlaylistType = PlaylistTypeEVENT
	default:
		return fmt.Errorf("%w: line %d invalid #EXT-X-PLAYLIST-TYPE %q", ErrInvalidPlaylist, lineNum, val)
	}
	s.hasPlaylistTypeTag = true
	return nil
}

func (s *playlistParserState) handleTargetDuration(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal {
		return fmt.Errorf("%w: line %d malformed #EXT-X-TARGETDURATION", ErrInvalidPlaylist, lineNum)
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
	if err != nil || math.IsNaN(d) || math.IsInf(d, 0) || d < 0 {
		return fmt.Errorf("%w: line %d invalid #EXT-X-TARGETDURATION", ErrInvalidPlaylist, lineNum)
	}
	s.playlist.TargetDuration = d
	return nil
}

func (s *playlistParserState) handleMediaSequence(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal || s.hasMediaSeqTag || len(s.playlist.Segments) > 0 {
		return fmt.Errorf("%w: line %d invalid or misplaced #EXT-X-MEDIA-SEQUENCE", ErrInvalidPlaylist, lineNum)
	}
	seq, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64)
	if err != nil {
		return fmt.Errorf("%w: line %d invalid #EXT-X-MEDIA-SEQUENCE", ErrInvalidPlaylist, lineNum)
	}
	s.playlist.MediaSequence = seq
	s.hasMediaSeqTag = true
	return nil
}

func (s *playlistParserState) handleDiscontinuitySequence(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal || s.hasDiscSeqTag || len(s.playlist.Segments) > 0 || s.seenDiscontinuity {
		return fmt.Errorf("%w: line %d invalid or misplaced #EXT-X-DISCONTINUITY-SEQUENCE", ErrInvalidPlaylist, lineNum)
	}
	seq, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64)
	if err != nil {
		return fmt.Errorf("%w: line %d invalid #EXT-X-DISCONTINUITY-SEQUENCE", ErrInvalidPlaylist, lineNum)
	}
	s.playlist.DiscontinuitySequence = seq
	s.curDiscontinuitySeq = seq
	s.hasDiscSeqTag = true
	return nil
}

func (s *playlistParserState) handleDiscontinuity(lineNum int) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	s.seenDiscontinuity = true
	s.pendingDiscontinuity = true
	s.curDiscontinuitySeq++
	return nil
}

func (s *playlistParserState) handleKey(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal {
		return fmt.Errorf("%w: line %d malformed #EXT-X-KEY", ErrInvalidPlaylist, lineNum)
	}
	attrs, err := parseAttributeList(val)
	if err != nil {
		return fmt.Errorf("%w: line %d #EXT-X-KEY: %w", ErrInvalidPlaylist, lineNum, err)
	}
	methodAttr, ok := attrs["METHOD"]
	if !ok || methodAttr.quoted {
		return fmt.Errorf("%w: line %d #EXT-X-KEY missing METHOD", ErrInvalidPlaylist, lineNum)
	}
	switch methodAttr.value {
	case "NONE":
		s.activeKey = KeyInfo{Method: KeyMethodNone}
		return nil
	case "AES-128":
		return s.parseAES128Key(lineNum, attrs)
	default:
		return fmt.Errorf("%w: line %d method %q is not supported", ErrUnsupportedEncryption, lineNum, methodAttr.value)
	}
}

func (s *playlistParserState) parseAES128Key(lineNum int, attrs map[string]attrValue) error {
	if kf, hasKF := attrs["KEYFORMAT"]; hasKF && kf.value != "" && kf.value != "identity" {
		return fmt.Errorf("%w: line %d KEYFORMAT %q is not supported", ErrUnsupportedEncryption, lineNum, kf.value)
	}
	uriAttr, hasURI := attrs["URI"]
	if !hasURI || !uriAttr.quoted || strings.TrimSpace(uriAttr.value) == "" {
		return fmt.Errorf("%w: line %d #EXT-X-KEY METHOD=AES-128 requires quoted URI", ErrInvalidPlaylist, lineNum)
	}
	resolvedKeyURI, err := resolveStrictHTTPURI(s.baseURL, uriAttr.value)
	if err != nil {
		return fmt.Errorf("%w: line %d invalid #EXT-X-KEY URI: %w", ErrInvalidPlaylist, lineNum, err)
	}
	key := KeyInfo{
		Method: KeyMethodAES128,
		URI:    resolvedKeyURI,
	}
	if ivAttr, hasIV := attrs["IV"]; hasIV {
		if ivAttr.quoted {
			return fmt.Errorf("%w: line %d #EXT-X-KEY IV must be an unquoted hex sequence", ErrInvalidPlaylist, lineNum)
		}
		iv, ivErr := parseHexIV(ivAttr.value)
		if ivErr != nil {
			return fmt.Errorf("%w: line %d invalid #EXT-X-KEY IV: %w", ErrInvalidPlaylist, lineNum, ivErr)
		}
		key.HasExplicitIV = true
		key.IV = iv
	}
	s.activeKey = key
	return nil
}

func (s *playlistParserState) handleMap(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal {
		return fmt.Errorf("%w: line %d malformed #EXT-X-MAP", ErrInvalidPlaylist, lineNum)
	}
	attrs, err := parseAttributeList(val)
	if err != nil {
		return fmt.Errorf("%w: line %d #EXT-X-MAP: %w", ErrInvalidPlaylist, lineNum, err)
	}
	uriAttr, hasURI := attrs["URI"]
	if !hasURI || !uriAttr.quoted || strings.TrimSpace(uriAttr.value) == "" {
		return fmt.Errorf("%w: line %d #EXT-X-MAP requires quoted URI", ErrInvalidPlaylist, lineNum)
	}
	resolvedURI, err := resolveStrictHTTPURI(s.baseURL, uriAttr.value)
	if err != nil {
		return fmt.Errorf("%w: line %d invalid #EXT-X-MAP URI: %w", ErrInvalidPlaylist, lineNum, err)
	}
	var br *ByteRange
	if brAttr, hasBR := attrs["BYTERANGE"]; hasBR {
		parsedBR, brErr := parseByteRangeSpec(brAttr.value)
		if brErr != nil {
			return fmt.Errorf("%w: line %d invalid #EXT-X-MAP BYTERANGE: %w", ErrInvalidPlaylist, lineNum, brErr)
		}
		offset := parsedBR.offset
		if !parsedBR.hasExplicit {
			// RFC 8216 §4.3.2.5：#EXT-X-MAP 省略偏移时默认从 0 开始。
			offset = 0
		}
		if offset > math.MaxInt64-parsedBR.length {
			return fmt.Errorf("%w: line %d #EXT-X-MAP BYTERANGE overflow", ErrInvalidPlaylist, lineNum)
		}
		br = &ByteRange{Offset: offset, Length: parsedBR.length}
	}
	if s.activeKey.Method == KeyMethodAES128 && !s.activeKey.HasExplicitIV {
		// RFC 8216 §4.3.2.5：初始化段无媒体序号，采用 AES-128 时必须提供显式 IV。
		return fmt.Errorf("%w: line %d encrypted #EXT-X-MAP requires explicit IV", ErrInvalidPlaylist, lineNum)
	}
	sec := MapSection{
		URI:       resolvedURI,
		ByteRange: br,
		Key:       s.activeKey,
	}
	if s.maxSegments > 0 && len(s.playlist.Maps) >= s.maxSegments {
		return fmt.Errorf("%w: too many #EXT-X-MAP sections", ErrTooManySegments)
	}
	s.playlist.Maps = append(s.playlist.Maps, sec)
	s.activeMap = len(s.playlist.Maps) - 1
	return nil
}

func (s *playlistParserState) handleExtInf(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal || s.hasPendingExtInf {
		return fmt.Errorf("%w: line %d malformed or duplicate #EXTINF", ErrInvalidPlaylist, lineNum)
	}
	durStr, title, _ := strings.Cut(val, ",")
	dur, err := strconv.ParseFloat(strings.TrimSpace(durStr), 64)
	if err != nil || math.IsNaN(dur) || math.IsInf(dur, 0) || dur < 0 {
		return fmt.Errorf("%w: line %d invalid #EXTINF duration", ErrInvalidPlaylist, lineNum)
	}
	s.hasPendingExtInf = true
	s.pendingDuration = dur
	s.pendingTitle = strings.TrimSpace(title)
	return nil
}

func (s *playlistParserState) handleByteRange(lineNum int, val string, hasVal bool) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	if !hasVal || s.pendingRange != nil {
		return fmt.Errorf("%w: line %d malformed or duplicate #EXT-X-BYTERANGE", ErrInvalidPlaylist, lineNum)
	}
	spec, err := parseByteRangeSpec(strings.TrimSpace(val))
	if err != nil {
		return fmt.Errorf("%w: line %d invalid #EXT-X-BYTERANGE: %w", ErrInvalidPlaylist, lineNum, err)
	}
	s.pendingRange = &spec
	return nil
}

func (s *playlistParserState) handleEndList(lineNum int) error {
	if err := s.markMedia(lineNum); err != nil {
		return err
	}
	s.playlist.EndList = true
	return nil
}

func (s *playlistParserState) processURILine(lineNum int, rawURI string) error {
	if s.pendingVariant != nil {
		return s.commitVariant(lineNum, rawURI)
	}
	if s.hasPendingExtInf {
		return s.commitSegment(lineNum, rawURI)
	}
	return fmt.Errorf("%w: line %d unexpected URI without preceding #EXTINF or #EXT-X-STREAM-INF", ErrInvalidPlaylist, lineNum)
}

func (s *playlistParserState) commitVariant(lineNum int, rawURI string) error {
	if s.maxVariants > 0 && len(s.playlist.Variants) >= s.maxVariants {
		return fmt.Errorf("%w: variant count exceeds limit %d", ErrTooManySegments, s.maxVariants)
	}
	resolved, err := resolveStrictHTTPURI(s.baseURL, rawURI)
	if err != nil {
		return fmt.Errorf("%w: line %d invalid variant URI: %w", ErrInvalidPlaylist, lineNum, err)
	}
	v := *s.pendingVariant
	v.URI = resolved
	s.pendingVariant = nil
	s.playlist.Variants = append(s.playlist.Variants, v)
	return nil
}

func (s *playlistParserState) commitSegment(lineNum int, rawURI string) error {
	if s.maxSegments > 0 && len(s.playlist.Segments) >= s.maxSegments {
		return fmt.Errorf("%w: segment count exceeds limit %d", ErrTooManySegments, s.maxSegments)
	}
	resolved, err := resolveStrictHTTPURI(s.baseURL, rawURI)
	if err != nil {
		return fmt.Errorf("%w: line %d invalid segment URI: %w", ErrInvalidPlaylist, lineNum, err)
	}
	br, err := s.resolvePendingByteRange(lineNum, resolved)
	if err != nil {
		return err
	}
	idx := len(s.playlist.Segments)
	seg := MediaSegment{
		Index:            idx,
		Sequence:         s.playlist.MediaSequence + uint64(idx),
		Discontinuity:    s.pendingDiscontinuity,
		DiscontinuitySeq: s.curDiscontinuitySeq,
		Duration:         s.pendingDuration,
		Title:            s.pendingTitle,
		URI:              resolved,
		ByteRange:        br,
		Key:              s.activeKey,
		MapIndex:         s.activeMap,
	}
	s.playlist.Segments = append(s.playlist.Segments, seg)
	s.hasPendingExtInf = false
	s.pendingDuration = 0
	s.pendingTitle = ""
	s.pendingRange = nil
	s.pendingDiscontinuity = false
	if br != nil {
		s.prevSegHasRange = true
		s.prevSegURI = resolved
		s.prevSegEnd = br.End()
	} else {
		s.prevSegHasRange = false
		s.prevSegURI = ""
		s.prevSegEnd = 0
	}
	return nil
}

func (s *playlistParserState) resolvePendingByteRange(lineNum int, resolvedURI string) (*ByteRange, error) {
	if s.pendingRange == nil {
		return nil, nil
	}
	spec := *s.pendingRange
	offset := spec.offset
	if !spec.hasExplicit {
		// RFC 8216 §4.3.2.2：隐式偏移的 BYTERANGE 只能紧接在同一 URI 的前一个分片之后延续。
		if !s.prevSegHasRange || s.prevSegURI != resolvedURI {
			return nil, fmt.Errorf("%w: line %d implicit #EXT-X-BYTERANGE requires a preceding ranged segment on the same URI", ErrInvalidPlaylist, lineNum)
		}
		offset = s.prevSegEnd
	}
	if offset > math.MaxInt64-spec.length {
		return nil, fmt.Errorf("%w: line %d #EXT-X-BYTERANGE offset+length overflow", ErrInvalidPlaylist, lineNum)
	}
	return &ByteRange{Offset: offset, Length: spec.length}, nil
}

func (s *playlistParserState) finalize() (*Playlist, error) {
	if s.pendingVariant != nil {
		return nil, fmt.Errorf("%w: trailing #EXT-X-STREAM-INF without URI", ErrInvalidPlaylist)
	}
	if s.hasPendingExtInf || s.pendingRange != nil {
		return nil, fmt.Errorf("%w: trailing #EXTINF or #EXT-X-BYTERANGE without segment URI", ErrInvalidPlaylist)
	}
	switch {
	case s.hasVariantTag:
		if len(s.playlist.Variants) == 0 {
			return nil, fmt.Errorf("%w: master playlist contains no variants", ErrInvalidPlaylist)
		}
		s.playlist.Kind = PlaylistKindMaster
		return s.playlist, nil
	case len(s.playlist.Segments) > 0:
		s.playlist.Kind = PlaylistKindMedia
		return s.playlist, nil
	default:
		return nil, fmt.Errorf("%w: playlist contains neither variants nor media segments", ErrInvalidPlaylist)
	}
}
