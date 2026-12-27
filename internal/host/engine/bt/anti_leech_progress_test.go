package bt

import (
	"errors"
	"math"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anacrolix/torrent"
	pp "github.com/anacrolix/torrent/peer_protocol"
)

func enabledAntiLeechConfig() AntiLeechConfig {
	cfg := DefaultAntiLeechConfig()
	cfg.Enabled = true
	return cfg
}

func mustNewGuard(t *testing.T, clk *manualClock, cfg AntiLeechConfig) *antiLeechGuard {
	t.Helper()
	g, err := newAntiLeechGuard(clk, cfg)
	if err != nil {
		t.Fatalf("newAntiLeechGuard: %v", err)
	}
	return g
}

func makeGuardConn(t *testing.T, g *antiLeechGuard, remote string, peerID string, ih [20]byte) *torrent.PeerConn {
	t.Helper()
	pc := &torrent.PeerConn{PeerID: makePeerID(peerID), RemoteAddr: stubRemoteAddr(remote)}
	g.onPeerAdded(pc)
	g.mu.Lock()
	if st, ok := g.conns[pc]; ok {
		st.infoHash = ih
		st.hasInfoHash = true
	}
	g.mu.Unlock()
	return pc
}

func assertFailClosedGuard(t *testing.T, g *antiLeechGuard) {
	t.Helper()
	if g.IsValid() || g.isEnabled() || g.NumRanges() != 0 || g.clearBans() != 0 {
		t.Fatalf("invalid guard must fail closed")
	}
	if _, ok := g.Lookup(net.ParseIP("203.0.113.1")); ok {
		t.Fatalf("invalid guard Lookup must return false")
	}
	if _, err := g.manualBan(ManualBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("invalid guard manualBan err = %v, want ErrInvalidEngine", err)
	}
	if removed, err := g.unban("203.0.113.1"); removed || !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("invalid guard unban = (%v, %v), want (false, ErrInvalidEngine)", removed, err)
	}
	g.signalSweep()
	g.enqueueClose(&torrent.PeerConn{})
	g.onPeerAdded(&torrent.PeerConn{})
	g.onReadExtendedHandshake(&torrent.PeerConn{}, &pp.ExtendedHandshakeMessage{})
	g.onReadMessage(&torrent.PeerConn{}, &pp.Message{Type: pp.Bitfield})
	g.onPeerClosed(&torrent.PeerConn{})
	g.forgetTorrentStall([20]byte{1})
	if g.sweepConnections() != nil || g.evaluatePeerProgressSample(peerProgressSample{pc: &torrent.PeerConn{}}) {
		t.Fatalf("invalid guard sweep/progress must be no-op")
	}
	if pause, ev := g.evaluateDownloadStall([20]byte{1}, 0, 0); pause || ev != nil {
		t.Fatalf("invalid guard stall must be no-op")
	}
	if snap := g.bansSnapshot(); snap.Enabled || len(snap.Bans) != 0 {
		t.Fatalf("invalid guard bansSnapshot = %+v", snap)
	}
	if m := g.metricsSnapshot(); m.ActiveBans != 0 || m.StaticBlockedCIDRs != 0 {
		t.Fatalf("invalid guard metricsSnapshot = %+v", m)
	}
	if _, need := g.applyConfig(enabledAntiLeechConfig(), nil); need {
		t.Fatalf("invalid guard applyConfig must return false")
	}
}

func TestAntiLeechGuardFailClosedZeroAndConstructor(t *testing.T) {
	var zero antiLeechGuard
	var nilG *antiLeechGuard
	assertFailClosedGuard(t, &zero)
	assertFailClosedGuard(t, nilG)

	if _, err := newAntiLeechGuard(nil, DefaultAntiLeechConfig()); err == nil {
		t.Fatalf("expected error for nil clock")
	} else {
		assertInvalidAntiLeechErr(t, err)
	}
	if _, err := newAntiLeechGuard(newManualClock(time.Unix(100, 0)), AntiLeechConfig{BanTTL: -time.Second}); err == nil {
		t.Fatalf("expected error for invalid config")
	} else {
		assertInvalidAntiLeechErr(t, err)
	}
}

func TestAntiLeechGuardLookupPriorityAndCopy(t *testing.T) {
	clk := newManualClock(time.Unix(1000, 0))
	cfg := enabledAntiLeechConfig()
	cfg.AllowedCIDRs = []string{"203.0.113.1/32"}
	cfg.BlockedCIDRs = []string{"203.0.113.0/24", "100.64.0.0/10"}
	g := mustNewGuard(t, clk, cfg)

	if _, ok := g.Lookup(net.ParseIP("127.0.0.1")); ok {
		t.Fatalf("loopback must be exempted by ignore_private_ips")
	}
	if _, ok := g.Lookup(net.ParseIP("203.0.113.1")); ok {
		t.Fatalf("allowed_cidrs must override blocked_cidrs")
	}
	input := net.IP{203, 0, 113, 9}
	rng, ok := g.Lookup(input)
	if !ok || rng.Description != "blocked_cidr" {
		t.Fatalf("expected blocked_cidr hit, got (%+v, %v)", rng, ok)
	}
	input[3] = 250
	if !rng.First.Equal(net.IP{203, 0, 113, 9}) || !rng.Last.Equal(net.IP{203, 0, 113, 9}) {
		t.Fatalf("Lookup Range must copy IP slice, got %v..%v", rng.First, rng.Last)
	}
	if _, ok := g.Lookup(net.ParseIP("100.64.0.5")); !ok {
		t.Fatalf("CGNAT must not be exempted by ignore_private_ips")
	}
	if _, ok := g.Lookup(net.IP{1, 2, 3}); ok {
		t.Fatalf("malformed IP must return false")
	}

	if _, err := g.manualBan(ManualBanRequest{Prefix: "2001:db8:1:2::9", TTL: time.Minute}); err != nil {
		t.Fatalf("manualBan ipv6: %v", err)
	}
	if _, err := g.manualBan(ManualBanRequest{Prefix: "::ffff:198.51.100.7", TTL: time.Minute}); err != nil {
		t.Fatalf("manualBan mapped v4: %v", err)
	}
	if _, ok := g.Lookup(net.ParseIP("2001:db8:1:2:ffff::1")); !ok {
		t.Fatalf("IPv6 /64 aggregation must block sibling address")
	}
	if _, ok := g.Lookup(net.ParseIP("198.51.100.7")); !ok {
		t.Fatalf("mapped IPv4 ban must match IPv4 lookup")
	}
	if got := g.NumRanges(); got != 4 {
		t.Fatalf("NumRanges = %d, want 4", got)
	}
	clk.Advance(time.Minute)
	if _, ok := g.Lookup(net.ParseIP("2001:db8:1:2::1")); ok {
		t.Fatalf("expired dynamic ban must return false and purge lazily")
	}
	if m := g.metricsSnapshot(); m.BlockedConnectionsTotal != 4 || m.ActiveBans != 0 || m.StaticBlockedCIDRs != 2 {
		t.Fatalf("unexpected metrics: %+v", m)
	}
}

func TestAntiLeechGuardManualBanUnbanAndSnapshot(t *testing.T) {
	clk := newManualClock(time.Unix(2000, 0))
	g := mustNewGuard(t, clk, DefaultAntiLeechConfig())

	if _, err := g.manualBan(ManualBanRequest{Prefix: "bad"}); !errors.Is(err, ErrIllegalState) {
		t.Fatalf("disabled manualBan err = %v, want ErrIllegalState", err)
	}
	if _, err := g.unban("1.2.3.0/24"); err == nil {
		t.Fatalf("disabled unban must still validate invalid prefix")
	} else {
		assertInvalidAntiLeechErr(t, err)
	}
	if removed, err := g.unban("203.0.113.1"); removed || err != nil {
		t.Fatalf("disabled valid unban = (%v, %v), want (false, nil)", removed, err)
	}
	if g.clearBans() != 0 {
		t.Fatalf("disabled clearBans must return 0")
	}

	cfg := enabledAntiLeechConfig()
	cfg.Mode = AntiLeechModeLogOnly
	cfg.AllowedCIDRs = []string{"2001:db8::/48", "2001:db8:abcd::1/128"}
	norm, rules, err := validateAndNormalizeAntiLeechConfig(cfg)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	g.applyConfig(norm, rules)

	for _, req := range []ManualBanRequest{
		{Prefix: "127.0.0.1"},
		{Prefix: "::2/128"},
		{Prefix: "2001:db8:0:1::9"},
		{Prefix: "2001:db8:abcd::1/128"},
		{Prefix: "2001:db8:0:1::/64"},
		{Prefix: "203.0.113.0/24"},
		{Prefix: "203.0.113.1", TTL: 500 * time.Millisecond},
		{Prefix: "203.0.113.1", Reason: "bad\x00"},
	} {
		if _, err := g.manualBan(req); err == nil {
			t.Fatalf("expected manualBan(%+v) rejection", req)
		} else {
			assertInvalidAntiLeechErr(t, err)
		}
	}

	e1, err := g.manualBan(ManualBanRequest{Prefix: "2001:db8:abcd::/64", TTL: 2 * time.Minute})
	if err != nil || e1.Prefix != "2001:db8:abcd::/64" || e1.Rule != "manual" {
		t.Fatalf("manualBan /64 = (%+v, %v)", e1, err)
	}
	e2, err := g.manualBan(ManualBanRequest{Prefix: "203.0.113.20"})
	if err != nil || e2.ExpiresAt.Sub(e2.BannedAt) != 24*time.Hour {
		t.Fatalf("manualBan default TTL = (%+v, %v)", e2, err)
	}
	e3, err := g.manualBan(ManualBanRequest{Prefix: "203.0.113.10"})
	if err != nil {
		t.Fatalf("manualBan tie-break: %v", err)
	}
	clk.Advance(time.Second)
	e4, err := g.manualBan(ManualBanRequest{Prefix: "203.0.113.30", TTL: 10 * time.Second, Reason: "temp"})
	if err != nil {
		t.Fatalf("manualBan e4: %v", err)
	}

	snap := g.bansSnapshot()
	if len(snap.Bans) != 4 || snap.Bans[0].Prefix != e4.Prefix || snap.Bans[1].Prefix != e1.Prefix || snap.Bans[2].Prefix != e3.Prefix || snap.Bans[3].Prefix != e2.Prefix {
		t.Fatalf("unexpected snapshot sort order: %+v", snap.Bans)
	}
	if removed, err := g.unban("2001:db8:abcd::99"); !removed || err != nil {
		t.Fatalf("unban /64 via single IP = (%v, %v)", removed, err)
	}
	clk.Advance(10 * time.Second)
	if removed, err := g.unban(e4.Prefix); removed || err != nil {
		t.Fatalf("unban expired = (%v, %v), want (false, nil)", removed, err)
	}
	if cleared := g.clearBans(); cleared != 2 {
		t.Fatalf("clearBans = %d, want 2 (excluding expired)", cleared)
	}
}

func TestAntiLeechGuardEvictionAndApplyConfigAndQueues(t *testing.T) {
	clk := newManualClock(time.Unix(3000, 0))
	g, err := newAntiLeechGuardWithLimits(clk, enabledAntiLeechConfig(), 2, 2, 24*time.Hour)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	if _, err := g.manualBan(ManualBanRequest{Prefix: "203.0.113.1", TTL: 10 * time.Second}); err != nil {
		t.Fatalf("ban1: %v", err)
	}
	if _, err := g.manualBan(ManualBanRequest{Prefix: "203.0.113.2", TTL: 30 * time.Second}); err != nil {
		t.Fatalf("ban2: %v", err)
	}
	if _, err := g.manualBan(ManualBanRequest{Prefix: "203.0.113.3", TTL: 20 * time.Second}); err != nil {
		t.Fatalf("ban3: %v", err)
	}
	if _, ok := g.Lookup(net.ParseIP("203.0.113.1")); ok {
		t.Fatalf("earliest-expiring ban must be evicted")
	}

	ih := [20]byte{1}
	now := clk.Now()
	g.mu.Lock()
	g.putProgressLocked(progressKey{prefix: netip.MustParsePrefix("203.0.113.10/32"), infoHash: ih}, progressEntry{lastSeen: now}, now)
	g.putProgressLocked(progressKey{prefix: netip.MustParsePrefix("203.0.113.11/32"), infoHash: ih}, progressEntry{lastSeen: now.Add(time.Second)}, now)
	g.putProgressLocked(progressKey{prefix: netip.MustParsePrefix("203.0.113.12/32"), infoHash: ih}, progressEntry{lastSeen: now.Add(2 * time.Second)}, now)
	if len(g.progress) != 2 {
		g.mu.Unlock()
		t.Fatalf("progress len = %d, want 2", len(g.progress))
	}
	if _, exists := g.progress[progressKey{prefix: netip.MustParsePrefix("203.0.113.10/32"), infoHash: ih}]; exists {
		g.mu.Unlock()
		t.Fatalf("oldest progress entry must be evicted")
	}
	g.mu.Unlock()

	disabled := DefaultAntiLeechConfig()
	dNorm, dRules, _ := validateAndNormalizeAntiLeechConfig(disabled)
	g.evaluateDownloadStall(ih, 0, 0)
	pcDisabled := makeGuardConn(t, g, "203.0.113.50:6881", "-XL0012-", ih)
	g.mu.Lock()
	g.conns[pcDisabled].observedReasons = obsBitPeerID
	g.mu.Unlock()
	if _, need := g.applyConfig(dNorm, dRules); need {
		t.Fatalf("disabling should not request sweep")
	}
	if m := g.metricsSnapshot(); m.ActiveBans != 0 || m.TrackedPeers != 0 || m.StallPausedTorrents != 0 {
		t.Fatalf("disable must clear tables: %+v", m)
	}
	g.mu.Lock()
	if g.conns[pcDisabled].observedReasons != 0 || len(g.stalls) != 0 {
		g.mu.Unlock()
		t.Fatalf("disable must reset observedReasons and stalls")
	}
	g.mu.Unlock()

	logCfg := enabledAntiLeechConfig()
	logCfg.Mode = AntiLeechModeLogOnly
	lNorm, lRules, _ := validateAndNormalizeAntiLeechConfig(logCfg)
	if _, need := g.applyConfig(lNorm, lRules); !need {
		t.Fatalf("false->true must request sweep")
	}
	if closed := g.sweepConnections(); len(closed) != 0 {
		t.Fatalf("log_only sweep must not close peers, got %d", len(closed))
	}
	bCfg := enabledAntiLeechConfig()
	bCfg.AllowedCIDRs = []string{"2001:db8::/48", "2001:db8:abcd::1/128"}
	bNorm, bRules, _ := validateAndNormalizeAntiLeechConfig(bCfg)
	if _, need := g.applyConfig(bNorm, bRules); !need {
		t.Fatalf("log_only->ban must request sweep")
	}
	if closed := g.sweepConnections(); len(closed) != 1 || closed[0] != pcDisabled {
		t.Fatalf("ban sweep must close pre-existing XL peer, got %v", closed)
	}

	g.mu.Lock()
	g.bans[netip.MustParsePrefix("2001:db8:0:1::/64")] = AntiLeechBanEntry{Prefix: "2001:db8:0:1::/64", ExpiresAt: clk.Now().Add(time.Hour)}
	g.bans[netip.MustParsePrefix("2001:db8:abcd::/64")] = AntiLeechBanEntry{Prefix: "2001:db8:abcd::/64", ExpiresAt: clk.Now().Add(time.Hour)}
	g.mu.Unlock()
	g.applyConfig(bNorm, bRules)
	if _, ok := g.Lookup(net.ParseIP("2001:db8:0:1::1")); ok {
		t.Fatalf("/48 allowlist must prune covered /64")
	}
	if _, ok := g.Lookup(net.ParseIP("2001:db8:abcd::2")); !ok {
		t.Fatalf("/128 allowlist must keep broader /64 ban")
	}
}

func TestAntiLeechGuardQueueOverflowAndCallbacks(t *testing.T) {
	clk := newManualClock(time.Unix(4000, 0))
	cfg := enabledAntiLeechConfig()
	cfg.Mode = AntiLeechModeLogOnly
	g := mustNewGuard(t, clk, cfg)
	for range antiLeechCloseQueueSize + 1 {
		g.enqueueClose(&torrent.PeerConn{})
	}
	if !g.needSweep.Load() {
		t.Fatalf("closeCh overflow must set needSweep")
	}
	select {
	case <-g.sweepCh:
	default:
		t.Fatalf("closeCh overflow must signal sweepCh")
	}
	for range antiLeechLogQueueSize + 8 {
		g.emitLog(antiLeechLogEvent{rule: "overflow"})
	}
	for len(g.logCh) > 0 {
		<-g.logCh
	}

	ih := [20]byte{2}
	pc := makeGuardConn(t, g, "203.0.113.80:6881", "-UT3550-", ih)

	g.onReadMessage(pc, &pp.Message{Type: pp.Choke})
	g.mu.Lock()
	if g.conns[pc].seenBitfield {
		g.mu.Unlock()
		t.Fatalf("Choke must not set seenBitfield")
	}
	g.mu.Unlock()
	for _, mt := range []pp.MessageType{pp.Bitfield, pp.HaveAll, pp.HaveNone, pp.Have} {
		g.mu.Lock()
		g.conns[pc].seenBitfield = false
		g.mu.Unlock()
		g.onReadMessage(pc, &pp.Message{Type: mt})
		g.mu.Lock()
		if !g.conns[pc].seenBitfield {
			g.mu.Unlock()
			t.Fatalf("message type %v must set seenBitfield", mt)
		}
		g.mu.Unlock()
	}

	rawName := "XunLei\xff\xfe" + strings.Repeat("a", 1200)
	g.onReadExtendedHandshake(pc, &pp.ExtendedHandshakeMessage{V: rawName})
	g.onReadExtendedHandshake(pc, &pp.ExtendedHandshakeMessage{V: rawName})
	g.mu.Lock()
	stored := g.conns[pc].clientName
	g.mu.Unlock()
	if len(stored) != maxStoredClientNameBytes {
		t.Fatalf("stored clientName len = %d, want %d", len(stored), maxStoredClientNameBytes)
	}
	select {
	case ev := <-g.logCh:
		if !utf8.ValidString(ev.clientName) || len(ev.clientName) > maxDisplayTextBytes {
			t.Fatalf("logged clientName not sanitized: len=%d valid=%v", len(ev.clientName), utf8.ValidString(ev.clientName))
		}
	default:
		t.Fatalf("expected log event")
	}
	if m := g.metricsSnapshot(); m.ObservedClientName != 1 {
		t.Fatalf("ObservedClientName = %d, want 1 (deduped)", m.ObservedClientName)
	}
	g.onPeerClosed(pc)
	g.mu.Lock()
	_, ok := g.conns[pc]
	g.mu.Unlock()
	if ok {
		t.Fatalf("onPeerClosed must remove connection")
	}
}

func TestAntiLeechProgressCheatAndStallStateMachine(t *testing.T) {
	clk := newManualClock(time.Unix(5000, 0))
	cfg := enabledAntiLeechConfig()
	cfg.AllowedPeerIDs = []string{"-UT"}
	cfg.AllowedClientNames = []string{"uTorrent"}
	g := mustNewGuard(t, clk, cfg)
	ih := [20]byte{3}

	pc := makeGuardConn(t, g, "203.0.113.90:6881", "-UT3550-", ih)
	g.onReadExtendedHandshake(pc, &pp.ExtendedHandshakeMessage{V: "uTorrent/3.5"})
	sample := peerProgressSample{pc: pc, infoHash: ih, numPieces: 100, totalLen: 100 << 20, pieceLen: 1 << 20, remotePieceCount: 50}
	if g.evaluatePeerProgressSample(sample) {
		t.Fatalf("sample inside bitfield grace period must be skipped")
	}
	clk.Advance(defaultBitfieldGrace)
	if g.evaluatePeerProgressSample(sample) {
		t.Fatalf("initial progress sample must not trigger ban")
	}
	sample.bytesWritten = 1 << 20
	sample.remotePieceCount = 40
	if !g.evaluatePeerProgressSample(sample) {
		t.Fatalf("whitelisted peer must still be banned on progress_rewind")
	}

	pcBig := makeGuardConn(t, g, "203.0.113.91:6881", "-UT3550-", ih)
	if g.evaluatePeerProgressSample(peerProgressSample{pc: pcBig, infoHash: ih, numPieces: 2, totalLen: math.MaxInt64, pieceLen: math.MaxInt64/2 + 1, bytesWritten: 100 << 20}) {
		t.Fatalf("overflow pieceLen must fail safe without banning")
	}

	const mib = int64(1 << 20)
	const gib = int64(1 << 30)
	cases := []struct {
		name      string
		total     int64
		piece     int64
		upload    int64
		wantBan   bool
		wantReas  BanReason
		ip        string
		reconnect bool
	}{
		{"20GiB_under_64MiB", 20 * gib, 4 * mib, 64 * mib, false, "", "203.0.113.101:6881", false},
		{"20GiB_over_64MiB_reconnect", 20 * gib, 4 * mib, 64*mib + 1, true, BanReasonProgressStall, "203.0.113.101:6881", true},
		{"200MiB_32MiB_floor", 200 * mib, mib, 32 * mib, true, BanReasonProgressStall, "203.0.113.102:6881", false},
		{"100GiB_under_2piece", 100 * gib, 64 * mib, 128 * mib, false, "", "203.0.113.103:6881", false},
		{"100GiB_over_2piece", 100 * gib, 64 * mib, 128*mib + 1, true, BanReasonProgressStall, "203.0.113.103:6881", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := makeGuardConn(t, g, tc.ip, "-UT3550-", ih)
			g.onReadMessage(p, &pp.Message{Type: pp.Bitfield})
			s := peerProgressSample{pc: p, infoHash: ih, numPieces: int(tc.total / tc.piece), totalLen: tc.total, pieceLen: tc.piece, remotePieceCount: 0, bytesWritten: tc.upload}
			if tc.reconnect {
				s.bytesWritten = 1
			}
			got := g.evaluatePeerProgressSample(s)
			if got != tc.wantBan {
				t.Fatalf("evaluatePeerProgressSample = %v, want %v", got, tc.wantBan)
			}
			if tc.wantBan {
				assertBanReasonPresent(t, g, tc.wantReas)
			}
		})
	}

	exCfg := enabledAntiLeechConfig()
	exCfg.MaxProgressDiff = 0.25
	exNorm, exRules, _ := validateAndNormalizeAntiLeechConfig(exCfg)
	g.applyConfig(exNorm, exRules)
	pcEx := makeGuardConn(t, g, "203.0.113.104:6881", "-UT3550-", ih)
	g.onReadMessage(pcEx, &pp.Message{Type: pp.Bitfield})
	if g.evaluatePeerProgressSample(peerProgressSample{pc: pcEx, infoHash: ih, numPieces: 100, totalLen: 100 * mib, pieceLen: mib, remotePieceCount: 0, bytesWritten: 0}) {
		t.Fatalf("baseline 0%% sample must not ban")
	}
	if !g.evaluatePeerProgressSample(peerProgressSample{pc: pcEx, infoHash: ih, numPieces: 100, totalLen: 100 * mib, pieceLen: mib, remotePieceCount: 100, bytesWritten: 115 * mib}) {
		t.Fatalf("expected excessive_upload ban")
	}
	if m := g.metricsSnapshot(); m.BansExcessiveUpload != 1 {
		t.Fatalf("BansExcessiveUpload = %d, want 1", m.BansExcessiveUpload)
	}
	bNorm, bRules, _ := validateAndNormalizeAntiLeechConfig(cfg)
	g.applyConfig(bNorm, bRules)

	pcTTL := makeGuardConn(t, g, "203.0.113.105:6881", "-UT3550-", ih)
	g.onReadMessage(pcTTL, &pp.Message{Type: pp.Bitfield})
	sTTL := peerProgressSample{pc: pcTTL, infoHash: ih, numPieces: 200, totalLen: 200 * mib, pieceLen: mib, bytesWritten: 30 * mib}
	if g.evaluatePeerProgressSample(sTTL) {
		t.Fatalf("30 MiB must not ban yet")
	}
	clk.Advance(defaultProgressTrackerTTL)
	pcTTL2 := makeGuardConn(t, g, "203.0.113.105:6881", "-UT3550-", ih)
	g.onReadMessage(pcTTL2, &pp.Message{Type: pp.Bitfield})
	if g.evaluatePeerProgressSample(peerProgressSample{pc: pcTTL2, infoHash: ih, numPieces: 200, totalLen: 200 * mib, pieceLen: mib, bytesWritten: 10 * mib}) {
		t.Fatalf("expired progress entry must reset accumulation")
	}

	loCfg := enabledAntiLeechConfig()
	loCfg.Mode = AntiLeechModeLogOnly
	loCfg.MaxProgressDiff = 0.25
	loNorm, loRules, _ := validateAndNormalizeAntiLeechConfig(loCfg)
	g.applyConfig(loNorm, loRules)
	pcLO := makeGuardConn(t, g, "203.0.113.120:6881", "-UT3550-", ih)
	g.onReadMessage(pcLO, &pp.Message{Type: pp.Bitfield})
	sLO := peerProgressSample{pc: pcLO, infoHash: ih, numPieces: 100, totalLen: 100 * mib, pieceLen: mib, bytesWritten: 33 * mib}
	g.evaluatePeerProgressSample(sLO)
	g.evaluatePeerProgressSample(sLO)
	sLO.bytesWritten = 115 * mib
	sLO.remotePieceCount = 100
	g.evaluatePeerProgressSample(sLO)
	if m := g.metricsSnapshot(); m.ObservedProgressStall != 1 || m.ObservedExcessiveUpload != 1 {
		t.Fatalf("unexpected log_only progress counters: %+v", m)
	}
}

func assertBanReasonPresent(t *testing.T, g *antiLeechGuard, want BanReason) {
	t.Helper()
	snap := g.bansSnapshot()
	for _, entry := range snap.Bans {
		if entry.Reason == want {
			return
		}
	}
	t.Fatalf("expected ban reason %q in snapshot %+v", want, snap.Bans)
}

func TestAntiLeechStallStateMachine(t *testing.T) {
	const mib = int64(1 << 20)
	clk := newManualClock(time.Unix(6000, 0))
	g := mustNewGuard(t, clk, enabledAntiLeechConfig())
	loCfg := enabledAntiLeechConfig()
	loCfg.Mode = AntiLeechModeLogOnly
	loNorm, loRules, _ := validateAndNormalizeAntiLeechConfig(loCfg)
	bNorm, bRules, _ := validateAndNormalizeAntiLeechConfig(enabledAntiLeechConfig())
	stallIH := [20]byte{9}
	if pause, _ := g.evaluateDownloadStall(stallIH, 50*mib, 500*mib); pause {
		t.Fatalf("first stall sample must only initialize baseline")
	}
	clk.Advance(10 * time.Minute)
	if pause, _ := g.evaluateDownloadStall(stallIH, 50*mib, 500*mib+64*mib); !pause {
		t.Fatalf("stall timeout + min bytes must pause upload")
	}
	if pause, ev := g.evaluateDownloadStall(stallIH, 50*mib, 500*mib+65*mib); !pause || ev != nil {
		t.Fatalf("repeated paused stall must stay paused without duplicate event")
	}
	if m := g.metricsSnapshot(); m.StallPausesTotal != 1 || m.StallPausedTorrents != 1 {
		t.Fatalf("unexpected stall metrics: %+v", m)
	}
	g.applyConfig(loNorm, loRules)
	if pause, ev := g.evaluateDownloadStall(stallIH, 50*mib, 500*mib+65*mib); pause || ev == nil {
		t.Fatalf("log_only must unpause and emit once")
	}
	if pause, ev := g.evaluateDownloadStall(stallIH, 50*mib, 500*mib+66*mib); pause || ev != nil {
		t.Fatalf("log_only repeated stall must be deduped")
	}
	if m := g.metricsSnapshot(); m.ObservedStallPause != 1 || m.StallPausedTorrents != 0 {
		t.Fatalf("unexpected log_only stall metrics: %+v", m)
	}
	g.applyConfig(bNorm, bRules)
	if pause, _ := g.evaluateDownloadStall(stallIH, 50*mib, 500*mib+66*mib); !pause {
		t.Fatalf("switching back to ban must pause again")
	}
	longer := enabledAntiLeechConfig()
	longer.StallUploadTimeout = time.Hour
	lgNorm, lgRules, _ := validateAndNormalizeAntiLeechConfig(longer)
	g.applyConfig(lgNorm, lgRules)
	if pause, _ := g.evaluateDownloadStall(stallIH, 50*mib, 500*mib+66*mib); pause {
		t.Fatalf("raising timeout must unpause")
	}
	if pause, _ := g.evaluateDownloadStall(stallIH, 51*mib, 500*mib+66*mib); pause {
		t.Fatalf("new readUseful must reset stall state")
	}
	off := enabledAntiLeechConfig()
	off.StallUploadPauseEnabled = false
	offNorm, offRules, _ := validateAndNormalizeAntiLeechConfig(off)
	g.applyConfig(offNorm, offRules)
	if pause, _ := g.evaluateDownloadStall(stallIH, 51*mib, 700*mib); pause {
		t.Fatalf("disabled stall pause must return false")
	}
	g.forgetTorrentStall(stallIH)
	g.mu.Lock()
	_, exists := g.stalls[stallIH]
	g.mu.Unlock()
	if exists {
		t.Fatalf("forgetTorrentStall must delete entry")
	}
}
