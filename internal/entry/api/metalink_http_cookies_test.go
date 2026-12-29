package api

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

const apiSampleMetalinkV4Multi = `<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="pkg/one.bin">
    <hash type="sha-256">0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef</hash>
    <url priority="2">https://mirror2.example.com/one.bin</url>
    <url priority="1">https://mirror1.example.com/one.bin</url>
  </file>
  <file name="pkg/two.bin">
    <url priority="1">https://mirror1.example.com/two.bin</url>
  </file>
</metalink>`

type fakeHTTPCookieStore struct {
	mu           sync.Mutex
	summary      CookieStoreSummaryDTO
	summaryErr   error
	importErr    error
	clearErr     error
	lastContent  string
	lastMode     string
	lastClearDom string
	importCalls  int
	clearCalls   int
	importedCnt  int
	clearedCnt   int
}

func (s *fakeHTTPCookieStore) Summary(_ context.Context) (CookieStoreSummaryDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.summaryErr != nil {
		return CookieStoreSummaryDTO{}, s.summaryErr
	}
	return s.summary, nil
}

func (s *fakeHTTPCookieStore) ImportRuntimeCookies(_ context.Context, content string, mode string) (int, CookieStoreSummaryDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.importCalls++
	s.lastContent = content
	s.lastMode = mode
	if s.importErr != nil {
		return 0, CookieStoreSummaryDTO{}, s.importErr
	}
	return s.importedCnt, s.summary, nil
}

func (s *fakeHTTPCookieStore) ClearRuntimeCookies(_ context.Context, domain string) (int, CookieStoreSummaryDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearCalls++
	s.lastClearDom = domain
	if s.clearErr != nil {
		return 0, CookieStoreSummaryDTO{}, s.clearErr
	}
	return s.clearedCnt, s.summary, nil
}

func TestHandler_AddMetalink_SuccessAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{MaxBodyBytes: 8192}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	b64 := base64.StdEncoding.EncodeToString([]byte(apiSampleMetalinkV4Multi))
	body := fmt.Sprintf(`{
		"metalink_base64": %q,
		"category": "packages",
		"tags": ["v4", "mirror"],
		"position": 0,
		"paused": true,
		"options": {
			"dir": "/dl/meta",
			"max_download_limit": "512K",
			"split": 4
		}
	}`, b64)
	rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/metalink", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks/metalink = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp AddMetalinkResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &resp)
	if len(resp.Items) != 2 {
		t.Fatalf("items count = %d, want 2 (%+v)", len(resp.Items), resp.Items)
	}
	if resp.Items[0].Name != "pkg/one.bin" || resp.Items[1].Name != "pkg/two.bin" {
		t.Fatalf("names = (%q, %q)", resp.Items[0].Name, resp.Items[1].Name)
	}
	if resp.Items[0].Dir != "/dl/meta" || resp.Items[0].Category != "packages" || resp.Items[0].State != "paused" {
		t.Fatalf("item[0] metadata mismatch: %+v", resp.Items[0])
	}
	if !slices.Equal(resp.Items[0].Tags, []string{"mirror", "v4"}) {
		t.Fatalf("item[0] tags = %v", resp.Items[0].Tags)
	}
	if !slices.Equal(resp.Items[0].URIs, []string{"https://mirror1.example.com/one.bin", "https://mirror2.example.com/one.bin"}) {
		t.Fatalf("item[0] URIs = %v", resp.Items[0].URIs)
	}
	if !fb.lastMetalink.Paused || fb.lastMetalink.Position != algebraic.Some(0) {
		t.Fatalf("lastMetalink paused/pos = (%v, %v)", fb.lastMetalink.Paused, fb.lastMetalink.Position)
	}
	if rate, ok := fb.lastMetalink.Options.MaxDownloadLimit.Get(); !ok || rate.BytesPerSec() != 512*1024 {
		t.Fatalf("lastMetalink max_download_limit = %v (%v), want 524288", rate, ok)
	}

	// 验证 0-based select_file 筛选（"1" 选择第二个文件 pkg/two.bin）。
	selBody := fmt.Sprintf(`{"metalink_base64":%q,"options":{"select_file":"1"}}`, b64)
	selRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/metalink", selBody, nil)
	if selRec.Code != http.StatusCreated {
		t.Fatalf("select_file POST = %d (%s)", selRec.Code, selRec.Body.String())
	}
	var selResp AddMetalinkResponse
	mustDecodeJSON(t, selRec.Body.Bytes(), &selResp)
	if len(selResp.Items) != 1 || selResp.Items[0].Name != "pkg/two.bin" {
		t.Fatalf("select_file items = %+v", selResp.Items)
	}

	// 验证各类非法输入拒收。
	xxeB64 := base64.StdEncoding.EncodeToString([]byte(`<!DOCTYPE x [<!ENTITY e "1">]><metalink xmlns="urn:ietf:params:xml:ns:metalink"/>`))
	badCases := []struct {
		name     string
		body     string
		headers  map[string]string
		wantHTTP int
		wantCode string
	}{
		{"empty_body", ``, map[string]string{"Content-Type": "application/json"}, http.StatusBadRequest, CodeBadRequest},
		{"empty_base64", `{"metalink_base64":""}`, nil, http.StatusBadRequest, CodeBadRequest},
		{"invalid_base64", `{"metalink_base64":"***bad***"}`, nil, http.StatusBadRequest, CodeBadRequest},
		{"unknown_top_level_dir", fmt.Sprintf(`{"metalink_base64":%q,"dir":"/dl"}`, b64), nil, http.StatusBadRequest, CodeBadRequest},
		{"empty_category", fmt.Sprintf(`{"metalink_base64":%q,"category":""}`, b64), nil, http.StatusBadRequest, CodeInvalidOption},
		{"negative_position", fmt.Sprintf(`{"metalink_base64":%q,"position":-1}`, b64), nil, http.StatusBadRequest, CodeInvalidOption},
		{"invalid_select_file", fmt.Sprintf(`{"metalink_base64":%q,"options":{"select_file":"abc"}}`, b64), nil, http.StatusBadRequest, CodeInvalidOption},
		{"invalid_rate", fmt.Sprintf(`{"metalink_base64":%q,"options":{"max_download_limit":"badrate"}}`, b64), nil, http.StatusBadRequest, CodeInvalidOption},
		{"xxe_rejected", fmt.Sprintf(`{"metalink_base64":%q}`, xxeB64), nil, http.StatusBadRequest, CodeInvalidOption},
		{"multi_with_out", fmt.Sprintf(`{"metalink_base64":%q,"options":{"out":"x.bin"}}`, b64), nil, http.StatusBadRequest, CodeInvalidOption},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/metalink", tc.body, tc.headers)
			if r.Code != tc.wantHTTP {
				t.Fatalf("HTTP = %d, want %d (body=%s)", r.Code, tc.wantHTTP, r.Body.String())
			}
			var ae APIError
			mustDecodeJSON(t, r.Body.Bytes(), &ae)
			if ae.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (msg=%q)", ae.Code, tc.wantCode, ae.Message)
			}
		})
	}
}

func TestHandler_FinishTask_SuccessAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	liveTask, err := fb.AddURI(context.Background(), engine.AddURIRequest{URIs: []string{"https://example.com/live.m3u8"}})
	if err != nil {
		t.Fatalf("AddURI live: %v", err)
	}
	fb.mu.Lock()
	fb.tasks[liveTask.ID.String()].Protocol = task.ProtocolHLS
	fb.tasks[liveTask.ID.String()].State = task.StateActive
	fb.mu.Unlock()

	httpTask, err := fb.AddURI(context.Background(), engine.AddURIRequest{URIs: []string{"https://example.com/file.bin"}})
	if err != nil {
		t.Fatalf("AddURI http: %v", err)
	}

	// 活跃 HLS 任务成功收尾。
	rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+liveTask.ID.String()+"/finish", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST finish live = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var st StatusResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &st)
	if st.Status != "ok" {
		t.Fatalf("status = %q, want ok", st.Status)
	}
	if !fb.finished[liveTask.ID.String()] {
		t.Fatalf("expected backend.FinishRecording to be called for %s", liveTask.ID)
	}

	// 非直播/非法状态 -> 409 Conflict (illegal_state)。
	rec = doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+httpTask.ID.String()+"/finish", "", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST finish non-live = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	var ae APIError
	mustDecodeJSON(t, rec.Body.Bytes(), &ae)
	if ae.Code != CodeIllegalState {
		t.Fatalf("code = %q, want %q", ae.Code, CodeIllegalState)
	}

	// 不存在的 task_id -> 404 Not Found。
	rec = doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/0000000000009999/finish", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST finish unknown = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}

	// 非法 task_id -> 400 Bad Request (invalid_task_id)。
	rec = doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/not-a-task-id/finish", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST finish bad id = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &ae)
	if ae.Code != CodeInvalidTaskID {
		t.Fatalf("code = %q, want %q", ae.Code, CodeInvalidTaskID)
	}
}

func TestHandler_HTTPCookies_NotConfigured(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/kakera/api/v1/http/cookies", ""},
		{http.MethodPost, "/kakera/api/v1/http/cookies/import", `{"content":"a"}`},
		{http.MethodDelete, "/kakera/api/v1/http/cookies", ""},
	}
	for _, rt := range routes {
		rec := doAPIReq(t, h, rt.method, rt.path, rt.body, nil)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s %s = %d, want 501 (%s)", rt.method, rt.path, rec.Code, rec.Body.String())
		}
		var ae APIError
		mustDecodeJSON(t, rec.Body.Bytes(), &ae)
		if ae.Code != CodeNotConfigured {
			t.Fatalf("%s %s code = %q, want %q", rt.method, rt.path, ae.Code, CodeNotConfigured)
		}
	}
}

func TestHandler_HTTPCookies_EndpointsAuthAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	const tok = "cookie-secret-token"
	store := &fakeHTTPCookieStore{
		importedCnt: 2,
		clearedCnt:  1,
		summary: CookieStoreSummaryDTO{
			FileCount:    1,
			RuntimeCount: 2,
			TotalCount:   3,
			Domains: []CookieDomainSummaryDTO{
				{
					Domain:        "example.com",
					Count:         3,
					SecureCount:   2,
					HTTPOnlyCount: 1,
					SessionCount:  1,
					ExpiredCount:  0,
					Sources:       []string{"file", "runtime"},
					Names:         []string{"sid", "pref"},
				},
			},
		},
	}

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		Secret:          secret.New(tok),
		HTTPCookieStore: store,
		MaxBodyBytes:    1024,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	// 未鉴权请求或旧 X-Kakera-Token 请求必须返回 401 且不触发 store。
	assertHTTPCookiesRequireAuth(t, h, store, tok)

	authHdr := map[string]string{"Authorization": "Bearer " + tok}

	// /kakera/api/v1/version 在配置 HTTPCookieStore 时应包含 http-cookies。
	verRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", authHdr)
	if verRec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version = %d", verRec.Code)
	}
	var ver VersionResponse
	mustDecodeJSON(t, verRec.Body.Bytes(), &ver)
	if !slices.Contains(ver.Features, "http-cookies") {
		t.Fatalf("version features %v missing http-cookies", ver.Features)
	}

	assertHTTPCookiesCRUDFlow(t, h, store, authHdr)
	assertHTTPCookiesBadRequests(t, h, authHdr)

	// 验证空切片规范化：store 返回 nil 切片时序列化为 [] 而非 null。
	store.mu.Lock()
	store.summary = CookieStoreSummaryDTO{Domains: nil}
	store.mu.Unlock()
	emptyRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/http/cookies", "", authHdr)
	if emptyRec.Code != http.StatusOK || !strings.Contains(emptyRec.Body.String(), `"domains":[]`) {
		t.Fatalf("expected empty domains JSON array [], got %d %s", emptyRec.Code, emptyRec.Body.String())
	}
}

func assertHTTPCookiesRequireAuth(t *testing.T, h *Handler, store *fakeHTTPCookieStore, tok string) {
	t.Helper()
	for _, rt := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/kakera/api/v1/http/cookies", ""},
		{http.MethodPost, "/kakera/api/v1/http/cookies/import", `{"content":"example.com\tTRUE\t/\tTRUE\t0\tsid\tsecret"}`},
		{http.MethodDelete, "/kakera/api/v1/http/cookies", ""},
	} {
		rec := doAPIReq(t, h, rt.method, rt.path, rt.body, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401", rt.method, rt.path, rec.Code)
		}
		legacyRec := doAPIReq(t, h, rt.method, rt.path, rt.body, map[string]string{"X-Kakera-Token": tok})
		if legacyRec.Code != http.StatusUnauthorized {
			t.Fatalf("legacy header %s %s = %d, want 401", rt.method, rt.path, legacyRec.Code)
		}
	}
	if store.importCalls != 0 || store.clearCalls != 0 {
		t.Fatalf("store called on unauthenticated requests")
	}
}

func assertHTTPCookiesCRUDFlow(t *testing.T, h *Handler, store *fakeHTTPCookieStore, authHdr map[string]string) {
	t.Helper()
	// GET /kakera/api/v1/http/cookies：验证摘要字段且绝不含明文值字段。
	getRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/http/cookies", "", authHdr)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/http/cookies = %d (%s)", getRec.Code, getRec.Body.String())
	}
	var sum CookieStoreSummaryDTO
	mustDecodeJSON(t, getRec.Body.Bytes(), &sum)
	if sum.FileCount != 1 || sum.RuntimeCount != 2 || sum.TotalCount != 3 || len(sum.Domains) != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Domains[0].Domain != "example.com" || sum.Domains[0].HTTPOnlyCount != 1 {
		t.Fatalf("unexpected domain summary: %+v", sum.Domains[0])
	}

	// POST /kakera/api/v1/http/cookies/import：默认 mode=merge。
	impRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/http/cookies/import", `{"content":"cookie-text"}`, authHdr)
	if impRec.Code != http.StatusOK {
		t.Fatalf("POST import default mode = %d (%s)", impRec.Code, impRec.Body.String())
	}
	var impResp ImportHTTPCookiesResponse
	mustDecodeJSON(t, impRec.Body.Bytes(), &impResp)
	if impResp.Imported != 2 || store.lastMode != "merge" || store.lastContent != "cookie-text" {
		t.Fatalf("import mismatch: resp=%+v mode=%q content=%q", impResp, store.lastMode, store.lastContent)
	}

	// POST /kakera/api/v1/http/cookies/import：显式 mode=REPLACE（大小写兼容）。
	impRep := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/http/cookies/import", `{"content":"json-text","mode":"REPLACE"}`, authHdr)
	if impRep.Code != http.StatusOK || store.lastMode != "replace" {
		t.Fatalf("POST import replace = %d, mode=%q (%s)", impRep.Code, store.lastMode, impRep.Body.String())
	}

	// DELETE /kakera/api/v1/http/cookies（全量）与 ?domain=example.com（按域）。
	delAll := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/http/cookies", "", authHdr)
	if delAll.Code != http.StatusOK || store.lastClearDom != "" {
		t.Fatalf("DELETE all = %d, domain=%q (%s)", delAll.Code, store.lastClearDom, delAll.Body.String())
	}
	var clearResp ClearHTTPCookiesResponse
	mustDecodeJSON(t, delAll.Body.Bytes(), &clearResp)
	if clearResp.Cleared != 1 || clearResp.Summary.TotalCount != 3 {
		t.Fatalf("clearResp = %+v", clearResp)
	}

	delDom := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/http/cookies?domain=example.com", "", authHdr)
	if delDom.Code != http.StatusOK || store.lastClearDom != "example.com" {
		t.Fatalf("DELETE domain = %d, domain=%q (%s)", delDom.Code, store.lastClearDom, delDom.Body.String())
	}
}

func assertHTTPCookiesBadRequests(t *testing.T, h *Handler, authHdr map[string]string) {
	t.Helper()
	oversized := fmt.Sprintf(`{"content":%q}`, strings.Repeat("x", 2048))
	badReqs := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"import_empty_content", http.MethodPost, "/kakera/api/v1/http/cookies/import", `{"content":"   "}`},
		{"import_bad_mode", http.MethodPost, "/kakera/api/v1/http/cookies/import", `{"content":"a","mode":"overwrite"}`},
		{"import_unknown_field", http.MethodPost, "/kakera/api/v1/http/cookies/import", `{"content":"a","extra":true}`},
		{"import_non_object", http.MethodPost, "/kakera/api/v1/http/cookies/import", `[]`},
		{"import_too_large", http.MethodPost, "/kakera/api/v1/http/cookies/import", oversized},
		{"delete_empty_domain", http.MethodDelete, "/kakera/api/v1/http/cookies?domain=", ""},
		{"delete_unknown_query", http.MethodDelete, "/kakera/api/v1/http/cookies?all=true", ""},
		{"delete_duplicate_domain", http.MethodDelete, "/kakera/api/v1/http/cookies?domain=a.com&domain=b.com", ""},
		{"delete_ctrl_domain", http.MethodDelete, "/kakera/api/v1/http/cookies?domain=a%0d%0a.com", ""},
	}
	for _, tc := range badReqs {
		t.Run(tc.name, func(t *testing.T) {
			rec := doAPIReq(t, h, tc.method, tc.path, tc.body, authHdr)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s = %d, want 400 (%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}
