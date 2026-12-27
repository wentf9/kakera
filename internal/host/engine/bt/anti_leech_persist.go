package bt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultAntiLeechPersistTimeout       = 5 * time.Second
	defaultAntiLeechPersistDebounce      = 250 * time.Millisecond
	defaultAntiLeechPersistPurgeInterval = 5 * time.Minute
	defaultAntiLeechPersistMaxBackoff    = 30 * time.Second
	antiLeechPersistImmediateThreshold   = 64
	minDirtyPrefixCoalesceLimit          = 1024
)

type AntiLeechBanBatch struct {
	ClearAll    bool
	PurgeBefore time.Time
	Deletes     []string
	Upserts     []AntiLeechBanEntry
}

type AntiLeechBanStore interface {
	ListActiveBans(ctx context.Context, now time.Time, limit int) ([]AntiLeechBanEntry, error)
	ApplyBanBatch(ctx context.Context, batch AntiLeechBanBatch) (int64, error)
}

type dirtyBanSnapshot struct {
	clear    bool
	purge    bool
	prefixes map[netip.Prefix]struct{}
}

type malformedRestoredBan struct {
	index  int
	prefix string
	err    error
}

type restoredBanCandidate struct {
	entry       AntiLeechBanEntry
	needsWrite  bool
	existedInDB bool
}

func isBanPrefixExempt(pfx netip.Prefix, ignorePrivate bool, rules *compiledAntiLeechRules) bool {
	return (ignorePrivate && isPrivateOrLocal(pfx.Addr())) || rules.prefixCoveredByAllowed(pfx)
}

func (g *antiLeechGuard) shouldTrackDirtyLocked() bool {
	return g.hasBanStore && g.enabled && g.cfg.PersistBans
}

func (g *antiLeechGuard) signalPersist() {
	if !g.IsValid() || !g.hasBanStore {
		return
	}
	select {
	case g.persistCh <- struct{}{}:
	default:
	}
}

func (g *antiLeechGuard) markDirtyPrefixLocked(pfx netip.Prefix) {
	if g.shouldTrackDirtyLocked() {
		g.recordDirtyPrefixLocked(pfx)
	}
}

func (g *antiLeechGuard) recordDirtyPrefixLocked(pfx netip.Prefix) {
	if !g.hasBanStore || !pfx.IsValid() || g.dirtyClear {
		return
	}
	if g.dirtyPrefixes == nil {
		g.dirtyPrefixes = make(map[netip.Prefix]struct{})
	}
	g.dirtyPrefixes[pfx] = struct{}{}
	if len(g.dirtyPrefixes) > max(g.maxBanEntries*4, minDirtyPrefixCoalesceLimit) {
		g.dirtyClear = true
		g.dirtyPurgeExpired = false
		clear(g.dirtyPrefixes)
	}
}

func (g *antiLeechGuard) markDirtyPurgeExpiredLocked() {
	if g.shouldTrackDirtyLocked() && !g.dirtyClear {
		g.dirtyPurgeExpired = true
	}
}

func (g *antiLeechGuard) markDirtyClearLocked() {
	if !g.shouldTrackDirtyLocked() {
		return
	}
	g.dirtyClear = true
	g.dirtyPurgeExpired = false
	clear(g.dirtyPrefixes)
}

func (g *antiLeechGuard) dirtySummary() (dirty, immediate bool) {
	if !g.IsValid() || !g.hasBanStore {
		return false, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	dirty = g.dirtyClear || g.dirtyPurgeExpired || len(g.dirtyPrefixes) > 0
	immediate = g.dirtyClear || len(g.dirtyPrefixes) >= antiLeechPersistImmediateThreshold
	return dirty, immediate
}

func (g *antiLeechGuard) takeDirtyBatchLocked() (AntiLeechBanBatch, dirtyBanSnapshot, bool) {
	if !g.dirtyClear && !g.dirtyPurgeExpired && len(g.dirtyPrefixes) == 0 {
		return AntiLeechBanBatch{}, dirtyBanSnapshot{}, false
	}
	now := g.clock.Now()
	snap := dirtyBanSnapshot{clear: g.dirtyClear, purge: g.dirtyPurgeExpired, prefixes: g.dirtyPrefixes}
	g.dirtyClear, g.dirtyPurgeExpired, g.dirtyPrefixes = false, false, nil

	var batch AntiLeechBanBatch
	if snap.clear {
		batch.ClearAll = true
		g.purgeExpiredBansWithoutDirtyLocked(now)
		if len(g.bans) > 0 {
			batch.Upserts = make([]AntiLeechBanEntry, 0, len(g.bans))
			for _, entry := range g.bans {
				batch.Upserts = append(batch.Upserts, normalizeOutboundBanEntry(entry))
			}
			sortBanEntriesByPrefix(batch.Upserts)
		}
		return batch, snap, true
	}
	if snap.purge {
		g.purgeExpiredBansWithoutDirtyLocked(now)
		if nowUTC := now.UTC(); nowUTC.UnixMilli() > 0 {
			batch.PurgeBefore = nowUTC
		}
	}
	for pfx := range snap.prefixes {
		if entry, exists := g.bans[pfx]; exists && now.Before(entry.ExpiresAt) {
			batch.Upserts = append(batch.Upserts, normalizeOutboundBanEntry(entry))
		} else {
			if exists {
				delete(g.bans, pfx)
			}
			batch.Deletes = append(batch.Deletes, pfx.String())
		}
	}
	slices.Sort(batch.Deletes)
	sortBanEntriesByPrefix(batch.Upserts)
	return batch, snap, batch.ClearAll || !batch.PurgeBefore.IsZero() || len(batch.Deletes) > 0 || len(batch.Upserts) > 0
}

func (g *antiLeechGuard) restoreDirtyBatch(snap dirtyBanSnapshot, countErr bool) {
	if !g.IsValid() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if countErr {
		g.persistErrorsTotal++
	}
	if !g.shouldTrackDirtyLocked() {
		return
	}
	if snap.clear {
		g.dirtyClear, g.dirtyPurgeExpired = true, false
		clear(g.dirtyPrefixes)
		return
	}
	if g.dirtyClear {
		return
	}
	if snap.purge {
		g.dirtyPurgeExpired = true
	}
	for pfx := range snap.prefixes {
		g.recordDirtyPrefixLocked(pfx)
	}
}

func normalizeOutboundBanEntry(entry AntiLeechBanEntry) AntiLeechBanEntry {
	entry.BannedAt = entry.BannedAt.UTC()
	entry.ExpiresAt = entry.ExpiresAt.UTC()
	return entry
}

func sortBanEntriesByPrefix(entries []AntiLeechBanEntry) {
	slices.SortFunc(entries, func(a, b AntiLeechBanEntry) int {
		return cmp.Compare(a.Prefix, b.Prefix)
	})
}

func normalizeRestoredBanEntry(raw AntiLeechBanEntry) (netip.Prefix, netip.Addr, AntiLeechBanEntry, error) {
	pfx, inputAddr, _, err := parseManualBanPrefix(raw.Prefix)
	if err != nil {
		return netip.Prefix{}, netip.Addr{}, AntiLeechBanEntry{}, err
	}
	if raw.Source != BanSourceAuto && raw.Source != BanSourceManual {
		return netip.Prefix{}, netip.Addr{}, AntiLeechBanEntry{}, fmt.Errorf("%w: invalid ban source", ports.ErrInvalidArgument)
	}
	switch raw.Reason {
	case BanReasonPeerID, BanReasonClientName, BanReasonProgressRewind,
		BanReasonProgressStall, BanReasonExcessiveUpload, BanReasonManual:
	default:
		return netip.Prefix{}, netip.Addr{}, AntiLeechBanEntry{}, fmt.Errorf("%w: invalid ban reason", ports.ErrInvalidArgument)
	}
	if raw.UploadedBytes < 0 || raw.BannedAt.IsZero() || raw.BannedAt.UnixMilli() <= 0 || raw.ExpiresAt.IsZero() || raw.ExpiresAt.UnixMilli() <= 0 {
		return netip.Prefix{}, netip.Addr{}, AntiLeechBanEntry{}, fmt.Errorf("%w: invalid ban fields or timestamps", ports.ErrInvalidArgument)
	}
	bannedAt, expiresAt := raw.BannedAt.UTC(), raw.ExpiresAt.UTC()
	if expiresAt.Before(bannedAt) {
		return netip.Prefix{}, netip.Addr{}, AntiLeechBanEntry{}, fmt.Errorf("%w: expires_at before banned_at", ports.ErrInvalidArgument)
	}
	return pfx, inputAddr, AntiLeechBanEntry{
		Prefix:        pfx.String(),
		Source:        raw.Source,
		Reason:        raw.Reason,
		Rule:          sanitizePeerText(strings.TrimSpace(raw.Rule), maxAntiLeechPatternBytes),
		PeerID:        sanitizePeerText(raw.PeerID, maxDisplayTextBytes),
		ClientName:    sanitizePeerText(raw.ClientName, maxDisplayTextBytes),
		InfoHash:      sanitizePeerText(strings.TrimSpace(raw.InfoHash), 64),
		UploadedBytes: raw.UploadedBytes,
		BannedAt:      bannedAt,
		ExpiresAt:     expiresAt,
	}, nil
}

func preferNewerBan(candidate, current AntiLeechBanEntry) bool {
	if c := candidate.BannedAt.Compare(current.BannedAt); c != 0 {
		return c > 0
	}
	return candidate.ExpiresAt.After(current.ExpiresAt)
}

func (g *antiLeechGuard) mergeRestoredBansLocked(
	loaded []AntiLeechBanEntry,
	loadOK, preserveExisting bool,
	norm AntiLeechConfig,
	rules *compiledAntiLeechRules,
) []malformedRestoredBan {
	now := g.clock.Now()
	pool := make(map[netip.Prefix]restoredBanCandidate, len(g.bans)+len(loaded))
	if preserveExisting {
		for pfx, mem := range g.bans {
			if now.Before(mem.ExpiresAt) && !isBanPrefixExempt(pfx, norm.IgnorePrivateIPs, rules) {
				pool[pfx] = restoredBanCandidate{entry: mem, needsWrite: true}
			}
		}
	}
	var malformed []malformedRestoredBan
	if loadOK {
		malformed = g.mergeLoadedBanRowsLocked(pool, loaded, now, norm, rules)
	}
	g.evictOverflowCandidatesLocked(pool)
	clear(g.bans)
	for pfx, cand := range pool {
		g.bans[pfx] = cand.entry
		if cand.needsWrite {
			g.markDirtyPrefixLocked(pfx)
		}
	}
	if loadOK {
		g.markDirtyPurgeExpiredLocked()
	}
	return malformed
}

func (g *antiLeechGuard) mergeLoadedBanRowsLocked(
	pool map[netip.Prefix]restoredBanCandidate,
	loaded []AntiLeechBanEntry,
	now time.Time,
	norm AntiLeechConfig,
	rules *compiledAntiLeechRules,
) []malformedRestoredBan {
	var malformed []malformedRestoredBan
	for i, raw := range loaded {
		pfx, inputAddr, entry, err := normalizeRestoredBanEntry(raw)
		if err != nil {
			malformed = append(malformed, malformedRestoredBan{index: i, prefix: raw.Prefix, err: err})
			continue
		}
		if !now.Before(entry.ExpiresAt) {
			g.markDirtyPurgeExpiredLocked()
			continue
		}
		if (norm.IgnorePrivateIPs && (isPrivateOrLocal(inputAddr) || isPrivateOrLocal(pfx.Addr()))) || rules.prefixCoveredByAllowed(pfx) {
			g.markDirtyPrefixLocked(pfx)
			continue
		}
		if cur, exists := pool[pfx]; !exists || preferNewerBan(entry, cur.entry) {
			pool[pfx] = restoredBanCandidate{entry: entry, existedInDB: true}
		} else {
			cur.existedInDB = true
			pool[pfx] = cur
		}
	}
	return malformed
}

func (g *antiLeechGuard) evictOverflowCandidatesLocked(pool map[netip.Prefix]restoredBanCandidate) {
	if len(pool) <= g.maxBanEntries {
		return
	}
	keys := make([]netip.Prefix, 0, len(pool))
	for pfx := range pool {
		keys = append(keys, pfx)
	}
	slices.SortFunc(keys, func(a, b netip.Prefix) int {
		if c := pool[b].entry.ExpiresAt.Compare(pool[a].entry.ExpiresAt); c != 0 {
			return c
		}
		return cmp.Compare(b.String(), a.String())
	})
	for _, victim := range keys[g.maxBanEntries:] {
		if pool[victim].existedInDB {
			g.markDirtyPrefixLocked(victim)
		}
		delete(pool, victim)
	}
}

func (e *Engine) logMalformedRestoredBans(items []malformedRestoredBan) {
	if e.logger == nil {
		return
	}
	for _, item := range items {
		e.logger.Warn("bt anti-leech skipping malformed persisted ban",
			slog.Int("index", item.index),
			slog.String("prefix", sanitizePeerText(redact.Text(item.prefix), maxDisplayTextBytes)),
			slog.String("err", redact.Error(item.err)),
		)
	}
}

func (e *Engine) initAntiLeechPersistence() error {
	if e.banStore == nil || !e.cfg.AntiLeech.Enabled || !e.cfg.AntiLeech.PersistBans {
		return nil
	}
	return e.restoreAndStartAntiLeechPersistence(e.antiLeech.cfg, e.antiLeech.rules, false, false)
}

func (e *Engine) startAntiLeechPersistWorker() error {
	if e.banStore == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.persistNursery != nil {
		return nil
	}
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		return err
	}
	if err := n.Go(e.runAntiLeechPersistWorker); err != nil {
		_ = n.Close()
		return err
	}
	e.persistNursery = n
	return nil
}

func (e *Engine) stopAntiLeechPersistWorker() error {
	e.mu.Lock()
	n := e.persistNursery
	e.persistNursery = nil
	e.mu.Unlock()
	if n != nil {
		return n.Close()
	}
	return nil
}

func (e *Engine) finalizeAntiLeechPersistenceOnClose(ctx context.Context) error {
	var errs []error
	if err := e.stopAntiLeechPersistWorker(); err != nil {
		errs = append(errs, err)
	}
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	if e.persistClosed {
		return errors.Join(errs...)
	}
	if e.banStore != nil && e.antiLeech.IsValid() {
		flushCtx, cancel := context.WithTimeout(ctx, defaultAntiLeechPersistTimeout)
		err := e.flushAntiLeechBansLocked(flushCtx, nil)
		cancel()
		if err != nil {
			errs = append(errs, err)
		}
	}
	e.persistClosed = true
	return errors.Join(errs...)
}

func (e *Engine) flushAntiLeechBans(ctx context.Context) error {
	if e == nil || !e.valid || e.banStore == nil || !e.antiLeech.IsValid() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	if e.persistClosed {
		return ErrEngineClosed
	}
	return e.flushAntiLeechBansLocked(ctx, nil)
}

func (e *Engine) flushAntiLeechBansSync(ctx context.Context) {
	if err := e.flushAntiLeechBans(ctx); err != nil && !errors.Is(err, ErrEngineClosed) && !e.closed.Load() {
		e.antiLeech.signalPersist()
	}
}

func (e *Engine) flushAntiLeechBansLocked(ctx, workerCtx context.Context) error {
	if e.persistClosed {
		return ErrEngineClosed
	}
	e.antiLeech.mu.Lock()
	batch, snap, hasWork := e.antiLeech.takeDirtyBatchLocked()
	e.antiLeech.mu.Unlock()
	if !hasWork {
		return nil
	}
	if _, err := e.banStore.ApplyBanBatch(ctx, batch); err != nil {
		workerCanceled := workerCtx != nil && workerCtx.Err() != nil && errors.Is(err, context.Canceled)
		if !workerCanceled {
			e.antiLeech.lastFlushFailed.Store(true)
			if e.logger != nil {
				e.logger.Warn("bt anti-leech ban persistence flush failed", slog.String("err", redact.Error(err)))
			}
		}
		e.antiLeech.restoreDirtyBatch(snap, !workerCanceled)
		return err
	}
	e.antiLeech.lastFlushFailed.Store(false)
	return nil
}

func persistRetryBackoff(attempt int) time.Duration {
	d := defaultAntiLeechPersistDebounce
	for i := 1; i < attempt && d < defaultAntiLeechPersistMaxBackoff; i++ {
		d *= 2
	}
	return min(d, defaultAntiLeechPersistMaxBackoff)
}

type persistWorkerLoop struct {
	eng             *Engine
	debounceTimer   ports.Timer
	debounceC       <-chan time.Time
	consecutiveErrs int
}

func (w *persistWorkerLoop) stopDebounce() {
	if w.debounceTimer != nil {
		w.debounceTimer.Stop()
		w.debounceTimer, w.debounceC = nil, nil
	}
}

func (w *persistWorkerLoop) armDebounce(d time.Duration) {
	if w.debounceTimer == nil {
		w.debounceTimer = w.eng.cfg.Clock.NewTimer(d)
	} else {
		w.debounceTimer.Reset(d)
	}
	w.debounceC = w.debounceTimer.C()
}

func (w *persistWorkerLoop) flush(ctx context.Context) {
	w.stopDebounce()
	flushCtx, cancel := context.WithTimeout(ctx, defaultAntiLeechPersistTimeout)
	w.eng.persistMu.Lock()
	err := w.eng.flushAntiLeechBansLocked(flushCtx, ctx)
	w.eng.persistMu.Unlock()
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			w.consecutiveErrs++
			w.armDebounce(persistRetryBackoff(w.consecutiveErrs))
		}
		return
	}
	w.consecutiveErrs = 0
	if dirty, immediate := w.eng.antiLeech.dirtySummary(); dirty {
		if immediate {
			w.eng.antiLeech.signalPersist()
		} else {
			w.armDebounce(defaultAntiLeechPersistDebounce)
		}
	}
}

func (w *persistWorkerLoop) onPersistSignal(ctx context.Context) {
	g := w.eng.antiLeech
	if !g.lastFlushFailed.Load() && w.consecutiveErrs > 0 {
		w.consecutiveErrs = 0
		w.stopDebounce()
	}
	dirty, immediate := g.dirtySummary()
	if !dirty {
		return
	}
	if g.lastFlushFailed.Load() {
		if w.consecutiveErrs == 0 {
			w.consecutiveErrs = 1
		}
		if w.debounceTimer == nil {
			w.armDebounce(persistRetryBackoff(w.consecutiveErrs))
		}
		return
	}
	if immediate {
		w.flush(ctx)
	} else if w.debounceTimer == nil {
		w.armDebounce(defaultAntiLeechPersistDebounce)
	}
}

func (e *Engine) runAntiLeechPersistWorker(ctx context.Context) error {
	purgeTimer := e.cfg.Clock.NewTimer(defaultAntiLeechPersistPurgeInterval)
	defer purgeTimer.Stop()
	loop := &persistWorkerLoop{eng: e}
	defer loop.stopDebounce()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-e.antiLeech.persistCh:
			loop.onPersistSignal(ctx)
		case <-loop.debounceC:
			loop.debounceTimer, loop.debounceC = nil, nil
			loop.flush(ctx)
		case <-purgeTimer.C():
			e.antiLeech.mu.Lock()
			e.antiLeech.markDirtyPurgeExpiredLocked()
			e.antiLeech.mu.Unlock()
			loop.flush(ctx)
			purgeTimer.Reset(defaultAntiLeechPersistPurgeInterval)
		}
	}
}

func (e *Engine) applyAntiLeechConfigWithPersistence(next AntiLeechConfig, rules *compiledAntiLeechRules) ([]string, error) {
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if rules == nil {
		rules = &compiledAntiLeechRules{}
	}
	if next.Enabled {
		if err := e.ensurePublicAntiLeechWorkerIfNeeded(); err != nil {
			return nil, err
		}
	}
	e.antiLeech.mu.Lock()
	prev := cloneAntiLeechConfig(e.antiLeech.cfg)
	e.antiLeech.mu.Unlock()

	if e.banStore == nil {
		prevApplied, _ := e.antiLeech.applyConfig(next, rules)
		return diffAntiLeechConfig(prevApplied, next), nil
	}
	var err error
	switch {
	case prev.Enabled && !next.Enabled:
		if prev.PersistBans {
			err = e.stopPersistenceAndApplyConfig(next, rules, true)
		} else {
			e.antiLeech.applyConfig(next, rules)
		}
	case !prev.Enabled && next.Enabled:
		if next.PersistBans {
			err = e.restoreAndStartAntiLeechPersistence(next, rules, true, false)
		} else {
			e.antiLeech.applyConfig(next, rules)
		}
	case prev.Enabled && next.Enabled && prev.PersistBans && !next.PersistBans:
		err = e.stopPersistenceAndApplyConfig(next, rules, false)
	case prev.Enabled && next.Enabled && !prev.PersistBans && next.PersistBans:
		err = e.restoreAndStartAntiLeechPersistence(next, rules, true, true)
	default:
		err = e.applySteadyAntiLeechConfig(next, rules)
	}
	if err != nil {
		return nil, err
	}
	return diffAntiLeechConfig(prev, next), nil
}

func (e *Engine) applySteadyAntiLeechConfig(next AntiLeechConfig, rules *compiledAntiLeechRules) error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	e.antiLeech.applyConfig(next, rules)
	if !next.Enabled || !next.PersistBans {
		return nil
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), defaultAntiLeechPersistTimeout)
	e.flushAntiLeechBansSync(flushCtx)
	cancel()
	return e.startAntiLeechPersistWorker()
}

func (e *Engine) ensurePublicAntiLeechWorkerIfNeeded() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.publicClient != nil {
		return e.ensureAntiLeechWorkerLocked(true)
	}
	return nil
}

func (e *Engine) stopPersistenceAndApplyConfig(next AntiLeechConfig, rules *compiledAntiLeechRules, disabling bool) error {
	_ = e.stopAntiLeechPersistWorker()
	flushCtx, cancel := context.WithTimeout(context.Background(), defaultAntiLeechPersistTimeout)
	defer cancel()

	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	if e.persistClosed || e.closed.Load() {
		return ErrEngineClosed
	}
	g := e.antiLeech
	g.mu.Lock()
	var batch AntiLeechBanBatch
	var hasWork bool
	if disabling {
		batch, _, hasWork = g.takeDirtyBatchLocked()
		g.cfg, g.rules, g.enabled, g.subscribedRules = next, rules, false, nil
		clear(g.bans)
		clear(g.progress)
		clear(g.stalls)
		for _, st := range g.conns {
			st.observedReasons = 0
		}
	} else {
		g.cfg, g.rules = next, rules
		if g.purgeExpiredBansWithoutDirtyLocked(g.clock.Now()) && !g.dirtyClear {
			g.dirtyPurgeExpired = true
		}
		for pfx := range g.bans {
			if isBanPrefixExempt(pfx, next.IgnorePrivateIPs, rules) {
				delete(g.bans, pfx)
				g.recordDirtyPrefixLocked(pfx)
			}
		}
		batch, _, hasWork = g.takeDirtyBatchLocked()
		g.signalSweep()
	}
	g.dirtyClear, g.dirtyPurgeExpired = false, false
	clear(g.dirtyPrefixes)
	g.lastFlushFailed.Store(false)
	g.mu.Unlock()

	if hasWork {
		if _, err := e.banStore.ApplyBanBatch(flushCtx, batch); err != nil {
			g.mu.Lock()
			g.persistErrorsTotal++
			g.mu.Unlock()
			if e.logger != nil {
				e.logger.Warn("bt anti-leech final persistence flush failed", slog.String("err", redact.Error(err)))
			}
		}
	}
	return nil
}

func (e *Engine) restoreAndStartAntiLeechPersistence(next AntiLeechConfig, rules *compiledAntiLeechRules, applyCfg, preserveExisting bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultAntiLeechPersistTimeout)
	defer cancel()

	e.persistMu.Lock()
	if e.persistClosed || e.closed.Load() {
		e.persistMu.Unlock()
		return ErrEngineClosed
	}
	loaded, err := e.banStore.ListActiveBans(ctx, e.cfg.Clock.Now().UTC(), e.antiLeech.maxBanEntries)
	loadOK := err == nil
	if err != nil {
		e.antiLeech.mu.Lock()
		e.antiLeech.persistErrorsTotal++
		e.antiLeech.mu.Unlock()
		if e.logger != nil {
			e.logger.Warn("bt anti-leech ban restore failed", slog.String("err", redact.Error(err)))
		}
	}
	if e.closed.Load() {
		e.persistMu.Unlock()
		return ErrEngineClosed
	}
	g := e.antiLeech
	g.lastFlushFailed.Store(false)
	g.mu.Lock()
	if applyCfg {
		g.cfg, g.rules, g.enabled = next, rules, true
	}
	var malformed []malformedRestoredBan
	if loadOK || preserveExisting {
		malformed = g.mergeRestoredBansLocked(loaded, loadOK, preserveExisting, g.cfg, g.rules)
	}
	if applyCfg {
		g.signalSweep()
	}
	g.mu.Unlock()
	e.logMalformedRestoredBans(malformed)

	if loadOK || preserveExisting {
		if flushErr := e.flushAntiLeechBansLocked(ctx, nil); flushErr != nil {
			g.signalPersist()
		}
	}
	e.persistMu.Unlock()

	if err := e.startAntiLeechPersistWorker(); err != nil {
		return err
	}
	if applyCfg {
		g.signalSweep()
	}
	return nil
}

func (e *Engine) ManualBanPeerContext(ctx context.Context, req ManualBanRequest) (AntiLeechBanEntry, error) {
	if err := e.checkUsable(); err != nil {
		return AntiLeechBanEntry{}, err
	}
	if !e.antiLeech.IsValid() {
		return AntiLeechBanEntry{}, ErrInvalidEngine
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return AntiLeechBanEntry{}, err
	}
	entry, err := e.antiLeech.manualBan(req)
	if err != nil {
		return AntiLeechBanEntry{}, err
	}
	logAntiLeechEvent(e.logger, antiLeechLogEvent{
		prefix: entry.Prefix,
		reason: entry.Reason,
		rule:   entry.Rule,
		mode:   AntiLeechModeBan,
		ttl:    entry.ExpiresAt.Sub(entry.BannedAt),
	})
	e.flushAntiLeechBansSync(ctx)
	return entry, nil
}

func (e *Engine) UnbanPeerContext(ctx context.Context, raw string) (bool, error) {
	if err := e.checkUsable(); err != nil {
		return false, err
	}
	if !e.antiLeech.IsValid() {
		return false, ErrInvalidEngine
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	removed, err := e.antiLeech.unban(raw)
	if err != nil {
		return false, err
	}
	e.flushAntiLeechBansSync(ctx)
	return removed, nil
}

func (e *Engine) ClearAntiLeechBansContext(ctx context.Context) int {
	if !e.IsValid() || !e.antiLeech.IsValid() {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleared := e.antiLeech.clearBans()
	e.flushAntiLeechBansSync(ctx)
	return cleared
}
