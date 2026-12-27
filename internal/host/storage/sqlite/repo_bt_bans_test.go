package sqlite

import (
	"context"
	"database/sql"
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

func seedV2Database(t *testing.T, ctx context.Context, statePath string, v1AppliedAt, v2AppliedAt int64) {
	t.Helper()
	dbPath := filepath.Join(statePath, DefaultDBName)
	raw001, err := fs.ReadFile(migrationsFS, "migrations/001_init.sql")
	if err != nil {
		t.Fatalf("read embedded 001_init.sql: %v", err)
	}
	raw002, err := fs.ReadFile(migrationsFS, "migrations/002_runtime_config.sql")
	if err != nil {
		t.Fatalf("read embedded 002_runtime_config.sql: %v", err)
	}
	writer, err := openWriterPool(ctx, dbPath, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("openWriterPool: %v", err)
	}
	defer func() {
		if cErr := writer.Close(); cErr != nil {
			t.Errorf("close v2 writer: %v", cErr)
		}
	}()
	if _, err := writer.ExecContext(ctx, createSchemaMigrationsQ); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := writer.ExecContext(ctx, string(raw001)); err != nil {
		t.Fatalf("apply 001_init.sql: %v", err)
	}
	if _, err := writer.ExecContext(ctx, insertAppliedMigrationQ, 1, v1AppliedAt); err != nil {
		t.Fatalf("record migration 1: %v", err)
	}
	if _, err := writer.ExecContext(ctx, string(raw002)); err != nil {
		t.Fatalf("apply 002_runtime_config.sql: %v", err)
	}
	if _, err := writer.ExecContext(ctx, insertAppliedMigrationQ, 2, v2AppliedAt); err != nil {
		t.Fatalf("record migration 2: %v", err)
	}
	if _, err := writer.ExecContext(ctx, insertGlobalOptionQ, "max-concurrent-downloads", "7", v2AppliedAt); err != nil {
		t.Fatalf("seed global_options: %v", err)
	}
	if _, err := writer.ExecContext(ctx, insertRuntimeConfigQ, "log.level", `"warn"`, v2AppliedAt); err != nil {
		t.Fatalf("seed runtime_config: %v", err)
	}
}

func readBTAntiLeechRowCount(t *testing.T, ctx context.Context, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bt_anti_leech_bans`).Scan(&count); err != nil {
		t.Fatalf("count bt_anti_leech_bans: %v", err)
	}
	return count
}

func makeValidBanRecord(prefix string, bannedAt, expiresAt time.Time) BTAntiLeechBanRecord {
	return BTAntiLeechBanRecord{
		Prefix:        prefix,
		Source:        "auto",
		Reason:        "peer_id",
		Rule:          "builtin:-XL",
		PeerID:        "-XL0012-abcdef123456",
		ClientName:    "XunLei/7.9",
		InfoHash:      "0123456789abcdef0123456789abcdef01234567",
		UploadedBytes: 64 << 20,
		BannedAt:      bannedAt,
		ExpiresAt:     expiresAt,
	}
}

func TestBTAntiLeechBansMigrationV2ToV3AndIdempotency(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := t.TempDir()
	const (
		v1AppliedAt = int64(1_700_000_000_000)
		v2AppliedAt = int64(1_710_000_000_000)
	)

	seedV2Database(t, ctx, statePath, v1AppliedAt, v2AppliedAt)

	st1 := openTestStore(t, statePath, "")
	versions := readMigrationVersions(t, ctx, st1.reader)
	if len(versions) != 5 || versions[1] != v1AppliedAt || versions[2] != v2AppliedAt || versions[3] <= 0 || versions[4] <= 0 || versions[5] <= 0 {
		t.Fatalf("schema_migrations after v2->v5 upgrade = %v, want {1:%d, 2:%d, 3:>0, 4:>0, 5:>0}", versions, v1AppliedAt, v2AppliedAt)
	}
	v3AppliedAt := versions[3]
	v4AppliedAt := versions[4]
	v5AppliedAt := versions[5]

	cols := readTableColumns(t, ctx, st1.reader, "bt_anti_leech_bans")
	wantCols := []string{
		"prefix:TEXT:nn=0:pk=1",
		"source:TEXT:nn=1:pk=0",
		"reason:TEXT:nn=1:pk=0",
		"rule:TEXT:nn=1:pk=0",
		"peer_id:TEXT:nn=1:pk=0",
		"client_name:TEXT:nn=1:pk=0",
		"info_hash:TEXT:nn=1:pk=0",
		"uploaded_bytes:INTEGER:nn=1:pk=0",
		"banned_at:INTEGER:nn=1:pk=0",
		"expires_at:INTEGER:nn=1:pk=0",
	}
	if !slices.Equal(cols, wantCols) {
		t.Fatalf("bt_anti_leech_bans schema = %v, want %v", cols, wantCols)
	}

	var idxName string
	if err := st1.reader.QueryRowContext(
		ctx,
		`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='bt_anti_leech_bans' AND name='idx_bt_anti_leech_bans_expires_at'`,
	).Scan(&idxName); err != nil || idxName != "idx_bt_anti_leech_bans_expires_at" {
		t.Fatalf("expected index idx_bt_anti_leech_bans_expires_at: name=%q err=%v", idxName, err)
	}
	rows, err := st1.reader.QueryContext(ctx, `PRAGMA index_xinfo(idx_bt_anti_leech_bans_expires_at)`)
	if err != nil {
		t.Fatalf("PRAGMA index_xinfo: %v", err)
	}
	var indexedKeyCols []string
	for rows.Next() {
		var seqno, cid, desc, key int
		var name sql.NullString
		var coll string
		if sErr := rows.Scan(&seqno, &cid, &name, &desc, &coll, &key); sErr != nil {
			_ = rows.Close()
			t.Fatalf("scan index_xinfo: %v", sErr)
		}
		if key == 1 {
			indexedKeyCols = append(indexedKeyCols, fmt.Sprintf("%s:desc=%d", name.String, desc))
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		t.Fatalf("iterate index_xinfo: %v", rErr)
	}
	_ = rows.Close()
	if !slices.Equal(indexedKeyCols, []string{"expires_at:desc=0"}) {
		t.Fatalf("idx_bt_anti_leech_bans_expires_at key columns = %v, want [expires_at:desc=0]", indexedKeyCols)
	}

	if _, err := st1.reader.ExecContext(ctx, `DELETE FROM bt_anti_leech_bans`); err == nil {
		t.Fatal("expected reader pool to reject write to bt_anti_leech_bans")
	}

	opts, err := st1.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("GetGlobalOptions after upgrade: %v", err)
	}
	if mc, ok := opts.MaxConcurrentDownloads.Get(); !ok || mc != 7 {
		t.Fatalf("MaxConcurrentDownloads after upgrade = (%d, %v), want (7, true)", mc, ok)
	}
	rtCfg, err := st1.GetRuntimeConfig(ctx)
	if err != nil || !maps.Equal(rtCfg, map[string]string{"log.level": `"warn"`}) {
		t.Fatalf("GetRuntimeConfig after upgrade = (%v, %v), want {log.level:\"warn\"}", rtCfg, err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close after upgrade: %v", err)
	}

	st2 := openTestStore(t, statePath, "")
	versions2 := readMigrationVersions(t, ctx, st2.reader)
	if !maps.Equal(versions2, map[int]int64{1: v1AppliedAt, 2: v2AppliedAt, 3: v3AppliedAt, 4: v4AppliedAt, 5: v5AppliedAt}) {
		t.Fatalf("schema_migrations after reopen = %v, want {1:%d, 2:%d, 3:%d, 4:%d, 5:%d}", versions2, v1AppliedAt, v2AppliedAt, v3AppliedAt, v4AppliedAt, v5AppliedAt)
	}
}

func buildSeedBTAntiLeechRecords(base time.Time, t1Local time.Time) []BTAntiLeechBanRecord {
	return []BTAntiLeechBanRecord{
		{
			Prefix: "198.51.100.1/32", Source: "auto", Reason: "peer_id",
			Rule: "builtin:-XL", PeerID: "-XL0012-1234", ClientName: "迅雷/7.9",
			InfoHash: "0123456789abcdef0123456789abcdef01234567", UploadedBytes: 128 << 20,
			BannedAt: t1Local, ExpiresAt: t1Local.Add(6 * time.Hour),
		},
		{
			Prefix: "198.51.100.2/32", Source: "auto", Reason: "client_name",
			Rule: "builtin:thunder", ClientName: "Thunder/9",
			BannedAt: base, ExpiresAt: base.Add(5 * time.Hour),
		},
		{
			Prefix: "198.51.100.3/32", Source: "auto", Reason: "progress_rewind",
			Rule: "rewind>5%", UploadedBytes: 32 << 20,
			BannedAt: base, ExpiresAt: base.Add(4 * time.Hour),
		},
		{
			Prefix: "198.51.100.4/32", Source: "auto", Reason: "progress_stall",
			Rule: "stall>10m", UploadedBytes: 64 << 20,
			BannedAt: base, ExpiresAt: base.Add(3 * time.Hour),
		},
		{
			Prefix: "198.51.100.5/32", Source: "auto", Reason: "excessive_upload",
			Rule: "ratio>1.1", UploadedBytes: 96 << 20,
			BannedAt: base, ExpiresAt: base.Add(2 * time.Hour),
		},
		{
			Prefix: "2001:db8:abcd::/64", Source: "manual", Reason: "manual",
			Rule: "operator ban", UploadedBytes: 0,
			BannedAt: base, ExpiresAt: base.Add(1 * time.Hour),
		},
	}
}

func assertBTAntiLeechReopenAndClear(
	t *testing.T,
	ctx context.Context,
	statePath string,
	base, cutoff time.Time,
	updated, addedInCombo, keepBoundary BTAntiLeechBanRecord,
) {
	t.Helper()
	st2 := openTestStore(t, statePath, "")
	gotAfterReopen, err := st2.ListActiveBTAntiLeechBans(ctx, cutoff, 20)
	if err != nil {
		t.Fatalf("ListActiveBTAntiLeechBans(after reopen): %v", err)
	}
	wantPrefixes := []string{
		"198.51.100.2/32",
		"198.51.100.7/32",
		"198.51.100.1/32",
		"198.51.100.6/32",
	}
	gotPrefixes := make([]string, len(gotAfterReopen))
	for i, r := range gotAfterReopen {
		gotPrefixes[i] = r.Prefix
	}
	if !slices.Equal(gotPrefixes, wantPrefixes) {
		t.Fatalf("prefixes after reopen = %v, want %v", gotPrefixes, wantPrefixes)
	}
	if gotAfterReopen[0] != updated || gotAfterReopen[1] != addedInCombo || gotAfterReopen[3] != keepBoundary {
		t.Fatalf("records after reopen mismatch: %#v", gotAfterReopen)
	}

	freshAfterClear := makeValidBanRecord("203.0.113.10/32", base.Add(3*time.Hour), base.Add(48*time.Hour))
	purged, err := st2.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		ClearAll:    true,
		PurgeBefore: base.Add(100 * time.Hour),
		Deletes:     []string{"203.0.113.10/32"},
		Upserts:     []BTAntiLeechBanRecord{freshAfterClear},
	})
	if err != nil || purged != 0 {
		t.Fatalf("ApplyBTAntiLeechBanBatch(ClearAll+Upserts) = (%d, %v), want (0, nil)", purged, err)
	}
	got, err := st2.ListActiveBTAntiLeechBans(ctx, base, 10)
	if err != nil || !slices.Equal(got, []BTAntiLeechBanRecord{freshAfterClear}) {
		t.Fatalf("after ClearAll+Upserts = (%#v, %v), want [%#v]", got, err, freshAfterClear)
	}

	purged, err = st2.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{ClearAll: true})
	if err != nil || purged != 0 {
		t.Fatalf("ApplyBTAntiLeechBanBatch(ClearAll) = (%d, %v), want (0, nil)", purged, err)
	}
	if count := readBTAntiLeechRowCount(t, ctx, st2.reader); count != 0 {
		t.Fatalf("row count after ClearAll = %d, want 0", count)
	}
}

func TestBTAntiLeechBansCRUDPurgeClearAndReopen(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state")

	st := openTestStore(t, statePath, "")
	base := time.Date(2026, time.August, 1, 12, 0, 0, 0, time.UTC)

	got, err := st.ListActiveBTAntiLeechBans(ctx, base, 100)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("ListActiveBTAntiLeechBans(empty) = (%#v, %v), want non-nil empty slice", got, err)
	}
	if purged, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{}); err != nil || purged != 0 {
		t.Fatalf("ApplyBTAntiLeechBanBatch(empty) = (%d, %v), want (0, nil)", purged, err)
	}

	tz := time.FixedZone("UTC+8", 8*3600)
	t1Local := time.Date(2026, time.August, 1, 20, 0, 0, 123_999_000, tz)
	seed := buildSeedBTAntiLeechRecords(base, t1Local)
	if purged, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{Upserts: seed}); err != nil || purged != 0 {
		t.Fatalf("ApplyBTAntiLeechBanBatch(seed) = (%d, %v), want (0, nil)", purged, err)
	}
	got, err = st.ListActiveBTAntiLeechBans(ctx, base, 10)
	if err != nil {
		t.Fatalf("ListActiveBTAntiLeechBans(seed): %v", err)
	}
	wantSeed := slices.Clone(seed)
	wantSeed[0].BannedAt = time.UnixMilli(t1Local.UTC().UnixMilli()).UTC()
	wantSeed[0].ExpiresAt = time.UnixMilli(t1Local.Add(6 * time.Hour).UTC().UnixMilli()).UTC()
	if !slices.Equal(got, wantSeed) {
		t.Fatalf("ListActiveBTAntiLeechBans(seed) =\n%#v\nwant\n%#v", got, wantSeed)
	}

	updated := BTAntiLeechBanRecord{
		Prefix: "198.51.100.2/32", Source: "manual", Reason: "manual",
		Rule: "escalated manual ban", BannedAt: base.Add(10 * time.Minute), ExpiresAt: base.Add(24 * time.Hour),
	}
	if purged, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{Upserts: []BTAntiLeechBanRecord{updated}}); err != nil || purged != 0 {
		t.Fatalf("ApplyBTAntiLeechBanBatch(overwrite) = (%d, %v), want (0, nil)", purged, err)
	}
	if got, err = st.ListActiveBTAntiLeechBans(ctx, base, 1); err != nil || len(got) != 1 || got[0] != updated {
		t.Fatalf("after overwrite top record = (%#v, %v), want %#v", got, err, updated)
	}

	if purged, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		Deletes: []string{"198.51.100.3/32", "203.0.113.250/32"},
	}); err != nil || purged != 0 {
		t.Fatalf("ApplyBTAntiLeechBanBatch(delete) = (%d, %v), want (0, nil)", purged, err)
	}
	if count := readBTAntiLeechRowCount(t, ctx, st.reader); count != 5 {
		t.Fatalf("row count after delete = %d, want 5", count)
	}

	cutoff := base.Add(2 * time.Hour)
	keepBoundary := makeValidBanRecord("198.51.100.6/32", base, cutoff.Add(time.Millisecond))
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{Upserts: []BTAntiLeechBanRecord{keepBoundary}}); err != nil {
		t.Fatalf("upsert keepBoundary: %v", err)
	}
	addedInCombo := makeValidBanRecord("198.51.100.7/32", base.Add(time.Minute), base.Add(12*time.Hour))
	purged, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		PurgeBefore: cutoff,
		Deletes:     []string{"198.51.100.4/32"},
		Upserts:     []BTAntiLeechBanRecord{addedInCombo},
	})
	if err != nil || purged != 2 {
		t.Fatalf("combined batch = (%d, %v), want (2, nil)", purged, err)
	}
	if count := readBTAntiLeechRowCount(t, ctx, st.reader); count != 4 {
		t.Fatalf("physical row count after combined batch = %d, want 4", count)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertBTAntiLeechReopenAndClear(t, ctx, statePath, base, cutoff, updated, addedInCombo, keepBoundary)
}

func TestBTAntiLeechBansListOrderingLimitAndBoundaries(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	now := time.Date(2026, time.August, 2, 10, 0, 0, 0, time.UTC)
	records := []BTAntiLeechBanRecord{
		makeValidBanRecord("198.51.100.1/32", now.Add(-2*time.Hour), now.Add(-time.Millisecond)),
		makeValidBanRecord("198.51.100.2/32", now.Add(-2*time.Hour), now),
		makeValidBanRecord("198.51.100.3/32", now.Add(-1*time.Hour), now.Add(time.Millisecond)),
		makeValidBanRecord("198.51.100.20/32", now.Add(-1*time.Hour), now.Add(2*time.Hour)),
		makeValidBanRecord("198.51.100.10/32", now.Add(-1*time.Hour), now.Add(2*time.Hour)),
		makeValidBanRecord("2001:db8::/64", now.Add(-1*time.Hour), now.Add(5*time.Hour)),
		makeValidBanRecord("198.51.100.30/32", now.Add(-1*time.Hour), now.Add(5*time.Hour)),
	}
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{Upserts: records}); err != nil {
		t.Fatalf("seed records: %v", err)
	}

	for _, badLimit := range []int{0, -1, -100} {
		got, err := st.ListActiveBTAntiLeechBans(ctx, now, badLimit)
		if got != nil || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("ListActiveBTAntiLeechBans(limit=%d) = (%v, %v), want (nil, ErrInvalidArgument)", badLimit, got, err)
		}
	}

	badNowCases := []struct {
		name string
		ts   time.Time
	}{
		{"zero", time.Time{}},
		{"epoch_zero", time.UnixMilli(0).UTC()},
		{"sub_ms", time.Unix(0, 500_000).UTC()},
		{"negative", time.UnixMilli(-1000).UTC()},
	}
	for _, tc := range badNowCases {
		got, err := st.ListActiveBTAntiLeechBans(ctx, tc.ts, 10)
		if got != nil || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("ListActiveBTAntiLeechBans(now=%s) = (%v, %v), want (nil, ErrInvalidArgument)", tc.name, got, err)
		}
	}

	allActive, err := st.ListActiveBTAntiLeechBans(ctx, now, 100)
	if err != nil {
		t.Fatalf("ListActiveBTAntiLeechBans(all): %v", err)
	}
	wantOrder := []string{
		"198.51.100.30/32",
		"2001:db8::/64",
		"198.51.100.10/32",
		"198.51.100.20/32",
		"198.51.100.3/32",
	}
	gotOrder := make([]string, len(allActive))
	for i, rec := range allActive {
		gotOrder[i] = rec.Prefix
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("active order = %v, want %v", gotOrder, wantOrder)
	}

	top3, err := st.ListActiveBTAntiLeechBans(ctx, now, 3)
	if err != nil {
		t.Fatalf("ListActiveBTAntiLeechBans(limit=3): %v", err)
	}
	if !slices.Equal(top3, allActive[:3]) {
		t.Fatalf("top3 = %#v, want %#v", top3, allActive[:3])
	}

	noneActive, err := st.ListActiveBTAntiLeechBans(ctx, now.Add(6*time.Hour), 10)
	if err != nil {
		t.Fatalf("ListActiveBTAntiLeechBans(all expired): %v", err)
	}
	if noneActive == nil || len(noneActive) != 0 {
		t.Fatalf("ListActiveBTAntiLeechBans(all expired) = %#v, want non-nil empty slice", noneActive)
	}
}

func TestBTAntiLeechBansValidationRedactionAndRollback(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	now := time.Date(2026, time.August, 3, 8, 0, 0, 0, time.UTC)
	expiredSeed := makeValidBanRecord("198.51.100.1/32", now.Add(-2*time.Hour), now.Add(-time.Hour))
	activeSeed := makeValidBanRecord("198.51.100.2/32", now.Add(-time.Hour), now.Add(4*time.Hour))
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		Upserts: []BTAntiLeechBanRecord{expiredSeed, activeSeed},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	eqRec := makeValidBanRecord("198.51.100.3/32", now, now)
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		Upserts: []BTAntiLeechBanRecord{eqRec},
	}); err != nil {
		t.Fatalf("ExpiresAt == BannedAt rejected unexpectedly: %v", err)
	}
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		Deletes: []string{eqRec.Prefix},
	}); err != nil {
		t.Fatalf("cleanup eqRec: %v", err)
	}

	badPurgeTimes := []struct {
		name string
		ts   time.Time
	}{
		{"epoch_zero", time.UnixMilli(0).UTC()},
		{"sub_ms", time.Unix(0, 500_000).UTC()},
		{"negative", time.UnixMilli(-1000).UTC()},
	}
	for _, tc := range badPurgeTimes {
		if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
			ClearAll:    true,
			PurgeBefore: tc.ts,
		}); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("invalid purge_before %s: err = %v, want ErrInvalidArgument", tc.name, err)
		}
	}

	badDeletes := []string{"", "   ", " 198.51.100.1/32", "198.51.100.1/32 ", "198.51.100.1/32\n", "198.51.100.1/32\x00", "198.51.100.1/32\x7f"}
	for _, bad := range badDeletes {
		if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
			ClearAll: true,
			Deletes:  []string{"198.51.100.2/32", bad},
		}); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("invalid delete %q: err = %v, want ErrInvalidArgument", bad, err)
		}
	}

	validBase := makeValidBanRecord("198.51.100.50/32", now, now.Add(time.Hour))
	mutate := func(fn func(*BTAntiLeechBanRecord)) BTAntiLeechBanRecord {
		r := validBase
		fn(&r)
		return r
	}
	invalidUpserts := []struct {
		name string
		rec  BTAntiLeechBanRecord
	}{
		{"empty prefix", mutate(func(r *BTAntiLeechBanRecord) { r.Prefix = "" })},
		{"padded prefix", mutate(func(r *BTAntiLeechBanRecord) { r.Prefix = " 198.51.100.50/32" })},
		{"ctrl prefix", mutate(func(r *BTAntiLeechBanRecord) { r.Prefix = "198.51.100.50/32\r" })},
		{"empty source", mutate(func(r *BTAntiLeechBanRecord) { r.Source = "" })},
		{"unknown source", mutate(func(r *BTAntiLeechBanRecord) { r.Source = "static" })},
		{"uppercase source", mutate(func(r *BTAntiLeechBanRecord) { r.Source = "AUTO" })},
		{"empty reason", mutate(func(r *BTAntiLeechBanRecord) { r.Reason = "" })},
		{"unknown reason", mutate(func(r *BTAntiLeechBanRecord) { r.Reason = "bad_actor" })},
		{"ctrl rule NUL", mutate(func(r *BTAntiLeechBanRecord) { r.Rule = "a\x00b" })},
		{"ctrl rule tab", mutate(func(r *BTAntiLeechBanRecord) { r.Rule = "a\tb" })},
		{"ctrl peer_id LF", mutate(func(r *BTAntiLeechBanRecord) { r.PeerID = "-XL\n1234" })},
		{"ctrl client_name ESC", mutate(func(r *BTAntiLeechBanRecord) { r.ClientName = "evil\x1b[31m" })},
		{"ctrl info_hash DEL", mutate(func(r *BTAntiLeechBanRecord) { r.InfoHash = "abcd\x7f" })},
		{"negative uploaded_bytes", mutate(func(r *BTAntiLeechBanRecord) { r.UploadedBytes = -1 })},
		{"zero banned_at", mutate(func(r *BTAntiLeechBanRecord) { r.BannedAt = time.Time{} })},
		{"epoch zero banned_at", mutate(func(r *BTAntiLeechBanRecord) { r.BannedAt = time.UnixMilli(0).UTC() })},
		{"sub-ms banned_at", mutate(func(r *BTAntiLeechBanRecord) { r.BannedAt = time.Unix(0, 500_000).UTC() })},
		{"negative banned_at", mutate(func(r *BTAntiLeechBanRecord) { r.BannedAt = time.UnixMilli(-1000).UTC() })},
		{"zero expires_at", mutate(func(r *BTAntiLeechBanRecord) { r.ExpiresAt = time.Time{} })},
		{"expires_at before banned_at", mutate(func(r *BTAntiLeechBanRecord) { r.ExpiresAt = r.BannedAt.Add(-time.Millisecond) })},
	}
	for _, tc := range invalidUpserts {
		batch := BTAntiLeechBanBatch{
			ClearAll: true,
			Upserts:  []BTAntiLeechBanRecord{validBase, tc.rec},
		}
		if _, err := st.ApplyBTAntiLeechBanBatch(ctx, batch); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("case %q: err = %v, want ErrInvalidArgument", tc.name, err)
		}
	}

	assertBTAntiLeechErrorRedaction(t, ctx, st, now, validBase)

	if count := readBTAntiLeechRowCount(t, ctx, st.reader); count != 2 {
		t.Fatalf("row count after invalid batches = %d, want 2", count)
	}

	assertBTAntiLeechMidTxRollback(t, ctx, st, now, activeSeed)
}

func assertBTAntiLeechErrorRedaction(t *testing.T, ctx context.Context, st *Store, now time.Time, validBase BTAntiLeechBanRecord) {
	t.Helper()
	const secretSentinel = "RAW_PEER_SENTINEL_XYZ_987"
	mutate := func(fn func(*BTAntiLeechBanRecord)) BTAntiLeechBanRecord {
		r := validBase
		fn(&r)
		return r
	}

	_, delErr := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		Deletes: []string{secretSentinel + "\n"},
	})
	if !errors.Is(delErr, ports.ErrInvalidArgument) || strings.Contains(delErr.Error(), secretSentinel) {
		t.Fatalf("no-echo delete prefix err = %v, want ErrInvalidArgument without sentinel", delErr)
	}
	noEchoCases := []struct {
		name string
		rec  BTAntiLeechBanRecord
	}{
		{"prefix", mutate(func(r *BTAntiLeechBanRecord) { r.Prefix = secretSentinel + "\n" })},
		{"rule", mutate(func(r *BTAntiLeechBanRecord) { r.Rule = secretSentinel + "\n" })},
		{"peer_id", mutate(func(r *BTAntiLeechBanRecord) { r.PeerID = secretSentinel + "\x00" })},
		{"client_name", mutate(func(r *BTAntiLeechBanRecord) { r.ClientName = secretSentinel + "\r" })},
		{"info_hash", mutate(func(r *BTAntiLeechBanRecord) { r.InfoHash = secretSentinel + "\x7f" })},
	}
	for _, tc := range noEchoCases {
		_, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{Upserts: []BTAntiLeechBanRecord{tc.rec}})
		if !errors.Is(err, ports.ErrInvalidArgument) || strings.Contains(err.Error(), secretSentinel) {
			t.Fatalf("no-echo %q err = %v, want ErrInvalidArgument without sentinel", tc.name, err)
		}
	}

	const sqlPrefixSentinel = "SECRET_SQL_PREFIX_SENTINEL_42"
	if _, err := st.writer.ExecContext(ctx, `
		CREATE TRIGGER fail_redaction_upsert
		BEFORE INSERT ON bt_anti_leech_bans
		WHEN NEW.prefix = 'SECRET_SQL_PREFIX_SENTINEL_42'
		BEGIN
			SELECT RAISE(ABORT, 'injected redaction upsert failure');
		END;
	`); err != nil {
		t.Fatalf("create fail_redaction_upsert trigger: %v", err)
	}
	defer func() { _, _ = st.writer.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_redaction_upsert`) }()

	_, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		Upserts: []BTAntiLeechBanRecord{makeValidBanRecord(sqlPrefixSentinel, now, now.Add(time.Hour))},
	})
	if err == nil || !strings.Contains(err.Error(), "upserts[0]") || strings.Contains(err.Error(), sqlPrefixSentinel) {
		t.Fatalf("upsert SQL error = %v, want upserts[0] without echoing raw prefix", err)
	}
	if _, err := st.writer.ExecContext(ctx, `DROP TRIGGER fail_redaction_upsert`); err != nil {
		t.Fatalf("drop fail_redaction_upsert trigger: %v", err)
	}

	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		Upserts: []BTAntiLeechBanRecord{makeValidBanRecord(sqlPrefixSentinel, now, now.Add(time.Hour))},
	}); err != nil {
		t.Fatalf("seed sqlPrefixSentinel for delete trigger: %v", err)
	}
	if _, err := st.writer.ExecContext(ctx, `
		CREATE TRIGGER fail_redaction_delete
		BEFORE DELETE ON bt_anti_leech_bans
		WHEN OLD.prefix = 'SECRET_SQL_PREFIX_SENTINEL_42'
		BEGIN
			SELECT RAISE(ABORT, 'injected redaction delete failure');
		END;
	`); err != nil {
		t.Fatalf("create fail_redaction_delete trigger: %v", err)
	}
	defer func() { _, _ = st.writer.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_redaction_delete`) }()

	_, err = st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{Deletes: []string{sqlPrefixSentinel}})
	if err == nil || !strings.Contains(err.Error(), "deletes[0]") || strings.Contains(err.Error(), sqlPrefixSentinel) {
		t.Fatalf("delete SQL error = %v, want deletes[0] without echoing raw prefix", err)
	}
	if _, err := st.writer.ExecContext(ctx, `DROP TRIGGER fail_redaction_delete`); err != nil {
		t.Fatalf("drop fail_redaction_delete trigger: %v", err)
	}
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{Deletes: []string{sqlPrefixSentinel}}); err != nil {
		t.Fatalf("cleanup sqlPrefixSentinel: %v", err)
	}
}

func assertBTAntiLeechMidTxRollback(t *testing.T, ctx context.Context, st *Store, now time.Time, activeSeed BTAntiLeechBanRecord) {
	t.Helper()
	if _, err := st.writer.ExecContext(ctx, `
		CREATE TRIGGER fail_second_bt_ban
		BEFORE INSERT ON bt_anti_leech_bans
		WHEN NEW.prefix = '198.51.100.99/32'
		BEGIN
			SELECT RAISE(ABORT, 'injected bt ban upsert failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer func() { _, _ = st.writer.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_second_bt_ban`) }()

	purged, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{
		PurgeBefore: now,
		Deletes:     []string{activeSeed.Prefix},
		Upserts: []BTAntiLeechBanRecord{
			makeValidBanRecord("198.51.100.88/32", now, now.Add(time.Hour)),
			makeValidBanRecord("198.51.100.99/32", now, now.Add(time.Hour)),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "injected bt ban upsert failure") {
		t.Fatalf("expected injected trigger failure, got (%d, %v)", purged, err)
	}
	if purged != 0 {
		t.Fatalf("rolled-back batch must report purged=0, got %d", purged)
	}
	if count := readBTAntiLeechRowCount(t, ctx, st.reader); count != 2 {
		t.Fatalf("row count after mid-tx rollback = %d, want 2", count)
	}
	got, err := st.ListActiveBTAntiLeechBans(ctx, now, 10)
	if err != nil || !slices.Equal(got, []BTAntiLeechBanRecord{activeSeed}) {
		t.Fatalf("active bans after mid-tx rollback = (%#v, %v), want [%#v]", got, err, activeSeed)
	}
}

func TestBTAntiLeechBansFailClosedAndContextErrors(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	now := time.Date(2026, time.August, 4, 0, 0, 0, 0, time.UTC)
	validBatch := BTAntiLeechBanBatch{
		Upserts: []BTAntiLeechBanRecord{makeValidBanRecord("198.51.100.1/32", now, now.Add(time.Hour))},
	}

	var nilStore *Store
	if got, err := nilStore.ListActiveBTAntiLeechBans(ctx, now, 10); got != nil || !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("nil.ListActiveBTAntiLeechBans = (%v, %v), want (nil, ErrStoreClosed)", got, err)
	}
	if _, err := nilStore.ApplyBTAntiLeechBanBatch(ctx, validBatch); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("nil.ApplyBTAntiLeechBanBatch(valid) = %v, want ErrStoreClosed", err)
	}
	if _, err := nilStore.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("nil.ApplyBTAntiLeechBanBatch(empty) = %v, want ErrStoreClosed", err)
	}

	var zeroStore Store
	if got, err := zeroStore.ListActiveBTAntiLeechBans(ctx, now, 10); got != nil || !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero.ListActiveBTAntiLeechBans = (%v, %v), want (nil, ErrStoreClosed)", got, err)
	}
	if _, err := zeroStore.ApplyBTAntiLeechBanBatch(ctx, validBatch); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero.ApplyBTAntiLeechBanBatch(valid) = %v, want ErrStoreClosed", err)
	}
	if _, err := zeroStore.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero.ApplyBTAntiLeechBanBatch(empty) = %v, want ErrStoreClosed", err)
	}

	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, validBatch); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var nilCtx context.Context
	if _, err := st.ListActiveBTAntiLeechBans(nilCtx, now, 10); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ListActiveBTAntiLeechBans(nil ctx) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.ApplyBTAntiLeechBanBatch(nilCtx, validBatch); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ApplyBTAntiLeechBanBatch(nil ctx) = %v, want ErrInvalidArgument", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.ListActiveBTAntiLeechBans(canceledCtx, now, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListActiveBTAntiLeechBans(canceled) = %v, want context.Canceled", err)
	}
	if _, err := st.ApplyBTAntiLeechBanBatch(canceledCtx, BTAntiLeechBanBatch{ClearAll: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ApplyBTAntiLeechBanBatch(canceled) = %v, want context.Canceled", err)
	}
	if count := readBTAntiLeechRowCount(t, ctx, st.reader); count != 1 {
		t.Fatalf("row count after canceled ClearAll = %d, want 1", count)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got, err := st.ListActiveBTAntiLeechBans(ctx, now, 10); got != nil || !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("closed.ListActiveBTAntiLeechBans = (%v, %v), want (nil, ErrStoreClosed)", got, err)
	}
	if got, err := st.ListActiveBTAntiLeechBans(ctx, now, 0); got != nil || !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("closed.ListActiveBTAntiLeechBans(limit=0) = (%v, %v), want (nil, ErrStoreClosed)", got, err)
	}
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, validBatch); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("closed.ApplyBTAntiLeechBanBatch(valid) = %v, want ErrStoreClosed", err)
	}
	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, BTAntiLeechBanBatch{}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("closed.ApplyBTAntiLeechBanBatch(empty) = %v, want ErrStoreClosed", err)
	}
}

func TestBTAntiLeechBansConcurrentSnapshotIsolation(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	base := time.Date(2026, time.August, 5, 0, 0, 0, 0, time.UTC)

	if _, err := st.ApplyBTAntiLeechBanBatch(ctx, makeSnapshotBanBatch(base, 0)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var done atomic.Bool
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(wctx context.Context) error {
			defer done.Store(true)
			return runBTAntiLeechSnapshotWriter(wctx, st, base, 30)
		}); gErr != nil {
			return gErr
		}
		for range 4 {
			if gErr := n.Go(func(rctx context.Context) error {
				return runBTAntiLeechSnapshotReader(rctx, st, base, &done)
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent snapshot isolation failed: %v", err)
	}
}

func makeSnapshotBanBatch(base time.Time, gen int) BTAntiLeechBanBatch {
	tag := fmt.Sprintf("gen-%d", gen)
	r1 := makeValidBanRecord("198.51.100.1/32", base, base.Add(2*time.Hour))
	r2 := makeValidBanRecord("198.51.100.2/32", base, base.Add(time.Hour))
	r1.Rule = tag
	r2.Rule = tag
	return BTAntiLeechBanBatch{ClearAll: true, Upserts: []BTAntiLeechBanRecord{r1, r2}}
}

func runBTAntiLeechSnapshotWriter(ctx context.Context, st *Store, base time.Time, rounds int) error {
	for i := 1; i <= rounds; i++ {
		if _, err := st.ApplyBTAntiLeechBanBatch(ctx, makeSnapshotBanBatch(base, i)); err != nil {
			return err
		}
	}
	return nil
}

func runBTAntiLeechSnapshotReader(ctx context.Context, st *Store, base time.Time, done *atomic.Bool) error {
	for iter := 0; !done.Load() || iter < 10; iter++ {
		snap, err := st.ListActiveBTAntiLeechBans(ctx, base, 10)
		if err != nil {
			return err
		}
		if len(snap) != 2 || snap[0].Rule != snap[1].Rule {
			return fmt.Errorf("torn bt_anti_leech_bans snapshot: %#v", snap)
		}
	}
	return nil
}
