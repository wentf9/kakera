package bt

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

var (
	_ ports.Clock       = (*persistFakeClock)(nil)
	_ ports.Timer       = (*persistFakeTimer)(nil)
	_ AntiLeechBanStore = (*fakeAntiLeechBanStore)(nil)
)

type persistFakeClock struct {
	mu       sync.Mutex
	now      time.Time
	nextSeq  uint64
	timers   persistTimerHeap
	notifyCh chan struct{}
}

func newPersistFakeClock(base time.Time) *persistFakeClock {
	return &persistFakeClock{
		now:      base.UTC(),
		notifyCh: make(chan struct{}),
	}
}

func (c *persistFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *persistFakeClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *persistFakeClock) NewTimer(d time.Duration) ports.Timer {
	mt := &persistFakeTimer{
		clock: c,
		ch:    make(chan time.Time, 1),
		index: -1,
	}
	c.mu.Lock()
	if d <= 0 {
		mt.ch <- c.now
	} else {
		c.nextSeq++
		mt.deadline = c.now.Add(d)
		mt.seq = c.nextSeq
		mt.active = true
		heap.Push(&c.timers, mt)
		c.broadcastLocked()
	}
	c.mu.Unlock()
	return mt
}

func (c *persistFakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := c.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *persistFakeClock) Advance(d time.Duration) {
	if d <= 0 {
		return
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	for len(c.timers) > 0 && !c.timers[0].deadline.After(c.now) {
		mt := heap.Pop(&c.timers).(*persistFakeTimer)
		mt.active = false
		mt.index = -1
		select {
		case mt.ch <- mt.deadline:
		default:
		}
	}
	c.broadcastLocked()
	c.mu.Unlock()
}

func (c *persistFakeClock) WaitForPendingTimers(t *testing.T, want int) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		n := len(c.timers)
		ch := c.notifyCh
		c.mu.Unlock()
		if n >= want {
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d pending timers (have %d)", want, n)
		}
	}
}

func (c *persistFakeClock) WaitForTimerWithin(t *testing.T, maxDelta time.Duration) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		limit := c.now.Add(maxDelta)
		found := len(c.timers) > 0 && !c.timers[0].deadline.After(limit)
		ch := c.notifyCh
		c.mu.Unlock()
		if found {
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			t.Fatalf("timed out waiting for timer within %s", maxDelta)
		}
	}
}

func (c *persistFakeClock) broadcastLocked() {
	close(c.notifyCh)
	c.notifyCh = make(chan struct{})
}

type persistFakeTimer struct {
	clock    *persistFakeClock
	ch       chan time.Time
	deadline time.Time
	seq      uint64
	index    int
	active   bool
}

func (t *persistFakeTimer) C() <-chan time.Time { return t.ch }

func (t *persistFakeTimer) Stop() bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.active {
		return false
	}
	heap.Remove(&c.timers, t.index)
	t.active = false
	t.index = -1
	c.broadcastLocked()
	return true
}

func (t *persistFakeTimer) Reset(d time.Duration) bool {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	wasActive := t.active
	if t.active {
		heap.Remove(&c.timers, t.index)
		t.active = false
		t.index = -1
	}
	select {
	case <-t.ch:
	default:
	}
	if d <= 0 {
		t.ch <- c.now
	} else {
		c.nextSeq++
		t.deadline = c.now.Add(d)
		t.seq = c.nextSeq
		t.active = true
		heap.Push(&c.timers, t)
	}
	c.broadcastLocked()
	return wasActive
}

type persistTimerHeap []*persistFakeTimer

func (h persistTimerHeap) Len() int { return len(h) }
func (h persistTimerHeap) Less(i, j int) bool {
	if !h[i].deadline.Equal(h[j].deadline) {
		return h[i].deadline.Before(h[j].deadline)
	}
	return h[i].seq < h[j].seq
}
func (h persistTimerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *persistTimerHeap) Push(x any) {
	mt := x.(*persistFakeTimer)
	mt.index = len(*h)
	*h = append(*h, mt)
}
func (h *persistTimerHeap) Pop() any {
	old := *h
	n := len(old)
	mt := old[n-1]
	old[n-1] = nil
	mt.index = -1
	*h = old[:n-1]
	return mt
}

type fakeAntiLeechBanStore struct {
	mu              sync.Mutex
	bans            map[string]AntiLeechBanEntry
	rawListOverride []AntiLeechBanEntry
	listErr         error
	applyErr        error
	failNextApplies int
	applyHook       func(ctx context.Context, batch AntiLeechBanBatch) error
	listCalls       int
	applyCalls      int
	batches         []AntiLeechBanBatch
	notifyCh        chan struct{}
	closedFence     atomic.Bool
	postCloseCalls  atomic.Int64
}

func newFakeAntiLeechBanStore() *fakeAntiLeechBanStore {
	return &fakeAntiLeechBanStore{
		bans:     make(map[string]AntiLeechBanEntry),
		notifyCh: make(chan struct{}),
	}
}

func (s *fakeAntiLeechBanStore) Seed(entries ...AntiLeechBanEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		s.bans[e.Prefix] = e
	}
}

func (s *fakeAntiLeechBanStore) SetRawListOverride(entries []AntiLeechBanEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rawListOverride = slices.Clone(entries)
}

func (s *fakeAntiLeechBanStore) SetListErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listErr = err
}

func (s *fakeAntiLeechBanStore) SetFailNextApplies(n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNextApplies = n
	s.applyErr = err
}

func (s *fakeAntiLeechBanStore) SetApplyHook(fn func(ctx context.Context, batch AntiLeechBanBatch) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyHook = fn
}

func (s *fakeAntiLeechBanStore) ListActiveBans(ctx context.Context, now time.Time, limit int) ([]AntiLeechBanEntry, error) {
	if s.closedFence.Load() {
		s.postCloseCalls.Add(1)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.rawListOverride != nil {
		return slices.Clone(s.rawListOverride), nil
	}
	out := make([]AntiLeechBanEntry, 0, len(s.bans))
	for _, e := range s.bans {
		if e.ExpiresAt.After(now) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b AntiLeechBanEntry) int {
		if c := b.ExpiresAt.Compare(a.ExpiresAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Prefix, b.Prefix)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *fakeAntiLeechBanStore) ApplyBanBatch(ctx context.Context, batch AntiLeechBanBatch) (int64, error) {
	if s.closedFence.Load() {
		s.postCloseCalls.Add(1)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	hook := s.applyHook
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, batch); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyCalls++
	s.batches = append(s.batches, AntiLeechBanBatch{
		ClearAll:    batch.ClearAll,
		PurgeBefore: batch.PurgeBefore,
		Deletes:     slices.Clone(batch.Deletes),
		Upserts:     slices.Clone(batch.Upserts),
	})
	defer s.broadcastLocked()

	if s.failNextApplies > 0 {
		s.failNextApplies--
		return 0, s.applyErr
	}
	var purged int64
	if batch.ClearAll {
		clear(s.bans)
	} else {
		if !batch.PurgeBefore.IsZero() {
			for k, v := range s.bans {
				if !batch.PurgeBefore.Before(v.ExpiresAt) {
					delete(s.bans, k)
					purged++
				}
			}
		}
		for _, pfx := range batch.Deletes {
			delete(s.bans, pfx)
		}
	}
	for _, e := range batch.Upserts {
		s.bans[e.Prefix] = e
	}
	return purged, nil
}

func (s *fakeAntiLeechBanStore) broadcastLocked() {
	close(s.notifyCh)
	s.notifyCh = make(chan struct{})
}

func (s *fakeAntiLeechBanStore) Snapshot() map[string]AntiLeechBanEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]AntiLeechBanEntry, len(s.bans))
	for k, v := range s.bans {
		out[k] = v
	}
	return out
}

func (s *fakeAntiLeechBanStore) ApplyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyCalls
}

func (s *fakeAntiLeechBanStore) LastBatch() AntiLeechBanBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.batches) == 0 {
		return AntiLeechBanBatch{}
	}
	return s.batches[len(s.batches)-1]
}

func (s *fakeAntiLeechBanStore) WaitApplyCount(t *testing.T, want int) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		n := s.applyCalls
		ch := s.notifyCh
		s.mu.Unlock()
		if n >= want {
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d ApplyBanBatch calls (got %d)", want, n)
		}
	}
}

func newPersistTestEngine(
	t *testing.T,
	clk ports.Clock,
	store AntiLeechBanStore,
	alCfg AntiLeechConfig,
	logger *slog.Logger,
) *Engine {
	t.Helper()
	eng, err := NewEngine(Config{
		FS:                      osfs.NewScopedFS(),
		Clock:                   clk,
		Logger:                  logger,
		ListenHost:              "127.0.0.1",
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
		AntiLeech:               alCfg,
		AntiLeechBanStore:       store,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

func TestAntiLeechPersistStartupRestore(t *testing.T) {
	defer verifyNoLeaks(t)
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("valid_expired_exempt_malformed", func(t *testing.T) { testStartupRestoreValidAndMalformed(t, base) })
	t.Run("over_limit_eviction", func(t *testing.T) { testStartupRestoreOverLimitEviction(t, base) })
	t.Run("list_error_degrades_gracefully", func(t *testing.T) { testStartupRestoreListError(t, base) })
}

func testStartupRestoreValidAndMalformed(t *testing.T, base time.Time) {
	t.Helper()
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	validV4 := AntiLeechBanEntry{
		Prefix: "203.0.113.10/32", Source: BanSourceAuto, Reason: BanReasonPeerID,
		Rule: "builtin:-XL", PeerID: "-XL0012-", BannedAt: base.Add(-time.Minute), ExpiresAt: base.Add(2 * time.Hour),
	}
	validV6 := AntiLeechBanEntry{
		Prefix: "2001:db8:1:2::/64", Source: BanSourceManual, Reason: BanReasonManual,
		Rule: "manual", BannedAt: base.Add(-2 * time.Minute), ExpiresAt: base.Add(3 * time.Hour),
	}
	unnormalizedV4 := AntiLeechBanEntry{
		Prefix: "203.0.113.11", Source: BanSourceAuto, Reason: BanReasonClientName,
		Rule: "builtin:xunlei", ClientName: "XunLei\x00Bad", BannedAt: base.Add(-3 * time.Minute), ExpiresAt: base.Add(4 * time.Hour),
	}
	expired := AntiLeechBanEntry{
		Prefix: "203.0.113.20/32", Source: BanSourceAuto, Reason: BanReasonPeerID,
		Rule: "builtin:-XL", BannedAt: base.Add(-2 * time.Hour), ExpiresAt: base.Add(-time.Second),
	}
	privateIP := AntiLeechBanEntry{
		Prefix: "192.168.1.5/32", Source: BanSourceManual, Reason: BanReasonManual,
		Rule: "manual", BannedAt: base.Add(-time.Minute), ExpiresAt: base.Add(time.Hour),
	}
	allowlisted := AntiLeechBanEntry{
		Prefix: "198.51.100.5/32", Source: BanSourceManual, Reason: BanReasonManual,
		Rule: "manual", BannedAt: base.Add(-time.Minute), ExpiresAt: base.Add(time.Hour),
	}
	malformedRows := []AntiLeechBanEntry{
		{Prefix: "not-an-ip?passkey=supersecret123", Source: BanSourceAuto, Reason: BanReasonPeerID, BannedAt: base, ExpiresAt: base.Add(time.Hour)},
		{Prefix: "203.0.113.0/24", Source: BanSourceManual, Reason: BanReasonManual, BannedAt: base, ExpiresAt: base.Add(time.Hour)},
		{Prefix: "203.0.113.31/32", Source: BanSource("bad"), Reason: BanReasonManual, BannedAt: base, ExpiresAt: base.Add(time.Hour)},
		{Prefix: "203.0.113.32/32", Source: BanSourceAuto, Reason: BanReason("unknown"), BannedAt: base, ExpiresAt: base.Add(time.Hour)},
		{Prefix: "203.0.113.33/32", Source: BanSourceAuto, Reason: BanReasonProgressStall, UploadedBytes: -5, BannedAt: base, ExpiresAt: base.Add(time.Hour)},
		{Prefix: "203.0.113.34/32", Source: BanSourceAuto, Reason: BanReasonPeerID, BannedAt: base.Add(time.Hour), ExpiresAt: base},
		{Prefix: "203.0.113.35/32", Source: BanSourceAuto, Reason: BanReasonPeerID, BannedAt: time.Time{}, ExpiresAt: base.Add(time.Hour)},
	}

	store.Seed(validV4, validV6, expired, privateIP, allowlisted)
	raw := append([]AntiLeechBanEntry{validV4, validV6, unnormalizedV4, expired, privateIP, allowlisted}, malformedRows...)
	store.SetRawListOverride(raw)

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	alCfg.IgnorePrivateIPs = true
	alCfg.AllowedCIDRs = []string{"198.51.100.0/24"}

	eng := newPersistTestEngine(t, clk, store, alCfg, logger)
	defer func() { _ = eng.Close() }()

	m := eng.AntiLeechMetrics()
	if m.ActiveBans != 3 || m.BansPeerID != 0 || m.BansClientName != 0 || m.BansManual != 0 || m.PersistErrorsTotal != 0 {
		t.Fatalf("unexpected startup restore metrics: %+v", m)
	}
	assertGuardLookup(t, eng.antiLeech, "203.0.113.10", true)
	assertGuardLookup(t, eng.antiLeech, "203.0.113.11", true)
	assertGuardLookup(t, eng.antiLeech, "2001:db8:1:2::beef", true)
	assertGuardLookup(t, eng.antiLeech, "192.168.1.5", false)
	assertGuardLookup(t, eng.antiLeech, "198.51.100.5", false)
	for _, e := range eng.AntiLeechBans().Bans {
		if e.Prefix == "203.0.113.11/32" && e.ClientName != "XunLeiBad" {
			t.Fatalf("expected sanitized ClientName, got %q", e.ClientName)
		}
	}

	snap := store.Snapshot()
	for _, removed := range []string{"192.168.1.5/32", "198.51.100.5/32", "203.0.113.20/32"} {
		if _, exists := snap[removed]; exists {
			t.Fatalf("expected %s cleaned from store during startup", removed)
		}
	}
	if _, exists := snap["203.0.113.10/32"]; !exists {
		t.Fatalf("valid restored row must remain in store")
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "skipping malformed persisted ban") || strings.Contains(logs, "supersecret123") {
		t.Fatalf("unexpected malformed warning log: %q", logs)
	}
}

func assertGuardLookup(t *testing.T, g *antiLeechGuard, ip string, wantBlocked bool) {
	t.Helper()
	if _, blocked := g.Lookup(net.ParseIP(ip)); blocked != wantBlocked {
		t.Fatalf("Lookup(%s) = %v, want %v", ip, blocked, wantBlocked)
	}
}

func testStartupRestoreOverLimitEviction(t *testing.T, base time.Time) {
	t.Helper()
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()
	bShort := AntiLeechBanEntry{
		Prefix: "203.0.113.1/32", Source: BanSourceAuto, Reason: BanReasonPeerID,
		Rule: "builtin:-XL", BannedAt: base, ExpiresAt: base.Add(10 * time.Minute),
	}
	bMid := AntiLeechBanEntry{
		Prefix: "203.0.113.2/32", Source: BanSourceAuto, Reason: BanReasonPeerID,
		Rule: "builtin:-XL", BannedAt: base, ExpiresAt: base.Add(20 * time.Minute),
	}
	bLong := AntiLeechBanEntry{
		Prefix: "203.0.113.3/32", Source: BanSourceAuto, Reason: BanReasonPeerID,
		Rule: "builtin:-XL", BannedAt: base, ExpiresAt: base.Add(30 * time.Minute),
	}
	store.Seed(bShort, bMid, bLong)
	store.SetRawListOverride([]AntiLeechBanEntry{bShort, bMid, bLong})

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = false
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()
	eng.antiLeech.maxBanEntries = 2

	upd := RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}
	upd.AntiLeech.Enabled = true
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("UpdateConfig enable: %v", err)
	}
	if m := eng.AntiLeechMetrics(); m.ActiveBans != 2 {
		t.Fatalf("ActiveBans = %d, want 2", m.ActiveBans)
	}
	assertGuardLookup(t, eng.antiLeech, "203.0.113.1", false)
	assertGuardLookup(t, eng.antiLeech, "203.0.113.2", true)
	assertGuardLookup(t, eng.antiLeech, "203.0.113.3", true)
	if _, exists := store.Snapshot()["203.0.113.1/32"]; exists {
		t.Fatalf("evicted over-limit ban must be deleted from store")
	}
}

func testStartupRestoreListError(t *testing.T, base time.Time) {
	t.Helper()
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()
	store.SetListErr(errors.New("sqlite busy token=secret999"))
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, logger)
	defer func() { _ = eng.Close() }()

	if m := eng.AntiLeechMetrics(); m.PersistErrorsTotal != 1 || m.ActiveBans != 0 {
		t.Fatalf("unexpected metrics after startup list failure: %+v", m)
	}
	if strings.Contains(logBuf.String(), "secret999") {
		t.Fatalf("secret leaked in startup warn log: %q", logBuf.String())
	}
	store.SetListErr(nil)
	if _, err := eng.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.44", TTL: time.Hour}); err != nil {
		t.Fatalf("ManualBanPeerContext after list failure: %v", err)
	}
	if _, ok := store.Snapshot()["203.0.113.44/32"]; !ok {
		t.Fatalf("expected persistence still functional after startup list error")
	}
}

func waitPurgeTimerArmed(t *testing.T, clk *persistFakeClock) {
	t.Helper()
	clk.WaitForPendingTimers(t, 1)
}

func waitPurgeAndDebounceTimersArmed(t *testing.T, clk *persistFakeClock) {
	t.Helper()
	clk.WaitForPendingTimers(t, 2)
}

func assertPersistDebounceCoalesce(t *testing.T, eng *Engine, clk *persistFakeClock, store *fakeAntiLeechBanStore, baseApplies int, ih [20]byte) {
	t.Helper()
	for _, ip := range []string{"203.0.113.1:6881", "203.0.113.2:6881", "203.0.113.3:6881"} {
		makeGuardConn(t, eng.antiLeech, ip, "-XL0012-", ih)
	}
	waitPurgeAndDebounceTimersArmed(t, clk)
	clk.Advance(200 * time.Millisecond)
	if store.ApplyCount() != baseApplies {
		t.Fatalf("auto-bans flushed too early before 250ms debounce: got %d, want %d", store.ApplyCount(), baseApplies)
	}

	clk.Advance(50 * time.Millisecond)
	store.WaitApplyCount(t, baseApplies+1)
	batch := store.LastBatch()
	if len(batch.Upserts) != 3 {
		t.Fatalf("expected 3 coalesced upserts in single batch, got %d (%+v)", len(batch.Upserts), batch)
	}
	snap := store.Snapshot()
	for _, pfx := range []string{"203.0.113.1/32", "203.0.113.2/32", "203.0.113.3/32"} {
		if _, ok := snap[pfx]; !ok {
			t.Fatalf("missing persisted auto-ban %s", pfx)
		}
	}
}

func assertPersistImmediateThresholdBurst(t *testing.T, eng *Engine, clk *persistFakeClock, store *fakeAntiLeechBanStore) {
	t.Helper()
	beforeBurst := store.ApplyCount()
	eng.antiLeech.mu.Lock()
	now := clk.Now()
	for i := range antiLeechPersistImmediateThreshold {
		addr := netip.AddrFrom4([4]byte{198, 51, 100, byte(i + 1)})
		pfx := netip.PrefixFrom(addr, 32)
		eng.antiLeech.insertBanLocked(pfx, AntiLeechBanEntry{
			Prefix: pfx.String(), Source: BanSourceAuto, Reason: BanReasonPeerID,
			Rule: "builtin:-XL", BannedAt: now, ExpiresAt: now.Add(time.Hour),
		}, now)
	}
	eng.antiLeech.signalPersist()
	eng.antiLeech.mu.Unlock()
	store.WaitApplyCount(t, beforeBurst+1)
	if len(store.Snapshot()) != 3+antiLeechPersistImmediateThreshold {
		t.Fatalf("expected immediate threshold flush to persist all %d bans, got %d", 3+antiLeechPersistImmediateThreshold, len(store.Snapshot()))
	}
}

func TestAntiLeechPersistAutoBanDebounceCoalesceAndEviction(t *testing.T) {
	defer verifyNoLeaks(t)
	base := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	alCfg.BanTTL = time.Hour

	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()

	eng.mu.Lock()
	hasPub := eng.publicClient != nil
	eng.mu.Unlock()
	if hasPub {
		t.Fatalf("expected publicClient == nil")
	}
	waitPurgeTimerArmed(t, clk)
	baseApplies := store.ApplyCount()
	ih := [20]byte{1}

	t.Run("coalesce_auto_bans_within_debounce_window", func(t *testing.T) {
		assertPersistDebounceCoalesce(t, eng, clk, store, baseApplies, ih)
	})

	t.Run("immediate_threshold_burst_bypasses_debounce", func(t *testing.T) {
		assertPersistImmediateThresholdBurst(t, eng, clk, store)
	})

	t.Run("evicted_victim_deleted", func(t *testing.T) {
		clk2 := newPersistFakeClock(base)
		store2 := newFakeAntiLeechBanStore()
		eng2 := newPersistTestEngine(t, clk2, store2, alCfg, nil)
		defer func() { _ = eng2.Close() }()
		eng2.antiLeech.maxBanEntries = 2
		clk2.WaitForPendingTimers(t, 1)

		if _, err := eng2.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.10", TTL: 10 * time.Second}); err != nil {
			t.Fatalf("ban 10: %v", err)
		}
		if _, err := eng2.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.11", TTL: 30 * time.Second}); err != nil {
			t.Fatalf("ban 11: %v", err)
		}
		beforeEvict := store2.ApplyCount()
		makeGuardConn(t, eng2.antiLeech, "203.0.113.12:6881", "-XL0012-", ih)
		clk2.WaitForPendingTimers(t, 2)
		clk2.Advance(defaultAntiLeechPersistDebounce)
		store2.WaitApplyCount(t, beforeEvict+1)

		snap2 := store2.Snapshot()
		if _, exists := snap2["203.0.113.10/32"]; exists {
			t.Fatalf("evicted victim 203.0.113.10/32 must be deleted from store")
		}
		if _, ok := snap2["203.0.113.11/32"]; !ok {
			t.Fatalf("203.0.113.11/32 must remain in store")
		}
		if _, ok := snap2["203.0.113.12/32"]; !ok {
			t.Fatalf("203.0.113.12/32 must be upserted in store")
		}
	})
}

func TestAntiLeechPersistManualSyncAndNoStaleOverwriteRace(t *testing.T) {
	defer verifyNoLeaks(t)
	base := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()
	clk.WaitForPendingTimers(t, 1)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := eng.ManualBanPeerContext(canceledCtx, ManualBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ManualBanPeerContext err = %v, want context.Canceled", err)
	}
	if _, err := eng.UnbanPeerContext(canceledCtx, "203.0.113.1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled UnbanPeerContext err = %v, want context.Canceled", err)
	}

	var nilCtx context.Context
	if _, err := eng.ManualBanPeerContext(nilCtx, ManualBanRequest{Prefix: "203.0.113.1", TTL: time.Hour}); err != nil {
		t.Fatalf("ManualBanPeerContext(nil): %v", err)
	}
	if _, ok := store.Snapshot()["203.0.113.1/32"]; !ok {
		t.Fatalf("ManualBanPeerContext must persist synchronously")
	}

	if _, err := eng.ManualBanPeer(ManualBanRequest{Prefix: "203.0.113.2", TTL: time.Hour}); err != nil {
		t.Fatalf("ManualBanPeer: %v", err)
	}
	if _, ok := store.Snapshot()["203.0.113.2/32"]; !ok {
		t.Fatalf("legacy ManualBanPeer must persist synchronously")
	}
	if removed, err := eng.UnbanPeerContext(context.Background(), "203.0.113.1"); !removed || err != nil {
		t.Fatalf("UnbanPeerContext = (%v, %v), want (true, nil)", removed, err)
	}
	if _, exists := store.Snapshot()["203.0.113.1/32"]; exists {
		t.Fatalf("UnbanPeerContext must delete synchronously")
	}
	if cleared := eng.ClearAntiLeechBansContext(context.Background()); cleared != 1 {
		t.Fatalf("ClearAntiLeechBansContext = %d, want 1", cleared)
	}
	if len(store.Snapshot()) != 0 {
		t.Fatalf("ClearAntiLeechBansContext must clear store synchronously, got %+v", store.Snapshot())
	}

	store.Seed(AntiLeechBanEntry{
		Prefix: "203.0.113.99/32", Source: BanSourceAuto, Reason: BanReasonPeerID,
		Rule: "builtin:-XL", BannedAt: base, ExpiresAt: base.Add(time.Hour),
	})
	if cleared := eng.ClearAntiLeechBans(); cleared != 0 {
		t.Fatalf("ClearAntiLeechBans on empty memory = %d, want 0", cleared)
	}
	if len(store.Snapshot()) != 0 {
		t.Fatalf("ClearAntiLeechBans on empty memory must still emit ClearAll to store")
	}

	assertNoStaleAutoOverwriteUnbanRaces(t, base)
}

func assertNoStaleAutoOverwriteUnbanRaces(t *testing.T, base time.Time) {
	t.Helper()
	t.Run("unban_before_debounce", func(t *testing.T) {
		assertUnbanBeforeDebounceNoStaleUpsert(t, base)
	})
	t.Run("unban_during_inflight_write", func(t *testing.T) {
		assertUnbanDuringInFlightWriteNoStaleOverwrite(t, base)
	})
}

func assertUnbanBeforeDebounceNoStaleUpsert(t *testing.T, base time.Time) {
	t.Helper()
	ih := [20]byte{2}
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()
	clk.WaitForPendingTimers(t, 1)

	makeGuardConn(t, eng.antiLeech, "203.0.113.40:6881", "-XL0012-", ih)
	clk.WaitForPendingTimers(t, 2)
	if removed, err := eng.UnbanPeerContext(context.Background(), "203.0.113.40"); !removed || err != nil {
		t.Fatalf("UnbanPeerContext before debounce = (%v, %v)", removed, err)
	}
	clk.Advance(defaultAntiLeechPersistDebounce)
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	if _, exists := store.Snapshot()["203.0.113.40/32"]; exists {
		t.Fatalf("stale auto-ban must not resurrect unbanned peer")
	}
}

func assertUnbanDuringInFlightWriteNoStaleOverwrite(t *testing.T, base time.Time) {
	t.Helper()
	ih := [20]byte{2}
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()
	clk.WaitForPendingTimers(t, 1)

	inFlight := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer closeRelease()

	var hookOnce sync.Once
	store.SetApplyHook(func(hookCtx context.Context, batch AntiLeechBanBatch) error {
		if len(batch.Upserts) > 0 && batch.Upserts[0].Prefix == "203.0.113.50/32" {
			var hookErr error
			hookOnce.Do(func() {
				close(inFlight)
				select {
				case <-release:
				case <-hookCtx.Done():
					hookErr = hookCtx.Err()
				}
			})
			return hookErr
		}
		return nil
	})
	defer store.SetApplyHook(nil)

	makeGuardConn(t, eng.antiLeech, "203.0.113.50:6881", "-XL0012-", ih)
	clk.WaitForPendingTimers(t, 2)
	clk.Advance(defaultAntiLeechPersistDebounce)
	<-inFlight

	unbanDone := make(chan error, 1)
	unbanNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		closeRelease()
		_ = unbanNursery.Close()
	}()
	if err := unbanNursery.Go(func(gCtx context.Context) error {
		removed, unbanErr := eng.UnbanPeerContext(gCtx, "203.0.113.50")
		if unbanErr == nil && !removed {
			unbanErr = errors.New("expected removed=true")
		}
		unbanDone <- unbanErr
		return nil
	}); err != nil {
		t.Fatalf("unbanNursery.Go: %v", err)
	}

	waitCondition(t, 5*time.Second, "in-memory unban completes while store write is blocked", func() bool {
		_, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.50"))
		return !blocked
	})
	closeRelease()
	if err := <-unbanDone; err != nil {
		t.Fatalf("concurrent UnbanPeerContext: %v", err)
	}
	if _, exists := store.Snapshot()["203.0.113.50/32"]; exists {
		t.Fatalf("stale in-flight auto-ban overwrote concurrent unban in store")
	}
}

func TestAntiLeechPersistPeriodicPurgeAndLazyExpiry(t *testing.T) {
	defer verifyNoLeaks(t)
	base := time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC)
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()
	clk.WaitForPendingTimers(t, 1)

	if _, err := eng.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.10", TTL: time.Minute}); err != nil {
		t.Fatalf("ManualBanPeerContext: %v", err)
	}
	if _, err := eng.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.11", TTL: 10 * time.Minute}); err != nil {
		t.Fatalf("ManualBanPeerContext: %v", err)
	}
	beforePurge := store.ApplyCount()
	clk.Advance(defaultAntiLeechPersistPurgeInterval)
	store.WaitApplyCount(t, beforePurge+1)
	clk.WaitForPendingTimers(t, 1)

	snap := store.Snapshot()
	if _, exists := snap["203.0.113.10/32"]; exists {
		t.Fatalf("5m periodic purge must delete expired ban from store")
	}
	if _, ok := snap["203.0.113.11/32"]; !ok {
		t.Fatalf("unexpired ban must survive 5m periodic purge")
	}

	if _, err := eng.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.12", TTL: 10 * time.Second}); err != nil {
		t.Fatalf("ManualBanPeerContext short: %v", err)
	}
	clk.Advance(10 * time.Second)
	beforeLazy := store.ApplyCount()
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.12")); blocked {
		t.Fatalf("expired ban must return false on Lookup")
	}
	clk.WaitForPendingTimers(t, 2)
	clk.Advance(defaultAntiLeechPersistDebounce)
	store.WaitApplyCount(t, beforeLazy+1)
	if _, exists := store.Snapshot()["203.0.113.12/32"]; exists {
		t.Fatalf("lazy expiry must trigger debounced DB purge")
	}
}

func TestAntiLeechPersistWriteErrorRetryConvergence(t *testing.T) {
	defer verifyNoLeaks(t)
	base := time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC)
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, logger)
	defer func() { _ = eng.Close() }()
	clk.WaitForPendingTimers(t, 1)

	store.SetFailNextApplies(2, errors.New("sqlite locked password=topsecret"))
	if _, err := eng.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.60", TTL: time.Hour}); err != nil {
		t.Fatalf("ManualBanPeerContext: %v", err)
	}
	if m := eng.AntiLeechMetrics(); m.PersistErrorsTotal != 1 || m.ActiveBans != 1 {
		t.Fatalf("expected 1 persist error and active ban retained, got %+v", m)
	}
	if _, exists := store.Snapshot()["203.0.113.60/32"]; exists {
		t.Fatalf("failed write must not appear in store yet")
	}
	if strings.Contains(logBuf.String(), "topsecret") {
		t.Fatalf("secret leaked in persist error warning: %q", logBuf.String())
	}

	clk.WaitForPendingTimers(t, 2)
	afterFirstFail := store.ApplyCount()
	clk.Advance(defaultAntiLeechPersistDebounce)
	store.WaitApplyCount(t, afterFirstFail+1)
	waitCondition(t, 5*time.Second, "PersistErrorsTotal reaches 2", func() bool {
		return eng.AntiLeechMetrics().PersistErrorsTotal == 2
	})

	clk.WaitForTimerWithin(t, 2*defaultAntiLeechPersistDebounce)
	makeGuardConn(t, eng.antiLeech, "203.0.113.61:6881", "-XL0012-", [20]byte{3})
	afterSecondFail := store.ApplyCount()
	clk.Advance(defaultAntiLeechPersistDebounce)
	if store.ApplyCount() != afterSecondFail {
		t.Fatalf("2nd retry fired too early at 250ms instead of 500ms backoff: got %d, want %d", store.ApplyCount(), afterSecondFail)
	}
	clk.Advance(defaultAntiLeechPersistDebounce)
	store.WaitApplyCount(t, afterSecondFail+1)
	waitCondition(t, 5*time.Second, "lastFlushFailed cleared after recovery", func() bool {
		return !eng.antiLeech.lastFlushFailed.Load()
	})

	snap := store.Snapshot()
	if _, ok := snap["203.0.113.60/32"]; !ok {
		t.Fatalf("retried manual ban missing after recovery")
	}
	if _, ok := snap["203.0.113.61/32"]; !ok {
		t.Fatalf("concurrent auto-ban missing after recovery")
	}

	assertDirtyClearRetryAndSyncRecoveryBackoffReset(t, eng, clk, store)
}

func assertDirtyClearRetryAndSyncRecoveryBackoffReset(
	t *testing.T,
	eng *Engine,
	clk *persistFakeClock,
	store *fakeAntiLeechBanStore,
) {
	t.Helper()
	store.SetFailNextApplies(1, errors.New("io err"))
	if cleared := eng.ClearAntiLeechBansContext(context.Background()); cleared != 2 {
		t.Fatalf("ClearAntiLeechBansContext = %d, want 2", cleared)
	}
	if m := eng.AntiLeechMetrics(); m.PersistErrorsTotal != 3 {
		t.Fatalf("PersistErrorsTotal = %d, want 3", m.PersistErrorsTotal)
	}
	makeGuardConn(t, eng.antiLeech, "203.0.113.62:6881", "-XL0012-", [20]byte{3})
	clk.WaitForPendingTimers(t, 2)
	afterClearFail := store.ApplyCount()
	clk.Advance(defaultAntiLeechPersistDebounce)
	store.WaitApplyCount(t, afterClearFail+1)
	waitCondition(t, 5*time.Second, "lastFlushFailed cleared after dirtyClear retry", func() bool {
		return !eng.antiLeech.lastFlushFailed.Load()
	})

	snap := store.Snapshot()
	if len(snap) != 1 || snap["203.0.113.62/32"].Prefix != "203.0.113.62/32" {
		t.Fatalf("expected store converged to only 203.0.113.62/32 after dirtyClear retry, got %+v", snap)
	}
	if !store.LastBatch().ClearAll {
		t.Fatalf("expected ClearAll=true on dirtyClear retry batch")
	}

	store.SetFailNextApplies(3, errors.New("transient"))
	mustManualBan(t, eng, ManualBanRequest{Prefix: "203.0.113.63", TTL: time.Hour})
	clk.WaitForPendingTimers(t, 2)
	c1 := store.ApplyCount()
	clk.Advance(defaultAntiLeechPersistDebounce)
	store.WaitApplyCount(t, c1+1)
	waitCondition(t, 5*time.Second, "worker retry 1 recorded", func() bool { return eng.AntiLeechMetrics().PersistErrorsTotal == 5 })
	clk.WaitForPendingTimers(t, 2)
	c2 := store.ApplyCount()
	clk.Advance(2 * defaultAntiLeechPersistDebounce)
	store.WaitApplyCount(t, c2+1)
	waitCondition(t, 5*time.Second, "worker retry 2 recorded", func() bool { return eng.AntiLeechMetrics().PersistErrorsTotal == 6 })
	clk.WaitForPendingTimers(t, 2)

	mustManualBan(t, eng, ManualBanRequest{Prefix: "203.0.113.64", TTL: time.Hour})
	if eng.antiLeech.lastFlushFailed.Load() {
		t.Fatalf("expected lastFlushFailed == false after sync flush recovery")
	}
	beforeAuto := store.ApplyCount()
	makeGuardConn(t, eng.antiLeech, "203.0.113.65:6881", "-XL0012-", [20]byte{3})
	clk.WaitForTimerWithin(t, defaultAntiLeechPersistDebounce)
	clk.Advance(defaultAntiLeechPersistDebounce)
	store.WaitApplyCount(t, beforeAuto+1)
	if _, ok := store.Snapshot()["203.0.113.65/32"]; !ok {
		t.Fatalf("auto-ban must flush at 250ms after sync-recovery backoff reset (not blocked behind stale 1s timer)")
	}
}

func TestAntiLeechPersistHotReloadTransitions(t *testing.T) {
	defer verifyNoLeaks(t)
	base := time.Date(2026, 6, 1, 17, 0, 0, 0, time.UTC)
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	alCfg.IgnorePrivateIPs = false
	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()
	clk.WaitForPendingTimers(t, 1)

	if _, err := eng.ManualBanPeerContext(context.Background(), ManualBanRequest{Prefix: "203.0.113.1", TTL: time.Hour}); err != nil {
		t.Fatalf("ban .1: %v", err)
	}
	makeGuardConn(t, eng.antiLeech, "203.0.113.2:6881", "-XL0012-", [20]byte{4})

	upd := RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}
	upd.AntiLeech.Enabled = false
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("UpdateConfig disable: %v", err)
	}
	if eng.AntiLeechMetrics().ActiveBans != 0 {
		t.Fatalf("expected 0 active bans when disabled")
	}
	if snap := store.Snapshot(); len(snap) != 2 {
		t.Fatalf("disable must flush pending bans and keep DB history, got %+v", snap)
	}

	beforeReenableMetrics := eng.AntiLeechMetrics()
	upd.AntiLeech.Enabled = true
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("UpdateConfig re-enable: %v", err)
	}
	afterReenableMetrics := eng.AntiLeechMetrics()
	if afterReenableMetrics.ActiveBans != 2 || afterReenableMetrics.BansManual != beforeReenableMetrics.BansManual || afterReenableMetrics.BansPeerID != beforeReenableMetrics.BansPeerID {
		t.Fatalf("re-enable must restore both bans without bumping counters: before=%+v after=%+v", beforeReenableMetrics, afterReenableMetrics)
	}

	upd = assertPersistBansToggleMerge(t, eng, clk, store, upd)
	assertAllowlistWideningDBCleanup(t, eng, clk, store, upd)
}

func assertPersistBansToggleMerge(
	t *testing.T,
	eng *Engine,
	clk *persistFakeClock,
	store *fakeAntiLeechBanStore,
	upd RuntimeConfigUpdate,
) RuntimeConfigUpdate {
	t.Helper()
	makeGuardConn(t, eng.antiLeech, "203.0.113.3:6881", "-XL0012-", [20]byte{4})
	upd.AntiLeech.PersistBans = false
	res, err := eng.UpdateConfig(upd)
	if err != nil {
		t.Fatalf("UpdateConfig persist_bans=false: %v", err)
	}
	if !slices.Contains(res.Applied, keyBTAntiLeechPersistBans) {
		t.Fatalf("expected %s in Applied, got %+v", keyBTAntiLeechPersistBans, res)
	}
	if len(store.Snapshot()) != 3 || eng.AntiLeechMetrics().ActiveBans != 3 {
		t.Fatalf("persist_bans=false must flush pending and keep in-memory bans: db=%d mem=%d", len(store.Snapshot()), eng.AntiLeechMetrics().ActiveBans)
	}

	clk.Advance(time.Second)
	mustManualBan(t, eng, ManualBanRequest{Prefix: "203.0.113.4", TTL: time.Hour, Reason: "mem-only"})
	mustManualBan(t, eng, ManualBanRequest{Prefix: "203.0.113.1", TTL: 2 * time.Hour, Reason: "mem-newer"})
	mustManualBan(t, eng, ManualBanRequest{Prefix: "203.0.113.5", TTL: time.Hour, Reason: "mem-older"})
	mustManualBan(t, eng, ManualBanRequest{Prefix: "203.0.113.8", TTL: time.Hour, Reason: "tie-shorter"})
	tieBannedAt := clk.Now()
	if _, exists := store.Snapshot()["203.0.113.4/32"]; exists {
		t.Fatalf("memory-only ban while persist_bans=false must not write to store")
	}

	clk.Advance(9 * time.Second)
	now := clk.Now()
	store.Seed(
		AntiLeechBanEntry{
			Prefix: "203.0.113.5/32", Source: BanSourceManual, Reason: BanReasonManual,
			Rule: "db-newer", BannedAt: now, ExpiresAt: now.Add(3 * time.Hour),
		},
		AntiLeechBanEntry{
			Prefix: "203.0.113.8/32", Source: BanSourceManual, Reason: BanReasonManual,
			Rule: "tie-longer", BannedAt: tieBannedAt, ExpiresAt: tieBannedAt.Add(4 * time.Hour),
		},
		AntiLeechBanEntry{
			Prefix: "203.0.113.6/32", Source: BanSourceAuto, Reason: BanReasonPeerID,
			Rule: "builtin:-XL", BannedAt: now, ExpiresAt: now.Add(time.Hour),
		},
		AntiLeechBanEntry{
			Prefix: "203.0.113.7/32", Source: BanSourceManual, Reason: BanReasonManual,
			Rule: "will-be-exempt", BannedAt: now, ExpiresAt: now.Add(time.Hour),
		},
	)

	upd.AntiLeech.PersistBans = true
	upd.AntiLeech.AllowedCIDRs = []string{"203.0.113.7/32"}
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("UpdateConfig persist_bans=true: %v", err)
	}
	dbSnap := store.Snapshot()
	if dbSnap["203.0.113.1/32"].Rule != "mem-newer" {
		t.Fatalf("newer in-memory .1 must win and sync to DB, got %+v", dbSnap["203.0.113.1/32"])
	}
	if _, ok := dbSnap["203.0.113.4/32"]; !ok {
		t.Fatalf("in-memory .4 must sync to DB when persist_bans turns true")
	}
	if _, exists := dbSnap["203.0.113.7/32"]; exists {
		t.Fatalf("allowlisted .7 must be deleted from DB on persist_bans=true")
	}
	memByPrefix := make(map[string]AntiLeechBanEntry)
	for _, b := range eng.AntiLeechBans().Bans {
		memByPrefix[b.Prefix] = b
	}
	if memByPrefix["203.0.113.5/32"].Rule != "db-newer" || memByPrefix["203.0.113.6/32"].Prefix == "" || memByPrefix["203.0.113.8/32"].Rule != "tie-longer" {
		t.Fatalf("unexpected merged in-memory bans: %+v", memByPrefix)
	}
	return upd
}

func assertAllowlistWideningDBCleanup(
	t *testing.T,
	eng *Engine,
	clk *persistFakeClock,
	store *fakeAntiLeechBanStore,
	upd RuntimeConfigUpdate,
) {
	t.Helper()
	mustManualBan(t, eng, ManualBanRequest{Prefix: "192.168.10.1", TTL: time.Hour})
	upd.AntiLeech.AllowedCIDRs = []string{"203.0.113.7/32", "203.0.113.6/32"}
	upd.AntiLeech.IgnorePrivateIPs = true
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("UpdateConfig widen allowlist & ignorePrivate: %v", err)
	}
	dbSnap := store.Snapshot()
	if _, exists := dbSnap["203.0.113.6/32"]; exists {
		t.Fatalf("allowlist-widened .6 must be deleted from DB")
	}
	if _, exists := dbSnap["192.168.10.1/32"]; exists {
		t.Fatalf("private IP pruned by IgnorePrivateIPs=true must be deleted from DB")
	}
	eng2 := newPersistTestEngine(t, clk, store, upd.AntiLeech, nil)
	defer func() { _ = eng2.Close() }()
	assertGuardLookup(t, eng2.antiLeech, "203.0.113.6", false)
	assertGuardLookup(t, eng2.antiLeech, "192.168.10.1", false)
	assertGuardLookup(t, eng2.antiLeech, "203.0.113.4", true)
}

func mustManualBan(t *testing.T, eng *Engine, req ManualBanRequest) {
	t.Helper()
	if _, err := eng.ManualBanPeerContext(context.Background(), req); err != nil {
		t.Fatalf("ManualBanPeerContext(%s): %v", req.Prefix, err)
	}
}

func TestAntiLeechPersistCloseFlushAndConcurrentRace(t *testing.T) {
	defer verifyNoLeaks(t)
	base := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)

	t.Run("close_final_flush", func(t *testing.T) { testCloseFinalFlush(t, base) })
	t.Run("concurrent_ops_and_close_race", testConcurrentPersistOpsAndCloseRace)
	t.Run("no_store_io_after_close_returns", testNoStoreIOAfterCloseReturns)
}

func testCloseFinalFlush(t *testing.T, base time.Time) {
	t.Helper()
	clk := newPersistFakeClock(base)
	store := newFakeAntiLeechBanStore()
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true

	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	clk.WaitForPendingTimers(t, 1)

	makeGuardConn(t, eng.antiLeech, "203.0.113.80:6881", "-XL0012-", [20]byte{5})
	if err := eng.CloseContext(context.Background()); err != nil {
		t.Fatalf("CloseContext: %v", err)
	}
	if _, ok := store.Snapshot()["203.0.113.80/32"]; !ok {
		t.Fatalf("CloseContext must flush pending dirty auto-ban before returning")
	}

	eng2 := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng2.Close() }()
	assertGuardLookup(t, eng2.antiLeech, "203.0.113.80", true)
}

func testConcurrentPersistOpsAndCloseRace(t *testing.T) {
	clk := sys.NewRealClock()
	store := newFakeAntiLeechBanStore()
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true

	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	baseUpd := RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error { return hammerPersistConfigUpdates(eng, baseUpd) })
		_ = n.Go(func(gCtx context.Context) error { return hammerPersistManualOps(gCtx, eng) })
		_ = n.Go(func(gCtx context.Context) error { return hammerPersistReadAndClear(gCtx, eng) })
		_ = n.Go(func(gCtx context.Context) error { return eng.CloseContext(gCtx) })
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent race stress err: %v", err)
	}
}

func hammerPersistConfigUpdates(eng *Engine, baseUpd RuntimeConfigUpdate) error {
	for i := range 25 {
		u := baseUpd
		u.AntiLeech.Enabled = i%3 != 0
		u.AntiLeech.PersistBans = i%2 == 0
		if i%4 == 0 {
			u.AntiLeech.AllowedCIDRs = []string{"203.0.113.200/32"}
		} else {
			u.AntiLeech.AllowedCIDRs = nil
		}
		_, _ = eng.UpdateConfig(u)
	}
	return nil
}

func hammerPersistManualOps(ctx context.Context, eng *Engine) error {
	for i := range 30 {
		ip := fmt.Sprintf("203.0.113.%d", 100+(i%10))
		_, _ = eng.ManualBanPeerContext(ctx, ManualBanRequest{Prefix: ip, TTL: time.Minute})
		if i%3 == 0 {
			_, _ = eng.UnbanPeerContext(ctx, ip)
		}
	}
	return nil
}

func hammerPersistReadAndClear(ctx context.Context, eng *Engine) error {
	for i := range 20 {
		_ = eng.AntiLeechBans()
		_ = eng.AntiLeechMetrics()
		if i%5 == 0 {
			_ = eng.ClearAntiLeechBansContext(ctx)
		}
	}
	return nil
}

func testNoStoreIOAfterCloseReturns(t *testing.T) {
	clk := newPersistFakeClock(time.Date(2026, 6, 1, 19, 0, 0, 0, time.UTC))
	store := newFakeAntiLeechBanStore()
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	eng := newPersistTestEngine(t, clk, store, alCfg, nil)
	defer func() { _ = eng.Close() }()

	inFlight := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer closeRelease()

	var hookOnce sync.Once
	store.SetApplyHook(func(hookCtx context.Context, _ AntiLeechBanBatch) error {
		var hookErr error
		hookOnce.Do(func() {
			close(inFlight)
			select {
			case <-release:
			case <-hookCtx.Done():
				hookErr = hookCtx.Err()
			}
		})
		return hookErr
	})
	defer store.SetApplyHook(nil)

	err := conc.RunWait(context.Background(), func(runCtx context.Context, n *conc.Nursery) error {
		defer closeRelease()
		_ = n.Go(func(gCtx context.Context) error {
			_, _ = eng.ManualBanPeerContext(gCtx, ManualBanRequest{Prefix: "203.0.113.91", TTL: time.Hour})
			return nil
		})
		<-inFlight
		closeDone := make(chan error, 1)
		_ = n.Go(func(gCtx context.Context) error {
			cErr := eng.CloseContext(gCtx)
			store.closedFence.Store(true)
			closeDone <- cErr
			return nil
		})
		waitCondition(t, 5*time.Second, "CloseContext marks engine closed while waiting on persistMu", func() bool {
			return eng.closed.Load()
		})
		closeRelease()
		if cErr := <-closeDone; cErr != nil {
			return cErr
		}
		eng.flushAntiLeechBansSync(runCtx)
		_, _ = eng.ManualBanPeerContext(runCtx, ManualBanRequest{Prefix: "203.0.113.92", TTL: time.Hour})
		_, _ = eng.UnbanPeerContext(runCtx, "203.0.113.91")
		_ = eng.ClearAntiLeechBansContext(runCtx)
		return nil
	})
	if err != nil {
		t.Fatalf("deterministic post-close fence test err: %v", err)
	}
	if got := store.postCloseCalls.Load(); got != 0 {
		t.Fatalf("banStore received %d call(s) after CloseContext returned, want 0", got)
	}

	for range 5 {
		runNoPostCloseStoreIOStressRound(t, alCfg)
	}
}

func runNoPostCloseStoreIOStressRound(t *testing.T, alCfg AntiLeechConfig) {
	t.Helper()
	store := newFakeAntiLeechBanStore()
	eng := newPersistTestEngine(t, sys.NewRealClock(), store, alCfg, nil)
	baseUpd := RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error { return hammerPersistConfigUpdates(eng, baseUpd) })
		_ = n.Go(func(gCtx context.Context) error { return hammerPersistManualOps(gCtx, eng) })
		_ = n.Go(func(gCtx context.Context) error { return hammerPersistReadAndClear(gCtx, eng) })
		_ = n.Go(func(gCtx context.Context) error {
			cErr := eng.CloseContext(gCtx)
			store.closedFence.Store(true)
			return cErr
		})
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent post-close fence round err: %v", err)
	}
	if got := store.postCloseCalls.Load(); got != 0 {
		t.Fatalf("banStore received %d call(s) after CloseContext returned, want 0", got)
	}
}

func TestAntiLeechPersistBEP27PrivateTorrentExemptWithRestoredBan(t *testing.T) {
	defer verifyNoLeaks(t)
	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlPrivDir := mustTestDir(t, t.TempDir())
	dlPubDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(32*1024, 0x6A)
	privBuilt := buildTestTorrent(t, fs, seedDir, "private-restored.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL("passkey=ptsecret"), true)
	pubBuilt := buildTestTorrent(t, fs, seedDir, "public-restored.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	privSeederCl, _, cleanupPrivSeeder := newLoopbackSeederWithIdentity(t, fs, seedDir, privBuilt, "-XL0012-", "XunLei 11")
	defer cleanupPrivSeeder()
	pubSeederCl, _, cleanupPubSeeder := newLoopbackPeerWithIdentity(t, fs, seedDir, pubBuilt, "-UT3550-", "Normal/1.0", false)
	defer cleanupPubSeeder()

	store := newFakeAntiLeechBanStore()
	now := time.Now().UTC()
	store.Seed(AntiLeechBanEntry{
		Prefix:    "127.0.0.1/32",
		Source:    BanSourceManual,
		Reason:    BanReasonManual,
		Rule:      "persisted-loopback-ban",
		BannedAt:  now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
	})

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.PersistBans = true
	alCfg.IgnorePrivateIPs = false
	eng, err := NewEngine(Config{
		FS:                      fs,
		Clock:                   sys.NewRealClock(),
		ListenHost:              "127.0.0.1",
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
		AntiLeech:               alCfg,
		AntiLeechBanStore:       store,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if m := eng.AntiLeechMetrics(); m.ActiveBans != 1 {
		t.Fatalf("expected 1 restored ban, got %+v", m)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("127.0.0.1")); !blocked {
		t.Fatalf("expected restored 127.0.0.1/32 ban active in guard")
	}

	privTask := makeTestBTTask(t, dlPrivDir, algebraic.None[pathalgDirAlias](), task.StateResolving, privBuilt.metaBlob, nil)
	privCB := newRecordingCallbacks(fs, dlPrivDir, dlPrivDir, true)
	privSess, err := eng.Start(context.Background(), privTask, defaultTestEffectiveOptions(), privCB)
	if err != nil {
		t.Fatalf("Engine.Start(private): %v", err)
	}
	privCB.bindSession(privSess)
	defer func() { _ = privSess.Cancel(context.Background()) }()

	waitCondition(t, 5*time.Second, "private torrent registered", func() bool {
		eng.mu.Lock()
		cl := eng.privateClient
		eng.mu.Unlock()
		if cl == nil {
			return false
		}
		tor, ok := cl.Torrent(privBuilt.infoHash)
		if !ok {
			return false
		}
		tor.AddPeers([]torrent.PeerInfo{{Addr: stubRemoteAddr("127.0.0.1:" + strconv.Itoa(privSeederCl.LocalPort()))}})
		return true
	})
	privCB.waitCompleted(t, 1, 15*time.Second)

	meta, ok := privCB.lastMeta()
	if !ok || len(meta.Files) != 1 {
		t.Fatalf("unexpected private metadata: ok=%v meta=%+v", ok, meta)
	}
	gotSHA, gotSize := readScopedFileSHA256(t, fs, dlPrivDir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSHA != privBuilt.digests["private-restored.bin"] {
		t.Fatalf("private torrent downloaded payload mismatch")
	}

	pubTask := makeTestBTTask(t, dlPubDir, algebraic.None[pathalgDirAlias](), task.StateResolving, pubBuilt.metaBlob, nil)
	pubCB := newRecordingCallbacks(fs, dlPubDir, dlPubDir, true)
	pubSess, err := eng.Start(context.Background(), pubTask, defaultTestEffectiveOptions(), pubCB)
	if err != nil {
		t.Fatalf("Engine.Start(public): %v", err)
	}
	defer func() { _ = pubSess.Cancel(context.Background()) }()

	beforeBlocked := eng.AntiLeechMetrics().BlockedConnectionsTotal
	waitCondition(t, 5*time.Second, "public torrent registered", func() bool {
		eng.mu.Lock()
		cl := eng.publicClient
		eng.mu.Unlock()
		if cl == nil {
			return false
		}
		tor, ok := cl.Torrent(pubBuilt.infoHash)
		if !ok {
			return false
		}
		tor.AddPeers([]torrent.PeerInfo{{Addr: stubRemoteAddr("127.0.0.1:" + strconv.Itoa(pubSeederCl.LocalPort()))}})
		return true
	})
	waitCondition(t, 5*time.Second, "public peer blocked by restored ban", func() bool {
		return eng.AntiLeechMetrics().BlockedConnectionsTotal > beforeBlocked
	})
}
