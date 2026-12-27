package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

const (
	selectRuntimeConfigQ = `SELECT key, value_json FROM runtime_config ORDER BY key ASC`
	deleteRuntimeConfigQ = `DELETE FROM runtime_config`
	insertRuntimeConfigQ = `INSERT INTO runtime_config (key, value_json, updated_at) VALUES (?, ?, ?)`
)

func (s *Store) GetRuntimeConfig(ctx context.Context) (map[string]string, error) {
	entries := make(map[string]string)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, qErr := db.QueryContext(ctx, selectRuntimeConfigQ)
		if qErr != nil {
			return fmt.Errorf("sqlite: query runtime_config: %w", qErr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var key, valueJSON string
			if scanErr := rows.Scan(&key, &valueJSON); scanErr != nil {
				return fmt.Errorf("sqlite: scan runtime_config: %w", scanErr)
			}
			entries[key] = valueJSON
		}
		if rowErr := rows.Err(); rowErr != nil {
			return fmt.Errorf("sqlite: iterate runtime_config: %w", rowErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *Store) SaveRuntimeConfig(ctx context.Context, entries map[string]string, updatedAt time.Time) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	keys := slices.Sorted(maps.Keys(entries))
	for _, k := range keys {
		if err := validateRuntimeConfigEntry(k, entries[k]); err != nil {
			return err
		}
	}
	updMs := updatedAt.UnixMilli()

	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, deleteRuntimeConfigQ); err != nil {
			return fmt.Errorf("sqlite: clear runtime_config: %w", err)
		}
		if len(keys) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, insertRuntimeConfigQ)
		if err != nil {
			return fmt.Errorf("sqlite: prepare insert runtime_config: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for _, k := range keys {
			if _, err := stmt.ExecContext(ctx, k, entries[k], updMs); err != nil {
				return fmt.Errorf("sqlite: insert runtime_config %q: %w", k, err)
			}
		}
		return nil
	})
}

func validateRuntimeConfigEntry(key, valueJSON string) error {
	if key == "" || strings.TrimSpace(key) != key {
		return fmt.Errorf("%w: runtime_config key %q must be non-empty without surrounding whitespace", ports.ErrInvalidArgument, key)
	}
	if !jsontext.Value(valueJSON).IsValid() {
		return fmt.Errorf("%w: runtime_config key %q has invalid json value", ports.ErrInvalidArgument, key)
	}
	return nil
}
