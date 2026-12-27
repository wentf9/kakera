package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const SchemaUserVersion = 100

var ErrIncompatibleSchema = errors.New("sqlite: incompatible database schema")

const (
	migrationsDir           = "migrations"
	createSchemaMigrationsQ = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`
	selectAppliedMigrationsQ = `SELECT version FROM schema_migrations ORDER BY version ASC`
	insertAppliedMigrationQ  = `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`
	selectUserTablesQ        = `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`
	pragmaUserVersionQ       = `PRAGMA user_version`
)

type sqlMigration struct {
	version int
	name    string
	sql     string
}

type schemaState struct {
	userVersion         int
	tableCount          int
	hasSchemaMigrations bool
}

func runMigrations(ctx context.Context, writer *sql.DB, nowUnixMilli int64) error {
	migrations, err := loadEmbeddedMigrations()
	if err != nil {
		return err
	}
	state, err := inspectSchemaState(ctx, writer)
	if err != nil {
		return err
	}
	switch state.userVersion {
	case 0:
		if state.hasSchemaMigrations {
			return fmt.Errorf(
				"%w: pre-v1.0.0 database detected (user_version=0 with existing schema_migrations); back up and rebuild the state database",
				ErrIncompatibleSchema,
			)
		}
		if state.tableCount > 0 {
			return fmt.Errorf(
				"%w: non-empty unversioned database detected (user_version=0 with %d tables); back up and rebuild the state database",
				ErrIncompatibleSchema,
				state.tableCount,
			)
		}
		if err := bootstrapFreshDatabase(ctx, writer, migrations, nowUnixMilli); err != nil {
			return err
		}
	case SchemaUserVersion:
		if err := validateAndApplyExistingDatabase(ctx, writer, state, migrations, nowUnixMilli); err != nil {
			return err
		}
	default:
		return fmt.Errorf(
			"%w: database user_version=%d, expected %d",
			ErrIncompatibleSchema,
			state.userVersion,
			SchemaUserVersion,
		)
	}
	return verifyPostMigrationUserVersion(ctx, writer)
}

func inspectSchemaState(ctx context.Context, writer *sql.DB) (schemaState, error) {
	userVer, err := readUserVersion(ctx, writer)
	if err != nil {
		return schemaState{}, err
	}
	rows, err := writer.QueryContext(ctx, selectUserTablesQ)
	if err != nil {
		return schemaState{}, fmt.Errorf("sqlite: inspect sqlite_master tables: %w", err)
	}
	defer func() { _ = rows.Close() }()

	state := schemaState{userVersion: userVer}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return schemaState{}, fmt.Errorf("sqlite: scan sqlite_master table name: %w", err)
		}
		state.tableCount++
		if name == "schema_migrations" {
			state.hasSchemaMigrations = true
		}
	}
	if err := rows.Err(); err != nil {
		return schemaState{}, fmt.Errorf("sqlite: iterate sqlite_master tables: %w", err)
	}
	return state, nil
}

func readUserVersion(ctx context.Context, writer *sql.DB) (int, error) {
	var userVer int
	if err := writer.QueryRowContext(ctx, pragmaUserVersionQ).Scan(&userVer); err != nil {
		return 0, fmt.Errorf("sqlite: query PRAGMA user_version: %w", err)
	}
	return userVer, nil
}

func bootstrapFreshDatabase(ctx context.Context, writer *sql.DB, migrations []sqlMigration, nowUnixMilli int64) error {
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin fresh database bootstrap: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, createSchemaMigrationsQ); err != nil {
		return fmt.Errorf("sqlite: create schema_migrations table: %w", err)
	}
	for _, m := range migrations {
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("sqlite: execute bootstrap migration %d (%s): %w", m.version, m.name, err)
		}
		if _, err := tx.ExecContext(ctx, insertAppliedMigrationQ, m.version, nowUnixMilli); err != nil {
			return fmt.Errorf("sqlite: record bootstrap migration %d (%s): %w", m.version, m.name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit fresh database bootstrap: %w", err)
	}
	committed = true
	return nil
}

func validateAndApplyExistingDatabase(
	ctx context.Context,
	writer *sql.DB,
	state schemaState,
	migrations []sqlMigration,
	nowUnixMilli int64,
) error {
	if !state.hasSchemaMigrations {
		return fmt.Errorf("%w: database has user_version=%d without schema_migrations table", ErrIncompatibleSchema, state.userVersion)
	}
	applied, err := loadAppliedVersions(ctx, writer)
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		return fmt.Errorf("%w: database has user_version=%d with empty schema_migrations table", ErrIncompatibleSchema, state.userVersion)
	}
	known := make(map[int]bool, len(migrations))
	for _, m := range migrations {
		known[m.version] = true
	}
	for ver := range applied {
		if !known[ver] {
			return fmt.Errorf("%w: database contains unknown migration version %d", ErrIncompatibleSchema, ver)
		}
	}
	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if err := applyMigration(ctx, writer, m, nowUnixMilli); err != nil {
			return err
		}
	}
	return nil
}

func verifyPostMigrationUserVersion(ctx context.Context, writer *sql.DB) error {
	gotVer, err := readUserVersion(ctx, writer)
	if err != nil {
		return err
	}
	if gotVer != SchemaUserVersion {
		return fmt.Errorf("%w: post-migration user_version=%d, expected %d", ErrIncompatibleSchema, gotVer, SchemaUserVersion)
	}
	return nil
}

func loadEmbeddedMigrations() ([]sqlMigration, error) {
	entries, err := fs.ReadDir(migrationsFS, migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("sqlite: read embedded migrations dir: %w", err)
	}
	migrations := make([]sqlMigration, 0, len(entries))
	seen := make(map[int]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		version, err := parseMigrationVersion(entry.Name())
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf("sqlite: duplicate migration version %d (%q and %q)", version, prev, entry.Name())
		}
		seen[version] = entry.Name()
		raw, err := fs.ReadFile(migrationsFS, path.Join(migrationsDir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("sqlite: read migration %q: %w", entry.Name(), err)
		}
		migrations = append(migrations, sqlMigration{
			version: version,
			name:    entry.Name(),
			sql:     string(raw),
		})
	}
	if len(migrations) == 0 {
		return nil, fmt.Errorf("sqlite: no embedded SQL migrations found")
	}
	slices.SortFunc(migrations, func(a, b sqlMigration) int {
		return cmp.Compare(a.version, b.version)
	})
	return migrations, nil
}

func parseMigrationVersion(name string) (int, error) {
	prefix, _, ok := strings.Cut(name, "_")
	if !ok || prefix == "" {
		return 0, fmt.Errorf("sqlite: invalid migration filename %q (expected NNN_name.sql)", name)
	}
	version, err := strconv.Atoi(prefix)
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("sqlite: invalid migration version in %q", name)
	}
	return version, nil
}

func loadAppliedVersions(ctx context.Context, writer *sql.DB) (map[int]bool, error) {
	rows, err := writer.QueryContext(ctx, selectAppliedMigrationsQ)
	if err != nil {
		return nil, fmt.Errorf("sqlite: query schema_migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	applied := make(map[int]bool)
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("sqlite: scan schema_migrations version: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate schema_migrations: %w", err)
	}
	return applied, nil
}

func applyMigration(ctx context.Context, writer *sql.DB, m sqlMigration, nowUnixMilli int64) error {
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin migration %d (%s): %w", m.version, m.name, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return fmt.Errorf("sqlite: execute migration %d (%s): %w", m.version, m.name, err)
	}
	if _, err := tx.ExecContext(ctx, insertAppliedMigrationQ, m.version, nowUnixMilli); err != nil {
		return fmt.Errorf("sqlite: record migration %d (%s): %w", m.version, m.name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit migration %d (%s): %w", m.version, m.name, err)
	}
	committed = true
	return nil
}
