package tui

import (
	"context"
	jsonv2 "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

type recordedListQuery struct {
	State         string
	Query         string
	Category      string
	Uncategorized bool
	Tags          []string
	Untagged      bool
}

type mockTaxonomyServer struct {
	mu          sync.Mutex
	wantToken   string
	tasks       []cli.TaskDTO
	stats       cli.StatsDTO
	categories  []cli.CategoryDTO
	tags        []cli.TagDTO
	listQueries []recordedListQuery
	catsErrCode int
	tagsErrCode int
	setCatErr   map[string]string
	setTagErr   map[string]string
	catCalls    []string
	tagCalls    []string
}

func newMockTaxonomyServer(t *testing.T, wantToken string) (*mockTaxonomyServer, *httptest.Server) {
	t.Helper()
	m := &mockTaxonomyServer{
		wantToken: wantToken,
		tasks: []cli.TaskDTO{
			{
				ID:       tuiID1,
				Protocol: "http",
				State:    "active",
				Name:     "alpha-movie.mkv",
				Category: "movies",
				Tags:     []string{"4k", "hdr"},
				Dir:      "/downloads/movies",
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
				Name:     "debian-12.iso",
				Category: "linux",
				Tags:     []string{"lts"},
				Dir:      "/downloads/linux",
				Progress: cli.TaskProgressDTO{
					TotalLength:     200 * 1024 * 1024,
					CompletedLength: 20 * 1024 * 1024,
				},
			},
			{
				ID:       tuiID3,
				Protocol: "http",
				State:    "completed",
				Name:     "plain-archive.tar.gz",
				Category: "",
				Tags:     nil,
				Dir:      "/downloads",
				Progress: cli.TaskProgressDTO{
					TotalLength:     50 * 1024 * 1024,
					CompletedLength: 50 * 1024 * 1024,
				},
			},
		},
		stats: cli.StatsDTO{
			DownloadSpeed:     10 * 1024 * 1024,
			UploadSpeed:       256 * 1024,
			ActiveConnections: 4,
			NumActive:         1,
			NumWaiting:        1,
			NumStopped:        1,
			Counts:            map[string]int{"active": 1, "paused": 1, "completed": 1},
		},
		categories: []cli.CategoryDTO{
			{Name: "movies", TaskCount: 1},
			{Name: "linux", TaskCount: 1},
		},
		tags: []cli.TagDTO{
			{Name: "4k", TaskCount: 1},
			{Name: "hdr", TaskCount: 1},
			{Name: "lts", TaskCount: 1},
		},
		setCatErr: make(map[string]string),
		setTagErr: make(map[string]string),
	}
	ts := httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	return m, ts
}

func (m *mockTaxonomyServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if m.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+m.wantToken {
		writeTUIJSON(w, http.StatusUnauthorized, map[string]string{
			"code":    "unauthorized",
			"message": "bad token " + m.wantToken,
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
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/categories":
		m.mu.Lock()
		errCode := m.catsErrCode
		cats := slices.Clone(m.categories)
		m.mu.Unlock()
		if errCode != 0 {
			writeTUIJSON(w, errCode, map[string]string{"code": "error", "message": "categories unavailable"})
			return
		}
		writeTUIJSON(w, http.StatusOK, cli.CategoryListDTO{Items: cats})
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tags":
		m.mu.Lock()
		errCode := m.tagsErrCode
		tags := slices.Clone(m.tags)
		m.mu.Unlock()
		if errCode != 0 {
			writeTUIJSON(w, errCode, map[string]string{"code": "error", "message": "tags unavailable"})
			return
		}
		writeTUIJSON(w, http.StatusOK, cli.TagListDTO{Items: tags})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/") && strings.HasSuffix(r.URL.Path, "/peers"):
		id := extractPathID(r.URL.Path, "/peers")
		writeTUIJSON(w, http.StatusOK, cli.TaskPeersDTO{TaskID: id, Peers: []cli.TaskPeerDTO{}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/"):
		id := strings.TrimPrefix(r.URL.Path, "/kakera/api/v1/tasks/")
		m.mu.Lock()
		var found *cli.TaskDTO
		for i := range m.tasks {
			if m.tasks[i].ID == id {
				cp := m.tasks[i]
				cp.Tags = slices.Clone(m.tasks[i].Tags)
				found = &cp
				break
			}
		}
		m.mu.Unlock()
		if found == nil {
			writeTUIJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "task not found"})
			return
		}
		writeTUIJSON(w, http.StatusOK, found)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/") && strings.HasSuffix(r.URL.Path, "/category"):
		m.handleSetCategory(w, r)
	case (r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodDelete) &&
		strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/") && strings.HasSuffix(r.URL.Path, "/tags"):
		m.handleMutateTags(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mockTaxonomyServer) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rec := parseRecordedListQuery(q)
	allowedStates := parseStateFilterParam(rec.State)

	m.mu.Lock()
	m.listQueries = append(m.listQueries, rec)
	var filtered []cli.TaskDTO
	for _, item := range m.tasks {
		if matchesRecordedQuery(item, rec, allowedStates) {
			cp := item
			cp.Tags = slices.Clone(item.Tags)
			filtered = append(filtered, cp)
		}
	}
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusOK, cli.TaskListDTO{Total: len(filtered), Items: filtered})
}

func parseRecordedListQuery(q url.Values) recordedListQuery {
	var tags []string
	for _, raw := range q["tag"] {
		for _, part := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				tags = append(tags, trimmed)
			}
		}
	}
	return recordedListQuery{
		State:         strings.TrimSpace(q.Get("state")),
		Query:         strings.ToLower(strings.TrimSpace(q.Get("q"))),
		Category:      strings.TrimSpace(q.Get("category")),
		Uncategorized: q.Get("uncategorized") == "true",
		Tags:          tags,
		Untagged:      q.Get("untagged") == "true",
	}
}

func matchesRecordedQuery(item cli.TaskDTO, rec recordedListQuery, allowedStates map[string]struct{}) bool {
	if len(allowedStates) > 0 {
		if _, ok := allowedStates[strings.ToLower(strings.TrimSpace(item.State))]; !ok {
			return false
		}
	}
	if rec.Uncategorized && item.Category != "" {
		return false
	}
	if rec.Category != "" && item.Category != rec.Category {
		return false
	}
	if rec.Untagged && len(item.Tags) > 0 {
		return false
	}
	for _, wantTag := range rec.Tags {
		if !slices.Contains(item.Tags, wantTag) {
			return false
		}
	}
	if rec.Query != "" {
		hay := strings.ToLower(item.Name + " " + item.ID + " " + item.Category + " " + strings.Join(item.Tags, " "))
		if !strings.Contains(hay, rec.Query) {
			return false
		}
	}
	return true
}

func (m *mockTaxonomyServer) handleSetCategory(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/category")
	var req struct {
		Category algebraic.Patch[string] `json:"category"`
	}
	if err := jsonv2.UnmarshalRead(r.Body, &req); err != nil {
		writeTUIJSON(w, http.StatusBadRequest, map[string]string{"code": "bad_request", "message": "invalid JSON"})
		return
	}
	var nextCat string
	switch {
	case req.Category.IsClear():
		nextCat = ""
	case req.Category.IsSet():
		val, _ := req.Category.Get()
		if val == "" {
			writeTUIJSON(w, http.StatusBadRequest, map[string]string{"code": "bad_request", "message": "use null to clear category"})
			return
		}
		nextCat = val
	default:
		writeTUIJSON(w, http.StatusBadRequest, map[string]string{"code": "bad_request", "message": "category is required"})
		return
	}
	m.mu.Lock()
	if errMsg := m.setCatErr[id]; errMsg != "" {
		m.mu.Unlock()
		writeTUIJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "message": errMsg})
		return
	}
	m.catCalls = append(m.catCalls, id+"="+nextCat)
	for i := range m.tasks {
		if m.tasks[i].ID == id {
			m.tasks[i].Category = nextCat
			out := m.tasks[i]
			m.mu.Unlock()
			writeTUIJSON(w, http.StatusOK, out)
			return
		}
	}
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "task not found"})
}

func (m *mockTaxonomyServer) handleMutateTags(w http.ResponseWriter, r *http.Request) {
	id := extractPathID(r.URL.Path, "/tags")
	var req struct {
		Tags []string `json:"tags"`
	}
	_ = jsonv2.UnmarshalRead(r.Body, &req)
	m.mu.Lock()
	if errMsg := m.setTagErr[id]; errMsg != "" {
		m.mu.Unlock()
		writeTUIJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "message": errMsg})
		return
	}
	m.tagCalls = append(m.tagCalls, r.Method+":"+id+"="+strings.Join(req.Tags, ","))
	for i := range m.tasks {
		if m.tasks[i].ID != id {
			continue
		}
		switch r.Method {
		case http.MethodPut:
			m.tasks[i].Tags = slices.Clone(req.Tags)
		case http.MethodPost:
			for _, tg := range req.Tags {
				if !slices.Contains(m.tasks[i].Tags, tg) {
					m.tasks[i].Tags = append(m.tasks[i].Tags, tg)
				}
				if !slices.ContainsFunc(m.tags, func(d cli.TagDTO) bool { return d.Name == tg }) {
					m.tags = append(m.tags, cli.TagDTO{Name: tg, TaskCount: 1})
				}
			}
			slices.Sort(m.tasks[i].Tags)
		case http.MethodDelete:
			var next []string
			for _, existing := range m.tasks[i].Tags {
				if !slices.Contains(req.Tags, existing) {
					next = append(next, existing)
				}
			}
			m.tasks[i].Tags = next
		}
		out := m.tasks[i]
		m.mu.Unlock()
		writeTUIJSON(w, http.StatusOK, out)
		return
	}
	m.mu.Unlock()
	writeTUIJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "task not found"})
}

func setupTaxonomyFixture(t *testing.T, token string, colorEnabled bool) (*mockTaxonomyServer, Model, func()) {
	t.Helper()
	mock, ts := newMockTaxonomyServer(t, token)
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
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 28})
	m, _ = runCmd(t, m, m.refreshSnapshotCmd())
	cleanup := func() {
		m.Close()
		ts.Close()
	}
	return mock, m, cleanup
}

func TestTaxonomyFilterCycleAndLayeredEsc(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupTaxonomyFixture(t, "", false)
	defer cleanup()

	if len(m.categories) != 2 || len(m.tags) != 3 {
		t.Fatalf("initial metadata cache mismatch: cats=%+v tags=%+v", m.categories, m.tags)
	}

	m = assertCategoryFilterCycle(t, m)
	m = assertTagFilterCycle(t, m)
	m = assertLayeredEscClearing(t, m)
	assertEmptyAndVanishedCycleFallback(t, m)

	mock.mu.Lock()
	queries := slices.Clone(mock.listQueries)
	mock.mu.Unlock()
	if !slices.ContainsFunc(queries, func(q recordedListQuery) bool {
		return q.Category == "movies" && slices.Equal(q.Tags, []string{"4k"}) && q.Query == "alpha"
	}) {
		t.Fatalf("expected combined server-side query (movies + 4k + alpha), got %+v", queries)
	}
}

func assertCategoryFilterCycle(t *testing.T, m Model) Model {
	t.Helper()
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	if m.markedCount() != 1 {
		t.Fatalf("expected 1 mark before cycling")
	}
	catSteps := []struct {
		wantUncat bool
		wantCat   string
		wantIDs   []string
		wantBadge string
	}{
		{wantUncat: true, wantCat: "", wantIDs: []string{tuiID3}, wantBadge: "[cat: Uncategorized]"},
		{wantUncat: false, wantCat: "movies", wantIDs: []string{tuiID1}, wantBadge: "[cat: movies]"},
		{wantUncat: false, wantCat: "linux", wantIDs: []string{tuiID2}, wantBadge: "[cat: linux]"},
		{wantUncat: false, wantCat: "", wantIDs: []string{tuiID1, tuiID2, tuiID3}, wantBadge: ""},
	}
	for i, step := range catSteps {
		prevEpoch := m.listFilterEpoch
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, keyRune('c'))
		if m.listFilterEpoch <= prevEpoch || m.markedCount() != 0 {
			t.Fatalf("cat step %d did not bump epoch/clear marks: epoch=%d marks=%d", i, m.listFilterEpoch, m.markedCount())
		}
		if m.categoryFilter.IsUnassigned() != step.wantUncat || m.categoryFilter.Name() != step.wantCat {
			t.Fatalf("cat step %d filter = (uncat=%v, cat=%q), want (%v, %q)", i, m.categoryFilter.IsUnassigned(), m.categoryFilter.Name(), step.wantUncat, step.wantCat)
		}
		m, _ = runCmd(t, m, cmd)
		assertTaskIDs(t, m.tasks, step.wantIDs)
		assertBadgePresence(t, m.View().Content, "[cat:", step.wantBadge)
	}
	return m
}

func assertTagFilterCycle(t *testing.T, m Model) Model {
	t.Helper()
	tagSteps := []struct {
		wantUntag bool
		wantTag   string
		wantIDs   []string
		wantBadge string
	}{
		{wantUntag: true, wantTag: "", wantIDs: []string{tuiID3}, wantBadge: "[tag: Untagged]"},
		{wantUntag: false, wantTag: "4k", wantIDs: []string{tuiID1}, wantBadge: "[tag: #4k]"},
		{wantUntag: false, wantTag: "hdr", wantIDs: []string{tuiID1}, wantBadge: "[tag: #hdr]"},
		{wantUntag: false, wantTag: "lts", wantIDs: []string{tuiID2}, wantBadge: "[tag: #lts]"},
		{wantUntag: false, wantTag: "", wantIDs: []string{tuiID1, tuiID2, tuiID3}, wantBadge: ""},
	}
	for i, step := range tagSteps {
		prevEpoch := m.listFilterEpoch
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, keyRune('t'))
		if m.listFilterEpoch <= prevEpoch {
			t.Fatalf("tag step %d did not bump epoch", i)
		}
		if m.tagFilter.IsUnassigned() != step.wantUntag || m.tagFilter.Name() != step.wantTag {
			t.Fatalf("tag step %d filter = (untag=%v, tag=%q), want (%v, %q)", i, m.tagFilter.IsUnassigned(), m.tagFilter.Name(), step.wantUntag, step.wantTag)
		}
		m, _ = runCmd(t, m, cmd)
		assertTaskIDs(t, m.tasks, step.wantIDs)
		assertBadgePresence(t, m.View().Content, "[tag:", step.wantBadge)
	}
	return m
}

func assertBadgePresence(t *testing.T, view, prefix, wantBadge string) {
	t.Helper()
	if wantBadge != "" && !strings.Contains(view, wantBadge) {
		t.Fatalf("view missing badge %q:\n%s", wantBadge, view)
	}
	if wantBadge == "" && strings.Contains(view, prefix) {
		t.Fatalf("view unexpectedly shows %q badge:\n%s", prefix, view)
	}
}

func assertLayeredEscClearing(t *testing.T, m Model) Model {
	t.Helper()
	for _, r := range []rune{'c', 'c', 't', 't'} {
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, keyRune(r))
		m, _ = runCmd(t, m, cmd)
	}
	m, _ = updateModel(t, m, keyRune('/'))
	var cmd tea.Cmd
	m, cmd = typeText(t, m, "alpha")
	m, _ = runCmd(t, m, cmd)
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, cmd)
	assertTaskIDs(t, m.tasks, []string{tuiID1})

	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	if m.markedCount() != 1 {
		t.Fatalf("expected 1 marked task")
	}

	m, cmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	if cmd != nil || m.markedCount() != 0 || m.filterQuery != "alpha" || m.categoryFilter.Name() != "movies" || m.tagFilter.Name() != "4k" {
		t.Fatalf("1st Esc wrong: cmd=%v marks=%d q=%q cat=%q tag=%q", cmd, m.markedCount(), m.filterQuery, m.categoryFilter.Name(), m.tagFilter.Name())
	}

	m, cmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	if cmd == nil || m.filterQuery != "" || m.categoryFilter.Name() != "movies" || m.tagFilter.Name() != "4k" {
		t.Fatalf("2nd Esc wrong: cmd=%v q=%q cat=%q tag=%q", cmd, m.filterQuery, m.categoryFilter.Name(), m.tagFilter.Name())
	}
	m, _ = runCmd(t, m, cmd)

	epochBefore := m.listFilterEpoch
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	if cmd == nil || m.hasTaxonomyFilter() || m.listFilterEpoch <= epochBefore || m.statusMsg != "Taxonomy filters cleared" {
		t.Fatalf("3rd Esc wrong: cmd=%v hasTax=%v epoch=%d status=%q", cmd, m.hasTaxonomyFilter(), m.listFilterEpoch, m.statusMsg)
	}
	m, _ = runCmd(t, m, cmd)
	assertTaskIDs(t, m.tasks, []string{tuiID1, tuiID2, tuiID3})

	m, cmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	if cmd != nil {
		t.Fatalf("4th Esc should be a no-op")
	}
	return m
}

func assertEmptyAndVanishedCycleFallback(t *testing.T, m Model) {
	t.Helper()
	m.categories = nil
	m.tags = nil
	m, _ = updateModel(t, m, keyRune('c'))
	if !m.categoryFilter.IsUnassigned() {
		t.Fatalf("empty cats 1st c should enter Uncategorized")
	}
	m, _ = updateModel(t, m, keyRune('c'))
	if m.categoryFilter.IsActive() {
		t.Fatalf("empty cats 2nd c should wrap to All")
	}
	m.categoryFilter = namedTaxonomyFilter("vanished")
	m, _ = updateModel(t, m, keyRune('c'))
	if m.categoryFilter.IsActive() {
		t.Fatalf("vanished category did not reset to All")
	}
	var zeroSlot taxonomyFilterSlot
	if zeroSlot.mode.IsValid() || zeroSlot.IsActive() || zeroSlot.IsUnassigned() || zeroSlot.Name() != "" {
		t.Fatalf("zero taxonomyFilterSlot not fail-closed: %+v", zeroSlot)
	}
	inconsistent := taxonomyFilterSlot{mode: taxonomyFilterUnassigned, name: "should-be-ignored"}
	if !inconsistent.IsUnassigned() || inconsistent.Name() != "" {
		t.Fatalf("unassigned slot must never expose Name(): %+v", inconsistent)
	}
}

func TestTaxonomyEpochStaleDropMetadataFallbackAndEmptyMessage(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupTaxonomyFixture(t, "", false)
	defer cleanup()

	staleEpoch := m.listFilterEpoch
	m, cmd := updateModel(t, m, keyRune('c'))
	m, _ = runCmd(t, m, cmd)
	m, cmd = updateModel(t, m, keyRune('c'))
	m, _ = runCmd(t, m, cmd)
	assertTaskIDs(t, m.tasks, []string{tuiID1})

	m, _ = updateModel(t, m, tasksLoadedMsg{
		epoch:            staleEpoch,
		tasks:            []cli.TaskDTO{{ID: tuiID3, Name: "stale.bin"}},
		total:            1,
		categories:       []cli.CategoryDTO{{Name: "stale-cat"}},
		categoriesLoaded: true,
		tags:             []cli.TagDTO{{Name: "stale-tag"}},
		tagsLoaded:       true,
	})
	assertTaskIDs(t, m.tasks, []string{tuiID1})
	if len(m.categories) != 2 || m.categories[0].Name != "movies" {
		t.Fatalf("stale epoch overwrote cached categories: %+v", m.categories)
	}
	if len(m.tags) != 3 || m.tags[0].Name != "4k" {
		t.Fatalf("stale epoch overwrote cached tags: %+v", m.tags)
	}

	mock.mu.Lock()
	mock.catsErrCode = http.StatusNotFound
	mock.tagsErrCode = http.StatusInternalServerError
	mock.mu.Unlock()

	m, _ = runCmd(t, m, m.refreshSnapshotCmd())
	if m.errMsg != "" || len(m.tasks) != 1 || len(m.categories) != 2 || len(m.tags) != 3 {
		t.Fatalf("metadata fallback failed: err=%q tasks=%d cats=%d tags=%d", m.errMsg, len(m.tasks), len(m.categories), len(m.tags))
	}

	m, cmd = updateModel(t, m, keyRune('3'))
	m, _ = runCmd(t, m, cmd)
	view := m.View().Content
	if !strings.Contains(view, "No waiting tasks (cat: movies)") {
		t.Fatalf("expected descriptive empty list message for taxonomy filter:\n%s", view)
	}
}

func TestTaxonomyRowAndDetailRenderingWidthsNoColorAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "TaxonomySecretCanary987"
	for _, colorEnabled := range []bool{false, true} {
		assertTaxonomyRenderingMode(t, tok, colorEnabled)
	}
}

func assertTaxonomyRenderingMode(t *testing.T, tok string, colorEnabled bool) {
	t.Helper()
	mock, m, cleanup := setupTaxonomyFixture(t, tok, colorEnabled)
	defer cleanup()

	mock.mu.Lock()
	mock.tasks = []cli.TaskDTO{
		{
			ID:       tuiID1,
			Protocol: "http",
			State:    "active",
			Name:     "alpha-movie.mkv",
			Category: "movies/4k",
			Tags:     []string{"4k", "hdr", "atmos", "remux", "pt"},
			Dir:      "/downloads/movies",
			Progress: cli.TaskProgressDTO{
				TotalLength:     100 * 1024 * 1024,
				CompletedLength: 50 * 1024 * 1024,
			},
		},
		{
			ID:       tuiID2,
			Protocol: "bt",
			State:    "paused",
			Name:     "secret-" + tok + ".iso",
			Category: "cat-" + tok,
			Tags:     []string{"clean", "tag-" + tok},
			Dir:      "/downloads/secret",
			Progress: cli.TaskProgressDTO{
				TotalLength:     200 * 1024 * 1024,
				CompletedLength: 20 * 1024 * 1024,
			},
		},
		{
			ID:       tuiID3,
			Protocol: "http",
			State:    "completed",
			Name:     "plain.tar.gz",
			Progress: cli.TaskProgressDTO{
				TotalLength:     50 * 1024 * 1024,
				CompletedLength: 50 * 1024 * 1024,
			},
		},
	}
	mock.categories = []cli.CategoryDTO{{Name: "movies/4k"}, {Name: "cat-" + tok}}
	mock.tags = []cli.TagDTO{{Name: "4k"}, {Name: "tag-" + tok}}
	mock.mu.Unlock()

	m, _ = runCmd(t, m, m.refreshSnapshotCmd())

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 130, Height: 30})
	rawWide := m.View().Content
	if !colorEnabled && strings.Contains(rawWide, "\x1b[") {
		t.Fatalf("NO_COLOR wide list emitted ANSI:\n%q", rawWide)
	}
	if colorEnabled && !strings.Contains(rawWide, "\x1b[") {
		t.Fatalf("ColorEnabled=true wide list emitted no ANSI")
	}
	plainWide := termstyle.StripANSI(rawWide)
	for _, want := range []string{"[movies/4k]", "#4k", "#hdr", "#clean", "c/t filter"} {
		if !strings.Contains(plainWide, want) {
			t.Fatalf("wide list view missing %q:\n%s", want, plainWide)
		}
	}
	if strings.Contains(plainWide, tok) {
		t.Fatalf("wide list view leaked secret token:\n%s", plainWide)
	}

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 105, Height: 28})
	medPlain := termstyle.StripANSI(m.View().Content)
	if !strings.Contains(medPlain, "+") {
		t.Fatalf("medium list view expected +N tag overflow indicator:\n%s", medPlain)
	}
	assertLinesWithinWidth(t, "105x28 taxonomy list", medPlain, 105)

	m.filterQuery = "q-" + tok
	m.categoryFilter = namedTaxonomyFilter("cat-" + tok)
	m.tagFilter = namedTaxonomyFilter("tag-" + tok)
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	narrowPlain := termstyle.StripANSI(m.View().Content)
	if strings.Contains(narrowPlain, tok) {
		t.Fatalf("narrow list view leaked secret token:\n%s", narrowPlain)
	}
	for line := range strings.SplitSeq(narrowPlain, "\n") {
		if cols := utf8.RuneCountInString(line); cols > 80 {
			t.Fatalf("80x24 taxonomy list line exceeded 80 cols (%d): %q", cols, line)
		}
	}

	m.filterQuery = ""
	m.categoryFilter.Reset()
	m.tagFilter.Reset()

	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	detailRaw := m.View().Content
	if !colorEnabled && strings.Contains(detailRaw, "\x1b[") {
		t.Fatalf("NO_COLOR detail view emitted ANSI:\n%q", detailRaw)
	}
	detailPlain := termstyle.StripANSI(detailRaw)
	for _, want := range []string{"Category:", "[movies/4k]", "Tags:", "#4k", "#hdr"} {
		if !strings.Contains(detailPlain, want) {
			t.Fatalf("detail overview missing %q:\n%s", want, detailPlain)
		}
	}
	assertLinesWithinWidth(t, "80x24 detail overview taxonomy", detailPlain, 80)

	m, exitCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, exitCmd)
	m, _ = updateModel(t, m, keyRune('j'))
	m, enterCmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	secretDetail := termstyle.StripANSI(m.View().Content)
	if strings.Contains(secretDetail, tok) {
		t.Fatalf("detail overview leaked secret token:\n%s", secretDetail)
	}
	assertLinesWithinWidth(t, "80x24 detail overview redacted", secretDetail, 80)

	m, exitCmd = updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, exitCmd)
	m, _ = updateModel(t, m, keyRune('j'))
	m, enterCmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)
	emptyDetail := termstyle.StripANSI(m.View().Content)
	if !strings.Contains(emptyDetail, "Category:   -") || !strings.Contains(emptyDetail, "Tags:       -") {
		t.Fatalf("uncategorized/untagged detail overview missing '-' placeholders:\n%s", emptyDetail)
	}
}

func assertTaskIDs(t *testing.T, got []cli.TaskDTO, want []string) {
	t.Helper()
	actual := make([]string, len(got))
	for i, item := range got {
		actual[i] = item.ID
	}
	if !slices.Equal(actual, want) {
		t.Fatalf("task IDs = %v, want %v", actual, want)
	}
}

func TestFormatTaskNameWithTaxonomyWidthInvariant(t *testing.T) {
	defer goleak.VerifyNone(t)

	sample := cli.TaskDTO{
		ID:       tuiID1,
		Name:     "very-long-download-filename-2026-edition.mkv",
		Category: "movies/4k-remux",
		Tags:     []string{"4k", "hdr10", "atmos", "pt", "private"},
	}
	for _, colorEnabled := range []bool{false, true} {
		styler := termstyle.NewStyler(colorEnabled)
		for _, w := range []int{0, 4, 8, 11, 15, 16, 22, 28, 42, 60} {
			got := formatTaskNameWithTaxonomy(sample, w, styler, "")
			if !colorEnabled && strings.Contains(got, "\x1b[") {
				t.Fatalf("NO_COLOR emitted ANSI for width %d: %q", w, got)
			}
			if vis := visibleRuneCount(got); vis > w {
				t.Fatalf("width=%d color=%v exceeded maxWidth (%d): %q", w, colorEnabled, vis, termstyle.StripANSI(got))
			}
		}
		for _, w := range []int{0, 2, 4, 12, 24, 66} {
			gotCat := formatDetailCategoryValue(sample.Category, w, styler, "")
			if vis := visibleRuneCount(gotCat); vis > w {
				t.Fatalf("detail category width=%d exceeded (%d): %q", w, vis, termstyle.StripANSI(gotCat))
			}
			gotTags := formatDetailTagsValue(sample.Tags, w, styler, "")
			if vis := visibleRuneCount(gotTags); vis > w {
				t.Fatalf("detail tags width=%d exceeded (%d): %q", w, vis, termstyle.StripANSI(gotTags))
			}
		}
	}
}

func TestTaxonomyEditEnumsAndTagInputParser(t *testing.T) {
	defer goleak.VerifyNone(t)

	if tagEditOpInvalid.IsValid() || tagEditOpInvalid.String() != "invalid" {
		t.Fatal("tagEditOpInvalid did not fail closed")
	}
	for _, tc := range []struct {
		op   tagEditOp
		want string
	}{
		{tagEditOpSet, "set"},
		{tagEditOpAdd, "add"},
		{tagEditOpRemove, "remove"},
	} {
		if !tc.op.IsValid() || tc.op.String() != tc.want {
			t.Fatalf("tagEditOp %v = (valid=%v, str=%q), want %q", tc.op, tc.op.IsValid(), tc.op.String(), tc.want)
		}
	}
	if inputModeInvalid.IsValid() || !inputModeSetCategory.IsValid() || !inputModeEditTags.IsValid() {
		t.Fatal("inputMode validity mismatch for taxonomy modes")
	}

	validCases := []struct {
		raw      string
		wantOp   tagEditOp
		wantTags []string
	}{
		{"", tagEditOpSet, nil},
		{"   ", tagEditOpSet, nil},
		{"hdr, 4k, 4k", tagEditOpSet, []string{"4k", "hdr"}},
		{"+pt, 4k", tagEditOpAdd, []string{"4k", "pt"}},
		{"-hdr, lts", tagEditOpRemove, []string{"hdr", "lts"}},
	}
	for _, tc := range validCases {
		op, tags, err := parseTagEditInput(tc.raw)
		if err != nil || op != tc.wantOp || !slices.Equal(tags, tc.wantTags) {
			t.Fatalf("parseTagEditInput(%q) = (%v, %v, %v), want (%v, %v, nil)", tc.raw, op, tags, err, tc.wantOp, tc.wantTags)
		}
	}
	for _, bad := range []string{"+", "-", "+   ", "-  ", "+a,,b", "a, ,b", strings.Repeat("x", 65)} {
		if op, _, err := parseTagEditInput(bad); err == nil || op.IsValid() {
			t.Fatalf("parseTagEditInput(%q) should fail closed, got op=%v err=%v", bad, op, err)
		}
	}
}

func TestTaxonomySingleAndBatchSetCategory(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupTaxonomyFixture(t, "", false)
	defer cleanup()

	empty := m
	empty.tasks = nil
	empty, _ = updateModel(t, empty, keyRune('C'))
	if empty.mode != inputModeNormal || empty.statusMsg != "No task selected" {
		t.Fatalf("C on empty list failed: mode=%v status=%q", empty.mode, empty.statusMsg)
	}

	m, _ = updateModel(t, m, keyRune('C'))
	if m.mode != inputModeSetCategory || m.taxonomyBatch || !slices.Equal(m.taxonomyTargets, []string{tuiID1}) {
		t.Fatalf("C open state wrong: mode=%v batch=%v targets=%v", m.mode, m.taxonomyBatch, m.taxonomyTargets)
	}
	modalView := m.View().Content
	for _, want := range []string{"Set Category for " + cli.ShortTaskID(tuiID1) + " (current: movies)", "Categories: movies, linux"} {
		if !strings.Contains(modalView, want) {
			t.Fatalf("C modal missing %q:\n%s", want, modalView)
		}
	}
	m, cancelCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	if cancelCmd != nil || m.mode != inputModeNormal || len(m.taxonomyTargets) != 0 {
		t.Fatalf("C Esc cancel failed: cmd=%v mode=%v targets=%v", cancelCmd, m.mode, m.taxonomyTargets)
	}

	m, _ = updateModel(t, m, keyRune('C'))
	m, _ = typeText(t, m, "../escape")
	m, badCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if badCmd != nil || m.errMsg == "" {
		t.Fatalf("invalid category should fail closed: cmd=%v err=%q", badCmd, m.errMsg)
	}

	m, _ = updateModel(t, m, keyRune('C'))
	m, _ = updateModel(t, m, tea.PasteMsg{Content: "linux\r\n"})
	m, cmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd := runCmd(t, m, cmd)
	if !strings.Contains(m.statusMsg, `Set category "linux"`) || refreshCmd == nil {
		t.Fatalf("single set category failed: status=%q cmd=%v", m.statusMsg, refreshCmd)
	}
	m, _ = runCmd(t, m, refreshCmd)
	if m.tasks[0].Category != "linux" {
		t.Fatalf("task 0 category after set = %q, want linux", m.tasks[0].Category)
	}

	m, _ = updateModel(t, m, keyRune('C'))
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd = runCmd(t, m, cmd)
	if !strings.Contains(m.statusMsg, "Cleared category") || refreshCmd == nil {
		t.Fatalf("single clear category failed: status=%q cmd=%v", m.statusMsg, refreshCmd)
	}
	m, _ = runCmd(t, m, refreshCmd)
	if m.tasks[0].Category != "" {
		t.Fatalf("task 0 category after clear = %q, want empty", m.tasks[0].Category)
	}

	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, _ = updateModel(t, m, keyRune('k'))

	m, _ = updateModel(t, m, keyRune('C'))
	if !m.taxonomyBatch || !strings.Contains(m.View().Content, "Set Category for 2 marked task(s)") {
		t.Fatalf("batch C modal wrong:\n%s", m.View().Content)
	}
	m, _ = typeText(t, m, "movies")
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd = runCmd(t, m, cmd)
	if m.markedCount() != 0 || !strings.Contains(m.statusMsg, `Set category "movies" on 2 task(s)`) {
		t.Fatalf("batch set category failed: marks=%d status=%q", m.markedCount(), m.statusMsg)
	}
	m, _ = runCmd(t, m, refreshCmd)

	m, _ = updateModel(t, m, keyRune('k'))
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, _ = updateModel(t, m, keyRune('C'))
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd = runCmd(t, m, cmd)
	if m.markedCount() != 0 || !strings.Contains(m.statusMsg, "Cleared category on 2 task(s)") {
		t.Fatalf("batch clear category failed: marks=%d status=%q", m.markedCount(), m.statusMsg)
	}
	m, _ = runCmd(t, m, refreshCmd)

	mock.mu.Lock()
	gotCalls := slices.Clone(mock.catCalls)
	mock.mu.Unlock()
	wantCalls := []string{
		tuiID1 + "=linux",
		tuiID1 + "=",
		tuiID1 + "=movies",
		tuiID3 + "=movies",
		tuiID1 + "=",
		tuiID3 + "=",
	}
	if !slices.Equal(gotCalls, wantCalls) {
		t.Fatalf("catCalls = %v, want %v", gotCalls, wantCalls)
	}
}

func TestTaxonomySingleAndBatchEditTags(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock, m, cleanup := setupTaxonomyFixture(t, "", false)
	defer cleanup()

	empty := m
	empty.tasks = nil
	empty, _ = updateModel(t, empty, keyRune('T'))
	if empty.mode != inputModeNormal || empty.statusMsg != "No task selected" {
		t.Fatalf("T on empty list failed: mode=%v status=%q", empty.mode, empty.statusMsg)
	}

	m = runSingleTagEdit(t, m, "+newtag, 4k", "Added tags", []string{"4k", "hdr", "newtag"})
	if !slices.ContainsFunc(m.tags, func(d cli.TagDTO) bool { return d.Name == "newtag" }) {
		t.Fatalf("cached tags did not refresh with newtag: %+v", m.tags)
	}
	m = runSingleTagEdit(t, m, "-hdr", "Removed tags", []string{"4k", "newtag"})
	m = runSingleTagEdit(t, m, "alpha, beta", "Updated tags", []string{"alpha", "beta"})
	m = runSingleTagEdit(t, m, "", "Cleared tags", nil)

	m, _ = updateModel(t, m, keyRune('T'))
	m, _ = typeText(t, m, "+")
	m, badCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	if badCmd != nil || m.errMsg == "" {
		t.Fatalf("T '+' should fail closed: cmd=%v err=%q", badCmd, m.errMsg)
	}

	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
	m, _ = updateModel(t, m, keyRune('j'))
	m, _ = updateModel(t, m, keySpecial(tea.KeySpace))

	m, _ = updateModel(t, m, keyRune('T'))
	if !m.taxonomyBatch || !strings.Contains(m.View().Content, "Edit Tags for 2 marked task(s)") {
		t.Fatalf("batch T modal wrong:\n%s", m.View().Content)
	}
	m, _ = updateModel(t, m, tea.PasteMsg{Content: "+batch1, batch2\n"})
	m, cmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd := runCmd(t, m, cmd)
	if m.markedCount() != 0 || !strings.Contains(m.statusMsg, "Added tags on 2 task(s)") {
		t.Fatalf("batch T +add failed: marks=%d status=%q", m.markedCount(), m.statusMsg)
	}
	m, _ = runCmd(t, m, refreshCmd)

	for _, tc := range []struct {
		input      string
		wantStatus string
	}{
		{"-batch2", "Removed tags on 2 task(s)"},
		{"finaltag", "Updated tags on 2 task(s)"},
		{"", "Cleared tags on 2 task(s)"},
	} {
		m, _ = updateModel(t, m, keyRune('k'))
		m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
		m, _ = updateModel(t, m, keyRune('j'))
		m, _ = updateModel(t, m, keySpecial(tea.KeySpace))
		m, _ = updateModel(t, m, keyRune('T'))
		if tc.input != "" {
			m, _ = typeText(t, m, tc.input)
		}
		m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
		m, refreshCmd = runCmd(t, m, cmd)
		if m.markedCount() != 0 || !strings.Contains(m.statusMsg, tc.wantStatus) {
			t.Fatalf("batch T(%q) failed: marks=%d status=%q want=%q", tc.input, m.markedCount(), m.statusMsg, tc.wantStatus)
		}
		m, _ = runCmd(t, m, refreshCmd)
	}

	mock.mu.Lock()
	gotCalls := slices.Clone(mock.tagCalls)
	mock.mu.Unlock()
	wantCalls := []string{
		"POST:" + tuiID1 + "=4k,newtag",
		"DELETE:" + tuiID1 + "=hdr",
		"PUT:" + tuiID1 + "=alpha,beta",
		"PUT:" + tuiID1 + "=",
		"POST:" + tuiID1 + "=batch1,batch2",
		"POST:" + tuiID2 + "=batch1,batch2",
		"DELETE:" + tuiID1 + "=batch2",
		"DELETE:" + tuiID2 + "=batch2",
		"PUT:" + tuiID1 + "=finaltag",
		"PUT:" + tuiID2 + "=finaltag",
		"PUT:" + tuiID1 + "=",
		"PUT:" + tuiID2 + "=",
	}
	if !slices.Equal(gotCalls, wantCalls) {
		t.Fatalf("tagCalls = %v, want %v", gotCalls, wantCalls)
	}
}

func runSingleTagEdit(t *testing.T, m Model, input, wantStatus string, wantTags []string) Model {
	t.Helper()
	m, _ = updateModel(t, m, keyRune('T'))
	if m.mode != inputModeEditTags || m.taxonomyBatch {
		t.Fatalf("T open failed: mode=%v batch=%v", m.mode, m.taxonomyBatch)
	}
	if input != "" {
		m, _ = typeText(t, m, input)
	}
	m, cmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd := runCmd(t, m, cmd)
	if !strings.Contains(m.statusMsg, wantStatus) || refreshCmd == nil {
		t.Fatalf("T(%q) failed: status=%q err=%q cmd=%v", input, m.statusMsg, m.errMsg, refreshCmd)
	}
	m, _ = runCmd(t, m, refreshCmd)
	if !slices.Equal(m.tasks[0].Tags, wantTags) {
		t.Fatalf("task 0 tags after T(%q) = %v, want %v", input, m.tasks[0].Tags, wantTags)
	}
	return m
}

func TestTaxonomyDetailEditIsolationPartialFailuresCancelAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "TaxonomyEditSecret555"
	mock, m, cleanup := setupTaxonomyFixture(t, tok, false)
	defer cleanup()

	m, _ = updateModel(t, m, keyRune('A'))
	if m.markedCount() != 3 {
		t.Fatalf("expected 3 marked tasks")
	}
	m, enterCmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, _ = runCmd(t, m, enterCmd)

	m, _ = updateModel(t, m, keyRune('C'))
	m, _ = typeText(t, m, "linux")
	m, cmd := updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd := runCmd(t, m, cmd)
	m, _ = runCmd(t, m, refreshCmd)
	if m.detail.task.Category != "linux" || m.markedCount() != 3 {
		t.Fatalf("detail C failed or altered list marks: cat=%q marks=%d", m.detail.task.Category, m.markedCount())
	}

	m, _ = updateModel(t, m, keyRune('T'))
	m, _ = typeText(t, m, "+detailtag")
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd = runCmd(t, m, cmd)
	m, _ = runCmd(t, m, refreshCmd)
	if !slices.Contains(m.detail.task.Tags, "detailtag") || m.markedCount() != 3 {
		t.Fatalf("detail T failed or altered list marks: tags=%v marks=%d", m.detail.task.Tags, m.markedCount())
	}

	m.detail.notFound = true
	m, _ = updateModel(t, m, keyRune('C'))
	if m.mode != inputModeNormal || m.statusMsg != "No task selected" {
		t.Fatalf("detail C on notFound should fail closed: mode=%v status=%q", m.mode, m.statusMsg)
	}
	m.detail.notFound = false

	m, exitCmd := updateModel(t, m, keySpecial(tea.KeyEscape))
	m, _ = runCmd(t, m, exitCmd)
	if m.markedCount() != 3 {
		t.Fatalf("list marks not preserved after detail taxonomy edit: %d", m.markedCount())
	}

	mock.mu.Lock()
	mock.setCatErr[tuiID2] = "locked category with " + tok
	mock.mu.Unlock()

	m, _ = updateModel(t, m, keyRune('C'))
	m, _ = typeText(t, m, "movies")
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, refreshCmd = runCmd(t, m, cmd)
	if m.isMarked(tuiID1) || m.isMarked(tuiID3) || !m.isMarked(tuiID2) {
		t.Fatalf("partial batch C marks wrong (want only %s): %v", tuiID2, m.markedIDs)
	}
	if !strings.Contains(m.statusMsg, "2 task(s), 1 failed") || strings.Contains(m.statusMsg, tok) || strings.Contains(m.errMsg, tok) {
		t.Fatalf("partial batch C status/err wrong or leaked: status=%q err=%q", m.statusMsg, m.errMsg)
	}
	m, _ = runCmd(t, m, refreshCmd)

	m, _ = updateModel(t, m, keyRune('C'))
	m, _ = typeText(t, m, "movies")
	m, cmd = updateModel(t, m, keySpecial(tea.KeyEnter))
	m, nextCmd := runCmd(t, m, cmd)
	if nextCmd != nil || m.statusMsg != "" || !strings.Contains(m.errMsg, cli.ShortTaskID(tuiID2)) || strings.Contains(m.errMsg, tok) {
		t.Fatalf("all-failed batch C wrong: nextCmd=%v status=%q err=%q", nextCmd, m.statusMsg, m.errMsg)
	}
	if !m.isMarked(tuiID2) {
		t.Fatalf("failed ID %s must stay marked", tuiID2)
	}

	assertCanceledTaxonomyCmd(t, m.client, tok)

	assertNarrowTaxonomyModals(t, tok)
}

func assertCanceledTaxonomyCmd(t *testing.T, client *cli.APIClient, tok string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	msg := applyTaxonomyCmd(
		func() context.Context { return ctx },
		client,
		tok,
		[]string{tuiID1, tuiID2},
		true,
		"set category",
		"Set category",
		func(context.Context, *cli.APIClient, string) error {
			called = true
			return nil
		},
	)()
	done, ok := msg.(taxonomyActionDoneMsg)
	if !ok || called || len(done.succeeded) != 0 || len(done.failed) != 1 {
		t.Fatalf("canceled taxonomy cmd unexpected: ok=%v called=%v res=%+v", ok, called, done)
	}
}

func assertNarrowTaxonomyModals(t *testing.T, tok string) {
	t.Helper()
	for _, colorEnabled := range []bool{false, true} {
		mock, m, cleanup := setupTaxonomyFixture(t, tok, colorEnabled)
		mock.mu.Lock()
		mock.categories = []cli.CategoryDTO{{Name: "cat-" + tok}, {Name: "movies"}}
		mock.tags = []cli.TagDTO{{Name: "tag-" + tok}, {Name: "4k"}}
		mock.mu.Unlock()
		m, _ = runCmd(t, m, m.refreshSnapshotCmd())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})

		for _, r := range []rune{'C', 'T'} {
			m, _ = updateModel(t, m, keyRune(r))
			m, _ = updateModel(t, m, tea.PasteMsg{Content: strings.Repeat("long-segment-", 6) + tok})
			raw := m.View().Content
			if !colorEnabled && strings.Contains(raw, "\x1b[") {
				t.Fatalf("NO_COLOR modal %q emitted ANSI", string(r))
			}
			plain := termstyle.StripANSI(raw)
			if strings.Contains(plain, tok) {
				t.Fatalf("modal %q leaked secret token:\n%s", string(r), plain)
			}
			assertLinesWithinWidth(t, "80x24 modal "+string(r), plain, 80)
			m, _ = updateModel(t, m, keySpecial(tea.KeyEscape))
		}
		cleanup()
	}
}
