package config

import (
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	minBTAntiLeechBanTTL              = time.Second
	maxBTAntiLeechBanTTL              = 720 * time.Hour
	minBTAntiLeechStallUploadTimeout  = time.Second
	maxBTAntiLeechStallUploadTimeout  = 24 * time.Hour
	minBTAntiLeechBytes               = int64(16 << 10)
	maxBTAntiLeechBytes               = int64(1 << 40)
	minBTAntiLeechUploadRatio         = 1.0
	maxBTAntiLeechUploadRatio         = 100.0
	maxBTAntiLeechCIDRs               = 4096
	maxBTAntiLeechPatterns            = 512
	maxBTAntiLeechPatternBytes        = 256
	minBTAntiLeechRuleRefreshInterval = time.Minute
	maxBTAntiLeechRuleRefreshInterval = 720 * time.Hour
	maxBTAntiLeechRuleSubscribeURLs   = 16
)

func applyYAMLBTAntiLeech(dst *BitTorrentAntiLeechConfig, src *YAMLBitTorrentAntiLeechConfig) error {
	assignBoolPtr(&dst.Enabled, src.Enabled)
	assignBoolPtr(&dst.PersistBans, src.PersistBans)
	assignBoolPtr(&dst.UseBuiltinRules, src.UseBuiltinRules)
	assignBoolPtr(&dst.IgnorePrivateIPs, src.IgnorePrivateIPs)
	assignBoolPtr(&dst.StrictTitForTat, src.StrictTitForTat)
	assignBoolPtr(&dst.StallUploadPauseEnabled, src.StallUploadPauseEnabled)
	assignBoolPtr(&dst.ProgressCheatEnabled, src.ProgressCheatEnabled)

	if src.Mode != "" {
		if hasControlChars(src.Mode) {
			return fmt.Errorf("%w: bt.anti_leech.mode must not contain control characters", ErrInvalidConfig)
		}
		dst.Mode = strings.ToLower(strings.TrimSpace(src.Mode))
	}
	if src.BanTTL != nil {
		dst.BanTTL = *src.BanTTL
	}
	if src.StallUploadTimeout != nil {
		dst.StallUploadTimeout = *src.StallUploadTimeout
	}
	if src.RuleRefreshInterval != nil {
		dst.RuleRefreshInterval = *src.RuleRefreshInterval
	}
	for _, f := range []struct {
		key string
		raw string
		dst *option.ByteSize
	}{
		{"bt.anti_leech.min_torrent_size", src.MinTorrentSize, &dst.MinTorrentSize},
		{"bt.anti_leech.min_upload_bytes", src.MinUploadBytes, &dst.MinUploadBytes},
		{"bt.anti_leech.max_unreported_bytes", src.MaxUnreportedBytes, &dst.MaxUnreportedBytes},
		{"bt.anti_leech.stall_upload_min_bytes", src.StallUploadMinBytes, &dst.StallUploadMinBytes},
	} {
		if f.raw == "" {
			continue
		}
		if hasControlChars(f.raw) {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, f.key)
		}
		sz, err := option.ParseByteSize(strings.TrimSpace(f.raw))
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, f.key, err)
		}
		*f.dst = sz
	}
	if src.MaxProgressDiff != nil {
		dst.MaxProgressDiff = *src.MaxProgressDiff
	}
	if src.MaxRewindDiff != nil {
		dst.MaxRewindDiff = *src.MaxRewindDiff
	}
	if src.MaxUploadRatio != nil {
		dst.MaxUploadRatio = *src.MaxUploadRatio
	}
	assignSlice(&dst.AllowedCIDRs, src.AllowedCIDRs)
	assignSlice(&dst.BlockedCIDRs, src.BlockedCIDRs)
	assignSlice(&dst.AllowedPeerIDs, src.AllowedPeerIDs)
	assignSlice(&dst.BlockedPeerIDs, src.BlockedPeerIDs)
	assignSlice(&dst.AllowedClientNames, src.AllowedClientNames)
	assignSlice(&dst.BlockedClientNames, src.BlockedClientNames)
	assignSlice(&dst.RuleSubscribeURLs, src.RuleSubscribeURLs)
	return nil
}

func assignBoolPtr(dst *bool, src *bool) {
	if src != nil {
		*dst = *src
	}
}

func assignSlice(dst *[]string, src []string) {
	if len(src) > 0 {
		*dst = slices.Clone(src)
	}
}

func validateBTAntiLeech(cfg *BitTorrentAntiLeechConfig) error {
	if cfg.Mode != "ban" && cfg.Mode != "log_only" {
		return fmt.Errorf("%w: bt.anti_leech.mode %q must be ban or log_only", ErrInvalidConfig, redact.Text(cfg.Mode))
	}
	if err := validateDurationRange("bt.anti_leech.ban_ttl", cfg.BanTTL.Std(), minBTAntiLeechBanTTL, maxBTAntiLeechBanTTL); err != nil {
		return err
	}
	if err := validateDurationRange("bt.anti_leech.stall_upload_timeout", cfg.StallUploadTimeout.Std(), minBTAntiLeechStallUploadTimeout, maxBTAntiLeechStallUploadTimeout); err != nil {
		return err
	}
	if err := validateDurationRange("bt.anti_leech.rule_refresh_interval", cfg.RuleRefreshInterval.Std(), minBTAntiLeechRuleRefreshInterval, maxBTAntiLeechRuleRefreshInterval); err != nil {
		return err
	}
	for _, f := range []struct {
		key string
		val option.ByteSize
	}{
		{"bt.anti_leech.min_torrent_size", cfg.MinTorrentSize},
		{"bt.anti_leech.min_upload_bytes", cfg.MinUploadBytes},
		{"bt.anti_leech.max_unreported_bytes", cfg.MaxUnreportedBytes},
		{"bt.anti_leech.stall_upload_min_bytes", cfg.StallUploadMinBytes},
	} {
		b := f.val.Bytes()
		if b < minBTAntiLeechBytes || b > maxBTAntiLeechBytes {
			return fmt.Errorf("%w: %s %d out of range [%d, %d]", ErrInvalidConfig, f.key, b, minBTAntiLeechBytes, maxBTAntiLeechBytes)
		}
	}
	if err := validateFloatRange("bt.anti_leech.max_progress_diff", cfg.MaxProgressDiff, true, 0, 1); err != nil {
		return err
	}
	if err := validateFloatRange("bt.anti_leech.max_rewind_diff", cfg.MaxRewindDiff, true, 0, 1); err != nil {
		return err
	}
	if err := validateFloatRange("bt.anti_leech.max_upload_ratio", cfg.MaxUploadRatio, false, minBTAntiLeechUploadRatio, maxBTAntiLeechUploadRatio); err != nil {
		return err
	}
	for _, f := range []struct {
		key  string
		list []string
	}{
		{"bt.anti_leech.allowed_cidrs", cfg.AllowedCIDRs},
		{"bt.anti_leech.blocked_cidrs", cfg.BlockedCIDRs},
	} {
		if err := validateAntiLeechCIDRList(f.key, f.list); err != nil {
			return err
		}
	}
	for _, f := range []struct {
		key  string
		list []string
	}{
		{"bt.anti_leech.allowed_peer_ids", cfg.AllowedPeerIDs},
		{"bt.anti_leech.blocked_peer_ids", cfg.BlockedPeerIDs},
		{"bt.anti_leech.allowed_client_names", cfg.AllowedClientNames},
		{"bt.anti_leech.blocked_client_names", cfg.BlockedClientNames},
	} {
		if err := validateAntiLeechPatternList(f.key, f.list); err != nil {
			return err
		}
	}
	if err := validateAntiLeechSubscribeURLs("bt.anti_leech.rule_subscribe_urls", cfg.RuleSubscribeURLs); err != nil {
		return err
	}
	return nil
}

func validateDurationRange(key string, v, minV, maxV time.Duration) error {
	if v < minV || v > maxV {
		return fmt.Errorf("%w: %s %s out of range [%s, %s]", ErrInvalidConfig, key, v, minV, maxV)
	}
	return nil
}

func validateFloatRange(key string, v float64, minExclusive bool, minV, maxV float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%w: %s must be finite", ErrInvalidConfig, key)
	}
	below := v < minV
	if minExclusive {
		below = v <= minV
	}
	if below || v > maxV {
		op := "["
		if minExclusive {
			op = "("
		}
		return fmt.Errorf("%w: %s %g out of range %s%g, %g]", ErrInvalidConfig, key, v, op, minV, maxV)
	}
	return nil
}

func validateAntiLeechCIDRList(key string, list []string) error {
	if len(list) > maxBTAntiLeechCIDRs {
		return fmt.Errorf("%w: %s exceeds %d entries", ErrInvalidConfig, key, maxBTAntiLeechCIDRs)
	}
	for i, s := range list {
		if s == "" || strings.TrimSpace(s) != s || hasControlChars(s) {
			return fmt.Errorf("%w: %s[%d] is empty, padded, or contains control characters", ErrInvalidConfig, key, i)
		}
		if strings.ContainsRune(s, '%') {
			return fmt.Errorf("%w: %s[%d] IPv6 zone identifier is not allowed", ErrInvalidConfig, key, i)
		}
		if strings.ContainsRune(s, '/') {
			p, err := netip.ParsePrefix(s)
			if err != nil || !p.IsValid() {
				return fmt.Errorf("%w: %s[%d] invalid CIDR %q", ErrInvalidConfig, key, i, redact.Text(s))
			}
			continue
		}
		addr, err := netip.ParseAddr(s)
		if err != nil || !addr.IsValid() || addr.Zone() != "" {
			return fmt.Errorf("%w: %s[%d] invalid IP %q", ErrInvalidConfig, key, i, redact.Text(s))
		}
	}
	return nil
}

func validateAntiLeechPatternList(key string, list []string) error {
	if len(list) > maxBTAntiLeechPatterns {
		return fmt.Errorf("%w: %s exceeds %d entries", ErrInvalidConfig, key, maxBTAntiLeechPatterns)
	}
	for i, s := range list {
		if s == "" || strings.TrimSpace(s) == "" || hasControlChars(s) {
			return fmt.Errorf("%w: %s[%d] is empty or contains control characters", ErrInvalidConfig, key, i)
		}
		if len(s) > maxBTAntiLeechPatternBytes {
			return fmt.Errorf("%w: %s[%d] exceeds %d bytes", ErrInvalidConfig, key, i, maxBTAntiLeechPatternBytes)
		}
		if expr, ok := strings.CutPrefix(s, "re:"); ok {
			if expr == "" {
				return fmt.Errorf("%w: %s[%d] empty regex pattern", ErrInvalidConfig, key, i)
			}
			if _, err := regexp.Compile(expr); err != nil {
				return fmt.Errorf("%w: %s[%d] invalid regex pattern: %s", ErrInvalidConfig, key, i, redact.Text(err.Error()))
			}
		}
	}
	return nil
}

func validateAntiLeechSubscribeURLs(key string, list []string) error {
	if len(list) > maxBTAntiLeechRuleSubscribeURLs {
		return fmt.Errorf("%w: %s exceeds %d entries", ErrInvalidConfig, key, maxBTAntiLeechRuleSubscribeURLs)
	}
	for i, s := range list {
		if s == "" || strings.TrimSpace(s) != s || hasControlChars(s) {
			return fmt.Errorf("%w: %s[%d] is empty, padded, or contains control characters", ErrInvalidConfig, key, i)
		}
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.Hostname() == "" {
			return fmt.Errorf("%w: %s[%d] %q is not a valid HTTP(S) URL", ErrInvalidConfig, key, i, redact.URL(s))
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("%w: %s[%d] %q must use http or https scheme", ErrInvalidConfig, key, i, redact.URL(s))
		}
	}
	return nil
}
