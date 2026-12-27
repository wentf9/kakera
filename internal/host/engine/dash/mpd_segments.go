package dash

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

// parseSegmentBase 解析 <SegmentBase> 及其内嵌 <Initialization> 元素。
func (p *mpdParser) parseSegmentBase(start xml.StartElement, depth int) (*SegmentBase, error) {
	if depth > maxMPDXMLDepth {
		return nil, fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	ts, err := parseOptionalNonNegInt64(start.Attr, "timescale")
	if err != nil {
		return nil, err
	}
	sb := &SegmentBase{
		Timescale:  ts,
		IndexRange: strings.TrimSpace(attrOrEmpty(start.Attr, "indexRange")),
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: unexpected EOF inside <SegmentBase>", ErrInvalidMPD)
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return sb, nil
		case xml.StartElement:
			if t.Name.Local == "Initialization" {
				sb.Initialization = &Initialization{
					SourceURL: strings.TrimSpace(attrOrEmpty(t.Attr, "sourceURL")),
					Range:     strings.TrimSpace(attrOrEmpty(t.Attr, "range")),
				}
			}
			if err := p.skipElement(depth + 1); err != nil {
				return nil, err
			}
		}
	}
}

// parseSegmentList 解析 <SegmentList> 及其 <Initialization>/<SegmentURL> 子元素。
func (p *mpdParser) parseSegmentList(start xml.StartElement, depth int) (*SegmentList, error) {
	if depth > maxMPDXMLDepth {
		return nil, fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	ts, err := parseOptionalNonNegInt64(start.Attr, "timescale")
	if err != nil {
		return nil, err
	}
	dur, err := parseOptionalNonNegInt64(start.Attr, "duration")
	if err != nil {
		return nil, err
	}
	startNum, hasStartNum, err := parseOptionalInt64Presence(start.Attr, "startNumber")
	if err != nil || (hasStartNum && startNum < 0) {
		return nil, fmt.Errorf("%w: invalid SegmentList startNumber", ErrInvalidMPD)
	}
	sl := &SegmentList{
		Timescale:      ts,
		Duration:       dur,
		StartNumber:    startNum,
		HasStartNumber: hasStartNum,
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: unexpected EOF inside <SegmentList>", ErrInvalidMPD)
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return sl, nil
		case xml.StartElement:
			switch t.Name.Local {
			case "Initialization":
				sl.Initialization = &Initialization{
					SourceURL: strings.TrimSpace(attrOrEmpty(t.Attr, "sourceURL")),
					Range:     strings.TrimSpace(attrOrEmpty(t.Attr, "range")),
				}
			case "SegmentURL":
				sl.SegmentURLs = append(sl.SegmentURLs, SegmentURL{
					Media:      strings.TrimSpace(attrOrEmpty(t.Attr, "media")),
					MediaRange: strings.TrimSpace(attrOrEmpty(t.Attr, "mediaRange")),
					IndexRange: strings.TrimSpace(attrOrEmpty(t.Attr, "indexRange")),
				})
			}
			if err := p.skipElement(depth + 1); err != nil {
				return nil, err
			}
		}
	}
}

// parseSegmentTemplate 解析 <SegmentTemplate> 及其可选的 <SegmentTimeline> 子元素。
func (p *mpdParser) parseSegmentTemplate(start xml.StartElement, depth int) (*SegmentTemplate, error) {
	if depth > maxMPDXMLDepth {
		return nil, fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	st, err := parseSegmentTemplateAttrs(start.Attr)
	if err != nil {
		return nil, err
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: unexpected EOF inside <SegmentTemplate>", ErrInvalidMPD)
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return st, nil
		case xml.StartElement:
			if t.Name.Local == "SegmentTimeline" {
				tl, tlErr := p.parseSegmentTimeline(depth + 1)
				if tlErr != nil {
					return nil, tlErr
				}
				st.Timeline = tl
				continue
			}
			if err := p.skipElement(depth + 1); err != nil {
				return nil, err
			}
		}
	}
}

func parseSegmentTemplateAttrs(attrs []xml.Attr) (*SegmentTemplate, error) {
	ts, err := parseOptionalNonNegInt64(attrs, "timescale")
	if err != nil {
		return nil, err
	}
	dur, err := parseOptionalNonNegInt64(attrs, "duration")
	if err != nil {
		return nil, err
	}
	startNum, hasStartNum, err := parseOptionalInt64Presence(attrs, "startNumber")
	if err != nil || (hasStartNum && startNum < 0) {
		return nil, fmt.Errorf("%w: invalid SegmentTemplate startNumber", ErrInvalidMPD)
	}
	pto, hasPTO, err := parseOptionalInt64Presence(attrs, "presentationTimeOffset")
	if err != nil || (hasPTO && pto < 0) {
		return nil, fmt.Errorf("%w: invalid SegmentTemplate presentationTimeOffset", ErrInvalidMPD)
	}
	return &SegmentTemplate{
		Media:                  strings.TrimSpace(attrOrEmpty(attrs, "media")),
		Initialization:         strings.TrimSpace(attrOrEmpty(attrs, "initialization")),
		Timescale:              ts,
		Duration:               dur,
		StartNumber:            startNum,
		HasStartNumber:         hasStartNum,
		PresentationTimeOffset: pto,
		HasPTO:                 hasPTO,
	}, nil
}

func (p *mpdParser) parseSegmentTimeline(depth int) ([]TimelineEntry, error) {
	if depth > maxMPDXMLDepth {
		return nil, fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMPD, maxMPDXMLDepth)
	}
	var entries []TimelineEntry
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: unexpected EOF inside <SegmentTimeline>", ErrInvalidMPD)
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return entries, nil
		case xml.StartElement:
			if t.Name.Local == "S" {
				entry, sErr := parseTimelineSElement(t.Attr)
				if sErr != nil {
					return nil, sErr
				}
				entries = append(entries, entry)
			}
			if err := p.skipElement(depth + 1); err != nil {
				return nil, err
			}
		}
	}
}

func parseTimelineSElement(attrs []xml.Attr) (TimelineEntry, error) {
	tVal, hasT, err := parseOptionalInt64Presence(attrs, "t")
	if err != nil || (hasT && tVal < 0) {
		return TimelineEntry{}, fmt.Errorf("%w: invalid SegmentTimeline <S t>", ErrInvalidMPD)
	}
	dVal, hasD, err := parseOptionalInt64Presence(attrs, "d")
	if err != nil || !hasD || dVal <= 0 {
		return TimelineEntry{}, fmt.Errorf("%w: SegmentTimeline <S> requires positive d attribute", ErrInvalidMPD)
	}
	rVal, hasR, err := parseOptionalInt64Presence(attrs, "r")
	if err != nil || (hasR && rVal < -1) {
		return TimelineEntry{}, fmt.Errorf("%w: invalid SegmentTimeline <S r>", ErrInvalidMPD)
	}
	return TimelineEntry{T: tVal, HasT: hasT, D: dVal, R: rVal}, nil
}
