package sqlite

import (
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	moderncsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type scannedTaskRow struct {
	id              int64
	protocol        string
	state           string
	finalizingPhase string
	queueOrder      int64
	name            string
	urisJSON        string
	infoHash        sql.NullString
	metaBlob        []byte
	tempDir         string
	targetDir       string
	optionsJSON     string
	category        sql.NullString
	errorKind       string
	errorMessage    string
	createdAtMs     int64
	updatedAtMs     int64
	completedAtMs   sql.NullInt64

	totalLength     int64
	completedLength int64
	uploadedLength  int64
	segmentsBlob    []byte
	bitfieldBlob    []byte
	pieceLength     int64
	numPieces       int
	etag            string
	lastModified    string
	acceptRanges    int
	progressUpdMs   int64
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTaskRow(scanner rowScanner) (scannedTaskRow, error) {
	var r scannedTaskRow
	err := scanner.Scan(
		&r.id,
		&r.protocol,
		&r.state,
		&r.finalizingPhase,
		&r.queueOrder,
		&r.name,
		&r.urisJSON,
		&r.infoHash,
		&r.metaBlob,
		&r.tempDir,
		&r.targetDir,
		&r.optionsJSON,
		&r.category,
		&r.errorKind,
		&r.errorMessage,
		&r.createdAtMs,
		&r.updatedAtMs,
		&r.completedAtMs,
		&r.totalLength,
		&r.completedLength,
		&r.uploadedLength,
		&r.segmentsBlob,
		&r.bitfieldBlob,
		&r.pieceLength,
		&r.numPieces,
		&r.etag,
		&r.lastModified,
		&r.acceptRanges,
		&r.progressUpdMs,
	)
	return r, err
}

func decodeTaskRow(r scannedTaskRow, flavor pathalg.LocalPathFlavor) (*task.Task, error) {
	id, err := task.TaskIDFromInt64(r.id)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d id: %w", r.id, err)
	}
	proto, err := task.ParseProtocol(r.protocol)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d protocol: %w", r.id, err)
	}
	state, err := task.ParseTaskStateKind(r.state)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d state: %w", r.id, err)
	}
	phase, err := task.ParseFinalizingPhase(r.finalizingPhase)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d finalizing_phase: %w", r.id, err)
	}
	uris, err := unmarshalURIs(r.urisJSON)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d uris: %w", r.id, err)
	}
	ih, err := decodeInfoHash(r.infoHash)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d info_hash: %w", r.id, err)
	}
	targetDir, tempDir, err := decodeTaskDirs(r.targetDir, r.tempDir, flavor)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d dirs: %w", r.id, err)
	}
	opts, err := unmarshalTaskOptions(r.optionsJSON)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d options: %w", r.id, err)
	}
	category, err := decodeCategory(r.category)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d category: %w", r.id, err)
	}
	errKind, err := task.ParseErrorKind(r.errorKind)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d error_kind: %w", r.id, err)
	}
	segs, err := interval.UnmarshalBinary(r.segmentsBlob)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode task %d segments: %w", r.id, err)
	}

	updatedMs := max(r.updatedAtMs, r.progressUpdMs)
	completedAt := algebraic.None[time.Time]()
	if r.completedAtMs.Valid {
		completedAt = algebraic.Some(time.UnixMilli(r.completedAtMs.Int64).UTC())
	}

	return &task.Task{
		ID:              id,
		Protocol:        proto,
		State:           state,
		FinalizingPhase: phase,
		QueueOrder:      r.queueOrder,
		Name:            r.name,
		URIs:            uris,
		InfoHash:        ih,
		MetaBlob:        cloneNonEmptyBytes(r.metaBlob),
		TempDir:         tempDir,
		TargetDir:       targetDir,
		Options:         opts,
		Category:        category,
		Progress: task.TaskProgress{
			TotalLength:     r.totalLength,
			CompletedLength: r.completedLength,
			UploadedLength:  r.uploadedLength,
			Segments:        segs,
			Bitfield:        cloneNonEmptyBytes(r.bitfieldBlob),
			PieceLength:     r.pieceLength,
			NumPieces:       r.numPieces,
			ETag:            r.etag,
			LastModified:    r.lastModified,
			AcceptRanges:    r.acceptRanges != 0,
		},
		ErrorKind:    errKind,
		ErrorMessage: r.errorMessage,
		CreatedAt:    time.UnixMilli(r.createdAtMs).UTC(),
		UpdatedAt:    time.UnixMilli(updatedMs).UTC(),
		CompletedAt:  completedAt,
	}, nil
}

func decodeInfoHash(raw sql.NullString) (algebraic.Option[task.InfoHash], error) {
	if !raw.Valid || raw.String == "" {
		return algebraic.None[task.InfoHash](), nil
	}
	ih, err := task.ParseInfoHash(raw.String)
	if err != nil {
		return algebraic.None[task.InfoHash](), err
	}
	return algebraic.Some(ih), nil
}

func decodeTaskDirs(targetRaw, tempRaw string, flavor pathalg.LocalPathFlavor) (pathalg.LocalDir, algebraic.Option[pathalg.LocalDir], error) {
	var zeroDir pathalg.LocalDir
	targetDir, err := pathalg.ParseLocalDirFor(targetRaw, flavor)
	if err != nil {
		return zeroDir, algebraic.None[pathalg.LocalDir](), fmt.Errorf("target_dir: %w", err)
	}
	if tempRaw == "" {
		return targetDir, algebraic.None[pathalg.LocalDir](), nil
	}
	tempDir, err := pathalg.ParseLocalDirFor(tempRaw, flavor)
	if err != nil {
		return zeroDir, algebraic.None[pathalg.LocalDir](), fmt.Errorf("temp_dir: %w", err)
	}
	return targetDir, algebraic.Some(tempDir), nil
}

func marshalURIs(uris []string) (string, error) {
	if len(uris) == 0 {
		return "[]", nil
	}
	raw, err := jsonv2.Marshal(uris)
	if err != nil {
		return "", fmt.Errorf("sqlite: marshal uris: %w", err)
	}
	return string(raw), nil
}

func unmarshalURIs(raw string) ([]string, error) {
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var uris []string
	if err := jsonv2.Unmarshal([]byte(raw), &uris); err != nil {
		return nil, err
	}
	return uris, nil
}

func marshalTaskOptions(opts option.TaskOptions) ([]byte, error) {
	raw, err := jsonv2.Marshal(opts, jsonv2.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("sqlite: marshal task options: %w", err)
	}
	return raw, nil
}

func marshalCategoryOptions(opts option.CategoryOptions) ([]byte, error) {
	raw, err := jsonv2.Marshal(opts, jsonv2.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("sqlite: marshal category options: %w", err)
	}
	return raw, nil
}

func unmarshalTaskOptions(raw string) (option.TaskOptions, error) {
	if raw == "" || raw == "{}" {
		return option.TaskOptions{}, nil
	}
	var opts option.TaskOptions
	if err := jsonv2.Unmarshal([]byte(raw), &opts, jsonv2.RejectUnknownMembers(true)); err != nil {
		return option.TaskOptions{}, err
	}
	if err := opts.Validate(); err != nil {
		return option.TaskOptions{}, err
	}
	return opts, nil
}

func unmarshalCategoryOptions(raw string) (option.CategoryOptions, error) {
	if raw == "" || raw == "{}" {
		return option.CategoryOptions{}, nil
	}
	var opts option.CategoryOptions
	if err := jsonv2.Unmarshal([]byte(raw), &opts, jsonv2.RejectUnknownMembers(true)); err != nil {
		return option.CategoryOptions{}, err
	}
	if err := opts.Validate(); err != nil {
		return option.CategoryOptions{}, err
	}
	return opts, nil
}

func decodeCategory(raw sql.NullString) (algebraic.Option[task.CategoryName], error) {
	if !raw.Valid || raw.String == "" {
		return algebraic.None[task.CategoryName](), nil
	}
	cat, err := task.ParseCategoryName(raw.String)
	if err != nil {
		return algebraic.None[task.CategoryName](), err
	}
	return algebraic.Some(cat), nil
}

func encodeCategory(opt algebraic.Option[task.CategoryName]) sql.NullString {
	if cat, ok := opt.Get(); ok {
		return sql.NullString{String: cat.String(), Valid: true}
	}
	return sql.NullString{}
}

func encodeInfoHash(opt algebraic.Option[task.InfoHash]) sql.NullString {
	if ih, ok := opt.Get(); ok {
		return sql.NullString{String: ih.String(), Valid: true}
	}
	return sql.NullString{}
}

func encodeTempDir(opt algebraic.Option[pathalg.LocalDir]) string {
	if d, ok := opt.Get(); ok {
		return d.Raw()
	}
	return ""
}

func encodeCompletedAt(opt algebraic.Option[time.Time]) sql.NullInt64 {
	if at, ok := opt.Get(); ok {
		return sql.NullInt64{Int64: at.UnixMilli(), Valid: true}
	}
	return sql.NullInt64{}
}

func encodeOptionalTimeMs(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UnixMilli(), Valid: true}
}

func encodeNullableBlob(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func cloneNonEmptyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return slices.Clone(b)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func mapSQLiteErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) || isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: %w", ports.ErrNotFound, err)
	}
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: %w", ports.ErrDuplicateTask, err)
	}
	return err
}

func isForeignKeyConstraintErr(err error) bool {
	if sqlErr, ok := errors.AsType[*moderncsqlite.Error](err); ok {
		return sqlErr.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY
	}
	return false
}

func isUniqueConstraintErr(err error) bool {
	if sqlErr, ok := errors.AsType[*moderncsqlite.Error](err); ok {
		switch sqlErr.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, sqlite3.SQLITE_CONSTRAINT_ROWID:
			return true
		}
	}
	return false
}
