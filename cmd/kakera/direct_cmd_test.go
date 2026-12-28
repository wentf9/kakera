package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

func makeDirectTestPayload(size int) ([]byte, string) {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte((i*31 + 17) & 0xff)
	}
	sum := sha256.Sum256(buf)
	return buf, hex.EncodeToString(sum[:])
}

func assertNoDirectTempDirsRemain(t *testing.T, tmpRoot string) {
	t.Helper()
	entries, err := os.ReadDir(tmpRoot)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", tmpRoot, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "kakera-direct-") {
			t.Fatalf("leaked ephemeral temp state dir %q in %q", entry.Name(), tmpRoot)
		}
	}
}

func TestDirectDownload_HTTPByteExactProgressAndCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	payload, wantSHA := makeDirectTestPayload(256 * 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "payload.bin", time.Unix(1_700_000_000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()

	outDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(
		context.Background(),
		[]string{"-d", outDir, "-o", "payload.bin", "-s", "4", srv.URL + "/payload.bin"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeOK {
		t.Fatalf("exit code = %d, want 0 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}

	gotBytes, err := os.ReadFile(filepath.Join(outDir, "payload.bin"))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	gotSum := sha256.Sum256(gotBytes)
	if gotSHA := hex.EncodeToString(gotSum[:]); gotSHA != wantSHA {
		t.Fatalf("sha256 mismatch: got %s, want %s (len %d vs %d)", gotSHA, wantSHA, len(gotBytes), len(payload))
	}

	if stderr.Len() == 0 {
		t.Fatal("expected live progress output on stderr, got empty stderr")
	}
	if strings.Contains(stderr.String(), "\r") || strings.Contains(stderr.String(), "\x1b[") {
		t.Fatalf("non-TTY stderr progress must not contain CR or ANSI escapes: %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Completed") || !strings.Contains(stdout.String(), "payload.bin") {
		t.Fatalf("unexpected stdout completion summary: %q", stdout.String())
	}

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}

func TestDirectDownload_JSONAndQuietModes(t *testing.T) {
	defer goleak.VerifyNone(t)

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	payload, wantSHA := makeDirectTestPayload(64 * 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "data.bin", time.Unix(1_700_000_000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()

	t.Run("json mode", func(t *testing.T) {
		outDir := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := runProcessWithContext(
			context.Background(),
			[]string{"get", "--json", "-d", outDir, "-o", "json.bin", srv.URL + "/data.bin"},
			strings.NewReader(""),
			&stdout,
			&stderr,
			staticEnv{},
			nil,
		)
		if code != exitCodeOK {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("--json mode must suppress stderr progress, got: %q", stderr.String())
		}

		var dto cli.TaskDTO
		if err := jsonv2.Unmarshal(stdout.Bytes(), &dto); err != nil {
			t.Fatalf("stdout is not valid JSON TaskDTO: %v\nraw:\n%s", err, stdout.String())
		}
		if dto.State != "completed" || dto.Progress.TotalLength != int64(len(payload)) || dto.Progress.CompletedLength != int64(len(payload)) {
			t.Fatalf("unexpected TaskDTO: %+v", dto)
		}
		if len(dto.Files) != 1 || filepath.Base(dto.Files[0].Path) != "json.bin" {
			t.Fatalf("unexpected TaskDTO files: %+v", dto.Files)
		}
		gotBytes, err := os.ReadFile(filepath.Join(outDir, "json.bin"))
		if err != nil {
			t.Fatalf("read json.bin: %v", err)
		}
		gotSum := sha256.Sum256(gotBytes)
		if hex.EncodeToString(gotSum[:]) != wantSHA {
			t.Fatal("json.bin sha256 mismatch")
		}
	})

	t.Run("quiet mode", func(t *testing.T) {
		outDir := t.TempDir()
		var stdout, stderr bytes.Buffer
		code := runProcessWithContext(
			context.Background(),
			[]string{"-q", "-d", outDir, "-o", "quiet.bin", srv.URL + "/data.bin"},
			strings.NewReader(""),
			&stdout,
			&stderr,
			staticEnv{},
			nil,
		)
		if code != exitCodeOK {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("--quiet mode must suppress stderr progress, got: %q", stderr.String())
		}
		if !strings.Contains(stdout.String(), "Completed") {
			t.Fatalf("quiet mode should still write completion summary to stdout, got %q", stdout.String())
		}
	})

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}

func TestDirectDownload_MirrorsHeaderAndChecksum(t *testing.T) {
	defer goleak.VerifyNone(t)

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	payload, wantSHA := makeDirectTestPayload(96 * 1024)
	var seenHeader atomic.Bool

	badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "mirror unavailable", http.StatusServiceUnavailable)
	}))
	defer badMirror.Close()

	goodMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Direct-Token") != "valid-header-value" {
			http.Error(w, "missing expected header", http.StatusForbidden)
			return
		}
		seenHeader.Store(true)
		http.ServeContent(w, r, "mirror.bin", time.Unix(1_700_000_000, 0), bytes.NewReader(payload))
	}))
	defer goodMirror.Close()

	outDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(
		context.Background(),
		[]string{
			"-d", outDir,
			"-o", "mirror.bin",
			"-H", "X-Direct-Token: valid-header-value",
			"--checksum", "sha-256=" + wantSHA,
			"--max-tries", "2",
			"--retry-wait", "0s",
			badMirror.URL + "/mirror.bin",
			goodMirror.URL + "/mirror.bin",
		},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeOK {
		t.Fatalf("exit code = %d, want 0 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	if !seenHeader.Load() {
		t.Fatal("expected custom -H header to reach good mirror")
	}
	gotBytes, err := os.ReadFile(filepath.Join(outDir, "mirror.bin"))
	if err != nil {
		t.Fatalf("read mirror.bin: %v", err)
	}
	gotSum := sha256.Sum256(gotBytes)
	if hex.EncodeToString(gotSum[:]) != wantSHA {
		t.Fatal("mirror.bin sha256 mismatch")
	}

	badOutDir := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	wrongSHA := strings.Repeat("0", 64)
	code = runProcessWithContext(
		context.Background(),
		[]string{
			"-q",
			"-d", badOutDir,
			"-o", "mismatch.bin",
			"-H", "X-Direct-Token: valid-header-value",
			"--checksum", "sha-256=" + wrongSHA,
			goodMirror.URL + "/mirror.bin",
		},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeError {
		t.Fatalf("mismatched checksum exit code = %d, want %d (stderr=%q)", code, exitCodeError, stderr.String())
	}
	if !strings.Contains(stderr.String(), "download failed") {
		t.Fatalf("expected failure message on stderr, got: %q", stderr.String())
	}

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}

func TestDirectDownload_HTTP404FatalErrorAndSecretRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	parsedURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	const (
		userSecret   = "DirectUserPassSecret404"
		querySecret  = "DirectQueryTokenSecret404"
		headerSecret = "DirectHeaderBearerSecret404"
	)
	parsedURL.User = url.UserPassword("alice", userSecret)
	parsedURL.Path = "/missing.bin"
	parsedURL.RawQuery = "token=" + querySecret

	outDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(
		context.Background(),
		[]string{
			"-d", outDir,
			"-H", "Authorization: Bearer " + headerSecret,
			"--max-tries", "1",
			parsedURL.String(),
		},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeError {
		t.Fatalf("404 exit code = %d, want %d (stdout=%q stderr=%q)", code, exitCodeError, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "download failed") {
		t.Fatalf("expected failure diagnostic on stderr, got: %q", stderr.String())
	}
	combined := stdout.String() + "\n" + stderr.String()
	for _, secret := range []string{userSecret, querySecret, headerSecret} {
		if strings.Contains(combined, secret) {
			t.Fatalf("output leaked secret %q:\n%s", secret, combined)
		}
	}

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}

func TestDirectDownload_ContextCancellationCleanTeardown(t *testing.T) {
	defer goleak.VerifyNone(t)

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	startedCh := make(chan struct{})
	var startedOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10485760")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial-prefix"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		startedOnce.Do(func() { close(startedCh) })
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	if err := nursery.Go(func(watchCtx context.Context) error {
		select {
		case <-startedCh:
			cancel()
		case <-watchCtx.Done():
		}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	outDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(
		ctx,
		[]string{"-d", outDir, "-o", "stalled.bin", "-s", "1", srv.URL + "/stalled.bin"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeSIGINT {
		t.Fatalf("canceled exit code = %d, want %d (stdout=%q stderr=%q)", code, exitCodeSIGINT, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "download interrupted") {
		t.Fatalf("expected interrupted notice on stderr, got: %q", stderr.String())
	}

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}

func TestDirectDownload_InvalidTorrentRejected(t *testing.T) {
	defer goleak.VerifyNone(t)

	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	dir := t.TempDir()
	badTorrent := filepath.Join(dir, "corrupt.torrent")
	if err := os.WriteFile(badTorrent, []byte("not-a-valid-bencode-torrent"), 0o600); err != nil {
		t.Fatalf("write corrupt.torrent: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(
		context.Background(),
		[]string{"-d", dir, badTorrent},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeError {
		t.Fatalf("corrupt torrent exit code = %d, want %d (stderr=%q)", code, exitCodeError, stderr.String())
	}
	if !strings.Contains(stderr.String(), "invalid torrent") {
		t.Fatalf("expected invalid torrent error, got: %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runProcessWithContext(
		context.Background(),
		[]string{"-d", dir, filepath.Join(dir, "missing.torrent")},
		strings.NewReader(""),
		&stdout,
		&stderr,
		staticEnv{},
		nil,
	)
	if code != exitCodeError {
		t.Fatalf("missing torrent exit code = %d, want %d", code, exitCodeError)
	}

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}

func TestDirectDownload_BTSeedingDefault(t *testing.T) {
	defer goleak.VerifyNone(t)

	defaultCmd, err := cli.ParseArgs([]string{"ubuntu.torrent"})
	if err != nil {
		t.Fatalf("ParseArgs: %v", err)
	}
	optsDefault := buildDirectTaskOptions(&defaultCmd.Download)
	if st, ok := optsDefault.SeedTime.Get(); !ok {
		t.Fatalf("default SeedTime = (%v, %v), want Some(0s)", st, ok)
	} else if dur, hasDur := st.Duration(); !hasDur || dur.Std() != 0 {
		t.Fatalf("default SeedTime duration = (%v, %v), want 0s", dur, hasDur)
	}
	if optsDefault.SeedRatio.IsSome() {
		t.Fatalf("default SeedRatio = %v, want None", optsDefault.SeedRatio)
	}

	seedTimeCmd, err := cli.ParseArgs([]string{"--seed-time", "5m", "ubuntu.torrent"})
	if err != nil {
		t.Fatalf("ParseArgs(--seed-time): %v", err)
	}
	optsTime := buildDirectTaskOptions(&seedTimeCmd.Download)
	if st, ok := optsTime.SeedTime.Get(); !ok {
		t.Fatalf("explicit SeedTime = (%v, %v), want Some(5m)", st, ok)
	} else if dur, hasDur := st.Duration(); !hasDur || dur.Std() != 5*time.Minute {
		t.Fatalf("explicit SeedTime duration = (%v, %v), want 5m", dur, hasDur)
	}
	if optsTime.SeedRatio.IsSome() {
		t.Fatalf("SeedRatio = %v, want None", optsTime.SeedRatio)
	}

	seedRatioCmd, err := cli.ParseArgs([]string{"--seed-ratio", "1.5", "ubuntu.torrent"})
	if err != nil {
		t.Fatalf("ParseArgs(--seed-ratio): %v", err)
	}
	optsRatio := buildDirectTaskOptions(&seedRatioCmd.Download)
	if r, ok := optsRatio.SeedRatio.Get(); !ok || r != 1.5 {
		t.Fatalf("explicit SeedRatio = (%v, %v), want Some(1.5)", r, ok)
	}
	if optsRatio.SeedTime.IsSome() {
		t.Fatalf("SeedTime must remain None when --seed-ratio is explicitly set, got %v", optsRatio.SeedTime)
	}
}

func TestDirectDownload_BTConfigIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()

	httpCmd, err := cli.ParseArgs([]string{"https://example.com/a.bin"})
	if err != nil {
		t.Fatalf("ParseArgs(http): %v", err)
	}
	httpCfg, err := bootstrapDirectConfig(sfs, staticEnv{}, &httpCmd.Download)
	if err != nil {
		t.Fatalf("bootstrapDirectConfig(http): %v", err)
	}
	if httpCfg.BT.Enabled {
		t.Fatal("non-BT direct download must disable cfg.BT.Enabled")
	}
	if httpCfg.Storage.Dir != defaultDirPath {
		t.Fatalf("default Storage.Dir = %q, want %q", httpCfg.Storage.Dir, defaultDirPath)
	}

	btCmd, err := cli.ParseArgs([]string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"})
	if err != nil {
		t.Fatalf("ParseArgs(magnet): %v", err)
	}
	btCfg, err := bootstrapDirectConfig(sfs, staticEnv{}, &btCmd.Download)
	if err != nil {
		t.Fatalf("bootstrapDirectConfig(magnet default): %v", err)
	}
	if !btCfg.BT.Enabled || btCfg.BT.ListenPort != 0 || btCfg.BT.AntiLeech.PersistBans {
		t.Fatalf("unexpected default BT config: enabled=%v port=%d persist=%v",
			btCfg.BT.Enabled, btCfg.BT.ListenPort, btCfg.BT.AntiLeech.PersistBans)
	}

	cfgDir := t.TempDir()
	yamlPath := filepath.Join(cfgDir, "direct.yaml")
	if err := os.WriteFile(yamlPath, []byte("bt:\n  enabled: false\n  listen_port: 51413\n"), 0o600); err != nil {
		t.Fatalf("write direct.yaml: %v", err)
	}
	btYAMLCmd, err := cli.ParseArgs([]string{"-c", yamlPath, "ubuntu.torrent"})
	if err != nil {
		t.Fatalf("ParseArgs(bt yaml): %v", err)
	}
	btYAMLCfg, err := bootstrapDirectConfig(sfs, staticEnv{}, &btYAMLCmd.Download)
	if err != nil {
		t.Fatalf("bootstrapDirectConfig(bt yaml): %v", err)
	}
	if !btYAMLCfg.BT.Enabled || btYAMLCfg.BT.ListenPort != 51413 {
		t.Fatalf("YAML BT config = (enabled=%v, port=%d), want (true, 51413)", btYAMLCfg.BT.Enabled, btYAMLCfg.BT.ListenPort)
	}

	envDir := t.TempDir()
	envCfg, err := bootstrapDirectConfig(sfs, staticEnv{"KAKERA_DIR": envDir}, &httpCmd.Download)
	if err != nil {
		t.Fatalf("bootstrapDirectConfig(KAKERA_DIR): %v", err)
	}
	if envCfg.Storage.Dir != envDir {
		t.Fatalf("Storage.Dir with KAKERA_DIR = %q, want %q", envCfg.Storage.Dir, envDir)
	}
}

func TestDirectDownload_BoundedScopedTorrentRead(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := osfs.NewScopedFS()
	dir := t.TempDir()

	validTorrent := "d4:infod6:lengthi4e4:name5:a.txt12:piece lengthi16384e6:pieces20:01234567890123456789ee"
	validPath := filepath.Join(dir, "valid.torrent")
	if err := os.WriteFile(validPath, []byte(validTorrent), 0o600); err != nil {
		t.Fatalf("write valid.torrent: %v", err)
	}
	blob, err := loadAndValidateDirectTorrent(sfs, validPath)
	if err != nil {
		t.Fatalf("loadAndValidateDirectTorrent(valid): %v", err)
	}
	if string(blob) != validTorrent {
		t.Fatalf("returned blob mismatch: len=%d", len(blob))
	}

	if _, err := readDirectFileBounded(sfs, validPath, 16); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("readDirectFileBounded(16) err = %v, want size-limit error", err)
	}

	t.Run("max_direct_torrent_bound_matches_parse_torrent_meta", func(t *testing.T) {
		overLimit := make([]byte, maxDirectTorrentFileBytes+1)
		if _, err := task.ParseTorrentMeta(overLimit); !errors.Is(err, task.ErrInvalidTorrent) {
			t.Fatalf("task.ParseTorrentMeta(maxDirectTorrentFileBytes+1) err = %v, want task.ErrInvalidTorrent", err)
		}
	})
}

func TestDirectDownload_TerminalStateFallbackPreservesCompletion(t *testing.T) {
	defer goleak.VerifyNone(t)

	added := &task.Task{
		ID:       task.TaskID(12345),
		Protocol: task.ProtocolHTTP,
		State:    task.StatePending,
		Name:     "fallback.bin",
		URIs:     []string{"https://example.com/fallback.bin"},
	}

	completedRes := directWatchResult{terminal: true, state: task.StateCompleted}
	fallbackDone := fallbackDirectTerminalTask(added, completedRes)
	if fallbackDone == nil || fallbackDone.State != task.StateCompleted || added.State != task.StatePending {
		t.Fatalf("fallbackDone = %+v (added.State=%v), want completed clone", fallbackDone, added.State)
	}

	var stdout, stderr bytes.Buffer
	code := renderDirectOutcome(
		context.Background(),
		nil,
		&cli.DirectFlags{JSON: true},
		completedRes,
		nil,
		fallbackDone,
		time.Second,
		nil,
		nil,
		&stdout,
		&stderr,
		termstyle.NewStyler(false),
	)
	if code != exitCodeOK {
		t.Fatalf("renderDirectOutcome(fallback completed) = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	var dto cli.TaskDTO
	if err := jsonv2.Unmarshal(stdout.Bytes(), &dto); err != nil || dto.State != "completed" {
		t.Fatalf("fallback completed JSON = (%+v, %v), stdout=%q", dto, err, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = renderDirectOutcome(
		context.Background(),
		nil,
		&cli.DirectFlags{},
		completedRes,
		nil,
		added,
		time.Second,
		nil,
		nil,
		&stdout,
		&stderr,
		termstyle.NewStyler(false),
	)
	if code != exitCodeOK || !strings.Contains(stdout.String(), "Completed") {
		t.Fatalf("renderDirectOutcome(non-terminal task + terminal watch) = %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	errRes := directWatchResult{terminal: true, state: task.StateError, errKind: task.ErrorRemoteFatal, errMsg: "HTTP 404"}
	fallbackErr := fallbackDirectTerminalTask(added, errRes)
	stdout.Reset()
	stderr.Reset()
	code = renderDirectOutcome(
		context.Background(),
		nil,
		&cli.DirectFlags{},
		errRes,
		nil,
		fallbackErr,
		time.Second,
		nil,
		nil,
		&stdout,
		&stderr,
		termstyle.NewStyler(false),
	)
	if code != exitCodeError || !strings.Contains(stderr.String(), "HTTP 404") || !strings.Contains(stderr.String(), "[remote_fatal]") {
		t.Fatalf("renderDirectOutcome(fallback error) = %d stderr=%q", code, stderr.String())
	}
}
