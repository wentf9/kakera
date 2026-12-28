package conformance

import (
	"bytes"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/engine/dash"
	"github.com/wentf9/kakera/internal/host/engine/hls"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

// TestHTTPAuth_CookiesLayeredRedirectDowngradeAndSummaryE2E 验证文件层+内存层 Cookie、
// 子域匹配、跨源重定向防泄露、HTTPS->HTTP 降级阻断 Secure Cookie 与摘要 API 零明文泄漏。
func TestHTTPAuth_CookiesLayeredRedirectDowngradeAndSummaryE2E(t *testing.T) {
	defer goleak.VerifyNone(t)

	srvTLS, cliTLS := generateDomainE2ETLS(t, "origin.test", "sub.origin.test", "other.test")
	dns := newStaticLoopbackDNS("origin.test", "sub.origin.test", "other.test")

	payloadMain := makeDeterministicPayload(0x41, 32<<10)
	payloadCross := makeDeterministicPayload(0x42, 16<<10)
	payloadPlain := makeDeterministicPayload(0x43, 16<<10)

	var crossCookieHeader atomic.Value
	var plainCookieHeader atomic.Value

	otherSrv := startDomainTLSServer(t, srvTLS, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossCookieHeader.Store(r.Header.Get("Cookie"))
		http.ServeContent(w, r, "cross.bin", time.Unix(0, 0), bytes.NewReader(payloadCross))
	}))
	defer otherSrv.Close()

	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainCookieHeader.Store(r.Header.Get("Cookie"))
		http.ServeContent(w, r, "plain.bin", time.Unix(0, 0), bytes.NewReader(payloadPlain))
	}))
	defer plainSrv.Close()

	otherPort := serverPort(t, otherSrv)
	plainPort := serverPort(t, plainSrv)

	originMux := http.NewServeMux()
	originMux.HandleFunc("/protected.bin", func(w http.ResponseWriter, r *http.Request) {
		c := r.Header.Get("Cookie")
		if !strings.Contains(c, "file_tok=FILE_VAL") ||
			!strings.Contains(c, "override_k=NEW_RUNTIME_VAL") ||
			strings.Contains(c, "OLD_FILE_VAL") ||
			!strings.Contains(c, "rt_only=RT_SECRET_VAL") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "protected.bin", time.Unix(0, 0), bytes.NewReader(payloadMain))
	})
	originMux.HandleFunc("/redir-cross", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://other.test:"+otherPort+"/cross.bin", http.StatusFound)
	})
	originMux.HandleFunc("/redir-downgrade", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://origin.test:"+plainPort+"/plain.bin", http.StatusFound)
	})
	originSrv := startDomainTLSServer(t, srvTLS, originMux)
	defer originSrv.Close()
	originPort := serverPort(t, originSrv)

	env := newAuthStreamingE2EEnv(t, authStreamingEnvConfig{
		dns:         dns,
		clientTLS:   cliTLS,
		secretToken: testRPCSecret,
	})
	defer env.close()

	// 1. 加载 Netscape #HttpOnly_ 文件层 Cookie。
	netscapeText := strings.Join([]string{
		"# Netscape HTTP Cookie File",
		"#HttpOnly_.origin.test\tTRUE\t/\tTRUE\t0\tfile_tok\tFILE_VAL",
		".origin.test\tTRUE\t/\tTRUE\t0\toverride_k\tOLD_FILE_VAL",
		".origin.test\tTRUE\t/\tFALSE\t0\tplain_k\tPLAIN_VAL",
	}, "\n")
	fileCookies, err := httpauth.ParseCookies([]byte(netscapeText))
	if err != nil {
		t.Fatalf("ParseCookies(netscape): %v", err)
	}
	if err := env.cookieStore.ReplaceFileCookies(fileCookies); err != nil {
		t.Fatalf("ReplaceFileCookies: %v", err)
	}

	// 2. 经 API v1 在线导入 JSON 内存层 Cookie 覆盖 override_k 并新增 rt_only。
	jsonCookies := `[
		{"domain":".origin.test","path":"/","secure":true,"httpOnly":true,"name":"override_k","value":"NEW_RUNTIME_VAL"},
		{"domain":".origin.test","path":"/","secure":true,"httpOnly":false,"name":"rt_only","value":"RT_SECRET_VAL"}
	]`
	code, impRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/http/cookies/import", api.ImportHTTPCookiesRequest{
		Content: jsonCookies,
		Mode:    "merge",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /kakera/api/v1/http/cookies/import = %d (%s)", code, string(impRaw))
	}
	code, sumRaw := env.apiJSON(http.MethodGet, "/kakera/api/v1/http/cookies", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/http/cookies = %d (%s)", code, string(sumRaw))
	}
	for _, secret := range []string{"FILE_VAL", "OLD_FILE_VAL", "NEW_RUNTIME_VAL", "RT_SECRET_VAL", "PLAIN_VAL"} {
		if strings.Contains(string(sumRaw), secret) || strings.Contains(string(impRaw), secret) {
			t.Fatalf("HTTP cookies API leaked plaintext secret %q", secret)
		}
	}
	sumDTO := mustDecodeJSONInto[api.CookieStoreSummaryDTO](t, sumRaw)
	if sumDTO.FileCount != 3 || sumDTO.RuntimeCount != 2 || sumDTO.TotalCount != 5 {
		t.Fatalf("unexpected cookie summary counts: %+v", sumDTO)
	}

	// 3. 文件层 + 内存层覆盖 + 子域匹配全栈下载。
	code, addRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{"https://sub.origin.test:" + originPort + "/protected.bin"},
		"options": map[string]any{"out": "protected.bin"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add protected task = %d (%s)", code, string(addRaw))
	}
	tk1 := mustDecodeJSONInto[api.TaskDTO](t, addRaw)
	env.waitTaskState(tk1.ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("protected.bin", payloadMain)

	// 4. 跨源重定向不泄露首跳 Cookie。
	code, addCross := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{"https://origin.test:" + originPort + "/redir-cross"},
		"options": map[string]any{"out": "cross.bin"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add cross task = %d (%s)", code, string(addCross))
	}
	tkCross := mustDecodeJSONInto[api.TaskDTO](t, addCross)
	env.waitTaskState(tkCross.ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("cross.bin", payloadCross)
	if got, _ := crossCookieHeader.Load().(string); got != "" {
		t.Fatalf("cross-origin redirect leaked Cookie header: %q", got)
	}

	// 5. HTTPS->HTTP 降级不发 Secure Cookie（仅保留非 Secure Cookie）。
	code, addPlain := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{"https://origin.test:" + originPort + "/redir-downgrade"},
		"options": map[string]any{"out": "plain.bin"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add downgrade task = %d (%s)", code, string(addPlain))
	}
	tkPlain := mustDecodeJSONInto[api.TaskDTO](t, addPlain)
	env.waitTaskState(tkPlain.ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("plain.bin", payloadPlain)
	gotPlainCookie, _ := plainCookieHeader.Load().(string)
	if strings.Contains(gotPlainCookie, "file_tok") || strings.Contains(gotPlainCookie, "override_k") || strings.Contains(gotPlainCookie, "rt_only") {
		t.Fatalf("HTTPS->HTTP downgrade leaked Secure cookie: %q", gotPlainCookie)
	}
	if !strings.Contains(gotPlainCookie, "plain_k=PLAIN_VAL") {
		t.Fatalf("HTTPS->HTTP downgrade missing non-Secure cookie: %q", gotPlainCookie)
	}
}

// TestHTTPAuth_NetrcHTTPWebDAVAndFTPE2E 验证 .netrc 在 HTTP（含跨源禁用 default）、WebDAV 与 FTP 的全栈认证下载。
func TestHTTPAuth_NetrcHTTPWebDAVAndFTPE2E(t *testing.T) {
	defer goleak.VerifyNone(t)

	srvTLS, cliTLS := generateDomainE2ETLS(t, "origin.test", "other.test")
	dns := newStaticLoopbackDNS("origin.test", "other.test")

	httpPayload := makeDeterministicPayload(0x51, 24<<10)
	crossPayload := makeDeterministicPayload(0x52, 12<<10)
	davPayload := makeDeterministicPayload(0x53, 20<<10)
	ftpPayload := makeDeterministicPayload(0x54, 18<<10)

	var crossAuthHeader atomic.Value
	otherSrv := startDomainTLSServer(t, srvTLS, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossAuthHeader.Store(r.Header.Get("Authorization"))
		http.ServeContent(w, r, "other.bin", time.Unix(0, 0), bytes.NewReader(crossPayload))
	}))
	defer otherSrv.Close()
	otherPort := serverPort(t, otherSrv)

	originMux := http.NewServeMux()
	originMux.HandleFunc("/secret.bin", func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "httpuser" || p != "httppass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "secret.bin", time.Unix(0, 0), bytes.NewReader(httpPayload))
	})
	originMux.HandleFunc("/redir-other", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://other.test:"+otherPort+"/other.bin", http.StatusFound)
	})
	originSrv := startDomainTLSServer(t, srvTLS, originMux)
	defer originSrv.Close()
	originPort := serverPort(t, originSrv)

	davSrv := startExtE2EWebDAVServer(t, "extuser", "extpass", map[string][]byte{
		"/docs/dav.bin": davPayload,
	})
	defer davSrv.Close()

	ftpSrv := startExtE2EFTPServer(t, "extuser", "extpass", map[string][]byte{
		"/pub/ftp.bin": ftpPayload,
	}, nil)
	defer ftpSrv.Close()

	env := newAuthStreamingE2EEnv(t, authStreamingEnvConfig{
		dns:         dns,
		clientTLS:   cliTLS,
		enableExt:   true,
		secretToken: testRPCSecret,
	})
	defer env.close()

	netrcData := strings.Join([]string{
		"machine origin.test login httpuser password httppass",
		"machine 127.0.0.1 login extuser password extpass",
		"default login defuser password defpass",
	}, "\n")
	entries, err := httpauth.ParseNetrc([]byte(netrcData))
	if err != nil {
		t.Fatalf("ParseNetrc: %v", err)
	}
	if err := env.netrcStore.Replace(entries); err != nil {
		t.Fatalf("netrcStore.Replace: %v", err)
	}

	// 1. HTTP 精确 machine 认证。
	code, raw1 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{"https://origin.test:" + originPort + "/secret.bin"},
		"options": map[string]any{"out": "http-netrc.bin"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add http netrc = %d (%s)", code, string(raw1))
	}
	env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw1).ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("http-netrc.bin", httpPayload)

	// 2. HTTP 跨源重定向禁止发送首跳凭证与 .netrc default。
	code, raw2 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{"https://origin.test:" + originPort + "/redir-other"},
		"options": map[string]any{"out": "http-cross-netrc.bin"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add http cross netrc = %d (%s)", code, string(raw2))
	}
	env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw2).ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("http-cross-netrc.bin", crossPayload)
	if gotAuth, _ := crossAuthHeader.Load().(string); gotAuth != "" {
		t.Fatalf("cross-origin redirect leaked Authorization header (default netrc must be blocked): %q", gotAuth)
	}

	// 3. WebDAV 通过 .netrc 回退认证。
	code, raw3 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{davSrv.WebDAVURL("/docs/dav.bin")},
		"options": map[string]any{"out": "dav-netrc.bin"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add webdav netrc = %d (%s)", code, string(raw3))
	}
	env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw3).ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("dav-netrc.bin", davPayload)

	// 4. FTP 通过 .netrc 回退认证。
	code, raw4 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{"ftp://" + ftpSrv.Addr() + "/pub/ftp.bin"},
		"options": map[string]any{"out": "ftp-netrc.bin"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add ftp netrc = %d (%s)", code, string(raw4))
	}
	env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw4).ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("ftp-netrc.bin", ftpPayload)
}

// TestMetalink_V4V3RPCAndAPIChecksumAndSecurityE2E 验证 Metalink v4/v3 通过 aria2.addMetalink
// 与 POST /kakera/api/v1/tasks/metalink 多镜像窃取、自动 SHA-256 校验（成功/失败）及 XXE/路径穿越安全拒绝。
func TestMetalink_V4V3RPCAndAPIChecksumAndSecurityE2E(t *testing.T) {
	defer goleak.VerifyNone(t)

	fileA := makeDeterministicPayload(0x61, 256<<10)
	fileB := makeDeterministicPayload(0x62, 64<<10)
	fileV3 := makeDeterministicPayload(0x63, 48<<10)

	mirror1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.bin":
			http.ServeContent(w, r, "a.bin", time.Unix(0, 0), bytes.NewReader(fileA))
		case "/b.bin":
			http.ServeContent(w, r, "b.bin", time.Unix(0, 0), bytes.NewReader(fileB))
		case "/v3.bin":
			http.ServeContent(w, r, "v3.bin", time.Unix(0, 0), bytes.NewReader(fileV3))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mirror1.Close()

	var mirror2BHits atomic.Int32
	mirror2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.bin":
			http.ServeContent(w, r, "a.bin", time.Unix(0, 0), bytes.NewReader(fileA))
		case "/b.bin":
			// 首选镜像故障（503），验证多镜像自动回退到备用镜像完成并过 SHA-256。
			mirror2BHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/v3.bin":
			http.ServeContent(w, r, "v3.bin", time.Unix(0, 0), bytes.NewReader(fileV3))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mirror2.Close()

	env := newAuthStreamingE2EEnv(t, authStreamingEnvConfig{secretToken: testRPCSecret})
	defer env.close()

	// 1. Metalink v4 经 aria2.addMetalink 拆单 + 多镜像并发窃取/故障回退 + SHA-256 自动校验。
	metaV4 := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="meta-a.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="2">%s/a.bin</url>
    <url priority="1">%s/a.bin</url>
  </file>
  <file name="meta-b.bin">
    <size>%d</size>
    <hash type="sha-256">%s</hash>
    <url priority="1">%s/b.bin</url>
    <url priority="2">%s/b.bin</url>
  </file>
</metalink>`, len(fileA), sha256Hex(fileA), mirror2.URL, mirror1.URL, len(fileB), sha256Hex(fileB), mirror2.URL, mirror1.URL)

	rpcResp := env.postRPC("aria2.addMetalink", base64.StdEncoding.EncodeToString([]byte(metaV4)), map[string]any{"split": "4"})
	if rpcResp.Error != nil {
		t.Fatalf("aria2.addMetalink RPC error: %+v", rpcResp.Error)
	}
	var gids []string
	if err := jsonv2.Unmarshal(rpcResp.Result, &gids); err != nil || len(gids) != 2 {
		t.Fatalf("aria2.addMetalink gids = %v (err=%v), want 2", gids, err)
	}
	for _, gid := range gids {
		env.waitTaskState(gid, task.StateCompleted.String(), testPollTimeout)
	}
	if mirror2BHits.Load() == 0 {
		t.Fatalf("expected priority=1 mirror2 to be tried before failover on meta-b.bin")
	}
	env.assertFileBytesEqual("meta-a.bin", fileA)
	env.assertFileBytesEqual("meta-b.bin", fileB)

	// 2. Metalink v3 经 POST /kakera/api/v1/tasks/metalink（preference 倒序 + sha256 规范化）。
	metaV3 := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink version="3.0" xmlns="http://www.metalinker.org/">
  <files>
    <file name="meta-v3.bin">
      <size>%d</size>
      <verification><hash type="sha256">%s</hash></verification>
      <resources>
        <url type="http" preference="50">%s/v3.bin</url>
        <url type="http" preference="100">%s/v3.bin</url>
      </resources>
    </file>
  </files>
</metalink>`, len(fileV3), sha256Hex(fileV3), mirror2.URL, mirror1.URL)

	code, v3Raw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/metalink", map[string]any{
		"metalink_base64": base64.StdEncoding.EncodeToString([]byte(metaV3)),
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks/metalink v3 = %d (%s)", code, string(v3Raw))
	}
	v3Resp := mustDecodeJSONInto[api.AddMetalinkResponse](t, v3Raw)
	if len(v3Resp.Items) != 1 {
		t.Fatalf("v3 items len = %d, want 1", len(v3Resp.Items))
	}
	env.waitTaskState(v3Resp.Items[0].ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("meta-v3.bin", fileV3)

	// 3. 校验失败应自动进入 StateError。
	badHashV4 := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="bad-hash.bin">
    <hash type="sha-256">%s</hash>
    <url priority="1">%s/b.bin</url>
  </file>
</metalink>`, strings.Repeat("0", 64), mirror1.URL)
	code, badRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/metalink", map[string]any{
		"metalink_base64": base64.StdEncoding.EncodeToString([]byte(badHashV4)),
	})
	if code != http.StatusCreated {
		t.Fatalf("add bad-hash metalink = %d (%s)", code, string(badRaw))
	}
	badItem := mustDecodeJSONInto[api.AddMetalinkResponse](t, badRaw).Items[0]
	env.waitTaskState(badItem.ID, task.StateError.String(), testPollTimeout)

	// 4. XXE 与路径穿越必须 fail-closed 拒收。
	xxe := `<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY x "boom">]><metalink xmlns="urn:ietf:params:xml:ns:metalink"></metalink>`
	code, _ = env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/metalink", map[string]any{
		"metalink_base64": base64.StdEncoding.EncodeToString([]byte(xxe)),
	})
	if code < 400 || code >= 500 {
		t.Fatalf("XXE metalink HTTP %d, want 4xx", code)
	}
	traversal := fmt.Sprintf(`<?xml version="1.0"?><metalink xmlns="urn:ietf:params:xml:ns:metalink"><file name="../escape.bin"><url>%s/b.bin</url></file></metalink>`, mirror1.URL)
	code, _ = env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/metalink", map[string]any{
		"metalink_base64": base64.StdEncoding.EncodeToString([]byte(traversal)),
	})
	if code < 400 || code >= 500 {
		t.Fatalf("path traversal metalink HTTP %d, want 4xx", code)
	}
}

// TestHLS_MultiTrackWebVTTSelectFileAndChecksumE2E 验证 HLS #EXT-X-MEDIA 多轨（视频+AES-128音轨+WebVTT字幕）
// 经 core/engine + Finalizer 多文件落盘、select-file 过滤与多轨 Checksum fail-closed 拒绝。
func TestHLS_MultiTrackWebVTTSelectFileAndChecksumE2E(t *testing.T) {
	defer goleak.VerifyNone(t)

	vidInit := makeDeterministicPayload(0x71, 256)
	vidSeg0 := makeDeterministicPayload(0x72, 2048)
	vidSeg1 := makeDeterministicPayload(0x73, 2048)
	wantVideo := append(append(append([]byte(nil), vidInit...), vidSeg0...), vidSeg1...)

	audKey := []byte("0123456789abcdef")
	audPlain0 := makeDeterministicPayload(0x74, 1024)
	audPlain1 := makeDeterministicPayload(0x75, 1024)
	audEnc0 := encryptE2EAES128CBC(t, audPlain0, audKey, 10)
	audEnc1 := encryptE2EAES128CBC(t, audPlain1, audKey, 11)
	wantAudio := append(append([]byte(nil), audPlain0...), audPlain1...)

	vtt0 := "\xef\xbb\xbfWEBVTT\nX-TIMESTAMP-MAP=MPEGTS:90000,LOCAL:00:00:00.000\n\nSTYLE\n::cue { color: white; }\n\n00:00:00.000 --> 00:00:02.000\nHello\n\n00:00:02.000 --> 00:00:04.000\nDupLine\n"
	vtt1 := "WEBVTT\n\n00:00:02.000 --> 00:00:04.000\nDupLine\n\n00:00:04.000 --> 00:00:06.000\nWorld\n"
	wantSub := "WEBVTT\n\nSTYLE\n::cue { color: white; }\n\n00:00:00.000 --> 00:00:02.000\nHello\n\n00:00:02.000 --> 00:00:04.000\nDupLine\n\n00:00:04.000 --> 00:00:06.000\nWorld\n\n"

	var audioHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/hls/show.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:7",
			`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="aud/a.m3u8"`,
			`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="sub",NAME="Chinese",LANGUAGE="zh-CN",DEFAULT=YES,AUTOSELECT=YES,URI="sub/s.m3u8"`,
			`#EXT-X-STREAM-INF:BANDWIDTH=4000000,AUDIO="aud",SUBTITLES="sub"`,
			"vid/v.m3u8",
		}, "\n"))
	})
	mux.HandleFunc("/hls/vid/v.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nv0.m4s\n#EXTINF:6.0,\nv1.m4s\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/hls/vid/init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vidInit) })
	mux.HandleFunc("/hls/vid/v0.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vidSeg0) })
	mux.HandleFunc("/hls/vid/v1.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vidSeg1) })
	mux.HandleFunc("/hls/aud/a.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.bin\"\n#EXTINF:6.0,\na0.m4s\n#EXTINF:6.0,\na1.m4s\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/hls/aud/k.bin", func(w http.ResponseWriter, _ *http.Request) { audioHits.Add(1); _, _ = w.Write(audKey) })
	mux.HandleFunc("/hls/aud/a0.m4s", func(w http.ResponseWriter, _ *http.Request) { audioHits.Add(1); _, _ = w.Write(audEnc0) })
	mux.HandleFunc("/hls/aud/a1.m4s", func(w http.ResponseWriter, _ *http.Request) { audioHits.Add(1); _, _ = w.Write(audEnc1) })
	mux.HandleFunc("/hls/sub/s.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nc0.vtt\n#EXTINF:4.0,\nc1.vtt\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/hls/sub/c0.vtt", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, vtt0) })
	mux.HandleFunc("/hls/sub/c1.vtt", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, vtt1) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := newAuthStreamingE2EEnv(t, authStreamingEnvConfig{
		enableHLS:   true,
		secretToken: testRPCSecret,
	})
	defer env.close()

	// 1. 全量多轨下载经 Finalizer 原子交付到 TargetDir。
	code, raw1 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris": []string{srv.URL + "/hls/show.m3u8"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add hls multi-track = %d (%s)", code, string(raw1))
	}
	tk1 := env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw1).ID, task.StateCompleted.String(), testPollTimeout)
	if len(tk1.Files) != 3 {
		t.Fatalf("expected 3 resolved HLS files, got %+v", tk1.Files)
	}
	env.assertFileBytesEqual("show/video.mp4", wantVideo)
	env.assertFileBytesEqual("show/audio-en.m4a", wantAudio)
	env.assertFileBytesEqual("show/sub-zh-CN.vtt", []byte(wantSub))

	// 2. 0-based select_file="0,2" 过滤音轨（0=video, 1=audio, 2=subtitles）。
	audioHits.Store(0)
	code, raw2 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris": []string{srv.URL + "/hls/show.m3u8?sel=1"},
		"options": map[string]any{
			"out":         "show-sel",
			"select_file": "0,2",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("add hls select-file = %d (%s)", code, string(raw2))
	}
	env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw2).ID, task.StateCompleted.String(), testPollTimeout)
	if audioHits.Load() != 0 {
		t.Fatalf("unselected audio track fetched %d times, want 0", audioHits.Load())
	}
	env.assertFileBytesEqual("show-sel/video.mp4", wantVideo)
	env.assertFileBytesEqual("show-sel/sub-zh-CN.vtt", []byte(wantSub))
	env.assertFileNotExists("show-sel/audio-en.m4a")

	// 3. 多轨携带 checksum 必须 fail-closed 失败。
	code, raw3 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris": []string{srv.URL + "/hls/show.m3u8?cs=1"},
		"options": map[string]any{
			"out":      "show-cs",
			"checksum": "sha-256=" + strings.Repeat("a", 64),
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("add hls checksum = %d (%s)", code, string(raw3))
	}
	env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw3).ID, task.StateError.String(), testPollTimeout)
}

// TestHLS_LiveSlidingWindowFinishLimitsAndResumeE2E 验证 HLS 直播滑动窗口推进、乱序有序写入、
// POST /kakera/api/v1/tasks/{id}/finish 优雅交付、LiveMaxBytes 上限交付与暂停后 Continue 续录。
func TestHLS_LiveSlidingWindowFinishLimitsAndResumeE2E(t *testing.T) {
	defer goleak.VerifyNone(t)

	s0 := makeDeterministicPayload(0x81, 2048)
	s1 := makeDeterministicPayload(0x82, 2048)
	s2 := makeDeterministicPayload(0x83, 2048)
	s3 := makeDeterministicPayload(0x84, 2048)

	var finishPoll atomic.Int32
	var finS1Hits atomic.Int32
	s1Served := make(chan struct{})
	var s1Once sync.Once
	var resumePhase atomic.Int32
	resumePhase.Store(1)
	var resumeS0Hits atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/live/fin.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		if finishPoll.Add(1) == 1 {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\ns0.ts\n#EXTINF:1.0,\ns1.ts\n")
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:1.0,\ns1.ts\n#EXTINF:1.0,\ns2.ts\n")
	})
	mux.HandleFunc("/live/s0.ts", func(w http.ResponseWriter, r *http.Request) {
		// 故意等待 s1 先到达，制造乱序抓取验证有序落盘。
		select {
		case <-s1Served:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(s0)
	})
	mux.HandleFunc("/live/s1.ts", func(w http.ResponseWriter, _ *http.Request) {
		finS1Hits.Add(1)
		_, _ = w.Write(s1)
		s1Once.Do(func() { close(s1Served) })
	})
	mux.HandleFunc("/live/s2.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(s2) })
	mux.HandleFunc("/live/s3.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(s3) })

	mux.HandleFunc("/live/limit.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\ns2.ts\n#EXTINF:1.0,\ns3.ts\n")
	})
	mux.HandleFunc("/live/resume.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		if resumePhase.Load() == 1 {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nr0.ts\n#EXTINF:1.0,\nr1.ts\n")
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nr0.ts\n#EXTINF:1.0,\nr1.ts\n#EXTINF:1.0,\nr2.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/live/r0.ts", func(w http.ResponseWriter, _ *http.Request) { resumeS0Hits.Add(1); _, _ = w.Write(s0) })
	mux.HandleFunc("/live/r1.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(s1) })
	mux.HandleFunc("/live/r2.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(s2) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := newAuthStreamingE2EEnv(t, authStreamingEnvConfig{
		enableHLS:   true,
		secretToken: testRPCSecret,
	})
	defer env.close()

	// 1. 滑动窗口推进 + 重叠分片去重 + 乱序有序写入 + POST /kakera/api/v1/tasks/{id}/finish 优雅交付。
	code, raw1 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{srv.URL + "/live/fin.m3u8"},
		"options": map[string]any{"out": "live-finish.ts", "split": 4},
	})
	if code != http.StatusCreated {
		t.Fatalf("add live finish = %d (%s)", code, string(raw1))
	}
	id1 := mustDecodeJSONInto[api.TaskDTO](t, raw1).ID
	// 等待滑动窗口推进至第 2 轮并落盘 s0 + s1 + s2。
	env.waitCompletedBytesAtLeast(id1, int64(len(s0)+len(s1)+len(s2)), testPollTimeout)

	finCode, finRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/"+id1+"/finish", nil)
	if finCode != http.StatusOK {
		t.Fatalf("POST /kakera/api/v1/tasks/%s/finish = %d (%s)", id1, finCode, string(finRaw))
	}
	env.waitTaskState(id1, task.StateCompleted.String(), testPollTimeout)
	if finS1Hits.Load() != 1 {
		t.Fatalf("overlapping window segment s1 fetched %d times, want 1", finS1Hits.Load())
	}
	env.assertFileBytesEqual("live-finish.ts", append(append(append([]byte(nil), s0...), s1...), s2...))
	// 已完成任务再次调用 /finish 必须返回 409 Conflict。
	againCode, _ := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/"+id1+"/finish", nil)
	if againCode != http.StatusConflict {
		t.Fatalf("finish on completed task = %d, want 409", againCode)
	}

	// 2. LiveMaxBytes 限额优雅交付。
	limitPolicy := hls.DefaultStreamingPolicy()
	limitPolicy.LiveMaxBytes = int64(len(s2))
	if err := env.hlsEng.SetStreamingPolicy(limitPolicy); err != nil {
		t.Fatalf("SetStreamingPolicy: %v", err)
	}
	code, raw2 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{srv.URL + "/live/limit.m3u8"},
		"options": map[string]any{"out": "live-limit.ts", "split": 1},
	})
	if code != http.StatusCreated {
		t.Fatalf("add live limit = %d (%s)", code, string(raw2))
	}
	env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, raw2).ID, task.StateCompleted.String(), testPollTimeout)
	env.assertFileBytesEqual("live-limit.ts", s2)

	// 3. 恢复默认策略后验证暂停 + Continue 续录不重下旧分片。
	if err := env.hlsEng.SetStreamingPolicy(hls.DefaultStreamingPolicy()); err != nil {
		t.Fatalf("SetStreamingPolicy reset: %v", err)
	}
	code, raw3 := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris":    []string{srv.URL + "/live/resume.m3u8"},
		"options": map[string]any{"out": "live-resume.ts", "continue": true},
	})
	if code != http.StatusCreated {
		t.Fatalf("add live resume = %d (%s)", code, string(raw3))
	}
	id3 := mustDecodeJSONInto[api.TaskDTO](t, raw3).ID
	env.waitCompletedBytesAtLeast(id3, int64(len(s0)+len(s1)), testPollTimeout)

	pCode, pRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/"+id3+"/pause", nil)
	if pCode != http.StatusOK {
		t.Fatalf("pause live = %d (%s)", pCode, string(pRaw))
	}
	env.waitTaskState(id3, task.StatePaused.String(), testPollTimeout)

	resumePhase.Store(2)
	rCode, rRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/"+id3+"/resume", nil)
	if rCode != http.StatusOK {
		t.Fatalf("resume live = %d (%s)", rCode, string(rRaw))
	}
	env.waitTaskState(id3, task.StateCompleted.String(), testPollTimeout)
	if resumeS0Hits.Load() != 1 {
		t.Fatalf("resumed live task re-fetched r0.ts %d times, want 1", resumeS0Hits.Load())
	}
	env.assertFileBytesEqual("live-resume.ts", append(append(append([]byte(nil), s0...), s1...), s2...))
}

// TestDASH_StaticVODMultiTrackAndFailClosedE2E 验证静态 VOD MPEG-DASH 全三种寻址模式
// （SegmentTemplate $Number$/SegmentTimeline、SegmentList、SegmentBase）、多轨道交付及 DRM/dynamic fail-closed 拒收。
func TestDASH_StaticVODMultiTrackAndFailClosedE2E(t *testing.T) {
	defer goleak.VerifyNone(t)

	vInit := makeDeterministicPayload(0x91, 128)
	vSeg1 := makeDeterministicPayload(0x92, 1024)
	vSeg2 := makeDeterministicPayload(0x93, 1024)
	aInit := makeDeterministicPayload(0x94, 96)
	aSeg1 := makeDeterministicPayload(0x95, 512)
	aSeg2 := makeDeterministicPayload(0x96, 512)
	vtt1 := "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nDASH Sub 1\n"
	vtt2 := "WEBVTT\n\n00:00:02.000 --> 00:00:04.000\nDASH Sub 2\n"

	listBlob := makeDeterministicPayload(0x97, 3000)
	baseBlob := makeDeterministicPayload(0x98, 4096)

	mux := http.NewServeMux()
	// 1. SegmentTemplate ($Number$) + 多轨道（视频+音轨+WebVTT字幕）。
	mux.HandleFunc("/dash/multi.mpd", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate initialization="v-init.mp4" media="v-$Number$.m4s" startNumber="1" duration="2" timescale="1"/>
      <Representation id="v1" bandwidth="3000000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" lang="en">
      <SegmentTemplate initialization="a-init.mp4" media="a-$Number$.m4s" startNumber="1" duration="2" timescale="1"/>
      <Representation id="a1" bandwidth="128000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="text/vtt" lang="zh-CN">
      <SegmentTemplate media="sub-$Number$.vtt" startNumber="1" duration="2" timescale="1"/>
      <Representation id="s1" bandwidth="1000"/>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/dash/v-init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vInit) })
	mux.HandleFunc("/dash/v-1.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vSeg1) })
	mux.HandleFunc("/dash/v-2.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vSeg2) })
	mux.HandleFunc("/dash/a-init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(aInit) })
	mux.HandleFunc("/dash/a-1.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(aSeg1) })
	mux.HandleFunc("/dash/a-2.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(aSeg2) })
	mux.HandleFunc("/dash/sub-1.vtt", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, vtt1) })
	mux.HandleFunc("/dash/sub-2.vtt", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, vtt2) })

	// 2. SegmentTemplate + SegmentTimeline ($Time$)。
	mux.HandleFunc("/dash/timeline.mpd", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate initialization="v-init.mp4" media="tl-$Time$.m4s" timescale="1000">
        <SegmentTimeline><S t="0" d="2000" r="1"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v1" bandwidth="2000000"/>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/dash/tl-0.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vSeg1) })
	mux.HandleFunc("/dash/tl-2000.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(vSeg2) })

	// 3. SegmentList 含 Initialization + mediaRange。
	mux.HandleFunc("/dash/list.mpd", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v1" bandwidth="1500000">
        <SegmentList duration="2">
          <Initialization sourceURL="list.mp4" range="0-999"/>
          <SegmentURL media="list.mp4" mediaRange="1000-1999"/>
          <SegmentURL media="list.mp4" mediaRange="2000-2999"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/dash/list.mp4", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "list.mp4", time.Unix(0, 0), bytes.NewReader(listBlob))
	})

	// 4. SegmentBase 单文件直下。
	mux.HandleFunc("/dash/base.mpd", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v1" bandwidth="1500000">
        <BaseURL>base.mp4</BaseURL>
        <SegmentBase indexRange="0-511"><Initialization range="0-255"/></SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/dash/base.mp4", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "base.mp4", time.Unix(0, 0), bytes.NewReader(baseBlob))
	})

	// 5. DRM <ContentProtection> 与 type="dynamic" 均须 fail-closed 拒收。
	mux.HandleFunc("/dash/drm.mpd", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>
      <Representation id="v1" bandwidth="1500000"><BaseURL>base.mp4</BaseURL><SegmentBase/></Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/dash/dynamic.mpd", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="dynamic"><Period><AdaptationSet mimeType="video/mp4"><Representation id="v1" bandwidth="1000"><BaseURL>base.mp4</BaseURL><SegmentBase/></Representation></AdaptationSet></Period></MPD>`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := newAuthStreamingE2EEnv(t, authStreamingEnvConfig{
		enableDASH:  true,
		dashPolicy:  dash.DefaultStreamingPolicy(),
		secretToken: testRPCSecret,
	})
	defer env.close()

	// 验证多轨 SegmentTemplate。
	code, rawMulti := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
		"uris": []string{srv.URL + "/dash/multi.mpd"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add dash multi = %d (%s)", code, string(rawMulti))
	}
	tkMulti := env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, rawMulti).ID, task.StateCompleted.String(), testPollTimeout)
	if tkMulti.Protocol != task.ProtocolDASH.String() || len(tkMulti.Files) != 3 {
		t.Fatalf("unexpected dash multi task: proto=%q files=%+v", tkMulti.Protocol, tkMulti.Files)
	}
	env.assertFileBytesEqual("multi/video.mp4", append(append(append([]byte(nil), vInit...), vSeg1...), vSeg2...))
	env.assertFileBytesEqual("multi/audio-en.m4a", append(append(append([]byte(nil), aInit...), aSeg1...), aSeg2...))
	env.assertFileBytesEqual("multi/sub-zh-CN.vtt", []byte("WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nDASH Sub 1\n\n00:00:02.000 --> 00:00:04.000\nDASH Sub 2\n\n"))

	// 验证 SegmentTimeline、SegmentList、SegmentBase 三种单轨模式。
	for _, tc := range []struct {
		uri  string
		out  string
		want []byte
	}{
		{srv.URL + "/dash/timeline.mpd", "tl.mp4", append(append(append([]byte(nil), vInit...), vSeg1...), vSeg2...)},
		{srv.URL + "/dash/list.mpd", "list-out.mp4", listBlob},
		{"dash+" + srv.URL + "/dash/base.mpd", "base-out.mp4", baseBlob},
	} {
		c, r := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
			"uris":    []string{tc.uri},
			"options": map[string]any{"out": tc.out},
		})
		if c != http.StatusCreated {
			t.Fatalf("add dash %s = %d (%s)", tc.uri, c, string(r))
		}
		env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, r).ID, task.StateCompleted.String(), testPollTimeout)
		env.assertFileBytesEqual(tc.out, tc.want)
	}

	// 验证 DRM 与 dynamic MPD 均 fail-closed 失败转 StateError。
	for _, badPath := range []string{"/dash/drm.mpd", "/dash/dynamic.mpd"} {
		c, r := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", map[string]any{
			"uris": []string{srv.URL + badPath},
		})
		if c != http.StatusCreated {
			t.Fatalf("add bad dash %s = %d (%s)", badPath, c, string(r))
		}
		env.waitTaskState(mustDecodeJSONInto[api.TaskDTO](t, r).ID, task.StateError.String(), testPollTimeout)
	}
}
