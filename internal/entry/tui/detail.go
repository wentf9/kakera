package tui

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/cli"
)

const (
	detailHeaderBoxLines   = 4
	detailSubTabBarLines   = 1
	detailFixedChromeLines = detailHeaderBoxLines + detailSubTabBarLines
	peersSummaryLines      = 1
	peersTableHeaderLines  = 1
	peersHeaderRows        = peersSummaryLines + peersTableHeaderLines
)

//kakera:failclosed
type viewKind uint8

const (
	viewKindInvalid viewKind = iota
	viewKindList
	viewKindDetail
)

func (v viewKind) IsValid() bool {
	switch v {
	case viewKindList, viewKindDetail:
		return true
	case viewKindInvalid:
		return false
	default:
		return false
	}
}

func (v viewKind) String() string {
	switch v {
	case viewKindList:
		return "list"
	case viewKindDetail:
		return "detail"
	case viewKindInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

type detailState struct {
	gid           string
	epoch         uint64
	activeTab     detailTab
	task          cli.TaskDTO
	loaded        bool
	notFound      bool
	peers         []cli.TaskPeerDTO
	peersLoaded   bool
	peersErr      string
	scrollTop     int
	fileIdx       int
	fileScrollTop int
	busy          bool
}

func (m Model) effectiveView() viewKind {
	if m.view.IsValid() {
		return m.view
	}
	return viewKindList
}

func (m Model) effectiveDetailTab() detailTab {
	if m.detail.activeTab.IsValid() {
		return m.detail.activeTab
	}
	return detailTabOverview
}

func (m Model) refreshDetailCmd() tea.Cmd {
	if m.client == nil || !m.client.IsValid() || m.detail.gid == "" || m.detail.busy {
		return nil
	}
	includePeers := isBTTask(m.detail.task) ||
		(m.effectiveDetailTab() == detailTabPeers && strings.TrimSpace(m.detail.task.Protocol) == "")
	return fetchDetailCmd(m.ctxFn, m.client, m.detail.epoch, m.detail.gid, includePeers)
}

func (m Model) enterDetailView() (tea.Model, tea.Cmd) {
	selected, ok := m.selectedTask()
	if !ok || selected.GID == "" {
		m.statusMsg = "No task selected"
		return m, nil
	}
	nextEpoch := m.detail.epoch + 1
	m.view = viewKindDetail
	m.detail = detailState{
		gid:       selected.GID,
		epoch:     nextEpoch,
		activeTab: detailTabOverview,
		task:      selected,
	}
	m.errMsg = ""
	m.statusMsg = ""
	return m, m.refreshDetailCmd()
}

func (m Model) exitDetailView() (Model, tea.Cmd) {
	m.detail.epoch++
	m.detail.busy = false
	m.detail.notFound = false
	m.view = viewKindList
	m.errMsg = ""
	return m, m.refreshSnapshotCmd()
}

func (m Model) handleDetailLoaded(msg detailLoadedMsg) Model {
	if m.effectiveView() != viewKindDetail || msg.epoch != m.detail.epoch || msg.gid != m.detail.gid {
		return m
	}
	if msg.err != nil {
		if apiErr, ok := errors.AsType[*cli.APIError](msg.err); ok && apiErr.StatusCode == http.StatusNotFound {
			m.detail.notFound = true
			m.errMsg = "Task not found (Esc to return)"
			return m
		}
		m.errMsg = redactTUIError(msg.err, m.token)
		return m
	}
	m.detail.task = msg.task
	m.detail.loaded = true
	m.detail.notFound = false
	m.errMsg = ""
	if msg.peersFetched {
		if msg.peersErr != nil {
			m.detail.peersErr = redactTUIError(msg.peersErr, m.token)
		} else {
			m.detail.peers = msg.peers
			m.detail.peersLoaded = true
			m.detail.peersErr = ""
		}
	}
	m.clampDetailState()
	return m
}

func (m Model) handleFilePatched(msg filePatchedMsg) Model {
	if msg.epoch == m.detail.epoch {
		m.detail.busy = false
	}
	if m.effectiveView() != viewKindDetail || msg.epoch != m.detail.epoch || msg.gid != m.detail.gid {
		return m
	}
	if msg.err != nil {
		m.errMsg = redactTUIError(msg.err, m.token)
		m.statusMsg = ""
		return m
	}
	m.detail.task = msg.task
	m.detail.loaded = true
	m.detail.notFound = false
	m.errMsg = ""
	m.statusMsg = msg.desc
	m.clampDetailState()
	return m
}

func (m Model) handleDetailKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	keyStr := msg.String()
	switch keyStr {
	case "q":
		return m, tea.Quit
	case "esc", "backspace":
		m.statusMsg = ""
		return m.exitDetailView()
	case "1", "2", "3", "4", "tab", "right", "]", "l", "shift+tab", "left", "[":
		return m.handleDetailTabKey(keyStr)
	case "up", "k", "down", "j", "g", "home", "G", "end", "pgup", "pgdown":
		m.handleDetailNavKey(keyStr)
		return m, nil
	case "space", " ":
		if m.effectiveDetailTab() == detailTabFiles {
			return m.handleDetailToggleFileSelect()
		}
		return m, nil
	case "+", "=":
		if m.effectiveDetailTab() == detailTabFiles {
			return m.handleDetailAdjustFilePriority(1)
		}
		return m, nil
	case "-":
		if m.effectiveDetailTab() == detailTabFiles {
			return m.handleDetailAdjustFilePriority(-1)
		}
		return m, nil
	case "R":
		m.statusMsg = "Refreshing..."
		return m, m.refreshDetailCmd()
	case "h":
		return m.enterDetailHotSwapMode(), nil
	case "C":
		return m.enterDetailTaxonomyMode(inputModeSetCategory), nil
	case "T":
		return m.enterDetailTaxonomyMode(inputModeEditTags), nil
	case "p":
		return m.triggerDetailAction(batchActionPause)
	case "r":
		return m.triggerDetailAction(batchActionResume)
	case "v":
		return m.triggerDetailAction(batchActionRecheck)
	case "d":
		return m.triggerDetailAction(batchActionDelete)
	case "D":
		return m.triggerDetailAction(batchActionDeleteFiles)
	case "X":
		return m.triggerDetailAction(batchActionPurge)
	default:
		return m, nil
	}
}

func (m Model) handleDetailTabKey(keyStr string) (tea.Model, tea.Cmd) {
	var target detailTab
	switch keyStr {
	case "1":
		target = detailTabOverview
	case "2":
		target = detailTabFiles
	case "3":
		target = detailTabPeers
	case "4":
		target = detailTabChunks
	case "tab", "right", "]", "l":
		target = m.effectiveDetailTab().Next()
	case "shift+tab", "left", "[":
		target = m.effectiveDetailTab().Prev()
	default:
		return m, nil
	}
	return m.switchDetailTab(target)
}

func (m Model) switchDetailTab(next detailTab) (tea.Model, tea.Cmd) {
	if !next.IsValid() || next == m.effectiveDetailTab() {
		return m, nil
	}
	m.detail.activeTab = next
	m.detail.scrollTop = 0
	m.clampDetailState()
	if next == detailTabPeers && !m.detail.peersLoaded && isBTTask(m.detail.task) {
		return m, m.refreshDetailCmd()
	}
	return m, nil
}

func (m *Model) handleDetailNavKey(keyStr string) {
	if m.effectiveDetailTab() == detailTabFiles {
		m.handleDetailFileNavKey(keyStr)
		return
	}
	m.handleDetailScrollNavKey(keyStr)
}

func (m *Model) handleDetailFileNavKey(keyStr string) {
	n := len(m.detail.task.Files)
	if n == 0 {
		m.detail.fileIdx = 0
		m.detail.fileScrollTop = 0
		return
	}
	page := max(m.detailBodyRows()-1, 1)
	switch keyStr {
	case "up", "k":
		if m.detail.fileIdx > 0 {
			m.detail.fileIdx--
		}
	case "down", "j":
		if m.detail.fileIdx+1 < n {
			m.detail.fileIdx++
		}
	case "g", "home":
		m.detail.fileIdx = 0
	case "G", "end":
		m.detail.fileIdx = n - 1
	case "pgup":
		m.detail.fileIdx = max(m.detail.fileIdx-page, 0)
	case "pgdown":
		m.detail.fileIdx = min(m.detail.fileIdx+page, n-1)
	}
	m.clampDetailState()
}

func (m *Model) handleDetailScrollNavKey(keyStr string) {
	maxScroll := m.detailMaxScroll()
	page := max(m.detailBodyRows()-1, 1)
	switch keyStr {
	case "up", "k":
		if m.detail.scrollTop > 0 {
			m.detail.scrollTop--
		}
	case "down", "j":
		if m.detail.scrollTop < maxScroll {
			m.detail.scrollTop++
		}
	case "g", "home":
		m.detail.scrollTop = 0
	case "G", "end":
		m.detail.scrollTop = maxScroll
	case "pgup":
		m.detail.scrollTop = max(m.detail.scrollTop-page, 0)
	case "pgdown":
		m.detail.scrollTop = min(m.detail.scrollTop+page, maxScroll)
	}
	m.clampDetailState()
}

func (m Model) handleDetailToggleFileSelect() (tea.Model, tea.Cmd) {
	if m.detail.busy {
		m.errMsg = ""
		m.statusMsg = "Updating file..."
		return m, nil
	}
	if m.detail.notFound || len(m.detail.task.Files) == 0 {
		m.statusMsg = "No files available"
		return m, nil
	}
	if isFileEditLockedState(m.detail.task.State) {
		m.errMsg = ""
		m.statusMsg = fmt.Sprintf(
			"Cannot modify files while task is %s",
			strings.ToLower(strings.TrimSpace(m.detail.task.State)),
		)
		return m, nil
	}
	m.clampDetailState()
	file := m.detail.task.Files[m.detail.fileIdx]
	nextSelected := !file.Selected
	if !nextSelected && countSelectedFiles(m.detail.task.Files) <= 1 {
		m.errMsg = ""
		m.statusMsg = "At least one file must remain selected"
		return m, nil
	}
	req := cli.PatchTaskFilesRequest{
		Files: []cli.PatchTaskFileItem{
			{Index: file.Index, Selected: &nextSelected},
		},
	}
	desc := fmt.Sprintf("Deselected file #%d", file.Index)
	if nextSelected {
		desc = fmt.Sprintf("Selected file #%d", file.Index)
	}
	m.detail.epoch++
	m.detail.busy = true
	m.errMsg = ""
	m.statusMsg = "Updating file..."
	return m, patchTaskFilesCmd(m.ctxFn, m.client, m.detail.epoch, m.detail.gid, req, desc)
}

func (m Model) handleDetailAdjustFilePriority(delta int) (tea.Model, tea.Cmd) {
	if m.detail.busy {
		m.errMsg = ""
		m.statusMsg = "Updating file..."
		return m, nil
	}
	if m.detail.notFound || len(m.detail.task.Files) == 0 {
		m.statusMsg = "No files available"
		return m, nil
	}
	if isFileEditLockedState(m.detail.task.State) {
		m.errMsg = ""
		m.statusMsg = fmt.Sprintf(
			"Cannot modify files while task is %s",
			strings.ToLower(strings.TrimSpace(m.detail.task.State)),
		)
		return m, nil
	}
	if !isBTTask(m.detail.task) {
		m.errMsg = ""
		m.statusMsg = "File priority is only supported for BitTorrent tasks"
		return m, nil
	}
	m.clampDetailState()
	file := m.detail.task.Files[m.detail.fileIdx]
	if delta < 0 && file.Priority <= task.FilePriorityLow {
		m.errMsg = ""
		m.statusMsg = "File priority already at min"
		return m, nil
	}
	if delta > 0 && file.Priority >= task.FilePriorityHighest {
		m.errMsg = ""
		m.statusMsg = "File priority already at max"
		return m, nil
	}
	nextPrio := min(max(file.Priority+delta, task.FilePriorityLow), task.FilePriorityHighest)
	req := cli.PatchTaskFilesRequest{
		Files: []cli.PatchTaskFileItem{
			{Index: file.Index, Priority: &nextPrio},
		},
	}
	desc := fmt.Sprintf("File #%d priority -> %s", file.Index, filePriorityLabel(nextPrio))
	m.detail.epoch++
	m.detail.busy = true
	m.errMsg = ""
	m.statusMsg = "Updating file..."
	return m, patchTaskFilesCmd(m.ctxFn, m.client, m.detail.epoch, m.detail.gid, req, desc)
}

func (m Model) enterDetailHotSwapMode() Model {
	if m.detail.gid == "" || m.detail.notFound {
		m.statusMsg = "No task selected"
		return m
	}
	m.mode = inputModeHotSwap
	m.hotSwapGID = m.detail.gid
	m.inputBuf = ""
	m.errMsg = ""
	return m
}

func (m Model) triggerDetailAction(kind batchActionKind) (tea.Model, tea.Cmd) {
	if m.detail.gid == "" || m.detail.notFound {
		m.statusMsg = "No task selected"
		return m, nil
	}
	target := m.detail.task
	if target.GID == "" {
		target.GID = m.detail.gid
	}
	switch kind {
	case batchActionPause:
		return m, pauseTaskCmd(m.ctxFn, m.client, target.GID)
	case batchActionResume:
		return m, resumeTaskCmd(m.ctxFn, m.client, target.GID)
	case batchActionRecheck:
		return m, recheckTaskCmd(m.ctxFn, m.client, target.GID)
	case batchActionDelete:
		return m, deleteTaskCmd(m.ctxFn, m.client, target.GID)
	case batchActionDeleteFiles:
		m.mode = inputModeConfirmDelete
		m.confirm = pendingConfirm{
			kind:             batchActionDeleteFiles,
			targets:          []batchTarget{{GID: target.GID, State: target.State}},
			singleDisplayGID: target.GID,
		}
		m.errMsg = ""
		return m, nil
	case batchActionPurge:
		if !isTaskEligibleForBatch(batchActionPurge, target.State) {
			m.errMsg = ""
			m.statusMsg = fmt.Sprintf(
				"Cannot purge %s: state %q is not terminal (completed/error/removed)",
				cli.ShortGID(target.GID),
				target.State,
			)
			return m, nil
		}
		m.mode = inputModeConfirmDelete
		m.confirm = pendingConfirm{
			kind:             batchActionPurge,
			targets:          []batchTarget{{GID: target.GID, State: target.State}},
			singleDisplayGID: target.GID,
		}
		m.errMsg = ""
		return m, nil
	case batchActionInvalid:
		return m, nil
	default:
		return m, nil
	}
}

func (m *Model) clampDetailState() {
	files := m.detail.task.Files
	if len(files) == 0 {
		m.detail.fileIdx = 0
		m.detail.fileScrollTop = 0
	} else {
		m.detail.fileIdx = min(max(m.detail.fileIdx, 0), len(files)-1)
		visible := max(m.detailBodyRows()-1, 1)
		if m.detail.fileIdx < m.detail.fileScrollTop {
			m.detail.fileScrollTop = m.detail.fileIdx
		}
		if m.detail.fileIdx >= m.detail.fileScrollTop+visible {
			m.detail.fileScrollTop = m.detail.fileIdx - visible + 1
		}
		m.detail.fileScrollTop = max(m.detail.fileScrollTop, 0)
	}
	maxScroll := m.detailMaxScroll()
	m.detail.scrollTop = min(max(m.detail.scrollTop, 0), maxScroll)
}

func (m Model) detailBodyRows() int {
	width := m.width
	if width <= 0 {
		width = defaultViewWidth
	}
	reserved := detailFixedChromeLines + wrappedLineCount(m.detailFooterHelpText(), width)
	if m.statusMsg != "" {
		reserved += wrappedLineCount(m.statusMsg, width)
	}
	if m.errMsg != "" {
		reserved += wrappedLineCount("Error: "+m.errMsg, width)
	}
	switch m.mode {
	case inputModeAdd, inputModeHotSwap:
		reserved += 5
	case inputModeSetCategory, inputModeEditTags:
		reserved += 6
	case inputModeConfirmDelete:
		reserved += 4
	case inputModeSearch:
		reserved += 2
	case inputModeNormal, inputModeInvalid:
	}
	rows := m.height - reserved
	if rows < 4 {
		return 4
	}
	return rows
}

func (m Model) detailMaxScroll() int {
	width := m.width
	if width <= 0 {
		width = defaultViewWidth
	}
	bodyRows := m.detailBodyRows()
	switch m.effectiveDetailTab() {
	case detailTabOverview:
		return max(len(m.buildOverviewLines(width))-bodyRows, 0)
	case detailTabPeers:
		if !isBTTask(m.detail.task) {
			return 0
		}
		headerRows := peersHeaderRows
		if m.detail.peersErr != "" {
			headerRows++
		}
		visiblePeers := max(bodyRows-headerRows, 1)
		return max(len(m.detail.peers)-visiblePeers, 0)
	case detailTabChunks:
		return max(len(m.buildChunkLines(width, bodyRows))-bodyRows, 0)
	case detailTabFiles, detailTabInvalid:
		return 0
	default:
		return 0
	}
}

func isBTTask(t cli.TaskDTO) bool {
	return strings.EqualFold(strings.TrimSpace(t.Protocol), "bt")
}

func isFileEditLockedState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "finalizing", "completed", "removed", "seeding", "verifying":
		return true
	default:
		return false
	}
}

func countSelectedFiles(files []cli.TaskFileDTO) int {
	n := 0
	for _, f := range files {
		if f.Selected {
			n++
		}
	}
	return n
}

func filePriorityLabel(prio int) string {
	switch prio {
	case task.FilePriorityLow:
		return "low"
	case task.FilePriorityNormal:
		return "norm"
	case task.FilePriorityHigh:
		return "high"
	case task.FilePriorityHighest:
		return "max"
	default:
		return fmt.Sprintf("%d", prio)
	}
}
