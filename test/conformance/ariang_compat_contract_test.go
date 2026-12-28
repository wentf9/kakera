package conformance

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/webui"
	"github.com/wentf9/kakera/internal/routeprefix"
	"go.uber.org/goleak"
)

type ariaNgAssetManifest struct {
	Name               string `json:"name"`
	Repository         string `json:"repository"`
	License            string `json:"license"`
	Version            string `json:"version"`
	Commit             string `json:"commit"`
	ReleaseURL         string `json:"releaseUrl"`
	Archive            string `json:"archive"`
	ArchiveSizeBytes   int64  `json:"archiveSizeBytes"`
	ArchiveSha256      string `json:"archiveSha256"`
	IndexHTMLFile      string `json:"indexHtmlFile"`
	IndexHTMLSizeBytes int64  `json:"indexHtmlSizeBytes"`
	IndexHTMLSha256    string `json:"indexHtmlSha256"`
}

type ariaNgTaskStatusWire struct {
	Status    string             `json:"status"`
	ErrorCode string             `json:"errorCode"`
	Files     []aria2rpc.FileDTO `json:"files"`
}

func ariaNgBasicTaskKeys() []string {
	return []string{
		"gid",
		"totalLength",
		"completedLength",
		"uploadSpeed",
		"downloadSpeed",
		"connections",
		"numSeeders",
		"seeder",
		"status",
		"errorCode",
		"verifiedLength",
		"verifyIntegrityPending",
	}
}

func ariaNgFullTaskKeys() []string {
	return append(ariaNgBasicTaskKeys(), "files", "bittorrent", "infoHash")
}

func loadAriaNgManifest(t *testing.T) (ariaNgAssetManifest, string) {
	t.Helper()
	dir := filepath.Join("testdata", "ariang")
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("read testdata/ariang/manifest.json: %v", err)
	}
	var m ariaNgAssetManifest
	if err := jsonv2.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.Version != "1.3.15" || m.Commit != "56d44dc9e822a6f59aae13a542a0cab6cf292d30" {
		t.Fatalf("unexpected AriaNg manifest pin: version=%q commit=%q", m.Version, m.Commit)
	}
	return m, dir
}

func extractAriaNgAllInOne(t *testing.T, destDir string) (ariaNgAssetManifest, []byte) {
	t.Helper()
	manifest, srcDir := loadAriaNgManifest(t)
	zipPath := filepath.Join(srcDir, manifest.Archive)
	zipBytes, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatalf("read vendored AriaNg archive %s: %v", zipPath, err)
	}
	if int64(len(zipBytes)) != manifest.ArchiveSizeBytes {
		t.Fatalf("archive size = %d, want %d", len(zipBytes), manifest.ArchiveSizeBytes)
	}
	if got := sha256Hex(zipBytes); got != manifest.ArchiveSha256 {
		t.Fatalf("archive SHA-256 = %s, want %s", got, manifest.ArchiveSha256)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open AriaNg zip: %v", err)
	}
	var indexBytes []byte
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.Contains(f.Name, "..") || strings.ContainsAny(f.Name, `/\`) {
			continue
		}
		data := readZipEntryBytes(t, f)
		outPath := filepath.Join(destDir, f.Name)
		if err := os.WriteFile(outPath, data, 0o600); err != nil {
			t.Fatalf("write extracted %s: %v", outPath, err)
		}
		if f.Name == manifest.IndexHTMLFile {
			indexBytes = data
		}
	}
	if len(indexBytes) == 0 {
		t.Fatalf("AriaNg zip did not contain %q", manifest.IndexHTMLFile)
	}
	if int64(len(indexBytes)) != manifest.IndexHTMLSizeBytes {
		t.Fatalf("index.html size = %d, want %d", len(indexBytes), manifest.IndexHTMLSizeBytes)
	}
	if got := sha256Hex(indexBytes); got != manifest.IndexHTMLSha256 {
		t.Fatalf("index.html SHA-256 = %s, want %s", got, manifest.IndexHTMLSha256)
	}
	return manifest, indexBytes
}

func readZipEntryBytes(t *testing.T, f *zip.File) []byte {
	t.Helper()
	rc, err := f.Open()
	if err != nil {
		t.Fatalf("open zip entry %s: %v", f.Name, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read zip entry %s: %v", f.Name, err)
	}
	return data
}

func newCustomAria2HTTPServer(
	t *testing.T,
	env *conformanceEnv,
	rpcSecret string,
	corsOrigin string,
	webUI http.Handler,
) (*httpserver.Server, *httptest.Server, func()) {
	t.Helper()
	var sec secret.Box
	if rpcSecret != "" {
		sec = secret.New(rpcSecret)
	}
	rpcHandler, err := aria2rpc.NewHandler(aria2rpc.Config{
		Engine:          env.eng,
		GlobalConfig:    env.cfgBridge,
		Credentials:     compat.Credentials{Password: sec},
		CORSAllowOrigin: corsOrigin,
		BuildVersion:    testBuildVersion,
		Logger:          slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("aria2rpc.NewHandler(custom): %v", err)
	}
	gwSrv, err := httpserver.NewServer(httpserver.Config{
		CORSAllowOrigin: corsOrigin,
		WebUI:           webUI,
		Logger:          slog.New(slog.DiscardHandler),
		CompatMounts: []httpserver.CompatMount{{
			Name:           "aria2",
			Prefix:         aria2rpc.DefaultPathPrefix,
			IntrinsicRoute: routeprefix.Aria2IntrinsicRoute,
			Handler:        rpcHandler,
		}},
	})
	if err != nil {
		_ = rpcHandler.Shutdown(context.Background())
		t.Fatalf("httpserver.NewServer(custom): %v", err)
	}
	ts := httptest.NewServer(gwSrv.Handler())
	closed := false
	cleanup := func() {
		if closed {
			return
		}
		closed = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = rpcHandler.Shutdown(ctx)
		_ = gwSrv.Shutdown(ctx)
		ts.Close()
	}
	t.Cleanup(cleanup)
	return gwSrv, ts, cleanup
}

func postExpectHTTP400RPCError(t *testing.T, env *conformanceEnv, body string) rpcEnvelope {
	t.Helper()
	code, hdr, raw := env.postRaw(body)
	if code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 Bad Request for single JSON-RPC error, got %d; body=%s", code, string(raw))
	}
	if ct := hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("expected application/json Content-Type on HTTP 400 error, got %q", ct)
	}
	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal HTTP 400 JSON-RPC error: %v (body=%s)", err, string(raw))
	}
	if resp.JSONRPC != "2.0" || resp.Error == nil {
		t.Fatalf("expected valid JSON-RPC 2.0 error envelope, got %+v (body=%s)", resp, string(raw))
	}
	return resp
}

func callAriaNgRPCExpect400(t *testing.T, env *conformanceEnv, id, method string, params ...any) rpcErrObj {
	t.Helper()
	allParams := make([]any, 0, len(params)+1)
	if env.secret != "" && strings.HasPrefix(method, "aria2.") {
		allParams = append(allParams, env.tokenParam())
	}
	allParams = append(allParams, params...)
	rawReq, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  allParams,
	})
	if err != nil {
		t.Fatalf("marshal error request %s: %v", method, err)
	}
	resp := postExpectHTTP400RPCError(t, env, string(rawReq))
	return *resp.Error
}

func callAriaNgMulticall(t *testing.T, env *conformanceEnv, id string, calls []map[string]any) []jsontext.Value {
	t.Helper()
	code, _, raw := env.postJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "system.multicall",
		"params":  [][]map[string]any{calls},
	})
	if code != http.StatusOK {
		t.Fatalf("system.multicall(%s) HTTP %d, want 200: %s", id, code, string(raw))
	}
	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error != nil {
		t.Fatalf("system.multicall(%s) envelope err=%v rpcErr=%+v raw=%s", id, err, resp.Error, string(raw))
	}
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(resp.Result, &items); err != nil {
		t.Fatalf("system.multicall(%s) result decode err=%v raw=%s", id, err, string(resp.Result))
	}
	return items
}

func TestAriaNgCompat_VendoredAssetManifestAndWebUIHosting(t *testing.T) {
	defer goleak.VerifyNone(t)

	manifest, srcDir := loadAriaNgManifest(t)
	licenseBytes, err := os.ReadFile(filepath.Join(srcDir, "LICENSE"))
	if err != nil {
		t.Fatalf("read vendored AriaNg LICENSE: %v", err)
	}
	if !strings.Contains(string(licenseBytes), "MIT License") || !strings.Contains(string(licenseBytes), "MaysWind") {
		t.Fatalf("unexpected AriaNg LICENSE content")
	}

	uiDir := t.TempDir()
	_, indexBytes := extractAriaNgAllInOne(t, uiDir)
	assertNoExternalStaticAssets(t, indexBytes)

	localUIDir, err := osfs.ResolveLocalDir(uiDir)
	if err != nil {
		t.Fatalf("ResolveLocalDir(uiDir): %v", err)
	}
	roFS, closer, err := osfs.OpenReadOnlyFS(localUIDir)
	if err != nil {
		t.Fatalf("OpenReadOnlyFS(uiDir): %v", err)
	}
	defer func() { _ = closer.Close() }()

	uiHandler, err := webui.NewHandler(webui.Config{ExternalFS: roFS})
	if err != nil {
		t.Fatalf("webui.NewHandler: %v", err)
	}

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()
	_, ts, closeCustom := newCustomAria2HTTPServer(t, env, testRPCSecret, aria2rpc.DefaultCORSAllowOrigin, uiHandler)
	defer closeCustom()

	resp, err := env.httpClient.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / (AriaNg WebUI): %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read GET / body: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / Content-Type = %q, want text/html", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Referrer-Policy") != "no-referrer" ||
		resp.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("GET / missing security headers: %+v", resp.Header)
	}
	if got := sha256Hex(body); got != manifest.IndexHTMLSha256 {
		t.Fatalf("served index.html SHA-256 = %s, want %s", got, manifest.IndexHTMLSha256)
	}

	hzResp, err := env.httpClient.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = hzResp.Body.Close()
	if hzResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", hzResp.StatusCode)
	}
}

func assertNoExternalStaticAssets(t *testing.T, indexHTML []byte) {
	t.Helper()
	scriptSrcRe := regexp.MustCompile(`(?i)<script[^>]+src\s*=\s*["']https?://`)
	linkHrefRe := regexp.MustCompile(`(?i)<link[^>]+href\s*=\s*["']https?://`)
	if scriptSrcRe.Match(indexHTML) {
		t.Fatalf("AriaNg AllInOne index.html contains external <script src=http(s)://...>")
	}
	if linkHrefRe.Match(indexHTML) {
		t.Fatalf("AriaNg AllInOne index.html contains external <link href=http(s)://...>")
	}
}

func TestAriaNgCompat_HTTPStatusCodesAuthAndOmittedParams(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	ariaNgID := base64.StdEncoding.EncodeToString([]byte("AriaNg_1734100000_0.4242"))

	unauthReq, _ := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      ariaNgID,
		"method":  "aria2.getGlobalStat",
		"params":  []any{"token:wrong-secret-xyz"},
	})
	unauthEnv := postExpectHTTP400RPCError(t, env, string(unauthReq))
	if unauthEnv.Error.Code != aria2rpc.CodeAria2Unauthorized || unauthEnv.Error.Message != "Unauthorized" {
		t.Fatalf("wrong secret error = %+v, want {code:1, message:\"Unauthorized\"}", unauthEnv.Error)
	}
	if decodeJSONString(t, unauthEnv.ID) != ariaNgID {
		t.Fatalf("error response id = %s, want %q", string(unauthEnv.ID), ariaNgID)
	}

	missingAuthEnv := postExpectHTTP400RPCError(t, env, `{"jsonrpc":"2.0","id":"no-params","method":"aria2.getGlobalStat"}`)
	if missingAuthEnv.Error.Code != aria2rpc.CodeAria2Unauthorized || missingAuthEnv.Error.Message != "Unauthorized" {
		t.Fatalf("missing token error = %+v, want Unauthorized", missingAuthEnv.Error)
	}

	if e := postExpectHTTP400RPCError(t, env, `{broken`); e.Error.Code != aria2rpc.CodeParseError {
		t.Fatalf("parse error code = %d, want %d", e.Error.Code, aria2rpc.CodeParseError)
	}
	if e := postExpectHTTP400RPCError(t, env, `[]`); e.Error.Code != aria2rpc.CodeInvalidRequest {
		t.Fatalf("empty batch code = %d, want %d", e.Error.Code, aria2rpc.CodeInvalidRequest)
	}
	if e := callAriaNgRPCExpect400(t, env, "unk-m", "aria2.noSuchMethod"); e.Code != aria2rpc.CodeMethodNotFound {
		t.Fatalf("unknown method code = %d, want %d", e.Code, aria2rpc.CodeMethodNotFound)
	}
	if e := callAriaNgRPCExpect400(t, env, "unk-gid", "aria2.tellStatus", "deadbeefdeadbeef"); e.Code != aria2rpc.CodeAria2NotFound {
		t.Fatalf("high-bit unknown GID code = %d, want %d", e.Code, aria2rpc.CodeAria2NotFound)
	}
	if e := callAriaNgRPCExpect400(t, env, "zero-gid", "aria2.tellStatus", "0000000000000000"); e.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("all-zero GID code = %d, want %d", e.Code, aria2rpc.CodeAria2InvalidOption)
	}

	t.Run("notification_204_and_batch_multicall_200", func(t *testing.T) {
		notifCode, _, notifRaw := env.postRaw(`{"jsonrpc":"2.0","method":"system.listMethods"}`)
		if notifCode != http.StatusNoContent || len(notifRaw) != 0 {
			t.Fatalf("notification status=%d len=%d, want 204 empty", notifCode, len(notifRaw))
		}
		batchCode, _, _ := env.postJSON([]map[string]any{
			{"jsonrpc": "2.0", "id": "b1", "method": "aria2.getVersion", "params": []any{env.tokenParam()}},
			{"jsonrpc": "2.0", "id": "b2", "method": "aria2.tellStatus", "params": []any{env.tokenParam(), "deadbeefdeadbeef"}},
		})
		if batchCode != http.StatusOK {
			t.Fatalf("JSON-RPC batch with inner error status = %d, want 200", batchCode)
		}
	})

	t.Run("omitted_params_system_listMethods_200", func(t *testing.T) {
		assertOmittedParamsListMethods(t, env, ariaNgID)
	})

	t.Run("no_secret_accepts_omitted_params", func(t *testing.T) {
		assertNoSecretAcceptsOmittedParams(t, env)
	})
}

func assertOmittedParamsListMethods(t *testing.T, env *conformanceEnv, ariaNgID string) {
	t.Helper()
	listCode, _, listRaw := env.postRaw(`{"jsonrpc":"2.0","id":"` + ariaNgID + `","method":"system.listMethods"}`)
	if listCode != http.StatusOK {
		t.Fatalf("system.listMethods (omitted params) HTTP %d: %s", listCode, string(listRaw))
	}
	var listEnv rpcEnvelope
	if err := jsonv2.Unmarshal(listRaw, &listEnv); err != nil || listEnv.Error != nil {
		t.Fatalf("system.listMethods decode err=%v rpcErr=%+v", err, listEnv.Error)
	}
	if decodeJSONString(t, listEnv.ID) != ariaNgID {
		t.Fatalf("system.listMethods echoed id = %s, want %q", string(listEnv.ID), ariaNgID)
	}
}

func assertNoSecretAcceptsOmittedParams(t *testing.T, env *conformanceEnv) {
	t.Helper()
	_, noAuthTS, closeNoAuth := newCustomAria2HTTPServer(t, env, "", aria2rpc.DefaultCORSAllowOrigin, nil)
	defer closeNoAuth()
	noAuthReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, noAuthTS.URL+aria2rpc.DefaultPathPrefix+"/jsonrpc",
		strings.NewReader(`{"jsonrpc":"2.0","id":"open-1","method":"aria2.getGlobalStat"}`))
	if err != nil {
		t.Fatalf("NewRequest(noAuth): %v", err)
	}
	noAuthReq.Header.Set("Content-Type", "application/json")
	noAuthResp, err := env.httpClient.Do(noAuthReq)
	if err != nil {
		t.Fatalf("POST noAuth getGlobalStat: %v", err)
	}
	_ = noAuthResp.Body.Close()
	if noAuthResp.StatusCode != http.StatusOK {
		t.Fatalf("no-secret omitted-params getGlobalStat HTTP %d, want 200", noAuthResp.StatusCode)
	}
}

func TestAriaNgCompat_CORSAndWebSocketOriginPolicies(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	t.Run("Wildcard", func(t *testing.T) {
		_, ts, closeCustom := newCustomAria2HTTPServer(t, env, testRPCSecret, "*", nil)
		defer closeCustom()
		hdr := sendCORSPreflight(t, env.httpClient, ts.URL+aria2rpc.DefaultPathPrefix+"/jsonrpc", "null")
		if hdr.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("wildcard ACAO = %q, want *", hdr.Get("Access-Control-Allow-Origin"))
		}
		if !strings.Contains(hdr.Get("Access-Control-Allow-Methods"), "POST") ||
			!strings.Contains(hdr.Get("Access-Control-Allow-Headers"), "Content-Type") {
			t.Fatalf("wildcard CORS headers incomplete: %+v", hdr)
		}
		assertWSDialResult(t, env.httpClient, ts.URL, "null", true)
		assertWSDialResult(t, env.httpClient, ts.URL, "https://remote.example", true)
	})

	t.Run("ExplicitOrigin", func(t *testing.T) {
		const allowed = "https://ariang.example:8443"
		_, ts, closeCustom := newCustomAria2HTTPServer(t, env, testRPCSecret, allowed, nil)
		defer closeCustom()
		hdr := sendCORSPreflight(t, env.httpClient, ts.URL+aria2rpc.DefaultPathPrefix+"/jsonrpc", allowed)
		if hdr.Get("Access-Control-Allow-Origin") != allowed {
			t.Fatalf("explicit ACAO = %q, want %q", hdr.Get("Access-Control-Allow-Origin"), allowed)
		}
		assertWSDialResult(t, env.httpClient, ts.URL, allowed, true)
		assertWSDialResult(t, env.httpClient, ts.URL, "http://ariang.example:8443", false)
		assertWSDialResult(t, env.httpClient, ts.URL, "https://evil.example:8443", false)
		assertWSDialResult(t, env.httpClient, ts.URL, "null", false)
	})

	t.Run("FailClosedEmpty", func(t *testing.T) {
		_, ts, closeCustom := newCustomAria2HTTPServer(t, env, testRPCSecret, "", nil)
		defer closeCustom()
		hdr := sendCORSPreflight(t, env.httpClient, ts.URL+aria2rpc.DefaultPathPrefix+"/jsonrpc", "https://evil.example")
		if hdr.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("fail-closed ACAO = %q, want empty", hdr.Get("Access-Control-Allow-Origin"))
		}
		assertWSDialResult(t, env.httpClient, ts.URL, "https://evil.example", false)
		assertWSDialResult(t, env.httpClient, ts.URL, "null", false)
		assertWSDialResult(t, env.httpClient, ts.URL, ts.URL, true)
	})
}

func sendCORSPreflight(t *testing.T, client *http.Client, targetURL, origin string) http.Header {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodOptions, targetURL, http.NoBody)
	if err != nil {
		t.Fatalf("NewRequest OPTIONS: %v", err)
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("OPTIONS %s: %v", targetURL, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS %s status = %d, want 204", targetURL, resp.StatusCode)
	}
	return resp.Header.Clone()
}

func assertWSDialResult(t *testing.T, client *http.Client, baseHTTPURL, origin string, wantSuccess bool) {
	t.Helper()
	wsTarget := "ws" + strings.TrimPrefix(baseHTTPURL, "http") + aria2rpc.DefaultPathPrefix + "/jsonrpc"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	conn, resp, err := websocket.Dial(ctx, wsTarget, &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: hdr,
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if wantSuccess {
		if err != nil {
			t.Fatalf("WS dial with Origin=%q failed unexpectedly: %v", origin, err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "ok")
		return
	}
	if err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "unexpected")
		t.Fatalf("WS dial with disallowed Origin=%q succeeded, want rejection", origin)
	}
}

func TestAriaNgCompat_MulticallWorkflowsAndFieldInvariants(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	payload := makeDeterministicPayload(0x91, 256<<10)
	fileURL, gate := env.fileSrv.addGated("/compat/workflow.bin", payload, 64<<10)

	addItems := callAriaNgMulticall(t, env, "ariang-add-multi", []map[string]any{{
		"methodName": "aria2.addUri",
		"params": []any{
			env.tokenParam(),
			[]string{fileURL},
			map[string]any{
				"out":                       "workflow.bin",
				"split":                     "1",
				"max-connection-per-server": "1",
				"header":                    []string{"X-AriaNg-Test: alpha", "X-Second: beta"},
				"max-download-limit":        "512K",
				"min-split-size":            "1M",
			},
		},
	}})
	gid := unwrapMulticallItem[string](t, addItems[0])
	gate.waitPrefix(t, testPollTimeout)
	env.waitStatus(gid, "active", testPollTimeout)

	fullActive := callRPC[[]map[string]jsontext.Value](env, "poll-full", "aria2.tellActive", ariaNgFullTaskKeys())
	if len(fullActive) != 1 {
		t.Fatalf("tellActive(fullKeys) len = %d, want 1", len(fullActive))
	}
	assertProjectedKeysOnly(t, fullActive[0], ariaNgFullTaskKeys())
	assertAriaNgHTTPTaskInvariants(t, fullActive[0], fileURL, true)

	basicActive := callRPC[[]map[string]jsontext.Value](env, "poll-basic", "aria2.tellActive", ariaNgBasicTaskKeys())
	if len(basicActive) != 1 {
		t.Fatalf("tellActive(basicKeys) len = %d, want 1", len(basicActive))
	}
	assertProjectedKeysOnly(t, basicActive[0], ariaNgBasicTaskKeys())

	detailItems := callAriaNgMulticall(t, env, "detail-poll", []map[string]any{{
		"methodName": "aria2.tellStatus",
		"params":     []any{env.tokenParam(), gid},
	}})
	detailObj := unwrapMulticallItem[map[string]jsontext.Value](t, detailItems[0])
	assertAriaNgHTTPTaskInvariants(t, detailObj, fileURL, true)
	assertWireStringIntFields(t, detailObj, []string{"numPieces", "pieceLength"})

	pauseItems := callAriaNgMulticall(t, env, "ariang-pause", []map[string]any{{
		"methodName": "aria2.forcePause",
		"params":     []any{env.tokenParam(), gid},
	}})
	if got := unwrapMulticallItem[string](t, pauseItems[0]); got != gid {
		t.Fatalf("forcePause multicall returned %q, want %q", got, gid)
	}
	env.waitStatus(gid, "paused", testPollTimeout)

	assertByteSuffixAndHeaderOptions(t, env, gid)

	gate.release()
	unpauseItems := callAriaNgMulticall(t, env, "ariang-unpause", []map[string]any{{
		"methodName": "aria2.unpause",
		"params":     []any{env.tokenParam(), gid},
	}})
	if got := unwrapMulticallItem[string](t, unpauseItems[0]); got != gid {
		t.Fatalf("unpause multicall returned %q, want %q", got, gid)
	}
	env.waitStatus(gid, "complete", testPollTimeout)

	doneDetail := callRPC[map[string]jsontext.Value](env, "done-detail", "aria2.tellStatus", gid)
	if decodeJSONString(t, doneDetail["errorCode"]) != "0" {
		t.Fatalf("completed task errorCode = %s, want \"0\"", string(doneDetail["errorCode"]))
	}

	remItems := callAriaNgMulticall(t, env, "ariang-rm-stopped", []map[string]any{{
		"methodName": "aria2.removeDownloadResult",
		"params":     []any{env.tokenParam(), gid},
	}})
	if got := unwrapMulticallItem[string](t, remItems[0]); got != "OK" {
		t.Fatalf("removeDownloadResult multicall = %q, want OK", got)
	}
}

func assertAriaNgHTTPTaskInvariants(t *testing.T, obj map[string]jsontext.Value, wantURL string, expectFiles bool) {
	t.Helper()
	assertWireStringIntFields(t, obj, []string{
		"totalLength", "completedLength", "downloadSpeed", "uploadSpeed", "connections",
	})
	for _, forbidden := range []string{"numSeeders", "verifiedLength", "verifyIntegrityPending", "bittorrent", "infoHash"} {
		if _, present := obj[forbidden]; present {
			t.Errorf("HTTP task must omit %q (AriaNg JS truthiness trap), got %s", forbidden, string(obj[forbidden]))
		}
	}
	if !expectFiles {
		return
	}
	var files []aria2rpc.FileDTO
	if err := jsonv2.Unmarshal(obj["files"], &files); err != nil || len(files) != 1 {
		t.Fatalf("expected 1 file entry in task, err=%v raw=%s", err, string(obj["files"]))
	}
	if files[0].Selected != "true" || files[0].Path == "" {
		t.Fatalf("unexpected HTTP file entry: %+v", files[0])
	}
	if len(files[0].URIs) == 0 || files[0].URIs[0].URI != wantURL {
		t.Fatalf("files[0].uris = %+v, want %q", files[0].URIs, wantURL)
	}
}

func assertByteSuffixAndHeaderOptions(t *testing.T, env *conformanceEnv, gid string) {
	t.Helper()
	topts := callRPC[map[string]string](env, "opt-read", "aria2.getOption", gid)
	if topts["max-download-limit"] != "524288" || topts["min-split-size"] != "1048576" {
		t.Fatalf("byte-suffix option persistence mismatch: %+v", topts)
	}
	if topts["header"] != "X-AriaNg-Test: alpha\nX-Second: beta" {
		t.Fatalf("header getOption = %q, want newline-joined headers", topts["header"])
	}
	if ok := callRPC[string](env, "opt-chg", "aria2.changeOption", gid, map[string]any{"max-download-limit": "0"}); ok != "OK" {
		t.Fatalf("changeOption = %q, want OK", ok)
	}
	if ok := callRPC[string](env, "gopt-chg", "aria2.changeGlobalOption", map[string]any{"max-overall-download-limit": "2M"}); ok != "OK" {
		t.Fatalf("changeGlobalOption = %q, want OK", ok)
	}
	gopts := callRPC[map[string]string](env, "gopt-read", "aria2.getGlobalOption")
	if gopts["max-overall-download-limit"] != "2097152" {
		t.Fatalf("getGlobalOption[max-overall-download-limit] = %q, want 2097152", gopts["max-overall-download-limit"])
	}
}

func TestAriaNgCompat_TellStoppedNewestFirstAndDownloadLaterPause(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	var laterGID string
	t.Run("addUri_pause_true_starts_paused", func(t *testing.T) {
		laterPayload := makeDeterministicPayload(0xa1, 64<<10)
		laterURL := env.fileSrv.addStatic("/compat/later.bin", laterPayload, "")
		addPaused := callAriaNgMulticall(t, env, "later-add", []map[string]any{{
			"methodName": "aria2.addUri",
			"params": []any{
				env.tokenParam(),
				[]string{laterURL},
				map[string]any{"out": "later.bin", "pause": "true"},
			},
		}})
		laterGID = unwrapMulticallItem[string](t, addPaused[0])
		waiting := callRPC[[]map[string]any](env, "later-wait", "aria2.tellWaiting", 0, 1000, ariaNgFullTaskKeys())
		if len(waiting) != 1 || waiting[0]["gid"] != laterGID || waiting[0]["status"] != "paused" {
			t.Fatalf("Download Later tellWaiting = %+v, want single paused gid=%s", waiting, laterGID)
		}
		if recs := env.fileSrv.recordedFor("/compat/later.bin"); len(recs) != 0 {
			t.Fatalf("paused Download Later task unexpectedly issued HTTP requests: %+v", recs)
		}
		laterOpts := callRPC[map[string]string](env, "later-opts", "aria2.getOption", laterGID)
		if _, leaked := laterOpts["pause"]; leaked {
			t.Fatalf("getOption leaked \"pause\" submission flag: %+v", laterOpts)
		}
		if errObj := callAriaNgRPCExpect400(t, env, "later-bad-pause", "aria2.addUri",
			[]string{laterURL}, map[string]any{"pause": "maybe"}); errObj.Code != aria2rpc.CodeAria2InvalidOption {
			t.Fatalf("invalid pause error = %+v, want code %d", errObj, aria2rpc.CodeAria2InvalidOption)
		}
	})

	_ = callAriaNgMulticall(t, env, "later-unpause", []map[string]any{{
		"methodName": "aria2.unpause",
		"params":     []any{env.tokenParam(), laterGID},
	}})
	env.waitStatus(laterGID, "complete", testPollTimeout)

	assertTorrentDownloadLater(t, env)

	t.Run("tellStopped_negative_offset_newest_first", func(t *testing.T) {
		u2 := env.fileSrv.addStatic("/compat/seq2.bin", makeDeterministicPayload(0xa2, 32<<10), "")
		gid2 := callRPC[string](env, "seq-2", "aria2.addUri", []string{u2}, map[string]any{"out": "seq2.bin"})
		env.waitStatus(gid2, "complete", testPollTimeout)

		u3 := env.fileSrv.addStatic("/compat/seq3.bin", makeDeterministicPayload(0xa3, 32<<10), "")
		gid3 := callRPC[string](env, "seq-3", "aria2.addUri", []string{u3}, map[string]any{"out": "seq3.bin"})
		env.waitStatus(gid3, "complete", testPollTimeout)

		newestFirst := callRPC[[]map[string]any](env, "stop-neg1", "aria2.tellStopped", -1, 1000, ariaNgFullTaskKeys())
		gotNeg := extractTaskGIDs(newestFirst)
		if !slices.Equal(gotNeg, []string{gid3, gid2, laterGID}) {
			t.Fatalf("tellStopped(-1, 1000) = %v, want newest-first [%s %s %s]", gotNeg, gid3, gid2, laterGID)
		}
		oldestFirst := callRPC[[]map[string]any](env, "stop-0", "aria2.tellStopped", 0, 1000, ariaNgFullTaskKeys())
		gotPos := extractTaskGIDs(oldestFirst)
		if !slices.Equal(gotPos, []string{laterGID, gid2, gid3}) {
			t.Fatalf("tellStopped(0, 1000) = %v, want oldest-first [%s %s %s]", gotPos, laterGID, gid2, gid3)
		}
		pageNeg2 := callRPC[[]map[string]any](env, "stop-neg2", "aria2.tellStopped", -2, 2, ariaNgBasicTaskKeys())
		if got := extractTaskGIDs(pageNeg2); !slices.Equal(got, []string{gid2, laterGID}) {
			t.Fatalf("tellStopped(-2, 2) = %v, want [%s %s]", got, gid2, laterGID)
		}
	})
}

func assertTorrentDownloadLater(t *testing.T, env *conformanceEnv) {
	t.Helper()
	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "bt-later-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(bt-later-seed): %v", err)
	}
	built := buildConformanceTorrent(t, env.sfs, seedDir, "paused-pack", 16384, "http://127.0.0.1:1/announce", []btFileFixture{
		{name: "data.bin", data: makeDeterministicPayload(0xa9, 32<<10)},
	})
	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	if errObj := callAriaNgRPCExpect400(t, env, "bt-bad-pause", "aria2.addTorrent",
		b64Blob, []string{}, map[string]any{"pause": "notabool"}); errObj.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("addTorrent invalid pause error = %+v, want code %d", errObj, aria2rpc.CodeAria2InvalidOption)
	}
	btGID := callRPC[string](env, "bt-later", "aria2.addTorrent", b64Blob, []string{}, map[string]any{"pause": "true"})
	btStatus := callRPC[map[string]any](env, "bt-later-st", "aria2.tellStatus", btGID)
	if btStatus["status"] != "paused" {
		t.Fatalf("addTorrent(pause=true) status = %v, want paused", btStatus["status"])
	}
	btOpts := callRPC[map[string]string](env, "bt-later-opt", "aria2.getOption", btGID)
	if _, leaked := btOpts["pause"]; leaked {
		t.Fatalf("addTorrent getOption leaked \"pause\": %+v", btOpts)
	}
	_ = callAriaNgMulticall(t, env, "bt-later-rm", []map[string]any{{
		"methodName": "aria2.forceRemove",
		"params":     []any{env.tokenParam(), btGID},
	}})
	env.waitStatus(btGID, "removed", testPollTimeout)
	_ = callRPC[string](env, "bt-later-clr", "aria2.removeDownloadResult", btGID)
}

func extractTaskGIDs(list []map[string]any) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		if gid, ok := item["gid"].(string); ok {
			out = append(out, gid)
		}
	}
	return out
}

func TestAriaNgCompat_RetryRoundTripAndChangePositionZero(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	retryPath := "/compat/retry-target.bin"
	retryURL := env.fileSrv.url(retryPath)
	failGID := callRPC[string](env, "retry-fail", "aria2.addUri", []string{retryURL}, map[string]any{
		"out":                "retry-target.bin",
		"split":              "2",
		"max-download-limit": "512K",
		"header":             []string{"X-Retry-Test: keep-me"},
	})
	errStatus := env.waitStatus(failGID, "error", testPollTimeout)
	errCodeStr, _ := errStatus["errorCode"].(string)
	errCodeNum, convErr := strconv.Atoi(errCodeStr)
	if convErr != nil || errCodeNum < 1 || errCodeNum > 32 || errCodeNum == 7 || errCodeNum == 31 {
		t.Fatalf("failed HTTP task errorCode = %q, must be valid AriaNg retryable code 1..32 (not 0/7/31)", errCodeStr)
	}

	retryItems := callAriaNgMulticall(t, env, "retry-inspect", []map[string]any{
		{"methodName": "aria2.tellStatus", "params": []any{env.tokenParam(), failGID}},
		{"methodName": "aria2.getOption", "params": []any{env.tokenParam(), failGID}},
	})
	inspectedTask := unwrapMulticallItem[ariaNgTaskStatusWire](t, retryItems[0])
	inspectedOpts := unwrapMulticallItem[map[string]string](t, retryItems[1])
	for _, globalOnly := range []string{"max-overall-download-limit", "max-overall-upload-limit", "max-concurrent-downloads"} {
		if _, present := inspectedOpts[globalOnly]; present {
			t.Fatalf("getOption returned global-only key %q which breaks AriaNg retry", globalOnly)
		}
	}
	if len(inspectedTask.Files) != 1 || len(inspectedTask.Files[0].URIs) == 0 {
		t.Fatalf("retry task missing files[0].uris: %+v", inspectedTask.Files)
	}

	payload := makeDeterministicPayload(0xb1, 64<<10)
	env.fileSrv.addStatic(retryPath, payload, "")
	forwardedOpts := make(map[string]any, len(inspectedOpts))
	for k, v := range inspectedOpts {
		if k == "header" && v != "" {
			forwardedOpts[k] = strings.Split(v, "\n")
			continue
		}
		forwardedOpts[k] = v
	}
	retriedGID := callRPC[string](env, "retry-add", "aria2.addUri", []string{inspectedTask.Files[0].URIs[0].URI}, forwardedOpts)
	env.waitStatus(retriedGID, "complete", testPollTimeout)
	if _, gotHash := env.readDownloadedFile("retry-target.bin"); gotHash != sha256Hex(payload) {
		t.Fatalf("retried file SHA-256 = %s, want %s", gotHash, sha256Hex(payload))
	}
	recs := env.fileSrv.recordedFor(retryPath)
	if len(recs) == 0 || recs[len(recs)-1].Headers.Get("X-Retry-Test") != "keep-me" {
		t.Fatalf("retried download lost custom header: %+v", recs)
	}

	t.Run("changePosition_returns_json_int_zero", func(t *testing.T) {
		p1 := callRPC[string](env, "pos-p1", "aria2.addUri", []string{env.fileSrv.url("/p1.bin")}, map[string]any{"pause": "true"})
		p2 := callRPC[string](env, "pos-p2", "aria2.addUri", []string{env.fileSrv.url("/p2.bin")}, map[string]any{"pause": "true"})
		code, _, rawPos := env.postJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      "pos-zero",
			"method":  "aria2.changePosition",
			"params":  []any{env.tokenParam(), p2, 0, "POS_SET"},
		})
		if code != http.StatusOK {
			t.Fatalf("changePosition HTTP %d: %s", code, string(rawPos))
		}
		var posEnv rpcEnvelope
		if err := jsonv2.Unmarshal(rawPos, &posEnv); err != nil || posEnv.Error != nil {
			t.Fatalf("changePosition decode err=%v rpcErr=%+v", err, posEnv.Error)
		}
		if string(posEnv.Result) != "0" {
			t.Fatalf("changePosition(0, POS_SET) raw JSON result = %s, want integer 0", string(posEnv.Result))
		}
		waitAfter := callRPC[[]map[string]any](env, "pos-list", "aria2.tellWaiting", 0, 10)
		if got := extractTaskGIDs(waitAfter); !slices.Equal(got, []string{p2, p1}) {
			t.Fatalf("tellWaiting after changePosition(p2, 0, POS_SET) = %v, want [%s %s]", got, p2, p1)
		}
	})
}

func TestAriaNgCompat_BitTorrentDetailMulticallAndWSNotifications(t *testing.T) {
	defer goleak.VerifyNone(t)

	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "bt-detail-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(bt-detail-seed): %v", err)
	}
	built := buildConformanceTorrent(t, env.sfs, seedDir, "ariang-bt-detail", 16384, tracker.url(), []btFileFixture{
		{name: "part.bin", data: makeDeterministicPayload(0xc1, 128<<10)},
	})
	stopSeeder := startLoopbackBTSeeder(t, env.sfs, seedDir, built, tracker)
	defer stopSeeder()

	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	btGID := callRPC[string](env, "bt-add", "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"max-download-limit": "32K",
		"seed-ratio":         "100",
	})
	waitAndAssertBTPeers(t, env, btGID)

	btItems := callAriaNgMulticall(t, env, "ariang-bt-detail-poll", []map[string]any{
		{"methodName": "aria2.tellStatus", "params": []any{env.tokenParam(), btGID}},
		{"methodName": "aria2.getPeers", "params": []any{env.tokenParam(), btGID}},
	})
	if len(btItems) != 2 {
		t.Fatalf("BT detail multicall len = %d, want 2", len(btItems))
	}
	btTask := unwrapMulticallItem[map[string]jsontext.Value](t, btItems[0])
	if _, hasBT := btTask["bittorrent"]; !hasBT {
		t.Fatalf("BT tellStatus missing bittorrent object: %v", btTask)
	}
	if decodeJSONString(t, btTask["infoHash"]) != built.meta.InfoHash.String() {
		t.Fatalf("BT infoHash mismatch: got %s", string(btTask["infoHash"]))
	}
	btPeers := unwrapMulticallItem[[]aria2rpc.PeerDTO](t, btItems[1])
	if len(btPeers) == 0 {
		t.Fatalf("BT detail multicall getPeers returned empty slice")
	}
	_ = callAriaNgMulticall(t, env, "bt-rm", []map[string]any{{
		"methodName": "aria2.forceRemove",
		"params":     []any{env.tokenParam(), btGID},
	}})
	env.waitStatus(btGID, "removed", testPollTimeout)

	assertWSNotificationFollowUp(t, env)
}

func assertWSNotificationFollowUp(t *testing.T, env *conformanceEnv) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testPollTimeout)
	defer cancel()

	ws := env.dialWS(ctx)
	defer ws.close()
	_ = callWSRPC[aria2rpc.VersionDTO](ctx, ws, env.secret, "ws-auth", "aria2.getVersion")

	okURL := env.fileSrv.addStatic("/compat/ws-ok.bin", makeDeterministicPayload(0xc2, 32<<10), "")
	okGID := callRPC[string](env, "ws-ok-add", "aria2.addUri", []string{okURL}, map[string]any{"out": "ws-ok.bin"})
	ws.expectNotification(ctx, "aria2.onDownloadStart", okGID)
	ws.expectNotification(ctx, "aria2.onDownloadComplete", okGID)
	st := callWSRPC[ariaNgTaskStatusWire](ctx, ws, env.secret, "ws-follow-ok", "aria2.tellStatus", okGID)
	if st.Status != "complete" || len(st.Files) != 1 {
		t.Fatalf("WS follow-up tellStatus(complete) = %+v", st)
	}

	errGID := callRPC[string](env, "ws-err-add", "aria2.addUri", []string{env.fileSrv.url("/compat/ws-404.bin")}, map[string]any{"out": "ws-404.bin"})
	ws.expectNotification(ctx, "aria2.onDownloadStart", errGID)
	ws.expectNotification(ctx, "aria2.onDownloadError", errGID)
	errSt := callWSRPC[ariaNgTaskStatusWire](ctx, ws, env.secret, "ws-follow-err", "aria2.tellStatus", errGID)
	if errSt.Status != "error" || errSt.ErrorCode == "" || errSt.ErrorCode == "0" {
		t.Fatalf("WS follow-up tellStatus(error) = %+v", errSt)
	}
}

func TestAriaNgCompat_DeliberateNonGoalsAndGracefulRejections(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	t.Run("reject_http_get_jsonrpc_no_secret_echo", func(t *testing.T) {
		paramsB64 := base64.StdEncoding.EncodeToString([]byte(`["token:` + testRPCSecret + `"]`))
		getURL := env.rpcURL() + "?jsonrpc=2.0&method=aria2.getGlobalStat&id=get1&params=" + url.QueryEscape(paramsB64)
		getResp, err := env.httpClient.Get(getURL)
		if err != nil {
			t.Fatalf("GET /jsonrpc?...: %v", err)
		}
		getBody, _ := io.ReadAll(getResp.Body)
		_ = getResp.Body.Close()
		if getResp.StatusCode >= 200 && getResp.StatusCode < 300 {
			t.Fatalf("HTTP GET JSON-RPC must be rejected non-2xx, got %d (%s)", getResp.StatusCode, string(getBody))
		}
		if strings.Contains(string(getBody), testRPCSecret) {
			t.Fatalf("HTTP GET rejection leaked secret: %s", string(getBody))
		}
	})

	t.Run("reject_nongoal_methods", func(t *testing.T) {
		methods := callRPC[[]string](env, "ng-list", "system.listMethods")
		for _, unsupported := range []string{"aria2.saveSession", "aria2.getSessionInfo"} {
			if slices.Contains(methods, unsupported) {
				t.Errorf("system.listMethods unexpectedly advertises non-goal %q", unsupported)
			}
			if e := callAriaNgRPCExpect400(t, env, "unsup-"+unsupported, unsupported); e.Code != aria2rpc.CodeMethodNotFound {
				t.Errorf("%s error code = %d, want %d (-32601)", unsupported, e.Code, aria2rpc.CodeMethodNotFound)
			}
		}
	})

	assertNonGoalOptionsAndRedaction(t, env)
}

func assertNonGoalOptionsAndRedaction(t *testing.T, env *conformanceEnv) {
	t.Helper()
	t.Run("reject_credential_passthrough_keys", func(t *testing.T) {
		assertRejectCredentialPassthroughKeys(t, env)
	})

	sampleURL := env.fileSrv.url("/compat/path-reject.bin")
	t.Run("reject_relative_and_traversal_paths", func(t *testing.T) {
		assertRejectRelativeAndTraversalPaths(t, env, sampleURL)
	})
	t.Run("xmlrpc_path_404", func(t *testing.T) {
		assertXMLRPCPath404(t, env)
	})
	t.Run("getOption_redacts_task_credentials", func(t *testing.T) {
		assertGetOptionRedactsTaskCredentials(t, env, sampleURL)
	})
	t.Run("omit_unconfigured_legacy_and_canonical_upload_limit", func(t *testing.T) {
		assertOmitUnconfiguredLegacyAndUploadLimit(t, env)
	})
}

func assertRejectCredentialPassthroughKeys(t *testing.T, env *conformanceEnv) {
	t.Helper()
	const credMarker = "super-sensitive-cred-val-999"
	credKeys := []string{
		"rpc-secret", "rpc-max-request-size", "http-user", "http-passwd",
		"all-proxy-passwd", "load-cookies", "ssh-host-key-md",
	}
	for _, key := range credKeys {
		e := callAriaNgRPCExpect400(t, env, "cred-"+key, "aria2.changeGlobalOption", map[string]any{key: credMarker})
		if e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("changeGlobalOption(%q) code = %d, want %d", key, e.Code, aria2rpc.CodeAria2InvalidOption)
		}
		if strings.Contains(e.Message, credMarker) {
			t.Errorf("changeGlobalOption(%q) error leaked credential value: %q", key, e.Message)
		}
	}
}

func assertRejectRelativeAndTraversalPaths(t *testing.T, env *conformanceEnv, sampleURL string) {
	t.Helper()
	badPaths := []map[string]any{
		{"dir": "downloads"},
		{"dir": "/tmp/../escape"},
		{"out": "../escape.bin"},
	}
	for i, opts := range badPaths {
		e := callAriaNgRPCExpect400(t, env, "badpath-"+strconv.Itoa(i), "aria2.addUri", []string{sampleURL}, opts)
		if e.Code != aria2rpc.CodeAria2InvalidPath {
			t.Errorf("addUri(%v) code = %d, want %d", opts, e.Code, aria2rpc.CodeAria2InvalidPath)
		}
	}
}

func assertXMLRPCPath404(t *testing.T, env *conformanceEnv) {
	t.Helper()
	xmlReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, env.httpSrv.URL+"/rpc", strings.NewReader("<methodCall/>"))
	if err != nil {
		t.Fatalf("NewRequest /rpc: %v", err)
	}
	xmlResp, err := env.httpClient.Do(xmlReq)
	if err != nil {
		t.Fatalf("POST /rpc: %v", err)
	}
	_ = xmlResp.Body.Close()
	if xmlResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /rpc status = %d, want 404", xmlResp.StatusCode)
	}
}

func assertGetOptionRedactsTaskCredentials(t *testing.T, env *conformanceEnv, sampleURL string) {
	t.Helper()
	const bearerSecret = "tok-never-echo-777"
	secGID := callRPC[string](env, "sec-add", "aria2.addUri", []string{sampleURL}, map[string]any{
		"pause":     "true",
		"header":    []string{"Authorization: Bearer " + bearerSecret, "X-Plain: ok"},
		"all-proxy": "http://user1:pw-never-echo-888@127.0.0.1:8080",
	})
	secOpts := callRPC[map[string]string](env, "sec-get", "aria2.getOption", secGID)
	secJSON, err := jsonv2.Marshal(secOpts)
	if err != nil {
		t.Fatalf("marshal secOpts: %v", err)
	}
	if strings.Contains(string(secJSON), bearerSecret) || strings.Contains(string(secJSON), "pw-never-echo-888") {
		t.Fatalf("getOption leaked plaintext task credentials: %s", string(secJSON))
	}
}

func assertOmitUnconfiguredLegacyAndUploadLimit(t *testing.T, env *conformanceEnv) {
	t.Helper()
	gopts := callRPC[map[string]string](env, "gopt-omit", "aria2.getGlobalOption")
	for _, omitted := range []string{"metalink-language", "rpc-secret"} {
		if _, exists := gopts[omitted]; exists {
			t.Errorf("getGlobalOption unexpectedly included %q", omitted)
		}
	}
	if gopts["bt-enable-lpd"] != "false" {
		t.Fatalf("getGlobalOption[bt-enable-lpd] = %q, want \"false\"", gopts["bt-enable-lpd"])
	}
	if gopts["max-overall-upload-limit"] != "0" || gopts["max-upload-limit"] != "0" {
		t.Fatalf("default upload limits mismatch: overall=%q task=%q", gopts["max-overall-upload-limit"], gopts["max-upload-limit"])
	}
	if ok := callRPC[string](env, "gopt-ul", "aria2.changeGlobalOption", map[string]any{"max-overall-upload-limit": "512K"}); ok != "OK" {
		t.Fatalf("changeGlobalOption(max-overall-upload-limit) = %q, want OK", ok)
	}
	goptsAfter := callRPC[map[string]string](env, "gopt-ul-get", "aria2.getGlobalOption")
	if goptsAfter["max-overall-upload-limit"] != "524288" {
		t.Fatalf("getGlobalOption[max-overall-upload-limit] = %q, want canonical \"524288\"", goptsAfter["max-overall-upload-limit"])
	}
}
