package tui

import (
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

func setupDetailFixture(t *testing.T, token string, colorEnabled bool) (*mockTUIServer, Model, func()) {
	t.Helper()
	mock, ts := newMockTUIServer(t, token)

	httpTask := cli.TaskDTO{
		ID:        tuiID1,
		Protocol:  "http",
		State:     "verifying",
		Name:      "ubuntu-24.04-desktop.iso",
		Dir:       "/downloads/linux",
		URIs:      []string{"https://user:pass@mirror.example.com/ubuntu.iso?token=secret"},
		CreatedAt: "2026-01-02T10:00:00Z",
		UpdatedAt: "2026-01-02T10:05:00Z",
		Progress: cli.TaskProgressDTO{
			TotalLength:     100 * 1024 * 1024,
			CompletedLength: 80 * 1024 * 1024,
			Bitfield:        "f0a0",
			PieceLength:     1024 * 1024,
			NumPieces:       16,
			Segments: []cli.TaskSegmentDTO{
				{Start: 0, End: 32 * 1024 * 1024},
				{Start: 48 * 1024 * 1024, End: 80 * 1024 * 1024},
			},
		},
		Metrics: cli.TaskMetricsDTO{
			DownloadSpeed:  8 * 1024 * 1024,
			Connections:    4,
			VerifiedLength: 40 * 1024 * 1024,
		},
		Files: []cli.TaskFileDTO{
			{
				Index:           0,
				Path:            "/downloads/linux/releases/24.04/ubuntu-24.04-desktop-amd64.iso",
				Length:          100 * 1024 * 1024,
				CompletedLength: 80 * 1024 * 1024,
				Selected:        true,
				Priority:        task.FilePriorityNormal,
			},
		},
	}

	btTask := cli.TaskDTO{
		ID:        tuiID2,
		Protocol:  "bt",
		State:     "active",
		Name:      "archlinux-2026.01-x86_64.iso",
		Dir:       "/downloads/torrents",
		InfoHash:  "0123456789abcdef0123456789abcdef01234567",
		URIs:      []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
		CreatedAt: "2026-01-02T11:00:00Z",
		UpdatedAt: "2026-01-02T11:10:00Z",
		Progress: cli.TaskProgressDTO{
			TotalLength:     200 * 1024 * 1024,
			CompletedLength: 100 * 1024 * 1024,
			UploadedLength:  50 * 1024 * 1024,
			Bitfield:        "ff00",
			PieceLength:     2 * 1024 * 1024,
			NumPieces:       16,
		},
		Metrics: cli.TaskMetricsDTO{
			DownloadSpeed: 12 * 1024 * 1024,
			UploadSpeed:   2 * 1024 * 1024,
			Connections:   10,
			NumSeeders:    3,
		},
		Files: []cli.TaskFileDTO{
			{
				Index:           0,
				Path:            "/downloads/torrents/archlinux/images/boot/archlinux-2026.01-x86_64.iso",
				Length:          150 * 1024 * 1024,
				CompletedLength: 100 * 1024 * 1024,
				Selected:        true,
				Priority:        task.FilePriorityNormal,
			},
			{
				Index:           1,
				Path:            "/downloads/torrents/archlinux/README.txt",
				Length:          50 * 1024 * 1024,
				CompletedLength: 0,
				Selected:        true,
				Priority:        task.FilePriorityLow,
			},
			{
				Index:           2,
				Path:            "/downloads/torrents/archlinux/checksums.sha256",
				Length:          4096,
				CompletedLength: 4096,
				Selected:        false,
				Priority:        task.FilePriorityHigh,
			},
		},
	}

	completedTask := cli.TaskDTO{
		ID:          tuiID3,
		Protocol:    "http",
		State:       "completed",
		Name:        "fedora-workstation.iso",
		Dir:         "/downloads/done",
		CreatedAt:   "2026-01-01T08:00:00Z",
		UpdatedAt:   "2026-01-01T08:10:00Z",
		CompletedAt: "2026-01-01T08:10:00Z",
		Progress: cli.TaskProgressDTO{
			TotalLength:     50 * 1024 * 1024,
			CompletedLength: 50 * 1024 * 1024,
		},
	}

	mock.mu.Lock()
	mock.tasks = []cli.TaskDTO{
		{
			ID: tuiID1, Protocol: "http", State: "verifying", Name: httpTask.Name,
			Progress: cli.TaskProgressDTO{
				TotalLength:     httpTask.Progress.TotalLength,
				CompletedLength: httpTask.Progress.CompletedLength,
			},
		},
		{
			ID: tuiID2, Protocol: "bt", State: "active", Name: btTask.Name,
			Progress: cli.TaskProgressDTO{
				TotalLength:     btTask.Progress.TotalLength,
				CompletedLength: btTask.Progress.CompletedLength,
			},
		},
		{
			ID: tuiID3, Protocol: "http", State: "completed", Name: completedTask.Name,
			Progress: cli.TaskProgressDTO{
				TotalLength:     completedTask.Progress.TotalLength,
				CompletedLength: completedTask.Progress.CompletedLength,
			},
		},
	}
	mock.detailTasks[tuiID1] = httpTask
	mock.detailTasks[tuiID2] = btTask
	mock.detailTasks[tuiID3] = completedTask
	mock.peersByID[tuiID2] = []cli.TaskPeerDTO{
		{
			PeerID:        "-qB4520-1234567890ab",
			IP:            "198.51.100.20",
			Port:          51413,
			Bitfield:      "ff00",
			PeerChoking:   true,
			AmChoking:     false,
			Seeder:        false,
			DownloadSpeed: 500 * 1024,
			UploadSpeed:   100 * 1024,
		},
		{
			PeerID:        "-KK0100-abcdef012345",
			IP:            "2001:db8::1",
			Port:          6881,
			Bitfield:      "",
			PeerChoking:   false,
			AmChoking:     true,
			Seeder:        true,
			DownloadSpeed: 4 * 1024 * 1024,
			UploadSpeed:   0,
		},
		{
			PeerID:        "%2DTR4050%2D9876543210",
			IP:            "198.51.100.10",
			Port:          6889,
			Bitfield:      "f000",
			PeerChoking:   true,
			AmChoking:     true,
			Seeder:        false,
			DownloadSpeed: 300 * 1024,
			UploadSpeed:   300 * 1024,
		},
	}
	mock.stats = cli.StatsDTO{
		DownloadSpeed:     20 * 1024 * 1024,
		UploadSpeed:       2 * 1024 * 1024,
		ActiveConnections: 14,
		NumActive:         2,
		NumWaiting:        0,
		NumStopped:        1,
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
	m, _ = runCmd(t, m, m.refreshSnapshotCmd())

	cleanup := func() {
		m.Close()
		ts.Close()
	}
	return mock, m, cleanup
}

func TestDetailTabAndViewKindEnums(t *testing.T) {
	defer goleak.VerifyNone(t)

	if detailTabInvalid.IsValid() || detailTabInvalid.String() != "invalid" || detailTabInvalid.Label() != "" {
		t.Fatal("detailTabInvalid did not fail closed")
	}
	if detailTabInvalid.Next().IsValid() || detailTabInvalid.Prev().IsValid() {
		t.Fatal("detailTabInvalid transitions did not fail closed")
	}
	wantTabs := [4]detailTab{detailTabOverview, detailTabFiles, detailTabPeers, detailTabChunks}
	if allDetailTabs() != wantTabs {
		t.Fatalf("allDetailTabs() = %v, want %v", allDetailTabs(), wantTabs)
	}
	if detailTabOverview.Next() != detailTabFiles || detailTabChunks.Next() != detailTabOverview {
		t.Fatal("detailTab.Next() wraparound broken")
	}
	if detailTabOverview.Prev() != detailTabChunks || detailTabFiles.Prev() != detailTabOverview {
		t.Fatal("detailTab.Prev() wraparound broken")
	}
	for _, tab := range wantTabs {
		if !tab.IsValid() || tab.String() == "invalid" || tab.Label() == "" {
			t.Fatalf("detailTab %v metadata incomplete", tab)
		}
	}

	if viewKindInvalid.IsValid() || viewKindInvalid.String() != "invalid" {
		t.Fatal("viewKindInvalid did not fail closed")
	}
	if !viewKindList.IsValid() || viewKindList.String() != "list" || !viewKindDetail.IsValid() || viewKindDetail.String() != "detail" {
		t.Fatal("viewKind metadata mismatch")
	}
}

func TestDetailEnterExitPreservesListStateStaleEpochAndNotFound(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupDetailFixture(t, "", false)
	defer cleanup()

	emptyModel := m
	emptyModel.tasks = nil
	emptyModel.selectedIdx = 0
	emptyModel, cmd := updateModel(t, emptyModel, keySpecial(tea.KeyEnter))
	if cmd != nil || emptyModel.view != viewKindList || emptyModel.statusMsg != "No task selected" {
		t.Fatalf("Enter on empty list failed: view=%v cmd=%v status=%q", emptyModel.view, cmd, emptyModel.statusMsg)
	}

	m, cmd = updateModel(t, m, keyRune('2'))
	m, _ = runCmd(t, m, cmd)
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, _ = updateModel(t, m, keyRune('j'))
	if m.activeTab != statusTabActive || m.selectedID != tuiID2 || !m.isMarked(tuiID1) {
		t.Fatalf("pre-enter list state unexpected: tab=%v id=%q marks=%v", m.activeTab, m.selectedID, m.markedIDs)
	}

	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if m.view != viewKindDetail || m.detail.id != tuiID2 || m.detail.activeTab != detailTabOverview || enterCmd == nil {
		t.Fatalf("Enter detail failed: view=%v id=%q tab=%v cmd=%v", m.view, m.detail.id, m.detail.activeTab, enterCmd)
	}
	enteredEpoch := m.detail.epoch
	m, _ = runCmd(t, m, enterCmd)
	if !m.detail.loaded || !m.detail.peersLoaded || len(m.detail.peers) != 3 {
		t.Fatalf("detail load incomplete: loaded=%v peersLoaded=%v peers=%d", m.detail.loaded, m.detail.peersLoaded, len(m.detail.peers))
	}

	m, _ = updateModel(t, m, detailLoadedMsg{
		epoch: enteredEpoch - 1,
		id:    tuiID2,
		task:  cli.TaskDTO{ID: tuiID2, Name: "stale.iso"},
	})
	if m.detail.task.Name != "archlinux-2026.01-x86_64.iso" {
		t.Fatalf("stale epoch overwrote detail task: %q", m.detail.task.Name)
	}
	m, _ = updateModel(t, m, detailLoadedMsg{
		epoch: enteredEpoch,
		id:    tuiID1,
		err:   &cli.APIError{StatusCode: http.StatusNotFound, Message: "wrong id"},
	})
	if m.detail.notFound || m.errMsg != "" {
		t.Fatalf("wrong ID message modified detail state: notFound=%v err=%q", m.detail.notFound, m.errMsg)
	}

	_, tickCmd := updateModel(t, m, tickMsg(time.Now()))
	if tickCmd == nil {
		t.Fatal("tickMsg in detail view must return batch cmd")
	}
	mock.mu.Lock()
	updatedBT := mock.detailTasks[tuiID2]
	updatedBT.Progress.CompletedLength = 150 * 1024 * 1024
	mock.detailTasks[tuiID2] = updatedBT
	mock.mu.Unlock()

	m, sseCmd := updateModel(t, m, sseRefreshMsg{event: "task_progress_updated"})
	if sseCmd == nil {
		t.Fatal("sseRefreshMsg in detail view must return refreshDetailCmd")
	}
	m, _ = runCmd(t, m, sseCmd)
	if m.detail.task.Progress.CompletedLength != 150*1024*1024 {
		t.Fatalf("sseRefreshMsg did not update detail CompletedLength: %d", m.detail.task.Progress.CompletedLength)
	}

	mock.mu.Lock()
	delete(mock.detailTasks, tuiID2)
	mock.tasks = []cli.TaskDTO{mock.tasks[0]}
	mock.mu.Unlock()
	m, _ = runCmd(t, m, m.refreshDetailCmd())
	if !m.detail.notFound || m.errMsg != "Task not found (Esc to return)" {
		t.Fatalf("404 detail handling wrong: notFound=%v err=%q", m.detail.notFound, m.errMsg)
	}

	mock.mu.Lock()
	mock.detailTasks[tuiID2] = updatedBT
	mock.tasks = []cli.TaskDTO{
		{ID: tuiID1, Protocol: "http", State: "verifying", Name: "ubuntu-24.04-desktop.iso"},
		{ID: tuiID2, Protocol: "bt", State: "active", Name: updatedBT.Name},
	}
	mock.mu.Unlock()

	m, exitCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	if m.view != viewKindList || m.detail.epoch <= enteredEpoch || m.errMsg != "" || exitCmd == nil {
		t.Fatalf("Esc exit failed: view=%v epoch=%d err=%q cmd=%v", m.view, m.detail.epoch, m.errMsg, exitCmd)
	}
	m, _ = runCmd(t, m, exitCmd)
	if m.activeTab != statusTabActive || m.selectedID != tuiID2 || !m.isMarked(tuiID1) {
		t.Fatalf("list state not preserved after Esc: tab=%v id=%q marks=%v", m.activeTab, m.selectedID, m.markedIDs)
	}

	m, enterCmd = updateModel(t, m, keySpecial(tea.KeyKpEnter))
	if m.view != viewKindDetail || enterCmd == nil {
		t.Fatalf("KpEnter failed to enter detail: view=%v cmd=%v", m.view, enterCmd)
	}
	m, exitCmd = updateModel(t, m, keySpecial(tea.KeyBackspace))
	if m.view != viewKindList || exitCmd == nil {
		t.Fatalf("Backspace failed to exit detail: view=%v cmd=%v", m.view, exitCmd)
	}
}

func TestDetailSubTabNavigationAndLazyPeersRefresh(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupDetailFixture(t, "", false)
	defer cleanup()

	t.Run("lazy_peers_fetch_before_initial_load", func(t *testing.T) {
		m, _ = updateModel(t, m, keyRune('j'))
		m, _ = updateModel(t, m, keySpecial(tea.KeyEnter))
		if m.detail.peersLoaded {
			t.Fatal("expected peersLoaded=false before fetch completes")
		}

		var peersCmd tea.Cmd
		m, peersCmd = updateModel(t, m, keyRune('3'))
		if m.detail.activeTab != detailTabPeers || peersCmd == nil {
			t.Fatalf("switch to Peers should trigger lazy refresh: tab=%v cmd=%v", m.detail.activeTab, peersCmd)
		}
		m, _ = runCmd(t, m, peersCmd)
		if !m.detail.peersLoaded || len(m.detail.peers) != 3 {
			t.Fatalf("lazy peers load failed: loaded=%v count=%d", m.detail.peersLoaded, len(m.detail.peers))
		}
	})

	steps := []struct {
		msg  tea.KeyPressMsg
		want detailTab
	}{
		{keyRune('1'), detailTabOverview},
		{keySpecial(tea.KeyTab), detailTabFiles},
		{keySpecial(tea.KeyRight), detailTabPeers},
		{keyRune(']'), detailTabChunks},
		{keyRune('l'), detailTabOverview},
		{keyShiftTab(), detailTabChunks},
		{keySpecial(tea.KeyLeft), detailTabPeers},
		{keyRune('['), detailTabFiles},
		{keyRune('4'), detailTabChunks},
		{keyRune('2'), detailTabFiles},
	}
	for _, st := range steps {
		m, _ = updateModel(t, m, st.msg)
		if m.detail.activeTab != st.want {
			t.Fatalf("key %q: activeTab = %v, want %v", st.msg.String(), m.detail.activeTab, st.want)
		}
	}

	view := m.View().Content
	if !strings.Contains(view, "1:Overview  [2:Files (3)]  3:Peers (3)  4:Chunks") {
		t.Fatalf("detail tab bar mismatch:\n%s", view)
	}

	m, _ = updateModel(t, m, keyRune('h'))
	if m.mode != inputModeHotSwap || m.hotSwapID != tuiID2 || m.detail.activeTab != detailTabFiles {
		t.Fatalf("h key in detail did not open hotswap modal: mode=%v id=%q tab=%v", m.mode, m.hotSwapID, m.detail.activeTab)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyEscape))

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.peersRequests) == 0 {
		t.Fatal("expected at least one GET /peers call")
	}
}

func TestDetailOverviewMetadataVerifyingRatioAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "DetailOverviewSecret999"
	mock, m, cleanup := setupDetailFixture(t, tok, false)
	defer cleanup()

	mock.mu.Lock()
	t1 := mock.detailTasks[tuiID1]
	t1.Dir = "/tmp/" + tok + "/downloads"
	t1.ErrorKind = "http_status"
	t1.ErrorMessage = "forbidden using " + tok
	t1.URIs = []string{
		"https://alice:hunter2@cdn.example.com/file.iso?api_key=" + tok,
		"https://mirror2.example.com/file.iso",
	}
	mock.detailTasks[tuiID1] = t1
	mock.mu.Unlock()

	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)

	view := m.View().Content
	for _, want := range []string{
		"← Esc",
		"ID " + tuiID1,
		"ID:         " + tuiID1,
		"[verifying]",
		"HTTP",
		"80.0 MiB / 100.0 MiB (80.0%)",
		"Verified:",
		"40.0 MiB / 100.0 MiB (40.0%)",
		"[http_status]",
		"URIs (2):",
		"mirror2.example.com/file.iso",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("overview missing %q:\n%s", want, view)
		}
	}
	for _, secret := range []string{tok, "alice:hunter2"} {
		if strings.Contains(view, secret) {
			t.Fatalf("overview leaked secret %q:\n%s", secret, view)
		}
	}

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 80, Height: 16})
	m, _ = updateModel(t, m, keyRune('G'))
	if m.detail.scrollTop <= 0 {
		t.Fatalf("expected G to scroll overview down, scrollTop=%d", m.detail.scrollTop)
	}
	m, _ = updateModel(t, m, keyRune('g'))
	if m.detail.scrollTop != 0 {
		t.Fatalf("expected g to scroll overview to top, scrollTop=%d", m.detail.scrollTop)
	}

	m, exitCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, exitCmd)
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 30})
	m, _ = updateModel(t, m, keyRune('j'))
	m, enterCmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	btView := m.View().Content
	for _, want := range []string{
		"0123456789abcdef0123456789abcdef01234567",
		"Ratio 0.50",
		"Seeders: 3",
		"2026-01-02T11:00:00Z",
	} {
		if !strings.Contains(btView, want) {
			t.Fatalf("BT overview missing %q:\n%s", want, btView)
		}
	}
}

func TestDetailFilesInteractiveTogglePriorityAndGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "FilePatchSecret42"
	mock, m, cleanup := setupDetailFixture(t, tok, false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('j'))
	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	m, _ = updateModel(t, m, keyRune('2'))

	m, _ = updateModel(t, m, keyRune('j'))
	if m.detail.fileIdx != 1 {
		t.Fatalf("fileIdx after j = %d, want 1", m.detail.fileIdx)
	}
	m, _ = updateModel(t, m, keyRune('G'))
	if m.detail.fileIdx != 2 {
		t.Fatalf("fileIdx after G = %d, want 2", m.detail.fileIdx)
	}
	m, _ = updateModel(t, m, keyRune('g'))
	if m.detail.fileIdx != 0 {
		t.Fatalf("fileIdx after g = %d, want 0", m.detail.fileIdx)
	}

	m, patchCmd := updateModel(t, m, keySpecial(tea.KeySpace))
	if !m.detail.busy || patchCmd == nil {
		t.Fatalf("Space should set busy and dispatch patch cmd: busy=%v cmd=%v", m.detail.busy, patchCmd)
	}
	m, busyCmd := updateModel(t, m, keyRune('+'))
	if busyCmd != nil || m.statusMsg != "Updating file..." {
		t.Fatalf("busy guard failed: cmd=%v status=%q", busyCmd, m.statusMsg)
	}
	m, _ = updateModel(t, m, filePatchedMsg{epoch: m.detail.epoch - 1, id: tuiID2, desc: "stale"})
	if !m.detail.busy {
		t.Fatal("stale filePatchedMsg cleared busy")
	}

	m, _ = runCmd(t, m, patchCmd)
	if m.detail.busy || m.detail.task.Files[0].Selected || !strings.Contains(m.statusMsg, "Deselected file #0") {
		t.Fatalf("file deselect completion wrong: busy=%v sel=%v status=%q", m.detail.busy, m.detail.task.Files[0].Selected, m.statusMsg)
	}
	mock.mu.Lock()
	if len(mock.filePatches) == 0 || mock.filePatches[0].Req.Files[0].Index != 0 {
		t.Fatalf("expected 0-based file patch index 0, got %+v", mock.filePatches)
	}
	mock.mu.Unlock()

	m, _ = updateModel(t, m, keyRune('j'))
	m, guardCmd := updateModel(t, m, keySpecial(tea.KeySpace))
	if guardCmd != nil || m.statusMsg != "At least one file must remain selected" {
		t.Fatalf("last-selected guard failed: cmd=%v status=%q", guardCmd, m.statusMsg)
	}

	m = assertFilePriorityCycle(t, m)

	mock.mu.Lock()
	mock.patchFilesErr[tuiID2] = "rejected with " + tok
	mock.mu.Unlock()
	m, errPatchCmd := updateModel(t, m, keyRune('-'))
	m, _ = runCmd(t, m, errPatchCmd)
	if m.detail.busy || m.errMsg == "" || strings.Contains(m.errMsg, tok) {
		t.Fatalf("patch error handling wrong: busy=%v err=%q", m.detail.busy, m.errMsg)
	}

	assertLockedAndNonBTFileGuards(t, mock, m)
}

func assertFilePriorityCycle(t *testing.T, m Model) Model {
	t.Helper()
	m, minCmd := updateModel(t, m, keyRune('-'))
	if minCmd != nil || m.statusMsg != "File priority already at min" {
		t.Fatalf("min priority guard failed: cmd=%v status=%q", minCmd, m.statusMsg)
	}
	for _, tc := range []struct {
		key      rune
		wantPrio int
		wantText string
	}{
		{'+', task.FilePriorityNormal, "norm"},
		{'=', task.FilePriorityHigh, "high"},
		{'+', task.FilePriorityHighest, "max"},
	} {
		var pCmd tea.Cmd
		m, pCmd = updateModel(t, m, keyRune(tc.key))
		m, _ = runCmd(t, m, pCmd)
		if m.detail.task.Files[1].Priority != tc.wantPrio || !strings.Contains(m.statusMsg, tc.wantText) {
			t.Fatalf("priority %q failed: prio=%d status=%q", string(tc.key), m.detail.task.Files[1].Priority, m.statusMsg)
		}
	}
	m, maxCmd := updateModel(t, m, keyRune('+'))
	if maxCmd != nil || m.statusMsg != "File priority already at max" {
		t.Fatalf("max priority guard failed: cmd=%v status=%q", maxCmd, m.statusMsg)
	}
	m, downCmd := updateModel(t, m, keyRune('-'))
	m, _ = runCmd(t, m, downCmd)
	if m.detail.task.Files[1].Priority != task.FilePriorityHigh || !strings.Contains(m.statusMsg, "high") {
		t.Fatalf("priority '-' failed: prio=%d status=%q", m.detail.task.Files[1].Priority, m.statusMsg)
	}
	return m
}

func assertLockedAndNonBTFileGuards(t *testing.T, mock *mockTUIServer, m Model) {
	t.Helper()
	for _, state := range []string{"finalizing", "completed", "removed", "seeding", "verifying"} {
		m.detail.task.State = state
		var lc, pc tea.Cmd
		m, lc = updateModel(t, m, keySpecial(tea.KeySpace))
		want := "Cannot modify files while task is " + state
		if lc != nil || m.statusMsg != want {
			t.Fatalf("locked state %q Space guard failed: cmd=%v status=%q", state, lc, m.statusMsg)
		}
		m, pc = updateModel(t, m, keyRune('+'))
		if pc != nil || m.statusMsg != want {
			t.Fatalf("locked state %q + guard failed: cmd=%v status=%q", state, pc, m.statusMsg)
		}
	}

	m, exitCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, exitCmd)
	m, _ = updateModel(t, m, keyRune('k'))
	mock.mu.Lock()
	httpEditable := mock.detailTasks[tuiID1]
	httpEditable.State = "paused"
	mock.detailTasks[tuiID1] = httpEditable
	mock.mu.Unlock()
	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	m, _ = updateModel(t, m, keyRune('2'))
	m, nonBTCmd := updateModel(t, m, keyRune('+'))
	if nonBTCmd != nil || m.statusMsg != "File priority is only supported for BitTorrent tasks" {
		t.Fatalf("non-BT priority guard failed: cmd=%v status=%q", nonBTCmd, m.statusMsg)
	}
	if !strings.Contains(m.View().Content, "ubuntu-24.04-desktop-amd64.iso") {
		t.Fatalf("files view missing filename:\n%s", m.View().Content)
	}
}

func TestDetailPeersFormattingSortingNonBTAndErrorDegradation(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "PeersSecretCanary555"
	mock, m, cleanup := setupDetailFixture(t, tok, false)
	defer cleanup()

	if got := formatPeerClient("-qB4520-1234567890ab", tok); got != "qBittorrent (qB4520)" {
		t.Fatalf("formatPeerClient qB = %q", got)
	}
	if got := formatPeerClient("%2DTR4050%2Dabcdef", tok); got != "Transmission (TR4050)" {
		t.Fatalf("formatPeerClient percent-encoded TR = %q", got)
	}
	if got := formatPeerClient("-ZZ1234-abcdef", tok); got != "-ZZ1234-" {
		t.Fatalf("formatPeerClient unknown Azureus = %q", got)
	}
	if got := formatPeerClient("CustomClient/"+tok, tok); strings.Contains(got, tok) {
		t.Fatalf("formatPeerClient leaked token: %q", got)
	}
	if got := formatPeerClient("\x01\x02\x03\x04\x05\x06\x07\x08\x09", tok); got != "0102030405060708..." {
		t.Fatalf("formatPeerClient binary hex = %q", got)
	}
	if got := formatPeerClient("", tok); got != "--" {
		t.Fatalf("formatPeerClient empty = %q", got)
	}

	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	m, _ = updateModel(t, m, keyRune('3'))
	if !strings.Contains(m.View().Content, "Peers view is only available for BitTorrent tasks") {
		t.Fatalf("non-BT peers message missing:\n%s", m.View().Content)
	}

	m, exitCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, exitCmd)
	m, _ = updateModel(t, m, keyRune('j'))
	m, enterCmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	m, _ = updateModel(t, m, keyRune('3'))

	view := m.View().Content
	for _, want := range []string{
		"Peers: 3 (Seeders: 1)",
		"[2001:db8::1]:6881",
		"Kakera (KK0100)",
		"100.0%",
		"S-c",
		"198.51.100.10:6889",
		"Transmission (TR4050)",
		"25.0%",
		"-Cc",
		"198.51.100.20:51413",
		"qBittorrent (qB4520)",
		"50.0%",
		"-C-",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("peers view missing %q:\n%s", want, view)
		}
	}

	pos1 := strings.Index(view, "[2001:db8::1]:6881")
	pos2 := strings.Index(view, "198.51.100.10:6889")
	pos3 := strings.Index(view, "198.51.100.20:51413")
	if pos1 >= pos2 || pos2 >= pos3 {
		t.Fatalf("peer sort order wrong: pos1=%d pos2=%d pos3=%d\n%s", pos1, pos2, pos3, view)
	}

	mock.mu.Lock()
	mock.peersErr[tuiID2] = "peer query failed with " + tok
	mock.mu.Unlock()
	m.detail.peers = nil
	m.detail.peersLoaded = false
	m, _ = runCmd(t, m, m.refreshDetailCmd())
	if !m.detail.loaded || m.detail.task.ID != tuiID2 {
		t.Fatalf("task DTO was discarded on peers error")
	}
	errView := m.View().Content
	if !strings.Contains(errView, "Peers unavailable:") || strings.Contains(errView, tok) {
		t.Fatalf("peers error hint missing or leaked token:\n%s", errView)
	}
	m, _ = updateModel(t, m, keyRune('1'))
	if !strings.Contains(m.View().Content, "archlinux-2026.01-x86_64.iso") {
		t.Fatalf("overview broken after peers error:\n%s", m.View().Content)
	}
}

func TestDetailChunksExactDownsampledSegmentsAndFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupDetailFixture(t, "", false)
	defer cleanup()

	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	m, _ = updateModel(t, m, keyRune('4'))

	exactView := m.View().Content
	for _, want := range []string{
		"Pieces: 6 / 16 (37.5%) · Piece Size: 1.0 MiB",
		"█ done  ▓ >=50%  ▒ >0%  ░ missing",
		"0000: ████░░░░█░█░░░░░",
		"Durable Byte Segments (2):",
		"[0 B - 32.0 MiB) (32.0 MiB)",
		"[48.0 MiB - 80.0 MiB) (32.0 MiB)",
	} {
		if !strings.Contains(exactView, want) {
			t.Fatalf("exact chunks view missing %q:\n%s", want, exactView)
		}
	}

	m.detail.task.Progress.Bitfield = "f0a"
	m.detail.task.Progress.NumPieces = 16
	if oddView := m.View().Content; !strings.Contains(oddView, "0000: ████░░░░█░█░░░░░") {
		t.Fatalf("odd/short hex bitfield rendered unexpectedly:\n%s", oddView)
	}

	t.Run("downsampled_8192_pieces_all_four_density_glyphs", func(t *testing.T) {
		const (
			nibbleFull         = "f"
			nibbleThreeQuarter = "e"
			nibbleQuarter      = "8"
			nibbleEmpty        = "0"
			quarterNibbles     = 512
		)
		hugeHex := strings.Repeat(nibbleFull, quarterNibbles) +
			strings.Repeat(nibbleThreeQuarter, quarterNibbles) +
			strings.Repeat(nibbleQuarter, quarterNibbles) +
			strings.Repeat(nibbleEmpty, quarterNibbles)
		m.detail.task.Progress.Bitfield = hugeHex
		m.detail.task.Progress.NumPieces = 8192
		m.detail.task.Progress.Segments = nil
		downView := m.View().Content
		for _, want := range []string{
			"Scale: ~",
			"downsampled from 8192 pieces",
			"█",
			"▓",
			"▒",
			"░",
		} {
			if !strings.Contains(downView, want) {
				t.Fatalf("downsampled chunks view missing %q:\n%s", want, downView)
			}
		}
	})

	m.detail.task.Progress.Bitfield = "zzzz-not-hex!"
	m.detail.task.Progress.NumPieces = 32
	if badView := m.View().Content; !strings.Contains(badView, "No chunk bitfield available yet") {
		t.Fatalf("malformed bitfield did not trigger fallback:\n%s", badView)
	}

	mock.mu.Lock()
	emptyT := mock.detailTasks[tuiID3]
	emptyT.Progress.Bitfield = ""
	emptyT.Progress.NumPieces = 0
	emptyT.Progress.Segments = nil
	mock.detailTasks[tuiID3] = emptyT
	mock.mu.Unlock()
	m.detail.task = emptyT
	emptyView := m.View().Content
	if !strings.Contains(emptyView, "No chunk bitfield available yet") || !strings.Contains(emptyView, "100.0%") {
		t.Fatalf("empty chunks fallback invalid:\n%s", emptyView)
	}
}

func TestDetailScopedActionsModalsAndPurgeReturnToList(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "DetailActionSecret77"
	mock, m, cleanup := setupDetailFixture(t, tok, false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('A'))
	if m.markedCount() != 3 {
		t.Fatalf("expected 3 marked tasks in list, got %d", m.markedCount())
	}
	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)

	m = assertDetailCoreActions(t, mock, m, tok)

	m, purgeRejectCmd := updateModel(t, m, keyRune('X'))
	if purgeRejectCmd != nil || m.mode != inputModeNormal || !strings.Contains(m.statusMsg, "Cannot purge") {
		t.Fatalf("detail X on non-terminal should reject: cmd=%v mode=%v status=%q", purgeRejectCmd, m.mode, m.statusMsg)
	}

	m, exitCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, exitCmd)
	m.selectedIdx = 2
	m.clampSelection()
	m, enterCmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)

	m, _ = updateModel(t, m, keyRune('X'))
	if m.mode != inputModeConfirmDelete || !strings.Contains(m.View().Content, "Purge "+cli.ShortTaskID(tuiID3)+" from history?") {
		t.Fatalf("detail X confirm modal unexpected:\n%s", m.View().Content)
	}
	m, purgeCmd := updateModel(t, m, keyRune('y'))
	m, listRefreshCmd := runCmd(t, m, purgeCmd)
	if m.view != viewKindList || !strings.Contains(m.statusMsg, "Purged "+cli.ShortTaskID(tuiID3)) || listRefreshCmd == nil {
		t.Fatalf("detail purge should return to list preserving statusMsg: view=%v status=%q cmd=%v", m.view, m.statusMsg, listRefreshCmd)
	}
	m, _ = runCmd(t, m, listRefreshCmd)
	if !strings.Contains(m.statusMsg, "Purged "+cli.ShortTaskID(tuiID3)) {
		t.Fatalf("purged statusMsg lost after list refresh: %q", m.statusMsg)
	}

	m, enterCmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	_, qCmd := updateModel(t, m, keyRune('q'))
	if qCmd == nil {
		t.Fatal("expected tea.Quit on q in detail view")
	}
	if _, ok := qCmd().(tea.QuitMsg); !ok {
		t.Fatal("q in detail view did not return tea.QuitMsg")
	}

	assertDetailMockActionLog(t, mock)
}

func assertDetailCoreActions(t *testing.T, mock *mockTUIServer, m Model, tok string) Model {
	t.Helper()
	for _, tc := range []struct {
		key        rune
		wantStatus string
	}{
		{'p', "Paused"},
		{'r', "Resumed"},
		{'v', "Rechecking"},
		{'d', "Deleted"},
	} {
		var cmd, refreshCmd tea.Cmd
		m, cmd = updateModel(t, m, keyRune(tc.key))
		m, refreshCmd = runCmd(t, m, cmd)
		if !strings.Contains(m.statusMsg, tc.wantStatus) || refreshCmd == nil || m.view != viewKindDetail {
			t.Fatalf("detail key %q failed: status=%q refreshCmd=%v view=%v", string(tc.key), m.statusMsg, refreshCmd, m.view)
		}
		m, _ = runCmd(t, m, refreshCmd)
	}

	mock.mu.Lock()
	mock.deleteWarnings = []string{"unlink warning " + tok}
	mock.mu.Unlock()
	m, _ = updateModel(t, m, keyRune('D'))
	if m.mode != inputModeConfirmDelete || !strings.Contains(m.View().Content, "AND files from disk?") {
		t.Fatalf("detail D modal unexpected: mode=%v\n%s", m.mode, m.View().Content)
	}
	m, delCmd := updateModel(t, m, keyRune('y'))
	m, refreshCmd := runCmd(t, m, delCmd)
	if !strings.Contains(m.statusMsg, "warnings:") || strings.Contains(m.statusMsg, tok) || refreshCmd == nil {
		t.Fatalf("detail D completion wrong: status=%q refreshCmd=%v", m.statusMsg, refreshCmd)
	}
	m, _ = runCmd(t, m, refreshCmd)

	m, _ = updateModel(t, m, keyRune('h'))
	m, _ = typeText(t, m, "https://mirror.example.com/fresh.iso")
	m, swapCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd = runCmd(t, m, swapCmd)
	if !strings.Contains(m.statusMsg, "Hot-swapped") || refreshCmd == nil {
		t.Fatalf("detail hotswap failed: status=%q refreshCmd=%v", m.statusMsg, refreshCmd)
	}
	m, _ = runCmd(t, m, refreshCmd)

	m, refCmd := updateModel(t, m, keyRune('R'))
	if refCmd == nil || m.statusMsg != "Refreshing..." {
		t.Fatalf("detail R refresh failed: cmd=%v status=%q", refCmd, m.statusMsg)
	}
	m, _ = runCmd(t, m, refCmd)
	return m
}

func assertDetailMockActionLog(t *testing.T, mock *mockTUIServer) {
	t.Helper()
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if !slices.Equal(mock.pausedIDs, []string{tuiID1}) {
		t.Fatalf("pausedIDs = %v, want only [%s]", mock.pausedIDs, tuiID1)
	}
	if !slices.Equal(mock.resumedIDs, []string{tuiID1}) {
		t.Fatalf("resumedIDs = %v, want only [%s]", mock.resumedIDs, tuiID1)
	}
	if !slices.Equal(mock.recheckedIDs, []string{tuiID1}) {
		t.Fatalf("recheckedIDs = %v, want only [%s]", mock.recheckedIDs, tuiID1)
	}
	if !slices.Equal(mock.deletedFilesIDs, []string{tuiID1}) {
		t.Fatalf("deletedFilesIDs = %v, want only [%s]", mock.deletedFilesIDs, tuiID1)
	}
	if !slices.Equal(mock.purgedIDs, []string{tuiID3}) {
		t.Fatalf("purgedIDs = %v, want only [%s]", mock.purgedIDs, tuiID3)
	}
	if got := mock.hotSwapped[tuiID1]; !slices.Equal(got, []string{"https://mirror.example.com/fresh.iso"}) {
		t.Fatalf("hotSwapped[%s] = %v", tuiID1, got)
	}
}

func TestDetailViewNarrow80x24NoColorAndRedactionAcrossAllSubTabs(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "NarrowSecretToken8024"
	for _, colorEnabled := range []bool{false, true} {
		assertNarrowDetailMode(t, tok, colorEnabled)
	}
}

func assertNarrowDetailMode(t *testing.T, tok string, colorEnabled bool) {
	t.Helper()
	mock, m, cleanup := setupDetailFixture(t, tok, colorEnabled)
	defer cleanup()

	mock.mu.Lock()
	bt := mock.detailTasks[tuiID2]
	bt.Name = "secret-" + tok + "-archive.iso"
	bt.Dir = "/srv/" + tok + "/torrents"
	bt.ErrorKind = "tracker_error"
	bt.ErrorMessage = "tracker failed for " + tok
	bt.URIs = []string{"https://u:p@tracker.example.com/announce?passkey=" + tok}
	bt.Files[0].Path = "/srv/" + tok + "/torrents/very/deep/nested/folder/archlinux-2026.01-x86_64.iso"
	bt.Progress.Segments = []cli.TaskSegmentDTO{{Start: 0, End: 64 * 1024 * 1024}}
	mock.detailTasks[tuiID2] = bt
	mock.peersByID[tuiID2] = append(mock.peersByID[tuiID2], cli.TaskPeerDTO{
		PeerID:        "LeakClient-" + tok,
		IP:            "2001:db8:abcd:ef01::42",
		Port:          51413,
		Bitfield:      "f0f0",
		DownloadSpeed: 999 * 1024 * 1024,
		UploadSpeed:   512 * 1024 * 1024,
	})
	mock.mu.Unlock()

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	listFooter := m.footerHelpText()
	for _, want := range []string{"Enter detail", "v recheck", "D delete+files"} {
		if !strings.Contains(listFooter, want) {
			t.Fatalf("list footer missing %q:\n%s", want, listFooter)
		}
	}
	assertLinesWithinWidth(t, "list footer", listFooter, 78)

	m, _ = updateModel(t, m, keyRune('j'))
	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)

	for _, tab := range allDetailTabs() {
		assertNarrowDetailTab(t, m, tab, tok, colorEnabled)
	}
}

func assertNarrowDetailTab(t *testing.T, m Model, tab detailTab, tok string, colorEnabled bool) {
	t.Helper()
	m.detail.activeTab = tab
	m.detail.scrollTop = 0
	m.clampDetailState()

	detailFooter := m.detailFooterHelpText()
	assertLinesWithinWidth(t, "detail "+tab.String()+" footer", detailFooter, 78)
	if tab == detailTabFiles && !strings.Contains(detailFooter, "Space toggle · +/- priority") {
		t.Fatalf("files detail footer missing edit hints:\n%s", detailFooter)
	}

	raw := m.View().Content
	if !colorEnabled && strings.Contains(raw, "\x1b[") {
		t.Fatalf("NO_COLOR detail tab %s emitted ANSI:\n%q", tab, raw)
	}
	if colorEnabled && !strings.Contains(raw, "\x1b[") {
		t.Fatalf("ColorEnabled=true detail tab %s emitted no ANSI", tab)
	}
	plain := termstyle.StripANSI(raw)
	if strings.Contains(plain, tok) || strings.Contains(plain, "u:p@") {
		t.Fatalf("detail tab %s leaked secret token:\n%s", tab, plain)
	}
	assertLinesWithinWidth(t, "80x24 detail "+tab.String(), plain, 80)
}

func assertLinesWithinWidth(t *testing.T, label, content string, maxCols int) {
	t.Helper()
	for line := range strings.SplitSeq(content, "\n") {
		if cols := utf8.RuneCountInString(line); cols > maxCols {
			t.Fatalf("%s line exceeded %d cols (%d): %q", label, maxCols, cols, line)
		}
	}
}

func TestModelDetailEdgeCasesRaceGuardsRemovedDeleteAndBitfieldOverflow(t *testing.T) {
	defer goleak.VerifyNone(t)

	bf := decodeHexBitfield("f0", math.MaxInt)
	if !bf.valid || !bf.bitAt(0) || !bf.bitAt(3) || bf.bitAt(4) {
		t.Fatalf("decodeHexBitfield(f0, MaxInt) = %+v, unexpected bits", bf)
	}

	const tok = "EdgeGuardSecret9001"
	mock, m, cleanup := setupDetailFixture(t, tok, false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('j'))
	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)

	m.errMsg = "Task not found (Esc to return)"
	m, _ = updateModel(t, m, tasksLoadedMsg{epoch: m.listFilterEpoch, tasks: m.tasks, total: len(m.tasks)})
	if m.errMsg != "Task not found (Esc to return)" {
		t.Fatalf("in-flight tasksLoadedMsg(ok) wiped detail errMsg: %q", m.errMsg)
	}
	m, _ = updateModel(t, m, tasksLoadedMsg{epoch: m.listFilterEpoch, err: errors.New("list transient failure")})
	if m.errMsg != "Task not found (Esc to return)" {
		t.Fatalf("in-flight tasksLoadedMsg(err) overwrote detail errMsg: %q", m.errMsg)
	}
	m.errMsg = ""

	prePatchEpoch := m.detail.epoch
	prePatchTask := m.detail.task
	m, _ = updateModel(t, m, keyRune('2'))
	m, patchCmd := updateModel(t, m, keySpecial(tea.KeySpace))
	if !m.detail.busy || m.detail.epoch <= prePatchEpoch {
		t.Fatalf("expected busy=true and bumped epoch after Space: busy=%v epoch=%d pre=%d", m.detail.busy, m.detail.epoch, prePatchEpoch)
	}
	if _, sseCmd := updateModel(t, m, sseRefreshMsg{event: "task_progress_updated"}); sseCmd != nil {
		t.Fatalf("expected nil SSE refresh cmd while detail.busy=true")
	}
	m, _ = runCmd(t, m, patchCmd)
	if m.detail.busy || m.detail.task.Files[0].Selected {
		t.Fatalf("expected file #0 deselected after patch: busy=%v files=%+v", m.detail.busy, m.detail.task.Files)
	}
	m, _ = updateModel(t, m, detailLoadedMsg{epoch: prePatchEpoch, id: tuiID2, task: prePatchTask})
	if m.detail.task.Files[0].Selected {
		t.Fatalf("stale pre-patch detailLoadedMsg reverted file selection")
	}

	mock.mu.Lock()
	removedTask := mock.detailTasks[tuiID2]
	removedTask.State = "removed"
	mock.detailTasks[tuiID2] = removedTask
	mock.deleteWarningsByID[tuiID2] = []string{"file busy " + tok}
	mock.mu.Unlock()
	m.detail.task.State = "removed"

	m, _ = updateModel(t, m, keyRune('D'))
	if m.mode != inputModeConfirmDelete {
		t.Fatalf("expected confirm modal for Detail D on removed task, got mode=%v", m.mode)
	}
	m, delCmd := updateModel(t, m, keyRune('y'))
	m, nextCmd := runCmd(t, m, delCmd)
	if m.effectiveView() != viewKindList {
		t.Fatalf("expected clean exit to List View after Detail D on removed task, got view=%v", m.effectiveView())
	}
	if !strings.Contains(m.statusMsg, "Deleted (files)") || !strings.Contains(m.statusMsg, "warnings:") || strings.Contains(m.statusMsg, tok) {
		t.Fatalf("unexpected statusMsg after Detail D purge: %q", m.statusMsg)
	}
	if nextCmd == nil {
		t.Fatalf("expected list refresh cmd upon exiting Detail View after purge")
	}
}

func TestLayoutChromeHeightContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	_, m, cleanup := setupDetailFixture(t, "", false)
	defer cleanup()

	width := defaultViewWidth
	m.width = width
	m.height = defaultViewHeight
	pal := buildPalette(false, width)

	countLines := func(s string) int {
		if s == "" {
			return 0
		}
		return strings.Count(s, "\n") + 1
	}

	t.Run("list_chrome_matches_constants", func(t *testing.T) {
		if got := countLines(m.renderHeader(pal)); got != listHeaderBoxLines {
			t.Errorf("renderHeader lines = %d, want %d", got, listHeaderBoxLines)
		}
		limited := m
		limited.stats.EffectiveDownloadLimit = 50 * 1024 * 1024
		limited.stats.EffectiveUploadLimit = 10 * 1024 * 1024
		for _, w := range []int{defaultViewWidth, 80} {
			limited.width = w
			p := buildPalette(false, w)
			if got := countLines(limited.renderHeader(p)); got != listHeaderBoxLines {
				t.Errorf("renderHeader(limits, width=%d) lines = %d, want %d", w, got, listHeaderBoxLines)
			}
		}
		if got := countLines(m.renderTabBar(pal)); got != listTabBarLines {
			t.Errorf("renderTabBar lines = %d, want %d", got, listTabBarLines)
		}
		singleTaskModel := m
		singleTaskModel.tasks = m.tasks[:1]
		singleTaskModel.totalTasks = 1
		if got := countLines(singleTaskModel.renderTable(pal, width)); got != listTableHeaderLines+1 {
			t.Errorf("renderTable(1 task) lines = %d, want %d", got, listTableHeaderLines+1)
		}
		if listFixedChromeLines != listHeaderBoxLines+listTabBarLines+listTableHeaderLines {
			t.Errorf("listFixedChromeLines = %d, mismatch sum", listFixedChromeLines)
		}
	})

	t.Run("detail_and_peers_chrome_match_constants", func(t *testing.T) {
		m, _ = updateModel(t, m, keyRune('j'))
		m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
		m, _ = runCmd(t, m, enterCmd)
		m, peersCmd := updateModel(t, m, keyRune('3'))
		if peersCmd != nil {
			m, _ = runCmd(t, m, peersCmd)
		}

		if got := countLines(m.renderDetailHeader(pal, width)); got != detailHeaderBoxLines {
			t.Errorf("renderDetailHeader lines = %d, want %d", got, detailHeaderBoxLines)
		}
		if got := countLines(m.renderDetailTabBar(pal)); got != detailSubTabBarLines {
			t.Errorf("renderDetailTabBar lines = %d, want %d", got, detailSubTabBarLines)
		}
		if detailFixedChromeLines != detailHeaderBoxLines+detailSubTabBarLines {
			t.Errorf("detailFixedChromeLines = %d, mismatch sum", detailFixedChromeLines)
		}

		singlePeerModel := m
		singlePeerModel.detail.peers = m.detail.peers[:1]
		singlePeerModel.detail.peersErr = ""
		if got := countLines(singlePeerModel.renderDetailPeers(pal, width)); got != peersHeaderRows+1 {
			t.Errorf("renderDetailPeers(1 peer) lines = %d, want %d", got, peersHeaderRows+1)
		}
	})
}
