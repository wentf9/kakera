package tui

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	defaultViewWidth     = 100
	defaultViewHeight    = 28
	minRefreshPeriod     = 100 * time.Millisecond
	listHeaderBoxLines   = 4
	listTabBarLines      = 1
	listTableHeaderLines = 1
	listFixedChromeLines = listHeaderBoxLines + listTabBarLines + listTableHeaderLines
)

//kakera:failclosed
type inputMode uint8

const (
	inputModeInvalid inputMode = iota
	inputModeNormal
	inputModeSearch
	inputModeAdd
	inputModeHotSwap
	inputModeConfirmDelete
	inputModeSetCategory
	inputModeEditTags
)

func (m inputMode) IsValid() bool {
	switch m {
	case inputModeNormal, inputModeSearch, inputModeAdd, inputModeHotSwap,
		inputModeConfirmDelete, inputModeSetCategory, inputModeEditTags:
		return true
	case inputModeInvalid:
		return false
	default:
		return false
	}
}

type Config struct {
	APIURL          string
	Token           string
	RefreshInterval time.Duration
	ColorEnabled    bool
	Input           io.Reader
	Output          io.Writer
	InterruptCh     <-chan struct{}
	HTTPClient      *http.Client
}

type Model struct {
	client          *cli.APIClient
	token           string
	refreshInterval time.Duration
	colorEnabled    bool
	styler          termstyle.Styler
	ctxFn           func() context.Context

	width  int
	height int

	view            viewKind
	activeTab       statusTab
	listFilterEpoch uint64

	stats       cli.StatsDTO
	tasks       []cli.TaskDTO
	totalTasks  int
	selectedIdx int
	selectedGID string
	scrollTop   int

	markedGIDs map[string]struct{}

	detail detailState

	mode            inputMode
	filterQuery     string
	prevFilterQuery string
	categoryFilter  taxonomyFilterSlot
	tagFilter       taxonomyFilterSlot
	categories      []cli.CategoryDTO
	tags            []cli.TagDTO
	taxonomyTargets []string
	taxonomyBatch   bool
	inputBuf        string
	hotSwapGID      string
	confirm         pendingConfirm

	statusMsg string
	errMsg    string
	loaded    bool
}

var _ tea.Model = Model{}

func NewModel(cfg Config) (Model, error) {
	return newModelWithContext(cfg, nil)
}

func newModelWithContext(cfg Config, ctxFn func() context.Context) (Model, error) {
	if cfg.RefreshInterval < 0 {
		return Model{}, fmt.Errorf("%w: refresh interval must not be negative", ErrInvalidConfig)
	}
	refresh := cfg.RefreshInterval
	if refresh == 0 {
		refresh = cli.DefaultTUIRefresh
	}
	if refresh < minRefreshPeriod {
		refresh = minRefreshPeriod
	}
	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL:    cfg.APIURL,
		Token:      cfg.Token,
		Timeout:    defaultReqTimeout,
		HTTPClient: cfg.HTTPClient,
	})
	if err != nil {
		return Model{}, fmt.Errorf("%w: %s", ErrInvalidConfig, redactTUIError(err, cfg.Token))
	}
	return Model{
		client:          client,
		token:           cfg.Token,
		refreshInterval: refresh,
		colorEnabled:    cfg.ColorEnabled,
		styler:          termstyle.NewStyler(cfg.ColorEnabled),
		ctxFn:           ctxFn,
		width:           defaultViewWidth,
		height:          defaultViewHeight,
		view:            viewKindList,
		activeTab:       statusTabAll,
		mode:            inputModeNormal,
	}, nil
}

func (m Model) Close() {
	if m.client != nil {
		m.client.Close()
	}
}

func (m Model) effectiveTab() statusTab {
	if m.activeTab.IsValid() {
		return m.activeTab
	}
	return statusTabAll
}

func (m Model) refreshSnapshotCmd() tea.Cmd {
	return fetchFilteredSnapshotCmd(
		m.ctxFn,
		m.client,
		m.listFilterEpoch,
		m.effectiveTab(),
		m.filterQuery,
		m.currentTaxonomyFilter(),
	)
}

func (m Model) Init() tea.Cmd {
	if m.client == nil || !m.client.IsValid() {
		return nil
	}
	return tea.Batch(
		m.refreshSnapshotCmd(),
		scheduleTickCmd(m.refreshInterval),
	)
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if !m.mode.IsValid() {
		m.mode = inputModeNormal
	}
	if !m.view.IsValid() {
		m.view = viewKindList
	}
	if !m.activeTab.IsValid() {
		m.activeTab = statusTabAll
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		if msg.Height > 0 {
			m.height = msg.Height
		}
		m.clampSelection()
		if m.effectiveView() == viewKindDetail {
			m.clampDetailState()
		}
		return m, nil
	case tickMsg:
		if m.effectiveView() == viewKindDetail {
			return m, tea.Batch(
				m.refreshDetailCmd(),
				scheduleTickCmd(m.refreshInterval),
			)
		}
		return m, tea.Batch(
			m.refreshSnapshotCmd(),
			scheduleTickCmd(m.refreshInterval),
		)
	case sseRefreshMsg:
		if m.effectiveView() == viewKindDetail {
			return m, m.refreshDetailCmd()
		}
		return m, m.refreshSnapshotCmd()
	case tasksLoadedMsg:
		return m.handleTasksLoaded(msg), nil
	case detailLoadedMsg:
		return m.handleDetailLoaded(msg), nil
	case filePatchedMsg:
		return m.handleFilePatched(msg), nil
	case actionDoneMsg:
		return m.handleActionDone(msg)
	case batchActionDoneMsg:
		return m.handleBatchActionDone(msg)
	case taxonomyActionDoneMsg:
		return m.handleTaxonomyActionDone(msg)
	case tea.PasteMsg:
		return m.handlePaste(msg)
	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)
	default:
		return m, nil
	}
}

func (m Model) handleTasksLoaded(msg tasksLoadedMsg) Model {
	if msg.epoch != m.listFilterEpoch {
		return m
	}
	m.loaded = true
	inList := m.effectiveView() == viewKindList
	if msg.err != nil {
		if inList {
			m.errMsg = redactTUIError(msg.err, m.token)
		}
		return m
	}
	prevGID := m.selectedGID
	if inList {
		m.errMsg = ""
	}
	m.stats = msg.stats
	m.tasks = msg.tasks
	m.totalTasks = msg.total
	if msg.categoriesLoaded {
		m.categories = msg.categories
	}
	if msg.tagsLoaded {
		m.tags = msg.tags
	}
	if prevGID != "" {
		for i, t := range m.tasks {
			if t.GID == prevGID {
				m.selectedIdx = i
				break
			}
		}
	}
	m.clampSelection()
	m.pruneMarksToVisible()
	return m
}

func (m Model) handleActionDone(msg actionDoneMsg) (Model, tea.Cmd) {
	if msg.err != nil {
		m.errMsg = redactTUIError(msg.err, m.token)
		m.statusMsg = ""
		return m, nil
	}
	label := msg.action
	if msg.gid != "" {
		label = fmt.Sprintf("%s %s", msg.action, cli.ShortGID(msg.gid))
	}
	m.errMsg = ""
	if len(msg.warnings) > 0 {
		m.statusMsg = fmt.Sprintf("%s (warnings: %s)", label, sanitizeDisplayText(strings.Join(msg.warnings, "; "), m.token))
	} else {
		m.statusMsg = label
	}
	if m.effectiveView() == viewKindDetail {
		if msg.purged || msg.action == "Purged" {
			return m.exitDetailView()
		}
		return m, m.refreshDetailCmd()
	}
	return m, m.refreshSnapshotCmd()
}

func (m Model) handleKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "ctrl+c" {
		return m, tea.Quit
	}
	switch m.mode {
	case inputModeNormal:
		if m.effectiveView() == viewKindDetail {
			return m.handleDetailKey(msg)
		}
		return m.handleNormalKey(msg)
	case inputModeConfirmDelete:
		return m.handleConfirmDeleteKey(msg)
	case inputModeSearch, inputModeAdd, inputModeHotSwap, inputModeSetCategory, inputModeEditTags:
		return m.handleInputKey(msg)
	case inputModeInvalid:
		m.mode = inputModeNormal
		return m, nil
	default:
		m.mode = inputModeNormal
		return m, nil
	}
}

func (m Model) handleNormalKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	keyStr := msg.String()
	switch keyStr {
	case "q":
		return m, tea.Quit
	case "enter", "kpenter":
		return m.enterDetailView()
	case "1", "2", "3", "4", "tab", "right", "]", "shift+tab", "left", "[":
		return m.handleTabKey(keyStr)
	case "up", "k", "down", "j", "g", "home", "G", "end", "pgup", "pgdown":
		m.handleNavigationKey(keyStr)
		return m, nil
	case "space", " ":
		m.toggleMarkSelected()
		return m, nil
	case "A":
		m.toggleMarkAllVisible()
		return m, nil
	case "esc":
		return m.handleNormalEscape()
	case "R":
		m.statusMsg = "Refreshing..."
		return m, m.refreshSnapshotCmd()
	case "/":
		m.mode = inputModeSearch
		m.prevFilterQuery = m.filterQuery
		m.inputBuf = m.filterQuery
		m.errMsg = ""
		return m, nil
	case "a":
		m.mode = inputModeAdd
		m.inputBuf = ""
		m.errMsg = ""
		return m, nil
	case "c":
		return m.cycleCategoryFilter()
	case "t":
		return m.cycleTagFilter()
	case "C":
		return m.enterTaxonomyInputMode(inputModeSetCategory), nil
	case "T":
		return m.enterTaxonomyInputMode(inputModeEditTags), nil
	case "h":
		return m.enterHotSwapMode(), nil
	case "p":
		return m.triggerBatchOrSingleAction(batchActionPause)
	case "r":
		return m.triggerBatchOrSingleAction(batchActionResume)
	case "v":
		return m.triggerBatchOrSingleAction(batchActionRecheck)
	case "d":
		return m.triggerBatchOrSingleAction(batchActionDelete)
	case "D":
		return m.triggerBatchOrSingleAction(batchActionDeleteFiles)
	case "X":
		return m.triggerBatchOrSingleAction(batchActionPurge)
	default:
		return m, nil
	}
}

func (m Model) handleTabKey(keyStr string) (tea.Model, tea.Cmd) {
	var target statusTab
	switch keyStr {
	case "1":
		target = statusTabAll
	case "2":
		target = statusTabActive
	case "3":
		target = statusTabWaiting
	case "4":
		target = statusTabStopped
	case "tab", "right", "]":
		target = m.effectiveTab().Next()
	case "shift+tab", "left", "[":
		target = m.effectiveTab().Prev()
	default:
		return m, nil
	}
	return m.switchTab(target)
}

func (m Model) switchTab(next statusTab) (tea.Model, tea.Cmd) {
	if !next.IsValid() || next == m.effectiveTab() {
		return m, nil
	}
	m.activeTab = next
	m.clearMarks()
	m.listFilterEpoch++
	m.selectedIdx = 0
	m.scrollTop = 0
	m.selectedGID = ""
	return m, m.refreshSnapshotCmd()
}

func (m *Model) handleNavigationKey(keyStr string) {
	if len(m.tasks) == 0 {
		return
	}
	switch keyStr {
	case "up", "k":
		if m.selectedIdx > 0 {
			m.selectedIdx--
		}
	case "down", "j":
		if m.selectedIdx+1 < len(m.tasks) {
			m.selectedIdx++
		}
	case "g", "home":
		m.selectedIdx = 0
	case "G", "end":
		m.selectedIdx = len(m.tasks) - 1
	case "pgup":
		m.selectedIdx = max(m.selectedIdx-m.tableVisibleRows(), 0)
	case "pgdown":
		m.selectedIdx = min(m.selectedIdx+m.tableVisibleRows(), len(m.tasks)-1)
	}
	m.clampSelection()
}

func (m Model) handleNormalEscape() (tea.Model, tea.Cmd) {
	if m.markedCount() > 0 {
		m.clearMarks()
		m.statusMsg = "Selection cleared"
		return m, nil
	}
	if m.filterQuery != "" {
		m.filterQuery = ""
		m.listFilterEpoch++
		m.selectedIdx = 0
		m.scrollTop = 0
		m.selectedGID = ""
		m.statusMsg = "Search filter cleared"
		return m, m.refreshSnapshotCmd()
	}
	if m.hasTaxonomyFilter() {
		m.categoryFilter.Reset()
		m.tagFilter.Reset()
		m.listFilterEpoch++
		m.selectedIdx = 0
		m.scrollTop = 0
		m.selectedGID = ""
		m.statusMsg = "Taxonomy filters cleared"
		return m, m.refreshSnapshotCmd()
	}
	return m, nil
}

func (m Model) enterHotSwapMode() Model {
	selected, ok := m.selectedTask()
	if !ok {
		m.statusMsg = "No task selected"
		return m
	}
	m.mode = inputModeHotSwap
	m.hotSwapGID = selected.GID
	m.inputBuf = ""
	m.errMsg = ""
	return m
}

func (m Model) handleConfirmDeleteKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.Key()
	switch {
	case key.Code == tea.KeyEnter || key.Code == tea.KeyKpEnter || key.Text == "y" || key.Text == "Y":
		confirm := m.confirm
		m.mode = inputModeNormal
		m.confirm = pendingConfirm{}
		if !confirm.kind.IsValid() || len(confirm.targets) == 0 {
			return m, nil
		}
		if confirm.singleDisplayGID != "" {
			return m, m.executeSingleConfirm(confirm)
		}
		m.statusMsg = fmt.Sprintf("Applying %s to %d task(s)...", confirm.kind.Verb(), len(confirm.targets))
		return m, batchActionCmd(m.ctxFn, m.client, m.token, confirm.kind, confirm.targets, confirm.skipped)
	case key.Code == tea.KeyEscape || key.Text == "n" || key.Text == "N":
		kind := m.confirm.kind
		m.mode = inputModeNormal
		m.confirm = pendingConfirm{}
		if kind == batchActionPurge {
			m.statusMsg = "Purge canceled"
		} else {
			m.statusMsg = "Delete canceled"
		}
		return m, nil
	default:
		return m, nil
	}
}

func (m Model) handleInputKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.Key()
	switch key.Code {
	case tea.KeyEscape:
		return m.cancelInputMode()
	case tea.KeyEnter, tea.KeyKpEnter:
		return m.submitInputMode()
	case tea.KeyBackspace:
		prev := m.inputBuf
		m.inputBuf = trimLastRune(m.inputBuf)
		if m.mode == inputModeSearch && m.inputBuf != prev {
			m.filterQuery = m.inputBuf
			m.listFilterEpoch++
			return m, m.refreshSnapshotCmd()
		}
		return m, nil
	case tea.KeySpace:
		return m.appendInputText(" ")
	default:
		if key.Text != "" {
			return m.appendInputText(key.Text)
		}
		return m, nil
	}
}

func (m Model) cancelInputMode() (tea.Model, tea.Cmd) {
	prevMode := m.mode
	m.mode = inputModeNormal
	m.inputBuf = ""
	m.hotSwapGID = ""
	m.taxonomyTargets = nil
	m.taxonomyBatch = false
	if prevMode == inputModeSearch && m.filterQuery != m.prevFilterQuery {
		m.filterQuery = m.prevFilterQuery
		m.listFilterEpoch++
		return m, m.refreshSnapshotCmd()
	}
	return m, nil
}

func (m Model) submitInputMode() (tea.Model, tea.Cmd) {
	activeMode := m.mode
	raw := strings.TrimSpace(m.inputBuf)
	targetGID := m.hotSwapGID
	taxTargets := m.taxonomyTargets
	taxBatch := m.taxonomyBatch
	m.mode = inputModeNormal
	m.inputBuf = ""
	m.hotSwapGID = ""
	m.taxonomyTargets = nil
	m.taxonomyBatch = false

	switch activeMode {
	case inputModeSearch:
		m.filterQuery = raw
		m.listFilterEpoch++
		m.selectedIdx = 0
		m.scrollTop = 0
		m.selectedGID = ""
		return m, m.refreshSnapshotCmd()
	case inputModeAdd:
		uris := splitModalURIs(raw)
		if len(uris) == 0 {
			m.statusMsg = "Add canceled: empty URI"
			return m, nil
		}
		m.statusMsg = "Adding task..."
		return m, addTaskCmd(m.ctxFn, m.client, uris)
	case inputModeHotSwap:
		uris := splitModalURIs(raw)
		if len(uris) == 0 || targetGID == "" {
			m.statusMsg = "Hot-swap canceled: empty URI"
			return m, nil
		}
		m.statusMsg = fmt.Sprintf("Hot-swapping %s...", cli.ShortGID(targetGID))
		return m, hotSwapTaskCmd(m.ctxFn, m.client, targetGID, uris)
	case inputModeSetCategory:
		return m.submitSetCategory(raw, taxTargets, taxBatch)
	case inputModeEditTags:
		return m.submitEditTags(raw, taxTargets, taxBatch)
	case inputModeNormal, inputModeConfirmDelete, inputModeInvalid:
		return m, nil
	default:
		return m, nil
	}
}

func (m Model) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	switch m.mode {
	case inputModeSearch, inputModeAdd, inputModeHotSwap, inputModeSetCategory, inputModeEditTags:
		return m.appendInputText(msg.Content)
	case inputModeNormal, inputModeConfirmDelete, inputModeInvalid:
		return m, nil
	default:
		return m, nil
	}
}

func (m Model) appendInputText(text string) (tea.Model, tea.Cmd) {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, text)
	if clean == "" {
		return m, nil
	}
	m.inputBuf += clean
	if m.mode == inputModeSearch {
		m.filterQuery = m.inputBuf
		m.listFilterEpoch++
		return m, m.refreshSnapshotCmd()
	}
	return m, nil
}

func (m Model) selectedTask() (cli.TaskDTO, bool) {
	if len(m.tasks) == 0 || m.selectedIdx < 0 || m.selectedIdx >= len(m.tasks) {
		return cli.TaskDTO{}, false
	}
	return m.tasks[m.selectedIdx], true
}

func (m *Model) clampSelection() {
	if len(m.tasks) == 0 {
		m.selectedIdx = 0
		m.scrollTop = 0
		m.selectedGID = ""
		return
	}
	if m.selectedIdx < 0 {
		m.selectedIdx = 0
	}
	if m.selectedIdx >= len(m.tasks) {
		m.selectedIdx = len(m.tasks) - 1
	}
	m.selectedGID = m.tasks[m.selectedIdx].GID
	rows := m.tableVisibleRows()
	if m.selectedIdx < m.scrollTop {
		m.scrollTop = m.selectedIdx
	}
	if m.selectedIdx >= m.scrollTop+rows {
		m.scrollTop = m.selectedIdx - rows + 1
	}
	if m.scrollTop < 0 {
		m.scrollTop = 0
	}
}

func (m Model) tableVisibleRows() int {
	width := m.width
	if width <= 0 {
		width = defaultViewWidth
	}
	reserved := listFixedChromeLines + wrappedLineCount(m.footerHelpText(), width)
	if m.totalTasks > len(m.tasks) {
		reserved++
	}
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
		if m.confirm.skipped > 0 {
			reserved++
		}
	case inputModeSearch:
		reserved += 2
	case inputModeNormal, inputModeInvalid:
	}
	rows := m.height - reserved
	if rows < 3 {
		return 3
	}
	return rows
}

func wrappedLineCount(s string, width int) int {
	if s == "" {
		return 0
	}
	if width <= 0 {
		width = defaultViewWidth
	}
	total := 0
	for part := range strings.SplitSeq(s, "\n") {
		runes := utf8.RuneCountInString(part)
		total += max((runes+width-1)/width, 1)
	}
	return total
}

func trimLastRune(s string) string {
	if s == "" {
		return ""
	}
	_, size := utf8.DecodeLastRuneInString(s)
	return s[:len(s)-size]
}

func sanitizeDisplayText(raw, token string) string {
	cleaned := redact.Text(raw)
	if token != "" {
		cleaned = strings.ReplaceAll(cleaned, token, redact.Placeholder)
	}
	return cleaned
}
