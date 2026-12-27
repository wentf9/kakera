package qbittorrent

import (
	jsonv2 "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func doAuthedReq(h http.Handler, sid, method, path string, form url.Values) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if sid != "" {
		req.AddCookie(&http.Cookie{Name: "SID", Value: sid})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAppEndpoints_VersionBuildInfoSavePathAndAuthGuard(t *testing.T) {
	defer goleak.VerifyNone(t)

	dlRate, _ := option.NewByteRate(2_000_000)
	upRate, _ := option.NewByteRate(500_000)
	st90m, _ := option.SeedTimeDuration(algebraic.FromStdDuration(90 * time.Minute))
	opts := option.DefaultGlobalOptions()
	opts.MaxOverallDownloadLimit = dlRate
	opts.MaxOverallUploadLimit = upRate
	opts.MaxConcurrentDownloads = 8
	opts.SeedRatio = 2.5
	opts.SeedTime = st90m

	fb := &fakeQBBackend{
		globalSnap: engine.GlobalRuntimeSnapshot{
			Options:          opts,
			DefaultTargetDir: mustQBDir(t, "/downloads/media"),
			DefaultTempDir:   algebraic.Some(mustQBDir(t, "/downloads/incomplete")),
		},
		globalInit: true,
	}
	h, err := newHandlerWithBackend(Config{
		GlobalConfig: fb,
		PathPrefix:   DefaultPathPrefix,
		Credentials:  compat.Credentials{Username: "admin", Password: secret.New("secret")},
		BuildVersion: "2.1.0-test",
		BTRuntimeInfoFunc: func() compat.BTRuntimeInfo {
			return compat.BTRuntimeInfo{ListenPort: 51413, EnableDHT: true, EnablePEX: true, EnableLPD: false}
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// All 13 endpoints enforce SID authentication (403 without cookie).
	endpoints := []struct{ method, path string }{
		{http.MethodGet, "/api/v2/app/version"},
		{http.MethodGet, "/api/v2/app/webapiVersion"},
		{http.MethodGet, "/api/v2/app/buildInfo"},
		{http.MethodGet, "/api/v2/app/defaultSavePath"},
		{http.MethodGet, "/api/v2/app/preferences"},
		{http.MethodPost, "/api/v2/app/setPreferences"},
		{http.MethodGet, "/api/v2/transfer/info"},
		{http.MethodGet, "/api/v2/transfer/speedLimitsMode"},
		{http.MethodPost, "/api/v2/transfer/toggleSpeedLimitsMode"},
		{http.MethodGet, "/api/v2/transfer/downloadLimit"},
		{http.MethodPost, "/api/v2/transfer/setDownloadLimit"},
		{http.MethodGet, "/api/v2/transfer/uploadLimit"},
		{http.MethodPost, "/api/v2/transfer/setUploadLimit"},
	}
	for _, ep := range endpoints {
		if rec := doAuthedReq(h, "", ep.method, ep.path, nil); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s without SID = %d, want 403", ep.method, ep.path, rec.Code)
		}
	}

	loginRec := doLogin(h, "127.0.0.1:4000", "admin", "secret")
	sid := findCookie(loginRec, "SID").Value

	if rec := doAuthedReq(h, sid, http.MethodGet, "/api/v2/app/version", nil); rec.Code != http.StatusOK || rec.Body.String() != "v4.6.7" {
		t.Fatalf("app/version = (%d, %q)", rec.Code, rec.Body.String())
	}
	if rec := doAuthedReq(h, sid, http.MethodGet, "/api/v2/app/webapiVersion", nil); rec.Code != http.StatusOK || rec.Body.String() != "2.9.3" {
		t.Fatalf("app/webapiVersion = (%d, %q)", rec.Code, rec.Body.String())
	}
	if rec := doAuthedReq(h, sid, http.MethodGet, "/api/v2/app/defaultSavePath", nil); rec.Code != http.StatusOK || rec.Body.String() != "/downloads/media" {
		t.Fatalf("app/defaultSavePath = (%d, %q)", rec.Code, rec.Body.String())
	}

	// buildInfo JSON: exact 2 keys only (kakera_version, bitness: 64) with zero spoofed qt/libtorrent/boost/openssl/zlib.
	biRec := doAuthedReq(h, sid, http.MethodGet, "/api/v2/app/buildInfo", nil)
	var biRaw map[string]any
	if biRec.Code != http.StatusOK || jsonv2.Unmarshal(biRec.Body.Bytes(), &biRaw) != nil {
		t.Fatalf("app/buildInfo = (%d, %q)", biRec.Code, biRec.Body.String())
	}
	if len(biRaw) != 2 || biRaw["kakera_version"] != "2.1.0-test" || biRaw["bitness"] != float64(64) {
		t.Fatalf("buildInfo must contain exact 2 keys (kakera_version, bitness=64), got %+v", biRaw)
	}
	for _, spoofed := range []string{"qt", "libtorrent", "boost", "openssl", "zlib"} {
		if _, exists := biRaw[spoofed]; exists {
			t.Fatalf("buildInfo must not spoof %q: %+v", spoofed, biRaw)
		}
	}

	// preferences JSON projection (AutoTMMEnabled must be false).
	prefRec := doAuthedReq(h, sid, http.MethodGet, "/api/v2/app/preferences", nil)
	var pref preferencesDTO
	if prefRec.Code != http.StatusOK || jsonv2.Unmarshal(prefRec.Body.Bytes(), &pref) != nil {
		t.Fatalf("app/preferences = (%d, %q)", prefRec.Code, prefRec.Body.String())
	}
	if pref.SavePath != "/downloads/media" || !pref.TempPathEnabled || pref.TempPath != "/downloads/incomplete" ||
		pref.DLLimit != 2_000_000 || pref.UPLimit != 500_000 ||
		pref.MaxActiveDownloads != 8 || pref.MaxActiveTorrents != 8 || pref.MaxActiveUploads != 8 ||
		!pref.QueueingEnabled || !pref.MaxRatioEnabled || pref.MaxRatio != 2.5 ||
		!pref.MaxSeedingTimeEnabled || pref.MaxSeedingTime != 90 || pref.MaxRatioAct != 0 ||
		!pref.DHT || !pref.PEX || pref.LSD || pref.ListenPort != 51413 ||
		pref.AutoTMMEnabled || pref.TorrentContentLayout != "Original" || !pref.CreateSubfolderEnabled || pref.StartPausedEnabled {
		t.Fatalf("unexpected preferences: %+v", pref)
	}

	// Authenticated setPreferences propagates callerAuthenticated=true to GlobalConfigBridge.
	if rec := doAuthedReq(h, sid, http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {`{"dl_limit":123456}`}}); rec.Code != http.StatusOK {
		t.Fatalf("authed setPreferences = (%d, %q)", rec.Code, rec.Body.String())
	}
	if !fb.lastPatchAuthed {
		t.Fatal("authenticated setPreferences must pass callerAuthenticated=true to GlobalConfigBridge")
	}
}

func TestAppSetPreferences_RoundtripAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := &fakeQBBackend{}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix, GlobalConfig: fb}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Update global options in no-auth mode (callerAuthenticated=false) and verify roundtrip.
	patchJSON := `{"save_path":"/data/torrents","temp_path":"/data/tmp","dl_limit":1048576,"up_limit":262144,` +
		`"max_active_downloads":12,"max_ratio_enabled":true,"max_ratio":1.75,` +
		`"max_seeding_time_enabled":true,"max_seeding_time":120,"ignored_ui_key":true}`
	rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {patchJSON}})
	if rec.Code != http.StatusOK || fb.lastPatchAuthed {
		t.Fatalf("setPreferences valid = (%d, authed=%v, %q)", rec.Code, fb.lastPatchAuthed, rec.Body.String())
	}

	prefRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/app/preferences", nil)
	var pref preferencesDTO
	if err := jsonv2.Unmarshal(prefRec.Body.Bytes(), &pref); err != nil {
		t.Fatalf("unmarshal preferences: %v", err)
	}
	if pref.SavePath != "/data/torrents" || !pref.TempPathEnabled || pref.TempPath != "/data/tmp" ||
		pref.DLLimit != 1048576 || pref.UPLimit != 262144 ||
		pref.MaxActiveDownloads != 12 || !pref.MaxRatioEnabled || pref.MaxRatio != 1.75 || !pref.MaxSeedingTimeEnabled || pref.MaxSeedingTime != 120 {
		t.Fatalf("roundtrip preferences mismatch: %+v", pref)
	}

	// Disable temp_path, ratio & seeding time: temp_dir="" clears temp dir, seed_time="unlimited" truly clears SeedTime!
	disableJSON := `{"max_ratio_enabled":false,"max_ratio":5.0,"max_seeding_time_enabled":false,"max_seeding_time":60,"dl_limit":-1,"up_limit":0,"temp_path_enabled":false,"temp_path":"/ignored"}`
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {disableJSON}}); rec.Code != http.StatusOK {
		t.Fatalf("setPreferences disable limits = (%d, %q)", rec.Code, rec.Body.String())
	}
	if rawTemp, ok := fb.lastPatch.Get("storage.temp_dir"); !ok || string(rawTemp) != `""` {
		t.Fatalf("temp_path_enabled=false must patch storage.temp_dir=\"\", got (%q, %v)", string(rawTemp), ok)
	}
	if rawST, ok := fb.lastPatch.Get("download.seed_time"); !ok || string(rawST) != `"unlimited"` {
		t.Fatalf("max_seeding_time_enabled=false must patch download.seed_time=\"unlimited\", got (%q, %v)", string(rawST), ok)
	}
	prefRec = doAuthedReq(h, "", http.MethodGet, "/api/v2/app/preferences", nil)
	_ = jsonv2.Unmarshal(prefRec.Body.Bytes(), &pref)
	if pref.TempPathEnabled || pref.TempPath != "" || pref.MaxRatioEnabled || pref.MaxRatio != -1 ||
		pref.MaxSeedingTimeEnabled || pref.MaxSeedingTime != -1 || pref.DLLimit != 0 || pref.UPLimit != 0 {
		t.Fatalf("disabled limits projection mismatch: %+v", pref)
	}

	// Invalid payloads -> 400 Bad Request (including max_active_downloads > MaxConcurrentDownloadsCap).
	for _, bad := range []string{
		"",
		"not-json",
		"null",
		"[]",
		`{"save_path":"   "}`,
		`{"max_active_downloads":0}`,
		`{"max_active_downloads":999999}`,
		`{"max_seeding_time":9223372036854775807}`,
	} {
		if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {bad}}); r.Code != http.StatusBadRequest {
			t.Errorf("setPreferences(%q) = %d, want 400", bad, r.Code)
		}
	}

	// Bridge errors map cleanly via MapEngineError; nil GlobalConfig fails closed with 503.
	fb.applyPatchErr = compat.ErrConfigForbidden
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {`{"dl_limit":100}`}}); r.Code != http.StatusForbidden {
		t.Fatalf("forbidden setPreferences = %d, want 403", r.Code)
	}
	fb.applyPatchErr = nil
	hNoBridge, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend(noBridge): %v", err)
	}
	if r := doAuthedReq(hNoBridge, "", http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {`{"dl_limit":100}`}}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil bridge setPreferences = %d, want 503", r.Code)
	}
	if r := doAuthedReq(hNoBridge, "", http.MethodPost, "/api/v2/transfer/setDownloadLimit", url.Values{"limit": {"100"}}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil bridge setDownloadLimit = %d, want 503", r.Code)
	}
}

func TestAppPreferences_SeedTimeContract(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := &fakeQBBackend{}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix, GlobalConfig: fb}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	var pref preferencesDTO

	// #77 guard: negative max_seeding_time or max_seeding_time=0 without max_seeding_time_enabled=true must NOT write "0s".
	for _, payload := range []string{`{"max_seeding_time":-1}`, `{"max_seeding_time_enabled":true,"max_seeding_time":-1}`, `{"max_seeding_time":0}`} {
		fb.lastPatch = compat.GlobalConfigPatch{}
		if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {payload}}); r.Code != http.StatusOK {
			t.Fatalf("setPreferences(%s) = %d, want 200", payload, r.Code)
		}
		if _, hasST := fb.lastPatch.Get("download.seed_time"); hasST {
			t.Fatalf("setPreferences(%s) unexpectedly patched download.seed_time", payload)
		}
	}
	// Explicit max_seeding_time_enabled=true + max_seeding_time=0 writes "0s" and projects as enabled=true, 0.
	fb.lastPatch = compat.GlobalConfigPatch{}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/app/setPreferences", url.Values{"json": {`{"max_seeding_time_enabled":true,"max_seeding_time":0}`}}); r.Code != http.StatusOK {
		t.Fatalf("setPreferences(enabled=true, 0) = %d", r.Code)
	}
	if rawST, ok := fb.lastPatch.Get("download.seed_time"); !ok || string(rawST) != `"0s"` {
		t.Fatalf("expected download.seed_time=\"0s\", got (%q, %v)", string(rawST), ok)
	}
	prefRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/app/preferences", nil)
	_ = jsonv2.Unmarshal(prefRec.Body.Bytes(), &pref)
	if !pref.MaxSeedingTimeEnabled || pref.MaxSeedingTime != 0 {
		t.Fatalf("SeedTime(0s) projection = (enabled=%v, min=%d), want (true, 0)", pref.MaxSeedingTimeEnabled, pref.MaxSeedingTime)
	}
	// Sub-minute positive SeedTime (30s) projects as enabled=true, min=1; Unlimited projects as enabled=false, -1.
	st30s, _ := option.SeedTimeDuration(algebraic.FromStdDuration(30 * time.Second))
	fb.globalSnap.Options.SeedTime = st30s
	prefRec = doAuthedReq(h, "", http.MethodGet, "/api/v2/app/preferences", nil)
	_ = jsonv2.Unmarshal(prefRec.Body.Bytes(), &pref)
	if !pref.MaxSeedingTimeEnabled || pref.MaxSeedingTime != 1 {
		t.Fatalf("SeedTime(30s) projection = (enabled=%v, min=%d), want (true, 1)", pref.MaxSeedingTimeEnabled, pref.MaxSeedingTime)
	}
	fb.globalSnap.Options.SeedTime = option.SeedTimeUnlimited()
	prefRec = doAuthedReq(h, "", http.MethodGet, "/api/v2/app/preferences", nil)
	_ = jsonv2.Unmarshal(prefRec.Body.Bytes(), &pref)
	if pref.MaxSeedingTimeEnabled || pref.MaxSeedingTime != -1 {
		t.Fatalf("SeedTimeUnlimited projection = (enabled=%v, min=%d), want (false, -1)", pref.MaxSeedingTimeEnabled, pref.MaxSeedingTime)
	}
}

func TestTransferEndpoints_EffectiveLimitsAndHonest501(t *testing.T) {
	defer goleak.VerifyNone(t)

	baseDL, _ := option.NewByteRate(2_000_000)
	baseUL, _ := option.NewByteRate(1_000_000)
	opts := option.DefaultGlobalOptions()
	opts.MaxOverallDownloadLimit = baseDL
	opts.MaxOverallUploadLimit = baseUL

	fb := &fakeQBBackend{
		globalSnap: engine.GlobalRuntimeSnapshot{Options: opts, DefaultTargetDir: mustQBDir(t, "/downloads")},
		globalInit: true,
		// Effective limits differ from persistent baseline (e.g. schedule active).
		globalStat: engine.GlobalStat{
			DownloadSpeed:          1500,
			UploadSpeed:            700,
			EffectiveDownloadLimit: 256_000,
			EffectiveUploadLimit:   64_000,
		},
		tasks: []*task.Task{
			{ID: 1, Protocol: task.ProtocolBitTorrent, State: task.StateActive, Progress: task.TaskProgress{CompletedLength: 1000, UploadedLength: 300}},
			{ID: 2, Protocol: task.ProtocolBitTorrent, State: task.StateSeeding, Progress: task.TaskProgress{CompletedLength: 2500, UploadedLength: 900}},
			{ID: 3, Protocol: task.ProtocolBitTorrent, State: task.StateRemoved, Progress: task.TaskProgress{CompletedLength: 9999, UploadedLength: 9999}},
			{ID: 4, Protocol: task.ProtocolHTTP, State: task.StateActive, Progress: task.TaskProgress{CompletedLength: 8888, UploadedLength: 0}},
		},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix, GlobalConfig: fb}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// speedLimitsMode always returns "0"; toggleSpeedLimitsMode returns honest 501 Not Implemented.
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/speedLimitsMode", nil); rec.Code != http.StatusOK || rec.Body.String() != "0" {
		t.Fatalf("speedLimitsMode = (%d, %q), want (200, 0)", rec.Code, rec.Body.String())
	}
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/transfer/toggleSpeedLimitsMode", nil); rec.Code != http.StatusNotImplemented {
		t.Fatalf("toggleSpeedLimitsMode = %d, want 501", rec.Code)
	}
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/speedLimitsMode", nil); rec.Code != http.StatusOK || rec.Body.String() != "0" {
		t.Fatalf("speedLimitsMode after 501 toggle = (%d, %q), want (200, 0)", rec.Code, rec.Body.String())
	}

	// transfer/downloadLimit, transfer/uploadLimit, transfer/info reflect Effective*Limit while app/preferences reports persistent baseline.
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/downloadLimit", nil); rec.Code != http.StatusOK || rec.Body.String() != "256000" {
		t.Fatalf("downloadLimit = (%d, %q), want (200, 256000)", rec.Code, rec.Body.String())
	}
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/uploadLimit", nil); rec.Code != http.StatusOK || rec.Body.String() != "64000" {
		t.Fatalf("uploadLimit = (%d, %q), want (200, 64000)", rec.Code, rec.Body.String())
	}
	infoRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/info", nil)
	var info transferInfoDTO
	if infoRec.Code != http.StatusOK || jsonv2.Unmarshal(infoRec.Body.Bytes(), &info) != nil {
		t.Fatalf("transfer/info = (%d, %q)", infoRec.Code, infoRec.Body.String())
	}
	if info.ConnectionStatus != "connected" || info.DLInfoSpeed != 1500 || info.UPInfoSpeed != 700 ||
		info.DLInfoData != 3500 || info.UPInfoData != 1200 || info.DLRateLimit != 256_000 || info.UPRateLimit != 64_000 {
		t.Fatalf("unexpected transfer/info: %+v", info)
	}
	prefRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/app/preferences", nil)
	var pref preferencesDTO
	_ = jsonv2.Unmarshal(prefRec.Body.Bytes(), &pref)
	if pref.DLLimit != 2_000_000 || pref.UPLimit != 1_000_000 {
		t.Fatalf("app/preferences must report persistent baseline (2000000/1000000), got (%d/%d)", pref.DLLimit, pref.UPLimit)
	}

	// setDownloadLimit / setUploadLimit patch via GlobalConfigBridge; negative clamps to 0; non-numeric -> 400.
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/transfer/setDownloadLimit", url.Values{"limit": {"524288"}}); rec.Code != http.StatusOK {
		t.Fatalf("setDownloadLimit = (%d, %q)", rec.Code, rec.Body.String())
	}
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/downloadLimit", nil); rec.Code != http.StatusOK || rec.Body.String() != "524288" {
		t.Fatalf("downloadLimit = (%d, %q), want (200, 524288)", rec.Code, rec.Body.String())
	}
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/transfer/setUploadLimit", url.Values{"limit": {"131072"}}); rec.Code != http.StatusOK {
		t.Fatalf("setUploadLimit = (%d, %q)", rec.Code, rec.Body.String())
	}
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/transfer/setDownloadLimit", url.Values{"limit": {"-1"}}); rec.Code != http.StatusOK {
		t.Fatalf("setDownloadLimit(-1) = %d, want 200", rec.Code)
	}
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/downloadLimit", nil); rec.Body.String() != "0" {
		t.Fatalf("downloadLimit after -1 = %q, want 0", rec.Body.String())
	}
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/transfer/setUploadLimit", url.Values{"limit": {"abc"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("setUploadLimit(abc) = %d, want 400", rec.Code)
	}

	// Backend errors propagate with mapped HTTP status.
	fb.statErr = engine.ErrEngineClosed
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/info", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("transfer/info closed engine = %d, want 503", rec.Code)
	}
	fb.statErr = nil
	fb.searchErr = engine.ErrEngineClosed
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/transfer/info", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("transfer/info closed search = %d, want 503", rec.Code)
	}
}
