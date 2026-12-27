package automation

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

// CompiledRSSRule holds validated, precompiled RE2 matchers and filters for an RSSRule.
type CompiledRSSRule struct {
	Rule        RSSRule
	feedSet     map[string]struct{}
	includeRe   *regexp.Regexp
	excludeRe   *regexp.Regexp
	matchFields []RSSMatchField
	epFilter    EpisodeFilter
	category    algebraic.Option[task.CategoryName]
	tags        []task.TagName
}

// RSSEvalOptions customizes how EvaluateFeedItems evaluates rules for live polls vs dry-run preview.
type RSSEvalOptions struct {
	IncludeDisabled bool
	IgnoreFeedScope bool
	// CheckHashDuplicate reports whether the item matches an already-downloaded link_hash or info_hash.
	CheckHashDuplicate func(item RSSFeedItem) (bool, error)
	// CheckItemSeen reports whether (feedID, itemKey) was previously seen (e.g. seeded or filtered).
	CheckItemSeen func(item RSSFeedItem) (bool, error)
	// CheckEpisodeDup reports whether (rule, ep) already exists in persisted smart-episode history.
	CheckEpisodeDup func(rule *CompiledRSSRule, ep ParsedEpisode) (bool, error)
}

// RSSEvalDecision is the pure evaluation outcome for one RSSFeedItem.
type RSSEvalDecision struct {
	Item          RSSFeedItem
	Episode       ParsedEpisode
	Matched       bool
	MatchedRule   *CompiledRSSRule
	Reason        string
	DedupStatus   string
	QuotaExceeded bool
	Category      string
	Tags          []string
}

type rssEvalState struct {
	ordered       []*CompiledRSSRule
	quotaUsed     map[string]int
	batchEpisodes map[string]map[string]struct{}
	batchInfoHash map[string]struct{}
	batchLinkHash map[string]struct{}
}

func newRSSEvalState(rules []*CompiledRSSRule) *rssEvalState {
	ordered := slices.Clone(rules)
	SortCompiledRSSRules(ordered)
	return &rssEvalState{
		ordered:       ordered,
		quotaUsed:     make(map[string]int, len(ordered)),
		batchEpisodes: make(map[string]map[string]struct{}),
		batchInfoHash: make(map[string]struct{}),
		batchLinkHash: make(map[string]struct{}),
	}
}

func (s *rssEvalState) hasBatchHash(infoHash, linkHash string) bool {
	if infoHash != "" {
		if _, ok := s.batchInfoHash[infoHash]; ok {
			return true
		}
	}
	if linkHash != "" {
		if _, ok := s.batchLinkHash[linkHash]; ok {
			return true
		}
	}
	return false
}

func (s *rssEvalState) recordBatchHashes(infoHash, linkHash string) {
	if infoHash != "" {
		s.batchInfoHash[infoHash] = struct{}{}
	}
	if linkHash != "" {
		s.batchLinkHash[linkHash] = struct{}{}
	}
}

func (s *rssEvalState) commitEnqueued(rule *CompiledRSSRule, ep ParsedEpisode, infoHash, linkHash string) {
	s.recordBatchHashes(infoHash, linkHash)
	if rule == nil {
		return
	}
	s.quotaUsed[rule.Rule.ID]++
	recordBatchRuleEpisodes(rule, ep, s.batchEpisodes)
}

// CompileRSSRule validates and compiles rule into a ready-to-evaluate CompiledRSSRule.
func CompileRSSRule(rule RSSRule) (*CompiledRSSRule, error) {
	includeRe, err := compileRSSRegex("include_regex", rule.IncludeRegex, rule.CaseSensitive)
	if err != nil {
		return nil, err
	}
	excludeRe, err := compileRSSRegex("exclude_regex", rule.ExcludeRegex, rule.CaseSensitive)
	if err != nil {
		return nil, err
	}
	fields, err := normalizeRSSMatchFields(rule.MatchFields)
	if err != nil {
		return nil, err
	}
	if err := validateRSSSizeBounds(rule.MinSizeBytes, rule.MaxSizeBytes); err != nil {
		return nil, err
	}
	if rule.MaxDownloadsPerPoll < 0 {
		return nil, fmt.Errorf("%w: max_downloads_per_poll must be non-negative", ErrInvalidArgument)
	}
	epFilter, err := ParseEpisodeFilter(rule.EpisodeFilter)
	if err != nil {
		return nil, err
	}
	catOpt, err := parseOptionalRSSCategory(rule.Category)
	if err != nil {
		return nil, err
	}
	tags, tagStrings, err := normalizeRSSTags(rule.Tags)
	if err != nil {
		return nil, err
	}
	feedIDs := dedupeStringsPreserveOrder(rule.FeedIDs)
	feedSet := make(map[string]struct{}, len(feedIDs))
	for _, id := range feedIDs {
		feedSet[id] = struct{}{}
	}
	ruleCopy := rule
	ruleCopy.FeedIDs = feedIDs
	ruleCopy.MatchFields = fields
	ruleCopy.Tags = tagStrings
	return &CompiledRSSRule{
		Rule:        ruleCopy,
		feedSet:     feedSet,
		includeRe:   includeRe,
		excludeRe:   excludeRe,
		matchFields: fields,
		epFilter:    epFilter,
		category:    catOpt,
		tags:        tags,
	}, nil
}

// SortCompiledRSSRules sorts rules in canonical evaluation order: (priority ASC, id ASC).
func SortCompiledRSSRules(rules []*CompiledRSSRule) {
	slices.SortFunc(rules, func(a, b *CompiledRSSRule) int {
		if c := cmp.Compare(a.Rule.Priority, b.Rule.Priority); c != 0 {
			return c
		}
		return cmp.Compare(a.Rule.ID, b.Rule.ID)
	})
}

// EvaluateFeedItems evaluates items against compiled rules in priority order.
// Dry-Run preview calls EvaluateFeedItems directly, while live polling uses the same underlying
// rssEvalState.evaluateItem engine and commits quota/episode state upon confirmed enqueue.
func EvaluateFeedItems(
	rules []*CompiledRSSRule,
	items []RSSFeedItem,
	feedID string,
	defaultCategory string,
	defaultTags []string,
	opts RSSEvalOptions,
) ([]RSSEvalDecision, error) {
	state := newRSSEvalState(rules)
	decisions := make([]RSSEvalDecision, 0, len(items))
	for _, item := range items {
		dec, err := state.evaluateItem(item, feedID, defaultCategory, defaultTags, opts)
		if err != nil {
			return nil, err
		}
		if dec.Matched {
			state.commitEnqueued(dec.MatchedRule, dec.Episode, item.InfoHash.String(), item.LinkHash)
		}
		decisions = append(decisions, dec)
	}
	return decisions, nil
}

func (s *rssEvalState) evaluateItem(
	item RSSFeedItem,
	feedID string,
	defaultCategory string,
	defaultTags []string,
	opts RSSEvalOptions,
) (RSSEvalDecision, error) {
	ep := ParseEpisode(item.Title)
	dec := RSSEvalDecision{Item: item, Episode: ep}
	if s.hasBatchHash(item.InfoHash.String(), item.LinkHash) {
		dec.DedupStatus = RSSItemStatusDuplicate.String()
		dec.Reason = RSSItemStatusDuplicate.String()
		return dec, nil
	}
	if opts.CheckHashDuplicate != nil {
		dup, err := opts.CheckHashDuplicate(item)
		if err != nil {
			return RSSEvalDecision{}, err
		}
		if dup {
			dec.DedupStatus = RSSItemStatusDuplicate.String()
			dec.Reason = RSSItemStatusDuplicate.String()
			return dec, nil
		}
	}
	var seenOnFeed bool
	if opts.CheckItemSeen != nil {
		seen, err := opts.CheckItemSeen(item)
		if err != nil {
			return RSSEvalDecision{}, err
		}
		seenOnFeed = seen
	}
	dec, err := s.matchItemAgainstRules(item, ep, feedID, defaultCategory, defaultTags, opts)
	if err != nil {
		return RSSEvalDecision{}, err
	}
	if seenOnFeed && dec.DedupStatus == "" {
		dec.DedupStatus = "seen"
	}
	return dec, nil
}

func (s *rssEvalState) matchItemAgainstRules(
	item RSSFeedItem,
	ep ParsedEpisode,
	feedID string,
	defaultCategory string,
	defaultTags []string,
	opts RSSEvalOptions,
) (RSSEvalDecision, error) {
	dec := RSSEvalDecision{Item: item, Episode: ep, Reason: "no_rule_matched"}
	var lastNonMatchReason string
	for _, rule := range s.ordered {
		if !opts.IncludeDisabled && !rule.Rule.Enabled {
			continue
		}
		matched, reason := matchSingleCompiledRule(rule, item, ep, feedID, opts.IgnoreFeedScope)
		if !matched {
			lastNonMatchReason = reason
			continue
		}
		cat, tags := resolveRSSCategoryAndTags(rule.Rule.Category, rule.Rule.Tags, defaultCategory, defaultTags)
		if epDup, err := isRuleEpisodeDuplicate(rule, ep, opts.CheckEpisodeDup, s.batchEpisodes); err != nil {
			return RSSEvalDecision{}, err
		} else if epDup {
			dec.MatchedRule = rule
			dec.Category = cat
			dec.Tags = tags
			dec.DedupStatus = RSSItemStatusEpisodeDup.String()
			dec.Reason = RSSItemStatusEpisodeDup.String()
			if rule.Rule.StopOnMatch {
				return dec, nil
			}
			continue
		}
		if rule.Rule.MaxDownloadsPerPoll > 0 && s.quotaUsed[rule.Rule.ID] >= rule.Rule.MaxDownloadsPerPoll {
			dec.MatchedRule = rule
			dec.Category = cat
			dec.Tags = tags
			dec.QuotaExceeded = true
			dec.Reason = "quota_exceeded"
			if rule.Rule.StopOnMatch {
				return dec, nil
			}
			continue
		}
		dec.Matched = true
		dec.MatchedRule = rule
		dec.Reason = "matched"
		dec.DedupStatus = ""
		dec.QuotaExceeded = false
		dec.Category = cat
		dec.Tags = tags
		return dec, nil
	}
	if dec.MatchedRule == nil && lastNonMatchReason != "" {
		dec.Reason = lastNonMatchReason
	}
	return dec, nil
}

func matchSingleCompiledRule(
	rule *CompiledRSSRule,
	item RSSFeedItem,
	ep ParsedEpisode,
	feedID string,
	ignoreFeedScope bool,
) (bool, string) {
	if !ignoreFeedScope && len(rule.feedSet) > 0 {
		if _, ok := rule.feedSet[feedID]; !ok {
			return false, "feed_mismatch"
		}
	}
	texts := extractRSSMatchFieldTexts(item, rule.matchFields)
	if rule.includeRe != nil && !anyTextMatchesRegex(texts, rule.includeRe) {
		return false, "include_mismatch"
	}
	if rule.excludeRe != nil && anyTextMatchesRegex(texts, rule.excludeRe) {
		return false, "excluded"
	}
	if rule.Rule.MinSizeBytes > 0 && item.SizeBytes < rule.Rule.MinSizeBytes {
		return false, "size_below_min"
	}
	if rule.Rule.MaxSizeBytes > 0 && item.SizeBytes > rule.Rule.MaxSizeBytes {
		return false, "size_above_max"
	}
	if rule.epFilter.IsActive() && !rule.epFilter.Match(ep) {
		return false, "episode_mismatch"
	}
	return true, "matched"
}

func extractRSSMatchFieldTexts(item RSSFeedItem, fields []RSSMatchField) []string {
	texts := make([]string, 0, len(fields))
	for _, f := range fields {
		switch f {
		case RSSMatchFieldTitle:
			texts = append(texts, item.Title)
		case RSSMatchFieldDescription:
			texts = append(texts, item.Description)
		case RSSMatchFieldCategory:
			texts = append(texts, strings.Join(item.Categories, " "))
		case RSSMatchFieldLink:
			link := item.Link
			if link == "" {
				link = item.DownloadURL
			}
			texts = append(texts, link)
		case RSSMatchFieldInvalid:
		default:
		}
	}
	return texts
}

func anyTextMatchesRegex(texts []string, re *regexp.Regexp) bool {
	for _, t := range texts {
		if re.MatchString(t) {
			return true
		}
	}
	return false
}

func isRuleEpisodeDuplicate(
	rule *CompiledRSSRule,
	ep ParsedEpisode,
	checker func(*CompiledRSSRule, ParsedEpisode) (bool, error),
	batchEpisodes map[string]map[string]struct{},
) (bool, error) {
	if !rule.Rule.SmartEpisode || !ep.HasEpisode() {
		return false, nil
	}
	if seen := batchEpisodes[rule.Rule.ID]; seen != nil {
		for _, k := range ep.Keys {
			if _, ok := seen[k]; ok {
				return true, nil
			}
		}
	}
	if checker != nil {
		return checker(rule, ep)
	}
	return false, nil
}

func recordBatchRuleEpisodes(rule *CompiledRSSRule, ep ParsedEpisode, batchEpisodes map[string]map[string]struct{}) {
	if !rule.Rule.SmartEpisode || !ep.HasEpisode() {
		return
	}
	seen := batchEpisodes[rule.Rule.ID]
	if seen == nil {
		seen = make(map[string]struct{}, len(ep.Keys))
		batchEpisodes[rule.Rule.ID] = seen
	}
	for _, k := range ep.Keys {
		seen[k] = struct{}{}
	}
}

func resolveRSSCategoryAndTags(ruleCategory string, ruleTags []string, defaultCategory string, defaultTags []string) (string, []string) {
	category := ruleCategory
	if category == "" {
		category = defaultCategory
	}
	seen := make(map[string]struct{}, min(len(ruleTags)+len(defaultTags), task.MaxTagsPerTask))
	merged := make([]task.TagName, 0, min(len(ruleTags)+len(defaultTags), task.MaxTagsPerTask))
	appendCapped := func(src []string) {
		for _, raw := range src {
			if len(merged) >= task.MaxTagsPerTask {
				return
			}
			tg, err := task.ParseTagName(raw)
			if err != nil {
				continue
			}
			key := tg.String()
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, tg)
		}
	}
	appendCapped(ruleTags)
	appendCapped(defaultTags)
	norm, err := task.NormalizeTagNames(merged)
	if err != nil || len(norm) == 0 {
		return category, nil
	}
	out := make([]string, len(norm))
	for i, tg := range norm {
		out[i] = tg.String()
	}
	return category, out
}

func compileRSSRegex(field, raw string, caseSensitive bool) (*regexp.Regexp, error) {
	if raw == "" {
		return nil, nil
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return nil, fmt.Errorf("%w: %s contains NUL byte", ErrInvalidArgument, field)
	}
	if len(raw) > MaxRSSRuleRegexBytes {
		return nil, fmt.Errorf("%w: %s exceeds maximum length of %d bytes", ErrInvalidArgument, field, MaxRSSRuleRegexBytes)
	}
	pattern := raw
	if !caseSensitive {
		pattern = "(?i)(?:" + raw + ")"
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid %s: %s", ErrInvalidArgument, field, redact.Error(err))
	}
	return compiled, nil
}

func normalizeRSSMatchFields(fields []RSSMatchField) ([]RSSMatchField, error) {
	if len(fields) == 0 {
		return DefaultRSSMatchFields(), nil
	}
	if len(fields) > MaxRSSRuleMatchFields {
		return nil, fmt.Errorf("%w: match_fields exceeds maximum of %d entries", ErrInvalidArgument, MaxRSSRuleMatchFields)
	}
	seen := make(map[RSSMatchField]struct{}, len(fields))
	out := make([]RSSMatchField, 0, len(fields))
	for i, f := range fields {
		if !f.IsValid() {
			return nil, fmt.Errorf("%w: match_fields[%d] is invalid", ErrInvalidArgument, i)
		}
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out, nil
}

func validateRSSSizeBounds(minBytes, maxBytes int64) error {
	if minBytes < 0 || maxBytes < 0 {
		return fmt.Errorf("%w: size bounds must be non-negative", ErrInvalidArgument)
	}
	if maxBytes > 0 && minBytes > maxBytes {
		return fmt.Errorf("%w: min_size_bytes must not exceed max_size_bytes", ErrInvalidArgument)
	}
	return nil
}

func parseOptionalRSSCategory(raw string) (algebraic.Option[task.CategoryName], error) {
	if raw == "" {
		return algebraic.None[task.CategoryName](), nil
	}
	cat, err := task.ParseCategoryName(raw)
	if err != nil {
		return algebraic.None[task.CategoryName](), fmt.Errorf("%w: invalid category: %s", ErrInvalidArgument, redact.Error(err))
	}
	return algebraic.Some(cat), nil
}

func normalizeRSSTags(rawTags []string) ([]task.TagName, []string, error) {
	if len(rawTags) == 0 {
		return nil, nil, nil
	}
	if len(rawTags) > task.MaxTagsPerTask {
		return nil, nil, fmt.Errorf("%w: tags exceeds maximum of %d", ErrInvalidArgument, task.MaxTagsPerTask)
	}
	parsed := make([]task.TagName, 0, len(rawTags))
	for i, raw := range rawTags {
		tg, err := task.ParseTagName(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: tags[%d]: %s", ErrInvalidArgument, i, redact.Error(err))
		}
		parsed = append(parsed, tg)
	}
	norm, err := task.NormalizeTagNames(parsed)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrInvalidArgument, redact.Error(err))
	}
	strs := make([]string, len(norm))
	for i, tg := range norm {
		strs[i] = tg.String()
	}
	return norm, strs, nil
}
