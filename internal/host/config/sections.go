package config

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	maxBTPeerIDPrefixLen = 20
	maxBTUserAgentLen    = 256
	maxWebhookRetries    = 100
)

func ParseHookKind(raw string) (fsm.HookKind, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return fsm.HookInvalid, fmt.Errorf("%w: hook event name must not contain control characters", ErrInvalidConfig)
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on-download-start", "on_download_start":
		return fsm.HookStart, nil
	case "on-download-pause", "on_download_pause":
		return fsm.HookPause, nil
	case "on-download-stop", "on_download_stop":
		return fsm.HookStop, nil
	case "on-download-complete", "on_download_complete":
		return fsm.HookComplete, nil
	case "on-download-error", "on_download_error":
		return fsm.HookError, nil
	case "on-bt-download-complete", "on_bt_download_complete":
		return fsm.HookBtComplete, nil
	default:
		return fsm.HookInvalid, fmt.Errorf("%w: unknown hook event %q", ErrInvalidConfig, redact.Text(raw))
	}
}

func applyYAMLNetwork(dst *NetworkConfig, src *YAMLNetworkConfig) error {
	if len(src.DNSServers) > 0 {
		dst.DNSServers = slices.Clone(src.DNSServers)
	}
	if src.DoHURL != "" {
		if strings.ContainsAny(src.DoHURL, "\x00\r\n") {
			return fmt.Errorf("%w: network.doh_url must not contain control characters", ErrInvalidConfig)
		}
		dst.DoHURL = strings.TrimSpace(src.DoHURL)
	}
	if src.IPPreference != "" {
		pref, err := sys.ParseIPPreference(src.IPPreference)
		if err != nil {
			return fmt.Errorf("%w: network.ip_preference: %w", ErrInvalidConfig, err)
		}
		dst.IPPreference = pref
	}
	if src.EnableHTTP3 != nil {
		dst.EnableHTTP3 = *src.EnableHTTP3
	}
	if src.CookiesFile != "" {
		clean, err := normalizeOptionalFilePath("network.cookies_file", src.CookiesFile)
		if err != nil {
			return err
		}
		dst.CookiesFile = clean
	}
	if src.NetrcEnabled != nil {
		dst.NetrcEnabled = *src.NetrcEnabled
	}
	if src.NetrcPath != "" {
		clean, err := normalizeOptionalFilePath("network.netrc_path", src.NetrcPath)
		if err != nil {
			return err
		}
		dst.NetrcPath = clean
	}
	return nil
}

func applyYAMLBitTorrent(dst *BitTorrentConfig, src *YAMLBitTorrentConfig) error {
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	if src.ListenPort != nil {
		dst.ListenPort = *src.ListenPort
	}
	if src.EnableDHT != nil {
		dst.EnableDHT = *src.EnableDHT
	}
	if src.EnablePEX != nil {
		dst.EnablePEX = *src.EnablePEX
	}
	if src.EnableLPD != nil {
		dst.EnableLPD = *src.EnableLPD
	}
	if src.EnablePortForwarding != nil {
		dst.EnablePortForwarding = *src.EnablePortForwarding
	}
	if src.PeerIDPrefix != "" {
		if strings.ContainsAny(src.PeerIDPrefix, "\x00\r\n") {
			return fmt.Errorf("%w: bt.peer_id_prefix must not contain control characters", ErrInvalidConfig)
		}
		if strings.TrimSpace(src.PeerIDPrefix) == "" {
			return fmt.Errorf("%w: bt.peer_id_prefix must not be whitespace-only", ErrInvalidConfig)
		}
		dst.PeerIDPrefix = src.PeerIDPrefix
	}
	if src.UserAgent != "" {
		if strings.ContainsAny(src.UserAgent, "\x00\r\n") {
			return fmt.Errorf("%w: bt.user_agent must not contain control characters", ErrInvalidConfig)
		}
		trimmed := strings.TrimSpace(src.UserAgent)
		if trimmed == "" {
			return fmt.Errorf("%w: bt.user_agent must not be whitespace-only", ErrInvalidConfig)
		}
		dst.UserAgent = trimmed
	}
	if len(src.TrackerSubscribeURLs) > 0 {
		urls := make([]string, 0, len(src.TrackerSubscribeURLs))
		for i, rawURL := range src.TrackerSubscribeURLs {
			if strings.ContainsAny(rawURL, "\x00\r\n") {
				return fmt.Errorf("%w: bt.tracker_subscribe_urls[%d] must not contain control characters", ErrInvalidConfig, i)
			}
			urls = append(urls, strings.TrimSpace(rawURL))
		}
		dst.TrackerSubscribeURLs = urls
	}
	if src.TrackerRefreshInterval != nil {
		dst.TrackerRefreshInterval = *src.TrackerRefreshInterval
	}
	return applyYAMLBTAntiLeech(&dst.AntiLeech, &src.AntiLeech)
}

func applyYAMLHooks(dst *HooksConfig, src *YAMLHooksConfig) error {
	if err := applyYAMLHookScripts(dst, src); err != nil {
		return err
	}
	if src.ShellTimeout != nil {
		dst.ShellTimeout = *src.ShellTimeout
	}
	if len(src.Webhooks) == 0 {
		return nil
	}
	webhooks := make([]WebhookConfig, 0, len(src.Webhooks))
	for i := range src.Webhooks {
		w, err := convertYAMLWebhook(i, &src.Webhooks[i])
		if err != nil {
			return err
		}
		webhooks = append(webhooks, w)
	}
	dst.Webhooks = webhooks
	return nil
}

func applyYAMLHookScripts(dst *HooksConfig, src *YAMLHooksConfig) error {
	entries := []struct {
		name string
		kind fsm.HookKind
		raw  string
	}{
		{"hooks.on_download_start", fsm.HookStart, src.OnDownloadStart},
		{"hooks.on_download_pause", fsm.HookPause, src.OnDownloadPause},
		{"hooks.on_download_stop", fsm.HookStop, src.OnDownloadStop},
		{"hooks.on_download_complete", fsm.HookComplete, src.OnDownloadComplete},
		{"hooks.on_download_error", fsm.HookError, src.OnDownloadError},
		{"hooks.on_bt_download_complete", fsm.HookBtComplete, src.OnBTDownloadComplete},
	}
	for _, e := range entries {
		if e.raw == "" {
			continue
		}
		if strings.ContainsAny(e.raw, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, e.name)
		}
		trimmed := strings.TrimSpace(e.raw)
		if trimmed == "" {
			return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, e.name)
		}
		if dst.Scripts == nil {
			dst.Scripts = make(map[fsm.HookKind]string)
		}
		dst.Scripts[e.kind] = trimmed
	}
	return nil
}

func convertYAMLWebhook(idx int, src *YAMLWebhookConfig) (WebhookConfig, error) {
	if strings.ContainsAny(src.Secret, "\x00\r\n") {
		return WebhookConfig{}, fmt.Errorf("%w: hooks.webhooks[%d].secret must not contain control characters", ErrInvalidConfig, idx)
	}
	var events []fsm.HookKind
	if len(src.Events) > 0 {
		events = make([]fsm.HookKind, 0, len(src.Events))
		for _, rawEv := range src.Events {
			kind, err := ParseHookKind(rawEv)
			if err != nil {
				return WebhookConfig{}, fmt.Errorf("hooks.webhooks[%d].events: %w", idx, err)
			}
			if !slices.Contains(events, kind) {
				events = append(events, kind)
			}
		}
	}
	timeout := algebraic.FromStdDuration(DefaultWebhookTimeout)
	if src.Timeout != nil {
		timeout = *src.Timeout
	}
	maxRetries := algebraic.OptionFromPtr(src.MaxRetries)
	retryBaseWait := algebraic.FromStdDuration(DefaultWebhookRetryBaseWait)
	if src.RetryBaseWait != nil {
		retryBaseWait = *src.RetryBaseWait
	}
	var headers map[string]string
	if len(src.Headers) > 0 {
		headers = maps.Clone(src.Headers)
	}
	if strings.ContainsAny(src.URL, "\x00\r\n") {
		return WebhookConfig{}, fmt.Errorf("%w: hooks.webhooks[%d].url must not contain control characters", ErrInvalidConfig, idx)
	}
	w := WebhookConfig{
		URL:           strings.TrimSpace(src.URL),
		Headers:       headers,
		Events:        events,
		Timeout:       timeout,
		MaxRetries:    maxRetries,
		RetryBaseWait: retryBaseWait,
	}
	if src.Secret != "" {
		w.Secret = secret.New(src.Secret)
	}
	return w, nil
}

func applyYAMLWebUI(dst *WebUIConfig, src *YAMLWebUIConfig) error {
	if src.Dir != "" {
		if strings.ContainsAny(src.Dir, "\x00\r\n") {
			return fmt.Errorf("%w: webui.dir must not contain control characters", ErrInvalidConfig)
		}
		trimmed := strings.TrimSpace(src.Dir)
		if trimmed == "" {
			return fmt.Errorf("%w: webui.dir must not be whitespace-only", ErrInvalidConfig)
		}
		dst.Dir = trimmed
		if src.Enabled == nil {
			dst.Enabled = true
		}
	}
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	return nil
}

func validateNetworkConfig(n *NetworkConfig) error {
	if !n.IPPreference.IsValid() {
		return fmt.Errorf("%w: network.ip_preference %q is invalid", ErrInvalidConfig, n.IPPreference)
	}
	if strings.ContainsAny(n.DoHURL, "\x00\r\n") {
		return fmt.Errorf("%w: network.doh_url must not contain control characters", ErrInvalidConfig)
	}
	if _, err := normalizeOptionalFilePath("network.cookies_file", n.CookiesFile); err != nil {
		return err
	}
	if _, err := normalizeOptionalFilePath("network.netrc_path", n.NetrcPath); err != nil {
		return err
	}
	resolver, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		Servers:               n.DNSServers,
		DoHURL:                n.DoHURL,
		AllowInsecureLoopback: true,
		Preference:            n.IPPreference,
	})
	if err != nil {
		return fmt.Errorf("%w: network: %w", ErrInvalidConfig, err)
	}
	_ = resolver.Close()
	return nil
}

func validateBitTorrentConfig(bt *BitTorrentConfig) error {
	if bt.ListenPort < 0 || bt.ListenPort > 65535 {
		return fmt.Errorf("%w: bt.listen_port %d out of range [0, 65535]", ErrInvalidConfig, bt.ListenPort)
	}
	if bt.PeerIDPrefix == "" || len(bt.PeerIDPrefix) > maxBTPeerIDPrefixLen || hasControlChars(bt.PeerIDPrefix) || strings.TrimSpace(bt.PeerIDPrefix) == "" {
		return fmt.Errorf("%w: bt.peer_id_prefix must be 1-%d printable characters without control characters", ErrInvalidConfig, maxBTPeerIDPrefixLen)
	}
	if len(bt.UserAgent) > maxBTUserAgentLen || hasControlChars(bt.UserAgent) || (bt.UserAgent != "" && strings.TrimSpace(bt.UserAgent) == "") {
		return fmt.Errorf("%w: bt.user_agent is invalid", ErrInvalidConfig)
	}
	if bt.TrackerRefreshInterval.Std() <= 0 {
		return fmt.Errorf("%w: bt.tracker_refresh_interval %s must be positive", ErrInvalidConfig, bt.TrackerRefreshInterval)
	}
	for i, rawURL := range bt.TrackerSubscribeURLs {
		if err := validateHTTPURLField(fmt.Sprintf("bt.tracker_subscribe_urls[%d]", i), rawURL); err != nil {
			return err
		}
	}
	return validateBTAntiLeech(&bt.AntiLeech)
}

func validateHooksConfig(h *HooksConfig) error {
	if h.ShellTimeout.Std() <= 0 {
		return fmt.Errorf("%w: hooks.shell_timeout %s must be positive", ErrInvalidConfig, h.ShellTimeout)
	}
	for kind, path := range h.Scripts {
		if !kind.IsValid() {
			return fmt.Errorf("%w: hooks.scripts contains invalid hook kind %v", ErrInvalidConfig, kind)
		}
		if strings.ContainsAny(path, "\x00\r\n") || strings.TrimSpace(path) == "" {
			return fmt.Errorf("%w: hooks script path for %s must be non-empty without control characters", ErrInvalidConfig, kind)
		}
	}
	for i := range h.Webhooks {
		if err := validateWebhookConfig(i, &h.Webhooks[i]); err != nil {
			return err
		}
	}
	return nil
}

func validateWebhookConfig(idx int, w *WebhookConfig) error {
	if err := validateWebhookURLConfig(idx, w.URL); err != nil {
		return err
	}
	if w.Timeout.Std() <= 0 {
		return fmt.Errorf("%w: hooks.webhooks[%d].timeout %s must be positive", ErrInvalidConfig, idx, w.Timeout)
	}
	if maxRetries, ok := w.MaxRetries.Get(); ok && (maxRetries < 0 || maxRetries > maxWebhookRetries) {
		return fmt.Errorf("%w: hooks.webhooks[%d].max_retries %d out of range [0, %d]", ErrInvalidConfig, idx, maxRetries, maxWebhookRetries)
	}
	if w.RetryBaseWait.Std() <= 0 {
		return fmt.Errorf("%w: hooks.webhooks[%d].retry_base_wait %s must be positive", ErrInvalidConfig, idx, w.RetryBaseWait)
	}
	for k, v := range w.Headers {
		tk := strings.TrimSpace(k)
		if tk == "" || strings.ContainsAny(tk, "\x00\r\n:") || strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: hooks.webhooks[%d].headers contains invalid header", ErrInvalidConfig, idx)
		}
	}
	for _, kind := range w.Events {
		if !kind.IsValid() {
			return fmt.Errorf("%w: hooks.webhooks[%d].events contains invalid hook kind %v", ErrInvalidConfig, idx, kind)
		}
	}
	return nil
}

func validateWebhookURLConfig(idx int, raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return fmt.Errorf("%w: hooks.webhooks[%d].url must not contain control characters", ErrInvalidConfig, idx)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%w: hooks.webhooks[%d].url must not be empty", ErrInvalidConfig, idx)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return fmt.Errorf("%w: hooks.webhooks[%d].url %q is invalid", ErrInvalidConfig, idx, redact.URL(trimmed))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: hooks.webhooks[%d].url %q must use http or https scheme", ErrInvalidConfig, idx, redact.URL(trimmed))
	}
	if port := u.Port(); port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("%w: hooks.webhooks[%d].url %q has invalid port", ErrInvalidConfig, idx, redact.URL(trimmed))
		}
	}
	return nil
}

func validateWebUIConfig(w *WebUIConfig) error {
	if strings.ContainsAny(w.Dir, "\x00\r\n") {
		return fmt.Errorf("%w: webui.dir must not contain control characters", ErrInvalidConfig)
	}
	if w.Dir != "" && strings.TrimSpace(w.Dir) == "" {
		return fmt.Errorf("%w: webui.dir must not be whitespace-only", ErrInvalidConfig)
	}
	return nil
}

func hasControlChars(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
