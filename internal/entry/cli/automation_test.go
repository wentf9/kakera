package cli_test

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

type failClosedEnum interface {
	comparable
	IsValid() bool
	String() string
}

func assertFailClosedEnum[T failClosedEnum](t *testing.T, name string, zero, invalid, outOfRange T, valid []struct {
	k T
	s string
}) {
	t.Helper()
	if zero != invalid || zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero %s = (%v, %v, %q)", name, zero, zero.IsValid(), zero.String())
	}
	if outOfRange.IsValid() || outOfRange.String() != "invalid" {
		t.Fatalf("out-of-range %s = (%v, %q)", name, outOfRange.IsValid(), outOfRange.String())
	}
	for _, tc := range valid {
		if !tc.k.IsValid() || tc.k.String() != tc.s {
			t.Fatalf("%s(%v) = (%v, %q), want (true, %q)", name, tc.k, tc.k.IsValid(), tc.k.String(), tc.s)
		}
	}
}

func TestAutomationActionKindsFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroWatch cli.WatchActionKind
	assertFailClosedEnum(t, "WatchActionKind", zeroWatch, cli.WatchActionInvalid, cli.WatchActionKind(99), []struct {
		k cli.WatchActionKind
		s string
	}{
		{cli.WatchActionStatus, "status"},
		{cli.WatchActionScan, "scan"},
		{cli.WatchActionHistory, "history"},
	})

	var zeroRSS cli.RSSActionKind
	assertFailClosedEnum(t, "RSSActionKind", zeroRSS, cli.RSSActionInvalid, cli.RSSActionKind(99), []struct {
		k cli.RSSActionKind
		s string
	}{
		{cli.RSSActionRefresh, "refresh"},
		{cli.RSSActionFeed, "feed"},
		{cli.RSSActionRule, "rule"},
		{cli.RSSActionItems, "items"},
	})

	var zeroFeed cli.RSSFeedActionKind
	assertFailClosedEnum(t, "RSSFeedActionKind", zeroFeed, cli.RSSFeedActionInvalid, cli.RSSFeedActionKind(99), []struct {
		k cli.RSSFeedActionKind
		s string
	}{
		{cli.RSSFeedActionList, "ls"},
		{cli.RSSFeedActionGet, "get"},
		{cli.RSSFeedActionAdd, "add"},
		{cli.RSSFeedActionEdit, "edit"},
		{cli.RSSFeedActionRemove, "rm"},
		{cli.RSSFeedActionRefresh, "refresh"},
	})

	var zeroRule cli.RSSRuleActionKind
	assertFailClosedEnum(t, "RSSRuleActionKind", zeroRule, cli.RSSRuleActionInvalid, cli.RSSRuleActionKind(99), []struct {
		k cli.RSSRuleActionKind
		s string
	}{
		{cli.RSSRuleActionList, "ls"},
		{cli.RSSRuleActionGet, "get"},
		{cli.RSSRuleActionAdd, "add"},
		{cli.RSSRuleActionEdit, "edit"},
		{cli.RSSRuleActionRemove, "rm"},
		{cli.RSSRuleActionTest, "test"},
		{cli.RSSRuleActionResetEpisodes, "reset-episodes"},
	})
}

func TestParseWatchArgs_ValidAndInvalid(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, args := range [][]string{{"watch"}, {"watch", "--json"}, {"watch", "status"}} {
		cmd, err := cli.ParseArgs(args)
		if err != nil || cmd.Kind != cli.CommandWatch || cmd.Watch.Action != cli.WatchActionStatus {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", args, cmd, err)
		}
	}

	scanCmd, err := cli.ParseArgs([]string{"watch", "scan", "--id", "nas-inbox", "--json"})
	if err != nil || scanCmd.Watch.Action != cli.WatchActionScan || scanCmd.Watch.WatchID.OrElse("") != "nas-inbox" || !scanCmd.Watch.Client.JSON {
		t.Fatalf("ParseArgs(watch scan) = (%+v, %v)", scanCmd, err)
	}

	histCmd, err := cli.ParseArgs([]string{"watch", "history", "--id", "nas-inbox", "--status", "ENQUEUED", "--limit", "25", "--offset", "10"})
	if err != nil || histCmd.Watch.Action != cli.WatchActionHistory ||
		histCmd.Watch.WatchID.OrElse("") != "nas-inbox" ||
		histCmd.Watch.Status.OrElse("") != "enqueued" ||
		histCmd.Watch.Limit.OrElse(0) != 25 ||
		histCmd.Watch.Offset.OrElse(0) != 10 {
		t.Fatalf("ParseArgs(watch history) = (%+v, %v)", histCmd, err)
	}

	for _, args := range [][]string{
		{"watch", "bogus"},
		{"watch", "status", "extra"},
		{"watch", "scan", "extra"},
		{"watch", "scan", "--id", "../escape"},
		{"watch", "history", "--status", "bogus"},
		{"watch", "history", "--limit", "0"},
		{"watch", "history", "--limit", "501"},
		{"watch", "history", "--offset", "-1"},
		{"watch", "history", "extra"},
	} {
		if _, err := cli.ParseArgs(args); err == nil {
			t.Fatalf("ParseArgs(%v) expected error, got nil", args)
		}
	}
}

func TestParseRSSArgs_AllSubcommandsAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertParseRSSFeedValid(t)
	assertParseRSSRuleValid(t)
	assertParseRSSInvalid(t)
}

func assertParseRSSFeedValid(t *testing.T) {
	t.Helper()

	refCmd, err := cli.ParseArgs([]string{"rss", "refresh", "--json"})
	if err != nil || refCmd.Kind != cli.CommandRSS || refCmd.RSS.Action != cli.RSSActionRefresh || !refCmd.RSS.Client.JSON {
		t.Fatalf("ParseArgs(rss refresh) = (%+v, %v)", refCmd, err)
	}

	for _, args := range [][]string{{"rss", "feed"}, {"rss", "feed", "ls"}, {"rss", "feeds", "list", "--json"}} {
		cmd, err := cli.ParseArgs(args)
		if err != nil || cmd.RSS.Action != cli.RSSActionFeed || cmd.RSS.Feed.Action != cli.RSSFeedActionList {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", args, cmd, err)
		}
	}

	addCmd, err := cli.ParseArgs([]string{
		"rss", "feed", "add",
		"--name", "AnimePT",
		"--url", "https://pt.example/rss?passkey=abc",
		"--interval", "15m",
		"--cookie", "uid=1; pass=xyz",
		"--user-agent", "Kakera-RSS/1.0",
		"--header", "X-Trace: 1",
		"-H", "Accept: application/xml",
		"--category", "anime",
		"--tags", "hd,1080p",
		"--backfill",
		"--disabled",
	})
	if err != nil {
		t.Fatalf("ParseArgs(rss feed add): %v", err)
	}
	f := addCmd.RSS.Feed
	if f.Action != cli.RSSFeedActionAdd || f.Name.OrElse("") != "AnimePT" ||
		f.Interval.OrElse("") != "15m" || f.Cookie.OrElse("") != "uid=1; pass=xyz" ||
		f.UserAgent.OrElse("") != "Kakera-RSS/1.0" || f.Category.OrElse("") != "anime" ||
		!slices.Equal(f.Tags, []string{"1080p", "hd"}) || !f.Backfill.OrElse(false) || !f.Disabled ||
		f.Headers["X-Trace"] != "1" || f.Headers["Accept"] != "application/xml" {
		t.Fatalf("rss feed add flags mismatch: %+v", f)
	}

	editCmd, err := cli.ParseArgs([]string{
		"rss", "feed", "edit", "feed-1",
		"--name", "AnimePT2",
		"--clear-cookie",
		"--clear-headers",
		"--backfill=false",
		"--enabled=true",
		"--category", "",
		"--tags", "",
		"--interval", "",
	})
	if err != nil {
		t.Fatalf("ParseArgs(rss feed edit): %v", err)
	}
	ef := editCmd.RSS.Feed
	if ef.Action != cli.RSSFeedActionEdit || ef.ID != "feed-1" || !ef.ClearCookie || !ef.ClearHeaders ||
		ef.Backfill.OrElse(true) || !ef.Enabled.OrElse(false) || !ef.TagsSet || len(ef.Tags) != 0 ||
		!ef.Category.IsSome() || ef.Category.OrElse("x") != "" {
		t.Fatalf("rss feed edit flags mismatch: %+v", ef)
	}

	for _, tc := range []struct {
		args []string
		act  cli.RSSFeedActionKind
	}{
		{[]string{"rss", "feed", "get", "feed-1"}, cli.RSSFeedActionGet},
		{[]string{"rss", "feed", "rm", "feed-1"}, cli.RSSFeedActionRemove},
		{[]string{"rss", "feed", "refresh", "feed-1"}, cli.RSSFeedActionRefresh},
	} {
		cmd, err := cli.ParseArgs(tc.args)
		if err != nil || cmd.RSS.Feed.Action != tc.act || cmd.RSS.Feed.ID != "feed-1" {
			t.Fatalf("ParseArgs(%v) = (%+v, %v)", tc.args, cmd, err)
		}
	}
}

func assertParseRSSRuleValid(t *testing.T) {
	t.Helper()

	addRule, err := cli.ParseArgs([]string{
		"rss", "rule", "add",
		"--name", "Anime 1080p",
		"--priority", "50",
		"--feeds", "feed-1,feed-2",
		"--include", `(?i)1080p`,
		"--exclude", `CAM|TS`,
		"--case-sensitive",
		"--match-fields", "title,description",
		"--min-size", "100MiB",
		"--max-size", "10GiB",
		"--episode-filter", "S01E01-S01E24",
		"--smart-episode",
		"--category", "anime/seasonal",
		"--auto-create-category",
		"--tags", "hd,sub",
		"--save-dir", "/downloads/anime",
		"--paused",
		"--stop-on-match=false",
		"--max-per-poll", "5",
		"--disabled",
	})
	if err != nil {
		t.Fatalf("ParseArgs(rss rule add): %v", err)
	}
	r := addRule.RSS.Rule
	if r.Action != cli.RSSRuleActionAdd || r.Name.OrElse("") != "Anime 1080p" ||
		r.Priority.OrElse(0) != 50 || !slices.Equal(r.FeedIDs, []string{"feed-1", "feed-2"}) ||
		r.MinSize.OrElse(0) != 100<<20 || r.MaxSize.OrElse(0) != 10<<30 ||
		!slices.Equal(r.MatchFields, []string{"title", "description"}) ||
		!r.CaseSensitive.OrElse(false) || !r.SmartEpisode.OrElse(false) ||
		!r.AutoCreateCategory.OrElse(false) || !r.Paused.OrElse(false) ||
		r.StopOnMatch.OrElse(true) || r.MaxPerPoll.OrElse(0) != 5 || !r.Disabled {
		t.Fatalf("rss rule add flags mismatch: %+v", r)
	}

	// Verify option.ParseByteSize native formats (K/M/G/raw) + TiB/B.
	sizeRule, err := cli.ParseArgs([]string{
		"rss", "rule", "add", "--name", "Sizes",
		"--min-size", "512K", "--max-size", "1TiB",
	})
	if err != nil || sizeRule.RSS.Rule.MinSize.OrElse(0) != 512<<10 || sizeRule.RSS.Rule.MaxSize.OrElse(0) != 1<<40 {
		t.Fatalf("size formats parse = (%+v, %v)", sizeRule.RSS.Rule, err)
	}

	editRule, err := cli.ParseArgs([]string{
		"rss", "rule", "edit", "rule-1",
		"--min-size", "0", "--max-size", "0",
		"--feeds", "", "--tags", "", "--include", "", "--enabled=true",
	})
	if err != nil || editRule.RSS.Rule.ID != "rule-1" || !editRule.RSS.Rule.FeedIDsSet || !editRule.RSS.Rule.TagsSet {
		t.Fatalf("ParseArgs(rss rule edit) = (%+v, %v)", editRule, err)
	}

	testDraft, err := cli.ParseArgs([]string{
		"rss", "rule", "test",
		"--include", "1080p",
		"--smart-episode",
		"--sample", "Show S01E01 1080p",
		"--sample", "Show S01E02 720p",
	})
	if err != nil || testDraft.RSS.Rule.Action != cli.RSSRuleActionTest || len(testDraft.RSS.Rule.Samples) != 2 {
		t.Fatalf("ParseArgs(rss rule test draft) = (%+v, %v)", testDraft, err)
	}

	testByID, err := cli.ParseArgs([]string{"rss", "rule", "test", "--rule-id", "rule-1", "--feed", "feed-1"})
	if err != nil || testByID.RSS.Rule.RuleID.OrElse("") != "rule-1" || testByID.RSS.Rule.FeedID.OrElse("") != "feed-1" {
		t.Fatalf("ParseArgs(rss rule test by id) = (%+v, %v)", testByID, err)
	}

	resetCmd, err := cli.ParseArgs([]string{"rss", "rule", "reset-episodes", "rule-1"})
	if err != nil || resetCmd.RSS.Rule.Action != cli.RSSRuleActionResetEpisodes || resetCmd.RSS.Rule.ID != "rule-1" {
		t.Fatalf("ParseArgs(rss rule reset-episodes) = (%+v, %v)", resetCmd, err)
	}

	itemsCmd, err := cli.ParseArgs([]string{
		"rss", "items", "--feed", "feed-1", "--rule", "rule-1",
		"--status", "episode_dup", "--q", "Frieren", "--limit", "20", "--offset", "5",
	})
	if err != nil || itemsCmd.RSS.Action != cli.RSSActionItems ||
		itemsCmd.RSS.Items.FeedID.OrElse("") != "feed-1" ||
		itemsCmd.RSS.Items.RuleID.OrElse("") != "rule-1" ||
		itemsCmd.RSS.Items.Status.OrElse("") != "episode_dup" ||
		itemsCmd.RSS.Items.Query.OrElse("") != "Frieren" ||
		itemsCmd.RSS.Items.Limit.OrElse(0) != 20 ||
		itemsCmd.RSS.Items.Offset.OrElse(0) != 5 {
		t.Fatalf("ParseArgs(rss items) = (%+v, %v)", itemsCmd, err)
	}
}

func assertParseRSSInvalid(t *testing.T) {
	t.Helper()
	badCases := [][]string{
		{"rss"},
		{"rss", "bogus"},
		{"rss", "refresh", "extra"},
		{"rss", "feed", "bogus"},
		{"rss", "feed", "ls", "extra"},
		{"rss", "feed", "get"},
		{"rss", "feed", "get", "../escape"},
		{"rss", "feed", "add", "--url", "https://pt.example/rss"},
		{"rss", "feed", "add", "--name", "PT"},
		{"rss", "feed", "add", "--name", "PT", "--url", "ftp://pt.example/rss"},
		{"rss", "feed", "add", "--name", "PT", "--url", "https://pt.example/rss", "--enabled=true", "--disabled"},
		{"rss", "feed", "add", "--name", "PT", "--url", "https://pt.example/rss", "--interval", "-5m"},
		{"rss", "feed", "add", "--name", "PT", "--url", "https://pt.example/rss", "extra"},
		{"rss", "feed", "edit"},
		{"rss", "feed", "edit", "feed-1"},
		{"rss", "feed", "edit", "feed-1", "--cookie", "a=1", "--clear-cookie"},
		{"rss", "feed", "edit", "feed-1", "--cookie", ""},
		{"rss", "feed", "edit", "feed-1", "--header", "X-A: 1", "--clear-headers"},
		{"rss", "feed", "rm"},
		{"rss", "feed", "refresh"},
		{"rss", "rule", "bogus"},
		{"rss", "rule", "ls", "extra"},
		{"rss", "rule", "get"},
		{"rss", "rule", "add"},
		{"rss", "rule", "add", "--name", "R", "--include", "["},
		{"rss", "rule", "add", "--name", "R", "--min-size", "10GiB", "--max-size", "100MiB"},
		{"rss", "rule", "add", "--name", "R", "--min-size", "1.5MiB"},
		{"rss", "rule", "add", "--name", "R", "--min-size", "-10M"},
		{"rss", "rule", "add", "--name", "R", "--min-size", "9999999999999TiB"},
		{"rss", "rule", "add", "--name", "R", "--max-per-poll", "-1"},
		{"rss", "rule", "add", "--name", "R", "--enabled=false", "--disabled"},
		{"rss", "rule", "edit", "rule-1"},
		{"rss", "rule", "edit", "rule-1", "--min-size", "5G", "--max-size", "1G"},
		{"rss", "rule", "rm"},
		{"rss", "rule", "reset-episodes"},
		{"rss", "rule", "test", "--feed", "feed-1"},
		{"rss", "rule", "test", "--rule-id", "rule-1"},
		{"rss", "rule", "test", "--rule-id", "rule-1", "--include", "1080p", "--feed", "feed-1"},
		{"rss", "rule", "test", "--rule-id", "rule-1", "--feed", "feed-1", "--sample", "Show S01E01"},
		{"rss", "rule", "test", "--include", "1080p", "--sample", ""},
		{"rss", "items", "--status", "bogus"},
		{"rss", "items", "--limit", "501"},
		{"rss", "items", "--offset", "-1"},
		{"rss", "items", "--q", "bad\nquery"},
		{"rss", "items", "extra"},
	}
	for _, args := range badCases {
		if _, err := cli.ParseArgs(args); err == nil {
			t.Fatalf("ParseArgs(%v) expected error, got nil", args)
		}
	}
}

func TestAutomationZeroSecretLeakage(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		cookieCanary = "SuperSecretCookieVal888"
		headerCanary = "SuperSecretHeaderTok777"
		passCanary   = "SuperSecretPasskey666"
		rpcCanary    = "SuperSecretRPCTok555"
	)

	vectors := [][]string{
		{"rss", "feed", "add", "--name", "PT", "--url", "ftp://pt.example/rss?passkey=" + passCanary},
		{"rss", "feed", "add", "--name", "PT", "--url", "https://pt.example/rss?rsskey=" + passCanary + "\n"},
		{"rss", "feed", "add", "--name", "PT", "--url", "https://pt.example/rss", "--cookie", cookieCanary + "\n"},
		{"rss", "feed", "add", "--name", "PT", "--url", "https://pt.example/rss", "--header", "Authorization: Bearer " + headerCanary + "\n"},
		{"rss", "feed", "add", "--name", "PT", "--url", "https://pt.example/rss", "--header", "Malformed " + headerCanary},
		{"rss", "feed", "add", "---cookie=" + cookieCanary},
		{"rss", "feed", "add", `---header="X-Secret: ` + headerCanary + `"`},
		{"rss", "feed", "add", "-H=" + headerCanary},
		{"watch", "status", "---secret=" + rpcCanary},
		{"watch", "status", "---rpc-secret=" + rpcCanary},
	}
	for _, vec := range vectors {
		_, err := cli.ParseArgs(vec)
		if err == nil {
			t.Fatalf("ParseArgs(%v) succeeded; want error", vec)
		}
		for _, canary := range []string{cookieCanary, headerCanary, passCanary, rpcCanary} {
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("ParseArgs(%v) leaked secret %q in error: %q", vec, canary, err.Error())
			}
		}
	}

	// Verify API client scrubs raw cookie and sensitive header values even if a remote server echoes them in an error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"bad_request","message":"rejected ` + cookieCanary + ` and ` + headerCanary + `"}`))
	}))
	defer srv.Close()

	client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: srv.URL, Token: rpcCanary, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	_, apiErr := client.CreateRSSFeed(context.Background(), cli.CreateRSSFeedRequest{
		Name:    "PT",
		URL:     "https://pt.example/rss",
		Cookie:  cookieCanary,
		Headers: map[string]string{"Authorization": "Bearer " + headerCanary},
	})
	if apiErr == nil || !errors.Is(apiErr, cli.ErrAPIStatus) {
		t.Fatalf("CreateRSSFeed error = %v, want ErrAPIStatus", apiErr)
	}
	for _, canary := range []string{cookieCanary, headerCanary, rpcCanary} {
		if strings.Contains(apiErr.Error(), canary) {
			t.Fatalf("APIClient error leaked %q: %q", canary, apiErr.Error())
		}
	}

	patchCookie := cookieCanary
	patchHdrs := map[string]string{"Authorization": "Bearer " + headerCanary}
	_, patchErr := client.PatchRSSFeed(context.Background(), "feed-1", cli.PatchRSSFeedRequest{
		Cookie:  &patchCookie,
		Headers: &patchHdrs,
	})
	if patchErr == nil || !errors.Is(patchErr, cli.ErrAPIStatus) {
		t.Fatalf("PatchRSSFeed error = %v, want ErrAPIStatus", patchErr)
	}
	for _, canary := range []string{cookieCanary, headerCanary, rpcCanary} {
		if strings.Contains(patchErr.Error(), canary) {
			t.Fatalf("PatchRSSFeed error leaked %q: %q", canary, patchErr.Error())
		}
	}
}

type recordedAutoReq struct {
	Method  string
	RawPath string
	Query   string
	Body    string
	Auth    string
}

func TestAPIClient_All18AutomationEndpointsAndEscaping(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		mu   sync.Mutex
		reqs []recordedAutoReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recordedAutoReq{
			Method:  r.Method,
			RawPath: r.URL.EscapedPath(),
			Query:   r.URL.RawQuery,
			Body:    string(body),
			Auth:    r.Header.Get("Authorization"),
		})
		mu.Unlock()
		serveMockAutomationAPI(w, r)
	}))
	defer srv.Close()

	client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: srv.URL, Token: "tok-auto", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx := context.Background()
	assertWatchClientCalls(t, ctx, client)
	assertRSSFeedClientCalls(t, ctx, client)
	assertRSSRuleAndItemsClientCalls(t, ctx, client)

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 18 {
		t.Fatalf("recorded %d API calls, want exactly 18: %+v", len(reqs), reqs)
	}
	for _, r := range reqs {
		if r.Auth != "Bearer tok-auto" {
			t.Fatalf("missing bearer token on %s %s", r.Method, r.RawPath)
		}
	}

	assertHasAutoReq(t, reqs, http.MethodGet, "/kakera/api/v1/watch/status", "")
	assertHasAutoReq(t, reqs, http.MethodPost, "/kakera/api/v1/watch/scan", "")
	assertHasAutoReq(t, reqs, http.MethodGet, "/kakera/api/v1/watch/history", "limit=20&offset=5&status=enqueued&watch_id=nas-1")
	assertHasAutoReq(t, reqs, http.MethodGet, "/kakera/api/v1/rss/feeds", "")
	assertHasAutoReq(t, reqs, http.MethodPost, "/kakera/api/v1/rss/feeds", "")
	assertHasAutoReq(t, reqs, http.MethodGet, "/kakera/api/v1/rss/feeds/feed%201", "")
	assertHasAutoReq(t, reqs, http.MethodPatch, "/kakera/api/v1/rss/feeds/feed%201", "")
	assertHasAutoReq(t, reqs, http.MethodDelete, "/kakera/api/v1/rss/feeds/feed%201", "")
	assertHasAutoReq(t, reqs, http.MethodPost, "/kakera/api/v1/rss/feeds/feed%201/refresh", "")
	assertHasAutoReq(t, reqs, http.MethodPost, "/kakera/api/v1/rss/refresh", "")
	assertHasAutoReq(t, reqs, http.MethodGet, "/kakera/api/v1/rss/rules", "")
	assertHasAutoReq(t, reqs, http.MethodPost, "/kakera/api/v1/rss/rules", "")
	assertHasAutoReq(t, reqs, http.MethodGet, "/kakera/api/v1/rss/rules/rule%231", "")
	assertHasAutoReq(t, reqs, http.MethodPatch, "/kakera/api/v1/rss/rules/rule%231", "")
	assertHasAutoReq(t, reqs, http.MethodDelete, "/kakera/api/v1/rss/rules/rule%231", "")
	assertHasAutoReq(t, reqs, http.MethodPost, "/kakera/api/v1/rss/rules/test", "")
	assertHasAutoReq(t, reqs, http.MethodDelete, "/kakera/api/v1/rss/rules/rule%231/episodes", "")
	assertHasAutoReq(t, reqs, http.MethodGet, "/kakera/api/v1/rss/items", "feed_id=feed-1&limit=10&offset=2&q=show&rule_id=rule-1&status=enqueued")
}

func assertWatchClientCalls(t *testing.T, ctx context.Context, client *cli.APIClient) {
	t.Helper()
	st, err := client.GetWatchStatus(ctx)
	if err != nil || !st.Enabled || len(st.Dirs) != 1 || strings.Contains(st.Dirs[0].LastError, "WATCHPASS") {
		t.Fatalf("GetWatchStatus = (%+v, %v)", st, err)
	}
	scan, err := client.ScanWatch(ctx, "nas-1")
	if err != nil || scan.DirsScanned != 1 || strings.Contains(strings.Join(scan.Errors, ","), "SCANPASS") {
		t.Fatalf("ScanWatch = (%+v, %v)", scan, err)
	}
	hist, err := client.ListWatchHistory(ctx, cli.WatchHistoryQuery{WatchID: "nas-1", Status: "enqueued", Limit: 20, Offset: 5})
	if err != nil || hist.Total != 1 || len(hist.Items) != 1 {
		t.Fatalf("ListWatchHistory = (%+v, %v)", hist, err)
	}
}

func assertRSSFeedClientCalls(t *testing.T, ctx context.Context, client *cli.APIClient) {
	t.Helper()
	feeds, err := client.ListRSSFeeds(ctx)
	if err != nil || len(feeds.Items) != 1 || strings.Contains(feeds.Items[0].URL, "FEEDPK") ||
		strings.Contains(feeds.Items[0].Headers["Authorization"], "HDRSEC") {
		t.Fatalf("ListRSSFeeds = (%+v, %v)", feeds, err)
	}
	if _, err := client.CreateRSSFeed(ctx, cli.CreateRSSFeedRequest{Name: "PT", URL: "https://pt.example/rss"}); err != nil {
		t.Fatalf("CreateRSSFeed: %v", err)
	}
	// ID with space verifies url.PathEscape(id) on all 4 feed-ID routes.
	if _, err := client.GetRSSFeed(ctx, "feed 1"); err != nil {
		t.Fatalf("GetRSSFeed: %v", err)
	}
	if _, err := client.PatchRSSFeed(ctx, "feed 1", cli.PatchRSSFeedRequest{ClearCookie: true}); err != nil {
		t.Fatalf("PatchRSSFeed: %v", err)
	}
	if _, err := client.DeleteRSSFeed(ctx, "feed 1"); err != nil {
		t.Fatalf("DeleteRSSFeed: %v", err)
	}
	if _, err := client.RefreshRSSFeed(ctx, "feed 1"); err != nil {
		t.Fatalf("RefreshRSSFeed: %v", err)
	}
	if _, err := client.RefreshAllRSSFeeds(ctx); err != nil {
		t.Fatalf("RefreshAllRSSFeeds: %v", err)
	}
}

func assertRSSRuleAndItemsClientCalls(t *testing.T, ctx context.Context, client *cli.APIClient) {
	t.Helper()
	if rules, err := client.ListRSSRules(ctx); err != nil || len(rules.Items) != 1 {
		t.Fatalf("ListRSSRules = (%+v, %v)", rules, err)
	}
	if _, err := client.CreateRSSRule(ctx, cli.CreateRSSRuleRequest{Name: "Anime", IncludeRegex: "1080p"}); err != nil {
		t.Fatalf("CreateRSSRule: %v", err)
	}
	// ID with '#' verifies url.PathEscape(id) on all 4 rule-ID routes.
	if _, err := client.GetRSSRule(ctx, "rule#1"); err != nil {
		t.Fatalf("GetRSSRule: %v", err)
	}
	newName := "Anime 4K"
	if _, err := client.PatchRSSRule(ctx, "rule#1", cli.PatchRSSRuleRequest{Name: &newName}); err != nil {
		t.Fatalf("PatchRSSRule: %v", err)
	}
	if _, err := client.DeleteRSSRule(ctx, "rule#1"); err != nil {
		t.Fatalf("DeleteRSSRule: %v", err)
	}
	testRes, err := client.TestRSSRule(ctx, cli.TestRSSRuleRequest{RuleID: "rule-1", FeedID: "feed-1"})
	if err != nil || testRes.MatchedItems != 1 || strings.Contains(testRes.Items[0].DownloadURLRedacted, "TESTDLKEY") {
		t.Fatalf("TestRSSRule = (%+v, %v)", testRes, err)
	}
	if resetRes, err := client.ResetRSSRuleEpisodes(ctx, "rule#1"); err != nil || resetRes.Deleted != 3 {
		t.Fatalf("ResetRSSRuleEpisodes = (%+v, %v)", resetRes, err)
	}
	items, err := client.ListRSSItems(ctx, cli.RSSItemsQuery{
		FeedID: "feed-1", RuleID: "rule-1", Status: "enqueued", Query: "show", Limit: 10, Offset: 2,
	})
	if err != nil || len(items.Items) != 1 ||
		strings.Contains(items.Items[0].GUID, "GUIDPK") ||
		strings.Contains(items.Items[0].DownloadURLRedacted, "ITEMPK") {
		t.Fatalf("ListRSSItems = (%+v, %v)", items, err)
	}
}

func assertHasAutoReq(t *testing.T, reqs []recordedAutoReq, method, rawPath, query string) {
	t.Helper()
	found := slices.ContainsFunc(reqs, func(r recordedAutoReq) bool {
		return r.Method == method && r.RawPath == rawPath && (query == "" || r.Query == query)
	})
	if !found {
		t.Fatalf("missing expected request %s %s (query=%q) in %+v", method, rawPath, query, reqs)
	}
}

func TestAPIClient_AutomationFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var zero cli.APIClient
	if _, err := zero.GetWatchStatus(ctx); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.GetWatchStatus = %v", err)
	}
	if _, err := zero.ScanWatch(ctx, ""); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.ScanWatch = %v", err)
	}
	if _, err := zero.ListRSSFeeds(ctx); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.ListRSSFeeds = %v", err)
	}
	if _, err := zero.TestRSSRule(ctx, cli.TestRSSRuleRequest{RuleID: "r1", FeedID: "f1"}); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.TestRSSRule = %v", err)
	}

	client, err := cli.NewAPIClient(cli.APIClientConfig{BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.GetRSSFeed(ctx, "../bad"); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("GetRSSFeed(../bad) = %v", err)
	}
	if _, err := client.PatchRSSFeed(ctx, "f1", cli.PatchRSSFeedRequest{}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("PatchRSSFeed(empty) = %v", err)
	}
	if _, err := client.PatchRSSRule(ctx, "r1", cli.PatchRSSRuleRequest{}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("PatchRSSRule(empty) = %v", err)
	}
	if _, err := client.TestRSSRule(ctx, cli.TestRSSRuleRequest{}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("TestRSSRule(empty) = %v", err)
	}
	if _, err := client.ListWatchHistory(ctx, cli.WatchHistoryQuery{Limit: 999}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("ListWatchHistory(limit=999) = %v", err)
	}
	if _, err := client.ListRSSItems(ctx, cli.RSSItemsQuery{Status: "bad"}); !errors.Is(err, cli.ErrInvalidArgs) {
		t.Fatalf("ListRSSItems(bad status) = %v", err)
	}
}

func TestRunAutomationCommands_HumanAndJSONRendering(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv := httptest.NewServer(http.HandlerFunc(serveMockAutomationAPI))
	defer srv.Close()

	run := func(args ...string) string {
		t.Helper()
		full := append(args, "--api-url", srv.URL, "--color", "never")
		parsed, err := cli.ParseArgs(full)
		if err != nil {
			t.Fatalf("ParseArgs(%v): %v", full, err)
		}
		var out bytes.Buffer
		if err := cli.RunClientCommandWithOptions(context.Background(), parsed, cli.ClientExecOptions{
			Stdout:     &out,
			HTTPClient: srv.Client(),
		}); err != nil {
			t.Fatalf("run(%v): %v", full, err)
		}
		return out.String()
	}

	assertContains := func(name, got string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(got, w) {
				t.Fatalf("%s missing %q:\n%s", name, w, got)
			}
		}
	}

	assertContains("watch status", run("watch", "status"), "Automation:", "nas-1", "/watch/inbox")
	assertContains("watch status --json", run("watch", "status", "--json"), `"watch_enabled": true`)
	assertContains("watch scan", run("watch", "scan", "--id", "nas-1"), "Scanned", "nas-1", "0123456789abcdef")
	assertContains("watch scan all", run("watch", "scan"), "Scanned")
	assertContains("watch history", run("watch", "history"), "WATCH", "nas-1", "ep01.torrent")
	assertContains("rss refresh", run("rss", "refresh"), "Refreshed RSS feeds", "AnimePT")
	feedLSOut := run("rss", "feed", "ls")
	assertContains("rss feed ls", feedLSOut, "AnimePT", "https://pt.example/rss")
	feedGetOut := run("rss", "feed", "get", "feed-1")
	assertContains("rss feed get", feedGetOut, "RSS Feed:", "Has Cookie:", "true")
	assertContains("rss feed add", run("rss", "feed", "add", "--name", "AnimePT", "--url", "https://pt.example/rss"), "RSS Feed:", "AnimePT")
	assertContains("rss feed edit", run("rss", "feed", "edit", "feed-1", "--enabled=false", "--clear-cookie", "--tags", ""), "RSS Feed:")
	assertContains("rss feed rm", run("rss", "feed", "rm", "feed-1"), "Deleted", "feed-1")
	assertContains("rss feed refresh", run("rss", "feed", "refresh", "feed-1"), "Refreshed", "AnimePT")
	assertContains("rss rule ls", run("rss", "rule", "ls"), "PRIO", "Anime 1080p")
	assertContains("rss rule get", run("rss", "rule", "get", "rule-1"), "RSS Rule:", "Smart Episode:")
	assertContains("rss rule add", run("rss", "rule", "add", "--name", "Anime 1080p", "--min-size", "100MiB", "--max-size", "10GiB"), "RSS Rule:")
	assertContains("rss rule edit", run("rss", "rule", "edit", "rule-1", "--priority", "10", "--feeds", "", "--tags", ""), "RSS Rule:")
	assertContains("rss rule rm", run("rss", "rule", "rm", "rule-1"), "Deleted", "rule-1")
	assertContains("rss rule test", run("rss", "rule", "test", "--rule-id", "rule-1", "--feed", "feed-1"), "Dry-Run Result:", "MATCH", "S01E02")
	assertContains("rss rule test draft", run("rss", "rule", "test", "--include", "1080p", "--sample", "Show S01E02 1080p"), "Dry-Run Result:", "MATCH")
	assertContains("rss rule reset-episodes", run("rss", "rule", "reset-episodes", "rule-1"), "Reset", "3 record(s)")
	itemsOut := run("rss", "items")
	assertContains("rss items", itemsOut, "STATUS", "Show S01E02 1080p")
	itemsJSONOut := run("rss", "items", "--json")
	assertContains("rss items --json", itemsJSONOut, `"total": 1`)

	// Ensure rendered outputs never leak passkeys, dlkeys, or sensitive headers.
	combinedOut := feedLSOut + feedGetOut + itemsOut + itemsJSONOut
	for _, secret := range []string{"FEEDPK", "HDRSEC", "GUIDPK", "ITEMPK"} {
		if strings.Contains(combinedOut, secret) {
			t.Fatalf("rendered output leaked secret %q", secret)
		}
	}

	assertAutomationRendererEdgeCases(t)
}

func assertAutomationRendererEdgeCases(t *testing.T) {
	t.Helper()
	styler := termstyle.NewStyler(false)
	for _, tc := range []struct {
		name string
		fn   func(io.Writer) error
		want string
	}{
		{"empty watch dirs", func(w io.Writer) error { return cli.RenderWatchStatus(w, cli.WatchStatusDTO{}, styler) }, "No watch directories configured."},
		{"empty watch history", func(w io.Writer) error { return cli.RenderWatchHistory(w, cli.WatchHistoryPageDTO{}, styler) }, "No watch history entries found."},
		{"empty rss feeds", func(w io.Writer) error { return cli.RenderRSSFeedList(w, cli.RSSFeedListResponse{}, styler) }, "No RSS feeds found."},
		{"empty rss rules", func(w io.Writer) error { return cli.RenderRSSRuleList(w, cli.RSSRuleListResponse{}, styler) }, "No RSS rules found."},
		{"empty rss test", func(w io.Writer) error { return cli.RenderRSSRuleTest(w, cli.TestRSSRuleResponse{}, styler) }, "No items evaluated."},
		{"empty rss items", func(w io.Writer) error { return cli.RenderRSSItems(w, cli.RSSItemsPageDTO{}, styler) }, "No RSS items found."},
		{"refresh not modified", func(w io.Writer) error {
			return cli.RenderRSSRefreshSummary(w, cli.RSSRefreshSummaryDTO{FeedID: "f1", NotModified: true}, styler)
		}, "not modified"},
		{"refresh error", func(w io.Writer) error {
			return cli.RenderRSSRefreshSummary(w, cli.RSSRefreshSummaryDTO{FeedID: "f1", Error: "\x1b[31mboom https://pt.example/r?passkey=ERRPK\x1b[0m"}, styler)
		}, "Failed"},
		{"paginated history", func(w io.Writer) error {
			return cli.RenderWatchHistory(w, cli.WatchHistoryPageDTO{
				Total: 25, Limit: 10, Offset: 10,
				Items: []cli.WatchHistoryItemDTO{{WatchID: "w1", Kind: "torrent", Status: "error", RelPath: "bad.torrent", ErrorMessage: "parse failed"}},
			}, styler)
		}, "Showing 1 of 25 history entries (offset 10)"},
	} {
		var buf bytes.Buffer
		if err := tc.fn(&buf); err != nil {
			t.Fatalf("%s error: %v", tc.name, err)
		}
		if !strings.Contains(buf.String(), tc.want) {
			t.Fatalf("%s = %q, want %q", tc.name, buf.String(), tc.want)
		}
		if strings.Contains(buf.String(), "ERRPK") || strings.Contains(buf.String(), "\x1b[") {
			t.Fatalf("%s leaked secret or raw ANSI: %q", tc.name, buf.String())
		}
	}
}

func serveMockAutomationAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/watch/status":
		_ = jsonv2.MarshalWrite(w, cli.WatchStatusDTO{
			Enabled: true, WatchEnabled: true, PollInterval: "10s", SettleDelay: "2s",
			MaxFileSizeBytes: 10 << 20, ActiveDirs: 1, ScansTotal: 4, EnqueuedTotal: 2,
			Dirs: []cli.WatchDirStatusDTO{{
				ID: "nas-1", Path: "/watch/inbox", Enabled: true, Category: "anime",
				LastError: "err https://u:WATCHPASS@host/x",
			}},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/watch/scan":
		_ = jsonv2.MarshalWrite(w, cli.WatchScanResultDTO{
			WatchID: "nas-1", DirsScanned: 1, FilesSeen: 2, FilesEnqueued: 1, TasksEnqueued: 1,
			TaskIDs: []string{"0123456789abcdef"},
			Errors:  []string{"warn https://host/t?passkey=SCANPASS"},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/watch/history":
		_ = jsonv2.MarshalWrite(w, cli.WatchHistoryPageDTO{
			Total: 1, Limit: 50, Offset: 0,
			Items: []cli.WatchHistoryItemDTO{{
				ID: 1, WatchID: "nas-1", RelPath: "ep01.torrent", Kind: "torrent",
				Status: "enqueued", EnqueuedCount: 1, Category: "anime", ProcessedAt: "2026-12-25T10:00:00Z",
			}},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/rss/feeds":
		_ = jsonv2.MarshalWrite(w, cli.RSSFeedListResponse{Items: []cli.RSSFeedDTO{sampleMockFeedDTO()}})
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/rss/feeds":
		w.WriteHeader(http.StatusCreated)
		_ = jsonv2.MarshalWrite(w, sampleMockFeedDTO())
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/rss/refresh":
		_ = jsonv2.MarshalWrite(w, cli.RSSRefreshAllDTO{
			FeedsTotal: 1, FeedsOK: 1, ItemsEnqueued: 1,
			Results: []cli.RSSRefreshSummaryDTO{{FeedID: "feed-1", FeedName: "AnimePT", ItemsFetched: 5, ItemsEnqueued: 1}},
		})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/rss/feeds/") && strings.HasSuffix(r.URL.Path, "/refresh"):
		_ = jsonv2.MarshalWrite(w, cli.RSSRefreshSummaryDTO{FeedID: "feed-1", FeedName: "AnimePT", ItemsFetched: 5, ItemsEnqueued: 1})
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/rss/feeds/") && r.Method == http.MethodDelete:
		_ = jsonv2.MarshalWrite(w, cli.StatusResponse{Status: "ok"})
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/rss/feeds/"):
		_ = jsonv2.MarshalWrite(w, sampleMockFeedDTO())
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/rss/rules":
		_ = jsonv2.MarshalWrite(w, cli.RSSRuleListResponse{Items: []cli.RSSRuleDTO{sampleMockRuleDTO()}})
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/rss/rules":
		w.WriteHeader(http.StatusCreated)
		_ = jsonv2.MarshalWrite(w, sampleMockRuleDTO())
	case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/rss/rules/test":
		_ = jsonv2.MarshalWrite(w, cli.TestRSSRuleResponse{
			RuleID: "rule-1", FeedID: "feed-1", TotalItems: 1, MatchedItems: 1,
			Items: []cli.TestRSSRuleItemDTO{{
				Title: "Show S01E02 1080p", DownloadURLRedacted: "https://pt.example/dl?dlkey=TESTDLKEY",
				Matched: true, EpisodeKeys: []string{"S01E02"}, DedupStatus: "new", Category: "anime",
			}},
		})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/rss/rules/") && strings.HasSuffix(r.URL.Path, "/episodes"):
		_ = jsonv2.MarshalWrite(w, cli.ResetRSSEpisodesResponse{RuleID: "rule-1", Deleted: 3})
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/rss/rules/") && r.Method == http.MethodDelete:
		_ = jsonv2.MarshalWrite(w, cli.StatusResponse{Status: "ok"})
	case strings.HasPrefix(r.URL.Path, "/kakera/api/v1/rss/rules/"):
		_ = jsonv2.MarshalWrite(w, sampleMockRuleDTO())
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/rss/items":
		_ = jsonv2.MarshalWrite(w, cli.RSSItemsPageDTO{
			Total: 1, Limit: 50, Offset: 0,
			Items: []cli.RSSSeenItemDTO{{
				ID: 1, FeedID: "feed-1", RuleID: "rule-1", Status: "enqueued",
				GUID: "https://pt.example/item?passkey=GUIDPK", EpisodeKey: "S01E02",
				Title: "Show S01E02 1080p", DownloadURLRedacted: "https://pt.example/dl?passkey=ITEMPK",
				SizeBytes: 512 << 20, TaskID: "0123456789abcdef", SeenAt: "2026-12-25T10:00:00Z",
			}},
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestRunAutomationCommands_WirePayloads(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		mu       sync.Mutex
		lastBody map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		if len(bytes.TrimSpace(raw)) > 0 {
			_ = jsonv2.Unmarshal(raw, &decoded)
		}
		mu.Lock()
		lastBody = decoded
		mu.Unlock()
		serveMockAutomationAPI(w, r)
	}))
	defer srv.Close()

	run := func(args ...string) map[string]any {
		t.Helper()
		full := append(args, "--api-url", srv.URL, "--color", "never")
		parsed, err := cli.ParseArgs(full)
		if err != nil {
			t.Fatalf("ParseArgs(%v): %v", full, err)
		}
		var out bytes.Buffer
		if err := cli.RunClientCommandWithOptions(context.Background(), parsed, cli.ClientExecOptions{
			Stdout:     &out,
			HTTPClient: srv.Client(),
		}); err != nil {
			t.Fatalf("run(%v): %v", full, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return lastBody
	}

	// Patch feed: omitting cookie/headers leaves them absent; clear_cookie=true & default_tags=[] sent explicitly.
	feedPatch := run("rss", "feed", "edit", "feed-1", "--clear-cookie", "--clear-headers", "--tags", "", "--enabled=false")
	if _, hasCookie := feedPatch["cookie"]; hasCookie {
		t.Fatalf("feed edit unexpectedly included cookie: %+v", feedPatch)
	}
	if _, hasHdrs := feedPatch["headers"]; hasHdrs {
		t.Fatalf("feed edit unexpectedly included headers: %+v", feedPatch)
	}
	if feedPatch["clear_cookie"] != true || feedPatch["clear_headers"] != true || feedPatch["enabled"] != false {
		t.Fatalf("feed edit payload mismatch: %+v", feedPatch)
	}
	if tags, ok := feedPatch["default_tags"].([]any); !ok || len(tags) != 0 {
		t.Fatalf("feed edit default_tags = %#v, want empty slice", feedPatch["default_tags"])
	}

	// Create rule: verify IEC byte sizes, stop_on_match=false, disabled -> enabled=false.
	ruleAdd := run("rss", "rule", "add", "--name", "Anime", "--min-size", "100MiB", "--max-size", "10GiB", "--stop-on-match=false", "--disabled")
	if ruleAdd["min_size_bytes"] != float64(100<<20) || ruleAdd["max_size_bytes"] != float64(10<<30) ||
		ruleAdd["stop_on_match"] != false || ruleAdd["enabled"] != false {
		t.Fatalf("rule add payload mismatch: %+v", ruleAdd)
	}

	// Test draft rule with --sample: sends rule object and sample_items, no rule_id or feed_id.
	ruleTest := run("rss", "rule", "test", "--include", "1080p", "--smart-episode", "--sample", "Show S01E01 1080p")
	if _, hasID := ruleTest["rule_id"]; hasID {
		t.Fatalf("draft test unexpectedly set rule_id: %+v", ruleTest)
	}
	ruleObj, ok := ruleTest["rule"].(map[string]any)
	if !ok || ruleObj["include_regex"] != "1080p" || ruleObj["smart_episode"] != true {
		t.Fatalf("draft test rule object mismatch: %+v", ruleTest)
	}
	samples, ok := ruleTest["sample_items"].([]any)
	if !ok || len(samples) != 1 {
		t.Fatalf("draft test sample_items mismatch: %+v", ruleTest)
	}
}

func sampleMockFeedDTO() cli.RSSFeedDTO {
	return cli.RSSFeedDTO{
		ID:              "feed-1",
		Name:            "AnimePT",
		URL:             "https://pt.example/rss?passkey=FEEDPK",
		Enabled:         true,
		PollInterval:    "15m",
		HasCookie:       true,
		Headers:         map[string]string{"Authorization": "Bearer HDRSEC", "X-Custom": "ok"},
		DefaultCategory: "anime",
		DefaultTags:     []string{"hd"},
		LastItemCount:   12,
	}
}

func sampleMockRuleDTO() cli.RSSRuleDTO {
	return cli.RSSRuleDTO{
		ID: "rule-1", Name: "Anime 1080p", Enabled: true, Priority: 100,
		FeedIDs: []string{"feed-1"}, IncludeRegex: "1080p", MatchFields: []string{"title"},
		MinSizeBytes: 100 << 20, MaxSizeBytes: 10 << 30, SmartEpisode: true,
		Category: "anime", Tags: []string{"hd"}, StopOnMatch: true, MatchedCount: 7,
	}
}
