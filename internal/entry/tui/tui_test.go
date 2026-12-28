package tui

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	tuiID1 = "0000000000000001"
	tuiID2 = "0000000000000002"
	tuiID3 = "0000000000000003"
)

type mockFilePatch struct {
	ID  string
	Req cli.PatchTaskFilesRequest
}

type mockTUIServer struct {
	mu                 sync.Mutex
	wantToken          string
	tasks              []cli.TaskDTO
	detailTasks        map[string]cli.TaskDTO
	peersByID          map[string][]cli.TaskPeerDTO
	stats              cli.StatsDTO
	queries            []string
	stateQueries       []string
	detailRequests     []string
	peersRequests      []string
	filePatches        []mockFilePatch
	pausedIDs          []string
	resumedIDs         []string
	recheckedIDs       []string
	deletedIDs         []string
	purgedIDs          []string
	deletedFilesIDs    []string
	deletedQueries     []string
	deleteWarnings     []string
	deleteWarningsByID map[string][]string
	pauseErr           map[string]string
	resumeErr          map[string]string
	recheckErr         map[string]string
	deleteErr          map[string]string
	detailErr          map[string]string
	peersErr           map[string]string
	patchFilesErr      map[string]string
	addedURIs          [][]string
	hotSwapped         map[string][]string
	sseCh              chan string
	sseConnected       chan struct{}
	sseOnce            sync.Once
}

func newMockTUIServer(t *testing.T, wantToken string) (*mockTUIServer, *httptest.Server) {
	t.Helper()
	m := &mockTUIServer{
		wantToken: wantToken,
		tasks: []cli.TaskDTO{
			{
				ID:       tuiID1,
				Protocol: "http",
				State:    "active",
				Name:     "debian-12.iso",
				Progress: cli.TaskProgressDTO{
					TotalLength:     100 * 1024 * 1024,
					CompletedLength: 50 * 1024 * 1024,
				},
				Metrics: cli.TaskMetricsDTO{
					DownloadSpeed: 10 * 1024 * 1024,
					Connections:   4,
				},
			},
			{
				ID:       tuiID2,
				Protocol: "bt",
				State:    "paused",
				Name:     "archlinux.iso",
				Progress: cli.TaskProgressDTO{
					TotalLength:     200 * 1024 * 1024,
					CompletedLength: 20 * 1024 * 1024,
				},
			},
		},
		stats: cli.StatsDTO{
			DownloadSpeed:     10 * 1024 * 1024,
			UploadSpeed:       512 * 1024,
			ActiveConnections: 4,
			NumActive:         1,
			NumWaiting:        1,
			NumStopped:        2,
		},
		detailTasks:        make(map[string]cli.TaskDTO),
		peersByID:          make(map[string][]cli.TaskPeerDTO),
		deleteWarningsByID: make(map[string][]string),
		pauseErr:           make(map[string]string),
		resumeErr:          make(map[string]string),
		recheckErr:         make(map[string]string),
		deleteErr:          make(map[string]string),
		detailErr:          make(map[string]string),
		peersErr:           make(map[string]string),
		patchFilesErr:      make(map[string]string),
		hotSwapped:         make(map[string][]string),
		sseCh:              make(chan string, 4),
		sseConnected:       make(chan struct{}),
	}
	ts := httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	return m, ts
}

func (m *mockTUIServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if m.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+m.wantToken {
		gotToken := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		writeTUIJSON(w, http.StatusUnauthorized, map[string]string{
			"code":    "unauthorized",
			"message": "bad credential " + gotToken + " expected Bearer " + m.wantToken,
		})
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/stats":
		m.mu.Lock()
		st := m.stats
		m.mu.Unlock()
		writeTUIJSON(w, http.StatusOK, st)
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks":
		m.handleListTasks(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/") && strings.HasSuffix(r.URL.Path, "/peers"):
		m.handleGetTaskPeers(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/"):
		m.handleGetTask(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/") && strings.HasSuffix(r.URL.Path, "/files"):
		m.handlePatchTaskFiles(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks":
		m.handleAddTask(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
		m.handlePauseTask(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
		m.handleResumeTask(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/recheck"):
		m.handleRecheckTask(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/hotswap"):
		m.handleHotSwapTask(w, r)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/"):
		m.handleDeleteTask(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/events":
		m.handleSSE(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mockTUIServer) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(r.URL.Query().Get("q"))
	stateParam := strings.TrimSpace(r.URL.Query().Get("state"))
	allowedStates := parseStateFilterParam(stateParam)

	m.mu.Lock()
	m.queries = append(m.queries, q)
	m.stateQueries = append(m.stateQueries, stateParam)
	var filtered []cli.TaskDTO
	for _, item := range m.tasks {
		if len(allowedStates) > 0 {
			if _, ok := allowedStates[strings.ToLower(strings.TrimSpace(item.State))]; !ok {
				continue
			}
		}
		if q == "" || strings.Contains(strings.ToLower(item.Name), q) || strings.Contains(strings.ToLower(item.ID), q) {
			filtered = append(filtered, item)
		}
	}
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusOK, cli.TaskListDTO{Total: len(filtered), Items: filtered})
}

func parseStateFilterParam(raw string) map[string]struct{} {
	if raw == "" {
		return nil
	}
	allowed := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		if s := strings.ToLower(strings.TrimSpace(part)); s != "" {
			allowed[s] = struct{}{}
		}
	}
	return allowed
}

func (m *mockTUIServer) handleAddTask(w http.ResponseWriter, r *http.Request) {
	var req cli.AddTaskRequest
	_ = jsonv2.UnmarshalRead(r.Body, &req)
	created := cli.TaskDTO{ID: tuiID3, Protocol: "http", State: "pending", Name: "new.bin", URIs: req.URIs}
	m.mu.Lock()
	m.addedURIs = append(m.addedURIs, req.URIs)
	m.tasks = append(m.tasks, created)
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusCreated, created)
}

func (m *mockTUIServer) handlePauseTask(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/pause")
	m.mu.Lock()
	errMsg := m.pauseErr[id]
	if errMsg == "" {
		m.pausedIDs = append(m.pausedIDs, id)
	}
	m.mu.Unlock()
	if errMsg != "" {
		writeTUIJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "message": errMsg})
		return
	}
	writeTUIJSON(w, http.StatusOK, cli.StatusResponse{Status: "ok"})
}

func (m *mockTUIServer) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/resume")
	m.mu.Lock()
	errMsg := m.resumeErr[id]
	if errMsg == "" {
		m.resumedIDs = append(m.resumedIDs, id)
	}
	m.mu.Unlock()
	if errMsg != "" {
		writeTUIJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "message": errMsg})
		return
	}
	writeTUIJSON(w, http.StatusOK, cli.StatusResponse{Status: "ok"})
}

func (m *mockTUIServer) handleRecheckTask(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/recheck")
	m.mu.Lock()
	errMsg := m.recheckErr[id]
	if errMsg == "" {
		m.recheckedIDs = append(m.recheckedIDs, id)
	}
	m.mu.Unlock()
	if errMsg != "" {
		writeTUIJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "message": errMsg})
		return
	}
	writeTUIJSON(w, http.StatusOK, cli.StatusResponse{Status: "ok"})
}

func (m *mockTUIServer) handleHotSwapTask(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/hotswap")
	var req cli.HotSwapRequest
	_ = jsonv2.UnmarshalRead(r.Body, &req)
	m.mu.Lock()
	m.hotSwapped[id] = req.URIs
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusOK, cli.TaskDTO{ID: id, Protocol: "http", State: "active", URIs: req.URIs})
}

func (m *mockTUIServer) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/kakera/api/v1/tasks/")
	q := r.URL.Query()
	m.mu.Lock()
	errMsg := m.deleteErr[id]
	if errMsg != "" {
		m.mu.Unlock()
		writeTUIJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "message": errMsg})
		return
	}
	m.deletedIDs = append(m.deletedIDs, id)
	m.deletedQueries = append(m.deletedQueries, r.URL.RawQuery)
	if q.Get("purge") == "true" {
		m.purgedIDs = append(m.purgedIDs, id)
	}
	if q.Get("delete_files") == "true" {
		m.deletedFilesIDs = append(m.deletedFilesIDs, id)
	}
	warnings := append([]string(nil), m.deleteWarnings...)
	warnings = append(warnings, m.deleteWarningsByID[id]...)
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusOK, cli.DeleteTaskResponse{Status: "ok", Warnings: warnings})
}

func (m *mockTUIServer) lookupDetailTaskLocked(id string) (cli.TaskDTO, bool) {
	if dt, ok := m.detailTasks[id]; ok {
		return dt, true
	}
	for _, item := range m.tasks {
		if item.ID == id {
			return item, true
		}
	}
	return cli.TaskDTO{}, false
}

func (m *mockTUIServer) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/kakera/api/v1/tasks/")
	m.mu.Lock()
	m.detailRequests = append(m.detailRequests, id)
	errMsg := m.detailErr[id]
	taskDTO, found := m.lookupDetailTaskLocked(id)
	m.mu.Unlock()
	if errMsg != "" {
		writeTUIJSON(w, http.StatusInternalServerError, map[string]string{"code": "internal", "message": errMsg})
		return
	}
	if !found {
		writeTUIJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "task not found"})
		return
	}
	writeTUIJSON(w, http.StatusOK, taskDTO)
}

func (m *mockTUIServer) handleGetTaskPeers(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/peers")
	m.mu.Lock()
	m.peersRequests = append(m.peersRequests, id)
	errMsg := m.peersErr[id]
	_, found := m.lookupDetailTaskLocked(id)
	peers := append([]cli.TaskPeerDTO(nil), m.peersByID[id]...)
	m.mu.Unlock()
	if errMsg != "" {
		writeTUIJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "peers_error", "message": errMsg})
		return
	}
	if !found {
		writeTUIJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "task not found"})
		return
	}
	if peers == nil {
		peers = []cli.TaskPeerDTO{}
	}
	writeTUIJSON(w, http.StatusOK, cli.TaskPeersDTO{TaskID: id, Peers: peers})
}

func (m *mockTUIServer) handlePatchTaskFiles(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/files")
	var req cli.PatchTaskFilesRequest
	if err := jsonv2.UnmarshalRead(r.Body, &req); err != nil {
		writeTUIJSON(w, http.StatusBadRequest, map[string]string{"code": "bad_request", "message": err.Error()})
		return
	}
	m.mu.Lock()
	m.filePatches = append(m.filePatches, mockFilePatch{ID: id, Req: req})
	errMsg := m.patchFilesErr[id]
	if errMsg != "" {
		m.mu.Unlock()
		writeTUIJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "message": errMsg})
		return
	}
	taskDTO, found := m.lookupDetailTaskLocked(id)
	if !found {
		m.mu.Unlock()
		writeTUIJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "task not found"})
		return
	}
	files := append([]cli.TaskFileDTO(nil), taskDTO.Files...)
	for _, patch := range req.Files {
		for i := range files {
			if files[i].Index != patch.Index {
				continue
			}
			if patch.Selected != nil {
				files[i].Selected = *patch.Selected
			}
			if patch.Priority != nil {
				files[i].Priority = *patch.Priority
			}
		}
	}
	taskDTO.Files = files
	m.detailTasks[id] = taskDTO
	for i := range m.tasks {
		if m.tasks[i].ID == id {
			m.tasks[i].Files = files
		}
	}
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusOK, taskDTO)
}

func (m *mockTUIServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	m.sseOnce.Do(func() { close(m.sseConnected) })
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-m.sseCh:
			if !ok {
				return
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: {\"task_id\":%q}\n\n", ev, tuiID1)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func extractPathID(path, suffix string) string {
	s := strings.TrimPrefix(path, "/kakera/api/v1/tasks/")
	return strings.TrimSuffix(s, suffix)
}

func writeTUIJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = jsonv2.MarshalWrite(w, v)
}

func keyRune(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

func keySpecial(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code}
}

func updateModel(t *testing.T, m Model, msg tea.Msg) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	typed, ok := next.(Model)
	if !ok {
		t.Fatalf("Update returned unexpected model type %T", next)
	}
	return typed, cmd
}

func typeText(t *testing.T, m Model, s string) (Model, tea.Cmd) {
	t.Helper()
	var lastCmd tea.Cmd
	for _, r := range s {
		if r == ' ' {
			m, lastCmd = updateModel(t, m, keySpecial(tea.KeySpace))
			continue
		}
		m, lastCmd = updateModel(t, m, keyRune(r))
	}
	return m, lastCmd
}

func TestModelHeadlessLoadNavigateAndActions(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "tui-secret-token"
	mock, ts := newMockTUIServer(t, tok)
	defer ts.Close()

	m, err := NewModel(Config{
		APIURL:          ts.URL,
		Token:           tok,
		RefreshInterval: 500 * time.Millisecond,
		ColorEnabled:    true,
		HTTPClient:      ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	defer m.Close()

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 30})
	snapMsg := fetchSnapshotCmd(m.ctxFn, m.client, "")()
	m, _ = updateModel(t, m, snapMsg)

	viewStr := termstyle.StripANSI(m.View().Content)
	for _, want := range []string{"Kakera TUI", "10.0 MiB/s", "Active: 1", "SEL  ID", "debian-12.iso", "archlinux.iso", "50.0%"} {
		if !strings.Contains(viewStr, want) {
			t.Fatalf("initial view missing %q:\n%s", want, viewStr)
		}
	}

	m, _ = updateModel(t, m, keyRune('j'))
	if m.selectedIdx != 1 {
		t.Fatalf("selectedIdx after j = %d, want 1", m.selectedIdx)
	}
	m, _ = updateModel(t, m, keyRune('k'))
	if m.selectedIdx != 0 {
		t.Fatalf("selectedIdx after k = %d, want 0", m.selectedIdx)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyDown))
	if m.selectedIdx != 1 {
		t.Fatalf("selectedIdx after KeyDown = %d, want 1", m.selectedIdx)
	}

	m, pauseCmd := updateModel(t, m, keyRune('p'))
	if pauseCmd == nil {
		t.Fatal("expected pause command")
	}
	m, _ = updateModel(t, m, pauseCmd())
	if !strings.Contains(m.statusMsg, "Paused") {
		t.Fatalf("unexpected statusMsg after pause: %q", m.statusMsg)
	}

	m, resumeCmd := updateModel(t, m, keyRune('r'))
	m, _ = updateModel(t, m, resumeCmd())
	if !strings.Contains(m.statusMsg, "Resumed") {
		t.Fatalf("unexpected statusMsg after resume: %q", m.statusMsg)
	}

	m, recheckCmd := updateModel(t, m, keyRune('v'))
	if recheckCmd == nil {
		t.Fatal("expected recheck command")
	}
	m, _ = updateModel(t, m, recheckCmd())
	if !strings.Contains(m.statusMsg, "Rechecking") {
		t.Fatalf("unexpected statusMsg after recheck: %q", m.statusMsg)
	}
	if !strings.Contains(m.View().Content, "v recheck") {
		t.Fatalf("footer missing v recheck hint:\n%s", m.View().Content)
	}

	m, delCmd := updateModel(t, m, keyRune('d'))
	m, _ = updateModel(t, m, delCmd())
	if !strings.Contains(m.statusMsg, "Deleted") {
		t.Fatalf("unexpected statusMsg after delete: %q", m.statusMsg)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.pausedIDs) != 1 || mock.pausedIDs[0] != tuiID2 {
		t.Fatalf("pausedIDs = %v, want [%s]", mock.pausedIDs, tuiID2)
	}
	if len(mock.resumedIDs) != 1 || mock.resumedIDs[0] != tuiID2 {
		t.Fatalf("resumedIDs = %v, want [%s]", mock.resumedIDs, tuiID2)
	}
	if len(mock.recheckedIDs) != 1 || mock.recheckedIDs[0] != tuiID2 {
		t.Fatalf("recheckedIDs = %v, want [%s]", mock.recheckedIDs, tuiID2)
	}
	if len(mock.deletedIDs) != 1 || mock.deletedIDs[0] != tuiID2 {
		t.Fatalf("deletedIDs = %v, want [%s]", mock.deletedIDs, tuiID2)
	}
}

func TestModelHeaderEffectiveLimitsAndWidth(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, ts := newMockTUIServer(t, "")
	defer ts.Close()
	mock.mu.Lock()
	mock.stats.EffectiveDownloadLimit = 20 * 1024 * 1024
	mock.stats.EffectiveUploadLimit = 5 * 1024 * 1024
	mock.mu.Unlock()

	m, err := NewModel(Config{
		APIURL:       ts.URL,
		ColorEnabled: false,
		HTTPClient:   ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	defer m.Close()

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 30})
	m, _ = updateModel(t, m, fetchSnapshotCmd(m.ctxFn, m.client, "")())
	limitView := m.View().Content
	for _, want := range []string{"10.0 MiB/s (lim 20.0 MiB/s)", "512.0 KiB/s (lim 5.0 MiB/s)"} {
		if !strings.Contains(limitView, want) {
			t.Fatalf("header with effective limits missing %q:\n%s", want, limitView)
		}
	}

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	narrowLimitView := m.View().Content
	if !strings.Contains(narrowLimitView, "10.0 MiB/s/20.0 MiB/s") || !strings.Contains(narrowLimitView, "512.0 KiB/s/5.0 MiB/s") {
		t.Fatalf("narrow header missing compact limit display:\n%s", narrowLimitView)
	}
	assertLinesWithinWidth(t, "80x24 header with limits", narrowLimitView, 80)
}

func TestModelHeadlessSearchAddHotSwapAndNoColor(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, ts := newMockTUIServer(t, "")
	defer ts.Close()
	m, err := NewModel(Config{
		APIURL:       ts.URL,
		ColorEnabled: false,
		HTTPClient:   ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	defer m.Close()

	m, _ = updateModel(t, m, fetchSnapshotCmd(m.ctxFn, m.client, "")())

	plainView := m.View().Content
	if strings.Contains(plainView, "\x1b[") {
		t.Fatalf("NO_COLOR view emitted raw ANSI escape sequences:\n%q", plainView)
	}

	m, _ = updateModel(t, m, keyRune('/'))
	m, _ = typeText(t, m, "archx")
	m, _ = updateModel(t, m, keySpecial(tea.KeyBackspace))
	if m.filterQuery != "arch" {
		t.Fatalf("filterQuery = %q, want arch", m.filterQuery)
	}
	m, searchCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if searchCmd == nil {
		t.Fatal("expected search submit refresh cmd")
	}
	m, _ = updateModel(t, m, searchCmd())
	if len(m.tasks) != 1 || m.tasks[0].ID != tuiID2 {
		t.Fatalf("filtered tasks = %+v, want only %s", m.tasks, tuiID2)
	}
	filteredView := m.View().Content
	if !strings.Contains(filteredView, "[filter: arch]") || strings.Contains(filteredView, "\x1b[") {
		t.Fatalf("filtered NO_COLOR view invalid:\n%s", filteredView)
	}

	m, _ = updateModel(t, m, keyRune('a'))
	if m.mode != inputModeAdd {
		t.Fatalf("mode = %v, want inputModeAdd", m.mode)
	}
	if !strings.Contains(m.View().Content, "Add Download URI(s)") {
		t.Fatalf("add modal missing title:\n%s", m.View().Content)
	}
	m, _ = typeText(t, m, "https://example.com/new.bin")
	m, addCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if addCmd == nil {
		t.Fatal("expected addTaskCmd")
	}
	m, _ = updateModel(t, m, addCmd())
	if !strings.Contains(m.statusMsg, "Added") {
		t.Fatalf("unexpected statusMsg after add: %q", m.statusMsg)
	}

	m, _ = updateModel(t, m, keyRune('h'))
	if m.mode != inputModeHotSwap || m.hotSwapID != tuiID2 {
		t.Fatalf("hotswap state mismatch: mode=%v id=%q", m.mode, m.hotSwapID)
	}
	if !strings.Contains(m.View().Content, "Hot-Swap URL") {
		t.Fatalf("hotswap modal missing title:\n%s", m.View().Content)
	}
	m, _ = typeText(t, m, "https://mirror.example.com/archlinux.iso")
	m, swapCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if swapCmd == nil {
		t.Fatal("expected hotSwapTaskCmd")
	}
	m, _ = updateModel(t, m, swapCmd())
	if !strings.Contains(m.statusMsg, "Hot-swapped") {
		t.Fatalf("unexpected statusMsg after hotswap: %q", m.statusMsg)
	}

	_, quitCmd := updateModel(t, m, keyRune('q'))
	if quitCmd == nil {
		t.Fatal("expected tea.Quit command on q")
	}
	if _, isQuit := quitCmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("q command did not return tea.QuitMsg")
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.addedURIs) != 1 || mock.addedURIs[0][0] != "https://example.com/new.bin" {
		t.Fatalf("addedURIs = %v", mock.addedURIs)
	}
	if got := mock.hotSwapped[tuiID2]; len(got) != 1 || got[0] != "https://mirror.example.com/archlinux.iso" {
		t.Fatalf("hotSwapped[%s] = %v", tuiID2, got)
	}
}

func TestModelRedactsTokenInErrorBannerAndConfigValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	const serverTok = "ServerSecretCanary777"
	const clientTok = "ClientWrongCanary888"
	_, ts := newMockTUIServer(t, serverTok)
	defer ts.Close()

	if _, err := NewModel(Config{RefreshInterval: -time.Second}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative refresh err = %v, want ErrInvalidConfig", err)
	}

	m, err := NewModel(Config{
		APIURL:       ts.URL,
		Token:        clientTok,
		ColorEnabled: false,
		HTTPClient:   ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	defer m.Close()

	snapMsg := fetchSnapshotCmd(m.ctxFn, m.client, "")()
	m, _ = updateModel(t, m, snapMsg)
	view := m.View().Content
	if !strings.Contains(view, "Error:") {
		t.Fatalf("expected error banner in view:\n%s", view)
	}
	if strings.Contains(view, serverTok) || strings.Contains(view, clientTok) {
		t.Fatalf("view leaked secret token:\n%s", view)
	}
}

func TestModelModalEscEmptyActionsRefreshAndColorToggle(t *testing.T) {
	defer goleak.VerifyNone(t)

	_, ts := newMockTUIServer(t, "")
	defer ts.Close()

	m, err := NewModel(Config{
		APIURL:       ts.URL,
		ColorEnabled: true,
		HTTPClient:   ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	defer m.Close()

	for _, k := range []rune{'p', 'r', 'd', 'h'} {
		m, _ = updateModel(t, m, keyRune(k))
		if m.statusMsg != "No task selected" {
			t.Fatalf("key %q on empty list: statusMsg = %q", string(k), m.statusMsg)
		}
	}

	if !strings.Contains(m.View().Content, "\x1b[") {
		t.Fatal("expected ANSI sequences when ColorEnabled=true")
	}

	m, rCmd := updateModel(t, m, keyRune('R'))
	if rCmd == nil || m.statusMsg != "Refreshing..." {
		t.Fatalf("manual refresh failed: cmd=%v status=%q", rCmd, m.statusMsg)
	}
	m, _ = updateModel(t, m, rCmd())
	if _, tCmd := updateModel(t, m, tickMsg(time.Now())); tCmd == nil {
		t.Fatal("tickMsg must schedule refresh + next tick")
	}
	if _, sCmd := updateModel(t, m, sseRefreshMsg{event: "task_added"}); sCmd == nil {
		t.Fatal("sseRefreshMsg(task_added) must trigger refresh")
	}
	if _, sCmd := updateModel(t, m, sseRefreshMsg{event: "global_config_changed"}); sCmd == nil {
		t.Fatal("sseRefreshMsg(global_config_changed) must trigger refresh")
	}

	m.filterQuery = "debian"
	m, _ = updateModel(t, m, keyRune('/'))
	m, _ = typeText(t, m, "xyz")
	m, cancelCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	if m.mode != inputModeNormal || m.filterQuery != "debian" || cancelCmd == nil {
		t.Fatalf("search Esc did not restore filter: mode=%v filter=%q cmd=%v", m.mode, m.filterQuery, cancelCmd)
	}

	m, _ = updateModel(t, m, keyRune('a'))
	m, _ = typeText(t, m, "https://example.com/ignored")
	m, _ = updateModel(t, m, keySpecial(tea.KeyEscape))
	if m.mode != inputModeNormal || m.inputBuf != "" {
		t.Fatalf("add Esc did not reset modal: mode=%v buf=%q", m.mode, m.inputBuf)
	}
	m, _ = updateModel(t, m, keyRune('h'))
	m, _ = updateModel(t, m, keySpecial(tea.KeyEscape))
	if m.mode != inputModeNormal || m.hotSwapID != "" {
		t.Fatalf("hotswap Esc did not reset modal: mode=%v id=%q", m.mode, m.hotSwapID)
	}
}

func TestModelPasteMsgInModalsAndNormalMode(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, ts := newMockTUIServer(t, "")
	defer ts.Close()

	m, err := NewModel(Config{
		APIURL:       ts.URL,
		ColorEnabled: false,
		HTTPClient:   ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	defer m.Close()

	m, _ = updateModel(t, m, fetchSnapshotCmd(m.ctxFn, m.client, "")())

	m, cmd := updateModel(t, m, tea.PasteMsg{Content: "https://ignored.example/file.bin"})
	if cmd != nil || m.inputBuf != "" || m.filterQuery != "" {
		t.Fatalf("normal mode should ignore PasteMsg: cmd=%v buf=%q filter=%q", cmd, m.inputBuf, m.filterQuery)
	}

	m, _ = updateModel(t, m, keyRune('/'))
	m, cmd = updateModel(t, m, tea.PasteMsg{Content: "arch\r\n\x00\x1b"})
	if m.filterQuery != "arch" || m.inputBuf != "arch" || cmd == nil {
		t.Fatalf("search PasteMsg failed: filter=%q buf=%q cmd=%v", m.filterQuery, m.inputBuf, cmd)
	}
	m, _ = updateModel(t, m, keySpecial(tea.KeyEnter))

	m, _ = updateModel(t, m, keyRune('a'))
	m, _ = updateModel(t, m, tea.PasteMsg{Content: "https://example.com/pasted.iso\r\n\x07"})
	if m.inputBuf != "https://example.com/pasted.iso" {
		t.Fatalf("add PasteMsg buf = %q", m.inputBuf)
	}
	m, addCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if addCmd == nil {
		t.Fatal("expected addTaskCmd after paste submit")
	}
	m, _ = updateModel(t, m, addCmd())

	m, _ = updateModel(t, m, keyRune('h'))
	m, _ = updateModel(t, m, tea.PasteMsg{Content: "https://mirror.example.com/swapped.iso\n"})
	if m.inputBuf != "https://mirror.example.com/swapped.iso" {
		t.Fatalf("hotswap PasteMsg buf = %q", m.inputBuf)
	}
	_, swapCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if swapCmd == nil {
		t.Fatal("expected hotSwapTaskCmd after paste submit")
	}
	_ = swapCmd()

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.addedURIs) != 1 || mock.addedURIs[0][0] != "https://example.com/pasted.iso" {
		t.Fatalf("addedURIs = %v", mock.addedURIs)
	}
	if got := mock.hotSwapped[tuiID1]; len(got) != 1 || got[0] != "https://mirror.example.com/swapped.iso" {
		t.Fatalf("hotSwapped[%s] = %v", tuiID1, got)
	}
}

func TestRunInterruptChCleanExitAndZeroLeaks(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, ts := newMockTUIServer(t, "")
	defer ts.Close()
	pr, pw := io.Pipe()
	defer func() {
		_ = pw.Close()
		_ = pr.Close()
	}()

	var out bytes.Buffer
	interruptCh := make(chan struct{}, 1)

	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(watchCtx context.Context) error {
			select {
			case <-watchCtx.Done():
				return nil
			case <-mock.sseConnected:
				mock.sseCh <- "task_state_changed"
			case <-time.After(2 * time.Second):
			}
			interruptCh <- struct{}{}
			_ = pw.Close()
			return nil
		}); err != nil {
			return err
		}
		return Run(ctx, Config{
			APIURL:          ts.URL,
			RefreshInterval: 200 * time.Millisecond,
			ColorEnabled:    false,
			Input:           pr,
			Output:          &out,
			InterruptCh:     interruptCh,
			HTTPClient:      ts.Client(),
		})
	})
	if err != nil {
		t.Fatalf("Run returned unexpected error on interrupt: %v", err)
	}
}

func TestModelConfirmDeleteWithFiles(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "TuiDelSecret999"
	mock, ts := newMockTUIServer(t, tok)
	defer ts.Close()

	m, err := NewModel(Config{
		APIURL:       ts.URL,
		Token:        tok,
		ColorEnabled: false,
		HTTPClient:   ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewModel: %v", err)
	}
	defer m.Close()

	m, _ = updateModel(t, m, keyRune('D'))
	if m.mode != inputModeNormal || m.statusMsg != "No task selected" {
		t.Fatalf("D on empty list: mode=%v status=%q", m.mode, m.statusMsg)
	}

	m, _ = updateModel(t, m, fetchSnapshotCmd(m.ctxFn, m.client, "")())
	m, _ = updateModel(t, m, keyRune('D'))
	if m.mode != inputModeConfirmDelete || m.confirm.singleDisplayID != tuiID1 {
		t.Fatalf("expected confirm delete modal for %s, got mode=%v id=%q", tuiID1, m.mode, m.confirm.singleDisplayID)
	}
	if !strings.Contains(m.View().Content, "AND files from disk?") || !strings.Contains(m.View().Content, "D delete+files") {
		t.Fatalf("confirm delete view missing prompt/footer:\n%s", m.View().Content)
	}

	m, cmd := updateModel(t, m, keyRune('n'))
	if cmd != nil || m.mode != inputModeNormal || m.statusMsg != "Delete canceled" {
		t.Fatalf("cancel with n failed: cmd=%v mode=%v status=%q", cmd, m.mode, m.statusMsg)
	}
	m, _ = updateModel(t, m, keyRune('D'))
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	if cmd != nil || m.mode != inputModeNormal {
		t.Fatalf("cancel with Esc failed: cmd=%v mode=%v", cmd, m.mode)
	}

	mock.mu.Lock()
	mock.deleteWarnings = []string{"permission denied " + tok}
	mock.mu.Unlock()
	m, _ = updateModel(t, m, keyRune('D'))
	m, delCmd := updateModel(t, m, keyRune('y'))
	if delCmd == nil || m.mode != inputModeNormal {
		t.Fatalf("confirm with y failed: cmd=%v mode=%v", delCmd, m.mode)
	}
	m, refreshCmd := updateModel(t, m, delCmd())
	if refreshCmd == nil {
		t.Fatal("expected refreshCmd after delete action")
	}
	if !strings.Contains(m.statusMsg, "warnings:") || strings.Contains(m.statusMsg, tok) || m.errMsg != "" {
		t.Fatalf("expected redacted warnings in statusMsg with empty errMsg, got status=%q err=%q", m.statusMsg, m.errMsg)
	}
	m, _ = updateModel(t, m, refreshCmd())
	if !strings.Contains(m.statusMsg, "warnings:") || strings.Contains(m.statusMsg, tok) {
		t.Fatalf("warnings lost or unredacted after refresh: status=%q", m.statusMsg)
	}
	if view := m.View().Content; !strings.Contains(view, "warnings:") || strings.Contains(view, tok) {
		t.Fatalf("warnings missing or unredacted in view after refresh:\n%s", view)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.deletedQueries) != 1 || mock.deletedQueries[0] != "delete_files=true" {
		t.Fatalf("deletedQueries = %v, want [delete_files=true]", mock.deletedQueries)
	}
}
