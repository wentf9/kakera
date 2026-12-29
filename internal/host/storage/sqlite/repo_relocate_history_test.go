package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func makeSampleRelocateHistory(ruleID string, taskID task.TaskID, action string, at time.Time) RelocateHistoryRecord {
	return RelocateHistoryRecord{
		RuleID:       ruleID,
		TaskID:       taskID,
		TaskName:     fmt.Sprintf("Show.S01E%02d", taskID),
		Protocol:     "bt",
		FromDir:      "/tmp/downloads",
		ToDir:        "/data/media",
		LocatorKind:  "http_json",
		LocatorIndex: 0,
		VerifyMode:   "auto",
		Action:       action,
		Detail:       "verified 2 pieces",
		ProcessedAt:  at,
	}
}

func TestRelocateHistorySchemaConstraintsAndQueryPlan(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	wantCols := []string{
		"id:INTEGER:nn=0:pk=1",
		"rule_id:TEXT:nn=1:pk=0",
		"task_id:INTEGER:nn=1:pk=0",
		"task_name:TEXT:nn=1:pk=0",
		"protocol:TEXT:nn=1:pk=0",
		"from_dir:TEXT:nn=1:pk=0",
		"to_dir:TEXT:nn=1:pk=0",
		"locator_kind:TEXT:nn=1:pk=0",
		"locator_index:INTEGER:nn=1:pk=0",
		"verify_mode:TEXT:nn=1:pk=0",
		"action:TEXT:nn=1:pk=0",
		"detail:TEXT:nn=1:pk=0",
		"processed_at:INTEGER:nn=1:pk=0",
	}
	if cols := readTableColumns(t, ctx, st.reader, "relocate_history"); !slices.Equal(cols, wantCols) {
		t.Fatalf("relocate_history columns = %v, want %v", cols, wantCols)
	}
	if _, err := st.reader.ExecContext(ctx, `DELETE FROM relocate_history`); err == nil {
		t.Fatal("reader pool must reject DELETE on relocate_history")
	}

	for _, idx := range []string{
		"idx_relocate_history_time",
		"idx_relocate_history_rule",
		"idx_relocate_history_task",
	} {
		var name string
		if err := st.reader.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='relocate_history' AND name=?`,
			idx,
		).Scan(&name); err != nil || name != idx {
			t.Fatalf("missing index %q: name=%q err=%v", idx, name, err)
		}
	}

	// Verify SQL CHECK constraints directly.
	nowMs := time.Date(2026, time.September, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := st.writer.ExecContext(
		ctx,
		insertRelocateHistoryQ,
		"rule-1", -1, "", "", "/from", "", "", -1, "", "error", "", nowMs,
	); err == nil {
		t.Fatal("expected CHECK (task_id >= 0) to reject task_id=-1")
	}
	if _, err := st.writer.ExecContext(
		ctx,
		insertRelocateHistoryQ,
		"rule-1", 0, "", "", "/from", "", "", -2, "", "error", "", nowMs,
	); err == nil {
		t.Fatal("expected CHECK (locator_index >= -1) to reject locator_index=-2")
	}

	// Verify indexes are used by list and prune queries.
	assertQueryUsesIndexes(t, ctx, st, selectRelocateHistoryCols+" ORDER BY processed_at DESC, id DESC LIMIT ?", []string{"idx_relocate_history_time"}, 10)
	assertQueryUsesIndexes(t, ctx, st, selectRelocateHistoryCols+" WHERE rule_id = ? ORDER BY processed_at DESC, id DESC", []string{"idx_relocate_history_rule"}, "rule-1")
	assertQueryUsesIndexes(t, ctx, st, selectRelocateHistoryCols+" WHERE task_id = ? ORDER BY processed_at DESC, id DESC", []string{"idx_relocate_history_task"}, int64(1))
}

func TestRelocateHistoryInsertListOrderFiltersAndPagination(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state")
	st := openTestStore(t, statePath, "")

	empty, total, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{})
	if err != nil || total != 0 || empty == nil || len(empty) != 0 {
		t.Fatalf("empty ListRelocateHistory = (%#v, %d, %v), want non-nil empty", empty, total, err)
	}

	tz := time.FixedZone("UTC+8", 8*3600)
	base := time.Date(2026, time.September, 11, 20, 0, 0, 456_999_000, tz)
	baseUTC := time.UnixMilli(base.UTC().UnixMilli()).UTC()

	records := []RelocateHistoryRecord{
		{
			RuleID: "rule-a", TaskID: task.TaskID(1), TaskName: "Movie A\nLine 2", Protocol: "bt",
			FromDir: "/tmp/downloads/a", ToDir: "/data/movies/a", LocatorKind: "hints", LocatorIndex: -1,
			VerifyMode: "auto", Action: "relocated", Detail: "moved via hint\tfast", ProcessedAt: base,
		},
		{
			RuleID: "rule-a", TaskID: task.TaskID(2), TaskName: "Show B", Protocol: "http",
			FromDir: "/tmp/downloads/b", ToDir: "/data/shows/b", LocatorKind: "path_rewrite", LocatorIndex: 0,
			VerifyMode: "quick_hash", Action: "dry_run", Detail: "would move", ProcessedAt: base.Add(time.Minute),
		},
		// Same ProcessedAt as next record to verify id DESC tie-break.
		{
			RuleID: "rule-a", TaskID: task.TaskID(1), TaskName: "Movie A Tie-1", Protocol: "bt",
			FromDir: "/tmp/downloads/a1", ToDir: "", LocatorKind: "file_json", LocatorIndex: 1,
			VerifyMode: "full_hash", Action: "ambiguous", Detail: "2 candidates", ProcessedAt: base.Add(2 * time.Minute),
		},
		{
			RuleID: "rule-b", TaskID: task.TaskID(1), TaskName: "Movie A Tie-2", Protocol: "bt",
			FromDir: "/tmp/downloads/a2", ToDir: "/data/alt", LocatorKind: "local_scan", LocatorIndex: 2,
			VerifyMode: "size", Action: "settling", Detail: "waiting settle_delay", ProcessedAt: base.Add(2 * time.Minute),
		},
		{
			RuleID: "rule-b", TaskID: task.TaskID(0), TaskName: "", Protocol: "",
			FromDir: " /tmp/spaced dir ", ToDir: " /data/spaced dir ", LocatorKind: "", LocatorIndex: -1,
			VerifyMode: "", Action: "error", Detail: "upstream timeout", ProcessedAt: base.Add(3 * time.Minute),
		},
	}
	for i, rec := range records {
		if err := st.InsertRelocateHistory(ctx, rec); err != nil {
			t.Fatalf("InsertRelocateHistory[%d]: %v", i, err)
		}
	}

	assertRelocateHistoryOrderingAndRoundTrip(t, ctx, st, baseUTC)
	assertRelocateHistoryFiltersAndPagination(t, ctx, st)

	// Verify persistence across Close + reopen.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2 := openTestStore(t, statePath, "")
	allAfter, totalAfter, err := st2.ListRelocateHistory(ctx, RelocateHistoryFilter{})
	if err != nil || totalAfter != 5 || len(allAfter) != 5 || allAfter[4].FromDir != "/tmp/downloads/a" {
		t.Fatalf("after reopen ListRelocateHistory = (len=%d, total=%d, err=%v)", len(allAfter), totalAfter, err)
	}
}

func assertRelocateHistoryOrderingAndRoundTrip(t *testing.T, ctx context.Context, st *Store, baseUTC time.Time) {
	t.Helper()
	all, total, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{})
	if err != nil || total != 5 || len(all) != 5 {
		t.Fatalf("ListRelocateHistory(all) = (len=%d, total=%d, err=%v), want (5, 5, nil)", len(all), total, err)
	}
	// Expected order: idx 4 (t+3m), idx 3 (t+2m, higher id), idx 2 (t+2m, lower id), idx 1 (t+1m), idx 0 (t).
	gotActions := []string{all[0].Action, all[1].Action, all[2].Action, all[3].Action, all[4].Action}
	wantActions := []string{"error", "settling", "ambiguous", "dry_run", "relocated"}
	if !slices.Equal(gotActions, wantActions) {
		t.Fatalf("ordering mismatch: got %v, want %v", gotActions, wantActions)
	}
	if all[1].ID <= all[2].ID {
		t.Fatalf("same processed_at tie-break failed: all[1].ID=%d <= all[2].ID=%d", all[1].ID, all[2].ID)
	}

	oldest := all[4]
	wantOldest := RelocateHistoryRecord{
		ID: oldest.ID, RuleID: "rule-a", TaskID: task.TaskID(1), TaskName: "Movie A\nLine 2",
		Protocol: "bt", FromDir: "/tmp/downloads/a", ToDir: "/data/movies/a",
		LocatorKind: "hints", LocatorIndex: -1, VerifyMode: "auto",
		Action: "relocated", Detail: "moved via hint\tfast", ProcessedAt: baseUTC,
	}
	if oldest.ID <= 0 || oldest != wantOldest {
		t.Fatalf("oldest record round-trip mismatch:\ngot:  %+v\nwant: %+v", oldest, wantOldest)
	}

	newest := all[0]
	if newest.FromDir != " /tmp/spaced dir " || newest.ToDir != " /data/spaced dir " ||
		newest.TaskID != 0 || newest.LocatorKind != "" || newest.LocatorIndex != -1 || newest.VerifyMode != "" {
		t.Fatalf("spaced/optional fields round-trip mismatch: %+v", newest)
	}
}

func assertRelocateHistoryFiltersAndPagination(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	byRule, totalRule, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{RuleID: "rule-a"})
	if err != nil || totalRule != 3 || len(byRule) != 3 || byRule[0].Action != "ambiguous" || byRule[2].Action != "relocated" {
		t.Fatalf("filter RuleID=rule-a = (%+v, total=%d, err=%v)", byRule, totalRule, err)
	}

	byTask, totalTask, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{TaskID: task.TaskID(1)})
	if err != nil || totalTask != 3 || len(byTask) != 3 || byTask[0].RuleID != "rule-b" || byTask[1].Action != "ambiguous" || byTask[2].Action != "relocated" {
		t.Fatalf("filter TaskID=1 = (%+v, total=%d, err=%v)", byTask, totalTask, err)
	}

	byAction, totalAct, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{Action: "dry_run"})
	if err != nil || totalAct != 1 || len(byAction) != 1 || byAction[0].TaskID != task.TaskID(2) {
		t.Fatalf("filter Action=dry_run = (%+v, total=%d, err=%v)", byAction, totalAct, err)
	}

	combined, totalComb, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{RuleID: "rule-a", TaskID: task.TaskID(1), Action: "ambiguous"})
	if err != nil || totalComb != 1 || len(combined) != 1 || combined[0].LocatorKind != "file_json" {
		t.Fatalf("combined filter = (%+v, total=%d, err=%v)", combined, totalComb, err)
	}

	page, totalPage, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{RuleID: "rule-a", Limit: 1, Offset: 1})
	if err != nil || totalPage != 3 || len(page) != 1 || page[0].Action != "dry_run" {
		t.Fatalf("pagination limit=1 offset=1 = (%+v, total=%d, err=%v)", page, totalPage, err)
	}

	tail, totalTail, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{Offset: 3})
	if err != nil || totalTail != 5 || len(tail) != 2 || tail[0].Action != "dry_run" || tail[1].Action != "relocated" {
		t.Fatalf("pagination offset=3 limit=0 = (%+v, total=%d, err=%v)", tail, totalTail, err)
	}

	pastEnd, totalPast, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{Limit: 10, Offset: 10})
	if err != nil || totalPast != 5 || pastEnd == nil || len(pastEnd) != 0 {
		t.Fatalf("pagination past end = (%#v, total=%d, err=%v)", pastEnd, totalPast, err)
	}

	none, totalNone, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{RuleID: "rule-missing"})
	if err != nil || totalNone != 0 || none == nil || len(none) != 0 {
		t.Fatalf("non-matching filter = (%#v, total=%d, err=%v), want non-nil empty", none, totalNone, err)
	}
}

func TestRelocateHistoryPruneBoundariesAndIndependence(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	cutoff := time.Date(2026, time.September, 12, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		rule string
		at   time.Time
	}{
		{"old-hour", cutoff.Add(-time.Hour)},
		{"old-edge", cutoff.Add(-time.Millisecond)},
		{"keep-exact", cutoff},
		{"keep-new", cutoff.Add(time.Millisecond)},
	} {
		if err := st.InsertRelocateHistory(ctx, makeSampleRelocateHistory(tc.rule, task.TaskID(1), "relocated", tc.at)); err != nil {
			t.Fatalf("InsertRelocateHistory(%s): %v", tc.rule, err)
		}
	}
	if _, err := st.InsertWatchHistory(ctx, WatchHistoryRecord{
		WatchID: "w1", RelPath: "old.torrent", ContentSHA256: "sha-old",
		Kind: "torrent", Status: "enqueued", TaskIDsJSON: `[]`, ProcessedAt: cutoff.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("InsertWatchHistory: %v", err)
	}

	// Pass cutoff in a non-UTC zone representing the same instant.
	cutoffPlus8 := cutoff.In(time.FixedZone("UTC+8", 8*3600))
	deleted, err := st.PruneRelocateHistory(ctx, cutoffPlus8)
	if err != nil || deleted != 2 {
		t.Fatalf("PruneRelocateHistory = (%d, %v), want (2, nil)", deleted, err)
	}

	remaining, total, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{})
	if err != nil || total != 2 || len(remaining) != 2 || remaining[0].RuleID != "keep-new" || remaining[1].RuleID != "keep-exact" {
		t.Fatalf("remaining relocate_history = (%+v, total=%d, err=%v)", remaining, total, err)
	}

	deletedAgain, err := st.PruneRelocateHistory(ctx, cutoff)
	if err != nil || deletedAgain != 0 {
		t.Fatalf("second PruneRelocateHistory = (%d, %v), want (0, nil)", deletedAgain, err)
	}

	// PruneRelocateHistory must not touch watch_history.
	watchItems, watchTotal, err := st.ListWatchHistory(ctx, WatchHistoryFilter{})
	if err != nil || watchTotal != 1 || len(watchItems) != 1 {
		t.Fatalf("watch_history unexpectedly affected by PruneRelocateHistory: (%+v, %d, %v)", watchItems, watchTotal, err)
	}
}

func TestRelocateHistoryValidationAndFailClosed(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	now := time.Date(2026, time.September, 13, 12, 0, 0, 0, time.UTC)

	assertRelocateHistoryInsertValidation(t, ctx, st, now)
	assertRelocateHistoryFilterAndPruneValidation(t, ctx, st)
	assertRelocateHistoryCorruptedRowsFailClosed(t, ctx, st, now)
	assertRelocateHistoryStoreFailClosed(t, ctx, st, now)
}

func assertRelocateHistoryInsertValidation(t *testing.T, ctx context.Context, st *Store, now time.Time) {
	t.Helper()
	const secretSentinel = "SECRET_TOKEN_DO_NOT_ECHO"
	badRecords := []struct {
		name   string
		mutate func(*RelocateHistoryRecord)
	}{
		{"empty rule_id", func(r *RelocateHistoryRecord) { r.RuleID = "" }},
		{"untrimmed rule_id", func(r *RelocateHistoryRecord) { r.RuleID = " rule-1" }},
		{"ctrl rule_id", func(r *RelocateHistoryRecord) { r.RuleID = "rule\n" + secretSentinel }},
		{"negative task_id", func(r *RelocateHistoryRecord) { r.TaskID = task.TaskID(-1) }},
		{"nul task_name", func(r *RelocateHistoryRecord) { r.TaskName = "bad\x00" + secretSentinel }},
		{"untrimmed protocol", func(r *RelocateHistoryRecord) { r.Protocol = "bt " }},
		{"ctrl protocol", func(r *RelocateHistoryRecord) { r.Protocol = "bt\x07" }},
		{"empty from_dir", func(r *RelocateHistoryRecord) { r.FromDir = "" }},
		{"ctrl from_dir", func(r *RelocateHistoryRecord) { r.FromDir = "/tmp/\n" + secretSentinel }},
		{"ctrl to_dir", func(r *RelocateHistoryRecord) { r.ToDir = "/data/\x7f" + secretSentinel }},
		{"invalid locator_kind", func(r *RelocateHistoryRecord) { r.LocatorKind = "unknown_" + secretSentinel }},
		{"locator_index below -1", func(r *RelocateHistoryRecord) { r.LocatorIndex = -2 }},
		{"invalid verify_mode", func(r *RelocateHistoryRecord) { r.VerifyMode = "sha256_" + secretSentinel }},
		{"empty action", func(r *RelocateHistoryRecord) { r.Action = "" }},
		{"invalid action", func(r *RelocateHistoryRecord) { r.Action = "moved_" + secretSentinel }},
		{"nul detail", func(r *RelocateHistoryRecord) { r.Detail = "err\x00" + secretSentinel }},
		{"zero processed_at", func(r *RelocateHistoryRecord) { r.ProcessedAt = time.Time{} }},
		{"epoch processed_at", func(r *RelocateHistoryRecord) { r.ProcessedAt = time.UnixMilli(0).UTC() }},
		{"negative processed_at", func(r *RelocateHistoryRecord) { r.ProcessedAt = time.UnixMilli(-1).UTC() }},
		{"sub-ms epoch processed_at", func(r *RelocateHistoryRecord) { r.ProcessedAt = time.Unix(0, 500_000).UTC() }},
	}
	for _, tc := range badRecords {
		rec := makeSampleRelocateHistory("rule-1", task.TaskID(1), "relocated", now)
		tc.mutate(&rec)
		err := st.InsertRelocateHistory(ctx, rec)
		if !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("InsertRelocateHistory(%s) = %v, want ErrInvalidArgument", tc.name, err)
		}
		if strings.Contains(err.Error(), secretSentinel) {
			t.Fatalf("InsertRelocateHistory(%s) error leaked input value: %v", tc.name, err)
		}
	}
}

func assertRelocateHistoryFilterAndPruneValidation(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	badFilters := []struct {
		name   string
		filter RelocateHistoryFilter
	}{
		{"untrimmed rule_id", RelocateHistoryFilter{RuleID: " r1"}},
		{"ctrl rule_id", RelocateHistoryFilter{RuleID: "r1\n"}},
		{"negative task_id", RelocateHistoryFilter{TaskID: task.TaskID(-1)}},
		{"invalid action", RelocateHistoryFilter{Action: "bogus"}},
		{"negative limit", RelocateHistoryFilter{Limit: -1}},
		{"negative offset", RelocateHistoryFilter{Offset: -1}},
	}
	for _, tc := range badFilters {
		if _, _, err := st.ListRelocateHistory(ctx, tc.filter); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("ListRelocateHistory(%s) = %v, want ErrInvalidArgument", tc.name, err)
		}
	}

	for _, tc := range []struct {
		name   string
		cutoff time.Time
	}{
		{"zero", time.Time{}},
		{"epoch", time.UnixMilli(0).UTC()},
		{"negative", time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC)},
	} {
		if _, err := st.PruneRelocateHistory(ctx, tc.cutoff); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("PruneRelocateHistory(%s) = %v, want ErrInvalidArgument", tc.name, err)
		}
	}
}

func assertRelocateHistoryCorruptedRowsFailClosed(t *testing.T, ctx context.Context, st *Store, now time.Time) {
	t.Helper()
	if err := st.InsertRelocateHistory(ctx, makeSampleRelocateHistory("corrupt-test", task.TaskID(7), "relocated", now)); err != nil {
		t.Fatalf("seed corrupt-test row: %v", err)
	}
	cases := []struct {
		name    string
		update  string
		restore string
	}{
		{
			"bad locator_kind",
			`UPDATE relocate_history SET locator_kind = 'bogus' WHERE rule_id = 'corrupt-test'`,
			`UPDATE relocate_history SET locator_kind = 'http_json' WHERE rule_id = 'corrupt-test'`,
		},
		{
			"bad verify_mode",
			`UPDATE relocate_history SET verify_mode = 'bogus' WHERE rule_id = 'corrupt-test'`,
			`UPDATE relocate_history SET verify_mode = 'auto' WHERE rule_id = 'corrupt-test'`,
		},
		{
			"bad action",
			`UPDATE relocate_history SET action = 'bogus' WHERE rule_id = 'corrupt-test'`,
			`UPDATE relocate_history SET action = 'relocated' WHERE rule_id = 'corrupt-test'`,
		},
		{
			"non-positive processed_at",
			`UPDATE relocate_history SET processed_at = 0 WHERE rule_id = 'corrupt-test'`,
			fmt.Sprintf(`UPDATE relocate_history SET processed_at = %d WHERE rule_id = 'corrupt-test'`, now.UTC().UnixMilli()),
		},
	}
	for _, tc := range cases {
		if _, err := st.writer.ExecContext(ctx, tc.update); err != nil {
			t.Fatalf("corrupt (%s): %v", tc.name, err)
		}
		if _, _, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{RuleID: "corrupt-test"}); err == nil {
			t.Fatalf("ListRelocateHistory(%s) succeeded, want fail-closed error", tc.name)
		}
		if _, err := st.writer.ExecContext(ctx, tc.restore); err != nil {
			t.Fatalf("restore (%s): %v", tc.name, err)
		}
	}
}

func assertRelocateHistoryStoreFailClosed(t *testing.T, ctx context.Context, st *Store, now time.Time) {
	t.Helper()
	var nilCtx context.Context
	validRec := makeSampleRelocateHistory("rule-1", task.TaskID(1), "relocated", now)
	if err := st.InsertRelocateHistory(nilCtx, validRec); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("InsertRelocateHistory(nil ctx) = %v, want ErrInvalidArgument", err)
	}
	if _, _, err := st.ListRelocateHistory(nilCtx, RelocateHistoryFilter{}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ListRelocateHistory(nil ctx) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.PruneRelocateHistory(nilCtx, now); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("PruneRelocateHistory(nil ctx) = %v, want ErrInvalidArgument", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.InsertRelocateHistory(canceledCtx, validRec); !errors.Is(err, context.Canceled) {
		t.Fatalf("InsertRelocateHistory(canceled) = %v, want context.Canceled", err)
	}
	if _, _, err := st.ListRelocateHistory(canceledCtx, RelocateHistoryFilter{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListRelocateHistory(canceled) = %v, want context.Canceled", err)
	}
	if _, err := st.PruneRelocateHistory(canceledCtx, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("PruneRelocateHistory(canceled) = %v, want context.Canceled", err)
	}

	var nilStore *Store
	var zeroStore Store
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, closed := range []*Store{nilStore, &zeroStore, st} {
		if err := closed.InsertRelocateHistory(ctx, RelocateHistoryRecord{}); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed InsertRelocateHistory = %v, want ErrStoreClosed", err)
		}
		if _, _, err := closed.ListRelocateHistory(ctx, RelocateHistoryFilter{}); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed ListRelocateHistory = %v, want ErrStoreClosed", err)
		}
		if _, err := closed.PruneRelocateHistory(ctx, now); !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("closed PruneRelocateHistory = %v, want ErrStoreClosed", err)
		}
	}
}

func TestRelocateHistoryConcurrentReadWriteSnapshotIsolation(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	base := time.Date(2026, time.September, 14, 12, 0, 0, 0, time.UTC)

	var done atomic.Bool
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(wctx context.Context) error {
			defer done.Store(true)
			return runRelocateHistoryConcurrentWriter(wctx, st, base, 30)
		}); gErr != nil {
			return gErr
		}
		for range 4 {
			if gErr := n.Go(func(rctx context.Context) error {
				return runRelocateHistoryConcurrentReader(rctx, st, &done)
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent relocate_history read/write failed: %v", err)
	}
}

func runRelocateHistoryConcurrentWriter(ctx context.Context, st *Store, base time.Time, rounds int) error {
	for i := 1; i <= rounds; i++ {
		rec := makeSampleRelocateHistory("rule-conc", task.TaskID(i), "relocated", base.Add(time.Duration(i)*time.Second))
		if err := st.InsertRelocateHistory(ctx, rec); err != nil {
			return err
		}
	}
	return nil
}

func runRelocateHistoryConcurrentReader(ctx context.Context, st *Store, done *atomic.Bool) error {
	for iter := 0; !done.Load() || iter < 10; iter++ {
		items, total, err := st.ListRelocateHistory(ctx, RelocateHistoryFilter{RuleID: "rule-conc", Limit: 5})
		if err != nil {
			return err
		}
		if len(items) > total {
			return fmt.Errorf("inconsistent snapshot: len(items)=%d > total=%d", len(items), total)
		}
	}
	return nil
}
