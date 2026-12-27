package hls

import (
	"fmt"
	"strconv"
	"strings"
)

func (s *playlistParserState) handleMedia(lineNum int, val string, hasVal bool) error {
	if err := s.markMaster(lineNum); err != nil {
		return err
	}
	if s.pendingVariant != nil {
		return fmt.Errorf("%w: line %d #EXT-X-STREAM-INF missing URI before #EXT-X-MEDIA", ErrInvalidPlaylist, lineNum)
	}
	if !hasVal {
		return fmt.Errorf("%w: line %d #EXT-X-MEDIA missing attributes", ErrInvalidPlaylist, lineNum)
	}
	if len(s.playlist.Media) >= DefaultMaxMediaRenditions {
		return fmt.Errorf("%w: #EXT-X-MEDIA count exceeds limit %d", ErrTooManySegments, DefaultMaxMediaRenditions)
	}
	attrs, err := parseAttributeList(val)
	if err != nil {
		return fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	rend, err := s.buildMediaRendition(lineNum, attrs)
	if err != nil {
		return err
	}
	s.playlist.Media = append(s.playlist.Media, rend)
	return nil
}

func (s *playlistParserState) buildMediaRendition(lineNum int, attrs map[string]attrValue) (MediaRendition, error) {
	mediaType, err := parseMediaTypeAttr(lineNum, attrs)
	if err != nil {
		return MediaRendition{}, err
	}
	groupID, hasGroup, err := parseOptionalQuotedAttr(attrs, "GROUP-ID")
	if err != nil || !hasGroup || strings.TrimSpace(groupID) == "" {
		return MediaRendition{}, fmt.Errorf("%w: line %d #EXT-X-MEDIA requires non-empty quoted GROUP-ID", ErrInvalidPlaylist, lineNum)
	}
	name, hasName, err := parseOptionalQuotedAttr(attrs, "NAME")
	if err != nil || !hasName || strings.TrimSpace(name) == "" {
		return MediaRendition{}, fmt.Errorf("%w: line %d #EXT-X-MEDIA requires non-empty quoted NAME", ErrInvalidPlaylist, lineNum)
	}
	resolvedURI, err := s.parseMediaRenditionURI(lineNum, mediaType, attrs)
	if err != nil {
		return MediaRendition{}, err
	}
	isDefault, isAutoSelect, isForced, err := parseMediaRenditionFlags(lineNum, attrs)
	if err != nil {
		return MediaRendition{}, err
	}
	lang, assocLang, channels, chars, err := parseMediaRenditionTextAttrs(lineNum, attrs)
	if err != nil {
		return MediaRendition{}, err
	}
	return MediaRendition{
		Type:            mediaType,
		GroupID:         groupID,
		Name:            name,
		Language:        lang,
		AssocLanguage:   assocLang,
		URI:             resolvedURI,
		Default:         isDefault,
		AutoSelect:      isAutoSelect,
		Forced:          isForced,
		Channels:        channels,
		Characteristics: chars,
	}, nil
}

func parseMediaRenditionTextAttrs(
	lineNum int,
	attrs map[string]attrValue,
) (lang, assocLang, channels, chars string, err error) {
	lang, _, err = parseOptionalQuotedAttr(attrs, "LANGUAGE")
	if err != nil {
		return "", "", "", "", fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	assocLang, _, err = parseOptionalQuotedAttr(attrs, "ASSOC-LANGUAGE")
	if err != nil {
		return "", "", "", "", fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	channels, _, err = parseOptionalQuotedAttr(attrs, "CHANNELS")
	if err != nil {
		return "", "", "", "", fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	chars, _, err = parseOptionalQuotedAttr(attrs, "CHARACTERISTICS")
	if err != nil {
		return "", "", "", "", fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	return lang, assocLang, channels, chars, nil
}

func parseMediaTypeAttr(lineNum int, attrs map[string]attrValue) (MediaType, error) {
	typeAttr, ok := attrs["TYPE"]
	if !ok || typeAttr.quoted {
		return MediaTypeInvalid, fmt.Errorf("%w: line %d #EXT-X-MEDIA missing unquoted TYPE", ErrInvalidPlaylist, lineNum)
	}
	switch typeAttr.value {
	case "AUDIO":
		return MediaTypeAudio, nil
	case "VIDEO":
		return MediaTypeVideo, nil
	case "SUBTITLES":
		return MediaTypeSubtitles, nil
	case "CLOSED-CAPTIONS":
		return MediaTypeClosedCaptions, nil
	default:
		return MediaTypeInvalid, fmt.Errorf("%w: line %d #EXT-X-MEDIA invalid TYPE %q", ErrInvalidPlaylist, lineNum, typeAttr.value)
	}
}

func (s *playlistParserState) parseMediaRenditionURI(
	lineNum int,
	mediaType MediaType,
	attrs map[string]attrValue,
) (string, error) {
	uriRaw, hasURI, err := parseOptionalQuotedAttr(attrs, "URI")
	if err != nil {
		return "", fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	if !hasURI {
		return "", nil
	}
	if mediaType == MediaTypeClosedCaptions {
		return "", fmt.Errorf("%w: line %d #EXT-X-MEDIA TYPE=CLOSED-CAPTIONS must not include URI", ErrInvalidPlaylist, lineNum)
	}
	if strings.TrimSpace(uriRaw) == "" {
		return "", fmt.Errorf("%w: line %d #EXT-X-MEDIA URI must not be empty", ErrInvalidPlaylist, lineNum)
	}
	resolved, err := resolveStrictHTTPURI(s.baseURL, uriRaw)
	if err != nil {
		return "", fmt.Errorf("%w: line %d invalid #EXT-X-MEDIA URI: %w", ErrInvalidPlaylist, lineNum, err)
	}
	return resolved, nil
}

func parseMediaRenditionFlags(lineNum int, attrs map[string]attrValue) (isDefault, isAutoSelect, isForced bool, err error) {
	isDefault, _, err = parseOptionalYesNoAttr(attrs, "DEFAULT")
	if err != nil {
		return false, false, false, fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	var hasAuto bool
	isAutoSelect, hasAuto, err = parseOptionalYesNoAttr(attrs, "AUTOSELECT")
	if err != nil {
		return false, false, false, fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	if isDefault && hasAuto && !isAutoSelect {
		return false, false, false, fmt.Errorf("%w: line %d #EXT-X-MEDIA DEFAULT=YES conflicts with AUTOSELECT=NO", ErrInvalidPlaylist, lineNum)
	}
	isForced, _, err = parseOptionalYesNoAttr(attrs, "FORCED")
	if err != nil {
		return false, false, false, fmt.Errorf("%w: line %d #EXT-X-MEDIA: %w", ErrInvalidPlaylist, lineNum, err)
	}
	return isDefault, isAutoSelect, isForced, nil
}

func (s *playlistParserState) handleStreamInf(lineNum int, val string, hasVal bool) error {
	if err := s.markMaster(lineNum); err != nil {
		return err
	}
	if s.pendingVariant != nil {
		return fmt.Errorf("%w: line %d #EXT-X-STREAM-INF missing URI for preceding variant", ErrInvalidPlaylist, lineNum)
	}
	if !hasVal {
		return fmt.Errorf("%w: line %d #EXT-X-STREAM-INF missing attributes", ErrInvalidPlaylist, lineNum)
	}
	attrs, err := parseAttributeList(val)
	if err != nil {
		return fmt.Errorf("%w: line %d #EXT-X-STREAM-INF: %w", ErrInvalidPlaylist, lineNum, err)
	}
	v, err := parseStreamInfVariant(lineNum, attrs)
	if err != nil {
		return err
	}
	s.pendingVariant = v
	return nil
}

func parseStreamInfVariant(lineNum int, attrs map[string]attrValue) (*Variant, error) {
	bwAttr, ok := attrs["BANDWIDTH"]
	if !ok || bwAttr.quoted {
		return nil, fmt.Errorf("%w: line %d #EXT-X-STREAM-INF missing BANDWIDTH", ErrInvalidPlaylist, lineNum)
	}
	bw, err := strconv.ParseInt(bwAttr.value, 10, 64)
	if err != nil || bw <= 0 {
		return nil, fmt.Errorf("%w: line %d invalid BANDWIDTH %q", ErrInvalidPlaylist, lineNum, bwAttr.value)
	}
	var avgBW int64
	if avgAttr, hasAvg := attrs["AVERAGE-BANDWIDTH"]; hasAvg {
		parsedAvg, aErr := strconv.ParseInt(avgAttr.value, 10, 64)
		if aErr != nil || parsedAvg < 0 || avgAttr.quoted {
			return nil, fmt.Errorf("%w: line %d invalid AVERAGE-BANDWIDTH", ErrInvalidPlaylist, lineNum)
		}
		avgBW = parsedAvg
	}
	frameRate, err := parseOptionalPositiveFloatAttr(attrs, "FRAME-RATE")
	if err != nil {
		return nil, fmt.Errorf("%w: line %d #EXT-X-STREAM-INF: %w", ErrInvalidPlaylist, lineNum, err)
	}
	audioGroup, videoGroup, subtitlesGroup, closedCaptions, err := parseStreamInfGroups(lineNum, attrs)
	if err != nil {
		return nil, err
	}
	return &Variant{
		Bandwidth:        bw,
		AverageBandwidth: avgBW,
		Resolution:       attrs["RESOLUTION"].value,
		Codecs:           attrs["CODECS"].value,
		FrameRate:        frameRate,
		AudioGroup:       audioGroup,
		VideoGroup:       videoGroup,
		SubtitlesGroup:   subtitlesGroup,
		ClosedCaptions:   closedCaptions,
	}, nil
}

func parseStreamInfGroups(
	lineNum int,
	attrs map[string]attrValue,
) (audioGroup, videoGroup, subtitlesGroup, closedCaptions string, err error) {
	audioGroup, _, err = parseOptionalQuotedAttr(attrs, "AUDIO")
	if err != nil {
		return "", "", "", "", fmt.Errorf("%w: line %d #EXT-X-STREAM-INF: %w", ErrInvalidPlaylist, lineNum, err)
	}
	videoGroup, _, err = parseOptionalQuotedAttr(attrs, "VIDEO")
	if err != nil {
		return "", "", "", "", fmt.Errorf("%w: line %d #EXT-X-STREAM-INF: %w", ErrInvalidPlaylist, lineNum, err)
	}
	subtitlesGroup, _, err = parseOptionalQuotedAttr(attrs, "SUBTITLES")
	if err != nil {
		return "", "", "", "", fmt.Errorf("%w: line %d #EXT-X-STREAM-INF: %w", ErrInvalidPlaylist, lineNum, err)
	}
	closedCaptions, err = parseClosedCaptionsAttr(lineNum, attrs)
	if err != nil {
		return "", "", "", "", err
	}
	return audioGroup, videoGroup, subtitlesGroup, closedCaptions, nil
}

func parseClosedCaptionsAttr(lineNum int, attrs map[string]attrValue) (string, error) {
	ccAttr, ok := attrs["CLOSED-CAPTIONS"]
	if !ok {
		return "", nil
	}
	if ccAttr.quoted {
		return ccAttr.value, nil
	}
	if ccAttr.value == "NONE" {
		return "NONE", nil
	}
	return "", fmt.Errorf("%w: line %d invalid CLOSED-CAPTIONS %q", ErrInvalidPlaylist, lineNum, ccAttr.value)
}
