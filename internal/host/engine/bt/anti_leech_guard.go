package bt

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/iplist"
	pp "github.com/anacrolix/torrent/peer_protocol"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

var _ iplist.Ranger = (*antiLeechGuard)(nil)

const (
	defaultMaxBanEntries          = 10_000
	defaultMaxProgressEntries     = 20_000
	defaultProgressTrackerTTL     = 24 * time.Hour
	defaultAntiLeechSweepInterval = 5 * time.Second
	antiLeechCloseQueueSize       = 256
	antiLeechLogQueueSize         = 256
	maxStoredClientNameBytes      = 1024
	maxDisplayTextBytes           = 128
)

//kakera:opaque
//kakera:failclosed
type antiLeechGuard struct {
	valid              bool
	clock              ports.Clock
	hasBanStore        bool
	maxBanEntries      int
	maxProgressEntries int
	progressTTL        time.Duration

	closeCh         chan *torrent.PeerConn
	sweepCh         chan struct{}
	needSweep       atomic.Bool
	logCh           chan antiLeechLogEvent
	persistCh       chan struct{}
	lastFlushFailed atomic.Bool

	mu                      sync.Mutex // strict leaf lock; torrent callbacks/Lookup run under Client._mu, so never call torrent methods or I/O while held
	enabled                 bool
	cfg                     AntiLeechConfig
	rules                   *compiledAntiLeechRules
	subscribedRules         *compiledSubscribedRules
	bans                    map[netip.Prefix]AntiLeechBanEntry
	dirtyClear              bool
	dirtyPurgeExpired       bool
	dirtyPrefixes           map[netip.Prefix]struct{}
	conns                   map[*torrent.PeerConn]*connAntiLeechState
	progress                map[progressKey]progressEntry
	stalls                  map[[20]byte]*torrentStallState
	blockedConnectionsTotal uint64
	stallPausesTotal        uint64
	bansPeerID              uint64
	bansClientName          uint64
	bansProgressRewind      uint64
	bansProgressStall       uint64
	bansExcessiveUpload     uint64
	bansManual              uint64
	observedPeerID          uint64
	observedClientName      uint64
	observedProgressRewind  uint64
	observedProgressStall   uint64
	observedExcessiveUpload uint64
	observedStallPause      uint64
	persistErrorsTotal      uint64
	ruleRefreshesOK         uint64
	ruleRefreshesError      uint64
}

func newAntiLeechGuard(clock ports.Clock, cfg AntiLeechConfig) (*antiLeechGuard, error) {
	return newAntiLeechGuardWithLimitsAndStore(clock, cfg, defaultMaxBanEntries, defaultMaxProgressEntries, defaultProgressTrackerTTL, false)
}

func newAntiLeechGuardWithStore(clock ports.Clock, cfg AntiLeechConfig, hasBanStore bool) (*antiLeechGuard, error) {
	return newAntiLeechGuardWithLimitsAndStore(clock, cfg, defaultMaxBanEntries, defaultMaxProgressEntries, defaultProgressTrackerTTL, hasBanStore)
}

func newAntiLeechGuardWithLimits(clock ports.Clock, cfg AntiLeechConfig, maxBans, maxProgress int, progressTTL time.Duration) (*antiLeechGuard, error) {
	return newAntiLeechGuardWithLimitsAndStore(clock, cfg, maxBans, maxProgress, progressTTL, false)
}

func newAntiLeechGuardWithLimitsAndStore(clock ports.Clock, cfg AntiLeechConfig, maxBans, maxProgress int, progressTTL time.Duration, hasBanStore bool) (*antiLeechGuard, error) {
	if clock == nil {
		return nil, fmt.Errorf("%w: %w: anti_leech clock is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	norm, rules, err := validateAndNormalizeAntiLeechConfig(cfg)
	if err != nil {
		return nil, err
	}
	if maxBans <= 0 {
		maxBans = defaultMaxBanEntries
	}
	if maxProgress <= 0 {
		maxProgress = defaultMaxProgressEntries
	}
	if progressTTL <= 0 {
		progressTTL = defaultProgressTrackerTTL
	}
	return &antiLeechGuard{
		valid:              true,
		clock:              clock,
		hasBanStore:        hasBanStore,
		maxBanEntries:      maxBans,
		maxProgressEntries: maxProgress,
		progressTTL:        progressTTL,
		closeCh:            make(chan *torrent.PeerConn, antiLeechCloseQueueSize),
		sweepCh:            make(chan struct{}, 1),
		logCh:              make(chan antiLeechLogEvent, antiLeechLogQueueSize),
		persistCh:          make(chan struct{}, 1),
		enabled:            norm.Enabled,
		cfg:                norm,
		rules:              rules,
		bans:               make(map[netip.Prefix]AntiLeechBanEntry),
		conns:              make(map[*torrent.PeerConn]*connAntiLeechState),
		progress:           make(map[progressKey]progressEntry),
		stalls:             make(map[[20]byte]*torrentStallState),
	}, nil
}

func (g *antiLeechGuard) IsValid() bool {
	return g != nil && g.valid && g.clock != nil
}

func (g *antiLeechGuard) isEnabled() bool {
	if !g.IsValid() {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.enabled
}

func (g *antiLeechGuard) signalSweep() {
	if !g.IsValid() {
		return
	}
	select {
	case g.sweepCh <- struct{}{}:
	default:
	}
}

func (g *antiLeechGuard) enqueueClose(pc *torrent.PeerConn) {
	if !g.IsValid() || pc == nil {
		return
	}
	select {
	case g.closeCh <- pc:
	default:
		g.needSweep.Store(true)
		g.signalSweep()
	}
}

func (g *antiLeechGuard) emitLog(ev antiLeechLogEvent) {
	select {
	case g.logCh <- ev:
	default:
	}
}

func (g *antiLeechGuard) Lookup(ip net.IP) (iplist.Range, bool) {
	if !g.IsValid() {
		return iplist.Range{}, false
	}
	addr, ok := normalizeAddr(ip)
	if !ok {
		return iplist.Range{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled || g.rules.isAddrExempt(addr, g.cfg.IgnorePrivateIPs) {
		return iplist.Range{}, false
	}
	if g.rules.matchesBlockedAddr(addr) {
		g.blockedConnectionsTotal++
		return singleIPRange(addr, "blocked_cidr"), true
	}
	if g.subscribedRules.matchesBlockedAddr(addr) {
		g.blockedConnectionsTotal++
		return singleIPRange(addr, "subscribed_cidr"), true
	}
	pfx := banPrefix(addr)
	entry, found := g.bans[pfx]
	if !found {
		return iplist.Range{}, false
	}
	if !g.clock.Now().Before(entry.ExpiresAt) {
		delete(g.bans, pfx)
		g.markDirtyPurgeExpiredLocked()
		g.signalPersist()
		return iplist.Range{}, false
	}
	g.blockedConnectionsTotal++
	return singleIPRange(addr, string(entry.Reason)), true
}

func singleIPRange(addr netip.Addr, desc string) iplist.Range {
	ipCopy := addr.AsSlice()
	return iplist.Range{First: ipCopy, Last: ipCopy, Description: desc}
}

func (g *antiLeechGuard) NumRanges() int {
	if !g.IsValid() {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return 0
	}
	subCIDRs, _, _ := g.subscribedRules.counts()
	return len(g.rules.blockedCIDRs) + subCIDRs + len(g.bans)
}

func (g *antiLeechGuard) applyConfig(norm AntiLeechConfig, rules *compiledAntiLeechRules) (AntiLeechConfig, bool) {
	if !g.IsValid() {
		return AntiLeechConfig{}, false
	}
	if rules == nil {
		rules = &compiledAntiLeechRules{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	prev := g.cfg
	wasEnabled := g.enabled
	g.cfg = norm
	g.rules = rules
	g.enabled = norm.Enabled
	if !norm.Enabled {
		g.subscribedRules = nil
		if wasEnabled {
			clear(g.bans)
			clear(g.progress)
			clear(g.stalls)
			for _, st := range g.conns {
				st.observedReasons = 0
			}
		}
		return prev, false
	}
	g.purgeExpiredBansLocked(g.clock.Now())
	for pfx := range g.bans {
		if isBanPrefixExempt(pfx, norm.IgnorePrivateIPs, rules) {
			delete(g.bans, pfx)
			g.markDirtyPrefixLocked(pfx)
		}
	}
	if !wasEnabled || prev.Mode != norm.Mode || !prev.Equal(norm) {
		g.signalSweep()
		return prev, true
	}
	return prev, false
}

func (g *antiLeechGuard) manualBan(req ManualBanRequest) (AntiLeechBanEntry, error) {
	if !g.IsValid() {
		return AntiLeechBanEntry{}, ErrInvalidEngine
	}
	if !g.isEnabled() {
		return AntiLeechBanEntry{}, ErrIllegalState
	}
	pfx, inputAddr, isSingleHost, err := parseManualBanPrefix(req.Prefix)
	if err != nil {
		return AntiLeechBanEntry{}, err
	}
	if req.TTL != 0 && (req.TTL < minAntiLeechBanTTL || req.TTL > maxAntiLeechBanTTL) {
		return AntiLeechBanEntry{}, fmt.Errorf("%w: %w: manual ban TTL %s out of range [%s, %s]", ErrInvalidConfig, ports.ErrInvalidArgument, req.TTL, minAntiLeechBanTTL, maxAntiLeechBanTTL)
	}
	rule, err := validateManualBanReason(req.Reason)
	if err != nil {
		return AntiLeechBanEntry{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return AntiLeechBanEntry{}, ErrIllegalState
	}
	if g.cfg.IgnorePrivateIPs && (isPrivateOrLocal(inputAddr) || isPrivateOrLocal(pfx.Addr())) {
		return AntiLeechBanEntry{}, fmt.Errorf("%w: %w: target IP/prefix is exempted by ignore_private_ips", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if (isSingleHost && g.rules.matchesAllowedAddr(inputAddr)) || (!isSingleHost && g.rules.prefixCoveredByAllowed(pfx)) {
		return AntiLeechBanEntry{}, fmt.Errorf("%w: %w: target IP/prefix is exempted by allowed_cidrs", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = g.cfg.BanTTL
	}
	now := g.clock.Now()
	entry := AntiLeechBanEntry{Prefix: pfx.String(), Source: BanSourceManual, Reason: BanReasonManual, Rule: rule, BannedAt: now, ExpiresAt: now.Add(ttl)}
	g.insertBanLocked(pfx, entry, now)
	g.bansManual++
	g.signalSweep()
	return entry, nil
}

func (g *antiLeechGuard) unban(raw string) (bool, error) {
	if !g.IsValid() {
		return false, ErrInvalidEngine
	}
	pfx, _, _, err := parseManualBanPrefix(raw)
	if err != nil {
		return false, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return false, nil
	}
	entry, ok := g.bans[pfx]
	if !ok {
		return false, nil
	}
	delete(g.bans, pfx)
	g.markDirtyPrefixLocked(pfx)
	return g.clock.Now().Before(entry.ExpiresAt), nil
}

func (g *antiLeechGuard) clearBans() int {
	if !g.IsValid() {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return 0
	}
	g.purgeExpiredBansWithoutDirtyLocked(g.clock.Now())
	n := len(g.bans)
	clear(g.bans)
	g.markDirtyClearLocked()
	return n
}

func (g *antiLeechGuard) bansSnapshot() AntiLeechBanSnapshot {
	if !g.IsValid() {
		return AntiLeechBanSnapshot{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.purgeExpiredBansLocked(g.clock.Now())
	staticCount, subCIDRs, subPeerIDs, subClients := 0, 0, 0, 0
	if g.enabled {
		staticCount = len(g.rules.blockedCIDRs)
		subCIDRs, subPeerIDs, subClients = g.subscribedRules.counts()
	}
	entries := make([]AntiLeechBanEntry, 0, len(g.bans))
	for _, entry := range g.bans {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b AntiLeechBanEntry) int {
		if c := b.BannedAt.Compare(a.BannedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Prefix, b.Prefix)
	})
	return AntiLeechBanSnapshot{
		Enabled: g.enabled, Mode: g.cfg.Mode, StaticBlockedCount: staticCount,
		SubscribedCIDRCount: subCIDRs, SubscribedPeerIDCount: subPeerIDs, SubscribedClientNameCount: subClients,
		StallPausedCount: countPausedStallsLocked(g.stalls), Bans: entries,
	}
}

func (g *antiLeechGuard) metricsSnapshot() AntiLeechMetrics {
	if !g.IsValid() {
		return AntiLeechMetrics{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now()
	g.purgeExpiredBansLocked(now)
	g.purgeExpiredProgressLocked(now)
	staticCount, subCIDRs, subPeerIDs, subClients := 0, 0, 0, 0
	if g.enabled {
		staticCount = len(g.rules.blockedCIDRs)
		subCIDRs, subPeerIDs, subClients = g.subscribedRules.counts()
	}
	return AntiLeechMetrics{
		ActiveBans: len(g.bans), StaticBlockedCIDRs: staticCount, SubscribedCIDRs: subCIDRs, SubscribedPatterns: subPeerIDs + subClients,
		TrackedPeers: len(g.progress), StallPausedTorrents: countPausedStallsLocked(g.stalls),
		BlockedConnectionsTotal: g.blockedConnectionsTotal, StallPausesTotal: g.stallPausesTotal,
		BansPeerID: g.bansPeerID, BansClientName: g.bansClientName, BansProgressRewind: g.bansProgressRewind,
		BansProgressStall: g.bansProgressStall, BansExcessiveUpload: g.bansExcessiveUpload, BansManual: g.bansManual,
		ObservedPeerID: g.observedPeerID, ObservedClientName: g.observedClientName, ObservedProgressRewind: g.observedProgressRewind,
		ObservedProgressStall: g.observedProgressStall, ObservedExcessiveUpload: g.observedExcessiveUpload, ObservedStallPause: g.observedStallPause,
		PersistErrorsTotal: g.persistErrorsTotal, RuleRefreshesOK: g.ruleRefreshesOK, RuleRefreshesError: g.ruleRefreshesError,
	}
}

func (g *antiLeechGuard) onPeerAdded(pc *torrent.PeerConn) {
	if !g.IsValid() || pc == nil {
		return
	}
	addr, err := peerAddrFromRemote(pc.RemoteAddr)
	if err != nil {
		return
	}
	ih, hasIH := resolvedTorrentInfoHashBytes(pc.Torrent())
	g.mu.Lock()
	now := g.clock.Now()
	st := &connAntiLeechState{addr: addr, prefix: banPrefix(addr), peerID: pc.PeerID, infoHash: ih, hasInfoHash: hasIH, connectedAt: now}
	g.conns[pc] = st
	shouldClose := g.enabled && g.evaluateConnLocked(st, now)
	g.mu.Unlock()
	if shouldClose {
		g.enqueueClose(pc)
	}
}

func (g *antiLeechGuard) onReadExtendedHandshake(pc *torrent.PeerConn, msg *pp.ExtendedHandshakeMessage) {
	if !g.IsValid() || pc == nil || msg == nil {
		return
	}
	name := msg.V
	if len(name) > maxStoredClientNameBytes {
		name = strings.Clone(name[:maxStoredClientNameBytes])
	}
	g.mu.Lock()
	st, ok := g.conns[pc]
	if !ok {
		g.mu.Unlock()
		return
	}
	st.clientName = name
	shouldClose := g.enabled && g.evaluateConnLocked(st, g.clock.Now())
	g.mu.Unlock()
	if shouldClose {
		g.enqueueClose(pc)
	}
}

func (g *antiLeechGuard) onReadMessage(pc *torrent.PeerConn, msg *pp.Message) {
	if !g.IsValid() || pc == nil || msg == nil {
		return
	}
	switch msg.Type {
	case pp.Bitfield, pp.HaveAll, pp.HaveNone, pp.Have:
	default:
		return
	}
	g.mu.Lock()
	if st, ok := g.conns[pc]; ok {
		st.seenBitfield = true
	}
	g.mu.Unlock()
}

func (g *antiLeechGuard) onPeerClosed(pc *torrent.PeerConn) {
	if !g.IsValid() || pc == nil {
		return
	}
	g.mu.Lock()
	delete(g.conns, pc)
	g.mu.Unlock()
}

func (g *antiLeechGuard) sweepConnections() []*torrent.PeerConn {
	if !g.IsValid() {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now()
	g.purgeExpiredBansLocked(now)
	g.purgeExpiredProgressLocked(now)
	if !g.enabled {
		return nil
	}
	var toClose []*torrent.PeerConn
	for pc, st := range g.conns {
		if g.evaluateConnLocked(st, now) {
			toClose = append(toClose, pc)
		}
	}
	return toClose
}

func (g *antiLeechGuard) evaluateConnLocked(st *connAntiLeechState, now time.Time) bool {
	if g.rules.isAddrExempt(st.addr, g.cfg.IgnorePrivateIPs) {
		return false
	}
	if g.rules.matchesBlockedAddr(st.addr) || g.subscribedRules.matchesBlockedAddr(st.addr) || g.hasActiveBanLocked(st.prefix, now) {
		return true
	}
	if !g.rules.matchesAllowedPeerID(st.peerID) {
		if matched, rule := g.matchBlockedPeerIDLocked(st.peerID); matched {
			if g.recordDetectionLocked(st, BanReasonPeerID, rule, 0, now) {
				return true
			}
		}
	}
	if !g.rules.matchesAllowedClientName(st.clientName) {
		if matched, rule := g.matchBlockedClientNameLocked(st.clientName); matched {
			if g.recordDetectionLocked(st, BanReasonClientName, rule, 0, now) {
				return true
			}
		}
	}
	return false
}

func (g *antiLeechGuard) sweepPublicClient(pub *torrent.Client, includeProgress bool) {
	if !g.IsValid() {
		return
	}
	toClose := g.sweepConnections()
	if includeProgress && pub != nil && g.isEnabled() {
		toClose = g.collectProgressCloses(pub, toClose)
	}
	if len(toClose) == 0 {
		return
	}
	seen := make(map[*torrent.PeerConn]struct{}, len(toClose))
	for _, pc := range toClose {
		if pc == nil {
			continue
		}
		if _, dup := seen[pc]; dup {
			continue
		}
		seen[pc] = struct{}{}
		_ = pc.Close()
	}
}

func (g *antiLeechGuard) collectProgressCloses(pub *torrent.Client, toClose []*torrent.PeerConn) []*torrent.PeerConn {
	for _, tor := range pub.Torrents() {
		if tor == nil {
			continue
		}
		info := tor.Info()
		if info == nil {
			continue
		}
		ih, ok := resolvedTorrentInfoHashBytes(tor)
		if !ok {
			continue
		}
		numPieces := tor.NumPieces()
		if numPieces <= 0 {
			continue
		}
		totalLen := info.TotalLength()
		pieceLen := info.PieceLength
		for _, pc := range tor.PeerConns() {
			if pc == nil {
				continue
			}
			st := pc.Stats()
			sample := peerProgressSample{
				pc:               pc,
				infoHash:         ih,
				numPieces:        numPieces,
				totalLen:         totalLen,
				pieceLen:         pieceLen,
				remotePieceCount: int64(st.RemotePieceCount),
				bytesWritten:     st.BytesWrittenData.Int64(),
				bytesRead:        st.BytesReadData.Int64(),
			}
			if g.evaluatePeerProgressSample(sample) {
				toClose = append(toClose, pc)
			}
		}
	}
	return toClose
}

func logAntiLeechEvent(logger *slog.Logger, ev antiLeechLogEvent) {
	if logger == nil {
		return
	}
	logger.Info(
		"bt anti-leech event",
		"prefix", ev.prefix,
		"reason", string(ev.reason),
		"rule", ev.rule,
		"mode", ev.mode.String(),
		"peer_id", ev.peerID,
		"client_name", ev.clientName,
		"info_hash", ev.infoHash,
		"ttl", ev.ttl.String(),
	)
}

func (e *Engine) currentPublicClient() *torrent.Client {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() {
		return nil
	}
	return e.publicClient
}

func (e *Engine) ensureAntiLeechWorkerLocked(forceIfEnabled bool) error {
	if e.closed.Load() || e.antiLeechNursery != nil || e.publicClient == nil {
		return nil
	}
	if !forceIfEnabled && !e.antiLeech.isEnabled() {
		return nil
	}
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		return err
	}
	if err := n.Go(e.runAntiLeechWorker); err != nil {
		_ = n.Close()
		return err
	}
	e.antiLeechNursery = n
	return nil
}

func (e *Engine) runAntiLeechWorker(ctx context.Context) error {
	g := e.antiLeech
	timer := e.cfg.Clock.NewTimer(defaultAntiLeechSweepInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			e.drainAntiLeechLogs()
			return nil
		case pc := <-g.closeCh:
			if pc != nil {
				_ = pc.Close()
			}
		case ev := <-g.logCh:
			logAntiLeechEvent(e.logger, ev)
		case <-g.sweepCh:
			g.needSweep.Swap(false)
			g.sweepPublicClient(e.currentPublicClient(), false)
			if g.needSweep.Load() {
				g.signalSweep()
			}
		case <-timer.C():
			g.needSweep.Swap(false)
			g.sweepPublicClient(e.currentPublicClient(), true)
			if g.needSweep.Load() {
				g.signalSweep()
			}
			timer.Reset(defaultAntiLeechSweepInterval)
		}
	}
}

func (e *Engine) drainAntiLeechLogs() {
	for {
		select {
		case ev := <-e.antiLeech.logCh:
			logAntiLeechEvent(e.logger, ev)
		default:
			return
		}
	}
}

func (e *Engine) AntiLeechBans() AntiLeechBanSnapshot {
	if !e.IsValid() || !e.antiLeech.IsValid() {
		return AntiLeechBanSnapshot{}
	}
	snap := e.antiLeech.bansSnapshot()
	if snap.Enabled {
		snap.RuleSubscriptions = e.antiLeechRuleSubStatus()
	}
	return snap
}

func (e *Engine) ManualBanPeer(req ManualBanRequest) (AntiLeechBanEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultAntiLeechPersistTimeout)
	defer cancel()
	return e.ManualBanPeerContext(ctx, req)
}

func (e *Engine) UnbanPeer(raw string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultAntiLeechPersistTimeout)
	defer cancel()
	return e.UnbanPeerContext(ctx, raw)
}

func (e *Engine) ClearAntiLeechBans() int {
	ctx, cancel := context.WithTimeout(context.Background(), defaultAntiLeechPersistTimeout)
	defer cancel()
	return e.ClearAntiLeechBansContext(ctx)
}

func (e *Engine) AntiLeechMetrics() AntiLeechMetrics {
	if !e.IsValid() || !e.antiLeech.IsValid() {
		return AntiLeechMetrics{}
	}
	return e.antiLeech.metricsSnapshot()
}

func (e *Engine) evaluateDownloadStall(infoHash [20]byte, readUseful, sentBytes int64) bool {
	if !e.IsValid() || !e.antiLeech.IsValid() {
		return false
	}
	wantPause, ev := e.antiLeech.evaluateDownloadStall(infoHash, readUseful, sentBytes)
	if ev != nil {
		logAntiLeechEvent(e.logger, *ev)
	}
	return wantPause
}

func (e *Engine) forgetTorrentStall(infoHash [20]byte) {
	if e == nil || !e.antiLeech.IsValid() {
		return
	}
	e.antiLeech.forgetTorrentStall(infoHash)
}
