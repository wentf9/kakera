package bt

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/tracker"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	maxTrackedInfoHashes   = 2048
	maxTrackersPerInfoHash = 256
)

var (
	_ ports.TrackerStatsProvider  = (*Session)(nil)
	_ ports.ReannounceableSession = (*Session)(nil)
	_ slog.Handler                = (*trackerObservingHandler)(nil)
)

// trackerStatusStore records redacted per-(infoHash, trackerURL) live announce telemetry.
// Lock order: leaf lock (never acquire Engine.mu, Session.mu, or anacrolix locks while holding mu).
type trackerStatusStore struct {
	clock   ports.Clock
	mu      sync.RWMutex
	entries map[string]map[[32]byte]ports.TrackerInfo
}

func (s *trackerStatusStore) updateEntry(ihHex, rawURL string, update func(prev ports.TrackerInfo, exists bool) ports.TrackerInfo) {
	if s == nil || ihHex == "" || rawURL == "" {
		return
	}
	key := trackerURLDigest(rawURL)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]map[[32]byte]ports.TrackerInfo)
	}
	byURL, ok := s.entries[ihHex]
	if !ok {
		if len(s.entries) >= maxTrackedInfoHashes {
			return
		}
		byURL = make(map[[32]byte]ports.TrackerInfo)
		s.entries[ihHex] = byURL
	}
	prev, exists := byURL[key]
	if !exists && len(byURL) >= maxTrackersPerInfoHash {
		return
	}
	byURL[key] = update(prev, exists)
}

func (s *trackerStatusStore) RecordAnnouncing(ihHex, rawURL string) {
	redURL := redact.TrackerURL(rawURL)
	s.updateEntry(ihHex, rawURL, func(prev ports.TrackerInfo, exists bool) ports.TrackerInfo {
		if !exists {
			prev = ports.TrackerInfo{NumSeeds: -1, NumLeeches: -1, NumDownloaded: -1}
		}
		prev.URL, prev.Status = redURL, ports.TrackerStatusUpdating
		return prev
	})
}

func (s *trackerStatusStore) RecordAnnounced(ihHex, rawURL string, resp tracker.AnnounceResponse, hasResp bool, announceErr error) {
	var now time.Time
	if s != nil && s.clock != nil {
		now = s.clock.Now()
	}
	entry := ports.TrackerInfo{URL: redact.TrackerURL(rawURL), NumSeeds: -1, NumLeeches: -1, NumDownloaded: -1, LastAnnounceAt: now}
	if announceErr != nil {
		entry.Status, entry.Message = ports.TrackerStatusNotWorking, redact.Error(announceErr)
	} else {
		entry.Status, entry.AnnounceSuccess = ports.TrackerStatusWorking, true
		if hasResp {
			entry.NumPeers = len(resp.Peers)
			if resp.Seeders >= 0 {
				entry.NumSeeds = int(resp.Seeders)
			}
			if resp.Leechers >= 0 {
				entry.NumLeeches = int(resp.Leechers)
			}
			if resp.Interval > 0 && !now.IsZero() {
				entry.NextAnnounceAt = now.Add(time.Duration(resp.Interval) * time.Second)
			}
		}
	}
	s.updateEntry(ihHex, rawURL, func(ports.TrackerInfo, bool) ports.TrackerInfo { return entry })
}

func (s *trackerStatusStore) Snapshot(ihHex string) map[[32]byte]ports.TrackerInfo {
	if s == nil || ihHex == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.entries[ihHex])
}

func (s *trackerStatusStore) DeleteInfoHash(ihHex string) {
	if s != nil && ihHex != "" {
		s.mu.Lock()
		delete(s.entries, ihHex)
		s.mu.Unlock()
	}
}

func (s *trackerStatusStore) Clear() {
	if s != nil {
		s.mu.Lock()
		clear(s.entries)
		s.mu.Unlock()
	}
}

type trackerObservingHandler struct {
	next   slog.Handler
	store  *trackerStatusStore
	ihHex  string
	rawURL string
	group  string
}

func newTrackerObservingLogger(base *slog.Logger, store *trackerStatusStore) *slog.Logger {
	next := slog.DiscardHandler
	if base != nil && base.Handler() != nil {
		next = base.Handler()
	}
	return slog.New(&trackerObservingHandler{next: next, store: store})
}

func (h *trackerObservingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h != nil && ((h.store != nil && level >= slog.LevelDebug) || (h.next != nil && h.next.Enabled(ctx, level)))
}

func (h *trackerObservingHandler) Handle(ctx context.Context, r slog.Record) error {
	if h == nil {
		return nil
	}
	if h.store != nil && h.group == "" && (r.Message == "announcing" || r.Message == "announced") {
		h.observeAnnounceRecord(r)
	}
	if h.next != nil && h.next.Enabled(ctx, r.Level) {
		return h.next.Handle(ctx, r)
	}
	return nil
}

func applyTrackerIdentityAttr(a slog.Attr, ihHex, rawURL *string) {
	switch a.Key {
	case "short infohash":
		if v := extractInfoHashHex(a.Value); v != "" {
			*ihHex = v
		}
	case "url":
		if anyVal := a.Value.Resolve().Any(); anyVal != nil {
			if s := strings.TrimSpace(fmt.Sprint(anyVal)); s != "" {
				*rawURL = s
			}
		}
	}
}

func (h *trackerObservingHandler) observeAnnounceRecord(r slog.Record) {
	ihHex, rawURL := h.ihHex, h.rawURL
	var (
		resp        tracker.AnnounceResponse
		hasResp     bool
		announceErr error
	)
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "short infohash", "url":
			applyTrackerIdentityAttr(a, &ihHex, &rawURL)
		case "resp":
			switch x := a.Value.Resolve().Any().(type) {
			case tracker.AnnounceResponse:
				resp, hasResp = x, true
			case *tracker.AnnounceResponse:
				if x != nil {
					resp, hasResp = *x, true
				}
			}
		case "err":
			if v, ok := a.Value.Resolve().Any().(error); ok {
				announceErr = v
			}
		}
		return true
	})
	if ihHex == "" || rawURL == "" {
		return
	}
	if r.Message == "announcing" {
		h.store.RecordAnnouncing(ihHex, rawURL)
		return
	}
	h.store.RecordAnnounced(ihHex, rawURL, resp, hasResp, announceErr)
}

func (h *trackerObservingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h == nil {
		return slog.DiscardHandler
	}
	cp := *h
	if cp.group == "" {
		for _, a := range attrs {
			applyTrackerIdentityAttr(a, &cp.ihHex, &cp.rawURL)
		}
	}
	if h.next != nil {
		cp.next = h.next.WithAttrs(attrs)
	}
	return &cp
}

func (h *trackerObservingHandler) WithGroup(name string) slog.Handler {
	if h == nil {
		return slog.DiscardHandler
	}
	if name == "" {
		return h
	}
	cp := *h
	cp.group = name
	if h.next != nil {
		cp.next = h.next.WithGroup(name)
	}
	return &cp
}

func extractInfoHashHex(v slog.Value) string {
	v = v.Resolve()
	var raw string
	switch x := v.Any().(type) {
	case metainfo.Hash:
		return strings.ToLower(x.HexString())
	case [20]byte:
		return strings.ToLower(metainfo.Hash(x).HexString())
	case fmt.Stringer:
		raw = x.String()
	case string:
		raw = x
	default:
		return ""
	}
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := decodeInfoHashHex20(trimmed); !ok {
		return ""
	}
	return trimmed
}

func trackerURLDigest(raw string) [32]byte {
	trimmed := strings.TrimSpace(raw)
	if u, err := url.Parse(trimmed); err == nil && trimmed != "" {
		trimmed = u.String()
	}
	return sha256.Sum256([]byte(trimmed))
}

func lookupLiveTracker(live map[[32]byte]ports.TrackerInfo, rawURL string) (ports.TrackerInfo, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if len(live) == 0 || trimmed == "" {
		return ports.TrackerInfo{}, false
	}
	best, found := live[trackerURLDigest(trimmed)]
	if scheme, rest, ok := strings.Cut(trimmed, "://"); ok && strings.EqualFold(scheme, "udp") {
		for _, prefix := range []string{"udp4://", "udp6://"} {
			if cand, ok := live[trackerURLDigest(prefix+rest)]; ok && (!found || preferLiveTracker(cand, best)) {
				best, found = cand, true
			}
		}
	}
	return best, found
}

func preferLiveTracker(cand, cur ports.TrackerInfo) bool {
	ranks := [...]int{ports.TrackerStatusNotContacted: 1, ports.TrackerStatusNotWorking: 2, ports.TrackerStatusUpdating: 3, ports.TrackerStatusWorking: 4}
	rankOf := func(st ports.TrackerStatus) int {
		if int(st) < len(ranks) {
			return ranks[st]
		}
		return 0
	}
	cr, br := rankOf(cand.Status), rankOf(cur.Status)
	return cr > br || (cr == br && cand.LastAnnounceAt.After(cur.LastAnnounceAt))
}

func (s *Session) Trackers() []ports.TrackerInfo {
	if !s.IsValid() || s.stopped.Load() || s.currentPhase() == phaseClosed {
		return []ports.TrackerInfo{}
	}
	s.mu.RLock()
	tor, cl, isPrivate, known := s.tor, s.client, s.isPrivate, slices.Clone(s.knownTrackers)
	var sub []string
	if !isPrivate && len(s.injectedSubTrackers) > 0 {
		sub = slices.Sorted(maps.Keys(s.injectedSubTrackers))
	}
	s.mu.RUnlock()

	var live map[[32]byte]ports.TrackerInfo
	if ihHex := s.resolveTrackerInfoHashHex(tor); ihHex != "" {
		live = s.engine.trackerStoreFor(cl, isPrivate).Snapshot(ihHex)
	}
	return buildMergedTrackerInfos(s.collectTrackerTiers(tor, known, sub), live)
}

func (s *Session) Reannounce(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	tor, stopped, phase := s.tor, s.stopped.Load(), s.currentPhase()
	s.mu.RUnlock()
	if stopped || phase == phaseClosed || tor == nil {
		return fmt.Errorf("%w: %w: cannot reannounce in phase %s", ErrIllegalState, fsm.ErrIllegalTransition, phase)
	}
	tor.Reannounce()
	return nil
}

func (s *Session) resolveTrackerInfoHashHex(tor *torrent.Torrent) string {
	if ihHex, ok := resolvedTorrentInfoHash(tor); ok {
		return ihHex
	}
	if fb := s.fallbackStopInfoHash(); !fb.IsZero() {
		return strings.ToLower(fb.HexString())
	}
	if len(s.taskSnapshot.MetaBlob) > 0 {
		if meta, err := task.ParseTorrentMeta(s.taskSnapshot.MetaBlob); err == nil && meta.InfoHash.IsValid() {
			return strings.ToLower(meta.InfoHash.String())
		}
	}
	return ""
}

func (s *Session) trackerEvictionIdentity() (string, *torrent.Client, bool) {
	if !s.IsValid() {
		return "", nil, false
	}
	s.mu.RLock()
	tor, cl, isPrivate := s.tor, s.client, s.isPrivate
	s.mu.RUnlock()
	if cl == nil {
		return "", nil, false
	}
	return s.resolveTrackerInfoHashHex(tor), cl, isPrivate
}

func (s *Session) collectTrackerTiers(tor *torrent.Torrent, known, sub []string) [][]string {
	var tiers [][]string
	if tor != nil {
		mi := tor.Metainfo()
		tiers = append(tiers, mi.UpvertedAnnounceList()...)
	}
	if len(tiers) == 0 && len(known) == 0 {
		if len(s.taskSnapshot.MetaBlob) > 0 {
			if meta, err := task.ParseTorrentDisplayMeta(s.taskSnapshot.MetaBlob); err == nil {
				tiers = append(tiers, meta.AnnounceList...)
			}
		}
		for _, u := range s.taskSnapshot.URIs {
			tiers = append(tiers, task.ParseMagnetTrackers(u)...)
		}
	}
	for _, raw := range append(known, sub...) {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			tiers = append(tiers, []string{trimmed})
		}
	}
	return tiers
}

func buildMergedTrackerInfos(tiers [][]string, live map[[32]byte]ports.TrackerInfo) []ports.TrackerInfo {
	out, seen, nextTier := make([]ports.TrackerInfo, 0), make(map[[32]byte]struct{}), 0
	for _, tier := range tiers {
		added := false
		for _, raw := range tier {
			trimmed := strings.TrimSpace(raw)
			digest := trackerURLDigest(trimmed)
			if _, dup := seen[digest]; trimmed == "" || dup {
				continue
			}
			seen[digest] = struct{}{}
			info, ok := lookupLiveTracker(live, trimmed)
			if !ok {
				info = ports.TrackerInfo{Status: ports.TrackerStatusNotContacted, NumSeeds: -1, NumLeeches: -1, NumDownloaded: -1}
			}
			info.URL, info.Tier, info.Message = redact.TrackerURL(trimmed), nextTier, redact.Text(info.Message)
			out, added = append(out, info), true
		}
		if added {
			nextTier++
		}
	}
	return out
}

func (e *Engine) trackerStoreFor(cl *torrent.Client, isPrivate bool) *trackerStatusStore {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.trackerStoreForLocked(cl, isPrivate)
}

func (e *Engine) trackerStoreForLocked(cl *torrent.Client, isPrivate bool) *trackerStatusStore {
	if cl != nil {
		switch cl {
		case e.privateClient:
			return e.privateTrackers
		case e.publicClient:
			return e.publicTrackers
		default:
			return nil
		}
	}
	if isPrivate {
		return e.privateTrackers
	}
	return e.publicTrackers
}

func (e *Engine) evictTrackersAfterUnregister(ihHex string, cl *torrent.Client, store *trackerStatusStore, remaining []*Session) {
	if store == nil || ihHex == "" || cl == nil {
		return
	}
	for _, other := range remaining {
		if otherIH, otherCl, _ := other.trackerEvictionIdentity(); otherIH == ihHex && otherCl == cl {
			return
		}
	}
	store.DeleteInfoHash(ihHex)
}
