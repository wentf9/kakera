package api

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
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

type CategoryListResponse struct {
	Items []CategoryDTO `json:"items"`
}

type CreateCategoryRequest struct {
	Name string `json:"name"`
	UpdateCategoryRequest
}

type UpdateCategoryRequest struct {
	SaveDir          *string        `json:"save_dir,omitempty"`
	TempDir          *string        `json:"temp_dir,omitempty"`
	MaxDownloadLimit jsontext.Value `json:"max_download_limit,omitempty"`
	MaxUploadLimit   jsontext.Value `json:"max_upload_limit,omitempty"`
	SeedRatio        *float64       `json:"seed_ratio,omitempty"`
	SeedTime         jsontext.Value `json:"seed_time,omitempty"`
	BTSequential     *bool          `json:"bt_sequential,omitempty"`
	Options          map[string]any `json:"options,omitempty"`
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
	Category string `json:"category"`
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
	safe := s.Category.Options.Redacted()
	dto := CategoryDTO{
		Name:      s.Category.Name.String(),
		Options:   mapCategoryOptionLayerToMap(safe),
		TaskCount: s.TaskCount,
		CreatedAt: formatTimestamp(s.Category.CreatedAt),
		UpdatedAt: formatTimestamp(s.Category.UpdatedAt),
	}
	if v, ok := safe.Dir.Get(); ok {
		dto.SaveDir = &v
	}
	if v, ok := safe.TempDir.Get(); ok {
		dto.TempDir = &v
	}
	if v, ok := safe.MaxDownloadLimit.Get(); ok {
		str := v.String()
		dto.MaxDownloadLimit = &str
	}
	if v, ok := safe.MaxUploadLimit.Get(); ok {
		str := v.String()
		dto.MaxUploadLimit = &str
	}
	if v, ok := safe.SeedRatio.Get(); ok {
		dto.SeedRatio = &v
	}
	if v, ok := safe.SeedTime.Get(); ok {
		str := v.String()
		dto.SeedTime = &str
	}
	if v, ok := safe.SequentialDownload.Get(); ok {
		dto.BTSequential = &v
	}
	return dto
}

func mapCategoryOptionLayerToMap(opts option.CategoryOptionLayer) map[string]any {
	safe := opts.Redacted()
	out := make(map[string]any, len(safe.LegacyPassthrough))
	for k, v := range safe.LegacyPassthrough {
		if !option.IsReadOnlyRuntimeKey(k) {
			out[k] = v
		}
	}
	putOpt(out, option.KeyDir, safe.Dir)
	putOpt(out, option.KeyTempDir, safe.TempDir)
	putOpt(out, option.KeyMaxConnectionPerServer, safe.MaxConnectionPerServer)
	putOpt(out, option.KeySplit, safe.Split)
	putOptStringer(out, option.KeyMinSplitSize, safe.MinSplitSize)
	putOptStringer(out, option.KeyMaxDownloadLimit, safe.MaxDownloadLimit)
	putOptStringer(out, option.KeyMaxUploadLimit, safe.MaxUploadLimit)
	if v, ok := safe.Header.Get(); ok {
		if v == nil {
			out[option.KeyHeader] = []string{}
		} else {
			out[option.KeyHeader] = slices.Clone(v)
		}
	}
	putOpt(out, option.KeyAllProxy, safe.AllProxy)
	putOpt(out, option.KeyUserAgent, safe.UserAgent)
	putOpt(out, option.KeyReferer, safe.Referer)
	putOpt(out, option.KeySeedRatio, safe.SeedRatio)
	putOptStringer(out, option.KeySeedTime, safe.SeedTime)
	putOpt(out, option.KeyMaxTries, safe.MaxTries)
	putOptStringer(out, option.KeyRetryWait, safe.RetryWait)
	putOptStringer(out, option.KeyTimeout, safe.Timeout)
	putOptStringer(out, option.KeyConnectTimeout, safe.ConnectTimeout)
	putOptStringer(out, option.KeyLowestSpeedLimit, safe.LowestSpeedLimit)
	putOpt(out, option.KeyAutoFileRenaming, safe.AutoFileRenaming)
	putOpt(out, option.KeyAllowOverwrite, safe.AllowOverwrite)
	putOpt(out, option.KeyContinue, safe.Continue)
	putOpt(out, option.KeyCheckCertificate, safe.CheckCertificate)
	putOpt(out, option.KeySequentialDownload, safe.SequentialDownload)
	return out
}

func putOpt[T any](m map[string]any, k string, opt algebraic.Option[T]) {
	if v, ok := opt.Get(); ok {
		m[k] = v
	}
}

func putOptStringer[T fmt.Stringer](m map[string]any, k string, opt algebraic.Option[T]) {
	if v, ok := opt.Get(); ok {
		m[k] = v.String()
	}
}

func normalizeCategoryOptionKey(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "save_dir" {
		return option.KeyDir
	}
	return normalizeOptionKey(trimmed)
}

func decodeCategoryOptionLayerMap(raw map[string]any) (option.CategoryOptionLayer, error) {
	var layer option.CategoryOptionLayer
	keys := slices.Sorted(maps.Keys(raw))
	seen := make(map[string]string, len(keys))
	for _, k := range keys {
		normKey := normalizeCategoryOptionKey(k)
		if prevKey, dup := seen[normKey]; dup {
			return option.CategoryOptionLayer{}, fmt.Errorf("%w: duplicate option %q (conflicting keys %q and %q)", engine.ErrInvalidOption, normKey, prevKey, k)
		}
		seen[normKey] = k
		if raw[k] == nil {
			return option.CategoryOptionLayer{}, fmt.Errorf("%w: option %q must not be null", engine.ErrInvalidOption, normKey)
		}
		if err := applyOptionMapEntry(&layer, normKey, raw[k]); err != nil {
			return option.CategoryOptionLayer{}, err
		}
	}
	if err := layer.ValidateCategoryScope(); err != nil {
		return option.CategoryOptionLayer{}, wrapOptionErr(err)
	}
	return layer, nil
}

func buildCategoryOptionLayer(req *UpdateCategoryRequest) (option.CategoryOptionLayer, error) {
	var layer option.CategoryOptionLayer
	if len(req.Options) > 0 {
		var err error
		layer, err = decodeCategoryOptionLayerMap(req.Options)
		if err != nil {
			return option.CategoryOptionLayer{}, err
		}
	}
	if req.SaveDir != nil {
		layer.Dir = algebraic.Some(*req.SaveDir)
	}
	if req.TempDir != nil {
		layer.TempDir = algebraic.Some(*req.TempDir)
	}
	if br, ok, err := decodeByteRateJSONValue("max_download_limit", req.MaxDownloadLimit); err != nil {
		return option.CategoryOptionLayer{}, err
	} else if ok {
		layer.MaxDownloadLimit = algebraic.Some(br)
	}
	if br, ok, err := decodeByteRateJSONValue("max_upload_limit", req.MaxUploadLimit); err != nil {
		return option.CategoryOptionLayer{}, err
	} else if ok {
		layer.MaxUploadLimit = algebraic.Some(br)
	}
	if req.SeedRatio != nil {
		layer.SeedRatio = algebraic.Some(*req.SeedRatio)
	}
	if d, ok, err := decodeSeedTimeJSONValue(req.SeedTime); err != nil {
		return option.CategoryOptionLayer{}, err
	} else if ok {
		layer.SeedTime = algebraic.Some(d)
	}
	if req.BTSequential != nil {
		layer.SequentialDownload = algebraic.Some(*req.BTSequential)
	}
	if err := layer.ValidateCategoryScope(); err != nil {
		return option.CategoryOptionLayer{}, wrapOptionErr(err)
	}
	return layer, nil
}

func decodeSeedTimeJSONValue(raw jsontext.Value) (algebraic.Duration, bool, error) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return algebraic.ZeroDuration(), false, nil
	}
	var val any
	if err := jsonv2.Unmarshal(raw, &val); err != nil {
		return algebraic.ZeroDuration(), false, fmt.Errorf("%w: seed_time must be a duration string or number", engine.ErrInvalidOption)
	}
	d, err := optMinutesDuration(option.KeySeedTime, val)
	if err != nil {
		return algebraic.ZeroDuration(), false, err
	}
	return d, true, nil
}

func decodeCategoryOptionPatchMap(raw map[string]any) (engine.CategoryOptionPatch, error) {
	if raw == nil {
		return engine.CategoryOptionPatch{}, fmt.Errorf("%w: patch object is required", ErrBadRequest)
	}
	var layer option.CategoryOptionLayer
	setKeys := make(map[string]struct{})
	clearKeys := make(map[string]struct{})
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		if err := applyCategoryPatchField(&layer, setKeys, clearKeys, k, raw[k]); err != nil {
			return engine.CategoryOptionPatch{}, err
		}
	}
	for k := range clearKeys {
		if option.IsFirstClassKey(k) && !option.IsCategoryScopeKey(k) {
			return engine.CategoryOptionPatch{}, fmt.Errorf("%w: option %q is not allowed in category scope", engine.ErrInvalidOption, k)
		}
		if _, set := setKeys[k]; set {
			return engine.CategoryOptionPatch{}, fmt.Errorf("%w: option %q cannot be both set and cleared", engine.ErrInvalidOption, k)
		}
	}
	if err := layer.ValidateCategoryScope(); err != nil {
		return engine.CategoryOptionPatch{}, wrapOptionErr(err)
	}
	return engine.CategoryOptionPatch{
		Layer:     layer,
		ClearKeys: slices.Sorted(maps.Keys(clearKeys)),
	}, nil
}

func applyCategoryPatchField(layer *option.CategoryOptionLayer, setKeys, clearKeys map[string]struct{}, field string, val any) error {
	switch field {
	case "save_dir", "temp_dir", "max_download_limit", "max_upload_limit", "seed_ratio", "seed_time", "bt_sequential":
		return applyCategoryPatchEntry(layer, setKeys, clearKeys, normalizeCategoryOptionKey(field), val)
	case "options":
		optsMap, ok := val.(map[string]any)
		if !ok || optsMap == nil {
			return fmt.Errorf("%w: options must be a JSON object", engine.ErrInvalidOption)
		}
		for _, k := range slices.Sorted(maps.Keys(optsMap)) {
			if err := applyCategoryPatchEntry(layer, setKeys, clearKeys, normalizeCategoryOptionKey(k), optsMap[k]); err != nil {
				return err
			}
		}
		return nil
	case "clear_keys":
		return appendCategoryClearKeys(clearKeys, val)
	default:
		return fmt.Errorf("%w: unknown category patch field %q", engine.ErrInvalidOption, redact.Text(field))
	}
}

func applyCategoryPatchEntry(layer *option.CategoryOptionLayer, setKeys, clearKeys map[string]struct{}, normKey string, val any) error {
	if val == nil {
		clearKeys[normKey] = struct{}{}
		return nil
	}
	if _, dup := setKeys[normKey]; dup {
		return fmt.Errorf("%w: duplicate option %q in patch", engine.ErrInvalidOption, normKey)
	}
	if err := applyOptionMapEntry(layer, normKey, val); err != nil {
		return err
	}
	setKeys[normKey] = struct{}{}
	return nil
}

func appendCategoryClearKeys(clearKeys map[string]struct{}, val any) error {
	rawList, ok := val.([]any)
	if !ok {
		return fmt.Errorf("%w: clear_keys must be a string array", engine.ErrInvalidOption)
	}
	for i, elem := range rawList {
		s, ok := elem.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf("%w: clear_keys[%d] must be a non-empty string", engine.ErrInvalidOption, i)
		}
		clearKeys[normalizeCategoryOptionKey(s)] = struct{}{}
	}
	return nil
}

func parseOptionalCategoryAndTags(catPtr *string, rawTags []string) (algebraic.Option[task.CategoryName], []task.TagName, error) {
	catOpt := algebraic.None[task.CategoryName]()
	if catPtr != nil && *catPtr != "" {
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
