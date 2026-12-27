package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

const (
	selectActiveBTAntiLeechBansQ = `SELECT
		prefix, source, reason, rule, peer_id, client_name, info_hash,
		uploaded_bytes, banned_at, expires_at
	FROM bt_anti_leech_bans
	WHERE expires_at > ?
	ORDER BY expires_at DESC, prefix ASC
	LIMIT ?`

	clearBTAntiLeechBansQ        = `DELETE FROM bt_anti_leech_bans`
	purgeExpiredBTAntiLeechBansQ = `DELETE FROM bt_anti_leech_bans WHERE expires_at <= ?`
	deleteBTAntiLeechBanQ        = `DELETE FROM bt_anti_leech_bans WHERE prefix = ?`

	upsertBTAntiLeechBanQ = `INSERT INTO bt_anti_leech_bans (
		prefix, source, reason, rule, peer_id, client_name, info_hash,
		uploaded_bytes, banned_at, expires_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(prefix) DO UPDATE SET
		source = excluded.source,
		reason = excluded.reason,
		rule = excluded.rule,
		peer_id = excluded.peer_id,
		client_name = excluded.client_name,
		info_hash = excluded.info_hash,
		uploaded_bytes = excluded.uploaded_bytes,
		banned_at = excluded.banned_at,
		expires_at = excluded.expires_at`

	maxBTAntiLeechListPrealloc = 256
)

type BTAntiLeechBanRecord struct {
	Prefix        string
	Source        string
	Reason        string
	Rule          string
	PeerID        string
	ClientName    string
	InfoHash      string
	UploadedBytes int64
	BannedAt      time.Time
	ExpiresAt     time.Time
}

type BTAntiLeechBanBatch struct {
	ClearAll    bool
	PurgeBefore time.Time
	Deletes     []string
	Upserts     []BTAntiLeechBanRecord
}

func (s *Store) ListActiveBTAntiLeechBans(ctx context.Context, now time.Time, limit int) ([]BTAntiLeechBanRecord, error) {
	if err := s.beginOp(ctx); err != nil {
		return nil, err
	}
	if !s.IsValid() {
		return nil, ErrStoreClosed
	}
	if limit <= 0 {
		return nil, fmt.Errorf("%w: bt_anti_leech_bans limit %d must be positive", ports.ErrInvalidArgument, limit)
	}
	nowMs := now.UTC().UnixMilli()
	if now.IsZero() || nowMs <= 0 {
		return nil, fmt.Errorf("%w: bt_anti_leech_bans now must be a positive unix millisecond timestamp", ports.ErrInvalidArgument)
	}
	records := make([]BTAntiLeechBanRecord, 0, min(limit, maxBTAntiLeechListPrealloc))
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, qErr := db.QueryContext(ctx, selectActiveBTAntiLeechBansQ, nowMs, limit)
		if qErr != nil {
			return fmt.Errorf("sqlite: query bt_anti_leech_bans: %w", qErr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var rec BTAntiLeechBanRecord
			var bannedAtMs, expiresAtMs int64
			if scanErr := rows.Scan(
				&rec.Prefix,
				&rec.Source,
				&rec.Reason,
				&rec.Rule,
				&rec.PeerID,
				&rec.ClientName,
				&rec.InfoHash,
				&rec.UploadedBytes,
				&bannedAtMs,
				&expiresAtMs,
			); scanErr != nil {
				return fmt.Errorf("sqlite: scan bt_anti_leech_bans: %w", scanErr)
			}
			rec.BannedAt = time.UnixMilli(bannedAtMs).UTC()
			rec.ExpiresAt = time.UnixMilli(expiresAtMs).UTC()
			records = append(records, rec)
		}
		if rowErr := rows.Err(); rowErr != nil {
			return fmt.Errorf("sqlite: iterate bt_anti_leech_bans: %w", rowErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

func (s *Store) ApplyBTAntiLeechBanBatch(ctx context.Context, batch BTAntiLeechBanBatch) (int64, error) {
	if err := s.beginOp(ctx); err != nil {
		return 0, err
	}
	if !s.IsValid() {
		return 0, ErrStoreClosed
	}
	if err := validateBTAntiLeechBanBatch(batch); err != nil {
		return 0, err
	}
	if !batch.ClearAll && batch.PurgeBefore.IsZero() && len(batch.Deletes) == 0 && len(batch.Upserts) == 0 {
		if err := s.withWriter(ctx, func(*sql.DB) error { return nil }); err != nil {
			return 0, err
		}
		return 0, nil
	}

	var purged int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if batch.ClearAll {
			if _, err := tx.ExecContext(ctx, clearBTAntiLeechBansQ); err != nil {
				return fmt.Errorf("sqlite: clear bt_anti_leech_bans: %w", err)
			}
		} else {
			if !batch.PurgeBefore.IsZero() {
				n, err := purgeExpiredBTAntiLeechBansTx(ctx, tx, batch.PurgeBefore.UTC().UnixMilli())
				if err != nil {
					return err
				}
				purged += n
			}
			if err := deleteBTAntiLeechBansTx(ctx, tx, batch.Deletes); err != nil {
				return err
			}
		}
		return upsertBTAntiLeechBansTx(ctx, tx, batch.Upserts)
	})
	if err != nil {
		return 0, err
	}
	return purged, nil
}

func purgeExpiredBTAntiLeechBansTx(ctx context.Context, tx *sql.Tx, cutoffMs int64) (int64, error) {
	res, err := tx.ExecContext(ctx, purgeExpiredBTAntiLeechBansQ, cutoffMs)
	if err != nil {
		return 0, fmt.Errorf("sqlite: purge expired bt_anti_leech_bans: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: purge expired bt_anti_leech_bans rows affected: %w", err)
	}
	return n, nil
}

func deleteBTAntiLeechBansTx(ctx context.Context, tx *sql.Tx, prefixes []string) error {
	if len(prefixes) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, deleteBTAntiLeechBanQ)
	if err != nil {
		return fmt.Errorf("sqlite: prepare delete bt_anti_leech_bans: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for i, prefix := range prefixes {
		if _, err := stmt.ExecContext(ctx, prefix); err != nil {
			return fmt.Errorf("sqlite: delete bt_anti_leech_bans deletes[%d]: %w", i, err)
		}
	}
	return nil
}

func upsertBTAntiLeechBansTx(ctx context.Context, tx *sql.Tx, records []BTAntiLeechBanRecord) error {
	if len(records) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, upsertBTAntiLeechBanQ)
	if err != nil {
		return fmt.Errorf("sqlite: prepare upsert bt_anti_leech_bans: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for i, rec := range records {
		if _, err := stmt.ExecContext(ctx,
			rec.Prefix,
			rec.Source,
			rec.Reason,
			rec.Rule,
			rec.PeerID,
			rec.ClientName,
			rec.InfoHash,
			rec.UploadedBytes,
			rec.BannedAt.UTC().UnixMilli(),
			rec.ExpiresAt.UTC().UnixMilli(),
		); err != nil {
			return fmt.Errorf("sqlite: upsert bt_anti_leech_bans upserts[%d]: %w", i, err)
		}
	}
	return nil
}

func validateBTAntiLeechBanBatch(batch BTAntiLeechBanBatch) error {
	if !batch.PurgeBefore.IsZero() && batch.PurgeBefore.UTC().UnixMilli() <= 0 {
		return fmt.Errorf("%w: bt_anti_leech_bans purge_before must be a positive unix millisecond timestamp", ports.ErrInvalidArgument)
	}
	for i, prefix := range batch.Deletes {
		if err := validateBTAntiLeechPrefix(prefix); err != nil {
			return fmt.Errorf("deletes[%d]: %w", i, err)
		}
	}
	for i, rec := range batch.Upserts {
		if err := validateBTAntiLeechBanRecord(rec); err != nil {
			return fmt.Errorf("upserts[%d]: %w", i, err)
		}
	}
	return nil
}

func validateBTAntiLeechPrefix(prefix string) error {
	if prefix == "" || strings.TrimSpace(prefix) != prefix || hasASCIIControlChars(prefix) {
		return fmt.Errorf("%w: bt_anti_leech_bans prefix must be non-empty, trimmed, and free of control characters", ports.ErrInvalidArgument)
	}
	return nil
}

func validateBTAntiLeechBanRecord(rec BTAntiLeechBanRecord) error {
	if err := validateBTAntiLeechPrefix(rec.Prefix); err != nil {
		return err
	}
	if !isValidBTAntiLeechSource(rec.Source) {
		return fmt.Errorf("%w: bt_anti_leech_bans invalid source", ports.ErrInvalidArgument)
	}
	if !isValidBTAntiLeechReason(rec.Reason) {
		return fmt.Errorf("%w: bt_anti_leech_bans invalid reason", ports.ErrInvalidArgument)
	}
	if hasASCIIControlChars(rec.Rule) {
		return fmt.Errorf("%w: bt_anti_leech_bans rule contains control characters", ports.ErrInvalidArgument)
	}
	if hasASCIIControlChars(rec.PeerID) {
		return fmt.Errorf("%w: bt_anti_leech_bans peer_id contains control characters", ports.ErrInvalidArgument)
	}
	if hasASCIIControlChars(rec.ClientName) {
		return fmt.Errorf("%w: bt_anti_leech_bans client_name contains control characters", ports.ErrInvalidArgument)
	}
	if hasASCIIControlChars(rec.InfoHash) {
		return fmt.Errorf("%w: bt_anti_leech_bans info_hash contains control characters", ports.ErrInvalidArgument)
	}
	if rec.UploadedBytes < 0 {
		return fmt.Errorf("%w: bt_anti_leech_bans uploaded_bytes %d must be non-negative", ports.ErrInvalidArgument, rec.UploadedBytes)
	}
	bannedMs := rec.BannedAt.UTC().UnixMilli()
	expiresMs := rec.ExpiresAt.UTC().UnixMilli()
	if rec.BannedAt.IsZero() || bannedMs <= 0 {
		return fmt.Errorf("%w: bt_anti_leech_bans banned_at must be a positive unix millisecond timestamp", ports.ErrInvalidArgument)
	}
	if rec.ExpiresAt.IsZero() || expiresMs < bannedMs {
		return fmt.Errorf("%w: bt_anti_leech_bans expires_at must be >= banned_at", ports.ErrInvalidArgument)
	}
	return nil
}

func isValidBTAntiLeechSource(source string) bool {
	switch source {
	case "auto", "manual":
		return true
	default:
		return false
	}
}

func isValidBTAntiLeechReason(reason string) bool {
	switch reason {
	case "peer_id", "client_name", "progress_rewind", "progress_stall", "excessive_upload", "manual":
		return true
	default:
		return false
	}
}

func hasASCIIControlChars(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}
