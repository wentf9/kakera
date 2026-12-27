package automation_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
)

type fakeRSSStore struct {
	mu           sync.Mutex
	feeds        map[string]automation.RSSFeedRecord
	rules        map[string]automation.RSSRule
	seen         []automation.RSSSeenItemRecord
	episodes     map[string]map[string]automation.RSSRuleEpisodeRecord
	pruneCutoffs []time.Time
	pruneCh      chan time.Time
	pollStateErr error
}

func newFakeRSSStore() *fakeRSSStore {
	return &fakeRSSStore{
		feeds:    make(map[string]automation.RSSFeedRecord),
		rules:    make(map[string]automation.RSSRule),
		episodes: make(map[string]map[string]automation.RSSRuleEpisodeRecord),
		pruneCh:  make(chan time.Time, 8),
	}
}

func (s *fakeRSSStore) ListRSSFeeds(_ context.Context) ([]automation.RSSFeedRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]automation.RSSFeedRecord, 0, len(s.feeds))
	for _, f := range s.feeds {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b automation.RSSFeedRecord) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (s *fakeRSSStore) GetRSSFeed(_ context.Context, id string) (automation.RSSFeedRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.feeds[id]
	if !ok {
		return automation.RSSFeedRecord{}, fmt.Errorf("%w: feed %s", ports.ErrNotFound, id)
	}
	return f, nil
}

func (s *fakeRSSStore) CreateRSSFeed(_ context.Context, rec automation.RSSFeedRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.feeds {
		if existing.Name == rec.Name {
			return fmt.Errorf("%w: feed %q", ports.ErrAlreadyExists, rec.Name)
		}
	}
	s.feeds[rec.ID] = rec
	return nil
}

func (s *fakeRSSStore) UpdateRSSFeed(_ context.Context, rec automation.RSSFeedRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.feeds[rec.ID]
	if !ok {
		return fmt.Errorf("%w: feed %s", ports.ErrNotFound, rec.ID)
	}
	for _, existing := range s.feeds {
		if existing.ID != rec.ID && existing.Name == rec.Name {
			return fmt.Errorf("%w: feed %q", ports.ErrAlreadyExists, rec.Name)
		}
	}
	cur.Name = rec.Name
	cur.URL = rec.URL
	cur.Enabled = rec.Enabled
	cur.PollInterval = rec.PollInterval
	cur.Cookie = rec.Cookie
	cur.Headers = rec.Headers
	cur.UserAgent = rec.UserAgent
	cur.Backfill = rec.Backfill
	cur.DefaultCategory = rec.DefaultCategory
	cur.DefaultTags = slices.Clone(rec.DefaultTags)
	cur.UpdatedAt = rec.UpdatedAt
	s.feeds[rec.ID] = cur
	return nil
}

func (s *fakeRSSStore) DeleteRSSFeed(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.feeds[id]; !ok {
		return fmt.Errorf("%w: feed %s", ports.ErrNotFound, id)
	}
	delete(s.feeds, id)
	return nil
}

func (s *fakeRSSStore) UpdateRSSFeedPollState(_ context.Context, state automation.RSSFeedPollState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pollStateErr != nil {
		return s.pollStateErr
	}
	cur, ok := s.feeds[state.ID]
	if !ok {
		return fmt.Errorf("%w: feed %s", ports.ErrNotFound, state.ID)
	}
	cur.ETag = state.ETag
	cur.LastModified = state.LastModified
	cur.Seeded = state.Seeded
	cur.ConsecutiveFailures = state.ConsecutiveFailures
	cur.LastAttemptAt = state.LastAttemptAt
	cur.LastSuccessAt = state.LastSuccessAt
	cur.NextPollAt = state.NextPollAt
	cur.LastError = state.LastError
	cur.LastItemCount = state.LastItemCount
	cur.UpdatedAt = state.UpdatedAt
	s.feeds[state.ID] = cur
	return nil
}

func (s *fakeRSSStore) ListRSSRules(_ context.Context) ([]automation.RSSRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]automation.RSSRule, 0, len(s.rules))
	for _, r := range s.rules {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b automation.RSSRule) int {
		if a.Priority != b.Priority {
			if a.Priority < b.Priority {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (s *fakeRSSStore) GetRSSRule(_ context.Context, id string) (automation.RSSRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rules[id]
	if !ok {
		return automation.RSSRule{}, fmt.Errorf("%w: rule %s", ports.ErrNotFound, id)
	}
	return r, nil
}

func (s *fakeRSSStore) CreateRSSRule(_ context.Context, rule automation.RSSRule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.rules {
		if existing.Name == rule.Name {
			return fmt.Errorf("%w: rule %q", ports.ErrAlreadyExists, rule.Name)
		}
	}
	s.rules[rule.ID] = rule
	return nil
}

func (s *fakeRSSStore) UpdateRSSRule(_ context.Context, rule automation.RSSRule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.rules[rule.ID]
	if !ok {
		return fmt.Errorf("%w: rule %s", ports.ErrNotFound, rule.ID)
	}
	rule.MatchedCount = cur.MatchedCount
	rule.LastMatchedAt = cur.LastMatchedAt
	rule.CreatedAt = cur.CreatedAt
	s.rules[rule.ID] = rule
	return nil
}

func (s *fakeRSSStore) DeleteRSSRule(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rules[id]; !ok {
		return fmt.Errorf("%w: rule %s", ports.ErrNotFound, id)
	}
	delete(s.rules, id)
	delete(s.episodes, id)
	return nil
}

func (s *fakeRSSStore) IncrementRSSRuleMatched(_ context.Context, id string, delta int64, matchedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.rules[id]
	if !ok {
		return fmt.Errorf("%w: rule %s", ports.ErrNotFound, id)
	}
	cur.MatchedCount += delta
	if matchedAt.After(cur.LastMatchedAt) {
		cur.LastMatchedAt = matchedAt
	}
	s.rules[id] = cur
	return nil
}

func (s *fakeRSSStore) HasRSSSeenByItemKey(_ context.Context, feedID, itemKey string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.seen {
		if item.FeedID == feedID && item.ItemKey == itemKey {
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeRSSStore) HasRSSSeenByLinkOrInfoHash(_ context.Context, linkHash, infoHash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.seen {
		if item.Status != automation.RSSItemStatusEnqueued && item.Status != automation.RSSItemStatusDuplicate {
			continue
		}
		if linkHash != "" && item.LinkHash == linkHash {
			return true, nil
		}
		if infoHash != "" && item.InfoHash == infoHash {
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeRSSStore) InsertRSSSeenItems(_ context.Context, items []automation.RSSSeenItemRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var inserted int64
	for _, item := range items {
		dup := false
		for _, cur := range s.seen {
			if cur.FeedID == item.FeedID && cur.ItemKey == item.ItemKey {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		item.ID = int64(len(s.seen) + 1)
		s.seen = append(s.seen, item)
		inserted++
	}
	return inserted, nil
}

func (s *fakeRSSStore) ListRSSSeenItems(_ context.Context, filter automation.RSSSeenItemFilter) (automation.RSSSeenItemPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matched []automation.RSSSeenItemRecord
	for _, item := range s.seen {
		if filter.FeedID != "" && item.FeedID != filter.FeedID {
			continue
		}
		if filter.RuleID != "" && item.RuleID != filter.RuleID {
			continue
		}
		if filter.Status.IsValid() && item.Status != filter.Status {
			continue
		}
		if filter.Query != "" && !strings.Contains(strings.ToLower(item.Title), strings.ToLower(filter.Query)) {
			continue
		}
		matched = append(matched, item)
	}
	total := int64(len(matched))
	if filter.Offset >= len(matched) {
		return automation.RSSSeenItemPage{Items: nil, Total: total}, nil
	}
	matched = matched[filter.Offset:]
	if filter.Limit > 0 && len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	return automation.RSSSeenItemPage{Items: slices.Clone(matched), Total: total}, nil
}

func (s *fakeRSSStore) HasRSSRuleEpisode(_ context.Context, ruleID, episodeKey string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.episodes[ruleID][episodeKey]
	return ok, nil
}

func (s *fakeRSSStore) RecordRSSRuleEpisodes(_ context.Context, records []automation.RSSRuleEpisodeRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var inserted int64
	for _, rec := range records {
		m := s.episodes[rec.RuleID]
		if m == nil {
			m = make(map[string]automation.RSSRuleEpisodeRecord)
			s.episodes[rec.RuleID] = m
		}
		if _, exists := m[rec.EpisodeKey]; !exists {
			m[rec.EpisodeKey] = rec
			inserted++
		}
	}
	return inserted, nil
}

func (s *fakeRSSStore) ResetRSSRuleEpisodes(_ context.Context, ruleID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rules[ruleID]; !ok {
		return 0, fmt.Errorf("%w: rule %s", ports.ErrNotFound, ruleID)
	}
	n := int64(len(s.episodes[ruleID]))
	delete(s.episodes, ruleID)
	return n, nil
}

func (s *fakeRSSStore) PruneAutomationHistory(_ context.Context, cutoff time.Time) (int64, int64, error) {
	s.mu.Lock()
	s.pruneCutoffs = append(s.pruneCutoffs, cutoff)
	kept := s.seen[:0]
	var deleted int64
	for _, item := range s.seen {
		if item.SeenAt.Before(cutoff) {
			deleted++
			continue
		}
		kept = append(kept, item)
	}
	s.seen = kept
	s.mu.Unlock()
	select {
	case s.pruneCh <- cutoff:
	default:
	}
	return deleted, 0, nil
}

func (s *fakeRSSStore) SeenSnapshot() []automation.RSSSeenItemRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

type fakeHTTPProvider struct {
	mu                 sync.Mutex
	transport          http.RoundTripper
	torrentCookiesSeen []string
	fetchTorrentFn     func(ctx context.Context, rawURL, cookie string, maxBytes int64, timeout time.Duration) ([]byte, error)
}

func newFakeHTTPProvider() *fakeHTTPProvider {
	return &fakeHTTPProvider{transport: http.DefaultTransport}
}

func (p *fakeHTTPProvider) SubscriptionHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: p.transport, Timeout: timeout}
}

func (p *fakeHTTPProvider) FetchTorrentMeta(
	ctx context.Context,
	rawURL string,
	cookie string,
	maxBytes int64,
	timeout time.Duration,
) ([]byte, error) {
	p.mu.Lock()
	p.torrentCookiesSeen = append(p.torrentCookiesSeen, cookie)
	fn := p.fetchTorrentFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, rawURL, cookie, maxBytes, timeout)
	}
	client := p.SubscriptionHTTPClient(timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
}

func newTestRSSController(
	t *testing.T,
	clk *manualWatchClock,
	st *fakeRSSStore,
	enq *fakeTaskEnqueuer,
	hp *fakeHTTPProvider,
	logBuf *bytes.Buffer,
	maxConc int,
) *automation.RSSController {
	t.Helper()
	var logger *slog.Logger
	if logBuf != nil {
		logger = slog.New(slog.NewTextHandler(logBuf, nil))
	}
	maxFeed, _ := option.NewByteSize(4 << 20)
	ctrl, err := automation.NewRSSController(automation.RSSControllerConfig{
		Enabled:              true,
		DefaultInterval:      algebraic.FromStdDuration(10 * time.Minute),
		MinInterval:          algebraic.FromStdDuration(time.Minute),
		FetchTimeout:         algebraic.FromStdDuration(5 * time.Second),
		MaxFeedBytes:         maxFeed,
		MaxConcurrentFetches: maxConc,
		MaxItemsPerFeed:      200,
		SeenRetentionDays:    30,
		Clock:                clk,
		HTTP:                 hp,
		Enqueuer:             enq,
		Store:                st,
		Logger:               logger,
	})
	if err != nil {
		t.Fatalf("NewRSSController: %v", err)
	}
	return ctrl
}

func waitManualClockArmed(t *testing.T, clk *manualWatchClock) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for clk.active.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if clk.active.Load() == 0 {
		t.Fatal("timed out waiting for scheduler timer to arm")
	}
}

func assertBackoffSequence(t *testing.T, ctx context.Context, ctrl *automation.RSSController, clk *manualWatchClock, feedID string) int {
	t.Helper()
	expectedBackoffs := []time.Duration{
		10 * time.Minute,
		20 * time.Minute,
		40 * time.Minute,
		80 * time.Minute,
		160 * time.Minute,
		320 * time.Minute,
		6 * time.Hour,
		6 * time.Hour,
	}
	for i, wantBackoff := range expectedBackoffs {
		clk.Advance(time.Minute)
		now := clk.Now()
		errSum, err := ctrl.RefreshFeed(ctx, feedID)
		if err != nil || errSum.Error == "" {
			t.Fatalf("failure %d: got (%+v, %v)", i+1, errSum, err)
		}
		if strings.Contains(errSum.Error, "TOPSECRET999") {
			t.Fatalf("error summary leaked passkey: %q", errSum.Error)
		}
		gotFeed, err := ctrl.GetFeed(ctx, feedID)
		if err != nil {
			t.Fatal(err)
		}
		if gotFeed.ConsecutiveFailures != i+1 || gotFeed.NextPollAt.Sub(now) != wantBackoff {
			t.Fatalf("failure %d: failures=%d backoff=%s want=%s", i+1, gotFeed.ConsecutiveFailures, gotFeed.NextPollAt.Sub(now), wantBackoff)
		}
	}
	return len(expectedBackoffs)
}

func TestRSSController_ConditionalGETBackfillAndBackoff(t *testing.T) {
	defer goleak.VerifyNone(t)
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	st := newFakeRSSStore()
	enq := newFakeTaskEnqueuer("anime")
	hp := newFakeHTTPProvider()
	var logBuf bytes.Buffer
	ctrl := newTestRSSController(t, clk, st, enq, hp, &logBuf, 2)
	defer func() { _ = ctrl.Close() }()

	var mode atomic.Int32
	var seenIfNoneMatch, seenIfModSince atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenIfNoneMatch.Store(r.Header.Get("If-None-Match"))
		seenIfModSince.Store(r.Header.Get("If-Modified-Since"))
		switch mode.Load() {
		case 0:
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", "Fri, 25 Dec 2026 12:00:00 GMT")
			_, _ = io.WriteString(w, `<rss version="2.0"><channel>
				<item><title>[SubsPlease] Frieren - 01</title><guid>g1</guid><link>magnet:?xt=urn:btih:`+testHashHexA+`</link></item>
			</channel></rss>`)
		case 1:
			w.WriteHeader(http.StatusNotModified)
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		case 3:
			w.Header().Set("ETag", `"v2"`)
			_, _ = io.WriteString(w, `<rss version="2.0"><channel>
				<item><title>[SubsPlease] Frieren - 01</title><guid>g1</guid><link>magnet:?xt=urn:btih:`+testHashHexA+`</link></item>
				<item><title>[SubsPlease] Frieren - 02</title><guid>g2</guid><link>magnet:?xt=urn:btih:`+testHashHexB+`</link></item>
			</channel></rss>`)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	feed, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name: "PTAnime", URL: srv.URL + "/rss.xml?passkey=TOPSECRET999", Backfill: false, DefaultCategory: "anime",
	})
	if err != nil || strings.Contains(feed.URL, "TOPSECRET999") {
		t.Fatalf("CreateFeed = (%+v, %v)", feed, err)
	}
	if _, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "AllFrieren", IncludeRegex: "frieren"}); err != nil {
		t.Fatal(err)
	}

	// 1. Initial backfill=false silent seed.
	sum, err := ctrl.RefreshFeed(ctx, feed.ID)
	if err != nil || !sum.Seeded || sum.ItemsSeeded != 1 || sum.ItemsEnqueued != 0 || len(enq.uriReqs) != 0 {
		t.Fatalf("expected silent seed with 0 enqueues, got sum=%+v err=%v enq=%d", sum, err, len(enq.uriReqs))
	}

	// 2. Conditional GET -> 304 Not Modified.
	mode.Store(1)
	clk.Advance(10 * time.Minute)
	sum304, err := ctrl.RefreshFeed(ctx, feed.ID)
	if err != nil || !sum304.NotModified || seenIfNoneMatch.Load() != `"v1"` || seenIfModSince.Load() != "Fri, 25 Dec 2026 12:00:00 GMT" {
		t.Fatalf("RefreshFeed(304) = (%+v, %v), etag=%v ims=%v", sum304, err, seenIfNoneMatch.Load(), seenIfModSince.Load())
	}

	// 3. Exponential backoff on consecutive errors capped at 6h.
	mode.Store(2)
	errCount := assertBackoffSequence(t, ctx, ctrl, clk, feed.ID)

	// 4. Recovery resets failures and enqueues only new item g2 (not seeded g1).
	mode.Store(3)
	clk.Advance(time.Minute)
	recSum, err := ctrl.RefreshFeed(ctx, feed.ID)
	if err != nil || recSum.ItemsEnqueued != 1 || len(recSum.TaskIDs) != 1 {
		t.Fatalf("expected 1 new enqueue after recovery, got (%+v, %v)", recSum, err)
	}
	gotFeed, err := ctrl.GetFeed(ctx, feed.ID)
	if err != nil || gotFeed.ConsecutiveFailures != 0 || gotFeed.LastError != "" {
		t.Fatalf("recovery did not reset poll error state: %+v, err=%v", gotFeed, err)
	}
	metrics := ctrl.Metrics()
	if metrics.PollsOKTotal != 2 || metrics.PollsNotModifiedTotal != 1 || metrics.PollsErrorTotal != uint64(errCount) ||
		metrics.ItemsSeededTotal != 1 || metrics.ItemsEnqueuedTotal != 1 {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}
	if strings.Contains(logBuf.String(), "TOPSECRET999") {
		t.Fatalf("logs leaked passkey: %s", logBuf.String())
	}
}

type redirectCapture struct {
	originCookie, originAuth, originCustom         atomic.Value
	otherCookie, otherAuth, otherAPIKey, otherCust atomic.Value
	bounceCookie, bounceAuth                       atomic.Value
}

func startRedirectTestServers(t *testing.T, cap *redirectCapture) (originSrv, otherSrv *httptest.Server) {
	t.Helper()
	var otherURL string
	originSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			cap.originCookie.Store(r.Header.Get("Cookie"))
			cap.originAuth.Store(r.Header.Get("Authorization"))
			cap.originCustom.Store(r.Header.Get("X-Custom"))
			_, _ = io.WriteString(w, `<rss version="2.0"><channel></channel></rss>`)
		case "/cross":
			http.Redirect(w, r, otherURL+"/final", http.StatusFound)
		case "/bounce":
			http.Redirect(w, r, otherURL+"/bounce-back", http.StatusFound)
		case "/land":
			cap.bounceCookie.Store(r.Header.Get("Cookie"))
			cap.bounceAuth.Store(r.Header.Get("Authorization"))
			_, _ = io.WriteString(w, `<rss version="2.0"><channel></channel></rss>`)
		}
	}))
	otherSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/final":
			cap.otherCookie.Store(r.Header.Get("Cookie"))
			cap.otherAuth.Store(r.Header.Get("Authorization"))
			cap.otherAPIKey.Store(r.Header.Get("X-Api-Key"))
			cap.otherCust.Store(r.Header.Get("X-Custom"))
			_, _ = io.WriteString(w, `<rss version="2.0"><channel></channel></rss>`)
		case "/bounce-back":
			http.Redirect(w, r, originSrv.URL+"/land", http.StatusFound)
		}
	}))
	otherURL = otherSrv.URL
	return originSrv, otherSrv
}

func TestRSSController_SecretsPatchAndCrossOriginRedirectStrip(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	ctrl := newTestRSSController(t, clk, newFakeRSSStore(), newFakeTaskEnqueuer(), newFakeHTTPProvider(), nil, 2)
	defer func() { _ = ctrl.Close() }()

	var cap redirectCapture
	originSrv, otherSrv := startRedirectTestServers(t, &cap)
	defer originSrv.Close()
	defer otherSrv.Close()

	ctx := context.Background()
	feed, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name:     "SecretFeed",
		URL:      originSrv.URL + "/feed?rsskey=RSSSECRET&dlkey=DLSECRET",
		Cookie:   "uid=1; pass=COOKIESECRET",
		Headers:  map[string]string{"Authorization": "Bearer AUTHSECRET", "X-Api-Key": "APISECRET", "X-Custom": "plain"},
		Backfill: true,
	})
	if err != nil || !feed.HasCookie || strings.Contains(feed.URL, "RSSSECRET") || strings.Contains(feed.URL, "DLSECRET") {
		t.Fatalf("CreateFeed redaction failed: (%+v, %v)", feed, err)
	}
	if feed.Headers["Authorization"] != "[REDACTED]" || feed.Headers["X-Api-Key"] != "[REDACTED]" || feed.Headers["X-Custom"] != "plain" {
		t.Fatalf("headers redaction mismatch: %+v", feed.Headers)
	}

	// Patch omitting Cookie/Headers preserves credentials.
	newName := "SecretFeedRenamed"
	if patched, err := ctrl.PatchFeed(ctx, feed.ID, automation.PatchRSSFeedInput{Name: &newName}); err != nil || !patched.HasCookie {
		t.Fatalf("PatchFeed preserve failed: (%+v, %v)", patched, err)
	}
	if _, err := ctrl.RefreshFeed(ctx, feed.ID); err != nil {
		t.Fatal(err)
	}
	if cap.originCookie.Load() != "uid=1; pass=COOKIESECRET" || cap.originAuth.Load() != "Bearer AUTHSECRET" || cap.originCustom.Load() != "plain" {
		t.Fatalf("preserved secrets not sent: cookie=%v auth=%v custom=%v", cap.originCookie.Load(), cap.originAuth.Load(), cap.originCustom.Load())
	}

	// Cross-origin redirect strips Cookie/Authorization/X-Api-Key while keeping X-Custom.
	crossURL := originSrv.URL + "/cross"
	if _, err := ctrl.PatchFeed(ctx, feed.ID, automation.PatchRSSFeedInput{URL: &crossURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.RefreshFeed(ctx, feed.ID); err != nil {
		t.Fatal(err)
	}
	if cap.otherCookie.Load() != "" || cap.otherAuth.Load() != "" || cap.otherAPIKey.Load() != "" || cap.otherCust.Load() != "plain" {
		t.Fatalf("cross-origin redirect leaked credentials: cookie=%v auth=%v apiKey=%v custom=%v",
			cap.otherCookie.Load(), cap.otherAuth.Load(), cap.otherAPIKey.Load(), cap.otherCust.Load())
	}

	// Bounce-back redirect (origin -> other -> origin) keeps credentials stripped.
	bounceURL := originSrv.URL + "/bounce"
	if _, err := ctrl.PatchFeed(ctx, feed.ID, automation.PatchRSSFeedInput{URL: &bounceURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.RefreshFeed(ctx, feed.ID); err != nil {
		t.Fatal(err)
	}
	if cap.bounceCookie.Load() != "" || cap.bounceAuth.Load() != "" {
		t.Fatalf("bounce-back redirect re-leaked credentials: cookie=%v auth=%v", cap.bounceCookie.Load(), cap.bounceAuth.Load())
	}

	// ClearCookie and ClearHeaders wipe credentials.
	feedURL := originSrv.URL + "/feed"
	cleared, err := ctrl.PatchFeed(ctx, feed.ID, automation.PatchRSSFeedInput{URL: &feedURL, ClearCookie: true, ClearHeaders: true})
	if err != nil || cleared.HasCookie || len(cleared.Headers) != 0 {
		t.Fatalf("ClearCookie/ClearHeaders failed: (%+v, %v)", cleared, err)
	}
	if _, err := ctrl.RefreshFeed(ctx, feed.ID); err != nil {
		t.Fatal(err)
	}
	if cap.originCookie.Load() != "" || cap.originAuth.Load() != "" || cap.originCustom.Load() != "" {
		t.Fatalf("cleared credentials were still sent: cookie=%v auth=%v custom=%v", cap.originCookie.Load(), cap.originAuth.Load(), cap.originCustom.Load())
	}
}

func TestRSSController_CrossFeedDedupTorrentSecondaryDedupSmartEpisodeAndCategory(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	st := newFakeRSSStore()
	enq := newFakeTaskEnqueuer("anime")
	hp := newFakeHTTPProvider()
	ctrl := newTestRSSController(t, clk, st, enq, hp, nil, 3)
	defer func() { _ = ctrl.Close() }()

	torrentBlobA, ihA := buildValidTestTorrent(t, "ep1.mkv", []byte("episode-1-payload"))
	torrentBlobB, _ := buildValidTestTorrent(t, "ep2.mkv", []byte("episode-2-payload"))
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/a1.torrent", "/dl/a2.torrent":
			_, _ = w.Write(torrentBlobA)
		case "/dl/b.torrent":
			_, _ = w.Write(torrentBlobB)
		case "/feedA":
			_, _ = io.WriteString(w, `<rss version="2.0"><channel>
				<item><title>[SubA] Show S01E01 1080p</title><guid>a-1</guid><enclosure url="`+srvURL+`/dl/a1.torrent" type="application/x-bittorrent" /></item>
				<item><title>[SubB] Show S01E01 1080p</title><guid>a-2</guid><enclosure url="`+srvURL+`/dl/b.torrent" type="application/x-bittorrent" /></item>
				<item><title>[SubA] Show S01E02 1080p</title><guid>a-3</guid><enclosure url="`+srvURL+`/dl/a2.torrent" type="application/x-bittorrent" /></item>
				<item><title>[Direct] Show S01E03 1080p</title><guid>a-4</guid><enclosure url="`+srvURL+`/files/ep3.mkv" type="video/x-matroska" /></item>
			</channel></rss>`)
		case "/feedB":
			_, _ = io.WriteString(w, `<rss version="2.0"><channel>
				<item><title>[Mirror] Show S01E09 1080p</title><guid>b-1</guid><link>magnet:?xt=urn:btih:`+ihA.String()+`</link></item>
			</channel></rss>`)
		case "/feedMissingCat":
			_, _ = io.WriteString(w, `<rss version="2.0"><channel>
				<item><title>MissingCat S01E01</title><guid>mc-1</guid><enclosure url="`+srvURL+`/files/mc1.iso" type="application/octet-stream" /></item>
				<item><title>AutoCat S01E02</title><guid>ac-1</guid><enclosure url="`+srvURL+`/files/ac1.iso" type="application/octet-stream" /></item>
			</channel></rss>`)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	ctx := context.Background()
	feedA, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "FeedA", URL: srv.URL + "/feedA", Cookie: "pt=tok", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	feedB, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "FeedB", URL: srv.URL + "/feedB", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	ruleSmart, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "ShowRule", IncludeRegex: "Show", SmartEpisode: true, Category: "anime"})
	if err != nil {
		t.Fatal(err)
	}

	sumA, err := ctrl.RefreshFeed(ctx, feedA.ID)
	if err != nil || sumA.ItemsEnqueued != 2 || sumA.ItemsEpisodeDup != 1 || sumA.ItemsDuplicate != 1 {
		t.Fatalf("sumA = (%+v, %v), want enqueued=2 episode_dup=1 duplicate=1", sumA, err)
	}
	if len(enq.torrentReqs) != 1 || len(enq.uriReqs) != 1 || enq.uriReqs[0].URIs[0] != srv.URL+"/files/ep3.mkv" || !slices.Contains(hp.torrentCookiesSeen, "pt=tok") {
		t.Fatalf("enqueue dispatch mismatch: torrents=%d uris=%+v cookies=%v", len(enq.torrentReqs), enq.uriReqs, hp.torrentCookiesSeen)
	}
	if sumB, err := ctrl.RefreshFeed(ctx, feedB.ID); err != nil || sumB.ItemsDuplicate != 1 || sumB.ItemsEnqueued != 0 {
		t.Fatalf("cross-feed InfoHash dedup failed: (%+v, %v)", sumB, err)
	}
	if deleted, err := ctrl.ResetRuleEpisodes(ctx, ruleSmart.ID); err != nil || deleted != 2 {
		t.Fatalf("ResetRuleEpisodes = (%d, %v), want 2", deleted, err)
	}

	feedCat, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "FeedCat", URL: srv.URL + "/feedMissingCat", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "MissingCatRule", IncludeRegex: "MissingCat", Category: "missing_cat"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "AutoCatRule", IncludeRegex: "AutoCat", Category: "auto_cat", AutoCreateCategory: true}); err != nil {
		t.Fatal(err)
	}
	if sumCat, err := ctrl.RefreshFeed(ctx, feedCat.ID); err != nil || sumCat.ItemsError != 1 || sumCat.ItemsEnqueued != 1 || !slices.Equal(enq.ensured, []string{"auto_cat"}) {
		t.Fatalf("category handling mismatch: sum=%+v err=%v ensured=%v", sumCat, err, enq.ensured)
	}
}

func TestRSSController_TestRuleDryRunParityAndListItems(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	st := newFakeRSSStore()
	ctrl := newTestRSSController(t, clk, st, newFakeTaskEnqueuer("anime"), newFakeHTTPProvider(), nil, 2)
	defer func() { _ = ctrl.Close() }()

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<rss version="2.0"><channel>
			<item><title>[SubA] Frieren S01E01</title><guid>d1</guid><link>magnet:?xt=urn:btih:`+testHashHexA+`</link></item>
			<item><title>[SubB] Frieren S01E01</title><guid>d2</guid><link>magnet:?xt=urn:btih:`+testHashHexB+`</link></item>
			<item><title>[SubA] Frieren S01E02 CAM</title><guid>d3</guid><link>`+srvURL+`/f3.iso?passkey=LEAK</link></item>
		</channel></rss>`)
	}))
	defer srv.Close()
	srvURL = srv.URL

	ctx := context.Background()
	feedDry, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name: "DryFeed", URL: srv.URL + "/dryrun", Backfill: true, DefaultCategory: "anime", DefaultTags: []string{"hd"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ruleDry, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{
		Name: "DryRule", IncludeRegex: "Frieren", ExcludeRegex: "CAM", SmartEpisode: true, Tags: []string{"sub"},
	})
	if err != nil {
		t.Fatal(err)
	}

	preview, err := ctrl.TestRule(ctx, automation.TestRSSRuleInput{RuleID: ruleDry.ID, FeedID: feedDry.ID})
	if err != nil || preview.TotalItems != 3 || preview.MatchedItems != 1 {
		t.Fatalf("TestRule(live) = (%+v, %v)", preview, err)
	}
	if !preview.Items[0].Matched || preview.Items[0].Category != "anime" || !slices.Equal(preview.Items[0].Tags, []string{"hd", "sub"}) ||
		preview.Items[1].Matched || preview.Items[1].DedupStatus != "episode_dup" ||
		preview.Items[2].Matched || preview.Items[2].Reason != "excluded" || strings.Contains(preview.Items[2].DownloadURLRedacted, "LEAK") {
		t.Fatalf("preview items mismatch: %+v", preview.Items)
	}
	if len(st.SeenSnapshot()) != 0 || ctrl.Metrics().PollsOKTotal != 0 {
		t.Fatalf("TestRule caused side effects: seen=%d metrics=%+v", len(st.SeenSnapshot()), ctrl.Metrics())
	}

	liveSum, err := ctrl.RefreshFeed(ctx, feedDry.ID)
	if err != nil || liveSum.ItemsEnqueued != 1 || liveSum.ItemsEpisodeDup != 1 || liveSum.ItemsFiltered != 1 {
		t.Fatalf("live poll diverged from preview: (%+v, %v)", liveSum, err)
	}
	page, err := ctrl.ListItems(ctx, automation.RSSSeenItemFilter{FeedID: feedDry.ID, Status: automation.RSSItemStatusFiltered})
	if err != nil || page.Total != 1 || strings.Contains(page.Items[0].DownloadURLRedacted, "LEAK") {
		t.Fatalf("ListItems mismatch: (%+v, %v)", page, err)
	}

	draftRes, err := ctrl.TestRule(ctx, automation.TestRSSRuleInput{
		Rule: &automation.CreateRSSRuleInput{IncludeRegex: "Ubuntu", MinSizeBytes: 100},
		SampleItems: []automation.TestRSSRuleSampleItem{
			{Title: "Ubuntu 24.04", DownloadURL: "https://cd.example/u.iso?passkey=SECRET", SizeBytes: 500},
			{Title: "Ubuntu Tiny", DownloadURL: "https://cd.example/t.iso", SizeBytes: 10},
		},
	})
	if err != nil || draftRes.MatchedItems != 1 || strings.Contains(draftRes.Items[0].DownloadURLRedacted, "SECRET") || draftRes.Items[1].Reason != "size_below_min" {
		t.Fatalf("draft TestRule mismatch: (%+v, %v)", draftRes, err)
	}
}

func TestRSSController_ConcurrentSemaphore(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	ctrl := newTestRSSController(t, clk, newFakeRSSStore(), newFakeTaskEnqueuer(), newFakeHTTPProvider(), nil, 2)
	defer func() { _ = ctrl.Close() }()

	var inFlight, maxObserved atomic.Int32
	enteredCh := make(chan struct{}, 8)
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		enteredCh <- struct{}{}
		<-gate
		inFlight.Add(-1)
		_, _ = io.WriteString(w, `<rss version="2.0"><channel></channel></rss>`)
	}))
	defer srv.Close()

	ctx := context.Background()
	for i := range 4 {
		if _, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
			Name: fmt.Sprintf("Slow%d", i), URL: fmt.Sprintf("%s/slow/%d", srv.URL, i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	doneAll := make(chan automation.RSSRefreshAllSummary, 1)
	nAll, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := nAll.Go(func(runCtx context.Context) error {
		res, rErr := ctrl.RefreshAll(runCtx)
		if rErr != nil {
			return rErr
		}
		doneAll <- res
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-enteredCh:
		case <-time.After(3 * time.Second):
			_ = nAll.Close()
			t.Fatal("timed out waiting for 2 concurrent fetches")
		}
	}
	if maxObserved.Load() > 2 {
		_ = nAll.Close()
		t.Fatalf("semaphore breached: max in-flight = %d, want <= 2", maxObserved.Load())
	}
	close(gate)
	if err := nAll.Wait(); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}
	if allSum := <-doneAll; allSum.FeedsTotal != 4 || allSum.FeedsOK != 4 || maxObserved.Load() != 2 {
		t.Fatalf("RefreshAll mismatch: sum=%+v maxObserved=%d", allSum, maxObserved.Load())
	}
}

func TestRSSController_RetentionPruneAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	st := newFakeRSSStore()
	ctrl := newTestRSSController(t, clk, st, newFakeTaskEnqueuer(), newFakeHTTPProvider(), nil, 2)

	ctx := context.Background()
	if err := ctrl.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := ctrl.Start(ctx); !errors.Is(err, automation.ErrControllerStarted) {
		t.Fatalf("second Start err = %v, want ErrControllerStarted", err)
	}
	waitManualClockArmed(t, clk)
	clk.Advance(automation.RSSPruneInterval)
	select {
	case cutoff := <-st.pruneCh:
		wantCutoff := t0.Add(automation.RSSPruneInterval).Add(-30 * 24 * time.Hour)
		if !cutoff.Equal(wantCutoff) {
			t.Fatalf("prune cutoff = %v, want %v", cutoff, wantCutoff)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for periodic prune")
	}

	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ctrl.Close(); err != nil || ctrl.IsValid() || ctrl.Enabled() {
		t.Fatalf("closed controller invalid state: err=%v valid=%v enabled=%v", err, ctrl.IsValid(), ctrl.Enabled())
	}
	if _, err := ctrl.ListFeeds(ctx); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("ListFeeds on closed controller err = %v, want ErrControllerClosed", err)
	}
}

func TestRSSController_CRUDAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	var zeroCtrl automation.RSSController
	if zeroCtrl.IsValid() || zeroCtrl.Enabled() || zeroCtrl.Close() != nil {
		t.Fatal("zero RSSController must be fail-closed")
	}
	if err := zeroCtrl.Start(context.Background()); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero Start err = %v, want ErrControllerClosed", err)
	}

	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	st := newFakeRSSStore()
	ctrl := newTestRSSController(t, clk, st, newFakeTaskEnqueuer(), newFakeHTTPProvider(), nil, 2)
	defer func() { _ = ctrl.Close() }()

	ctx := context.Background()
	feed, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name: "SingleFeed", URL: "https://feed.example/rss",
		PollInterval: algebraic.FromStdDuration(2 * time.Minute),
		Headers:      map[string]string{"Authorization": "Bearer KEEPME"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "SingleFeed", URL: "https://feed.example/other"}); !errors.Is(err, automation.ErrConflict) {
		t.Fatalf("duplicate CreateFeed err = %v, want ErrConflict", err)
	}
	if _, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name: "TooFast", URL: "https://feed.example/fast", PollInterval: algebraic.FromStdDuration(10 * time.Second),
	}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("poll_interval < minInterval err = %v, want ErrInvalidArgument", err)
	}
	hdrs := map[string]string{"Authorization": "[REDACTED]", "X-Extra": "ok"}
	if _, err := ctrl.PatchFeed(ctx, feed.ID, automation.PatchRSSFeedInput{Headers: &hdrs}); err != nil {
		t.Fatal(err)
	}
	rawStored, err := st.GetRSSFeed(ctx, feed.ID)
	if err != nil || rawStored.Headers["Authorization"] != "Bearer KEEPME" || rawStored.Headers["X-Extra"] != "ok" {
		t.Fatalf("redacted placeholder did not preserve secret header: %+v, err=%v", rawStored.Headers, err)
	}

	rule, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "R1", IncludeRegex: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	newPrio := 5
	if patched, err := ctrl.PatchRule(ctx, rule.ID, automation.PatchRSSRuleInput{Priority: &newPrio}); err != nil || patched.Priority != 5 {
		t.Fatalf("PatchRule = (%+v, %v)", patched, err)
	}
	if rules, err := ctrl.ListRules(ctx); err != nil || len(rules) != 1 {
		t.Fatalf("ListRules = (%d, %v)", len(rules), err)
	}
	if gotR, err := ctrl.GetRule(ctx, rule.ID); err != nil || gotR.Priority != 5 {
		t.Fatalf("GetRule = (%+v, %v)", gotR, err)
	}
	if err := ctrl.DeleteRule(ctx, rule.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.GetRule(ctx, rule.ID); !errors.Is(err, automation.ErrNotFound) {
		t.Fatalf("GetRule(deleted) err = %v, want ErrNotFound", err)
	}
}

func TestRSSController_PerFeedMutexAndSchedulerDuePoll(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	ctrl := newTestRSSController(t, clk, newFakeRSSStore(), newFakeTaskEnqueuer(), newFakeHTTPProvider(), nil, 4)
	defer func() { _ = ctrl.Close() }()

	var sameFeedInFlight, sameFeedMax, totalHits atomic.Int32
	hitCh := make(chan int32, 16)
	enteredFirst := make(chan struct{}, 2)
	releaseFirst := make(chan struct{})
	var blockFirst atomic.Bool
	blockFirst.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := sameFeedInFlight.Add(1)
		for {
			prev := sameFeedMax.Load()
			if cur <= prev || sameFeedMax.CompareAndSwap(prev, cur) {
				break
			}
		}
		if blockFirst.CompareAndSwap(true, false) {
			enteredFirst <- struct{}{}
			<-releaseFirst
		}
		sameFeedInFlight.Add(-1)
		hitCh <- totalHits.Add(1)
		_, _ = io.WriteString(w, `<rss version="2.0"><channel></channel></rss>`)
	}))
	defer srv.Close()

	ctx := context.Background()
	feed, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name: "SingleFeed", URL: srv.URL + "/rss", PollInterval: algebraic.FromStdDuration(2 * time.Minute), Backfill: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	nSame, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := nSame.Go(func(runCtx context.Context) error {
			_, _ = ctrl.RefreshFeed(runCtx, feed.ID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-enteredFirst:
	case <-time.After(3 * time.Second):
		_ = nSame.Close()
		t.Fatal("timed out waiting for first RefreshFeed")
	}
	close(releaseFirst)
	if err := nSame.Wait(); err != nil {
		t.Fatal(err)
	}
	if sameFeedMax.Load() != 1 || totalHits.Load() != 2 {
		t.Fatalf("per-feed mutex failed: maxConcurrent=%d totalHits=%d", sameFeedMax.Load(), totalHits.Load())
	}
	for range 2 {
		<-hitCh
	}

	if err := ctrl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitManualClockArmed(t, clk)
	clk.Advance(2 * time.Minute)
	select {
	case n := <-hitCh:
		if n != 3 {
			t.Fatalf("unexpected hit count %d, want 3", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("background scheduler did not poll due feed after ManualClock advance")
	}
}

func TestRSSController_TorrentCookieOriginAndDowngradeIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	hp := newFakeHTTPProvider()
	ctrl := newTestRSSController(t, clk, newFakeRSSStore(), newFakeTaskEnqueuer(), hp, nil, 2)
	defer func() { _ = ctrl.Close() }()

	blobSame, _ := buildValidTestTorrent(t, "same.mkv", []byte("same-origin"))
	blobCross, _ := buildValidTestTorrent(t, "cross.mkv", []byte("cross-origin"))
	blobDown, _ := buildValidTestTorrent(t, "down.mkv", []byte("downgrade"))

	var sameCookie, crossCookie, downCookie atomic.Value
	var otherURL string
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			_, _ = io.WriteString(w, `<rss version="2.0"><channel>
				<item><title>Same S01E01</title><guid>s1</guid><enclosure url="http://`+r.Host+`/same.torrent" type="application/x-bittorrent" /></item>
				<item><title>Cross S01E02</title><guid>s2</guid><enclosure url="`+otherURL+`/cross.torrent" type="application/x-bittorrent" /></item>
			</channel></rss>`)
		case "/same.torrent":
			sameCookie.Store(r.Header.Get("Cookie"))
			_, _ = w.Write(blobSame)
		}
	}))
	defer originSrv.Close()

	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossCookie.Store(r.Header.Get("Cookie"))
		_, _ = w.Write(blobCross)
	}))
	defer otherSrv.Close()
	otherURL = otherSrv.URL

	// HTTPS feed pointing to an HTTP .torrent URL on the exact same host must omit Cookie (scheme downgrade).
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<rss version="2.0"><channel>
			<item><title>Down S01E03</title><guid>d1</guid><enclosure url="http://127.0.0.1/down.torrent" type="application/x-bittorrent" /></item>
		</channel></rss>`)
	}))
	defer tlsSrv.Close()
	hp.transport = tlsSrv.Client().Transport
	hp.fetchTorrentFn = func(ctx context.Context, rawURL, cookie string, maxBytes int64, timeout time.Duration) ([]byte, error) {
		if strings.HasSuffix(rawURL, "/down.torrent") {
			downCookie.Store(cookie)
			return blobDown, nil
		}
		hp.mu.Lock()
		hp.fetchTorrentFn = nil
		hp.mu.Unlock()
		return hp.FetchTorrentMeta(ctx, rawURL, cookie, maxBytes, timeout)
	}

	ctx := context.Background()
	if _, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "All", IncludeRegex: "Same|Cross|Down"}); err != nil {
		t.Fatal(err)
	}
	fOrigin, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name: "OriginFeed", URL: originSrv.URL + "/feed", Cookie: "pt=SECRETCOOKIE", Backfill: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fTLS, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{
		Name: "TLSFeed", URL: tlsSrv.URL + "/feed", Cookie: "pt=SECRETCOOKIE", Backfill: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if sum, err := ctrl.RefreshFeed(ctx, fTLS.ID); err != nil || sum.ItemsEnqueued != 1 {
		t.Fatalf("RefreshFeed(TLS) = (%+v, %v)", sum, err)
	}
	if downCookie.Load() != "" {
		t.Fatalf("HTTPS->HTTP downgrade leaked cookie: %q", downCookie.Load())
	}
	if sum, err := ctrl.RefreshFeed(ctx, fOrigin.ID); err != nil || sum.ItemsEnqueued != 2 {
		t.Fatalf("RefreshFeed(Origin) = (%+v, %v)", sum, err)
	}
	if sameCookie.Load() != "pt=SECRETCOOKIE" {
		t.Fatalf("same-origin .torrent did not receive cookie: %v", sameCookie.Load())
	}
	if crossCookie.Load() != "" {
		t.Fatalf("cross-origin .torrent leaked cookie: %v", crossCookie.Load())
	}
}

func TestRSSController_MaxDownloadsPerPollDefersToNextPoll(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	st := newFakeRSSStore()
	ctrl := newTestRSSController(t, clk, st, newFakeTaskEnqueuer(), newFakeHTTPProvider(), nil, 2)
	defer func() { _ = ctrl.Close() }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<rss version="2.0"><channel>
			<item><title>Show S01E01</title><guid>q1</guid><link>magnet:?xt=urn:btih:`+testHashHexA+`</link></item>
			<item><title>Show S01E02</title><guid>q2</guid><link>magnet:?xt=urn:btih:`+testHashHexB+`</link></item>
		</channel></rss>`)
	}))
	defer srv.Close()

	ctx := context.Background()
	feed, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "QuotaFeed", URL: srv.URL + "/rss", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{
		Name: "QuotaRule", IncludeRegex: "Show", MaxDownloadsPerPoll: 1,
	}); err != nil {
		t.Fatal(err)
	}

	sum1, err := ctrl.RefreshFeed(ctx, feed.ID)
	if err != nil || sum1.ItemsEnqueued != 1 || sum1.ItemsFiltered != 0 {
		t.Fatalf("poll 1 = (%+v, %v), want enqueued=1 filtered=0", sum1, err)
	}
	if len(st.SeenSnapshot()) != 1 {
		t.Fatalf("deferred item must not be inserted into rss_seen_items: %+v", st.SeenSnapshot())
	}

	clk.Advance(time.Minute)
	sum2, err := ctrl.RefreshFeed(ctx, feed.ID)
	if err != nil || sum2.ItemsEnqueued != 1 || sum2.ItemsFiltered != 0 {
		t.Fatalf("poll 2 = (%+v, %v), want enqueued=1 filtered=0", sum2, err)
	}
	if len(st.SeenSnapshot()) != 2 {
		t.Fatalf("expected 2 enqueued seen items after poll 2, got %d", len(st.SeenSnapshot()))
	}
}

func TestRSSController_PartialPollDurabilityOnCancel(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	st := newFakeRSSStore()
	enq := newFakeTaskEnqueuer()
	ctrl := newTestRSSController(t, clk, st, enq, newFakeHTTPProvider(), nil, 2)
	defer func() { _ = ctrl.Close() }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<rss version="2.0"><channel>
			<item><title>Anime S01E01</title><guid>p1</guid><link>magnet:?xt=urn:btih:`+testHashHexA+`</link></item>
			<item><title>Anime S01E02</title><guid>p2</guid><link>magnet:?xt=urn:btih:`+testHashHexB+`</link></item>
		</channel></rss>`)
	}))
	defer srv.Close()

	ctx := context.Background()
	feed, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "PartialFeed", URL: srv.URL + "/rss", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	rule, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "PartialRule", IncludeRegex: "Anime", SmartEpisode: true})
	if err != nil {
		t.Fatal(err)
	}

	pollCtx, cancel := context.WithCancel(ctx)
	var calls atomic.Int32
	enq.addURIFn = func(_ context.Context, _ automation.EnqueueURIRequest) (task.TaskID, error) {
		if calls.Add(1) == 2 {
			cancel()
			return 0, context.Canceled
		}
		enq.mu.Lock()
		defer enq.mu.Unlock()
		return enq.allocTaskIDLocked(), nil
	}
	if _, err := ctrl.RefreshFeed(pollCtx, feed.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("RefreshFeed(canceled) err = %v, want context.Canceled", err)
	}
	if seen := st.SeenSnapshot(); len(seen) != 1 || seen[0].ItemKey != "p1" || seen[0].Status != automation.RSSItemStatusEnqueued {
		t.Fatalf("item 1 was not durably persisted before item 2 canceled: %+v", seen)
	}
	if epExists, err := st.HasRSSRuleEpisode(ctx, rule.ID, "S01E01"); err != nil || !epExists {
		t.Fatalf("smart episode S01E01 not durably persisted: (%v, %v)", epExists, err)
	}
	if gotRule, err := ctrl.GetRule(ctx, rule.ID); err != nil || gotRule.MatchedCount != 1 {
		t.Fatalf("rule matched_count not durably persisted: (%+v, %v)", gotRule, err)
	}

	// Retry with live ctx only enqueues item 2 (never re-enqueues item 1).
	enq.addURIFn = nil
	sumRetry, err := ctrl.RefreshFeed(ctx, feed.ID)
	if err != nil || sumRetry.ItemsEnqueued != 1 {
		t.Fatalf("retry poll = (%+v, %v), want 1 enqueued", sumRetry, err)
	}
}

func TestRSSController_PatchFeedURLResetErrorAndTestRuleSemaphore(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	st := newFakeRSSStore()
	ctrl := newTestRSSController(t, clk, st, newFakeTaskEnqueuer(), newFakeHTTPProvider(), nil, 1)
	defer func() { _ = ctrl.Close() }()

	enteredCh := make(chan struct{}, 2)
	gate := make(chan struct{})
	var inFlight, maxObserved atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		enteredCh <- struct{}{}
		<-gate
		inFlight.Add(-1)
		_, _ = io.WriteString(w, `<rss version="2.0"><channel><item><title>Show S01E01</title></item></channel></rss>`)
	}))
	defer srv.Close()

	ctx := context.Background()
	feed1, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "F1", URL: srv.URL + "/f1", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	feed2, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "F2", URL: srv.URL + "/f2", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}

	// PatchFeed on urlChanged propagates poll-state reset failure instead of swallowing it.
	st.pollStateErr = errors.New("db write failed")
	newURL := srv.URL + "/f1-updated"
	if _, err := ctrl.PatchFeed(ctx, feed1.ID, automation.PatchRSSFeedInput{URL: &newURL}); err == nil {
		t.Fatal("expected PatchFeed to return UpdateRSSFeedPollState error on urlChanged")
	}
	st.pollStateErr = nil

	// Live TestRule against feed2 must respect max_concurrent_fetches=1 semaphore alongside RefreshFeed on feed1.
	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Go(func(runCtx context.Context) error {
		_, rErr := ctrl.RefreshFeed(runCtx, feed1.ID)
		return rErr
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-enteredCh:
	case <-time.After(3 * time.Second):
		_ = n.Close()
		t.Fatal("timed out waiting for feed1 fetch")
	}
	// While feed1 holds the sole semaphore slot, TestRule on feed2 must block on acquireSem (not bypass it).
	blockedCtx, cancelBlocked := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelBlocked()
	if _, err := ctrl.TestRule(blockedCtx, automation.TestRSSRuleInput{
		Rule:   &automation.CreateRSSRuleInput{IncludeRegex: "Show"},
		FeedID: feed2.ID,
	}); !errors.Is(err, context.DeadlineExceeded) {
		close(gate)
		_ = n.Wait()
		t.Fatalf("TestRule while semaphore full err = %v, want context.DeadlineExceeded", err)
	}
	close(gate)
	if err := n.Wait(); err != nil {
		t.Fatalf("RefreshFeed failed: %v", err)
	}
	res, err := ctrl.TestRule(ctx, automation.TestRSSRuleInput{
		Rule:   &automation.CreateRSSRuleInput{IncludeRegex: "Show"},
		FeedID: feed2.ID,
	})
	if err != nil || res.MatchedItems != 1 || maxObserved.Load() != 1 {
		t.Fatalf("TestRule after semaphore release = (%+v, %v), maxObserved=%d", res, err, maxObserved.Load())
	}
}

func TestRSSController_InvalidZeroTaskIDFailsClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newManualWatchClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	st := newFakeRSSStore()
	enq := newFakeTaskEnqueuer()
	httpProv := newFakeHTTPProvider()
	blob, _ := buildValidTestTorrent(t, "zero-id.bin", []byte("rss-zero-id-torrent"))
	httpProv.fetchTorrentFn = func(_ context.Context, _ string, _ string, _ int64, _ time.Duration) ([]byte, error) {
		return blob, nil
	}
	enq.addURIFn = func(_ context.Context, _ automation.EnqueueURIRequest) (task.TaskID, error) {
		return 0, nil
	}
	enq.addTorrentFn = func(_ context.Context, _ automation.EnqueueTorrentRequest) (task.TaskID, error) {
		return 0, nil
	}

	ctrl := newTestRSSController(t, clk, st, enq, httpProv, nil, 2)
	defer func() { _ = ctrl.Close() }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<rss version="2.0"><channel>
			<item><title>Show S01E01</title><guid>z1</guid><link>magnet:?xt=urn:btih:`+testHashHexA+`</link></item>
			<item><title>Show S01E02</title><guid>z2</guid><enclosure url="https://tracker.example/ep2.torrent" type="application/x-bittorrent" length="1024"/></item>
		</channel></rss>`)
	}))
	defer srv.Close()

	ctx := context.Background()
	feed, err := ctrl.CreateFeed(ctx, automation.CreateRSSFeedInput{Name: "ZeroIDFeed", URL: srv.URL + "/rss", Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	rule, err := ctrl.CreateRule(ctx, automation.CreateRSSRuleInput{Name: "ZeroIDRule", IncludeRegex: "Show", SmartEpisode: true})
	if err != nil {
		t.Fatal(err)
	}

	sum, err := ctrl.RefreshFeed(ctx, feed.ID)
	if err != nil {
		t.Fatalf("RefreshFeed: %v", err)
	}
	if sum.ItemsEnqueued != 0 || sum.ItemsError != 2 || len(sum.TaskIDs) != 0 {
		t.Fatalf("zero TaskID must fail closed as error, got summary=%+v", sum)
	}
	seen := st.SeenSnapshot()
	if len(seen) != 2 {
		t.Fatalf("expected 2 seen items, got %d", len(seen))
	}
	for _, item := range seen {
		if item.Status != automation.RSSItemStatusError || item.TaskID != 0 {
			t.Fatalf("unexpected seen record for invalid TaskID: %+v", item)
		}
	}
	if epExists, err := st.HasRSSRuleEpisode(ctx, rule.ID, "S01E01"); err != nil || epExists {
		t.Fatalf("failed zero-TaskID item must not record episode S01E01: (%v, %v)", epExists, err)
	}
}
