package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/dash"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/engine/hls"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	maxConfigPatchDepth = 3
	configSchemaVersion = 1
)

//kakera:opaque
//kakera:failclosed
type runtimeConfigStoreAdapter struct {
	valid    bool
	reloader *reloaderSlot
}

var _ api.RuntimeConfigStore = (*runtimeConfigStoreAdapter)(nil)

func newRuntimeConfigStore(reloader *reloaderSlot) api.RuntimeConfigStore {
	if reloader == nil {
		return nil
	}
	return &runtimeConfigStoreAdapter{
		valid:    true,
		reloader: reloader,
	}
}

func (a *runtimeConfigStoreAdapter) IsValid() bool {
	return a != nil && a.valid && a.reloader != nil
}

func (a *runtimeConfigStoreAdapter) GetConfig(_ context.Context) (api.RuntimeConfigSnapshotDTO, error) {
	if !a.IsValid() {
		return api.RuntimeConfigSnapshotDTO{}, api.ErrHandlerClosed
	}
	reloader := a.reloader.load()
	if reloader == nil {
		return api.RuntimeConfigSnapshotDTO{}, api.ErrHandlerClosed
	}
	snap := reloader.Snapshot()
	return buildRuntimeConfigSnapshotDTO(&snap)
}

func (a *runtimeConfigStoreAdapter) PatchConfig(
	ctx context.Context,
	patch map[string]jsontext.Value,
	temporary, callerAuthenticated bool,
) (api.RuntimeConfigMutationDTO, func(), error) {
	if !a.IsValid() {
		return api.RuntimeConfigMutationDTO{}, nil, api.ErrHandlerClosed
	}
	reloader := a.reloader.load()
	if reloader == nil {
		return api.RuntimeConfigMutationDTO{}, nil, api.ErrHandlerClosed
	}
	sparse, err := flattenConfigPatch(patch)
	if err != nil {
		return api.RuntimeConfigMutationDTO{}, nil, err
	}
	report, err := reloader.ApplyPatch(ctx, sparse, temporary, callerAuthenticated)
	if err != nil {
		return api.RuntimeConfigMutationDTO{}, report.AfterResponseFlush, mapRuntimeConfigError(err)
	}
	snap := reloader.Snapshot()
	snapDTO, err := buildRuntimeConfigSnapshotDTO(&snap)
	if err != nil {
		return api.RuntimeConfigMutationDTO{}, report.AfterResponseFlush, err
	}
	return api.RuntimeConfigMutationDTO{
		Result:   buildReloadResultDTO(report),
		Snapshot: snapDTO,
	}, report.AfterResponseFlush, nil
}

func (a *runtimeConfigStoreAdapter) ResetConfig(
	ctx context.Context,
	keys []string,
	scope string,
	callerAuthenticated bool,
) (api.RuntimeConfigMutationDTO, func(), error) {
	if !a.IsValid() {
		return api.RuntimeConfigMutationDTO{}, nil, api.ErrHandlerClosed
	}
	reloader := a.reloader.load()
	if reloader == nil {
		return api.RuntimeConfigMutationDTO{}, nil, api.ErrHandlerClosed
	}
	if len(keys) == 0 {
		return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: keys must be a non-empty array", api.ErrBadRequest)
	}
	parsedScope, err := parseResetScope(scope)
	if err != nil {
		return api.RuntimeConfigMutationDTO{}, nil, err
	}
	report, err := reloader.ResetKeys(ctx, keys, parsedScope, callerAuthenticated)
	if err != nil {
		return api.RuntimeConfigMutationDTO{}, report.AfterResponseFlush, mapRuntimeConfigError(err)
	}
	snap := reloader.Snapshot()
	snapDTO, err := buildRuntimeConfigSnapshotDTO(&snap)
	if err != nil {
		return api.RuntimeConfigMutationDTO{}, report.AfterResponseFlush, err
	}
	return api.RuntimeConfigMutationDTO{
		Result:   buildReloadResultDTO(report),
		Snapshot: snapDTO,
	}, report.AfterResponseFlush, nil
}

func (a *runtimeConfigStoreAdapter) ReloadConfig(ctx context.Context, force, callerAuthenticated bool) (api.ReloadResultDTO, func(), error) {
	if !a.IsValid() {
		return api.ReloadResultDTO{}, nil, api.ErrHandlerClosed
	}
	reloader := a.reloader.load()
	if reloader == nil {
		return api.ReloadResultDTO{}, nil, api.ErrHandlerClosed
	}
	report, err := reloader.ReloadFromYAML(ctx, false, force, callerAuthenticated)
	if err != nil {
		return api.ReloadResultDTO{}, report.AfterResponseFlush, mapRuntimeConfigError(err)
	}
	return buildReloadResultDTO(report), report.AfterResponseFlush, nil
}

func parseResetScope(raw string) (ResetScope, error) {
	switch raw {
	case "", "all":
		return ResetScopeAll, nil
	case "db":
		return ResetScopeDB, nil
	case "runtime":
		return ResetScopeRuntime, nil
	default:
		return ResetScopeInvalid, fmt.Errorf("%w: invalid reset scope", api.ErrBadRequest)
	}
}

func buildReloadResultDTO(report ReloadReport) api.ReloadResultDTO {
	return api.ReloadResultDTO{
		Reloaded:          report.Reloaded,
		Unchanged:         report.Unchanged,
		Applied:           nonNilConfigStrings(report.Applied),
		DeferredUntilIdle: nonNilConfigStrings(report.DeferredUntilIdle),
		RequiresRestart:   nonNilConfigStrings(report.RequiresRestart),
	}
}

func buildRuntimeConfigSnapshotDTO(snap *ConfigSnapshot) (api.RuntimeConfigSnapshotDTO, error) {
	if snap == nil || len(snap.Sources) == 0 {
		return api.RuntimeConfigSnapshotDTO{}, api.ErrHandlerClosed
	}
	schema, err := buildConfigSchemaDTO()
	if err != nil {
		return api.RuntimeConfigSnapshotDTO{}, err
	}
	sources := make(map[string]string, len(snap.Sources))
	for k, src := range snap.Sources {
		sources[k] = src.String()
	}
	return api.RuntimeConfigSnapshotDTO{
		Values:           buildRuntimeConfigDTO(&snap.Config),
		Sources:          sources,
		Schema:           schema,
		DBOverrides:      nonNilConfigStrings(snap.DBOverrides),
		RuntimeOverrides: nonNilConfigStrings(snap.RuntimeOverrides),
		PendingFields:    nonNilConfigStrings(snap.PendingFields),
		BoundAddr:        snap.BoundAddr,
		ConfigFile:       snap.ConfigFile,
		HasSecret:        snap.HasSecret,
	}, nil
}

func buildConfigSchemaDTO() (api.ConfigSchemaDTO, error) {
	defaults, err := buildDefaultConfigFieldValues()
	if err != nil {
		return api.ConfigSchemaDTO{}, err
	}
	specs := config.AllFieldSpecs()
	sections := make([]string, 0, 15)
	seenSections := make(map[string]struct{}, 15)
	fields := make([]api.ConfigFieldSchemaDTO, 0, len(specs))
	for _, spec := range specs {
		sec := spec.Section()
		if _, ok := seenSections[sec]; !ok {
			seenSections[sec] = struct{}{}
			sections = append(sections, sec)
		}
		secretKind := ""
		if spec.SecretKind != config.SecretNone {
			secretKind = spec.SecretKind.String()
		}
		defVal := defaults[spec.Key]
		if spec.SecretKind == config.SecretScalar {
			defVal = jsontext.Value(`""`)
		}
		fields = append(fields, api.ConfigFieldSchemaDTO{
			Key:                  spec.Key,
			Section:              sec,
			Tier:                 spec.Tier.String(),
			ValueKind:            spec.ValueKind.WireKind(),
			Default:              defVal,
			EnvVar:               spec.EnvVar,
			ReadOnly:             spec.ReadOnly,
			StartupOnly:          spec.StartupOnly,
			Privileged:           spec.Privileged,
			DeferredWhenBTActive: spec.DeferredWhenBTActive,
			HasSecret:            spec.HasSecret,
			SecretKind:           secretKind,
			EnumValues:           spec.EnumValues(),
		})
	}
	return api.ConfigSchemaDTO{
		Version:  configSchemaVersion,
		Sections: sections,
		Fields:   fields,
	}, nil
}

func buildDefaultConfigFieldValues() (map[string]jsontext.Value, error) {
	raw, err := jsonv2.Marshal(buildRuntimeConfigDTO(config.DefaultConfig()), jsonv2.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("marshal default config schema values: %w", err)
	}
	var root map[string]jsontext.Value
	if err := jsonv2.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("unmarshal default config schema values: %w", err)
	}
	out := make(map[string]jsontext.Value, len(config.AllFieldSpecs()))
	if err := flattenSchemaDefaults("", root, 1, out); err != nil {
		return nil, err
	}
	return out, nil
}

func flattenSchemaDefaults(prefix string, obj map[string]jsontext.Value, depth int, out map[string]jsontext.Value) error {
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		fullKey := key
		if prefix != "" {
			fullKey = prefix + "." + key
		}
		val := jsontext.Value(bytes.TrimSpace(obj[key]))
		if _, isLeaf := config.LookupFieldSpec(fullKey); isLeaf {
			out[fullKey] = slices.Clone(val)
			continue
		}
		if depth >= maxConfigPatchDepth || val.Kind() != '{' {
			return fmt.Errorf("unexpected default config schema field %q", fullKey)
		}
		var nested map[string]jsontext.Value
		if err := jsonv2.Unmarshal(val, &nested); err != nil {
			return fmt.Errorf("decode default config schema section %q: %w", fullKey, err)
		}
		if err := flattenSchemaDefaults(fullKey, nested, depth+1, out); err != nil {
			return err
		}
	}
	return nil
}

func buildRuntimeConfigDTO(cfg *config.Config) api.RuntimeConfigDTO {
	allProxy := ""
	if cfg.Proxy.Target.IsValid() && cfg.Proxy.Target.Kind != ports.ProxyKindDirect {
		allProxy = cfg.Proxy.Target.String()
	}
	return api.RuntimeConfigDTO{
		Server: api.ServerConfigDTO{
			ListenAddr:      cfg.Server.ListenAddr,
			ListenPort:      cfg.Server.ListenPort,
			Secret:          redactConfigSecretBox(cfg.Server.Secret),
			CORSAllowOrigin: cfg.Server.CORSAllowOrigin,
			TLSCert:         cfg.Server.TLSCert,
			TLSKey:          cfg.Server.TLSKey,
		},
		Storage: api.StorageConfigDTO{
			Dir:                    cfg.Storage.Dir,
			TempDir:                cfg.Storage.TempDir,
			StateDir:               cfg.Storage.StateDir,
			DBName:                 cfg.Storage.DBName,
			PartSuffix:             cfg.Storage.PartSuffix,
			DiskBufferBudget:       cfg.Storage.DiskBufferBudget.String(),
			DiskBlockSize:          cfg.Storage.DiskBlockSize.String(),
			DuplicatePolicy:        cfg.Storage.DuplicatePolicy,
			AutoResume:             cfg.Storage.AutoResume,
			HistoryMaxItems:        cfg.Storage.HistoryMaxItems,
			HistoryMaxAgeDays:      cfg.Storage.HistoryMaxAgeDays,
			HistoryCleanupScope:    cfg.Storage.HistoryCleanupScope,
			HistoryCleanupInterval: cfg.Storage.HistoryCleanupInterval.String(),
			DiskSpaceMinFree:       cfg.Storage.DiskSpaceMinFree.String(),
			DiskSpaceCheckInterval: cfg.Storage.DiskSpaceCheckInterval.String(),
		},
		Log: api.LogConfigDTO{
			Level:      cfg.Log.Level,
			Format:     cfg.Log.Format,
			File:       cfg.Log.File,
			MaxSize:    cfg.Log.MaxSize.String(),
			MaxBackups: cfg.Log.MaxBackups,
		},
		Proxy: api.ProxyConfigDTO{
			AllProxy: allProxy,
			NoProxy:  nonNilConfigStrings(cfg.Proxy.NoProxy),
			Rules:    buildProxyRuleDTOs(cfg.Proxy.Rules),
		},
		Schedule: api.ScheduleConfigDTO{
			Enabled:      cfg.Schedule.Enabled,
			DefaultLimit: cfg.Schedule.DefaultLimit.String(),
			Windows:      buildRateWindowDTOs(cfg.Schedule.Windows),
		},
		Network: api.NetworkConfigDTO{
			DNSServers:   nonNilConfigStrings(cfg.Network.DNSServers),
			DoHURL:       cfg.Network.DoHURL,
			IPPreference: cfg.Network.IPPreference.String(),
			EnableHTTP3:  cfg.Network.EnableHTTP3,
			CookiesFile:  cfg.Network.CookiesFile,
			NetrcEnabled: cfg.Network.NetrcEnabled,
			NetrcPath:    cfg.Network.NetrcPath,
		},
		BT: api.BitTorrentConfigDTO{
			Enabled:                cfg.BT.Enabled,
			ListenPort:             cfg.BT.ListenPort,
			EnableDHT:              cfg.BT.EnableDHT,
			EnablePEX:              cfg.BT.EnablePEX,
			EnableLPD:              cfg.BT.EnableLPD,
			EnablePortForwarding:   cfg.BT.EnablePortForwarding,
			PeerIDPrefix:           cfg.BT.PeerIDPrefix,
			UserAgent:              cfg.BT.UserAgent,
			TrackerSubscribeURLs:   nonNilConfigStrings(cfg.BT.TrackerSubscribeURLs),
			TrackerRefreshInterval: cfg.BT.TrackerRefreshInterval.String(),
			AntiLeech: api.BitTorrentAntiLeechConfigDTO{
				Enabled:                 cfg.BT.AntiLeech.Enabled,
				Mode:                    cfg.BT.AntiLeech.Mode,
				BanTTL:                  cfg.BT.AntiLeech.BanTTL.String(),
				PersistBans:             cfg.BT.AntiLeech.PersistBans,
				UseBuiltinRules:         cfg.BT.AntiLeech.UseBuiltinRules,
				IgnorePrivateIPs:        cfg.BT.AntiLeech.IgnorePrivateIPs,
				StrictTitForTat:         cfg.BT.AntiLeech.StrictTitForTat,
				StallUploadPauseEnabled: cfg.BT.AntiLeech.StallUploadPauseEnabled,
				StallUploadTimeout:      cfg.BT.AntiLeech.StallUploadTimeout.String(),
				StallUploadMinBytes:     cfg.BT.AntiLeech.StallUploadMinBytes.String(),
				ProgressCheatEnabled:    cfg.BT.AntiLeech.ProgressCheatEnabled,
				MinTorrentSize:          cfg.BT.AntiLeech.MinTorrentSize.String(),
				MinUploadBytes:          cfg.BT.AntiLeech.MinUploadBytes.String(),
				MaxUnreportedBytes:      cfg.BT.AntiLeech.MaxUnreportedBytes.String(),
				MaxProgressDiff:         cfg.BT.AntiLeech.MaxProgressDiff,
				MaxRewindDiff:           cfg.BT.AntiLeech.MaxRewindDiff,
				MaxUploadRatio:          cfg.BT.AntiLeech.MaxUploadRatio,
				AllowedCIDRs:            nonNilConfigStrings(cfg.BT.AntiLeech.AllowedCIDRs),
				BlockedCIDRs:            nonNilConfigStrings(cfg.BT.AntiLeech.BlockedCIDRs),
				AllowedPeerIDs:          nonNilConfigStrings(cfg.BT.AntiLeech.AllowedPeerIDs),
				BlockedPeerIDs:          nonNilConfigStrings(cfg.BT.AntiLeech.BlockedPeerIDs),
				AllowedClientNames:      nonNilConfigStrings(cfg.BT.AntiLeech.AllowedClientNames),
				BlockedClientNames:      nonNilConfigStrings(cfg.BT.AntiLeech.BlockedClientNames),
				RuleSubscribeURLs:       nonNilConfigStrings(cfg.BT.AntiLeech.RuleSubscribeURLs),
				RuleRefreshInterval:     cfg.BT.AntiLeech.RuleRefreshInterval.String(),
			},
		},
		Hooks: api.HooksConfigDTO{
			OnDownloadStart:      cfg.Hooks.Scripts[fsm.HookStart],
			OnDownloadPause:      cfg.Hooks.Scripts[fsm.HookPause],
			OnDownloadStop:       cfg.Hooks.Scripts[fsm.HookStop],
			OnDownloadComplete:   cfg.Hooks.Scripts[fsm.HookComplete],
			OnDownloadError:      cfg.Hooks.Scripts[fsm.HookError],
			OnBTDownloadComplete: cfg.Hooks.Scripts[fsm.HookBtComplete],
			ShellTimeout:         cfg.Hooks.ShellTimeout.String(),
			Webhooks:             buildWebhookDTOs(cfg.Hooks.Webhooks),
		},
		WebUI: api.WebUIConfigDTO{
			Enabled: cfg.WebUI.Enabled,
			Dir:     cfg.WebUI.Dir,
		},
		API: api.APIConfigDTO{
			Enabled:       cfg.API.Enabled,
			EnableMetrics: cfg.API.EnableMetrics,
			EnablePprof:   cfg.API.EnablePprof,
		},
		Compat: api.CompatConfigDTO{
			Aria2: api.CompatAria2ConfigDTO{
				Enabled:       cfg.Compat.Aria2.Enabled,
				PathPrefix:    cfg.Compat.Aria2.PathPrefix,
				Secret:        redactConfigSecretBox(cfg.Compat.Aria2.Secret),
				AllowShutdown: cfg.Compat.Aria2.AllowShutdown,
			},
			QBittorrent:  buildCompatProtocolDTO(cfg.Compat.QBittorrent),
			Transmission: buildCompatProtocolDTO(cfg.Compat.Transmission),
		},
		Automation: buildAutomationConfigDTO(&cfg.Automation),
		Streaming:  buildStreamingConfigDTO(&cfg.Streaming),
		ExtProto: api.ExtProtoConfigDTO{
			S3: api.S3ConfigDTO{
				Endpoint:        cfg.ExtProto.S3.Endpoint,
				Region:          cfg.ExtProto.S3.Region,
				AccessKeyID:     cfg.ExtProto.S3.AccessKeyID,
				SecretAccessKey: redactConfigSecretBox(cfg.ExtProto.S3.SecretAccessKey),
				UsePathStyle:    cfg.ExtProto.S3.UsePathStyle,
				SkipVerifyTLS:   cfg.ExtProto.S3.SkipVerifyTLS,
			},
			SFTP: api.SFTPConfigDTO{
				KnownHostsFile: cfg.ExtProto.SFTP.KnownHostsFile,
				Username:       cfg.ExtProto.SFTP.Username,
				Password:       redactConfigSecretBox(cfg.ExtProto.SFTP.Password),
				PrivateKeyFile: cfg.ExtProto.SFTP.PrivateKeyFile,
				Passphrase:     redactConfigSecretBox(cfg.ExtProto.SFTP.Passphrase),
			},
		},
		Download: buildDownloadConfigDTO(cfg.Download),
	}
}

func buildDownloadConfigDTO(dl option.GlobalOptions) api.DownloadConfigDTO {
	red := dl.Redacted()
	return api.DownloadConfigDTO{
		MaxOverallDownloadLimit: red.MaxOverallDownloadLimit.String(),
		MaxOverallUploadLimit:   red.MaxOverallUploadLimit.String(),
		MaxConcurrentDownloads:  red.MaxConcurrentDownloads,
		MaxConnectionPerServer:  red.MaxConnectionPerServer,
		Split:                   red.Split,
		MinSplitSize:            red.MinSplitSize.String(),
		MaxDownloadLimit:        red.MaxDownloadLimit.String(),
		MaxUploadLimit:          red.MaxUploadLimit.String(),
		Header:                  nonNilConfigStrings(red.Header),
		UserAgent:               red.UserAgent,
		Referer:                 red.Referer,
		SeedRatio:               red.SeedRatio,
		SeedTime:                red.SeedTime.String(),
		MaxTries:                red.MaxTries,
		RetryWait:               red.RetryWait.String(),
		Timeout:                 red.Timeout.String(),
		ConnectTimeout:          red.ConnectTimeout.String(),
		LowestSpeedLimit:        red.LowestSpeedLimit.String(),
		AutoFileRenaming:        red.AutoFileRenaming,
		AllowOverwrite:          red.AllowOverwrite,
		Continue:                red.Continue,
		CheckCertificate:        red.CheckCertificate,
		BTSequential:            red.SequentialDownload,
	}
}

func buildCompatProtocolDTO(p config.CompatProtocolConfig) api.CompatProtocolConfigDTO {
	return api.CompatProtocolConfigDTO{
		Enabled:    p.Enabled,
		PathPrefix: p.PathPrefix,
		Username:   p.Username,
		Password:   redactConfigSecretBox(p.Password),
	}
}

func buildAutomationConfigDTO(a *config.AutomationConfig) api.AutomationConfigDTO {
	return api.AutomationConfigDTO{
		Enabled: a.Enabled,
		Watch: api.WatchConfigDTO{
			Enabled:      a.Watch.Enabled,
			PollInterval: a.Watch.PollInterval.String(),
			SettleDelay:  a.Watch.SettleDelay.String(),
			MaxFileSize:  a.Watch.MaxFileSize.String(),
			Dirs:         buildWatchDirDTOs(a.Watch.Dirs),
		},
		RSS: api.RSSConfigDTO{
			Enabled:              a.RSS.Enabled,
			DefaultInterval:      a.RSS.DefaultInterval.String(),
			MinInterval:          a.RSS.MinInterval.String(),
			FetchTimeout:         a.RSS.FetchTimeout.String(),
			MaxFeedBytes:         a.RSS.MaxFeedBytes.String(),
			MaxConcurrentFetches: a.RSS.MaxConcurrentFetches,
			MaxItemsPerFeed:      a.RSS.MaxItemsPerFeed,
			SeenRetentionDays:    a.RSS.SeenRetentionDays,
		},
		Relocate: buildRelocateConfigDTO(&a.Relocate),
	}
}

func buildWatchDirDTOs(dirs []config.WatchDirConfig) []api.WatchDirConfigDTO {
	out := make([]api.WatchDirConfigDTO, len(dirs))
	for i := range dirs {
		d := &dirs[i]
		out[i] = api.WatchDirConfigDTO{
			ID:                   d.ID,
			Path:                 d.Path,
			Enabled:              d.Enabled,
			Recursive:            d.Recursive,
			MapSubdirsToCategory: d.MapSubdirsToCategory,
			AutoCreateCategory:   d.AutoCreateCategory,
			Category:             d.Category,
			Tags:                 nonNilConfigStrings(d.Tags),
			SaveDir:              d.SaveDir,
			Paused:               d.Paused,
			OnSuccess:            d.OnSuccess,
			OnError:              d.OnError,
			Patterns:             nonNilConfigStrings(d.Patterns),
		}
	}
	return out
}

func buildStreamingConfigDTO(s *config.StreamingConfig) api.StreamingConfigDTO {
	return api.StreamingConfigDTO{
		DASHEnabled:         s.DASHEnabled,
		TrackSelection:      s.TrackSelection,
		AudioLanguages:      nonNilConfigStrings(s.AudioLanguages),
		SubtitleLanguages:   nonNilConfigStrings(s.SubtitleLanguages),
		HLSLiveMaxDuration:  s.HLSLiveMaxDuration.String(),
		HLSLiveMaxBytes:     s.HLSLiveMaxBytes.String(),
		HLSLiveStallTimeout: s.HLSLiveStallTimeout.String(),
		HLSLiveFromStart:    s.HLSLiveFromStart,
	}
}

func buildProxyRuleDTOs(rules []config.ProxyRuleConfig) []api.ProxyRuleDTO {
	out := make([]api.ProxyRuleDTO, len(rules))
	for i := range rules {
		rule := &rules[i]
		dto := api.ProxyRuleDTO{
			Kind:    rule.Kind.String(),
			Pattern: rule.Pattern,
		}
		if rule.Target.Kind == ports.ProxyKindDirect {
			dto.Action = "direct"
			dto.ProxyURL = ""
		} else {
			dto.Action = "proxy"
			dto.ProxyURL = rule.Target.String()
		}
		out[i] = dto
	}
	return out
}

func buildRateWindowDTOs(windows []config.RateWindowConfig) []api.RateWindowDTO {
	out := make([]api.RateWindowDTO, len(windows))
	for i, win := range windows {
		days := make([]string, len(win.Days))
		for j, d := range win.Days {
			days[j] = strings.ToLower(d.String())
		}
		out[i] = api.RateWindowDTO{
			Days:  days,
			Start: fmt.Sprintf("%02d:%02d", win.StartMinute/60, win.StartMinute%60),
			End:   fmt.Sprintf("%02d:%02d", win.EndMinute/60, win.EndMinute%60),
			Limit: win.Limit.String(),
		}
	}
	return out
}

func buildWebhookDTOs(webhooks []config.WebhookConfig) []api.WebhookConfigDTO {
	out := make([]api.WebhookConfigDTO, len(webhooks))
	for i := range webhooks {
		wh := &webhooks[i]
		headers := make(map[string]string, len(wh.Headers))
		for k, v := range wh.Headers {
			if redact.IsSensitiveHeader(k) {
				headers[k] = redact.Placeholder
			} else {
				headers[k] = v
			}
		}
		events := make([]string, len(wh.Events))
		for j, ev := range wh.Events {
			events[j] = ev.String()
		}
		var maxRetries *int
		if v, ok := wh.MaxRetries.Get(); ok {
			cp := v
			maxRetries = &cp
		}
		out[i] = api.WebhookConfigDTO{
			URL:           wh.URL,
			Secret:        redactConfigSecretBox(wh.Secret),
			Headers:       headers,
			Events:        events,
			Timeout:       formatWebhookDuration(wh.Timeout, config.DefaultWebhookTimeout),
			MaxRetries:    maxRetries,
			RetryBaseWait: formatWebhookDuration(wh.RetryBaseWait, config.DefaultWebhookRetryBaseWait),
		}
	}
	return out
}

func formatWebhookDuration(d algebraic.Duration, fallback time.Duration) string {
	if d.IsZero() {
		return fallback.String()
	}
	return d.String()
}

func redactConfigSecretBox(box secret.Box) string {
	if !box.IsValid() {
		return ""
	}
	return redact.Placeholder
}

func nonNilConfigStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return slices.Clone(in)
}

func flattenConfigPatch(patch map[string]jsontext.Value) (config.SparseLayer, error) {
	if len(patch) == 0 {
		return config.NewSparseLayer(), fmt.Errorf("%w: patch must be a non-empty JSON object", api.ErrBadRequest)
	}
	sparse := config.NewSparseLayer()
	if err := flattenConfigPatchLevel("", patch, 1, &sparse); err != nil {
		return config.NewSparseLayer(), err
	}
	if sparse.Len() == 0 {
		return config.NewSparseLayer(), fmt.Errorf("%w: patch must be a non-empty JSON object", api.ErrBadRequest)
	}
	return sparse, nil
}

func flattenConfigPatchLevel(prefix string, obj map[string]jsontext.Value, depth int, dst *config.SparseLayer) error {
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		if err := flattenConfigPatchEntry(prefix, key, obj[key], depth, dst); err != nil {
			return err
		}
	}
	return nil
}

func flattenConfigPatchEntry(prefix, key string, raw jsontext.Value, depth int, dst *config.SparseLayer) error {
	if !isValidPatchKeySegment(key) {
		return fmt.Errorf("%w: unknown config key in patch", api.ErrBadRequest)
	}
	fullKey := key
	if prefix != "" {
		fullKey = prefix + "." + key
	}
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() {
		return fmt.Errorf("%w: invalid JSON value in config patch", api.ErrBadRequest)
	}
	if trimmed.Kind() == 'n' {
		return fmt.Errorf("%w: config patch value must not be null", api.ErrBadRequest)
	}
	if _, isLeaf := config.LookupFieldSpec(fullKey); isLeaf {
		return setUniqueConfigPatchLeaf(dst, fullKey, trimmed)
	}
	if depth >= maxConfigPatchDepth || !hasConfigKeyPrefix(fullKey) {
		return fmt.Errorf("%w: unknown config key in patch", api.ErrBadRequest)
	}
	if trimmed.Kind() != '{' {
		return fmt.Errorf("%w: config patch section must be a JSON object", api.ErrBadRequest)
	}
	var nested map[string]jsontext.Value
	if err := jsonv2.Unmarshal(trimmed, &nested); err != nil {
		return fmt.Errorf("%w: invalid JSON value in config patch", api.ErrBadRequest)
	}
	if len(nested) == 0 {
		return fmt.Errorf("%w: empty nested section in config patch", api.ErrBadRequest)
	}
	return flattenConfigPatchLevel(fullKey, nested, depth+1, dst)
}

func setUniqueConfigPatchLeaf(dst *config.SparseLayer, key string, val jsontext.Value) error {
	if dst.Has(key) {
		return fmt.Errorf("%w: duplicate config key in patch", api.ErrBadRequest)
	}
	if err := dst.Set(key, val); err != nil {
		return fmt.Errorf("%w: invalid JSON value in config patch", api.ErrBadRequest)
	}
	return nil
}

func isValidPatchKeySegment(seg string) bool {
	return seg != "" && !strings.HasPrefix(seg, ".") && !strings.HasSuffix(seg, ".") && !strings.Contains(seg, "..")
}

func hasConfigKeyPrefix(prefix string) bool {
	want := prefix + "."
	for _, spec := range config.AllFieldSpecs() {
		if strings.HasPrefix(spec.Key, want) {
			return true
		}
	}
	return false
}

func mapRuntimeConfigError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, engine.ErrEngineClosed):
		return err
	case isRuntimeConfigClosedError(err):
		return fmt.Errorf("%w: %s", api.ErrHandlerClosed, redact.Error(err))
	case errors.Is(err, config.ErrReadOnlyField),
		errors.Is(err, errConfigReadOnly),
		errors.Is(err, config.ErrInvalidConfig),
		errors.Is(err, config.ErrConfigTooLarge):
		return fmt.Errorf("%w: %s", api.ErrBadRequest, redact.Error(err))
	case errors.Is(err, errConfigLocked):
		return fmt.Errorf("%w: %s", api.ErrConfigLocked, redact.Error(err))
	case errors.Is(err, errConfigForbidden):
		return fmt.Errorf("%w: %s", api.ErrForbidden, redact.Error(err))
	case errors.Is(err, engine.ErrPermissionDenied),
		errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%w: %s", engine.ErrPermissionDenied, redact.Error(err))
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	default:
		return errors.New(redact.Error(err))
	}
}

func isRuntimeConfigClosedError(err error) bool {
	return errors.Is(err, errReloaderClosed) ||
		errors.Is(err, httpserver.ErrServerClosed) ||
		errors.Is(err, httpserver.ErrServerInvalid) ||
		errors.Is(err, api.ErrHandlerClosed) ||
		errors.Is(err, api.ErrHandlerInvalid) ||
		errors.Is(err, aria2rpc.ErrHandlerClosed) ||
		errors.Is(err, aria2rpc.ErrHandlerInvalid) ||
		errors.Is(err, qbittorrent.ErrHandlerClosed) ||
		errors.Is(err, qbittorrent.ErrHandlerInvalid) ||
		errors.Is(err, transmission.ErrHandlerClosed) ||
		errors.Is(err, transmission.ErrHandlerInvalid) ||
		errors.Is(err, sys.ErrSchedulerClosed) ||
		errors.Is(err, sys.ErrRouterClosed) ||
		errors.Is(err, sys.ErrInvalidDNSResolver) ||
		errors.Is(err, bt.ErrEngineClosed) ||
		errors.Is(err, bt.ErrInvalidEngine) ||
		errors.Is(err, hls.ErrEngineClosed) ||
		errors.Is(err, dash.ErrEngineClosed) ||
		errors.Is(err, extproto.ErrEngineClosed) ||
		errors.Is(err, extproto.ErrInvalidEngine) ||
		errors.Is(err, hook.ErrDispatcherClosed) ||
		errors.Is(err, hook.ErrInvalidDispatcher) ||
		errors.Is(err, automation.ErrControllerClosed)
}
