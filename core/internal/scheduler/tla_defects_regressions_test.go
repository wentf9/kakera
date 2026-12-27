package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type tlaTrackedEngine struct {
	proto task.Protocol

	mu           sync.Mutex
	startErr     error
	startErrOnce bool
	sessions     map[task.TaskID]*tlaTrackedSession
	startCount   int
}

func newTLATrackedEngine(proto task.Protocol) *tlaTrackedEngine {
	return &tlaTrackedEngine{
		proto:    proto,
		sessions: make(map[task.TaskID]*tlaTrackedSession),
	}
}

func (e *tlaTrackedEngine) Protocol() task.Protocol { return e.proto }
func (e *tlaTrackedEngine) CanHandle(_ string) bool { return true }

func (e *tlaTrackedEngine) Start(
	_ context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.mu.Lock()
	e.startCount++
	if e.startErr != nil {
		err := e.startErr
		if e.startErrOnce {
			e.startErr = nil
		}
		e.mu.Unlock()
		return nil, err
	}
	sess := &tlaTrackedSession{cb: cb}
	e.sessions[t.ID] = sess
	e.mu.Unlock()
	return sess, nil
}

func (e *tlaTrackedEngine) waitSession(t *testing.T, id task.TaskID) *tlaTrackedSession {
	t.Helper()
	synctest.Wait()
	e.mu.Lock()
	sess := e.sessions[id]
	e.mu.Unlock()
	if sess == nil {
		t.Fatalf("expected tracked session for task %s", id)
	}
	return sess
}

type tlaTrackedSession struct {
	cb             ports.SessionCallbacks
	pauseCalls     atomic.Int32
	cancelCalls    atomic.Int32
	finalizedCalls atomic.Int32
	onFinalizedErr error
}

var _ ports.FinalizedAwareSession = (*tlaTrackedSession)(nil)

func (s *tlaTrackedSession) Pause(_ context.Context) error {
	s.pauseCalls.Add(1)
	return nil
}

func (s *tlaTrackedSession) Cancel(_ context.Context) error {
	s.cancelCalls.Add(1)
	return nil
}

func (s *tlaTrackedSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *tlaTrackedSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	return task.TaskProgress{}, task.TaskLiveMetrics{}
}
func (s *tlaTrackedSession) Peers() []ports.PeerInfo { return nil }
func (s *tlaTrackedSession) OnFinalized(_ []task.TaskFile) error {
	s.finalizedCalls.Add(1)
	return s.onFinalizedErr
}

func newTLATestScheduler(
	t *testing.T,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	clk ports.Clock,
	targetDir pathalg.LocalDir,
	maxConcurrent int,
	engines ...ports.ProtocolEngine,
) *scheduler.Scheduler {
	t.Helper()
	sched, err := scheduler.New(scheduler.Config{
		Repo:                  repo,
		FS:                    fs,
		Clock:                 clk,
		Entropy:               sim.NewSeededRand(20261216),
		Engines:               engines,
		DefaultTargetDir:      targetDir,
		ProgressFlushInterval: 200 * time.Millisecond,
		DuplicatePolicy:       scheduler.DuplicateAllow,
		GlobalOptions: globalOptsWith(func(g *option.GlobalOptions) {
			g.MaxConcurrentDownloads = maxConcurrent
		}),
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	return sched
}

func resolveSingleFileMeta(t *testing.T, sess *tlaTrackedSession, rel pathalg.LocalRootedDest, size int64) {
	t.Helper()
	if err := sess.cb.OnMetadataResolved(context.Background(), ports.ResolvedMetadata{
		Name:         rel.Base(),
		TotalLength:  size,
		AcceptRanges: true,
		Files: []task.TaskFile{{
			Index:    0,
			RelPath:  rel,
			Length:   size,
			Selected: true,
		}},
	}); err != nil {
		t.Fatalf("OnMetadataResolved(%s): %v", rel, err)
	}
}

func seedRepoTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	tk *task.Task,
) {
	t.Helper()
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask(%d): %v", tk.ID, err)
	}
}

func TestRegression_PartialEffectRollbackKeepsLiveSessionAndVerifier(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PauseAndRemoveDBFailureKeepSessionAliveAndSlotHealthy", testRegression15PauseRemoveRollback)
	t.Run("SessionStartErrorPersistRetry", testRegression15StartErrorRetry)
	t.Run("VerifyDoneOkAndFailPersistRetry", testRegression15VerifyDoneRetry)
	t.Run("PauseSupersedesPendingPersistRetry", testRegression15PauseSupersedesPersistRetry)
}

func mustAddURI(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, req scheduler.AddURIRequest) *task.Task {
	t.Helper()
	tk, err := sched.AddURI(ctx, req)
	if err != nil {
		t.Fatalf("AddURI(%v): %v", req.URIs, err)
	}
	return tk
}

func startAsyncControl(t *testing.T, ctx context.Context, fn func(context.Context) error) (<-chan error, func()) {
	t.Helper()
	done := make(chan error, 1)
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	if err := nursery.Go(func(cctx context.Context) error {
		done <- fn(cctx)
		return nil
	}); err != nil {
		_ = nursery.Close()
		t.Fatalf("nursery.Go: %v", err)
	}
	return done, func() { _ = nursery.Close() }
}

func assertChannelPending(t *testing.T, ch <-chan error, label string) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-ch:
		t.Fatalf("%s returned early: %v (expected deferred)", label, err)
	default:
	}
}

func testRegression15PauseRemoveRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		t1 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/a.bin"}})
		t2 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/b.bin"}})
		s1 := eng.waitSession(t, t1.ID)
		payload := []byte("partial-rollback-payload")
		rel := mustDest(t, "a.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)
		resolveSingleFileMeta(t, s1, rel, int64(len(payload)))

		dbErr := errors.New("sqlite busy on pause")
		var failUpdate atomic.Bool
		failUpdate.Store(true)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && failUpdate.Load() {
				return dbErr
			}
			return nil
		})
		assertPauseRemoveRollbackKeepsHealthy(t, ctx, sched, t1.ID, t2.ID, s1, dbErr)

		failUpdate.Store(false)
		if _, err := sched.Remove(ctx, t1.ID, scheduler.RemoveOptions{}); err != nil {
			t.Fatalf("Remove after recovery: %v", err)
		}
		synctest.Wait()
		if s1.cancelCalls.Load() != 1 {
			t.Fatalf("cancelCalls = %d, want 1", s1.cancelCalls.Load())
		}
		_ = eng.waitSession(t, t2.ID)
		waitTaskState(t, sched, clk, t2.ID, task.StateResolving)
	})
}

func assertPauseRemoveRollbackKeepsHealthy(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	id1, id2 task.TaskID,
	s1 *tlaTrackedSession,
	wantErr error,
) {
	t.Helper()
	if err := sched.Pause(ctx, id1, false); !errors.Is(err, wantErr) {
		t.Fatalf("Pause err = %v, want %v", err, wantErr)
	}
	synctest.Wait()
	if s1.pauseCalls.Load() != 0 || s1.cancelCalls.Load() != 0 {
		t.Fatalf("Pause DB rollback destroyed session: pause=%d cancel=%d", s1.pauseCalls.Load(), s1.cancelCalls.Load())
	}
	if _, err := sched.Remove(ctx, id1, scheduler.RemoveOptions{Force: true}); !errors.Is(err, wantErr) {
		t.Fatalf("Remove err = %v, want %v", err, wantErr)
	}
	synctest.Wait()
	if s1.cancelCalls.Load() != 0 {
		t.Fatalf("Remove DB rollback canceled session: cancel=%d", s1.cancelCalls.Load())
	}
	got1, _ := sched.GetTask(ctx, id1)
	got2, _ := sched.GetTask(ctx, id2)
	if got1.State != task.StateActive || got2.State != task.StatePending {
		t.Fatalf("unexpected states after rollback: t1=%s t2=%s, want active/pending", got1.State, got2.State)
	}
}

func testRegression15StartErrorRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		eng.startErr = ports.ErrFatalRemote
		eng.startErrOnce = true

		failUpdateTimesWhen(repo, 2, errors.New("transient db busy on start err"), func(tk *task.Task) bool {
			return tk.State == task.StateError
		})

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		t1, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/fail.bin"}})
		if err != nil {
			t.Fatalf("AddURI t1: %v", err)
		}
		t2, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/next.bin"}})
		if err != nil {
			t.Fatalf("AddURI t2: %v", err)
		}

		got1 := waitTaskState(t, sched, clk, t1.ID, task.StateError)
		if got1.ErrorKind != task.ErrorRemoteFatal {
			t.Fatalf("t1 ErrorKind = %v, want ErrorRemoteFatal", got1.ErrorKind)
		}
		_ = eng.waitSession(t, t2.ID)
		waitTaskState(t, sched, clk, t2.ID, task.StateResolving)
	})
}

func testRegression15VerifyDoneRetry(t *testing.T) {
	t.Run("VerifyOkRetry", func(t *testing.T) {
		runRegression15VerifyCase(t, true)
	})
	t.Run("VerifyFailRetry", func(t *testing.T) {
		runRegression15VerifyCase(t, false)
	})
}

func runRegression15VerifyCase(t *testing.T, checksumMatches bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("verify-retry-payload-0123456789")
		cs := sha256Checksum(t, payload)
		if !checksumMatches {
			cs = mustChecksum(t, "sha-256=0000000000000000000000000000000000000000000000000000000000000000")
		}
		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/check.bin"},
			Options: option.TaskOptions{Checksum: algebraic.Some(cs)},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := eng.waitSession(t, added.ID)
		rel := mustDest(t, "check.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		wantPostVerifyState := task.StateError
		if checksumMatches {
			wantPostVerifyState = task.StateFinalizing
		}
		failUpdateTimesWhen(repo, 2, errors.New("transient db busy on verify done"), func(tk *task.Task) bool {
			return tk.State == wantPostVerifyState
		})

		sess.cb.OnCompleted()
		synctest.Wait()
		if !checksumMatches && sess.cancelCalls.Load() != 0 {
			t.Fatalf("VerifyFail DB rollback canceled session prematurely: cancelCalls=%d", sess.cancelCalls.Load())
		}

		if checksumMatches {
			waitTaskState(t, sched, clk, added.ID, task.StateCompleted)
			if got := readFileMust(t, fs, targetDir, rel); !bytes.Equal(got, payload) {
				t.Fatalf("final payload mismatch: got %q", got)
			}
			return
		}
		got := waitTaskState(t, sched, clk, added.ID, task.StateError)
		if got.ErrorKind != task.ErrorChecksumMismatch {
			t.Fatalf("VerifyFail ErrorKind = %v, want ErrorChecksumMismatch", got.ErrorKind)
		}
		synctest.Wait()
		if sess.cancelCalls.Load() != 1 {
			t.Fatalf("VerifyFail cancelCalls = %d, want 1", sess.cancelCalls.Load())
		}
	})
}

func testRegression15PauseSupersedesPersistRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("supersede-retry-payload")
		rel := mustDest(t, "super.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/super.bin"}})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := eng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		var failUpdate atomic.Bool
		failUpdate.Store(true)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && failUpdate.Load() {
				return errors.New("transient busy on completed")
			}
			return nil
		})

		sess.cb.OnCompleted()
		synctest.Wait()

		failUpdate.Store(false)
		if err := sched.Pause(ctx, added.ID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		for range 5 {
			_ = clk.Sleep(ctx, 50*time.Millisecond)
			synctest.Wait()
		}
		got, err := sched.GetTask(ctx, added.ID)
		if err != nil || got.State != task.StatePaused {
			t.Fatalf("state after Pause superseding persistRetry = (%v, %v), want Paused", got, err)
		}
		if sess.pauseCalls.Load() != 1 {
			t.Fatalf("pauseCalls = %d, want 1", sess.pauseCalls.Load())
		}
	})
}

func TestRegression_CompletedAndSeedingFinishedPersistRetry(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("HTTPCompletedToVerifying", func(t *testing.T) {
		runRegression17HTTPCompleted(t, true, false)
	})
	t.Run("HTTPCompletedToFinalizingFromActive", func(t *testing.T) {
		runRegression17HTTPCompleted(t, false, false)
	})
	t.Run("HTTPCompletedDirectlyFromResolving", func(t *testing.T) {
		runRegression17HTTPCompleted(t, false, true)
	})
	t.Run("BTCompletedAndSeedingFinished", testRegression17BTCompletedAndSeedingFinished)
	t.Run("BTSeedingFinishedViaStateHintAndOnFinalizedErrorRetry", testRegression17SeedingHintAndOnFinalizedRetry)
	t.Run("SessionErrorPersistRetry", testRegression17SessionErrorRetry)
}

func runRegression17HTTPCompleted(t *testing.T, withChecksum, fromResolving bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("completed-persist-retry-payload-xyz")
		rel := mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)

		var opts option.TaskOptions
		if withChecksum {
			opts.Checksum = algebraic.Some(sha256Checksum(t, payload))
		}
		if fromResolving {
			opts.Out = algebraic.Some("done.bin")
		}
		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/done.bin"},
			Options: opts,
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := eng.waitSession(t, added.ID)
		if !fromResolving {
			resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		}

		var failsLeft atomic.Int32
		failsLeft.Store(2)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && failsLeft.Add(-1) >= 0 {
				return errors.New("transient db busy on completed")
			}
			return nil
		})

		sess.cb.OnCompleted()
		synctest.Wait()
		if !fromResolving {
			mid, _ := sched.GetTask(ctx, added.ID)
			if mid.State != task.StateActive {
				t.Fatalf("mid state = %s, want active before retry tick", mid.State)
			}
		}

		waitTaskState(t, sched, clk, added.ID, task.StateCompleted)
		if !fromResolving {
			if got := readFileMust(t, fs, targetDir, rel); !bytes.Equal(got, payload) {
				t.Fatalf("final payload mismatch: got %q", got)
			}
		}
	})
}

func testRegression17BTCompletedAndSeedingFinished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		btEng := newTLATrackedEngine(task.ProtocolBitTorrent)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("bt-seeding-persist-retry-payload")
		rel := mustDest(t, "iso.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := btEng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		var dlFails atomic.Int32
		dlFails.Store(2)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && dlFails.Add(-1) >= 0 {
				return errors.New("transient db busy on bt download completed")
			}
			return nil
		})
		sess.cb.OnCompleted()
		waitTaskState(t, sched, clk, added.ID, task.StateSeeding)
		if sess.finalizedCalls.Load() != 1 {
			t.Fatalf("OnFinalized calls = %d, want 1", sess.finalizedCalls.Load())
		}

		var seedFails atomic.Int32
		seedFails.Store(2)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && seedFails.Add(-1) >= 0 {
				return errors.New("transient db busy on seeding finished")
			}
			return nil
		})
		sess.cb.OnCompleted()
		synctest.Wait()
		if sess.cancelCalls.Load() != 0 {
			t.Fatalf("SeedingFinished DB failure canceled session early: cancelCalls=%d", sess.cancelCalls.Load())
		}

		waitTaskState(t, sched, clk, added.ID, task.StateCompleted)
		synctest.Wait()
		if sess.cancelCalls.Load() != 1 {
			t.Fatalf("SeedingFinished cancelCalls = %d, want 1", sess.cancelCalls.Load())
		}
	})
}

func testRegression17SeedingHintAndOnFinalizedRetry(t *testing.T) {
	t.Run("StateHintSeedingFinishedRetry", testRegression17StateHintSeedingRetry)
	t.Run("NotifySessionFinalizedErrorRetry", testRegression17NotifyFinalizedErrorRetry)
}

func testRegression17StateHintSeedingRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		btEng := newTLATrackedEngine(task.ProtocolBitTorrent)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("bt-state-hint-seeding-finished")
		rel := mustDest(t, "hint.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)

		added := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:3333333333333333333333333333333333333333"},
		})
		sess := btEng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		sess.cb.OnCompleted()
		waitTaskState(t, sched, clk, added.ID, task.StateSeeding)

		var fails atomic.Int32
		fails.Store(2)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && fails.Add(-1) >= 0 {
				return errors.New("transient busy on state hint seeding finished")
			}
			return nil
		})
		sess.cb.OnStateHint(task.StateCompleted)
		waitTaskState(t, sched, clk, added.ID, task.StateCompleted)
	})
}

func testRegression17NotifyFinalizedErrorRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 2, 1, 45, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		btEng := newTLATrackedEngine(task.ProtocolBitTorrent)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("bt-on-finalized-error-retry")
		rel := mustDest(t, "finerr.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)

		added := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:4444444444444444444444444444444444444444"},
		})
		sess := btEng.waitSession(t, added.ID)
		sess.onFinalizedErr = errors.New("bt storage closed")
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		failUpdateTimesWhen(repo, 2, errors.New("transient busy on notifySessionFinalized fatal error"), func(tk *task.Task) bool {
			return tk.State == task.StateError
		})

		sess.cb.OnCompleted()
		waitTaskState(t, sched, clk, added.ID, task.StateError)
		synctest.Wait()
		if sess.cancelCalls.Load() != 1 {
			t.Fatalf("notifySessionFinalized error retry cancelCalls = %d, want 1", sess.cancelCalls.Load())
		}
	})
}

func testRegression17SessionErrorRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/err.bin"}})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := eng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, mustDest(t, "err.bin", pathalg.LocalPathFlavorPOSIX), 1024)

		var errFails atomic.Int32
		errFails.Store(2)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && errFails.Add(-1) >= 0 {
				return errors.New("transient db busy on session error")
			}
			return nil
		})

		sess.cb.OnError(task.ErrorRemoteFatal, ports.ErrFatalRemote)
		synctest.Wait()
		if sess.cancelCalls.Load() != 0 {
			t.Fatalf("SessionError DB failure canceled session early: cancelCalls=%d", sess.cancelCalls.Load())
		}

		got := waitTaskState(t, sched, clk, added.ID, task.StateError)
		if got.ErrorKind != task.ErrorRemoteFatal {
			t.Fatalf("ErrorKind = %v, want ErrorRemoteFatal", got.ErrorKind)
		}
		synctest.Wait()
		if sess.cancelCalls.Load() != 1 {
			t.Fatalf("SessionError cancelCalls = %d, want 1", sess.cancelCalls.Load())
		}
	})
}

func TestRegression_Step6FinalizePersistRetryDeferredControlsAndShutdownDrain(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("FinalizeOkRetryPreservesPartAndDefersPause", testRegression12FinalizeOkDeferredPause)
	t.Run("FinalizeFailRetryDefersRemoveAndStopsSessionAfterCommit", testRegression12FinalizeFailDeferredRemove)
	t.Run("ShutdownWaitsForStep6PersistRetryOnControlLane", testRegression12ShutdownDrainStep6Retry)
	t.Run("ShutdownTimeoutDuringPersistentStep6DBFailureRecoversOnBootstrap", testRegression12ShutdownTimeoutRecoversOnBootstrap)
}

func installStep6GateHook(repo *sim.SimTaskRepo, block *atomic.Bool) <-chan struct{} {
	var committed atomic.Bool
	hitCh := make(chan struct{}, 1)
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateFinalizingPhase {
			committed.Store(true)
			return nil
		}
		if committed.Load() && op == sim.RepoOpUpdateTask && block.Load() {
			select {
			case hitCh <- struct{}{}:
			default:
			}
			return errors.New("transient sqlite busy at step 6")
		}
		return nil
	})
	return hitCh
}

func testRegression12FinalizeOkDeferredPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		btEng := newTLATrackedEngine(task.ProtocolBitTorrent)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("step6-ok-retry-cross-volume-bt-payload")
		rel := mustDest(t, "movie.mkv", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		added := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"magnet:?xt=urn:btih:1111111111111111111111111111111111111111"},
			Options: option.TaskOptions{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := btEng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		var blockStep6 atomic.Bool
		blockStep6.Store(true)
		step6FailedCh := installStep6GateHook(repo, &blockStep6)

		sess.cb.OnCompleted()
		<-step6FailedCh
		synctest.Wait()

		mid, err := sched.GetTask(ctx, added.ID)
		if err != nil || mid.State != task.StateFinalizing {
			t.Fatalf("mid state = (%v, %v), want Finalizing", mid, err)
		}
		assertFileExists(t, fs, tempDir, partRel, true)

		pauseDone, closePause := startAsyncControl(t, ctx, func(pctx context.Context) error {
			return sched.Pause(pctx, added.ID, false)
		})
		defer closePause()
		assertChannelPending(t, pauseDone, "Pause during Step6Retry")

		blockStep6.Store(false)
		if pErr := <-pauseDone; pErr != nil {
			t.Fatalf("deferred Pause failed: %v", pErr)
		}
		got := waitTaskState(t, sched, clk, added.ID, task.StatePaused)
		if got.CompletedAt.IsNone() {
			t.Fatal("expected CompletedAt to be set after Step 6 commit + deferred Pause")
		}
		assertFileExists(t, fs, tempDir, partRel, false)
		if gotBytes := readFileMust(t, fs, targetDir, rel); !bytes.Equal(gotBytes, payload) {
			t.Fatalf("target payload mismatch: got %q", gotBytes)
		}
	})
}

func installFinalizeFailGateHook(repo *sim.SimTaskRepo, block *atomic.Bool) <-chan struct{} {
	var enteringFin atomic.Int32
	hitCh := make(chan struct{}, 1)
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateTask && enteringFin.Add(1) >= 2 && block.Load() {
			select {
			case hitCh <- struct{}{}:
			default:
			}
			return errors.New("transient sqlite busy at finalize fail")
		}
		return nil
	})
	return hitCh
}

func testRegression12FinalizeFailDeferredRemove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		btEng := newTLATrackedEngine(task.ProtocolBitTorrent)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		rel := mustDest(t, "missing.bin", pathalg.LocalPathFlavorPOSIX)
		added := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:2222222222222222222222222222222222222222"},
		})
		sess := btEng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, 128)

		var blockFailCommit atomic.Bool
		blockFailCommit.Store(true)
		failCommitHit := installFinalizeFailGateHook(repo, &blockFailCommit)

		sess.cb.OnCompleted()
		<-failCommitHit
		synctest.Wait()

		if sess.cancelCalls.Load() != 0 {
			t.Fatalf("FinalizeFail stopped BT session before DB commit: cancelCalls=%d", sess.cancelCalls.Load())
		}

		removeDone, closeRemove := startAsyncControl(t, ctx, func(rctx context.Context) error {
			_, rErr := sched.Remove(rctx, added.ID, scheduler.RemoveOptions{Force: true})
			return rErr
		})
		defer closeRemove()
		assertChannelPending(t, removeDone, "Remove during FinalizeFail retry")

		blockFailCommit.Store(false)
		if rErr := <-removeDone; rErr != nil {
			t.Fatalf("deferred Remove failed: %v", rErr)
		}
		waitTaskState(t, sched, clk, added.ID, task.StateRemoved)
		synctest.Wait()
		if sess.cancelCalls.Load() != 1 {
			t.Fatalf("FinalizeFail cancelCalls = %d, want 1", sess.cancelCalls.Load())
		}
	})
}

func installStep6CountedFaultHook(repo *sim.SimTaskRepo, failCount int32) (*atomic.Int32, <-chan struct{}) {
	var committed atomic.Bool
	var attempts atomic.Int32
	firstFail := make(chan struct{}, 1)
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateFinalizingPhase {
			committed.Store(true)
			return nil
		}
		if !committed.Load() || op != sim.RepoOpUpdateTask {
			return nil
		}
		n := attempts.Add(1)
		if n == 1 {
			select {
			case firstFail <- struct{}{}:
			default:
			}
		}
		if n <= failCount {
			return errors.New("transient sqlite busy across shutdown")
		}
		return nil
	})
	return &attempts, firstFail
}

func testRegression12ShutdownDrainStep6Retry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)

		payload := []byte("shutdown-drain-step6-retry-payload")
		rel := mustDest(t, "drain.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		added := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/drain.bin"},
			Options: option.TaskOptions{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		step6Attempts, firstStep6Fail := installStep6CountedFaultHook(repo, 3)

		sess.cb.OnCompleted()
		<-firstStep6Fail
		synctest.Wait()

		if err := sched.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if step6Attempts.Load() < 4 {
			t.Fatalf("expected Shutdown to retry Step 6 until commit (>=4 attempts), got %d", step6Attempts.Load())
		}
		stored, err := repo.GetTask(ctx, added.ID)
		if err != nil {
			t.Fatalf("GetTask after shutdown: %v", err)
		}
		if stored.State != task.StateCompleted || stored.FinalizingPhase != task.FinalizingPhaseNone {
			t.Fatalf("stored = (%s, %s), want (completed, none)", stored.State, stored.FinalizingPhase)
		}
		assertFileExists(t, fs, tempDir, partRel, false)
		if got := readFileMust(t, fs, targetDir, rel); !bytes.Equal(got, payload) {
			t.Fatalf("target payload mismatch: got %q", got)
		}
	})
}

func testRegression12ShutdownTimeoutRecoversOnBootstrap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		payload := []byte("persistent-step6-db-failure-shutdown-timeout")
		rel := mustDest(t, "timeout.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		eng1 := newTLATrackedEngine(task.ProtocolHTTP)
		sched1, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(20261217),
			Engines:               []ports.ProtocolEngine{eng1},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: time.Millisecond,
			DuplicatePolicy:       scheduler.DuplicateAllow,
			GlobalOptions: globalOptsWith(func(g *option.GlobalOptions) {
				g.MaxConcurrentDownloads = 1
			}),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		added := mustAddURI(t, ctx, sched1, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/timeout.bin"},
			Options: option.TaskOptions{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng1.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		var blockStep6 atomic.Bool
		blockStep6.Store(true)
		step6FailedCh := installStep6GateHook(repo, &blockStep6)

		sess.cb.OnCompleted()
		<-step6FailedCh
		synctest.Wait()

		start := clk.Now()
		shutCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		err = sched1.Shutdown(shutCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := clk.Since(start); elapsed < 250*time.Millisecond {
			t.Fatalf("Shutdown returned prematurely after %v (want >=250ms)", elapsed)
		}
		stored, err := repo.GetTask(ctx, added.ID)
		if err != nil {
			t.Fatalf("GetTask after timeout shutdown: %v", err)
		}
		if stored.State != task.StateFinalizing || stored.FinalizingPhase != task.FinalizingPhaseCommitted {
			t.Fatalf("stored = (%s, %s), want (finalizing, committed)", stored.State, stored.FinalizingPhase)
		}
		assertFileExists(t, fs, tempDir, partRel, true)

		repo.SetFaultHook(nil)
		sched2 := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched2.Shutdown(ctx) }()
		if err := sched2.Bootstrap(ctx); err != nil {
			t.Fatalf("sched2.Bootstrap: %v", err)
		}
		waitTaskState(t, sched2, clk, added.ID, task.StateCompleted)
		assertFileExists(t, fs, tempDir, partRel, false)
		if got := readFileMust(t, fs, targetDir, rel); !bytes.Equal(got, payload) {
			t.Fatalf("recovered payload mismatch: got %q", got)
		}
	})
}

func TestRegression_Step0ConcurrentTargetSlotReservationAndCrashReRename(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("ConcurrentStep0NoTOCTOUOverwritePOSIX", testRegression13ConcurrentStep0POSIX)
	t.Run("ConcurrentStep0CaseInsensitiveWindows", testRegression13ConcurrentStep0Windows)
	t.Run("BootstrapReservesCopyingSlotsBeforePhaseNone", testRegression13BootstrapSlotReservation)
	t.Run("CrashAfterStep0RenameOrigDestVanished", testRegression13OrigDestVanished)
	t.Run("CrashAfterStep0RenameSlotOccupiedReRenames", testRegression13SlotOccupiedReRename)
}

func testRegression13ConcurrentStep0POSIX(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tmp1 := mustDir(t, "/ssd/t1", pathalg.LocalPathFlavorPOSIX)
		tmp2 := mustDir(t, "/ssd/t2", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tmp1, "ssd")
		fs.SetVolume(tmp2, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tmp1, 0o755)
		_ = fs.EnsureRoot(tmp2, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		rel := mustDest(t, "movie.mkv", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		payload1 := []byte("task-1-exclusive-movie-bytes")
		payload2 := []byte("task-2-exclusive-movie-bytes")
		writeDurableFile(t, fs, tmp1, partRel, payload1)
		writeDurableFile(t, fs, tmp2, partRel, payload2)

		t1Step0Committed := make(chan struct{})
		releaseT1Copy := make(chan struct{})
		var gateOnce atomic.Bool
		fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
			if op == sim.FSOpOpenWriteNew && dir.Equal(targetDir) && gateOnce.CompareAndSwap(false, true) {
				close(t1Step0Committed)
				<-releaseT1Copy
			}
			return nil
		})

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		autoRenameOpts := func(td pathalg.LocalDir) option.TaskOptions {
			return option.TaskOptions{
				TempDir:          algebraic.Some(td.Raw()),
				AllowOverwrite:   algebraic.Some(false),
				AutoFileRenaming: algebraic.Some(true),
			}
		}
		tk1, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/1/movie.mkv"},
			Options: autoRenameOpts(tmp1),
		})
		if err != nil {
			t.Fatalf("AddURI tk1: %v", err)
		}
		tk2, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/2/movie.mkv"},
			Options: autoRenameOpts(tmp2),
		})
		if err != nil {
			t.Fatalf("AddURI tk2: %v", err)
		}

		s1 := eng.waitSession(t, tk1.ID)
		s2 := eng.waitSession(t, tk2.ID)
		resolveSingleFileMeta(t, s1, rel, int64(len(payload1)))
		resolveSingleFileMeta(t, s2, rel, int64(len(payload2)))

		s1.cb.OnCompleted()
		<-t1Step0Committed

		s2.cb.OnCompleted()
		got2 := waitTaskState(t, sched, clk, tk2.ID, task.StateCompleted)

		close(releaseT1Copy)
		got1 := waitTaskState(t, sched, clk, tk1.ID, task.StateCompleted)

		altRel := mustDest(t, "movie (1).mkv", pathalg.LocalPathFlavorPOSIX)
		if !got1.Files[0].RelPath.Equal(rel) || !got2.Files[0].RelPath.Equal(altRel) {
			t.Fatalf("resolved paths = (%s, %s), want (%s, %s)", got1.Files[0].RelPath, got2.Files[0].RelPath, rel, altRel)
		}
		if b1 := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b1, payload1) {
			t.Fatalf("movie.mkv overwritten: got %q, want %q", b1, payload1)
		}
		if b2 := readFileMust(t, fs, targetDir, altRel); !bytes.Equal(b2, payload2) {
			t.Fatalf("movie (1).mkv mismatch: got %q, want %q", b2, payload2)
		}
	})
}

func testRegression13ConcurrentStep0Windows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 4, 0, 30, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorWindows, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tmp1 := mustDir(t, `C:\tmp1`, pathalg.LocalPathFlavorWindows)
		tmp2 := mustDir(t, `C:\tmp2`, pathalg.LocalPathFlavorWindows)
		targetDir := mustDir(t, `D:\out`, pathalg.LocalPathFlavorWindows)
		fs.SetVolume(tmp1, "c")
		fs.SetVolume(tmp2, "c")
		fs.SetVolume(targetDir, "d")
		_ = fs.EnsureRoot(tmp1, 0o755)
		_ = fs.EnsureRoot(tmp2, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		rel1 := mustDest(t, "Report.PDF", pathalg.LocalPathFlavorWindows)
		rel2 := mustDest(t, "report.pdf", pathalg.LocalPathFlavorWindows)
		part1, _ := rel1.WithSuffix(".part")
		part2, _ := rel2.WithSuffix(".part")
		p1 := []byte("win-payload-1")
		p2 := []byte("win-payload-2")
		writeDurableFile(t, fs, tmp1, part1, p1)
		writeDurableFile(t, fs, tmp2, part2, p2)

		fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
		if err != nil {
			t.Fatalf("NewFinalizer: %v", err)
		}
		tk1 := makeFinalizerTask(t, 9301, algebraic.Some(tmp1), targetDir, task.TaskFile{
			Index: 0, RelPath: rel1, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk2 := makeFinalizerTask(t, 9302, algebraic.Some(tmp2), targetDir, task.TaskFile{
			Index: 0, RelPath: rel2, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		seedRepoTask(t, ctx, repo, tk1)
		seedRepoTask(t, ctx, repo, tk2)

		fin.ReserveTaskSlots(tk1)
		defer fin.ReleaseTaskSlots(tk1.ID)

		opts := defaultEffectiveOpts(t)
		opts.AllowOverwrite = false
		opts.AutoFileRenaming = true
		res2, err := fin.Finalize(ctx, tk2, opts)
		if err != nil {
			t.Fatalf("Finalize tk2: %v", err)
		}
		wantAlt := mustDest(t, "report (1).pdf", pathalg.LocalPathFlavorWindows)
		if !res2.FinalFiles[0].RelPath.Equal(wantAlt) {
			t.Fatalf("Windows case-insensitive conflict resolved to %s, want %s", res2.FinalFiles[0].RelPath, wantAlt)
		}
	})
}

func testRegression13BootstrapSlotReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tmp1 := mustDir(t, "/ssd/b1", pathalg.LocalPathFlavorPOSIX)
		tmp2 := mustDir(t, "/ssd/b2", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tmp1, "ssd")
		fs.SetVolume(tmp2, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tmp1, 0o755)
		_ = fs.EnsureRoot(tmp2, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		rel := mustDest(t, "shared.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		p1 := []byte("copying-owner-payload")
		p2 := []byte("phase-none-contender-payload")
		writeDurableFile(t, fs, tmp1, partRel, p1)
		writeDurableFile(t, fs, tmp2, partRel, p2)

		tk2 := makeFinalizerTask(t, 9401, algebraic.Some(tmp2), targetDir, task.TaskFile{
			Index: 0, RelPath: rel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.QueueOrder = 1
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		tk2.Options.AllowOverwrite = algebraic.Some(false)
		tk2.Options.AutoFileRenaming = algebraic.Some(true)

		tk1 := makeFinalizerTask(t, 9402, algebraic.Some(tmp1), targetDir, task.TaskFile{
			Index: 0, RelPath: rel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk1.QueueOrder = 2
		tk1.FinalizingPhase = task.FinalizingPhaseCopying
		tk1.Options.AllowOverwrite = algebraic.Some(false)
		tk1.Options.AutoFileRenaming = algebraic.Some(true)

		seedRepoTask(t, ctx, repo, tk2)
		seedRepoTask(t, ctx, repo, tk1)

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got1 := waitTaskState(t, sched, clk, tk1.ID, task.StateCompleted)
		got2 := waitTaskState(t, sched, clk, tk2.ID, task.StateCompleted)

		altRel := mustDest(t, "shared (1).bin", pathalg.LocalPathFlavorPOSIX)
		if !got1.Files[0].RelPath.Equal(rel) || !got2.Files[0].RelPath.Equal(altRel) {
			t.Fatalf("bootstrap resolved paths = (%s, %s), want (%s, %s)", got1.Files[0].RelPath, got2.Files[0].RelPath, rel, altRel)
		}
		if b1 := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b1, p1) {
			t.Fatalf("shared.bin mismatch: got %q, want %q", b1, p1)
		}
		if b2 := readFileMust(t, fs, targetDir, altRel); !bytes.Equal(b2, p2) {
			t.Fatalf("shared (1).bin mismatch: got %q, want %q", b2, p2)
		}
	})
}

func testRegression13OrigDestVanished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		origRel := mustDest(t, "alpha.bin", pathalg.LocalPathFlavorPOSIX)
		altRel := mustDest(t, "alpha (1).bin", pathalg.LocalPathFlavorPOSIX)
		altPart, _ := altRel.WithSuffix(".part")
		payload := []byte("already-renamed-intact-payload")
		writeDurableFile(t, fs, tempDir, altPart, payload)

		tk := makeFinalizerTask(t, 9501, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 0, RelPath: origRel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		tk.Options.AllowOverwrite = algebraic.Some(false)
		tk.Options.AutoFileRenaming = algebraic.Some(true)
		seedRepoTask(t, ctx, repo, tk)

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched, clk, tk.ID, task.StateCompleted)
		if !got.Files[0].RelPath.Equal(altRel) {
			t.Fatalf("resolved path = %s, want %s", got.Files[0].RelPath, altRel)
		}
		if b := readFileMust(t, fs, targetDir, altRel); !bytes.Equal(b, payload) {
			t.Fatalf("alpha (1).bin mismatch: got %q", b)
		}
		assertFileExists(t, fs, tempDir, altPart, false)
	})
}

func testRegression13SlotOccupiedReRename(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		origRel := mustDest(t, "beta.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "beta (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "beta (2).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")

		peer0 := []byte("peer-0-bytes")
		peer1 := []byte("peer-1-bytes")
		payload := []byte("re-renamed-task-payload")
		writeDurableFile(t, fs, targetDir, origRel, peer0)
		writeDurableFile(t, fs, targetDir, alt1Rel, peer1)
		writeDurableFile(t, fs, tempDir, alt1Part, payload)

		tk := makeFinalizerTask(t, 9502, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 0, RelPath: origRel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		tk.Options.AllowOverwrite = algebraic.Some(false)
		tk.Options.AutoFileRenaming = algebraic.Some(true)
		seedRepoTask(t, ctx, repo, tk)

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched, clk, tk.ID, task.StateCompleted)
		if !got.Files[0].RelPath.Equal(alt2Rel) {
			t.Fatalf("resolved path = %s, want %s", got.Files[0].RelPath, alt2Rel)
		}
		if b0 := readFileMust(t, fs, targetDir, origRel); !bytes.Equal(b0, peer0) {
			t.Fatalf("peer0 overwritten: got %q", b0)
		}
		if b1 := readFileMust(t, fs, targetDir, alt1Rel); !bytes.Equal(b1, peer1) {
			t.Fatalf("peer1 overwritten: got %q", b1)
		}
		if b2 := readFileMust(t, fs, targetDir, alt2Rel); !bytes.Equal(b2, payload) {
			t.Fatalf("beta (2).bin mismatch: got %q", b2)
		}
		assertFileExists(t, fs, tempDir, alt1Part, false)
		assertFileExists(t, fs, tempDir, alt2Part, false)
	})
}

func TestRegression_Step7CleanupRetryAndBootstrapOrphanPartsAllStates(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("Step7TransientFSFailureRetriesAndCleansPart", testRegression14Step7CleanupRetry)
	t.Run("Step7PendingCleanupProtectsNewActiveDownloadInSharedTempDir", testRegression14Step7RetryProtectsSharedTempDir)
	t.Run("BootstrapOrphanPartsAllStatesAndSharedTempDirProtection", testRegression14BootstrapOrphanParts)
}

func testRegression14Step7CleanupRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		payload := []byte("step7-cleanup-retry-payload")
		rel := mustDest(t, "item.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		var removeFails atomic.Int32
		removeFails.Store(2)
		fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
			if op == sim.FSOpRemove && dir.Equal(tempDir) && dest.Equal(partRel) && removeFails.Add(-1) >= 0 {
				return errors.New("transient EBUSY removing .part")
			}
			return nil
		})

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/item.bin"},
			Options: option.TaskOptions{TempDir: algebraic.Some(tempDir.Raw())},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := eng.waitSession(t, added.ID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		sess.cb.OnCompleted()

		waitTaskState(t, sched, clk, added.ID, task.StateCompleted)
		if b := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b, payload) {
			t.Fatalf("target payload mismatch: got %q", b)
		}

		for range 20 {
			_ = clk.Sleep(ctx, 50*time.Millisecond)
			synctest.Wait()
		}
		assertFileExists(t, fs, tempDir, partRel, false)
	})
}

func testRegression14Step7RetryProtectsSharedTempDir(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 12, 5, 0, 30, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/shared/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		rel := mustDest(t, "shared.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		payload1 := []byte("task-1-completed-payload")
		payload2 := []byte("task-2-active-in-progress-part")
		writeDurableFile(t, fs, tempDir, partRel, payload1)

		var failOnce atomic.Bool
		failOnce.Store(true)
		fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
			if op == sim.FSOpRemove && dir.Equal(tempDir) && dest.Equal(partRel) && failOnce.Swap(false) {
				return errors.New("transient EBUSY removing shared.bin.part")
			}
			return nil
		})

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		t1 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/1/shared.bin"},
			Options: option.TaskOptions{TempDir: algebraic.Some(tempDir.Raw())},
		})
		s1 := eng.waitSession(t, t1.ID)
		resolveSingleFileMeta(t, s1, rel, int64(len(payload1)))
		s1.cb.OnCompleted()
		waitTaskState(t, sched, clk, t1.ID, task.StateCompleted)
		assertFileExists(t, fs, tempDir, partRel, true)

		t2 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/2/shared.bin"},
			Options: option.TaskOptions{TempDir: algebraic.Some(tempDir.Raw())},
		})
		s2 := eng.waitSession(t, t2.ID)
		resolveSingleFileMeta(t, s2, rel, int64(len(payload2)))
		writeDurableFile(t, fs, tempDir, partRel, payload2)

		for range 10 {
			_ = clk.Sleep(ctx, 50*time.Millisecond)
			synctest.Wait()
		}
		assertFileExists(t, fs, tempDir, partRel, true)
		if got := readFileMust(t, fs, tempDir, partRel); !bytes.Equal(got, payload2) {
			t.Fatalf("active task 2 .part overwritten/corrupted: got %q, want %q", got, payload2)
		}

		s2.cb.OnCompleted()
		got2 := waitTaskState(t, sched, clk, t2.ID, task.StateCompleted)
		altRel := mustDest(t, "shared (1).bin", pathalg.LocalPathFlavorPOSIX)
		if !got2.Files[0].RelPath.Equal(altRel) {
			t.Fatalf("task 2 resolved path = %s, want %s", got2.Files[0].RelPath, altRel)
		}
		if got := readFileMust(t, fs, targetDir, altRel); !bytes.Equal(got, payload2) {
			t.Fatalf("task 2 target payload mismatch: got %q, want %q", got, payload2)
		}
		assertFileExists(t, fs, tempDir, partRel, false)
	})
}

type orphanSeedSpec struct {
	id          task.TaskID
	proto       task.Protocol
	state       task.TaskStateKind
	phase       task.FinalizingPhase
	completedAt bool
	fileName    string
	partOnDisk  string
	expectGone  bool
}

func bootstrapOrphanSeedSpecs() []orphanSeedSpec {
	return []orphanSeedSpec{
		{id: 9601, proto: task.ProtocolHTTP, state: task.StateCompleted, completedAt: true, fileName: "c.bin", partOnDisk: "c.bin.part", expectGone: true},
		{id: 9602, proto: task.ProtocolBitTorrent, state: task.StateSeeding, completedAt: true, fileName: "s.bin", partOnDisk: "s.bin.part", expectGone: true},
		{id: 9603, proto: task.ProtocolBitTorrent, state: task.StatePending, completedAt: true, fileName: "p_done.bin", partOnDisk: "p_done.bin.part", expectGone: true},
		{id: 9604, proto: task.ProtocolBitTorrent, state: task.StatePaused, completedAt: true, fileName: "pa_done.bin", partOnDisk: "pa_done.bin.part", expectGone: true},
		{id: 9605, proto: task.ProtocolHTTP, state: task.StateRemoved, completedAt: true, fileName: "r_done.bin", partOnDisk: "r_done.bin.part", expectGone: true},
		{id: 9616, proto: task.ProtocolBitTorrent, state: task.StateError, completedAt: true, fileName: "e_done.bin", partOnDisk: "e_done.bin.part", expectGone: true},

		{id: 9606, proto: task.ProtocolHTTP, state: task.StatePaused, completedAt: false, fileName: "pa_wip.bin", partOnDisk: "pa_wip.bin.part", expectGone: false},
		{id: 9607, proto: task.ProtocolHTTP, state: task.StatePending, completedAt: false, fileName: "p_wip.bin", partOnDisk: "p_wip.bin.part", expectGone: false},
		{id: 9608, proto: task.ProtocolHTTP, state: task.StateError, completedAt: false, fileName: "e_wip.bin", partOnDisk: "e_wip.bin.part", expectGone: false},
		{id: 9609, proto: task.ProtocolHTTP, state: task.StateRemoved, completedAt: false, fileName: "r_wip.bin", partOnDisk: "r_wip.bin.part", expectGone: false},

		{id: 9610, proto: task.ProtocolHTTP, state: task.StateCompleted, completedAt: true, fileName: "shared_paused.bin", partOnDisk: "shared_paused.bin.part", expectGone: false},
		{id: 9611, proto: task.ProtocolHTTP, state: task.StatePaused, completedAt: false, fileName: "shared_paused.bin", partOnDisk: "shared_paused.bin.part", expectGone: false},
		{id: 9612, proto: task.ProtocolHTTP, state: task.StateCompleted, completedAt: true, fileName: "shared_error.bin", partOnDisk: "shared_error.bin.part", expectGone: false},
		{id: 9613, proto: task.ProtocolHTTP, state: task.StateError, completedAt: false, fileName: "shared_error.bin", partOnDisk: "shared_error.bin.part", expectGone: false},
		{id: 9614, proto: task.ProtocolHTTP, state: task.StateCompleted, completedAt: true, fileName: "ren (1).bin", partOnDisk: "ren (1).bin.part", expectGone: false},
		{
			id: 9615, proto: task.ProtocolHTTP, state: task.StateFinalizing,
			phase: task.FinalizingPhaseNone, fileName: "ren.bin", partOnDisk: "ren (1).bin.part", expectGone: true,
		},
	}
}

func assertBootstrapOrphanPartsOutcome(
	t *testing.T,
	fs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	specs []orphanSeedSpec,
	got9615 *task.Task,
) {
	t.Helper()
	seenPart := make(map[string]bool)
	for _, sp := range specs {
		if sp.id == 9614 || seenPart[sp.partOnDisk] {
			continue
		}
		seenPart[sp.partOnDisk] = true
		partDest := mustDest(t, sp.partOnDisk, pathalg.LocalPathFlavorPOSIX)
		assertFileExists(t, fs, tempDir, partDest, !sp.expectGone)
	}

	ren1 := mustDest(t, "ren (1).bin", pathalg.LocalPathFlavorPOSIX)
	ren2 := mustDest(t, "ren (2).bin", pathalg.LocalPathFlavorPOSIX)
	ren2Part, _ := ren2.WithSuffix(".part")
	if !got9615.Files[0].RelPath.Equal(ren2) {
		t.Fatalf("task 9615 resolved path = %s, want %s", got9615.Files[0].RelPath, ren2)
	}
	want9614 := []byte("payload-" + task.TaskID(9614).String())
	want9615 := []byte("payload-" + task.TaskID(9615).String())
	if got := readFileMust(t, fs, targetDir, ren1); !bytes.Equal(got, want9614) {
		t.Fatalf("task 9614 ren (1).bin corrupted: got %q, want %q", got, want9614)
	}
	if got := readFileMust(t, fs, targetDir, ren2); !bytes.Equal(got, want9615) {
		t.Fatalf("protected PhaseNone renamed task corrupted: got %q, want %q", got, want9615)
	}
	assertFileExists(t, fs, tempDir, ren2Part, false)
}

func testRegression14BootstrapOrphanParts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		now := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(now)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/shared/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		specs := bootstrapOrphanSeedSpecs()
		cPart := mustDest(t, "c.bin.part", pathalg.LocalPathFlavorPOSIX)
		var failCOnce atomic.Bool
		failCOnce.Store(true)
		fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
			if op == sim.FSOpRemove && dir.Equal(tempDir) && dest.Equal(cPart) && failCOnce.Swap(false) {
				return errors.New("transient bootstrap remove failure")
			}
			return nil
		})
		for _, sp := range specs {
			seedOrphanTaskAndPart(t, ctx, repo, fs, now, tempDir, targetDir, sp)
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(9600),
			Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolHTTP), newTLATrackedEngine(task.ProtocolBitTorrent)},
			DefaultTargetDir:      targetDir,
			DefaultTempDir:        algebraic.Some(tempDir),
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 200 * time.Millisecond,
			DuplicatePolicy:       scheduler.DuplicateAllow,
			GlobalOptions: globalOptsWith(func(g *option.GlobalOptions) {
				g.MaxConcurrentDownloads = 2
			}),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got9615 := waitTaskState(t, sched, clk, task.TaskID(9615), task.StateCompleted)
		for range 10 {
			_ = clk.Sleep(ctx, 50*time.Millisecond)
			synctest.Wait()
		}
		assertBootstrapOrphanPartsOutcome(t, fs, tempDir, targetDir, specs, got9615)
	})
}

func seedOrphanTaskAndPart(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	now time.Time,
	tempDir, targetDir pathalg.LocalDir,
	sp orphanSeedSpec,
) {
	t.Helper()
	rel := mustDest(t, sp.fileName, pathalg.LocalPathFlavorPOSIX)
	partDest := mustDest(t, sp.partOnDisk, pathalg.LocalPathFlavorPOSIX)
	payload := []byte("payload-" + sp.id.String())
	writeDurableFile(t, fs, tempDir, partDest, payload)
	if sp.completedAt {
		writeDurableFile(t, fs, targetDir, rel, slices.Clone(payload))
	}
	var compOpt algebraic.Option[time.Time]
	if sp.completedAt {
		compOpt = algebraic.Some(now)
	}
	uri := "https://example.com/" + sp.fileName
	if sp.proto == task.ProtocolBitTorrent {
		uri = "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	}
	tk := &task.Task{
		ID:              sp.id,
		Protocol:        sp.proto,
		State:           sp.state,
		FinalizingPhase: sp.phase,
		QueueOrder:      int64(sp.id),
		Name:            sp.fileName,
		URIs:            []string{uri},
		TempDir:         algebraic.Some(tempDir),
		TargetDir:       targetDir,
		Files: []task.TaskFile{{
			Index:           0,
			RelPath:         rel,
			Length:          int64(len(payload)),
			CompletedLength: int64(len(payload)),
			Selected:        true,
		}},
		Options: option.TaskOptions{
			TempDir:          algebraic.Some(tempDir.Raw()),
			AllowOverwrite:   algebraic.Some(false),
			AutoFileRenaming: algebraic.Some(true),
		},
		CreatedAt:   now,
		UpdatedAt:   now,
		CompletedAt: compOpt,
	}
	if sp.state == task.StateError {
		tk.ErrorKind = task.ErrorRemoteFatal
		tk.ErrorMessage = "remote error"
	}
	seedRepoTask(t, ctx, repo, tk)
}
