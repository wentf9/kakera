//go:build e2e

package conformance

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/wentf9/kakera/core/conc"
)

const (
	cdpBootTimeout = 15 * time.Second
	cdpCallTimeout = 10 * time.Second
	cdpWaitPoll    = 60 * time.Millisecond
)

type cdpReply struct {
	result jsontext.Value
	err    error
}

type cdpTargetInfo struct {
	Type                 string `json:"type"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type cdpEvalEnvelope struct {
	Result struct {
		Type  string `json:"type"`
		Value any    `json:"value"`
	} `json:"result"`
	ExceptionDetails *struct {
		Text      string `json:"text"`
		Exception *struct {
			Description string `json:"description"`
		} `json:"exception"`
	} `json:"exceptionDetails"`
}

type ariaNgBrowserSession struct {
	t          *testing.T
	cmd        *exec.Cmd
	profileDir string
	nursery    *conc.Nursery
	conn       *websocket.Conn
	httpTr     *http.Transport
	httpClient *http.Client

	nextID  atomic.Int64
	writeMu sync.Mutex

	mu            sync.Mutex
	pending       map[int64]chan cdpReply
	exceptions    []string
	requestedURLs []string
	stderrLines   []string
	closed        bool

	captureConsoleErrors bool
	consoleErrors        []string
	recordRequestBodies  bool
	recordedRequests     []cdpRecordedRequest
}

type cdpRecordedRequest struct {
	RequestID   string
	Method      string
	URL         string
	PostData    string
	HasPostData bool
}

type ariaNgSeedOptions struct {
	Protocol     string
	HTTPMethod   string
	RPCHost      string
	RPCPort      string
	RPCInterface string
	Secret       string
}

func findChromeBinary(t *testing.T) string {
	t.Helper()
	if envBin := strings.TrimSpace(os.Getenv("KAKERA_CHROME_BIN")); envBin != "" {
		if path, err := exec.LookPath(envBin); err == nil {
			return path
		}
		if _, err := os.Stat(envBin); err == nil {
			return envBin
		}
		t.Fatalf("KAKERA_CHROME_BIN=%q not found or not executable", envBin)
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	for _, candidate := range osChromeCandidates() {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	if os.Getenv("KAKERA_REQUIRE_CHROME") == "1" {
		t.Fatalf("KAKERA_REQUIRE_CHROME=1 but Chrome/Chromium was not found; set KAKERA_CHROME_BIN")
	}
	t.Skip("chrome/chromium not found; set KAKERA_CHROME_BIN to run real AriaNg browser E2E")
	return ""
}

func osChromeCandidates() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	case "windows":
		localApp := os.Getenv("LOCALAPPDATA")
		var list []string
		if localApp != "" {
			list = append(list, filepath.Join(localApp, "Google", "Chrome", "Application", "chrome.exe"))
		}
		return append(list,
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		)
	default:
		return []string{
			"/usr/bin/google-chrome",
			"/usr/bin/chromium",
			"/usr/bin/chromium-browser",
			"/usr/local/bin/chrome",
			"/usr/local/bin/chromium",
		}
	}
}

func startAriaNgBrowser(t *testing.T, chromeBin string) *ariaNgBrowserSession {
	t.Helper()
	profileDir := filepath.Join(t.TempDir(), "chrome-profile")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatalf("mkdir chrome profile: %v", err)
	}
	args := chromeLaunchArgs(profileDir)
	cmd := exec.Command(chromeBin, args...)
	configureBrowserProcAttr(cmd)
	cmd.Env = append(os.Environ(), "LANG=C.UTF-8", "LC_ALL=C.UTF-8")
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("chrome StderrPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start chrome %s: %v", chromeBin, err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		terminateBrowserProcess(cmd)
		t.Fatalf("conc.NewNursery: %v", err)
	}
	httpTr := &http.Transport{DisableKeepAlives: true}
	sess := &ariaNgBrowserSession{
		t:          t,
		cmd:        cmd,
		profileDir: profileDir,
		nursery:    nursery,
		httpTr:     httpTr,
		httpClient: &http.Client{Transport: httpTr, Timeout: 5 * time.Second},
		pending:    make(map[int64]chan cdpReply),
	}
	t.Cleanup(sess.close)

	browserWSCh := make(chan string, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		sess.scanChromeStderr(stderrPipe, browserWSCh)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(stderr): %v", err)
	}

	browserWSURL := sess.waitForDevToolsURL(browserWSCh)
	pageWSURL := sess.discoverPageTargetWS(browserWSURL)
	sess.connectPageWS(pageWSURL)
	sess.enableCDPDomains()
	return sess
}

func chromeLaunchArgs(profileDir string) []string {
	args := []string{
		"--headless=new",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-sync",
		"--disable-extensions",
		"--disable-dev-shm-usage",
		"--metrics-recording-only",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=0",
		"--user-data-dir=" + profileDir,
		"--window-size=1280,900",
		"--lang=en-US",
	}
	if runtime.GOOS == "linux" {
		args = append(args, "--no-sandbox")
	}
	return append(args, "about:blank")
}

func (s *ariaNgBrowserSession) scanChromeStderr(r io.Reader, wsCh chan<- string) {
	wsRe := regexp.MustCompile(`DevTools listening on (ws://\S+)`)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16<<10), 256<<10)
	sent := false
	for sc.Scan() {
		line := sc.Text()
		s.mu.Lock()
		if len(s.stderrLines) < 64 {
			s.stderrLines = append(s.stderrLines, line)
		}
		s.mu.Unlock()
		if !sent {
			if m := wsRe.FindStringSubmatch(line); len(m) == 2 {
				wsCh <- m[1]
				sent = true
			}
		}
	}
	if !sent {
		close(wsCh)
	}
}

func (s *ariaNgBrowserSession) waitForDevToolsURL(wsCh <-chan string) string {
	s.t.Helper()
	timer := time.NewTimer(cdpBootTimeout)
	defer timer.Stop()
	select {
	case wsURL, ok := <-wsCh:
		if !ok || wsURL == "" {
			s.t.Fatalf("chrome exited before reporting DevTools URL; stderr:\n%s", s.stderrSummary())
		}
		return wsURL
	case <-timer.C:
		s.t.Fatalf("timed out waiting for Chrome DevTools URL; stderr:\n%s", s.stderrSummary())
		return ""
	}
}

func (s *ariaNgBrowserSession) discoverPageTargetWS(browserWSURL string) string {
	s.t.Helper()
	u, err := url.Parse(browserWSURL)
	if err != nil {
		s.t.Fatalf("parse DevTools browser WS URL %q: %v", browserWSURL, err)
	}
	listURL := "http://" + u.Host + "/json/list"
	deadline := time.Now().Add(cdpBootTimeout)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if pageWS, err := s.tryFetchPageTarget(listURL); err == nil && pageWS != "" {
			return pageWS
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out discovering Chrome page target at %s", listURL)
		}
		<-ticker.C
	}
}

func (s *ariaNgBrowserSession) tryFetchPageTarget(listURL string) (string, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, listURL, http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	raw, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("CDP /json/list status %d", resp.StatusCode)
	}
	var targets []cdpTargetInfo
	if err := jsonv2.Unmarshal(raw, &targets); err != nil {
		return "", err
	}
	for _, tgt := range targets {
		if tgt.Type == "page" && tgt.WebSocketDebuggerURL != "" {
			return tgt.WebSocketDebuggerURL, nil
		}
	}
	return "", errors.New("no Chrome page target ready")
}

func (s *ariaNgBrowserSession) connectPageWS(pageWSURL string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cdpBootTimeout)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, pageWSURL, &websocket.DialOptions{
		HTTPClient: s.httpClient,
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		s.t.Fatalf("dial CDP page WebSocket %s: %v", pageWSURL, err)
	}
	conn.SetReadLimit(16 << 20)
	s.conn = conn
	if err := s.nursery.Go(func(loopCtx context.Context) error {
		s.readCDPLoop(loopCtx)
		return nil
	}); err != nil {
		s.t.Fatalf("nursery.Go(cdpReadLoop): %v", err)
	}
}

func (s *ariaNgBrowserSession) readCDPLoop(ctx context.Context) {
	defer s.failAllPending(errors.New("cdp connection closed"))
	for {
		_, data, err := s.conn.Read(ctx)
		if err != nil {
			return
		}
		s.handleCDPFrame(data)
	}
}

func (s *ariaNgBrowserSession) handleCDPFrame(data []byte) {
	var frame struct {
		ID     *int64         `json:"id"`
		Method string         `json:"method"`
		Params jsontext.Value `json:"params"`
		Result jsontext.Value `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := jsonv2.Unmarshal(data, &frame); err != nil {
		return
	}
	if frame.ID != nil {
		s.dispatchCDPReply(*frame.ID, frame.Result, frame.Error)
		return
	}
	s.recordCDPEvent(frame.Method, frame.Params)
}

func (s *ariaNgBrowserSession) dispatchCDPReply(id int64, res jsontext.Value, rpcErr *struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
},
) {
	s.mu.Lock()
	ch := s.pending[id]
	delete(s.pending, id)
	s.mu.Unlock()
	if ch == nil {
		return
	}
	if rpcErr != nil {
		ch <- cdpReply{err: fmt.Errorf("cdp error %d: %s", rpcErr.Code, rpcErr.Message)}
		return
	}
	ch <- cdpReply{result: res}
}

func (s *ariaNgBrowserSession) recordCDPEvent(method string, params jsontext.Value) {
	switch method {
	case "Runtime.exceptionThrown":
		var ev struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception *struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if err := jsonv2.Unmarshal(params, &ev); err != nil {
			return
		}
		msg := ev.ExceptionDetails.Text
		if ev.ExceptionDetails.Exception != nil && ev.ExceptionDetails.Exception.Description != "" {
			msg = ev.ExceptionDetails.Exception.Description
		}
		s.mu.Lock()
		s.exceptions = append(s.exceptions, msg)
		s.mu.Unlock()
	case "Network.requestWillBeSent":
		var ev struct {
			RequestID string `json:"requestId"`
			Request   struct {
				URL         string `json:"url"`
				Method      string `json:"method"`
				PostData    string `json:"postData"`
				HasPostData bool   `json:"hasPostData"`
			} `json:"request"`
		}
		if err := jsonv2.Unmarshal(params, &ev); err != nil || ev.Request.URL == "" {
			return
		}
		s.mu.Lock()
		s.requestedURLs = append(s.requestedURLs, ev.Request.URL)
		if s.recordRequestBodies {
			s.recordedRequests = append(s.recordedRequests, cdpRecordedRequest{
				RequestID:   ev.RequestID,
				Method:      ev.Request.Method,
				URL:         ev.Request.URL,
				PostData:    ev.Request.PostData,
				HasPostData: ev.Request.HasPostData || ev.Request.PostData != "",
			})
		}
		s.mu.Unlock()
	case "Runtime.consoleAPICalled":
		s.recordConsoleAPICall(params)
	}
}

func (s *ariaNgBrowserSession) recordConsoleAPICall(params jsontext.Value) {
	var ev struct {
		Type string `json:"type"`
		Args []struct {
			Type        string `json:"type"`
			Value       any    `json:"value"`
			Description string `json:"description"`
		} `json:"args"`
	}
	if err := jsonv2.Unmarshal(params, &ev); err != nil {
		return
	}
	if ev.Type != "error" && ev.Type != "assert" {
		return
	}
	parts := make([]string, 0, len(ev.Args))
	for _, arg := range ev.Args {
		switch {
		case arg.Value != nil:
			parts = append(parts, fmt.Sprint(arg.Value))
		case arg.Description != "":
			parts = append(parts, arg.Description)
		default:
			parts = append(parts, arg.Type)
		}
	}
	msg := "console." + ev.Type + ": " + strings.Join(parts, " ")
	s.mu.Lock()
	if s.captureConsoleErrors {
		s.consoleErrors = append(s.consoleErrors, msg)
	}
	s.mu.Unlock()
}

func (s *ariaNgBrowserSession) enableConsoleErrorCapture() {
	s.mu.Lock()
	s.captureConsoleErrors = true
	s.mu.Unlock()
}

func (s *ariaNgBrowserSession) getConsoleErrors() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.consoleErrors)
}

func (s *ariaNgBrowserSession) drainConsoleErrors() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.consoleErrors
	s.consoleErrors = nil
	return out
}

func (s *ariaNgBrowserSession) enableRequestBodyRecording() {
	s.mu.Lock()
	s.recordRequestBodies = true
	s.mu.Unlock()
}

func (s *ariaNgBrowserSession) clearRecordedRequests() {
	s.mu.Lock()
	s.recordedRequests = nil
	s.mu.Unlock()
}

func (s *ariaNgBrowserSession) recordedRequestsMatching(method, path string) []cdpRecordedRequest {
	s.t.Helper()
	s.mu.Lock()
	all := slices.Clone(s.recordedRequests)
	s.mu.Unlock()
	var out []cdpRecordedRequest
	for _, req := range all {
		if method != "" && !strings.EqualFold(req.Method, method) {
			continue
		}
		u, err := url.Parse(req.URL)
		if err != nil || u.Path != path {
			continue
		}
		if req.HasPostData && req.PostData == "" && req.RequestID != "" {
			if raw, cdpErr := s.callErr("Network.getRequestPostData", map[string]any{"requestId": req.RequestID}); cdpErr == nil {
				var body struct {
					PostData string `json:"postData"`
				}
				if jsonv2.Unmarshal(raw, &body) == nil {
					req.PostData = body.PostData
				}
			}
		}
		out = append(out, req)
	}
	return out
}

func (s *ariaNgBrowserSession) failAllPending(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, ch := range s.pending {
		ch <- cdpReply{err: err}
		delete(s.pending, id)
	}
}

func (s *ariaNgBrowserSession) callErr(method string, params any) (jsontext.Value, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cdpCallTimeout)
	defer cancel()

	id := s.nextID.Add(1)
	ch := make(chan cdpReply, 1)
	s.mu.Lock()
	s.pending[id] = ch
	s.mu.Unlock()

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := jsonv2.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal CDP %s: %w", method, err)
	}

	s.writeMu.Lock()
	writeErr := s.conn.Write(ctx, websocket.MessageText, raw)
	s.writeMu.Unlock()
	if writeErr != nil {
		return nil, fmt.Errorf("write CDP %s: %w", method, writeErr)
	}

	select {
	case rep := <-ch:
		return rep.result, rep.err
	case <-ctx.Done():
		return nil, fmt.Errorf("CDP %s timed out: %w", method, ctx.Err())
	}
}

func (s *ariaNgBrowserSession) call(method string, params any) jsontext.Value {
	s.t.Helper()
	res, err := s.callErr(method, params)
	if err != nil {
		s.t.Fatalf("CDP %s failed: %v", method, err)
	}
	return res
}

func (s *ariaNgBrowserSession) enableCDPDomains() {
	s.t.Helper()
	_ = s.call("Page.enable", nil)
	_ = s.call("Runtime.enable", nil)
	_ = s.call("Network.enable", nil)
}

func (s *ariaNgBrowserSession) seedAriaNgOptionsOnNextLoad(opts ariaNgSeedOptions) {
	s.t.Helper()
	method := opts.HTTPMethod
	if method == "" {
		method = "POST"
	}
	rpcInterface := opts.RPCInterface
	if rpcInterface == "" {
		rpcInterface = "compat/aria2/jsonrpc"
	}
	encodedSecret := ""
	if opts.Secret != "" {
		encodedSecret = base64.StdEncoding.EncodeToString([]byte(opts.Secret))
	}
	payload := map[string]any{
		"language":                    "en",
		"protocol":                    opts.Protocol,
		"httpMethod":                  method,
		"rpcHost":                     opts.RPCHost,
		"rpcPort":                     opts.RPCPort,
		"rpcInterface":                rpcInterface,
		"secret":                      encodedSecret,
		"globalStatRefreshInterval":   300,
		"downloadTaskRefreshInterval": 300,
		"confirmTaskRemoval":          false,
	}
	rawJSON, err := jsonv2.Marshal(payload)
	if err != nil {
		s.t.Fatalf("marshal AriaNg seed options: %v", err)
	}
	script := fmt.Sprintf(
		`if (!sessionStorage.getItem('__kakera_seeded')) { localStorage.setItem('AriaNg.Options', %q); sessionStorage.setItem('__kakera_seeded', '1'); }`,
		string(rawJSON),
	)
	_ = s.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": script})
}

func (s *ariaNgBrowserSession) navigate(targetURL string) {
	s.t.Helper()
	_ = s.call("Page.navigate", map[string]any{"url": targetURL})
}

func (s *ariaNgBrowserSession) evalAny(expr string) any {
	s.t.Helper()
	raw := s.call("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	var env cdpEvalEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		s.t.Fatalf("unmarshal Runtime.evaluate: %v (raw=%s)", err, string(raw))
	}
	if env.ExceptionDetails != nil {
		msg := env.ExceptionDetails.Text
		if env.ExceptionDetails.Exception != nil && env.ExceptionDetails.Exception.Description != "" {
			msg = env.ExceptionDetails.Exception.Description
		}
		s.t.Fatalf("JS evaluation error for %q: %s", expr, msg)
	}
	return env.Result.Value
}

func (s *ariaNgBrowserSession) evalString(expr string) string {
	s.t.Helper()
	v := s.evalAny(expr)
	if v == nil {
		return ""
	}
	str, ok := v.(string)
	if !ok {
		s.t.Fatalf("JS expr %q returned %T (%v), want string", expr, v, v)
	}
	return str
}

func (s *ariaNgBrowserSession) evalBool(expr string) bool {
	s.t.Helper()
	v := s.evalAny(expr)
	b, ok := v.(bool)
	if !ok {
		s.t.Fatalf("JS expr %q returned %T (%v), want bool", expr, v, v)
	}
	return b
}

func (s *ariaNgBrowserSession) evalBoolSafe(expr string) (bool, error) {
	raw, err := s.callErr("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return false, err
	}
	var env cdpEvalEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		return false, err
	}
	if env.ExceptionDetails != nil {
		return false, errors.New(env.ExceptionDetails.Text)
	}
	b, _ := env.Result.Value.(bool)
	return b, nil
}

func (s *ariaNgBrowserSession) waitFor(timeout time.Duration, desc, jsBoolExpr string) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(cdpWaitPoll)
	defer ticker.Stop()

	for {
		if ok, err := s.evalBoolSafe("Boolean(" + jsBoolExpr + ")"); err == nil && ok {
			return
		}
		if time.Now().After(deadline) {
			diag := s.evalString(`JSON.stringify({
				hash: location.hash,
				status: (document.querySelector('.status-label') || {}).textContent || '',
				swal: (document.querySelector('.sweet-alert.visible') || {}).innerText || '',
				rows: Array.from(document.querySelectorAll('.task-table-body > .row')).map(r => r.innerText.replace(/\s+/g,' ').trim())
			})`)
			s.t.Fatalf("timed out waiting for %s; dom=%s; jsExceptions=%v", desc, diag, s.getExceptions())
		}
		<-ticker.C
	}
}

func (s *ariaNgBrowserSession) getExceptions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.exceptions))
	copy(out, s.exceptions)
	return out
}

func (s *ariaNgBrowserSession) assertCleanAndOffline() {
	s.t.Helper()
	if exs := s.getExceptions(); len(exs) > 0 {
		s.t.Fatalf("AriaNg browser session had %d uncaught JS exception(s): %v", len(exs), exs)
	}
	s.mu.Lock()
	urls := make([]string, len(s.requestedURLs))
	copy(urls, s.requestedURLs)
	captureConsole := s.captureConsoleErrors
	consoleErrs := slices.Clone(s.consoleErrors)
	s.mu.Unlock()
	if captureConsole && len(consoleErrs) > 0 {
		s.t.Fatalf("browser session logged %d console error(s): %v", len(consoleErrs), consoleErrs)
	}

	for _, rawURL := range urls {
		if err := validateOfflineURL(rawURL); err != nil {
			s.t.Errorf("AriaNg made disallowed external/non-loopback network request %q: %v", rawURL, err)
		}
	}
}

func validateOfflineURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "data", "blob", "about", "chrome":
		return nil
	case "http", "https", "ws", "wss":
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return nil
		}
		return fmt.Errorf("non-loopback host %q", host)
	default:
		return fmt.Errorf("disallowed scheme %q", u.Scheme)
	}
}

func (s *ariaNgBrowserSession) stderrSummary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.stderrLines, "\n")
}

func (s *ariaNgBrowserSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	if s.conn != nil {
		_ = s.conn.CloseNow()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		terminateBrowserProcess(s.cmd)
	}
	if s.nursery != nil {
		_ = s.nursery.Close()
	}
	if s.httpTr != nil {
		s.httpTr.CloseIdleConnections()
	}
	s.removeProfileDir()
}

func (s *ariaNgBrowserSession) removeProfileDir() {
	if s.profileDir == "" {
		return
	}
	deadline := time.Now().Add(3 * time.Second)
	backoff := 20 * time.Millisecond
	var lastErr error
	for {
		lastErr = os.RemoveAll(s.profileDir)
		if lastErr == nil {
			if _, statErr := os.Stat(s.profileDir); errors.Is(statErr, os.ErrNotExist) {
				return
			}
			lastErr = fmt.Errorf("profile dir %q still exists after RemoveAll", s.profileDir)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(backoff)
		if backoff < 200*time.Millisecond {
			backoff *= 2
		}
	}
	if s.t != nil {
		s.t.Logf("warning: failed to remove chrome profile dir %s: %v", s.profileDir, lastErr)
	}
}
