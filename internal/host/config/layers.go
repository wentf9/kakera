package config

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

type LayerStack struct {
	YAML, DB, Env, CLI, Runtime            SparseLayer
	YAMLDownload, EnvDownload, CLIDownload option.GlobalOptionLayer
}

type ResolvedConfig struct {
	Config       *Config
	Sources      map[string]LayerSource
	YAMLDownload option.GlobalOptionLayer
}

func LoadSparseFromScopedFS(
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) (SparseLayer, option.GlobalOptionLayer, error) {
	if fs == nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, fmt.Errorf("%w: nil ScopedRootFS", ErrInvalidConfig)
	}
	if !dir.IsValid() || !dest.IsValid() {
		return SparseLayer{}, option.GlobalOptionLayer{}, fmt.Errorf("%w: invalid config directory or file path", ErrInvalidConfig)
	}
	var rawBytes []byte
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		data, readErr := readBoundedYAML(rc)
		closeErr := rc.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		rawBytes = data
		return nil
	})
	if err != nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, fmt.Errorf("config: read %q: %w", dest.SlashPath(), err)
	}
	return ParseYAMLBytesToSparse(rawBytes)
}

func LoadSparseFromReader(r io.Reader) (SparseLayer, option.GlobalOptionLayer, error) {
	if r == nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, fmt.Errorf("%w: nil YAML reader", ErrInvalidConfig)
	}
	rawBytes, err := readBoundedYAML(r)
	if err != nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, err
	}
	return ParseYAMLBytesToSparse(rawBytes)
}

func ParseYAMLBytesToSparse(rawBytes []byte) (SparseLayer, option.GlobalOptionLayer, error) {
	if len(rawBytes) > MaxConfigFileBytes {
		return SparseLayer{}, option.GlobalOptionLayer{}, fmt.Errorf("%w: exceeds %d bytes", ErrConfigTooLarge, MaxConfigFileBytes)
	}
	if len(bytes.TrimSpace(rawBytes)) == 0 {
		return NewSparseLayer(), option.GlobalOptionLayer{}, nil
	}
	rawCfg, err := decodeStrictYAML(rawBytes)
	if err != nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, err
	}
	dlLayer, err := YAMLToOptionLayer(rawCfg.Download)
	if err != nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, err
	}
	if err := dlLayer.ValidateGlobalScope(); err != nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, fmt.Errorf("%w: download global scope: %w", ErrInvalidConfig, err)
	}
	present, err := collectYAMLPresence(rawBytes)
	if err != nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, err
	}
	layer, err := buildSparseFromYAML(&rawCfg, present)
	if err != nil {
		return SparseLayer{}, option.GlobalOptionLayer{}, err
	}
	return layer, dlLayer, nil
}

func DecodeDBSparse(entries map[string]string) (SparseLayer, error) {
	layer := NewSparseLayer()
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		spec, ok := LookupFieldSpec(key)
		if !ok {
			return SparseLayer{}, fmt.Errorf("%w: runtime_config key %q is unknown", ErrInvalidConfig, redact.Text(key))
		}
		if spec.Tier != FieldTier2App {
			return SparseLayer{}, fmt.Errorf("%w: runtime_config key %q is %s and cannot be persisted in DB; remove this row", ErrInvalidConfig, key, spec.Tier)
		}
		if err := layer.Set(key, jsontext.Value(entries[key])); err != nil {
			return SparseLayer{}, err
		}
	}
	return layer, nil
}

// EncodeDBSparse disables RFC 8785 float64 int canonicalization so integers beyond 2^53 preserve exact precision while object keys stay deterministically sorted.
func EncodeDBSparse(layer SparseLayer) (map[string]string, error) {
	keys := layer.Keys()
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		spec, ok := LookupFieldSpec(key)
		if !ok {
			return nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, redact.Text(key))
		}
		if spec.Tier != FieldTier2App {
			return nil, fmt.Errorf("%w: config key %q is %s and cannot be persisted in DB", ErrInvalidConfig, key, spec.Tier)
		}
		raw, _ := layer.Get(key)
		canonical, err := canonicalizeSparseJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: canonicalize config key %q", ErrInvalidConfig, key)
		}
		out[key] = string(canonical)
	}
	return out, nil
}

func canonicalizeSparseJSON(raw jsontext.Value) (jsontext.Value, error) {
	cp := slices.Clone(raw)
	if err := cp.Canonicalize(jsontext.CanonicalizeRawInts(false), jsonv2.Deterministic(true)); err != nil {
		return nil, err
	}
	return cp, nil
}

func isYAMLNonClearableStringKey(key string) bool {
	switch key {
	case "server.listen_addr",
		"storage.db_name",
		"storage.part_suffix",
		"storage.disk_buffer_budget",
		"storage.disk_block_size",
		"storage.disk_space_min_free",
		"storage.duplicate_policy",
		"storage.history_cleanup_scope",
		"log.level",
		"log.format",
		"log.max_size",
		"network.ip_preference",
		"bt.peer_id_prefix",
		"bt.anti_leech.mode",
		"bt.anti_leech.min_torrent_size",
		"bt.anti_leech.min_upload_bytes",
		"bt.anti_leech.max_unreported_bytes",
		"bt.anti_leech.stall_upload_min_bytes",
		"automation.watch.max_file_size",
		"automation.rss.max_feed_bytes",
		"streaming.track_selection",
		"streaming.hls_live_max_bytes":
		return true
	default:
		return false
	}
}

type yamlKV struct {
	key string
	val *yaml.Node
}

func collectYAMLPresence(rawBytes []byte) (map[string]bool, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(rawBytes))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: parse YAML nodes: %s", ErrInvalidConfig, redact.Text(err.Error()))
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, nil
	}
	root, err := unwrapYAMLAlias(doc.Content[0])
	if err != nil {
		return nil, err
	}
	if isYAMLNull(root) {
		return nil, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: YAML root must be a mapping", ErrInvalidConfig)
	}
	present := make(map[string]bool)
	if err := walkYAMLMapping(root, "", present, make(map[*yaml.Node]bool)); err != nil {
		return nil, err
	}
	return present, nil
}

func walkYAMLMapping(node *yaml.Node, prefix string, present map[string]bool, active map[*yaml.Node]bool) error {
	if active[node] {
		return fmt.Errorf("%w: cyclic YAML alias", ErrInvalidConfig)
	}
	active[node] = true
	defer delete(active, node)

	var entries []yamlKV
	if err := collectYAMLMappingEntries(node, make(map[string]bool), &entries, make(map[*yaml.Node]bool)); err != nil {
		return err
	}
	for _, entry := range entries {
		if prefix == "" && entry.key == "download" {
			continue
		}
		val, err := unwrapYAMLAlias(entry.val)
		if err != nil {
			return err
		}
		if isYAMLNull(val) {
			continue
		}
		fullKey := entry.key
		if prefix != "" {
			fullKey = prefix + "." + entry.key
		}
		if (prefix == "" || prefix == "automation" || prefix == "compat" || prefix == "extproto" || fullKey == "bt.anti_leech") && val.Kind == yaml.MappingNode {
			if err := walkYAMLMapping(val, fullKey, present, active); err != nil {
				return err
			}
			continue
		}
		present[fullKey] = true
	}
	return nil
}

func collectYAMLMappingEntries(node *yaml.Node, seen map[string]bool, out *[]yamlKV, active map[*yaml.Node]bool) error {
	if active[node] {
		return fmt.Errorf("%w: cyclic YAML merge", ErrInvalidConfig)
	}
	active[node] = true
	defer delete(active, node)

	// Record explicit keys (including !!null) before expanding <<: merges so an anchor cannot resurrect a key explicitly nulled later in the mapping.
	for i := 0; i+1 < len(node.Content); i += 2 {
		k := node.Content[i]
		if k.Tag == "!!merge" {
			continue
		}
		if !seen[k.Value] {
			seen[k.Value] = true
			*out = append(*out, yamlKV{key: k.Value, val: node.Content[i+1]})
		}
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k := node.Content[i]
		if k.Tag != "!!merge" {
			continue
		}
		if err := expandYAMLMerge(node.Content[i+1], seen, out, active); err != nil {
			return err
		}
	}
	return nil
}

func expandYAMLMerge(target *yaml.Node, seen map[string]bool, out *[]yamlKV, active map[*yaml.Node]bool) error {
	resolved, err := unwrapYAMLAlias(target)
	if err != nil {
		return err
	}
	if isYAMLNull(resolved) {
		return nil
	}
	if resolved.Kind == yaml.MappingNode {
		return collectYAMLMappingEntries(resolved, seen, out, active)
	}
	if resolved.Kind == yaml.SequenceNode {
		for _, item := range resolved.Content {
			itemNode, itemErr := unwrapYAMLAlias(item)
			if itemErr != nil {
				return itemErr
			}
			if itemNode.Kind == yaml.MappingNode {
				if err := collectYAMLMappingEntries(itemNode, seen, out, active); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func unwrapYAMLAlias(n *yaml.Node) (*yaml.Node, error) {
	seen := make(map[*yaml.Node]bool)
	for n != nil && n.Kind == yaml.AliasNode {
		if seen[n] {
			return nil, fmt.Errorf("%w: cyclic YAML alias", ErrInvalidConfig)
		}
		seen[n] = true
		n = n.Alias
	}
	return n, nil
}

func isYAMLNull(n *yaml.Node) bool {
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

type yamlSparseBuilder struct {
	present map[string]bool
	layer   SparseLayer
	err     error
}

func (b *yamlSparseBuilder) addStr(key, val string) {
	if b.err != nil || !b.present[key] {
		return
	}
	if val == "" && isYAMLNonClearableStringKey(key) {
		return
	}
	b.err = setSparseJSON(&b.layer, key, val)
}

func addYAMLPtr[T any](b *yamlSparseBuilder, key string, ptr *T) {
	if b.err != nil || !b.present[key] || ptr == nil {
		return
	}
	b.err = setSparseJSON(&b.layer, key, *ptr)
}

func addYAMLSlice[T any](b *yamlSparseBuilder, key string, s []T) {
	if b.err != nil || !b.present[key] {
		return
	}
	if s == nil {
		s = []T{}
	}
	b.err = setSparseJSON(&b.layer, key, s)
}

func buildSparseFromYAML(raw *YAMLConfig, present map[string]bool) (SparseLayer, error) {
	b := yamlSparseBuilder{
		present: present,
		layer:   NewSparseLayer(),
	}
	populateYAMLCore(&b, raw)
	populateYAMLExt(&b, raw)
	if b.err != nil {
		return SparseLayer{}, b.err
	}
	return b.layer, nil
}

func populateYAMLCore(b *yamlSparseBuilder, raw *YAMLConfig) {
	b.addStr("server.listen_addr", raw.Server.ListenAddr)
	addYAMLPtr(b, "server.listen_port", raw.Server.ListenPort)
	b.addStr("server.rpc_secret", raw.Server.RPCSecret)
	addYAMLPtr(b, "server.cors_allow_origin", raw.Server.CORSAllowOrigin)
	addYAMLPtr(b, "server.allow_origin_all", raw.Server.AllowOriginAll)
	b.addStr("server.tls_cert", raw.Server.TLSCert)
	b.addStr("server.tls_key", raw.Server.TLSKey)

	b.addStr("storage.dir", raw.Storage.Dir)
	b.addStr("storage.temp_dir", raw.Storage.TempDir)
	b.addStr("storage.state_dir", raw.Storage.StateDir)
	b.addStr("storage.db_name", raw.Storage.DBName)
	b.addStr("storage.part_suffix", raw.Storage.PartSuffix)
	b.addStr("storage.disk_buffer_budget", raw.Storage.DiskBufferBudget)
	b.addStr("storage.disk_block_size", raw.Storage.DiskBlockSize)
	b.addStr("storage.duplicate_policy", raw.Storage.DuplicatePolicy)
	addYAMLPtr(b, "storage.auto_resume", raw.Storage.AutoResume)
	addYAMLPtr(b, "storage.history_max_items", raw.Storage.HistoryMaxItems)
	addYAMLPtr(b, "storage.history_max_age_days", raw.Storage.HistoryMaxAgeDays)
	b.addStr("storage.history_cleanup_scope", raw.Storage.HistoryCleanupScope)
	addYAMLPtr(b, "storage.history_cleanup_interval", raw.Storage.HistoryCleanupInterval)
	b.addStr("storage.disk_space_min_free", raw.Storage.DiskSpaceMinFree)
	addYAMLPtr(b, "storage.disk_space_check_interval", raw.Storage.DiskSpaceCheckInterval)

	b.addStr("log.level", raw.Log.Level)
	b.addStr("log.format", raw.Log.Format)
	b.addStr("log.file", raw.Log.File)
	b.addStr("log.max_size", raw.Log.MaxSize)
	addYAMLPtr(b, "log.max_backups", raw.Log.MaxBackups)

	b.addStr("proxy.all_proxy", raw.Proxy.AllProxy)
	addYAMLSlice(b, "proxy.no_proxy", raw.Proxy.NoProxy)
	addYAMLSlice(b, "proxy.rules", raw.Proxy.Rules)

	addYAMLPtr(b, "schedule.enabled", raw.Schedule.Enabled)
	addYAMLPtr(b, "schedule.default_limit", raw.Schedule.DefaultLimit)
	addYAMLSlice(b, "schedule.windows", raw.Schedule.Windows)

	addYAMLSlice(b, "network.dns_servers", raw.Network.DNSServers)
	b.addStr("network.doh_url", raw.Network.DoHURL)
	b.addStr("network.ip_preference", raw.Network.IPPreference)
	addYAMLPtr(b, "network.enable_http3", raw.Network.EnableHTTP3)
	b.addStr("network.cookies_file", raw.Network.CookiesFile)
	addYAMLPtr(b, "network.netrc_enabled", raw.Network.NetrcEnabled)
	b.addStr("network.netrc_path", raw.Network.NetrcPath)
}

func populateYAMLExt(b *yamlSparseBuilder, raw *YAMLConfig) {
	addYAMLPtr(b, "bt.enabled", raw.BT.Enabled)
	addYAMLPtr(b, "bt.listen_port", raw.BT.ListenPort)
	addYAMLPtr(b, "bt.enable_dht", raw.BT.EnableDHT)
	addYAMLPtr(b, "bt.enable_pex", raw.BT.EnablePEX)
	addYAMLPtr(b, "bt.enable_lpd", raw.BT.EnableLPD)
	addYAMLPtr(b, "bt.enable_port_forwarding", raw.BT.EnablePortForwarding)
	b.addStr("bt.peer_id_prefix", raw.BT.PeerIDPrefix)
	b.addStr("bt.user_agent", raw.BT.UserAgent)
	addYAMLSlice(b, "bt.tracker_subscribe_urls", raw.BT.TrackerSubscribeURLs)
	addYAMLPtr(b, "bt.tracker_refresh_interval", raw.BT.TrackerRefreshInterval)
	populateYAMLBTAntiLeech(b, &raw.BT.AntiLeech)

	b.addStr("hooks.on_download_start", raw.Hooks.OnDownloadStart)
	b.addStr("hooks.on_download_pause", raw.Hooks.OnDownloadPause)
	b.addStr("hooks.on_download_stop", raw.Hooks.OnDownloadStop)
	b.addStr("hooks.on_download_complete", raw.Hooks.OnDownloadComplete)
	b.addStr("hooks.on_download_error", raw.Hooks.OnDownloadError)
	b.addStr("hooks.on_bt_download_complete", raw.Hooks.OnBTDownloadComplete)
	addYAMLPtr(b, "hooks.shell_timeout", raw.Hooks.ShellTimeout)
	addYAMLSlice(b, "hooks.webhooks", raw.Hooks.Webhooks)

	addYAMLPtr(b, "webui.enabled", raw.WebUI.Enabled)
	b.addStr("webui.dir", raw.WebUI.Dir)

	addYAMLPtr(b, "api.enabled", raw.API.Enabled)
	addYAMLPtr(b, "api.enable_metrics", raw.API.EnableMetrics)
	addYAMLPtr(b, "api.enable_pprof", raw.API.EnablePprof)

	addYAMLPtr(b, "compat.qbittorrent.enabled", raw.Compat.QBittorrent.Enabled)
	b.addStr("compat.qbittorrent.path_prefix", raw.Compat.QBittorrent.PathPrefix)
	addYAMLPtr(b, "compat.qbittorrent.username", raw.Compat.QBittorrent.Username)
	b.addStr("compat.qbittorrent.password", raw.Compat.QBittorrent.Password)

	addYAMLPtr(b, "compat.transmission.enabled", raw.Compat.Transmission.Enabled)
	b.addStr("compat.transmission.path_prefix", raw.Compat.Transmission.PathPrefix)
	addYAMLPtr(b, "compat.transmission.username", raw.Compat.Transmission.Username)
	b.addStr("compat.transmission.password", raw.Compat.Transmission.Password)

	populateYAMLAutomation(b, &raw.Automation)
	populateYAMLStreaming(b, &raw.Streaming)

	b.addStr("extproto.s3.endpoint", raw.ExtProto.S3.Endpoint)
	b.addStr("extproto.s3.region", raw.ExtProto.S3.Region)
	b.addStr("extproto.s3.access_key_id", raw.ExtProto.S3.AccessKeyID)
	b.addStr("extproto.s3.secret_access_key", raw.ExtProto.S3.SecretAccessKey)
	addYAMLPtr(b, "extproto.s3.use_path_style", raw.ExtProto.S3.UsePathStyle)
	addYAMLPtr(b, "extproto.s3.skip_verify_tls", raw.ExtProto.S3.SkipVerifyTLS)

	b.addStr("extproto.sftp.known_hosts_file", raw.ExtProto.SFTP.KnownHostsFile)
	b.addStr("extproto.sftp.username", raw.ExtProto.SFTP.Username)
	b.addStr("extproto.sftp.password", raw.ExtProto.SFTP.Password)
	b.addStr("extproto.sftp.private_key_file", raw.ExtProto.SFTP.PrivateKeyFile)
	b.addStr("extproto.sftp.passphrase", raw.ExtProto.SFTP.Passphrase)
}

func populateYAMLBTAntiLeech(b *yamlSparseBuilder, al *YAMLBitTorrentAntiLeechConfig) {
	addYAMLPtr(b, "bt.anti_leech.enabled", al.Enabled)
	b.addStr("bt.anti_leech.mode", al.Mode)
	addYAMLPtr(b, "bt.anti_leech.ban_ttl", al.BanTTL)
	addYAMLPtr(b, "bt.anti_leech.persist_bans", al.PersistBans)
	addYAMLPtr(b, "bt.anti_leech.use_builtin_rules", al.UseBuiltinRules)
	addYAMLPtr(b, "bt.anti_leech.ignore_private_ips", al.IgnorePrivateIPs)
	addYAMLPtr(b, "bt.anti_leech.strict_tit_for_tat", al.StrictTitForTat)
	addYAMLPtr(b, "bt.anti_leech.stall_upload_pause_enabled", al.StallUploadPauseEnabled)
	addYAMLPtr(b, "bt.anti_leech.stall_upload_timeout", al.StallUploadTimeout)
	b.addStr("bt.anti_leech.stall_upload_min_bytes", al.StallUploadMinBytes)
	addYAMLPtr(b, "bt.anti_leech.progress_cheat_enabled", al.ProgressCheatEnabled)
	b.addStr("bt.anti_leech.min_torrent_size", al.MinTorrentSize)
	b.addStr("bt.anti_leech.min_upload_bytes", al.MinUploadBytes)
	b.addStr("bt.anti_leech.max_unreported_bytes", al.MaxUnreportedBytes)
	addYAMLPtr(b, "bt.anti_leech.max_progress_diff", al.MaxProgressDiff)
	addYAMLPtr(b, "bt.anti_leech.max_rewind_diff", al.MaxRewindDiff)
	addYAMLPtr(b, "bt.anti_leech.max_upload_ratio", al.MaxUploadRatio)
	addYAMLSlice(b, "bt.anti_leech.allowed_cidrs", al.AllowedCIDRs)
	addYAMLSlice(b, "bt.anti_leech.blocked_cidrs", al.BlockedCIDRs)
	addYAMLSlice(b, "bt.anti_leech.allowed_peer_ids", al.AllowedPeerIDs)
	addYAMLSlice(b, "bt.anti_leech.blocked_peer_ids", al.BlockedPeerIDs)
	addYAMLSlice(b, "bt.anti_leech.allowed_client_names", al.AllowedClientNames)
	addYAMLSlice(b, "bt.anti_leech.blocked_client_names", al.BlockedClientNames)
	addYAMLSlice(b, "bt.anti_leech.rule_subscribe_urls", al.RuleSubscribeURLs)
	addYAMLPtr(b, "bt.anti_leech.rule_refresh_interval", al.RuleRefreshInterval)
}

func setSparseJSON[T any](layer *SparseLayer, key string, val T) error {
	encoded, err := jsonv2.Marshal(val, jsonv2.Deterministic(true))
	if err != nil {
		return fmt.Errorf("%w: encode config key %q", ErrInvalidConfig, key)
	}
	return layer.Set(key, jsontext.Value(encoded))
}
