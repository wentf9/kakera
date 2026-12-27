package conformance

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"go.uber.org/goleak"
)

func TestMotrix_JSONRPCBatchOrderAndIDs(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	payload := makeDeterministicPayload(0x61, 64<<10)
	fileURL := env.fileSrv.addStatic("/motrix/batch-sample.bin", payload, "")
	gid := callRPC[string](env, "seed", "aria2.addUri", []string{fileURL}, map[string]any{"out": "batch-sample.bin"})
	env.waitStatus(gid, "complete", testPollTimeout)

	batchReq := []map[string]any{
		{"jsonrpc": "2.0", "id": "1", "method": "aria2.getGlobalStat", "params": []any{env.tokenParam()}},
		{"jsonrpc": "2.0", "id": "2", "method": "aria2.tellActive", "params": []any{env.tokenParam()}},
		{"jsonrpc": "2.0", "id": "3", "method": "aria2.tellWaiting", "params": []any{env.tokenParam(), 0, 100}},
		{"jsonrpc": "2.0", "id": "4", "method": "aria2.tellStopped", "params": []any{env.tokenParam(), 0, 100}},
	}
	code, _, raw := env.postJSON(batchReq)
	if code != http.StatusOK {
		t.Fatalf("Motrix batch HTTP %d: %s", code, string(raw))
	}

	var batchResp []rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &batchResp); err != nil {
		t.Fatalf("unmarshal batch response: %v (body=%s)", err, string(raw))
	}
	if len(batchResp) != 4 {
		t.Fatalf("batch response len = %d, want 4", len(batchResp))
	}
	wantIDs := []string{`"1"`, `"2"`, `"3"`, `"4"`}
	for i, item := range batchResp {
		if item.JSONRPC != "2.0" || string(item.ID) != wantIDs[i] || item.Error != nil {
			t.Fatalf("batch[%d] unexpected envelope: id=%s err=%+v", i, string(item.ID), item.Error)
		}
	}

	var stat aria2rpc.GlobalStatDTO
	if err := jsonv2.Unmarshal(batchResp[0].Result, &stat); err != nil || stat.NumStopped != "1" {
		t.Fatalf("batch[0] getGlobalStat = %+v (err=%v)", stat, err)
	}
	if string(batchResp[1].Result) != "[]" || string(batchResp[2].Result) != "[]" {
		t.Fatalf("batch[1..2] expected empty active/waiting lists, got active=%s waiting=%s",
			string(batchResp[1].Result), string(batchResp[2].Result))
	}
	var stopped []map[string]any
	if err := jsonv2.Unmarshal(batchResp[3].Result, &stopped); err != nil || len(stopped) != 1 || stopped[0]["gid"] != gid {
		t.Fatalf("batch[3] tellStopped = %+v (err=%v), want gid %s", stopped, err, gid)
	}
}

func TestMotrix_WebSocketInteractiveSession(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	payload := makeDeterministicPayload(0x72, 2<<20)
	fileURL, gate := env.fileSrv.addGated("/motrix/ws-movie.bin", payload, 512<<10)

	ctx, cancel := context.WithTimeout(context.Background(), testPollTimeout)
	defer cancel()

	ws := env.dialWS(ctx)
	defer ws.close()

	gid := callWSRPC[string](ctx, ws, env.secret, "ws-add", "aria2.addUri", []string{fileURL}, map[string]any{
		"out":                       "ws-movie.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	gate.waitPrefix(t, testPollTimeout)

	waitWSStatus(t, ctx, ws, env.secret, gid, "active")

	if got := callWSRPC[string](ctx, ws, env.secret, "ws-fpause", "aria2.forcePause", gid); got != gid {
		t.Fatalf("ws forcePause = %q, want %q", got, gid)
	}
	waitWSStatus(t, ctx, ws, env.secret, gid, "paused")

	gate.release()
	if got := callWSRPC[string](ctx, ws, env.secret, "ws-unpause", "aria2.unpause", gid); got != gid {
		t.Fatalf("ws unpause = %q, want %q", got, gid)
	}
	doneStatus := waitWSStatus(t, ctx, ws, env.secret, gid, "complete")
	if doneStatus["totalLength"] != "2097152" || doneStatus["completedLength"] != "2097152" || doneStatus["errorCode"] != "0" {
		t.Fatalf("ws complete status unexpected: %+v", doneStatus)
	}

	_, gotHash := env.readDownloadedFile("ws-movie.bin")
	if gotHash != sha256Hex(payload) {
		t.Fatalf("ws-movie.bin SHA-256 = %s, want %s", gotHash, sha256Hex(payload))
	}
}

func waitWSStatus(t *testing.T, ctx context.Context, ws *wsClient, secretToken, gid, want string) map[string]any {
	t.Helper()
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	var last map[string]any
	for {
		last = callWSRPC[map[string]any](ctx, ws, secretToken, "ws-poll", "aria2.tellStatus", gid)
		if last["status"] == want {
			return last
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting over WS for gid %s status=%q; last=%+v", gid, want, last)
		case <-ticker.C:
		}
	}
}

func TestMotrix_NegativeOffsetPagination(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{
		secret:                 testRPCSecret,
		maxConcurrentDownloads: 1,
	})
	defer env.close()

	stoppedInOrder := make([]string, 4)
	for i := range 4 {
		name := "stop-" + string(rune('a'+i)) + ".bin"
		u := env.fileSrv.addStatic("/motrix/"+name, makeDeterministicPayload(byte(0x80+i), 32<<10), "")
		gid := callRPC[string](env, "stop-add", "aria2.addUri", []string{u}, map[string]any{"out": name})
		env.waitStatus(gid, "complete", testPollTimeout)
		stoppedInOrder[i] = gid
	}

	assertGIDList(t, callRPC[[]map[string]any](env, "ts-pos", "aria2.tellStopped", 0, 4, []string{"gid"}),
		[]string{stoppedInOrder[0], stoppedInOrder[1], stoppedInOrder[2], stoppedInOrder[3]})
	assertGIDList(t, callRPC[[]map[string]any](env, "ts-n1", "aria2.tellStopped", -1, 2, []string{"gid"}),
		[]string{stoppedInOrder[3], stoppedInOrder[2]})
	assertGIDList(t, callRPC[[]map[string]any](env, "ts-n2", "aria2.tellStopped", -2, 2, []string{"gid"}),
		[]string{stoppedInOrder[2], stoppedInOrder[1]})
	assertGIDList(t, callRPC[[]map[string]any](env, "ts-n4", "aria2.tellStopped", -4, 2, []string{"gid"}),
		[]string{stoppedInOrder[0]})
	assertGIDList(t, callRPC[[]map[string]any](env, "ts-n5", "aria2.tellStopped", -5, 2, []string{"gid"}),
		nil)
	t.Run("tellStopped_overflow_and_negative_num", func(t *testing.T) {
		assertGIDList(t, callRPC[[]map[string]any](env, "ts-max", "aria2.tellStopped", 1, math.MaxInt, []string{"gid"}),
			[]string{stoppedInOrder[1], stoppedInOrder[2], stoppedInOrder[3]})
		if rpcErr := callRPCExpectError(env, "ts-negnum", "aria2.tellStopped", 0, -1); rpcErr.Code != aria2rpc.CodeInvalidParams {
			t.Fatalf("tellStopped(0, -1) error = %+v, want code %d", rpcErr, aria2rpc.CodeInvalidParams)
		}
	})

	blockerURL, blockerGate := env.fileSrv.addGated("/motrix/blocker.bin", makeDeterministicPayload(0x90, 128<<10), 16<<10)
	blockerGID := callRPC[string](env, "blk-add", "aria2.addUri", []string{blockerURL}, map[string]any{"out": "blocker.bin"})
	blockerGate.waitPrefix(t, testPollTimeout)

	waitingInOrder := make([]string, 4)
	for i := range 4 {
		name := "wait-" + string(rune('a'+i)) + ".bin"
		u := env.fileSrv.addStatic("/motrix/"+name, makeDeterministicPayload(byte(0x91+i), 16<<10), "")
		waitingInOrder[i] = callRPC[string](env, "w-add", "aria2.addUri", []string{u}, map[string]any{"out": name})
	}

	assertGIDList(t, callRPC[[]map[string]any](env, "tw-pos", "aria2.tellWaiting", 0, 4, []string{"gid"}),
		[]string{waitingInOrder[0], waitingInOrder[1], waitingInOrder[2], waitingInOrder[3]})
	assertGIDList(t, callRPC[[]map[string]any](env, "tw-n1", "aria2.tellWaiting", -1, 2, []string{"gid"}),
		[]string{waitingInOrder[3], waitingInOrder[2]})
	assertGIDList(t, callRPC[[]map[string]any](env, "tw-n2", "aria2.tellWaiting", -2, 2, []string{"gid"}),
		[]string{waitingInOrder[2], waitingInOrder[1]})
	assertGIDList(t, callRPC[[]map[string]any](env, "tw-n4", "aria2.tellWaiting", -4, 2, []string{"gid"}),
		[]string{waitingInOrder[0]})
	assertGIDList(t, callRPC[[]map[string]any](env, "tw-n5", "aria2.tellWaiting", -5, 2, []string{"gid"}),
		nil)
	t.Run("tellWaiting_overflow_and_negative_num", func(t *testing.T) {
		assertGIDList(t, callRPC[[]map[string]any](env, "tw-max", "aria2.tellWaiting", 1, math.MaxInt, []string{"gid"}),
			[]string{waitingInOrder[1], waitingInOrder[2], waitingInOrder[3]})
		if rpcErr := callRPCExpectError(env, "tw-negnum", "aria2.tellWaiting", 0, -1); rpcErr.Code != aria2rpc.CodeInvalidParams {
			t.Fatalf("tellWaiting(0, -1) error = %+v, want code %d", rpcErr, aria2rpc.CodeInvalidParams)
		}
	})

	for _, wg := range waitingInOrder {
		_ = callRPC[string](env, "w-rem", "aria2.forceRemove", wg)
	}
	_ = callRPC[string](env, "blk-rem", "aria2.forceRemove", blockerGID)
	blockerGate.release()
}

func TestMotrix_ForceRemoveCORSPreflightAndHealthz(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{
		secret:          testRPCSecret,
		corsAllowOrigin: "http://localhost:16800",
	})
	defer env.close()

	t.Run("cors_preflight_headers", func(t *testing.T) {
		assertMotrixCORSPreflight(t, env)
	})
	t.Run("healthz_liveness", func(t *testing.T) {
		assertMotrixHealthz(t, env)
	})
	t.Run("forceRemove_active_task", func(t *testing.T) {
		assertMotrixForceRemoveActive(t, env)
	})
}

func assertMotrixCORSPreflight(t *testing.T, env *conformanceEnv) {
	t.Helper()
	optReq, err := http.NewRequestWithContext(context.Background(), http.MethodOptions, env.rpcURL(), nil)
	if err != nil {
		t.Fatalf("NewRequest(OPTIONS): %v", err)
	}
	optReq.Header.Set("Origin", "http://localhost:16800")
	optReq.Header.Set("Access-Control-Request-Method", "POST")
	optReq.Header.Set("Access-Control-Request-Headers", "Content-Type")
	optResp, err := env.httpClient.Do(optReq)
	if err != nil {
		t.Fatalf("OPTIONS /jsonrpc: %v", err)
	}
	_ = optResp.Body.Close()
	if optResp.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS /jsonrpc status = %d, want 204", optResp.StatusCode)
	}
	if optResp.Header.Get("Access-Control-Allow-Origin") != "http://localhost:16800" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want http://localhost:16800", optResp.Header.Get("Access-Control-Allow-Origin"))
	}
	methodsHdr := optResp.Header.Get("Access-Control-Allow-Methods")
	for _, m := range []string{"POST", "GET", "OPTIONS"} {
		if !strings.Contains(methodsHdr, m) {
			t.Errorf("Access-Control-Allow-Methods %q missing %q", methodsHdr, m)
		}
	}
	headersHdr := optResp.Header.Get("Access-Control-Allow-Headers")
	for _, h := range []string{"Content-Type", "Authorization"} {
		if !strings.Contains(headersHdr, h) {
			t.Errorf("Access-Control-Allow-Headers %q missing %q", headersHdr, h)
		}
	}
}

func assertMotrixHealthz(t *testing.T, env *conformanceEnv) {
	t.Helper()
	hReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, env.healthzURL(), nil)
	if err != nil {
		t.Fatalf("NewRequest(GET /healthz): %v", err)
	}
	hResp, err := env.httpClient.Do(hReq)
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	hBody, readErr := io.ReadAll(hResp.Body)
	_ = hResp.Body.Close()
	if readErr != nil || hResp.StatusCode != http.StatusOK || strings.TrimSpace(string(hBody)) != `{"status":"ok"}` {
		t.Fatalf("GET /healthz = (%d, %q, err=%v), want (200, {\"status\":\"ok\"})", hResp.StatusCode, string(hBody), readErr)
	}
}

func assertMotrixForceRemoveActive(t *testing.T, env *conformanceEnv) {
	t.Helper()
	fileURL, gate := env.fileSrv.addGated("/motrix/force-remove.bin", makeDeterministicPayload(0xa1, 512<<10), 32<<10)
	gid := callRPC[string](env, "fr-add", "aria2.addUri", []string{fileURL}, map[string]any{"out": "force-remove.bin"})
	gate.waitPrefix(t, testPollTimeout)
	env.waitStatus(gid, "active", testPollTimeout)

	if got := callRPC[string](env, "fr-call", "aria2.forceRemove", gid); got != gid {
		t.Fatalf("forceRemove returned %q, want %q", got, gid)
	}
	env.waitStatus(gid, "removed", testPollTimeout)
	gate.release()

	actives := callRPC[[]map[string]jsontext.Value](env, "fr-active", "aria2.tellActive")
	if len(actives) != 0 {
		t.Fatalf("expected zero active tasks after forceRemove, got %v", actives)
	}
}

func assertGIDList(t *testing.T, items []map[string]any, want []string) {
	t.Helper()
	if len(items) != len(want) {
		t.Fatalf("pagination len = %d (%+v), want %d (%v)", len(items), items, len(want), want)
	}
	for i, w := range want {
		if items[i]["gid"] != w {
			t.Fatalf("pagination[%d] gid = %v, want %s (full=%+v)", i, items[i]["gid"], w, items)
		}
	}
}
