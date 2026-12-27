package bt

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultAntiLeechBanTTL    = 24 * time.Hour
	minAntiLeechBanTTL        = time.Second
	maxAntiLeechBanTTL        = 720 * time.Hour
	defaultStallUploadTimeout = 10 * time.Minute
	minStallUploadTimeout     = time.Second
	maxStallUploadTimeout     = 24 * time.Hour

	defaultStallUploadMinBytes = int64(64 << 20)
	defaultMinTorrentSize      = int64(32 << 20)
	defaultMinUploadBytes      = int64(32 << 20)
	defaultMaxUnreportedBytes  = int64(64 << 20)
	minAntiLeechBytes          = int64(16 << 10)
	maxAntiLeechBytes          = int64(1 << 40)

	defaultMaxProgressDiff = 0.10
	defaultMaxRewindDiff   = 0.05
	defaultMaxUploadRatio  = 1.10
	minMaxUploadRatio      = 1.0
	maxMaxUploadRatio      = 100.0

	maxAntiLeechCIDRs                   = 4096
	maxAntiLeechPatterns                = 512
	maxAntiLeechPatternBytes            = 256
	maxManualBanReasonBytes             = 128
	defaultAntiLeechRuleRefreshInterval = 6 * time.Hour
	minAntiLeechRuleRefreshInterval     = time.Minute
	maxAntiLeechRuleRefreshInterval     = 720 * time.Hour
	maxAntiLeechRuleSubscribeURLs       = 16
)

//kakera:failclosed
type AntiLeechMode uint8

const (
	AntiLeechModeInvalid AntiLeechMode = iota
	AntiLeechModeBan
	AntiLeechModeLogOnly
)

func (m AntiLeechMode) IsValid() bool {
	switch m {
	case AntiLeechModeBan, AntiLeechModeLogOnly:
		return true
	case AntiLeechModeInvalid:
		return false
	default:
		return false
	}
}

func (m AntiLeechMode) String() string {
	switch m {
	case AntiLeechModeInvalid:
		return "invalid"
	case AntiLeechModeBan:
		return "ban"
	case AntiLeechModeLogOnly:
		return "log_only"
	default:
		return "invalid"
	}
}

func ParseAntiLeechMode(raw string) (AntiLeechMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ban":
		return AntiLeechModeBan, nil
	case "log_only":
		return AntiLeechModeLogOnly, nil
	default:
		return AntiLeechModeInvalid, fmt.Errorf("%w: %w: invalid anti_leech mode %q", ErrInvalidConfig, ports.ErrInvalidArgument, redact.Text(raw))
	}
}

type AntiLeechConfig struct {
	Enabled                 bool
	Mode                    AntiLeechMode
	BanTTL                  time.Duration
	PersistBans             bool
	UseBuiltinRules         bool
	IgnorePrivateIPs        bool
	StrictTitForTat         bool
	StallUploadPauseEnabled bool
	StallUploadTimeout      time.Duration
	StallUploadMinBytes     int64
	ProgressCheatEnabled    bool
	MinTorrentSize          int64
	MinUploadBytes          int64
	MaxUnreportedBytes      int64
	MaxProgressDiff         float64
	MaxRewindDiff           float64
	MaxUploadRatio          float64

	AllowedCIDRs        []string
	BlockedCIDRs        []string
	AllowedPeerIDs      []string
	BlockedPeerIDs      []string
	AllowedClientNames  []string
	BlockedClientNames  []string
	RuleSubscribeURLs   []string
	RuleRefreshInterval time.Duration
}

func DefaultAntiLeechConfig() AntiLeechConfig {
	return AntiLeechConfig{
		Enabled:                 false,
		Mode:                    AntiLeechModeBan,
		BanTTL:                  defaultAntiLeechBanTTL,
		PersistBans:             true,
		UseBuiltinRules:         true,
		IgnorePrivateIPs:        true,
		StrictTitForTat:         true,
		StallUploadPauseEnabled: true,
		StallUploadTimeout:      defaultStallUploadTimeout,
		StallUploadMinBytes:     defaultStallUploadMinBytes,
		ProgressCheatEnabled:    true,
		MinTorrentSize:          defaultMinTorrentSize,
		MinUploadBytes:          defaultMinUploadBytes,
		MaxUnreportedBytes:      defaultMaxUnreportedBytes,
		MaxProgressDiff:         defaultMaxProgressDiff,
		MaxRewindDiff:           defaultMaxRewindDiff,
		MaxUploadRatio:          defaultMaxUploadRatio,
		RuleRefreshInterval:     defaultAntiLeechRuleRefreshInterval,
	}
}

func ValidateAntiLeechConfig(cfg AntiLeechConfig) error {
	_, _, err := validateAndNormalizeAntiLeechConfig(cfg)
	return err
}

func (c AntiLeechConfig) Equal(other AntiLeechConfig) bool {
	return c.Enabled == other.Enabled &&
		c.Mode == other.Mode &&
		c.BanTTL == other.BanTTL &&
		c.PersistBans == other.PersistBans &&
		c.UseBuiltinRules == other.UseBuiltinRules &&
		c.IgnorePrivateIPs == other.IgnorePrivateIPs &&
		c.StrictTitForTat == other.StrictTitForTat &&
		c.StallUploadPauseEnabled == other.StallUploadPauseEnabled &&
		c.StallUploadTimeout == other.StallUploadTimeout &&
		c.StallUploadMinBytes == other.StallUploadMinBytes &&
		c.ProgressCheatEnabled == other.ProgressCheatEnabled &&
		c.MinTorrentSize == other.MinTorrentSize &&
		c.MinUploadBytes == other.MinUploadBytes &&
		c.MaxUnreportedBytes == other.MaxUnreportedBytes &&
		c.MaxProgressDiff == other.MaxProgressDiff &&
		c.MaxRewindDiff == other.MaxRewindDiff &&
		c.MaxUploadRatio == other.MaxUploadRatio &&
		slices.Equal(c.AllowedCIDRs, other.AllowedCIDRs) &&
		slices.Equal(c.BlockedCIDRs, other.BlockedCIDRs) &&
		slices.Equal(c.AllowedPeerIDs, other.AllowedPeerIDs) &&
		slices.Equal(c.BlockedPeerIDs, other.BlockedPeerIDs) &&
		slices.Equal(c.AllowedClientNames, other.AllowedClientNames) &&
		slices.Equal(c.BlockedClientNames, other.BlockedClientNames) &&
		slices.Equal(c.RuleSubscribeURLs, other.RuleSubscribeURLs) &&
		c.RuleRefreshInterval == other.RuleRefreshInterval
}

func (c AntiLeechConfig) isZero() bool {
	return !c.Enabled &&
		c.Mode == AntiLeechModeInvalid &&
		c.BanTTL == 0 &&
		!c.PersistBans &&
		!c.UseBuiltinRules &&
		!c.IgnorePrivateIPs &&
		!c.StrictTitForTat &&
		!c.StallUploadPauseEnabled &&
		c.StallUploadTimeout == 0 &&
		c.StallUploadMinBytes == 0 &&
		!c.ProgressCheatEnabled &&
		c.MinTorrentSize == 0 &&
		c.MinUploadBytes == 0 &&
		c.MaxUnreportedBytes == 0 &&
		c.MaxProgressDiff == 0 &&
		c.MaxRewindDiff == 0 &&
		c.MaxUploadRatio == 0 &&
		len(c.AllowedCIDRs) == 0 &&
		len(c.BlockedCIDRs) == 0 &&
		len(c.AllowedPeerIDs) == 0 &&
		len(c.BlockedPeerIDs) == 0 &&
		len(c.AllowedClientNames) == 0 &&
		len(c.BlockedClientNames) == 0 &&
		len(c.RuleSubscribeURLs) == 0 &&
		c.RuleRefreshInterval == 0
}

func cloneAntiLeechConfig(cfg AntiLeechConfig) AntiLeechConfig {
	out := cfg
	out.AllowedCIDRs = cloneNonEmptyStrings(cfg.AllowedCIDRs)
	out.BlockedCIDRs = cloneNonEmptyStrings(cfg.BlockedCIDRs)
	out.AllowedPeerIDs = cloneNonEmptyStrings(cfg.AllowedPeerIDs)
	out.BlockedPeerIDs = cloneNonEmptyStrings(cfg.BlockedPeerIDs)
	out.AllowedClientNames = cloneNonEmptyStrings(cfg.AllowedClientNames)
	out.BlockedClientNames = cloneNonEmptyStrings(cfg.BlockedClientNames)
	out.RuleSubscribeURLs = cloneNonEmptyStrings(cfg.RuleSubscribeURLs)
	return out
}

func cloneNonEmptyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return slices.Clone(in)
}

func validateAndNormalizeAntiLeechConfig(cfg AntiLeechConfig) (AntiLeechConfig, *compiledAntiLeechRules, error) {
	if cfg.isZero() {
		def := DefaultAntiLeechConfig()
		return def, &compiledAntiLeechRules{useBuiltin: def.UseBuiltinRules}, nil
	}

	norm, err := normalizeAntiLeechScalars(cfg)
	if err != nil {
		return AntiLeechConfig{}, nil, err
	}

	rules := &compiledAntiLeechRules{useBuiltin: norm.UseBuiltinRules}
	if err := compileAntiLeechLists(cfg, &norm, rules); err != nil {
		return AntiLeechConfig{}, nil, err
	}
	return cloneAntiLeechConfig(norm), rules, nil
}

func normalizeAntiLeechScalars(cfg AntiLeechConfig) (AntiLeechConfig, error) {
	norm := cfg
	if norm.Mode == AntiLeechModeInvalid {
		norm.Mode = AntiLeechModeBan
	} else if !norm.Mode.IsValid() {
		return AntiLeechConfig{}, fmt.Errorf("%w: %w: invalid anti_leech mode %d", ErrInvalidConfig, ports.ErrInvalidArgument, norm.Mode)
	}

	var err error
	if norm.BanTTL, err = normalizeDurationField("ban_ttl", norm.BanTTL, defaultAntiLeechBanTTL, minAntiLeechBanTTL, maxAntiLeechBanTTL); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.StallUploadTimeout, err = normalizeDurationField("stall_upload_timeout", norm.StallUploadTimeout, defaultStallUploadTimeout, minStallUploadTimeout, maxStallUploadTimeout); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.StallUploadMinBytes, err = normalizeBytesField("stall_upload_min_bytes", norm.StallUploadMinBytes, defaultStallUploadMinBytes); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.MinTorrentSize, err = normalizeBytesField("min_torrent_size", norm.MinTorrentSize, defaultMinTorrentSize); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.MinUploadBytes, err = normalizeBytesField("min_upload_bytes", norm.MinUploadBytes, defaultMinUploadBytes); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.MaxUnreportedBytes, err = normalizeBytesField("max_unreported_bytes", norm.MaxUnreportedBytes, defaultMaxUnreportedBytes); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.MaxProgressDiff, err = normalizeFloatField("max_progress_diff", norm.MaxProgressDiff, defaultMaxProgressDiff, true, 0, 1); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.MaxRewindDiff, err = normalizeFloatField("max_rewind_diff", norm.MaxRewindDiff, defaultMaxRewindDiff, true, 0, 1); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.MaxUploadRatio, err = normalizeFloatField("max_upload_ratio", norm.MaxUploadRatio, defaultMaxUploadRatio, false, minMaxUploadRatio, maxMaxUploadRatio); err != nil {
		return AntiLeechConfig{}, err
	}
	if norm.RuleRefreshInterval, err = normalizeDurationField(
		"rule_refresh_interval",
		norm.RuleRefreshInterval,
		defaultAntiLeechRuleRefreshInterval,
		minAntiLeechRuleRefreshInterval,
		maxAntiLeechRuleRefreshInterval,
	); err != nil {
		return AntiLeechConfig{}, err
	}
	return norm, nil
}

func compileAntiLeechLists(src AntiLeechConfig, dst *AntiLeechConfig, rules *compiledAntiLeechRules) error {
	var err error
	if dst.AllowedCIDRs, rules.allowedCIDRs, err = compileCIDRList("allowed_cidrs", src.AllowedCIDRs); err != nil {
		return err
	}
	if dst.BlockedCIDRs, rules.blockedCIDRs, err = compileCIDRList("blocked_cidrs", src.BlockedCIDRs); err != nil {
		return err
	}
	if dst.AllowedPeerIDs, rules.allowedPeerIDs, err = compilePeerIDPatterns("allowed_peer_ids", src.AllowedPeerIDs); err != nil {
		return err
	}
	if dst.BlockedPeerIDs, rules.blockedPeerIDs, err = compilePeerIDPatterns("blocked_peer_ids", src.BlockedPeerIDs); err != nil {
		return err
	}
	if dst.AllowedClientNames, rules.allowedClientNames, err = compileClientNamePatterns("allowed_client_names", src.AllowedClientNames); err != nil {
		return err
	}
	if dst.BlockedClientNames, rules.blockedClientNames, err = compileClientNamePatterns("blocked_client_names", src.BlockedClientNames); err != nil {
		return err
	}
	if dst.RuleSubscribeURLs, err = validateHTTPSubscribeURLs("anti_leech.rule_subscribe_urls", src.RuleSubscribeURLs, maxAntiLeechRuleSubscribeURLs); err != nil {
		return err
	}
	return nil
}

func normalizeDurationField(field string, v, def, minV, maxV time.Duration) (time.Duration, error) {
	if v == 0 {
		return def, nil
	}
	if v < minV || v > maxV {
		return 0, fmt.Errorf("%w: %w: anti_leech.%s %s out of range [%s, %s]", ErrInvalidConfig, ports.ErrInvalidArgument, field, v, minV, maxV)
	}
	return v, nil
}

func normalizeBytesField(field string, v, def int64) (int64, error) {
	if v == 0 {
		return def, nil
	}
	if v < minAntiLeechBytes || v > maxAntiLeechBytes {
		return 0, fmt.Errorf("%w: %w: anti_leech.%s %d out of range [%d, %d]", ErrInvalidConfig, ports.ErrInvalidArgument, field, v, minAntiLeechBytes, maxAntiLeechBytes)
	}
	return v, nil
}

func normalizeFloatField(field string, v, def float64, minExclusive bool, minV, maxV float64) (float64, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%w: %w: anti_leech.%s must be finite", ErrInvalidConfig, ports.ErrInvalidArgument, field)
	}
	if v == 0 {
		return def, nil
	}
	belowMin := v < minV
	if minExclusive {
		belowMin = v <= minV
	}
	if belowMin || v > maxV {
		op := "["
		if minExclusive {
			op = "("
		}
		return 0, fmt.Errorf("%w: %w: anti_leech.%s %g out of range %s%g, %g]", ErrInvalidConfig, ports.ErrInvalidArgument, field, v, op, minV, maxV)
	}
	return v, nil
}

type BanReason string

const (
	BanReasonPeerID          BanReason = "peer_id"
	BanReasonClientName      BanReason = "client_name"
	BanReasonProgressRewind  BanReason = "progress_rewind"
	BanReasonProgressStall   BanReason = "progress_stall"
	BanReasonExcessiveUpload BanReason = "excessive_upload"
	BanReasonManual          BanReason = "manual"
)

type BanSource string

const (
	BanSourceAuto   BanSource = "auto"
	BanSourceManual BanSource = "manual"
)

type AntiLeechBanEntry struct {
	Prefix        string
	Source        BanSource
	Reason        BanReason
	Rule          string
	PeerID        string
	ClientName    string
	InfoHash      string
	UploadedBytes int64
	BannedAt      time.Time
	ExpiresAt     time.Time
}

type ManualBanRequest struct {
	Prefix string
	TTL    time.Duration
	Reason string
}

type AntiLeechRuleSubscriptionStatus struct {
	URL             string
	CIDRCount       int
	PeerIDCount     int
	ClientNameCount int
	LastAttemptAt   time.Time
	LastSuccessAt   time.Time
	LastError       string
	NotModified     bool
}

type AntiLeechRuleRefreshResult struct {
	SubscribedCIDRCount       int
	SubscribedPeerIDCount     int
	SubscribedClientNameCount int
	RuleSubscriptions         []AntiLeechRuleSubscriptionStatus
}

type AntiLeechBanSnapshot struct {
	Enabled                   bool
	Mode                      AntiLeechMode
	StaticBlockedCount        int
	SubscribedCIDRCount       int
	SubscribedPeerIDCount     int
	SubscribedClientNameCount int
	StallPausedCount          int
	Bans                      []AntiLeechBanEntry
	RuleSubscriptions         []AntiLeechRuleSubscriptionStatus
}

type AntiLeechMetrics struct {
	ActiveBans              int
	StaticBlockedCIDRs      int
	SubscribedCIDRs         int
	SubscribedPatterns      int
	TrackedPeers            int
	StallPausedTorrents     int
	BlockedConnectionsTotal uint64
	StallPausesTotal        uint64
	BansPeerID              uint64
	BansClientName          uint64
	BansProgressRewind      uint64
	BansProgressStall       uint64
	BansExcessiveUpload     uint64
	BansManual              uint64
	ObservedPeerID          uint64
	ObservedClientName      uint64
	ObservedProgressRewind  uint64
	ObservedProgressStall   uint64
	ObservedExcessiveUpload uint64
	ObservedStallPause      uint64
	PersistErrorsTotal      uint64
	RuleRefreshesOK         uint64
	RuleRefreshesError      uint64
}
