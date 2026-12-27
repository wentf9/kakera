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

func rtDaemonBaseYAML(secret, extra string) string {
	var b strings.Builder
	b.WriteString("server:\n  listen_addr: 127.0.0.1\n  listen_port: 0\n")
	if secret != "" {
		fmt.Fprintf(&b, "  rpc_secret: %q\n", secret)
	}
	b.WriteString("webui:\n  enabled: true\n")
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

func (d *rtDaemon) apiRequest(method, path, secret string, body []byte) (int, []byte) {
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
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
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
	Config           map[string]map[string]any `json:"config"`
	Sources          map[string]string         `json:"sources"`
	DBOverrides      []string                  `json:"db_overrides"`
	RuntimeOverrides []string                  `json:"runtime_overrides"`
	PendingFields    []string                  `json:"pending_fields"`
	BoundAddr        string                    `json:"bound_addr"`
	ConfigFile       string                    `json:"config_file"`
	HasRPCSecret     bool                      `json:"has_rpc_secret"`
	Tier1Fields      []string                  `json:"tier1_fields"`
	ReadOnlyFields   []string                  `json:"read_only_fields"`
	PrivilegedFields []string                  `json:"privileged_fields"`
}

func (d *rtDaemon) getConfig(secret string) rtConfigSnapshot {
	d.t.Helper()
	code, raw := d.apiRequest(http.MethodGet, "/api/v2/config", secret, nil)
	if code != http.StatusOK {
		d.t.Fatalf("GET /api/v2/config = %d: %s", code, raw)
	}
	var snap rtConfigSnapshot
	if err := jsonv2.Unmarshal(raw, &snap); err != nil {
		d.t.Fatalf("decode GET /api/v2/config: %v (%s)", err, raw)
	}
	return snap
}

func (d *rtDaemon) patchConfig(secret string, patch map[string]any, temporary bool) {
	d.t.Helper()
	payload := map[string]any{"patch": patch}
	if temporary {
		payload["temporary"] = true
	}
	rawReq, err := jsonv2.Marshal(payload)
	if err != nil {
		d.t.Fatalf("marshal PATCH /api/v2/config: %v", err)
	}
	code, raw := d.apiRequest(http.MethodPatch, "/api/v2/config", secret, rawReq)
	if code != http.StatusOK {
		d.t.Fatalf("PATCH /api/v2/config = %d: %s", code, raw)
	}
}

func (d *rtDaemon) versionFeatures(secret string) []string {
	d.t.Helper()
	code, raw := d.apiRequest(http.MethodGet, "/api/v2/version", secret, nil)
	if code != http.StatusOK {
		d.t.Fatalf("GET /api/v2/version = %d: %s", code, raw)
	}
	var v struct {
		Features []string `json:"features"`
	}
	if err := jsonv2.Unmarshal(raw, &v); err != nil {
		d.t.Fatalf("decode /api/v2/version: %v (%s)", err, raw)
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

func loginBuiltInWebUI(t *testing.T, browser *ariaNgBrowserSession, baseURL, secret string) {
	t.Helper()
	browser.navigate(baseURL + "/")
	browser.waitFor(browserStepTimeout, "built-in WebUI booted",
		`Boolean(window.kakera && document.getElementById('rpc-secret') && document.getElementById('btn-save-secret'))`)
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const inp = document.getElementById('rpc-secret');
		inp.value = %q;
		document.getElementById('btn-save-secret').click();
	})()`, secret))
	browser.waitFor(browserStepTimeout, "authenticated WS + SSE transports with API v2",
		`window.kakera.state.wsState === 'authed' && `+
			`window.kakera.state.sseState === 'open' && `+
			`window.kakera.state.capabilities.apiV2 === true`)
	assertNoWebUIAlert(t, browser, "built-in WebUI login")
}

func pageFetch(t *testing.T, browser *ariaNgBrowserSession, method, path, body string) (int, string) {
	t.Helper()
	bodyLit := "null"
	if body != "" {
		bodyLit = fmt.Sprintf("%q", body)
	}
	raw := browser.evalString(fmt.Sprintf(`(async () => {
		const sec = sessionStorage.getItem('kakera_rpc_secret') || '';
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

func TestBuiltInWebUI_RuntimeConfigDaemonHarnessE2E(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)
	bin := buildKakeraBinaryForE2E(t)

	opts := newRTDaemonOptions(t, bin, rtDaemonBaseYAML(rtSmokeSecret, ""))
	daemon := startRTDaemon(t, opts)

	requireRTFeatures(t, "GET /api/v2/version", daemon.versionFeatures(rtSmokeSecret))
	if code, _ := daemon.apiRequest(http.MethodGet, "/api/v2/config", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v2/config = %d, want 401", code)
	}
	snap := daemon.getConfig(rtSmokeSecret)
	if !snap.HasRPCSecret || snap.ConfigFile != opts.configPath || snap.BoundAddr != daemon.addr {
		t.Fatalf("snapshot meta = {has_rpc_secret:%v config_file:%q bound_addr:%q}, want {true %q %q}",
			snap.HasRPCSecret, snap.ConfigFile, snap.BoundAddr, opts.configPath, daemon.addr)
	}
	if got := snap.Config["server"]["rpc_secret"]; got != "[REDACTED]" {
		t.Fatalf("config.server.rpc_secret = %v, want [REDACTED]", got)
	}
	for key, want := range map[string]string{
		"storage.dir":       "cli",
		"server.rpc_secret": "yaml",
		"webui.enabled":     "yaml",
		"log.level":         "default",
	} {
		if got := snap.Sources[key]; got != want {
			t.Fatalf("sources[%q] = %q, want %q", key, got, want)
		}
	}
	if len(snap.Sources) != 129 || len(snap.ReadOnlyFields) != 4 || len(snap.PrivilegedFields) != 24 || len(snap.Tier1Fields) != 25 {
		t.Fatalf("snapshot metadata counts: sources=%d read_only=%d privileged=%d tier1=%d, want 129/4/24/25",
			len(snap.Sources), len(snap.ReadOnlyFields), len(snap.PrivilegedFields), len(snap.Tier1Fields))
	}

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.enableConsoleErrorCapture()
	browser.enableRequestBodyRecording()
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

	code, body := pageFetch(t, browser, http.MethodGet, "/api/v2/version", "")
	if code != http.StatusOK {
		t.Fatalf("page GET /api/v2/version = %d: %s", code, body)
	}
	var ver struct {
		Features []string `json:"features"`
	}
	if err := jsonv2.Unmarshal([]byte(body), &ver); err != nil {
		t.Fatalf("decode page /api/v2/version: %v", err)
	}
	requireRTFeatures(t, "page GET /api/v2/version", ver.Features)
	if code, body = pageFetch(t, browser, http.MethodGet, "/api/v2/config", ""); code != http.StatusOK || !strings.Contains(body, `"has_rpc_secret":true`) {
		t.Fatalf("page GET /api/v2/config = %d: %s", code, body)
	}

	const patchBody = `{"patch":{"log.level":"debug"}}`
	browser.clearRecordedRequests()
	if code, body = pageFetch(t, browser, http.MethodPatch, "/api/v2/config", patchBody); code != http.StatusOK {
		t.Fatalf("page PATCH /api/v2/config = %d: %s", code, body)
	}
	patches := browser.recordedRequestsMatching(http.MethodPatch, "/api/v2/config")
	if len(patches) != 1 || patches[0].PostData != patchBody {
		t.Fatalf("recorded PATCH requests = %+v, want exactly one with body %s", patches, patchBody)
	}
	if snap = daemon.getConfig(rtSmokeSecret); snap.Sources["log.level"] != "db" || snap.Config["log"]["level"] != "debug" {
		t.Fatalf("after PATCH log.level: source=%q value=%v, want db/debug", snap.Sources["log.level"], snap.Config["log"]["level"])
	}

	oldAddr := daemon.addr
	daemon = daemon.restart()
	snap = daemon.getConfig(rtSmokeSecret)
	if snap.Sources["log.level"] != "db" || snap.Config["log"]["level"] != "debug" || !slices.Contains(snap.DBOverrides, "log.level") {
		t.Fatalf("after restart log.level: source=%q value=%v db_overrides=%v, want db/debug persisted",
			snap.Sources["log.level"], snap.Config["log"]["level"], snap.DBOverrides)
	}
	if snap.BoundAddr != daemon.addr {
		t.Fatalf("after restart bound_addr = %q, want %q (old %q)", snap.BoundAddr, daemon.addr, oldAddr)
	}
	loginBuiltInWebUI(t, browser, daemon.baseURL(), rtSmokeSecret)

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
		fmt.Sprintf(`Boolean(document.querySelector('[data-rt-key=%q] [data-rt-source=%q]'))`, key, wantSrc))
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
	browser.waitFor(browserStepTimeout, "rt section "+sectionID+" loaded",
		fmt.Sprintf(`Boolean(document.querySelector('[data-rt-section=%q] [data-rt-key]'))`, sectionID))
}

func rtWaitSaveBarHidden(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	browser.waitFor(browserStepTimeout, "rt save bar hidden",
		`(() => { const b = document.querySelector('.rt-save-bar'); return !b || b.classList.contains('hidden'); })()`)
}

func rtClickSave(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	browser.waitFor(browserStepTimeout, "rt save button visible and enabled",
		`(() => { const b = document.querySelector('.rt-save-bar:not(.hidden) [data-rt-action="save"]'); return Boolean(b && !b.disabled); })()`)
	rtClickSelector(browser, `[data-rt-action="save"]`)
}

func rtWaitConfirmDialog(browser *ariaNgBrowserSession) string {
	browser.t.Helper()
	browser.waitFor(browserStepTimeout, "confirm dialog open",
		`Boolean(document.querySelector('#confirm-dialog-mount .modal-dialog'))`)
	return browser.evalString(`(document.querySelector('#confirm-dialog-mount .modal-body') || {}).textContent || ''`)
}

func rtCloseConfirmDialog(browser *ariaNgBrowserSession, confirm bool) {
	browser.t.Helper()
	sel := `#confirm-dialog-mount .modal-footer .btn-secondary`
	if confirm {
		sel = `#confirm-dialog-mount .modal-footer button:last-child`
	}
	rtClickSelector(browser, sel)
	browser.waitFor(browserStepTimeout, "confirm dialog closed",
		`!document.querySelector('#confirm-dialog-mount .modal-dialog')`)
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
	for _, secret := range []string{rtS3Secret, rtProxyPass, rtWebhookSecret, rtWebhookAuthToken} {
		if strings.Contains(raw, secret) {
			t.Fatalf("%s leaked plaintext secret %q in body", label, secret)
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
	loginBuiltInWebUI(t, browser, daemon.baseURL(), curSecret)
	browser.waitFor(browserStepTimeout, "runtime-config capabilities detected",
		`window.kakera.state.capabilities.hasRuntimeConfig === true && window.kakera.state.capabilities.hasConfigReload === true`)

	verifyRTAllSectionsReadonlyStartupAndCustom(t, browser, opts.stateDir)
	verifyRTLogLevelPersistAndReset(t, browser)
	verifyRTScheduleWindows(t, browser, daemon, curSecret)
	verifyRTCLILockTempOverrideAnd409Retry(t, browser, daemon, curSecret, opts.dlDir)
	verifyRTReloadFromConfigFile(t, browser, opts.configPath)
	verifyRTRedactionRoundTrip(t, browser, daemon, curSecret)
	curSecret = verifyRTRPCSecretRotation(t, browser, daemon, curSecret)
	if snap := daemon.getConfig(curSecret); !snap.HasRPCSecret {
		t.Fatalf("expected has_rpc_secret=true after rotation")
	}

	assertNoWebUIAlert(t, browser, "end of runtime-config E2E")
	browser.assertCleanAndOffline()
	browser.close()
	daemon.stop()

	verifyRTS1LockAndResetFilter(t, chromeBin, bin)
}

func verifyRTAllSectionsReadonlyStartupAndCustom(t *testing.T, browser *ariaNgBrowserSession, stateDir string) {
	t.Helper()
	clickTopNavView(browser, "settings")
	browser.waitFor(browserStepTimeout, "rt-log nav visible",
		`Boolean(document.querySelector('[data-settings-section="rt-log"]'))`)

	sections := []string{
		"rt-server", "rt-storage", "rt-log", "rt-proxy", "rt-schedule",
		"rt-network", "rt-bt", "rt-bt-anti-leech", "rt-hooks", "rt-webui-api", "rt-extproto", "rt-compat", "rt-automation", "rt-streaming",
	}
	seenKeys := make(map[string]struct{}, 123)
	for _, sec := range sections {
		rtOpenSection(browser, sec)
		rawKeys := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('[data-rt-key]')).map(e => e.getAttribute('data-rt-key')))`)
		var keys []string
		if err := jsonv2.Unmarshal([]byte(rawKeys), &keys); err != nil {
			t.Fatalf("decode keys for %s: %v", sec, err)
		}
		if len(keys) == 0 {
			t.Fatalf("section %s rendered zero [data-rt-key] fields", sec)
		}
		for _, k := range keys {
			seenKeys[k] = struct{}{}
		}
	}
	if len(seenKeys) != 124 {
		t.Fatalf("total distinct rt-* fields rendered = %d, want 124", len(seenKeys))
	}

	if !browser.evalBool(`(() => { const el = document.querySelector('[data-settings-section="readonly"]'); return !el || el.classList.contains('hidden'); })()`) {
		t.Fatalf("readonly nav item should be hidden when runtime-config is active")
	}

	reloadAtHash(browser, "/#settings/readonly")
	browser.waitFor(browserStepTimeout, "readonly migration guide rendered",
		`window.__preReload === undefined && Boolean(document.querySelector('[data-rt-readonly-guide="true"]'))`)
	if got := int(browser.evalAny(`document.querySelectorAll('[data-rt-readonly-map]').length`).(float64)); got != 8 {
		t.Fatalf("readonly migration guide rows = %d, want 8", got)
	}
	rtClickSelector(browser, `[data-rt-readonly-jump="rt-log"]`)
	browser.waitFor(browserStepTimeout, "jumped from readonly guide to rt-log",
		`Boolean(document.querySelector('[data-rt-section="rt-log"]'))`)

	clickSettingsSection(browser, "startup")
	browser.waitFor(browserStepTimeout, "startup 4 live items rendered",
		`document.querySelectorAll('.settings-startup-group').length === 1 && document.querySelectorAll('.settings-startup-item[data-startup-key]').length === 4`)
	rawStartup := browser.evalString(`JSON.stringify(Object.fromEntries(
		Array.from(document.querySelectorAll('.settings-startup-item[data-startup-key]')).map(el => [
			el.getAttribute('data-startup-key'),
			{ val: (el.querySelector('.settings-startup-val') || {}).textContent || '', text: el.textContent || '' }
		])
	))`)
	var startup map[string]struct {
		Val  string `json:"val"`
		Text string `json:"text"`
	}
	if err := jsonv2.Unmarshal([]byte(rawStartup), &startup); err != nil {
		t.Fatalf("decode startup items: %v", err)
	}
	wantStartup := map[string]string{
		"storage.state_dir":   stateDir,
		"storage.db_name":     "kakera.db",
		"storage.part_suffix": ".part",
		"storage.auto_resume": "true",
	}
	for key, wantVal := range wantStartup {
		item, ok := startup[key]
		if !ok {
			t.Fatalf("startup missing %s: %+v", key, startup)
		}
		if !strings.Contains(item.Val, wantVal) && !strings.Contains(item.Text, wantVal) {
			t.Fatalf("startup %s = %+v, want live value %q", key, item, wantVal)
		}
		wantBadge := "Restart Required"
		if key == "storage.auto_resume" {
			wantBadge = "Startup Only"
		}
		if !strings.Contains(item.Text, wantBadge) {
			t.Fatalf("startup %s missing badge %q: %q", key, wantBadge, item.Text)
		}
	}

	clickSettingsSection(browser, "custom")
	browser.waitFor(browserStepTimeout, "custom passthrough form rendered",
		`Boolean(document.getElementById('settings-custom-new-key'))`)
	customText := browser.evalString(`(document.querySelector('.settings-custom-list') || {}).textContent || ''`)
	for _, routed := range []string{"disk-cache", "disable-ipv6", "async-dns-server", "on-download-complete"} {
		if strings.Contains(customText, routed) {
			t.Fatalf("routed runtime key %q leaked into Custom Passthrough list", routed)
		}
	}
	_ = browser.evalAny(`(() => {
		const k = document.getElementById('settings-custom-new-key');
		const v = document.getElementById('settings-custom-new-val');
		k.value = 'disk-cache';
		k.dispatchEvent(new Event('input', { bubbles: true }));
		v.value = '16M';
		v.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.settings-custom-add').requestSubmit();
	})()`)
	browser.waitFor(browserStepTimeout, "routed key disk-cache rejected in custom passthrough",
		`!document.querySelector('.settings-custom-add .opt-error').classList.contains('hidden') && document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)
}

func verifyRTLogLevelPersistAndReset(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	rtOpenSection(browser, "rt-log")
	rtWaitSource(browser, "log.level", "yaml")
	rtSetInputValue(browser, `[data-rt-input="log.level"]`, "debug")
	rtClickSave(browser)
	rtWaitSource(browser, "log.level", "db")
	rtWaitSaveBarHidden(browser)

	reloadAtHash(browser, "/#settings/rt-log")
	browser.waitFor(browserStepTimeout, "log.level persisted after reload",
		`window.__preReload === undefined && `+
			`(document.querySelector('[data-rt-input="log.level"]') || {}).value === 'debug' && `+
			`Boolean(document.querySelector('[data-rt-key="log.level"] [data-rt-source="db"]'))`)

	rtClickSelector(browser, `[data-rt-reset="log.level"]`)
	rtWaitSource(browser, "log.level", "yaml")
	if got := browser.evalString(`document.querySelector('[data-rt-input="log.level"]').value`); got != "info" {
		t.Fatalf("log.level after reset = %q, want info", got)
	}
}

func verifyRTScheduleWindows(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, secret string) {
	t.Helper()
	rtOpenSection(browser, "rt-schedule")
	rtClickSelector(browser, `[data-rt-window-add]`)
	browser.waitFor(browserStepTimeout, "schedule window row 0 added",
		`Boolean(document.querySelector('[data-rt-window-row="0"]'))`)
	rtClickSelector(browser, `[data-rt-window-row="0"] [data-rt-window-day="monday"]`)
	rtSetInputValue(browser, `[data-rt-window-start="0"]`, "01:00")
	rtSetInputValue(browser, `[data-rt-window-end="0"]`, "06:00")
	rtSetInputValue(browser, `[data-rt-window-limit="0"]`, "1M")
	rtClickSave(browser)
	rtWaitSource(browser, "schedule.windows", "db")
	rtWaitSaveBarHidden(browser)

	snap := daemon.getConfig(secret)
	if snap.Sources["schedule.windows"] != "db" {
		t.Fatalf("schedule.windows source = %q, want db", snap.Sources["schedule.windows"])
	}
	rawWin, err := jsonv2.Marshal(snap.Config["schedule"]["windows"])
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

func verifyRTCLILockTempOverrideAnd409Retry(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, secret, origDir string) {
	t.Helper()
	tempDir1 := filepath.Join(t.TempDir(), "dl-temp-1")
	tempDir2 := filepath.Join(t.TempDir(), "dl-temp-2")
	for _, d := range []string{tempDir1, tempDir2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	rtOpenSection(browser, "rt-storage")
	rtWaitSource(browser, "storage.dir", "cli")
	if !browser.evalBool(`document.querySelector('[data-rt-input="storage.dir"]').disabled === true`) {
		t.Fatalf("CLI-sourced storage.dir should be disabled by default")
	}
	if !browser.evalBool(`Boolean(document.querySelector('[data-rt-key="storage.dir"] .rt-lock-hint'))`) {
		t.Fatalf("CLI-sourced storage.dir missing .rt-lock-hint")
	}

	rtClickSelector(browser, `[data-rt-action="temporary"]`)
	browser.waitFor(browserStepTimeout, "storage.dir unlocked under temporary mode",
		`document.querySelector('[data-rt-action="temporary"]').checked === true && document.querySelector('[data-rt-input="storage.dir"]').disabled === false`)
	rtSetInputValue(browser, `[data-rt-input="storage.dir"]`, tempDir1)
	rtClickSave(browser)
	rtWaitSource(browser, "storage.dir", "runtime")
	rtWaitSaveBarHidden(browser)
	browser.waitFor(browserStepTimeout, "temporary mode auto-reset to unchecked",
		`document.querySelector('[data-rt-action="temporary"]').checked === false`)

	rtSetInputValue(browser, `[data-rt-input="storage.dir"]`, tempDir2)
	rtClickSave(browser)
	browser.waitFor(browserStepTimeout, "409 error banner and retry button",
		`Boolean(document.querySelector('.rt-error-banner') && document.querySelector('[data-rt-action="retry-409"]'))`)
	rtClickSelector(browser, `[data-rt-action="retry-409"]`)
	bodyText := rtWaitConfirmDialog(browser)
	if !strings.Contains(bodyText, "storage.dir") {
		t.Fatalf("409 retry confirm body = %q, want storage.dir listed", bodyText)
	}
	rtCloseConfirmDialog(browser, true)
	rtWaitSaveBarHidden(browser)
	browser.waitFor(browserStepTimeout, "409 retry succeeded and cleared banner",
		`!document.querySelector('.rt-error-banner') && Boolean(document.querySelector('[data-rt-key="storage.dir"] [data-rt-source="runtime"]'))`)
	if got := daemon.getConfig(secret).Config["storage"]["dir"]; got != tempDir2 {
		t.Fatalf("storage.dir after 409 retry = %v, want %q", got, tempDir2)
	}

	rtClickSelector(browser, `[data-rt-reset="storage.dir"]`)
	rtWaitSource(browser, "storage.dir", "cli")
	browser.waitFor(browserStepTimeout, "storage.dir re-disabled after reset",
		fmt.Sprintf(`document.querySelector('[data-rt-input="storage.dir"]').disabled === true && document.querySelector('[data-rt-input="storage.dir"]').value === %q`, origDir))
}

func verifyRTReloadFromConfigFile(t *testing.T, browser *ariaNgBrowserSession, configPath string) {
	t.Helper()
	writeRTDaemonFile(t, configPath, rtDaemonBaseYAML(rtSmokeSecret, rtFullE2EExtraYAML("json")))
	rtOpenSection(browser, "rt-log")
	rtClickSelector(browser, `[data-rt-action="reload"]`)
	browser.waitFor(browserStepTimeout, "log.format reloaded to json from YAML",
		`(document.querySelector('[data-rt-input="log.format"]') || {}).value === 'json' && Boolean(document.querySelector('[data-rt-key="log.format"] [data-rt-source="yaml"]'))`)
	if toast := browser.evalString(`(document.getElementById('toast-container') || {}).textContent || ''`); !strings.Contains(toast, "log.format") {
		t.Fatalf("reload toast = %q, want log.format mentioned", toast)
	}
}

func verifyRTRedactionRoundTrip(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, secret string) {
	t.Helper()
	rtOpenSection(browser, "rt-extproto")
	if !browser.evalBool(`Boolean(document.querySelector('[data-rt-subgroup="s3"]') && document.querySelector('[data-rt-subgroup="sftp"]'))`) {
		t.Fatalf("rt-extproto missing s3/sftp subgroups")
	}
	browser.clearRecordedRequests()
	rtSetInputValue(browser, `[data-rt-input="extproto.s3.region"]`, "ap-northeast-1")
	rtClickSave(browser)
	rtWaitSource(browser, "extproto.s3.region", "db")
	rtWaitSaveBarHidden(browser)
	s3Body := rtDecodeSingleRecordedRequest(t, browser, http.MethodPatch, "/api/v2/config")
	rtAssertNoPlaintextSecrets(t, "S3 PATCH", s3Body)
	if strings.Contains(s3Body, "extproto.s3.secret_access_key") || strings.Contains(s3Body, rtRedacted) {
		t.Fatalf("S3 PATCH must omit scalar secret and [REDACTED], got: %s", s3Body)
	}

	rtOpenSection(browser, "rt-proxy")
	browser.clearRecordedRequests()
	rtSetInputValue(browser, `[data-rt-input="proxy.no_proxy"]`, "localhost\n127.0.0.1")
	rtClickSave(browser)
	rtWaitSource(browser, "proxy.no_proxy", "db")
	rtWaitSaveBarHidden(browser)
	proxyBody := rtDecodeSingleRecordedRequest(t, browser, http.MethodPatch, "/api/v2/config")
	rtAssertNoPlaintextSecrets(t, "proxy PATCH", proxyBody)
	if strings.Contains(proxyBody, "proxy.all_proxy") || strings.Contains(proxyBody, rtRedacted) {
		t.Fatalf("proxy PATCH must omit proxy.all_proxy and [REDACTED], got: %s", proxyBody)
	}

	rtOpenSection(browser, "rt-hooks")
	browser.clearRecordedRequests()
	rtSetInputValue(browser, `[data-rt-webhook-timeout="0"]`, "15s")
	rtClickSave(browser)
	rtWaitSource(browser, "hooks.webhooks", "db")
	rtWaitSaveBarHidden(browser)
	whBody := rtDecodeSingleRecordedRequest(t, browser, http.MethodPatch, "/api/v2/config")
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
		t.Fatalf("webhook PATCH secret = %v, want [REDACTED]", whItems[0]["secret"])
	}

	snap := daemon.getConfig(secret)
	s3Map, _ := snap.Config["extproto"]["s3"].(map[string]any)
	if s3Map["secret_access_key"] != rtRedacted {
		t.Fatalf("extproto.s3.secret_access_key = %v, want [REDACTED]", s3Map["secret_access_key"])
	}
	if snap.Config["proxy"]["all_proxy"] != "http://[REDACTED]@127.0.0.1:18080" {
		t.Fatalf("proxy.all_proxy = %v, want redacted URL", snap.Config["proxy"]["all_proxy"])
	}
	rawSnapWH, _ := jsonv2.Marshal(snap.Config["hooks"]["webhooks"])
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

func verifyRTRPCSecretRotation(t *testing.T, browser *ariaNgBrowserSession, daemon *rtDaemon, oldSecret string) string {
	t.Helper()
	_ = browser.evalAny(`(() => {
		window.__rtSessionResetCount = 0;
		window.kakera.bus.on('session:reset', () => { window.__rtSessionResetCount++; });
	})()`)

	rtOpenSection(browser, "rt-server")
	if !browser.evalBool(`Boolean(document.querySelector('.rt-tier1-banner') && document.querySelector('.rt-bound-addr'))`) {
		t.Fatalf("rt-server missing tier1 banner or bound_addr display")
	}
	rtClickSelector(browser, `[data-rt-secret-replace="server.rpc_secret"]`)
	rtSetInputValue(browser, `[data-rt-input="server.rpc_secret"]`, rtRotatedSecret)

	rtClickSave(browser)
	_ = rtWaitConfirmDialog(browser)
	rtCloseConfirmDialog(browser, false)
	if got := browser.evalString(`sessionStorage.getItem('kakera_rpc_secret') || ''`); got != oldSecret {
		t.Fatalf("sessionStorage changed on canceled rotation: got %q, want %q", got, oldSecret)
	}
	if code, _ := daemon.apiRequest(http.MethodGet, "/api/v2/config", oldSecret, nil); code != http.StatusOK {
		t.Fatalf("old secret rejected after canceled rotation: %d", code)
	}

	rtClickSave(browser)
	_ = rtWaitConfirmDialog(browser)
	rtCloseConfirmDialog(browser, true)
	rtWaitSaveBarHidden(browser)
	browser.waitFor(browserStepTimeout, "secret rotated and transports reconnected",
		fmt.Sprintf(`sessionStorage.getItem('kakera_rpc_secret') === %q && `+
			`(document.getElementById('rpc-secret') || {}).value === %q && `+
			`window.kakera.state.wsState === 'authed' && `+
			`window.kakera.state.sseState === 'open' && `+
			`window.kakera.state.capabilities.apiV2 === true && `+
			`document.getElementById('transport-pill').textContent.trim() === 'SSE'`,
			rtRotatedSecret, rtRotatedSecret))

	if code, body := pageFetch(t, browser, http.MethodGet, "/api/v2/config", ""); code != http.StatusOK {
		t.Fatalf("in-page GET /api/v2/config after rotation = %d: %s", code, body)
	}
	if code, _ := daemon.apiRequest(http.MethodGet, "/api/v2/config", oldSecret, nil); code != http.StatusUnauthorized {
		t.Fatalf("old secret after rotation = %d, want 401", code)
	}
	if resets := int(browser.evalAny(`window.__rtSessionResetCount`).(float64)); resets != 0 {
		t.Fatalf("session:reset fired %d time(s) during secret rotation, want 0", resets)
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
	if snap.HasRPCSecret || !slices.Contains(snap.DBOverrides, "log.file") || !slices.Contains(snap.DBOverrides, "log.level") {
		t.Fatalf("S1 restart snapshot unexpected: has_secret=%v db_overrides=%v", snap.HasRPCSecret, snap.DBOverrides)
	}

	s1Browser := startAriaNgBrowser(t, chromeBin)
	defer s1Browser.close()
	s1Browser.enableConsoleErrorCapture()
	s1Browser.enableRequestBodyRecording()
	s1Browser.navigate(s1Daemon.baseURL() + "/#settings/rt-log")
	s1Browser.waitFor(browserStepTimeout, "unauthenticated rt-log loaded",
		`window.kakera && window.kakera.state.capabilities.hasRuntimeConfig === true && Boolean(document.querySelector('[data-rt-section="rt-log"]'))`)

	assertAllPrivilegedFieldsLocked(t, s1Browser, snap.PrivilegedFields)

	rtOpenSection(s1Browser, "rt-log")
	rtWaitSource(s1Browser, "log.file", "db")
	rtWaitSource(s1Browser, "log.level", "db")
	if s1Browser.evalBool(`Boolean(document.querySelector('[data-rt-reset="log.file"]'))`) {
		t.Fatalf("S1-locked log.file must not render a per-field Reset button")
	}
	s1Browser.clearRecordedRequests()
	rtClickSelector(s1Browser, `[data-rt-reset-section="rt-log"]`)
	rtWaitSource(s1Browser, "log.level", "yaml")
	if got := s1Browser.evalString(`document.querySelector('[data-rt-input="log.level"]').value`); got != "info" {
		t.Fatalf("log.level after section reset = %q, want info", got)
	}
	resetBody := rtDecodeSingleRecordedRequest(t, s1Browser, http.MethodPost, "/api/v2/config/reset")
	var resetReq struct {
		Keys []string `json:"keys"`
	}
	if err := jsonv2.Unmarshal([]byte(resetBody), &resetReq); err != nil {
		t.Fatalf("decode reset request: %v (%s)", err, resetBody)
	}
	if slices.Contains(resetReq.Keys, "log.file") || !slices.Contains(resetReq.Keys, "log.level") {
		t.Fatalf("rt-log section reset keys = %v, want log.level and NOT log.file", resetReq.Keys)
	}
	after := s1Daemon.getConfig("")
	if !slices.Contains(after.DBOverrides, "log.file") || slices.Contains(after.DBOverrides, "log.level") {
		t.Fatalf("after S1 reset db_overrides = %v, want log.file kept and log.level cleared", after.DBOverrides)
	}
	s1Browser.assertCleanAndOffline()
}

func assertAllPrivilegedFieldsLocked(t *testing.T, browser *ariaNgBrowserSession, privileged []string) {
	t.Helper()
	privSet := make(map[string]bool, len(privileged))
	for _, k := range privileged {
		privSet[k] = false
	}
	for _, sec := range []string{"rt-server", "rt-log", "rt-network", "rt-hooks", "rt-webui-api", "rt-extproto", "rt-compat", "rt-automation"} {
		rtOpenSection(browser, sec)
		for k, done := range privSet {
			if done || !browser.evalBool(fmt.Sprintf(`Boolean(document.querySelector('[data-rt-key=%q]'))`, k)) {
				continue
			}
			locked := browser.evalBool(fmt.Sprintf(`(() => {
				const card = document.querySelector('[data-rt-key=%q]');
				if (!card || !card.querySelector('.rt-lock-hint')) return false;
				const ctrls = card.querySelectorAll('input, select, textarea, [data-rt-secret-replace], [data-rt-secret-clear], [data-rt-watch-dir-add]');
				return ctrls.length > 0 && Array.from(ctrls).every(c => c.disabled);
			})()`, k))
			if !locked {
				t.Fatalf("privileged field %q in %s is not locked/hinted when has_rpc_secret=false", k, sec)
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
