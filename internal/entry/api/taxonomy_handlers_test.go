package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func fakeTaskMatchesTaxonomy(t *task.Task, f engine.TaskFilter) bool {
	if cat, ok := f.Category.Get(); ok {
		tc, has := t.Category.Get()
		if !has || !tc.Equal(cat) {
			return false
		}
	}
	if f.Uncategorized && t.Category.IsSome() {
		return false
	}
	for _, want := range f.Tags {
		if !slices.Contains(t.Tags, want) {
			return false
		}
	}
	if f.Untagged && len(t.Tags) > 0 {
		return false
	}
	return true
}

func (f *fakeAPIBackend) CreateCategory(_ context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !req.Name.IsValid() {
		return engine.CategorySummary{}, engine.ErrInvalidOption
	}
	if _, exists := f.categories[req.Name]; exists {
		return engine.CategorySummary{}, engine.ErrCategoryExists
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cat := task.Category{Name: req.Name, Options: req.Options.Clone(), CreatedAt: now, UpdatedAt: now}
	f.categories[req.Name] = cat
	return engine.CategorySummary{Category: cat.Clone(), TaskCount: f.countTasksInCategoryLocked(req.Name)}, nil
}

func (f *fakeAPIBackend) GetCategory(_ context.Context, name task.CategoryName) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cat, ok := f.categories[name]
	if !ok {
		return engine.CategorySummary{}, engine.ErrNotFound
	}
	return engine.CategorySummary{Category: cat.Clone(), TaskCount: f.countTasksInCategoryLocked(name)}, nil
}

func (f *fakeAPIBackend) ListCategories(_ context.Context) ([]engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]engine.CategorySummary, 0, len(f.categories))
	for _, cat := range f.categories {
		out = append(out, engine.CategorySummary{Category: cat.Clone(), TaskCount: f.countTasksInCategoryLocked(cat.Name)})
	}
	slices.SortFunc(out, func(a, b engine.CategorySummary) int {
		return cmp.Compare(a.Category.Name.String(), b.Category.Name.String())
	})
	return out, nil
}

func (f *fakeAPIBackend) UpdateCategory(_ context.Context, name task.CategoryName, opts option.CategoryOptionLayer) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cat, ok := f.categories[name]
	if !ok {
		return engine.CategorySummary{}, engine.ErrNotFound
	}
	cat.Options = opts.Clone()
	cat.UpdatedAt = cat.UpdatedAt.Add(time.Minute)
	f.categories[name] = cat
	return engine.CategorySummary{Category: cat.Clone(), TaskCount: f.countTasksInCategoryLocked(name)}, nil
}

func (f *fakeAPIBackend) PatchCategory(_ context.Context, name task.CategoryName, patch engine.CategoryOptionPatch) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cat, ok := f.categories[name]
	if !ok {
		return engine.CategorySummary{}, engine.ErrNotFound
	}
	merged := cat.Options.Clone()
	applyFakeCategoryPatch(&merged, patch)
	cat.Options = merged
	cat.UpdatedAt = cat.UpdatedAt.Add(time.Minute)
	f.categories[name] = cat
	return engine.CategorySummary{Category: cat.Clone(), TaskCount: f.countTasksInCategoryLocked(name)}, nil
}

func (f *fakeAPIBackend) DeleteCategory(_ context.Context, name task.CategoryName) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.categories[name]; !ok {
		return 0, engine.ErrNotFound
	}
	delete(f.categories, name)
	var affected int64
	for _, t := range f.tasks {
		if tc, has := t.Category.Get(); has && tc.Equal(name) {
			t.Category = algebraic.None[task.CategoryName]()
			affected++
		}
	}
	return affected, nil
}

func (f *fakeAPIBackend) countTasksInCategoryLocked(name task.CategoryName) int {
	n := 0
	for _, t := range f.tasks {
		if tc, has := t.Category.Get(); has && tc.Equal(name) {
			n++
		}
	}
	return n
}

func applyFakeCategoryPatch(dst *option.CategoryOptionLayer, patch engine.CategoryOptionPatch) {
	if patch.Layer.Dir.IsSome() {
		dst.Dir = patch.Layer.Dir
	}
	if patch.Layer.TempDir.IsSome() {
		dst.TempDir = patch.Layer.TempDir
	}
	if patch.Layer.MaxDownloadLimit.IsSome() {
		dst.MaxDownloadLimit = patch.Layer.MaxDownloadLimit
	}
	if patch.Layer.MaxUploadLimit.IsSome() {
		dst.MaxUploadLimit = patch.Layer.MaxUploadLimit
	}
	if patch.Layer.SeedRatio.IsSome() {
		dst.SeedRatio = patch.Layer.SeedRatio
	}
	if patch.Layer.SeedTime.IsSome() {
		dst.SeedTime = patch.Layer.SeedTime
	}
	if patch.Layer.SequentialDownload.IsSome() {
		dst.SequentialDownload = patch.Layer.SequentialDownload
	}
	if patch.Layer.AllProxy.IsSome() {
		dst.AllProxy = patch.Layer.AllProxy
	}
	if patch.Layer.UserAgent.IsSome() {
		dst.UserAgent = patch.Layer.UserAgent
	}
	for _, k := range patch.ClearKeys {
		switch k {
		case option.KeyDir:
			dst.Dir = algebraic.None[string]()
		case option.KeyTempDir:
			dst.TempDir = algebraic.None[string]()
		case option.KeyMaxDownloadLimit:
			dst.MaxDownloadLimit = algebraic.None[option.ByteRate]()
		case option.KeyMaxUploadLimit:
			dst.MaxUploadLimit = algebraic.None[option.ByteRate]()
		case option.KeySeedRatio:
			dst.SeedRatio = algebraic.None[float64]()
		case option.KeySeedTime:
			dst.SeedTime = algebraic.None[algebraic.Duration]()
		case option.KeySequentialDownload:
			dst.SequentialDownload = algebraic.None[bool]()
		case option.KeyAllProxy:
			dst.AllProxy = algebraic.None[string]()
		}
	}
}

func (f *fakeAPIBackend) CreateTags(_ context.Context, names []task.TagName) ([]task.TagSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(names) == 0 {
		return nil, engine.ErrInvalidOption
	}
	norm, err := task.NormalizeTagNames(names)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	out := make([]task.TagSummary, 0, len(norm))
	for _, tg := range norm {
		if _, ok := f.tags[tg]; !ok {
			f.tags[tg] = now
		}
		out = append(out, task.TagSummary{
			Name:      tg,
			TaskCount: f.countTasksWithTagLocked(tg),
			CreatedAt: f.tags[tg],
		})
	}
	return out, nil
}

func (f *fakeAPIBackend) ListTags(_ context.Context) ([]task.TagSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]task.TagSummary, 0, len(f.tags))
	for tg, ts := range f.tags {
		out = append(out, task.TagSummary{
			Name:      tg,
			TaskCount: f.countTasksWithTagLocked(tg),
			CreatedAt: ts,
		})
	}
	slices.SortFunc(out, func(a, b task.TagSummary) int {
		return cmp.Compare(a.Name.String(), b.Name.String())
	})
	return out, nil
}

func (f *fakeAPIBackend) DeleteTag(_ context.Context, name task.TagName) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !name.IsValid() {
		return 0, engine.ErrInvalidOption
	}
	if _, ok := f.tags[name]; !ok {
		return 0, engine.ErrNotFound
	}
	delete(f.tags, name)
	var affected int64
	for _, t := range f.tasks {
		if idx := slices.Index(t.Tags, name); idx >= 0 {
			t.Tags = slices.Delete(t.Tags, idx, idx+1)
			affected++
		}
	}
	return affected, nil
}

func (f *fakeAPIBackend) SetTaskCategory(_ context.Context, gid task.GID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[gid.String()]
	if !ok {
		return nil, engine.ErrNotFound
	}
	t.Category = category
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) SetTaskTags(_ context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[gid.String()]
	if !ok {
		return nil, engine.ErrNotFound
	}
	norm, err := task.NormalizeTagNames(tags)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	t.Tags = norm
	f.registerTagsLocked(norm)
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) AddTaskTags(_ context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[gid.String()]
	if !ok {
		return nil, engine.ErrNotFound
	}
	if len(tags) == 0 {
		return nil, engine.ErrInvalidOption
	}
	merged := append(slices.Clone(t.Tags), tags...)
	norm, err := task.NormalizeTagNames(merged)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	t.Tags = norm
	f.registerTagsLocked(norm)
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) RemoveTaskTags(_ context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[gid.String()]
	if !ok {
		return nil, engine.ErrNotFound
	}
	if len(tags) == 0 {
		return nil, engine.ErrInvalidOption
	}
	drop := make(map[task.TagName]struct{}, len(tags))
	for _, tg := range tags {
		drop[tg] = struct{}{}
	}
	var kept []task.TagName
	for _, tg := range t.Tags {
		if _, rm := drop[tg]; !rm {
			kept = append(kept, tg)
		}
	}
	t.Tags = kept
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) countTasksWithTagLocked(tg task.TagName) int {
	n := 0
	for _, t := range f.tasks {
		if slices.Contains(t.Tags, tg) {
			n++
		}
	}
	return n
}

func (f *fakeAPIBackend) registerTagsLocked(tags []task.TagName) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for _, tg := range tags {
		if _, ok := f.tags[tg]; !ok {
			f.tags[tg] = now
		}
	}
}

func doAPIJSONReq(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rBody *bytes.Buffer
	if body != "" {
		rBody = bytes.NewBufferString(body)
	} else {
		rBody = &bytes.Buffer{}
	}
	req := httptest.NewRequest(method, target, rBody)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAPI_TaskDTOAddAndFilterTaxonomy(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	recVer := doAPIJSONReq(t, h, http.MethodGet, "/api/v2/version", "")
	var ver VersionResponse
	if err := jsonv2.Unmarshal(recVer.Body.Bytes(), &ver); err != nil || !slices.Contains(ver.Features, "tags") {
		t.Fatalf("version features = (%+v, %v), want tags", ver, err)
	}

	gid1, gid2, gid3 := assertAddTasksWithTaxonomy(t, h)
	assertTaskListTaxonomyFilters(t, h, gid1, gid2, gid3)
	assertTaskListTaxonomyFilterErrors(t, h)
}

func assertAddTasksWithTaxonomy(t *testing.T, h http.Handler) (gid1, gid2, gid3 string) {
	t.Helper()
	rec1 := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tasks",
		`{"uris":["https://cdn.example/a.mkv"],"category":"movies/4k","tags":["pt","4k","pt"]}`)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("AddTask(taxonomy) = %d %s", rec1.Code, rec1.Body.String())
	}
	var dto1 TaskDTO
	if err := jsonv2.Unmarshal(rec1.Body.Bytes(), &dto1); err != nil {
		t.Fatal(err)
	}
	if dto1.Category != "movies/4k" || !slices.Equal(dto1.Tags, []string{"4k", "pt"}) {
		t.Fatalf("dto1 = %+v", dto1)
	}

	rec2 := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tasks", `{"uris":["https://cdn.example/b.iso"]}`)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("AddTask(plain) = %d %s", rec2.Code, rec2.Body.String())
	}
	var raw2 map[string]any
	if err := jsonv2.Unmarshal(rec2.Body.Bytes(), &raw2); err != nil {
		t.Fatal(err)
	}
	if _, hasCat := raw2["category"]; hasCat {
		t.Fatalf("plain TaskDTO should omit category, got %v", raw2["category"])
	}
	if tagsSlice, ok := raw2["tags"].([]any); !ok || len(tagsSlice) != 0 {
		t.Fatalf("plain TaskDTO tags = %#v, want []", raw2["tags"])
	}
	gid2 = raw2["gid"].(string)

	b64 := base64.StdEncoding.EncodeToString([]byte("dummy-torrent"))
	rec3 := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"category":"anime","tags":["hdr","4k"]}`, b64))
	if rec3.Code != http.StatusCreated {
		t.Fatalf("AddTorrent(taxonomy) = %d %s", rec3.Code, rec3.Body.String())
	}
	var dto3 TaskDTO
	if err := jsonv2.Unmarshal(rec3.Body.Bytes(), &dto3); err != nil {
		t.Fatal(err)
	}
	if dto3.Category != "anime" || !slices.Equal(dto3.Tags, []string{"4k", "hdr"}) {
		t.Fatalf("dto3 = %+v", dto3)
	}

	for _, body := range []string{
		`{"uris":["https://cdn.example/x"],"category":"../escape"}`,
		`{"uris":["https://cdn.example/x"],"tags":["bad,tag"]}`,
	} {
		rec := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tasks", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("AddTask(%s) = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
	}
	return dto1.GID, gid2, dto3.GID
}

func assertTaskListTaxonomyFilters(t *testing.T, h http.Handler, gid1, gid2, gid3 string) {
	t.Helper()
	cases := []struct {
		query   string
		wantGID []string
	}{
		{"/api/v2/tasks?category=movies/4k", []string{gid1}},
		{"/api/v2/tasks?category=", []string{gid2}},
		{"/api/v2/tasks?uncategorized=true", []string{gid2}},
		{"/api/v2/tasks?tag=4k", []string{gid1, gid3}},
		{"/api/v2/tasks?tag=4k&tag=pt", []string{gid1}},
		{"/api/v2/tasks?tag=4k,hdr", []string{gid3}},
		{"/api/v2/tasks?untagged=true", []string{gid2}},
	}
	for _, tc := range cases {
		rec := doAPIJSONReq(t, h, http.MethodGet, tc.query, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", tc.query, rec.Code, rec.Body.String())
		}
		var list TaskListResponse
		if err := jsonv2.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		got := make([]string, len(list.Items))
		for i, item := range list.Items {
			got[i] = item.GID
		}
		if !slices.Equal(got, tc.wantGID) {
			t.Fatalf("GET %s = %v, want %v", tc.query, got, tc.wantGID)
		}
	}
}

func assertTaskListTaxonomyFilterErrors(t *testing.T, h http.Handler) {
	t.Helper()
	badQueries := []string{
		"/api/v2/tasks?category=movies&uncategorized=true",
		"/api/v2/tasks?category=a&category=b",
		"/api/v2/tasks?category=../bad",
		"/api/v2/tasks?tag=4k&untagged=true",
		"/api/v2/tasks?tag=",
		"/api/v2/tasks?tag=4k,",
		"/api/v2/tasks?uncategorized=notbool",
		"/api/v2/tasks?untagged=notbool",
	}
	for _, q := range badQueries {
		rec := doAPIJSONReq(t, h, http.MethodGet, q, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d %s, want 400", q, rec.Code, rec.Body.String())
		}
	}
}

func TestAPI_GlobalTagsCRUD(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	recEmpty := doAPIJSONReq(t, h, http.MethodGet, "/api/v2/tags", "")
	if recEmpty.Code != http.StatusOK || recEmpty.Body.String() != `{"items":[]}` {
		t.Fatalf("empty GET /api/v2/tags = %d %s", recEmpty.Code, recEmpty.Body.String())
	}

	if rec := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tags", `{"name":"4k"}`); rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tags(name) = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tags", `{"tags":["pt","4k","lang/en"]}`); rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tags(batch) = %d %s", rec.Code, rec.Body.String())
	}

	recTask := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tasks", `{"uris":["https://cdn.example/f"],"tags":["4k","lang/en"]}`)
	if recTask.Code != http.StatusCreated {
		t.Fatal(recTask.Body.String())
	}

	recList := doAPIJSONReq(t, h, http.MethodGet, "/api/v2/tags", "")
	var listed TagListResponse
	if err := jsonv2.Unmarshal(recList.Body.Bytes(), &listed); err != nil || len(listed.Items) != 3 {
		t.Fatalf("GET /api/v2/tags = (%+v, %v)", listed, err)
	}
	if listed.Items[0].Name != "4k" || listed.Items[0].TaskCount != 1 {
		t.Fatalf("listed[0] = %+v, want 4k count=1", listed.Items[0])
	}

	recDel := doAPIJSONReq(t, h, http.MethodDelete, "/api/v2/tags/4k", "")
	var delResp DeleteTaxonomyResponse
	if recDel.Code != http.StatusOK || jsonv2.Unmarshal(recDel.Body.Bytes(), &delResp) != nil || delResp.AffectedTasks != 1 {
		t.Fatalf("DELETE /api/v2/tags/4k = %d %s", recDel.Code, recDel.Body.String())
	}
	recDelSlash := doAPIJSONReq(t, h, http.MethodDelete, "/api/v2/tags/lang%2Fen", "")
	if recDelSlash.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v2/tags/lang%%2Fen = %d %s", recDelSlash.Code, recDelSlash.Body.String())
	}
	if rec := doAPIJSONReq(t, h, http.MethodDelete, "/api/v2/tags/4k", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE missing tag = %d, want 404", rec.Code)
	}

	for _, body := range []string{`{}`, `{"name":" "}`, `{"tags":["a,b"]}`} {
		if rec := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tags", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("POST /api/v2/tags(%s) = %d, want 400", body, rec.Code)
		}
	}
}

func TestAPI_TaskCategoryAndTagsEndpointsAndAuth(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	recAdd := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tasks", `{"uris":["https://cdn.example/m.mkv"]}`)
	var added TaskDTO
	if err := jsonv2.Unmarshal(recAdd.Body.Bytes(), &added); err != nil {
		t.Fatal(err)
	}
	gid := added.GID

	assertTaskCategoryMutationHTTP(t, h, gid)
	assertTaskTagsMutationHTTP(t, h, gid)
	assertTaxonomyEndpointsRequireAuth(t, fb, gid)
}

func assertTaskCategoryMutationHTTP(t *testing.T, h http.Handler, gid string) {
	t.Helper()
	recSet := doAPIJSONReq(t, h, http.MethodPut, "/api/v2/tasks/"+gid+"/category", `{"category":"movies/4k"}`)
	var dto TaskDTO
	if recSet.Code != http.StatusOK || jsonv2.Unmarshal(recSet.Body.Bytes(), &dto) != nil || dto.Category != "movies/4k" {
		t.Fatalf("PUT category = %d %s", recSet.Code, recSet.Body.String())
	}
	for _, clearBody := range []string{`{"category":""}`, `{"category":null}`} {
		recClr := doAPIJSONReq(t, h, http.MethodPut, "/api/v2/tasks/"+gid+"/category", clearBody)
		var cleared TaskDTO
		if recClr.Code != http.StatusOK || jsonv2.Unmarshal(recClr.Body.Bytes(), &cleared) != nil || cleared.Category != "" {
			t.Fatalf("PUT category(%s) = %d %s", clearBody, recClr.Code, recClr.Body.String())
		}
	}
	for _, bad := range []string{`{}`, `{"category":123}`, `{"category":"../bad"}`} {
		if rec := doAPIJSONReq(t, h, http.MethodPut, "/api/v2/tasks/"+gid+"/category", bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("PUT category(%s) = %d, want 400", bad, rec.Code)
		}
	}
	if rec := doAPIJSONReq(t, h, http.MethodPut, "/api/v2/tasks/not-a-gid/category", `{"category":"movies"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid gid = %d, want 400", rec.Code)
	}
}

func assertTaskTagsMutationHTTP(t *testing.T, h http.Handler, gid string) {
	t.Helper()
	assertTagsResp := func(method, path, body string, want []string) {
		t.Helper()
		rec := doAPIJSONReq(t, h, method, path, body)
		var dto TaskDTO
		if rec.Code != http.StatusOK || jsonv2.Unmarshal(rec.Body.Bytes(), &dto) != nil || !slices.Equal(dto.Tags, want) {
			t.Fatalf("%s %s = %d %s, want tags=%v", method, path, rec.Code, rec.Body.String(), want)
		}
	}

	assertTagsResp(http.MethodPut, "/api/v2/tasks/"+gid+"/tags", `{"tags":["pt","4k"]}`, []string{"4k", "pt"})
	assertTagsResp(http.MethodPost, "/api/v2/tasks/"+gid+"/tags", `{"tags":["hdr","lang/en"]}`, []string{"4k", "hdr", "lang/en", "pt"})
	assertTagsResp(http.MethodDelete, "/api/v2/tasks/"+gid+"/tags", `{"tags":["pt"]}`, []string{"4k", "hdr", "lang/en"})
	assertTagsResp(http.MethodDelete, "/api/v2/tasks/"+gid+"/tags/lang%2Fen", "", []string{"4k", "hdr"})
	assertTagsResp(http.MethodDelete, "/api/v2/tasks/"+gid+"/tags/hdr", "", []string{"4k"})
	assertTagsResp(http.MethodPut, "/api/v2/tasks/"+gid+"/tags", `{"tags":[]}`, []string{})

	for _, tc := range []struct {
		method string
		body   string
	}{
		{http.MethodPut, `{}`},
		{http.MethodPost, `{}`},
		{http.MethodPost, `{"tags":[]}`},
		{http.MethodDelete, `{"tags":[]}`},
		{http.MethodPut, `{"tags":["bad,tag"]}`},
	} {
		if rec := doAPIJSONReq(t, h, tc.method, "/api/v2/tasks/"+gid+"/tags", tc.body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s tags(%s) = %d, want 400", tc.method, tc.body, rec.Code)
		}
	}
}

func assertTaxonomyEndpointsRequireAuth(t *testing.T, fb *fakeAPIBackend, gid string) {
	t.Helper()
	hAuth, err := newHandlerWithBackend(Config{Secret: secret.New("s3cr3t-token")}, fb)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hAuth.Shutdown(context.Background()) }()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v2/categories"},
		{http.MethodGet, "/api/v2/tags"},
		{http.MethodPut, "/api/v2/tasks/" + gid + "/category"},
		{http.MethodPut, "/api/v2/tasks/" + gid + "/tags"},
	} {
		rec := doAPIJSONReq(t, hAuth, tc.method, tc.path, `{}`)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}

func TestAPI_CategoriesCRUDTriStateAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	recVer := doAPIJSONReq(t, h, http.MethodGet, "/api/v2/version", "")
	var ver VersionResponse
	if err := jsonv2.Unmarshal(recVer.Body.Bytes(), &ver); err != nil ||
		!slices.Contains(ver.Features, "categories") || !slices.Contains(ver.Features, "tags") {
		t.Fatalf("version features = (%+v, %v)", ver, err)
	}
	if rec := doAPIJSONReq(t, h, http.MethodGet, "/api/v2/categories", ""); rec.Code != http.StatusOK || rec.Body.String() != `{"items":[]}` {
		t.Fatalf("empty GET /api/v2/categories = %d %s", rec.Code, rec.Body.String())
	}

	assertCategoryCreateGetAndRedaction(t, h)
	assertCategoryPutPatchAndDelete(t, h)
	assertCategoryValidationErrors(t, h)
}

func assertCategoryCreateGetAndRedaction(t *testing.T, h http.Handler) {
	t.Helper()
	createBody := `{
		"name": "movies/4k",
		"save_dir": "movies/4k",
		"temp_dir": "tmp/movies",
		"max_download_limit": "5M",
		"max_upload_limit": 0,
		"seed_ratio": 0.0,
		"seed_time": "0s",
		"bt_sequential": false,
		"options": {
			"header": ["Authorization: Bearer SuperSecretCatTok99"],
			"all-proxy": "http://alice:SuperSecretProxyPw88@proxy.local:8080",
			"referer": "https://site.example/dl?token=SecretRefTok77"
		}
	}`
	rec := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/categories", createBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/categories = %d %s", rec.Code, rec.Body.String())
	}
	bodyStr := rec.Body.String()
	for _, secretStr := range []string{"SuperSecretCatTok99", "SuperSecretProxyPw88", "SecretRefTok77"} {
		if strings.Contains(bodyStr, secretStr) {
			t.Fatalf("category DTO leaked secret %q in %s", secretStr, bodyStr)
		}
	}
	var dto CategoryDTO
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Name != "movies/4k" || dto.SaveDir == nil || *dto.SaveDir != "movies/4k" ||
		dto.MaxDownloadLimit == nil || *dto.MaxDownloadLimit != "5242880" ||
		dto.MaxUploadLimit == nil || *dto.MaxUploadLimit != "0" ||
		dto.SeedRatio == nil || *dto.SeedRatio != 0.0 ||
		dto.SeedTime == nil || *dto.SeedTime != "0s" ||
		dto.BTSequential == nil || *dto.BTSequential {
		t.Fatalf("tri-state CategoryDTO mismatch: %+v", dto)
	}

	recDup := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/categories", `{"name":"movies/4k"}`)
	var apiErr APIError
	if recDup.Code != http.StatusConflict || jsonv2.Unmarshal(recDup.Body.Bytes(), &apiErr) != nil || apiErr.Code != CodeCategoryExists {
		t.Fatalf("duplicate POST = %d %s, want 409 category_exists", recDup.Code, recDup.Body.String())
	}

	for _, path := range []string{"/api/v2/categories/movies/4k", "/api/v2/categories/movies%2F4k"} {
		recGet := doAPIJSONReq(t, h, http.MethodGet, path, "")
		if recGet.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, recGet.Code, recGet.Body.String())
		}
	}
}

func assertCategoryPutPatchAndDelete(t *testing.T, h http.Handler) {
	t.Helper()
	patchBody := `{
		"save_dir": null,
		"max_download_limit": 0,
		"bt_sequential": true,
		"options": {"all-proxy": null, "user-agent": "cat-ua"},
		"clear_keys": ["seed_ratio"]
	}`
	recPatch := doAPIJSONReq(t, h, http.MethodPatch, "/api/v2/categories/movies/4k", patchBody)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("PATCH category = %d %s", recPatch.Code, recPatch.Body.String())
	}
	var patched CategoryDTO
	if err := jsonv2.Unmarshal(recPatch.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if patched.SaveDir != nil || patched.SeedRatio != nil ||
		patched.TempDir == nil || *patched.TempDir != "tmp/movies" ||
		patched.MaxDownloadLimit == nil || *patched.MaxDownloadLimit != "0" ||
		patched.BTSequential == nil || !*patched.BTSequential ||
		patched.Options["user-agent"] != "cat-ua" {
		t.Fatalf("PATCH result mismatch: %+v", patched)
	}
	if _, hasProxy := patched.Options["all-proxy"]; hasProxy {
		t.Fatalf("PATCH null should have cleared all-proxy: %+v", patched.Options)
	}

	recPut := doAPIJSONReq(t, h, http.MethodPut, "/api/v2/categories/movies%2F4k", `{"save_dir":"cinema"}`)
	var putDTO CategoryDTO
	if recPut.Code != http.StatusOK || jsonv2.Unmarshal(recPut.Body.Bytes(), &putDTO) != nil {
		t.Fatalf("PUT category = %d %s", recPut.Code, recPut.Body.String())
	}
	if putDTO.SaveDir == nil || *putDTO.SaveDir != "cinema" || putDTO.TempDir != nil || putDTO.MaxDownloadLimit != nil {
		t.Fatalf("PUT should replace full layer: %+v", putDTO)
	}

	recTask := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/tasks", `{"uris":["https://cdn.example/c.bin"],"category":"movies/4k"}`)
	if recTask.Code != http.StatusCreated {
		t.Fatal(recTask.Body.String())
	}
	recList := doAPIJSONReq(t, h, http.MethodGet, "/api/v2/categories", "")
	var listResp CategoryListResponse
	if recList.Code != http.StatusOK || jsonv2.Unmarshal(recList.Body.Bytes(), &listResp) != nil ||
		len(listResp.Items) != 1 || listResp.Items[0].TaskCount != 1 {
		t.Fatalf("GET /api/v2/categories = %d %s", recList.Code, recList.Body.String())
	}

	recDel := doAPIJSONReq(t, h, http.MethodDelete, "/api/v2/categories/movies/4k", "")
	var delResp DeleteTaxonomyResponse
	if recDel.Code != http.StatusOK || jsonv2.Unmarshal(recDel.Body.Bytes(), &delResp) != nil || delResp.AffectedTasks != 1 {
		t.Fatalf("DELETE category = %d %s", recDel.Code, recDel.Body.String())
	}
	if recMiss := doAPIJSONReq(t, h, http.MethodDelete, "/api/v2/categories/movies/4k", ""); recMiss.Code != http.StatusNotFound {
		t.Fatalf("DELETE missing category = %d, want 404", recMiss.Code)
	}
}

func assertCategoryValidationErrors(t *testing.T, h http.Handler) {
	t.Helper()
	if rec := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/categories", `{"name":"anime"}`); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body.String())
	}
	badPosts := []string{
		`{"name":"../bad"}`,
		`{"name":"bad-scope","options":{"out":"x.bin"}}`,
		`{"name":"bad-global","options":{"max-concurrent-downloads":2}}`,
		`{"name":"bad-null","options":{"dir":null}}`,
	}
	for _, body := range badPosts {
		if rec := doAPIJSONReq(t, h, http.MethodPost, "/api/v2/categories", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
	}
	badPatches := []string{
		`{"save_dir":"a","clear_keys":["dir"]}`,
		`{"save_dir":"a","options":{"dir":null}}`,
		`{"save_dir":"a","options":{"dir":"b"}}`,
		`{"unknown_key":1}`,
		`{"clear_keys":["out"]}`,
		`{"options":{"max-concurrent-downloads":5}}`,
	}
	for _, body := range badPatches {
		if rec := doAPIJSONReq(t, h, http.MethodPatch, "/api/v2/categories/anime", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("PATCH %s = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
	}
}
