package conformance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"github.com/wentf9/kakera/internal/routeprefix"
)

const (
	testRPCSecret    = "conformance-secret-token"
	testBuildVersion = "1.37.0-Kakera"
	testPollTimeout  = 15 * time.Second
	testPollInterval = 15 * time.Millisecond
)

type envOptions struct {
	secret                 string
	corsAllowOrigin        string
	maxConcurrentDownloads int
	progressFlushInterval  time.Duration
	allowShutdown          bool
	onShutdown             func(force bool)
	useTempDir             bool
	disableBT              bool
	extraEngines           []ports.ProtocolEngine
	disableIPv6            bool
	disableGlobalConfig    bool
	globalConfig           compat.GlobalConfigBridge
	initialConfig          *compat.GlobalConfigSnapshot
	lockedConfigKeys       []string
	readOnlyConfigKeys     []string
	customFS               ports.ScopedRootFS
	reuseStateDir          pathalg.LocalDir
	reuseDownloadDir       pathalg.LocalDir
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type rpcErrObj struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcEnvelope struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  jsontext.Value `json:"result"`
	Error   *rpcErrObj     `json:"error"`
}

type recordedHTTPReq struct {
	Method  string
	Path    string
	Headers http.Header
}

type staticRoute struct {
	payload            []byte
	etag               string
	contentDisposition string
}

type gatedRoute struct {
	payload         []byte
	etag            string
	prefixBytes     int64
	releaseCh       chan struct{}
	prefixDelivered chan struct{}
	prefixOnce      sync.Once
	releaseOnce     sync.Once
}

func (g *gatedRoute) release() {
	g.releaseOnce.Do(func() { close(g.releaseCh) })
}

func (g *gatedRoute) markPrefixDelivered() {
	g.prefixOnce.Do(func() { close(g.prefixDelivered) })
}

func (g *gatedRoute) isReleased() bool {
	select {
	case <-g.releaseCh:
		return true
	default:
		return false
	}
}

func (g *gatedRoute) waitPrefix(t *testing.T, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-g.prefixDelivered:
	case <-timer.C:
		t.Fatal("timed out waiting for gated route prefix delivery")
	}
}

type fileServerFixture struct {
	srv      *httptest.Server
	mu       sync.RWMutex
	statics  map[string]*staticRoute
	gated    map[string]*gatedRoute
	recorded []recordedHTTPReq
}

func newFileServerFixture() *fileServerFixture {
	f := &fileServerFixture{
		statics: make(map[string]*staticRoute),
		gated:   make(map[string]*gatedRoute),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	return f
}

func (f *fileServerFixture) url(path string) string {
	return f.srv.URL + path
}

func (f *fileServerFixture) addStatic(path string, payload []byte, contentDisposition string) string {
	f.mu.Lock()
	f.statics[path] = &staticRoute{
		payload:            payload,
		etag:               `"` + sha256Hex(payload)[:16] + `"`,
		contentDisposition: contentDisposition,
	}
	f.mu.Unlock()
	return f.url(path)
}

func (f *fileServerFixture) addGated(path string, payload []byte, prefixBytes int64) (string, *gatedRoute) {
	g := &gatedRoute{
		payload:         payload,
		etag:            `"` + sha256Hex(payload)[:16] + `"`,
		prefixBytes:     prefixBytes,
		releaseCh:       make(chan struct{}),
		prefixDelivered: make(chan struct{}),
	}
	f.mu.Lock()
	f.gated[path] = g
	f.mu.Unlock()
	return f.url(path), g
}

func (f *fileServerFixture) recordedFor(path string) []recordedHTTPReq {
	f.mu.RLock()
	defer f.mu.RUnlock()
	var out []recordedHTTPReq
	for _, rec := range f.recorded {
		if rec.Path == path {
			out = append(out, rec)
		}
	}
	return out
}

func (f *fileServerFixture) releaseAll() {
	f.mu.RLock()
	routes := make([]*gatedRoute, 0, len(f.gated))
	for _, g := range f.gated {
		routes = append(routes, g)
	}
	f.mu.RUnlock()
	for _, g := range routes {
		g.release()
	}
}

func (f *fileServerFixture) close() {
	f.releaseAll()
	f.srv.Close()
}

func (f *fileServerFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.recorded = append(f.recorded, recordedHTTPReq{
		Method:  r.Method,
		Path:    r.URL.Path,
		Headers: r.Header.Clone(),
	})
	st := f.statics[r.URL.Path]
	gt := f.gated[r.URL.Path]
	f.mu.Unlock()

	if st != nil {
		serveStaticRoute(w, r, st)
		return
	}
	if gt != nil {
		serveGatedRoute(w, r, gt)
		return
	}
	http.NotFound(w, r)
}

func serveStaticRoute(w http.ResponseWriter, r *http.Request, st *staticRoute) {
	w.Header().Set("ETag", st.etag)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	if st.contentDisposition != "" {
		w.Header().Set("Content-Disposition", st.contentDisposition)
	}
	http.ServeContent(w, r, filepath.Base(r.URL.Path), time.Unix(1700000000, 0), bytes.NewReader(st.payload))
}

func serveGatedRoute(w http.ResponseWriter, r *http.Request, g *gatedRoute) {
	total := int64(len(g.payload))
	w.Header().Set("ETag", g.etag)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	start, end, isPartial, err := parseSingleByteRange(r.Header.Get("Range"), total)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	span := end - start
	w.Header().Set("Content-Length", strconv.FormatInt(span, 10))
	if isPartial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, total))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	streamGatedSpan(w, r, flusher, g, start, end)
}

func streamGatedSpan(
	w http.ResponseWriter,
	r *http.Request,
	flusher http.Flusher,
	g *gatedRoute,
	start, end int64,
) {
	if g.isReleased() {
		_, _ = w.Write(g.payload[start:end])
		return
	}
	pos := start
	if start == 0 && g.prefixBytes > 0 {
		prefixEnd := min(end, g.prefixBytes)
		if err := writeChunked(w, flusher, g.payload[pos:prefixEnd]); err != nil {
			return
		}
		pos = prefixEnd
		g.markPrefixDelivered()
	}
	if pos >= end {
		return
	}
	select {
	case <-g.releaseCh:
	case <-r.Context().Done():
		return
	}
	if pos < end {
		_ = writeChunked(w, flusher, g.payload[pos:end])
	}
}

func writeChunked(w io.Writer, flusher http.Flusher, data []byte) error {
	const chunk = 32 << 10
	for len(data) > 0 {
		n := min(len(data), chunk)
		if _, err := w.Write(data[:n]); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		data = data[n:]
	}
	return nil
}

func parseSingleByteRange(hdr string, total int64) (start, end int64, partial bool, err error) {
	trimmed := strings.TrimSpace(hdr)
	if trimmed == "" {
		return 0, total, false, nil
	}
	spec, hasPrefix := strings.CutPrefix(trimmed, "bytes=")
	if !hasPrefix || strings.Contains(spec, ",") {
		return 0, 0, false, fmt.Errorf("unsupported Range header %q", hdr)
	}
	startStr, endStr, hasDash := strings.Cut(strings.TrimSpace(spec), "-")
	if !hasDash || startStr == "" {
		return 0, 0, false, fmt.Errorf("malformed Range header %q", hdr)
	}
	s, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || s < 0 || s >= total {
		return 0, 0, false, fmt.Errorf("invalid range start %q: %w", startStr, err)
	}
	if strings.TrimSpace(endStr) == "" {
		return s, total, true, nil
	}
	eIncl, err := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err != nil || eIncl < s {
		return 0, 0, false, fmt.Errorf("invalid range end %q: %w", endStr, err)
	}
	return s, min(eIncl+1, total), true, nil
}

type conformanceEnv struct {
	t           *testing.T
	sfs         *osfs.ScopedFS
	stateDir    pathalg.LocalDir
	downloadDir pathalg.LocalDir
	tempDir     algebraic.Option[pathalg.LocalDir]
	store       *sqlite.Store
	fetcher     *hosthttp.Fetcher
	btEng       *bt.Engine
	eng         *engine.Engine
	cfgBridge   *testGlobalConfigBridge
	rpcHandler  *aria2rpc.Handler
	gwSrv       *httpserver.Server
	httpSrv     *httptest.Server
	fileSrv     *fileServerFixture
	transport   *http.Transport
	httpClient  *http.Client
	logBuf      *lockedBuffer
	secret      string
	closed      bool
}

func newConformanceEnv(t *testing.T, opts envOptions) *conformanceEnv {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir, tempDir := prepareEnvDirsWithOpts(t, sfs, opts)
	store := openEnvStore(t, ctx, sfs, stateDir)
	eng, fetcher, btEng := startEnvEngine(t, ctx, sfs, store, downloadDir, tempDir, opts)
	cfgBridge, bridgeIface := buildEnvGlobalConfigBridge(t, eng, sfs, downloadDir, tempDir, opts)
	rpcHandler, gwSrv, logBuf := startEnvRPCServer(t, eng, bridgeIface, opts)

	httpSrv := httptest.NewServer(gwSrv.Handler())
	fileSrv := newFileServerFixture()
	tr := &http.Transport{}
	return &conformanceEnv{
		t:           t,
		sfs:         sfs,
		stateDir:    stateDir,
		downloadDir: downloadDir,
		tempDir:     tempDir,
		store:       store,
		fetcher:     fetcher,
		btEng:       btEng,
		eng:         eng,
		cfgBridge:   cfgBridge,
		rpcHandler:  rpcHandler,
		gwSrv:       gwSrv,
		httpSrv:     httpSrv,
		fileSrv:     fileSrv,
		transport:   tr,
		httpClient:  &http.Client{Transport: tr, Timeout: 10 * time.Second},
		logBuf:      logBuf,
		secret:      opts.secret,
	}
}

func prepareEnvDirs(t *testing.T, sfs *osfs.ScopedFS) (stateDir, downloadDir pathalg.LocalDir) {
	t.Helper()
	stateDir, downloadDir, _ = prepareEnvDirsWithOpts(t, sfs, envOptions{})
	return stateDir, downloadDir
}

func prepareEnvDirsWithOpts(
	t *testing.T,
	sfs *osfs.ScopedFS,
	opts envOptions,
) (stateDir, downloadDir pathalg.LocalDir, tempDir algebraic.Option[pathalg.LocalDir]) {
	t.Helper()
	base := t.TempDir()
	stateDir = opts.reuseStateDir
	if !stateDir.IsValid() {
		var err error
		stateDir, err = osfs.ResolveLocalDir(filepath.Join(base, "state"))
		if err != nil {
			t.Fatalf("ResolveLocalDir(state): %v", err)
		}
	}
	downloadDir = opts.reuseDownloadDir
	if !downloadDir.IsValid() {
		var err error
		downloadDir, err = osfs.ResolveLocalDir(filepath.Join(base, "downloads"))
		if err != nil {
			t.Fatalf("ResolveLocalDir(downloads): %v", err)
		}
	}
	if err := sfs.EnsureRoot(downloadDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(downloads): %v", err)
	}
	if opts.useTempDir {
		td, err := osfs.ResolveLocalDir(filepath.Join(base, "temp"))
		if err != nil {
			t.Fatalf("ResolveLocalDir(temp): %v", err)
		}
		if err := sfs.EnsureRoot(td, 0o755); err != nil {
			t.Fatalf("EnsureRoot(temp): %v", err)
		}
		tempDir = algebraic.Some(td)
	}
	return stateDir, downloadDir, tempDir
}

func openEnvStore(t *testing.T, ctx context.Context, sfs *osfs.ScopedFS, stateDir pathalg.LocalDir) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: stateDir})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	return store
}

func startEnvEngine(
	t *testing.T,
	ctx context.Context,
	sfs *osfs.ScopedFS,
	store *sqlite.Store,
	downloadDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
	opts envOptions,
) (*engine.Engine, *hosthttp.Fetcher, *bt.Engine) {
	t.Helper()
	clk := sys.NewRealClock()
	ent := sys.NewCryptoEntropy()
	engineFS := ports.ScopedRootFS(sfs)
	if opts.customFS != nil {
		engineFS = opts.customFS
	}
	sinkFactory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           sfs,
		Clock:        clk,
		FlushTimeout: 25 * time.Millisecond,
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("disk.NewSinkFactory: %v", err)
	}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		_ = store.Close()
		t.Fatalf("hosthttp.NewFetcher: %v", err)
	}
	btEng, extraEngines := buildEnvExtraEngines(t, sfs, clk, store, fetcher, opts)
	globalOpts := option.DefaultGlobalOptions()
	if opts.maxConcurrentDownloads > 0 {
		globalOpts.MaxConcurrentDownloads = opts.maxConcurrentDownloads
	}
	flushInterval := opts.progressFlushInterval
	if flushInterval == 0 {
		flushInterval = 50 * time.Millisecond
	}
	eng, err := engine.New(engine.Config{
		Repo:                  store,
		FS:                    engineFS,
		Clock:                 clk,
		Entropy:               ent,
		DefaultTargetDir:      downloadDir,
		DefaultTempDir:        tempDir,
		RangeFetcher:          fetcher,
		DiskSinkFactory:       sinkFactory,
		ExtraEngines:          extraEngines,
		GlobalOptions:         algebraic.Some(globalOpts),
		ProgressFlushInterval: flushInterval,
		RangeStealConfig: engine.RangeStealConfig{
			ProgressInterval: 25 * time.Millisecond,
		},
	})
	if err != nil {
		if btEng != nil {
			_ = btEng.CloseContext(ctx)
		}
		_ = fetcher.Close()
		_ = store.Close()
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Bootstrap(ctx); err != nil {
		_ = eng.Close(ctx)
		if btEng != nil {
			_ = btEng.CloseContext(ctx)
		}
		_ = fetcher.Close()
		_ = store.Close()
		t.Fatalf("engine.Bootstrap: %v", err)
	}
	return eng, fetcher, btEng
}

func buildEnvExtraEngines(
	t *testing.T,
	sfs *osfs.ScopedFS,
	clk ports.Clock,
	store *sqlite.Store,
	fetcher *hosthttp.Fetcher,
	opts envOptions,
) (*bt.Engine, []ports.ProtocolEngine) {
	t.Helper()
	extra := make([]ports.ProtocolEngine, 0, 1+len(opts.extraEngines))
	var btEng *bt.Engine
	if !opts.disableBT {
		var err error
		btEng, err = bt.NewEngine(bt.Config{
			FS:                      sfs,
			Clock:                   clk,
			ListenHost:              "127.0.0.1",
			ListenPort:              0,
			EnableDHT:               false,
			EnablePEX:               false,
			EnableLPD:               false,
			NoDefaultPortForwarding: true,
			DisableIPv6:             true,
			DisableUTP:              true,
		})
		if err != nil {
			_ = fetcher.Close()
			_ = store.Close()
			t.Fatalf("bt.NewEngine: %v", err)
		}
		extra = append(extra, btEng)
	}
	extra = append(extra, opts.extraEngines...)
	return btEng, extra
}

func buildEnvGlobalConfigBridge(
	t *testing.T,
	eng *engine.Engine,
	sfs *osfs.ScopedFS,
	downloadDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
	opts envOptions,
) (*testGlobalConfigBridge, compat.GlobalConfigBridge) {
	t.Helper()
	if opts.disableGlobalConfig {
		return nil, nil
	}
	if opts.globalConfig != nil {
		b, _ := opts.globalConfig.(*testGlobalConfigBridge)
		return b, opts.globalConfig
	}
	var snap compat.GlobalConfigSnapshot
	if opts.initialConfig != nil {
		snap = opts.initialConfig.Clone()
	} else {
		snap = compat.GlobalConfigSnapshot{
			DisableIPv6: opts.disableIPv6,
			BTEnabled:   !opts.disableBT,
		}
	}
	snap.Dir = downloadDir.Raw()
	if td, ok := tempDir.Get(); ok {
		snap.TempDir = td.Raw()
	} else if opts.initialConfig == nil {
		snap.TempDir = ""
	}
	bridge := newTestGlobalConfigBridge(t, eng, sfs, snap, opts.lockedConfigKeys, opts.readOnlyConfigKeys)
	return bridge, bridge
}

func startEnvRPCServer(
	t *testing.T,
	eng *engine.Engine,
	globalCfg compat.GlobalConfigBridge,
	opts envOptions,
) (*aria2rpc.Handler, *httpserver.Server, *lockedBuffer) {
	t.Helper()
	logBuf := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var sec secret.Box
	if opts.secret != "" {
		sec = secret.New(opts.secret)
	}
	corsOrigin := opts.corsAllowOrigin
	if corsOrigin == "" {
		corsOrigin = aria2rpc.DefaultCORSAllowOrigin
	}
	rpcHandler, err := aria2rpc.NewHandler(aria2rpc.Config{
		Engine:          eng,
		GlobalConfig:    globalCfg,
		Credentials:     compat.Credentials{Password: sec},
		CORSAllowOrigin: corsOrigin,
		BuildVersion:    testBuildVersion,
		Logger:          logger,
		AllowShutdown:   opts.allowShutdown,
		OnShutdown:      opts.onShutdown,
		DisableIPv6:     opts.disableIPv6,
	})
	if err != nil {
		t.Fatalf("aria2rpc.NewHandler: %v", err)
	}
	gwSrv, err := httpserver.NewServer(httpserver.Config{
		CORSAllowOrigin: corsOrigin,
		Logger:          logger,
		CompatMounts: []httpserver.CompatMount{{
			Name:           "aria2",
			Prefix:         aria2rpc.DefaultPathPrefix,
			IntrinsicRoute: routeprefix.Aria2IntrinsicRoute,
			Handler:        rpcHandler,
		}},
	})
	if err != nil {
		_ = rpcHandler.Shutdown(context.Background())
		t.Fatalf("httpserver.NewServer: %v", err)
	}
	return rpcHandler, gwSrv, logBuf
}

func (e *conformanceEnv) close() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	e.fileSrv.releaseAll()
	e.transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.rpcHandler.Shutdown(ctx); err != nil {
		e.t.Errorf("aria2rpc.Shutdown: %v", err)
	}
	if err := e.gwSrv.Shutdown(ctx); err != nil {
		e.t.Errorf("httpserver.Shutdown: %v", err)
	}
	e.httpSrv.Close()
	if err := e.eng.Close(ctx); err != nil {
		e.t.Errorf("engine.Close: %v", err)
	}
	if e.btEng != nil {
		if err := e.btEng.CloseContext(ctx); err != nil {
			e.t.Errorf("btEng.CloseContext: %v", err)
		}
	}
	if err := e.fetcher.Close(); err != nil {
		e.t.Errorf("fetcher.Close: %v", err)
	}
	if err := e.store.Close(); err != nil {
		e.t.Errorf("sqlite.Close: %v", err)
	}
	e.fileSrv.close()
}

func (e *conformanceEnv) rpcURL() string {
	return e.httpSrv.URL + aria2rpc.DefaultPathPrefix + "/jsonrpc"
}

func (e *conformanceEnv) wsURL() string {
	return "ws" + strings.TrimPrefix(e.httpSrv.URL, "http") + aria2rpc.DefaultPathPrefix + "/jsonrpc"
}

func (e *conformanceEnv) healthzURL() string {
	return e.httpSrv.URL + "/healthz"
}

func (e *conformanceEnv) tokenParam() string {
	return "token:" + e.secret
}

func (e *conformanceEnv) postRaw(body string) (int, http.Header, []byte) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.rpcURL(), strings.NewReader(body))
	if err != nil {
		e.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.httpClient.Do(req)
	if err != nil {
		e.t.Fatalf("POST /jsonrpc: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("ReadAll response: %v", err)
	}
	return resp.StatusCode, resp.Header.Clone(), raw
}

func (e *conformanceEnv) postJSON(payload any) (int, http.Header, []byte) {
	e.t.Helper()
	raw, err := jsonv2.Marshal(payload)
	if err != nil {
		e.t.Fatalf("marshal RPC payload: %v", err)
	}
	return e.postRaw(string(raw))
}

func callRPC[T any](e *conformanceEnv, id any, method string, params ...any) T {
	e.t.Helper()
	allParams := make([]any, 0, len(params)+1)
	if e.secret != "" && strings.HasPrefix(method, "aria2.") {
		allParams = append(allParams, e.tokenParam())
	}
	allParams = append(allParams, params...)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  allParams,
	}
	code, _, body := e.postJSON(req)
	if code != http.StatusOK {
		e.t.Fatalf("%s HTTP status = %d, body=%s", method, code, string(body))
	}
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(body, &env); err != nil {
		e.t.Fatalf("%s unmarshal envelope: %v (body=%s)", method, err, string(body))
	}
	if env.Error != nil {
		e.t.Fatalf("%s unexpected RPC error: %+v", method, env.Error)
	}
	var out T
	if err := jsonv2.Unmarshal(env.Result, &out); err != nil {
		e.t.Fatalf("%s unmarshal result %s: %v", method, string(env.Result), err)
	}
	return out
}

func callRPCExpectError(e *conformanceEnv, id any, method string, params ...any) rpcErrObj {
	e.t.Helper()
	allParams := make([]any, 0, len(params)+1)
	if e.secret != "" && strings.HasPrefix(method, "aria2.") {
		allParams = append(allParams, e.tokenParam())
	}
	allParams = append(allParams, params...)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  allParams,
	}
	code, _, body := e.postJSON(req)
	if code != http.StatusBadRequest {
		e.t.Fatalf("%s HTTP status = %d, want 400, body=%s", method, code, string(body))
	}
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(body, &env); err != nil {
		e.t.Fatalf("%s unmarshal envelope: %v (body=%s)", method, err, string(body))
	}
	if env.Error == nil {
		e.t.Fatalf("%s expected RPC error, got success result=%s", method, string(env.Result))
	}
	return *env.Error
}

func (e *conformanceEnv) waitStatus(gid, wantStatus string, timeout time.Duration) map[string]any {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	var last map[string]any
	for {
		last = callRPC[map[string]any](e, "poll", "aria2.tellStatus", gid)
		if last["status"] == wantStatus {
			return last
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for gid %s status=%q; last=%+v", gid, wantStatus, last)
		}
		<-ticker.C
	}
}

func (e *conformanceEnv) waitCompletedAtLeast(gid string, minBytes int64, timeout time.Duration) map[string]any {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	var last map[string]any
	for {
		last = callRPC[map[string]any](e, "poll-bytes", "aria2.tellStatus", gid)
		if raw, ok := last["completedLength"].(string); ok {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= minBytes {
				return last
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for gid %s completedLength>=%d; last=%+v", gid, minBytes, last)
		}
		<-ticker.C
	}
}

func (e *conformanceEnv) readDownloadedFile(rel string) ([]byte, string) {
	e.t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(rel, osfs.HostLocalPathFlavor())
	if err != nil {
		e.t.Fatalf("ParseLocalRootedDestFor(%q): %v", rel, err)
	}
	var data []byte
	if err := e.sfs.WithRoot(e.downloadDir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	}); err != nil {
		e.t.Fatalf("read downloaded file %q: %v", rel, err)
	}
	return data, sha256Hex(data)
}

func makeDeterministicPayload(seed byte, size int) []byte {
	out := make([]byte, size)
	for i := range size {
		out[i] = seed*31 + byte(i) ^ byte(i>>8) ^ byte(i>>16)
	}
	return out
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func unwrapMulticallItem[T any](t *testing.T, raw jsontext.Value) T {
	t.Helper()
	if raw.Kind() != '[' {
		t.Fatalf("expected multicall success item wrapped in 1-element array, got %s", string(raw))
	}
	var arr []T
	if err := jsonv2.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("unmarshal multicall item %s: %v", string(raw), err)
	}
	if len(arr) != 1 {
		t.Fatalf("expected 1-element multicall array, got len=%d (%s)", len(arr), string(raw))
	}
	return arr[0]
}

// testGlobalConfigBridge implements compat.GlobalConfigBridge for conformance harnesses,
// enforcing locked/read-only/privileged checks and atomic Engine GlobalOptions synchronization.
type testGlobalConfigBridge struct {
	mu         sync.Mutex
	eng        *engine.Engine
	sfs        *osfs.ScopedFS
	snap       compat.GlobalConfigSnapshot
	locked     map[string]bool
	readOnly   map[string]bool
	applyCalls int
	closed     bool
}

var _ compat.GlobalConfigBridge = (*testGlobalConfigBridge)(nil)

func newTestGlobalConfigBridge(
	t *testing.T,
	eng *engine.Engine,
	sfs *osfs.ScopedFS,
	initial compat.GlobalConfigSnapshot,
	lockedKeys, readOnlyKeys []string,
) *testGlobalConfigBridge {
	t.Helper()
	snap := initial.Clone()
	if eng != nil {
		engSnap, err := eng.RuntimeConfig().GlobalOptions(context.Background())
		if err != nil {
			t.Fatalf("RuntimeConfig.GlobalOptions: %v", err)
		}
		snap.Download = engSnap.Options.Clone()
		if snap.Dir == "" {
			snap.Dir = engSnap.DefaultTargetDir.Raw()
		}
		if snap.TempDir == "" {
			if td, ok := engSnap.DefaultTempDir.Get(); ok {
				snap.TempDir = td.Raw()
			}
		}
	}
	locked := make(map[string]bool, len(lockedKeys))
	for _, k := range lockedKeys {
		locked[k] = true
	}
	ro := make(map[string]bool, len(readOnlyKeys))
	for _, k := range readOnlyKeys {
		ro[k] = true
	}
	return &testGlobalConfigBridge{
		eng:      eng,
		sfs:      sfs,
		snap:     snap,
		locked:   locked,
		readOnly: ro,
	}
}

func (b *testGlobalConfigBridge) unlockKey(key string) {
	b.mu.Lock()
	delete(b.locked, key)
	b.mu.Unlock()
}

func (b *testGlobalConfigBridge) applyCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applyCalls
}

func (b *testGlobalConfigBridge) Snapshot(ctx context.Context) (compat.GlobalConfigSnapshot, error) {
	if ctx != nil && ctx.Err() != nil {
		return compat.GlobalConfigSnapshot{}, ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return compat.GlobalConfigSnapshot{}, compat.ErrConfigBridgeClosed
	}
	out := b.snap.Clone()
	if b.eng != nil {
		engSnap, err := b.eng.RuntimeConfig().GlobalOptions(ctx)
		if err != nil {
			if errors.Is(err, engine.ErrEngineClosed) {
				return compat.GlobalConfigSnapshot{}, compat.ErrConfigBridgeClosed
			}
			return compat.GlobalConfigSnapshot{}, err
		}
		out.Download = engSnap.Options.Clone()
		out.Dir = engSnap.DefaultTargetDir.Raw()
		if td, ok := engSnap.DefaultTempDir.Get(); ok {
			out.TempDir = td.Raw()
		} else {
			out.TempDir = ""
		}
	}
	return out, nil
}

func (b *testGlobalConfigBridge) ApplyPatch(
	ctx context.Context,
	patch compat.GlobalConfigPatch,
	_ bool,
	callerAuthenticated bool,
) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return compat.ErrConfigBridgeClosed
	}
	if patch.IsEmpty() {
		return nil
	}
	b.applyCalls++

	nextSnap := b.snap.Clone()
	engSnap, err := b.loadEngineSnapshotLocked(ctx, &nextSnap)
	if err != nil {
		return err
	}
	engDirty, err := b.stagePatchLocked(&nextSnap, &engSnap, patch, callerAuthenticated)
	if err != nil {
		return err
	}
	if err := nextSnap.Download.Validate(); err != nil {
		return fmt.Errorf("%w: %w", compat.ErrConfigInvalid, err)
	}
	if engDirty && b.eng != nil {
		engSnap.Options = nextSnap.Download.Clone()
		if err := b.eng.RuntimeConfig().ApplyGlobalOptions(ctx, engSnap); err != nil {
			if errors.Is(err, engine.ErrEngineClosed) {
				return compat.ErrConfigBridgeClosed
			}
			return fmt.Errorf("%w: %w", compat.ErrConfigInvalid, err)
		}
	}
	b.snap = nextSnap
	return nil
}

func (b *testGlobalConfigBridge) loadEngineSnapshotLocked(
	ctx context.Context,
	nextSnap *compat.GlobalConfigSnapshot,
) (engine.GlobalRuntimeSnapshot, error) {
	if b.eng == nil {
		return engine.GlobalRuntimeSnapshot{}, nil
	}
	engSnap, err := b.eng.RuntimeConfig().GlobalOptions(ctx)
	if err != nil {
		if errors.Is(err, engine.ErrEngineClosed) {
			return engine.GlobalRuntimeSnapshot{}, compat.ErrConfigBridgeClosed
		}
		return engine.GlobalRuntimeSnapshot{}, err
	}
	nextSnap.Download = engSnap.Options.Clone()
	return engSnap, nil
}

func (b *testGlobalConfigBridge) stagePatchLocked(
	nextSnap *compat.GlobalConfigSnapshot,
	engSnap *engine.GlobalRuntimeSnapshot,
	patch compat.GlobalConfigPatch,
	callerAuthenticated bool,
) (bool, error) {
	engDirty := false
	for _, k := range patch.Keys() {
		if err := b.checkKeyWritePolicyLocked(k, callerAuthenticated); err != nil {
			return false, err
		}
		raw, _ := patch.Get(k)
		dirty, err := applyTestBridgeKey(nextSnap, engSnap, b.sfs, k, raw)
		if err != nil {
			return false, err
		}
		if dirty {
			engDirty = true
		}
	}
	return engDirty, nil
}

func (b *testGlobalConfigBridge) checkKeyWritePolicyLocked(k string, callerAuthenticated bool) error {
	if b.locked[k] {
		return fmt.Errorf("%w: %s is locked", compat.ErrConfigLocked, k)
	}
	if b.readOnly[k] {
		return fmt.Errorf("%w: %s is read-only", compat.ErrConfigReadOnly, k)
	}
	if !callerAuthenticated && isPrivilegedTestBridgeKey(k) {
		return fmt.Errorf("%w: %s requires authentication", compat.ErrConfigForbidden, k)
	}
	return nil
}

func isPrivilegedTestBridgeKey(k string) bool {
	return k == "log.file" || strings.HasPrefix(k, "hooks.")
}

func applyTestBridgeKey(
	snap *compat.GlobalConfigSnapshot,
	engSnap *engine.GlobalRuntimeSnapshot,
	sfs *osfs.ScopedFS,
	k string,
	raw jsontext.Value,
) (bool, error) {
	if matched, err := applyTestBridgeDownloadTransferKey(&snap.Download, k, raw); matched || err != nil {
		return matched, err
	}
	if matched, err := applyTestBridgeDownloadBehaviorKey(&snap.Download, k, raw); matched || err != nil {
		return matched, err
	}
	if matched, dirty, err := applyTestBridgeStorageNetKey(snap, engSnap, sfs, k, raw); matched || err != nil {
		return dirty, err
	}
	if matched, err := applyTestBridgeBTHookKey(snap, k, raw); matched || err != nil {
		return false, err
	}
	return false, fmt.Errorf("%w: unknown config key %q", compat.ErrConfigInvalid, k)
}

func unmarshalBridgeVal[T any](k string, raw jsontext.Value, dst *T) error {
	if err := jsonv2.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: decode %s: %w", compat.ErrConfigInvalid, k, err)
	}
	return nil
}

func applyTestBridgeDownloadTransferKey(dl *option.GlobalOptions, k string, raw jsontext.Value) (bool, error) {
	switch k {
	case "download.max_overall_download_limit":
		return true, unmarshalBridgeVal(k, raw, &dl.MaxOverallDownloadLimit)
	case "download.max_overall_upload_limit":
		return true, unmarshalBridgeVal(k, raw, &dl.MaxOverallUploadLimit)
	case "download.max_concurrent_downloads":
		return true, unmarshalBridgeVal(k, raw, &dl.MaxConcurrentDownloads)
	case "download.max_connection_per_server":
		return true, unmarshalBridgeVal(k, raw, &dl.MaxConnectionPerServer)
	case "download.split":
		return true, unmarshalBridgeVal(k, raw, &dl.Split)
	case "download.min_split_size":
		return true, unmarshalBridgeVal(k, raw, &dl.MinSplitSize)
	case "download.max_download_limit":
		return true, unmarshalBridgeVal(k, raw, &dl.MaxDownloadLimit)
	case "download.max_upload_limit":
		return true, unmarshalBridgeVal(k, raw, &dl.MaxUploadLimit)
	case "download.lowest_speed_limit":
		return true, unmarshalBridgeVal(k, raw, &dl.LowestSpeedLimit)
	case "download.max_tries":
		return true, unmarshalBridgeVal(k, raw, &dl.MaxTries)
	case "download.retry_wait":
		return true, unmarshalBridgeVal(k, raw, &dl.RetryWait)
	case "download.timeout":
		return true, unmarshalBridgeVal(k, raw, &dl.Timeout)
	case "download.connect_timeout":
		return true, unmarshalBridgeVal(k, raw, &dl.ConnectTimeout)
	default:
		return false, nil
	}
}

func applyTestBridgeDownloadBehaviorKey(dl *option.GlobalOptions, k string, raw jsontext.Value) (bool, error) {
	switch k {
	case "download.header":
		var hdrs []string
		if err := unmarshalBridgeVal(k, raw, &hdrs); err != nil {
			return true, err
		}
		dl.Header = slices.Clone(hdrs)
		return true, nil
	case "download.user_agent":
		return true, unmarshalBridgeVal(k, raw, &dl.UserAgent)
	case "download.referer":
		return true, unmarshalBridgeVal(k, raw, &dl.Referer)
	case "download.seed_ratio":
		return true, unmarshalBridgeVal(k, raw, &dl.SeedRatio)
	case "download.seed_time":
		return true, unmarshalBridgeVal(k, raw, &dl.SeedTime)
	case "download.auto_file_renaming":
		return true, unmarshalBridgeVal(k, raw, &dl.AutoFileRenaming)
	case "download.allow_overwrite":
		return true, unmarshalBridgeVal(k, raw, &dl.AllowOverwrite)
	case "download.continue":
		return true, unmarshalBridgeVal(k, raw, &dl.Continue)
	case "download.check_certificate":
		return true, unmarshalBridgeVal(k, raw, &dl.CheckCertificate)
	case "download.bt_sequential":
		return true, unmarshalBridgeVal(k, raw, &dl.SequentialDownload)
	default:
		return false, nil
	}
}

func applyTestBridgeStorageNetKey(
	snap *compat.GlobalConfigSnapshot,
	engSnap *engine.GlobalRuntimeSnapshot,
	sfs *osfs.ScopedFS,
	k string,
	raw jsontext.Value,
) (matched, engDirty bool, err error) {
	switch k {
	case "storage.dir":
		var s string
		if err := unmarshalBridgeVal(k, raw, &s); err != nil {
			return true, false, err
		}
		parsed, err := pathalg.ParseLocalDirFor(s, sfs.LocalPathFlavor())
		if err != nil {
			return true, false, fmt.Errorf("%w: %w", compat.ErrConfigInvalidPath, err)
		}
		snap.Dir = parsed.Raw()
		engSnap.DefaultTargetDir = parsed
		return true, true, nil
	case "storage.temp_dir":
		var s string
		if err := unmarshalBridgeVal(k, raw, &s); err != nil {
			return true, false, err
		}
		if s == "" {
			snap.TempDir = ""
			engSnap.DefaultTempDir = algebraic.None[pathalg.LocalDir]()
			return true, true, nil
		}
		parsed, err := pathalg.ParseLocalDirFor(s, sfs.LocalPathFlavor())
		if err != nil {
			return true, false, fmt.Errorf("%w: %w", compat.ErrConfigInvalidPath, err)
		}
		snap.TempDir = parsed.Raw()
		engSnap.DefaultTempDir = algebraic.Some(parsed)
		return true, true, nil
	case "storage.disk_buffer_budget":
		return true, false, unmarshalBridgeVal(k, raw, &snap.DiskBufferBudget)
	case "proxy.all_proxy":
		return true, false, unmarshalBridgeVal(k, raw, &snap.AllProxy)
	case "proxy.no_proxy":
		return true, false, unmarshalBridgeVal(k, raw, &snap.NoProxy)
	case "log.level":
		return true, false, unmarshalBridgeVal(k, raw, &snap.LogLevel)
	case "log.file":
		return true, false, unmarshalBridgeVal(k, raw, &snap.LogFile)
	case "network.dns_servers":
		return true, false, unmarshalBridgeVal(k, raw, &snap.DNSServers)
	case "network.ip_preference":
		var pref string
		if err := unmarshalBridgeVal(k, raw, &pref); err != nil {
			return true, false, err
		}
		snap.DisableIPv6 = pref == "ipv4_only"
		return true, false, nil
	default:
		return false, false, nil
	}
}

func applyTestBridgeBTHookKey(snap *compat.GlobalConfigSnapshot, k string, raw jsontext.Value) (bool, error) {
	switch k {
	case "bt.listen_port":
		return true, unmarshalBridgeVal(k, raw, &snap.BTListenPort)
	case "bt.enable_dht":
		return true, unmarshalBridgeVal(k, raw, &snap.BTEnableDHT)
	case "bt.enable_pex":
		return true, unmarshalBridgeVal(k, raw, &snap.BTEnablePEX)
	case "bt.enable_lpd":
		return true, unmarshalBridgeVal(k, raw, &snap.BTEnableLPD)
	case "bt.peer_id_prefix":
		return true, unmarshalBridgeVal(k, raw, &snap.BTPeerIDPrefix)
	case "bt.user_agent":
		return true, unmarshalBridgeVal(k, raw, &snap.BTUserAgent)
	case "hooks.on_download_start":
		return true, unmarshalBridgeVal(k, raw, &snap.OnDownloadStart)
	case "hooks.on_download_pause":
		return true, unmarshalBridgeVal(k, raw, &snap.OnDownloadPause)
	case "hooks.on_download_stop":
		return true, unmarshalBridgeVal(k, raw, &snap.OnDownloadStop)
	case "hooks.on_download_complete":
		return true, unmarshalBridgeVal(k, raw, &snap.OnDownloadComplete)
	case "hooks.on_download_error":
		return true, unmarshalBridgeVal(k, raw, &snap.OnDownloadError)
	case "hooks.on_bt_download_complete":
		return true, unmarshalBridgeVal(k, raw, &snap.OnBTDownloadComplete)
	default:
		return false, nil
	}
}
