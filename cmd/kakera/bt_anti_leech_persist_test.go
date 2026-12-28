package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

func mustOpenTestBTStore(t *testing.T, ctx context.Context) (*osfs.ScopedFS, pathalg.LocalDir, *sqlite.Store) {
	t.Helper()
	sfs := osfs.NewScopedFS()
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	dbName, err := pathalg.LocalRootedDestFromComponentsFor(sfs.LocalPathFlavor(), "state.db")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	st, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: dir, DBName: dbName})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	return sfs, dir, st
}

func TestBTAntiLeechBanStoreAdapter_FailClosedAndSQLiteRoundTrip(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	assertInvalidBanStoreAdapters(t, ctx)

	_, _, st := mustOpenTestBTStore(t, ctx)
	rawAdapter := newBTAntiLeechBanStoreAdapter(st)
	if rawAdapter == nil {
		t.Fatal("newBTAntiLeechBanStoreAdapter(open store) = nil, want adapter")
	}
	adapter := rawAdapter.(*btAntiLeechBanStoreAdapter)
	if !adapter.IsValid() {
		t.Fatal("open adapter IsValid() = false, want true")
	}

	base := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	active := bt.AntiLeechBanEntry{
		Prefix:        "203.0.113.10/32",
		Source:        bt.BanSourceManual,
		Reason:        bt.BanReasonManual,
		Rule:          "manual-rule",
		PeerID:        "-XL0012-abc",
		ClientName:    "XunLei",
		InfoHash:      strings.Repeat("ab", 20),
		UploadedBytes: 4096,
		BannedAt:      base,
		ExpiresAt:     base.Add(2 * time.Hour),
	}
	expired := bt.AntiLeechBanEntry{
		Prefix:    "2001:db8::/64",
		Source:    bt.BanSourceAuto,
		Reason:    bt.BanReasonPeerID,
		Rule:      "builtin:xunlei",
		BannedAt:  base.Add(-2 * time.Hour),
		ExpiresAt: base.Add(-time.Minute),
	}

	if _, err := adapter.ApplyBanBatch(ctx, bt.AntiLeechBanBatch{
		Upserts: []bt.AntiLeechBanEntry{active, expired},
	}); err != nil {
		t.Fatalf("ApplyBanBatch(upserts): %v", err)
	}
	got, err := adapter.ListActiveBans(ctx, base, 16)
	if err != nil || len(got) != 1 || got[0] != active {
		t.Fatalf("ListActiveBans = (%+v, %v), want [%+v]", got, err, active)
	}
	purged, err := adapter.ApplyBanBatch(ctx, bt.AntiLeechBanBatch{
		PurgeBefore: base,
		Deletes:     []string{active.Prefix},
	})
	if err != nil || purged != 1 {
		t.Fatalf("ApplyBanBatch(purge+delete) = (%d, %v), want (1, nil)", purged, err)
	}
	got, err = adapter.ListActiveBans(ctx, base.Add(-10*time.Hour), 16)
	if err != nil || len(got) != 0 {
		t.Fatalf("ListActiveBans after delete = (%+v, %v), want empty", got, err)
	}

	if _, err := adapter.ApplyBanBatch(ctx, bt.AntiLeechBanBatch{Upserts: []bt.AntiLeechBanEntry{active}}); err != nil {
		t.Fatalf("ApplyBanBatch(re-upsert): %v", err)
	}
	if _, err := adapter.ApplyBanBatch(ctx, bt.AntiLeechBanBatch{ClearAll: true}); err != nil {
		t.Fatalf("ApplyBanBatch(clearAll): %v", err)
	}
	if got, err := adapter.ListActiveBans(ctx, base, 16); err != nil || len(got) != 0 {
		t.Fatalf("ListActiveBans after ClearAll = (%+v, %v), want empty", got, err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}
	if adapter.IsValid() || newBTAntiLeechBanStoreAdapter(st) != nil {
		t.Fatal("closed sqlite store must fail closed")
	}
	if _, err := adapter.ListActiveBans(ctx, base, 16); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("closed ListActiveBans err = %v, want ErrStoreClosed", err)
	}
	if _, err := adapter.ApplyBanBatch(ctx, bt.AntiLeechBanBatch{ClearAll: true}); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("closed ApplyBanBatch err = %v, want ErrStoreClosed", err)
	}
}

func assertInvalidBanStoreAdapters(t *testing.T, ctx context.Context) {
	t.Helper()
	var zeroStore sqlite.Store
	if newBTAntiLeechBanStoreAdapter(nil) != nil || newBTAntiLeechBanStoreAdapter(&zeroStore) != nil {
		t.Fatal("newBTAntiLeechBanStoreAdapter must return untyped nil for nil/zero store")
	}
	var zeroAdapter btAntiLeechBanStoreAdapter
	if zeroAdapter.IsValid() {
		t.Fatal("zero btAntiLeechBanStoreAdapter must report IsValid() == false")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if _, err := zeroAdapter.ListActiveBans(canceledCtx, now, 10); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("zero ListActiveBans err = %v, want ErrStoreClosed", err)
	}
	if _, err := zeroAdapter.ApplyBanBatch(canceledCtx, bt.AntiLeechBanBatch{}); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("zero ApplyBanBatch err = %v, want ErrStoreClosed", err)
	}
}

func TestToggleableBTEngine_RefreshAntiLeechRules_DoesNotBlockCommitOrClose(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	t.Run("concurrent_disable_translates_detached_closed_to_illegal_state", func(t *testing.T) {
		runNonBlockingRefreshRaceCase(t, ctx, false)
	})
	t.Run("concurrent_close_preserves_engine_closed", func(t *testing.T) {
		runNonBlockingRefreshRaceCase(t, ctx, true)
	})
	t.Run("detached_disable_on_manual_ban_and_unban", func(t *testing.T) {
		assertDetachedDisableBanContextSemantics(t, ctx)
	})
}

func runNonBlockingRefreshRaceCase(t *testing.T, ctx context.Context, closeWrapper bool) {
	t.Helper()
	entered := make(chan struct{})
	closedCh := make(chan struct{})
	var closeOnce sync.Once
	var w *toggleableBTEngine

	fake := newFakeManagedBTEngine(bt.Config{})
	fake.onRefreshRules = func(context.Context) (bt.AntiLeechRuleRefreshResult, error) {
		if !w.mu.TryLock() {
			return bt.AntiLeechRuleRefreshResult{}, errors.New("w.mu was held across RefreshAntiLeechRules")
		}
		w.mu.Unlock()
		close(entered)
		<-closedCh
		return bt.AntiLeechRuleRefreshResult{}, bt.ErrEngineClosed
	}
	fake.onClose = func(context.Context) error {
		closeOnce.Do(func() { close(closedCh) })
		return nil
	}

	var err error
	w, err = newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(bt.Config) (managedBTEngine, error) {
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()

	refreshErrCh := make(chan error, 1)
	if err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		_ = n.Go(func(gCtx context.Context) error {
			_, rErr := w.RefreshAntiLeechRules(gCtx)
			refreshErrCh <- rErr
			return nil
		})
		waitSignal(t, entered, 2*time.Second, "RefreshAntiLeechRules entered")
		if closeWrapper {
			if cErr := w.CloseContext(runCtx); cErr != nil {
				return cErr
			}
		} else {
			if _, aErr := w.Apply(runCtx, newTestBTAppConfig(false)); aErr != nil {
				return aErr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("RunWait: %v", err)
	}

	gotErr := <-refreshErrCh
	wantErr := bt.ErrIllegalState
	if closeWrapper {
		wantErr = bt.ErrEngineClosed
	}
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("RefreshAntiLeechRules err = %v, want %v", gotErr, wantErr)
	}
}

func assertDetachedDisableBanContextSemantics(t *testing.T, ctx context.Context) {
	t.Helper()
	fake := newFakeManagedBTEngine(bt.Config{})
	w, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(bt.Config) (managedBTEngine, error) {
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()

	fake.onManualBan = func(context.Context, bt.ManualBanRequest) (bt.AntiLeechBanEntry, error) {
		return bt.AntiLeechBanEntry{}, bt.ErrEngineClosed
	}
	fake.onUnban = func(context.Context, string) (bool, error) {
		return false, bt.ErrEngineClosed
	}
	if _, err := w.ManualBanPeerContext(ctx, bt.ManualBanRequest{Prefix: "203.0.113.5"}); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("detached ManualBanPeerContext err = %v, want ErrIllegalState", err)
	}
	if removed, err := w.UnbanPeerContext(ctx, "203.0.113.5"); err != nil || removed {
		t.Fatalf("detached UnbanPeerContext = (%v, %v), want (false, nil)", removed, err)
	}
}

type testBTDaemonInstance struct {
	btWrap *toggleableBTEngine
	eng    *engine.Engine
	h      *api.Handler
}

func (d *testBTDaemonInstance) close(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := d.h.Shutdown(ctx); err != nil {
		t.Fatalf("handler.Shutdown: %v", err)
	}
	if err := d.eng.Close(ctx); err != nil {
		t.Fatalf("engine.Close: %v", err)
	}
	if err := d.btWrap.CloseContext(ctx); err != nil {
		t.Fatalf("btWrap.CloseContext: %v", err)
	}
}

func openTestBTDaemonInstance(
	t *testing.T,
	sfs *osfs.ScopedFS,
	dir pathalg.LocalDir,
	st *sqlite.Store,
	clk ports.Clock,
	appCfg *config.Config,
	httpClient *http.Client,
) *testBTDaemonInstance {
	t.Helper()
	base := bt.Config{
		FS:                      sfs,
		Clock:                   clk,
		PartSuffix:              ".part",
		ListenHost:              "127.0.0.1",
		NoDefaultPortForwarding: true,
		DisableUTP:              true,
		AntiLeechBanStore:       newBTAntiLeechBanStoreAdapter(st),
		AntiLeechHTTPClient:     httpClient,
	}
	btWrap, err := newToggleableBTEngine(base, appCfg)
	if err != nil {
		t.Fatalf("newToggleableBTEngine: %v", err)
	}
	eng, err := engine.New(engine.Config{
		Repo:             st,
		FS:               sfs,
		Clock:            clk,
		Entropy:          sys.NewCryptoEntropy(),
		DefaultTargetDir: dir,
		PartSuffix:       ".part",
		ExtraEngines:     []ports.ProtocolEngine{btWrap},
	})
	if err != nil {
		_ = btWrap.Close()
		t.Fatalf("engine.New: %v", err)
	}
	h, err := buildNativeAPIHandler(appCfg, eng, outboundDrivers{
		protocols: protocolEnginesBundle{btWrapper: btWrap},
	}, nil, nil, nil)
	if err != nil {
		_ = eng.Close(context.Background())
		_ = btWrap.Close()
		t.Fatalf("buildNativeAPIHandler: %v", err)
	}
	return &testBTDaemonInstance{btWrap: btWrap, eng: eng, h: h}
}

func mustNewPersistTestConfig() *config.Config {
	cfg := newTestBTAppConfig(true)
	cfg.API.Enabled = true
	cfg.API.EnableMetrics = true
	cfg.BT.AntiLeech.Enabled = true
	cfg.BT.AntiLeech.Mode = "ban"
	cfg.BT.AntiLeech.PersistBans = true
	cfg.BT.AntiLeech.BanTTL = algebraic.FromStdDuration(2 * time.Hour)
	return cfg
}

func mustGetBTBansResponse(t *testing.T, h http.Handler) api.BTAntiLeechBansResponse {
	t.Helper()
	rec := doBTAPIReq(h, http.MethodGet, "/kakera/api/v1/bt/bans", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/bt/bans = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	var resp api.BTAntiLeechBansResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal GET /kakera/api/v1/bt/bans: %v (%s)", err, rec.Body.String())
	}
	return resp
}

func TestBTAntiLeechEndToEnd_SQLiteRestartPersistence(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	sfs, dir, st := mustOpenTestBTStore(t, ctx)
	defer func() { _ = st.Close() }()
	clk := newFakeScheduleClock(time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC))
	appCfg := mustNewPersistTestConfig()

	d1 := openTestBTDaemonInstance(t, sfs, dir, st, clk, appCfg, nil)
	for _, body := range []string{
		`{"prefix":"203.0.113.10","ttl":"2h","reason":"keep-across-restart"}`,
		`{"prefix":"2001:db8::9","ttl":"10s","reason":"expire-during-downtime"}`,
		`{"prefix":"198.51.100.7","ttl":"2h","reason":"unban-after-restart"}`,
	} {
		if r := doBTAPIReq(d1.h, http.MethodPost, "/kakera/api/v1/bt/bans", body); r.Code != http.StatusOK {
			d1.close(t, ctx)
			t.Fatalf("POST /kakera/api/v1/bt/bans (%s) = (%d, %q)", body, r.Code, r.Body.String())
		}
	}
	if snap := mustGetBTBansResponse(t, d1.h); len(snap.Bans) != 3 {
		d1.close(t, ctx)
		t.Fatalf("boot 1 bans count = %d, want 3", len(snap.Bans))
	}
	d1.close(t, ctx)

	clk.Advance(30 * time.Second)
	d2 := openTestBTDaemonInstance(t, sfs, dir, st, clk, appCfg, nil)
	snap2 := mustGetBTBansResponse(t, d2.h)
	if len(snap2.Bans) != 2 {
		d2.close(t, ctx)
		t.Fatalf("boot 2 restored bans = %+v, want 2 active bans", snap2.Bans)
	}
	if metrics := doBTAPIReq(d2.h, http.MethodGet, "/metrics", "").Body.String(); !strings.Contains(metrics, "kakera_bt_anti_leech_active_bans 2") ||
		!strings.Contains(metrics, "kakera_bt_anti_leech_persist_errors_total 0") {
		d2.close(t, ctx)
		t.Fatalf("boot 2 /metrics mismatch:\n%s", metrics)
	}
	if r := doBTAPIReq(d2.h, http.MethodDelete, "/kakera/api/v1/bt/bans?prefix=198.51.100.7", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"removed":true`) {
		d2.close(t, ctx)
		t.Fatalf("boot 2 DELETE single = (%d, %q)", r.Code, r.Body.String())
	}
	d2.close(t, ctx)

	d3 := openTestBTDaemonInstance(t, sfs, dir, st, clk, appCfg, nil)
	snap3 := mustGetBTBansResponse(t, d3.h)
	if len(snap3.Bans) != 1 || snap3.Bans[0].Prefix != "203.0.113.10/32" || snap3.Bans[0].Rule != "keep-across-restart" {
		d3.close(t, ctx)
		t.Fatalf("boot 3 restored bans = %+v, want [203.0.113.10/32]", snap3.Bans)
	}
	if r := doBTAPIReq(d3.h, http.MethodDelete, "/kakera/api/v1/bt/bans?all=true", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"cleared":1`) {
		d3.close(t, ctx)
		t.Fatalf("boot 3 DELETE ?all=true = (%d, %q)", r.Code, r.Body.String())
	}
	d3.close(t, ctx)

	d4 := openTestBTDaemonInstance(t, sfs, dir, st, clk, appCfg, nil)
	defer d4.close(t, ctx)
	if snap4 := mustGetBTBansResponse(t, d4.h); len(snap4.Bans) != 0 {
		t.Fatalf("boot 4 bans = %+v, want empty", snap4.Bans)
	}
}

func TestBTAntiLeechEndToEnd_RuleSubscriptionHotReloadAndRefresh(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var feedMu sync.RWMutex
	jsonFeed := `{"version":1,"blocked_cidrs":["203.0.113.0/24"],"blocked_peer_ids":["-XX"],"blocked_client_names":["BadPeer"]}`
	textFeed := "# sample feed\ncidr: 198.51.100.0/24\npeer_id: -YY\nclient_name: LeechBot\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feedMu.RLock()
		j, txt := jsonFeed, textFeed
		feedMu.RUnlock()
		switch r.URL.Path {
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(j))
		case "/text":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(txt))
		case "/bad":
			http.Error(w, "upstream exploded", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sfs, dir, st := mustOpenTestBTStore(t, ctx)
	defer func() { _ = st.Close() }()
	appCfg := mustNewPersistTestConfig()
	d := openTestBTDaemonInstance(t, sfs, dir, st, sys.NewRealClock(), appCfg, srv.Client())
	defer d.close(t, ctx)

	emptyRefresh := doBTAPIReq(d.h, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", "")
	if emptyRefresh.Code != http.StatusOK || !strings.Contains(emptyRefresh.Body.String(), `"rule_subscriptions":[]`) {
		t.Fatalf("empty refresh = (%d, %q), want 200 empty array", emptyRefresh.Code, emptyRefresh.Body.String())
	}

	parsedBase, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	jsonURLWithCreds := (&url.URL{
		Scheme: parsedBase.Scheme,
		User:   url.UserPassword("subuser", "SubSecret99"),
		Host:   parsedBase.Host,
		Path:   "/json",
	}).String()
	textURL := srv.URL + "/text"
	badURL := srv.URL + "/bad"

	appCfg.BT.AntiLeech.RuleSubscribeURLs = []string{jsonURLWithCreds, textURL}
	if _, err := d.btWrap.Apply(ctx, appCfg); err != nil {
		t.Fatalf("Apply(rule_subscribe_urls): %v", err)
	}

	ref1 := mustRefreshBTRules(t, d.h)
	if ref1.SubscribedCIDRCount != 2 || ref1.SubscribedPeerIDCount != 2 || ref1.SubscribedClientNameCount != 2 || len(ref1.RuleSubscriptions) != 2 {
		t.Fatalf("refresh 1 = %+v, want 2/2/2 and 2 subs", ref1)
	}
	if strings.Contains(ref1.RuleSubscriptions[0].URL, "SubSecret99") {
		t.Fatalf("refresh 1 leaked URL credentials: %+v", ref1.RuleSubscriptions[0])
	}
	bans1 := mustGetBTBansResponse(t, d.h)
	if bans1.SubscribedCIDRCount != 2 || bans1.SubscribedPeerIDCount != 2 || bans1.SubscribedClientNameCount != 2 || len(bans1.RuleSubscriptions) != 2 {
		t.Fatalf("GET /bans after refresh 1 = %+v", bans1)
	}
	assertBTSubMetricsContain(t, d.h,
		"kakera_bt_anti_leech_subscribed_cidrs 2",
		"kakera_bt_anti_leech_subscribed_patterns 4",
		"kakera_bt_anti_leech_persist_errors_total 0",
	)

	feedMu.Lock()
	jsonFeed = `{"version":1,"blocked_cidrs":["203.0.113.0/24","192.0.2.0/24"],"blocked_peer_ids":[],"blocked_client_names":["BadPeer"]}`
	feedMu.Unlock()
	appCfg.BT.AntiLeech.RuleSubscribeURLs = []string{jsonURLWithCreds, textURL, badURL}
	if _, err := d.btWrap.Apply(ctx, appCfg); err != nil {
		t.Fatalf("Apply(add bad url): %v", err)
	}
	ref2 := mustRefreshBTRules(t, d.h)
	if ref2.SubscribedCIDRCount != 3 || ref2.SubscribedPeerIDCount != 1 || ref2.SubscribedClientNameCount != 2 || len(ref2.RuleSubscriptions) != 3 {
		t.Fatalf("refresh 2 = %+v, want 3/1/2 and 3 subs", ref2)
	}
	if ref2.RuleSubscriptions[2].LastError == "" {
		t.Fatalf("expected non-empty LastError for /bad feed: %+v", ref2.RuleSubscriptions[2])
	}
	assertBTSubMetricsContain(t, d.h,
		"kakera_bt_anti_leech_subscribed_cidrs 3",
		"kakera_bt_anti_leech_subscribed_patterns 3",
		`kakera_bt_anti_leech_rule_refreshes_total{result="ok"} `,
		`kakera_bt_anti_leech_rule_refreshes_total{result="error"} `,
	)
	if metrics := doBTAPIReq(d.h, http.MethodGet, "/metrics", "").Body.String(); strings.Contains(metrics, `kakera_bt_anti_leech_rule_refreshes_total{result="error"} 0`) {
		t.Fatalf("expected non-zero rule_refreshes_total error counter:\n%s", metrics)
	}

	appCfg.BT.AntiLeech.RuleSubscribeURLs = nil
	if _, err := d.btWrap.Apply(ctx, appCfg); err != nil {
		t.Fatalf("Apply(clear urls): %v", err)
	}
	bansCleared := mustGetBTBansResponse(t, d.h)
	if bansCleared.SubscribedCIDRCount != 0 || bansCleared.SubscribedPeerIDCount != 0 ||
		bansCleared.SubscribedClientNameCount != 0 || len(bansCleared.RuleSubscriptions) != 0 {
		t.Fatalf("GET /bans after clearing URLs = %+v, want all 0", bansCleared)
	}
	assertBTSubMetricsContain(t, d.h,
		"kakera_bt_anti_leech_subscribed_cidrs 0",
		"kakera_bt_anti_leech_subscribed_patterns 0",
	)
}

func mustRefreshBTRules(t *testing.T, h http.Handler) api.RefreshBTRulesResponse {
	t.Helper()
	rec := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /kakera/api/v1/bt/rules/refresh = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SubSecret99") {
		t.Fatalf("POST /kakera/api/v1/bt/rules/refresh leaked credentials in body: %s", rec.Body.String())
	}
	var resp api.RefreshBTRulesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal POST /kakera/api/v1/bt/rules/refresh: %v (%s)", err, rec.Body.String())
	}
	return resp
}

func assertBTSubMetricsContain(t *testing.T, h http.Handler, wants ...string) {
	t.Helper()
	body := doBTAPIReq(h, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q\nfull body:\n%s", want, body)
		}
	}
}
