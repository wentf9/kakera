package automation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

// ListRules returns all RSS rules ordered by (priority ASC, id ASC).
func (c *RSSController) ListRules(ctx context.Context) ([]RSSRule, error) {
	if err := c.checkReady(ctx); err != nil {
		return nil, err
	}
	rules, err := c.store.ListRSSRules(ctx)
	if err != nil {
		return nil, mapRSSStoreErr(err)
	}
	c.updateRulesActiveCount(rules)
	return rules, nil
}

// GetRule returns a single RSS rule by ID.
func (c *RSSController) GetRule(ctx context.Context, id string) (RSSRule, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSRule{}, err
	}
	if err := validateRSSIdent(id, "rule id"); err != nil {
		return RSSRule{}, err
	}
	rule, err := c.store.GetRSSRule(ctx, id)
	if err != nil {
		return RSSRule{}, mapRSSStoreErr(err)
	}
	return rule, nil
}

// CreateRule validates RE2 regexes, episode filter, category/tags, persists the rule, and returns it.
func (c *RSSController) CreateRule(ctx context.Context, req CreateRSSRuleInput) (RSSRule, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSRule{}, err
	}
	rule, err := c.buildNewRule(req)
	if err != nil {
		return RSSRule{}, err
	}
	if err := c.store.CreateRSSRule(ctx, rule); err != nil {
		return RSSRule{}, mapRSSStoreErr(err)
	}
	c.syncActiveGauges(ctx)
	return rule, nil
}

// PatchRule updates an existing RSS rule partially after full validation and compilation check.
func (c *RSSController) PatchRule(ctx context.Context, id string, req PatchRSSRuleInput) (RSSRule, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSRule{}, err
	}
	if err := validateRSSIdent(id, "rule id"); err != nil {
		return RSSRule{}, err
	}
	if !hasPatchRSSRuleInput(req) {
		return RSSRule{}, fmt.Errorf("%w: at least one patch field must be provided", ErrInvalidArgument)
	}
	existing, err := c.store.GetRSSRule(ctx, id)
	if err != nil {
		return RSSRule{}, mapRSSStoreErr(err)
	}
	updated, err := c.applyRulePatch(existing, req)
	if err != nil {
		return RSSRule{}, err
	}
	if err := c.store.UpdateRSSRule(ctx, updated); err != nil {
		return RSSRule{}, mapRSSStoreErr(err)
	}
	c.syncActiveGauges(ctx)
	return updated, nil
}

// DeleteRule deletes an RSS rule by ID.
func (c *RSSController) DeleteRule(ctx context.Context, id string) error {
	if err := c.checkReady(ctx); err != nil {
		return err
	}
	if err := validateRSSIdent(id, "rule id"); err != nil {
		return err
	}
	if err := c.store.DeleteRSSRule(ctx, id); err != nil {
		return mapRSSStoreErr(err)
	}
	c.syncActiveGauges(ctx)
	return nil
}

// ResetRuleEpisodes clears recorded Smart Episode history for ruleID.
func (c *RSSController) ResetRuleEpisodes(ctx context.Context, id string) (int64, error) {
	if err := c.checkReady(ctx); err != nil {
		return 0, err
	}
	if err := validateRSSIdent(id, "rule id"); err != nil {
		return 0, err
	}
	deleted, err := c.store.ResetRSSRuleEpisodes(ctx, id)
	if err != nil {
		return 0, mapRSSStoreErr(err)
	}
	return deleted, nil
}

func (c *RSSController) checkReady(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsValid() {
		return ErrControllerClosed
	}
	return nil
}

func (c *RSSController) buildNewRule(req CreateRSSRuleInput) (RSSRule, error) {
	rule, err := normalizeDraftRuleInput(req, true)
	if err != nil {
		return RSSRule{}, err
	}
	id, err := c.generateID("rssr_")
	if err != nil {
		return RSSRule{}, err
	}
	now := c.clock.Now().UTC()
	rule.ID = id
	rule.CreatedAt = now
	rule.UpdatedAt = now
	return rule, nil
}

func normalizeDraftRuleInput(req CreateRSSRuleInput, requireName bool) (RSSRule, error) {
	if requireName || req.Name != "" {
		if err := validateRequiredRSSName(req.Name, "name"); err != nil {
			return RSSRule{}, err
		}
	}
	for i, fid := range req.FeedIDs {
		if err := validateRSSIdent(fid, fmt.Sprintf("feed_ids[%d]", i)); err != nil {
			return RSSRule{}, err
		}
	}
	if hasASCIIControlChar(req.SaveDir) {
		return RSSRule{}, fmt.Errorf("%w: save_dir contains control characters", ErrInvalidArgument)
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	priority := DefaultRSSRulePriority
	if req.Priority != nil {
		priority = *req.Priority
	}
	stopOnMatch := true
	if req.StopOnMatch != nil {
		stopOnMatch = *req.StopOnMatch
	}
	candidate := RSSRule{
		Name:                req.Name,
		Enabled:             enabled,
		Priority:            priority,
		FeedIDs:             req.FeedIDs,
		IncludeRegex:        req.IncludeRegex,
		ExcludeRegex:        req.ExcludeRegex,
		CaseSensitive:       req.CaseSensitive,
		MatchFields:         req.MatchFields,
		MinSizeBytes:        req.MinSizeBytes,
		MaxSizeBytes:        req.MaxSizeBytes,
		EpisodeFilter:       req.EpisodeFilter,
		SmartEpisode:        req.SmartEpisode,
		Category:            req.Category,
		AutoCreateCategory:  req.AutoCreateCategory,
		Tags:                req.Tags,
		SaveDir:             req.SaveDir,
		Paused:              req.Paused,
		StopOnMatch:         stopOnMatch,
		MaxDownloadsPerPoll: req.MaxDownloadsPerPoll,
	}
	compiled, err := CompileRSSRule(candidate)
	if err != nil {
		return RSSRule{}, err
	}
	return compiled.Rule, nil
}

func (c *RSSController) applyRulePatch(existing RSSRule, req PatchRSSRuleInput) (RSSRule, error) {
	updated := existing
	if err := applyRulePatchBasicFields(&updated, req); err != nil {
		return RSSRule{}, err
	}
	applyRulePatchFilterFields(&updated, req)
	compiled, err := CompileRSSRule(updated)
	if err != nil {
		return RSSRule{}, err
	}
	out := compiled.Rule
	out.UpdatedAt = c.clock.Now().UTC()
	return out, nil
}

func applyRulePatchBasicFields(dst *RSSRule, req PatchRSSRuleInput) error {
	if req.Name != nil {
		if err := validateRequiredRSSName(*req.Name, "name"); err != nil {
			return err
		}
		dst.Name = *req.Name
	}
	if req.Enabled != nil {
		dst.Enabled = *req.Enabled
	}
	if req.Priority != nil {
		dst.Priority = *req.Priority
	}
	if req.FeedIDs != nil {
		for i, fid := range *req.FeedIDs {
			if err := validateRSSIdent(fid, fmt.Sprintf("feed_ids[%d]", i)); err != nil {
				return err
			}
		}
		dst.FeedIDs = slices.Clone(*req.FeedIDs)
	}
	if req.SaveDir != nil {
		if hasASCIIControlChar(*req.SaveDir) {
			return fmt.Errorf("%w: save_dir contains control characters", ErrInvalidArgument)
		}
		dst.SaveDir = *req.SaveDir
	}
	if req.Paused != nil {
		dst.Paused = *req.Paused
	}
	if req.StopOnMatch != nil {
		dst.StopOnMatch = *req.StopOnMatch
	}
	if req.AutoCreateCategory != nil {
		dst.AutoCreateCategory = *req.AutoCreateCategory
	}
	return nil
}

func applyRulePatchFilterFields(dst *RSSRule, req PatchRSSRuleInput) {
	if req.IncludeRegex != nil {
		dst.IncludeRegex = *req.IncludeRegex
	}
	if req.ExcludeRegex != nil {
		dst.ExcludeRegex = *req.ExcludeRegex
	}
	if req.CaseSensitive != nil {
		dst.CaseSensitive = *req.CaseSensitive
	}
	if req.MatchFields != nil {
		dst.MatchFields = slices.Clone(*req.MatchFields)
	}
	if req.MinSizeBytes != nil {
		dst.MinSizeBytes = *req.MinSizeBytes
	}
	if req.MaxSizeBytes != nil {
		dst.MaxSizeBytes = *req.MaxSizeBytes
	}
	if req.EpisodeFilter != nil {
		dst.EpisodeFilter = *req.EpisodeFilter
	}
	if req.SmartEpisode != nil {
		dst.SmartEpisode = *req.SmartEpisode
	}
	if req.Category != nil {
		dst.Category = *req.Category
	}
	if req.Tags != nil {
		dst.Tags = slices.Clone(*req.Tags)
	}
	if req.MaxDownloadsPerPoll != nil {
		dst.MaxDownloadsPerPoll = *req.MaxDownloadsPerPoll
	}
}

func hasPatchRSSRuleInput(req PatchRSSRuleInput) bool {
	return req.Name != nil || req.Enabled != nil || req.Priority != nil || req.FeedIDs != nil ||
		req.IncludeRegex != nil || req.ExcludeRegex != nil || req.CaseSensitive != nil ||
		req.MatchFields != nil || req.MinSizeBytes != nil || req.MaxSizeBytes != nil ||
		req.EpisodeFilter != nil || req.SmartEpisode != nil || req.Category != nil ||
		req.AutoCreateCategory != nil || req.Tags != nil || req.SaveDir != nil ||
		req.Paused != nil || req.StopOnMatch != nil || req.MaxDownloadsPerPoll != nil
}

func validateRequiredRSSName(raw, field string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasASCIIControlChar(raw) {
		return fmt.Errorf("%w: %s must be non-empty, trimmed, and free of control characters", ErrInvalidArgument, field)
	}
	return nil
}

func validateRSSIdent(raw, field string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasASCIIControlChar(raw) {
		return fmt.Errorf("%w: %s must be non-empty, trimmed, and free of control characters", ErrInvalidArgument, field)
	}
	if strings.ContainsAny(raw, `/\`) || raw == "." || raw == ".." {
		return fmt.Errorf("%w: %s contains invalid path characters", ErrInvalidArgument, field)
	}
	return nil
}

func validateRSSSeenItemFilter(filter RSSSeenItemFilter) error {
	if filter.FeedID != "" {
		if err := validateRSSIdent(filter.FeedID, "feed_id"); err != nil {
			return err
		}
	}
	if filter.RuleID != "" {
		if err := validateRSSIdent(filter.RuleID, "rule_id"); err != nil {
			return err
		}
	}
	if filter.Status != RSSItemStatusInvalid && !filter.Status.IsValid() {
		return fmt.Errorf("%w: invalid rss item status", ErrInvalidArgument)
	}
	if hasASCIIControlChar(filter.Query) {
		return fmt.Errorf("%w: query contains control characters", ErrInvalidArgument)
	}
	if filter.Limit < 0 || filter.Offset < 0 {
		return fmt.Errorf("%w: limit and offset must be non-negative", ErrInvalidArgument)
	}
	return nil
}

func mapRSSStoreErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalidArgument) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return fmt.Errorf("%w: %s", ErrNotFound, redact.Error(err))
	case errors.Is(err, ports.ErrAlreadyExists):
		return fmt.Errorf("%w: %s", ErrConflict, redact.Error(err))
	case errors.Is(err, ports.ErrInvalidArgument):
		return fmt.Errorf("%w: %s", ErrInvalidArgument, redact.Error(err))
	default:
		return err
	}
}
