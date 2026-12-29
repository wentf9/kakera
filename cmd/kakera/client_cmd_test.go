package main

import (
	"bytes"
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
)

func buildMinimalTestTorrentBytes(t *testing.T, name string) []byte {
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
	info := bDict(
		bStr("length"), bInt(512),
		bStr("name"), bStr(name),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(bytes.Repeat([]byte{0x11}, 20)),
	)
	return bDict(
		bStr("announce"), bStr("https://tracker.example/announce"),
		bStr("info"), info,
	)
}

func TestReadScopedFileBounded(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := t.TempDir()
	samplePath := filepath.Join(dir, "sample.bin")
	payload := []byte("hello-kakera")
	if err := os.WriteFile(samplePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := readScopedFileBounded(sfs, samplePath, int64(len(payload)))
	if err != nil {
		t.Fatalf("readScopedFileBounded exact: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q, want %q", got, payload)
	}

	if _, err := readScopedFileBounded(sfs, samplePath, int64(len(payload)-1)); !errors.Is(err, cli.ErrFileTooLarge) {
		t.Fatalf("oversized err = %v, want cli.ErrFileTooLarge", err)
	}

	if _, err := readScopedFileBounded(sfs, filepath.Join(dir, "missing.bin"), 1024); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("missing file err = %v, want ports.ErrNotFound", err)
	}

	if _, err := readScopedFileBounded(sfs, dir, 1024); err == nil {
		t.Fatal("expected error reading directory")
	}

	var zeroSFS osfs.ScopedFS
	if _, err := readScopedFileBounded(nil, samplePath, 1024); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("nil sfs err = %v, want ports.ErrInvalidArgument", err)
	}
	if _, err := readScopedFileBounded(&zeroSFS, samplePath, 1024); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero sfs err = %v, want ports.ErrInvalidArgument", err)
	}
	if _, err := readScopedFileBounded(sfs, samplePath, 0); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero maxBytes err = %v, want ports.ErrInvalidArgument", err)
	}
	if _, err := readScopedFileBounded(sfs, samplePath, math.MaxInt64); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("MaxInt64 maxBytes err = %v, want ports.ErrInvalidArgument", err)
	}
}

func TestRunProcessWithContext_AddTorrentAndRetryWiring(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		idErr    = "00000000000000aa"
		idPaused = "00000000000000bb"
	)
	torrentBytes := buildMinimalTestTorrentBytes(t, "arch.iso")
	wantB64 := base64.StdEncoding.EncodeToString(torrentBytes)

	var (
		torrentHits atomic.Int32
		resumeHits  atomic.Int32
		gotB64      string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks/torrent":
			torrentHits.Add(1)
			var req cli.AddTorrentRequest
			if err := jsonv2.UnmarshalRead(r.Body, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			gotB64 = req.TorrentBase64
			w.WriteHeader(http.StatusCreated)
			_ = jsonv2.MarshalWrite(w, cli.TaskDTO{ID: idErr, Protocol: "bt", State: "pending", Name: "arch.iso"})
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks/"+idErr:
			_ = jsonv2.MarshalWrite(w, cli.TaskDTO{ID: idErr, State: "error"})
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks/"+idPaused:
			_ = jsonv2.MarshalWrite(w, cli.TaskDTO{ID: idPaused, State: "paused"})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks/"+idErr+"/resume":
			resumeHits.Add(1)
			_ = jsonv2.MarshalWrite(w, cli.StatusResponse{Status: "ok"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	validTorrentPath := filepath.Join(tmpDir, "arch.torrent")
	if err := os.WriteFile(validTorrentPath, torrentBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	corruptTorrentPath := filepath.Join(tmpDir, "corrupt.torrent")
	if err := os.WriteFile(corruptTorrentPath, []byte("not-bencode"), 0o600); err != nil {
		t.Fatal(err)
	}
	oversizedTorrentPath := filepath.Join(tmpDir, "huge.torrent")
	if err := os.WriteFile(oversizedTorrentPath, bytes.Repeat([]byte{'x'}, cli.MaxAPITorrentFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(
		context.Background(),
		[]string{"add-torrent", "--api-url", srv.URL, "--color", "never", validTorrentPath},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeOK {
		t.Fatalf("add-torrent valid code = %d, stderr = %q", code, stderr.String())
	}
	if gotB64 != wantB64 || !strings.Contains(stdout.String(), "Added "+idErr) {
		t.Fatalf("unexpected add-torrent result: b64Match=%v stdout=%q", gotB64 == wantB64, stdout.String())
	}

	hitsBefore := torrentHits.Load()
	for _, badPath := range []string{filepath.Join(tmpDir, "missing.torrent"), corruptTorrentPath, oversizedTorrentPath} {
		stdout.Reset()
		stderr.Reset()
		code = runProcessWithContext(
			context.Background(),
			[]string{"add-torrent", "--api-url", srv.URL, badPath},
			strings.NewReader(""),
			&stdout,
			&stderr,
			staticEnv{},
			nil,
		)
		if code != exitCodeError {
			t.Fatalf("add-torrent %s code = %d, want %d (stderr=%q)", badPath, code, exitCodeError, stderr.String())
		}
	}
	if torrentHits.Load() != hitsBefore {
		t.Fatalf("invalid local torrent files triggered %d HTTP calls, want 0", torrentHits.Load()-hitsBefore)
	}

	stderr.Reset()
	if code := runProcessWithContext(context.Background(), []string{"add-torrent"}, strings.NewReader(""), &stdout, &stderr, staticEnv{}, nil); code != exitCodeUsage {
		t.Fatalf("add-torrent missing arg code = %d, want %d", code, exitCodeUsage)
	}
	if code := runProcessWithContext(context.Background(), []string{"retry", "--all", idErr}, strings.NewReader(""), &stdout, &stderr, staticEnv{}, nil); code != exitCodeUsage {
		t.Fatalf("retry --all <id> code = %d, want %d", code, exitCodeUsage)
	}

	stderr.Reset()
	code = runProcessWithContext(
		context.Background(),
		[]string{"retry", "--api-url", srv.URL, "--color", "never", idPaused},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeError || !strings.Contains(stderr.String(), "kakera resume") {
		t.Fatalf("retry paused = (%d, %q), want exitCodeError with kakera resume", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runProcessWithContext(
		context.Background(),
		[]string{"retry", "--api-url", srv.URL, "--color", "never", idErr},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeOK || !strings.Contains(stdout.String(), "Retried "+idErr) || resumeHits.Load() != 1 {
		t.Fatalf("retry error = (%d, stdout=%q, stderr=%q, hits=%d)", code, stdout.String(), stderr.String(), resumeHits.Load())
	}
}

func TestRunProcessWithContext_WatchAndRSSDispatch(t *testing.T) {
	defer goleak.VerifyNone(t)

	var watchHits, rssHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/watch/status":
			watchHits.Add(1)
			_ = jsonv2.MarshalWrite(w, cli.WatchStatusDTO{
				Enabled: true, WatchEnabled: true, PollInterval: "10s", SettleDelay: "2s",
				Dirs: []cli.WatchDirStatusDTO{{ID: "inbox", Path: "/watch", Enabled: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/watch/scan":
			watchHits.Add(1)
			_ = jsonv2.MarshalWrite(w, cli.WatchScanResultDTO{WatchID: "inbox", DirsScanned: 1, FilesEnqueued: 1})
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/rss/feeds":
			rssHits.Add(1)
			_ = jsonv2.MarshalWrite(w, cli.RSSFeedListResponse{
				Items: []cli.RSSFeedDTO{{ID: "feed-1", Name: "PT", URL: "https://pt.example/rss", Enabled: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/rss/rules/test":
			rssHits.Add(1)
			_ = jsonv2.MarshalWrite(w, cli.TestRSSRuleResponse{
				TotalItems: 1, MatchedItems: 1,
				Items: []cli.TestRSSRuleItemDTO{{Title: "Show S01E01 1080p", Matched: true, EpisodeKeys: []string{"S01E01"}}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","message":"missing"}`))
		}
	}))
	defer srv.Close()

	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runProcessWithContext(context.Background(), args, strings.NewReader(""), &stdout, &stderr, staticEnv{}, nil)
		return code, stdout.String(), stderr.String()
	}

	code, out, errOut := run("watch", "status", "--api-url", srv.URL, "--color", "never")
	if code != exitCodeOK || !strings.Contains(out, "inbox") || errOut != "" {
		t.Fatalf("watch status = (%d, %q, %q)", code, out, errOut)
	}
	code, out, errOut = run("watch", "scan", "--id", "inbox", "--json", "--api-url", srv.URL)
	if code != exitCodeOK || !strings.Contains(out, `"dirs_scanned": 1`) || errOut != "" {
		t.Fatalf("watch scan --json = (%d, %q, %q)", code, out, errOut)
	}
	code, out, errOut = run("rss", "feed", "ls", "--api-url", srv.URL, "--color", "never")
	if code != exitCodeOK || !strings.Contains(out, "feed-1") || errOut != "" {
		t.Fatalf("rss feed ls = (%d, %q, %q)", code, out, errOut)
	}
	code, out, errOut = run("rss", "rule", "test", "--include", "1080p", "--sample", "Show S01E01 1080p", "--api-url", srv.URL, "--color", "never")
	if code != exitCodeOK || !strings.Contains(out, "MATCH") || !strings.Contains(out, "S01E01") || errOut != "" {
		t.Fatalf("rss rule test = (%d, %q, %q)", code, out, errOut)
	}
	if watchHits.Load() != 2 || rssHits.Load() != 2 {
		t.Fatalf("unexpected hit counts watch=%d rss=%d", watchHits.Load(), rssHits.Load())
	}

	// Help dispatch returns exitCodeOK and prints usage.
	for _, helpArgs := range [][]string{{"watch", "--help"}, {"rss", "--help"}, {"help", "watch"}, {"help", "rss"}} {
		code, out, errOut = run(helpArgs...)
		if code != exitCodeOK || !strings.Contains(out, "Usage:") || errOut != "" {
			t.Fatalf("%v = (%d, %q, %q)", helpArgs, code, out, errOut)
		}
	}

	// Usage error returns exitCodeUsage and redacts secrets.
	code, _, errOut = run("rss", "feed", "add", "--name", "PT", "--url", "ftp://pt.example/rss?passkey=CLISECRET999")
	if code != exitCodeUsage || strings.Contains(errOut, "CLISECRET999") {
		t.Fatalf("bad rss feed add = (%d, %q)", code, errOut)
	}

	// API 404 returns exitCodeError.
	code, _, errOut = run("rss", "feed", "get", "missing", "--api-url", srv.URL)
	if code != exitCodeError || !strings.Contains(errOut, "not_found") {
		t.Fatalf("rss feed get 404 = (%d, %q)", code, errOut)
	}
}

func TestClientNormalizedReadOnlyFS_ErrorNormalizationAndNoFollow(t *testing.T) {
	defer goleak.VerifyNone(t)

	adapter, err := newOSFSWatchFSAdapter(osfs.NewScopedFS())
	if err != nil {
		t.Fatalf("newOSFSWatchFSAdapter: %v", err)
	}
	openDir := func(raw string) (fs.FS, func() error, error) {
		localDir, parseErr := pathalg.ParseLocalDirFor(raw, osfs.HostLocalPathFlavor())
		if parseErr != nil {
			return nil, nil, parseErr
		}
		rofs, closer, openErr := adapter.OpenReadOnlyFS(localDir)
		if openErr != nil {
			return nil, nil, openErr
		}
		return rofs, closer.Close, nil
	}

	root := t.TempDir()
	regFile := filepath.Join(root, "film.mkv")
	if err := os.WriteFile(regFile, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(root, "Movies")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "ok.mkv"), []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}

	rofs, closeFn, err := openDir(root)
	if err != nil {
		t.Fatalf("openDir(root): %v", err)
	}
	defer func() { _ = closeFn() }()
	fi, err := fs.Stat(rofs, "Movies/ok.mkv")
	if err != nil || fi.Size() != 4 {
		t.Fatalf("fs.Stat(Movies/ok.mkv) = (%v, %v)", fi, err)
	}

	if _, _, err := openDir(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("openDir(missing) err = %v, want fs.ErrNotExist", err)
	}
	if _, _, err := openDir(regFile); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("openDir(regFile) err = %v, want fs.ErrInvalid", err)
	}
	if _, _, err := openDir(filepath.Join(regFile, "sub")); !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("openDir(regFile/sub) err = %v, want fs.ErrInvalid or fs.ErrNotExist", err)
	}
	if _, err := fs.Stat(rofs, "film.mkv/nested"); !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("fs.Stat(film.mkv/nested) err = %v, want fs.ErrInvalid or fs.ErrNotExist", err)
	}

	if runtime.GOOS != "windows" {
		assertNormalizedReadOnlyFSSymlinksNoFollow(t, root, rofs, openDir)
	}
}

func assertNormalizedReadOnlyFSSymlinksNoFollow(
	t *testing.T,
	root string,
	rofs fs.FS,
	openDir func(string) (fs.FS, func() error, error),
) {
	t.Helper()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	if _, err := fs.Stat(rofs, "escape/secret.txt"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("fs.Stat(escape/secret.txt) err = %v, want fs.ErrInvalid", err)
	}

	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "film.mkv"), []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(root, "dir_link")
	loopRoot := filepath.Join(root, "loop_root")
	for _, pair := range [][2]string{
		{realDir, dirLink},
		{loopRoot, loopRoot},
		{"real/film.mkv", filepath.Join(root, "intra_file_link")},
		{"real", filepath.Join(root, "intra_dir_link")},
		{"intra_loop", filepath.Join(root, "intra_loop")},
	} {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, badRoot := range []string{dirLink, loopRoot, filepath.Join(loopRoot, "sub")} {
		if _, _, err := openDir(badRoot); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("openDir(%q) err = %v, want fs.ErrInvalid", badRoot, err)
		}
	}
	if _, ok := rofs.(fs.ReadLinkFS); !ok {
		t.Fatalf("normalizedReadOnlyFS (%T) does not implement fs.ReadLinkFS", rofs)
	}
	for _, name := range []string{"intra_file_link", "intra_dir_link", "intra_loop"} {
		lfi, lErr := fs.Lstat(rofs, name)
		if lErr != nil || lfi.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("fs.Lstat(%q) = (%v, %v), want ModeSymlink", name, lfi, lErr)
		}
	}
	if _, sErr := fs.Stat(rofs, "intra_loop"); !errors.Is(sErr, fs.ErrInvalid) {
		t.Fatalf("fs.Stat(intra_loop) err = %v, want fs.ErrInvalid", sErr)
	}
}

type relocateDispatchCounters struct {
	statusHits    atomic.Int32
	reconcileHits atomic.Int32
	testHits      atomic.Int32
	historyHits   atomic.Int32
}

func newRelocateDispatchTestServer(taskID string, c *relocateDispatchCounters) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/relocate/status":
			c.statusHits.Add(1)
			_ = jsonv2.MarshalWrite(w, cli.RelocateStatusDTO{
				Enabled: true, RelocateEnabled: true, Running: true,
				PollInterval: "15s", EventDebounce: "2s", SettleDelay: "0s", HTTPTimeout: "15s",
				MaxResponseBytes: 4 << 20, HistoryRetentionDays: 90, RulesActive: 1,
				Rules: []cli.RelocateRuleStatusDTO{{ID: "media-rule", Enabled: true, SourceCheck: "any_missing", VerifyMode: "auto", LocatorCount: 2}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/relocate/reconcile":
			c.reconcileHits.Add(1)
			var req cli.RelocateReconcileRequest
			if err := jsonv2.UnmarshalRead(r.Body, &req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = jsonv2.MarshalWrite(w, cli.RelocateReconcileResultDTO{
				Evaluated: 1, DryRun: 1,
				Items: []cli.RelocateReconcileItemDTO{{
					RuleID: req.RuleID, TaskID: req.TaskID, FromDir: "/tmp/dl", ToDir: "/data/movies",
					LocatorKind: "hints", LocatorIndex: -1, VerifyMode: "quick_hash", Action: "dry_run",
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/relocate/test":
			c.testHits.Add(1)
			var req cli.RelocateTestRequest
			if err := jsonv2.UnmarshalRead(r.Body, &req); err != nil || req.Rule == nil || len(req.SampleResponse) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":"bad_request","message":"invalid test request"}`))
				return
			}
			_ = jsonv2.MarshalWrite(w, cli.RelocateTestResultDTO{
				RuleID: req.Rule.ID,
				Tasks: []cli.RelocateTestTaskTraceDTO{{
					TaskID: taskID, TaskName: "movie.mkv", FromDir: "/tmp/dl",
					Matched: true, SourceReady: true, SourceCheck: "any_missing",
					Decision: "would_relocate", Action: "dry_run", VerifyMode: "quick_hash", SelectedDir: "/data/movies",
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/relocate/history":
			c.historyHits.Add(1)
			if r.URL.Query().Get("rule_id") == "missing" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":"not_found","message":"rule missing"}`))
				return
			}
			_ = jsonv2.MarshalWrite(w, cli.RelocateHistoryPageDTO{
				Total: 1, Limit: 10, Offset: 0,
				Items: []cli.RelocateHistoryItemDTO{{
					ID: 1, RuleID: "media-rule", TaskID: taskID, TaskName: "movie.mkv",
					FromDir: "/tmp/dl", ToDir: "/data/movies", LocatorKind: "local_scan", LocatorIndex: 0,
					VerifyMode: "quick_hash", Action: "relocated", ProcessedAt: "2026-12-29T12:00:00Z",
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestRunProcessWithContext_RelocateAutoDispatch(t *testing.T) {
	defer goleak.VerifyNone(t)

	const taskID = "00000000000000ab"
	var counters relocateDispatchCounters
	srv := newRelocateDispatchTestServer(taskID, &counters)
	defer srv.Close()

	tmpDir := t.TempDir()
	ruleFile := filepath.Join(tmpDir, "draft.json")
	if err := os.WriteFile(ruleFile, []byte(`{"id":"draft-1","match":{"source_prefixes":["/tmp/dl"]},"locators":[{"type":"local_scan","roots":["/data"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sampleFile := filepath.Join(tmpDir, "sample.ndjson")
	if err := os.WriteFile(sampleFile, []byte("{\"dest\":\"/data/a\"}\n{\"dest\":\"/data/movies\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runProcessWithContext(context.Background(), args, strings.NewReader(""), &stdout, &stderr, staticEnv{}, nil)
		return code, stdout.String(), stderr.String()
	}

	assertOKContains := func(label, want string, args ...string) {
		t.Helper()
		code, out, errOut := run(args...)
		if code != exitCodeOK || !strings.Contains(out, want) || errOut != "" {
			t.Fatalf("%s = (%d, %q, %q), want exitCodeOK containing %q", label, code, out, errOut, want)
		}
	}

	assertOKContains("status", "media-rule", "relocate", "status", "--api-url", srv.URL, "--color", "never")
	assertOKContains("run", `"dry_run": 1`, "relocate", "run", "--rule", "media-rule", "--task", taskID, "--hint", "/data/movies", "--dry-run", "--json", "--api-url", srv.URL)
	assertOKContains("test", "would_relocate", "relocate", "test", "--rule-file", ruleFile, "--sample-file", sampleFile, "--task", taskID, "--api-url", srv.URL, "--color", "never")
	assertOKContains("history", "/data/movies", "relocate", "history", "--rule", "media-rule", "--action", "relocated", "--limit", "10", "--api-url", srv.URL, "--color", "never")
	if counters.statusHits.Load() != 1 || counters.reconcileHits.Load() != 1 || counters.testHits.Load() != 1 || counters.historyHits.Load() != 1 {
		t.Fatalf("unexpected hit counts status=%d run=%d test=%d history=%d",
			counters.statusHits.Load(), counters.reconcileHits.Load(), counters.testHits.Load(), counters.historyHits.Load())
	}

	for _, helpArgs := range [][]string{{"relocate", "--help"}, {"relocate", "status", "--help"}, {"relocate", "test", "--help"}, {"help", "relocate"}} {
		assertOKContains("help", "kakera relocate status", helpArgs...)
	}

	code, _, errOut := run("relocate", "history", "--action", "bogus", "--token", "CLISECRET_RELOC")
	if code != exitCodeUsage || strings.Contains(errOut, "CLISECRET_RELOC") {
		t.Fatalf("bad relocate history action = (%d, %q)", code, errOut)
	}
	code, _, errOut = run("relocate", "history", "--rule", "missing", "--api-url", srv.URL)
	if code != exitCodeError || !strings.Contains(errOut, "not_found") {
		t.Fatalf("relocate history 404 = (%d, %q)", code, errOut)
	}
}
