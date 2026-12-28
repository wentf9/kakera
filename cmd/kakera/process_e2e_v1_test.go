//go:build e2e

package main

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
	"go.uber.org/goleak"
)

type e2eWSNotification struct {
	Method string
	TaskID string
	HasID  bool
}

func (d *e2eDaemon) WaitCleanExit(t *testing.T, timeout time.Duration) {
	t.Helper()
	if d.cleaned.Swap(true) {
		return
	}
	select {
	case err := <-d.waitCh:
		_ = d.nursery.Close()
		if err != nil {
			t.Fatalf("kakera process exited non-zero after RPC shutdown: %v\nstderr:\n%s", err, d.Stderr())
		}
	case <-time.After(timeout):
		_ = d.cmd.Process.Kill()
		<-d.waitCh
		_ = d.nursery.Close()
		t.Fatalf("kakera process did not exit within %v after RPC shutdown\nstderr:\n%s", timeout, d.Stderr())
	}
}

func TestE2E_V1_WSPushWebUIAdvancedRPCAndShutdown(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		payloadSize  int64 = 4 * e2eMiB
		serverSecret       = "e2e-v1-srv-secret-88"
		aria2Secret        = "e2e-v1-aria2-secret-88"
	)
	slowSpec := newE2EFileSpec(505, payloadSize, `"e2e-v1-swap"`, "")
	slowSpec.throttleBps.Store(128 << 10)
	fastSpec := newE2EFileSpec(505, payloadSize, `"e2e-v1-swap"`, "")
	wantHash := fastSpec.sha256Hex()

	httpSrv := startE2EHTTPServer(t, map[string]e2eFileSpec{
		"/slow.bin": slowSpec,
		"/fast.bin": fastSpec,
	})

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	daemon := startE2EDaemonWithEnv(t, dlDir, stateDir, serverSecret, []string{
		config.EnvCompatAria2Enabled + "=true",
		config.EnvCompatAria2Secret + "=" + aria2Secret,
		config.EnvCompatAria2AllowShutdown + "=true",
	}, "--web-ui")

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	verifyE2EWebUIAndCapabilities(t, client, daemon.addr, aria2Secret)

	unauthWS := dialTestWS(t, daemon.addr, "/jsonrpc")
	authedWS := dialTestWS(t, daemon.addr, "/jsonrpc")
	authenticateE2EWS(t, authedWS, aria2Secret)

	unauthNotifCh := make(chan e2eWSNotification, 32)
	unauthRespCh := make(chan []byte, 4)
	authedNotifCh := make(chan e2eWSNotification, 32)
	wsNursery := startE2EWSReaders(t, unauthWS, authedWS, unauthNotifCh, unauthRespCh, authedNotifCh)

	slowURL := httpSrv.URL + "/slow.bin"
	fastURL := httpSrv.URL + "/fast.bin"
	taskID := mustCallE2ERPC[string](t, client, daemon.addr, "aria2.addUri", []any{
		"token:" + aria2Secret,
		[]string{slowURL},
		map[string]any{
			"out":                       "v1-e2e.bin",
			"split":                     "2",
			"max-connection-per-server": "2",
			"checksum":                  "sha-256=" + wantHash,
		},
	})

	waitE2EWSNotification(t, authedNotifCh, "aria2.onDownloadStart", taskID, 15*time.Second)

	servers := mustCallE2ERPC[[]map[string]any](t, client, daemon.addr, "aria2.getServers", []any{"token:" + aria2Secret, taskID})
	verifyE2EGetServers(t, servers, slowURL)

	if res := mustCallE2ERPC[string](t, client, daemon.addr, "aria2.pauseAll", []any{"token:" + aria2Secret}); res != "OK" {
		t.Fatalf("aria2.pauseAll = %q, want OK", res)
	}
	waitE2EWSNotification(t, authedNotifCh, "aria2.onDownloadPause", taskID, 15*time.Second)

	counts := mustCallE2ERPC[[]int](t, client, daemon.addr, "aria2.changeUri", []any{
		"token:" + aria2Secret, taskID, 1, []string{slowURL}, []string{fastURL},
	})
	if len(counts) != 2 || counts[0] != 1 || counts[1] != 1 {
		t.Fatalf("aria2.changeUri counts = %v, want [1, 1]", counts)
	}

	if res := mustCallE2ERPC[string](t, client, daemon.addr, "aria2.unpauseAll", []any{"token:" + aria2Secret}); res != "OK" {
		t.Fatalf("aria2.unpauseAll = %q, want OK", res)
	}
	waitE2EWSNotification(t, authedNotifCh, "aria2.onDownloadComplete", taskID, 20*time.Second)

	assertUnauthWSZeroNotifications(t, unauthWS, unauthNotifCh, unauthRespCh)

	gotHash, gotLen := sha256FileHex(t, filepath.Join(dlDir, "v1-e2e.bin"))
	if gotLen != payloadSize || gotHash != wantHash {
		t.Fatalf("v1-e2e.bin mismatch: len=%d (want %d) sha256=%s (want %s)", gotLen, payloadSize, gotHash, wantHash)
	}

	_ = unauthWS.Close()
	_ = authedWS.Close()
	_ = wsNursery.Close()

	if res := mustCallE2ERPC[string](t, client, daemon.addr, "aria2.shutdown", []any{"token:" + aria2Secret}); res != "OK" {
		t.Fatalf("aria2.shutdown = %q, want OK", res)
	}
	daemon.WaitCleanExit(t, 10*time.Second)
	assertNoSecretLeak(t, "daemon stderr", daemon.Stderr(), serverSecret, aria2Secret)
}

func authenticateE2EWS(t *testing.T, ws *testWSConn, aria2Secret string) {
	t.Helper()
	authReq, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "ws-auth",
		"method":  "aria2.getVersion",
		"params":  []any{"token:" + aria2Secret},
	})
	if err != nil {
		t.Fatalf("marshal ws auth request: %v", err)
	}
	if err := ws.SendText(authReq); err != nil {
		t.Fatalf("send ws auth request: %v", err)
	}
	raw := readWSResponseForID(t, ws, "ws-auth", 10*time.Second)
	var env e2eRPCEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil || env.Error != nil {
		t.Fatalf("ws auth failed: err=%v rpcErr=%+v raw=%s", err, env.Error, string(raw))
	}
}

func startE2EWSReaders(
	t *testing.T,
	unauthWS, authedWS *testWSConn,
	unauthNotifCh chan<- e2eWSNotification,
	unauthRespCh chan<- []byte,
	authedNotifCh chan<- e2eWSNotification,
) *conc.Nursery {
	t.Helper()
	wsNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = unauthWS.Close()
		_ = authedWS.Close()
		t.Fatalf("NewNursery: %v", err)
	}
	if err := wsNursery.Go(func(context.Context) error {
		readE2EWSFrames(unauthWS, unauthNotifCh, unauthRespCh)
		return nil
	}); err != nil {
		_ = unauthWS.Close()
		_ = authedWS.Close()
		_ = wsNursery.Close()
		t.Fatalf("launch unauth WS reader: %v", err)
	}
	if err := wsNursery.Go(func(context.Context) error {
		readE2EWSFrames(authedWS, authedNotifCh, nil)
		return nil
	}); err != nil {
		_ = unauthWS.Close()
		_ = authedWS.Close()
		_ = wsNursery.Close()
		t.Fatalf("launch authed WS reader: %v", err)
	}
	return wsNursery
}

func assertUnauthWSZeroNotifications(
	t *testing.T,
	unauthWS *testWSConn,
	unauthNotifCh <-chan e2eWSNotification,
	unauthRespCh <-chan []byte,
) {
	t.Helper()
	probeReq := []byte(`{"jsonrpc":"2.0","id":"unauth-barrier","method":"aria2.getVersion","params":[]}`)
	if err := unauthWS.SendText(probeReq); err != nil {
		t.Fatalf("send unauth WS barrier request: %v", err)
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case raw := <-unauthRespCh:
		var env e2eRPCEnvelope
		if err := jsonv2.Unmarshal(raw, &env); err != nil {
			t.Fatalf("unmarshal unauth barrier response: %v (%s)", err, string(raw))
		}
		if env.Error == nil || env.Error.Code != 1 || env.Error.Message != "Unauthorized" {
			t.Fatalf("unauth WS barrier response = %+v, want Unauthorized", env.Error)
		}
	case <-timer.C:
		t.Fatal("timed out waiting for unauth WS barrier response")
	}

	var leaked []e2eWSNotification
	for {
		select {
		case n := <-unauthNotifCh:
			leaked = append(leaked, n)
		default:
			if len(leaked) > 0 {
				t.Fatalf("unauthenticated WebSocket leaked %d push notification(s): %+v", len(leaked), leaked)
			}
			return
		}
	}
}

func verifyE2EWebUIAndCapabilities(t *testing.T, client *http.Client, addr, aria2Secret string) {
	t.Helper()
	resp, err := client.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Kakera") {
		t.Fatalf("GET / WebUI = %d %q", resp.StatusCode, string(body))
	}

	ver := mustCallE2ERPC[struct {
		EnabledFeatures []string `json:"enabledFeatures"`
	}](t, client, addr, "aria2.getVersion", []any{"token:" + aria2Secret})
	if !slices.Contains(ver.EnabledFeatures, "BitTorrent") {
		t.Fatalf("getVersion enabledFeatures = %v, want BitTorrent", ver.EnabledFeatures)
	}

	notifs := mustCallE2ERPC[[]string](t, client, addr, "system.listNotifications", []any{})
	wantNotifs := []string{
		"aria2.onBtDownloadComplete",
		"aria2.onDownloadComplete",
		"aria2.onDownloadError",
		"aria2.onDownloadPause",
		"aria2.onDownloadStart",
		"aria2.onDownloadStop",
	}
	if !slices.Equal(notifs, wantNotifs) {
		t.Fatalf("system.listNotifications = %v, want %v", notifs, wantNotifs)
	}
}

func verifyE2EGetServers(t *testing.T, servers []map[string]any, wantURI string) {
	t.Helper()
	if len(servers) != 1 || servers[0]["index"] != "1" {
		t.Fatalf("aria2.getServers = %+v, want 1 file entry with index \"1\"", servers)
	}
	rawList, ok := servers[0]["servers"].([]any)
	if !ok || len(rawList) == 0 {
		t.Fatalf("aria2.getServers[0].servers missing: %+v", servers[0])
	}
	first, ok := rawList[0].(map[string]any)
	if !ok {
		t.Fatalf("aria2.getServers[0].servers[0] unexpected type: %T", rawList[0])
	}
	if first["uri"] != wantURI {
		t.Fatalf("getServers uri = %v, want %q", first["uri"], wantURI)
	}
	if _, ok := first["downloadSpeed"].(string); !ok {
		t.Fatalf("getServers downloadSpeed = %T (%v), want string", first["downloadSpeed"], first["downloadSpeed"])
	}
}

func readE2EWSFrames(ws *testWSConn, notifCh chan<- e2eWSNotification, respCh chan<- []byte) {
	for {
		raw, err := ws.ReadText(30 * time.Second)
		if err != nil {
			return
		}
		var frame struct {
			ID     jsontext.Value      `json:"id"`
			Method string              `json:"method"`
			Params []map[string]string `json:"params"`
		}
		if err := jsonv2.Unmarshal(raw, &frame); err != nil {
			continue
		}
		if len(frame.ID) > 0 && frame.Method == "" {
			if respCh != nil {
				respCh <- raw
			}
			continue
		}
		if frame.Method == "" {
			continue
		}
		var taskID string
		if len(frame.Params) > 0 {
			taskID = frame.Params[0]["gid"]
		}
		notifCh <- e2eWSNotification{
			Method: frame.Method,
			TaskID: taskID,
			HasID:  len(frame.ID) > 0,
		}
	}
}

func waitE2EWSNotification(t *testing.T, ch <-chan e2eWSNotification, wantMethod, wantTaskID string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case n := <-ch:
			if n.HasID {
				t.Errorf("JSON-RPC 2.0 notification %q unexpectedly carried an id field", n.Method)
			}
			if n.Method == wantMethod && n.TaskID == wantTaskID {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for WebSocket notification %s for task=%s", wantMethod, wantTaskID)
		}
	}
}

func TestE2E_V1_ImportSessionCLIAndServe(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		payloadSize  int64 = 1 * e2eMiB
		serverSecret       = "e2e-import-secret-606"
	)
	spec := newE2EFileSpec(606, payloadSize, `"e2e-import-v1"`, "")
	wantHash := spec.sha256Hex()

	var hdrMu sync.Mutex
	var gotImportHdr string
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/imported.bin":
			hdrMu.Lock()
			if v := r.Header.Get("X-Import-Key"); v != "" {
				gotImportHdr = v
			}
			hdrMu.Unlock()
			serveE2EFile(w, r, spec)
		case "/paused.bin", "/daemon-imported.bin":
			serveE2EFile(w, r, spec)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fileSrv.Close)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	sessionPath := filepath.Join(root, "aria2.session")

	sessionDoc := strings.Join([]string{
		fileSrv.URL + "/imported.bin",
		"  out=imported.bin",
		"  header=X-Import-Key: v1-session",
		"",
		fileSrv.URL + "/paused.bin",
		"  out=paused.bin",
		"  pause=true",
		"",
	}, "\n")
	if err := os.WriteFile(sessionPath, []byte(sessionDoc), 0o600); err != nil {
		t.Fatalf("write aria2.session: %v", err)
	}

	binPath, _ := e2eBinaryPath(t)

	dryOut, err := exec.Command(binPath, "import-session", "--dry-run", "--dir", dlDir, "--state-dir", stateDir, sessionPath).CombinedOutput()
	if err != nil {
		t.Fatalf("kakera import-session --dry-run failed: %v\n%s", err, string(dryOut))
	}
	if !strings.Contains(string(dryOut), "2 task(s) (1 queued, 1 paused)") {
		t.Fatalf("unexpected dry-run output: %s", string(dryOut))
	}
	if _, err := os.Stat(filepath.Join(stateDir, "kakera.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run unexpectedly created kakera.db: err=%v", err)
	}

	impOut, err := exec.Command(binPath, "import-session", "--dir", dlDir, "--state-dir", stateDir, sessionPath).CombinedOutput()
	if err != nil {
		t.Fatalf("kakera import-session failed: %v\n%s", err, string(impOut))
	}
	if !strings.Contains(string(impOut), "imported 2 task(s) (1 queued, 1 paused, 0 skipped duplicates)") {
		t.Fatalf("unexpected import output: %s", string(impOut))
	}

	daemon := startE2EDaemon(t, dlDir, stateDir, serverSecret)
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	waitE2EV1CompletedCount(t, client, daemon.addr, serverSecret, 1, 20*time.Second)

	gotHash, gotLen := sha256FileHex(t, filepath.Join(dlDir, "imported.bin"))
	if gotLen != payloadSize || gotHash != wantHash {
		t.Fatalf("imported.bin mismatch: len=%d sha256=%s", gotLen, gotHash)
	}
	hdrMu.Lock()
	hdrVal := gotImportHdr
	hdrMu.Unlock()
	if hdrVal != "v1-session" {
		t.Fatalf("X-Import-Key header = %q, want v1-session", hdrVal)
	}

	st, pausedBody := doV1HTTP(t, client, http.MethodGet, "http://"+daemon.addr+"/kakera/api/v1/tasks?state=paused", serverSecret, "")
	if st != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks?state=paused = %d %s", st, pausedBody)
	}
	var pausedList api.TaskListResponse
	if err := jsonv2.Unmarshal([]byte(pausedBody), &pausedList); err != nil {
		t.Fatalf("unmarshal paused tasks: %v (%s)", err, pausedBody)
	}
	if len(pausedList.Items) != 1 || pausedList.Items[0].State != "paused" {
		t.Fatalf("paused tasks = %+v, want 1 paused task", pausedList.Items)
	}

	verifyE2EImportSessionDaemonMode(t, binPath, client, daemon.addr, serverSecret, fileSrv.URL, root, dlDir, payloadSize, wantHash)

	daemon.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "import-session daemon stderr", daemon.Stderr(), serverSecret)
}

func waitE2EV1CompletedCount(t *testing.T, client *http.Client, addr, token string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, body := doV1HTTP(t, client, http.MethodGet, "http://"+addr+"/kakera/api/v1/tasks?state=completed", token, "")
		if st != http.StatusOK {
			t.Fatalf("GET /kakera/api/v1/tasks?state=completed = %d %s", st, body)
		}
		var list api.TaskListResponse
		if err := jsonv2.Unmarshal([]byte(body), &list); err != nil {
			t.Fatalf("unmarshal completed tasks: %v (%s)", err, body)
		}
		if len(list.Items) >= want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d completed task(s)", want)
}

func verifyE2EImportSessionDaemonMode(
	t *testing.T,
	binPath string,
	client *http.Client,
	addr, token, srvURL, root, dlDir string,
	wantSize int64,
	wantHash string,
) {
	t.Helper()
	daemonSessionPath := filepath.Join(root, "daemon.session")
	daemonSessionDoc := strings.Join([]string{
		srvURL + "/paused.bin",
		"  out=paused.bin",
		"  pause=true",
		"",
		srvURL + "/daemon-imported.bin",
		"  out=daemon-imported.bin",
		"",
	}, "\n")
	if err := os.WriteFile(daemonSessionPath, []byte(daemonSessionDoc), 0o600); err != nil {
		t.Fatalf("write daemon.session: %v", err)
	}
	out, err := exec.Command(
		binPath, "import-session",
		"--api-url", "http://"+addr,
		"--token", token,
		daemonSessionPath,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("kakera import-session --api-url failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "imported 1 task(s) (1 queued, 0 paused, 1 skipped duplicates)") {
		t.Fatalf("unexpected daemon import-session output: %s", string(out))
	}
	waitE2EV1CompletedCount(t, client, addr, token, 2, 20*time.Second)
	gotHash, gotLen := sha256FileHex(t, filepath.Join(dlDir, "daemon-imported.bin"))
	if gotLen != wantSize || gotHash != wantHash {
		t.Fatalf("daemon-imported.bin mismatch: len=%d sha256=%s", gotLen, gotHash)
	}
}
