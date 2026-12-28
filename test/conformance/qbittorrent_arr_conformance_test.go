package conformance

import (
	"bytes"
	"cmp"
	"context"
	jsonv2 "encoding/json/v2"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/routeprefix"
)

const (
	qbTestUser     = "arr"
	qbTestPass     = "qb-dedicated-pass-99"
	qbTestWebUIStr = "Kakera-qb-webui-ok"
)

type qbFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *qbFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *qbFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type qbConformanceEnv struct {
	t           *testing.T
	sfs         *osfs.ScopedFS
	stateDir    pathalg.LocalDir
	downloadDir pathalg.LocalDir
	store       *sqlite.Store
	fetcher     *hosthttp.Fetcher
	btEng       *bt.Engine
	eng         *engine.Engine
	cfgBridge   *testGlobalConfigBridge
	apiHandler  *api.Handler
	qbHandler   *qbittorrent.Handler
	gwSrv       *httpserver.Server
	httpSrv     *httptest.Server
	fileSrv     *fileServerFixture
	transport   *http.Transport
	httpClient  *http.Client
	clock       *qbFakeClock
	closed      bool
}

type qbClient struct {
	t       *testing.T
	baseURL string
	prefix  string
	client  *http.Client
	sid     string
}

type qbPrefsDTO struct {
	SavePath              string  `json:"save_path"`
	DLLimit               int64   `json:"dl_limit"`
	UPLimit               int64   `json:"up_limit"`
	MaxRatioEnabled       bool    `json:"max_ratio_enabled"`
	MaxRatio              float64 `json:"max_ratio"`
	MaxSeedingTimeEnabled bool    `json:"max_seeding_time_enabled"`
	MaxSeedingTime        int64   `json:"max_seeding_time"`
	ListenPort            int     `json:"listen_port"`
}

type qbTransferInfoDTO struct {
	ConnectionStatus string `json:"connection_status"`
	DLRateLimit      int64  `json:"dl_rate_limit"`
	UPRateLimit      int64  `json:"up_rate_limit"`
}

type qbCategoryDTO struct {
	Name     string `json:"name"`
	SavePath string `json:"savePath"`
}

type qbTorrentInfoDTO struct {
	Hash             string  `json:"hash"`
	Name             string  `json:"name"`
	State            string  `json:"state"`
	Progress         float64 `json:"progress"`
	Size             int64   `json:"size"`
	TotalSize        int64   `json:"total_size"`
	SavePath         string  `json:"save_path"`
	ContentPath      string  `json:"content_path"`
	RootPath         string  `json:"root_path"`
	Category         string  `json:"category"`
	Tags             string  `json:"tags"`
	MagnetURI        string  `json:"magnet_uri"`
	Priority         int64   `json:"priority"`
	RatioLimit       float64 `json:"ratio_limit"`
	SeedingTimeLimit int64   `json:"seeding_time_limit"`
	DLLimit          int64   `json:"dl_limit"`
	UPLimit          int64   `json:"up_limit"`
	SeqDL            bool    `json:"seq_dl"`
}

type qbPropsDTO struct {
	SavePath  string `json:"save_path"`
	PieceSize int64  `json:"piece_size"`
	PiecesNum int    `json:"pieces_num"`
	TotalSize int64  `json:"total_size"`
	IsPrivate bool   `json:"is_private"`
}

type qbTrackerDTO struct {
	URL        string `json:"url"`
	Status     int    `json:"status"`
	Tier       int    `json:"tier"`
	NumSeeds   int    `json:"num_seeds"`
	NumLeeches int    `json:"num_leeches"`
	Msg        string `json:"msg"`
}

type qbFileDTO struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Priority int     `json:"priority"`
	IsSeed   bool    `json:"is_seed"`
}

type qbSyncMaindataDTO struct {
	RID         int64                       `json:"rid"`
	FullUpdate  bool                        `json:"full_update"`
	Torrents    map[string]qbTorrentInfoDTO `json:"torrents"`
	Categories  map[string]qbCategoryDTO    `json:"categories"`
	Tags        []string                    `json:"tags"`
	ServerState map[string]any              `json:"server_state"`
}

type qbSyncPeersDTO struct {
	RID        int64          `json:"rid"`
	FullUpdate bool           `json:"full_update"`
	Peers      map[string]any `json:"peers"`
}

func newQBConformanceEnv(t *testing.T) *qbConformanceEnv {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir, tempDir := prepareEnvDirsWithOpts(t, sfs, envOptions{})
	store := openEnvStore(t, ctx, sfs, stateDir)
	eng, fetcher, btEng := startEnvEngine(t, ctx, sfs, store, downloadDir, tempDir, envOptions{})
	clk := &qbFakeClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	cfgBridge := newTestGlobalConfigBridge(t, eng, sfs, compat.GlobalConfigSnapshot{
		Dir:       downloadDir.Raw(),
		BTEnabled: true,
	}, nil, nil)
	apiHandler, qbHandler, gwSrv := startQBEnvServers(t, sfs, eng, cfgBridge, fetcher, btEng, clk)

	httpSrv := httptest.NewServer(gwSrv.Handler())
	fileSrv := newFileServerFixture()
	tr := &http.Transport{}
	return &qbConformanceEnv{
		t:           t,
		sfs:         sfs,
		stateDir:    stateDir,
		downloadDir: downloadDir,
		store:       store,
		fetcher:     fetcher,
		btEng:       btEng,
		eng:         eng,
		cfgBridge:   cfgBridge,
		apiHandler:  apiHandler,
		qbHandler:   qbHandler,
		gwSrv:       gwSrv,
		httpSrv:     httpSrv,
		fileSrv:     fileSrv,
		transport:   tr,
		httpClient:  &http.Client{Transport: tr, Timeout: 10 * time.Second},
		clock:       clk,
	}
}

func startQBEnvServers(
	t *testing.T,
	sfs *osfs.ScopedFS,
	eng *engine.Engine,
	cfgBridge compat.GlobalConfigBridge,
	fetcher *hosthttp.Fetcher,
	btEng *bt.Engine,
	clk *qbFakeClock,
) (*api.Handler, *qbittorrent.Handler, *httpserver.Server) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	apiHandler, err := api.NewHandler(api.Config{
		Engine:          eng,
		Secret:          secret.New(testRPCSecret),
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		BuildVersion:    testV2BuildVersion,
		Logger:          logger,
	})
	if err != nil {
		t.Fatalf("api.NewHandler: %v", err)
	}
	qbHandler, err := qbittorrent.NewHandler(qbittorrent.Config{
		Engine:       eng,
		GlobalConfig: cfgBridge,
		Credentials: compat.Credentials{
			Username: qbTestUser,
			Password: secret.New(qbTestPass),
		},
		PathPrefix:      qbittorrent.DefaultPathPrefix,
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		BuildVersion:    qbittorrent.DefaultBuildVersion,
		TorrentFetcher: func(ctx context.Context, rawURL, cookie string) ([]byte, error) {
			return fetcher.FetchTorrentMeta(ctx, rawURL, cookie, task.MaxTorrentMetaBytes, 10*time.Second)
		},
		DiskSpaceFunc: func(_ context.Context, dir string) (uint64, error) {
			parsed, pErr := pathalg.ParseLocalDirFor(dir, sfs.LocalPathFlavor())
			if pErr != nil {
				return 0, pErr
			}
			info, sErr := sfs.StatSpace(parsed)
			if sErr != nil {
				return 0, sErr
			}
			return info.AvailableBytes, nil
		},
		BTRuntimeInfoFunc: func() compat.BTRuntimeInfo {
			cc := btEng.EffectiveClientConfig()
			return compat.BTRuntimeInfo{
				ListenPort: cc.ListenPort,
				EnableDHT:  cc.EnableDHT,
				EnablePEX:  cc.EnablePEX,
				EnableLPD:  cc.EnableLPD,
			}
		},
		Clock:  clk.Now,
		Logger: logger,
	})
	if err != nil {
		_ = apiHandler.Shutdown(context.Background())
		t.Fatalf("qbittorrent.NewHandler: %v", err)
	}
	webUIStub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(qbTestWebUIStr))
	})
	gwSrv, err := httpserver.NewServer(httpserver.Config{
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		Logger:          logger,
		NativeAPI:       apiHandler,
		WebUI:           webUIStub,
		CompatMounts: []httpserver.CompatMount{{
			Name:           "qbittorrent",
			Prefix:         qbittorrent.DefaultPathPrefix,
			IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute,
			Handler:        qbHandler,
		}},
	})
	if err != nil {
		_ = qbHandler.Shutdown(context.Background())
		_ = apiHandler.Shutdown(context.Background())
		t.Fatalf("httpserver.NewServer: %v", err)
	}
	return apiHandler, qbHandler, gwSrv
}

func (e *qbConformanceEnv) close() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	e.fileSrv.releaseAll()
	e.transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.qbHandler.Shutdown(ctx); err != nil {
		e.t.Errorf("qbHandler.Shutdown: %v", err)
	}
	if err := e.apiHandler.Shutdown(ctx); err != nil {
		e.t.Errorf("apiHandler.Shutdown: %v", err)
	}
	if err := e.gwSrv.Shutdown(ctx); err != nil {
		e.t.Errorf("gwSrv.Shutdown: %v", err)
	}
	e.httpSrv.Close()
	if err := e.eng.Close(ctx); err != nil {
		e.t.Errorf("eng.Close: %v", err)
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
		e.t.Errorf("store.Close: %v", err)
	}
	e.fileSrv.close()
}

func (e *qbConformanceEnv) newClient() *qbClient {
	return &qbClient{
		t:       e.t,
		baseURL: e.httpSrv.URL,
		prefix:  qbittorrent.DefaultPathPrefix,
		client:  e.httpClient,
	}
}

func (c *qbClient) doRaw(method, path, contentType string, body []byte, sid string) (int, http.Header, []*http.Cookie, []byte) {
	c.t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, c.baseURL+path, rdr)
	if err != nil {
		c.t.Fatalf("NewRequest(%s %s): %v", method, path, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if sid != "" {
		req.AddCookie(&http.Cookie{Name: "SID", Value: sid})
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("ReadAll(%s %s): %v", method, path, err)
	}
	return resp.StatusCode, resp.Header.Clone(), resp.Cookies(), raw
}

func (c *qbClient) login(user, pass string) (int, string, []*http.Cookie) {
	c.t.Helper()
	form := url.Values{"username": {user}, "password": {pass}}.Encode()
	code, _, cookies, body := c.doRaw(http.MethodPost, c.prefix+"/api/v2/auth/login", "application/x-www-form-urlencoded", []byte(form), "")
	for _, ck := range cookies {
		if ck.Name == "SID" && ck.Value != "" {
			c.sid = ck.Value
		}
	}
	return code, string(body), cookies
}

func (c *qbClient) mustLogin(user, pass string) []*http.Cookie {
	c.t.Helper()
	code, body, cookies := c.login(user, pass)
	if code != http.StatusOK || body != "Ok." || c.sid == "" {
		c.t.Fatalf("login(%s) = (%d, %q, sid=%q), want (200, Ok., non-empty SID)", user, code, body, c.sid)
	}
	return cookies
}

func (c *qbClient) getText(path string) string {
	c.t.Helper()
	code, _, _, body := c.doRaw(http.MethodGet, c.prefix+path, "", nil, c.sid)
	if code != http.StatusOK {
		c.t.Fatalf("GET %s = %d (%s), want 200", c.prefix+path, code, string(body))
	}
	return string(body)
}

func (c *qbClient) getJSON(path string, out any) []byte {
	c.t.Helper()
	code, _, _, body := c.doRaw(http.MethodGet, c.prefix+path, "", nil, c.sid)
	if code != http.StatusOK {
		c.t.Fatalf("GET %s = %d (%s), want 200", c.prefix+path, code, string(body))
	}
	if err := jsonv2.Unmarshal(body, out); err != nil {
		c.t.Fatalf("unmarshal GET %s: %v (raw=%s)", c.prefix+path, err, string(body))
	}
	return body
}

func (c *qbClient) postForm(path string, vals url.Values) (int, string) {
	c.t.Helper()
	code, _, _, body := c.doRaw(http.MethodPost, c.prefix+path, "application/x-www-form-urlencoded", []byte(vals.Encode()), c.sid)
	return code, string(body)
}

func (c *qbClient) mustPostForm(path string, vals url.Values) string {
	c.t.Helper()
	code, body := c.postForm(path, vals)
	if code != http.StatusOK {
		c.t.Fatalf("POST %s = %d (%q), want 200", c.prefix+path, code, body)
	}
	return body
}

func (c *qbClient) postMultipartAdd(fields map[string]string, files map[string][]byte) (int, string) {
	c.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			c.t.Fatalf("WriteField(%s): %v", k, err)
		}
	}
	for name, blob := range files {
		pw, err := mw.CreateFormFile("torrents", name)
		if err != nil {
			c.t.Fatalf("CreateFormFile(%s): %v", name, err)
		}
		if _, err := pw.Write(blob); err != nil {
			c.t.Fatalf("Write(%s): %v", name, err)
		}
	}
	if err := mw.Close(); err != nil {
		c.t.Fatalf("mw.Close: %v", err)
	}
	code, _, _, body := c.doRaw(http.MethodPost, c.prefix+"/api/v2/torrents/add", mw.FormDataContentType(), buf.Bytes(), c.sid)
	return code, string(body)
}

func (c *qbClient) mustMultipartAdd(fields map[string]string, files map[string][]byte) {
	c.t.Helper()
	code, body := c.postMultipartAdd(fields, files)
	if code != http.StatusOK || body != "Ok." {
		c.t.Fatalf("multipart torrents/add = (%d, %q), want (200, Ok.)", code, body)
	}
}

func qbPostRetryActiveWorker(t *testing.T, c *qbClient, path string, vals url.Values) {
	t.Helper()
	deadline := time.Now().Add(testPollTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	for {
		code, body := c.postForm(path, vals)
		if code == http.StatusOK {
			return
		}
		if !strings.Contains(body, "active worker") || time.Now().After(deadline) {
			t.Fatalf("POST %s = (%d, %q), want 200", path, code, body)
		}
		<-ticker.C
	}
}

func waitQBTorrentInfo(
	t *testing.T,
	c *qbClient,
	hash string,
	timeout time.Duration,
	pred func(qbTorrentInfoDTO) bool,
) (qbTorrentInfoDTO, []byte) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	var last qbTorrentInfoDTO
	var lastRaw []byte
	for {
		var list []qbTorrentInfoDTO
		lastRaw = c.getJSON("/api/v2/torrents/info?hashes="+hash, &list)
		if len(list) == 1 {
			last = list[0]
			if pred(last) {
				return last, lastRaw
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for torrent %s condition; last=%s", hash, string(lastRaw))
		}
		<-ticker.C
	}
}

func TestQBittorrentArrConformance_AuthMountPrefsAndTaxonomy(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newQBConformanceEnv(t)
	defer env.close()
	c := env.newClient()

	assertQBAuthBanAndRotation(t, env, c)
	assertQBMountsAndNoNativeAPI(t, env, c)
	assertQBVersionPrefsAndTransfer(t, env, c)
	assertQBCategoriesTagsAndLogout(t, env, c)
}

func assertQBAuthBanAndRotation(t *testing.T, env *qbConformanceEnv, c *qbClient) {
	t.Helper()
	// Unauthenticated request -> 403 Forbidden.
	if code, _, _, _ := c.doRaw(http.MethodGet, c.prefix+"/api/v2/torrents/info", "", nil, ""); code != http.StatusForbidden {
		t.Fatalf("unauth torrents/info = %d, want 403", code)
	}
	// Wrong password -> 200 Fails. (no SID); 5 consecutive failures trigger IP brute-force ban (403).
	for i := range 5 {
		code, body, cookies := c.login(qbTestUser, "wrong-pass")
		if code != http.StatusOK || body != "Fails." || len(cookies) != 0 {
			t.Fatalf("wrong login #%d = (%d, %q, cookies=%d), want (200, Fails., 0)", i+1, code, body, len(cookies))
		}
	}
	if code, _, _ := c.login(qbTestUser, qbTestPass); code != http.StatusForbidden {
		t.Fatalf("banned IP login = %d, want 403", code)
	}
	// Advance deterministic clock past ban window -> valid login succeeds with SID cookie scoped to prefix.
	env.clock.Advance(6 * time.Minute)
	cookies := c.mustLogin(qbTestUser, qbTestPass)
	if len(cookies) != 1 || cookies[0].Name != "SID" || !cookies[0].HttpOnly || cookies[0].Path != "/api/v2/" {
		t.Fatalf("unexpected SID cookie: %+v", cookies)
	}
	oldSID := c.sid
	var list []qbTorrentInfoDTO
	c.getJSON("/api/v2/torrents/info", &list)
	if len(list) != 0 {
		t.Fatalf("initial torrents/info len = %d, want 0", len(list))
	}
	// Independent credentials: server.secret must NOT authenticate qBittorrent.
	if code, body, _ := c.login(qbTestUser, testRPCSecret); code != http.StatusOK || body != "Fails." {
		t.Fatalf("server.secret login = (%d, %q), want (200, Fails.)", code, body)
	}

	// Rotate dedicated qB password -> old SID immediately invalidated (403).
	const rotatedPass = "qb-rotated-pass-77"
	if err := env.qbHandler.UpdateRuntime(qbittorrent.RuntimeUpdate{
		Credentials: compat.Credentials{
			Username: qbTestUser,
			Password: secret.New(rotatedPass),
		},
		PathPrefix:      qbittorrent.DefaultPathPrefix,
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
	}); err != nil {
		t.Fatalf("UpdateRuntime(rotate): %v", err)
	}
	if code, _, _, _ := c.doRaw(http.MethodGet, c.prefix+"/api/v2/torrents/info", "", nil, oldSID); code != http.StatusForbidden {
		t.Fatalf("old SID after password rotation = %d, want 403", code)
	}
	if code, body, _ := c.login(qbTestUser, qbTestPass); code != http.StatusOK || body != "Fails." {
		t.Fatalf("old dedicated pass after rotation = (%d, %q), want (200, Fails.)", code, body)
	}
	c.mustLogin(qbTestUser, rotatedPass)
}

func assertQBMountsAndNoNativeAPI(t *testing.T, env *qbConformanceEnv, c *qbClient) {
	t.Helper()
	// Hot-switch custom path_prefix (/qb); native /kakera/api/v1/health & / WebUI must remain untouched.
	if err := env.qbHandler.UpdateRuntime(qbittorrent.RuntimeUpdate{
		Credentials: compat.Credentials{
			Username: qbTestUser,
			Password: secret.New(qbTestPass),
		},
		PathPrefix:      "/qb",
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
	}); err != nil {
		t.Fatalf("UpdateRuntime(/qb): %v", err)
	}
	if err := env.gwSrv.UpdateCompatMounts([]httpserver.CompatMount{{
		Name:           "qbittorrent",
		Prefix:         "/qb",
		IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute,
		Handler:        env.qbHandler,
	}}); err != nil {
		t.Fatalf("UpdateCompatMounts(/qb): %v", err)
	}

	c.prefix = "/qb"
	cookies := c.mustLogin(qbTestUser, qbTestPass)
	if len(cookies) != 1 || cookies[0].Path != "/qb/" {
		t.Fatalf("prefixed SID cookie = %+v, want Path=/qb/", cookies)
	}
	if got := c.getText("/api/v2/app/webapiVersion"); got != qbittorrent.WebAPIVersion {
		t.Fatalf("/qb webapiVersion = %q, want %q", got, qbittorrent.WebAPIVersion)
	}
	// Reserved /kakera/api/v2/* returns Gateway JSON 404 (both unauth and with Bearer token);
	// unmounted /api/v2/* falls through to WebUI instead of qB, while /kakera/api/v1/health & / work.
	if code, _, _, _ := c.doRaw(http.MethodGet, "/kakera/api/v2/torrents/info", "", nil, c.sid); code != http.StatusNotFound {
		t.Fatalf("reserved /kakera/api/v2/torrents/info = %d, want 404 (reserved /kakera/* gateway)", code)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, c.baseURL+"/kakera/api/v2/torrents/info", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testRPCSecret)
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatalf("Bearer GET /kakera/api/v2/torrents/info: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("Bearer reserved /kakera/api/v2/torrents/info = %d, want 404 (reserved /kakera/* gateway)", resp.StatusCode)
	}
	if code, _, _, body := c.doRaw(http.MethodGet, "/api/v2/torrents/info", "", nil, c.sid); code != http.StatusOK || string(body) != qbTestWebUIStr {
		t.Fatalf("old unprefixed /api/v2/torrents/info after /qb switch = (%d, %q), want WebUI fallback", code, string(body))
	}
	if code, _, _, body := c.doRaw(http.MethodGet, "/kakera/api/v1/health", "", nil, ""); code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/health = %d (%s), want 200", code, string(body))
	}
	if code, _, _, body := c.doRaw(http.MethodGet, "/", "", nil, ""); code != http.StatusOK || string(body) != qbTestWebUIStr {
		t.Fatalf("GET / WebUI = (%d, %q), want (200, %q)", code, string(body), qbTestWebUIStr)
	}

	// Verify qB works when httpserver.Server has NativeAPI == nil.
	noNativeSrv, err := httpserver.NewServer(httpserver.Config{
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		Logger:          slog.New(slog.DiscardHandler),
		NativeAPI:       nil,
		CompatMounts: []httpserver.CompatMount{{
			Name:    "qbittorrent",
			Prefix:  "/qb",
			Handler: env.qbHandler,
		}},
	})
	if err != nil {
		t.Fatalf("httpserver.NewServer(NativeAPI=nil): %v", err)
	}
	ts := httptest.NewServer(noNativeSrv.Handler())
	defer func() {
		ts.Close()
		_ = noNativeSrv.Shutdown(context.Background())
	}()
	standalone := &qbClient{t: t, baseURL: ts.URL, prefix: "/qb", client: env.httpClient, sid: c.sid}
	if got := standalone.getText("/api/v2/app/webapiVersion"); got != qbittorrent.WebAPIVersion {
		t.Fatalf("NativeAPI=nil webapiVersion = %q, want %q", got, qbittorrent.WebAPIVersion)
	}
}

func assertQBVersionPrefsAndTransfer(t *testing.T, env *qbConformanceEnv, c *qbClient) {
	t.Helper()
	if got := c.getText("/api/v2/app/webapiVersion"); got != qbittorrent.WebAPIVersion {
		t.Fatalf("webapiVersion = %q, want %q", got, qbittorrent.WebAPIVersion)
	}
	if got := c.getText("/api/v2/app/version"); got != qbittorrent.QBVersion {
		t.Fatalf("version = %q, want %q", got, qbittorrent.QBVersion)
	}
	if got := c.getText("/api/v2/app/defaultSavePath"); got != env.downloadDir.Raw() {
		t.Fatalf("defaultSavePath = %q, want %q", got, env.downloadDir.Raw())
	}
	var buildInfo map[string]any
	c.getJSON("/api/v2/app/buildInfo", &buildInfo)
	if len(buildInfo) != 2 || buildInfo["kakera_version"] != qbittorrent.DefaultBuildVersion || buildInfo["bitness"] != float64(64) {
		t.Fatalf("buildInfo honest response mismatch: %+v", buildInfo)
	}
	if got := c.getText("/api/v2/transfer/speedLimitsMode"); got != "0" {
		t.Fatalf("speedLimitsMode = %q, want \"0\"", got)
	}
	if code, _ := c.postForm("/api/v2/transfer/toggleSpeedLimitsMode", url.Values{}); code != http.StatusNotImplemented {
		t.Fatalf("toggleSpeedLimitsMode = %d, want 501", code)
	}
	if code, _ := c.postForm("/api/v2/torrents/setForceStart", url.Values{"hashes": {"all"}, "value": {"true"}}); code != http.StatusNotImplemented {
		t.Fatalf("setForceStart = %d, want 501", code)
	}
	if code, _ := c.postForm("/api/v2/torrents/setAutoManagement", url.Values{"hashes": {"all"}, "enable": {"true"}}); code != http.StatusNotImplemented {
		t.Fatalf("setAutoManagement = %d, want 501", code)
	}

	// setPreferences: speed limits + ratio + max_seeding_time_enabled=false writes SeedTimeUnlimited().
	patchRaw, err := jsonv2.Marshal(map[string]any{
		"dl_limit":                 500_000,
		"up_limit":                 250_000,
		"max_ratio_enabled":        true,
		"max_ratio":                2.5,
		"max_seeding_time_enabled": false,
		"max_seeding_time":         0,
	})
	if err != nil {
		t.Fatalf("marshal prefs patch: %v", err)
	}
	c.mustPostForm("/api/v2/app/setPreferences", url.Values{"json": {string(patchRaw)}})

	var prefs qbPrefsDTO
	c.getJSON("/api/v2/app/preferences", &prefs)
	if prefs.DLLimit != 500_000 || prefs.UPLimit != 250_000 || !prefs.MaxRatioEnabled || prefs.MaxRatio != 2.5 ||
		prefs.MaxSeedingTimeEnabled || prefs.MaxSeedingTime != -1 {
		t.Fatalf("preferences mismatch: %+v", prefs)
	}
	snap, err := env.eng.RuntimeConfig().GlobalOptions(context.Background())
	if err != nil {
		t.Fatalf("RuntimeConfig.GlobalOptions: %v", err)
	}
	if snap.Options.MaxOverallDownloadLimit.BytesPerSec() != 500_000 || snap.Options.MaxOverallUploadLimit.BytesPerSec() != 250_000 || !snap.Options.SeedTime.IsUnlimited() {
		t.Fatalf("engine global opts mismatch: dl=%d ul=%d seedTime=%v",
			snap.Options.MaxOverallDownloadLimit.BytesPerSec(), snap.Options.MaxOverallUploadLimit.BytesPerSec(), snap.Options.SeedTime)
	}

	// transfer/info + downloadLimit/uploadLimit roundtrip and reset to 0.
	var xfer qbTransferInfoDTO
	c.getJSON("/api/v2/transfer/info", &xfer)
	if xfer.DLRateLimit != 500_000 || xfer.UPRateLimit != 250_000 || xfer.ConnectionStatus == "" {
		t.Fatalf("transfer/info = %+v", xfer)
	}
	if c.getText("/api/v2/transfer/downloadLimit") != "500000" || c.getText("/api/v2/transfer/uploadLimit") != "250000" {
		t.Fatalf("transfer limits mismatch")
	}
	c.mustPostForm("/api/v2/transfer/setDownloadLimit", url.Values{"limit": {"0"}})
	c.mustPostForm("/api/v2/transfer/setUploadLimit", url.Values{"limit": {"0"}})
	if c.getText("/api/v2/transfer/downloadLimit") != "0" || c.getText("/api/v2/transfer/uploadLimit") != "0" {
		t.Fatalf("transfer limits did not reset to 0")
	}
}

func assertQBCategoriesTagsAndLogout(t *testing.T, _ *qbConformanceEnv, c *qbClient) {
	t.Helper()
	catDir1 := filepath.Join(t.TempDir(), "tv1")
	catDir2 := filepath.Join(t.TempDir(), "tv2")
	c.mustPostForm("/api/v2/torrents/createCategory", url.Values{"category": {"tv-sonarr"}, "savePath": {catDir1}})
	c.mustPostForm("/api/v2/torrents/editCategory", url.Values{"category": {"tv-sonarr"}, "savePath": {catDir2}})

	// torrents/add with a missing category auto-creates it.
	const magHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	c.mustPostForm("/api/v2/torrents/add", url.Values{
		"urls":     {"magnet:?xt=urn:btih:" + magHash + "&dn=CatTest"},
		"category": {"auto-movies"},
		"paused":   {"true"},
	})
	var cats map[string]qbCategoryDTO
	c.getJSON("/api/v2/torrents/categories", &cats)
	if cats["tv-sonarr"].SavePath != catDir2 || cats["auto-movies"].Name != "auto-movies" {
		t.Fatalf("categories mismatch: %+v", cats)
	}

	// Tag lifecycle: addTags, removeTags, deleteTags.
	c.mustPostForm("/api/v2/torrents/addTags", url.Values{"hashes": {magHash}, "tags": {"4k, hdr"}})
	var infos []qbTorrentInfoDTO
	c.getJSON("/api/v2/torrents/info?hashes="+magHash, &infos)
	if len(infos) != 1 || infos[0].Category != "auto-movies" || !strings.Contains(infos[0].Tags, "4k") || !strings.Contains(infos[0].Tags, "hdr") {
		t.Fatalf("info after addTags = %+v", infos)
	}
	c.mustPostForm("/api/v2/torrents/removeTags", url.Values{"hashes": {magHash}, "tags": {"hdr"}})
	c.getJSON("/api/v2/torrents/info?hashes="+magHash, &infos)
	if len(infos) != 1 || infos[0].Tags != "4k" {
		t.Fatalf("info after removeTags = %+v", infos)
	}
	c.mustPostForm("/api/v2/torrents/deleteTags", url.Values{"tags": {"4k"}})
	var tags []string
	c.getJSON("/api/v2/torrents/tags", &tags)
	if slices.Contains(tags, "4k") {
		t.Fatalf("tag 4k still present after deleteTags: %v", tags)
	}

	// Logout invalidates SID immediately.
	c.mustPostForm("/api/v2/auth/logout", url.Values{})
	if code, _, _, _ := c.doRaw(http.MethodGet, c.prefix+"/api/v2/torrents/info", "", nil, c.sid); code != http.StatusForbidden {
		t.Fatalf("torrents/info after logout = %d, want 403", code)
	}
}

func TestQBittorrentArrConformance_AddPathsDuplicateFilePrioLimitsAndQueue(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newQBConformanceEnv(t)
	defer env.close()
	c := env.newClient()
	c.mustLogin(qbTestUser, qbTestPass)

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "torrents"))
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	mpTorrent := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:     "qb-mp-pack",
		pieceLen: 16384,
		announce: "http://127.0.0.1:9/announce",
		files: []richBTFileSpec{
			{path: []string{"a.bin"}, data: makeDeterministicPayload(0x31, 18<<10)},
			{path: []string{"b.bin"}, data: makeDeterministicPayload(0x32, 18<<10)},
			{path: []string{"c.bin"}, data: makeDeterministicPayload(0x33, 18<<10)},
		},
	})
	httpTorrent := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:     "qb-http-pack",
		pieceLen: 16384,
		announce: "http://127.0.0.1:9/announce",
		files: []richBTFileSpec{
			{path: []string{"x.bin"}, data: makeDeterministicPayload(0x41, 18<<10)},
		},
	})
	httpTorURL := env.fileSrv.addStatic("/downloads/qb-pack.torrent", httpTorrent.metaBlob, "")
	const (
		magSecret  = "qb-mag-secret-5566"
		magHash    = "1234567890abcdef1234567890abcdef12345678"
		wantCookie = "uid=77; pass=topsecret"
	)
	magnetURI := "magnet:?xt=urn:btih:" + magHash + "&dn=qb-magnet&tr=http%3A%2F%2F127.0.0.1%3A9%2Fannounce%3Fpasskey%3D" + magSecret
	mpHash := strings.ToLower(mpTorrent.meta.InfoHash.String())
	httpHash := strings.ToLower(httpTorrent.meta.InfoHash.String())

	// 1. Add via multipart .torrent (with rename/tags/category), magnet URI, and HTTP .torrent URL (+ cookie forwarding).
	c.mustMultipartAdd(map[string]string{
		"paused":   "true",
		"category": "shows",
		"tags":     "sonarr, hd",
		"rename":   "Custom Show Name",
	}, map[string][]byte{"show.torrent": mpTorrent.metaBlob})

	if body := c.mustPostForm("/api/v2/torrents/add", url.Values{"urls": {magnetURI}, "stopped": {"true"}}); body != "Ok." {
		t.Fatalf("magnet add body = %q, want Ok.", body)
	}
	if body := c.mustPostForm("/api/v2/torrents/add", url.Values{"urls": {httpTorURL}, "cookie": {wantCookie}, "paused": {"true"}}); body != "Ok." {
		t.Fatalf("http torrent add body = %q, want Ok.", body)
	}

	recs := env.fileSrv.recordedFor("/downloads/qb-pack.torrent")
	if len(recs) != 1 || recs[0].Headers.Get("Cookie") != wantCookie {
		t.Fatalf("HTTP .torrent fetch cookie mismatch: recs=%+v", recs)
	}

	// Duplicates across all 3 paths return idempotent 200 Ok. without increasing count.
	c.mustMultipartAdd(map[string]string{"paused": "true"}, map[string][]byte{"dup.torrent": mpTorrent.metaBlob})
	if body := c.mustPostForm("/api/v2/torrents/add", url.Values{"urls": {magnetURI}, "paused": {"true"}}); body != "Ok." {
		t.Fatalf("dup magnet = %q", body)
	}
	if body := c.mustPostForm("/api/v2/torrents/add", url.Values{"urls": {httpTorURL}, "paused": {"true"}}); body != "Ok." {
		t.Fatalf("dup http = %q", body)
	}
	var all []qbTorrentInfoDTO
	rawAll := c.getJSON("/api/v2/torrents/info", &all)
	if len(all) != 3 || strings.Contains(string(rawAll), magSecret) {
		t.Fatalf("torrents/info after 3 adds + 3 dups = (len=%d, leaked=%v)", len(all), strings.Contains(string(rawAll), magSecret))
	}
	var mpInfo []qbTorrentInfoDTO
	c.getJSON("/api/v2/torrents/info?hashes="+mpHash, &mpInfo)
	if len(mpInfo) != 1 || mpInfo[0].Name != "Custom Show Name" || mpInfo[0].Category != "shows" {
		t.Fatalf("multipart torrent info = %+v", mpInfo)
	}

	// 2. filePrio (0/1/6/7) + 0-based torrents/files.
	assertQBFilePrioFlow(t, c, mpHash)
	// 3. setShareLimits (#77 contract) + queue priority ordering.
	assertQBShareLimitsAndQueue(t, env, c, mpHash, magHash, httpHash)
}

func assertQBFilePrioFlow(t *testing.T, c *qbClient, hash string) {
	t.Helper()
	readPrios := func() []int {
		t.Helper()
		var files []qbFileDTO
		c.getJSON("/api/v2/torrents/files?hash="+hash, &files)
		if len(files) != 3 || files[0].Index != 0 || files[1].Index != 1 || files[2].Index != 2 {
			t.Fatalf("torrents/files 0-based indices mismatch: %+v", files)
		}
		return []int{files[0].Priority, files[1].Priority, files[2].Priority}
	}
	c.mustPostForm("/api/v2/torrents/filePrio", url.Values{"hash": {hash}, "id": {"1"}, "priority": {"0"}})
	if got := readPrios(); !slices.Equal(got, []int{1, 0, 1}) {
		t.Fatalf("after filePrio(1->0) = %v, want [1 0 1]", got)
	}
	c.mustPostForm("/api/v2/torrents/filePrio", url.Values{"hash": {hash}, "id": {"0"}, "priority": {"7"}})
	c.mustPostForm("/api/v2/torrents/filePrio", url.Values{"hash": {hash}, "id": {"2"}, "priority": {"6"}})
	if got := readPrios(); !slices.Equal(got, []int{7, 0, 6}) {
		t.Fatalf("after filePrio(0->7, 2->6) = %v, want [7 0 6]", got)
	}
	// Re-selecting deselected file 1 with priority 1 (Normal).
	c.mustPostForm("/api/v2/torrents/filePrio", url.Values{"hash": {hash}, "id": {"1"}, "priority": {"1"}})
	if got := readPrios(); !slices.Equal(got, []int{7, 1, 6}) {
		t.Fatalf("after filePrio(1->1 re-select) = %v, want [7 1 6]", got)
	}
}

func assertQBShareLimitsAndQueue(t *testing.T, env *qbConformanceEnv, c *qbClient, h1, h2, h3 string) {
	t.Helper()
	// 3-state SeedTime setShareLimits:
	// h1: explicit duration (90m), h2: unlimited (-1 -> SeedTimeUnlimited), h3: explicit 0m (0 -> SeedTimeDuration(0)).
	c.mustPostForm("/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h1}, "ratioLimit": {"2.0"}, "seedingTimeLimit": {"90"}, "inactiveSeedingTimeLimit": {"-2"},
	})
	c.mustPostForm("/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h2}, "ratioLimit": {"-1"}, "seedingTimeLimit": {"-1"},
	})
	c.mustPostForm("/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h3}, "ratioLimit": {"-2"}, "seedingTimeLimit": {"0"},
	})
	tasks, err := compat.ListBTTasks(context.Background(), env.eng.Tasks())
	if err != nil {
		t.Fatalf("ListBTTasks: %v", err)
	}
	byHash := make(map[string]*task.Task, len(tasks))
	for _, btTask := range tasks {
		byHash[compat.TaskHash(btTask)] = btTask
	}
	h1ST, h1OK := byHash[h1].Options.SeedTime.Get()
	h1Dur, h1HasDur := h1ST.Duration()
	if byHash[h1].Options.SeedRatio.OrElse(0) != 2.0 || !h1OK || !h1HasDur || h1Dur.Std() != 90*time.Minute {
		t.Fatalf("h1 share limits mismatch: %+v", byHash[h1].Options)
	}
	h2ST, h2OK := byHash[h2].Options.SeedTime.Get()
	if !byHash[h2].Options.SeedRatio.IsSome() || byHash[h2].Options.SeedRatio.OrElse(-1) != 0.0 || !h2OK || !h2ST.IsUnlimited() {
		t.Fatalf("h2 (-1/-1) violated 3-state SeedTime contract: ratio=%v time=%v", byHash[h2].Options.SeedRatio, byHash[h2].Options.SeedTime)
	}
	h3ST, h3OK := byHash[h3].Options.SeedTime.Get()
	h3Dur, h3HasDur := h3ST.Duration()
	if byHash[h3].Options.SeedRatio.IsSome() || !h3OK || !h3HasDur || h3Dur.Std() != 0 {
		t.Fatalf("h3 (-2/0) violated 3-state SeedTime contract: ratio=%v time=%v", byHash[h3].Options.SeedRatio, byHash[h3].Options.SeedTime)
	}
	// Verify -2 clears task-level SeedTime override back to None (inherit global).
	c.mustPostForm("/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h2}, "ratioLimit": {"-2"}, "seedingTimeLimit": {"-2"},
	})
	tasksAfterClear, err := compat.ListBTTasks(context.Background(), env.eng.Tasks())
	if err != nil {
		t.Fatalf("ListBTTasks(after clear): %v", err)
	}
	for _, btTask := range tasksAfterClear {
		if compat.TaskHash(btTask) == h2 && (btTask.Options.SeedRatio.IsSome() || btTask.Options.SeedTime.IsSome()) {
			t.Fatalf("h2 (-2/-2) did not clear overrides: ratio=%v time=%v", btTask.Options.SeedRatio, btTask.Options.SeedTime)
		}
	}

	assertOrder := func(step string, want []string) {
		t.Helper()
		var list []qbTorrentInfoDTO
		c.getJSON("/api/v2/torrents/info?sort=priority", &list)
		slices.SortFunc(list, func(a, b qbTorrentInfoDTO) int { return cmp.Compare(a.Priority, b.Priority) })
		got := make([]string, len(list))
		for i, item := range list {
			got[i] = item.Hash
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s queue order = %v, want %v", step, got, want)
		}
	}
	assertOrder("initial", []string{h1, h2, h3})
	c.mustPostForm("/api/v2/torrents/topPrio", url.Values{"hashes": {h3}})
	assertOrder("after topPrio(h3)", []string{h3, h1, h2})
	c.mustPostForm("/api/v2/torrents/decreasePrio", url.Values{"hashes": {h3}})
	assertOrder("after decreasePrio(h3)", []string{h1, h3, h2})
	c.mustPostForm("/api/v2/torrents/bottomPrio", url.Values{"hashes": {h1}})
	assertOrder("after bottomPrio(h1)", []string{h3, h2, h1})
	c.mustPostForm("/api/v2/torrents/increasePrio", url.Values{"hashes": {h1}})
	assertOrder("after increasePrio(h1)", []string{h3, h1, h2})
}

func TestQBittorrentArrConformance_LiveBTTrackersSyncMoveRenameRecheckDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		pathPasskey  = "b2c3d4e5f60718293a4b5c6d7e8f90a1"
		queryPasskey = "qb-secret-query-443322"
		torrentName  = "qb-live-pack"
	)
	tracker := newTRPasskeyTracker(t, pathPasskey, queryPasskey, 1800)
	defer tracker.close()

	env := newQBConformanceEnv(t)
	defer env.close()
	c := env.newClient()
	c.mustLogin(qbTestUser, qbTestPass)

	// Configure global seeding (ratio=100, SeedTime=None per #77).
	prefsPatch, err := jsonv2.Marshal(map[string]any{
		"max_ratio_enabled":        true,
		"max_ratio":                100.0,
		"max_seeding_time_enabled": false,
		"max_seeding_time":         0,
	})
	if err != nil {
		t.Fatalf("marshal prefs: %v", err)
	}
	c.mustPostForm("/api/v2/app/setPreferences", url.Values{"json": {string(prefsPatch)}})

	// Complete a real non-BT HTTP task to verify strict BT-only isolation.
	httpPayload := makeDeterministicPayload(0x55, 24<<10)
	httpURL := env.fileSrv.addStatic("/files/qb-non-bt.bin", httpPayload, "")
	addAndWaitHTTPCompletedOnEngine(t, env.eng, httpURL)

	// Build single-file torrent (paused, verifies content_path & empty root_path) + private multi-file live torrent.
	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(seed): %v", err)
	}
	singleBuilt := buildSingleFileConformanceTorrent(t, env.sfs, seedDir, "solo.bin", 16384, "http://127.0.0.1:9/announce", makeDeterministicPayload(0x66, 20<<10))
	singleHash := strings.ToLower(singleBuilt.meta.InfoHash.String())
	c.mustMultipartAdd(map[string]string{"paused": "true"}, map[string][]byte{"solo.torrent": singleBuilt.metaBlob})
	assertQBSingleFilePaths(t, env, c, singleHash, "solo.bin")

	epData := makeDeterministicPayload(0x81, 96<<10)
	readmeData := makeDeterministicPayload(0x82, 48<<10)
	liveBuilt := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:     torrentName,
		pieceLen: 16384,
		announce: tracker.url(),
		private:  true,
		files: []richBTFileSpec{
			{path: []string{"disc1", "ep01.bin"}, data: epData},
			{path: []string{"extras", "readme.bin"}, data: readmeData},
		},
	})
	liveHash := strings.ToLower(liveBuilt.meta.InfoHash.String())
	stopSeeder := startTRLoopbackSeeder(t, env.sfs, seedDir, liveBuilt, tracker)
	defer stopSeeder()

	c.mustMultipartAdd(map[string]string{"paused": "false", "category": "movies"}, map[string][]byte{"live.torrent": liveBuilt.metaBlob})

	assertQBLiveSeedingTrackersAndSync(t, env, c, tracker, liveHash, singleHash, torrentName, liveBuilt.meta.TotalLength, pathPasskey, queryPasskey)
	movedDir := assertQBSetLocationAndPause(t, env, c, tracker, liveHash, torrentName, epData, readmeData)
	assertQBRenameRecheckAndDelete(t, env, c, liveHash, movedDir, epData, readmeData)
}

func addAndWaitHTTPCompletedOnEngine(t *testing.T, eng *engine.Engine, rawURL string) {
	t.Helper()
	ctx := context.Background()
	added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{rawURL}})
	if err != nil {
		t.Fatalf("AddURI(http): %v", err)
	}
	deadline := time.Now().Add(testPollTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	for {
		cur, gErr := eng.Tasks().Get(ctx, added.ID)
		if gErr != nil {
			t.Fatalf("Tasks.Get(http): %v", gErr)
		}
		if cur.State == task.StateCompleted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("HTTP task did not complete in time; state=%s", cur.State)
		}
		<-ticker.C
	}
}

func assertQBSingleFilePaths(t *testing.T, env *qbConformanceEnv, c *qbClient, hash, fileName string) {
	t.Helper()
	var list []qbTorrentInfoDTO
	c.getJSON("/api/v2/torrents/info?hashes="+hash, &list)
	wantContent := filepath.Join(env.downloadDir.Raw(), fileName)
	if len(list) != 1 || list[0].ContentPath != wantContent || list[0].RootPath != "" {
		t.Fatalf("single-file info = %+v, want content=%q root=empty", list, wantContent)
	}
}

func assertQBLiveSeedingTrackersAndSync(
	t *testing.T,
	env *qbConformanceEnv,
	c *qbClient,
	tracker *trPasskeyTracker,
	liveHash, singleHash, torrentName string,
	wantSize int64,
	pathPasskey, queryPasskey string,
) {
	t.Helper()
	// Wait until live torrent reaches seeding state (uploading/stalledUP) with progress=1.0.
	seeding, rawInfo := waitQBTorrentInfo(t, c, liveHash, testPollTimeout, func(item qbTorrentInfoDTO) bool {
		return (item.State == "uploading" || item.State == "stalledUP") && item.Progress == 1.0
	})
	wantRoot := filepath.Join(env.downloadDir.Raw(), torrentName)
	if seeding.ContentPath != wantRoot || seeding.RootPath != wantRoot || seeding.SavePath != env.downloadDir.Raw() || seeding.TotalSize != wantSize {
		t.Fatalf("multi-file seeding paths/size mismatch: %+v", seeding)
	}
	if strings.Contains(string(rawInfo), pathPasskey) || strings.Contains(string(rawInfo), queryPasskey) {
		t.Fatalf("passkey leaked in torrents/info: %s", string(rawInfo))
	}

	// Non-BT HTTP task must stay strictly invisible in torrents/info as well as sync/maindata.
	var allInfos []qbTorrentInfoDTO
	c.getJSON("/api/v2/torrents/info", &allInfos)
	if len(allInfos) != 2 {
		t.Fatalf("torrents/info leaked non-BT HTTP task: len=%d (%+v)", len(allInfos), allInfos)
	}

	// torrents/properties & torrents/pieceStates.
	var props qbPropsDTO
	c.getJSON("/api/v2/torrents/properties?hash="+liveHash, &props)
	if !props.IsPrivate || props.TotalSize != wantSize || props.PieceSize != 16384 || props.PiecesNum <= 0 || props.SavePath != env.downloadDir.Raw() {
		t.Fatalf("properties mismatch: %+v", props)
	}
	var pieceStates []int
	c.getJSON("/api/v2/torrents/pieceStates?hash="+liveHash, &pieceStates)
	if len(pieceStates) != props.PiecesNum || slices.ContainsFunc(pieceStates, func(s int) bool { return s != 2 }) {
		t.Fatalf("pieceStates not all 2: len=%d want=%d states=%v", len(pieceStates), props.PiecesNum, pieceStates)
	}

	// torrents/trackers: BEP-27 synthetic rows disabled + live tracker row working + passkeys redacted.
	assertQBPrivateTrackersAndReannounce(t, c, tracker, liveHash, pathPasskey, queryPasskey)

	// sync/maindata (BT-only isolation, monotonic rid, real free_space_on_disk) & sync/torrentPeers.
	var md1, md2 qbSyncMaindataDTO
	rawMD := c.getJSON("/api/v2/sync/maindata?rid=0", &md1)
	c.getJSON("/api/v2/sync/maindata?rid="+strconv.FormatInt(md1.RID, 10), &md2)
	freeSpace, _ := md1.ServerState["free_space_on_disk"].(float64)
	if !md1.FullUpdate || md2.RID <= md1.RID || freeSpace <= 0 || len(md1.Torrents) != 2 {
		t.Fatalf("sync/maindata mismatch: rid1=%d rid2=%d free=%v len=%d", md1.RID, md2.RID, freeSpace, len(md1.Torrents))
	}
	if _, ok1 := md1.Torrents[liveHash]; !ok1 {
		t.Fatalf("liveHash missing from sync/maindata")
	}
	if _, ok2 := md1.Torrents[singleHash]; !ok2 {
		t.Fatalf("singleHash missing from sync/maindata")
	}
	if strings.Contains(string(rawMD), pathPasskey) || strings.Contains(string(rawMD), queryPasskey) {
		t.Fatalf("passkey leaked in sync/maindata: %s", string(rawMD))
	}
	var peers qbSyncPeersDTO
	c.getJSON("/api/v2/sync/torrentPeers?hash="+liveHash+"&rid=0", &peers)
	if !peers.FullUpdate || peers.RID <= 0 {
		t.Fatalf("sync/torrentPeers mismatch: %+v", peers)
	}
}

func assertQBPrivateTrackersAndReannounce(t *testing.T, c *qbClient, tracker *trPasskeyTracker, hash, pathPasskey, queryPasskey string) {
	t.Helper()
	waitTrackers := func(pred func([]qbTrackerDTO) bool) ([]qbTrackerDTO, []byte) {
		t.Helper()
		deadline := time.Now().Add(testPollTimeout)
		ticker := time.NewTicker(testPollInterval)
		defer ticker.Stop()
		for {
			var rows []qbTrackerDTO
			raw := c.getJSON("/api/v2/torrents/trackers?hash="+hash, &rows)
			if pred(rows) {
				return rows, raw
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for trackers condition; last=%s", string(raw))
			}
			<-ticker.C
		}
	}

	rows, raw := waitTrackers(func(r []qbTrackerDTO) bool {
		return len(r) == 4 && r[3].Status == 2 && r[3].NumSeeds == 1 && r[3].NumLeeches == 1
	})
	for i, label := range []string{"** [DHT] **", "** [PeX] **", "** [LSD] **"} {
		if rows[i].URL != label || rows[i].Status != 0 || rows[i].Msg != "This torrent is private" {
			t.Fatalf("synthetic row %d = %+v, want private disabled %s", i, rows[i], label)
		}
	}
	if strings.Contains(string(raw), pathPasskey) || strings.Contains(string(raw), queryPasskey) {
		t.Fatalf("passkey leaked in torrents/trackers: %s", string(raw))
	}

	// Trigger torrents/reannounce and verify live tracker receives announce & counts update.
	before := tracker.clientAnnounceCount(bt.DefaultPeerIDPrefix)
	tracker.setCounts(9, 3)
	c.mustPostForm("/api/v2/torrents/reannounce", url.Values{"hashes": {hash}})
	tracker.waitClientAnnounceCount(t, testPollTimeout, bt.DefaultPeerIDPrefix, before+1)
	waitTrackers(func(r []qbTrackerDTO) bool {
		return len(r) == 4 && r[3].NumSeeds == 9 && r[3].NumLeeches == 3
	})
}

func assertQBSetLocationAndPause(
	t *testing.T,
	env *qbConformanceEnv,
	c *qbClient,
	tracker *trPasskeyTracker,
	hash, torrentName string,
	epData, readmeData []byte,
) pathalg.LocalDir {
	t.Helper()
	movedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "qb-moved"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(qb-moved): %v", err)
	}
	if err := env.sfs.EnsureRoot(movedDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(qb-moved): %v", err)
	}
	c.mustPostForm("/api/v2/torrents/setLocation", url.Values{"hashes": {hash}, "location": {movedDir.Raw()}})

	var infos []qbTorrentInfoDTO
	c.getJSON("/api/v2/torrents/info?hashes="+hash, &infos)
	if len(infos) != 1 || infos[0].SavePath != movedDir.Raw() || infos[0].ContentPath != filepath.Join(movedDir.Raw(), torrentName) {
		t.Fatalf("info after setLocation = %+v", infos)
	}
	epRel, readmeRel := torrentName+"/disc1/ep01.bin", torrentName+"/extras/readme.bin"
	assertScopedFileSHA256(t, env.sfs, movedDir, epRel, sha256Hex(epData))
	assertScopedFileSHA256(t, env.sfs, movedDir, readmeRel, sha256Hex(readmeData))
	assertScopedFileNotFound(t, env.sfs, env.downloadDir, epRel)
	assertScopedFileNotFound(t, env.sfs, env.downloadDir, readmeRel)

	// Pause seeding torrent -> pausedUP + tracker stopped announce.
	c.mustPostForm("/api/v2/torrents/pause", url.Values{"hashes": {hash}})
	waitQBTorrentInfo(t, c, hash, testPollTimeout, func(item qbTorrentInfoDTO) bool {
		return item.State == "pausedUP" && item.Progress == 1.0
	})
	tracker.waitAnnounce(t, testPollTimeout, func(rec btAnnounceRecord) bool {
		return strings.HasPrefix(rec.peerID, bt.DefaultPeerIDPrefix) && rec.event == "stopped"
	})
	return movedDir
}

func assertQBRenameRecheckAndDelete(
	t *testing.T,
	env *qbConformanceEnv,
	c *qbClient,
	hash string,
	movedDir pathalg.LocalDir,
	epData, readmeData []byte,
) {
	t.Helper()
	// Display rename + renameFile + renameFolder (subfolder and root folder).
	c.mustPostForm("/api/v2/torrents/rename", url.Values{"hash": {hash}, "name": {"Renamed Live Show"}})
	qbPostRetryActiveWorker(t, c, "/api/v2/torrents/renameFile", url.Values{
		"hash": {hash}, "oldPath": {"qb-live-pack/disc1/ep01.bin"}, "newPath": {"qb-live-pack/disc1/episode01.bin"},
	})
	c.mustPostForm("/api/v2/torrents/renameFolder", url.Values{
		"hash": {hash}, "oldPath": {"qb-live-pack/disc1"}, "newPath": {"qb-live-pack/season01"},
	})
	c.mustPostForm("/api/v2/torrents/renameFolder", url.Values{
		"hash": {hash}, "oldPath": {"qb-live-pack"}, "newPath": {"qb-renamed"},
	})

	var infos []qbTorrentInfoDTO
	c.getJSON("/api/v2/torrents/info?hashes="+hash, &infos)
	if len(infos) != 1 || infos[0].Name != "Renamed Live Show" {
		t.Fatalf("info after rename = %+v", infos)
	}
	var files []qbFileDTO
	c.getJSON("/api/v2/torrents/files?hash="+hash, &files)
	wantEp, wantReadme := "qb-renamed/season01/episode01.bin", "qb-renamed/extras/readme.bin"
	if len(files) != 2 || files[0].Name != wantEp || files[1].Name != wantReadme {
		t.Fatalf("files after renameFile/Folder = %+v", files)
	}
	assertScopedFileSHA256(t, env.sfs, movedDir, wantEp, sha256Hex(epData))
	assertScopedFileSHA256(t, env.sfs, movedDir, wantReadme, sha256Hex(readmeData))
	assertScopedFileNotFound(t, env.sfs, movedDir, "qb-live-pack/disc1/ep01.bin")
	assertScopedFileNotFound(t, env.sfs, movedDir, "qb-live-pack/extras/readme.bin")

	// Recheck moved+renamed files -> returns cleanly to pausedUP with progress=1.0.
	c.mustPostForm("/api/v2/torrents/recheck", url.Values{"hashes": {hash}})
	waitQBTorrentInfo(t, c, hash, testPollTimeout, func(item qbTorrentInfoDTO) bool {
		return item.State == "pausedUP" && item.Progress == 1.0
	})

	// Delete with deleteFiles=true -> gone from torrents/info and deleted from disk.
	c.mustPostForm("/api/v2/torrents/delete", url.Values{"hashes": {hash}, "deleteFiles": {"true"}})
	c.getJSON("/api/v2/torrents/info?hashes="+hash, &infos)
	if len(infos) != 0 {
		t.Fatalf("torrent still visible after delete: %+v", infos)
	}
	waitScopedFileNotFound(t, env.sfs, movedDir, wantEp, testPollTimeout)
	waitScopedFileNotFound(t, env.sfs, movedDir, wantReadme, testPollTimeout)
}
