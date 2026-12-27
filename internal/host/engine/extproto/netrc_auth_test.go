package extproto

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

func mustExtNetrcStore(t *testing.T, raw string) *httpauth.NetrcStore {
	t.Helper()
	store := httpauth.NewNetrcStore()
	if raw == "" {
		return store
	}
	entries, err := httpauth.ParseNetrc([]byte(raw))
	if err != nil {
		t.Fatalf("ParseNetrc: %v", err)
	}
	if err := store.Replace(entries); err != nil {
		t.Fatalf("NetrcStore.Replace: %v", err)
	}
	return store
}

func basicAuthToken(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func runSingleExtDownload(t *testing.T, eng ports.ProtocolEngine, proto task.Protocol, uri string) ([32]byte, int64) {
	t.Helper()
	base, dir := newTestInfra(t)
	tk := makeExtTask(t, proto, dir, uri)
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("eng.Start(%s): %v", uri, err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	return readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
}

func runSingleExtExpectError(t *testing.T, eng ports.ProtocolEngine, proto task.Protocol, uri string) error {
	t.Helper()
	_, dir := newTestInfra(t)
	tk := makeExtTask(t, proto, dir, uri)
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, defaultTestOpts(), cb)
	if err != nil {
		return err
	}
	_, runErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	return runErr
}

func TestWebDAVEngine_NetrcPriorityAndHotReload(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(2048, 0x31)
	wantHash := sha256.Sum256(payload)

	var mu sync.Mutex
	var lastAuth string
	requiredAuth := basicAuthToken("netrc-u", "netrc-p")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastAuth = r.Header.Get("Authorization")
		reqWant := requiredAuth
		mu.Unlock()
		if reqWant != "" && r.Header.Get("Authorization") != reqWant {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", "2048")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	base, _ := newTestInfra(t)
	davURL := "webdav://" + strings.TrimPrefix(srv.URL, "http://") + "/report.bin"

	// 1. 初始无认证失败，随后热注入 NetrcStore 立刻生效。
	eng, err := NewWebDAVEngine(WebDAVConfig{BaseConfig: base})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	if err := runSingleExtExpectError(t, eng, task.ProtocolWebDAV, davURL); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("无凭证时期望 ErrAuthFailed，实际 %v", err)
	}
	netrc := mustExtNetrcStore(t, "machine 127.0.0.1 login netrc-u password netrc-p\n")
	eng.SetNetrcStore(netrc)
	gotHash, gotSize := runSingleExtDownload(t, eng, task.ProtocolWebDAV, davURL)
	if gotHash != wantHash || gotSize != int64(len(payload)) {
		t.Fatalf("Netrc 下载内容校验失败: size=%d", gotSize)
	}

	// 2. 无 Config 且无 Netrc 时不发送 Authorization。
	mu.Lock()
	requiredAuth = ""
	mu.Unlock()
	eng.SetNetrcStore(nil)
	_, _ = runSingleExtDownload(t, eng, task.ProtocolWebDAV, davURL)
	mu.Lock()
	gotNoAuth := lastAuth
	mu.Unlock()
	if gotNoAuth != "" {
		t.Fatalf("清空 Netrc 后不应发送 Authorization，实际 %q", gotNoAuth)
	}

	// 3. 优先级：URL > Config > Netrc。
	cfgEng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "cfg-u",
		Password:   secret.New("cfg-p"),
		Netrc:      netrc,
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine(cfg): %v", err)
	}
	_, _ = runSingleExtDownload(t, cfgEng, task.ProtocolWebDAV, davURL)
	mu.Lock()
	gotCfgAuth := lastAuth
	mu.Unlock()
	if gotCfgAuth != basicAuthToken("cfg-u", "cfg-p") {
		t.Fatalf("Config 应优先于 Netrc，实际 %q", gotCfgAuth)
	}

	urlCredDAV := "webdav://url-u:url-p@" + strings.TrimPrefix(srv.URL, "http://") + "/report.bin"
	_, _ = runSingleExtDownload(t, cfgEng, task.ProtocolWebDAV, urlCredDAV)
	mu.Lock()
	gotURLAuth := lastAuth
	mu.Unlock()
	if gotURLAuth != basicAuthToken("url-u", "url-p") {
		t.Fatalf("URL userinfo 应优先于 Config/Netrc，实际 %q", gotURLAuth)
	}

	// URL 仅指定用户名时绝不混借 Config/Netrc 密码。
	urlUserOnlyDAV := "webdav://only-u@" + strings.TrimPrefix(srv.URL, "http://") + "/report.bin"
	_, _ = runSingleExtDownload(t, cfgEng, task.ProtocolWebDAV, urlUserOnlyDAV)
	mu.Lock()
	gotUserOnlyAuth := lastAuth
	mu.Unlock()
	if gotUserOnlyAuth != basicAuthToken("only-u", "") {
		t.Fatalf("URL 仅用户名时不应混借低优先级密码，实际 %q", gotUserOnlyAuth)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	if err := cfgEng.Close(); err != nil {
		t.Fatalf("cfgEng.Close: %v", err)
	}
	if cfgEng.netrc != nil {
		t.Fatal("WebDAVEngine.Close 后应清理 netrc 引用")
	}
	var nilEng *WebDAVEngine
	var zeroEng WebDAVEngine
	nilEng.SetNetrcStore(netrc)
	zeroEng.SetNetrcStore(netrc)
	cfgEng.SetNetrcStore(netrc)
}

func TestWebDAVEngine_NetrcCrossOriginRedirectDoesNotLeakAuth(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(1024, 0x42)
	wantHash := sha256.Sum256(payload)

	var mu sync.Mutex
	var targetAuth string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", "1024")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer targetSrv.Close()

	wantOriginAuth := basicAuthToken("dav-netrc", "dav-secret")
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantOriginAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, targetSrv.URL+"/redirected.bin", http.StatusFound)
	}))
	defer originSrv.Close()

	base, _ := newTestInfra(t)
	netrc := mustExtNetrcStore(t, "default login dav-netrc password dav-secret\n")
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Netrc:      netrc,
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	davURL := "webdav://" + strings.TrimPrefix(originSrv.URL, "http://") + "/start.bin"
	gotHash, gotSize := runSingleExtDownload(t, eng, task.ProtocolWebDAV, davURL)
	if gotHash != wantHash || gotSize != int64(len(payload)) {
		t.Fatalf("重定向下载内容校验失败: size=%d", gotSize)
	}
	mu.Lock()
	leaked := targetAuth
	mu.Unlock()
	if leaked != "" {
		t.Fatalf("WebDAV 跨源重定向泄露了 .netrc Authorization: %q", leaked)
	}
}

func TestFTPEngine_NetrcPriorityAndHotReload(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(1536, 0x55)
	wantHash := sha256.Sum256(payload)
	base, _ := newTestInfra(t)

	// 1. 无 URL/Config 时回退 .netrc（含热替换 SetNetrcStore 生效）。
	netrcSrv := startMockFTPServer(t, "netrc-ftp", "netrc-pass", map[string][]byte{"/f.bin": payload}, nil, false, true)
	defer netrcSrv.Close()

	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	ftpURL := "ftp://" + netrcSrv.Addr() + "/f.bin"
	if err := runSingleExtExpectError(t, eng, task.ProtocolFTP, ftpURL); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("未配置 .netrc 且服务端拒绝 anonymous 时期望 ErrAuthFailed，实际 %v", err)
	}

	netrc := mustExtNetrcStore(t, "machine 127.0.0.1 login netrc-ftp password netrc-pass\n")
	eng.SetNetrcStore(netrc)
	gotHash, gotSize := runSingleExtDownload(t, eng, task.ProtocolFTP, ftpURL)
	if gotHash != wantHash || gotSize != int64(len(payload)) {
		t.Fatalf("FTP .netrc 登录下载失败: size=%d", gotSize)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	if eng.netrc != nil {
		t.Fatal("FTPEngine.Close 后应清理 netrc 引用")
	}

	// 2. 优先级：Config > Netrc。
	cfgSrv := startMockFTPServer(t, "cfg-ftp", "cfg-pass", map[string][]byte{"/f.bin": payload}, nil, false, true)
	defer cfgSrv.Close()
	cfgEng, err := NewFTPEngine(FTPConfig{
		BaseConfig: base,
		Username:   "cfg-ftp",
		Password:   secret.New("cfg-pass"),
		Netrc:      netrc,
	})
	if err != nil {
		t.Fatalf("NewFTPEngine(cfg): %v", err)
	}
	defer func() { _ = cfgEng.Close() }()
	if h, sz := runSingleExtDownload(t, cfgEng, task.ProtocolFTP, "ftp://"+cfgSrv.Addr()+"/f.bin"); h != wantHash || sz != int64(len(payload)) {
		t.Fatalf("FTP Config 优先于 Netrc 失败: size=%d", sz)
	}

	// 3. 优先级：URL > Config > Netrc。
	urlSrv := startMockFTPServer(t, "url-ftp", "url-pass", map[string][]byte{"/f.bin": payload}, nil, false, true)
	defer urlSrv.Close()
	if h, sz := runSingleExtDownload(t, cfgEng, task.ProtocolFTP, "ftp://url-ftp:url-pass@"+urlSrv.Addr()+"/f.bin"); h != wantHash || sz != int64(len(payload)) {
		t.Fatalf("FTP URL 优先于 Config/Netrc 失败: size=%d", sz)
	}

	// 4. 无 URL/Config/Netrc 回退 anonymous。
	anonSrv := startMockFTPServer(t, "anonymous", "anonymous@", map[string][]byte{"/f.bin": payload}, nil, false, true)
	defer anonSrv.Close()
	anonEng, err := NewFTPEngine(FTPConfig{BaseConfig: base})
	if err != nil {
		t.Fatalf("NewFTPEngine(anon): %v", err)
	}
	defer func() { _ = anonEng.Close() }()
	if h, sz := runSingleExtDownload(t, anonEng, task.ProtocolFTP, "ftp://"+anonSrv.Addr()+"/f.bin"); h != wantHash || sz != int64(len(payload)) {
		t.Fatalf("FTP anonymous 回退失败: size=%d", sz)
	}

	// nil / 零值 / 已关闭 FTPEngine 调用 SetNetrcStore 安全 no-op。
	var nilFTP *FTPEngine
	var zeroFTP FTPEngine
	nilFTP.SetNetrcStore(netrc)
	zeroFTP.SetNetrcStore(netrc)
	eng.SetNetrcStore(netrc)
}
