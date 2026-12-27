package osfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

func ResolveLocalDir(raw string) (pathalg.LocalDir, error) {
	var zero pathalg.LocalDir
	if err := validateRawHostPathInput(raw); err != nil {
		return zero, err
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return zero, fmt.Errorf("%w: resolve directory %q: %w", ports.ErrInvalidArgument, raw, err)
	}
	dir, err := pathalg.ParseLocalDirFor(abs, HostLocalPathFlavor())
	if err != nil {
		return zero, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	return dir, nil
}

func SplitLocalFile(raw string) (pathalg.LocalDir, pathalg.LocalRootedDest, error) {
	var zeroDir pathalg.LocalDir
	var zeroDest pathalg.LocalRootedDest
	if err := validateRawHostPathInput(raw); err != nil {
		return zeroDir, zeroDest, err
	}
	if err := rejectTrailingDirSyntax(raw); err != nil {
		return zeroDir, zeroDest, err
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return zeroDir, zeroDest, fmt.Errorf("%w: resolve file %q: %w", ports.ErrInvalidArgument, raw, err)
	}
	dirPart := filepath.Dir(abs)
	basePart := filepath.Base(abs)
	if dirPart == abs || basePart == "" || basePart == "." || basePart == ".." {
		return zeroDir, zeroDest, fmt.Errorf("%w: %q does not name a file", ports.ErrInvalidArgument, raw)
	}
	dir, err := pathalg.ParseLocalDirFor(dirPart, HostLocalPathFlavor())
	if err != nil {
		return zeroDir, zeroDest, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	dest, err := pathalg.LocalRootedDestFromComponentsFor(HostLocalPathFlavor(), basePart)
	if err != nil {
		return zeroDir, zeroDest, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	return dir, dest, nil
}

func JoinHostPath(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (string, error) {
	hostFlavor := HostLocalPathFlavor()
	if err := validateDirFlavor(dir, hostFlavor); err != nil {
		return "", err
	}
	if err := validateDestFlavor(dest, hostFlavor); err != nil {
		return "", err
	}
	segs := dest.Segments()
	elems := make([]string, 0, 1+len(segs))
	elems = append(elems, dir.Raw())
	elems = append(elems, segs...)
	return filepath.Join(elems...), nil
}

func OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error) {
	if err := validateDirFlavor(dir, HostLocalPathFlavor()); err != nil {
		return nil, nil, err
	}
	osRoot, err := os.OpenRoot(dir.Raw())
	if err != nil {
		return nil, nil, mapRootOpenError(dir.Raw(), err)
	}
	return osRoot.FS(), &idempotentCloser{closer: osRoot}, nil
}

func CreateTempDir(pattern string) (dir pathalg.LocalDir, cleanup func() error, err error) {
	return createTempDirWith(pattern, ResolveLocalDir, tightenDirOwnerOnlyOS)
}

func createTempDirWith(
	pattern string,
	resolve func(string) (pathalg.LocalDir, error),
	tighten func(string) error,
) (pathalg.LocalDir, func() error, error) {
	var zero pathalg.LocalDir
	if err := validateTempDirPattern(pattern); err != nil {
		return zero, nil, err
	}
	rawDir, err := os.MkdirTemp("", pattern)
	if err != nil {
		return zero, nil, mapOSError(err)
	}
	dir, err := resolve(rawDir)
	if err != nil {
		return zero, nil, errors.Join(err, removeTempDir(rawDir))
	}
	if err := tighten(dir.Raw()); err != nil {
		return zero, nil, errors.Join(err, removeTempDir(dir.Raw()))
	}
	var once sync.Once
	var cleanupErr error
	dirRaw := dir.Raw()
	cleanup := func() error {
		once.Do(func() {
			cleanupErr = removeTempDir(dirRaw)
		})
		return cleanupErr
	}
	return dir, cleanup, nil
}

func NewRotatingLogWriter(
	sfs *ScopedFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	maxBytes int64,
	maxBackups int,
) (io.WriteCloser, error) {
	if err := validateRotatingLogArgs(sfs, dir, dest, maxBytes, maxBackups); err != nil {
		return nil, err
	}
	if err := sfs.EnsureRoot(dir, defaultDirPerm); err != nil {
		return nil, err
	}
	backups, err := precomputeBackupDests(dest, maxBackups)
	if err != nil {
		return nil, err
	}
	w := &rotatingLogWriter{
		sfs:        sfs,
		dir:        dir,
		dest:       dest,
		backups:    backups,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func validateRawHostPathInput(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: path must not be empty", ports.ErrInvalidArgument)
	}
	if !utf8.ValidString(raw) {
		return fmt.Errorf("%w: path is not valid UTF-8", ports.ErrInvalidArgument)
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return fmt.Errorf("%w: path contains NUL byte", ports.ErrInvalidArgument)
	}
	return nil
}

func validateTempDirPattern(pattern string) error {
	if !utf8.ValidString(pattern) {
		return fmt.Errorf("%w: temp dir pattern is not valid UTF-8", ports.ErrInvalidArgument)
	}
	for _, r := range pattern {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: temp dir pattern must not contain control characters", ports.ErrInvalidArgument)
		}
	}
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return fmt.Errorf("%w: temp dir pattern must not be empty", ports.ErrInvalidArgument)
	}
	if strings.ContainsAny(pattern, `/\`) {
		return fmt.Errorf("%w: temp dir pattern must not contain path separators", ports.ErrInvalidArgument)
	}
	if trimmed == "." || trimmed == ".." {
		return fmt.Errorf("%w: temp dir pattern must not be %q", ports.ErrInvalidArgument, trimmed)
	}
	return nil
}

func removeTempDir(rawPath string) error {
	err := mapOSError(os.RemoveAll(rawPath))
	if err == nil || errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func rejectTrailingDirSyntax(raw string) error {
	if os.IsPathSeparator(raw[len(raw)-1]) {
		return fmt.Errorf("%w: %q ends with a directory separator", ports.ErrInvalidArgument, raw)
	}
	lastSep := -1
	for i := len(raw) - 1; i >= 0; i-- {
		if os.IsPathSeparator(raw[i]) {
			lastSep = i
			break
		}
	}
	tail := raw[lastSep+1:]
	if tail == "." || tail == ".." {
		return fmt.Errorf("%w: %q ends with a directory traversal segment", ports.ErrInvalidArgument, raw)
	}
	return nil
}

func validateRotatingLogArgs(
	sfs *ScopedFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	maxBytes int64,
	maxBackups int,
) error {
	if err := sfs.validateDirAndDest(dir, dest); err != nil {
		return err
	}
	if maxBytes <= 0 {
		return fmt.Errorf("%w: maxBytes must be positive", ports.ErrInvalidArgument)
	}
	if maxBackups < 0 {
		return fmt.Errorf("%w: maxBackups must be non-negative", ports.ErrInvalidArgument)
	}
	return nil
}

func precomputeBackupDests(dest pathalg.LocalRootedDest, maxBackups int) ([]pathalg.LocalRootedDest, error) {
	if maxBackups == 0 {
		return nil, nil
	}
	out := make([]pathalg.LocalRootedDest, maxBackups)
	for i := range maxBackups {
		suffix := "." + strconv.Itoa(i+1)
		bDest, err := dest.WithSuffix(suffix)
		if err != nil {
			return nil, fmt.Errorf("%w: backup filename %q%s: %w", ports.ErrInvalidArgument, dest.Base(), suffix, err)
		}
		out[i] = bDest
	}
	return out, nil
}

type idempotentCloser struct {
	mu     sync.Mutex
	closer io.Closer
	closed bool
}

func (c *idempotentCloser) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closer == nil {
		c.closed = true
		return nil
	}
	c.closed = true
	cl := c.closer
	c.closer = nil
	return mapOSError(cl.Close())
}

type rotatingLogWriter struct {
	mu         sync.Mutex
	sfs        *ScopedFS
	dir        pathalg.LocalDir
	dest       pathalg.LocalRootedDest
	backups    []pathalg.LocalRootedDest
	maxBytes   int64
	maxBackups int
	file       *os.File
	curSize    int64
	closed     bool
}

func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	if w.curSize > 0 && (w.curSize >= w.maxBytes || int64(len(p)) > w.maxBytes-w.curSize) {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.curSize += int64(n)
	if err != nil {
		return n, mapOSError(err)
	}
	return n, nil
}

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	return w.closeFileLocked()
}

func (w *rotatingLogWriter) openLocked() error {
	osRoot, err := os.OpenRoot(w.dir.Raw())
	if err != nil {
		return mapRootOpenError(w.dir.Raw(), err)
	}
	defer func() { _ = osRoot.Close() }()

	if err := mkdirAllSegmentsInRoot(osRoot, w.dest.DirSegments(), defaultDirPerm); err != nil {
		return err
	}
	if fi, err := rejectLeafSymlink(osRoot, w.dest, true); err != nil {
		return err
	} else if fi != nil && fi.IsDir() {
		return fmt.Errorf("%w: log target %q is a directory", ports.ErrInvalidArgument, w.dest.SlashPath())
	}
	f, err := openFileNoFollowInRootOS(osRoot, w.dest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, defaultFilePerm)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return mapOSError(err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("%w: log target %q is not a regular file", ports.ErrInvalidArgument, w.dest.SlashPath())
	}
	w.file = f
	w.curSize = fi.Size()
	return nil
}

func (w *rotatingLogWriter) closeFileLocked() error {
	if w.file == nil {
		return nil
	}
	f := w.file
	w.file = nil
	return mapOSError(errors.Join(f.Sync(), f.Close()))
}

func (w *rotatingLogWriter) rotateLocked() error {
	if err := w.closeFileLocked(); err != nil {
		return err
	}
	if err := w.sfs.WithRoot(w.dir, func(root ports.RootHandle) error {
		return rotateFilesInRoot(root, w.dest, w.backups)
	}); err != nil {
		return err
	}
	return w.openLocked()
}

func rotateFilesInRoot(root ports.RootHandle, dest pathalg.LocalRootedDest, backups []pathalg.LocalRootedDest) error {
	if len(backups) == 0 {
		if err := root.Remove(dest); err != nil && !errors.Is(err, ports.ErrNotFound) {
			return err
		}
		return nil
	}
	oldest := backups[len(backups)-1]
	if err := root.Remove(oldest); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return err
	}
	for i := len(backups) - 2; i >= 0; i-- {
		if err := root.Rename(backups[i], backups[i+1]); err != nil && !errors.Is(err, ports.ErrNotFound) {
			return err
		}
	}
	if err := root.Rename(dest, backups[0]); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return err
	}
	return nil
}
