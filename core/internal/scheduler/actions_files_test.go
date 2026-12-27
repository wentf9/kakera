package scheduler_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type btPriorityTestEngine struct {
	mu       sync.Mutex
	proto    task.Protocol
	startCh  chan struct{}
	release  chan struct{}
	sessions map[task.GID]*btPriorityTestSession
}

func newBTPriorityTestEngine(holdStart bool) *btPriorityTestEngine {
	e := &btPriorityTestEngine{
		proto:    task.ProtocolBitTorrent,
		startCh:  make(chan struct{}, 4),
		sessions: make(map[task.GID]*btPriorityTestSession),
	}
	if holdStart {
		e.release = make(chan struct{})
	}
	return e
}

func (e *btPriorityTestEngine) Protocol() task.Protocol { return e.proto }
func (e *btPriorityTestEngine) CanHandle(string) bool   { return true }

func (e *btPriorityTestEngine) Start(
	ctx context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	sess := &btPriorityTestSession{cb: cb}
	e.mu.Lock()
	e.sessions[t.GID] = sess
	rel := e.release
	e.mu.Unlock()
	e.startCh <- struct{}{}
	if rel != nil {
		select {
		case <-rel:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return sess, nil
}

func (e *btPriorityTestEngine) session(gid task.GID) *btPriorityTestSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sessions[gid]
}

type btPriorityTestSession struct {
	mu      sync.Mutex
	cb      ports.SessionCallbacks
	updates []ports.SessionUpdate
	stopped bool
}

func (s *btPriorityTestSession) Pause(context.Context) error  { return nil }
func (s *btPriorityTestSession) Cancel(context.Context) error { return nil }
func (s *btPriorityTestSession) Snapshot() task.TaskProgress  { return task.TaskProgress{} }
func (s *btPriorityTestSession) Peers() []ports.PeerInfo      { return nil }
func (s *btPriorityTestSession) OnFinalized([]task.TaskFile) error {
	return nil
}

func (s *btPriorityTestSession) UpdateOptions(update ports.SessionUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errors.New("session closed")
	}
	cp := ports.SessionUpdate{Options: update.Options.Clone()}
	if p, ok := update.FilePriorities.Get(); ok {
		cp.FilePriorities = algebraic.Some(slices.Clone(p))
	}
	s.updates = append(s.updates, cp)
	return nil
}

func (s *btPriorityTestSession) recordedUpdateCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updates)
}

func (s *btPriorityTestSession) recordedPriorities() [][]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]int, 0, len(s.updates))
	for _, u := range s.updates {
		if p, ok := u.FilePriorities.Get(); ok {
			out = append(out, slices.Clone(p))
		}
	}
	return out
}

type failUpdateTaskRepo struct {
	*sim.SimTaskRepo
	failUpdate atomic.Bool
}

func (r *failUpdateTaskRepo) UpdateTask(ctx context.Context, t *task.Task) error {
	if r.failUpdate.Load() {
		return errors.New("injected repo UpdateTask failure")
	}
	return r.SimTaskRepo.UpdateTask(ctx, t)
}

func newBTPriorityScheduler(t *testing.T, eng ports.ProtocolEngine, repoWrap func(*sim.SimTaskRepo) ports.TaskRepo) (*scheduler.Scheduler, *sim.SimTaskRepo, *sim.SynctestClock, pathalg.LocalDir) {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	baseRepo := sim.NewSimTaskRepo()
	target := mustDir(t, "/mnt/downloads", pathalg.LocalPathFlavorPOSIX)
	work := mustDir(t, "/tmp/work", pathalg.LocalPathFlavorPOSIX)
	if err := baseFS.EnsureRoot(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := baseFS.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}
	var repo ports.TaskRepo = baseRepo
	if repoWrap != nil {
		repo = repoWrap(baseRepo)
	}
	sched, err := scheduler.New(scheduler.Config{
		Repo: repo, FS: baseFS, Clock: clk, Entropy: sim.NewSeededRand(91),
		Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: target,
		DefaultTempDir: algebraic.Some(work), ProgressFlushInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sched, baseRepo, clk, target
}

func seedBTTaskForPriority(
	t *testing.T,
	repo *sim.SimTaskRepo,
	clk *sim.SynctestClock,
	target pathalg.LocalDir,
	id uint64,
	proto task.Protocol,
	state task.TaskStateKind,
	files []task.TaskFile,
	metaBlob []byte,
) task.GID {
	t.Helper()
	tid := task.TaskID(id)
	gid, err := task.GIDFromTaskID(tid)
	if err != nil {
		t.Fatal(err)
	}
	now := clk.Now()
	uri := "magnet:?xt=urn:btih:0000000000000000000000000000000000000001"
	if proto != task.ProtocolBitTorrent {
		uri = "https://example.com/file.bin"
	}
	tk := &task.Task{
		ID: tid, GID: gid, Protocol: proto, State: state,
		FinalizingPhase: task.FinalizingPhaseNone, QueueOrder: int64(id), Name: "album",
		URIs: []string{uri}, MetaBlob: slices.Clone(metaBlob), TargetDir: target,
		Files: slices.Clone(files), CreatedAt: now, UpdatedAt: now,
	}
	if state == task.StateCompleted || state == task.StateSeeding {
		tk.CompletedAt = algebraic.Some(now)
	}
	if err := repo.CreateTask(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	return gid
}

func TestSetFilePriorities_GuardsAndPadding(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng := newBTPriorityTestEngine(false)
		sched, repo, clk, target := newBTPriorityScheduler(t, eng, nil)
		defer func() { _ = sched.Shutdown(context.Background()) }()
		defer func() { _ = repo.Close() }()

		padBlob := []byte("d4:infod5:filesld6:lengthi100e4:pathl5:a.bineed4:attr1:p6:lengthi64e4:pathl4:.pad2:64eee4:name5:album12:piece lengthi16384e6:pieces20:01234567890123456789ee")
		baseFiles := []task.TaskFile{
			{Index: 1, RelPath: mustDest(t, "album/a.bin", pathalg.LocalPathFlavorPOSIX), Length: 100, Selected: true},
			{Index: 2, RelPath: mustDest(t, "album/.pad/64", pathalg.LocalPathFlavorPOSIX), Length: 64, Selected: false},
		}

		pausedBT := seedBTTaskForPriority(t, repo, clk, target, 1, task.ProtocolBitTorrent, task.StatePaused, baseFiles, padBlob)
		httpGID := seedBTTaskForPriority(t, repo, clk, target, 2, task.ProtocolHTTP, task.StatePaused, baseFiles[:1], nil)
		noFiles := seedBTTaskForPriority(t, repo, clk, target, 3, task.ProtocolBitTorrent, task.StatePaused, nil, nil)
		completed := seedBTTaskForPriority(t, repo, clk, target, 4, task.ProtocolBitTorrent, task.StateCompleted, baseFiles, nil)
		removed := seedBTTaskForPriority(t, repo, clk, target, 5, task.ProtocolBitTorrent, task.StateRemoved, baseFiles, nil)
		seeding := seedBTTaskForPriority(t, repo, clk, target, 6, task.ProtocolBitTorrent, task.StateSeeding, baseFiles, nil)
		verifying := seedBTTaskForPriority(t, repo, clk, target, 7, task.ProtocolBitTorrent, task.StateVerifying, baseFiles, nil)
		finalizing := seedBTTaskForPriority(t, repo, clk, target, 8, task.ProtocolBitTorrent, task.StateFinalizing, baseFiles, nil)

		if err := sched.SetFilePriorities(ctx, httpGID, map[int]int{1: 1}); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Errorf("non-BT err = %v, want ErrInvalidOption", err)
		}
		if err := sched.SetFilePriorities(ctx, noFiles, map[int]int{1: 1}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Errorf("empty files err = %v, want ErrIllegalState", err)
		}
		for _, tc := range []struct {
			name string
			gid  task.GID
		}{
			{"completed", completed}, {"removed", removed}, {"seeding", seeding}, {"verifying", verifying},
		} {
			if err := sched.SetFilePriorities(ctx, tc.gid, map[int]int{1: 1}); !errors.Is(err, scheduler.ErrIllegalState) {
				t.Errorf("%s err = %v, want ErrIllegalState", tc.name, err)
			}
		}
		if err := sched.SetFilePriorities(ctx, finalizing, map[int]int{1: 1}); !errors.Is(err, scheduler.ErrNotInterruptible) {
			t.Errorf("finalizing err = %v, want ErrNotInterruptible", err)
		}
		if err := sched.SetFilePriorities(ctx, pausedBT, map[int]int{2: 1}); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Errorf("padding non-zero err = %v, want ErrInvalidOption", err)
		}
		if err := sched.SetFilePriorities(ctx, pausedBT, map[int]int{1: task.FilePriorityHighest}); err != nil {
			t.Fatalf("pausedBT SetFilePriorities: %v", err)
		}
		got, err := repo.GetTask(ctx, task.TaskID(1))
		if err != nil || got.Files[0].Priority != task.FilePriorityHighest {
			t.Fatalf("persisted priority = (%v, %+v), want 2", err, got)
		}

		if err := sched.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := sched.SetFilePriorities(ctx, pausedBT, map[int]int{1: 0}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Errorf("closed scheduler err = %v, want ErrSchedulerClosed", err)
		}
	})
}

func TestSetFilePriorities_LivePushRollbackMetadataAndPendingFlush(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng := newBTPriorityTestEngine(true)
		var wrapped *failUpdateTaskRepo
		sched, repo, clk, target := newBTPriorityScheduler(t, eng, func(base *sim.SimTaskRepo) ports.TaskRepo {
			wrapped = &failUpdateTaskRepo{SimTaskRepo: base}
			return wrapped
		})
		defer func() { _ = sched.Shutdown(context.Background()) }()
		defer func() { _ = repo.Close() }()

		files := []task.TaskFile{
			{Index: 1, RelPath: mustDest(t, "album/a.bin", pathalg.LocalPathFlavorPOSIX), Length: 100, Selected: true, Priority: task.FilePriorityHigh},
			{Index: 2, RelPath: mustDest(t, "album/b.bin", pathalg.LocalPathFlavorPOSIX), Length: 200, Selected: true, Priority: task.FilePriorityLow},
		}
		gid := seedBTTaskForPriority(t, repo, clk, target, 10, task.ProtocolBitTorrent, task.StatePending, files, nil)
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		<-eng.startCh

		if err := sched.SetFilePriorities(ctx, gid, map[int]int{1: task.FilePriorityHighest}); err != nil {
			t.Fatalf("in-flight start SetFilePriorities: %v", err)
		}
		close(eng.release)
		synctest.Wait()

		sess := eng.session(gid)
		if sess == nil {
			t.Fatal("expected active session")
		}
		prios := sess.recordedPriorities()
		if len(prios) != 1 || !slices.Equal(prios[0], []int{2, -1}) {
			t.Fatalf("pending flush priorities = %v, want [[2 -1]]", prios)
		}

		metaFiles := slices.Clone(files)
		metaFiles[0].Priority = 0
		metaFiles[1].Priority = 0
		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{Name: "album", TotalLength: 300, Files: metaFiles}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		afterMeta, err := repo.GetTask(ctx, task.TaskID(10))
		if err != nil {
			t.Fatal(err)
		}
		if afterMeta.Files[0].Priority != 2 || afterMeta.Files[1].Priority != -1 {
			t.Fatalf("metadata wiped persisted priorities: %+v", afterMeta.Files)
		}

		wrapped.failUpdate.Store(true)
		if err := sched.SetFilePriorities(ctx, gid, map[int]int{2: task.FilePriorityHigh}); err == nil {
			t.Fatal("expected error from failing repo UpdateTask")
		}
		wrapped.failUpdate.Store(false)
		prios = sess.recordedPriorities()
		if len(prios) != 3 || !slices.Equal(prios[1], []int{2, 1}) || !slices.Equal(prios[2], []int{2, -1}) {
			t.Fatalf("expected push [2 1] then rollback [2 -1], got %v", prios)
		}
	})
}

func TestSetFilePriorities_SeedingPendingOptsOmitsFilePriorities(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng := newBTPriorityTestEngine(true)
		sched, repo, clk, target := newBTPriorityScheduler(t, eng, nil)
		defer func() { _ = sched.Shutdown(context.Background()) }()
		defer func() { _ = repo.Close() }()

		files := []task.TaskFile{
			{Index: 1, RelPath: mustDest(t, "seed/a.bin", pathalg.LocalPathFlavorPOSIX), Length: 100, CompletedLength: 100, Selected: true, Priority: task.FilePriorityHigh},
		}
		gid := seedBTTaskForPriority(t, repo, clk, target, 11, task.ProtocolBitTorrent, task.StateSeeding, files, nil)
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		<-eng.startCh

		var patch option.TaskOptionLayer
		patch.MaxUploadLimit = algebraic.Some(mustRate(t, 1024))
		if err := sched.ChangeOption(ctx, gid, patch); err != nil {
			t.Fatalf("ChangeOption on starting seeding task: %v", err)
		}
		close(eng.release)
		synctest.Wait()

		sess := eng.session(gid)
		if sess == nil {
			t.Fatal("expected seeding session")
		}
		if got := sess.recordedUpdateCount(); got != 1 {
			t.Fatalf("expected 1 flushed UpdateOptions call, got %d", got)
		}
		if prios := sess.recordedPriorities(); len(prios) != 0 {
			t.Fatalf("expected FilePriorities.IsNone() for StateSeeding flush, got %v", prios)
		}
	})
}
