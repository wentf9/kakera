package ports

import (
	"io"
	"io/fs"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
)

type DiskSpaceInfo struct {
	TotalBytes     uint64
	AvailableBytes uint64
	FreeBytes      uint64
}

type FileInfo struct {
	Name      string
	Size      int64
	Mode      fs.FileMode
	ModTime   time.Time
	IsDir     bool
	IsSymlink bool
}

type SyncWriteCloser interface {
	io.Writer
	Sync() error
	Close() error
}

type RootHandle interface {
	Flavor() pathalg.LocalPathFlavor
	Lstat(dest pathalg.LocalRootedDest) (FileInfo, error)
	ReadFile(dest pathalg.LocalRootedDest) ([]byte, error)
	OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error)
	// OpenWriteNew omits parent-dir fsync on creation; callers commit entry durability via Sync -> Close -> Rename.
	OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (SyncWriteCloser, error)
	MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error
	AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error
	Rename(src, dst pathalg.LocalRootedDest) error
	Remove(dest pathalg.LocalRootedDest) error
	// SyncDir fsyncs root (None) or subdir (Some); degrades EINVAL/EROFS/EBADF/EOPNOTSUPP to nil on non-fsyncable POSIX FS (propagating EIO), and validates existence/type only on Windows.
	SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error
}

type RandomAccessFile interface {
	io.ReaderAt
	io.WriterAt
	Preallocate(size int64) error
	Sync() error
	Size() (int64, error)
	Close() error
}

type ScopedRootFS interface {
	LocalPathFlavor() pathalg.LocalPathFlavor
	// EnsureRoot does not fsync pre-existing ancestor directories outside dir (which may be execute-only on POSIX).
	EnsureRoot(dir pathalg.LocalDir, perm fs.FileMode) error
	StatSpace(dir pathalg.LocalDir) (DiskSpaceInfo, error)
	//kakera:syncclosure
	//kakera:borrowed
	WithRoot(dir pathalg.LocalDir, fn func(root RootHandle) error) error
	OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (RandomAccessFile, error)
	// OpenRandomAccessReadOnly opens an existing regular file strictly read-only without creating missing files or parent directories; WriteAt, Preallocate, and Sync must fail with ErrReadOnly.
	OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (RandomAccessFile, error)
	// RenameAcrossDirs MUST return ErrCrossVolume across volumes (never copy+delete) so the Finalizer runs crash-idempotent cross-volume recovery.
	RenameAcrossDirs(srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest, dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest) error
}

type PermissionTightener interface {
	TightenDirOwnerOnly(dir pathalg.LocalDir) error
	TightenFileOwnerOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error
}
