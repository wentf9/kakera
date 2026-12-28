package conformance

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"go.uber.org/goleak"
)

func TestV1_WebSocketPushNotifications(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	ctx, cancel := context.WithTimeout(context.Background(), testPollTimeout)
	defer cancel()

	unauthWS := env.dialWS(ctx)
	defer unauthWS.close()
	_ = callWSRPC[[]string](ctx, unauthWS, "", "ws-unauth-sync", "system.listNotifications")
	unauthErr := callWSRPCExpectError(ctx, unauthWS, "ws-unauth-bad", "aria2.getVersion", "token:wrong-ws-secret")
	if unauthErr.Code != aria2rpc.CodeAria2Unauthorized {
		t.Fatalf("unauthenticated WS bad token error = %+v, want code %d", unauthErr, aria2rpc.CodeAria2Unauthorized)
	}

	ws := env.dialWS(ctx)
	defer ws.close()

	ver := callWSRPC[aria2rpc.VersionDTO](ctx, ws, env.secret, "ws-sync", "aria2.getVersion")
	if ver.Version != testBuildVersion {
		t.Fatalf("ws sync version = %q, want %q", ver.Version, testBuildVersion)
	}

	donePayload := makeDeterministicPayload(0x7a, 128<<10)
	doneURL := env.fileSrv.addStatic("/v1/ws-complete.bin", donePayload, "")
	doneGID := callRPC[string](env, "ws-add-done", "aria2.addUri", []string{doneURL}, map[string]any{
		"out": "ws-complete.bin",
	})
	ws.expectNotification(ctx, "aria2.onDownloadStart", doneGID)
	ws.expectNotification(ctx, "aria2.onDownloadComplete", doneGID)

	_, gotHash := env.readDownloadedFile("ws-complete.bin")
	if gotHash != sha256Hex(donePayload) {
		t.Fatalf("ws-complete.bin SHA-256 = %s, want %s", gotHash, sha256Hex(donePayload))
	}

	if got := callRPC[string](env, "ws-rem-done", "aria2.remove", doneGID); got != doneGID {
		t.Fatalf("aria2.remove(completed) = %q, want %q", got, doneGID)
	}
	env.waitStatus(doneGID, "removed", testPollTimeout)
	if ok := callRPC[string](env, "ws-remres-done", "aria2.removeDownloadResult", doneGID); ok != "OK" {
		t.Fatalf("aria2.removeDownloadResult = %q, want OK", ok)
	}

	ctrlPayload := makeDeterministicPayload(0x7b, 256<<10)
	ctrlURL, ctrlGate := env.fileSrv.addGated("/v1/ws-ctrl.bin", ctrlPayload, 32<<10)
	ctrlGID := callRPC[string](env, "ws-add-ctrl", "aria2.addUri", []string{ctrlURL}, map[string]any{
		"out":                       "ws-ctrl.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	ws.expectNotification(ctx, "aria2.onDownloadStart", ctrlGID)
	ctrlGate.waitPrefix(t, testPollTimeout)

	if got := callRPC[string](env, "ws-pause", "aria2.pause", ctrlGID); got != ctrlGID {
		t.Fatalf("aria2.pause = %q, want %q", got, ctrlGID)
	}
	ws.expectNotification(ctx, "aria2.onDownloadPause", ctrlGID)

	if got := callRPC[string](env, "ws-fremove", "aria2.forceRemove", ctrlGID); got != ctrlGID {
		t.Fatalf("aria2.forceRemove = %q, want %q", got, ctrlGID)
	}
	ws.expectNotification(ctx, "aria2.onDownloadStop", ctrlGID)
	ctrlGate.release()

	errGID := callRPC[string](env, "ws-add-err", "aria2.addUri", []string{env.fileSrv.url("/v1/missing-404.bin")}, map[string]any{
		"out": "ws-missing.bin",
	})
	ws.expectNotification(ctx, "aria2.onDownloadStart", errGID)
	ws.expectNotification(ctx, "aria2.onDownloadError", errGID)

	_ = callWSRPC[[]string](ctx, unauthWS, "", "ws-unauth-check", "system.listNotifications")
	if len(unauthWS.notifs) != 0 {
		t.Fatalf("unauthenticated WS connection leaked push notifications: %+v", unauthWS.notifs)
	}

	_ = callWSRPC[aria2rpc.VersionDTO](ctx, unauthWS, env.secret, "ws-unauth-promote", "aria2.getVersion")
	postAuthURL := env.fileSrv.addStatic("/v1/ws-post-auth.bin", makeDeterministicPayload(0x7c, 64<<10), "")
	postAuthGID := callRPC[string](env, "ws-add-post-auth", "aria2.addUri", []string{postAuthURL}, map[string]any{
		"out": "ws-post-auth.bin",
	})
	ws.expectNotification(ctx, "aria2.onDownloadStart", postAuthGID)
	ws.expectNotification(ctx, "aria2.onDownloadComplete", postAuthGID)
	unauthWS.expectNotification(ctx, "aria2.onDownloadStart", postAuthGID)
	unauthWS.expectNotification(ctx, "aria2.onDownloadComplete", postAuthGID)

	_ = callWSRPC[aria2rpc.GlobalStatDTO](ctx, ws, env.secret, "ws-tail-sync", "aria2.getGlobalStat")
	if len(ws.notifs) != 0 {
		t.Fatalf("unexpected trailing/duplicate WS notifications on authed client: %+v", ws.notifs)
	}
	_ = callWSRPC[aria2rpc.GlobalStatDTO](ctx, unauthWS, env.secret, "ws-unauth-tail-sync", "aria2.getGlobalStat")
	if len(unauthWS.notifs) != 0 {
		t.Fatalf("unexpected trailing/duplicate WS notifications on promoted client: %+v", unauthWS.notifs)
	}
}

func TestV1_AdvancedRPCMethods_PauseAllUnpauseAllChangeUriGetServers(t *testing.T) {
	defer goleak.VerifyNone(t)

	blockedShutdownCh := make(chan bool, 2)
	env := newConformanceEnv(t, envOptions{
		secret: testRPCSecret,
		onShutdown: func(force bool) {
			blockedShutdownCh <- force
		},
	})
	defer env.close()

	verifyPauseAllAndUnpauseAll(t, env)
	verifyChangeURIHotSwapAndGetServers(t, env)
	verifyShutdownDeniedByDefault(t, env, blockedShutdownCh)

	allowedShutdownCh := make(chan bool, 2)
	shutdownEnv := newConformanceEnv(t, envOptions{
		secret:        testRPCSecret,
		allowShutdown: true,
		onShutdown: func(force bool) {
			allowedShutdownCh <- force
		},
	})
	defer shutdownEnv.close()
	verifyShutdownCallbacks(t, shutdownEnv, allowedShutdownCh)
}

func verifyPauseAllAndUnpauseAll(t *testing.T, env *conformanceEnv) {
	t.Helper()
	payloadA := makeDeterministicPayload(0x81, 256<<10)
	payloadB := makeDeterministicPayload(0x82, 256<<10)
	urlA, gateA := env.fileSrv.addGated("/v1/pause-all-a.bin", payloadA, 32<<10)
	urlB, gateB := env.fileSrv.addGated("/v1/pause-all-b.bin", payloadB, 32<<10)

	gidA := callRPC[string](env, "pa-add-a", "aria2.addUri", []string{urlA}, map[string]any{
		"out":                       "pause-all-a.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	gidB := callRPC[string](env, "pa-add-b", "aria2.addUri", []string{urlB}, map[string]any{
		"out":                       "pause-all-b.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	gateA.waitPrefix(t, testPollTimeout)
	gateB.waitPrefix(t, testPollTimeout)
	env.waitStatus(gidA, "active", testPollTimeout)
	env.waitStatus(gidB, "active", testPollTimeout)

	if res := callRPC[string](env, "pa-call", "aria2.pauseAll"); res != "OK" {
		t.Fatalf("aria2.pauseAll = %q, want OK", res)
	}
	env.waitStatus(gidA, "paused", testPollTimeout)
	env.waitStatus(gidB, "paused", testPollTimeout)

	stat := callRPC[aria2rpc.GlobalStatDTO](env, "pa-stat", "aria2.getGlobalStat")
	if stat.NumActive != "0" || stat.NumWaiting != "2" {
		t.Fatalf("getGlobalStat after pauseAll = %+v, want numActive=0 numWaiting=2", stat)
	}

	gateA.release()
	gateB.release()
	if res := callRPC[string](env, "upa-call", "aria2.unpauseAll"); res != "OK" {
		t.Fatalf("aria2.unpauseAll = %q, want OK", res)
	}
	env.waitStatus(gidA, "complete", testPollTimeout)
	env.waitStatus(gidB, "complete", testPollTimeout)

	if _, h := env.readDownloadedFile("pause-all-a.bin"); h != sha256Hex(payloadA) {
		t.Fatalf("pause-all-a.bin SHA-256 = %s, want %s", h, sha256Hex(payloadA))
	}
	if _, h := env.readDownloadedFile("pause-all-b.bin"); h != sha256Hex(payloadB) {
		t.Fatalf("pause-all-b.bin SHA-256 = %s, want %s", h, sha256Hex(payloadB))
	}
}

func verifyChangeURIHotSwapAndGetServers(t *testing.T, env *conformanceEnv) {
	t.Helper()
	swapPayload := makeDeterministicPayload(0x83, 512<<10)
	stalledURL, stalledGate := env.fileSrv.addGated("/v1/swap-stalled.bin", swapPayload, 64<<10)
	healthyPath := "/v1/swap-healthy.bin"
	healthyURL := env.fileSrv.addStatic(healthyPath, swapPayload, "")

	swapGID := callRPC[string](env, "swap-add", "aria2.addUri", []string{stalledURL}, map[string]any{
		"out":                       "hotswap.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	stalledGate.waitPrefix(t, testPollTimeout)
	env.waitStatus(swapGID, "active", testPollTimeout)

	assertGetServersWire(t, env, "swap-srv-before", swapGID, stalledURL)

	counts := callRPC[[2]int](env, "swap-chguri", "aria2.changeUri", swapGID, 1, []string{stalledURL}, []string{healthyURL})
	if counts != [2]int{1, 1} {
		t.Fatalf("aria2.changeUri counts = %v, want [1 1]", counts)
	}

	env.waitStatus(swapGID, "complete", testPollTimeout)
	stalledGate.release()

	if _, h := env.readDownloadedFile("hotswap.bin"); h != sha256Hex(swapPayload) {
		t.Fatalf("hotswap.bin SHA-256 = %s, want %s", h, sha256Hex(swapPayload))
	}
	if len(env.fileSrv.recordedFor(healthyPath)) == 0 {
		t.Fatalf("healthy mirror %s was never contacted after aria2.changeUri", healthyPath)
	}

	uris := callRPC[[]aria2rpc.URIDTO](env, "swap-uris", "aria2.getUris", swapGID)
	if len(uris) != 1 || uris[0].URI != healthyURL {
		t.Fatalf("aria2.getUris after hot-swap = %+v, want [%s]", uris, healthyURL)
	}
	assertGetServersWire(t, env, "swap-srv-after", swapGID, healthyURL)
}

func assertGetServersWire(t *testing.T, env *conformanceEnv, reqID, gid, wantURI string) {
	t.Helper()
	code, _, raw := env.postJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  "aria2.getServers",
		"params":  []any{env.tokenParam(), gid},
	})
	if code != http.StatusOK {
		t.Fatalf("aria2.getServers HTTP %d: %s", code, string(raw))
	}
	auditAria2WireJSON(t, reqID, raw)

	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error != nil {
		t.Fatalf("aria2.getServers decode err=%v rpcErr=%+v", err, resp.Error)
	}
	var files []aria2rpc.FileServersDTO
	if err := jsonv2.Unmarshal(resp.Result, &files); err != nil {
		t.Fatalf("unmarshal getServers result %s: %v", string(resp.Result), err)
	}
	if len(files) != 1 || files[0].Index != "1" {
		t.Fatalf("getServers files = %+v, want 1 file with index=\"1\"", files)
	}
	if len(files[0].Servers) != 1 {
		t.Fatalf("getServers[0].Servers = %+v, want 1 server", files[0].Servers)
	}
	srv := files[0].Servers[0]
	if srv.URI != wantURI || srv.CurrentURI != wantURI {
		t.Fatalf("getServers server = %+v, want uri/currentUri=%q", srv, wantURI)
	}
	if speed, err := strconv.ParseInt(srv.DownloadSpeed, 10, 64); err != nil || speed < 0 {
		t.Fatalf("getServers downloadSpeed = %q, want non-negative integer string (err=%v)", srv.DownloadSpeed, err)
	}
}

func verifyShutdownDeniedByDefault(t *testing.T, env *conformanceEnv, shutdownCh <-chan bool) {
	t.Helper()
	if errObj := callRPCExpectError(env, "sd-deny-graceful", "aria2.shutdown"); errObj.Code != aria2rpc.CodeAria2Unauthorized {
		t.Fatalf("aria2.shutdown with allowShutdown=false code = %d, want %d (%+v)",
			errObj.Code, aria2rpc.CodeAria2Unauthorized, errObj)
	}
	if errObj := callRPCExpectError(env, "sd-deny-force", "aria2.forceShutdown"); errObj.Code != aria2rpc.CodeAria2Unauthorized {
		t.Fatalf("aria2.forceShutdown with allowShutdown=false code = %d, want %d (%+v)",
			errObj.Code, aria2rpc.CodeAria2Unauthorized, errObj)
	}
	select {
	case forced := <-shutdownCh:
		t.Fatalf("OnShutdown(%v) unexpectedly fired when allowShutdown=false", forced)
	default:
	}
}

func verifyShutdownCallbacks(t *testing.T, env *conformanceEnv, shutdownCh <-chan bool) {
	t.Helper()
	if res := callRPC[string](env, "sd-graceful", "aria2.shutdown"); res != "OK" {
		t.Fatalf("aria2.shutdown = %q, want OK", res)
	}
	if forced := awaitBool(t, shutdownCh, 5*time.Second, "aria2.shutdown"); forced {
		t.Fatal("aria2.shutdown invoked OnShutdown(true), want force=false")
	}

	if res := callRPC[string](env, "sd-force", "aria2.forceShutdown"); res != "OK" {
		t.Fatalf("aria2.forceShutdown = %q, want OK", res)
	}
	if forced := awaitBool(t, shutdownCh, 5*time.Second, "aria2.forceShutdown"); !forced {
		t.Fatal("aria2.forceShutdown invoked OnShutdown(false), want force=true")
	}
}

func awaitBool(t *testing.T, ch <-chan bool, timeout time.Duration, label string) bool {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("timed out after %v waiting for %s OnShutdown callback", timeout, label)
		return false
	}
}

func TestV1_CheckCertificateFalseSelfSignedHTTPS(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	tlsPayload := makeDeterministicPayload(0x9a, 128<<10)
	tlsETag := `"` + sha256Hex(tlsPayload)[:16] + `"`
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tls/self-signed.bin" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", tlsETag)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "self-signed.bin", time.Unix(1700000000, 0), bytes.NewReader(tlsPayload))
	}))
	tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0)
	defer tlsSrv.Close()

	tlsURL := tlsSrv.URL + "/tls/self-signed.bin"

	t.Run("default_check_certificate_rejects_self_signed", func(t *testing.T) {
		failGID := callRPC[string](env, "tls-fail-add", "aria2.addUri", []string{tlsURL}, map[string]any{
			"out":        "tls-fail.bin",
			"max-tries":  "1",
			"retry-wait": "0",
		})
		failOpts := callRPC[map[string]string](env, "tls-fail-opt", "aria2.getOption", failGID)
		if failOpts["check-certificate"] != "true" {
			t.Fatalf("default task getOption[check-certificate] = %q, want \"true\"", failOpts["check-certificate"])
		}
		failStatus := env.waitStatus(failGID, "error", testPollTimeout)
		if code, _ := failStatus["errorCode"].(string); code == "" || code == "0" {
			t.Fatalf("expected non-zero errorCode for self-signed TLS failure, got %+v", failStatus)
		}
		errMsg, _ := failStatus["errorMessage"].(string)
		lowerMsg := strings.ToLower(errMsg)
		if !strings.Contains(lowerMsg, "x509") && !strings.Contains(lowerMsg, "certificate") && !strings.Contains(lowerMsg, "tls") {
			t.Fatalf("expected TLS/x509 verification failure in errorMessage, got %q", errMsg)
		}
	})

	t.Run("check_certificate_false_succeeds", func(t *testing.T) {
		okGID := callRPC[string](env, "tls-ok-add", "aria2.addUri", []string{tlsURL}, map[string]any{
			"out":               "tls-ok.bin",
			"check-certificate": "false",
		})
		okStatus := env.waitStatus(okGID, "complete", testPollTimeout)
		if okStatus["errorCode"] != "0" {
			t.Fatalf("check-certificate=false status errorCode = %v, want \"0\"", okStatus["errorCode"])
		}
		_, gotHash := env.readDownloadedFile("tls-ok.bin")
		if gotHash != sha256Hex(tlsPayload) {
			t.Fatalf("tls-ok.bin SHA-256 = %s, want %s", gotHash, sha256Hex(tlsPayload))
		}
		okOpts := callRPC[map[string]string](env, "tls-ok-opt", "aria2.getOption", okGID)
		if okOpts["check-certificate"] != "false" {
			t.Fatalf("getOption[check-certificate] = %q, want \"false\"", okOpts["check-certificate"])
		}
		gopts := callRPC[map[string]string](env, "tls-glob-opt", "aria2.getGlobalOption")
		if gopts["check-certificate"] != "true" {
			t.Fatalf("getGlobalOption[check-certificate] = %q, want \"true\" (per-task override must not leak)", gopts["check-certificate"])
		}
	})
}
