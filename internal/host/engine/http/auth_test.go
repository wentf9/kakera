package http_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/httpauth"
	"go.uber.org/goleak"
)

type capturedHTTPReq struct {
	cookie string
	auth   string
}

type capturedReqLog struct {
	mu   sync.Mutex
	seen map[string]capturedHTTPReq
}

func newCapturedReqLog() *capturedReqLog {
	return &capturedReqLog{seen: make(map[string]capturedHTTPReq)}
}

func (l *capturedReqLog) record(key string, r *nethttp.Request) {
	l.mu.Lock()
	l.seen[key] = capturedHTTPReq{
		cookie: r.Header.Get("Cookie"),
		auth:   r.Header.Get("Authorization"),
	}
	l.mu.Unlock()
}

func (l *capturedReqLog) get(key string) capturedHTTPReq {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seen[key]
}

func mustBuildCookieStore(t *testing.T, fileRaw, runtimeRaw string) *httpauth.CookieStore {
	t.Helper()
	store := httpauth.NewCookieStore(nil)
	if fileRaw != "" {
		fc, err := httpauth.ParseCookies([]byte(fileRaw))
		if err != nil {
			t.Fatalf("ParseCookies(file): %v", err)
		}
		if err := store.ReplaceFileCookies(fc); err != nil {
			t.Fatalf("ReplaceFileCookies: %v", err)
		}
	}
	if runtimeRaw != "" {
		rc, err := httpauth.ParseCookies([]byte(runtimeRaw))
		if err != nil {
			t.Fatalf("ParseCookies(runtime): %v", err)
		}
		if _, err := store.ImportRuntimeCookies(rc, httpauth.ImportModeReplace); err != nil {
			t.Fatalf("ImportRuntimeCookies: %v", err)
		}
	}
	return store
}

func mustBuildNetrcStore(t *testing.T, raw string) *httpauth.NetrcStore {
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

func basicAuthHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func readAllRange(t *testing.T, f *hosthttp.Fetcher, uri string, opts ports.FetchOptions) string {
	t.Helper()
	rc, err := f.FetchRange(context.Background(), uri, 0, -1, opts)
	if err != nil {
		t.Fatalf("FetchRange(%s): %v", uri, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll(%s): %v", uri, err)
	}
	return string(data)
}

func extractServerPort(t *testing.T, rawURL string) string {
	t.Helper()
	trimmed := strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://")
	_, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", rawURL, err)
	}
	return port
}

func TestFetcher_InitialRequestCookieMergeAndNetrcPriority(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record(r.URL.Path, r)
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	port := extractServerPort(t, srv.URL)

	cookies := mustBuildCookieStore(
		t,
		".origin.test\tTRUE\t/\tFALSE\t0\tsid\tfile-sid\n.origin.test\tTRUE\t/app\tFALSE\t0\tfonly\tfval",
		`[{"domain": ".origin.test", "path": "/", "name": "sid", "value": "rt-sid"}]`,
	)
	netrc := mustBuildNetrcStore(t, strings.Join([]string{
		"machine origin.test login muser password mpass",
		"default login defuser password defpass",
	}, "\n"))

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:     &stubDNSResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		Cookies: cookies,
		Netrc:   netrc,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	// 1. 显式 Cookie Header 优先于 runtimeCookies > fileCookies；精确 machine 优先于 default。
	readAllRange(t, f, fmt.Sprintf("http://origin.test:%s/app/file", port), ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"explicit=1; fonly=explicit-f"}},
	})
	got := log.get("/app/file")
	if got.cookie != "explicit=1; fonly=explicit-f; sid=rt-sid" {
		t.Fatalf("首跳合并 Cookie = %q", got.cookie)
	}
	if got.auth != basicAuthHeader("muser", "mpass") {
		t.Fatalf("首跳 machine .netrc Auth = %q, 期望 %q", got.auth, basicAuthHeader("muser", "mpass"))
	}

	// 2. 未知主机首跳允许回退 .netrc default。
	readAllRange(t, f, fmt.Sprintf("http://fallback.test:%s/def", port), ports.FetchOptions{})
	if gotAuth := log.get("/def").auth; gotAuth != basicAuthHeader("defuser", "defpass") {
		t.Fatalf("首跳 default .netrc Auth = %q", gotAuth)
	}

	// 3. 显式 Authorization 与 URL userinfo 优先于 .netrc，绝不被覆盖。
	readAllRange(t, f, fmt.Sprintf("http://origin.test:%s/explicit-auth", port), ports.FetchOptions{
		Headers: map[string][]string{"Authorization": {"Bearer custom-token"}},
	})
	if gotAuth := log.get("/explicit-auth").auth; gotAuth != "Bearer custom-token" {
		t.Fatalf("显式 Authorization 被意外覆盖: %q", gotAuth)
	}
	readAllRange(t, f, fmt.Sprintf("http://urluser:urlpass@origin.test:%s/url-auth", port), ports.FetchOptions{})
	if gotAuth := log.get("/url-auth").auth; gotAuth != basicAuthHeader("urluser", "urlpass") {
		t.Fatalf("URL userinfo 应优先于 .netrc，实际 %q", gotAuth)
	}
}

func TestFetcher_RedirectCrossOriginAndPathCookieIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	var port string
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		key := r.Host + r.URL.Path
		log.record(key, r)
		switch r.URL.Path {
		case "/secret/same-origin":
			nethttp.Redirect(w, r, "/public/final", nethttp.StatusFound)
		case "/cross-to-known":
			nethttp.Redirect(w, r, fmt.Sprintf("http://target.test:%s/done", port), nethttp.StatusFound)
		case "/cross-to-unlisted":
			nethttp.Redirect(w, r, fmt.Sprintf("http://unlisted.test:%s/done", port), nethttp.StatusFound)
		default:
			w.Header().Set("Content-Length", "2")
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer srv.Close()
	port = extractServerPort(t, srv.URL)

	cookies := mustBuildCookieStore(
		t,
		strings.Join([]string{
			"origin.test\tFALSE\t/\tFALSE\t0\troot\trv",
			"origin.test\tFALSE\t/secret\tFALSE\t0\tsecpath\tspv",
			"target.test\tFALSE\t/\tFALSE\t0\ttgt\ttv",
		}, "\n"),
		"",
	)
	netrc := mustBuildNetrcStore(t, strings.Join([]string{
		"machine origin.test login origu password origp",
		"machine target.test login tgtu password tgtp",
		"default login defu password defp",
	}, "\n"))

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:     &stubDNSResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		Cookies: cookies,
		Netrc:   netrc,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	// 1. 同源跨路径重定向：/secret 专属 Cookie 绝不可泄露到 /public，但保留根 Cookie 与显式 Cookie。
	readAllRange(t, f, fmt.Sprintf("http://origin.test:%s/secret/same-origin", port), ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"exp=1"}},
	})
	hop0 := log.get(fmt.Sprintf("origin.test:%s/secret/same-origin", port))
	hop1 := log.get(fmt.Sprintf("origin.test:%s/public/final", port))
	if !strings.Contains(hop0.cookie, "secpath=spv") {
		t.Fatalf("同源首跳应包含 /secret Cookie: %q", hop0.cookie)
	}
	if strings.Contains(hop1.cookie, "secpath=") || hop1.cookie != "exp=1; root=rv" {
		t.Fatalf("同源跳到 /public 不应泄露 /secret Cookie，实际: %q", hop1.cookie)
	}

	// 2. 跨源跳转到已登记 target.test：剥离 origin 凭证，仅发 target 专属 Cookie 与精确 machine .netrc。
	readAllRange(t, f, fmt.Sprintf("http://origin.test:%s/cross-to-known", port), ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"exp=1"}},
	})
	knownTarget := log.get(fmt.Sprintf("target.test:%s/done", port))
	if knownTarget.cookie != "tgt=tv" {
		t.Fatalf("跨源目标 Cookie = %q, 期望仅 tgt=tv", knownTarget.cookie)
	}
	if knownTarget.auth != basicAuthHeader("tgtu", "tgtp") {
		t.Fatalf("跨源已登记目标 Auth = %q, 期望 target.test 精确凭证", knownTarget.auth)
	}

	// 3. 跨源跳转到未登记 unlisted.test：严禁发送 .netrc default 凭证与首跳 Cookie。
	readAllRange(t, f, fmt.Sprintf("http://origin.test:%s/cross-to-unlisted", port), ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"exp=1"}},
	})
	unlisted := log.get(fmt.Sprintf("unlisted.test:%s/done", port))
	if unlisted.cookie != "" || unlisted.auth != "" {
		t.Fatalf("跨源未登记目标泄露了 Cookie 或 default .netrc: %+v", unlisted)
	}
}

func TestFetcher_HTTPSDowngradeBlocksSecureCookieAndNetrc(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	var tlsURL string
	httpSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record("http:"+r.URL.Path, r)
		if r.URL.Path == "/bounce-mid" {
			nethttp.Redirect(w, r, tlsURL+"/bounce-final", nethttp.StatusFound)
			return
		}
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	}))
	defer httpSrv.Close()

	tlsSrv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record("https:"+r.URL.Path, r)
		switch r.URL.Path {
		case "/downgrade":
			nethttp.Redirect(w, r, httpSrv.URL+"/plain-final", nethttp.StatusFound)
		case "/bounce-start":
			nethttp.Redirect(w, r, httpSrv.URL+"/bounce-mid", nethttp.StatusFound)
		default:
			w.Header().Set("Content-Length", "2")
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer tlsSrv.Close()
	tlsURL = tlsSrv.URL

	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())

	cookies := mustBuildCookieStore(
		t,
		"127.0.0.1\tFALSE\t/\tTRUE\t0\tsec\tsecret-https-only\n127.0.0.1\tFALSE\t/\tFALSE\t0\tpub\tpublic-ok",
		"",
	)
	netrc := mustBuildNetrcStore(t, "machine 127.0.0.1 login localu password localp\n")

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		Cookies:   cookies,
		Netrc:     netrc,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	// 1. HTTPS -> HTTP 降级：拦截 Secure Cookie 且严禁发送 .netrc（即使 127.0.0.1 有精确 machine）。
	readAllRange(t, f, tlsSrv.URL+"/downgrade", ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"exp=1"}},
	})
	startReq := log.get("https:/downgrade")
	if !strings.Contains(startReq.cookie, "sec=secret-https-only") || startReq.auth != basicAuthHeader("localu", "localp") {
		t.Fatalf("HTTPS 首跳应包含 Secure Cookie 与 .netrc: %+v", startReq)
	}
	plainReq := log.get("http:/plain-final")
	if plainReq.auth != "" {
		t.Fatalf("HTTPS->HTTP 降级泄露了 .netrc Auth: %q", plainReq.auth)
	}
	if strings.Contains(plainReq.cookie, "sec=") || strings.Contains(plainReq.cookie, "exp=") || plainReq.cookie != "pub=public-ok" {
		t.Fatalf("HTTPS->HTTP 降级 Cookie 异常: %q", plainReq.cookie)
	}

	// 2. HTTPS -> HTTP -> HTTPS 弹回：整链已发生降级，弹回 HTTPS 后依然禁发 .netrc 与首跳显式头。
	readAllRange(t, f, tlsSrv.URL+"/bounce-start", ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"exp=1"}},
	})
	bounceFinal := log.get("https:/bounce-final")
	if bounceFinal.auth != "" || strings.Contains(bounceFinal.cookie, "exp=") {
		t.Fatalf("降级弹回 HTTPS 后不得恢复 .netrc 或首跳显式 Cookie: %+v", bounceFinal)
	}
}

func TestFetcher_ProbeRangeZeroFallbackCrossOriginAndDowngrade(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	var httpPort string
	httpSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record(r.Method+":"+r.Host+r.URL.Path, r)
		switch r.URL.Path {
		case "/cross-head":
			nethttp.Redirect(w, r, fmt.Sprintf("http://unlisted.test:%s/no-range-meta", httpPort), nethttp.StatusFound)
		case "/no-range-meta", "/downgraded-meta":
			// HEAD 不返回 Accept-Ranges，触发 probeRangeZero GET Range: bytes=0-0 回退。
			if r.Method == nethttp.MethodHead {
				w.Header().Set("Content-Length", "4")
				w.WriteHeader(nethttp.StatusOK)
				return
			}
			w.Header().Set("Content-Range", "bytes 0-0/4")
			w.WriteHeader(nethttp.StatusPartialContent)
			_, _ = w.Write([]byte("a"))
		default:
			nethttp.NotFound(w, r)
		}
	}))
	defer httpSrv.Close()
	httpPort = extractServerPort(t, httpSrv.URL)

	tlsSrv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.Redirect(w, r, httpSrv.URL+"/downgraded-meta", nethttp.StatusFound)
	}))
	defer tlsSrv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())

	cookies := mustBuildCookieStore(t, "127.0.0.1\tFALSE\t/\tTRUE\t0\tsec\tsecret-only", "")
	netrc := mustBuildNetrcStore(t, "machine 127.0.0.1 login localu password localp\ndefault login defu password defp\n")

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:       &stubDNSResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		Cookies:   cookies,
		Netrc:     netrc,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	// 1. HEAD 跨源后触发 Range-0 GET 回退：绝不发 default .netrc 与首跳显式 Cookie。
	if _, err := f.Probe(context.Background(), []string{fmt.Sprintf("http://origin.test:%s/cross-head", httpPort)}, ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"exp=1"}},
	}); err != nil {
		t.Fatalf("Probe(cross): %v", err)
	}
	crossGet := log.get(fmt.Sprintf("GET:unlisted.test:%s/no-range-meta", httpPort))
	if crossGet.auth != "" || crossGet.cookie != "" {
		t.Fatalf("跨源 HEAD->Range0 GET 泄露凭证: %+v", crossGet)
	}

	// 2. HEAD HTTPS->HTTP 降级后触发 Range-0 GET 回退：严禁发 .netrc 与 Secure Cookie。
	if _, err := f.Probe(context.Background(), []string{tlsSrv.URL + "/start"}, ports.FetchOptions{}); err != nil {
		t.Fatalf("Probe(downgrade): %v", err)
	}
	downGet := log.get("GET:" + strings.TrimPrefix(httpSrv.URL, "http://") + "/downgraded-meta")
	if downGet.auth != "" || downGet.cookie != "" {
		t.Fatalf("降级 HEAD->Range0 GET 泄露凭证: %+v", downGet)
	}
}

func TestFetcher_SubscriptionClientAndTorrentMetaAuth(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	var httpPort string
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record(r.Host+r.URL.Path, r)
		if r.URL.Path == "/redir" {
			nethttp.Redirect(w, r, fmt.Sprintf("http://public.test:%s/feed", httpPort), nethttp.StatusFound)
			return
		}
		_, _ = w.Write([]byte("d4:infod4:name4:demoee"))
	}))
	defer srv.Close()
	httpPort = extractServerPort(t, srv.URL)

	cookies := mustBuildCookieStore(
		t,
		"tracker.test\tFALSE\t/\tFALSE\t0\tpt_sid\tstore-pt\npublic.test\tFALSE\t/\tFALSE\t0\tpub_c\tpub-val",
		"",
	)
	netrc := mustBuildNetrcStore(t, "machine tracker.test login ptu password ptp\ndefault login defu password defp\n")

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:     &stubDNSResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		Cookies: cookies,
		Netrc:   netrc,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	// 1. FetchTorrentMeta（复用 SubscriptionHTTPClient）：合并显式 cookie 与 CookieStore，精确匹配 tracker.test .netrc。
	if _, err := f.FetchTorrentMeta(context.Background(), fmt.Sprintf("http://tracker.test:%s/t.torrent", httpPort), "caller=1", 0, 5*time.Second); err != nil {
		t.Fatalf("FetchTorrentMeta(tracker): %v", err)
	}
	trReq := log.get(fmt.Sprintf("tracker.test:%s/t.torrent", httpPort))
	if trReq.cookie != "caller=1; pt_sid=store-pt" || trReq.auth != basicAuthHeader("ptu", "ptp") {
		t.Fatalf("tracker 订阅请求凭证异常: %+v", trReq)
	}

	// 2. 公共订阅源 public.test：按域发送 public.test Cookie，但绝不发送 .netrc default！
	subClient := f.SubscriptionHTTPClient(5 * time.Second)
	req, err := nethttp.NewRequestWithContext(context.Background(), nethttp.MethodGet, fmt.Sprintf("http://public.test:%s/rss", httpPort), nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := subClient.Do(req)
	if err != nil {
		t.Fatalf("subClient.Do(public): %v", err)
	}
	_ = resp.Body.Close()
	pubReq := log.get(fmt.Sprintf("public.test:%s/rss", httpPort))
	if pubReq.cookie != "pub_c=pub-val" || pubReq.auth != "" {
		t.Fatalf("公共订阅源不应携带 .netrc default，实际: %+v", pubReq)
	}

	// 3. 订阅跨源重定向：剥离 tracker.test 凭证，仅发 public.test Cookie 且无 default Auth。
	if _, err := f.FetchTorrentMeta(context.Background(), fmt.Sprintf("http://tracker.test:%s/redir", httpPort), "caller=1", 0, 5*time.Second); err != nil {
		t.Fatalf("FetchTorrentMeta(redir): %v", err)
	}
	redirFeed := log.get(fmt.Sprintf("public.test:%s/feed", httpPort))
	if redirFeed.cookie != "pub_c=pub-val" || redirFeed.auth != "" {
		t.Fatalf("订阅跨源重定向凭证异常: %+v", redirFeed)
	}
}

func TestFetcher_SubscriptionClientHTTPSDowngradeBlocksAuth(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	httpSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record("http:"+r.URL.Path, r)
		_, _ = w.Write([]byte("ok"))
	}))
	defer httpSrv.Close()

	tlsSrv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record("https:"+r.URL.Path, r)
		nethttp.Redirect(w, r, httpSrv.URL+"/downgraded", nethttp.StatusFound)
	}))
	defer tlsSrv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	cookies := mustBuildCookieStore(
		t,
		"127.0.0.1\tFALSE\t/\tTRUE\t0\tsec\tsecret-only\n127.0.0.1\tFALSE\t/\tFALSE\t0\tpub\tpub-ok",
		"",
	)
	netrc := mustBuildNetrcStore(t, "machine 127.0.0.1 login subu password subp\n")

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		Cookies:   cookies,
		Netrc:     netrc,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	subClient := f.SubscriptionHTTPClient(5 * time.Second)
	req, err := nethttp.NewRequestWithContext(context.Background(), nethttp.MethodGet, tlsSrv.URL+"/start", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Cookie", "caller=1")
	resp, err := subClient.Do(req)
	if err != nil {
		t.Fatalf("subClient.Do: %v", err)
	}
	_ = resp.Body.Close()

	startReq := log.get("https:/start")
	if !strings.Contains(startReq.cookie, "sec=secret-only") || startReq.auth != basicAuthHeader("subu", "subp") {
		t.Fatalf("订阅 HTTPS 首跳应包含 Secure Cookie 与精确 .netrc: %+v", startReq)
	}
	downReq := log.get("http:/downgraded")
	if downReq.auth != "" {
		t.Fatalf("订阅 HTTPS->HTTP 降级泄露了 .netrc Auth: %q", downReq.auth)
	}
	if strings.Contains(downReq.cookie, "sec=") || strings.Contains(downReq.cookie, "caller=") || downReq.cookie != "pub=pub-ok" {
		t.Fatalf("订阅 HTTPS->HTTP 降级 Cookie 异常: %q", downReq.cookie)
	}
}

func TestFetcher_SetAuthStoresHotReloadAndConcurrency(t *testing.T) {
	defer goleak.VerifyNone(t)

	// nil 与零值 Fetcher 调用 SetAuthStores 必须安全无 panic。
	var nilFetcher *hosthttp.Fetcher
	var zeroFetcher hosthttp.Fetcher
	nilFetcher.SetAuthStores(nil, nil)
	zeroFetcher.SetAuthStores(nil, nil)

	log := newCapturedReqLog()
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record(r.URL.Path, r)
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	f, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}

	// 初始无认证存储。
	readAllRange(t, f, srv.URL+"/before", ports.FetchOptions{})
	if got := log.get("/before"); got.cookie != "" || got.auth != "" {
		t.Fatalf("初始不应发送凭证: %+v", got)
	}

	// 热加载新认证存储立即生效。
	c1 := mustBuildCookieStore(t, "127.0.0.1\tFALSE\t/\tFALSE\t0\tsid\tv1", "")
	n1 := mustBuildNetrcStore(t, "machine 127.0.0.1 login u1 password p1\n")
	f.SetAuthStores(c1, n1)
	readAllRange(t, f, srv.URL+"/after", ports.FetchOptions{})
	if got := log.get("/after"); got.cookie != "sid=v1" || got.auth != basicAuthHeader("u1", "p1") {
		t.Fatalf("热加载后未生效: %+v", got)
	}

	// 并发热替换与请求读取无竞态。
	c2 := mustBuildCookieStore(t, "127.0.0.1\tFALSE\t/\tFALSE\t0\tsid\tv2", "")
	n2 := mustBuildNetrcStore(t, "machine 127.0.0.1 login u2 password p2\n")
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			for i := range 20 {
				if i%2 == 0 {
					f.SetAuthStores(c1, n1)
				} else {
					f.SetAuthStores(c2, n2)
				}
			}
			return nil
		}); err != nil {
			return err
		}
		return n.Go(func(context.Context) error {
			for range 10 {
				readAllRange(t, f, srv.URL+"/race", ports.FetchOptions{})
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("并发热替换压测失败: %v", err)
	}

	// 置空清空与 Close 后 no-op。
	f.SetAuthStores(nil, nil)
	readAllRange(t, f, srv.URL+"/cleared", ports.FetchOptions{})
	if got := log.get("/cleared"); got.cookie != "" || got.auth != "" {
		t.Fatalf("清空后不应再发送凭证: %+v", got)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.SetAuthStores(c1, n1)
}

func TestFetcher_SameOriginRedirectAfterCookieStoreCleared(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	var fetcher *hosthttp.Fetcher
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record(r.URL.Path, r)
		if r.URL.Path == "/secret/start" {
			// 在重定向前热重载清空 CookieStore，模拟配置撤销旧 Cookie 场景。
			fetcher.SetAuthStores(nil, nil)
			nethttp.Redirect(w, r, "/public/final", nethttp.StatusFound)
			return
		}
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	cookies := mustBuildCookieStore(t, "127.0.0.1\tFALSE\t/secret\tFALSE\t0\tsecpath\tspv", "")
	var err error
	fetcher, err = hosthttp.NewFetcher(hosthttp.Config{Cookies: cookies})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	readAllRange(t, fetcher, srv.URL+"/secret/start", ports.FetchOptions{
		Headers: map[string][]string{"Cookie": {"exp=1"}},
	})
	if got0 := log.get("/secret/start").cookie; !strings.Contains(got0, "secpath=spv") {
		t.Fatalf("首跳应包含 /secret Cookie，实际: %q", got0)
	}
	if got1 := log.get("/public/final").cookie; got1 != "exp=1" {
		t.Fatalf("清空 CookieStore 后同源跳到 /public 不得残留旧路径 Cookie，实际: %q", got1)
	}
}

func TestFetcher_ProbeDowngradedRangeZeroBounceBackBlocksNetrc(t *testing.T) {
	defer goleak.VerifyNone(t)

	log := newCapturedReqLog()
	var tlsURL string
	httpSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record("http:"+r.Method+":"+r.URL.Path, r)
		if r.Method == nethttp.MethodHead {
			// HEAD 200 且不带 Accept-Ranges，触发 probeRangeZero 回退。
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(nethttp.StatusOK)
			return
		}
		// 对回退 GET Range: bytes=0-0 再次 302 弹回 HTTPS。
		nethttp.Redirect(w, r, tlsURL+"/bounced-final", nethttp.StatusFound)
	}))
	defer httpSrv.Close()

	tlsSrv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		log.record("https:"+r.Method+":"+r.URL.Path, r)
		if r.URL.Path == "/start" {
			nethttp.Redirect(w, r, httpSrv.URL+"/mid", nethttp.StatusFound)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-0/4")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write([]byte("a"))
	}))
	defer tlsSrv.Close()
	tlsURL = tlsSrv.URL

	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	netrc := mustBuildNetrcStore(t, "machine 127.0.0.1 login localu password localp\n")

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		Netrc:     netrc,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Probe(context.Background(), []string{tlsSrv.URL + "/start"}, ports.FetchOptions{}); err != nil {
		t.Fatalf("Probe(two-stage bounce): %v", err)
	}
	if gotHead := log.get("https:HEAD:/start").auth; gotHead != basicAuthHeader("localu", "localp") {
		t.Fatalf("HTTPS 首跳 HEAD 应携带 .netrc，实际: %q", gotHead)
	}
	if gotMid := log.get("http:GET:/mid").auth; gotMid != "" {
		t.Fatalf("降级后 GET /mid 泄露了 .netrc: %q", gotMid)
	}
	if gotBounced := log.get("https:GET:/bounced-final").auth; gotBounced != "" {
		t.Fatalf("两段式降级弹回 HTTPS 后不得再注入 .netrc: %q", gotBounced)
	}
}
