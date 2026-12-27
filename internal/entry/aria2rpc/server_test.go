package aria2rpc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
	"go.uber.org/goleak"
)

func mustCallRPCOK[T any](t *testing.T, h http.Handler, method, paramsJSON string) T {
	t.Helper()
	rec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"1","method":"`+method+`","params":`+paramsJSON+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s HTTP status = %d, body=%s", method, rec.Code, rec.Body.String())
	}
	var env struct {
		Result jsontext.Value `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("%s unmarshal envelope: %v (body=%s)", method, err, rec.Body.String())
	}
	if env.Error != nil {
		t.Fatalf("%s unexpected RPC error: %+v", method, env.Error)
	}
	var out T
	if err := jsonv2.Unmarshal(env.Result, &out); err != nil {
		t.Fatalf("%s unmarshal result %s: %v", method, string(env.Result), err)
	}
	return out
}

func TestHandler_FailClosedValidationPathRoutingAndLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero Handler
	if zero.IsValid() {
		t.Fatal("zero Handler must be invalid")
	}
	rec := postJSONRPC(t, &zero, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("zero.ServeHTTP status = %d, want 503", rec.Code)
	}
	if err := zero.Shutdown(context.Background()); err != nil {
		t.Fatalf("zero.Shutdown = %v, want nil", err)
	}

	assertInvalidHandlerConfigs(t)
	assertHandlerRoutingAndShutdownLifecycle(t)
}

func assertInvalidHandlerConfigs(t *testing.T) {
	t.Helper()
	if _, err := NewHandler(Config{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewHandler(nil Engine) = %v, want ErrInvalidConfig", err)
	}
	var zeroEngine engine.Engine
	if _, err := NewHandler(Config{Engine: &zeroEngine}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewHandler(zero Engine) = %v, want ErrInvalidConfig", err)
	}
	fb := newFakeBackend(t)
	if _, err := newHandlerWithBackend(Config{MaxBodyBytes: -1}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative MaxBodyBytes = %v, want ErrInvalidConfig", err)
	}
	if _, err := newHandlerWithBackend(Config{CORSAllowOrigin: "https://a\r\nX-Injected: 1"}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("CRLF CORS = %v, want ErrInvalidConfig", err)
	}
}

func assertHandlerRoutingAndShutdownLifecycle(t *testing.T) {
	t.Helper()
	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{
		Credentials: compat.Credentials{Password: secret.New("ephemeral-secret")},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	if !h.IsValid() {
		t.Fatal("constructed Handler must report IsValid() == true")
	}

	for _, nonRPCPath := range []string{"/", "/healthz", "/api/v2/health", "/metrics", "/debug/pprof/"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, nonRPCPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404 (pure /jsonrpc handler)", nonRPCPath, rec.Code)
		}
	}

	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	authReq, creds := h.currentCreds()
	if !authReq || creds.AuthRequired() {
		t.Fatalf("Shutdown must clear creds while preserving authRequired=true (authReq=%v credsReq=%v)", authReq, creds.AuthRequired())
	}
	if err := h.verifySecretCandidate("ephemeral-secret"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("verifySecretCandidate after Shutdown = %v, want ErrUnauthorized", err)
	}
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}

	postAfter := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`)
	if postAfter.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /jsonrpc after Shutdown = %d, want 503", postAfter.Code)
	}
	wsAfter := httptest.NewRecorder()
	h.ServeHTTP(wsAfter, httptest.NewRequest(http.MethodGet, "/jsonrpc", nil))
	if wsAfter.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /jsonrpc after Shutdown = %d, want 503", wsAfter.Code)
	}
}

func TestHandler_CORSMethodsBodyLimitAndSecretAuthNoEcho(t *testing.T) {
	defer goleak.VerifyNone(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{
		Credentials:     compat.Credentials{Password: secret.New("correct-rpc-secret")},
		CORSAllowOrigin: "https://ariang.local",
		MaxBodyBytes:    256,
		Logger:          logger,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	optReq := httptest.NewRequest(http.MethodOptions, "/jsonrpc", nil)
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent ||
		optRec.Header().Get("Access-Control-Allow-Origin") != "https://ariang.local" ||
		optRec.Header().Get("Access-Control-Allow-Methods") != "POST, GET, OPTIONS" ||
		optRec.Header().Get("Access-Control-Allow-Headers") != "Content-Type, Authorization" {
		t.Fatalf("unexpected CORS preflight: status=%d hdr=%v", optRec.Code, optRec.Header())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/jsonrpc", nil)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /jsonrpc status = %d, want 405", delRec.Code)
	}

	oversized := `{"jsonrpc":"2.0","id":"big","method":"aria2.addUri","params":[["https://example.com/` + strings.Repeat("a", 300) + `"]]}`
	if bigRec := postJSONRPC(t, h, oversized); bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", bigRec.Code)
	}

	for _, payload := range []string{
		`{"jsonrpc":"2.0","id":"a1","method":"aria2.getVersion","params":[]}`,
		`{"jsonrpc":"2.0","id":"a2","method":"aria2.getVersion","params":["token:WRONG-TOKEN-9999"]}`,
		`{"jsonrpc":"2.0","id":"a3","method":"aria2.getVersion","params":["not-a-token-prefix"]}`,
	} {
		rec := postJSONRPC(t, h, payload)
		if strings.Contains(rec.Body.String(), "WRONG-TOKEN-9999") || strings.Contains(rec.Body.String(), "correct-rpc-secret") {
			t.Fatalf("response leaked token: %s", rec.Body.String())
		}
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeAria2Unauthorized || rpcErr.Message != "Unauthorized" {
			t.Fatalf("expected Unauthorized, got %+v", rpcErr)
		}
	}
	if strings.Contains(logBuf.String(), "WRONG-TOKEN-9999") || strings.Contains(logBuf.String(), "correct-rpc-secret") {
		t.Fatalf("logs leaked token: %s", logBuf.String())
	}
}

func TestRPC_ParseAria2GID_Contract(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	existingID := mustParseTestTaskID(t, "0000000000000042")
	fb.seedTask(t, task.Task{ID: existingID, State: task.StatePending, Name: "ok.bin", URIs: []string{"https://example.com/ok.bin"}})
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	for _, invalid := range []string{
		"",
		"123",
		"0000000000000001a",
		"000000000000000g",
		"000000000000000A",
		"0000000000000000",
	} {
		rec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"inv","method":"aria2.tellStatus","params":[`+strconv.Quote(invalid)+`]}`)
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeAria2InvalidOption {
			t.Errorf("tellStatus(%q) code = %d, want %d (CodeAria2InvalidOption)", invalid, rpcErr.Code, CodeAria2InvalidOption)
		}
	}

	for _, highNibble := range []string{
		"8000000000000000",
		"9abcdef012345678",
		"ffffffffffffffff",
	} {
		rec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"hi","method":"aria2.tellStatus","params":[`+strconv.Quote(highNibble)+`]}`)
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeAria2NotFound {
			t.Errorf("tellStatus(%q) code = %d, want %d (CodeAria2NotFound)", highNibble, rpcErr.Code, CodeAria2NotFound)
		}
	}

	st := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+existingID.String()+`",["gid"]]`)
	if st["gid"] != existingID.String() {
		t.Fatalf("tellStatus existing = %+v, want %s", st, existingID)
	}
	absentRec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"abs","method":"aria2.tellStatus","params":["7fffffffffffffff"]}`)
	if _, rpcErr := decodeRPCError(t, absentRec.Body.Bytes()); rpcErr.Code != CodeAria2NotFound {
		t.Fatalf("tellStatus(absent valid TaskID) = %+v, want NotFound (3)", rpcErr)
	}
}

func TestRPC_TellStopped_OutOfOrderCompletionTimestampSort(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	base := time.Unix(1700001000, 0).UTC()
	// IDs deliberately opposite to completion order so sorting by ID would fail this test.
	idOldest := fb.seedTask(t, task.Task{
		ID:          mustParseTestTaskID(t, "0000000000000040"),
		State:       task.StateCompleted,
		Name:        "oldest.bin",
		UpdatedAt:   base.Add(10 * time.Second),
		CompletedAt: algebraic.Some(base.Add(10 * time.Second)),
	})
	idMiddleFallback := fb.seedTask(t, task.Task{
		ID:        mustParseTestTaskID(t, "0000000000000030"),
		State:     task.StateError,
		ErrorKind: task.ErrorNetwork,
		Name:      "middle-fallback.bin",
		UpdatedAt: base.Add(20 * time.Second),
	})
	// Force CompletedAt=None to verify CompletedAt.OrElse(UpdatedAt) and tie-break.
	fb.tasks[idMiddleFallback].CompletedAt = algebraic.None[time.Time]()

	idMiddleCompleted := fb.seedTask(t, task.Task{
		ID:          mustParseTestTaskID(t, "0000000000000020"),
		State:       task.StateCompleted,
		Name:        "middle-completed.bin",
		UpdatedAt:   base.Add(20 * time.Second),
		CompletedAt: algebraic.Some(base.Add(20 * time.Second)),
	})
	idNewest := fb.seedTask(t, task.Task{
		ID:          mustParseTestTaskID(t, "0000000000000010"),
		State:       task.StateRemoved,
		Name:        "newest.bin",
		UpdatedAt:   base.Add(30 * time.Second),
		CompletedAt: algebraic.Some(base.Add(30 * time.Second)),
	})

	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	asc := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellStopped", `[0, 10, ["gid"]]`)
	wantAsc := []string{idOldest.String(), idMiddleFallback.String(), idMiddleCompleted.String(), idNewest.String()}
	gotAsc := extractStatusGIDs(asc)
	if !slices.Equal(gotAsc, wantAsc) {
		t.Fatalf("tellStopped(0,10) = %v, want ascending completion order %v", gotAsc, wantAsc)
	}

	desc := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellStopped", `[-1, 10, ["gid"]]`)
	wantDesc := []string{idNewest.String(), idMiddleCompleted.String(), idMiddleFallback.String(), idOldest.String()}
	gotDesc := extractStatusGIDs(desc)
	if !slices.Equal(gotDesc, wantDesc) {
		t.Fatalf("tellStopped(-1,10) = %v, want newest-first %v", gotDesc, wantDesc)
	}
}

func extractStatusGIDs(items []map[string]any) []string {
	out := make([]string, len(items))
	for i, m := range items {
		out[i], _ = m["gid"].(string)
	}
	return out
}

func TestRPC_ChangeURI_InternalizedValidationAndShortCircuit(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	httpID := fb.seedTask(t, task.Task{
		State: task.StateActive,
		Name:  "file.bin",
		URIs:  []string{"https://m1.example.com/file.bin"},
	})
	finID := fb.seedTask(t, task.Task{
		State: task.StateFinalizing,
		Name:  "fin.bin",
		URIs:  []string{"https://m1.example.com/fin.bin"},
	})
	doneID := fb.seedTask(t, task.Task{
		State: task.StateCompleted,
		Name:  "done.bin",
		URIs:  []string{"https://m1.example.com/done.bin"},
	})
	ih, _ := task.ParseInfoHash(strings.Repeat("ab", 20))
	btID := fb.seedTask(t, task.Task{
		Protocol: task.ProtocolBitTorrent,
		State:    task.StateActive,
		Name:     "tor.bin",
		InfoHash: algebraic.Some(ih),
		URIs:     []string{"https://ws.example.com/tor.bin"},
	})

	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"1","method":"aria2.changeUri","params":["`+finID.String()+`",1,[],["https://m2.example.com/fin.bin"]]}`, CodeAria2NotInterruptible, "finalizing")
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"2","method":"aria2.changeUri","params":["`+doneID.String()+`",1,[],["https://m2.example.com/done.bin"]]}`, CodeAria2IllegalState, "completed")
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"3","method":"aria2.changeUri","params":["`+httpID.String()+`",2,[],[]]}`, CodeAria2InvalidOption, "fileIndex out of range")
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"4a","method":"aria2.changeUri","params":["`+httpID.String()+`",1,[],[""]]}`, CodeAria2InvalidURI, "empty addUri")
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"4b","method":"aria2.changeUri","params":["`+httpID.String()+`",1,[],["https://bad.example.com/\r\nx"]]}`, CodeAria2InvalidURI, "ctrl addUri")
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"5","method":"aria2.changeUri","params":["`+httpID.String()+`",1,["https://m1.example.com/file.bin"],[]]}`, CodeAria2InvalidURI, "http empty uris")
	if fb.updateURICalls != 0 {
		t.Fatalf("pre-validation rejections invoked UpdateURIs %d times, want 0", fb.updateURICalls)
	}
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"4c","method":"aria2.changeUri","params":["`+httpID.String()+`",1,[],["not-a-valid-uri"]]}`, CodeAria2InvalidURI, "backend scheme reject")
	fb.updateURICalls = 0

	noopCounts := mustCallRPCOK[[2]int](t, h, "aria2.changeUri", `["`+httpID.String()+`",1,["https://absent.example.com/file.bin"],[]]`)
	if noopCounts != [2]int{0, 0} || fb.updateURICalls != 0 {
		t.Fatalf("zero-change changeUri = (%v, updateCalls=%d), want ([0 0], 0)", noopCounts, fb.updateURICalls)
	}

	btCounts := mustCallRPCOK[[2]int](t, h, "aria2.changeUri", `["`+btID.String()+`",1,["https://ws.example.com/tor.bin"],[]]`)
	if btCounts != [2]int{1, 0} || fb.updateURICalls != 1 || len(fb.tasks[btID].URIs) != 0 {
		t.Fatalf("BT delete-all-webseeds = (%v, calls=%d, uris=%v), want ([1 0], 1, [])", btCounts, fb.updateURICalls, fb.tasks[btID].URIs)
	}
}

func TestRPC_AllowShutdownDefaultFalse(t *testing.T) {
	defer goleak.VerifyNone(t)

	var fired atomic.Bool
	h, err := newHandlerWithBackend(Config{
		OnShutdown: func(bool) { fired.Store(true) },
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"1","method":"aria2.shutdown"}`, CodeAria2Unauthorized, "default shutdown")
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"2","method":"aria2.forceShutdown"}`, CodeAria2Unauthorized, "default forceShutdown")
	if fired.Load() {
		t.Fatal("OnShutdown must not fire when AllowShutdown defaults to false")
	}
}

func TestRPC_QueueInspectionAndPagination(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb, activeID, _ := seedRichFakeBackend(t)
	h, err := newHandlerWithBackend(Config{BuildVersion: "1.37.0-Kakera"}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	w1 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w1.bin"], {"out":"w1.bin","max-download-limit":"500K","header":["X-A: 1"]}]`)
	w2 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w2.bin"], {"out":"w2.bin"}]`)
	w3 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w3.bin"], {"out":"w3.bin"}, 0]`)

	waitingPos := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellWaiting", `[0, 2, ["gid", "status"]]`)
	if len(waitingPos) != 2 || waitingPos[0]["gid"] != w3 || waitingPos[1]["gid"] != w1 {
		t.Fatalf("tellWaiting(0,2) = %+v, want [%s, %s]", waitingPos, w3, w1)
	}
	waitingNeg := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellWaiting", `[-1, 2, ["gid"]]`)
	if len(waitingNeg) != 2 || waitingNeg[0]["gid"] != w2 || waitingNeg[1]["gid"] != w1 {
		t.Fatalf("tellWaiting(-1,2) = %+v, want [%s, %s]", waitingNeg, w2, w1)
	}

	if pos := mustCallRPCOK[int](t, h, "aria2.changePosition", `["`+w2+`", 0, "POS_SET"]`); pos != 0 {
		t.Fatalf("changePosition POS_SET = %d, want 0", pos)
	}
	if pos := mustCallRPCOK[int](t, h, "aria2.changePosition", `["`+w2+`", 1, "POS_CUR"]`); pos != 1 {
		t.Fatalf("changePosition POS_CUR = %d, want 1", pos)
	}
	if pos := mustCallRPCOK[int](t, h, "aria2.changePosition", `["`+w2+`", 0, "POS_END"]`); pos != 2 {
		t.Fatalf("changePosition POS_END = %d, want 2", pos)
	}

	actives := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellActive", `[]`)
	if len(actives) != 1 || actives[0]["gid"] != activeID.String() || actives[0]["bitfield"] != "80" {
		t.Fatalf("tellActive unexpected: %+v", actives)
	}
	proj := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+activeID.String()+`", ["gid", "bitfield", "pieceLength", "numPieces"]]`)
	if len(proj) != 4 || proj["bitfield"] != "80" || proj["numPieces"] != "2" {
		t.Fatalf("tellStatus projection mismatch: %+v", proj)
	}
	files := mustCallRPCOK[[]FileDTO](t, h, "aria2.getFiles", `["`+activeID.String()+`"]`)
	if len(files) != 1 || files[0].Index != "1" || files[0].Path != "/downloads/movie.mkv" || files[0].Selected != "true" {
		t.Fatalf("getFiles = %+v", files)
	}
	activeURIs := mustCallRPCOK[[]URIDTO](t, h, "aria2.getUris", `["`+activeID.String()+`"]`)
	waitingURIs := mustCallRPCOK[[]URIDTO](t, h, "aria2.getUris", `["`+w1+`"]`)
	if len(activeURIs) != 1 || activeURIs[0].Status != "used" || len(waitingURIs) != 1 || waitingURIs[0].Status != "waiting" {
		t.Fatalf("getUris mismatch: active=%+v waiting=%+v", activeURIs, waitingURIs)
	}
	gstat := mustCallRPCOK[GlobalStatDTO](t, h, "aria2.getGlobalStat", `[]`)
	if gstat.DownloadSpeed != "250000" || gstat.UploadSpeed != "1000" ||
		gstat.NumActive != "1" || gstat.NumWaiting != "3" || gstat.NumStopped != "3" || gstat.NumStoppedTotal != "3" {
		t.Fatalf("unexpected GlobalStatDTO: %+v", gstat)
	}
}

func TestRPC_TaskControlsOptionsAndStoppedHistory(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb, activeID, stoppedIDs := seedRichFakeBackend(t)
	bridge := newFakeConfigBridge()
	bridge.snap.AllProxy = "http://u:secretpass@proxy.local:8080"
	h, err := newHandlerWithBackend(Config{
		BuildVersion: "1.37.0-Kakera",
		GlobalConfig: bridge,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	w1 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w1.bin"], {"max-download-limit":"500K"}]`)
	w2 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w2.bin"]]`)
	w3 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w3.bin"]]`)

	ver := mustCallRPCOK[VersionDTO](t, h, "aria2.getVersion", `[]`)
	wantFeatures := []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink"}
	if ver.Version != "1.37.0-Kakera" || !slices.Equal(ver.EnabledFeatures, wantFeatures) {
		t.Fatalf("getVersion = %+v, want features %v", ver, wantFeatures)
	}
	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if strings.Contains(gopts["all-proxy"], "secretpass") || gopts["all-proxy"] != "http://[REDACTED]@proxy.local:8080" {
		t.Fatalf("getGlobalOption all-proxy unexpected: %+v", gopts["all-proxy"])
	}
	if ok := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"max-overall-download-limit":"2M","max-concurrent-downloads":"10"}]`); ok != "OK" {
		t.Fatalf("changeGlobalOption = %q", ok)
	}
	gopts = mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if gopts["max-overall-download-limit"] != "2097152" || gopts["max-concurrent-downloads"] != "10" {
		t.Fatalf("getGlobalOption after change = %+v", gopts)
	}
	if ok := mustCallRPCOK[string](t, h, "aria2.changeOption", `["`+w1+`", {"max-download-limit":"0"}]`); ok != "OK" {
		t.Fatalf("changeOption = %q", ok)
	}
	if topts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+w1+`"]`); topts["max-download-limit"] != "0" {
		t.Fatalf("getOption after change to 0 = %+v", topts)
	}

	if g := mustCallRPCOK[string](t, h, "aria2.pause", `["`+activeID.String()+`"]`); g != activeID.String() {
		t.Fatalf("pause = %q", g)
	}
	if g := mustCallRPCOK[string](t, h, "aria2.unpause", `["`+activeID.String()+`"]`); g != activeID.String() {
		t.Fatalf("unpause = %q", g)
	}
	if g := mustCallRPCOK[string](t, h, "aria2.forcePause", `["`+w1+`"]`); g != w1 {
		t.Fatalf("forcePause = %q", g)
	}
	if g := mustCallRPCOK[string](t, h, "aria2.remove", `["`+w2+`"]`); g != w2 {
		t.Fatalf("remove = %q", g)
	}
	if g := mustCallRPCOK[string](t, h, "aria2.forceRemove", `["`+w3+`"]`); g != w3 {
		t.Fatalf("forceRemove = %q", g)
	}

	stoppedNeg := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellStopped", `[-1, 3, ["gid", "status"]]`)
	if len(stoppedNeg) != 3 || stoppedNeg[0]["gid"] != w3 || stoppedNeg[1]["gid"] != w2 || stoppedNeg[2]["gid"] != stoppedIDs[2].String() {
		t.Fatalf("tellStopped(-1,3) = %+v", stoppedNeg)
	}
	errStatus := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+stoppedIDs[1].String()+`"]`)
	if errStatus["errorCode"] != "3" || strings.Contains(errStatus["errorMessage"].(string), ":p@") {
		t.Fatalf("stop2 error fields unexpected: %+v", errStatus)
	}
	if ok := mustCallRPCOK[string](t, h, "aria2.removeDownloadResult", `["`+stoppedIDs[0].String()+`"]`); ok != "OK" {
		t.Fatalf("removeDownloadResult = %q", ok)
	}
	if ok := mustCallRPCOK[string](t, h, "aria2.purgeDownloadResult", `[]`); ok != "OK" {
		t.Fatalf("purgeDownloadResult = %q", ok)
	}
	if after := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellStopped", `[0, 10]`); len(after) != 0 {
		t.Fatalf("tellStopped after purge = %+v, want empty", after)
	}
}

func TestRPC_InvalidMethodParamsAndEngineBackendFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	cases := []struct {
		name     string
		body     string
		wantCode int
	}{
		{"addUri_bad_pos", `{"jsonrpc":"2.0","id":"1","method":"aria2.addUri","params":[["https://e.co/a"],{},-1]}`, CodeInvalidParams},
		{"tellStatus_bad_gid", `{"jsonrpc":"2.0","id":"1","method":"aria2.tellStatus","params":["not-a-gid"]}`, CodeAria2InvalidOption},
		{"changePos_bad_how", `{"jsonrpc":"2.0","id":"1","method":"aria2.changePosition","params":["0000000000000001",0,"POS_BAD"]}`, CodeInvalidParams},
		{"getVersion_extra_arg", `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":["extra"]}`, CodeInvalidParams},
	}
	for _, tc := range cases {
		rec := postJSONRPC(t, h, tc.body)
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != tc.wantCode {
			t.Errorf("%s: code = %d, want %d (msg=%q)", tc.name, rpcErr.Code, tc.wantCode, rpcErr.Message)
		}
	}

	var zeroEng engine.Engine
	eb := engineBackend{eng: &zeroEng}
	if got := eb.EnabledProtocols(); len(got) != 0 {
		t.Fatalf("zero engine EnabledProtocols() = %v, want empty", got)
	}
	ctx := context.Background()
	id := mustParseTestTaskID(t, "0000000000000001")
	checks := []error{
		func() error { _, err := eb.AddURI(ctx, engine.AddURIRequest{}); return err }(),
		func() error { _, err := eb.AddTorrent(ctx, engine.AddTorrentRequest{}); return err }(),
		func() error { _, err := eb.AddMetalink(ctx, engine.AddMetalinkRequest{}); return err }(),
		func() error { _, err := eb.GetTask(ctx, id); return err }(),
		func() error { _, err := eb.Search(ctx, engine.TaskFilter{}); return err }(),
		func() error { _, err := eb.GetPeers(ctx, id); return err }(),
		func() error { _, err := eb.GetServers(ctx, id); return err }(),
		func() error { _, err := eb.Trackers(ctx, id); return err }(),
		eb.UpdateURIs(ctx, id, nil),
		eb.Pause(ctx, id, engine.PauseOptions{}),
		eb.PauseAll(ctx, engine.PauseOptions{}),
		eb.Resume(ctx, id),
		eb.ResumeAll(ctx),
		func() error { _, err := eb.Remove(ctx, id, engine.RemoveOptions{}); return err }(),
		func() error { _, err := eb.PurgeStopped(ctx); return err }(),
		func() error { _, err := eb.MovePosition(ctx, id, 0, engine.QueueStart); return err }(),
		func() error { _, err := eb.EffectiveOptions(ctx, id); return err }(),
		eb.PatchOptions(ctx, id, option.TaskOptionsPatch{}),
		func() error { _, err := eb.GlobalStat(ctx); return err }(),
		func() error { _, err := eb.SubscribeEvents(ctx); return err }(),
	}
	for i, err := range checks {
		if !errors.Is(err, engine.ErrEngineClosed) {
			t.Errorf("engineBackend check[%d] = %v, want ErrEngineClosed", i, err)
		}
	}
}

func TestHandler_WebSocketSingleBatchMulticallAndGracefulShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{
		Credentials:     compat.Credentials{Password: secret.New("ws-secret")},
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		BuildVersion:    "1.37.0-ws",
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1 := dialTestWS(t, ctx, wsURL, nil)
	assertWSSingleMulticallAndBatch(t, ctx, c1)

	c2 := dialTestWS(t, ctx, wsURL, nil)
	readClosed := make(chan error, 2)
	if err := conc.RunWait(ctx, func(rCtx context.Context, n *conc.Nursery) error {
		for _, conn := range []*websocket.Conn{c1, c2} {
			if err := n.Go(func(cCtx context.Context) error {
				_, _, rErr := conn.Read(cCtx)
				readClosed <- rErr
				return nil
			}); err != nil {
				return err
			}
		}
		return h.Shutdown(rCtx)
	}); err != nil {
		t.Fatalf("Shutdown with active WS clients failed: %v", err)
	}
	_ = c1.CloseNow()
	_ = c2.CloseNow()

	for i := range 2 {
		if err := <-readClosed; err == nil {
			t.Fatalf("ws client %d read returned nil error after Shutdown", i)
		}
	}
	authReq, creds := h.currentCreds()
	if !authReq || creds.AuthRequired() {
		t.Fatalf("creds must be cleared after Shutdown while preserving authRequired=true (authReq=%v credsReq=%v)", authReq, creds.AuthRequired())
	}
	if err := h.verifySecretCandidate("ws-secret"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("verifySecretCandidate after WS Shutdown = %v, want ErrUnauthorized", err)
	}
}

func assertWSSingleMulticallAndBatch(t *testing.T, ctx context.Context, conn *websocket.Conn) {
	t.Helper()
	notif := `{"jsonrpc":"2.0","method":"aria2.addUri","params":["token:ws-secret",["https://example.com/ws.bin"]]}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(notif)); err != nil {
		t.Fatalf("ws write notification: %v", err)
	}
	single := `{"jsonrpc":"2.0","id":"ws-1","method":"aria2.getVersion","params":["token:ws-secret"]}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(single)); err != nil {
		t.Fatalf("ws write single: %v", err)
	}
	_, msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read single: %v", err)
	}
	var vResp struct {
		ID     string     `json:"id"`
		Result VersionDTO `json:"result"`
	}
	if err := jsonv2.Unmarshal(msg, &vResp); err != nil || vResp.ID != "ws-1" || vResp.Result.Version != "1.37.0-ws" {
		t.Fatalf("unexpected WS single response: %s (err=%v)", string(msg), err)
	}

	mcPayload := `{"jsonrpc":"2.0","id":"ws-mc","method":"system.multicall","params":[[` +
		`{"methodName":"aria2.getGlobalStat","params":["token:ws-secret"]},` +
		`{"methodName":"aria2.getVersion","params":["token:wrong"]}]]}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(mcPayload)); err != nil {
		t.Fatalf("ws write multicall: %v", err)
	}
	_, mcMsg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read multicall: %v", err)
	}
	var mcResp struct {
		ID     string           `json:"id"`
		Result []jsontext.Value `json:"result"`
	}
	if err := jsonv2.Unmarshal(mcMsg, &mcResp); err != nil || mcResp.ID != "ws-mc" ||
		len(mcResp.Result) != 2 || mcResp.Result[0].Kind() != '[' || mcResp.Result[1].Kind() != '{' {
		t.Fatalf("unexpected WS multicall response: %s (err=%v)", string(mcMsg), err)
	}

	batchPayload := `[{"jsonrpc":"2.0","id":10,"method":"aria2.getVersion","params":["token:ws-secret"]},` +
		`{"jsonrpc":"2.0","id":11,"method":"aria2.tellWaiting","params":["token:ws-secret",0,5]}]`
	if err := conn.Write(ctx, websocket.MessageText, []byte(batchPayload)); err != nil {
		t.Fatalf("ws write batch: %v", err)
	}
	_, batchMsg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read batch: %v", err)
	}
	var batchArr []jsontext.Value
	if err := jsonv2.Unmarshal(batchMsg, &batchArr); err != nil || len(batchArr) != 2 {
		t.Fatalf("unexpected WS batch response: %s (err=%v)", string(batchMsg), err)
	}
}

func TestRPC_PaginationNegativeNumAndMaxIntOverflow(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb, _, stoppedIDs := seedRichFakeBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	_ = mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/p1.bin"]]`)
	w2 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/p2.bin"]]`)

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":"1","method":"aria2.tellWaiting","params":[0,-1]}`,
		`{"jsonrpc":"2.0","id":"2","method":"aria2.tellStopped","params":[0,-5]}`,
	} {
		rec := postJSONRPC(t, h, body)
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeInvalidParams {
			t.Errorf("body %s: code = %d, want %d", body, rpcErr.Code, CodeInvalidParams)
		}
	}

	maxNumStr := strconv.Itoa(math.MaxInt)
	waitPage := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellWaiting", `[1,`+maxNumStr+`,["gid"]]`)
	if len(waitPage) != 1 || waitPage[0]["gid"] != w2 {
		t.Fatalf("tellWaiting(1, MaxInt) = %+v, want [%s]", waitPage, w2)
	}
	stopPage := mustCallRPCOK[[]map[string]any](t, h, "aria2.tellStopped", `[1,`+maxNumStr+`,["gid"]]`)
	if len(stopPage) != 2 || stopPage[0]["gid"] != stoppedIDs[1].String() || stopPage[1]["gid"] != stoppedIDs[2].String() {
		t.Fatalf("tellStopped(1, MaxInt) = %+v", stopPage)
	}
}

func TestHandler_FailClosedCORSDisabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{CORSAllowOrigin: ""}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, addr, cleanup := startTestWSServer(t, h)
	defer cleanup()

	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, httptest.NewRequest(http.MethodOptions, "/jsonrpc", nil))
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS /jsonrpc status = %d, want 204", optRec.Code)
	}
	for _, hdr := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"} {
		if v := optRec.Header().Get(hdr); v != "" {
			t.Fatalf("disabled CORS unexpectedly emitted %s=%q", hdr, v)
		}
	}

	postRec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`)
	if v := postRec.Header().Get("Access-Control-Allow-Origin"); v != "" {
		t.Fatalf("POST emitted Access-Control-Allow-Origin=%q when disabled", v)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	badConn, badResp, badErr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
	})
	if badConn != nil {
		_ = badConn.CloseNow()
	}
	if badResp != nil && badResp.Body != nil {
		_ = badResp.Body.Close()
	}
	if badErr == nil {
		t.Fatal("expected cross-origin WS dial to be rejected when CORSAllowOrigin is empty")
	}

	sameConn := dialTestWS(t, ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"http://" + addr}},
	})
	if err := sameConn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"same","method":"aria2.getVersion"}`)); err != nil {
		t.Fatalf("same-origin WS write: %v", err)
	}
	if _, msg, err := sameConn.Read(ctx); err != nil || !strings.Contains(string(msg), `"same"`) {
		t.Fatalf("same-origin WS read = (%q, %v)", string(msg), err)
	}
	_ = sameConn.Close(websocket.StatusNormalClosure, "done")
}

func TestHandler_ShutdownBoundedWithIdleNonReadingWSClients(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{CORSAllowOrigin: DefaultCORSAllowOrigin}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()

	conns := make([]*websocket.Conn, 3)
	for i := range conns {
		conns[i] = dialTestWS(t, dialCtx, wsURL, nil)
	}
	defer func() {
		for _, c := range conns {
			_ = c.CloseNow()
		}
	}()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer shutCancel()
	start := time.Now()
	_ = h.Shutdown(shutCtx)
	elapsed := time.Since(start)
	if elapsed > 800*time.Millisecond {
		t.Fatalf("Shutdown with 3 idle non-reading WS clients took %v, expected bounded by 150ms ctx", elapsed)
	}
}

func TestRPC_V1MethodsAddTorrentPeersServersChangeURIControlsAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	activeID := fb.seedTask(t, task.Task{
		State: task.StateActive,
		Name:  "iso.bin",
		URIs:  []string{"https://m1.example.com/iso.bin", "https://m2.example.com/iso.bin"},
	})
	pendingID := fb.seedTask(t, task.Task{
		State: task.StatePending,
		Name:  "queued.bin",
		URIs:  []string{"https://m1.example.com/queued.bin"},
	})
	fb.peers[activeID] = []engine.PeerInfo{{
		PeerID:        "-KK0100-0123456789ab",
		IP:            "203.0.113.5",
		Port:          51413,
		Bitfield:      "f0",
		AmChoking:     true,
		PeerChoking:   false,
		Seeder:        true,
		DownloadSpeed: 8192,
		UploadSpeed:   4096,
	}}
	fb.servers[activeID] = []engine.ServerInfo{{
		URI:           "https://m1.example.com/iso.bin",
		CurrentURI:    "https://edge.example.com/iso.bin",
		DownloadSpeed: 102400,
	}}

	shutdownCh := make(chan bool, 4)
	h, err := newHandlerWithBackend(Config{
		Credentials:   compat.Credentials{Password: secret.New("v1-secret")},
		MaxBodyBytes:  4096,
		AllowShutdown: true,
		OnShutdown: func(force bool) {
			shutdownCh <- force
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	torrentBytes := mustValidTorrentBytes("debian.iso")
	torrentB64 := base64.StdEncoding.EncodeToString(torrentBytes)

	assertV1AuthEnforcement(t, h, activeID)
	assertV1AddTorrentAndInspection(t, h, fb, activeID, torrentBytes, torrentB64)
	assertV1ChangeURIAndBulkControls(t, h, fb, activeID, pendingID)
	assertV1ShutdownAndInvalidParams(t, h, fb, activeID, torrentB64, shutdownCh)
}

func assertV1AuthEnforcement(t *testing.T, h http.Handler, activeID task.TaskID) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		method string
		params string
	}{
		{"addTorrent", "aria2.addTorrent", `["AA=="]`},
		{"getPeers", "aria2.getPeers", `["` + activeID.String() + `"]`},
		{"getServers", "aria2.getServers", `["` + activeID.String() + `"]`},
		{"changeUri", "aria2.changeUri", `["` + activeID.String() + `", 1, [], []]`},
		{"pauseAll", "aria2.pauseAll", `[]`},
		{"forcePauseAll", "aria2.forcePauseAll", `[]`},
		{"unpauseAll", "aria2.unpauseAll", `[]`},
		{"shutdown", "aria2.shutdown", `[]`},
		{"forceShutdown", "aria2.forceShutdown", `[]`},
	} {
		rec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"auth","method":"`+tc.method+`","params":`+tc.params+`}`)
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeAria2Unauthorized || rpcErr.Message != "Unauthorized" {
			t.Errorf("%s without token: got %+v, want Unauthorized", tc.name, rpcErr)
		}
	}
}

func assertV1AddTorrentAndInspection(
	t *testing.T,
	h http.Handler,
	fb *fakeBackend,
	activeID task.TaskID,
	torrentBytes []byte,
	torrentB64 string,
) {
	t.Helper()
	btGID := mustCallRPCOK[string](t, h, "aria2.addTorrent",
		`["token:v1-secret", "`+torrentB64+`", ["https://webseed.example.com/debian.iso"], {"check-certificate":"false"}, 0]`)
	if len(btGID) != 16 {
		t.Fatalf("addTorrent gid = %q, want 16 hex chars", btGID)
	}
	if checkCert, ok := fb.lastTorrentReq.Options.CheckCertificate.Get(); !ok || checkCert {
		t.Fatalf("addTorrent check-certificate = (%v, %v), want (false, true)", checkCert, ok)
	}
	if pos, ok := fb.lastTorrentReq.Position.Get(); !ok || pos != 0 {
		t.Fatalf("addTorrent position = (%d, %v), want (0, true)", pos, ok)
	}
	if !bytes.Equal(fb.lastTorrentReq.MetaBlob, torrentBytes) {
		t.Fatalf("addTorrent decoded MetaBlob mismatch")
	}
	if btGID2 := mustCallRPCOK[string](t, h, "aria2.addTorrent", `["token:v1-secret", "`+torrentB64+`"]`); len(btGID2) != 16 {
		t.Fatalf("addTorrent minimal gid = %q", btGID2)
	}

	peers := mustCallRPCOK[[]PeerDTO](t, h, "aria2.getPeers", `["token:v1-secret", "`+activeID.String()+`"]`)
	if len(peers) != 1 || peers[0].PeerID != "-KK0100-0123456789ab" || peers[0].IP != "203.0.113.5" ||
		peers[0].Port != "51413" || peers[0].Bitfield != "f0" || peers[0].AmChoking != "true" ||
		peers[0].PeerChoking != "false" || peers[0].Seeder != "true" ||
		peers[0].DownloadSpeed != "8192" || peers[0].UploadSpeed != "4096" {
		t.Fatalf("getPeers = %+v", peers)
	}
	srvs := mustCallRPCOK[[]FileServersDTO](t, h, "aria2.getServers", `["token:v1-secret", "`+activeID.String()+`"]`)
	if len(srvs) != 1 || srvs[0].Index != "1" || len(srvs[0].Servers) != 1 ||
		srvs[0].Servers[0].URI != "https://m1.example.com/iso.bin" ||
		srvs[0].Servers[0].CurrentURI != "https://edge.example.com/iso.bin" ||
		srvs[0].Servers[0].DownloadSpeed != "102400" {
		t.Fatalf("getServers = %+v", srvs)
	}
}

func assertV1ChangeURIAndBulkControls(t *testing.T, h http.Handler, fb *fakeBackend, activeID, pendingID task.TaskID) {
	t.Helper()
	counts := mustCallRPCOK[[2]int](t, h, "aria2.changeUri",
		`["token:v1-secret", "`+activeID.String()+`", 1, ["https://m1.example.com/iso.bin"], ["https://m3.example.com/iso.bin", "https://m4.example.com/iso.bin"], 0]`)
	if counts != [2]int{1, 2} {
		t.Fatalf("changeUri counts = %v, want [1 2]", counts)
	}
	urisAfter := mustCallRPCOK[[]URIDTO](t, h, "aria2.getUris", `["token:v1-secret", "`+activeID.String()+`"]`)
	if len(urisAfter) != 3 || urisAfter[0].URI != "https://m3.example.com/iso.bin" || urisAfter[2].URI != "https://m2.example.com/iso.bin" {
		t.Fatalf("URIs after changeUri = %+v", urisAfter)
	}

	if res := mustCallRPCOK[string](t, h, "aria2.pauseAll", `["token:v1-secret"]`); res != "OK" {
		t.Fatalf("pauseAll = %q", res)
	}
	if fb.tasks[activeID].State != task.StatePaused || fb.tasks[pendingID].State != task.StatePaused {
		t.Fatalf("pauseAll did not pause tasks: active=%s pending=%s", fb.tasks[activeID].State, fb.tasks[pendingID].State)
	}
	if res := mustCallRPCOK[string](t, h, "aria2.unpauseAll", `["token:v1-secret"]`); res != "OK" {
		t.Fatalf("unpauseAll = %q", res)
	}
	if fb.tasks[activeID].State != task.StatePending || fb.tasks[pendingID].State != task.StatePending {
		t.Fatalf("unpauseAll did not unpause tasks: active=%s pending=%s", fb.tasks[activeID].State, fb.tasks[pendingID].State)
	}
	if res := mustCallRPCOK[string](t, h, "aria2.forcePauseAll", `["token:v1-secret"]`); res != "OK" {
		t.Fatalf("forcePauseAll = %q", res)
	}
	if fb.pauseAllCalls != 1 || fb.unpauseAllCalls != 1 || fb.forcePauseAllCalls != 1 {
		t.Fatalf("unexpected all-control call counts: pause=%d unpause=%d forcePause=%d",
			fb.pauseAllCalls, fb.unpauseAllCalls, fb.forcePauseAllCalls)
	}
}

func assertV1ShutdownAndInvalidParams(
	t *testing.T,
	h http.Handler,
	fb *fakeBackend,
	activeID task.TaskID,
	torrentB64 string,
	shutdownCh <-chan bool,
) {
	t.Helper()
	assertShutdownRPC(t, h, "aria2.shutdown", false, shutdownCh)
	assertShutdownRPC(t, h, "aria2.forceShutdown", true, shutdownCh)

	badCases := []struct {
		name string
		body string
	}{
		{"addTorrent_no_params", `{"jsonrpc":"2.0","id":"1","method":"aria2.addTorrent","params":["token:v1-secret"]}`},
		{"addTorrent_bad_b64", `{"jsonrpc":"2.0","id":"1","method":"aria2.addTorrent","params":["token:v1-secret","!!!not-base64!!!"]}`},
		{"addTorrent_empty", `{"jsonrpc":"2.0","id":"1","method":"aria2.addTorrent","params":["token:v1-secret",""]}`},
		{"addTorrent_neg_pos", `{"jsonrpc":"2.0","id":"1","method":"aria2.addTorrent","params":["token:v1-secret","` + torrentB64 + `",[],{},-1]}`},
		{"getPeers_no_gid", `{"jsonrpc":"2.0","id":"1","method":"aria2.getPeers","params":["token:v1-secret"]}`},
		{"getServers_extra", `{"jsonrpc":"2.0","id":"1","method":"aria2.getServers","params":["token:v1-secret","` + activeID.String() + `","x"]}`},
		{"changeUri_fileIndex_0", `{"jsonrpc":"2.0","id":"1","method":"aria2.changeUri","params":["token:v1-secret","` + activeID.String() + `",0,[],[]]}`},
		{"changeUri_neg_pos", `{"jsonrpc":"2.0","id":"1","method":"aria2.changeUri","params":["token:v1-secret","` + activeID.String() + `",1,[],[],-2]}`},
		{"changeUri_missing_args", `{"jsonrpc":"2.0","id":"1","method":"aria2.changeUri","params":["token:v1-secret","` + activeID.String() + `",1]}`},
		{"pauseAll_extra", `{"jsonrpc":"2.0","id":"1","method":"aria2.pauseAll","params":["token:v1-secret","x"]}`},
		{"forcePauseAll_extra", `{"jsonrpc":"2.0","id":"1","method":"aria2.forcePauseAll","params":["token:v1-secret","x"]}`},
		{"unpauseAll_extra", `{"jsonrpc":"2.0","id":"1","method":"aria2.unpauseAll","params":["token:v1-secret","x"]}`},
		{"shutdown_extra", `{"jsonrpc":"2.0","id":"1","method":"aria2.shutdown","params":["token:v1-secret","x"]}`},
		{"forceShutdown_extra", `{"jsonrpc":"2.0","id":"1","method":"aria2.forceShutdown","params":["token:v1-secret","x"]}`},
	}
	for _, tc := range badCases {
		rec := postJSONRPC(t, h, tc.body)
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeInvalidParams {
			t.Errorf("%s: code = %d, want %d (msg=%q)", tc.name, rpcErr.Code, CodeInvalidParams, rpcErr.Message)
		}
	}

	smallH, err := newHandlerWithBackend(Config{MaxBodyBytes: 128, AllowShutdown: true}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend(small): %v", err)
	}
	defer func() { _ = smallH.Shutdown(context.Background()) }()
	for _, overSize := range []int{129, 131, 256} {
		oversizedB64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), overSize))
		overPayload := []byte(`{"jsonrpc":"2.0","id":"big-tor","method":"aria2.addTorrent","params":["` + oversizedB64 + `"]}`)
		_, overErr := decodeRPCError(t, smallH.handlePayload(context.Background(), overPayload))
		if overErr.Code != CodeInvalidParams {
			t.Fatalf("oversized(%d) addTorrent code = %d, want %d (msg=%q)", overSize, overErr.Code, CodeInvalidParams, overErr.Message)
		}
	}
	exactTorrent := mustValidTorrentBytes(strings.Repeat("x", 128-len(mustValidTorrentBytes(""))))
	if len(exactTorrent) != 128 {
		exactTorrent = mustValidTorrentBytes("exact.bin")
	}
	wrappedB64 := base64.StdEncoding.EncodeToString(exactTorrent)
	wrappedB64 = wrappedB64[:16] + `\r\n` + wrappedB64[16:]
	exactResp := smallH.handlePayload(context.Background(), []byte(`{"jsonrpc":"2.0","id":"ok-tor","method":"aria2.addTorrent","params":["`+wrappedB64+`"]}`))
	if !strings.Contains(string(exactResp), `"result":"`) {
		t.Fatalf("exact/wrapped addTorrent failed: %s", string(exactResp))
	}
	if ok := mustCallRPCOK[string](t, smallH, "aria2.shutdown", `[]`); ok != "OK" {
		t.Fatalf("shutdown with nil callback = %q, want OK", ok)
	}
}

func assertShutdownRPC(t *testing.T, h http.Handler, method string, wantForce bool, shutdownCh <-chan bool) {
	t.Helper()
	if res := mustCallRPCOK[string](t, h, method, `["token:v1-secret"]`); res != "OK" {
		t.Fatalf("%s = %q", method, res)
	}
	select {
	case forced := <-shutdownCh:
		if forced != wantForce {
			t.Fatalf("%s invoked OnShutdown(%v), want %v", method, forced, wantForce)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s OnShutdown(%v)", method, wantForce)
	}
}

func dialTestWS(t *testing.T, ctx context.Context, url string, opts *websocket.DialOptions) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.Dial(ctx, url, opts)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("websocket.Dial(%s): %v", url, err)
	}
	return conn
}

func seedRichFakeBackend(t *testing.T) (*fakeBackend, task.TaskID, [3]task.TaskID) {
	t.Helper()
	fb := newFakeBackend(t)
	dir, _ := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	rel, _ := pathalg.ParseLocalRootedDestFor("movie.mkv", pathalg.LocalPathFlavorPOSIX)
	var segs interval.Set
	segs, _ = segs.Add(0, 1<<20)
	activeID := fb.seedTask(t, task.Task{
		State:     task.StateActive,
		Name:      "movie.mkv",
		TargetDir: dir,
		URIs:      []string{"https://cdn.example.com/movie.mkv"},
		Files: []task.TaskFile{{
			Index:           0,
			RelPath:         rel,
			Length:          2 << 20,
			CompletedLength: 1 << 20,
			Selected:        true,
		}},
		Progress: task.TaskProgress{
			TotalLength:     2 << 20,
			CompletedLength: 1 << 20,
			Segments:        segs,
		},
		Metrics: task.TaskLiveMetrics{
			DownloadSpeed: 250000,
			UploadSpeed:   1000,
			Connections:   4,
		},
	})
	s1 := fb.seedTask(t, task.Task{State: task.StateCompleted, Name: "s1.bin", URIs: []string{"https://example.com/s1"}})
	s2 := fb.seedTask(t, task.Task{
		State:        task.StateError,
		ErrorKind:    task.ErrorNotFound,
		ErrorMessage: "404 http://u:p@h/x",
		Name:         "s2.bin",
		URIs:         []string{"https://example.com/s2"},
	})
	s3 := fb.seedTask(t, task.Task{State: task.StateRemoved, Name: "s3.bin", URIs: []string{"https://example.com/s3"}})
	return fb, activeID, [3]task.TaskID{s1, s2, s3}
}

func TestHandler_HTTPStatusForSingleErrorsBatchMulticallAndNotifications(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{
		Credentials: compat.Credentials{Password: secret.New("status-secret")},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	singleErrorCases := []struct {
		name     string
		body     string
		wantCode int
	}{
		{"parse_error", `{"jsonrpc":"2.0",`, CodeParseError},
		{"empty_body", `   `, CodeParseError},
		{"invalid_request_scalar", `123`, CodeInvalidRequest},
		{"empty_batch", `[]`, CodeInvalidRequest},
		{"method_not_found", `{"jsonrpc":"2.0","id":"1","method":"aria2.saveSession","params":["token:status-secret"]}`, CodeMethodNotFound},
		{"invalid_params", `{"jsonrpc":"2.0","id":"2","method":"aria2.tellStopped","params":["token:status-secret",0,-1]}`, CodeInvalidParams},
		{"unauthorized", `{"jsonrpc":"2.0","id":"3","method":"aria2.getVersion","params":["token:wrong"]}`, CodeAria2Unauthorized},
		{"domain_not_found", `{"jsonrpc":"2.0","id":"4","method":"aria2.tellStatus","params":["token:status-secret","0000000000000099"]}`, CodeAria2NotFound},
		{"outer_multicall_unauth", `{"jsonrpc":"2.0","id":"5","method":"system.multicall","params":["token:wrong",[{"methodName":"aria2.getVersion","params":[]}]]}`, CodeAria2Unauthorized},
	}
	for _, tc := range singleErrorCases {
		rec := postJSONRPC(t, h, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: HTTP status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != tc.wantCode {
			t.Errorf("%s: error.code = %d, want %d (msg=%q)", tc.name, rpcErr.Code, tc.wantCode, rpcErr.Message)
		}
	}

	okCases := []struct {
		name string
		body string
	}{
		{"single_success", `{"jsonrpc":"2.0","id":"ok1","method":"aria2.getVersion","params":["token:status-secret"]}`},
		{
			"multicall_inner_error",
			`{"jsonrpc":"2.0","id":"mc1","method":"system.multicall","params":[` +
				`[{"methodName":"aria2.getVersion","params":["token:wrong"]},` +
				`{"methodName":"aria2.getVersion","params":["token:status-secret"]}]]}`,
		},
		{
			"batch_with_errors",
			`[{"jsonrpc":"2.0","id":"b1","method":"aria2.getVersion","params":["token:wrong"]},` +
				`{"jsonrpc":"2.0","id":"b2","method":"aria2.getVersion","params":["token:status-secret"]}]`,
		},
	}
	for _, tc := range okCases {
		rec := postJSONRPC(t, h, tc.body)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: HTTP status = %d, want 200 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	notifRec := postJSONRPC(t, h, `{"jsonrpc":"2.0","method":"aria2.getVersion","params":["token:status-secret"]}`)
	if notifRec.Code != http.StatusNoContent || notifRec.Body.Len() != 0 {
		t.Fatalf("notification = (%d, %q), want (204, empty)", notifRec.Code, notifRec.Body.String())
	}
}

func TestRPC_AddPausedAndStripPauseOption(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/later.bin"],{"pause":"true","out":"later.bin"}]`)
	st := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+gid+`"]`)
	if st["status"] != "paused" {
		t.Fatalf("addUri(pause=true) status = %v, want paused", st["status"])
	}
	opts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+gid+`"]`)
	if _, leaked := opts["pause"]; leaked {
		t.Fatalf("getOption leaked pause key: %+v", opts)
	}
	if opts["out"] != "later.bin" {
		t.Fatalf("getOption.out = %q, want later.bin", opts["out"])
	}
	if res := mustCallRPCOK[string](t, h, "aria2.unpause", `["`+gid+`"]`); res != gid {
		t.Fatalf("unpause = %q, want %q", res, gid)
	}
	stAfter := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+gid+`"]`)
	if stAfter["status"] != "waiting" {
		t.Fatalf("status after unpause = %v, want waiting", stAfter["status"])
	}

	gidFalse := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/now.bin"],{"pause":"false"}]`)
	stFalse := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+gidFalse+`"]`)
	if stFalse["status"] != "waiting" {
		t.Fatalf("addUri(pause=false) status = %v, want waiting", stFalse["status"])
	}
	optsFalse := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+gidFalse+`"]`)
	if _, leaked := optsFalse["pause"]; leaked {
		t.Fatalf("getOption(pause=false) leaked pause key: %+v", optsFalse)
	}

	torB64 := base64.StdEncoding.EncodeToString(mustValidTorrentBytes("paused.iso"))
	btGID := mustCallRPCOK[string](t, h, "aria2.addTorrent", `["`+torB64+`",[],{"pause":true}]`)
	btSt := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+btGID+`"]`)
	if btSt["status"] != "paused" || !fb.lastTorrentReq.Paused {
		t.Fatalf("addTorrent(pause=true) status=%v req.Paused=%v", btSt["status"], fb.lastTorrentReq.Paused)
	}
	btOpts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+btGID+`"]`)
	if _, leaked := btOpts["pause"]; leaked {
		t.Fatalf("addTorrent getOption leaked pause key: %+v", btOpts)
	}

	badPausePayloads := []string{
		`{"jsonrpc":"2.0","id":"bp1","method":"aria2.addUri","params":[["https://example.com/a"],{"pause":"maybe"}]}`,
		`{"jsonrpc":"2.0","id":"bp2","method":"aria2.addUri","params":[["https://example.com/a"],{"pause":123}]}`,
		`{"jsonrpc":"2.0","id":"bp3","method":"aria2.addTorrent","params":["` + torB64 + `",[],{"pause":"yes"}]}`,
	}
	for _, body := range badPausePayloads {
		assertRPCBadRequestCode(t, h, body, CodeAria2InvalidOption, "invalid pause")
	}
}

func TestHandler_ExplicitWebSocketOriginMatching(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertExplicitWSOriginPolicy(t, "https://ariang.example:8443",
		[]string{"https://ariang.example:8443", "HTTPS://AriaNg.Example:8443", ""},
		[]string{"http://ariang.example:8443", "https://ariang.example:9443", "https://evil.example:8443", "null"},
	)
	assertExplicitWSOriginPolicy(t, "http://[::1]:8080",
		[]string{"http://[::1]:8080"},
		[]string{"https://[::1]:8080", "http://[::2]:8080", "null"},
	)
	assertExplicitWSOriginPolicy(t, DefaultCORSAllowOrigin,
		[]string{"null", "https://any.example:9999"},
		nil,
	)
}

func assertExplicitWSOriginPolicy(t *testing.T, corsOrigin string, allowOrigins, denyOrigins []string) {
	t.Helper()
	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{CORSAllowOrigin: corsOrigin}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend(%q): %v", corsOrigin, err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, origin := range allowOrigins {
		hdr := http.Header{}
		if origin != "" {
			hdr.Set("Origin", origin)
		}
		conn := dialTestWS(t, ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		_ = conn.Close(websocket.StatusNormalClosure, "ok")
	}
	for _, origin := range denyOrigins {
		conn, resp, dialErr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": {origin}},
		})
		if conn != nil {
			_ = conn.CloseNow()
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if dialErr == nil {
			t.Errorf("cors=%q: expected WS dial with Origin=%q to be rejected", corsOrigin, origin)
		}
	}
}

func TestRPC_RemoveOptionalTrailingRemoveFileParam(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{
		Credentials:  compat.Credentials{Password: secret.New("ext-secret")},
		BuildVersion: "1.37.0-Kakera",
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	for _, tc := range []struct {
		name      string
		method    string
		extraJSON string
	}{
		{"remove_false", "aria2.remove", "false"},
		{"remove_true", "aria2.remove", "true"},
		{"remove_null", "aria2.remove", "null"},
		{"forceRemove_false", "aria2.forceRemove", "false"},
		{"forceRemove_true", "aria2.forceRemove", "true"},
		{"forceRemove_null", "aria2.forceRemove", "null"},
	} {
		gid := mustCallRPCOK[string](t, h, "aria2.addUri", `["token:ext-secret",["https://example.com/`+tc.name+`.bin"]]`)
		got := mustCallRPCOK[string](t, h, tc.method, `["token:ext-secret","`+gid+`",`+tc.extraJSON+`]`)
		if got != gid {
			t.Fatalf("%s returned %q, want %q", tc.name, got, gid)
		}
		ok := mustCallRPCOK[string](t, h, "aria2.removeDownloadResult", `["token:ext-secret","`+gid+`",`+tc.extraJSON+`]`)
		if ok != "OK" {
			t.Fatalf("%s removeDownloadResult(%s) = %q, want OK", tc.name, tc.extraJSON, ok)
		}
	}

	assertRemoveInvalidExtraParamsRejected(t, h)
}

func assertRemoveInvalidExtraParamsRejected(t *testing.T, h http.Handler) {
	t.Helper()
	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `["token:ext-secret",["https://example.com/bad-extra.bin"]]`)
	badPayloads := []struct {
		name string
		body string
	}{
		{"remove_no_gid", `{"jsonrpc":"2.0","id":"1","method":"aria2.remove","params":["token:ext-secret"]}`},
		{"forceRemove_string_extra", `{"jsonrpc":"2.0","id":"2","method":"aria2.forceRemove","params":["token:ext-secret","` + gid + `","0000000000000002"]}`},
		{"forceRemove_number_extra", `{"jsonrpc":"2.0","id":"3","method":"aria2.forceRemove","params":["token:ext-secret","` + gid + `",1]}`},
		{"forceRemove_three_params", `{"jsonrpc":"2.0","id":"4","method":"aria2.forceRemove","params":["token:ext-secret","` + gid + `",false,true]}`},
		{"removeDownloadResult_no_gid", `{"jsonrpc":"2.0","id":"5","method":"aria2.removeDownloadResult","params":["token:ext-secret"]}`},
		{"removeDownloadResult_obj_extra", `{"jsonrpc":"2.0","id":"6","method":"aria2.removeDownloadResult","params":["token:ext-secret","` + gid + `",{}]}`},
		{"removeDownloadResult_three_params", `{"jsonrpc":"2.0","id":"7","method":"aria2.removeDownloadResult","params":["token:ext-secret","` + gid + `",true,false]}`},
	}
	for _, tc := range badPayloads {
		rec := postJSONRPC(t, h, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: HTTP status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeInvalidParams {
			t.Errorf("%s: code = %d, want %d (msg=%q)", tc.name, rpcErr.Code, CodeInvalidParams, rpcErr.Message)
		}
	}
}
