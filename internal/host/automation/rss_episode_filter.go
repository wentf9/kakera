package automation

import (
	"fmt"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

type episodeClauseKind uint8

const (
	episodeClauseSeason episodeClauseKind = iota + 1
	episodeClauseAbsolute
	episodeClauseDate
)

type episodeFilterClause struct {
	kind     episodeClauseKind
	startVal int
	endVal   int
	openEnd  bool
	startStr string
	endStr   string
}

// EpisodeFilter evaluates parsed episodes against semicolon-separated range expressions.
type EpisodeFilter struct {
	raw     string
	clauses []episodeFilterClause
}

// ParseEpisodeFilter validates and compiles an episode_filter expression such as
// "S01E01-S01E24", "S02E01-", or "1-12;15;20-".
func ParseEpisodeFilter(expr string) (EpisodeFilter, error) {
	if strings.IndexByte(expr, 0) >= 0 || hasASCIIControlChar(expr) {
		return EpisodeFilter{}, fmt.Errorf("%w: episode_filter contains control characters", ErrInvalidArgument)
	}
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return EpisodeFilter{}, nil
	}
	parts := strings.Split(trimmed, ";")
	if len(parts) > maxEpisodeFilterTerms {
		return EpisodeFilter{}, fmt.Errorf("%w: episode_filter exceeds maximum %d clauses", ErrInvalidArgument, maxEpisodeFilterTerms)
	}
	clauses := make([]episodeFilterClause, 0, len(parts))
	for _, rawPart := range parts {
		part := strings.TrimSpace(rawPart)
		if part == "" {
			return EpisodeFilter{}, fmt.Errorf("%w: episode_filter contains empty clause", ErrInvalidArgument)
		}
		clause, err := parseEpisodeFilterClause(part)
		if err != nil {
			return EpisodeFilter{}, err
		}
		clauses = append(clauses, clause)
	}
	return EpisodeFilter{raw: trimmed, clauses: clauses}, nil
}

func (f EpisodeFilter) IsActive() bool {
	return len(f.clauses) > 0
}

func (f EpisodeFilter) Match(ep ParsedEpisode) bool {
	if len(f.clauses) == 0 {
		return true
	}
	if !ep.HasEpisode() {
		return false
	}
	for _, c := range f.clauses {
		if c.matches(ep) {
			return true
		}
	}
	return false
}

func (c episodeFilterClause) matches(ep ParsedEpisode) bool {
	switch c.kind {
	case episodeClauseSeason:
		if !ep.IsSeason {
			return false
		}
		for _, num := range ep.Episodes {
			v := ep.Season*seasonEpisodeBase + num
			if v >= c.startVal && (c.openEnd || v <= c.endVal) {
				return true
			}
		}
		return false
	case episodeClauseAbsolute:
		if !ep.IsAbsolute {
			return false
		}
		for _, num := range ep.Episodes {
			if num >= c.startVal && (c.openEnd || num <= c.endVal) {
				return true
			}
		}
		return false
	case episodeClauseDate:
		if !ep.IsDate {
			return false
		}
		return ep.Date >= c.startStr && (c.openEnd || ep.Date <= c.endStr)
	default:
		return false
	}
}

func parseEpisodeFilterClause(part string) (episodeFilterClause, error) {
	if clause, ok, err := tryParseDateClause(part); ok || err != nil {
		return clause, err
	}
	if clause, ok, err := tryParseSeasonClause(part); ok || err != nil {
		return clause, err
	}
	if clause, ok, err := tryParseAbsoluteClause(part); ok || err != nil {
		return clause, err
	}
	return episodeFilterClause{}, fmt.Errorf("%w: invalid episode_filter clause %q", ErrInvalidArgument, redact.Text(part))
}

func tryParseDateClause(part string) (episodeFilterClause, bool, error) {
	if len(part) == 10 {
		if d, ok := parseDateAt(part); ok {
			return episodeFilterClause{kind: episodeClauseDate, startStr: d, endStr: d}, true, nil
		}
	}
	if len(part) >= 11 && part[10] == '-' {
		startDate, ok := parseDateAt(part[:10])
		if !ok {
			return episodeFilterClause{}, false, nil
		}
		right := strings.TrimSpace(part[11:])
		if right == "" {
			return episodeFilterClause{kind: episodeClauseDate, startStr: startDate, openEnd: true}, true, nil
		}
		endDate, okEnd := parseDateAt(right)
		if !okEnd || endDate < startDate {
			return episodeFilterClause{}, false, fmt.Errorf("%w: invalid episode_filter date range %q", ErrInvalidArgument, redact.Text(part))
		}
		return episodeFilterClause{kind: episodeClauseDate, startStr: startDate, endStr: endDate}, true, nil
	}
	return episodeFilterClause{}, false, nil
}

func tryParseSeasonClause(part string) (episodeFilterClause, bool, error) {
	left, right, hasDash := strings.Cut(part, "-")
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	s1, e1, ok := parseFilterSeasonToken(left)
	if !ok {
		return episodeFilterClause{}, false, nil
	}
	startVal := s1*seasonEpisodeBase + e1
	if !hasDash {
		return episodeFilterClause{kind: episodeClauseSeason, startVal: startVal, endVal: startVal}, true, nil
	}
	if right == "" {
		return episodeFilterClause{kind: episodeClauseSeason, startVal: startVal, openEnd: true}, true, nil
	}
	endVal, err := parseSeasonRangeEnd(s1, right, part)
	if err != nil {
		return episodeFilterClause{}, false, err
	}
	if endVal < startVal {
		return episodeFilterClause{}, false, fmt.Errorf("%w: reversed episode_filter range %q", ErrInvalidArgument, redact.Text(part))
	}
	return episodeFilterClause{kind: episodeClauseSeason, startVal: startVal, endVal: endVal}, true, nil
}

func parseSeasonRangeEnd(startSeason int, right, full string) (int, error) {
	if s2, e2, ok := parseFilterSeasonToken(right); ok {
		return s2*seasonEpisodeBase + e2, nil
	}
	if e2, ok := parseFilterAbsToken(right); ok {
		return startSeason*seasonEpisodeBase + e2, nil
	}
	return 0, fmt.Errorf("%w: invalid episode_filter end %q", ErrInvalidArgument, redact.Text(full))
}

func parseFilterSeasonToken(tok string) (season, ep int, ok bool) {
	if len(tok) < 4 || (tok[0] != 'S' && tok[0] != 's') {
		return 0, 0, false
	}
	s, pos, sd := readASCIIDigits(tok, 1, 2)
	if sd == 0 || pos >= len(tok) || (tok[pos] != 'E' && tok[pos] != 'e') {
		return 0, 0, false
	}
	e, np, ed := readASCIIDigits(tok, pos+1, 4)
	if ed == 0 || np != len(tok) || s > maxSeasonNumber || e > maxEpisodeNumber {
		return 0, 0, false
	}
	return s, e, true
}

func parseFilterAbsToken(tok string) (int, bool) {
	p := 0
	if p < len(tok) && (tok[p] == 'E' || tok[p] == 'e') {
		p++
		if p < len(tok) && (tok[p] == 'P' || tok[p] == 'p') {
			p++
		}
	}
	v, ok := parseExactDigits(tok[p:])
	if !ok || v > maxEpisodeNumber {
		return 0, false
	}
	return v, true
}

func tryParseAbsoluteClause(part string) (episodeFilterClause, bool, error) {
	left, right, hasDash := strings.Cut(part, "-")
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	startNum, ok := parseFilterAbsToken(left)
	if !ok {
		return episodeFilterClause{}, false, nil
	}
	if !hasDash {
		return episodeFilterClause{kind: episodeClauseAbsolute, startVal: startNum, endVal: startNum}, true, nil
	}
	if right == "" {
		return episodeFilterClause{kind: episodeClauseAbsolute, startVal: startNum, openEnd: true}, true, nil
	}
	endNum, okEnd := parseFilterAbsToken(right)
	if !okEnd || endNum < startNum {
		return episodeFilterClause{}, false, fmt.Errorf("%w: invalid episode_filter range %q", ErrInvalidArgument, redact.Text(part))
	}
	return episodeFilterClause{kind: episodeClauseAbsolute, startVal: startNum, endVal: endNum}, true, nil
}
