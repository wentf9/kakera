package tui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

//kakera:failclosed
type taxonomyFilterMode uint8

const (
	taxonomyFilterInvalid taxonomyFilterMode = iota
	taxonomyFilterAll
	taxonomyFilterUnassigned
	taxonomyFilterNamed
)

func (m taxonomyFilterMode) IsValid() bool {
	switch m {
	case taxonomyFilterAll, taxonomyFilterUnassigned, taxonomyFilterNamed:
		return true
	case taxonomyFilterInvalid:
		return false
	default:
		return false
	}
}

type taxonomyFilterSlot struct {
	mode taxonomyFilterMode
	name string
}

func namedTaxonomyFilter(name string) taxonomyFilterSlot {
	if name == "" {
		return taxonomyFilterSlot{mode: taxonomyFilterAll}
	}
	return taxonomyFilterSlot{mode: taxonomyFilterNamed, name: name}
}

func (s taxonomyFilterSlot) effectiveMode() taxonomyFilterMode {
	switch s.mode {
	case taxonomyFilterUnassigned:
		return taxonomyFilterUnassigned
	case taxonomyFilterNamed:
		if s.name != "" {
			return taxonomyFilterNamed
		}
		return taxonomyFilterAll
	case taxonomyFilterAll, taxonomyFilterInvalid:
		return taxonomyFilterAll
	default:
		return taxonomyFilterAll
	}
}

func (s taxonomyFilterSlot) IsActive() bool {
	return s.effectiveMode() != taxonomyFilterAll
}

func (s taxonomyFilterSlot) IsUnassigned() bool {
	return s.effectiveMode() == taxonomyFilterUnassigned
}

func (s taxonomyFilterSlot) Name() string {
	if s.effectiveMode() == taxonomyFilterNamed {
		return s.name
	}
	return ""
}

func (s *taxonomyFilterSlot) Reset() {
	*s = taxonomyFilterSlot{mode: taxonomyFilterAll}
}

func (s *taxonomyFilterSlot) Advance(names []string) {
	switch s.effectiveMode() {
	case taxonomyFilterAll, taxonomyFilterInvalid:
		*s = taxonomyFilterSlot{mode: taxonomyFilterUnassigned}
	case taxonomyFilterUnassigned:
		if len(names) > 0 {
			*s = taxonomyFilterSlot{mode: taxonomyFilterNamed, name: names[0]}
		} else {
			s.Reset()
		}
	case taxonomyFilterNamed:
		if next := nextCycleName(names, s.name); next != "" {
			*s = taxonomyFilterSlot{mode: taxonomyFilterNamed, name: next}
		} else {
			s.Reset()
		}
	}
}

type taxonomyFilter struct {
	category      string
	uncategorized bool
	tag           string
	untagged      bool
}

func (m Model) currentTaxonomyFilter() taxonomyFilter {
	return taxonomyFilter{
		category:      m.categoryFilter.Name(),
		uncategorized: m.categoryFilter.IsUnassigned(),
		tag:           m.tagFilter.Name(),
		untagged:      m.tagFilter.IsUnassigned(),
	}
}

func (m Model) hasTaxonomyFilter() bool {
	return m.categoryFilter.IsActive() || m.tagFilter.IsActive()
}

func (m Model) cycleCategoryFilter() (tea.Model, tea.Cmd) {
	m.categoryFilter.Advance(collectCategoryNames(m.categories))
	switch m.categoryFilter.effectiveMode() {
	case taxonomyFilterUnassigned:
		m.statusMsg = "Category filter: Uncategorized"
	case taxonomyFilterNamed:
		m.statusMsg = fmt.Sprintf("Category filter: %s", sanitizeDisplayText(m.categoryFilter.Name(), m.token))
	case taxonomyFilterAll, taxonomyFilterInvalid:
		m.statusMsg = "Category filter: All"
	}
	m.resetListAfterFilterChange()
	return m, m.refreshSnapshotCmd()
}

func (m Model) cycleTagFilter() (tea.Model, tea.Cmd) {
	m.tagFilter.Advance(collectTagNames(m.tags))
	switch m.tagFilter.effectiveMode() {
	case taxonomyFilterUnassigned:
		m.statusMsg = "Tag filter: Untagged"
	case taxonomyFilterNamed:
		m.statusMsg = fmt.Sprintf("Tag filter: #%s", sanitizeDisplayText(m.tagFilter.Name(), m.token))
	case taxonomyFilterAll, taxonomyFilterInvalid:
		m.statusMsg = "Tag filter: All"
	}
	m.resetListAfterFilterChange()
	return m, m.refreshSnapshotCmd()
}

func (m *Model) resetListAfterFilterChange() {
	m.clearMarks()
	m.listFilterEpoch++
	m.selectedIdx = 0
	m.scrollTop = 0
	m.selectedGID = ""
	m.errMsg = ""
}

func collectCategoryNames(cats []cli.CategoryDTO) []string {
	return uniqueTrimmedNames(len(cats), func(i int) string { return cats[i].Name })
}

func collectTagNames(tags []cli.TagDTO) []string {
	return uniqueTrimmedNames(len(tags), func(i int) string { return tags[i].Name })
}

func uniqueTrimmedNames(n int, at func(int) string) []string {
	if n <= 0 {
		return nil
	}
	seen := make(map[string]struct{}, n)
	out := make([]string, 0, n)
	for i := range n {
		name := strings.TrimSpace(at(i))
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func nextCycleName(names []string, current string) string {
	for i, name := range names {
		if name == current {
			if i+1 < len(names) {
				return names[i+1]
			}
			return ""
		}
	}
	return ""
}

func (m Model) renderHeaderFilterBadges() []string {
	var badges []string
	if m.filterQuery != "" {
		badges = append(badges, m.styler.Badge("filter: "+sanitizeDisplayText(m.filterQuery, m.token), termstyle.ToneWarn))
	}
	switch m.categoryFilter.effectiveMode() {
	case taxonomyFilterNamed:
		cat := truncateText(sanitizeDisplayText(m.categoryFilter.Name(), m.token), 20)
		badges = append(badges, m.styler.Badge("cat: "+cat, termstyle.ToneAccent))
	case taxonomyFilterUnassigned:
		badges = append(badges, m.styler.Badge("cat: Uncategorized", termstyle.ToneAccent))
	case taxonomyFilterAll, taxonomyFilterInvalid:
	}
	switch m.tagFilter.effectiveMode() {
	case taxonomyFilterNamed:
		tg := truncateText(sanitizeDisplayText(m.tagFilter.Name(), m.token), 20)
		badges = append(badges, m.styler.Badge("tag: #"+tg, termstyle.ToneSpecial))
	case taxonomyFilterUnassigned:
		badges = append(badges, m.styler.Badge("tag: Untagged", termstyle.ToneSpecial))
	case taxonomyFilterAll, taxonomyFilterInvalid:
	}
	return badges
}

func (m Model) emptyListMessage() string {
	base := m.effectiveTab().emptyListMessage(sanitizeDisplayText(m.filterQuery, m.token))
	if !m.hasTaxonomyFilter() {
		return base
	}
	var parts []string
	switch m.categoryFilter.effectiveMode() {
	case taxonomyFilterNamed:
		parts = append(parts, "cat: "+sanitizeDisplayText(m.categoryFilter.Name(), m.token))
	case taxonomyFilterUnassigned:
		parts = append(parts, "cat: Uncategorized")
	case taxonomyFilterAll, taxonomyFilterInvalid:
	}
	switch m.tagFilter.effectiveMode() {
	case taxonomyFilterNamed:
		parts = append(parts, "tag: #"+sanitizeDisplayText(m.tagFilter.Name(), m.token))
	case taxonomyFilterUnassigned:
		parts = append(parts, "tag: Untagged")
	case taxonomyFilterAll, taxonomyFilterInvalid:
	}
	return fmt.Sprintf("%s (%s)", base, strings.Join(parts, ", "))
}

func sanitizeTaskTags(tags []string, token string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		if clean := strings.TrimSpace(sanitizeDisplayText(raw, token)); clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func formatTaskNameWithTaxonomy(t cli.TaskDTO, maxWidth int, styler termstyle.Styler, token string) string {
	baseName := taskRowDisplayName(t, token)
	if maxWidth <= 0 {
		return ""
	}
	cat := strings.TrimSpace(sanitizeDisplayText(t.Category, token))
	tags := sanitizeTaskTags(t.Tags, token)
	if cat == "" && len(tags) == 0 {
		return truncateText(baseName, maxWidth)
	}
	nameRunes := utf8.RuneCountInString(baseName)
	var minName int
	switch {
	case maxWidth >= 28:
		minName = min(nameRunes, max(maxWidth/2, 14))
	case maxWidth >= 16:
		minName = min(nameRunes, max(maxWidth/2, 9))
	default:
		minName = min(nameRunes, max(maxWidth-6, 5))
	}
	maxSuffix := maxWidth - minName
	if maxSuffix < 5 {
		return truncateText(baseName, maxWidth)
	}
	styledSuffix, suffixVis := buildRowTaxonomySuffix(cat, tags, maxSuffix-1, styler)
	if suffixVis == 0 {
		return truncateText(baseName, maxWidth)
	}
	return truncateText(baseName, maxWidth-1-suffixVis) + " " + styledSuffix
}

func buildRowTaxonomySuffix(cat string, tags []string, budget int, styler termstyle.Styler) (string, int) {
	if budget < 4 {
		return "", 0
	}
	var parts []string
	used := 0
	if cat != "" {
		catMax := budget - 2
		if len(tags) > 0 && budget >= 14 {
			catMax = min(catMax, max(budget/2-2, 6))
		}
		if catMax >= 2 {
			label := truncateText(cat, catMax)
			parts = append(parts, styler.Badge(label, termstyle.ToneAccent))
			used = utf8.RuneCountInString(label) + 2
		}
	}
	parts, used = appendFormattedTagPills(parts, used, tags, budget, 4, styler)
	return strings.Join(parts, " "), used
}

func appendFormattedTagPills(
	parts []string,
	used int,
	tags []string,
	budget int,
	minTruncRem int,
	styler termstyle.Styler,
) ([]string, int) {
	shown := 0
	for _, tg := range tags {
		sep := 0
		if used > 0 {
			sep = 1
		}
		rem := budget - used - sep
		if rem < 2 {
			break
		}
		vis := utf8.RuneCountInString(tg) + 1
		if vis > rem {
			if shown == 0 && rem >= minTruncRem {
				trunc := truncateText(tg, rem-1)
				parts = append(parts, styler.Paint(termstyle.ToneSpecial, "#"+trunc))
				used += sep + utf8.RuneCountInString(trunc) + 1
				shown++
			}
			break
		}
		parts = append(parts, styler.Paint(termstyle.ToneSpecial, "#"+tg))
		used += sep + vis
		shown++
	}
	if hidden := len(tags) - shown; hidden > 0 {
		more := fmt.Sprintf("+%d", hidden)
		sep := 0
		if used > 0 {
			sep = 1
		}
		if used+sep+len(more) <= budget {
			parts = append(parts, styler.Muted(more))
			used += sep + len(more)
		}
	}
	return parts, used
}

func formatDetailCategoryValue(raw string, valWidth int, styler termstyle.Styler, token string) string {
	clean := strings.TrimSpace(sanitizeDisplayText(raw, token))
	if clean == "" {
		return styler.Muted("-")
	}
	if valWidth < 4 {
		return truncateText(clean, valWidth)
	}
	return styler.Badge(truncateText(clean, valWidth-2), termstyle.ToneAccent)
}

func formatDetailTagsValue(tags []string, valWidth int, styler termstyle.Styler, token string) string {
	clean := sanitizeTaskTags(tags, token)
	if len(clean) == 0 {
		return styler.Muted("-")
	}
	if valWidth < 2 {
		return ""
	}
	parts, _ := appendFormattedTagPills(nil, 0, clean, valWidth, 2, styler)
	return strings.Join(parts, " ")
}
