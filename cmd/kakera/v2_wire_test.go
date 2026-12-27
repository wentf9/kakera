package main

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
	"github.com/wentf9/kakera/internal/termstyle"
	"go.uber.org/goleak"
)

func TestV2Wire_NativeAPIv2SSEMetricsPprofAndProxyRules(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		apiSecret    = "V2WireBearerSecret-91"
		proxyPass    = "SuperSecretProxyPass88"
		swapHdrValue = "v2-hotswap-header-ok"
	)

	payload := bytes.Repeat([]byte("Kakera-v2-api-hotswap-payload-"), 256)
	wantHash := sha256HexBytes(payload)

	var (
		gotSwapHdr atomic.Value
		slowGate   = make(chan struct{})
	)
	t.Cleanup(func() { close(slowGate) })

	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow.bin":
			serveSlowRangeBlocked(w, r, payload, slowGate)
		case "/fast.bin":
			gotSwapHdr.Store(r.Header.Get("X-HotSwap-Token"))
			http.ServeContent(w, r, "fast.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fileSrv.Close)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")

	args := []string{
		"serve",
		"--dir", dlDir,
		"--state-dir", stateDir,
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
		"--rpc-secret", apiSecret,
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

		verifyV2HealthAuthAndPprofOff(t, client, addr, apiSecret)
		verifyV2ProxyRulesRedacted(t, client, addr, apiSecret, proxyPass)
		verifyV2TasksHotSwapSSEAndMetrics(t, client, addr, apiSecret, fileSrv.URL, dlDir, wantHash, &gotSwapHdr)
	})

	verifyV2PprofOptInEnabled(t, apiSecret)
}

func verifyV2HealthAuthAndPprofOff(t *testing.T, client *http.Client, addr, token string) {
	t.Helper()

	status, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/health", "", "")
	if status != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Fatalf("GET /api/v2/health = %d %s, want 200 ok", status, body)
	}

	for _, path := range []string{"/api/v2/tasks", "/api/v2/events", "/metrics", "/debug/pprof/"} {
		st, _ := doV2HTTP(t, client, http.MethodGet, "http://"+addr+path, "", "")
		if st != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", path, st)
		}
	}

	pprofStatus, _ := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/debug/pprof/", token, "")
	if pprofStatus != http.StatusNotFound {
		t.Fatalf("default GET /debug/pprof/ = %d, want 404", pprofStatus)
	}
}

func verifyV2ProxyRulesRedacted(t *testing.T, client *http.Client, addr, token, proxyPass string) {
	t.Helper()

	st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/proxy/rules", token, "")
	if st != http.StatusOK {
		t.Fatalf("initial GET /api/v2/proxy/rules = %d %s, want 200", st, body)
	}

	putBody := `{"rules":[` +
		`{"kind":"domain_suffix","pattern":"internal.local","action":"direct"},` +
		`{"kind":"keyword","pattern":"mirror","action":"proxy","proxy_url":"http://alice:` + proxyPass + `@127.0.0.1:7890"},` +
		`{"kind":"default","action":"direct"}` +
		`]}`
	st, body = doV2HTTP(t, client, http.MethodPut, "http://"+addr+"/api/v2/proxy/rules", token, putBody)
	if st != http.StatusOK {
		t.Fatalf("PUT /api/v2/proxy/rules = %d %s, want 200", st, body)
	}
	if strings.Contains(body, proxyPass) {
		t.Fatalf("PUT /api/v2/proxy/rules leaked proxy password: %s", body)
	}

	st, body = doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/proxy/rules", token, "")
	if st != http.StatusOK {
		t.Fatalf("GET /api/v2/proxy/rules = %d %s, want 200", st, body)
	}
	if strings.Contains(body, proxyPass) {
		t.Fatalf("GET /api/v2/proxy/rules leaked proxy password: %s", body)
	}
	var rulesResp api.ProxyRulesResponse
	if err := jsonv2.Unmarshal([]byte(body), &rulesResp); err != nil {
		t.Fatalf("unmarshal proxy rules: %v (%s)", err, body)
	}
	if len(rulesResp.Rules) != 3 || rulesResp.Rules[1].Kind != "keyword" || !strings.Contains(rulesResp.Rules[1].ProxyURL, "[REDACTED]") {
		t.Fatalf("unexpected proxy rules response: %+v", rulesResp.Rules)
	}

	roundTripBody := `{"rules":[` +
		`{"kind":"cidr","pattern":"10.0.0.0/8","action":"direct"},` +
		`{"kind":"keyword","pattern":"mirror","action":"proxy","proxy_url":` + strconv.Quote(rulesResp.Rules[1].ProxyURL) + `},` +
		`{"kind":"domain_suffix","pattern":"internal.local","action":"direct"},` +
		`{"kind":"default","action":"direct"}` +
		`]}`
	st, body = doV2HTTP(t, client, http.MethodPut, "http://"+addr+"/api/v2/proxy/rules", token, roundTripBody)
	if st != http.StatusOK {
		t.Fatalf("round-trip PUT /api/v2/proxy/rules = %d %s, want 200", st, body)
	}
	if strings.Contains(body, proxyPass) {
		t.Fatalf("round-trip PUT /api/v2/proxy/rules leaked proxy password: %s", body)
	}

	tamperedBody := `{"rules":[{"kind":"keyword","pattern":"mirror","action":"proxy","proxy_url":"http://[REDACTED]@127.0.0.1:9999"}]}`
	st, _ = doV2HTTP(t, client, http.MethodPut, "http://"+addr+"/api/v2/proxy/rules", token, tamperedBody)
	if st != http.StatusBadRequest {
		t.Fatalf("tampered redacted PUT /api/v2/proxy/rules = %d, want 400", st)
	}

	st, body = doV2HTTP(t, client, http.MethodPut, "http://"+addr+"/api/v2/proxy/rules", token, `{"rules":[]}`)
	if st != http.StatusOK {
		t.Fatalf("reset PUT /api/v2/proxy/rules = %d %s, want 200", st, body)
	}
}

func verifyV2TasksHotSwapSSEAndMetrics(
	t *testing.T,
	client *http.Client,
	addr, token, srvURL, dlDir, wantHash string,
	gotSwapHdr *atomic.Value,
) {
	t.Helper()

	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()

	sseReady := make(chan struct{})
	sseEvents := make(chan string, 64)
	sseErrCh := make(chan error, 1)

	sseNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery(sse): %v", err)
	}
	defer func() {
		cancelSSE()
		_ = sseNursery.Close()
	}()
	if err := sseNursery.Go(func(context.Context) error {
		sseErrCh <- readV2SSEStream(sseCtx, addr, token, sseReady, sseEvents)
		return nil
	}); err != nil {
		t.Fatalf("launch SSE reader: %v", err)
	}

	select {
	case <-sseReady:
	case sseErr := <-sseErrCh:
		t.Fatalf("SSE stream failed before ready: %v", sseErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSE stream ready")
	}

	addReq := `{"uris":["` + srvURL + `/slow.bin"],"out":"v2-swap-target.bin","split":1}`
	st, body := doV2HTTP(t, client, http.MethodPost, "http://"+addr+"/api/v2/tasks", token, addReq)
	if st != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks = %d %s, want 201", st, body)
	}
	var added api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(body), &added); err != nil || len(added.GID) != 16 {
		t.Fatalf("unmarshal added task: err=%v dto=%+v", err, added)
	}

	st, body = doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/tasks?q=v2-swap-target", token, "")
	if st != http.StatusOK {
		t.Fatalf("GET /api/v2/tasks?q= = %d %s, want 200", st, body)
	}
	var listResp api.TaskListResponse
	if err := jsonv2.Unmarshal([]byte(body), &listResp); err != nil {
		t.Fatalf("unmarshal task list: %v (%s)", err, body)
	}
	if listResp.Total != 1 || len(listResp.Items) != 1 || listResp.Items[0].GID != added.GID {
		t.Fatalf("search result mismatch: %+v", listResp)
	}

	st, body = doV2HTTP(t, client, http.MethodPost, "http://"+addr+"/api/v2/tasks/"+added.GID+"/pause", token, "")
	if st != http.StatusOK {
		t.Fatalf("POST pause = %d %s, want 200", st, body)
	}
	waitV2TaskState(t, client, addr, token, added.GID, "paused")

	swapReq := `{"uris":["` + srvURL + `/fast.bin"],"headers":["X-HotSwap-Token: v2-hotswap-header-ok"]}`
	st, body = doV2HTTP(t, client, http.MethodPost, "http://"+addr+"/api/v2/tasks/"+added.GID+"/hotswap", token, swapReq)
	if st != http.StatusOK {
		t.Fatalf("POST hotswap = %d %s, want 200", st, body)
	}

	st, body = doV2HTTP(t, client, http.MethodPost, "http://"+addr+"/api/v2/tasks/"+added.GID+"/resume", token, "")
	if st != http.StatusOK {
		t.Fatalf("POST resume = %d %s, want 200", st, body)
	}
	waitV2TaskState(t, client, addr, token, added.GID, "completed")

	waitV2SSEEvents(t, sseEvents, map[string]bool{"task_added": true, "task_completed": true})
	cancelSSE()
	_ = sseNursery.Close()

	if got, _ := gotSwapHdr.Load().(string); got != "v2-hotswap-header-ok" {
		t.Fatalf("hotswap X-HotSwap-Token = %q, want v2-hotswap-header-ok", got)
	}
	gotBytes, readErr := os.ReadFile(filepath.Join(dlDir, "v2-swap-target.bin"))
	if readErr != nil {
		t.Fatalf("read v2-swap-target.bin: %v", readErr)
	}
	if sha256HexBytes(gotBytes) != wantHash {
		t.Fatalf("v2-swap-target.bin hash mismatch")
	}

	st, metricsBody := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/metrics", token, "")
	if st != http.StatusOK {
		t.Fatalf("GET /metrics = %d %s, want 200", st, metricsBody)
	}
	for _, wantMetric := range []string{
		"kakera_download_speed_bytes_per_second",
		`kakera_tasks_by_state{state="completed"} 1`,
		"kakera_disk_writes_total",
		"kakera_disk_write_latency_seconds_bucket",
		"kakera_disk_buffer_limit_bytes",
		"kakera_goroutines",
	} {
		if !strings.Contains(metricsBody, wantMetric) {
			t.Errorf("/metrics missing expected metric %q:\n%s", wantMetric, metricsBody)
		}
	}
}

func verifyV2PprofOptInEnabled(t *testing.T, token string) {
	t.Helper()
	root := t.TempDir()
	cfgPath := filepath.Join(root, "pprof.yaml")
	yamlDoc := "api:\n  enabled: true\n  enable_metrics: true\n  enable_pprof: true\n"
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write pprof.yaml: %v", err)
	}
	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", filepath.Join(root, "dl"),
		"--state-dir", filepath.Join(root, "state"),
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
		"--rpc-secret", token,
	}
	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		unauthSt, _ := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/debug/pprof/", "", "")
		if unauthSt != http.StatusUnauthorized {
			t.Fatalf("unauthenticated opt-in /debug/pprof/ = %d, want 401", unauthSt)
		}
		st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/debug/pprof/", token, "")
		if st != http.StatusOK || !strings.Contains(body, "goroutine") {
			t.Fatalf("authorized opt-in /debug/pprof/ = %d (len=%d), want 200 with goroutine profile link", st, len(body))
		}
	})
}

func TestV2Wire_RateScheduleLiveUpdate(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	root := t.TempDir()
	cfgPath := filepath.Join(root, "schedule.yaml")
	yamlDoc := strings.Join([]string{
		"schedule:",
		"  enabled: true",
		"  default_limit: 5M",
		"  windows:",
		`    - start: "00:00"`,
		`      end: "24:00"`,
		`      limit: "2M"`,
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write schedule.yaml: %v", err)
	}

	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", filepath.Join(root, "dl"),
		"--state-dir", filepath.Join(root, "state"),
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/options", "", "")
		if st != http.StatusOK {
			t.Fatalf("GET /api/v2/options = %d %s, want 200", st, body)
		}
		var opts map[string]any
		if err := jsonv2.Unmarshal([]byte(body), &opts); err != nil {
			t.Fatalf("unmarshal /api/v2/options: %v (%s)", err, body)
		}
		wantBytes := strconv.Itoa(2 << 20)
		if got, _ := opts["max-overall-download-limit"].(string); got != wantBytes {
			t.Fatalf("max-overall-download-limit = %v, want %q (applied by RateScheduleController)", opts["max-overall-download-limit"], wantBytes)
		}
	})
}

func TestV2Wire_HLSWebDAVFTPAndS3EndToEnd(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	seg1 := bytes.Repeat([]byte("HLS-SEG-1-"), 128)
	seg2 := bytes.Repeat([]byte("HLS-SEG-2-"), 128)
	wantHLS := append(append([]byte(nil), seg1...), seg2...)
	wantWebDAV := bytes.Repeat([]byte("WEBDAV-PAYLOAD-"), 192)
	wantFTP := bytes.Repeat([]byte("FTP-PAYLOAD-DATA-"), 192)
	wantS3 := bytes.Repeat([]byte("S3-SIGV4-OBJECT-"), 192)

	var s3GotAuth atomic.Value
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/stream.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n#EXTINF:4.0,\nseg2.ts\n#EXT-X-ENDLIST\n")
		case "/live/seg1.ts":
			http.ServeContent(w, r, "seg1.ts", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(seg1))
		case "/live/seg2.ts":
			http.ServeContent(w, r, "seg2.ts", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(seg2))
		case "/dav/report.bin":
			http.ServeContent(w, r, "report.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(wantWebDAV))
		case "/testbucket/pkg.bin":
			s3GotAuth.Store(r.Header.Get("Authorization"))
			http.ServeContent(w, r, "pkg.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(wantS3))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(httpSrv.Close)

	ftpAddr := startMockFTPServer(t, map[string][]byte{"/ftpfile.bin": wantFTP})

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	cfgPath := filepath.Join(root, "v2-proto.yaml")
	yamlDoc := strings.Join([]string{
		"bt:",
		"  enabled: false",
		"extproto:",
		"  s3:",
		"    endpoint: " + strconv.Quote(httpSrv.URL),
		"    region: us-east-1",
		"    access_key_id: AKIAV2WIRETEST",
		"    secret_access_key: S3WireSecretKey99",
		"    use_path_style: true",
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write v2-proto.yaml: %v", err)
	}

	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", dlDir,
		"--state-dir", stateDir,
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
	}

	webdavURL := strings.Replace(httpSrv.URL, "http://", "webdav://", 1) + "/dav/report.bin"
	cases := []struct {
		name      string
		uri       string
		out       string
		wantProto string
		wantBytes []byte
	}{
		{
			name:      "hls-auto-routed-m3u8",
			uri:       httpSrv.URL + "/live/stream.m3u8",
			out:       "stream.ts",
			wantProto: "hls",
			wantBytes: wantHLS,
		},
		{
			name:      "webdav",
			uri:       webdavURL,
			out:       "report.bin",
			wantProto: "webdav",
			wantBytes: wantWebDAV,
		},
		{
			name:      "ftp",
			uri:       "ftp://" + ftpAddr + "/ftpfile.bin",
			out:       "ftpfile.bin",
			wantProto: "ftp",
			wantBytes: wantFTP,
		},
		{
			name:      "s3-sigv4",
			uri:       "s3://testbucket/pkg.bin",
			out:       "pkg.bin",
			wantProto: "s3",
			wantBytes: wantS3,
		},
	}

	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

		for _, tc := range cases {
			bodyReq := `{"uris":[` + strconv.Quote(tc.uri) + `],"out":` + strconv.Quote(tc.out) + `}`
			st, respBody := doV2HTTP(t, client, http.MethodPost, "http://"+addr+"/api/v2/tasks", "", bodyReq)
			if st != http.StatusCreated {
				t.Fatalf("%s POST /api/v2/tasks = %d %s, want 201", tc.name, st, respBody)
			}
			var dto api.TaskDTO
			if err := jsonv2.Unmarshal([]byte(respBody), &dto); err != nil {
				t.Fatalf("%s unmarshal TaskDTO: %v (%s)", tc.name, err, respBody)
			}
			if dto.Protocol != tc.wantProto {
				t.Fatalf("%s protocol = %q, want %q", tc.name, dto.Protocol, tc.wantProto)
			}
			waitV2TaskState(t, client, addr, "", dto.GID, "completed")
		}
	})

	for _, tc := range cases {
		got, err := os.ReadFile(filepath.Join(dlDir, tc.out))
		if err != nil {
			t.Fatalf("%s read %s: %v", tc.name, tc.out, err)
		}
		if !bytes.Equal(got, tc.wantBytes) {
			t.Fatalf("%s downloaded payload mismatch: got %d bytes, want %d", tc.name, len(got), len(tc.wantBytes))
		}
	}
	if auth, _ := s3GotAuth.Load().(string); !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		t.Fatalf("S3 Authorization header = %q, want AWS4-HMAC-SHA256 signature", auth)
	}
}

func TestV2Wire_CLIClientSubcommandsAndTUI(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const token = "CLISubcmdToken-55"
	payload := bytes.Repeat([]byte("Kakera-cli-subcmd-payload-"), 256)
	wantHash := sha256HexBytes(payload)

	slowGate := make(chan struct{})
	t.Cleanup(func() { close(slowGate) })

	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow.bin":
			serveSlowRangeBlocked(w, r, payload, slowGate)
		case "/fast.bin":
			http.ServeContent(w, r, "fast.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fileSrv.Close)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")

	serveArgs := []string{
		"serve",
		"--dir", dlDir,
		"--state-dir", stateDir,
		"--rpc-listen-addr", "127.0.0.1",
		"--rpc-listen-port", "0",
		"--rpc-secret", token,
	}

	runServeTestSession(t, serveArgs, staticEnv{}, func(addr string) {
		verifyCLIClientSubcommandsAndTUI(t, addr, token, fileSrv.URL)
	})

	got, err := os.ReadFile(filepath.Join(dlDir, "cli-test.bin"))
	if err != nil {
		t.Fatalf("read cli-test.bin: %v", err)
	}
	if sha256HexBytes(got) != wantHash {
		t.Fatalf("cli-test.bin SHA-256 mismatch")
	}
}

func verifyCLIClientSubcommandsAndTUI(t *testing.T, addr, token, fileSrvURL string) {
	t.Helper()
	env := staticEnv{
		"KAKERA_API_URL":    "http://" + addr,
		"KAKERA_RPC_SECRET": token,
	}

	addOut := mustRunClientCmd(t, env, "add", "--json", "--out", "cli-test.bin", "--split", "1", fileSrvURL+"/slow.bin")
	var added api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(addOut), &added); err != nil || len(added.GID) != 16 {
		t.Fatalf("cli add --json failed: err=%v out=%s", err, addOut)
	}

	lsOut := mustRunClientCmd(t, env, "ls", "--json", "--q", "cli-test.bin")
	if !strings.Contains(lsOut, added.GID) {
		t.Fatalf("cli ls --json missing GID %s: %s", added.GID, lsOut)
	}

	statusOut := mustRunClientCmd(t, env, "status", "--color=never", added.GID)
	if !strings.Contains(statusOut, added.GID) || termstyle.StripANSI(statusOut) != statusOut {
		t.Fatalf("cli status --color=never unexpected output: %q", statusOut)
	}

	if pauseOut := mustRunClientCmd(t, env, "pause", "--color=never", added.GID); !strings.Contains(pauseOut, added.GID) {
		t.Fatalf("cli pause unexpected output: %q", pauseOut)
	}
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	waitV2TaskState(t, httpClient, addr, token, added.GID, "paused")

	if swapOut := mustRunClientCmd(t, env, "hotswap", "--json", added.GID, fileSrvURL+"/fast.bin", "--header", "X-CLI: 1"); !strings.Contains(swapOut, added.GID) {
		t.Fatalf("cli hotswap unexpected output: %q", swapOut)
	}
	if resumeOut := mustRunClientCmd(t, env, "resume", "--color=never", added.GID); !strings.Contains(resumeOut, added.GID) {
		t.Fatalf("cli resume unexpected output: %q", resumeOut)
	}
	waitV2TaskState(t, httpClient, addr, token, added.GID, "completed")

	tuiCtx, cancelTUI := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelTUI()
	var tuiOut, tuiErr bytes.Buffer
	tuiCode := runProcessWithContext(
		tuiCtx,
		[]string{"tui", "--color=never", "--refresh", "100ms"},
		strings.NewReader(""),
		&tuiOut,
		&tuiErr,
		env,
		nil,
	)
	if tuiCode != exitCodeOK {
		t.Fatalf("cli tui exit = %d, want 0 (stderr=%s)", tuiCode, tuiErr.String())
	}
	if strings.Contains(tuiErr.String(), token) || strings.Contains(tuiOut.String(), token) {
		t.Fatalf("cli tui leaked token")
	}
}

func newTestRuleProxyStore(t *testing.T, yamlBody string) (*swappableProxyRouter, *ruleProxyStoreAdapter, *stubRuntimeConfigRepo, *configReloader) {
	t.Helper()
	var yamlPtr *string
	if yamlBody != "" {
		yamlPtr = &yamlBody
	}
	h := newTestReloader(t, yamlPtr, nil, nil, nil)
	snap := h.reloader.Snapshot()
	slot := &reloaderSlot{}
	proxy, store, err := wireProxyRouter(&snap.Config, nil, slot)
	if err != nil {
		t.Fatalf("wireProxyRouter: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	h.reloader.mu.Lock()
	h.reloader.proxyWrapper = proxy
	h.reloader.mu.Unlock()
	slot.store(h.reloader)
	adapter, ok := store.(*ruleProxyStoreAdapter)
	if !ok {
		t.Fatalf("wireProxyRouter returned %T, want *ruleProxyStoreAdapter", store)
	}
	return proxy, adapter, h.store, h.reloader
}

func TestV2Adapters_FailClosedAndSwappableProxyRouter(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroProxy swappableProxyRouter
	if zeroProxy.IsValid() {
		t.Fatal("zero swappableProxyRouter must be invalid")
	}
	if _, err := zeroProxy.Route(context.Background(), "https://example.com"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("zero swappableProxyRouter.Route = %v, want ErrRouterClosed", err)
	}
	if err := zeroProxy.Close(); err != nil {
		t.Fatalf("zero swappableProxyRouter.Close = %v, want nil", err)
	}

	var zeroStore ruleProxyStoreAdapter
	if zeroStore.IsValid() {
		t.Fatal("zero ruleProxyStoreAdapter must be invalid")
	}
	if len(zeroStore.ListRules()) != 0 {
		t.Fatal("zero ruleProxyStoreAdapter.ListRules must be empty")
	}
	if err := zeroStore.ReplaceRules(context.Background(), nil); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero ruleProxyStoreAdapter.ReplaceRules = %v, want ErrHandlerClosed", err)
	}

	emptySlot := &reloaderSlot{}
	tmpProxy, err := newSwappableProxyRouter(config.DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("newSwappableProxyRouter: %v", err)
	}
	defer func() { _ = tmpProxy.Close() }()
	unready := newRuleProxyStoreAdapter(tmpProxy, emptySlot)
	if err := unready.ReplaceRules(context.Background(), nil); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("unready ReplaceRules = %v, want ErrHandlerClosed", err)
	}

	proxy, adapter, store, reloader := newTestRuleProxyStore(t, "proxy:\n  all_proxy: \"http://127.0.0.1:8080\"\n")

	tgt, err := proxy.Route(context.Background(), "https://example.com/a")
	if err != nil || tgt.Kind != ports.ProxyKindHTTP {
		t.Fatalf("initial Route = (%+v, %v), want HTTP proxy", tgt, err)
	}

	if err := adapter.ReplaceRules(context.Background(), []api.ProxyRuleDTO{{Kind: "default", Action: "direct"}}); err != nil {
		t.Fatalf("ReplaceRules(direct): %v", err)
	}
	tgt, err = proxy.Route(context.Background(), "https://example.com/a")
	if err != nil || tgt.Kind != ports.ProxyKindDirect {
		t.Fatalf("post-replace Route = (%+v, %v), want direct", tgt, err)
	}
	entries, _ := store.snapshot()
	if _, ok := entries["proxy.rules"]; !ok {
		t.Fatalf("expected proxy.rules persisted in runtime_config, got %+v", entries)
	}

	reloader.Close()
	if err := adapter.ReplaceRules(context.Background(), nil); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("ReplaceRules after reloader.Close = %v, want ErrHandlerClosed", err)
	}
}

func TestV2Adapters_ProxyRulesRedactedRoundTripAndWipeSafety(t *testing.T) {
	defer goleak.VerifyNone(t)

	ruleRouter, adapter, _, _ := newTestRuleProxyStore(t, "")
	ctx := context.Background()

	if err := adapter.ReplaceRules(ctx, []api.ProxyRuleDTO{
		{Kind: "domain_suffix", Pattern: "alpha.example", Action: "proxy", ProxyURL: "http://alice:SuperPass1@127.0.0.1:7890"},
	}); err != nil {
		_ = ruleRouter.Close()
		t.Fatalf("initial ReplaceRules: %v", err)
	}
	t1, err := ruleRouter.Route(ctx, "https://dl.alpha.example/file")
	if err != nil || !t1.Password.EqualString("SuperPass1") {
		_ = ruleRouter.Close()
		t.Fatalf("initial Route = (%+v, %v)", t1, err)
	}
	box1 := t1.Password

	listed := adapter.ListRules()
	if len(listed) != 1 || listed[0].ProxyURL != "http://[REDACTED]@127.0.0.1:7890" {
		_ = ruleRouter.Close()
		t.Fatalf("ListRules = %+v, want redacted URL", listed)
	}

	if err := adapter.ReplaceRules(ctx, []api.ProxyRuleDTO{
		{Kind: "cidr", Pattern: "10.0.0.0/8", Action: "direct"},
		listed[0],
	}); err != nil {
		_ = ruleRouter.Close()
		t.Fatalf("round-trip add/reorder ReplaceRules: %v", err)
	}
	t2, err := ruleRouter.Route(ctx, "https://sub.alpha.example/file")
	if err != nil || !t2.Password.Equal(box1) || !box1.IsValid() || !box1.EqualString("SuperPass1") {
		_ = ruleRouter.Close()
		t.Fatalf("post-reorder Route = (%+v, %v), want exact intact box1", t2, err)
	}

	assertAdapterPartialBuildPreservesBox(t, adapter, box1)

	assertAdapterAmbiguousAndReplacementLifecycle(t, adapter, ruleRouter, box1)
}

func assertAdapterPartialBuildPreservesBox(t *testing.T, adapter *ruleProxyStoreAdapter, box1 secret.Box) {
	t.Helper()
	err := adapter.ReplaceRules(context.Background(), []api.ProxyRuleDTO{
		{Kind: "domain_suffix", Pattern: "alpha.example", Action: "proxy", ProxyURL: "http://[REDACTED]@127.0.0.1:7890"},
		{Kind: "keyword", Pattern: "fresh", Action: "proxy", ProxyURL: "http://tmp:TmpSecret@127.0.0.1:7891"},
		{Kind: "cidr", Pattern: "not-a-cidr", Action: "direct"},
	})
	if !errors.Is(err, api.ErrBadRequest) {
		t.Fatalf("partial-build invalid Rule 2 err = %v, want api.ErrBadRequest", err)
	}
	if !box1.IsValid() || !box1.EqualString("SuperPass1") {
		t.Fatal("partial-build failure wiped reused live box1")
	}

	err = adapter.ReplaceRules(context.Background(), []api.ProxyRuleDTO{
		{Kind: "cidr", Pattern: "bad-cidr", Action: "proxy", ProxyURL: "http://[REDACTED]@127.0.0.1:7890"},
	})
	if !errors.Is(err, api.ErrBadRequest) {
		t.Fatalf("reused action + bad pattern err = %v, want api.ErrBadRequest", err)
	}
	if !box1.IsValid() || !box1.EqualString("SuperPass1") {
		t.Fatal("constructSysProxyRule failure wiped reused live box1")
	}

	err = adapter.ReplaceRules(context.Background(), []api.ProxyRuleDTO{
		{Kind: "domain_suffix", Pattern: "alpha.example", Action: "proxy", ProxyURL: "http://[REDACTED]@127.0.0.1:9999"},
	})
	if !errors.Is(err, api.ErrBadRequest) {
		t.Fatalf("changed host/port redacted err = %v, want api.ErrBadRequest", err)
	}
	if !box1.IsValid() || !box1.EqualString("SuperPass1") {
		t.Fatal("tampered host/port failure wiped live box1")
	}
	if got := adapter.ListRules(); len(got) != 2 || got[1].Pattern != "alpha.example" {
		t.Fatalf("active rules mutated on failed updates: %+v", got)
	}
}

func assertAdapterAmbiguousAndReplacementLifecycle(t *testing.T, adapter *ruleProxyStoreAdapter, ruleRouter config.ClosableProxyRouter, box1 secret.Box) {
	t.Helper()
	ctx := context.Background()

	if err := adapter.ReplaceRules(ctx, []api.ProxyRuleDTO{
		{Kind: "domain_suffix", Pattern: "alpha.example", Action: "proxy", ProxyURL: "http://[REDACTED]@127.0.0.1:7890"},
		{Kind: "domain_suffix", Pattern: "beta.example", Action: "proxy", ProxyURL: "http://bob:SuperPass2@127.0.0.1:7890"},
	}); err != nil {
		_ = ruleRouter.Close()
		t.Fatalf("install two rules same endpoint: %v", err)
	}
	tBeta, err := ruleRouter.Route(ctx, "https://beta.example/file")
	if err != nil || tBeta.Username != "bob" || !tBeta.Password.EqualString("SuperPass2") {
		_ = ruleRouter.Close()
		t.Fatalf("Route(beta) = (%+v, %v)", tBeta, err)
	}
	box2 := tBeta.Password

	if err := adapter.ReplaceRules(ctx, []api.ProxyRuleDTO{
		{Kind: "domain_suffix", Pattern: "beta.example", Action: "proxy", ProxyURL: "http://[REDACTED]@127.0.0.1:7890"},
		{Kind: "domain_suffix", Pattern: "alpha.example", Action: "proxy", ProxyURL: "http://[REDACTED]@127.0.0.1:7890"},
	}); err != nil {
		_ = ruleRouter.Close()
		t.Fatalf("reorder two ambiguous-endpoint rules: %v", err)
	}
	if tAfterBeta, rErr := ruleRouter.Route(ctx, "https://beta.example/file"); rErr != nil || tAfterBeta.Username != "bob" || !tAfterBeta.Password.Equal(box2) {
		_ = ruleRouter.Close()
		t.Fatalf("post-reorder Route(beta) = (%+v, %v), want bob/box2", tAfterBeta, rErr)
	}
	if tAfterAlpha, rErr := ruleRouter.Route(ctx, "https://alpha.example/file"); rErr != nil || tAfterAlpha.Username != "alice" || !tAfterAlpha.Password.Equal(box1) {
		_ = ruleRouter.Close()
		t.Fatalf("post-reorder Route(alpha) = (%+v, %v), want alice/box1", tAfterAlpha, rErr)
	}

	if err := adapter.ReplaceRules(ctx, []api.ProxyRuleDTO{
		{Kind: "domain_suffix", Pattern: "gamma.example", Action: "proxy", ProxyURL: "http://[REDACTED]@127.0.0.1:7890"},
	}); !errors.Is(err, api.ErrBadRequest) {
		_ = ruleRouter.Close()
		t.Fatalf("ambiguous pattern edit err = %v, want api.ErrBadRequest", err)
	}
	if !box1.IsValid() || !box2.IsValid() {
		_ = ruleRouter.Close()
		t.Fatal("ambiguous error corrupted live secret.Box values")
	}

	if err := adapter.ReplaceRules(ctx, []api.ProxyRuleDTO{
		{Kind: "domain_suffix", Pattern: "alpha.example", Action: "proxy", ProxyURL: "http://carol:NewPass3@127.0.0.1:7890"},
	}); err != nil {
		_ = ruleRouter.Close()
		t.Fatalf("replace with plaintext credentials: %v", err)
	}
	tNew, err := ruleRouter.Route(ctx, "https://alpha.example/file")
	if err != nil || tNew.Username != "carol" || !tNew.Password.EqualString("NewPass3") {
		_ = ruleRouter.Close()
		t.Fatalf("Route after plaintext replace = (%+v, %v)", tNew, err)
	}
	if err := ruleRouter.Close(); err != nil {
		t.Fatalf("ruleRouter.Close: %v", err)
	}
	if _, err := ruleRouter.Route(ctx, "https://alpha.example/file"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("Route after Close = %v, want ErrRouterClosed", err)
	}
}

func TestV2Wire_SFTPMissingKnownHostsFailsClosedAndRollsBack(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	cfgPath := filepath.Join(root, "sftp-missing.yaml")
	yamlDoc := "extproto:\n  sftp:\n    known_hosts_file: " + strconv.Quote(filepath.Join(root, "missing_known_hosts")) + "\n"
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write sftp yaml: %v", err)
	}
	var out, errBuf bytes.Buffer
	code := runProcessWithContext(context.Background(), []string{
		"serve", "--config", cfgPath, "--dir", filepath.Join(root, "dl"), "--state-dir", filepath.Join(root, "state"),
		"--rpc-listen-addr", "127.0.0.1", "--rpc-listen-port", "0",
	}, strings.NewReader(""), &out, &errBuf, staticEnv{}, nil)
	if code != exitCodeError {
		t.Fatalf("exit code = %d, want %d", code, exitCodeError)
	}
	if !strings.Contains(errBuf.String(), "sftp_known_hosts") {
		t.Fatalf("expected sftp_known_hosts error, got %q", errBuf.String())
	}
}

type testCloseFunc func() error

func (f testCloseFunc) Close() error { return f() }

func TestV2Wire_EntryServersBoundedAPIShutdownGracePreservesBudget(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		stackTimeout = 3 * time.Second
		apiGrace     = 50 * time.Millisecond
	)

	stack := newShutdownStack(stackTimeout)
	var (
		order            []string
		rpcCtxErr        error
		rpcRemaining     time.Duration
		engineCtxErr     error
		engineRemaining  time.Duration
		uiClosed         bool
		apiWaitCompleted bool
	)

	stack.Add("sqlite-store", func(ctx context.Context) error {
		order = append(order, "sqlite-store")
		if ctx.Err() != nil {
			t.Errorf("sqlite-store received canceled ctx: %v", ctx.Err())
		}
		return nil
	})
	stack.Add("core-engine", func(ctx context.Context) error {
		order = append(order, "core-engine")
		engineCtxErr = ctx.Err()
		if dl, ok := ctx.Deadline(); ok {
			engineRemaining = time.Until(dl)
		}
		return nil
	})
	stack.Add("entry-servers", func(shutCtx context.Context) error {
		order = append(order, "entry-servers")
		return shutdownEntryServers(
			shutCtx,
			apiGrace,
			func(apiCtx context.Context) error {
				<-apiCtx.Done()
				apiWaitCompleted = true
				return apiCtx.Err()
			},
			func(rpcCtx context.Context) error {
				rpcCtxErr = rpcCtx.Err()
				if dl, ok := rpcCtx.Deadline(); ok {
					rpcRemaining = time.Until(dl)
				}
				return nil
			},
			testCloseFunc(func() error {
				uiClosed = true
				return nil
			}),
		)
	})

	start := time.Now()
	shutErr := stack.Shutdown(context.Background())
	elapsed := time.Since(start)

	if !errors.Is(shutErr, context.DeadlineExceeded) {
		t.Fatalf("Shutdown error = %v, want DeadlineExceeded from stalled apiHandler", shutErr)
	}
	if !apiWaitCompleted || !uiClosed {
		t.Fatalf("apiWaitCompleted=%v uiClosed=%v, want both true", apiWaitCompleted, uiClosed)
	}
	if elapsed >= time.Second {
		t.Fatalf("stalled apiHandler burned %v, want bounded near %v", elapsed, apiGrace)
	}
	if rpcCtxErr != nil || rpcRemaining < time.Second {
		t.Fatalf("rpcServer.Shutdown starved: err=%v remaining=%v (want nil, >= 1s)", rpcCtxErr, rpcRemaining)
	}
	if engineCtxErr != nil || engineRemaining < time.Second {
		t.Fatalf("core-engine starved: err=%v remaining=%v (want nil, >= 1s)", engineCtxErr, engineRemaining)
	}
	if got := strings.Join(order, ","); got != "entry-servers,core-engine,sqlite-store" {
		t.Fatalf("LIFO stage order = %q, want entry-servers,core-engine,sqlite-store", got)
	}

	abortCtx, cancelAbort := context.WithCancel(context.Background())
	cancelAbort()
	abortErr := shutdownEntryServers(abortCtx, 5*time.Second, func(apiCtx context.Context) error {
		<-apiCtx.Done()
		return apiCtx.Err()
	}, nil, nil)
	if !errors.Is(abortErr, context.Canceled) {
		t.Fatalf("pre-canceled shutdownEntryServers = %v, want context.Canceled", abortErr)
	}
}

func serveSlowRangeBlocked(w http.ResponseWriter, r *http.Request, payload []byte, gate <-chan struct{}) {
	total := len(payload)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", `"v2-slow-etag"`)
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusOK)
		return
	}
	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", total-1, total))
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusOK)
	}
	_, _ = w.Write(payload[:min(32, total)])
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	select {
	case <-r.Context().Done():
	case <-gate:
	}
}

func mustRunClientCmd(t *testing.T, env staticEnv, args ...string) string {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := runProcessWithContext(context.Background(), args, strings.NewReader(""), &out, &errBuf, env, nil)
	if code != exitCodeOK {
		t.Fatalf("cli %v exit = %d, want 0 (stdout=%s stderr=%s)", args, code, out.String(), errBuf.String())
	}
	return out.String()
}

func doV2HTTP(t *testing.T, client *http.Client, method, url, token, body string) (int, string) {
	t.Helper()
	var r io.Reader = http.NoBody
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, r)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, url, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s body: %v", method, url, err)
	}
	return resp.StatusCode, string(data)
}

func waitV2TaskState(t *testing.T, client *http.Client, addr, token, gid, wantState string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/tasks/"+gid, token, "")
		if st != http.StatusOK {
			t.Fatalf("GET task %s = %d %s", gid, st, body)
		}
		var dto api.TaskDTO
		if err := jsonv2.Unmarshal([]byte(body), &dto); err != nil {
			t.Fatalf("unmarshal task %s: %v (%s)", gid, err, body)
		}
		if dto.State == wantState {
			return
		}
		if dto.State == "error" && wantState != "error" {
			t.Fatalf("task %s entered error state: code=%d msg=%q", gid, dto.ErrorCode, dto.ErrorMessage)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s to reach state %q", gid, wantState)
}

func readV2SSEStream(ctx context.Context, addr, token string, ready chan<- struct{}, out chan<- string) error {
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/api/v2/events", http.NoBody)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("SSE status = %d", resp.StatusCode)
	}
	close(ready)

	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if evName, ok := strings.CutPrefix(line, "event: "); ok {
			select {
			case out <- strings.TrimSpace(evName):
			case <-ctx.Done():
				return nil
			}
		}
	}
	return sc.Err()
}

func waitV2SSEEvents(t *testing.T, eventsCh <-chan string, want map[string]bool) {
	t.Helper()
	remaining := make(map[string]bool, len(want))
	for k, v := range want {
		remaining[k] = v
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for len(remaining) > 0 {
		select {
		case ev := <-eventsCh:
			delete(remaining, ev)
		case <-timer.C:
			t.Fatalf("timed out waiting for SSE events; remaining=%v", remaining)
		}
	}
}

func startMockFTPServer(t *testing.T, files map[string][]byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock FTP: %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("NewNursery(ftp): %v", err)
	}
	var connMu sync.Mutex
	conns := make(map[net.Conn]struct{})

	t.Cleanup(func() {
		_ = ln.Close()
		connMu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		connMu.Unlock()
		_ = nursery.Close()
	})

	if err := nursery.Go(func(ctx context.Context) error {
		for {
			c, accErr := ln.Accept()
			if accErr != nil {
				return nil
			}
			connMu.Lock()
			conns[c] = struct{}{}
			connMu.Unlock()
			if gErr := nursery.Go(func(context.Context) error {
				defer func() {
					connMu.Lock()
					delete(conns, c)
					connMu.Unlock()
					_ = c.Close()
				}()
				serveMockFTPConn(c, files)
				return nil
			}); gErr != nil {
				_ = c.Close()
			}
		}
	}); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("start mock FTP accept loop: %v", err)
	}
	return ln.Addr().String()
}

type mockFTPSession struct {
	w      *bufio.Writer
	files  map[string][]byte
	dataLn net.Listener
}

func (s *mockFTPSession) writeLine(line string) error {
	if _, err := s.w.WriteString(line + "\r\n"); err != nil {
		return err
	}
	return s.w.Flush()
}

func (s *mockFTPSession) closeData() {
	if s.dataLn != nil {
		_ = s.dataLn.Close()
		s.dataLn = nil
	}
}

func (s *mockFTPSession) openPassive(extended bool) error {
	s.closeData()
	dln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = s.writeLine("425 Cannot open data listener")
		return err
	}
	s.dataLn = dln
	_, portStr, err := net.SplitHostPort(dln.Addr().String())
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return err
	}
	if extended {
		return s.writeLine(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", port))
	}
	return s.writeLine(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", port/256, port%256))
}

func (s *mockFTPSession) handleRETR(arg string) error {
	data, ok := s.files[arg]
	if !ok || s.dataLn == nil {
		return s.writeLine("550 File unavailable")
	}
	if err := s.writeLine("150 Opening binary data connection"); err != nil {
		return err
	}
	dc, accErr := s.dataLn.Accept()
	s.closeData()
	if accErr != nil {
		return s.writeLine("425 Data connection failed")
	}
	_, writeErr := dc.Write(data)
	closeErr := dc.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return s.writeLine("226 Transfer complete")
}

func serveMockFTPConn(c net.Conn, files map[string][]byte) {
	sess := &mockFTPSession{w: bufio.NewWriter(c), files: files}
	defer sess.closeData()
	if err := sess.writeLine("220 Kakera-mock-ftp ready"); err != nil {
		return
	}
	r := bufio.NewReader(c)
	for {
		rawLine, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd, arg, _ := strings.Cut(strings.TrimSpace(rawLine), " ")
		if err := sess.dispatch(strings.ToUpper(cmd), arg); err != nil {
			return
		}
	}
}

func (s *mockFTPSession) dispatch(cmd, arg string) error {
	switch cmd {
	case "USER":
		return s.writeLine("331 User OK")
	case "PASS":
		return s.writeLine("230 Login OK")
	case "TYPE":
		return s.writeLine("200 Type set")
	case "SIZE":
		data, ok := s.files[arg]
		if !ok {
			return s.writeLine("550 Not found")
		}
		return s.writeLine(fmt.Sprintf("213 %d", len(data)))
	case "EPSV":
		return s.openPassive(true)
	case "PASV":
		return s.openPassive(false)
	case "RETR":
		return s.handleRETR(arg)
	case "QUIT":
		_ = s.writeLine("221 Goodbye")
		return io.EOF
	default:
		return s.writeLine("502 Command not implemented")
	}
}
