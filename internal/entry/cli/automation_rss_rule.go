package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/internal/termstyle"
)

func parseRSSRuleArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if len(args) > 0 && isHelpFlag(args[0]) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "rss"}, nil
		}
		return parseRSSRuleActionArgs(RSSRuleActionList, args)
	}
	aliases := map[string]RSSRuleActionKind{
		"ls": RSSRuleActionList, "list": RSSRuleActionList,
		"get": RSSRuleActionGet, "show": RSSRuleActionGet,
		"add": RSSRuleActionAdd, "create": RSSRuleActionAdd,
		"edit": RSSRuleActionEdit, "set": RSSRuleActionEdit, "patch": RSSRuleActionEdit,
		"rm": RSSRuleActionRemove, "del": RSSRuleActionRemove, "delete": RSSRuleActionRemove,
		"test":           RSSRuleActionTest,
		"reset-episodes": RSSRuleActionResetEpisodes,
	}
	action, ok := aliases[strings.ToLower(strings.TrimSpace(args[0]))]
	if !ok {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown rss rule action %q (expected ls, get, add, edit, rm, test, or reset-episodes)",
			ErrInvalidArgs,
			redactFlagError(args[0]),
		)
	}
	return parseRSSRuleActionArgs(action, args[1:])
}

func parseRSSRuleActionArgs(action RSSRuleActionKind, rest []string) (ParsedCommand, error) {
	flags := RSSFlags{Action: RSSActionRule, Rule: RSSRuleFlags{Action: action}}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("rss rule "+action.String(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	switch action {
	case RSSRuleActionAdd, RSSRuleActionEdit:
		registerRSSRuleCommonFlags(fs, &flags.Rule, action == RSSRuleActionEdit, true)
	case RSSRuleActionTest:
		registerRSSRuleCommonFlags(fs, &flags.Rule, false, false)
		fs.Var(&optAutomationIdentFlag{dst: &flags.Rule.RuleID, field: "rule_id"}, "rule-id", "existing rule ID to test")
		fs.Var(&optAutomationIdentFlag{dst: &flags.Rule.FeedID, field: "feed_id"}, "feed", "feed ID to test against")
		fs.Var(&rssSampleListFlag{dst: &flags.Rule.Samples}, "sample", "sample item title (repeatable)")
	}

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "rss"}, nil
	}
	if err := validateRSSRuleActionArgs(&flags.Rule, posArgs); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	return ParsedCommand{Kind: CommandRSS, RSS: flags}, nil
}

func registerRSSRuleCommonFlags(fs *flag.FlagSet, f *RSSRuleFlags, isEdit, includeEnableFlags bool) {
	fs.Var(&optAutomationTrimmedNameFlag{dst: &f.Name, field: "name"}, "name", "rule display name")
	fs.Var(&optIntFlag{dst: &f.Priority, min: math.MinInt32, max: math.MaxInt32}, "priority", "rule evaluation priority")
	fs.Var(&optClearableIdentListFlag{dst: &f.FeedIDs, set: &f.FeedIDsSet, field: "feed_id", allowEmpty: isEdit}, "feeds", "feed IDs (comma-separated or repeatable)")
	fs.Var(&optRSSRegexFlag{dst: &f.Include, field: "include_regex", allowEmpty: isEdit}, "include", "include RE2 regex")
	fs.Var(&optRSSRegexFlag{dst: &f.Exclude, field: "exclude_regex", allowEmpty: isEdit}, "exclude", "exclude RE2 regex")
	fs.Var(&optBoolFlag{dst: &f.CaseSensitive}, "case-sensitive", "case-sensitive regex matching")
	fs.Var(&optClearableMatchFieldsFlag{dst: &f.MatchFields, set: &f.MatchFieldsSet, allowEmpty: isEdit}, "match-fields", "fields to match")
	fs.Var(&optByteSizeFlag{dst: &f.MinSize}, "min-size", "minimum item size")
	fs.Var(&optByteSizeFlag{dst: &f.MaxSize}, "max-size", "maximum item size")
	fs.Var(&optClearableStringFlag{dst: &f.EpisodeFilter, allowEmpty: isEdit, noNULOnly: true}, "episode-filter", "episode filter range")
	fs.Var(&optBoolFlag{dst: &f.SmartEpisode}, "smart-episode", "enable smart episode dedup")
	fs.Var(&optClearableCategoryFlag{dst: &f.Category, allowEmpty: isEdit}, "category", "target category")
	fs.Var(&optBoolFlag{dst: &f.AutoCreateCategory}, "auto-create-category", "auto-create category if missing")
	tagsFlag := &optClearableTagListFlag{dst: &f.Tags, set: &f.TagsSet, allowEmpty: isEdit}
	fs.Var(tagsFlag, "tags", "target tags (comma-separated or repeatable)")
	fs.Var(tagsFlag, "tag", "alias for --tags")
	fs.Var(&optClearableStringFlag{dst: &f.SaveDir, allowEmpty: isEdit}, "save-dir", "override save directory")
	fs.Var(&optBoolFlag{dst: &f.Paused}, "paused", "enqueue matched tasks paused")
	fs.Var(&optBoolFlag{dst: &f.StopOnMatch}, "stop-on-match", "stop evaluating further rules after match")
	fs.Var(&optIntFlag{dst: &f.MaxPerPoll, min: 0, max: math.MaxInt32}, "max-per-poll", "maximum downloads per poll")
	if includeEnableFlags {
		fs.Var(&optBoolFlag{dst: &f.Enabled}, "enabled", "enable or disable rule")
		fs.BoolVar(&f.Disabled, "disabled", false, "set rule disabled")
	}
}

func validateRSSRuleActionArgs(f *RSSRuleFlags, posArgs []string) error {
	switch f.Action {
	case RSSRuleActionList:
		if len(posArgs) > 0 {
			return fmt.Errorf("%w: unexpected positional argument %q for rss rule ls", ErrInvalidArgs, redactFlagError(posArgs[0]))
		}
		return nil
	case RSSRuleActionGet, RSSRuleActionRemove, RSSRuleActionResetEpisodes:
		return assignSingleAutomationID("rss rule "+f.Action.String(), posArgs, &f.ID)
	case RSSRuleActionAdd:
		return validateRSSRuleAddArgs(f, posArgs)
	case RSSRuleActionEdit:
		return validateRSSRuleEditArgs(f, posArgs)
	case RSSRuleActionTest:
		return validateRSSRuleTestArgs(f, posArgs)
	default:
		return fmt.Errorf("%w: invalid rss rule action", ErrInvalidArgs)
	}
}

func validateRSSRuleAddArgs(f *RSSRuleFlags, posArgs []string) error {
	if len(posArgs) > 0 {
		return fmt.Errorf("%w: unexpected positional argument %q for rss rule add", ErrInvalidArgs, redactFlagError(posArgs[0]))
	}
	if f.Name.IsNone() {
		return fmt.Errorf("%w: rss rule add requires --name", ErrInvalidFlag)
	}
	if f.Disabled && f.Enabled.IsSome() {
		return fmt.Errorf("%w: --enabled and --disabled are mutually exclusive", ErrInvalidFlag)
	}
	return validateRSSRuleFlagSizeBounds(f.MinSize, f.MaxSize)
}

func validateRSSRuleEditArgs(f *RSSRuleFlags, posArgs []string) error {
	if err := assignSingleAutomationID("rss rule edit", posArgs, &f.ID); err != nil {
		return err
	}
	if f.Disabled && f.Enabled.IsSome() {
		return fmt.Errorf("%w: --enabled and --disabled are mutually exclusive", ErrInvalidFlag)
	}
	if err := validateRSSRuleFlagSizeBounds(f.MinSize, f.MaxSize); err != nil {
		return err
	}
	req := buildPatchRSSRuleRequest(*f)
	if !hasCLIPatchRSSRuleField(&req) {
		return fmt.Errorf("%w: rss rule edit requires at least one field flag to update", ErrInvalidFlag)
	}
	return nil
}

func validateRSSRuleTestArgs(f *RSSRuleFlags, posArgs []string) error {
	if len(posArgs) > 0 {
		return fmt.Errorf("%w: unexpected positional argument %q for rss rule test", ErrInvalidArgs, redactFlagError(posArgs[0]))
	}
	if err := validateRSSRuleFlagSizeBounds(f.MinSize, f.MaxSize); err != nil {
		return err
	}
	hasRuleID := f.RuleID.IsSome()
	hasDraft := hasRSSRuleDraftFlags(*f)
	if hasRuleID && hasDraft {
		return fmt.Errorf("%w: cannot combine --rule-id with draft rule flags", ErrInvalidFlag)
	}
	if !hasRuleID && !hasDraft {
		return fmt.Errorf("%w: rss rule test requires either --rule-id or draft rule flags", ErrInvalidFlag)
	}
	hasFeed := f.FeedID.IsSome()
	hasSamples := len(f.Samples) > 0
	if hasFeed && hasSamples {
		return fmt.Errorf("%w: --feed and --sample are mutually exclusive", ErrInvalidFlag)
	}
	if !hasFeed && !hasSamples {
		return fmt.Errorf("%w: rss rule test requires either --feed or at least one --sample", ErrInvalidFlag)
	}
	return nil
}

func validateRSSRuleFlagSizeBounds(minOpt, maxOpt algebraic.Option[int64]) error {
	minVal, hasMin := minOpt.Get()
	maxVal, hasMax := maxOpt.Get()
	if hasMin && hasMax && maxVal > 0 && minVal > maxVal {
		return fmt.Errorf("%w: --min-size must not exceed --max-size", ErrInvalidFlag)
	}
	return nil
}

func hasRSSRuleDraftFlags(f RSSRuleFlags) bool {
	return f.Name.IsSome() || f.Priority.IsSome() || f.FeedIDsSet || f.Include.IsSome() ||
		f.Exclude.IsSome() || f.CaseSensitive.IsSome() || f.MatchFieldsSet || f.MinSize.IsSome() ||
		f.MaxSize.IsSome() || f.EpisodeFilter.IsSome() || f.SmartEpisode.IsSome() ||
		f.Category.IsSome() || f.AutoCreateCategory.IsSome() || f.TagsSet || f.SaveDir.IsSome() ||
		f.Paused.IsSome() || f.StopOnMatch.IsSome() || f.MaxPerPoll.IsSome()
}

func runRSSRuleCommand(
	ctx context.Context,
	client *APIClient,
	f RSSRuleFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch f.Action {
	case RSSRuleActionList:
		list, err := client.ListRSSRules(ctx)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, list, func() error { return RenderRSSRuleList(out, list, styler) })
	case RSSRuleActionGet, RSSRuleActionAdd, RSSRuleActionEdit:
		return runRSSRuleDetailAction(ctx, client, f, jsonMode, out, styler)
	case RSSRuleActionRemove:
		res, err := client.DeleteRSSRule(ctx, f.ID)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error {
			_, err := fmt.Fprintf(out, "%s RSS rule %s\n", styler.Success("Deleted"), styler.Bold(sanitizeAutomationDisplayText(f.ID)))
			return err
		})
	case RSSRuleActionTest:
		res, err := client.TestRSSRule(ctx, buildTestRSSRuleRequest(f))
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error { return RenderRSSRuleTest(out, res, styler) })
	case RSSRuleActionResetEpisodes:
		res, err := client.ResetRSSRuleEpisodes(ctx, f.ID)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error { return RenderRSSRuleEpisodesReset(out, res, styler) })
	default:
		return fmt.Errorf("%w: invalid rss rule action %q", ErrInvalidArgs, f.Action.String())
	}
}

func runRSSRuleDetailAction(
	ctx context.Context,
	client *APIClient,
	f RSSRuleFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	var (
		rule RSSRuleDTO
		err  error
	)
	switch f.Action {
	case RSSRuleActionGet:
		rule, err = client.GetRSSRule(ctx, f.ID)
	case RSSRuleActionAdd:
		rule, err = client.CreateRSSRule(ctx, buildCreateRSSRuleRequest(f))
	case RSSRuleActionEdit:
		rule, err = client.PatchRSSRule(ctx, f.ID, buildPatchRSSRuleRequest(f))
	}
	if err != nil {
		return err
	}
	return renderJSONOr(out, jsonMode, rule, func() error { return RenderRSSRuleDetail(out, rule, styler) })
}

func buildCreateRSSRuleRequest(f RSSRuleFlags) CreateRSSRuleRequest {
	return CreateRSSRuleRequest{
		Name:                f.Name.OrElse(""),
		Enabled:             resolveEnabledFlagPtr(f.Enabled, f.Disabled),
		Priority:            optValPtr(f.Priority),
		FeedIDs:             slices.Clone(f.FeedIDs),
		IncludeRegex:        f.Include.OrElse(""),
		ExcludeRegex:        f.Exclude.OrElse(""),
		CaseSensitive:       f.CaseSensitive.OrElse(false),
		MatchFields:         slices.Clone(f.MatchFields),
		MinSizeBytes:        f.MinSize.OrElse(0),
		MaxSizeBytes:        f.MaxSize.OrElse(0),
		EpisodeFilter:       f.EpisodeFilter.OrElse(""),
		SmartEpisode:        f.SmartEpisode.OrElse(false),
		Category:            f.Category.OrElse(""),
		AutoCreateCategory:  f.AutoCreateCategory.OrElse(false),
		Tags:                slices.Clone(f.Tags),
		SaveDir:             f.SaveDir.OrElse(""),
		Paused:              f.Paused.OrElse(false),
		StopOnMatch:         optValPtr(f.StopOnMatch),
		MaxDownloadsPerPoll: f.MaxPerPoll.OrElse(0),
	}
}

func buildPatchRSSRuleRequest(f RSSRuleFlags) PatchRSSRuleRequest {
	req := PatchRSSRuleRequest{
		Name:                optValPtr(f.Name),
		Enabled:             resolveEnabledFlagPtr(f.Enabled, f.Disabled),
		Priority:            optValPtr(f.Priority),
		IncludeRegex:        optValPtr(f.Include),
		ExcludeRegex:        optValPtr(f.Exclude),
		CaseSensitive:       optValPtr(f.CaseSensitive),
		MinSizeBytes:        optValPtr(f.MinSize),
		MaxSizeBytes:        optValPtr(f.MaxSize),
		EpisodeFilter:       optValPtr(f.EpisodeFilter),
		SmartEpisode:        optValPtr(f.SmartEpisode),
		Category:            optValPtr(f.Category),
		AutoCreateCategory:  optValPtr(f.AutoCreateCategory),
		SaveDir:             optValPtr(f.SaveDir),
		Paused:              optValPtr(f.Paused),
		StopOnMatch:         optValPtr(f.StopOnMatch),
		MaxDownloadsPerPoll: optValPtr(f.MaxPerPoll),
	}
	if f.FeedIDsSet {
		ids := slices.Clone(f.FeedIDs)
		if ids == nil {
			ids = []string{}
		}
		req.FeedIDs = &ids
	}
	if f.MatchFieldsSet {
		mf := slices.Clone(f.MatchFields)
		if mf == nil {
			mf = []string{}
		}
		req.MatchFields = &mf
	}
	if f.TagsSet {
		tags := slices.Clone(f.Tags)
		if tags == nil {
			tags = []string{}
		}
		req.Tags = &tags
	}
	return req
}

func buildTestRSSRuleRequest(f RSSRuleFlags) TestRSSRuleRequest {
	req := TestRSSRuleRequest{
		RuleID: f.RuleID.OrElse(""),
		FeedID: f.FeedID.OrElse(""),
	}
	if req.RuleID == "" {
		draft := buildCreateRSSRuleRequest(f)
		req.Rule = &draft
	}
	if len(f.Samples) > 0 {
		samples := make([]TestRSSRuleSampleItem, len(f.Samples))
		for i, title := range f.Samples {
			samples[i] = TestRSSRuleSampleItem{Title: title}
		}
		req.SampleItems = samples
	}
	return req
}
