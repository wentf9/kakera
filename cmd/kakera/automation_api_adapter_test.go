package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/automation"
)

func TestMapAutomationAPIError_SentinelsPermissionAndRedaction(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	if mapAutomationAPIError(nil) != nil {
		t.Fatalf("mapAutomationAPIError(nil) != nil")
	}

	cases := []struct {
		name       string
		in         error
		wantTarget error
		wantStatus int
		wantCode   string
	}{
		{"canceled", context.Canceled, context.Canceled, http.StatusRequestTimeout, api.CodeRequestCanceled},
		{"deadline", context.DeadlineExceeded, context.DeadlineExceeded, http.StatusGatewayTimeout, api.CodeRequestTimeout},
		{"engine_closed", engine.ErrEngineClosed, engine.ErrEngineClosed, http.StatusServiceUnavailable, api.CodeEngineClosed},
		{"controller_closed", automation.ErrControllerClosed, api.ErrHandlerClosed, http.StatusServiceUnavailable, api.CodeServiceUnavailable},
		{"not_found", automation.ErrNotFound, api.ErrNotFound, http.StatusNotFound, api.CodeNotFound},
		{"conflict", automation.ErrConflict, api.ErrConflict, http.StatusConflict, api.CodeConflict},
		{"illegal_state", automation.ErrIllegalState, api.ErrConflict, http.StatusConflict, api.CodeConflict},
		{"invalid_arg", automation.ErrInvalidArgument, api.ErrBadRequest, http.StatusBadRequest, api.CodeBadRequest},
		{"file_too_large", automation.ErrFileTooLarge, api.ErrBadRequest, http.StatusBadRequest, api.CodeBadRequest},
		{"unsupported_file", automation.ErrUnsupportedFile, api.ErrBadRequest, http.StatusBadRequest, api.CodeBadRequest},
		{"engine_permission_denied", engine.ErrPermissionDenied, engine.ErrPermissionDenied, http.StatusForbidden, api.CodePermissionDenied},
		{"ports_read_only", ports.ErrReadOnly, engine.ErrPermissionDenied, http.StatusForbidden, api.CodePermissionDenied},
		{"fs_permission", fs.ErrPermission, engine.ErrPermissionDenied, http.StatusForbidden, api.CodePermissionDenied},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("watch https://u:SecretPass99@host/dir: %w", tc.in)
			mapped := mapAutomationAPIError(wrapped)
			if !errors.Is(mapped, tc.wantTarget) {
				t.Fatalf("mapAutomationAPIError(%v) = %v, want errors.Is(_, %v)", tc.in, mapped, tc.wantTarget)
			}
			st, code, msg := api.MapEngineError(mapped)
			if st != tc.wantStatus || code != tc.wantCode {
				t.Fatalf("api.MapEngineError(%v) = (%d, %q, %q), want (%d, %q)", mapped, st, code, msg, tc.wantStatus, tc.wantCode)
			}
			if !errors.Is(tc.in, context.Canceled) && !errors.Is(tc.in, context.DeadlineExceeded) && !errors.Is(tc.in, engine.ErrEngineClosed) {
				if strings.Contains(mapped.Error(), "SecretPass99") {
					t.Fatalf("mapAutomationAPIError leaked credential: %q", mapped.Error())
				}
			}
			if strings.Contains(msg, "SecretPass99") {
				t.Fatalf("api.MapEngineError leaked credential: %q", msg)
			}
		})
	}

	fallback := mapAutomationAPIError(errors.New("open https://u:FallbackSecret88@host/feed"))
	st, code, msg := api.MapEngineError(fallback)
	if st != http.StatusInternalServerError || code != api.CodeInternalError {
		t.Fatalf("fallback = (%d, %q), want (500, %q)", st, code, api.CodeInternalError)
	}
	if strings.Contains(fallback.Error(), "FallbackSecret88") || strings.Contains(msg, "FallbackSecret88") {
		t.Fatalf("fallback leaked credential: err=%q msg=%q", fallback.Error(), msg)
	}
}

func TestAutomationAPIAdapter_RelocateZeroFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var zero apiAutomationStoreAdapter
	if _, err := zero.GetRelocateStatus(ctx); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero GetRelocateStatus = %v, want ErrHandlerClosed", err)
	}
	if _, err := zero.ReconcileRelocate(ctx, api.RelocateReconcileRequest{}); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero ReconcileRelocate = %v, want ErrHandlerClosed", err)
	}
	if _, err := zero.TestRelocateRule(ctx, api.RelocateTestRequest{}); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero TestRelocateRule = %v, want ErrHandlerClosed", err)
	}
	if _, err := zero.ListRelocateHistory(ctx, api.RelocateHistoryQuery{}); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero ListRelocateHistory = %v, want ErrHandlerClosed", err)
	}
}

func TestAutomationAPIAdapter_RelocateEndToEndAndMetrics(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	const (
		rpcSecret = "api-relocate-e2e-sec"
		fileName  = "relocate-api-sample.bin"
	)
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstDir := filepath.Join(root, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 16384)
	for i := range payload {
		payload[i] = byte((i*17 + 3) & 0xff)
	}
	if err := os.WriteFile(filepath.Join(dstDir, fileName), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: %q
storage:
  dir: %q
api:
  enabled: true
  enable_metrics: true
webui:
  enabled: false
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "1h"
    event_debounce: "0s"
    rules:
      - id: "r-main"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["paused"]
          source_prefixes: [%q]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "local_scan"
            roots: [%q]
            max_depth: 1
        action:
          auto_resume: false
          resume: false
`, rpcSecret, srcDir, srcDir, dstDir)

	f := startEntryDaemon(t, yamlCfg, nil, true)
	waitForRelocateInitialPass(t, f.daemon.reloader.autoHolder, 5*time.Second)
	base := "http://" + f.daemon.addr
	hdr := authHeaders(rpcSecret)

	// Add a paused BT task pointing to srcDir (file exists with valid SHA-1 in dstDir).
	btTaskID, err := f.daemon.reloader.autoHolder.deps.enqueuer.AddTorrent(context.Background(), automation.EnqueueTorrentRequest{
		MetaBlob: buildRealHashTestTorrent(fileName, payload),
		SaveDir:  srcDir,
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}

	assertRelocateAPITestRuleDraftAndOfflineSamples(t, f, base, hdr, srcDir, dstDir, btTaskID)
	assertRelocateAPIReconcileHistoryAndMetrics(t, f, base, hdr, dstDir, btTaskID)
	assertRelocateAPILoopbackPrivilegedGuards(t, srcDir, dstDir)
}

func assertRelocateAPITestRuleDraftAndOfflineSamples(
	t *testing.T,
	f *entryDaemonFixture,
	base string,
	hdr map[string]string,
	srcDir, dstDir string,
	btTaskID task.TaskID,
) {
	t.Helper()
	// 1. Draft http_json rule with offline JSON object sample_response.
	draftReq := api.RelocateTestRequest{
		TaskID: btTaskID.String(),
		Rule: &api.RelocateRuleConfigDTO{
			ID: "draft-offline",
			Match: api.RelocateMatchConfigDTO{
				SourcePrefixes: []string{srcDir},
				Protocols:      []string{"bt"},
				States:         []string{"paused"},
			},
			VerifyMode: "auto",
			Locators: []api.RelocateLocatorConfigDTO{{
				Type: "http_json",
				URL:  "http://127.0.0.1:1/never-called",
				ExtractSpec: &api.RelocateJSONExtractSpecDTO{
					OKPath:    "code",
					OKEquals:  200,
					ItemsPath: "data",
					Extract:   []api.RelocateJSONExtractEntryDTO{{Path: "dest"}},
				},
				AllowedRoots: []string{dstDir},
			}},
		},
		SampleResponse: jsontext.Value(fmt.Sprintf(`{"code":200,"data":[{"dest":%q}]}`, dstDir)),
	}
	resJSON := mustUnmarshalJSON[api.RelocateTestResultDTO](t,
		mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/relocate/test", hdr, mustMarshalJSON(t, draftReq), http.StatusOK))
	if resJSON.RuleID != "draft-offline" || len(resJSON.Tasks) != 1 ||
		resJSON.Tasks[0].Decision != automation.RelocateTestDecisionWouldRelocate ||
		resJSON.Tasks[0].VerifyMode != "quick_hash" {
		t.Fatalf("unexpected draft JSON TestRule result: %+v", resJSON)
	}

	// 2. Draft file_json rule with NDJSON string sample_response.
	ndjsonReq := map[string]any{
		"task_id": btTaskID.String(),
		"rule": map[string]any{
			"id":    "draft-ndjson",
			"match": map[string]any{"source_prefixes": []string{srcDir}, "protocols": []string{"bt"}, "states": []string{"paused"}},
			"locators": []map[string]any{{
				"type":          "file_json",
				"path":          filepath.Join(srcDir, "unused.jsonl"),
				"format":        "ndjson",
				"extract_spec":  map[string]any{"extract": []map[string]any{{"path": "dir"}}},
				"allowed_roots": []string{dstDir},
			}},
		},
		"sample_response": fmt.Sprintf("{\"dir\":%q}\n{\"dir\":\"/ignored/nonexistent\"}\n", dstDir),
	}
	resND := mustUnmarshalJSON[api.RelocateTestResultDTO](t,
		mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/relocate/test", hdr, mustMarshalJSON(t, ndjsonReq), http.StatusOK))
	if resND.RuleID != "draft-ndjson" || len(resND.Tasks) != 1 || resND.Tasks[0].Decision != automation.RelocateTestDecisionWouldRelocate {
		t.Fatalf("unexpected draft NDJSON TestRule result: %+v", resND)
	}

	// 3. Invalid enum string in draft rule -> 400 Bad Request.
	badEnumReq := map[string]any{
		"rule": map[string]any{
			"id":       "draft-bad",
			"match":    map[string]any{"source_prefixes": []string{srcDir}, "protocols": []string{"bogus"}},
			"locators": []map[string]any{{"type": "local_scan", "roots": []string{dstDir}}},
		},
	}
	mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/relocate/test", hdr, mustMarshalJSON(t, badEnumReq), http.StatusBadRequest)

	// 4. Draft http_json rule with sensitive header "[REDACTED]":
	//    (a) live test (no sample_response / null sample_response) fails closed 400 with 0 upstream hits;
	//    (b) offline test with sample_response succeeds 200 with 0 upstream hits;
	//    (c) direct adapter call also fails closed with api.ErrBadRequest.
	assertRelocateAPIRedactedDraftHeaderGuard(t, f, base, hdr, srcDir, dstDir, btTaskID)
}

func assertRelocateAPIRedactedDraftHeaderGuard(
	t *testing.T,
	f *entryDaemonFixture,
	base string,
	hdr map[string]string,
	srcDir, dstDir string,
	btTaskID task.TaskID,
) {
	t.Helper()
	var upstreamHits atomic.Int64
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":200,"data":[{"dest":%q}]}`, dstDir)
	}))
	defer upstreamSrv.Close()

	redactedRule := &api.RelocateRuleConfigDTO{
		ID: "draft-redacted-hdr",
		Match: api.RelocateMatchConfigDTO{
			SourcePrefixes: []string{srcDir},
			Protocols:      []string{"bt"},
			States:         []string{"paused"},
		},
		VerifyMode: "auto",
		Locators: []api.RelocateLocatorConfigDTO{{
			Type: "http_json",
			URL:  upstreamSrv.URL + "/done",
			Headers: map[string]string{
				"Authorization": "[REDACTED]",
				"X-Custom":      "plain",
			},
			ExtractSpec: &api.RelocateJSONExtractSpecDTO{
				OKPath:    "code",
				OKEquals:  200,
				ItemsPath: "data",
				Extract:   []api.RelocateJSONExtractEntryDTO{{Path: "dest"}},
			},
			AllowedRoots: []string{dstDir},
		}},
	}

	// (a) Live test without sample_response -> 400 Bad Request, 0 upstream HTTP requests.
	liveReq := api.RelocateTestRequest{TaskID: btTaskID.String(), Rule: redactedRule}
	liveErrBody := mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/relocate/test", hdr, mustMarshalJSON(t, liveReq), http.StatusBadRequest)
	if !strings.Contains(liveErrBody, "rule_id") || !strings.Contains(liveErrBody, "sample_response") || !strings.Contains(liveErrBody, "header_env") {
		t.Fatalf("expected actionable guidance in live redacted-header 400 error, got: %s", liveErrBody)
	}
	// Null sample_response is also a live test and must fail closed 400.
	liveNullReq := api.RelocateTestRequest{TaskID: btTaskID.String(), Rule: redactedRule, SampleResponse: jsontext.Value("null")}
	mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/relocate/test", hdr, mustMarshalJSON(t, liveNullReq), http.StatusBadRequest)

	// Direct adapter call enforces the same fail-closed guard independent of HTTP handler.
	directAdapter := newAPIAutomationStoreAdapter(f.daemon.reloader.autoHolder)
	if _, err := directAdapter.TestRelocateRule(context.Background(), liveReq); !errors.Is(err, api.ErrBadRequest) {
		t.Fatalf("direct TestRelocateRule(live redacted header) = %v, want api.ErrBadRequest", err)
	}

	// (b) Same draft rule with offline sample_response -> 200 OK, 0 upstream HTTP requests.
	offlineReq := api.RelocateTestRequest{
		TaskID:         btTaskID.String(),
		Rule:           redactedRule,
		SampleResponse: jsontext.Value(fmt.Sprintf(`{"code":200,"data":[{"dest":%q}]}`, dstDir)),
	}
	resOffline := mustUnmarshalJSON[api.RelocateTestResultDTO](t,
		mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/relocate/test", hdr, mustMarshalJSON(t, offlineReq), http.StatusOK))
	if resOffline.RuleID != "draft-redacted-hdr" || len(resOffline.Tasks) != 1 ||
		resOffline.Tasks[0].Decision != automation.RelocateTestDecisionWouldRelocate ||
		resOffline.Tasks[0].VerifyMode != "quick_hash" {
		t.Fatalf("unexpected offline redacted-header TestRule result: %+v", resOffline)
	}
	if hits := upstreamHits.Load(); hits != 0 {
		t.Fatalf("upstream HTTP server received %d requests, want 0", hits)
	}
}

func assertRelocateAPIReconcileHistoryAndMetrics(
	t *testing.T,
	f *entryDaemonFixture,
	base string,
	hdr map[string]string,
	dstDir string,
	btTaskID task.TaskID,
) {
	t.Helper()
	// Reconcile via hints (authenticated).
	recBody := mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/relocate/reconcile", hdr,
		mustMarshalJSON(t, map[string]any{"rule_id": "r-main", "task_id": btTaskID.String(), "hints": []string{dstDir}}), http.StatusOK)
	recRes := mustUnmarshalJSON[api.RelocateReconcileResultDTO](t, recBody)
	if recRes.Relocated != 1 || len(recRes.Items) != 1 || recRes.Items[0].LocatorKind != "hints" || recRes.Items[0].Action != "relocated" {
		t.Fatalf("unexpected reconcile result: %+v", recRes)
	}

	// Insert a zero-enum error row directly into relocate store and verify API omits invalid strings (never "invalid").
	if err := f.daemon.reloader.autoHolder.deps.relocateStore.InsertRelocateHistory(context.Background(), automation.RelocateHistoryRecord{
		RuleID:       "r-main",
		TaskID:       0,
		TaskName:     "zero-enum-err",
		Protocol:     task.ProtocolInvalid,
		FromDir:      dstDir,
		LocatorKind:  automation.RelocateLocatorKindInvalid,
		LocatorIndex: -1,
		VerifyMode:   automation.RelocateVerifyModeInvalid,
		Action:       automation.RelocateActionError,
		Detail:       "source_check failed",
		ProcessedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertRelocateHistory(zero enum): %v", err)
	}

	histRaw := mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/relocate/history?rule_id=r-main", hdr, "", http.StatusOK)
	if strings.Contains(histRaw, `"invalid"`) {
		t.Fatalf("relocate history API leaked \"invalid\" enum string: %s", histRaw)
	}
	histPage := mustUnmarshalJSON[api.RelocateHistoryPageDTO](t, histRaw)
	if histPage.Total != 2 || len(histPage.Items) != 2 {
		t.Fatalf("unexpected relocate history page: %+v", histPage)
	}

	stDTO := mustUnmarshalJSON[api.RelocateStatusDTO](t,
		mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/relocate/status", hdr, "", http.StatusOK))
	if !stDTO.Enabled || !stDTO.RelocateEnabled || stDTO.RulesActive != 1 || stDTO.RelocatedTotal != 1 || len(stDTO.Rules) != 1 {
		t.Fatalf("unexpected relocate status DTO: %+v", stDTO)
	}

	metricsBefore := mustHTTPStatus(t, f, http.MethodGet, base+"/metrics", hdr, "", http.StatusOK)
	for _, want := range []string{
		"kakera_automation_relocate_rules_active 1",
		"kakera_automation_relocate_relocated_total 1",
		"kakera_automation_relocate_ambiguous_total 0",
		"kakera_automation_relocate_settling_total 0",
		"kakera_automation_relocate_errors_total 0",
	} {
		if !strings.Contains(metricsBefore, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metricsBefore)
		}
	}

	// Hot-reload disable relocate: rules_active becomes 0 while cumulative relocated_total stays 1 on /metrics.
	mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/config", hdr, `{"patch":{"automation.relocate.enabled":false}}`, http.StatusOK)
	metricsAfter := mustHTTPStatus(t, f, http.MethodGet, base+"/metrics", hdr, "", http.StatusOK)
	if !strings.Contains(metricsAfter, "kakera_automation_relocate_rules_active 0") ||
		!strings.Contains(metricsAfter, "kakera_automation_relocate_relocated_total 1") {
		t.Fatalf("metrics after hot-reload disable mismatch:\n%s", metricsAfter)
	}
}

func assertRelocateAPILoopbackPrivilegedGuards(t *testing.T, srcDir, dstDir string) {
	t.Helper()
	noSecYAML := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: false
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "1h"
    rules:
      - id: "r-loop"
        enabled: true
        match:
          source_prefixes: [%q]
        locators:
          - type: "local_scan"
            roots: [%q]
`, srcDir, dstDir)
	fNoSec := startEntryDaemon(t, noSecYAML, nil, true)
	base := "http://" + fNoSec.daemon.addr
	hdr := authHeaders("")

	mustHTTPStatus(t, fNoSec, http.MethodPost, base+"/kakera/api/v1/relocate/test", hdr, `{"rule_id":"r-loop"}`, http.StatusForbidden)
	mustHTTPStatus(t, fNoSec, http.MethodPost, base+"/kakera/api/v1/relocate/reconcile", hdr,
		mustMarshalJSON(t, map[string]any{"hints": []string{dstDir}}), http.StatusForbidden)
	mustHTTPStatus(t, fNoSec, http.MethodPost, base+"/kakera/api/v1/relocate/reconcile", hdr, `{}`, http.StatusOK)
}
