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

func TestServer_FailClosedValidationAndLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero Server
	if zero.IsValid() || zero.Addr() != "" {
		t.Fatalf("zero Server must be invalid: valid=%v addr=%q", zero.IsValid(), zero.Addr())
	}
	if err := zero.Start(context.Background()); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("zero.Start = %v, want ErrServerInvalid", err)
	}
	rec := postJSONRPC(t, zero.Handler(), `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("zero.Handler status = %d, want 503", rec.Code)
	}
	if err := zero.Shutdown(context.Background()); err != nil {
		t.Fatalf("zero.Shutdown = %v, want nil", err)
	}

	assertInvalidServerConfigs(t)
	assertServerStartShutdownLifecycle(t)
}

func assertInvalidServerConfigs(t *testing.T) {
	t.Helper()
	if _, err := NewServer(Config{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewServer(nil Engine) = %v, want ErrInvalidConfig", err)
	}
	var zeroEngine engine.Engine
	if _, err := NewServer(Config{Engine: &zeroEngine}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewServer(zero Engine) = %v, want ErrInvalidConfig", err)
	}
	fb := newFakeBackend(t)
	if _, err := newServerWithBackend(Config{MaxBodyBytes: -1}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative MaxBodyBytes = %v, want ErrInvalidConfig", err)
	}
	if _, err := newServerWithBackend(Config{CORSAllowOrigin: "https://a\r\nX-Injected: 1"}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("CRLF CORS = %v, want ErrInvalidConfig", err)
	}
}

func assertServerStartShutdownLifecycle(t *testing.T) {
	t.Helper()
	fb := newFakeBackend(t)
	sec := secret.New("ephemeral-secret")
	srv, err := newServerWithBackend(Config{ListenAddr: "127.0.0.1:0", Secret: sec}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if !srv.IsValid() {
		t.Fatal("constructed Server must report IsValid() == true")
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if srv.Addr() == "" {
		t.Fatal("Addr() must be populated immediately after Start")
	}
	if err := srv.Start(context.Background()); !errors.Is(err, ErrServerAlreadyStarted) {
		t.Fatalf("second Start = %v, want ErrServerAlreadyStarted", err)
	}

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + srv.Addr() + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	body := readBodyString(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || body != `{"status":"ok"}` {
		t.Fatalf("GET /healthz = (%d, %q), want (200, {\"status\":\"ok\"})", resp.StatusCode, body)
	}

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	srv.secretMu.RLock()
	cleared := !srv.secret.IsValid()
	hasSecret := srv.hasSecret
	srv.secretMu.RUnlock()
	if !cleared || !hasSecret {
		t.Fatalf("Shutdown must clear s.secret while preserving hasSecret=true (cleared=%v hasSecret=%v)", cleared, hasSecret)
	}
	if err := srv.verifySecretCandidate("ephemeral-secret"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("verifySecretCandidate after Shutdown = %v, want ErrUnauthorized", err)
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := srv.Start(context.Background()); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Start after Shutdown = %v, want ErrServerClosed", err)
	}
}

func TestServer_CORSMethodsBodyLimitAndSecretAuthNoEcho(t *testing.T) {
	defer goleak.VerifyNone(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	fb := newFakeBackend(t)
	sec := secret.New("correct-rpc-secret")
	srv, err := newServerWithBackend(Config{
		Secret:          sec,
		CORSAllowOrigin: "https://ariang.local",
		MaxBodyBytes:    256,
		Logger:          logger,
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	optReq := httptest.NewRequest(http.MethodOptions, "/jsonrpc", nil)
	optRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent ||
		optRec.Header().Get("Access-Control-Allow-Origin") != "https://ariang.local" ||
		optRec.Header().Get("Access-Control-Allow-Methods") != "POST, GET, OPTIONS" ||
		optRec.Header().Get("Access-Control-Allow-Headers") != "Content-Type, Authorization" {
		t.Fatalf("unexpected CORS preflight: status=%d hdr=%v", optRec.Code, optRec.Header())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/jsonrpc", nil)
	delRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /jsonrpc status = %d, want 405", delRec.Code)
	}

	oversized := `{"jsonrpc":"2.0","id":"big","method":"aria2.addUri","params":[["https://example.com/` + strings.Repeat("a", 300) + `"]]}`
	if bigRec := postJSONRPC(t, srv.Handler(), oversized); bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", bigRec.Code)
	}

	for _, payload := range []string{
		`{"jsonrpc":"2.0","id":"a1","method":"aria2.getVersion","params":[]}`,
		`{"jsonrpc":"2.0","id":"a2","method":"aria2.getVersion","params":["token:WRONG-TOKEN-9999"]}`,
		`{"jsonrpc":"2.0","id":"a3","method":"aria2.getVersion","params":["not-a-token-prefix"]}`,
	} {
		rec := postJSONRPC(t, srv.Handler(), payload)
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

func TestRPC_QueueInspectionAndPagination(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb, activeGID, _ := seedRichFakeBackend(t)
	srv, err := newServerWithBackend(Config{BuildVersion: "1.37.0-Kakera"}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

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
	if len(actives) != 1 || actives[0]["gid"] != activeGID.String() || actives[0]["bitfield"] != "80" {
		t.Fatalf("tellActive unexpected: %+v", actives)
	}
	proj := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+activeGID.String()+`", ["gid", "bitfield", "pieceLength", "numPieces"]]`)
	if len(proj) != 4 || proj["bitfield"] != "80" || proj["numPieces"] != "2" {
		t.Fatalf("tellStatus projection mismatch: %+v", proj)
	}
	files := mustCallRPCOK[[]FileDTO](t, h, "aria2.getFiles", `["`+activeGID.String()+`"]`)
	if len(files) != 1 || files[0].Index != "1" || files[0].Path != "/downloads/movie.mkv" || files[0].Selected != "true" {
		t.Fatalf("getFiles = %+v", files)
	}
	activeURIs := mustCallRPCOK[[]URIDTO](t, h, "aria2.getUris", `["`+activeGID.String()+`"]`)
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

	fb, activeGID, stoppedGIDs := seedRichFakeBackend(t)
	srv, err := newServerWithBackend(Config{BuildVersion: "1.37.0-Kakera"}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	w1 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w1.bin"], {"max-download-limit":"500K"}]`)
	w2 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w2.bin"]]`)
	w3 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/w3.bin"]]`)

	ver := mustCallRPCOK[VersionDTO](t, h, "aria2.getVersion", `[]`)
	wantFeatures := []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink"}
	if ver.Version != "1.37.0-Kakera" || !slices.Equal(ver.EnabledFeatures, wantFeatures) {
		t.Fatalf("getVersion = %+v, want features %v", ver, wantFeatures)
	}
	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if strings.Contains(gopts["all-proxy"], "secretpass") || gopts["file-allocation"] != "none" {
		t.Fatalf("getGlobalOption unexpected: %+v", gopts)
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

	if g := mustCallRPCOK[string](t, h, "aria2.pause", `["`+activeGID.String()+`"]`); g != activeGID.String() {
		t.Fatalf("pause = %q", g)
	}
	if g := mustCallRPCOK[string](t, h, "aria2.unpause", `["`+activeGID.String()+`"]`); g != activeGID.String() {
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
	if len(stoppedNeg) != 3 || stoppedNeg[0]["gid"] != w3 || stoppedNeg[1]["gid"] != w2 || stoppedNeg[2]["gid"] != stoppedGIDs[2].String() {
		t.Fatalf("tellStopped(-1,3) = %+v", stoppedNeg)
	}
	errStatus := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+stoppedGIDs[1].String()+`"]`)
	if errStatus["errorCode"] != "3" || strings.Contains(errStatus["errorMessage"].(string), ":p@") {
		t.Fatalf("stop2 error fields unexpected: %+v", errStatus)
	}
	if ok := mustCallRPCOK[string](t, h, "aria2.removeDownloadResult", `["`+stoppedGIDs[0].String()+`"]`); ok != "OK" {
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
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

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
		rec := postJSONRPC(t, srv.Handler(), tc.body)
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
	gid, _ := task.ParseGID("0000000000000001")
	checks := []error{
		func() error { _, err := eb.AddURI(ctx, engine.AddURIRequest{}); return err }(),
		func() error { _, err := eb.AddTorrent(ctx, engine.AddTorrentRequest{}); return err }(),
		func() error { _, err := eb.GetTask(ctx, gid); return err }(),
		func() error { _, err := eb.GetPeers(ctx, gid); return err }(),
		func() error { _, err := eb.GetServers(ctx, gid); return err }(),
		func() error { _, _, err := eb.ChangeURI(ctx, gid, 1, nil, nil, algebraic.None[int]()); return err }(),
		eb.Pause(ctx, gid),
		eb.ForcePause(ctx, gid),
		eb.PauseAll(ctx),
		eb.ForcePauseAll(ctx),
		eb.Unpause(ctx, gid),
		eb.UnpauseAll(ctx),
		eb.Remove(ctx, gid),
		eb.ForceRemove(ctx, gid),
		eb.RemoveDownloadResult(ctx, gid),
		func() error { _, err := eb.PurgeDownloadResult(ctx); return err }(),
		func() error { _, err := eb.TellActive(ctx); return err }(),
		func() error { _, err := eb.TellWaiting(ctx, 0, 10); return err }(),
		func() error { _, err := eb.TellStopped(ctx, 0, 10); return err }(),
		func() error { _, err := eb.ChangePosition(ctx, gid, 0, engine.PositionSet); return err }(),
		func() error { _, err := eb.GetTaskOption(ctx, gid); return err }(),
		eb.ChangeTaskOption(ctx, gid, option.TaskOptionLayer{}),
		func() error { _, err := eb.GetEffectiveGlobalOptions(ctx); return err }(),
		eb.ChangeGlobalOption(ctx, option.GlobalOptionLayer{}),
		func() error { _, err := eb.GlobalStat(ctx); return err }(),
		func() error { _, err := eb.SubscribeEvents(ctx); return err }(),
	}
	for i, err := range checks {
		if !errors.Is(err, engine.ErrEngineClosed) {
			t.Errorf("engineBackend check[%d] = %v, want ErrEngineClosed", i, err)
		}
	}

	hOpt := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hOpt, httptest.NewRequest(http.MethodOptions, "/healthz", nil))
	if hOpt.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS /healthz = %d, want 204", hOpt.Code)
	}
	hPost := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hPost, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if hPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", hPost.Code)
	}
	badAddrSrv, err := newServerWithBackend(Config{ListenAddr: "invalid:host:addr:999999"}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(badAddr): %v", err)
	}
	defer func() { _ = badAddrSrv.Shutdown(ctx) }()
	if err := badAddrSrv.Start(ctx); err == nil {
		t.Fatal("Start with invalid address must return error")
	}
	_ = badAddrSrv.Shutdown(ctx)
	wsAfter := httptest.NewRecorder()
	badAddrSrv.Handler().ServeHTTP(wsAfter, httptest.NewRequest(http.MethodGet, "/jsonrpc", nil))
	if wsAfter.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /jsonrpc after Shutdown = %d, want 503", wsAfter.Code)
	}
}

func TestServer_WebSocketSingleBatchMulticallAndGracefulShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	sec := secret.New("ws-secret")
	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		Secret:          sec,
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		BuildVersion:    "1.37.0-ws",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws://" + srv.Addr() + "/jsonrpc"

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
		return srv.Shutdown(rCtx)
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
	srv.secretMu.RLock()
	wsSecretCleared := !srv.secret.IsValid()
	hasSecret := srv.hasSecret
	srv.secretMu.RUnlock()
	if !wsSecretCleared || !hasSecret {
		t.Fatalf("secret.Box must be cleared after Shutdown while preserving hasSecret=true (cleared=%v hasSecret=%v)", wsSecretCleared, hasSecret)
	}
	if err := srv.verifySecretCandidate("ws-secret"); !errors.Is(err, ErrUnauthorized) {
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

func TestServer_TLSAndOriginRestriction(t *testing.T) {
	defer goleak.VerifyNone(t)

	srvTLS, cliTLS := mustSelfSignedTLS(t)
	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		TLSConfig:       srvTLS,
		CORSAllowOrigin: "https://allowed.example",
		BuildVersion:    "1.37.0-tls",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start(TLS): %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	tr := &http.Transport{TLSClientConfig: cliTLS}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	resp, err := httpClient.Post(
		"https://"+srv.Addr()+"/jsonrpc",
		"application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":"tls-1","method":"aria2.getVersion"}`),
	)
	if err != nil {
		t.Fatalf("HTTPS POST: %v", err)
	}
	body := readBodyString(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "1.37.0-tls") {
		t.Fatalf("HTTPS POST = (%d, %q)", resp.StatusCode, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wssURL := "wss://" + srv.Addr() + "/jsonrpc"

	badConn, badResp, badErr := websocket.Dial(ctx, wssURL, &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
	})
	if badConn != nil {
		_ = badConn.CloseNow()
	}
	if badResp != nil && badResp.Body != nil {
		_ = badResp.Body.Close()
	}
	if badErr == nil {
		t.Fatal("expected WSS dial with mismatched Origin to fail")
	}

	okConn := dialTestWS(t, ctx, wssURL, &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: http.Header{"Origin": {"https://allowed.example"}},
	})
	if err := okConn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"wss-1","method":"aria2.getVersion"}`)); err != nil {
		t.Fatalf("WSS write: %v", err)
	}
	_, msg, err := okConn.Read(ctx)
	if err != nil || !strings.Contains(string(msg), "1.37.0-tls") {
		t.Fatalf("WSS read = (%q, %v)", string(msg), err)
	}
	_ = okConn.Close(websocket.StatusNormalClosure, "done")
}

func TestRPC_PaginationNegativeNumAndMaxIntOverflow(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb, _, stoppedGIDs := seedRichFakeBackend(t)
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	w1 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/p1.bin"]]`)
	w2 := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/p2.bin"]]`)
	_ = w1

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
	if len(stopPage) != 2 || stopPage[0]["gid"] != stoppedGIDs[1].String() || stopPage[1]["gid"] != stoppedGIDs[2].String() {
		t.Fatalf("tellStopped(1, MaxInt) = %+v", stopPage)
	}
}

func TestServer_FailClosedCORSDisabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: "",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	optRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(optRec, httptest.NewRequest(http.MethodOptions, "/jsonrpc", nil))
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS /jsonrpc status = %d, want 204", optRec.Code)
	}
	for _, hdr := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"} {
		if v := optRec.Header().Get(hdr); v != "" {
			t.Fatalf("disabled CORS unexpectedly emitted %s=%q", hdr, v)
		}
	}

	postRec := postJSONRPC(t, srv.Handler(), `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`)
	if v := postRec.Header().Get("Access-Control-Allow-Origin"); v != "" {
		t.Fatalf("POST emitted Access-Control-Allow-Origin=%q when disabled", v)
	}
	hzOpt := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hzOpt, httptest.NewRequest(http.MethodOptions, "/healthz", nil))
	if hzOpt.Header().Get("Access-Control-Allow-Origin") != "" || hzOpt.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("OPTIONS /healthz emitted CORS headers when disabled: %v", hzOpt.Header())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws://" + srv.Addr() + "/jsonrpc"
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
		HTTPHeader: http.Header{"Origin": {"http://" + srv.Addr()}},
	})
	if err := sameConn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"same","method":"aria2.getVersion"}`)); err != nil {
		t.Fatalf("same-origin WS write: %v", err)
	}
	if _, msg, err := sameConn.Read(ctx); err != nil || !strings.Contains(string(msg), `"same"`) {
		t.Fatalf("same-origin WS read = (%q, %v)", string(msg), err)
	}
	_ = sameConn.Close(websocket.StatusNormalClosure, "done")
}

func TestServer_ShutdownBoundedWithIdleNonReadingWSClients(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: DefaultCORSAllowOrigin,
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	wsURL := "ws://" + srv.Addr() + "/jsonrpc"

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
	_ = srv.Shutdown(shutCtx)
	elapsed := time.Since(start)
	if elapsed > 800*time.Millisecond {
		t.Fatalf("Shutdown with 3 idle non-reading WS clients took %v, expected bounded by 150ms ctx", elapsed)
	}
}

func TestServer_NonLoopbackUnauthenticatedWarning(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nonLoopBuf bytes.Buffer
	fb := newFakeBackend(t)
	srvWarn, err := newServerWithBackend(Config{
		ListenAddr: "0.0.0.0:0",
		Logger:     slog.New(slog.NewTextHandler(&nonLoopBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srvWarn.Start(context.Background()); err != nil {
		t.Fatalf("Start(0.0.0.0:0): %v", err)
	}
	_ = srvWarn.Shutdown(context.Background())
	if !strings.Contains(nonLoopBuf.String(), "WARN") || !strings.Contains(nonLoopBuf.String(), "non-loopback") {
		t.Fatalf("expected non-loopback unauthenticated WARN log, got %q", nonLoopBuf.String())
	}

	var loopBuf bytes.Buffer
	srvLoop, err := newServerWithBackend(Config{
		ListenAddr: "127.0.0.1:0",
		Logger:     slog.New(slog.NewTextHandler(&loopBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(loopback): %v", err)
	}
	if err := srvLoop.Start(context.Background()); err != nil {
		t.Fatalf("Start(127.0.0.1:0): %v", err)
	}
	_ = srvLoop.Shutdown(context.Background())
	if loopBuf.Len() != 0 {
		t.Fatalf("unexpected WARN on loopback bind: %q", loopBuf.String())
	}
}

func TestServer_TLSPEMWithBoxAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	certPEM, keyBox, cliTLS := mustSelfSignedTLSPEM(t)
	srvTLS, _ := mustSelfSignedTLS(t)
	fb := newFakeBackend(t)

	keyErr1 := secret.New("dummy")
	if _, err := newServerWithBackend(Config{TLSConfig: srvTLS, TLSCertPEM: certPEM, TLSKeyPEM: keyErr1}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("mutually exclusive TLSConfig+PEM = %v, want ErrInvalidConfig", err)
	}
	if _, err := newServerWithBackend(Config{TLSCertPEM: certPEM}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("cert-only PEM = %v, want ErrInvalidConfig", err)
	}
	keyErr2 := secret.New("dummy")
	if _, err := newServerWithBackend(Config{TLSKeyPEM: keyErr2}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("key-only PEM = %v, want ErrInvalidConfig", err)
	}
	keyErr3 := secret.New("not-a-pem-key")
	if _, err := newServerWithBackend(Config{TLSCertPEM: certPEM, TLSKeyPEM: keyErr3}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("malformed key PEM = %v, want ErrInvalidConfig", err)
	}
	keyErr4 := secret.New("dummy")
	if _, err := NewServer(Config{TLSCertPEM: certPEM, TLSKeyPEM: keyErr4}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewServer(nil Engine, TLSKeyPEM) = %v, want ErrInvalidConfig", err)
	}

	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		TLSCertPEM:      certPEM,
		TLSKeyPEM:       keyBox,
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		BuildVersion:    "1.37.0-pem",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(PEM): %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start(PEM): %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	tr := &http.Transport{TLSClientConfig: cliTLS}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	resp, err := httpClient.Post(
		"https://"+srv.Addr()+"/jsonrpc",
		"application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":"pem-http","method":"aria2.getVersion"}`),
	)
	if err != nil {
		t.Fatalf("HTTPS POST (PEM): %v", err)
	}
	body := readBodyString(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "1.37.0-pem") {
		t.Fatalf("HTTPS POST (PEM) = (%d, %q)", resp.StatusCode, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn := dialTestWS(t, ctx, "wss://"+srv.Addr()+"/jsonrpc", &websocket.DialOptions{HTTPClient: httpClient})
	if err := wsConn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"pem-ws","method":"aria2.getVersion"}`)); err != nil {
		t.Fatalf("WSS write (PEM): %v", err)
	}
	if _, msg, err := wsConn.Read(ctx); err != nil || !strings.Contains(string(msg), "1.37.0-pem") {
		t.Fatalf("WSS read (PEM) = (%q, %v)", string(msg), err)
	}
	_ = wsConn.Close(websocket.StatusNormalClosure, "done")
}

func TestRPC_V1MethodsAddTorrentPeersServersChangeURIControlsAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	activeGID := fb.seedTask(t, task.Task{
		State: task.StateActive,
		Name:  "iso.bin",
		URIs:  []string{"https://m1.example.com/iso.bin", "https://m2.example.com/iso.bin"},
	})
	pendingGID := fb.seedTask(t, task.Task{
		State: task.StatePending,
		Name:  "queued.bin",
		URIs:  []string{"https://m1.example.com/queued.bin"},
	})
	fb.peers[activeGID] = []engine.PeerInfo{{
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
	fb.servers[activeGID] = []engine.FileServers{{
		Index: 1,
		Servers: []engine.ServerInfo{{
			URI:           "https://m1.example.com/iso.bin",
			CurrentURI:    "https://edge.example.com/iso.bin",
			DownloadSpeed: 102400,
		}},
	}}

	shutdownCh := make(chan bool, 4)
	srv, err := newServerWithBackend(Config{
		Secret:       secret.New("v1-secret"),
		MaxBodyBytes: 4096,
		OnShutdown: func(force bool) {
			shutdownCh <- force
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	torrentBytes := mustValidTorrentBytes("debian.iso")
	torrentB64 := base64.StdEncoding.EncodeToString(torrentBytes)

	assertV1AuthEnforcement(t, h, activeGID)
	assertV1AddTorrentAndInspection(t, h, fb, activeGID, torrentBytes, torrentB64)
	assertV1ChangeURIAndBulkControls(t, h, fb, activeGID, pendingGID)
	assertV1ShutdownAndInvalidParams(t, h, fb, activeGID, torrentB64, shutdownCh)
}

func assertV1AuthEnforcement(t *testing.T, h http.Handler, activeGID task.GID) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		method string
		params string
	}{
		{"addTorrent", "aria2.addTorrent", `["AA=="]`},
		{"getPeers", "aria2.getPeers", `["` + activeGID.String() + `"]`},
		{"getServers", "aria2.getServers", `["` + activeGID.String() + `"]`},
		{"changeUri", "aria2.changeUri", `["` + activeGID.String() + `", 1, [], []]`},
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
	activeGID task.GID,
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

	peers := mustCallRPCOK[[]PeerDTO](t, h, "aria2.getPeers", `["token:v1-secret", "`+activeGID.String()+`"]`)
	if len(peers) != 1 || peers[0].PeerID != "-KK0100-0123456789ab" || peers[0].IP != "203.0.113.5" ||
		peers[0].Port != "51413" || peers[0].Bitfield != "f0" || peers[0].AmChoking != "true" ||
		peers[0].PeerChoking != "false" || peers[0].Seeder != "true" ||
		peers[0].DownloadSpeed != "8192" || peers[0].UploadSpeed != "4096" {
		t.Fatalf("getPeers = %+v", peers)
	}
	srvs := mustCallRPCOK[[]FileServersDTO](t, h, "aria2.getServers", `["token:v1-secret", "`+activeGID.String()+`"]`)
	if len(srvs) != 1 || srvs[0].Index != "1" || len(srvs[0].Servers) != 1 ||
		srvs[0].Servers[0].URI != "https://m1.example.com/iso.bin" ||
		srvs[0].Servers[0].CurrentURI != "https://edge.example.com/iso.bin" ||
		srvs[0].Servers[0].DownloadSpeed != "102400" {
		t.Fatalf("getServers = %+v", srvs)
	}
}

func assertV1ChangeURIAndBulkControls(t *testing.T, h http.Handler, fb *fakeBackend, activeGID, pendingGID task.GID) {
	t.Helper()
	counts := mustCallRPCOK[[2]int](t, h, "aria2.changeUri",
		`["token:v1-secret", "`+activeGID.String()+`", 1, ["https://m1.example.com/iso.bin"], ["https://m3.example.com/iso.bin", "https://m4.example.com/iso.bin"], 0]`)
	if counts != [2]int{1, 2} {
		t.Fatalf("changeUri counts = %v, want [1 2]", counts)
	}
	urisAfter := mustCallRPCOK[[]URIDTO](t, h, "aria2.getUris", `["token:v1-secret", "`+activeGID.String()+`"]`)
	if len(urisAfter) != 3 || urisAfter[0].URI != "https://m3.example.com/iso.bin" || urisAfter[2].URI != "https://m2.example.com/iso.bin" {
		t.Fatalf("URIs after changeUri = %+v", urisAfter)
	}

	if res := mustCallRPCOK[string](t, h, "aria2.pauseAll", `["token:v1-secret"]`); res != "OK" {
		t.Fatalf("pauseAll = %q", res)
	}
	if fb.tasks[activeGID].State != task.StatePaused || fb.tasks[pendingGID].State != task.StatePaused {
		t.Fatalf("pauseAll did not pause tasks: active=%s pending=%s", fb.tasks[activeGID].State, fb.tasks[pendingGID].State)
	}
	if res := mustCallRPCOK[string](t, h, "aria2.unpauseAll", `["token:v1-secret"]`); res != "OK" {
		t.Fatalf("unpauseAll = %q", res)
	}
	if fb.tasks[activeGID].State != task.StatePending || fb.tasks[pendingGID].State != task.StatePending {
		t.Fatalf("unpauseAll did not unpause tasks: active=%s pending=%s", fb.tasks[activeGID].State, fb.tasks[pendingGID].State)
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
	activeGID task.GID,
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
		{"getServers_extra", `{"jsonrpc":"2.0","id":"1","method":"aria2.getServers","params":["token:v1-secret","` + activeGID.String() + `","x"]}`},
		{"changeUri_fileIndex_0", `{"jsonrpc":"2.0","id":"1","method":"aria2.changeUri","params":["token:v1-secret","` + activeGID.String() + `",0,[],[]]}`},
		{"changeUri_neg_pos", `{"jsonrpc":"2.0","id":"1","method":"aria2.changeUri","params":["token:v1-secret","` + activeGID.String() + `",1,[],[],-2]}`},
		{"changeUri_missing_args", `{"jsonrpc":"2.0","id":"1","method":"aria2.changeUri","params":["token:v1-secret","` + activeGID.String() + `",1]}`},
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

	smallSrv, err := newServerWithBackend(Config{MaxBodyBytes: 128}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(small): %v", err)
	}
	defer func() { _ = smallSrv.Shutdown(context.Background()) }()
	for _, overSize := range []int{129, 131, 256} {
		oversizedB64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), overSize))
		overPayload := []byte(`{"jsonrpc":"2.0","id":"big-tor","method":"aria2.addTorrent","params":["` + oversizedB64 + `"]}`)
		_, overErr := decodeRPCError(t, smallSrv.handlePayload(context.Background(), overPayload))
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
	exactResp := smallSrv.handlePayload(context.Background(), []byte(`{"jsonrpc":"2.0","id":"ok-tor","method":"aria2.addTorrent","params":["`+wrappedB64+`"]}`))
	if !strings.Contains(string(exactResp), `"result":"`) {
		t.Fatalf("exact/wrapped addTorrent failed: %s", string(exactResp))
	}
	if ok := mustCallRPCOK[string](t, smallSrv.Handler(), "aria2.shutdown", `[]`); ok != "OK" {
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

func TestServer_OptionalWebUIMount(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	uiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("webui:" + r.URL.Path))
	})

	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		WebUI:           uiHandler,
		BuildVersion:    "1.37.0-ui",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	for _, p := range []string{"/", "/index.html", "/js/ariang.js"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "webui:"+p {
			t.Fatalf("GET %s = (%d, %q), want (200, %q)", p, rec.Code, rec.Body.String(), "webui:"+p)
		}
	}

	ver := mustCallRPCOK[VersionDTO](t, srv.Handler(), "aria2.getVersion", `[]`)
	if ver.Version != "1.37.0-ui" {
		t.Fatalf("POST /jsonrpc with WebUI mounted = %+v", ver)
	}
	hzRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hzRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hzRec.Code != http.StatusOK || hzRec.Body.String() != `{"status":"ok"}` {
		t.Fatalf("GET /healthz with WebUI mounted = (%d, %q)", hzRec.Code, hzRec.Body.String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn := dialTestWS(t, ctx, "ws://"+srv.Addr()+"/jsonrpc", nil)
	if err := wsConn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"ui-ws","method":"aria2.getVersion"}`)); err != nil {
		t.Fatalf("WS write with WebUI mounted: %v", err)
	}
	if _, msg, err := wsConn.Read(ctx); err != nil || !strings.Contains(string(msg), "1.37.0-ui") {
		t.Fatalf("WS read with WebUI mounted = (%q, %v)", string(msg), err)
	}
	_ = wsConn.Close(websocket.StatusNormalClosure, "done")

	plainSrv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(plain): %v", err)
	}
	defer func() { _ = plainSrv.Shutdown(context.Background()) }()
	notFoundRec := httptest.NewRecorder()
	plainSrv.Handler().ServeHTTP(notFoundRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("GET / without WebUI = %d, want 404", notFoundRec.Code)
	}
}

func TestServer_OptionalNativeAPIMount(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	uiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("webui:" + r.URL.Path))
	})
	nativeHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("native:" + r.URL.Path))
	})

	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		WebUI:           uiHandler,
		NativeAPI:       nativeHandler,
		BuildVersion:    "2.0.0-mounted",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	for _, p := range []string{"/api/v2/health", "/api/v2/tasks", "/api/v2/events", "/metrics", "/debug/pprof/", "/debug/pprof/cmdline"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "native:"+p {
			t.Fatalf("GET %s = (%d, %q), want (200, %q)", p, rec.Code, rec.Body.String(), "native:"+p)
		}
	}

	ver := mustCallRPCOK[VersionDTO](t, srv.Handler(), "aria2.getVersion", `[]`)
	if ver.Version != "2.0.0-mounted" {
		t.Fatalf("POST /jsonrpc with NativeAPI mounted = %+v", ver)
	}
	hzRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hzRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hzRec.Code != http.StatusOK || hzRec.Body.String() != `{"status":"ok"}` {
		t.Fatalf("GET /healthz with NativeAPI mounted = (%d, %q)", hzRec.Code, hzRec.Body.String())
	}
	uiRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiRec, httptest.NewRequest(http.MethodGet, "/index.html", nil))
	if uiRec.Code != http.StatusOK || uiRec.Body.String() != "webui:/index.html" {
		t.Fatalf("GET /index.html with NativeAPI mounted = (%d, %q)", uiRec.Code, uiRec.Body.String())
	}

	plainSrv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(plain): %v", err)
	}
	defer func() { _ = plainSrv.Shutdown(context.Background()) }()
	for _, p := range []string{"/api/v2/health", "/metrics", "/debug/pprof/"} {
		rec := httptest.NewRecorder()
		plainSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s without NativeAPI = %d, want 404", p, rec.Code)
		}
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

func seedRichFakeBackend(t *testing.T) (*fakeBackend, task.GID, [3]task.GID) {
	t.Helper()
	fb := newFakeBackend(t)
	fb.staticYAML = option.GlobalOptionLayer{
		AllProxy:          algebraic.Some("http://u:secretpass@proxy.local:8080"),
		LegacyPassthrough: map[string]string{"file-allocation": "none"},
	}
	dir, _ := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	rel, _ := pathalg.ParseLocalRootedDestFor("movie.mkv", pathalg.LocalPathFlavorPOSIX)
	var segs interval.Set
	segs, _ = segs.Add(0, 1<<20)
	activeGID := fb.seedTask(t, task.Task{
		State:     task.StateActive,
		Name:      "movie.mkv",
		TargetDir: dir,
		URIs:      []string{"https://cdn.example.com/movie.mkv"},
		Files: []task.TaskFile{{
			Index:           1,
			RelPath:         rel,
			Length:          2 << 20,
			CompletedLength: 1 << 20,
			Selected:        true,
		}},
		Progress: task.TaskProgress{
			TotalLength:     2 << 20,
			CompletedLength: 1 << 20,
			DownloadSpeed:   250000,
			UploadSpeed:     1000,
			Connections:     4,
			Segments:        segs,
		},
	})
	s1 := fb.seedTask(t, task.Task{State: task.StateCompleted, Name: "s1.bin", URIs: []string{"https://example.com/s1"}})
	s2 := fb.seedTask(t, task.Task{State: task.StateError, ErrorCode: 3, ErrorMessage: "404 http://u:p@h/x", Name: "s2.bin", URIs: []string{"https://example.com/s2"}})
	s3 := fb.seedTask(t, task.Task{State: task.StateRemoved, Name: "s3.bin", URIs: []string{"https://example.com/s3"}})
	return fb, activeGID, [3]task.GID{s1, s2, s3}
}

func TestServer_HTTPStatusForSingleErrorsBatchMulticallAndNotifications(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{
		Secret: secret.New("status-secret"),
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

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
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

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
		rec := postJSONRPC(t, h, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid pause HTTP status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
		}
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeAria2InvalidOption {
			t.Fatalf("invalid pause error.code = %d, want %d (msg=%q)", rpcErr.Code, CodeAria2InvalidOption, rpcErr.Message)
		}
	}
}

func TestServer_ExplicitWebSocketOriginMatching(t *testing.T) {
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
	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: corsOrigin,
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(%q): %v", corsOrigin, err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start(%q): %v", corsOrigin, err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws://" + srv.Addr() + "/jsonrpc"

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
	srv, err := newServerWithBackend(Config{
		Secret:       secret.New("ext-secret"),
		BuildVersion: "1.37.0-Kakera",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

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
