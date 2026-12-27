package dash

import (
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

// computePeriodWindows 根据 ISO/IEC 23009-1 §5.3.2.1 推导每个 Period 的有效持续时长。
func computePeriodWindows(mpd *MPD) []time.Duration {
	n := len(mpd.Periods)
	starts := make([]time.Duration, n)
	hasStarts := make([]bool, n)
	durs := make([]time.Duration, n)

	for i, per := range mpd.Periods {
		if per.HasStart {
			starts[i] = per.Start
			hasStarts[i] = true
		} else if i == 0 {
			starts[i] = 0
			hasStarts[i] = true
		} else if hasStarts[i-1] && mpd.Periods[i-1].HasDuration {
			starts[i] = starts[i-1] + mpd.Periods[i-1].Duration
			hasStarts[i] = true
		}
	}

	for i, per := range mpd.Periods {
		if per.HasDuration {
			durs[i] = per.Duration
			continue
		}
		if i+1 < n && hasStarts[i] && hasStarts[i+1] && starts[i+1] >= starts[i] {
			durs[i] = starts[i+1] - starts[i]
			continue
		}
		if i == n-1 && mpd.HasPresentationDuration && hasStarts[i] && mpd.MediaPresentationDuration >= starts[i] {
			durs[i] = mpd.MediaPresentationDuration - starts[i]
		}
	}
	return durs
}

// resolveBaseURLChain 依次按层级（manifest -> MPD -> Period -> AdaptationSet -> Representation）解析 BaseURL。
func resolveBaseURLChain(manifestURI string, levels ...[]string) (string, error) {
	cur, err := parseStrictHTTPURL(manifestURI)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidMPD, err)
	}
	for _, list := range levels {
		if len(list) == 0 {
			continue
		}
		next, err := resolveStrictHTTPURI(cur, list[0])
		if err != nil {
			return "", err
		}
		cur = next
	}
	return cur.String(), nil
}

func resolveStrictHTTPURI(base *url.URL, ref string) (*url.URL, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || hasControlOrWhitespace(trimmed) {
		return nil, fmt.Errorf("%w: invalid URI reference %q", ErrInvalidMPD, ref)
	}
	parsedRef, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed URI %q: %w", ErrInvalidMPD, ref, err)
	}
	resolved := base.ResolveReference(parsedRef)
	return parseStrictHTTPURL(resolved.String())
}

func parseStrictHTTPURL(raw string) (*url.URL, error) {
	if raw == "" || hasControlOrWhitespace(raw) {
		return nil, fmt.Errorf("%w: empty or control-character URL", ErrInvalidMPD)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed URL: %w", ErrInvalidMPD, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: only http/https URLs with host are allowed", ErrInvalidMPD)
	}
	return u, nil
}

// expandRepresentationSegments 将指定 Period/AdaptationSet/Representation 展开为顺序分段列表。
func expandRepresentationSegments(
	manifestURI string,
	mpd *MPD,
	periodIdx int,
	periodDur time.Duration,
	as *AdaptationSet,
	rep *Representation,
	maxSegments int,
) ([]MediaSegment, error) {
	per := &mpd.Periods[periodIdx]
	baseStr, err := resolveBaseURLChain(manifestURI, mpd.BaseURLs, per.BaseURLs, as.BaseURLs, rep.BaseURLs)
	if err != nil {
		return nil, err
	}
	baseURL, err := parseStrictHTTPURL(baseStr)
	if err != nil {
		return nil, err
	}

	tmpl := mergeSegmentTemplates(per.SegmentTemplate, as.SegmentTemplate, rep.SegmentTemplate)
	if tmpl != nil {
		return expandTemplateSegments(baseURL, periodIdx, periodDur, rep, tmpl, maxSegments)
	}
	segList := mergeSegmentLists(per.SegmentList, as.SegmentList, rep.SegmentList)
	if segList != nil {
		return expandListSegments(baseURL, periodIdx, segList, maxSegments)
	}
	segBase := mergeSegmentBases(per.SegmentBase, as.SegmentBase, rep.SegmentBase)
	hasExplicitBase := len(mpd.BaseURLs) > 0 || len(per.BaseURLs) > 0 || len(as.BaseURLs) > 0 || len(rep.BaseURLs) > 0
	if !hasExplicitBase {
		return nil, fmt.Errorf("%w: representation %q has no SegmentTemplate, SegmentList, or BaseURL", ErrInvalidMPD, rep.ID)
	}
	return expandBaseSegments(baseURL, periodIdx, segBase, maxSegments)
}

func mergeSegmentTemplates(layers ...*SegmentTemplate) *SegmentTemplate {
	var out *SegmentTemplate
	for _, l := range layers {
		if l == nil {
			continue
		}
		if out == nil {
			cp := *l
			out = &cp
			continue
		}
		if l.Media != "" {
			out.Media = l.Media
		}
		if l.Initialization != "" {
			out.Initialization = l.Initialization
		}
		if l.Timescale > 0 {
			out.Timescale = l.Timescale
		}
		if l.Duration > 0 {
			out.Duration = l.Duration
		}
		if l.HasStartNumber {
			out.StartNumber = l.StartNumber
			out.HasStartNumber = true
		}
		if l.HasPTO {
			out.PresentationTimeOffset = l.PresentationTimeOffset
			out.HasPTO = true
		}
		if len(l.Timeline) > 0 {
			out.Timeline = l.Timeline
		}
	}
	return out
}

func mergeSegmentLists(layers ...*SegmentList) *SegmentList {
	var out *SegmentList
	for _, l := range layers {
		if l == nil {
			continue
		}
		if out == nil {
			cp := *l
			out = &cp
			continue
		}
		if l.Timescale > 0 {
			out.Timescale = l.Timescale
		}
		if l.Duration > 0 {
			out.Duration = l.Duration
		}
		if l.HasStartNumber {
			out.StartNumber = l.StartNumber
			out.HasStartNumber = true
		}
		if l.Initialization != nil {
			out.Initialization = l.Initialization
		}
		if len(l.SegmentURLs) > 0 {
			out.SegmentURLs = l.SegmentURLs
		}
	}
	return out
}

func mergeSegmentBases(layers ...*SegmentBase) *SegmentBase {
	var out *SegmentBase
	for _, l := range layers {
		if l == nil {
			continue
		}
		if out == nil {
			cp := *l
			out = &cp
			continue
		}
		if l.Timescale > 0 {
			out.Timescale = l.Timescale
		}
		if l.IndexRange != "" {
			out.IndexRange = l.IndexRange
		}
		if l.Initialization != nil {
			out.Initialization = l.Initialization
		}
	}
	return out
}

func expandTemplateSegments(
	baseURL *url.URL,
	periodIdx int,
	periodDur time.Duration,
	rep *Representation,
	tmpl *SegmentTemplate,
	maxSegments int,
) ([]MediaSegment, error) {
	if tmpl.Media == "" {
		return nil, fmt.Errorf("%w: SegmentTemplate missing media attribute", ErrInvalidMPD)
	}
	timescale := tmpl.Timescale
	if timescale <= 0 {
		timescale = 1
	}
	startNumber := int64(1)
	if tmpl.HasStartNumber {
		startNumber = tmpl.StartNumber
	}

	var initURI string
	if tmpl.Initialization != "" {
		expandedInit, err := expandSegmentTemplate(tmpl.Initialization, templateVars{
			representationID: rep.ID,
			bandwidth:        rep.Bandwidth,
			number:           startNumber,
		})
		if err != nil {
			return nil, err
		}
		resolvedInit, err := resolveStrictHTTPURI(baseURL, expandedInit)
		if err != nil {
			return nil, err
		}
		initURI = resolvedInit.String()
	}

	if len(tmpl.Timeline) > 0 {
		return expandTemplateTimeline(baseURL, periodIdx, periodDur, rep, tmpl, timescale, startNumber, initURI, maxSegments)
	}
	return expandTemplateDuration(baseURL, periodIdx, periodDur, rep, tmpl, timescale, startNumber, initURI, maxSegments)
}

func expandTemplateTimeline(
	baseURL *url.URL,
	periodIdx int,
	periodDur time.Duration,
	rep *Representation,
	tmpl *SegmentTemplate,
	timescale, startNumber int64,
	initURI string,
	maxSegments int,
) ([]MediaSegment, error) {
	var segs []MediaSegment
	var curTime int64
	var baseTime int64
	curNum := startNumber

	for i, entry := range tmpl.Timeline {
		if entry.HasT {
			curTime = entry.T
			if i == 0 {
				baseTime = entry.T
			}
		} else if i == 0 {
			baseTime = tmpl.PresentationTimeOffset
			curTime = baseTime
		}

		repeatCount, err := resolveTimelineRepeatCount(
			tmpl.Timeline, i, curTime, baseTime, entry.D, entry.R, periodDur, timescale, maxSegments-len(segs),
		)
		if err != nil {
			return nil, err
		}
		for range repeatCount {
			if len(segs) >= maxSegments {
				return nil, fmt.Errorf("%w: exceeded %d segments", ErrTooManySegments, maxSegments)
			}
			expanded, err := expandSegmentTemplate(tmpl.Media, templateVars{
				representationID: rep.ID,
				bandwidth:        rep.Bandwidth,
				number:           curNum,
				time:             curTime,
			})
			if err != nil {
				return nil, err
			}
			resolved, err := resolveStrictHTTPURI(baseURL, expanded)
			if err != nil {
				return nil, err
			}
			segs = append(segs, MediaSegment{
				URI:       resolved.String(),
				InitURI:   initURI,
				PeriodIdx: periodIdx,
			})
			if curNum == math.MaxInt64 || entry.D > math.MaxInt64-curTime {
				return nil, fmt.Errorf("%w: SegmentTimeline number/time overflow", ErrInvalidMPD)
			}
			curNum++
			curTime += entry.D
		}
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("%w: SegmentTimeline produced zero segments", ErrInvalidMPD)
	}
	return segs, nil
}

func resolveTimelineRepeatCount(
	timeline []TimelineEntry,
	idx int,
	curTime, baseTime, d, r int64,
	periodDur time.Duration,
	timescale int64,
	budget int,
) (int, error) {
	if r >= 0 {
		if r >= int64(budget) {
			return 0, fmt.Errorf("%w: SegmentTimeline repeat %d exceeds segment budget %d", ErrTooManySegments, r+1, budget)
		}
		return int(r) + 1, nil
	}
	// r == -1：自动延展至下一 <S t="..."> 或当前 Period 结束时刻。
	var endTime int64
	switch {
	case idx+1 < len(timeline) && timeline[idx+1].HasT:
		endTime = timeline[idx+1].T
	case periodDur > 0:
		ticksFloat := periodDur.Seconds() * float64(timescale)
		if math.IsNaN(ticksFloat) || math.IsInf(ticksFloat, 0) || ticksFloat > float64(math.MaxInt64-baseTime) {
			return 0, fmt.Errorf("%w: SegmentTimeline duration ticks overflow", ErrInvalidMPD)
		}
		durTicks := int64(math.Round(ticksFloat))
		endTime = baseTime + durTicks
	default:
		return 0, fmt.Errorf("%w: SegmentTimeline r=\"-1\" requires Period or MPD duration", ErrInvalidMPD)
	}
	if endTime <= curTime {
		return 0, fmt.Errorf("%w: SegmentTimeline r=\"-1\" end time %d <= current time %d", ErrInvalidMPD, endTime, curTime)
	}
	remaining := endTime - curTime
	count := remaining / d
	if remaining%d != 0 {
		count++
	}
	if count > int64(budget) {
		return 0, fmt.Errorf("%w: SegmentTimeline r=\"-1\" expanded %d segments (budget %d)", ErrTooManySegments, count, budget)
	}
	return int(count), nil
}

func expandTemplateDuration(
	baseURL *url.URL,
	periodIdx int,
	periodDur time.Duration,
	rep *Representation,
	tmpl *SegmentTemplate,
	timescale, startNumber int64,
	initURI string,
	maxSegments int,
) ([]MediaSegment, error) {
	if tmpl.Duration <= 0 {
		return nil, fmt.Errorf("%w: SegmentTemplate without SegmentTimeline requires positive duration", ErrInvalidMPD)
	}
	if periodDur <= 0 {
		return nil, fmt.Errorf("%w: SegmentTemplate duration mode requires Period or MPD duration", ErrInvalidMPD)
	}
	totalTicks := periodDur.Seconds() * float64(timescale)
	ratio := totalTicks / float64(tmpl.Duration)
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio-1e-9 > float64(maxSegments) {
		return nil, fmt.Errorf("%w: SegmentTemplate exceeds segment limit %d", ErrTooManySegments, maxSegments)
	}
	count := int64(math.Ceil(ratio - 1e-9))
	if count < 1 {
		count = 1
	}
	if count > int64(maxSegments) {
		return nil, fmt.Errorf("%w: SegmentTemplate expanded %d segments (limit %d)", ErrTooManySegments, count, maxSegments)
	}
	if startNumber > math.MaxInt64-count || (count > 1 && tmpl.Duration > math.MaxInt64/(count-1)) {
		return nil, fmt.Errorf("%w: SegmentTemplate number/time overflow", ErrInvalidMPD)
	}
	maxSpan := int64(0)
	if count > 1 {
		maxSpan = (count - 1) * tmpl.Duration
	}
	if tmpl.PresentationTimeOffset > math.MaxInt64-maxSpan {
		return nil, fmt.Errorf("%w: SegmentTemplate presentationTimeOffset overflow", ErrInvalidMPD)
	}

	segs := make([]MediaSegment, 0, count)
	for i := range count {
		num := startNumber + i
		expanded, err := expandSegmentTemplate(tmpl.Media, templateVars{
			representationID: rep.ID,
			bandwidth:        rep.Bandwidth,
			number:           num,
			time:             tmpl.PresentationTimeOffset + i*tmpl.Duration,
		})
		if err != nil {
			return nil, err
		}
		resolved, err := resolveStrictHTTPURI(baseURL, expanded)
		if err != nil {
			return nil, err
		}
		segs = append(segs, MediaSegment{
			URI:       resolved.String(),
			InitURI:   initURI,
			PeriodIdx: periodIdx,
		})
	}
	return segs, nil
}

func expandListSegments(
	baseURL *url.URL,
	periodIdx int,
	sl *SegmentList,
	maxSegments int,
) ([]MediaSegment, error) {
	if len(sl.SegmentURLs) == 0 {
		return nil, fmt.Errorf("%w: SegmentList contains no <SegmentURL> entries", ErrInvalidMPD)
	}
	if len(sl.SegmentURLs) > maxSegments {
		return nil, fmt.Errorf("%w: SegmentList has %d segments (limit %d)", ErrTooManySegments, len(sl.SegmentURLs), maxSegments)
	}

	var initURI string
	var initRange *ByteRange
	if sl.Initialization != nil {
		var err error
		initURI, initRange, err = resolveInitialization(baseURL, sl.Initialization)
		if err != nil {
			return nil, err
		}
	}

	segs := make([]MediaSegment, 0, len(sl.SegmentURLs))
	for _, su := range sl.SegmentURLs {
		mediaURI := baseURL.String()
		if su.Media != "" {
			resolved, err := resolveStrictHTTPURI(baseURL, su.Media)
			if err != nil {
				return nil, err
			}
			mediaURI = resolved.String()
		}
		br, err := parseByteRange(su.MediaRange)
		if err != nil {
			return nil, err
		}
		if su.Media == "" && br == nil {
			return nil, fmt.Errorf("%w: SegmentURL must specify media or mediaRange", ErrInvalidMPD)
		}
		segs = append(segs, MediaSegment{
			URI:       mediaURI,
			ByteRange: br,
			InitURI:   initURI,
			InitRange: initRange,
			PeriodIdx: periodIdx,
		})
	}
	return segs, nil
}

func expandBaseSegments(
	baseURL *url.URL,
	periodIdx int,
	sb *SegmentBase,
	maxSegments int,
) ([]MediaSegment, error) {
	if maxSegments < 1 {
		return nil, fmt.Errorf("%w: segment budget exhausted", ErrTooManySegments)
	}
	mediaURI := baseURL.String()
	var initURI string
	var initRange *ByteRange
	if sb != nil && sb.Initialization != nil && sb.Initialization.SourceURL != "" {
		resolvedInit, br, err := resolveInitialization(baseURL, sb.Initialization)
		if err != nil {
			return nil, err
		}
		// 仅当初始化段指向独立 URL 时才单独拉取，避免同文件全量下载时重复拼接头部。
		if resolvedInit != mediaURI {
			initURI = resolvedInit
			initRange = br
		}
	}
	return []MediaSegment{{
		URI:       mediaURI,
		InitURI:   initURI,
		InitRange: initRange,
		PeriodIdx: periodIdx,
	}}, nil
}

func resolveInitialization(baseURL *url.URL, init *Initialization) (string, *ByteRange, error) {
	uri := baseURL.String()
	if init.SourceURL != "" {
		resolved, err := resolveStrictHTTPURI(baseURL, init.SourceURL)
		if err != nil {
			return "", nil, err
		}
		uri = resolved.String()
	}
	br, err := parseByteRange(init.Range)
	if err != nil {
		return "", nil, err
	}
	return uri, br, nil
}
