package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"
)

func TestRetry_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	const gid = "0000000000000042"

	single, err := ParseArgs([]string{"retry", "--api-url", "http://127.0.0.1:6801", "--json", strings.ToUpper(gid)})
	if err != nil {
		t.Fatalf("ParseArgs(retry single): %v", err)
	}
	if single.Kind != CommandRetry || single.Retry.GID != gid || single.Retry.All || !single.Retry.Client.JSON {
		t.Fatalf("unexpected single retry: %+v", single)
	}

	allCmd, err := ParseArgs([]string{"retry", "--all", "--color", "never"})
	if err != nil {
		t.Fatalf("ParseArgs(retry --all): %v", err)
	}
	if allCmd.Kind != CommandRetry || !allCmd.Retry.All || allCmd.Retry.GID != "" {
		t.Fatalf("unexpected all retry: %+v", allCmd)
	}

	assertRetryHelpUsage(t)
	assertRetryParseErrors(t, gid)
}

func assertRetryHelpUsage(t *testing.T) {
	t.Helper()
	helpCmd, err := ParseArgs([]string{"help", "retry"})
	if err != nil || helpCmd.Kind != CommandHelp || helpCmd.HelpTopic != "retry" {
		t.Fatalf("help retry = (%+v, %v)", helpCmd, err)
	}
	usage := helpCmd.Usage("kakera")
	for _, want := range []string{"retry [flags] <gid>", "retry [flags] --all", "--all", "--api-url", "--json"} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatRetryUsage missing %q:\n%s", want, usage)
		}
	}
	if strings.Contains(usage, "\x1b[") {
		t.Fatalf("FormatRetryUsage emitted ANSI escapes: %q", usage)
	}

	subHelp, err := ParseArgs([]string{"retry", "--help"})
	if err != nil || subHelp.Kind != CommandHelp || subHelp.HelpTopic != "retry" {
		t.Fatalf("retry --help = (%+v, %v)", subHelp, err)
	}
}

func assertRetryParseErrors(t *testing.T, gid string) {
	t.Helper()
	const canary = "RetrySecretCanary8822"
	errCases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "missing gid and --all", args: []string{"retry"}, wantErr: ErrInvalidArgs},
		{name: "both --all and gid", args: []string{"retry", "--all", gid}, wantErr: ErrInvalidArgs},
		{name: "both gid and --all", args: []string{"retry", gid, "--all"}, wantErr: ErrInvalidArgs},
		{name: "extra positional arg", args: []string{"retry", gid, "extra"}, wantErr: ErrInvalidArgs},
		{name: "invalid gid", args: []string{"retry", "not-a-gid"}, wantErr: ErrInvalidArgs},
		{name: "redacts secret in --all positional", args: []string{"retry", "--all", "token:" + canary}, wantErr: ErrInvalidArgs},
		{name: "redacts secret in extra positional", args: []string{"retry", gid, "token:" + canary}, wantErr: ErrInvalidArgs},
		{name: "redacts secret in invalid gid", args: []string{"retry", "token:" + canary}, wantErr: ErrInvalidArgs},
		{name: "redacts secret in bad token", args: []string{"retry", "--token", canary + "\nbad", "--all"}, wantErr: ErrInvalidFlag},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := ParseArgs(tc.args)
			if err == nil {
				t.Fatalf("ParseArgs(%v) succeeded; want %v", tc.args, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) err = %v, want %v", tc.args, err, tc.wantErr)
			}
			if cmd.Kind != CommandInvalid {
				t.Fatalf("Kind = %v, want CommandInvalid", cmd.Kind)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error leaked secret canary: %q", err.Error())
			}
		})
	}
}

func TestRetry_SingleGIDStateValidationAndExecution(t *testing.T) {
	defer goleak.VerifyNone(t)

	const gid = "00000000000000ab"
	var (
		mu          sync.Mutex
		taskState   string
		resumeCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := taskState
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/tasks/"+gid:
			_ = json.NewEncoder(w).Encode(TaskDTO{GID: gid, State: st})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/tasks/"+gid+"/resume":
			mu.Lock()
			resumeCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(StatusResponse{Status: "ok"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	nonErrorStates := []string{"paused", "active", "pending", "completed", "verifying", "seeding", "removed", ""}
	for _, st := range nonErrorStates {
		mu.Lock()
		taskState = st
		resumeCalls = 0
		mu.Unlock()

		parsed, err := ParseArgs([]string{"retry", "--api-url", srv.URL, "--color", "never", gid})
		if err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		err = RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
			Stdout:     &out,
			Stderr:     &errOut,
			HTTPClient: srv.Client(),
		})
		if !errors.Is(err, ErrTaskNotRetryable) {
			t.Fatalf("state=%q err = %v, want ErrTaskNotRetryable", st, err)
		}
		if st == "paused" && !strings.Contains(err.Error(), "kakera resume") {
			t.Fatalf("paused rejection error should guide user to kakera resume: %q", err.Error())
		}
		mu.Lock()
		calls := resumeCalls
		mu.Unlock()
		if calls != 0 {
			t.Fatalf("state=%q triggered %d /resume calls, want 0", st, calls)
		}
	}

	mu.Lock()
	taskState = "error"
	resumeCalls = 0
	mu.Unlock()

	parsedText, err := ParseArgs([]string{"retry", "--api-url", srv.URL, "--color", "never", gid})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	err = RunClientCommandWithOptions(context.Background(), parsedText, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("retry single text: %v", err)
	}
	if !strings.Contains(out.String(), "Retried") || !strings.Contains(out.String(), gid) {
		t.Fatalf("unexpected text stdout: %q", out.String())
	}

	parsedJSON, err := ParseArgs([]string{"retry", "--api-url", srv.URL, "--json", gid})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("retry single json: %v", err)
	}
	var statusResp StatusResponse
	if err := json.Unmarshal(out.Bytes(), &statusResp); err != nil || statusResp.Status != "ok" {
		t.Fatalf("json stdout = %q, err = %v", out.String(), err)
	}
	mu.Lock()
	calls := resumeCalls
	mu.Unlock()
	if calls != 2 {
		t.Fatalf("resumeCalls = %d, want 2", calls)
	}
}

type retryBatchMockState struct {
	mu             sync.Mutex
	allTasks       []TaskDTO
	listOffsets    []int
	resumedGIDs    []string
	emptyMode      bool
	duplicateMode  bool
	listAfterStart bool
}

func (m *retryBatchMockState) reset(empty, dup bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.emptyMode = empty
	m.duplicateMode = dup
	m.resumedGIDs = nil
	m.listOffsets = nil
	m.listAfterStart = false
}

func (m *retryBatchMockState) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && r.URL.Path == "/api/v2/tasks" {
		m.handleList(w, r)
		return
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v2/tasks/") && strings.HasSuffix(r.URL.Path, "/resume") {
		gid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v2/tasks/"), "/resume")
		m.mu.Lock()
		m.resumedGIDs = append(m.resumedGIDs, gid)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(StatusResponse{Status: "ok"})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (m *retryBatchMockState) handleList(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("state") != "error" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	m.mu.Lock()
	if len(m.resumedGIDs) > 0 {
		m.listAfterStart = true
	}
	m.listOffsets = append(m.listOffsets, offset)
	isEmpty := m.emptyMode
	isDup := m.duplicateMode
	m.mu.Unlock()

	if isEmpty {
		_ = json.NewEncoder(w).Encode(TaskListDTO{Total: 0, Items: []TaskDTO{}})
		return
	}
	if isDup {
		_ = json.NewEncoder(w).Encode(TaskListDTO{Total: 500, Items: m.allTasks[:100]})
		return
	}
	source := m.allTasks
	if offset >= 100 {
		source = make([]TaskDTO, 0, len(m.allTasks)+1)
		source = append(source, m.allTasks[:100]...)
		source = append(source, m.allTasks[99])
		source = append(source, m.allTasks[100:]...)
	}
	if offset >= len(source) {
		_ = json.NewEncoder(w).Encode(TaskListDTO{Total: len(source), Items: []TaskDTO{}})
		return
	}
	end := min(offset+limit, len(source))
	_ = json.NewEncoder(w).Encode(TaskListDTO{Total: len(source), Items: slices.Clone(source[offset:end])})
}

func TestRetry_AllPaginationDedupAndEmpty(t *testing.T) {
	defer goleak.VerifyNone(t)

	allTasks := make([]TaskDTO, 250)
	wantGIDs := make([]string, 250)
	for i := range allTasks {
		gid := fmt.Sprintf("%016x", i+1)
		allTasks[i] = TaskDTO{GID: gid, State: "error"}
		wantGIDs[i] = gid
	}

	mock := &retryBatchMockState{allTasks: allTasks}
	srv := httptest.NewServer(http.HandlerFunc(mock.serveHTTP))
	defer srv.Close()

	parsedJSON, err := ParseArgs([]string{"retry", "--api-url", srv.URL, "--all", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("retry --all 250 tasks: %v", err)
	}
	var res RetryAllResultDTO
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode retry --all json: %v", err)
	}
	if len(res.Retried) != 250 || len(res.Failed) != 0 || !slices.Equal(res.Retried, wantGIDs) {
		t.Fatalf("retried count=%d failed=%d", len(res.Retried), len(res.Failed))
	}
	mock.mu.Lock()
	gotOffsets := slices.Clone(mock.listOffsets)
	gotListAfterStart := mock.listAfterStart
	mock.mu.Unlock()
	if gotListAfterStart || len(gotOffsets) != 3 || gotOffsets[0] != 0 || gotOffsets[1] != 100 {
		t.Fatalf("listAfterStart=%v offsets=%v", gotListAfterStart, gotOffsets)
	}

	assertRetryAllEmptyAndDupGuard(t, srv, mock, parsedJSON)
}

func assertRetryAllEmptyAndDupGuard(
	t *testing.T,
	srv *httptest.Server,
	mock *retryBatchMockState,
	parsedJSON ParsedCommand,
) {
	t.Helper()
	mock.reset(true, false)
	parsedText, err := ParseArgs([]string{"retry", "--api-url", srv.URL, "--all", "--color", "never"})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), parsedText, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("retry --all empty text: %v", err)
	}
	if !strings.Contains(out.String(), "No errored tasks to retry.") {
		t.Fatalf("empty stdout = %q", out.String())
	}

	out.Reset()
	if err := RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("retry --all empty json: %v", err)
	}
	if !strings.Contains(out.String(), `"retried": []`) || !strings.Contains(out.String(), `"failed": []`) {
		t.Fatalf("empty json should emit empty arrays, got: %s", out.String())
	}

	mock.reset(false, true)
	out.Reset()
	if err := RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("retry --all duplicate-page guard: %v", err)
	}
	mock.mu.Lock()
	dupOffsets := slices.Clone(mock.listOffsets)
	dupResumed := len(mock.resumedGIDs)
	mock.mu.Unlock()
	if len(dupOffsets) != 2 || dupResumed != 100 {
		t.Fatalf("duplicate-page guard offsets=%v resumed=%d, want 2 list calls and 100 resumed", dupOffsets, dupResumed)
	}
}

func TestRetry_AllPartialFailureAndSecretRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		gidOK1  = "0000000000000001"
		gidFail = "0000000000000002"
		gidOK2  = "0000000000000003"
		token   = "RetryBatchSecretToken44"
		urlPass = "RetryBatchURLPass88"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/tasks":
			_ = json.NewEncoder(w).Encode(TaskListDTO{
				Total: 3,
				Items: []TaskDTO{
					{GID: gidOK1, State: "error"},
					{GID: gidFail, State: "error"},
					{GID: gidOK2, State: "error"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/tasks/"+gidFail+"/resume":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code":    "illegal_state",
				"message": "cannot resume https://u:" + urlPass + "@example.com/a with " + token,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			_ = json.NewEncoder(w).Encode(StatusResponse{Status: "ok"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	parsedText, err := ParseArgs([]string{"retry", "--api-url", srv.URL, "--token", token, "--color", "never", "--all"})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	err = RunClientCommandWithOptions(context.Background(), parsedText, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	})
	if err == nil {
		t.Fatal("expected non-nil error on partial failure")
	}
	if !strings.Contains(out.String(), "Retried "+gidOK1) ||
		!strings.Contains(out.String(), "Retried "+gidOK2) ||
		!strings.Contains(out.String(), "Retried 2 task(s), 1 failed.") {
		t.Fatalf("unexpected stdout:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "Failed "+gidFail) {
		t.Fatalf("unexpected stderr:\n%s", errOut.String())
	}
	for _, secret := range []string{token, urlPass} {
		if strings.Contains(errOut.String(), secret) || strings.Contains(out.String(), secret) || strings.Contains(err.Error(), secret) {
			t.Fatalf("partial failure leaked secret %q", secret)
		}
	}

	parsedJSON, err := ParseArgs([]string{"retry", "--api-url", srv.URL, "--token", token, "--json", "--all"})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	err = RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
	})
	if err == nil {
		t.Fatal("expected non-nil error on JSON partial failure")
	}
	var decoded RetryAllResultDTO
	if jsonErr := json.Unmarshal(out.Bytes(), &decoded); jsonErr != nil {
		t.Fatalf("decode JSON stdout %q: %v", out.String(), jsonErr)
	}
	if !slices.Equal(decoded.Retried, []string{gidOK1, gidOK2}) || len(decoded.Failed) != 1 || decoded.Failed[0].GID != gidFail {
		t.Fatalf("unexpected JSON result: %+v", decoded)
	}
	for _, secret := range []string{token, urlPass} {
		if strings.Contains(decoded.Failed[0].Error, secret) {
			t.Fatalf("JSON failure leaked secret %q: %q", secret, decoded.Failed[0].Error)
		}
	}
}
