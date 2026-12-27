package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wentf9/kakera/core/osfs"
)

type dbSnapshot struct {
	userVersion int
	tables      []string
	migrations  map[int]int64
	sentinelVal string
}

func seedRawDatabase(t *testing.T, ctx context.Context, statePath string, setup func(*sql.DB)) string {
	t.Helper()
	dbPath := filepath.Join(statePath, DefaultDBName)
	writer, err := openWriterPool(ctx, dbPath, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("openWriterPool: %v", err)
	}
	defer func() {
		if cErr := writer.Close(); cErr != nil {
			t.Errorf("close raw seed writer: %v", cErr)
		}
	}()
	setup(writer)
	return dbPath
}

func snapshotRawDatabase(t *testing.T, ctx context.Context, dbPath string, sentinelQuery string) dbSnapshot {
	t.Helper()
	writer, err := openWriterPool(ctx, dbPath, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("openWriterPool(snapshot): %v", err)
	}
	defer func() {
		if cErr := writer.Close(); cErr != nil {
			t.Errorf("close snapshot writer: %v", cErr)
		}
	}()

	userVer, err := readUserVersion(ctx, writer)
	if err != nil {
		t.Fatalf("readUserVersion: %v", err)
	}
	rows, err := writer.QueryContext(ctx, selectUserTablesQ+` ORDER BY name ASC`)
	if err != nil {
		t.Fatalf("query sqlite_master tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatalf("scan table name: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("iterate sqlite_master: %v", err)
	}
	_ = rows.Close()

	var migs map[int]int64
	if slices.Contains(tables, "schema_migrations") {
		migs = readMigrationVersions(t, ctx, writer)
	}
	var sentinel string
	if sentinelQuery != "" {
		if err := writer.QueryRowContext(ctx, sentinelQuery).Scan(&sentinel); err != nil {
			t.Fatalf("sentinel query %q: %v", sentinelQuery, err)
		}
	}
	return dbSnapshot{
		userVersion: userVer,
		tables:      tables,
		migrations:  migs,
		sentinelVal: sentinel,
	}
}

func assertSnapshotsEqual(t *testing.T, label string, before, after dbSnapshot) {
	t.Helper()
	if before.userVersion != after.userVersion ||
		!slices.Equal(before.tables, after.tables) ||
		!maps.Equal(before.migrations, after.migrations) ||
		before.sentinelVal != after.sentinelVal {
		t.Fatalf("%s: rejected database was mutated!\nbefore=%+v\nafter =%+v", label, before, after)
	}
}

func TestMigrate_FreshBootstrapAndIdempotentReopen(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := t.TempDir()

	st1 := openTestStore(t, statePath, "")
	userVer, err := readUserVersion(ctx, st1.reader)
	if err != nil || userVer != SchemaUserVersion {
		t.Fatalf("fresh DB PRAGMA user_version = (%d, %v), want (%d, nil)", userVer, err, SchemaUserVersion)
	}
	versions1 := readMigrationVersions(t, ctx, st1.reader)
	if len(versions1) != 1 || versions1[1] <= 0 {
		t.Fatalf("fresh DB schema_migrations = %v, want {1:>0}", versions1)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close st1: %v", err)
	}

	st2 := openTestStore(t, statePath, "")
	userVer2, err := readUserVersion(ctx, st2.reader)
	if err != nil || userVer2 != SchemaUserVersion {
		t.Fatalf("reopened DB PRAGMA user_version = (%d, %v), want (%d, nil)", userVer2, err, SchemaUserVersion)
	}
	versions2 := readMigrationVersions(t, ctx, st2.reader)
	if !maps.Equal(versions1, versions2) {
		t.Fatalf("reopen mutated schema_migrations: before=%v after=%v", versions1, versions2)
	}
}

func TestMigrate_RejectsIncompatibleSchemasWithoutMutation(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()

	cases := []struct {
		name          string
		setup         func(*testing.T, *sql.DB)
		sentinelQuery string
	}{
		{
			name: "legacy_v1_to_v5_user_version_0",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, createSchemaMigrationsQ)
				for ver := 1; ver <= 5; ver++ {
					mustExecSQL(t, db, insertAppliedMigrationQ, ver, int64(1_700_000_000_000+ver))
				}
				mustExecSQL(t, db, `CREATE TABLE legacy_tasks (id INTEGER PRIMARY KEY, gid TEXT NOT NULL)`)
				mustExecSQL(t, db, `INSERT INTO legacy_tasks (id, gid) VALUES (1, '0000000000000001')`)
			},
			sentinelQuery: `SELECT gid FROM legacy_tasks WHERE id = 1`,
		},
		{
			name: "legacy_partial_v1_user_version_0",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, createSchemaMigrationsQ)
				mustExecSQL(t, db, insertAppliedMigrationQ, 1, int64(1_700_000_000_001))
				mustExecSQL(t, db, `CREATE TABLE global_options (key TEXT PRIMARY KEY, value_json TEXT NOT NULL)`)
				mustExecSQL(t, db, `INSERT INTO global_options (key, value_json) VALUES ('k', '"v"')`)
			},
			sentinelQuery: `SELECT value_json FROM global_options WHERE key = 'k'`,
		},
		{
			name: "non_empty_unversioned_user_version_0",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, `CREATE TABLE foreign_app (id INTEGER PRIMARY KEY, val TEXT NOT NULL)`)
				mustExecSQL(t, db, `INSERT INTO foreign_app (id, val) VALUES (7, 'untouched')`)
			},
			sentinelQuery: `SELECT val FROM foreign_app WHERE id = 7`,
		},
		{
			name: "older_user_version_between_0_and_100",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, `CREATE TABLE old_data (val TEXT NOT NULL)`)
				mustExecSQL(t, db, `INSERT INTO old_data (val) VALUES ('v42')`)
				mustExecSQL(t, db, `PRAGMA user_version = 42`)
			},
			sentinelQuery: `SELECT val FROM old_data`,
		},
		{
			name: "newer_user_version_above_100",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, createSchemaMigrationsQ)
				mustExecSQL(t, db, insertAppliedMigrationQ, 1, int64(1_700_000_000_001))
				mustExecSQL(t, db, `PRAGMA user_version = 101`)
			},
		},
		{
			name: "negative_user_version",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, `PRAGMA user_version = -1`)
			},
		},
		{
			name: "user_version_100_missing_schema_migrations",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, `CREATE TABLE stray (val TEXT NOT NULL)`)
				mustExecSQL(t, db, `INSERT INTO stray (val) VALUES ('keep')`)
				mustExecSQL(t, db, `PRAGMA user_version = 100`)
			},
			sentinelQuery: `SELECT val FROM stray`,
		},
		{
			name: "user_version_100_empty_schema_migrations",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, createSchemaMigrationsQ)
				mustExecSQL(t, db, `PRAGMA user_version = 100`)
			},
		},
		{
			name: "user_version_100_unknown_migration_version",
			setup: func(t *testing.T, db *sql.DB) {
				mustExecSQL(t, db, createSchemaMigrationsQ)
				mustExecSQL(t, db, insertAppliedMigrationQ, 1, int64(1_700_000_000_001))
				mustExecSQL(t, db, insertAppliedMigrationQ, 99, int64(1_700_000_000_099))
				mustExecSQL(t, db, `PRAGMA user_version = 100`)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statePath := t.TempDir()
			dbPath := seedRawDatabase(t, ctx, statePath, func(db *sql.DB) {
				tc.setup(t, db)
			})
			before := snapshotRawDatabase(t, ctx, dbPath, tc.sentinelQuery)

			dir, err := osfs.ResolveLocalDir(statePath)
			if err != nil {
				t.Fatalf("ResolveLocalDir: %v", err)
			}
			st, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir})
			if st != nil {
				_ = st.Close()
			}
			if !errors.Is(err, ErrIncompatibleSchema) {
				t.Fatalf("Open(%s) err = %v, want ErrIncompatibleSchema", tc.name, err)
			}

			after := snapshotRawDatabase(t, ctx, dbPath, tc.sentinelQuery)
			assertSnapshotsEqual(t, tc.name, before, after)
		})
	}
}

func TestMigrate_BootstrapTransactionRollsBackAtomicallyOnError(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := t.TempDir()
	dbPath := filepath.Join(statePath, DefaultDBName)

	writer, err := openWriterPool(ctx, dbPath, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("openWriterPool: %v", err)
	}
	defer func() {
		if cErr := writer.Close(); cErr != nil {
			t.Errorf("close writer: %v", cErr)
		}
	}()

	failingMigs := []sqlMigration{
		{
			version: 1,
			name:    "001_broken.sql",
			sql:     `CREATE TABLE partial_table (id INTEGER PRIMARY KEY); PRAGMA user_version = 100; INVALID SQL SYNTAX;`,
		},
	}
	if err := bootstrapFreshDatabase(ctx, writer, failingMigs, 1_700_000_000_000); err == nil {
		t.Fatal("expected bootstrapFreshDatabase with invalid SQL to fail")
	}

	state, err := inspectSchemaState(ctx, writer)
	if err != nil {
		t.Fatalf("inspectSchemaState after rollback: %v", err)
	}
	if state.userVersion != 0 || state.tableCount != 0 || state.hasSchemaMigrations {
		t.Fatalf("failed bootstrap left partial state: %+v, want empty user_version=0", state)
	}
}

func mustExecSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", fmt.Sprintf("%.80s", query), err)
	}
}
