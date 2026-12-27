package api

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	maxRSSFeedHeaders         = 64
	maxRSSRuleRegexBytes      = 1024
	maxRSSRuleMatchFields     = 16
	maxTestRSSRuleSampleItems = 2000
)

func validateCreateRSSFeedRequest(req *CreateRSSFeedRequest) error {
	if err := validateRequiredTrimmedName(req.Name, "name"); err != nil {
		return err
	}
	if err := validateRSSFeedURL(req.URL); err != nil {
		return err
	}
	if err := validateRSSPollInterval(req.PollInterval); err != nil {
		return err
	}
	if hasASCIICtrl(req.Cookie) {
		return fmt.Errorf("%w: cookie contains control characters", ErrBadRequest)
	}
	if err := validateRSSFeedHeaders(req.Headers); err != nil {
		return err
	}
	if hasASCIICtrl(req.UserAgent) {
		return fmt.Errorf("%w: user_agent contains control characters", ErrBadRequest)
	}
	if err := validateOptionalCategoryName(req.DefaultCategory, "default_category"); err != nil {
		return err
	}
	return validateTagNameSlice(req.DefaultTags, "default_tags")
}

func validatePatchRSSFeedRequest(req *PatchRSSFeedRequest) error {
	if !hasPatchRSSFeedField(req) {
		return fmt.Errorf("%w: at least one patch field must be provided", ErrBadRequest)
	}
	if req.ClearCookie && req.Cookie != nil {
		return fmt.Errorf("%w: cookie and clear_cookie are mutually exclusive", ErrBadRequest)
	}
	if req.ClearHeaders && req.Headers != nil {
		return fmt.Errorf("%w: headers and clear_headers are mutually exclusive", ErrBadRequest)
	}
	if err := validatePatchRSSFeedIdentityAndPoll(req); err != nil {
		return err
	}
	if err := validatePatchRSSFeedSecretsAndHeaders(req); err != nil {
		return err
	}
	if req.DefaultCategory != nil {
		if err := validateOptionalCategoryName(*req.DefaultCategory, "default_category"); err != nil {
			return err
		}
	}
	if req.DefaultTags != nil {
		return validateTagNameSlice(*req.DefaultTags, "default_tags")
	}
	return nil
}

func validatePatchRSSFeedIdentityAndPoll(req *PatchRSSFeedRequest) error {
	if req.Name != nil {
		if err := validateRequiredTrimmedName(*req.Name, "name"); err != nil {
			return err
		}
	}
	if req.URL != nil {
		if err := validateRSSFeedURL(*req.URL); err != nil {
			return err
		}
	}
	if req.PollInterval != nil {
		if err := validateRSSPollInterval(*req.PollInterval); err != nil {
			return err
		}
	}
	return nil
}

func validatePatchRSSFeedSecretsAndHeaders(req *PatchRSSFeedRequest) error {
	if req.Cookie != nil {
		if strings.TrimSpace(*req.Cookie) == "" {
			return fmt.Errorf("%w: cookie must not be empty; use clear_cookie to clear", ErrBadRequest)
		}
		if hasASCIICtrl(*req.Cookie) {
			return fmt.Errorf("%w: cookie contains control characters", ErrBadRequest)
		}
	}
	if req.Headers != nil {
		if err := validateRSSFeedHeaders(*req.Headers); err != nil {
			return err
		}
	}
	if req.UserAgent != nil && hasASCIICtrl(*req.UserAgent) {
		return fmt.Errorf("%w: user_agent contains control characters", ErrBadRequest)
	}
	return nil
}

func hasPatchRSSFeedField(req *PatchRSSFeedRequest) bool {
	return req.Name != nil || req.URL != nil || req.Enabled != nil || req.PollInterval != nil ||
		req.Cookie != nil || req.ClearCookie || req.Headers != nil || req.ClearHeaders ||
		req.UserAgent != nil || req.Backfill != nil || req.DefaultCategory != nil || req.DefaultTags != nil
}

func validateCreateRSSRuleRequest(req *CreateRSSRuleRequest, requireName bool) error {
	if requireName || req.Name != "" {
		if err := validateRequiredTrimmedName(req.Name, "name"); err != nil {
			return err
		}
	}
	if err := validateAutomationIdentSlice(req.FeedIDs, "feed_ids"); err != nil {
		return err
	}
	if err := validateRSSRuleRegex("include_regex", req.IncludeRegex); err != nil {
		return err
	}
	if err := validateRSSRuleRegex("exclude_regex", req.ExcludeRegex); err != nil {
		return err
	}
	if err := validateRSSRuleMatchFields(req.MatchFields); err != nil {
		return err
	}
	if err := validateRSSRuleSizeBounds(req.MinSizeBytes, req.MaxSizeBytes); err != nil {
		return err
	}
	if strings.IndexByte(req.EpisodeFilter, 0) >= 0 {
		return fmt.Errorf("%w: episode_filter contains NUL byte", ErrBadRequest)
	}
	if err := validateOptionalCategoryName(req.Category, "category"); err != nil {
		return err
	}
	if err := validateTagNameSlice(req.Tags, "tags"); err != nil {
		return err
	}
	if hasASCIICtrl(req.SaveDir) {
		return fmt.Errorf("%w: save_dir contains control characters", ErrBadRequest)
	}
	if req.MaxDownloadsPerPoll < 0 {
		return fmt.Errorf("%w: max_downloads_per_poll must be non-negative", ErrBadRequest)
	}
	return nil
}

func validatePatchRSSRuleRequest(req *PatchRSSRuleRequest) error {
	if !hasPatchRSSRuleField(req) {
		return fmt.Errorf("%w: at least one patch field must be provided", ErrBadRequest)
	}
	if req.Name != nil {
		if err := validateRequiredTrimmedName(*req.Name, "name"); err != nil {
			return err
		}
	}
	if req.FeedIDs != nil {
		if err := validateAutomationIdentSlice(*req.FeedIDs, "feed_ids"); err != nil {
			return err
		}
	}
	if req.IncludeRegex != nil {
		if err := validateRSSRuleRegex("include_regex", *req.IncludeRegex); err != nil {
			return err
		}
	}
	if req.ExcludeRegex != nil {
		if err := validateRSSRuleRegex("exclude_regex", *req.ExcludeRegex); err != nil {
			return err
		}
	}
	if req.MatchFields != nil {
		if err := validateRSSRuleMatchFields(*req.MatchFields); err != nil {
			return err
		}
	}
	if err := validatePatchRSSRuleSizeAndLimits(req); err != nil {
		return err
	}
	return validatePatchRSSRuleTargetFields(req)
}

func validatePatchRSSRuleSizeAndLimits(req *PatchRSSRuleRequest) error {
	if req.MinSizeBytes != nil && *req.MinSizeBytes < 0 {
		return fmt.Errorf("%w: min_size_bytes must be non-negative", ErrBadRequest)
	}
	if req.MaxSizeBytes != nil && *req.MaxSizeBytes < 0 {
		return fmt.Errorf("%w: max_size_bytes must be non-negative", ErrBadRequest)
	}
	if req.MinSizeBytes != nil && req.MaxSizeBytes != nil && *req.MaxSizeBytes > 0 && *req.MinSizeBytes > *req.MaxSizeBytes {
		return fmt.Errorf("%w: min_size_bytes must not exceed max_size_bytes", ErrBadRequest)
	}
	if req.MaxDownloadsPerPoll != nil && *req.MaxDownloadsPerPoll < 0 {
		return fmt.Errorf("%w: max_downloads_per_poll must be non-negative", ErrBadRequest)
	}
	return nil
}

func validatePatchRSSRuleTargetFields(req *PatchRSSRuleRequest) error {
	if req.EpisodeFilter != nil && strings.IndexByte(*req.EpisodeFilter, 0) >= 0 {
		return fmt.Errorf("%w: episode_filter contains NUL byte", ErrBadRequest)
	}
	if req.Category != nil {
		if err := validateOptionalCategoryName(*req.Category, "category"); err != nil {
			return err
		}
	}
	if req.Tags != nil {
		if err := validateTagNameSlice(*req.Tags, "tags"); err != nil {
			return err
		}
	}
	if req.SaveDir != nil && hasASCIICtrl(*req.SaveDir) {
		return fmt.Errorf("%w: save_dir contains control characters", ErrBadRequest)
	}
	return nil
}

func hasPatchRSSRuleField(req *PatchRSSRuleRequest) bool {
	return req.Name != nil || req.Enabled != nil || req.Priority != nil || req.FeedIDs != nil ||
		req.IncludeRegex != nil || req.ExcludeRegex != nil || req.CaseSensitive != nil ||
		req.MatchFields != nil || req.MinSizeBytes != nil || req.MaxSizeBytes != nil ||
		req.EpisodeFilter != nil || req.SmartEpisode != nil || req.Category != nil ||
		req.AutoCreateCategory != nil || req.Tags != nil || req.SaveDir != nil ||
		req.Paused != nil || req.StopOnMatch != nil || req.MaxDownloadsPerPoll != nil
}

func validateTestRSSRuleRequest(req *TestRSSRuleRequest) error {
	hasRuleID := req.RuleID != ""
	hasDraft := req.Rule != nil
	if hasRuleID == hasDraft {
		return fmt.Errorf("%w: provide exactly one of rule_id or rule", ErrBadRequest)
	}
	if hasRuleID {
		if err := validateAutomationIdent(req.RuleID, "rule_id"); err != nil {
			return err
		}
	} else if err := validateCreateRSSRuleRequest(req.Rule, false); err != nil {
		return err
	}

	hasFeedID := req.FeedID != ""
	hasSamples := len(req.SampleItems) > 0
	if hasFeedID == hasSamples {
		return fmt.Errorf("%w: provide exactly one of feed_id or non-empty sample_items", ErrBadRequest)
	}
	if hasFeedID {
		return validateAutomationIdent(req.FeedID, "feed_id")
	}
	return validateTestRSSRuleSampleItems(req.SampleItems)
}

func validateTestRSSRuleSampleItems(items []TestRSSRuleSampleItem) error {
	if len(items) > maxTestRSSRuleSampleItems {
		return fmt.Errorf("%w: sample_items exceeds maximum of %d", ErrBadRequest, maxTestRSSRuleSampleItems)
	}
	for i, item := range items {
		if strings.IndexByte(item.Title, 0) >= 0 || strings.IndexByte(item.Description, 0) >= 0 {
			return fmt.Errorf("%w: sample_items[%d] contains NUL byte", ErrBadRequest, i)
		}
		if hasASCIICtrl(item.GUID) || hasASCIICtrl(item.Link) || hasASCIICtrl(item.DownloadURL) ||
			hasASCIICtrl(item.InfoHash) || hasASCIICtrl(item.PublishedAt) {
			return fmt.Errorf("%w: sample_items[%d] contains control characters", ErrBadRequest, i)
		}
		for j, cat := range item.Categories {
			if hasASCIICtrl(cat) {
				return fmt.Errorf("%w: sample_items[%d].categories[%d] contains control characters", ErrBadRequest, i, j)
			}
		}
		if item.SizeBytes < 0 {
			return fmt.Errorf("%w: sample_items[%d].size_bytes must be non-negative", ErrBadRequest, i)
		}
	}
	return nil
}

func validateRSSFeedURL(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasASCIICtrl(raw) {
		return fmt.Errorf("%w: feed url must be non-empty, trimmed, and free of control characters", ErrBadRequest)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid feed url", ErrBadRequest)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: feed url scheme must be http or https", ErrBadRequest)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: feed url must include a host", ErrBadRequest)
	}
	return nil
}

func validateRSSPollInterval(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.TrimSpace(raw) != raw || hasASCIICtrl(raw) {
		return fmt.Errorf("%w: invalid poll_interval duration", ErrBadRequest)
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid poll_interval duration", ErrBadRequest)
	}
	if d < 0 {
		return fmt.Errorf("%w: poll_interval must be non-negative", ErrBadRequest)
	}
	return nil
}

func validateRSSFeedHeaders(headers map[string]string) error {
	if len(headers) > maxRSSFeedHeaders {
		return fmt.Errorf("%w: headers exceeds maximum of %d entries", ErrBadRequest, maxRSSFeedHeaders)
	}
	for k, v := range headers {
		if !isValidHTTPHeaderName(k) {
			return fmt.Errorf("%w: invalid header name", ErrBadRequest)
		}
		if hasASCIICtrl(v) {
			return fmt.Errorf("%w: header value contains control characters", ErrBadRequest)
		}
	}
	return nil
}

func isValidHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		b := name[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
			continue
		}
		switch b {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validateRSSRuleRegex(field, raw string) error {
	if raw == "" {
		return nil
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return fmt.Errorf("%w: %s contains NUL byte", ErrBadRequest, field)
	}
	if len(raw) > maxRSSRuleRegexBytes {
		return fmt.Errorf("%w: %s exceeds maximum length of %d bytes", ErrBadRequest, field, maxRSSRuleRegexBytes)
	}
	if _, err := regexp.Compile(raw); err != nil {
		return fmt.Errorf("%w: invalid %s: %s", ErrBadRequest, field, redact.Text(err.Error()))
	}
	return nil
}

func validateRSSRuleMatchFields(fields []string) error {
	if len(fields) > maxRSSRuleMatchFields {
		return fmt.Errorf("%w: match_fields exceeds maximum of %d entries", ErrBadRequest, maxRSSRuleMatchFields)
	}
	for i, f := range fields {
		if f == "" || strings.TrimSpace(f) != f || hasASCIICtrl(f) {
			return fmt.Errorf("%w: match_fields[%d] must be non-empty, trimmed, and free of control characters", ErrBadRequest, i)
		}
	}
	return nil
}

func validateRSSRuleSizeBounds(minBytes, maxBytes int64) error {
	if minBytes < 0 || maxBytes < 0 {
		return fmt.Errorf("%w: size bounds must be non-negative", ErrBadRequest)
	}
	if maxBytes > 0 && minBytes > maxBytes {
		return fmt.Errorf("%w: min_size_bytes must not exceed max_size_bytes", ErrBadRequest)
	}
	return nil
}
