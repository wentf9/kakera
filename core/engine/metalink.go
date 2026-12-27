package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

// AddMetalinkRequest 描述向引擎提交 Metalink（v4/v3）文档以拆分创建任务的请求。
// 行为约定：
//   - 若 Options.SelectFile 已设置，按 0-based 索引筛选文档内的 <file> 条目，且不向子任务继续透传 SelectFile；
//   - 仅选中单个文件时，显式 Options.Out 与 Options.Checksum 会覆盖 Metalink 声明；
//   - 选中多个文件时，禁止显式指定 Options.Out 或 Options.Checksum（请使用 Options.Dir 指定目标目录），
//     各文件自动使用其声明的相对路径与最强受支持摘要。
type AddMetalinkRequest struct {
	MetaBlob []byte
	Options  option.TaskOptions
	Category algebraic.Option[task.CategoryName]
	Tags     []task.TagName
	Position algebraic.Option[int]
	Paused   bool
}

// AddMetalink 解析 Metalink 文档、完成全量预校验后按选中文件依次入队，返回已创建的任务列表。
func (f *TasksFacade) AddMetalink(ctx context.Context, req AddMetalinkRequest) ([]*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if cs, ok := req.Options.Checksum.Get(); ok && !cs.IsValid() {
		return nil, fmt.Errorf("%w: empty or unparsed checksum", ErrInvalidChecksum)
	}
	if err := req.Options.Validate(); err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}

	meta, err := task.ParseMetalinkMeta(req.MetaBlob)
	if err != nil {
		return nil, f.mapMetalinkParseErr(runCtx, err)
	}
	selected, err := selectMetalinkFiles(meta.Files, req.Options.SelectFile)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	subReqs, err := buildMetalinkSubRequests(req, selected)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	if err := f.engine.sched.PrecheckAddURIs(runCtx, subReqs); err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}

	created := make([]*task.Task, 0, len(subReqs))
	for _, subReq := range subReqs {
		t, addErr := f.engine.sched.AddURI(runCtx, subReq)
		if addErr != nil {
			return created, f.engine.mapOpErr(runCtx, addErr)
		}
		created = append(created, t)
	}
	return created, nil
}

func (f *TasksFacade) mapMetalinkParseErr(runCtx context.Context, err error) error {
	mapped := f.engine.mapOpErr(runCtx, err)
	if errors.Is(mapped, ErrEngineClosed) ||
		errors.Is(mapped, ErrInvalidChecksum) ||
		errors.Is(mapped, ErrInvalidPath) ||
		errors.Is(mapped, ErrInvalidOption) {
		return mapped
	}
	return wrapSentinel(ErrInvalidOption, mapped)
}

func selectMetalinkFiles(files []task.MetalinkFile, selectOpt algebraic.Option[option.FileSelection]) ([]task.MetalinkFile, error) {
	sel, hasSel := selectOpt.Get()
	if !hasSel {
		return files, nil
	}
	if !sel.IsValid() {
		return nil, fmt.Errorf("%w: invalid select-file", option.ErrInvalidFileSelection)
	}
	ranges := sel.Ranges()
	if len(ranges) > 0 && ranges[len(ranges)-1].Hi >= len(files) {
		return nil, fmt.Errorf("%w: selection %q out of range for %d metalink files", option.ErrInvalidFileSelection, sel.String(), len(files))
	}
	selected := make([]task.MetalinkFile, 0, len(files))
	for i, mf := range files {
		if sel.Contains(i) {
			selected = append(selected, mf)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("%w: selection %q matched zero metalink files", option.ErrInvalidFileSelection, sel.String())
	}
	return selected, nil
}

func buildMetalinkSubRequests(req AddMetalinkRequest, files []task.MetalinkFile) ([]scheduler.AddURIRequest, error) {
	if len(files) > 1 {
		if req.Options.Out.IsSome() {
			return nil, fmt.Errorf("%w: out option is only supported when metalink selects a single file", ErrInvalidOption)
		}
		if req.Options.Checksum.IsSome() {
			return nil, fmt.Errorf("%w: checksum option is only supported when metalink selects a single file", ErrInvalidOption)
		}
	}

	posVal, hasPos := req.Position.Get()
	basePos := max(posVal, 0)
	reqs := make([]scheduler.AddURIRequest, 0, len(files))

	for i, mf := range files {
		uris := mf.SelectProtocolMirrorURIs()
		if len(uris) == 0 {
			return nil, fmt.Errorf("%w: metalink file %q has no usable mirror URIs", ErrInvalidURI, mf.Name)
		}
		subOpts := req.Options.Clone()
		// 单文件子任务不再继承 Metalink 层的 select-file 选项。
		subOpts.SelectFile = algebraic.None[option.FileSelection]()
		if subOpts.Out.IsNone() {
			subOpts.Out = algebraic.Some(mf.Name)
		}
		if subOpts.Checksum.IsNone() && mf.Checksum.IsSome() {
			subOpts.Checksum = mf.Checksum
		}

		var subPos algebraic.Option[int]
		if hasPos {
			if i > math.MaxInt-basePos {
				subPos = algebraic.Some(math.MaxInt)
			} else {
				subPos = algebraic.Some(basePos + i)
			}
		}

		reqs = append(reqs, scheduler.AddURIRequest{
			URIs:     uris,
			Options:  subOpts,
			Category: req.Category,
			Tags:     slices.Clone(req.Tags),
			Position: subPos,
			Paused:   req.Paused,
		})
	}
	return reqs, nil
}
