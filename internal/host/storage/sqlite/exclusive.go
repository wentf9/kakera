package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	moderncsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	exclusiveDSNQuery = "mode=rwc&_txlock=immediate" +
		"&_pragma=busy_timeout(0)" +
		"&_pragma=locking_mode(EXCLUSIVE)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(FULL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=cache_size(-16000)"
)

var ErrDatabaseLocked = errors.New("sqlite: database is locked by another process")

//kakera:opaque
//kakera:failclosed
type ExclusiveStore struct {
	mu    sync.RWMutex
	valid bool
	store *Store
	nc    normalizedConfig
}

func OpenExclusive(ctx context.Context, cfg Config) (*ExclusiveStore, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nc, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	nativePath, err := prepareDatabasePath(nc)
	if err != nil {
		return nil, err
	}
	db, err := openExclusiveDB(ctx, nativePath, nc.hostFlavor)
	if err != nil {
		return nil, err
	}
	if err := runMigrations(ctx, db, time.Now().UTC().UnixMilli()); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), closeCheckpointWait)
		_ = releaseExclusiveLockingMode(closeCtx, db)
		cancel()
		return nil, errors.Join(mapExclusiveLockErr("migrate exclusive db", err), db.Close())
	}
	inner := &Store{
		writer: db,
		reader: db,
		flavor: nc.taskFlavor,
		active: true,
	}
	return &ExclusiveStore{
		valid: true,
		store: inner,
		nc:    nc,
	}, nil
}

func (e *ExclusiveStore) IsValid() bool {
	if e == nil {
		return false
	}
	e.mu.RLock()
	ok := e.valid && e.store != nil && e.store.IsValid()
	e.mu.RUnlock()
	return ok
}

func (e *ExclusiveStore) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	if !e.valid || e.store == nil {
		e.valid = false
		e.store = nil
		e.mu.Unlock()
		return nil
	}
	e.valid = false
	st := e.store
	e.store = nil
	nc := e.nc
	e.mu.Unlock()

	st.mu.Lock()
	if !st.active {
		st.mu.Unlock()
		return nil
	}
	st.active = false
	db := st.writer
	st.writer = nil
	st.reader = nil
	st.mu.Unlock()

	if db == nil {
		return nil
	}
	var errs []error
	ckptCtx, cancel := context.WithTimeout(context.Background(), closeCheckpointWait)
	defer cancel()
	if err := checkpointTruncateDB(ckptCtx, db); err != nil {
		errs = append(errs, err)
	}
	if err := releaseExclusiveLockingMode(ckptCtx, db); err != nil {
		errs = append(errs, err)
	}
	if err := db.Close(); err != nil {
		errs = append(errs, fmt.Errorf("sqlite: close exclusive db: %w", err))
	}
	if err := tightenDatabaseFilesOwnerOnly(nc); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *ExclusiveStore) CreateTask(ctx context.Context, t *task.Task) error {
	st, err := e.activeStore()
	if err != nil {
		return err
	}
	return st.CreateTask(ctx, t)
}

func (e *ExclusiveStore) ListTasks(ctx context.Context, query ports.TaskQuery) ([]*task.Task, error) {
	st, err := e.activeStore()
	if err != nil {
		return nil, err
	}
	return st.ListTasks(ctx, query)
}

func (e *ExclusiveStore) FindByURI(ctx context.Context, uri string) ([]*task.Task, error) {
	st, err := e.activeStore()
	if err != nil {
		return nil, err
	}
	return st.FindByURI(ctx, uri)
}

func (e *ExclusiveStore) FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error) {
	st, err := e.activeStore()
	if err != nil {
		return nil, err
	}
	return st.FindByInfoHash(ctx, ih)
}

func (e *ExclusiveStore) MaxTaskID(ctx context.Context) (task.TaskID, error) {
	st, err := e.activeStore()
	if err != nil {
		return 0, err
	}
	return st.MaxTaskID(ctx)
}

func (e *ExclusiveStore) GetRuntimeConfig(ctx context.Context) (map[string]string, error) {
	st, err := e.activeStore()
	if err != nil {
		return nil, err
	}
	return st.GetRuntimeConfig(ctx)
}

func (e *ExclusiveStore) activeStore() (*Store, error) {
	if e == nil {
		return nil, ErrStoreClosed
	}
	e.mu.RLock()
	valid := e.valid
	st := e.store
	e.mu.RUnlock()
	if !valid || st == nil {
		return nil, ErrStoreClosed
	}
	return st, nil
}

func openExclusiveDB(ctx context.Context, nativePath string, hostFlavor pathalg.LocalPathFlavor) (*sql.DB, error) {
	dsn := buildSQLiteFileURI(nativePath, hostFlavor, exclusiveDSNQuery)
	db, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open exclusive db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(mapExclusiveLockErr("ping exclusive db", err), db.Close())
	}
	if err := verifyExclusivePRAGMAs(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := acquireExclusiveLockImmediate(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func verifyExclusivePRAGMAs(ctx context.Context, db *sql.DB) error {
	var lockingMode string
	if err := db.QueryRowContext(ctx, "PRAGMA locking_mode").Scan(&lockingMode); err != nil {
		return mapExclusiveLockErr("verify locking_mode", err)
	}
	if !strings.EqualFold(lockingMode, "exclusive") {
		return fmt.Errorf("sqlite: expected locking_mode=exclusive, got %q", lockingMode)
	}
	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return mapExclusiveLockErr("verify journal_mode", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("sqlite: expected journal_mode=wal, got %q", journalMode)
	}
	var syncMode int
	if err := db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
		return mapExclusiveLockErr("verify synchronous", err)
	}
	if syncMode != sqliteSynchronousFull {
		return fmt.Errorf("sqlite: expected synchronous=FULL (%d), got %d", sqliteSynchronousFull, syncMode)
	}
	var busyTimeout int
	if err := db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		return mapExclusiveLockErr("verify busy_timeout", err)
	}
	if busyTimeout != 0 {
		return fmt.Errorf("sqlite: expected busy_timeout=0, got %d", busyTimeout)
	}
	return nil
}

func acquireExclusiveLockImmediate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return mapExclusiveLockErr("acquire exclusive lock", err)
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return mapExclusiveLockErr("commit exclusive lock acquisition", err)
	}
	return nil
}

// releaseExclusiveLockingMode switches SQLite back to NORMAL locking mode and
// executes a real pager read transaction (SELECT COUNT(*) FROM sqlite_master,
// since a constant SELECT 1 does not touch the pager) so the exclusive lock is
// downgraded cleanly before closing the handle.
//
// On a brand-new database opened directly with locking_mode=EXCLUSIVE and
// journal_mode=WAL (no pre-existing -shm file), SQLite enters WAL
// Exclusive-Mode where PRAGMA locking_mode = NORMAL is a documented no-op
// returning "exclusive" until the connection closes. In that state we return
// nil so the immediately following db.Close() cleanly closes WAL and releases
// all locks. Any other returned mode fails closed.
func releaseExclusiveLockingMode(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA locking_mode = NORMAL").Scan(&mode); err != nil {
		return fmt.Errorf("sqlite: reset locking_mode=NORMAL: %w", err)
	}
	switch strings.ToLower(mode) {
	case "normal":
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&count); err != nil {
			return fmt.Errorf("sqlite: release exclusive lock probe: %w", err)
		}
		return nil
	case "exclusive":
		return nil
	default:
		return fmt.Errorf("sqlite: expected locking_mode=normal or exclusive on close, got %q", mode)
	}
}

func tightenDatabaseFilesOwnerOnly(nc normalizedConfig) error {
	if nc.sfs == nil || !nc.sfs.IsValid() || !nc.dir.IsValid() || !nc.dbName.IsValid() {
		return nil
	}
	if err := nc.sfs.TightenFileOwnerOnly(nc.dir, nc.dbName); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return fmt.Errorf("sqlite: tighten database file permissions: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar, err := nc.dbName.WithSuffix(suffix)
		if err != nil {
			continue
		}
		if err := nc.sfs.TightenFileOwnerOnly(nc.dir, sidecar); err != nil && !errors.Is(err, ports.ErrNotFound) {
			return fmt.Errorf("sqlite: tighten %s sidecar permissions: %w", suffix, err)
		}
	}
	return nil
}

func mapExclusiveLockErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if isSQLiteBusyOrLockedErr(err) {
		return fmt.Errorf("%w: %s: %w", ErrDatabaseLocked, op, err)
	}
	return fmt.Errorf("sqlite: %s: %w", op, err)
}

func isSQLiteBusyOrLockedErr(err error) bool {
	if sqlErr, ok := errors.AsType[*moderncsqlite.Error](err); ok {
		primary := sqlErr.Code() & 0xff
		return primary == sqlite3.SQLITE_BUSY || primary == sqlite3.SQLITE_LOCKED
	}
	return false
}
