package conformance

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"github.com/wentf9/kakera/internal/routeprefix"
	"go.uber.org/goleak"
)

const (
	trDefaultPrefix = transmission.DefaultPathPrefix
	trTestUser      = "arr"
	trTestPass      = "tr-dedicated-pass-42"
	trTestWebUIStr  = "Kakera-webui-ok"
)

type trConformanceEnv struct {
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
	trHandler   *transmission.Handler
	gwSrv       *httpserver.Server
	httpSrv     *httptest.Server
	fileSrv     *fileServerFixture
	transport   *http.Transport
	httpClient  *http.Client
	closed      bool
}

type trRPCEnvelope struct {
	Result    string                    `json:"result"`
	Arguments map[string]jsontext.Value `json:"arguments"`
	Tag       jsontext.Value            `json:"tag"`
}

type trRPCClient struct {
	t         *testing.T
	baseURL   string
	endpoint  string
	client    *http.Client
	user      string
	pass      string
	sessionID string
	nextTag   int
}

type trAddSummary struct {
	ID         int32  `json:"id"`
	HashString string `json:"hashString"`
	Name       string `json:"name"`
}

type trTrackerDTO struct {
	ID       int    `json:"id"`
	Announce string `json:"announce"`
	Tier     int    `json:"tier"`
}

type trTrackerStat struct {
	ID                    int    `json:"id"`
	Announce              string `json:"announce"`
	Tier                  int    `json:"tier"`
	AnnounceState         int    `json:"announceState"`
	HasAnnounced          bool   `json:"hasAnnounced"`
	LastAnnounceSucceeded bool   `json:"lastAnnounceSucceeded"`
	SeederCount           int    `json:"seederCount"`
	LeecherCount          int    `json:"leecherCount"`
}

type trFileStatDTO struct {
	BytesCompleted int64 `json:"bytesCompleted"`
	Wanted         bool  `json:"wanted"`
	Priority       int   `json:"priority"`
}

type trFileDTO struct {
	BytesCompleted int64  `json:"bytesCompleted"`
	Length         int64  `json:"length"`
	Name           string `json:"name"`
}

type trTorrentDTO struct {
	ID                 int32           `json:"id"`
	HashString         string          `json:"hashString"`
	Name               string          `json:"name"`
	Status             int             `json:"status"`
	TotalSize          int64           `json:"totalSize"`
	SizeWhenDone       int64           `json:"sizeWhenDone"`
	LeftUntilDone      int64           `json:"leftUntilDone"`
	PercentDone        float64         `json:"percentDone"`
	DownloadDir        string          `json:"downloadDir"`
	IsFinished         bool            `json:"isFinished"`
	Error              int             `json:"error"`
	QueuePosition      int64           `json:"queuePosition"`
	Labels             []string        `json:"labels"`
	MagnetLink         string          `json:"magnetLink"`
	SeedRatioMode      int             `json:"seedRatioMode"`
	SeedRatioLimit     float64         `json:"seedRatioLimit"`
	SeedIdleMode       int             `json:"seedIdleMode"`
	SeedIdleLimit      int64           `json:"seedIdleLimit"`
	DownloadLimit      int64           `json:"downloadLimit"`
	DownloadLimited    bool            `json:"downloadLimited"`
	UploadLimit        int64           `json:"uploadLimit"`
	UploadLimited      bool            `json:"uploadLimited"`
	SequentialDownload bool            `json:"sequentialDownload"`
	Wanted             []int           `json:"wanted"`
	Priorities         []int           `json:"priorities"`
	Files              []trFileDTO     `json:"files"`
	FileStats          []trFileStatDTO `json:"fileStats"`
	Trackers           []trTrackerDTO  `json:"trackers"`
	TrackerStats       []trTrackerStat `json:"trackerStats"`
	PeersConnected     int             `json:"peersConnected"`
}

func newTRConformanceEnv(t *testing.T) *trConformanceEnv {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir, tempDir := prepareEnvDirsWithOpts(t, sfs, envOptions{})
	store := openEnvStore(t, ctx, sfs, stateDir)
	eng, fetcher, btEng := startEnvEngine(t, ctx, sfs, store, downloadDir, tempDir, envOptions{})
	cfgBridge := newTestGlobalConfigBridge(t, eng, sfs, compat.GlobalConfigSnapshot{
		Dir:       downloadDir.Raw(),
		BTEnabled: true,
	}, nil, nil)
	apiHandler, trHandler, gwSrv := startTREnvServers(t, sfs, eng, cfgBridge, fetcher, btEng)

	httpSrv := httptest.NewServer(gwSrv.Handler())
	fileSrv := newFileServerFixture()
	tr := &http.Transport{}
	return &trConformanceEnv{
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
		trHandler:   trHandler,
		gwSrv:       gwSrv,
		httpSrv:     httpSrv,
		fileSrv:     fileSrv,
		transport:   tr,
		httpClient:  &http.Client{Transport: tr, Timeout: 10 * time.Second},
	}
}

func startTREnvServers(
	t *testing.T,
	sfs *osfs.ScopedFS,
	eng *engine.Engine,
	cfgBridge compat.GlobalConfigBridge,
	fetcher *hosthttp.Fetcher,
	btEng *bt.Engine,
) (*api.Handler, *transmission.Handler, *httpserver.Server) {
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
	trHandler, err := transmission.NewHandler(transmission.Config{
		Engine:       eng,
		GlobalConfig: cfgBridge,
		Credentials: compat.Credentials{
			Username: trTestUser,
			Password: secret.New(trTestPass),
		},
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		BuildVersion:    transmission.DefaultBuildVersion,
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
		Logger: logger,
	})
	if err != nil {
		_ = apiHandler.Shutdown(context.Background())
		t.Fatalf("transmission.NewHandler: %v", err)
	}
	webUIStub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(trTestWebUIStr))
	})
	gwSrv, err := httpserver.NewServer(httpserver.Config{
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		Logger:          logger,
		NativeAPI:       apiHandler,
		WebUI:           webUIStub,
		CompatMounts: []httpserver.CompatMount{{
			Name:           "transmission",
			Prefix:         trDefaultPrefix,
			IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute,
			Handler:        trHandler,
		}},
	})
	if err != nil {
		_ = trHandler.Shutdown(context.Background())
		_ = apiHandler.Shutdown(context.Background())
		t.Fatalf("httpserver.NewServer: %v", err)
	}
	return apiHandler, trHandler, gwSrv
}

func (e *trConformanceEnv) close() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	e.fileSrv.releaseAll()
	e.transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.trHandler.Shutdown(ctx); err != nil {
		e.t.Errorf("trHandler.Shutdown: %v", err)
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

func (e *trConformanceEnv) newClient() *trRPCClient {
	return &trRPCClient{
		t:        e.t,
		baseURL:  e.httpSrv.URL,
		endpoint: trDefaultPrefix + "/transmission/rpc",
		client:   e.httpClient,
		user:     trTestUser,
		pass:     trTestPass,
	}
}

func (c *trRPCClient) doRaw(method, path, user, pass, sessionID string, body []byte) (int, http.Header, []byte) {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, c.baseURL+path, reader)
	if err != nil {
		c.t.Fatalf("NewRequest(%s %s): %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
	if sessionID != "" {
		req.Header.Set(transmission.SessionIDHeader, sessionID)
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
	return resp.StatusCode, resp.Header.Clone(), raw
}

func (c *trRPCClient) call(method string, args any) (trRPCEnvelope, []byte) {
	c.t.Helper()
	c.nextTag++
	tag := c.nextTag
	payload := map[string]any{"method": method, "tag": tag}
	if args != nil {
		payload["arguments"] = args
	}
	reqBytes, err := jsonv2.Marshal(payload)
	if err != nil {
		c.t.Fatalf("marshal RPC %s: %v", method, err)
	}
	code, hdr, raw := c.doRaw(http.MethodPost, c.endpoint, c.user, c.pass, c.sessionID, reqBytes)
	if code == http.StatusConflict {
		sid := hdr.Get(transmission.SessionIDHeader)
		if len(sid) != 48 {
			c.t.Fatalf("%s 409 session id len = %d (%q), want 48", method, len(sid), sid)
		}
		c.sessionID = sid
		code, _, raw = c.doRaw(http.MethodPost, c.endpoint, c.user, c.pass, c.sessionID, reqBytes)
	}
	if code != http.StatusOK {
		c.t.Fatalf("%s HTTP %d, want 200 (body=%s)", method, code, string(raw))
	}
	var env trRPCEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		c.t.Fatalf("%s decode envelope: %v (raw=%s)", method, err, string(raw))
	}
	var gotTag int
	if err := jsonv2.Unmarshal(env.Tag, &gotTag); err != nil || gotTag != tag {
		c.t.Fatalf("%s tag = %s (err=%v), want %d", method, string(env.Tag), err, tag)
	}
	return env, raw
}

func (c *trRPCClient) callSuccess(method string, args any) (map[string]jsontext.Value, []byte) {
	c.t.Helper()
	env, raw := c.call(method, args)
	if env.Result != "success" {
		c.t.Fatalf("%s result = %q, want success (raw=%s)", method, env.Result, string(raw))
	}
	return env.Arguments, raw
}

func decodeField[T any](t *testing.T, args map[string]jsontext.Value, key string) T {
	t.Helper()
	raw, ok := args[key]
	if !ok {
		t.Fatalf("missing key %q in %+v", key, args)
	}
	var out T
	if err := jsonv2.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal key %q (%s): %v", key, string(raw), err)
	}
	return out
}

func TestTransmissionArrConformance_AuthCSRFMountingAndSession(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newTRConformanceEnv(t)
	defer env.close()

	client := env.newClient()
	assertTRAuthCSRFAndRotation(t, env, client)
	assertTRCustomPrefixMount(t, env, client)
	assertTRSessionAndFreeSpace(t, env, client)
}

func assertTRAuthCSRFAndRotation(t *testing.T, env *trConformanceEnv, client *trRPCClient) {
	t.Helper()
	const defaultRPC = trDefaultPrefix + "/transmission/rpc"
	reqBody := []byte(`{"method":"session-get","tag":42}`)

	// Unauthenticated request -> 401 without leaking X-Transmission-Session-Id.
	code, hdr, _ := client.doRaw(http.MethodPost, defaultRPC, "", "", "", reqBody)
	if code != http.StatusUnauthorized || hdr.Get(transmission.SessionIDHeader) != "" {
		t.Fatalf("unauth POST = (%d, sid=%q), want (401, empty)", code, hdr.Get(transmission.SessionIDHeader))
	}
	if authHdr := hdr.Get("WWW-Authenticate"); !strings.Contains(authHdr, `Basic realm="Transmission"`) {
		t.Fatalf("WWW-Authenticate = %q, want Basic realm Transmission", authHdr)
	}

	// Wrong password and server.secret -> 401 without leaking X-Transmission-Session-Id (independent credentials).
	for _, badPass := range []string{"wrong-pass", testRPCSecret} {
		code, hdr, _ = client.doRaw(http.MethodPost, defaultRPC, trTestUser, badPass, "", reqBody)
		if code != http.StatusUnauthorized || hdr.Get(transmission.SessionIDHeader) != "" {
			t.Fatalf("bad-pass POST = (%d, sid=%q), want (401, empty)", code, hdr.Get(transmission.SessionIDHeader))
		}
	}

	// CORS OPTIONS preflight exposes X-Transmission-Session-Id.
	code, hdr, _ = client.doRaw(http.MethodOptions, defaultRPC, "", "", "", nil)
	if code != http.StatusNoContent || !strings.Contains(hdr.Get("Access-Control-Expose-Headers"), transmission.SessionIDHeader) {
		t.Fatalf("OPTIONS = (%d, expose=%q), want (204, expose %s)", code, hdr.Get("Access-Control-Expose-Headers"), transmission.SessionIDHeader)
	}

	// *arr TransmissionProxy.AuthenticateClient sends GET <prefix>/rpc to obtain 409 + X-Transmission-Session-Id.
	code, hdr, _ = client.doRaw(http.MethodGet, defaultRPC, "", "", "", nil)
	if code != http.StatusUnauthorized || hdr.Get(transmission.SessionIDHeader) != "" {
		t.Fatalf("unauth GET = (%d, sid=%q), want (401, empty)", code, hdr.Get(transmission.SessionIDHeader))
	}
	code, hdr, _ = client.doRaw(http.MethodGet, defaultRPC, trTestUser, trTestPass, "", nil)
	getSID := hdr.Get(transmission.SessionIDHeader)
	if code != http.StatusConflict || !isLowerHex(getSID, 48) {
		t.Fatalf("auth GET handshake = (%d, sid=%q), want (409, 48-char lower hex)", code, getSID)
	}
	code, hdr, _ = client.doRaw(http.MethodGet, defaultRPC, trTestUser, trTestPass, getSID, nil)
	if code != http.StatusMethodNotAllowed || hdr.Get("Allow") != "POST, OPTIONS" || hdr.Get(transmission.SessionIDHeader) != "" {
		t.Fatalf("auth GET with valid sid = (%d, allow=%q, sid=%q), want (405, POST, OPTIONS, empty)",
			code, hdr.Get("Allow"), hdr.Get(transmission.SessionIDHeader))
	}

	// Valid dedicated password without CSRF token -> 409 with 48-char hex session ID.
	code, hdr, _ = client.doRaw(http.MethodPost, defaultRPC, trTestUser, trTestPass, "", reqBody)
	sid := hdr.Get(transmission.SessionIDHeader)
	if code != http.StatusConflict || sid != getSID || !isLowerHex(sid, 48) {
		t.Fatalf("first auth POST = (%d, sid=%q), want (409, %q)", code, sid, getSID)
	}
	if !strings.Contains(hdr.Get("Access-Control-Expose-Headers"), transmission.SessionIDHeader) {
		t.Fatalf("409 Access-Control-Expose-Headers = %q, want %s", hdr.Get("Access-Control-Expose-Headers"), transmission.SessionIDHeader)
	}

	// Retry with session ID succeeds on both /transmission/rpc and /transmission/rpc/.
	client.sessionID = sid
	_, _ = client.callSuccess("session-get", nil)
	client.endpoint = defaultRPC + "/"
	_, _ = client.callSuccess("session-get", nil)
	client.endpoint = defaultRPC

	// Rotate dedicated Transmission password via UpdateRuntime.
	const rotatedPass = "tr-rotated-pass-99"
	if err := env.trHandler.UpdateRuntime(transmission.RuntimeUpdate{
		Credentials: compat.Credentials{
			Username: trTestUser,
			Password: secret.New(rotatedPass),
		},
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
	}); err != nil {
		t.Fatalf("UpdateRuntime(rotate): %v", err)
	}

	// Old dedicated password now rejected with 401; rotated password triggers 409 session rotation + auto-retry.
	code, hdr, _ = client.doRaw(http.MethodPost, defaultRPC, trTestUser, trTestPass, sid, reqBody)
	if code != http.StatusUnauthorized || hdr.Get(transmission.SessionIDHeader) != "" {
		t.Fatalf("old dedicated pass after rotation = (%d, sid=%q), want (401, empty)", code, hdr.Get(transmission.SessionIDHeader))
	}
	client.pass = rotatedPass
	_, _ = client.callSuccess("session-get", nil)
	if client.sessionID == sid || !isLowerHex(client.sessionID, 48) {
		t.Fatalf("session ID after credential rotation = %q (old=%q), want new 48-char hex", client.sessionID, sid)
	}
}

func assertTRCustomPrefixMount(t *testing.T, env *trConformanceEnv, client *trRPCClient) {
	t.Helper()
	if err := env.gwSrv.UpdateCompatMounts([]httpserver.CompatMount{{
		Name:           "transmission",
		Prefix:         "/tr",
		IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute,
		Handler:        env.trHandler,
	}}); err != nil {
		t.Fatalf("UpdateCompatMounts(/tr): %v", err)
	}

	// Custom prefix serves /tr/transmission/rpc and /tr/transmission/rpc/ (including *arr GET 409 handshake).
	code, hdr, _ := client.doRaw(http.MethodGet, "/tr/transmission/rpc", client.user, client.pass, "", nil)
	if code != http.StatusConflict || hdr.Get(transmission.SessionIDHeader) != client.sessionID {
		t.Fatalf("prefixed GET handshake = (%d, sid=%q), want (409, %q)", code, hdr.Get(transmission.SessionIDHeader), client.sessionID)
	}
	client.endpoint = "/tr/transmission/rpc"
	_, _ = client.callSuccess("session-get", nil)
	client.endpoint = "/tr/transmission/rpc/"
	_, _ = client.callSuccess("session-get", nil)

	// Old default unprefixed route now falls through to WebUI instead of Transmission RPC.
	var body []byte
	code, hdr, body = client.doRaw(http.MethodPost, trDefaultPrefix+"/transmission/rpc", "", "", "", []byte(`{"method":"session-get"}`))
	if code != http.StatusOK || string(body) != trTestWebUIStr || hdr.Get(transmission.SessionIDHeader) != "" {
		t.Fatalf("old prefix POST after /tr mount = (%d, %q, sid=%q), want WebUI fallback", code, string(body), hdr.Get(transmission.SessionIDHeader))
	}

	// Native /kakera/api/v1/health and / WebUI remain clean and healthy.
	code, _, body = client.doRaw(http.MethodGet, "/kakera/api/v1/health", "", "", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/health = %d (%s), want 200", code, string(body))
	}
	code, _, body = client.doRaw(http.MethodGet, "/", "", "", "", nil)
	if code != http.StatusOK || string(body) != trTestWebUIStr {
		t.Fatalf("GET / WebUI = (%d, %q), want (200, %q)", code, string(body), trTestWebUIStr)
	}

	// Keep endpoint at /tr/transmission/rpc for subsequent checks.
	client.endpoint = "/tr/transmission/rpc"
}

func assertTRSessionAndFreeSpace(t *testing.T, env *trConformanceEnv, client *trRPCClient) {
	t.Helper()
	sessArgs, _ := client.callSuccess("session-get", nil)
	if got := decodeField[int](t, sessArgs, "rpc-version"); got != transmission.RPCVersion {
		t.Fatalf("rpc-version = %d, want %d", got, transmission.RPCVersion)
	}
	if got := decodeField[int](t, sessArgs, "rpc-version-minimum"); got != transmission.RPCVersionMinimum {
		t.Fatalf("rpc-version-minimum = %d, want %d", got, transmission.RPCVersionMinimum)
	}
	if got := decodeField[string](t, sessArgs, "download-dir"); got != env.downloadDir.Raw() {
		t.Fatalf("download-dir = %q, want %q", got, env.downloadDir.Raw())
	}
	units := decodeField[map[string]any](t, sessArgs, "units")
	if got, _ := units["speed-bytes"].(float64); int(got) != 1000 {
		t.Fatalf("units.speed-bytes = %v, want 1000", units["speed-bytes"])
	}
	if got := decodeField[int](t, sessArgs, "peer-port"); got != env.btEng.EffectiveClientConfig().ListenPort {
		t.Fatalf("peer-port = %d, want %d", got, env.btEng.EffectiveClientConfig().ListenPort)
	}

	// session-set: verify kB/s -> B/s (*1000), seedRatioLimit, and #77 idle-seeding-limit-enabled=false safety.
	_, _ = client.callSuccess("session-set", map[string]any{
		"speed-limit-down":           250,
		"speed-limit-down-enabled":   true,
		"speed-limit-up":             125,
		"speed-limit-up-enabled":     true,
		"seedRatioLimit":             2.5,
		"seedRatioLimited":           true,
		"idle-seeding-limit":         0,
		"idle-seeding-limit-enabled": false,
		"download-queue-size":        4,
	})
	sessArgs, _ = client.callSuccess("session-get", nil)
	if dl := decodeField[int64](t, sessArgs, "speed-limit-down"); dl != 250 || !decodeField[bool](t, sessArgs, "speed-limit-down-enabled") {
		t.Fatalf("speed-limit-down mismatch: %+v", sessArgs)
	}
	if ul := decodeField[int64](t, sessArgs, "speed-limit-up"); ul != 125 || !decodeField[bool](t, sessArgs, "speed-limit-up-enabled") {
		t.Fatalf("speed-limit-up mismatch: %+v", sessArgs)
	}
	if decodeField[bool](t, sessArgs, "idle-seeding-limit-enabled") {
		t.Fatalf("idle-seeding-limit-enabled = true, want false (#77 contract)")
	}
	snap, err := env.eng.RuntimeConfig().GlobalOptions(context.Background())
	if err != nil {
		t.Fatalf("RuntimeConfig.GlobalOptions: %v", err)
	}
	if snap.Options.MaxOverallDownloadLimit.BytesPerSec() != 250_000 || snap.Options.MaxOverallUploadLimit.BytesPerSec() != 125_000 {
		t.Fatalf("engine speed limits = (%d, %d), want (250000, 125000)",
			snap.Options.MaxOverallDownloadLimit.BytesPerSec(), snap.Options.MaxOverallUploadLimit.BytesPerSec())
	}
	if !snap.Options.SeedTime.IsUnlimited() {
		t.Fatalf("Options.SeedTime = %v, want unlimited when idle-seeding-limit-enabled=false", snap.Options.SeedTime)
	}

	// Disable speed limits via session-set and verify reset to unlimited.
	_, _ = client.callSuccess("session-set", map[string]any{
		"speed-limit-down-enabled": false,
		"speed-limit-up-enabled":   false,
	})
	sessArgs, _ = client.callSuccess("session-get", nil)
	if decodeField[bool](t, sessArgs, "speed-limit-down-enabled") || decodeField[bool](t, sessArgs, "speed-limit-up-enabled") {
		t.Fatalf("speed limits remained enabled after disabling: %+v", sessArgs)
	}

	// session-stats on empty engine.
	statsArgs, _ := client.callSuccess("session-stats", nil)
	if cnt := decodeField[int](t, statsArgs, "torrentCount"); cnt != 0 {
		t.Fatalf("initial torrentCount = %d, want 0", cnt)
	}

	// free-space on real ScopedFS downloadDir and rejection of traversal path.
	fsArgs, _ := client.callSuccess("free-space", map[string]any{"path": env.downloadDir.Raw()})
	if gotPath := decodeField[string](t, fsArgs, "path"); gotPath != env.downloadDir.Raw() {
		t.Fatalf("free-space path = %q, want %q", gotPath, env.downloadDir.Raw())
	}
	if sizeBytes := decodeField[int64](t, fsArgs, "size-bytes"); sizeBytes <= 0 {
		t.Fatalf("free-space size-bytes = %d, want > 0", sizeBytes)
	}
	badFS, _ := client.call("free-space", map[string]any{"path": "../escape"})
	if badFS.Result == "success" || !strings.Contains(badFS.Result, "invalid path") {
		t.Fatalf("free-space(../escape) result = %q, want invalid path error", badFS.Result)
	}
}

func TestTransmissionArrConformance_AddDuplicateAndQueueAndSet(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newTRConformanceEnv(t)
	defer env.close()
	client := env.newClient()

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "torrents"))
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	metaTorrent := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:     "arr-meta-pack",
		pieceLen: 16384,
		announce: "http://127.0.0.1:9/announce",
		files: []richBTFileSpec{
			{path: []string{"a.bin"}, data: makeDeterministicPayload(0x11, 20<<10)},
			{path: []string{"b.bin"}, data: makeDeterministicPayload(0x12, 20<<10)},
			{path: []string{"c.bin"}, data: makeDeterministicPayload(0x13, 20<<10)},
		},
	})
	httpTorrent := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:     "arr-http-pack",
		pieceLen: 16384,
		announce: "http://127.0.0.1:9/announce",
		files: []richBTFileSpec{
			{path: []string{"one.bin"}, data: makeDeterministicPayload(0x21, 18<<10)},
			{path: []string{"two.bin"}, data: makeDeterministicPayload(0x22, 18<<10)},
		},
	})
	httpMetaURL := env.fileSrv.addStatic("/downloads/http-pack.torrent", httpTorrent.metaBlob, "")
	const magSecret = "mag-passkey-secret-7788"
	const magHash = "0123456789abcdef0123456789abcdef01234567"
	magnetURI := "magnet:?xt=urn:btih:" + magHash + "&dn=arr-magnet-pack&tr=http%3A%2F%2F127.0.0.1%3A9%2Fannounce%3Fpasskey%3D" + magSecret

	// 1. Add via base64 metainfo, magnet URI, and HTTP .torrent URL; verify duplicates for all 3.
	b64Meta := base64.StdEncoding.EncodeToString(metaTorrent.metaBlob)
	addedMeta := mustTRTorrentAdd(t, client, map[string]any{
		"metainfo":       b64Meta,
		"paused":         true,
		"labels":         []string{"sonarr"},
		"files-unwanted": []int{1},
		"priority-high":  []int{0},
		"priority-low":   []int{2},
	}, "torrent-added")
	addedMagnet := mustTRTorrentAdd(t, client, map[string]any{
		"filename": magnetURI,
		"paused":   true,
	}, "torrent-added")
	addedHTTP := mustTRTorrentAdd(t, client, map[string]any{
		"filename": httpMetaURL,
		"paused":   true,
	}, "torrent-added")

	assertDistinctAddSummaries(t, addedMeta, addedMagnet, addedHTTP, metaTorrent.meta.InfoHash.String(), magHash, httpTorrent.meta.InfoHash.String())
	if recs := env.fileSrv.recordedFor("/downloads/http-pack.torrent"); len(recs) != 1 {
		t.Fatalf("HTTP torrent URL fetch count = %d, want 1", len(recs))
	}

	// Duplicates must return torrent-duplicate with identical compact int32 ID and hashString.
	dupMeta := mustTRTorrentAdd(t, client, map[string]any{"metainfo": b64Meta, "paused": true}, "torrent-duplicate")
	dupMag := mustTRTorrentAdd(t, client, map[string]any{"filename": magnetURI, "paused": true}, "torrent-duplicate")
	dupHTTP := mustTRTorrentAdd(t, client, map[string]any{"filename": httpMetaURL, "paused": true}, "torrent-duplicate")
	if dupMeta.ID != addedMeta.ID || dupMag.ID != addedMagnet.ID || dupHTTP.ID != addedHTTP.ID {
		t.Fatalf("duplicate IDs = (%d, %d, %d), want (%d, %d, %d)",
			dupMeta.ID, dupMag.ID, dupHTTP.ID, addedMeta.ID, addedMagnet.ID, addedHTTP.ID)
	}

	// Verify magnetLink redacts query passkey.
	magGot, magRaw := mustTRTorrentGetOne(t, client, []any{addedMagnet.ID}, []string{"id", "hashString", "magnetLink"})
	if magGot.HashString != magHash || strings.Contains(string(magRaw), magSecret) {
		t.Fatalf("magnet torrent-get leaked secret or mismatched hash: %s", string(magRaw))
	}

	// 2. Exercise torrent-set (labels, seed limits, speed limits, file selection & priorities, #77 seedIdleMode).
	assertTRTorrentSetMutations(t, env, client, addedMeta, addedHTTP)

	// 3. Exercise queue-move-top / down / bottom / up across the 3 paused torrents.
	assertTRQueueMoves(t, client, addedMeta.ID, addedMagnet.ID, addedHTTP.ID)
}

func mustTRTorrentAdd(t *testing.T, client *trRPCClient, args map[string]any, wantKey string) trAddSummary {
	t.Helper()
	res, raw := client.callSuccess("torrent-add", args)
	if _, ok := res[wantKey]; !ok {
		t.Fatalf("torrent-add missing %q (raw=%s)", wantKey, string(raw))
	}
	return decodeField[trAddSummary](t, res, wantKey)
}

func assertDistinctAddSummaries(t *testing.T, a, b, c trAddSummary, hashA, hashB, hashC string) {
	t.Helper()
	if a.ID < 1 || b.ID < 1 || c.ID < 1 || a.ID == b.ID || a.ID == c.ID || b.ID == c.ID {
		t.Fatalf("expected distinct positive compact int32 IDs, got (%d, %d, %d)", a.ID, b.ID, c.ID)
	}
	if a.HashString != strings.ToLower(hashA) || b.HashString != strings.ToLower(hashB) || c.HashString != strings.ToLower(hashC) {
		t.Fatalf("hashes = (%q, %q, %q), want (%q, %q, %q)", a.HashString, b.HashString, c.HashString, hashA, hashB, hashC)
	}
}

func assertTRTorrentSetMutations(t *testing.T, env *trConformanceEnv, client *trRPCClient, metaSum, httpSum trAddSummary) {
	t.Helper()
	fields := []string{
		"id", "hashString", "labels", "seedRatioMode", "seedRatioLimit",
		"seedIdleMode", "seedIdleLimit", "downloadLimit", "downloadLimited",
		"uploadLimit", "uploadLimited", "sequentialDownload", "wanted", "priorities", "fileStats",
	}
	// Verify initial torrent-add selection/priorities first.
	before, _ := mustTRTorrentGetOne(t, client, []any{metaSum.ID}, fields)
	if !slices.Equal(before.Wanted, []int{1, 0, 1}) || !slices.Equal(before.Priorities, []int{1, 0, -1}) {
		t.Fatalf("initial wanted/priorities = (%v, %v), want ([1 0 1], [1 0 -1])", before.Wanted, before.Priorities)
	}

	// Update via torrent-set using uppercase hashString selector to also verify case-insensitive hash lookup.
	_, _ = client.callSuccess("torrent-set", map[string]any{
		"ids":                []any{strings.ToUpper(metaSum.HashString)},
		"labels":             []string{"sonarr", "uhd"},
		"seedRatioLimit":     3.5,
		"seedRatioMode":      1,
		"seedIdleLimit":      60,
		"seedIdleMode":       1,
		"downloadLimit":      300,
		"downloadLimited":    true,
		"uploadLimit":        150,
		"uploadLimited":      true,
		"sequentialDownload": true,
		"files-wanted":       []int{1},
		"files-unwanted":     []int{2},
		"priority-normal":    []int{0},
		"priority-high":      []int{1},
		"priority-low":       []int{2},
	})
	after, _ := mustTRTorrentGetOne(t, client, []any{metaSum.ID}, fields)
	if !slices.Equal(after.Labels, []string{"sonarr", "uhd"}) {
		t.Fatalf("labels = %v, want [sonarr uhd]", after.Labels)
	}
	if after.SeedRatioMode != 1 || after.SeedRatioLimit != 3.5 || after.SeedIdleMode != 1 || after.SeedIdleLimit != 60 {
		t.Fatalf("seed limits = (ratio %d/%.1f, idle %d/%d)", after.SeedRatioMode, after.SeedRatioLimit, after.SeedIdleMode, after.SeedIdleLimit)
	}
	if after.DownloadLimit != 300 || !after.DownloadLimited || after.UploadLimit != 150 || !after.UploadLimited || !after.SequentialDownload {
		t.Fatalf("speed/seq options = %+v", after)
	}
	if !slices.Equal(after.Wanted, []int{1, 1, 0}) || !slices.Equal(after.Priorities, []int{0, 1, -1}) {
		t.Fatalf("updated wanted/priorities = (%v, %v), want ([1 1 0], [0 1 -1])", after.Wanted, after.Priorities)
	}
	if len(after.FileStats) != 3 || !after.FileStats[0].Wanted || !after.FileStats[1].Wanted || after.FileStats[2].Wanted ||
		after.FileStats[0].Priority != 0 || after.FileStats[1].Priority != 1 || after.FileStats[2].Priority != -1 {
		t.Fatalf("updated fileStats = %+v", after.FileStats)
	}

	assertTRTorrentSetSeedTime3State(t, env, client, httpSum)
}

func assertTRTorrentSetSeedTime3State(t *testing.T, env *trConformanceEnv, client *trRPCClient, httpSum trAddSummary) {
	t.Helper()
	// Verify 3-state SeedTime contract:
	// seedIdleMode=2 sets SeedTimeUnlimited (reads back mode=2); seedIdleMode=0 clears override to None (reads back mode=0).
	_, _ = client.callSuccess("torrent-set", map[string]any{"ids": []any{httpSum.ID}, "seedIdleMode": 2, "seedIdleLimit": 0})
	httpUnlimited, _ := mustTRTorrentGetOne(t, client, []any{httpSum.ID}, []string{"id", "seedIdleMode", "seedIdleLimit"})
	if httpUnlimited.SeedIdleMode != 2 {
		t.Fatalf("httpSum seedIdleMode(unlimited) = %d, want 2", httpUnlimited.SeedIdleMode)
	}
	tasksUnlimited, err := compat.ListBTTasks(context.Background(), env.eng.Tasks())
	if err != nil {
		t.Fatalf("ListBTTasks(unlimited): %v", err)
	}
	for _, btTask := range tasksUnlimited {
		if compat.TaskHash(btTask) == httpSum.HashString {
			st, ok := btTask.Options.SeedTime.Get()
			if !ok || !st.IsUnlimited() {
				t.Fatalf("httpSum(mode=2) Options.SeedTime = %v, want Some(unlimited)", btTask.Options.SeedTime)
			}
		}
	}

	_, _ = client.callSuccess("torrent-set", map[string]any{"ids": []any{httpSum.ID}, "seedIdleMode": 0, "seedIdleLimit": 0})
	httpGot, _ := mustTRTorrentGetOne(t, client, []any{httpSum.ID}, []string{"id", "seedIdleMode", "seedIdleLimit"})
	if httpGot.SeedIdleMode != 0 {
		t.Fatalf("httpSum seedIdleMode(inherit) = %d, want 0", httpGot.SeedIdleMode)
	}
	tasks, err := compat.ListBTTasks(context.Background(), env.eng.Tasks())
	if err != nil {
		t.Fatalf("ListBTTasks: %v", err)
	}
	for _, btTask := range tasks {
		if compat.TaskHash(btTask) == httpSum.HashString && btTask.Options.SeedTime.IsSome() {
			t.Fatalf("httpSum(mode=0) Options.SeedTime unexpectedly set to Some(%v)", btTask.Options.SeedTime)
		}
	}
}

func assertTRQueueMoves(t *testing.T, client *trRPCClient, id1, id2, id3 int32) {
	t.Helper()
	assertOrder := func(step string, want []int32) {
		t.Helper()
		list, _ := mustTRTorrentGetList(t, client, nil, []string{"id", "queuePosition"})
		slices.SortFunc(list, func(a, b trTorrentDTO) int {
			if a.QueuePosition < b.QueuePosition {
				return -1
			}
			if a.QueuePosition > b.QueuePosition {
				return 1
			}
			return 0
		})
		got := make([]int32, len(list))
		for i, item := range list {
			got[i] = item.ID
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s queue order = %v, want %v", step, got, want)
		}
	}

	assertOrder("initial", []int32{id1, id2, id3})
	_, _ = client.callSuccess("queue-move-top", map[string]any{"ids": []any{id3}})
	assertOrder("after queue-move-top(id3)", []int32{id3, id1, id2})
	_, _ = client.callSuccess("queue-move-down", map[string]any{"ids": []any{id3}})
	assertOrder("after queue-move-down(id3)", []int32{id1, id3, id2})
	_, _ = client.callSuccess("queue-move-bottom", map[string]any{"ids": []any{id1}})
	assertOrder("after queue-move-bottom(id1)", []int32{id3, id2, id1})
	_, _ = client.callSuccess("queue-move-up", map[string]any{"ids": []any{id1}})
	assertOrder("after queue-move-up(id1)", []int32{id3, id1, id2})
}

func TestTransmissionArrConformance_LiveBTReannounceMoveRenameVerifyDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		pathPasskey  = "a1b2c3d4e5f60718293a4b5c6d7e8f90"
		queryPasskey = "pt-secret-query-998877"
		torrentName  = "arr-live-pack"
	)
	tracker := newTRPasskeyTracker(t, pathPasskey, queryPasskey, 1800)
	defer tracker.close()

	env := newTRConformanceEnv(t)
	defer env.close()
	client := env.newClient()

	// Configure global seeding options via Transmission RPC (#77: idle-seeding-limit-enabled=false leaves SeedTime None).
	_, _ = client.callSuccess("session-set", map[string]any{
		"seedRatioLimit":             100.0,
		"seedRatioLimited":           true,
		"idle-seeding-limit":         0,
		"idle-seeding-limit-enabled": false,
	})

	// Add and complete a real non-BT HTTP task to prove BT-only isolation in torrent-get and session-stats.
	httpPayload := makeDeterministicPayload(0x61, 32<<10)
	httpURL := env.fileSrv.addStatic("/files/non-bt.bin", httpPayload, "")
	addAndWaitHTTPCompleted(t, env, httpURL)

	// Build multi-file torrent with nested dirs and start real local loopback seeder.
	epData := makeDeterministicPayload(0x71, 96<<10)
	readmeData := makeDeterministicPayload(0x72, 48<<10)
	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(seed): %v", err)
	}
	built := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:     torrentName,
		pieceLen: 16384,
		announce: tracker.url(),
		files: []richBTFileSpec{
			{path: []string{"disc1", "ep01.bin"}, data: epData},
			{path: []string{"extras", "readme.bin"}, data: readmeData},
		},
	})
	stopSeeder := startTRLoopbackSeeder(t, env.sfs, seedDir, built, tracker)
	defer stopSeeder()

	// Add via Transmission torrent-add and wait for live download -> seeding with live trackerStats.
	added := mustTRTorrentAdd(t, client, map[string]any{
		"metainfo": base64.StdEncoding.EncodeToString(built.metaBlob),
		"paused":   false,
		"labels":   []string{"radarr"},
	}, "torrent-added")

	assertLiveSeedingAndIsolation(t, env, client, added, built.meta.TotalLength, pathPasskey, queryPasskey)
	assertLiveReannounce(t, client, tracker, added.ID)

	// Move while seeding (move=true) -> verify real disk relocation, then stop -> verify status=0 & isFinished=true.
	movedDir := assertMoveLocationDisk(t, env, client, added.ID, torrentName, epData, readmeData)
	assertStopAndFinished(t, client, tracker, added.ID)

	// Rename file, subfolder, and top-level folder -> verify on disk and in torrent-get.
	assertRenamePathsDisk(t, env, client, added.ID, movedDir, epData, readmeData)

	// Verify (Recheck) the moved+renamed files, test move=false, then delete-local-data=true and verify disk deletion.
	assertVerifyNoMoveAndDeleteDisk(t, env, client, added.ID, movedDir, epData, readmeData)
}

func addAndWaitHTTPCompleted(t *testing.T, env *trConformanceEnv, rawURL string) {
	t.Helper()
	ctx := context.Background()
	added, err := env.eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{rawURL}})
	if err != nil {
		t.Fatalf("AddURI(http): %v", err)
	}
	deadline := time.Now().Add(testPollTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	for {
		cur, gErr := env.eng.Tasks().Get(ctx, added.ID)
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

func assertLiveSeedingAndIsolation(
	t *testing.T,
	env *trConformanceEnv,
	client *trRPCClient,
	added trAddSummary,
	wantSize int64,
	pathPasskey, queryPasskey string,
) {
	t.Helper()
	fields := []string{
		"id", "hashString", "name", "status", "percentDone", "leftUntilDone", "isFinished",
		"totalSize", "sizeWhenDone", "downloadDir", "labels", "files", "trackers", "trackerStats",
		"magnetLink", "peersConnected", "peers",
	}
	seeding, raw := waitTRTorrentMatch(t, client, []any{added.ID}, fields, testPollTimeout, func(item trTorrentDTO) bool {
		return item.Status == 6 && len(item.TrackerStats) == 1 && item.TrackerStats[0].HasAnnounced && item.TrackerStats[0].LastAnnounceSucceeded
	})
	if seeding.ID < 1 || seeding.ID >= 1000 || seeding.HashString != added.HashString {
		t.Fatalf("unexpected seeding ID/hash: %+v", seeding)
	}
	if seeding.PercentDone != 1.0 || seeding.LeftUntilDone != 0 || seeding.IsFinished {
		t.Fatalf("seeding metrics mismatch: pct=%v left=%d finished=%v", seeding.PercentDone, seeding.LeftUntilDone, seeding.IsFinished)
	}
	if seeding.TotalSize != wantSize || seeding.SizeWhenDone != wantSize || seeding.DownloadDir != env.downloadDir.Raw() {
		t.Fatalf("seeding size/dir mismatch: total=%d whenDone=%d dir=%q", seeding.TotalSize, seeding.SizeWhenDone, seeding.DownloadDir)
	}
	if !slices.Equal(seeding.Labels, []string{"radarr"}) {
		t.Fatalf("seeding labels = %v, want [radarr]", seeding.Labels)
	}
	ts := seeding.TrackerStats[0]
	if ts.AnnounceState != 1 || ts.SeederCount != 1 || ts.LeecherCount != 1 {
		t.Fatalf("unexpected trackerStats: %+v", ts)
	}
	if len(seeding.Trackers) != 1 || seeding.Trackers[0].Announce == "" || !strings.HasPrefix(seeding.MagnetLink, "magnet:?xt=urn:btih:") {
		t.Fatalf("unexpected trackers/magnetLink: trackers=%+v magnet=%q", seeding.Trackers, seeding.MagnetLink)
	}
	if strings.Contains(string(raw), pathPasskey) || strings.Contains(string(raw), queryPasskey) {
		t.Fatalf("passkey leaked in torrent-get response: %s", string(raw))
	}

	// Non-BT HTTP task must stay invisible in torrent-get (all + recently-active) and session-stats.
	allList, _ := mustTRTorrentGetList(t, client, nil, []string{"id", "hashString"})
	if len(allList) != 1 || allList[0].ID != added.ID {
		t.Fatalf("torrent-get(all) = %+v, want only BT task %d", allList, added.ID)
	}
	recentArgs, _ := client.callSuccess("torrent-get", map[string]any{"ids": "recently-active", "fields": []string{"id"}})
	recentList := decodeField[[]trTorrentDTO](t, recentArgs, "torrents")
	removedList := decodeField[[]int32](t, recentArgs, "removed")
	if len(recentList) != 1 || recentList[0].ID != added.ID || len(removedList) != 0 {
		t.Fatalf("recently-active = (torrents=%+v, removed=%v)", recentList, removedList)
	}
	statsArgs, _ := client.callSuccess("session-stats", nil)
	if decodeField[int](t, statsArgs, "torrentCount") != 1 || decodeField[int](t, statsArgs, "activeTorrentCount") != 1 {
		t.Fatalf("session-stats leaked non-BT task: %+v", statsArgs)
	}
}

func assertLiveReannounce(t *testing.T, client *trRPCClient, tracker *trPasskeyTracker, id int32) {
	t.Helper()
	before := tracker.clientAnnounceCount(bt.DefaultPeerIDPrefix)
	tracker.setCounts(9, 3)

	_, _ = client.callSuccess("torrent-reannounce", map[string]any{"ids": []any{id}})
	tracker.waitClientAnnounceCount(t, testPollTimeout, bt.DefaultPeerIDPrefix, before+1)

	updated, _ := waitTRTorrentMatch(t, client, []any{id}, []string{"id", "trackerStats"}, testPollTimeout, func(item trTorrentDTO) bool {
		return len(item.TrackerStats) == 1 && item.TrackerStats[0].SeederCount == 9 && item.TrackerStats[0].LeecherCount == 3
	})
	if len(updated.TrackerStats) != 1 || updated.TrackerStats[0].SeederCount != 9 || updated.TrackerStats[0].LeecherCount != 3 {
		t.Fatalf("trackerStats after reannounce = %+v, want seeds=9 leechers=3", updated.TrackerStats)
	}
}

func assertMoveLocationDisk(
	t *testing.T,
	env *trConformanceEnv,
	client *trRPCClient,
	id int32,
	torrentName string,
	epData, readmeData []byte,
) pathalg.LocalDir {
	t.Helper()
	movedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "moved"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(moved): %v", err)
	}
	if err := env.sfs.EnsureRoot(movedDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(moved): %v", err)
	}
	_, _ = client.callSuccess("torrent-set-location", map[string]any{
		"ids":      []any{id},
		"location": movedDir.Raw(),
		"move":     true,
	})

	got, _ := mustTRTorrentGetOne(t, client, []any{id}, []string{"id", "downloadDir"})
	if got.DownloadDir != movedDir.Raw() {
		t.Fatalf("downloadDir after move=true = %q, want %q", got.DownloadDir, movedDir.Raw())
	}
	epRel := torrentName + "/disc1/ep01.bin"
	readmeRel := torrentName + "/extras/readme.bin"
	assertScopedFileSHA256(t, env.sfs, movedDir, epRel, sha256Hex(epData))
	assertScopedFileSHA256(t, env.sfs, movedDir, readmeRel, sha256Hex(readmeData))
	assertScopedFileNotFound(t, env.sfs, env.downloadDir, epRel)
	assertScopedFileNotFound(t, env.sfs, env.downloadDir, readmeRel)
	return movedDir
}

func assertStopAndFinished(t *testing.T, client *trRPCClient, tracker *trPasskeyTracker, id int32) {
	t.Helper()
	stopFields := []string{"id", "status", "isFinished", "percentDone", "leftUntilDone"}
	_, _ = client.callSuccess("torrent-stop", map[string]any{"ids": []any{id}})
	stopped, _ := waitTRTorrentMatch(t, client, []any{id}, stopFields, testPollTimeout, func(item trTorrentDTO) bool {
		return item.Status == 0 && item.IsFinished
	})
	if stopped.PercentDone != 1.0 || stopped.LeftUntilDone != 0 {
		t.Fatalf("stopped torrent metrics = %+v, want percentDone=1 leftUntilDone=0", stopped)
	}
	tracker.waitAnnounce(t, testPollTimeout, func(rec btAnnounceRecord) bool {
		return strings.HasPrefix(rec.peerID, bt.DefaultPeerIDPrefix) && rec.event == "stopped"
	})

	// Resume via torrent-start -> seeding (status=6), then stop again to finish.
	callRetryActiveWorker(t, client, "torrent-start", map[string]any{"ids": []any{id}})
	_, _ = waitTRTorrentMatch(t, client, []any{id}, []string{"id", "status", "isFinished"}, testPollTimeout, func(item trTorrentDTO) bool {
		return item.Status == 6 && !item.IsFinished
	})
	_, _ = client.callSuccess("torrent-stop", map[string]any{"ids": []any{id}})
	_, _ = waitTRTorrentMatch(t, client, []any{id}, stopFields, testPollTimeout, func(item trTorrentDTO) bool {
		return item.Status == 0 && item.IsFinished
	})
}

func assertRenamePathsDisk(
	t *testing.T,
	env *trConformanceEnv,
	client *trRPCClient,
	id int32,
	movedDir pathalg.LocalDir,
	epData, readmeData []byte,
) {
	t.Helper()
	// Wait briefly if BT worker is still finalizing teardown right after torrent-stop.
	callRetryActiveWorker(t, client, "torrent-rename-path", map[string]any{
		"ids":  []any{id},
		"path": "arr-live-pack/disc1/ep01.bin",
		"name": "episode01.bin",
	})
	_, _ = client.callSuccess("torrent-rename-path", map[string]any{
		"ids":  []any{id},
		"path": "arr-live-pack/disc1",
		"name": "season01",
	})
	_, _ = client.callSuccess("torrent-rename-path", map[string]any{
		"ids":  []any{id},
		"path": "arr-live-pack",
		"name": "arr-renamed",
	})

	got, _ := mustTRTorrentGetOne(t, client, []any{id}, []string{"id", "files"})
	wantFiles := []string{"arr-renamed/season01/episode01.bin", "arr-renamed/extras/readme.bin"}
	gotFiles := make([]string, len(got.Files))
	for i, f := range got.Files {
		gotFiles[i] = f.Name
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("files after rename = %v, want %v", gotFiles, wantFiles)
	}
	assertScopedFileSHA256(t, env.sfs, movedDir, wantFiles[0], sha256Hex(epData))
	assertScopedFileSHA256(t, env.sfs, movedDir, wantFiles[1], sha256Hex(readmeData))
	assertScopedFileNotFound(t, env.sfs, movedDir, "arr-live-pack/disc1/ep01.bin")
	assertScopedFileNotFound(t, env.sfs, movedDir, "arr-live-pack/extras/readme.bin")
}

func assertVerifyNoMoveAndDeleteDisk(
	t *testing.T,
	env *trConformanceEnv,
	client *trRPCClient,
	id int32,
	movedDir pathalg.LocalDir,
	epData, readmeData []byte,
) {
	t.Helper()
	// torrent-verify (Recheck) verifies pieces on disk against moved+renamed files.
	_, _ = client.callSuccess("torrent-verify", map[string]any{"ids": []any{id}})
	verified, _ := waitTRTorrentMatch(t, client, []any{id}, []string{"id", "status", "isFinished", "percentDone", "error"}, testPollTimeout, func(item trTorrentDTO) bool {
		return item.Status == 0 && item.IsFinished && item.PercentDone == 1.0 && item.Error == 0
	})
	if verified.Error != 0 || !verified.IsFinished {
		t.Fatalf("torrent-verify result = %+v", verified)
	}

	// torrent-set-location with move=false updates downloadDir without moving disk files.
	metaOnlyDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "meta-only"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(meta-only): %v", err)
	}
	if err := env.sfs.EnsureRoot(metaOnlyDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(meta-only): %v", err)
	}
	_, _ = client.callSuccess("torrent-set-location", map[string]any{
		"ids":      []any{id},
		"location": metaOnlyDir.Raw(),
		"move":     false,
	})
	got, _ := mustTRTorrentGetOne(t, client, []any{id}, []string{"id", "downloadDir"})
	if got.DownloadDir != metaOnlyDir.Raw() {
		t.Fatalf("downloadDir after move=false = %q, want %q", got.DownloadDir, metaOnlyDir.Raw())
	}
	epRenamed := "arr-renamed/season01/episode01.bin"
	readmeRenamed := "arr-renamed/extras/readme.bin"
	assertScopedFileSHA256(t, env.sfs, movedDir, epRenamed, sha256Hex(epData))
	assertScopedFileSHA256(t, env.sfs, movedDir, readmeRenamed, sha256Hex(readmeData))
	assertScopedFileNotFound(t, env.sfs, metaOnlyDir, epRenamed)

	// Point location back to movedDir (move=false), then torrent-remove with delete-local-data=true.
	_, _ = client.callSuccess("torrent-set-location", map[string]any{
		"ids":      []any{id},
		"location": movedDir.Raw(),
		"move":     false,
	})
	_, _ = client.callSuccess("torrent-remove", map[string]any{
		"ids":               []any{id},
		"delete-local-data": true,
	})

	remaining, _ := mustTRTorrentGetList(t, client, nil, []string{"id"})
	if len(remaining) != 0 {
		t.Fatalf("torrents after remove = %+v, want empty", remaining)
	}
	waitScopedFileNotFound(t, env.sfs, movedDir, epRenamed, testPollTimeout)
	waitScopedFileNotFound(t, env.sfs, movedDir, readmeRenamed, testPollTimeout)
}

func callRetryActiveWorker(t *testing.T, client *trRPCClient, method string, args map[string]any) {
	t.Helper()
	deadline := time.Now().Add(testPollTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	for {
		env, raw := client.call(method, args)
		if env.Result == "success" {
			return
		}
		if !strings.Contains(env.Result, "active worker") || time.Now().After(deadline) {
			t.Fatalf("%s result = %q (raw=%s), want success", method, env.Result, string(raw))
		}
		<-ticker.C
	}
}

func mustTRTorrentGetList(t *testing.T, client *trRPCClient, ids any, fields []string) ([]trTorrentDTO, []byte) {
	t.Helper()
	req := map[string]any{"fields": fields}
	if ids != nil {
		req["ids"] = ids
	}
	args, raw := client.callSuccess("torrent-get", req)
	return decodeField[[]trTorrentDTO](t, args, "torrents"), raw
}

func mustTRTorrentGetOne(t *testing.T, client *trRPCClient, ids any, fields []string) (trTorrentDTO, []byte) {
	t.Helper()
	list, raw := mustTRTorrentGetList(t, client, ids, fields)
	if len(list) != 1 {
		t.Fatalf("torrent-get returned %d items, want 1 (raw=%s)", len(list), string(raw))
	}
	return list[0], raw
}

func waitTRTorrentMatch(
	t *testing.T,
	client *trRPCClient,
	ids any,
	fields []string,
	timeout time.Duration,
	pred func(trTorrentDTO) bool,
) (trTorrentDTO, []byte) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	var last trTorrentDTO
	var lastRaw []byte
	for {
		last, lastRaw = mustTRTorrentGetOne(t, client, ids, fields)
		if pred(last) {
			return last, lastRaw
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for torrent condition; last=%s", string(lastRaw))
		}
		<-ticker.C
	}
}

func assertScopedFileSHA256(t *testing.T, sfs *osfs.ScopedFS, dir pathalg.LocalDir, rel, wantHash string) {
	t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(rel, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", rel, err)
	}
	var data []byte
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	}); err != nil {
		t.Fatalf("ReadFile(%s/%s): %v", dir.Raw(), rel, err)
	}
	if got := sha256Hex(data); got != wantHash {
		t.Fatalf("SHA256(%s/%s) = %s, want %s", dir.Raw(), rel, got, wantHash)
	}
}

func assertScopedFileNotFound(t *testing.T, sfs *osfs.ScopedFS, dir pathalg.LocalDir, rel string) {
	t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(rel, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", rel, err)
	}
	err = sfs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(dest)
		return lErr
	})
	if !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("Lstat(%s/%s) err = %v, want ports.ErrNotFound", dir.Raw(), rel, err)
	}
}

func waitScopedFileNotFound(t *testing.T, sfs *osfs.ScopedFS, dir pathalg.LocalDir, rel string, timeout time.Duration) {
	t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(rel, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", rel, err)
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	for {
		lErr := sfs.WithRoot(dir, func(root ports.RootHandle) error {
			_, sErr := root.Lstat(dest)
			return sErr
		})
		if errors.Is(lErr, ports.ErrNotFound) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s/%s deletion; last err=%v", dir.Raw(), rel, lErr)
		}
		<-ticker.C
	}
}

type trPasskeyTracker struct {
	srv          *httptest.Server
	pathPasskey  string
	queryPasskey string
	mu           sync.Mutex
	interval     int
	complete     int
	incomplete   int
	peers        map[[20]byte]map[string]btPeerAddr
	records      []btAnnounceRecord
	notify       chan struct{}
}

func newTRPasskeyTracker(t *testing.T, pathPasskey, queryPasskey string, interval int) *trPasskeyTracker {
	t.Helper()
	tr := &trPasskeyTracker{
		pathPasskey:  pathPasskey,
		queryPasskey: queryPasskey,
		interval:     interval,
		complete:     1,
		incomplete:   1,
		peers:        make(map[[20]byte]map[string]btPeerAddr),
		notify:       make(chan struct{}, 64),
	}
	tr.srv = httptest.NewServer(http.HandlerFunc(tr.handleAnnounce))
	return tr
}

func (tr *trPasskeyTracker) url() string {
	return fmt.Sprintf("%s/announce/%s?passkey=%s", tr.srv.URL, tr.pathPasskey, tr.queryPasskey)
}

func (tr *trPasskeyTracker) close() {
	if tr != nil && tr.srv != nil {
		tr.srv.Close()
	}
}

func (tr *trPasskeyTracker) setCounts(complete, incomplete int) {
	tr.mu.Lock()
	tr.complete = complete
	tr.incomplete = incomplete
	tr.mu.Unlock()
}

func (tr *trPasskeyTracker) clientAnnounceCount(prefix string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	count := 0
	for _, rec := range tr.records {
		if strings.HasPrefix(rec.peerID, prefix) {
			count++
		}
	}
	return count
}

func (tr *trPasskeyTracker) waitClientAnnounceCount(t *testing.T, timeout time.Duration, prefix string, want int) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if got := tr.clientAnnounceCount(prefix); got >= want {
			return
		}
		select {
		case <-tr.notify:
		case <-timer.C:
			t.Fatalf("timed out waiting for %d announces from %q (got %d)", want, prefix, tr.clientAnnounceCount(prefix))
		}
	}
}

func (tr *trPasskeyTracker) waitAnnounce(t *testing.T, timeout time.Duration, pred func(btAnnounceRecord) bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		tr.mu.Lock()
		recs := slices.Clone(tr.records)
		tr.mu.Unlock()
		for _, rec := range recs {
			if pred(rec) {
				return
			}
		}
		select {
		case <-tr.notify:
		case <-timer.C:
			t.Fatalf("timed out waiting for tracker announce; records=%+v", recs)
		}
	}
}

func (tr *trPasskeyTracker) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawIH := q.Get("info_hash")
	if len(rawIH) != 20 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var ih [20]byte
	copy(ih[:], rawIH)
	peerID := q.Get("peer_id")
	event := q.Get("event")
	port, _ := strconv.Atoi(q.Get("port"))

	compact, interval, complete, incomplete := tr.recordPeerAndBuildCompact(ih, peerID, event, port)
	select {
	case tr.notify <- struct{}{}:
	default:
	}

	var buf bytes.Buffer
	if err := encodeBencode(&buf, map[string]any{
		"interval":   interval,
		"complete":   complete,
		"incomplete": incomplete,
		"peers":      compact,
	}); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write(buf.Bytes())
}

func (tr *trPasskeyTracker) recordPeerAndBuildCompact(
	ih [20]byte,
	peerID, event string,
	port int,
) (compact []byte, interval, complete, incomplete int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.records = append(tr.records, btAnnounceRecord{peerID: peerID, event: event, port: port})
	swarm, ok := tr.peers[ih]
	if !ok {
		swarm = make(map[string]btPeerAddr)
		tr.peers[ih] = swarm
	}
	if event == "stopped" {
		delete(swarm, peerID)
	} else if port > 0 && port <= 65535 {
		swarm[peerID] = btPeerAddr{ip: net.IPv4(127, 0, 0, 1).To4(), port: uint16(port)}
	}
	for pid, pe := range swarm {
		if pid == peerID {
			continue
		}
		var entry [6]byte
		copy(entry[:4], pe.ip.To4())
		binary.BigEndian.PutUint16(entry[4:6], pe.port)
		compact = append(compact, entry[:]...)
	}
	return compact, tr.interval, tr.complete, tr.incomplete
}

func startTRLoopbackSeeder(
	t *testing.T,
	sfs *osfs.ScopedFS,
	seedDir pathalg.LocalDir,
	built builtConformanceTorrent,
	tracker *trPasskeyTracker,
) func() {
	t.Helper()
	seederEng, err := bt.NewEngine(bt.Config{
		FS:                      sfs,
		Clock:                   sys.NewRealClock(),
		ListenHost:              "127.0.0.1",
		ListenPort:              0,
		EnableDHT:               false,
		EnablePEX:               false,
		EnableLPD:               false,
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
		PeerIDPrefix:            defaultSeederPeerPrefix,
	})
	if err != nil {
		t.Fatalf("bt.NewEngine(seeder): %v", err)
	}
	now := time.Now().UTC()
	seedTask := &task.Task{
		ID:              task.TaskID(9101),
		Protocol:        task.ProtocolBitTorrent,
		State:           task.StateSeeding,
		FinalizingPhase: task.FinalizingPhaseNone,
		Name:            built.meta.Name,
		InfoHash:        algebraic.Some(built.meta.InfoHash),
		MetaBlob:        built.metaBlob,
		TargetDir:       seedDir,
		Files:           built.files,
		CreatedAt:       now,
		UpdatedAt:       now,
		CompletedAt:     algebraic.Some(now),
	}
	opts, err := option.Resolve(
		option.TaskOptions{SeedRatio: algebraic.Some(100.0)},
		option.CategoryOptions{},
		option.DomainOptions{},
		option.DefaultGlobalOptions(),
	)
	if err != nil {
		_ = seederEng.Close()
		t.Fatalf("option.Resolve(seeder): %v", err)
	}
	sess, err := seederEng.Start(context.Background(), seedTask, opts, noopBTSessionCallbacks{})
	if err != nil {
		_ = seederEng.Close()
		t.Fatalf("seederEng.Start: %v", err)
	}
	tracker.waitAnnounce(t, testPollTimeout, func(rec btAnnounceRecord) bool {
		return strings.HasPrefix(rec.peerID, defaultSeederPeerPrefix) && rec.port > 0
	})
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sess.Cancel(ctx)
		_ = seederEng.CloseContext(ctx)
	}
}
