package tui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

func (m Model) renderDetailView(pal tuiPalette, width int) string {
	sections := []string{
		m.renderDetailHeader(pal, width),
		m.renderDetailTabBar(pal),
		m.renderDetailBody(pal, width),
	}
	if modal := m.renderModal(pal); modal != "" {
		sections = append(sections, modal)
	}
	sections = append(sections, m.renderFooter(pal))
	return lipgloss.JoinVertical(lipgloss.Left, sections...)
}

func (m Model) renderDetailHeader(pal tuiPalette, width int) string {
	boxWidth := max(width-2, 40)
	innerWidth := max(boxWidth-4, 36)
	t := m.detail.task
	if t.ID == "" {
		t.ID = m.detail.id
	}

	name := truncateText(taskRowDisplayName(t, m.token), max(innerWidth-7, 8))
	line1 := m.styler.Muted("← Esc") + "  " + m.styler.Bold(name)
	line2 := formatDetailHeaderMeta(t, m.styler, innerWidth)
	return pal.headerBox.Render(line1 + "\n" + line2)
}

func formatDetailHeaderMeta(t cli.TaskDTO, styler termstyle.Styler, innerWidth int) string {
	pct := cli.CalcPercent(t.Progress.CompletedLength, t.Progress.TotalLength)
	proto := strings.ToLower(strings.TrimSpace(t.Protocol))
	if proto == "" {
		proto = "-"
	}
	stateBadge := styler.StateBadge(t.State)
	dl := cli.FormatSpeed(t.Metrics.DownloadSpeed)
	ul := cli.FormatSpeed(t.Metrics.UploadSpeed)

	full := fmt.Sprintf("ID %s  %s  %s  %s %5.1f%%  DL %s  UL %s",
		t.ID, stateBadge, proto, styler.ProgressBar(pct, 8), pct,
		styler.Accent(dl), styler.Info(ul))
	if visibleRuneCount(full) <= innerWidth {
		return full
	}

	compact := fmt.Sprintf("ID %s %s %s %s %5.1f%% DL %s UL %s",
		cli.ShortTaskID(t.ID), stateBadge, proto, styler.ProgressBar(pct, 5), pct,
		styler.Accent(dl), styler.Info(ul))
	if visibleRuneCount(compact) <= innerWidth {
		return compact
	}

	tight := fmt.Sprintf("%s %s %s %s %5.1f%% DL %s",
		cli.ShortTaskID(t.ID), stateBadge, proto, styler.ProgressBar(pct, 4), pct,
		styler.Accent(dl))
	if visibleRuneCount(tight) <= innerWidth {
		return tight
	}

	plain := fmt.Sprintf("%s [%s] %s %.1f%% DL %s",
		cli.ShortTaskID(t.ID), strings.TrimSpace(t.State), proto, pct, dl)
	return truncateText(plain, innerWidth)
}

func (m Model) renderDetailTabBar(pal tuiPalette) string {
	active := m.effectiveDetailTab()
	tabs := allDetailTabs()
	parts := make([]string, 0, len(tabs))
	for i, tab := range tabs {
		label := formatDetailTabLabel(i+1, tab, len(m.detail.task.Files), len(m.detail.peers))
		if tab == active {
			parts = append(parts, pal.tabActive.Render("["+label+"]"))
		} else {
			parts = append(parts, pal.tabInactive.Render(label))
		}
	}
	return strings.Join(parts, "  ")
}

func formatDetailTabLabel(num int, tab detailTab, fileCount, peerCount int) string {
	switch tab {
	case detailTabFiles:
		return fmt.Sprintf("%d:%s (%d)", num, tab.Label(), fileCount)
	case detailTabPeers:
		return fmt.Sprintf("%d:%s (%d)", num, tab.Label(), peerCount)
	case detailTabOverview, detailTabChunks, detailTabInvalid:
		return fmt.Sprintf("%d:%s", num, tab.Label())
	default:
		return fmt.Sprintf("%d:%s", num, tab.Label())
	}
}

func (m Model) renderDetailBody(pal tuiPalette, width int) string {
	switch m.effectiveDetailTab() {
	case detailTabOverview:
		return m.renderDetailOverview(width)
	case detailTabFiles:
		return m.renderDetailFiles(pal, width)
	case detailTabPeers:
		return m.renderDetailPeers(pal, width)
	case detailTabChunks:
		return m.renderDetailChunks(width)
	case detailTabInvalid:
		return m.renderDetailOverview(width)
	default:
		return m.renderDetailOverview(width)
	}
}

func (m Model) renderDetailOverview(width int) string {
	lines := m.buildOverviewLines(width)
	return sliceVisibleLines(lines, m.detail.scrollTop, m.detailBodyRows())
}

func (m Model) buildOverviewLines(width int) []string {
	t := m.detail.task
	if t.ID == "" {
		t.ID = m.detail.id
	}
	valWidth := max(width-14, 16)
	pct := cli.CalcPercent(t.Progress.CompletedLength, t.Progress.TotalLength)
	proto := strings.ToUpper(strings.TrimSpace(t.Protocol))
	if proto == "" {
		proto = "-"
	}

	var lines []string
	lines = append(lines, overviewKV("Name", truncateText(taskRowDisplayName(t, m.token), valWidth), m.styler))
	lines = append(lines, overviewKV("ID", truncateText(t.ID, valWidth), m.styler))

	stateVal := m.styler.StateBadge(t.State)
	if m.detail.notFound {
		stateVal += " " + m.styler.Error("(not found)")
	}
	lines = append(lines, overviewKV("State", stateVal, m.styler))
	lines = append(lines, overviewKV("Protocol", proto, m.styler))
	lines = append(lines, overviewKV("Category", formatDetailCategoryValue(t.Category, valWidth, m.styler, m.token), m.styler))
	lines = append(lines, overviewKV("Tags", formatDetailTagsValue(t.Tags, valWidth, m.styler, m.token), m.styler))

	if hash := strings.TrimSpace(t.InfoHash); hash != "" {
		lines = append(lines, overviewKV("InfoHash", truncateText(sanitizeDisplayText(hash, m.token), valWidth), m.styler))
	}

	progText := fmt.Sprintf("%s / %s (%.1f%%)", cli.FormatBytes(t.Progress.CompletedLength), cli.FormatBytes(t.Progress.TotalLength), pct)
	lines = append(lines, overviewKV("Progress", truncateText(progText, valWidth), m.styler))

	if t.Metrics.VerifiedLength > 0 || strings.EqualFold(strings.TrimSpace(t.State), "verifying") {
		verPct := cli.CalcPercent(t.Metrics.VerifiedLength, t.Progress.TotalLength)
		verText := fmt.Sprintf("%s / %s (%.1f%%)", cli.FormatBytes(t.Metrics.VerifiedLength), cli.FormatBytes(t.Progress.TotalLength), verPct)
		lines = append(lines, overviewKV("Verified", truncateText(verText, valWidth), m.styler))
	}

	speedText := fmt.Sprintf("DL %s  ·  UL %s", cli.FormatSpeed(t.Metrics.DownloadSpeed), cli.FormatSpeed(t.Metrics.UploadSpeed))
	lines = append(lines, overviewKV("Speed", truncateText(speedText, valWidth), m.styler))

	lines = append(lines, overviewKV("Uploaded", truncateText(formatUploadedWithRatio(t), valWidth), m.styler))
	lines = append(lines, overviewKV("Connections", truncateText(formatConnectionsSummary(t), valWidth), m.styler))

	dirVal := strings.TrimSpace(t.Dir)
	if dirVal == "" {
		dirVal = "-"
	} else {
		dirVal = sanitizeDisplayText(dirVal, m.token)
	}
	lines = append(lines, overviewKV("Directory", truncateText(dirVal, valWidth), m.styler))

	if ts := strings.TrimSpace(t.CreatedAt); ts != "" {
		lines = append(lines, overviewKV("Created", truncateText(sanitizeDisplayText(ts, m.token), valWidth), m.styler))
	}
	if ts := strings.TrimSpace(t.UpdatedAt); ts != "" {
		lines = append(lines, overviewKV("Updated", truncateText(sanitizeDisplayText(ts, m.token), valWidth), m.styler))
	}
	if ts := strings.TrimSpace(t.CompletedAt); ts != "" {
		lines = append(lines, overviewKV("Completed", truncateText(sanitizeDisplayText(ts, m.token), valWidth), m.styler))
	}
	if errText := formatTaskErrorSummary(t.ErrorKind, t.ErrorMessage, m.token); errText != "" {
		lines = append(lines, overviewKV("Error", m.styler.Error(truncateText(errText, valWidth)), m.styler))
	}

	if len(t.URIs) > 0 {
		lines = append(lines, "")
		lines = append(lines, "  "+m.styler.Bold(fmt.Sprintf("URIs (%d):", len(t.URIs))))
		uriWidth := max(width-4, 16)
		for _, rawURI := range t.URIs {
			redactedURI := sanitizeDisplayText(redact.URL(rawURI), m.token)
			lines = append(lines, "    "+truncateText(redactedURI, uriWidth))
		}
	}
	return lines
}

func formatTaskErrorSummary(kind, message, token string) string {
	cleanKind := sanitizeDisplayText(strings.TrimSpace(kind), token)
	cleanMsg := sanitizeDisplayText(strings.TrimSpace(message), token)
	switch {
	case cleanKind != "" && cleanMsg != "":
		return fmt.Sprintf("[%s] %s", cleanKind, cleanMsg)
	case cleanKind != "":
		return fmt.Sprintf("[%s]", cleanKind)
	default:
		return cleanMsg
	}
}

func overviewKV(label, value string, styler termstyle.Styler) string {
	key := padVisibleRight(label+":", 12)
	return "  " + styler.Muted(key) + value
}

func formatUploadedWithRatio(t cli.TaskDTO) string {
	uploaded := cli.FormatBytes(t.Progress.UploadedLength)
	if !isBTTask(t) && t.Progress.UploadedLength <= 0 {
		return uploaded
	}
	denom := t.Progress.CompletedLength
	if denom <= 0 {
		denom = t.Progress.TotalLength
	}
	ratio := 0.0
	if denom > 0 && t.Progress.UploadedLength > 0 {
		ratio = float64(t.Progress.UploadedLength) / float64(denom)
	}
	return fmt.Sprintf("%s  (Ratio %.2f)", uploaded, ratio)
}

func formatConnectionsSummary(t cli.TaskDTO) string {
	if isBTTask(t) || t.Metrics.NumSeeders > 0 {
		return fmt.Sprintf("%d  (Seeders: %d)", t.Metrics.Connections, t.Metrics.NumSeeders)
	}
	return strconv.Itoa(t.Metrics.Connections)
}

type detailFilesLayout struct {
	colIdx   int
	colPrio  int
	colProg  int
	barWidth int
	colSize  int
	colPath  int
}

func computeDetailFilesLayout(totalWidth int) detailFilesLayout {
	const (
		colSel    = 5
		fixedGaps = 4
	)
	lay := detailFilesLayout{
		colIdx:   4,
		colPrio:  5,
		colProg:  15,
		barWidth: 8,
		colSize:  11,
	}
	if totalWidth < 96 {
		lay = detailFilesLayout{
			colIdx:   4,
			colPrio:  4,
			colProg:  12,
			barWidth: 5,
			colSize:  11,
		}
	}
	fixed := colSel + lay.colIdx + lay.colPrio + lay.colProg + lay.colSize + fixedGaps
	lay.colPath = max(totalWidth-fixed, 10)
	return lay
}

func (m Model) renderDetailFiles(pal tuiPalette, width int) string {
	lay := computeDetailFilesLayout(width)
	headerLine := "SEL  " +
		padVisibleLeft("#", lay.colIdx) + " " +
		padVisibleRight("PRIO", lay.colPrio) + " " +
		padVisibleRight("PROGRESS", lay.colProg) + " " +
		padVisibleLeft("SIZE", lay.colSize) + " " +
		"PATH"

	rows := []string{pal.tableHeader.Render(headerLine)}
	files := m.detail.task.Files
	if len(files) == 0 {
		empty := "Loading files..."
		if m.detail.loaded {
			empty = "No files reported yet"
		}
		rows = append(rows, "  "+m.styler.Muted(empty))
		return strings.Join(rows, "\n")
	}

	visible := max(m.detailBodyRows()-1, 1)
	start := min(max(m.detail.fileScrollTop, 0), len(files)-1)
	end := min(start+visible, len(files))
	btTask := isBTTask(m.detail.task)

	for i := start; i < end; i++ {
		f := files[i]
		selected := i == m.detail.fileIdx
		pct := cli.CalcPercent(f.CompletedLength, f.Length)
		prioCell := formatFilePriorityCell(f.Priority, btTask, m.styler)
		progCell := fmt.Sprintf("%s %5.1f%%", m.styler.ProgressBar(pct, lay.barWidth), pct)
		sizeCell := truncateText(cli.FormatBytes(f.Length), lay.colSize)
		pathCell := truncatePathTail(sanitizeDisplayText(f.Path, m.token), lay.colPath)
		if pathCell == "" {
			pathCell = "-"
		}

		line := rowPrefix(selected, f.Selected) +
			padVisibleLeft(strconv.Itoa(f.Index), lay.colIdx) + " " +
			padVisibleRight(prioCell, lay.colPrio) + " " +
			padVisibleRight(progCell, lay.colProg) + " " +
			padVisibleLeft(sizeCell, lay.colSize) + " " +
			pathCell

		if selected {
			rows = append(rows, pal.selectedRow.Render(line))
		} else {
			rows = append(rows, pal.normalRow.Render(line))
		}
	}
	return strings.Join(rows, "\n")
}

func formatFilePriorityCell(prio int, btTask bool, styler termstyle.Styler) string {
	if !btTask {
		return styler.Muted("-")
	}
	label := filePriorityLabel(prio)
	switch prio {
	case task.FilePriorityLow:
		return styler.Muted(label)
	case task.FilePriorityHigh:
		return styler.Info(label)
	case task.FilePriorityHighest:
		return styler.Warn(label)
	default:
		return label
	}
}

func (m Model) detailFooterHelpText() string {
	const actionLine = "p pause · r resume · v recheck · d/D/X del · C/T cat/tag · h swap · R/q"
	if m.effectiveDetailTab() == detailTabFiles {
		return "Esc back · 1-4/Tab sub-tabs · j/k select · Space toggle · +/- priority\n" + actionLine
	}
	return "Esc back · 1-4/Tab sub-tabs · j/k/PgUp/PgDn scroll · g/G top/end\n" + actionLine
}

func truncatePathTail(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 3 {
		return string(runes[len(runes)-maxRunes:])
	}
	return "…" + string(runes[len(runes)-(maxRunes-1):])
}

func sliceVisibleLines(lines []string, scrollTop, visible int) string {
	if len(lines) == 0 {
		return ""
	}
	if visible <= 0 {
		visible = 1
	}
	start := min(max(scrollTop, 0), max(len(lines)-visible, 0))
	end := min(start+visible, len(lines))
	return strings.Join(lines[start:end], "\n")
}

func visibleRuneCount(s string) int {
	return utf8.RuneCountInString(termstyle.StripANSI(s))
}
