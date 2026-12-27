package bt

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"net/netip"
	"time"

	"github.com/anacrolix/torrent"
)

const (
	defaultBitfieldGrace = 5 * time.Second

	obsBitPeerID uint8 = 1 << iota
	obsBitClientName
	obsBitProgressRewind
	obsBitProgressStall
	obsBitExcessiveUpload
)

type progressKey struct {
	prefix   netip.Prefix
	infoHash [20]byte
}

type progressEntry struct {
	totalUploaded   int64
	initialProgress float64
	hasInitial      bool
	maxProgress     float64
	lastSeen        time.Time
}

type connAntiLeechState struct {
	addr             netip.Addr
	prefix           netip.Prefix
	peerID           [20]byte
	clientName       string
	infoHash         [20]byte
	hasInfoHash      bool
	seenBitfield     bool
	connectedAt      time.Time
	lastBytesWritten int64
	observedReasons  uint8
}

type torrentStallState struct {
	lastReadUseful        int64
	lastSent              int64
	lastProgressAt        time.Time
	uploadedSinceProgress int64
	uploadPaused          bool
	observedStall         bool
}

type peerProgressSample struct {
	pc               *torrent.PeerConn
	infoHash         [20]byte
	numPieces        int
	totalLen         int64
	pieceLen         int64
	remotePieceCount int64
	bytesWritten     int64
	bytesRead        int64
}

type antiLeechLogEvent struct {
	prefix     string
	reason     BanReason
	rule       string
	mode       AntiLeechMode
	peerID     string
	clientName string
	infoHash   string
	ttl        time.Duration
}

func (g *antiLeechGuard) evaluatePeerProgressSample(sample peerProgressSample) bool {
	if !g.IsValid() || sample.pc == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled || !g.cfg.ProgressCheatEnabled {
		return false
	}
	st, ok := g.conns[sample.pc]
	if !ok {
		return false
	}
	st.infoHash = sample.infoHash
	st.hasInfoHash = true
	if g.rules.isAddrExempt(st.addr, g.cfg.IgnorePrivateIPs) {
		return false
	}
	now := g.clock.Now()
	if g.rules.matchesBlockedAddr(st.addr) || g.subscribedRules.matchesBlockedAddr(st.addr) || g.hasActiveBanLocked(st.prefix, now) {
		return true
	}
	if sample.numPieces <= 0 || sample.pieceLen <= 0 || sample.totalLen <= 0 {
		return false
	}
	twoPieceLen, overflow := safeDoubleInt64(sample.pieceLen)
	if overflow || sample.totalLen < max(g.cfg.MinTorrentSize, twoPieceLen) {
		return false
	}
	if !st.seenBitfield && sample.bytesWritten == 0 && sample.bytesRead == 0 && now.Sub(st.connectedAt) < defaultBitfieldGrace {
		return false
	}

	key := progressKey{prefix: st.prefix, infoHash: sample.infoHash}
	entry, exists := g.progress[key]
	if exists && now.Sub(entry.lastSeen) >= g.progressTTL {
		delete(g.progress, key)
		entry = progressEntry{}
	}
	delta := max(sample.bytesWritten-st.lastBytesWritten, 0)
	entry.totalUploaded = saturatingAddInt64(entry.totalUploaded, delta)
	st.lastBytesWritten = sample.bytesWritten
	entry.lastSeen = now

	curProgress := clampFloat64(float64(sample.remotePieceCount)/float64(sample.numPieces), 0, 1)
	if !entry.hasInitial {
		entry.initialProgress = curProgress
		entry.maxProgress = curProgress
		entry.hasInitial = true
	}
	reason, rule := detectProgressCheat(g.cfg, entry, curProgress, sample.totalLen, twoPieceLen)
	if curProgress > entry.maxProgress {
		entry.maxProgress = curProgress
	}
	g.putProgressLocked(key, entry, now)
	if reason != "" {
		return g.recordDetectionLocked(st, reason, rule, entry.totalUploaded, now)
	}
	return false
}

func detectProgressCheat(cfg AntiLeechConfig, entry progressEntry, curProgress float64, totalLen, twoPieceLen int64) (BanReason, string) {
	if entry.totalUploaded > 0 && entry.hasInitial && curProgress < entry.maxProgress-cfg.MaxRewindDiff {
		return BanReasonProgressRewind, "progress_rewind"
	}
	effectiveMinUpload := max(cfg.MinUploadBytes, twoPieceLen)
	if entry.totalUploaded < effectiveMinUpload {
		return "", ""
	}
	gainFloat := max(0, curProgress-entry.initialProgress) * float64(totalLen)
	var unreportedBytes int64
	if gainFloat < float64(entry.totalUploaded) {
		unreportedBytes = entry.totalUploaded - int64(gainFloat)
	}
	ratioBudgetBytes := int64(min(cfg.MaxProgressDiff*float64(totalLen), float64(cfg.MaxUnreportedBytes)))
	allowedUnreported := max(ratioBudgetBytes, twoPieceLen)
	if unreportedBytes > allowedUnreported {
		return BanReasonProgressStall, "progress_stall"
	}
	if float64(entry.totalUploaded) > float64(totalLen)*cfg.MaxUploadRatio {
		return BanReasonExcessiveUpload, "excessive_upload"
	}
	return "", ""
}

func (g *antiLeechGuard) evaluateDownloadStall(infoHash [20]byte, readUseful, sentBytes int64) (bool, *antiLeechLogEvent) {
	if !g.IsValid() {
		return false, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st, exists := g.stalls[infoHash]
	if !g.enabled || !g.cfg.StallUploadPauseEnabled {
		if exists {
			st.uploadPaused = false
			st.observedStall = false
		}
		return false, nil
	}
	now := g.clock.Now()
	if !exists {
		g.stalls[infoHash] = &torrentStallState{lastReadUseful: readUseful, lastSent: sentBytes, lastProgressAt: now}
		return false, nil
	}
	if readUseful > st.lastReadUseful {
		st.lastReadUseful = readUseful
		st.lastSent = sentBytes
		st.lastProgressAt = now
		st.uploadedSinceProgress = 0
		st.uploadPaused = false
		st.observedStall = false
		return false, nil
	}
	st.uploadedSinceProgress = saturatingAddInt64(st.uploadedSinceProgress, max(sentBytes-st.lastSent, 0))
	st.lastSent = sentBytes
	if now.Sub(st.lastProgressAt) < g.cfg.StallUploadTimeout || st.uploadedSinceProgress < g.cfg.StallUploadMinBytes {
		st.uploadPaused = false
		st.observedStall = false
		return false, nil
	}
	return g.recordStallThresholdLocked(infoHash, st)
}

func (g *antiLeechGuard) recordStallThresholdLocked(infoHash [20]byte, st *torrentStallState) (bool, *antiLeechLogEvent) {
	switch g.cfg.Mode {
	case AntiLeechModeBan:
		if st.uploadPaused {
			return true, nil
		}
		st.uploadPaused = true
		g.stallPausesTotal++
		return true, &antiLeechLogEvent{reason: BanReasonProgressStall, rule: "stall_upload_pause", mode: AntiLeechModeBan, infoHash: hex.EncodeToString(infoHash[:])}
	case AntiLeechModeLogOnly:
		st.uploadPaused = false
		if st.observedStall {
			return false, nil
		}
		st.observedStall = true
		g.observedStallPause++
		return false, &antiLeechLogEvent{reason: BanReasonProgressStall, rule: "stall_upload_pause", mode: AntiLeechModeLogOnly, infoHash: hex.EncodeToString(infoHash[:])}
	default:
		st.uploadPaused = false
		return false, nil
	}
}

func (s *Session) syncDownloadStallUpload(ctx context.Context, uploadPaused *bool, stallInfoHash *[20]byte, hasStallInfoHash *bool) {
	s.mu.RLock()
	tor := s.tor
	isPrivate := s.isPrivate
	readUseful := s.lastReadBytes
	sentBytes := s.lastSentBytes
	s.mu.RUnlock()

	if isPrivate || ctx.Err() != nil || s.stopped.Load() {
		return
	}
	ih, ok := resolvedTorrentInfoHashBytes(tor)
	if !ok {
		return
	}
	if *hasStallInfoHash && *stallInfoHash != ih {
		s.engine.forgetTorrentStall(*stallInfoHash)
	}
	*stallInfoHash = ih
	*hasStallInfoHash = true

	wantPause := s.engine.evaluateDownloadStall(ih, readUseful, sentBytes)
	if wantPause == *uploadPaused || ctx.Err() != nil || s.stopped.Load() {
		return
	}
	if wantPause {
		tor.DisallowDataUpload()
	} else {
		tor.AllowDataUpload()
	}
	*uploadPaused = wantPause
}

func (g *antiLeechGuard) forgetTorrentStall(infoHash [20]byte) {
	if !g.IsValid() {
		return
	}
	g.mu.Lock()
	delete(g.stalls, infoHash)
	g.mu.Unlock()
}

func (g *antiLeechGuard) recordDetectionLocked(st *connAntiLeechState, reason BanReason, rule string, uploaded int64, now time.Time) bool {
	ev := antiLeechLogEvent{
		prefix:     st.prefix.String(),
		reason:     reason,
		rule:       rule,
		mode:       g.cfg.Mode,
		peerID:     percentEncodePeerID(st.peerID),
		clientName: sanitizePeerText(st.clientName, maxDisplayTextBytes),
	}
	if st.hasInfoHash {
		ev.infoHash = hex.EncodeToString(st.infoHash[:])
	}
	switch g.cfg.Mode {
	case AntiLeechModeBan:
		ev.ttl = g.cfg.BanTTL
		entry := AntiLeechBanEntry{
			Prefix: ev.prefix, Source: BanSourceAuto, Reason: reason, Rule: rule,
			PeerID: ev.peerID, ClientName: ev.clientName, InfoHash: ev.infoHash,
			UploadedBytes: uploaded, BannedAt: now, ExpiresAt: now.Add(g.cfg.BanTTL),
		}
		g.insertBanLocked(st.prefix, entry, now)
		g.signalPersist()
		g.bumpReasonCounterLocked(reason, true)
		g.emitLog(ev)
		return true
	case AntiLeechModeLogOnly:
		bit := observedReasonBit(reason)
		if bit != 0 && st.observedReasons&bit == 0 {
			st.observedReasons |= bit
			g.bumpReasonCounterLocked(reason, false)
			g.emitLog(ev)
		}
		return false
	case AntiLeechModeInvalid:
		return true
	default:
		return true
	}
}

func (g *antiLeechGuard) bumpReasonCounterLocked(reason BanReason, banned bool) {
	if banned {
		switch reason {
		case BanReasonPeerID:
			g.bansPeerID++
		case BanReasonClientName:
			g.bansClientName++
		case BanReasonProgressRewind:
			g.bansProgressRewind++
		case BanReasonProgressStall:
			g.bansProgressStall++
		case BanReasonExcessiveUpload:
			g.bansExcessiveUpload++
		case BanReasonManual:
			g.bansManual++
		}
		return
	}
	switch reason {
	case BanReasonPeerID:
		g.observedPeerID++
	case BanReasonClientName:
		g.observedClientName++
	case BanReasonProgressRewind:
		g.observedProgressRewind++
	case BanReasonProgressStall:
		g.observedProgressStall++
	case BanReasonExcessiveUpload:
		g.observedExcessiveUpload++
	case BanReasonManual:
	}
}

func observedReasonBit(reason BanReason) uint8 {
	switch reason {
	case BanReasonPeerID:
		return obsBitPeerID
	case BanReasonClientName:
		return obsBitClientName
	case BanReasonProgressRewind:
		return obsBitProgressRewind
	case BanReasonProgressStall:
		return obsBitProgressStall
	case BanReasonExcessiveUpload:
		return obsBitExcessiveUpload
	default:
		return 0
	}
}

func (g *antiLeechGuard) hasActiveBanLocked(pfx netip.Prefix, now time.Time) bool {
	entry, ok := g.bans[pfx]
	if !ok {
		return false
	}
	if !now.Before(entry.ExpiresAt) {
		delete(g.bans, pfx)
		g.markDirtyPurgeExpiredLocked()
		g.signalPersist()
		return false
	}
	return true
}

func (g *antiLeechGuard) purgeExpiredBansLocked(now time.Time) {
	if g.purgeExpiredBansWithoutDirtyLocked(now) {
		g.markDirtyPurgeExpiredLocked()
		g.signalPersist()
	}
}

func (g *antiLeechGuard) purgeExpiredBansWithoutDirtyLocked(now time.Time) bool {
	purged := false
	for pfx, entry := range g.bans {
		if !now.Before(entry.ExpiresAt) {
			delete(g.bans, pfx)
			purged = true
		}
	}
	return purged
}

func (g *antiLeechGuard) purgeExpiredProgressLocked(now time.Time) {
	for key, entry := range g.progress {
		if now.Sub(entry.lastSeen) >= g.progressTTL {
			delete(g.progress, key)
		}
	}
}

func (g *antiLeechGuard) insertBanLocked(pfx netip.Prefix, entry AntiLeechBanEntry, now time.Time) {
	if _, exists := g.bans[pfx]; !exists && len(g.bans) >= g.maxBanEntries {
		g.purgeExpiredBansLocked(now)
		if len(g.bans) >= g.maxBanEntries {
			var victim netip.Prefix
			var victimExp time.Time
			hasVictim := false
			for k, v := range g.bans {
				if !hasVictim || v.ExpiresAt.Before(victimExp) || (v.ExpiresAt.Equal(victimExp) && k.String() < victim.String()) {
					victim, victimExp, hasVictim = k, v.ExpiresAt, true
				}
			}
			if hasVictim {
				delete(g.bans, victim)
				g.markDirtyPrefixLocked(victim)
			}
		}
	}
	g.bans[pfx] = entry
	g.markDirtyPrefixLocked(pfx)
}

func (g *antiLeechGuard) putProgressLocked(key progressKey, entry progressEntry, now time.Time) {
	if _, exists := g.progress[key]; !exists && len(g.progress) >= g.maxProgressEntries {
		g.purgeExpiredProgressLocked(now)
		if len(g.progress) >= g.maxProgressEntries {
			var victim progressKey
			var victimSeen time.Time
			hasVictim := false
			for k, v := range g.progress {
				tie := hasVictim && v.lastSeen.Equal(victimSeen) && (k.prefix.String() < victim.prefix.String() ||
					(k.prefix.String() == victim.prefix.String() && bytes.Compare(k.infoHash[:], victim.infoHash[:]) < 0))
				if !hasVictim || v.lastSeen.Before(victimSeen) || tie {
					victim, victimSeen, hasVictim = k, v.lastSeen, true
				}
			}
			if hasVictim {
				delete(g.progress, victim)
			}
		}
	}
	g.progress[key] = entry
}

func countPausedStallsLocked(stalls map[[20]byte]*torrentStallState) int {
	n := 0
	for _, st := range stalls {
		if st.uploadPaused {
			n++
		}
	}
	return n
}

func safeDoubleInt64(v int64) (int64, bool) {
	if v > math.MaxInt64/2 {
		return 0, true
	}
	return v * 2, false
}

func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func clampFloat64(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
