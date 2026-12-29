package disk_test

import (
	"context"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

func mustTempLocalDir(tb testing.TB) pathalg.LocalDir {
	tb.Helper()
	dir, err := osfs.ResolveLocalDir(tb.TempDir())
	if err != nil {
		tb.Fatalf("osfs.ResolveLocalDir(TempDir): %v", err)
	}
	return dir
}

func mustDest(tb testing.TB, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalRootedDest {
	tb.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		tb.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return dest
}

func readFileInFS(tb testing.TB, sfs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) []byte {
	tb.Helper()
	var data []byte
	err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		var rerr error
		data, rerr = root.ReadFile(dest)
		return rerr
	})
	if err != nil {
		tb.Fatalf("ReadFile(%s): %v", dest.SlashPath(), err)
	}
	return data
}

type realTestClock struct{}

func (realTestClock) Now() time.Time                  { return time.Now() }
func (realTestClock) Since(t time.Time) time.Duration { return time.Since(t) }
func (realTestClock) NewTimer(d time.Duration) ports.Timer {
	return &realTestTimer{t: time.NewTimer(d)}
}

func (realTestClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type realTestTimer struct {
	t *time.Timer
}

func (r *realTestTimer) C() <-chan time.Time        { return r.t.C }
func (r *realTestTimer) Stop() bool                 { return r.t.Stop() }
func (r *realTestTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }

type manualClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*manualTimer
	created atomic.Int64
	active  atomic.Int64
}

type manualTimer struct {
	clk      *manualClock
	deadline time.Time
	ch       chan time.Time
	armed    bool
}

func newManualClock() *manualClock {
	return &manualClock{
		now: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
	}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *manualClock) NewTimer(d time.Duration) ports.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &manualTimer{
		clk:      c,
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
		armed:    true,
	}
	c.created.Add(1)
	c.active.Add(1)
	c.timers = append(c.timers, tm)
	if d <= 0 {
		tm.armed = false
		c.active.Add(-1)
		tm.ch <- c.now
	}
	return tm
}

func (c *manualClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	tm := c.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	for _, tm := range c.timers {
		if tm.armed && !now.Before(tm.deadline) {
			tm.armed = false
			c.active.Add(-1)
			select {
			case tm.ch <- now:
			default:
			}
		}
	}
	c.mu.Unlock()
}

func (c *manualClock) ActiveTimers() int64 {
	return c.active.Load()
}

func (t *manualTimer) C() <-chan time.Time { return t.ch }

func (t *manualTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	was := t.armed
	if was {
		t.armed = false
		t.clk.active.Add(-1)
	}
	return was
}

func (t *manualTimer) Reset(d time.Duration) bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	was := t.armed
	select {
	case <-t.ch:
	default:
	}
	t.deadline = t.clk.now.Add(d)
	if !was {
		t.armed = true
		t.clk.active.Add(1)
	}
	if d <= 0 {
		t.armed = false
		t.clk.active.Add(-1)
		t.ch <- t.clk.now
	}
	return was
}

type hookedFS struct {
	ports.ScopedRootFS
	onWriteAt     func(base ports.RandomAccessFile, p []byte, off int64) (int, error)
	onPreallocate func(base ports.RandomAccessFile, size int64) error
	onSync        func(base ports.RandomAccessFile) error
	onClose       func(base ports.RandomAccessFile) error

	writeCalls atomic.Int64
	syncCalls  atomic.Int64
	openCount  atomic.Int64
	closeCount atomic.Int64
}

func (h *hookedFS) OpenRandomAccess(dir pathalg.LocalDir, dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.RandomAccessFile, error) {
	base, err := h.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	h.openCount.Add(1)
	return &hookedFile{fs: h, base: base}, nil
}

func (h *hookedFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	base, err := h.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	h.openCount.Add(1)
	return &hookedFile{fs: h, base: base}, nil
}

type hookedFile struct {
	fs     *hookedFS
	base   ports.RandomAccessFile
	closed atomic.Bool
}

func (f *hookedFile) ReadAt(p []byte, off int64) (int, error) {
	return f.base.ReadAt(p, off)
}

func (f *hookedFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.writeCalls.Add(1)
	if f.fs.onWriteAt != nil {
		return f.fs.onWriteAt(f.base, p, off)
	}
	return f.base.WriteAt(p, off)
}

func (f *hookedFile) Preallocate(size int64) error {
	if f.fs.onPreallocate != nil {
		return f.fs.onPreallocate(f.base, size)
	}
	return f.base.Preallocate(size)
}

func (f *hookedFile) Sync() error {
	f.fs.syncCalls.Add(1)
	if f.fs.onSync != nil {
		return f.fs.onSync(f.base)
	}
	return f.base.Sync()
}

func (f *hookedFile) Size() (int64, error) {
	return f.base.Size()
}

func (f *hookedFile) Close() error {
	if f.closed.CompareAndSwap(false, true) {
		f.fs.closeCount.Add(1)
	}
	if f.fs.onClose != nil {
		return f.fs.onClose(f.base)
	}
	return f.base.Close()
}

func waitUntil(tb testing.TB, timeout time.Duration, desc string, cond func() bool) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
		tm := time.NewTimer(time.Millisecond)
		<-tm.C
	}
}
