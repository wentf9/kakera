package aria2rpc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"go.uber.org/goleak"
)

func postJSONRPC(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/jsonrpc", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeRPCError(t *testing.T, body []byte) (string, rpcError) {
	t.Helper()
	var env struct {
		ID    jsontext.Value `json:"id"`
		Error rpcError       `json:"error"`
	}
	if err := jsonv2.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal error response: %v (body=%s)", err, string(body))
	}
	return string(env.ID), env.Error
}

func TestRPC_EnvelopeIDPreservationAndProtocolErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{BuildVersion: "1.37.0-test"}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	for _, tc := range []struct {
		name   string
		reqID  string
		wantID string
	}{
		{"string_id", `"req-abc"`, `"req-abc"`},
		{"int_id", `42`, `42`},
		{"float_id", `3.5`, `3.5`},
		{"null_id", `null`, `null`},
	} {
		rec := postJSONRPC(t, srv.Handler(), `{"jsonrpc":"2.0","id":`+tc.reqID+`,"method":"aria2.getVersion","params":[]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.name, rec.Code)
		}
		var env struct {
			JSONRPC string         `json:"jsonrpc"`
			ID      jsontext.Value `json:"id"`
			Result  VersionDTO     `json:"result"`
		}
		if err := jsonv2.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("%s: unmarshal response: %v", tc.name, err)
		}
		if env.JSONRPC != "2.0" || string(env.ID) != tc.wantID || env.Result.Version != "1.37.0-test" {
			t.Fatalf("%s: unexpected envelope: %+v (id=%s)", tc.name, env, string(env.ID))
		}
	}

	for _, tc := range []struct {
		name     string
		body     string
		wantCode int
	}{
		{"empty_batch", `[]`, CodeInvalidRequest},
		{"malformed_json", `{"jsonrpc":"2.0",`, CodeParseError},
		{"empty_body", `   `, CodeParseError},
		{"scalar_json", `123`, CodeInvalidRequest},
		{"bad_id_bool", `{"jsonrpc":"2.0","id":true,"method":"aria2.getVersion"}`, CodeInvalidRequest},
		{"wrong_version", `{"jsonrpc":"1.0","id":"1","method":"aria2.getVersion"}`, CodeInvalidRequest},
		{"non_array_params", `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion","params":{}}`, CodeInvalidParams},
		{"unknown_method", `{"jsonrpc":"2.0","id":"1","method":"foo.bar"}`, CodeMethodNotFound},
	} {
		rec := postJSONRPC(t, srv.Handler(), tc.body)
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != tc.wantCode {
			t.Errorf("%s: code = %d, want %d (msg=%q)", tc.name, rpcErr.Code, tc.wantCode, rpcErr.Message)
		}
	}
}

func TestRPC_BatchAndNotifications(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{BuildVersion: "1.37.0-test"}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	notifRec := postJSONRPC(t, srv.Handler(), `{"jsonrpc":"2.0","method":"aria2.addUri","params":[["https://example.com/n.bin"]]}`)
	if notifRec.Code != http.StatusNoContent || notifRec.Body.Len() != 0 {
		t.Fatalf("notification response = (%d, %q), want (204, empty)", notifRec.Code, notifRec.Body.String())
	}
	if len(fb.waitingOrder) != 1 {
		t.Fatalf("notification did not execute addUri; waiting count = %d", len(fb.waitingOrder))
	}

	batchBody := `[
		{"jsonrpc":"2.0","id":"b1","method":"aria2.getVersion"},
		{"jsonrpc":"2.0","method":"aria2.getGlobalStat"},
		{"jsonrpc":"2.0","id":2,"method":"aria2.unknownMethod"},
		{"jsonrpc":"2.0","id":null,"method":"aria2.tellActive","params":[]}
	]`
	batchRec := postJSONRPC(t, srv.Handler(), batchBody)
	if batchRec.Code != http.StatusOK {
		t.Fatalf("batch status = %d, want 200", batchRec.Code)
	}
	var batchOut []map[string]jsontext.Value
	if err := jsonv2.Unmarshal(batchRec.Body.Bytes(), &batchOut); err != nil {
		t.Fatalf("unmarshal batch output: %v (body=%s)", err, batchRec.Body.String())
	}
	if len(batchOut) != 3 {
		t.Fatalf("batch output len = %d, want 3 (notification omitted)", len(batchOut))
	}
	if string(batchOut[0]["id"]) != `"b1"` || len(batchOut[0]["result"]) == 0 {
		t.Fatalf("batch[0] unexpected: %v", batchOut[0])
	}
	if string(batchOut[1]["id"]) != `2` || len(batchOut[1]["error"]) == 0 {
		t.Fatalf("batch[1] unexpected: %v", batchOut[1])
	}
	if string(batchOut[2]["id"]) != `null` || string(batchOut[2]["result"]) != `[]` {
		t.Fatalf("batch[2] expected id=null result=[], got %v", batchOut[2])
	}

	allNotif := postJSONRPC(t, srv.Handler(), `[
		{"jsonrpc":"2.0","method":"aria2.getVersion"},
		{"jsonrpc":"2.0","method":"aria2.getGlobalStat"}
	]`)
	if allNotif.Code != http.StatusNoContent || allNotif.Body.Len() != 0 {
		t.Fatalf("all-notification batch = (%d, %q), want (204, empty)", allNotif.Code, allNotif.Body.String())
	}
}

func TestSystemMulticall_WrappingAndPartialErrorIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	gid := fb.seedTask(t, task.Task{
		State: task.StateActive,
		Name:  "demo.iso",
		URIs:  []string{"https://example.com/demo.iso"},
		Progress: task.TaskProgress{
			TotalLength:     2 << 20,
			CompletedLength: 1 << 20,
			DownloadSpeed:   50000,
		},
	})
	srv, err := newServerWithBackend(Config{
		Secret:       secret.New("s3cr3t-tok"),
		BuildVersion: "1.37.0-mc",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	mcReq := `{
		"jsonrpc": "2.0",
		"id": "mc-1",
		"method": "system.multicall",
		"params": [[
			{"methodName": "aria2.getVersion", "params": ["token:s3cr3t-tok"]},
			{"methodName": "aria2.tellStatus", "params": ["token:WRONG-INNER-TOKEN", "` + gid.String() + `"]},
			{"methodName": "aria2.tellStatus", "params": ["token:s3cr3t-tok", "ffffffffffffffff"]},
			{"methodName": "aria2.tellStatus", "params": ["token:s3cr3t-tok", "` + gid.String() + `", ["gid", "status"]]},
			{"methodName": "system.multicall", "params": [[]]},
			{"methodName": "aria2.tellWaiting", "params": ["token:s3cr3t-tok", 0, 10]},
			"not-an-object"
		]]
	}`
	rec := postJSONRPC(t, srv.Handler(), mcReq)
	if strings.Contains(rec.Body.String(), "WRONG-INNER-TOKEN") || strings.Contains(rec.Body.String(), "s3cr3t-tok") {
		t.Fatalf("multicall response leaked secret token: %s", rec.Body.String())
	}

	var mcResp struct {
		Result []jsontext.Value `json:"result"`
	}
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &mcResp); err != nil || len(mcResp.Result) != 7 {
		t.Fatalf("multicall result decode failed (len=%d, err=%v): %s", len(mcResp.Result), err, rec.Body.String())
	}

	assertMulticallVersionWrapped(t, mcResp.Result[0], "1.37.0-mc")
	assertMulticallErrorCode(t, mcResp.Result[1], CodeAria2Unauthorized, "Unauthorized")
	assertMulticallErrorCode(t, mcResp.Result[2], CodeAria2NotFound, "")
	assertMulticallProjectedStatus(t, mcResp.Result[3], gid.String())
	assertMulticallErrorCode(t, mcResp.Result[4], CodeInvalidRequest, "")
	if string(mcResp.Result[5]) != `[[]]` {
		t.Fatalf("entry 5 expected [[]], got %s", string(mcResp.Result[5]))
	}
	assertMulticallErrorCode(t, mcResp.Result[6], CodeInvalidRequest, "")
}

func TestSystemMulticall_OuterTokenAuth(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{
		Secret:       secret.New("s3cr3t-tok"),
		BuildVersion: "1.37.0-mc",
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	outerOKReq := `{
		"jsonrpc": "2.0",
		"id": "mc-outer",
		"method": "system.multicall",
		"params": [
			"token:s3cr3t-tok",
			[
				{"methodName": "aria2.getVersion", "params": []},
				{"methodName": "aria2.getGlobalStat", "params": ["token:s3cr3t-tok"]},
				{"methodName": "aria2.getVersion", "params": ["token:bad-override"]}
			]
		]
	}`
	outerOKRec := postJSONRPC(t, srv.Handler(), outerOKReq)
	if strings.Contains(outerOKRec.Body.String(), "bad-override") {
		t.Fatalf("outer multicall echoed bad inner token: %s", outerOKRec.Body.String())
	}
	var outerResp struct {
		Result []jsontext.Value `json:"result"`
	}
	if err := jsonv2.Unmarshal(outerOKRec.Body.Bytes(), &outerResp); err != nil || len(outerResp.Result) != 3 {
		t.Fatalf("outer multicall unmarshal failed: %v (body=%s)", err, outerOKRec.Body.String())
	}
	if outerResp.Result[0].Kind() != '[' || outerResp.Result[1].Kind() != '[' {
		t.Fatalf("expected inner calls 0 & 1 wrapped in arrays, got %s", outerOKRec.Body.String())
	}
	assertMulticallErrorCode(t, outerResp.Result[2], CodeAria2Unauthorized, "Unauthorized")

	outerBadReq := `{"jsonrpc":"2.0","id":"mc-bad","method":"system.multicall","params":["token:WRONG-OUTER",[{"methodName":"aria2.getVersion","params":[]}]]}`
	outerBadRec := postJSONRPC(t, srv.Handler(), outerBadReq)
	if strings.Contains(outerBadRec.Body.String(), "WRONG-OUTER") {
		t.Fatalf("wrong outer token echoed in response: %s", outerBadRec.Body.String())
	}
	_, rpcErr := decodeRPCError(t, outerBadRec.Body.Bytes())
	if rpcErr.Code != CodeAria2Unauthorized || rpcErr.Message != "Unauthorized" {
		t.Fatalf("expected outer Unauthorized, got %+v", rpcErr)
	}

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":"1","method":"system.multicall","params":[]}`,
		`{"jsonrpc":"2.0","id":"1","method":"system.multicall","params":["not-a-token",[]]}`,
		`{"jsonrpc":"2.0","id":"1","method":"system.multicall","params":["not-an-array"]}`,
		`{"jsonrpc":"2.0","id":"1","method":"system.multicall","params":[1,2,3]}`,
	} {
		rec := postJSONRPC(t, srv.Handler(), body)
		_, e := decodeRPCError(t, rec.Body.Bytes())
		if e.Code != CodeInvalidParams {
			t.Errorf("body %s: code = %d, want %d", body, e.Code, CodeInvalidParams)
		}
	}
}

func TestSystemListMethodsAndNotifications(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{Secret: secret.New("tok")}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	mRec := postJSONRPC(t, srv.Handler(), `{"jsonrpc":"2.0","id":"m","method":"system.listMethods"}`)
	var mResp struct {
		Result []string `json:"result"`
	}
	if err := jsonv2.Unmarshal(mRec.Body.Bytes(), &mResp); err != nil {
		t.Fatalf("unmarshal listMethods: %v", err)
	}
	if !slices.IsSorted(mResp.Result) {
		t.Fatalf("system.listMethods must be sorted alphabetically: %v", mResp.Result)
	}
	wantMethods := []string{
		"aria2.addMetalink", "aria2.addTorrent", "aria2.addUri", "aria2.changeGlobalOption",
		"aria2.changeOption", "aria2.changePosition", "aria2.changeUri",
		"aria2.forcePause", "aria2.forcePauseAll", "aria2.forceRemove",
		"aria2.forceShutdown", "aria2.getFiles", "aria2.getGlobalOption",
		"aria2.getGlobalStat", "aria2.getOption", "aria2.getPeers",
		"aria2.getServers", "aria2.getUris", "aria2.getVersion",
		"aria2.pause", "aria2.pauseAll", "aria2.purgeDownloadResult",
		"aria2.remove", "aria2.removeDownloadResult", "aria2.shutdown",
		"aria2.tellActive", "aria2.tellStatus", "aria2.tellStopped",
		"aria2.tellWaiting", "aria2.unpause", "aria2.unpauseAll",
		"system.listMethods", "system.listNotifications", "system.multicall",
	}
	if !slices.Equal(mResp.Result, wantMethods) {
		t.Fatalf("system.listMethods =\n%v\nwant:\n%v", mResp.Result, wantMethods)
	}

	nRec := postJSONRPC(t, srv.Handler(), `{"jsonrpc":"2.0","id":"n","method":"system.listNotifications"}`)
	var nResp struct {
		Result []string `json:"result"`
	}
	if err := jsonv2.Unmarshal(nRec.Body.Bytes(), &nResp); err != nil {
		t.Fatalf("unmarshal listNotifications: %v", err)
	}
	wantNotifications := []string{
		"aria2.onBtDownloadComplete",
		"aria2.onDownloadComplete",
		"aria2.onDownloadError",
		"aria2.onDownloadPause",
		"aria2.onDownloadStart",
		"aria2.onDownloadStop",
	}
	if !slices.Equal(nResp.Result, wantNotifications) {
		t.Fatalf("system.listNotifications = %v, want %v", nResp.Result, wantNotifications)
	}
}

func TestSystemMulticall_V1MethodsAndAuth(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	gid := fb.seedTask(t, task.Task{
		State: task.StateActive,
		Name:  "multi.bin",
		URIs:  []string{"https://mirror1.example.com/multi.bin"},
	})
	fb.peers[gid] = []engine.PeerInfo{{
		PeerID:        "-KK0100-peer1",
		IP:            "198.51.100.7",
		Port:          6881,
		Bitfield:      "ff",
		AmChoking:     false,
		PeerChoking:   false,
		Seeder:        true,
		DownloadSpeed: 1000,
		UploadSpeed:   500,
	}}
	fb.servers[gid] = []engine.FileServers{{
		Index: 1,
		Servers: []engine.ServerInfo{{
			URI:           "https://mirror1.example.com/multi.bin",
			CurrentURI:    "https://cdn.example.com/multi.bin",
			DownloadSpeed: 2048,
		}},
	}}

	shutdownCh := make(chan bool, 2)
	srv, err := newServerWithBackend(Config{
		Secret: secret.New("mc-v1-secret"),
		OnShutdown: func(force bool) {
			shutdownCh <- force
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	torrentB64 := base64.StdEncoding.EncodeToString(mustValidTorrentBytes("ubuntu.iso"))
	mcReq := `{
		"jsonrpc": "2.0",
		"id": "mc-v1",
		"method": "system.multicall",
		"params": [
			"token:mc-v1-secret",
			[
				{"methodName": "aria2.addTorrent", "params": ["` + torrentB64 + `", ["https://webseed.example.com/u.iso"], {"check-certificate": "false"}, 0]},
				{"methodName": "aria2.getPeers", "params": ["` + gid.String() + `"]},
				{"methodName": "aria2.getServers", "params": ["` + gid.String() + `"]},
				{"methodName": "aria2.changeUri", "params": ["` + gid.String() + `", 1, ["https://mirror1.example.com/multi.bin"], ["https://mirror2.example.com/multi.bin"], 0]},
				{"methodName": "aria2.pauseAll", "params": []},
				{"methodName": "aria2.unpauseAll", "params": []},
				{"methodName": "aria2.forcePauseAll", "params": []},
				{"methodName": "aria2.shutdown", "params": []}
			]
		]
	}`
	rec := postJSONRPC(t, srv.Handler(), mcReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("multicall v1 HTTP status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Result []jsontext.Value `json:"result"`
	}
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Result) != 8 {
		t.Fatalf("multicall v1 result len=%d err=%v body=%s", len(resp.Result), err, rec.Body.String())
	}
	var addedGID []string
	if err := jsonv2.Unmarshal(resp.Result[0], &addedGID); err != nil || len(addedGID) != 1 || len(addedGID[0]) != 16 {
		t.Fatalf("multicall addTorrent = %s (err=%v)", string(resp.Result[0]), err)
	}
	var peersWrap [][]PeerDTO
	if err := jsonv2.Unmarshal(resp.Result[1], &peersWrap); err != nil || len(peersWrap) != 1 || len(peersWrap[0]) != 1 || peersWrap[0][0].Port != "6881" {
		t.Fatalf("multicall getPeers = %s (err=%v)", string(resp.Result[1]), err)
	}
	var srvsWrap [][]FileServersDTO
	if err := jsonv2.Unmarshal(resp.Result[2], &srvsWrap); err != nil || len(srvsWrap) != 1 || len(srvsWrap[0]) != 1 || srvsWrap[0][0].Servers[0].DownloadSpeed != "2048" {
		t.Fatalf("multicall getServers = %s (err=%v)", string(resp.Result[2]), err)
	}
	var chURIWrap [][2]int
	if err := jsonv2.Unmarshal(resp.Result[3], &chURIWrap); err != nil || len(chURIWrap) != 1 || chURIWrap[0] != [2]int{1, 1} {
		t.Fatalf("multicall changeUri = %s (err=%v)", string(resp.Result[3]), err)
	}
	for idx := 4; idx <= 7; idx++ {
		if string(resp.Result[idx]) != `["OK"]` {
			t.Fatalf("multicall entry %d = %s, want [\"OK\"]", idx, string(resp.Result[idx]))
		}
	}

	if got := waitBoolChan(t, shutdownCh); got {
		t.Fatal("first multicall shutdown callback force=true, want false")
	}

	mcForce := `{"jsonrpc":"2.0","id":"mc-force","method":"system.multicall","params":["token:mc-v1-secret",[{"methodName":"aria2.forceShutdown","params":[]}]]}`
	recForce := postJSONRPC(t, srv.Handler(), mcForce)
	if recForce.Code != http.StatusOK || !strings.Contains(recForce.Body.String(), `[["OK"]]`) {
		t.Fatalf("multicall forceShutdown = (%d, %s)", recForce.Code, recForce.Body.String())
	}
	if got := waitBoolChan(t, shutdownCh); !got {
		t.Fatal("escalated multicall forceShutdown callback force=false, want true")
	}
}

func assertMulticallVersionWrapped(t *testing.T, raw jsontext.Value, wantVer string) {
	t.Helper()
	var wrapped []VersionDTO
	if err := jsonv2.Unmarshal(raw, &wrapped); err != nil || len(wrapped) != 1 || wrapped[0].Version != wantVer {
		t.Fatalf("expected [%s], got %s (err=%v)", wantVer, string(raw), err)
	}
}

func assertMulticallErrorCode(t *testing.T, raw jsontext.Value, wantCode int, wantMsg string) {
	t.Helper()
	var e rpcError
	if err := jsonv2.Unmarshal(raw, &e); err != nil || e.Code != wantCode {
		t.Fatalf("expected error code %d, got %s (err=%v)", wantCode, string(raw), err)
	}
	if wantMsg != "" && e.Message != wantMsg {
		t.Fatalf("expected error message %q, got %q", wantMsg, e.Message)
	}
}

func assertMulticallProjectedStatus(t *testing.T, raw jsontext.Value, wantGID string) {
	t.Helper()
	var wrapped []map[string]any
	if err := jsonv2.Unmarshal(raw, &wrapped); err != nil || len(wrapped) != 1 ||
		wrapped[0]["gid"] != wantGID || wrapped[0]["status"] != "active" || len(wrapped[0]) != 2 {
		t.Fatalf("expected projected [status] for %s, got %s (err=%v)", wantGID, string(raw), err)
	}
}

func readBodyString(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return string(bytes.TrimSpace(b))
}
