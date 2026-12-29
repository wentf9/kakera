package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
)

type fakeBTAntiLeechStore struct {
	mu            sync.Mutex
	bansResp      BTAntiLeechBansResponse
	bansErr       error
	manualEntry   BTBanEntryDTO
	manualErr     error
	lastManualReq ManualBTBanRequest
	unbanRemoved  bool
	unbanErr      error
	lastUnbanPfx  string
	unbanCalls    int
	clearCount    int
	clearErr      error
	clearCalls    int
	refreshResp   RefreshBTRulesResponse
	refreshErr    error
	refreshCalls  int
	sawDeadline   time.Time
}

func (s *fakeBTAntiLeechStore) GetBans(ctx context.Context) (BTAntiLeechBansResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		s.sawDeadline = dl
	}
	return s.bansResp, s.bansErr
}

func (s *fakeBTAntiLeechStore) ManualBan(ctx context.Context, req ManualBTBanRequest) (BTBanEntryDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		s.sawDeadline = dl
	}
	s.lastManualReq = req
	return s.manualEntry, s.manualErr
}

func (s *fakeBTAntiLeechStore) Unban(ctx context.Context, prefix string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		s.sawDeadline = dl
	}
	s.unbanCalls++
	s.lastUnbanPfx = prefix
	return s.unbanRemoved, s.unbanErr
}

func (s *fakeBTAntiLeechStore) ClearBans(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		s.sawDeadline = dl
	}
	s.clearCalls++
	return s.clearCount, s.clearErr
}

func (s *fakeBTAntiLeechStore) RefreshRules(ctx context.Context) (RefreshBTRulesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		s.sawDeadline = dl
	}
	s.refreshCalls++
	return s.refreshResp, s.refreshErr
}

func TestHandler_BTBansAuthAndNotConfigured(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := newHandlerWithBackend(Config{
		Secret: secret.New("bt-bans-secret"),
	}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	for _, tc := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, "/kakera/api/v1/bt/bans", ""},
		{http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.1"}`},
		{http.MethodDelete, "/kakera/api/v1/bt/bans?all=true", ""},
		{http.MethodPost, "/kakera/api/v1/bt/rules/refresh", ""},
	} {
		unauth := doAPIReq(t, h, tc.method, tc.target, tc.body, nil)
		if unauth.Code != http.StatusUnauthorized {
			t.Fatalf("unauthed %s %s = %d, want 401", tc.method, tc.target, unauth.Code)
		}
		wrong := doAPIReq(t, h, tc.method, tc.target, tc.body, map[string]string{"Authorization": "Bearer wrong"})
		if wrong.Code != http.StatusUnauthorized {
			t.Fatalf("wrong token %s %s = %d, want 401", tc.method, tc.target, wrong.Code)
		}
		legacyHdr := doAPIReq(t, h, tc.method, tc.target, tc.body, map[string]string{"X-Kakera-Token": "bt-bans-secret"})
		if legacyHdr.Code != http.StatusUnauthorized {
			t.Fatalf("legacy token header %s %s = %d, want 401", tc.method, tc.target, legacyHdr.Code)
		}
		hdr := map[string]string{"Authorization": "Bearer bt-bans-secret"}
		notCfg := doAPIReq(t, h, tc.method, tc.target, tc.body, hdr)
		if notCfg.Code != http.StatusNotImplemented || !strings.Contains(notCfg.Body.String(), `"code":"`+CodeNotConfigured+`"`) {
			t.Fatalf("nil store %s %s = (%d, %q), want 501 %s", tc.method, tc.target, notCfg.Code, notCfg.Body.String(), CodeNotConfigured)
		}
	}
}

func TestHandler_GetBTBansStatesAndNonNilSlice(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeBTAntiLeechStore{}
	h, err := newHandlerWithBackend(Config{BTAntiLeechStore: store}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	store.bansResp = BTAntiLeechBansResponse{
		BTEnabled:        false,
		AntiLeechEnabled: false,
		Mode:             "",
		Bans:             nil,
	}
	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/bt/bans", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"bans":[]`) || !strings.Contains(rec.Body.String(), `"rule_subscriptions":[]`) {
		t.Fatalf("disabled GET /kakera/api/v1/bt/bans = (%d, %q)", rec.Code, rec.Body.String())
	}
	var got BTAntiLeechBansResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &got)
	if got.BTEnabled || got.AntiLeechEnabled || got.Mode != "" || got.StaticBlockedCount != 0 || got.StallPausedCount != 0 ||
		got.SubscribedCIDRCount != 0 || got.SubscribedPeerIDCount != 0 || got.SubscribedClientNameCount != 0 ||
		got.Bans == nil || len(got.Bans) != 0 || got.RuleSubscriptions == nil || len(got.RuleSubscriptions) != 0 {
		t.Fatalf("unexpected disabled response: %+v", got)
	}

	store.bansResp = BTAntiLeechBansResponse{
		BTEnabled:        true,
		AntiLeechEnabled: false,
		Mode:             "log_only",
		Bans:             nil,
	}
	rec = doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/bt/bans", "", nil)
	mustDecodeJSON(t, rec.Body.Bytes(), &got)
	if !got.BTEnabled || got.AntiLeechEnabled || got.Mode != "log_only" || got.Bans == nil || len(got.Bans) != 0 {
		t.Fatalf("unexpected bt-only response: %+v", got)
	}

	store.bansResp = BTAntiLeechBansResponse{
		BTEnabled:          true,
		AntiLeechEnabled:   true,
		Mode:               "ban",
		StaticBlockedCount: 2,
		StallPausedCount:   1,
		Bans: []BTBanEntryDTO{{
			Prefix:        "203.0.113.10/32",
			Source:        "auto",
			Reason:        "peer_id",
			Rule:          "builtin:-XL",
			PeerID:        "-XL0012-abcdef",
			ClientName:    "XunLei",
			InfoHash:      strings.Repeat("0a", 20),
			UploadedBytes: 4096,
			BannedAt:      "2026-12-19T07:00:00.123456789Z",
			ExpiresAt:     "2026-12-20T07:00:00.123456789Z",
		}},
	}
	wantDL := time.Now().Add(time.Hour).Truncate(time.Second)
	reqCtx, cancel := context.WithDeadline(context.Background(), wantDL)
	defer cancel()
	req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/kakera/api/v1/bt/bans", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET active bans = (%d, %q)", w.Code, w.Body.String())
	}
	mustDecodeJSON(t, w.Body.Bytes(), &got)
	if len(got.Bans) != 1 || got.Bans[0].BannedAt != "2026-12-19T07:00:00.123456789Z" || !store.sawDeadline.Equal(wantDL) {
		t.Fatalf("active GET mismatch: resp=%+v deadline=%v want=%v", got, store.sawDeadline, wantDL)
	}

	store.bansErr = fmt.Errorf("wrap: %w", engine.ErrEngineClosed)
	closedRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/bt/bans", "", nil)
	if closedRec.Code != http.StatusServiceUnavailable || !strings.Contains(closedRec.Body.String(), `"code":"`+CodeEngineClosed+`"`) {
		t.Fatalf("closed GET = (%d, %q), want 503 %s", closedRec.Code, closedRec.Body.String(), CodeEngineClosed)
	}
}

func TestHandler_PostBTRulesRefreshResponsesAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeBTAntiLeechStore{}
	h, err := newHandlerWithBackend(Config{BTAntiLeechStore: store}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	store.refreshResp = RefreshBTRulesResponse{RuleSubscriptions: nil}
	emptyRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", "", nil)
	if emptyRec.Code != http.StatusOK || !strings.Contains(emptyRec.Body.String(), `"rule_subscriptions":[]`) {
		t.Fatalf("empty refresh POST = (%d, %q)", emptyRec.Code, emptyRec.Body.String())
	}

	store.refreshResp = RefreshBTRulesResponse{
		SubscribedCIDRCount:       12,
		SubscribedPeerIDCount:     3,
		SubscribedClientNameCount: 4,
		RuleSubscriptions: []BTAntiLeechRuleSubscriptionDTO{{
			URL:             "https://rules.example/list.txt",
			CIDRCount:       12,
			PeerIDCount:     3,
			ClientNameCount: 4,
			LastAttemptAt:   "2026-12-22T10:00:00Z",
			LastSuccessAt:   "2026-12-22T10:00:00Z",
			NotModified:     true,
		}},
	}
	wantDL := time.Now().Add(time.Hour).Truncate(time.Second)
	reqCtx, cancel := context.WithDeadline(context.Background(), wantDL)
	defer cancel()
	req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("populated refresh POST = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	var got RefreshBTRulesResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &got)
	if got.SubscribedCIDRCount != 12 || got.SubscribedPeerIDCount != 3 || got.SubscribedClientNameCount != 4 ||
		len(got.RuleSubscriptions) != 1 || !got.RuleSubscriptions[0].NotModified || !store.sawDeadline.Equal(wantDL) {
		t.Fatalf("refresh response mismatch: got=%+v deadline=%v want=%v", got, store.sawDeadline, wantDL)
	}

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"illegal_state", fmt.Errorf("disabled: %w", engine.ErrIllegalState), http.StatusConflict, CodeIllegalState},
		{"engine_closed", fmt.Errorf("closed: %w", engine.ErrEngineClosed), http.StatusServiceUnavailable, CodeEngineClosed},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, CodeRequestTimeout},
	} {
		store.refreshErr = tc.err
		r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/bt/rules/refresh", "", nil)
		if r.Code != tc.wantStatus || !strings.Contains(r.Body.String(), `"code":"`+tc.wantCode+`"`) {
			t.Errorf("POST refresh (%s) = (%d, %q), want %d %s", tc.name, r.Code, r.Body.String(), tc.wantStatus, tc.wantCode)
		}
	}
}

func TestHandler_PostBTBanValidationAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeBTAntiLeechStore{
		manualEntry: BTBanEntryDTO{
			Prefix:    "203.0.113.5/32",
			Source:    "manual",
			Reason:    "manual",
			Rule:      "abuse",
			BannedAt:  "2026-12-19T07:00:00Z",
			ExpiresAt: "2026-12-19T08:00:00Z",
		},
	}
	h, err := newHandlerWithBackend(Config{
		BTAntiLeechStore: store,
		MaxBodyBytes:     256,
	}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	okRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.5","ttl":"1h","reason":"abuse"}`, nil)
	if okRec.Code != http.StatusOK {
		t.Fatalf("POST valid = (%d, %q), want 200", okRec.Code, okRec.Body.String())
	}
	var got BTBanEntryDTO
	mustDecodeJSON(t, okRec.Body.Bytes(), &got)
	if got.Prefix != "203.0.113.5/32" || store.lastManualReq.TTL != "1h" || store.lastManualReq.Reason != "abuse" {
		t.Fatalf("unexpected POST result: dto=%+v req=%+v", got, store.lastManualReq)
	}

	nilBodyReq := httptest.NewRequest(http.MethodPost, "/kakera/api/v1/bt/bans", nil)
	nilBodyReq.Header.Set("Content-Type", "application/json")
	nilBodyRec := httptest.NewRecorder()
	h.ServeHTTP(nilBodyRec, nilBodyReq)
	if nilBodyRec.Code != http.StatusBadRequest {
		t.Fatalf("nil body POST = %d, want 400", nilBodyRec.Code)
	}

	badBodies := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"array", `[]`},
		{"unknown_field", `{"prefix":"203.0.113.5","extra":1}`},
		{"dup_key", `{"prefix":"203.0.113.5","prefix":"203.0.113.6"}`},
		{"malformed_secret_echo", `{"prefix":"203.0.113.5", badtoken123`},
		{"oversized", `{"prefix":"203.0.113.5","reason":"` + strings.Repeat("x", 300) + `"}`},
		{"missing_prefix", `{"ttl":"10m"}`},
		{"blank_prefix", `{"prefix":"   "}`},
		{"blank_ttl", `{"prefix":"203.0.113.5","ttl":"   "}`},
		{"padded_ttl", `{"prefix":"203.0.113.5","ttl":" 1h "}`},
		{"newline_ttl", `{"prefix":"203.0.113.5","ttl":"1h\n"}`},
		{"zero_ttl", `{"prefix":"203.0.113.5","ttl":"0s"}`},
		{"neg_ttl", `{"prefix":"203.0.113.5","ttl":"-1m"}`},
		{"bad_ttl", `{"prefix":"203.0.113.5","ttl":"soon"}`},
	}
	for _, tc := range badBodies {
		var hdr map[string]string
		if tc.body == "" {
			hdr = map[string]string{"Content-Type": "application/json"}
		}
		rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/bt/bans", tc.body, hdr)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"`+CodeBadRequest+`"`) {
			t.Errorf("POST %s = (%d, %q), want 400 %s", tc.name, rec.Code, rec.Body.String(), CodeBadRequest)
		}
		if tc.name == "malformed_secret_echo" && strings.Contains(rec.Body.String(), "badtoken123") {
			t.Errorf("POST malformed JSON echoed raw token: %q", rec.Body.String())
		}
	}

	store.manualErr = fmt.Errorf("%w: padded prefix", ErrBadRequest)
	padRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":" 203.0.113.5 "}`, nil)
	if padRec.Code != http.StatusBadRequest || store.lastManualReq.Prefix != " 203.0.113.5 " {
		t.Fatalf("padded POST = (%d, got=%q), want 400 with raw untrimmed prefix", padRec.Code, store.lastManualReq.Prefix)
	}

	store.manualErr = fmt.Errorf("disabled: %w", engine.ErrIllegalState)
	disRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.5"}`, nil)
	if disRec.Code != http.StatusConflict || !strings.Contains(disRec.Body.String(), `"code":"`+CodeIllegalState+`"`) {
		t.Fatalf("disabled POST = (%d, %q), want 409 %s", disRec.Code, disRec.Body.String(), CodeIllegalState)
	}
	store.manualErr = fmt.Errorf("closed: %w", engine.ErrEngineClosed)
	closedRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/bt/bans", `{"prefix":"203.0.113.5"}`, nil)
	if closedRec.Code != http.StatusServiceUnavailable || !strings.Contains(closedRec.Body.String(), `"code":"`+CodeEngineClosed+`"`) {
		t.Fatalf("closed POST = (%d, %q), want 503 %s", closedRec.Code, closedRec.Body.String(), CodeEngineClosed)
	}
}

func TestHandler_DeleteBTBansQueryValidationAndResponses(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeBTAntiLeechStore{unbanRemoved: true, clearCount: 3}
	h, err := newHandlerWithBackend(Config{BTAntiLeechStore: store}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	badTargets := []string{
		"/kakera/api/v1/bt/bans",
		"/kakera/api/v1/bt/bans?prefix=203.0.113.1&all=true",
		"/kakera/api/v1/bt/bans?prefix=&all=true",
		"/kakera/api/v1/bt/bans?prefix=203.0.113.1&all=false",
		"/kakera/api/v1/bt/bans?all=true&foo=bar",
		"/kakera/api/v1/bt/bans?prfix=203.0.113.1&all=true",
		"/kakera/api/v1/bt/bans?prefix=203.0.113.1&prefix=203.0.113.2",
		"/kakera/api/v1/bt/bans?all=true&all=true",
		"/kakera/api/v1/bt/bans?all=false",
		"/kakera/api/v1/bt/bans?all=1",
		"/kakera/api/v1/bt/bans?all=TRUE",
		"/kakera/api/v1/bt/bans?all=",
		"/kakera/api/v1/bt/bans?prefix=",
		"/kakera/api/v1/bt/bans?prefix=%zz",
		"/kakera/api/v1/bt/bans?all=true&bad=%zz",
		"/kakera/api/v1/bt/bans?prefix=not-an-ip",
		"/kakera/api/v1/bt/bans?prefix=203.0.113.0%2F24",
		"/kakera/api/v1/bt/bans?prefix=2001%3Adb8%3A%3A%2F48",
		"/kakera/api/v1/bt/bans?prefix=%3A%3Affff%3A1.2.3.4%2F96",
		"/kakera/api/v1/bt/bans?prefix=fe80%3A%3A1%25eth0",
		"/kakera/api/v1/bt/bans?prefix=%20203.0.113.1",
		"/kakera/api/v1/bt/bans?prefix=203.0.113.1%0A",
	}
	for _, target := range badTargets {
		rec := doAPIReq(t, h, http.MethodDelete, target, "", nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"`+CodeBadRequest+`"`) {
			t.Errorf("DELETE %s = (%d, %q), want 400 %s", target, rec.Code, rec.Body.String(), CodeBadRequest)
		}
	}
	if store.unbanCalls != 0 || store.clearCalls != 0 {
		t.Fatalf("invalid DELETE requests must not invoke store (unban=%d clear=%d)", store.unbanCalls, store.clearCalls)
	}

	for _, tc := range []struct {
		query string
		want  string
	}{
		{"?prefix=2001%3Adb8%3A%3A%2F64", "2001:db8::/64"},
		{"?prefix=203.0.113.9%2F32", "203.0.113.9/32"},
		{"?prefix=%3A%3Affff%3A203.0.113.9%2F128", "::ffff:203.0.113.9/128"},
	} {
		rec := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/bt/bans"+tc.query, "", nil)
		if rec.Code != http.StatusOK || store.lastUnbanPfx != tc.want {
			t.Fatalf("DELETE %s = (%d, %q, pfx=%q), want 200 %q", tc.query, rec.Code, rec.Body.String(), store.lastUnbanPfx, tc.want)
		}
		var resp UnbanBTResponse
		mustDecodeJSON(t, rec.Body.Bytes(), &resp)
		if !resp.Removed {
			t.Fatalf("DELETE %s removed=false, want true", tc.query)
		}
	}

	clearRec := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/bt/bans?all=true", "", nil)
	var clearResp ClearBTBansResponse
	mustDecodeJSON(t, clearRec.Body.Bytes(), &clearResp)
	if clearRec.Code != http.StatusOK || clearResp.Cleared != 3 {
		t.Fatalf("DELETE ?all=true = (%d, %+v), want 200 cleared=3", clearRec.Code, clearResp)
	}

	store.unbanRemoved = false
	store.clearCount = 0
	noMatchRec := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/bt/bans?prefix=203.0.113.1", "", nil)
	if noMatchRec.Code != http.StatusOK || !strings.Contains(noMatchRec.Body.String(), `"removed":false`) {
		t.Fatalf("idempotent DELETE ?prefix = (%d, %q), want 200 removed=false", noMatchRec.Code, noMatchRec.Body.String())
	}
	emptyClearRec := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/bt/bans?all=true", "", nil)
	if emptyClearRec.Code != http.StatusOK || !strings.Contains(emptyClearRec.Body.String(), `"cleared":0`) {
		t.Fatalf("idempotent DELETE ?all=true = (%d, %q), want 200 cleared=0", emptyClearRec.Code, emptyClearRec.Body.String())
	}

	store.unbanErr = fmt.Errorf("closed: %w", engine.ErrEngineClosed)
	store.clearErr = fmt.Errorf("closed: %w", engine.ErrEngineClosed)
	for _, target := range []string{"/kakera/api/v1/bt/bans?prefix=203.0.113.1", "/kakera/api/v1/bt/bans?all=true"} {
		rec := doAPIReq(t, h, http.MethodDelete, target, "", nil)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"`+CodeEngineClosed+`"`) {
			t.Fatalf("closed DELETE %s = (%d, %q), want 503 %s", target, rec.Code, rec.Body.String(), CodeEngineClosed)
		}
	}
}

func TestHandler_BTAntiLeechPrometheusMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	nilH, err := newHandlerWithBackend(Config{EnableMetrics: true}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend(nil): %v", err)
	}
	defer func() { _ = nilH.Shutdown(context.Background()) }()
	nilBody := doAPIReq(t, nilH, http.MethodGet, "/metrics", "", nil).Body.String()
	for _, line := range []string{
		"# TYPE kakera_bt_anti_leech_active_bans gauge",
		"kakera_bt_anti_leech_active_bans 0",
		"# TYPE kakera_bt_anti_leech_static_blocked_cidrs gauge",
		"kakera_bt_anti_leech_static_blocked_cidrs 0",
		"# TYPE kakera_bt_anti_leech_subscribed_cidrs gauge",
		"kakera_bt_anti_leech_subscribed_cidrs 0",
		"# TYPE kakera_bt_anti_leech_subscribed_patterns gauge",
		"kakera_bt_anti_leech_subscribed_patterns 0",
		"# TYPE kakera_bt_anti_leech_tracked_peers gauge",
		"kakera_bt_anti_leech_tracked_peers 0",
		"# TYPE kakera_bt_anti_leech_stall_paused_torrents gauge",
		"kakera_bt_anti_leech_stall_paused_torrents 0",
		"# TYPE kakera_bt_anti_leech_blocked_connections_total counter",
		"kakera_bt_anti_leech_blocked_connections_total 0",
		"# TYPE kakera_bt_anti_leech_stall_pauses_total counter",
		"kakera_bt_anti_leech_stall_pauses_total 0",
		"# TYPE kakera_bt_anti_leech_bans_total counter",
		`kakera_bt_anti_leech_bans_total{reason="peer_id"} 0`,
		`kakera_bt_anti_leech_bans_total{reason="client_name"} 0`,
		`kakera_bt_anti_leech_bans_total{reason="progress_rewind"} 0`,
		`kakera_bt_anti_leech_bans_total{reason="progress_stall"} 0`,
		`kakera_bt_anti_leech_bans_total{reason="excessive_upload"} 0`,
		`kakera_bt_anti_leech_bans_total{reason="manual"} 0`,
		"# TYPE kakera_bt_anti_leech_observed_total counter",
		`kakera_bt_anti_leech_observed_total{reason="peer_id"} 0`,
		`kakera_bt_anti_leech_observed_total{reason="client_name"} 0`,
		`kakera_bt_anti_leech_observed_total{reason="progress_rewind"} 0`,
		`kakera_bt_anti_leech_observed_total{reason="progress_stall"} 0`,
		`kakera_bt_anti_leech_observed_total{reason="excessive_upload"} 0`,
		`kakera_bt_anti_leech_observed_total{reason="stall_pause"} 0`,
		"# TYPE kakera_bt_anti_leech_rule_refreshes_total counter",
		`kakera_bt_anti_leech_rule_refreshes_total{result="ok"} 0`,
		`kakera_bt_anti_leech_rule_refreshes_total{result="error"} 0`,
		"# TYPE kakera_bt_anti_leech_persist_errors_total counter",
		"kakera_bt_anti_leech_persist_errors_total 0",
	} {
		if !strings.Contains(nilBody, line) {
			t.Errorf("nil /metrics missing %q", line)
		}
	}

	h, err := newHandlerWithBackend(Config{
		EnableMetrics: true,
		BTAntiLeechMetricsFunc: func() BTAntiLeechMetricsSnapshot {
			return BTAntiLeechMetricsSnapshot{
				ActiveBans:              -2,
				StaticBlockedCIDRs:      3,
				SubscribedCIDRs:         -4,
				SubscribedPatterns:      21,
				TrackedPeers:            4,
				StallPausedTorrents:     5,
				BlockedConnectionsTotal: 6,
				StallPausesTotal:        7,
				BansPeerID:              8,
				BansClientName:          9,
				BansProgressRewind:      10,
				BansProgressStall:       11,
				BansExcessiveUpload:     12,
				BansManual:              13,
				ObservedPeerID:          14,
				ObservedClientName:      15,
				ObservedProgressRewind:  16,
				ObservedProgressStall:   17,
				ObservedExcessiveUpload: 18,
				ObservedStallPause:      19,
				RuleRefreshesOK:         22,
				RuleRefreshesError:      23,
				PersistErrorsTotal:      24,
			}
		},
	}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend(populated): %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()
	body := doAPIReq(t, h, http.MethodGet, "/metrics", "", nil).Body.String()
	for _, line := range []string{
		"kakera_bt_anti_leech_active_bans 0",
		"kakera_bt_anti_leech_static_blocked_cidrs 3",
		"kakera_bt_anti_leech_subscribed_cidrs 0",
		"kakera_bt_anti_leech_subscribed_patterns 21",
		"kakera_bt_anti_leech_tracked_peers 4",
		"kakera_bt_anti_leech_stall_paused_torrents 5",
		"kakera_bt_anti_leech_blocked_connections_total 6",
		"kakera_bt_anti_leech_stall_pauses_total 7",
		`kakera_bt_anti_leech_bans_total{reason="peer_id"} 8`,
		`kakera_bt_anti_leech_bans_total{reason="client_name"} 9`,
		`kakera_bt_anti_leech_bans_total{reason="progress_rewind"} 10`,
		`kakera_bt_anti_leech_bans_total{reason="progress_stall"} 11`,
		`kakera_bt_anti_leech_bans_total{reason="excessive_upload"} 12`,
		`kakera_bt_anti_leech_bans_total{reason="manual"} 13`,
		`kakera_bt_anti_leech_observed_total{reason="peer_id"} 14`,
		`kakera_bt_anti_leech_observed_total{reason="client_name"} 15`,
		`kakera_bt_anti_leech_observed_total{reason="progress_rewind"} 16`,
		`kakera_bt_anti_leech_observed_total{reason="progress_stall"} 17`,
		`kakera_bt_anti_leech_observed_total{reason="excessive_upload"} 18`,
		`kakera_bt_anti_leech_observed_total{reason="stall_pause"} 19`,
		`kakera_bt_anti_leech_rule_refreshes_total{result="ok"} 22`,
		`kakera_bt_anti_leech_rule_refreshes_total{result="error"} 23`,
		"kakera_bt_anti_leech_persist_errors_total 24",
	} {
		if !strings.Contains(body, line) {
			t.Errorf("populated /metrics missing %q", line)
		}
	}
}

func TestHandler_BTBansDeleteRejectsInvalidPrefixBeforeStoreCall(t *testing.T) {
	defer goleak.VerifyNone(t)

	store := &fakeBTAntiLeechStore{
		unbanErr: fmt.Errorf("%w: bt disabled", engine.ErrIllegalState),
	}
	h, err := newHandlerWithBackend(Config{
		BTAntiLeechStore: store,
	}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	for _, bad := range []string{
		"/kakera/api/v1/bt/bans?prefix=not-an-ip",
		"/kakera/api/v1/bt/bans?prefix=203.0.113.0%2F24",
		"/kakera/api/v1/bt/bans?prefix=2001:db8::1%2F48",
		"/kakera/api/v1/bt/bans?prefix=fe80::1%25eth0",
	} {
		rec := doAPIReq(t, h, http.MethodDelete, bad, "", nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("DELETE %s status = %d, want 400 (body=%s)", bad, rec.Code, rec.Body.String())
		}
	}
	if store.unbanCalls != 0 {
		t.Fatalf("invalid DELETE prefixes invoked store.Unban %d times, want 0", store.unbanCalls)
	}
}
