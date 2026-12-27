package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

func seedV4Database(t *testing.T, ctx context.Context, statePath string, v1At, v2At, v3At, v4At int64) {
	t.Helper()
	dbPath := filepath.Join(statePath, DefaultDBName)
	writer, err := openWriterPool(ctx, dbPath, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("openWriterPool: %v", err)
	}
	defer func() {
		if cErr := writer.Close(); cErr != nil {
			t.Errorf("close v4 writer: %v", cErr)
		}
	}()
	if _, err := writer.ExecContext(ctx, createSchemaMigrationsQ); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	migs := []struct {
		ver  int
		path string
		at   int64
	}{
		{1, "migrations/001_init.sql", v1At},
		{2, "migrations/002_runtime_config.sql", v2At},
		{3, "migrations/003_bt_anti_leech_bans.sql", v3At},
		{4, "migrations/004_categories_tags.sql", v4At},
	}
	for _, m := range migs {
		raw, err := fs.ReadFile(migrationsFS, m.path)
		if err != nil {
			t.Fatalf("read %s: %v", m.path, err)
		}
		if _, err := writer.ExecContext(ctx, string(raw)); err != nil {
			t.Fatalf("exec %s: %v", m.path, err)
		}
		if _, err := writer.ExecContext(ctx, insertAppliedMigrationQ, m.ver, m.at); err != nil {
			t.Fatalf("record migration %d: %v", m.ver, err)
		}
	}
	if _, err := writer.ExecContext(ctx, insertCategoryQ, "anime", `{}`, v4At, v4At); err != nil {
		t.Fatalf("seed v4 category: %v", err)
	}
}

func makeSampleRSSFeed(id, name string, now time.Time) RSSFeedRecord {
	return RSSFeedRecord{
		ID:              id,
		Name:            name,
		URL:             "https://tracker.example.test/rss?passkey=secret-token",
		Enabled:         true,
		PollIntervalMs:  900_000,
		Cookie:          "uid=42; pass=abc",
		HeadersJSON:     `{"X-Client":"Kakera"}`,
		UserAgent:       "Kakera/1.0",
		Backfill:        false,
		DefaultCategory: "anime",
		DefaultTagsJSON: `["hd","sub"]`,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
}

func makeSampleRSSRule(id, name string, priority int, now time.Time) RSSRuleRecord {
	return RSSRuleRecord{
		ID:                  id,
		Name:                name,
		Enabled:             true,
		Priority:            priority,
		FeedIDsJSON:         `["feed-1"]`,
		IncludeRegex:        `(?i)1080p`,
		ExcludeRegex:        `CAM|TS`,
		CaseSensitive:       false,
		MatchFieldsJSON:     `["title","description"]`,
		MinSizeBytes:        100 << 20,
		MaxSizeBytes:        8 << 30,
		EpisodeFilter:       `S01E01-S01E12`,
		SmartEpisode:        true,
		Category:            "anime",
		AutoCreateCategory:  false,
		TagsJSON:            `["1080p"]`,
		SaveDir:             "anime/season1",
		Paused:              false,
		StopOnMatch:         true,
		MaxDownloadsPerPoll: 5,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
}

func TestAutomationMigrationUpgradeFromV4AndIdempotency(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := t.TempDir()
	const (
		v1At = int64(1_700_000_000_000)
		v2At = int64(1_710_000_000_000)
		v3At = int64(1_720_000_000_000)
		v4At = int64(1_730_000_000_000)
	)
	seedV4Database(t, ctx, statePath, v1At, v2At, v3At, v4At)

	st1 := openTestStore(t, statePath, "")
	versions := readMigrationVersions(t, ctx, st1.reader)
	if len(versions) != 5 || versions[1] != v1At || versions[2] != v2At || versions[3] != v3At || versions[4] != v4At || versions[5] <= 0 {
		t.Fatalf("schema_migrations after v4->v5 upgrade = %v", versions)
	}
	v5At := versions[5]

	assertAutomationSchemaAndReadOnly(t, ctx, st1)

	cat, err := st1.GetCategory(ctx, mustCategoryName(t, "anime"))
	if err != nil || cat.Name.String() != "anime" {
		t.Fatalf("pre-existing v4 category lost after upgrade: (%v, %v)", cat, err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close after upgrade: %v", err)
	}

	st2 := openTestStore(t, statePath, "")
	versions2 := readMigrationVersions(t, ctx, st2.reader)
	if !maps.Equal(versions2, map[int]int64{1: v1At, 2: v2At, 3: v3At, 4: v4At, 5: v5At}) {
		t.Fatalf("schema_migrations after reopen = %v", versions2)
	}
}

func assertAutomationSchemaAndReadOnly(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	expectedTables := map[string][]string{
		"rss_feeds": {
			"id:TEXT:nn=0:pk=1", "name:TEXT:nn=1:pk=0", "url:TEXT:nn=1:pk=0",
			"enabled:INTEGER:nn=1:pk=0", "poll_interval_ms:INTEGER:nn=1:pk=0",
			"cookie:TEXT:nn=1:pk=0", "headers_json:TEXT:nn=1:pk=0",
			"user_agent:TEXT:nn=1:pk=0", "backfill:INTEGER:nn=1:pk=0",
			"default_category:TEXT:nn=1:pk=0", "default_tags_json:TEXT:nn=1:pk=0",
			"etag:TEXT:nn=1:pk=0", "last_modified:TEXT:nn=1:pk=0",
			"seeded:INTEGER:nn=1:pk=0", "consecutive_failures:INTEGER:nn=1:pk=0",
			"last_attempt_at:INTEGER:nn=1:pk=0", "last_success_at:INTEGER:nn=1:pk=0",
			"next_poll_at:INTEGER:nn=1:pk=0", "last_error:TEXT:nn=1:pk=0",
			"last_item_count:INTEGER:nn=1:pk=0", "created_at:INTEGER:nn=1:pk=0",
			"updated_at:INTEGER:nn=1:pk=0",
		},
		"rss_rules": {
			"id:TEXT:nn=0:pk=1", "name:TEXT:nn=1:pk=0", "enabled:INTEGER:nn=1:pk=0",
			"priority:INTEGER:nn=1:pk=0", "feed_ids_json:TEXT:nn=1:pk=0",
			"include_regex:TEXT:nn=1:pk=0", "exclude_regex:TEXT:nn=1:pk=0",
			"case_sensitive:INTEGER:nn=1:pk=0", "match_fields_json:TEXT:nn=1:pk=0",
			"min_size_bytes:INTEGER:nn=1:pk=0", "max_size_bytes:INTEGER:nn=1:pk=0",
			"episode_filter:TEXT:nn=1:pk=0", "smart_episode:INTEGER:nn=1:pk=0",
			"category:TEXT:nn=1:pk=0", "auto_create_category:INTEGER:nn=1:pk=0",
			"tags_json:TEXT:nn=1:pk=0", "save_dir:TEXT:nn=1:pk=0",
			"paused:INTEGER:nn=1:pk=0", "stop_on_match:INTEGER:nn=1:pk=0",
			"max_downloads_per_poll:INTEGER:nn=1:pk=0", "matched_count:INTEGER:nn=1:pk=0",
			"last_matched_at:INTEGER:nn=1:pk=0", "created_at:INTEGER:nn=1:pk=0",
			"updated_at:INTEGER:nn=1:pk=0",
		},
		"rss_seen_items": {
			"id:INTEGER:nn=0:pk=1", "feed_id:TEXT:nn=1:pk=0", "item_key:TEXT:nn=1:pk=0",
			"guid:TEXT:nn=1:pk=0", "link_hash:TEXT:nn=1:pk=0", "info_hash:TEXT:nn=1:pk=0",
			"episode_key:TEXT:nn=1:pk=0", "title:TEXT:nn=1:pk=0",
			"download_url_redacted:TEXT:nn=1:pk=0", "size_bytes:INTEGER:nn=1:pk=0",
			"published_at:INTEGER:nn=1:pk=0", "status:TEXT:nn=1:pk=0",
			"rule_id:TEXT:nn=1:pk=0", "task_gid:TEXT:nn=1:pk=0",
			"error_message:TEXT:nn=1:pk=0", "seen_at:INTEGER:nn=1:pk=0",
		},
		"rss_rule_episodes": {
			"rule_id:TEXT:nn=1:pk=1", "episode_key:TEXT:nn=1:pk=2",
			"title:TEXT:nn=1:pk=0", "task_gid:TEXT:nn=1:pk=0",
			"info_hash:TEXT:nn=1:pk=0", "created_at:INTEGER:nn=1:pk=0",
		},
		"watch_history": {
			"id:INTEGER:nn=0:pk=1", "watch_id:TEXT:nn=1:pk=0", "rel_path:TEXT:nn=1:pk=0",
			"content_sha256:TEXT:nn=1:pk=0", "file_size:INTEGER:nn=1:pk=0",
			"file_mtime_ms:INTEGER:nn=1:pk=0", "kind:TEXT:nn=1:pk=0",
			"status:TEXT:nn=1:pk=0", "enqueued_count:INTEGER:nn=1:pk=0",
			"duplicate_count:INTEGER:nn=1:pk=0", "error_count:INTEGER:nn=1:pk=0",
			"task_gids_json:TEXT:nn=1:pk=0", "category:TEXT:nn=1:pk=0",
			"error_message:TEXT:nn=1:pk=0", "processed_at:INTEGER:nn=1:pk=0",
		},
	}
	for tbl, wantCols := range expectedTables {
		if cols := readTableColumns(t, ctx, st.reader, tbl); !slices.Equal(cols, wantCols) {
			t.Fatalf("table %s schema = %v, want %v", tbl, cols, wantCols)
		}
		if _, err := st.reader.ExecContext(ctx, "DELETE FROM "+tbl); err == nil {
			t.Fatalf("reader pool must reject DELETE on %s", tbl)
		}
	}
	wantIndexes := []string{
		"idx_rss_rules_priority",
		"idx_rss_seen_feed_time",
		"idx_rss_seen_link_hash",
		"idx_rss_seen_info_hash",
		"idx_rss_seen_status_time",
		"idx_watch_history_lookup",
		"idx_watch_history_time",
	}
	for _, idx := range wantIndexes {
		var name string
		if err := st.reader.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil || name != idx {
			t.Fatalf("missing index %q: name=%q err=%v", idx, name, err)
		}
	}
}

func TestRSSFeedsCRUDPollStateAndConflicts(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state")
	st := openTestStore(t, statePath, "")

	if list, err := st.ListRSSFeeds(ctx); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("empty ListRSSFeeds = (%#v, %v), want non-nil empty", list, err)
	}
	if _, err := st.GetRSSFeed(ctx, "missing"); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("GetRSSFeed(missing) = %v, want ErrNotFound", err)
	}

	tz := time.FixedZone("UTC+8", 8*3600)
	t0 := time.Date(2026, time.September, 1, 18, 0, 0, 123_999_000, tz)
	t0UTC := time.UnixMilli(t0.UTC().UnixMilli()).UTC()

	feedB := makeSampleRSSFeed("feed-b", "Beta Feed", t0)
	feedA := makeSampleRSSFeed("feed-a", "Alpha Feed", t0.Add(time.Minute))
	feedA.Backfill = true
	if err := st.CreateRSSFeed(ctx, feedB); err != nil {
		t.Fatalf("CreateRSSFeed(feedB): %v", err)
	}
	if err := st.CreateRSSFeed(ctx, feedA); err != nil {
		t.Fatalf("CreateRSSFeed(feedA): %v", err)
	}

	dupID := makeSampleRSSFeed("feed-a", "Unique Name", t0)
	if err := st.CreateRSSFeed(ctx, dupID); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Fatalf("CreateRSSFeed(dup id) = %v, want ErrAlreadyExists", err)
	}
	dupName := makeSampleRSSFeed("feed-c", "Alpha Feed", t0)
	if err := st.CreateRSSFeed(ctx, dupName); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Fatalf("CreateRSSFeed(dup name) = %v, want ErrAlreadyExists", err)
	}

	gotB, err := st.GetRSSFeed(ctx, "feed-b")
	if err != nil {
		t.Fatalf("GetRSSFeed(feed-b): %v", err)
	}
	wantB := feedB
	wantB.CreatedAt = t0UTC
	wantB.UpdatedAt = t0UTC
	if gotB != wantB {
		t.Fatalf("GetRSSFeed round-trip mismatch:\ngot:  %+v\nwant: %+v", gotB, wantB)
	}

	list, err := st.ListRSSFeeds(ctx)
	if err != nil || len(list) != 2 || list[0].ID != "feed-a" || list[1].ID != "feed-b" {
		t.Fatalf("ListRSSFeeds order = (%v, %v), want [feed-a, feed-b]", list, err)
	}

	tPoll := t0UTC.Add(10 * time.Minute)
	pollState := RSSFeedPollState{
		ID:                  "feed-b",
		ETag:                `"etag-v2"`,
		LastModified:        "Tue, 01 Sep 2026 10:10:00 GMT",
		Seeded:              true,
		ConsecutiveFailures: 2,
		LastAttemptAt:       tPoll,
		LastSuccessAt:       tPoll.Add(-time.Minute),
		NextPollAt:          tPoll.Add(30 * time.Minute),
		LastError:           "http 503\nretry later",
		LastItemCount:       42,
		UpdatedAt:           tPoll,
	}
	if err := st.UpdateRSSFeedPollState(ctx, pollState); err != nil {
		t.Fatalf("UpdateRSSFeedPollState: %v", err)
	}
	missingPoll := pollState
	missingPoll.ID = "feed-missing"
	if err := st.UpdateRSSFeedPollState(ctx, missingPoll); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("UpdateRSSFeedPollState(missing) = %v, want ErrNotFound", err)
	}

	tEdit := tPoll.Add(5 * time.Minute)
	edited := RSSFeedRecord{
		ID:              "feed-b",
		Name:            "Beta Renamed",
		URL:             "https://tracker.example.test/v2/rss",
		Enabled:         false,
		PollIntervalMs:  1_800_000,
		Cookie:          "newcookie=1",
		HeadersJSON:     `{"Accept":"application/rss+xml"}`,
		UserAgent:       "Kakera/2.0",
		Backfill:        true,
		DefaultCategory: "movies",
		DefaultTagsJSON: `["4k"]`,
		UpdatedAt:       tEdit,
	}
	if err := st.UpdateRSSFeed(ctx, edited); err != nil {
		t.Fatalf("UpdateRSSFeed: %v", err)
	}

	conflictEdit := edited
	conflictEdit.Name = "Alpha Feed"
	if err := st.UpdateRSSFeed(ctx, conflictEdit); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Fatalf("UpdateRSSFeed(dup name) = %v, want ErrAlreadyExists", err)
	}
	missingEdit := edited
	missingEdit.ID = "feed-missing"
	missingEdit.Name = "Unique Missing"
	if err := st.UpdateRSSFeed(ctx, missingEdit); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("UpdateRSSFeed(missing) = %v, want ErrNotFound", err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openTestStore(t, statePath, "")
	afterReopen, err := st2.GetRSSFeed(ctx, "feed-b")
	if err != nil {
		t.Fatalf("GetRSSFeed after reopen: %v", err)
	}
	if afterReopen.Name != "Beta Renamed" || afterReopen.Enabled || afterReopen.PollIntervalMs != 1_800_000 ||
		afterReopen.Cookie != "newcookie=1" || !afterReopen.Backfill || afterReopen.DefaultCategory != "movies" ||
		!afterReopen.CreatedAt.Equal(t0UTC) || !afterReopen.UpdatedAt.Equal(tEdit) ||
		afterReopen.ETag != `"etag-v2"` || !afterReopen.Seeded || afterReopen.ConsecutiveFailures != 2 ||
		!afterReopen.LastAttemptAt.Equal(tPoll) || afterReopen.LastItemCount != 42 ||
		afterReopen.LastError != "http 503\nretry later" {
		t.Fatalf("feed after UpdateRSSFeed + reopen did not preserve poll state/created_at: %+v", afterReopen)
	}

	if err := st2.DeleteRSSFeed(ctx, "feed-b"); err != nil {
		t.Fatalf("DeleteRSSFeed: %v", err)
	}
	if err := st2.DeleteRSSFeed(ctx, "feed-b"); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("second DeleteRSSFeed = %v, want ErrNotFound", err)
	}
}

func TestRSSRulesCRUDPriorityOrderAndMatchedCounter(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	if list, err := st.ListRSSRules(ctx); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("empty ListRSSRules = (%#v, %v), want non-nil empty", list, err)
	}
	if _, err := st.GetRSSRule(ctx, "missing"); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("GetRSSRule(missing) = %v, want ErrNotFound", err)
	}

	t0 := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	r1 := makeSampleRSSRule("rule-z", "Low Priority", 200, t0)
	r2 := makeSampleRSSRule("rule-b", "Tie B", 10, t0)
	r3 := makeSampleRSSRule("rule-a", "Tie A", 10, t0)
	r4 := makeSampleRSSRule("rule-neg", "Highest Priority", -5, t0)
	for _, r := range []RSSRuleRecord{r1, r2, r3, r4} {
		if err := st.CreateRSSRule(ctx, r); err != nil {
			t.Fatalf("CreateRSSRule(%s): %v", r.ID, err)
		}
	}

	dupID := makeSampleRSSRule("rule-a", "Different Name", 1, t0)
	if err := st.CreateRSSRule(ctx, dupID); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Fatalf("CreateRSSRule(dup id) = %v, want ErrAlreadyExists", err)
	}
	dupName := makeSampleRSSRule("rule-new", "Tie A", 1, t0)
	if err := st.CreateRSSRule(ctx, dupName); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Fatalf("CreateRSSRule(dup name) = %v, want ErrAlreadyExists", err)
	}

	rules, err := st.ListRSSRules(ctx)
	if err != nil {
		t.Fatalf("ListRSSRules: %v", err)
	}
	gotIDs := make([]string, len(rules))
	for i, r := range rules {
		gotIDs[i] = r.ID
	}
	wantIDs := []string{"rule-neg", "rule-a", "rule-b", "rule-z"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("ListRSSRules priority order = %v, want %v", gotIDs, wantIDs)
	}

	tMatch1 := t0.Add(time.Hour)
	tMatch2 := t0.Add(2 * time.Hour)
	if err := st.IncrementRSSRuleMatched(ctx, "rule-a", 2, tMatch2); err != nil {
		t.Fatalf("IncrementRSSRuleMatched #1: %v", err)
	}
	if err := st.IncrementRSSRuleMatched(ctx, "rule-a", 3, tMatch1); err != nil {
		t.Fatalf("IncrementRSSRuleMatched #2: %v", err)
	}
	if err := st.IncrementRSSRuleMatched(ctx, "missing", 1, tMatch2); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("IncrementRSSRuleMatched(missing) = %v, want ErrNotFound", err)
	}

	tEdit := t0.Add(3 * time.Hour)
	edited := makeSampleRSSRule("rule-a", "Tie A Updated", 5, tEdit)
	edited.CaseSensitive = true
	edited.AutoCreateCategory = true
	edited.Paused = true
	edited.StopOnMatch = false
	edited.CreatedAt = time.Time{}
	if err := st.UpdateRSSRule(ctx, edited); err != nil {
		t.Fatalf("UpdateRSSRule: %v", err)
	}

	conflictEdit := edited
	conflictEdit.Name = "Tie B"
	if err := st.UpdateRSSRule(ctx, conflictEdit); !errors.Is(err, ports.ErrAlreadyExists) {
		t.Fatalf("UpdateRSSRule(dup name) = %v, want ErrAlreadyExists", err)
	}
	missingEdit := edited
	missingEdit.ID = "rule-missing"
	missingEdit.Name = "Missing Name"
	if err := st.UpdateRSSRule(ctx, missingEdit); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("UpdateRSSRule(missing) = %v, want ErrNotFound", err)
	}

	got, err := st.GetRSSRule(ctx, "rule-a")
	if err != nil {
		t.Fatalf("GetRSSRule(rule-a): %v", err)
	}
	if got.Name != "Tie A Updated" || got.Priority != 5 || !got.CaseSensitive || !got.AutoCreateCategory ||
		!got.Paused || got.StopOnMatch || got.MatchedCount != 5 ||
		!got.LastMatchedAt.Equal(tMatch2) || !got.CreatedAt.Equal(t0) || !got.UpdatedAt.Equal(tEdit) {
		t.Fatalf("GetRSSRule after increment + update mismatch: %+v", got)
	}

	if err := st.DeleteRSSRule(ctx, "rule-z"); err != nil {
		t.Fatalf("DeleteRSSRule: %v", err)
	}
	if err := st.DeleteRSSRule(ctx, "rule-z"); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("second DeleteRSSRule = %v, want ErrNotFound", err)
	}
}

func TestRSSSeenItemsDedupPaginationCascadeAndPartialIndex(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	base := time.Date(2026, time.September, 3, 10, 0, 0, 0, time.UTC)

	if n, err := st.InsertRSSSeenItems(ctx, nil); err != nil || n != 0 {
		t.Fatalf("InsertRSSSeenItems(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if err := st.CreateRSSFeed(ctx, makeSampleRSSFeed("feed-1", "Feed One", base)); err != nil {
		t.Fatalf("CreateRSSFeed(feed-1): %v", err)
	}
	if err := st.CreateRSSFeed(ctx, makeSampleRSSFeed("feed-2", "Feed Two", base)); err != nil {
		t.Fatalf("CreateRSSFeed(feed-2): %v", err)
	}

	items := []RSSSeenItemRecord{
		{
			FeedID: "feed-1", ItemKey: "k-enq", GUID: "guid-1", LinkHash: "lh-enq", InfoHash: "ih-enq",
			EpisodeKey: "S01E01", Title: "Show 100%_Special S01E01", DownloadURLRedacted: "https://ex.test/1?passkey=[REDACTED]",
			SizeBytes: 1 << 30, PublishedAt: base.Add(-time.Hour), Status: "enqueued", RuleID: "rule-1", TaskGID: "gid001",
			SeenAt: base.Add(1 * time.Minute),
		},
		{
			FeedID: "feed-1", ItemKey: "k-dup", GUID: "guid-2", LinkHash: "lh-dup", InfoHash: "ih-dup",
			EpisodeKey: "S01E02", Title: "Show S01E02 Dup", Status: "duplicate", RuleID: "rule-1",
			SeenAt: base.Add(2 * time.Minute),
		},
		{
			FeedID: "feed-1", ItemKey: "k-seed", GUID: "guid-3", LinkHash: "lh-seed", InfoHash: "ih-seed",
			Title: "Old Seeded Item", PublishedAt: time.Unix(0, 0).UTC(), Status: "seeded", SeenAt: base.Add(3 * time.Minute),
		},
		{
			FeedID: "feed-1", ItemKey: "k-filt", GUID: "guid-4", LinkHash: "lh-filt", InfoHash: "ih-filt",
			Title: "Filtered CAM", Status: "filtered", SeenAt: base.Add(4 * time.Minute),
		},
		{
			FeedID: "feed-1", ItemKey: "k-epdup", GUID: "guid-5", LinkHash: "lh-epdup", InfoHash: "ih-epdup",
			EpisodeKey: "S01E01", Title: "Show S01E01 AltSub", Status: "episode_dup", RuleID: "rule-1",
			SeenAt: base.Add(5 * time.Minute),
		},
		{
			FeedID: "feed-2", ItemKey: "k-err", GUID: "guid-6", LinkHash: "lh-err", InfoHash: "ih-err",
			Title: "Broken Item", Status: "error", RuleID: "rule-2", ErrorMessage: "category missing: anime",
			SeenAt: base.Add(6 * time.Minute),
		},
	}
	inserted, err := st.InsertRSSSeenItems(ctx, items)
	if err != nil || inserted != 6 {
		t.Fatalf("InsertRSSSeenItems = (%d, %v), want (6, nil)", inserted, err)
	}

	dupBatch := []RSSSeenItemRecord{
		items[0],
		{
			FeedID: "feed-2", ItemKey: "k-new", Title: "Brand New", Status: "enqueued",
			RuleID: "rule-2", TaskGID: "gid002", SeenAt: base.Add(7 * time.Minute),
		},
	}
	dupBatch[0].Status = "error"
	inserted2, err := st.InsertRSSSeenItems(ctx, dupBatch)
	if err != nil || inserted2 != 1 {
		t.Fatalf("InsertRSSSeenItems(with conflict) = (%d, %v), want (1, nil)", inserted2, err)
	}

	fkBatch := []RSSSeenItemRecord{
		{FeedID: "feed-2", ItemKey: "k-should-rollback", Status: "seeded", SeenAt: base.Add(8 * time.Minute)},
		{FeedID: "feed-missing", ItemKey: "k-fk-fail", Status: "seeded", SeenAt: base.Add(8 * time.Minute)},
	}
	if _, err := st.InsertRSSSeenItems(ctx, fkBatch); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("InsertRSSSeenItems(missing feed FK) = %v, want ErrNotFound", err)
	}
	if ok, err := st.HasRSSSeenByItemKey(ctx, "feed-2", "k-should-rollback"); err != nil || ok {
		t.Fatalf("batch did not roll back on FK error: (%v, %v)", ok, err)
	}

	assertRSSSeenDedupAndPlan(t, ctx, st)
	assertRSSSeenFilteringAndPagination(t, ctx, st)

	if err := st.DeleteRSSFeed(ctx, "feed-1"); err != nil {
		t.Fatalf("DeleteRSSFeed(feed-1): %v", err)
	}
	remaining, total, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{})
	if err != nil || total != 2 || len(remaining) != 2 {
		t.Fatalf("cascade delete rss_seen_items failed: len=%d total=%d err=%v", len(remaining), total, err)
	}
	for _, r := range remaining {
		if r.FeedID != "feed-2" {
			t.Fatalf("unexpected surviving feed_id %q after deleting feed-1", r.FeedID)
		}
	}
}

func assertRSSSeenDedupAndPlan(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	for _, key := range []string{"k-enq", "k-dup", "k-seed", "k-filt", "k-epdup"} {
		if ok, err := st.HasRSSSeenByItemKey(ctx, "feed-1", key); err != nil || !ok {
			t.Fatalf("HasRSSSeenByItemKey(feed-1, %q) = (%v, %v), want (true, nil)", key, ok, err)
		}
	}
	if ok, err := st.HasRSSSeenByItemKey(ctx, "feed-2", "k-enq"); err != nil || ok {
		t.Fatalf("HasRSSSeenByItemKey(wrong feed) = (%v, %v), want (false, nil)", ok, err)
	}

	dedupCases := []struct {
		name     string
		linkHash string
		infoHash string
		want     bool
	}{
		{"empty both", "", "", false},
		{"enqueued link", "lh-enq", "", true},
		{"enqueued info", "", "ih-enq", true},
		{"duplicate link", "lh-dup", "", true},
		{"duplicate info", "", "ih-dup", true},
		{"both hit second", "lh-miss", "ih-enq", true},
		{"both hit first", "lh-dup", "ih-miss", true},
		{"seeded excluded", "lh-seed", "ih-seed", false},
		{"filtered excluded", "lh-filt", "ih-filt", false},
		{"episode_dup excluded", "lh-epdup", "ih-epdup", false},
		{"error excluded", "lh-err", "ih-err", false},
	}
	for _, tc := range dedupCases {
		got, err := st.HasRSSSeenByLinkOrInfoHash(ctx, tc.linkHash, tc.infoHash)
		if err != nil || got != tc.want {
			t.Fatalf("HasRSSSeenByLinkOrInfoHash(%s) = (%v, %v), want (%v, nil)", tc.name, got, err, tc.want)
		}
	}

	assertQueryUsesIndexes(t, ctx, st, hasRSSSeenByLinkHashQ, []string{"idx_rss_seen_link_hash"}, "lh-enq")
	assertQueryUsesIndexes(t, ctx, st, hasRSSSeenByInfoHashQ, []string{"idx_rss_seen_info_hash"}, "ih-enq")
	assertQueryUsesIndexes(t, ctx, st, hasRSSSeenByLinkOrInfoHashQ, []string{"idx_rss_seen_link_hash", "idx_rss_seen_info_hash"}, "lh-enq", "ih-enq")
}

func assertQueryUsesIndexes(t *testing.T, ctx context.Context, st *Store, query string, wantIndexes []string, args ...any) {
	t.Helper()
	rows, err := st.reader.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if sErr := rows.Scan(&id, &parent, &notused, &detail); sErr != nil {
			t.Fatalf("scan plan: %v", sErr)
		}
		details = append(details, detail)
	}
	joined := strings.Join(details, " | ")
	for _, wantIdx := range wantIndexes {
		if !strings.Contains(joined, wantIdx) {
			t.Fatalf("expected query plan to use %s, got: %s", wantIdx, joined)
		}
	}
}

func assertRSSSeenFilteringAndPagination(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	page1, total, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{FeedID: "feed-1", Limit: 2, Offset: 1})
	if err != nil || total != 5 || len(page1) != 2 || page1[0].ItemKey != "k-filt" || page1[1].ItemKey != "k-seed" || !page1[1].PublishedAt.IsZero() {
		t.Fatalf("ListRSSSeenItems(feed-1, limit=2, offset=1) = (%d items, total=%d, err=%v)", len(page1), total, err)
	}

	tail, totalTail, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{FeedID: "feed-1", Offset: 3})
	if err != nil || totalTail != 5 || len(tail) != 2 || tail[0].ItemKey != "k-dup" || tail[1].ItemKey != "k-enq" {
		t.Fatalf("ListRSSSeenItems(offset=3, limit=0) = (%d items, total=%d, err=%v)", len(tail), totalTail, err)
	}

	byRuleStatus, totalRS, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{RuleID: "rule-1", Status: "enqueued"})
	if err != nil || totalRS != 1 || len(byRuleStatus) != 1 || byRuleStatus[0].ItemKey != "k-enq" || byRuleStatus[0].Status != "enqueued" {
		t.Fatalf("ListRSSSeenItems(rule+status) = (%+v, total=%d, err=%v)", byRuleStatus, totalRS, err)
	}

	likeLiteral, totalLike, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{Query: "100%_special"})
	if err != nil || totalLike != 1 || len(likeLiteral) != 1 || likeLiteral[0].ItemKey != "k-enq" {
		t.Fatalf("ListRSSSeenItems(escaped LIKE) = (%+v, total=%d, err=%v)", likeLiteral, totalLike, err)
	}

	byErrMsg, totalErr, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{Query: "CATEGORY MISSING"})
	if err != nil || totalErr != 1 || len(byErrMsg) != 1 || byErrMsg[0].ItemKey != "k-err" {
		t.Fatalf("ListRSSSeenItems(query error_message) = (%+v, total=%d, err=%v)", byErrMsg, totalErr, err)
	}

	none, totalNone, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{Query: "no-match-xyz"})
	if err != nil || totalNone != 0 || none == nil || len(none) != 0 {
		t.Fatalf("ListRSSSeenItems(empty result) = (%#v, %d, %v), want non-nil empty", none, totalNone, err)
	}
}

func TestRSSRuleEpisodesDedupResetAndCascade(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	base := time.Date(2026, time.September, 4, 9, 0, 0, 0, time.UTC)

	if n, err := st.RecordRSSRuleEpisodes(ctx, nil); err != nil || n != 0 {
		t.Fatalf("RecordRSSRuleEpisodes(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if err := st.CreateRSSRule(ctx, makeSampleRSSRule("rule-1", "Rule One", 10, base)); err != nil {
		t.Fatalf("CreateRSSRule(rule-1): %v", err)
	}
	if err := st.CreateRSSRule(ctx, makeSampleRSSRule("rule-2", "Rule Two", 20, base)); err != nil {
		t.Fatalf("CreateRSSRule(rule-2): %v", err)
	}
	if list, err := st.ListRSSRuleEpisodes(ctx, "rule-1"); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("empty ListRSSRuleEpisodes = (%#v, %v), want non-nil empty", list, err)
	}

	recs := []RSSRuleEpisodeRecord{
		{RuleID: "rule-1", EpisodeKey: "S01E01", Title: "Ep 1", TaskGID: "g1", InfoHash: "ih1", CreatedAt: base},
		{RuleID: "rule-1", EpisodeKey: "S01E02", Title: "Ep 2", TaskGID: "g2", InfoHash: "ih2", CreatedAt: base.Add(time.Minute)},
		{RuleID: "rule-2", EpisodeKey: "S01E01", Title: "Other Show Ep 1", TaskGID: "g3", InfoHash: "ih3", CreatedAt: base},
	}
	n, err := st.RecordRSSRuleEpisodes(ctx, recs)
	if err != nil || n != 3 {
		t.Fatalf("RecordRSSRuleEpisodes = (%d, %v), want (3, nil)", n, err)
	}

	n2, err := st.RecordRSSRuleEpisodes(ctx, []RSSRuleEpisodeRecord{
		{RuleID: "rule-1", EpisodeKey: "S01E01", Title: "Should Ignore", CreatedAt: base.Add(time.Hour)},
		{RuleID: "rule-1", EpisodeKey: "S01E03", Title: "Ep 3", CreatedAt: base.Add(2 * time.Minute)},
	})
	if err != nil || n2 != 1 {
		t.Fatalf("RecordRSSRuleEpisodes(with conflict) = (%d, %v), want (1, nil)", n2, err)
	}

	if _, err := st.RecordRSSRuleEpisodes(ctx, []RSSRuleEpisodeRecord{
		{RuleID: "rule-1", EpisodeKey: "S01E99", CreatedAt: base},
		{RuleID: "rule-missing", EpisodeKey: "S01E01", CreatedAt: base},
	}); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("RecordRSSRuleEpisodes(FK fail) = %v, want ErrNotFound", err)
	}
	if ok, err := st.HasRSSRuleEpisode(ctx, "rule-1", "S01E99"); err != nil || ok {
		t.Fatalf("RecordRSSRuleEpisodes did not roll back on FK error: (%v, %v)", ok, err)
	}

	if ok, err := st.HasRSSRuleEpisode(ctx, "rule-1", "S01E01"); err != nil || !ok {
		t.Fatalf("HasRSSRuleEpisode(hit) = (%v, %v)", ok, err)
	}
	if ok, err := st.HasRSSRuleEpisode(ctx, "rule-2", "S01E02"); err != nil || ok {
		t.Fatalf("HasRSSRuleEpisode(miss) = (%v, %v)", ok, err)
	}

	eps, err := st.ListRSSRuleEpisodes(ctx, "rule-1")
	if err != nil || len(eps) != 3 || eps[0].EpisodeKey != "S01E03" || eps[1].EpisodeKey != "S01E02" || eps[2].EpisodeKey != "S01E01" || eps[2].Title != "Ep 1" {
		t.Fatalf("ListRSSRuleEpisodes = (%+v, %v)", eps, err)
	}

	assertRSSRuleEpisodesResetAndCascade(t, ctx, st)
}

func assertRSSRuleEpisodesResetAndCascade(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	if _, err := st.ResetRSSRuleEpisodes(ctx, "rule-missing"); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("ResetRSSRuleEpisodes(missing) = %v, want ErrNotFound", err)
	}
	deleted, err := st.ResetRSSRuleEpisodes(ctx, "rule-1")
	if err != nil || deleted != 3 {
		t.Fatalf("ResetRSSRuleEpisodes(rule-1) = (%d, %v), want (3, nil)", deleted, err)
	}
	deletedAgain, err := st.ResetRSSRuleEpisodes(ctx, "rule-1")
	if err != nil || deletedAgain != 0 {
		t.Fatalf("second ResetRSSRuleEpisodes = (%d, %v), want (0, nil)", deletedAgain, err)
	}
	if ok, err := st.HasRSSRuleEpisode(ctx, "rule-2", "S01E01"); err != nil || !ok {
		t.Fatalf("reset rule-1 must not touch rule-2: (%v, %v)", ok, err)
	}

	if err := st.DeleteRSSRule(ctx, "rule-2"); err != nil {
		t.Fatalf("DeleteRSSRule(rule-2): %v", err)
	}
	if ok, err := st.HasRSSRuleEpisode(ctx, "rule-2", "S01E01"); err != nil || ok {
		t.Fatalf("cascade delete rss_rule_episodes failed: (%v, %v)", ok, err)
	}
}

func TestWatchHistoryDedupAndPagination(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	base := time.Date(2026, time.September, 5, 11, 0, 0, 0, time.UTC)

	if list, total, err := st.ListWatchHistory(ctx, WatchHistoryFilter{}); err != nil || total != 0 || list == nil || len(list) != 0 {
		t.Fatalf("empty ListWatchHistory = (%#v, %d, %v)", list, total, err)
	}

	recs := []WatchHistoryRecord{
		{
			WatchID: "w1", RelPath: "anime/ep01.torrent", ContentSHA256: "sha-1",
			FileSize: 4096, FileMtimeMs: base.UnixMilli(), Kind: "torrent", Status: "enqueued",
			EnqueuedCount: 1, TaskGIDsJSON: `["gid1"]`, Category: "anime", ProcessedAt: base.Add(1 * time.Minute),
		},
		{
			WatchID: "w1", RelPath: "batch.magnet", ContentSHA256: "sha-2",
			FileSize: 512, FileMtimeMs: base.UnixMilli(), Kind: "magnet", Status: "duplicate",
			DuplicateCount: 2, TaskGIDsJSON: `[]`, ProcessedAt: base.Add(2 * time.Minute),
		},
		{
			WatchID: "w1", RelPath: "links.urls", ContentSHA256: "sha-3",
			FileSize: 1024, FileMtimeMs: base.UnixMilli(), Kind: "urls", Status: "partial",
			EnqueuedCount: 2, ErrorCount: 1, TaskGIDsJSON: `["gid2","gid3"]`, ErrorMessage: "line 3 invalid",
			ProcessedAt: base.Add(3 * time.Minute),
		},
		{
			WatchID: "w2", RelPath: "oversized.torrent", ContentSHA256: "",
			FileSize: 50 << 20, FileMtimeMs: base.UnixMilli(), Kind: "torrent", Status: "error",
			ErrorCount: 1, TaskGIDsJSON: `[]`, ErrorMessage: "exceeds max_file_size",
			ProcessedAt: base.Add(4 * time.Minute),
		},
		{
			WatchID: "w2", RelPath: "bad.torrent", ContentSHA256: "sha-err",
			FileSize: 128, FileMtimeMs: base.UnixMilli(), Kind: "torrent", Status: "error",
			ErrorCount: 1, TaskGIDsJSON: `[]`, ErrorMessage: "invalid bencode",
			ProcessedAt: base.Add(5 * time.Minute),
		},
	}
	for i, r := range recs {
		id, err := st.InsertWatchHistory(ctx, r)
		if err != nil || id <= 0 {
			t.Fatalf("InsertWatchHistory[%d] = (%d, %v)", i, id, err)
		}
	}

	for _, tc := range []struct {
		watchID, relPath, sha string
		want                  bool
	}{
		{"w1", "anime/ep01.torrent", "sha-1", true},
		{"w1", "batch.magnet", "sha-2", true},
		{"w1", "links.urls", "sha-3", false},
		{"w2", "bad.torrent", "sha-err", false},
		{"w1", "anime/ep01.torrent", "sha-other", false},
		{"w2", "anime/ep01.torrent", "sha-1", false},
	} {
		got, err := st.HasWatchProcessed(ctx, tc.watchID, tc.relPath, tc.sha)
		if err != nil || got != tc.want {
			t.Fatalf("HasWatchProcessed(%s, %s, %s) = (%v, %v), want %v", tc.watchID, tc.relPath, tc.sha, got, err, tc.want)
		}
	}

	page, total, err := st.ListWatchHistory(ctx, WatchHistoryFilter{WatchID: "w1", Limit: 2, Offset: 1})
	if err != nil || total != 3 || len(page) != 2 || page[0].RelPath != "batch.magnet" || page[1].RelPath != "anime/ep01.torrent" {
		t.Fatalf("ListWatchHistory(w1, limit=2, offset=1) = (%+v, total=%d, err=%v)", page, total, err)
	}
	errs, totalErr, err := st.ListWatchHistory(ctx, WatchHistoryFilter{WatchID: "w2", Status: "error"})
	if err != nil || totalErr != 2 || len(errs) != 2 || errs[0].RelPath != "bad.torrent" || errs[1].RelPath != "oversized.torrent" {
		t.Fatalf("ListWatchHistory(w2, error) = (%+v, total=%d, err=%v)", errs, totalErr, err)
	}
	tail, totalTail, err := st.ListWatchHistory(ctx, WatchHistoryFilter{Offset: 3})
	if err != nil || totalTail != 5 || len(tail) != 2 || tail[0].RelPath != "batch.magnet" || tail[1].RelPath != "anime/ep01.torrent" {
		t.Fatalf("ListWatchHistory(offset=3, limit=0) = (%+v, total=%d, err=%v)", tail, totalTail, err)
	}
	empty, totalEmpty, err := st.ListWatchHistory(ctx, WatchHistoryFilter{WatchID: "w-none"})
	if err != nil || totalEmpty != 0 || empty == nil || len(empty) != 0 {
		t.Fatalf("ListWatchHistory(empty) = (%#v, %d, %v), want non-nil empty", empty, totalEmpty, err)
	}
	assertWatchHistorySpacedRelPaths(t, ctx, st, base)
}

func assertWatchHistorySpacedRelPaths(t *testing.T, ctx context.Context, st *Store, base time.Time) {
	t.Helper()
	spacedPaths := []struct {
		relPath string
		sha     string
	}{
		{" Episode 01.torrent", "sha-lead-space"},
		{"dir/file.torrent ", "sha-trail-space"},
	}
	for i, tc := range spacedPaths {
		id, err := st.InsertWatchHistory(ctx, WatchHistoryRecord{
			WatchID: "w-space", RelPath: tc.relPath, ContentSHA256: tc.sha,
			Kind: "torrent", Status: "enqueued", EnqueuedCount: 1,
			TaskGIDsJSON: `["gid-s"]`, ProcessedAt: base.Add(time.Duration(10+i) * time.Minute),
		})
		if err != nil || id <= 0 {
			t.Fatalf("InsertWatchHistory(%q) = (%d, %v)", tc.relPath, id, err)
		}
		if ok, err := st.HasWatchProcessed(ctx, "w-space", tc.relPath, tc.sha); err != nil || !ok {
			t.Fatalf("HasWatchProcessed(%q) = (%v, %v), want (true, nil)", tc.relPath, ok, err)
		}
	}
	got, total, err := st.ListWatchHistory(ctx, WatchHistoryFilter{WatchID: "w-space"})
	if err != nil || total != 2 || len(got) != 2 || got[0].RelPath != "dir/file.torrent " || got[1].RelPath != " Episode 01.torrent" {
		t.Fatalf("ListWatchHistory(w-space) = (%+v, total=%d, err=%v)", got, total, err)
	}
}

func TestPruneAutomationHistoryBoundariesAndEpisodeRetention(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	cutoff := time.Date(2026, time.September, 10, 0, 0, 0, 0, time.UTC)

	if err := st.CreateRSSFeed(ctx, makeSampleRSSFeed("feed-1", "Feed One", cutoff.Add(-48*time.Hour))); err != nil {
		t.Fatalf("CreateRSSFeed: %v", err)
	}
	if err := st.CreateRSSRule(ctx, makeSampleRSSRule("rule-1", "Rule One", 10, cutoff.Add(-48*time.Hour))); err != nil {
		t.Fatalf("CreateRSSRule: %v", err)
	}

	if _, err := st.InsertRSSSeenItems(ctx, []RSSSeenItemRecord{
		{FeedID: "feed-1", ItemKey: "old-1", Status: "enqueued", SeenAt: cutoff.Add(-time.Hour)},
		{FeedID: "feed-1", ItemKey: "old-edge", Status: "seeded", SeenAt: cutoff.Add(-time.Millisecond)},
		{FeedID: "feed-1", ItemKey: "keep-exact", Status: "enqueued", SeenAt: cutoff},
		{FeedID: "feed-1", ItemKey: "keep-new", Status: "enqueued", SeenAt: cutoff.Add(time.Millisecond)},
	}); err != nil {
		t.Fatalf("InsertRSSSeenItems: %v", err)
	}
	if _, err := st.RecordRSSRuleEpisodes(ctx, []RSSRuleEpisodeRecord{
		{RuleID: "rule-1", EpisodeKey: "S01E01", CreatedAt: cutoff.Add(-30 * 24 * time.Hour)},
	}); err != nil {
		t.Fatalf("RecordRSSRuleEpisodes: %v", err)
	}
	for _, ts := range []struct {
		path string
		at   time.Time
	}{
		{"old.torrent", cutoff.Add(-time.Millisecond)},
		{"exact.torrent", cutoff},
		{"new.torrent", cutoff.Add(time.Millisecond)},
	} {
		if _, err := st.InsertWatchHistory(ctx, WatchHistoryRecord{
			WatchID: "w1", RelPath: ts.path, ContentSHA256: "sha-" + ts.path,
			Kind: "torrent", Status: "enqueued", TaskGIDsJSON: `[]`, ProcessedAt: ts.at,
		}); err != nil {
			t.Fatalf("InsertWatchHistory(%s): %v", ts.path, err)
		}
	}

	rssDel, watchDel, err := st.PruneAutomationHistory(ctx, cutoff)
	if err != nil || rssDel != 2 || watchDel != 1 {
		t.Fatalf("PruneAutomationHistory = (%d, %d, %v), want (2, 1, nil)", rssDel, watchDel, err)
	}
	seenLeft, seenTotal, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{})
	if err != nil || seenTotal != 2 || len(seenLeft) != 2 || seenLeft[0].ItemKey != "keep-new" || seenLeft[1].ItemKey != "keep-exact" {
		t.Fatalf("remaining rss_seen_items = (%+v, total=%d, err=%v)", seenLeft, seenTotal, err)
	}
	watchLeft, watchTotal, err := st.ListWatchHistory(ctx, WatchHistoryFilter{})
	if err != nil || watchTotal != 2 || len(watchLeft) != 2 || watchLeft[0].RelPath != "new.torrent" || watchLeft[1].RelPath != "exact.torrent" {
		t.Fatalf("remaining watch_history = (%+v, total=%d, err=%v)", watchLeft, watchTotal, err)
	}
	if ok, err := st.HasRSSRuleEpisode(ctx, "rule-1", "S01E01"); err != nil || !ok {
		t.Fatalf("PruneAutomationHistory must preserve rss_rule_episodes: (%v, %v)", ok, err)
	}
}

func TestAutomationValidationSecretRedactionAndFailClosed(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	now := time.Date(2026, time.September, 6, 12, 0, 0, 0, time.UTC)

	assertAutomationValidationErrors(t, ctx, st, now)
	assertAutomationSecretNonLeakage(t, ctx, st, now)
	assertAutomationFailClosed(t, ctx, st, now)
}

func assertAutomationValidationErrors(t *testing.T, ctx context.Context, st *Store, now time.Time) {
	t.Helper()
	badFeeds := []RSSFeedRecord{
		func() RSSFeedRecord { r := makeSampleRSSFeed("", "N", now); return r }(),
		func() RSSFeedRecord { r := makeSampleRSSFeed("f1", "  N", now); return r }(),
		func() RSSFeedRecord { r := makeSampleRSSFeed("f1", "N", now); r.URL = "https://x\n"; return r }(),
		func() RSSFeedRecord { r := makeSampleRSSFeed("f1", "N", now); r.PollIntervalMs = -1; return r }(),
		func() RSSFeedRecord { r := makeSampleRSSFeed("f1", "N", now); r.HeadersJSON = "[]"; return r }(),
		func() RSSFeedRecord { r := makeSampleRSSFeed("f1", "N", now); r.HeadersJSON = ""; return r }(),
		func() RSSFeedRecord { r := makeSampleRSSFeed("f1", "N", now); r.DefaultTagsJSON = "{}"; return r }(),
		func() RSSFeedRecord { r := makeSampleRSSFeed("f1", "N", now); r.CreatedAt = time.Time{}; return r }(),
		func() RSSFeedRecord {
			r := makeSampleRSSFeed("f1", "N", now)
			r.LastAttemptAt = time.Date(1969, 1, 1, 0, 0, 0, 0, time.UTC)
			return r
		}(),
	}
	for i, rec := range badFeeds {
		if err := st.CreateRSSFeed(ctx, rec); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("badFeeds[%d] err = %v, want ErrInvalidArgument", i, err)
		}
	}

	badRules := []RSSRuleRecord{
		func() RSSRuleRecord { r := makeSampleRSSRule("r1", "N", 1, now); r.FeedIDsJSON = "{}"; return r }(),
		func() RSSRuleRecord { r := makeSampleRSSRule("r1", "N", 1, now); r.MatchFieldsJSON = `bad`; return r }(),
		func() RSSRuleRecord {
			r := makeSampleRSSRule("r1", "N", 1, now)
			r.MinSizeBytes = 100
			r.MaxSizeBytes = 50
			return r
		}(),
		func() RSSRuleRecord { r := makeSampleRSSRule("r1", "N", 1, now); r.MaxDownloadsPerPoll = -1; return r }(),
		func() RSSRuleRecord {
			r := makeSampleRSSRule("r1", "N", 1, now)
			r.IncludeRegex = "bad\x00re"
			return r
		}(),
	}
	for i, rec := range badRules {
		if err := st.CreateRSSRule(ctx, rec); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("badRules[%d] err = %v, want ErrInvalidArgument", i, err)
		}
	}

	if err := st.IncrementRSSRuleMatched(ctx, "r1", 0, now); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("IncrementRSSRuleMatched(delta=0) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.InsertRSSSeenItems(ctx, []RSSSeenItemRecord{
		{FeedID: "f1", ItemKey: "k1", Status: "bogus", SeenAt: now},
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("InsertRSSSeenItems(bogus status) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.InsertWatchHistory(ctx, WatchHistoryRecord{
		WatchID: "w1", RelPath: "a.torrent", ContentSHA256: "", Kind: "torrent", Status: "enqueued", TaskGIDsJSON: `[]`, ProcessedAt: now,
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("InsertWatchHistory(empty sha on enqueued) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.InsertWatchHistory(ctx, WatchHistoryRecord{
		WatchID: "w1", RelPath: "a.torrent", ContentSHA256: "abc", Kind: "rar", Status: "enqueued", TaskGIDsJSON: `[]`, ProcessedAt: now,
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("InsertWatchHistory(bad kind) = %v, want ErrInvalidArgument", err)
	}
	if _, _, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{Limit: -1}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ListRSSSeenItems(limit=-1) = %v, want ErrInvalidArgument", err)
	}
	if _, _, err := st.ListWatchHistory(ctx, WatchHistoryFilter{Status: "invalid"}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ListWatchHistory(bad status) = %v, want ErrInvalidArgument", err)
	}
	if _, _, err := st.PruneAutomationHistory(ctx, time.Time{}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("PruneAutomationHistory(zero cutoff) = %v, want ErrInvalidArgument", err)
	}
	assertAutomationExtraValidation(t, ctx, st, now)
}

func assertAutomationExtraValidation(t *testing.T, ctx context.Context, st *Store, now time.Time) {
	t.Helper()
	if err := st.UpdateRSSFeedPollState(ctx, RSSFeedPollState{ID: "f1", ConsecutiveFailures: -1, UpdatedAt: now}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("UpdateRSSFeedPollState(neg failures) = %v, want ErrInvalidArgument", err)
	}
	if err := st.UpdateRSSFeedPollState(ctx, RSSFeedPollState{ID: "f1", ETag: "bad\n", UpdatedAt: now}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("UpdateRSSFeedPollState(ctrl etag) = %v, want ErrInvalidArgument", err)
	}
	if err := st.UpdateRSSFeedPollState(ctx, RSSFeedPollState{ID: "f1", UpdatedAt: time.Time{}}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("UpdateRSSFeedPollState(zero updated_at) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.HasRSSSeenByItemKey(ctx, "f1", " "); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("HasRSSSeenByItemKey(space) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.HasRSSSeenByLinkOrInfoHash(ctx, " lh", ""); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("HasRSSSeenByLinkOrInfoHash(untrimmed) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.HasRSSRuleEpisode(ctx, "", "S01E01"); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("HasRSSRuleEpisode(empty rule) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.HasWatchProcessed(ctx, "w1", "a.torrent", ""); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("HasWatchProcessed(empty sha) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.HasWatchProcessed(ctx, "w1", "bad\npath", "sha"); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("HasWatchProcessed(ctrl rel_path) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.InsertRSSSeenItems(ctx, []RSSSeenItemRecord{
		{FeedID: "f1", ItemKey: "k-neg-pub", PublishedAt: time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC), Status: "seeded", SeenAt: now},
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("InsertRSSSeenItems(negative published_at) = %v, want ErrInvalidArgument", err)
	}
}

func assertAutomationSecretNonLeakage(t *testing.T, ctx context.Context, st *Store, now time.Time) {
	t.Helper()
	const sentinel = "PT_SUPER_SECRET_PASSKEY_999"

	badURL := makeSampleRSSFeed("f-sec", "Sec", now)
	badURL.URL = "https://pt.test/rss?passkey=" + sentinel + "\r\n"
	if err := st.CreateRSSFeed(ctx, badURL); !errors.Is(err, ports.ErrInvalidArgument) || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("badURL error leaked secret or wrong sentinel: %v", err)
	}

	badCookie := makeSampleRSSFeed("f-sec", "Sec", now)
	badCookie.Cookie = "session=" + sentinel + "\nInjected: 1"
	if err := st.CreateRSSFeed(ctx, badCookie); !errors.Is(err, ports.ErrInvalidArgument) || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("badCookie error leaked secret or wrong sentinel: %v", err)
	}

	badHeaders := makeSampleRSSFeed("f-sec", "Sec", now)
	badHeaders.HeadersJSON = `{"Authorization":"Bearer ` + sentinel
	if err := st.CreateRSSFeed(ctx, badHeaders); !errors.Is(err, ports.ErrInvalidArgument) || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("badHeaders error leaked secret or wrong sentinel: %v", err)
	}
}

func assertAutomationFailClosed(t *testing.T, ctx context.Context, st *Store, now time.Time) {
	t.Helper()
	var nilCtx context.Context
	if _, err := st.ListRSSFeeds(nilCtx); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ListRSSFeeds(nil ctx) = %v, want ErrInvalidArgument", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.ListRSSRules(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListRSSRules(canceled) = %v, want context.Canceled", err)
	}

	var nilStore *Store
	var zeroStore Store
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, closed := range []*Store{nilStore, &zeroStore, st} {
		if _, err := closed.ListRSSFeeds(ctx); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed ListRSSFeeds = %v, want ErrStoreClosed", err)
		}
		if err := closed.CreateRSSFeed(ctx, RSSFeedRecord{}); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed CreateRSSFeed = %v, want ErrStoreClosed", err)
		}
		if _, err := closed.ListRSSRules(ctx); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed ListRSSRules = %v, want ErrStoreClosed", err)
		}
		if _, err := closed.HasRSSSeenByItemKey(ctx, "", ""); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed HasRSSSeenByItemKey = %v, want ErrStoreClosed", err)
		}
		if _, err := closed.HasRSSRuleEpisode(ctx, "", ""); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed HasRSSRuleEpisode = %v, want ErrStoreClosed", err)
		}
		if _, err := closed.HasWatchProcessed(ctx, "", "", ""); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed HasWatchProcessed = %v, want ErrStoreClosed", err)
		}
		if _, _, err := closed.PruneAutomationHistory(ctx, now); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed PruneAutomationHistory = %v, want ErrStoreClosed", err)
		}
	}
}

func TestAutomationConcurrentReadWriteSnapshotIsolation(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	base := time.Date(2026, time.September, 7, 12, 0, 0, 0, time.UTC)

	if err := st.CreateRSSFeed(ctx, makeSampleRSSFeed("feed-conc", "Concurrent Feed", base)); err != nil {
		t.Fatalf("CreateRSSFeed: %v", err)
	}

	var done atomic.Bool
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(wctx context.Context) error {
			defer done.Store(true)
			return runAutomationConcurrentWriter(wctx, st, base, 30)
		}); gErr != nil {
			return gErr
		}
		for range 4 {
			if gErr := n.Go(func(rctx context.Context) error {
				return runAutomationConcurrentReader(rctx, st, &done)
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent automation read/write failed: %v", err)
	}
}

func runAutomationConcurrentWriter(ctx context.Context, st *Store, base time.Time, rounds int) error {
	for i := 1; i <= rounds; i++ {
		if _, err := st.InsertRSSSeenItems(ctx, []RSSSeenItemRecord{
			{
				FeedID: "feed-conc", ItemKey: fmt.Sprintf("k-%d", i),
				LinkHash: fmt.Sprintf("lh-%d", i), Status: "enqueued",
				Title: fmt.Sprintf("Item %d", i), SeenAt: base.Add(time.Duration(i) * time.Second),
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func runAutomationConcurrentReader(ctx context.Context, st *Store, done *atomic.Bool) error {
	for iter := 0; !done.Load() || iter < 10; iter++ {
		items, total, err := st.ListRSSSeenItems(ctx, RSSSeenItemFilter{FeedID: "feed-conc", Limit: 5})
		if err != nil {
			return err
		}
		if int64(len(items)) > total {
			return fmt.Errorf("inconsistent snapshot: len(items)=%d > total=%d", len(items), total)
		}
	}
	return nil
}
