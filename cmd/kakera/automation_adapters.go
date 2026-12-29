package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
)

type (
	embeddedScopedFS           = osfs.ScopedFS
	embeddedHTTPClientProvider = automation.HTTPClientProvider
)

// osfsWatchFSAdapter embeds *embeddedScopedFS so WithRoot preserves //kakera:borrowed
// static verification while keeping all struct fields unexported.
//
//kakera:opaque
//kakera:failclosed
type osfsWatchFSAdapter struct {
	*embeddedScopedFS
	valid bool
}

var (
	_ automation.WatchFS    = (*osfsWatchFSAdapter)(nil)
	_ automation.RelocateFS = (*osfsWatchFSAdapter)(nil)
)

func newOSFSWatchFSAdapter(sfs *osfs.ScopedFS) (*osfsWatchFSAdapter, error) {
	if sfs == nil || !sfs.IsValid() {
		return nil, fmt.Errorf("%w: valid ScopedFS is required", automation.ErrInvalidArgument)
	}
	return &osfsWatchFSAdapter{embeddedScopedFS: sfs, valid: true}, nil
}

func (a *osfsWatchFSAdapter) IsValid() bool {
	return a != nil && a.valid && a.embeddedScopedFS != nil && a.embeddedScopedFS.IsValid()
}

func (a *osfsWatchFSAdapter) OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error) {
	if !a.IsValid() {
		return nil, nil, automation.ErrControllerClosed
	}
	rofs, closer, err := osfs.OpenReadOnlyFS(dir)
	if err != nil {
		return nil, nil, normalizeReadOnlyFSErr(err)
	}
	return normalizedReadOnlyFS{base: rofs}, closer, nil
}

func (a *osfsWatchFSAdapter) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	if !a.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	return a.embeddedScopedFS.OpenRandomAccessReadOnly(dir, dest)
}

//kakera:opaque
//kakera:failclosed
type engineTaskEnqueuer struct {
	valid bool
	eng   *engine.Engine
}

var _ automation.TaskEnqueuer = (*engineTaskEnqueuer)(nil)

func newEngineTaskEnqueuer(eng *engine.Engine) (*engineTaskEnqueuer, error) {
	if eng == nil || !eng.IsValid() {
		return nil, fmt.Errorf("%w: valid Engine is required", automation.ErrInvalidArgument)
	}
	return &engineTaskEnqueuer{valid: true, eng: eng}, nil
}

func (e *engineTaskEnqueuer) IsValid() bool {
	return e != nil && e.valid && e.eng != nil && e.eng.IsValid()
}

func (e *engineTaskEnqueuer) AddURI(ctx context.Context, req automation.EnqueueURIRequest) (task.TaskID, error) {
	var zeroID task.TaskID
	if !e.IsValid() {
		return zeroID, automation.ErrControllerClosed
	}
	opts, err := buildAutomationTaskOptions(req.SaveDir)
	if err != nil {
		return zeroID, err
	}
	t, err := e.eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:     slices.Clone(req.URIs),
		Options:  opts,
		Category: req.Category,
		Tags:     slices.Clone(req.Tags),
		InfoHash: req.InfoHash,
		Name:     req.Name,
		Paused:   req.Paused,
	})
	if err != nil {
		return zeroID, mapEngineEnqueueErr(err, req.Category.IsSome())
	}
	return t.ID, nil
}

func (e *engineTaskEnqueuer) AddTorrent(ctx context.Context, req automation.EnqueueTorrentRequest) (task.TaskID, error) {
	var zeroID task.TaskID
	if !e.IsValid() {
		return zeroID, automation.ErrControllerClosed
	}
	opts, err := buildAutomationTaskOptions(req.SaveDir)
	if err != nil {
		return zeroID, err
	}
	t, err := e.eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
		MetaBlob: req.MetaBlob,
		Options:  opts,
		Category: req.Category,
		Tags:     slices.Clone(req.Tags),
		Paused:   req.Paused,
	})
	if err != nil {
		return zeroID, mapEngineEnqueueErr(err, req.Category.IsSome())
	}
	return t.ID, nil
}

func (e *engineTaskEnqueuer) EnsureCategory(ctx context.Context, name task.CategoryName) error {
	if !e.IsValid() {
		return automation.ErrControllerClosed
	}
	_, err := e.eng.Categories().Create(ctx, engine.CreateCategoryRequest{Name: name})
	if err == nil || errors.Is(err, engine.ErrCategoryExists) {
		return nil
	}
	if errors.Is(err, engine.ErrEngineClosed) {
		return fmt.Errorf("%w: %w", automation.ErrControllerClosed, err)
	}
	if errors.Is(err, engine.ErrInvalidOption) {
		return fmt.Errorf("%w: %w", automation.ErrInvalidArgument, err)
	}
	return err
}

func buildAutomationTaskOptions(saveDir string) (option.TaskOptions, error) {
	var opts option.TaskOptions
	if saveDir == "" {
		return opts, nil
	}
	resolved, err := osfs.ResolveLocalDir(saveDir)
	if err != nil {
		return opts, fmt.Errorf("%w: invalid save_dir: %w", automation.ErrInvalidArgument, err)
	}
	opts.Dir = algebraic.Some(resolved.Raw())
	return opts, nil
}

func mapEngineEnqueueErr(err error, hasCategory bool) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, engine.ErrDuplicateTask):
		return fmt.Errorf("%w: %w", automation.ErrDuplicateTask, err)
	case hasCategory && errors.Is(err, engine.ErrNotFound):
		return fmt.Errorf("%w: %w", automation.ErrCategoryNotFound, err)
	case errors.Is(err, engine.ErrEngineClosed):
		return fmt.Errorf("%w: %w", automation.ErrControllerClosed, err)
	case errors.Is(err, engine.ErrInvalidURI), errors.Is(err, engine.ErrInvalidPath), errors.Is(err, engine.ErrInvalidOption):
		return fmt.Errorf("%w: %w", automation.ErrInvalidArgument, err)
	default:
		return err
	}
}

// fetcherHTTPProvider 匿名嵌入未导出接口别名以提升 SubscriptionHTTPClient，
// 同时用具名字段持有 *hosthttp.Fetcher（避免嵌入含 secret.Box 链的结构体触发 secretguard，且不导入 net/http）。
//
//kakera:opaque
//kakera:failclosed
type fetcherHTTPProvider struct {
	embeddedHTTPClientProvider
	fetcher *hosthttp.Fetcher
	valid   bool
}

var _ automation.HTTPClientProvider = (*fetcherHTTPProvider)(nil)

func newFetcherHTTPProvider(fetcher *hosthttp.Fetcher) (*fetcherHTTPProvider, error) {
	if fetcher == nil {
		return nil, fmt.Errorf("%w: Fetcher is required", automation.ErrInvalidArgument)
	}
	return &fetcherHTTPProvider{
		embeddedHTTPClientProvider: fetcher,
		fetcher:                    fetcher,
		valid:                      true,
	}, nil
}

func (p *fetcherHTTPProvider) IsValid() bool {
	return p != nil && p.valid && p.fetcher != nil && p.embeddedHTTPClientProvider != nil
}

func (p *fetcherHTTPProvider) FetchTorrentMeta(
	ctx context.Context,
	rawURL, cookie string,
	maxBytes int64,
	timeout time.Duration,
) ([]byte, error) {
	if !p.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	data, err := p.fetcher.FetchTorrentMeta(ctx, rawURL, cookie, maxBytes, timeout)
	if err == nil {
		return data, nil
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	case errors.Is(err, hosthttp.ErrFetcherClosed), errors.Is(err, hosthttp.ErrInvalidFetcher):
		return nil, fmt.Errorf("%w: %w", automation.ErrControllerClosed, err)
	case errors.Is(err, ports.ErrInvalidArgument):
		return nil, fmt.Errorf("%w: %w", automation.ErrInvalidArgument, err)
	default:
		return nil, err
	}
}
