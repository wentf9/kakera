package bt

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

const (
	DefaultPartSuffix             = ".part"
	DefaultPeerIDPrefix           = "-KK0100-"
	DefaultUserAgent              = "Kakera/0.1.0"
	DefaultTrackerRefreshInterval = 24 * time.Hour
	DefaultTrackerFetchTimeout    = 15 * time.Second

	maxListenPort             = 65535
	maxPeerIDPrefixBytes      = 20
	defaultStopAnnounceCap    = 5 * time.Second
	defaultTickInterval       = 200 * time.Millisecond
	bep3BlockBytes            = 16 << 10
	defaultRateBurstBytes     = bep3BlockBytes
	maxUploadPeerRequestBytes = 4 * bep3BlockBytes
	maxUploadBurstBytes       = 16 * bep3BlockBytes
)

type Config struct {
	FS          ports.ScopedRootFS
	SinkFactory ports.DiskSinkFactory
	Clock       ports.Clock
	Logger      *slog.Logger

	PartSuffix string
	ListenPort int
	ListenHost string

	EnableDHT bool
	EnablePEX bool
	EnableLPD bool

	PeerIDPrefix string
	UserAgent    string

	DisableIPv6             bool
	NoDefaultPortForwarding bool
	DisableUTP              bool

	TrackerSubscribeURLs   []string
	TrackerRefreshInterval time.Duration
	TrackerHTTPClient      *http.Client

	AntiLeech           AntiLeechConfig
	AntiLeechBanStore   AntiLeechBanStore
	AntiLeechHTTPClient *http.Client

	DeferSubscriberStart bool

	OnClientActivated func()
	OnIdle            func()
}

type ClientRuntimeConfig struct {
	ListenPort              int
	EnableDHT               bool
	EnablePEX               bool
	EnableLPD               bool
	NoDefaultPortForwarding bool
	PeerIDPrefix            string
	UserAgent               string
	DisableIPv6             bool
	DisableAggressiveUpload bool
}

type RuntimeConfigUpdate struct {
	Client                 ClientRuntimeConfig
	TrackerSubscribeURLs   []string
	TrackerRefreshInterval time.Duration
	AntiLeech              AntiLeechConfig
	DeferSubscriberStart   bool
}

type UpdateResult struct {
	Applied           []string
	DeferredUntilIdle []string
}

func (c Config) clientRuntimeConfig() ClientRuntimeConfig {
	return ClientRuntimeConfig{
		ListenPort:              c.ListenPort,
		EnableDHT:               c.EnableDHT,
		EnablePEX:               c.EnablePEX,
		EnableLPD:               c.EnableLPD,
		NoDefaultPortForwarding: c.NoDefaultPortForwarding,
		PeerIDPrefix:            c.PeerIDPrefix,
		UserAgent:               c.UserAgent,
		DisableIPv6:             c.DisableIPv6,
		DisableAggressiveUpload: c.AntiLeech.Enabled && c.AntiLeech.StrictTitForTat,
	}
}

func (c *Config) applyRuntimeUpdate(upd RuntimeConfigUpdate) {
	c.ListenPort = upd.Client.ListenPort
	c.EnableDHT = upd.Client.EnableDHT
	c.EnablePEX = upd.Client.EnablePEX
	c.EnableLPD = upd.Client.EnableLPD
	c.NoDefaultPortForwarding = upd.Client.NoDefaultPortForwarding
	c.PeerIDPrefix = upd.Client.PeerIDPrefix
	c.UserAgent = upd.Client.UserAgent
	c.DisableIPv6 = upd.Client.DisableIPv6
	c.TrackerSubscribeURLs = upd.TrackerSubscribeURLs
	c.TrackerRefreshInterval = upd.TrackerRefreshInterval
	c.AntiLeech = cloneAntiLeechConfig(upd.AntiLeech)
}

func ValidateConfig(cfg Config) error {
	_, err := validateAndNormalizeConfig(cfg)
	return err
}

func ValidateRuntimeConfigUpdate(upd RuntimeConfigUpdate) error {
	_, err := validateAndNormalizeRuntimeUpdate(upd)
	return err
}

func DefaultConfig(fs ports.ScopedRootFS, clock ports.Clock) Config {
	return Config{
		FS:           fs,
		Clock:        clock,
		PartSuffix:   DefaultPartSuffix,
		EnableDHT:    true,
		EnablePEX:    true,
		PeerIDPrefix: DefaultPeerIDPrefix,
		UserAgent:    DefaultUserAgent,
		AntiLeech:    DefaultAntiLeechConfig(),
	}
}

func validateAndNormalizeConfig(cfg Config) (Config, error) {
	if cfg.FS == nil {
		return Config{}, fmt.Errorf("%w: %w: FS is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return Config{}, fmt.Errorf("%w: %w: FS has invalid path flavor %v", ErrInvalidConfig, ports.ErrInvalidArgument, flavor)
	}
	if cfg.Clock == nil {
		return Config{}, fmt.Errorf("%w: %w: Clock is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if strings.ContainsAny(cfg.ListenHost, "\x00\r\n") {
		return Config{}, fmt.Errorf("%w: %w: ListenHost contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}

	norm := cfg
	if norm.PartSuffix == "" {
		norm.PartSuffix = DefaultPartSuffix
	}
	if err := validatePartSuffix(norm.PartSuffix, flavor); err != nil {
		return Config{}, err
	}
	rtNorm, err := validateAndNormalizeRuntimeUpdate(RuntimeConfigUpdate{
		Client:                 norm.clientRuntimeConfig(),
		TrackerSubscribeURLs:   norm.TrackerSubscribeURLs,
		TrackerRefreshInterval: norm.TrackerRefreshInterval,
		AntiLeech:              norm.AntiLeech,
	})
	if err != nil {
		return Config{}, err
	}
	norm.applyRuntimeUpdate(rtNorm)
	return norm, nil
}

func validateAndNormalizeRuntimeUpdate(upd RuntimeConfigUpdate) (RuntimeConfigUpdate, error) {
	norm, _, err := validateAndNormalizeRuntimeUpdateWithRules(upd)
	return norm, err
}

func validateAndNormalizeRuntimeUpdateWithRules(upd RuntimeConfigUpdate) (RuntimeConfigUpdate, *compiledAntiLeechRules, error) {
	if upd.Client.ListenPort < 0 || upd.Client.ListenPort > maxListenPort {
		return RuntimeConfigUpdate{}, nil, fmt.Errorf("%w: %w: ListenPort %d out of range [0, %d]", ErrInvalidConfig, ports.ErrInvalidArgument, upd.Client.ListenPort, maxListenPort)
	}
	norm := upd
	if norm.Client.PeerIDPrefix == "" {
		norm.Client.PeerIDPrefix = DefaultPeerIDPrefix
	}
	if len(norm.Client.PeerIDPrefix) > maxPeerIDPrefixBytes || strings.ContainsAny(norm.Client.PeerIDPrefix, "\x00\r\n") {
		return RuntimeConfigUpdate{}, nil, fmt.Errorf("%w: %w: invalid PeerIDPrefix", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if norm.Client.UserAgent == "" {
		norm.Client.UserAgent = DefaultUserAgent
	}
	if strings.ContainsAny(norm.Client.UserAgent, "\x00\r\n") {
		return RuntimeConfigUpdate{}, nil, fmt.Errorf("%w: %w: UserAgent contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if norm.TrackerRefreshInterval < 0 {
		return RuntimeConfigUpdate{}, nil, fmt.Errorf("%w: %w: TrackerRefreshInterval must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if norm.TrackerRefreshInterval == 0 {
		norm.TrackerRefreshInterval = DefaultTrackerRefreshInterval
	}
	if len(upd.TrackerSubscribeURLs) > 0 {
		subURLs, err := validateSubscribeURLs(upd.TrackerSubscribeURLs)
		if err != nil {
			return RuntimeConfigUpdate{}, nil, err
		}
		norm.TrackerSubscribeURLs = subURLs
	} else {
		norm.TrackerSubscribeURLs = nil
	}
	alNorm, alRules, err := validateAndNormalizeAntiLeechConfig(upd.AntiLeech)
	if err != nil {
		return RuntimeConfigUpdate{}, nil, err
	}
	norm.AntiLeech = alNorm
	norm.Client.DisableAggressiveUpload = alNorm.Enabled && alNorm.StrictTitForTat
	return norm, alRules, nil
}

func validateSubscribeURLs(raw []string) ([]string, error) {
	return validateHTTPSubscribeURLs("TrackerSubscribeURLs", raw, 0)
}

func validateHTTPSubscribeURLs(field string, raw []string, maxCount int) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if maxCount > 0 && len(raw) > maxCount {
		return nil, fmt.Errorf("%w: %w: %s exceeds %d entries", ErrInvalidConfig, ports.ErrInvalidArgument, field, maxCount)
	}
	out := make([]string, 0, len(raw))
	for i, s := range raw {
		if s == "" || strings.TrimSpace(s) != s || hasControlChars(s) {
			return nil, fmt.Errorf("%w: %w: %s[%d] is empty or contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument, field, i)
		}
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.Hostname() == "" {
			return nil, fmt.Errorf("%w: %w: %s[%d] is not a valid HTTP(S) URL", ErrInvalidConfig, ports.ErrInvalidArgument, field, i)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return nil, fmt.Errorf("%w: %w: %s[%d] must use http or https scheme", ErrInvalidConfig, ports.ErrInvalidArgument, field, i)
		}
		out = append(out, s)
	}
	return slices.Clone(out), nil
}

func hasControlChars(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func validatePartSuffix(suffix string, flavor pathalg.LocalPathFlavor) error {
	if err := pathalg.ValidatePartSuffixFor(suffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return fmt.Errorf("%w: %w: invalid PartSuffix %q: %w", ErrInvalidConfig, ports.ErrInvalidArgument, suffix, err)
	}
	return nil
}

type limiterWaiter struct {
	cancel context.CancelFunc
	woken  bool
}

type byteRateLimiter struct {
	clock            ports.Clock
	mu               sync.Mutex
	limitBytesPerSec int64
	burst            float64
	tokens           float64
	last             time.Time
	waiters          []*limiterWaiter
}

func newByteRateLimiter(clock ports.Clock, bps int64) *byteRateLimiter {
	l := &byteRateLimiter{
		clock: clock,
		last:  clock.Now(),
	}
	l.SetLimit(bps)
	return l
}

func (l *byteRateLimiter) SetLimit(bps int64) {
	if l == nil {
		return
	}
	if bps < 0 {
		bps = 0
	}
	l.mu.Lock()
	now := l.clock.Now()
	oldLimit := l.limitBytesPerSec
	if oldLimit > 0 {
		l.refillLocked(now)
	} else {
		l.last = now
	}
	l.limitBytesPerSec = bps
	shouldWake := false
	if bps == 0 {
		l.burst = 0
		l.tokens = 0
		shouldWake = true
	} else {
		l.burst = float64(max(bps, defaultRateBurstBytes))
		if oldLimit == 0 {
			l.tokens = l.burst
		} else {
			if l.tokens > l.burst {
				l.tokens = l.burst
			}
			if bps > oldLimit {
				if l.tokens < 0 {
					l.tokens = 0
				}
				shouldWake = true
			}
		}
	}
	var cancels []context.CancelFunc
	if shouldWake {
		cancels = l.wakeAllWaitersLocked()
	}
	l.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (l *byteRateLimiter) refillLocked(now time.Time) {
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens = min(l.burst, l.tokens+elapsed.Seconds()*float64(l.limitBytesPerSec))
		l.last = now
	}
}

func (l *byteRateLimiter) wakeAllWaitersLocked() []context.CancelFunc {
	if len(l.waiters) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(l.waiters))
	for _, w := range l.waiters {
		w.woken = true
		if w.cancel != nil {
			cancels = append(cancels, w.cancel)
			w.cancel = nil
		}
	}
	clear(l.waiters)
	l.waiters = l.waiters[:0]
	return cancels
}

func (l *byteRateLimiter) removeWaiterLocked(target *limiterWaiter) {
	for i, w := range l.waiters {
		if w == target {
			last := len(l.waiters) - 1
			l.waiters[i] = l.waiters[last]
			l.waiters[last] = nil
			l.waiters = l.waiters[:last]
			return
		}
	}
}

func (l *byteRateLimiter) WaitN(ctx context.Context, n int64) error {
	if l == nil || n <= 0 {
		return nil
	}
	remaining := float64(n)
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.mu.Lock()
		if l.limitBytesPerSec <= 0 {
			l.mu.Unlock()
			return nil
		}
		l.refillLocked(l.clock.Now())
		chunk := min(remaining, l.burst)
		l.tokens -= chunk
		remaining -= chunk
		if l.tokens >= 0 {
			l.mu.Unlock()
			continue
		}
		wait := computeTokenWait(-l.tokens, l.limitBytesPerSec)
		sleepCtx, sleepCancel := context.WithCancel(ctx)
		w := &limiterWaiter{cancel: sleepCancel}
		l.waiters = append(l.waiters, w)
		l.mu.Unlock()

		sleepErr := l.clock.Sleep(sleepCtx, wait)
		sleepCancel()

		l.mu.Lock()
		l.removeWaiterLocked(w)
		woken := w.woken
		if ctx.Err() != nil && l.limitBytesPerSec > 0 {
			l.tokens = min(l.burst, l.tokens+chunk)
		}
		l.mu.Unlock()

		if err := ctx.Err(); err != nil {
			return err
		}
		if sleepErr != nil && !woken {
			return sleepErr
		}
	}
	return nil
}

func computeTokenWait(deficit float64, limit int64) time.Duration {
	if deficit <= 0 || limit <= 0 {
		return time.Nanosecond
	}
	waitNs := math.Ceil((deficit / float64(limit)) * float64(time.Second))
	if math.IsNaN(waitNs) || waitNs <= 1 {
		return time.Nanosecond
	}
	const maxWait = float64(time.Duration(1 << 62))
	if waitNs >= maxWait {
		return time.Duration(1 << 62)
	}
	return time.Duration(waitNs)
}

func newUploadRateLimiter(bps int64) *rate.Limiter {
	lim := rate.NewLimiter(rate.Inf, maxUploadPeerRequestBytes)
	setUploadRateLimiter(lim, bps)
	return lim
}

// setUploadRateLimiter keeps burst >= maxUploadPeerRequestBytes (matching ClientConfig.MaxAllocPeerRequestDataPerConn) across every transition so anacrolix/torrent PeerConn.upload ReserveN never panics with !res.OK().
func setUploadRateLimiter(lim *rate.Limiter, bps int64) {
	if lim == nil {
		return
	}
	if bps <= 0 {
		lim.SetLimit(rate.Inf)
		lim.SetBurst(maxUploadPeerRequestBytes)
		return
	}
	lim.SetLimit(rate.Limit(bps))
	lim.SetBurst(uploadRateBurstBytes(bps))
}

func clampUploadBurstBytes(burst int) int {
	if burst <= maxUploadPeerRequestBytes {
		return maxUploadPeerRequestBytes
	}
	if burst >= maxUploadBurstBytes {
		return maxUploadBurstBytes
	}
	return burst
}

func uploadRateBurstBytesFor(bps int64, requested int) int {
	if bps <= 0 {
		return maxUploadPeerRequestBytes
	}
	if requested > 0 {
		return clampUploadBurstBytes(requested)
	}
	if bps >= maxUploadBurstBytes {
		return maxUploadBurstBytes
	}
	return clampUploadBurstBytes(int(bps))
}

func uploadRateBurstBytes(bps int64) int {
	return uploadRateBurstBytesFor(bps, 0)
}
