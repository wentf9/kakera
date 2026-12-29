package osfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/wentf9/kakera/core/ports"
)

var _ ports.RandomAccessFile = (*randomAccessFile)(nil)

type randomAccessFile struct {
	mu       sync.RWMutex
	file     *os.File
	readOnly bool
	closed   bool
}

func newRandomAccessFile(f *os.File) *randomAccessFile {
	return &randomAccessFile{file: f}
}

func newReadOnlyRandomAccessFile(f *os.File) *randomAccessFile {
	return &randomAccessFile{file: f, readOnly: true}
}

func (r *randomAccessFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative read offset %d", ports.ErrInvalidArgument, off)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || r.file == nil {
		return 0, os.ErrClosed
	}
	n, err := r.file.ReadAt(p, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, mapOSError(err)
	}
	return n, err
}

func (r *randomAccessFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative write offset %d", ports.ErrInvalidArgument, off)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || r.file == nil {
		return 0, os.ErrClosed
	}
	if r.readOnly {
		return 0, ports.ErrReadOnly
	}
	n, err := r.file.WriteAt(p, off)
	if err != nil {
		return n, mapOSError(err)
	}
	return n, nil
}

func (r *randomAccessFile) Preallocate(size int64) error {
	if size < 0 {
		return fmt.Errorf("%w: negative preallocate size %d", ports.ErrInvalidArgument, size)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.file == nil {
		return os.ErrClosed
	}
	if r.readOnly {
		return ports.ErrReadOnly
	}
	if size == 0 {
		return nil
	}
	return preallocateFileOS(r.file, size)
}

func (r *randomAccessFile) Sync() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || r.file == nil {
		return os.ErrClosed
	}
	if r.readOnly {
		return ports.ErrReadOnly
	}
	return mapOSError(r.file.Sync())
}

func (r *randomAccessFile) Size() (int64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || r.file == nil {
		return 0, os.ErrClosed
	}
	fi, err := r.file.Stat()
	if err != nil {
		return 0, mapOSError(err)
	}
	return fi.Size(), nil
}

func (r *randomAccessFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.file == nil {
		r.closed = true
		return nil
	}
	r.closed = true
	f := r.file
	r.file = nil
	return mapOSError(f.Close())
}

func ensureFileSizeFallback(f *os.File, size int64) error {
	fi, err := f.Stat()
	if err != nil {
		return mapOSError(err)
	}
	if fi.Size() >= size {
		return nil
	}
	return mapOSError(f.Truncate(size))
}
