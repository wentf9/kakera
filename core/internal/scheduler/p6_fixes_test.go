package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type finalizedAwareEngine struct {
	mu       sync.Mutex
	sessions map[task.GID]*finalizedAwareSession
	onFinal  func(gid task.GID, files []task.TaskFile) error
}

func newFinalizedAwareEngine(onFinal func(gid task.GID, files []task.TaskFile) error) *finalizedAwareEngine {
	return &finalizedAwareEngine{
		sessions: make(map[task.GID]*finalizedAwareSession),
		onFinal:  onFinal,
	}
}

func (e *finalizedAwareEngine) Protocol() task.Protocol { return task.ProtocolBitTorrent }
func (e *finalizedAwareEngine) CanHandle(uri string) bool {
	return len(uri) > len("magnet:") && uri[:len("magnet:")] == "magnet:"
}

func (e *finalizedAwareEngine) Start(
	_ context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	sess := &finalizedAwareSession{
		gid:     t.GID,
		cb:      cb,
		onFinal: e.onFinal,
	}
	e.mu.Lock()
	e.sessions[t.GID] = sess
	e.mu.Unlock()
	return sess, nil
}

func (e *finalizedAwareEngine) waitSession(t *testing.T, gid task.GID) *finalizedAwareSession {
	t.Helper()
	synctest.Wait()
	e.mu.Lock()
	sess := e.sessions[gid]
	e.mu.Unlock()
	if sess == nil {
		t.Fatalf("expected finalizedAwareSession for gid %s", gid)
	}
	return sess
}

type finalizedAwareSession struct {
	gid     task.GID
	cb      ports.SessionCallbacks
	onFinal func(gid task.GID, files []task.TaskFile) error

	mu            sync.Mutex
	finalizedCnt  int
	finalizedList []task.TaskFile
	canceledCnt   int
}

var _ ports.FinalizedAwareSession = (*finalizedAwareSession)(nil)

func (s *finalizedAwareSession) Pause(_ context.Context) error { return nil }
func (s *finalizedAwareSession) Cancel(_ context.Context) error {
	s.mu.Lock()
	s.canceledCnt++
	s.mu.Unlock()
	return nil
}
func (s *finalizedAwareSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *finalizedAwareSession) Snapshot() task.TaskProgress               { return task.TaskProgress{} }
func (s *finalizedAwareSession) Peers() []ports.PeerInfo                   { return nil }

func (s *finalizedAwareSession) OnFinalized(finalFiles []task.TaskFile) error {
	s.mu.Lock()
	s.finalizedCnt++
	s.finalizedList = slices.Clone(finalFiles)
	fn := s.onFinal
	s.mu.Unlock()
	if fn != nil {
		return fn(s.gid, finalFiles)
	}
	return nil
}

func TestScheduler_FinalizedAwareSessionReceivesRenamedFilesAfterRepoCommit(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)

		preExisting := []byte("do-not-seed-preexisting-file")
		downloaded := []byte("fresh-bt-payload-after-auto-rename")
		origRel := mustDest(t, "movie.mkv", pathalg.LocalPathFlavorPOSIX)
		renamedRel := mustDest(t, "movie (1).mkv", pathalg.LocalPathFlavorPOSIX)
		origPart, _ := origRel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, origRel, preExisting)
		writeDurableFile(t, fs, targetDir, origPart, downloaded)

		var (
			mu             sync.Mutex
			repoStateAtCB  task.TaskStateKind
			repoFilesAtCB  []task.TaskFile
			finalFilesAtCB []task.TaskFile
		)
		btEng := newFinalizedAwareEngine(func(gid task.GID, files []task.TaskFile) error {
			stored, err := repo.GetTaskByGID(ctx, gid)
			if err != nil {
				return err
			}
			mu.Lock()
			repoStateAtCB = stored.State
			repoFilesAtCB = slices.Clone(stored.Files)
			finalFilesAtCB = slices.Clone(files)
			mu.Unlock()
			return nil
		})

		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := btEng.waitSession(t, added.GID)
		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:        "movie.mkv",
			TotalLength: int64(len(downloaded)),
			Files: []task.TaskFile{{
				Index: 1, RelPath: origRel, Length: int64(len(downloaded)), Selected: true,
			}},
		}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		sess.cb.OnCompleted()

		got := waitTaskState(t, sched, clk, added.GID, task.StateSeeding)
		synctest.Wait()

		mu.Lock()
		gotRepoState := repoStateAtCB
		gotRepoFiles := repoFilesAtCB
		gotFinalFiles := finalFilesAtCB
		mu.Unlock()

		if gotRepoState != task.StateSeeding {
			t.Fatalf("TaskRepo state during OnFinalized = %s, want seeding (must commit before OnFinalized)", gotRepoState)
		}
		if len(gotFinalFiles) != 1 || !gotFinalFiles[0].RelPath.Equal(renamedRel) {
			t.Fatalf("OnFinalized files = %+v, want renamed %s", gotFinalFiles, renamedRel)
		}
		if len(gotRepoFiles) != 1 || !gotRepoFiles[0].RelPath.Equal(renamedRel) || !got.Files[0].RelPath.Equal(renamedRel) {
			t.Fatalf("repo/task files mismatch: repo=%+v task=%+v", gotRepoFiles, got.Files)
		}
		if !bytes.Equal(readFileMust(t, fs, targetDir, origRel), preExisting) {
			t.Fatal("pre-existing movie.mkv was overwritten")
		}
		if !bytes.Equal(readFileMust(t, fs, targetDir, renamedRel), downloaded) {
			t.Fatal("renamed movie (1).mkv payload mismatch")
		}
	})
}

func TestScheduler_FinalizedAwareSessionErrorTransitionsToError(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		rel := mustDest(t, "fail-seed.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, []byte("seed-error-payload"))

		btEng := newFinalizedAwareEngine(func(_ task.GID, _ []task.TaskFile) error {
			return errors.New("enter seeding mode failed")
		})
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := btEng.waitSession(t, added.GID)
		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:        "fail-seed.bin",
			TotalLength: 18,
			Files: []task.TaskFile{{
				Index: 1, RelPath: rel, Length: 18, Selected: true,
			}},
		}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		sess.cb.OnCompleted()

		got := waitTaskState(t, sched, clk, added.GID, task.StateError)
		if got.ErrorCode <= 0 || got.ErrorMessage == "" {
			t.Fatalf("expected non-empty error state after OnFinalized error, got %+v", got)
		}
		synctest.Wait()
		sess.mu.Lock()
		canceled := sess.canceledCnt
		sess.mu.Unlock()
		if canceled == 0 {
			t.Fatal("expected session Cancel() to be invoked after OnFinalized error")
		}
	})
}

func TestScheduler_TaskStateChangedCarriesProtocolMetadata(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 8, 4, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 64})
		if err != nil {
			t.Fatalf("NewSystemBus: %v", err)
		}
		defer bus.Close()

		sub, err := bus.SubscribeWithBuffer(64)
		if err != nil {
			t.Fatalf("SubscribeWithBuffer: %v", err)
		}
		defer sub.Close()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		rel := mustDest(t, "non-seeding.iso", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, []byte("bt-no-seed-bytes"))

		btEng := newFinalizedAwareEngine(nil)
		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(92),
			Engines:          []ports.ProtocolEngine{btEng},
			Bus:              bus,
			DefaultTargetDir: targetDir,
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc"},
			Options: option.TaskOptionLayer{
				SeedTime: algebraic.Some(algebraic.FromStdDuration(0)),
			},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := btEng.waitSession(t, added.GID)
		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:        "non-seeding.iso",
			TotalLength: 16,
			Files: []task.TaskFile{{
				Index: 1, RelPath: rel, Length: 16, Selected: true,
			}},
		}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		sess.cb.OnCompleted()

		waitTaskState(t, sched, clk, added.GID, task.StateCompleted)
		synctest.Wait()
		if err := sched.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		bus.Close()

		sess.mu.Lock()
		finalizedCalls := sess.finalizedCnt
		sess.mu.Unlock()
		if finalizedCalls != 0 {
			t.Fatalf("non-seeding BT task must not call OnFinalized, got %d calls", finalizedCalls)
		}
		assertBTStateChangedEvents(t, ctx, sub, added.GID)
	})
}

func assertBTStateChangedEvents(t *testing.T, ctx context.Context, sub *events.SystemSubscription, gid task.GID) {
	t.Helper()
	sawFinToCompletedBT := false
	for ev, iterErr := range sub.All(ctx) {
		if iterErr != nil {
			t.Fatalf("sub.All: %v", iterErr)
		}
		sc, ok := ev.(*events.TaskStateChanged)
		if !ok || !sc.GID().Equal(gid) {
			continue
		}
		if sc.Protocol() != task.ProtocolBitTorrent {
			t.Fatalf("TaskStateChanged(%s->%s) Protocol = %v, want BitTorrent", sc.From(), sc.To(), sc.Protocol())
		}
		if sc.From() == task.StateFinalizing && sc.To() == task.StateCompleted {
			sawFinToCompletedBT = true
		}
	}
	if !sawFinToCompletedBT {
		t.Fatal("missing TaskStateChanged(Finalizing->Completed) with ProtocolBitTorrent")
	}
}
