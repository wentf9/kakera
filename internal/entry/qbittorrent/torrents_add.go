package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

type categoryCreatorAdapter struct{ b qbBackend }

func (a categoryCreatorAdapter) Create(ctx context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error) {
	return a.b.CreateCategory(ctx, req)
}

type addTorrentParams struct {
	opts     option.TaskOptions
	category algebraic.Option[task.CategoryName]
	tags     []task.TagName
	position algebraic.Option[int]
	paused   bool
	rename   string
	cookie   string
}

func (h *Handler) handleTorrentsAdd(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	isMultipart := isMultipartForm(r.Header.Get("Content-Type"))
	if isMultipart {
		if err := r.ParseMultipartForm(h.maxBodyBytes); err != nil {
			writeEngineError(w, fmt.Errorf("%w: %w", ErrBadRequest, err))
			return
		}
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
	} else if err := r.ParseForm(); err != nil {
		writeEngineError(w, fmt.Errorf("%w: %w", ErrBadRequest, err))
		return
	}

	var fileHeaders []*multipart.FileHeader
	if isMultipart && r.MultipartForm != nil {
		fileHeaders = r.MultipartForm.File["torrents"]
	}
	urls := splitNonEmptyLines(r.PostFormValue("urls"))
	if len(fileHeaders) == 0 && len(urls) == 0 {
		writeText(w, http.StatusUnsupportedMediaType, "Fails.")
		return
	}

	params, err := h.parseAddParams(r.Context(), r)
	if err != nil {
		writeEngineError(w, err)
		return
	}

	added, succeeded, fatalErr := h.submitAddBatch(r.Context(), fileHeaders, urls, params)
	if fatalErr != nil {
		writeEngineError(w, fatalErr)
		return
	}
	if succeeded == 0 {
		writeText(w, http.StatusUnsupportedMediaType, "Fails.")
		return
	}
	if params.rename != "" && len(added) == 1 {
		if _, rErr := h.backend.RenameTask(r.Context(), added[0].ID, params.rename); rErr != nil {
			writeEngineError(w, rErr)
			return
		}
	}
	writeText(w, http.StatusOK, "Ok.")
}

func (h *Handler) parseAddParams(ctx context.Context, r *http.Request) (addTorrentParams, error) {
	var p addTorrentParams
	autoTMM := parseBoolFlag(r.PostFormValue("autoTMM"))
	if sp := strings.TrimSpace(r.PostFormValue("savepath")); sp != "" && !autoTMM {
		p.opts.Dir = algebraic.Some(sp)
	}
	tags, err := parseAddTags(r.PostFormValue("tags"))
	if err != nil {
		return addTorrentParams{}, err
	}
	p.tags = tags
	p.paused = parseBoolFlag(r.PostFormValue("paused")) || parseBoolFlag(r.PostFormValue("stopped"))
	if parseBoolFlag(r.PostFormValue("addToTopOfQueue")) {
		p.position = algebraic.Some(0)
	}
	if err := parseAddNumericOpts(r, &p.opts); err != nil {
		return addTorrentParams{}, err
	}
	if seqRaw := strings.TrimSpace(r.PostFormValue("sequentialDownload")); seqRaw != "" {
		p.opts.SequentialDownload = algebraic.Some(strings.EqualFold(seqRaw, "true"))
	}
	if rawCat := strings.TrimSpace(r.PostFormValue("category")); rawCat != "" {
		catName, err := compat.EnsureCategoryExists(ctx, categoryCreatorAdapter{h.backend}, rawCat, "")
		if err != nil {
			return addTorrentParams{}, err
		}
		p.category = algebraic.Some(catName)
	}
	p.rename = strings.TrimSpace(r.PostFormValue("rename"))
	p.cookie = r.PostFormValue("cookie")
	return p, nil
}

func parseAddNumericOpts(r *http.Request, opts *option.TaskOptions) error {
	if raw := strings.TrimSpace(r.PostFormValue("dlLimit")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("%w: invalid dlLimit", ErrBadRequest)
		}
		if v > 0 {
			rate, rErr := option.NewByteRate(v)
			if rErr != nil {
				return fmt.Errorf("%w: %w", ErrBadRequest, rErr)
			}
			opts.MaxDownloadLimit = algebraic.Some(rate)
		}
	}
	if raw := strings.TrimSpace(r.PostFormValue("upLimit")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("%w: invalid upLimit", ErrBadRequest)
		}
		if v > 0 {
			rate, rErr := option.NewByteRate(v)
			if rErr != nil {
				return fmt.Errorf("%w: %w", ErrBadRequest, rErr)
			}
			opts.MaxUploadLimit = algebraic.Some(rate)
		}
	}
	if err := parseAddShareLimits(r.PostFormValue("ratioLimit"), r.PostFormValue("seedingTimeLimit"), opts); err != nil {
		return err
	}
	return nil
}

func parseAddShareLimits(ratioRaw, seedTimeRaw string, opts *option.TaskOptions) error {
	if raw := strings.TrimSpace(ratioRaw); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("%w: invalid ratioLimit", ErrBadRequest)
		}
		switch {
		case v >= 0:
			opts.SeedRatio = algebraic.Some(v)
		case v == -1:
			opts.SeedRatio = algebraic.Some(0.0)
		case v == -2:
			// inherit global
		default:
			return fmt.Errorf("%w: invalid ratioLimit", ErrBadRequest)
		}
	}
	if raw := strings.TrimSpace(seedTimeRaw); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < -2 || v > math.MaxInt64/int64(time.Minute) {
			return fmt.Errorf("%w: invalid seedingTimeLimit", ErrBadRequest)
		}
		switch {
		case v == -2:
			// inherit global
		case v == -1:
			opts.SeedTime = algebraic.Some(option.SeedTimeUnlimited())
		case v == 0:
			st, sErr := option.SeedTimeDuration(algebraic.ZeroDuration())
			if sErr != nil {
				return fmt.Errorf("%w: %w", ErrBadRequest, sErr)
			}
			opts.SeedTime = algebraic.Some(st)
		default:
			st, sErr := option.SeedTimeDuration(algebraic.FromStdDuration(time.Duration(v) * time.Minute))
			if sErr != nil {
				return fmt.Errorf("%w: %w", ErrBadRequest, sErr)
			}
			opts.SeedTime = algebraic.Some(st)
		}
	}
	return nil
}

func (h *Handler) submitAddBatch(
	ctx context.Context,
	files []*multipart.FileHeader,
	urls []string,
	p addTorrentParams,
) (added []*task.Task, succeeded int, fatalErr error) {
	for _, fh := range files {
		blob, err := readBoundedTorrentPart(fh)
		if err != nil {
			h.logger.Debug("qbittorrent add skipped invalid torrent file part", "err", redact.Error(err))
			continue
		}
		t, err := h.backend.AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: blob, Options: p.opts.Clone(), Category: p.category,
			Tags: p.tags, Position: p.position, Paused: p.paused,
		})
		if ok, fErr := classifyAddOutcome(t, err, &added); fErr != nil {
			return added, succeeded, fErr
		} else if ok {
			succeeded++
		}
	}
	for _, u := range urls {
		t, err := h.submitSingleURL(ctx, u, p)
		if ok, fErr := classifyAddOutcome(t, err, &added); fErr != nil {
			return added, succeeded, fErr
		} else if ok {
			succeeded++
		}
	}
	return added, succeeded, nil
}

func (h *Handler) submitSingleURL(ctx context.Context, rawURL string, p addTorrentParams) (*task.Task, error) {
	switch {
	case compat.IsMagnetURI(rawURL):
		return h.backend.AddURI(ctx, engine.AddURIRequest{
			URIs: []string{rawURL}, Options: p.opts.Clone(), Category: p.category,
			Tags: p.tags, Position: p.position, Paused: p.paused,
		})
	case compat.IsHTTPURL(rawURL):
		if h.torrentFetcher == nil {
			return nil, fmt.Errorf("%w: torrent url fetcher unavailable", ErrBadRequest)
		}
		blob, err := h.torrentFetcher(ctx, rawURL, p.cookie)
		if err != nil {
			h.logger.Debug("qbittorrent add failed fetching torrent url", "url", redact.URL(rawURL), "err", redact.Error(err))
			return nil, err
		}
		return h.backend.AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: blob, Options: p.opts.Clone(), Category: p.category,
			Tags: p.tags, Position: p.position, Paused: p.paused,
		})
	default:
		return nil, engine.ErrUnsupportedProtocol
	}
}

func classifyAddOutcome(t *task.Task, err error, added *[]*task.Task) (bool, error) {
	if err == nil {
		if t != nil {
			*added = append(*added, t)
		}
		return true, nil
	}
	if errors.Is(err, engine.ErrDuplicateTask) {
		return true, nil
	}
	if errors.Is(err, engine.ErrEngineClosed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	return false, nil
}

func readBoundedTorrentPart(fh *multipart.FileHeader) ([]byte, error) {
	if fh.Size > task.MaxTorrentMetaBytes {
		return nil, fmt.Errorf("%w: torrent file exceeds max size", ErrBadRequest)
	}
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	blob, err := io.ReadAll(io.LimitReader(f, task.MaxTorrentMetaBytes+1))
	if err != nil {
		return nil, err
	}
	if len(blob) == 0 || len(blob) > task.MaxTorrentMetaBytes {
		return nil, fmt.Errorf("%w: invalid torrent size", ErrBadRequest)
	}
	return blob, nil
}

func parseAddTags(raw string) ([]task.TagName, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []task.TagName
	for part := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		tg, err := task.ParseTagName(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid tag name", ErrBadRequest)
		}
		out = append(out, tg)
	}
	return out, nil
}

func isMultipartForm(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "multipart/form-data")
}

func parseBoolFlag(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), "true")
}

func splitNonEmptyLines(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
