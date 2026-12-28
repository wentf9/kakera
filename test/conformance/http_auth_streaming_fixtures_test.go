package conformance

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/engine/dash"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/engine/hls"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/httpauth"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"github.com/wentf9/kakera/internal/routeprefix"
)

// staticLoopbackDNS 将测试用虚构域名（*.test / localhost）全部解析到本地回环地址 127.0.0.1，
// 使跨源重定向、子域 Cookie 与 .netrc 主机匹配测试无需访问外部网络。
type staticLoopbackDNS struct {
	domains map[string]struct{}
}

func newStaticLoopbackDNS(hosts ...string) *staticLoopbackDNS {
	m := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		m[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	return &staticLoopbackDNS{domains: m}
}

func (d *staticLoopbackDNS) LookupIPAddr(_ context.Context, host string) ([]netip.Addr, error) {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if _, ok := d.domains[lower]; ok || lower == "localhost" {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	if addr, err := netip.ParseAddr(lower); err == nil {
		return []netip.Addr{addr}, nil
	}
	return nil, fmt.Errorf("test dns: unknown host %q", host)
}

// generateDomainE2ETLS 为给定测试域名集合生成自签 TLS 服务端与客户端证书配置（开启严格证书校验）。
func generateDomainE2ETLS(t *testing.T, dnsNames ...string) (serverCfg, clientCfg *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(100),
		Subject:      pkix.Name{CommonName: "origin.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	}, &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}
}

func startDomainTLSServer(t *testing.T, tlsCfg *tls.Config, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = tlsCfg.Clone()
	srv.Config.SetKeepAlivesEnabled(false)
	srv.StartTLS()
	return srv
}

func serverPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", srv.Listener.Addr().String(), err)
	}
	return port
}

// httpCookieStoreAPIAdapter 将 httpauth.CookieStore 适配为 Native API v1 的 HTTPCookieStore 接口。
type httpCookieStoreAPIAdapter struct {
	store *httpauth.CookieStore
}

func (a *httpCookieStoreAPIAdapter) Summary(_ context.Context) (api.CookieStoreSummaryDTO, error) {
	if a == nil || !a.store.IsValid() {
		return api.CookieStoreSummaryDTO{}, api.ErrNotConfigured
	}
	return mapCookieSummaryToDTO(a.store.Summary()), nil
}

func (a *httpCookieStoreAPIAdapter) ImportRuntimeCookies(
	_ context.Context,
	content string,
	mode string,
) (int, api.CookieStoreSummaryDTO, error) {
	if a == nil || !a.store.IsValid() {
		return 0, api.CookieStoreSummaryDTO{}, api.ErrNotConfigured
	}
	importMode, err := httpauth.ParseImportMode(mode)
	if err != nil {
		return 0, api.CookieStoreSummaryDTO{}, fmt.Errorf("%w: %w", api.ErrBadRequest, err)
	}
	cookies, err := httpauth.ParseCookies([]byte(content))
	if err != nil {
		return 0, api.CookieStoreSummaryDTO{}, fmt.Errorf("%w: %w", api.ErrBadRequest, err)
	}
	n, err := a.store.ImportRuntimeCookies(cookies, importMode)
	if err != nil {
		return 0, api.CookieStoreSummaryDTO{}, fmt.Errorf("%w: %w", api.ErrBadRequest, err)
	}
	return n, mapCookieSummaryToDTO(a.store.Summary()), nil
}

func (a *httpCookieStoreAPIAdapter) ClearRuntimeCookies(
	_ context.Context,
	domain string,
) (int, api.CookieStoreSummaryDTO, error) {
	if a == nil || !a.store.IsValid() {
		return 0, api.CookieStoreSummaryDTO{}, api.ErrNotConfigured
	}
	cleared := a.store.ClearRuntimeCookies(domain)
	return cleared, mapCookieSummaryToDTO(a.store.Summary()), nil
}

func mapCookieSummaryToDTO(sum httpauth.CookieStoreSummary) api.CookieStoreSummaryDTO {
	domains := make([]api.CookieDomainSummaryDTO, len(sum.Domains))
	for i, d := range sum.Domains {
		domains[i] = api.CookieDomainSummaryDTO{
			Domain:        d.Domain,
			Count:         d.Count,
			SecureCount:   d.SecureCount,
			HTTPOnlyCount: d.HTTPOnlyCount,
			SessionCount:  d.SessionCount,
			ExpiredCount:  d.ExpiredCount,
			Sources:       slices.Clone(d.Sources),
			Names:         slices.Clone(d.Names),
		}
	}
	return api.CookieStoreSummaryDTO{
		FileCount:    sum.FileCount,
		RuntimeCount: sum.RuntimeCount,
		TotalCount:   sum.TotalCount,
		Domains:      domains,
	}
}

type authStreamingEnvConfig struct {
	dns         ports.DNSResolver
	clientTLS   *tls.Config
	hlsPolicy   hls.StreamingPolicy
	dashPolicy  dash.StreamingPolicy
	enableExt   bool
	enableDASH  bool
	enableHLS   bool
	secretToken string
}

// authStreamingE2EEnv 封装真实全栈引擎、SQLite、osfs、HTTP 认证、HLS/DASH/WebDAV/FTP 协议引擎及 API v1 / Aria2 RPC 端点。
type authStreamingE2EEnv struct {
	t           *testing.T
	sfs         *osfs.ScopedFS
	downloadDir pathalg.LocalDir
	store       *sqlite.Store
	cookieStore *httpauth.CookieStore
	netrcStore  *httpauth.NetrcStore
	fetcher     *hosthttp.Fetcher
	hlsEng      *hls.Engine
	dashEng     *dash.Engine
	webdavEng   *extproto.WebDAVEngine
	ftpEng      *extproto.FTPEngine
	eng         *engine.Engine
	cfgBridge   *testGlobalConfigBridge
	apiHandler  *api.Handler
	rpcHandler  *aria2rpc.Handler
	gwSrv       *httpserver.Server
	httpSrv     *httptest.Server
	httpClient  *http.Client
	secret      string
	closed      bool
}

func newAuthStreamingE2EEnv(t *testing.T, cfg authStreamingEnvConfig) *authStreamingE2EEnv {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir := prepareEnvDirs(t, sfs)
	store := openEnvStore(t, ctx, sfs, stateDir)
	clk := sys.NewRealClock()
	ent := sys.NewCryptoEntropy()

	cookieStore := httpauth.NewCookieStore(clk)
	netrcStore := httpauth.NewNetrcStore()

	budget, err := disk.NewGlobalBufferBudget(16 << 20)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	sinkFactory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           sfs,
		Clock:        clk,
		Budget:       budget,
		FlushTimeout: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("disk.NewSinkFactory: %v", err)
	}

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:       cfg.dns,
		TLSConfig: cfg.clientTLS,
		Cookies:   cookieStore,
		Netrc:     netrcStore,
	})
	if err != nil {
		t.Fatalf("hosthttp.NewFetcher: %v", err)
	}

	env := &authStreamingE2EEnv{
		t:           t,
		sfs:         sfs,
		downloadDir: downloadDir,
		store:       store,
		cookieStore: cookieStore,
		netrcStore:  netrcStore,
		fetcher:     fetcher,
		secret:      cfg.secretToken,
	}

	extras := env.attachEngines(t, sfs, sinkFactory, clk, cfg)
	eng, err := engine.New(engine.Config{
		Repo:                  store,
		FS:                    sfs,
		Clock:                 clk,
		Entropy:               ent,
		DefaultTargetDir:      downloadDir,
		RangeFetcher:          fetcher,
		DiskSinkFactory:       sinkFactory,
		ExtraEngines:          extras,
		ProgressFlushInterval: 40 * time.Millisecond,
		RangeStealConfig:      engine.RangeStealConfig{ProgressInterval: 20 * time.Millisecond},
	})
	if err != nil {
		env.close()
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Bootstrap(ctx); err != nil {
		_ = eng.Close(ctx)
		env.close()
		t.Fatalf("engine.Bootstrap: %v", err)
	}
	env.eng = eng
	env.startControlPlane(t)
	return env
}

func (e *authStreamingE2EEnv) attachEngines(
	t *testing.T,
	sfs *osfs.ScopedFS,
	sinkFactory *disk.SinkFactory,
	clk ports.Clock,
	cfg authStreamingEnvConfig,
) []ports.ProtocolEngine {
	t.Helper()
	var extras []ports.ProtocolEngine
	if cfg.enableHLS {
		hlsCfg := hls.DefaultConfig(sfs, e.fetcher, clk)
		hlsCfg.ProgressInterval = 25 * time.Millisecond
		if cfg.hlsPolicy.TrackSelection.IsValid() {
			hlsCfg.StreamingPolicy = cfg.hlsPolicy
		}
		hlsEng, err := hls.NewEngine(hlsCfg)
		if err != nil {
			t.Fatalf("hls.NewEngine: %v", err)
		}
		e.hlsEng = hlsEng
		extras = append(extras, hlsEng)
	}
	if cfg.enableDASH {
		dashCfg := dash.DefaultConfig(sfs, e.fetcher, clk)
		dashCfg.ProgressInterval = 25 * time.Millisecond
		if cfg.dashPolicy.TrackSelection.IsValid() {
			dashCfg.StreamingPolicy = cfg.dashPolicy
		}
		dashEng, err := dash.NewEngine(dashCfg)
		if err != nil {
			t.Fatalf("dash.NewEngine: %v", err)
		}
		e.dashEng = dashEng
		extras = append(extras, dashEng)
	}
	if cfg.enableExt {
		wdEng, err := extproto.NewWebDAVEngine(extproto.WebDAVConfig{
			BaseConfig: extproto.BaseConfig{FS: sfs, SinkFactory: sinkFactory, Clock: clk},
			Netrc:      e.netrcStore,
		})
		if err != nil {
			t.Fatalf("extproto.NewWebDAVEngine: %v", err)
		}
		ftpEng, err := extproto.NewFTPEngine(extproto.FTPConfig{
			BaseConfig: extproto.BaseConfig{FS: sfs, SinkFactory: sinkFactory, Clock: clk},
			Netrc:      e.netrcStore,
		})
		if err != nil {
			_ = wdEng.Close()
			t.Fatalf("extproto.NewFTPEngine: %v", err)
		}
		e.webdavEng = wdEng
		e.ftpEng = ftpEng
		extras = append(extras, wdEng, ftpEng)
	}
	return extras
}

func (e *authStreamingE2EEnv) startControlPlane(t *testing.T) {
	t.Helper()
	var apiSec, rpcSec secret.Box
	if e.secret != "" {
		apiSec = secret.New(e.secret)
		rpcSec = secret.New(e.secret)
	}
	cfgBridge := newTestGlobalConfigBridge(t, e.eng, e.sfs, compat.GlobalConfigSnapshot{
		Dir: e.downloadDir.Raw(),
	}, nil, nil)
	apiHandler, err := api.NewHandler(api.Config{
		Engine:          e.eng,
		Secret:          apiSec,
		BuildVersion:    testV2BuildVersion,
		Logger:          slog.New(slog.DiscardHandler),
		HTTPCookieStore: &httpCookieStoreAPIAdapter{store: e.cookieStore},
	})
	if err != nil {
		e.close()
		t.Fatalf("api.NewHandler: %v", err)
	}
	rpcHandler, err := aria2rpc.NewHandler(aria2rpc.Config{
		Engine:       e.eng,
		GlobalConfig: cfgBridge,
		Credentials:  compat.Credentials{Password: rpcSec},
		BuildVersion: testV2BuildVersion,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		_ = apiHandler.Shutdown(context.Background())
		e.close()
		t.Fatalf("aria2rpc.NewHandler: %v", err)
	}
	gwSrv, err := httpserver.NewServer(httpserver.Config{
		Logger:    slog.New(slog.DiscardHandler),
		NativeAPI: apiHandler,
		CompatMounts: []httpserver.CompatMount{{
			Name:           "aria2",
			Prefix:         aria2rpc.DefaultPathPrefix,
			IntrinsicRoute: routeprefix.Aria2IntrinsicRoute,
			Handler:        rpcHandler,
		}},
	})
	if err != nil {
		_ = rpcHandler.Shutdown(context.Background())
		_ = apiHandler.Shutdown(context.Background())
		e.close()
		t.Fatalf("httpserver.NewServer: %v", err)
	}
	e.cfgBridge = cfgBridge
	e.apiHandler = apiHandler
	e.rpcHandler = rpcHandler
	e.gwSrv = gwSrv
	e.httpSrv = httptest.NewServer(gwSrv.Handler())
	e.httpClient = &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   15 * time.Second,
	}
}

func (e *authStreamingE2EEnv) close() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if e.httpClient != nil {
		e.httpClient.CloseIdleConnections()
	}
	if e.apiHandler != nil {
		_ = e.apiHandler.Shutdown(ctx)
	}
	if e.rpcHandler != nil {
		_ = e.rpcHandler.Shutdown(ctx)
	}
	if e.gwSrv != nil {
		_ = e.gwSrv.Shutdown(ctx)
	}
	if e.httpSrv != nil {
		e.httpSrv.Close()
	}
	if e.eng != nil {
		_ = e.eng.Close(ctx)
	}
	if e.hlsEng != nil {
		_ = e.hlsEng.CloseContext(ctx)
	}
	if e.dashEng != nil {
		_ = e.dashEng.CloseContext(ctx)
	}
	if e.webdavEng != nil {
		_ = e.webdavEng.CloseContext(ctx)
	}
	if e.ftpEng != nil {
		_ = e.ftpEng.CloseContext(ctx)
	}
	if e.fetcher != nil {
		_ = e.fetcher.Close()
	}
	if e.store != nil {
		_ = e.store.Close()
	}
}

func (e *authStreamingE2EEnv) apiJSON(method, path string, payload any) (int, []byte) {
	e.t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		raw, err := jsonv2.Marshal(payload)
		if err != nil {
			e.t.Fatalf("marshal payload: %v", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, e.httpSrv.URL+path, bodyReader)
	if err != nil {
		e.t.Fatalf("NewRequest: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.secret != "" {
		req.Header.Set("Authorization", "Bearer "+e.secret)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("ReadAll %s %s: %v", method, path, err)
	}
	return resp.StatusCode, data
}

func (e *authStreamingE2EEnv) postRPC(method string, params ...any) rpcEnvelope {
	e.t.Helper()
	fullParams := make([]any, 0, len(params)+1)
	if e.secret != "" {
		fullParams = append(fullParams, "token:"+e.secret)
	}
	fullParams = append(fullParams, params...)
	code, raw := e.apiJSON(http.MethodPost, aria2rpc.DefaultPathPrefix+"/jsonrpc", map[string]any{
		"jsonrpc": "2.0",
		"id":      "e2e-rpc",
		"method":  method,
		"params":  fullParams,
	})
	if code != http.StatusOK {
		e.t.Fatalf("JSON-RPC %s HTTP %d: %s", method, code, string(raw))
	}
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		e.t.Fatalf("unmarshal RPC %s: %v (raw=%s)", method, err, string(raw))
	}
	return env
}

func (e *authStreamingE2EEnv) waitTaskState(taskID string, wantState string, timeout time.Duration) api.TaskDTO {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	var last api.TaskDTO
	for time.Now().Before(deadline) {
		code, raw := e.apiJSON(http.MethodGet, "/kakera/api/v1/tasks/"+taskID, nil)
		if code == http.StatusOK {
			last = mustDecodeJSONInto[api.TaskDTO](e.t, raw)
			if last.State == wantState {
				return last
			}
			if wantState == task.StateCompleted.String() && last.State == task.StateError.String() {
				e.t.Fatalf("task %s entered error state while waiting for completed: kind=%s msg=%q", taskID, last.ErrorKind, last.ErrorMessage)
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for task %s state %q (last=%+v)", taskID, wantState, last)
	return api.TaskDTO{}
}

func (e *authStreamingE2EEnv) waitCompletedBytesAtLeast(taskID string, minBytes int64, timeout time.Duration) api.TaskDTO {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	var last api.TaskDTO
	for time.Now().Before(deadline) {
		code, raw := e.apiJSON(http.MethodGet, "/kakera/api/v1/tasks/"+taskID, nil)
		if code == http.StatusOK {
			last = mustDecodeJSONInto[api.TaskDTO](e.t, raw)
			if last.State == task.StateError.String() {
				e.t.Fatalf("task %s errored: kind=%s msg=%q", taskID, last.ErrorKind, last.ErrorMessage)
			}
			if last.Progress.CompletedLength >= minBytes {
				return last
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for task %s bytes >= %d (last=%+v)", taskID, minBytes, last)
	return api.TaskDTO{}
}

func (e *authStreamingE2EEnv) readDownloadedFile(relSlashPath string) []byte {
	e.t.Helper()
	full := filepath.Join(e.downloadDir.Raw(), filepath.FromSlash(relSlashPath))
	data, err := os.ReadFile(full)
	if err != nil {
		e.t.Fatalf("ReadFile(%s): %v", full, err)
	}
	return data
}

func (e *authStreamingE2EEnv) assertFileNotExists(relSlashPath string) {
	e.t.Helper()
	full := filepath.Join(e.downloadDir.Raw(), filepath.FromSlash(relSlashPath))
	if _, err := os.Lstat(full); !errors.Is(err, os.ErrNotExist) {
		e.t.Fatalf("expected file %s not to exist, lstat err=%v", full, err)
	}
}

func (e *authStreamingE2EEnv) assertFileBytesEqual(relSlashPath string, want []byte) {
	e.t.Helper()
	got := e.readDownloadedFile(relSlashPath)
	if !bytes.Equal(got, want) {
		e.t.Fatalf("file %s content mismatch: got %d bytes (sha256=%s), want %d bytes (sha256=%s)",
			relSlashPath, len(got), sha256Hex(got), len(want), sha256Hex(want))
	}
}

func encryptE2EAES128CBC(t *testing.T, plaintext, key []byte, mediaSeq uint64) []byte {
	t.Helper()
	var iv [16]byte
	binary.BigEndian.PutUint64(iv[8:], mediaSeq)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	padLen := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := make([]byte, len(plaintext)+padLen)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(ct, padded)
	return ct
}
