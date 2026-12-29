package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

type fakeAutomationStore struct {
	mu          sync.Mutex
	sawDeadline time.Time
	calls       int

	watchStatusResp WatchStatusDTO
	watchStatusErr  error

	scanResp       WatchScanResultDTO
	scanErr        error
	lastScanID     string
	watchHistResp  WatchHistoryPageDTO
	watchHistErr   error
	lastWatchQuery WatchHistoryQuery

	feedsResp          []RSSFeedDTO
	feedsErr           error
	createFeedResp     RSSFeedDTO
	createFeedErr      error
	lastCreateFeedReq  CreateRSSFeedRequest
	getFeedResp        RSSFeedDTO
	getFeedErr         error
	lastGetFeedID      string
	patchFeedResp      RSSFeedDTO
	patchFeedErr       error
	lastPatchFeedID    string
	lastPatchFeedReq   PatchRSSFeedRequest
	deleteFeedErr      error
	lastDeleteFeedID   string
	refreshFeedResp    RSSRefreshSummaryDTO
	refreshFeedErr     error
	lastRefreshFeedID  string
	refreshAllResp     RSSRefreshAllDTO
	refreshAllErr      error
	rulesResp          []RSSRuleDTO
	rulesErr           error
	createRuleResp     RSSRuleDTO
	createRuleErr      error
	lastCreateRuleReq  CreateRSSRuleRequest
	getRuleResp        RSSRuleDTO
	getRuleErr         error
	lastGetRuleID      string
	patchRuleResp      RSSRuleDTO
	patchRuleErr       error
	lastPatchRuleID    string
	lastPatchRuleReq   PatchRSSRuleRequest
	deleteRuleErr      error
	lastDeleteRuleID   string
	testRuleResp       TestRSSRuleResponse
	testRuleErr        error
	lastTestRuleReq    TestRSSRuleRequest
	resetEpisodesResp  ResetRSSEpisodesResponse
	resetEpisodesErr   error
	lastResetEpisodeID string
	itemsResp          RSSItemsPageDTO
	itemsErr           error
	lastItemsQuery     RSSItemsQuery

	relocateStatusResp    RelocateStatusDTO
	relocateStatusErr     error
	relocateReconcileResp RelocateReconcileResultDTO
	relocateReconcileErr  error
	lastRelocateReconcile RelocateReconcileRequest
	relocateTestResp      RelocateTestResultDTO
	relocateTestErr       error
	lastRelocateTest      RelocateTestRequest
	relocateHistResp      RelocateHistoryPageDTO
	relocateHistErr       error
	lastRelocateHistQuery RelocateHistoryQuery
}

func (s *fakeAutomationStore) recordCtx(ctx context.Context) {
	s.calls++
	if dl, ok := ctx.Deadline(); ok {
		s.sawDeadline = dl
	}
}

func (s *fakeAutomationStore) GetWatchStatus(ctx context.Context) (WatchStatusDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	return s.watchStatusResp, s.watchStatusErr
}

func (s *fakeAutomationStore) ScanWatch(ctx context.Context, watchID string) (WatchScanResultDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastScanID = watchID
	return s.scanResp, s.scanErr
}

func (s *fakeAutomationStore) ListWatchHistory(ctx context.Context, query WatchHistoryQuery) (WatchHistoryPageDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastWatchQuery = query
	return s.watchHistResp, s.watchHistErr
}

func (s *fakeAutomationStore) ListRSSFeeds(ctx context.Context) ([]RSSFeedDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	return s.feedsResp, s.feedsErr
}

func (s *fakeAutomationStore) CreateRSSFeed(ctx context.Context, req CreateRSSFeedRequest) (RSSFeedDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastCreateFeedReq = req
	return s.createFeedResp, s.createFeedErr
}

func (s *fakeAutomationStore) GetRSSFeed(ctx context.Context, id string) (RSSFeedDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastGetFeedID = id
	return s.getFeedResp, s.getFeedErr
}

func (s *fakeAutomationStore) PatchRSSFeed(ctx context.Context, id string, req PatchRSSFeedRequest) (RSSFeedDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastPatchFeedID = id
	s.lastPatchFeedReq = req
	return s.patchFeedResp, s.patchFeedErr
}

func (s *fakeAutomationStore) DeleteRSSFeed(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastDeleteFeedID = id
	return s.deleteFeedErr
}

func (s *fakeAutomationStore) RefreshRSSFeed(ctx context.Context, id string) (RSSRefreshSummaryDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastRefreshFeedID = id
	return s.refreshFeedResp, s.refreshFeedErr
}

func (s *fakeAutomationStore) RefreshAllRSSFeeds(ctx context.Context) (RSSRefreshAllDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	return s.refreshAllResp, s.refreshAllErr
}

func (s *fakeAutomationStore) ListRSSRules(ctx context.Context) ([]RSSRuleDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	return s.rulesResp, s.rulesErr
}

func (s *fakeAutomationStore) CreateRSSRule(ctx context.Context, req CreateRSSRuleRequest) (RSSRuleDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastCreateRuleReq = req
	return s.createRuleResp, s.createRuleErr
}

func (s *fakeAutomationStore) GetRSSRule(ctx context.Context, id string) (RSSRuleDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastGetRuleID = id
	return s.getRuleResp, s.getRuleErr
}

func (s *fakeAutomationStore) PatchRSSRule(ctx context.Context, id string, req PatchRSSRuleRequest) (RSSRuleDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastPatchRuleID = id
	s.lastPatchRuleReq = req
	return s.patchRuleResp, s.patchRuleErr
}

func (s *fakeAutomationStore) DeleteRSSRule(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastDeleteRuleID = id
	return s.deleteRuleErr
}

func (s *fakeAutomationStore) TestRSSRule(ctx context.Context, req TestRSSRuleRequest) (TestRSSRuleResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastTestRuleReq = req
	return s.testRuleResp, s.testRuleErr
}

func (s *fakeAutomationStore) ResetRSSRuleEpisodes(ctx context.Context, id string) (ResetRSSEpisodesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastResetEpisodeID = id
	return s.resetEpisodesResp, s.resetEpisodesErr
}

func (s *fakeAutomationStore) ListRSSItems(ctx context.Context, query RSSItemsQuery) (RSSItemsPageDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastItemsQuery = query
	return s.itemsResp, s.itemsErr
}

func (s *fakeAutomationStore) GetRelocateStatus(ctx context.Context) (RelocateStatusDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	return s.relocateStatusResp, s.relocateStatusErr
}

func (s *fakeAutomationStore) ReconcileRelocate(ctx context.Context, req RelocateReconcileRequest) (RelocateReconcileResultDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastRelocateReconcile = req
	return s.relocateReconcileResp, s.relocateReconcileErr
}

func (s *fakeAutomationStore) TestRelocateRule(ctx context.Context, req RelocateTestRequest) (RelocateTestResultDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastRelocateTest = req
	return s.relocateTestResp, s.relocateTestErr
}

func (s *fakeAutomationStore) ListRelocateHistory(ctx context.Context, query RelocateHistoryQuery) (RelocateHistoryPageDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCtx(ctx)
	s.lastRelocateHistQuery = query
	return s.relocateHistResp, s.relocateHistErr
}

type automationRouteCase struct {
	method string
	target string
	body   string
}

func allAutomationRoutes() []automationRouteCase {
	return []automationRouteCase{
		{http.MethodGet, "/kakera/api/v1/watch/status", ""},
		{http.MethodPost, "/kakera/api/v1/watch/scan", `{}`},
		{http.MethodGet, "/kakera/api/v1/watch/history", ""},
		{http.MethodGet, "/kakera/api/v1/rss/feeds", ""},
		{http.MethodPost, "/kakera/api/v1/rss/feeds", `{"name":"PT","url":"https://pt.example/rss"}`},
		{http.MethodGet, "/kakera/api/v1/rss/feeds/feed-1", ""},
		{http.MethodPatch, "/kakera/api/v1/rss/feeds/feed-1", `{"enabled":false}`},
		{http.MethodDelete, "/kakera/api/v1/rss/feeds/feed-1", ""},
		{http.MethodPost, "/kakera/api/v1/rss/feeds/feed-1/refresh", ""},
		{http.MethodPost, "/kakera/api/v1/rss/refresh", ""},
		{http.MethodGet, "/kakera/api/v1/rss/rules", ""},
		{http.MethodPost, "/kakera/api/v1/rss/rules", `{"name":"Anime"}`},
		{http.MethodGet, "/kakera/api/v1/rss/rules/rule-1", ""},
		{http.MethodPatch, "/kakera/api/v1/rss/rules/rule-1", `{"enabled":false}`},
		{http.MethodDelete, "/kakera/api/v1/rss/rules/rule-1", ""},
		{http.MethodPost, "/kakera/api/v1/rss/rules/test", `{"rule_id":"rule-1","feed_id":"feed-1"}`},
		{http.MethodDelete, "/kakera/api/v1/rss/rules/rule-1/episodes", ""},
		{http.MethodGet, "/kakera/api/v1/rss/items", ""},
		{http.MethodGet, "/kakera/api/v1/relocate/status", ""},
		{http.MethodPost, "/kakera/api/v1/relocate/reconcile", `{}`},
		{http.MethodPost, "/kakera/api/v1/relocate/test", `{"rule_id":"rule-1"}`},
		{http.MethodGet, "/kakera/api/v1/relocate/history", ""},
	}
}

func newAutomationTestHandler(t *testing.T, cfg Config) *Handler {
	t.Helper()
	h, err := newHandlerWithBackend(cfg, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	t.Cleanup(func() { _ = h.Shutdown(context.Background()) })
	return h
}

func assertAPIErrorResp(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	var apiErr APIError
	mustDecodeJSON(t, rec.Body.Bytes(), &apiErr)
	if apiErr.Code != wantCode {
		t.Fatalf("error code = %q, want %q (body=%s)", apiErr.Code, wantCode, rec.Body.String())
	}
}

func TestHandler_AutomationAuthAndNotConfigured(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newAutomationTestHandler(t, Config{Secret: secret.New("auto-secret")})
	routes := allAutomationRoutes()
	if len(routes) != 22 {
		t.Fatalf("expected 22 automation routes, got %d", len(routes))
	}

	bearer := map[string]string{"Authorization": "Bearer auto-secret"}
	legacyHdr := map[string]string{"X-Kakera-Token": "auto-secret"}
	wrongHdr := map[string]string{"Authorization": "Bearer wrong-secret"}

	for _, tc := range routes {
		assertAPIErrorResp(t, doAPIReq(t, h, tc.method, tc.target, tc.body, nil), http.StatusUnauthorized, CodeUnauthorized)
		assertAPIErrorResp(t, doAPIReq(t, h, tc.method, tc.target, tc.body, wrongHdr), http.StatusUnauthorized, CodeUnauthorized)
		assertAPIErrorResp(t, doAPIReq(t, h, tc.method, tc.target, tc.body, legacyHdr), http.StatusUnauthorized, CodeUnauthorized)
		assertAPIErrorResp(t, doAPIReq(t, h, tc.method, tc.target, tc.body, bearer), http.StatusNotImplemented, CodeNotConfigured)
	}
}

func TestHandler_WatchEndpoints(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{}
	h := newAutomationTestHandler(t, Config{
		AutomationStore: store,
		MaxBodyBytes:    256,
	})

	store.watchStatusResp = WatchStatusDTO{
		Enabled:      true,
		WatchEnabled: true,
		PollInterval: "10s",
		SettleDelay:  "2s",
		Dirs: []WatchDirStatusDTO{{
			ID:        "inbox",
			Path:      "/watch/inbox",
			Enabled:   true,
			LastError: "failed https://u:pw99@pt.example/x?passkey=PK99",
		}},
	}
	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/watch/status", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET watch/status = (%d, %q)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"tags":[]`) || !strings.Contains(body, `"patterns":[]`) {
		t.Fatalf("expected non-nil empty slices in watch/status: %s", body)
	}
	if strings.Contains(body, "pw99") || strings.Contains(body, "PK99") {
		t.Fatalf("watch/status leaked secret in last_error: %s", body)
	}

	store.watchStatusResp = WatchStatusDTO{}
	emptyStatus := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/watch/status", "", nil)
	if emptyStatus.Code != http.StatusOK || !strings.Contains(emptyStatus.Body.String(), `"dirs":[]`) {
		t.Fatalf("nil dirs watch/status = (%d, %q)", emptyStatus.Code, emptyStatus.Body.String())
	}

	store.scanResp = WatchScanResultDTO{
		DirsScanned: 1,
		Errors:      []string{"bad url https://pt.example/dl?rsskey=RSSSECRET"},
	}
	for _, scanBody := range []string{"", "   ", "{}", `{"watch_id":"inbox"}`} {
		r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/watch/scan", scanBody, nil)
		if r.Code != http.StatusOK {
			t.Fatalf("POST watch/scan (%q) = (%d, %q)", scanBody, r.Code, r.Body.String())
		}
		if !strings.Contains(r.Body.String(), `"task_ids":[]`) || strings.Contains(r.Body.String(), "RSSSECRET") {
			t.Fatalf("unexpected scan response: %s", r.Body.String())
		}
	}
	if store.lastScanID != "inbox" {
		t.Fatalf("lastScanID = %q, want inbox", store.lastScanID)
	}

	nilBodyReq := httptest.NewRequest(http.MethodPost, "/kakera/api/v1/watch/scan", nil)
	nilBodyRec := httptest.NewRecorder()
	h.ServeHTTP(nilBodyRec, nilBodyReq)
	if nilBodyRec.Code != http.StatusOK || store.lastScanID != "" {
		t.Fatalf("nil body scan = (%d, id=%q)", nilBodyRec.Code, store.lastScanID)
	}

	badScans := []string{
		`[]`,
		`{"extra":1}`,
		`{"watch_id":"inbox"} trailing`,
		`{"watch_id":" inbox "}`,
		`{"watch_id":"in\nbox"}`,
		`{"watch_id":"../escape"}`,
		`{"watch_id":"` + strings.Repeat("a", 300) + `"}`,
	}
	prevCalls := store.calls
	for _, bad := range badScans {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/watch/scan", bad, nil), http.StatusBadRequest, CodeBadRequest)
	}
	if store.calls != prevCalls {
		t.Fatalf("invalid watch/scan bodies called store %d times", store.calls-prevCalls)
	}

	store.scanErr = fmt.Errorf("%w: unknown watch dir", ErrNotFound)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/watch/scan", `{"watch_id":"missing"}`, nil), http.StatusNotFound, CodeNotFound)
	store.scanErr = nil
}

func TestHandler_WatchHistoryQueryAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{
		watchHistResp: WatchHistoryPageDTO{
			Total: 1,
			Items: []WatchHistoryItemDTO{{
				ID:           7,
				WatchID:      "inbox",
				RelPath:      "a.torrent",
				Kind:         "torrent",
				Status:       "error",
				ErrorMessage: "fetch https://pt.example/t?dlkey=DLSECRET",
				ProcessedAt:  "2026-12-25T10:00:00Z",
			}},
		},
	}
	h := newAutomationTestHandler(t, Config{AutomationStore: store})

	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/watch/history", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET watch/history = (%d, %q)", rec.Code, rec.Body.String())
	}
	if store.lastWatchQuery != (WatchHistoryQuery{Limit: 50, Offset: 0}) {
		t.Fatalf("default watch query = %+v", store.lastWatchQuery)
	}
	if !strings.Contains(rec.Body.String(), `"task_ids":[]`) || strings.Contains(rec.Body.String(), "DLSECRET") {
		t.Fatalf("unexpected watch history response: %s", rec.Body.String())
	}
	var page WatchHistoryPageDTO
	mustDecodeJSON(t, rec.Body.Bytes(), &page)
	if page.Limit != 50 || page.Offset != 0 || page.Total != 1 {
		t.Fatalf("page metadata mismatch: %+v", page)
	}

	for _, status := range []string{"enqueued", "duplicate", "partial", "error", ""} {
		target := "/kakera/api/v1/watch/history?watch_id=inbox&status=" + status + "&limit=25&offset=10"
		r := doAPIReq(t, h, http.MethodGet, target, "", nil)
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s = (%d, %q)", target, r.Code, r.Body.String())
		}
		if store.lastWatchQuery.Status != status || store.lastWatchQuery.Limit != 25 || store.lastWatchQuery.Offset != 10 {
			t.Fatalf("parsed watch query mismatch: %+v", store.lastWatchQuery)
		}
	}

	store.watchHistResp = WatchHistoryPageDTO{}
	emptyRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/watch/history?watch_id=&status=&limit=&offset=", "", nil)
	if emptyRec.Code != http.StatusOK || !strings.Contains(emptyRec.Body.String(), `"items":[]`) {
		t.Fatalf("empty watch history = (%d, %q)", emptyRec.Code, emptyRec.Body.String())
	}

	badQueries := []string{
		"/kakera/api/v1/watch/history?limit=0",
		"/kakera/api/v1/watch/history?limit=501",
		"/kakera/api/v1/watch/history?limit=-1",
		"/kakera/api/v1/watch/history?limit=abc",
		"/kakera/api/v1/watch/history?limit=%2010",
		"/kakera/api/v1/watch/history?offset=-1",
		"/kakera/api/v1/watch/history?offset=abc",
		"/kakera/api/v1/watch/history?status=bogus",
		"/kakera/api/v1/watch/history?unknown=1",
		"/kakera/api/v1/watch/history?limit=10&limit=20",
		"/kakera/api/v1/watch/history?watch_id=%20bad",
		"/kakera/api/v1/watch/history?watch_id=bad%0Aid",
		"/kakera/api/v1/watch/history?watch_id=a%2Fb",
		"/kakera/api/v1/watch/history?status=%zz",
	}
	prevCalls := store.calls
	for _, target := range badQueries {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, target, "", nil), http.StatusBadRequest, CodeBadRequest)
	}
	if store.calls != prevCalls {
		t.Fatalf("invalid watch history queries invoked store %d times", store.calls-prevCalls)
	}
}

func TestHandler_RSSFeedEndpointsCRUDAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{}
	h := newAutomationTestHandler(t, Config{
		AutomationStore: store,
		MaxBodyBytes:    1024,
	})

	listEmpty := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/feeds", "", nil)
	if listEmpty.Code != http.StatusOK || listEmpty.Body.String() != `{"items":[]}` {
		t.Fatalf("empty GET /kakera/api/v1/rss/feeds = (%d, %q)", listEmpty.Code, listEmpty.Body.String())
	}

	rawFeed := RSSFeedDTO{
		ID:        "feed-1",
		Name:      "Private Tracker",
		URL:       "https://alice:urlpass@pt.example/rss.php?passkey=PK111&rsskey=RK222&dlkey=DK333",
		Enabled:   true,
		HasCookie: true,
		Headers: map[string]string{
			"Authorization": "Bearer secret-bearer-val",
			"Cookie":        "uid=1; pass=secret-cookie-val",
			"X-Api-Key":     "secret-api-key-val",
			"Referer":       "https://pt.example/browse?passkey=REFPK",
			"X-Client":      "Kakera",
		},
		LastError: "HTTP 403 for https://pt.example/rss?rsskey=ERRRK Cookie: uid=1; pass=ERRCK",
		CreatedAt: "2026-12-25T10:00:00Z",
		UpdatedAt: "2026-12-25T10:00:00Z",
	}
	store.feedsResp = []RSSFeedDTO{rawFeed}
	listPop := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/feeds", "", nil)
	if listPop.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/rss/feeds = (%d, %q)", listPop.Code, listPop.Body.String())
	}
	listStr := listPop.Body.String()
	for _, secretVal := range []string{"urlpass", "PK111", "RK222", "DK333", "secret-bearer-val", "secret-cookie-val", "secret-api-key-val", "REFPK", "ERRRK", "ERRCK"} {
		if strings.Contains(listStr, secretVal) {
			t.Fatalf("GET /kakera/api/v1/rss/feeds leaked %q in %s", secretVal, listStr)
		}
	}
	if !strings.Contains(listStr, `"has_cookie":true`) || !strings.Contains(listStr, `"default_tags":[]`) || !strings.Contains(listStr, `"X-Client":"Kakera"`) {
		t.Fatalf("unexpected feed list JSON: %s", listStr)
	}

	store.createFeedResp = RSSFeedDTO{ID: "feed-1", Name: "PT", URL: "https://pt.example/rss?rsskey=TOPSECRET", Enabled: true, HasCookie: true}
	createBody := `{"name":"PT","url":"https://pt.example/rss?rsskey=TOPSECRET","poll_interval":"10m","cookie":"uid=1; pass=p","headers":{"X-Custom":"v"},"default_category":"anime","default_tags":["1080p"]}`
	createdRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/feeds", createBody, nil)
	if createdRec.Code != http.StatusCreated || strings.Contains(createdRec.Body.String(), "TOPSECRET") || !strings.Contains(createdRec.Body.String(), `"headers":{}`) {
		t.Fatalf("POST /kakera/api/v1/rss/feeds = (%d, %q)", createdRec.Code, createdRec.Body.String())
	}
	if store.lastCreateFeedReq.Enabled != nil || store.lastCreateFeedReq.PollInterval != "10m" {
		t.Fatalf("unexpected create feed request: %+v", store.lastCreateFeedReq)
	}

	store.getFeedResp = rawFeed
	wantDL := time.Now().Add(time.Hour).Truncate(time.Second)
	reqCtx, cancel := context.WithDeadline(context.Background(), wantDL)
	defer cancel()
	getReq := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/kakera/api/v1/rss/feeds/feed-1", nil)
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK || store.lastGetFeedID != "feed-1" || !store.sawDeadline.Equal(wantDL) {
		t.Fatalf("GET feed-1 = (%d, id=%q, dl=%v)", getRec.Code, store.lastGetFeedID, store.sawDeadline)
	}
}

func TestHandler_RSSFeedPatchDeleteAndRefresh(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{
		patchFeedResp: RSSFeedDTO{ID: "feed-1", Name: "Renamed", URL: "https://pt.example/rss", Enabled: false},
	}
	h := newAutomationTestHandler(t, Config{AutomationStore: store})

	patchRec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/rss/feeds/feed-1", `{"name":"Renamed","enabled":false,"clear_cookie":true,"clear_headers":true}`, nil)
	if patchRec.Code != http.StatusOK || store.lastPatchFeedID != "feed-1" ||
		!store.lastPatchFeedReq.ClearCookie || !store.lastPatchFeedReq.ClearHeaders ||
		store.lastPatchFeedReq.Cookie != nil || store.lastPatchFeedReq.Headers != nil {
		t.Fatalf("PATCH feed-1 = (%d, req=%+v)", patchRec.Code, store.lastPatchFeedReq)
	}

	// Partial PATCH omitting secrets or passing headers:null keeps secret pointers nil.
	patchPreserve := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/rss/feeds/feed-1", `{"poll_interval":"0s","default_category":"","headers":null}`, nil)
	if patchPreserve.Code != http.StatusOK || store.lastPatchFeedReq.Cookie != nil || store.lastPatchFeedReq.Headers != nil {
		t.Fatalf("PATCH preserve secrets = (%d, req=%+v)", patchPreserve.Code, store.lastPatchFeedReq)
	}

	// Explicit empty headers object passes a non-nil empty map pointer.
	patchEmptyHdrs := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/rss/feeds/feed-1", `{"headers":{}}`, nil)
	if patchEmptyHdrs.Code != http.StatusOK || store.lastPatchFeedReq.Headers == nil || len(*store.lastPatchFeedReq.Headers) != 0 {
		t.Fatalf("PATCH empty headers = (%d, req=%+v)", patchEmptyHdrs.Code, store.lastPatchFeedReq)
	}

	delRec := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/rss/feeds/feed-1", "", nil)
	if delRec.Code != http.StatusOK || delRec.Body.String() != `{"status":"ok"}` || store.lastDeleteFeedID != "feed-1" {
		t.Fatalf("DELETE feed-1 = (%d, %q)", delRec.Code, delRec.Body.String())
	}

	store.refreshFeedResp = RSSRefreshSummaryDTO{FeedID: "feed-1", Error: "failed https://pt.example/r?passkey=REFRPK"}
	refOne := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/feeds/feed-1/refresh", "", nil)
	if refOne.Code != http.StatusOK || !strings.Contains(refOne.Body.String(), `"task_ids":[]`) || strings.Contains(refOne.Body.String(), "REFRPK") {
		t.Fatalf("POST refresh feed-1 = (%d, %q)", refOne.Code, refOne.Body.String())
	}

	store.refreshAllResp = RSSRefreshAllDTO{
		FeedsTotal: 1,
		Results:    []RSSRefreshSummaryDTO{{FeedID: "feed-1", Error: "timeout https://pt.example/r?dlkey=ALLDK"}},
	}
	refAll := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/refresh", `{}`, nil)
	if refAll.Code != http.StatusOK || !strings.Contains(refAll.Body.String(), `"task_ids":[]`) || strings.Contains(refAll.Body.String(), "ALLDK") {
		t.Fatalf("POST refresh all = (%d, %q)", refAll.Code, refAll.Body.String())
	}
	store.refreshAllResp = RSSRefreshAllDTO{}
	refAllEmpty := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/refresh", "", nil)
	if refAllEmpty.Code != http.StatusOK || !strings.Contains(refAllEmpty.Body.String(), `"results":[]`) {
		t.Fatalf("POST refresh all empty = (%d, %q)", refAllEmpty.Code, refAllEmpty.Body.String())
	}
}

func TestHandler_RSSFeedValidationAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{}
	h := newAutomationTestHandler(t, Config{
		AutomationStore: store,
		MaxBodyBytes:    512,
	})

	badCreates := []struct {
		name   string
		body   string
		secret string
	}{
		{"empty", "", ""},
		{"array", `[]`, ""},
		{"unknown_field", `{"name":"PT","url":"https://pt.example/rss","extra":1}`, ""},
		{"dup_key", `{"name":"PT","name":"PT2","url":"https://pt.example/rss"}`, ""},
		{"malformed_secret", `{"name":"PT","cookie":"SUPERSECRETCOOKIE", bad`, "SUPERSECRETCOOKIE"},
		{"oversized", `{"name":"PT","url":"https://pt.example/` + strings.Repeat("a", 600) + `"}`, ""},
		{"missing_name", `{"url":"https://pt.example/rss"}`, ""},
		{"padded_name", `{"name":" PT ","url":"https://pt.example/rss"}`, ""},
		{"missing_url", `{"name":"PT"}`, ""},
		{"file_scheme_secret", `{"name":"PT","url":"file:///etc/passwd?passkey=FILEPK"}`, "FILEPK"},
		{"missing_host", `{"name":"PT","url":"https://"}`, ""},
		{"port_only_host", `{"name":"PT","url":"https://:8080/rss"}`, ""},
		{"bad_interval", `{"name":"PT","url":"https://pt.example/rss","poll_interval":"soon"}`, ""},
		{"neg_interval", `{"name":"PT","url":"https://pt.example/rss","poll_interval":"-5m"}`, ""},
		{"padded_interval", `{"name":"PT","url":"https://pt.example/rss","poll_interval":" 5m "}`, ""},
		{"ctrl_cookie", `{"name":"PT","url":"https://pt.example/rss","cookie":"SECRETCK\n"}`, "SECRETCK"},
		{"bad_header_name", `{"name":"PT","url":"https://pt.example/rss","headers":{"Bad Header":"v"}}`, ""},
		{"ctrl_header_val", `{"name":"PT","url":"https://pt.example/rss","headers":{"X-A":"SECRETHDR\r\n"}}`, "SECRETHDR"},
		{"ctrl_ua", `{"name":"PT","url":"https://pt.example/rss","user_agent":"ua\n"}`, ""},
		{"bad_category", `{"name":"PT","url":"https://pt.example/rss","default_category":"../bad"}`, ""},
		{"bad_tag", `{"name":"PT","url":"https://pt.example/rss","default_tags":["bad tag\n"]}`, ""},
	}
	for _, tc := range badCreates {
		var hdr map[string]string
		if tc.body == "" {
			hdr = map[string]string{"Content-Type": "application/json"}
		}
		rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/feeds", tc.body, hdr)
		assertAPIErrorResp(t, rec, http.StatusBadRequest, CodeBadRequest)
		if tc.secret != "" && strings.Contains(rec.Body.String(), tc.secret) {
			t.Errorf("create feed %s leaked secret %q in %s", tc.name, tc.secret, rec.Body.String())
		}
	}

	badPatches := []string{
		`{}`,
		`{"headers":null}`,
		`{"extra":true}`,
		`{"cookie":"a=1","clear_cookie":true}`,
		`{"cookie":""}`,
		`{"cookie":"   "}`,
		`{"cookie":"PATCHCK\n"}`,
		`{"headers":{"X-A":"1"},"clear_headers":true}`,
		`{"headers":{},"clear_headers":true}`,
		`{"url":"ftp://example.com/rss"}`,
		`{"poll_interval":"-1m"}`,
	}
	for _, body := range badPatches {
		rec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/rss/feeds/feed-1", body, nil)
		assertAPIErrorResp(t, rec, http.StatusBadRequest, CodeBadRequest)
		if strings.Contains(rec.Body.String(), "PATCHCK") {
			t.Errorf("patch feed leaked cookie in %s", rec.Body.String())
		}
	}

	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/feeds/feed-1/refresh", `{"extra":1}`, nil), http.StatusBadRequest, CodeBadRequest)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/refresh", `{"extra":1}`, nil), http.StatusBadRequest, CodeBadRequest)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/feeds/%20bad", "", nil), http.StatusBadRequest, CodeBadRequest)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/feeds/a%2Fb", "", nil), http.StatusBadRequest, CodeBadRequest)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/feeds/%2e%2e", "", nil), http.StatusBadRequest, CodeBadRequest)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/rss/feeds/bad%0Aid", "", nil), http.StatusBadRequest, CodeBadRequest)

	if store.calls != 0 {
		t.Fatalf("validation failures invoked store %d times, want 0", store.calls)
	}

	// Oversized tag arrays (> task.MaxTagsPerTask) must be rejected on feed create & patch.
	hDefault := newAutomationTestHandler(t, Config{AutomationStore: store})
	tooManyTagsJSON := buildTagArrayJSON(task.MaxTagsPerTask + 1)
	recTooManyFeedCreate := doAPIReq(t, hDefault, http.MethodPost, "/kakera/api/v1/rss/feeds",
		`{"name":"PT","url":"https://pt.example/rss","default_tags":`+tooManyTagsJSON+`}`, nil)
	assertAPIErrorResp(t, recTooManyFeedCreate, http.StatusBadRequest, CodeBadRequest)
	if !strings.Contains(recTooManyFeedCreate.Body.String(), "maximum of 64 tags") {
		t.Fatalf("expected max tags error on feed create, got %s", recTooManyFeedCreate.Body.String())
	}
	recTooManyFeedPatch := doAPIReq(t, hDefault, http.MethodPatch, "/kakera/api/v1/rss/feeds/feed-1",
		`{"default_tags":`+tooManyTagsJSON+`}`, nil)
	assertAPIErrorResp(t, recTooManyFeedPatch, http.StatusBadRequest, CodeBadRequest)
	if !strings.Contains(recTooManyFeedPatch.Body.String(), "maximum of 64 tags") {
		t.Fatalf("expected max tags error on feed patch, got %s", recTooManyFeedPatch.Body.String())
	}
	if store.calls != 0 {
		t.Fatalf("oversized tag arrays invoked store %d times, want 0", store.calls)
	}

	// Conflict (409), NotFound (404), and secret redaction on store errors.
	store.createFeedErr = fmt.Errorf("%w: duplicate feed https://pt.example/rss?rsskey=CONFLICTRK", ErrConflict)
	confRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/feeds", `{"name":"PT","url":"https://pt.example/rss"}`, nil)
	assertAPIErrorResp(t, confRec, http.StatusConflict, CodeConflict)
	if strings.Contains(confRec.Body.String(), "CONFLICTRK") {
		t.Fatalf("409 response leaked rsskey: %s", confRec.Body.String())
	}

	store.getFeedErr = fmt.Errorf("%w: feed missing", ErrNotFound)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/feeds/missing", "", nil), http.StatusNotFound, CodeNotFound)

	store.deleteFeedErr = fmt.Errorf("%w: feed missing", engine.ErrNotFound)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/rss/feeds/missing", "", nil), http.StatusNotFound, CodeNotFound)

	store.refreshFeedErr = fmt.Errorf("%w: GET https://u:p123@pt.example/r?passkey=PKERR Cookie: uid=1; pass=CKERR", engine.ErrRemoteTransient)
	remRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/feeds/feed-1/refresh", "", nil)
	assertAPIErrorResp(t, remRec, http.StatusServiceUnavailable, CodeRemoteTransient)
	for _, leak := range []string{"p123", "PKERR", "CKERR"} {
		if strings.Contains(remRec.Body.String(), leak) {
			t.Fatalf("error response leaked %q in %s", leak, remRec.Body.String())
		}
	}
}

func TestHandler_RSSRuleEndpointsAndDryRunTest(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{}
	h := newAutomationTestHandler(t, Config{AutomationStore: store})

	listEmpty := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/rules", "", nil)
	if listEmpty.Code != http.StatusOK || listEmpty.Body.String() != `{"items":[]}` {
		t.Fatalf("empty GET /kakera/api/v1/rss/rules = (%d, %q)", listEmpty.Code, listEmpty.Body.String())
	}

	store.createRuleResp = RSSRuleDTO{ID: "rule-1", Name: "Anime 1080p", Enabled: true, Priority: 100, StopOnMatch: true}
	createRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/rules",
		`{"name":"Anime 1080p","include_regex":"1080p","exclude_regex":"CAM","min_size_bytes":100,"max_size_bytes":500,"smart_episode":true,"category":"anime","tags":["hd"]}`, nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/rss/rules = (%d, %q)", createRec.Code, createRec.Body.String())
	}
	if !strings.Contains(createRec.Body.String(), `"feed_ids":[]`) || !strings.Contains(createRec.Body.String(), `"match_fields":[]`) || !strings.Contains(createRec.Body.String(), `"tags":[]`) {
		t.Fatalf("expected non-nil slices on RSSRuleDTO: %s", createRec.Body.String())
	}

	store.getRuleResp = store.createRuleResp
	getRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/rules/rule-1", "", nil)
	if getRec.Code != http.StatusOK || store.lastGetRuleID != "rule-1" {
		t.Fatalf("GET /kakera/api/v1/rss/rules/rule-1 = (%d, id=%q)", getRec.Code, store.lastGetRuleID)
	}

	store.patchRuleResp = RSSRuleDTO{ID: "rule-1", Name: "Anime 4K", Priority: 10}
	patchRec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/rss/rules/rule-1", `{"name":"Anime 4K","priority":10,"include_regex":"2160p"}`, nil)
	if patchRec.Code != http.StatusOK || store.lastPatchRuleID != "rule-1" || store.lastPatchRuleReq.Priority == nil || *store.lastPatchRuleReq.Priority != 10 {
		t.Fatalf("PATCH /kakera/api/v1/rss/rules/rule-1 = (%d, req=%+v)", patchRec.Code, store.lastPatchRuleReq)
	}

	// Verify POST /kakera/api/v1/rss/rules/test has zero route ambiguity with /kakera/api/v1/rss/rules/{id}.
	store.testRuleResp = TestRSSRuleResponse{
		RuleID:       "rule-1",
		FeedID:       "feed-1",
		TotalItems:   1,
		MatchedItems: 1,
		Items: []TestRSSRuleItemDTO{{
			Title:               "Show S01E02 1080p",
			DownloadURLRedacted: "https://pt.example/dl?passkey=TESTPK&dlkey=TESTDK",
			SizeBytes:           2048,
			Matched:             true,
			MatchedRuleID:       "rule-1",
			Reason:              "matched https://pt.example/x?rsskey=TESTRK",
		}},
	}
	testByID := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/rules/test", `{"rule_id":"rule-1","feed_id":"feed-1"}`, nil)
	if testByID.Code != http.StatusOK {
		t.Fatalf("POST /kakera/api/v1/rss/rules/test (by id) = (%d, %q)", testByID.Code, testByID.Body.String())
	}
	testStr := testByID.Body.String()
	if !strings.Contains(testStr, `"episode_keys":[]`) || !strings.Contains(testStr, `"tags":[]`) {
		t.Fatalf("expected non-nil empty slices in test response: %s", testStr)
	}
	for _, leak := range []string{"TESTPK", "TESTDK", "TESTRK"} {
		if strings.Contains(testStr, leak) {
			t.Fatalf("test rule response leaked %q in %s", leak, testStr)
		}
	}

	// Draft rule without name + sample_items must be accepted.
	store.testRuleResp = TestRSSRuleResponse{}
	testDraft := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/rules/test",
		`{"rule":{"include_regex":"S\\d+E\\d+","smart_episode":true},"sample_items":[{"title":"Show S01E01 1080p","size_bytes":1024}]}`, nil)
	if testDraft.Code != http.StatusOK || !strings.Contains(testDraft.Body.String(), `"items":[]`) {
		t.Fatalf("POST /kakera/api/v1/rss/rules/test (draft) = (%d, %q)", testDraft.Code, testDraft.Body.String())
	}

	store.resetEpisodesResp = ResetRSSEpisodesResponse{Deleted: 4}
	resetRec := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/rss/rules/rule-1/episodes", "", nil)
	if resetRec.Code != http.StatusOK || store.lastResetEpisodeID != "rule-1" {
		t.Fatalf("DELETE episodes = (%d, %q)", resetRec.Code, resetRec.Body.String())
	}
	var resetResp ResetRSSEpisodesResponse
	mustDecodeJSON(t, resetRec.Body.Bytes(), &resetResp)
	if resetResp.RuleID != "rule-1" || resetResp.Deleted != 4 {
		t.Fatalf("reset response mismatch: %+v", resetResp)
	}

	delRec := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/rss/rules/rule-1", "", nil)
	if delRec.Code != http.StatusOK || delRec.Body.String() != `{"status":"ok"}` || store.lastDeleteRuleID != "rule-1" {
		t.Fatalf("DELETE rule-1 = (%d, %q)", delRec.Code, delRec.Body.String())
	}
}

func TestHandler_RSSRuleValidationAndConflicts(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{}
	h := newAutomationTestHandler(t, Config{AutomationStore: store})

	longRegex := strings.Repeat("a", maxRSSRuleRegexBytes+1)
	tooManyTagsJSON := buildTagArrayJSON(task.MaxTagsPerTask + 1)
	badCreates := []string{
		`{}`,
		`{"name":"R","include_regex":"[unclosed"}`,
		`{"name":"R","exclude_regex":"(bad"}`,
		`{"name":"R","include_regex":"` + longRegex + `"}`,
		`{"name":"R","min_size_bytes":-1}`,
		`{"name":"R","max_size_bytes":-1}`,
		`{"name":"R","min_size_bytes":500,"max_size_bytes":100}`,
		`{"name":"R","max_downloads_per_poll":-1}`,
		`{"name":"R","feed_ids":["bad/id"]}`,
		`{"name":"R","match_fields":[""]}`,
		`{"name":"R","category":"../bad"}`,
		`{"name":"R","tags":["bad\ntag"]}`,
		`{"name":"R","tags":` + tooManyTagsJSON + `}`,
		`{"name":"R","save_dir":"/tmp/bad\n"}`,
		`{"name":"R","unknown_field":1}`,
	}
	for _, body := range badCreates {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/rules", body, nil), http.StatusBadRequest, CodeBadRequest)
	}

	badPatches := []string{
		`{}`,
		`{"include_regex":"[bad"}`,
		`{"min_size_bytes":200,"max_size_bytes":100}`,
		`{"max_downloads_per_poll":-2}`,
		`{"tags":` + tooManyTagsJSON + `}`,
		`{"extra":1}`,
	}
	for _, body := range badPatches {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/rss/rules/rule-1", body, nil), http.StatusBadRequest, CodeBadRequest)
	}

	badTests := []string{
		`{}`,
		`{"feed_id":"feed-1"}`,
		`{"rule_id":"r1","rule":{"include_regex":"a"},"feed_id":"feed-1"}`,
		`{"rule_id":"r1"}`,
		`{"rule_id":"r1","sample_items":[]}`,
		`{"rule_id":"r1","feed_id":"f1","sample_items":[{"title":"x"}]}`,
		`{"rule":{"include_regex":"[bad"},"sample_items":[{"title":"x"}]}`,
		`{"rule_id":"r1","sample_items":[{"title":"x","size_bytes":-1}]}`,
		`{"rule_id":"r1","sample_items":[{"title":"x","download_url":"https://pt.example/a\n"}]}`,
		`{"rule_id":"r1","sample_items":[` + strings.Repeat(`{"title":"x"},`, maxTestRSSRuleSampleItems) + `{"title":"x"}]}`,
	}
	for _, body := range badTests {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/rules/test", body, nil), http.StatusBadRequest, CodeBadRequest)
	}

	if store.calls != 0 {
		t.Fatalf("invalid rule requests invoked store %d times, want 0", store.calls)
	}

	store.createRuleErr = fmt.Errorf("%w: duplicate rule name", ErrConflict)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/rss/rules", `{"name":"Dup"}`, nil), http.StatusConflict, CodeConflict)

	store.resetEpisodesErr = fmt.Errorf("%w: rule missing", ErrNotFound)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/rss/rules/missing/episodes", "", nil), http.StatusNotFound, CodeNotFound)
}

func TestHandler_RSSItemsQueryAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{
		itemsResp: RSSItemsPageDTO{
			Total: 1,
			Items: []RSSSeenItemDTO{{
				ID:                  11,
				FeedID:              "feed-1",
				ItemKey:             "guid:https://pt.example/download.php?id=1&dlkey=KEYDK",
				GUID:                "https://pt.example/download.php?id=1&passkey=GUIDPK&rsskey=GUIDRK",
				Title:               "Show S01E01",
				DownloadURLRedacted: "https://pt.example/dl?passkey=ITEMPK&rsskey=ITEMRK",
				Status:              "enqueued",
				TaskID:              "0000000000000001",
				ErrorMessage:        "warn https://pt.example/a?dlkey=ITEMDK",
				SeenAt:              "2026-12-25T10:00:00Z",
			}},
		},
	}
	h := newAutomationTestHandler(t, Config{AutomationStore: store})

	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/items", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/rss/items = (%d, %q)", rec.Code, rec.Body.String())
	}
	if store.lastItemsQuery != (RSSItemsQuery{Limit: 50, Offset: 0}) {
		t.Fatalf("default items query = %+v", store.lastItemsQuery)
	}
	if !strings.Contains(rec.Body.String(), `"task_id":"0000000000000001"`) {
		t.Fatalf("expected task_id in rss items response: %s", rec.Body.String())
	}
	for _, leak := range []string{"GUIDPK", "GUIDRK", "KEYDK", "ITEMPK", "ITEMRK", "ITEMDK"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("GET /kakera/api/v1/rss/items leaked %q in %s", leak, rec.Body.String())
		}
	}

	for _, status := range []string{"seeded", "enqueued", "duplicate", "episode_dup", "filtered", "error", ""} {
		target := "/kakera/api/v1/rss/items?feed_id=feed-1&rule_id=rule-1&status=" + status + "&q=1080p&limit=100&offset=5"
		r := doAPIReq(t, h, http.MethodGet, target, "", nil)
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s = (%d, %q)", target, r.Code, r.Body.String())
		}
		if store.lastItemsQuery != (RSSItemsQuery{FeedID: "feed-1", RuleID: "rule-1", Status: status, Query: "1080p", Limit: 100, Offset: 5}) {
			t.Fatalf("parsed items query = %+v", store.lastItemsQuery)
		}
	}

	store.itemsResp = RSSItemsPageDTO{}
	emptyRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/rss/items", "", nil)
	if emptyRec.Code != http.StatusOK || !strings.Contains(emptyRec.Body.String(), `"items":[]`) {
		t.Fatalf("empty GET /kakera/api/v1/rss/items = (%d, %q)", emptyRec.Code, emptyRec.Body.String())
	}

	badQueries := []string{
		"/kakera/api/v1/rss/items?limit=0",
		"/kakera/api/v1/rss/items?limit=501",
		"/kakera/api/v1/rss/items?offset=-1",
		"/kakera/api/v1/rss/items?status=partial",
		"/kakera/api/v1/rss/items?status=unknown",
		"/kakera/api/v1/rss/items?foo=bar",
		"/kakera/api/v1/rss/items?feed_id=a&feed_id=b",
		"/kakera/api/v1/rss/items?feed_id=bad%0Aid",
		"/kakera/api/v1/rss/items?rule_id=..%2Fx",
		"/kakera/api/v1/rss/items?q=hello%00world",
		"/kakera/api/v1/rss/items?q=" + strings.Repeat("a", maxAutomationQueryBytes+1),
		"/kakera/api/v1/rss/items?q=%zz",
	}
	prevCalls := store.calls
	for _, target := range badQueries {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, target, "", nil), http.StatusBadRequest, CodeBadRequest)
	}
	if store.calls != prevCalls {
		t.Fatalf("invalid rss/items queries invoked store %d times", store.calls-prevCalls)
	}
}

func TestHandler_AutomationPrometheusMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	hNil := newAutomationTestHandler(t, Config{EnableMetrics: true})
	nilBody := doAPIReq(t, hNil, http.MethodGet, "/metrics", "", nil).Body.String()
	if strings.Contains(nilBody, "kakera_automation_") {
		t.Fatalf("nil AutomationMetricsFunc unexpectedly emitted automation metrics:\n%s", nilBody)
	}

	h := newAutomationTestHandler(t, Config{
		EnableMetrics:      true,
		MetricsRequireAuth: true,
		Secret:             secret.New("metrics-secret"),
		AutomationMetricsFunc: func() AutomationMetricsSnapshot {
			return AutomationMetricsSnapshot{
				WatchDirsActive:          -3,
				WatchScansTotal:          11,
				WatchFilesEnqueuedTotal:  12,
				WatchFilesDuplicateTotal: 13,
				WatchFilesErrorTotal:     14,
				RSSFeedsActive:           4,
				RSSRulesActive:           -1,
				RSSPollsOKTotal:          21,
				RSSPollsNotModifiedTotal: 22,
				RSSPollsErrorTotal:       23,
				RSSItemsSeededTotal:      31,
				RSSItemsEnqueuedTotal:    32,
				RSSItemsDuplicateTotal:   33,
				RSSItemsEpisodeDupTotal:  34,
				RSSItemsFilteredTotal:    35,
				RSSItemsErrorTotal:       36,
				RelocateRulesActive:      -2,
				RelocateRunsTotal:        41,
				RelocateRelocatedTotal:   42,
				RelocateAmbiguousTotal:   43,
				RelocateSettlingTotal:    44,
				RelocateErrorsTotal:      45,
			}
		},
	})
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, "/metrics", "", nil), http.StatusUnauthorized, CodeUnauthorized)
	rec := doAPIReq(t, h, http.MethodGet, "/metrics", "", map[string]string{"Authorization": "Bearer metrics-secret"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"# HELP kakera_automation_watch_dirs_active ",
		"# TYPE kakera_automation_watch_dirs_active gauge",
		"kakera_automation_watch_dirs_active 0",
		"# HELP kakera_automation_watch_scans_total ",
		"# TYPE kakera_automation_watch_scans_total counter",
		"kakera_automation_watch_scans_total 11",
		"# HELP kakera_automation_watch_files_total ",
		"# TYPE kakera_automation_watch_files_total counter",
		`kakera_automation_watch_files_total{result="enqueued"} 12`,
		`kakera_automation_watch_files_total{result="duplicate"} 13`,
		`kakera_automation_watch_files_total{result="error"} 14`,
		"# HELP kakera_automation_rss_feeds_active ",
		"# TYPE kakera_automation_rss_feeds_active gauge",
		"kakera_automation_rss_feeds_active 4",
		"# HELP kakera_automation_rss_rules_active ",
		"# TYPE kakera_automation_rss_rules_active gauge",
		"kakera_automation_rss_rules_active 0",
		"# HELP kakera_automation_rss_polls_total ",
		"# TYPE kakera_automation_rss_polls_total counter",
		`kakera_automation_rss_polls_total{result="ok"} 21`,
		`kakera_automation_rss_polls_total{result="not_modified"} 22`,
		`kakera_automation_rss_polls_total{result="error"} 23`,
		"# HELP kakera_automation_rss_items_total ",
		"# TYPE kakera_automation_rss_items_total counter",
		`kakera_automation_rss_items_total{result="seeded"} 31`,
		`kakera_automation_rss_items_total{result="enqueued"} 32`,
		`kakera_automation_rss_items_total{result="duplicate"} 33`,
		`kakera_automation_rss_items_total{result="episode_dup"} 34`,
		`kakera_automation_rss_items_total{result="filtered"} 35`,
		`kakera_automation_rss_items_total{result="error"} 36`,
		"# HELP kakera_automation_relocate_rules_active ",
		"# TYPE kakera_automation_relocate_rules_active gauge",
		"kakera_automation_relocate_rules_active 0",
		"# HELP kakera_automation_relocate_runs_total ",
		"# TYPE kakera_automation_relocate_runs_total counter",
		"kakera_automation_relocate_runs_total 41",
		"# HELP kakera_automation_relocate_relocated_total ",
		"# TYPE kakera_automation_relocate_relocated_total counter",
		"kakera_automation_relocate_relocated_total 42",
		"# HELP kakera_automation_relocate_ambiguous_total ",
		"# TYPE kakera_automation_relocate_ambiguous_total counter",
		"kakera_automation_relocate_ambiguous_total 43",
		"# HELP kakera_automation_relocate_settling_total ",
		"# TYPE kakera_automation_relocate_settling_total counter",
		"kakera_automation_relocate_settling_total 44",
		"# HELP kakera_automation_relocate_errors_total ",
		"# TYPE kakera_automation_relocate_errors_total counter",
		"kakera_automation_relocate_errors_total 45",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q:\n%s", want, body)
		}
	}
}

func TestMapEngineError_LocalConflictAndNotFoundPreserveEngineMappings(t *testing.T) {
	defer goleak.VerifyNone(t)

	status, code, msg := MapEngineError(fmt.Errorf("%w: duplicate rss feed https://pt.example/r?rsskey=RK99", ErrConflict))
	if status != http.StatusConflict || code != CodeConflict || strings.Contains(msg, "RK99") {
		t.Fatalf("MapEngineError(ErrConflict) = (%d, %q, %q)", status, code, msg)
	}
	status, code, msg = MapEngineError(fmt.Errorf("%w: missing rss rule", ErrNotFound))
	if status != http.StatusNotFound || code != CodeNotFound || !strings.HasPrefix(msg, "not found:") {
		t.Fatalf("MapEngineError(ErrNotFound) = (%d, %q, %q)", status, code, msg)
	}
	// Engine sentinels keep precedence over local API sentinels.
	status, code, _ = MapEngineError(errors.Join(ErrConflict, engine.ErrCategoryExists))
	if status != http.StatusConflict || code != CodeCategoryExists {
		t.Fatalf("MapEngineError(ErrConflict+ErrCategoryExists) = (%d, %q), want (409, %q)", status, code, CodeCategoryExists)
	}
}

func buildTagArrayJSON(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"t%d"`, i)
	}
	b.WriteByte(']')
	return b.String()
}
