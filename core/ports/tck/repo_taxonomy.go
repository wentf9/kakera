package tck

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func mustCategory(t *testing.T, raw string) task.CategoryName {
	t.Helper()
	name, err := task.ParseCategoryName(raw)
	if err != nil {
		t.Fatalf("tck: ParseCategoryName(%q): %v", raw, err)
	}
	return name
}

func mustTag(t *testing.T, raw string) task.TagName {
	t.Helper()
	name, err := task.ParseTagName(raw)
	if err != nil {
		t.Fatalf("tck: ParseTagName(%q): %v", raw, err)
	}
	return name
}

func repoCategoriesCRUDAndIsolation(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	t0 := repoBaseTime()
	t1 := t0.Add(time.Hour)

	if list, err := repo.ListCategories(ctx); err != nil || len(list) != 0 {
		t.Fatalf("tck: empty ListCategories = (%v, %v), want empty", list, err)
	}
	if counts, err := repo.CountTasksByCategory(ctx); err != nil || len(counts) != 0 {
		t.Fatalf("tck: empty CountTasksByCategory = (%v, %v), want empty", counts, err)
	}

	catMovies := mustCategory(t, "movies/4k")
	catAnime := mustCategory(t, "anime")
	catTV := mustCategory(t, "tv")
	origHeaders := []string{"X-Cat: orig"}
	origPass := map[string]string{"enable-mmap": "true"}

	input := &task.Category{
		Name: catMovies,
		Options: option.CategoryOptionLayer{
			Dir:                algebraic.Some("movies/4k"),
			TempDir:            algebraic.Some("/downloads/tmp"),
			MaxDownloadLimit:   algebraic.Some(option.UnlimitedByteRate()),
			MaxUploadLimit:     algebraic.Some(mustRate(t, 512<<10)),
			SeedRatio:          algebraic.Some(0.0),
			SeedTime:           algebraic.Some(algebraic.ZeroDuration()),
			SequentialDownload: algebraic.Some(false),
			Header:             algebraic.Some(origHeaders),
			LegacyPassthrough:  origPass,
		},
		CreatedAt: t0,
		UpdatedAt: t0,
	}
	if err := repo.CreateCategory(ctx, input); err != nil {
		t.Fatalf("tck: CreateCategory(movies/4k): %v", err)
	}
	origHeaders[0] = "X-Cat: mutated"
	origPass["enable-mmap"] = "false"

	expectIs(t, "CreateCategory(duplicate)", repo.CreateCategory(ctx, input), ports.ErrCategoryExists)
	assertCategoryValidationRejections(t, ctx, repo, catMovies)

	for _, name := range []task.CategoryName{catTV, catAnime} {
		if err := repo.CreateCategory(ctx, &task.Category{Name: name, CreatedAt: t0, UpdatedAt: t0}); err != nil {
			t.Fatalf("tck: CreateCategory(%s): %v", name, err)
		}
	}

	got, err := repo.GetCategory(ctx, catMovies)
	if err != nil {
		t.Fatalf("tck: GetCategory(movies/4k): %v", err)
	}
	assertCategoryTriStateAndIsolation(t, ctx, repo, got, catMovies, t0)

	listed, err := repo.ListCategories(ctx)
	if err != nil || len(listed) != 3 ||
		!listed[0].Name.Equal(catAnime) || !listed[1].Name.Equal(catMovies) || !listed[2].Name.Equal(catTV) {
		t.Fatalf("tck: ListCategories order mismatch: %+v (err=%v)", listed, err)
	}

	upd := &task.Category{
		Name:      catMovies,
		Options:   option.CategoryOptionLayer{SeedRatio: algebraic.Some(2.0)},
		CreatedAt: t1.Add(time.Hour),
		UpdatedAt: t1,
	}
	if err := repo.UpdateCategory(ctx, upd); err != nil {
		t.Fatalf("tck: UpdateCategory(movies/4k): %v", err)
	}
	after, err := repo.GetCategory(ctx, catMovies)
	if err != nil {
		t.Fatalf("tck: GetCategory after UpdateCategory: %v", err)
	}
	if !after.CreatedAt.Equal(t0) || !after.UpdatedAt.Equal(t1) ||
		after.Options.SeedRatio.OrElse(-1) != 2.0 || after.Options.Dir.IsSome() {
		t.Fatalf("tck: UpdateCategory state mismatch: %+v", after)
	}
}

func assertCategoryTriStateAndIsolation(
	t *testing.T,
	ctx context.Context,
	repo ports.TaskRepo,
	got *task.Category,
	name task.CategoryName,
	wantTime time.Time,
) {
	t.Helper()
	if !got.Name.Equal(name) || got.Options.Dir.OrElse("") != "movies/4k" ||
		got.Options.TempDir.OrElse("") != "/downloads/tmp" ||
		!got.Options.MaxDownloadLimit.OrElse(mustRate(t, 1)).IsUnlimited() ||
		got.Options.MaxUploadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec() != 512<<10 ||
		got.Options.SeedRatio.OrElse(-1) != 0.0 ||
		got.Options.SeedTime.OrElse(algebraic.FromStdDuration(time.Second)).Std() != 0 ||
		got.Options.SequentialDownload.OrElse(true) ||
		got.Options.Referer.IsSome() ||
		!got.CreatedAt.Equal(wantTime) || !got.UpdatedAt.Equal(wantTime) {
		t.Fatalf("tck: GetCategory tri-state mismatch: %+v", got)
	}
	hdrs, ok := got.Options.Header.Get()
	if !ok || !slices.Equal(hdrs, []string{"X-Cat: orig"}) || got.Options.LegacyPassthrough["enable-mmap"] != "true" {
		t.Fatalf("tck: CreateCategory aliased caller input: hdr=%v pass=%v", hdrs, got.Options.LegacyPassthrough)
	}
	hdrs[0] = "X-Cat: caller-corrupt"
	got.Options.LegacyPassthrough["enable-mmap"] = "caller-corrupt"
	reloaded, err := repo.GetCategory(ctx, name)
	if err != nil {
		t.Fatalf("tck: reload GetCategory: %v", err)
	}
	if h2, _ := reloaded.Options.Header.Get(); !slices.Equal(h2, []string{"X-Cat: orig"}) ||
		reloaded.Options.LegacyPassthrough["enable-mmap"] != "true" {
		t.Fatalf("tck: GetCategory leaked internal storage: hdr=%v pass=%v", h2, reloaded.Options.LegacyPassthrough)
	}
}

func assertCategoryValidationRejections(t *testing.T, ctx context.Context, repo ports.TaskRepo, existing task.CategoryName) {
	t.Helper()
	expectIs(t, "CreateCategory(nil)", repo.CreateCategory(ctx, nil), ports.ErrInvalidArgument)
	expectIs(t, "CreateCategory(zero)", repo.CreateCategory(ctx, &task.Category{}), ports.ErrInvalidArgument)

	badLayers := []option.CategoryOptionLayer{
		{MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 1<<20))},
		{MaxOverallUploadLimit: algebraic.Some(mustRate(t, 1<<20))},
		{MaxConcurrentDownloads: algebraic.Some(4)},
		{Out: algebraic.Some("file.bin")},
		{Checksum: algebraic.Some(mustChecksum(t, "md5=0123456789abcdef0123456789abcdef"))},
		{SelectFile: algebraic.Some(mustSelection(t, "1"))},
		{SeedRatio: algebraic.Some(-1.0)},
	}
	badName := mustCategory(t, "invalid-scope")
	for _, layer := range badLayers {
		expectIs(t, "CreateCategory(bad scope/value)", repo.CreateCategory(ctx, &task.Category{Name: badName, Options: layer}), ports.ErrInvalidArgument)
		expectIs(t, "UpdateCategory(bad scope/value)", repo.UpdateCategory(ctx, &task.Category{Name: existing, Options: layer}), ports.ErrInvalidArgument)
	}

	missing := mustCategory(t, "does-not-exist")
	_, err := repo.GetCategory(ctx, algebraic.Zero[task.CategoryName]())
	expectIs(t, "GetCategory(zero)", err, ports.ErrInvalidArgument)
	_, err = repo.GetCategory(ctx, missing)
	expectIs(t, "GetCategory(missing)", err, ports.ErrNotFound)
	expectIs(t, "UpdateCategory(nil)", repo.UpdateCategory(ctx, nil), ports.ErrInvalidArgument)
	expectIs(t, "UpdateCategory(missing)", repo.UpdateCategory(ctx, &task.Category{Name: missing}), ports.ErrNotFound)
	_, err = repo.DeleteCategory(ctx, algebraic.Zero[task.CategoryName]())
	expectIs(t, "DeleteCategory(zero)", err, ports.ErrInvalidArgument)
	_, err = repo.DeleteCategory(ctx, missing)
	expectIs(t, "DeleteCategory(missing)", err, ports.ErrNotFound)
}

func repoCategoryFKCountsAndDeleteCascade(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	t0 := repoBaseTime()

	catMovies := mustCategory(t, "movies")
	catAnime := mustCategory(t, "anime")
	catEmpty := mustCategory(t, "empty")
	catGhost := mustCategory(t, "ghost")

	bad := makeSampleTask(t, 1, task.StatePending, 1, "https://example.com/1")
	bad.Category = algebraic.Some(catGhost)
	expectIs(t, "CreateTask(missing category)", repo.CreateTask(ctx, bad), ports.ErrNotFound)

	for _, c := range []task.CategoryName{catMovies, catAnime, catEmpty} {
		if err := repo.CreateCategory(ctx, &task.Category{Name: c, CreatedAt: t0, UpdatedAt: t0}); err != nil {
			t.Fatalf("tck: CreateCategory(%s): %v", c, err)
		}
	}

	t1 := makeSampleTask(t, 10, task.StateActive, 1, "https://example.com/10")
	t1.Category = algebraic.Some(catMovies)
	t2 := makeSampleTask(t, 11, task.StateCompleted, 2, "https://example.com/11")
	t2.CompletedAt = algebraic.Some(t0.Add(time.Minute))
	t2.Category = algebraic.Some(catMovies)
	t3 := makeSampleTask(t, 12, task.StateRemoved, 3, "https://example.com/12")
	t3.Category = algebraic.Some(catMovies)
	t4 := makeSampleTask(t, 13, task.StatePaused, 4, "https://example.com/13")
	t4.Category = algebraic.Some(catAnime)
	t5 := makeSampleTask(t, 14, task.StatePending, 5, "https://example.com/14")
	for _, tk := range []*task.Task{t1, t2, t3, t4, t5} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", tk.ID, err)
		}
	}

	badUpd := t4.Clone()
	badUpd.Category = algebraic.Some(catGhost)
	expectIs(t, "UpdateTask(missing category)", repo.UpdateTask(ctx, &badUpd), ports.ErrNotFound)

	counts, err := repo.CountTasksByCategory(ctx)
	if err != nil || len(counts) != 2 || counts[catMovies] != 3 || counts[catAnime] != 1 {
		t.Fatalf("tck: CountTasksByCategory = (%v, %v), want {movies:3, anime:1}", counts, err)
	}

	affected, err := repo.DeleteCategory(ctx, catMovies)
	if err != nil || affected != 3 {
		t.Fatalf("tck: DeleteCategory(movies) = (%d, %v), want (3, nil)", affected, err)
	}
	for _, id := range []task.TaskID{10, 11, 12} {
		got, err := repo.GetTask(ctx, id)
		if err != nil || got.Category.IsSome() {
			t.Fatalf("tck: task %d category after DeleteCategory = (%v, %v), want None", id, got.Category, err)
		}
	}
	if aff, err := repo.DeleteCategory(ctx, catEmpty); err != nil || aff != 0 {
		t.Fatalf("tck: DeleteCategory(empty) = (%d, %v), want (0, nil)", aff, err)
	}
	_, err = repo.DeleteCategory(ctx, catMovies)
	expectIs(t, "DeleteCategory(already deleted)", err, ports.ErrNotFound)
}

func repoTagsCRUDAutoRegisterAndCascade(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	t0 := repoBaseTime()
	t1 := t0.Add(time.Hour)

	if list, err := repo.ListTags(ctx); err != nil || len(list) != 0 {
		t.Fatalf("tck: empty ListTags = (%v, %v), want empty", list, err)
	}

	tag4k := mustTag(t, "4k")
	tagPT := mustTag(t, "pt")
	tagHDR := mustTag(t, "hdr")
	tagUnused := mustTag(t, "unused")

	expectIs(t, "EnsureTags(invalid)", repo.EnsureTags(ctx, []task.TagName{tag4k, algebraic.Zero[task.TagName]()}, t0), ports.ErrInvalidArgument)
	if list, err := repo.ListTags(ctx); err != nil || len(list) != 0 {
		t.Fatalf("tck: EnsureTags invalid leaked rows: %v %v", list, err)
	}
	if err := repo.EnsureTags(ctx, nil, t0); err != nil {
		t.Fatalf("tck: EnsureTags(nil): %v", err)
	}
	if err := repo.EnsureTags(ctx, []task.TagName{tagPT, tagUnused, tagPT}, t0); err != nil {
		t.Fatalf("tck: EnsureTags: %v", err)
	}
	if err := repo.EnsureTags(ctx, []task.TagName{tagPT}, t1); err != nil {
		t.Fatalf("tck: EnsureTags idempotent: %v", err)
	}

	tk1 := makeSampleTask(t, 20, task.StateActive, 1, "https://example.com/20")
	tk1.UpdatedAt = t1
	tk1.Tags = []task.TagName{tagPT, tag4k, tagHDR}
	if err := repo.CreateTask(ctx, tk1); err != nil {
		t.Fatalf("tck: CreateTask(20): %v", err)
	}
	tk1.Tags[0] = tagUnused
	got1, err := repo.GetTask(ctx, 20)
	if err != nil || !slices.Equal(got1.Tags, []task.TagName{tag4k, tagHDR, tagPT}) {
		t.Fatalf("tck: GetTask(20) tags = (%v, %v), want [4k hdr pt]", got1.Tags, err)
	}

	tk2 := makeSampleTask(t, 21, task.StateCompleted, 2, "https://example.com/21")
	tk2.CompletedAt = algebraic.Some(t1)
	tk2.UpdatedAt = t1
	tk2.Tags = []task.TagName{tag4k, tagPT}
	if err := repo.CreateTask(ctx, tk2); err != nil {
		t.Fatalf("tck: CreateTask(21): %v", err)
	}

	assertTCKTagSummaries(t, ctx, repo, []task.TagSummary{
		{Name: tag4k, TaskCount: 2, CreatedAt: t1},
		{Name: tagHDR, TaskCount: 1, CreatedAt: t1},
		{Name: tagPT, TaskCount: 2, CreatedAt: t0},
		{Name: tagUnused, TaskCount: 0, CreatedAt: t0},
	})

	upd := got1.Clone()
	upd.Tags = []task.TagName{tag4k}
	if err := repo.UpdateTask(ctx, &upd); err != nil {
		t.Fatalf("tck: UpdateTask(20): %v", err)
	}
	assertTCKTagSummaries(t, ctx, repo, []task.TagSummary{
		{Name: tag4k, TaskCount: 2, CreatedAt: t1},
		{Name: tagHDR, TaskCount: 0, CreatedAt: t1},
		{Name: tagPT, TaskCount: 1, CreatedAt: t0},
		{Name: tagUnused, TaskCount: 0, CreatedAt: t0},
	})

	affected, err := repo.DeleteTag(ctx, tag4k)
	if err != nil || affected != 2 {
		t.Fatalf("tck: DeleteTag(4k) = (%d, %v), want (2, nil)", affected, err)
	}
	_, err = repo.DeleteTag(ctx, tag4k)
	expectIs(t, "DeleteTag(missing)", err, ports.ErrNotFound)
	_, err = repo.DeleteTag(ctx, algebraic.Zero[task.TagName]())
	expectIs(t, "DeleteTag(zero)", err, ports.ErrInvalidArgument)
	if aff, err := repo.DeleteTag(ctx, tagUnused); err != nil || aff != 0 {
		t.Fatalf("tck: DeleteTag(unused) = (%d, %v), want (0, nil)", aff, err)
	}
	if gotAfter, err := repo.GetTask(ctx, 21); err != nil || !slices.Equal(gotAfter.Tags, []task.TagName{tagPT}) {
		t.Fatalf("tck: task 21 tags after DeleteTag(4k) = (%v, %v), want [pt]", gotAfter.Tags, err)
	}

	tk3 := makeSampleTask(t, 22, task.StatePending, 3, "https://example.com/22")
	tk3.Tags = []task.TagName{tagHDR}
	if err := repo.CreateTask(ctx, tk3); err != nil {
		t.Fatalf("tck: CreateTask(22): %v", err)
	}
	if err := repo.DeleteTask(ctx, 22); err != nil {
		t.Fatalf("tck: DeleteTask(22): %v", err)
	}
	if purged, err := repo.PurgeStopped(ctx); err != nil || purged != 1 {
		t.Fatalf("tck: PurgeStopped = (%d, %v), want (1, nil)", purged, err)
	}
	assertTCKTagSummaries(t, ctx, repo, []task.TagSummary{
		{Name: tagHDR, TaskCount: 0, CreatedAt: t1},
		{Name: tagPT, TaskCount: 0, CreatedAt: t0},
	})
}

func assertTCKTagSummaries(t *testing.T, ctx context.Context, repo ports.TaskRepo, want []task.TagSummary) {
	t.Helper()
	got, err := repo.ListTags(ctx)
	if err != nil || len(got) != len(want) {
		t.Fatalf("tck: ListTags = (%+v, %v), want %d tags", got, err, len(want))
	}
	for i, w := range want {
		if !got[i].Name.Equal(w.Name) || got[i].TaskCount != w.TaskCount || !got[i].CreatedAt.Equal(w.CreatedAt) {
			t.Fatalf("tck: ListTags[%d] = %+v, want %+v", i, got[i], w)
		}
	}
}

func repoListTasksTaxonomyFilters(t *testing.T, newRepo func(*testing.T) ports.TaskRepo) {
	ctx := context.Background()
	repo := openRepo(t, newRepo)
	t0 := repoBaseTime()

	catMovies := mustCategory(t, "movies/4k")
	catAnime := mustCategory(t, "anime")
	tag4k := mustTag(t, "4k")
	tagPT := mustTag(t, "pt")
	tagHDR := mustTag(t, "hdr")
	for _, c := range []task.CategoryName{catMovies, catAnime} {
		if err := repo.CreateCategory(ctx, &task.Category{Name: c, CreatedAt: t0, UpdatedAt: t0}); err != nil {
			t.Fatalf("tck: CreateCategory(%s): %v", c, err)
		}
	}

	seed := []struct {
		id    task.TaskID
		state task.TaskStateKind
		order int64
		cat   algebraic.Option[task.CategoryName]
		tags  []task.TagName
	}{
		{31, task.StatePending, 1, algebraic.Some(catMovies), []task.TagName{tag4k, tagPT}},
		{32, task.StateActive, 2, algebraic.Some(catMovies), []task.TagName{tag4k, tagPT, tagHDR}},
		{33, task.StatePaused, 3, algebraic.Some(catAnime), []task.TagName{tag4k}},
		{34, task.StatePending, 4, algebraic.None[task.CategoryName](), []task.TagName{tagPT}},
		{35, task.StateCompleted, 5, algebraic.None[task.CategoryName](), nil},
	}
	for _, s := range seed {
		tk := makeSampleTask(t, s.id, s.state, s.order, "https://example.com/filter")
		if s.state == task.StateCompleted {
			tk.CompletedAt = algebraic.Some(t0.Add(time.Duration(s.id) * time.Minute))
		}
		tk.Category = s.cat
		tk.Tags = s.tags
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("tck: CreateTask(%d): %v", s.id, err)
		}
	}

	queries := []struct {
		name string
		q    ports.TaskQuery
		want []task.TaskID
	}{
		{"category", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(catMovies)}, []task.TaskID{31, 32}},
		{"uncategorized", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Uncategorized: true}, []task.TaskID{34, 35}},
		{"single_tag", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k}}, []task.TaskID{31, 32, 33}},
		{"multi_tag_and", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k, tagPT}}, []task.TaskID{31, 32}},
		{"multi_tag_and_3", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k, tagPT, tagHDR}}, []task.TaskID{32}},
		{"untagged", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Untagged: true}, []task.TaskID{35}},
		{"combined_paginated", ports.TaskQuery{
			States:   []task.TaskStateKind{task.StatePending, task.StateActive},
			Category: algebraic.Some(catMovies),
			Tags:     []task.TagName{tag4k, tagPT},
			Order:    ports.TaskOrderQueueAsc,
			Offset:   1,
			Limit:    1,
		}, []task.TaskID{32}},
		{"uncategorized_untagged_desc", ports.TaskQuery{
			Uncategorized: true,
			Untagged:      true,
			Order:         ports.TaskOrderCompletedDesc,
		}, []task.TaskID{35}},
	}
	for _, tc := range queries {
		got, err := repo.ListTasks(ctx, tc.q)
		if err != nil {
			t.Fatalf("tck: ListTasks(%s): %v", tc.name, err)
		}
		assertTaskIDs(t, "ListTasks("+tc.name+")", got, tc.want)
	}

	badQueries := []ports.TaskQuery{
		{Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(catMovies), Uncategorized: true},
		{Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(algebraic.Zero[task.CategoryName]())},
		{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k}, Untagged: true},
		{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k, algebraic.Zero[task.TagName]()}},
	}
	for _, bq := range badQueries {
		_, err := repo.ListTasks(ctx, bq)
		expectIs(t, "ListTasks(invalid taxonomy query)", err, ports.ErrInvalidArgument)
	}
}
