package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/termstyle"
)

//kakera:failclosed
type WatchActionKind uint8

const (
	WatchActionInvalid WatchActionKind = iota
	WatchActionStatus
	WatchActionScan
	WatchActionHistory
)

func (k WatchActionKind) IsValid() bool {
	return k >= WatchActionStatus && k <= WatchActionHistory
}

func (k WatchActionKind) String() string {
	switch k {
	case WatchActionStatus:
		return "status"
	case WatchActionScan:
		return "scan"
	case WatchActionHistory:
		return "history"
	default:
		return "invalid"
	}
}

type WatchFlags struct {
	Client  ClientFlags
	Action  WatchActionKind
	WatchID algebraic.Option[string]
	Status  algebraic.Option[string]
	Limit   algebraic.Option[int]
	Offset  algebraic.Option[int]
}

func FormatWatchUsage(progName string) string {
	p := normalizeProgName(progName)
	var b strings.Builder
	b.WriteString("Usage:\n")
	fmt.Fprintf(&b, "  %s watch [status] [flags]\n", p)
	fmt.Fprintf(&b, "  %s watch scan [--id <watch_id>] [flags]\n", p)
	fmt.Fprintf(&b, "  %s watch history [--id <watch_id>] [--status <status>] [--limit <n>] [--offset <n>] [flags]\n\n", p)
	b.WriteString("Actions:\n")
	b.WriteString("  status               Show watch directory status and counters (default)\n")
	b.WriteString("  scan                 Trigger an immediate scan for all or one watch directory\n")
	b.WriteString("  history              List processed watch directory history entries\n\n")
	b.WriteString("Action Flags:\n")
	b.WriteString("      --id <watch_id>        Filter or target a specific watch directory ID\n")
	b.WriteString("      --status <status>      Filter history by status: enqueued, duplicate, partial, error\n")
	b.WriteString("      --limit <n>            Maximum history entries to return (1-500, default 50)\n")
	b.WriteString("      --offset <n>           Pagination offset (default 0)\n\n")
	b.WriteString("Client Flags:\n")
	appendClientFlagsUsage(&b, "watch")
	return b.String()
}

func parseWatchArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if len(args) > 0 && isHelpFlag(args[0]) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "watch"}, nil
		}
		return parseWatchActionArgs(WatchActionStatus, args)
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "status":
		return parseWatchActionArgs(WatchActionStatus, args[1:])
	case "scan":
		return parseWatchActionArgs(WatchActionScan, args[1:])
	case "history":
		return parseWatchActionArgs(WatchActionHistory, args[1:])
	default:
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown watch action %q (expected status, scan, or history)",
			ErrInvalidArgs,
			redactFlagError(args[0]),
		)
	}
}

func parseWatchActionArgs(action WatchActionKind, rest []string) (ParsedCommand, error) {
	flags := WatchFlags{Action: action}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("watch "+action.String(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	switch action {
	case WatchActionScan:
		fs.Var(&optAutomationIdentFlag{dst: &flags.WatchID, field: "watch_id"}, "id", "watch directory ID to scan")
	case WatchActionHistory:
		fs.Var(&optAutomationIdentFlag{dst: &flags.WatchID, field: "watch_id"}, "id", "filter by watch directory ID")
		fs.Var(&optWatchStatusFlag{dst: &flags.Status}, "status", "filter by history status")
		fs.Var(&optIntFlag{dst: &flags.Limit, min: 1, max: maxAutomationPageLimit}, "limit", "maximum items to return")
		fs.Var(&optIntFlag{dst: &flags.Offset, min: 0, max: maxListOffset}, "offset", "pagination offset")
	}

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "watch"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for watch %s",
			ErrInvalidArgs,
			redactFlagError(posArgs[0]),
			action.String(),
		)
	}
	return ParsedCommand{Kind: CommandWatch, Watch: flags}, nil
}

func runWatchCommand(
	ctx context.Context,
	client *APIClient,
	flags WatchFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch flags.Action {
	case WatchActionStatus:
		status, err := client.GetWatchStatus(ctx)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, status, func() error {
			return RenderWatchStatus(out, status, styler)
		})
	case WatchActionScan:
		watchID, _ := flags.WatchID.Get()
		res, err := client.ScanWatch(ctx, watchID)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error {
			return RenderWatchScanResult(out, res, styler)
		})
	case WatchActionHistory:
		query := WatchHistoryQuery{
			WatchID: flags.WatchID.OrElse(""),
			Status:  flags.Status.OrElse(""),
			Limit:   flags.Limit.OrElse(0),
			Offset:  flags.Offset.OrElse(0),
		}
		page, err := client.ListWatchHistory(ctx, query)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, page, func() error {
			return RenderWatchHistory(out, page, styler)
		})
	default:
		return fmt.Errorf("%w: invalid watch action %q", ErrInvalidArgs, flags.Action.String())
	}
}

func hasAutomationASCIICtrl(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validateCLIAutomationIdent(raw, field string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasAutomationASCIICtrl(raw) {
		return fmt.Errorf("%w: %s must be non-empty, trimmed, and free of control characters", ErrInvalidArgs, field)
	}
	if strings.ContainsAny(raw, `/\`) || raw == "." || raw == ".." {
		return fmt.Errorf("%w: %s contains invalid path characters", ErrInvalidArgs, field)
	}
	return nil
}

func validateCLIRequiredTrimmedName(raw, field string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasAutomationASCIICtrl(raw) {
		return fmt.Errorf("%w: %s must be non-empty, trimmed, and free of control characters", ErrInvalidArgs, field)
	}
	return nil
}

func validateCLIWatchHistoryStatus(raw string) (string, error) {
	st := strings.ToLower(strings.TrimSpace(raw))
	switch st {
	case "enqueued", "duplicate", "partial", "error":
		return st, nil
	default:
		return "", fmt.Errorf("%w: invalid watch history status %q (expected enqueued, duplicate, partial, or error)", ErrInvalidArgs, redactFlagError(raw))
	}
}

func validateCLIRSSItemStatus(raw string) (string, error) {
	st := strings.ToLower(strings.TrimSpace(raw))
	switch st {
	case "seeded", "enqueued", "duplicate", "episode_dup", "filtered", "error":
		return st, nil
	default:
		return "", fmt.Errorf("%w: invalid rss item status %q (expected seeded, enqueued, duplicate, episode_dup, filtered, or error)", ErrInvalidArgs, redactFlagError(raw))
	}
}

func validateCLIRSSFeedURL(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasAutomationASCIICtrl(raw) {
		return fmt.Errorf("%w: feed url must be non-empty, trimmed, and free of control characters", ErrInvalidArgs)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid feed url", ErrInvalidArgs)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: feed url scheme must be http or https", ErrInvalidArgs)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: feed url must include a host", ErrInvalidArgs)
	}
	return nil
}

func validateCLIRSSPollInterval(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.TrimSpace(raw) != raw || hasAutomationASCIICtrl(raw) {
		return fmt.Errorf("%w: invalid poll interval duration", ErrInvalidArgs)
	}
	d, err := algebraic.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid poll interval duration", ErrInvalidArgs)
	}
	if d.IsNegative() {
		return fmt.Errorf("%w: poll interval must be non-negative", ErrInvalidArgs)
	}
	return nil
}

func validateCLIRSSFeedHeaders(headers map[string]string) error {
	if len(headers) > maxRSSFeedHeaders {
		return fmt.Errorf("%w: headers exceeds maximum of %d entries", ErrInvalidArgs, maxRSSFeedHeaders)
	}
	for k, v := range headers {
		if !isValidHTTPHeaderName(k) {
			return fmt.Errorf("%w: invalid header name", ErrInvalidArgs)
		}
		if hasAutomationASCIICtrl(v) {
			return fmt.Errorf("%w: header value contains control characters", ErrInvalidArgs)
		}
	}
	return nil
}

func validateCLIRSSRuleRegex(field, raw string) error {
	if raw == "" {
		return nil
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return fmt.Errorf("%w: %s contains NUL byte", ErrInvalidArgs, field)
	}
	if len(raw) > maxRSSRuleRegexBytes {
		return fmt.Errorf("%w: %s exceeds maximum length of %d bytes", ErrInvalidArgs, field, maxRSSRuleRegexBytes)
	}
	if _, err := regexp.Compile(raw); err != nil {
		return fmt.Errorf("%w: invalid %s: %s", ErrInvalidArgs, field, redact.Text(err.Error()))
	}
	return nil
}

func validateCLIRSSRuleMatchFields(fields []string) error {
	if len(fields) > maxRSSRuleMatchFields {
		return fmt.Errorf("%w: match_fields exceeds maximum of %d entries", ErrInvalidArgs, maxRSSRuleMatchFields)
	}
	for i, f := range fields {
		if f == "" || strings.TrimSpace(f) != f || hasAutomationASCIICtrl(f) {
			return fmt.Errorf("%w: match_fields[%d] must be non-empty, trimmed, and free of control characters", ErrInvalidArgs, i)
		}
	}
	return nil
}

func validateCLIRSSRuleSizeBounds(minBytes, maxBytes int64) error {
	if minBytes < 0 || maxBytes < 0 {
		return fmt.Errorf("%w: size bounds must be non-negative", ErrInvalidArgs)
	}
	if maxBytes > 0 && minBytes > maxBytes {
		return fmt.Errorf("%w: min_size_bytes must not exceed max_size_bytes", ErrInvalidArgs)
	}
	return nil
}

func validateCLIOptionalCategory(raw string) error {
	if raw == "" {
		return nil
	}
	_, err := parseCLICategoryName(raw)
	return err
}

func validateCLITagSliceCap(tags []string) error {
	if len(tags) > task.MaxTagsPerTask {
		return fmt.Errorf("%w: tags exceeds maximum of %d entries", ErrInvalidArgs, task.MaxTagsPerTask)
	}
	_, err := parseCLITagList(tags)
	return err
}

func validateCLICreateRSSFeedRequest(req *CreateRSSFeedRequest) error {
	if err := validateCLIRequiredTrimmedName(req.Name, "name"); err != nil {
		return err
	}
	if err := validateCLIRSSFeedURL(req.URL); err != nil {
		return err
	}
	if err := validateCLIRSSPollInterval(req.PollInterval); err != nil {
		return err
	}
	if hasAutomationASCIICtrl(req.Cookie) {
		return fmt.Errorf("%w: cookie contains control characters", ErrInvalidArgs)
	}
	if err := validateCLIRSSFeedHeaders(req.Headers); err != nil {
		return err
	}
	if hasAutomationASCIICtrl(req.UserAgent) {
		return fmt.Errorf("%w: user_agent contains control characters", ErrInvalidArgs)
	}
	if err := validateCLIOptionalCategory(req.DefaultCategory); err != nil {
		return err
	}
	return validateCLITagSliceCap(req.DefaultTags)
}

func validateCLIPatchRSSFeedRequest(req *PatchRSSFeedRequest) error {
	if !hasCLIPatchRSSFeedField(req) {
		return fmt.Errorf("%w: at least one patch field must be provided", ErrInvalidArgs)
	}
	if req.ClearCookie && req.Cookie != nil {
		return fmt.Errorf("%w: cookie and clear_cookie are mutually exclusive", ErrInvalidArgs)
	}
	if req.ClearHeaders && req.Headers != nil {
		return fmt.Errorf("%w: headers and clear_headers are mutually exclusive", ErrInvalidArgs)
	}
	if req.Name != nil {
		if err := validateCLIRequiredTrimmedName(*req.Name, "name"); err != nil {
			return err
		}
	}
	if req.URL != nil {
		if err := validateCLIRSSFeedURL(*req.URL); err != nil {
			return err
		}
	}
	if req.PollInterval != nil {
		if err := validateCLIRSSPollInterval(*req.PollInterval); err != nil {
			return err
		}
	}
	if err := validateCLIPatchRSSFeedSecrets(req); err != nil {
		return err
	}
	if req.DefaultCategory != nil {
		if err := validateCLIOptionalCategory(*req.DefaultCategory); err != nil {
			return err
		}
	}
	if req.DefaultTags != nil {
		return validateCLITagSliceCap(*req.DefaultTags)
	}
	return nil
}

func validateCLIPatchRSSFeedSecrets(req *PatchRSSFeedRequest) error {
	if req.Cookie != nil {
		if strings.TrimSpace(*req.Cookie) == "" {
			return fmt.Errorf("%w: cookie must not be empty; use clear_cookie to clear", ErrInvalidArgs)
		}
		if hasAutomationASCIICtrl(*req.Cookie) {
			return fmt.Errorf("%w: cookie contains control characters", ErrInvalidArgs)
		}
	}
	if req.Headers != nil {
		if err := validateCLIRSSFeedHeaders(*req.Headers); err != nil {
			return err
		}
	}
	if req.UserAgent != nil && hasAutomationASCIICtrl(*req.UserAgent) {
		return fmt.Errorf("%w: user_agent contains control characters", ErrInvalidArgs)
	}
	return nil
}

func hasCLIPatchRSSFeedField(req *PatchRSSFeedRequest) bool {
	return req.Name != nil || req.URL != nil || req.Enabled != nil || req.PollInterval != nil ||
		req.Cookie != nil || req.ClearCookie || req.Headers != nil || req.ClearHeaders ||
		req.UserAgent != nil || req.Backfill != nil || req.DefaultCategory != nil || req.DefaultTags != nil
}

func validateCLICreateRSSRuleRequest(req *CreateRSSRuleRequest, requireName bool) error {
	if requireName || req.Name != "" {
		if err := validateCLIRequiredTrimmedName(req.Name, "name"); err != nil {
			return err
		}
	}
	for i, fid := range req.FeedIDs {
		if err := validateCLIAutomationIdent(fid, fmt.Sprintf("feed_ids[%d]", i)); err != nil {
			return err
		}
	}
	if err := validateCLIRSSRuleRegex("include_regex", req.IncludeRegex); err != nil {
		return err
	}
	if err := validateCLIRSSRuleRegex("exclude_regex", req.ExcludeRegex); err != nil {
		return err
	}
	if err := validateCLIRSSRuleMatchFields(req.MatchFields); err != nil {
		return err
	}
	if err := validateCLIRSSRuleSizeBounds(req.MinSizeBytes, req.MaxSizeBytes); err != nil {
		return err
	}
	if strings.IndexByte(req.EpisodeFilter, 0) >= 0 {
		return fmt.Errorf("%w: episode_filter contains NUL byte", ErrInvalidArgs)
	}
	if err := validateCLIOptionalCategory(req.Category); err != nil {
		return err
	}
	if err := validateCLITagSliceCap(req.Tags); err != nil {
		return err
	}
	if hasAutomationASCIICtrl(req.SaveDir) {
		return fmt.Errorf("%w: save_dir contains control characters", ErrInvalidArgs)
	}
	if req.MaxDownloadsPerPoll < 0 {
		return fmt.Errorf("%w: max_downloads_per_poll must be non-negative", ErrInvalidArgs)
	}
	return nil
}

func validateCLIPatchRSSRuleRequest(req *PatchRSSRuleRequest) error {
	if !hasCLIPatchRSSRuleField(req) {
		return fmt.Errorf("%w: at least one patch field must be provided", ErrInvalidArgs)
	}
	if req.Name != nil {
		if err := validateCLIRequiredTrimmedName(*req.Name, "name"); err != nil {
			return err
		}
	}
	if req.FeedIDs != nil {
		for i, fid := range *req.FeedIDs {
			if err := validateCLIAutomationIdent(fid, fmt.Sprintf("feed_ids[%d]", i)); err != nil {
				return err
			}
		}
	}
	if req.IncludeRegex != nil {
		if err := validateCLIRSSRuleRegex("include_regex", *req.IncludeRegex); err != nil {
			return err
		}
	}
	if req.ExcludeRegex != nil {
		if err := validateCLIRSSRuleRegex("exclude_regex", *req.ExcludeRegex); err != nil {
			return err
		}
	}
	if req.MatchFields != nil {
		if err := validateCLIRSSRuleMatchFields(*req.MatchFields); err != nil {
			return err
		}
	}
	return validateCLIPatchRSSRuleBoundsAndTarget(req)
}

func validateCLIPatchRSSRuleBoundsAndTarget(req *PatchRSSRuleRequest) error {
	if req.MinSizeBytes != nil && *req.MinSizeBytes < 0 {
		return fmt.Errorf("%w: min_size_bytes must be non-negative", ErrInvalidArgs)
	}
	if req.MaxSizeBytes != nil && *req.MaxSizeBytes < 0 {
		return fmt.Errorf("%w: max_size_bytes must be non-negative", ErrInvalidArgs)
	}
	if req.MinSizeBytes != nil && req.MaxSizeBytes != nil && *req.MaxSizeBytes > 0 && *req.MinSizeBytes > *req.MaxSizeBytes {
		return fmt.Errorf("%w: min_size_bytes must not exceed max_size_bytes", ErrInvalidArgs)
	}
	if req.MaxDownloadsPerPoll != nil && *req.MaxDownloadsPerPoll < 0 {
		return fmt.Errorf("%w: max_downloads_per_poll must be non-negative", ErrInvalidArgs)
	}
	if req.EpisodeFilter != nil && strings.IndexByte(*req.EpisodeFilter, 0) >= 0 {
		return fmt.Errorf("%w: episode_filter contains NUL byte", ErrInvalidArgs)
	}
	if req.Category != nil {
		if err := validateCLIOptionalCategory(*req.Category); err != nil {
			return err
		}
	}
	if req.Tags != nil {
		if err := validateCLITagSliceCap(*req.Tags); err != nil {
			return err
		}
	}
	if req.SaveDir != nil && hasAutomationASCIICtrl(*req.SaveDir) {
		return fmt.Errorf("%w: save_dir contains control characters", ErrInvalidArgs)
	}
	return nil
}

func hasCLIPatchRSSRuleField(req *PatchRSSRuleRequest) bool {
	return req.Name != nil || req.Enabled != nil || req.Priority != nil || req.FeedIDs != nil ||
		req.IncludeRegex != nil || req.ExcludeRegex != nil || req.CaseSensitive != nil ||
		req.MatchFields != nil || req.MinSizeBytes != nil || req.MaxSizeBytes != nil ||
		req.EpisodeFilter != nil || req.SmartEpisode != nil || req.Category != nil ||
		req.AutoCreateCategory != nil || req.Tags != nil || req.SaveDir != nil ||
		req.Paused != nil || req.StopOnMatch != nil || req.MaxDownloadsPerPoll != nil
}

func validateCLITestRSSRuleRequest(req *TestRSSRuleRequest) error {
	hasRuleID := req.RuleID != ""
	hasDraft := req.Rule != nil
	if hasRuleID == hasDraft {
		return fmt.Errorf("%w: provide exactly one of rule_id or draft rule", ErrInvalidArgs)
	}
	if hasRuleID {
		if err := validateCLIAutomationIdent(req.RuleID, "rule_id"); err != nil {
			return err
		}
	} else if err := validateCLICreateRSSRuleRequest(req.Rule, false); err != nil {
		return err
	}

	hasFeedID := req.FeedID != ""
	hasSamples := len(req.SampleItems) > 0
	if hasFeedID == hasSamples {
		return fmt.Errorf("%w: provide exactly one of feed_id or non-empty sample_items", ErrInvalidArgs)
	}
	if hasFeedID {
		return validateCLIAutomationIdent(req.FeedID, "feed_id")
	}
	return validateCLITestSampleItems(req.SampleItems)
}

func validateCLITestSampleItems(items []TestRSSRuleSampleItem) error {
	if len(items) > maxTestRSSRuleSampleItems {
		return fmt.Errorf("%w: sample_items exceeds maximum of %d", ErrInvalidArgs, maxTestRSSRuleSampleItems)
	}
	for i, item := range items {
		if strings.IndexByte(item.Title, 0) >= 0 || strings.IndexByte(item.Description, 0) >= 0 {
			return fmt.Errorf("%w: sample_items[%d] contains NUL byte", ErrInvalidArgs, i)
		}
		if hasAutomationASCIICtrl(item.GUID) || hasAutomationASCIICtrl(item.Link) ||
			hasAutomationASCIICtrl(item.DownloadURL) || hasAutomationASCIICtrl(item.InfoHash) ||
			hasAutomationASCIICtrl(item.PublishedAt) {
			return fmt.Errorf("%w: sample_items[%d] contains control characters", ErrInvalidArgs, i)
		}
		if item.SizeBytes < 0 {
			return fmt.Errorf("%w: sample_items[%d].size_bytes must be non-negative", ErrInvalidArgs, i)
		}
	}
	return nil
}

// parseCLIByteSize parses byte quantities accepted by option.ParseByteSize (e.g. 0, 1024, 500K, 100M, 10G)
// as well as IEC binary suffixes (B, KiB, MiB, GiB, TiB, T).
func parseCLIByteSize(raw string) (int64, error) {
	if hasAutomationASCIICtrl(raw) {
		return 0, errors.New("byte size must not contain control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("byte size must not be empty")
	}
	if bs, err := option.ParseByteSize(trimmed); err == nil {
		return bs.Bytes(), nil
	}
	lower := strings.ToLower(trimmed)
	for _, entry := range []struct {
		suffix string
		mapped string
	}{
		{"kib", "K"},
		{"mib", "M"},
		{"gib", "G"},
	} {
		if strings.HasSuffix(lower, entry.suffix) {
			digits := trimmed[:len(trimmed)-len(entry.suffix)]
			if !isAllASCIIDigits(digits) {
				return 0, fmt.Errorf("invalid byte size %q", redactFlagError(raw))
			}
			bs, err := option.ParseByteSize(digits + entry.mapped)
			if err != nil {
				return 0, err
			}
			return bs.Bytes(), nil
		}
	}
	return parseCLIByteSizeExtended(trimmed, lower, raw)
}

func parseCLIByteSizeExtended(trimmed, lower, raw string) (int64, error) {
	if strings.HasSuffix(lower, "tib") || strings.HasSuffix(lower, "t") {
		sufLen := 1
		if strings.HasSuffix(lower, "tib") {
			sufLen = 3
		}
		digits := trimmed[:len(trimmed)-sufLen]
		if !isAllASCIIDigits(digits) {
			return 0, fmt.Errorf("invalid byte size %q", redactFlagError(raw))
		}
		bs, err := option.ParseByteSize(digits)
		if err != nil {
			return 0, err
		}
		if bs.Bytes() > math.MaxInt64/option.TiB {
			return 0, fmt.Errorf("byte size %q overflows int64", redactFlagError(raw))
		}
		return bs.Bytes() * option.TiB, nil
	}
	if strings.HasSuffix(lower, "b") {
		digits := trimmed[:len(trimmed)-1]
		if !isAllASCIIDigits(digits) {
			return 0, fmt.Errorf("invalid byte size %q", redactFlagError(raw))
		}
		bs, err := option.ParseByteSize(digits)
		if err != nil {
			return 0, err
		}
		return bs.Bytes(), nil
	}
	return 0, fmt.Errorf("invalid byte size %q (expected integer or K/M/G/T/KiB/MiB/GiB/TiB suffix)", redactFlagError(raw))
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
