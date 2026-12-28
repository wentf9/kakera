package tui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	tuiProgressBarWidth = 10
	minNameColWidth     = 14
)

type tuiPalette struct {
	headerBox   lipgloss.Style
	tabActive   lipgloss.Style
	tabInactive lipgloss.Style
	selBadge    lipgloss.Style
	tableHeader lipgloss.Style
	selectedRow lipgloss.Style
	normalRow   lipgloss.Style
	modalBox    lipgloss.Style
	searchBar   lipgloss.Style
	statusOK    lipgloss.Style
	statusErr   lipgloss.Style
	footerHelp  lipgloss.Style
}

func buildPalette(colorEnabled bool, width int) tuiPalette {
	boxWidth := max(width-2, 40)
	lineWidth := max(width, 40)
	if !colorEnabled {
		return tuiPalette{
			headerBox:   lipgloss.NewStyle().Border(lipgloss.NormalBorder()).Padding(0, 1).Width(boxWidth),
			tabActive:   lipgloss.NewStyle(),
			tabInactive: lipgloss.NewStyle(),
			selBadge:    lipgloss.NewStyle(),
			tableHeader: lipgloss.NewStyle(),
			selectedRow: lipgloss.NewStyle(),
			normalRow:   lipgloss.NewStyle(),
			modalBox:    lipgloss.NewStyle().Border(lipgloss.NormalBorder()).Padding(0, 1).Width(min(boxWidth, 76)),
			searchBar:   lipgloss.NewStyle().Width(lineWidth),
			statusOK:    lipgloss.NewStyle().Width(lineWidth),
			statusErr:   lipgloss.NewStyle().Width(lineWidth),
			footerHelp:  lipgloss.NewStyle().Width(lineWidth),
		}
	}
	return tuiPalette{
		headerBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#06b6d4")).
			Padding(0, 1).
			Width(boxWidth),
		tabActive:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#06b6d4")),
		tabInactive: lipgloss.NewStyle().Foreground(lipgloss.Color("#94a3b8")),
		selBadge:    lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#f59e0b")),
		tableHeader: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#94a3b8")),
		selectedRow: lipgloss.NewStyle().Bold(true).Background(lipgloss.Color("#1e293b")).Foreground(lipgloss.Color("#f8fafc")),
		normalRow:   lipgloss.NewStyle(),
		modalBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#f59e0b")).
			Padding(0, 1).
			Width(min(boxWidth, 76)),
		searchBar:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#38bdf8")).Width(lineWidth),
		statusOK:   lipgloss.NewStyle().Foreground(lipgloss.Color("#22c55e")).Width(lineWidth),
		statusErr:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#ef4444")).Width(lineWidth),
		footerHelp: lipgloss.NewStyle().Faint(true).Width(lineWidth),
	}
}

func (m Model) View() tea.View {
	width := m.width
	if width <= 0 {
		width = defaultViewWidth
	}
	pal := buildPalette(m.colorEnabled, width)

	var content string
	if m.effectiveView() == viewKindDetail {
		content = m.renderDetailView(pal, width)
	} else {
		sections := []string{
			m.renderHeader(pal),
			m.renderTabBar(pal),
			m.renderTable(pal, width),
		}
		if modal := m.renderModal(pal); modal != "" {
			sections = append(sections, modal)
		}
		sections = append(sections, m.renderFooter(pal))
		content = lipgloss.JoinVertical(lipgloss.Left, sections...)
	}
	if !m.colorEnabled {
		content = termstyle.StripANSI(content)
	}
	view := tea.NewView(content)
	view.AltScreen = true
	return view
}

func (m Model) renderHeader(pal tuiPalette) string {
	width := m.width
	if width <= 0 {
		width = defaultViewWidth
	}
	innerWidth := max(max(width-2, 40)-4, 36)
	line1 := formatHeaderTopLine(m.stats, m.styler, innerWidth)
	counts := fmt.Sprintf(
		"Active: %d  Waiting: %d  Stopped: %d",
		m.stats.NumActive,
		m.stats.NumWaiting,
		m.stats.NumStopped,
	)
	line2 := counts
	if badges := m.renderHeaderFilterBadges(); len(badges) > 0 {
		line2 = fmt.Sprintf("%s   %s", line2, strings.Join(badges, " "))
	}
	return pal.headerBox.Render(line1 + "\n" + line2)
}

func formatHeaderTopLine(stats cli.StatsDTO, styler termstyle.Styler, innerWidth int) string {
	title := styler.Bold("Kakera TUI")
	dlFull := formatHeaderSpeed(stats.DownloadSpeed, stats.EffectiveDownloadLimit, false)
	ulFull := formatHeaderSpeed(stats.UploadSpeed, stats.EffectiveUploadLimit, false)
	full := fmt.Sprintf(
		"%s   DL %s  UL %s  Conns %d",
		title,
		styler.Accent(dlFull),
		styler.Info(ulFull),
		stats.ActiveConnections,
	)
	if visibleRuneCount(full) <= innerWidth {
		return full
	}
	dlCompact := formatHeaderSpeed(stats.DownloadSpeed, stats.EffectiveDownloadLimit, true)
	ulCompact := formatHeaderSpeed(stats.UploadSpeed, stats.EffectiveUploadLimit, true)
	compact := fmt.Sprintf(
		"%s  DL %s  UL %s  Conns %d",
		title,
		styler.Accent(dlCompact),
		styler.Info(ulCompact),
		stats.ActiveConnections,
	)
	if visibleRuneCount(compact) <= innerWidth {
		return compact
	}
	plain := fmt.Sprintf("Kakera TUI  DL %s  UL %s  Conns %d", dlCompact, ulCompact, stats.ActiveConnections)
	return truncateText(plain, innerWidth)
}

func formatHeaderSpeed(speed, limit int64, compact bool) string {
	base := cli.FormatSpeed(speed)
	if limit <= 0 {
		return base
	}
	if compact {
		return base + "/" + cli.FormatSpeed(limit)
	}
	return fmt.Sprintf("%s (lim %s)", base, cli.FormatSpeed(limit))
}

func (m Model) renderTabBar(pal tuiPalette) string {
	active := m.effectiveTab()
	tabs := allStatusTabs()
	parts := make([]string, 0, len(tabs))
	for i, tab := range tabs {
		label := fmt.Sprintf("%d:%s (%d)", i+1, tab.Label(), tab.Count(m.stats))
		if tab == active {
			parts = append(parts, pal.tabActive.Render("["+label+"]"))
		} else {
			parts = append(parts, pal.tabInactive.Render(label))
		}
	}
	bar := strings.Join(parts, "  ")
	if n := m.markedCount(); n > 0 {
		bar += "   " + pal.selBadge.Render(fmt.Sprintf("[%d selected]", n))
	}
	return bar
}

type tableColumnLayout struct {
	colID       int
	colProto    int
	colState    int
	colProgress int
	barWidth    int
	colSpeed    int
	colSize     int
	nameWidth   int
}

func computeTableLayout(totalWidth int) tableColumnLayout {
	const (
		colSel            = 5
		fixedGaps         = 6
		compactThreshold  = 92
		compactMinNameCol = 8
	)
	lay := tableColumnLayout{
		colID:       9,
		colProto:    6,
		colState:    12,
		colProgress: 18,
		barWidth:    tuiProgressBarWidth,
		colSpeed:    12,
		colSize:     10,
	}
	minName := minNameColWidth
	if totalWidth < compactThreshold {
		lay = tableColumnLayout{
			colID:       8,
			colProto:    6,
			colState:    12,
			colProgress: 12,
			barWidth:    5,
			colSpeed:    11,
			colSize:     9,
		}
		minName = compactMinNameCol
	}
	fixed := colSel + lay.colID + lay.colProto + lay.colState + lay.colProgress + lay.colSpeed + lay.colSize + fixedGaps
	lay.nameWidth = max(totalWidth-fixed, minName)
	return lay
}

func (m Model) renderTable(pal tuiPalette, totalWidth int) string {
	lay := computeTableLayout(totalWidth)

	headerLine := "SEL  " +
		padVisibleRight("ID", lay.colID) + " " +
		padVisibleRight("PROTO", lay.colProto) + " " +
		padVisibleRight("STATE", lay.colState) + " " +
		padVisibleRight("PROGRESS", lay.colProgress) + " " +
		padVisibleLeft("SPEED", lay.colSpeed) + " " +
		padVisibleLeft("SIZE", lay.colSize) + " " +
		"NAME"

	var rows []string
	rows = append(rows, pal.tableHeader.Render(headerLine))

	if len(m.tasks) == 0 {
		empty := "Loading tasks..."
		if m.loaded {
			empty = m.emptyListMessage()
		}
		rows = append(rows, "  "+m.styler.Muted(empty))
		return strings.Join(rows, "\n")
	}

	visible := m.tableVisibleRows()
	start := min(max(m.scrollTop, 0), len(m.tasks)-1)
	end := min(start+visible, len(m.tasks))

	for i := start; i < end; i++ {
		t := m.tasks[i]
		selected := i == m.selectedIdx
		marker := rowPrefix(selected, m.isMarked(t.ID))
		pct := cli.CalcPercent(t.Progress.CompletedLength, t.Progress.TotalLength)
		idCell := cli.ShortTaskID(t.ID)
		protoCell := truncateText(strings.ToLower(strings.TrimSpace(t.Protocol)), lay.colProto)
		if protoCell == "" {
			protoCell = "-"
		}
		stateCell := m.styler.StateBadge(t.State)
		progCell := fmt.Sprintf("%s %5.1f%%", m.styler.ProgressBar(pct, lay.barWidth), pct)
		speedCell := cli.FormatSpeed(t.Metrics.DownloadSpeed)
		sizeCell := cli.FormatBytes(t.Progress.TotalLength)
		nameCell := formatTaskNameWithTaxonomy(t, lay.nameWidth, m.styler, m.token)

		line := marker +
			padVisibleRight(idCell, lay.colID) + " " +
			padVisibleRight(protoCell, lay.colProto) + " " +
			padVisibleRight(stateCell, lay.colState) + " " +
			padVisibleRight(progCell, lay.colProgress) + " " +
			padVisibleLeft(speedCell, lay.colSpeed) + " " +
			padVisibleLeft(sizeCell, lay.colSize) + " " +
			nameCell

		if selected {
			rows = append(rows, pal.selectedRow.Render(line))
		} else {
			rows = append(rows, pal.normalRow.Render(line))
		}
	}

	if m.totalTasks > len(m.tasks) {
		rows = append(rows, m.styler.Muted(fmt.Sprintf("  Showing %d of %d tasks", len(m.tasks), m.totalTasks)))
	}
	return strings.Join(rows, "\n")
}

func rowPrefix(selected, marked bool) string {
	switch {
	case selected && marked:
		return ">[x] "
	case selected:
		return ">[ ] "
	case marked:
		return " [x] "
	default:
		return " [ ] "
	}
}

func (m Model) renderModal(pal tuiPalette) string {
	switch m.mode {
	case inputModeSearch:
		return pal.searchBar.Render(fmt.Sprintf("Search: /%s_   (Enter confirm, Esc cancel)", sanitizeDisplayText(m.inputBuf, m.token)))
	case inputModeAdd:
		body := fmt.Sprintf("Add Download URI(s)\n> %s_\n%s",
			sanitizeDisplayText(m.inputBuf, m.token),
			m.styler.Muted("Enter submit · Esc cancel · space-separated mirrors supported"),
		)
		return pal.modalBox.Render(body)
	case inputModeHotSwap:
		body := fmt.Sprintf("Hot-Swap URL for %s\n> %s_\n%s",
			cli.ShortTaskID(m.hotSwapID),
			sanitizeDisplayText(m.inputBuf, m.token),
			m.styler.Muted("Enter submit · Esc cancel"),
		)
		return pal.modalBox.Render(body)
	case inputModeConfirmDelete:
		return m.renderConfirmModal(pal)
	case inputModeSetCategory:
		return m.renderTaxonomyModal(pal, true)
	case inputModeEditTags:
		return m.renderTaxonomyModal(pal, false)
	case inputModeNormal, inputModeInvalid:
		return ""
	default:
		return ""
	}
}

func (m Model) renderConfirmModal(pal tuiPalette) string {
	prompt := formatConfirmPrompt(m.confirm)
	if prompt == "" {
		return ""
	}
	lines := []string{prompt}
	if m.confirm.skipped > 0 {
		lines = append(lines, fmt.Sprintf("(%d ineligible marked task(s) will be skipped)", m.confirm.skipped))
	}
	lines = append(lines, m.styler.Muted("y / Enter confirm · n / Esc cancel"))
	return pal.modalBox.Render(strings.Join(lines, "\n"))
}

func formatConfirmPrompt(confirm pendingConfirm) string {
	if confirm.singleDisplayID != "" {
		short := cli.ShortTaskID(confirm.singleDisplayID)
		switch confirm.kind {
		case batchActionDeleteFiles:
			return fmt.Sprintf("Delete %s AND files from disk?", short)
		case batchActionPurge:
			return fmt.Sprintf("Purge %s from history?", short)
		case batchActionDelete:
			return fmt.Sprintf("Delete task %s?", short)
		case batchActionPause, batchActionResume, batchActionRecheck, batchActionInvalid:
			return ""
		default:
			return ""
		}
	}
	count := len(confirm.targets)
	switch confirm.kind {
	case batchActionDelete:
		return fmt.Sprintf("Delete %d marked task(s)?", count)
	case batchActionDeleteFiles:
		return fmt.Sprintf("Delete %d marked task(s) AND files from disk?", count)
	case batchActionPurge:
		return fmt.Sprintf("Purge %d marked task(s) from history?", count)
	case batchActionPause, batchActionResume, batchActionRecheck, batchActionInvalid:
		return ""
	default:
		return ""
	}
}

func (m Model) footerHelpText() string {
	if m.effectiveView() == viewKindDetail {
		return m.detailFooterHelpText()
	}
	if n := m.markedCount(); n > 0 {
		return fmt.Sprintf(
			"[%d selected] Space toggle · A all · C cat · T tags · Esc clear · q quit\np pause · r resume · v recheck · d delete · D delete+files · X purge",
			n,
		)
	}
	return "1-4/Tab · Enter detail · Space/A mark · / search · c/t filter · C/T cat/tag\na/h add/swap · p/r · v recheck · d del · D delete+files · X purge · R/q quit"
}

func (m Model) renderFooter(pal tuiPalette) string {
	var lines []string
	if m.statusMsg != "" {
		lines = append(lines, pal.statusOK.Render(m.statusMsg))
	}
	if m.errMsg != "" {
		lines = append(lines, pal.statusErr.Render("Error: "+m.errMsg))
	}
	lines = append(lines, pal.footerHelp.Render(m.footerHelpText()))
	return strings.Join(lines, "\n")
}

func taskRowDisplayName(task cli.TaskDTO, token string) string {
	if trimmed := strings.TrimSpace(task.Name); trimmed != "" {
		return sanitizeDisplayText(trimmed, token)
	}
	if len(task.URIs) > 0 {
		return sanitizeDisplayText(redact.URL(task.URIs[0]), token)
	}
	return task.ID
}

func truncateText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string([]rune(s)[:maxRunes])
	}
	return string([]rune(s)[:maxRunes-1]) + "…"
}

func padVisibleRight(s string, width int) string {
	vis := utf8.RuneCountInString(termstyle.StripANSI(s))
	if vis >= width {
		return s
	}
	return s + strings.Repeat(" ", width-vis)
}

func padVisibleLeft(s string, width int) string {
	vis := utf8.RuneCountInString(termstyle.StripANSI(s))
	if vis >= width {
		return s
	}
	return strings.Repeat(" ", width-vis) + s
}
