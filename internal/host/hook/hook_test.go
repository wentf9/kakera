package hook_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

type recordingClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newRecordingClock() *recordingClock {
	return &recordingClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
}

func (c *recordingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *recordingClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *recordingClock) NewTimer(d time.Duration) ports.Timer {
	return sys.NewRealClock().NewTimer(d)
}

func (c *recordingClock) Sleep(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

func (c *recordingClock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sleeps)
}

func makeTestHookEvent(t *testing.T, kind fsm.HookKind, errKind task.ErrorKind, errMsg string) ports.HookEvent {
	t.Helper()
	flavor := osfs.HostLocalPathFlavor()
	dirRaw := "/downloads/movies"
	if flavor == pathalg.LocalPathFlavorWindows {
		dirRaw = `C:\Downloads\movies`
	}
	dir, err := pathalg.ParseLocalDirFor(dirRaw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	rel1, err := pathalg.ParseLocalRootedDestFor("sub/archive.tar.gz", flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(1): %v", err)
	}
	rel2, err := pathalg.ParseLocalRootedDestFor("sub/readme.txt", flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(2): %v", err)
	}
	return ports.HookEvent{
		Hook:      kind,
		TaskID:    task.TaskID(987654321),
		Name:      "archive.tar.gz",
		TargetDir: dir,
		Files: []task.TaskFile{
			{Index: 0, RelPath: rel1, Length: 4096, CompletedLength: 4096, Selected: true},
			{Index: 1, RelPath: rel2, Length: 512, CompletedLength: 512, Selected: true},
		},
		ErrorKind:    errKind,
		ErrorMessage: errMsg,
		OccurredAt:   time.Date(2026, 12, 13, 14, 30, 0, 0, time.UTC),
	}
}

func TestDispatcher_ConfigAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilDisp *hook.Dispatcher
	if nilDisp.IsValid() {
		t.Fatal("nil Dispatcher must be invalid")
	}
	ev := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	if err := nilDisp.Dispatch(context.Background(), ev); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("nil Dispatch = %v, want ErrInvalidDispatcher", err)
	}
	if err := nilDisp.Flush(context.Background()); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("nil Flush = %v, want ErrInvalidDispatcher", err)
	}
	if err := nilDisp.Close(); err != nil {
		t.Fatalf("nil Close = %v, want nil", err)
	}

	var zeroDisp hook.Dispatcher
	if zeroDisp.IsValid() {
		t.Fatal("zero Dispatcher must be invalid (fail-closed)")
	}
	if err := zeroDisp.Dispatch(context.Background(), ev); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero Dispatch = %v, want ErrInvalidDispatcher", err)
	}
	if err := zeroDisp.Flush(context.Background()); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero Flush = %v, want ErrInvalidDispatcher", err)
	}
	if err := zeroDisp.Close(); err != nil {
		t.Fatalf("zero Close = %v, want nil", err)
	}

	clk := newRecordingClock()

	badConfigs := []struct {
		name string
		cfg  hook.Config
	}{
		{"nil_clock", hook.Config{}},
		{"negative_shell_timeout", hook.Config{Clock: clk, ShellTimeout: -time.Second}},
		{"negative_queue_size", hook.Config{Clock: clk, QueueSize: -1}},
		{"negative_workers", hook.Config{Clock: clk, Workers: -1}},
		{"invalid_script_hook", hook.Config{Clock: clk, Scripts: map[fsm.HookKind]string{fsm.HookInvalid: "/bin/true"}}},
		{"empty_script_path", hook.Config{Clock: clk, Scripts: map[fsm.HookKind]string{fsm.HookComplete: "   "}}},
		{"crlf_script_path", hook.Config{Clock: clk, Scripts: map[fsm.HookKind]string{fsm.HookComplete: "/bin/sh\r\n"}}},
		{"webhook_empty_url", hook.Config{Clock: clk, Webhooks: []hook.WebhookTarget{{URL: ""}}}},
		{"webhook_bad_scheme_with_secret", hook.Config{Clock: clk, Webhooks: []hook.WebhookTarget{{URL: "ftp://u:secretpw99@hooks.example.com/cb?token=tok88"}}}},
		{"webhook_bad_port", hook.Config{Clock: clk, Webhooks: []hook.WebhookTarget{{URL: "https://hooks.example.com:99999/cb"}}}},
		{"webhook_negative_timeout", hook.Config{Clock: clk, Webhooks: []hook.WebhookTarget{{URL: "https://hooks.example.com/cb", Timeout: -time.Second}}}},
		{"webhook_negative_retry_wait", hook.Config{Clock: clk, Webhooks: []hook.WebhookTarget{{URL: "https://hooks.example.com/cb", RetryBaseWait: -time.Millisecond}}}},
		{"webhook_bad_header_crlf", hook.Config{Clock: clk, Webhooks: []hook.WebhookTarget{{URL: "https://hooks.example.com/cb", Headers: map[string]string{"X-Test": "ok\r\nX-Injected: bad"}}}}},
		{"webhook_invalid_event_filter", hook.Config{Clock: clk, Webhooks: []hook.WebhookTarget{{URL: "https://hooks.example.com/cb", Events: []fsm.HookKind{fsm.HookInvalid}}}}},
	}
	for _, tc := range badConfigs {
		d, err := hook.NewDispatcher(tc.cfg)
		if !errors.Is(err, hook.ErrInvalidConfig) || d != nil {
			t.Fatalf("case %s: NewDispatcher = (%v, %v), want (nil, ErrInvalidConfig)", tc.name, d, err)
		}
		if strings.Contains(err.Error(), "secretpw99") || strings.Contains(err.Error(), "tok88") {
			t.Fatalf("case %s: config error leaked secret: %v", tc.name, err)
		}
	}

	d, err := hook.NewDispatcher(hook.Config{Clock: clk})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	var nilCtx context.Context
	if err := d.Dispatch(nilCtx, ev); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Dispatch(nilCtx) = %v, want ErrInvalidArgument", err)
	}
	if err := d.Flush(nilCtx); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Flush(nilCtx) = %v, want ErrInvalidArgument", err)
	}
	if err := d.Dispatch(context.Background(), ports.HookEvent{}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Dispatch(invalid event) = %v, want ErrInvalidArgument", err)
	}
	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookError, task.ErrorNone, "missing kind")); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Dispatch(HookError, ErrorNone) = %v, want ErrInvalidArgument", err)
	}
	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookComplete, task.ErrorTimeout, "spurious kind")); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Dispatch(HookComplete, ErrorTimeout) = %v, want ErrInvalidArgument", err)
	}
}

func TestDispatcher_ShellHook_ArgsEnvAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Setenv("KAKERA_SECRET", "top-secret-api-token-abc")
	t.Setenv("KAKERA_RPC_SECRET", "top-secret-rpc-token-xyz")
	t.Setenv("HTTP_PROXY", "http://alice:proxy-pass-999@127.0.0.1:8080")

	dir := t.TempDir()
	outFile := filepath.Join(dir, "hook-output.txt")
	scriptPath := writeShellCaptureScript(t, dir, outFile)

	d, err := hook.NewDispatcher(hook.Config{
		Clock:        sys.NewRealClock(),
		Env:          sys.NewSystemEnv(),
		Scripts:      map[fsm.HookKind]string{fsm.HookError: scriptPath},
		ShellTimeout: 5 * time.Second,
		Workers:      2,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	ev := makeTestHookEvent(t, fsm.HookError, task.ErrorNotFound, "fetch https://bob:mysecretpass@cdn.example.com/file?passkey=ptpass123 failed")
	ev.Name = "download https://user:namepass@host.test/a?token=nametok"

	if err := d.Dispatch(context.Background(), ev); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	rawOut, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read shell hook output: %v", err)
	}
	got := parseKeyValueLines(string(rawOut))

	if got["ARG1"] != ev.TaskID.String() {
		t.Fatalf("ARG1 = %q, want %q", got["ARG1"], ev.TaskID.String())
	}
	if got["ARG2"] != "2" {
		t.Fatalf("ARG2 = %q, want 2", got["ARG2"])
	}
	wantFirstFile := filepath.Join(ev.TargetDir.Raw(), "sub", "archive.tar.gz")
	if got["ARG3"] != wantFirstFile {
		t.Fatalf("ARG3 = %q, want %q", got["ARG3"], wantFirstFile)
	}
	if got["KAKERA_HOOK"] != "on-download-error" {
		t.Fatalf("KAKERA_HOOK = %q, want on-download-error", got["KAKERA_HOOK"])
	}
	if got["KAKERA_TASK_ID"] != ev.TaskID.String() {
		t.Fatalf("KAKERA_TASK_ID = %q, want %q", got["KAKERA_TASK_ID"], ev.TaskID.String())
	}
	if got["KAKERA_TARGET_DIR"] != ev.TargetDir.Raw() {
		t.Fatalf("KAKERA_TARGET_DIR = %q, want %q", got["KAKERA_TARGET_DIR"], ev.TargetDir.Raw())
	}
	if got["KAKERA_FILE_COUNT"] != "2" {
		t.Fatalf("KAKERA_FILE_COUNT = %q, want 2", got["KAKERA_FILE_COUNT"])
	}
	if got["KAKERA_FIRST_FILE"] != wantFirstFile {
		t.Fatalf("KAKERA_FIRST_FILE = %q, want %q", got["KAKERA_FIRST_FILE"], wantFirstFile)
	}
	if got["KAKERA_ERROR_KIND"] != "not_found" {
		t.Fatalf("KAKERA_ERROR_KIND = %q, want not_found", got["KAKERA_ERROR_KIND"])
	}
	if got["HAS_KAKERA_GID"] != "0" || got["HAS_KAKERA_ERROR_CODE"] != "0" {
		t.Fatalf("legacy env vars must be absent: HAS_KAKERA_GID=%q HAS_KAKERA_ERROR_CODE=%q", got["HAS_KAKERA_GID"], got["HAS_KAKERA_ERROR_CODE"])
	}

	outStr := string(rawOut)
	for _, secretStr := range []string{"top-secret-api-token-abc", "top-secret-rpc-token-xyz", "proxy-pass-999", "mysecretpass", "ptpass123", "namepass", "nametok"} {
		if strings.Contains(outStr, secretStr) {
			t.Fatalf("shell hook environment/output leaked secret %q:\n%s", secretStr, outStr)
		}
	}
	if !strings.Contains(got["KAKERA_ERROR_MESSAGE"], "[REDACTED]") {
		t.Fatalf("KAKERA_ERROR_MESSAGE = %q, expected [REDACTED]", got["KAKERA_ERROR_MESSAGE"])
	}
	if got["LEAK_SECRET"] != "" || got["LEAK_RPC_SECRET"] != "" || got["LEAK_HTTP_PROXY"] != "" {
		t.Fatalf("parent secret env vars leaked: secret=%q rpc=%q proxy=%q", got["LEAK_SECRET"], got["LEAK_RPC_SECRET"], got["LEAK_HTTP_PROXY"])
	}
}

func TestDispatcher_ShellHook_SelectedFilesFilteringAndFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	dir := t.TempDir()
	outFile := filepath.Join(dir, "selected-output.txt")
	scriptPath := writeShellCaptureScript(t, dir, outFile)

	d, err := hook.NewDispatcher(hook.Config{
		Clock:        sys.NewRealClock(),
		Env:          sys.NewSystemEnv(),
		Scripts:      map[fsm.HookKind]string{fsm.HookBtComplete: scriptPath},
		ShellTimeout: 5 * time.Second,
		Workers:      1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	ev := makeTestHookEvent(t, fsm.HookBtComplete, task.ErrorNone, "")
	ev.Files[0].Selected = false
	ev.Files[1].Selected = true

	if err := d.Dispatch(context.Background(), ev); err != nil {
		t.Fatalf("Dispatch(selected): %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush(selected): %v", err)
	}

	rawOut, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read shell hook output: %v", err)
	}
	got := parseKeyValueLines(string(rawOut))
	wantSelected := filepath.Join(ev.TargetDir.Raw(), "sub", "readme.txt")
	if got["ARG2"] != "1" || got["KAKERA_FILE_COUNT"] != "1" {
		t.Fatalf("selected count = (ARG2=%q, ENV=%q), want (1, 1)", got["ARG2"], got["KAKERA_FILE_COUNT"])
	}
	if got["ARG3"] != wantSelected || got["KAKERA_FIRST_FILE"] != wantSelected {
		t.Fatalf("selected first file = (ARG3=%q, ENV=%q), want %q", got["ARG3"], got["KAKERA_FIRST_FILE"], wantSelected)
	}

	evNone := makeTestHookEvent(t, fsm.HookBtComplete, task.ErrorNone, "")
	evNone.Files[0].Selected = false
	evNone.Files[1].Selected = false

	if err := d.Dispatch(context.Background(), evNone); err != nil {
		t.Fatalf("Dispatch(none selected): %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush(none selected): %v", err)
	}

	rawOutNone, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read fallback shell hook output: %v", err)
	}
	gotNone := parseKeyValueLines(string(rawOutNone))
	wantFallback := filepath.Join(evNone.TargetDir.Raw(), "sub", "archive.tar.gz")
	if gotNone["ARG2"] != "2" || gotNone["KAKERA_FILE_COUNT"] != "2" {
		t.Fatalf("fallback count = (ARG2=%q, ENV=%q), want (2, 2)", gotNone["ARG2"], gotNone["KAKERA_FILE_COUNT"])
	}
	if gotNone["ARG3"] != wantFallback || gotNone["KAKERA_FIRST_FILE"] != wantFallback {
		t.Fatalf("fallback first file = (ARG3=%q, ENV=%q), want %q", gotNone["ARG3"], gotNone["KAKERA_FIRST_FILE"], wantFallback)
	}
}

func TestDispatcher_ShellHook_TimeoutAndErrorLog(t *testing.T) {
	defer goleak.VerifyNone(t)

	dir := t.TempDir()
	scriptPath := writeShellSleepScript(t, dir)

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	d, err := hook.NewDispatcher(hook.Config{
		Clock:        sys.NewRealClock(),
		Logger:       logger,
		Env:          sys.NewSystemEnv(),
		Scripts:      map[fsm.HookKind]string{fsm.HookStart: scriptPath},
		ShellTimeout: 120 * time.Millisecond,
		Workers:      1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	start := time.Now()
	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookStart, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("shell timeout took too long: %s", elapsed)
	}
	if !strings.Contains(logBuf.String(), "shell script execution failed") {
		t.Fatalf("expected failure log for timed-out shell hook, got: %q", logBuf.String())
	}
}

type capturedWebhookReq struct {
	path        string
	contentType string
	hookHeader  string
	customHdr   string
	sigHeader   string
	body        []byte
}

func TestDispatcher_Webhook_DeliveryHMACAndEventFilter(t *testing.T) {
	defer goleak.VerifyNone(t)

	var mu sync.Mutex
	var received []capturedWebhookReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, capturedWebhookReq{
			contentType: r.Header.Get("Content-Type"),
			hookHeader:  r.Header.Get("X-Kakera-Hook"),
			customHdr:   r.Header.Get("X-Custom-Header"),
			sigHeader:   r.Header.Get("X-Kakera-Signature-256"),
			body:        body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	const rawKey = "webhook-hmac-signing-key-2026"
	keyBox := secret.New(rawKey)

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      newRecordingClock(),
		HTTPClient: srv.Client(),
		Webhooks: []hook.WebhookTarget{
			{
				URL:     srv.URL + "/hooks",
				Secret:  keyBox,
				Headers: map[string]string{"X-Custom-Header": "kakera-v1"},
				Events:  []fsm.HookKind{fsm.HookComplete, fsm.HookBtComplete},
			},
		},
		Workers: 2,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookStart, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch(HookStart): %v", err)
	}
	completeEv := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "done https://u:pass999@tracker.test/announce?passkey=pk777")
	if err := d.Dispatch(context.Background(), completeEv); err != nil {
		t.Fatalf("Dispatch(HookComplete): %v", err)
	}
	btEv := makeTestHookEvent(t, fsm.HookBtComplete, task.ErrorNone, "")
	if err := d.Dispatch(context.Background(), btEv); err != nil {
		t.Fatalf("Dispatch(HookBtComplete): %v", err)
	}

	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	mu.Lock()
	gotReqs := slices.Clone(received)
	mu.Unlock()

	if len(gotReqs) != 2 {
		t.Fatalf("received %d webhook calls, want 2", len(gotReqs))
	}

	var sawComplete, sawBT bool
	for _, req := range gotReqs {
		hookName := verifyDeliveredWebhookReq(t, req, rawKey, completeEv)
		switch hookName {
		case "on-download-complete":
			sawComplete = true
		case "on-bt-download-complete":
			sawBT = true
		default:
			t.Fatalf("unexpected hook %q delivered", hookName)
		}
	}
	if !sawComplete || !sawBT {
		t.Fatalf("missing expected hooks: complete=%v bt=%v", sawComplete, sawBT)
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d.IsValid() {
		t.Fatal("expected Dispatcher.IsValid() == false after Close")
	}
	if !d.WebhookSecretsClearedForTest() {
		t.Fatal("expected Dispatcher.Close to clear all webhook secret references")
	}
}

func verifyDeliveredWebhookReq(t *testing.T, req capturedWebhookReq, rawKey string, expected ports.HookEvent) string {
	t.Helper()
	if req.contentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", req.contentType)
	}
	if req.customHdr != "kakera-v1" {
		t.Fatalf("X-Custom-Header = %q, want kakera-v1", req.customHdr)
	}
	mac := hmac.New(sha256.New, []byte(rawKey))
	_, _ = mac.Write(req.body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if req.sigHeader != wantSig {
		t.Fatalf("X-Kakera-Signature-256 = %q, want %q", req.sigHeader, wantSig)
	}

	bodyStr := string(req.body)
	if strings.Contains(bodyStr, "pass999") || strings.Contains(bodyStr, "pk777") {
		t.Fatalf("webhook JSON payload leaked credentials: %s", bodyStr)
	}

	var decoded struct {
		Hook      string   `json:"hook"`
		TaskID    string   `json:"task_id"`
		Name      string   `json:"name"`
		Category  string   `json:"category,omitempty"`
		Tags      []string `json:"tags"`
		TargetDir string   `json:"target_dir"`
		Files     []struct {
			Index           int    `json:"index"`
			Path            string `json:"path"`
			RelPath         string `json:"rel_path"`
			Length          int64  `json:"length"`
			CompletedLength int64  `json:"completed_length"`
			Selected        bool   `json:"selected"`
		} `json:"files"`
		ErrorKind    string `json:"error_kind"`
		ErrorMessage string `json:"error_message"`
		OccurredAt   string `json:"occurred_at"`
	}
	if err := jsonv2.Unmarshal(req.body, &decoded, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("unmarshal webhook JSON: %v", err)
	}
	if decoded.TaskID != expected.TaskID.String() || decoded.ErrorKind != expected.ErrorKind.String() || len(decoded.Files) != 2 {
		t.Fatalf("unexpected decoded webhook payload: %+v", decoded)
	}
	if decoded.Files[0].Index != 0 || decoded.Files[1].Index != 1 {
		t.Fatalf("webhook file indexes = [%d, %d], want [0, 1]", decoded.Files[0].Index, decoded.Files[1].Index)
	}
	if decoded.OccurredAt == "" {
		t.Fatal("webhook payload missing occurred_at")
	}
	if req.hookHeader != decoded.Hook {
		t.Fatalf("X-Kakera-Hook = %q, want %q", req.hookHeader, decoded.Hook)
	}
	if decoded.Hook == "on-download-complete" && !strings.Contains(decoded.ErrorMessage, "[REDACTED]") {
		t.Fatalf("expected redacted error_message, got %q", decoded.ErrorMessage)
	}
	return decoded.Hook
}

func TestDispatcher_QueueBackpressureContextCancel(t *testing.T) {
	defer goleak.VerifyNone(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var delivered atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delivered.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      sys.NewRealClock(),
		HTTPClient: srv.Client(),
		Webhooks:   []hook.WebhookTarget{{URL: srv.URL + "/bp"}},
		QueueSize:  1,
		Workers:    1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	ev := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	if err := d.Dispatch(context.Background(), ev); err != nil {
		t.Fatalf("Dispatch(1): %v", err)
	}
	<-started
	if err := d.Dispatch(context.Background(), ev); err != nil {
		t.Fatalf("Dispatch(2): %v", err)
	}
	ctx3, cancel3 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel3()
	if err := d.Dispatch(ctx3, ev); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dispatch(3) on full queue = %v, want context.DeadlineExceeded", err)
	}

	close(release)
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush after canceled enqueue = %v, want nil", err)
	}
	if delivered.Load() != 2 {
		t.Fatalf("delivered = %d, want 2", delivered.Load())
	}
}

func TestDispatcher_Webhook_RetryBackoffAndNonRetryable4xx(t *testing.T) {
	defer goleak.VerifyNone(t)

	var retryAttempts atomic.Int32
	retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := retryAttempts.Add(1)
		switch n {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
		case 3:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer retrySrv.Close()

	clk := newRecordingClock()
	d, err := hook.NewDispatcher(hook.Config{
		Clock:      clk,
		HTTPClient: retrySrv.Client(),
		Webhooks: []hook.WebhookTarget{
			{
				URL:           retrySrv.URL + "/retry",
				RetryPolicy:   hook.FixedRetries(3),
				RetryBaseWait: 100 * time.Millisecond,
			},
		},
		Workers: 1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	if got := retryAttempts.Load(); got != 4 {
		t.Fatalf("attempts = %d, want 4", got)
	}
	wantSleeps := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}
	if got := clk.Sleeps(); !slices.Equal(got, wantSleeps) {
		t.Fatalf("backoff sleeps = %v, want %v", got, wantSleeps)
	}

	var badAttempts atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badAttempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer badSrv.Close()

	var logBuf syncBuffer
	clk2 := newRecordingClock()
	d2, err := hook.NewDispatcher(hook.Config{
		Clock:      clk2,
		Logger:     slog.New(slog.NewTextHandler(&logBuf, nil)),
		HTTPClient: badSrv.Client(),
		Webhooks: []hook.WebhookTarget{
			{
				URL:           badSrv.URL + "/hook?token=wh-secret-token-777",
				RetryPolicy:   hook.FixedRetries(3),
				RetryBaseWait: 50 * time.Millisecond,
			},
		},
		Workers: 1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher(400): %v", err)
	}
	defer func() { _ = d2.Close() }()

	if err := d2.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookPause, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch(400): %v", err)
	}
	if err := d2.Flush(context.Background()); err != nil {
		t.Fatalf("Flush(400): %v", err)
	}
	if badAttempts.Load() != 1 {
		t.Fatalf("400 attempts = %d, want 1 (no retries)", badAttempts.Load())
	}
	if len(clk2.Sleeps()) != 0 {
		t.Fatalf("400 sleeps = %v, want empty", clk2.Sleeps())
	}
	logs := logBuf.String()
	if strings.Contains(logs, "wh-secret-token-777") {
		t.Fatalf("webhook failure log leaked secret token: %s", logs)
	}
	if !strings.Contains(logs, "[REDACTED]") {
		t.Fatalf("webhook failure log missing redacted URL placeholder: %s", logs)
	}
}

func TestDispatcher_Webhook_ZeroMaxRetriesDisablesRetriesAndNoneDefaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroAttempts atomic.Int32
	zeroSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		zeroAttempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer zeroSrv.Close()

	clkZero := newRecordingClock()
	dZero, err := hook.NewDispatcher(hook.Config{
		Clock:      clkZero,
		HTTPClient: zeroSrv.Client(),
		Webhooks: []hook.WebhookTarget{
			{
				URL:           zeroSrv.URL + "/no-retry",
				RetryPolicy:   hook.NoRetries(),
				RetryBaseWait: 50 * time.Millisecond,
			},
		},
		Workers: 1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher(Some(0)): %v", err)
	}
	defer func() { _ = dZero.Close() }()

	if err := dZero.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch(Some(0)): %v", err)
	}
	if err := dZero.Flush(context.Background()); err != nil {
		t.Fatalf("Flush(Some(0)): %v", err)
	}
	if got := zeroAttempts.Load(); got != 1 {
		t.Fatalf("Some(0) attempts = %d, want 1", got)
	}
	if sleeps := clkZero.Sleeps(); len(sleeps) != 0 {
		t.Fatalf("Some(0) sleeps = %v, want empty", sleeps)
	}

	var defaultAttempts atomic.Int32
	defaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defaultAttempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer defaultSrv.Close()

	clkDefault := newRecordingClock()
	dDefault, err := hook.NewDispatcher(hook.Config{
		Clock:      clkDefault,
		HTTPClient: defaultSrv.Client(),
		Webhooks: []hook.WebhookTarget{
			{
				URL:           defaultSrv.URL + "/default-retry",
				RetryBaseWait: 50 * time.Millisecond,
			},
		},
		Workers: 1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher(None): %v", err)
	}
	defer func() { _ = dDefault.Close() }()

	if err := dDefault.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch(None): %v", err)
	}
	if err := dDefault.Flush(context.Background()); err != nil {
		t.Fatalf("Flush(None): %v", err)
	}
	wantAttempts := int32(1 + hook.DefaultWebhookMaxRetries)
	if got := defaultAttempts.Load(); got != wantAttempts {
		t.Fatalf("None attempts = %d, want %d", got, wantAttempts)
	}
	if sleeps := clkDefault.Sleeps(); len(sleeps) != hook.DefaultWebhookMaxRetries {
		t.Fatalf("None sleep count = %d (%v), want %d", len(sleeps), sleeps, hook.DefaultWebhookMaxRetries)
	}
}

func TestDispatcher_FlushBarrierAndClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var completed atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
			completed.Store(true)
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      sys.NewRealClock(),
		HTTPClient: srv.Client(),
		Webhooks:   []hook.WebhookTarget{{URL: srv.URL + "/slow"}},
		Workers:    2,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	<-started

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	if err := d.Flush(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short Flush = %v, want context.DeadlineExceeded", err)
	}
	if completed.Load() {
		t.Fatal("webhook completed before release")
	}

	var flushErr error
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(_ context.Context) error {
			flushErr = d.Flush(context.Background())
			return nil
		}); err != nil {
			return err
		}
		waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelWait()
		if !d.WaitFlushWaitersForTest(waitCtx, 1) {
			t.Fatal("timed out waiting for Flush waiter registration")
		}
		close(release)
		return nil
	}); err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
	if flushErr != nil {
		t.Fatalf("Flush after release = %v, want nil", flushErr)
	}
	if !completed.Load() {
		t.Fatal("Flush returned before webhook finished delivery")
	}

	if err := d.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if d.IsValid() {
		t.Fatal("Dispatcher must be invalid after Close")
	}
	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookStop, task.ErrorNone, "")); !errors.Is(err, hook.ErrDispatcherClosed) {
		t.Fatalf("Dispatch after Close = %v, want ErrDispatcherClosed", err)
	}
	if err := d.Flush(context.Background()); !errors.Is(err, hook.ErrDispatcherClosed) {
		t.Fatalf("Flush after Close = %v, want ErrDispatcherClosed", err)
	}
}

func writeShellCaptureScript(t *testing.T, dir, outFile string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		scriptPath := filepath.Join(dir, "capture.cmd")
		content := strings.Join([]string{
			"@echo off",
			`> "` + outFile + `" (`,
			`  echo ARG1=%~1`,
			`  echo ARG2=%~2`,
			`  echo ARG3=%~3`,
			`  echo KAKERA_HOOK=%KAKERA_HOOK%`,
			`  echo KAKERA_TASK_ID=%KAKERA_TASK_ID%`,
			`  echo KAKERA_TASK_NAME=%KAKERA_TASK_NAME%`,
			`  echo KAKERA_CATEGORY=%KAKERA_CATEGORY%`,
			`  echo KAKERA_TAGS=%KAKERA_TAGS%`,
			`  echo KAKERA_TARGET_DIR=%KAKERA_TARGET_DIR%`,
			`  echo KAKERA_FILE_COUNT=%KAKERA_FILE_COUNT%`,
			`  echo KAKERA_FIRST_FILE=%KAKERA_FIRST_FILE%`,
			`  echo KAKERA_ERROR_KIND=%KAKERA_ERROR_KIND%`,
			`  echo KAKERA_ERROR_MESSAGE=%KAKERA_ERROR_MESSAGE%`,
			`  if defined KAKERA_GID (echo HAS_KAKERA_GID=1) else (echo HAS_KAKERA_GID=0)`,
			`  if defined KAKERA_ERROR_CODE (echo HAS_KAKERA_ERROR_CODE=1) else (echo HAS_KAKERA_ERROR_CODE=0)`,
			`  echo LEAK_SECRET=%KAKERA_SECRET%`,
			`  echo LEAK_RPC_SECRET=%KAKERA_RPC_SECRET%`,
			`  echo LEAK_HTTP_PROXY=%HTTP_PROXY%`,
			`)`,
		}, "\r\n") + "\r\n"
		if err := os.WriteFile(scriptPath, []byte(content), 0o755); err != nil {
			t.Fatalf("write windows capture script: %v", err)
		}
		return scriptPath
	}
	scriptPath := filepath.Join(dir, "capture.sh")
	content := strings.Join([]string{
		"#!/bin/sh",
		`exec > "` + outFile + `"`,
		`printf 'ARG1=%s\n' "$1"`,
		`printf 'ARG2=%s\n' "$2"`,
		`printf 'ARG3=%s\n' "$3"`,
		`printf 'KAKERA_HOOK=%s\n' "$KAKERA_HOOK"`,
		`printf 'KAKERA_TASK_ID=%s\n' "$KAKERA_TASK_ID"`,
		`printf 'KAKERA_TASK_NAME=%s\n' "$KAKERA_TASK_NAME"`,
		`printf 'KAKERA_CATEGORY=%s\n' "$KAKERA_CATEGORY"`,
		`printf 'KAKERA_TAGS=%s\n' "$KAKERA_TAGS"`,
		`printf 'KAKERA_TARGET_DIR=%s\n' "$KAKERA_TARGET_DIR"`,
		`printf 'KAKERA_FILE_COUNT=%s\n' "$KAKERA_FILE_COUNT"`,
		`printf 'KAKERA_FIRST_FILE=%s\n' "$KAKERA_FIRST_FILE"`,
		`printf 'KAKERA_ERROR_KIND=%s\n' "$KAKERA_ERROR_KIND"`,
		`printf 'KAKERA_ERROR_MESSAGE=%s\n' "$KAKERA_ERROR_MESSAGE"`,
		`if [ "${KAKERA_GID+set}" = "set" ]; then printf 'HAS_KAKERA_GID=1\n'; else printf 'HAS_KAKERA_GID=0\n'; fi`,
		`if [ "${KAKERA_ERROR_CODE+set}" = "set" ]; then printf 'HAS_KAKERA_ERROR_CODE=1\n'; else printf 'HAS_KAKERA_ERROR_CODE=0\n'; fi`,
		`printf 'LEAK_SECRET=%s\n' "$KAKERA_SECRET"`,
		`printf 'LEAK_RPC_SECRET=%s\n' "$KAKERA_RPC_SECRET"`,
		`printf 'LEAK_HTTP_PROXY=%s\n' "$HTTP_PROXY"`,
	}, "\n") + "\n"
	if err := os.WriteFile(scriptPath, []byte(content), 0o755); err != nil {
		t.Fatalf("write posix capture script: %v", err)
	}
	return scriptPath
}

func writeShellSleepScript(t *testing.T, dir string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		scriptPath := filepath.Join(dir, "slow.cmd")
		content := "@echo off\r\nping -n 6 127.0.0.1 >nul\r\n"
		if err := os.WriteFile(scriptPath, []byte(content), 0o755); err != nil {
			t.Fatalf("write windows slow script: %v", err)
		}
		return scriptPath
	}
	scriptPath := filepath.Join(dir, "slow.sh")
	content := "#!/bin/sh\nexec sleep 5\n"
	if err := os.WriteFile(scriptPath, []byte(content), 0o755); err != nil {
		t.Fatalf("write posix slow script: %v", err)
	}
	return scriptPath
}

func parseKeyValueLines(raw string) map[string]string {
	out := make(map[string]string)
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type blockingSleepClock struct {
	*recordingClock
	enterOnce sync.Once
	entered   chan struct{}
	release   chan struct{}
}

func newBlockingSleepClock() *blockingSleepClock {
	return &blockingSleepClock{
		recordingClock: newRecordingClock(),
		entered:        make(chan struct{}),
		release:        make(chan struct{}),
	}
}

func (c *blockingSleepClock) Sleep(ctx context.Context, d time.Duration) error {
	c.enterOnce.Do(func() { close(c.entered) })
	select {
	case <-c.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return c.recordingClock.Sleep(ctx, d)
}

func expectedWebhookSig(rawKey string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(rawKey))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func decodeWebhookEventName(t *testing.T, body []byte) string {
	t.Helper()
	var decoded struct {
		Name string `json:"name"`
	}
	if err := jsonv2.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal webhook body: %v", err)
	}
	return decoded.Name
}

func newRecordingWebhookServer(t *testing.T, mu *sync.Mutex, out *[]capturedWebhookReq) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		*out = append(*out, capturedWebhookReq{
			path:       r.URL.Path,
			hookHeader: r.Header.Get("X-Kakera-Hook"),
			customHdr:  r.Header.Get("X-Tag"),
			sigHeader:  r.Header.Get("X-Kakera-Signature-256"),
			body:       body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
}

func snapshotCapturedReqs(mu *sync.Mutex, src *[]capturedWebhookReq) []capturedWebhookReq {
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(*src)
}

func mustMakeTempSubdir(t *testing.T, base, name string) string {
	t.Helper()
	dir := filepath.Join(base, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	return dir
}

func mustDispatchAndFlush(t *testing.T, d *hook.Dispatcher, label string, events ...ports.HookEvent) {
	t.Helper()
	ctx := context.Background()
	for _, ev := range events {
		if err := d.Dispatch(ctx, ev); err != nil {
			t.Fatalf("Dispatch(%s/%s): %v", label, ev.Hook, err)
		}
	}
	if err := d.Flush(ctx); err != nil {
		t.Fatalf("Flush(%s): %v", label, err)
	}
}

func assertSwitchedWebhookReqs(t *testing.T, reqs []capturedWebhookReq) {
	t.Helper()
	if len(reqs) != 3 {
		t.Fatalf("received %d webhook calls, want 3", len(reqs))
	}
	if reqs[0].path != "/v1" || reqs[0].customHdr != "v1" || reqs[0].sigHeader != expectedWebhookSig("secret-v1", reqs[0].body) {
		t.Fatalf("req[0] = (path=%q tag=%q sig=%q), want /v1 signed with secret-v1", reqs[0].path, reqs[0].customHdr, reqs[0].sigHeader)
	}
	if reqs[1].path != "/v2" || reqs[1].customHdr != "v2" || reqs[1].sigHeader != expectedWebhookSig("secret-v2", reqs[1].body) {
		t.Fatalf("req[1] = (path=%q tag=%q sig=%q), want /v2 signed with secret-v2", reqs[1].path, reqs[1].customHdr, reqs[1].sigHeader)
	}
	if reqs[2].path != "/unsigned" || reqs[2].sigHeader != "" {
		t.Fatalf("req[2] = (path=%q sig=%q), want /unsigned with empty signature", reqs[2].path, reqs[2].sigHeader)
	}
}

func TestDispatcher_UpdateTargets_SwitchTargetsTimeoutAndSecret(t *testing.T) {
	defer goleak.VerifyNone(t)

	rootDir := t.TempDir()
	dirA := mustMakeTempSubdir(t, rootDir, "a")
	dirB := mustMakeTempSubdir(t, rootDir, "b")
	dirSleep := mustMakeTempSubdir(t, rootDir, "sleep")
	outA := filepath.Join(dirA, "out.txt")
	outB := filepath.Join(dirB, "out.txt")
	scriptA := writeShellCaptureScript(t, dirA, outA)
	scriptB := writeShellCaptureScript(t, dirB, outB)
	sleepScript := writeShellSleepScript(t, dirSleep)

	var mu sync.Mutex
	var received []capturedWebhookReq
	srv := newRecordingWebhookServer(t, &mu, &received)
	defer srv.Close()

	var logBuf syncBuffer
	d, err := hook.NewDispatcher(hook.Config{
		Clock:        sys.NewRealClock(),
		Logger:       slog.New(slog.NewTextHandler(&logBuf, nil)),
		Env:          sys.NewSystemEnv(),
		HTTPClient:   srv.Client(),
		Scripts:      map[fsm.HookKind]string{fsm.HookComplete: scriptA},
		ShellTimeout: 5 * time.Second,
		Webhooks: []hook.WebhookTarget{
			{URL: srv.URL + "/v1", Secret: secret.New("secret-v1"), Headers: map[string]string{"X-Tag": "v1"}},
		},
		Workers: 1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	if d.WebhookSecretsClearedForTest() {
		t.Fatal("expected active webhook secret to be valid before Close")
	}
	mustDispatchAndFlush(t, d, "v1", makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, ""))
	if _, err := os.Stat(outA); err != nil {
		t.Fatalf("expected scriptA output: %v", err)
	}

	if err := d.UpdateTargets(
		map[fsm.HookKind]string{fsm.HookComplete: scriptB},
		0,
		[]hook.WebhookTarget{
			{
				URL:     srv.URL + "/v2",
				Secret:  secret.New("secret-v2"),
				Headers: map[string]string{"X-Tag": "v2"},
				Events:  []fsm.HookKind{fsm.HookError},
			},
		},
	); err != nil {
		t.Fatalf("UpdateTargets(v2): %v", err)
	}
	mustDispatchAndFlush(t, d, "v2",
		makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, ""),
		makeTestHookEvent(t, fsm.HookError, task.ErrorUnknown, "boom"),
	)
	if _, err := os.Stat(outB); err != nil {
		t.Fatalf("expected scriptB output: %v", err)
	}

	if err := d.UpdateTargets(
		map[fsm.HookKind]string{fsm.HookStart: sleepScript},
		120*time.Millisecond,
		[]hook.WebhookTarget{{URL: srv.URL + "/unsigned", Secret: secret.None()}},
	); err != nil {
		t.Fatalf("UpdateTargets(unsigned): %v", err)
	}
	if !d.WebhookSecretsClearedForTest() {
		t.Fatal("expected WebhookSecretsClearedForTest() == true for unsigned webhook")
	}
	start := time.Now()
	mustDispatchAndFlush(t, d, "unsigned", makeTestHookEvent(t, fsm.HookStart, task.ErrorNone, ""))
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("updated shell timeout took too long: %s", elapsed)
	}
	if !strings.Contains(logBuf.String(), "shell script execution failed") {
		t.Fatalf("expected shell timeout log, got %q", logBuf.String())
	}
	assertSwitchedWebhookReqs(t, snapshotCapturedReqs(&mu, &received))

	if err := d.UpdateTargets(nil, 0, []hook.WebhookTarget{{URL: srv.URL + "/v3", Secret: secret.New("secret-v3")}}); err != nil {
		t.Fatalf("UpdateTargets(v3): %v", err)
	}
	if d.WebhookSecretsClearedForTest() {
		t.Fatal("expected WebhookSecretsClearedForTest() == false for /v3")
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !d.WebhookSecretsClearedForTest() {
		t.Fatal("expected WebhookSecretsClearedForTest() == true after Close")
	}
}

func TestDispatcher_UpdateTargets_FailClosedAndZeroSideEffects(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilDisp *hook.Dispatcher
	if err := nilDisp.UpdateTargets(nil, 0, nil); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("nil UpdateTargets = %v, want ErrInvalidDispatcher", err)
	}
	if err := nilDisp.UpdateTargets(nil, -time.Second, nil); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("nil UpdateTargets(invalid) = %v, want ErrInvalidDispatcher", err)
	}

	var zeroDisp hook.Dispatcher
	if err := zeroDisp.UpdateTargets(nil, 0, nil); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero UpdateTargets = %v, want ErrInvalidDispatcher", err)
	}
	if zeroDisp.IsValid() {
		t.Fatal("zero Dispatcher must remain invalid after UpdateTargets")
	}

	var mu sync.Mutex
	var received []capturedWebhookReq
	srv := newRecordingWebhookServer(t, &mu, &received)
	defer srv.Close()

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      newRecordingClock(),
		HTTPClient: srv.Client(),
		Webhooks:   []hook.WebhookTarget{{URL: srv.URL + "/keep", Secret: secret.New("keep-key")}},
		Workers:    1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	invalidCases := []struct {
		name     string
		scripts  map[fsm.HookKind]string
		timeout  time.Duration
		webhooks []hook.WebhookTarget
	}{
		{name: "negative-timeout", timeout: -time.Second},
		{name: "invalid-script-kind", scripts: map[fsm.HookKind]string{fsm.HookInvalid: "/bin/true"}},
		{name: "empty-script-path", scripts: map[fsm.HookKind]string{fsm.HookComplete: "   "}},
		{name: "crlf-script-path", scripts: map[fsm.HookKind]string{fsm.HookComplete: "/bin/true\n"}},
		{name: "empty-webhook-url", webhooks: []hook.WebhookTarget{{URL: ""}}},
		{name: "bad-scheme-redacted", webhooks: []hook.WebhookTarget{{URL: "ftp://u:secret99@example.com/cb"}}},
		{name: "negative-webhook-timeout", webhooks: []hook.WebhookTarget{{URL: srv.URL, Timeout: -time.Millisecond}}},
		{name: "negative-retry-wait", webhooks: []hook.WebhookTarget{{URL: srv.URL, RetryBaseWait: -time.Millisecond}}},
		{name: "invalid-header", webhooks: []hook.WebhookTarget{{URL: srv.URL, Headers: map[string]string{"X-Bad": "a\r\nb"}}}},
		{name: "invalid-event-filter", webhooks: []hook.WebhookTarget{{URL: srv.URL, Events: []fsm.HookKind{fsm.HookInvalid}}}},
	}
	for _, tc := range invalidCases {
		updateErr := d.UpdateTargets(tc.scripts, tc.timeout, tc.webhooks)
		if !errors.Is(updateErr, hook.ErrInvalidConfig) {
			t.Fatalf("%s: UpdateTargets = %v, want ErrInvalidConfig", tc.name, updateErr)
		}
		if strings.Contains(updateErr.Error(), "secret99") {
			t.Fatalf("%s: UpdateTargets error leaked secret: %v", tc.name, updateErr)
		}
	}

	if err := d.Dispatch(context.Background(), makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")); err != nil {
		t.Fatalf("Dispatch after invalid updates: %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	reqs := snapshotCapturedReqs(&mu, &received)
	if len(reqs) != 1 || reqs[0].path != "/keep" || reqs[0].sigHeader != expectedWebhookSig("keep-key", reqs[0].body) {
		t.Fatalf("state mutated after invalid updates: got %d reqs (%+v)", len(reqs), reqs)
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := d.UpdateTargets(nil, 0, nil); !errors.Is(err, hook.ErrDispatcherClosed) {
		t.Fatalf("closed UpdateTargets = %v, want ErrDispatcherClosed", err)
	}
	if d.IsValid() {
		t.Fatal("closed Dispatcher must remain invalid")
	}
}

func TestDispatcher_UpdateTargets_CallerAliasing(t *testing.T) {
	defer goleak.VerifyNone(t)

	dir := t.TempDir()
	outFile := filepath.Join(dir, "alias.txt")
	scriptPath := writeShellCaptureScript(t, dir, outFile)

	var mu sync.Mutex
	var received []capturedWebhookReq
	srv := newRecordingWebhookServer(t, &mu, &received)
	defer srv.Close()

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      newRecordingClock(),
		Env:        sys.NewSystemEnv(),
		HTTPClient: srv.Client(),
		Workers:    1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	scripts := map[fsm.HookKind]string{fsm.HookComplete: scriptPath}
	headers := map[string]string{"X-Tag": "orig"}
	events := []fsm.HookKind{fsm.HookComplete}
	webhooks := []hook.WebhookTarget{{URL: srv.URL + "/orig", Headers: headers, Events: events}}

	if err := d.UpdateTargets(scripts, 5*time.Second, webhooks); err != nil {
		t.Fatalf("UpdateTargets: %v", err)
	}

	delete(scripts, fsm.HookComplete)
	scripts[fsm.HookStart] = "/nonexistent-script"
	headers["X-Tag"] = "mutated"
	events[0] = fsm.HookStop
	webhooks[0].URL = srv.URL + "/mutated"

	ctx := context.Background()
	for _, kind := range []fsm.HookKind{fsm.HookComplete, fsm.HookStart, fsm.HookStop} {
		if err := d.Dispatch(ctx, makeTestHookEvent(t, kind, task.ErrorNone, "")); err != nil {
			t.Fatalf("Dispatch(%s): %v", kind, err)
		}
	}
	if err := d.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	if _, err := os.Stat(outFile); err != nil {
		t.Fatalf("expected original script output: %v", err)
	}
	reqs := snapshotCapturedReqs(&mu, &received)
	if len(reqs) != 1 || reqs[0].path != "/orig" || reqs[0].customHdr != "orig" || reqs[0].hookHeader != "on-download-complete" {
		t.Fatalf("caller mutation affected snapshot: got %+v", reqs)
	}
}

func TestDispatcher_UpdateTargets_QueuedAndRetryRetainsSnapshot(t *testing.T) {
	defer goleak.VerifyNone(t)

	var mu sync.Mutex
	var received []capturedWebhookReq
	var v1Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, capturedWebhookReq{
			path:      r.URL.Path,
			sigHeader: r.Header.Get("X-Kakera-Signature-256"),
			body:      body,
		})
		mu.Unlock()
		if r.URL.Path == "/v1" && v1Calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	clk := newBlockingSleepClock()
	d, err := hook.NewDispatcher(hook.Config{
		Clock:      clk,
		HTTPClient: srv.Client(),
		Webhooks: []hook.WebhookTarget{
			{
				URL:           srv.URL + "/v1",
				Secret:        secret.New("key-v1"),
				RetryPolicy:   hook.FixedRetries(1),
				RetryBaseWait: 10 * time.Millisecond,
			},
		},
		QueueSize: 4,
		Workers:   1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	ev1 := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	ev1.Name = "ev1"
	if err := d.Dispatch(ctx, ev1); err != nil {
		t.Fatalf("Dispatch(ev1): %v", err)
	}
	<-clk.entered

	ev2 := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	ev2.Name = "ev2"
	if err := d.Dispatch(ctx, ev2); err != nil {
		t.Fatalf("Dispatch(ev2): %v", err)
	}

	if err := d.UpdateTargets(nil, 0, []hook.WebhookTarget{
		{URL: srv.URL + "/v2", Secret: secret.New("key-v2")},
	}); err != nil {
		t.Fatalf("UpdateTargets(v2): %v", err)
	}

	ev3 := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	ev3.Name = "ev3"
	if err := d.Dispatch(ctx, ev3); err != nil {
		t.Fatalf("Dispatch(ev3): %v", err)
	}

	close(clk.release)
	if err := d.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	reqs := snapshotCapturedReqs(&mu, &received)
	if len(reqs) != 4 {
		t.Fatalf("received %d requests, want 4", len(reqs))
	}
	want := []struct {
		name string
		path string
		key  string
	}{
		{"ev1", "/v1", "key-v1"},
		{"ev1", "/v1", "key-v1"},
		{"ev2", "/v1", "key-v1"},
		{"ev3", "/v2", "key-v2"},
	}
	for i, w := range want {
		gotName := decodeWebhookEventName(t, reqs[i].body)
		if gotName != w.name || reqs[i].path != w.path || reqs[i].sigHeader != expectedWebhookSig(w.key, reqs[i].body) {
			t.Fatalf("req[%d] = (name=%q path=%q sigMatch=%v), want (%q, %q, key=%q)",
				i, gotName, reqs[i].path, reqs[i].sigHeader == expectedWebhookSig(w.key, reqs[i].body), w.name, w.path, w.key)
		}
	}
}

func TestDispatcher_UpdateTargets_ClearToNilPreservesQueued(t *testing.T) {
	defer goleak.VerifyNone(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var bodies [][]byte
	var count atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		if count.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      newRecordingClock(),
		HTTPClient: srv.Client(),
		Webhooks:   []hook.WebhookTarget{{URL: srv.URL + "/v1", Secret: secret.New("s1")}},
		QueueSize:  1,
		Workers:    1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	ev1 := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	ev1.Name = "ev1"
	if err := d.Dispatch(ctx, ev1); err != nil {
		t.Fatalf("Dispatch(ev1): %v", err)
	}
	<-started

	ev2 := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	ev2.Name = "ev2"
	if err := d.Dispatch(ctx, ev2); err != nil {
		t.Fatalf("Dispatch(ev2): %v", err)
	}

	if err := d.UpdateTargets(nil, 0, nil); err != nil {
		t.Fatalf("UpdateTargets(nil): %v", err)
	}
	if !d.WebhookSecretsClearedForTest() {
		t.Fatal("expected WebhookSecretsClearedForTest() == true after clearing targets")
	}

	ev3 := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	ev3.Name = "ev3"
	if err := d.Dispatch(ctx, ev3); err != nil {
		t.Fatalf("Dispatch(ev3): %v", err)
	}

	close(release)
	if err := d.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	mu.Lock()
	gotBodies := slices.Clone(bodies)
	mu.Unlock()
	gotNames := make([]string, len(gotBodies))
	for i, body := range gotBodies {
		gotNames[i] = decodeWebhookEventName(t, body)
	}
	if !slices.Equal(gotNames, []string{"ev1", "ev2"}) {
		t.Fatalf("delivered names = %v, want [ev1 ev2]", gotNames)
	}
}

func isUnexpectedHookErr(err error, allowClosed bool) bool {
	if err == nil {
		return false
	}
	return !allowClosed || !errors.Is(err, hook.ErrDispatcherClosed)
}

func runConcurrentHookUpdater(d *hook.Dispatcher, targetA, targetB hook.WebhookTarget, iters int, allowClosed bool) error {
	for i := range iters {
		var err error
		switch i % 4 {
		case 0:
			err = d.UpdateTargets(nil, 0, []hook.WebhookTarget{targetA})
		case 1:
			err = d.UpdateTargets(nil, time.Second, []hook.WebhookTarget{targetB})
		case 2:
			err = d.UpdateTargets(nil, 0, nil)
		default:
			badErr := d.UpdateTargets(nil, -time.Second, nil)
			if !errors.Is(badErr, hook.ErrInvalidConfig) && isUnexpectedHookErr(badErr, allowClosed) {
				return fmt.Errorf("expected ErrInvalidConfig, got %w", badErr)
			}
			continue
		}
		if isUnexpectedHookErr(err, allowClosed) {
			return err
		}
	}
	return nil
}

func runConcurrentHookDispatchLoop(ctx context.Context, d *hook.Dispatcher, ev ports.HookEvent, iters int, allowClosed bool) error {
	for range iters {
		if err := d.Dispatch(ctx, ev); isUnexpectedHookErr(err, allowClosed) {
			return err
		}
	}
	return nil
}

func runConcurrentHookFlushLoop(ctx context.Context, d *hook.Dispatcher, iters int, allowClosed bool) error {
	for range iters {
		if err := d.Flush(ctx); isUnexpectedHookErr(err, allowClosed) {
			return err
		}
	}
	return nil
}

func runConcurrentHookOps(d *hook.Dispatcher, targetA, targetB hook.WebhookTarget, ev ports.HookEvent) error {
	return conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 3 {
			if err := n.Go(func(wCtx context.Context) error {
				return runConcurrentHookDispatchLoop(wCtx, d, ev, 40, false)
			}); err != nil {
				return err
			}
		}
		if err := n.Go(func(_ context.Context) error {
			return runConcurrentHookUpdater(d, targetA, targetB, 40, false)
		}); err != nil {
			return err
		}
		return n.Go(func(wCtx context.Context) error {
			return runConcurrentHookFlushLoop(wCtx, d, 15, false)
		})
	})
}

func runConcurrentHookCloseRace(d *hook.Dispatcher, targetA, targetB hook.WebhookTarget, ev ports.HookEvent) error {
	return conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(wCtx context.Context) error {
			return runConcurrentHookDispatchLoop(wCtx, d, ev, 20, true)
		}); err != nil {
			return err
		}
		if err := n.Go(func(_ context.Context) error {
			return runConcurrentHookUpdater(d, targetA, targetB, 20, true)
		}); err != nil {
			return err
		}
		if err := n.Go(func(wCtx context.Context) error {
			return runConcurrentHookFlushLoop(wCtx, d, 10, true)
		}); err != nil {
			return err
		}
		return n.Go(func(_ context.Context) error {
			return d.Close()
		})
	})
}

func TestDispatcher_UpdateTargets_ConcurrentDispatchFlushClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	targetA := hook.WebhookTarget{URL: srv.URL + "/a", Secret: secret.New("key-a"), RetryPolicy: hook.NoRetries()}
	targetB := hook.WebhookTarget{URL: srv.URL + "/b", Secret: secret.None(), RetryPolicy: hook.NoRetries()}
	ev := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      newRecordingClock(),
		HTTPClient: srv.Client(),
		Webhooks:   []hook.WebhookTarget{targetA},
		QueueSize:  64,
		Workers:    4,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	if err := runConcurrentHookOps(d, targetA, targetB, ev); err != nil {
		t.Fatalf("concurrent Dispatch/UpdateTargets/Flush: %v", err)
	}
	if err := runConcurrentHookCloseRace(d, targetA, targetB, ev); err != nil {
		t.Fatalf("concurrent Close race: %v", err)
	}
	if d.IsValid() {
		t.Fatal("Dispatcher must be invalid after Close")
	}
	if !d.WebhookSecretsClearedForTest() {
		t.Fatal("expected WebhookSecretsClearedForTest() == true after Close")
	}
}

func TestShellAndWebhookHook_CategoryAndTags(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertShellHookTaxonomyEnv(t)
	assertWebhookHookTaxonomyJSON(t)
}

func assertShellHookTaxonomyEnv(t *testing.T) {
	t.Helper()
	rootDir := t.TempDir()
	dirWith := mustMakeTempSubdir(t, rootDir, "with")
	dirEmpty := mustMakeTempSubdir(t, rootDir, "empty")
	outWith := filepath.Join(dirWith, "with.txt")
	outEmpty := filepath.Join(dirEmpty, "empty.txt")
	scriptWith := writeShellCaptureScript(t, dirWith, outWith)
	scriptEmpty := writeShellCaptureScript(t, dirEmpty, outEmpty)

	cat, err := task.ParseCategoryName("movies/4k")
	if err != nil {
		t.Fatal(err)
	}
	t4k, _ := task.ParseTagName("4k")
	tHDR, _ := task.ParseTagName("hdr")

	d, err := hook.NewDispatcher(hook.Config{
		Clock:        sys.NewRealClock(),
		Env:          sys.NewSystemEnv(),
		ShellTimeout: 5 * time.Second,
		Scripts: map[fsm.HookKind]string{
			fsm.HookComplete: scriptWith,
			fsm.HookStart:    scriptEmpty,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	evWith := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	evWith.Category = algebraic.Some(cat)
	evWith.Tags = []task.TagName{t4k, tHDR}
	evEmpty := makeTestHookEvent(t, fsm.HookStart, task.ErrorNone, "")

	if err := d.Dispatch(context.Background(), evWith); err != nil {
		t.Fatal(err)
	}
	if err := d.Dispatch(context.Background(), evEmpty); err != nil {
		t.Fatal(err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	rawWith, err := os.ReadFile(outWith)
	if err != nil {
		t.Fatal(err)
	}
	kvWith := parseKeyValueLines(string(rawWith))
	if kvWith["KAKERA_CATEGORY"] != "movies/4k" || kvWith["KAKERA_TAGS"] != "4k,hdr" {
		t.Fatalf("shell env with taxonomy = (cat=%q tags=%q), want (movies/4k, 4k,hdr)", kvWith["KAKERA_CATEGORY"], kvWith["KAKERA_TAGS"])
	}

	rawEmpty, err := os.ReadFile(outEmpty)
	if err != nil {
		t.Fatal(err)
	}
	kvEmpty := parseKeyValueLines(string(rawEmpty))
	if kvEmpty["KAKERA_CATEGORY"] != "" || kvEmpty["KAKERA_TAGS"] != "" {
		t.Fatalf("shell env without taxonomy = (cat=%q tags=%q), want empty strings", kvEmpty["KAKERA_CATEGORY"], kvEmpty["KAKERA_TAGS"])
	}
}

func assertWebhookHookTaxonomyJSON(t *testing.T) {
	t.Helper()
	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := jsonv2.Unmarshal(body, &m); err == nil {
			mu.Lock()
			payloads = append(payloads, m)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      newRecordingClock(),
		HTTPClient: srv.Client(),
		Webhooks: []hook.WebhookTarget{
			{URL: srv.URL, RetryPolicy: hook.NoRetries()},
		},
		Workers: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	cat, _ := task.ParseCategoryName("movies/4k")
	t4k, _ := task.ParseTagName("4k")
	tHDR, _ := task.ParseTagName("hdr")

	evWith := makeTestHookEvent(t, fsm.HookComplete, task.ErrorNone, "")
	evWith.Category = algebraic.Some(cat)
	evWith.Tags = []task.TagName{t4k, tHDR}
	evEmpty := makeTestHookEvent(t, fsm.HookStart, task.ErrorNone, "")

	if err := d.Dispatch(context.Background(), evWith); err != nil {
		t.Fatal(err)
	}
	if err := d.Dispatch(context.Background(), evEmpty); err != nil {
		t.Fatal(err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("received %d webhook payloads, want 2", len(payloads))
	}
	with := payloads[0]
	if with["category"] != "movies/4k" {
		t.Fatalf("webhook category = %v, want movies/4k", with["category"])
	}
	gotTags, ok := with["tags"].([]any)
	if !ok || len(gotTags) != 2 || gotTags[0] != "4k" || gotTags[1] != "hdr" {
		t.Fatalf("webhook tags = %#v, want [4k hdr]", with["tags"])
	}

	empty := payloads[1]
	if _, exists := empty["category"]; exists {
		t.Fatalf("empty webhook category should be omitted, got %#v", empty["category"])
	}
	emptyTags, ok := empty["tags"].([]any)
	if !ok || len(emptyTags) != 0 {
		t.Fatalf("empty webhook tags = %#v, want non-nil empty []", empty["tags"])
	}
}

func TestDispatcher_Webhook_LargeTaskIDPrecisionAndErrorKindContract(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		mu   sync.Mutex
		body []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		body = b
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d, err := hook.NewDispatcher(hook.Config{
		Clock:      newRecordingClock(),
		HTTPClient: srv.Client(),
		Webhooks:   []hook.WebhookTarget{{URL: srv.URL, RetryPolicy: hook.NoRetries()}},
		Workers:    1,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	defer func() { _ = d.Close() }()

	ev := makeTestHookEvent(t, fsm.HookError, task.ErrorTimeout, "dial timed out")
	ev.TaskID = task.TaskID((1 << 55) + 0x1234)

	if err := d.Dispatch(context.Background(), ev); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	mu.Lock()
	raw := slices.Clone(body)
	mu.Unlock()

	var rawMap map[string]any
	if err := jsonv2.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("unmarshal raw webhook map: %v", err)
	}
	if _, hasGID := rawMap["gid"]; hasGID {
		t.Fatalf("webhook payload must not contain legacy gid key: %s", string(raw))
	}
	if _, hasCode := rawMap["error_code"]; hasCode {
		t.Fatalf("webhook payload must not contain legacy error_code key: %s", string(raw))
	}

	var decoded struct {
		Hook      string   `json:"hook"`
		TaskID    string   `json:"task_id"`
		Name      string   `json:"name"`
		Category  string   `json:"category,omitempty"`
		Tags      []string `json:"tags"`
		TargetDir string   `json:"target_dir"`
		Files     []struct {
			Index           int    `json:"index"`
			Path            string `json:"path"`
			RelPath         string `json:"rel_path"`
			Length          int64  `json:"length"`
			CompletedLength int64  `json:"completed_length"`
			Selected        bool   `json:"selected"`
		} `json:"files"`
		ErrorKind    string `json:"error_kind"`
		ErrorMessage string `json:"error_message"`
		OccurredAt   string `json:"occurred_at"`
	}
	if err := jsonv2.Unmarshal(raw, &decoded, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("strict unmarshal webhook JSON: %v (raw=%s)", err, string(raw))
	}
	if decoded.TaskID != "0080000000001234" {
		t.Fatalf("webhook task_id = %q, want %q", decoded.TaskID, "0080000000001234")
	}
	if decoded.ErrorKind != "timeout" {
		t.Fatalf("webhook error_kind = %q, want %q", decoded.ErrorKind, "timeout")
	}
	if len(decoded.Files) != 2 || decoded.Files[0].Index != 0 || decoded.Files[1].Index != 1 {
		t.Fatalf("webhook files = %+v, want 0-based indexes [0, 1]", decoded.Files)
	}
}
