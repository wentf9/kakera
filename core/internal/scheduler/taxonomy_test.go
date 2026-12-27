package scheduler_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func mustSchedCat(t *testing.T, raw string) task.CategoryName {
	t.Helper()
	name, err := task.ParseCategoryName(raw)
	if err != nil {
		t.Fatalf("ParseCategoryName(%q): %v", raw, err)
	}
	return name
}

func makeSeededTask(
	t *testing.T,
	id task.TaskID,
	state task.TaskStateKind,
	target pathalg.LocalDir,
	cat algebraic.Option[task.CategoryName],
	opts option.TaskOptionLayer,
	now time.Time,
) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID(%d): %v", id, err)
	}
	return &task.Task{
		ID:         id,
		GID:        gid,
		Protocol:   task.ProtocolHTTP,
		State:      state,
		QueueOrder: int64(id),
		Name:       "sample.bin",
		URIs:       []string{"https://cdn.example.com/sample.bin"},
		TargetDir:  target,
		Options:    opts,
		Category:   cat,
		Progress:   task.TaskProgress{TotalLength: 4096},
		CreatedAt:  now,
		UpdatedAt:  now,
	}
}

func TestScheduler_CategoryCRUDAndPathValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(31),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if list, err := sched.ListCategories(ctx); err != nil || len(list) != 0 {
			t.Fatalf("empty ListCategories = (%v, %v)", list, err)
		}

		movies := mustSchedCat(t, "movies/4k")
		anime := mustSchedCat(t, "anime")
		opts := option.CategoryOptionLayer{
			Dir:              algebraic.Some("movies/4k"),
			TempDir:          algebraic.Some("/ssd/tmp"),
			MaxDownloadLimit: algebraic.Some(mustRate(t, 5<<20)),
			SeedRatio:        algebraic.Some(0.0),
		}

		created, err := sched.CreateCategory(ctx, movies, opts)
		if err != nil || !created.Category.Name.Equal(movies) || created.TaskCount != 0 {
			t.Fatalf("CreateCategory(movies) = (%+v, %v)", created, err)
		}
		if _, err := sched.CreateCategory(ctx, movies, opts); !errors.Is(err, scheduler.ErrCategoryExists) {
			t.Fatalf("duplicate CreateCategory = %v, want ErrCategoryExists", err)
		}
		if _, err := sched.CreateCategory(ctx, anime, option.CategoryOptionLayer{}); err != nil {
			t.Fatalf("CreateCategory(anime): %v", err)
		}

		assertCategoryValidationErrors(t, ctx, sched, movies)
		assertCategoryReadUpdateDelete(t, ctx, sched, movies, anime)
	})
}

func assertCategoryReadUpdateDelete(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, movies, anime task.CategoryName) {
	t.Helper()
	got, err := sched.GetCategory(ctx, movies)
	if err != nil || got.Category.Options.Dir.OrElse("") != "movies/4k" || got.Category.Options.SeedRatio.OrElse(-1) != 0.0 {
		t.Fatalf("GetCategory(movies) = (%+v, %v)", got, err)
	}
	listed, err := sched.ListCategories(ctx)
	if err != nil || len(listed) != 2 || !listed[0].Category.Name.Equal(anime) || !listed[1].Category.Name.Equal(movies) {
		t.Fatalf("ListCategories = (%+v, %v)", listed, err)
	}

	updated, err := sched.UpdateCategory(ctx, movies, option.CategoryOptionLayer{Dir: algebraic.Some("/abs/movies")})
	if err != nil || updated.Category.Options.Dir.OrElse("") != "/abs/movies" || updated.Category.Options.MaxDownloadLimit.IsSome() {
		t.Fatalf("UpdateCategory(movies) = (%+v, %v)", updated, err)
	}

	if aff, err := sched.DeleteCategory(ctx, anime); err != nil || aff != 0 {
		t.Fatalf("DeleteCategory(anime) = (%d, %v)", aff, err)
	}
	if _, err := sched.GetCategory(ctx, anime); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("GetCategory(deleted) = %v, want ErrNotFound", err)
	}
	if _, err := sched.DeleteCategory(ctx, anime); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("DeleteCategory(missing) = %v, want ErrNotFound", err)
	}
}

func assertCategoryValidationErrors(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, existing task.CategoryName) {
	t.Helper()
	badName := mustSchedCat(t, "bad-cat")
	if _, err := sched.CreateCategory(ctx, algebraic.Zero[task.CategoryName](), option.CategoryOptionLayer{}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("CreateCategory(zero name) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.CreateCategory(ctx, badName, option.CategoryOptionLayer{Out: algebraic.Some("x.bin")}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("CreateCategory(task-only Out) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.CreateCategory(ctx, badName, option.CategoryOptionLayer{MaxConcurrentDownloads: algebraic.Some(2)}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("CreateCategory(global-only) = %v, want ErrInvalidOption", err)
	}
	for _, badPath := range []string{"../escape", "movies/../etc", "/abs/../etc", "movies//4k", "movies/"} {
		if _, err := sched.CreateCategory(ctx, badName, option.CategoryOptionLayer{Dir: algebraic.Some(badPath)}); !errors.Is(err, scheduler.ErrInvalidPath) {
			t.Fatalf("CreateCategory(Dir=%q) = %v, want ErrInvalidPath", badPath, err)
		}
		if _, err := sched.UpdateCategory(ctx, existing, option.CategoryOptionLayer{TempDir: algebraic.Some(badPath)}); !errors.Is(err, scheduler.ErrInvalidPath) {
			t.Fatalf("UpdateCategory(TempDir=%q) = %v, want ErrInvalidPath", badPath, err)
		}
	}
	if _, err := sched.GetCategory(ctx, algebraic.Zero[task.CategoryName]()); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("GetCategory(zero) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.UpdateCategory(ctx, mustSchedCat(t, "missing"), option.CategoryOptionLayer{}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("UpdateCategory(missing) = %v, want ErrNotFound", err)
	}
}

func TestScheduler_BootstrapLoadsCategoriesAndOptionPrecedence(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		movies := mustSchedCat(t, "movies/4k")
		if err := repo.CreateCategory(ctx, &task.Category{
			Name: movies,
			Options: option.CategoryOptionLayer{
				Dir:              algebraic.Some("movies/4k"),
				TempDir:          algebraic.Some("tmp/movies"),
				MaxDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
				SeedRatio:        algebraic.Some(0.0),
			},
			CreatedAt: t0,
			UpdatedAt: t0,
		}); err != nil {
			t.Fatal(err)
		}

		tk1 := makeSeededTask(t, 1, task.StatePaused, baseDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		tk2 := makeSeededTask(t, 2, task.StatePaused, baseDir, algebraic.Some(movies), option.TaskOptionLayer{
			Dir: algebraic.Some("/explicit/task"),
		}, t0)
		if err := repo.CreateTask(ctx, tk1); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateTask(ctx, tk2); err != nil {
			t.Fatal(err)
		}

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(32),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
			StaticLayers: scheduler.StaticLayers{
				EnvCLI: option.GlobalOptionLayer{
					Dir:              algebraic.Some("/env-base"),
					MaxDownloadLimit: algebraic.Some(mustRate(t, 2<<20)),
					SeedRatio:        algebraic.Some(2.0),
				},
				DomainResolver: func([]string) option.TaskOptionLayer {
					return option.TaskOptionLayer{
						MaxDownloadLimit: algebraic.Some(mustRate(t, 4<<20)),
						UserAgent:        algebraic.Some("domain-ua"),
					}
				},
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		sum, err := sched.GetCategory(ctx, movies)
		if err != nil || sum.TaskCount != 2 {
			t.Fatalf("GetCategory after Bootstrap = (%+v, %v), want TaskCount=2", sum, err)
		}

		eff1, err := sched.GetEffectiveOptions(ctx, tk1.GID)
		if err != nil {
			t.Fatalf("GetEffectiveOptions(tk1): %v", err)
		}
		if eff1.Dir.OrElse("") != "/env-base/movies/4k" ||
			eff1.TempDir.OrElse("") != "/env-base/tmp/movies" ||
			!eff1.MaxDownloadLimit.IsUnlimited() ||
			eff1.SeedRatio != 0.0 ||
			eff1.UserAgent != "domain-ua" {
			t.Fatalf("tk1 effective options mismatch: %+v", eff1)
		}

		eff2, err := sched.GetEffectiveOptions(ctx, tk2.GID)
		if err != nil {
			t.Fatalf("GetEffectiveOptions(tk2): %v", err)
		}
		if eff2.Dir.OrElse("") != "/explicit/task" || !eff2.MaxDownloadLimit.IsUnlimited() {
			t.Fatalf("tk2 effective options mismatch: %+v", eff2)
		}
	})
}

func TestScheduler_CategoryUpdateAndDeleteLivePropagation(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
		origCatDir := mustDir(t, "/downloads/movies", pathalg.LocalPathFlavorPOSIX)
		explicitDir := mustDir(t, "/custom/task", pathalg.LocalPathFlavorPOSIX)

		movies := mustSchedCat(t, "movies")
		if err := repo.CreateCategory(ctx, &task.Category{
			Name: movies,
			Options: option.CategoryOptionLayer{
				Dir:              algebraic.Some("movies"),
				MaxDownloadLimit: algebraic.Some(mustRate(t, 2<<20)),
			},
			CreatedAt: t0,
			UpdatedAt: t0,
		}); err != nil {
			t.Fatal(err)
		}

		tActive := makeSeededTask(t, 1, task.StatePending, origCatDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		tIdleClean := makeSeededTask(t, 2, task.StatePaused, origCatDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		tIdlePartial := makeSeededTask(t, 3, task.StatePaused, origCatDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		segs, _ := interval.New(interval.Range{Start: 0, End: 512})
		tIdlePartial.Progress.CompletedLength = 512
		tIdlePartial.Progress.Segments = segs
		tIdleExplicit := makeSeededTask(t, 4, task.StatePaused, explicitDir, algebraic.Some(movies), option.TaskOptionLayer{
			Dir: algebraic.Some("/custom/task"),
		}, t0)

		for _, tk := range []*task.Task{tActive, tIdleClean, tIdlePartial, tIdleExplicit} {
			if err := repo.CreateTask(ctx, tk); err != nil {
				t.Fatal(err)
			}
		}

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(33),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxDownloadLimit: algebraic.Some(mustRate(t, 1<<20))},
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		synctest.Wait()

		sess := eng.sessionFor(tActive.GID)
		if sess == nil {
			t.Fatal("expected active session to start on Bootstrap")
		}

		if _, err := sched.UpdateCategory(ctx, movies, option.CategoryOptionLayer{
			Dir:              algebraic.Some("cinema/uhd"),
			MaxDownloadLimit: algebraic.Some(mustRate(t, 8<<20)),
		}); err != nil {
			t.Fatalf("UpdateCategory: %v", err)
		}
		assertPostUpdatePropagation(t, ctx, sched, sess, tActive.GID, tIdleClean.GID, tIdlePartial.GID, tIdleExplicit.GID)
		assertFaultAndDeletePropagation(t, ctx, repo, sched, sess, movies, tIdleClean.GID, tIdlePartial.GID)
	})
}

func assertFaultAndDeletePropagation(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	sched *scheduler.Scheduler,
	sess *controlledSession,
	movies task.CategoryName,
	cleanGID, partialGID task.GID,
) {
	t.Helper()
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateTask {
			return errors.New("injected update task failure")
		}
		return nil
	})
	if _, err := sched.UpdateCategory(ctx, movies, option.CategoryOptionLayer{
		Dir:              algebraic.Some("cinema/fail"),
		MaxDownloadLimit: algebraic.Some(mustRate(t, 9<<20)),
	}); err != nil {
		t.Fatalf("UpdateCategory with UpdateTask fault: %v", err)
	}
	repo.SetFaultHook(nil)
	cleanAfterFault, _ := sched.GetTask(ctx, cleanGID)
	if cleanAfterFault.TargetDir.Raw() != "/downloads/cinema/uhd" {
		t.Fatalf("idle clean TargetDir drifted on DB failure: got %q, want /downloads/cinema/uhd", cleanAfterFault.TargetDir.Raw())
	}

	aff, err := sched.DeleteCategory(ctx, movies)
	if err != nil || aff != 4 {
		t.Fatalf("DeleteCategory = (%d, %v), want (4, nil)", aff, err)
	}
	sess.mu.Lock()
	lastDL := sess.opts.MaxDownloadLimit.BytesPerSec()
	sess.mu.Unlock()
	if lastDL != 1<<20 {
		t.Fatalf("active session limit after DeleteCategory = %d, want 1M YAML fallback", lastDL)
	}
	cleanAfterDel, _ := sched.GetTask(ctx, cleanGID)
	if cleanAfterDel.Category.IsSome() || cleanAfterDel.TargetDir.Raw() != "/downloads" {
		t.Fatalf("idle clean after DeleteCategory = (cat=%v dir=%q), want (None, /downloads)", cleanAfterDel.Category, cleanAfterDel.TargetDir.Raw())
	}
	partialAfterDel, _ := sched.GetTask(ctx, partialGID)
	if partialAfterDel.Category.IsSome() || partialAfterDel.TargetDir.Raw() != "/downloads/movies" {
		t.Fatalf("idle partial after DeleteCategory = (cat=%v dir=%q), want (None, /downloads/movies)", partialAfterDel.Category, partialAfterDel.TargetDir.Raw())
	}
}

func assertPostUpdatePropagation(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	sess *controlledSession,
	activeGID, cleanGID, partialGID, explicitGID task.GID,
) {
	t.Helper()
	sess.mu.Lock()
	gotDL := sess.opts.MaxDownloadLimit.BytesPerSec()
	updateCount := len(sess.updates)
	sess.mu.Unlock()
	if updateCount == 0 || gotDL != 8<<20 {
		t.Fatalf("active session live update mismatch: updates=%d dl=%d, want >=1 and 8M", updateCount, gotDL)
	}

	gotActive, _ := sched.GetTask(ctx, activeGID)
	if gotActive.TargetDir.Raw() != "/downloads/movies" {
		t.Fatalf("active task TargetDir must not move: got %q", gotActive.TargetDir.Raw())
	}
	gotClean, _ := sched.GetTask(ctx, cleanGID)
	if gotClean.TargetDir.Raw() != "/downloads/cinema/uhd" {
		t.Fatalf("idle clean task TargetDir = %q, want /downloads/cinema/uhd", gotClean.TargetDir.Raw())
	}
	gotPartial, _ := sched.GetTask(ctx, partialGID)
	if gotPartial.TargetDir.Raw() != "/downloads/movies" {
		t.Fatalf("idle partial task TargetDir must not move: got %q", gotPartial.TargetDir.Raw())
	}
	gotExplicit, _ := sched.GetTask(ctx, explicitGID)
	if gotExplicit.TargetDir.Raw() != "/custom/task" {
		t.Fatalf("idle explicit-dir task TargetDir must not move: got %q", gotExplicit.TargetDir.Raw())
	}
}

type blockingPauseEngine struct {
	*controlledEngine
	mu       sync.Mutex
	sessions map[task.GID]*blockingPauseSession
}

func (e *blockingPauseEngine) Start(ctx context.Context, t *task.Task, opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
	inner, err := e.controlledEngine.Start(ctx, t, opts, cb)
	if err != nil {
		return nil, err
	}
	wrapped := &blockingPauseSession{
		ProtocolSession: inner,
		pauseEntered:    make(chan struct{}),
		pauseRelease:    make(chan struct{}),
	}
	e.mu.Lock()
	e.sessions[t.GID] = wrapped
	e.mu.Unlock()
	return wrapped, nil
}

type blockingPauseSession struct {
	ports.ProtocolSession
	pauseOnce    sync.Once
	pauseEntered chan struct{}
	pauseRelease chan struct{}
}

func (s *blockingPauseSession) Pause(ctx context.Context) error {
	s.pauseOnce.Do(func() { close(s.pauseEntered) })
	<-s.pauseRelease
	return s.ProtocolSession.Pause(ctx)
}

func TestScheduler_CategoryGuardsCompletedMultifileDrainingAndUpdateURIs(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		baseEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		baseEng.holdStart = true
		eng := &blockingPauseEngine{
			controlledEngine: baseEng,
			sessions:         make(map[task.GID]*blockingPauseSession),
		}
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
		origDir := mustDir(t, "/downloads/movies", pathalg.LocalPathFlavorPOSIX)

		movies := mustSchedCat(t, "movies")
		if err := repo.CreateCategory(ctx, &task.Category{
			Name: movies,
			Options: option.CategoryOptionLayer{
				Dir:              algebraic.Some("movies"),
				MaxDownloadLimit: algebraic.Some(mustRate(t, 6<<20)),
			},
			CreatedAt: t0,
			UpdatedAt: t0,
		}); err != nil {
			t.Fatal(err)
		}

		tActive := makeSeededTask(t, 1, task.StatePending, origDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		tZeroDone := makeSeededTask(t, 2, task.StatePaused, origDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		tZeroDone.Progress.TotalLength = 0
		tZeroDone.CompletedAt = algebraic.Some(t0)
		tMultiFile := makeSeededTask(t, 3, task.StatePaused, origDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		tMultiFile.Files = []task.TaskFile{
			{Index: 1, RelPath: mustDest(t, "a.bin", pathalg.LocalPathFlavorPOSIX), Length: 1024, CompletedLength: 0, Selected: false},
			{Index: 2, RelPath: mustDest(t, "b.bin", pathalg.LocalPathFlavorPOSIX), Length: 1024, CompletedLength: 256, Selected: true},
		}
		tBitfield := makeSeededTask(t, 4, task.StatePaused, origDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		tBitfield.Progress.PieceLength = 1024
		tBitfield.Progress.NumPieces = 4
		tBitfield.Progress.Bitfield = []byte{0x40}

		for _, tk := range []*task.Task{tActive, tZeroDone, tMultiFile, tBitfield} {
			if err := repo.CreateTask(ctx, tk); err != nil {
				t.Fatal(err)
			}
		}

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(34),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxDownloadLimit: algebraic.Some(mustRate(t, 1<<20))},
			},
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		synctest.Wait()

		if err := sched.UpdateURIs(ctx, tActive.GID, []string{"https://mirror.example.com/sample.bin"}); err != nil {
			t.Fatalf("UpdateURIs: %v", err)
		}
		ctrlSess := baseEng.sessionFor(tActive.GID)
		ctrlSess.mu.Lock()
		gotAfterURI := ctrlSess.opts.MaxDownloadLimit.BytesPerSec()
		ctrlSess.mu.Unlock()
		if gotAfterURI != 6<<20 {
			t.Fatalf("UpdateURIs clobbered category limit: got %d, want 6M", gotAfterURI)
		}

		assertDrainingAndEdgeGuardsOnCategoryUpdate(t, ctx, sched, eng, movies, tActive.GID, tZeroDone.GID, tMultiFile.GID, tBitfield.GID)
	})
}

func assertDrainingAndEdgeGuardsOnCategoryUpdate(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	eng *blockingPauseEngine,
	movies task.CategoryName,
	activeGID, zeroDoneGID, multiFileGID, bitfieldGID task.GID,
) {
	t.Helper()
	eng.mu.Lock()
	wrapSess := eng.sessions[activeGID]
	eng.mu.Unlock()

	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := nursery.Go(func(pCtx context.Context) error {
		return sched.Pause(pCtx, activeGID, false)
	}); err != nil {
		t.Fatal(err)
	}
	<-wrapSess.pauseEntered
	synctest.Wait()

	if _, err := sched.UpdateCategory(ctx, movies, option.CategoryOptionLayer{
		Dir:              algebraic.Some("relocated"),
		MaxDownloadLimit: algebraic.Some(mustRate(t, 7<<20)),
	}); err != nil {
		t.Fatalf("UpdateCategory while draining: %v", err)
	}
	for _, tc := range []struct {
		label string
		gid   task.GID
	}{
		{"draining_paused", activeGID},
		{"zero_byte_completed_at", zeroDoneGID},
		{"multifile_file1_progress", multiFileGID},
		{"bitfield_progress", bitfieldGID},
	} {
		got, err := sched.GetTask(ctx, tc.gid)
		if err != nil {
			t.Fatalf("GetTask(%s): %v", tc.label, err)
		}
		if got.TargetDir.Raw() != "/downloads/movies" {
			t.Fatalf("%s TargetDir relocated unexpectedly: got %q, want /downloads/movies", tc.label, got.TargetDir.Raw())
		}
	}

	close(wrapSess.pauseRelease)
	if err := nursery.Close(); err != nil {
		t.Fatalf("pause nursery: %v", err)
	}
}

func mustSchedTag(t *testing.T, raw string) task.TagName {
	t.Helper()
	name, err := task.ParseTagName(raw)
	if err != nil {
		t.Fatalf("ParseTagName(%q): %v", raw, err)
	}
	return name
}

func fullCategoryOptionLayer(t *testing.T) option.CategoryOptionLayer {
	t.Helper()
	return option.CategoryOptionLayer{
		Dir:                    algebraic.Some("movies/4k"),
		TempDir:                algebraic.Some("/ssd/tmp"),
		MaxConnectionPerServer: algebraic.Some(8),
		Split:                  algebraic.Some(8),
		MinSplitSize:           algebraic.Some(mustByteSize(t, 4<<20)),
		MaxDownloadLimit:       algebraic.Some(mustRate(t, 5<<20)),
		MaxUploadLimit:         algebraic.Some(mustRate(t, 2<<20)),
		Header:                 algebraic.Some([]string{"X-Cat: 1"}),
		AllProxy:               algebraic.Some("socks5://127.0.0.1:1080"),
		UserAgent:              algebraic.Some("cat-agent"),
		Referer:                algebraic.Some("https://cat.example/"),
		SeedRatio:              algebraic.Some(1.5),
		SeedTime:               algebraic.Some(algebraic.FromStdDuration(time.Hour)),
		MaxTries:               algebraic.Some(3),
		RetryWait:              algebraic.Some(algebraic.FromStdDuration(2 * time.Second)),
		Timeout:                algebraic.Some(algebraic.FromStdDuration(30 * time.Second)),
		ConnectTimeout:         algebraic.Some(algebraic.FromStdDuration(15 * time.Second)),
		LowestSpeedLimit:       algebraic.Some(mustRate(t, 1024)),
		AutoFileRenaming:       algebraic.Some(false),
		AllowOverwrite:         algebraic.Some(true),
		Continue:               algebraic.Some(false),
		CheckCertificate:       algebraic.Some(false),
		SequentialDownload:     algebraic.Some(true),
		LegacyPassthrough:      map[string]string{"enable-mmap": "true", "disk-cache": "16M"},
	}
}

func TestScheduler_PatchCategoryAll23KeysValidationAndPropagation(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
		moviesDir := mustDir(t, "/downloads/movies/4k", pathalg.LocalPathFlavorPOSIX)

		movies := mustSchedCat(t, "movies")
		fullOpts := fullCategoryOptionLayer(t)
		if err := repo.CreateCategory(ctx, &task.Category{Name: movies, Options: fullOpts, CreatedAt: t0, UpdatedAt: t0}); err != nil {
			t.Fatal(err)
		}
		idleTask := makeSeededTask(t, 10, task.StatePaused, moviesDir, algebraic.Some(movies), option.TaskOptionLayer{}, t0)
		if err := repo.CreateTask(ctx, idleTask); err != nil {
			t.Fatal(err)
		}

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(35),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
		})
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		assertPatchCategoryValidationErrors(t, ctx, sched, movies)

		patched, err := sched.PatchCategory(ctx, movies, scheduler.CategoryOptionPatch{
			Layer: option.CategoryOptionLayer{
				Dir:               algebraic.Some("cinema"),
				LegacyPassthrough: map[string]string{"file-allocation": "none"},
			},
			ClearKeys: []string{option.KeyTempDir, "enable-mmap"},
		})
		if err != nil {
			t.Fatalf("PatchCategory(partial): %v", err)
		}
		if patched.Category.Options.Dir.OrElse("") != "cinema" ||
			patched.Category.Options.TempDir.IsSome() ||
			patched.Category.Options.UserAgent.OrElse("") != "cat-agent" ||
			patched.Category.Options.LegacyPassthrough["enable-mmap"] != "" ||
			patched.Category.Options.LegacyPassthrough["disk-cache"] != "16M" ||
			patched.Category.Options.LegacyPassthrough["file-allocation"] != "none" {
			t.Fatalf("PatchCategory(partial) result mismatch: %+v", patched.Category.Options)
		}
		gotIdle, _ := sched.GetTask(ctx, idleTask.GID)
		if gotIdle.TargetDir.Raw() != "/downloads/cinema" || gotIdle.TempDir.IsSome() {
			t.Fatalf("idle task after PatchCategory = (dir=%q tmp=%v), want (/downloads/cinema, None)", gotIdle.TargetDir.Raw(), gotIdle.TempDir)
		}

		clearAll := append(option.CategoryScopeKeys(), "disk-cache", "file-allocation")
		emptied, err := sched.PatchCategory(ctx, movies, scheduler.CategoryOptionPatch{ClearKeys: clearAll})
		if err != nil {
			t.Fatalf("PatchCategory(clear all 23): %v", err)
		}
		if !emptied.Category.Options.IsEmpty() {
			t.Fatalf("expected empty layer after clearing all keys, remaining SetKeys=%v pass=%v",
				emptied.Category.Options.SetKeys(), emptied.Category.Options.LegacyPassthrough)
		}
		reverted, _ := sched.GetTask(ctx, idleTask.GID)
		if reverted.TargetDir.Raw() != "/downloads" {
			t.Fatalf("idle task after clearing Dir = %q, want /downloads", reverted.TargetDir.Raw())
		}
	})
}

func assertPatchCategoryValidationErrors(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, movies task.CategoryName) {
	t.Helper()
	badPatches := []struct {
		name  string
		patch scheduler.CategoryOptionPatch
	}{
		{"empty_clear_key", scheduler.CategoryOptionPatch{ClearKeys: []string{""}}},
		{"task_only_clear_out", scheduler.CategoryOptionPatch{ClearKeys: []string{option.KeyOut}}},
		{"task_only_clear_checksum", scheduler.CategoryOptionPatch{ClearKeys: []string{option.KeyChecksum}}},
		{"task_only_clear_select", scheduler.CategoryOptionPatch{ClearKeys: []string{option.KeySelectFile}}},
		{"global_only_clear_dl", scheduler.CategoryOptionPatch{ClearKeys: []string{option.KeyMaxOverallDownloadLimit}}},
		{"global_only_clear_ul", scheduler.CategoryOptionPatch{ClearKeys: []string{option.KeyMaxOverallUploadLimit}}},
		{"global_only_clear_conc", scheduler.CategoryOptionPatch{ClearKeys: []string{option.KeyMaxConcurrentDownloads}}},
		{"readonly_runtime_clear", scheduler.CategoryOptionPatch{ClearKeys: []string{"listen-port"}}},
		{"forbidden_secret_clear", scheduler.CategoryOptionPatch{ClearKeys: []string{"rpc-secret"}}},
		{"malformed_passthrough_clear", scheduler.CategoryOptionPatch{ClearKeys: []string{"Bad_Key"}}},
		{"contradictory_first_class", scheduler.CategoryOptionPatch{
			Layer:     option.CategoryOptionLayer{Dir: algebraic.Some("x")},
			ClearKeys: []string{option.KeyDir},
		}},
		{"contradictory_passthrough", scheduler.CategoryOptionPatch{
			Layer:     option.CategoryOptionLayer{LegacyPassthrough: map[string]string{"enable-mmap": "false"}},
			ClearKeys: []string{"enable-mmap"},
		}},
	}
	for _, tc := range badPatches {
		if _, err := sched.PatchCategory(ctx, movies, tc.patch); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("PatchCategory(%s) = %v, want ErrInvalidOption", tc.name, err)
		}
	}
	if _, err := sched.PatchCategory(ctx, movies, scheduler.CategoryOptionPatch{
		Layer: option.CategoryOptionLayer{Dir: algebraic.Some("../escape")},
	}); !errors.Is(err, scheduler.ErrInvalidPath) {
		t.Fatalf("PatchCategory(traversal Dir) = %v, want ErrInvalidPath", err)
	}
	if _, err := sched.PatchCategory(ctx, mustSchedCat(t, "missing"), scheduler.CategoryOptionPatch{}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("PatchCategory(missing) = %v, want ErrNotFound", err)
	}
	if _, err := sched.PatchCategory(ctx, algebraic.Zero[task.CategoryName](), scheduler.CategoryOptionPatch{}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("PatchCategory(zero name) = %v, want ErrInvalidOption", err)
	}
}

func TestScheduler_GlobalTagsCreateListDeleteAndClosedErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		tag4k := mustSchedTag(t, "4k")
		tagPT := mustSchedTag(t, "pt")
		tagHDR := mustSchedTag(t, "hdr")

		tk1 := makeSeededTask(t, 21, task.StatePaused, baseDir, algebraic.None[task.CategoryName](), option.TaskOptionLayer{}, t0)
		tk1.Tags = []task.TagName{tag4k, tagPT}
		tk2 := makeSeededTask(t, 22, task.StatePaused, baseDir, algebraic.None[task.CategoryName](), option.TaskOptionLayer{}, t0)
		tk2.Tags = []task.TagName{tag4k}
		for _, tk := range []*task.Task{tk1, tk2} {
			if err := repo.CreateTask(ctx, tk); err != nil {
				t.Fatal(err)
			}
		}

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(36),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
		})
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		if _, err := sched.CreateTags(ctx, nil); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("CreateTags(nil) = %v, want ErrInvalidOption", err)
		}
		if _, err := sched.CreateTags(ctx, []task.TagName{tagHDR, algebraic.Zero[task.TagName]()}); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("CreateTags(invalid) = %v, want ErrInvalidOption", err)
		}

		clk.Advance(time.Hour)
		created, err := sched.CreateTags(ctx, []task.TagName{tagHDR, tag4k, tagHDR})
		if err != nil || len(created) != 2 || !created[0].Name.Equal(tag4k) || created[0].TaskCount != 2 ||
			!created[1].Name.Equal(tagHDR) || created[1].TaskCount != 0 {
			t.Fatalf("CreateTags = (%+v, %v)", created, err)
		}

		all, err := sched.ListTags(ctx)
		if err != nil || len(all) != 3 || !all[0].Name.Equal(tag4k) || !all[1].Name.Equal(tagHDR) || !all[2].Name.Equal(tagPT) {
			t.Fatalf("ListTags = (%+v, %v)", all, err)
		}

		assertDeleteTagAndClosedScheduler(t, ctx, sched, tk1.GID, tk2.GID, tag4k, tagPT, tagHDR)
	})
}

func assertDeleteTagAndClosedScheduler(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	gid1, gid2 task.GID,
	tag4k, tagPT, tagHDR task.TagName,
) {
	t.Helper()
	affected, err := sched.DeleteTag(ctx, tag4k)
	if err != nil || affected != 2 {
		t.Fatalf("DeleteTag(4k) = (%d, %v), want (2, nil)", affected, err)
	}
	got1, _ := sched.GetTask(ctx, gid1)
	got2, _ := sched.GetTask(ctx, gid2)
	if !slices.Equal(got1.Tags, []task.TagName{tagPT}) || len(got2.Tags) != 0 {
		t.Fatalf("in-memory tags after DeleteTag(4k): tk1=%v tk2=%v", got1.Tags, got2.Tags)
	}
	if _, err := sched.DeleteTag(ctx, tag4k); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("DeleteTag(missing) = %v, want ErrNotFound", err)
	}
	if _, err := sched.DeleteTag(ctx, algebraic.Zero[task.TagName]()); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("DeleteTag(zero) = %v, want ErrInvalidOption", err)
	}

	if err := sched.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.PatchCategory(ctx, mustSchedCat(t, "movies"), scheduler.CategoryOptionPatch{}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("PatchCategory(closed) = %v", err)
	}
	if _, err := sched.CreateTags(ctx, []task.TagName{tagHDR}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("CreateTags(closed) = %v", err)
	}
	if _, err := sched.ListTags(ctx); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("ListTags(closed) = %v", err)
	}
	if _, err := sched.DeleteTag(ctx, tagHDR); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("DeleteTag(closed) = %v", err)
	}
}
