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

func seedV1Database(t *testing.T, ctx context.Context, statePath string, appliedAtMs int64) {
	t.Helper()
	dbPath := filepath.Join(statePath, DefaultDBName)
	raw001, err := fs.ReadFile(migrationsFS, "migrations/001_init.sql")
	if err != nil {
		t.Fatalf("read embedded 001_init.sql: %v", err)
	}
	writer, err := openWriterPool(ctx, dbPath, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("openWriterPool: %v", err)
	}
	defer func() {
		if cErr := writer.Close(); cErr != nil {
			t.Errorf("close v1 writer: %v", cErr)
		}
	}()
	if _, err := writer.ExecContext(ctx, createSchemaMigrationsQ); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := writer.ExecContext(ctx, string(raw001)); err != nil {
		t.Fatalf("apply 001_init.sql: %v", err)
	}
	if _, err := writer.ExecContext(ctx, insertAppliedMigrationQ, 1, appliedAtMs); err != nil {
		t.Fatalf("record migration 1: %v", err)
	}
	if _, err := writer.ExecContext(ctx, insertGlobalOptionQ, "max-concurrent-downloads", "5", appliedAtMs); err != nil {
		t.Fatalf("seed global_options: %v", err)
	}
}

func readMigrationVersions(t *testing.T, ctx context.Context, db *sql.DB) map[int]int64 {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT version, applied_at FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	defer func() { _ = rows.Close() }()

	got := make(map[int]int64)
	for rows.Next() {
		var version int
		var appliedAt int64
		if err := rows.Scan(&version, &appliedAt); err != nil {
			t.Fatalf("scan schema_migrations: %v", err)
		}
		got[version] = appliedAt
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate schema_migrations: %v", err)
	}
	return got
}

func readRuntimeConfigUpdatedAt(t *testing.T, ctx context.Context, st *Store) map[string]int64 {
	t.Helper()
	rows, err := st.reader.QueryContext(ctx, `SELECT key, updated_at FROM runtime_config ORDER BY key ASC`)
	if err != nil {
		t.Fatalf("query runtime_config updated_at: %v", err)
	}
	defer func() { _ = rows.Close() }()

	got := make(map[string]int64)
	for rows.Next() {
		var key string
		var upd int64
		if err := rows.Scan(&key, &upd); err != nil {
			t.Fatalf("scan runtime_config updated_at: %v", err)
		}
		got[key] = upd
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate runtime_config updated_at: %v", err)
	}
	return got
}

func readTableColumns(t *testing.T, ctx context.Context, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		t.Fatalf("PRAGMA table_info(%s): %v", table, err)
	}
	defer func() { _ = rows.Close() }()

	var cols []string
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		cols = append(cols, fmt.Sprintf("%s:%s:nn=%d:pk=%d", name, colType, notNull, pk))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info: %v", err)
	}
	return cols
}

func TestRuntimeConfigMigrationUpgradeAndIdempotency(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := t.TempDir()
	const v1AppliedAt = int64(1_700_000_000_000)

	seedV1Database(t, ctx, statePath, v1AppliedAt)

	st1 := openTestStore(t, statePath, "")
	versions := readMigrationVersions(t, ctx, st1.reader)
	if len(versions) != 5 || versions[1] != v1AppliedAt || versions[2] == 0 || versions[3] == 0 || versions[4] == 0 || versions[5] == 0 {
		t.Fatalf("schema_migrations after upgrade = %v, want versions {1:%d, 2:>0, 3:>0, 4:>0, 5:>0}", versions, v1AppliedAt)
	}
	v2AppliedAt := versions[2]
	v3AppliedAt := versions[3]
	v4AppliedAt := versions[4]
	v5AppliedAt := versions[5]

	cols := readTableColumns(t, ctx, st1.reader, "runtime_config")
	wantCols := []string{"key:TEXT:nn=0:pk=1", "value_json:TEXT:nn=1:pk=0", "updated_at:INTEGER:nn=1:pk=0"}
	if !slices.Equal(cols, wantCols) {
		t.Fatalf("runtime_config schema = %v, want %v", cols, wantCols)
	}
	if _, err := st1.reader.ExecContext(ctx, `DELETE FROM runtime_config`); err == nil {
		t.Fatal("expected reader pool to reject write to runtime_config")
	}

	opts, err := st1.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("GetGlobalOptions after upgrade: %v", err)
	}
	if mc, ok := opts.MaxConcurrentDownloads.Get(); !ok || mc != 5 {
		t.Fatalf("MaxConcurrentDownloads after upgrade = (%d, %v), want (5, true)", mc, ok)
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

func TestRuntimeConfigCRUDAndReopen(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state")

	st := openTestStore(t, statePath, "")

	got, err := st.GetRuntimeConfig(ctx)
	if err != nil {
		t.Fatalf("GetRuntimeConfig(empty): %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("GetRuntimeConfig(empty) = %#v, want non-nil empty map", got)
	}

	tz := time.FixedZone("UTC+8", 8*3600)
	t1 := time.Date(2026, time.July, 1, 10, 20, 30, 123_000_000, tz)
	initial := map[string]string{
		"log.level":       `"debug"`,
		"log.file":        `""`,
		"log.max_backups": `5`,
		"bt.enabled":      `false`,
		"proxy.all_proxy": `null`,
		"proxy.no_proxy":  `["localhost","127.0.0.1"]`,
		"proxy.rules":     `[{"kind":"domain","pattern":"*.example.com"}]`,
		"log.max_size":    `  64  `,
	}
	if err := st.SaveRuntimeConfig(ctx, initial, t1); err != nil {
		t.Fatalf("SaveRuntimeConfig(initial): %v", err)
	}
	got, err = st.GetRuntimeConfig(ctx)
	if err != nil {
		t.Fatalf("GetRuntimeConfig(initial): %v", err)
	}
	if !maps.Equal(got, initial) {
		t.Fatalf("GetRuntimeConfig(initial) = %v, want %v", got, initial)
	}
	got["log.level"] = `"error"`
	got["injected"] = `true`
	reread, err := st.GetRuntimeConfig(ctx)
	if err != nil || !maps.Equal(reread, initial) {
		t.Fatalf("GetRuntimeConfig after caller map mutation = (%v, %v), want %v", reread, err, initial)
	}

	timestamps := readRuntimeConfigUpdatedAt(t, ctx, st)
	for k := range initial {
		if timestamps[k] != t1.UnixMilli() {
			t.Fatalf("updated_at[%q] = %d, want %d", k, timestamps[k], t1.UnixMilli())
		}
	}

	t2 := t1.Add(5 * time.Minute)
	replaced := map[string]string{
		"log.level":  `"warn"`,
		"log.format": `"json"`,
	}
	if err := st.SaveRuntimeConfig(ctx, replaced, t2); err != nil {
		t.Fatalf("SaveRuntimeConfig(replaced): %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st2 := openTestStore(t, statePath, "")
	got, err = st2.GetRuntimeConfig(ctx)
	if err != nil {
		t.Fatalf("GetRuntimeConfig(reopen): %v", err)
	}
	if !maps.Equal(got, replaced) {
		t.Fatalf("GetRuntimeConfig(reopen) = %v, want %v", got, replaced)
	}
	if ts2 := readRuntimeConfigUpdatedAt(t, ctx, st2); !maps.Equal(ts2, map[string]int64{
		"log.format": t2.UnixMilli(),
		"log.level":  t2.UnixMilli(),
	}) {
		t.Fatalf("updated_at after replace = %v, want %d for both keys", ts2, t2.UnixMilli())
	}

	if err := st2.SaveRuntimeConfig(ctx, map[string]string{}, t2.Add(time.Minute)); err != nil {
		t.Fatalf("SaveRuntimeConfig(empty map): %v", err)
	}
	got, err = st2.GetRuntimeConfig(ctx)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("GetRuntimeConfig(after empty save) = (%#v, %v), want non-nil empty map", got, err)
	}

	if err := st2.SaveRuntimeConfig(ctx, map[string]string{"log.level": `"info"`}, t2.Add(2*time.Minute)); err != nil {
		t.Fatalf("SaveRuntimeConfig(re-seed): %v", err)
	}
	if err := st2.SaveRuntimeConfig(ctx, nil, t2.Add(3*time.Minute)); err != nil {
		t.Fatalf("SaveRuntimeConfig(nil map): %v", err)
	}
	got, err = st2.GetRuntimeConfig(ctx)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("GetRuntimeConfig(after nil save) = (%#v, %v), want non-nil empty map", got, err)
	}
}

func TestRuntimeConfigValidationAtomicityAndRollback(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	t1 := time.Date(2026, time.July, 2, 8, 0, 0, 0, time.UTC)
	seed := map[string]string{
		"log.format": `"text"`,
		"log.level":  `"info"`,
	}
	if err := st.SaveRuntimeConfig(ctx, seed, t1); err != nil {
		t.Fatalf("seed SaveRuntimeConfig: %v", err)
	}

	invalidCases := []struct {
		name  string
		key   string
		value string
	}{
		{name: "empty key", key: "", value: `1`},
		{name: "spaces key", key: "   ", value: `1`},
		{name: "tabs newline key", key: "\t\n", value: `1`},
		{name: "leading space key", key: " log.level", value: `"debug"`},
		{name: "trailing space key", key: "log.level ", value: `"debug"`},
		{name: "empty json", key: "log.level", value: ""},
		{name: "whitespace json", key: "log.level", value: " \t\n "},
		{name: "malformed object", key: "log.level", value: `{bad`},
		{name: "trailing comma", key: "proxy.no_proxy", value: `["a",]`},
		{name: "trailing token numbers", key: "log.max_size", value: `1 2`},
		{name: "trailing token objects", key: "proxy.rules", value: `{}[]`},
		{name: "trailing token bools", key: "bt.enabled", value: `true false`},
		{name: "invalid utf8", key: "log.file", value: "\"\xff\""},
		{name: "unpaired surrogate", key: "log.file", value: `"\ud800"`},
		{name: "duplicate object keys", key: "proxy.rules", value: `{"a":1,"a":2}`},
	}

	for _, tc := range invalidCases {
		payload := map[string]string{
			"a.valid": `"keep"`,
			"z.valid": `"keep"`,
		}
		payload[tc.key] = tc.value
		err := st.SaveRuntimeConfig(ctx, payload, t1.Add(time.Hour))
		if !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("case %q: err = %v, want ErrInvalidArgument", tc.name, err)
		}
	}

	const secretSentinel = "SUPER_SECRET_SENTINEL_123"
	err := st.SaveRuntimeConfig(ctx, map[string]string{
		"extproto.s3.secret_access_key": `{` + secretSentinel,
	}, t1.Add(time.Hour))
	if !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("secret sentinel err = %v, want ErrInvalidArgument", err)
	}
	if strings.Contains(err.Error(), secretSentinel) {
		t.Fatalf("error leaked raw value_json payload: %v", err)
	}

	got, err := st.GetRuntimeConfig(ctx)
	if err != nil || !maps.Equal(got, seed) {
		t.Fatalf("after invalid saves: got=(%v, %v), want %v", got, err, seed)
	}
	if ts := readRuntimeConfigUpdatedAt(t, ctx, st); !maps.Equal(ts, map[string]int64{
		"log.format": t1.UnixMilli(),
		"log.level":  t1.UnixMilli(),
	}) {
		t.Fatalf("after invalid saves: updated_at=%v, want %d", ts, t1.UnixMilli())
	}

	if _, err := st.writer.ExecContext(ctx, `
		CREATE TRIGGER fail_second_runtime_config
		BEFORE INSERT ON runtime_config
		WHEN NEW.key = 'log.level'
		BEGIN
			SELECT RAISE(ABORT, 'injected insert failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	err = st.SaveRuntimeConfig(ctx, map[string]string{
		"a.first":   `true`,
		"log.level": `"debug"`,
	}, t1.Add(2*time.Hour))
	if err == nil || !strings.Contains(err.Error(), "injected insert failure") {
		t.Fatalf("expected injected trigger error, got %v", err)
	}
	got, err = st.GetRuntimeConfig(ctx)
	if err != nil || !maps.Equal(got, seed) {
		t.Fatalf("after mid-tx rollback: got=(%v, %v), want %v", got, err, seed)
	}
	if ts := readRuntimeConfigUpdatedAt(t, ctx, st); !maps.Equal(ts, map[string]int64{
		"log.format": t1.UnixMilli(),
		"log.level":  t1.UnixMilli(),
	}) {
		t.Fatalf("after mid-tx rollback: updated_at=%v, want %d", ts, t1.UnixMilli())
	}
	if _, err := st.writer.ExecContext(ctx, `DROP TRIGGER fail_second_runtime_config`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
}

func TestRuntimeConfigFailClosedAndContextErrors(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	now := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)

	var nilStore *Store
	if got, err := nilStore.GetRuntimeConfig(ctx); got != nil || !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("nil.GetRuntimeConfig = (%v, %v), want (nil, ErrStoreClosed)", got, err)
	}
	if err := nilStore.SaveRuntimeConfig(ctx, map[string]string{"log.level": `"info"`}, now); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("nil.SaveRuntimeConfig = %v, want ErrStoreClosed", err)
	}

	var zeroStore Store
	if got, err := zeroStore.GetRuntimeConfig(ctx); got != nil || !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero.GetRuntimeConfig = (%v, %v), want (nil, ErrStoreClosed)", got, err)
	}
	if err := zeroStore.SaveRuntimeConfig(ctx, map[string]string{"log.level": `"info"`}, now); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero.SaveRuntimeConfig = %v, want ErrStoreClosed", err)
	}

	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	if err := st.SaveRuntimeConfig(ctx, map[string]string{"log.level": `"info"`}, now); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var nilCtx context.Context
	if _, err := st.GetRuntimeConfig(nilCtx); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("GetRuntimeConfig(nil ctx) = %v, want ErrInvalidArgument", err)
	}
	if err := st.SaveRuntimeConfig(nilCtx, map[string]string{"log.level": `"debug"`}, now); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("SaveRuntimeConfig(nil ctx) = %v, want ErrInvalidArgument", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.GetRuntimeConfig(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetRuntimeConfig(canceled) = %v, want context.Canceled", err)
	}
	if err := st.SaveRuntimeConfig(canceledCtx, map[string]string{"log.level": `"debug"`}, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("SaveRuntimeConfig(canceled) = %v, want context.Canceled", err)
	}
	if got, err := st.GetRuntimeConfig(ctx); err != nil || !maps.Equal(got, map[string]string{"log.level": `"info"`}) {
		t.Fatalf("after failed context saves: got=(%v, %v), want log.level=info", got, err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got, err := st.GetRuntimeConfig(ctx); got != nil || !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("closed.GetRuntimeConfig = (%v, %v), want (nil, ErrStoreClosed)", got, err)
	}
	if err := st.SaveRuntimeConfig(ctx, map[string]string{"log.level": `"debug"`}, now); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("closed.SaveRuntimeConfig = %v, want ErrStoreClosed", err)
	}
}

func TestRuntimeConfigConcurrentSnapshotIsolation(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")
	base := time.Date(2026, time.July, 4, 0, 0, 0, 0, time.UTC)

	if err := st.SaveRuntimeConfig(ctx, map[string]string{"k.a": `0`, "k.b": `0`}, base); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var done atomic.Bool
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(wctx context.Context) error {
			defer done.Store(true)
			return runRuntimeConfigSnapshotWriter(wctx, st, base, 30)
		}); gErr != nil {
			return gErr
		}
		for range 4 {
			if gErr := n.Go(func(rctx context.Context) error {
				return runRuntimeConfigSnapshotReader(rctx, st, &done)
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

func runRuntimeConfigSnapshotWriter(ctx context.Context, st *Store, base time.Time, rounds int) error {
	for i := 1; i <= rounds; i++ {
		val := fmt.Sprintf("%d", i)
		if err := st.SaveRuntimeConfig(ctx, map[string]string{"k.a": val, "k.b": val}, base.Add(time.Duration(i)*time.Second)); err != nil {
			return err
		}
	}
	return nil
}

func runRuntimeConfigSnapshotReader(ctx context.Context, st *Store, done *atomic.Bool) error {
	for iter := 0; !done.Load() || iter < 10; iter++ {
		snap, err := st.GetRuntimeConfig(ctx)
		if err != nil {
			return err
		}
		if len(snap) != 2 || snap["k.a"] != snap["k.b"] {
			return fmt.Errorf("torn runtime_config snapshot: %v", snap)
		}
	}
	return nil
}
