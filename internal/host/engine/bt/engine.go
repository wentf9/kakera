package bt

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
	pp "github.com/anacrolix/torrent/peer_protocol"
	"golang.org/x/time/rate"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ProtocolEngine                   = (*Engine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*Engine)(nil)
	_ ports.GlobalUploadLimitAwareEngine     = (*Engine)(nil)
)

type clientComplianceSnapshot struct {
	noDHT                   bool
	disablePEX              bool
	noDefaultPortForwarding bool
	enableLPD               bool
	disableTrackers         bool
	disableWebseeds         bool
	noUpload                bool
	peerIDPrefix            string
	userAgent               string
	dhtExtensionAdvertised  bool
	disableAggressiveUpload bool
}

//kakera:opaque
//kakera:failclosed
type Engine struct {
	cfg                   Config
	logger                *slog.Logger
	onClientActivated     func()
	onIdle                func()
	dlLimitMu             sync.RWMutex
	globalDownloadLimiter ports.RateLimiter
	uploadLimitMu         sync.Mutex
	globalUploadLimiter   *rate.Limiter

	// configMu enforces lock order configMu -> persistMu -> g.mu and configMu -> mu -> g.mu; never acquire persistMu under mu/g.mu or configMu from subscriber callbacks.
	configMu      sync.Mutex
	persistMu     sync.Mutex // serializes banStore I/O; never hold across persistNursery.Close() (worker acquires persistMu)
	persistClosed bool
	banStore      AntiLeechBanStore

	mu                     sync.Mutex
	activeClientCfg        ClientRuntimeConfig
	pendingClientCfg       *ClientRuntimeConfig
	clientStale            bool
	trackerURLs            []string
	trackerRefreshInterval time.Duration
	desiredTrackerUA       string
	trackerSub             *trackerSubscriber
	trackerSubSwitching    bool
	ruleSubURLs            []string
	ruleSubInterval        time.Duration
	ruleSubUA              string
	ruleSub                *antiLeechRuleSubscriber
	ruleSubSwitching       bool
	retiringDone           chan struct{}
	publicClient           *torrent.Client
	publicPeers            *peerTracker
	publicTrackers         *trackerStatusStore
	publicTrackerCompat    *trackerHTTPCompatBridge
	publicCompliance       clientComplianceSnapshot
	privateClient          *torrent.Client
	privatePeers           *peerTracker
	privateTrackers        *trackerStatusStore
	privateTrackerCompat   *trackerHTTPCompatBridge
	privateCompliance      clientComplianceSnapshot
	antiLeech              *antiLeechGuard
	antiLeechNursery       *conc.Nursery
	persistNursery         *conc.Nursery
	sessions               map[*Session]struct{}

	valid  bool
	closed atomic.Bool
}

func NewEngine(cfg Config) (*Engine, error) {
	norm, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	deferStart := norm.DeferSubscriberStart
	norm.DeferSubscriberStart = false

	guard, err := newAntiLeechGuardWithStore(norm.Clock, norm.AntiLeech, norm.AntiLeechBanStore != nil)
	if err != nil {
		return nil, err
	}
	eng := &Engine{
		cfg:                    norm,
		logger:                 newRedactedLogger(norm.Logger),
		onClientActivated:      norm.OnClientActivated,
		onIdle:                 norm.OnIdle,
		globalUploadLimiter:    newUploadRateLimiter(0),
		banStore:               norm.AntiLeechBanStore,
		activeClientCfg:        norm.clientRuntimeConfig(),
		trackerURLs:            slices.Clone(norm.TrackerSubscribeURLs),
		trackerRefreshInterval: norm.TrackerRefreshInterval,
		desiredTrackerUA:       norm.UserAgent,
		ruleSubURLs:            slices.Clone(norm.AntiLeech.RuleSubscribeURLs),
		ruleSubInterval:        norm.AntiLeech.RuleRefreshInterval,
		ruleSubUA:              norm.UserAgent,
		antiLeech:              guard,
		sessions:               make(map[*Session]struct{}),
		valid:                  true,
	}
	if len(norm.TrackerSubscribeURLs) > 0 {
		var (
			sub *trackerSubscriber
			err error
		)
		if deferStart {
			sub, err = newTrackerSubscriberPaused(norm, eng.logger, eng.applySubscribedTrackersToPublicSessions)
		} else {
			sub, err = newTrackerSubscriber(norm, eng.logger, eng.applySubscribedTrackersToPublicSessions)
		}
		if err != nil {
			return nil, err
		}
		eng.mu.Lock()
		eng.trackerSub = sub
		eng.mu.Unlock()
	}
	if err := eng.initAntiLeechPersistence(); err != nil {
		_ = eng.Close()
		return nil, err
	}
	if err := eng.initAntiLeechRuleSubscriber(deferStart); err != nil {
		_ = eng.Close()
		return nil, err
	}
	return eng, nil
}

func (e *Engine) IsValid() bool {
	return e != nil && e.valid && !e.closed.Load()
}

func (e *Engine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	e.dlLimitMu.Lock()
	e.globalDownloadLimiter = lim
	e.dlLimitMu.Unlock()
	return nil
}

func (e *Engine) currentGlobalDownloadLimiter() ports.RateLimiter {
	if e == nil {
		return nil
	}
	e.dlLimitMu.RLock()
	lim := e.globalDownloadLimiter
	e.dlLimitMu.RUnlock()
	return lim
}

func (e *Engine) SetGlobalUploadLimit(bps int64) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	if bps < 0 {
		return fmt.Errorf("%w: global upload limit must be >= 0, got %d", ports.ErrInvalidArgument, bps)
	}
	e.uploadLimitMu.Lock()
	setUploadRateLimiter(e.globalUploadLimiter, bps)
	e.uploadLimitMu.Unlock()
	return nil
}

func (e *Engine) Protocol() task.Protocol {
	return task.ProtocolBitTorrent
}

func (e *Engine) CanHandle(uri string) bool {
	const prefix = "magnet:"
	if len(uri) <= len(prefix) || strings.ContainsAny(uri, "\x00\r\n") {
		return false
	}
	return strings.EqualFold(uri[:len(prefix)], prefix)
}

func (e *Engine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	if ctx == nil || t == nil || cb == nil {
		return nil, fmt.Errorf("%w: ctx, task, and callbacks are required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.Protocol != task.ProtocolBitTorrent {
		return nil, fmt.Errorf("%w: expected protocol %s, got %s", ports.ErrInvalidArgument, task.ProtocolBitTorrent, t.Protocol)
	}
	if !t.TargetDir.IsValid() || t.TargetDir.Flavor() != e.cfg.FS.LocalPathFlavor() {
		return nil, fmt.Errorf("%w: target directory is invalid or flavor mismatched", ports.ErrInvalidArgument)
	}
	if tmp, ok := t.TempDir.Get(); ok && (!tmp.IsValid() || tmp.Flavor() != e.cfg.FS.LocalPathFlavor()) {
		return nil, fmt.Errorf("%w: temp directory is invalid or flavor mismatched", ports.ErrInvalidArgument)
	}
	if len(t.MetaBlob) == 0 && !e.hasMagnetURI(t.URIs) {
		return nil, fmt.Errorf("%w: task has neither MetaBlob nor a valid magnet URI", ErrInvalidMagnet)
	}
	return newSession(ctx, e, t, opts, cb)
}

func (e *Engine) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultStopAnnounceCap)
	defer cancel()
	return e.CloseContext(ctx)
}

func (e *Engine) CloseContext(ctx context.Context) error {
	if e == nil || !e.valid {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.closed.Swap(true) {
		return nil
	}

	e.mu.Lock()
	sub := e.trackerSub
	e.trackerSub = nil
	ruleSub := e.ruleSub
	e.ruleSub = nil
	e.mu.Unlock()

	var errs []error
	if sub != nil {
		errs = append(errs, sub.Close())
	}
	if ruleSub != nil {
		errs = append(errs, ruleSub.Close())
	}

	e.mu.Lock()
	active := make([]*Session, 0, len(e.sessions))
	for s := range e.sessions {
		active = append(active, s)
	}
	e.mu.Unlock()

	if len(active) > 0 {
		stopErrs := make([]error, len(active))
		_ = conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
			for i, sess := range active {
				idx := i
				target := sess
				_ = n.Go(func(gCtx context.Context) error {
					stopErrs[idx] = target.Pause(gCtx)
					return nil
				})
			}
			return nil
		})
		errs = append(errs, stopErrs...)
	}

	e.mu.Lock()
	e.waitRetiringLocked()
	detached := e.detachClientsLocked()
	antiLeechNursery := e.antiLeechNursery
	e.antiLeechNursery = nil
	persistNursery := e.persistNursery
	e.persistNursery = nil
	e.pendingClientCfg = nil
	e.clientStale = false
	clear(e.sessions)
	var retireCh chan struct{}
	if detached.hasAny() {
		retireCh = e.beginRetireLocked()
	}
	e.mu.Unlock()

	if antiLeechNursery != nil {
		errs = append(errs, antiLeechNursery.Close())
	}
	if retireCh != nil {
		errs = append(errs, e.closeDetachedClients(retireCh, detached)...)
	}
	if persistNursery != nil {
		errs = append(errs, persistNursery.Close())
	}

	// Acquire configMu only after closing retiringDone so any in-flight UpdateConfig/Stop*Subscriber unblocks and finishes its Close() calls before CloseContext returns.
	e.configMu.Lock()
	defer e.configMu.Unlock()
	if err := e.closeRemainingRuleSub(); err != nil {
		errs = append(errs, err)
	}
	if err := e.finalizeAntiLeechPersistenceOnClose(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *Engine) checkUsable() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	return nil
}

func (e *Engine) hasMagnetURI(uris []string) bool {
	return slices.ContainsFunc(uris, e.CanHandle)
}

func (e *Engine) firstMagnetURI(uris []string) string {
	for _, u := range uris {
		if e.CanHandle(u) {
			return u
		}
	}
	return ""
}

func (e *Engine) registerSession(ctx context.Context, s *Session) error {
	promoted := false
	defer func() {
		if promoted {
			e.notifyClientActivated()
		}
	}()

	for {
		e.mu.Lock()
		if e.closed.Load() {
			e.mu.Unlock()
			return ErrEngineClosed
		}
		if e.retiringDone != nil {
			err := e.waitRetiringContextLocked(ctx)
			e.mu.Unlock()
			if err != nil {
				return err
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			e.mu.Unlock()
			return err
		}
		if e.clientStale && len(e.sessions) == 0 {
			ch, detached := e.promotePendingLocked()
			promoted = true
			if ch != nil {
				e.mu.Unlock()
				_ = e.closeDetachedClients(ch, detached)
				continue
			}
		}
		e.sessions[s] = struct{}{}
		e.mu.Unlock()
		return nil
	}
}

func (e *Engine) unregisterSession(s *Session) {
	ihHex, cl, isPrivate := s.trackerEvictionIdentity()

	e.mu.Lock()
	_, existed := e.sessions[s]
	if existed {
		delete(e.sessions, s)
	}
	becameIdle := existed && len(e.sessions) == 0
	onIdle := e.onIdle
	var (
		store     *trackerStatusStore
		remaining []*Session
	)
	if existed && ihHex != "" && cl != nil {
		if st := e.trackerStoreForLocked(cl, isPrivate); st != nil {
			if len(e.sessions) == 0 {
				st.DeleteInfoHash(ihHex)
			} else {
				store = st
				remaining = slices.Collect(maps.Keys(e.sessions))
			}
		}
	}
	e.mu.Unlock()

	e.evictTrackersAfterUnregister(ihHex, cl, store, remaining)
	if becameIdle && onIdle != nil && !e.closed.Load() {
		onIdle()
	}
}

func (e *Engine) activeUserAgent() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	ua := e.activeClientCfg.UserAgent
	e.mu.Unlock()
	return ua
}

func (e *Engine) subscribedTrackers() []string {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	sub := e.trackerSub
	e.mu.Unlock()
	if sub == nil {
		return nil
	}
	return sub.Trackers()
}

func (e *Engine) applySubscribedTrackersToPublicSessions(trackers []string) {
	if e == nil || e.closed.Load() || len(trackers) == 0 {
		return
	}
	e.mu.Lock()
	active := make([]*Session, 0, len(e.sessions))
	for s := range e.sessions {
		active = append(active, s)
	}
	e.mu.Unlock()
	for _, s := range active {
		s.applySubscribedTrackers(trackers)
	}
}

func (e *Engine) isPrivateClient(cl *torrent.Client) bool {
	if e == nil || cl == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.privateClient != nil && e.privateClient == cl
}

func (e *Engine) getClient(private bool) (*torrent.Client, *peerTracker, error) {
	if private {
		return e.getPrivateClient()
	}
	return e.getPublicClient()
}

func (e *Engine) getPublicClient() (*torrent.Client, *peerTracker, error) {
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return nil, nil, ErrEngineClosed
	}
	if e.publicClient != nil {
		cl, pt := e.publicClient, e.publicPeers
		e.mu.Unlock()
		return cl, pt, nil
	}
	pt := newPeerTracker()
	ts := &trackerStatusStore{clock: e.cfg.Clock}
	port := e.activeClientCfg.ListenPort
	if port > 0 && e.privateClient != nil {
		port = 0
	}
	cc, snap, trackerCompat := e.buildPublicClientConfig(pt, port)
	cc.Slogger = newTrackerObservingLogger(e.logger, ts)
	cl, err := torrent.NewClient(cc)
	if err != nil {
		e.mu.Unlock()
		trackerCompat.Close()
		return nil, nil, wrapRedactedErr(ErrInvalidConfig, "init public torrent client", err)
	}
	e.publicClient = cl
	e.publicPeers = pt
	e.publicTrackers = ts
	e.publicTrackerCompat = trackerCompat
	e.publicCompliance = snap
	if err := e.ensureAntiLeechWorkerLocked(false); err != nil {
		e.publicClient = nil
		e.publicPeers = nil
		e.publicTrackers = nil
		e.publicTrackerCompat = nil
		e.publicCompliance = clientComplianceSnapshot{}
		e.mu.Unlock()
		defer trackerCompat.Close()
		_ = cl.Close()
		return nil, nil, err
	}
	e.mu.Unlock()
	return cl, pt, nil
}

func (e *Engine) getPrivateClient() (*torrent.Client, *peerTracker, error) {
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return nil, nil, ErrEngineClosed
	}
	if e.privateClient != nil {
		cl, pt := e.privateClient, e.privatePeers
		e.mu.Unlock()
		return cl, pt, nil
	}
	pt := newPeerTracker()
	ts := &trackerStatusStore{clock: e.cfg.Clock}
	port := e.activeClientCfg.ListenPort
	if port > 0 && e.publicClient != nil {
		port = 0
	}
	cc, snap, trackerCompat := e.buildPrivateClientConfig(pt, port)
	cc.Slogger = newTrackerObservingLogger(e.logger, ts)
	cl, err := torrent.NewClient(cc)
	if err != nil {
		e.mu.Unlock()
		trackerCompat.Close()
		return nil, nil, wrapRedactedErr(ErrInvalidConfig, "init private torrent client", err)
	}
	e.privateClient = cl
	e.privatePeers = pt
	e.privateTrackers = ts
	e.privateTrackerCompat = trackerCompat
	e.privateCompliance = snap
	e.mu.Unlock()
	return cl, pt, nil
}

func (e *Engine) buildPublicClientConfig(pt *peerTracker, listenPort int) (*torrent.ClientConfig, clientComplianceSnapshot, *trackerHTTPCompatBridge) {
	cc := torrent.NewDefaultClientConfig()
	cc.DefaultStorage = disabledStorageClient{}
	cc.Slogger = e.logger
	cc.ListenPort = listenPort
	if e.cfg.ListenHost != "" {
		host := e.cfg.ListenHost
		cc.ListenHost = func(string) string { return host }
	}
	active := e.activeClientCfg
	cc.NoDHT = !active.EnableDHT
	cc.DisablePEX = !active.EnablePEX
	cc.NoDefaultPortForwarding = active.NoDefaultPortForwarding
	cc.UpnpID = active.UserAgent
	cc.DisableTrackers = false
	trackerCompat := newTrackerHTTPCompatBridge(false)
	cc.HttpRequestDirector = trackerCompat.DirectRequest
	cc.HTTPProxy = trackerCompat.Proxy
	cc.TrackerDialContext = trackerCompat.DialContext
	cc.DisableWebseeds = false
	cc.DisableWebtorrent = true
	cc.NoUpload = false
	cc.Seed = true
	cc.MaxAllocPeerRequestDataPerConn = maxUploadPeerRequestBytes
	cc.UploadRateLimiter = e.globalUploadLimiter
	cc.DisableIPv6 = active.DisableIPv6
	cc.DisableUTP = e.cfg.DisableUTP
	cc.Bep20 = active.PeerIDPrefix
	cc.PeerID = generatePeerID(active.PeerIDPrefix)
	cc.HTTPUserAgent = active.UserAgent
	cc.ExtendedHandshakeClientVersion = active.UserAgent
	cc.IPBlocklist = e.antiLeech
	cc.DisableAggressiveUpload = active.DisableAggressiveUpload
	cc.Callbacks = pt.callbacksWithAntiLeech(e.antiLeech)
	if active.EnableLPD {
		cc.LocalServiceDiscovery = &torrent.LocalServiceDiscoveryConfig{
			Ip6: !active.DisableIPv6,
		}
	}
	if cc.NoDHT {
		cc.Extensions = pp.NewPeerExtensionBytes(pp.ExtensionBitLtep, pp.ExtensionBitFast)
	}
	return cc, clientComplianceSnapshot{
		noDHT:                   cc.NoDHT,
		disablePEX:              cc.DisablePEX,
		noDefaultPortForwarding: cc.NoDefaultPortForwarding,
		enableLPD:               cc.LocalServiceDiscovery != nil,
		disableTrackers:         cc.DisableTrackers,
		disableWebseeds:         cc.DisableWebseeds,
		noUpload:                cc.NoUpload,
		peerIDPrefix:            cc.Bep20,
		userAgent:               cc.HTTPUserAgent,
		dhtExtensionAdvertised:  cc.Extensions.GetBit(pp.ExtensionBitDht),
		disableAggressiveUpload: cc.DisableAggressiveUpload,
	}, trackerCompat
}

func (e *Engine) buildPrivateClientConfig(pt *peerTracker, listenPort int) (*torrent.ClientConfig, clientComplianceSnapshot, *trackerHTTPCompatBridge) {
	cc := torrent.NewDefaultClientConfig()
	cc.DefaultStorage = disabledStorageClient{}
	cc.Slogger = e.logger
	cc.ListenPort = listenPort
	if e.cfg.ListenHost != "" {
		host := e.cfg.ListenHost
		cc.ListenHost = func(string) string { return host }
	}
	cc.NoDHT = true
	cc.DisablePEX = true
	cc.NoDefaultPortForwarding = true
	cc.UpnpID = ""
	cc.LocalServiceDiscovery = nil
	cc.DisableWebtorrent = true
	cc.DisableTrackers = false
	trackerCompat := newTrackerHTTPCompatBridge(false)
	cc.HttpRequestDirector = trackerCompat.DirectRequest
	cc.HTTPProxy = trackerCompat.Proxy
	cc.TrackerDialContext = trackerCompat.DialContext
	cc.DisableWebseeds = false
	cc.NoUpload = false
	cc.Seed = true
	cc.MaxAllocPeerRequestDataPerConn = maxUploadPeerRequestBytes
	cc.UploadRateLimiter = e.globalUploadLimiter
	cc.Extensions = pp.NewPeerExtensionBytes(pp.ExtensionBitLtep, pp.ExtensionBitFast)
	active := e.activeClientCfg
	cc.DisableIPv6 = active.DisableIPv6
	cc.DisableUTP = e.cfg.DisableUTP
	cc.Bep20 = active.PeerIDPrefix
	cc.PeerID = generatePeerID(active.PeerIDPrefix)
	cc.HTTPUserAgent = active.UserAgent
	cc.ExtendedHandshakeClientVersion = active.UserAgent
	cc.IPBlocklist = nil
	cc.DisableAggressiveUpload = false
	cc.Callbacks = pt.callbacks()
	return cc, clientComplianceSnapshot{
		noDHT:                   cc.NoDHT,
		disablePEX:              cc.DisablePEX,
		noDefaultPortForwarding: cc.NoDefaultPortForwarding,
		enableLPD:               cc.LocalServiceDiscovery != nil,
		disableTrackers:         cc.DisableTrackers,
		disableWebseeds:         cc.DisableWebseeds,
		noUpload:                cc.NoUpload,
		peerIDPrefix:            cc.Bep20,
		userAgent:               cc.HTTPUserAgent,
		dhtExtensionAdvertised:  cc.Extensions.GetBit(pp.ExtensionBitDht),
		disableAggressiveUpload: false,
	}, trackerCompat
}

const peerIDAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// generatePeerID builds a 20-byte BitTorrent peer_id starting with prefix and padded with uniform printable ASCII [0-9A-Za-z] bytes so tracker announces stay ASCII-clean and announce keys remain non-negative.
func generatePeerID(prefix string) string {
	var out [maxPeerIDPrefixBytes]byte
	n := copy(out[:], prefix)
	if n >= maxPeerIDPrefixBytes {
		return string(out[:])
	}
	const maxUnbiased = 256 - (256 % len(peerIDAlphabet))
	var buf [32]byte
	for n < maxPeerIDPrefixBytes {
		if _, err := rand.Read(buf[:]); err != nil {
			for n < maxPeerIDPrefixBytes {
				out[n] = peerIDAlphabet[n%len(peerIDAlphabet)]
				n++
			}
			break
		}
		for _, b := range buf {
			if int(b) >= maxUnbiased {
				continue
			}
			out[n] = peerIDAlphabet[int(b)%len(peerIDAlphabet)]
			n++
			if n >= maxPeerIDPrefixBytes {
				break
			}
		}
	}
	return string(out[:])
}
