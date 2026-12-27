package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
)

const (
	selectGlobalOptionsQ = `SELECT key, value_json FROM global_options ORDER BY key ASC`
	deleteGlobalOptionsQ = `DELETE FROM global_options`
	insertGlobalOptionQ  = `INSERT INTO global_options (key, value_json, updated_at) VALUES (?, ?, ?)`
)

func (s *Store) GetGlobalOptions(ctx context.Context) (option.GlobalOptionLayer, error) {
	entries := make(map[string]jsontext.Value)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, qErr := db.QueryContext(ctx, selectGlobalOptionsQ)
		if qErr != nil {
			return fmt.Errorf("sqlite: query global_options: %w", qErr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var key, valueJSON string
			if scanErr := rows.Scan(&key, &valueJSON); scanErr != nil {
				return fmt.Errorf("sqlite: scan global_option: %w", scanErr)
			}
			entries[key] = jsontext.Value(valueJSON)
		}
		if rowErr := rows.Err(); rowErr != nil {
			return fmt.Errorf("sqlite: iterate global_options: %w", rowErr)
		}
		return nil
	})
	if err != nil {
		return option.GlobalOptionLayer{}, err
	}
	if len(entries) == 0 {
		return option.GlobalOptionLayer{}, nil
	}
	raw, err := jsonv2.Marshal(entries)
	if err != nil {
		return option.GlobalOptionLayer{}, fmt.Errorf("sqlite: reassemble global_options json: %w", err)
	}
	var layer option.GlobalOptionLayer
	if err := jsonv2.Unmarshal(raw, &layer); err != nil {
		return option.GlobalOptionLayer{}, fmt.Errorf("sqlite: decode global_options: %w", err)
	}
	if err := layer.ValidateGlobalScope(); err != nil {
		return option.GlobalOptionLayer{}, fmt.Errorf("sqlite: persisted global_options invalid: %w", err)
	}
	return layer, nil
}

func (s *Store) SaveGlobalOptions(ctx context.Context, opts option.GlobalOptionLayer, updatedAt time.Time) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if err := opts.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	raw, err := marshalOptionLayer(opts)
	if err != nil {
		return err
	}
	var entries map[string]jsontext.Value
	if err := jsonv2.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("sqlite: split global_options entries: %w", err)
	}
	keys := slices.Sorted(maps.Keys(entries))
	updMs := updatedAt.UnixMilli()

	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, deleteGlobalOptionsQ); err != nil {
			return fmt.Errorf("sqlite: clear global_options: %w", err)
		}
		if len(keys) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, insertGlobalOptionQ)
		if err != nil {
			return fmt.Errorf("sqlite: prepare insert global_option: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for _, k := range keys {
			if _, err := stmt.ExecContext(ctx, k, string(entries[k]), updMs); err != nil {
				return fmt.Errorf("sqlite: insert global_option %q: %w", k, err)
			}
		}
		return nil
	})
}
