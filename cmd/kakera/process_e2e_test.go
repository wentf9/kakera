//go:build e2e

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
	"go.uber.org/goleak"
)

const (
	e2eKiB                     = 1 << 10
	e2eMiB                     = 1 << 20
	e2eBinEnvKey               = "E2E_TEST_KAKERA_BIN"
	e2eFallbackBinEnvKey       = "KAKERA_E2E_KAKERA_BIN"
	e2eMinThroughputMBpsEnvKey = "KAKERA_E2E_MIN_THROUGHPUT_MBPS"
	e2eTileSize                = 1 * e2eMiB
	e2eCJKFilename             = "测试文件.bin"
	e2eCJKDisposition          = `attachment; filename="fallback.bin"; filename*=UTF-8''%E6%B5%8B%E8%AF%95%E6%96%87%E4%BB%B6.bin`
)

func TestMain(m *testing.M) {
	prebuilt := strings.TrimSpace(os.Getenv(e2eBinEnvKey))
	if prebuilt == "" {
		prebuilt = strings.TrimSpace(os.Getenv(e2eFallbackBinEnvKey))
	}
	if prebuilt != "" {
		fi, err := os.Stat(prebuilt)
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e setup: stat prebuilt binary %q: %v\n", prebuilt, err)
			os.Exit(1)
		}
		if fi.IsDir() {
			fmt.Fprintf(os.Stderr, "e2e setup: prebuilt binary %q is a directory\n", prebuilt)
			os.Exit(1)
		}
		if err := os.Setenv(e2eBinEnvKey, prebuilt); err != nil {
			fmt.Fprintf(os.Stderr, "e2e setup: setenv: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("[e2e] using prebuilt static kakera binary: %.2f MiB (%d bytes) at %s\n",
			float64(fi.Size())/(1<<20), fi.Size(), prebuilt)
		os.Exit(m.Run())
	}

	tmpDir, err := os.MkdirTemp("", "kakera-e2e-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e setup: mkdtemp: %v\n", err)
		os.Exit(1)
	}
	binName := "kakera"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(tmpDir, binName)

	buildCmd := exec.Command(
		"go", "build",
		"-trimpath",
		"-ldflags", "-s -w -X main.buildVersion=e2e-test -X main.buildCommit=e2e -X main.buildTime=2026-12-13",
		"-o", binPath,
		".",
	)
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, buildErr := buildCmd.CombinedOutput(); buildErr != nil {
		_ = os.RemoveAll(tmpDir)
		fmt.Fprintf(os.Stderr, "e2e setup: go build failed: %v\n%s\n", buildErr, string(out))
		os.Exit(1)
	}
	if fi, statErr := os.Stat(binPath); statErr == nil {
		fmt.Printf("[e2e] compiled static kakera binary: %.2f MiB (%d bytes) at %s\n",
			float64(fi.Size())/(1<<20), fi.Size(), binPath)
	}

	if err := os.Setenv(e2eBinEnvKey, binPath); err != nil {
		_ = os.RemoveAll(tmpDir)
		fmt.Fprintf(os.Stderr, "e2e setup: setenv: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.Unsetenv(e2eBinEnvKey)
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

func e2eBinaryPath(t *testing.T) (string, int64) {
	t.Helper()
	binPath := os.Getenv(e2eBinEnvKey)
	if binPath == "" {
		t.Fatalf("%s not populated by TestMain", e2eBinEnvKey)
	}
	fi, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat compiled kakera binary %s: %v", binPath, err)
	}
	return binPath, fi.Size()
}

type e2eFileSpec struct {
	size        int64
	etag        string
	disposition string
	tile        []byte
	throttleBps *atomic.Int64
}

func newE2EFileSpec(seed uint64, size int64, etag, disposition string) e2eFileSpec {
	return e2eFileSpec{
		size:        size,
		etag:        etag,
		disposition: disposition,
		tile:        makeDeterministicTile(seed, e2eTileSize),
		throttleBps: new(atomic.Int64),
	}
}

func (f e2eFileSpec) sha256Hex() string {
	h := sha256.New()
	rem := f.size
	for rem > 0 {
		chunk := min(rem, int64(len(f.tile)))
		_, _ = h.Write(f.tile[:chunk])
		rem -= chunk
	}
	return hex.EncodeToString(h.Sum(nil))
}

func makeDeterministicTile(seed uint64, size int) []byte {
	buf := make([]byte, size)
	x := seed ^ 0x9e3779b97f4a7c15
	for i := 0; i+8 <= len(buf); i += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		binary.LittleEndian.PutUint64(buf[i:], x)
	}
	return buf
}

func startE2EHTTPServer(t *testing.T, routes map[string]e2eFileSpec) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spec, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveE2EFile(w, r, spec)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serveE2EFile(w http.ResponseWriter, r *http.Request, spec e2eFileSpec) {
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", spec.etag)
	w.Header().Set("Last-Modified", "Wed, 21 Oct 2025 07:28:00 GMT")
	w.Header().Set("Content-Type", "application/octet-stream")
	if spec.disposition != "" {
		w.Header().Set("Content-Disposition", spec.disposition)
	}

	start, end, status := resolveE2ERange(r, spec)
	if status == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", spec.size))
		w.WriteHeader(status)
		return
	}

	length := end - start + 1
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, spec.size))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	streamE2ETileRange(r.Context(), w, spec, start, end+1)
}

func resolveE2ERange(r *http.Request, spec e2eFileSpec) (start, end int64, status int) {
	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	if rangeHdr == "" {
		return 0, spec.size - 1, http.StatusOK
	}
	if ifRange := strings.TrimSpace(r.Header.Get("If-Range")); ifRange != "" && ifRange != spec.etag {
		return 0, spec.size - 1, http.StatusOK
	}
	rest, ok := strings.CutPrefix(rangeHdr, "bytes=")
	if !ok {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	startStr, endStr, ok := strings.Cut(rest, "-")
	if !ok || startStr == "" {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	s, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || s < 0 || s >= spec.size {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	e := spec.size - 1
	if trimmedEnd := strings.TrimSpace(endStr); trimmedEnd != "" {
		parsedEnd, endErr := strconv.ParseInt(trimmedEnd, 10, 64)
		if endErr != nil || parsedEnd < s {
			return 0, 0, http.StatusRequestedRangeNotSatisfiable
		}
		e = min(parsedEnd, spec.size-1)
	}
	return s, e, http.StatusPartialContent
}

func streamE2ETileRange(ctx context.Context, w http.ResponseWriter, spec e2eFileSpec, start, endExcl int64) {
	tileLen := int64(len(spec.tile))
	pos := start
	for pos < endExcl {
		if ctx.Err() != nil {
			return
		}
		tileOff := pos % tileLen
		chunkLen := min(endExcl-pos, tileLen-tileOff)
		bps := spec.throttleBps.Load()
		if bps > 0 {
			const pacedChunk int64 = 32 * e2eKiB
			chunkLen = min(chunkLen, pacedChunk)
		}
		n, err := w.Write(spec.tile[tileOff : tileOff+chunkLen])
		if err != nil || n == 0 {
			return
		}
		pos += int64(n)
		if bps > 0 {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			delay := time.Duration(int64(n)*int64(time.Second)/bps) + time.Millisecond
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}
}

type e2eDaemon struct {
	cmd       *exec.Cmd
	addr      string
	nursery   *conc.Nursery
	waitCh    chan error
	stderrMu  sync.Mutex
	stderrBuf bytes.Buffer
	cleaned   atomic.Bool
}

func startE2EDaemon(t *testing.T, dlDir, stateDir, serverSecret string, extraArgs ...string) *e2eDaemon {
	t.Helper()
	return startE2EDaemonWithEnv(t, dlDir, stateDir, serverSecret, nil, extraArgs...)
}

func startE2EDaemonWithEnv(t *testing.T, dlDir, stateDir, serverSecret string, extraEnv []string, extraArgs ...string) *e2eDaemon {
	t.Helper()
	binPath, _ := e2eBinaryPath(t)
	args := []string{
		"serve",
		"--dir", dlDir,
		"--state-dir", stateDir,
		"--listen-addr", "127.0.0.1",
		"--listen-port", "0",
		"--log-format", "json",
	}
	if serverSecret != "" {
		args = append(args, "--secret", serverSecret)
	}
	args = append(args, extraArgs...)

	cmd := exec.Command(binPath, args...)
	cmd.Env = buildCLI23E2EEnv(false, extraEnv...)
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		t.Fatalf("start kakera binary: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("NewNursery: %v", err)
	}

	d := &e2eDaemon{
		cmd:     cmd,
		nursery: nursery,
		waitCh:  make(chan error, 1),
	}
	readyCh := make(chan string, 1)

	if err := nursery.Go(func(context.Context) error {
		d.scanStderr(stderrPipe, readyCh)
		return nil
	}); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = nursery.Close()
		t.Fatalf("launch stderr reader: %v", err)
	}
	if err := nursery.Go(func(context.Context) error {
		d.waitCh <- cmd.Wait()
		return nil
	}); err != nil {
		_ = cmd.Process.Kill()
		_ = nursery.Close()
		t.Fatalf("launch process waiter: %v", err)
	}

	select {
	case addr := <-readyCh:
		d.addr = addr
	case waitErr := <-d.waitCh:
		_ = nursery.Close()
		t.Fatalf("kakera exited before listening (err=%v)\nstderr:\n%s", waitErr, d.Stderr())
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-d.waitCh
		_ = nursery.Close()
		t.Fatalf("timed out waiting for kakera listening log\nstderr:\n%s", d.Stderr())
	}

	waitHealthzOK(t, d.addr)
	t.Cleanup(d.Cleanup)
	return d
}

func (d *e2eDaemon) scanStderr(r io.Reader, readyCh chan<- string) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	sentReady := false
	for scanner.Scan() {
		line := scanner.Text()
		d.stderrMu.Lock()
		d.stderrBuf.WriteString(line)
		d.stderrBuf.WriteByte('\n')
		d.stderrMu.Unlock()

		if sentReady {
			continue
		}
		var rec struct {
			Msg  string `json:"msg"`
			Addr string `json:"addr"`
		}
		if err := jsonv2.Unmarshal([]byte(line), &rec); err == nil && rec.Msg == "kakera listening" && rec.Addr != "" {
			sentReady = true
			readyCh <- rec.Addr
		}
	}
}

func (d *e2eDaemon) Stderr() string {
	d.stderrMu.Lock()
	defer d.stderrMu.Unlock()
	return d.stderrBuf.String()
}

func (d *e2eDaemon) PID() int {
	return d.cmd.Process.Pid
}

func (d *e2eDaemon) StopGracefully(t *testing.T, timeout time.Duration) {
	t.Helper()
	if d.cleaned.Swap(true) {
		return
	}
	if err := sendGracefulStop(d.cmd.Process); err != nil {
		t.Fatalf("send graceful stop signal: %v", err)
	}
	select {
	case err := <-d.waitCh:
		_ = d.nursery.Close()
		if err != nil {
			t.Fatalf("kakera graceful shutdown exited non-zero: %v\nstderr:\n%s", err, d.Stderr())
		}
	case <-time.After(timeout):
		_ = d.cmd.Process.Kill()
		<-d.waitCh
		_ = d.nursery.Close()
		t.Fatalf("kakera did not shut down within %v\nstderr:\n%s", timeout, d.Stderr())
	}
}

func (d *e2eDaemon) KillBrutally(t *testing.T) {
	t.Helper()
	if d.cleaned.Swap(true) {
		return
	}
	if err := d.cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL kakera process: %v", err)
	}
	<-d.waitCh
	_ = d.nursery.Close()
}

func (d *e2eDaemon) Cleanup() {
	if d.cleaned.Swap(true) {
		return
	}
	_ = d.cmd.Process.Kill()
	select {
	case <-d.waitCh:
	case <-time.After(5 * time.Second):
	}
	_ = d.nursery.Close()
}

func waitHealthzOK(t *testing.T, addr string) {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("/healthz on %s did not return 200 OK", addr)
}

type e2eRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type e2eRPCEnvelope struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  jsontext.Value `json:"result"`
	Error   *e2eRPCError   `json:"error"`
}

func postE2ERPCStatus(t *testing.T, client *http.Client, addr string, reqBody map[string]any, wantStatus int) e2eRPCEnvelope {
	t.Helper()
	payload, err := jsonv2.Marshal(reqBody)
	if err != nil {
		t.Fatalf("marshal rpc request: %v", err)
	}
	resp, err := client.Post("http://"+addr+"/compat/aria2/jsonrpc", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /compat/aria2/jsonrpc: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /compat/aria2/jsonrpc response: %v", err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("POST /compat/aria2/jsonrpc status = %d, want %d, body=%s", resp.StatusCode, wantStatus, string(raw))
	}
	var env e2eRPCEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal rpc envelope: %v (raw=%s)", err, string(raw))
	}
	return env
}

func postE2ERPC(t *testing.T, client *http.Client, addr string, reqBody map[string]any) e2eRPCEnvelope {
	t.Helper()
	return postE2ERPCStatus(t, client, addr, reqBody, http.StatusOK)
}

func mustCallE2ERPC[T any](t *testing.T, client *http.Client, addr, method string, params []any) T {
	t.Helper()
	env := postE2ERPC(t, client, addr, map[string]any{
		"jsonrpc": "2.0",
		"id":      "e2e",
		"method":  method,
		"params":  params,
	})
	if env.Error != nil {
		t.Fatalf("%s returned RPC error: %+v", method, env.Error)
	}
	var out T
	if err := jsonv2.Unmarshal(env.Result, &out); err != nil {
		t.Fatalf("%s unmarshal result %s: %v", method, string(env.Result), err)
	}
	return out
}

func sha256FileHex(t *testing.T, path string) (string, int64) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		t.Fatalf("hash %s: %v", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n
}

func TestE2E_FullDownloadAndAuthHTTPAndWS(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const payloadSize int64 = 16 * e2eMiB
	fileSpec := newE2EFileSpec(101, payloadSize, `"e2e-cjk-v1"`, e2eCJKDisposition)
	wantHash := fileSpec.sha256Hex()
	httpSrv := startE2EHTTPServer(t, map[string]e2eFileSpec{"/download": fileSpec})

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	const (
		serverSecret = "e2e-server-secret-alpha-99"
		aria2Secret  = "e2e-aria2-secret-alpha-99"
	)
	daemon := startE2EDaemonWithEnv(t, dlDir, stateDir, serverSecret, []string{
		config.EnvCompatAria2Enabled + "=true",
		config.EnvCompatAria2Secret + "=" + aria2Secret,
	})

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	unauthEnv := postE2ERPCStatus(t, client, daemon.addr, map[string]any{
		"jsonrpc": "2.0",
		"id":      "unauth",
		"method":  "aria2.getVersion",
		"params":  []any{},
	}, http.StatusBadRequest)
	if unauthEnv.Error == nil || unauthEnv.Error.Code != 1 || unauthEnv.Error.Message != "Unauthorized" {
		t.Fatalf("unauthorized call = %+v, want {code:1, message:Unauthorized}", unauthEnv.Error)
	}

	wrongSecEnv := postE2ERPCStatus(t, client, daemon.addr, map[string]any{
		"jsonrpc": "2.0",
		"id":      "wrong-sec",
		"method":  "aria2.getVersion",
		"params":  []any{"token:" + serverSecret},
	}, http.StatusBadRequest)
	if wrongSecEnv.Error == nil || wrongSecEnv.Error.Code != 1 || wrongSecEnv.Error.Message != "Unauthorized" {
		t.Fatalf("aria2 must reject server.secret (no fallback) = %+v", wrongSecEnv.Error)
	}

	ver := mustCallE2ERPC[struct {
		Version         string   `json:"version"`
		EnabledFeatures []string `json:"enabledFeatures"`
	}](t, client, daemon.addr, "aria2.getVersion", []any{"token:" + aria2Secret})
	if !strings.Contains(ver.Version, "e2e-test") {
		t.Fatalf("getVersion.version = %q, want substring e2e-test", ver.Version)
	}

	downloadURL := httpSrv.URL + "/download"
	taskID := mustCallE2ERPC[string](t, client, daemon.addr, "aria2.addUri", []any{
		"token:" + aria2Secret,
		[]string{downloadURL},
		map[string]any{
			"split":                     "16",
			"max-connection-per-server": "16",
			"min-split-size":            "1M",
			"checksum":                  "sha-256=" + wantHash,
		},
	})
	if len(taskID) != 16 {
		t.Fatalf("returned task ID %q must be 16 lowercase hex chars", taskID)
	}

	ws := dialTestWS(t, daemon.addr, "/compat/aria2/jsonrpc")
	status := waitCompleteViaWSMulticall(t, ws, aria2Secret, taskID, downloadURL, payloadSize)
	_ = ws.Close()
	verifyCompletedStatusFields(t, status, taskID, payloadSize)

	finalPath := filepath.Join(dlDir, e2eCJKFilename)
	gotHash, gotLen := sha256FileHex(t, finalPath)
	if gotLen != payloadSize || gotHash != wantHash {
		t.Fatalf("downloaded file mismatch: len=%d (want %d), sha256=%s (want %s)", gotLen, payloadSize, gotHash, wantHash)
	}
	if _, err := os.Stat(finalPath + ".part"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".part file still exists after completion: err=%v", err)
	}

	daemon.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "daemon stderr", daemon.Stderr(), serverSecret, aria2Secret)
}

func waitCompleteViaWSMulticall(
	t *testing.T,
	ws *testWSConn,
	secretToken, taskID, wantURL string,
	wantSize int64,
) map[string]any {
	t.Helper()
	mcReq, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "ws-mc",
		"method":  "system.multicall",
		"params": []any{
			[]any{
				map[string]any{"methodName": "aria2.tellStatus", "params": []any{"token:" + secretToken, taskID}},
				map[string]any{"methodName": "aria2.getFiles", "params": []any{"token:" + secretToken, taskID}},
				map[string]any{"methodName": "aria2.getUris", "params": []any{"token:" + secretToken, taskID}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal ws multicall: %v", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if err := ws.SendText(mcReq); err != nil {
			t.Fatalf("ws SendText: %v", err)
		}
		rawResp := readWSResponseForID(t, ws, "ws-mc", 10*time.Second)
		status, files, uris := decodeWSMulticallTuple(t, rawResp)
		st, _ := status["status"].(string)
		if st == "error" {
			t.Fatalf("download failed: %+v", status)
		}
		if st == "complete" {
			if len(files) != 1 || !strings.HasSuffix(files[0].Path, e2eCJKFilename) {
				t.Fatalf("getFiles = %+v, want path ending with %q", files, e2eCJKFilename)
			}
			if files[0].Length != strconv.FormatInt(wantSize, 10) {
				t.Fatalf("getFiles[0].length = %q, want %d", files[0].Length, wantSize)
			}
			if len(uris) != 1 || uris[0].URI != wantURL {
				t.Fatalf("getUris = %+v, want %q", uris, wantURL)
			}
			return status
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s to complete via WebSocket", taskID)
	return nil
}

type e2eFileDTO struct {
	Index           string `json:"index"`
	Path            string `json:"path"`
	Length          string `json:"length"`
	CompletedLength string `json:"completedLength"`
}

type e2eURIDTO struct {
	URI    string `json:"uri"`
	Status string `json:"status"`
}

func readWSResponseForID(t *testing.T, ws *testWSConn, wantID string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		raw, err := ws.ReadText(rem)
		if err != nil {
			t.Fatalf("ws ReadText: %v", err)
		}
		var probe struct {
			ID     jsontext.Value `json:"id"`
			Method string         `json:"method"`
		}
		if err := jsonv2.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("unmarshal ws frame: %v (raw=%s)", err, string(raw))
		}
		if len(probe.ID) == 0 && probe.Method != "" {
			continue
		}
		var gotID string
		if err := jsonv2.Unmarshal(probe.ID, &gotID); err == nil && gotID == wantID {
			return raw
		}
	}
	t.Fatalf("timed out waiting for WebSocket RPC response id=%q", wantID)
	return nil
}

func decodeWSMulticallTuple(t *testing.T, raw []byte) (map[string]any, []e2eFileDTO, []e2eURIDTO) {
	t.Helper()
	var env e2eRPCEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal ws multicall envelope: %v (raw=%s)", err, string(raw))
	}
	if env.Error != nil {
		t.Fatalf("ws multicall error: %+v", env.Error)
	}
	var outer [][]jsontext.Value
	if err := jsonv2.Unmarshal(env.Result, &outer); err != nil || len(outer) != 3 {
		t.Fatalf("unmarshal ws multicall result %s: err=%v len=%d", string(env.Result), err, len(outer))
	}
	var status map[string]any
	if err := jsonv2.Unmarshal(outer[0][0], &status); err != nil {
		t.Fatalf("unmarshal tellStatus: %v", err)
	}
	var files []e2eFileDTO
	if err := jsonv2.Unmarshal(outer[1][0], &files); err != nil {
		t.Fatalf("unmarshal getFiles: %v", err)
	}
	var uris []e2eURIDTO
	if err := jsonv2.Unmarshal(outer[2][0], &uris); err != nil {
		t.Fatalf("unmarshal getUris: %v", err)
	}
	return status, files, uris
}

func verifyCompletedStatusFields(t *testing.T, status map[string]any, taskID string, wantSize int64) {
	t.Helper()
	wantSizeStr := strconv.FormatInt(wantSize, 10)
	if status["gid"] != taskID || status["totalLength"] != wantSizeStr || status["completedLength"] != wantSizeStr {
		t.Fatalf("unexpected completed status fields: %+v", status)
	}
	for _, numKey := range []string{"totalLength", "completedLength", "downloadSpeed", "uploadSpeed", "connections", "pieceLength", "numPieces"} {
		if _, ok := status[numKey].(string); !ok {
			t.Errorf("tellStatus[%q] = %T (%v), want stringified decimal", numKey, status[numKey], status[numKey])
		}
	}
	bf, _ := status["bitfield"].(string)
	if bf == "" || strings.Trim(bf, "f") != "" {
		t.Fatalf("completed bitfield = %q, want non-empty all-'f' hex", bf)
	}
}

func TestE2E_SIGTERMGracefulShutdownAndRestart(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const payloadSize int64 = 4 * e2eMiB
	fileSpec := newE2EFileSpec(202, payloadSize, `"e2e-sigterm-v1"`, "")
	wantHash := fileSpec.sha256Hex()
	httpSrv := startE2EHTTPServer(t, map[string]e2eFileSpec{"/archive.bin": fileSpec})

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	d1 := startE2EDaemon(t, dlDir, stateDir, "")
	added := mustAddE2EV1Task(t, client, d1.addr, "", map[string]any{
		"uris": []string{httpSrv.URL + "/archive.bin"},
		"options": map[string]any{
			"out":   "archive.bin",
			"split": 4,
		},
	})
	waitE2EV1TaskState(t, client, d1.addr, "", added.ID, "completed", 20*time.Second)

	gotHash, gotLen := sha256FileHex(t, filepath.Join(dlDir, "archive.bin"))
	if gotLen != payloadSize || gotHash != wantHash {
		t.Fatalf("archive.bin mismatch: len=%d hash=%s", gotLen, gotHash)
	}
	d1.StopGracefully(t, 10*time.Second)

	d2 := startE2EDaemon(t, dlDir, stateDir, "")
	st, body := doV1HTTP(t, client, http.MethodGet, "http://"+d2.addr+"/api/v1/tasks?state=completed", "", "")
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks?state=completed = %d %s, want 200", st, body)
	}
	var listResp api.TaskListResponse
	if err := jsonv2.Unmarshal([]byte(body), &listResp); err != nil {
		t.Fatalf("unmarshal task list: %v (%s)", err, body)
	}
	if len(listResp.Items) != 1 {
		t.Fatalf("completed tasks len = %d, want 1 (%+v)", len(listResp.Items), listResp.Items)
	}
	if listResp.Items[0].ID != added.ID || listResp.Items[0].State != "completed" || listResp.Items[0].ErrorKind != "" {
		t.Fatalf("restarted completed task = %+v, want id=%s completed error_kind=\"\"", listResp.Items[0], added.ID)
	}
	d2.StopGracefully(t, 10*time.Second)
}

func TestE2E_SIGKILLCrashRecoveryZeroCorruption(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const payloadSize int64 = 24 * e2eMiB
	fileSpec := newE2EFileSpec(303, payloadSize, `"e2e-crash-v1"`, "")
	fileSpec.throttleBps.Store(512 << 10)
	wantHash := fileSpec.sha256Hex()
	httpSrv := startE2EHTTPServer(t, map[string]e2eFileSpec{"/crash.bin": fileSpec})

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	d1 := startE2EDaemon(t, dlDir, stateDir, "")
	added := mustAddE2EV1Task(t, client, d1.addr, "", map[string]any{
		"uris": []string{httpSrv.URL + "/crash.bin"},
		"options": map[string]any{
			"out":                       "crash-recovery.bin",
			"split":                     8,
			"max_connection_per_server": 8,
			"min_split_size":            "2M",
			"checksum":                  "sha-256=" + wantHash,
		},
	})

	partPath := filepath.Join(dlDir, "crash-recovery.bin.part")
	finalPath := filepath.Join(dlDir, "crash-recovery.bin")
	waitDurableMidDownload(t, client, d1.addr, added.ID, partPath, payloadSize)

	d1.KillBrutally(t)

	if _, err := os.Stat(partPath); err != nil {
		t.Fatalf("expected .part file on disk after SIGKILL: %v", err)
	}
	if _, err := os.Stat(finalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("final file must not exist before recovery completes: err=%v", err)
	}

	fileSpec.throttleBps.Store(0)
	d2 := startE2EDaemon(t, dlDir, stateDir, "")

	recovered := waitE2EV1TaskState(t, client, d2.addr, "", added.ID, "completed", 30*time.Second)
	if recovered.State != "completed" {
		t.Fatalf("recovered task = %+v, want completed", recovered)
	}

	gotHash, gotLen := sha256FileHex(t, finalPath)
	if gotLen != payloadSize || gotHash != wantHash {
		t.Fatalf("post-SIGKILL recovered file corrupted: len=%d (want %d), sha256=%s (want %s)", gotLen, payloadSize, gotHash, wantHash)
	}
	if _, err := os.Stat(partPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".part file not cleaned up after crash recovery: err=%v", err)
	}
	d2.StopGracefully(t, 10*time.Second)
}

func waitDurableMidDownload(t *testing.T, client *http.Client, addr, taskID, partPath string, totalSize int64) {
	t.Helper()
	var firstProgressAt time.Time
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		st, body := doV1HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v1/tasks/"+taskID, "", "")
		if st != http.StatusOK {
			t.Fatalf("GET /api/v1/tasks/%s = %d %s", taskID, st, body)
		}
		var dto api.TaskDTO
		if err := jsonv2.Unmarshal([]byte(body), &dto); err != nil {
			t.Fatalf("unmarshal task %s: %v (%s)", taskID, err, body)
		}
		if dto.State == "completed" || dto.State == "error" {
			t.Fatalf("task reached terminal state %q before mid-download SIGKILL could fire: %+v", dto.State, dto)
		}
		completed := dto.Progress.CompletedLength
		_, partErr := os.Stat(partPath)
		if completed >= 1<<20 && partErr == nil {
			if firstProgressAt.IsZero() {
				firstProgressAt = time.Now()
			}
			if time.Since(firstProgressAt) >= 1300*time.Millisecond && completed < (totalSize*85)/100 {
				t.Logf("triggering SIGKILL mid-download at %d / %d bytes (%.1f%%)", completed, totalSize, float64(completed)*100/float64(totalSize))
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for durable mid-download checkpoint for task %s", taskID)
}

func parseNFRMinThroughputMBps(raw string, defaultMin float64) (float64, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultMin, false, nil
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, false, fmt.Errorf("invalid %s=%q: want positive finite number", e2eMinThroughputMBpsEnvKey, trimmed)
	}
	return v, true, nil
}

func TestE2E_ParseNFRMinThroughputMBps(t *testing.T) {
	if got, overridden, err := parseNFRMinThroughputMBps("", 300.0); err != nil || overridden || got != 300.0 {
		t.Fatalf("empty env = (%.1f, %v, %v), want (300.0, false, nil)", got, overridden, err)
	}
	if got, overridden, err := parseNFRMinThroughputMBps(" 100 ", 300.0); err != nil || !overridden || got != 100.0 {
		t.Fatalf("valid override = (%.1f, %v, %v), want (100.0, true, nil)", got, overridden, err)
	}
	for _, bad := range []string{"0", "-1", "NaN", "+Inf", "abc"} {
		if _, _, err := parseNFRMinThroughputMBps(bad, 300.0); err == nil {
			t.Errorf("parseNFRMinThroughputMBps(%q) = nil error, want failure", bad)
		}
	}
}

func TestE2E_ProcessNFRThroughputAndMemory(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		payloadSize              int64   = 512 * e2eMiB
		maxBinarySizeMiB         float64 = 40.0
		maxIdleRSSMiB            float64 = 40.0
		maxPeakRSSMiB            float64 = 150.0
		defaultMinThroughputMBps float64 = 300.0
	)
	minThroughputMBps, overridden, err := parseNFRMinThroughputMBps(os.Getenv(e2eMinThroughputMBpsEnvKey), defaultMinThroughputMBps)
	if err != nil {
		t.Fatal(err)
	}
	if overridden {
		t.Logf("NFR throughput floor overridden via %s=%.1f MB/s (default %.1f MB/s)", e2eMinThroughputMBpsEnvKey, minThroughputMBps, defaultMinThroughputMBps)
	}

	_, binSize := e2eBinaryPath(t)
	binSizeMiB := float64(binSize) / (1 << 20)
	if binSizeMiB > maxBinarySizeMiB {
		t.Errorf("binary size = %.2f MiB, want <= %.0f MiB", binSizeMiB, maxBinarySizeMiB)
	}

	fileSpec := newE2EFileSpec(404, payloadSize, `"e2e-nfr-512m-v1"`, "")
	httpSrv := startE2EHTTPServer(t, map[string]e2eFileSpec{"/nfr-512m.bin": fileSpec})

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	daemon := startE2EDaemon(t, dlDir, stateDir, "")

	time.Sleep(200 * time.Millisecond)
	idleRSSBytes, rssSupported, err := readProcessRSSBytes(daemon.PID())
	if err != nil {
		t.Fatalf("read idle RSS: %v", err)
	}
	idleRSSMiB := float64(idleRSSBytes) / (1 << 20)
	if rssSupported && idleRSSMiB >= maxIdleRSSMiB {
		t.Errorf("idle RSS = %.2f MiB, want < %.0f MiB", idleRSSMiB, maxIdleRSSMiB)
	}

	elapsed, peakRSSBytes := runNFRDownloadWithRSSSampling(
		t,
		daemon,
		httpSrv.URL+"/nfr-512m.bin",
		idleRSSBytes,
		rssSupported,
	)

	fi, err := os.Stat(filepath.Join(dlDir, "nfr-512m.bin"))
	if err != nil || fi.Size() != payloadSize {
		t.Fatalf("final NFR file stat = (%v, %v), want size %d", fi, err, payloadSize)
	}

	peakRSSMiB := float64(peakRSSBytes) / (1 << 20)
	throughputMBps := (float64(payloadSize) / (1 << 20)) / elapsed.Seconds()

	t.Logf(
		"NFR SUMMARY: binary=%.2f MiB (<=%.0f), idle_rss=%.2f MiB (<%.0f), peak_rss_64conn=%.2f MiB (<%.0f), throughput_64conn=%.1f MB/s (>%.0f), elapsed=%v",
		binSizeMiB, maxBinarySizeMiB, idleRSSMiB, maxIdleRSSMiB, peakRSSMiB, maxPeakRSSMiB, throughputMBps, minThroughputMBps, elapsed.Round(time.Millisecond),
	)

	if rssSupported && peakRSSMiB >= maxPeakRSSMiB {
		t.Errorf("64-conn peak RSS = %.2f MiB, want < %.0f MiB", peakRSSMiB, maxPeakRSSMiB)
	}
	if throughputMBps <= minThroughputMBps {
		t.Errorf("64-conn throughput = %.1f MB/s, want > %.0f MB/s", throughputMBps, minThroughputMBps)
	}

	daemon.StopGracefully(t, 10*time.Second)
}

func runNFRDownloadWithRSSSampling(
	t *testing.T,
	daemon *e2eDaemon,
	downloadURL string,
	initialRSS int64,
	rssSupported bool,
) (elapsed time.Duration, peakRSS int64) {
	t.Helper()
	var peakRSSBytes atomic.Int64
	peakRSSBytes.Store(initialRSS)

	sampleCtx, stopSampler := context.WithCancel(context.Background())
	defer stopSampler()

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	runErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if rssSupported {
			if gErr := n.Go(func(context.Context) error {
				sampleProcessRSSLoop(sampleCtx, daemon.PID(), &peakRSSBytes)
				return nil
			}); gErr != nil {
				return gErr
			}
		}
		return n.Go(func(context.Context) error {
			defer stopSampler()
			start := time.Now()
			added := mustAddE2EV1Task(t, client, daemon.addr, "", map[string]any{
				"uris": []string{downloadURL},
				"options": map[string]any{
					"out":                       "nfr-512m.bin",
					"split":                     64,
					"max_connection_per_server": 64,
					"min_split_size":            "2M",
				},
			})
			dto := waitE2EV1TaskState(t, client, daemon.addr, "", added.ID, "completed", 60*time.Second)
			elapsed = time.Since(start)
			if dto.State != "completed" {
				t.Errorf("64-conn NFR download failed: %+v", dto)
			}
			return nil
		})
	})
	if runErr != nil {
		t.Fatalf("NFR run failed: %v", runErr)
	}
	return elapsed, peakRSSBytes.Load()
}

func sampleProcessRSSLoop(ctx context.Context, pid int, peak *atomic.Int64) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if rss, ok, err := readProcessRSSBytes(pid); err == nil && ok {
				updateAtomicMax(peak, rss)
			}
		}
	}
}

func mustAddE2EV1Task(t *testing.T, client *http.Client, addr, token string, req map[string]any) api.TaskDTO {
	t.Helper()
	payload, err := jsonv2.Marshal(req)
	if err != nil {
		t.Fatalf("marshal add task request: %v", err)
	}
	st, body := doV1HTTP(t, client, http.MethodPost, "http://"+addr+"/api/v1/tasks", token, string(payload))
	if st != http.StatusCreated {
		t.Fatalf("POST /api/v1/tasks = %d %s, want 201", st, body)
	}
	var dto api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(body), &dto); err != nil || len(dto.ID) != 16 {
		t.Fatalf("unmarshal created task: err=%v dto=%+v body=%s", err, dto, body)
	}
	return dto
}

func waitE2EV1TaskState(
	t *testing.T,
	client *http.Client,
	addr, token, taskID, wantState string,
	timeout time.Duration,
) api.TaskDTO {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, body := doV1HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v1/tasks/"+taskID, token, "")
		if st != http.StatusOK {
			t.Fatalf("GET /api/v1/tasks/%s = %d %s", taskID, st, body)
		}
		var dto api.TaskDTO
		if err := jsonv2.Unmarshal([]byte(body), &dto); err != nil {
			t.Fatalf("unmarshal task %s: %v (%s)", taskID, err, body)
		}
		if dto.State == wantState {
			return dto
		}
		if dto.State == "error" && wantState != "error" {
			t.Fatalf("task %s entered error state: kind=%q msg=%q", taskID, dto.ErrorKind, dto.ErrorMessage)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s to reach state %q", taskID, wantState)
	return api.TaskDTO{}
}

func updateAtomicMax(dst *atomic.Int64, val int64) {
	for {
		cur := dst.Load()
		if val <= cur {
			return
		}
		if dst.CompareAndSwap(cur, val) {
			return
		}
	}
}
