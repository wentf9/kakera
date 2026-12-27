package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
)

type CategoryDTO struct {
	Name             string         `json:"name"`
	SaveDir          *string        `json:"save_dir,omitempty"`
	TempDir          *string        `json:"temp_dir,omitempty"`
	MaxDownloadLimit *string        `json:"max_download_limit,omitempty"`
	MaxUploadLimit   *string        `json:"max_upload_limit,omitempty"`
	SeedRatio        *float64       `json:"seed_ratio,omitempty"`
	SeedTime         *string        `json:"seed_time,omitempty"`
	BTSequential     *bool          `json:"bt_sequential,omitempty"`
	Options          map[string]any `json:"options"`
	TaskCount        int            `json:"task_count"`
	CreatedAt        string         `json:"created_at"`
	UpdatedAt        string         `json:"updated_at"`
}

type CategoryListDTO struct {
	Items []CategoryDTO `json:"items"`
}

type UpsertCategoryRequest struct {
	Name             string         `json:"name,omitempty"`
	SaveDir          *string        `json:"save_dir,omitempty"`
	TempDir          *string        `json:"temp_dir,omitempty"`
	MaxDownloadLimit *string        `json:"max_download_limit,omitempty"`
	MaxUploadLimit   *string        `json:"max_upload_limit,omitempty"`
	SeedRatio        *float64       `json:"seed_ratio,omitempty"`
	SeedTime         *string        `json:"seed_time,omitempty"`
	BTSequential     *bool          `json:"bt_sequential,omitempty"`
	Options          map[string]any `json:"options,omitempty"`
}

type PatchCategoryRequest struct {
	SaveDir          *string        `json:"save_dir,omitempty"`
	TempDir          *string        `json:"temp_dir,omitempty"`
	MaxDownloadLimit *string        `json:"max_download_limit,omitempty"`
	MaxUploadLimit   *string        `json:"max_upload_limit,omitempty"`
	SeedRatio        *float64       `json:"seed_ratio,omitempty"`
	SeedTime         *string        `json:"seed_time,omitempty"`
	BTSequential     *bool          `json:"bt_sequential,omitempty"`
	Options          map[string]any `json:"options,omitempty"`
	ClearKeys        []string       `json:"clear_keys,omitempty"`
}

type DeleteTaxonomyResponse struct {
	Status        string `json:"status"`
	AffectedTasks int64  `json:"affected_tasks"`
}

type TagDTO struct {
	Name      string `json:"name"`
	TaskCount int    `json:"task_count"`
	CreatedAt string `json:"created_at"`
}

type TagListDTO struct {
	Items []TagDTO `json:"items"`
}

func doAPIJSON[T any](ctx context.Context, c *APIClient, method, path string, body any) (T, error) {
	var out T
	if err := c.doJSON(ctx, method, path, nil, body, &out); err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

func doCategoryByName[T any](ctx context.Context, c *APIClient, method, name string, body any) (T, error) {
	var zero T
	if !c.IsValid() {
		return zero, ErrInvalidAPIConfig
	}
	cat, err := parseCLICategoryName(name)
	if err != nil {
		return zero, err
	}
	return doAPIJSON[T](ctx, c, method, "/api/v2/categories/"+escapeCategoryPath(cat), body)
}

func (c *APIClient) ListCategories(ctx context.Context) (CategoryListDTO, error) {
	out, err := doAPIJSON[CategoryListDTO](ctx, c, http.MethodGet, "/api/v2/categories", nil)
	if err == nil && out.Items == nil {
		out.Items = []CategoryDTO{}
	}
	return out, err
}

func (c *APIClient) GetCategory(ctx context.Context, name string) (CategoryDTO, error) {
	return doCategoryByName[CategoryDTO](ctx, c, http.MethodGet, name, nil)
}

func (c *APIClient) CreateCategory(ctx context.Context, req UpsertCategoryRequest) (CategoryDTO, error) {
	if !c.IsValid() {
		return CategoryDTO{}, ErrInvalidAPIConfig
	}
	cat, err := parseCLICategoryName(req.Name)
	if err != nil {
		return CategoryDTO{}, err
	}
	req.Name = cat.String()
	return doAPIJSON[CategoryDTO](ctx, c, http.MethodPost, "/api/v2/categories", req)
}

func (c *APIClient) UpdateCategory(ctx context.Context, name string, req UpsertCategoryRequest) (CategoryDTO, error) {
	req.Name = ""
	return doCategoryByName[CategoryDTO](ctx, c, http.MethodPut, name, req)
}

func (c *APIClient) PatchCategory(ctx context.Context, name string, req PatchCategoryRequest) (CategoryDTO, error) {
	return doCategoryByName[CategoryDTO](ctx, c, http.MethodPatch, name, req)
}

func (c *APIClient) DeleteCategory(ctx context.Context, name string) (DeleteTaxonomyResponse, error) {
	return doCategoryByName[DeleteTaxonomyResponse](ctx, c, http.MethodDelete, name, nil)
}

func (c *APIClient) ListTags(ctx context.Context) (TagListDTO, error) {
	out, err := doAPIJSON[TagListDTO](ctx, c, http.MethodGet, "/api/v2/tags", nil)
	if err == nil && out.Items == nil {
		out.Items = []TagDTO{}
	}
	return out, err
}

func (c *APIClient) CreateTags(ctx context.Context, names []string) (TagListDTO, error) {
	if !c.IsValid() {
		return TagListDTO{}, ErrInvalidAPIConfig
	}
	norm, err := parseCLITagList(names)
	if err != nil {
		return TagListDTO{}, err
	}
	if len(norm) == 0 {
		return TagListDTO{}, fmt.Errorf("%w: at least one tag name is required", ErrInvalidArgs)
	}
	out, err := doAPIJSON[TagListDTO](ctx, c, http.MethodPost, "/api/v2/tags", struct {
		Tags []string `json:"tags"`
	}{Tags: norm})
	if err == nil && out.Items == nil {
		out.Items = []TagDTO{}
	}
	return out, err
}

func (c *APIClient) DeleteTag(ctx context.Context, name string) (DeleteTaxonomyResponse, error) {
	if !c.IsValid() {
		return DeleteTaxonomyResponse{}, ErrInvalidAPIConfig
	}
	tg, err := parseCLITagName(name)
	if err != nil {
		return DeleteTaxonomyResponse{}, err
	}
	return doAPIJSON[DeleteTaxonomyResponse](ctx, c, http.MethodDelete, "/api/v2/tags/"+url.PathEscape(tg.String()), nil)
}

func (c *APIClient) SetTaskCategory(ctx context.Context, gid string, category algebraic.Option[string]) (TaskDTO, error) {
	if !c.IsValid() {
		return TaskDTO{}, ErrInvalidAPIConfig
	}
	cleanGID, err := parseCLIValidGID(gid)
	if err != nil {
		return TaskDTO{}, err
	}
	catVal := ""
	if raw, ok := category.Get(); ok {
		parsed, pErr := parseCLICategoryName(raw)
		if pErr != nil {
			return TaskDTO{}, pErr
		}
		catVal = parsed.String()
	}
	return doAPIJSON[TaskDTO](ctx, c, http.MethodPut, "/api/v2/tasks/"+cleanGID+"/category", struct {
		Category string `json:"category"`
	}{Category: catVal})
}

func (c *APIClient) SetTaskTags(ctx context.Context, gid string, tags []string) (TaskDTO, error) {
	return c.mutateTaskTags(ctx, http.MethodPut, gid, tags, true)
}

func (c *APIClient) AddTaskTags(ctx context.Context, gid string, tags []string) (TaskDTO, error) {
	return c.mutateTaskTags(ctx, http.MethodPost, gid, tags, false)
}

func (c *APIClient) RemoveTaskTags(ctx context.Context, gid string, tags []string) (TaskDTO, error) {
	return c.mutateTaskTags(ctx, http.MethodDelete, gid, tags, false)
}

func (c *APIClient) mutateTaskTags(ctx context.Context, method, gid string, tags []string, allowEmpty bool) (TaskDTO, error) {
	if !c.IsValid() {
		return TaskDTO{}, ErrInvalidAPIConfig
	}
	cleanGID, err := parseCLIValidGID(gid)
	if err != nil {
		return TaskDTO{}, err
	}
	norm, err := parseCLITagList(tags)
	if err != nil {
		return TaskDTO{}, err
	}
	if !allowEmpty && len(norm) == 0 {
		return TaskDTO{}, fmt.Errorf("%w: at least one tag is required", ErrInvalidArgs)
	}
	if norm == nil {
		norm = []string{}
	}
	return doAPIJSON[TaskDTO](ctx, c, method, "/api/v2/tasks/"+cleanGID+"/tags", struct {
		Tags []string `json:"tags"`
	}{Tags: norm})
}

func parseCLICategoryName(raw string) (task.CategoryName, error) {
	cat, err := task.ParseCategoryName(raw)
	if err != nil {
		return algebraic.Zero[task.CategoryName](), fmt.Errorf("%w: invalid category %q: %w", ErrInvalidArgs, redactFlagError(raw), err)
	}
	return cat, nil
}

func parseCLITagName(raw string) (task.TagName, error) {
	tg, err := task.ParseTagName(raw)
	if err != nil {
		return algebraic.Zero[task.TagName](), fmt.Errorf("%w: invalid tag %q: %w", ErrInvalidArgs, redactFlagError(raw), err)
	}
	return tg, nil
}

func parseCLITagList(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	parsed := make([]task.TagName, len(raw))
	for i, s := range raw {
		tg, err := parseCLITagName(s)
		if err != nil {
			return nil, err
		}
		parsed[i] = tg
	}
	norm, err := task.NormalizeTagNames(parsed)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	out := make([]string, len(norm))
	for i, tg := range norm {
		out[i] = tg.String()
	}
	return out, nil
}

func escapeCategoryPath(name task.CategoryName) string {
	segs := name.Segments()
	escaped := make([]string, len(segs))
	for i, seg := range segs {
		escaped[i] = url.PathEscape(seg)
	}
	return strings.Join(escaped, "/")
}

type optCategoryFlag struct {
	dst *algebraic.Option[string]
}

func (f *optCategoryFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *optCategoryFlag) Set(raw string) error {
	cat, err := task.ParseCategoryName(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(cat.String())
	return nil
}

type tagListFlag struct {
	dst *[]string
}

func (f *tagListFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return strings.Join(*f.dst, ",")
}

func (f *tagListFlag) Set(raw string) error {
	if raw == "" {
		return fmt.Errorf("tag must not be empty")
	}
	parts := strings.Split(raw, ",")
	combined := append(make([]string, 0, len(*f.dst)+len(parts)), *f.dst...)
	for _, p := range parts {
		if p == "" {
			return fmt.Errorf("tag list contains empty element")
		}
		combined = append(combined, p)
	}
	norm, err := parseCLITagList(combined)
	if err != nil {
		return err
	}
	*f.dst = norm
	return nil
}
