package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

type CategoryDTO struct {
	Name      string                 `json:"name"`
	Options   CategoryOptionsViewDTO `json:"options"`
	TaskCount int                    `json:"task_count"`
	CreatedAt string                 `json:"created_at"`
	UpdatedAt string                 `json:"updated_at"`
}

type CategoryListResponse struct {
	Items []CategoryDTO `json:"items"`
}

type CreateCategoryRequest struct {
	Name    string                 `json:"name"`
	Options option.CategoryOptions `json:"options,omitzero"`
}

type UpdateCategoryRequest struct {
	Options *option.CategoryOptions `json:"options"`
}

type PatchCategoryRequest struct {
	Options option.CategoryOptionsPatch `json:"options"`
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

type TagListResponse struct {
	Items []TagDTO `json:"items"`
}

type CreateTagsRequest struct {
	Name string   `json:"name,omitempty"`
	Tags []string `json:"tags,omitempty"`
}

type SetTaskCategoryRequest struct {
	Category algebraic.Patch[string] `json:"category"`
}

type TaskTagsRequest struct {
	Tags []string `json:"tags"`
}

func mapTagSummariesToDTOs(items []task.TagSummary) []TagDTO {
	out := make([]TagDTO, len(items))
	for i, item := range items {
		out[i] = TagDTO{
			Name:      item.Name.String(),
			TaskCount: item.TaskCount,
			CreatedAt: formatTimestamp(item.CreatedAt),
		}
	}
	return out
}

func mapCategorySummaryToDTO(s engine.CategorySummary) CategoryDTO {
	return CategoryDTO{
		Name:      s.Category.Name.String(),
		Options:   mapCategoryOptionsToView(s.Category.Options),
		TaskCount: s.TaskCount,
		CreatedAt: formatTimestamp(s.Category.CreatedAt),
		UpdatedAt: formatTimestamp(s.Category.UpdatedAt),
	}
}

func parseOptionalCategoryAndTags(catPtr *string, rawTags []string) (algebraic.Option[task.CategoryName], []task.TagName, error) {
	catOpt := algebraic.None[task.CategoryName]()
	if catPtr != nil {
		parsed, err := task.ParseCategoryName(*catPtr)
		if err != nil {
			return algebraic.None[task.CategoryName](), nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
		catOpt = algebraic.Some(parsed)
	}
	tags, err := parseRawTagsList(rawTags)
	if err != nil {
		return algebraic.None[task.CategoryName](), nil, err
	}
	return catOpt, tags, nil
}

func parseRawTagsList(rawTags []string) ([]task.TagName, error) {
	if len(rawTags) == 0 {
		return nil, nil
	}
	parsed := make([]task.TagName, len(rawTags))
	for i, raw := range rawTags {
		tg, err := task.ParseTagName(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: tags[%d]: %w", engine.ErrInvalidOption, i, err)
		}
		parsed[i] = tg
	}
	norm, err := task.NormalizeTagNames(parsed)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return norm, nil
}

func applyTaxonomyFilterQuery(r *http.Request, filter *engine.TaskFilter) error {
	q := r.URL.Query()
	catUncat := false
	if q.Has("category") {
		vals := q["category"]
		if len(vals) > 1 {
			return fmt.Errorf("%w: category query parameter must not be repeated", engine.ErrInvalidOption)
		}
		if vals[0] == "" {
			catUncat = true
		} else {
			cat, err := task.ParseCategoryName(vals[0])
			if err != nil {
				return fmt.Errorf("%w: invalid category %q: %w", engine.ErrInvalidOption, redact.Text(vals[0]), err)
			}
			filter.Category = algebraic.Some(cat)
		}
	}
	uncat, err := parseBoolQueryParam(r, "uncategorized")
	if err != nil {
		return err
	}
	if uncat && filter.Category.IsSome() {
		return fmt.Errorf("%w: category and uncategorized filters are mutually exclusive", engine.ErrInvalidOption)
	}
	filter.Uncategorized = catUncat || uncat

	if q.Has("tag") {
		tags, tagErr := parseTagQueryParams(q["tag"])
		if tagErr != nil {
			return tagErr
		}
		filter.Tags = tags
	}
	untagged, err := parseBoolQueryParam(r, "untagged")
	if err != nil {
		return err
	}
	if untagged && len(filter.Tags) > 0 {
		return fmt.Errorf("%w: tag and untagged filters are mutually exclusive", engine.ErrInvalidOption)
	}
	filter.Untagged = untagged
	return nil
}

func parseTagQueryParams(values []string) ([]task.TagName, error) {
	var raw []string
	for _, v := range values {
		if v == "" {
			return nil, fmt.Errorf("%w: tag query parameter must not be empty", engine.ErrInvalidOption)
		}
		for part := range strings.SplitSeq(v, ",") {
			if part == "" {
				return nil, fmt.Errorf("%w: tag query parameter contains empty tag", engine.ErrInvalidOption)
			}
			raw = append(raw, part)
		}
	}
	return parseRawTagsList(raw)
}
