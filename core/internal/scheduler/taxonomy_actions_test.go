package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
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

func TestScheduler_AddURIAndAddTorrentTaxonomy(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		httpEng.holdStart = true
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		globalOpts := option.DefaultGlobalOptions()
		globalOpts.MaxDownloadLimit = mustRate(t, 2<<20)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(41),
			Engines:          []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir: baseDir,
			GlobalOptions:    algebraic.Some(globalOpts),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		movies := mustSchedCat(t, "movies/4k")
		absCat := mustSchedCat(t, "abs")
		if _, err := sched.CreateCategory(ctx, movies, option.CategoryOptions{
			Dir:              algebraic.Some("movies/4k"),
			MaxDownloadLimit: algebraic.Some(mustRate(t, 0)),
		}); err != nil {
			t.Fatalf("CreateCategory(movies): %v", err)
		}
		if _, err := sched.CreateCategory(ctx, absCat, option.CategoryOptions{
			Dir: algebraic.Some("/mnt/abs"),
		}); err != nil {
			t.Fatalf("CreateCategory(abs): %v", err)
		}

		assertAddURITaxonomyCases(t, ctx, repo, sched, httpEng, movies, absCat)
		assertAddTorrentTaxonomyCases(t, ctx, repo, sched, movies)
		assertAddTaxonomyRejections(t, ctx, sched)
	})
}

func assertAddURITaxonomyCases(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	sched *scheduler.Scheduler,
	httpEng *controlledEngine,
	movies, absCat task.CategoryName,
) {
	t.Helper()
	tag4k := mustSchedTag(t, "4k")
	tagPT := mustSchedTag(t, "pt")

	tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:     []string{"https://cdn.example/movie.mkv"},
		Category: algebraic.Some(movies),
		Tags:     []task.TagName{tagPT, tag4k, tagPT},
	})
	if err != nil {
		t.Fatalf("AddURI(movies): %v", err)
	}
	if tk.TargetDir.Raw() != "/downloads/movies/4k" || tk.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies {
		t.Fatalf("AddURI(movies) = (dir=%q cat=%v)", tk.TargetDir.Raw(), tk.Category)
	}
	if !slices.Equal(tk.Tags, []task.TagName{tag4k, tagPT}) {
		t.Fatalf("AddURI(movies) tags = %v, want [4k pt]", tk.Tags)
	}
	stored, err := repo.GetTask(ctx, tk.ID)
	if err != nil || !slices.Equal(stored.Tags, []task.TagName{tag4k, tagPT}) {
		t.Fatalf("repo task tags = (%+v, %v)", stored, err)
	}
	synctest.Wait()
	sess := httpEng.sessionFor(tk.ID)
	if sess == nil {
		t.Fatal("expected HTTP session to start")
	}
	sess.mu.Lock()
	gotDL := sess.opts.MaxDownloadLimit.BytesPerSec()
	sess.mu.Unlock()
	if gotDL != 0 {
		t.Fatalf("category Some(0) limit should beat global 2M: got %d", gotDL)
	}

	explicit, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:     []string{"https://cdn.example/custom.bin"},
		Category: algebraic.Some(absCat),
		Options:  option.TaskOptions{Dir: algebraic.Some("/custom/out")},
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("AddURI(explicit dir): %v", err)
	}
	if explicit.TargetDir.Raw() != "/custom/out" {
		t.Fatalf("explicit dir = %q, want /custom/out", explicit.TargetDir.Raw())
	}
}

func assertAddTorrentTaxonomyCases(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	sched *scheduler.Scheduler,
	movies task.CategoryName,
) {
	t.Helper()
	tag4k := mustSchedTag(t, "4k")
	tagHDR := mustSchedTag(t, "hdr")
	blob := buildMinimalTestTorrent("film.mkv", 4096)

	tor, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
		MetaBlob: blob,
		Category: algebraic.Some(movies),
		Tags:     []task.TagName{tagHDR, tag4k, tagHDR},
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("AddTorrent(movies): %v", err)
	}
	if tor.TargetDir.Raw() != "/downloads/movies/4k" || tor.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies {
		t.Fatalf("AddTorrent(movies) = (dir=%q cat=%v)", tor.TargetDir.Raw(), tor.Category)
	}
	if !slices.Equal(tor.Tags, []task.TagName{tag4k, tagHDR}) {
		t.Fatalf("AddTorrent(movies) tags = %v, want [4k hdr]", tor.Tags)
	}
	stored, err := repo.GetTask(ctx, tor.ID)
	if err != nil || !slices.Equal(stored.Tags, []task.TagName{tag4k, tagHDR}) || stored.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies {
		t.Fatalf("persisted torrent taxonomy = (%+v, %v)", stored, err)
	}
}

func assertAddTaxonomyRejections(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	missing := mustSchedCat(t, "does-not-exist")
	zeroCat := algebraic.Some(algebraic.Zero[task.CategoryName]())
	tooMany := makeManyTags(t, task.MaxTagsPerTask+1)
	blob := buildMinimalTestTorrent("reject.bin", 1024)

	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://cdn.example/r1"}, Category: algebraic.Some(missing)}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("AddURI(missing cat) = %v, want ErrNotFound", err)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://cdn.example/r2"}, Category: zeroCat}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("AddURI(zero cat) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://cdn.example/r3"}, Tags: []task.TagName{algebraic.Zero[task.TagName]()}}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("AddURI(zero tag) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://cdn.example/r4"}, Tags: tooMany}); !errors.Is(err, scheduler.ErrInvalidOption) || !errors.Is(err, task.ErrTooManyTags) {
		t.Fatalf("AddURI(>64 tags) = %v, want ErrInvalidOption+ErrTooManyTags", err)
	}

	if _, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: blob, Category: algebraic.Some(missing)}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("AddTorrent(missing cat) = %v, want ErrNotFound", err)
	}
	if _, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: blob, Category: zeroCat}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("AddTorrent(zero cat) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: blob, Tags: []task.TagName{algebraic.Zero[task.TagName]()}}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("AddTorrent(zero tag) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: blob, Tags: tooMany}); !errors.Is(err, scheduler.ErrInvalidOption) || !errors.Is(err, task.ErrTooManyTags) {
		t.Fatalf("AddTorrent(>64 tags) = %v, want ErrInvalidOption+ErrTooManyTags", err)
	}
}

func makeManyTags(t *testing.T, n int) []task.TagName {
	t.Helper()
	out := make([]task.TagName, n)
	for i := range n {
		out[i] = mustSchedTag(t, fmt.Sprintf("tag-%03d", i))
	}
	return out
}

func TestScheduler_SetTaskCategoryStateMatrix(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		movies := mustSchedCat(t, "movies")
		anime := mustSchedCat(t, "anime")
		seedSetCategoryFixture(t, ctx, repo, baseDir, t0)

		globalOpts := option.DefaultGlobalOptions()
		globalOpts.MaxDownloadLimit = mustRate(t, 1<<20)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(42),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
			GlobalOptions:    algebraic.Some(globalOpts),
		})
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		if _, err := sched.CreateCategory(ctx, movies, option.CategoryOptions{
			Dir:              algebraic.Some("movies"),
			TempDir:          algebraic.Some("tmp/movies"),
			MaxDownloadLimit: algebraic.Some(mustRate(t, 6<<20)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := sched.CreateCategory(ctx, anime, option.CategoryOptions{
			Dir:              algebraic.Some("anime"),
			TempDir:          algebraic.Some("/ssd/anime"),
			MaxDownloadLimit: algebraic.Some(mustRate(t, 3<<20)),
		}); err != nil {
			t.Fatal(err)
		}

		assertSetCategoryIdleStates(t, ctx, sched, movies, anime)
		assertSetCategoryActiveAndRollback(t, ctx, repo, sched, eng, movies, anime)
		assertSetCategoryTerminalAndValidation(t, ctx, repo, sched, movies)
	})
}

type gatedStartEngine struct {
	*controlledEngine
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *gatedStartEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.once.Do(func() { close(e.entered) })
	<-e.release
	return e.controlledEngine.Start(ctx, t, opts, cb)
}

func TestScheduler_SetTaskCategoryDuringInFlightStartDeliversPendingUpdate(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 3, 10, 30, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		baseEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		baseEng.holdStart = true
		eng := &gatedStartEngine{
			controlledEngine: baseEng,
			entered:          make(chan struct{}),
			release:          make(chan struct{}),
		}
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
		globalOpts := option.DefaultGlobalOptions()
		globalOpts.MaxDownloadLimit = mustRate(t, 1<<20)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(48),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: baseDir,
			GlobalOptions:    algebraic.Some(globalOpts),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		movies := mustSchedCat(t, "movies")
		if _, err := sched.CreateCategory(ctx, movies, option.CategoryOptions{
			Dir:              algebraic.Some("movies"),
			MaxDownloadLimit: algebraic.Some(mustRate(t, 7<<20)),
		}); err != nil {
			t.Fatal(err)
		}

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://cdn.example/inflight.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		<-eng.entered
		synctest.Wait()

		upd, err := sched.SetTaskCategory(ctx, tk.ID, algebraic.Some(movies))
		if err != nil || upd.TargetDir.Raw() != "/downloads" || upd.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies {
			t.Fatalf("SetTaskCategory(in-flight) = (%+v, %v)", upd, err)
		}

		close(eng.release)
		synctest.Wait()
		sess := baseEng.sessionFor(tk.ID)
		if sess == nil {
			t.Fatal("expected session after releasing StartSession")
		}
		sess.mu.Lock()
		gotDL := sess.opts.MaxDownloadLimit.BytesPerSec()
		sess.mu.Unlock()
		if gotDL != 7<<20 {
			t.Fatalf("pendingOptsUpdate limit = %d, want 7M", gotDL)
		}
	})
}

func seedSetCategoryFixture(t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, baseDir pathalg.LocalDir, t0 time.Time) {
	t.Helper()
	tPartial := makeSeededTask(t, 101, task.StatePaused, baseDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)
	tPartial.Progress.CompletedLength = 512

	tDonePaused := makeSeededTask(t, 102, task.StatePaused, baseDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)
	tDonePaused.CompletedAt = algebraic.Some(t0)

	tComp := makeSeededTask(t, 103, task.StateCompleted, baseDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)
	tComp.CompletedAt = algebraic.Some(t0)
	tErr := makeSeededTask(t, 104, task.StateError, baseDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)
	tErr.ErrorKind = task.ErrorUnknown
	tRem := makeSeededTask(t, 105, task.StateRemoved, baseDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)

	for _, tk := range []*task.Task{tPartial, tDonePaused, tComp, tErr, tRem} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
}

func assertSetCategoryIdleStates(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, movies, anime task.CategoryName) {
	t.Helper()
	clean, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:   []string{"https://cdn.example/clean.bin"},
		Paused: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := sched.SetTaskCategory(ctx, clean.ID, algebraic.Some(movies))
	if err != nil || got.TargetDir.Raw() != "/downloads/movies" || got.TempDir.OrElse(algebraic.Zero[pathalg.LocalDir]()).Raw() != "/downloads/tmp/movies" {
		t.Fatalf("SetTaskCategory(clean->movies) = (%+v, %v)", got, err)
	}
	got, err = sched.SetTaskCategory(ctx, clean.ID, algebraic.Some(anime))
	if err != nil || got.TargetDir.Raw() != "/downloads/anime" || got.TempDir.OrElse(algebraic.Zero[pathalg.LocalDir]()).Raw() != "/ssd/anime" {
		t.Fatalf("SetTaskCategory(clean->anime) = (%+v, %v)", got, err)
	}
	got, err = sched.SetTaskCategory(ctx, clean.ID, algebraic.None[task.CategoryName]())
	if err != nil || got.Category.IsSome() || got.TargetDir.Raw() != "/downloads" || got.TempDir.IsSome() {
		t.Fatalf("SetTaskCategory(clean->None) = (%+v, %v)", got, err)
	}

	explicit, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:   []string{"https://cdn.example/explicit.bin"},
		Paused: true,
		Options: option.TaskOptions{
			Dir:     algebraic.Some("/my/dir"),
			TempDir: algebraic.Some("/my/tmp"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err = sched.SetTaskCategory(ctx, explicit.ID, algebraic.Some(movies))
	if err != nil || got.TargetDir.Raw() != "/my/dir" || got.TempDir.OrElse(algebraic.Zero[pathalg.LocalDir]()).Raw() != "/my/tmp" {
		t.Fatalf("SetTaskCategory(explicit dirs) = (%+v, %v)", got, err)
	}

	for _, id := range []task.TaskID{101, 102} {
		upd, err := sched.SetTaskCategory(ctx, id, algebraic.Some(movies))
		if err != nil || upd.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies || upd.TargetDir.Raw() != "/downloads" || upd.TempDir.IsSome() {
			t.Fatalf("SetTaskCategory(non-clean %s) = (%+v, %v)", id, upd, err)
		}
	}
}

func assertSetCategoryActiveAndRollback(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	sched *scheduler.Scheduler,
	eng *controlledEngine,
	movies, anime task.CategoryName,
) {
	t.Helper()
	active, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://cdn.example/active.bin"}})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	sess := eng.sessionFor(active.ID)
	if sess == nil {
		t.Fatal("expected active session to start")
	}

	upd, err := sched.SetTaskCategory(ctx, active.ID, algebraic.Some(movies))
	if err != nil || upd.TargetDir.Raw() != "/downloads" || upd.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies {
		t.Fatalf("SetTaskCategory(active->movies) = (%+v, %v)", upd, err)
	}
	sess.mu.Lock()
	dlMovies := sess.opts.MaxDownloadLimit.BytesPerSec()
	sess.mu.Unlock()
	if dlMovies != 6<<20 {
		t.Fatalf("active session limit after SetTaskCategory(movies) = %d, want 6M", dlMovies)
	}

	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateTask {
			return errors.New("injected update failure")
		}
		return nil
	})
	if _, err := sched.SetTaskCategory(ctx, active.ID, algebraic.Some(anime)); err == nil {
		t.Fatal("expected DB fault error from SetTaskCategory")
	}
	repo.SetFaultHook(nil)

	sess.mu.Lock()
	dlAfterRollback := sess.opts.MaxDownloadLimit.BytesPerSec()
	sess.mu.Unlock()
	if dlAfterRollback != 6<<20 {
		t.Fatalf("active session limit after DB rollback = %d, want 6M", dlAfterRollback)
	}
	cur, err := sched.GetTask(ctx, active.ID)
	if err != nil || cur.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies {
		t.Fatalf("active task after DB rollback = (%+v, %v), want movies", cur, err)
	}
}

func assertSetCategoryTerminalAndValidation(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	sched *scheduler.Scheduler,
	movies task.CategoryName,
) {
	t.Helper()
	waitingBefore, _ := sched.SearchTasks(ctx, scheduler.TaskFilter{States: []task.TaskStateKind{task.StatePending, task.StatePaused}})
	activeBefore, _ := sched.SearchTasks(ctx, scheduler.TaskFilter{States: []task.TaskStateKind{task.StateActive}})

	for _, id := range []task.TaskID{103, 104, 105} {
		upd, err := sched.SetTaskCategory(ctx, id, algebraic.Some(movies))
		if err != nil || upd.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies || upd.TargetDir.Raw() != "/downloads" {
			t.Fatalf("SetTaskCategory(terminal %d->movies) = (%+v, %v)", id, upd, err)
		}
		persisted, err := repo.GetTask(ctx, id)
		if err != nil || persisted.Category.OrElse(algebraic.Zero[task.CategoryName]()) != movies {
			t.Fatalf("persisted terminal %d = (%+v, %v)", id, persisted, err)
		}
		cleared, err := sched.SetTaskCategory(ctx, id, algebraic.None[task.CategoryName]())
		if err != nil || cleared.Category.IsSome() {
			t.Fatalf("SetTaskCategory(terminal %d->None) = (%+v, %v)", id, cleared, err)
		}
	}

	waitingAfter, _ := sched.SearchTasks(ctx, scheduler.TaskFilter{States: []task.TaskStateKind{task.StatePending, task.StatePaused}})
	activeAfter, _ := sched.SearchTasks(ctx, scheduler.TaskFilter{States: []task.TaskStateKind{task.StateActive}})
	if waitingAfter.Total != waitingBefore.Total || activeAfter.Total != activeBefore.Total {
		t.Fatalf("terminal SetTaskCategory mutated live maps: waiting %d->%d active %d->%d",
			waitingBefore.Total, waitingAfter.Total, activeBefore.Total, activeAfter.Total)
	}

	missingID := task.TaskID(999999)
	if _, err := sched.SetTaskCategory(ctx, task.TaskID(0), algebraic.Some(movies)); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("SetTaskCategory(zero id) = %v, want ErrNotFound", err)
	}
	if _, err := sched.SetTaskCategory(ctx, missingID, algebraic.Some(movies)); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("SetTaskCategory(missing id) = %v, want ErrNotFound", err)
	}
	if _, err := sched.SetTaskCategory(ctx, missingID, algebraic.Some(mustSchedCat(t, "ghost"))); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("SetTaskCategory(missing cat) = %v, want ErrNotFound", err)
	}
	if _, err := sched.SetTaskCategory(ctx, missingID, algebraic.Some(algebraic.Zero[task.CategoryName]())); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("SetTaskCategory(zero cat) = %v, want ErrInvalidOption", err)
	}

	if err := sched.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.SetTaskCategory(ctx, missingID, algebraic.None[task.CategoryName]()); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("SetTaskCategory(closed) = %v, want ErrSchedulerClosed", err)
	}
}

func TestScheduler_TaskTaxonomyGuardsFinalizingAndPendingDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		assertTaxonomyRejectedDuringFinalizing(t)
		assertTaxonomyRejectedDuringPendingFileDelete(t)
	})
}

func assertTaxonomyRejectedDuringFinalizing(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSynctestClock(time.Date(2026, 7, 3, 11, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")
	entered, release := installOpenWriteGate(fs)

	eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
	eng.setPayload("https://cdn.example/fin.bin", []byte("finalizing-taxonomy-guard"))

	sched := mustNewScheduler(t, scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(43),
		Engines:          []ports.ProtocolEngine{eng},
		DefaultTargetDir: targetDir,
		DefaultTempDir:   algebraic.Some(tempDir),
	})
	defer func() { _ = sched.Shutdown(ctx) }()

	cat := mustSchedCat(t, "movies")
	tag := mustSchedTag(t, "4k")
	if _, err := sched.CreateCategory(ctx, cat, option.CategoryOptions{}); err != nil {
		t.Fatal(err)
	}
	tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://cdn.example/fin.bin"}})
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	synctest.Wait()

	assertTaxonomyMutatorsReturnErr(t, ctx, sched, tk.ID, cat, tag, scheduler.ErrNotInterruptible, "finalizing")
	close(release)
	waitForTaskState(t, sched, tk.ID, task.StateCompleted)
}

func assertTaxonomyRejectedDuringPendingFileDelete(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 7, 3, 11, 30, 0, 0, time.UTC)
	clk := sim.NewSynctestClock(t0)
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	targetDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
	if err := fs.EnsureRoot(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := mustDest(t, "del.bin", pathalg.LocalPathFlavorPOSIX)
	if err := fs.WithRoot(targetDir, func(root ports.RootHandle) error {
		return root.AtomicReplace(rel, []byte("delete-me"), 0o644)
	}); err != nil {
		t.Fatal(err)
	}

	rmEntered := make(chan struct{})
	releaseRm := make(chan struct{})
	var rmOnce sync.Once
	fs.SetFaultHook(func(op sim.FSOp, _ pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
		if op == sim.FSOpRemove {
			rmOnce.Do(func() { close(rmEntered) })
			<-releaseRm
		}
		return nil
	})

	tk := makeSeededTask(t, 201, task.StateCompleted, targetDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)
	tk.CompletedAt = algebraic.Some(t0)
	tk.Files = []task.TaskFile{{Index: 0, RelPath: rel, Length: 9, CompletedLength: 9, Selected: true}}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	sched := mustNewScheduler(t, scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(44),
		Engines:          []ports.ProtocolEngine{newControlledEngine(task.ProtocolHTTP, fs, clk)},
		DefaultTargetDir: targetDir,
	})
	defer func() { _ = sched.Shutdown(ctx) }()
	if err := sched.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}

	cat := mustSchedCat(t, "movies")
	tag := mustSchedTag(t, "4k")
	if _, err := sched.CreateCategory(ctx, cat, option.CategoryOptions{}); err != nil {
		t.Fatal(err)
	}

	rmDone := make(chan error, 1)
	n := spawnTest(t, func(ctx context.Context) error {
		_, err := sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{DeleteFiles: true})
		rmDone <- err
		return nil
	})
	<-rmEntered
	synctest.Wait()

	assertTaxonomyMutatorsReturnErr(t, ctx, sched, tk.ID, cat, tag, scheduler.ErrIllegalState, "pendingFileDeletes")
	close(releaseRm)
	if err := <-rmDone; err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertTaxonomyMutatorsReturnErr(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	id task.TaskID,
	cat task.CategoryName,
	tag task.TagName,
	wantErr error,
	label string,
) {
	t.Helper()
	if _, err := sched.SetTaskCategory(ctx, id, algebraic.Some(cat)); !errors.Is(err, wantErr) {
		t.Fatalf("SetTaskCategory(%s) = %v, want %v", label, err, wantErr)
	}
	if _, err := sched.SetTaskTags(ctx, id, []task.TagName{tag}); !errors.Is(err, wantErr) {
		t.Fatalf("SetTaskTags(%s) = %v, want %v", label, err, wantErr)
	}
	if _, err := sched.AddTaskTags(ctx, id, []task.TagName{tag}); !errors.Is(err, wantErr) {
		t.Fatalf("AddTaskTags(%s) = %v, want %v", label, err, wantErr)
	}
	if _, err := sched.RemoveTaskTags(ctx, id, []task.TagName{tag}); !errors.Is(err, wantErr) {
		t.Fatalf("RemoveTaskTags(%s) = %v, want %v", label, err, wantErr)
	}
}

func TestScheduler_TaskTagsSetAddRemoveLiveAndTerminal(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		tComp := makeSeededTask(t, 301, task.StateCompleted, baseDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)
		tComp.CompletedAt = algebraic.Some(t0)
		if err := repo.CreateTask(ctx, tComp); err != nil {
			t.Fatal(err)
		}

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(45),
			Engines:          []ports.ProtocolEngine{newControlledEngine(task.ProtocolHTTP, fs, clk)},
			DefaultTargetDir: baseDir,
		})
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}

		live, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:   []string{"https://cdn.example/live.bin"},
			Paused: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		assertTagMutationsOnTask(t, ctx, repo, sched, live.ID, false)
		assertTagMutationsOnTask(t, ctx, repo, sched, tComp.ID, true)
		assertTagMutationValidationAndClosed(t, ctx, sched, live.ID)
	})
}

func assertTagMutationsOnTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	sched *scheduler.Scheduler,
	id task.TaskID,
	isTerminal bool,
) {
	t.Helper()
	t4k := mustSchedTag(t, "4k")
	tHDR := mustSchedTag(t, "hdr")
	tPT := mustSchedTag(t, "pt")
	tGhost := mustSchedTag(t, "ghost")

	got, err := sched.SetTaskTags(ctx, id, []task.TagName{tPT, t4k, tPT})
	if err != nil || !slices.Equal(got.Tags, []task.TagName{t4k, tPT}) {
		t.Fatalf("SetTaskTags = (%v, %v)", got, err)
	}
	got, err = sched.AddTaskTags(ctx, id, []task.TagName{tHDR, t4k})
	if err != nil || !slices.Equal(got.Tags, []task.TagName{t4k, tHDR, tPT}) {
		t.Fatalf("AddTaskTags = (%v, %v)", got, err)
	}
	got, err = sched.RemoveTaskTags(ctx, id, []task.TagName{tHDR, tGhost, tHDR})
	if err != nil || !slices.Equal(got.Tags, []task.TagName{t4k, tPT}) {
		t.Fatalf("RemoveTaskTags = (%v, %v)", got, err)
	}

	all64 := makeManyTags(t, task.MaxTagsPerTask)
	if _, err := sched.SetTaskTags(ctx, id, all64); err != nil {
		t.Fatalf("SetTaskTags(64): %v", err)
	}
	if _, err := sched.AddTaskTags(ctx, id, []task.TagName{all64[0]}); err != nil {
		t.Fatalf("AddTaskTags(idempotent 64th): %v", err)
	}
	tag65 := mustSchedTag(t, "tag-overflow-65")
	if _, err := sched.AddTaskTags(ctx, id, []task.TagName{tag65}); !errors.Is(err, scheduler.ErrInvalidOption) || !errors.Is(err, task.ErrTooManyTags) {
		t.Fatalf("AddTaskTags(65th) = %v, want ErrInvalidOption+ErrTooManyTags", err)
	}

	got, err = sched.SetTaskTags(ctx, id, nil)
	if err != nil || len(got.Tags) != 0 {
		t.Fatalf("SetTaskTags(nil) = (%v, %v)", got, err)
	}
	stored, err := repo.GetTask(ctx, id)
	if err != nil || len(stored.Tags) != 0 {
		t.Fatalf("repo tags after clear = (%+v, %v)", stored, err)
	}
	if isTerminal {
		waiting, _ := sched.SearchTasks(ctx, scheduler.TaskFilter{States: []task.TaskStateKind{task.StatePending, task.StatePaused}})
		for _, w := range waiting.Items {
			if w.ID == id {
				t.Fatalf("terminal task %s leaked into waiting search", id)
			}
		}
	}
}

func assertTagMutationValidationAndClosed(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, id task.TaskID) {
	t.Helper()
	zeroTag := algebraic.Zero[task.TagName]()
	validTag := mustSchedTag(t, "ok")
	missingID := task.TaskID(888888)

	if _, err := sched.AddTaskTags(ctx, id, nil); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("AddTaskTags(nil) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.RemoveTaskTags(ctx, id, nil); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("RemoveTaskTags(nil) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.SetTaskTags(ctx, id, []task.TagName{zeroTag}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("SetTaskTags(zero) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.AddTaskTags(ctx, id, []task.TagName{zeroTag}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("AddTaskTags(zero) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.RemoveTaskTags(ctx, id, []task.TagName{zeroTag}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("RemoveTaskTags(zero) = %v, want ErrInvalidOption", err)
	}
	if _, err := sched.SetTaskTags(ctx, task.TaskID(0), []task.TagName{validTag}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("SetTaskTags(zero id) = %v, want ErrNotFound", err)
	}
	if _, err := sched.AddTaskTags(ctx, missingID, []task.TagName{validTag}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("AddTaskTags(missing id) = %v, want ErrNotFound", err)
	}

	if err := sched.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.SetTaskTags(ctx, id, nil); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("SetTaskTags(closed) = %v, want ErrSchedulerClosed", err)
	}
}

func TestScheduler_PatchOptionsPreservesDirsWithPartialProgress(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 3, 13, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
		origTarget := mustDir(t, "/downloads/movies", pathalg.LocalPathFlavorPOSIX)
		origTemp := mustDir(t, "/tmp/orig", pathalg.LocalPathFlavorPOSIX)
		movies := mustSchedCat(t, "movies")

		if err := repo.CreateCategory(ctx, &task.Category{
			Name:      movies,
			Options:   option.CategoryOptions{Dir: algebraic.Some("movies"), TempDir: algebraic.Some("/tmp/orig")},
			CreatedAt: t0,
			UpdatedAt: t0,
		}); err != nil {
			t.Fatal(err)
		}
		tPartial := makeSeededTask(t, 401, task.StatePaused, origTarget, algebraic.Some(movies), option.TaskOptions{}, t0)
		tPartial.TempDir = algebraic.Some(origTemp)
		tPartial.Progress.CompletedLength = 512

		tCompleted := makeSeededTask(t, 402, task.StatePaused, origTarget, algebraic.Some(movies), option.TaskOptions{}, t0)
		tCompleted.TempDir = algebraic.Some(origTemp)
		tCompleted.CompletedAt = algebraic.Some(t0)

		for _, tk := range []*task.Task{tPartial, tCompleted} {
			if err := repo.CreateTask(ctx, tk); err != nil {
				t.Fatal(err)
			}
		}

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(46),
			Engines:          []ports.ProtocolEngine{newControlledEngine(task.ProtocolHTTP, fs, clk)},
			DefaultTargetDir: baseDir,
		})
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}

		if _, err := sched.UpdateCategory(ctx, movies, option.CategoryOptions{
			Dir:     algebraic.Some("movies/v2"),
			TempDir: algebraic.Some("/tmp/v2"),
		}); err != nil {
			t.Fatal(err)
		}

		assertPatchOptionsDirPreservationAndOverride(t, ctx, sched, tPartial.ID, tCompleted.ID)
	})
}

func assertPatchOptionsDirPreservationAndOverride(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	partialID, completedID task.TaskID,
) {
	t.Helper()
	for _, id := range []task.TaskID{partialID, completedID} {
		if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{
			MaxDownloadLimit: algebraic.SetPatch(mustRate(t, 4<<20)),
		}); err != nil {
			t.Fatalf("PatchOptions(limit on %s): %v", id, err)
		}
		got, _ := sched.GetTask(ctx, id)
		if got.TargetDir.Raw() != "/downloads/movies" || got.TempDir.OrElse(algebraic.Zero[pathalg.LocalDir]()).Raw() != "/tmp/orig" {
			t.Fatalf("non-path PatchOptions relocated dirs on %s: target=%q temp=%v", id, got.TargetDir.Raw(), got.TempDir)
		}
	}

	if err := sched.PatchOptions(ctx, partialID, option.TaskOptionsPatch{
		Dir: algebraic.SetPatch("/explicit/dir"),
	}); err != nil {
		t.Fatalf("PatchOptions(explicit Dir): %v", err)
	}
	got, _ := sched.GetTask(ctx, partialID)
	if got.TargetDir.Raw() != "/explicit/dir" || got.TempDir.OrElse(algebraic.Zero[pathalg.LocalDir]()).Raw() != "/tmp/orig" {
		t.Fatalf("explicit Dir PatchOptions: target=%q temp=%v", got.TargetDir.Raw(), got.TempDir)
	}
	if err := sched.PatchOptions(ctx, partialID, option.TaskOptionsPatch{
		Dir: algebraic.ClearPatch[string](),
	}); err != nil {
		t.Fatalf("PatchOptions(clear Dir): %v", err)
	}
	gotCleared, _ := sched.GetTask(ctx, partialID)
	if gotCleared.TargetDir.Raw() != "/downloads/movies/v2" || gotCleared.Options.Dir.IsSome() {
		t.Fatalf("clear Dir PatchOptions: target=%q opt=%v", gotCleared.TargetDir.Raw(), gotCleared.Options.Dir)
	}
}

func TestScheduler_SearchTasksTaxonomyAndQuery(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 7, 3, 14, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(t0)
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		movies := mustSchedCat(t, "movies/4k")
		anime := mustSchedCat(t, "anime")
		seedSearchTaxonomyFixture(t, ctx, repo, baseDir, t0, movies, anime)

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(47),
			Engines:          []ports.ProtocolEngine{newControlledEngine(task.ProtocolHTTP, fs, clk)},
			DefaultTargetDir: baseDir,
		})
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}

		assertSearchTaxonomyFilters(t, ctx, sched, movies, anime)
		assertSearchTaxonomyQueryAndValidation(t, ctx, sched, movies)
	})
}

func seedSearchTaxonomyFixture(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	baseDir pathalg.LocalDir,
	t0 time.Time,
	movies, anime task.CategoryName,
) {
	t.Helper()
	t4k := mustSchedTag(t, "4k")
	tHDR := mustSchedTag(t, "hdr")
	tPT := mustSchedTag(t, "pt")

	for _, c := range []task.CategoryName{movies, anime} {
		if err := repo.CreateCategory(ctx, &task.Category{Name: c, CreatedAt: t0, UpdatedAt: t0}); err != nil {
			t.Fatal(err)
		}
	}

	t1 := makeSeededTask(t, 501, task.StatePaused, baseDir, algebraic.Some(movies), option.TaskOptions{}, t0)
	t1.Name = "dune.mkv"
	t1.URIs = []string{"https://secretuser:secretpass@cdn.example/dune.mkv?token=s3cr3t"}
	t1.Tags = []task.TagName{t4k, tHDR}
	t2 := makeSeededTask(t, 502, task.StateCompleted, baseDir, algebraic.Some(movies), option.TaskOptions{}, t0)
	t2.Name = "matrix.mkv"
	t2.CompletedAt = algebraic.Some(t0)
	t2.Tags = []task.TagName{t4k}
	t3 := makeSeededTask(t, 503, task.StatePaused, baseDir, algebraic.Some(anime), option.TaskOptions{}, t0)
	t3.Name = "eva.mkv"
	t3.Tags = []task.TagName{tHDR, tPT}
	t4 := makeSeededTask(t, 504, task.StateError, baseDir, algebraic.None[task.CategoryName](), option.TaskOptions{}, t0)
	t4.Name = "orphan.iso"
	t4.ErrorKind = task.ErrorUnknown

	for _, tk := range []*task.Task{t1, t2, t3, t4} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
}

func assertSearchTaxonomyFilters(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, movies, anime task.CategoryName) {
	t.Helper()
	t4k := mustSchedTag(t, "4k")
	tHDR := mustSchedTag(t, "hdr")

	assertSearchIDs := func(label string, filter scheduler.TaskFilter, wantTotal int, wantIDs []task.TaskID) {
		t.Helper()
		res, err := sched.SearchTasks(ctx, filter)
		if err != nil {
			t.Fatalf("SearchTasks(%s): %v", label, err)
		}
		gotIDs := make([]task.TaskID, len(res.Items))
		for i, item := range res.Items {
			gotIDs[i] = item.ID
		}
		if res.Total != wantTotal || !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("SearchTasks(%s) = (total=%d ids=%v), want (total=%d ids=%v)", label, res.Total, gotIDs, wantTotal, wantIDs)
		}
	}

	assertSearchIDs("category=movies", scheduler.TaskFilter{Category: algebraic.Some(movies)}, 2, []task.TaskID{501, 502})
	assertSearchIDs("category=anime", scheduler.TaskFilter{Category: algebraic.Some(anime)}, 1, []task.TaskID{503})
	assertSearchIDs("uncategorized", scheduler.TaskFilter{Uncategorized: true}, 1, []task.TaskID{504})
	assertSearchIDs("tag=4k", scheduler.TaskFilter{Tags: []task.TagName{t4k}}, 2, []task.TaskID{501, 502})
	assertSearchIDs("tags=4k+hdr(AND)", scheduler.TaskFilter{Tags: []task.TagName{t4k, tHDR}}, 1, []task.TaskID{501})
	assertSearchIDs("untagged", scheduler.TaskFilter{Untagged: true}, 1, []task.TaskID{504})
	assertSearchIDs("category+state+page", scheduler.TaskFilter{
		Category: algebraic.Some(movies),
		States:   []task.TaskStateKind{task.StatePaused, task.StateCompleted},
		Offset:   1,
		Limit:    1,
	}, 2, []task.TaskID{502})
}

func assertSearchTaxonomyQueryAndValidation(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, movies task.CategoryName) {
	t.Helper()
	t4k := mustSchedTag(t, "4k")

	resCat, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: "MOVIES/4K"})
	if err != nil || resCat.Total != 2 {
		t.Fatalf("SearchTasks(Query=MOVIES/4K) = (%+v, %v), want total=2", resCat, err)
	}
	resTag, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: "HDR"})
	if err != nil || resTag.Total != 2 {
		t.Fatalf("SearchTasks(Query=HDR) = (%+v, %v), want total=2", resTag, err)
	}
	for _, secret := range []string{"secretpass", "s3cr3t"} {
		resSecret, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: secret})
		if err != nil || resSecret.Total != 0 {
			t.Fatalf("SearchTasks(Query=%q) leaked credentials: (%+v, %v)", secret, resSecret, err)
		}
	}

	invalidFilters := []scheduler.TaskFilter{
		{Category: algebraic.Some(movies), Uncategorized: true},
		{Category: algebraic.Some(algebraic.Zero[task.CategoryName]())},
		{Tags: []task.TagName{t4k}, Untagged: true},
		{Tags: []task.TagName{algebraic.Zero[task.TagName]()}},
	}
	for i, f := range invalidFilters {
		if _, err := sched.SearchTasks(ctx, f); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("SearchTasks(invalid[%d]) = %v, want ErrInvalidOption", i, err)
		}
	}
}

func TestScheduler_HookEventPopulatesCategoryAndTags(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 3, 15, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()
		hooks, err := sim.NewSimHookDispatcher(clk)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = hooks.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.setPayload("https://cdn.example/hook.bin", []byte("hook-body"))
		baseDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(49),
			Engines:          []ports.ProtocolEngine{eng},
			Hooks:            hooks,
			DefaultTargetDir: baseDir,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		movies := mustSchedCat(t, "movies")
		t4k := mustSchedTag(t, "4k")
		tHDR := mustSchedTag(t, "hdr")
		if _, err := sched.CreateCategory(ctx, movies, option.CategoryOptions{}); err != nil {
			t.Fatal(err)
		}
		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:     []string{"https://cdn.example/hook.bin"},
			Category: algebraic.Some(movies),
			Tags:     []task.TagName{tHDR, t4k},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitForTaskState(t, sched, tk.ID, task.StateCompleted)
		if err := hooks.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		delivered := hooks.DeliveredEvents()
		if len(delivered) == 0 {
			t.Fatal("expected at least one HookEvent delivered")
		}
		for _, ev := range delivered {
			if ev.TaskID != tk.ID {
				continue
			}
			if !ev.Category.OrElse(algebraic.Zero[task.CategoryName]()).Equal(movies) || !slices.Equal(ev.Tags, []task.TagName{t4k, tHDR}) {
				t.Fatalf("HookEvent(%s) taxonomy = (cat=%v tags=%v), want (movies, [4k hdr])", ev.Hook, ev.Category, ev.Tags)
			}
		}
	})
}
