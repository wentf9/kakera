package bt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestAntiLeechRuleConfigValidation(t *testing.T) {
	defer verifyNoLeaks(t)

	def := DefaultAntiLeechConfig()
	if def.RuleRefreshInterval != defaultAntiLeechRuleRefreshInterval {
		t.Fatalf("default RuleRefreshInterval = %s, want %s", def.RuleRefreshInterval, defaultAntiLeechRuleRefreshInterval)
	}
	var zero AntiLeechConfig
	if !zero.isZero() {
		t.Fatal("zero AntiLeechConfig must report isZero=true")
	}
	withURL := AntiLeechConfig{RuleSubscribeURLs: []string{"https://rules.example/list.txt"}}
	if withURL.isZero() {
		t.Fatal("config with RuleSubscribeURLs must report isZero=false")
	}
	withInterval := AntiLeechConfig{RuleRefreshInterval: 5 * time.Minute}
	if withInterval.isZero() {
		t.Fatal("config with RuleRefreshInterval must report isZero=false")
	}

	valid := DefaultAntiLeechConfig()
	valid.RuleRefreshInterval = minAntiLeechRuleRefreshInterval
	valid.RuleSubscribeURLs = []string{"http://rules.example/a.txt", "https://rules.example/b.json"}
	if err := ValidateAntiLeechConfig(valid); err != nil {
		t.Fatalf("ValidateAntiLeechConfig(min): %v", err)
	}
	validMax := valid
	validMax.RuleRefreshInterval = maxAntiLeechRuleRefreshInterval
	if err := ValidateAntiLeechConfig(validMax); err != nil {
		t.Fatalf("ValidateAntiLeechConfig(max): %v", err)
	}

	cloned := cloneAntiLeechConfig(valid)
	if !valid.Equal(cloned) {
		t.Fatal("cloned config must equal original")
	}
	cloned.RuleSubscribeURLs[0] = "https://other.example/x"
	if valid.Equal(cloned) {
		t.Fatal("mutating cloned RuleSubscribeURLs must not affect original")
	}
	otherInterval := valid
	otherInterval.RuleRefreshInterval = 2 * time.Minute
	if valid.Equal(otherInterval) {
		t.Fatal("Equal must detect RuleRefreshInterval difference")
	}

	tooMany := make([]string, maxAntiLeechRuleSubscribeURLs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("https://rules.example/feed-%d.txt", i)
	}
	invalidCases := []AntiLeechConfig{
		{RuleRefreshInterval: 30 * time.Second},
		{RuleRefreshInterval: maxAntiLeechRuleRefreshInterval + time.Second},
		{RuleSubscribeURLs: tooMany},
		{RuleSubscribeURLs: []string{""}},
		{RuleSubscribeURLs: []string{" https://rules.example/a"}},
		{RuleSubscribeURLs: []string{"https://rules.example/a\n"}},
		{RuleSubscribeURLs: []string{"https://rules.example/a\x7f"}},
		{RuleSubscribeURLs: []string{"ftp://rules.example/a"}},
		{RuleSubscribeURLs: []string{"http://:8080/a"}},
	}
	for i, bad := range invalidCases {
		if err := ValidateAntiLeechConfig(bad); err == nil {
			t.Fatalf("case %d: expected ValidateAntiLeechConfig to fail closed", i)
		}
	}
}

func assertDefaultClientRejectsRedirects(t *testing.T, baseURL string) {
	t.Helper()
	defClient := newDefaultAntiLeechHTTPClient()
	defer defClient.CloseIdleConnections()
	for _, path := range []string{"/redir-loop", "/redir-ftp"} {
		resp, err := defClient.Get(baseURL + path)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("expected default client to reject %s", path)
		}
	}
}

func assertSubLogOnlyMode(t *testing.T, eng *Engine, alCfg AntiLeechConfig, now time.Time) {
	t.Helper()
	logOnlyCfg := alCfg
	logOnlyCfg.Mode = AntiLeechModeLogOnly
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{
		Client:    eng.EffectiveClientConfig(),
		AntiLeech: logOnlyCfg,
	}); err != nil {
		t.Fatalf("UpdateConfig(log_only): %v", err)
	}
	eng.antiLeech.mu.Lock()
	stObs := &connAntiLeechState{
		addr:       netip.MustParseAddr("192.0.2.50"),
		prefix:     netip.MustParsePrefix("192.0.2.50/32"),
		peerID:     makePeerID("-TX9900"),
		clientName: "TextBad/1.2",
	}
	if eng.antiLeech.evaluateConnLocked(stObs, now) {
		eng.antiLeech.mu.Unlock()
		t.Fatal("log_only mode must observe subscribed patterns without closing")
	}
	stSubCIDR := &connAntiLeechState{addr: netip.MustParseAddr("203.0.113.15"), prefix: netip.MustParsePrefix("203.0.113.15/32")}
	if !eng.antiLeech.evaluateConnLocked(stSubCIDR, now) {
		eng.antiLeech.mu.Unlock()
		t.Fatal("log_only mode must still block subscribed CIDR")
	}
	eng.antiLeech.mu.Unlock()

	m := eng.AntiLeechMetrics()
	if m.ObservedPeerID != 1 || m.ObservedClientName != 1 {
		t.Fatalf("expected observed counters (1, 1), got (%d, %d)", m.ObservedPeerID, m.ObservedClientName)
	}
}

func TestAntiLeechRuleSub_StartupEnforcementAndLogOnly(t *testing.T) {
	defer verifyNoLeaks(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"version": 1,
				"blocked_cidrs": ["198.51.100.0/24"],
				"blocked_peer_ids": ["-SB01"],
				"blocked_client_names": ["SubLeecher"]
			}`))
		case "/text":
			_, _ = w.Write([]byte("# text feed\nEvilRange:203.0.113.10-203.0.113.20\npeer_id: -TX99\nclient: TextBad/1\n"))
		case "/redir-loop":
			http.Redirect(w, r, "/redir-loop", http.StatusFound)
		case "/redir-ftp":
			w.Header().Set("Location", "ftp://evil.example/list.txt")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	assertDefaultClientRejectsRedirects(t, srv.URL)

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.UseBuiltinRules = false
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/json", srv.URL + "/text"}
	alCfg.RuleRefreshInterval = 10 * time.Minute

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	waitCondition(t, 5*time.Second, "both startup feeds loaded", func() bool {
		m := eng.AntiLeechMetrics()
		return m.RuleRefreshesOK == 2 && m.SubscribedCIDRs == 2 && m.SubscribedPatterns == 4
	})

	snap := eng.AntiLeechBans()
	if snap.SubscribedCIDRCount != 2 || snap.SubscribedPeerIDCount != 2 || snap.SubscribedClientNameCount != 2 {
		t.Fatalf("unexpected subscribed snapshot counts: %+v", snap)
	}
	if len(snap.RuleSubscriptions) != 2 || snap.RuleSubscriptions[0].CIDRCount != 1 || snap.RuleSubscriptions[1].CIDRCount != 1 {
		t.Fatalf("unexpected RuleSubscriptions: %+v", snap.RuleSubscriptions)
	}
	if got := eng.antiLeech.NumRanges(); got != 2 {
		t.Fatalf("NumRanges = %d, want 2", got)
	}
	if rng, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.42")); !blocked || rng.Description != "subscribed_cidr" {
		t.Fatalf("Lookup(198.51.100.42) = (%+v, %v), want subscribed_cidr", rng, blocked)
	}
	if rng, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.15")); !blocked || rng.Description != "subscribed_cidr" {
		t.Fatalf("Lookup(203.0.113.15) = (%+v, %v), want subscribed_cidr", rng, blocked)
	}

	now := clock.Now()
	eng.antiLeech.mu.Lock()
	stPeer := &connAntiLeechState{addr: netip.MustParseAddr("192.0.2.10"), prefix: netip.MustParsePrefix("192.0.2.10/32"), peerID: makePeerID("-SB0199")}
	if !eng.antiLeech.evaluateConnLocked(stPeer, now) {
		eng.antiLeech.mu.Unlock()
		t.Fatal("expected subscribed peer_id to ban and close")
	}
	stClient := &connAntiLeechState{addr: netip.MustParseAddr("192.0.2.11"), prefix: netip.MustParsePrefix("192.0.2.11/32"), peerID: makePeerID("-OK0001"), clientName: "Evil SubLeecher 2.0"}
	if !eng.antiLeech.evaluateConnLocked(stClient, now) {
		eng.antiLeech.mu.Unlock()
		t.Fatal("expected subscribed client_name to ban and close")
	}
	eng.antiLeech.mu.Unlock()

	bans := eng.AntiLeechBans().Bans
	if len(bans) != 2 {
		t.Fatalf("expected 2 dynamic bans from subscribed patterns, got %+v", bans)
	}
	rulesSeen := []string{bans[0].Rule, bans[1].Rule}
	if !slices.Contains(rulesSeen, "sub:-SB01") || !slices.Contains(rulesSeen, "sub:SubLeecher") {
		t.Fatalf("expected sub: rule names in dynamic bans, got %v", rulesSeen)
	}

	stubPC := new(torrent.PeerConn)
	eng.antiLeech.mu.Lock()
	eng.antiLeech.conns[stubPC] = &connAntiLeechState{
		addr:         netip.MustParseAddr("198.51.100.42"),
		prefix:       netip.MustParsePrefix("198.51.100.42/32"),
		connectedAt:  now,
		seenBitfield: true,
	}
	eng.antiLeech.mu.Unlock()
	if !eng.antiLeech.evaluatePeerProgressSample(peerProgressSample{
		pc:               stubPC,
		infoHash:         [20]byte{1, 2, 3},
		numPieces:        100,
		totalLen:         100 << 20,
		pieceLen:         1 << 20,
		remotePieceCount: 10,
		bytesWritten:     40 << 20,
	}) {
		t.Fatal("evaluatePeerProgressSample must immediately flag peer matching subscribed CIDR")
	}
	if m := eng.AntiLeechMetrics(); m.TrackedPeers != 0 {
		t.Fatalf("expected 0 tracked progress entries for subscribed-CIDR peer, got %d", m.TrackedPeers)
	}
	eng.antiLeech.onPeerClosed(stubPC)

	assertSubLogOnlyMode(t, eng, alCfg, now)
}

func TestAntiLeechRuleSub_LocalAllowlistPrecedence(t *testing.T) {
	defer verifyNoLeaks(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"version": 1,
			"blocked_cidrs": ["10.1.2.3/32", "203.0.113.0/24", "198.51.100.5/32"],
			"blocked_peer_ids": ["-SUB1", "-SUB2"],
			"blocked_client_names": ["SubAllowClient", "SubBlockClient"]
		}`))
	}))
	defer srv.Close()

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.UseBuiltinRules = false
	alCfg.IgnorePrivateIPs = true
	alCfg.AllowedCIDRs = []string{"203.0.113.42/32"}
	alCfg.BlockedCIDRs = []string{"198.51.100.5/32"}
	alCfg.AllowedPeerIDs = []string{"-SUB1"}
	alCfg.AllowedClientNames = []string{"SubAllowClient"}
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/rules.json"}

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	waitCondition(t, 5*time.Second, "rules loaded", func() bool {
		return eng.AntiLeechMetrics().RuleRefreshesOK == 1
	})

	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("10.1.2.3")); blocked {
		t.Fatal("IgnorePrivateIPs must override subscribed private CIDR")
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.42")); blocked {
		t.Fatal("AllowedCIDRs must override subscribed CIDR")
	}
	if rng, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.43")); !blocked || rng.Description != "subscribed_cidr" {
		t.Fatalf("non-allowlisted IP in subscribed CIDR = (%+v, %v), want subscribed_cidr", rng, blocked)
	}
	if rng, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.5")); !blocked || rng.Description != "blocked_cidr" {
		t.Fatalf("local BlockedCIDRs precedence = (%+v, %v), want blocked_cidr", rng, blocked)
	}

	now := clock.Now()
	eng.antiLeech.mu.Lock()
	defer eng.antiLeech.mu.Unlock()
	if eng.antiLeech.evaluateConnLocked(&connAntiLeechState{
		addr: netip.MustParseAddr("192.0.2.1"), prefix: netip.MustParsePrefix("192.0.2.1/32"),
		peerID: makePeerID("-SUB100"), clientName: "SubAllowClient/1.0",
	}, now) {
		t.Fatal("local AllowedPeerIDs and AllowedClientNames must override subscribed patterns")
	}
	if !eng.antiLeech.evaluateConnLocked(&connAntiLeechState{
		addr: netip.MustParseAddr("192.0.2.2"), prefix: netip.MustParsePrefix("192.0.2.2/32"),
		peerID: makePeerID("-SUB200"),
	}, now) {
		t.Fatal("non-allowlisted subscribed PeerID must be blocked")
	}
	if !eng.antiLeech.evaluateConnLocked(&connAntiLeechState{
		addr: netip.MustParseAddr("192.0.2.3"), prefix: netip.MustParsePrefix("192.0.2.3/32"),
		peerID: makePeerID("-OK0001"), clientName: "SubBlockClient/9",
	}, now) {
		t.Fatal("non-allowlisted subscribed ClientName must be blocked")
	}
}

func assertNoSecretsInStatuses(t *testing.T, statuses []AntiLeechRuleSubscriptionStatus, secrets ...string) {
	t.Helper()
	for _, st := range statuses {
		for _, secret := range secrets {
			if strings.Contains(st.URL, secret) || strings.Contains(st.LastError, secret) {
				t.Fatalf("secret %q leaked in status %+v", secret, st)
			}
		}
	}
}

func newConditionalRuleSubServer(mu *sync.Mutex, feed2Mode, sawUA, sawINM, sawIMS *string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		mode := *feed2Mode
		if r.URL.Path == "/feed1" {
			*sawUA = r.Header.Get("User-Agent")
			*sawINM = r.Header.Get("If-None-Match")
			*sawIMS = r.Header.Get("If-Modified-Since")
		}
		mu.Unlock()

		switch r.URL.Path {
		case "/feed1":
			if r.Header.Get("If-None-Match") == `"etag-v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-v1"`)
			w.Header().Set("Last-Modified", "Mon, 22 Dec 2026 00:00:00 GMT")
			_, _ = w.Write([]byte("198.51.100.1\n"))
		case "/feed2":
			serveConditionalFeed2(w, mode)
		default:
			http.NotFound(w, r)
		}
	}))
}

func serveConditionalFeed2(w http.ResponseWriter, mode string) {
	switch mode {
	case "ok":
		_, _ = w.Write([]byte("203.0.113.1\n"))
	case "500":
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	case "html":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Access Denied</body></html>"))
	case "ok2":
		_, _ = w.Write([]byte("203.0.113.2\n203.0.113.10\n"))
	}
}

func TestAntiLeechRuleSub_ConditionalGetFailureRetentionAndRedaction(t *testing.T) {
	defer verifyNoLeaks(t)

	var mu sync.Mutex
	feed2Mode := "ok"
	var sawUA, sawINM, sawIMS string
	srv := newConditionalRuleSubServer(&mu, &feed2Mode, &sawUA, &sawINM, &sawIMS)
	defer srv.Close()

	parsedSrv, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	url1 := fmt.Sprintf("http://alice:supersecret@%s/feed1?token=tok123", parsedSrv.Host)
	url2 := fmt.Sprintf("http://bob:pass999@%s/feed2?api_key=key456", parsedSrv.Host)

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{url1, url2}

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		UserAgent:           "Kakera-SubTest/1.0",
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	waitCondition(t, 5*time.Second, "initial 2 feeds loaded", func() bool {
		return eng.AntiLeechMetrics().RuleRefreshesOK == 2
	})

	mu.Lock()
	feed2Mode = "500"
	mu.Unlock()
	clock.Advance(time.Minute)

	res, err := eng.RefreshAntiLeechRules(context.Background())
	if err != nil {
		t.Fatalf("RefreshAntiLeechRules(304+500): %v", err)
	}
	mu.Lock()
	gotUA, gotINM, gotIMS := sawUA, sawINM, sawIMS
	mu.Unlock()
	if gotUA != "Kakera-SubTest/1.0" || gotINM != `"etag-v1"` || gotIMS != "Mon, 22 Dec 2026 00:00:00 GMT" {
		t.Fatalf("unexpected conditional headers: ua=%q inm=%q ims=%q", gotUA, gotINM, gotIMS)
	}
	if res.SubscribedCIDRCount != 2 || len(res.RuleSubscriptions) != 2 {
		t.Fatalf("expected both feeds' rules retained on partial 500: %+v", res)
	}
	if !res.RuleSubscriptions[0].NotModified || res.RuleSubscriptions[0].LastError != "" {
		t.Fatalf("feed1 expected 304 NotModified without error: %+v", res.RuleSubscriptions[0])
	}
	if res.RuleSubscriptions[1].NotModified || res.RuleSubscriptions[1].LastError == "" {
		t.Fatalf("feed2 expected LastError on 500: %+v", res.RuleSubscriptions[1])
	}
	assertNoSecretsInStatuses(t, res.RuleSubscriptions, "supersecret", "tok123", "pass999", "key456")
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.1")); !blocked {
		t.Fatal("last-known-good rule from feed2 must remain active after HTTP 500")
	}

	mu.Lock()
	feed2Mode = "html"
	mu.Unlock()
	resHTML, err := eng.RefreshAntiLeechRules(context.Background())
	if err != nil || resHTML.RuleSubscriptions[1].LastError == "" || resHTML.SubscribedCIDRCount != 2 {
		t.Fatalf("HTML failure must record error and retain cached rules: (%+v, %v)", resHTML, err)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.1")); !blocked {
		t.Fatal("last-known-good rule from feed2 must remain active after HTML error page")
	}
	if m := eng.AntiLeechMetrics(); m.RuleRefreshesOK != 4 || m.RuleRefreshesError != 2 {
		t.Fatalf("unexpected refresh metrics: ok=%d err=%d, want (4, 2)", m.RuleRefreshesOK, m.RuleRefreshesError)
	}

	mu.Lock()
	feed2Mode = "ok2"
	mu.Unlock()
	resRec, err := eng.RefreshAntiLeechRules(context.Background())
	if err != nil || resRec.SubscribedCIDRCount != 3 || resRec.RuleSubscriptions[1].LastError != "" {
		t.Fatalf("expected recovered 3 CIDRs and cleared error, got (%+v, %v)", resRec, err)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.1")); blocked {
		t.Fatal("stale rule from replaced feed2 must be removed after recovery")
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.10")); !blocked {
		t.Fatal("new rule from recovered feed2 must be active")
	}
}

func TestAntiLeechRuleSub_PeriodicFakeClockAndRefreshEdgeCases(t *testing.T) {
	defer verifyNoLeaks(t)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var nilEng *Engine
	var zeroEng Engine
	if _, err := nilEng.RefreshAntiLeechRules(canceledCtx); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("nil.RefreshAntiLeechRules = %v, want ErrInvalidEngine", err)
	}
	if _, err := zeroEng.RefreshAntiLeechRules(canceledCtx); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("zero.RefreshAntiLeechRules = %v, want ErrInvalidEngine", err)
	}
	if err := zeroEng.StopAntiLeechRuleSubscriber(); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("zero.StopAntiLeechRuleSubscriber = %v, want ErrInvalidEngine", err)
	}

	var hits atomic.Int64
	gateCh := make(chan struct{})
	var blockNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockNext.Load() {
			select {
			case <-gateCh:
			case <-r.Context().Done():
				return
			}
		}
		n := hits.Add(1)
		_, _ = fmt.Fprintf(w, "198.51.100.%d\n", n)
	}))
	defer srv.Close()

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))

	eng, err := NewEngine(Config{FS: fs, Clock: clock, AntiLeechHTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := eng.RefreshAntiLeechRules(context.Background()); !errors.Is(err, ErrIllegalState) {
		t.Fatalf("disabled RefreshAntiLeechRules = %v, want ErrIllegalState", err)
	}
	if _, err := eng.RefreshAntiLeechRules(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RefreshAntiLeechRules = %v, want context.Canceled", err)
	}

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}); err != nil {
		t.Fatalf("UpdateConfig(enable empty): %v", err)
	}
	emptyRes, err := eng.RefreshAntiLeechRules(context.Background())
	if err != nil || emptyRes.RuleSubscriptions == nil || len(emptyRes.RuleSubscriptions) != 0 {
		t.Fatalf("empty URLs RefreshAntiLeechRules = (%+v, %v)", emptyRes, err)
	}
	if snap := eng.AntiLeechBans(); snap.RuleSubscriptions == nil || len(snap.RuleSubscriptions) != 0 {
		t.Fatalf("enabled empty URLs AntiLeechBans.RuleSubscriptions = %#v, want non-nil empty", snap.RuleSubscriptions)
	}

	alCfg.RuleSubscribeURLs = []string{srv.URL + "/list"}
	alCfg.RuleRefreshInterval = 5 * time.Minute
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}); err != nil {
		t.Fatalf("UpdateConfig(sub): %v", err)
	}
	waitCondition(t, 5*time.Second, "initial fetch done", func() bool {
		return hits.Load() == 1 && eng.AntiLeechMetrics().RuleRefreshesOK == 1
	})
	clock.WaitForPendingTimers(t, 1)

	clock.Advance(5 * time.Minute)
	waitCondition(t, 5*time.Second, "periodic fetch #2 done", func() bool {
		return hits.Load() == 2 && eng.AntiLeechMetrics().RuleRefreshesOK == 2
	})
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.2")); !blocked {
		t.Fatal("expected periodic refresh #2 IP to be active")
	}

	blockNext.Store(true)
	clock.WaitForPendingTimers(t, 1)
	clock.Advance(5 * time.Minute)
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	if _, err := eng.RefreshAntiLeechRules(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		close(gateCh)
		t.Fatalf("RefreshAntiLeechRules(shortTimeout) = %v, want DeadlineExceeded", err)
	}
	blockNext.Store(false)
	close(gateCh)

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := eng.RefreshAntiLeechRules(canceledCtx); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed RefreshAntiLeechRules = %v, want ErrEngineClosed", err)
	}
	if err := eng.StopAntiLeechRuleSubscriber(); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed StopAntiLeechRuleSubscriber = %v, want ErrEngineClosed", err)
	}
}

func runRuleSubConcurrentCloseRace(t *testing.T, eng *Engine, alCfg AntiLeechConfig, srvURL string, closedFence *atomic.Bool, postCloseCount *atomic.Int64) {
	t.Helper()
	baseClient := eng.EffectiveClientConfig()
	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error { return stressRuleSubUpdates(eng, baseClient, alCfg, srvURL) })
		_ = n.Go(func(context.Context) error { return stressRuleSubRefresh(ctx, eng) })
		_ = n.Go(func(context.Context) error { return stressRuleSubStopReads(eng) })
		_ = n.Go(func(context.Context) error {
			cErr := eng.CloseContext(ctx)
			closedFence.Store(true)
			return cErr
		})
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent race test failed: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close(idempotent): %v", err)
	}
	if got := postCloseCount.Load(); got != 0 {
		t.Fatalf("HTTP requests fired after CloseContext returned: %d, want 0", got)
	}
}

func assertDeterministicSwapRetry(t *testing.T, eng *Engine, alCfg AntiLeechConfig, srvURL string, gateSecond *atomic.Bool, inFlight <-chan struct{}) {
	t.Helper()
	gateSecond.Store(true)
	var refreshRes AntiLeechRuleRefreshResult
	var refreshErr error
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(gCtx context.Context) error {
			refreshRes, refreshErr = eng.RefreshAntiLeechRules(gCtx)
			return nil
		})
		_ = n.Go(func(context.Context) error {
			<-inFlight
			next := alCfg
			next.RuleSubscribeURLs = []string{srvURL + "/b"}
			next.RuleRefreshInterval = 15 * time.Minute
			_, uErr := eng.UpdateConfig(RuntimeConfigUpdate{
				Client:    eng.EffectiveClientConfig(),
				AntiLeech: next,
			})
			return uErr
		})
		return nil
	}); err != nil {
		t.Fatalf("deterministic swap race failed: %v", err)
	}
	if refreshErr != nil {
		t.Fatalf("RefreshAntiLeechRules during hot-reload swap err = %v, want nil", refreshErr)
	}
	if refreshRes.SubscribedCIDRCount != 1 || len(refreshRes.RuleSubscriptions) != 1 || !strings.HasSuffix(refreshRes.RuleSubscriptions[0].URL, "/b") {
		t.Fatalf("expected RefreshAntiLeechRules to complete on /b subscriber, got %+v", refreshRes)
	}
}

func stressOpenEngineReloads(eng *Engine, baseClient ClientRuntimeConfig, alCfg AntiLeechConfig, srvURL string) error {
	for i := range 25 {
		cfg := alCfg
		if i%2 == 0 {
			cfg.RuleSubscribeURLs = []string{srvURL + "/a"}
		} else {
			cfg.RuleSubscribeURLs = []string{srvURL + "/b"}
		}
		cfg.RuleRefreshInterval = time.Duration(i+1) * time.Minute
		if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: baseClient, AntiLeech: cfg}); err != nil {
			return err
		}
	}
	return nil
}

func stressOpenEngineRefreshes(ctx context.Context, eng *Engine) error {
	for range 25 {
		if _, err := eng.RefreshAntiLeechRules(ctx); err != nil {
			if errors.Is(err, ErrEngineClosed) {
				return fmt.Errorf("unexpected ErrEngineClosed on open engine: %w", err)
			}
			if !errors.Is(err, ErrIllegalState) {
				return err
			}
		}
	}
	return nil
}

func assertOpenEngineReloadRefreshStress(t *testing.T, eng *Engine, alCfg AntiLeechConfig, srvURL string) {
	t.Helper()
	baseClient := eng.EffectiveClientConfig()
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error { return stressOpenEngineReloads(eng, baseClient, alCfg, srvURL) })
		_ = n.Go(func(gCtx context.Context) error { return stressOpenEngineRefreshes(gCtx, eng) })
		return nil
	}); err != nil {
		t.Fatalf("open-engine refresh/reload race failed: %v", err)
	}
}

func TestAntiLeechRuleSub_RefreshRaceWithHotReloadNeverReturnsEngineClosed(t *testing.T) {
	defer verifyNoLeaks(t)

	inFlight := make(chan struct{}, 1)
	var gateSecond atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" && gateSecond.CompareAndSwap(true, false) {
			select {
			case inFlight <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		switch r.URL.Path {
		case "/a":
			_, _ = w.Write([]byte("198.51.100.1\n"))
		case "/b":
			_, _ = w.Write([]byte("203.0.113.2\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/a"}
	alCfg.RuleRefreshInterval = 10 * time.Minute

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	waitCondition(t, 5*time.Second, "initial /a loaded", func() bool {
		return eng.AntiLeechMetrics().RuleRefreshesOK == 1
	})

	assertDeterministicSwapRetry(t, eng, alCfg, srv.URL, &gateSecond, inFlight)
	assertOpenEngineReloadRefreshStress(t, eng, alCfg, srv.URL)
}

func stressRuleSubUpdates(eng *Engine, baseClient ClientRuntimeConfig, alCfg AntiLeechConfig, srvURL string) error {
	for i := range 20 {
		cfg := alCfg
		if i%2 == 0 {
			cfg.RuleSubscribeURLs = []string{srvURL + "/a", srvURL + "/b"}
		} else {
			cfg.RuleSubscribeURLs = []string{srvURL + "/a"}
		}
		cfg.RuleRefreshInterval = time.Duration(i+1) * time.Minute
		if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: baseClient, AntiLeech: cfg}); err != nil && !errors.Is(err, ErrEngineClosed) {
			return err
		}
	}
	return nil
}

func stressRuleSubRefresh(ctx context.Context, eng *Engine) error {
	for range 20 {
		if _, err := eng.RefreshAntiLeechRules(ctx); err != nil && !errors.Is(err, ErrEngineClosed) && !errors.Is(err, ErrIllegalState) {
			return err
		}
	}
	return nil
}

func stressRuleSubStopReads(eng *Engine) error {
	for range 20 {
		_ = eng.AntiLeechBans()
		_ = eng.AntiLeechMetrics()
		if err := eng.StopAntiLeechRuleSubscriber(); err != nil && !errors.Is(err, ErrEngineClosed) {
			return err
		}
	}
	return nil
}

func assertRuleSubHotReloadTransitions(t *testing.T, eng *Engine, alCfg AntiLeechConfig, srvURL string, failAll *atomic.Bool, reqCount *atomic.Int64) {
	t.Helper()
	alCfg.RuleSubscribeURLs = []string{srvURL + "/a", srvURL + "/b"}
	upd, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg})
	if err != nil || !slices.Contains(upd.Applied, keyBTAntiLeechRuleSubscribeURLs) {
		t.Fatalf("UpdateConfig(add /b) = (%+v, %v)", upd, err)
	}
	waitCondition(t, 5*time.Second, "feed /b loaded", func() bool {
		_, b1 := eng.antiLeech.Lookup(net.ParseIP("198.51.100.10"))
		_, b2 := eng.antiLeech.Lookup(net.ParseIP("203.0.113.20"))
		return b1 && b2
	})

	failAll.Store(true)
	alCfg.RuleRefreshInterval = 20 * time.Minute
	upd, err = eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg})
	if err != nil || !slices.Contains(upd.Applied, keyBTAntiLeechRuleRefreshInterval) {
		t.Fatalf("UpdateConfig(interval) = (%+v, %v)", upd, err)
	}
	waitCondition(t, 5*time.Second, "failed refresh after interval change recorded", func() bool {
		return eng.AntiLeechMetrics().RuleRefreshesError >= 2
	})
	if _, b1 := eng.antiLeech.Lookup(net.ParseIP("198.51.100.10")); !b1 {
		t.Fatal("cached /a rule must survive interval reload during outage")
	}
	if _, b2 := eng.antiLeech.Lookup(net.ParseIP("203.0.113.20")); !b2 {
		t.Fatal("cached /b rule must survive interval reload during outage")
	}

	alCfg.RuleSubscribeURLs = []string{srvURL + "/a"}
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}); err != nil {
		t.Fatalf("UpdateConfig(remove /b): %v", err)
	}
	if _, b2 := eng.antiLeech.Lookup(net.ParseIP("203.0.113.20")); b2 {
		t.Fatal("removed /b rule must be cleared immediately")
	}
	if _, b1 := eng.antiLeech.Lookup(net.ParseIP("198.51.100.10")); !b1 {
		t.Fatal("retained /a rule must remain active immediately after removing /b")
	}
	failAll.Store(false)

	if err := eng.StopAntiLeechRuleSubscriber(); err != nil {
		t.Fatalf("StopAntiLeechRuleSubscriber: %v", err)
	}
	if err := eng.StopAntiLeechRuleSubscriber(); err != nil {
		t.Fatalf("StopAntiLeechRuleSubscriber(idempotent): %v", err)
	}
	beforeRestart := reqCount.Load()
	upd, err = eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg})
	if err != nil || len(upd.Applied) != 0 {
		t.Fatalf("UpdateConfig(restart after stop) = (%+v, %v), want zero Applied", upd, err)
	}
	waitCondition(t, 5*time.Second, "subscriber restarted", func() bool {
		return reqCount.Load() > beforeRestart
	})

	alDisabled := alCfg
	alDisabled.Enabled = false
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alDisabled}); err != nil {
		t.Fatalf("UpdateConfig(disable): %v", err)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.10")); blocked {
		t.Fatal("disabling anti-leech must stop blocking subscribed CIDRs")
	}
	if m := eng.AntiLeechMetrics(); m.SubscribedCIDRs != 0 || m.SubscribedPatterns != 0 {
		t.Fatalf("disabled metrics must report 0 subscribed rules, got %+v", m)
	}
}

func TestAntiLeechRuleSub_HotReloadStopAndConcurrentCloseRace(t *testing.T) {
	defer verifyNoLeaks(t)

	var failAll atomic.Bool
	var reqCount atomic.Int64
	var closedFence atomic.Bool
	var postCloseReqs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if closedFence.Load() {
			postCloseReqs.Add(1)
		}
		reqCount.Add(1)
		if failAll.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/a":
			w.Header().Set("ETag", `"a-1"`)
			_, _ = w.Write([]byte("198.51.100.10\n"))
		case "/b":
			w.Header().Set("ETag", `"b-1"`)
			_, _ = w.Write([]byte("203.0.113.20\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/a"}
	alCfg.RuleRefreshInterval = 10 * time.Minute

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	waitCondition(t, 5*time.Second, "feed /a loaded", func() bool {
		_, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.10"))
		return blocked
	})

	assertRuleSubHotReloadTransitions(t, eng, alCfg, srv.URL, &failAll, &reqCount)

	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}); err != nil {
		t.Fatalf("UpdateConfig(re-enable): %v", err)
	}
	runRuleSubConcurrentCloseRace(t, eng, alCfg, srv.URL, &closedFence, &postCloseReqs)
}

func TestAntiLeechRuleSub_BEP27PrivateTorrentPhysicallyExempt(t *testing.T) {
	defer verifyNoLeaks(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"version": 1,
			"blocked_cidrs": ["127.0.0.1/32"],
			"blocked_peer_ids": ["-SBPT"],
			"blocked_client_names": ["SubPTClient"]
		}`))
	}))
	defer srv.Close()

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlPrivDir := mustTestDir(t, t.TempDir())
	dlPubDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(32*1024, 0x7C)
	privBuilt := buildTestTorrent(t, fs, seedDir, "private-sub.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL("passkey=ptsecret"), true)
	pubBuilt := buildTestTorrent(t, fs, seedDir, "public-sub.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	privSeederCl, _, cleanupPrivSeeder := newLoopbackSeederWithIdentity(t, fs, seedDir, privBuilt, "-SBPT01-", "SubPTClient 1.0")
	defer cleanupPrivSeeder()
	pubSeederCl, _, cleanupPubSeeder := newLoopbackPeerWithIdentity(t, fs, seedDir, pubBuilt, "-SBPT01-", "SubPTClient 1.0", false)
	defer cleanupPubSeeder()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.IgnorePrivateIPs = false
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/rules.json"}

	eng, err := NewEngine(Config{
		FS:                      fs,
		Clock:                   sys.NewRealClock(),
		ListenHost:              "127.0.0.1",
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
		AntiLeech:               alCfg,
		AntiLeechHTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	waitCondition(t, 5*time.Second, "subscribed loopback CIDR active", func() bool {
		rng, blocked := eng.antiLeech.Lookup(net.ParseIP("127.0.0.1"))
		return blocked && rng.Description == "subscribed_cidr"
	})

	privTask := makeTestBTTask(t, dlPrivDir, algebraic.None[pathalgDirAlias](), task.StateResolving, privBuilt.metaBlob, nil)
	privCB := newRecordingCallbacks(fs, dlPrivDir, dlPrivDir, true)
	privSess, err := eng.Start(context.Background(), privTask, defaultTestEffectiveOptions(), privCB)
	if err != nil {
		t.Fatalf("Engine.Start(private): %v", err)
	}
	privCB.bindSession(privSess)
	defer func() { _ = privSess.Cancel(context.Background()) }()

	waitCondition(t, 5*time.Second, "private torrent registered", func() bool {
		eng.mu.Lock()
		cl := eng.privateClient
		eng.mu.Unlock()
		if cl == nil {
			return false
		}
		tor, ok := cl.Torrent(privBuilt.infoHash)
		if !ok {
			return false
		}
		tor.AddPeers([]torrent.PeerInfo{{Addr: stubRemoteAddr("127.0.0.1:" + strconv.Itoa(privSeederCl.LocalPort()))}})
		return true
	})
	privCB.waitCompleted(t, 1, 15*time.Second)

	meta, ok := privCB.lastMeta()
	if !ok || len(meta.Files) != 1 {
		t.Fatalf("unexpected private metadata: ok=%v meta=%+v", ok, meta)
	}
	gotSHA, gotSize := readScopedFileSHA256(t, fs, dlPrivDir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSHA != privBuilt.digests["private-sub.bin"] {
		t.Fatalf("private torrent payload mismatch")
	}

	pubTask := makeTestBTTask(t, dlPubDir, algebraic.None[pathalgDirAlias](), task.StateResolving, pubBuilt.metaBlob, nil)
	pubCB := newRecordingCallbacks(fs, dlPubDir, dlPubDir, true)
	pubSess, err := eng.Start(context.Background(), pubTask, defaultTestEffectiveOptions(), pubCB)
	if err != nil {
		t.Fatalf("Engine.Start(public): %v", err)
	}
	defer func() { _ = pubSess.Cancel(context.Background()) }()

	beforeBlocked := eng.AntiLeechMetrics().BlockedConnectionsTotal
	waitCondition(t, 5*time.Second, "public torrent registered", func() bool {
		eng.mu.Lock()
		cl := eng.publicClient
		eng.mu.Unlock()
		if cl == nil {
			return false
		}
		tor, ok := cl.Torrent(pubBuilt.infoHash)
		if !ok {
			return false
		}
		tor.AddPeers([]torrent.PeerInfo{{Addr: stubRemoteAddr("127.0.0.1:" + strconv.Itoa(pubSeederCl.LocalPort()))}})
		return true
	})
	waitCondition(t, 5*time.Second, "public peer blocked by subscribed CIDR", func() bool {
		return eng.AntiLeechMetrics().BlockedConnectionsTotal > beforeBlocked
	})
}

type ruleSubWarnCounter struct {
	warns atomic.Int32
}

func (h *ruleSubWarnCounter) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *ruleSubWarnCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.warns.Add(1)
	}
	return nil
}
func (h *ruleSubWarnCounter) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *ruleSubWarnCounter) WithGroup(_ string) slog.Handler      { return h }

type ruleRefreshOutcome struct {
	res AntiLeechRuleRefreshResult
	err error
}

func assertNewSubRuleRefreshOutcome(t *testing.T, label string, out ruleRefreshOutcome) {
	t.Helper()
	if out.err != nil {
		t.Fatalf("%s: %v", label, out.err)
	}
	if out.res.SubscribedCIDRCount != 1 || len(out.res.RuleSubscriptions) != 1 {
		t.Fatalf("%s unexpected result: %+v", label, out.res)
	}
	st := out.res.RuleSubscriptions[0]
	if !strings.HasSuffix(st.URL, "/new") || st.CIDRCount != 1 || st.LastError != "" {
		t.Fatalf("%s unexpected feed status: %+v", label, st)
	}
}

func newSwitchingRuleSubHTTPClient(oldStarted chan<- struct{}, releaseOld <-chan struct{}) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/old":
				select {
				case oldStarted <- struct{}{}:
				default:
				}
				<-releaseOld
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("198.51.100.0/24\n")),
					Header:     make(http.Header),
				}, nil
			case "/new":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("203.0.113.0/24\n")),
					Header:     make(http.Header),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}
}

func TestAntiLeechRuleSub_SwitchingWindowBlocksRefreshUntilNewSubInstalled(t *testing.T) {
	defer verifyNoLeaks(t)

	oldStarted := make(chan struct{}, 1)
	releaseOld := make(chan struct{})
	var releaseOldOnce sync.Once
	unlockOld := func() { releaseOldOnce.Do(func() { close(releaseOld) }) }

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{"http://rules.example/old"}
	alCfg.RuleRefreshInterval = 6 * time.Hour

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: newSwitchingRuleSubHTTPClient(oldStarted, releaseOld),
	})
	if err != nil {
		unlockOld()
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		unlockOld()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	defer unlockOld()

	select {
	case <-oldStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial /old rule fetch")
	}

	updErrCh := make(chan error, 1)
	nextAlCfg := alCfg
	nextAlCfg.RuleSubscribeURLs = []string{"http://rules.example/new"}
	if err := nursery.Go(func(context.Context) error {
		_, uErr := eng.UpdateConfig(RuntimeConfigUpdate{
			Client:    eng.EffectiveClientConfig(),
			AntiLeech: nextAlCfg,
		})
		updErrCh <- uErr
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(UpdateConfig): %v", err)
	}

	waitCondition(t, 5*time.Second, "UpdateConfig detaches oldSub with ruleSubSwitching=true", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.ruleSub == nil && eng.ruleSubSwitching
	})

	refreshCh := make(chan ruleRefreshOutcome, 1)
	preemptCh := make(chan ruleRefreshOutcome, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		res, rErr := eng.RefreshAntiLeechRules(ctx)
		refreshCh <- ruleRefreshOutcome{res: res, err: rErr}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(RefreshAntiLeechRules): %v", err)
	}
	if err := nursery.Go(func(ctx context.Context) error {
		res, rErr := eng.PreemptRefreshAntiLeechRules(ctx)
		preemptCh <- ruleRefreshOutcome{res: res, err: rErr}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(PreemptRefreshAntiLeechRules): %v", err)
	}

	select {
	case out := <-refreshCh:
		t.Fatalf("RefreshAntiLeechRules returned early during ruleSubSwitching window: %+v", out)
	case out := <-preemptCh:
		t.Fatalf("PreemptRefreshAntiLeechRules returned early during ruleSubSwitching window: %+v", out)
	case <-time.After(40 * time.Millisecond):
	}

	unlockOld()
	if uErr := <-updErrCh; uErr != nil {
		t.Fatalf("UpdateConfig: %v", uErr)
	}
	eng.mu.Lock()
	stillSwitching := eng.ruleSubSwitching
	eng.mu.Unlock()
	if stillSwitching {
		t.Fatal("ruleSubSwitching remained true after UpdateConfig completed")
	}

	assertNewSubRuleRefreshOutcome(t, "RefreshAntiLeechRules", <-refreshCh)
	assertNewSubRuleRefreshOutcome(t, "PreemptRefreshAntiLeechRules", <-preemptCh)
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.42")); !blocked {
		t.Fatal("expected /new CIDR 203.0.113.0/24 to be active after switching")
	}
}

func TestAntiLeechRuleSub_PreemptRefreshPreemptsEarlierPreemptRefresh(t *testing.T) {
	defer verifyNoLeaks(t)

	var (
		attempt       atomic.Int32
		firstCanceled atomic.Bool
	)
	firstEntered := make(chan struct{}, 1)

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch attempt.Add(1) {
			case 1:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("198.51.100.1/32\n")),
					Header:     make(http.Header),
				}, nil
			case 2:
				select {
				case firstEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				firstCanceled.Store(true)
				return nil, r.Context().Err()
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("203.0.113.0/24\n198.51.100.0/24\n")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}

	warnCounter := &ruleSubWarnCounter{}
	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{"http://preempt-rules.example/list"}
	alCfg.RuleRefreshInterval = 6 * time.Hour

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		Logger:              slog.New(warnCounter),
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: httpClient,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	waitCondition(t, 5*time.Second, "initial background rule fetch completed", func() bool {
		return eng.AntiLeechMetrics().RuleRefreshesOK == 1
	})

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	firstCh := make(chan ruleRefreshOutcome, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		res, rErr := eng.PreemptRefreshAntiLeechRules(ctx)
		firstCh <- ruleRefreshOutcome{res: res, err: rErr}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(first PreemptRefreshAntiLeechRules): %v", err)
	}

	select {
	case <-firstEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first PreemptRefreshAntiLeechRules to hang")
	}

	start := time.Now()
	res2, err2 := eng.PreemptRefreshAntiLeechRules(context.Background())
	elapsed := time.Since(start)
	if err2 != nil {
		t.Fatalf("second PreemptRefreshAntiLeechRules: %v", err2)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("second PreemptRefreshAntiLeechRules took %v, want < 500ms", elapsed)
	}

	select {
	case firstOut := <-firstCh:
		if !errors.Is(firstOut.err, context.Canceled) {
			t.Fatalf("first PreemptRefreshAntiLeechRules err = %v, want context.Canceled", firstOut.err)
		}
		if cancelElapsed := time.Since(start); cancelElapsed >= 500*time.Millisecond {
			t.Fatalf("first PreemptRefreshAntiLeechRules canceled in %v, want < 500ms", cancelElapsed)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("first PreemptRefreshAntiLeechRules did not cancel within 500ms")
	}
	if !firstCanceled.Load() {
		t.Fatal("expected first PreemptRefreshAntiLeechRules HTTP request to be canceled")
	}
	if res2.SubscribedCIDRCount != 2 || len(res2.RuleSubscriptions) != 1 || res2.RuleSubscriptions[0].CIDRCount != 2 || res2.RuleSubscriptions[0].LastError != "" {
		t.Fatalf("unexpected second PreemptRefreshAntiLeechRules result: %+v", res2)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.9")); !blocked {
		t.Fatal("expected new CIDR 203.0.113.0/24 to be active")
	}
	if m := eng.AntiLeechMetrics(); m.RuleRefreshesOK != 2 || m.RuleRefreshesError != 0 {
		t.Fatalf("AntiLeechMetrics = (ok=%d err=%d), want (2, 0)", m.RuleRefreshesOK, m.RuleRefreshesError)
	}
	if warns := warnCounter.warns.Load(); warns != 0 {
		t.Fatalf("expected 0 warnings, got %d", warns)
	}
}

func TestAntiLeechRuleSub_PreemptRefreshDoesNotCancelSyncRefresh(t *testing.T) {
	defer verifyNoLeaks(t)

	var (
		attempt      atomic.Int32
		syncCanceled atomic.Bool
	)
	syncEntered := make(chan struct{}, 1)
	releaseSync := make(chan struct{})
	var releaseOnce sync.Once
	unlockSync := func() { releaseOnce.Do(func() { close(releaseSync) }) }

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch attempt.Add(1) {
			case 1:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("198.51.100.1/32\n")),
					Header:     make(http.Header),
				}, nil
			case 2:
				select {
				case syncEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseSync:
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader("198.51.100.10/32\n")),
						Header:     make(http.Header),
					}, nil
				case <-r.Context().Done():
					syncCanceled.Store(true)
					return nil, r.Context().Err()
				}
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("203.0.113.0/24\n198.51.100.0/24\n")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}

	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{"http://sync-rules.example/list"}
	alCfg.RuleRefreshInterval = 6 * time.Hour

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: httpClient,
	})
	if err != nil {
		unlockSync()
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		unlockSync()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	defer unlockSync()

	waitCondition(t, 5*time.Second, "initial background rule fetch completed", func() bool {
		return eng.AntiLeechMetrics().RuleRefreshesOK == 1
	})

	syncCh := make(chan ruleRefreshOutcome, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		res, rErr := eng.RefreshAntiLeechRules(ctx)
		syncCh <- ruleRefreshOutcome{res: res, err: rErr}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(RefreshAntiLeechRules): %v", err)
	}

	select {
	case <-syncEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sync RefreshAntiLeechRules to start")
	}

	preemptCh := make(chan ruleRefreshOutcome, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		res, rErr := eng.PreemptRefreshAntiLeechRules(ctx)
		preemptCh <- ruleRefreshOutcome{res: res, err: rErr}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(PreemptRefreshAntiLeechRules): %v", err)
	}

	select {
	case out := <-syncCh:
		t.Fatalf("sync RefreshAntiLeechRules was unexpectedly canceled or completed early: %+v", out)
	case <-time.After(40 * time.Millisecond):
	}
	if syncCanceled.Load() {
		t.Fatal("PreemptRefreshAntiLeechRules must not cancel synchronous RefreshAntiLeechRules")
	}

	unlockSync()
	syncOut := <-syncCh
	if syncOut.err != nil || syncOut.res.SubscribedCIDRCount != 1 {
		t.Fatalf("sync RefreshAntiLeechRules = (%+v, %v), want 1 CIDR", syncOut.res, syncOut.err)
	}
	preemptOut := <-preemptCh
	if preemptOut.err != nil || preemptOut.res.SubscribedCIDRCount != 2 {
		t.Fatalf("PreemptRefreshAntiLeechRules = (%+v, %v), want 2 CIDRs", preemptOut.res, preemptOut.err)
	}
}

func newMultiFeedPreemptHTTPClient(
	feed0Fails bool,
	feed1Hanging, preemptEntered chan<- struct{},
	feed1Canceled *atomic.Bool,
) *http.Client {
	var feed0Calls atomic.Int32
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/feed0":
				if feed0Calls.Add(1) == 1 {
					if feed0Fails {
						return nil, errors.New("old proxy connection refused")
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader("198.51.100.0/24\npeer_id: -FD01\nclient: Feed0Bad\n")),
						Header:     make(http.Header),
					}, nil
				}
				select {
				case preemptEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			case "/feed1":
				select {
				case feed1Hanging <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				feed1Canceled.Store(true)
				return nil, r.Context().Err()
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}
}

func assertZeroRuleSubStateConsistent(t *testing.T, eng *Engine, warnCounter *ruleSubWarnCounter) {
	t.Helper()
	statuses := eng.AntiLeechBans().RuleSubscriptions
	if len(statuses) != 2 {
		t.Fatalf("RuleSubscriptions len = %d, want 2", len(statuses))
	}
	for i, st := range statuses {
		if st.CIDRCount != 0 || st.PeerIDCount != 0 || st.ClientNameCount != 0 ||
			st.LastError != "" || !st.LastAttemptAt.IsZero() || !st.LastSuccessAt.IsZero() {
			t.Fatalf("feed %d status drifted after preemption: %+v", i, st)
		}
	}
	m := eng.AntiLeechMetrics()
	if m.RuleRefreshesOK != 0 || m.RuleRefreshesError != 0 || m.SubscribedCIDRs != 0 || m.SubscribedPatterns != 0 {
		t.Fatalf("AntiLeechMetrics drifted after preemption: %+v", m)
	}
	cidrs, peerIDs, clients := eng.antiLeech.subscribedCounts()
	if cidrs != 0 || peerIDs != 0 || clients != 0 {
		t.Fatalf("subscribedCounts = (%d, %d, %d), want (0, 0, 0)", cidrs, peerIDs, clients)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.1")); blocked {
		t.Fatal("discarded feed0 CIDR must not be active")
	}
	if warns := warnCounter.warns.Load(); warns != 0 {
		t.Fatalf("preempted background fetch logged %d spurious warnings, want 0", warns)
	}
}

func testMultiFeedPreemptionDiscardsPartial(t *testing.T, feed0Fails bool) {
	defer verifyNoLeaks(t)

	feed1Hanging := make(chan struct{}, 1)
	preemptEntered := make(chan struct{}, 1)
	var feed1Canceled atomic.Bool

	warnCounter := &ruleSubWarnCounter{}
	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{"http://multi-rules.example/feed0", "http://multi-rules.example/feed1"}
	alCfg.RuleRefreshInterval = 6 * time.Hour

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		Logger:              slog.New(warnCounter),
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: newMultiFeedPreemptHTTPClient(feed0Fails, feed1Hanging, preemptEntered, &feed1Canceled),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	select {
	case <-feed1Hanging:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background feed1 fetch to hang")
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	preemptCtx, preemptCancel := context.WithCancel(context.Background())
	defer preemptCancel()

	preemptErrCh := make(chan error, 1)
	if err := nursery.Go(func(context.Context) error {
		_, pErr := eng.PreemptRefreshAntiLeechRules(preemptCtx)
		preemptErrCh <- pErr
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(PreemptRefreshAntiLeechRules): %v", err)
	}

	select {
	case <-preemptEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for preempting caller to enter /feed0")
	}
	preemptCancel()

	select {
	case pErr := <-preemptErrCh:
		if !errors.Is(pErr, context.Canceled) {
			t.Fatalf("canceled PreemptRefreshAntiLeechRules err = %v, want context.Canceled", pErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for canceled PreemptRefreshAntiLeechRules to return")
	}
	if !feed1Canceled.Load() {
		t.Fatal("expected hanging background feed1 fetch to be canceled")
	}

	assertZeroRuleSubStateConsistent(t, eng, warnCounter)
}

func newMultiFeedPartialCancelHTTPClient(feed1SecondEntered chan<- struct{}) *http.Client {
	var feed0Calls, feed1Calls atomic.Int32
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/feed0":
				body := "198.51.100.2/32\n198.51.100.10/32\n"
				if feed0Calls.Add(1) == 1 {
					body = "198.51.100.1/32\n"
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			case "/feed1":
				if feed1Calls.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader("203.0.113.1/32\n")),
						Header:     make(http.Header),
					}, nil
				}
				select {
				case feed1SecondEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}
}

func assertPartialCancelRuleSubState(t *testing.T, eng *Engine, warnCounter *ruleSubWarnCounter) {
	t.Helper()
	statuses := eng.AntiLeechBans().RuleSubscriptions
	if len(statuses) != 2 || statuses[0].CIDRCount != 2 || statuses[0].LastError != "" || statuses[1].CIDRCount != 1 || statuses[1].LastError != "" {
		t.Fatalf("unexpected statuses after partial caller cancel: %+v", statuses)
	}
	m := eng.AntiLeechMetrics()
	if m.RuleRefreshesOK != 3 || m.RuleRefreshesError != 0 || m.SubscribedCIDRs != 3 {
		t.Fatalf("unexpected metrics after partial caller cancel: %+v", m)
	}
	cidrs, peerIDs, clients := eng.antiLeech.subscribedCounts()
	if cidrs != 3 || peerIDs != 0 || clients != 0 {
		t.Fatalf("subscribedCounts = (%d, %d, %d), want (3, 0, 0)", cidrs, peerIDs, clients)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.2")); !blocked {
		t.Fatal("expected partially committed feed0 new CIDR to be active")
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.10")); !blocked {
		t.Fatal("expected partially committed feed0 second CIDR to be active")
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("198.51.100.1")); blocked {
		t.Fatal("expected replaced feed0 old CIDR to be removed")
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.1")); !blocked {
		t.Fatal("expected retained feed1 CIDR to remain active")
	}
	if warns := warnCounter.warns.Load(); warns != 0 {
		t.Fatalf("expected 0 warnings, got %d", warns)
	}
}

func testMultiFeedCallerCancelCommitsPartialConsistently(t *testing.T) {
	defer verifyNoLeaks(t)

	feed1SecondEntered := make(chan struct{}, 1)
	warnCounter := &ruleSubWarnCounter{}
	fs := osfs.NewScopedFS()
	clock := newPersistFakeClock(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{"http://multi-rules.example/feed0", "http://multi-rules.example/feed1"}
	alCfg.RuleRefreshInterval = 6 * time.Hour

	eng, err := NewEngine(Config{
		FS:                  fs,
		Clock:               clock,
		Logger:              slog.New(warnCounter),
		AntiLeech:           alCfg,
		AntiLeechHTTPClient: newMultiFeedPartialCancelHTTPClient(feed1SecondEntered),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	waitCondition(t, 5*time.Second, "initial 2 feeds loaded", func() bool {
		return eng.AntiLeechMetrics().RuleRefreshesOK == 2
	})

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	callCtx, callCancel := context.WithCancel(context.Background())
	defer callCancel()
	if err := nursery.Go(func(ctx context.Context) error {
		select {
		case <-feed1SecondEntered:
			callCancel()
		case <-ctx.Done():
		}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(cancel helper): %v", err)
	}

	if _, err := eng.RefreshAntiLeechRules(callCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RefreshAntiLeechRules(partial cancel) err = %v, want context.Canceled", err)
	}
	assertPartialCancelRuleSubState(t, eng, warnCounter)
}

func TestAntiLeechRuleSub_MultiFeedPreemptionConsistency(t *testing.T) {
	t.Run("Feed0Succeeds", func(t *testing.T) {
		testMultiFeedPreemptionDiscardsPartial(t, false)
	})
	t.Run("Feed0Fails", func(t *testing.T) {
		testMultiFeedPreemptionDiscardsPartial(t, true)
	})
	t.Run("CallerCancelPartialCommitConsistent", testMultiFeedCallerCancelCommitsPartialConsistently)
}
