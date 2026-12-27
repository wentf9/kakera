package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/dash"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/engine/hls"
)

const (
	sftpKnownHostsDigestKey          = "sftp_known_hosts"
	sftpPrivateKeyDigestKey          = "sftp_private_key"
	defaultBTTrackerConfigSyncWindow = 5 * time.Second
)

type btPostReloadSync struct {
	waitInitialTrackers   bool
	asyncRefreshTrackers  bool
	asyncRefreshAntiLeech bool
}

func (s btPostReloadSync) hasAsync() bool {
	return s.asyncRefreshTrackers || s.asyncRefreshAntiLeech
}

func (s btPostReloadSync) isZero() bool {
	return !s.waitInitialTrackers && !s.hasAsync()
}

type stagedProtocolReload struct {
	s3                 *extproto.PreparedS3Update
	sftp               *extproto.PreparedSFTPUpdate
	sftpRotated        bool
	sftpUpdateDigests  bool
	hasKnownHosts      bool
	knownHostsDigest   [32]byte
	hasPrivateKey      bool
	privateKeyDigest   [32]byte
	bt                 *stagedBTReload
	btDeferredSubStart bool
	hlsPolicyChanged   bool
	nextHLSPolicy      hls.StreamingPolicy
	dashPolicyChanged  bool
	nextDASHPolicy     dash.StreamingPolicy
	dashEnabledChanged bool
	nextDASHEnabled    bool
}

func (s *stagedProtocolReload) abort() {
	if s == nil {
		return
	}
	if s.s3 != nil {
		s.s3.Abort()
		s.s3 = nil
	}
	if s.sftp != nil {
		s.sftp.Abort()
		s.sftp = nil
	}
	if s.bt != nil {
		s.bt.abort()
		s.bt = nil
	}
}

func abortStagedReloads(
	stagedProto *stagedProtocolReload,
	stagedNet *stagedNetworkReload,
	stagedCore *stagedCoreReload,
	staged *stagedEntryReload,
) {
	stagedProto.abort()
	stagedNet.abort()
	stagedCore.abort()
	staged.abort()
}

func mergeFileDigests(sets ...map[string][32]byte) map[string][32]byte {
	total := 0
	for _, m := range sets {
		total += len(m)
	}
	if total == 0 {
		return nil
	}
	out := make(map[string][32]byte, total)
	for _, m := range sets {
		maps.Copy(out, m)
	}
	return out
}

func wrapProtocolPreflightErr(err error) error {
	if err == nil ||
		errors.Is(err, config.ErrInvalidConfig) ||
		errors.Is(err, extproto.ErrEngineClosed) ||
		errors.Is(err, extproto.ErrInvalidEngine) ||
		errors.Is(err, bt.ErrEngineClosed) ||
		errors.Is(err, bt.ErrInvalidEngine) ||
		errors.Is(err, hls.ErrEngineClosed) ||
		errors.Is(err, dash.ErrEngineClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
}

func s3ConfigFromApp(base extproto.BaseConfig, cfg config.S3Config) extproto.S3Config {
	return extproto.S3Config{
		BaseConfig:      base,
		Endpoint:        cfg.Endpoint,
		Region:          cfg.Region,
		AccessKeyID:     cfg.AccessKeyID,
		SecretAccessKey: cfg.SecretAccessKey,
		UsePathStyle:    cfg.UsePathStyle,
		SkipVerifyTLS:   cfg.SkipVerifyTLS,
	}
}

func s3ConfigEqual(a, b config.S3Config) bool {
	return a.Endpoint == b.Endpoint &&
		a.Region == b.Region &&
		a.AccessKeyID == b.AccessKeyID &&
		secretBoxEqual(a.SecretAccessKey, b.SecretAccessKey) &&
		a.UsePathStyle == b.UsePathStyle &&
		a.SkipVerifyTLS == b.SkipVerifyTLS
}

func sftpConfigEqual(a, b config.SFTPConfig) bool {
	return a.KnownHostsFile == b.KnownHostsFile &&
		a.PrivateKeyFile == b.PrivateKeyFile &&
		a.Username == b.Username &&
		secretBoxEqual(a.Password, b.Password) &&
		secretBoxEqual(a.Passphrase, b.Passphrase)
}

func btConfigEqual(a, b config.BitTorrentConfig) bool {
	return a.Enabled == b.Enabled &&
		a.ListenPort == b.ListenPort &&
		a.EnableDHT == b.EnableDHT &&
		a.EnablePEX == b.EnablePEX &&
		a.EnableLPD == b.EnableLPD &&
		a.EnablePortForwarding == b.EnablePortForwarding &&
		a.PeerIDPrefix == b.PeerIDPrefix &&
		a.UserAgent == b.UserAgent &&
		slices.Equal(a.TrackerSubscribeURLs, b.TrackerSubscribeURLs) &&
		a.TrackerRefreshInterval.Std() == b.TrackerRefreshInterval.Std() &&
		btAntiLeechConfigEqual(a.AntiLeech, b.AntiLeech)
}

func btAntiLeechConfigEqual(a, b config.BitTorrentAntiLeechConfig) bool {
	return a.Enabled == b.Enabled &&
		a.Mode == b.Mode &&
		a.BanTTL.Std() == b.BanTTL.Std() &&
		a.PersistBans == b.PersistBans &&
		a.UseBuiltinRules == b.UseBuiltinRules &&
		a.IgnorePrivateIPs == b.IgnorePrivateIPs &&
		a.StrictTitForTat == b.StrictTitForTat &&
		a.StallUploadPauseEnabled == b.StallUploadPauseEnabled &&
		a.StallUploadTimeout.Std() == b.StallUploadTimeout.Std() &&
		a.StallUploadMinBytes.Bytes() == b.StallUploadMinBytes.Bytes() &&
		a.ProgressCheatEnabled == b.ProgressCheatEnabled &&
		a.MinTorrentSize.Bytes() == b.MinTorrentSize.Bytes() &&
		a.MinUploadBytes.Bytes() == b.MinUploadBytes.Bytes() &&
		a.MaxUnreportedBytes.Bytes() == b.MaxUnreportedBytes.Bytes() &&
		a.MaxProgressDiff == b.MaxProgressDiff &&
		a.MaxRewindDiff == b.MaxRewindDiff &&
		a.MaxUploadRatio == b.MaxUploadRatio &&
		slices.Equal(a.AllowedCIDRs, b.AllowedCIDRs) &&
		slices.Equal(a.BlockedCIDRs, b.BlockedCIDRs) &&
		slices.Equal(a.AllowedPeerIDs, b.AllowedPeerIDs) &&
		slices.Equal(a.BlockedPeerIDs, b.BlockedPeerIDs) &&
		slices.Equal(a.AllowedClientNames, b.AllowedClientNames) &&
		slices.Equal(a.BlockedClientNames, b.BlockedClientNames) &&
		slices.Equal(a.RuleSubscribeURLs, b.RuleSubscribeURLs) &&
		a.RuleRefreshInterval.Std() == b.RuleRefreshInterval.Std()
}

func btAntiLeechConfigFromApp(src config.BitTorrentAntiLeechConfig) (bt.AntiLeechConfig, error) {
	mode, err := bt.ParseAntiLeechMode(src.Mode)
	if err != nil {
		return bt.AntiLeechConfig{}, err
	}
	return bt.AntiLeechConfig{
		Enabled:                 src.Enabled,
		Mode:                    mode,
		BanTTL:                  src.BanTTL.Std(),
		PersistBans:             src.PersistBans,
		UseBuiltinRules:         src.UseBuiltinRules,
		IgnorePrivateIPs:        src.IgnorePrivateIPs,
		StrictTitForTat:         src.StrictTitForTat,
		StallUploadPauseEnabled: src.StallUploadPauseEnabled,
		StallUploadTimeout:      src.StallUploadTimeout.Std(),
		StallUploadMinBytes:     src.StallUploadMinBytes.Bytes(),
		ProgressCheatEnabled:    src.ProgressCheatEnabled,
		MinTorrentSize:          src.MinTorrentSize.Bytes(),
		MinUploadBytes:          src.MinUploadBytes.Bytes(),
		MaxUnreportedBytes:      src.MaxUnreportedBytes.Bytes(),
		MaxProgressDiff:         src.MaxProgressDiff,
		MaxRewindDiff:           src.MaxRewindDiff,
		MaxUploadRatio:          src.MaxUploadRatio,
		AllowedCIDRs:            slices.Clone(src.AllowedCIDRs),
		BlockedCIDRs:            slices.Clone(src.BlockedCIDRs),
		AllowedPeerIDs:          slices.Clone(src.AllowedPeerIDs),
		BlockedPeerIDs:          slices.Clone(src.BlockedPeerIDs),
		AllowedClientNames:      slices.Clone(src.AllowedClientNames),
		BlockedClientNames:      slices.Clone(src.BlockedClientNames),
		RuleSubscribeURLs:       slices.Clone(src.RuleSubscribeURLs),
		RuleRefreshInterval:     src.RuleRefreshInterval.Std(),
	}, nil
}

func loadSFTPConfigWithDigests(
	base extproto.BaseConfig,
	sfs *osfs.ScopedFS,
	cfg config.SFTPConfig,
) (extproto.SFTPConfig, map[string][32]byte, error) {
	hostKeyCB := extproto.FailClosedHostKeyCallback()
	var digests map[string][32]byte
	if strings.TrimSpace(cfg.KnownHostsFile) != "" {
		khBytes, err := readScopedFile(sfs, cfg.KnownHostsFile, sftpKnownHostsDigestKey)
		if err != nil {
			return extproto.SFTPConfig{}, nil, err
		}
		var parseErr error
		hostKeyCB, parseErr = extproto.ParseKnownHostsCallback(khBytes)
		if parseErr != nil {
			return extproto.SFTPConfig{}, nil, fmt.Errorf("parse sftp known_hosts: %w", parseErr)
		}
		digests = map[string][32]byte{
			sftpKnownHostsDigestKey: sha256.Sum256(khBytes),
		}
	}

	keyBox := secret.None()
	if strings.TrimSpace(cfg.PrivateKeyFile) != "" {
		keyBytes, err := readScopedFile(sfs, cfg.PrivateKeyFile, sftpPrivateKeyDigestKey)
		if err != nil {
			return extproto.SFTPConfig{}, nil, err
		}
		if digests == nil {
			digests = make(map[string][32]byte, 1)
		}
		digests[sftpPrivateKeyDigestKey] = sha256.Sum256(keyBytes)
		keyBox = secret.New(string(keyBytes))
	}

	return extproto.SFTPConfig{
		BaseConfig:           base,
		HostKeyCallback:      hostKeyCB,
		Username:             cfg.Username,
		Password:             cfg.Password,
		PrivateKey:           keyBox,
		PrivateKeyPassphrase: cfg.Passphrase,
	}, digests, nil
}

func (r *configReloader) canSkipYAMLReloadLocked(reopenLog, forceClearRuntime bool) bool {
	return r.cfgPath.IsNone() && !forceClearRuntime &&
		(!reopenLog || r.active.Config.Log.File == "") &&
		(r.rpcServer == nil || r.active.Config.Server.TLSCert == "") &&
		!r.hasConfiguredSFTPFilesLocked() &&
		!r.hasConfiguredAuthFilesLocked()
}

func (r *configReloader) hasConfiguredAuthFilesLocked() bool {
	if r.active.Config == nil {
		return false
	}
	netCfg := r.active.Config.Network
	if r.cookieStore != nil && strings.TrimSpace(netCfg.CookiesFile) != "" {
		return true
	}
	return r.netrcStore != nil && netCfg.NetrcEnabled
}

func (r *configReloader) hasConfiguredSFTPFilesLocked() bool {
	if r.sftpEngine == nil || r.active.Config == nil {
		return false
	}
	sftpCfg := r.active.Config.ExtProto.SFTP
	return strings.TrimSpace(sftpCfg.KnownHostsFile) != "" || strings.TrimSpace(sftpCfg.PrivateKeyFile) != ""
}

func (r *configReloader) btPendingFieldsLocked() []string {
	if r.btWrapper == nil {
		return nil
	}
	return r.btWrapper.PendingFields()
}

func (r *configReloader) prepareProtocolReloadLocked(
	next *config.Config,
	probeSFTP, deferBTSubStart bool,
) (_ *stagedProtocolReload, retErr error) {
	if r.s3Engine == nil && r.sftpEngine == nil && r.btWrapper == nil && r.hlsEngine == nil && r.dashEngine == nil {
		return nil, nil
	}
	prev := r.active.Config
	staged := &stagedProtocolReload{}
	defer func() {
		if retErr != nil {
			staged.abort()
		}
	}()

	if r.s3Engine != nil && !s3ConfigEqual(prev.ExtProto.S3, next.ExtProto.S3) {
		prep, err := r.s3Engine.PrepareUpdate(s3ConfigFromApp(extproto.BaseConfig{}, next.ExtProto.S3))
		if err != nil {
			return nil, wrapProtocolPreflightErr(err)
		}
		staged.s3 = prep
	}

	if err := r.stageSFTPReloadLocked(staged, prev.ExtProto.SFTP, next.ExtProto.SFTP, probeSFTP); err != nil {
		return nil, err
	}

	if err := r.stageStreamingReloadLocked(staged, prev.Streaming, next.Streaming); err != nil {
		return nil, err
	}

	if r.btWrapper != nil && r.shouldStageBTReloadLocked(prev, next) {
		btStaged, err := r.btWrapper.PrepareWithDefer(next, deferBTSubStart)
		if err != nil {
			return nil, wrapProtocolPreflightErr(err)
		}
		staged.bt = btStaged
		staged.btDeferredSubStart = btStaged != nil && deferBTSubStart && btStaged.deferSubscriberStart
	}

	return staged, nil
}

func (r *configReloader) stageStreamingReloadLocked(
	staged *stagedProtocolReload,
	prev, next config.StreamingConfig,
) error {
	if streamingConfigEqual(prev, next) {
		return nil
	}
	if r.hlsEngine != nil {
		hlsPolicy, err := hlsStreamingPolicyFromConfig(next)
		if err != nil {
			return wrapProtocolPreflightErr(err)
		}
		staged.hlsPolicyChanged = true
		staged.nextHLSPolicy = hlsPolicy
	}
	if r.dashEngine != nil {
		dashPolicy, err := dashStreamingPolicyFromConfig(next)
		if err != nil {
			return wrapProtocolPreflightErr(err)
		}
		staged.dashPolicyChanged = true
		staged.nextDASHPolicy = dashPolicy
		if prev.DASHEnabled != next.DASHEnabled {
			staged.dashEnabledChanged = true
			staged.nextDASHEnabled = next.DASHEnabled
		}
	}
	return nil
}

func (r *configReloader) shouldStageBTReloadLocked(prev, next *config.Config) bool {
	if !btConfigEqual(prev.BT, next.BT) || isIPv6Disabled(prev) != isIPv6Disabled(next) {
		return true
	}
	return !next.BT.Enabled && len(r.btWrapper.PendingFields()) > 0
}

func (r *configReloader) stageSFTPReloadLocked(
	staged *stagedProtocolReload,
	prev, next config.SFTPConfig,
	probeFiles bool,
) error {
	if r.sftpEngine == nil {
		return nil
	}
	cfgChanged := !sftpConfigEqual(prev, next)
	prevKHPath := strings.TrimSpace(prev.KnownHostsFile)
	nextKHPath := strings.TrimSpace(next.KnownHostsFile)
	prevPKPath := strings.TrimSpace(prev.PrivateKeyFile)
	nextPKPath := strings.TrimSpace(next.PrivateKeyFile)
	if !cfgChanged && (!probeFiles || (nextKHPath == "" && nextPKPath == "")) {
		return nil
	}

	sftpCfg, digests, err := loadSFTPConfigWithDigests(extproto.BaseConfig{}, r.sfs, next)
	if err != nil {
		return wrapProtocolPreflightErr(err)
	}

	khDigest, khOK := digests[sftpKnownHostsDigestKey]
	pkDigest, pkOK := digests[sftpPrivateKeyDigestKey]
	prevKH, prevKHOK := r.fileDigests[sftpKnownHostsDigestKey]
	prevPK, prevPKOK := r.fileDigests[sftpPrivateKeyDigestKey]
	rotated := (prevKHPath == nextKHPath && khOK && (!prevKHOK || prevKH != khDigest)) ||
		(prevPKPath == nextPKPath && pkOK && (!prevPKOK || prevPK != pkDigest))
	if !cfgChanged && !rotated {
		return nil
	}

	prep, err := r.sftpEngine.PrepareUpdate(sftpCfg)
	if err != nil {
		return wrapProtocolPreflightErr(err)
	}
	staged.sftp = prep
	staged.sftpRotated = rotated
	staged.sftpUpdateDigests = true
	staged.hasKnownHosts = khOK
	staged.knownHostsDigest = khDigest
	staged.hasPrivateKey = pkOK
	staged.privateKeyDigest = pkDigest
	return nil
}

func (r *configReloader) commitProtocolReloadLocked(
	ctx context.Context,
	staged *stagedProtocolReload,
) (deferred []string, sftpRotated, btSubStartDeferred bool, err error) {
	if staged == nil {
		return nil, false, false, nil
	}
	defer staged.abort()

	var errs []error
	if staged.s3 != nil {
		s3Prep := staged.s3
		staged.s3 = nil
		if cErr := s3Prep.Commit(); cErr != nil {
			errs = append(errs, cErr)
		}
	}
	if staged.sftp != nil {
		sftpPrep := staged.sftp
		staged.sftp = nil
		if cErr := sftpPrep.Commit(); cErr != nil {
			errs = append(errs, cErr)
		} else {
			sftpRotated = staged.sftpRotated
			r.updateSFTPDigestsLocked(staged)
		}
	}
	if staged.hlsPolicyChanged && r.hlsEngine != nil {
		if cErr := r.hlsEngine.SetStreamingPolicy(staged.nextHLSPolicy); cErr != nil {
			errs = append(errs, cErr)
		}
	}
	if staged.dashPolicyChanged && r.dashEngine != nil {
		if cErr := r.dashEngine.SetStreamingPolicy(staged.nextDASHPolicy); cErr != nil {
			errs = append(errs, cErr)
		}
	}
	if staged.dashEnabledChanged && r.dashEngine != nil {
		r.dashEngine.SetEnabled(staged.nextDASHEnabled)
	}
	if len(errs) == 0 && staged.bt != nil && r.btWrapper != nil {
		btStaged := staged.bt
		staged.bt = nil
		btSubStartDeferred = staged.btDeferredSubStart
		res, cErr := r.btWrapper.Commit(ctx, btStaged)
		if cErr != nil {
			errs = append(errs, cErr)
		}
		if len(res.DeferredUntilIdle) > 0 {
			deferred = slices.Clone(res.DeferredUntilIdle)
		}
	}
	if len(errs) > 0 {
		return normalizeKeySlice(deferred), sftpRotated, btSubStartDeferred, errors.Join(errs...)
	}
	return normalizeKeySlice(deferred), sftpRotated, btSubStartDeferred, nil
}

func (r *configReloader) startDeferredBTSubscribersLocked(deferred bool) {
	if !deferred || r.btWrapper == nil {
		return
	}
	if err := r.btWrapper.StartDeferredSubscribers(); err != nil &&
		r.logger != nil &&
		!errors.Is(err, bt.ErrEngineClosed) {
		r.logger.Warn("start deferred bt subscribers after config reload failed",
			slog.String("error", redact.Error(err)),
		)
	}
}

func (r *configReloader) rollbackDeferredBTSubscribersLocked(ctx context.Context, deferred bool) {
	if !deferred || r.btWrapper == nil || r.active.Config == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbRollbackTimeout)
	defer cancel()
	if _, rbErr := r.btWrapper.Apply(rbCtx, r.active.Config); rbErr != nil &&
		r.logger != nil &&
		!errors.Is(rbErr, bt.ErrEngineClosed) {
		r.logger.Warn("rollback deferred bt subscribers after config reload failure failed",
			slog.String("error", redact.Error(rbErr)),
		)
	}
	r.refreshBTReadOnlyOptionsLocked()
}

func (r *configReloader) updateSFTPDigestsLocked(staged *stagedProtocolReload) {
	if !staged.sftpUpdateDigests {
		return
	}
	if staged.hasKnownHosts {
		if r.fileDigests == nil {
			r.fileDigests = make(map[string][32]byte, 2)
		}
		r.fileDigests[sftpKnownHostsDigestKey] = staged.knownHostsDigest
	} else {
		delete(r.fileDigests, sftpKnownHostsDigestKey)
	}
	if staged.hasPrivateKey {
		if r.fileDigests == nil {
			r.fileDigests = make(map[string][32]byte, 2)
		}
		r.fileDigests[sftpPrivateKeyDigestKey] = staged.privateKeyDigest
	} else {
		delete(r.fileDigests, sftpPrivateKeyDigestKey)
	}
}

func partitionAppliedAndDeferred(applied, deferred, requiresRestart []string) ([]string, []string) {
	cleanDeferred := subtractKeys(normalizeKeySlice(deferred), requiresRestart)
	cleanApplied := subtractKeys(normalizeKeySlice(applied), cleanDeferred)
	cleanApplied = subtractKeys(cleanApplied, requiresRestart)
	return cleanApplied, cleanDeferred
}

func normalizeKeySlice(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	out := slices.Clone(keys)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func subtractKeys(keys, exclude []string) []string {
	if len(keys) == 0 || len(exclude) == 0 {
		return keys
	}
	var out []string
	for _, k := range keys {
		if !slices.Contains(exclude, k) {
			out = append(out, k)
		}
	}
	return out
}

func normalizeBTUserAgent(ua string) string {
	if ua == "" {
		return bt.DefaultUserAgent
	}
	return ua
}

func (r *configReloader) classifyBTPostReloadSyncLocked(prev, next *config.Config) btPostReloadSync {
	if r.btWrapper == nil || prev == nil || next == nil || !next.BT.Enabled {
		return btPostReloadSync{}
	}
	netChanged := !networkDNSConfigEqual(prev.Network, next.Network) ||
		!prev.Proxy.Target.Equal(next.Proxy.Target) ||
		!slices.Equal(prev.Proxy.NoProxy, next.Proxy.NoProxy) ||
		!proxyRulesEqual(prev.Proxy.Rules, next.Proxy.Rules)

	uaChanged := normalizeBTUserAgent(prev.BT.UserAgent) != normalizeBTUserAgent(next.BT.UserAgent)

	hasTrackers := len(next.BT.TrackerSubscribeURLs) > 0
	trackerURLsOrEnableChanged := !prev.BT.Enabled ||
		!slices.Equal(prev.BT.TrackerSubscribeURLs, next.BT.TrackerSubscribeURLs)
	trackerSubRestarted := trackerURLsOrEnableChanged ||
		prev.BT.TrackerRefreshInterval.Std() != next.BT.TrackerRefreshInterval.Std() ||
		uaChanged

	hasAntiLeech := next.BT.AntiLeech.Enabled && len(next.BT.AntiLeech.RuleSubscribeURLs) > 0
	antiLeechSubRestarted := !prev.BT.Enabled ||
		!prev.BT.AntiLeech.Enabled ||
		!slices.Equal(prev.BT.AntiLeech.RuleSubscribeURLs, next.BT.AntiLeech.RuleSubscribeURLs) ||
		prev.BT.AntiLeech.RuleRefreshInterval.Std() != next.BT.AntiLeech.RuleRefreshInterval.Std() ||
		uaChanged

	return btPostReloadSync{
		waitInitialTrackers:   hasTrackers && trackerURLsOrEnableChanged,
		asyncRefreshTrackers:  hasTrackers && netChanged && !trackerSubRestarted,
		asyncRefreshAntiLeech: hasAntiLeech && netChanged && !antiLeechSubRestarted,
	}
}

func (r *configReloader) executeBTPostReloadSync(ctx context.Context, sync btPostReloadSync) {
	if sync.isZero() || r == nil || r.btWrapper == nil {
		return
	}
	if sync.hasAsync() {
		r.scheduleBTAsyncRefresh(sync)
	}
	if sync.waitInitialTrackers {
		r.waitBTTrackersAfterReload(ctx)
	}
}

func (r *configReloader) scheduleBTAsyncRefresh(sync btPostReloadSync) {
	if r == nil || r.btWrapper == nil {
		return
	}
	if sync.asyncRefreshTrackers {
		r.goDrainTask(func(gCtx context.Context) {
			if _, err := r.btWrapper.PreemptRefreshTrackers(gCtx); err != nil {
				r.logBTAsyncRefreshWarn("bt tracker subscription async refresh after config reload failed", err)
			}
		})
	}
	if sync.asyncRefreshAntiLeech {
		r.goDrainTask(func(gCtx context.Context) {
			if _, err := r.btWrapper.PreemptRefreshAntiLeechRules(gCtx); err != nil {
				r.logBTAsyncRefreshWarn("bt anti-leech rule subscription async refresh after config reload failed", err)
			}
		})
	}
}

func (r *configReloader) logBTAsyncRefreshWarn(msg string, err error) {
	if err == nil || r.logger == nil {
		return
	}
	if r.closeCtx != nil && r.closeCtx.Err() != nil {
		return
	}
	if errors.Is(err, bt.ErrEngineClosed) || errors.Is(err, bt.ErrIllegalState) || errors.Is(err, context.Canceled) {
		return
	}
	r.logger.Warn(msg, slog.String("error", redact.Error(err)))
}

func (r *configReloader) waitBTTrackersAfterReload(ctx context.Context) {
	if r == nil || r.btWrapper == nil {
		return
	}
	if r.closeCtx != nil && r.closeCtx.Err() != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	syncCtx, cancel := context.WithTimeout(ctx, defaultBTTrackerConfigSyncWindow)
	defer cancel()
	if r.closeCtx != nil {
		stopClose := context.AfterFunc(r.closeCtx, cancel)
		defer stopClose()
	}
	err := r.btWrapper.WaitTrackerSync(syncCtx)
	if err != nil &&
		r.logger != nil &&
		(r.closeCtx == nil || r.closeCtx.Err() == nil) &&
		!errors.Is(err, bt.ErrEngineClosed) &&
		!errors.Is(err, bt.ErrIllegalState) {
		r.logger.Warn("bt tracker subscription sync after config reload did not complete",
			slog.String("error", redact.Error(err)),
		)
	}
}
