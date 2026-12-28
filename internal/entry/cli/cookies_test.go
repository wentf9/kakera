package cli

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestCookies_ParseArgsAndFailClosedAction(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero CookiesAction
	if zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero CookiesAction = (%v, %q), want invalid", zero.IsValid(), zero.String())
	}
	for _, tc := range []struct {
		act  CookiesAction
		want string
	}{
		{CookiesActionStatus, "status"},
		{CookiesActionImport, "import"},
		{CookiesActionClear, "clear"},
	} {
		if !tc.act.IsValid() || tc.act.String() != tc.want {
			t.Fatalf("CookiesAction %v = (%v, %q)", tc.act, tc.act.IsValid(), tc.act.String())
		}
	}

	// 默认裸 cookies 与 cookies --json 归入 status。
	for _, args := range [][]string{
		{"cookies"},
		{"cookies", "--json"},
		{"cookies", "status", "--json"},
	} {
		cmd, err := ParseArgs(args)
		if err != nil || cmd.Kind != CommandCookies || cmd.Cookies.Action != CookiesActionStatus {
			t.Fatalf("ParseArgs(%v) = (%+v, %v), want status", args, cmd, err)
		}
	}

	impCmd, err := ParseArgs([]string{"cookies", "import", "--replace", "/tmp/c.txt", "--json"})
	if err != nil || impCmd.Kind != CommandCookies || impCmd.Cookies.Action != CookiesActionImport ||
		!impCmd.Cookies.Replace || impCmd.Cookies.FilePath != "/tmp/c.txt" || !impCmd.Cookies.Client.JSON {
		t.Fatalf("ParseArgs(import) = (%+v, %v)", impCmd, err)
	}

	clrCmd, err := ParseArgs([]string{"cookies", "clear", "--domain", "example.com"})
	if err != nil || clrCmd.Kind != CommandCookies || clrCmd.Cookies.Action != CookiesActionClear ||
		clrCmd.Cookies.Domain.OrElse("") != "example.com" {
		t.Fatalf("ParseArgs(clear) = (%+v, %v)", clrCmd, err)
	}

	for _, helpArgs := range [][]string{
		{"help", "cookies"},
		{"cookies", "--help"},
		{"cookies", "import", "-h"},
		{"cookies", "clear", "--help"},
	} {
		h, hErr := ParseArgs(helpArgs)
		if hErr != nil || h.Kind != CommandHelp || h.HelpTopic != "cookies" {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", helpArgs, h, hErr)
		}
	}

	badCases := [][]string{
		{"cookies", "unknown"},
		{"cookies", "status", "extra"},
		{"cookies", "import"},
		{"cookies", "import", "a.txt", "b.txt"},
		{"cookies", "import", "a\nb.txt"},
		{"cookies", "clear", "--domain", "bad domain"},
		{"cookies", "clear", "extra"},
	}
	for _, args := range badCases {
		if _, err := ParseArgs(args); err == nil {
			t.Errorf("ParseArgs(%v) unexpectedly succeeded", args)
		}
	}
}

func TestCookies_StatusImportClearHTTPAndNoPlaintextLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretVal = "SUPER_SECRET_COOKIE_VALUE_999"
	sampleSummary := CookieStoreSummaryDTO{
		FileCount:    1,
		RuntimeCount: 2,
		TotalCount:   3,
		Domains: []CookieDomainSummaryDTO{
			{
				Domain:        "example.com",
				Count:         3,
				SecureCount:   2,
				HTTPOnlyCount: 1,
				SessionCount:  1,
				ExpiredCount:  0,
				Sources:       []string{"file", "runtime"},
				Names:         []string{"sid", "pref"},
			},
		},
	}

	var gotImport ImportHTTPCookiesRequest
	var gotClearDomain string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/http/cookies":
			_ = jsonv2.MarshalWrite(w, sampleSummary)
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/http/cookies/import":
			raw, _ := io.ReadAll(r.Body)
			if err := jsonv2.Unmarshal(raw, &gotImport); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = jsonv2.MarshalWrite(w, ImportHTTPCookiesResponse{Imported: 2, Summary: sampleSummary})
		case r.Method == http.MethodDelete && r.URL.Path == "/kakera/api/v1/http/cookies":
			gotClearDomain = r.URL.Query().Get("domain")
			_ = jsonv2.MarshalWrite(w, ClearHTTPCookiesResponse{Cleared: 2, Summary: CookieStoreSummaryDTO{FileCount: 1, TotalCount: 1}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. status 表格渲染。
	stCmd, err := ParseArgs([]string{"cookies", "status", "--api-url", srv.URL, "--color", "never"})
	if err != nil {
		t.Fatal(err)
	}
	var stOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), stCmd, ClientExecOptions{
		Stdout:     &stOut,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("cookies status: %v", err)
	}
	for _, want := range []string{"HTTP Cookies:", "total=3", "example.com", "file,runtime", "sid, pref"} {
		if !strings.Contains(stOut.String(), want) {
			t.Errorf("status output missing %q:\n%s", want, stOut.String())
		}
	}

	// 2. import --replace 发送精确请求体且输出绝不含明文 Cookie 值。
	impCmd, err := ParseArgs([]string{"cookies", "import", "--replace", "cookies.txt", "--api-url", srv.URL, "--color", "never"})
	if err != nil {
		t.Fatal(err)
	}
	netscapeBody := "# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tTRUE\t0\tsid\t" + secretVal + "\n"
	var impOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), impCmd, ClientExecOptions{
		Stdout:     &impOut,
		HTTPClient: srv.Client(),
		ReadFile:   func(string, int64) ([]byte, error) { return []byte(netscapeBody), nil },
	}); err != nil {
		t.Fatalf("cookies import: %v", err)
	}
	if gotImport.Mode != "replace" || gotImport.Content != netscapeBody {
		t.Fatalf("unexpected import payload: %+v", gotImport)
	}
	if strings.Contains(impOut.String(), secretVal) {
		t.Fatalf("cookies import output leaked plaintext cookie value:\n%s", impOut.String())
	}

	// 3. clear --domain 发送精确 query 参数。
	clrCmd, err := ParseArgs([]string{"cookies", "clear", "--domain", "example.com", "--api-url", srv.URL, "--json"})
	if err != nil {
		t.Fatal(err)
	}
	var clrOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), clrCmd, ClientExecOptions{
		Stdout:     &clrOut,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("cookies clear: %v", err)
	}
	if gotClearDomain != "example.com" {
		t.Fatalf("clear query domain = %q, want example.com", gotClearDomain)
	}
	var clrResp ClearHTTPCookiesResponse
	if err := jsonv2.Unmarshal(clrOut.Bytes(), &clrResp); err != nil || clrResp.Cleared != 2 {
		t.Fatalf("unexpected clear JSON output: %s (err=%v)", clrOut.String(), err)
	}

	// 4. import 缺失 ReadFile / 超体积 / 空文件 fail-closed。
	if err := RunClientCommandWithOptions(context.Background(), impCmd, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
	}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("nil ReadFile err = %v, want ErrInvalidAPIConfig", err)
	}
	if err := RunClientCommandWithOptions(context.Background(), impCmd, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
		ReadFile:   func(string, int64) ([]byte, error) { return []byte("   \n"), nil },
	}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("empty cookie file err = %v, want ErrInvalidArgs", err)
	}
}

func TestAdd_LoadCookiesMergeAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var lastReq AddTaskRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/kakera/api/v1/tasks" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if err := jsonv2.Unmarshal(raw, &lastReq); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = jsonv2.MarshalWrite(w, TaskDTO{ID: "00000000000000aa", State: "pending", Name: "f.bin"})
	}))
	defer srv.Close()

	// 1. 显式 -H "Cookie: sid=explicit" 优先级高于 --load-cookies 返回的同名 sid，同时合并新键 theme=dark。
	cmd, err := ParseArgs([]string{
		"add",
		"--api-url", srv.URL,
		"--load-cookies", "/tmp/c.txt",
		"-H", "X-Test: 1",
		"-H", "Cookie: sid=explicit; keep=yes",
		"https://example.com/f.bin",
	})
	if err != nil {
		t.Fatalf("ParseArgs(add --load-cookies): %v", err)
	}
	err = RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
		MatchCookies: func(path string, uris []string) (string, error) {
			if path != "/tmp/c.txt" || !slices.Equal(uris, []string{"https://example.com/f.bin"}) {
				t.Fatalf("unexpected MatchCookies args: %q, %v", path, uris)
			}
			return "sid=fromfile; theme=dark", nil
		},
	})
	if err != nil {
		t.Fatalf("RunClientCommandWithOptions: %v", err)
	}
	wantHeaders := []string{"X-Test: 1", "Cookie: sid=explicit; keep=yes; theme=dark"}
	gotHeaders := []string(nil)
	if lastReq.Options != nil {
		gotHeaders, _ = lastReq.Options.Header.Get()
	}
	if !slices.Equal(gotHeaders, wantHeaders) {
		t.Fatalf("Options.Header = %v, want %v", gotHeaders, wantHeaders)
	}

	// 2. 未配置 MatchCookies 回调时 fail-closed 返回 ErrInvalidAPIConfig。
	if err := RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
	}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("nil MatchCookies err = %v, want ErrInvalidAPIConfig", err)
	}

	// 3. MatchCookies 返回控制字符时 fail-closed 拦截。
	if err := RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
		MatchCookies: func(string, []string) (string, error) {
			return "a=1\r\nX-Injected: evil", nil
		},
	}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("control-char cookie err = %v, want ErrInvalidArgs", err)
	}
}
