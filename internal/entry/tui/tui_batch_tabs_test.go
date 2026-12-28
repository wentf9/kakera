package tui

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	tuiID4 = "0000000000000004"
	tuiID5 = "0000000000000005"
	tuiID6 = "0000000000000006"
	tuiID7 = "0000000000000007"
)

func keyShiftTab() tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
}

func setupMultiStateFixture(t *testing.T, token string, colorEnabled bool) (*mockTUIServer, Model, func()) {
	t.Helper()
	mock, ts := newMockTUIServer(t, token)
	mock.mu.Lock()
	mock.tasks = []cli.TaskDTO{
		{ID: tuiID1, Protocol: "http", State: "active", Name: "alpha-active.iso", Progress: cli.TaskProgressDTO{TotalLength: 100, CompletedLength: 50}},
		{ID: tuiID2, Protocol: "bt", State: "seeding", Name: "beta-seeding.iso", Progress: cli.TaskProgressDTO{TotalLength: 100, CompletedLength: 100}},
		{ID: tuiID3, Protocol: "http", State: "paused", Name: "gamma-paused.iso", Progress: cli.TaskProgressDTO{TotalLength: 100, CompletedLength: 20}},
		{ID: tuiID4, Protocol: "http", State: "completed", Name: "delta-done.iso", Progress: cli.TaskProgressDTO{TotalLength: 100, CompletedLength: 100}},
		{ID: tuiID5, Protocol: "http", State: "error", Name: "epsilon-err.iso", Progress: cli.TaskProgressDTO{TotalLength: 100, CompletedLength: 10}},
		{ID: tuiID6, Protocol: "http", State: "removed", Name: "zeta-removed.iso", Progress: cli.TaskProgressDTO{TotalLength: 100, CompletedLength: 0}},
		{ID: tuiID7, Protocol: "bt", State: "finalizing", Name: "eta-final.iso", Progress: cli.TaskProgressDTO{TotalLength: 100, CompletedLength: 100}},
	}
	mock.stats = cli.StatsDTO{
		DownloadSpeed:     4 * 1024 * 1024,
		UploadSpeed:       1024 * 1024,
		ActiveConnections: 6,
		NumActive:         3,
		NumWaiting:        1,
		NumStopped:        3,
		Counts: map[string]int{
			"active":     1,
			"seeding":    1,
			"finalizing": 1,
			"paused":     1,
			"completed":  1,
			"error":      1,
			"removed":    1,
		},
	}
	mock.mu.Unlock()

	m, err := NewModel(Config{
		APIURL:       ts.URL,
		Token:        token,
		ColorEnabled: colorEnabled,
		HTTPClient:   ts.Client(),
	})
	if err != nil {
		ts.Close()
		t.Fatalf("NewModel: %v", err)
	}
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 28})
	m, _ = updateModel(t, m, m.refreshSnapshotCmd()())

	cleanup := func() {
		m.Close()
		ts.Close()
	}
	return mock, m, cleanup
}

func runCmd(t *testing.T, m Model, cmd tea.Cmd) (Model, tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected non-nil tea.Cmd")
	}
	return updateModel(t, m, cmd())
}

func TestStatusTabAndBatchActionEnums(t *testing.T) {
	defer goleak.VerifyNone(t)

	if statusTabInvalid.IsValid() || statusTabInvalid.String() != "invalid" || statusTabInvalid.Label() != "" {
		t.Fatalf("statusTabInvalid did not fail closed")
	}
	if statusTabInvalid.Next().IsValid() || statusTabInvalid.Prev().IsValid() || statusTabInvalid.APIStateParam() != "" {
		t.Fatalf("statusTabInvalid transitions did not fail closed")
	}

	tabs := allStatusTabs()
	wantTabs := [4]statusTab{statusTabAll, statusTabActive, statusTabWaiting, statusTabStopped}
	if tabs != wantTabs {
		t.Fatalf("allStatusTabs() = %v, want %v", tabs, wantTabs)
	}

	if statusTabAll.Next() != statusTabActive || statusTabStopped.Next() != statusTabAll {
		t.Fatalf("Next() wraparound broken")
	}
	if statusTabAll.Prev() != statusTabStopped || statusTabActive.Prev() != statusTabAll {
		t.Fatalf("Prev() wraparound broken")
	}

	withCounts := cli.StatsDTO{
		NumActive:  2,
		NumWaiting: 3,
		NumStopped: 4,
		Counts:     map[string]int{"active": 2, "paused": 3, "completed": 5},
	}
	if got := statusTabAll.Count(withCounts); got != 10 {
		t.Fatalf("statusTabAll.Count(withCounts) = %d, want 10", got)
	}
	withoutCounts := cli.StatsDTO{NumActive: 2, NumWaiting: 3, NumStopped: 4}
	if got := statusTabAll.Count(withoutCounts); got != 9 {
		t.Fatalf("statusTabAll.Count(withoutCounts) = %d, want 9", got)
	}
	if statusTabActive.Count(withoutCounts) != 2 || statusTabWaiting.Count(withoutCounts) != 3 || statusTabStopped.Count(withoutCounts) != 4 {
		t.Fatalf("tab counts mismatch")
	}
	if statusTabInvalid.Count(withoutCounts) != 0 {
		t.Fatalf("statusTabInvalid.Count != 0")
	}

	if batchActionInvalid.IsValid() || batchActionInvalid.String() != "invalid" || batchActionInvalid.Verb() != "" || batchActionInvalid.PastTense() != "" {
		t.Fatalf("batchActionInvalid did not fail closed")
	}
	if isTaskEligibleForBatch(batchActionInvalid, "active") {
		t.Fatalf("batchActionInvalid must never be eligible")
	}
	assertEligibilityMatrix(t)
}

func assertEligibilityMatrix(t *testing.T) {
	t.Helper()
	cases := []struct {
		kind     batchActionKind
		eligible []string
		blocked  []string
	}{
		{
			kind:     batchActionPause,
			eligible: []string{"pending", "resolving", "active", "verifying", "seeding"},
			blocked:  []string{"paused", "finalizing", "completed", "error", "removed"},
		},
		{
			kind:     batchActionResume,
			eligible: []string{"paused", "error"},
			blocked:  []string{"pending", "resolving", "active", "verifying", "finalizing", "seeding", "completed", "removed"},
		},
		{
			kind:     batchActionRecheck,
			eligible: []string{"completed", "error", "paused"},
			blocked:  []string{"pending", "resolving", "active", "verifying", "finalizing", "seeding", "removed"},
		},
		{
			kind:     batchActionDelete,
			eligible: []string{"pending", "resolving", "active", "verifying", "seeding", "paused", "completed", "error", "removed"},
			blocked:  []string{"finalizing"},
		},
		{
			kind:     batchActionDeleteFiles,
			eligible: []string{"pending", "resolving", "active", "verifying", "seeding", "paused", "completed", "error", "removed"},
			blocked:  []string{"finalizing"},
		},
		{
			kind:     batchActionPurge,
			eligible: []string{"completed", "error", "removed"},
			blocked:  []string{"pending", "resolving", "active", "verifying", "finalizing", "seeding", "paused"},
		},
	}
	for _, tc := range cases {
		if !tc.kind.IsValid() || tc.kind.String() == "invalid" || tc.kind.Verb() == "" || tc.kind.PastTense() == "" {
			t.Fatalf("action %v metadata incomplete", tc.kind)
		}
		for _, s := range tc.eligible {
			if !isTaskEligibleForBatch(tc.kind, s) {
				t.Fatalf("expected %s to be eligible for %s", s, tc.kind)
			}
		}
		for _, s := range tc.blocked {
			if isTaskEligibleForBatch(tc.kind, s) {
				t.Fatalf("expected %s to be ineligible for %s", s, tc.kind)
			}
		}
	}
}

func TestModelStatusTabsFilteringNavigationAndEpochGuard(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupMultiStateFixture(t, "", false)
	defer cleanup()

	view := m.View().Content
	wantBar := "[1:All (7)]  2:Active (3)  3:Waiting (1)  4:Stopped (3)"
	if !strings.Contains(view, wantBar) {
		t.Fatalf("tab bar missing %q:\n%s", wantBar, view)
	}

	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	if m.markedCount() != 1 {
		t.Fatalf("expected 1 marked task before tab switch, got %d", m.markedCount())
	}
	staleEpoch := m.listFilterEpoch
	m, cmd := updateModel(t, m, keyRune('2'))
	if m.activeTab != statusTabActive || m.markedCount() != 0 || m.listFilterEpoch <= staleEpoch {
		t.Fatalf("switch to Active tab failed: tab=%v marks=%d epoch=%d", m.activeTab, m.markedCount(), m.listFilterEpoch)
	}
	m, _ = runCmd(t, m, cmd)
	if len(m.tasks) != 3 {
		t.Fatalf("Active tab tasks = %d, want 3 (active, seeding, finalizing)", len(m.tasks))
	}
	if !strings.Contains(m.View().Content, "1:All (7)  [2:Active (3)]") {
		t.Fatalf("Active tab highlight missing:\n%s", m.View().Content)
	}

	m, _ = updateModel(t, m, tasksLoadedMsg{
		epoch: staleEpoch,
		tab:   statusTabAll,
		tasks: []cli.TaskDTO{{ID: tuiID6, State: "removed", Name: "stale.bin"}},
		total: 1,
	})
	if len(m.tasks) != 3 || m.tasks[0].ID != tuiID1 {
		t.Fatalf("stale snapshot overwrote current Active tab tasks: %+v", m.tasks)
	}
	m, _ = updateModel(t, m, tasksLoadedMsg{
		epoch: staleEpoch,
		err:   ErrInvalidConfig,
	})
	if m.errMsg != "" {
		t.Fatalf("stale error overwrote errMsg: %q", m.errMsg)
	}

	m = assertTabCycleAndDirectKeys(t, m)

	m, _ = updateModel(t, m, keyRune('/'))
	m, cmd = typeText(t, m, "beta")
	m, _ = runCmd(t, m, cmd)
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, cmd)
	if len(m.tasks) != 1 || m.tasks[0].ID != tuiID2 {
		t.Fatalf("combined Active + search 'beta' tasks = %+v, want [%s]", m.tasks, tuiID2)
	}

	m, _ = updateModel(t, m, keyRune('/'))
	m, _ = typeText(t, m, "-nomatch")
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, cmd)
	if !strings.Contains(m.View().Content, `No active tasks matching "beta-nomatch"`) {
		t.Fatalf("expected tab+search empty state message:\n%s", m.View().Content)
	}

	mock.mu.Lock()
	gotStates := slices.Clone(mock.stateQueries)
	mock.mu.Unlock()
	for _, want := range []string{
		"",
		"active,resolving,verifying,finalizing,seeding",
		"pending,paused",
		"completed,error,removed",
	} {
		if !slices.Contains(gotStates, want) {
			t.Fatalf("server stateQueries %v missing expected param %q", gotStates, want)
		}
	}
}

func assertTabCycleAndDirectKeys(t *testing.T, m Model) Model {
	t.Helper()
	steps := []struct {
		label   string
		key     tea.KeyPressMsg
		wantTab statusTab
		wantLen int
		wantID  string
	}{
		{"Tab -> Waiting", keySpecial(tea.KeyTab), statusTabWaiting, 1, tuiID3},
		{"] -> Stopped", keyRune(']'), statusTabStopped, 3, ""},
		{"Right wrap -> All", keySpecial(tea.KeyRight), statusTabAll, 7, ""},
		{"Shift+Tab wrap -> Stopped", keyShiftTab(), statusTabStopped, 3, ""},
		{"[ -> Waiting", keyRune('['), statusTabWaiting, 1, ""},
		{"Left -> Active", keySpecial(tea.KeyLeft), statusTabActive, 3, ""},
		{"key 3 -> Waiting", keyRune('3'), statusTabWaiting, 1, tuiID3},
		{"key 4 -> Stopped", keyRune('4'), statusTabStopped, 3, ""},
		{"key 1 -> All", keyRune('1'), statusTabAll, 7, ""},
		{"key 2 -> Active", keyRune('2'), statusTabActive, 3, ""},
	}
	for _, st := range steps {
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, st.key)
		m, _ = runCmd(t, m, cmd)
		if m.activeTab != st.wantTab || len(m.tasks) != st.wantLen {
			t.Fatalf("%s failed: tab=%v len=%d, want tab=%v len=%d", st.label, m.activeTab, len(m.tasks), st.wantTab, st.wantLen)
		}
		if st.wantID != "" && m.tasks[0].ID != st.wantID {
			t.Fatalf("%s first id = %q, want %q", st.label, m.tasks[0].ID, st.wantID)
		}
	}
	return m
}

func TestModelEmptyTabMessageFastNavAndCursorIDTracking(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupMultiStateFixture(t, "", false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('G'))
	if m.selectedIdx != 6 || m.selectedID != tuiID7 {
		t.Fatalf("G jump failed: idx=%d id=%q", m.selectedIdx, m.selectedID)
	}
	m, _ = updateModel(t, m, keyRune('g'))
	if m.selectedIdx != 0 || m.selectedID != tuiID1 {
		t.Fatalf("g jump failed: idx=%d id=%q", m.selectedIdx, m.selectedID)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyEnd))
	if m.selectedIdx != 6 {
		t.Fatalf("End jump failed: idx=%d", m.selectedIdx)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyHome))
	if m.selectedIdx != 0 {
		t.Fatalf("Home jump failed: idx=%d", m.selectedIdx)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyPgDown))
	if m.selectedIdx != 6 {
		t.Fatalf("PgDown failed: idx=%d", m.selectedIdx)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyPgUp))
	if m.selectedIdx != 0 {
		t.Fatalf("PgUp failed: idx=%d", m.selectedIdx)
	}

	m, _ = updateModel(t, m, keyRune('j'))
	if m.selectedID != tuiID2 {
		t.Fatalf("selectedID = %q, want %s", m.selectedID, tuiID2)
	}
	mock.mu.Lock()
	reordered := []cli.TaskDTO{
		mock.tasks[0],
		mock.tasks[2],
		mock.tasks[3],
		mock.tasks[1],
	}
	mock.tasks = reordered
	mock.mu.Unlock()

	m, _ = runCmd(t, m, m.refreshSnapshotCmd())
	if m.selectedIdx != 3 || m.selectedID != tuiID2 {
		t.Fatalf("cursor did not follow %s to index 3: idx=%d id=%q", tuiID2, m.selectedIdx, m.selectedID)
	}

	mock.mu.Lock()
	mock.tasks = nil
	mock.mu.Unlock()
	m, cmd := updateModel(t, m, keyRune('3'))
	m, _ = runCmd(t, m, cmd)
	if !strings.Contains(m.View().Content, "No waiting tasks") {
		t.Fatalf("expected 'No waiting tasks' in empty Waiting tab:\n%s", m.View().Content)
	}
}

func TestModelMultiSelectMarkingEscAndRefreshPrune(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupMultiStateFixture(t, "", false)
	defer cleanup()

	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	if m.markedCount() != 2 {
		t.Fatalf("markedCount = %d, want 2", m.markedCount())
	}
	ordered := m.orderedMarkedTasks()
	if len(ordered) != 2 || ordered[0].ID != tuiID1 || ordered[1].ID != tuiID3 {
		t.Fatalf("orderedMarkedTasks = %+v, want [%s, %s]", ordered, tuiID1, tuiID3)
	}

	view := m.View().Content
	for _, want := range []string{"[2 selected]", " [x] ", ">[x] ", " [ ] ", "Space toggle"} {
		if !strings.Contains(view, want) {
			t.Fatalf("marked view missing %q:\n%s", want, view)
		}
	}

	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	if m.markedCount() != 1 || !m.isMarked(tuiID1) || m.isMarked(tuiID3) {
		t.Fatalf("Space untoggle failed: marks=%v", m.markedIDs)
	}

	m, _ = updateModel(t, m, keyRune('A'))
	if m.markedCount() != 7 {
		t.Fatalf("A select-all count = %d, want 7", m.markedCount())
	}
	m, _ = updateModel(t, m, keyRune('A'))
	if m.markedCount() != 0 {
		t.Fatalf("second A deselect-all count = %d, want 0", m.markedCount())
	}

	m, _ = updateModel(t, m, keyRune('/'))
	m, cmd := typeText(t, m, "alpha")
	m, _ = runCmd(t, m, cmd)
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, cmd)
	if len(m.tasks) != 1 || m.tasks[0].ID != tuiID1 {
		t.Fatalf("search filter failed: %+v", m.tasks)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	if m.markedCount() != 1 {
		t.Fatalf("expected 1 mark under search filter")
	}

	m, cmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	if cmd != nil || m.markedCount() != 0 || m.filterQuery != "alpha" {
		t.Fatalf("1st Esc should clear marks only: cmd=%v marks=%d filter=%q", cmd, m.markedCount(), m.filterQuery)
	}

	epochBefore := m.listFilterEpoch
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	if cmd == nil || m.filterQuery != "" || m.listFilterEpoch <= epochBefore {
		t.Fatalf("2nd Esc should clear search filter: cmd=%v filter=%q epoch=%d", cmd, m.filterQuery, m.listFilterEpoch)
	}
	m, _ = runCmd(t, m, cmd)
	if len(m.tasks) != 7 {
		t.Fatalf("tasks after clearing filter = %d, want 7", len(m.tasks))
	}

	m, _ = updateModel(t, m, keyRune('A'))
	mock.mu.Lock()
	mock.tasks = mock.tasks[:2]
	mock.mu.Unlock()
	m, _ = runCmd(t, m, m.refreshSnapshotCmd())
	if m.markedCount() != 2 || !m.isMarked(tuiID1) || !m.isMarked(tuiID2) {
		t.Fatalf("refresh did not prune disappeared marks: %v", m.markedIDs)
	}
}

func TestModelBatchPauseResumeRecheckAndEligibilityGuard(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupMultiStateFixture(t, "", false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, cmd := updateModel(t, m, keyRune('p'))
	if cmd != nil {
		t.Fatalf("expected nil cmd when 0 marked tasks are eligible to pause")
	}
	if !strings.Contains(m.statusMsg, "No marked tasks eligible to pause") {
		t.Fatalf("unexpected zero-eligible statusMsg: %q", m.statusMsg)
	}
	if !m.isMarked(tuiID4) {
		t.Fatalf("mark should remain when 0 eligible")
	}

	m, _ = updateModel(t, m, keyRune('A'))
	m, cmd = updateModel(t, m, keyRune('p'))
	m, refreshCmd := runCmd(t, m, cmd)
	if refreshCmd == nil {
		t.Fatal("expected refreshCmd after batch pause")
	}
	if !strings.Contains(m.statusMsg, "Paused 2 task(s)") || !strings.Contains(m.statusMsg, "5 skipped") {
		t.Fatalf("unexpected batch pause statusMsg: %q", m.statusMsg)
	}
	if m.isMarked(tuiID1) || m.isMarked(tuiID2) {
		t.Fatalf("succeeded IDs should be unmarked after batch pause: %v", m.markedIDs)
	}
	m, _ = runCmd(t, m, refreshCmd)

	m, _ = updateModel(t, m, keyRune('A'))
	m, cmd = updateModel(t, m, keyRune('r'))
	m, refreshCmd = runCmd(t, m, cmd)
	if !strings.Contains(m.statusMsg, "Resumed 2 task(s)") || !strings.Contains(m.statusMsg, "5 skipped") {
		t.Fatalf("unexpected batch resume statusMsg: %q", m.statusMsg)
	}
	m, _ = runCmd(t, m, refreshCmd)

	m, _ = updateModel(t, m, keyRune('A'))
	m, cmd = updateModel(t, m, keyRune('v'))
	m, _ = runCmd(t, m, cmd)
	if !strings.Contains(m.statusMsg, "Rechecking 3 task(s)") || !strings.Contains(m.statusMsg, "4 skipped") {
		t.Fatalf("unexpected batch recheck statusMsg: %q", m.statusMsg)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if !slices.Equal(mock.pausedIDs, []string{tuiID1, tuiID2}) {
		t.Fatalf("pausedIDs = %v, want [%s %s]", mock.pausedIDs, tuiID1, tuiID2)
	}
	if !slices.Equal(mock.resumedIDs, []string{tuiID3, tuiID5}) {
		t.Fatalf("resumedIDs = %v, want [%s %s]", mock.resumedIDs, tuiID3, tuiID5)
	}
	if !slices.Equal(mock.recheckedIDs, []string{tuiID3, tuiID4, tuiID5}) {
		t.Fatalf("recheckedIDs = %v, want [%s %s %s]", mock.recheckedIDs, tuiID3, tuiID4, tuiID5)
	}
}

func TestModelBatchDeleteDeleteFilesPartialFailureAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "BatchSecretCanary4242"
	mock, m, cleanup := setupMultiStateFixture(t, tok, false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('A'))
	m, cmd := updateModel(t, m, keyRune('d'))
	if cmd != nil || m.mode != inputModeConfirmDelete {
		t.Fatalf("batch d must open confirm modal: cmd=%v mode=%v", cmd, m.mode)
	}
	modalView := m.View().Content
	if !strings.Contains(modalView, "Delete 6 marked task(s)?") || !strings.Contains(modalView, "1 ineligible marked task(s) will be skipped") {
		t.Fatalf("batch delete confirm modal unexpected:\n%s", modalView)
	}

	m, cmd = updateModel(t, m, keyRune('n'))
	if cmd != nil || m.mode != inputModeNormal || m.statusMsg != "Delete canceled" {
		t.Fatalf("batch delete cancel failed: cmd=%v mode=%v status=%q", cmd, m.mode, m.statusMsg)
	}

	m, _ = updateModel(t, m, keyRune('d'))
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd := runCmd(t, m, cmd)
	m, _ = runCmd(t, m, refreshCmd)

	mock.mu.Lock()
	if !slices.Equal(mock.deletedIDs, []string{tuiID1, tuiID2, tuiID3, tuiID4, tuiID5, tuiID6}) {
		t.Fatalf("batch deletedIDs = %v", mock.deletedIDs)
	}
	if !slices.Equal(mock.purgedIDs, []string{tuiID6}) {
		t.Fatalf("batch delete should auto-purge only removed task %s, got %v", tuiID6, mock.purgedIDs)
	}
	mock.deletedIDs = nil
	mock.purgedIDs = nil
	mock.deletedFilesIDs = nil
	mock.deleteErr[tuiID2] = "locked disk with " + tok
	mock.deleteWarningsByID[tuiID1] = []string{"unlink failed " + tok}
	mock.mu.Unlock()

	m.clearMarks()
	m.markedIDs = map[string]struct{}{tuiID1: {}, tuiID2: {}, tuiID6: {}}

	m, _ = updateModel(t, m, keyRune('D'))
	if m.mode != inputModeConfirmDelete || !strings.Contains(m.View().Content, "Delete 3 marked task(s) AND files from disk?") {
		t.Fatalf("batch D modal unexpected:\n%s", m.View().Content)
	}
	m, cmd = updateModel(t, m, keyRune('y'))
	m, refreshCmd = runCmd(t, m, cmd)

	if m.isMarked(tuiID1) || m.isMarked(tuiID6) || !m.isMarked(tuiID2) {
		t.Fatalf("post-partial-failure marks wrong (want only %s): %v", tuiID2, m.markedIDs)
	}
	if !strings.Contains(m.statusMsg, "Deleted (files) 2 task(s), 1 failed") || !strings.Contains(m.statusMsg, "warnings:") {
		t.Fatalf("unexpected partial failure statusMsg: %q", m.statusMsg)
	}
	if !strings.Contains(m.errMsg, cli.ShortTaskID(tuiID2)) {
		t.Fatalf("unexpected partial failure errMsg: %q", m.errMsg)
	}
	if strings.Contains(m.statusMsg, tok) || strings.Contains(m.errMsg, tok) || strings.Contains(m.View().Content, tok) {
		t.Fatalf("secret token leaked in partial failure output: status=%q err=%q", m.statusMsg, m.errMsg)
	}

	m, _ = runCmd(t, m, refreshCmd)
	afterView := m.View().Content
	if !strings.Contains(afterView, "Deleted (files) 2 task(s), 1 failed") ||
		!strings.Contains(afterView, cli.ShortTaskID(tuiID2)) ||
		!strings.Contains(afterView, "locked disk") ||
		!strings.Contains(afterView, "warnings:") ||
		strings.Contains(afterView, tok) {
		t.Fatalf("partial failure status/cause/warnings lost or unredacted after refresh:\n%s", afterView)
	}

	m.clearMarks()
	m.markedIDs = map[string]struct{}{tuiID2: {}}
	m, _ = updateModel(t, m, keyRune('D'))
	m, cmd = updateModel(t, m, keyRune('y'))
	m, allFailNextCmd := runCmd(t, m, cmd)
	if allFailNextCmd != nil {
		t.Fatalf("all-failed batch must not trigger immediate refresh that wipes errMsg")
	}
	if m.statusMsg != "" || !strings.Contains(m.errMsg, cli.ShortTaskID(tuiID2)) || strings.Contains(m.errMsg, tok) {
		t.Fatalf("all-failed batch state wrong: status=%q err=%q", m.statusMsg, m.errMsg)
	}
	if !m.isMarked(tuiID2) {
		t.Fatalf("failed ID %s must remain marked after all-failed batch", tuiID2)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if !slices.Equal(mock.deletedFilesIDs, []string{tuiID1, tuiID6}) {
		t.Fatalf("deletedFilesIDs = %v, want [%s %s]", mock.deletedFilesIDs, tuiID1, tuiID6)
	}
	if !slices.Equal(mock.purgedIDs, []string{tuiID6}) {
		t.Fatalf("purgedIDs = %v, want [%s]", mock.purgedIDs, tuiID6)
	}
}

func TestModelSingleAndBatchPurgeAndRemovedSingleDeleteFiles(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupMultiStateFixture(t, "", false)
	defer cleanup()

	m, cmd := updateModel(t, m, keyRune('X'))
	if cmd != nil || m.mode != inputModeNormal || !strings.Contains(m.statusMsg, "Cannot purge") {
		t.Fatalf("single X on active task should be rejected: cmd=%v mode=%v status=%q", cmd, m.mode, m.statusMsg)
	}

	m.selectedIdx = 3
	m.clampSelection()
	m, _ = updateModel(t, m, keyRune('X'))
	if m.mode != inputModeConfirmDelete || !strings.Contains(m.View().Content, "Purge "+cli.ShortTaskID(tuiID4)+" from history?") {
		t.Fatalf("single purge modal unexpected:\n%s", m.View().Content)
	}
	m, _ = updateModel(t, m, keyRune('n'))
	if m.mode != inputModeNormal || m.statusMsg != "Purge canceled" {
		t.Fatalf("single purge cancel failed: mode=%v status=%q", m.mode, m.statusMsg)
	}
	m, _ = updateModel(t, m, keyRune('X'))
	m, cmd = updateModel(t, m, keyRune('y'))
	m, _ = runCmd(t, m, cmd)
	if !strings.Contains(m.statusMsg, "Purged") {
		t.Fatalf("unexpected single purge statusMsg: %q", m.statusMsg)
	}

	m.selectedIdx = 5
	m.clampSelection()
	m, _ = updateModel(t, m, keyRune('D'))
	if m.mode != inputModeConfirmDelete || !strings.Contains(m.View().Content, "Delete "+cli.ShortTaskID(tuiID6)+" AND files from disk?") {
		t.Fatalf("single D modal on removed task unexpected:\n%s", m.View().Content)
	}
	m, cmd = updateModel(t, m, keyRune('y'))
	m, _ = runCmd(t, m, cmd)

	m, _ = updateModel(t, m, keyRune('A'))
	m, _ = updateModel(t, m, keyRune('X'))
	if m.mode != inputModeConfirmDelete || !strings.Contains(m.View().Content, "Purge 3 marked task(s) from history?") {
		t.Fatalf("batch purge modal unexpected:\n%s", m.View().Content)
	}
	m, cmd = updateModel(t, m, keyRune('y'))
	m, _ = runCmd(t, m, cmd)
	if !strings.Contains(m.statusMsg, "Purged 3 task(s)") || !strings.Contains(m.statusMsg, "4 skipped") {
		t.Fatalf("unexpected batch purge statusMsg: %q", m.statusMsg)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if !slices.Equal(mock.purgedIDs, []string{tuiID4, tuiID6, tuiID4, tuiID5, tuiID6}) {
		t.Fatalf("purgedIDs = %v", mock.purgedIDs)
	}
	if !slices.Equal(mock.deletedFilesIDs, []string{tuiID6}) {
		t.Fatalf("deletedFilesIDs = %v, want [%s]", mock.deletedFilesIDs, tuiID6)
	}
}

func TestBatchActionCmdRespectsCanceledContext(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, ts := newMockTUIServer(t, "")
	defer ts.Close()

	client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: ts.URL, HTTPClient: ts.Client()})
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	msg := batchActionCmd(
		func() context.Context { return ctx },
		client,
		"",
		batchActionPause,
		[]batchTarget{{ID: tuiID1, State: "active"}, {ID: tuiID2, State: "active"}},
		0,
	)()
	done, ok := msg.(batchActionDoneMsg)
	if !ok {
		t.Fatalf("unexpected msg type %T", msg)
	}
	if len(done.succeeded) != 0 || len(done.failed) != 1 {
		t.Fatalf("canceled batch result = %+v, want 0 succeeded and 1 canceled failure", done)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.pausedIDs) != 0 {
		t.Fatalf("canceled batch should not call server, got pausedIDs=%v", mock.pausedIDs)
	}
}

func TestModelTabsAndBatchNoColorZeroANSI(t *testing.T) {
	defer goleak.VerifyNone(t)

	_, m, cleanup := setupMultiStateFixture(t, "", false)
	defer cleanup()

	if v := m.View().Content; strings.Contains(v, "\x1b[") {
		t.Fatalf("NO_COLOR normal view emitted ANSI:\n%q", v)
	}
	m, _ = updateModel(t, m, keyRune('A'))
	if v := m.View().Content; strings.Contains(v, "\x1b[") || !strings.Contains(v, "[7 selected]") {
		t.Fatalf("NO_COLOR marked view invalid:\n%q", v)
	}
	m, _ = updateModel(t, m, keyRune('D'))
	if v := m.View().Content; strings.Contains(v, "\x1b[") || !strings.Contains(v, "AND files from disk?") {
		t.Fatalf("NO_COLOR confirm modal invalid:\n%q", v)
	}
	_, mc, cleanupColor := setupMultiStateFixture(t, "", true)
	defer cleanupColor()
	mc, _ = updateModel(t, mc, keySpecial(tea.KeySpace))
	raw := mc.View().Content
	if !strings.Contains(raw, "\x1b[") {
		t.Fatalf("ColorEnabled=true expected ANSI escapes")
	}
	stripped := termstyle.StripANSI(raw)
	if !strings.Contains(stripped, "[1:All (7)]") || !strings.Contains(stripped, "[1 selected]") {
		t.Fatalf("ColorEnabled stripped output missing tab/badge:\n%s", stripped)
	}
}

func TestModelRedactsTokenInSearchAndModalInputsAndFits80x24(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "SuperSecretToken8024"
	_, m, cleanup := setupMultiStateFixture(t, tok, false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('/'))
	m, _ = updateModel(t, m, tea.PasteMsg{Content: "https://user:pass@example.com/" + tok})
	if v := m.View().Content; strings.Contains(v, tok) || strings.Contains(v, "user:pass") {
		t.Fatalf("search view leaked token/credentials:\n%s", v)
	}
	m, submitCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, submitCmd)
	if v := m.View().Content; strings.Contains(v, tok) || strings.Contains(v, "user:pass") {
		t.Fatalf("filtered empty/header view leaked token/credentials:\n%s", v)
	}
	m, clearCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, clearCmd)

	m, _ = updateModel(t, m, keyRune('a'))
	m, _ = updateModel(t, m, tea.PasteMsg{Content: "https://example.com/?token=" + tok})
	if v := m.View().Content; strings.Contains(v, tok) {
		t.Fatalf("add modal leaked token:\n%s", v)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyEscape))

	m, _ = updateModel(t, m, keyRune('h'))
	m, _ = updateModel(t, m, tea.PasteMsg{Content: "https://mirror.example.com/" + tok})
	if v := m.View().Content; strings.Contains(v, tok) {
		t.Fatalf("hotswap modal leaked token:\n%s", v)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyEscape))

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	view := m.View().Content
	for line := range strings.SplitSeq(view, "\n") {
		if strings.HasPrefix(line, "SEL") || strings.HasPrefix(line, ">[") || strings.HasPrefix(line, " [") {
			if cols := len([]rune(termstyle.StripANSI(line))); cols > 80 {
				t.Fatalf("80x24 table row exceeded 80 cols (%d): %q", cols, line)
			}
		}
	}
}
