package automation_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
)

type manualWatchClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*manualWatchTimer
	created atomic.Int64
	active  atomic.Int64
}

type manualWatchTimer struct {
	clk      *manualWatchClock
	deadline time.Time
	ch       chan time.Time
	armed    bool
}

func newManualWatchClock(start time.Time) *manualWatchClock {
	return &manualWatchClock{now: start}
}

func (c *manualWatchClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualWatchClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *manualWatchClock) NewTimer(d time.Duration) ports.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &manualWatchTimer{clk: c, deadline: c.now.Add(d), ch: make(chan time.Time, 1), armed: true}
	c.created.Add(1)
	c.active.Add(1)
	if !tm.deadline.After(c.now) {
		tm.armed = false
		c.active.Add(-1)
		tm.ch <- c.now
	}
	c.timers = append(c.timers, tm)
	return tm
}

func (c *manualWatchClock) Sleep(ctx context.Context, d time.Duration) error {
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

func (c *manualWatchClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, tm := range c.timers {
		if tm.armed && !tm.deadline.After(c.now) {
			tm.armed = false
			c.active.Add(-1)
			select {
			case tm.ch <- c.now:
			default:
			}
		}
	}
}

func (t *manualWatchTimer) C() <-chan time.Time { return t.ch }

func (t *manualWatchTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	if !t.armed {
		return false
	}
	t.armed = false
	t.clk.active.Add(-1)
	return true
}

func (t *manualWatchTimer) Reset(d time.Duration) bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	wasArmed := t.armed
	select {
	case <-t.ch:
	default:
	}
	t.deadline = t.clk.now.Add(d)
	if !t.deadline.After(t.clk.now) {
		if wasArmed {
			t.armed = false
			t.clk.active.Add(-1)
		}
		t.ch <- t.clk.now
		return wasArmed
	}
	if !wasArmed {
		t.armed = true
		t.clk.active.Add(1)
	}
	return wasArmed
}

type realWatchFSAdapter struct {
	*osfs.ScopedFS
}

func newRealWatchFSAdapter() *realWatchFSAdapter {
	return &realWatchFSAdapter{ScopedFS: osfs.NewScopedFS()}
}

func (a *realWatchFSAdapter) OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error) {
	return osfs.OpenReadOnlyFS(dir)
}

type fakeWatchStore struct {
	mu      sync.Mutex
	records []automation.WatchHistoryRecord
	preset  map[string]bool
}

func newFakeWatchStore() *fakeWatchStore {
	return &fakeWatchStore{preset: make(map[string]bool)}
}

func watchStoreKey(watchID, relPath, sha string) string {
	return watchID + "\x00" + relPath + "\x00" + sha
}

func (s *fakeWatchStore) MarkProcessed(watchID, relPath, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.preset[watchStoreKey(watchID, relPath, sha)] = true
}

func (s *fakeWatchStore) HasWatchProcessed(_ context.Context, watchID, relPath, contentSHA256 string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preset[watchStoreKey(watchID, relPath, contentSHA256)] {
		return true, nil
	}
	for _, r := range s.records {
		if r.WatchID == watchID && r.RelPath == relPath && r.ContentSHA256 == contentSHA256 &&
			(r.Status == automation.WatchResultStatusEnqueued || r.Status == automation.WatchResultStatusDuplicate) {
			return true, nil
		}
	}
	return false, nil
}

func (s *fakeWatchStore) InsertWatchHistory(_ context.Context, record automation.WatchHistoryRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record.ID = int64(len(s.records) + 1)
	s.records = append(s.records, record)
	return nil
}

func (s *fakeWatchStore) ListWatchHistory(_ context.Context, filter automation.WatchHistoryFilter) (automation.WatchHistoryPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var matched []automation.WatchHistoryRecord
	for _, r := range s.records {
		if filter.WatchID != "" && r.WatchID != filter.WatchID {
			continue
		}
		if filter.Status.IsValid() && r.Status != filter.Status {
			continue
		}
		matched = append(matched, r)
	}
	return automation.WatchHistoryPage{Items: matched, Total: int64(len(matched))}, nil
}

func (s *fakeWatchStore) Records() []automation.WatchHistoryRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.records)
}

type fakeTaskEnqueuer struct {
	mu               sync.Mutex
	nextID           int64
	categories       map[string]bool
	ensured          []string
	uriReqs          []automation.EnqueueURIRequest
	torrentReqs      []automation.EnqueueTorrentRequest
	addURIFn         func(ctx context.Context, req automation.EnqueueURIRequest) (task.TaskID, error)
	addTorrentFn     func(ctx context.Context, req automation.EnqueueTorrentRequest) (task.TaskID, error)
	ensureCategoryFn func(ctx context.Context, name task.CategoryName) error
	enqueuedCh       chan task.TaskID
}

func newFakeTaskEnqueuer(existingCategories ...string) *fakeTaskEnqueuer {
	cats := make(map[string]bool, len(existingCategories))
	for _, c := range existingCategories {
		cats[c] = true
	}
	return &fakeTaskEnqueuer{
		categories: cats,
		enqueuedCh: make(chan task.TaskID, 32),
	}
}

func (e *fakeTaskEnqueuer) allocTaskIDLocked() task.TaskID {
	e.nextID++
	return task.TaskID(e.nextID)
}

func (e *fakeTaskEnqueuer) EnsureCategory(ctx context.Context, name task.CategoryName) error {
	e.mu.Lock()
	fn := e.ensureCategoryFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, name)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.categories[name.String()] = true
	e.ensured = append(e.ensured, name.String())
	return nil
}

func (e *fakeTaskEnqueuer) AddURI(ctx context.Context, req automation.EnqueueURIRequest) (task.TaskID, error) {
	e.mu.Lock()
	fn := e.addURIFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if cat, ok := req.Category.Get(); ok && !e.categories[cat.String()] {
		return 0, fmt.Errorf("%w: %s", automation.ErrCategoryNotFound, cat.String())
	}
	e.uriReqs = append(e.uriReqs, req)
	id := e.allocTaskIDLocked()
	select {
	case e.enqueuedCh <- id:
	default:
	}
	return id, nil
}

func (e *fakeTaskEnqueuer) AddTorrent(ctx context.Context, req automation.EnqueueTorrentRequest) (task.TaskID, error) {
	e.mu.Lock()
	fn := e.addTorrentFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if cat, ok := req.Category.Get(); ok && !e.categories[cat.String()] {
		return 0, fmt.Errorf("%w: %s", automation.ErrCategoryNotFound, cat.String())
	}
	e.torrentReqs = append(e.torrentReqs, req)
	id := e.allocTaskIDLocked()
	select {
	case e.enqueuedCh <- id:
	default:
	}
	return id, nil
}

func mustLocalDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	dir, err := osfs.ResolveLocalDir(raw)
	if err != nil {
		t.Fatalf("ResolveLocalDir(%q): %v", raw, err)
	}
	return dir
}

func mustCat(t *testing.T, raw string) task.CategoryName {
	t.Helper()
	c, err := task.ParseCategoryName(raw)
	if err != nil {
		t.Fatalf("ParseCategoryName(%q): %v", raw, err)
	}
	return c
}

func mustTag(t *testing.T, raw string) task.TagName {
	t.Helper()
	tg, err := task.ParseTagName(raw)
	if err != nil {
		t.Fatalf("ParseTagName(%q): %v", raw, err)
	}
	return tg
}

func writeFileAt(t *testing.T, root, rel string, data []byte, mtime time.Time) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", full, err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", full, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(full, mtime, mtime); err != nil {
			t.Fatalf("Chtimes(%q): %v", full, err)
		}
	}
	return full
}

func assertFileExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected file %q to exist: %v", path, err)
	}
}

func assertFileNotExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected file %q not to exist, got err=%v", path, err)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestWatchController_ValidationAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero automation.WatchController
	if zero.IsValid() || zero.Enabled() {
		t.Fatal("zero WatchController must be invalid and disabled")
	}
	if st := zero.Status(); st.Enabled || st.Running || len(st.Dirs) != 0 {
		t.Fatalf("unexpected zero Status: %+v", st)
	}
	if m := zero.Metrics(); m.ActiveDirs != 0 || m.ScansTotal != 0 {
		t.Fatalf("unexpected zero Metrics: %+v", m)
	}
	if err := zero.Start(context.Background()); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero Start err = %v, want ErrControllerClosed", err)
	}
	if _, err := zero.ScanNow(context.Background(), ""); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero ScanNow err = %v, want ErrControllerClosed", err)
	}
	if err := zero.Close(); err != nil {
		t.Fatalf("zero Close err = %v", err)
	}

	clk := newManualWatchClock(time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC))
	wfs := newRealWatchFSAdapter()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()
	dir1 := mustLocalDir(t, t.TempDir())
	dir2 := mustLocalDir(t, t.TempDir())

	validDir := automation.WatchDirConfig{
		ID: "main", Dir: dir1, Enabled: true,
		OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
	}

	oversizedLimit, _ := option.NewByteSize(automation.MaxWatchFileSizeLimit + 1)
	withDirs := func(dirs ...automation.WatchDirConfig) automation.WatchControllerConfig {
		return automation.WatchControllerConfig{Clock: clk, FS: wfs, Enqueuer: enq, Store: st, Dirs: dirs}
	}
	badCases := []struct {
		name string
		cfg  automation.WatchControllerConfig
		want error
	}{
		{"nil_clock", automation.WatchControllerConfig{FS: wfs, Enqueuer: enq, Store: st}, automation.ErrInvalidArgument},
		{"nil_fs", automation.WatchControllerConfig{Clock: clk, Enqueuer: enq, Store: st}, automation.ErrInvalidArgument},
		{"nil_enqueuer", automation.WatchControllerConfig{Clock: clk, FS: wfs, Store: st}, automation.ErrInvalidArgument},
		{"nil_store", automation.WatchControllerConfig{Clock: clk, FS: wfs, Enqueuer: enq}, automation.ErrInvalidArgument},
		{"neg_poll", automation.WatchControllerConfig{Clock: clk, FS: wfs, Enqueuer: enq, Store: st, PollInterval: algebraic.FromStdDuration(-time.Second)}, automation.ErrInvalidArgument},
		{"short_poll", automation.WatchControllerConfig{Clock: clk, FS: wfs, Enqueuer: enq, Store: st, PollInterval: algebraic.FromStdDuration(500 * time.Millisecond)}, automation.ErrInvalidArgument},
		{"neg_settle", automation.WatchControllerConfig{Clock: clk, FS: wfs, Enqueuer: enq, Store: st, SettleDelay: algebraic.FromStdDuration(-time.Millisecond)}, automation.ErrInvalidArgument},
		{"huge_max_file_size", automation.WatchControllerConfig{Clock: clk, FS: wfs, Enqueuer: enq, Store: st, MaxFileSize: oversizedLimit}, automation.ErrInvalidArgument},
		{"bad_dir_id", withDirs(automation.WatchDirConfig{ID: "bad/id", Dir: dir1, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename}), automation.ErrInvalidArgument},
		{"dot_dir_id", withDirs(automation.WatchDirConfig{ID: ".", Dir: dir1, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename}), automation.ErrInvalidArgument},
		{"dotdot_dir_id", withDirs(automation.WatchDirConfig{ID: "..", Dir: dir1, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename}), automation.ErrInvalidArgument},
		{"dup_dir_id", withDirs(validDir, automation.WatchDirConfig{
			ID: "main", Dir: dir2, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}), automation.ErrConflict},
		{"dup_dir_path", withDirs(validDir, automation.WatchDirConfig{
			ID: "other", Dir: dir1, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}), automation.ErrConflict},
		{"invalid_on_success", withDirs(automation.WatchDirConfig{ID: "x", Dir: dir1, OnError: automation.WatchOnErrorRename}), automation.ErrInvalidArgument},
		{"invalid_on_error", withDirs(automation.WatchDirConfig{ID: "x", Dir: dir1, OnSuccess: automation.WatchOnSuccessRename}), automation.ErrInvalidArgument},
		{"unsupported_pattern", withDirs(automation.WatchDirConfig{
			ID: "x", Dir: dir1, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename, Patterns: []string{".nzb"},
		}), automation.ErrUnsupportedFile},
		{"save_dir_ctrl", withDirs(automation.WatchDirConfig{
			ID: "x", Dir: dir1, SaveDir: "/tmp/a\nb", OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}), automation.ErrInvalidArgument},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := automation.NewWatchController(tc.cfg); !errors.Is(err, tc.want) {
				t.Fatalf("NewWatchController(%s) err = %v, want %v", tc.name, err, tc.want)
			}
		})
	}

	disabledCtrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: false, Clock: clk, FS: wfs, Enqueuer: enq, Store: st, Dirs: []automation.WatchDirConfig{validDir},
	})
	if err != nil {
		t.Fatalf("NewWatchController(disabled): %v", err)
	}
	if !disabledCtrl.IsValid() || disabledCtrl.Enabled() {
		t.Fatal("disabled controller should be valid and not enabled")
	}
	if err := disabledCtrl.Start(context.Background()); err != nil {
		t.Fatalf("Start(disabled): %v", err)
	}
	if err := disabledCtrl.Start(context.Background()); !errors.Is(err, automation.ErrControllerStarted) {
		t.Fatalf("double Start err = %v, want ErrControllerStarted", err)
	}
	if clk.created.Load() != 0 {
		t.Fatalf("disabled controller created %d timers, want 0", clk.created.Load())
	}
	if _, err := disabledCtrl.ScanNow(context.Background(), "missing"); !errors.Is(err, automation.ErrNotFound) {
		t.Fatalf("ScanNow(missing) err = %v, want ErrNotFound", err)
	}
	if sum, err := disabledCtrl.ScanNow(context.Background(), ""); err != nil || sum.DirsScanned != 0 {
		t.Fatalf("ScanNow(disabled) = (%+v, %v), want 0 scanned", sum, err)
	}
	if err := disabledCtrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := disabledCtrl.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := disabledCtrl.Start(context.Background()); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("Start after Close err = %v", err)
	}
}

func TestWatchController_SettleDebounceAndGrowingFileReset(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	root := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled:     true,
		SettleDelay: algebraic.FromStdDuration(2 * time.Second),
		Clock:       clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "w1", Dir: mustLocalDir(t, root), Enabled: true,
			OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	blob1, _ := buildValidTestTorrent(t, "partial.iso", []byte("chunk-1"))
	blob2, _ := buildValidTestTorrent(t, "final.iso", []byte("chunk-1-and-chunk-2-complete"))
	writeFileAt(t, root, "growing.torrent", blob1, t0)

	sum1, err := ctrl.ScanNow(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if sum1.PendingSettle != 1 || sum1.EnqueuedFiles != 0 {
		t.Fatalf("scan1 = %+v, want PendingSettle=1 Enqueued=0", sum1)
	}
	if stSnap := ctrl.Status(); stSnap.Dirs[0].PendingSettleCount != 1 {
		t.Fatalf("status PendingSettleCount = %d, want 1", stSnap.Dirs[0].PendingSettleCount)
	}

	clk.Advance(time.Second)
	sum2, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum2.PendingSettle != 1 || sum2.EnqueuedFiles != 0 {
		t.Fatalf("scan2 (1s elapsed) = (%+v, %v), want PendingSettle=1", sum2, err)
	}

	clk.Advance(500 * time.Millisecond)
	writeFileAt(t, root, "growing.torrent", blob2, clk.Now())
	sum3, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum3.PendingSettle != 1 || sum3.EnqueuedFiles != 0 {
		t.Fatalf("scan3 (file grew) = (%+v, %v), want timer reset", sum3, err)
	}

	clk.Advance(time.Second)
	sum4, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum4.PendingSettle != 1 || sum4.EnqueuedFiles != 0 {
		t.Fatalf("scan4 (1s after growth, 2.5s after initial) = (%+v, %v), must still wait", sum4, err)
	}

	clk.Advance(time.Second)
	sum5, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum5.PendingSettle != 0 || sum5.EnqueuedFiles != 1 || sum5.EnqueuedTasks != 1 {
		t.Fatalf("scan5 (2s after growth) = (%+v, %v), want Enqueued=1", sum5, err)
	}
	if len(sum5.TaskIDs) != 1 || len(sum5.Dirs[0].TaskIDs) != 1 || sum5.TaskIDs[0] != sum5.Dirs[0].TaskIDs[0] {
		t.Fatalf("scan5 TaskIDs = %v (dir=%v), want 1 matching TaskID", sum5.TaskIDs, sum5.Dirs[0].TaskIDs)
	}
	assertFileExists(t, filepath.Join(root, "growing.torrent.added"))
	assertFileNotExists(t, filepath.Join(root, "growing.torrent"))

	// SettleDelay == 0 must process immediately on first observation.
	rootZero := t.TempDir()
	writeFileAt(t, rootZero, "instant.torrent", blob2, clk.Now())
	ctrlZero, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "zero", Dir: mustLocalDir(t, rootZero), Enabled: true,
			OnSuccess: automation.WatchOnSuccessDelete, OnError: automation.WatchOnErrorRename,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrlZero.Close() }()
	sumZero, err := ctrlZero.ScanNow(context.Background(), "")
	if err != nil || sumZero.EnqueuedFiles != 1 || sumZero.PendingSettle != 0 {
		t.Fatalf("SettleDelay=0 scan = (%+v, %v), want immediate Enqueued=1", sumZero, err)
	}
}

func TestWatchController_IgnoredEntriesAndSymlinkRejection(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	root := t.TempDir()
	outside := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()

	blob, _ := buildValidTestTorrent(t, "legit.iso", []byte("valid"))
	outsideFile := writeFileAt(t, outside, "escape.torrent", blob, t0)
	writeFileAt(t, outside, "dir_escape.torrent", blob, t0)

	writeFileAt(t, root, ".hidden.torrent", blob, t0)
	writeFileAt(t, root, "a.torrent.tmp", blob, t0)
	writeFileAt(t, root, "b.torrent.part", blob, t0)
	writeFileAt(t, root, "c.torrent.crdownload", blob, t0)
	writeFileAt(t, root, "d.torrent.aria2", blob, t0)
	writeFileAt(t, root, "e.torrent.partial", blob, t0)
	writeFileAt(t, root, "old.torrent.added", blob, t0)
	writeFileAt(t, root, "bad.torrent.failed", blob, t0)
	writeFileAt(t, root, ".processed/already.torrent", blob, t0)
	writeFileAt(t, root, ".failed/errored.torrent", blob, t0)
	writeFileAt(t, root, ".git/secret.torrent", blob, t0)
	writeFileAt(t, root, "notes.md", []byte("ignored"), t0)
	writeFileAt(t, root, "links.urls", []byte("https://example.com/a.bin\n"), t0)
	writeFileAt(t, root, "good.torrent", blob, t0)

	if err := os.Symlink(outsideFile, filepath.Join(root, "link_file.torrent")); err != nil {
		t.Fatalf("Symlink(file): %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link_dir")); err != nil {
		t.Fatalf("Symlink(dir): %v", err)
	}

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "w1", Dir: mustLocalDir(t, root), Enabled: true, Recursive: true,
			Patterns:  []string{".torrent"},
			OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum, err := ctrl.ScanNow(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if sum.ScannedFiles != 1 || sum.EnqueuedFiles != 1 || sum.ErrorFiles != 0 {
		t.Fatalf("unexpected summary: %+v, want only good.torrent scanned & enqueued", sum)
	}
	assertFileExists(t, outsideFile)
	assertFileNotExists(t, outsideFile+".added")
	assertFileExists(t, filepath.Join(root, "link_file.torrent"))
	assertFileExists(t, filepath.Join(root, "links.urls"))
}

func TestWatchController_RecursiveDepthCapAndDeterministicOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	root := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()

	paths := []string{
		"0_root.torrent",
		"d1/1.torrent",
		"d1/d2/2.torrent",
		"d1/d2/d3/3.torrent",
		"d1/d2/d3/d4/4.torrent",
		"d1/d2/d3/d4/d5/5_too_deep.torrent",
	}
	for i, p := range paths {
		blob, _ := buildValidTestTorrent(t, fmt.Sprintf("f%d.bin", i), []byte(p))
		writeFileAt(t, root, p, blob, t0)
	}

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "rec", Dir: mustLocalDir(t, root), Enabled: true, Recursive: true,
			OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum, err := ctrl.ScanNow(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if sum.ScannedFiles != 5 || sum.EnqueuedFiles != 5 || len(sum.TaskIDs) != 5 || len(sum.Dirs[0].TaskIDs) != 5 {
		t.Fatalf("recursive depth cap scan = %+v, want 5 files & 5 TaskIDs (depths 0..4)", sum)
	}
	assertFileExists(t, filepath.Join(root, "d1/d2/d3/d4/d5/5_too_deep.torrent"))
	recs := st.Records()
	gotPaths := make([]string, len(recs))
	for i, r := range recs {
		gotPaths[i] = r.RelPath
	}
	wantPaths := paths[:5]
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("processed order = %v, want deterministic %v", gotPaths, wantPaths)
	}
}

func TestWatchController_SubdirCategoryMappingAndAutoCreate(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)

	t.Run("FailClosedWhenAutoCreateFalse", func(t *testing.T) {
		root := t.TempDir()
		enq := newFakeTaskEnqueuer("default", "movies")
		st := newFakeWatchStore()

		b1, _ := buildValidTestTorrent(t, "r.bin", []byte("root"))
		b2, _ := buildValidTestTorrent(t, "a.bin", []byte("anime"))
		b3, _ := buildValidTestTorrent(t, "m.bin", []byte("movies"))
		b4, _ := buildValidTestTorrent(t, "bad.bin", []byte("badcat"))
		writeFileAt(t, root, "root.torrent", b1, t0)
		writeFileAt(t, root, "anime/ep01.torrent", b2, t0)
		writeFileAt(t, root, "movies/4k/film.torrent", b3, t0)
		writeFileAt(t, root, " badcat/invalid.torrent", b4, t0)

		ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
			Enabled: true, SettleDelay: algebraic.ZeroDuration(),
			Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
			Dirs: []automation.WatchDirConfig{{
				ID: "cat", Dir: mustLocalDir(t, root), Enabled: true, Recursive: true,
				MapSubdirsToCategory: true, AutoCreateCategory: false,
				Category:  algebraic.Some(mustCat(t, "default")),
				OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Close() }()

		sum, err := ctrl.ScanNow(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if sum.EnqueuedFiles != 2 || sum.ErrorFiles != 2 {
			t.Fatalf("summary = %+v, want Enqueued=2 Error=2", sum)
		}
		assertFileExists(t, filepath.Join(root, "anime/ep01.torrent.failed"))
		assertFileExists(t, filepath.Join(root, " badcat/invalid.torrent.failed"))
		assertFileExists(t, filepath.Join(root, "movies/4k/film.torrent.added"))
		if len(enq.ensured) != 0 {
			t.Fatalf("EnsureCategory must not be called when AutoCreateCategory=false, got %v", enq.ensured)
		}
		var gotCats []string
		for _, req := range enq.torrentReqs {
			cat, _ := req.Category.Get()
			gotCats = append(gotCats, cat.String())
		}
		if !slices.Equal(gotCats, []string{"movies", "default"}) {
			t.Fatalf("enqueued categories = %v, want [movies default]", gotCats)
		}
	})

	t.Run("AutoCreateCategoryTrue", func(t *testing.T) {
		root := t.TempDir()
		enq := newFakeTaskEnqueuer()
		st := newFakeWatchStore()

		blob, _ := buildValidTestTorrent(t, "ep.bin", []byte("tv-ep"))
		writeFileAt(t, root, "tv/s01/ep01.torrent", blob, t0)

		ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
			Enabled: true, SettleDelay: algebraic.ZeroDuration(),
			Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
			Dirs: []automation.WatchDirConfig{{
				ID: "auto", Dir: mustLocalDir(t, root), Enabled: true, Recursive: true,
				MapSubdirsToCategory: true, AutoCreateCategory: true,
				Tags:      []task.TagName{mustTag(t, "hd"), mustTag(t, "auto")},
				SaveDir:   "/downloads/tv",
				Paused:    true,
				OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Close() }()

		sum, err := ctrl.ScanNow(context.Background(), "")
		if err != nil || sum.EnqueuedFiles != 1 {
			t.Fatalf("auto-create scan = (%+v, %v), want Enqueued=1", sum, err)
		}
		if !slices.Equal(enq.ensured, []string{"tv"}) {
			t.Fatalf("EnsureCategory calls = %v, want [tv]", enq.ensured)
		}
		req := enq.torrentReqs[0]
		cat, ok := req.Category.Get()
		if !ok || cat.String() != "tv" || req.SaveDir != "/downloads/tv" || !req.Paused || len(req.Tags) != 2 {
			t.Fatalf("unexpected enqueue request: %+v", req)
		}
	})
}

func TestWatchController_OnSuccessActionsWithCollisions(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ts := fmt.Sprintf("%d", t0.UTC().UnixMilli())
	clk := newManualWatchClock(t0)

	t.Run("RenameCollision", func(t *testing.T) { testWatchOnSuccessRenameCollision(t, clk, t0, ts) })
	t.Run("MoveCollision", func(t *testing.T) { testWatchOnSuccessMoveCollision(t, clk, t0, ts) })
	t.Run("DeleteAndKeepIdempotency", func(t *testing.T) { testWatchOnSuccessDeleteAndKeep(t, clk, t0) })
}

func testWatchOnSuccessRenameCollision(t *testing.T, clk *manualWatchClock, t0 time.Time, ts string) {
	t.Helper()
	root := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()
	b1, _ := buildValidTestTorrent(t, "a.bin", []byte("a"))
	b2, _ := buildValidTestTorrent(t, "b.bin", []byte("b"))
	writeFileAt(t, root, "a.torrent", b1, t0)
	writeFileAt(t, root, "a.torrent.added", []byte("existing-added"), t0)
	writeFileAt(t, root, "b.torrent", b2, t0)
	writeFileAt(t, root, "b.torrent.added", []byte("existing-added"), t0)
	writeFileAt(t, root, "b.torrent.added."+ts, []byte("existing-ts"), t0)

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "r", Dir: mustLocalDir(t, root), Enabled: true,
			OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum.EnqueuedFiles != 2 {
		t.Fatalf("scan = (%+v, %v), want Enqueued=2", sum, err)
	}
	assertFileExists(t, filepath.Join(root, "a.torrent.added."+ts))
	assertFileExists(t, filepath.Join(root, "b.torrent.added."+ts+".1"))
}

func testWatchOnSuccessMoveCollision(t *testing.T, clk *manualWatchClock, t0 time.Time, ts string) {
	t.Helper()
	root := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()
	blob, _ := buildValidTestTorrent(t, "m.bin", []byte("move"))
	writeFileAt(t, root, "sub/m.torrent", blob, t0)
	writeFileAt(t, root, ".processed/sub/m.torrent", []byte("existing"), t0)

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "m", Dir: mustLocalDir(t, root), Enabled: true, Recursive: true,
			OnSuccess: automation.WatchOnSuccessMove, OnError: automation.WatchOnErrorMove,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum.EnqueuedFiles != 1 {
		t.Fatalf("scan = (%+v, %v)", sum, err)
	}
	assertFileExists(t, filepath.Join(root, ".processed/sub/m.torrent."+ts))
}

func testWatchOnSuccessDeleteAndKeep(t *testing.T, clk *manualWatchClock, t0 time.Time) {
	t.Helper()
	rootDel := t.TempDir()
	rootKeep := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()
	blob, _ := buildValidTestTorrent(t, "k.bin", []byte("keep-or-del"))
	writeFileAt(t, rootDel, "d.torrent", blob, t0)
	writeFileAt(t, rootKeep, "k.torrent", blob, t0)

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{
			{ID: "del", Dir: mustLocalDir(t, rootDel), Enabled: true, OnSuccess: automation.WatchOnSuccessDelete, OnError: automation.WatchOnErrorKeep},
			{ID: "keep", Dir: mustLocalDir(t, rootKeep), Enabled: true, OnSuccess: automation.WatchOnSuccessKeep, OnError: automation.WatchOnErrorKeep},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum1, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum1.EnqueuedFiles != 2 {
		t.Fatalf("scan1 = (%+v, %v), want Enqueued=2", sum1, err)
	}
	assertFileNotExists(t, filepath.Join(rootDel, "d.torrent"))
	assertFileExists(t, filepath.Join(rootKeep, "k.torrent"))

	// Second scan must NOT re-enqueue kept file or add duplicate history records.
	sum2, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum2.EnqueuedFiles != 0 || sum2.DuplicateFiles != 0 {
		t.Fatalf("scan2 = (%+v, %v), want 0 enqueued and 0 duplicate churn", sum2, err)
	}
	if len(enq.torrentReqs) != 2 || len(st.Records()) != 2 {
		t.Fatalf("kept file re-enqueued or duplicated history: reqs=%d recs=%d", len(enq.torrentReqs), len(st.Records()))
	}
}

func TestWatchController_OnErrorActionsAndOversizedFile(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ts := fmt.Sprintf("%d", t0.UTC().UnixMilli())
	clk := newManualWatchClock(t0)
	rootRen := t.TempDir()
	rootMov := t.TempDir()
	rootKeep := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()

	writeFileAt(t, rootRen, "bad.urls", []byte("gopher://u:mysecret@host/x?passkey=ptsecret123\n"), t0)
	writeFileAt(t, rootRen, "bad.urls.failed", []byte("existing-failed"), t0)
	writeFileAt(t, rootMov, "sub/huge.torrent", make([]byte, 2048), t0)
	writeFileAt(t, rootKeep, "corrupt.torrent", []byte("broken"), t0)

	maxSize, _ := option.NewByteSize(1024)
	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(), MaxFileSize: maxSize,
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{
			{ID: "er", Dir: mustLocalDir(t, rootRen), Enabled: true, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename},
			{ID: "em", Dir: mustLocalDir(t, rootMov), Enabled: true, Recursive: true, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorMove},
			{ID: "ek", Dir: mustLocalDir(t, rootKeep), Enabled: true, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorKeep},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum, err := ctrl.ScanNow(context.Background(), "")
	if err != nil || sum.ErrorFiles != 3 {
		t.Fatalf("error scan = (%+v, %v), want ErrorFiles=3", sum, err)
	}
	assertFileExists(t, filepath.Join(rootRen, "bad.urls.failed."+ts))
	assertFileExists(t, filepath.Join(rootMov, ".failed/sub/huge.torrent"))
	assertFileExists(t, filepath.Join(rootKeep, "corrupt.torrent"))
	for _, rec := range st.Records() {
		if rec.Status != automation.WatchResultStatusError {
			t.Fatalf("expected error status, got %+v", rec)
		}
		if strings.Contains(rec.ErrorMessage, "mysecret") || strings.Contains(rec.ErrorMessage, "ptsecret123") {
			t.Fatalf("WatchHistoryRecord leaked secret: %q", rec.ErrorMessage)
		}
	}
}

func TestWatchController_DuplicateIdempotencyCrashRecoveryAndPartialMultiURI(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	root := t.TempDir()
	st := newFakeWatchStore()

	// Pre-mark crash.torrent as already processed in WatchStore (crash before rename).
	crashBlob, _ := buildValidTestTorrent(t, "crash.bin", []byte("crash-recovery-payload"))
	writeFileAt(t, root, "crash.torrent", crashBlob, t0)
	st.MarkProcessed("w1", "crash.torrent", sha256Hex(crashBlob))

	// Engine-level duplicate torrent.
	dupBlob, _ := buildValidTestTorrent(t, "dup.bin", []byte("engine-dup"))
	writeFileAt(t, root, "dup.torrent", dupBlob, t0)

	// Multi-URI .urls file with 1 success, 1 duplicate, 1 error (with secret in error).
	urlsContent := strings.Join([]string{
		"https://example.com/ok.bin",
		"https://example.com/dup.bin",
		"https://example.com/fail.bin?passkey=topsecret99",
	}, "\n") + "\n"
	writeFileAt(t, root, "mix.urls", []byte(urlsContent), t0)

	// Multi-magnet file where all entries are duplicates -> duplicate + on_success.
	magContent := strings.Join([]string{
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=m1",
		"magnet:?xt=urn:btih:fedcba9876543210fedcba9876543210fedcba98&dn=m2",
	}, "\n") + "\n"
	writeFileAt(t, root, "dups.magnet", []byte(magContent), t0)

	enq := newFakeTaskEnqueuer()
	enq.addTorrentFn = func(_ context.Context, _ automation.EnqueueTorrentRequest) (task.TaskID, error) {
		return 0, automation.ErrDuplicateTask
	}
	enq.addURIFn = func(_ context.Context, req automation.EnqueueURIRequest) (task.TaskID, error) {
		uri := req.URIs[0]
		switch {
		case strings.HasPrefix(uri, "magnet:"):
			if !req.InfoHash.IsSome() {
				t.Errorf("expected magnet InfoHash populated on EnqueueURIRequest")
			}
			return 0, automation.ErrDuplicateTask
		case strings.Contains(uri, "dup.bin"):
			return 0, automation.ErrDuplicateTask
		case strings.Contains(uri, "fail.bin"):
			return 0, fmt.Errorf("remote rejected %s", uri)
		default:
			enq.mu.Lock()
			defer enq.mu.Unlock()
			return enq.allocTaskIDLocked(), nil
		}
	}

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "w1", Dir: mustLocalDir(t, root), Enabled: true,
			OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum, err := ctrl.ScanNow(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if sum.DuplicateFiles != 3 || sum.PartialFiles != 1 || sum.EnqueuedTasks != 1 || sum.ErrorFiles != 0 || len(sum.TaskIDs) != 1 {
		t.Fatalf("unexpected summary: %+v, want Duplicate=3 Partial=1 EnqueuedTasks=1 TaskIDs=1", sum)
	}
	assertFileExists(t, filepath.Join(root, "crash.torrent.added"))
	assertFileExists(t, filepath.Join(root, "dup.torrent.added"))
	assertFileExists(t, filepath.Join(root, "dups.magnet.added"))
	assertFileExists(t, filepath.Join(root, "mix.urls.failed"))

	var partialRec *automation.WatchHistoryRecord
	for i := range st.Records() {
		r := st.Records()[i]
		if r.RelPath == "mix.urls" {
			partialRec = &r
		}
	}
	if partialRec == nil || partialRec.Status != automation.WatchResultStatusPartial ||
		partialRec.EnqueuedCount != 1 || partialRec.DuplicateCount != 1 || partialRec.ErrorCount != 1 || len(partialRec.TaskIDs) != 1 {
		t.Fatalf("unexpected partial history record: %+v", partialRec)
	}
	if strings.Contains(partialRec.ErrorMessage, "topsecret99") {
		t.Fatalf("partial ErrorMessage leaked passkey: %q", partialRec.ErrorMessage)
	}

	metrics := ctrl.Metrics()
	if metrics.FilesDuplicateTotal != 3 || metrics.FilesPartialTotal != 1 || metrics.ScansTotal != 1 {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}
}

func TestWatchController_PeriodicLoopScanNowAndCleanShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	root1 := t.TempDir()
	root2 := t.TempDir()
	enq := newFakeTaskEnqueuer()
	st := newFakeWatchStore()

	b1, _ := buildValidTestTorrent(t, "one.bin", []byte("one"))
	b2, _ := buildValidTestTorrent(t, "two.bin", []byte("two"))
	writeFileAt(t, root1, "one.torrent", b1, t0)

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled:      true,
		PollInterval: algebraic.FromStdDuration(5 * time.Second),
		SettleDelay:  algebraic.FromStdDuration(2 * time.Second),
		Clock:        clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{
			{ID: "w1", Dir: mustLocalDir(t, root1), Enabled: true, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename},
			{ID: "w2", Dir: mustLocalDir(t, root2), Enabled: true, OnSuccess: automation.WatchOnSuccessDelete, OnError: automation.WatchOnErrorRename},
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	// Wait for initial scan to complete and arm the poll timer.
	for clk.active.Load() < 1 {
		runtime.Gosched()
	}
	if stSnap := ctrl.Status(); !stSnap.Running || stSnap.Dirs[0].PendingSettleCount != 1 {
		t.Fatalf("after initial scan status = %+v, want Running=true PendingSettleCount=1", stSnap)
	}

	// Targeted ScanNow("w2") only scans w2.
	writeFileAt(t, root2, "two.torrent", b2, t0)
	sumW2, err := ctrl.ScanNow(context.Background(), "w2")
	if err != nil || sumW2.DirsScanned != 1 || sumW2.Dirs[0].WatchID != "w2" || sumW2.PendingSettle != 1 {
		t.Fatalf("ScanNow(w2) = (%+v, %v), want 1 dir w2 pending settle", sumW2, err)
	}

	// Advance clock by PollInterval (5s >= SettleDelay 2s) -> both files settle and enqueue.
	clk.Advance(5 * time.Second)
	<-enq.enqueuedCh
	<-enq.enqueuedCh

	for ctrl.Metrics().ScansTotal < 3 {
		runtime.Gosched()
	}
	metrics := ctrl.Metrics()
	if metrics.ActiveDirs != 2 || metrics.FilesEnqueuedTotal != 2 || metrics.ScansTotal < 3 {
		t.Fatalf("unexpected metrics after tick: %+v", metrics)
	}

	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if ctrl.IsValid() || ctrl.Status().Running {
		t.Fatal("closed controller must report invalid and not running")
	}
}

type boundedStreamFS struct {
	*realWatchFSAdapter
	streamBytes []byte
	readCount   atomic.Int64
	lstatEscape bool
}

type boundedStreamRootHandle struct {
	dir    pathalg.LocalDir
	parent *boundedStreamFS
}

func (f *boundedStreamFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	return fn(&boundedStreamRootHandle{dir: dir, parent: f})
}

func (h *boundedStreamRootHandle) Flavor() pathalg.LocalPathFlavor {
	return h.parent.LocalPathFlavor()
}

func (h *boundedStreamRootHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	if h.parent.lstatEscape {
		return ports.FileInfo{}, ports.ErrPathEscape
	}
	var info ports.FileInfo
	err := h.parent.realWatchFSAdapter.WithRoot(h.dir, func(root ports.RootHandle) error {
		var lErr error
		info, lErr = root.Lstat(dest)
		return lErr
	})
	return info, err
}

func (h *boundedStreamRootHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	var data []byte
	err := h.parent.realWatchFSAdapter.WithRoot(h.dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	return data, err
}

func (h *boundedStreamRootHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	if h.parent.streamBytes != nil {
		return &countingReader{data: h.parent.streamBytes, count: &h.parent.readCount}, nil
	}
	return nil, ports.ErrNotFound
}

func (h *boundedStreamRootHandle) OpenWriteNew(pathalg.LocalRootedDest, fs.FileMode) (ports.SyncWriteCloser, error) {
	return nil, errors.New("unsupported")
}

func (h *boundedStreamRootHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	return h.parent.realWatchFSAdapter.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.MkdirAll(dest, perm)
	})
}

func (h *boundedStreamRootHandle) AtomicReplace(pathalg.LocalRootedDest, []byte, fs.FileMode) error {
	return errors.New("unsupported")
}

func (h *boundedStreamRootHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	return h.parent.realWatchFSAdapter.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Rename(src, dst)
	})
}

func (h *boundedStreamRootHandle) Remove(dest pathalg.LocalRootedDest) error {
	return h.parent.realWatchFSAdapter.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Remove(dest)
	})
}

func (h *boundedStreamRootHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	return h.parent.realWatchFSAdapter.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.SyncDir(dest)
	})
}

type countingReader struct {
	data  []byte
	off   int
	count *atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	r.count.Add(int64(n))
	return n, nil
}

func (r *countingReader) Close() error { return nil }

func TestWatchController_LimitReaderBoundsAndTOCTOUSymlinkSkip(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)

	t.Run("LimitReaderCapsGrowingReadStream", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, "grow.urls", []byte("https://example.com/a.bin\n"), t0)

		maxSize, _ := option.NewByteSize(256)
		bfs := &boundedStreamFS{
			realWatchFSAdapter: newRealWatchFSAdapter(),
			streamBytes:        make([]byte, 8192),
		}
		enq := newFakeTaskEnqueuer()
		st := newFakeWatchStore()
		ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
			Enabled: true, SettleDelay: algebraic.ZeroDuration(), MaxFileSize: maxSize,
			Clock: clk, FS: bfs, Enqueuer: enq, Store: st,
			Dirs: []automation.WatchDirConfig{{
				ID: "lim", Dir: mustLocalDir(t, root), Enabled: true,
				OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Close() }()

		sum, err := ctrl.ScanNow(context.Background(), "")
		if err != nil || sum.ErrorFiles != 1 {
			t.Fatalf("limit scan = (%+v, %v), want ErrorFiles=1", sum, err)
		}
		if got := bfs.readCount.Load(); got != 257 {
			t.Fatalf("LimitReader read %d bytes, want exactly maxFileSize+1 = 257", got)
		}
		assertFileExists(t, filepath.Join(root, "grow.urls.failed"))
	})

	t.Run("TOCTOUPathEscapeSkippedSafely", func(t *testing.T) {
		root := t.TempDir()
		writeFileAt(t, root, "swap.urls", []byte("https://example.com/a.bin\n"), t0)

		bfs := &boundedStreamFS{
			realWatchFSAdapter: newRealWatchFSAdapter(),
			lstatEscape:        true,
		}
		enq := newFakeTaskEnqueuer()
		st := newFakeWatchStore()
		ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
			Enabled: true, SettleDelay: algebraic.ZeroDuration(),
			Clock: clk, FS: bfs, Enqueuer: enq, Store: st,
			Dirs: []automation.WatchDirConfig{{
				ID: "esc", Dir: mustLocalDir(t, root), Enabled: true,
				OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Close() }()

		sum, err := ctrl.ScanNow(context.Background(), "")
		if err != nil || sum.EnqueuedFiles != 0 || sum.ErrorFiles != 0 {
			t.Fatalf("TOCTOU escape scan = (%+v, %v), want safe skip (0 enqueued, 0 error)", sum, err)
		}
		assertFileExists(t, filepath.Join(root, "swap.urls"))
		assertFileNotExists(t, filepath.Join(root, "swap.urls.failed"))
		if len(st.Records()) != 0 {
			t.Fatalf("TOCTOU escape must not insert history, got %+v", st.Records())
		}
	})
}

func TestWatchController_NonRecursiveDisabledDirAndContextAbort(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)

	t.Run("NonRecursiveAndDisabledDir", func(t *testing.T) {
		rootActive := t.TempDir()
		rootDisabled := t.TempDir()
		enq := newFakeTaskEnqueuer()
		st := newFakeWatchStore()
		blob, _ := buildValidTestTorrent(t, "nr.bin", []byte("non-recursive"))
		writeFileAt(t, rootActive, "top.torrent", blob, t0)
		writeFileAt(t, rootActive, "sub/nested.torrent", blob, t0)
		writeFileAt(t, rootDisabled, "ignored.torrent", blob, t0)

		ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
			Enabled: true, SettleDelay: algebraic.ZeroDuration(),
			Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
			Dirs: []automation.WatchDirConfig{
				{ID: "act", Dir: mustLocalDir(t, rootActive), Enabled: true, Recursive: false, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename},
				{ID: "dis", Dir: mustLocalDir(t, rootDisabled), Enabled: false, Recursive: true, OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Close() }()

		sum, err := ctrl.ScanNow(context.Background(), "")
		if err != nil || sum.DirsScanned != 1 || sum.EnqueuedFiles != 1 {
			t.Fatalf("scan = (%+v, %v), want 1 active dir, 1 enqueued", sum, err)
		}
		assertFileExists(t, filepath.Join(rootActive, "sub/nested.torrent"))
		sumDis, err := ctrl.ScanNow(context.Background(), "dis")
		if err != nil || sumDis.DirsScanned != 0 {
			t.Fatalf("ScanNow(disabled) = (%+v, %v), want 0 dirs scanned", sumDis, err)
		}
		assertFileExists(t, filepath.Join(rootDisabled, "ignored.torrent"))
	})

	t.Run("ContextCancelDuringEnqueueDoesNotMarkFailed", func(t *testing.T) {
		root := t.TempDir()
		st := newFakeWatchStore()
		enq := newFakeTaskEnqueuer()
		blob, _ := buildValidTestTorrent(t, "cancel.bin", []byte("cancel-mid-scan"))
		writeFileAt(t, root, "cancel.torrent", blob, t0)

		ctx, cancel := context.WithCancel(context.Background())
		enq.addTorrentFn = func(_ context.Context, _ automation.EnqueueTorrentRequest) (task.TaskID, error) {
			cancel()
			return 0, context.Canceled
		}

		ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
			Enabled: true, SettleDelay: algebraic.ZeroDuration(),
			Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
			Dirs: []automation.WatchDirConfig{{
				ID: "c1", Dir: mustLocalDir(t, root), Enabled: true,
				OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Close() }()

		if _, err := ctrl.ScanNow(ctx, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("ScanNow(canceled) err = %v, want context.Canceled", err)
		}
		assertFileExists(t, filepath.Join(root, "cancel.torrent"))
		assertFileNotExists(t, filepath.Join(root, "cancel.torrent.failed"))
		if len(st.Records()) != 0 {
			t.Fatalf("canceled enqueue must not record failed history, got %+v", st.Records())
		}
	})
}

func TestWatchController_InvalidZeroTaskIDFailsClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	root := t.TempDir()
	st := newFakeWatchStore()
	enq := newFakeTaskEnqueuer()
	blob, _ := buildValidTestTorrent(t, "bad-id.bin", []byte("zero-task-id-payload"))
	writeFileAt(t, root, "bad.torrent", blob, t0)
	writeFileAt(t, root, "bad.urls", []byte("https://example.com/one.bin\n"), t0)

	enq.addTorrentFn = func(_ context.Context, _ automation.EnqueueTorrentRequest) (task.TaskID, error) {
		return 0, nil
	}
	enq.addURIFn = func(_ context.Context, _ automation.EnqueueURIRequest) (task.TaskID, error) {
		return 0, nil
	}

	ctrl, err := automation.NewWatchController(automation.WatchControllerConfig{
		Enabled: true, SettleDelay: algebraic.ZeroDuration(),
		Clock: clk, FS: newRealWatchFSAdapter(), Enqueuer: enq, Store: st,
		Dirs: []automation.WatchDirConfig{{
			ID: "inv", Dir: mustLocalDir(t, root), Enabled: true,
			OnSuccess: automation.WatchOnSuccessRename, OnError: automation.WatchOnErrorRename,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	sum, err := ctrl.ScanNow(context.Background(), "")
	if err != nil {
		t.Fatalf("ScanNow: %v", err)
	}
	if sum.ErrorFiles != 2 || sum.EnqueuedFiles != 0 || sum.EnqueuedTasks != 0 || len(sum.TaskIDs) != 0 {
		t.Fatalf("zero TaskID must fail closed as error, got summary=%+v", sum)
	}
	assertFileExists(t, filepath.Join(root, "bad.torrent.failed"))
	assertFileExists(t, filepath.Join(root, "bad.urls.failed"))
	for _, rec := range st.Records() {
		if rec.Status != automation.WatchResultStatusError || len(rec.TaskIDs) != 0 {
			t.Fatalf("unexpected history record for invalid TaskID: %+v", rec)
		}
	}
}
