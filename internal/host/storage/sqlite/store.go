package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	_ "modernc.org/sqlite"
)

var _ ports.TaskRepo = (*Store)(nil)

const (
	DefaultDBName = "kakera.db"

	sqliteDriverName      = "sqlite"
	sqliteSynchronousFull = 2
	ownerOnlyDirPerm      = fs.FileMode(0o700)
	minReadPoolConns      = 4
	closeCheckpointWait   = 5 * time.Second

	writerDSNQuery = "mode=rwc&_txlock=immediate" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(FULL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=cache_size(-16000)"

	readerDSNQuery = "mode=ro" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=query_only(ON)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=cache_size(-16000)"
)

var ErrStoreClosed = errors.New("sqlite: store closed")

type Config struct {
	FS           *osfs.ScopedFS
	Dir          pathalg.LocalDir
	DBName       pathalg.LocalRootedDest
	Flavor       pathalg.LocalPathFlavor
	MaxReadConns int
}

//kakera:opaque
//kakera:failclosed
type Store struct {
	mu     sync.RWMutex
	writer *sql.DB
	reader *sql.DB
	flavor pathalg.LocalPathFlavor
	active bool
}

type normalizedConfig struct {
	sfs          *osfs.ScopedFS
	dir          pathalg.LocalDir
	dbName       pathalg.LocalRootedDest
	hostFlavor   pathalg.LocalPathFlavor
	taskFlavor   pathalg.LocalPathFlavor
	maxReadConns int
}

func Open(ctx context.Context, cfg Config) (*Store, error) {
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
	if err := initAndMigrateDatabase(ctx, nativePath, nc); err != nil {
		return nil, err
	}
	writer, err := openWriterPool(ctx, nativePath, nc.hostFlavor)
	if err != nil {
		return nil, err
	}
	reader, err := openReaderPool(ctx, nativePath, nc.hostFlavor, nc.maxReadConns)
	if err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	return &Store{
		writer: writer,
		reader: reader,
		flavor: nc.taskFlavor,
		active: true,
	}, nil
}

func (s *Store) IsValid() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	ok := s.active && s.writer != nil && s.reader != nil
	s.mu.RUnlock()
	return ok
}

func (s *Store) CheckpointTruncate(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return ErrStoreClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.active || s.writer == nil {
		return ErrStoreClosed
	}
	return checkpointTruncateDB(ctx, s.writer)
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if !s.active {
		s.mu.Unlock()
		return nil
	}
	s.active = false
	reader := s.reader
	writer := s.writer
	s.reader = nil
	s.writer = nil
	s.mu.Unlock()

	var errs []error
	// Close reader pool first so no active WAL read-mark forces wal_checkpoint(TRUNCATE) to return busy.
	if reader != nil {
		if err := reader.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sqlite: close reader pool: %w", err))
		}
	}
	if writer != nil {
		ckptCtx, cancel := context.WithTimeout(context.Background(), closeCheckpointWait)
		ckptErr := checkpointTruncateDB(ckptCtx, writer)
		cancel()
		if ckptErr != nil {
			errs = append(errs, ckptErr)
		}
		if err := writer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sqlite: close writer pool: %w", err))
		}
	}
	return errors.Join(errs...)
}

func validateAndNormalizeConfig(cfg Config) (normalizedConfig, error) {
	if cfg.FS == nil || !cfg.FS.IsValid() {
		return normalizedConfig{}, fmt.Errorf("%w: FS must be an initialized *osfs.ScopedFS", ports.ErrInvalidArgument)
	}
	hostFlavor := cfg.FS.LocalPathFlavor()
	if !hostFlavor.IsValid() {
		return normalizedConfig{}, fmt.Errorf("%w: invalid filesystem path flavor %v", ports.ErrInvalidArgument, hostFlavor)
	}
	if !cfg.Dir.IsValid() {
		return normalizedConfig{}, fmt.Errorf("%w: Dir is required", ports.ErrInvalidArgument)
	}
	if cfg.Dir.Flavor() != hostFlavor {
		return normalizedConfig{}, fmt.Errorf("%w: Dir flavor %s does not match host flavor %s",
			ports.ErrFlavorMismatch, cfg.Dir.Flavor(), hostFlavor)
	}
	dbName, err := resolveDBName(cfg.DBName, hostFlavor)
	if err != nil {
		return normalizedConfig{}, err
	}
	taskFlavor, err := resolveTaskFlavor(cfg.Flavor, hostFlavor)
	if err != nil {
		return normalizedConfig{}, err
	}
	if cfg.MaxReadConns < 0 {
		return normalizedConfig{}, fmt.Errorf("%w: negative MaxReadConns %d", ports.ErrInvalidArgument, cfg.MaxReadConns)
	}
	maxReadConns := cfg.MaxReadConns
	if maxReadConns == 0 {
		maxReadConns = max(minReadPoolConns, runtime.NumCPU())
	}
	return normalizedConfig{
		sfs:          cfg.FS,
		dir:          cfg.Dir,
		dbName:       dbName,
		hostFlavor:   hostFlavor,
		taskFlavor:   taskFlavor,
		maxReadConns: maxReadConns,
	}, nil
}

func resolveDBName(dbName pathalg.LocalRootedDest, hostFlavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	if !dbName.IsValid() {
		if dbName.Flavor() != pathalg.LocalPathFlavorInvalid || dbName.SlashPath() != "" {
			return zeroDest, fmt.Errorf("%w: invalid DBName", ports.ErrInvalidArgument)
		}
		parsed, err := pathalg.ParseLocalRootedDestFor(DefaultDBName, hostFlavor)
		if err != nil {
			return zeroDest, fmt.Errorf("%w: default DBName: %w", ports.ErrInvalidArgument, err)
		}
		return parsed, nil
	}
	if dbName.Flavor() != hostFlavor {
		return zeroDest, fmt.Errorf("%w: DBName flavor %s does not match host flavor %s",
			ports.ErrFlavorMismatch, dbName.Flavor(), hostFlavor)
	}
	return dbName, nil
}

func resolveTaskFlavor(flavor, hostFlavor pathalg.LocalPathFlavor) (pathalg.LocalPathFlavor, error) {
	if flavor == pathalg.LocalPathFlavorInvalid {
		return hostFlavor, nil
	}
	if !flavor.IsValid() {
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: invalid Flavor %d", ports.ErrInvalidArgument, uint8(flavor))
	}
	return flavor, nil
}

func prepareDatabasePath(nc normalizedConfig) (string, error) {
	if err := nc.sfs.EnsureRoot(nc.dir, ownerOnlyDirPerm); err != nil {
		return "", fmt.Errorf("sqlite: ensure state dir: %w", err)
	}
	if err := nc.sfs.TightenDirOwnerOnly(nc.dir); err != nil {
		return "", fmt.Errorf("sqlite: tighten state dir permissions: %w", err)
	}
	if dirSegs := nc.dbName.DirSegments(); len(dirSegs) > 0 {
		parentDest, err := pathalg.LocalRootedDestFromComponentsFor(nc.hostFlavor, dirSegs...)
		if err != nil {
			return "", fmt.Errorf("sqlite: build db parent path: %w", err)
		}
		if err := nc.sfs.WithRoot(nc.dir, func(root ports.RootHandle) error {
			return root.MkdirAll(parentDest, ownerOnlyDirPerm)
		}); err != nil {
			return "", fmt.Errorf("sqlite: create db parent dir: %w", err)
		}
	}
	nativePath, err := osfs.JoinHostPath(nc.dir, nc.dbName)
	if err != nil {
		return "", fmt.Errorf("sqlite: join database path: %w", err)
	}
	return nativePath, nil
}

func openWriterPool(ctx context.Context, nativePath string, hostFlavor pathalg.LocalPathFlavor) (*sql.DB, error) {
	dsn := buildSQLiteFileURI(nativePath, hostFlavor, writerDSNQuery)
	db, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open writer pool: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: ping writer pool: %w", err), db.Close())
	}
	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: verify journal_mode: %w", err), db.Close())
	}
	if !strings.EqualFold(journalMode, "wal") {
		return nil, errors.Join(fmt.Errorf("sqlite: expected journal_mode=wal, got %q", journalMode), db.Close())
	}
	var syncMode int
	if err := db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: verify synchronous: %w", err), db.Close())
	}
	if syncMode != sqliteSynchronousFull {
		return nil, errors.Join(fmt.Errorf("sqlite: expected synchronous=FULL (%d), got %d", sqliteSynchronousFull, syncMode), db.Close())
	}
	return db, nil
}

// initAndMigrateDatabase closes its bootstrap writer before tightening permissions because POSIX drops all process-wide fcntl locks on an inode whenever any FD to that file is closed (which TightenFileOwnerOnly does).
func initAndMigrateDatabase(ctx context.Context, nativePath string, nc normalizedConfig) error {
	initWriter, err := openWriterPool(ctx, nativePath, nc.hostFlavor)
	if err != nil {
		return err
	}
	migErr := runMigrations(ctx, initWriter, time.Now().UTC().UnixMilli())
	closeErr := initWriter.Close()
	if err := errors.Join(migErr, closeErr); err != nil {
		return err
	}
	if err := nc.sfs.TightenFileOwnerOnly(nc.dir, nc.dbName); err != nil {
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

func openReaderPool(ctx context.Context, nativePath string, hostFlavor pathalg.LocalPathFlavor, maxConns int) (*sql.DB, error) {
	dsn := buildSQLiteFileURI(nativePath, hostFlavor, readerDSNQuery)
	db, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open reader pool: %w", err)
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("sqlite: ping reader pool: %w", err), db.Close())
	}
	return db, nil
}

func buildSQLiteFileURI(nativePath string, hostFlavor pathalg.LocalPathFlavor, query string) string {
	pathPart := nativePath
	if hostFlavor == pathalg.LocalPathFlavorWindows {
		pathPart = strings.ReplaceAll(pathPart, `\`, "/")
		if !strings.HasPrefix(pathPart, "/") {
			pathPart = "/" + pathPart
		}
	}
	var b strings.Builder
	b.Grow(len("file://") + len(pathPart) + 1 + len(query))
	b.WriteString("file://")
	for i := range len(pathPart) {
		switch pathPart[i] {
		case '%':
			b.WriteString("%25")
		case '?':
			b.WriteString("%3F")
		case '#':
			b.WriteString("%23")
		default:
			b.WriteByte(pathPart[i])
		}
	}
	if query != "" {
		b.WriteByte('?')
		b.WriteString(query)
	}
	return b.String()
}

func checkpointTruncateDB(ctx context.Context, writer *sql.DB) error {
	var busy, logFrames, checkpointed int
	if err := writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("sqlite: wal_checkpoint(TRUNCATE): %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("sqlite: wal_checkpoint(TRUNCATE) busy=%d log=%d checkpointed=%d", busy, logFrames, checkpointed)
	}
	return nil
}

func (s *Store) beginOp(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return ErrStoreClosed
	}
	return nil
}

func (s *Store) withReader(ctx context.Context, fn func(db *sql.DB) error) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.active || s.reader == nil {
		return ErrStoreClosed
	}
	return fn(s.reader)
}

func (s *Store) withWriter(ctx context.Context, fn func(db *sql.DB) error) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.active || s.writer == nil {
		return ErrStoreClosed
	}
	return fn(s.writer)
}

func (s *Store) withReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.withReader(ctx, func(db *sql.DB) error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return fmt.Errorf("sqlite: begin read tx: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		return fn(tx)
	})
}

func (s *Store) withWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.withWriter(ctx, func(db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("sqlite: begin write tx: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		if err := fn(tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("sqlite: commit write tx: %w", mapSQLiteErr(err))
		}
		committed = true
		return nil
	})
}
