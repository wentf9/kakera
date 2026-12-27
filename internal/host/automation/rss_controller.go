package automation

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const rssSchedRetryDelay = 15 * time.Second

// RSSController schedules periodic RSS/Atom/Torznab feed polling, evaluates RE2 and
// Smart Episode rules, deduplicates items, and enqueues matching downloads via injected ports.
//
//kakera:opaque
//kakera:failclosed
type RSSController struct {
	mu       sync.Mutex
	valid    bool
	starting bool
	started  bool
	closed   bool
	enabled  bool

	defaultInterval      time.Duration
	minInterval          time.Duration
	fetchTimeout         time.Duration
	maxFeedBytes         int64
	maxConcurrentFetches int
	maxItemsPerFeed      int
	seenRetentionDays    int

	clock    ports.Clock
	entropy  ports.Entropy
	http     HTTPClientProvider
	enqueuer TaskEnqueuer
	store    RSSStore
	logger   *slog.Logger

	nursery   *conc.Nursery
	sem       chan struct{}
	wakeupCh  chan struct{}
	feedLocks map[string]*conc.CtxMutex

	schedMu  sync.Mutex
	inFlight map[string]struct{}

	feedsActive           atomic.Int64
	rulesActive           atomic.Int64
	pollsOKTotal          atomic.Uint64
	pollsNotModifiedTotal atomic.Uint64
	pollsErrorTotal       atomic.Uint64
	itemsSeededTotal      atomic.Uint64
	itemsEnqueuedTotal    atomic.Uint64
	itemsDuplicateTotal   atomic.Uint64
	itemsEpisodeDupTotal  atomic.Uint64
	itemsFilteredTotal    atomic.Uint64
	itemsErrorTotal       atomic.Uint64
}

// NewRSSController validates cfg and constructs a fail-closed RSSController.
func NewRSSController(cfg RSSControllerConfig) (*RSSController, error) {
	if cfg.Clock == nil || cfg.HTTP == nil || cfg.Enqueuer == nil || cfg.Store == nil {
		return nil, fmt.Errorf("%w: Clock, HTTP, Enqueuer, and Store are required", ErrInvalidArgument)
	}
	norm, err := normalizeRSSControllerConfig(cfg)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	entropy := cfg.Entropy
	if entropy == nil {
		entropy = rand.Reader
	}
	return &RSSController{
		valid:                true,
		enabled:              cfg.Enabled,
		defaultInterval:      norm.defaultInterval,
		minInterval:          norm.minInterval,
		fetchTimeout:         norm.fetchTimeout,
		maxFeedBytes:         norm.maxFeedBytes,
		maxConcurrentFetches: norm.maxConcurrentFetches,
		maxItemsPerFeed:      norm.maxItemsPerFeed,
		seenRetentionDays:    norm.seenRetentionDays,
		clock:                cfg.Clock,
		entropy:              entropy,
		http:                 cfg.HTTP,
		enqueuer:             cfg.Enqueuer,
		store:                cfg.Store,
		logger:               logger,
		sem:                  make(chan struct{}, norm.maxConcurrentFetches),
		wakeupCh:             make(chan struct{}, 1),
		feedLocks:            make(map[string]*conc.CtxMutex),
		inFlight:             make(map[string]struct{}),
	}, nil
}

type normalizedRSSConfig struct {
	defaultInterval      time.Duration
	minInterval          time.Duration
	fetchTimeout         time.Duration
	maxFeedBytes         int64
	maxConcurrentFetches int
	maxItemsPerFeed      int
	seenRetentionDays    int
}

func normalizeRSSControllerConfig(cfg RSSControllerConfig) (normalizedRSSConfig, error) {
	minIntvl, defIntvl, fetchTO, err := normalizeRSSTimings(cfg)
	if err != nil {
		return normalizedRSSConfig{}, err
	}
	maxBytes := cfg.MaxFeedBytes.Bytes()
	if maxBytes < 0 {
		return normalizedRSSConfig{}, fmt.Errorf("%w: MaxFeedBytes must be non-negative", ErrInvalidArgument)
	}
	if maxBytes == 0 {
		maxBytes = DefaultRSSMaxFeedBytes
	}
	if maxBytes > MaxRSSMaxFeedBytesLimit {
		return normalizedRSSConfig{}, fmt.Errorf("%w: MaxFeedBytes exceeds maximum %d bytes", ErrInvalidArgument, MaxRSSMaxFeedBytesLimit)
	}
	maxConc := cfg.MaxConcurrentFetches
	if maxConc == 0 {
		maxConc = DefaultRSSMaxConcurrentFetches
	}
	if maxConc < 1 || maxConc > MaxRSSMaxConcurrentFetches {
		return normalizedRSSConfig{}, fmt.Errorf("%w: MaxConcurrentFetches must be in [1, %d]", ErrInvalidArgument, MaxRSSMaxConcurrentFetches)
	}
	maxItems := cfg.MaxItemsPerFeed
	if maxItems == 0 {
		maxItems = DefaultRSSMaxItemsPerFeed
	}
	if maxItems < 1 || maxItems > MaxRSSMaxItemsPerFeed {
		return normalizedRSSConfig{}, fmt.Errorf("%w: MaxItemsPerFeed must be in [1, %d]", ErrInvalidArgument, MaxRSSMaxItemsPerFeed)
	}
	retDays := cfg.SeenRetentionDays
	if retDays == 0 {
		retDays = DefaultRSSSeenRetentionDays
	}
	if retDays < 1 || retDays > MaxRSSSeenRetentionDays {
		return normalizedRSSConfig{}, fmt.Errorf("%w: SeenRetentionDays must be in [1, %d]", ErrInvalidArgument, MaxRSSSeenRetentionDays)
	}
	return normalizedRSSConfig{
		defaultInterval:      defIntvl,
		minInterval:          minIntvl,
		fetchTimeout:         fetchTO,
		maxFeedBytes:         maxBytes,
		maxConcurrentFetches: maxConc,
		maxItemsPerFeed:      maxItems,
		seenRetentionDays:    retDays,
	}, nil
}

func normalizeRSSTimings(cfg RSSControllerConfig) (minIntvl, defIntvl, fetchTO time.Duration, err error) {
	if cfg.MinInterval.IsNegative() || cfg.DefaultInterval.IsNegative() || cfg.FetchTimeout.IsNegative() {
		return 0, 0, 0, fmt.Errorf("%w: RSS intervals and timeouts must be non-negative", ErrInvalidArgument)
	}
	minIntvl = DefaultRSSMinInterval
	if cfg.MinInterval.IsPositive() {
		minIntvl = cfg.MinInterval.Std()
		if minIntvl < MinRSSMinInterval {
			return 0, 0, 0, fmt.Errorf("%w: MinInterval must be >= %s", ErrInvalidArgument, MinRSSMinInterval)
		}
	}
	defIntvl = DefaultRSSDefaultInterval
	if cfg.DefaultInterval.IsPositive() {
		defIntvl = cfg.DefaultInterval.Std()
		if defIntvl < MinRSSDefaultInterval {
			return 0, 0, 0, fmt.Errorf("%w: DefaultInterval must be >= %s", ErrInvalidArgument, MinRSSDefaultInterval)
		}
	}
	if defIntvl < minIntvl {
		return 0, 0, 0, fmt.Errorf("%w: DefaultInterval (%s) must be >= MinInterval (%s)", ErrInvalidArgument, defIntvl, minIntvl)
	}
	fetchTO = DefaultRSSFetchTimeout
	if cfg.FetchTimeout.IsPositive() {
		fetchTO = cfg.FetchTimeout.Std()
		if fetchTO < MinRSSFetchTimeout {
			return 0, 0, 0, fmt.Errorf("%w: FetchTimeout must be >= %s", ErrInvalidArgument, MinRSSFetchTimeout)
		}
	}
	return minIntvl, defIntvl, fetchTO, nil
}

// IsValid reports whether the controller is initialized and not closed.
func (c *RSSController) IsValid() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid && !c.closed
}

// Enabled reports whether the controller is valid and globally enabled for background polling.
func (c *RSSController) Enabled() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid && !c.closed && c.enabled
}

// Start begins background due-feed scheduling and periodic history pruning when enabled.
func (c *RSSController) Start(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return ErrControllerClosed
	}
	if err := c.beginStart(); err != nil {
		return err
	}
	c.syncActiveGauges(ctx)
	if !c.enabled {
		return c.commitStart(nil, false)
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		c.abortStart()
		return err
	}
	if err := c.commitStart(nursery, true); err != nil {
		_ = nursery.Close()
		return err
	}
	return nil
}

// Close stops background polling, cancels in-flight fetches, and waits for all goroutines to exit.
func (c *RSSController) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		nursery := c.nursery
		c.mu.Unlock()
		if nursery != nil {
			_ = nursery.Close()
		}
		return nil
	}
	c.closed, c.valid = true, false
	nursery := c.nursery
	c.mu.Unlock()
	if nursery != nil {
		_ = nursery.Close()
	}
	return nil
}

// Metrics returns an atomic point-in-time snapshot of RSS counters and active gauges.
func (c *RSSController) Metrics() RSSMetricsSnapshot {
	if c == nil {
		return RSSMetricsSnapshot{}
	}
	feedsActive, rulesActive := 0, 0
	if c.Enabled() {
		feedsActive = int(c.feedsActive.Load())
		rulesActive = int(c.rulesActive.Load())
	}
	return RSSMetricsSnapshot{
		FeedsActive:           feedsActive,
		RulesActive:           rulesActive,
		PollsOKTotal:          c.pollsOKTotal.Load(),
		PollsNotModifiedTotal: c.pollsNotModifiedTotal.Load(),
		PollsErrorTotal:       c.pollsErrorTotal.Load(),
		ItemsSeededTotal:      c.itemsSeededTotal.Load(),
		ItemsEnqueuedTotal:    c.itemsEnqueuedTotal.Load(),
		ItemsDuplicateTotal:   c.itemsDuplicateTotal.Load(),
		ItemsEpisodeDupTotal:  c.itemsEpisodeDupTotal.Load(),
		ItemsFilteredTotal:    c.itemsFilteredTotal.Load(),
		ItemsErrorTotal:       c.itemsErrorTotal.Load(),
	}
}

func (c *RSSController) beginStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		return ErrControllerClosed
	}
	if c.started || c.starting {
		return ErrControllerStarted
	}
	c.starting = true
	return nil
}

func (c *RSSController) abortStart() {
	c.mu.Lock()
	c.starting = false
	c.mu.Unlock()
}

func (c *RSSController) commitStart(nursery *conc.Nursery, spawn bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		c.starting = false
		return ErrControllerClosed
	}
	c.nursery, c.started, c.starting = nursery, true, false
	if !spawn {
		return nil
	}
	if err := nursery.Go(func(runCtx context.Context) error { c.runScheduler(runCtx); return nil }); err != nil {
		c.started, c.nursery = false, nil
		return err
	}
	return nil
}

func (c *RSSController) notifyWakeup() {
	select {
	case c.wakeupCh <- struct{}{}:
	default:
	}
}

func (c *RSSController) feedLock(feedID string) *conc.CtxMutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	lk := c.feedLocks[feedID]
	if lk == nil {
		lk = conc.NewCtxMutex()
		c.feedLocks[feedID] = lk
	}
	return lk
}

func (c *RSSController) deleteFeedLock(feedID string) {
	c.mu.Lock()
	delete(c.feedLocks, feedID)
	c.mu.Unlock()
}

func (c *RSSController) acquireSem(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *RSSController) releaseSem() {
	<-c.sem
}

func (c *RSSController) runScheduler(runCtx context.Context) {
	nextPruneAt := c.clock.Now().Add(RSSPruneInterval)
	for {
		if runCtx.Err() != nil {
			return
		}
		now := c.clock.Now()
		if !now.Before(nextPruneAt) {
			c.runPrune(runCtx, now)
			nextPruneAt = c.clock.Now().Add(RSSPruneInterval)
		}
		waitDur, err := c.dispatchDueFeeds(runCtx, nextPruneAt)
		if err != nil {
			if runCtx.Err() == nil {
				c.logger.Warn("rss scheduler failed to list feeds", slog.String("error", redact.Error(err)))
			}
			waitDur = min(c.minInterval, rssSchedRetryDelay)
		}
		if !c.waitScheduler(runCtx, waitDur) {
			return
		}
	}
}

func (c *RSSController) dispatchDueFeeds(runCtx context.Context, nextPruneAt time.Time) (time.Duration, error) {
	feeds, err := c.store.ListRSSFeeds(runCtx)
	if err != nil {
		return 0, err
	}
	c.updateFeedsActiveCount(feeds)
	if rules, rErr := c.store.ListRSSRules(runCtx); rErr == nil {
		c.updateRulesActiveCount(rules)
	}

	now := c.clock.Now()
	nextWake := nextPruneAt
	for _, feed := range feeds {
		if !feed.Enabled || c.isFeedInFlight(feed.ID) {
			continue
		}
		dueAt := feed.NextPollAt
		if dueAt.IsZero() || !dueAt.After(now) {
			c.spawnScheduledFeedPoll(feed.ID)
			continue
		}
		if dueAt.Before(nextWake) {
			nextWake = dueAt
		}
	}
	return max(nextWake.Sub(c.clock.Now()), time.Duration(0)), nil
}

func (c *RSSController) isFeedInFlight(feedID string) bool {
	c.schedMu.Lock()
	_, busy := c.inFlight[feedID]
	c.schedMu.Unlock()
	return busy
}

func (c *RSSController) spawnScheduledFeedPoll(feedID string) {
	c.schedMu.Lock()
	if _, busy := c.inFlight[feedID]; busy {
		c.schedMu.Unlock()
		return
	}
	c.inFlight[feedID] = struct{}{}
	c.schedMu.Unlock()

	c.mu.Lock()
	nursery := c.nursery
	c.mu.Unlock()
	if nursery == nil {
		c.clearFeedInFlight(feedID)
		return
	}
	err := nursery.Go(func(wCtx context.Context) error {
		defer func() {
			c.clearFeedInFlight(feedID)
			c.notifyWakeup()
		}()
		_, pollErr := c.pollFeedByID(wCtx, feedID)
		if pollErr != nil && wCtx.Err() == nil && !errors.Is(pollErr, ErrNotFound) && !errors.Is(pollErr, ErrControllerClosed) {
			c.logger.Warn("rss background feed poll failed",
				slog.String("feed_id", feedID),
				slog.String("error", redact.Error(pollErr)),
			)
		}
		return nil
	})
	if err != nil {
		c.clearFeedInFlight(feedID)
	}
}

func (c *RSSController) clearFeedInFlight(feedID string) {
	c.schedMu.Lock()
	delete(c.inFlight, feedID)
	c.schedMu.Unlock()
}

func (c *RSSController) waitScheduler(runCtx context.Context, waitDur time.Duration) bool {
	if waitDur <= 0 {
		select {
		case <-runCtx.Done():
			return false
		case <-c.wakeupCh:
			return true
		default:
			return true
		}
	}
	timer := c.clock.NewTimer(waitDur)
	defer timer.Stop()
	select {
	case <-runCtx.Done():
		return false
	case <-c.wakeupCh:
		return true
	case <-timer.C():
		return true
	}
}

func (c *RSSController) runPrune(ctx context.Context, now time.Time) {
	retention := time.Duration(c.seenRetentionDays) * 24 * time.Hour
	cutoff := now.Add(-retention)
	if cutoff.UTC().UnixMilli() <= 0 {
		return
	}
	rssDel, watchDel, err := c.store.PruneAutomationHistory(ctx, cutoff)
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Warn("rss history prune failed", slog.String("error", redact.Error(err)))
		}
		return
	}
	if rssDel > 0 || watchDel > 0 {
		c.logger.Info("automation history pruned",
			slog.Int64("rss_deleted", rssDel),
			slog.Int64("watch_deleted", watchDel),
		)
	}
}

func (c *RSSController) syncActiveGauges(ctx context.Context) {
	if feeds, err := c.store.ListRSSFeeds(ctx); err == nil {
		c.updateFeedsActiveCount(feeds)
	}
	if rules, err := c.store.ListRSSRules(ctx); err == nil {
		c.updateRulesActiveCount(rules)
	}
}

func (c *RSSController) updateFeedsActiveCount(feeds []RSSFeedRecord) {
	var n int64
	for _, f := range feeds {
		if f.Enabled {
			n++
		}
	}
	c.feedsActive.Store(n)
}

func (c *RSSController) updateRulesActiveCount(rules []RSSRule) {
	var n int64
	for _, r := range rules {
		if r.Enabled {
			n++
		}
	}
	c.rulesActive.Store(n)
}
