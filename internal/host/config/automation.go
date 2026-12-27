package config

import (
	"encoding/json/jsontext"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	DefaultAutomationEnabled         = false
	DefaultAutomationWatchEnabled    = false
	DefaultAutomationWatchPollIntvl  = 10 * time.Second
	DefaultAutomationWatchSettle     = 2 * time.Second
	DefaultAutomationWatchMaxFileSz  = 10 * miB
	DefaultAutomationRSSEnabled      = false
	DefaultAutomationRSSDefaultIntvl = 15 * time.Minute
	DefaultAutomationRSSMinIntvl     = 1 * time.Minute
	DefaultAutomationRSSFetchTimeout = 30 * time.Second
	DefaultAutomationRSSMaxFeedBytes = 4 * miB
	DefaultAutomationRSSMaxConc      = 3
	DefaultAutomationRSSMaxItems     = 200
	DefaultAutomationRSSRetention    = 90

	MinAutomationWatchPollIntvl  = 1 * time.Second
	MinAutomationWatchSettle     = 0 * time.Second
	MaxAutomationWatchMaxFileSz  = 32 * miB
	MinAutomationRSSDefaultIntvl = 1 * time.Minute
	MinAutomationRSSMinIntvl     = 30 * time.Second
	MinAutomationRSSFetchTimeout = 1 * time.Second
	MaxAutomationRSSMaxFeedBytes = 16 * miB
	MinAutomationRSSMaxConc      = 1
	MaxAutomationRSSMaxConc      = 16
	MinAutomationRSSMaxItems     = 1
	MaxAutomationRSSMaxItems     = 2000
	MinAutomationRSSRetention    = 1
	MaxAutomationRSSRetention    = 3650

	DefaultWatchDirOnSuccess = "rename"
	DefaultWatchDirOnError   = "rename"

	maxWatchDirIDBytes      = 64
	maxWatchDirPatternBytes = 32
	maxWatchDirPatterns     = 32
	maxWatchDirs            = 64
)

const (
	EnvAutomationEnabled                 = "KAKERA_AUTOMATION_ENABLED"
	EnvAutomationWatchEnabled            = "KAKERA_AUTOMATION_WATCH_ENABLED"
	EnvAutomationWatchPollInterval       = "KAKERA_AUTOMATION_WATCH_POLL_INTERVAL"
	EnvAutomationWatchSettleDelay        = "KAKERA_AUTOMATION_WATCH_SETTLE_DELAY"
	EnvAutomationWatchMaxFileSize        = "KAKERA_AUTOMATION_WATCH_MAX_FILE_SIZE"
	EnvAutomationRSSEnabled              = "KAKERA_AUTOMATION_RSS_ENABLED"
	EnvAutomationRSSDefaultInterval      = "KAKERA_AUTOMATION_RSS_DEFAULT_INTERVAL"
	EnvAutomationRSSMinInterval          = "KAKERA_AUTOMATION_RSS_MIN_INTERVAL"
	EnvAutomationRSSFetchTimeout         = "KAKERA_AUTOMATION_RSS_FETCH_TIMEOUT"
	EnvAutomationRSSMaxFeedBytes         = "KAKERA_AUTOMATION_RSS_MAX_FEED_BYTES"
	EnvAutomationRSSMaxConcurrentFetches = "KAKERA_AUTOMATION_RSS_MAX_CONCURRENT_FETCHES"
	EnvAutomationRSSMaxItemsPerFeed      = "KAKERA_AUTOMATION_RSS_MAX_ITEMS_PER_FEED"
	EnvAutomationRSSSeenRetentionDays    = "KAKERA_AUTOMATION_RSS_SEEN_RETENTION_DAYS"
)

type AutomationConfig struct {
	Enabled bool
	Watch   WatchConfig
	RSS     RSSConfig
}

type WatchConfig struct {
	Enabled      bool
	PollInterval algebraic.Duration
	SettleDelay  algebraic.Duration
	MaxFileSize  option.ByteSize
	Dirs         []WatchDirConfig
}

type WatchDirConfig struct {
	ID                   string
	Path                 string
	Enabled              bool
	Recursive            bool
	MapSubdirsToCategory bool
	AutoCreateCategory   bool
	Category             string
	Tags                 []string
	SaveDir              string
	Paused               bool
	OnSuccess            string
	OnError              string
	Patterns             []string
}

type RSSConfig struct {
	Enabled              bool
	DefaultInterval      algebraic.Duration
	MinInterval          algebraic.Duration
	FetchTimeout         algebraic.Duration
	MaxFeedBytes         option.ByteSize
	MaxConcurrentFetches int
	MaxItemsPerFeed      int
	SeenRetentionDays    int
}

func DefaultWatchDirPatterns() []string {
	return []string{".torrent", ".magnet", ".urls", ".txt"}
}

func defaultAutomationConfig() AutomationConfig {
	watchMaxFile, _ := option.NewByteSize(DefaultAutomationWatchMaxFileSz)
	rssMaxFeed, _ := option.NewByteSize(DefaultAutomationRSSMaxFeedBytes)
	return AutomationConfig{
		Enabled: DefaultAutomationEnabled,
		Watch: WatchConfig{
			Enabled:      DefaultAutomationWatchEnabled,
			PollInterval: algebraic.FromStdDuration(DefaultAutomationWatchPollIntvl),
			SettleDelay:  algebraic.FromStdDuration(DefaultAutomationWatchSettle),
			MaxFileSize:  watchMaxFile,
		},
		RSS: RSSConfig{
			Enabled:              DefaultAutomationRSSEnabled,
			DefaultInterval:      algebraic.FromStdDuration(DefaultAutomationRSSDefaultIntvl),
			MinInterval:          algebraic.FromStdDuration(DefaultAutomationRSSMinIntvl),
			FetchTimeout:         algebraic.FromStdDuration(DefaultAutomationRSSFetchTimeout),
			MaxFeedBytes:         rssMaxFeed,
			MaxConcurrentFetches: DefaultAutomationRSSMaxConc,
			MaxItemsPerFeed:      DefaultAutomationRSSMaxItems,
			SeenRetentionDays:    DefaultAutomationRSSRetention,
		},
	}
}

func ValidateWatchDirID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: id must not be empty", ErrInvalidConfig)
	}
	if len(id) > maxWatchDirIDBytes {
		return fmt.Errorf("%w: id exceeds %d bytes", ErrInvalidConfig, maxWatchDirIDBytes)
	}
	if id == "." || id == ".." {
		return fmt.Errorf("%w: id %q is reserved", ErrInvalidConfig, redact.Text(id))
	}
	for i := range len(id) {
		b := id[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != '.' && b != '_' && b != '-' {
			return fmt.Errorf("%w: id %q must contain only [a-zA-Z0-9._-]", ErrInvalidConfig, redact.Text(id))
		}
	}
	return nil
}

func ValidateWatchDirPattern(pat string) error {
	if pat == "" {
		return fmt.Errorf("%w: pattern must not be empty", ErrInvalidConfig)
	}
	if hasControlChars(pat) || strings.TrimSpace(pat) != pat {
		return fmt.Errorf("%w: pattern %q must not contain control characters or surrounding whitespace", ErrInvalidConfig, redact.Text(pat))
	}
	if len(pat) < 2 || len(pat) > maxWatchDirPatternBytes {
		return fmt.Errorf("%w: pattern %q length must be in [2, %d]", ErrInvalidConfig, redact.Text(pat), maxWatchDirPatternBytes)
	}
	if !strings.HasPrefix(pat, ".") || strings.HasPrefix(pat, "..") || strings.HasSuffix(pat, ".") {
		return fmt.Errorf("%w: pattern %q must be a valid file extension starting with '.'", ErrInvalidConfig, redact.Text(pat))
	}
	if strings.ContainsAny(pat, "/\\*? \t") {
		return fmt.Errorf("%w: pattern %q must not contain path separators, wildcards, or whitespace", ErrInvalidConfig, redact.Text(pat))
	}
	return nil
}

func normalizeWatchDirPathKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	replaced := strings.ReplaceAll(trimmed, "\\", "/")
	isUNC := strings.HasPrefix(replaced, "//")
	cleaned := path.Clean(replaced)
	if isUNC && strings.HasPrefix(cleaned, "/") && !strings.HasPrefix(cleaned, "//") {
		cleaned = "/" + cleaned
	}
	if len(cleaned) >= 2 && cleaned[1] == ':' && ((cleaned[0] >= 'A' && cleaned[0] <= 'Z') || (cleaned[0] >= 'a' && cleaned[0] <= 'z')) {
		return strings.ToLower(cleaned[:1]) + cleaned[1:]
	}
	return cleaned
}

func applyYAMLAutomation(dst *AutomationConfig, src *YAMLAutomationConfig) error {
	assignBoolPtr(&dst.Enabled, src.Enabled)
	if err := applyYAMLWatch(&dst.Watch, &src.Watch); err != nil {
		return err
	}
	return applyYAMLRSS(&dst.RSS, &src.RSS)
}

func applyYAMLWatch(dst *WatchConfig, src *YAMLWatchConfig) error {
	assignBoolPtr(&dst.Enabled, src.Enabled)
	if src.PollInterval != nil {
		dst.PollInterval = *src.PollInterval
	}
	if src.SettleDelay != nil {
		dst.SettleDelay = *src.SettleDelay
	}
	if src.MaxFileSize != "" {
		if hasControlChars(src.MaxFileSize) {
			return fmt.Errorf("%w: automation.watch.max_file_size must not contain control characters", ErrInvalidConfig)
		}
		sz, err := option.ParseByteSize(strings.TrimSpace(src.MaxFileSize))
		if err != nil {
			return fmt.Errorf("%w: automation.watch.max_file_size: %w", ErrInvalidConfig, err)
		}
		dst.MaxFileSize = sz
	}
	if len(src.Dirs) > 0 {
		dirs := make([]WatchDirConfig, 0, len(src.Dirs))
		for i := range src.Dirs {
			d, err := convertYAMLWatchDir(i, &src.Dirs[i])
			if err != nil {
				return err
			}
			dirs = append(dirs, d)
		}
		dst.Dirs = dirs
	}
	return nil
}

func applyYAMLRSS(dst *RSSConfig, src *YAMLRSSConfig) error {
	assignBoolPtr(&dst.Enabled, src.Enabled)
	if src.DefaultInterval != nil {
		dst.DefaultInterval = *src.DefaultInterval
	}
	if src.MinInterval != nil {
		dst.MinInterval = *src.MinInterval
	}
	if src.FetchTimeout != nil {
		dst.FetchTimeout = *src.FetchTimeout
	}
	if src.MaxFeedBytes != "" {
		if hasControlChars(src.MaxFeedBytes) {
			return fmt.Errorf("%w: automation.rss.max_feed_bytes must not contain control characters", ErrInvalidConfig)
		}
		sz, err := option.ParseByteSize(strings.TrimSpace(src.MaxFeedBytes))
		if err != nil {
			return fmt.Errorf("%w: automation.rss.max_feed_bytes: %w", ErrInvalidConfig, err)
		}
		dst.MaxFeedBytes = sz
	}
	if src.MaxConcurrentFetches != nil {
		dst.MaxConcurrentFetches = *src.MaxConcurrentFetches
	}
	if src.MaxItemsPerFeed != nil {
		dst.MaxItemsPerFeed = *src.MaxItemsPerFeed
	}
	if src.SeenRetentionDays != nil {
		dst.SeenRetentionDays = *src.SeenRetentionDays
	}
	return nil
}

func convertYAMLWatchDir(idx int, src *YAMLWatchDirConfig) (WatchDirConfig, error) {
	prefix := fmt.Sprintf("automation.watch.dirs[%d]", idx)
	if err := checkWatchDirControlChars(prefix, src); err != nil {
		return WatchDirConfig{}, err
	}
	idTrimmed := strings.TrimSpace(src.ID)
	if src.ID != "" && idTrimmed == "" {
		return WatchDirConfig{}, fmt.Errorf("%w: %s.id must not be whitespace-only", ErrInvalidConfig, prefix)
	}
	pathTrimmed := strings.TrimSpace(src.Path)
	if src.Path != "" && pathTrimmed == "" {
		return WatchDirConfig{}, fmt.Errorf("%w: %s.path must not be whitespace-only", ErrInvalidConfig, prefix)
	}
	saveDirTrimmed := strings.TrimSpace(src.SaveDir)
	if src.SaveDir != "" && saveDirTrimmed == "" {
		return WatchDirConfig{}, fmt.Errorf("%w: %s.save_dir must not be whitespace-only", ErrInvalidConfig, prefix)
	}
	enabled := true
	if src.Enabled != nil {
		enabled = *src.Enabled
	}
	onSuccess := DefaultWatchDirOnSuccess
	if src.OnSuccess != "" {
		onSuccess = strings.ToLower(strings.TrimSpace(src.OnSuccess))
	}
	onError := DefaultWatchDirOnError
	if src.OnError != "" {
		onError = strings.ToLower(strings.TrimSpace(src.OnError))
	}
	tags, err := convertWatchDirTags(prefix, src.Tags)
	if err != nil {
		return WatchDirConfig{}, err
	}
	patterns, err := convertWatchDirPatterns(prefix, src.Patterns)
	if err != nil {
		return WatchDirConfig{}, err
	}
	return WatchDirConfig{
		ID:                   idTrimmed,
		Path:                 pathTrimmed,
		Enabled:              enabled,
		Recursive:            src.Recursive,
		MapSubdirsToCategory: src.MapSubdirsToCategory,
		AutoCreateCategory:   src.AutoCreateCategory,
		Category:             src.Category,
		Tags:                 tags,
		SaveDir:              saveDirTrimmed,
		Paused:               src.Paused,
		OnSuccess:            onSuccess,
		OnError:              onError,
		Patterns:             patterns,
	}, nil
}

func checkWatchDirControlChars(prefix string, src *YAMLWatchDirConfig) error {
	for _, f := range []struct{ name, val string }{
		{"id", src.ID},
		{"path", src.Path},
		{"category", src.Category},
		{"save_dir", src.SaveDir},
		{"on_success", src.OnSuccess},
		{"on_error", src.OnError},
	} {
		if hasControlChars(f.val) {
			return fmt.Errorf("%w: %s.%s must not contain control characters", ErrInvalidConfig, prefix, f.name)
		}
	}
	return nil
}

func convertWatchDirTags(prefix string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	tags := make([]string, 0, len(raw))
	for i, t := range raw {
		if hasControlChars(t) {
			return nil, fmt.Errorf("%w: %s.tags[%d] must not contain control characters", ErrInvalidConfig, prefix, i)
		}
		parsed, err := task.ParseTagName(t)
		if err != nil {
			return nil, fmt.Errorf("%w: %s.tags[%d]: %w", ErrInvalidConfig, prefix, i, err)
		}
		s := parsed.String()
		if !slices.Contains(tags, s) {
			tags = append(tags, s)
		}
	}
	return tags, nil
}

func convertWatchDirPatterns(prefix string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return DefaultWatchDirPatterns(), nil
	}
	patterns := make([]string, 0, len(raw))
	for i, p := range raw {
		if hasControlChars(p) {
			return nil, fmt.Errorf("%w: %s.patterns[%d] must not contain control characters", ErrInvalidConfig, prefix, i)
		}
		if p == "" || strings.TrimSpace(p) != p {
			return nil, fmt.Errorf("%w: %s.patterns[%d] must not be empty or have surrounding whitespace", ErrInvalidConfig, prefix, i)
		}
		norm := strings.ToLower(p)
		if err := ValidateWatchDirPattern(norm); err != nil {
			return nil, fmt.Errorf("%s.patterns[%d]: %w", prefix, i, err)
		}
		if !slices.Contains(patterns, norm) {
			patterns = append(patterns, norm)
		}
	}
	return patterns, nil
}

func validateAutomationConfig(a *AutomationConfig) error {
	if err := validateWatchConfig(&a.Watch); err != nil {
		return err
	}
	return validateRSSConfig(&a.RSS)
}

func validateWatchConfig(w *WatchConfig) error {
	if w.PollInterval.Std() < MinAutomationWatchPollIntvl {
		return fmt.Errorf("%w: automation.watch.poll_interval %s must be >= %s", ErrInvalidConfig, w.PollInterval, MinAutomationWatchPollIntvl)
	}
	if w.SettleDelay.Std() < MinAutomationWatchSettle {
		return fmt.Errorf("%w: automation.watch.settle_delay %s must be >= %s", ErrInvalidConfig, w.SettleDelay, MinAutomationWatchSettle)
	}
	maxBytes := w.MaxFileSize.Bytes()
	if maxBytes <= 0 || maxBytes > MaxAutomationWatchMaxFileSz {
		return fmt.Errorf("%w: automation.watch.max_file_size %d out of range (0, %d]", ErrInvalidConfig, maxBytes, MaxAutomationWatchMaxFileSz)
	}
	if len(w.Dirs) > maxWatchDirs {
		return fmt.Errorf("%w: automation.watch.dirs exceeds maximum of %d entries", ErrInvalidConfig, maxWatchDirs)
	}
	seenIDs := make(map[string]struct{}, len(w.Dirs))
	seenPaths := make(map[string]struct{}, len(w.Dirs))
	for i := range w.Dirs {
		if err := validateWatchDirConfig(i, &w.Dirs[i], seenIDs, seenPaths); err != nil {
			return err
		}
	}
	return nil
}

func validateWatchDirConfig(idx int, d *WatchDirConfig, seenIDs, seenPaths map[string]struct{}) error {
	prefix := fmt.Sprintf("automation.watch.dirs[%d]", idx)
	if err := ValidateWatchDirID(d.ID); err != nil {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	if _, dup := seenIDs[d.ID]; dup {
		return fmt.Errorf("%w: %s.id %q duplicates an earlier watch directory", ErrInvalidConfig, prefix, redact.Text(d.ID))
	}
	seenIDs[d.ID] = struct{}{}

	if hasControlChars(d.Path) || strings.TrimSpace(d.Path) == "" {
		return fmt.Errorf("%w: %s.path must be non-empty without control characters", ErrInvalidConfig, prefix)
	}
	pathKey := normalizeWatchDirPathKey(d.Path)
	if _, dup := seenPaths[pathKey]; dup {
		return fmt.Errorf("%w: %s.path %q duplicates an earlier watch directory", ErrInvalidConfig, prefix, redact.Text(d.Path))
	}
	seenPaths[pathKey] = struct{}{}

	if d.SaveDir != "" && (hasControlChars(d.SaveDir) || strings.TrimSpace(d.SaveDir) == "") {
		return fmt.Errorf("%w: %s.save_dir must not be whitespace-only or contain control characters", ErrInvalidConfig, prefix)
	}
	if d.Category != "" {
		if _, err := task.ParseCategoryName(d.Category); err != nil {
			return fmt.Errorf("%w: %s.category: %w", ErrInvalidConfig, prefix, err)
		}
	}
	if len(d.Tags) > task.MaxTagsPerTask {
		return fmt.Errorf("%w: %s.tags exceeds maximum of %d tags", ErrInvalidConfig, prefix, task.MaxTagsPerTask)
	}
	for i, tag := range d.Tags {
		if _, err := task.ParseTagName(tag); err != nil {
			return fmt.Errorf("%w: %s.tags[%d]: %w", ErrInvalidConfig, prefix, i, err)
		}
	}
	switch d.OnSuccess {
	case "rename", "move", "delete", "keep":
	default:
		return fmt.Errorf("%w: %s.on_success %q must be rename, move, delete, or keep", ErrInvalidConfig, prefix, redact.Text(d.OnSuccess))
	}
	switch d.OnError {
	case "rename", "move", "keep":
	default:
		return fmt.Errorf("%w: %s.on_error %q must be rename, move, or keep", ErrInvalidConfig, prefix, redact.Text(d.OnError))
	}
	if len(d.Patterns) == 0 {
		return fmt.Errorf("%w: %s.patterns must contain at least one file extension", ErrInvalidConfig, prefix)
	}
	if len(d.Patterns) > maxWatchDirPatterns {
		return fmt.Errorf("%w: %s.patterns exceeds maximum of %d entries", ErrInvalidConfig, prefix, maxWatchDirPatterns)
	}
	for i, pat := range d.Patterns {
		if err := ValidateWatchDirPattern(pat); err != nil {
			return fmt.Errorf("%s.patterns[%d]: %w", prefix, i, err)
		}
	}
	return nil
}

func validateRSSConfig(r *RSSConfig) error {
	if r.MinInterval.Std() < MinAutomationRSSMinIntvl {
		return fmt.Errorf("%w: automation.rss.min_interval %s must be >= %s", ErrInvalidConfig, r.MinInterval, MinAutomationRSSMinIntvl)
	}
	if r.DefaultInterval.Std() < MinAutomationRSSDefaultIntvl {
		return fmt.Errorf("%w: automation.rss.default_interval %s must be >= %s", ErrInvalidConfig, r.DefaultInterval, MinAutomationRSSDefaultIntvl)
	}
	if r.DefaultInterval.Std() < r.MinInterval.Std() {
		return fmt.Errorf("%w: automation.rss.default_interval (%s) must be >= automation.rss.min_interval (%s)",
			ErrInvalidConfig, r.DefaultInterval, r.MinInterval)
	}
	if r.FetchTimeout.Std() < MinAutomationRSSFetchTimeout {
		return fmt.Errorf("%w: automation.rss.fetch_timeout %s must be >= %s", ErrInvalidConfig, r.FetchTimeout, MinAutomationRSSFetchTimeout)
	}
	maxBytes := r.MaxFeedBytes.Bytes()
	if maxBytes <= 0 || maxBytes > MaxAutomationRSSMaxFeedBytes {
		return fmt.Errorf("%w: automation.rss.max_feed_bytes %d out of range (0, %d]", ErrInvalidConfig, maxBytes, MaxAutomationRSSMaxFeedBytes)
	}
	if r.MaxConcurrentFetches < MinAutomationRSSMaxConc || r.MaxConcurrentFetches > MaxAutomationRSSMaxConc {
		return fmt.Errorf("%w: automation.rss.max_concurrent_fetches %d out of range [%d, %d]",
			ErrInvalidConfig, r.MaxConcurrentFetches, MinAutomationRSSMaxConc, MaxAutomationRSSMaxConc)
	}
	if r.MaxItemsPerFeed < MinAutomationRSSMaxItems || r.MaxItemsPerFeed > MaxAutomationRSSMaxItems {
		return fmt.Errorf("%w: automation.rss.max_items_per_feed %d out of range [%d, %d]",
			ErrInvalidConfig, r.MaxItemsPerFeed, MinAutomationRSSMaxItems, MaxAutomationRSSMaxItems)
	}
	if r.SeenRetentionDays < MinAutomationRSSRetention || r.SeenRetentionDays > MaxAutomationRSSRetention {
		return fmt.Errorf("%w: automation.rss.seen_retention_days %d out of range [%d, %d]",
			ErrInvalidConfig, r.SeenRetentionDays, MinAutomationRSSRetention, MaxAutomationRSSRetention)
	}
	return nil
}

func populateYAMLAutomation(b *yamlSparseBuilder, a *YAMLAutomationConfig) {
	addYAMLPtr(b, "automation.enabled", a.Enabled)

	addYAMLPtr(b, "automation.watch.enabled", a.Watch.Enabled)
	addYAMLPtr(b, "automation.watch.poll_interval", a.Watch.PollInterval)
	addYAMLPtr(b, "automation.watch.settle_delay", a.Watch.SettleDelay)
	b.addStr("automation.watch.max_file_size", a.Watch.MaxFileSize)
	addYAMLSlice(b, "automation.watch.dirs", a.Watch.Dirs)

	addYAMLPtr(b, "automation.rss.enabled", a.RSS.Enabled)
	addYAMLPtr(b, "automation.rss.default_interval", a.RSS.DefaultInterval)
	addYAMLPtr(b, "automation.rss.min_interval", a.RSS.MinInterval)
	addYAMLPtr(b, "automation.rss.fetch_timeout", a.RSS.FetchTimeout)
	b.addStr("automation.rss.max_feed_bytes", a.RSS.MaxFeedBytes)
	addYAMLPtr(b, "automation.rss.max_concurrent_fetches", a.RSS.MaxConcurrentFetches)
	addYAMLPtr(b, "automation.rss.max_items_per_feed", a.RSS.MaxItemsPerFeed)
	addYAMLPtr(b, "automation.rss.seen_retention_days", a.RSS.SeenRetentionDays)
}

func applyAutomationKey(dst *AutomationConfig, spec FieldSpec, raw jsontext.Value) error {
	switch {
	case spec.Key == "automation.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case strings.HasPrefix(spec.Key, "automation.watch."):
		return applyAutomationWatchKey(&dst.Watch, spec, raw)
	case strings.HasPrefix(spec.Key, "automation.rss."):
		return applyAutomationRSSKey(&dst.RSS, spec, raw)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyAutomationWatchKey(dst *WatchConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "automation.watch.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "automation.watch.poll_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.PollInterval)
	case "automation.watch.settle_delay":
		return decodeSparseJSON(raw, spec.Key, false, &dst.SettleDelay)
	case "automation.watch.max_file_size":
		return decodeAutomationByteSize(raw, spec.Key, &dst.MaxFileSize)
	case "automation.watch.dirs":
		return applyAutomationWatchDirsKey(dst, raw)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyAutomationWatchDirsKey(dst *WatchConfig, raw jsontext.Value) error {
	var rawDirs []YAMLWatchDirConfig
	if err := decodeSparseJSON(raw, "automation.watch.dirs", false, &rawDirs); err != nil {
		return err
	}
	if len(rawDirs) == 0 {
		dst.Dirs = nil
		return nil
	}
	dirs := make([]WatchDirConfig, 0, len(rawDirs))
	for i := range rawDirs {
		d, err := convertYAMLWatchDir(i, &rawDirs[i])
		if err != nil {
			return err
		}
		dirs = append(dirs, d)
	}
	dst.Dirs = dirs
	return nil
}

func applyAutomationRSSKey(dst *RSSConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "automation.rss.enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Enabled)
	case "automation.rss.default_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.DefaultInterval)
	case "automation.rss.min_interval":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MinInterval)
	case "automation.rss.fetch_timeout":
		return decodeSparseJSON(raw, spec.Key, false, &dst.FetchTimeout)
	case "automation.rss.max_feed_bytes":
		return decodeAutomationByteSize(raw, spec.Key, &dst.MaxFeedBytes)
	case "automation.rss.max_concurrent_fetches":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxConcurrentFetches)
	case "automation.rss.max_items_per_feed":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxItemsPerFeed)
	case "automation.rss.seen_retention_days":
		return decodeSparseJSON(raw, spec.Key, false, &dst.SeenRetentionDays)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func decodeAutomationByteSize(raw jsontext.Value, key string, dst *option.ByteSize) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if hasControlChars(s) {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	return decodeByteSize(raw, key, dst)
}

func lookupAutomationClean(env ports.EnvPort, key string) (string, bool, error) {
	v, ok := env.LookupEnv(key)
	if !ok {
		return "", false, nil
	}
	if hasControlChars(v) {
		return "", false, fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return "", false, nil
	}
	return trimmed, true, nil
}

type envTarget[T any] struct {
	key string
	dst *T
}

func applyAutomationParsedEnv[T any](env ports.EnvPort, targets []envTarget[T], parse func(string) (T, error)) error {
	for _, t := range targets {
		v, ok, err := lookupAutomationClean(env, t.key)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		parsed, parseErr := parse(v)
		if parseErr != nil {
			return envParseErr(t.key, v, parseErr)
		}
		*t.dst = parsed
	}
	return nil
}

func applyAutomationEnv(a *AutomationConfig, env ports.EnvPort) error {
	if err := applyAutomationParsedEnv(env, []envTarget[bool]{
		{EnvAutomationEnabled, &a.Enabled},
		{EnvAutomationWatchEnabled, &a.Watch.Enabled},
		{EnvAutomationRSSEnabled, &a.RSS.Enabled},
	}, strconv.ParseBool); err != nil {
		return err
	}
	if err := applyAutomationParsedEnv(env, []envTarget[algebraic.Duration]{
		{EnvAutomationWatchPollInterval, &a.Watch.PollInterval},
		{EnvAutomationWatchSettleDelay, &a.Watch.SettleDelay},
		{EnvAutomationRSSDefaultInterval, &a.RSS.DefaultInterval},
		{EnvAutomationRSSMinInterval, &a.RSS.MinInterval},
		{EnvAutomationRSSFetchTimeout, &a.RSS.FetchTimeout},
	}, algebraic.ParseDuration); err != nil {
		return err
	}
	if err := applyAutomationParsedEnv(env, []envTarget[option.ByteSize]{
		{EnvAutomationWatchMaxFileSize, &a.Watch.MaxFileSize},
		{EnvAutomationRSSMaxFeedBytes, &a.RSS.MaxFeedBytes},
	}, option.ParseByteSize); err != nil {
		return err
	}
	return applyAutomationParsedEnv(env, []envTarget[int]{
		{EnvAutomationRSSMaxConcurrentFetches, &a.RSS.MaxConcurrentFetches},
		{EnvAutomationRSSMaxItemsPerFeed, &a.RSS.MaxItemsPerFeed},
		{EnvAutomationRSSSeenRetentionDays, &a.RSS.SeenRetentionDays},
	}, strconv.Atoi)
}

type envKeyPair struct{ envKey, cfgKey string }

func parseAutomationEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if err := parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationEnabled, "automation.enabled"},
		{EnvAutomationWatchEnabled, "automation.watch.enabled"},
		{EnvAutomationRSSEnabled, "automation.rss.enabled"},
	}, func(v string) (any, error) { return strconv.ParseBool(v) }); err != nil {
		return err
	}
	if err := parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationWatchPollInterval, "automation.watch.poll_interval"},
		{EnvAutomationWatchSettleDelay, "automation.watch.settle_delay"},
		{EnvAutomationRSSDefaultInterval, "automation.rss.default_interval"},
		{EnvAutomationRSSMinInterval, "automation.rss.min_interval"},
		{EnvAutomationRSSFetchTimeout, "automation.rss.fetch_timeout"},
	}, func(v string) (any, error) {
		d, err := algebraic.ParseDuration(v)
		if err != nil {
			return nil, err
		}
		return d.String(), nil
	}); err != nil {
		return err
	}
	if err := parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationWatchMaxFileSize, "automation.watch.max_file_size"},
		{EnvAutomationRSSMaxFeedBytes, "automation.rss.max_feed_bytes"},
	}, func(v string) (any, error) {
		if _, err := option.ParseByteSize(v); err != nil {
			return nil, err
		}
		return v, nil
	}); err != nil {
		return err
	}
	return parseAutomationSparseValues(layer, env, []envKeyPair{
		{EnvAutomationRSSMaxConcurrentFetches, "automation.rss.max_concurrent_fetches"},
		{EnvAutomationRSSMaxItemsPerFeed, "automation.rss.max_items_per_feed"},
		{EnvAutomationRSSSeenRetentionDays, "automation.rss.seen_retention_days"},
	}, func(v string) (any, error) { return strconv.Atoi(v) })
}

func parseAutomationSparseValues(layer *SparseLayer, env ports.EnvPort, pairs []envKeyPair, parse func(string) (any, error)) error {
	for _, p := range pairs {
		v, ok, err := lookupAutomationClean(env, p.envKey)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		val, parseErr := parse(v)
		if parseErr != nil {
			return envParseErr(p.envKey, v, parseErr)
		}
		if err := setSparseJSON(layer, p.cfgKey, val); err != nil {
			return err
		}
	}
	return nil
}
