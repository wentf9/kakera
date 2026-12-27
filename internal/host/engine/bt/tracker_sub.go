package bt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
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
	maxTrackerListBodyBytes        = 2 << 20
	maxSubscribedTrackers          = 512
	defaultTrackerFetchTimeout     = DefaultTrackerFetchTimeout
	maxTrackerSubRedirects         = 5
	defaultTrackerInitialRetryWait = 30 * time.Second
	maxTrackerRetryBackoff         = 15 * time.Minute
	defaultTrackerStartWaitCap     = 3 * time.Second
	maxTrackerSyncRetries          = 4
)

var (
	errTrackerSubStopped       = errors.New("bt: tracker subscriber stopped")
	errTrackerRefreshPreempted = errors.New("bt: tracker refresh preempted")
)

type trackerSubscriber struct {
	urls           []string
	interval       time.Duration
	clock          ports.Clock
	userAgent      string
	logger         *slog.Logger
	httpClient     *http.Client
	ownsHTTPClient bool
	onUpdate       func([]string)

	subCtx      context.Context
	subCancel   context.CancelFunc
	nursery     *conc.Nursery
	refreshSem  chan struct{}
	closed      bool
	initialDone chan struct{}
	initialOnce sync.Once

	startMu   sync.Mutex
	started   bool
	startedCh chan struct{}

	inFlightMu     sync.Mutex
	inFlightCancel context.CancelFunc
	preemptWaiters int

	mu       sync.RWMutex
	trackers []string
}

func newDefaultTrackerHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        4,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   defaultTrackerFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxTrackerSubRedirects {
				return fmt.Errorf("stopped after %d redirects", maxTrackerSubRedirects)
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

func newTrackerSubscriber(
	cfg Config,
	logger *slog.Logger,
	onUpdate func([]string),
) (*trackerSubscriber, error) {
	sub, err := newTrackerSubscriberPaused(cfg, logger, onUpdate)
	if err != nil {
		return nil, err
	}
	if err := sub.start(); err != nil {
		return nil, err
	}
	return sub, nil
}

func newTrackerSubscriberPaused(
	cfg Config,
	logger *slog.Logger,
	onUpdate func([]string),
) (*trackerSubscriber, error) {
	subCtx, subCancel := context.WithCancel(context.Background())
	nursery, err := conc.NewNursery(subCtx)
	if err != nil {
		subCancel()
		return nil, err
	}
	client := cfg.TrackerHTTPClient
	ownsClient := false
	if client == nil {
		client = newDefaultTrackerHTTPClient()
		ownsClient = true
	}

	return &trackerSubscriber{
		urls:           slices.Clone(cfg.TrackerSubscribeURLs),
		interval:       cfg.TrackerRefreshInterval,
		clock:          cfg.Clock,
		userAgent:      cfg.UserAgent,
		logger:         logger,
		httpClient:     client,
		ownsHTTPClient: ownsClient,
		onUpdate:       onUpdate,
		subCtx:         subCtx,
		subCancel:      subCancel,
		nursery:        nursery,
		refreshSem:     make(chan struct{}, 1),
		initialDone:    make(chan struct{}),
		startedCh:      make(chan struct{}),
	}, nil
}

func (s *trackerSubscriber) start() error {
	if s == nil {
		return nil
	}
	s.startMu.Lock()
	if s.subCtx.Err() != nil {
		s.startMu.Unlock()
		return errTrackerSubStopped
	}
	if s.started {
		s.startMu.Unlock()
		return nil
	}
	if err := s.nursery.Go(s.run); err != nil {
		s.startMu.Unlock()
		s.subCancel()
		_ = s.nursery.Close()
		s.markInitialDone()
		s.closeOwnedClient()
		return err
	}
	s.started = true
	close(s.startedCh)
	s.startMu.Unlock()
	return nil
}

func (s *trackerSubscriber) waitStarted(ctx context.Context) error {
	if s == nil {
		return nil
	}
	select {
	case <-s.startedCh:
		if s.subCtx.Err() != nil {
			return errTrackerSubStopped
		}
		return nil
	default:
	}
	select {
	case <-s.startedCh:
		if s.subCtx.Err() != nil {
			return errTrackerSubStopped
		}
		return nil
	case <-s.subCtx.Done():
		return errTrackerSubStopped
	case <-ctx.Done():
		if s.subCtx.Err() != nil {
			return errTrackerSubStopped
		}
		return ctx.Err()
	}
}

func (s *trackerSubscriber) markInitialDone() {
	if s == nil {
		return
	}
	s.initialOnce.Do(func() {
		close(s.initialDone)
	})
}

func (s *trackerSubscriber) Trackers() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.trackers)
}

func (s *trackerSubscriber) WaitInitial(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-s.initialDone:
		if s.subCtx.Err() != nil {
			return errTrackerSubStopped
		}
		return nil
	default:
	}
	select {
	case <-s.initialDone:
		if s.subCtx.Err() != nil {
			return errTrackerSubStopped
		}
		return nil
	case <-s.subCtx.Done():
		return errTrackerSubStopped
	case <-ctx.Done():
		if s.subCtx.Err() != nil {
			return errTrackerSubStopped
		}
		return ctx.Err()
	}
}

func (s *trackerSubscriber) RefreshNow(ctx context.Context) ([]string, error) {
	return s.refreshNow(ctx, false)
}

func (s *trackerSubscriber) RefreshNowPreempt(ctx context.Context) ([]string, error) {
	return s.refreshNow(ctx, true)
}

func (s *trackerSubscriber) refreshNow(ctx context.Context, preempt bool) ([]string, error) {
	if s == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.waitStarted(ctx); err != nil {
		return nil, err
	}
	if _, err := s.refreshOnce(ctx, true, preempt); err != nil {
		if errors.Is(err, errTrackerRefreshPreempted) {
			return nil, context.Canceled
		}
		return nil, err
	}
	return s.Trackers(), nil
}

func (s *trackerSubscriber) Close() error {
	if s == nil {
		return nil
	}
	s.subCancel()
	err := s.nursery.Close()
	s.refreshSem <- struct{}{}
	s.closed = true
	<-s.refreshSem
	s.markInitialDone()
	s.closeOwnedClient()
	return err
}

func (s *trackerSubscriber) closeOwnedClient() {
	if s.ownsHTTPClient && s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
}

func (s *trackerSubscriber) nextWaitDuration(ok bool, retryDelay time.Duration) time.Duration {
	if ok || retryDelay <= 0 || retryDelay >= s.interval {
		return s.interval
	}
	return retryDelay
}

func advanceTrackerRetryDelay(ok bool, prev time.Duration) time.Duration {
	if ok {
		return 0
	}
	if prev <= 0 {
		return defaultTrackerInitialRetryWait
	}
	return min(prev*2, maxTrackerRetryBackoff)
}

func (s *trackerSubscriber) nextRunSchedule(ok bool, err error, prevRetry time.Duration) (nextRetry, waitDur time.Duration) {
	if errors.Is(err, errTrackerRefreshPreempted) {
		return 0, s.nextWaitDuration(false, defaultTrackerInitialRetryWait)
	}
	nextRetry = advanceTrackerRetryDelay(ok, prevRetry)
	return nextRetry, s.nextWaitDuration(ok, nextRetry)
}

func (s *trackerSubscriber) run(ctx context.Context) error {
	ok, err := s.refreshOnce(ctx, false, false)
	retryDelay, waitDur := s.nextRunSchedule(ok, err, 0)

	timer := s.clock.NewTimer(waitDur)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C():
			ok, err = s.refreshOnce(ctx, false, false)
			retryDelay, waitDur = s.nextRunSchedule(ok, err, retryDelay)
			timer.Reset(waitDur)
		}
	}
}

func (s *trackerSubscriber) refreshCancelErr(
	ctx context.Context,
	callerInitiated, preemptible bool,
	preempted *atomic.Bool,
) error {
	if s.subCtx.Err() != nil {
		return errTrackerSubStopped
	}
	if callerInitiated && ctx.Err() != nil {
		return ctx.Err()
	}
	if preemptible && preempted != nil && preempted.Load() {
		return errTrackerRefreshPreempted
	}
	return nil
}

func (s *trackerSubscriber) cancelInFlight() {
	s.inFlightMu.Lock()
	fn := s.inFlightCancel
	s.inFlightMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *trackerSubscriber) acquireRefreshSemFor(ctx, reqCtx context.Context, preempt bool) error {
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

func (s *trackerSubscriber) registerInFlight(fn context.CancelFunc) bool {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if s.preemptWaiters > 0 {
		return false
	}
	s.inFlightCancel = fn
	return true
}

func (s *trackerSubscriber) clearInFlight() {
	s.inFlightMu.Lock()
	s.inFlightCancel = nil
	s.inFlightMu.Unlock()
}

func (s *trackerSubscriber) acquireRefreshSem(ctx, reqCtx context.Context) error {
	select {
	case s.refreshSem <- struct{}{}:
		return nil
	case <-s.subCtx.Done():
		return errTrackerSubStopped
	case <-reqCtx.Done():
		if s.subCtx.Err() != nil {
			return errTrackerSubStopped
		}
		return ctx.Err()
	}
}

func (s *trackerSubscriber) refreshOnce(ctx context.Context, callerInitiated, preempt bool) (bool, error) {
	preemptible := !callerInitiated || preempt
	if err := s.refreshCancelErr(ctx, callerInitiated, preemptible, nil); err != nil {
		return false, err
	}
	reqCtx, cancel := context.WithCancel(ctx)
	stopAfter := context.AfterFunc(s.subCtx, cancel)
	defer func() {
		stopAfter()
		cancel()
	}()

	if err := s.acquireRefreshSemFor(ctx, reqCtx, preempt); err != nil {
		return false, err
	}
	defer func() { <-s.refreshSem }()

	if s.closed {
		return false, errTrackerSubStopped
	}
	if err := s.refreshCancelErr(ctx, callerInitiated, preemptible, nil); err != nil {
		return false, err
	}

	var preempted atomic.Bool
	if preemptible {
		if !s.registerInFlight(func() {
			preempted.Store(true)
			cancel()
		}) {
			preempted.Store(true)
			return false, s.refreshCancelErr(ctx, callerInitiated, preemptible, &preempted)
		}
		defer s.clearInFlight()
	}

	merged, succeeded, err := s.fetchMergedTrackers(ctx, reqCtx, callerInitiated, preemptible, &preempted)
	if err != nil {
		return false, err
	}
	if err := s.refreshCancelErr(ctx, callerInitiated, preemptible, &preempted); err != nil {
		return false, err
	}
	if succeeded == 0 {
		s.markInitialDone()
		return false, nil
	}

	s.mu.Lock()
	s.trackers = merged
	s.mu.Unlock()
	s.markInitialDone()

	if s.onUpdate != nil && s.subCtx.Err() == nil {
		s.onUpdate(slices.Clone(merged))
	}
	return true, nil
}

func (s *trackerSubscriber) fetchMergedTrackers(
	ctx, reqCtx context.Context,
	callerInitiated, preemptible bool,
	preempted *atomic.Bool,
) ([]string, int, error) {
	seen := make(map[string]struct{}, maxSubscribedTrackers)
	merged := make([]string, 0, maxSubscribedTrackers)
	succeeded := 0

	for _, subURL := range s.urls {
		if err := s.refreshCancelErr(ctx, callerInitiated, preemptible, preempted); err != nil {
			return nil, 0, err
		}
		list, err := s.fetchList(reqCtx, subURL)
		if err != nil {
			if cancelErr := s.refreshCancelErr(ctx, callerInitiated, preemptible, preempted); cancelErr != nil {
				return nil, 0, cancelErr
			}
			if s.logger != nil {
				s.logger.Warn("bt public tracker subscription fetch failed",
					slog.String("url", redact.URL(subURL)),
					slog.String("err", redact.Error(err)),
				)
			}
			continue
		}
		succeeded++
		merged = appendUniqueCappedTrackers(merged, seen, list, maxSubscribedTrackers)
		if len(merged) >= maxSubscribedTrackers {
			break
		}
	}
	return merged, succeeded, nil
}

func appendUniqueCappedTrackers(dst []string, seen map[string]struct{}, src []string, limit int) []string {
	for _, tr := range src {
		if len(dst) >= limit {
			break
		}
		if _, dup := seen[tr]; dup {
			continue
		}
		seen[tr] = struct{}{}
		dst = append(dst, tr)
	}
	return dst
}

func (s *trackerSubscriber) fetchList(ctx context.Context, subURL string) ([]string, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, defaultTrackerFetchTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, subURL, nil)
	if err != nil {
		return nil, err
	}
	if s.userAgent != "" {
		req.Header.Set("User-Agent", s.userAgent)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	return parseTrackerList(resp.Body)
}

func parseTrackerList(r io.Reader) ([]string, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxTrackerListBodyBytes+1))
	if err != nil {
		return nil, err
	}
	truncated := len(raw) > maxTrackerListBodyBytes
	if truncated {
		raw = raw[:maxTrackerListBodyBytes]
	}
	raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
	if truncated {
		lastNL := bytes.LastIndexByte(raw, '\n')
		if lastNL < 0 {
			return nil, nil
		}
		raw = raw[:lastNL]
	}

	seen := make(map[string]struct{}, 64)
	var out []string
	for _, rawLine := range bytes.Split(raw, []byte{'\n'}) {
		line := strings.TrimSuffix(string(rawLine), "\r")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if err := validateSubscribedTrackerURL(line); err != nil {
			continue
		}
		if _, dup := seen[line]; dup {
			continue
		}
		seen[line] = struct{}{}
		out = append(out, line)
		if len(out) >= maxSubscribedTrackers {
			break
		}
	}
	return out, nil
}

func validateSubscribedTrackerURL(raw string) error {
	if raw == "" || hasControlChars(raw) {
		return ErrInvalidMagnet
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Host == "" || u.Hostname() == "" {
		return ErrInvalidMagnet
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "udp":
		return nil
	default:
		return ErrInvalidMagnet
	}
}

func (e *Engine) currentTrackerSub() (*trackerSubscriber, bool, error) {
	if err := e.checkUsable(); err != nil {
		return nil, false, err
	}
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return nil, false, ErrEngineClosed
	}
	sub := e.trackerSub
	switching := e.trackerSubSwitching
	e.mu.Unlock()
	return sub, switching, nil
}

func (e *Engine) currentTrackerSubAfterSwap() (*trackerSubscriber, bool, error) {
	e.configMu.Lock()
	defer e.configMu.Unlock()
	return e.currentTrackerSub()
}

func (e *Engine) nextTrackerSubAfterSwap(ctx context.Context) (*trackerSubscriber, bool, error) {
	if e.closed.Load() {
		return nil, false, ErrEngineClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return e.currentTrackerSubAfterSwap()
}

func (e *Engine) WaitTrackerSync(ctx context.Context) error {
	if err := e.checkUsable(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sub, switching, err := e.currentTrackerSub()
	if err != nil {
		return err
	}
	var prevSub *trackerSubscriber
	for range maxTrackerSyncRetries {
		if sub == nil && !switching {
			return nil
		}
		if sub == nil {
			sub, switching, err = e.nextTrackerSubAfterSwap(ctx)
			if err != nil {
				return err
			}
			continue
		}
		if sub == prevSub {
			return nil
		}
		prevSub = sub
		waitErr := sub.WaitInitial(ctx)
		if waitErr == nil {
			return nil
		}
		if !errors.Is(waitErr, errTrackerSubStopped) {
			return waitErr
		}
		sub, switching, err = e.nextTrackerSubAfterSwap(ctx)
		if err != nil {
			return err
		}
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	return nil
}

func (e *Engine) RefreshTrackers(ctx context.Context) ([]string, error) {
	return e.refreshTrackers(ctx, false)
}

func (e *Engine) PreemptRefreshTrackers(ctx context.Context) ([]string, error) {
	return e.refreshTrackers(ctx, true)
}

func (e *Engine) invokeTrackerSubRefresh(sub *trackerSubscriber, ctx context.Context, preempt bool) ([]string, error) {
	if preempt {
		return sub.RefreshNowPreempt(ctx)
	}
	return sub.RefreshNow(ctx)
}

func (e *Engine) refreshTrackers(ctx context.Context, preempt bool) ([]string, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sub, switching, err := e.currentTrackerSub()
	if err != nil {
		return nil, err
	}
	var prevSub *trackerSubscriber
	for range maxTrackerSyncRetries {
		if sub == nil && !switching {
			return nil, nil
		}
		if sub == nil {
			sub, switching, err = e.nextTrackerSubAfterSwap(ctx)
			if err != nil {
				return nil, err
			}
			continue
		}
		if sub == prevSub {
			return nil, ErrIllegalState
		}
		prevSub = sub
		trackers, refreshErr := e.invokeTrackerSubRefresh(sub, ctx, preempt)
		if refreshErr == nil {
			return trackers, nil
		}
		if !errors.Is(refreshErr, errTrackerSubStopped) {
			return nil, refreshErr
		}
		sub, switching, err = e.nextTrackerSubAfterSwap(ctx)
		if err != nil {
			return nil, err
		}
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	return nil, ErrIllegalState
}

func (e *Engine) waitSubscribedTrackers(ctx context.Context) []string {
	if e == nil || e.closed.Load() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, defaultTrackerStartWaitCap)
	defer cancel()
	_ = e.WaitTrackerSync(waitCtx)
	return e.subscribedTrackers()
}

func (e *Engine) ActiveSessionTrackers(infoHash string) []string {
	if !e.IsValid() {
		return nil
	}
	want := strings.ToLower(strings.TrimSpace(infoHash))
	if want == "" {
		return nil
	}
	e.mu.Lock()
	if e.closed.Load() || len(e.sessions) == 0 {
		e.mu.Unlock()
		return nil
	}
	active := make([]*Session, 0, len(e.sessions))
	for s := range e.sessions {
		active = append(active, s)
	}
	e.mu.Unlock()

	for _, s := range active {
		if trackers := s.subscribedTrackersForInfoHash(want); len(trackers) > 0 {
			return trackers
		}
	}
	return nil
}

func (s *Session) subscribedTrackersForInfoHash(wantLowerHex string) []string {
	if s == nil || s.stopped.Load() || s.currentPhase() == phaseClosed {
		return nil
	}
	s.mu.RLock()
	if s.stopped.Load() || s.currentPhase() == phaseClosed || s.isPrivate || s.layout == nil || len(s.injectedSubTrackers) == 0 {
		s.mu.RUnlock()
		return nil
	}
	tor := s.tor
	matched := false
	if ih, ok := s.taskSnapshot.InfoHash.Get(); ok && strings.EqualFold(ih.String(), wantLowerHex) {
		matched = true
	}
	var out []string
	if matched {
		out = sortedStringSet(s.injectedSubTrackers)
	}
	s.mu.RUnlock()
	if matched {
		return out
	}
	ihHex, ok := resolvedTorrentInfoHash(tor)
	if !ok || !strings.EqualFold(ihHex, wantLowerHex) {
		return nil
	}
	s.mu.RLock()
	if s.stopped.Load() || s.currentPhase() == phaseClosed || s.isPrivate || s.layout == nil || len(s.injectedSubTrackers) == 0 {
		s.mu.RUnlock()
		return nil
	}
	out = sortedStringSet(s.injectedSubTrackers)
	s.mu.RUnlock()
	return out
}

func sortedStringSet(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
