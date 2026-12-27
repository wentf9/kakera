package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const (
	migrationsDir           = "migrations"
	createSchemaMigrationsQ = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`
	selectAppliedMigrationsQ = `SELECT version FROM schema_migrations ORDER BY version ASC`
	insertAppliedMigrationQ  = `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`
)

type sqlMigration struct {
	version int
	name    string
	sql     string
}

func runMigrations(ctx context.Context, writer *sql.DB, nowUnixMilli int64) error {
	migrations, err := loadEmbeddedMigrations()
	if err != nil {
		return err
	}
	if _, err := writer.ExecContext(ctx, createSchemaMigrationsQ); err != nil {
		return fmt.Errorf("sqlite: ensure schema_migrations table: %w", err)
	}
	applied, err := loadAppliedVersions(ctx, writer)
	if err != nil {
		return err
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
