package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/internal/termstyle"
)

//kakera:failclosed
type RSSActionKind uint8

const (
	RSSActionInvalid RSSActionKind = iota
	RSSActionRefresh
	RSSActionFeed
	RSSActionRule
	RSSActionItems
)

func (k RSSActionKind) IsValid() bool {
	return k >= RSSActionRefresh && k <= RSSActionItems
}

func (k RSSActionKind) String() string {
	names := [...]string{"invalid", "refresh", "feed", "rule", "items"}
	if int(k) < len(names) {
		return names[k]
	}
	return "invalid"
}

//kakera:failclosed
type RSSFeedActionKind uint8

const (
	RSSFeedActionInvalid RSSFeedActionKind = iota
	RSSFeedActionList
	RSSFeedActionGet
	RSSFeedActionAdd
	RSSFeedActionEdit
	RSSFeedActionRemove
	RSSFeedActionRefresh
)

func (k RSSFeedActionKind) IsValid() bool {
	return k >= RSSFeedActionList && k <= RSSFeedActionRefresh
}

func (k RSSFeedActionKind) String() string {
	names := [...]string{"invalid", "ls", "get", "add", "edit", "rm", "refresh"}
	if int(k) < len(names) {
		return names[k]
	}
	return "invalid"
}

//kakera:failclosed
type RSSRuleActionKind uint8

const (
	RSSRuleActionInvalid RSSRuleActionKind = iota
	RSSRuleActionList
	RSSRuleActionGet
	RSSRuleActionAdd
	RSSRuleActionEdit
	RSSRuleActionRemove
	RSSRuleActionTest
	RSSRuleActionResetEpisodes
)

func (k RSSRuleActionKind) IsValid() bool {
	return k >= RSSRuleActionList && k <= RSSRuleActionResetEpisodes
}

func (k RSSRuleActionKind) String() string {
	names := [...]string{"invalid", "ls", "get", "add", "edit", "rm", "test", "reset-episodes"}
	if int(k) < len(names) {
		return names[k]
	}
	return "invalid"
}

type RSSFlags struct {
	Client ClientFlags
	Action RSSActionKind
	Feed   RSSFeedFlags
	Rule   RSSRuleFlags
	Items  RSSItemsFlags
}

type RSSFeedFlags struct {
	Action       RSSFeedActionKind
	ID           string
	Name         algebraic.Option[string]
	URL          algebraic.Option[string]
	Interval     algebraic.Option[string]
	Cookie       algebraic.Option[string]
	ClearCookie  bool
	Headers      map[string]string
	HeadersSet   bool
	ClearHeaders bool
	UserAgent    algebraic.Option[string]
	Category     algebraic.Option[string]
	Tags         []string
	TagsSet      bool
	Backfill     algebraic.Option[bool]
	Enabled      algebraic.Option[bool]
	Disabled     bool
}

type RSSRuleFlags struct {
	Action             RSSRuleActionKind
	ID                 string
	Name               algebraic.Option[string]
	Priority           algebraic.Option[int]
	FeedIDs            []string
	FeedIDsSet         bool
	Include            algebraic.Option[string]
	Exclude            algebraic.Option[string]
	CaseSensitive      algebraic.Option[bool]
	MatchFields        []string
	MatchFieldsSet     bool
	MinSize            algebraic.Option[int64]
	MaxSize            algebraic.Option[int64]
	EpisodeFilter      algebraic.Option[string]
	SmartEpisode       algebraic.Option[bool]
	Category           algebraic.Option[string]
	AutoCreateCategory algebraic.Option[bool]
	Tags               []string
	TagsSet            bool
	SaveDir            algebraic.Option[string]
	Paused             algebraic.Option[bool]
	StopOnMatch        algebraic.Option[bool]
	MaxPerPoll         algebraic.Option[int]
	Enabled            algebraic.Option[bool]
	Disabled           bool
	RuleID             algebraic.Option[string]
	FeedID             algebraic.Option[string]
	Samples            []string
}

type RSSItemsFlags struct {
	FeedID algebraic.Option[string]
	RuleID algebraic.Option[string]
	Status algebraic.Option[string]
	Query  algebraic.Option[string]
	Limit  algebraic.Option[int]
	Offset algebraic.Option[int]
}

func FormatRSSUsage(progName string) string {
	p := normalizeProgName(progName)
	var b strings.Builder
	b.WriteString("Usage:\n")
	fmt.Fprintf(&b, "  %s rss refresh [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss feed [ls] [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss feed get|rm|refresh <id> [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss feed add --name <n> --url <u> [feed flags] [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss feed edit <id> [feed flags] [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss rule [ls] [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss rule get|rm|reset-episodes <id> [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss rule add --name <n> [rule flags] [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss rule edit <id> [rule flags] [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss rule test [--rule-id <id> | rule flags] [--feed <id> | --sample <title>...] [flags]\n", p)
	fmt.Fprintf(&b, "  %s rss items [--feed <id>] [--rule <id>] [--status <st>] [--q <query>] [--limit <n>] [--offset <n>] [flags]\n\n", p)
	b.WriteString("Feed Flags (feed add, feed edit):\n" +
		"      --name <name>                Feed display name\n" +
		"      --url <url>                  Feed HTTP(S) URL\n" +
		"      --interval <duration>        Poll interval (e.g. 15m; \"\" resets to default on edit)\n" +
		"      --cookie <cookie>            HTTP Cookie header for PT feeds\n" +
		"      --clear-cookie               Clear stored cookie (edit only)\n" +
		"  -H, --header <\"K: V\">            Custom HTTP header (repeatable)\n" +
		"      --clear-headers              Clear stored custom headers (edit only)\n" +
		"      --user-agent <ua>            Custom HTTP User-Agent\n" +
		"      --category <name>            Default task category\n" +
		"      --tags <a,b>                 Default tags (comma-separated or repeatable)\n" +
		"      --backfill[=true|false]      Enqueue items on initial fetch instead of seeding\n" +
		"      --enabled[=true|false]       Enable or disable feed polling\n" +
		"      --disabled                   Create/set feed in disabled state\n\n")
	b.WriteString("Rule Flags (rule add, rule edit, rule test):\n" +
		"      --name <name>                Rule display name\n" +
		"      --priority <n>               Evaluation priority (lower runs first, default 100)\n" +
		"      --feeds <id1,id2>            Restrict to feed IDs (comma-separated or repeatable)\n" +
		"      --include <regex>            RE2 regex that must match\n" +
		"      --exclude <regex>            RE2 regex that excludes matching items\n" +
		"      --case-sensitive[=true|false] Match regexes case-sensitively\n" +
		"      --match-fields <fields>      Fields to match (e.g. title,description)\n" +
		"      --min-size <size>            Minimum item size (e.g. 100MiB, 100M, 0)\n" +
		"      --max-size <size>            Maximum item size (e.g. 10GiB, 10G, 0)\n" +
		"      --episode-filter <filter>    Episode range filter (e.g. S01E01-S01E24)\n" +
		"      --smart-episode[=true|false] Enable Smart Episode deduplication\n" +
		"      --category <name>            Target category for matched items\n" +
		"      --auto-create-category       Automatically create target category if missing\n" +
		"      --tags <a,b>                 Target tags (comma-separated or repeatable)\n" +
		"      --save-dir <path>            Override save directory\n" +
		"      --paused[=true|false]        Enqueue matched items in paused state\n" +
		"      --stop-on-match[=true|false] Stop evaluating lower-priority rules after match\n" +
		"      --max-per-poll <n>           Maximum downloads per poll cycle (0 = unlimited)\n" +
		"      --enabled[=true|false]       Enable or disable rule\n" +
		"      --disabled                   Create/set rule in disabled state\n" +
		"      --rule-id <id>               Existing rule ID for dry-run test (rule test only)\n" +
		"      --feed <id>                  Feed ID to test against or filter items\n" +
		"      --sample <title>             Sample item title for dry-run test (repeatable)\n\n")
	b.WriteString("Items Flags (rss items):\n" +
		"      --feed <id>                  Filter by feed ID\n" +
		"      --rule <id>                  Filter by matched rule ID\n" +
		"      --status <status>            Filter by status: seeded, enqueued, duplicate, episode_dup, filtered, error\n" +
		"      --q <query>                  Substring search query\n" +
		"      --limit <n>                  Maximum items to return (1-500, default 50)\n" +
		"      --offset <n>                 Pagination offset (default 0)\n\n")
	b.WriteString("Client Flags:\n")
	appendClientFlagsUsage(&b, "rss")
	return b.String()
}

func parseRSSArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: rss requires an action (refresh, feed, rule, or items)", ErrInvalidArgs)
	}
	if isHelpFlag(args[0]) {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "rss"}, nil
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "refresh":
		return parseRSSRefreshArgs(args[1:])
	case "feed", "feeds":
		return parseRSSFeedArgs(args[1:])
	case "rule", "rules":
		return parseRSSRuleArgs(args[1:])
	case "items", "item":
		return parseRSSItemsArgs(args[1:])
	default:
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown rss action %q (expected refresh, feed, rule, or items)",
			ErrInvalidArgs,
			redactFlagError(args[0]),
		)
	}
}

func parseRSSRefreshArgs(rest []string) (ParsedCommand, error) {
	flags := RSSFlags{Action: RSSActionRefresh}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("rss refresh", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "rss"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: unexpected positional argument %q for rss refresh", ErrInvalidArgs, redactFlagError(posArgs[0]))
	}
	return ParsedCommand{Kind: CommandRSS, RSS: flags}, nil
}

func parseRSSFeedArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if len(args) > 0 && isHelpFlag(args[0]) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "rss"}, nil
		}
		return parseRSSFeedActionArgs(RSSFeedActionList, args)
	}
	aliases := map[string]RSSFeedActionKind{
		"ls": RSSFeedActionList, "list": RSSFeedActionList,
		"get": RSSFeedActionGet, "show": RSSFeedActionGet,
		"add": RSSFeedActionAdd, "create": RSSFeedActionAdd,
		"edit": RSSFeedActionEdit, "set": RSSFeedActionEdit, "patch": RSSFeedActionEdit,
		"rm": RSSFeedActionRemove, "del": RSSFeedActionRemove, "delete": RSSFeedActionRemove,
		"refresh": RSSFeedActionRefresh,
	}
	action, ok := aliases[strings.ToLower(strings.TrimSpace(args[0]))]
	if !ok {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown rss feed action %q (expected ls, get, add, edit, rm, or refresh)",
			ErrInvalidArgs,
			redactFlagError(args[0]),
		)
	}
	return parseRSSFeedActionArgs(action, args[1:])
}

func parseRSSFeedActionArgs(action RSSFeedActionKind, rest []string) (ParsedCommand, error) {
	flags := RSSFlags{Action: RSSActionFeed, Feed: RSSFeedFlags{Action: action}}
	var deferred clientDeferredErrs
	var extraErr error
	fs := flag.NewFlagSet("rss feed "+action.String(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	if action == RSSFeedActionAdd || action == RSSFeedActionEdit {
		registerRSSFeedMutationFlags(fs, &flags.Feed, &extraErr, action == RSSFeedActionEdit)
	}

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "rss"}, nil
	}
	if extraErr != nil {
		return ParsedCommand{Kind: CommandInvalid}, extraErr
	}
	if err := validateRSSFeedActionArgs(&flags.Feed, posArgs); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	return ParsedCommand{Kind: CommandRSS, RSS: flags}, nil
}

func registerRSSFeedMutationFlags(fs *flag.FlagSet, f *RSSFeedFlags, extraErr *error, isEdit bool) {
	fs.Var(&optAutomationTrimmedNameFlag{dst: &f.Name, field: "name"}, "name", "feed display name")
	fs.Var(&optRSSURLFlag{dst: &f.URL, deferredErr: extraErr}, "url", "feed HTTP(S) URL")
	fs.Var(&optRSSPollIntervalFlag{dst: &f.Interval, allowEmpty: isEdit}, "interval", "poll interval duration")
	fs.Var(&optRSSCookieFlag{dst: &f.Cookie, allowEmpty: !isEdit, deferredErr: extraErr}, "cookie", "HTTP Cookie header")
	hdrFlag := &rssHeaderMapFlag{dst: &f.Headers, set: &f.HeadersSet, deferredErr: extraErr}
	fs.Var(hdrFlag, "header", "custom HTTP header (repeatable)")
	fs.Var(hdrFlag, "H", "shorthand for --header")
	fs.Var(&optClearableStringFlag{dst: &f.UserAgent, allowEmpty: isEdit}, "user-agent", "custom User-Agent")
	fs.Var(&optClearableCategoryFlag{dst: &f.Category, allowEmpty: isEdit}, "category", "default task category")
	tagsFlag := &optClearableTagListFlag{dst: &f.Tags, set: &f.TagsSet, allowEmpty: isEdit}
	fs.Var(tagsFlag, "tags", "default tags (comma-separated or repeatable)")
	fs.Var(tagsFlag, "tag", "alias for --tags")
	fs.Var(&optBoolFlag{dst: &f.Backfill}, "backfill", "enqueue items on initial fetch")
	fs.Var(&optBoolFlag{dst: &f.Enabled}, "enabled", "enable or disable feed")
	fs.BoolVar(&f.Disabled, "disabled", false, "set feed disabled")
	if isEdit {
		fs.BoolVar(&f.ClearCookie, "clear-cookie", false, "clear stored cookie")
		fs.BoolVar(&f.ClearHeaders, "clear-headers", false, "clear stored headers")
	}
}

func validateRSSFeedActionArgs(f *RSSFeedFlags, posArgs []string) error {
	switch f.Action {
	case RSSFeedActionList:
		if len(posArgs) > 0 {
			return fmt.Errorf("%w: unexpected positional argument %q for rss feed ls", ErrInvalidArgs, redactFlagError(posArgs[0]))
		}
		return nil
	case RSSFeedActionGet, RSSFeedActionRemove, RSSFeedActionRefresh:
		return assignSingleAutomationID("rss feed "+f.Action.String(), posArgs, &f.ID)
	case RSSFeedActionAdd:
		if len(posArgs) > 0 {
			return fmt.Errorf("%w: unexpected positional argument %q for rss feed add", ErrInvalidArgs, redactFlagError(posArgs[0]))
		}
		if f.Name.IsNone() {
			return fmt.Errorf("%w: rss feed add requires --name", ErrInvalidFlag)
		}
		if f.URL.IsNone() {
			return fmt.Errorf("%w: rss feed add requires --url", ErrInvalidFlag)
		}
		if f.Disabled && f.Enabled.IsSome() {
			return fmt.Errorf("%w: --enabled and --disabled are mutually exclusive", ErrInvalidFlag)
		}
		return nil
	case RSSFeedActionEdit:
		if err := assignSingleAutomationID("rss feed edit", posArgs, &f.ID); err != nil {
			return err
		}
		return validateRSSFeedEditFlags(f)
	default:
		return fmt.Errorf("%w: invalid rss feed action", ErrInvalidArgs)
	}
}

func validateRSSFeedEditFlags(f *RSSFeedFlags) error {
	if f.Disabled && f.Enabled.IsSome() {
		return fmt.Errorf("%w: --enabled and --disabled are mutually exclusive", ErrInvalidFlag)
	}
	if f.ClearCookie && f.Cookie.IsSome() {
		return fmt.Errorf("%w: --cookie and --clear-cookie are mutually exclusive", ErrInvalidFlag)
	}
	if f.ClearHeaders && f.HeadersSet {
		return fmt.Errorf("%w: --header and --clear-headers are mutually exclusive", ErrInvalidFlag)
	}
	req := buildPatchRSSFeedRequest(*f)
	if !hasCLIPatchRSSFeedField(&req) {
		return fmt.Errorf("%w: rss feed edit requires at least one field flag to update", ErrInvalidFlag)
	}
	return nil
}

func parseRSSItemsArgs(rest []string) (ParsedCommand, error) {
	flags := RSSFlags{Action: RSSActionItems}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("rss items", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	fs.Var(&optAutomationIdentFlag{dst: &flags.Items.FeedID, field: "feed_id"}, "feed", "filter by feed ID")
	fs.Var(&optAutomationIdentFlag{dst: &flags.Items.RuleID, field: "rule_id"}, "rule", "filter by rule ID")
	fs.Var(&optRSSItemStatusFlag{dst: &flags.Items.Status}, "status", "filter by item status")
	fs.Var(&optRSSQueryFlag{dst: &flags.Items.Query}, "q", "search query")
	fs.Var(&optIntFlag{dst: &flags.Items.Limit, min: 1, max: maxAutomationPageLimit}, "limit", "maximum items to return")
	fs.Var(&optIntFlag{dst: &flags.Items.Offset, min: 0, max: maxListOffset}, "offset", "pagination offset")

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "rss"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: unexpected positional argument %q for rss items", ErrInvalidArgs, redactFlagError(posArgs[0]))
	}
	return ParsedCommand{Kind: CommandRSS, RSS: flags}, nil
}

func assignSingleAutomationID(cmd string, posArgs []string, dst *string) error {
	if len(posArgs) == 0 {
		return fmt.Errorf("%w: %s requires <id>", ErrInvalidArgs, cmd)
	}
	if len(posArgs) > 1 {
		return fmt.Errorf("%w: unexpected positional argument %q for %s", ErrInvalidArgs, redactFlagError(posArgs[1]), cmd)
	}
	if err := validateCLIAutomationIdent(posArgs[0], "id"); err != nil {
		return err
	}
	*dst = posArgs[0]
	return nil
}

func runRSSCommand(
	ctx context.Context,
	client *APIClient,
	flags RSSFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch flags.Action {
	case RSSActionRefresh:
		res, err := client.RefreshAllRSSFeeds(ctx)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error {
			return RenderRSSRefreshAll(out, res, styler)
		})
	case RSSActionFeed:
		return runRSSFeedCommand(ctx, client, flags.Feed, jsonMode, out, styler)
	case RSSActionRule:
		return runRSSRuleCommand(ctx, client, flags.Rule, jsonMode, out, styler)
	case RSSActionItems:
		page, err := client.ListRSSItems(ctx, RSSItemsQuery{
			FeedID: flags.Items.FeedID.OrElse(""),
			RuleID: flags.Items.RuleID.OrElse(""),
			Status: flags.Items.Status.OrElse(""),
			Query:  flags.Items.Query.OrElse(""),
			Limit:  flags.Items.Limit.OrElse(0),
			Offset: flags.Items.Offset.OrElse(0),
		})
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, page, func() error {
			return RenderRSSItems(out, page, styler)
		})
	default:
		return fmt.Errorf("%w: invalid rss action %q", ErrInvalidArgs, flags.Action.String())
	}
}

func runRSSFeedCommand(
	ctx context.Context,
	client *APIClient,
	f RSSFeedFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch f.Action {
	case RSSFeedActionList:
		list, err := client.ListRSSFeeds(ctx)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, list, func() error { return RenderRSSFeedList(out, list, styler) })
	case RSSFeedActionGet, RSSFeedActionAdd, RSSFeedActionEdit:
		return runRSSFeedDetailAction(ctx, client, f, jsonMode, out, styler)
	case RSSFeedActionRemove:
		res, err := client.DeleteRSSFeed(ctx, f.ID)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error {
			_, err := fmt.Fprintf(out, "%s RSS feed %s\n", styler.Success("Deleted"), styler.Bold(sanitizeAutomationDisplayText(f.ID)))
			return err
		})
	case RSSFeedActionRefresh:
		summary, err := client.RefreshRSSFeed(ctx, f.ID)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, summary, func() error { return RenderRSSRefreshSummary(out, summary, styler) })
	default:
		return fmt.Errorf("%w: invalid rss feed action %q", ErrInvalidArgs, f.Action.String())
	}
}

func runRSSFeedDetailAction(
	ctx context.Context,
	client *APIClient,
	f RSSFeedFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	var (
		feed RSSFeedDTO
		err  error
	)
	switch f.Action {
	case RSSFeedActionGet:
		feed, err = client.GetRSSFeed(ctx, f.ID)
	case RSSFeedActionAdd:
		feed, err = client.CreateRSSFeed(ctx, buildCreateRSSFeedRequest(f))
	case RSSFeedActionEdit:
		feed, err = client.PatchRSSFeed(ctx, f.ID, buildPatchRSSFeedRequest(f))
	}
	if err != nil {
		return err
	}
	return renderJSONOr(out, jsonMode, feed, func() error { return RenderRSSFeedDetail(out, feed, styler) })
}

func resolveEnabledFlagPtr(enabled algebraic.Option[bool], disabled bool) *bool {
	if disabled {
		v := false
		return &v
	}
	return optValPtr(enabled)
}

func buildCreateRSSFeedRequest(f RSSFeedFlags) CreateRSSFeedRequest {
	return CreateRSSFeedRequest{
		Name:            f.Name.OrElse(""),
		URL:             f.URL.OrElse(""),
		Enabled:         resolveEnabledFlagPtr(f.Enabled, f.Disabled),
		PollInterval:    f.Interval.OrElse(""),
		Cookie:          f.Cookie.OrElse(""),
		Headers:         maps.Clone(f.Headers),
		UserAgent:       f.UserAgent.OrElse(""),
		Backfill:        f.Backfill.OrElse(false),
		DefaultCategory: f.Category.OrElse(""),
		DefaultTags:     slices.Clone(f.Tags),
	}
}

func buildPatchRSSFeedRequest(f RSSFeedFlags) PatchRSSFeedRequest {
	req := PatchRSSFeedRequest{
		Name:            optValPtr(f.Name),
		URL:             optValPtr(f.URL),
		Enabled:         resolveEnabledFlagPtr(f.Enabled, f.Disabled),
		PollInterval:    optValPtr(f.Interval),
		Cookie:          optValPtr(f.Cookie),
		ClearCookie:     f.ClearCookie,
		ClearHeaders:    f.ClearHeaders,
		UserAgent:       optValPtr(f.UserAgent),
		Backfill:        optValPtr(f.Backfill),
		DefaultCategory: optValPtr(f.Category),
	}
	if f.HeadersSet {
		hdrs := maps.Clone(f.Headers)
		if hdrs == nil {
			hdrs = map[string]string{}
		}
		req.Headers = &hdrs
	}
	if f.TagsSet {
		tags := slices.Clone(f.Tags)
		if tags == nil {
			tags = []string{}
		}
		req.DefaultTags = &tags
	}
	return req
}
