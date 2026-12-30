package api

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/secret"
)

func TestRelocateHandlers_StatusAndPrivilegedGates(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 1. Not configured -> 501 on all 4 relocate routes.
	hNil := newAutomationTestHandler(t, Config{})
	for _, tc := range []automationRouteCase{
		{http.MethodGet, "/kakera/api/v1/relocate/status", ""},
		{http.MethodPost, "/kakera/api/v1/relocate/reconcile", `{}`},
		{http.MethodPost, "/kakera/api/v1/relocate/test", `{"rule_id":"r1"}`},
		{http.MethodGet, "/kakera/api/v1/relocate/history", ""},
	} {
		hdr := map[string]string{}
		if tc.body != "" {
			hdr["Content-Type"] = "application/json"
		}
		assertAPIErrorResp(t, doAPIReq(t, hNil, tc.method, tc.target, tc.body, hdr), http.StatusNotImplemented, CodeNotConfigured)
	}

	// 2. Unauthenticated loopback (no Secret): status, history, and reconcile WITHOUT hints succeed;
	// reconcile WITH hints and /relocate/test fail closed with 403 BEFORE touching store.
	store := &fakeAutomationStore{
		relocateStatusResp: RelocateStatusDTO{
			Enabled:         true,
			RelocateEnabled: true,
			Rules: []RelocateRuleStatusDTO{
				{ID: "r1", Enabled: true, LastError: "fetch https://u:SecretPass99@host/api?token=Tok88 failed"},
			},
		},
		relocateReconcileResp: RelocateReconcileResultDTO{
			Evaluated: 1,
			Items:     nil,
		},
	}
	hLoopback := newAutomationTestHandler(t, Config{AutomationStore: store})

	recStatus := doAPIReq(t, hLoopback, http.MethodGet, "/kakera/api/v1/relocate/status", "", nil)
	if recStatus.Code != http.StatusOK {
		t.Fatalf("GET /relocate/status = %d, want 200 (body=%s)", recStatus.Code, recStatus.Body.String())
	}
	if strings.Contains(recStatus.Body.String(), "SecretPass99") || strings.Contains(recStatus.Body.String(), "Tok88") {
		t.Fatalf("GET /relocate/status leaked secret: %s", recStatus.Body.String())
	}

	recOK := doAPIReq(t, hLoopback, http.MethodPost, "/kakera/api/v1/relocate/reconcile", "", nil)
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"items":[]`) {
		t.Fatalf("POST /relocate/reconcile (empty body, no hints) = %d %s", recOK.Code, recOK.Body.String())
	}

	callsBeforeForbidden := store.calls
	jsonHdr := map[string]string{"Content-Type": "application/json"}
	assertAPIErrorResp(t,
		doAPIReq(t, hLoopback, http.MethodPost, "/kakera/api/v1/relocate/reconcile", `{"hints":["/data/movies"]}`, jsonHdr),
		http.StatusForbidden, CodeForbidden,
	)
	assertAPIErrorResp(t,
		doAPIReq(t, hLoopback, http.MethodPost, "/kakera/api/v1/relocate/test", `{"rule_id":"r1"}`, jsonHdr),
		http.StatusForbidden, CodeForbidden,
	)
	if store.calls != callsBeforeForbidden {
		t.Fatalf("forbidden relocate requests touched store %d times", store.calls-callsBeforeForbidden)
	}

	// 3. With Secret configured: missing/bad Bearer -> 401; bad Content-Type -> 415.
	hAuth := newAutomationTestHandler(t, Config{
		AutomationStore: store,
		Secret:          secret.New("relocate-api-sec"),
	})
	assertAPIErrorResp(t,
		doAPIReq(t, hAuth, http.MethodPost, "/kakera/api/v1/relocate/test", `{"rule_id":"r1"}`, jsonHdr),
		http.StatusUnauthorized, CodeUnauthorized,
	)
	badCT := map[string]string{"Authorization": "Bearer relocate-api-sec", "Content-Type": "text/plain"}
	assertAPIErrorResp(t,
		doAPIReq(t, hAuth, http.MethodPost, "/kakera/api/v1/relocate/reconcile", `{}`, badCT),
		http.StatusUnsupportedMediaType, CodeUnsupportedMediaType,
	)
	assertAPIErrorResp(t,
		doAPIReq(t, hAuth, http.MethodPost, "/kakera/api/v1/relocate/test", `{"rule_id":"r1"}`, badCT),
		http.StatusUnsupportedMediaType, CodeUnsupportedMediaType,
	)
}

func TestRelocateHandlers_ReconcileValidationAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{
		relocateReconcileResp: RelocateReconcileResultDTO{
			Evaluated: 2,
			Relocated: 1,
			Items: []RelocateReconcileItemDTO{{
				RuleID: "r1",
				TaskID: "0000000000000001",
				Detail: "https://u:RecSecret1@host/p",
				Action: "relocated",
			}},
		},
	}
	h := newAutomationTestHandler(t, Config{
		AutomationStore: store,
		Secret:          secret.New("rec-sec"),
	})
	hdr := map[string]string{"Authorization": "Bearer rec-sec", "Content-Type": "application/json"}

	// Happy path with hints, rule_id, task_id, dry_run.
	rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/reconcile",
		`{"rule_id":"r1","task_id":"0000000000000001","dry_run":true,"hints":["/data/a","/data/b"]}`, hdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /relocate/reconcile = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "RecSecret1") {
		t.Fatalf("POST /relocate/reconcile leaked secret: %s", rec.Body.String())
	}
	if store.lastRelocateReconcile.RuleID != "r1" || store.lastRelocateReconcile.TaskID != "0000000000000001" ||
		!store.lastRelocateReconcile.DryRun || len(store.lastRelocateReconcile.Hints) != 2 {
		t.Fatalf("unexpected reconcile request forwarded: %+v", store.lastRelocateReconcile)
	}

	// Build 65 hints to exceed maxRelocateAPIHints (64).
	manyHints := make([]string, maxRelocateAPIHints+1)
	for i := range manyHints {
		manyHints[i] = fmt.Sprintf("/data/h%d", i)
	}
	manyHintsJSON, err := jsonv2.Marshal(map[string]any{"hints": manyHints})
	if err != nil {
		t.Fatal(err)
	}

	badBodies := []string{
		`{"unknown_key":true}`,
		`{"rule_id":"../escape"}`,
		`{"task_id":"not-hex"}`,
		`{"task_id":"0000000000000000"}`,
		`{"hints":[""]}`,
		`{"hints":[" /data/untrimmed "]}`,
		`{"hints":["/data/bad\nline"]}`,
		string(manyHintsJSON),
	}
	callsBefore := store.calls
	for _, body := range badBodies {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/reconcile", body, hdr), http.StatusBadRequest, CodeBadRequest)
	}
	if store.calls != callsBefore {
		t.Fatalf("invalid reconcile bodies invoked store %d times", store.calls-callsBefore)
	}

	// Store ErrNotFound -> 404, ErrConflict -> 409.
	store.relocateReconcileErr = fmt.Errorf("%w: relocate rule missing", ErrNotFound)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/reconcile", `{"rule_id":"missing"}`, hdr), http.StatusNotFound, CodeNotFound)
	store.relocateReconcileErr = fmt.Errorf("%w: illegal state", ErrConflict)
	assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/reconcile", `{}`, hdr), http.StatusConflict, CodeConflict)
}

func TestRelocateHandlers_TestValidationSampleResponseAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{
		relocateTestResp: RelocateTestResultDTO{
			RuleID: "draft-1",
			Tasks: []RelocateTestTaskTraceDTO{{
				TaskID:   "0000000000000002",
				TaskName: "clip https://u:TraceSec1@host/f",
				Detail:   "token=TraceSec2",
				Decision: "would_relocate",
				Locators: []RelocateTestLocatorTraceDTO{{
					LocatorIndex: 0,
					Kind:         "http_json",
					Error:        "Authorization: Bearer TraceSec3",
					Candidates:   []RelocateTestCandidateTraceDTO{{Dir: "/data/a", Verified: true, Detail: "https://u:TraceSec4@h/x"}},
				}},
			}},
		},
	}
	h := newAutomationTestHandler(t, Config{
		AutomationStore: store,
		Secret:          secret.New("test-sec"),
	})
	hdr := map[string]string{"Authorization": "Bearer test-sec", "Content-Type": "application/json"}

	// Draft rule + JSON object sample_response.
	draftBody := `{
		"rule": {
			"id": "draft-1",
			"match": {"source_prefixes": ["/dl"]},
			"locators": [{"type": "http_json", "url": "http://127.0.0.1/api", "extract_spec": {"extract": [{"path": "dest"}]}, "allowed_roots": ["/data"]}]
		},
		"task_id": "0000000000000002",
		"hints": ["/data/a"],
		"sample_response": {"dest": "/data/a"}
	}`
	rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/test", draftBody, hdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /relocate/test (draft) = %d %s", rec.Code, rec.Body.String())
	}
	bodyStr := rec.Body.String()
	for _, leaked := range []string{"TraceSec1", "TraceSec2", "TraceSec3", "TraceSec4"} {
		if strings.Contains(bodyStr, leaked) {
			t.Fatalf("POST /relocate/test leaked secret %q: %s", leaked, bodyStr)
		}
	}
	for _, wantEmptyArr := range []string{`"preflight_warnings":[]`, `"missing_files":[]`, `"extracted":[]`, `"mapped":[]`, `"warnings":[]`} {
		if !strings.Contains(bodyStr, wantEmptyArr) {
			t.Fatalf("POST /relocate/test missing non-nil array %s in %s", wantEmptyArr, bodyStr)
		}
	}

	// PreflightWarnings secrets must be redacted in API response.
	store.relocateTestResp.PreflightWarnings = []RelocateTestPreflightWarningDTO{{
		Code:         "path_not_found",
		LocatorIndex: 0,
		Detail:       "probe failed https://u:PreflightSec5@host/p?token=PreflightTok6",
	}}
	recPF := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/test", `{"rule_id":"r1"}`, hdr)
	if recPF.Code != http.StatusOK {
		t.Fatalf("POST /relocate/test (preflight) = %d %s", recPF.Code, recPF.Body.String())
	}
	pfBody := recPF.Body.String()
	for _, leaked := range []string{"PreflightSec5", "PreflightTok6"} {
		if strings.Contains(pfBody, leaked) {
			t.Fatalf("POST /relocate/test leaked preflight secret %q: %s", leaked, pfBody)
		}
	}
	if !strings.Contains(pfBody, `"code":"path_not_found"`) {
		t.Fatalf("POST /relocate/test missing preflight_warnings code in %s", pfBody)
	}
	store.relocateTestResp.PreflightWarnings = nil

	// Active rule_id + NDJSON string sample_response.
	ndjsonBody := `{"rule_id":"r1","sample_response":"{\"dest\":\"/data/a\"}\n{\"dest\":\"/data/b\"}\n"}`
	recND := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/test", ndjsonBody, hdr)
	if recND.Code != http.StatusOK {
		t.Fatalf("POST /relocate/test (ndjson) = %d %s", recND.Code, recND.Body.String())
	}
	decodedND, err := DecodeRelocateSampleResponse(store.lastRelocateTest.SampleResponse)
	if err != nil || string(decodedND) != "{\"dest\":\"/data/a\"}\n{\"dest\":\"/data/b\"}\n" {
		t.Fatalf("DecodeRelocateSampleResponse(ndjson) = (%q, %v)", string(decodedND), err)
	}

	// Null sample_response treated as absent.
	recNull := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/test", `{"rule_id":"r1","sample_response":null}`, hdr)
	if recNull.Code != http.StatusOK {
		t.Fatalf("POST /relocate/test (null sample) = %d %s", recNull.Code, recNull.Body.String())
	}

	// Draft http_json rule with sensitive header "[REDACTED]" is allowed with offline sample_response...
	offlineRedactedBody := `{
		"rule": {
			"id": "draft-red",
			"match": {"source_prefixes": ["/dl"]},
			"locators": [{"type": "http_json", "url": "http://127.0.0.1/api", "headers": {"Authorization": "[REDACTED]"}, "extract_spec": {"extract": [{"path": "dest"}]}, "allowed_roots": ["/data"]}]
		},
		"sample_response": {"dest": "/data/a"}
	}`
	if recOff := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/test", offlineRedactedBody, hdr); recOff.Code != http.StatusOK {
		t.Fatalf("POST /relocate/test (offline redacted header) = %d %s", recOff.Code, recOff.Body.String())
	}

	// Invalid test requests must return 400 and never touch store.
	badBodies := []string{
		`{}`,
		`{"rule_id":"r1","rule":{"id":"r1","match":{"source_prefixes":["/dl"]},"locators":[{"type":"local_scan","roots":["/data"]}]}}`,
		`{"rule":{"id":"../bad","match":{"source_prefixes":["/dl"]},"locators":[{"type":"local_scan","roots":["/data"]}]}}`,
		`{"rule":{"id":"r1","match":{"source_prefixes":["/dl"]},"locators":[]}}`,
		`{"rule":{"id":"draft-red","match":{"source_prefixes":["/dl"]},"locators":[{"type":"http_json","url":"http://127.0.0.1/api","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}}`,
		`{"rule":{"id":"draft-red","match":{"source_prefixes":["/dl"]},"locators":[{"type":"http_json","url":"http://127.0.0.1/api","headers":{"X-Api-Key":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]},"sample_response":null}`,
		`{"rule_id":"r1","unknown":1}`,
		`{"rule_id":"r1","task_id":"bad-id"}`,
		`{"rule_id":"r1","hints":[""]}`,
		`{"rule_id":"r1","sample_response":""}`,
		`{"rule_id":"r1","sample_response":"   "}`,
		`{"rule_id":"r1","sample_response":"bad\u0000nul"}`,
	}
	callsBefore := store.calls
	for _, bad := range badBodies {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/relocate/test", bad, hdr), http.StatusBadRequest, CodeBadRequest)
	}
	if store.calls != callsBefore {
		t.Fatalf("invalid test bodies invoked store %d times", store.calls-callsBefore)
	}
}

func TestRelocateHandlers_DecodeSampleResponse(t *testing.T) {
	defer goleak.VerifyNone(t)

	if b, err := DecodeRelocateSampleResponse(nil); err != nil || b != nil {
		t.Fatalf("nil = (%v, %v)", b, err)
	}
	if b, err := DecodeRelocateSampleResponse(jsontext.Value("null")); err != nil || b != nil {
		t.Fatalf("null = (%v, %v)", b, err)
	}
	if b, err := DecodeRelocateSampleResponse(jsontext.Value(`{"a":1}`)); err != nil || string(b) != `{"a":1}` {
		t.Fatalf("object = (%q, %v)", b, err)
	}
	if b, err := DecodeRelocateSampleResponse(jsontext.Value(`[{"a":1}]`)); err != nil || string(b) != `[{"a":1}]` {
		t.Fatalf("array = (%q, %v)", b, err)
	}
	if b, err := DecodeRelocateSampleResponse(jsontext.Value(`"{\"a\":1}"`)); err != nil || string(b) != `{"a":1}` {
		t.Fatalf("json-in-string = (%q, %v)", b, err)
	}
	if b, err := DecodeRelocateSampleResponse(jsontext.Value(`"/data/movies"`)); err != nil || string(b) != `"/data/movies"` {
		t.Fatalf("scalar string = (%q, %v)", b, err)
	}
	for _, bad := range []string{`{invalid`, `""`, `"   "`, `"a\u0000b"`} {
		if _, err := DecodeRelocateSampleResponse(jsontext.Value(bad)); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("DecodeRelocateSampleResponse(%s) = %v, want ErrBadRequest", bad, err)
		}
	}
}

func TestRelocateHandlers_HistoryQueryAndSanitization(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeAutomationStore{
		relocateHistResp: RelocateHistoryPageDTO{
			Total: 1,
			Items: []RelocateHistoryItemDTO{{
				ID:       7,
				RuleID:   "r1",
				TaskID:   "0000000000000003",
				TaskName: "show https://u:HistSec1@host/f",
				FromDir:  "/dl",
				Action:   "dry_run",
				Detail:   "Authorization: Bearer HistSec2",
			}},
		},
	}
	h := newAutomationTestHandler(t, Config{AutomationStore: store})

	rec := doAPIReq(t, h, http.MethodGet,
		"/kakera/api/v1/relocate/history?rule_id=r1&task_id=0000000000000003&action=dry_run&limit=25&offset=5", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /relocate/history = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "HistSec1") || strings.Contains(rec.Body.String(), "HistSec2") {
		t.Fatalf("GET /relocate/history leaked secret: %s", rec.Body.String())
	}
	if got := store.lastRelocateHistQuery; got.RuleID != "r1" || got.TaskID != "0000000000000003" ||
		got.Action != "dry_run" || got.Limit != 25 || got.Offset != 5 {
		t.Fatalf("unexpected history query: %+v", got)
	}

	// Empty items slice must serialize as [] and inherit default limit=50.
	store.relocateHistResp = RelocateHistoryPageDTO{}
	recDef := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/relocate/history", "", nil)
	if recDef.Code != http.StatusOK || !strings.Contains(recDef.Body.String(), `"items":[]`) || !strings.Contains(recDef.Body.String(), `"limit":50`) {
		t.Fatalf("GET /relocate/history default = %d %s", recDef.Code, recDef.Body.String())
	}

	badQueries := []string{
		"/kakera/api/v1/relocate/history?unknown=1",
		"/kakera/api/v1/relocate/history?action=invalid",
		"/kakera/api/v1/relocate/history?action=relocated&action=error",
		"/kakera/api/v1/relocate/history?rule_id=../bad",
		"/kakera/api/v1/relocate/history?task_id=nothex",
		"/kakera/api/v1/relocate/history?limit=0",
		"/kakera/api/v1/relocate/history?limit=501",
		"/kakera/api/v1/relocate/history?offset=-1",
	}
	callsBefore := store.calls
	for _, target := range badQueries {
		assertAPIErrorResp(t, doAPIReq(t, h, http.MethodGet, target, "", nil), http.StatusBadRequest, CodeBadRequest)
	}
	if store.calls != callsBefore {
		t.Fatalf("invalid history queries invoked store %d times", store.calls-callsBefore)
	}
}
