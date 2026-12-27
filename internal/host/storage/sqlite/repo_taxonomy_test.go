package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

func mustCategoryName(t *testing.T, raw string) task.CategoryName {
	t.Helper()
	name, err := task.ParseCategoryName(raw)
	if err != nil {
		t.Fatalf("ParseCategoryName(%q): %v", raw, err)
	}
	return name
}

func mustTagName(t *testing.T, raw string) task.TagName {
	t.Helper()
	name, err := task.ParseTagName(raw)
	if err != nil {
		t.Fatalf("ParseTagName(%q): %v", raw, err)
	}
	return name
}

func seedV3DatabaseWithTask(t *testing.T, ctx context.Context, statePath string, v1At, v2At, v3At int64) task.TaskID {
	t.Helper()
	dbPath := filepath.Join(statePath, DefaultDBName)
	writer, err := openWriterPool(ctx, dbPath, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("openWriterPool: %v", err)
	}
	defer func() {
		if cErr := writer.Close(); cErr != nil {
			t.Errorf("close v3 writer: %v", cErr)
		}
	}()
	if _, err := writer.ExecContext(ctx, createSchemaMigrationsQ); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	migs := []struct {
		ver  int
		path string
		at   int64
	}{
		{1, "migrations/001_init.sql", v1At},
		{2, "migrations/002_runtime_config.sql", v2At},
		{3, "migrations/003_bt_anti_leech_bans.sql", v3At},
	}
	for _, m := range migs {
		raw, err := fs.ReadFile(migrationsFS, m.path)
		if err != nil {
			t.Fatalf("read %s: %v", m.path, err)
		}
		if _, err := writer.ExecContext(ctx, string(raw)); err != nil {
			t.Fatalf("exec %s: %v", m.path, err)
		}
		if _, err := writer.ExecContext(ctx, insertAppliedMigrationQ, m.ver, m.at); err != nil {
			t.Fatalf("record migration %d: %v", m.ver, err)
		}
	}

	pre := makeHostTask(t, 77, task.StatePaused, 5)
	if _, err := writer.ExecContext(ctx,
		`INSERT INTO tasks (id, gid, protocol, state, finalizing_phase, queue_order, name, uris_json, temp_dir, target_dir, options_json, error_code, error_message, created_at, updated_at)
		 VALUES (?, ?, ?, ?, '', ?, ?, ?, '', ?, '{}', 0, '', ?, ?)`,
		int64(pre.ID), pre.GID.String(), pre.Protocol.String(), pre.State.String(), pre.QueueOrder,
		pre.Name, `["https://example.com/file-77.bin"]`, pre.TargetDir.Raw(),
		pre.CreatedAt.UnixMilli(), pre.UpdatedAt.UnixMilli(),
	); err != nil {
		t.Fatalf("seed v3 task: %v", err)
	}
	if _, err := writer.ExecContext(ctx,
		`INSERT INTO task_progress (task_id, total_length, updated_at) VALUES (?, ?, ?)`,
		int64(pre.ID), pre.Progress.TotalLength, pre.UpdatedAt.UnixMilli(),
	); err != nil {
		t.Fatalf("seed v3 task_progress: %v", err)
	}
	return pre.ID
}

func TestTaxonomyMigrationUpgradeFromV3AndIdempotency(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := t.TempDir()
	const (
		v1At = int64(1_700_000_000_000)
		v2At = int64(1_710_000_000_000)
		v3At = int64(1_720_000_000_000)
	)
	preID := seedV3DatabaseWithTask(t, ctx, statePath, v1At, v2At, v3At)

	st1 := openTestStore(t, statePath, "")
	versions := readMigrationVersions(t, ctx, st1.reader)
	if len(versions) != 5 || versions[1] != v1At || versions[2] != v2At || versions[3] != v3At || versions[4] <= 0 || versions[5] <= 0 {
		t.Fatalf("schema_migrations after v3->v5 upgrade = %v, want {1:%d, 2:%d, 3:%d, 4:>0, 5:>0}", versions, v1At, v2At, v3At)
	}
	v4At := versions[4]
	v5At := versions[5]

	assertTaxonomySchemaAndReadOnly(t, ctx, st1)

	got, err := st1.GetTask(ctx, preID)
	if err != nil {
		t.Fatalf("GetTask(pre-existing v3 task): %v", err)
	}
	if got.Category.IsSome() || len(got.Tags) != 0 || got.Name != "file-77.bin" {
		t.Fatalf("pre-existing task corrupted after upgrade: cat=%v tags=%v name=%q", got.Category, got.Tags, got.Name)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close after upgrade: %v", err)
	}

	st2 := openTestStore(t, statePath, "")
	versions2 := readMigrationVersions(t, ctx, st2.reader)
	if !maps.Equal(versions2, map[int]int64{1: v1At, 2: v2At, 3: v3At, 4: v4At, 5: v5At}) {
		t.Fatalf("schema_migrations after reopen = %v", versions2)
	}
}

func assertTaxonomySchemaAndReadOnly(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	wantCatCols := []string{"name:TEXT:nn=0:pk=1", "options_json:TEXT:nn=1:pk=0", "created_at:INTEGER:nn=1:pk=0", "updated_at:INTEGER:nn=1:pk=0"}
	if cols := readTableColumns(t, ctx, st.reader, "categories"); !slices.Equal(cols, wantCatCols) {
		t.Fatalf("categories schema = %v, want %v", cols, wantCatCols)
	}
	wantTagCols := []string{"name:TEXT:nn=0:pk=1", "created_at:INTEGER:nn=1:pk=0"}
	if cols := readTableColumns(t, ctx, st.reader, "tags"); !slices.Equal(cols, wantTagCols) {
		t.Fatalf("tags schema = %v, want %v", cols, wantTagCols)
	}
	wantJoinCols := []string{"task_id:INTEGER:nn=1:pk=1", "tag_name:TEXT:nn=1:pk=2"}
	if cols := readTableColumns(t, ctx, st.reader, "task_tags"); !slices.Equal(cols, wantJoinCols) {
		t.Fatalf("task_tags schema = %v, want %v", cols, wantJoinCols)
	}
	taskCols := readTableColumns(t, ctx, st.reader, "tasks")
	if !slices.Contains(taskCols, "category:TEXT:nn=0:pk=0") {
		t.Fatalf("tasks missing category column: %v", taskCols)
	}
	for _, idx := range []string{"idx_task_tags_tag_name", "idx_tasks_category"} {
		var name string
		if err := st.reader.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil || name != idx {
			t.Fatalf("missing index %q: name=%q err=%v", idx, name, err)
		}
	}
	for _, stmt := range []string{`DELETE FROM categories`, `DELETE FROM tags`, `DELETE FROM task_tags`} {
		if _, err := st.reader.ExecContext(ctx, stmt); err == nil {
			t.Fatalf("reader pool must reject %q", stmt)
		}
	}
}

func TestSQLiteCategoryCRUDAndDeleteSetNull(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	if list, err := st.ListCategories(ctx); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("empty ListCategories = (%v, %v), want non-nil empty", list, err)
	}
	if counts, err := st.CountTasksByCategory(ctx); err != nil || counts == nil || len(counts) != 0 {
		t.Fatalf("empty CountTasksByCategory = (%v, %v), want non-nil empty", counts, err)
	}

	t0 := time.Date(2026, time.July, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	rate5M, _ := option.ParseByteRate("5M")
	movies := mustCategoryName(t, "movies/4k")
	anime := mustCategoryName(t, "anime")
	emptyCat := mustCategoryName(t, "tv")

	catMovies := &task.Category{
		Name: movies,
		Options: option.CategoryOptionLayer{
			Dir:                algebraic.Some("movies/4k"),
			MaxDownloadLimit:   algebraic.Some(rate5M),
			MaxUploadLimit:     algebraic.Some(option.UnlimitedByteRate()),
			SeedRatio:          algebraic.Some(0.0),
			SequentialDownload: algebraic.Some(true),
		},
		CreatedAt: t0,
		UpdatedAt: t0,
	}
	if err := st.CreateCategory(ctx, catMovies); err != nil {
		t.Fatalf("CreateCategory(movies): %v", err)
	}
	if err := st.CreateCategory(ctx, catMovies); !errors.Is(err, ports.ErrCategoryExists) {
		t.Fatalf("duplicate CreateCategory = %v, want ErrCategoryExists", err)
	}
	assertCategoryInvalidInputs(t, ctx, st, movies)

	if err := st.CreateCategory(ctx, &task.Category{Name: anime, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatalf("CreateCategory(anime): %v", err)
	}
	if err := st.CreateCategory(ctx, &task.Category{Name: emptyCat, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatalf("CreateCategory(tv): %v", err)
	}

	got, err := st.GetCategory(ctx, movies)
	if err != nil {
		t.Fatalf("GetCategory(movies): %v", err)
	}
	if !got.Name.Equal(movies) || got.Options.Dir.OrElse("") != "movies/4k" ||
		!got.Options.MaxUploadLimit.OrElse(rate5M).IsUnlimited() ||
		got.Options.SeedRatio.OrElse(-1) != 0.0 ||
		got.Options.TempDir.IsSome() ||
		!got.CreatedAt.Equal(t0) || !got.UpdatedAt.Equal(t0) {
		t.Fatalf("GetCategory round-trip mismatch: %+v", got)
	}

	list, err := st.ListCategories(ctx)
	if err != nil || len(list) != 3 || !list[0].Name.Equal(anime) || !list[1].Name.Equal(movies) || !list[2].Name.Equal(emptyCat) {
		t.Fatalf("ListCategories order mismatch: %v (err=%v)", list, err)
	}

	updated := &task.Category{
		Name:      movies,
		Options:   option.CategoryOptionLayer{SeedRatio: algebraic.Some(2.5)},
		CreatedAt: t1.Add(time.Hour),
		UpdatedAt: t1,
	}
	if err := st.UpdateCategory(ctx, updated); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}
	afterUpd, err := st.GetCategory(ctx, movies)
	if err != nil || afterUpd.Options.SeedRatio.OrElse(-1) != 2.5 || afterUpd.Options.Dir.IsSome() ||
		!afterUpd.CreatedAt.Equal(t0) || !afterUpd.UpdatedAt.Equal(t1) {
		t.Fatalf("GetCategory after Update mismatch: %+v (err=%v)", afterUpd, err)
	}

	assertCategoryCountsAndDeleteSetNull(t, ctx, st, movies, anime, emptyCat)
}

func assertCategoryCountsAndDeleteSetNull(t *testing.T, ctx context.Context, st *Store, movies, anime, emptyCat task.CategoryName) {
	t.Helper()
	tk1 := makeHostTask(t, 1, task.StatePending, 1)
	tk1.Category = algebraic.Some(movies)
	tk2 := makeHostTask(t, 2, task.StateActive, 2)
	tk2.Category = algebraic.Some(movies)
	tk3 := makeHostTask(t, 3, task.StatePaused, 3)
	tk3.Category = algebraic.Some(anime)
	tk4 := makeHostTask(t, 4, task.StatePending, 4)
	for _, tk := range []*task.Task{tk1, tk2, tk3, tk4} {
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask(%d): %v", tk.ID, err)
		}
	}

	counts, err := st.CountTasksByCategory(ctx)
	if err != nil || len(counts) != 2 || counts[movies] != 2 || counts[anime] != 1 {
		t.Fatalf("CountTasksByCategory = (%v, %v), want {movies/4k:2, anime:1}", counts, err)
	}

	affected, err := st.DeleteCategory(ctx, movies)
	if err != nil || affected != 2 {
		t.Fatalf("DeleteCategory(movies) = (%d, %v), want (2, nil)", affected, err)
	}
	if _, err := st.GetCategory(ctx, movies); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("GetCategory after delete = %v, want ErrNotFound", err)
	}
	for _, id := range []task.TaskID{1, 2} {
		tk, err := st.GetTask(ctx, id)
		if err != nil || tk.Category.IsSome() {
			t.Fatalf("task %d category after DeleteCategory = (%v, %v), want None", id, tk.Category, err)
		}
	}
	if aff, err := st.DeleteCategory(ctx, emptyCat); err != nil || aff != 0 {
		t.Fatalf("DeleteCategory(empty) = (%d, %v), want (0, nil)", aff, err)
	}
	if aff, err := st.DeleteCategory(ctx, movies); !errors.Is(err, ports.ErrNotFound) || aff != 0 {
		t.Fatalf("DeleteCategory(missing) = (%d, %v), want (0, ErrNotFound)", aff, err)
	}
}

func assertCategoryInvalidInputs(t *testing.T, ctx context.Context, st *Store, validName task.CategoryName) {
	t.Helper()
	if err := st.CreateCategory(ctx, nil); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("CreateCategory(nil) = %v, want ErrInvalidArgument", err)
	}
	if err := st.CreateCategory(ctx, &task.Category{}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("CreateCategory(zero) = %v, want ErrInvalidArgument", err)
	}
	badScope := &task.Category{
		Name:    mustCategoryName(t, "badscope"),
		Options: option.CategoryOptionLayer{Out: algebraic.Some("x.bin")},
	}
	if err := st.CreateCategory(ctx, badScope); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("CreateCategory(task-only Out) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.GetCategory(ctx, algebraic.Zero[task.CategoryName]()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("GetCategory(zero) = %v, want ErrInvalidArgument", err)
	}
	if err := st.UpdateCategory(ctx, nil); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("UpdateCategory(nil) = %v, want ErrInvalidArgument", err)
	}
	badUpdScope := &task.Category{
		Name:    validName,
		Options: option.CategoryOptionLayer{MaxConcurrentDownloads: algebraic.Some(4)},
	}
	if err := st.UpdateCategory(ctx, badUpdScope); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("UpdateCategory(global-only option) = %v, want ErrInvalidArgument", err)
	}
	if err := st.UpdateCategory(ctx, &task.Category{Name: mustCategoryName(t, "missing")}); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("UpdateCategory(missing) = %v, want ErrNotFound", err)
	}
	if _, err := st.DeleteCategory(ctx, algebraic.Zero[task.CategoryName]()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("DeleteCategory(zero) = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.GetCategory(ctx, mustCategoryName(t, "missing")); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("GetCategory(missing) = %v, want ErrNotFound", err)
	}
}

func TestSQLiteCategoryReadFailsClosedOnCorruptedOptions(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	cases := []struct {
		name     string
		optsJSON string
		wantErr  error
	}{
		{"task_only_out", `{"out":"evil.bin"}`, option.ErrOptionScope},
		{"global_only_concurrent", `{"max-concurrent-downloads":4}`, option.ErrOptionScope},
		{"forbidden_passthrough", `{"legacy-passthrough":{"rpc-secret":"leak"}}`, option.ErrForbiddenPassthroughKey},
		{"invalid_seed_ratio", `{"seed-ratio":-1}`, option.ErrInvalidOption},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			catName := mustCategoryName(t, "corrupt/"+tc.name)
			if _, err := st.writer.ExecContext(ctx, insertCategoryQ, catName.String(), tc.optsJSON, int64(1000), int64(1000)); err != nil {
				t.Fatalf("seed corrupted row: %v", err)
			}
			t.Cleanup(func() {
				_, _ = st.writer.ExecContext(ctx, deleteCategoryQ, catName.String())
			})
			if _, err := st.GetCategory(ctx, catName); !errors.Is(err, tc.wantErr) {
				t.Fatalf("GetCategory(%s) = %v, want %v", tc.name, err, tc.wantErr)
			}
			if _, err := st.ListCategories(ctx); !errors.Is(err, tc.wantErr) {
				t.Fatalf("ListCategories(%s) = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestSQLiteTagCRUDAndTaskPersistence(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	if tags, err := st.ListTags(ctx); err != nil || tags == nil || len(tags) != 0 {
		t.Fatalf("empty ListTags = (%v, %v), want non-nil empty", tags, err)
	}

	t0 := time.Date(2026, time.July, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Hour)
	tag4k := mustTagName(t, "4k")
	tagPT := mustTagName(t, "pt")
	tagHDR := mustTagName(t, "hdr")
	tagUnused := mustTagName(t, "unused")
	catMovies := mustCategoryName(t, "movies")

	if err := st.EnsureTags(ctx, []task.TagName{tag4k, algebraic.Zero[task.TagName]()}, t0); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("EnsureTags(invalid) = %v, want ErrInvalidArgument", err)
	}
	if tags, err := st.ListTags(ctx); err != nil || len(tags) != 0 {
		t.Fatalf("EnsureTags invalid must not partial-write: %v %v", tags, err)
	}
	if err := st.EnsureTags(ctx, nil, t0); err != nil {
		t.Fatalf("EnsureTags(nil): %v", err)
	}
	if err := st.EnsureTags(ctx, []task.TagName{tagPT, tagUnused, tagPT}, t0); err != nil {
		t.Fatalf("EnsureTags: %v", err)
	}
	if err := st.EnsureTags(ctx, []task.TagName{tagPT}, t1); err != nil {
		t.Fatalf("EnsureTags idempotent: %v", err)
	}

	badFK := makeHostTask(t, 10, task.StatePending, 1)
	badFK.Category = algebraic.Some(catMovies)
	badFK.Tags = []task.TagName{tag4k}
	if err := st.CreateTask(ctx, badFK); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("CreateTask(missing category FK) = %v, want ErrNotFound", err)
	}
	if tags, err := st.ListTags(ctx); err != nil || len(tags) != 2 {
		t.Fatalf("CreateTask FK rollback must not leak tag 4k: %v %v", tags, err)
	}

	if err := st.CreateCategory(ctx, &task.Category{Name: catMovies, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	ih, _ := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	tk1 := makeHostTask(t, 11, task.StateActive, 1)
	tk1.InfoHash = algebraic.Some(ih)
	tk1.Category = algebraic.Some(catMovies)
	tk1.Tags = []task.TagName{tagPT, tag4k, tagHDR}
	tk1.UpdatedAt = t1
	if err := st.CreateTask(ctx, tk1); err != nil {
		t.Fatalf("CreateTask(11): %v", err)
	}

	tk2 := makeHostTask(t, 12, task.StateCompleted, 2)
	tk2.CompletedAt = algebraic.Some(t1)
	tk2.Tags = []task.TagName{tag4k}
	if err := st.CreateTask(ctx, tk2); err != nil {
		t.Fatalf("CreateTask(12): %v", err)
	}

	wantSorted := []task.TagName{tag4k, tagHDR, tagPT}
	assertTaskTaxonomyHydrated(t, ctx, st, tk1, catMovies, ih, wantSorted)

	assertTagSummaries(t, ctx, st, []task.TagSummary{
		{Name: tag4k, TaskCount: 2, CreatedAt: t1},
		{Name: tagHDR, TaskCount: 1, CreatedAt: t1},
		{Name: tagPT, TaskCount: 1, CreatedAt: t0},
		{Name: tagUnused, TaskCount: 0, CreatedAt: t0},
	})

	assertTaskTagMutationsAndPurge(t, ctx, st, tk1, catMovies, tag4k, tagUnused, t1)
}

func assertTagSummaries(t *testing.T, ctx context.Context, st *Store, want []task.TagSummary) {
	t.Helper()
	got, err := st.ListTags(ctx)
	if err != nil || len(got) != len(want) {
		t.Fatalf("ListTags = (%+v, %v), want %d tags", got, err, len(want))
	}
	for i, w := range want {
		if !got[i].Name.Equal(w.Name) || got[i].TaskCount != w.TaskCount || !got[i].CreatedAt.Equal(w.CreatedAt) {
			t.Fatalf("ListTags[%d] = %+v, want %+v", i, got[i], w)
		}
	}
}

func assertTaskTagMutationsAndPurge(
	t *testing.T,
	ctx context.Context,
	st *Store,
	tk1 *task.Task,
	catMovies task.CategoryName,
	tag4k, tagUnused task.TagName,
	t1 time.Time,
) {
	t.Helper()
	badUpd := tk1.Clone()
	badUpd.Category = algebraic.Some(mustCategoryName(t, "ghost"))
	if err := st.UpdateTask(ctx, &badUpd); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("UpdateTask(missing category FK) = %v, want ErrNotFound", err)
	}

	upd := tk1.Clone()
	upd.Category = algebraic.None[task.CategoryName]()
	upd.Tags = []task.TagName{tag4k}
	if err := st.UpdateTask(ctx, &upd); err != nil {
		t.Fatalf("UpdateTask(11): %v", err)
	}
	reloaded, err := st.GetTask(ctx, tk1.ID)
	if err != nil || reloaded.Category.IsSome() || !slices.Equal(reloaded.Tags, []task.TagName{tag4k}) {
		t.Fatalf("GetTask after UpdateTask = (cat=%v tags=%v err=%v)", reloaded.Category, reloaded.Tags, err)
	}

	affected, err := st.DeleteTag(ctx, tag4k)
	if err != nil || affected != 2 {
		t.Fatalf("DeleteTag(4k) = (%d, %v), want (2, nil)", affected, err)
	}
	if _, err := st.DeleteTag(ctx, tag4k); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("DeleteTag(missing) = %v, want ErrNotFound", err)
	}
	if _, err := st.DeleteTag(ctx, algebraic.Zero[task.TagName]()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("DeleteTag(zero) = %v, want ErrInvalidArgument", err)
	}
	if aff, err := st.DeleteTag(ctx, tagUnused); err != nil || aff != 0 {
		t.Fatalf("DeleteTag(unused) = (%d, %v), want (0, nil)", aff, err)
	}
	afterDel, err := st.GetTask(ctx, tk1.ID)
	if err != nil || len(afterDel.Tags) != 0 {
		t.Fatalf("task 11 tags after DeleteTag(4k) = (%v, %v), want empty", afterDel.Tags, err)
	}

	assertPurgeStoppedPreservesTaxonomy(t, ctx, st, catMovies, t1)
}

func assertPurgeStoppedPreservesTaxonomy(t *testing.T, ctx context.Context, st *Store, catMovies task.CategoryName, t1 time.Time) {
	t.Helper()
	tagKeep := mustTagName(t, "keep")
	tk3 := makeHostTask(t, 13, task.StateCompleted, 3)
	tk3.CompletedAt = algebraic.Some(t1)
	tk3.Category = algebraic.Some(catMovies)
	tk3.Tags = []task.TagName{tagKeep}
	if err := st.CreateTask(ctx, tk3); err != nil {
		t.Fatalf("CreateTask(13): %v", err)
	}
	if purged, err := st.PurgeStopped(ctx); err != nil || purged != 2 {
		t.Fatalf("PurgeStopped = (%d, %v), want (2, nil)", purged, err)
	}
	if _, err := st.GetCategory(ctx, catMovies); err != nil {
		t.Fatalf("category must survive PurgeStopped: %v", err)
	}
	tagsAfterPurge, err := st.ListTags(ctx)
	if err != nil {
		t.Fatalf("ListTags after PurgeStopped: %v", err)
	}
	for _, s := range tagsAfterPurge {
		if s.Name.Equal(tagKeep) {
			if s.TaskCount != 0 {
				t.Fatalf("tagKeep TaskCount after PurgeStopped = %d, want 0", s.TaskCount)
			}
			return
		}
	}
	t.Fatalf("global tag %q must survive PurgeStopped: %+v", tagKeep, tagsAfterPurge)
}

func assertTaskTaxonomyHydrated(
	t *testing.T,
	ctx context.Context,
	st *Store,
	tk *task.Task,
	wantCat task.CategoryName,
	ih task.InfoHash,
	wantTags []task.TagName,
) {
	t.Helper()
	check := func(label string, got *task.Task) {
		t.Helper()
		if c, ok := got.Category.Get(); !ok || !c.Equal(wantCat) {
			t.Fatalf("%s category = %v, want %s", label, got.Category, wantCat)
		}
		if !slices.Equal(got.Tags, wantTags) {
			t.Fatalf("%s tags = %v, want %v", label, got.Tags, wantTags)
		}
	}
	g1, err := st.GetTask(ctx, tk.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	check("GetTask", g1)

	g2, err := st.GetTaskByGID(ctx, tk.GID)
	if err != nil {
		t.Fatalf("GetTaskByGID: %v", err)
	}
	check("GetTaskByGID", g2)

	byIH, err := st.FindByInfoHash(ctx, ih)
	if err != nil || len(byIH) != 1 {
		t.Fatalf("FindByInfoHash = (%d, %v)", len(byIH), err)
	}
	check("FindByInfoHash", byIH[0])

	byURI, err := st.FindByURI(ctx, tk.URIs[0])
	if err != nil || len(byURI) != 1 {
		t.Fatalf("FindByURI = (%d, %v)", len(byURI), err)
	}
	check("FindByURI", byURI[0])

	listed, err := st.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil || len(listed) < 1 {
		t.Fatalf("ListTasks = (%d, %v)", len(listed), err)
	}
	check("ListTasks[0]", listed[0])
}

func TestSQLiteBatchTagHydrationAcrossChunks(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	const totalTasks = fileBatchQueryChunkSz + 20
	cat := mustCategoryName(t, "bulk")
	t0 := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	if err := st.CreateCategory(ctx, &task.Category{Name: cat, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	tEven := mustTagName(t, "even")
	tOdd := mustTagName(t, "odd")
	tAll := mustTagName(t, "all")
	for i := 1; i <= totalTasks; i++ {
		tk := makeHostTask(t, task.TaskID(i), task.StatePending, int64(i))
		tk.Category = algebraic.Some(cat)
		if i%2 == 0 {
			tk.Tags = []task.TagName{tEven, tAll}
		} else {
			tk.Tags = []task.TagName{tOdd, tAll}
		}
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask(%d): %v", i, err)
		}
	}

	listed, err := st.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil || len(listed) != totalTasks {
		t.Fatalf("ListTasks = (len=%d, %v), want %d", len(listed), err, totalTasks)
	}
	for i, tk := range listed {
		want := []task.TagName{tAll, tOdd}
		if (i+1)%2 == 0 {
			want = []task.TagName{tAll, tEven}
		}
		if !slices.Equal(tk.Tags, want) || tk.Category.OrElse(algebraic.Zero[task.CategoryName]()) != cat {
			t.Fatalf("task %d hydrated mismatch: cat=%v tags=%v want=%v", tk.ID, tk.Category, tk.Tags, want)
		}
	}
}

func TestSQLiteTaxonomyClosedAndConcurrentAccess(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	t0 := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	cat := mustCategoryName(t, "concurrent")
	tag := mustTagName(t, "fast")
	if err := st.CreateCategory(ctx, &task.Category{Name: cat, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureTags(ctx, []task.TagName{tag}, t0); err != nil {
		t.Fatal(err)
	}

	runConcurrentTaxonomyWorkload(t, ctx, st, cat, tag, t0)
	assertClosedTaxonomyStoreErrors(t, ctx, st, cat, tag, t0)
}

func runConcurrentTaxonomyWorkload(t *testing.T, ctx context.Context, st *Store, cat task.CategoryName, tag task.TagName, t0 time.Time) {
	t.Helper()
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(wCtx context.Context) error {
			return runTaxonomyWriterLoop(t, wCtx, st, cat, tag, t0)
		}); err != nil {
			return err
		}
		for range 4 {
			if err := n.Go(func(rCtx context.Context) error {
				return runTaxonomyReaderLoop(rCtx, st)
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent taxonomy access failed: %v", err)
	}
}

func runTaxonomyWriterLoop(t *testing.T, wCtx context.Context, st *Store, cat task.CategoryName, tag task.TagName, t0 time.Time) error {
	for i := range 20 {
		tg := mustTagName(t, fmt.Sprintf("w-%02d", i))
		if err := st.EnsureTags(wCtx, []task.TagName{tg}, t0); err != nil {
			return err
		}
		tk := makeHostTask(t, task.TaskID(100+i), task.StatePending, int64(i))
		tk.Category = algebraic.Some(cat)
		tk.Tags = []task.TagName{tag, tg}
		if err := st.CreateTask(wCtx, tk); err != nil {
			return err
		}
	}
	return nil
}

func runTaxonomyReaderLoop(rCtx context.Context, st *Store) error {
	for range 25 {
		if _, err := st.ListCategories(rCtx); err != nil {
			return err
		}
		if _, err := st.ListTags(rCtx); err != nil {
			return err
		}
		if _, err := st.CountTasksByCategory(rCtx); err != nil {
			return err
		}
	}
	return nil
}

func assertClosedTaxonomyStoreErrors(t *testing.T, ctx context.Context, st *Store, cat task.CategoryName, tag task.TagName, t0 time.Time) {
	t.Helper()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.ListCategories(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListCategories(canceled) = %v, want context.Canceled", err)
	}
	if _, err := st.ListTags(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListTags(canceled) = %v, want context.Canceled", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCategory(ctx, &task.Category{Name: cat}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("CreateCategory(closed) = %v, want ErrStoreClosed", err)
	}
	if err := st.UpdateCategory(ctx, &task.Category{Name: cat}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("UpdateCategory(closed) = %v, want ErrStoreClosed", err)
	}
	if _, err := st.GetCategory(ctx, cat); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("GetCategory(closed) = %v, want ErrStoreClosed", err)
	}
	if _, err := st.ListCategories(ctx); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("ListCategories(closed) = %v, want ErrStoreClosed", err)
	}
	if err := st.EnsureTags(ctx, []task.TagName{tag}, t0); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("EnsureTags(closed) = %v, want ErrStoreClosed", err)
	}
	if _, err := st.ListTags(ctx); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("ListTags(closed) = %v, want ErrStoreClosed", err)
	}
	if _, err := st.DeleteCategory(ctx, cat); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("DeleteCategory(closed) = %v, want ErrStoreClosed", err)
	}
	if _, err := st.DeleteTag(ctx, tag); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("DeleteTag(closed) = %v, want ErrStoreClosed", err)
	}
}

func TestSQLiteListTasksTaxonomyFilters(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	t0 := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	catMovies := mustCategoryName(t, "movies/4k")
	catAnime := mustCategoryName(t, "anime")
	tag4k := mustTagName(t, "4k")
	tagPT := mustTagName(t, "pt")
	tagHDR := mustTagName(t, "hdr")
	for _, c := range []task.CategoryName{catMovies, catAnime} {
		if err := st.CreateCategory(ctx, &task.Category{Name: c, CreatedAt: t0, UpdatedAt: t0}); err != nil {
			t.Fatal(err)
		}
	}

	seed := []struct {
		id    task.TaskID
		state task.TaskStateKind
		cat   algebraic.Option[task.CategoryName]
		tags  []task.TagName
	}{
		{1, task.StatePending, algebraic.Some(catMovies), []task.TagName{tag4k, tagPT}},
		{2, task.StateActive, algebraic.Some(catMovies), []task.TagName{tag4k, tagPT, tagHDR}},
		{3, task.StatePaused, algebraic.Some(catAnime), []task.TagName{tag4k}},
		{4, task.StatePending, algebraic.None[task.CategoryName](), []task.TagName{tagPT}},
		{5, task.StateCompleted, algebraic.None[task.CategoryName](), nil},
	}
	for _, item := range seed {
		tk := makeHostTask(t, item.id, item.state, int64(item.id))
		if item.state == task.StateCompleted {
			tk.CompletedAt = algebraic.Some(t0.Add(time.Duration(item.id) * time.Minute))
		}
		tk.Category = item.cat
		tk.Tags = item.tags
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask(%d): %v", item.id, err)
		}
	}

	cases := []struct {
		name string
		q    ports.TaskQuery
		want []task.TaskID
	}{
		{"category_movies", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(catMovies)}, []task.TaskID{1, 2}},
		{"uncategorized", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Uncategorized: true}, []task.TaskID{4, 5}},
		{"single_tag_4k", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k}}, []task.TaskID{1, 2, 3}},
		{"multi_tag_and", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k, tagPT}}, []task.TaskID{1, 2}},
		{"multi_tag_and_3", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k, tagPT, tagHDR}}, []task.TaskID{2}},
		{"untagged", ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Untagged: true}, []task.TaskID{5}},
		{"state_and_cat_and_tags", ports.TaskQuery{
			States:   []task.TaskStateKind{task.StatePending, task.StateActive},
			Category: algebraic.Some(catMovies),
			Tags:     []task.TagName{tag4k, tagPT},
			Order:    ports.TaskOrderQueueAsc,
			Offset:   1,
			Limit:    1,
		}, []task.TaskID{2}},
		{"uncategorized_and_untagged", ports.TaskQuery{
			Uncategorized: true,
			Untagged:      true,
			Order:         ports.TaskOrderCompletedDesc,
		}, []task.TaskID{5}},
	}
	for _, tc := range cases {
		got, err := st.ListTasks(ctx, tc.q)
		if err != nil {
			t.Fatalf("%s: ListTasks: %v", tc.name, err)
		}
		ids := make([]task.TaskID, len(got))
		for i, tk := range got {
			ids[i] = tk.ID
		}
		if !slices.Equal(ids, tc.want) {
			t.Fatalf("%s: got IDs %v, want %v", tc.name, ids, tc.want)
		}
	}

	if _, err := st.ListTasks(ctx, ports.TaskQuery{
		Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(catMovies), Uncategorized: true,
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("conflicting category+uncategorized = %v, want ErrInvalidArgument", err)
	}
	if _, err := st.ListTasks(ctx, ports.TaskQuery{
		Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k}, Untagged: true,
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("conflicting tags+untagged = %v, want ErrInvalidArgument", err)
	}
}
