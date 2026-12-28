package cli_test

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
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

func TestTagActionKindFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.TagActionKind
	if zero != cli.TagActionInvalid || zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero TagActionKind = (%v, %v, %q)", zero, zero.IsValid(), zero.String())
	}
	if outOfRange := cli.TagActionKind(99); outOfRange.IsValid() || outOfRange.String() != "invalid" {
		t.Fatalf("out-of-range TagActionKind = (%v, %q)", outOfRange.IsValid(), outOfRange.String())
	}
	for _, tc := range []struct {
		kind cli.TagActionKind
		want string
	}{
		{cli.TagActionList, "ls"},
		{cli.TagActionCreate, "create"},
		{cli.TagActionRemove, "rm"},
		{cli.TagActionTaskAdd, "add"},
		{cli.TagActionTaskDel, "del"},
		{cli.TagActionTaskSet, "set"},
	} {
		if !tc.kind.IsValid() || tc.kind.String() != tc.want {
			t.Fatalf("%v = (valid=%v str=%q), want (true, %q)", tc.kind, tc.kind.IsValid(), tc.kind.String(), tc.want)
		}
	}
}

func TestParseTagArgs_AllActionsAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, args := range [][]string{{"tag"}, {"tag", "--json"}, {"tag", "ls"}} {
		cmd, err := cli.ParseArgs(args)
		if err != nil || cmd.Kind != cli.CommandTag || cmd.Tag.Action != cli.TagActionList {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", args, cmd, err)
		}
	}
	for _, args := range [][]string{{"tag", "--help"}, {"help", "tag"}, {"tag", "set", "--help"}} {
		cmd, err := cli.ParseArgs(args)
		if err != nil || cmd.Kind != cli.CommandHelp || !strings.Contains(cmd.Usage("kakera"), "tag") {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", args, cmd, err)
		}
	}
	if !strings.Contains(cli.FormatUsage("kakera"), "tag") {
		t.Fatal("top-level usage missing tag command")
	}

	createCmd, err := cli.ParseArgs([]string{"tag", "create", "pt", "4k", "pt"})
	if err != nil || createCmd.Tag.Action != cli.TagActionCreate || !slices.Equal(createCmd.Tag.Tags, []string{"4k", "pt"}) {
		t.Fatalf("ParseArgs(tag create) = (%+v, %v)", createCmd, err)
	}
	rmCmd, err := cli.ParseArgs([]string{"tag", "rm", "lang/en"})
	if err != nil || rmCmd.Tag.Action != cli.TagActionRemove || rmCmd.Tag.Name != "lang/en" {
		t.Fatalf("ParseArgs(tag rm) = (%+v, %v)", rmCmd, err)
	}
	addCmd, err := cli.ParseArgs([]string{"tag", "add", "0123456789abcdef", "hdr", "4k"})
	if err != nil || addCmd.Tag.Action != cli.TagActionTaskAdd || addCmd.Tag.ID != "0123456789abcdef" ||
		!slices.Equal(addCmd.Tag.Tags, []string{"4k", "hdr"}) {
		t.Fatalf("ParseArgs(tag add) = (%+v, %v)", addCmd, err)
	}
	delCmd, err := cli.ParseArgs([]string{"tag", "del", "0123456789abcdef", "hdr"})
	if err != nil || delCmd.Tag.Action != cli.TagActionTaskDel || !slices.Equal(delCmd.Tag.Tags, []string{"hdr"}) {
		t.Fatalf("ParseArgs(tag del) = (%+v, %v)", delCmd, err)
	}
	setCmd, err := cli.ParseArgs([]string{"tag", "set", "0123456789abcdef", "4k", "pt"})
	if err != nil || setCmd.Tag.Action != cli.TagActionTaskSet || setCmd.Tag.Clear || !slices.Equal(setCmd.Tag.Tags, []string{"4k", "pt"}) {
		t.Fatalf("ParseArgs(tag set) = (%+v, %v)", setCmd, err)
	}
	clearCmd, err := cli.ParseArgs([]string{"tag", "set", "0123456789abcdef", "--clear"})
	if err != nil || clearCmd.Tag.Action != cli.TagActionTaskSet || !clearCmd.Tag.Clear || len(clearCmd.Tag.Tags) != 0 {
		t.Fatalf("ParseArgs(tag set --clear) = (%+v, %v)", clearCmd, err)
	}

	for _, args := range [][]string{
		{"tag", "unknown"},
		{"tag", "ls", "extra"},
		{"tag", "create"},
		{"tag", "create", "bad,tag"},
		{"tag", "rm"},
		{"tag", "rm", "a", "b"},
		{"tag", "add", "0123456789abcdef"},
		{"tag", "del", "bad-id", "4k"},
		{"tag", "del", "8000000000000000", "4k"},
		{"tag", "set", "0123456789abcdef"},
		{"tag", "set", "0123456789abcdef", "--clear", "4k"},
	} {
		if _, err := cli.ParseArgs(args); err == nil {
			t.Fatalf("ParseArgs(%v) expected error, got nil", args)
		}
	}
}

func TestRunTagCommand_AllSixActionsAndRendering(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		mu      sync.Mutex
		putBody map[string][]string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveMockTagCmdAPI(w, r, &mu, &putBody)
	}))
	defer srv.Close()

	run := func(args ...string) string {
		t.Helper()
		full := append([]string{"tag"}, args...)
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

	assertTagCommandOutputs(t, run, &mu, &putBody)
}

func assertTagCommandOutputs(t *testing.T, run func(...string) string, mu *sync.Mutex, putBody *map[string][]string) {
	t.Helper()
	if outLS := run("ls"); !strings.Contains(outLS, "TAG") || !strings.Contains(outLS, "4k") {
		t.Fatalf("tag ls output:\n%s", outLS)
	}
	if outCreate := run("create", "hdr", "4k"); !strings.Contains(outCreate, "hdr") {
		t.Fatalf("tag create output:\n%s", outCreate)
	}
	if outRM := run("rm", "4k"); !strings.Contains(outRM, "Deleted") || !strings.Contains(outRM, "2 task(s)") {
		t.Fatalf("tag rm output:\n%s", outRM)
	}
	if outAdd := run("add", "0123456789abcdef", "4k"); !strings.Contains(outAdd, "Updated") || !strings.Contains(outAdd, "4k") {
		t.Fatalf("tag add output:\n%s", outAdd)
	}
	if outDel := run("del", "0123456789abcdef", "hdr"); !strings.Contains(outDel, "Updated") {
		t.Fatalf("tag del output:\n%s", outDel)
	}
	if outSet := run("set", "0123456789abcdef", "4k", "pt"); !strings.Contains(outSet, "4k, pt") {
		t.Fatalf("tag set output:\n%s", outSet)
	}
	if outClr := run("set", "0123456789abcdef", "--clear"); !strings.Contains(outClr, "Cleared") {
		t.Fatalf("tag set --clear output:\n%s", outClr)
	}
	mu.Lock()
	if tags, ok := (*putBody)["tags"]; !ok || len(tags) != 0 {
		mu.Unlock()
		t.Fatalf("tag set --clear payload = %+v, want empty tags array", *putBody)
	}
	mu.Unlock()

	var emptyBuf bytes.Buffer
	if err := cli.RenderTagList(&emptyBuf, cli.TagListDTO{}, termstyle.NewStyler(false)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emptyBuf.String(), "No tags found.") {
		t.Fatalf("empty RenderTagList = %q", emptyBuf.String())
	}
}

func serveMockTagCmdAPI(w http.ResponseWriter, r *http.Request, mu *sync.Mutex, putBody *map[string][]string) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tags":
		_, _ = w.Write([]byte(`{"items":[{"name":"4k","task_count":2,"created_at":"2026-12-14T12:00:00Z"}]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tags":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"items":[{"name":"4k","task_count":2,"created_at":"2026-12-14T12:00:00Z"},{"name":"hdr","task_count":0,"created_at":"2026-12-14T12:00:00Z"}]}`))
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tags/"):
		_, _ = w.Write([]byte(`{"status":"ok","affected_tasks":2}`))
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/tags"):
		var m map[string][]string
		_ = jsonv2.Unmarshal(body, &m)
		mu.Lock()
		*putBody = m
		mu.Unlock()
		if len(m["tags"]) == 0 {
			_, _ = w.Write([]byte(`{"id":"0123456789abcdef","protocol":"http","state":"paused","name":"f.mkv","tags":[],"uris":[],"files":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"0123456789abcdef","protocol":"http","state":"paused","name":"f.mkv","tags":["4k","pt"],"uris":[],"files":[]}`))
	case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && strings.HasSuffix(r.URL.Path, "/tags"):
		_, _ = w.Write([]byte(`{"id":"0123456789abcdef","protocol":"http","state":"paused","name":"f.mkv","tags":["4k"],"uris":[],"files":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
