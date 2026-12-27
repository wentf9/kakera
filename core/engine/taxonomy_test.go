package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func mustEngineCat(t *testing.T, raw string) task.CategoryName {
	t.Helper()
	name, err := task.ParseCategoryName(raw)
	if err != nil {
		t.Fatalf("ParseCategoryName(%q): %v", raw, err)
	}
	return name
}

func mustEngineTag(t *testing.T, raw string) task.TagName {
	t.Helper()
	name, err := task.ParseTagName(raw)
	if err != nil {
		t.Fatalf("ParseTagName(%q): %v", raw, err)
	}
	return name
}

func TestEngine_TaxonomyFacadesCRUDAndTaskOperations(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 3101)
		defer func() {
			_ = h.hooks.Close()
			_ = h.repo.Close()
		}()

		cfg := h.baseConfig()
		cfg.OfflineImport = true
		cfg.RangeFetcher = nil
		cfg.DiskSinkFactory = nil
		cfg.Hooks = nil
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()
		if err := eng.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		assertCategoriesFacadeCRUD(t, ctx, eng)
		assertTagsAndTasksTaxonomyOps(t, ctx, eng)

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		assertClosedTaxonomyFacadesFailClosed(t, ctx, eng)
	})
}

func assertCategoriesFacadeCRUD(t *testing.T, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	cats := eng.Categories()
	if !cats.IsValid() {
		t.Fatal("CategoriesFacade must be valid")
	}
	if empty, err := cats.List(ctx); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty List = (%#v, %v), want non-nil empty slice", empty, err)
	}

	movies := mustEngineCat(t, "movies/4k")
	anime := mustEngineCat(t, "anime")
	created, err := cats.Create(ctx, engine.CreateCategoryRequest{
		Name: movies,
		Options: option.CategoryOptionLayer{
			Dir:              algebraic.Some("movies/4k"),
			MaxDownloadLimit: algebraic.Some(mustRate(t, 5<<20)),
		},
	})
	if err != nil || !created.Category.Name.Equal(movies) || created.TaskCount != 0 {
		t.Fatalf("Create(movies) = (%+v, %v)", created, err)
	}
	if _, err := cats.Create(ctx, engine.CreateCategoryRequest{Name: movies}); !errors.Is(err, engine.ErrCategoryExists) {
		t.Fatalf("duplicate Create = %v, want ErrCategoryExists", err)
	}
	if _, err := cats.Create(ctx, engine.CreateCategoryRequest{Name: anime}); err != nil {
		t.Fatalf("Create(anime): %v", err)
	}

	cpSum := created.Clone()
	cpSum.Category.Options.Dir = algebraic.Some("/mutated")
	if created.Category.Options.Dir.OrElse("") != "movies/4k" {
		t.Fatal("CategorySummary.Clone mutated original")
	}
	patch := engine.CategoryOptionPatch{
		Layer:     option.CategoryOptionLayer{MaxUploadLimit: algebraic.Some(mustRate(t, 1<<20))},
		ClearKeys: []string{"max-download-limit"},
	}
	cpPatch := patch.Clone()
	cpPatch.ClearKeys[0] = "dir"
	if patch.ClearKeys[0] != "max-download-limit" {
		t.Fatal("CategoryOptionPatch.Clone aliased ClearKeys")
	}

	patched, err := cats.Patch(ctx, movies, patch)
	if err != nil || patched.Category.Options.MaxDownloadLimit.IsSome() ||
		patched.Category.Options.MaxUploadLimit.OrElse(algebraic.Zero[option.ByteRate]()).BytesPerSec() != 1<<20 ||
		patched.Category.Options.Dir.OrElse("") != "movies/4k" {
		t.Fatalf("Patch(movies) = (%+v, %v)", patched, err)
	}

	updated, err := cats.Update(ctx, anime, option.CategoryOptionLayer{Dir: algebraic.Some("anime")})
	if err != nil || updated.Category.Options.Dir.OrElse("") != "anime" {
		t.Fatalf("Update(anime) = (%+v, %v)", updated, err)
	}

	got, err := cats.Get(ctx, movies)
	if err != nil || !got.Category.Name.Equal(movies) {
		t.Fatalf("Get(movies) = (%+v, %v)", got, err)
	}
	listed, err := cats.List(ctx)
	if err != nil || len(listed) != 2 || !listed[0].Category.Name.Equal(anime) || !listed[1].Category.Name.Equal(movies) {
		t.Fatalf("List = (%+v, %v)", listed, err)
	}
	if aff, err := cats.Delete(ctx, anime); err != nil || aff != 0 {
		t.Fatalf("Delete(anime) = (%d, %v)", aff, err)
	}
	if _, err := cats.Get(ctx, anime); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("Get(deleted anime) = %v, want ErrNotFound", err)
	}
}

func assertTagsAndTasksTaxonomyOps(t *testing.T, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	movies := mustEngineCat(t, "movies/4k")
	t4k := mustEngineTag(t, "4k")
	tHDR := mustEngineTag(t, "hdr")
	tPT := mustEngineTag(t, "pt")

	tags := eng.Tags()
	if !tags.IsValid() {
		t.Fatal("TagsFacade must be valid")
	}
	if empty, err := tags.List(ctx); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty Tags.List = (%#v, %v)", empty, err)
	}
	createdTags, err := tags.Create(ctx, []task.TagName{tPT, t4k})
	if err != nil || len(createdTags) != 2 {
		t.Fatalf("Tags.Create = (%+v, %v)", createdTags, err)
	}

	t1, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:     []string{"https://cdn.example/film.mkv"},
		Category: algebraic.Some(movies),
		Tags:     []task.TagName{tPT, t4k},
		Paused:   true,
	})
	if err != nil || t1.TargetDir.Raw() != "/downloads/movies/4k" || !slices.Equal(t1.Tags, []task.TagName{t4k, tPT}) {
		t.Fatalf("AddURI(taxonomy) = (%+v, %v)", t1, err)
	}

	t2, err := eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
		MetaBlob: buildEngineTestTorrent("pack.mkv", 2048),
		Category: algebraic.Some(movies),
		Tags:     []task.TagName{tHDR},
		Paused:   true,
	})
	if err != nil || t2.TargetDir.Raw() != "/downloads/movies/4k" || !slices.Equal(t2.Tags, []task.TagName{tHDR}) {
		t.Fatalf("AddTorrent(taxonomy) = (%+v, %v)", t2, err)
	}

	assertTaskTaxonomyMutationsAndSearch(t, ctx, eng, t1.GID, t2.GID, movies, t4k, tHDR, tPT)
}

func assertTaskTaxonomyMutationsAndSearch(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	gid1, gid2 task.GID,
	movies task.CategoryName,
	t4k, tHDR, tPT task.TagName,
) {
	t.Helper()
	got, err := eng.Tasks().AddTags(ctx, gid1, []task.TagName{tHDR})
	if err != nil || !slices.Equal(got.Tags, []task.TagName{t4k, tHDR, tPT}) {
		t.Fatalf("AddTags = (%+v, %v)", got, err)
	}
	got, err = eng.Tasks().RemoveTags(ctx, gid1, []task.TagName{tPT})
	if err != nil || !slices.Equal(got.Tags, []task.TagName{t4k, tHDR}) {
		t.Fatalf("RemoveTags = (%+v, %v)", got, err)
	}
	got, err = eng.Tasks().SetTags(ctx, gid2, nil)
	if err != nil || len(got.Tags) != 0 {
		t.Fatalf("SetTags(nil) = (%+v, %v)", got, err)
	}
	got, err = eng.Tasks().SetCategory(ctx, gid2, algebraic.None[task.CategoryName]())
	if err != nil || got.Category.IsSome() || got.TargetDir.Raw() != "/downloads" {
		t.Fatalf("SetCategory(None) = (%+v, %v)", got, err)
	}

	resCat, err := eng.Tasks().Search(ctx, engine.TaskFilter{Category: algebraic.Some(movies)})
	if err != nil || resCat.Total != 1 || resCat.Items[0].GID != gid1 {
		t.Fatalf("Search(movies) = (%+v, %v)", resCat, err)
	}
	resUncat, err := eng.Tasks().Search(ctx, engine.TaskFilter{Uncategorized: true, Untagged: true})
	if err != nil || resUncat.Total != 1 || resUncat.Items[0].GID != gid2 {
		t.Fatalf("Search(uncat+untagged) = (%+v, %v)", resUncat, err)
	}
	resTags, err := eng.Tasks().Search(ctx, engine.TaskFilter{Tags: []task.TagName{t4k, tHDR}})
	if err != nil || resTags.Total != 1 || resTags.Items[0].GID != gid1 {
		t.Fatalf("Search(4k+hdr) = (%+v, %v)", resTags, err)
	}

	if aff, err := eng.Tags().Delete(ctx, t4k); err != nil || aff != 1 {
		t.Fatalf("Tags.Delete(4k) = (%d, %v)", aff, err)
	}

	zeroGID := algebraic.Zero[task.GID]()
	if _, err := eng.Tasks().SetCategory(ctx, zeroGID, algebraic.None[task.CategoryName]()); !errors.Is(err, engine.ErrInvalidGID) {
		t.Fatalf("SetCategory(zero gid) = %v, want ErrInvalidGID", err)
	}
	if _, err := eng.Tasks().SetTags(ctx, zeroGID, nil); !errors.Is(err, engine.ErrInvalidGID) {
		t.Fatalf("SetTags(zero gid) = %v, want ErrInvalidGID", err)
	}
	if _, err := eng.Tasks().AddTags(ctx, zeroGID, []task.TagName{tHDR}); !errors.Is(err, engine.ErrInvalidGID) {
		t.Fatalf("AddTags(zero gid) = %v, want ErrInvalidGID", err)
	}
	if _, err := eng.Tasks().RemoveTags(ctx, zeroGID, []task.TagName{tHDR}); !errors.Is(err, engine.ErrInvalidGID) {
		t.Fatalf("RemoveTags(zero gid) = %v, want ErrInvalidGID", err)
	}
}

func TestEngine_ZeroAndNilTaxonomyFacadesFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := context.Background()
	var zeroEng engine.Engine
	var nilEng *engine.Engine
	cat := mustEngineCat(t, "movies")
	tag := mustEngineTag(t, "4k")
	validGID, _ := task.GIDFromTaskID(task.TaskID(1))

	for _, e := range []*engine.Engine{&zeroEng, nilEng} {
		if e.Categories().IsValid() || e.Tags().IsValid() {
			t.Fatal("invalid engine facades must report IsValid() == false")
		}
		assertClosedTaxonomyFacadesFailClosed(t, ctx, e)
	}

	var zeroCats engine.CategoriesFacade
	var zeroTags engine.TagsFacade
	if _, err := zeroCats.Create(ctx, engine.CreateCategoryRequest{Name: cat}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero CategoriesFacade.Create = %v", err)
	}
	if _, err := zeroTags.Create(ctx, []task.TagName{tag}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero TagsFacade.Create = %v", err)
	}
	if _, err := zeroEng.Tasks().SetCategory(ctx, validGID, algebraic.Some(cat)); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero TasksFacade.SetCategory = %v", err)
	}
}

func assertClosedTaxonomyFacadesFailClosed(t *testing.T, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	cat := mustEngineCat(t, "movies")
	tag := mustEngineTag(t, "4k")
	gid, _ := task.GIDFromTaskID(task.TaskID(1))

	if _, err := eng.Categories().Create(ctx, engine.CreateCategoryRequest{Name: cat}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Categories.Create = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Categories().Get(ctx, cat); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Categories.Get = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Categories().List(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Categories.List = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Categories().Update(ctx, cat, option.CategoryOptionLayer{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Categories.Update = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Categories().Patch(ctx, cat, engine.CategoryOptionPatch{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Categories.Patch = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Categories().Delete(ctx, cat); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Categories.Delete = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Tags().Create(ctx, []task.TagName{tag}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Tags.Create = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Tags().List(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Tags.List = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Tags().Delete(ctx, tag); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Tags.Delete = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Tasks().SetCategory(ctx, gid, algebraic.Some(cat)); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Tasks.SetCategory = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Tasks().SetTags(ctx, gid, []task.TagName{tag}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Tasks.SetTags = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Tasks().AddTags(ctx, gid, []task.TagName{tag}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Tasks.AddTags = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Tasks().RemoveTags(ctx, gid, []task.TagName{tag}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("Tasks.RemoveTags = %v, want ErrEngineClosed", err)
	}
}

func TestEngine_EndToEndHookDispatchCarriesCategoryAndTags(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 3102)
		defer func() { _ = h.repo.Close() }()

		const uri = "https://cdn.example.com/videos/clip.bin"
		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			Body:         []byte("taxonomy-hook-payload"),
			AcceptRanges: true,
			ETag:         `"etag-tax"`,
		})

		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()
		if err := eng.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		movies := mustEngineCat(t, "movies/4k")
		t4k := mustEngineTag(t, "4k")
		tHDR := mustEngineTag(t, "hdr")
		if _, err := eng.Categories().Create(ctx, engine.CreateCategoryRequest{
			Name:    movies,
			Options: option.CategoryOptionLayer{Dir: algebraic.Some("movies/4k")},
		}); err != nil {
			t.Fatal(err)
		}

		tk, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:     []string{uri},
			Category: algebraic.Some(movies),
			Tags:     []task.TagName{tHDR, t4k},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		done := waitTaskState(t, eng, h.clk, tk.GID, task.StateCompleted)
		if done.TargetDir.Raw() != "/downloads/movies/4k" {
			t.Fatalf("completed TargetDir = %q, want /downloads/movies/4k", done.TargetDir.Raw())
		}
		if err := h.hooks.Flush(ctx); err != nil {
			t.Fatalf("hooks.Flush: %v", err)
		}

		delivered := h.hooks.DeliveredEvents()
		hasComplete := slices.ContainsFunc(delivered, func(ev ports.HookEvent) bool {
			return ev.Hook == fsm.HookComplete &&
				ev.GID == tk.GID &&
				ev.Category.OrElse(algebraic.Zero[task.CategoryName]()).Equal(movies) &&
				slices.Equal(ev.Tags, []task.TagName{t4k, tHDR})
		})
		if !hasComplete {
			t.Fatalf("expected HookComplete with category=movies/4k and tags=[4k hdr], got %+v", delivered)
		}
	})
}
