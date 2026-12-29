package cli_test

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

const testTaskID = "0123456789abcdef"

func TestParseArgsAddCommand(t *testing.T) {
	defer goleak.VerifyNone(t)

	addCmd, err := cli.ParseArgs([]string{
		"add",
		"https://example.com/a.iso",
		"https://mirror.example.com/a.iso",
		"--dir", "/downloads",
		"--out", "ubuntu.iso",
		"--header", "Referer: https://example.com",
		"-H", "User-Agent: kakeraTest/1.0",
		"--split", "16",
		"--max-download-limit", "10M",
		"--proxy-override", "direct",
		"--bt-sequential",
		"--check-certificate=false",
		"--position", "0",
		"--paused",
		"--api-url", "http://127.0.0.1:6801/",
		"--token", "my-token",
		"--json",
		"--color", "always",
		"--timeout", "30s",
	})
	if err != nil {
		t.Fatalf("ParseArgs(add) error: %v", err)
	}

	if addCmd.Kind != cli.CommandAdd {
		t.Fatalf("Kind = %v, want CommandAdd", addCmd.Kind)
	}
	if len(addCmd.Add.URIs) != 2 || addCmd.Add.URIs[0] != "https://example.com/a.iso" || addCmd.Add.URIs[1] != "https://mirror.example.com/a.iso" {
		t.Fatalf("Add.URIs = %v", addCmd.Add.URIs)
	}
	assertOptionEqual(t, "Dir", addCmd.Add.Dir, "/downloads")
	assertOptionEqual(t, "Out", addCmd.Add.Out, "ubuntu.iso")
	assertOptionEqual(t, "Split", addCmd.Add.Split, 16)
	assertOptionEqual(t, "BTSequential", addCmd.Add.BTSequential, true)
	assertOptionEqual(t, "CheckCertificate", addCmd.Add.CheckCertificate, false)
	assertOptionEqual(t, "Position", addCmd.Add.Position, 0)
	assertOptionEqual(t, "Paused", addCmd.Add.Paused, true)
	po, ok := addCmd.Add.ProxyOverride.Get()
	if !ok || !po.IsDirect() {
		t.Fatalf("ProxyOverride = (%v, %v), want direct", po, ok)
	}
	rate, ok := addCmd.Add.MaxDownloadLimit.Get()
	if !ok || rate.BytesPerSec() != 10*1024*1024 {
		t.Fatalf("MaxDownloadLimit = (%v, %v), want 10MiB/s", rate, ok)
	}
	if len(addCmd.Add.Headers) != 2 {
		t.Fatalf("Headers = %v, want 2 headers", addCmd.Add.Headers)
	}
	assertOptionEqual(t, "APIURL", addCmd.Add.Client.APIURL, "http://127.0.0.1:6801")
	assertOptionEqual(t, "Token", addCmd.Add.Client.Token, "my-token")
	if !addCmd.Add.Client.JSON || addCmd.Add.Client.Color != termstyle.ColorModeAlways {
		t.Fatalf("Client flags mismatch: json=%v color=%v", addCmd.Add.Client.JSON, addCmd.Add.Client.Color)
	}
	if addCmd.Add.Client.ResolveTimeout() != 30*time.Second {
		t.Fatalf("ResolveTimeout = %v, want 30s", addCmd.Add.Client.ResolveTimeout())
	}
}

func TestParseArgsLSStatusControlAndTUI(t *testing.T) {
	defer goleak.VerifyNone(t)

	lsCmd, err := cli.ParseArgs([]string{
		"ls", "--q", "ubuntu", "--state", "waiting,active", "--protocol", "http,bt", "--limit", "25", "--offset", "5", "--color", "never",
	})
	if err != nil {
		t.Fatalf("ParseArgs(ls) error: %v", err)
	}
	if lsCmd.Kind != cli.CommandLS || lsCmd.LS.Query != "ubuntu" || lsCmd.LS.State != "pending,active" || lsCmd.LS.Protocol != "http,bt" {
		t.Fatalf("unexpected LS: %+v", lsCmd.LS)
	}
	assertOptionEqual(t, "Limit", lsCmd.LS.Limit, 25)
	assertOptionEqual(t, "Offset", lsCmd.LS.Offset, 5)
	if lsCmd.LS.Client.Color != termstyle.ColorModeNever {
		t.Fatalf("LS Color = %v, want never", lsCmd.LS.Client.Color)
	}

	stCmd, err := cli.ParseArgs([]string{"status", strings.ToUpper(testTaskID), "--secret", "sec-1"})
	if err != nil {
		t.Fatalf("ParseArgs(status) error: %v", err)
	}
	if stCmd.Kind != cli.CommandStatus || stCmd.Status.ID != testTaskID {
		t.Fatalf("unexpected Status: %+v", stCmd.Status)
	}
	assertOptionEqual(t, "Status Token", stCmd.Status.Client.Token, "sec-1")

	pauseCmd, err := cli.ParseArgs([]string{"pause", testTaskID, "--force"})
	if err != nil {
		t.Fatalf("ParseArgs(pause) error: %v", err)
	}
	if pauseCmd.Kind != cli.CommandPause || pauseCmd.Pause.ID != testTaskID || !pauseCmd.Pause.Force {
		t.Fatalf("unexpected Pause: %+v", pauseCmd.Pause)
	}

	resumeCmd, err := cli.ParseArgs([]string{"resume", testTaskID})
	if err != nil {
		t.Fatalf("ParseArgs(resume) error: %v", err)
	}
	if resumeCmd.Kind != cli.CommandResume || resumeCmd.Resume.ID != testTaskID {
		t.Fatalf("unexpected Resume: %+v", resumeCmd.Resume)
	}

	hsCmd, err := cli.ParseArgs([]string{"hotswap", testTaskID, "https://fresh.example.com/a.iso", "-H", "Referer: https://fresh.example.com"})
	if err != nil {
		t.Fatalf("ParseArgs(hotswap) error: %v", err)
	}
	if hsCmd.Kind != cli.CommandHotSwap || hsCmd.HotSwap.ID != testTaskID || len(hsCmd.HotSwap.URIs) != 1 || len(hsCmd.HotSwap.Headers) != 1 {
		t.Fatalf("unexpected HotSwap: %+v", hsCmd.HotSwap)
	}

	tuiCmd, err := cli.ParseArgs([]string{"tui", "--refresh", "500ms", "--color", "never"})
	if err != nil {
		t.Fatalf("ParseArgs(tui) error: %v", err)
	}
	if tuiCmd.Kind != cli.CommandTUI || tuiCmd.TUI.ResolveRefresh() != 500*time.Millisecond {
		t.Fatalf("unexpected TUI: %+v", tuiCmd.TUI)
	}
}

func TestParseArgsClientErrorsAndSecretRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const canary = "ClientSecretCanary4242"
	cases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "add missing uri", args: []string{"add"}, wantErr: cli.ErrInvalidArgs},
		{name: "add invalid split", args: []string{"add", "--split", "0", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add invalid rate", args: []string{"add", "--max-download-limit", "bad", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add invalid header redacts secret", args: []string{"add", "--header", "Authorization Bearer " + canary, "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add invalid proxy-override redacts secret", args: []string{"add", "--proxy-override", "ftp://user:" + canary + "@proxy:8080", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add control char token redacts secret", args: []string{"add", "--token", canary + "\nbad", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add control char secret redacts secret", args: []string{"add", "--secret", canary + "\nbad", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add removed rpc-secret rejected and redacted", args: []string{"add", "--rpc-secret=" + canary, "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add dashed token flag error redacts secret", args: []string{"add", "---token=" + canary, "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add invalid api-url redacts creds", args: []string{"add", "--api-url", "ftp://user:" + canary + "@host:6800", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add invalid color", args: []string{"add", "--color", "rainbow", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "add invalid timeout", args: []string{"add", "--timeout", "1ms", "https://example.com/a"}, wantErr: cli.ErrInvalidFlag},
		{name: "ls unexpected positional", args: []string{"ls", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "ls invalid state", args: []string{"ls", "--state", "bogus"}, wantErr: cli.ErrInvalidFlag},
		{name: "ls invalid protocol", args: []string{"ls", "--protocol", "gopher"}, wantErr: cli.ErrInvalidFlag},
		{name: "ls invalid limit", args: []string{"ls", "--limit", "0"}, wantErr: cli.ErrInvalidFlag},
		{name: "ls negative offset", args: []string{"ls", "--offset", "-1"}, wantErr: cli.ErrInvalidFlag},
		{name: "status missing id", args: []string{"status"}, wantErr: cli.ErrInvalidArgs},
		{name: "status bad id traversal", args: []string{"status", "../stats"}, wantErr: cli.ErrInvalidArgs},
		{name: "status bad id leading high nibble", args: []string{"status", "8000000000000000"}, wantErr: cli.ErrInvalidArgs},
		{name: "status bad id all zero", args: []string{"status", "0000000000000000"}, wantErr: cli.ErrInvalidArgs},
		{name: "status extra arg", args: []string{"status", testTaskID, "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "pause missing id", args: []string{"pause"}, wantErr: cli.ErrInvalidArgs},
		{name: "resume missing id", args: []string{"resume"}, wantErr: cli.ErrInvalidArgs},
		{name: "hotswap missing uri", args: []string{"hotswap", testTaskID}, wantErr: cli.ErrInvalidArgs},
		{name: "hotswap bad id", args: []string{"hotswap", "bad", "https://example.com/a"}, wantErr: cli.ErrInvalidArgs},
		{name: "tui unexpected arg", args: []string{"tui", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "tui refresh too small", args: []string{"tui", "--refresh", "5ms"}, wantErr: cli.ErrInvalidFlag},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := cli.ParseArgs(tc.args)
			if err == nil {
				t.Fatalf("ParseArgs(%v) succeeded; want %v", tc.args, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) error = %v, want %v", tc.args, err, tc.wantErr)
			}
			if cmd.Kind != cli.CommandInvalid {
				t.Fatalf("Kind = %v, want CommandInvalid", cmd.Kind)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error leaked secret canary: %q", err.Error())
			}
		})
	}
}

func TestAPIClientFailClosedAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.APIClient
	if zero.IsValid() {
		t.Fatal("zero APIClient must not be valid")
	}
	if _, err := zero.GetStats(context.Background()); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.GetStats err = %v, want ErrInvalidAPIConfig", err)
	}
	if err := zero.StreamEvents(context.Background(), func(cli.SSEEvent) error { return nil }); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.StreamEvents err = %v, want ErrInvalidAPIConfig", err)
	}
	zero.Close()

	if _, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: "ftp://127.0.0.1:6800"}); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("bad scheme err = %v, want ErrInvalidAPIConfig", err)
	}
	const canary = "SuperSecretToken9988"
	if _, err := cli.NewAPIClient(cli.APIClientConfig{Token: canary + "\r\n"}); !errors.Is(err, cli.ErrInvalidAPIConfig) || strings.Contains(err.Error(), canary) {
		t.Fatalf("bad token err = %v (must wrap ErrInvalidAPIConfig and not leak canary)", err)
	}
}

type mockAPIState struct {
	mu          sync.Mutex
	wantToken   string
	lastMethod  string
	lastPath    string
	lastQuery   string
	lastAuth    string
	lastBodyRaw string
	lastAddReq  cli.AddTaskRequest
	lastSwapReq cli.HotSwapRequest
	task        cli.TaskDTO
	stats       cli.StatsDTO
	taskOptions cli.TaskOptionsResponse
}

func (s *mockAPIState) handleRequest(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.lastMethod = r.Method
	s.lastPath = r.URL.Path
	s.lastQuery = r.URL.RawQuery
	s.lastAuth = r.Header.Get("Authorization")
	wantToken := s.wantToken
	taskSnap := s.task
	statsSnap := s.stats
	optsSnap := s.taskOptions
	s.mu.Unlock()

	if wantToken != "" && r.Header.Get("Authorization") != "Bearer "+wantToken {
		writeMockJSON(w, http.StatusUnauthorized, map[string]string{
			"code":    "unauthorized",
			"message": "bad bearer token: Bearer " + wantToken,
		})
		return
	}

	s.dispatchAuthedRequest(w, r, taskSnap, statsSnap, optsSnap)
}

func (s *mockAPIState) dispatchAuthedRequest(
	w http.ResponseWriter,
	r *http.Request,
	taskSnap cli.TaskDTO,
	statsSnap cli.StatsDTO,
	optsSnap cli.TaskOptionsResponse,
) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/stats":
		writeMockJSON(w, http.StatusOK, statsSnap)
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks":
		writeMockJSON(w, http.StatusOK, cli.TaskListDTO{Total: 1, Items: []cli.TaskDTO{taskSnap}})
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks":
		s.handleAddTask(w, r, taskSnap)
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID:
		writeMockJSON(w, http.StatusOK, taskSnap)
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID+"/options":
		writeMockJSON(w, http.StatusOK, optsSnap)
	case r.Method == http.MethodPatch && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID+"/options":
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.lastBodyRaw = string(raw)
		s.mu.Unlock()
		writeMockJSON(w, http.StatusOK, optsSnap)
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID+"/pause":
		writeMockJSON(w, http.StatusOK, cli.StatusResponse{Status: "ok"})
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID+"/resume":
		writeMockJSON(w, http.StatusOK, cli.StatusResponse{Status: "ok"})
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID+"/hotswap":
		s.handleHotSwap(w, r, taskSnap)
	case r.Method == http.MethodDelete && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID:
		writeMockJSON(w, http.StatusOK, cli.StatusResponse{Status: "ok"})
	default:
		writeMockJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "not found"})
	}
}

func (s *mockAPIState) handleAddTask(w http.ResponseWriter, r *http.Request, taskSnap cli.TaskDTO) {
	raw, _ := io.ReadAll(r.Body)
	var req cli.AddTaskRequest
	if err := jsonv2.Unmarshal(raw, &req); err != nil {
		writeMockJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_json", "message": err.Error()})
		return
	}
	s.mu.Lock()
	s.lastBodyRaw = string(raw)
	s.lastAddReq = req
	s.mu.Unlock()
	writeMockJSON(w, http.StatusCreated, taskSnap)
}

func (s *mockAPIState) handleHotSwap(w http.ResponseWriter, r *http.Request, taskSnap cli.TaskDTO) {
	raw, _ := io.ReadAll(r.Body)
	var req cli.HotSwapRequest
	_ = jsonv2.Unmarshal(raw, &req)
	s.mu.Lock()
	s.lastBodyRaw = string(raw)
	s.lastSwapReq = req
	s.mu.Unlock()
	taskSnap.URIs = req.URIs
	writeMockJSON(w, http.StatusOK, taskSnap)
}

func writeMockJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = jsonv2.MarshalWrite(w, v)
}

func newMockAPIServer(t *testing.T, state *mockAPIState) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(state.handleRequest))
}

func sampleTaskDTO() cli.TaskDTO {
	return cli.TaskDTO{
		ID:       testTaskID,
		Protocol: "http",
		State:    "active",
		Name:     "ubuntu-24.04.iso",
		URIs:     []string{"https://user:secretpass@mirror.example.com/ubuntu.iso?token=secretquery"},
		Dir:      "/downloads",
		Progress: cli.TaskProgressDTO{
			TotalLength:     1024 * 1024 * 100,
			CompletedLength: 1024 * 1024 * 50,
		},
		Metrics: cli.TaskMetricsDTO{
			DownloadSpeed: 1024 * 1024 * 12,
			UploadSpeed:   0,
			Connections:   8,
		},
		CreatedAt: "2026-12-13T10:00:00Z",
		UpdatedAt: "2026-12-13T10:01:00Z",
		Files: []cli.TaskFileDTO{
			{Index: 0, Path: "ubuntu-24.04.iso", Length: 1024 * 1024 * 100, CompletedLength: 1024 * 1024 * 50, Selected: true},
		},
	}
}

func setupClientHarness(t *testing.T, secretToken string) (*mockAPIState, *httptest.Server, func(string) (string, bool)) {
	t.Helper()
	g := option.DefaultGlobalOptions()
	state := &mockAPIState{
		wantToken: secretToken,
		task:      sampleTaskDTO(),
		stats: cli.StatsDTO{
			DownloadSpeed:          12 * 1024 * 1024,
			EffectiveDownloadLimit: 20 * 1024 * 1024,
			EffectiveUploadLimit:   5 * 1024 * 1024,
			ActiveConnections:      8,
			NumActive:              1,
		},
		taskOptions: cli.TaskOptionsResponse{
			Effective: cli.EffectiveTaskOptionsViewDTO{
				ProxyOverride:          algebraic.Some("http://[REDACTED]@proxy.local:8080"),
				MaxConnectionPerServer: g.MaxConnectionPerServer,
				Split:                  g.Split,
				MinSplitSize:           g.MinSplitSize,
				MaxDownloadLimit:       g.MaxDownloadLimit,
				MaxUploadLimit:         g.MaxUploadLimit,
				Header:                 []string{},
				SeedTime:               g.SeedTime,
				MaxTries:               g.MaxTries,
				RetryWait:              g.RetryWait,
				Timeout:                g.Timeout,
				ConnectTimeout:         g.ConnectTimeout,
				LowestSpeedLimit:       g.LowestSpeedLimit,
				AutoFileRenaming:       g.AutoFileRenaming,
				Continue:               g.Continue,
				CheckCertificate:       g.CheckCertificate,
			},
			Overrides: cli.TaskOptionsViewDTO{
				Split:         algebraic.Some(8),
				ProxyOverride: algebraic.Some("http://[REDACTED]@proxy.local:8080"),
			},
		},
	}
	ts := newMockAPIServer(t, state)

	envMap := map[string]string{
		cli.EnvAPIURL: ts.URL,
		cli.EnvSecret: secretToken,
	}
	return state, ts, func(k string) (string, bool) {
		v, ok := envMap[k]
		return v, ok
	}
}

func TestRunClientCommandAddAndLS(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "TokenFixture999"
	state, ts, lookupEnv := setupClientHarness(t, secretToken)
	defer ts.Close()
	ctx := context.Background()

	addCmd, err := cli.ParseArgs([]string{
		"add", "https://example.com/ubuntu.iso",
		"--dir", "/downloads", "--out", "ubuntu.iso", "--split", "8",
		"--max-download-limit", "5M", "--proxy-override", "direct",
		"--bt-sequential", "--check-certificate=false",
		"--position", "1", "--paused",
		"-H", "Referer: https://example.com",
		"--color", "always",
	})
	if err != nil {
		t.Fatalf("ParseArgs(add): %v", err)
	}
	var out, errOut bytes.Buffer
	if err := cli.RunClientCommand(ctx, addCmd, &out, &errOut, true, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(add): %v", err)
	}
	assertStyledAddOutput(t, out.String(), state, secretToken)

	lsCmd, err := cli.ParseArgs([]string{"ls", "--q", "ubuntu", "--state", "active", "--protocol", "http", "--limit", "10", "--offset", "2", "--color", "never"})
	if err != nil {
		t.Fatalf("ParseArgs(ls): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, lsCmd, &out, nil, true, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(ls): %v", err)
	}
	assertPlainLSOutput(t, out.String(), state)

	jsonCmd, err := cli.ParseArgs([]string{"ls", "--json"})
	if err != nil {
		t.Fatalf("ParseArgs(ls --json): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, jsonCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(ls --json): %v", err)
	}
	var decoded cli.TaskListDTO
	if err := jsonv2.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal ls json: %v\n%s", err, out.String())
	}
	if decoded.Total != 1 || len(decoded.Items) != 1 || decoded.Items[0].ID != testTaskID {
		t.Fatalf("unexpected decoded ls json: %+v", decoded)
	}
}

func assertStyledAddOutput(t *testing.T, got string, state *mockAPIState, secretToken string) {
	t.Helper()
	if !strings.Contains(got, "\x1b[") {
		t.Fatalf("expected ANSI color sequences with --color=always, got %q", got)
	}
	plain := termstyle.StripANSI(got)
	if !strings.Contains(plain, testTaskID) || !strings.Contains(plain, "ubuntu-24.04.iso") {
		t.Fatalf("unexpected add output: %q", plain)
	}
	state.mu.Lock()
	addReq := state.lastAddReq
	auth := state.lastAuth
	state.mu.Unlock()
	if auth != "Bearer "+secretToken {
		t.Fatalf("Authorization = %q", auth)
	}
	if addReq.Options == nil || !addReq.Paused || addReq.Position == nil || *addReq.Position != 1 {
		t.Fatalf("unexpected top-level addReq: %+v", addReq)
	}
	opts := addReq.Options
	rate, hasRate := opts.MaxDownloadLimit.Get()
	po, hasPO := opts.ProxyOverride.Get()
	if opts.Split.OrElse(0) != 8 || opts.Dir.OrElse("") != "/downloads" || opts.Out.OrElse("") != "ubuntu.iso" ||
		!hasRate || rate.BytesPerSec() != 5*1024*1024 || !hasPO || !po.IsDirect() ||
		!opts.SequentialDownload.OrElse(false) || opts.CheckCertificate.OrElse(true) {
		t.Fatalf("unexpected addReq.Options: %+v", opts)
	}
}

func assertPlainLSOutput(t *testing.T, got string, state *mockAPIState) {
	t.Helper()
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("expected no ANSI with --color=never, got %q", got)
	}
	if !strings.Contains(got, "ID") || !strings.Contains(got, "01234567") || !strings.Contains(got, "50.0%") || !strings.Contains(got, "ubuntu-24.04.iso") {
		t.Fatalf("unexpected ls output:\n%s", got)
	}
	state.mu.Lock()
	lastQuery := state.lastQuery
	state.mu.Unlock()
	for _, want := range []string{"q=ubuntu", "state=active", "protocol=http", "limit=10", "offset=2"} {
		if !strings.Contains(lastQuery, want) {
			t.Fatalf("ls query %q missing %q", lastQuery, want)
		}
	}
}

func TestRunClientCommandStatusPauseResumeHotSwapAndAuth(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "TokenFixture999"
	state, ts, lookupEnv := setupClientHarness(t, secretToken)
	defer ts.Close()
	ctx := context.Background()

	stCmd, err := cli.ParseArgs([]string{"status", testTaskID, "--color", "never"})
	if err != nil {
		t.Fatalf("ParseArgs(status): %v", err)
	}
	var out bytes.Buffer
	if err := cli.RunClientCommand(ctx, stCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(status): %v", err)
	}
	got := out.String()
	if strings.Contains(got, "secretpass") || strings.Contains(got, "secretquery") {
		t.Fatalf("status output leaked URI credentials:\n%s", got)
	}
	if !strings.Contains(got, "ID:") || !strings.Contains(got, testTaskID) || !strings.Contains(got, "50.0%") || !strings.Contains(got, "#0 ubuntu-24.04.iso") {
		t.Fatalf("unexpected status output:\n%s", got)
	}

	pauseCmd, err := cli.ParseArgs([]string{"pause", testTaskID, "--force", "--color", "never"})
	if err != nil {
		t.Fatalf("ParseArgs(pause): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, pauseCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(pause): %v", err)
	}
	if !strings.Contains(out.String(), "Force-paused "+testTaskID) {
		t.Fatalf("unexpected pause output: %q", out.String())
	}
	state.mu.Lock()
	pauseQuery := state.lastQuery
	state.mu.Unlock()
	if pauseQuery != "force=true" {
		t.Fatalf("pause query = %q, want force=true", pauseQuery)
	}

	resumeCmd, err := cli.ParseArgs([]string{"resume", testTaskID, "--json"})
	if err != nil {
		t.Fatalf("ParseArgs(resume): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, resumeCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(resume): %v", err)
	}
	var ack cli.StatusResponse
	if err := jsonv2.Unmarshal(out.Bytes(), &ack); err != nil || ack.Status != "ok" {
		t.Fatalf("unexpected resume json: %q err=%v", out.String(), err)
	}

	hsCmd, err := cli.ParseArgs([]string{
		"hotswap", testTaskID, "https://fresh.example.com/ubuntu.iso",
		"-H", "Referer: https://fresh.example.com", "--color", "never",
	})
	if err != nil {
		t.Fatalf("ParseArgs(hotswap): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, hsCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(hotswap): %v", err)
	}
	if !strings.Contains(out.String(), "Hot-swapped "+testTaskID) {
		t.Fatalf("unexpected hotswap output: %q", out.String())
	}
	state.mu.Lock()
	swapReq := state.lastSwapReq
	swapRaw := state.lastBodyRaw
	state.mu.Unlock()
	if len(swapReq.URIs) != 1 || swapReq.URIs[0] != "https://fresh.example.com/ubuntu.iso" ||
		swapReq.Header == nil || len(*swapReq.Header) != 1 || !strings.Contains(swapRaw, `"header"`) {
		t.Fatalf("unexpected swapReq: %+v raw=%s", swapReq, swapRaw)
	}

	badAuthCmd, err := cli.ParseArgs([]string{"status", testTaskID, "--api-url", ts.URL, "--token", "wrong-secret-token"})
	if err != nil {
		t.Fatalf("ParseArgs(bad auth): %v", err)
	}
	out.Reset()
	authErr := cli.RunClientCommand(ctx, badAuthCmd, &out, nil, false, nil)
	if !errors.Is(authErr, cli.ErrAPIStatus) {
		t.Fatalf("expected ErrAPIStatus, got %v", authErr)
	}
	if strings.Contains(authErr.Error(), secretToken) || strings.Contains(authErr.Error(), "wrong-secret-token") {
		t.Fatalf("API error leaked token: %q", authErr.Error())
	}
	apiErr, ok := errors.AsType[*cli.APIError](authErr)
	if !ok || apiErr.StatusCode != http.StatusUnauthorized || apiErr.Code != "unauthorized" {
		t.Fatalf("unexpected APIError: %#v", apiErr)
	}
}

func TestAPIClientTaskOptionsAndHotSwapClearHeader(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "OptsSecret77"
	state, ts, _ := setupClientHarness(t, secretToken)
	defer ts.Close()

	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL:    ts.URL,
		Token:      secretToken,
		HTTPClient: ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	defer client.Close()

	ctx := context.Background()
	opts, err := client.GetTaskOptions(ctx, testTaskID)
	if err != nil {
		t.Fatalf("GetTaskOptions: %v", err)
	}
	if opts.Overrides.Split.OrElse(0) != 8 || opts.Effective.Split != option.DefaultSplit {
		t.Fatalf("unexpected task options: %+v", opts)
	}
	if got := opts.Effective.ProxyOverride.OrElse(""); got != "http://[REDACTED]@proxy.local:8080" {
		t.Fatalf("Effective.ProxyOverride = %q, want redacted proxy URL", got)
	}
	if got := opts.Overrides.ProxyOverride.OrElse(""); got != "http://[REDACTED]@proxy.local:8080" {
		t.Fatalf("Overrides.ProxyOverride = %q, want redacted proxy URL", got)
	}
	// Write-side parsing must remain fail-closed against literal [REDACTED].
	if _, err := cli.ParseArgs([]string{"add", "https://example.com/a.bin", "--proxy-override", "http://[REDACTED]@proxy.local:8080"}); !errors.Is(err, cli.ErrInvalidFlag) {
		t.Fatalf("add --proxy-override [REDACTED] err = %v, want ErrInvalidFlag", err)
	}
	redView := cli.TaskOptionsViewDTO{
		ProxyOverride: algebraic.Some("http://alice:TopSecretProxy99@proxy.local:8080"),
		Header:        algebraic.Some([]string{"Authorization: Bearer SecretHdr88"}),
		Referer:       algebraic.Some("https://ref.example/?token=RefTok77"),
	}.Redacted()
	if got := redView.ProxyOverride.OrElse(""); strings.Contains(got, "TopSecretProxy99") || got != "http://[REDACTED]@proxy.local:8080" {
		t.Fatalf("TaskOptionsViewDTO.Redacted().ProxyOverride = %q", got)
	}
	directView := cli.EffectiveTaskOptionsViewDTO{ProxyOverride: algebraic.Some("direct")}.Redacted()
	if got := directView.ProxyOverride.OrElse(""); got != "direct" {
		t.Fatalf("EffectiveTaskOptionsViewDTO.Redacted() changed direct to %q", got)
	}

	if _, err := client.PatchTaskOptions(ctx, testTaskID, option.TaskOptionsPatch{}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("empty PatchTaskOptions err = %v, want ErrInvalidArgs", err)
	}
	patch := option.TaskOptionsPatch{
		Split:    algebraic.SetPatch(12),
		SeedTime: algebraic.ClearPatch[option.SeedTime](),
	}
	if _, err := client.PatchTaskOptions(ctx, testTaskID, patch); err != nil {
		t.Fatalf("PatchTaskOptions: %v", err)
	}
	state.mu.Lock()
	patchBody := state.lastBodyRaw
	state.mu.Unlock()
	if !strings.Contains(patchBody, `"split":12`) || !strings.Contains(patchBody, `"seed_time":null`) {
		t.Fatalf("PatchTaskOptions body = %s, want split=12 and seed_time=null", patchBody)
	}

	emptyHdrs := []string{}
	if _, err := client.HotSwapTask(ctx, testTaskID, cli.HotSwapRequest{
		URIs:   []string{"https://example.com/a.bin"},
		Header: &emptyHdrs,
	}); err != nil {
		t.Fatalf("HotSwapTask(clear header): %v", err)
	}
	state.mu.Lock()
	clearBody := state.lastBodyRaw
	state.mu.Unlock()
	if !strings.Contains(clearBody, `"header":[]`) {
		t.Fatalf("HotSwapTask(empty slice ptr) body = %s, want \"header\":[]", clearBody)
	}

	if _, err := client.HotSwapTask(ctx, testTaskID, cli.HotSwapRequest{
		URIs: []string{"https://example.com/a.bin"},
	}); err != nil {
		t.Fatalf("HotSwapTask(preserve header): %v", err)
	}
	state.mu.Lock()
	keepBody := state.lastBodyRaw
	state.mu.Unlock()
	if strings.Contains(keepBody, `"header"`) {
		t.Fatalf("HotSwapTask(nil header) body = %s, want omitted header", keepBody)
	}
}

func TestAPIClientStatsDeleteAndStreamEvents(t *testing.T) {
	defer goleak.VerifyNone(t)

	sseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/stats":
			writeMockJSON(w, http.StatusOK, cli.StatsDTO{
				DownloadSpeed:          4096,
				UploadSpeed:            1024,
				EffectiveDownloadLimit: 8192,
				EffectiveUploadLimit:   2048,
				ActiveConnections:      3,
				NumActive:              1,
				NumWaiting:             2,
				NumStopped:             4,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/kakera/api/v1/tasks/"+testTaskID:
			if r.URL.Query().Get("force") != "true" || r.URL.Query().Get("purge") != "true" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writeMockJSON(w, http.StatusOK, cli.StatusResponse{Status: "ok"})
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			_, _ = fmt.Fprint(w, "id: 1\nevent: task_added\ndata: {\"task_id\":\""+testTaskID+"\"}\n\n")
			_, _ = fmt.Fprint(w, "event: task_completed\ndata: line1\ndata: line2\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sseServer.Close()

	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL:    sseServer.URL,
		HTTPClient: sseServer.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	defer client.Close()

	stats, err := client.GetStats(context.Background())
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.DownloadSpeed != 4096 || stats.EffectiveDownloadLimit != 8192 || stats.EffectiveUploadLimit != 2048 ||
		stats.NumActive != 1 || stats.NumWaiting != 2 || stats.NumStopped != 4 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	if err := client.DeleteTask(context.Background(), testTaskID, true, true); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}

	var received []cli.SSEEvent
	if err := client.StreamEvents(context.Background(), func(ev cli.SSEEvent) error {
		received = append(received, ev)
		return nil
	}); err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	if len(received) != 2 {
		t.Fatalf("received %d events, want 2: %+v", len(received), received)
	}
	if received[0].Event != "task_added" || received[0].ID != "1" || !strings.Contains(received[0].Data, testTaskID) {
		t.Fatalf("unexpected event[0]: %+v", received[0])
	}
	if received[1].Event != "task_completed" || received[1].Data != "line1\nline2" {
		t.Fatalf("unexpected event[1]: %+v", received[1])
	}
}

func TestRenderEdgeCasesAndNonClientFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	styler := termstyle.NewStyler(false)
	var buf bytes.Buffer

	if err := cli.RenderTaskList(&buf, cli.TaskListDTO{}, styler); err != nil {
		t.Fatalf("RenderTaskList empty: %v", err)
	}
	if !strings.Contains(buf.String(), "No tasks found.") {
		t.Fatalf("unexpected empty list output: %q", buf.String())
	}

	buf.Reset()
	if err := cli.RenderTaskList(&buf, cli.TaskListDTO{Total: 5, Items: []cli.TaskDTO{sampleTaskDTO()}}, styler); err != nil {
		t.Fatalf("RenderTaskList paginated: %v", err)
	}
	if !strings.Contains(buf.String(), "Showing 1 of 5 tasks") {
		t.Fatalf("missing pagination footer:\n%s", buf.String())
	}

	buf.Reset()
	errTask := sampleTaskDTO()
	errTask.State = "error"
	errTask.ErrorKind = "http_status"
	errTask.ErrorMessage = "upstream rejected Authorization: Bearer TopSecret999"
	if err := cli.RenderTaskDetail(&buf, errTask, styler); err != nil {
		t.Fatalf("RenderTaskDetail error: %v", err)
	}
	if strings.Contains(buf.String(), "TopSecret999") || !strings.Contains(buf.String(), "[http_status]") {
		t.Fatalf("unexpected error detail:\n%s", buf.String())
	}

	if err := cli.RunClientCommand(context.Background(), cli.ParsedCommand{Kind: cli.CommandServe}, &buf, nil, false, nil); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("RunClientCommand(serve) err = %v, want ErrInvalidArgs", err)
	}
}

func TestStreamEventsEarlyStopOnPersistentServer(t *testing.T) {
	t.Run("callback error returns immediately", func(t *testing.T) {
		defer goleak.VerifyNone(t)
		releaseServer := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "event: task_added\ndata: {\"task_id\":\""+testTaskID+"\"}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-releaseServer:
			}
		}))
		defer srv.Close()
		defer close(releaseServer)

		client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("NewAPIClient: %v", err)
		}
		defer client.Close()

		stopErr := errors.New("stop watching")
		start := time.Now()
		err = client.StreamEvents(context.Background(), func(cli.SSEEvent) error {
			return stopErr
		})
		elapsed := time.Since(start)
		if !errors.Is(err, stopErr) {
			t.Fatalf("StreamEvents err = %v, want %v", err, stopErr)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("StreamEvents took %v to return on callback error, want <200ms", elapsed)
		}
	})

	t.Run("oversized line aborts immediately", func(t *testing.T) {
		defer goleak.VerifyNone(t)
		releaseServer := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: "+strings.Repeat("x", (1<<20)+128))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-releaseServer:
			}
		}))
		defer srv.Close()
		defer close(releaseServer)

		client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("NewAPIClient: %v", err)
		}
		defer client.Close()

		start := time.Now()
		err = client.StreamEvents(context.Background(), func(cli.SSEEvent) error { return nil })
		elapsed := time.Since(start)
		if !errors.Is(err, cli.ErrAPIRequest) {
			t.Fatalf("StreamEvents err = %v, want ErrAPIRequest", err)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("StreamEvents took %v to abort oversized line, want <200ms", elapsed)
		}
	})
}

func TestTaskDTOPreservesInfoHashAndCompletedAtJSON(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		wantInfoHash    = "0123456789abcdef0123456789abcdef01234567"
		wantCompletedAt = "2026-12-13T10:05:00Z"
	)
	btTask := sampleTaskDTO()
	btTask.Protocol = "bt"
	btTask.State = "completed"
	btTask.InfoHash = wantInfoHash
	btTask.CompletedAt = wantCompletedAt

	state := &mockAPIState{task: btTask}
	ts := newMockAPIServer(t, state)
	defer ts.Close()

	cmd, err := cli.ParseArgs([]string{"status", testTaskID, "--api-url", ts.URL, "--json"})
	if err != nil {
		t.Fatalf("ParseArgs(status --json): %v", err)
	}
	var out bytes.Buffer
	if err := cli.RunClientCommand(context.Background(), cmd, &out, nil, false, nil); err != nil {
		t.Fatalf("RunClientCommand(status --json): %v", err)
	}
	var rawMap map[string]any
	if err := jsonv2.Unmarshal(out.Bytes(), &rawMap); err != nil {
		t.Fatalf("unmarshal raw status JSON: %v", err)
	}
	if rawMap["info_hash"] != wantInfoHash || rawMap["completed_at"] != wantCompletedAt {
		t.Fatalf("status --json dropped fields: info_hash=%v completed_at=%v", rawMap["info_hash"], rawMap["completed_at"])
	}

	lsCmd, err := cli.ParseArgs([]string{"ls", "--api-url", ts.URL, "--json"})
	if err != nil {
		t.Fatalf("ParseArgs(ls --json): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(context.Background(), lsCmd, &out, nil, false, nil); err != nil {
		t.Fatalf("RunClientCommand(ls --json): %v", err)
	}
	var decoded cli.TaskListDTO
	if err := jsonv2.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal ls --json: %v", err)
	}
	if len(decoded.Items) != 1 || decoded.Items[0].InfoHash != wantInfoHash || decoded.Items[0].CompletedAt != wantCompletedAt {
		t.Fatalf("ls --json lost fields: %+v", decoded.Items)
	}

	emptyJSON, err := jsonv2.Marshal(sampleTaskDTO())
	if err != nil {
		t.Fatalf("jsonv2.Marshal: %v", err)
	}
	if strings.Contains(string(emptyJSON), `"info_hash"`) || strings.Contains(string(emptyJSON), `"completed_at"`) {
		t.Fatalf("empty info_hash/completed_at should be omitted: %s", emptyJSON)
	}
}

func TestNormalizeAPIURL_NativeAPIV1SuffixAndBoundaries(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "origin_plain", in: "http://127.0.0.1:6800", want: "http://127.0.0.1:6800"},
		{name: "origin_trailing_slash", in: "http://127.0.0.1:6800/", want: "http://127.0.0.1:6800"},
		{name: "origin_with_native_suffix", in: "http://127.0.0.1:6800/kakera/api/v1", want: "http://127.0.0.1:6800"},
		{name: "origin_with_native_suffix_slash", in: "http://127.0.0.1:6800/kakera/api/v1/", want: "http://127.0.0.1:6800"},
		{name: "origin_with_native_suffix_multi_slash", in: "http://127.0.0.1:6800/kakera/api/v1///", want: "http://127.0.0.1:6800"},
		{name: "proxy_with_native_suffix", in: "https://host.example/proxy/kakera/api/v1", want: "https://host.example/proxy"},
		{name: "proxy_with_native_suffix_slash", in: "https://host.example/proxy/kakera/api/v1/", want: "https://host.example/proxy"},
		{name: "proxy_encoded_slash_with_native_suffix", in: "https://host.example/a%2Fb/kakera/api/v1/", want: "https://host.example/a%2Fb"},
		{name: "proxy_preserved", in: "https://host.example/proxy", want: "https://host.example/proxy"},
		{name: "proxy_slash_preserved", in: "https://host.example/proxy/", want: "https://host.example/proxy"},
		{name: "v10_not_stripped", in: "https://host.example/kakera/api/v10", want: "https://host.example/kakera/api/v10"},
		{name: "extra_segment_not_stripped", in: "https://host.example/kakera/api/v1/extra", want: "https://host.example/kakera/api/v1/extra"},
		{name: "non_segment_prefix_not_stripped", in: "https://host.example/notkakera/api/v1", want: "https://host.example/notkakera/api/v1"},
		{name: "host_named_kakera_not_corrupted", in: "http://kakera/api/v1", want: "http://kakera/api/v1"},
		{name: "case_mismatch_not_stripped", in: "https://host.example/KAKERA/api/v1", want: "https://host.example/KAKERA/api/v1"},
		{name: "encoded_kakera_not_stripped", in: "https://host.example/%6bakera/api/v1", want: "https://host.example/%6bakera/api/v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertNormalizedAPIURL(t, tc.in, tc.want)
		})
	}

	assertNormalizedAPIURLRequests(t)
	for _, usage := range []string{cli.FormatAddUsage("kakera"), cli.FormatImportSessionUsage("kakera")} {
		if !strings.Contains(usage, "/kakera/api/v1") {
			t.Errorf("usage missing /kakera/api/v1 auto-append clarification:\n%s", usage)
		}
	}
}

func assertNormalizedAPIURL(t *testing.T, in, want string) {
	t.Helper()
	parsed, err := cli.ParseArgs([]string{"ls", "--api-url", in})
	if err != nil {
		t.Fatalf("ParseArgs(--api-url %q): %v", in, err)
	}
	assertOptionEqual(t, "LS.Client.APIURL", parsed.LS.Client.APIURL, want)

	resolved, err := (cli.ClientFlags{}).ResolveAPIURL(func(k string) (string, bool) {
		if k == cli.EnvAPIURL {
			return in, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("ResolveAPIURL(%q): %v", in, err)
	}
	if resolved != want {
		t.Fatalf("ResolveAPIURL(%q) = %q, want %q", in, resolved, want)
	}

	client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: in})
	if err != nil {
		t.Fatalf("NewAPIClient(%q): %v", in, err)
	}
	defer client.Close()
	if got := client.RedactedBaseURL(); got != want {
		t.Fatalf("RedactedBaseURL(%q) = %q, want %q", in, got, want)
	}
}

func assertNormalizedAPIURLRequests(t *testing.T) {
	t.Helper()
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"download_speed":0,"upload_speed":0,"counts":{}}`))
	}))
	defer srv.Close()

	for _, tc := range []struct {
		baseURL  string
		wantPath string
	}{
		{baseURL: srv.URL + "/kakera/api/v1", wantPath: "/kakera/api/v1/stats"},
		{baseURL: srv.URL + "/kakera/api/v1/", wantPath: "/kakera/api/v1/stats"},
		{baseURL: srv.URL + "/proxy/kakera/api/v1/", wantPath: "/proxy/kakera/api/v1/stats"},
	} {
		client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: tc.baseURL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("NewAPIClient(%q): %v", tc.baseURL, err)
		}
		if _, err := client.GetStats(context.Background()); err != nil {
			client.Close()
			t.Fatalf("GetStats(%q): %v", tc.baseURL, err)
		}
		client.Close()
		if got := gotPaths[len(gotPaths)-1]; got != tc.wantPath {
			t.Fatalf("request path for BaseURL %q = %q, want %q", tc.baseURL, got, tc.wantPath)
		}
	}
}

type apiRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn apiRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestAPIClient_RejectsRedirectsWithoutSecretLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	const apiSecret = "KAKERA_SECRET_REDIRECT_CANARY_777"

	// 1. Default NewAPIClient (HTTPClient == nil) must reject cross-host/port 302 without leaking Authorization.
	var sinkHits int
	var sinkAuth string
	httpSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sinkHits++
		sinkAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"download_speed":0,"upload_speed":0,"counts":{}}`))
	}))
	defer httpSink.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpSink.URL+"/stolen?secret="+apiSecret, http.StatusFound)
	}))
	defer redirectSrv.Close()

	defaultClient, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL: redirectSrv.URL,
		Token:   apiSecret,
	})
	if err != nil {
		t.Fatalf("NewAPIClient(default): %v", err)
	}
	defer defaultClient.Close()

	if _, err := defaultClient.GetStats(context.Background()); !errors.Is(err, cli.ErrAPIStatus) {
		t.Fatalf("defaultClient.GetStats redirect err = %v, want ErrAPIStatus", err)
	} else if strings.Contains(err.Error(), apiSecret) {
		t.Fatalf("GetStats redirect error leaked secret: %q", err.Error())
	}
	if err := defaultClient.StreamEvents(context.Background(), func(cli.SSEEvent) error { return nil }); !errors.Is(err, cli.ErrAPIStatus) {
		t.Fatalf("defaultClient.StreamEvents redirect err = %v, want ErrAPIStatus", err)
	} else if strings.Contains(err.Error(), apiSecret) {
		t.Fatalf("StreamEvents redirect error leaked secret: %q", err.Error())
	}
	if sinkHits != 0 || sinkAuth != "" {
		t.Fatalf("default APIClient followed redirect: hits=%d auth=%q", sinkHits, sinkAuth)
	}

	// 2. Real TLS -> HTTP downgrade with injected HTTPClient (CheckRedirect == nil) must not follow or mutate caller's client.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpSink.URL+"/downgrade", http.StatusFound)
	}))
	defer tlsSrv.Close()

	injected := tlsSrv.Client()
	tlsClient, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL:    tlsSrv.URL,
		Token:      apiSecret,
		HTTPClient: injected,
	})
	if err != nil {
		t.Fatalf("NewAPIClient(tls): %v", err)
	}
	defer tlsClient.Close()

	if injected.CheckRedirect != nil {
		t.Fatalf("NewAPIClient mutated caller's HTTPClient.CheckRedirect")
	}
	if _, err := tlsClient.GetStats(context.Background()); !errors.Is(err, cli.ErrAPIStatus) {
		t.Fatalf("TLS->HTTP downgrade err = %v, want ErrAPIStatus", err)
	}
	if sinkHits != 0 || sinkAuth != "" {
		t.Fatalf("TLS->HTTP downgrade followed redirect: hits=%d auth=%q", sinkHits, sinkAuth)
	}

	// 3. Transport-level tests for HTTPS->HTTP same-host downgrade, subdomain redirect, and cross-host SSRF.
	for _, tc := range []struct {
		name     string
		status   int
		location string
	}{
		{name: "https_to_http_same_host_downgrade", status: http.StatusFound, location: "http://kakera.example.com/stolen"},
		{name: "subdomain_redirect", status: http.StatusFound, location: "https://evil.kakera.example.com/stolen"},
		{name: "cross_host_ssrf_redirect", status: http.StatusTemporaryRedirect, location: "http://169.254.169.254/latest/meta-data/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertAPIClientRejectsTransportRedirect(t, apiSecret, tc.status, tc.location)
		})
	}
}

func assertAPIClientRejectsTransportRedirect(t *testing.T, apiSecret string, status int, location string) {
	t.Helper()
	var calls int
	var leakedAuth string
	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL: "https://kakera.example.com",
		Token:   apiSecret,
		HTTPClient: &http.Client{
			Transport: apiRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					leakedAuth = req.Header.Get("Authorization")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"download_speed":0,"upload_speed":0,"counts":{}}`)),
					}, nil
				}
				h := make(http.Header)
				h.Set("Location", location)
				return &http.Response{
					StatusCode: status,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader("redirecting with " + apiSecret)),
				}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	defer client.Close()

	_, err = client.GetStats(context.Background())
	if !errors.Is(err, cli.ErrAPIStatus) {
		t.Fatalf("GetStats err = %v, want ErrAPIStatus", err)
	}
	if calls != 1 {
		t.Fatalf("redirect followed: total HTTP calls = %d, want 1 (leakedAuth=%q)", calls, leakedAuth)
	}
	if leakedAuth != "" {
		t.Fatalf("Authorization / KAKERA_SECRET leaked to redirect target: %q", leakedAuth)
	}
	if strings.Contains(err.Error(), apiSecret) {
		t.Fatalf("error leaked KAKERA_SECRET: %q", err.Error())
	}
}
