package main

import (
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/host/config"
)

func cloneConfig(src *config.Config) config.Config {
	if src == nil {
		return config.Config{}
	}
	cp := *src
	cp.Proxy.NoProxy = slices.Clone(src.Proxy.NoProxy)
	cp.Proxy.Rules = cloneProxyRules(src.Proxy.Rules)
	if src.Schedule.Windows != nil {
		windows := make([]config.RateWindowConfig, len(src.Schedule.Windows))
		for i, w := range src.Schedule.Windows {
			w.Days = slices.Clone(w.Days)
			windows[i] = w
		}
		cp.Schedule.Windows = windows
	}
	cp.Network.DNSServers = slices.Clone(src.Network.DNSServers)
	cp.Streaming.AudioLanguages = slices.Clone(src.Streaming.AudioLanguages)
	cp.Streaming.SubtitleLanguages = slices.Clone(src.Streaming.SubtitleLanguages)
	cp.BT.TrackerSubscribeURLs = slices.Clone(src.BT.TrackerSubscribeURLs)
	cp.BT.AntiLeech.AllowedCIDRs = slices.Clone(src.BT.AntiLeech.AllowedCIDRs)
	cp.BT.AntiLeech.BlockedCIDRs = slices.Clone(src.BT.AntiLeech.BlockedCIDRs)
	cp.BT.AntiLeech.AllowedPeerIDs = slices.Clone(src.BT.AntiLeech.AllowedPeerIDs)
	cp.BT.AntiLeech.BlockedPeerIDs = slices.Clone(src.BT.AntiLeech.BlockedPeerIDs)
	cp.BT.AntiLeech.AllowedClientNames = slices.Clone(src.BT.AntiLeech.AllowedClientNames)
	cp.BT.AntiLeech.BlockedClientNames = slices.Clone(src.BT.AntiLeech.BlockedClientNames)
	cp.BT.AntiLeech.RuleSubscribeURLs = slices.Clone(src.BT.AntiLeech.RuleSubscribeURLs)
	cp.Hooks.Scripts = maps.Clone(src.Hooks.Scripts)
	if src.Hooks.Webhooks != nil {
		webhooks := make([]config.WebhookConfig, len(src.Hooks.Webhooks))
		for i, w := range src.Hooks.Webhooks {
			w.Headers = maps.Clone(w.Headers)
			w.Events = slices.Clone(w.Events)
			webhooks[i] = w
		}
		cp.Hooks.Webhooks = webhooks
	}
	if src.Automation.Watch.Dirs != nil {
		dirs := make([]config.WatchDirConfig, len(src.Automation.Watch.Dirs))
		for i, d := range src.Automation.Watch.Dirs {
			d.Tags = slices.Clone(d.Tags)
			d.Patterns = slices.Clone(d.Patterns)
			dirs[i] = d
		}
		cp.Automation.Watch.Dirs = dirs
	}
	cp.Automation.Relocate.Rules = config.CloneRelocateRules(src.Automation.Relocate.Rules)
	cp.Download = src.Download.Clone()
	return cp
}

// cloneProxyRules avoids generic slices.Clone because ProxyRuleConfig contains secret.Box (secretguard).
func cloneProxyRules(src []config.ProxyRuleConfig) []config.ProxyRuleConfig {
	if src == nil {
		return nil
	}
	cp := make([]config.ProxyRuleConfig, len(src))
	copy(cp, src)
	return cp
}

func diffConfigKeys(oldCfg, newCfg *config.Config) []string {
	var changed []string
	for _, spec := range config.AllFieldSpecs() {
		eq, handled := configFieldEqual(oldCfg, newCfg, spec.Key)
		if !handled || !eq {
			changed = append(changed, spec.Key)
		}
	}
	return changed
}

func configFieldEqual(a, b *config.Config, key string) (bool, bool) {
	if a == nil || b == nil {
		return a == b, true
	}
	section, _, _ := strings.Cut(key, ".")
	switch section {
	case "api", "webui", "log", "network":
		return smallSectionFieldEqual(a, b, key)
	case "server":
		return serverFieldEqual(&a.Server, &b.Server, key)
	case "storage":
		return storageFieldEqual(&a.Storage, &b.Storage, key)
	case "proxy", "schedule":
		return proxyScheduleFieldEqual(a, b, key)
	case "bt":
		return btFieldEqual(&a.BT, &b.BT, key)
	case "hooks":
		return hooksFieldEqual(&a.Hooks, &b.Hooks, key)
	case "compat":
		return compatFieldEqual(&a.Compat, &b.Compat, key)
	case "automation":
		return automationFieldEqual(&a.Automation, &b.Automation, key)
	case "streaming":
		return streamingFieldEqual(&a.Streaming, &b.Streaming, key)
	case "extproto":
		return extProtoFieldEqual(&a.ExtProto, &b.ExtProto, key)
	case "download":
		return downloadFieldEqual(&a.Download, &b.Download, key)
	default:
		return false, false
	}
}

func smallSectionFieldEqual(a, b *config.Config, key string) (bool, bool) {
	switch key {
	case "api.enable_metrics":
		return a.API.EnableMetrics == b.API.EnableMetrics, true
	case "api.enable_pprof":
		return a.API.EnablePprof == b.API.EnablePprof, true
	case "api.enabled":
		return a.API.Enabled == b.API.Enabled, true
	case "webui.dir":
		return a.WebUI.Dir == b.WebUI.Dir, true
	case "webui.enabled":
		return a.WebUI.Enabled == b.WebUI.Enabled, true
	case "log.file":
		return a.Log.File == b.Log.File, true
	case "log.format":
		return a.Log.Format == b.Log.Format, true
	case "log.level":
		return a.Log.Level == b.Log.Level, true
	case "log.max_backups":
		return a.Log.MaxBackups == b.Log.MaxBackups, true
	case "log.max_size":
		return a.Log.MaxSize == b.Log.MaxSize, true
	case "network.cookies_file":
		return a.Network.CookiesFile == b.Network.CookiesFile, true
	case "network.dns_servers":
		return slices.Equal(a.Network.DNSServers, b.Network.DNSServers), true
	case "network.doh_url":
		return a.Network.DoHURL == b.Network.DoHURL, true
	case "network.enable_http3":
		return a.Network.EnableHTTP3 == b.Network.EnableHTTP3, true
	case "network.ip_preference":
		return a.Network.IPPreference == b.Network.IPPreference, true
	case "network.netrc_enabled":
		return a.Network.NetrcEnabled == b.Network.NetrcEnabled, true
	case "network.netrc_path":
		return a.Network.NetrcPath == b.Network.NetrcPath, true
	default:
		return false, false
	}
}

func streamingFieldEqual(a, b *config.StreamingConfig, key string) (bool, bool) {
	switch key {
	case "streaming.audio_languages":
		return slices.Equal(a.AudioLanguages, b.AudioLanguages), true
	case "streaming.dash_enabled":
		return a.DASHEnabled == b.DASHEnabled, true
	case "streaming.hls_live_from_start":
		return a.HLSLiveFromStart == b.HLSLiveFromStart, true
	case "streaming.hls_live_max_bytes":
		return a.HLSLiveMaxBytes.Bytes() == b.HLSLiveMaxBytes.Bytes(), true
	case "streaming.hls_live_max_duration":
		return a.HLSLiveMaxDuration.Std() == b.HLSLiveMaxDuration.Std(), true
	case "streaming.hls_live_stall_timeout":
		return a.HLSLiveStallTimeout.Std() == b.HLSLiveStallTimeout.Std(), true
	case "streaming.subtitle_languages":
		return slices.Equal(a.SubtitleLanguages, b.SubtitleLanguages), true
	case "streaming.track_selection":
		return a.TrackSelection == b.TrackSelection, true
	default:
		return false, false
	}
}

func serverFieldEqual(a, b *config.ServerConfig, key string) (bool, bool) {
	switch key {
	case "server.cors_allow_origin":
		return a.CORSAllowOrigin == b.CORSAllowOrigin, true
	case "server.listen_addr":
		return a.ListenAddr == b.ListenAddr, true
	case "server.listen_port":
		return a.ListenPort == b.ListenPort, true
	case "server.secret":
		return secretBoxEqual(a.Secret, b.Secret), true
	case "server.tls_cert":
		return a.TLSCert == b.TLSCert, true
	case "server.tls_key":
		return a.TLSKey == b.TLSKey, true
	default:
		return false, false
	}
}

func storageFieldEqual(a, b *config.StorageConfig, key string) (bool, bool) {
	switch key {
	case "storage.auto_resume":
		return a.AutoResume == b.AutoResume, true
	case "storage.db_name":
		return a.DBName == b.DBName, true
	case "storage.dir":
		return a.Dir == b.Dir, true
	case "storage.disk_block_size":
		return a.DiskBlockSize == b.DiskBlockSize, true
	case "storage.disk_buffer_budget":
		return a.DiskBufferBudget == b.DiskBufferBudget, true
	case "storage.disk_space_check_interval":
		return a.DiskSpaceCheckInterval.Equal(b.DiskSpaceCheckInterval), true
	case "storage.disk_space_min_free":
		return a.DiskSpaceMinFree == b.DiskSpaceMinFree, true
	case "storage.duplicate_policy":
		return a.DuplicatePolicy == b.DuplicatePolicy, true
	case "storage.history_cleanup_interval":
		return a.HistoryCleanupInterval.Equal(b.HistoryCleanupInterval), true
	case "storage.history_cleanup_scope":
		return a.HistoryCleanupScope == b.HistoryCleanupScope, true
	case "storage.history_max_age_days":
		return a.HistoryMaxAgeDays == b.HistoryMaxAgeDays, true
	case "storage.history_max_items":
		return a.HistoryMaxItems == b.HistoryMaxItems, true
	case "storage.part_suffix":
		return a.PartSuffix == b.PartSuffix, true
	case "storage.state_dir":
		return a.StateDir == b.StateDir, true
	case "storage.temp_dir":
		return a.TempDir == b.TempDir, true
	default:
		return false, false
	}
}

func proxyScheduleFieldEqual(a, b *config.Config, key string) (bool, bool) {
	switch key {
	case "proxy.all_proxy":
		return a.Proxy.Target.Equal(b.Proxy.Target), true
	case "proxy.no_proxy":
		return slices.Equal(a.Proxy.NoProxy, b.Proxy.NoProxy), true
	case "proxy.rules":
		return proxyRulesEqual(a.Proxy.Rules, b.Proxy.Rules), true
	case "schedule.default_limit":
		return a.Schedule.DefaultLimit == b.Schedule.DefaultLimit, true
	case "schedule.enabled":
		return a.Schedule.Enabled == b.Schedule.Enabled, true
	case "schedule.windows":
		return slices.EqualFunc(a.Schedule.Windows, b.Schedule.Windows, rateWindowEqual), true
	default:
		return false, false
	}
}

func btFieldEqual(a, b *config.BitTorrentConfig, key string) (bool, bool) {
	if strings.HasPrefix(key, "bt.anti_leech.") {
		return btAntiLeechFieldEqual(&a.AntiLeech, &b.AntiLeech, key)
	}
	switch key {
	case "bt.enable_dht":
		return a.EnableDHT == b.EnableDHT, true
	case "bt.enable_lpd":
		return a.EnableLPD == b.EnableLPD, true
	case "bt.enable_pex":
		return a.EnablePEX == b.EnablePEX, true
	case "bt.enable_port_forwarding":
		return a.EnablePortForwarding == b.EnablePortForwarding, true
	case "bt.enabled":
		return a.Enabled == b.Enabled, true
	case "bt.listen_port":
		return a.ListenPort == b.ListenPort, true
	case "bt.peer_id_prefix":
		return a.PeerIDPrefix == b.PeerIDPrefix, true
	case "bt.tracker_refresh_interval":
		return a.TrackerRefreshInterval.Std() == b.TrackerRefreshInterval.Std(), true
	case "bt.tracker_subscribe_urls":
		return slices.Equal(a.TrackerSubscribeURLs, b.TrackerSubscribeURLs), true
	case "bt.user_agent":
		return a.UserAgent == b.UserAgent, true
	default:
		return false, false
	}
}

func btAntiLeechFieldEqual(a, b *config.BitTorrentAntiLeechConfig, key string) (bool, bool) {
	switch key {
	case "bt.anti_leech.allowed_cidrs":
		return slices.Equal(a.AllowedCIDRs, b.AllowedCIDRs), true
	case "bt.anti_leech.allowed_client_names":
		return slices.Equal(a.AllowedClientNames, b.AllowedClientNames), true
	case "bt.anti_leech.allowed_peer_ids":
		return slices.Equal(a.AllowedPeerIDs, b.AllowedPeerIDs), true
	case "bt.anti_leech.ban_ttl":
		return a.BanTTL.Std() == b.BanTTL.Std(), true
	case "bt.anti_leech.blocked_cidrs":
		return slices.Equal(a.BlockedCIDRs, b.BlockedCIDRs), true
	case "bt.anti_leech.blocked_client_names":
		return slices.Equal(a.BlockedClientNames, b.BlockedClientNames), true
	case "bt.anti_leech.blocked_peer_ids":
		return slices.Equal(a.BlockedPeerIDs, b.BlockedPeerIDs), true
	case "bt.anti_leech.enabled":
		return a.Enabled == b.Enabled, true
	case "bt.anti_leech.ignore_private_ips":
		return a.IgnorePrivateIPs == b.IgnorePrivateIPs, true
	case "bt.anti_leech.max_progress_diff":
		return a.MaxProgressDiff == b.MaxProgressDiff, true
	case "bt.anti_leech.max_rewind_diff":
		return a.MaxRewindDiff == b.MaxRewindDiff, true
	case "bt.anti_leech.max_unreported_bytes":
		return a.MaxUnreportedBytes.Bytes() == b.MaxUnreportedBytes.Bytes(), true
	case "bt.anti_leech.max_upload_ratio":
		return a.MaxUploadRatio == b.MaxUploadRatio, true
	case "bt.anti_leech.min_torrent_size":
		return a.MinTorrentSize.Bytes() == b.MinTorrentSize.Bytes(), true
	case "bt.anti_leech.min_upload_bytes":
		return a.MinUploadBytes.Bytes() == b.MinUploadBytes.Bytes(), true
	case "bt.anti_leech.mode":
		return a.Mode == b.Mode, true
	case "bt.anti_leech.persist_bans":
		return a.PersistBans == b.PersistBans, true
	case "bt.anti_leech.progress_cheat_enabled":
		return a.ProgressCheatEnabled == b.ProgressCheatEnabled, true
	case "bt.anti_leech.rule_refresh_interval":
		return a.RuleRefreshInterval.Std() == b.RuleRefreshInterval.Std(), true
	case "bt.anti_leech.rule_subscribe_urls":
		return slices.Equal(a.RuleSubscribeURLs, b.RuleSubscribeURLs), true
	case "bt.anti_leech.stall_upload_min_bytes":
		return a.StallUploadMinBytes.Bytes() == b.StallUploadMinBytes.Bytes(), true
	case "bt.anti_leech.stall_upload_pause_enabled":
		return a.StallUploadPauseEnabled == b.StallUploadPauseEnabled, true
	case "bt.anti_leech.stall_upload_timeout":
		return a.StallUploadTimeout.Std() == b.StallUploadTimeout.Std(), true
	case "bt.anti_leech.strict_tit_for_tat":
		return a.StrictTitForTat == b.StrictTitForTat, true
	case "bt.anti_leech.use_builtin_rules":
		return a.UseBuiltinRules == b.UseBuiltinRules, true
	default:
		return false, false
	}
}

func hooksFieldEqual(a, b *config.HooksConfig, key string) (bool, bool) {
	switch key {
	case "hooks.shell_timeout":
		return a.ShellTimeout.Std() == b.ShellTimeout.Std(), true
	case "hooks.webhooks":
		return webhookConfigsEqual(a.Webhooks, b.Webhooks), true
	case "hooks.on_download_start":
		return a.Scripts[fsm.HookStart] == b.Scripts[fsm.HookStart], true
	case "hooks.on_download_pause":
		return a.Scripts[fsm.HookPause] == b.Scripts[fsm.HookPause], true
	case "hooks.on_download_stop":
		return a.Scripts[fsm.HookStop] == b.Scripts[fsm.HookStop], true
	case "hooks.on_download_complete":
		return a.Scripts[fsm.HookComplete] == b.Scripts[fsm.HookComplete], true
	case "hooks.on_download_error":
		return a.Scripts[fsm.HookError] == b.Scripts[fsm.HookError], true
	case "hooks.on_bt_download_complete":
		return a.Scripts[fsm.HookBtComplete] == b.Scripts[fsm.HookBtComplete], true
	default:
		return false, false
	}
}

func compatFieldEqual(a, b *config.CompatConfig, key string) (bool, bool) {
	switch key {
	case "compat.aria2.allow_shutdown":
		return a.Aria2.AllowShutdown == b.Aria2.AllowShutdown, true
	case "compat.aria2.enabled":
		return a.Aria2.Enabled == b.Aria2.Enabled, true
	case "compat.aria2.path_prefix":
		return a.Aria2.PathPrefix == b.Aria2.PathPrefix, true
	case "compat.aria2.secret":
		return secretBoxEqual(a.Aria2.Secret, b.Aria2.Secret), true
	case "compat.qbittorrent.enabled":
		return a.QBittorrent.Enabled == b.QBittorrent.Enabled, true
	case "compat.qbittorrent.password":
		return secretBoxEqual(a.QBittorrent.Password, b.QBittorrent.Password), true
	case "compat.qbittorrent.path_prefix":
		return a.QBittorrent.PathPrefix == b.QBittorrent.PathPrefix, true
	case "compat.qbittorrent.username":
		return a.QBittorrent.Username == b.QBittorrent.Username, true
	case "compat.transmission.enabled":
		return a.Transmission.Enabled == b.Transmission.Enabled, true
	case "compat.transmission.password":
		return secretBoxEqual(a.Transmission.Password, b.Transmission.Password), true
	case "compat.transmission.path_prefix":
		return a.Transmission.PathPrefix == b.Transmission.PathPrefix, true
	case "compat.transmission.username":
		return a.Transmission.Username == b.Transmission.Username, true
	default:
		return false, false
	}
}

func automationFieldEqual(a, b *config.AutomationConfig, key string) (bool, bool) {
	switch key {
	case "automation.enabled":
		return a.Enabled == b.Enabled, true
	case "automation.watch.enabled":
		return a.Watch.Enabled == b.Watch.Enabled, true
	case "automation.watch.poll_interval":
		return a.Watch.PollInterval.Std() == b.Watch.PollInterval.Std(), true
	case "automation.watch.settle_delay":
		return a.Watch.SettleDelay.Std() == b.Watch.SettleDelay.Std(), true
	case "automation.watch.max_file_size":
		return a.Watch.MaxFileSize.Bytes() == b.Watch.MaxFileSize.Bytes(), true
	case "automation.watch.dirs":
		return slices.EqualFunc(a.Watch.Dirs, b.Watch.Dirs, watchDirConfigEqual), true
	case "automation.rss.enabled":
		return a.RSS.Enabled == b.RSS.Enabled, true
	case "automation.rss.default_interval":
		return a.RSS.DefaultInterval.Std() == b.RSS.DefaultInterval.Std(), true
	case "automation.rss.min_interval":
		return a.RSS.MinInterval.Std() == b.RSS.MinInterval.Std(), true
	case "automation.rss.fetch_timeout":
		return a.RSS.FetchTimeout.Std() == b.RSS.FetchTimeout.Std(), true
	case "automation.rss.max_feed_bytes":
		return a.RSS.MaxFeedBytes.Bytes() == b.RSS.MaxFeedBytes.Bytes(), true
	case "automation.rss.max_concurrent_fetches":
		return a.RSS.MaxConcurrentFetches == b.RSS.MaxConcurrentFetches, true
	case "automation.rss.max_items_per_feed":
		return a.RSS.MaxItemsPerFeed == b.RSS.MaxItemsPerFeed, true
	case "automation.rss.seen_retention_days":
		return a.RSS.SeenRetentionDays == b.RSS.SeenRetentionDays, true
	case "automation.relocate.enabled":
		return a.Relocate.Enabled == b.Relocate.Enabled, true
	case "automation.relocate.poll_interval":
		return a.Relocate.PollInterval.Std() == b.Relocate.PollInterval.Std(), true
	case "automation.relocate.event_debounce":
		return a.Relocate.EventDebounce.Std() == b.Relocate.EventDebounce.Std(), true
	case "automation.relocate.settle_delay":
		return a.Relocate.SettleDelay.Std() == b.Relocate.SettleDelay.Std(), true
	case "automation.relocate.http_timeout":
		return a.Relocate.HTTPTimeout.Std() == b.Relocate.HTTPTimeout.Std(), true
	case "automation.relocate.max_response_bytes":
		return a.Relocate.MaxResponseBytes.Bytes() == b.Relocate.MaxResponseBytes.Bytes(), true
	case "automation.relocate.history_retention_days":
		return a.Relocate.HistoryRetentionDays == b.Relocate.HistoryRetentionDays, true
	case "automation.relocate.rules":
		return config.RelocateRulesEqual(a.Relocate.Rules, b.Relocate.Rules), true
	default:
		return false, false
	}
}

func watchDirConfigEqual(a, b config.WatchDirConfig) bool {
	return a.ID == b.ID &&
		a.Path == b.Path &&
		a.Enabled == b.Enabled &&
		a.Recursive == b.Recursive &&
		a.MapSubdirsToCategory == b.MapSubdirsToCategory &&
		a.AutoCreateCategory == b.AutoCreateCategory &&
		a.Category == b.Category &&
		slices.Equal(a.Tags, b.Tags) &&
		a.SaveDir == b.SaveDir &&
		a.Paused == b.Paused &&
		a.OnSuccess == b.OnSuccess &&
		a.OnError == b.OnError &&
		slices.Equal(a.Patterns, b.Patterns)
}

func extProtoFieldEqual(a, b *config.ExtProtoConfig, key string) (bool, bool) {
	switch key {
	case "extproto.s3.access_key_id":
		return a.S3.AccessKeyID == b.S3.AccessKeyID, true
	case "extproto.s3.endpoint":
		return a.S3.Endpoint == b.S3.Endpoint, true
	case "extproto.s3.region":
		return a.S3.Region == b.S3.Region, true
	case "extproto.s3.secret_access_key":
		return secretBoxEqual(a.S3.SecretAccessKey, b.S3.SecretAccessKey), true
	case "extproto.s3.skip_verify_tls":
		return a.S3.SkipVerifyTLS == b.S3.SkipVerifyTLS, true
	case "extproto.s3.use_path_style":
		return a.S3.UsePathStyle == b.S3.UsePathStyle, true
	case "extproto.sftp.known_hosts_file":
		return a.SFTP.KnownHostsFile == b.SFTP.KnownHostsFile, true
	case "extproto.sftp.passphrase":
		return secretBoxEqual(a.SFTP.Passphrase, b.SFTP.Passphrase), true
	case "extproto.sftp.password":
		return secretBoxEqual(a.SFTP.Password, b.SFTP.Password), true
	case "extproto.sftp.private_key_file":
		return a.SFTP.PrivateKeyFile == b.SFTP.PrivateKeyFile, true
	case "extproto.sftp.username":
		return a.SFTP.Username == b.SFTP.Username, true
	default:
		return false, false
	}
}

func secretBoxEqual(a, b secret.Box) bool {
	if !a.IsValid() && !b.IsValid() {
		return true
	}
	return a.Equal(b)
}

func proxyRulesEqual(a, b []config.ProxyRuleConfig) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Kind != b[i].Kind || a[i].Pattern != b[i].Pattern || !a[i].Target.Equal(b[i].Target) {
			return false
		}
	}
	return true
}

func rateWindowEqual(a, b config.RateWindowConfig) bool {
	return a.StartMinute == b.StartMinute &&
		a.EndMinute == b.EndMinute &&
		a.Limit == b.Limit &&
		slices.Equal(a.Days, b.Days)
}

func webhookConfigsEqual(a, b []config.WebhookConfig) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !webhookConfigEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func webhookConfigEqual(a, b config.WebhookConfig) bool {
	ar, aok := a.MaxRetries.Get()
	br, bok := b.MaxRetries.Get()
	return a.URL == b.URL &&
		secretBoxEqual(a.Secret, b.Secret) &&
		maps.Equal(a.Headers, b.Headers) &&
		slices.Equal(a.Events, b.Events) &&
		a.Timeout.Std() == b.Timeout.Std() &&
		aok == bok && ar == br &&
		a.RetryBaseWait.Std() == b.RetryBaseWait.Std()
}

func downloadFieldEqual(a, b *option.GlobalOptions, key string) (bool, bool) {
	switch key {
	case "download.allow_overwrite":
		return a.AllowOverwrite == b.AllowOverwrite, true
	case "download.auto_file_renaming":
		return a.AutoFileRenaming == b.AutoFileRenaming, true
	case "download.bt_sequential":
		return a.SequentialDownload == b.SequentialDownload, true
	case "download.check_certificate":
		return a.CheckCertificate == b.CheckCertificate, true
	case "download.connect_timeout":
		return a.ConnectTimeout.Equal(b.ConnectTimeout), true
	case "download.continue":
		return a.Continue == b.Continue, true
	case "download.header":
		return slices.Equal(a.Header, b.Header), true
	case "download.lowest_speed_limit":
		return a.LowestSpeedLimit.Equal(b.LowestSpeedLimit), true
	case "download.max_concurrent_downloads":
		return a.MaxConcurrentDownloads == b.MaxConcurrentDownloads, true
	case "download.max_connection_per_server":
		return a.MaxConnectionPerServer == b.MaxConnectionPerServer, true
	case "download.max_download_limit":
		return a.MaxDownloadLimit.Equal(b.MaxDownloadLimit), true
	case "download.max_overall_download_limit":
		return a.MaxOverallDownloadLimit.Equal(b.MaxOverallDownloadLimit), true
	case "download.max_overall_upload_limit":
		return a.MaxOverallUploadLimit.Equal(b.MaxOverallUploadLimit), true
	case "download.max_tries":
		return a.MaxTries == b.MaxTries, true
	case "download.max_upload_limit":
		return a.MaxUploadLimit.Equal(b.MaxUploadLimit), true
	case "download.min_split_size":
		return a.MinSplitSize.Equal(b.MinSplitSize), true
	case "download.referer":
		return a.Referer == b.Referer, true
	case "download.retry_wait":
		return a.RetryWait.Equal(b.RetryWait), true
	case "download.seed_ratio":
		return a.SeedRatio == b.SeedRatio, true
	case "download.seed_time":
		return a.SeedTime.Equal(b.SeedTime), true
	case "download.split":
		return a.Split == b.Split, true
	case "download.timeout":
		return a.Timeout.Equal(b.Timeout), true
	case "download.user_agent":
		return a.UserAgent == b.UserAgent, true
	default:
		return false, false
	}
}

func scheduleConfigEqual(a, b config.ScheduleConfig) bool {
	return a.Enabled == b.Enabled &&
		a.DefaultLimit == b.DefaultLimit &&
		slices.EqualFunc(a.Windows, b.Windows, rateWindowEqual)
}
