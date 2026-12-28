//go:build e2e

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"go.uber.org/goleak"
)

var errSIGHUPUnsupported = errors.New("SIGHUP is not supported on this platform")

type authStreamingProcFixture struct {
	srv         *httptest.Server
	cookieV1    []byte
	cookieV2    []byte
	netrcV1     []byte
	netrcV2     []byte
	cliCookie   []byte
	meta1       []byte
	meta2       []byte
	dashInit    []byte
	dashSeg1    []byte
	dashSeg2    []byte
	liveSeg0    []byte
	liveSeg1    []byte
	liveSeg2    []byte
	livePollNum atomic.Int32
}

func startAuthStreamingProcFixture(t *testing.T) *authStreamingProcFixture {
	t.Helper()
	f := &authStreamingProcFixture{
		cookieV1:  makeDeterministicTile(2101, 24<<10),
		cookieV2:  makeDeterministicTile(2102, 24<<10),
		netrcV1:   makeDeterministicTile(2103, 20<<10),
		netrcV2:   makeDeterministicTile(2104, 20<<10),
		cliCookie: makeDeterministicTile(2105, 16<<10),
		meta1:     makeDeterministicTile(2106, 32<<10),
		meta2:     makeDeterministicTile(2107, 16<<10),
		dashInit:  makeDeterministicTile(2108, 256),
		dashSeg1:  makeDeterministicTile(2109, 2048),
		dashSeg2:  makeDeterministicTile(2110, 2048),
		liveSeg0:  makeDeterministicTile(2111, 2048),
		liveSeg1:  makeDeterministicTile(2112, 2048),
		liveSeg2:  makeDeterministicTile(2113, 2048),
	}
	mux := http.NewServeMux()
	f.registerAuthRoutes(mux)
	f.registerMediaRoutes(mux)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *authStreamingProcFixture) registerAuthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/cookie-v1.bin", func(w http.ResponseWriter, r *http.Request) {
		c := r.Header.Get("Cookie")
		if !strings.Contains(c, "file_c=FILE_SECRET_V1") || !strings.Contains(c, "rt_c=RUNTIME_SECRET_1") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "cookie-v1.bin", time.Unix(0, 0), bytes.NewReader(f.cookieV1))
	})
	mux.HandleFunc("/cookie-v2.bin", func(w http.ResponseWriter, r *http.Request) {
		c := r.Header.Get("Cookie")
		if !strings.Contains(c, "file_c=FILE_SECRET_V2") ||
			strings.Contains(c, "FILE_SECRET_V1") ||
			!strings.Contains(c, "rt_c=RUNTIME_SECRET_1") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "cookie-v2.bin", time.Unix(0, 0), bytes.NewReader(f.cookieV2))
	})
	mux.HandleFunc("/netrc-v1.bin", func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "netrcuser1" || p != "NETRC_PASS_V1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "netrc-v1.bin", time.Unix(0, 0), bytes.NewReader(f.netrcV1))
	})
	mux.HandleFunc("/netrc-v2.bin", func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "netrcuser2" || p != "NETRC_PASS_V2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "netrc-v2.bin", time.Unix(0, 0), bytes.NewReader(f.netrcV2))
	})
	mux.HandleFunc("/cli-cookie.bin", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "cli_c=CLI_COOKIE_SECRET") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "cli-cookie.bin", time.Unix(0, 0), bytes.NewReader(f.cliCookie))
	})
}

func (f *authStreamingProcFixture) registerMediaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/meta-1.bin", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "meta-1.bin", time.Unix(0, 0), bytes.NewReader(f.meta1))
	})
	mux.HandleFunc("/meta-2.bin", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "meta-2.bin", time.Unix(0, 0), bytes.NewReader(f.meta2))
	})
	mux.HandleFunc("/dash/vod.mpd", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate initialization="init.mp4" media="seg-$Number$.m4s" startNumber="1" duration="2" timescale="1"/>
      <Representation id="v1" bandwidth="2000000"/>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/dash/init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(f.dashInit) })
	mux.HandleFunc("/dash/seg-1.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(f.dashSeg1) })
	mux.HandleFunc("/dash/seg-2.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(f.dashSeg2) })
	mux.HandleFunc("/live/stream.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		if f.livePollNum.Add(1) == 1 {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nseg0.ts\n#EXTINF:1.0,\nseg1.ts\n")
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:1.0,\nseg1.ts\n#EXTINF:1.0,\nseg2.ts\n")
	})
	mux.HandleFunc("/live/seg0.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(f.liveSeg0) })
	mux.HandleFunc("/live/seg1.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(f.liveSeg1) })
	mux.HandleFunc("/live/seg2.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(f.liveSeg2) })
}

func (f *authStreamingProcFixture) buildMetalinkV4(name1, name2 string) []byte {
	sum1 := sha256.Sum256(f.meta1)
	sum2 := sha256.Sum256(f.meta2)
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name=%q>
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">%s/meta-1.bin</url>
  </file>
  <file name=%q>
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">%s/meta-2.bin</url>
  </file>
</metalink>`,
		name1, len(f.meta1), hex.EncodeToString(sum1[:]), f.srv.URL,
		name2, len(f.meta2), hex.EncodeToString(sum2[:]), f.srv.URL,
	)
}

func assertBytesEqualFileE2E(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s content mismatch: got %d bytes, want %d bytes", path, len(got), len(want))
	}
}

// TestProcessE2E_HTTPAuthDaemonCLICookiesMetalinkDASHAndLiveFinish 编译真实 kakera 二进制，
// 全链路验证守护进程 cookies_file/.netrc 配置启动、CLI cookies import/status/clear（零明文泄漏）、
// SIGHUP 文件轮换热重载（保留内存层 Cookie）、add --load-cookies、add-metalink、静态 VOD DASH
// 以及直播 HLS 经 kakera finish 优雅收尾落盘。
func TestProcessE2E_HTTPAuthDaemonCLICookiesMetalinkDASHAndLiveFinish(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const serverSecret = "e2e-auth-stream-secret-42"
	allSecrets := []string{
		serverSecret,
		"FILE_SECRET_V1",
		"FILE_SECRET_V2",
		"RUNTIME_SECRET_1",
		"NETRC_PASS_V1",
		"NETRC_PASS_V2",
		"CLI_COOKIE_SECRET",
	}

	binPath, _ := e2eBinaryPath(t)
	fix := startAuthStreamingProcFixture(t)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	cookiesFile := filepath.Join(root, "cookies.txt")
	netrcFile := filepath.Join(root, ".netrc")
	cfgPath := filepath.Join(root, "kakera.yaml")

	writeFileAtomicE2E(t, cookiesFile, []byte("# Netscape HTTP Cookie File\n127.0.0.1\tFALSE\t/\tFALSE\t0\tfile_c\tFILE_SECRET_V1\n"))
	writeFileAtomicE2E(t, netrcFile, []byte("machine 127.0.0.1 login netrcuser1 password NETRC_PASS_V1\n"))
	writeAuthStreamingDaemonYAML(t, cfgPath, serverSecret, cookiesFile, netrcFile)

	daemon := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", cfgPath)
	baseURL := "http://" + daemon.addr
	client := newE2EHTTPClient(t)
	cliEnv := buildCLI23E2EEnv(false,
		"KAKERA_API_URL="+baseURL,
		config.EnvSecret+"="+serverSecret,
	)

	verifyProcCookiesAndSIGHUP(t, binPath, cliEnv, client, daemon, serverSecret, fix, root, dlDir, cookiesFile, netrcFile, allSecrets)
	verifyProcCLIMetalinkDASHAndLiveFinish(t, binPath, cliEnv, client, daemon.addr, serverSecret, fix, root, dlDir)

	daemon.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "daemon stderr", daemon.Stderr(), allSecrets...)
}

func writeAuthStreamingDaemonYAML(t *testing.T, cfgPath, serverSecret, cookiesFile, netrcFile string) {
	t.Helper()
	yamlCfg := fmt.Sprintf(`server:
  secret: %q
api:
  enabled: true
webui:
  enabled: false
network:
  cookies_file: %q
  netrc_enabled: true
  netrc_path: %q
streaming:
  dash_enabled: true
`, serverSecret, cookiesFile, netrcFile)
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write %s: %v", cfgPath, err)
	}
}

func verifyProcCookiesAndSIGHUP(
	t *testing.T,
	binPath string,
	cliEnv []string,
	client *http.Client,
	daemon *e2eDaemon,
	serverSecret string,
	fix *authStreamingProcFixture,
	root, dlDir, cookiesFile, netrcFile string,
	allSecrets []string,
) {
	t.Helper()
	runtimeCookieFile := filepath.Join(root, "runtime-cookies.json")
	writeFileAtomicE2E(t, runtimeCookieFile, []byte(`[{"domain":"127.0.0.1","hostOnly":true,"path":"/","secure":false,"name":"rt_c","value":"RUNTIME_SECRET_1"}]`))

	// 1. CLI cookies import + status（JSON & 文本）校验零明文泄漏。
	impOut := mustExecE2ECLI(t, binPath, cliEnv, "cookies", "import", "--json", runtimeCookieFile)
	assertNoSecretLeak(t, "cookies import --json", impOut, allSecrets...)
	impDTO := mustUnmarshalJSON[cli.ImportHTTPCookiesResponse](t, impOut)
	if impDTO.Imported != 1 || impDTO.Summary.FileCount != 1 || impDTO.Summary.RuntimeCount != 1 || impDTO.Summary.TotalCount != 2 {
		t.Fatalf("unexpected cookies import response: %+v", impDTO)
	}

	statusJSON := mustExecE2ECLI(t, binPath, cliEnv, "cookies", "status", "--json")
	assertNoSecretLeak(t, "cookies status --json", statusJSON, allSecrets...)
	statusDTO := mustUnmarshalJSON[cli.CookieStoreSummaryDTO](t, statusJSON)
	if statusDTO.FileCount != 1 || statusDTO.RuntimeCount != 1 || statusDTO.TotalCount != 2 {
		t.Fatalf("unexpected cookies status --json: %+v", statusDTO)
	}
	statusText := mustExecE2ECLI(t, binPath, cliEnv, "cookies", "status", "--color=never")
	assertNoSecretLeak(t, "cookies status text", statusText, allSecrets...)
	if !strings.Contains(statusText, "127.0.0.1") {
		t.Fatalf("cookies status text missing domain 127.0.0.1:\n%s", statusText)
	}

	// 2. 初始文件层 + 内存层 Cookie 与初始 .netrc 下载验证。
	tkCookie1 := mustAddProcTask(t, binPath, cliEnv, "-o", "cookie-v1.bin", fix.srv.URL+"/cookie-v1.bin")
	tkNetrc1 := mustAddProcTask(t, binPath, cliEnv, "-o", "netrc-v1.bin", fix.srv.URL+"/netrc-v1.bin")
	waitV1TaskState(t, client, daemon.addr, serverSecret, tkCookie1.ID, "completed")
	waitV1TaskState(t, client, daemon.addr, serverSecret, tkNetrc1.ID, "completed")
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "cookie-v1.bin"), fix.cookieV1)
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "netrc-v1.bin"), fix.netrcV1)

	// 3. 原地轮换 cookies_file 与 .netrc 并触发 SIGHUP 热重载（保留内存导入层 Cookie）。
	reloadCountBefore := strings.Count(daemon.Stderr(), `"msg":"config reloaded"`)
	writeFileAtomicE2E(t, cookiesFile, []byte("# Netscape HTTP Cookie File\n127.0.0.1\tFALSE\t/\tFALSE\t0\tfile_c\tFILE_SECRET_V2\n"))
	writeFileAtomicE2E(t, netrcFile, []byte("machine 127.0.0.1 login netrcuser2 password NETRC_PASS_V2\n"))

	if err := sendReloadSIGHUP(daemon.cmd.Process); err != nil {
		if !errors.Is(err, errSIGHUPUnsupported) {
			t.Fatalf("sendReloadSIGHUP: %v", err)
		}
		mustV1Status(t, client, http.MethodPost, "http://"+daemon.addr+"/kakera/api/v1/config/reload", serverSecret, "", http.StatusOK)
	} else {
		pollUntilE2E(t, 10*time.Second, "daemon SIGHUP config reload log", func() (bool, error) {
			return strings.Count(daemon.Stderr(), `"msg":"config reloaded"`) > reloadCountBefore, nil
		})
	}

	tkCookie2 := mustAddProcTask(t, binPath, cliEnv, "-o", "cookie-v2.bin", fix.srv.URL+"/cookie-v2.bin")
	tkNetrc2 := mustAddProcTask(t, binPath, cliEnv, "-o", "netrc-v2.bin", fix.srv.URL+"/netrc-v2.bin")
	waitV1TaskState(t, client, daemon.addr, serverSecret, tkCookie2.ID, "completed")
	waitV1TaskState(t, client, daemon.addr, serverSecret, tkNetrc2.ID, "completed")
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "cookie-v2.bin"), fix.cookieV2)
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "netrc-v2.bin"), fix.netrcV2)

	// 4. CLI cookies clear 仅清空内存层，文件层完整保留。
	clearOut := mustExecE2ECLI(t, binPath, cliEnv, "cookies", "clear", "--json")
	assertNoSecretLeak(t, "cookies clear --json", clearOut, allSecrets...)
	clearDTO := mustUnmarshalJSON[cli.ClearHTTPCookiesResponse](t, clearOut)
	if clearDTO.Cleared != 1 || clearDTO.Summary.RuntimeCount != 0 || clearDTO.Summary.FileCount != 1 {
		t.Fatalf("unexpected cookies clear response: %+v", clearDTO)
	}
}

func verifyProcCLIMetalinkDASHAndLiveFinish(
	t *testing.T,
	binPath string,
	cliEnv []string,
	client *http.Client,
	daemonAddr, serverSecret string,
	fix *authStreamingProcFixture,
	root, dlDir string,
) {
	t.Helper()

	// 1. CLI add --load-cookies 客户端安全匹配注入下载。
	cliCookieFile := filepath.Join(root, "cli-cookies.txt")
	writeFileAtomicE2E(t, cliCookieFile, []byte("# Netscape HTTP Cookie File\n127.0.0.1\tFALSE\t/\tFALSE\t0\tcli_c\tCLI_COOKIE_SECRET\n"))
	tkCLICookie := mustAddProcTask(t, binPath, cliEnv, "--load-cookies", cliCookieFile, "-o", "cli-cookie.bin", fix.srv.URL+"/cli-cookie.bin")
	waitV1TaskState(t, client, daemonAddr, serverSecret, tkCLICookie.ID, "completed")
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "cli-cookie.bin"), fix.cliCookie)

	// 2. CLI add-metalink 多文件入队与 SHA-256 自动校验。
	metaPath := filepath.Join(root, "bundle.meta4")
	writeFileAtomicE2E(t, metaPath, fix.buildMetalinkV4("cli-meta-1.bin", "cli-meta-2.bin"))
	metaOut := mustExecE2ECLI(t, binPath, cliEnv, "add-metalink", "--json", metaPath)
	metaResp := mustUnmarshalJSON[cli.AddMetalinkResponse](t, metaOut)
	if len(metaResp.Items) != 2 {
		t.Fatalf("add-metalink items = %d, want 2 (%s)", len(metaResp.Items), metaOut)
	}
	for _, it := range metaResp.Items {
		waitV1TaskState(t, client, daemonAddr, serverSecret, it.ID, "completed")
	}
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "cli-meta-1.bin"), fix.meta1)
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "cli-meta-2.bin"), fix.meta2)

	// 3. CLI add 静态 VOD DASH .mpd 入队落盘。
	tkDASH := mustAddProcTask(t, binPath, cliEnv, "-o", "vod-dash.mp4", fix.srv.URL+"/dash/vod.mpd")
	waitV1TaskState(t, client, daemonAddr, serverSecret, tkDASH.ID, "completed")
	wantDASH := append(append(append([]byte(nil), fix.dashInit...), fix.dashSeg1...), fix.dashSeg2...)
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "vod-dash.mp4"), wantDASH)

	// 4. CLI add HLS 直播 + kakera finish <id> 优雅收尾落盘。
	tkLive := mustAddProcTask(t, binPath, cliEnv, "-o", "daemon-live.ts", fix.srv.URL+"/live/stream.m3u8")
	minLiveBytes := int64(len(fix.liveSeg0) + len(fix.liveSeg1) + len(fix.liveSeg2))
	waitProcTaskBytesAtLeast(t, client, daemonAddr, serverSecret, tkLive.ID, minLiveBytes)

	finOut := mustExecE2ECLI(t, binPath, cliEnv, "finish", "--json", tkLive.ID)
	finResp := mustUnmarshalJSON[cli.StatusResponse](t, finOut)
	if finResp.Status != "ok" {
		t.Fatalf("kakera finish --json = %+v, want ok", finResp)
	}
	waitV1TaskState(t, client, daemonAddr, serverSecret, tkLive.ID, "completed")
	wantLive := append(append(append([]byte(nil), fix.liveSeg0...), fix.liveSeg1...), fix.liveSeg2...)
	assertBytesEqualFileE2E(t, filepath.Join(dlDir, "daemon-live.ts"), wantLive)
}

func mustAddProcTask(t *testing.T, binPath string, cliEnv []string, args ...string) cli.TaskDTO {
	t.Helper()
	cmdArgs := append([]string{"add", "--json"}, args...)
	out := mustExecE2ECLI(t, binPath, cliEnv, cmdArgs...)
	return mustUnmarshalJSON[cli.TaskDTO](t, out)
}

func waitProcTaskBytesAtLeast(t *testing.T, client *http.Client, addr, token, taskID string, minBytes int64) {
	t.Helper()
	pollUntilE2E(t, 15*time.Second, fmt.Sprintf("task %s completed_length >= %d", taskID, minBytes), func() (bool, error) {
		body := mustV1Status(t, client, http.MethodGet, "http://"+addr+"/kakera/api/v1/tasks/"+taskID, token, "", http.StatusOK)
		dto := mustUnmarshalJSON[api.TaskDTO](t, body)
		if dto.State == "error" || dto.State == "removed" {
			return false, fmt.Errorf("task %s entered terminal state %q: %s", taskID, dto.State, dto.ErrorMessage)
		}
		return dto.Progress.CompletedLength >= minBytes, nil
	})
}

// TestProcessE2E_HTTPAuthAndStreaming_DirectMode 验证前台直下模式（kakera get）的
// --load-cookies、--netrc-path 与本地 .meta4 Metalink 多文件直下及零临时目录残留。
func TestProcessE2E_HTTPAuthAndStreaming_DirectMode(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	binPath, _ := e2eBinaryPath(t)
	fix := startAuthStreamingProcFixture(t)

	root := t.TempDir()
	isolatedTmp := filepath.Join(root, "direct-tmp")
	directDir := filepath.Join(root, "direct-downloads")
	for _, d := range []string{isolatedTmp, directDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	directEnv := buildCLI23E2EEnv(true, "KAKERA_API_URL=", "TMPDIR="+isolatedTmp)

	// 1. 直下模式 --load-cookies。
	cookiePath := filepath.Join(root, "direct-cookies.txt")
	writeFileAtomicE2E(t, cookiePath, []byte("# Netscape HTTP Cookie File\n127.0.0.1\tFALSE\t/\tFALSE\t0\tcli_c\tCLI_COOKIE_SECRET\n"))
	cOut, cErr := mustExecE2ECLIWithStderr(t, binPath, directEnv,
		"get", "--json", "--load-cookies", cookiePath, "-d", directDir, "-o", "direct-cookie.bin", fix.srv.URL+"/cli-cookie.bin")
	if cErr != "" {
		t.Fatalf("direct get --json --load-cookies emitted stderr: %q", cErr)
	}
	assertNoSecretLeak(t, "direct --load-cookies stdout", cOut, "CLI_COOKIE_SECRET")
	cDTO := mustUnmarshalJSON[cli.TaskDTO](t, cOut)
	if cDTO.State != "completed" {
		t.Fatalf("direct --load-cookies state = %q, want completed", cDTO.State)
	}
	assertBytesEqualFileE2E(t, filepath.Join(directDir, "direct-cookie.bin"), fix.cliCookie)

	// 2. 直下模式 --netrc-path。
	netrcPath := filepath.Join(root, "direct.netrc")
	writeFileAtomicE2E(t, netrcPath, []byte("machine 127.0.0.1 login netrcuser1 password NETRC_PASS_V1\n"))
	nOut, nErr := mustExecE2ECLIWithStderr(t, binPath, directEnv,
		"get", "--json", "--netrc-path", netrcPath, "-d", directDir, "-o", "direct-netrc.bin", fix.srv.URL+"/netrc-v1.bin")
	if nErr != "" {
		t.Fatalf("direct get --json --netrc-path emitted stderr: %q", nErr)
	}
	assertNoSecretLeak(t, "direct --netrc-path stdout", nOut, "NETRC_PASS_V1")
	nDTO := mustUnmarshalJSON[cli.TaskDTO](t, nOut)
	if nDTO.State != "completed" {
		t.Fatalf("direct --netrc-path state = %q, want completed", nDTO.State)
	}
	assertBytesEqualFileE2E(t, filepath.Join(directDir, "direct-netrc.bin"), fix.netrcV1)

	// 3. 直下模式本地 .meta4 Metalink 多文件下载。
	metaPath := filepath.Join(root, "direct.meta4")
	writeFileAtomicE2E(t, metaPath, fix.buildMetalinkV4("direct-m1.bin", "direct-m2.bin"))
	mOut, mErr := mustExecE2ECLIWithStderr(t, binPath, directEnv,
		"get", "--json", "-d", directDir, metaPath)
	if mErr != "" {
		t.Fatalf("direct get --json metalink emitted stderr: %q", mErr)
	}
	var mItems []cli.TaskDTO
	if err := jsonv2.Unmarshal([]byte(mOut), &mItems); err != nil || len(mItems) != 2 {
		t.Fatalf("direct metalink --json = (%+v, err=%v), want 2 items\nraw:\n%s", mItems, err, mOut)
	}
	for _, it := range mItems {
		if it.State != "completed" {
			t.Fatalf("direct metalink item %s state = %q, want completed", it.ID, it.State)
		}
	}
	assertBytesEqualFileE2E(t, filepath.Join(directDir, "direct-m1.bin"), fix.meta1)
	assertBytesEqualFileE2E(t, filepath.Join(directDir, "direct-m2.bin"), fix.meta2)

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}
