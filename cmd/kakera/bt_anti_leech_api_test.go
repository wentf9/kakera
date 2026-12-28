package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestToggleableBTEngine_AntiLeechFourStatesAndRace(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	assertInvalidAntiLeechWrappers(t)

	fake := newFakeManagedBTEngine(bt.Config{})
	fake.antiLeechBans = bt.AntiLeechBanSnapshot{
		Enabled:            true,
		Mode:               bt.AntiLeechModeBan,
		StaticBlockedCount: 2,
		StallPausedCount:   1,
		Bans:               []bt.AntiLeechBanEntry{{Prefix: "203.0.113.10/32", Source: bt.BanSourceAuto, Reason: bt.BanReasonPeerID}},
	}
	fake.antiLeechMetrics = bt.AntiLeechMetrics{ActiveBans: 1, StaticBlockedCIDRs: 2}
	fake.unbanRemoved = true
	fake.clearBansCount = 3
	fake.refreshRulesRes = bt.AntiLeechRuleRefreshResult{
		SubscribedCIDRCount: 4,
		RuleSubscriptions:   []bt.AntiLeechRuleSubscriptionStatus{{URL: "https://rules.example/list.txt", CIDRCount: 4}},
	}

	w, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), func(bt.Config) (managedBTEngine, error) {
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	assertDisabledAntiLeechWrapper(t, w, "disabled")
	assertEnabledAntiLeechWrapper(t, ctx, w)
	assertDrainingAndRaceAntiLeechWrapper(t, ctx, w)
	assertClosedAntiLeechWrapper(t, ctx, w)
}

func assertInvalidAntiLeechWrappers(t *testing.T) {
	t.Helper()
	var nilW *toggleableBTEngine
	var zeroW toggleableBTEngine
	for _, tc := range []struct {
		name string
		w    *toggleableBTEngine
	}{
		{"nil", nilW},
		{"zero", &zeroW},
	} {
		if _, ok, err := tc.w.AntiLeechBans(); ok || !errors.Is(err, bt.ErrInvalidEngine) {
			t.Fatalf("%s AntiLeechBans = (%v, %v), want false + ErrInvalidEngine", tc.name, ok, err)
		}
		if _, err := tc.w.ManualBanPeer(bt.ManualBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, bt.ErrInvalidEngine) {
			t.Fatalf("%s ManualBanPeer err = %v, want ErrInvalidEngine", tc.name, err)
		}
		if _, err := tc.w.UnbanPeer("203.0.113.1"); !errors.Is(err, bt.ErrInvalidEngine) {
			t.Fatalf("%s UnbanPeer err = %v, want ErrInvalidEngine", tc.name, err)
		}
		if _, err := tc.w.ClearAntiLeechBans(); !errors.Is(err, bt.ErrInvalidEngine) {
			t.Fatalf("%s ClearAntiLeechBans err = %v, want ErrInvalidEngine", tc.name, err)
		}
		if _, err := tc.w.RefreshAntiLeechRules(context.Background()); !errors.Is(err, bt.ErrInvalidEngine) {
			t.Fatalf("%s RefreshAntiLeechRules err = %v, want ErrInvalidEngine", tc.name, err)
		}
		if m := tc.w.AntiLeechMetrics(); m != (bt.AntiLeechMetrics{}) {
			t.Fatalf("%s AntiLeechMetrics = %+v, want zero", tc.name, m)
		}
	}
}

func assertEnabledAntiLeechWrapper(t *testing.T, ctx context.Context, w *toggleableBTEngine) {
	t.Helper()
	if _, err := w.Apply(ctx, newTestBTAppConfig(true)); err != nil {
		t.Fatalf("enable Apply: %v", err)
	}
	snap, btEn, err := w.AntiLeechBans()
	if err != nil || !btEn || !snap.Enabled || len(snap.Bans) != 1 || snap.StallPausedCount != 1 {
		t.Fatalf("enabled AntiLeechBans = (%+v, %v, %v)", snap, btEn, err)
	}
	if m := w.AntiLeechMetrics(); m.ActiveBans != 1 || m.StaticBlockedCIDRs != 2 {
		t.Fatalf("enabled AntiLeechMetrics = %+v", m)
	}
	if _, err := w.ManualBanPeer(bt.ManualBanRequest{Prefix: "203.0.113.5"}); err != nil {
		t.Fatalf("enabled ManualBanPeer: %v", err)
	}
	if removed, err := w.UnbanPeer("203.0.113.5"); err != nil || !removed {
		t.Fatalf("enabled UnbanPeer = (%v, %v), want (true, nil)", removed, err)
	}
	if cleared, err := w.ClearAntiLeechBans(); err != nil || cleared != 3 {
		t.Fatalf("enabled ClearAntiLeechBans = (%d, %v), want (3, nil)", cleared, err)
	}
	if res, err := w.RefreshAntiLeechRules(ctx); err != nil || res.SubscribedCIDRCount != 4 || len(res.RuleSubscriptions) != 1 {
		t.Fatalf("enabled RefreshAntiLeechRules = (%+v, %v), want 4 CIDRs", res, err)
	}
}

func assertDrainingAndRaceAntiLeechWrapper(t *testing.T, ctx context.Context, w *toggleableBTEngine) {
	t.Helper()
	tk, eff := mustNewTestBTMagnetTask(t, 41)
	sess, err := w.Start(ctx, tk, eff, nopBTSessionCallbacks{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := w.Apply(ctx, newTestBTAppConfig(false)); err != nil {
		t.Fatalf("draining disable Apply: %v", err)
	}
	assertDisabledAntiLeechWrapper(t, w, "draining")
	if err := sess.Cancel(ctx); err != nil {
		t.Fatalf("sess.Cancel: %v", err)
	}

	err = conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error {
			for i := range 40 {
				_, _ = w.Apply(runCtx, newTestBTAppConfig(i%2 == 0))
			}
			return nil
		})
		_ = n.Go(func(context.Context) error {
			for range 40 {
				_, _, _ = w.AntiLeechBans()
				_, _ = w.ManualBanPeer(bt.ManualBanRequest{Prefix: "203.0.113.9"})
				_, _ = w.UnbanPeer("203.0.113.9")
				_, _ = w.ClearAntiLeechBans()
				_, _ = w.RefreshAntiLeechRules(runCtx)
				_ = w.AntiLeechMetrics()
			}
			return nil
		})
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent race check: %v", err)
	}
}

func assertClosedAntiLeechWrapper(t *testing.T, ctx context.Context, w *toggleableBTEngine) {
	t.Helper()
	if err := w.CloseContext(ctx); err != nil {
		t.Fatalf("CloseContext: %v", err)
	}
	if _, ok, err := w.AntiLeechBans(); ok || !errors.Is(err, bt.ErrEngineClosed) {
		t.Fatalf("closed AntiLeechBans = (%v, %v), want false + ErrEngineClosed", ok, err)
	}
	if _, err := w.ManualBanPeer(bt.ManualBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, bt.ErrEngineClosed) {
		t.Fatalf("closed ManualBanPeer err = %v, want ErrEngineClosed", err)
	}
	if _, err := w.UnbanPeer("203.0.113.1"); !errors.Is(err, bt.ErrEngineClosed) {
		t.Fatalf("closed UnbanPeer err = %v, want ErrEngineClosed", err)
	}
	if _, err := w.ClearAntiLeechBans(); !errors.Is(err, bt.ErrEngineClosed) {
		t.Fatalf("closed ClearAntiLeechBans err = %v, want ErrEngineClosed", err)
	}
	if _, err := w.RefreshAntiLeechRules(ctx); !errors.Is(err, bt.ErrEngineClosed) {
		t.Fatalf("closed RefreshAntiLeechRules err = %v, want ErrEngineClosed", err)
	}
	if m := w.AntiLeechMetrics(); m != (bt.AntiLeechMetrics{}) {
		t.Fatalf("closed AntiLeechMetrics = %+v, want zero", m)
	}
}

func assertDisabledAntiLeechWrapper(t *testing.T, w *toggleableBTEngine, label string) {
	t.Helper()
	if snap, ok, err := w.AntiLeechBans(); err != nil || ok || len(snap.Bans) != 0 {
		t.Fatalf("%s AntiLeechBans = (%+v, %v, %v), want (zero, false, nil)", label, snap, ok, err)
	}
	if _, err := w.ManualBanPeer(bt.ManualBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("%s ManualBanPeer err = %v, want ErrIllegalState", label, err)
	}
	if removed, err := w.UnbanPeer("203.0.113.1"); err != nil || removed {
		t.Fatalf("%s UnbanPeer = (%v, %v), want (false, nil)", label, removed, err)
	}
	if cleared, err := w.ClearAntiLeechBans(); err != nil || cleared != 0 {
		t.Fatalf("%s ClearAntiLeechBans = (%d, %v), want (0, nil)", label, cleared, err)
	}
	if _, err := w.RefreshAntiLeechRules(context.Background()); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("%s RefreshAntiLeechRules err = %v, want ErrIllegalState", label, err)
	}
	if m := w.AntiLeechMetrics(); m != (bt.AntiLeechMetrics{}) {
		t.Fatalf("%s AntiLeechMetrics = %+v, want zero", label, m)
	}
}

func TestBTAntiLeechStoreAdapter_ErrorsRedactionAndMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	assertInvalidAntiLeechAdapters(t, ctx)
	assertBTAntiLeechSentinelMapping(t)

	fake := newFakeManagedBTEngine(bt.Config{})
	bannedAt := time.Date(2026, 12, 19, 8, 1, 2, 345678900, time.FixedZone("UTC+8", 8*3600))
	subStatus := bt.AntiLeechRuleSubscriptionStatus{
		URL:             "https://user:RulePass44@rules.example/list.json?passkey=SubPK77",
		CIDRCount:       12,
		PeerIDCount:     3,
		ClientNameCount: 5,
		LastAttemptAt:   bannedAt,
		LastSuccessAt:   bannedAt.Add(-time.Minute),
		LastError:       "fetch https://u:ErrPass33@rules.example/bad failed",
		NotModified:     true,
	}
	fake.antiLeechBans = bt.AntiLeechBanSnapshot{
		Enabled:                   true,
		Mode:                      bt.AntiLeechModeInvalid,
		StaticBlockedCount:        4,
		SubscribedCIDRCount:       12,
		SubscribedPeerIDCount:     3,
		SubscribedClientNameCount: 5,
		StallPausedCount:          2,
		Bans: []bt.AntiLeechBanEntry{
			{
				Prefix:        "203.0.113.20/32",
				Source:        bt.BanSourceAuto,
				Reason:        bt.BanReasonClientName,
				Rule:          "builtin:xunlei",
				PeerID:        "-XL0012-abc",
				ClientName:    "XunLei 9",
				InfoHash:      strings.Repeat("ab", 20),
				UploadedBytes: 8192,
				BannedAt:      bannedAt,
				ExpiresAt:     time.Time{},
			},
			{
				Prefix:     "203.0.113.21/32",
				Source:     bt.BanSourceManual,
				Reason:     bt.BanReasonManual,
				Rule:       "token:TopSecretRule77",
				PeerID:     "https://a:PeerPass55@h/x",
				ClientName: "Client passkey=PK9988",
			},
		},
		RuleSubscriptions: []bt.AntiLeechRuleSubscriptionStatus{subStatus},
	}
	fake.refreshRulesRes = bt.AntiLeechRuleRefreshResult{
		SubscribedCIDRCount:       12,
		SubscribedPeerIDCount:     3,
		SubscribedClientNameCount: 5,
		RuleSubscriptions:         []bt.AntiLeechRuleSubscriptionStatus{subStatus},
	}
	fake.antiLeechMetrics = bt.AntiLeechMetrics{
		ActiveBans: 1, StaticBlockedCIDRs: 2, SubscribedCIDRs: 19, SubscribedPatterns: 20, TrackedPeers: 3, StallPausedTorrents: 4,
		BlockedConnectionsTotal: 5, StallPausesTotal: 6,
		BansPeerID: 7, BansClientName: 8, BansProgressRewind: 9, BansProgressStall: 10, BansExcessiveUpload: 11, BansManual: 12,
		ObservedPeerID: 13, ObservedClientName: 14, ObservedProgressRewind: 15, ObservedProgressStall: 16, ObservedExcessiveUpload: 17, ObservedStallPause: 18,
		PersistErrorsTotal: 23, RuleRefreshesOK: 21, RuleRefreshesError: 22,
	}

	w, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(bt.Config) (managedBTEngine, error) {
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	store := newBTAntiLeechStoreAdapter(w)
	metricsFn := btAntiLeechMetricsAdapter(w)

	assertBTAntiLeechSnapshotAndMetrics(t, ctx, store, metricsFn)
	assertClosedAdapterPrecedence(t, ctx, w, store)
}

func assertInvalidAntiLeechAdapters(t *testing.T, ctx context.Context) {
	t.Helper()
	var zeroW toggleableBTEngine
	if newBTAntiLeechStoreAdapter(nil) != nil || newBTAntiLeechStoreAdapter(&zeroW) != nil {
		t.Fatal("newBTAntiLeechStoreAdapter must return untyped nil for nil/invalid wrapper")
	}
	if btAntiLeechMetricsAdapter(nil) != nil || btAntiLeechMetricsAdapter(&zeroW) != nil {
		t.Fatal("btAntiLeechMetricsAdapter must return nil for nil/invalid wrapper")
	}
	var zeroAdapter btAntiLeechStoreAdapter
	if zeroAdapter.IsValid() {
		t.Fatal("zero btAntiLeechStoreAdapter must report IsValid() == false")
	}
	if _, err := zeroAdapter.GetBans(ctx); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero GetBans err = %v, want ErrHandlerClosed", err)
	}
	if _, err := zeroAdapter.ManualBan(ctx, api.ManualBTBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero ManualBan err = %v, want ErrHandlerClosed", err)
	}
	if _, err := zeroAdapter.Unban(ctx, "203.0.113.1"); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero Unban err = %v, want ErrHandlerClosed", err)
	}
	if _, err := zeroAdapter.ClearBans(ctx); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero ClearBans err = %v, want ErrHandlerClosed", err)
	}
	if _, err := zeroAdapter.RefreshRules(ctx); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero RefreshRules err = %v, want ErrHandlerClosed", err)
	}
}

func assertBTAntiLeechSentinelMapping(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		secretLeak string
	}{
		{"engine_closed", bt.ErrEngineClosed, http.StatusServiceUnavailable, api.CodeEngineClosed, ""},
		{"invalid_engine", bt.ErrInvalidEngine, http.StatusServiceUnavailable, api.CodeServiceUnavailable, ""},
		{"illegal_state", bt.ErrIllegalState, http.StatusConflict, api.CodeIllegalState, ""},
		{"invalid_config", bt.ErrInvalidConfig, http.StatusBadRequest, api.CodeBadRequest, ""},
		{"invalid_arg", ports.ErrInvalidArgument, http.StatusBadRequest, api.CodeBadRequest, ""},
		{"canceled", context.Canceled, http.StatusRequestTimeout, api.CodeRequestCanceled, ""},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, api.CodeRequestTimeout, ""},
		{"unknown_redacted", errors.New("boom https://u:SuperSecret99@example.com/a?passkey=PK88"), http.StatusInternalServerError, api.CodeInternalError, "SuperSecret99"},
	} {
		mapped := mapBTAntiLeechError(tc.err)
		status, code, msg := api.MapEngineError(mapped)
		if status != tc.wantStatus || code != tc.wantCode {
			t.Errorf("mapBTAntiLeechError(%s) = (%d, %q, %q), want (%d, %q)", tc.name, status, code, msg, tc.wantStatus, tc.wantCode)
		}
		if tc.secretLeak != "" && strings.Contains(msg, tc.secretLeak) {
			t.Errorf("mapBTAntiLeechError(%s) leaked secret in %q", tc.name, msg)
		}
	}
	if mapBTAntiLeechError(nil) != nil {
		t.Fatal("mapBTAntiLeechError(nil) must return nil")
	}
}

func assertBTAntiLeechSnapshotAndMetrics(t *testing.T, ctx context.Context, store api.BTAntiLeechStore, metricsFn func() api.BTAntiLeechMetricsSnapshot) {
	t.Helper()
	gotSnap, err := store.GetBans(ctx)
	if err != nil {
		t.Fatalf("GetBans: %v", err)
	}
	if !gotSnap.BTEnabled || !gotSnap.AntiLeechEnabled || gotSnap.Mode != "" || len(gotSnap.Bans) != 2 ||
		gotSnap.SubscribedCIDRCount != 12 || gotSnap.SubscribedPeerIDCount != 3 || gotSnap.SubscribedClientNameCount != 5 || len(gotSnap.RuleSubscriptions) != 1 {
		t.Fatalf("unexpected GetBans snapshot: %+v", gotSnap)
	}
	assertRedactedRuleSubscriptionDTO(t, "GetBans", gotSnap.RuleSubscriptions[0])

	refreshResp, err := store.RefreshRules(ctx)
	if err != nil {
		t.Fatalf("RefreshRules: %v", err)
	}
	if refreshResp.SubscribedCIDRCount != 12 || refreshResp.SubscribedPeerIDCount != 3 || refreshResp.SubscribedClientNameCount != 5 || len(refreshResp.RuleSubscriptions) != 1 {
		t.Fatalf("unexpected RefreshRules response: %+v", refreshResp)
	}
	assertRedactedRuleSubscriptionDTO(t, "RefreshRules", refreshResp.RuleSubscriptions[0])

	first := gotSnap.Bans[0]
	if first.Rule != "builtin:xunlei" || first.PeerID != "-XL0012-abc" || first.ClientName != "XunLei 9" ||
		first.BannedAt != "2026-12-19T00:01:02.3456789Z" || first.ExpiresAt != "" {
		t.Fatalf("normal entry mangled: %+v", first)
	}
	second := gotSnap.Bans[1]
	if strings.Contains(second.Rule, "TopSecretRule77") || strings.Contains(second.PeerID, "PeerPass55") || strings.Contains(second.ClientName, "PK9988") {
		t.Fatalf("GetBans leaked peer/rule secret: %+v", second)
	}

	gotMetrics := metricsFn()
	wantMetrics := api.BTAntiLeechMetricsSnapshot{
		ActiveBans: 1, StaticBlockedCIDRs: 2, SubscribedCIDRs: 19, SubscribedPatterns: 20, TrackedPeers: 3, StallPausedTorrents: 4,
		BlockedConnectionsTotal: 5, StallPausesTotal: 6,
		BansPeerID: 7, BansClientName: 8, BansProgressRewind: 9, BansProgressStall: 10, BansExcessiveUpload: 11, BansManual: 12,
		ObservedPeerID: 13, ObservedClientName: 14, ObservedProgressRewind: 15, ObservedProgressStall: 16, ObservedExcessiveUpload: 17, ObservedStallPause: 18,
		RuleRefreshesOK: 21, RuleRefreshesError: 22, PersistErrorsTotal: 23,
	}
	if gotMetrics != wantMetrics {
		t.Fatalf("metrics mismatch:\ngot:  %+v\nwant: %+v", gotMetrics, wantMetrics)
	}
}

func assertRedactedRuleSubscriptionDTO(t *testing.T, label string, dto api.BTAntiLeechRuleSubscriptionDTO) {
	t.Helper()
	if dto.CIDRCount != 12 || dto.PeerIDCount != 3 || dto.ClientNameCount != 5 || !dto.NotModified ||
		dto.LastAttemptAt != "2026-12-19T00:01:02.3456789Z" || dto.LastSuccessAt != "2026-12-19T00:00:02.3456789Z" {
		t.Fatalf("%s rule subscription DTO mismatch: %+v", label, dto)
	}
	if strings.Contains(dto.URL, "RulePass44") || strings.Contains(dto.URL, "SubPK77") || strings.Contains(dto.LastError, "ErrPass33") {
		t.Fatalf("%s rule subscription leaked secret: %+v", label, dto)
	}
}

func assertClosedAdapterPrecedence(t *testing.T, ctx context.Context, w *toggleableBTEngine, store api.BTAntiLeechStore) {
	t.Helper()
	if err := w.CloseContext(ctx); err != nil {
		t.Fatalf("CloseContext: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for name, callErr := range map[string]error{
		"GetBans":      firstErr(store.GetBans(canceledCtx)),
		"ManualBan":    firstErr(store.ManualBan(canceledCtx, api.ManualBTBanRequest{Prefix: "203.0.113.1"})),
		"Unban":        firstErr(store.Unban(canceledCtx, "203.0.113.1")),
		"ClearBans":    firstErr(store.ClearBans(canceledCtx)),
		"RefreshRules": firstErr(store.RefreshRules(canceledCtx)),
	} {
		status, code, _ := api.MapEngineError(callErr)
		if status != http.StatusServiceUnavailable || code != api.CodeEngineClosed {
			t.Errorf("closed+canceled %s = (%d, %q, err=%v), want 503 %s", name, status, code, callErr, api.CodeEngineClosed)
		}
	}
}

func firstErr[T any](_ T, err error) error { return err }

func TestBuildNativeAPIHandler_BTAntiLeechEndToEnd(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	sfs := osfs.NewScopedFS()
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	dbName, err := pathalg.LocalRootedDestFromComponentsFor(sfs.LocalPathFlavor(), "state.db")
	if err != nil {
		t.Fatalf("ParseLocalRootedDest: %v", err)
	}
	st, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: dir, DBName: dbName})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	appCfg := config.DefaultConfig()
	appCfg.API.Enabled = true
	appCfg.API.EnableMetrics = true
	appCfg.BT.Enabled = false
	appCfg.BT.EnableDHT = false
	appCfg.BT.EnablePEX = false
	appCfg.BT.EnableLPD = false
	appCfg.BT.EnablePortForwarding = false
	appCfg.BT.AntiLeech.Enabled = false
	appCfg.BT.AntiLeech.Mode = "log_only"
	appCfg.BT.AntiLeech.AllowedCIDRs = []string{"198.51.100.1/32"}
	appCfg.BT.AntiLeech.BlockedCIDRs = []string{"203.0.113.0/24"}

	btWrap, err := newToggleableBTEngine(newTestBTBaseConfig(nil, nil, nil), appCfg)
	if err != nil {
		t.Fatalf("newToggleableBTEngine: %v", err)
	}
	defer func() { _ = btWrap.CloseContext(ctx) }()

	eng, err := engine.New(engine.Config{
		Repo:             st,
		FS:               sfs,
		Clock:            sys.NewRealClock(),
		Entropy:          sys.NewCryptoEntropy(),
		DefaultTargetDir: dir,
		PartSuffix:       ".part",
		ExtraEngines:     []ports.ProtocolEngine{btWrap},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	h, err := buildNativeAPIHandler(appCfg, eng, outboundDrivers{
		protocols: protocolEnginesBundle{btWrapper: btWrap},
	}, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildNativeAPIHandler: %v", err)
	}
	defer func() { _ = h.Shutdown(ctx) }()

	rec := doBTAPIReq(h, http.MethodGet, "/kakera/api/v1/bt/bans", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"bt_enabled":false`) ||
		!strings.Contains(rec.Body.String(), `"mode":""`) || !strings.Contains(rec.Body.String(), `"rule_subscriptions":[]`) ||
		strings.Contains(rec.Body.String(), "invalid") {
		t.Fatalf("bt disabled GET = (%d, %q)", rec.Code, rec.Body.String())
	}
	if r := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.10"}`); r.Code != http.StatusConflict {
		t.Fatalf("bt disabled POST = (%d, %q), want 409", r.Code, r.Body.String())
	}
	if r := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", ""); r.Code != http.StatusConflict {
		t.Fatalf("bt disabled POST /rules/refresh = (%d, %q), want 409", r.Code, r.Body.String())
	}
	if r := doBTAPIReq(h, http.MethodDelete, "/kakera/api/v1/bt/bans?prefix=not-an-ip", ""); r.Code != http.StatusBadRequest {
		t.Fatalf("bt disabled invalid DELETE = (%d, %q), want 400", r.Code, r.Body.String())
	}
	if r := doBTAPIReq(h, http.MethodDelete, "/kakera/api/v1/bt/bans?prefix=203.0.113.10", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"removed":false`) {
		t.Fatalf("bt disabled DELETE = (%d, %q), want 200 false", r.Code, r.Body.String())
	}

	appCfg.BT.Enabled = true
	if _, err := btWrap.Apply(ctx, appCfg); err != nil {
		t.Fatalf("Apply(bt=true): %v", err)
	}
	rec = doBTAPIReq(h, http.MethodGet, "/kakera/api/v1/bt/bans", "")
	var snap api.BTAntiLeechBansResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal GET: %v (%s)", err, rec.Body.String())
	}
	if !snap.BTEnabled || snap.AntiLeechEnabled || snap.Mode != "log_only" || snap.StaticBlockedCount != 0 || len(snap.Bans) != 0 {
		t.Fatalf("bt-only GET = %+v", snap)
	}
	if r := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.10"}`); r.Code != http.StatusConflict {
		t.Fatalf("anti-leech disabled POST = (%d, %q), want 409", r.Code, r.Body.String())
	}
	if r := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", ""); r.Code != http.StatusConflict {
		t.Fatalf("anti-leech disabled POST /rules/refresh = (%d, %q), want 409", r.Code, r.Body.String())
	}

	appCfg.BT.AntiLeech.Enabled = true
	appCfg.BT.AntiLeech.BanTTL = algebraic.FromStdDuration(2 * time.Hour)
	if _, err := btWrap.Apply(ctx, appCfg); err != nil {
		t.Fatalf("Apply(anti_leech=true): %v", err)
	}
	assertEnabledBTBansHTTPFlow(t, ctx, h, btWrap)
}

func assertEnabledBTBansHTTPFlow(t *testing.T, ctx context.Context, h *api.Handler, btWrap *toggleableBTEngine) {
	t.Helper()
	for _, tc := range []struct {
		name string
		body string
	}{
		{"padded_prefix", `{"prefix":" 203.0.113.10 "}`},
		{"allowlist", `{"prefix":"198.51.100.1"}`},
		{"private_ip", `{"prefix":"10.0.0.1"}`},
		{"ttl_too_short", `{"prefix":"203.0.113.10","ttl":"500ms"}`},
		{"ttl_too_long", `{"prefix":"203.0.113.10","ttl":"721h"}`},
		{"reason_ctrl", `{"prefix":"203.0.113.10","reason":"bad\nreason"}`},
		{"reason_too_long", `{"prefix":"203.0.113.10","reason":"` + strings.Repeat("r", 129) + `"}`},
	} {
		r := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/bans", tc.body)
		if r.Code != http.StatusBadRequest {
			t.Errorf("POST %s = (%d, %q), want 400", tc.name, r.Code, r.Body.String())
		}
	}

	banRec := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"2001:db8::42","ttl":"30m","reason":"manual-test"}`)
	if banRec.Code != http.StatusOK {
		t.Fatalf("POST IPv6 manual ban = (%d, %q), want 200", banRec.Code, banRec.Body.String())
	}
	var entry api.BTBanEntryDTO
	if err := json.Unmarshal(banRec.Body.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal POST: %v", err)
	}
	if entry.Prefix != "2001:db8::/64" || entry.Source != "manual" || entry.Reason != "manual" || entry.Rule != "manual-test" {
		t.Fatalf("unexpected manual ban DTO: %+v", entry)
	}

	metricsBody := doBTAPIReq(h, http.MethodGet, "/metrics", "").Body.String()
	for _, want := range []string{
		"kakera_bt_anti_leech_active_bans 1",
		"kakera_bt_anti_leech_static_blocked_cidrs 1",
		`kakera_bt_anti_leech_bans_total{reason="manual"} 1`,
		`kakera_bt_anti_leech_observed_total{reason="stall_pause"} 0`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Errorf("/metrics missing %q", want)
		}
	}

	if r := doBTAPIReq(h, http.MethodDelete, "/kakera/api/v1/bt/bans?prefix=2001%3Adb8%3A%3A%2F64", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"removed":true`) {
		t.Fatalf("DELETE IPv6 /64 = (%d, %q), want removed:true", r.Code, r.Body.String())
	}
	if r := doBTAPIReq(h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.10"}`); r.Code != http.StatusOK {
		t.Fatalf("POST IPv4 = (%d, %q), want 200", r.Code, r.Body.String())
	}
	if r := doBTAPIReq(h, http.MethodDelete, "/kakera/api/v1/bt/bans?all=true", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"cleared":1`) {
		t.Fatalf("DELETE ?all=true = (%d, %q), want cleared:1", r.Code, r.Body.String())
	}

	store := newBTAntiLeechStoreAdapter(btWrap)
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ManualBan(cCtx, api.ManualBTBanRequest{Prefix: "203.0.113.10"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled open ManualBan err = %v, want context.Canceled", err)
	}
	if snap, err := store.GetBans(ctx); err != nil || len(snap.Bans) != 0 {
		t.Fatalf("canceled ManualBan mutated state: snap=%+v err=%v", snap, err)
	}

	if err := btWrap.CloseContext(ctx); err != nil {
		t.Fatalf("CloseContext: %v", err)
	}
	for _, tc := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, "/kakera/api/v1/bt/bans", ""},
		{http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.10"}`},
		{http.MethodPost, "/kakera/api/v1/bt/rules/refresh", ""},
		{http.MethodDelete, "/kakera/api/v1/bt/bans?prefix=203.0.113.10", ""},
		{http.MethodDelete, "/kakera/api/v1/bt/bans?all=true", ""},
	} {
		r := doBTAPIReq(h, tc.method, tc.target, tc.body)
		if r.Code != http.StatusServiceUnavailable || !strings.Contains(r.Body.String(), `"code":"`+api.CodeEngineClosed+`"`) {
			t.Errorf("closed %s %s = (%d, %q), want 503 %s", tc.method, tc.target, r.Code, r.Body.String(), api.CodeEngineClosed)
		}
	}
}

func doBTAPIReq(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
