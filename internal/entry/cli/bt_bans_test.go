package cli_test

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

func TestBTBansActionKindFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.BTBansActionKind
	if zero != cli.BTBansActionInvalid {
		t.Fatalf("zero BTBansActionKind = %v, want BTBansActionInvalid", zero)
	}
	if zero.IsValid() {
		t.Fatal("zero BTBansActionKind must not be valid")
	}
	if got := zero.String(); got != "invalid" {
		t.Fatalf("BTBansActionInvalid.String() = %q, want %q", got, "invalid")
	}

	unknown := cli.BTBansActionKind(99)
	if unknown.IsValid() || unknown.String() != "invalid" {
		t.Fatalf("out-of-range BTBansActionKind = (valid=%v, str=%q), want (false, invalid)", unknown.IsValid(), unknown.String())
	}

	cases := []struct {
		kind cli.BTBansActionKind
		want string
	}{
		{cli.BTBansActionList, "ls"},
		{cli.BTBansActionAdd, "add"},
		{cli.BTBansActionRemove, "rm"},
		{cli.BTBansActionClear, "clear"},
		{cli.BTBansActionRefresh, "refresh"},
	}
	for _, tc := range cases {
		if !tc.kind.IsValid() || tc.kind.String() != tc.want {
			t.Fatalf("%v = (valid=%v, str=%q), want (true, %q)", tc.kind, tc.kind.IsValid(), tc.kind.String(), tc.want)
		}
	}
}

func TestParseArgsBTBansListAndHelp(t *testing.T) {
	defer goleak.VerifyNone(t)

	listCases := [][]string{
		{"bt-bans"},
		{"bt-bans", "ls"},
		{"bt-bans", "list"},
		{"bt-bans", "--json"},
		{"bt-bans", "--api-url", "http://127.0.0.1:6801", "--token", "sec", "--color", "never"},
		{"bt-bans", "ls", "--json"},
		{"bt-bans", "list", "--color", "always"},
		{"bt-bans", "--"},
	}
	for _, args := range listCases {
		cmd, err := cli.ParseArgs(args)
		if err != nil {
			t.Fatalf("ParseArgs(%v) error: %v", args, err)
		}
		if cmd.Kind != cli.CommandBTBans || cmd.BTBans.Action != cli.BTBansActionList {
			t.Fatalf("ParseArgs(%v) = (kind=%v, action=%v), want (bt-bans, ls)", args, cmd.Kind, cmd.BTBans.Action)
		}
	}

	helpCases := [][]string{
		{"bt-bans", "--help"},
		{"bt-bans", "-h"},
		{"bt-bans", "-help"},
		{"bt-bans", "ls", "--help"},
		{"bt-bans", "add", "--help"},
		{"bt-bans", "rm", "-h"},
		{"bt-bans", "clear", "--help"},
		{"bt-bans", "refresh", "--help"},
		{"help", "bt-bans"},
	}
	for _, args := range helpCases {
		cmd, err := cli.ParseArgs(args)
		if err != nil {
			t.Fatalf("ParseArgs(%v) error: %v", args, err)
		}
		if cmd.Kind != cli.CommandHelp || cmd.HelpTopic != "bt-bans" {
			t.Fatalf("ParseArgs(%v) = (kind=%v, topic=%q), want (help, bt-bans)", args, cmd.Kind, cmd.HelpTopic)
		}
	}
}

func TestParseArgsBTBansAddRemoveClearRefresh(t *testing.T) {
	defer goleak.VerifyNone(t)

	validPrefixes := []string{
		"203.0.113.10",
		"203.0.113.10/32",
		"2001:db8::1",
		"2001:db8::/64",
		"2001:db8::/96",
		"2001:db8::1/128",
		"::ffff:203.0.113.10",
		"::ffff:203.0.113.10/128",
	}
	for _, pfx := range validPrefixes {
		cmd, err := cli.ParseArgs([]string{"bt-bans", "add", pfx, "--ttl", "45m", "--reason", "leecher peer", "--json"})
		if err != nil {
			t.Fatalf("ParseArgs(add %s) error: %v", pfx, err)
		}
		if cmd.Kind != cli.CommandBTBans || cmd.BTBans.Action != cli.BTBansActionAdd || cmd.BTBans.Prefix != pfx || !cmd.BTBans.Client.JSON {
			t.Fatalf("unexpected add parse for %s: %+v", pfx, cmd.BTBans)
		}
		ttl, ok := cmd.BTBans.TTL.Get()
		if !ok || ttl.Std() != 45*time.Minute {
			t.Fatalf("TTL = (%v, %v), want 45m", ttl, ok)
		}
		assertOptionEqual(t, "Reason", cmd.BTBans.Reason, "leecher peer")
	}

	aliasCases := []struct {
		args       []string
		wantAction cli.BTBansActionKind
		wantPrefix string
	}{
		{[]string{"bt-bans", "ban", "--ttl", "1h", "--reason", "manual abuse", "203.0.113.5"}, cli.BTBansActionAdd, "203.0.113.5"},
		{[]string{"bt-bans", "add", "--", "203.0.113.6"}, cli.BTBansActionAdd, "203.0.113.6"},
		{[]string{"bt-bans", "rm", "203.0.113.5"}, cli.BTBansActionRemove, "203.0.113.5"},
		{[]string{"bt-bans", "unban", "--json", "2001:db8::/64"}, cli.BTBansActionRemove, "2001:db8::/64"},
		{[]string{"bt-bans", "del", "203.0.113.5/32", "--color", "never"}, cli.BTBansActionRemove, "203.0.113.5/32"},
		{[]string{"bt-bans", "clear", "--json"}, cli.BTBansActionClear, ""},
		{[]string{"bt-bans", "refresh", "--timeout", "10s"}, cli.BTBansActionRefresh, ""},
	}
	for _, tc := range aliasCases {
		cmd, err := cli.ParseArgs(tc.args)
		if err != nil {
			t.Fatalf("ParseArgs(%v) error: %v", tc.args, err)
		}
		if cmd.Kind != cli.CommandBTBans || cmd.BTBans.Action != tc.wantAction || cmd.BTBans.Prefix != tc.wantPrefix {
			t.Fatalf("ParseArgs(%v) = %+v, want action=%v prefix=%q", tc.args, cmd.BTBans, tc.wantAction, tc.wantPrefix)
		}
	}
}

func TestParseArgsBTBansErrorsAndSecretRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const canary = "BTBanSecretCanary7744"
	cases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "unknown action", args: []string{"bt-bans", "bogus"}, wantErr: cli.ErrInvalidArgs},
		{name: "empty action token", args: []string{"bt-bans", ""}, wantErr: cli.ErrInvalidArgs},
		{name: "unknown action redacts token", args: []string{"bt-bans", "token:" + canary}, wantErr: cli.ErrInvalidArgs},
		{name: "ls extra positional", args: []string{"bt-bans", "ls", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "bare flags extra positional", args: []string{"bt-bans", "--json", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "clear extra positional", args: []string{"bt-bans", "clear", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "refresh extra positional", args: []string{"bt-bans", "refresh", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "add missing prefix", args: []string{"bt-bans", "add"}, wantErr: cli.ErrInvalidArgs},
		{name: "add extra positional", args: []string{"bt-bans", "add", "203.0.113.1", "203.0.113.2"}, wantErr: cli.ErrInvalidArgs},
		{name: "rm missing prefix", args: []string{"bt-bans", "rm"}, wantErr: cli.ErrInvalidArgs},
		{name: "rm extra positional", args: []string{"bt-bans", "rm", "203.0.113.1", "203.0.113.2"}, wantErr: cli.ErrInvalidArgs},
		{name: "add invalid ip", args: []string{"bt-bans", "add", "not-an-ip"}, wantErr: cli.ErrInvalidArgs},
		{name: "add ipv4 /24 rejected", args: []string{"bt-bans", "add", "203.0.113.0/24"}, wantErr: cli.ErrInvalidArgs},
		{name: "add ipv6 /48 rejected", args: []string{"bt-bans", "add", "2001:db8::/48"}, wantErr: cli.ErrInvalidArgs},
		{name: "add ipv6 /63 rejected", args: []string{"bt-bans", "add", "2001:db8::/63"}, wantErr: cli.ErrInvalidArgs},
		{name: "add ipv4-mapped /96 rejected", args: []string{"bt-bans", "add", "::ffff:203.0.113.1/96"}, wantErr: cli.ErrInvalidArgs},
		{name: "add ipv4-mapped /120 rejected", args: []string{"bt-bans", "add", "::ffff:203.0.113.1/120"}, wantErr: cli.ErrInvalidArgs},
		{name: "add ipv6 zone rejected", args: []string{"bt-bans", "add", "fe80::1%eth0"}, wantErr: cli.ErrInvalidArgs},
		{name: "add padded prefix rejected", args: []string{"bt-bans", "add", " 203.0.113.1"}, wantErr: cli.ErrInvalidArgs},
		{name: "add ctrl prefix rejected", args: []string{"bt-bans", "add", "203.0.113.1\n"}, wantErr: cli.ErrInvalidArgs},
		{name: "add nul prefix rejected", args: []string{"bt-bans", "add", "203.0.113.1\x00"}, wantErr: cli.ErrInvalidArgs},
		{name: "rm ipv4 /24 rejected", args: []string{"bt-bans", "rm", "203.0.113.0/24"}, wantErr: cli.ErrInvalidArgs},
		{name: "invalid prefix redacts url creds", args: []string{"bt-bans", "add", "https://u:" + canary + "@host/x"}, wantErr: cli.ErrInvalidArgs},
		{name: "add zero ttl", args: []string{"bt-bans", "add", "--ttl", "0s", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add negative ttl", args: []string{"bt-bans", "add", "--ttl", "-5m", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add malformed ttl", args: []string{"bt-bans", "add", "--ttl", "soon", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add padded ttl", args: []string{"bt-bans", "add", "--ttl", " 10m ", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add ctrl ttl", args: []string{"bt-bans", "add", "--ttl", "10m\n", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add empty reason", args: []string{"bt-bans", "add", "--reason", "", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add whitespace reason", args: []string{"bt-bans", "add", "--reason", "   ", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add newline reason", args: []string{"bt-bans", "add", "--reason", "bad\nreason", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add nul reason", args: []string{"bt-bans", "add", "--reason", "bad\x00reason", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add esc reason", args: []string{"bt-bans", "add", "--reason", "bad\x1breason", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add too long reason", args: []string{"bt-bans", "add", "--reason", strings.Repeat("x", 129), "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "add reason redacts bearer", args: []string{"bt-bans", "add", "--reason", "Bearer " + canary + "\nbad", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "ls rejects add-only ttl", args: []string{"bt-bans", "ls", "--ttl", "1h"}, wantErr: cli.ErrInvalidFlag},
		{name: "rm rejects add-only reason", args: []string{"bt-bans", "rm", "--reason", "x", "203.0.113.1"}, wantErr: cli.ErrInvalidFlag},
		{name: "clear rejects add-only ttl", args: []string{"bt-bans", "clear", "--ttl", "1h"}, wantErr: cli.ErrInvalidFlag},
		{name: "token ctrl char redacted", args: []string{"bt-bans", "--token", canary + "\nbad"}, wantErr: cli.ErrInvalidFlag},
		{name: "dashed token flag redacted", args: []string{"bt-bans", "---token=" + canary}, wantErr: cli.ErrInvalidFlag},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := cli.ParseArgs(tc.args)
			if err == nil {
				t.Fatalf("ParseArgs(%v) succeeded; want %v", tc.args, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) err = %v, want %v", tc.args, err, tc.wantErr)
			}
			if cmd.Kind != cli.CommandInvalid || cmd.Kind.IsValid() {
				t.Fatalf("failed ParseArgs returned valid kind %v", cmd.Kind)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error leaked secret canary: %q", err.Error())
			}
		})
	}
}

func TestBTBansAPIClientFailClosedAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.APIClient
	ctx := context.Background()
	if _, err := zero.GetBTBans(ctx); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.GetBTBans err = %v, want ErrInvalidAPIConfig", err)
	}
	if _, err := zero.ManualBTBan(ctx, cli.ManualBTBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.ManualBTBan err = %v, want ErrInvalidAPIConfig", err)
	}
	if _, err := zero.UnbanBT(ctx, "203.0.113.1"); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.UnbanBT err = %v, want ErrInvalidAPIConfig", err)
	}
	if _, err := zero.ClearBTBans(ctx); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.ClearBTBans err = %v, want ErrInvalidAPIConfig", err)
	}
	if _, err := zero.RefreshBTRules(ctx); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.RefreshBTRules err = %v, want ErrInvalidAPIConfig", err)
	}

	hitServer := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitServer = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	defer client.Close()

	if _, err := client.ManualBTBan(ctx, cli.ManualBTBanRequest{Prefix: "203.0.113.0/24"}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("ManualBTBan bad prefix err = %v, want ErrInvalidArgs", err)
	}
	if _, err := client.ManualBTBan(ctx, cli.ManualBTBanRequest{Prefix: "203.0.113.1", TTL: "-1m"}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("ManualBTBan bad ttl err = %v, want ErrInvalidArgs", err)
	}
	if _, err := client.ManualBTBan(ctx, cli.ManualBTBanRequest{Prefix: "203.0.113.1", Reason: "bad\nreason"}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("ManualBTBan bad reason err = %v, want ErrInvalidArgs", err)
	}
	if _, err := client.UnbanBT(ctx, "fe80::1%eth0"); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("UnbanBT bad prefix err = %v, want ErrInvalidArgs", err)
	}
	if hitServer {
		t.Fatal("client-side validation failure must not issue HTTP requests")
	}

	nullSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/bt/bans":
			_, _ = w.Write([]byte(`{"bt_enabled":false,"anti_leech_enabled":false,"mode":"","bans":null,"rule_subscriptions":null}`))
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/bt/rules/refresh":
			_, _ = w.Write([]byte(`{"rule_subscriptions":null}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer nullSrv.Close()

	nullClient, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: nullSrv.URL, HTTPClient: nullSrv.Client()})
	if err != nil {
		t.Fatalf("NewAPIClient(nullSrv): %v", err)
	}
	defer nullClient.Close()

	gotBans, err := nullClient.GetBTBans(ctx)
	if err != nil {
		t.Fatalf("GetBTBans(null): %v", err)
	}
	if gotBans.Bans == nil || len(gotBans.Bans) != 0 || gotBans.RuleSubscriptions == nil || len(gotBans.RuleSubscriptions) != 0 {
		t.Fatalf("GetBTBans(null) did not normalize nil slices: %+v", gotBans)
	}
	gotRef, err := nullClient.RefreshBTRules(ctx)
	if err != nil {
		t.Fatalf("RefreshBTRules(null): %v", err)
	}
	if gotRef.RuleSubscriptions == nil || len(gotRef.RuleSubscriptions) != 0 {
		t.Fatalf("RefreshBTRules(null) did not normalize nil slice: %+v", gotRef)
	}
}

type mockBTBansAPI struct {
	mu           sync.Mutex
	wantToken    string
	lastMethod   string
	lastPath     string
	lastRawQuery string
	lastAuth     string
	lastBanReq   cli.ManualBTBanRequest
	bansResp     cli.BTAntiLeechBansDTO
	addResp      cli.BTBanEntryDTO
	unbanResp    cli.UnbanBTResponse
	clearResp    cli.ClearBTBansResponse
	refreshResp  cli.RefreshBTRulesResponse
	forceStatus  int
	forceCode    string
	forceMsg     string
}

func (m *mockBTBansAPI) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.lastMethod = r.Method
	m.lastPath = r.URL.Path
	m.lastRawQuery = r.URL.RawQuery
	m.lastAuth = r.Header.Get("Authorization")
	wantToken := m.wantToken
	forceStatus, forceCode, forceMsg := m.forceStatus, m.forceCode, m.forceMsg
	bansResp, addResp := m.bansResp, m.addResp
	unbanResp, clearResp, refreshResp := m.unbanResp, m.clearResp, m.refreshResp
	m.mu.Unlock()

	if wantToken != "" && r.Header.Get("Authorization") != "Bearer "+wantToken {
		writeMockJSON(w, http.StatusUnauthorized, map[string]string{
			"code":    "unauthorized",
			"message": "bad bearer token: Bearer " + wantToken,
		})
		return
	}
	if forceStatus != 0 {
		writeMockJSON(w, forceStatus, map[string]string{"code": forceCode, "message": forceMsg})
		return
	}
	m.dispatch(w, r, bansResp, addResp, unbanResp, clearResp, refreshResp)
}

func (m *mockBTBansAPI) dispatch(
	w http.ResponseWriter,
	r *http.Request,
	bansResp cli.BTAntiLeechBansDTO,
	addResp cli.BTBanEntryDTO,
	unbanResp cli.UnbanBTResponse,
	clearResp cli.ClearBTBansResponse,
	refreshResp cli.RefreshBTRulesResponse,
) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/bt/bans":
		writeMockJSON(w, http.StatusOK, bansResp)
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/bt/bans":
		var req cli.ManualBTBanRequest
		if err := jsonv2.UnmarshalRead(r.Body, &req); err != nil {
			writeMockJSON(w, http.StatusBadRequest, map[string]string{"code": "bad_request", "message": err.Error()})
			return
		}
		m.mu.Lock()
		m.lastBanReq = req
		m.mu.Unlock()
		writeMockJSON(w, http.StatusOK, addResp)
	case r.Method == http.MethodDelete && r.URL.Path == "/kakera/api/v1/bt/bans":
		if r.URL.RawQuery == "all=true" {
			writeMockJSON(w, http.StatusOK, clearResp)
			return
		}
		if r.URL.Query().Has("prefix") {
			writeMockJSON(w, http.StatusOK, unbanResp)
			return
		}
		writeMockJSON(w, http.StatusBadRequest, map[string]string{"code": "bad_request", "message": "missing query"})
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/bt/rules/refresh":
		writeMockJSON(w, http.StatusOK, refreshResp)
	default:
		writeMockJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "not found"})
	}
}

func sampleBTBansFixture(tokenSecret string) *mockBTBansAPI {
	return &mockBTBansAPI{
		wantToken: tokenSecret,
		bansResp: cli.BTAntiLeechBansDTO{
			BTEnabled:                 true,
			AntiLeechEnabled:          true,
			Mode:                      "ban",
			StaticBlockedCount:        4,
			SubscribedCIDRCount:       12,
			SubscribedPeerIDCount:     3,
			SubscribedClientNameCount: 2,
			StallPausedCount:          1,
			Bans: []cli.BTBanEntryDTO{
				{
					Prefix:        "203.0.113.10/32",
					Source:        "auto",
					Reason:        "peer_id",
					Rule:          "builtin:-XL token:SecretRuleVal",
					PeerID:        "-XL0012-https://u:PeerPass@x.test/p",
					ClientName:    "XunLei Bearer ClientTokSecret",
					InfoHash:      strings.Repeat("ab", 20),
					UploadedBytes: 4096,
					BannedAt:      "2026-12-22T09:00:00Z",
					ExpiresAt:     "2026-12-22T10:00:00Z",
				},
			},
			RuleSubscriptions: []cli.BTAntiLeechRuleSubscriptionDTO{
				{
					URL:             "https://user:SubPass99@rules.example/list.txt?token=SubQueryTok",
					CIDRCount:       12,
					PeerIDCount:     3,
					ClientNameCount: 2,
					LastAttemptAt:   "2026-12-22T09:30:00Z",
					LastSuccessAt:   "2026-12-22T09:30:00Z",
					LastError:       "fetch https://u:ErrPass88@rules.example/list.txt failed " + tokenSecret,
				},
			},
		},
		addResp: cli.BTBanEntryDTO{
			Prefix:    "203.0.113.10/32",
			Source:    "manual",
			Reason:    "manual",
			Rule:      "abuse",
			BannedAt:  "2026-12-22T09:00:00Z",
			ExpiresAt: "2026-12-22T10:00:00Z",
		},
		unbanResp: cli.UnbanBTResponse{Removed: true},
		clearResp: cli.ClearBTBansResponse{Cleared: 3},
		refreshResp: cli.RefreshBTRulesResponse{
			SubscribedCIDRCount:       15,
			SubscribedPeerIDCount:     4,
			SubscribedClientNameCount: 5,
			RuleSubscriptions: []cli.BTAntiLeechRuleSubscriptionDTO{
				{
					URL:             "https://user:RefreshPass@rules.example/feed.txt?passkey=RefreshKey",
					CIDRCount:       15,
					PeerIDCount:     4,
					ClientNameCount: 5,
					LastAttemptAt:   "2026-12-22T10:00:00Z",
					LastSuccessAt:   "2026-12-22T10:00:00Z",
					NotModified:     true,
				},
			},
		},
	}
}

func TestRunClientCommandBTBansListAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "BTBansBearerSecret991"
	mock := sampleBTBansFixture(secretToken)
	ts := httptest.NewServer(http.HandlerFunc(mock.handle))
	defer ts.Close()
	lookupEnv := func(k string) (string, bool) {
		switch k {
		case cli.EnvAPIURL:
			return ts.URL, true
		case cli.EnvSecret:
			return secretToken, true
		default:
			return "", false
		}
	}

	lsCmd, err := cli.ParseArgs([]string{"bt-bans", "--color", "never"})
	if err != nil {
		t.Fatalf("ParseArgs(bt-bans): %v", err)
	}
	var out bytes.Buffer
	if err := cli.RunClientCommand(context.Background(), lsCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans): %v", err)
	}
	got := out.String()
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("plain output must not contain ANSI escapes: %q", got)
	}
	for _, want := range []string{
		"BT Engine:", "enabled", "Anti-Leech:", "mode: ban",
		"static CIDRs: 4", "12 CIDRs, 3 peer IDs, 2 clients", "stall-paused: 1",
		"Active Bans (1):", "203.0.113.10/32", "4.0 KiB",
		"Rule Subscriptions (1):", "https://[REDACTED]@rules.example/list.txt",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bt-bans text output missing %q:\n%s", want, got)
		}
	}
	for _, secret := range []string{"SecretRuleVal", "PeerPass", "ClientTokSecret", "SubPass99", "SubQueryTok", "ErrPass88", secretToken} {
		if strings.Contains(got, secret) {
			t.Fatalf("bt-bans text output leaked secret %q:\n%s", secret, got)
		}
	}

	jsonCmd, err := cli.ParseArgs([]string{"bt-bans", "ls", "--json"})
	if err != nil {
		t.Fatalf("ParseArgs(bt-bans ls --json): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(context.Background(), jsonCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans ls --json): %v", err)
	}
	jsonText := out.String()
	for _, secret := range []string{"SecretRuleVal", "PeerPass", "ClientTokSecret", "SubPass99", "SubQueryTok", "ErrPass88", secretToken} {
		if strings.Contains(jsonText, secret) {
			t.Fatalf("bt-bans --json output leaked secret %q:\n%s", secret, jsonText)
		}
	}
	var decoded cli.BTAntiLeechBansDTO
	if err := jsonv2.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal bt-bans json: %v\n%s", err, jsonText)
	}
	if !decoded.BTEnabled || !decoded.AntiLeechEnabled || decoded.Mode != "ban" || len(decoded.Bans) != 1 || len(decoded.RuleSubscriptions) != 1 {
		t.Fatalf("unexpected decoded bt-bans json: %+v", decoded)
	}
}

func TestRunClientCommandBTBansMutationsAndRefresh(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "BTBansMutSecret882"
	mock := sampleBTBansFixture(secretToken)
	ts := httptest.NewServer(http.HandlerFunc(mock.handle))
	defer ts.Close()
	lookupEnv := func(k string) (string, bool) {
		switch k {
		case cli.EnvAPIURL:
			return ts.URL, true
		case cli.EnvSecret:
			return secretToken, true
		default:
			return "", false
		}
	}
	ctx := context.Background()

	assertBTBansAddFlow(t, ctx, mock, lookupEnv)
	assertBTBansRemoveAndClearFlow(t, ctx, mock, lookupEnv)
	assertBTBansRefreshAndErrorFlow(t, ctx, mock, ts.URL, lookupEnv)
}

func assertBTBansAddFlow(t *testing.T, ctx context.Context, mock *mockBTBansAPI, lookupEnv func(string) (string, bool)) {
	t.Helper()
	addCmd, err := cli.ParseArgs([]string{"bt-bans", "add", "203.0.113.10", "--ttl", "1h", "--reason", "abuse", "--color", "always"})
	if err != nil {
		t.Fatalf("ParseArgs(bt-bans add): %v", err)
	}
	var out bytes.Buffer
	if err := cli.RunClientCommand(ctx, addCmd, &out, nil, true, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans add): %v", err)
	}
	if !strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("expected ANSI styling with --color=always, got %q", out.String())
	}
	plain := termstyle.StripANSI(out.String())
	if !strings.Contains(plain, "Banned 203.0.113.10/32") || !strings.Contains(plain, "rule: abuse") {
		t.Fatalf("unexpected add output: %q", plain)
	}
	mock.mu.Lock()
	req := mock.lastBanReq
	mock.mu.Unlock()
	if req.Prefix != "203.0.113.10" || req.TTL != "1h0m0s" || req.Reason != "abuse" {
		t.Fatalf("unexpected ManualBTBanRequest: %+v", req)
	}

	addJSONCmd, err := cli.ParseArgs([]string{"bt-bans", "ban", "--json", "203.0.113.10"})
	if err != nil {
		t.Fatalf("ParseArgs(bt-bans ban --json): %v", err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, addJSONCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans ban --json): %v", err)
	}
	var entry cli.BTBanEntryDTO
	if err := jsonv2.Unmarshal(out.Bytes(), &entry); err != nil || entry.Prefix != "203.0.113.10/32" {
		t.Fatalf("unexpected add JSON: %q err=%v", out.String(), err)
	}
}

func assertBTBansRemoveAndClearFlow(t *testing.T, ctx context.Context, mock *mockBTBansAPI, lookupEnv func(string) (string, bool)) {
	t.Helper()
	rmCmd, err := cli.ParseArgs([]string{"bt-bans", "rm", "2001:db8::/64", "--color", "never"})
	if err != nil {
		t.Fatalf("ParseArgs(bt-bans rm): %v", err)
	}
	var out bytes.Buffer
	if err := cli.RunClientCommand(ctx, rmCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans rm): %v", err)
	}
	if !strings.Contains(out.String(), "Unbanned 2001:db8::/64") {
		t.Fatalf("unexpected rm output: %q", out.String())
	}
	mock.mu.Lock()
	gotMethod, gotPath, gotQuery := mock.lastMethod, mock.lastPath, mock.lastRawQuery
	mock.unbanResp = cli.UnbanBTResponse{Removed: false}
	mock.mu.Unlock()
	if gotMethod != http.MethodDelete || gotPath != "/kakera/api/v1/bt/bans" || gotQuery != "prefix=2001%3Adb8%3A%3A%2F64" {
		t.Fatalf("rm request = %s %s?%s", gotMethod, gotPath, gotQuery)
	}

	out.Reset()
	if err := cli.RunClientCommand(ctx, rmCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans rm unmatched): %v", err)
	}
	if !strings.Contains(out.String(), "No active ban matched 2001:db8::/64") {
		t.Fatalf("unexpected unmatched rm output: %q", out.String())
	}
	rmJSONCmd, err := cli.ParseArgs([]string{"bt-bans", "unban", "--json", "203.0.113.10"})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, rmJSONCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatal(err)
	}
	var unbanResp cli.UnbanBTResponse
	if err := jsonv2.Unmarshal(out.Bytes(), &unbanResp); err != nil || unbanResp.Removed {
		t.Fatalf("unexpected rm JSON: %q err=%v", out.String(), err)
	}

	clearCmd, err := cli.ParseArgs([]string{"bt-bans", "clear", "--color", "never"})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, clearCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans clear): %v", err)
	}
	if !strings.Contains(out.String(), "Cleared 3 active ban(s)") {
		t.Fatalf("unexpected clear output: %q", out.String())
	}
	mock.mu.Lock()
	gotMethod, gotPath, gotQuery = mock.lastMethod, mock.lastPath, mock.lastRawQuery
	mock.clearResp = cli.ClearBTBansResponse{Cleared: 0}
	mock.mu.Unlock()
	if gotMethod != http.MethodDelete || gotPath != "/kakera/api/v1/bt/bans" || gotQuery != "all=true" {
		t.Fatalf("clear request = %s %s?%s", gotMethod, gotPath, gotQuery)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, clearCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No active dynamic bans to clear.") {
		t.Fatalf("unexpected empty clear output: %q", out.String())
	}
	clearJSONCmd, err := cli.ParseArgs([]string{"bt-bans", "clear", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, clearJSONCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatal(err)
	}
	var clearResp cli.ClearBTBansResponse
	if err := jsonv2.Unmarshal(out.Bytes(), &clearResp); err != nil || clearResp.Cleared != 0 {
		t.Fatalf("unexpected clear JSON: %q err=%v", out.String(), err)
	}
}

func assertBTBansRefreshAndErrorFlow(
	t *testing.T,
	ctx context.Context,
	mock *mockBTBansAPI,
	baseURL string,
	lookupEnv func(string) (string, bool),
) {
	t.Helper()
	refreshCmd, err := cli.ParseArgs([]string{"bt-bans", "refresh", "--color", "never"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := cli.RunClientCommand(ctx, refreshCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatalf("RunClientCommand(bt-bans refresh): %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Refreshed BT anti-leech rules (CIDRs: 15, peer IDs: 4, clients: 5)") ||
		!strings.Contains(got, "not modified") ||
		!strings.Contains(got, "https://[REDACTED]@rules.example/feed.txt") {
		t.Fatalf("unexpected refresh output:\n%s", got)
	}
	if strings.Contains(got, "RefreshPass") || strings.Contains(got, "RefreshKey") {
		t.Fatalf("refresh output leaked credentials:\n%s", got)
	}

	refreshJSONCmd, err := cli.ParseArgs([]string{"bt-bans", "refresh", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.RunClientCommand(ctx, refreshJSONCmd, &out, nil, false, lookupEnv); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "RefreshPass") || strings.Contains(out.String(), "RefreshKey") {
		t.Fatalf("refresh --json leaked credentials: %s", out.String())
	}
	var refResp cli.RefreshBTRulesResponse
	if err := jsonv2.Unmarshal(out.Bytes(), &refResp); err != nil || refResp.SubscribedCIDRCount != 15 || !refResp.RuleSubscriptions[0].NotModified {
		t.Fatalf("unexpected refresh JSON: %q err=%v", out.String(), err)
	}

	badAuthCmd, err := cli.ParseArgs([]string{"bt-bans", "--api-url", baseURL, "--token", "wrong-tok-999"})
	if err != nil {
		t.Fatal(err)
	}
	authErr := cli.RunClientCommand(ctx, badAuthCmd, &out, nil, false, nil)
	if !errors.Is(authErr, cli.ErrAPIStatus) || strings.Contains(authErr.Error(), mock.wantToken) || strings.Contains(authErr.Error(), "wrong-tok-999") {
		t.Fatalf("unexpected auth error (must be ErrAPIStatus and redacted): %v", authErr)
	}

	mock.mu.Lock()
	mock.forceStatus = http.StatusConflict
	mock.forceCode = "illegal_state"
	mock.forceMsg = "bt anti-leech is disabled"
	mock.mu.Unlock()
	if err := cli.RunClientCommand(ctx, refreshCmd, &out, nil, false, lookupEnv); !errors.Is(err, cli.ErrAPIStatus) {
		t.Fatalf("409 refresh err = %v, want ErrAPIStatus", err)
	}

	badAction := cli.ParsedCommand{
		Kind: cli.CommandBTBans,
		BTBans: cli.BTBansFlags{
			Client: cli.ClientFlags{},
			Action: cli.BTBansActionInvalid,
		},
	}
	if err := cli.RunClientCommand(ctx, badAction, &out, nil, false, lookupEnv); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("invalid action err = %v, want ErrInvalidArgs", err)
	}
}

func TestBTBansRenderNilAndDisabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	plainStyler := termstyle.NewStyler(false)

	if err := cli.RenderBTBans(nil, cli.BTAntiLeechBansDTO{}, plainStyler); err != nil {
		t.Fatalf("RenderBTBans(nil): %v", err)
	}
	if err := cli.RenderBTBanAdded(nil, cli.BTBanEntryDTO{}, plainStyler); err != nil {
		t.Fatalf("RenderBTBanAdded(nil): %v", err)
	}
	if err := cli.RenderBTBanRemoved(nil, "203.0.113.1", cli.UnbanBTResponse{}, plainStyler); err != nil {
		t.Fatalf("RenderBTBanRemoved(nil): %v", err)
	}
	if err := cli.RenderBTBansCleared(nil, cli.ClearBTBansResponse{}, plainStyler); err != nil {
		t.Fatalf("RenderBTBansCleared(nil): %v", err)
	}
	if err := cli.RenderBTRulesRefreshed(nil, cli.RefreshBTRulesResponse{}, plainStyler); err != nil {
		t.Fatalf("RenderBTRulesRefreshed(nil): %v", err)
	}

	var buf bytes.Buffer
	if err := cli.RenderBTBans(&buf, cli.BTAntiLeechBansDTO{}, plainStyler); err != nil {
		t.Fatalf("RenderBTBans disabled: %v", err)
	}
	disOut := buf.String()
	for _, want := range []string{"BT Engine:", "disabled", "Anti-Leech:", "Active Bans (0):", "No active dynamic bans.", "Rule Subscriptions (0):", "No rule subscriptions configured."} {
		if !strings.Contains(disOut, want) {
			t.Errorf("disabled render missing %q:\n%s", want, disOut)
		}
	}
}

func TestBTBansRenderDirectRedactionAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	plainStyler := termstyle.NewStyler(false)
	colorStyler := termstyle.NewStyler(true)
	var buf bytes.Buffer

	dto := cli.BTAntiLeechBansDTO{
		BTEnabled:        true,
		AntiLeechEnabled: false,
		Mode:             "log_only",
		Bans: []cli.BTBanEntryDTO{
			{Prefix: "203.0.113.1/32", Source: "manual", Reason: "manual", ClientName: "BadClient"},
			{Prefix: "203.0.113.2/32", Source: "auto", Reason: "peer_id", PeerID: "-XL0012-1234", Rule: "\x1b[31mhttps://u:DirectPass@h.test\x1b[0m"},
			{Prefix: "203.0.113.3/32"},
		},
		RuleSubscriptions: []cli.BTAntiLeechRuleSubscriptionDTO{
			{URL: "https://u:DirectURLPass@a.test/1.txt", LastSuccessAt: "2026-12-22T01:00:00Z"},
			{URL: "https://b.test/2.txt", NotModified: true},
			{URL: "https://c.test/3.txt", LastAttemptAt: "2026-12-22T02:00:00Z"},
			{URL: "https://d.test/4.txt"},
			{URL: "https://e.test/5.txt", LastError: "dial failed: Bearer DirectErrTok\nnextline"},
		},
	}
	if err := cli.RenderBTBans(&buf, dto, plainStyler); err != nil {
		t.Fatalf("RenderBTBans edge cases: %v", err)
	}
	edgeOut := buf.String()
	if strings.Contains(edgeOut, "\x1b[") {
		t.Fatalf("plain RenderBTBans leaked injected ANSI sequence: %q", edgeOut)
	}
	for _, secret := range []string{"DirectPass", "DirectURLPass", "DirectErrTok"} {
		if strings.Contains(edgeOut, secret) {
			t.Fatalf("direct RenderBTBans leaked secret %q:\n%s", secret, edgeOut)
		}
	}
	wantSubstr := []string{
		"mode: log_only", "BadClient", "-XL0012-1234",
		"ok (2026-12-22T01:00:00Z)", "not modified",
		"pending (2026-12-22T02:00:00Z)", "never synced", "error: dial failed:",
	}
	for _, want := range wantSubstr {
		if !strings.Contains(edgeOut, want) {
			t.Errorf("edge RenderBTBans missing %q:\n%s", want, edgeOut)
		}
	}

	buf.Reset()
	if err := cli.RenderBTBanAdded(&buf, cli.BTBanEntryDTO{Prefix: "203.0.113.9/32", Reason: "manual"}, colorStyler); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\x1b[") || !strings.Contains(termstyle.StripANSI(buf.String()), "Banned 203.0.113.9/32 (reason: manual)") {
		t.Fatalf("unexpected styled RenderBTBanAdded: %q", buf.String())
	}
	buf.Reset()
	if err := cli.RenderBTBanAdded(&buf, cli.BTBanEntryDTO{Prefix: "203.0.113.9/32"}, plainStyler); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "Banned 203.0.113.9/32\n" {
		t.Fatalf("bare RenderBTBanAdded = %q", buf.String())
	}

	usage := cli.FormatBTBansUsage("")
	for _, want := range []string{
		"kakera bt-bans [ls|list]",
		"kakera bt-bans add|ban",
		"kakera bt-bans rm|unban|del",
		"kakera bt-bans clear",
		"kakera bt-bans refresh",
		"--ttl", "--reason", "--api-url", "--token", "--json", "--color", "--timeout", "--help",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatBTBansUsage missing %q:\n%s", want, usage)
		}
	}
	if strings.Contains(usage, "\x1b[") {
		t.Fatalf("FormatBTBansUsage must not emit ANSI: %q", usage)
	}
	if !strings.Contains(cli.FormatBTBansUsage("custom-cli"), "custom-cli bt-bans") {
		t.Fatal("FormatBTBansUsage did not use custom progName")
	}
}
