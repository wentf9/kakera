package bt

import (
	"context"
	"errors"
	"slices"

	"github.com/anacrolix/torrent"
)

const (
	keyBTListenPort                    = "bt.listen_port"
	keyBTEnableDHT                     = "bt.enable_dht"
	keyBTEnablePEX                     = "bt.enable_pex"
	keyBTEnableLPD                     = "bt.enable_lpd"
	keyBTEnablePortForwarding          = "bt.enable_port_forwarding"
	keyBTPeerIDPrefix                  = "bt.peer_id_prefix"
	keyBTUserAgent                     = "bt.user_agent"
	keyNetworkIPPreference             = "network.ip_preference"
	keyBTTrackerSubscribeURLs          = "bt.tracker_subscribe_urls"
	keyBTTrackerRefreshInterval        = "bt.tracker_refresh_interval"
	keyBTAntiLeechAllowedCIDRs         = "bt.anti_leech.allowed_cidrs"
	keyBTAntiLeechAllowedClientNames   = "bt.anti_leech.allowed_client_names"
	keyBTAntiLeechAllowedPeerIDs       = "bt.anti_leech.allowed_peer_ids"
	keyBTAntiLeechBanTTL               = "bt.anti_leech.ban_ttl"
	keyBTAntiLeechBlockedCIDRs         = "bt.anti_leech.blocked_cidrs"
	keyBTAntiLeechBlockedClientNames   = "bt.anti_leech.blocked_client_names"
	keyBTAntiLeechBlockedPeerIDs       = "bt.anti_leech.blocked_peer_ids"
	keyBTAntiLeechEnabled              = "bt.anti_leech.enabled"
	keyBTAntiLeechIgnorePrivateIPs     = "bt.anti_leech.ignore_private_ips"
	keyBTAntiLeechMaxProgressDiff      = "bt.anti_leech.max_progress_diff"
	keyBTAntiLeechMaxRewindDiff        = "bt.anti_leech.max_rewind_diff"
	keyBTAntiLeechMaxUnreportedBytes   = "bt.anti_leech.max_unreported_bytes"
	keyBTAntiLeechMaxUploadRatio       = "bt.anti_leech.max_upload_ratio"
	keyBTAntiLeechMinTorrentSize       = "bt.anti_leech.min_torrent_size"
	keyBTAntiLeechMinUploadBytes       = "bt.anti_leech.min_upload_bytes"
	keyBTAntiLeechMode                 = "bt.anti_leech.mode"
	keyBTAntiLeechPersistBans          = "bt.anti_leech.persist_bans"
	keyBTAntiLeechProgressCheatEnabled = "bt.anti_leech.progress_cheat_enabled"
	keyBTAntiLeechRuleRefreshInterval  = "bt.anti_leech.rule_refresh_interval"
	keyBTAntiLeechRuleSubscribeURLs    = "bt.anti_leech.rule_subscribe_urls"
	keyBTAntiLeechStallUploadMinBytes  = "bt.anti_leech.stall_upload_min_bytes"
	keyBTAntiLeechStallUploadPause     = "bt.anti_leech.stall_upload_pause_enabled"
	keyBTAntiLeechStallUploadTimeout   = "bt.anti_leech.stall_upload_timeout"
	keyBTAntiLeechStrictTitForTat      = "bt.anti_leech.strict_tit_for_tat"
	keyBTAntiLeechUseBuiltinRules      = "bt.anti_leech.use_builtin_rules"
)

func (e *Engine) UpdateConfig(upd RuntimeConfigUpdate) (UpdateResult, error) {
	if e == nil || !e.valid {
		return UpdateResult{}, ErrInvalidEngine
	}
	e.configMu.Lock()
	defer e.configMu.Unlock()

	if err := e.checkUsable(); err != nil {
		return UpdateResult{}, err
	}
	norm, alRules, err := validateAndNormalizeRuntimeUpdateWithRules(upd)
	if err != nil {
		return UpdateResult{}, err
	}

	trackerApplied, err := e.reconcileTrackerSub(norm)
	if err != nil {
		return UpdateResult{}, err
	}
	clientApplied, clientDeferred, err := e.applyClientRuntimeConfig(norm.Client)
	if err != nil {
		return UpdateResult{}, err
	}
	antiLeechApplied, err := e.applyAntiLeechConfig(norm.AntiLeech, alRules)
	if err != nil {
		return UpdateResult{}, err
	}
	if err := e.reconcileAntiLeechRuleSub(norm); err != nil {
		return UpdateResult{}, err
	}

	applied := append(trackerApplied, clientApplied...)
	for _, key := range antiLeechApplied {
		if !slices.Contains(clientDeferred, key) {
			applied = append(applied, key)
		}
	}
	slices.Sort(applied)
	applied = slices.Compact(applied)
	if len(applied) == 0 {
		applied = nil
	}
	slices.Sort(clientDeferred)
	clientDeferred = slices.Compact(clientDeferred)
	if len(clientDeferred) == 0 {
		clientDeferred = nil
	}
	return UpdateResult{
		Applied:           applied,
		DeferredUntilIdle: clientDeferred,
	}, nil
}

func (e *Engine) StartDeferredSubscribers() error {
	if err := e.checkUsable(); err != nil {
		return err
	}
	e.configMu.Lock()
	defer e.configMu.Unlock()

	if err := e.checkUsable(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return ErrEngineClosed
	}
	sub := e.trackerSub
	ruleSub := e.ruleSub
	e.mu.Unlock()

	var errs []error
	if err := e.startTrackerSub(sub); err != nil {
		if errors.Is(err, ErrEngineClosed) {
			return ErrEngineClosed
		}
		errs = append(errs, err)
	}
	if err := e.startRuleSub(ruleSub); err != nil {
		if errors.Is(err, ErrEngineClosed) {
			return ErrEngineClosed
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *Engine) StopTrackerSubscriber() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	e.configMu.Lock()
	defer e.configMu.Unlock()

	if err := e.checkUsable(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return ErrEngineClosed
	}
	oldSub := e.trackerSub
	e.trackerSub = nil
	e.mu.Unlock()

	if oldSub != nil {
		return oldSub.Close()
	}
	return nil
}

func (e *Engine) RetireIfIdle() bool {
	if !e.IsValid() {
		return false
	}
	e.mu.Lock()
	e.waitRetiringLocked()
	if !e.clientStale || len(e.sessions) != 0 || e.closed.Load() {
		e.mu.Unlock()
		return false
	}
	ch, detached := e.promotePendingLocked()
	e.mu.Unlock()

	if ch != nil {
		_ = e.closeDetachedClients(ch, detached)
	}
	e.notifyClientActivated()
	return true
}

func (e *Engine) ActiveSessionCount() int {
	if !e.IsValid() {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() {
		return 0
	}
	return len(e.sessions)
}

func (e *Engine) EffectiveClientConfig() ClientRuntimeConfig {
	if !e.IsValid() {
		return ClientRuntimeConfig{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() {
		return ClientRuntimeConfig{}
	}
	return e.activeClientCfg
}

func (e *Engine) PendingFields() []string {
	if !e.IsValid() {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() || !e.clientStale || e.pendingClientCfg == nil {
		return nil
	}
	fields := diffClientRuntimeConfig(e.activeClientCfg, *e.pendingClientCfg)
	slices.Sort(fields)
	return fields
}

func (e *Engine) reconcileTrackerSub(norm RuntimeConfigUpdate) ([]string, error) {
	wantSub := len(norm.TrackerSubscribeURLs) > 0

	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return nil, ErrEngineClosed
	}
	urlsChanged := !slices.Equal(e.trackerURLs, norm.TrackerSubscribeURLs)
	intervalChanged := e.trackerRefreshInterval != norm.TrackerRefreshInterval
	curSub := e.trackerSub
	subChanged := trackerSubDiffers(curSub, norm)
	needStop := curSub != nil && (!wantSub || subChanged)
	needStart := wantSub && (curSub == nil || subChanged)

	if !needStop && !needStart {
		e.storeTrackerDesiredLocked(norm)
		e.mu.Unlock()
		return trackerAppliedKeys(urlsChanged, intervalChanged), nil
	}
	var oldSub *trackerSubscriber
	if needStop {
		oldSub = curSub
		e.trackerSub = nil
	}
	switching := needStop && needStart
	if switching {
		e.trackerSubSwitching = true
	}
	e.mu.Unlock()
	if switching {
		defer func() {
			if switching {
				e.clearTrackerSubSwitching()
			}
		}()
	}

	if oldSub != nil {
		_ = oldSub.Close()
	}
	nextSub, err := e.prepareTrackerSubscriberIfNeeded(needStart, norm)
	if err != nil {
		return nil, err
	}

	e.mu.Lock()
	if e.closed.Load() {
		e.trackerSubSwitching = false
		switching = false
		e.mu.Unlock()
		if nextSub != nil {
			_ = nextSub.Close()
		}
		return nil, ErrEngineClosed
	}
	if needStart {
		e.trackerSub = nextSub
	}
	e.trackerSubSwitching = false
	switching = false
	e.storeTrackerDesiredLocked(norm)
	e.mu.Unlock()

	if !norm.DeferSubscriberStart {
		if err := e.startTrackerSub(nextSub); err != nil {
			return nil, err
		}
	}
	return trackerAppliedKeys(urlsChanged, intervalChanged), nil
}

func (e *Engine) clearTrackerSubSwitching() {
	e.mu.Lock()
	e.trackerSubSwitching = false
	e.mu.Unlock()
}

func (e *Engine) startTrackerSub(sub *trackerSubscriber) error {
	if sub == nil {
		return nil
	}
	if err := sub.start(); err != nil {
		e.clearTrackerSubIfMatch(sub)
		_ = sub.Close()
		if e.closed.Load() {
			return ErrEngineClosed
		}
		return err
	}
	return nil
}

func trackerSubDiffers(curSub *trackerSubscriber, norm RuntimeConfigUpdate) bool {
	if curSub == nil {
		return false
	}
	return !slices.Equal(curSub.urls, norm.TrackerSubscribeURLs) ||
		curSub.interval != norm.TrackerRefreshInterval ||
		curSub.userAgent != norm.Client.UserAgent
}

func (e *Engine) prepareTrackerSubscriberIfNeeded(needStart bool, norm RuntimeConfigUpdate) (*trackerSubscriber, error) {
	if !needStart {
		return nil, nil
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	subCfg := e.cfg
	subCfg.TrackerSubscribeURLs = slices.Clone(norm.TrackerSubscribeURLs)
	subCfg.TrackerRefreshInterval = norm.TrackerRefreshInterval
	subCfg.UserAgent = norm.Client.UserAgent
	return newTrackerSubscriberPaused(subCfg, e.logger, e.applySubscribedTrackersToPublicSessions)
}

func (e *Engine) clearTrackerSubIfMatch(target *trackerSubscriber) {
	e.mu.Lock()
	if e.trackerSub == target {
		e.trackerSub = nil
	}
	e.mu.Unlock()
}

func (e *Engine) storeTrackerDesiredLocked(norm RuntimeConfigUpdate) {
	e.trackerURLs = slices.Clone(norm.TrackerSubscribeURLs)
	e.trackerRefreshInterval = norm.TrackerRefreshInterval
	e.desiredTrackerUA = norm.Client.UserAgent
}

func trackerAppliedKeys(urlsChanged, intervalChanged bool) []string {
	var applied []string
	if urlsChanged {
		applied = append(applied, keyBTTrackerSubscribeURLs)
	}
	if intervalChanged {
		applied = append(applied, keyBTTrackerRefreshInterval)
	}
	return applied
}

func (e *Engine) applyClientRuntimeConfig(next ClientRuntimeConfig) (applied, deferred []string, err error) {
	e.mu.Lock()
	e.waitRetiringLocked()
	if e.closed.Load() {
		e.mu.Unlock()
		return nil, nil, ErrEngineClosed
	}

	active := e.activeClientCfg
	desired := active
	if e.pendingClientCfg != nil {
		desired = *e.pendingClientCfg
	}

	if next == active {
		if !e.clientStale {
			e.mu.Unlock()
			return nil, nil, nil
		}
		e.pendingClientCfg = nil
		e.clientStale = false
		e.mu.Unlock()
		return diffClientRuntimeConfig(desired, next), nil, nil
	}

	if len(e.sessions) == 0 {
		e.activeClientCfg = next
		e.pendingClientCfg = nil
		e.clientStale = false
		detached := e.detachClientsLocked()
		var ch chan struct{}
		if detached.hasAny() {
			ch = e.beginRetireLocked()
		}
		e.mu.Unlock()
		if ch != nil {
			_ = e.closeDetachedClients(ch, detached)
		}
		return diffClientRuntimeConfig(desired, next), nil, nil
	}

	cp := next
	e.pendingClientCfg = &cp
	e.clientStale = true
	e.mu.Unlock()
	applied, deferred = diffActiveClientUpdate(active, desired, next)
	return applied, deferred, nil
}

func diffClientRuntimeConfig(a, b ClientRuntimeConfig) []string {
	var diff []string
	if a.ListenPort != b.ListenPort {
		diff = append(diff, keyBTListenPort)
	}
	if a.EnableDHT != b.EnableDHT {
		diff = append(diff, keyBTEnableDHT)
	}
	if a.EnablePEX != b.EnablePEX {
		diff = append(diff, keyBTEnablePEX)
	}
	if a.EnableLPD != b.EnableLPD {
		diff = append(diff, keyBTEnableLPD)
	}
	if a.NoDefaultPortForwarding != b.NoDefaultPortForwarding {
		diff = append(diff, keyBTEnablePortForwarding)
	}
	if a.PeerIDPrefix != b.PeerIDPrefix {
		diff = append(diff, keyBTPeerIDPrefix)
	}
	if a.UserAgent != b.UserAgent {
		diff = append(diff, keyBTUserAgent)
	}
	if a.DisableIPv6 != b.DisableIPv6 {
		diff = append(diff, keyNetworkIPPreference)
	}
	if a.DisableAggressiveUpload != b.DisableAggressiveUpload {
		diff = append(diff, keyBTAntiLeechStrictTitForTat)
	}
	return diff
}

func (e *Engine) applyAntiLeechConfig(next AntiLeechConfig, rules *compiledAntiLeechRules) ([]string, error) {
	return e.applyAntiLeechConfigWithPersistence(next, rules)
}

func diffAntiLeechConfig(prev, next AntiLeechConfig) []string {
	diff := diffAntiLeechScalars(prev, next)
	return append(diff, diffAntiLeechSlices(prev, next)...)
}

func diffAntiLeechScalars(prev, next AntiLeechConfig) []string {
	var diff []string
	if prev.Enabled != next.Enabled {
		diff = append(diff, keyBTAntiLeechEnabled)
	}
	if prev.Mode != next.Mode {
		diff = append(diff, keyBTAntiLeechMode)
	}
	if prev.BanTTL != next.BanTTL {
		diff = append(diff, keyBTAntiLeechBanTTL)
	}
	if prev.PersistBans != next.PersistBans {
		diff = append(diff, keyBTAntiLeechPersistBans)
	}
	if prev.UseBuiltinRules != next.UseBuiltinRules {
		diff = append(diff, keyBTAntiLeechUseBuiltinRules)
	}
	if prev.IgnorePrivateIPs != next.IgnorePrivateIPs {
		diff = append(diff, keyBTAntiLeechIgnorePrivateIPs)
	}
	if prev.StrictTitForTat != next.StrictTitForTat {
		diff = append(diff, keyBTAntiLeechStrictTitForTat)
	}
	if prev.StallUploadPauseEnabled != next.StallUploadPauseEnabled {
		diff = append(diff, keyBTAntiLeechStallUploadPause)
	}
	if prev.StallUploadTimeout != next.StallUploadTimeout {
		diff = append(diff, keyBTAntiLeechStallUploadTimeout)
	}
	if prev.StallUploadMinBytes != next.StallUploadMinBytes {
		diff = append(diff, keyBTAntiLeechStallUploadMinBytes)
	}
	if prev.ProgressCheatEnabled != next.ProgressCheatEnabled {
		diff = append(diff, keyBTAntiLeechProgressCheatEnabled)
	}
	if prev.MinTorrentSize != next.MinTorrentSize {
		diff = append(diff, keyBTAntiLeechMinTorrentSize)
	}
	if prev.MinUploadBytes != next.MinUploadBytes {
		diff = append(diff, keyBTAntiLeechMinUploadBytes)
	}
	if prev.MaxUnreportedBytes != next.MaxUnreportedBytes {
		diff = append(diff, keyBTAntiLeechMaxUnreportedBytes)
	}
	if prev.MaxProgressDiff != next.MaxProgressDiff {
		diff = append(diff, keyBTAntiLeechMaxProgressDiff)
	}
	if prev.MaxRewindDiff != next.MaxRewindDiff {
		diff = append(diff, keyBTAntiLeechMaxRewindDiff)
	}
	if prev.MaxUploadRatio != next.MaxUploadRatio {
		diff = append(diff, keyBTAntiLeechMaxUploadRatio)
	}
	if prev.RuleRefreshInterval != next.RuleRefreshInterval {
		diff = append(diff, keyBTAntiLeechRuleRefreshInterval)
	}
	return diff
}

func diffAntiLeechSlices(prev, next AntiLeechConfig) []string {
	var diff []string
	if !slices.Equal(prev.AllowedCIDRs, next.AllowedCIDRs) {
		diff = append(diff, keyBTAntiLeechAllowedCIDRs)
	}
	if !slices.Equal(prev.BlockedCIDRs, next.BlockedCIDRs) {
		diff = append(diff, keyBTAntiLeechBlockedCIDRs)
	}
	if !slices.Equal(prev.AllowedPeerIDs, next.AllowedPeerIDs) {
		diff = append(diff, keyBTAntiLeechAllowedPeerIDs)
	}
	if !slices.Equal(prev.BlockedPeerIDs, next.BlockedPeerIDs) {
		diff = append(diff, keyBTAntiLeechBlockedPeerIDs)
	}
	if !slices.Equal(prev.AllowedClientNames, next.AllowedClientNames) {
		diff = append(diff, keyBTAntiLeechAllowedClientNames)
	}
	if !slices.Equal(prev.BlockedClientNames, next.BlockedClientNames) {
		diff = append(diff, keyBTAntiLeechBlockedClientNames)
	}
	if !slices.Equal(prev.RuleSubscribeURLs, next.RuleSubscribeURLs) {
		diff = append(diff, keyBTAntiLeechRuleSubscribeURLs)
	}
	return diff
}

func diffActiveClientUpdate(active, desired, next ClientRuntimeConfig) (applied, deferred []string) {
	classify := func(key string, sameAsActive, sameAsDesired bool) {
		if sameAsActive && !sameAsDesired {
			applied = append(applied, key)
		} else if !sameAsActive && !sameAsDesired {
			deferred = append(deferred, key)
		}
	}
	classify(keyBTListenPort, next.ListenPort == active.ListenPort, next.ListenPort == desired.ListenPort)
	classify(keyBTEnableDHT, next.EnableDHT == active.EnableDHT, next.EnableDHT == desired.EnableDHT)
	classify(keyBTEnablePEX, next.EnablePEX == active.EnablePEX, next.EnablePEX == desired.EnablePEX)
	classify(keyBTEnableLPD, next.EnableLPD == active.EnableLPD, next.EnableLPD == desired.EnableLPD)
	classify(keyBTEnablePortForwarding, next.NoDefaultPortForwarding == active.NoDefaultPortForwarding, next.NoDefaultPortForwarding == desired.NoDefaultPortForwarding)
	classify(keyBTPeerIDPrefix, next.PeerIDPrefix == active.PeerIDPrefix, next.PeerIDPrefix == desired.PeerIDPrefix)
	classify(keyBTUserAgent, next.UserAgent == active.UserAgent, next.UserAgent == desired.UserAgent)
	classify(keyNetworkIPPreference, next.DisableIPv6 == active.DisableIPv6, next.DisableIPv6 == desired.DisableIPv6)
	classify(keyBTAntiLeechStrictTitForTat, next.DisableAggressiveUpload == active.DisableAggressiveUpload, next.DisableAggressiveUpload == desired.DisableAggressiveUpload)
	return applied, deferred
}

func (e *Engine) waitRetiringLocked() {
	for e.retiringDone != nil {
		ch := e.retiringDone
		e.mu.Unlock()
		<-ch
		e.mu.Lock()
	}
}

func (e *Engine) waitRetiringContextLocked(ctx context.Context) error {
	for e.retiringDone != nil {
		ch := e.retiringDone
		e.mu.Unlock()
		select {
		case <-ch:
			e.mu.Lock()
		case <-ctx.Done():
			e.mu.Lock()
			return ctx.Err()
		}
	}
	return nil
}

func (e *Engine) beginRetireLocked() chan struct{} {
	ch := make(chan struct{})
	e.retiringDone = ch
	return ch
}

type detachedClients struct {
	pub        *torrent.Client
	priv       *torrent.Client
	pubCompat  *trackerHTTPCompatBridge
	privCompat *trackerHTTPCompatBridge
}

func (d detachedClients) hasAny() bool {
	return d.pub != nil || d.priv != nil || d.pubCompat != nil || d.privCompat != nil
}

func (e *Engine) detachClientsLocked() detachedClients {
	detached := detachedClients{
		pub:        e.publicClient,
		priv:       e.privateClient,
		pubCompat:  e.publicTrackerCompat,
		privCompat: e.privateTrackerCompat,
	}
	e.publicClient = nil
	e.privateClient = nil
	e.publicPeers = nil
	e.privatePeers = nil
	e.publicTrackerCompat = nil
	e.privateTrackerCompat = nil
	if e.publicTrackers != nil {
		e.publicTrackers.Clear()
		e.publicTrackers = nil
	}
	if e.privateTrackers != nil {
		e.privateTrackers.Clear()
		e.privateTrackers = nil
	}
	e.publicCompliance = clientComplianceSnapshot{}
	e.privateCompliance = clientComplianceSnapshot{}
	return detached
}

func (e *Engine) promotePendingLocked() (chan struct{}, detachedClients) {
	if e.pendingClientCfg != nil {
		e.activeClientCfg = *e.pendingClientCfg
		e.pendingClientCfg = nil
	}
	e.clientStale = false
	detached := e.detachClientsLocked()
	var ch chan struct{}
	if detached.hasAny() {
		ch = e.beginRetireLocked()
	}
	return ch, detached
}

func (e *Engine) closeDetachedClients(ch chan struct{}, detached detachedClients) []error {
	defer func() {
		e.mu.Lock()
		if e.retiringDone == ch {
			e.retiringDone = nil
		}
		close(ch)
		e.mu.Unlock()
	}()
	defer func() {
		if detached.privCompat != nil {
			detached.privCompat.Close()
		}
		if detached.pubCompat != nil {
			detached.pubCompat.Close()
		}
	}()
	var errs []error
	if detached.priv != nil {
		errs = append(errs, detached.priv.Close()...)
	}
	if detached.pub != nil {
		errs = append(errs, detached.pub.Close()...)
	}
	return errs
}

func (e *Engine) notifyClientActivated() {
	if e.onClientActivated != nil && !e.closed.Load() {
		e.onClientActivated()
	}
}
