//go:build e2e

package main

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"go.uber.org/goleak"
)

const e2eCompatMinimalTorrent = "d4:infod6:lengthi4e4:name10:compat.txt12:piece lengthi16384e6:pieces20:01234567890123456789ee"

func startE2ECompatDaemon(t *testing.T, dlDir, stateDir string, extraEnv []string, extraArgs ...string) *e2eDaemon {
	t.Helper()
	binPath, _ := e2eBinaryPath(t)
	args := []string{
		"serve",
		"--dir", dlDir,
		"--state-dir", stateDir,
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
		"--log-format", "json",
	}
	args = append(args, extraArgs...)

	cmd := exec.Command(binPath, args...)
	cmd.Env = buildCLI23E2EEnv(false, extraEnv...)
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	cmd.Stdout = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("start kakera binary: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("NewNursery: %v", err)
	}
	d := &e2eDaemon{cmd: cmd, nursery: nursery, waitCh: make(chan error, 1)}
	readyCh := make(chan string, 1)
	if err := nursery.Go(func(context.Context) error {
		d.scanStderr(stderrPipe, readyCh)
		return nil
	}); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = nursery.Close()
		t.Fatalf("launch stderr reader: %v", err)
	}
	if err := nursery.Go(func(context.Context) error {
		d.waitCh <- cmd.Wait()
		return nil
	}); err != nil {
		_ = cmd.Process.Kill()
		_ = nursery.Close()
		t.Fatalf("launch process waiter: %v", err)
	}

	select {
	case addr := <-readyCh:
		d.addr = addr
	case waitErr := <-d.waitCh:
		_ = nursery.Close()
		t.Fatalf("kakera exited before listening (err=%v)\nstderr:\n%s", waitErr, d.Stderr())
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-d.waitCh
		_ = nursery.Close()
		t.Fatalf("timed out waiting for kakera listening log\nstderr:\n%s", d.Stderr())
	}
	waitHealthzOK(t, d.addr)
	t.Cleanup(d.Cleanup)
	return d
}

func patchV2ConfigE2E(t *testing.T, client *http.Client, baseURL, token string, patch map[string]any) {
	t.Helper()
	payload, err := jsonv2.Marshal(map[string]any{"patch": patch})
	if err != nil {
		t.Fatalf("marshal config patch: %v", err)
	}
	st, body := doV2HTTP(t, client, http.MethodPatch, baseURL+"/api/v2/config", token, string(payload))
	if st != http.StatusOK {
		t.Fatalf("PATCH /api/v2/config = %d %s, want 200", st, body)
	}
}

func qbMultipartAddPaused(t *testing.T, client *http.Client, qbBase, sidValue string, torrentBytes []byte) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("torrents", "compat.torrent")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(torrentBytes); err != nil {
		t.Fatalf("write torrent part: %v", err)
	}
	if err := mw.WriteField("paused", "true"); err != nil {
		t.Fatalf("WriteField(paused): %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart writer: %v", err)
	}
	st, _, respBody := doEntryHTTP(t, client, http.MethodPost, qbBase+"/api/v2/torrents/add", map[string]string{
		"Content-Type": mw.FormDataContentType(),
		"Cookie":       "SID=" + sidValue,
	}, body.String())
	if st != http.StatusOK || strings.TrimSpace(respBody) != "Ok." {
		t.Fatalf("POST %s/api/v2/torrents/add = (%d, %q), want (200, Ok.)", qbBase, st, respBody)
	}
}

func readSQLiteRuntimeConfig(t *testing.T, stateDir string) map[string]string {
	t.Helper()
	sfs := osfs.NewScopedFS()
	sd, err := osfs.ResolveLocalDir(stateDir)
	if err != nil {
		t.Fatalf("ResolveLocalDir(%s): %v", stateDir, err)
	}
	dbDest, err := pathalg.ParseLocalRootedDestFor(config.DefaultDBName, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	st, err := sqlite.Open(context.Background(), sqlite.Config{FS: sfs, Dir: sd, DBName: dbDest})
	if err != nil {
		t.Fatalf("sqlite.Open(%s): %v", stateDir, err)
	}
	defer func() { _ = st.Close() }()
	entries, err := st.GetRuntimeConfig(context.Background())
	if err != nil {
		t.Fatalf("GetRuntimeConfig: %v", err)
	}
	return entries
}

func assertNoSecretLeak(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Errorf("%s leaked secret %q", label, s)
		}
	}
}

func TestProcessE2E_Compat_DefaultHotReloadPrefixAuthAndTaskRoundtrip(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		rpcSec1 = "e2e-compat-rpc-sec-1"
		rpcSec2 = "e2e-compat-rpc-sec-2"
		qbPass  = "e2e-qb-pass-99"
		trPass  = "e2e-tr-pass-88"
	)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	cfgPath := filepath.Join(root, "kakera.yaml")
	yamlBody := "server:\n  rpc_secret: " + rpcSec1 + "\napi:\n  enabled: true\nwebui:\n  enabled: false\n" +
		"bt:\n  enabled: true\n  listen_port: 0\n  enable_dht: false\n  enable_lpd: false\n  enable_port_forwarding: false\n  enable_pex: false\n"
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	daemon := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", cfgPath)
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	base := "http://" + daemon.addr

	assertE2ECompatDefaultDisabled(t, client, base, rpcSec1)
	qbSID, trSID := assertE2ECompatHotEnableAndFallback(t, client, base, rpcSec1)
	assertE2ECompatPrefixHotSwitch(t, client, base, rpcSec1, qbSID, trSID)
	qbSIDAfterSecRotate := assertE2ECompatPasswordAndSecretRotation(t, client, base, rpcSec1, rpcSec2, qbPass, trPass, qbSID, trSID)
	assertE2ECompatTaskRoundtripAndHTTPIsolation(t, client, base, rpcSec2, qbSIDAfterSecRotate)

	daemon.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "daemon stderr", daemon.Stderr(), rpcSec1, rpcSec2, qbPass, trPass)
}

func assertE2ECompatDefaultDisabled(t *testing.T, client *http.Client, base, token string) {
	t.Helper()
	st, hdr, body := doEntryHTTP(t, client, http.MethodGet, base+"/api/v2/torrents/info", map[string]string{
		"Authorization": "Bearer " + token,
	}, "")
	if st != http.StatusNotFound || !strings.Contains(hdr.Get("Content-Type"), "application/json") {
		t.Fatalf("default GET /api/v2/torrents/info = (%d, ct=%q, body=%q), want native API 404 JSON", st, hdr.Get("Content-Type"), body)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodPost, base+"/transmission/rpc", nil, `{"method":"session-get"}`); st != http.StatusNotFound {
		t.Fatalf("default POST /transmission/rpc = %d, want 404", st)
	}
}

func assertE2ECompatHotEnableAndFallback(t *testing.T, client *http.Client, base, rpcSec string) (*http.Cookie, string) {
	t.Helper()
	patchV2ConfigE2E(t, client, base, rpcSec, map[string]any{
		"compat.qbittorrent.enabled":  true,
		"compat.transmission.enabled": true,
	})

	st, qbSID, body := qbLogin(t, client, base, "admin", rpcSec)
	if st != http.StatusOK || qbSID == nil || body != "Ok." || qbSID.Path != "/" {
		t.Fatalf("qB fallback login = (%d, %+v, %q), want (200, Path=/, Ok.)", st, qbSID, body)
	}
	qbCookie := map[string]string{"Cookie": "SID=" + qbSID.Value}
	if st, _, ver := doEntryHTTP(t, client, http.MethodGet, base+"/api/v2/app/webapiVersion", qbCookie, ""); st != http.StatusOK || strings.TrimSpace(ver) != "2.9.3" {
		t.Fatalf("GET /api/v2/app/webapiVersion = (%d, %q), want (200, 2.9.3)", st, ver)
	}
	if st, _, listBody := doEntryHTTP(t, client, http.MethodGet, base+"/api/v2/torrents/info", qbCookie, ""); st != http.StatusOK || strings.TrimSpace(listBody) != "[]" {
		t.Fatalf("GET /api/v2/torrents/info = (%d, %q), want (200, [])", st, listBody)
	}

	trURL := base + "/transmission/rpc"
	if st, _, _ := trHandshakeAndCall(t, client, trURL, "", "", "", "session-get", nil); st != http.StatusUnauthorized {
		t.Fatalf("unauth TR /transmission/rpc = %d, want 401", st)
	}
	st, trSID, _ := trHandshakeAndCall(t, client, trURL, "admin", rpcSec, "", "session-get", nil)
	if st != http.StatusConflict || len(trSID) != 48 {
		t.Fatalf("TR CSRF handshake = (%d, len=%d), want (409, 48)", st, len(trSID))
	}
	st, _, resp := trHandshakeAndCall(t, client, trURL, "admin", rpcSec, trSID, "session-get", nil)
	if st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("TR session-get = (%d, %v), want 200 success", st, resp)
	}
	args, _ := resp["arguments"].(map[string]any)
	if args["rpc-version"] != float64(transmission.RPCVersion) {
		t.Fatalf("TR rpc-version = %v, want %d", args["rpc-version"], transmission.RPCVersion)
	}
	return qbSID, trSID
}

func assertE2ECompatPrefixHotSwitch(t *testing.T, client *http.Client, base, rpcSec string, qbSID *http.Cookie, trSID string) {
	t.Helper()
	patchV2ConfigE2E(t, client, base, rpcSec, map[string]any{
		"compat.qbittorrent.path_prefix":  "/qb",
		"compat.transmission.path_prefix": "/tr",
	})

	if st, _ := doV2HTTP(t, client, http.MethodGet, base+"/api/v2/app/version", rpcSec, ""); st != http.StatusNotFound {
		t.Fatalf("old /api/v2/app/version after prefix switch = %d, want 404", st)
	}
	if st, _, _ := trHandshakeAndCall(t, client, base+"/transmission/rpc", "admin", rpcSec, trSID, "session-get", nil); st != http.StatusNotFound {
		t.Fatalf("old /transmission/rpc after prefix switch = %d, want 404", st)
	}
	if st, _, ver := doEntryHTTP(t, client, http.MethodGet, base+"/qb/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbSID.Value}, ""); st != http.StatusOK || strings.TrimSpace(ver) == "" {
		t.Fatalf("new /qb/api/v2/app/version = (%d, %q), want 200", st, ver)
	}
	if st, _, resp := trHandshakeAndCall(t, client, base+"/tr/transmission/rpc", "admin", rpcSec, trSID, "session-get", nil); st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("new /tr/transmission/rpc session-get = (%d, %v), want 200 success", st, resp)
	}
	if st, body := doV2HTTP(t, client, http.MethodGet, base+"/api/v2/health", "", ""); st != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Fatalf("GET /api/v2/health = (%d, %q), want 200 ok", st, body)
	}
}

func assertE2ECompatPasswordAndSecretRotation(
	t *testing.T, client *http.Client, base, rpcSec1, rpcSec2, qbPass, trPass string, prevQBSID *http.Cookie, prevTRSID string,
) *http.Cookie {
	t.Helper()
	patchV2ConfigE2E(t, client, base, rpcSec1, map[string]any{
		"compat.qbittorrent.password":  qbPass,
		"compat.transmission.password": trPass,
	})

	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/qb/api/v2/app/version", map[string]string{"Cookie": "SID=" + prevQBSID.Value}, ""); st != http.StatusForbidden {
		t.Fatalf("prior qB SID after dedicated password = %d, want 403", st)
	}
	if st, sid, body := qbLogin(t, client, base+"/qb", "admin", rpcSec1); st != http.StatusOK || sid != nil || body != "Fails." {
		t.Fatalf("qB login with old rpc_secret after dedicated password = (%d, %v, %q), want (200, nil, Fails.)", st, sid, body)
	}
	st, qbNewSID, body := qbLogin(t, client, base+"/qb", "admin", qbPass)
	if st != http.StatusOK || qbNewSID == nil || body != "Ok." || qbNewSID.Path != "/qb/" {
		t.Fatalf("qB login with dedicated password = (%d, %+v, %q), want (200, Path=/qb/, Ok.)", st, qbNewSID, body)
	}
	if st, _, _ := trHandshakeAndCall(t, client, base+"/tr/transmission/rpc", "admin", rpcSec1, prevTRSID, "session-get", nil); st != http.StatusUnauthorized {
		t.Fatalf("TR with old rpc_secret after dedicated password = %d, want 401", st)
	}
	st, trNewSID, _ := trHandshakeAndCall(t, client, base+"/tr/transmission/rpc", "admin", trPass, prevTRSID, "session-get", nil)
	if st != http.StatusConflict || len(trNewSID) != 48 || trNewSID == prevTRSID {
		t.Fatalf("TR stale session after password rotation = (%d, %q vs %q), want 409 rotated", st, trNewSID, prevTRSID)
	}

	assertConfigPasswordsRedacted(t, client, base, rpcSec1, qbPass, trPass)

	// Clear dedicated passwords -> revert to server.rpc_secret fallback, then rotate server.rpc_secret.
	patchV2ConfigE2E(t, client, base, rpcSec1, map[string]any{
		"compat.qbittorrent.password":  "",
		"compat.transmission.password": "",
	})
	st, qbFallbackSID, body := qbLogin(t, client, base+"/qb", "admin", rpcSec1)
	if st != http.StatusOK || qbFallbackSID == nil || body != "Ok." {
		t.Fatalf("qB login after clearing password = (%d, %v, %q)", st, qbFallbackSID, body)
	}
	patchV2ConfigE2E(t, client, base, rpcSec1, map[string]any{"server.rpc_secret": rpcSec2})
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/qb/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbFallbackSID.Value}, ""); st != http.StatusForbidden {
		t.Fatalf("prior qB SID after rpc_secret rotation = %d, want 403", st)
	}
	st, qbRotatedSID, body := qbLogin(t, client, base+"/qb", "admin", rpcSec2)
	if st != http.StatusOK || qbRotatedSID == nil || body != "Ok." {
		t.Fatalf("qB login with rotated rpc_secret = (%d, %v, %q)", st, qbRotatedSID, body)
	}
	return qbRotatedSID
}

func assertConfigPasswordsRedacted(t *testing.T, client *http.Client, base, token, qbPass, trPass string) {
	t.Helper()
	st, cfgBody := doV2HTTP(t, client, http.MethodGet, base+"/api/v2/config", token, "")
	if st != http.StatusOK {
		t.Fatalf("GET /api/v2/config = %d %s, want 200", st, cfgBody)
	}
	assertNoSecretLeak(t, "GET /api/v2/config", cfgBody, qbPass, trPass)
	var snap struct {
		Config map[string]any `json:"config"`
	}
	if err := jsonv2.Unmarshal([]byte(cfgBody), &snap); err != nil {
		t.Fatalf("unmarshal /api/v2/config: %v", err)
	}
	compatSec, _ := snap.Config["compat"].(map[string]any)
	qbSec, _ := compatSec["qbittorrent"].(map[string]any)
	trSec, _ := compatSec["transmission"].(map[string]any)
	if qbSec["password"] != redact.Placeholder || trSec["password"] != redact.Placeholder {
		t.Fatalf("compat passwords in /api/v2/config = (qb=%v, tr=%v), want %q", qbSec["password"], trSec["password"], redact.Placeholder)
	}
}

func assertE2ECompatTaskRoundtripAndHTTPIsolation(
	t *testing.T, client *http.Client, base, rpcSec string, qbSID *http.Cookie,
) {
	t.Helper()
	meta, err := task.ParseTorrentMeta([]byte(e2eCompatMinimalTorrent))
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	wantHash := strings.ToLower(meta.InfoHash.String())

	qbMultipartAddPaused(t, client, base+"/qb", qbSID.Value, []byte(e2eCompatMinimalTorrent))

	// Add a paused non-BT HTTP task via native API v2; it must stay strictly invisible in both compat adapters.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hidden-http-payload")
	}))
	defer httpSrv.Close()
	st, addHTTPBody := doV2HTTP(t, client, http.MethodPost, base+"/api/v2/tasks", rpcSec, `{"uris":["`+httpSrv.URL+`/hidden.bin"],"paused":true}`)
	if st != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks (paused HTTP) = %d %s, want 201", st, addHTTPBody)
	}
	var httpTask api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(addHTTPBody), &httpTask); err != nil || httpTask.GID == "" {
		t.Fatalf("unmarshal HTTP task DTO: err=%v body=%s", err, addHTTPBody)
	}

	assertQBVisibleHashes(t, client, base+"/qb", qbSID.Value, []string{wantHash})

	trURL := base + "/tr/transmission/rpc"
	st, trSID, _ := trHandshakeAndCall(t, client, trURL, "admin", rpcSec, "", "torrent-get", map[string]any{"fields": []string{"id", "hashString", "name"}})
	if st != http.StatusConflict || len(trSID) != 48 {
		t.Fatalf("TR handshake for torrent-get = (%d, len=%d)", st, len(trSID))
	}
	assertTRVisibleHashes(t, client, trURL, "admin", rpcSec, trSID, []string{wantHash})

	// Delete BT task via qBittorrent /api/v2/torrents/delete and verify disappearance in both adapters.
	st, _, delBody := doEntryHTTP(t, client, http.MethodPost, base+"/qb/api/v2/torrents/delete", map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Cookie":       "SID=" + qbSID.Value,
	}, "hashes="+wantHash+"&deleteFiles=true")
	if st != http.StatusOK {
		t.Fatalf("POST /qb/api/v2/torrents/delete = (%d, %q), want 200", st, delBody)
	}
	assertQBVisibleHashes(t, client, base+"/qb", qbSID.Value, nil)
	assertTRVisibleHashes(t, client, trURL, "admin", rpcSec, trSID, nil)

	// Confirm the native HTTP task is still intact in native API.
	if st, _ := doV2HTTP(t, client, http.MethodGet, base+"/api/v2/tasks/"+httpTask.GID, rpcSec, ""); st != http.StatusOK {
		t.Fatalf("native HTTP task %s missing after qB delete: status=%d", httpTask.GID, st)
	}
}

func assertQBVisibleHashes(t *testing.T, client *http.Client, qbBase, sidValue string, wantHashes []string) {
	t.Helper()
	st, _, body := doEntryHTTP(t, client, http.MethodGet, qbBase+"/api/v2/torrents/info", map[string]string{"Cookie": "SID=" + sidValue}, "")
	if st != http.StatusOK {
		t.Fatalf("GET %s/api/v2/torrents/info = %d %s", qbBase, st, body)
	}
	var items []struct {
		Hash string `json:"hash"`
	}
	if err := jsonv2.Unmarshal([]byte(body), &items); err != nil {
		t.Fatalf("unmarshal qB torrents/info: %v (%s)", err, body)
	}
	got := make([]string, 0, len(items))
	for _, it := range items {
		got = append(got, strings.ToLower(it.Hash))
	}
	if !slices.Equal(got, wantHashes) {
		t.Fatalf("qB visible hashes = %v, want %v", got, wantHashes)
	}
}

func assertTRVisibleHashes(t *testing.T, client *http.Client, trURL, user, pass, trSID string, wantHashes []string) {
	t.Helper()
	st, _, resp := trHandshakeAndCall(t, client, trURL, user, pass, trSID, "torrent-get", map[string]any{
		"fields": []string{"id", "hashString", "name"},
	})
	if st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("TR torrent-get = (%d, %v)", st, resp)
	}
	args, _ := resp["arguments"].(map[string]any)
	rawList, _ := args["torrents"].([]any)
	got := make([]string, 0, len(rawList))
	for _, item := range rawList {
		m, _ := item.(map[string]any)
		if h, ok := m["hashString"].(string); ok {
			got = append(got, strings.ToLower(h))
		}
	}
	if !slices.Equal(got, wantHashes) {
		t.Fatalf("TR visible hashes = %v, want %v", got, wantHashes)
	}
}

func TestProcessE2E_Compat_Tier1PersistenceYAMLAndEnvRestart(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		rpcSec   = "e2e-persist-rpc-sec-1"
		rtQBPass = "e2e-runtime-qb-pw"
		rtTRPass = "e2e-runtime-tr-pw"
		yamlQBPw = "e2e-yaml-qb-pw"
		envTRPw  = "e2e-env-tr-pw"
	)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	baseYAMLPath := filepath.Join(root, "base.yaml")
	baseYAML := "server:\n  rpc_secret: " + rpcSec + "\napi:\n  enabled: true\nwebui:\n  enabled: false\nbt:\n  enabled: false\n"
	if err := os.WriteFile(baseYAMLPath, []byte(baseYAML), 0o600); err != nil {
		t.Fatalf("write base yaml: %v", err)
	}

	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	// Phase 1: PATCH compat.* (Tier 1 Ops) live -> takes effect immediately, stays out of db_overrides & SQLite.
	d1 := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", baseYAMLPath)
	base1 := "http://" + d1.addr
	patchV2ConfigE2E(t, client, base1, rpcSec, map[string]any{
		"compat.qbittorrent.enabled":      true,
		"compat.qbittorrent.path_prefix":  "/rtqb",
		"compat.qbittorrent.username":     "rtqb",
		"compat.qbittorrent.password":     rtQBPass,
		"compat.transmission.enabled":     true,
		"compat.transmission.path_prefix": "/rttr",
		"compat.transmission.username":    "rttr",
		"compat.transmission.password":    rtTRPass,
	})
	assertTier1CompatRuntimeOverridesOnly(t, client, base1, rpcSec)
	if st, sid, body := qbLogin(t, client, base1+"/rtqb", "rtqb", rtQBPass); st != http.StatusOK || sid == nil || body != "Ok." {
		t.Fatalf("runtime patched qB login = (%d, %v, %q)", st, sid, body)
	}
	d1.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "d1 stderr", d1.Stderr(), rpcSec, rtQBPass, rtTRPass)
	assertSQLiteHasNoCompatKeysOrSecrets(t, stateDir, rtQBPass, rtTRPass)

	// Phase 2: Restart with same base YAML -> Tier 1 runtime overrides did NOT persist across restart.
	d2 := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", baseYAMLPath)
	base2 := "http://" + d2.addr
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base2+"/rtqb/api/v2/app/version", nil, ""); st != http.StatusNotFound {
		t.Fatalf("after restart /rtqb/api/v2/app/version = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodPost, base2+"/rttr/transmission/rpc", nil, `{}`); st != http.StatusNotFound {
		t.Fatalf("after restart /rttr/transmission/rpc = %d, want 404", st)
	}
	assertE2ECompatDefaultDisabled(t, client, base2, rpcSec)
	d2.StopGracefully(t, 10*time.Second)

	// Phase 3: YAML + KAKERA_COMPAT_* env persist cleanly across restarts without storing secrets in SQLite.
	persistYAMLPath := filepath.Join(root, "persist.yaml")
	persistYAML := baseYAML + "compat:\n  qbittorrent:\n    enabled: true\n    path_prefix: /yamlqb\n    username: yamlqb\n    password: " + yamlQBPw + "\n"
	if err := os.WriteFile(persistYAMLPath, []byte(persistYAML), 0o600); err != nil {
		t.Fatalf("write persist yaml: %v", err)
	}
	compatEnv := []string{
		config.EnvCompatTransmissionEnabled + "=true",
		config.EnvCompatTransmissionPathPrefix + "=/envtr",
		config.EnvCompatTransmissionUsername + "=envtr",
		config.EnvCompatTransmissionPassword + "=" + envTRPw,
	}
	for round := range 2 {
		d := startE2ECompatDaemon(t, dlDir, stateDir, compatEnv, "--config", persistYAMLPath)
		base := "http://" + d.addr
		st, sid, body := qbLogin(t, client, base+"/yamlqb", "yamlqb", yamlQBPw)
		if st != http.StatusOK || sid == nil || body != "Ok." || sid.Path != "/yamlqb/" {
			t.Fatalf("round %d YAML qB login = (%d, %+v, %q)", round, st, sid, body)
		}
		st, trSID, _ := trHandshakeAndCall(t, client, base+"/envtr/transmission/rpc", "envtr", envTRPw, "", "session-get", nil)
		if st != http.StatusConflict || len(trSID) != 48 {
			t.Fatalf("round %d env TR handshake = (%d, len=%d)", round, st, len(trSID))
		}
		if st, _, resp := trHandshakeAndCall(t, client, base+"/envtr/transmission/rpc", "envtr", envTRPw, trSID, "session-get", nil); st != http.StatusOK || resp["result"] != "success" {
			t.Fatalf("round %d env TR session-get = (%d, %v)", round, st, resp)
		}
		d.StopGracefully(t, 10*time.Second)
		assertNoSecretLeak(t, "persist daemon stderr", d.Stderr(), rpcSec, yamlQBPw, envTRPw)
	}
	assertSQLiteHasNoCompatKeysOrSecrets(t, stateDir, rtQBPass, rtTRPass, yamlQBPw, envTRPw)
}

func assertTier1CompatRuntimeOverridesOnly(t *testing.T, client *http.Client, base, token string) {
	t.Helper()
	st, body := doV2HTTP(t, client, http.MethodGet, base+"/api/v2/config", token, "")
	if st != http.StatusOK {
		t.Fatalf("GET /api/v2/config = %d %s", st, body)
	}
	var snap struct {
		DBOverrides      []string `json:"db_overrides"`
		RuntimeOverrides []string `json:"runtime_overrides"`
	}
	if err := jsonv2.Unmarshal([]byte(body), &snap); err != nil {
		t.Fatalf("unmarshal config snapshot: %v", err)
	}
	for _, k := range snap.DBOverrides {
		if strings.HasPrefix(k, "compat.") {
			t.Errorf("compat key %q unexpectedly appeared in db_overrides: %v", k, snap.DBOverrides)
		}
	}
	for _, want := range []string{"compat.qbittorrent.enabled", "compat.qbittorrent.path_prefix", "compat.transmission.enabled", "compat.transmission.path_prefix"} {
		if !slices.Contains(snap.RuntimeOverrides, want) {
			t.Errorf("expected %q in runtime_overrides, got %v", want, snap.RuntimeOverrides)
		}
	}
}

func assertSQLiteHasNoCompatKeysOrSecrets(t *testing.T, stateDir string, secrets ...string) {
	t.Helper()
	entries := readSQLiteRuntimeConfig(t, stateDir)
	for k, v := range entries {
		if strings.HasPrefix(k, "compat.") {
			t.Errorf("SQLite runtime_config unexpectedly persisted compat key %q", k)
		}
		assertNoSecretLeak(t, "SQLite runtime_config["+k+"]", v, secrets...)
	}
}
