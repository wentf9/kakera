package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/termstyle"
)

const sampleMetalinkV4XML = `<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="release-1.0.iso">
    <size>2048</size>
    <hash type="sha-256">e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855</hash>
    <url priority="1">https://mirror1.example.com/release-1.0.iso</url>
    <url priority="2">https://mirror2.example.com/release-1.0.iso</url>
  </file>
</metalink>`

func TestAddMetalink_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	cmd, err := ParseArgs([]string{
		"add-metalink",
		"/tmp/release.meta4",
		"-d", "/downloads/iso",
		"--select-file", "0,2-3",
		"--max-download-limit", "5M",
		"--proxy-override", "direct",
		"--position", "2",
		"--paused",
		"--category", "linux",
		"--tag", "iso,lts",
		"--tag", "verified",
		"--api-url", "http://127.0.0.1:6802/",
		"--token", "meta-secret",
		"--json",
		"--color", "never",
		"--timeout", "20s",
	})
	if err != nil {
		t.Fatalf("ParseArgs(add-metalink): %v", err)
	}
	if cmd.Kind != CommandAddMetalink {
		t.Fatalf("Kind = %v, want CommandAddMetalink", cmd.Kind)
	}
	f := cmd.AddMetalink
	if f.MetalinkPath != "/tmp/release.meta4" {
		t.Fatalf("MetalinkPath = %q", f.MetalinkPath)
	}
	if v, ok := f.Dir.Get(); !ok || v != "/downloads/iso" {
		t.Fatalf("Dir = (%q, %v)", v, ok)
	}
	if sel, ok := f.SelectFile.Get(); !ok || sel.String() != "0,2-3" {
		t.Fatalf("SelectFile = (%v, %v)", sel, ok)
	}
	if dl, ok := f.MaxDownloadLimit.Get(); !ok || dl.BytesPerSec() != 5*1024*1024 {
		t.Fatalf("MaxDownloadLimit = (%v, %v)", dl, ok)
	}
	if po, ok := f.ProxyOverride.Get(); !ok || !po.IsDirect() {
		t.Fatalf("ProxyOverride = (%v, %v)", po, ok)
	}
	if pos, ok := f.Position.Get(); !ok || pos != 2 {
		t.Fatalf("Position = (%v, %v)", pos, ok)
	}
	if paused, ok := f.Paused.Get(); !ok || !paused {
		t.Fatalf("Paused = (%v, %v)", paused, ok)
	}
	if cat, ok := f.Category.Get(); !ok || cat != "linux" {
		t.Fatalf("Category = (%q, %v)", cat, ok)
	}
	if !slices.Equal(f.Tags, []string{"iso", "lts", "verified"}) {
		t.Fatalf("Tags = %v", f.Tags)
	}
	if !f.Client.JSON || f.Client.Color != termstyle.ColorModeNever || f.Client.ResolveTimeout() != 20*time.Second {
		t.Fatalf("unexpected client flags: %+v", f.Client)
	}

	helpCmd, err := ParseArgs([]string{"help", "add-metalink"})
	if err != nil || helpCmd.Kind != CommandHelp || helpCmd.HelpTopic != "add-metalink" {
		t.Fatalf("help add-metalink = (%+v, %v)", helpCmd, err)
	}
	usage := helpCmd.Usage("kakera")
	for _, want := range []string{
		"kakera add-metalink [flags] <metalink-file>",
		"-d, --dir", "--select-file", "0-based", "--max-download-limit", "--proxy-override",
		"--position", "--paused", "--category", "--tag", "--json",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatAddMetalinkUsage missing %q:\n%s", want, usage)
		}
	}
}

func TestAddMetalink_ParseErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{"missing file", []string{"add-metalink"}, ErrInvalidArgs},
		{"extra positional arg", []string{"add-metalink", "a.meta4", "b.meta4"}, ErrInvalidArgs},
		{"empty path", []string{"add-metalink", "   "}, ErrInvalidArgs},
		{"control char path", []string{"add-metalink", "a\nb.meta4"}, ErrInvalidArgs},
		{"invalid select-file negative", []string{"add-metalink", "--select-file", "-1", "a.meta4"}, ErrInvalidFlag},
		{"negative position", []string{"add-metalink", "--position", "-1", "a.meta4"}, ErrInvalidFlag},
		{"invalid max-download-limit", []string{"add-metalink", "--max-download-limit", "bad", "a.meta4"}, ErrInvalidFlag},
	}
	for _, tc := range cases {
		if _, err := ParseArgs(tc.args); !errors.Is(err, tc.wantErr) {
			t.Errorf("case %q: err = %v, want %v", tc.name, err, tc.wantErr)
		}
	}
}

func TestAddMetalink_RunCommandHTTPAndPrevalidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var gotReq map[string]any
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/kakera/api/v1/tasks/metalink" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		if err := jsonv2.Unmarshal(raw, &gotReq); err != nil {
			t.Errorf("decode body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = jsonv2.MarshalWrite(w, AddMetalinkResponse{
			Items: []TaskDTO{
				{ID: "0000000000000001", State: "pending", Name: "release-1.0.iso"},
				{ID: "0000000000000002", State: "pending", Name: "checksums.txt"},
			},
		})
	}))
	defer srv.Close()

	// 1. 正常提交并渲染纯文本多任务输出。
	parsed, err := ParseArgs([]string{
		"add-metalink",
		"release.meta4",
		"--api-url", srv.URL,
		"--token", "tok-meta",
		"--dir", "/dl",
		"--select-file", "0-1",
		"--proxy-override", "direct",
		"--category", "iso",
		"--tag", "m4",
		"--position", "0",
		"--paused",
		"--max-download-limit", "1M",
		"--color", "never",
	})
	if err != nil {
		t.Fatalf("ParseArgs: %v", err)
	}
	var out bytes.Buffer
	err = RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
		Stdout:     &out,
		HTTPClient: srv.Client(),
		ReadFile: func(path string, maxBytes int64) ([]byte, error) {
			if path != "release.meta4" || maxBytes != MaxAPIMetalinkFileBytes {
				t.Fatalf("unexpected readFile(%q, %d)", path, maxBytes)
			}
			return []byte(sampleMetalinkV4XML), nil
		},
	})
	if err != nil {
		t.Fatalf("RunClientCommandWithOptions: %v", err)
	}
	if gotAuth != "Bearer tok-meta" {
		t.Fatalf("Authorization = %q, want Bearer tok-meta", gotAuth)
	}
	wantB64 := base64.StdEncoding.EncodeToString([]byte(sampleMetalinkV4XML))
	optsMap, _ := gotReq["options"].(map[string]any)
	if gotReq["metalink_base64"] != wantB64 || gotReq["category"] != "iso" || gotReq["paused"] != true ||
		optsMap == nil || optsMap["dir"] != "/dl" || optsMap["select_file"] != "0-1" ||
		optsMap["max_download_limit"] != "1048576" || optsMap["proxy_override"] != "direct" {
		t.Fatalf("unexpected JSON request body: %+v", gotReq)
	}
	if !strings.Contains(out.String(), "0000000000000001") || !strings.Contains(out.String(), "0000000000000002") {
		t.Fatalf("unexpected text output:\n%s", out.String())
	}

	// 2. JSON 输出完整结构。
	parsedJSON, err := ParseArgs([]string{"add-metalink", "release.meta4", "--api-url", srv.URL, "--json"})
	if err != nil {
		t.Fatal(err)
	}
	var jsonOut bytes.Buffer
	err = RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &jsonOut,
		HTTPClient: srv.Client(),
		ReadFile:   func(string, int64) ([]byte, error) { return []byte(sampleMetalinkV4XML), nil },
	})
	if err != nil {
		t.Fatalf("RunClientCommandWithOptions(json): %v", err)
	}
	var decoded AddMetalinkResponse
	if err := jsonv2.Unmarshal(jsonOut.Bytes(), &decoded); err != nil || len(decoded.Items) != 2 {
		t.Fatalf("unexpected JSON output: %s (err=%v)", jsonOut.String(), err)
	}

	// 3. 本地预校验拦截非法 XXE/XML、超体积和缺失 ReadFile。
	if err := RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
	}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("nil ReadFile err = %v, want ErrInvalidAPIConfig", err)
	}
	if err := RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
		ReadFile:   func(string, int64) ([]byte, error) { return make([]byte, MaxAPIMetalinkFileBytes+1), nil },
	}); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversize metalink err = %v, want ErrFileTooLarge", err)
	}
	xxe := []byte(`<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe "boom">]><metalink xmlns="urn:ietf:params:xml:ns:metalink"></metalink>`)
	if err := RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
		ReadFile:   func(string, int64) ([]byte, error) { return xxe, nil },
	}); err == nil {
		t.Fatal("expected XXE metalink to be rejected locally before API call")
	}
}
