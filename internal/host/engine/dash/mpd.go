package dash

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultMaxManifestBytes 限制单个 MPD XML 清单的最大体积（8 MiB）。
	DefaultMaxManifestBytes = int64(8 * miB)
	// DefaultMaxSegments 限制单个 MPD 展开后的总分段数上限。
	DefaultMaxSegments = 65536

	maxMPDXMLDepth  = 48
	maxMPDXMLTokens = 500_000
)

// MPD 表示解析后的静态 MPEG-DASH 清单结构。
type MPD struct {
	Type                      string
	MediaPresentationDuration time.Duration
	HasPresentationDuration   bool
	BaseURLs                  []string
	Periods                   []Period
}

// Period 表示 MPD 中的单个时间段。
type Period struct {
	ID              string
	Start           time.Duration
	HasStart        bool
	Duration        time.Duration
	HasDuration     bool
	BaseURLs        []string
	SegmentBase     *SegmentBase
	SegmentList     *SegmentList
	SegmentTemplate *SegmentTemplate
	AdaptationSets  []AdaptationSet
}

// AdaptationSet 表示同一媒体类型/语言的自适应集合。
type AdaptationSet struct {
	ID                 string
	ContentType        string
	MimeType           string
	Lang               string
	Codecs             string
	Roles              []string
	BaseURLs           []string
	ContentProtections []ContentProtection
	SegmentBase        *SegmentBase
	SegmentList        *SegmentList
	SegmentTemplate    *SegmentTemplate
	Representations    []Representation
}

// Representation 表示具体码率/分辨率的媒体表示。
type Representation struct {
	ID                 string
	Bandwidth          int64
	Width              int
	Height             int
	MimeType           string
	Codecs             string
	BaseURLs           []string
	ContentProtections []ContentProtection
	SegmentBase        *SegmentBase
	SegmentList        *SegmentList
	SegmentTemplate    *SegmentTemplate
}

// ContentProtection 描述 DRM 保护声明。
type ContentProtection struct {
	SchemeIDURI string
	Value       string
}

// Initialization 描述初始化分片（如 fMP4 init.mp4）地址或范围。
type Initialization struct {
	SourceURL string
	Range     string
}

// SegmentBase 描述单文件/索引范围分段模式。
type SegmentBase struct {
	Timescale      int64
	IndexRange     string
	Initialization *Initialization
}

// SegmentURL 描述 SegmentList 中的单个媒体分片。
type SegmentURL struct {
	Media      string
	MediaRange string
	IndexRange string
}

// SegmentList 描述显式分段列表模式。
type SegmentList struct {
	Timescale      int64
	Duration       int64
	StartNumber    int64
	HasStartNumber bool
	Initialization *Initialization
	SegmentURLs    []SegmentURL
}

// TimelineEntry 描述 SegmentTimeline 中的单个 <S> 元素。
type TimelineEntry struct {
	T    int64
	HasT bool
	D    int64
	R    int64
}

// SegmentTemplate 描述模板寻址模式（支持 $Number$/$Time$ 与 SegmentTimeline）。
type SegmentTemplate struct {
	Media                  string
	Initialization         string
	Timescale              int64
	Duration               int64
	StartNumber            int64
	HasStartNumber         bool
	PresentationTimeOffset int64
	HasPTO                 bool
	Timeline               []TimelineEntry
}

// MediaSegment 表示展开后的可下载媒体分段（或其可选初始化段）。
type MediaSegment struct {
	URI       string
	ByteRange *ByteRange
	InitURI   string
	InitRange *ByteRange
	PeriodIdx int
}

// ParseMPD 解析并严格校验静态 MPEG-DASH MPD XML 文档。
// 强制禁用 XML 实体扩展并拒绝所有 xml.Directive（防 XXE / Billion Laughs），
// 对 type="dynamic" 执行 fail-closed 返回 ErrDynamicMPDUnsupported。
func ParseMPD(manifestURI string, data []byte) (*MPD, error) {
	return parseMPDBounded(manifestURI, data, DefaultMaxManifestBytes)
}

func parseMPDBounded(manifestURI string, data []byte, maxBytes int64) (*MPD, error) {
	if _, err := parseStrictHTTPURL(manifestURI); err != nil {
		return nil, fmt.Errorf("%w: invalid manifest URI: %w", ErrInvalidMPD, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty manifest", ErrInvalidMPD)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: size %d exceeds limit %d", ErrManifestTooLarge, len(data), maxBytes)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: manifest is not valid UTF-8", ErrInvalidMPD)
	}

	p := &mpdParser{dec: newSafeXMLDecoder(data)}
	return p.parse()
}

func newSafeXMLDecoder(data []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	// 禁用全部非内置实体，彻底阻断 XXE 与实体放大。
	dec.Entity = map[string]string{}
	return dec
}

type mpdParser struct {
	dec    *xml.Decoder
	tokens int
}

func (p *mpdParser) nextToken() (xml.Token, error) {
	p.tokens++
	if p.tokens > maxMPDXMLTokens {
		return nil, fmt.Errorf("%w: xml token count exceeds limit %d", ErrInvalidMPD, maxMPDXMLTokens)
	}
	tok, err := p.dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("%w: xml decode: %w", ErrInvalidMPD, err)
	}
	if _, isDirective := tok.(xml.Directive); isDirective {
		return nil, fmt.Errorf("%w: xml directive (DOCTYPE/ENTITY) is forbidden", ErrInvalidMPD)
	}
	return tok, nil
}

func (p *mpdParser) parse() (*MPD, error) {
	root, err := p.readMPDRootStart()
	if err != nil {
		return nil, err
	}
	mpd, err := buildMPDFromAttrs(root.Attr)
	if err != nil {
		return nil, err
	}
	if err := p.parseMPDChildren(mpd); err != nil {
		return nil, err
	}
	if err := p.ensureNoTrailingContent(); err != nil {
		return nil, err
	}
	if len(mpd.Periods) == 0 {
		return nil, fmt.Errorf("%w: MPD contains no <Period> elements", ErrInvalidMPD)
	}
	return mpd, nil
}

func (p *mpdParser) readMPDRootStart() (xml.StartElement, error) {
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return xml.StartElement{}, fmt.Errorf("%w: missing root <MPD> element", ErrInvalidMPD)
		}
		if err != nil {
			return xml.StartElement{}, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local != "MPD" {
				return xml.StartElement{}, fmt.Errorf("%w: unexpected root element <%s>", ErrInvalidMPD, t.Name.Local)
			}
			return t, nil
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return xml.StartElement{}, fmt.Errorf("%w: unexpected text before <MPD>", ErrInvalidMPD)
			}
		case xml.Comment, xml.ProcInst:
		}
	}
}

func buildMPDFromAttrs(attrs []xml.Attr) (*MPD, error) {
	mpd := &MPD{Type: "static"}
	if rawType, ok := getAttr(attrs, "type"); ok && strings.TrimSpace(rawType) != "" {
		t := strings.ToLower(strings.TrimSpace(rawType))
		switch t {
		case "static":
			mpd.Type = "static"
		case "dynamic":
			return nil, fmt.Errorf("%w: MPD type=\"dynamic\" live streams are unsupported", ErrDynamicMPDUnsupported)
		default:
			return nil, fmt.Errorf("%w: unknown MPD type %q", ErrInvalidMPD, rawType)
		}
	}
	if rawDur, ok := getAttr(attrs, "mediaPresentationDuration"); ok && strings.TrimSpace(rawDur) != "" {
		dur, err := ParseISO8601Duration(rawDur)
		if err != nil {
			return nil, err
		}
		mpd.MediaPresentationDuration = dur
		mpd.HasPresentationDuration = true
	}
	return mpd, nil
}

func (p *mpdParser) parseMPDChildren(mpd *MPD) error {
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF inside <MPD>", ErrInvalidMPD)
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if err := p.handleMPDChild(mpd, t); err != nil {
				return err
			}
		}
	}
}

func (p *mpdParser) handleMPDChild(mpd *MPD, start xml.StartElement) error {
	switch start.Name.Local {
	case "BaseURL":
		u, err := p.readTrimmedText(2)
		if err != nil {
			return err
		}
		if u != "" {
			mpd.BaseURLs = append(mpd.BaseURLs, u)
		}
		return nil
	case "Period":
		per, err := p.parsePeriod(start, 2)
		if err != nil {
			return err
		}
		mpd.Periods = append(mpd.Periods, per)
		return nil
	default:
		return p.skipElement(2)
	}
}

func (p *mpdParser) parsePeriod(start xml.StartElement, depth int) (Period, error) {
	if depth > maxMPDXMLDepth {
		return Period{}, fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	per := Period{ID: attrOrEmpty(start.Attr, "id")}
	if rawStart, ok := getAttr(start.Attr, "start"); ok && strings.TrimSpace(rawStart) != "" {
		d, err := ParseISO8601Duration(rawStart)
		if err != nil {
			return Period{}, err
		}
		per.Start = d
		per.HasStart = true
	}
	if rawDur, ok := getAttr(start.Attr, "duration"); ok && strings.TrimSpace(rawDur) != "" {
		d, err := ParseISO8601Duration(rawDur)
		if err != nil {
			return Period{}, err
		}
		per.Duration = d
		per.HasDuration = true
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return Period{}, fmt.Errorf("%w: unexpected EOF inside <Period>", ErrInvalidMPD)
		}
		if err != nil {
			return Period{}, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return per, nil
		case xml.StartElement:
			if err := p.handlePeriodChild(&per, t, depth+1); err != nil {
				return Period{}, err
			}
		}
	}
}

func (p *mpdParser) handlePeriodChild(per *Period, start xml.StartElement, depth int) error {
	switch start.Name.Local {
	case "BaseURL":
		u, err := p.readTrimmedText(depth)
		if err != nil {
			return err
		}
		if u != "" {
			per.BaseURLs = append(per.BaseURLs, u)
		}
		return nil
	case "SegmentBase":
		sb, err := p.parseSegmentBase(start, depth)
		if err != nil {
			return err
		}
		per.SegmentBase = sb
		return nil
	case "SegmentList":
		sl, err := p.parseSegmentList(start, depth)
		if err != nil {
			return err
		}
		per.SegmentList = sl
		return nil
	case "SegmentTemplate":
		st, err := p.parseSegmentTemplate(start, depth)
		if err != nil {
			return err
		}
		per.SegmentTemplate = st
		return nil
	case "AdaptationSet":
		as, err := p.parseAdaptationSet(start, depth)
		if err != nil {
			return err
		}
		per.AdaptationSets = append(per.AdaptationSets, as)
		return nil
	default:
		return p.skipElement(depth)
	}
}

func (p *mpdParser) parseAdaptationSet(start xml.StartElement, depth int) (AdaptationSet, error) {
	if depth > maxMPDXMLDepth {
		return AdaptationSet{}, fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	as := AdaptationSet{
		ID:          attrOrEmpty(start.Attr, "id"),
		ContentType: strings.ToLower(strings.TrimSpace(attrOrEmpty(start.Attr, "contentType"))),
		MimeType:    strings.ToLower(strings.TrimSpace(attrOrEmpty(start.Attr, "mimeType"))),
		Lang:        strings.TrimSpace(attrOrEmpty(start.Attr, "lang")),
		Codecs:      strings.TrimSpace(attrOrEmpty(start.Attr, "codecs")),
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return AdaptationSet{}, fmt.Errorf("%w: unexpected EOF inside <AdaptationSet>", ErrInvalidMPD)
		}
		if err != nil {
			return AdaptationSet{}, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return as, nil
		case xml.StartElement:
			if err := p.handleAdaptationSetChild(&as, t, depth+1); err != nil {
				return AdaptationSet{}, err
			}
		}
	}
}

func (p *mpdParser) handleAdaptationSetChild(as *AdaptationSet, start xml.StartElement, depth int) error {
	switch start.Name.Local {
	case "BaseURL":
		u, err := p.readTrimmedText(depth)
		if err != nil {
			return err
		}
		if u != "" {
			as.BaseURLs = append(as.BaseURLs, u)
		}
		return nil
	case "Role":
		if val := strings.ToLower(strings.TrimSpace(attrOrEmpty(start.Attr, "value"))); val != "" {
			as.Roles = append(as.Roles, val)
		}
		return p.skipElement(depth)
	case "ContentProtection":
		as.ContentProtections = append(as.ContentProtections, ContentProtection{
			SchemeIDURI: strings.TrimSpace(attrOrEmpty(start.Attr, "schemeIdUri")),
			Value:       strings.TrimSpace(attrOrEmpty(start.Attr, "value")),
		})
		return p.skipElement(depth)
	case "SegmentBase":
		sb, err := p.parseSegmentBase(start, depth)
		if err != nil {
			return err
		}
		as.SegmentBase = sb
		return nil
	case "SegmentList":
		sl, err := p.parseSegmentList(start, depth)
		if err != nil {
			return err
		}
		as.SegmentList = sl
		return nil
	case "SegmentTemplate":
		st, err := p.parseSegmentTemplate(start, depth)
		if err != nil {
			return err
		}
		as.SegmentTemplate = st
		return nil
	case "Representation":
		rep, err := p.parseRepresentation(start, depth)
		if err != nil {
			return err
		}
		as.Representations = append(as.Representations, rep)
		return nil
	default:
		return p.skipElement(depth)
	}
}

func (p *mpdParser) parseRepresentation(start xml.StartElement, depth int) (Representation, error) {
	if depth > maxMPDXMLDepth {
		return Representation{}, fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	bw, err := parseOptionalNonNegInt64(start.Attr, "bandwidth")
	if err != nil {
		return Representation{}, err
	}
	w, err := parseOptionalNonNegInt(start.Attr, "width")
	if err != nil {
		return Representation{}, err
	}
	h, err := parseOptionalNonNegInt(start.Attr, "height")
	if err != nil {
		return Representation{}, err
	}
	rep := Representation{
		ID:        strings.TrimSpace(attrOrEmpty(start.Attr, "id")),
		Bandwidth: bw,
		Width:     w,
		Height:    h,
		MimeType:  strings.ToLower(strings.TrimSpace(attrOrEmpty(start.Attr, "mimeType"))),
		Codecs:    strings.TrimSpace(attrOrEmpty(start.Attr, "codecs")),
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return Representation{}, fmt.Errorf("%w: unexpected EOF inside <Representation>", ErrInvalidMPD)
		}
		if err != nil {
			return Representation{}, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return rep, nil
		case xml.StartElement:
			if err := p.handleRepresentationChild(&rep, t, depth+1); err != nil {
				return Representation{}, err
			}
		}
	}
}

func (p *mpdParser) handleRepresentationChild(rep *Representation, start xml.StartElement, depth int) error {
	switch start.Name.Local {
	case "BaseURL":
		u, err := p.readTrimmedText(depth)
		if err != nil {
			return err
		}
		if u != "" {
			rep.BaseURLs = append(rep.BaseURLs, u)
		}
		return nil
	case "ContentProtection":
		rep.ContentProtections = append(rep.ContentProtections, ContentProtection{
			SchemeIDURI: strings.TrimSpace(attrOrEmpty(start.Attr, "schemeIdUri")),
			Value:       strings.TrimSpace(attrOrEmpty(start.Attr, "value")),
		})
		return p.skipElement(depth)
	case "SegmentBase":
		sb, err := p.parseSegmentBase(start, depth)
		if err != nil {
			return err
		}
		rep.SegmentBase = sb
		return nil
	case "SegmentList":
		sl, err := p.parseSegmentList(start, depth)
		if err != nil {
			return err
		}
		rep.SegmentList = sl
		return nil
	case "SegmentTemplate":
		st, err := p.parseSegmentTemplate(start, depth)
		if err != nil {
			return err
		}
		rep.SegmentTemplate = st
		return nil
	default:
		return p.skipElement(depth)
	}
}

func (p *mpdParser) readTrimmedText(depth int) (string, error) {
	if depth > maxMPDXMLDepth {
		return "", fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	var b strings.Builder
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return "", fmt.Errorf("%w: unexpected EOF inside text element", ErrInvalidMPD)
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return strings.TrimSpace(b.String()), nil
		case xml.CharData:
			b.Write(t)
		case xml.StartElement:
			return "", fmt.Errorf("%w: unexpected nested element <%s>", ErrInvalidMPD, t.Name.Local)
		}
	}
}

func (p *mpdParser) skipElement(depth int) error {
	if depth > maxMPDXMLDepth {
		return fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF while skipping element", ErrInvalidMPD)
		}
		if err != nil {
			return err
		}
		switch tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if err := p.skipElement(depth + 1); err != nil {
				return err
			}
		}
	}
}

func (p *mpdParser) ensureNoTrailingContent() error {
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return fmt.Errorf("%w: unexpected trailing text after </MPD>", ErrInvalidMPD)
			}
		case xml.Comment, xml.ProcInst:
		default:
			return fmt.Errorf("%w: unexpected trailing XML token after </MPD>", ErrInvalidMPD)
		}
	}
}

func getAttr(attrs []xml.Attr, local string) (string, bool) {
	for _, a := range attrs {
		if a.Name.Local == local {
			return a.Value, true
		}
	}
	return "", false
}

func attrOrEmpty(attrs []xml.Attr, local string) string {
	v, _ := getAttr(attrs, local)
	return v
}

func parseOptionalNonNegInt64(attrs []xml.Attr, local string) (int64, error) {
	val, ok, err := parseOptionalInt64Presence(attrs, local)
	if err != nil {
		return 0, err
	}
	if ok && val < 0 {
		return 0, fmt.Errorf("%w: negative attribute %s=%d", ErrInvalidMPD, local, val)
	}
	return val, nil
}

func parseOptionalInt64Presence(attrs []xml.Attr, local string) (int64, bool, error) {
	raw, ok := getAttr(attrs, local)
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("%w: invalid integer attribute %s=%q", ErrInvalidMPD, local, raw)
	}
	return n, true, nil
}

func parseOptionalNonNegInt(attrs []xml.Attr, local string) (int, error) {
	n, err := parseOptionalNonNegInt64(attrs, local)
	if err != nil {
		return 0, err
	}
	if n > math.MaxInt {
		return 0, fmt.Errorf("%w: integer attribute %s overflow", ErrInvalidMPD, local)
	}
	return int(n), nil
}
