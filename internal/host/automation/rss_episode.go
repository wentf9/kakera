package automation

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxEpisodeRangeExpand = 50
	maxEpisodeFilterTerms = 64
	maxEpisodeNumber      = 9999
	maxSeasonNumber       = 99
	seasonEpisodeBase     = 100000
)

// ParsedEpisode holds normalized episode identifiers extracted from an RSS item title.
type ParsedEpisode struct {
	Keys       []string
	Season     int
	Episodes   []int
	Date       string
	IsSeason   bool
	IsDate     bool
	IsAbsolute bool
}

func (p ParsedEpisode) HasEpisode() bool {
	return len(p.Keys) > 0
}

func (p ParsedEpisode) PrimaryKey() string {
	if len(p.Keys) == 0 {
		return ""
	}
	return p.Keys[0]
}

// ParseEpisode extracts normalized season/episode, date, or absolute episode identifiers from title.
func ParseEpisode(title string) ParsedEpisode {
	if strings.TrimSpace(title) == "" {
		return ParsedEpisode{Season: -1}
	}
	if ep, ok := parseSeasonEpisode(title); ok {
		return ep
	}
	if ep, ok := parseDateEpisode(title); ok {
		return ep
	}
	if ep, ok := parseAbsoluteEpisode(title); ok {
		return ep
	}
	return ParsedEpisode{Season: -1}
}

func parseSeasonEpisode(title string) (ParsedEpisode, bool) {
	if ep, ok := scanSeasonEpDash(title); ok {
		return ep, true
	}
	cleaned := stripEpisodeFalsePositives(title)
	return scanSeasonXEp(cleaned)
}

func scanSeasonEpDash(s string) (ParsedEpisode, bool) {
	for i := 0; i < len(s); i++ {
		if (s[i] != 'S' && s[i] != 's') || !isEpBoundaryBefore(s, i) {
			continue
		}
		season, pos, nDigits := readASCIIDigits(s, i+1, 2)
		if nDigits == 0 {
			continue
		}
		pos = skipSpaces(s, pos)
		if pos >= len(s) || (s[pos] != 'E' && s[pos] != 'e') {
			continue
		}
		startEp, pos, eDigits := readASCIIDigits(s, pos+1, 4)
		if eDigits == 0 {
			continue
		}
		endEp := startEp
		if parsedEnd, hasRange := tryReadSeasonRangeEnd(s, pos, season, startEp); hasRange {
			endEp = parsedEnd
		} else {
			pos = skipOptionalVersionSuffix(s, pos)
			if !isEpBoundaryAfter(s, pos) {
				continue
			}
		}
		return makeSeasonEpisode(season, startEp, endEp), true
	}
	return ParsedEpisode{}, false
}

func tryReadSeasonRangeEnd(s string, pos, startSeason, startEp int) (endEp int, ok bool) {
	p := skipSpaces(s, pos)
	if p >= len(s) {
		return 0, false
	}
	endSeason := startSeason
	switch s[p] {
	case '-', '~':
		p = skipSpaces(s, p+1)
		if p < len(s) && (s[p] == 'S' || s[p] == 's') {
			sv, np, nd := readASCIIDigits(s, p+1, 2)
			if nd == 0 {
				return 0, false
			}
			endSeason = sv
			p = skipSpaces(s, np)
		}
		if p < len(s) && (s[p] == 'E' || s[p] == 'e') {
			p++
		}
	case 'E', 'e':
		p++
	default:
		return 0, false
	}
	ev, np, ed := readASCIIDigits(s, p, 4)
	if ed == 0 || endSeason != startSeason {
		return 0, false
	}
	np = skipOptionalVersionSuffix(s, np)
	if !isEpBoundaryAfter(s, np) {
		return 0, false
	}
	if ev < startEp || ev-startEp > maxEpisodeRangeExpand {
		return 0, false
	}
	return ev, true
}

func scanSeasonXEp(s string) (ParsedEpisode, bool) {
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) || !isEpBoundaryBefore(s, i) {
			continue
		}
		season, pos, sDigits := readASCIIDigits(s, i, 2)
		if sDigits == 0 || pos >= len(s) || (s[pos] != 'x' && s[pos] != 'X') {
			continue
		}
		startEp, pos, eDigits := readASCIIDigits(s, pos+1, 4)
		if eDigits == 0 {
			continue
		}
		endEp := startEp
		if parsedEnd, hasRange := tryReadNumRangeEnd(s, pos, startEp, false); hasRange {
			endEp = parsedEnd
		} else {
			pos = skipOptionalVersionSuffix(s, pos)
			if !isEpBoundaryAfter(s, pos) {
				continue
			}
		}
		return makeSeasonEpisode(season, startEp, endEp), true
	}
	return ParsedEpisode{}, false
}

func makeSeasonEpisode(season, startEp, endEp int) ParsedEpisode {
	count := endEp - startEp + 1
	keys := make([]string, 0, count)
	eps := make([]int, 0, count)
	for ep := startEp; ep <= endEp; ep++ {
		keys = append(keys, fmt.Sprintf("S%02dE%02d", season, ep))
		eps = append(eps, ep)
	}
	return ParsedEpisode{
		Keys:     keys,
		Season:   season,
		Episodes: eps,
		IsSeason: true,
	}
}

func parseDateEpisode(s string) (ParsedEpisode, bool) {
	for i := 0; i+10 <= len(s); i++ {
		if !isEpBoundaryBefore(s, i) {
			continue
		}
		dateKey, ok := parseDateAt(s[i : i+10])
		if !ok || !isEpBoundaryAfter(s, i+10) {
			continue
		}
		return ParsedEpisode{
			Keys:   []string{dateKey},
			Season: -1,
			Date:   dateKey,
			IsDate: true,
		}, true
	}
	return ParsedEpisode{}, false
}

func parseDateAt(chunk string) (string, bool) {
	if len(chunk) != 10 {
		return "", false
	}
	sep1, sep2 := chunk[4], chunk[7]
	if (sep1 != '-' && sep1 != '.') || (sep2 != '-' && sep2 != '.') {
		return "", false
	}
	y, okY := parseExactDigits(chunk[0:4])
	m, okM := parseExactDigits(chunk[5:7])
	d, okD := parseExactDigits(chunk[8:10])
	if !okY || !okM || !okD || y < 1900 || y > 2099 || m < 1 || m > 12 || d < 1 || d > 31 {
		return "", false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != m || t.Day() != d {
		return "", false
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, m, d), true
}

func parseAbsoluteEpisode(title string) (ParsedEpisode, bool) {
	cleaned := stripEpisodeFalsePositives(title)
	if ep, ok := scanAbsCJK(cleaned); ok {
		return ep, true
	}
	if ep, ok := scanAbsEP(cleaned); ok {
		return ep, true
	}
	if ep, ok := scanAbsStandaloneE(cleaned); ok {
		return ep, true
	}
	if ep, ok := scanAbsDash(cleaned); ok {
		return ep, true
	}
	return scanAbsBracket(cleaned)
}

func scanAbsCJK(s string) (ParsedEpisode, bool) {
	const prefix = "第"
	for i := 0; i < len(s); {
		rel := strings.Index(s[i:], prefix)
		if rel < 0 {
			return ParsedEpisode{}, false
		}
		pos := skipSpaces(s, i+rel+len(prefix))
		startEp, np, nd := readASCIIDigits(s, pos, 4)
		if nd == 0 {
			i += rel + len(prefix)
			continue
		}
		endEp := startEp
		afterNum := np
		p := skipSpaces(s, np)
		if p < len(s) && (s[p] == '-' || s[p] == '~') {
			p = skipSpaces(s, p+1)
			if ev, np2, ed := readASCIIDigits(s, p, 4); ed > 0 && ev >= startEp && ev-startEp <= maxEpisodeRangeExpand {
				endEp = ev
				afterNum = np2
			}
		}
		afterNum = skipSpaces(s, afterNum)
		r, _ := utf8.DecodeRuneInString(s[afterNum:])
		if r == '话' || r == '話' || r == '集' || r == '回' {
			return makeAbsoluteEpisode(startEp, endEp), true
		}
		i += rel + len(prefix)
	}
	return ParsedEpisode{}, false
}

func scanAbsEP(s string) (ParsedEpisode, bool) {
	for i := 0; i+2 < len(s); i++ {
		if !isEpBoundaryBefore(s, i) {
			continue
		}
		if (s[i] != 'E' && s[i] != 'e') || (s[i+1] != 'P' && s[i+1] != 'p') {
			continue
		}
		pos := skipSpaces(s, i+2)
		startEp, np, nd := readASCIIDigits(s, pos, 4)
		if nd == 0 {
			continue
		}
		endEp := startEp
		if parsedEnd, hasRange := tryReadNumRangeEnd(s, np, startEp, true); hasRange {
			endEp = parsedEnd
		} else {
			np = skipOptionalVersionSuffix(s, np)
			if !isEpBoundaryAfter(s, np) {
				continue
			}
		}
		return makeAbsoluteEpisode(startEp, endEp), true
	}
	return ParsedEpisode{}, false
}

func scanAbsStandaloneE(s string) (ParsedEpisode, bool) {
	for i := 0; i+2 < len(s); i++ {
		if (s[i] != 'E' && s[i] != 'e') || !isEpBoundaryBefore(s, i) {
			continue
		}
		startEp, np, nd := readASCIIDigits(s, i+1, 4)
		if nd < 2 {
			continue
		}
		endEp := startEp
		if parsedEnd, hasRange := tryReadNumRangeEnd(s, np, startEp, true); hasRange {
			endEp = parsedEnd
		} else {
			np = skipOptionalVersionSuffix(s, np)
			if !isEpBoundaryAfter(s, np) {
				continue
			}
		}
		return makeAbsoluteEpisode(startEp, endEp), true
	}
	return ParsedEpisode{}, false
}

func scanAbsDash(s string) (ParsedEpisode, bool) {
	for i := 0; i < len(s); i++ {
		dashLen := 0
		if s[i] == '-' {
			dashLen = 1
		} else if strings.HasPrefix(s[i:], "\u2013") {
			dashLen = len("\u2013")
		}
		if dashLen == 0 {
			continue
		}
		if i > 0 && s[i-1] != ' ' && s[i-1] != '\t' {
			continue
		}
		pos := i + dashLen
		if pos >= len(s) || (s[pos] != ' ' && s[pos] != '\t') {
			continue
		}
		pos = skipSpaces(s, pos)
		startEp, np, nd := readASCIIDigits(s, pos, 4)
		if nd == 0 {
			continue
		}
		endEp := startEp
		if parsedEnd, hasRange := tryReadNumRangeEnd(s, np, startEp, false); hasRange {
			endEp = parsedEnd
		} else {
			np = skipOptionalVersionSuffix(s, np)
			if !isAbsDashAfter(s, np) {
				continue
			}
		}
		return makeAbsoluteEpisode(startEp, endEp), true
	}
	return ParsedEpisode{}, false
}

func isAbsDashAfter(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	switch s[pos] {
	case ' ', '\t', '[', '(', '.', '_', ']':
		return true
	default:
		return false
	}
}

func scanAbsBracket(s string) (ParsedEpisode, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] != '[' {
			continue
		}
		startEp, np, nd := readASCIIDigits(s, i+1, 4)
		if nd == 0 {
			continue
		}
		endEp := startEp
		p := skipSpaces(s, np)
		if p < len(s) && (s[p] == '-' || s[p] == '~') {
			p = skipSpaces(s, p+1)
			if ev, np2, ed := readASCIIDigits(s, p, 4); ed > 0 && ev >= startEp && ev-startEp <= maxEpisodeRangeExpand {
				endEp = ev
				np = np2
			}
		}
		np = skipOptionalVersionSuffix(s, np)
		if np < len(s) && s[np] == ']' {
			return makeAbsoluteEpisode(startEp, endEp), true
		}
	}
	return ParsedEpisode{}, false
}

func tryReadNumRangeEnd(s string, pos, startEp int, allowEPrefix bool) (endEp int, ok bool) {
	p := skipSpaces(s, pos)
	if p >= len(s) || (s[p] != '-' && s[p] != '~') {
		return 0, false
	}
	p = skipSpaces(s, p+1)
	if allowEPrefix && p < len(s) && (s[p] == 'E' || s[p] == 'e') {
		p++
		if p < len(s) && (s[p] == 'P' || s[p] == 'p') {
			p++
		}
		p = skipSpaces(s, p)
	}
	ev, np, ed := readASCIIDigits(s, p, 4)
	if ed == 0 || ev < startEp || ev-startEp > maxEpisodeRangeExpand {
		return 0, false
	}
	np = skipOptionalVersionSuffix(s, np)
	if !isEpBoundaryAfter(s, np) {
		return 0, false
	}
	return ev, true
}

func makeAbsoluteEpisode(startEp, endEp int) ParsedEpisode {
	count := endEp - startEp + 1
	keys := make([]string, 0, count)
	eps := make([]int, 0, count)
	for ep := startEp; ep <= endEp; ep++ {
		keys = append(keys, fmt.Sprintf("E%03d", ep))
		eps = append(eps, ep)
	}
	return ParsedEpisode{
		Keys:       keys,
		Season:     -1,
		Episodes:   eps,
		IsAbsolute: true,
	}
}

func stripEpisodeFalsePositives(title string) string {
	var b strings.Builder
	b.Grow(len(title))
	for i := 0; i < len(title); {
		if title[i] == '[' && i+10 <= len(title) && title[i+9] == ']' && isHexRun(title[i+1:i+9]) {
			b.WriteByte(' ')
			i += 10
			continue
		}
		if skipLen := matchTechDotToken(title, i); skipLen > 0 {
			b.WriteByte(' ')
			i += skipLen
			continue
		}
		if isASCIIAlphaNum(title[i]) {
			end := i
			for end < len(title) && isASCIIAlphaNum(title[end]) {
				end++
			}
			tok := title[i:end]
			if isFalsePositiveToken(tok) {
				b.WriteByte(' ')
			} else {
				b.WriteString(tok)
			}
			i = end
			continue
		}
		b.WriteByte(title[i])
		i++
	}
	return b.String()
}

func matchTechDotToken(s string, i int) int {
	if !isEpBoundaryBefore(s, i) {
		return 0
	}
	rem := s[i:]
	for _, pat := range [...]string{"h.264", "h.265", "10-bit", "8-bit", "12-bit", "aac2.0", "ddp5.1", "dd5.1", "5.1", "7.1", "2.0"} {
		if len(rem) >= len(pat) && strings.EqualFold(rem[:len(pat)], pat) && isEpBoundaryAfter(s, i+len(pat)) {
			return len(pat)
		}
	}
	return 0
}

func isFalsePositiveToken(tok string) bool {
	lower := strings.ToLower(tok)
	switch lower {
	case "2160p", "2160i", "1440p", "1080p", "1080i", "720p", "720i", "576p", "540p", "480p", "360p",
		"4k", "8k", "2k", "uhd", "fhd", "hd",
		"x264", "x265", "h264", "h265", "hevc", "avc", "av1", "vp9", "xvid", "divx", "mpeg2", "mpeg4",
		"10bit", "8bit", "12bit", "hi10p", "hi444pp",
		"aac", "aac2", "ac3", "eac3", "dts", "flac", "opus", "mp3", "60fps", "30fps", "24fps":
		return true
	}
	if y, ok := parseExactDigits(lower); ok && len(lower) == 4 && y >= 1900 && y <= 2099 {
		return true
	}
	return isDimensionToken(lower)
}

func isDimensionToken(lower string) bool {
	left, right, ok := strings.Cut(lower, "x")
	if !ok || len(left) < 3 || len(left) > 4 || len(right) < 3 || len(right) > 4 {
		return false
	}
	_, okL := parseExactDigits(left)
	_, okR := parseExactDigits(right)
	return okL && okR
}

func isHexRun(s string) bool {
	for i := range len(s) {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return len(s) > 0
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isEpBoundaryBefore(s string, idx int) bool {
	return idx == 0 || !isASCIIAlphaNum(s[idx-1])
}

func isEpBoundaryAfter(s string, idx int) bool {
	return idx >= len(s) || !isASCIIAlphaNum(s[idx])
}

func skipSpaces(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	return pos
}

func skipOptionalVersionSuffix(s string, pos int) int {
	if pos+1 < len(s) && (s[pos] == 'v' || s[pos] == 'V') && isASCIIDigit(s[pos+1]) {
		p := pos + 1
		for p < len(s) && isASCIIDigit(s[p]) {
			p++
		}
		return p
	}
	return pos
}

func readASCIIDigits(s string, pos, maxLen int) (val, nextPos, count int) {
	p := pos
	for p < len(s) && isASCIIDigit(s[p]) {
		if count < maxLen {
			val = val*10 + int(s[p]-'0')
		}
		count++
		p++
	}
	if count > maxLen {
		return 0, pos, 0
	}
	return val, p, count
}

func parseExactDigits(s string) (int, bool) {
	if len(s) == 0 || len(s) > 4 {
		return 0, false
	}
	v := 0
	for i := range len(s) {
		if !isASCIIDigit(s[i]) {
			return 0, false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v, true
}
