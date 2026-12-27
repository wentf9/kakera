package bt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultAntiLeechRuleFetchTimeout = 15 * time.Second
	maxAntiLeechRuleRedirects        = 5
	maxRuleSubErrorBytes             = 256
	maxRuleRefreshRetries            = 4
)

var (
	errRuleSubStopped       = errors.New("bt: anti-leech rule subscriber stopped")
	errRuleRefreshPreempted = errors.New("bt: anti-leech rule refresh preempted")
)

type ruleSubFeedState struct {
	url           string
	etag          string
	lastModified  string
	rules         parsedExternalRuleset
	hasRules      bool
	lastAttemptAt time.Time
	lastSuccessAt time.Time
	lastError     string
	notModified   bool
}

type ruleSubFeedSnapshot struct {
	url          string
	etag         string
	lastModified string
	hasRules     bool
}

type ruleSubFetchResult struct {
	rules        parsedExternalRuleset
	etag         string
	lastModified string
	notModified  bool
	err          error
}

type stagedRuleFeedResult struct {
	idx       int
	attemptAt time.Time
	res       ruleSubFetchResult
}

type ruleFeedWarnLog struct {
	rawURL string
	errMsg string
}

type antiLeechRuleSubscriber struct {
	urls           []string
	interval       time.Duration
	clock          ports.Clock
	userAgent      string
	logger         *slog.Logger
	httpClient     *http.Client
	ownsHTTPClient bool
	onUpdate       func(compiled *compiledSubscribedRules, okDelta, errDelta uint64)

	subCtx     context.Context
	subCancel  context.CancelFunc
	nursery    *conc.Nursery
	refreshSem chan struct{}
	closed     bool

	startMu   sync.Mutex
	started   bool
	startedCh chan struct{}

	inFlightMu     sync.Mutex
	inFlightCancel context.CancelFunc
	preemptWaiters int

	stateMu sync.RWMutex
	feeds   []ruleSubFeedState
}

func newDefaultAntiLeechHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        4,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   defaultAntiLeechRuleFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxAntiLeechRuleRedirects {
				return fmt.Errorf("stopped after %d redirects", maxAntiLeechRuleRedirects)
			}
			if req == nil || req.URL == nil || req.URL.Hostname() == "" {
				return errors.New("invalid redirect URL")
			}
			switch strings.ToLower(req.URL.Scheme) {
			case "http", "https":
				return nil
			default:
				return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
			}
		},
	}
}

func newAntiLeechRuleSubscriber(
	cfg Config,
	urls []string,
	interval time.Duration,
	userAgent string,
	logger *slog.Logger,
	seed map[string]ruleSubFeedState,
	onUpdate func(*compiledSubscribedRules, uint64, uint64),
) (*antiLeechRuleSubscriber, error) {
	sub, err := newAntiLeechRuleSubscriberPaused(cfg, urls, interval, userAgent, logger, seed, onUpdate)
	if err != nil {
		return nil, err
	}
	if err := sub.start(); err != nil {
		return nil, err
	}
	return sub, nil
}

func newAntiLeechRuleSubscriberPaused(
	cfg Config,
	urls []string,
	interval time.Duration,
	userAgent string,
	logger *slog.Logger,
	seed map[string]ruleSubFeedState,
	onUpdate func(*compiledSubscribedRules, uint64, uint64),
) (*antiLeechRuleSubscriber, error) {
	subCtx, subCancel := context.WithCancel(context.Background())
	nursery, err := conc.NewNursery(subCtx)
	if err != nil {
		subCancel()
		return nil, err
	}
	client := cfg.AntiLeechHTTPClient
	ownsClient := false
	if client == nil {
		client = newDefaultAntiLeechHTTPClient()
		ownsClient = true
	}
	feeds := make([]ruleSubFeedState, len(urls))
	for i, u := range urls {
		if prev, ok := seed[u]; ok {
			feeds[i] = prev
		} else {
			feeds[i] = ruleSubFeedState{url: u}
		}
	}
	sub := &antiLeechRuleSubscriber{
		urls:           slices.Clone(urls),
		interval:       interval,
		clock:          cfg.Clock,
		userAgent:      userAgent,
		logger:         logger,
		httpClient:     client,
		ownsHTTPClient: ownsClient,
		onUpdate:       onUpdate,
		subCtx:         subCtx,
		subCancel:      subCancel,
		nursery:        nursery,
		refreshSem:     make(chan struct{}, 1),
		startedCh:      make(chan struct{}),
		feeds:          feeds,
	}
	if len(seed) > 0 && sub.onUpdate != nil {
		sub.onUpdate(sub.compileFeedsLocked(), 0, 0)
	}
	return sub, nil
}

func (s *antiLeechRuleSubscriber) start() error {
	if s == nil {
		return nil
	}
	s.startMu.Lock()
	if s.subCtx.Err() != nil {
		s.startMu.Unlock()
		return errRuleSubStopped
	}
	if s.started {
		s.startMu.Unlock()
		return nil
	}
	if err := s.nursery.Go(s.run); err != nil {
		s.startMu.Unlock()
		s.subCancel()
		_ = s.nursery.Close()
		s.closeOwnedClient()
		return err
	}
	s.started = true
	close(s.startedCh)
	s.startMu.Unlock()
	return nil
}

func (s *antiLeechRuleSubscriber) waitStarted(ctx context.Context) error {
	if s == nil {
		return nil
	}
	select {
	case <-s.startedCh:
		if s.subCtx.Err() != nil {
			return errRuleSubStopped
		}
		return nil
	default:
	}
	select {
	case <-s.startedCh:
		if s.subCtx.Err() != nil {
			return errRuleSubStopped
		}
		return nil
	case <-s.subCtx.Done():
		return errRuleSubStopped
	case <-ctx.Done():
		if s.subCtx.Err() != nil {
			return errRuleSubStopped
		}
		return ctx.Err()
	}
}

func (s *antiLeechRuleSubscriber) Close() error {
	if s == nil {
		return nil
	}
	s.subCancel()
	err := s.nursery.Close()
	s.refreshSem <- struct{}{}
	s.closed = true
	<-s.refreshSem
	s.closeOwnedClient()
	return err
}

func (s *antiLeechRuleSubscriber) closeOwnedClient() {
	if s.ownsHTTPClient && s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
}

func (s *antiLeechRuleSubscriber) Status() []AntiLeechRuleSubscriptionStatus {
	if s == nil {
		return []AntiLeechRuleSubscriptionStatus{}
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.statusLocked()
}

func (s *antiLeechRuleSubscriber) statusLocked() []AntiLeechRuleSubscriptionStatus {
	out := make([]AntiLeechRuleSubscriptionStatus, len(s.feeds))
	for i, f := range s.feeds {
		out[i] = AntiLeechRuleSubscriptionStatus{
			URL:             redact.URL(f.url),
			CIDRCount:       len(f.rules.intervals),
			PeerIDCount:     len(f.rules.peerIDs),
			ClientNameCount: len(f.rules.clientNames),
			LastAttemptAt:   f.lastAttemptAt,
			LastSuccessAt:   f.lastSuccessAt,
			LastError:       f.lastError,
			NotModified:     f.notModified,
		}
	}
	return out
}

func (s *antiLeechRuleSubscriber) seedSnapshot() map[string]ruleSubFeedState {
	if s == nil {
		return nil
	}
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	out := make(map[string]ruleSubFeedState, len(s.feeds))
	for _, f := range s.feeds {
		if _, exists := out[f.url]; !exists || f.hasRules {
			out[f.url] = f
		}
	}
	return out
}

func (s *antiLeechRuleSubscriber) compileFeedsLocked() *compiledSubscribedRules {
	sets := make([]parsedExternalRuleset, 0, len(s.feeds))
	for _, f := range s.feeds {
		if f.hasRules {
			sets = append(sets, f.rules)
		}
	}
	return compileSubscribedRulesets(sets)
}

func (s *antiLeechRuleSubscriber) run(ctx context.Context) error {
	_, _ = s.refreshAll(ctx, false, false)
	timer := s.clock.NewTimer(s.interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C():
			_, _ = s.refreshAll(ctx, false, false)
			timer.Reset(s.interval)
		}
	}
}

func (s *antiLeechRuleSubscriber) RefreshNow(ctx context.Context) ([]AntiLeechRuleSubscriptionStatus, error) {
	return s.refreshNow(ctx, false)
}

func (s *antiLeechRuleSubscriber) RefreshNowPreempt(ctx context.Context) ([]AntiLeechRuleSubscriptionStatus, error) {
	return s.refreshNow(ctx, true)
}

func (s *antiLeechRuleSubscriber) refreshNow(ctx context.Context, preempt bool) ([]AntiLeechRuleSubscriptionStatus, error) {
	if s == nil {
		return []AntiLeechRuleSubscriptionStatus{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.waitStarted(ctx); err != nil {
		return nil, err
	}
	statuses, err := s.refreshAll(ctx, true, preempt)
	if errors.Is(err, errRuleRefreshPreempted) {
		return nil, context.Canceled
	}
	return statuses, err
}

func (s *antiLeechRuleSubscriber) refreshCancelErr(
	ctx context.Context,
	callerInitiated, preemptible bool,
	preempted *atomic.Bool,
) error {
	if s.subCtx.Err() != nil {
		return errRuleSubStopped
	}
	if callerInitiated && ctx.Err() != nil {
		return ctx.Err()
	}
	if preemptible && preempted != nil && preempted.Load() {
		return errRuleRefreshPreempted
	}
	return nil
}

func (s *antiLeechRuleSubscriber) cancelInFlight() {
	s.inFlightMu.Lock()
	fn := s.inFlightCancel
	s.inFlightMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *antiLeechRuleSubscriber) acquireRefreshSemFor(ctx, reqCtx context.Context, preempt bool) error {
	if !preempt {
		return s.acquireRefreshSem(ctx, reqCtx)
	}
	s.inFlightMu.Lock()
	s.preemptWaiters++
	s.inFlightMu.Unlock()
	s.cancelInFlight()
	err := s.acquireRefreshSem(ctx, reqCtx)
	s.inFlightMu.Lock()
	s.preemptWaiters--
	s.inFlightMu.Unlock()
	return err
}

func (s *antiLeechRuleSubscriber) registerInFlight(fn context.CancelFunc) bool {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if s.preemptWaiters > 0 {
		return false
	}
	s.inFlightCancel = fn
	return true
}

func (s *antiLeechRuleSubscriber) clearInFlight() {
	s.inFlightMu.Lock()
	s.inFlightCancel = nil
	s.inFlightMu.Unlock()
}

func (s *antiLeechRuleSubscriber) acquireRefreshSem(ctx, reqCtx context.Context) error {
	select {
	case s.refreshSem <- struct{}{}:
		return nil
	case <-s.subCtx.Done():
		return errRuleSubStopped
	case <-reqCtx.Done():
		if s.subCtx.Err() != nil {
			return errRuleSubStopped
		}
		return ctx.Err()
	}
}

func (s *antiLeechRuleSubscriber) refreshAll(ctx context.Context, callerInitiated, preempt bool) ([]AntiLeechRuleSubscriptionStatus, error) {
	preemptible := !callerInitiated || preempt
	if err := s.refreshCancelErr(ctx, callerInitiated, preemptible, nil); err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithCancel(ctx)
	stopAfter := context.AfterFunc(s.subCtx, cancel)
	defer func() {
		stopAfter()
		cancel()
	}()

	if err := s.acquireRefreshSemFor(ctx, reqCtx, preempt); err != nil {
		return nil, err
	}
	defer func() { <-s.refreshSem }()

	if s.closed {
		return nil, errRuleSubStopped
	}
	if err := s.refreshCancelErr(ctx, callerInitiated, preemptible, nil); err != nil {
		return nil, err
	}

	var preempted atomic.Bool
	if preemptible {
		if !s.registerInFlight(func() {
			preempted.Store(true)
			cancel()
		}) {
			preempted.Store(true)
			return nil, s.refreshCancelErr(ctx, callerInitiated, preemptible, &preempted)
		}
		defer s.clearInFlight()
	}

	return s.fetchAndApplyFeeds(ctx, reqCtx, callerInitiated, preemptible, &preempted)
}

func shouldCommitStagedOnCancel(
	cancelErr error,
	callerInitiated, preemptible bool,
	preempted *atomic.Bool,
) bool {
	if !callerInitiated {
		return false
	}
	if errors.Is(cancelErr, errRuleSubStopped) || errors.Is(cancelErr, errRuleRefreshPreempted) {
		return false
	}
	return !preemptible || preempted == nil || !preempted.Load()
}

func (s *antiLeechRuleSubscriber) commitStagedOnCancel(
	staged []stagedRuleFeedResult,
	cancelErr error,
	callerInitiated, preemptible bool,
	preempted *atomic.Bool,
) {
	if len(staged) == 0 || !shouldCommitStagedOnCancel(cancelErr, callerInitiated, preemptible, preempted) {
		return
	}
	okDelta, errDelta := s.applyStagedFeedResults(staged)
	s.publishUpdate(okDelta, errDelta)
}

func (s *antiLeechRuleSubscriber) fetchAndApplyFeeds(
	ctx, reqCtx context.Context,
	callerInitiated, preemptible bool,
	preempted *atomic.Bool,
) ([]AntiLeechRuleSubscriptionStatus, error) {
	snaps := s.snapshotFeeds()
	staged := make([]stagedRuleFeedResult, 0, len(snaps))
	for i, snap := range snaps {
		if cancelErr := s.refreshCancelErr(ctx, callerInitiated, preemptible, preempted); cancelErr != nil {
			s.commitStagedOnCancel(staged, cancelErr, callerInitiated, preemptible, preempted)
			return nil, cancelErr
		}
		res := s.fetchFeed(reqCtx, snap)
		if cancelErr := s.refreshCancelErr(ctx, callerInitiated, preemptible, preempted); cancelErr != nil {
			s.commitStagedOnCancel(staged, cancelErr, callerInitiated, preemptible, preempted)
			return nil, cancelErr
		}
		staged = append(staged, stagedRuleFeedResult{
			idx:       i,
			attemptAt: s.clock.Now().UTC(),
			res:       res,
		})
	}
	if cancelErr := s.refreshCancelErr(ctx, callerInitiated, preemptible, preempted); cancelErr != nil {
		s.commitStagedOnCancel(staged, cancelErr, callerInitiated, preemptible, preempted)
		return nil, cancelErr
	}
	okDelta, errDelta := s.applyStagedFeedResults(staged)
	statuses := s.publishUpdate(okDelta, errDelta)
	if s.subCtx.Err() != nil {
		return nil, errRuleSubStopped
	}
	return statuses, nil
}

func (s *antiLeechRuleSubscriber) snapshotFeeds() []ruleSubFeedSnapshot {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	out := make([]ruleSubFeedSnapshot, len(s.feeds))
	for i, f := range s.feeds {
		out[i] = ruleSubFeedSnapshot{url: f.url, etag: f.etag, lastModified: f.lastModified, hasRules: f.hasRules}
	}
	return out
}

func applyOneFeedResultLocked(f *ruleSubFeedState, attemptAt time.Time, res ruleSubFetchResult) (ok bool, errMsg string) {
	f.lastAttemptAt = attemptAt
	switch {
	case res.notModified:
		f.notModified = true
		f.lastSuccessAt = attemptAt
		f.lastError = ""
		if res.etag != "" {
			f.etag = res.etag
		}
		if res.lastModified != "" {
			f.lastModified = res.lastModified
		}
		return true, ""
	case res.err == nil:
		f.rules = res.rules
		f.hasRules = true
		f.etag = res.etag
		f.lastModified = res.lastModified
		f.lastSuccessAt = attemptAt
		f.lastError = ""
		f.notModified = false
		return true, ""
	default:
		errMsg = sanitizePeerText(redact.Error(res.err), maxRuleSubErrorBytes)
		f.notModified = false
		f.lastError = errMsg
		return false, errMsg
	}
}

func (s *antiLeechRuleSubscriber) applyStagedFeedResults(staged []stagedRuleFeedResult) (okDelta, errDelta uint64) {
	if len(staged) == 0 {
		return 0, 0
	}
	var warns []ruleFeedWarnLog

	s.stateMu.Lock()
	for _, item := range staged {
		f := &s.feeds[item.idx]
		ok, errMsg := applyOneFeedResultLocked(f, item.attemptAt, item.res)
		if ok {
			okDelta++
		} else {
			errDelta++
			warns = append(warns, ruleFeedWarnLog{rawURL: f.url, errMsg: errMsg})
		}
	}
	s.stateMu.Unlock()

	if s.logger != nil {
		for _, w := range warns {
			s.logger.Warn("bt anti-leech rule subscription refresh failed",
				slog.String("url", redact.URL(w.rawURL)),
				slog.String("err", w.errMsg),
			)
		}
	}
	return okDelta, errDelta
}

func (s *antiLeechRuleSubscriber) publishUpdate(okDelta, errDelta uint64) []AntiLeechRuleSubscriptionStatus {
	s.stateMu.RLock()
	compiled := s.compileFeedsLocked()
	statuses := s.statusLocked()
	s.stateMu.RUnlock()
	if s.onUpdate != nil && !s.closed && s.subCtx.Err() == nil && (okDelta > 0 || errDelta > 0) {
		s.onUpdate(compiled, okDelta, errDelta)
	}
	return statuses
}

func (s *antiLeechRuleSubscriber) fetchFeed(ctx context.Context, snap ruleSubFeedSnapshot) ruleSubFetchResult {
	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, defaultAntiLeechRuleFetchTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, snap.url, nil)
	if err != nil {
		return ruleSubFetchResult{err: err}
	}
	if s.userAgent != "" {
		req.Header.Set("User-Agent", s.userAgent)
	}
	if snap.hasRules {
		if snap.etag != "" {
			req.Header.Set("If-None-Match", snap.etag)
		}
		if snap.lastModified != "" {
			req.Header.Set("If-Modified-Since", snap.lastModified)
		}
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return ruleSubFetchResult{err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()

	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	lastMod := strings.TrimSpace(resp.Header.Get("Last-Modified"))
	if resp.StatusCode == http.StatusNotModified && snap.hasRules {
		return ruleSubFetchResult{notModified: true, etag: etag, lastModified: lastMod}
	}
	if resp.StatusCode != http.StatusOK {
		return ruleSubFetchResult{err: fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)}
	}
	rules, err := parseExternalAntiLeechRuleset(resp.Body)
	if err != nil {
		return ruleSubFetchResult{err: err}
	}
	return ruleSubFetchResult{rules: rules, etag: etag, lastModified: lastMod}
}
