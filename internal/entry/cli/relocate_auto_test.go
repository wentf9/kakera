package cli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/termstyle"
)

func TestRelocateActionKind_FailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero RelocateActionKind
	if zero != RelocateActionInvalid || zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero RelocateActionKind = (%v, valid=%v, str=%q)", zero, zero.IsValid(), zero.String())
	}
	if outOfRange := RelocateActionKind(99); outOfRange.IsValid() || outOfRange.String() != "invalid" {
		t.Fatalf("outOfRange = (%v, valid=%v, str=%q)", outOfRange, outOfRange.IsValid(), outOfRange.String())
	}
	for _, tc := range []struct {
		kind RelocateActionKind
		want string
	}{
		{RelocateActionMove, "move"},
		{RelocateActionStatus, "status"},
		{RelocateActionRun, "run"},
		{RelocateActionTest, "test"},
		{RelocateActionHistory, "history"},
	} {
		if !tc.kind.IsValid() || tc.kind.String() != tc.want {
			t.Fatalf("%v = (valid=%v, str=%q), want (true, %q)", tc.kind, tc.kind.IsValid(), tc.kind.String(), tc.want)
		}
	}
}

func TestRelocateAuto_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	const taskID = "00000000000000ab"
	const taskIDUpper = "00000000000000AB"

	// status
	stCmd, err := ParseArgs([]string{"relocate", "status", "--json"})
	if err != nil || stCmd.Kind != CommandRelocate || stCmd.Relocate.Action != RelocateActionStatus || !stCmd.Relocate.Client.JSON {
		t.Fatalf("relocate status = (%+v, %v)", stCmd, err)
	}

	// run with repeatable hints including commas
	runCmd, err := ParseArgs([]string{
		"relocate", "run",
		"--rule", "media-sync",
		"--task", taskIDUpper,
		"--hint", "/data/Movies, 4K",
		"--hint", "/data/TV/Anime",
		"--dry-run",
	})
	if err != nil {
		t.Fatalf("relocate run: %v", err)
	}
	if runCmd.Relocate.Action != RelocateActionRun ||
		runCmd.Relocate.RuleID.OrElse("") != "media-sync" ||
		runCmd.Relocate.TaskID.OrElse("") != taskID ||
		!runCmd.Relocate.DryRun ||
		!slices.Equal(runCmd.Relocate.Hints, []string{"/data/Movies, 4K", "/data/TV/Anime"}) {
		t.Fatalf("unexpected relocate run flags: %+v", runCmd.Relocate)
	}

	// test with --rule vs --rule-file + --sample-file + --hint
	testByID, err := ParseArgs([]string{"relocate", "test", "--rule", "r1", "--task", taskID, "--hint", "/data/a,b"})
	if err != nil || testByID.Relocate.Action != RelocateActionTest || testByID.Relocate.RuleID.OrElse("") != "r1" ||
		testByID.Relocate.TaskID.OrElse("") != taskID || !slices.Equal(testByID.Relocate.Hints, []string{"/data/a,b"}) {
		t.Fatalf("relocate test --rule = (%+v, %v)", testByID.Relocate, err)
	}
	testByFile, err := ParseArgs([]string{"relocate", "test", "--rule-file", "/tmp/rule.json", "--sample-file", "/tmp/sample.jsonl"})
	if err != nil || testByFile.Relocate.Action != RelocateActionTest ||
		testByFile.Relocate.RuleFile.OrElse("") != "/tmp/rule.json" ||
		testByFile.Relocate.SampleFile.OrElse("") != "/tmp/sample.jsonl" {
		t.Fatalf("relocate test --rule-file = (%+v, %v)", testByFile.Relocate, err)
	}

	// history with all valid actions (case-insensitive normalization)
	for _, rawAct := range []string{"relocated", "DRY_RUN", "ambiguous", "settling", "ERROR"} {
		hCmd, err := ParseArgs([]string{
			"relocate", "history", "--rule", "r1", "--task", taskID, "--action", rawAct, "--limit", "25", "--offset", "5",
		})
		if err != nil {
			t.Fatalf("relocate history --action %s: %v", rawAct, err)
		}
		if hCmd.Relocate.Action != RelocateActionHistory ||
			hCmd.Relocate.HistoryAct.OrElse("") != strings.ToLower(rawAct) ||
			hCmd.Relocate.Limit.OrElse(0) != 25 ||
			hCmd.Relocate.Offset.OrElse(0) != 5 {
			t.Fatalf("unexpected relocate history flags: %+v", hCmd.Relocate)
		}
	}

	// Usage check
	usage := FormatRelocateUsage("kakera")
	for _, want := range []string{
		"kakera relocate [flags] <id>",
		"kakera relocate status [flags]",
		"kakera relocate run",
		"kakera relocate test",
		"kakera relocate history",
		"--rule", "--rule-file", "--task", "--hint", "--dry-run", "--sample-file", "--action", "--limit", "--offset",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatRelocateUsage missing %q:\n%s", want, usage)
		}
	}
	if strings.Contains(usage, "\x1b[") {
		t.Fatalf("FormatRelocateUsage must not emit ANSI escapes")
	}

	// Unknown top-level command and help topic must fail closed as ErrUnknownCommand.
	if _, err := ParseArgs([]string{"legacy-bridge"}); !errors.Is(err, ErrUnknownCommand) {
		t.Fatalf("unknown command err = %v, want ErrUnknownCommand", err)
	}
	if _, err := ParseArgs([]string{"help", "legacy-bridge"}); !errors.Is(err, ErrUnknownCommand) {
		t.Fatalf("unknown help topic err = %v, want ErrUnknownCommand", err)
	}
}

func TestRelocateAuto_ParseInvalidArgs(t *testing.T) {
	defer goleak.VerifyNone(t)

	tooManyHintArgs := []string{"relocate", "run"}
	for i := range maxRelocateHints + 1 {
		tooManyHintArgs = append(tooManyHintArgs, "--hint", fmt.Sprintf("/data/h%d", i))
	}

	invalidCases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{"status extra arg", []string{"relocate", "status", "extra"}, ErrInvalidArgs},
		{"run extra arg", []string{"relocate", "run", "extra"}, ErrInvalidArgs},
		{"test extra arg", []string{"relocate", "test", "--rule", "r1", "extra"}, ErrInvalidArgs},
		{"history extra arg", []string{"relocate", "history", "extra"}, ErrInvalidArgs},
		{"test neither rule nor rule-file", []string{"relocate", "test"}, ErrInvalidFlag},
		{"test both rule and rule-file", []string{"relocate", "test", "--rule", "r1", "--rule-file", "/tmp/r.json"}, ErrInvalidFlag},
		{"run bad rule id", []string{"relocate", "run", "--rule", "../bad"}, ErrInvalidFlag},
		{"run bad task id", []string{"relocate", "run", "--task", "not-hex"}, ErrInvalidFlag},
		{"run zero task id", []string{"relocate", "run", "--task", "0000000000000000"}, ErrInvalidFlag},
		{"run empty hint", []string{"relocate", "run", "--hint", ""}, ErrInvalidFlag},
		{"run untrimmed hint", []string{"relocate", "run", "--hint", " /data "}, ErrInvalidFlag},
		{"run ctrl hint", []string{"relocate", "run", "--hint", "/data\nbad"}, ErrInvalidFlag},
		{"run too many hints", tooManyHintArgs, ErrInvalidFlag},
		{"test empty rule-file", []string{"relocate", "test", "--rule-file", "   "}, ErrInvalidFlag},
		{"test ctrl rule-file", []string{"relocate", "test", "--rule-file", "/tmp/a\nb.json"}, ErrInvalidFlag},
		{"test empty sample-file", []string{"relocate", "test", "--rule", "r1", "--sample-file", ""}, ErrInvalidFlag},
		{"test ctrl sample-file", []string{"relocate", "test", "--rule", "r1", "--sample-file", "/tmp/s\x00.json"}, ErrInvalidFlag},
		{"history invalid action", []string{"relocate", "history", "--action", "repointed"}, ErrInvalidFlag},
		{"history empty action", []string{"relocate", "history", "--action", ""}, ErrInvalidFlag},
		{"history limit zero", []string{"relocate", "history", "--limit", "0"}, ErrInvalidFlag},
		{"history limit over max", []string{"relocate", "history", "--limit", "501"}, ErrInvalidFlag},
		{"history negative offset", []string{"relocate", "history", "--offset", "-1"}, ErrInvalidFlag},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseArgs(tc.args); !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) err = %v, want %v", tc.args, err, tc.wantErr)
			}
		})
	}
}

type relocateAutoMockState struct {
	gotReconcile RelocateReconcileRequest
	gotTest      RelocateTestRequest
	gotHistQuery string
	testStatus   int
}

func newRelocateAutoMockServer(taskID, apiToken, ruleHeader, respCanary, hintWithCom string, st *relocateAutoMockState) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+apiToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthorized","message":"bad token"}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/relocate/status":
			_ = jsonv2.MarshalWrite(w, RelocateStatusDTO{
				Enabled: true, RelocateEnabled: true, Running: true,
				PollInterval: "15s", EventDebounce: "2s", SettleDelay: "0s", HTTPTimeout: "15s",
				MaxResponseBytes: 4 << 20, HistoryRetentionDays: 90, RulesActive: 1,
				RunsTotal: 4, RelocatedTotal: 2, AmbiguousTotal: 1, SettlingTotal: 0, ErrorsTotal: 1,
				LastRunAt: "2026-12-29T12:00:00Z",
				Rules: []RelocateRuleStatusDTO{{
					ID: "r-http", Enabled: true, SourceCheck: "any_missing", VerifyMode: "quick_hash",
					LocatorCount: 2, RelocatedTotal: 2, ErrorsTotal: 1,
					LastError: "fetch https://u:" + respCanary + "@host/api failed with " + apiToken,
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/relocate/reconcile":
			st.gotReconcile = RelocateReconcileRequest{}
			_ = jsonv2.UnmarshalRead(r.Body, &st.gotReconcile)
			_ = jsonv2.MarshalWrite(w, RelocateReconcileResultDTO{
				Evaluated: 2, Relocated: 1, DryRun: 1,
				Items: []RelocateReconcileItemDTO{
					{
						RuleID: "r-http", TaskID: taskID, TaskName: "film.mkv",
						FromDir: "/tmp/dl", ToDir: hintWithCom,
						LocatorKind: "hints", LocatorIndex: -1, VerifyMode: "quick_hash",
						Action: "relocated", Detail: "verified via " + apiToken,
					},
					{
						RuleID: "r-http", TaskID: "00000000000000cd", TaskName: "bad.mkv",
						FromDir: "/tmp/dl", LocatorKind: "http_json", LocatorIndex: 0,
						Action: "error", Detail: "upstream error https://u:" + respCanary + "@h/x",
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/relocate/test":
			st.gotTest = RelocateTestRequest{}
			_ = jsonv2.UnmarshalRead(r.Body, &st.gotTest)
			if st.testStatus != http.StatusOK {
				w.WriteHeader(st.testStatus)
				_ = jsonv2.MarshalWrite(w, map[string]string{
					"code":    "bad_request",
					"message": "header rejected: Bearer " + ruleHeader,
				})
				return
			}
			_ = jsonv2.MarshalWrite(w, RelocateTestResultDTO{
				RuleID: "draft-ndjson",
				PreflightWarnings: []RelocateTestPreflightWarningDTO{
					{Code: "source_target_overlap", LocatorIndex: 0, Detail: "overlap detail " + apiToken},
					{Code: "size_verify_zero_settle", LocatorIndex: -1, Detail: "settle warning https://u:" + respCanary + "@h/p"},
				},
				Tasks: []RelocateTestTaskTraceDTO{
					{
						TaskID: taskID, TaskName: "film.mkv", FromDir: "/tmp/dl",
						Matched: true, SourceReady: true, SourceCheck: "any_missing",
						MissingFiles: []string{"film.mkv"},
						Locators: []RelocateTestLocatorTraceDTO{{
							LocatorIndex: 0, Kind: "file_json",
							Extracted: []string{hintWithCom}, Mapped: []string{hintWithCom},
							Warnings: []string{"skipped blank line"},
							Candidates: []RelocateTestCandidateTraceDTO{
								{Dir: "/data/decoy", Verified: false, Detail: "piece hash mismatch"},
								{Dir: hintWithCom, Verified: true, Detail: "quick_hash ok"},
							},
						}},
						Decision: "would_relocate", Action: "dry_run", VerifyMode: "quick_hash",
						SelectedDir: hintWithCom, Detail: "matched via file_json[0]",
					},
					{
						TaskID: "00000000000000ef", TaskName: "other.bin", FromDir: "/other",
						Matched: false, MatchReason: "source_prefix mismatch", Decision: "skipped",
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/relocate/history":
			st.gotHistQuery = r.URL.RawQuery
			_ = jsonv2.MarshalWrite(w, RelocateHistoryPageDTO{
				Total: 3, Limit: 2, Offset: 1,
				Items: []RelocateHistoryItemDTO{{
					ID: 9, RuleID: "r-http", TaskID: taskID, TaskName: "film.mkv",
					FromDir: "/tmp/dl", ToDir: hintWithCom, LocatorKind: "http_json", LocatorIndex: 0,
					VerifyMode: "quick_hash", Action: "relocated", Detail: "ok " + apiToken,
					ProcessedAt: "2026-12-29T12:00:00Z",
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func assertContainsAllAndExcludes(t *testing.T, label, text string, wants, forbids []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("%s missing %q:\n%s", label, want, text)
		}
	}
	for _, bad := range forbids {
		if strings.Contains(text, bad) {
			t.Fatalf("%s leaked %q:\n%s", label, bad, text)
		}
	}
}

func TestRelocateAuto_HTTPExecutionAndRendering(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		taskID      = "00000000000000ab"
		apiToken    = "RelocateTokCanary999"
		ruleHeader  = "HeaderSecretCanary777"
		respCanary  = "RespSecretCanary555"
		hintWithCom = "/data/Movies, 4K"
	)

	st := &relocateAutoMockState{testStatus: http.StatusOK}
	srv := newRelocateAutoMockServer(taskID, apiToken, ruleHeader, respCanary, hintWithCom, st)
	defer srv.Close()

	runCLI := func(args []string, files map[string][]byte) (string, error) {
		fullArgs := append(args, "--api-url", srv.URL, "--token", apiToken, "--color", "never")
		cmd, err := ParseArgs(fullArgs)
		if err != nil {
			return "", err
		}
		var out bytes.Buffer
		err = RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{
			Stdout:     &out,
			HTTPClient: srv.Client(),
			ReadFile: func(path string, maxBytes int64) ([]byte, error) {
				b, ok := files[path]
				if !ok {
					return nil, errors.New("file not found")
				}
				return b, nil
			},
		})
		return out.String(), err
	}

	assertRelocateStatusAndRunCLI(t, runCLI, st, taskID, apiToken, respCanary, hintWithCom)
	assertRelocateTestAndHistoryCLI(t, runCLI, st, taskID, apiToken, ruleHeader, hintWithCom)
	assertRelocateEmptyAndNilRenderers(t)
}

func assertRelocateStatusAndRunCLI(
	t *testing.T,
	runCLI func([]string, map[string][]byte) (string, error),
	st *relocateAutoMockState,
	taskID, apiToken, respCanary, hintWithCom string,
) {
	t.Helper()
	stText, err := runCLI([]string{"relocate", "status"}, nil)
	if err != nil {
		t.Fatalf("relocate status text: %v", err)
	}
	assertContainsAllAndExcludes(t, "status text", stText,
		[]string{"r-http", "quick_hash", "active rules 1", "2/0/0/1"},
		[]string{apiToken, respCanary},
	)

	stJSON, err := runCLI([]string{"relocate", "status", "--json"}, nil)
	if err != nil {
		t.Fatalf("relocate status json: %v", err)
	}
	var stDTO RelocateStatusDTO
	if err := jsonv2.Unmarshal([]byte(stJSON), &stDTO); err != nil || !stDTO.Running || len(stDTO.Rules) != 1 {
		t.Fatalf("unexpected status json (%v): %s", err, stJSON)
	}

	runText, err := runCLI([]string{"relocate", "run", "--rule", "r-http", "--task", taskID, "--hint", hintWithCom, "--dry-run"}, nil)
	if err != nil {
		t.Fatalf("relocate run text: %v", err)
	}
	if st.gotReconcile.RuleID != "r-http" || st.gotReconcile.TaskID != taskID || !st.gotReconcile.DryRun || !slices.Equal(st.gotReconcile.Hints, []string{hintWithCom}) {
		t.Fatalf("unexpected reconcile request: %+v", st.gotReconcile)
	}
	assertContainsAllAndExcludes(t, "run text", runText,
		[]string{"Reconciled", "relocated", "hints", hintWithCom, "http_json#0"},
		[]string{apiToken, respCanary},
	)
}

func assertRelocateTestAndHistoryCLI(
	t *testing.T,
	runCLI func([]string, map[string][]byte) (string, error),
	st *relocateAutoMockState,
	taskID, apiToken, ruleHeader, hintWithCom string,
) {
	t.Helper()
	ruleJSON := []byte(`{"id":"draft-ndjson","match":{"source_prefixes":["/tmp/dl"]},"locators":[` +
		`{"type":"http_json","url":"http://127.0.0.1/api1","headers":{"Authorization":"Bearer ` + ruleHeader + `"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]},` +
		`{"type":"http_json","url":"http://127.0.0.1/api2","headers":{"Authorization":"Bearer SecondLocatorCanary888"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}`)
	ndjsonSample := []byte("{\"dest\":\"/data/decoy\"}\n{\"dest\":\"/data/Movies, 4K\"}\n")
	files := map[string][]byte{
		"/tmp/rule.json":     ruleJSON,
		"/tmp/sample.json":   []byte(`{"dest":"/data/Movies, 4K"}`),
		"/tmp/sample.ndjson": ndjsonSample,
	}

	testText, err := runCLI([]string{"relocate", "test", "--rule-file", "/tmp/rule.json", "--sample-file", "/tmp/sample.ndjson", "--task", taskID, "--hint", hintWithCom}, files)
	if err != nil {
		t.Fatalf("relocate test ndjson: %v", err)
	}
	if st.gotTest.Rule == nil || st.gotTest.Rule.ID != "draft-ndjson" || st.gotTest.TaskID != taskID {
		t.Fatalf("unexpected test request: %+v", st.gotTest)
	}
	var decodedSample string
	if err := jsonv2.Unmarshal(st.gotTest.SampleResponse, &decodedSample); err != nil || decodedSample != string(ndjsonSample) {
		t.Fatalf("NDJSON sample_response = (%q, %v), want %q", decodedSample, err, string(ndjsonSample))
	}
	assertContainsAllAndExcludes(t, "test text", testText,
		[]string{
			"Relocate Test:", "draft-ndjson",
			"warn [source_target_overlap @ locator#0]:", "warn [size_verify_zero_settle]:",
			"[would_relocate]", "[PASS]", "[FAIL]", hintWithCom, "[skipped]", "source_prefix mismatch",
		},
		[]string{apiToken, ruleHeader},
	)

	testJSONOut, err := runCLI([]string{"relocate", "test", "--rule-file", "/tmp/rule.json", "--sample-file", "/tmp/sample.json", "--json"}, files)
	if err != nil {
		t.Fatalf("relocate test json sample: %v", err)
	}
	if string(st.gotTest.SampleResponse) != `{"dest":"/data/Movies, 4K"}` {
		t.Fatalf("JSON sample_response = %s", string(st.gotTest.SampleResponse))
	}
	var testDTO RelocateTestResultDTO
	if err := jsonv2.Unmarshal([]byte(testJSONOut), &testDTO); err != nil || len(testDTO.Tasks) != 2 || len(testDTO.PreflightWarnings) != 2 {
		t.Fatalf("unexpected test json output (%v): %s", err, testJSONOut)
	}
	if strings.Contains(testJSONOut, apiToken) {
		t.Fatalf("test json output leaked token: %s", testJSONOut)
	}

	st.testStatus = http.StatusBadRequest
	_, err = runCLI([]string{"relocate", "test", "--rule-file", "/tmp/rule.json"}, files)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || strings.Contains(err.Error(), ruleHeader) {
		t.Fatalf("TestRelocateRule 400 error = %v (must be 400 APIError without header secret)", err)
	}
	st.testStatus = http.StatusOK

	histText, err := runCLI([]string{"relocate", "history", "--rule", "r-http", "--task", taskID, "--action", "relocated", "--limit", "2", "--offset", "1"}, nil)
	if err != nil {
		t.Fatalf("relocate history text: %v", err)
	}
	assertContainsAllAndExcludes(t, "history query", st.gotHistQuery,
		[]string{"rule_id=r-http", "task_id=" + taskID, "action=relocated", "limit=2", "offset=1"},
		nil,
	)
	assertContainsAllAndExcludes(t, "history text", histText,
		[]string{"r-http", "relocated", "http_json#0", hintWithCom, "Showing 1 of 3 relocate history entries (offset 1)"},
		[]string{apiToken},
	)
}

func assertRelocateEmptyAndNilRenderers(t *testing.T) {
	t.Helper()
	styler := termstyle.NewStyler(false)
	for _, fn := range []func(*bytes.Buffer) error{
		func(b *bytes.Buffer) error { return RenderRelocateStatus(b, RelocateStatusDTO{}, styler) },
		func(b *bytes.Buffer) error {
			return RenderRelocateReconcileResult(b, RelocateReconcileResultDTO{}, styler)
		},
		func(b *bytes.Buffer) error {
			return RenderRelocateTestResult(b, RelocateTestResultDTO{
				RuleID:            "empty",
				PreflightWarnings: []RelocateTestPreflightWarningDTO{{Code: "path_not_found", LocatorIndex: -1, Detail: "missing source dir"}},
			}, styler)
		},
		func(b *bytes.Buffer) error { return RenderRelocateHistory(b, RelocateHistoryPageDTO{}, styler) },
	} {
		var buf bytes.Buffer
		if err := fn(&buf); err != nil || buf.Len() == 0 {
			t.Fatalf("empty renderer failed: err=%v out=%q", err, buf.String())
		}
	}
	if err := RenderRelocateStatus(nil, RelocateStatusDTO{}, styler); err != nil {
		t.Fatalf("RenderRelocateStatus(nil): %v", err)
	}
	if err := RenderRelocateReconcileResult(nil, RelocateReconcileResultDTO{}, styler); err != nil {
		t.Fatalf("RenderRelocateReconcileResult(nil): %v", err)
	}
	if err := RenderRelocateTestResult(nil, RelocateTestResultDTO{}, styler); err != nil {
		t.Fatalf("RenderRelocateTestResult(nil): %v", err)
	}
	var emptyWithWarn bytes.Buffer
	if err := RenderRelocateTestResult(&emptyWithWarn, RelocateTestResultDTO{
		RuleID:            "empty-warn",
		PreflightWarnings: []RelocateTestPreflightWarningDTO{{Code: "path_not_found", LocatorIndex: -1, Detail: "missing source dir"}},
	}, styler); err != nil {
		t.Fatalf("RenderRelocateTestResult(empty-warn): %v", err)
	}
	assertContainsAllAndExcludes(t, "empty-warn render", emptyWithWarn.String(),
		[]string{"warn [path_not_found]:", "missing source dir", "No tasks evaluated."},
		nil,
	)
	if err := RenderRelocateHistory(nil, RelocateHistoryPageDTO{}, styler); err != nil {
		t.Fatalf("RenderRelocateHistory(nil): %v", err)
	}
}

func TestRelocateAuto_FileValidationAndClientValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Nil ReadFile -> ErrInvalidAPIConfig
	cmdRule, err := ParseArgs([]string{"relocate", "test", "--rule-file", "/tmp/r.json", "--api-url", srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := RunClientCommandWithOptions(context.Background(), cmdRule, ClientExecOptions{Stdout: &bytes.Buffer{}, HTTPClient: srv.Client()}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("nil ReadFile err = %v, want ErrInvalidAPIConfig", err)
	}

	// Rule file validation errors (no HTTP calls).
	badRulePayloads := []struct {
		name    string
		data    []byte
		wantErr error
	}{
		{"oversized", bytes.Repeat([]byte{' '}, MaxAPIRelocateFileBytes+1), ErrFileTooLarge},
		{"nul byte", []byte("{\"id\":\"r1\"\x00}"), ErrInvalidArgs},
		{"empty", []byte("   "), ErrInvalidArgs},
		{"array", []byte(`[]`), ErrInvalidArgs},
		{"null", []byte(`null`), ErrInvalidArgs},
		{"unknown member", []byte(`{"id":"r1","bogus_field":1,"locators":[{"type":"local_scan","roots":["/data"]}]}`), ErrInvalidArgs},
		{"bad id", []byte(`{"id":"../bad","locators":[{"type":"local_scan","roots":["/data"]}]}`), ErrInvalidArgs},
		{"empty locators", []byte(`{"id":"r1","locators":[]}`), ErrInvalidArgs},
	}
	for _, tc := range badRulePayloads {
		t.Run("rule_"+tc.name, func(t *testing.T) {
			err := RunClientCommandWithOptions(context.Background(), cmdRule, ClientExecOptions{
				Stdout:     &bytes.Buffer{},
				HTTPClient: srv.Client(),
				ReadFile:   func(string, int64) ([]byte, error) { return tc.data, nil },
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("rule %s err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}

	// Sample file validation errors (no HTTP calls).
	cmdSample, err := ParseArgs([]string{"relocate", "test", "--rule", "r1", "--sample-file", "/tmp/s.json", "--api-url", srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	badSamplePayloads := []struct {
		name    string
		data    []byte
		wantErr error
	}{
		{"oversized", bytes.Repeat([]byte{'a'}, MaxAPIRelocateFileBytes+1), ErrFileTooLarge},
		{"nul byte", []byte("{\"a\":1}\x00"), ErrInvalidArgs},
		{"empty", []byte(" \n\t "), ErrInvalidArgs},
		{"null", []byte("null"), ErrInvalidArgs},
		{"empty json string", []byte(`"   "`), ErrInvalidArgs},
		{"escaped nul in json string", []byte(`"bad\u0000nul"`), ErrInvalidArgs},
		{"invalid json", []byte(`{not-json`), ErrInvalidArgs},
		{"bad ndjson line", []byte("{\"a\":1}\n{bad}\n"), ErrInvalidArgs},
	}
	for _, tc := range badSamplePayloads {
		t.Run("sample_"+tc.name, func(t *testing.T) {
			err := RunClientCommandWithOptions(context.Background(), cmdSample, ClientExecOptions{
				Stdout:     &bytes.Buffer{},
				HTTPClient: srv.Client(),
				ReadFile:   func(string, int64) ([]byte, error) { return tc.data, nil },
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("sample %s err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}

	// Direct APIClient validation checks.
	client, err := NewAPIClient(APIClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx := context.Background()

	var zeroClient APIClient
	if _, err := zeroClient.ReconcileRelocate(ctx, RelocateReconcileRequest{}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("zero ReconcileRelocate = %v", err)
	}
	if _, err := zeroClient.TestRelocateRule(ctx, RelocateTestRequest{RuleID: "r1"}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("zero TestRelocateRule = %v", err)
	}
	if _, err := zeroClient.ListRelocateHistory(ctx, RelocateHistoryQuery{}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("zero ListRelocateHistory = %v", err)
	}

	if _, err := client.ReconcileRelocate(ctx, RelocateReconcileRequest{RuleID: "../bad"}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("ReconcileRelocate bad rule = %v", err)
	}
	if _, err := client.ReconcileRelocate(ctx, RelocateReconcileRequest{TaskID: "bad"}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("ReconcileRelocate bad task = %v", err)
	}
	if _, err := client.ReconcileRelocate(ctx, RelocateReconcileRequest{Hints: []string{" /data "}}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("ReconcileRelocate bad hint = %v", err)
	}
	if _, err := client.TestRelocateRule(ctx, RelocateTestRequest{}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("TestRelocateRule empty = %v", err)
	}
	if _, err := client.TestRelocateRule(ctx, RelocateTestRequest{RuleID: "r1", SampleResponse: jsontext.Value("{bad")}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("TestRelocateRule bad sample = %v", err)
	}
	if _, err := client.ListRelocateHistory(ctx, RelocateHistoryQuery{Action: "unknown"}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("ListRelocateHistory bad action = %v", err)
	}
	if _, err := client.ListRelocateHistory(ctx, RelocateHistoryQuery{Limit: maxAutomationPageLimit + 1}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("ListRelocateHistory bad limit = %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("validation failures triggered %d HTTP calls, want 0", hits.Load())
	}
}
