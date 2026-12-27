package rangesteal

import (
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/ports"
)

const (
	minBackoffDuration  = 10 * time.Millisecond
	maxBackoffFloor     = 60 * time.Second
	maxRetryAfterCap    = 10 * time.Minute
	maxBackoffShift     = 4
	minMirrorRTT        = time.Millisecond
	unprobedDefaultRTT  = 50 * time.Millisecond
	fallbackRTTBDPBytes = 64 * KiB
	defaultMirrorEWMA   = time.Second
)

type mirrorEntry struct {
	uri             string
	currentURI      string
	ewma            *limiter.EWMA
	bytesObserved   atomic.Int64
	probeRTT        time.Duration
	probed          bool
	probing         bool
	etag            string
	lastModified    string
	consecutiveErrs int
	totalErrs       int
	inFlight        int
	penalizedUntil  time.Time
	expired         bool
	fatal           bool
	lastErr         error
}

type mirrorSelection struct {
	idx           int
	uri           string
	gen           uint64
	ewma          *limiter.EWMA
	bytesObserved *atomic.Int64
	probed        bool
	etag          string
	lastModified  string
}

type serverEntrySnapshot struct {
	uri        string
	currentURI string
	ewma       *limiter.EWMA
}

type unprobedMirror struct {
	idx      int
	uri      string
	gen      uint64
	probeGen uint64
}

type mirrorPool struct {
	clock                ports.Clock
	entries              []*mirrorEntry
	gen                  uint64
	probeGen             uint64
	cursor               int
	consecutiveTransient int
	lastErr              error
}

func newMirrorPool(uris []string, clk ports.Clock) *mirrorPool {
	p := &mirrorPool{clock: clk, gen: 1, probeGen: 1}
	p.entries = makeEntries(uris, clk)
	return p
}

func makeEntries(uris []string, clk ports.Clock) []*mirrorEntry {
	entries := make([]*mirrorEntry, 0, len(uris))
	for _, u := range uris {
		entries = append(entries, &mirrorEntry{
			uri:        u,
			currentURI: u,
			ewma:       limiter.NewEWMA(clk, defaultMirrorEWMA),
		})
	}
	return entries
}

func (p *mirrorPool) replace(uris []string) {
	p.gen++
	p.probeGen++
	p.entries = makeEntries(uris, p.clock)
	p.cursor = 0
	p.consecutiveTransient = 0
	p.lastErr = nil
}

func (p *mirrorPool) bumpProbeGen() {
	p.probeGen++
}

func (p *mirrorPool) urisCopy() []string {
	out := make([]string, len(p.entries))
	for i, e := range p.entries {
		out[i] = e.uri
	}
	return out
}

func (p *mirrorPool) serverSnapshots() []serverEntrySnapshot {
	if len(p.entries) == 0 {
		return nil
	}
	out := make([]serverEntrySnapshot, 0, len(p.entries))
	for _, e := range p.entries {
		if e.fatal || e.expired {
			continue
		}
		out = append(out, serverEntrySnapshot{
			uri:        e.uri,
			currentURI: e.currentURI,
			ewma:       e.ewma,
		})
	}
	if len(out) > 0 {
		return out
	}
	for _, e := range p.entries {
		out = append(out, serverEntrySnapshot{
			uri:        e.uri,
			currentURI: e.currentURI,
			ewma:       e.ewma,
		})
	}
	return out
}

func (p *mirrorPool) isExhausted(maxTries int) bool {
	return maxTries > 0 && p.consecutiveTransient >= maxTries
}

func (p *mirrorPool) selectForWorker(now time.Time, maxTries int) (mirrorSelection, bool, time.Duration, error) {
	if len(p.entries) == 0 {
		return mirrorSelection{idx: -1, gen: p.gen}, false, 0, ports.ErrFatalRemote
	}
	exhausted := p.isExhausted(maxTries)
	if bestIdx := p.findBestHealthyIndex(now); bestIdx >= 0 && (!exhausted || p.entries[bestIdx].consecutiveErrs == 0) {
		m := p.entries[bestIdx]
		m.inFlight++
		p.cursor = (bestIdx + 1) % len(p.entries)
		return mirrorSelection{
			idx:           bestIdx,
			uri:           m.uri,
			gen:           p.gen,
			ewma:          m.ewma,
			bytesObserved: &m.bytesObserved,
			probed:        m.probed,
			etag:          m.etag,
			lastModified:  m.lastModified,
		}, false, 0, nil
	}
	if p.hasProbing() || p.hasUnprobedReady(now, maxTries) {
		waitDur, _ := p.earliestPenalizedWait(now, maxTries)
		return mirrorSelection{idx: -1, gen: p.gen}, true, waitDur, nil
	}
	waitDur, retryable := p.earliestRetryWait(now)
	if retryable {
		if exhausted {
			return mirrorSelection{idx: -1, gen: p.gen}, false, 0, p.terminalTransientError()
		}
		return mirrorSelection{idx: -1, gen: p.gen}, false, waitDur, nil
	}
	return mirrorSelection{idx: -1, gen: p.gen}, false, 0, p.terminalDeadError()
}

func (p *mirrorPool) checkAvailability(now time.Time, maxTries int) (hasHealthy, probing bool, wait time.Duration, err error) {
	if len(p.entries) == 0 {
		return false, false, 0, ports.ErrFatalRemote
	}
	exhausted := p.isExhausted(maxTries)
	if bestIdx := p.findBestHealthyIndex(now); bestIdx >= 0 && (!exhausted || p.entries[bestIdx].consecutiveErrs == 0) {
		return true, false, 0, nil
	}
	if p.hasProbing() || p.hasUnprobedReady(now, maxTries) {
		waitDur, _ := p.earliestPenalizedWait(now, maxTries)
		return false, true, waitDur, nil
	}
	waitDur, retryable := p.earliestRetryWait(now)
	if retryable {
		if exhausted {
			return false, false, 0, p.terminalTransientError()
		}
		return false, false, waitDur, nil
	}
	return false, false, 0, p.terminalDeadError()
}

func (p *mirrorPool) findBestHealthyIndex(now time.Time) int {
	n := len(p.entries)
	bestIdx := -1
	for off := range n {
		idx := (p.cursor + off) % n
		m := p.entries[idx]
		if m.fatal || m.expired || !m.probed || m.penalizedUntil.After(now) {
			continue
		}
		if bestIdx < 0 || mirrorBetter(m, p.entries[bestIdx]) {
			bestIdx = idx
		}
	}
	return bestIdx
}

func mirrorBetter(cand, cur *mirrorEntry) bool {
	if cand.consecutiveErrs != cur.consecutiveErrs {
		return cand.consecutiveErrs < cur.consecutiveErrs
	}
	candScore := mirrorHealthScore(cand)
	curScore := mirrorHealthScore(cur)
	if candScore != curScore {
		return candScore > curScore
	}
	return cand.inFlight < cur.inFlight
}

func mirrorHealthScore(m *mirrorEntry) float64 {
	denom := float64(m.inFlight + 1)
	if m.ewma != nil {
		if rate := m.ewma.Rate(); rate > 0 {
			return float64(rate) / denom
		}
	}
	if m.inFlight > 0 {
		if m.bytesObserved.Load() > 0 {
			return 2.0 / denom
		}
		return 1.0 / denom
	}
	return rttEstimatedRate(m) / denom
}

func rttEstimatedRate(m *mirrorEntry) float64 {
	rtt := unprobedDefaultRTT
	if m.probed {
		rtt = max(m.probeRTT, minMirrorRTT)
	}
	return float64(fallbackRTTBDPBytes) / rtt.Seconds()
}

func (p *mirrorPool) earliestPenalizedWait(now time.Time, maxTries int) (time.Duration, bool) {
	exhausted := p.isExhausted(maxTries)
	var earliest time.Time
	found := false
	for _, m := range p.entries {
		if m.fatal || m.expired || m.probing || !m.penalizedUntil.After(now) {
			continue
		}
		if exhausted && m.consecutiveErrs > 0 {
			continue
		}
		if !found || m.penalizedUntil.Before(earliest) {
			earliest = m.penalizedUntil
			found = true
		}
	}
	if !found {
		return 0, false
	}
	wait := earliest.Sub(now)
	if wait < minBackoffDuration {
		wait = minBackoffDuration
	}
	return wait, true
}

func (p *mirrorPool) earliestRetryWait(now time.Time) (time.Duration, bool) {
	var earliest time.Time
	found := false
	for _, m := range p.entries {
		if m.fatal || m.expired {
			continue
		}
		if !found || m.penalizedUntil.Before(earliest) {
			earliest = m.penalizedUntil
			found = true
		}
	}
	if !found {
		return 0, false
	}
	wait := earliest.Sub(now)
	if wait < minBackoffDuration {
		wait = minBackoffDuration
	}
	return wait, true
}

func (p *mirrorPool) hasHealthyAlternative(excludeIdx int, now time.Time) bool {
	for i, m := range p.entries {
		if i == excludeIdx {
			continue
		}
		if !m.fatal && !m.expired && m.probed && !m.penalizedUntil.After(now) {
			return true
		}
	}
	return false
}

func (p *mirrorPool) hasViableMirror() bool {
	for _, m := range p.entries {
		if !m.fatal && !m.expired {
			return true
		}
	}
	return false
}

func (p *mirrorPool) hasProbedHealthy(now time.Time) bool {
	return p.findBestHealthyIndex(now) >= 0
}

func (p *mirrorPool) hasProbing() bool {
	for _, m := range p.entries {
		if !m.fatal && !m.expired && m.probing {
			return true
		}
	}
	return false
}

func (p *mirrorPool) hasUnprobedReady(now time.Time, maxTries int) bool {
	exhausted := p.isExhausted(maxTries)
	for _, m := range p.entries {
		if m.fatal || m.expired || m.probed || m.probing || m.penalizedUntil.After(now) {
			continue
		}
		if exhausted && m.consecutiveErrs > 0 {
			continue
		}
		return true
	}
	return false
}

func (p *mirrorPool) claimUnprobedReady(now time.Time, maxTries int) []unprobedMirror {
	exhausted := p.isExhausted(maxTries)
	var out []unprobedMirror
	for i, m := range p.entries {
		if m.fatal || m.expired || m.probed || m.probing || m.penalizedUntil.After(now) {
			continue
		}
		if exhausted && m.consecutiveErrs > 0 {
			continue
		}
		m.probing = true
		out = append(out, unprobedMirror{idx: i, uri: m.uri, gen: p.gen, probeGen: p.probeGen})
	}
	return out
}

func (p *mirrorPool) clearProbing(idx int, gen uint64) {
	if gen != p.gen || idx < 0 || idx >= len(p.entries) {
		return
	}
	p.entries[idx].probing = false
}

func (p *mirrorPool) applyDynamicProbeOutcome(
	idx int,
	gen uint64,
	meta ports.ResourceMeta,
	rtt time.Duration,
	err error,
	now time.Time,
	baseRetryWait time.Duration,
	countSessionTransient bool,
) bool {
	if gen != p.gen || idx < 0 || idx >= len(p.entries) {
		return false
	}
	m := p.entries[idx]
	m.probing = false
	if m.expired || m.fatal {
		return false
	}
	m.probeRTT = rtt
	if err == nil {
		m.probed = true
		m.etag = meta.ETag
		m.lastModified = meta.LastModified
		if meta.FinalURI != "" {
			m.currentURI = meta.FinalURI
		}
		m.consecutiveErrs = 0
		m.penalizedUntil = time.Time{}
		p.consecutiveTransient = 0
		return true
	}
	return p.recordFailure(idx, gen, err, now, baseRetryWait, countSessionTransient)
}

func (p *mirrorPool) releaseInFlight(idx int, gen uint64) {
	if gen != p.gen || idx < 0 || idx >= len(p.entries) {
		return
	}
	if p.entries[idx].inFlight > 0 {
		p.entries[idx].inFlight--
	}
}

func (p *mirrorPool) recordSuccess(idx int, gen uint64) {
	if gen != p.gen || idx < 0 || idx >= len(p.entries) {
		return
	}
	m := p.entries[idx]
	p.consecutiveTransient = 0
	if m.expired || m.fatal {
		return
	}
	m.consecutiveErrs = 0
	m.penalizedUntil = time.Time{}
}

func (p *mirrorPool) resetSessionTransient() {
	p.consecutiveTransient = 0
}

func (p *mirrorPool) recordForwardProgress(idx int, gen uint64) {
	p.consecutiveTransient = 0
	if gen != p.gen || idx < 0 || idx >= len(p.entries) {
		return
	}
	m := p.entries[idx]
	if m.expired || m.fatal {
		return
	}
	m.consecutiveErrs = 0
}

func isPermanentMirrorError(err error) bool {
	return errors.Is(err, ports.ErrFatalRemote) ||
		errors.Is(err, ports.ErrSourceChanged) ||
		errors.Is(err, ports.ErrUnsupportedRange) ||
		errors.Is(err, ports.ErrInvalidArgument) ||
		errors.Is(err, ports.ErrFlavorMismatch) ||
		errors.Is(err, ports.ErrSinkClosed) ||
		errors.Is(err, ports.ErrFetcherClosed)
}

func (p *mirrorPool) recordMirrorFailure(
	m *mirrorEntry,
	err error,
	now time.Time,
	baseRetryWait time.Duration,
	countSessionTransient bool,
) bool {
	if m.expired || m.fatal {
		return false
	}
	m.lastErr = err
	p.lastErr = err
	m.consecutiveErrs++
	m.totalErrs++
	switch {
	case errors.Is(err, ports.ErrLinkExpired):
		m.expired = true
		return true
	case isPermanentMirrorError(err):
		m.fatal = true
		return true
	default:
		if countSessionTransient {
			p.consecutiveTransient++
		}
		backoff := computeBackoff(baseRetryWait, m.consecutiveErrs, err)
		m.penalizedUntil = now.Add(backoff)
		return false
	}
}

func (p *mirrorPool) recordFailure(
	idx int,
	gen uint64,
	err error,
	now time.Time,
	baseRetryWait time.Duration,
	countSessionTransient bool,
) bool {
	if gen != p.gen || idx < 0 || idx >= len(p.entries) {
		return false
	}
	return p.recordMirrorFailure(p.entries[idx], err, now, baseRetryWait, countSessionTransient)
}

func (p *mirrorPool) recordEvictionPenalty(idx int, gen uint64, err error, now time.Time, basePenalty time.Duration, countSession bool) {
	if gen != p.gen || idx < 0 || idx >= len(p.entries) {
		return
	}
	m := p.entries[idx]
	if m.expired || m.fatal {
		return
	}
	m.lastErr = err
	p.lastErr = err
	m.consecutiveErrs++
	m.totalErrs++
	if countSession {
		p.consecutiveTransient++
	}
	backoff := computeBackoff(basePenalty, m.consecutiveErrs, err)
	m.penalizedUntil = now.Add(backoff)
}

func (p *mirrorPool) applyProbeOutcomes(
	outcomes []mirrorProbeOutcome,
	primaryIdx int,
	now time.Time,
	baseRetryWait time.Duration,
	gen uint64,
) {
	if gen != p.gen {
		return
	}
	for _, r := range outcomes {
		if r.index < 0 || r.index >= len(p.entries) {
			continue
		}
		m := p.entries[r.index]
		m.probeRTT = r.rtt
		if r.err == nil {
			m.probed = true
			m.etag = r.meta.ETag
			m.lastModified = r.meta.LastModified
			if r.meta.FinalURI != "" {
				m.currentURI = r.meta.FinalURI
			}
			continue
		}
		if r.stragglerCut {
			continue
		}
		p.recordMirrorFailure(m, r.err, now, baseRetryWait, false)
	}
	if primaryIdx >= 0 && primaryIdx < len(p.entries) {
		p.cursor = primaryIdx
	}
}

func (p *mirrorPool) terminalTransientError() error {
	if p.lastErr != nil {
		return p.lastErr
	}
	return ports.ErrTransientRemote
}

func (p *mirrorPool) terminalDeadError() error {
	var fatalErr error
	for _, m := range p.entries {
		if m.expired && m.lastErr != nil {
			return m.lastErr
		}
		if m.fatal && fatalErr == nil && m.lastErr != nil {
			fatalErr = m.lastErr
		}
	}
	if fatalErr != nil {
		return fatalErr
	}
	if p.lastErr != nil {
		return p.lastErr
	}
	return ports.ErrFatalRemote
}

func computeBackoff(base time.Duration, attempt int, err error) time.Duration {
	if base <= 0 {
		base = minBackoffDuration
	}
	if base > maxRetryAfterCap {
		base = maxRetryAfterCap
	}
	shift := 0
	if attempt > 1 {
		shift = min(attempt-1, maxBackoffShift)
	}
	capDur := max(safeShiftDuration(base, maxBackoffShift, maxRetryAfterCap), maxBackoffFloor)
	backoff := safeShiftDuration(base, shift, capDur)
	if re, ok := errors.AsType[*ports.RemoteError](err); ok && re.RetryAfter > backoff {
		backoff = min(re.RetryAfter, maxRetryAfterCap)
	}
	return backoff
}

func safeShiftDuration(base time.Duration, shift int, limit time.Duration) time.Duration {
	if base >= limit {
		return limit
	}
	v := base
	for range shift {
		if v > limit/2 {
			return limit
		}
		v *= 2
	}
	return v
}

func cloneMirrorURIs(uris []string) []string {
	return slices.Clone(uris)
}
