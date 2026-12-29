package api

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
)

type stubRuntimeConfigStore struct {
	getCalls    int
	patchCalls  int
	resetCalls  int
	reloadCalls int

	lastPatch        map[string]jsontext.Value
	lastTemporary    bool
	lastKeys         []string
	lastScope        string
	lastForce        bool
	lastCallerAuthed bool

	getFn    func(ctx context.Context) (RuntimeConfigSnapshotDTO, error)
	patchFn  func(ctx context.Context, patch map[string]jsontext.Value, temporary, callerAuthenticated bool) (RuntimeConfigMutationDTO, func(), error)
	resetFn  func(ctx context.Context, keys []string, scope string, callerAuthenticated bool) (RuntimeConfigMutationDTO, func(), error)
	reloadFn func(ctx context.Context, force, callerAuthenticated bool) (ReloadResultDTO, func(), error)
}

func (s *stubRuntimeConfigStore) GetConfig(ctx context.Context) (RuntimeConfigSnapshotDTO, error) {
	s.getCalls++
	if s.getFn != nil {
		return s.getFn(ctx)
	}
	return sampleConfigSnapshotDTO(), nil
}

func (s *stubRuntimeConfigStore) PatchConfig(ctx context.Context, patch map[string]jsontext.Value, temporary, callerAuthenticated bool) (RuntimeConfigMutationDTO, func(), error) {
	s.patchCalls++
	s.lastPatch = patch
	s.lastTemporary = temporary
	s.lastCallerAuthed = callerAuthenticated
	if s.patchFn != nil {
		return s.patchFn(ctx, patch, temporary, callerAuthenticated)
	}
	return RuntimeConfigMutationDTO{
		Result: ReloadResultDTO{
			Reloaded:          true,
			Applied:           []string{"log.level"},
			DeferredUntilIdle: []string{},
			RequiresRestart:   []string{},
		},
		Snapshot: sampleConfigSnapshotDTO(),
	}, nil, nil
}

func (s *stubRuntimeConfigStore) ResetConfig(ctx context.Context, keys []string, scope string, callerAuthenticated bool) (RuntimeConfigMutationDTO, func(), error) {
	s.resetCalls++
	s.lastKeys = slices.Clone(keys)
	s.lastScope = scope
	s.lastCallerAuthed = callerAuthenticated
	if s.resetFn != nil {
		return s.resetFn(ctx, keys, scope, callerAuthenticated)
	}
	return RuntimeConfigMutationDTO{
		Result: ReloadResultDTO{
			Reloaded:          true,
			Applied:           slices.Clone(keys),
			DeferredUntilIdle: []string{},
			RequiresRestart:   []string{},
		},
		Snapshot: sampleConfigSnapshotDTO(),
	}, nil, nil
}

func (s *stubRuntimeConfigStore) ReloadConfig(ctx context.Context, force, callerAuthenticated bool) (ReloadResultDTO, func(), error) {
	s.reloadCalls++
	s.lastForce = force
	s.lastCallerAuthed = callerAuthenticated
	if s.reloadFn != nil {
		return s.reloadFn(ctx, force, callerAuthenticated)
	}
	return ReloadResultDTO{
		Reloaded:          false,
		Unchanged:         true,
		Applied:           []string{},
		DeferredUntilIdle: []string{},
		RequiresRestart:   []string{},
	}, nil, nil
}

func sampleConfigSnapshotDTO() RuntimeConfigSnapshotDTO {
	return RuntimeConfigSnapshotDTO{
		Values: RuntimeConfigDTO{
			Proxy: ProxyConfigDTO{
				NoProxy: []string{},
				Rules:   []ProxyRuleDTO{},
			},
			Schedule: ScheduleConfigDTO{
				Windows: []RateWindowDTO{},
			},
			Network: NetworkConfigDTO{
				DNSServers: []string{},
			},
			BT: BitTorrentConfigDTO{
				TrackerSubscribeURLs: []string{},
			},
			Hooks: HooksConfigDTO{
				Webhooks: []WebhookConfigDTO{},
			},
			Download: DownloadConfigDTO{
				Header: []string{},
			},
		},
		Sources: map[string]string{"log.level": "default"},
		Schema: ConfigSchemaDTO{
			Version:  1,
			Sections: []string{"server", "log", "download"},
			Fields: []ConfigFieldSchemaDTO{
				{
					Key:        "log.level",
					Section:    "log",
					Tier:       "runtime",
					ValueKind:  "enum",
					Default:    jsontext.Value(`"info"`),
					EnumValues: []string{"debug", "info", "warn", "error"},
				},
				{
					Key:        "server.secret",
					Section:    "server",
					Tier:       "runtime",
					ValueKind:  "secret",
					HasSecret:  true,
					SecretKind: "scalar",
				},
			},
		},
		DBOverrides:      []string{},
		RuntimeOverrides: []string{},
		PendingFields:    []string{},
		BoundAddr:        "127.0.0.1:6800",
		ConfigFile:       "/etc/kakera.yaml",
		HasSecret:        true,
	}
}

func newConfigTestHandler(t *testing.T, cfg Config) *Handler {
	t.Helper()
	h, err := newHandlerWithBackend(cfg, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	t.Cleanup(func() { _ = h.Shutdown(context.Background()) })
	return h
}

func decodeAPIErrorBody(t *testing.T, raw []byte) APIError {
	t.Helper()
	var ae APIError
	if err := jsonv2.Unmarshal(raw, &ae); err != nil {
		t.Fatalf("unmarshal APIError from %q: %v", raw, err)
	}
	return ae
}

type recordingFlushWriter struct {
	header   http.Header
	status   int
	buf      bytes.Buffer
	writeErr error
	events   []string
}

func newRecordingFlushWriter(writeErr error) *recordingFlushWriter {
	return &recordingFlushWriter{
		header:   make(http.Header),
		writeErr: writeErr,
	}
}

func (w *recordingFlushWriter) Header() http.Header { return w.header }

func (w *recordingFlushWriter) WriteHeader(code int) {
	w.status = code
	w.events = append(w.events, fmt.Sprintf("header:%d", code))
}

func (w *recordingFlushWriter) Write(p []byte) (int, error) {
	w.events = append(w.events, "write")
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.buf.Write(p)
}

func (w *recordingFlushWriter) Flush() {
	w.events = append(w.events, "flush")
}

func TestRuntimeConfig_NilStoreReturns501AndOmitsVersionFlags(t *testing.T) {
	defer goleak.VerifyNone(t)
	h := newConfigTestHandler(t, Config{})

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/kakera/api/v1/config", ""},
		{http.MethodPatch, "/kakera/api/v1/config", `{"patch":{"log":{"level":"debug"}}}`},
		{http.MethodPost, "/kakera/api/v1/config/reset", `{"keys":["log.level"]}`},
		{http.MethodPost, "/kakera/api/v1/config/reload", `{}`},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s %s status = %d, want 501 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if ae := decodeAPIErrorBody(t, rec.Body.Bytes()); ae.Code != CodeNotConfigured {
			t.Errorf("%s %s code = %q, want %q", tc.method, tc.path, ae.Code, CodeNotConfigured)
		}
	}

	verRec := httptest.NewRecorder()
	h.ServeHTTP(verRec, httptest.NewRequest(http.MethodGet, "/kakera/api/v1/version", nil))
	if verRec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version status = %d, want 200", verRec.Code)
	}
	var ver VersionResponse
	if err := jsonv2.Unmarshal(verRec.Body.Bytes(), &ver); err != nil {
		t.Fatalf("unmarshal version: %v", err)
	}
	for _, flag := range []string{"runtime-config", "config-reload"} {
		if slices.Contains(ver.Features, flag) {
			t.Errorf("version features unexpectedly contains %q: %v", flag, ver.Features)
		}
	}
}

func TestRuntimeConfig_VersionFlagsAuthAndCallerAuthenticatedPropagation(t *testing.T) {
	defer goleak.VerifyNone(t)
	store := &stubRuntimeConfigStore{}
	const tok = "test-api-auth-token-01"
	h := newConfigTestHandler(t, Config{
		Secret:             secret.New(tok),
		RuntimeConfigStore: store,
	})

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/kakera/api/v1/config", ""},
		{http.MethodPatch, "/kakera/api/v1/config", `{"patch":{"log.level":"debug"}}`},
		{http.MethodPost, "/kakera/api/v1/config/reset", `{"keys":["log.level"]}`},
		{http.MethodPost, "/kakera/api/v1/config/reload", ""},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body)))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauth %s %s status = %d, want 401", rt.method, rt.path, rec.Code)
		}
		legacyReq := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
		legacyReq.Header.Set("X-Kakera-Token", tok)
		legacyRec := httptest.NewRecorder()
		h.ServeHTTP(legacyRec, legacyReq)
		if legacyRec.Code != http.StatusUnauthorized {
			t.Errorf("legacy header %s %s status = %d, want 401", rt.method, rt.path, legacyRec.Code)
		}
	}
	if store.getCalls+store.patchCalls+store.resetCalls+store.reloadCalls != 0 {
		t.Fatalf("store called on unauthenticated requests")
	}

	bearer := map[string]string{"Authorization": "Bearer " + tok}
	verRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", bearer)
	if verRec.Code != http.StatusOK {
		t.Fatalf("version status = %d, want 200", verRec.Code)
	}
	var ver VersionResponse
	if err := jsonv2.Unmarshal(verRec.Body.Bytes(), &ver); err != nil {
		t.Fatalf("unmarshal version: %v", err)
	}
	for _, flag := range []string{"runtime-config", "config-reload"} {
		if !slices.Contains(ver.Features, flag) {
			t.Errorf("version features missing %q: %v", flag, ver.Features)
		}
	}

	patchRec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/config", `{"patch":{"log.level":"debug"},"temporary":true}`, bearer)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch status = %d, want 200 (body=%s)", patchRec.Code, patchRec.Body.String())
	}
	if !store.lastTemporary || store.patchCalls != 1 || !store.lastCallerAuthed {
		t.Errorf("patch forwarding mismatch: calls=%d temp=%v authed=%v", store.patchCalls, store.lastTemporary, store.lastCallerAuthed)
	}

	store.lastCallerAuthed = false
	resetRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/config/reset", `{"keys":["log.level"]}`, bearer)
	if resetRec.Code != http.StatusOK || !store.lastCallerAuthed {
		t.Fatalf("reset with Bearer: status=%d authed=%v", resetRec.Code, store.lastCallerAuthed)
	}

	store.lastCallerAuthed = false
	reloadRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/config/reload", `{"force":true}`, bearer)
	if reloadRec.Code != http.StatusOK || !store.lastCallerAuthed || !store.lastForce {
		t.Fatalf("reload with Bearer: status=%d authed=%v force=%v", reloadRec.Code, store.lastCallerAuthed, store.lastForce)
	}

	// Clearing secret via UpdateRuntime flips callerAuthenticated to false.
	if err := h.UpdateRuntime(RuntimeUpdate{Secret: secret.None()}); err != nil {
		t.Fatalf("UpdateRuntime(clear secret): %v", err)
	}
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPatch, "/kakera/api/v1/config", `{"patch":{"log.level":"info"}}`},
		{http.MethodPost, "/kakera/api/v1/config/reset", `{"keys":["log.level"]}`},
		{http.MethodPost, "/kakera/api/v1/config/reload", `{}`},
	} {
		store.lastCallerAuthed = true
		rec := doAPIReq(t, h, tc.method, tc.path, tc.body, nil)
		if rec.Code != http.StatusOK || store.lastCallerAuthed {
			t.Fatalf("unauthenticated (no secret) %s %s: status=%d authed=%v, want (200, false)", tc.method, tc.path, rec.Code, store.lastCallerAuthed)
		}
	}
}

func TestRuntimeConfig_HappyPaths(t *testing.T) {
	defer goleak.VerifyNone(t)
	store := &stubRuntimeConfigStore{}
	h := newConfigTestHandler(t, Config{RuntimeConfigStore: store})

	assertRuntimeConfigGetAndPatch(t, h, store)
	assertRuntimeConfigResetAndReload(t, h, store)
}

func assertRuntimeConfigGetAndPatch(t *testing.T, h *Handler, store *stubRuntimeConfigStore) {
	t.Helper()
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/kakera/api/v1/config", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", getRec.Code)
	}
	bodyStr := getRec.Body.String()
	for _, removedKey := range []string{`"tier1_fields"`, `"read_only_fields"`, `"privileged_fields"`, `"has_rpc_secret"`} {
		if strings.Contains(bodyStr, removedKey) {
			t.Fatalf("GET /kakera/api/v1/config unexpectedly emitted removed field %s: %s", removedKey, bodyStr)
		}
	}
	var snap RuntimeConfigSnapshotDTO
	if err := jsonv2.Unmarshal(getRec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal GET snapshot: %v", err)
	}
	if snap.BoundAddr != "127.0.0.1:6800" || !snap.HasSecret || snap.Schema.Version != 1 || len(snap.Schema.Fields) != 2 {
		t.Errorf("unexpected snapshot: %+v", snap)
	}

	patchReq := httptest.NewRequest(http.MethodPatch, "/kakera/api/v1/config", strings.NewReader(`{"patch":{"log":{"level":"debug"}}}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	h.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d, want 200 (body=%s)", patchRec.Code, patchRec.Body.String())
	}
	if store.lastTemporary || store.lastCallerAuthed {
		t.Errorf("expected temporary=false and callerAuthenticated=false, got temp=%v authed=%v", store.lastTemporary, store.lastCallerAuthed)
	}
	var mut RuntimeConfigMutationDTO
	if err := jsonv2.Unmarshal(patchRec.Body.Bytes(), &mut); err != nil {
		t.Fatalf("unmarshal PATCH response: %v", err)
	}
	if !mut.Result.Reloaded || !slices.Equal(mut.Result.Applied, []string{"log.level"}) {
		t.Errorf("unexpected PATCH result: %+v", mut.Result)
	}
}

func assertRuntimeConfigResetAndReload(t *testing.T, h *Handler, store *stubRuntimeConfigStore) {
	t.Helper()
	resetReq := httptest.NewRequest(http.MethodPost, "/kakera/api/v1/config/reset", strings.NewReader(`{"keys":["log.level","bt.*"]}`))
	resetReq.Header.Set("Content-Type", "application/json")
	resetRec := httptest.NewRecorder()
	h.ServeHTTP(resetRec, resetReq)
	if resetRec.Code != http.StatusOK {
		t.Fatalf("RESET status = %d, want 200 (body=%s)", resetRec.Code, resetRec.Body.String())
	}
	if store.lastScope != "all" || !slices.Equal(store.lastKeys, []string{"log.level", "bt.*"}) || store.lastCallerAuthed {
		t.Errorf("RESET forwarding mismatch: scope=%q keys=%v authed=%v", store.lastScope, store.lastKeys, store.lastCallerAuthed)
	}

	resetEmptyScopeReq := httptest.NewRequest(http.MethodPost, "/kakera/api/v1/config/reset", strings.NewReader(`{"keys":["log.level"],"scope":""}`))
	resetEmptyScopeReq.Header.Set("Content-Type", "application/json")
	resetEmptyScope := httptest.NewRecorder()
	h.ServeHTTP(resetEmptyScope, resetEmptyScopeReq)
	if resetEmptyScope.Code != http.StatusOK || store.lastScope != "all" {
		t.Errorf("RESET empty scope: status=%d scope=%q", resetEmptyScope.Code, store.lastScope)
	}

	resetDBReq := httptest.NewRequest(http.MethodPost, "/kakera/api/v1/config/reset", strings.NewReader(`{"keys":["log.level"],"scope":"db"}`))
	resetDBReq.Header.Set("Content-Type", "application/json")
	resetDB := httptest.NewRecorder()
	h.ServeHTTP(resetDB, resetDBReq)
	if resetDB.Code != http.StatusOK || store.lastScope != "db" {
		t.Errorf("RESET db scope: status=%d scope=%q", resetDB.Code, store.lastScope)
	}

	for _, tc := range []struct {
		name    string
		nilBody bool
		body    string
		want    bool
	}{
		{"nilBody", true, "", false},
		{"empty", false, "", false},
		{"whitespace", false, "  \n\t ", false},
		{"emptyObj", false, "{}", false},
		{"forceFalse", false, `{"force":false}`, false},
		{"forceTrue", false, `{"force":true}`, true},
	} {
		var rdr io.Reader
		if !tc.nilBody {
			rdr = strings.NewReader(tc.body)
		}
		req := httptest.NewRequest(http.MethodPost, "/kakera/api/v1/config/reload", rdr)
		if tc.nilBody {
			req.Body = nil
		}
		if strings.TrimSpace(tc.body) != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("RELOAD %s status = %d, want 200 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
		if store.lastForce != tc.want || store.lastCallerAuthed {
			t.Errorf("RELOAD %s force=%v authed=%v, want (%v, false)", tc.name, store.lastForce, store.lastCallerAuthed, tc.want)
		}
	}
}

func TestRuntimeConfig_StrictDecodeAndSecretSafeErrors(t *testing.T) {
	defer goleak.VerifyNone(t)
	store := &stubRuntimeConfigStore{}
	h := newConfigTestHandler(t, Config{
		RuntimeConfigStore: store,
		MaxBodyBytes:       128,
	})
	const canary = "canary-value-9f8e7d6c"

	badBodies := []struct {
		name    string
		method  string
		path    string
		nilBody bool
		body    string
		wantSub string
	}{
		{"patch_nil_body", http.MethodPatch, "/kakera/api/v1/config", true, "", "invalid JSON request body"},
		{"patch_empty", http.MethodPatch, "/kakera/api/v1/config", false, "", "invalid JSON request body"},
		{"patch_ws", http.MethodPatch, "/kakera/api/v1/config", false, " \t\n ", "invalid JSON request body"},
		{"patch_null", http.MethodPatch, "/kakera/api/v1/config", false, "null", "invalid JSON request body"},
		{"patch_array", http.MethodPatch, "/kakera/api/v1/config", false, "[]", "invalid JSON request body"},
		{"patch_scalar", http.MethodPatch, "/kakera/api/v1/config", false, `"hello"`, "invalid JSON request body"},
		{"patch_missing_field", http.MethodPatch, "/kakera/api/v1/config", false, `{}`, "patch must be a non-empty"},
		{"patch_null_field", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":null}`, "patch must be a non-empty"},
		{"patch_empty_obj", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":{}}`, "patch must be a non-empty"},
		{"patch_wrong_type", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":"` + canary + `"}`, "invalid JSON request body"},
		{"patch_unknown_member", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":{"a":1},"` + canary + `":true}`, "invalid JSON request body"},
		{"patch_dup_top", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":{"a":1},"patch":{"a":"` + canary + `"}}`, "invalid JSON request body"},
		{"patch_dup_nested", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":{"log":{"level":"a","level":"` + canary + `"}}}`, "invalid JSON request body"},
		{"patch_malformed_secret", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":{"secret":"` + canary + `"`, "invalid JSON request body"},
		{"patch_trailing", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":{"a":1}} "` + canary + `"`, "invalid JSON request body"},
		{"patch_too_large", http.MethodPatch, "/kakera/api/v1/config", false, `{"patch":{"k":"` + strings.Repeat("a", 160) + `"}}`, "maximum size"},

		{"reset_nil_body", http.MethodPost, "/kakera/api/v1/config/reset", true, "", "invalid JSON request body"},
		{"reset_empty", http.MethodPost, "/kakera/api/v1/config/reset", false, "", "invalid JSON request body"},
		{"reset_ws", http.MethodPost, "/kakera/api/v1/config/reset", false, "   ", "invalid JSON request body"},
		{"reset_null", http.MethodPost, "/kakera/api/v1/config/reset", false, "null", "invalid JSON request body"},
		{"reset_array", http.MethodPost, "/kakera/api/v1/config/reset", false, `["log.level"]`, "invalid JSON request body"},
		{"reset_missing_keys", http.MethodPost, "/kakera/api/v1/config/reset", false, `{}`, "keys must be a non-empty"},
		{"reset_null_keys", http.MethodPost, "/kakera/api/v1/config/reset", false, `{"keys":null}`, "keys must be a non-empty"},
		{"reset_empty_keys", http.MethodPost, "/kakera/api/v1/config/reset", false, `{"keys":[]}`, "keys must be a non-empty"},
		{"reset_unknown", http.MethodPost, "/kakera/api/v1/config/reset", false, `{"keys":["a"],"` + canary + `":1}`, "invalid JSON request body"},
		{"reset_dup", http.MethodPost, "/kakera/api/v1/config/reset", false, `{"keys":["a"],"keys":["` + canary + `"]}`, "invalid JSON request body"},
		{"reset_malformed", http.MethodPost, "/kakera/api/v1/config/reset", false, `{"keys":["` + canary + `"`, "invalid JSON request body"},
		{"reset_too_large", http.MethodPost, "/kakera/api/v1/config/reset", false, `{"keys":["` + strings.Repeat("a", 160) + `"]}`, "maximum size"},

		{"reload_null", http.MethodPost, "/kakera/api/v1/config/reload", false, "null", "invalid JSON request body"},
		{"reload_array", http.MethodPost, "/kakera/api/v1/config/reload", false, "[]", "invalid JSON request body"},
		{"reload_scalar", http.MethodPost, "/kakera/api/v1/config/reload", false, "123", "invalid JSON request body"},
		{"reload_unknown", http.MethodPost, "/kakera/api/v1/config/reload", false, `{"` + canary + `":true}`, "invalid JSON request body"},
		{"reload_dup", http.MethodPost, "/kakera/api/v1/config/reload", false, `{"force":true,"force":false}`, "invalid JSON request body"},
		{"reload_wrong_type", http.MethodPost, "/kakera/api/v1/config/reload", false, `{"force":"` + canary + `"}`, "invalid JSON request body"},
		{"reload_malformed", http.MethodPost, "/kakera/api/v1/config/reload", false, `{"force":` + canary, "invalid JSON request body"},
		{"reload_too_large_ws", http.MethodPost, "/kakera/api/v1/config/reload", false, strings.Repeat(" ", 160), "maximum size"},
	}

	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.nilBody {
				req.Body = nil
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
			ae := decodeAPIErrorBody(t, rec.Body.Bytes())
			if ae.Code != CodeBadRequest {
				t.Errorf("code = %q, want %q", ae.Code, CodeBadRequest)
			}
			if !strings.Contains(ae.Message, tc.wantSub) {
				t.Errorf("message = %q, want substring %q", ae.Message, tc.wantSub)
			}
			if strings.Contains(rec.Body.String(), canary) {
				t.Errorf("response leaked raw request token: %s", rec.Body.String())
			}
		})
	}
	if store.patchCalls+store.resetCalls+store.reloadCalls != 0 {
		t.Errorf("store unexpectedly invoked: patch=%d reset=%d reload=%d", store.patchCalls, store.resetCalls, store.reloadCalls)
	}
}

func TestRuntimeConfig_ErrorMapping(t *testing.T) {
	defer goleak.VerifyNone(t)
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"bad_request", fmt.Errorf("%w: bad field", ErrBadRequest), http.StatusBadRequest, CodeBadRequest},
		{"forbidden", fmt.Errorf("%w: needs secret", ErrForbidden), http.StatusForbidden, CodeForbidden},
		{"config_locked", fmt.Errorf("%w: locked by env", ErrConfigLocked), http.StatusConflict, CodeConfigLocked},
		{"handler_closed", ErrHandlerClosed, http.StatusServiceUnavailable, CodeServiceUnavailable},
		{"engine_closed", engine.ErrEngineClosed, http.StatusServiceUnavailable, CodeEngineClosed},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, CodeRequestTimeout},
		{"canceled", context.Canceled, http.StatusRequestTimeout, CodeRequestCanceled},
		{"internal", errors.New("boom"), http.StatusInternalServerError, CodeInternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubRuntimeConfigStore{
				getFn: func(context.Context) (RuntimeConfigSnapshotDTO, error) { return RuntimeConfigSnapshotDTO{}, tc.err },
			}
			h := newConfigTestHandler(t, Config{RuntimeConfigStore: store})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kakera/api/v1/config", nil))
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if ae := decodeAPIErrorBody(t, rec.Body.Bytes()); ae.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", ae.Code, tc.wantCode)
			}
		})
	}
}

func TestRuntimeConfig_PostWriteOrderAndDisconnect(t *testing.T) {
	defer goleak.VerifyNone(t)

	type endpoint struct {
		name   string
		method string
		path   string
		body   string
	}
	endpoints := []endpoint{
		{"patch", http.MethodPatch, "/kakera/api/v1/config", `{"patch":{"api.enabled":false}}`},
		{"reset", http.MethodPost, "/kakera/api/v1/config/reset", `{"keys":["api.enabled"]}`},
		{"reload", http.MethodPost, "/kakera/api/v1/config/reload", `{}`},
	}
	scenarios := []struct {
		name       string
		storeErr   error
		writeErr   error
		wantStatus int
	}{
		{"ok", nil, nil, http.StatusOK},
		{"partial_commit_error", errors.New("network reload failed"), nil, http.StatusInternalServerError},
		{"client_disconnect", nil, io.ErrClosedPipe, http.StatusOK},
	}

	for _, ep := range endpoints {
		for _, sc := range scenarios {
			t.Run(ep.name+"/"+sc.name, func(t *testing.T) {
				fw := newRecordingFlushWriter(sc.writeErr)
				postWriteCalls := 0
				pw := func() {
					postWriteCalls++
					fw.events = append(fw.events, "postWrite")
				}
				store := &stubRuntimeConfigStore{
					patchFn: func(context.Context, map[string]jsontext.Value, bool, bool) (RuntimeConfigMutationDTO, func(), error) {
						return RuntimeConfigMutationDTO{}, pw, sc.storeErr
					},
					resetFn: func(context.Context, []string, string, bool) (RuntimeConfigMutationDTO, func(), error) {
						return RuntimeConfigMutationDTO{}, pw, sc.storeErr
					},
					reloadFn: func(context.Context, bool, bool) (ReloadResultDTO, func(), error) {
						return ReloadResultDTO{}, pw, sc.storeErr
					},
				}
				h := newConfigTestHandler(t, Config{RuntimeConfigStore: store})
				req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
				req.Header.Set("Content-Type", "application/json")
				h.ServeHTTP(fw, req)

				if fw.status != sc.wantStatus {
					t.Errorf("status = %d, want %d", fw.status, sc.wantStatus)
				}
				if postWriteCalls != 1 {
					t.Fatalf("postWriteCalls = %d, want 1", postWriteCalls)
				}
				wantEvents := []string{fmt.Sprintf("header:%d", sc.wantStatus), "write", "flush", "postWrite"}
				if !slices.Equal(fw.events, wantEvents) {
					t.Errorf("events = %v, want %v", fw.events, wantEvents)
				}
			})
		}
	}
}

func TestRuntimeConfigDTO_Exact163FieldsAndWebhookMaxRetries(t *testing.T) {
	defer goleak.VerifyNone(t)

	raw, err := jsonv2.Marshal(RuntimeConfigDTO{})
	if err != nil {
		t.Fatalf("marshal RuntimeConfigDTO: %v", err)
	}
	var tree map[string]any
	if err := jsonv2.Unmarshal(raw, &tree); err != nil {
		t.Fatalf("unmarshal tree: %v", err)
	}
	var got []string
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			full := k
			if prefix != "" {
				full = prefix + "." + k
			}
			if sub, ok := v.(map[string]any); ok {
				walk(full, sub)
				continue
			}
			got = append(got, full)
		}
	}
	walk("", tree)
	slices.Sort(got)

	want := []string{
		"api.enable_metrics",
		"api.enable_pprof",
		"api.enabled",
		"automation.enabled",
		"automation.relocate.enabled",
		"automation.relocate.event_debounce",
		"automation.relocate.history_retention_days",
		"automation.relocate.http_timeout",
		"automation.relocate.max_response_bytes",
		"automation.relocate.poll_interval",
		"automation.relocate.rules",
		"automation.relocate.settle_delay",
		"automation.rss.default_interval",
		"automation.rss.enabled",
		"automation.rss.fetch_timeout",
		"automation.rss.max_concurrent_fetches",
		"automation.rss.max_feed_bytes",
		"automation.rss.max_items_per_feed",
		"automation.rss.min_interval",
		"automation.rss.seen_retention_days",
		"automation.watch.dirs",
		"automation.watch.enabled",
		"automation.watch.max_file_size",
		"automation.watch.poll_interval",
		"automation.watch.settle_delay",
		"bt.anti_leech.allowed_cidrs",
		"bt.anti_leech.allowed_client_names",
		"bt.anti_leech.allowed_peer_ids",
		"bt.anti_leech.ban_ttl",
		"bt.anti_leech.blocked_cidrs",
		"bt.anti_leech.blocked_client_names",
		"bt.anti_leech.blocked_peer_ids",
		"bt.anti_leech.enabled",
		"bt.anti_leech.ignore_private_ips",
		"bt.anti_leech.max_progress_diff",
		"bt.anti_leech.max_rewind_diff",
		"bt.anti_leech.max_unreported_bytes",
		"bt.anti_leech.max_upload_ratio",
		"bt.anti_leech.min_torrent_size",
		"bt.anti_leech.min_upload_bytes",
		"bt.anti_leech.mode",
		"bt.anti_leech.persist_bans",
		"bt.anti_leech.progress_cheat_enabled",
		"bt.anti_leech.rule_refresh_interval",
		"bt.anti_leech.rule_subscribe_urls",
		"bt.anti_leech.stall_upload_min_bytes",
		"bt.anti_leech.stall_upload_pause_enabled",
		"bt.anti_leech.stall_upload_timeout",
		"bt.anti_leech.strict_tit_for_tat",
		"bt.anti_leech.use_builtin_rules",
		"bt.enable_dht",
		"bt.enable_lpd",
		"bt.enable_pex",
		"bt.enable_port_forwarding",
		"bt.enabled",
		"bt.listen_port",
		"bt.peer_id_prefix",
		"bt.tracker_refresh_interval",
		"bt.tracker_subscribe_urls",
		"bt.user_agent",
		"compat.aria2.allow_shutdown",
		"compat.aria2.enabled",
		"compat.aria2.path_prefix",
		"compat.aria2.secret",
		"compat.qbittorrent.enabled",
		"compat.qbittorrent.password",
		"compat.qbittorrent.path_prefix",
		"compat.qbittorrent.username",
		"compat.transmission.enabled",
		"compat.transmission.password",
		"compat.transmission.path_prefix",
		"compat.transmission.username",
		"download.allow_overwrite",
		"download.auto_file_renaming",
		"download.bt_sequential",
		"download.check_certificate",
		"download.connect_timeout",
		"download.continue",
		"download.header",
		"download.lowest_speed_limit",
		"download.max_concurrent_downloads",
		"download.max_connection_per_server",
		"download.max_download_limit",
		"download.max_overall_download_limit",
		"download.max_overall_upload_limit",
		"download.max_tries",
		"download.max_upload_limit",
		"download.min_split_size",
		"download.referer",
		"download.retry_wait",
		"download.seed_ratio",
		"download.seed_time",
		"download.split",
		"download.timeout",
		"download.user_agent",
		"extproto.s3.access_key_id",
		"extproto.s3.endpoint",
		"extproto.s3.region",
		"extproto.s3.secret_access_key",
		"extproto.s3.skip_verify_tls",
		"extproto.s3.use_path_style",
		"extproto.sftp.known_hosts_file",
		"extproto.sftp.passphrase",
		"extproto.sftp.password",
		"extproto.sftp.private_key_file",
		"extproto.sftp.username",
		"hooks.on_bt_download_complete",
		"hooks.on_download_complete",
		"hooks.on_download_error",
		"hooks.on_download_pause",
		"hooks.on_download_start",
		"hooks.on_download_stop",
		"hooks.shell_timeout",
		"hooks.webhooks",
		"log.file",
		"log.format",
		"log.level",
		"log.max_backups",
		"log.max_size",
		"network.cookies_file",
		"network.dns_servers",
		"network.doh_url",
		"network.enable_http3",
		"network.ip_preference",
		"network.netrc_enabled",
		"network.netrc_path",
		"proxy.all_proxy",
		"proxy.no_proxy",
		"proxy.rules",
		"schedule.default_limit",
		"schedule.enabled",
		"schedule.windows",
		"server.cors_allow_origin",
		"server.listen_addr",
		"server.listen_port",
		"server.secret",
		"server.tls_cert",
		"server.tls_key",
		"storage.auto_resume",
		"storage.db_name",
		"storage.dir",
		"storage.disk_block_size",
		"storage.disk_buffer_budget",
		"storage.disk_space_check_interval",
		"storage.disk_space_min_free",
		"storage.duplicate_policy",
		"storage.history_cleanup_interval",
		"storage.history_cleanup_scope",
		"storage.history_max_age_days",
		"storage.history_max_items",
		"storage.part_suffix",
		"storage.state_dir",
		"storage.temp_dir",
		"streaming.audio_languages",
		"streaming.dash_enabled",
		"streaming.hls_live_from_start",
		"streaming.hls_live_max_bytes",
		"streaming.hls_live_max_duration",
		"streaming.hls_live_stall_timeout",
		"streaming.subtitle_languages",
		"streaming.track_selection",
		"webui.dir",
		"webui.enabled",
	}
	if len(want) != 163 {
		t.Fatalf("internal test bug: want has %d keys, expected 163", len(want))
	}
	if !slices.Equal(got, want) {
		t.Errorf("RuntimeConfigDTO JSON keys mismatch:\ngot  (%d): %v\nwant (%d): %v", len(got), got, len(want), want)
	}

	zero := 0
	three := 3
	for _, tc := range []struct {
		name string
		ptr  *int
		want string
	}{
		{"nil", nil, ""},
		{"zero", &zero, `"max_retries":0`},
		{"three", &three, `"max_retries":3`},
	} {
		wh := WebhookConfigDTO{
			URL:           "https://hooks.example.com",
			Headers:       map[string]string{},
			Events:        []string{},
			Timeout:       "10s",
			MaxRetries:    tc.ptr,
			RetryBaseWait: "1s",
		}
		b, err := jsonv2.Marshal(wh)
		if err != nil {
			t.Fatalf("marshal webhook %s: %v", tc.name, err)
		}
		s := string(b)
		if tc.want == "" {
			if strings.Contains(s, "max_retries") {
				t.Errorf("webhook nil max_retries unexpectedly emitted: %s", s)
			}
		} else if !strings.Contains(s, tc.want) {
			t.Errorf("webhook %s missing %s in %s", tc.name, tc.want, s)
		}
		if !strings.Contains(s, `"secret":""`) || !strings.Contains(s, `"headers":{}`) || !strings.Contains(s, `"events":[]`) {
			t.Errorf("webhook %s missing deterministic empty fields: %s", tc.name, s)
		}
	}
}
