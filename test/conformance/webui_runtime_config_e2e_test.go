//go:build e2e

package conformance

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/internal/entry/api"
	"go.uber.org/goleak"
)

const (
	rtDaemonBinEnv       = "KAKERA_E2E_KAKERA_BIN"
	rtDaemonBuildTimeout = 5 * time.Minute
	rtDaemonBootTimeout  = 30 * time.Second
	rtDaemonStopTimeout  = 20 * time.Second
	rtDaemonHTTPTimeout  = 10 * time.Second
	rtSmokeSecret        = "rt-e2e-secret-alpha"
	rtRotatedSecret      = "rt-e2e-secret-beta"
	rtS3Secret           = "s3-top-secret-e2e"
	rtProxyPass          = "proxy-pass-e2e"
	rtWebhookSecret      = "wh-top-secret-e2e"
	rtWebhookAuthToken   = "Bearer wh-auth-token-e2e"
	rtWebhookURL         = "http://127.0.0.1:19999/hook"
	rtRedacted           = "[REDACTED]"
)

func buildKakeraBinaryForE2E(t *testing.T) string {
	t.Helper()
	if prebuilt := strings.TrimSpace(os.Getenv(rtDaemonBinEnv)); prebuilt != "" {
		if _, err := os.Stat(prebuilt); err != nil {
			t.Fatalf("%s=%q: %v", rtDaemonBinEnv, prebuilt, err)
		}
		return prebuilt
	}
	name := "kakera"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), name)
	ctx, cancel := context.WithTimeout(context.Background(), rtDaemonBuildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", binPath, "github.com/wentf9/kakera/cmd/kakera")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/kakera: %v\n%s", err, out)
	}
	return binPath
}

func writeRTDaemonFile(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename %s -> %s: %v", tmp, path, err)
	}
}

func rtDaemonBaseYAML(secretStr, extra string) string {
	var b strings.Builder
	b.WriteString("server:\n  listen_addr: 127.0.0.1\n  listen_port: 0\n")
	if secretStr != "" {
		fmt.Fprintf(&b, "  secret: %q\n", secretStr)
	}
	b.WriteString("webui:\n  enabled: true\n")
	b.WriteString("compat:\n  aria2:\n    enabled: false\n")
	b.WriteString("bt:\n  listen_port: 0\n  enable_dht: false\n  enable_pex: false\n  enable_lpd: false\n  enable_port_forwarding: false\n")
	b.WriteString(extra)
	return b.String()
}

type rtDaemonOptions struct {
	binaryPath string
	configPath string
	stateDir   string
	dlDir      string
	workDir    string
	extraArgs  []string
}

type rtDaemon struct {
	t       *testing.T
	opts    rtDaemonOptions
	cmd     *exec.Cmd
	addr    string
	nursery *conc.Nursery
	waitCh  chan error
	tr      *http.Transport
	client  *http.Client

	stderrMu  sync.Mutex
	stderrBuf bytes.Buffer
	stopped   atomic.Bool
}

func newRTDaemonOptions(t *testing.T, bin, yamlBody string) rtDaemonOptions {
	t.Helper()
	root := t.TempDir()
	opts := rtDaemonOptions{
		binaryPath: bin,
		configPath: filepath.Join(root, "kakera.yaml"),
		stateDir:   filepath.Join(root, "state"),
		dlDir:      filepath.Join(root, "downloads"),
		workDir:    filepath.Join(root, "work"),
	}
	for _, dir := range []string{opts.stateDir, opts.dlDir, opts.workDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	writeRTDaemonFile(t, opts.configPath, yamlBody)
	return opts
}

func rtDaemonEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), "KAKERA_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func startRTDaemon(t *testing.T, opts rtDaemonOptions) *rtDaemon {
	t.Helper()
	if opts.binaryPath == "" || opts.configPath == "" || opts.stateDir == "" || opts.workDir == "" {
		t.Fatalf("startRTDaemon requires binaryPath, configPath, stateDir, and workDir (got %+v)", opts)
	}
	args := []string{"serve", "--config", opts.configPath, "--state-dir", opts.stateDir}
	if opts.dlDir != "" {
		args = append(args, "--dir", opts.dlDir)
	}
	args = append(args, opts.extraArgs...)

	cmd := exec.Command(opts.binaryPath, args...)
	cmd.Dir = opts.workDir
	cmd.Env = rtDaemonEnv()
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("daemon stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", opts.binaryPath, err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("conc.NewNursery: %v", err)
	}
	tr := &http.Transport{}
	d := &rtDaemon{
		t:       t,
		opts:    opts,
		cmd:     cmd,
		nursery: nursery,
		waitCh:  make(chan error, 1),
		tr:      tr,
		client:  &http.Client{Transport: tr, Timeout: rtDaemonHTTPTimeout},
	}
	t.Cleanup(d.cleanup)
	startOK := false
	defer func() {
		if !startOK {
			d.cleanup()
		}
	}()

	readyCh := make(chan string, 1)
	scanDone := make(chan struct{})
	if err := nursery.Go(func(context.Context) error {
		defer close(scanDone)
		d.scanStderr(stderrPipe, readyCh)
		return nil
	}); err != nil {
		t.Fatalf("launch daemon stderr reader: %v", err)
	}
	if err := nursery.Go(func(context.Context) error {
		<-scanDone
		d.waitCh <- cmd.Wait()
		return nil
	}); err != nil {
		t.Fatalf("launch daemon waiter: %v", err)
	}

	timer := time.NewTimer(rtDaemonBootTimeout)
	defer timer.Stop()
	select {
	case addr := <-readyCh:
		d.addr = addr
	case waitErr := <-d.waitCh:
		d.stopped.Store(true)
		d.releaseResources()
		t.Fatalf("kakera exited before listening (err=%v)\nstderr:\n%s", waitErr, d.stderr())
	case <-timer.C:
		t.Fatalf("timed out waiting for kakera listening log\nstderr:\n%s", d.stderr())
	}
	d.waitHealthz()
	startOK = true
	return d
}

func (d *rtDaemon) scanStderr(r io.Reader, readyCh chan<- string) {
	textAddrRe := regexp.MustCompile(`\baddr=("?)([^\s"]+)`)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	sent := false
	for sc.Scan() {
		line := sc.Text()
		d.stderrMu.Lock()
		d.stderrBuf.WriteString(line)
		d.stderrBuf.WriteByte('\n')
		d.stderrMu.Unlock()
		if sent {
			continue
		}
		if addr := parseRTListeningAddr(line, textAddrRe); addr != "" {
			sent = true
			readyCh <- addr
		}
	}
	_, _ = io.Copy(io.Discard, r)
}

func parseRTListeningAddr(line string, textAddrRe *regexp.Regexp) string {
	if !strings.Contains(line, "kakera listening") {
		return ""
	}
	if strings.HasPrefix(strings.TrimSpace(line), "{") {
		var rec struct {
			Msg  string `json:"msg"`
			Addr string `json:"addr"`
		}
		if err := jsonv2.Unmarshal([]byte(line), &rec); err != nil || rec.Msg != "kakera listening" {
			return ""
		}
		return rec.Addr
	}
	if m := textAddrRe.FindStringSubmatch(line); len(m) == 3 {
		return m[2]
	}
	return ""
}

func (d *rtDaemon) stderr() string {
	d.stderrMu.Lock()
	defer d.stderrMu.Unlock()
	return d.stderrBuf.String()
}

func (d *rtDaemon) baseURL() string {
	return "http://" + d.addr
}

func (d *rtDaemon) waitHealthz() {
	d.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, d.baseURL()+"/healthz", http.NoBody)
		if err != nil {
			d.t.Fatalf("new /healthz request: %v", err)
		}
		if resp, doErr := d.client.Do(req); doErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			d.t.Fatalf("/healthz on %s never returned 200\nstderr:\n%s", d.addr, d.stderr())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (d *rtDaemon) apiRequest(method, path, sec string, body []byte) (int, []byte) {
	d.t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, d.baseURL()+path, rd)
	if err != nil {
		d.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sec != "" {
		req.Header.Set("Authorization", "Bearer "+sec)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		d.t.Fatalf("%s %s: %v\nstderr:\n%s", method, path, err, d.stderr())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		d.t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw
}

type rtConfigSnapshot struct {
	Values           map[string]map[string]any `json:"values"`
	Sources          map[string]string         `json:"sources"`
	Schema           api.ConfigSchemaDTO       `json:"schema"`
	DBOverrides      []string                  `json:"db_overrides"`
	RuntimeOverrides []string                  `json:"runtime_overrides"`
	PendingFields    []string                  `json:"pending_fields"`
	BoundAddr        string                    `json:"bound_addr"`
	ConfigFile       string                    `json:"config_file"`
	HasSecret        bool                      `json:"has_secret"`
}

func (s rtConfigSnapshot) schemaMetadataCounts() (readOnly, startupOnly, privileged, tier1 int) {
	for _, f := range s.Schema.Fields {
		if f.ReadOnly {
			readOnly++
		}
		if f.StartupOnly {
			startupOnly++
		}
		if f.Privileged {
			privileged++
		}
		if f.Tier == "tier1" {
			tier1++
		}
	}
	return readOnly, startupOnly, privileged, tier1
}

func (s rtConfigSnapshot) privilegedFields() []string {
	out := make([]string, 0, 27)
	for _, f := range s.Schema.Fields {
		if f.Privileged {
			out = append(out, f.Key)
		}
	}
	return out
}

func (d *rtDaemon) getConfig(sec string) rtConfigSnapshot {
	d.t.Helper()
	code, raw := d.apiRequest(http.MethodGet, "/kakera/api/v1/config", sec, nil)
	if code != http.StatusOK {
		d.t.Fatalf("GET /kakera/api/v1/config = %d: %s", code, raw)
	}
	var snap rtConfigSnapshot
	if err := jsonv2.Unmarshal(raw, &snap); err != nil {
		d.t.Fatalf("decode GET /kakera/api/v1/config: %v (%s)", err, raw)
	}
	return snap
}

func (d *rtDaemon) patchConfig(sec string, patch map[string]any, temporary bool) {
	d.t.Helper()
	payload := map[string]any{"patch": patch}
	if temporary {
		payload["temporary"] = true
	}
	rawReq, err := jsonv2.Marshal(payload)
	if err != nil {
		d.t.Fatalf("marshal PATCH /kakera/api/v1/config: %v", err)
	}
	code, raw := d.apiRequest(http.MethodPatch, "/kakera/api/v1/config", sec, rawReq)
	if code != http.StatusOK {
		d.t.Fatalf("PATCH /kakera/api/v1/config = %d: %s", code, raw)
	}
}

func (d *rtDaemon) versionFeatures(sec string) []string {
	d.t.Helper()
	code, raw := d.apiRequest(http.MethodGet, "/kakera/api/v1/version", sec, nil)
	if code != http.StatusOK {
		d.t.Fatalf("GET /kakera/api/v1/version = %d: %s", code, raw)
	}
	var v struct {
		Features []string `json:"features"`
	}
	if err := jsonv2.Unmarshal(raw, &v); err != nil {
		d.t.Fatalf("decode /kakera/api/v1/version: %v (%s)", err, raw)
	}
	return v.Features
}

func (d *rtDaemon) stop() {
	d.t.Helper()
	if d.stopped.Swap(true) {
		return
	}
	killedOnWindows := false
	if runtime.GOOS == "windows" {
		_ = d.cmd.Process.Kill()
		killedOnWindows = true
	} else if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = d.cmd.Process.Kill()
	}
	timer := time.NewTimer(rtDaemonStopTimeout)
	defer timer.Stop()
	select {
	case err := <-d.waitCh:
		d.releaseResources()
		if err != nil && !killedOnWindows {
			d.t.Fatalf("kakera graceful stop exited with %v\nstderr:\n%s", err, d.stderr())
		}
	case <-timer.C:
		_ = d.cmd.Process.Kill()
		<-d.waitCh
		d.releaseResources()
		d.t.Fatalf("kakera did not stop within %v\nstderr:\n%s", rtDaemonStopTimeout, d.stderr())
	}
}

func (d *rtDaemon) restart() *rtDaemon {
	d.t.Helper()
	d.stop()
	return startRTDaemon(d.t, d.opts)
}

func (d *rtDaemon) cleanup() {
	if d.stopped.Swap(true) {
		return
	}
	_ = d.cmd.Process.Kill()
	select {
	case <-d.waitCh:
	case <-time.After(5 * time.Second):
	}
	d.releaseResources()
}

func (d *rtDaemon) releaseResources() {
	if d.tr != nil {
		d.tr.CloseIdleConnections()
	}
	if d.nursery != nil {
		_ = d.nursery.Close()
	}
}

func loginBuiltInWebUI(t *testing.T, browser *ariaNgBrowserSession, baseURL, sec string) {
	t.Helper()
	browser.navigate(baseURL + "/")
	browser.waitFor(browserStepTimeout, "built-in WebUI booted",
		`Boolean(window.kakera && document.getElementById('api-secret') && document.getElementById('btn-save-secret'))`)
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const inp = document.getElementById('api-secret');
		inp.value = %q;
		document.getElementById('btn-save-secret').click();
	})()`, sec))
	browser.waitFor(browserStepTimeout, "authenticated API v1 + SSE transports",
		`window.kakera.state.connected === true && `+
			`window.kakera.state.authRequired === false && `+
			`window.kakera.state.sseState === 'connected' && `+
			`window.kakera.state.capabilities.apiV1 === true && `+
			`!document.getElementById('auth-dialog')`)
	assertNoWebUIAlert(t, browser, "built-in WebUI login")
}

func pageFetch(t *testing.T, browser *ariaNgBrowserSession, method, path, body string) (int, string) {
	t.Helper()
	bodyLit := "null"
	if body != "" {
		bodyLit = fmt.Sprintf("%q", body)
	}
	raw := browser.evalString(fmt.Sprintf(`(async () => {
		const sec = sessionStorage.getItem('kakera_api_secret') || '';
		const init = { method: %q, headers: {} };
		if (sec) init.headers['Authorization'] = 'Bearer ' + sec;
		const body = %s;
		if (body !== null) { init.headers['Content-Type'] = 'application/json'; init.body = body; }
		const resp = await fetch(%q, init);
		return JSON.stringify({ status: resp.status, body: await resp.text() });
	})()`, method, bodyLit, path))
	var res struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	if err := jsonv2.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("decode page fetch %s %s: %v (%s)", method, path, err, raw)
	}
	return res.Status, res.Body
}

func requireRTFeatures(t *testing.T, label string, features []string) {
	t.Helper()
	for _, want := range []string{"runtime-config", "config-reload"} {
		if !slices.Contains(features, want) {
			t.Fatalf("%s features = %v, missing %q", label, features, want)
		}
	}
}

func assertRTDaemonInitialSnapshot(t *testing.T, daemon *rtDaemon, opts rtDaemonOptions) {
	t.Helper()
	// Confirm compat.aria2 is disabled: POST falls through to WebUI (405 Method Not Allowed).
	if code, _ := daemon.apiRequest(http.MethodPost, "/jsonrpc", "", []byte(`{}`)); code != http.StatusMethodNotAllowed {
		t.Fatalf("disabled POST /jsonrpc = %d, want 405 (Aria2 compat unmounted)", code)
	}

	requireRTFeatures(t, "GET /kakera/api/v1/version", daemon.versionFeatures(rtSmokeSecret))
	if code, _ := daemon.apiRequest(http.MethodGet, "/kakera/api/v1/config", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /kakera/api/v1/config = %d, want 401", code)
	}
	snap := daemon.getConfig(rtSmokeSecret)
	if !snap.HasSecret || snap.ConfigFile != opts.configPath || snap.BoundAddr != daemon.addr {
		t.Fatalf("snapshot meta = {has_secret:%v config_file:%q bound_addr:%q}, want {true %q %q}",
			snap.HasSecret, snap.ConfigFile, snap.BoundAddr, opts.configPath, daemon.addr)
	}
	if got := snap.Values["server"]["secret"]; got != rtRedacted {
		t.Fatalf("values.server.secret = %v, want %s", got, rtRedacted)
	}
	for key, want := range map[string]string{
		"storage.dir":   "cli",
		"server.secret": "yaml",
		"webui.enabled": "yaml",
		"log.level":     "default",
	} {
		if got := snap.Sources[key]; got != want {
			t.Fatalf("sources[%q] = %q, want %q", key, got, want)
		}
	}
	roCount, startupCount, privCount, tier1Count := snap.schemaMetadataCounts()
	if snap.Schema.Version != 1 || len(snap.Schema.Sections) != 15 || len(snap.Schema.Fields) != 163 || len(snap.Sources) != 163 {
		t.Fatalf("schema/sources counts: ver=%d sections=%d fields=%d sources=%d, want 1/15/163/163",
			snap.Schema.Version, len(snap.Schema.Sections), len(snap.Schema.Fields), len(snap.Sources))
	}
	if roCount != 4 || startupCount != 1 || privCount != 27 || tier1Count != 28 {
		t.Fatalf("schema metadata counts: read_only=%d startup_only=%d privileged=%d tier1=%d, want 4/1/27/28",
			roCount, startupCount, privCount, tier1Count)
	}
}

func TestBuiltInWebUI_RuntimeConfigDaemonHarnessE2E(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)
	bin := buildKakeraBinaryForE2E(t)

	opts := newRTDaemonOptions(t, bin, rtDaemonBaseYAML(rtSmokeSecret, ""))
	daemon := startRTDaemon(t, opts)
	defer func() {
		if daemon != nil {
			daemon.cleanup()
		}
	}()

	assertRTDaemonInitialSnapshot(t, daemon, opts)

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.enableConsoleErrorCapture()
	browser.enableRequestBodyRecording()
	installWebUICSPCapture(browser)
	loginBuiltInWebUI(t, browser, daemon.baseURL(), rtSmokeSecret)

	_ = browser.evalAny(`console.error('__rt_harness_probe__')`)
	deadline := time.Now().Add(browserStepTimeout)
	for !slices.ContainsFunc(browser.getConsoleErrors(), func(s string) bool { return strings.Contains(s, "__rt_harness_probe__") }) {
		if time.Now().After(deadline) {
			t.Fatalf("console.error probe never captured; got %v", browser.getConsoleErrors())
		}
		time.Sleep(cdpWaitPoll)
	}
	if extra := slices.DeleteFunc(browser.drainConsoleErrors(), func(s string) bool { return strings.Contains(s, "__rt_harness_probe__") }); len(extra) > 0 {
		t.Fatalf("unexpected console errors during login: %v", extra)
	}

	code, body := pageFetch(t, browser, http.MethodGet, "/kakera/api/v1/version", "")
	if code != http.StatusOK {
		t.Fatalf("page GET /kakera/api/v1/version = %d: %s", code, body)
	}
	var ver struct {
		Features []string `json:"features"`
	}
	if err := jsonv2.Unmarshal([]byte(body), &ver); err != nil {
		t.Fatalf("decode page /kakera/api/v1/version: %v", err)
	}
	requireRTFeatures(t, "page GET /kakera/api/v1/version", ver.Features)
	if code, body = pageFetch(t, browser, http.MethodGet, "/kakera/api/v1/config", ""); code != http.StatusOK || !strings.Contains(body, `"has_secret":true`) {
		t.Fatalf("page GET /kakera/api/v1/config = %d: %s", code, body)
	}

	const patchBody = `{"patch":{"log.level":"debug"}}`
	browser.clearRecordedRequests()
	if code, body = pageFetch(t, browser, http.MethodPatch, "/kakera/api/v1/config", patchBody); code != http.StatusOK {
		t.Fatalf("page PATCH /kakera/api/v1/config = %d: %s", code, body)
	}
	patches := browser.recordedRequestsMatching(http.MethodPatch, "/kakera/api/v1/config")
	if len(patches) != 1 || patches[0].PostData != patchBody {
		t.Fatalf("recorded PATCH requests = %+v, want exactly one with body %s", patches, patchBody)
	}
	if snap := daemon.getConfig(rtSmokeSecret); snap.Sources["log.level"] != "db" || snap.Values["log"]["level"] != "debug" {
		t.Fatalf("after PATCH log.level: source=%q value=%v, want db/debug", snap.Sources["log.level"], snap.Values["log"]["level"])
	}

	oldAddr := daemon.addr
	daemon = daemon.restart()
	snap := daemon.getConfig(rtSmokeSecret)
	if snap.Sources["log.level"] != "db" || snap.Values["log"]["level"] != "debug" || !slices.Contains(snap.DBOverrides, "log.level") {
		t.Fatalf("after restart log.level: source=%q value=%v db_overrides=%v, want db/debug persisted",
			snap.Sources["log.level"], snap.Values["log"]["level"], snap.DBOverrides)
	}
	if snap.BoundAddr != daemon.addr {
		t.Fatalf("after restart bound_addr = %q, want %q (old %q)", snap.BoundAddr, daemon.addr, oldAddr)
	}
	loginBuiltInWebUI(t, browser, daemon.baseURL(), rtSmokeSecret)

	assertNoWebUICSPViolations(t, browser)
	browser.assertCleanAndOffline()
	daemon.stop()
}

func rtFullE2EExtraYAML(logFormat string) string {
	var b strings.Builder
	b.WriteString("log:\n  level: info\n")
	if logFormat != "" {
		fmt.Fprintf(&b, "  format: %s\n", logFormat)
	}
	fmt.Fprintf(&b, "proxy:\n  all_proxy: %q\n  no_proxy:\n    - localhost\n",
		"http://proxyuser:"+rtProxyPass+"@127.0.0.1:18080")
	fmt.Fprintf(&b, "extproto:\n  s3:\n    region: us-east-1\n    access_key_id: AKIAE2ETESTKEY\n    secret_access_key: %q\n", rtS3Secret)
	fmt.Fprintf(&b,
		"hooks:\n  webhooks:\n    - url: %q\n      secret: %q\n      headers:\n"+
			"        Authorization: %q\n        X-Custom: keep-me\n      events:\n"+
			"        - on-download-complete\n      timeout: 10s\n      retry_base_wait: 500ms\n",
		rtWebhookURL, rtWebhookSecret, rtWebhookAuthToken)
	return b.String()
}

func rtWaitSource(browser *ariaNgBrowserSession, key, wantSrc string) {
	browser.t.Helper()
	browser.waitFor(browserStepTimeout, fmt.Sprintf("%s source=%s", key, wantSrc),
		fmt.Sprintf(`Boolean(document.querySelector('[data-cfg-key=%q] [data-cfg-source=%q]'))`, key, wantSrc))
}

func rtSetInputValue(browser *ariaNgBrowserSession, selector, value string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const el = document.querySelector(%q);
		if (!el || el.disabled) return false;
		el.value = %q;
		el.dispatchEvent(new Event('input', { bubbles: true }));
		el.dispatchEvent(new Event('change', { bubbles: true }));
		return true;
	})()`, selector, value))
	if !ok {
		browser.t.Fatalf("failed to set enabled input %s = %q", selector, value)
	}
}

func rtClickSelector(browser *ariaNgBrowserSession, selector string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const el = document.querySelector(%q);
		if (!el || el.disabled) return false;
		el.click();
		return true;
	})()`, selector))
	if !ok {
		browser.t.Fatalf("failed to click enabled selector %s", selector)
	}
}

func rtOpenSection(browser *ariaNgBrowserSession, sectionID string) {
	browser.t.Helper()
	clickSettingsSection(browser, sectionID)
	browser.waitFor(browserStepTimeout, "cfg section "+sectionID+" loaded",
		fmt.Sprintf(`Boolean(document.querySelector('[data-cfg-section=%q] [data-cfg-key]'))`, sectionID))
}

func rtWaitSaveBarHidden(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	browser.waitFor(browserStepTimeout, "cfg save bar hidden",
		`(() => { const h = document.querySelector('.settings-save-bar-host'); return !h || h.classList.contains('hidden'); })()`)
}

func rtClickSave(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	browser.waitFor(browserStepTimeout, "cfg save button visible and enabled",
		`(() => { const b = document.querySelector('.settings-save-bar-host:not(.hidden) [data-cfg-action="save"]'); return Boolean(b && !b.disabled); })()`)
	rtClickSelector(browser, `[data-cfg-action="save"]`)
}

func rtWaitConfirmDialog(browser *ariaNgBrowserSession) string {
	browser.t.Helper()
	browser.waitFor(browserStepTimeout, "confirm dialog open",
		`Boolean(document.querySelector('#confirm-dialog-mount .confirm-dialog'))`)
	return browser.evalString(`(document.querySelector('#confirm-dialog-mount .confirm-message') || {}).textContent || ''`)
}

func rtCloseConfirmDialog(browser *ariaNgBrowserSession, confirm bool) {
	browser.t.Helper()
	sel := `#confirm-dialog-mount .confirm-actions button:first-child`
	if confirm {
		sel = `#confirm-dialog-mount .confirm-actions button:last-child`
	}
	rtClickSelector(browser, sel)
	browser.waitFor(browserStepTimeout, "confirm dialog closed",
		`!document.querySelector('#confirm-dialog-mount .confirm-dialog')`)
}

func rtDecodeSingleRecordedRequest(t *testing.T, browser *ariaNgBrowserSession, method, path string) string {
	t.Helper()
	var matched []cdpRecordedRequest
	deadline := time.Now().Add(browserStepTimeout)
	for {
		matched = browser.recordedRequestsMatching(method, path)
		if len(matched) > 0 && (!matched[0].HasPostData || matched[0].PostData != "") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for recorded %s %s; got %+v", method, path, matched)
		}
		time.Sleep(cdpWaitPoll)
	}
	if len(matched) != 1 {
		t.Fatalf("recorded %s %s count = %d, want 1 (%+v)", method, path, len(matched), matched)
	}
	return matched[0].PostData
}

func rtAssertNoPlaintextSecrets(t *testing.T, label, raw string) {
	t.Helper()
	for _, sec := range []string{rtS3Secret, rtProxyPass, rtWebhookSecret, rtWebhookAuthToken} {
		if strings.Contains(raw, sec) {
			t.Fatalf("%s leaked plaintext secret %q in body", label, sec)
		}
	}
}

func TestBuiltInWebUI_RuntimeConfigCompiledDaemonE2E(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)
	bin := buildKakeraBinaryForE2E(t)

	opts := newRTDaemonOptions(t, bin, rtDaemonBaseYAML(rtSmokeSecret, rtFullE2EExtraYAML("")))
	daemon := startRTDaemon(t, opts)
	defer daemon.cleanup()
	curSecret := rtSmokeSecret

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.enableConsoleErrorCapture()
	browser.enableRequestBodyRecording()
	installWebUICSPCapture(browser)
	loginBuiltInWebUI(t, browser, daemon.baseURL(), curSecret)
	browser.waitFor(browserStepTimeout, "runtime-config capabilities detected",
		`window.kakera.state.capabilities.hasRuntimeConfig === true && window.kakera.state.capabilities.hasConfigReload === true`)

	verifyRTAll15SectionsAndReadOnlyFields(t, browser, opts.stateDir)
	verifyRTLogLevelPersistAndReset(t, browser)
	verifyRTScheduleWindows(t, browser, daemon, curSecret)
	verifyRTCLILockTempOverrideAnd409Retry(t, browser, daemon, curSecret, opts.dlDir)
	verifyRTReloadFromConfigFile(t, browser, opts.configPath)
	verifyRTRedactionRoundTrip(t, browser, daemon, curSecret)
	curSecret = verifyRTSecretRotation(t, browser, daemon, curSecret)
	if snap := daemon.getConfig(curSecret); !snap.HasSecret {
		t.Fatalf("expected has_secret=true after rotation")
	}

	assertNoWebUIAlert(t, browser, "end of runtime-config E2E")
	assertNoWebUICSPViolations(t, browser)
	browser.assertCleanAndOffline()
	browser.close()
	daemon.stop()

	verifyRTS1LockAndResetFilter(t, chromeBin, bin)
}

func verifyRTAll15SectionsAndReadOnlyFields(t *testing.T, browser *ariaNgBrowserSession, stateDir string) {
	t.Helper()
	clickTopNavView(browser, "settings")
	browser.waitFor(browserStepTimeout, "cfg-log nav visible",
		`Boolean(document.querySelector('[data-settings-section="cfg-log"]'))`)

	sections := []string{
		"cfg-download", "cfg-storage", "cfg-network", "cfg-proxy", "cfg-bt",
		"cfg-streaming", "cfg-schedule", "cfg-automation", "cfg-hooks", "cfg-extproto",
		"cfg-compat", "cfg-server", "cfg-api", "cfg-webui", "cfg-log",
	}
	seenKeys := make(map[string]struct{}, 163)
	for _, sec := range sections {
		rtOpenSection(browser, sec)
		rawKeys := browser.evalString(
			`JSON.stringify(Array.from(document.querySelectorAll('[data-cfg-key]')).map(e => e.getAttribute('data-cfg-key')))`)
		var keys []string
		if err := jsonv2.Unmarshal([]byte(rawKeys), &keys); err != nil {
			t.Fatalf("decode keys for %s: %v", sec, err)
		}
		if len(keys) == 0 {
			t.Fatalf("section %s rendered zero [data-cfg-key] fields", sec)
		}
		for _, k := range keys {
			seenKeys[k] = struct{}{}
		}
	}
	if len(seenKeys) != 163 {
		t.Fatalf("total distinct cfg-* fields rendered = %d, want 163", len(seenKeys))
	}

	// Verify the 4 read-only storage.* fields render inline inside cfg-storage with disabled inputs and live values.
	rtOpenSection(browser, "cfg-storage")
	wantReadOnly := map[string]string{
		"storage.state_dir":   stateDir,
		"storage.db_name":     "kakera.db",
		"storage.part_suffix": ".part",
		"storage.auto_resume": "true",
	}
	for key, wantVal := range wantReadOnly {
		ok := browser.evalBool(fmt.Sprintf(`(() => {
			const card = document.querySelector('[data-cfg-key=%q]');
			if (!card) return false;
			const inp = card.querySelector('[data-cfg-input=%q]');
			if (!inp || !inp.disabled) return false;
			const val = inp.type === 'checkbox' ? String(inp.checked) : String(inp.value);
			return val === %q;
		})()`, key, key, wantVal))
		if !ok {
			t.Fatalf("read-only field %s in cfg-storage did not render disabled with value %q", key, wantVal)
		}
	}

	// Global search across all 163 schema fields.
	rtSetInputValue(browser, `[data-cfg-search]`, "storage.db_name")
	browser.waitFor(browserStepTimeout, "global search filtered to storage.db_name",
		`document.querySelectorAll('[data-cfg-key]').length === 1 && Boolean(document.querySelector('[data-cfg-key="storage.db_name"]'))`)
	rtClickSelector(browser, `[data-cfg-search-clear]`)
	browser.waitFor(browserStepTimeout, "global search cleared",
		`document.querySelectorAll('[data-cfg-key]').length > 1`)
}

func verifyRTLogLevelPersistAndReset(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	rtOpenSection(browser, "cfg-log")
	rtWaitSource(browser, "log.level", "yaml")
	rtSetInputValue(browser, `[data-cfg-input="log.level"]`, "debug")
	rtClickSave(browser)
	rtWaitSource(browser, "log.level", "db")
	rtWaitSaveBarHidden(browser)

	reloadBuiltInWebUI(browser)
	clickTopNavView(browser, "settings")
	rtOpenSection(browser, "cfg-log")
	browser.waitFor(browserStepTimeout, "log.level persisted after reload",
		`(document.querySelector('[data-cfg-input="log.level"]') || {}).value === 'debug' && `+
			`Boolean(document.querySelector('[data-cfg-key="log.level"] [data-cfg-source="db"]'))`)

	rtClickSelector(browser, `[data-cfg-reset="log.level"]`)
	rtWaitSource(browser, "log.level", "yaml")
	if got := browser.evalString(`document.querySelector('[data-cfg-input="log.level"]').value`); got != "info" {
		t.Fatalf("log.level after reset = %q, want info", got)
	}
}

func verifyRTScheduleWindows(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, sec string) {
	t.Helper()
	rtOpenSection(browser, "cfg-schedule")
	rtClickSelector(browser, `[data-cfg-window-add]`)
	browser.waitFor(browserStepTimeout, "schedule window row 0 added",
		`Boolean(document.querySelector('[data-cfg-window-row="0"]'))`)
	rtClickSelector(browser, `[data-cfg-window-day="0:monday"]`)
	rtSetInputValue(browser, `[data-cfg-window-start="0"]`, "01:00")
	rtSetInputValue(browser, `[data-cfg-window-end="0"]`, "06:00")
	rtSetInputValue(browser, `[data-cfg-window-limit="0"]`, "1M")
	rtClickSave(browser)
	rtWaitSource(browser, "schedule.windows", "db")
	rtWaitSaveBarHidden(browser)

	snap := daemon.getConfig(sec)
	if snap.Sources["schedule.windows"] != "db" {
		t.Fatalf("schedule.windows source = %q, want db", snap.Sources["schedule.windows"])
	}
	rawWin, err := jsonv2.Marshal(snap.Values["schedule"]["windows"])
	if err != nil {
		t.Fatalf("marshal windows: %v", err)
	}
	var wins []struct {
		Days  []string `json:"days"`
		Start string   `json:"start"`
		End   string   `json:"end"`
		Limit string   `json:"limit"`
	}
	if err := jsonv2.Unmarshal(rawWin, &wins); err != nil {
		t.Fatalf("decode windows: %v (%s)", err, rawWin)
	}
	if len(wins) != 1 || !slices.Equal(wins[0].Days, []string{"monday"}) || wins[0].Start != "01:00" || wins[0].End != "06:00" || wins[0].Limit != "1048576" {
		t.Fatalf("schedule.windows = %+v, want [{[monday] 01:00 06:00 1048576}]", wins)
	}
}

func verifyRTCLILockTempOverrideAnd409Retry(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, sec, origDir string) {
	t.Helper()
	tempDir1 := filepath.Join(t.TempDir(), "dl-temp-1")
	tempDir2 := filepath.Join(t.TempDir(), "dl-temp-2")
	for _, d := range []string{tempDir1, tempDir2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	rtOpenSection(browser, "cfg-storage")
	rtWaitSource(browser, "storage.dir", "cli")
	if !browser.evalBool(`document.querySelector('[data-cfg-input="storage.dir"]').disabled === true`) {
		t.Fatalf("CLI-sourced storage.dir should be disabled by default")
	}
	if !browser.evalBool(`Boolean(document.querySelector('[data-cfg-key="storage.dir"] .rt-lock-hint'))`) {
		t.Fatalf("CLI-sourced storage.dir missing .rt-lock-hint")
	}

	rtClickSelector(browser, `[data-cfg-action="temporary"]`)
	browser.waitFor(browserStepTimeout, "storage.dir unlocked under temporary mode",
		`document.querySelector('[data-cfg-action="temporary"]').checked === true && document.querySelector('[data-cfg-input="storage.dir"]').disabled === false`)
	rtSetInputValue(browser, `[data-cfg-input="storage.dir"]`, tempDir1)
	rtClickSave(browser)
	rtWaitSource(browser, "storage.dir", "runtime")
	rtWaitSaveBarHidden(browser)
	browser.waitFor(browserStepTimeout, "temporary mode auto-reset to unchecked",
		`document.querySelector('[data-cfg-action="temporary"]').checked === false`)

	rtSetInputValue(browser, `[data-cfg-input="storage.dir"]`, tempDir2)
	rtClickSave(browser)
	browser.waitFor(browserStepTimeout, "409 error banner and retry button",
		`Boolean(document.querySelector('.rt-error-banner') && document.querySelector('[data-cfg-action="retry-409"]'))`)
	rtClickSelector(browser, `[data-cfg-action="retry-409"]`)
	bodyText := rtWaitConfirmDialog(browser)
	if !strings.Contains(bodyText, "storage.dir") {
		t.Fatalf("409 retry confirm body = %q, want storage.dir listed", bodyText)
	}
	rtCloseConfirmDialog(browser, true)
	rtWaitSaveBarHidden(browser)
	browser.waitFor(browserStepTimeout, "409 retry succeeded and cleared banner",
		`!document.querySelector('.rt-error-banner') && Boolean(document.querySelector('[data-cfg-key="storage.dir"] [data-cfg-source="runtime"]'))`)
	if got := daemon.getConfig(sec).Values["storage"]["dir"]; got != tempDir2 {
		t.Fatalf("storage.dir after 409 retry = %v, want %q", got, tempDir2)
	}

	rtClickSelector(browser, `[data-cfg-reset="storage.dir"]`)
	rtWaitSource(browser, "storage.dir", "cli")
	browser.waitFor(browserStepTimeout, "storage.dir re-disabled after reset",
		fmt.Sprintf(`document.querySelector('[data-cfg-input="storage.dir"]').disabled === true && document.querySelector('[data-cfg-input="storage.dir"]').value === %q`, origDir))
}

func verifyRTReloadFromConfigFile(t *testing.T, browser *ariaNgBrowserSession, configPath string) {
	t.Helper()
	writeRTDaemonFile(t, configPath, rtDaemonBaseYAML(rtSmokeSecret, rtFullE2EExtraYAML("json")))
	rtOpenSection(browser, "cfg-log")
	rtClickSelector(browser, `[data-cfg-action="reload"]`)
	browser.waitFor(browserStepTimeout, "log.format reloaded to json from YAML",
		`(document.querySelector('[data-cfg-input="log.format"]') || {}).value === 'json' && `+
			`Boolean(document.querySelector('[data-cfg-key="log.format"] [data-cfg-source="yaml"]'))`)
	if toast := browser.evalString(`(document.getElementById('toast-container') || {}).textContent || ''`); !strings.Contains(toast, "log.format") {
		t.Fatalf("reload toast = %q, want log.format mentioned", toast)
	}
}

func verifyRTRedactionRoundTrip(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, sec string) {
	t.Helper()
	rtOpenSection(browser, "cfg-extproto")
	if !browser.evalBool(`document.querySelectorAll('[data-cfg-section="cfg-extproto"] fieldset.cfg-subgroup').length >= 2`) {
		t.Fatalf("cfg-extproto missing S3/SFTP subgroups")
	}
	browser.clearRecordedRequests()
	rtSetInputValue(browser, `[data-cfg-input="extproto.s3.region"]`, "ap-northeast-1")
	rtClickSave(browser)
	rtWaitSource(browser, "extproto.s3.region", "db")
	rtWaitSaveBarHidden(browser)
	s3Body := rtDecodeSingleRecordedRequest(t, browser, http.MethodPatch, "/kakera/api/v1/config")
	rtAssertNoPlaintextSecrets(t, "S3 PATCH", s3Body)
	if strings.Contains(s3Body, "extproto.s3.secret_access_key") || strings.Contains(s3Body, rtRedacted) {
		t.Fatalf("S3 PATCH must omit scalar secret and [REDACTED], got: %s", s3Body)
	}

	rtOpenSection(browser, "cfg-proxy")
	browser.clearRecordedRequests()
	rtSetInputValue(browser, `[data-cfg-input="proxy.no_proxy"]`, "localhost\n127.0.0.1")
	rtClickSave(browser)
	rtWaitSource(browser, "proxy.no_proxy", "db")
	rtWaitSaveBarHidden(browser)
	proxyBody := rtDecodeSingleRecordedRequest(t, browser, http.MethodPatch, "/kakera/api/v1/config")
	rtAssertNoPlaintextSecrets(t, "proxy PATCH", proxyBody)
	if strings.Contains(proxyBody, "proxy.all_proxy") || strings.Contains(proxyBody, rtRedacted) {
		t.Fatalf("proxy PATCH must omit proxy.all_proxy and [REDACTED], got: %s", proxyBody)
	}

	rtOpenSection(browser, "cfg-hooks")
	browser.clearRecordedRequests()
	rtSetInputValue(browser, `[data-cfg-webhook-timeout="0"]`, "15s")
	rtClickSave(browser)
	rtWaitSource(browser, "hooks.webhooks", "db")
	rtWaitSaveBarHidden(browser)
	whBody := rtDecodeSingleRecordedRequest(t, browser, http.MethodPatch, "/kakera/api/v1/config")
	rtAssertNoPlaintextSecrets(t, "webhook PATCH", whBody)
	var whReq struct {
		Patch map[string]any `json:"patch"`
	}
	if err := jsonv2.Unmarshal([]byte(whBody), &whReq); err != nil {
		t.Fatalf("decode webhook PATCH: %v", err)
	}
	if len(whReq.Patch) != 1 || whReq.Patch["hooks.webhooks"] == nil {
		t.Fatalf("webhook PATCH keys = %v, want only hooks.webhooks", whReq.Patch)
	}
	rawWH, _ := jsonv2.Marshal(whReq.Patch["hooks.webhooks"])
	var whItems []map[string]any
	if err := jsonv2.Unmarshal(rawWH, &whItems); err != nil || len(whItems) != 1 {
		t.Fatalf("webhook PATCH array = %s, want 1 item", rawWH)
	}
	if _, hasMaxRetries := whItems[0]["max_retries"]; hasMaxRetries {
		t.Fatalf("blank max_retries should be omitted from webhook PATCH: %s", rawWH)
	}
	if whItems[0]["secret"] != rtRedacted {
		t.Fatalf("webhook PATCH secret = %v, want %s", whItems[0]["secret"], rtRedacted)
	}

	snap := daemon.getConfig(sec)
	s3Map, _ := snap.Values["extproto"]["s3"].(map[string]any)
	if s3Map["secret_access_key"] != rtRedacted {
		t.Fatalf("extproto.s3.secret_access_key = %v, want %s", s3Map["secret_access_key"], rtRedacted)
	}
	if snap.Values["proxy"]["all_proxy"] != "http://[REDACTED]@127.0.0.1:18080" {
		t.Fatalf("proxy.all_proxy = %v, want redacted URL", snap.Values["proxy"]["all_proxy"])
	}
	rawSnapWH, _ := jsonv2.Marshal(snap.Values["hooks"]["webhooks"])
	var snapWH []struct {
		Secret  string            `json:"secret"`
		Headers map[string]string `json:"headers"`
		Timeout string            `json:"timeout"`
	}
	if err := jsonv2.Unmarshal(rawSnapWH, &snapWH); err != nil || len(snapWH) != 1 {
		t.Fatalf("snapshot webhooks = %s, want 1 item", rawSnapWH)
	}
	if snapWH[0].Secret != rtRedacted || snapWH[0].Headers["Authorization"] != rtRedacted || snapWH[0].Headers["X-Custom"] != "keep-me" || snapWH[0].Timeout != "15s" {
		t.Fatalf("snapshot webhook after edit = %+v", snapWH[0])
	}
}

func verifyRTSecretRotation(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, oldSecret string) string {
	t.Helper()

	rtOpenSection(browser, "cfg-server")
	rtClickSelector(browser, `[data-cfg-secret-replace="server.secret"]`)
	rtSetInputValue(browser, `[data-cfg-input="server.secret"]`, rtRotatedSecret)

	rtClickSave(browser)
	_ = rtWaitConfirmDialog(browser)
	rtCloseConfirmDialog(browser, false)
	if got := browser.evalString(`sessionStorage.getItem('kakera_api_secret') || ''`); got != oldSecret {
		t.Fatalf("sessionStorage changed on canceled rotation: got %q, want %q", got, oldSecret)
	}
	if code, _ := daemon.apiRequest(http.MethodGet, "/kakera/api/v1/config", oldSecret, nil); code != http.StatusOK {
		t.Fatalf("old secret rejected after canceled rotation: %d", code)
	}

	rtClickSave(browser)
	_ = rtWaitConfirmDialog(browser)
	rtCloseConfirmDialog(browser, true)
	rtWaitSaveBarHidden(browser)
	browser.waitFor(browserStepTimeout, "secret rotated and SSE transport reconnected",
		fmt.Sprintf(`sessionStorage.getItem('kakera_api_secret') === %q && `+
			`(document.getElementById('api-secret') || {}).value === %q && `+
			`window.kakera.state.connected === true && `+
			`window.kakera.state.sseState === 'connected' && `+
			`window.kakera.state.capabilities.apiV1 === true && `+
			`document.getElementById('transport-pill').textContent.trim() === 'SSE'`,
			rtRotatedSecret, rtRotatedSecret))

	if code, body := pageFetch(t, browser, http.MethodGet, "/kakera/api/v1/config", ""); code != http.StatusOK {
		t.Fatalf("in-page GET /kakera/api/v1/config after rotation = %d: %s", code, body)
	}
	if code, _ := daemon.apiRequest(http.MethodGet, "/kakera/api/v1/config", oldSecret, nil); code != http.StatusUnauthorized {
		t.Fatalf("old secret after rotation = %d, want 401", code)
	}
	return rtRotatedSecret
}

func verifyRTS1LockAndResetFilter(t *testing.T, chromeBin, bin string) {
	t.Helper()
	s1Opts := newRTDaemonOptions(t, bin, rtDaemonBaseYAML(rtSmokeSecret, "log:\n  level: info\n"))
	s1Daemon := startRTDaemon(t, s1Opts)
	defer func() {
		if s1Daemon != nil {
			s1Daemon.cleanup()
		}
	}()
	logFile := filepath.Join(t.TempDir(), "s1-e2e.log")
	s1Daemon.patchConfig(rtSmokeSecret, map[string]any{
		"log.file":  logFile,
		"log.level": "debug",
	}, false)
	s1Daemon.stop()

	writeRTDaemonFile(t, s1Opts.configPath, rtDaemonBaseYAML("", "log:\n  level: info\n"))
	s1Daemon = startRTDaemon(t, s1Opts)
	defer s1Daemon.stop()

	snap := s1Daemon.getConfig("")
	if snap.HasSecret || !slices.Contains(snap.DBOverrides, "log.file") || !slices.Contains(snap.DBOverrides, "log.level") {
		t.Fatalf("S1 restart snapshot unexpected: has_secret=%v db_overrides=%v", snap.HasSecret, snap.DBOverrides)
	}

	s1Browser := startAriaNgBrowser(t, chromeBin)
	defer s1Browser.close()
	s1Browser.enableConsoleErrorCapture()
	s1Browser.enableRequestBodyRecording()
	installWebUICSPCapture(s1Browser)
	s1Browser.navigate(s1Daemon.baseURL() + "/")
	s1Browser.waitFor(browserStepTimeout, "unauthenticated WebUI connected",
		`window.kakera && window.kakera.state.connected === true && window.kakera.state.capabilities.hasRuntimeConfig === true`)

	clickTopNavView(s1Browser, "settings")
	s1Browser.waitFor(browserStepTimeout, "settings nav ready",
		`Boolean(document.querySelector('[data-settings-section="cfg-log"]'))`)

	assertAllPrivilegedFieldsLocked(t, s1Browser, snap.privilegedFields())

	rtOpenSection(s1Browser, "cfg-log")
	rtWaitSource(s1Browser, "log.file", "db")
	rtWaitSource(s1Browser, "log.level", "db")
	if s1Browser.evalBool(`Boolean(document.querySelector('[data-cfg-reset="log.file"]'))`) {
		t.Fatalf("S1-locked log.file must not render a per-field Reset button")
	}
	s1Browser.clearRecordedRequests()
	rtClickSelector(s1Browser, `[data-cfg-reset-section="cfg-log"]`)
	rtWaitSource(s1Browser, "log.level", "yaml")
	if got := s1Browser.evalString(`document.querySelector('[data-cfg-input="log.level"]').value`); got != "info" {
		t.Fatalf("log.level after section reset = %q, want info", got)
	}
	resetBody := rtDecodeSingleRecordedRequest(t, s1Browser, http.MethodPost, "/kakera/api/v1/config/reset")
	var resetReq struct {
		Keys []string `json:"keys"`
	}
	if err := jsonv2.Unmarshal([]byte(resetBody), &resetReq); err != nil {
		t.Fatalf("decode reset request: %v (%s)", err, resetBody)
	}
	if slices.Contains(resetReq.Keys, "log.file") || !slices.Contains(resetReq.Keys, "log.level") {
		t.Fatalf("cfg-log section reset keys = %v, want log.level and NOT log.file", resetReq.Keys)
	}
	after := s1Daemon.getConfig("")
	if !slices.Contains(after.DBOverrides, "log.file") || slices.Contains(after.DBOverrides, "log.level") {
		t.Fatalf("after S1 reset db_overrides = %v, want log.file kept and log.level cleared", after.DBOverrides)
	}
	assertNoWebUICSPViolations(t, s1Browser)
	s1Browser.assertCleanAndOffline()
}

func assertAllPrivilegedFieldsLocked(t *testing.T, browser *ariaNgBrowserSession, privileged []string) {
	t.Helper()
	privSet := make(map[string]bool, len(privileged))
	for _, k := range privileged {
		privSet[k] = false
	}
	sections := []string{
		"cfg-server", "cfg-api", "cfg-webui", "cfg-log", "cfg-network",
		"cfg-hooks", "cfg-extproto", "cfg-compat", "cfg-automation",
	}
	for _, sec := range sections {
		rtOpenSection(browser, sec)
		for k, done := range privSet {
			if done || !browser.evalBool(fmt.Sprintf(`Boolean(document.querySelector('[data-cfg-key=%q]'))`, k)) {
				continue
			}
			locked := browser.evalBool(fmt.Sprintf(`(() => {
				const card = document.querySelector('[data-cfg-key=%q]');
				if (!card || !card.querySelector('.rt-lock-hint')) return false;
				const sel = [
					'input', 'select', 'textarea',
					'[data-cfg-secret-replace]', '[data-cfg-secret-clear]',
					'[data-cfg-watch-dir-add]',
					'[data-cfg-relocate-rule-add]', '[data-cfg-relocate-preset]',
					'[data-cfg-relocate-mode]', '[data-cfg-relocate-import-toggle]',
				].join(', ');
				const ctrls = card.querySelectorAll(sel);
				return ctrls.length > 0 && Array.from(ctrls).every(c => c.disabled);
			})()`, k))
			if !locked {
				t.Fatalf("privileged field %q in %s is not locked/hinted when has_secret=false", k, sec)
			}
			privSet[k] = true
		}
	}
	for k, checked := range privSet {
		if !checked {
			t.Fatalf("privileged field %q was not found in any section", k)
		}
	}
}
