package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

func RenderWatchStatus(w io.Writer, status WatchStatusDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s (watch: %s)\n",
		styler.Muted("Automation: "),
		formatEnabledBadge(status.Enabled, styler),
		formatEnabledBadge(status.WatchEnabled, styler),
	)
	fmt.Fprintf(&b, "%s  poll %s | settle %s | max file %s | active dirs %d\n",
		styler.Muted("Settings:   "),
		defaultDash(sanitizeAutomationDisplayText(status.PollInterval)),
		defaultDash(sanitizeAutomationDisplayText(status.SettleDelay)),
		FormatBytes(max(status.MaxFileSizeBytes, 0)),
		status.ActiveDirs,
	)
	fmt.Fprintf(&b, "%s  scans %d | enqueued %d | duplicate %d | errors %d\n",
		styler.Muted("Totals:     "),
		status.ScansTotal, status.EnqueuedTotal, status.DuplicateTotal, status.ErrorTotal,
	)
	if last := sanitizeAutomationDisplayText(status.LastScanAt); last != "" {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Last Scan:  "), last)
	}
	b.WriteByte('\n')
	writeWatchDirsTable(&b, status.Dirs, styler)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeWatchDirsTable(b *strings.Builder, dirs []WatchDirStatusDTO, styler termstyle.Styler) {
	fmt.Fprintf(b, "%s\n", styler.Bold(fmt.Sprintf("Watch Directories (%d):", len(dirs))))
	if len(dirs) == 0 {
		fmt.Fprintf(b, "  %s\n", styler.Muted("No watch directories configured."))
		return
	}
	const colID, colState, colCat, colCounts, colPath = 16, 9, 14, 22, 28
	header := padRight("ID", colID) + " " +
		padRight("STATE", colState) + " " +
		padRight("CATEGORY", colCat) + " " +
		padRight("ENQ/DUP/ERR/PEND", colCounts) + " " +
		padRight("PATH", colPath) + " LAST ERROR"
	fmt.Fprintf(b, "%s\n", styler.Bold(header))
	for _, d := range dirs {
		counts := fmt.Sprintf("%d/%d/%d/%d", d.EnqueuedTotal, d.DuplicateTotal, d.ErrorTotal, d.PendingFiles)
		cat := defaultDash(sanitizeAutomationDisplayText(d.Category))
		if d.MapSubdirsToCategory {
			cat = cat + " (subdirs)"
		}
		errCell := styler.Muted("-")
		if e := sanitizeAutomationDisplayText(d.LastError); e != "" {
			errCell = styler.Error(e)
		}
		fmt.Fprintf(b, "%s %s %s %s %s %s\n",
			padRight(styler.Bold(defaultDash(sanitizeAutomationDisplayText(d.ID))), colID),
			padRight(formatEnabledBadge(d.Enabled, styler), colState),
			padRight(cat, colCat),
			padRight(counts, colCounts),
			padRight(defaultDash(sanitizeAutomationDisplayText(d.Path)), colPath),
			errCell,
		)
	}
}

func RenderWatchScanResult(w io.Writer, res WatchScanResultDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	scope := "all watch directories"
	if id := sanitizeAutomationDisplayText(res.WatchID); id != "" {
		scope = "watch directory " + styler.Bold(id)
	}
	fmt.Fprintf(&b, "%s %s (dirs: %d, seen: %d, pending: %d, enqueued: %d, dup: %d, partial: %d, err: %d, tasks: %d)\n",
		styler.Success("Scanned"), scope,
		res.DirsScanned, res.FilesSeen, res.FilesPending, res.FilesEnqueued,
		res.FilesDuplicate, res.FilesPartial, res.FilesError, res.TasksEnqueued,
	)
	if len(res.TaskIDs) > 0 {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Task IDs:   "), strings.Join(sanitizeDisplaySlice(res.TaskIDs), ", "))
	}
	if len(res.Errors) > 0 {
		fmt.Fprintf(&b, "%s\n", styler.Error("Errors:"))
		for _, e := range res.Errors {
			fmt.Fprintf(&b, "  - %s\n", styler.Error(sanitizeAutomationDisplayText(e)))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderWatchHistory(w io.Writer, page WatchHistoryPageDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(page.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No watch history entries found."))
		return err
	}
	const colWatch, colKind, colStatus, colCounts, colCat, colPath = 14, 9, 10, 12, 14, 28
	var b strings.Builder
	header := padRight("WATCH", colWatch) + " " +
		padRight("KIND", colKind) + " " +
		padRight("STATUS", colStatus) + " " +
		padRight("ENQ/DUP/ERR", colCounts) + " " +
		padRight("CATEGORY", colCat) + " " +
		padRight("FILE", colPath) + " PROCESSED"
	b.WriteString(styler.Bold(header) + "\n")
	for _, item := range page.Items {
		counts := fmt.Sprintf("%d/%d/%d", item.EnqueuedCount, item.DuplicateCount, item.ErrorCount)
		b.WriteString(padRight(defaultDash(sanitizeAutomationDisplayText(item.WatchID)), colWatch) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.Kind)), colKind) + " " +
			padRight(formatAutomationStatusBadge(item.Status, styler), colStatus) + " " +
			padRight(counts, colCounts) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.Category)), colCat) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.RelPath)), colPath) + " " +
			styler.Muted(defaultDash(sanitizeAutomationDisplayText(item.ProcessedAt))) + "\n")
		if errMsg := sanitizeAutomationDisplayText(item.ErrorMessage); errMsg != "" {
			fmt.Fprintf(&b, "  %s %s\n", styler.Error("error:"), errMsg)
		}
	}
	writePaginationFooter(&b, int64(len(page.Items)), page.Total, page.Offset, "history entries", styler)
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSFeedList(w io.Writer, list RSSFeedListResponse, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(list.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No RSS feeds found."))
		return err
	}
	const colID, colName, colState, colInterval, colItems, colCat = 14, 18, 9, 10, 6, 14
	var b strings.Builder
	header := padRight("ID", colID) + " " +
		padRight("NAME", colName) + " " +
		padRight("STATE", colState) + " " +
		padRight("INTERVAL", colInterval) + " " +
		padLeft("ITEMS", colItems) + " " +
		padRight("CATEGORY", colCat) + " URL"
	b.WriteString(styler.Bold(header) + "\n")
	for _, f := range list.Items {
		urlStr := defaultDash(sanitizeAutomationDisplayURL(f.URL))
		if errMsg := sanitizeAutomationDisplayText(f.LastError); errMsg != "" {
			urlStr += " " + styler.Error("[err: "+errMsg+"]")
		}
		b.WriteString(padRight(styler.Muted(defaultDash(sanitizeAutomationDisplayText(f.ID))), colID) + " " +
			padRight(styler.Bold(defaultDash(sanitizeAutomationDisplayText(f.Name))), colName) + " " +
			padRight(formatEnabledBadge(f.Enabled, styler), colState) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(f.PollInterval)), colInterval) + " " +
			padLeft(strconv.Itoa(f.LastItemCount), colItems) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(f.DefaultCategory)), colCat) + " " +
			urlStr + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSFeedDetail(w io.Writer, feed RSSFeedDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s (%s)\n", styler.Bold("RSS Feed:"), sanitizeAutomationDisplayText(feed.Name), styler.Muted(sanitizeAutomationDisplayText(feed.ID)))
	for _, row := range [][2]string{
		{"State:        ", formatEnabledBadge(feed.Enabled, styler)},
		{"URL:          ", defaultDash(sanitizeAutomationDisplayURL(feed.URL))},
		{"Interval:     ", defaultDash(sanitizeAutomationDisplayText(feed.PollInterval))},
		{"Has Cookie:   ", strconv.FormatBool(feed.HasCookie)},
		{"User-Agent:   ", defaultDash(sanitizeAutomationDisplayText(feed.UserAgent))},
		{"Backfill:     ", strconv.FormatBool(feed.Backfill)},
		{"Category:     ", defaultDash(sanitizeAutomationDisplayText(feed.DefaultCategory))},
		{"Tags:         ", joinOrDash(sanitizeDisplaySlice(feed.DefaultTags))},
		{"Seeded:       ", strconv.FormatBool(feed.Seeded)},
		{"Last Items:   ", strconv.Itoa(feed.LastItemCount)},
		{"Failures:     ", strconv.Itoa(feed.ConsecutiveFailures)},
		{"Last Success: ", defaultDash(sanitizeAutomationDisplayText(feed.LastSuccessAt))},
		{"Next Poll:    ", defaultDash(sanitizeAutomationDisplayText(feed.NextPollAt))},
	} {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted(row[0]), row[1])
	}
	if len(feed.Headers) > 0 {
		fmt.Fprintf(&b, "%s\n", styler.Bold("Headers:"))
		for _, k := range slices.Sorted(maps.Keys(feed.Headers)) {
			fmt.Fprintf(&b, "  %s: %s\n", sanitizeAutomationDisplayText(k), sanitizeAutomationDisplayText(redact.HeaderValue(k, feed.Headers[k])))
		}
	}
	if errMsg := sanitizeAutomationDisplayText(feed.LastError); errMsg != "" {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Last Error:   "), styler.Error(errMsg))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSRefreshSummary(w io.Writer, s RSSRefreshSummaryDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	label := sanitizeAutomationDisplayText(s.FeedName)
	if label == "" {
		label = sanitizeAutomationDisplayText(s.FeedID)
	}
	switch {
	case sanitizeAutomationDisplayText(s.Error) != "":
		fmt.Fprintf(&b, "%s %s: %s\n", styler.Error("Failed"), styler.Bold(defaultDash(label)), styler.Error(sanitizeAutomationDisplayText(s.Error)))
	case s.NotModified:
		fmt.Fprintf(&b, "%s %s (not modified)\n", styler.Muted("Unchanged"), styler.Bold(defaultDash(label)))
	default:
		fmt.Fprintf(&b, "%s %s (fetched: %d, enqueued: %d, seeded: %d, dup: %d, ep-dup: %d, filtered: %d, err: %d)\n",
			styler.Success("Refreshed"), styler.Bold(defaultDash(label)),
			s.ItemsFetched, s.ItemsEnqueued, s.ItemsSeeded, s.ItemsDuplicate,
			s.ItemsEpisodeDup, s.ItemsFiltered, s.ItemsError,
		)
	}
	if len(s.TaskIDs) > 0 {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Task IDs:  "), strings.Join(sanitizeDisplaySlice(s.TaskIDs), ", "))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSRefreshAll(w io.Writer, res RSSRefreshAllDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (feeds: %d, ok: %d, not modified: %d, errors: %d, enqueued: %d)\n",
		styler.Success("Refreshed RSS feeds"),
		res.FeedsTotal, res.FeedsOK, res.FeedsNotModified, res.FeedsError, res.ItemsEnqueued,
	)
	for _, r := range res.Results {
		b.WriteString("  ")
		if err := RenderRSSRefreshSummary(&b, r, styler); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSRuleList(w io.Writer, list RSSRuleListResponse, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(list.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No RSS rules found."))
		return err
	}
	const colID, colPrio, colState, colName, colCat, colHits = 14, 5, 9, 20, 14, 7
	var b strings.Builder
	header := padRight("ID", colID) + " " +
		padLeft("PRIO", colPrio) + " " +
		padRight("STATE", colState) + " " +
		padRight("NAME", colName) + " " +
		padRight("CATEGORY", colCat) + " " +
		padLeft("MATCHED", colHits) + " INCLUDE"
	b.WriteString(styler.Bold(header) + "\n")
	for _, r := range list.Items {
		b.WriteString(padRight(styler.Muted(defaultDash(sanitizeAutomationDisplayText(r.ID))), colID) + " " +
			padLeft(strconv.Itoa(r.Priority), colPrio) + " " +
			padRight(formatEnabledBadge(r.Enabled, styler), colState) + " " +
			padRight(styler.Bold(defaultDash(sanitizeAutomationDisplayText(r.Name))), colName) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(r.Category)), colCat) + " " +
			padLeft(strconv.FormatInt(r.MatchedCount, 10), colHits) + " " +
			defaultDash(sanitizeAutomationDisplayText(r.IncludeRegex)) + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSRuleDetail(w io.Writer, rule RSSRuleDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s (%s)\n", styler.Bold("RSS Rule:"), sanitizeAutomationDisplayText(rule.Name), styler.Muted(sanitizeAutomationDisplayText(rule.ID)))
	sizeBounds := formatSizeRange(rule.MinSizeBytes, rule.MaxSizeBytes)
	for _, row := range [][2]string{
		{"State:          ", formatEnabledBadge(rule.Enabled, styler)},
		{"Priority:       ", strconv.Itoa(rule.Priority)},
		{"Feeds:          ", joinOrDash(sanitizeDisplaySlice(rule.FeedIDs))},
		{"Include Regex:  ", defaultDash(sanitizeAutomationDisplayText(rule.IncludeRegex))},
		{"Exclude Regex:  ", defaultDash(sanitizeAutomationDisplayText(rule.ExcludeRegex))},
		{"Case Sensitive: ", strconv.FormatBool(rule.CaseSensitive)},
		{"Match Fields:   ", joinOrDash(sanitizeDisplaySlice(rule.MatchFields))},
		{"Size Bounds:    ", sizeBounds},
		{"Episode Filter: ", defaultDash(sanitizeAutomationDisplayText(rule.EpisodeFilter))},
		{"Smart Episode:  ", strconv.FormatBool(rule.SmartEpisode)},
		{"Category:       ", defaultDash(sanitizeAutomationDisplayText(rule.Category))},
		{"Auto-Create:    ", strconv.FormatBool(rule.AutoCreateCategory)},
		{"Tags:           ", joinOrDash(sanitizeDisplaySlice(rule.Tags))},
		{"Save Dir:       ", defaultDash(sanitizeAutomationDisplayText(rule.SaveDir))},
		{"Paused:         ", strconv.FormatBool(rule.Paused)},
		{"Stop On Match:  ", strconv.FormatBool(rule.StopOnMatch)},
		{"Max Per Poll:   ", strconv.Itoa(rule.MaxDownloadsPerPoll)},
		{"Matched Count:  ", strconv.FormatInt(rule.MatchedCount, 10)},
	} {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted(row[0]), row[1])
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSRuleTest(w io.Writer, res TestRSSRuleResponse, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  matched %d / %d item(s)\n", styler.Bold("Dry-Run Result:"), res.MatchedItems, res.TotalItems)
	if len(res.Items) == 0 {
		fmt.Fprintf(&b, "  %s\n", styler.Muted("No items evaluated."))
		_, err := io.WriteString(w, b.String())
		return err
	}
	const colVerdict, colDedup, colEp, colCat = 8, 12, 14, 14
	header := padRight("MATCH", colVerdict) + " " +
		padRight("DEDUP", colDedup) + " " +
		padRight("EPISODES", colEp) + " " +
		padRight("CATEGORY", colCat) + " TITLE"
	b.WriteString(styler.Bold(header) + "\n")
	for _, item := range res.Items {
		verdict := styler.Muted("SKIP")
		if item.Matched {
			verdict = styler.Success("MATCH")
		}
		dedup := defaultDash(sanitizeAutomationDisplayText(item.DedupStatus))
		if item.DedupStatus != "" {
			dedup = formatAutomationStatusBadge(item.DedupStatus, styler)
		}
		title := defaultDash(sanitizeAutomationDisplayText(item.Title))
		if reason := sanitizeAutomationDisplayText(item.Reason); reason != "" {
			title += " " + styler.Muted("("+reason+")")
		}
		b.WriteString(padRight(verdict, colVerdict) + " " +
			padRight(dedup, colDedup) + " " +
			padRight(joinOrDash(sanitizeDisplaySlice(item.EpisodeKeys)), colEp) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.Category)), colCat) + " " +
			title + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderRSSRuleEpisodesReset(w io.Writer, res ResetRSSEpisodesResponse, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	_, err := fmt.Fprintf(w, "%s episode history for rule %s (%d record(s) removed)\n",
		styler.Success("Reset"),
		styler.Bold(defaultDash(sanitizeAutomationDisplayText(res.RuleID))),
		res.Deleted,
	)
	return err
}

func RenderRSSItems(w io.Writer, page RSSItemsPageDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(page.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No RSS items found."))
		return err
	}
	const colStatus, colFeed, colRule, colEp, colID, colSize = 12, 12, 12, 10, 10, 10
	var b strings.Builder
	header := padRight("STATUS", colStatus) + " " +
		padRight("FEED", colFeed) + " " +
		padRight("RULE", colRule) + " " +
		padRight("EPISODE", colEp) + " " +
		padRight("ID", colID) + " " +
		padLeft("SIZE", colSize) + "  TITLE"
	b.WriteString(styler.Bold(header) + "\n")
	for _, item := range page.Items {
		taskID := "-"
		if item.TaskID != "" {
			taskID = ShortTaskID(sanitizeAutomationDisplayText(item.TaskID))
		}
		sizeStr := "-"
		if item.SizeBytes > 0 {
			sizeStr = FormatBytes(item.SizeBytes)
		}
		b.WriteString(padRight(formatAutomationStatusBadge(item.Status, styler), colStatus) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.FeedID)), colFeed) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.RuleID)), colRule) + " " +
			padRight(defaultDash(sanitizeAutomationDisplayText(item.EpisodeKey)), colEp) + " " +
			padRight(styler.Muted(taskID), colID) + " " +
			padLeft(sizeStr, colSize) + "  " +
			defaultDash(sanitizeAutomationDisplayText(item.Title)) + "\n")
		if errMsg := sanitizeAutomationDisplayText(item.ErrorMessage); errMsg != "" {
			fmt.Fprintf(&b, "  %s %s\n", styler.Error("error:"), errMsg)
		}
	}
	writePaginationFooter(&b, int64(len(page.Items)), page.Total, page.Offset, "RSS items", styler)
	_, err := io.WriteString(w, b.String())
	return err
}

func formatEnabledBadge(enabled bool, styler termstyle.Styler) string {
	if enabled {
		return styler.Success("enabled")
	}
	return styler.Muted("disabled")
}

func formatAutomationStatusBadge(raw string, styler termstyle.Styler) string {
	st := strings.ToLower(sanitizeAutomationDisplayText(raw))
	switch st {
	case "enqueued":
		return styler.Success(st)
	case "duplicate", "episode_dup", "partial":
		return styler.Warn(st)
	case "error":
		return styler.Error(st)
	case "seeded", "filtered":
		return styler.Muted(st)
	case "":
		return styler.Muted("-")
	default:
		return styler.Info(st)
	}
}

func formatSizeRange(minBytes, maxBytes int64) string {
	if minBytes <= 0 && maxBytes <= 0 {
		return "-"
	}
	minStr := "0"
	if minBytes > 0 {
		minStr = FormatBytes(minBytes)
	}
	maxStr := "unlimited"
	if maxBytes > 0 {
		maxStr = FormatBytes(maxBytes)
	}
	return minStr + " .. " + maxStr
}

func writePaginationFooter(b *strings.Builder, shown, total int64, offset int, noun string, styler termstyle.Styler) {
	if total > shown || offset > 0 {
		fmt.Fprintf(b, "%s\n", styler.Muted(fmt.Sprintf("Showing %d of %d %s (offset %d)", shown, total, noun, offset)))
	}
}

func joinOrDash(items []string) string {
	if len(items) == 0 {
		return "-"
	}
	return strings.Join(items, ", ")
}

func sanitizeDisplaySlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		clean := sanitizeAutomationDisplayText(s)
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func sanitizeAutomationDisplayText(raw string) string {
	if raw == "" {
		return ""
	}
	clean := termstyle.StripANSI(redact.Text(raw))
	clean = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, clean)
	return strings.TrimSpace(clean)
}

func sanitizeAutomationDisplayURL(raw string) string {
	if raw == "" {
		return ""
	}
	clean := termstyle.StripANSI(redact.URL(raw))
	clean = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, clean)
	return strings.TrimSpace(clean)
}
