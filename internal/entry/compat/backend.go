package compat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

type (
	TorrentURLFetcher func(ctx context.Context, rawURL, cookie string) ([]byte, error)
	DiskSpaceFunc     func(ctx context.Context, dir string) (uint64, error)
	BTRuntimeInfoFunc func() BTRuntimeInfo

	BTRuntimeInfo struct {
		ListenPort int
		EnableDHT  bool
		EnablePEX  bool
		EnableLPD  bool
	}
	TaskSearcher interface {
		Search(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error)
	}
	TaskLookup interface {
		TaskSearcher
		Get(ctx context.Context, id task.TaskID) (*task.Task, error)
		FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error)
	}
	CategoryCreator interface {
		Create(ctx context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error)
	}
)

var (
	_ TaskSearcher    = (*engine.TasksFacade)(nil)
	_ TaskLookup      = (*engine.TasksFacade)(nil)
	_ CategoryCreator = (*engine.CategoriesFacade)(nil)
)

func ListBTTasks(ctx context.Context, tasks TaskSearcher) ([]*task.Task, error) {
	if tasks == nil {
		return nil, engine.ErrEngineClosed
	}
	res, err := tasks.Search(ctx, engine.TaskFilter{Protocols: []task.Protocol{task.ProtocolBitTorrent}})
	if err != nil {
		return nil, err
	}
	out := make([]*task.Task, 0, len(res.Items))
	for _, t := range res.Items {
		if t != nil && t.Protocol == task.ProtocolBitTorrent && t.State != task.StateRemoved {
			out = append(out, t)
		}
	}
	return out, nil
}

func TaskHash(t *task.Task) string {
	if t == nil {
		return ""
	}
	if ih, ok := t.InfoHash.Get(); ok && ih.IsValid() {
		return strings.ToLower(ih.String())
	}
	if t.ID.IsValid() {
		return strings.ToLower(t.ID.String())
	}
	return ""
}

func ResolveBTTasksByHashes(ctx context.Context, lookup TaskLookup, rawHashes string) ([]*task.Task, error) {
	if lookup == nil {
		return nil, engine.ErrEngineClosed
	}
	selectAll, tokens := parseHashTokens(rawHashes)
	if selectAll {
		return ListBTTasks(ctx, lookup)
	}
	if len(tokens) == 0 {
		return []*task.Task{}, nil
	}
	out := make([]*task.Task, 0, len(tokens))
	seen := make(map[task.TaskID]struct{}, len(tokens))
	for _, tok := range tokens {
		items, err := lookupHashToken(ctx, lookup, tok)
		if err != nil {
			return nil, err
		}
		for _, t := range items {
			if _, dup := seen[t.ID]; dup {
				continue
			}
			seen[t.ID] = struct{}{}
			out = append(out, t)
		}
	}
	return out, nil
}

func parseHashTokens(rawHashes string) (bool, []string) {
	var tokens []string
	seen := make(map[string]struct{})
	for part := range strings.SplitSeq(rawHashes, "|") {
		tok := strings.ToLower(strings.TrimSpace(part))
		if tok == "" {
			continue
		}
		if tok == "all" {
			return true, nil
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
	}
	return false, tokens
}

func lookupHashToken(ctx context.Context, lookup TaskLookup, tok string) ([]*task.Task, error) {
	switch len(tok) {
	case 40, 64:
		ih, err := task.ParseInfoHash(tok)
		if err != nil {
			return nil, nil
		}
		items, err := lookup.FindByInfoHash(ctx, ih)
		if err != nil {
			return nil, err
		}
		out := make([]*task.Task, 0, len(items))
		for _, t := range items {
			if isActiveBTTask(t) {
				out = append(out, t)
			}
		}
		return out, nil
	case task.TaskIDHexLen:
		id, err := task.ParseTaskID(tok)
		if err != nil {
			return nil, nil
		}
		t, err := lookup.Get(ctx, id)
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				return nil, nil
			}
			return nil, err
		}
		if isActiveBTTask(t) && TaskHash(t) == tok {
			return []*task.Task{t}, nil
		}
		return nil, nil
	default:
		return nil, nil
	}
}

func isActiveBTTask(t *task.Task) bool {
	return t != nil && t.Protocol == task.ProtocolBitTorrent && t.State != task.StateRemoved
}

func EnsureCategoryExists(ctx context.Context, cats CategoryCreator, name, savePath string) (task.CategoryName, error) {
	var zero task.CategoryName
	if cats == nil {
		return zero, engine.ErrEngineClosed
	}
	catName, err := task.ParseCategoryName(name)
	if err != nil {
		return zero, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	var opts option.CategoryOptions
	if trimmedPath := strings.TrimSpace(savePath); trimmedPath != "" {
		opts.Dir = algebraic.Some(trimmedPath)
	}
	if _, err := cats.Create(ctx, engine.CreateCategoryRequest{Name: catName, Options: opts}); err != nil && !errors.Is(err, engine.ErrCategoryExists) {
		return zero, err
	}
	return catName, nil
}

func ComputeContentAndRootPath(t *task.Task) (contentPath, rootPath string) {
	if t == nil || !t.TargetDir.IsValid() {
		return "", ""
	}
	savePath := t.TargetDir.Raw()
	if len(t.Files) == 0 {
		return savePath, ""
	}
	if len(t.Files) == 1 {
		rel := t.Files[0].RelPath
		joined, err := t.TargetDir.Join(rel)
		if err != nil {
			return savePath, ""
		}
		if segs := rel.Segments(); len(segs) > 1 {
			if top, err := joinSingleSegment(t.TargetDir, segs[0]); err == nil {
				return joined.Raw(), top
			}
		}
		return joined.Raw(), ""
	}
	if topSeg := commonTopDir(t.Files); topSeg != "" {
		if top, err := joinSingleSegment(t.TargetDir, topSeg); err == nil {
			return top, top
		}
	}
	return savePath, ""
}

func commonTopDir(files []task.TaskFile) string {
	var common string
	for _, f := range files {
		segs := f.RelPath.Segments()
		if !f.RelPath.IsValid() || len(segs) < 2 {
			return ""
		}
		if common == "" {
			common = segs[0]
		} else if segs[0] != common {
			return ""
		}
	}
	return common
}

func joinSingleSegment(base pathalg.LocalDir, seg string) (string, error) {
	dest, err := pathalg.LocalRootedDestFromComponentsFor(base.Flavor(), seg)
	if err != nil {
		return "", err
	}
	joined, err := base.Join(dest)
	if err != nil {
		return "", err
	}
	return joined.Raw(), nil
}

func RedactedMagnetURI(t *task.Task) string {
	if t == nil {
		return ""
	}
	for _, u := range t.URIs {
		if IsMagnetURI(u) {
			return redact.URL(strings.TrimSpace(u))
		}
	}
	ih, ok := t.InfoHash.Get()
	if !ok || !ih.IsValid() {
		return ""
	}
	var b strings.Builder
	prefix := "magnet:?xt=urn:btih:"
	if ih.Version() == 2 {
		prefix = "magnet:?xt=urn:btmh:1220"
	}
	b.WriteString(prefix)
	b.WriteString(strings.ToLower(ih.String()))
	if t.Name != "" {
		b.WriteString("&dn=")
		b.WriteString(url.QueryEscape(t.Name))
	}
	if len(t.MetaBlob) > 0 {
		if meta, err := task.ParseTorrentDisplayMeta(t.MetaBlob); err == nil {
			for _, tier := range meta.AnnounceList {
				for _, tr := range tier {
					b.WriteString("&tr=")
					b.WriteString(url.QueryEscape(redact.TrackerURL(tr)))
				}
			}
		}
	}
	return redact.URL(b.String())
}

func IsHTTPURL(raw string) bool {
	if hasASCIIControlChar(raw) {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	rest, ok := strings.CutPrefix(lower, "http://")
	if !ok {
		if rest, ok = strings.CutPrefix(lower, "https://"); !ok {
			return false
		}
	}
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		rest = rest[:idx]
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	return rest != "" && rest[0] != ':' && !strings.HasPrefix(rest, "[]") && !strings.ContainsAny(rest, " \t")
}

func IsMagnetURI(raw string) bool {
	if hasASCIIControlChar(raw) {
		return false
	}
	s := strings.TrimSpace(raw)
	return len(s) > len("magnet:") && strings.EqualFold(s[:len("magnet:")], "magnet:")
}

func ValidateCORSAllowOrigin(raw string) (string, error) {
	if hasASCIIControlChar(raw) {
		return "", fmt.Errorf("%w: CORSAllowOrigin contains control characters", ErrInvalidConfig)
	}
	return strings.TrimSpace(raw), nil
}

func SetCORSHeaders(w http.ResponseWriter, origin, methods, allowHeaders, exposeHeaders string) {
	if w == nil || origin == "" {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	for _, kv := range [3][2]string{
		{"Access-Control-Allow-Methods", methods},
		{"Access-Control-Allow-Headers", allowHeaders},
		{"Access-Control-Expose-Headers", exposeHeaders},
	} {
		if kv[1] != "" {
			h.Set(kv[0], kv[1])
		}
	}
}

func hasASCIIControlChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}
