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
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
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

func TestOpenReadOnlyDirFS_ErrorNormalization(t *testing.T) {
	defer goleak.VerifyNone(t)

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

	// Valid directory opens and stats files inside root.
	rofs, closer, err := openReadOnlyDirFS(root)
	if err != nil {
		t.Fatalf("openReadOnlyDirFS(root): %v", err)
	}
	defer func() { _ = closer.Close() }()
	fi, err := fs.Stat(rofs, "Movies/ok.mkv")
	if err != nil || fi.Size() != 4 {
		t.Fatalf("fs.Stat(Movies/ok.mkv) = (%v, %v)", fi, err)
	}

	// Missing directory maps to fs.ErrNotExist.
	if _, _, err := openReadOnlyDirFS(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("openReadOnlyDirFS(missing) err = %v, want fs.ErrNotExist", err)
	}

	// Existing regular file maps to fs.ErrInvalid (not raw ports.ErrInvalidArgument / ENOTDIR).
	if _, _, err := openReadOnlyDirFS(regFile); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("openReadOnlyDirFS(regFile) err = %v, want fs.ErrInvalid", err)
	}

	// Child path under a regular file normalizes to fs.ErrInvalid (POSIX ENOTDIR) or fs.ErrNotExist (Windows).
	if _, _, err := openReadOnlyDirFS(filepath.Join(regFile, "sub")); !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("openReadOnlyDirFS(regFile/sub) err = %v, want fs.ErrInvalid or fs.ErrNotExist", err)
	}
	if _, err := fs.Stat(rofs, "film.mkv/nested"); !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("fs.Stat(film.mkv/nested) err = %v, want fs.ErrInvalid or fs.ErrNotExist", err)
	}

	// Escaping symlink inside root normalizes to fs.ErrInvalid.
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(root, "escape")
		if err := os.Symlink(outside, linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := fs.Stat(rofs, "escape/secret.txt"); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("fs.Stat(escape/secret.txt) err = %v, want fs.ErrInvalid", err)
		}
	}
}

func TestOpenReadOnlyDirFS_FlavorValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Relative paths must fail closed with fs.ErrInvalid (never resolved against CWD).
	if _, _, err := openReadOnlyDirFS("./real"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("openReadOnlyDirFS(relative) err = %v, want fs.ErrInvalid", err)
	}

	if runtime.GOOS == "windows" {
		if _, _, err := openReadOnlyDirFS("/tmp/temp/aria2"); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("openReadOnlyDirFS(posix on windows) err = %v, want fs.ErrInvalid", err)
		}
		return
	}

	// Opposite-flavor Windows paths must fail closed on POSIX even if a matching relative path exists under CWD.
	cwdTmp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwdTmp, "C:", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwdTmp)
	for _, wrongFlavor := range []string{"C:/data", `C:\data`} {
		if _, _, err := openReadOnlyDirFS(wrongFlavor); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("openReadOnlyDirFS(%q) err = %v, want fs.ErrInvalid", wrongFlavor, err)
		}
	}

	// Legal POSIX directories with backslash and trailing space must open cleanly.
	root := t.TempDir()
	for _, specialDir := range []string{filepath.Join(root, `dir\bs`), filepath.Join(root, "dir_space ")} {
		if err := os.MkdirAll(specialDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rofs, closer, err := openReadOnlyDirFS(specialDir)
		if err != nil {
			t.Fatalf("openReadOnlyDirFS(%q): %v", specialDir, err)
		}
		_ = closer.Close()
		if _, ok := rofs.(fs.ReadLinkFS); !ok {
			t.Fatalf("openReadOnlyDirFS(%q) returned %T, want fs.ReadLinkFS", specialDir, rofs)
		}
	}
}

func TestOpenReadOnlyDirFS_SymlinkAndLoopNoFollow(t *testing.T) {
	defer goleak.VerifyNone(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture test requires POSIX")
	}

	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "film.mkv"), []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Symlinked root directory and symlink loop roots must fail closed with fs.ErrInvalid.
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
		if _, _, err := openReadOnlyDirFS(badRoot); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("openReadOnlyDirFS(%q) err = %v, want fs.ErrInvalid", badRoot, err)
		}
	}

	rofs, closer, err := openReadOnlyDirFS(root)
	if err != nil {
		t.Fatalf("openReadOnlyDirFS(root): %v", err)
	}
	defer func() { _ = closer.Close() }()

	if _, ok := rofs.(fs.ReadLinkFS); !ok {
		t.Fatalf("normalizedReadOnlyFS (%T) does not implement fs.ReadLinkFS", rofs)
	}
	for _, name := range []string{"intra_file_link", "intra_dir_link", "intra_loop"} {
		fi, lErr := fs.Lstat(rofs, name)
		if lErr != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("fs.Lstat(%q) = (%v, %v), want ModeSymlink", name, fi, lErr)
		}
	}
	if _, sErr := fs.Stat(rofs, "intra_loop"); !errors.Is(sErr, fs.ErrInvalid) {
		t.Fatalf("fs.Stat(intra_loop) err = %v, want fs.ErrInvalid", sErr)
	}
}

func TestRunProcessWithContext_OpenListBridgeGracefulCancel(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx, cancel := context.WithCancel(context.Background())

	var listHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/kakera/api/v1/tasks" {
			if listHits.Add(1) >= 2 {
				cancel()
			}
			_ = jsonv2.MarshalWrite(w, cli.TaskListDTO{})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		cancel()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	defer cancel()

	tempPrefix := filepath.Join(t.TempDir(), "temp")
	scanRoot := t.TempDir()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	if err := nursery.Go(func(context.Context) error {
		done <- runProcessWithContext(
			ctx,
			[]string{
				"openlist-bridge",
				"--api-url", srv.URL,
				"--temp-prefix", tempPrefix,
				"--scan-root", scanRoot,
				"--interval", "100ms",
			},
			strings.NewReader(""),
			&stdout,
			&stderr,
			staticEnv{},
			nil,
		)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	select {
	case code := <-done:
		if code != exitCodeOK {
			t.Fatalf("openlist-bridge daemon exit = %d, want %d (stderr=%q)", code, exitCodeOK, stderr.String())
		}
		if stderr.String() != "" {
			t.Fatalf("expected clean stderr on cancellation, got %q", stderr.String())
		}
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for openlist-bridge daemon to stop on ctx cancel")
	}
}
