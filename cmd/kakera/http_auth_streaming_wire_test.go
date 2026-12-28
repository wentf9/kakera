package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/httpauth"
	"github.com/wentf9/kakera/internal/host/sys"
)

type wireStubEnv map[string]string

func (e wireStubEnv) LookupEnv(key string) (string, bool) {
	v, ok := e[key]
	return v, ok
}

func (e wireStubEnv) Environ() []string {
	out := make([]string, 0, len(e))
	for k, v := range e {
		out = append(out, k+"="+v)
	}
	return out
}

type wireStubRuntimeConfigRepo struct {
	mu      sync.Mutex
	entries map[string]string
}

func (r *wireStubRuntimeConfigRepo) GetRuntimeConfig(_ context.Context) (map[string]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.entries))
	for k, v := range r.entries {
		out[k] = v
	}
	return out, nil
}

func (r *wireStubRuntimeConfigRepo) SaveRuntimeConfig(_ context.Context, entries map[string]string, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = make(map[string]string, len(entries))
	for k, v := range entries {
		r.entries[k] = v
	}
	return nil
}

func doAuthAPIRequest(t *testing.T, client *http.Client, method, targetURL, token, body string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, targetURL, rdr)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, targetURL, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, targetURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body(%s %s): %v", method, targetURL, err)
	}
	return resp.StatusCode, data
}

func TestHTTPAuthReload_CookiesFileRotationPreservesRuntimeLayerAndRollback(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	root := t.TempDir()
	cookieFile := filepath.Join(root, "cookies.txt")
	initialCookies := "# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tFALSE\t0\tfile_tok\tfile-secret-v1\n"
	if err := os.WriteFile(cookieFile, []byte(initialCookies), 0o600); err != nil {
		t.Fatalf("write initial cookies: %v", err)
	}

	const rpcSecret = "cookie-reload-sec-01"
	yamlBody := fmt.Sprintf(`
server:
  listen_addr: "127.0.0.1"
  listen_port: 0
  secret: %q
network:
  cookies_file: %q
bt:
  enabled: false
api:
  enabled: true
`, rpcSecret, cookieFile)

	fx := startEntryDaemon(t, yamlBody, nil, true)
	baseURL := "http://" + fx.daemon.addr

	// 1. 验证 /kakera/api/v1/version 包含新增全部能力标志（含 http-cookies）。
	status, verRaw := doAuthAPIRequest(t, fx.client, http.MethodGet, baseURL+"/kakera/api/v1/version", rpcSecret, "")
	if status != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version status=%d body=%s", status, verRaw)
	}
	var ver api.VersionResponse
	if err := jsonv2.Unmarshal(verRaw, &ver); err != nil {
		t.Fatalf("unmarshal version: %v", err)
	}
	for _, feat := range []string{"http-cookies", "metalink", "netrc", "hls-live", "hls-multitrack", "dash"} {
		if !slices.Contains(ver.Features, feat) {
			t.Fatalf("version features missing %q: %v", feat, ver.Features)
		}
	}

	// 2. 通过 API v2 导入内存层 Cookie，断言响应脱敏绝不含明文值。
	importBody := `{"content":".example.com\tTRUE\t/\tFALSE\t0\trt_tok\truntime-secret-val\n","mode":"merge"}`
	status, impRaw := doAuthAPIRequest(t, fx.client, http.MethodPost, baseURL+"/kakera/api/v1/http/cookies/import", rpcSecret, importBody)
	if status != http.StatusOK {
		t.Fatalf("POST /kakera/api/v1/http/cookies/import status=%d body=%s", status, impRaw)
	}
	if strings.Contains(string(impRaw), "file-secret-v1") || strings.Contains(string(impRaw), "runtime-secret-val") {
		t.Fatalf("import response leaked plaintext cookie value: %s", impRaw)
	}
	var impResp api.ImportHTTPCookiesResponse
	if err := jsonv2.Unmarshal(impRaw, &impResp); err != nil {
		t.Fatalf("unmarshal import response: %v", err)
	}
	if impResp.Imported != 1 || impResp.Summary.FileCount != 1 || impResp.Summary.RuntimeCount != 1 || impResp.Summary.TotalCount != 2 {
		t.Fatalf("unexpected import response: %+v", impResp)
	}

	// 3. 轮换磁盘 cookies_file 并模拟 SIGHUP 重载：文件层更新、内存层完整保留。
	rotatedCookies := "# Netscape HTTP Cookie File\n" +
		".example.com\tTRUE\t/\tFALSE\t0\tfile_tok\tfile-secret-v2\n" +
		".example.com\tTRUE\t/\tFALSE\t0\textra_tok\textra-secret-v2\n"
	if err := os.WriteFile(cookieFile, []byte(rotatedCookies), 0o600); err != nil {
		t.Fatalf("write rotated cookies: %v", err)
	}
	rep, err := fx.daemon.reloader.ReloadFromYAML(context.Background(), true, false, true)
	if err != nil {
		t.Fatalf("ReloadFromYAML(rotated cookies): %v", err)
	}
	if !rep.Reloaded {
		t.Fatalf("expected Reloaded=true after cookies file rotation, got %+v", rep)
	}
	assertCookieHeaderAfterReload(t, fx.daemon.reloader.cookieStore, "https://sub.example.com/file.bin",
		[]string{"rt_tok=runtime-secret-val", "file_tok=file-secret-v2", "extra_tok=extra-secret-v2"},
		[]string{"file-secret-v1"})

	// 4. 篡改磁盘 cookies_file 为非法内容（含 NUL）触发重载失败：必须无副作用保留原文件层与内存层。
	if err := os.WriteFile(cookieFile, []byte("bad\x00cookie"), 0o600); err != nil {
		t.Fatalf("write invalid cookies: %v", err)
	}
	if _, err := fx.daemon.reloader.ReloadFromYAML(context.Background(), true, false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ReloadFromYAML(invalid cookies) err = %v, want config.ErrInvalidConfig", err)
	}
	assertCookieHeaderAfterReload(t, fx.daemon.reloader.cookieStore, "https://sub.example.com/file.bin",
		[]string{"rt_tok=runtime-secret-val", "file_tok=file-secret-v2", "extra_tok=extra-secret-v2"},
		nil)

	// 5. DELETE /kakera/api/v1/http/cookies?domain=example.com 仅清空内存层，文件层不受影响。
	status, delRaw := doAuthAPIRequest(t, fx.client, http.MethodDelete, baseURL+"/kakera/api/v1/http/cookies?domain=example.com", rpcSecret, "")
	if status != http.StatusOK {
		t.Fatalf("DELETE /kakera/api/v1/http/cookies status=%d body=%s", status, delRaw)
	}
	var delResp api.ClearHTTPCookiesResponse
	if err := jsonv2.Unmarshal(delRaw, &delResp); err != nil {
		t.Fatalf("unmarshal delete response: %v", err)
	}
	if delResp.Cleared != 1 || delResp.Summary.RuntimeCount != 0 || delResp.Summary.FileCount != 2 {
		t.Fatalf("unexpected delete response: %+v", delResp)
	}
}

func assertCookieHeaderAfterReload(
	t *testing.T,
	store *httpauth.CookieStore,
	rawURL string,
	mustContain []string,
	mustAbsent []string,
) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url %s: %v", rawURL, err)
	}
	hdr, ok := store.MatchHeader(u, nil)
	if !ok {
		t.Fatalf("MatchHeader(%s) returned ok=false", rawURL)
	}
	for _, want := range mustContain {
		if !strings.Contains(hdr, want) {
			t.Errorf("MatchHeader(%s) = %q, missing %q", rawURL, hdr, want)
		}
	}
	for _, bad := range mustAbsent {
		if strings.Contains(hdr, bad) {
			t.Errorf("MatchHeader(%s) = %q, unexpectedly contains %q", rawURL, hdr, bad)
		}
	}
}

func TestHTTPAuthReload_NetrcExplicitDefaultProbePermWarnAndRollback(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	sfs := osfs.NewScopedFS()
	root := t.TempDir()
	explicitPath := filepath.Join(root, "explicit.netrc")
	if err := os.WriteFile(explicitPath, []byte("machine auth.example login u1 password p1\n"), 0o644); err != nil {
		t.Fatalf("write explicit netrc: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(explicitPath, 0o644); err != nil {
			t.Fatalf("chmod explicit netrc: %v", err)
		}
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// 1. POSIX 宽权限（0644）仅打 Warn 日志不硬拒绝，凭据正常装载。
	bundle, err := initHTTPAuthStores(sfs, nil, config.NetworkConfig{
		NetrcEnabled: true,
		NetrcPath:    explicitPath,
	}, sys.NewRealClock(), logger)
	if err != nil {
		t.Fatalf("initHTTPAuthStores(explicit): %v", err)
	}
	if login, pw, _, ok := bundle.netrcStore.Lookup("auth.example", false); !ok || login != "u1" || !pw.EqualString("p1") {
		t.Fatalf("unexpected explicit netrc entry: ok=%v login=%q", ok, login)
	}
	if runtime.GOOS != "windows" && !strings.Contains(logBuf.String(), "chmod 600") {
		t.Fatalf("expected chmod 600 warning log for 0644 netrc, got: %s", logBuf.String())
	}

	// 2. 显式指定不存在的 netrc_path 必须 fail-closed 报错。
	if _, err := initHTTPAuthStores(sfs, nil, config.NetworkConfig{
		NetrcEnabled: true,
		NetrcPath:    filepath.Join(root, "missing.netrc"),
	}, sys.NewRealClock(), logger); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("initHTTPAuthStores(missing explicit netrc) err = %v, want ErrInvalidConfig", err)
	}

	// 3. 无显式路径时按 HOME 默认候选探测 + 无配置文件场景 SIGHUP 轮换与删除。
	homeDir := filepath.Join(root, "home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	env := wireStubEnv{"HOME": homeDir}
	reloader := newNetrcProbeReloader(t, sfs, env, logger)
	assertNetrcDefaultProbeLifecycle(t, reloader, homeDir)
}

func assertNetrcDefaultProbeLifecycle(t *testing.T, reloader *configReloader, homeDir string) {
	t.Helper()
	// 初始无 ~/.netrc 时静默空表。
	if _, _, _, ok := reloader.netrcStore.Lookup("api.example", false); ok {
		t.Fatal("expected empty netrcStore when default candidates are absent")
	}

	// 创建 ~/.netrc 并重载（无 -c 文件时 canSkipYAMLReloadLocked 必须为 false）。
	defaultNetrc := filepath.Join(homeDir, ".netrc")
	if err := os.WriteFile(defaultNetrc, []byte("machine api.example login bob password pw1\n"), 0o600); err != nil {
		t.Fatalf("write default .netrc: %v", err)
	}
	rep, err := reloader.ReloadFromYAML(context.Background(), true, false, true)
	if err != nil {
		t.Fatalf("ReloadFromYAML(create default .netrc): %v", err)
	}
	if !rep.Reloaded {
		t.Fatalf("expected Reloaded=true when default .netrc appears, got %+v", rep)
	}
	if _, pw, _, ok := reloader.netrcStore.Lookup("api.example", false); !ok || !pw.EqualString("pw1") {
		t.Fatalf("expected pw1 after create reload, ok=%v", ok)
	}

	// 原位更新 ~/.netrc 内容 -> 再次重载应检测到 SHA-256 变更。
	if err := os.WriteFile(defaultNetrc, []byte("machine api.example login bob password pw2\n"), 0o600); err != nil {
		t.Fatalf("rotate default .netrc: %v", err)
	}
	rep, err = reloader.ReloadFromYAML(context.Background(), true, false, true)
	if err != nil {
		t.Fatalf("ReloadFromYAML(rotate default .netrc): %v", err)
	}
	if !rep.Reloaded {
		t.Fatalf("expected Reloaded=true when default .netrc rotates, got %+v", rep)
	}
	if _, pw, _, ok := reloader.netrcStore.Lookup("api.example", false); !ok || !pw.EqualString("pw2") {
		t.Fatalf("expected pw2 after rotate reload, ok=%v", ok)
	}

	// 删除 ~/.netrc -> 再次重载应清空凭据。
	if err := os.Remove(defaultNetrc); err != nil {
		t.Fatalf("remove default .netrc: %v", err)
	}
	rep, err = reloader.ReloadFromYAML(context.Background(), true, false, true)
	if err != nil {
		t.Fatalf("ReloadFromYAML(remove default .netrc): %v", err)
	}
	if !rep.Reloaded {
		t.Fatalf("expected Reloaded=true when default .netrc is removed, got %+v", rep)
	}
	if _, _, _, ok := reloader.netrcStore.Lookup("api.example", false); ok {
		t.Fatal("expected empty netrcStore after default .netrc removal")
	}
}

func newNetrcProbeReloader(t *testing.T, sfs *osfs.ScopedFS, env wireStubEnv, logger *slog.Logger) *configReloader {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Network.NetrcEnabled = true
	authBundle, err := initHTTPAuthStores(sfs, env, cfg.Network, sys.NewRealClock(), logger)
	if err != nil {
		t.Fatalf("initHTTPAuthStores(default absent): %v", err)
	}
	_, logCtrl, err := setupReloadableLogger(sfs, cfg.Log, io.Discard)
	if err != nil {
		t.Fatalf("setupReloadableLogger: %v", err)
	}
	t.Cleanup(func() { _ = logCtrl.Close() })

	reloader, err := newConfigReloader(reloaderDeps{
		sfs:               sfs,
		store:             &wireStubRuntimeConfigRepo{},
		clk:               sys.NewRealClock(),
		env:               env,
		logger:            logger,
		logCtrl:           logCtrl,
		cookieStore:       authBundle.cookieStore,
		netrcStore:        authBundle.netrcStore,
		netrcResolvedPath: authBundle.netrcResolvedPath,
		fileDigests:       authBundle.digests,
		envLayer:          makeSparse(t, map[string]any{"network.netrc_enabled": true}),
		active: config.ResolvedConfig{
			Config:  cfg,
			Sources: map[string]config.LayerSource{"network.netrc_enabled": config.SourceEnv},
		},
	})
	if err != nil {
		t.Fatalf("newConfigReloader: %v", err)
	}
	t.Cleanup(reloader.Close)
	return reloader
}

func TestStreamingReload_DASHAndHLSHotReload(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	yamlBody := `
server:
  listen_addr: "127.0.0.1"
  listen_port: 0
  secret: "stream-reload-sec"
bt:
  enabled: false
api:
  enabled: true
`
	fx := startEntryDaemon(t, yamlBody, nil, true)
	reloader := fx.daemon.reloader
	if reloader.hlsEngine == nil || reloader.dashEngine == nil {
		t.Fatal("expected hlsEngine and dashEngine to be wired into configReloader")
	}
	if !reloader.dashEngine.IsEnabled() {
		t.Fatal("expected dashEngine enabled by default")
	}

	// 热更新全部 streaming.* 字段（含关闭 DASH 引擎）。
	patch := makeSparse(t, map[string]any{
		"streaming.dash_enabled":           false,
		"streaming.track_selection":        "all",
		"streaming.audio_languages":        []string{"ja", "en"},
		"streaming.subtitle_languages":     []string{"zh-CN"},
		"streaming.hls_live_max_duration":  "30m",
		"streaming.hls_live_max_bytes":     "512M",
		"streaming.hls_live_stall_timeout": "20s",
		"streaming.hls_live_from_start":    true,
	})
	rep, err := reloader.ApplyPatch(context.Background(), patch, false, true)
	if err != nil {
		t.Fatalf("ApplyPatch(streaming.*): %v", err)
	}
	if !rep.Reloaded || len(rep.RequiresRestart) != 0 || len(rep.DeferredUntilIdle) != 0 {
		t.Fatalf("unexpected streaming reload report: %+v", rep)
	}
	if reloader.dashEngine.IsEnabled() {
		t.Fatal("expected dashEngine disabled immediately after streaming.dash_enabled=false")
	}

	// 热恢复 DASH 引擎开启。
	rep2, err := reloader.ApplyPatch(context.Background(), makeSparse(t, map[string]any{
		"streaming.dash_enabled": true,
	}), false, true)
	if err != nil {
		t.Fatalf("ApplyPatch(dash_enabled=true): %v", err)
	}
	if !rep2.Reloaded || !reloader.dashEngine.IsEnabled() {
		t.Fatalf("expected dashEngine re-enabled immediately: rep=%+v enabled=%v", rep2, reloader.dashEngine.IsEnabled())
	}
}

func TestCLIMatchCookies_SameOriginAndCrossOriginIntersection(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	root := t.TempDir()
	cookieFile := filepath.Join(root, "cli_cookies.txt")
	content := strings.Join([]string{
		"# Netscape HTTP Cookie File",
		".example.com\tTRUE\t/\tFALSE\t0\tshared\tcommon-val",
		"a.example.com\tFALSE\t/dl\tTRUE\t0\ta_sec\tsecret-a",
		"a.example.com\tFALSE\t/\tFALSE\t0\ta_plain\tplain-a",
		"b.example.com\tFALSE\t/\tFALSE\t0\tb_plain\tplain-b",
	}, "\n") + "\n"
	if err := os.WriteFile(cookieFile, []byte(content), 0o600); err != nil {
		t.Fatalf("write cli cookies: %v", err)
	}

	sfs := osfs.NewScopedFS()
	clk := sys.NewRealClock()

	// 1. 单目标 URL 与同源同路径双镜像保留全部匹配 Cookie。
	hdrSingle, err := matchCookiesForCLI(sfs, clk, cookieFile, []string{"https://a.example.com/dl/1.bin"})
	if err != nil {
		t.Fatalf("matchCookiesForCLI(single): %v", err)
	}
	for _, want := range []string{"a_sec=secret-a", "shared=common-val", "a_plain=plain-a"} {
		if !strings.Contains(hdrSingle, want) {
			t.Errorf("single header = %q, missing %q", hdrSingle, want)
		}
	}

	hdrSame, err := matchCookiesForCLI(sfs, clk, cookieFile, []string{
		"https://a.example.com/dl/1.bin",
		"https://a.example.com/dl/2.bin",
	})
	if err != nil || hdrSame != hdrSingle {
		t.Fatalf("same-origin mirror mismatch: got=%q want=%q err=%v", hdrSame, hdrSingle, err)
	}

	// 2. 跨源镜像仅保留共享交集，绝不泄露源 A/B 专属 Cookie。
	hdrCross, err := matchCookiesForCLI(sfs, clk, cookieFile, []string{
		"https://a.example.com/dl/1.bin",
		"https://b.example.com/dl/1.bin",
	})
	if err != nil {
		t.Fatalf("matchCookiesForCLI(cross-origin): %v", err)
	}
	if hdrCross != "shared=common-val" {
		t.Fatalf("cross-origin header = %q, want %q", hdrCross, "shared=common-val")
	}

	// 3. 完全不交的跨源镜像必须返回空串。
	hdrDisjoint, err := matchCookiesForCLI(sfs, clk, cookieFile, []string{
		"https://a.example.com/dl/1.bin",
		"https://other.org/file.bin",
	})
	if err != nil || hdrDisjoint != "" {
		t.Fatalf("disjoint cross-origin header = (%q, %v), want empty", hdrDisjoint, err)
	}

	// 4. HTTPS + HTTP 混合镜像自动剥离 Secure Cookie。
	hdrMixed, err := matchCookiesForCLI(sfs, clk, cookieFile, []string{
		"https://a.example.com/dl/1.bin",
		"http://a.example.com/dl/1.bin",
	})
	if err != nil {
		t.Fatalf("matchCookiesForCLI(mixed scheme): %v", err)
	}
	if strings.Contains(hdrMixed, "a_sec") || !strings.Contains(hdrMixed, "shared=common-val") || !strings.Contains(hdrMixed, "a_plain=plain-a") {
		t.Fatalf("mixed-scheme header = %q, must exclude Secure a_sec and keep non-Secure", hdrMixed)
	}

	// 5. hls+https:// / dash+https:// 前缀正常剥离并匹配。
	hdrStream, err := matchCookiesForCLI(sfs, clk, cookieFile, []string{"hls+https://a.example.com/dl/live.m3u8"})
	if err != nil || !strings.Contains(hdrStream, "a_sec=secret-a") {
		t.Fatalf("hls+ scheme header = (%q, %v), expected a_sec", hdrStream, err)
	}

	// 6. 端到端验证 runClientSubcommand `kakera add --load-cookies` 仅发送跨源交集 Cookie。
	var gotReq cli.AddTaskRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/tasks" {
			body, _ := io.ReadAll(r.Body)
			_ = jsonv2.Unmarshal(body, &gotReq)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"0000000000000001","protocol":"http","state":"pending","uris":["https://a.example.com/dl/1.bin"]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	parsed, err := cli.ParseArgs([]string{
		"add", "--api-url", srv.URL, "--load-cookies", cookieFile,
		"https://a.example.com/dl/1.bin", "https://b.example.com/dl/1.bin",
	})
	if err != nil {
		t.Fatalf("ParseArgs(add --load-cookies): %v", err)
	}
	var stdout, stderr bytes.Buffer
	code := runClientSubcommand(context.Background(), parsed, nil, &stdout, &stderr)
	if code != exitCodeOK {
		t.Fatalf("runClientSubcommand exit=%d stderr=%s", code, stderr.String())
	}
	var gotHeaders []string
	if gotReq.Options != nil {
		gotHeaders, _ = gotReq.Options.Header.Get()
	}
	if !slices.Equal(gotHeaders, []string{"Cookie: shared=common-val"}) {
		t.Fatalf("submitted headers = %v, want [Cookie: shared=common-val]", gotHeaders)
	}
}

func TestDirectDownload_AuthAndStreamingFlagsBootstrap(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	sfs := osfs.NewScopedFS()
	maxBytes, err := option.NewByteSize(256 << 20)
	if err != nil {
		t.Fatalf("NewByteSize: %v", err)
	}
	flags := &cli.DirectFlags{
		Targets:           []string{"https://example.com/live.m3u8"},
		LoadCookies:       algebraic.Some("/tmp/cookies.txt"),
		NetrcPath:         algebraic.Some("/tmp/.netrc"),
		TrackSelection:    algebraic.Some("all"),
		AudioLanguages:    []string{"ja", "en"},
		SubtitleLanguages: []string{"zh-CN"},
		HLSLiveDuration:   algebraic.Some(algebraic.FromStdDuration(15 * time.Minute)),
		HLSLiveMaxBytes:   algebraic.Some(maxBytes),
		HLSLiveFromStart:  algebraic.Some(true),
	}
	cfg, err := bootstrapDirectConfig(sfs, nil, flags)
	if err != nil {
		t.Fatalf("bootstrapDirectConfig: %v", err)
	}
	if cfg.Network.CookiesFile != "/tmp/cookies.txt" || !cfg.Network.NetrcEnabled || cfg.Network.NetrcPath != "/tmp/.netrc" {
		t.Fatalf("network auth mapping mismatch: %+v", cfg.Network)
	}
	if cfg.Streaming.TrackSelection != "all" ||
		!slices.Equal(cfg.Streaming.AudioLanguages, []string{"ja", "en"}) ||
		!slices.Equal(cfg.Streaming.SubtitleLanguages, []string{"zh-CN"}) ||
		cfg.Streaming.HLSLiveMaxDuration.Std() != 15*time.Minute ||
		cfg.Streaming.HLSLiveMaxBytes.Bytes() != 256<<20 ||
		!cfg.Streaming.HLSLiveFromStart {
		t.Fatalf("streaming mapping mismatch: %+v", cfg.Streaming)
	}

	// 显式 --no-netrc 覆盖 --netrc-path 保持 NetrcEnabled=false。
	flags.Netrc = algebraic.Some(false)
	cfgNoNetrc, err := bootstrapDirectConfig(sfs, nil, flags)
	if err != nil {
		t.Fatalf("bootstrapDirectConfig(--no-netrc): %v", err)
	}
	if cfgNoNetrc.Network.NetrcEnabled {
		t.Fatal("expected NetrcEnabled=false when --no-netrc is explicitly set")
	}
}

func TestDirectDownload_MetalinkMultiFileTextAndJSON(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	payloadA := []byte("alpha-metalink-file-payload-0123456789")
	payloadB := []byte("beta-metalink-file-payload-abcdefghij")
	sumA := sha256.Sum256(payloadA)
	sumB := sha256.Sum256(payloadB)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.bin":
			http.ServeContent(w, r, "a.bin", time.Unix(1700000000, 0), bytes.NewReader(payloadA))
		case "/b.bin":
			http.ServeContent(w, r, "b.bin", time.Unix(1700000000, 0), bytes.NewReader(payloadB))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	metaDir := t.TempDir()
	metaPath := filepath.Join(metaDir, "bundle.meta4")
	metaXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="a.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">%s/a.bin</url>
  </file>
  <file name="b.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">%s/b.bin</url>
  </file>
</metalink>`, len(payloadA), hex.EncodeToString(sumA[:]), srv.URL, len(payloadB), hex.EncodeToString(sumB[:]), srv.URL)
	if err := os.WriteFile(metaPath, []byte(metaXML), 0o600); err != nil {
		t.Fatalf("write metalink: %v", err)
	}

	// 1. 文本模式下载多文件 Metalink。
	outDirText := filepath.Join(t.TempDir(), "text")
	parsedText, err := cli.ParseArgs([]string{"get", "-q", "-d", outDirText, metaPath})
	if err != nil {
		t.Fatalf("ParseArgs(metalink text): %v", err)
	}
	var stdoutText, stderrText bytes.Buffer
	code := runDirectDownload(context.Background(), &parsedText.Download, nil, &stdoutText, &stderrText)
	if code != exitCodeOK {
		t.Fatalf("direct metalink text exit=%d stderr=%s", code, stderrText.String())
	}
	assertFileContentEqual(t, filepath.Join(outDirText, "a.bin"), payloadA)
	assertFileContentEqual(t, filepath.Join(outDirText, "b.bin"), payloadB)

	// 2. --json 模式输出合法 TaskDTO JSON 数组。
	outDirJSON := filepath.Join(t.TempDir(), "json")
	parsedJSON, err := cli.ParseArgs([]string{"get", "--json", "-d", outDirJSON, metaPath})
	if err != nil {
		t.Fatalf("ParseArgs(metalink json): %v", err)
	}
	var stdoutJSON, stderrJSON bytes.Buffer
	code = runDirectDownload(context.Background(), &parsedJSON.Download, nil, &stdoutJSON, &stderrJSON)
	if code != exitCodeOK {
		t.Fatalf("direct metalink json exit=%d stderr=%s", code, stderrJSON.String())
	}
	var dtos []cli.TaskDTO
	if err := jsonv2.Unmarshal(stdoutJSON.Bytes(), &dtos); err != nil {
		t.Fatalf("unmarshal direct metalink JSON: %v\nraw:\n%s", err, stdoutJSON.String())
	}
	if len(dtos) != 2 || dtos[0].State != "completed" || dtos[1].State != "completed" {
		t.Fatalf("unexpected direct metalink DTOs: %+v", dtos)
	}
	assertFileContentEqual(t, filepath.Join(outDirJSON, "a.bin"), payloadA)
	assertFileContentEqual(t, filepath.Join(outDirJSON, "b.bin"), payloadB)
}

func assertFileContentEqual(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s content mismatch: got %q, want %q", path, got, want)
	}
}

func TestDirectDownload_HLSLiveFirstSIGINTGracefulFinalizeAndVODInterrupt(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// 场景 A：HLS 直播流直下在收到首次 SIGINT 后自动调用 FinishRecording 优雅交付（退出码 0）。
	seg0 := bytes.Repeat([]byte("LIVE-SEG-0-"), 128)
	seg1 := bytes.Repeat([]byte("LIVE-SEG-1-"), 128)
	var seg1Served atomic.Bool
	seg1Ready := make(chan struct{})
	var readyOnce sync.Once

	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nseg0.ts\n#EXTINF:1.0,\nseg1.ts\n")
		case "/seg0.ts":
			http.ServeContent(w, r, "seg0.ts", time.Unix(1700000000, 0), bytes.NewReader(seg0))
		case "/seg1.ts":
			http.ServeContent(w, r, "seg1.ts", time.Unix(1700000000, 0), bytes.NewReader(seg1))
			if seg1Served.CompareAndSwap(false, true) {
				readyOnce.Do(func() { close(seg1Ready) })
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer liveSrv.Close()

	outDir := t.TempDir()
	parsedLive, err := cli.ParseArgs([]string{
		"get", "-q", "-d", outDir, "-o", "live.ts", "--hls-live-from-start",
		liveSrv.URL + "/live.m3u8",
	})
	if err != nil {
		t.Fatalf("ParseArgs(live): %v", err)
	}

	sigCh := make(chan os.Signal, 2)
	router, gracefulCtx, abortCtx, err := newSigIntRouter(context.Background(), sigCh, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	sigNursery, err := conc.NewNursery(gracefulCtx)
	if err != nil {
		t.Fatalf("NewNursery(live sig): %v", err)
	}
	if err := sigNursery.Go(func(nCtx context.Context) error {
		select {
		case <-seg1Ready:
			sigCh <- os.Interrupt
		case <-nCtx.Done():
		}
		return nil
	}); err != nil {
		t.Fatalf("sigNursery.Go(live): %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runDirectDownloadWithRouter(
		context.Background(),
		router,
		gracefulCtx,
		abortCtx,
		&parsedLive.Download,
		nil,
		&stdout,
		&stderr,
	)
	_ = sigNursery.Close()

	if code != exitCodeOK {
		t.Fatalf("HLS live first SIGINT exit=%d, want %d (stderr=%s)", code, exitCodeOK, stderr.String())
	}
	if !strings.Contains(stderr.String(), "stopping live recording gracefully") {
		t.Fatalf("expected graceful live finalize message on stderr, got: %s", stderr.String())
	}
	wantLive := append(slices.Clone(seg0), seg1...)
	assertFileContentEqual(t, filepath.Join(outDir, "live.ts"), wantLive)

	// 场景 B：普通非直播阻塞下载收到首次 SIGINT 立即走原有中断退出（退出码 130）。
	reqStarted := make(chan struct{})
	var startOnce sync.Once
	blockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "1048576")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Length", "1048576")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		startOnce.Do(func() { close(reqStarted) })
		<-r.Context().Done()
	}))
	defer blockSrv.Close()

	parsedHTTP, err := cli.ParseArgs([]string{"get", "-q", "-d", t.TempDir(), "-o", "slow.bin", blockSrv.URL + "/slow.bin"})
	if err != nil {
		t.Fatalf("ParseArgs(http): %v", err)
	}
	sigCh2 := make(chan os.Signal, 2)
	router2, gracefulCtx2, abortCtx2, err := newSigIntRouter(context.Background(), sigCh2, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter(2): %v", err)
	}
	defer func() { _ = router2.Close() }()

	sigNursery2, err := conc.NewNursery(gracefulCtx2)
	if err != nil {
		t.Fatalf("NewNursery(http sig): %v", err)
	}
	if err := sigNursery2.Go(func(nCtx context.Context) error {
		select {
		case <-reqStarted:
			sigCh2 <- os.Interrupt
		case <-nCtx.Done():
		}
		return nil
	}); err != nil {
		t.Fatalf("sigNursery2.Go(http): %v", err)
	}

	var stdout2, stderr2 bytes.Buffer
	code2 := runDirectDownloadWithRouter(
		context.Background(),
		router2,
		gracefulCtx2,
		abortCtx2,
		&parsedHTTP.Download,
		nil,
		&stdout2,
		&stderr2,
	)
	_ = sigNursery2.Close()

	if code2 != exitCodeSIGINT {
		t.Fatalf("HTTP first SIGINT exit=%d, want %d (stderr=%s)", code2, exitCodeSIGINT, stderr2.String())
	}
}

type signalingStderrWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	needle  string
	readyCh chan struct{}
	once    sync.Once
}

func newSignalingStderrWriter(needle string) *signalingStderrWriter {
	return &signalingStderrWriter{
		needle:  needle,
		readyCh: make(chan struct{}),
	}
}

func (w *signalingStderrWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	matched := w.needle != "" && strings.Contains(w.buf.String(), w.needle)
	w.mu.Unlock()
	if matched {
		w.once.Do(func() { close(w.readyCh) })
	}
	return n, err
}

func (w *signalingStderrWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestDirectDownload_HLSLiveSecondSIGINTForcesAbort(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// seg0 立即完成，seg1 阻塞直至上下文取消；首次 SIGINT 进入优雅收尾等待在途 seg1，
	// 随后第二次 SIGINT 必须立即升级为 forceAbort 并返回 exitCodeSIGINT。
	seg0 := bytes.Repeat([]byte("SEG0-DATA-"), 64)
	seg1Blocked := make(chan struct{})
	var seg1Once sync.Once

	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nseg0.ts\n#EXTINF:1.0,\nseg1.ts\n")
		case "/seg0.ts":
			http.ServeContent(w, r, "seg0.ts", time.Unix(1700000000, 0), bytes.NewReader(seg0))
		case "/seg1.ts":
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			seg1Once.Do(func() { close(seg1Blocked) })
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer liveSrv.Close()

	parsed, err := cli.ParseArgs([]string{
		"get", "-d", t.TempDir(), "-o", "live_abort.ts", "--hls-live-from-start",
		liveSrv.URL + "/live.m3u8",
	})
	if err != nil {
		t.Fatalf("ParseArgs(live abort): %v", err)
	}

	sigCh := make(chan os.Signal, 2)
	router, gracefulCtx, abortCtx, err := newSigIntRouter(context.Background(), sigCh, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	stderr := newSignalingStderrWriter("stopping live recording gracefully")
	sigNursery, err := conc.NewNursery(abortCtx)
	if err != nil {
		t.Fatalf("NewNursery(second sigint): %v", err)
	}
	if err := sigNursery.Go(func(nCtx context.Context) error {
		select {
		case <-seg1Blocked:
			sigCh <- os.Interrupt
		case <-nCtx.Done():
			return nil
		}
		select {
		case <-stderr.readyCh:
			sigCh <- os.Interrupt
		case <-nCtx.Done():
		}
		return nil
	}); err != nil {
		t.Fatalf("sigNursery.Go: %v", err)
	}

	var stdout bytes.Buffer
	code := runDirectDownloadWithRouter(
		context.Background(),
		router,
		gracefulCtx,
		abortCtx,
		&parsed.Download,
		nil,
		&stdout,
		stderr,
	)
	_ = sigNursery.Close()

	if code != exitCodeSIGINT {
		t.Fatalf("HLS live second SIGINT exit=%d, want %d (stderr=%s)", code, exitCodeSIGINT, stderr.String())
	}
	if !router.WasInterrupted() || !router.WasForceAborted() {
		t.Fatalf("expected router WasInterrupted=true && WasForceAborted=true, got interrupted=%v forceAbort=%v",
			router.WasInterrupted(), router.WasForceAborted())
	}
}
