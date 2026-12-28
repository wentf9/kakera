package cli_test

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
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

func TestCategoryActionKindFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.CategoryActionKind
	if zero != cli.CategoryActionInvalid || zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero CategoryActionKind = (%v, %v, %q)", zero, zero.IsValid(), zero.String())
	}
	if outOfRange := cli.CategoryActionKind(99); outOfRange.IsValid() || outOfRange.String() != "invalid" {
		t.Fatalf("out-of-range CategoryActionKind = (%v, %q)", outOfRange.IsValid(), outOfRange.String())
	}
	for _, tc := range []struct {
		kind cli.CategoryActionKind
		want string
	}{
		{cli.CategoryActionList, "ls"},
		{cli.CategoryActionGet, "get"},
		{cli.CategoryActionAdd, "add"},
		{cli.CategoryActionSet, "set"},
		{cli.CategoryActionRemove, "rm"},
		{cli.CategoryActionAssign, "assign"},
		{cli.CategoryActionClear, "clear"},
	} {
		if !tc.kind.IsValid() || tc.kind.String() != tc.want {
			t.Fatalf("%v = (valid=%v str=%q), want (true, %q)", tc.kind, tc.kind.IsValid(), tc.kind.String(), tc.want)
		}
	}
}

func TestParseCategoryArgs_AllActionsValidationAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertParseCategoryValidCases(t)
	assertParseCategoryInvalidCases(t)
}

func assertParseCategoryValidCases(t *testing.T) {
	t.Helper()
	for _, args := range [][]string{{"category"}, {"category", "--json"}, {"category", "ls"}} {
		cmd, err := cli.ParseArgs(args)
		if err != nil || cmd.Kind != cli.CommandCategory || cmd.Category.Action != cli.CategoryActionList {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", args, cmd, err)
		}
	}
	for _, args := range [][]string{{"category", "--help"}, {"help", "category"}, {"category", "add", "--help"}} {
		cmd, err := cli.ParseArgs(args)
		if err != nil || cmd.Kind != cli.CommandHelp || !strings.Contains(cmd.Usage("kakera"), "category") {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", args, cmd, err)
		}
	}
	if !strings.Contains(cli.FormatUsage("kakera"), "category") {
		t.Fatal("top-level usage missing category command")
	}

	addCmd, err := cli.ParseArgs([]string{
		"category", "add", "movies/4k",
		"--dir", "movies/4k",
		"--temp-dir", "/ssd/tmp",
		"--proxy-override", "direct",
		"--max-download-limit", "5M",
		"--max-upload-limit", "0",
		"--seed-ratio", "0",
		"--seed-time", "unlimited",
		"--bt-sequential=false",
		"--option", "header=Authorization: Bearer Tok1",
		"--option", "header=X-Trace: 1",
		"--option", "user_agent=cat-ua",
	})
	if err != nil || addCmd.Category.Action != cli.CategoryActionAdd || addCmd.Category.Name != "movies/4k" {
		t.Fatalf("ParseArgs(category add) = (%+v, %v)", addCmd, err)
	}
	hdrs, _ := addCmd.Category.Options.Header.Get()
	st, ok := addCmd.Category.SeedTime.Get()
	if len(hdrs) != 2 || addCmd.Category.Options.UserAgent.OrElse("") != "cat-ua" ||
		addCmd.Category.BTSequential.OrElse(true) || !ok || !st.IsUnlimited() {
		t.Fatalf("category add options mismatch: %+v", addCmd.Category)
	}

	setCmd, err := cli.ParseArgs([]string{
		"category", "set", "movies/4k", "--max-download-limit", "0", "--clear", "seed_ratio,dir",
	})
	if err != nil || setCmd.Category.Action != cli.CategoryActionSet ||
		!slices.Equal(setCmd.Category.ClearKeys, []string{"seed_ratio", "dir"}) {
		t.Fatalf("ParseArgs(category set) = (%+v, %v)", setCmd, err)
	}

	assignCmd, err := cli.ParseArgs([]string{"category", "assign", "0123456789abcdef", "movies/4k"})
	if err != nil || assignCmd.Category.Action != cli.CategoryActionAssign || assignCmd.Category.ID != "0123456789abcdef" || assignCmd.Category.Name != "movies/4k" {
		t.Fatalf("ParseArgs(category assign) = (%+v, %v)", assignCmd, err)
	}
	clearCmd, err := cli.ParseArgs([]string{"category", "clear", "0123456789abcdef"})
	if err != nil || clearCmd.Category.Action != cli.CategoryActionClear || clearCmd.Category.ID != "0123456789abcdef" {
		t.Fatalf("ParseArgs(category clear) = (%+v, %v)", clearCmd, err)
	}
}

func assertParseCategoryInvalidCases(t *testing.T) {
	t.Helper()
	badArgs := [][]string{
		{"category", "unknown"},
		{"category", "ls", "extra"},
		{"category", "get"},
		{"category", "add", "../bad"},
		{"category", "set", "movies"},
		{"category", "set", "movies", "--dir", "a", "--clear", "dir"},
		{"category", "set", "movies", "--dir", "a", "--option", "dir=b"},
		{"category", "set", "movies", "--clear", "out"},
		{"category", "set", "movies", "--clear", "unknown_key"},
		{"category", "add", "movies", "--option", "out=x.bin"},
		{"category", "add", "movies", "--option", "max_concurrent_downloads=2"},
		{"category", "add", "movies", "--option", "split=4", "--option", "split=8"},
		{"category", "assign", "bad-id", "movies"},
		{"category", "assign", "8000000000000000", "movies"},
		{"category", "assign", "0123456789abcdef"},
		{"category", "clear"},
	}
	for _, args := range badArgs {
		if _, err := cli.ParseArgs(args); err == nil {
			t.Fatalf("ParseArgs(%v) expected error, got nil", args)
		}
	}

	_, err := cli.ParseArgs([]string{"category", "add", "movies", "--option", "Authorization: Bearer SuperSecretCat99"})
	if !errors.Is(err, cli.ErrInvalidFlag) || strings.Contains(err.Error(), "SuperSecretCat99") {
		t.Fatalf("malformed --option leaked secret or wrong err: %v", err)
	}
	_, err = cli.ParseArgs([]string{"category", "add", "movies", "--option", "proxy_override=http://u:SuperSecretPw88@h:8080\n"})
	if !errors.Is(err, cli.ErrInvalidFlag) || strings.Contains(err.Error(), "SuperSecretPw88") {
		t.Fatalf("control-char --option leaked secret or wrong err: %v", err)
	}
}

func TestRunCategoryCommand_AllSevenActionsAndRendering(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		mu         sync.Mutex
		methods    []string
		lastPut    cli.UpsertCategoryRequest
		lastPat    cli.PatchCategoryRequest
		lastPatRaw string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		methods = append(methods, r.Method+" "+r.URL.EscapedPath())
		if r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/categories" {
			_ = jsonv2.Unmarshal(body, &lastPut)
		}
		if r.Method == http.MethodPatch {
			lastPatRaw = string(body)
			_ = jsonv2.Unmarshal(body, &lastPat)
		}
		mu.Unlock()
		serveMockCategoryCmdAPI(w, r)
	}))
	defer srv.Close()

	run := func(args ...string) string {
		t.Helper()
		full := append([]string{"category"}, args...)
		full = append(full, "--api-url", srv.URL, "--color", "never")
		parsed, err := cli.ParseArgs(full)
		if err != nil {
			t.Fatalf("ParseArgs(%v): %v", full, err)
		}
		var out bytes.Buffer
		if err := cli.RunClientCommandWithOptions(context.Background(), parsed, cli.ClientExecOptions{
			Stdout:     &out,
			HTTPClient: srv.Client(),
		}); err != nil {
			t.Fatalf("run(%v): %v", full, err)
		}
		return out.String()
	}

	outLS := run("ls")
	if !strings.Contains(outLS, "NAME") || !strings.Contains(outLS, "DIR") || !strings.Contains(outLS, "movies/4k") || !strings.Contains(outLS, "5242880") {
		t.Fatalf("category ls output:\n%s", outLS)
	}
	if outJSON := run("ls", "--json"); !strings.Contains(outJSON, `"movies/4k"`) {
		t.Fatalf("category ls --json:\n%s", outJSON)
	}
	outGet := run("get", "movies/4k")
	if !strings.Contains(outGet, "Category:") || !strings.Contains(outGet, "movies/4k") || strings.Contains(outGet, "SecretProxyPw77") {
		t.Fatalf("category get output:\n%s", outGet)
	}
	_ = run("add", "movies/4k", "--dir", "movies/4k", "--max-download-limit", "5M", "--seed-ratio", "0", "--bt-sequential=false")
	_ = run("set", "movies/4k", "--max-download-limit", "0", "--clear", "seed_ratio")
	outRM := run("rm", "movies/4k")
	if !strings.Contains(outRM, "Deleted") || !strings.Contains(outRM, "2 task(s)") {
		t.Fatalf("category rm output:\n%s", outRM)
	}
	outAssign := run("assign", "0123456789abcdef", "movies/4k")
	if !strings.Contains(outAssign, "Assigned") || !strings.Contains(outAssign, "movies/4k") {
		t.Fatalf("category assign output:\n%s", outAssign)
	}
	outClear := run("clear", "0123456789abcdef")
	if !strings.Contains(outClear, "Cleared") {
		t.Fatalf("category clear output:\n%s", outClear)
	}

	mu.Lock()
	defer mu.Unlock()
	if lastPut.Options.Dir.OrElse("") != "movies/4k" || lastPut.Options.SequentialDownload.OrElse(true) {
		t.Fatalf("POST payload mismatch: %+v", lastPut)
	}
	rate, hasRate := lastPat.Options.MaxDownloadLimit.Get()
	if !hasRate || rate.String() != "0" || !lastPat.Options.SeedRatio.IsClear() ||
		!strings.Contains(lastPatRaw, `"seed_ratio":null`) {
		t.Fatalf("PATCH payload mismatch: %+v raw=%s", lastPat, lastPatRaw)
	}

	var emptyBuf bytes.Buffer
	if err := cli.RenderCategoryList(&emptyBuf, cli.CategoryListDTO{}, termstyle.NewStyler(false)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emptyBuf.String(), "No categories found.") {
		t.Fatalf("empty RenderCategoryList = %q", emptyBuf.String())
	}
}

func serveMockCategoryCmdAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	catJSON := `{"name":"movies/4k","options":{"dir":"movies/4k","max_download_limit":"5242880","seed_ratio":0,"bt_sequential":false,"proxy_override":"http://u:SecretProxyPw77@p:8080","user_agent":"ua-test"},"task_count":1}`
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/categories":
		_, _ = w.Write([]byte(`{"items":[` + catJSON + `]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/categories":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(catJSON))
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/categories/") && r.Method == http.MethodDelete:
		_, _ = w.Write([]byte(`{"status":"ok","affected_tasks":2}`))
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/categories/"):
		_, _ = w.Write([]byte(catJSON))
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/category"):
		_, _ = w.Write([]byte(`{"id":"0123456789abcdef","protocol":"http","state":"paused","name":"f.mkv",` +
			`"category":"movies/4k","tags":[],"uris":[],` +
			`"progress":{"total_length":0,"completed_length":0,"uploaded_length":0},` +
			`"metrics":{"download_speed":0,"upload_speed":0,"connections":0,"num_seeders":0},"files":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
