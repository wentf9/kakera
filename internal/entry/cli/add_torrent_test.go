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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/termstyle"
)

func buildValidTestTorrent(t *testing.T, name string) []byte {
	t.Helper()
	bStr := func(s string) []byte {
		return []byte(strconv.Itoa(len(s)) + ":" + s)
	}
	bBytes := func(b []byte) []byte {
		var buf bytes.Buffer
		buf.WriteString(strconv.Itoa(len(b)))
		buf.WriteByte(':')
		buf.Write(b)
		return buf.Bytes()
	}
	bInt := func(n int64) []byte {
		return []byte("i" + strconv.FormatInt(n, 10) + "e")
	}
	bDict := func(kvs ...[]byte) []byte {
		var buf bytes.Buffer
		buf.WriteByte('d')
		for _, kv := range kvs {
			buf.Write(kv)
		}
		buf.WriteByte('e')
		return buf.Bytes()
	}
	pieces := bytes.Repeat([]byte{0x42}, 20)
	info := bDict(
		bStr("length"), bInt(1024),
		bStr("name"), bStr(name),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
	)
	return bDict(
		bStr("announce"), bStr("https://tracker.example/announce"),
		bStr("info"), info,
	)
}

func TestAddTorrent_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	cmd, err := ParseArgs([]string{
		"add-torrent",
		"/tmp/ubuntu.torrent",
		"https://seed1.example/ubuntu.iso",
		"https://seed2.example/ubuntu.iso",
		"-d", "/downloads/bt",
		"--select-file", "0-2,4",
		"--bt-sequential",
		"--max-download-limit", "10M",
		"--max-upload-limit", "2M",
		"--proxy-override", "direct",
		"--seed-ratio", "1.5",
		"--seed-time", "30m",
		"--position", "0",
		"--paused",
		"--api-url", "http://127.0.0.1:6802/",
		"--token", "bt-secret",
		"--json",
		"--color", "never",
		"--timeout", "20s",
	})
	if err != nil {
		t.Fatalf("ParseArgs(add-torrent): %v", err)
	}
	if cmd.Kind != CommandAddTorrent {
		t.Fatalf("Kind = %v, want CommandAddTorrent", cmd.Kind)
	}
	assertFullAddTorrentFlags(t, cmd.AddTorrent)

	bare, err := ParseArgs([]string{"add-torrent", "sample.torrent"})
	if err != nil {
		t.Fatalf("ParseArgs(bare): %v", err)
	}
	assertBareAddTorrentFlags(t, bare.AddTorrent)
	assertAddTorrentHelpUsage(t)
}

func assertFullAddTorrentFlags(t *testing.T, f AddTorrentFlags) {
	t.Helper()
	wantSeeds := []string{"https://seed1.example/ubuntu.iso", "https://seed2.example/ubuntu.iso"}
	if f.TorrentPath != "/tmp/ubuntu.torrent" || !slices.Equal(f.WebSeedURIs, wantSeeds) {
		t.Fatalf("path=%q seeds=%v", f.TorrentPath, f.WebSeedURIs)
	}
	if v, ok := f.Dir.Get(); !ok || v != "/downloads/bt" {
		t.Fatalf("Dir = (%q, %v)", v, ok)
	}
	if sel, ok := f.SelectFile.Get(); !ok || sel.String() != "0-2,4" {
		t.Fatalf("SelectFile = (%v, %v)", sel, ok)
	}
	if seq, ok := f.BTSequential.Get(); !ok || !seq {
		t.Fatalf("BTSequential = (%v, %v)", seq, ok)
	}
	if dl, ok := f.MaxDownloadLimit.Get(); !ok || dl.BytesPerSec() != 10*1024*1024 {
		t.Fatalf("MaxDownloadLimit = (%v, %v)", dl, ok)
	}
	if ul, ok := f.MaxUploadLimit.Get(); !ok || ul.BytesPerSec() != 2*1024*1024 {
		t.Fatalf("MaxUploadLimit = (%v, %v)", ul, ok)
	}
	if po, ok := f.ProxyOverride.Get(); !ok || !po.IsDirect() {
		t.Fatalf("ProxyOverride = (%v, %v)", po, ok)
	}
	if ratio, ok := f.SeedRatio.Get(); !ok || ratio != 1.5 {
		t.Fatalf("SeedRatio = (%v, %v)", ratio, ok)
	}
	if st, ok := f.SeedTime.Get(); !ok {
		t.Fatalf("SeedTime = (%v, %v)", st, ok)
	} else if dur, hasDur := st.Duration(); !hasDur || dur.Std() != 30*time.Minute {
		t.Fatalf("SeedTime.Duration = (%v, %v)", dur, hasDur)
	}
	if pos, ok := f.Position.Get(); !ok || pos != 0 {
		t.Fatalf("Position = (%v, %v)", pos, ok)
	}
	if paused, ok := f.Paused.Get(); !ok || !paused {
		t.Fatalf("Paused = (%v, %v)", paused, ok)
	}
	if !f.Client.JSON || f.Client.Color != termstyle.ColorModeNever || f.Client.ResolveTimeout() != 20*time.Second {
		t.Fatalf("unexpected client flags: %+v", f.Client)
	}
}

func assertBareAddTorrentFlags(t *testing.T, f AddTorrentFlags) {
	t.Helper()
	if f.TorrentPath != "sample.torrent" || len(f.WebSeedURIs) != 0 {
		t.Fatalf("unexpected bare target: path=%q seeds=%v", f.TorrentPath, f.WebSeedURIs)
	}
	anySet := f.Dir.IsSome() || f.SelectFile.IsSome() || f.BTSequential.IsSome() ||
		f.MaxDownloadLimit.IsSome() || f.MaxUploadLimit.IsSome() ||
		f.SeedRatio.IsSome() || f.SeedTime.IsSome() || f.Position.IsSome()
	if anySet {
		t.Fatalf("bare add-torrent should leave optional flags unset: %+v", f)
	}
}

func assertAddTorrentHelpUsage(t *testing.T) {
	t.Helper()
	helpCmd, err := ParseArgs([]string{"help", "add-torrent"})
	if err != nil || helpCmd.Kind != CommandHelp || helpCmd.HelpTopic != "add-torrent" {
		t.Fatalf("help add-torrent = (%+v, %v)", helpCmd, err)
	}
	usage := helpCmd.Usage("kakera")
	for _, want := range []string{
		"kakera add-torrent [flags] <torrent-file> [webseed-uri...]",
		"-d, --dir", "--select-file", "--bt-sequential",
		"--max-download-limit", "--max-upload-limit",
		"--seed-ratio", "--seed-time", "--position", "--api-url", "--json",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatAddTorrentUsage missing %q:\n%s", want, usage)
		}
	}
	if strings.Contains(usage, "\x1b[") {
		t.Fatalf("FormatAddTorrentUsage emitted raw ANSI escapes: %q", usage)
	}
	subHelp, err := ParseArgs([]string{"add-torrent", "-h"})
	if err != nil || subHelp.Kind != CommandHelp || subHelp.HelpTopic != "add-torrent" {
		t.Fatalf("add-torrent -h = (%+v, %v)", subHelp, err)
	}
}

func TestAddTorrent_ParseErrorsAndSecretRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const canary = "TorrentSecretCanary7711"
	cases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "missing torrent file", args: []string{"add-torrent"}, wantErr: ErrInvalidArgs},
		{name: "empty torrent file", args: []string{"add-torrent", ""}, wantErr: ErrInvalidArgs},
		{name: "whitespace torrent file", args: []string{"add-torrent", "   "}, wantErr: ErrInvalidArgs},
		{name: "control char torrent file", args: []string{"add-torrent", "a\nb.torrent"}, wantErr: ErrInvalidArgs},
		{name: "nul char torrent file", args: []string{"add-torrent", "a\x00b.torrent"}, wantErr: ErrInvalidArgs},
		{name: "control char webseed", args: []string{"add-torrent", "a.torrent", "https://example.com/a\nb"}, wantErr: ErrInvalidArgs},
		{name: "empty webseed", args: []string{"add-torrent", "a.torrent", "   "}, wantErr: ErrInvalidArgs},
		{name: "invalid select-file negative", args: []string{"add-torrent", "--select-file", "-1", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "invalid select-file descending", args: []string{"add-torrent", "--select-file", "5-2", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "invalid select-file control char", args: []string{"add-torrent", "--select-file", "1\n", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "invalid bt-sequential", args: []string{"add-torrent", "--bt-sequential=maybe", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "invalid max-download-limit", args: []string{"add-torrent", "--max-download-limit", "-1M", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "invalid max-upload-limit", args: []string{"add-torrent", "--max-upload-limit", "bad", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "negative seed-ratio", args: []string{"add-torrent", "--seed-ratio", "-0.5", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "negative zero seed-ratio", args: []string{"add-torrent", "--seed-ratio", "-0", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "NaN seed-ratio", args: []string{"add-torrent", "--seed-ratio", "NaN", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "Inf seed-ratio", args: []string{"add-torrent", "--seed-ratio", "Inf", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "control char seed-ratio", args: []string{"add-torrent", "--seed-ratio", "1.5\n", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "negative seed-time", args: []string{"add-torrent", "--seed-time", "-5m", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "invalid seed-time", args: []string{"add-torrent", "--seed-time", "forever", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "control char seed-time", args: []string{"add-torrent", "--seed-time", "10m\n", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "negative position", args: []string{"add-torrent", "--position", "-1", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "non-numeric position", args: []string{"add-torrent", "--position", "top", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "token redaction on control char", args: []string{"add-torrent", "--token", canary + "\nbad", "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "dashed token redaction", args: []string{"add-torrent", "---token=" + canary, "a.torrent"}, wantErr: ErrInvalidFlag},
		{name: "api-url creds redaction", args: []string{"add-torrent", "--api-url", "ftp://u:" + canary + "@host", "a.torrent"}, wantErr: ErrInvalidFlag},
	}

	for _, tc := range cases {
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

func TestAddTorrent_ExecutionAndPayloadVerification(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		taskID = "0123456789abcdef"
		secret = "AddTorrentBearerSecret-99"
	)
	torrentBlob := buildValidTestTorrent(t, "debian-12.iso")
	wantB64 := base64.StdEncoding.EncodeToString(torrentBlob)

	var (
		hitCount   atomic.Int32
		gotAuth    string
		gotRawBody map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/kakera/api/v1/tasks/torrent" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		rawBytes, _ := io.ReadAll(r.Body)
		var raw map[string]any
		if err := jsonv2.Unmarshal(rawBytes, &raw); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotRawBody = raw
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = jsonv2.MarshalWrite(w, TaskDTO{
			ID:       taskID,
			Protocol: "bt",
			State:    "pending",
			Name:     "debian-12.iso",
		})
	}))
	defer srv.Close()

	parsed, err := ParseArgs([]string{
		"add-torrent",
		"--api-url", srv.URL,
		"--token", secret,
		"--color", "never",
		"-d", "/srv/dl",
		"--select-file", "0,2-3",
		"--bt-sequential=false",
		"--max-download-limit", "0",
		"--max-upload-limit", "0",
		"--proxy-override", "direct",
		"--seed-ratio", "0",
		"--seed-time", "unlimited",
		"--position", "0",
		"--paused",
		"/local/debian.torrent",
		"https://mirror.example/debian-12.iso",
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotPath string
	var gotMaxBytes int64
	var out, errOut bytes.Buffer
	err = RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
		ReadFile: func(path string, maxBytes int64) ([]byte, error) {
			gotPath = path
			gotMaxBytes = maxBytes
			return torrentBlob, nil
		},
	})
	if err != nil {
		t.Fatalf("RunClientCommandWithOptions(add-torrent): %v", err)
	}
	if gotPath != "/local/debian.torrent" || gotMaxBytes != MaxAPITorrentFileBytes {
		t.Fatalf("ReadFile called with (%q, %d), want (/local/debian.torrent, %d)", gotPath, gotMaxBytes, MaxAPITorrentFileBytes)
	}
	if gotAuth != "Bearer "+secret {
		t.Fatalf("Authorization = %q, want Bearer token", gotAuth)
	}
	assertFullAddTorrentPayload(t, gotRawBody, wantB64)
	if !strings.Contains(out.String(), "Added") || !strings.Contains(out.String(), taskID) || !strings.Contains(out.String(), "debian-12.iso") {
		t.Fatalf("unexpected text output: %q", out.String())
	}

	gotRawBody = nil
	parsedJSON, err := ParseArgs([]string{
		"add-torrent",
		"--api-url", srv.URL,
		"--json",
		"/local/debian.torrent",
	})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = RunClientCommandWithOptions(context.Background(), parsedJSON, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: srv.Client(),
		ReadFile: func(string, int64) ([]byte, error) {
			return torrentBlob, nil
		},
	})
	if err != nil {
		t.Fatalf("RunClientCommandWithOptions(add-torrent --json): %v", err)
	}
	for _, omitted := range []string{"uris", "category", "tags", "position", "paused", "options"} {
		if _, exists := gotRawBody[omitted]; exists {
			t.Errorf("unset field %q should be omitted from JSON body: %#v", omitted, gotRawBody)
		}
	}
	var decoded TaskDTO
	if err := jsonv2.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("json decode stdout %q: %v", out.String(), err)
	}
	if decoded.ID != taskID || decoded.Protocol != "bt" || decoded.Name != "debian-12.iso" {
		t.Fatalf("decoded TaskDTO = %+v", decoded)
	}
}

func assertFullAddTorrentPayload(t *testing.T, body map[string]any, wantB64 string) {
	t.Helper()
	if body["torrent_base64"] != wantB64 {
		t.Fatalf("torrent_base64 mismatch")
	}
	if pos, ok := body["position"].(float64); !ok || pos != 0 {
		t.Fatalf("position = %#v, want explicit 0", body["position"])
	}
	if paused, ok := body["paused"].(bool); !ok || !paused {
		t.Fatalf("paused = %#v, want true", body["paused"])
	}
	optsMap, ok := body["options"].(map[string]any)
	if !ok {
		t.Fatalf("options missing or wrong type: %#v", body["options"])
	}
	if optsMap["dir"] != "/srv/dl" || optsMap["select_file"] != "0,2-3" ||
		optsMap["max_download_limit"] != "0" || optsMap["max_upload_limit"] != "0" ||
		optsMap["proxy_override"] != "direct" ||
		optsMap["seed_ratio"] != float64(0) || optsMap["seed_time"] != "unlimited" {
		t.Fatalf("unexpected options map: %#v", optsMap)
	}
	if seq, ok := optsMap["bt_sequential"].(bool); !ok || seq {
		t.Fatalf("options.bt_sequential = %#v, want explicit false", optsMap["bt_sequential"])
	}
	urisRaw, ok := body["uris"].([]any)
	if !ok || len(urisRaw) != 1 || urisRaw[0] != "https://mirror.example/debian-12.iso" {
		t.Fatalf("unexpected uris: %#v", body["uris"])
	}
}

func TestAddTorrent_FailClosedValidationBeforeNetwork(t *testing.T) {
	defer goleak.VerifyNone(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	parsed, err := ParseArgs([]string{"add-torrent", "--api-url", srv.URL, "token:PathSecret99.torrent"})
	if err != nil {
		t.Fatal(err)
	}

	if err := RunClientCommand(context.Background(), parsed, nil, nil, false, nil); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("nil ReadFile err = %v, want ErrInvalidAPIConfig", err)
	}

	oversized := bytes.Repeat([]byte{'a'}, MaxAPITorrentFileBytes+1)
	err = RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
		HTTPClient: srv.Client(),
		ReadFile: func(string, int64) ([]byte, error) {
			return oversized, nil
		},
	})
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversized blob err = %v, want ErrFileTooLarge", err)
	}
	if strings.Contains(err.Error(), "PathSecret99") {
		t.Fatalf("oversized error leaked secret path: %q", err.Error())
	}

	err = RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
		HTTPClient: srv.Client(),
		ReadFile: func(string, int64) ([]byte, error) {
			return []byte("not-a-bencode-torrent"), nil
		},
	})
	if !errors.Is(err, task.ErrInvalidTorrent) {
		t.Fatalf("corrupt torrent err = %v, want task.ErrInvalidTorrent", err)
	}
	if strings.Contains(err.Error(), "PathSecret99") {
		t.Fatalf("corrupt error leaked secret path: %q", err.Error())
	}

	err = RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
		HTTPClient: srv.Client(),
		ReadFile: func(string, int64) ([]byte, error) {
			return nil, nil
		},
	})
	if !errors.Is(err, task.ErrInvalidTorrent) {
		t.Fatalf("empty torrent err = %v, want task.ErrInvalidTorrent", err)
	}

	readSentinel := errors.New("permission denied")
	err = RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
		HTTPClient: srv.Client(),
		ReadFile: func(string, int64) ([]byte, error) {
			return nil, readSentinel
		},
	})
	if !errors.Is(err, readSentinel) {
		t.Fatalf("read err = %v, want wrapped %v", err, readSentinel)
	}
	if strings.Contains(err.Error(), "PathSecret99") {
		t.Fatalf("read error leaked secret path: %q", err.Error())
	}

	if hits.Load() != 0 {
		t.Fatalf("HTTP server was hit %d times during local pre-validation failures, want 0", hits.Load())
	}

	var zero APIClient
	if _, err := zero.AddTorrent(context.Background(), AddTorrentRequest{TorrentBase64: "ZGU="}); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("zero.AddTorrent err = %v, want ErrInvalidAPIConfig", err)
	}
	client, err := NewAPIClient(APIClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.AddTorrent(context.Background(), AddTorrentRequest{}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("empty TorrentBase64 err = %v, want ErrInvalidArgs", err)
	}
}

func TestRunAddTorrentCommandWithTaxonomy(t *testing.T) {
	defer goleak.VerifyNone(t)

	blob := buildValidTestTorrent(t, "release.mkv")
	var got AddTorrentRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/kakera/api/v1/tasks/torrent" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = jsonv2.Unmarshal(raw, &got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"0123456789abcdef","protocol":"bt","state":"pending","name":"release.mkv",` +
			`"category":"movies/4k","tags":["4k","hdr"],"uris":[],` +
			`"progress":{"total_length":0,"completed_length":0,"uploaded_length":0},` +
			`"metrics":{"download_speed":0,"upload_speed":0,"connections":0,"num_seeders":0},"files":[]}`))
	}))
	defer srv.Close()

	parsed, err := ParseArgs([]string{
		"add-torrent", "--api-url", srv.URL, "--category", "movies/4k", "--tag", "hdr,4k", "release.torrent",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), parsed, ClientExecOptions{
		Stdout:     &out,
		HTTPClient: srv.Client(),
		ReadFile:   func(string, int64) ([]byte, error) { return blob, nil },
	}); err != nil {
		t.Fatalf("RunClientCommandWithOptions: %v", err)
	}
	if got.Category != "movies/4k" || !slices.Equal(got.Tags, []string{"4k", "hdr"}) {
		t.Fatalf("POST /kakera/api/v1/tasks/torrent taxonomy = (cat=%q tags=%v), want (movies/4k, [4k hdr])", got.Category, got.Tags)
	}
}
