package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
)

//kakera:opaque
//kakera:failclosed
type LogController struct {
	valid bool
	core  *reloadableLogCore
}

type reloadableLogCore struct {
	mu       sync.RWMutex
	root     slog.Handler
	levelVar *slog.LevelVar
	gen      uint64
	closer   io.Closer
	closed   bool
}

type handlerOpKind uint8

const (
	handlerOpInvalid handlerOpKind = iota
	handlerOpAttrs
	handlerOpGroup
)

type handlerOp struct {
	kind  handlerOpKind
	attrs []slog.Attr
	group string
}

// reloadableHandler lock ordering: always acquire core.mu before reloadableHandler.mu; never acquire core.mu while holding reloadableHandler.mu.
type reloadableHandler struct {
	core *reloadableLogCore
	ops  []handlerOp

	mu        sync.Mutex
	cachedGen uint64
	cached    slog.Handler
}

func NewReloadableLogger(
	w io.Writer,
	closer io.Closer,
	level slog.Level,
	format LogFormat,
) (*slog.Logger, *LogController, error) {
	levelVar := new(slog.LevelVar)
	levelVar.Set(level)
	root, err := newLogHandler(w, levelVar, format)
	if err != nil {
		return nil, nil, err
	}
	core := &reloadableLogCore{
		root:     root,
		levelVar: levelVar,
		gen:      1,
		closer:   closer,
	}
	handler := &reloadableHandler{core: core}
	ctrl := &LogController{valid: true, core: core}
	return slog.New(handler), ctrl, nil
}

func (c *LogController) IsValid() bool {
	if c == nil || !c.valid || c.core == nil {
		return false
	}
	c.core.mu.RLock()
	defer c.core.mu.RUnlock()
	return !c.core.closed
}

func (c *LogController) SetLevel(level slog.Level) {
	if c == nil || !c.valid || c.core == nil {
		return
	}
	c.core.mu.Lock()
	defer c.core.mu.Unlock()
	if c.core.closed {
		return
	}
	c.core.levelVar.Set(level)
}

// Reconfigure closes the owned handle before openFn when sameFilePath is true (Windows file-sharing lock) and swaps to slog.DiscardHandler first so failing/panicking openFn cannot write-after-close.
// openFn runs under core.mu.Lock and must not re-enter this logger.
func (c *LogController) Reconfigure(
	sameFilePath bool,
	openFn func() (io.Writer, io.Closer, error),
	level slog.Level,
	format LogFormat,
) error {
	if c == nil || !c.valid || c.core == nil {
		return fmt.Errorf("%w: cannot reconfigure uninitialized logger", ErrLogControllerClosed)
	}

	c.core.mu.Lock()
	defer c.core.mu.Unlock()

	if c.core.closed {
		return fmt.Errorf("%w: cannot reconfigure closed logger", ErrLogControllerClosed)
	}
	if openFn == nil {
		return fmt.Errorf("%w: nil log opener", ErrInvalidLogConfig)
	}
	if err := validateLogFormat(format); err != nil {
		return err
	}

	var closeErr error
	if sameFilePath && c.core.closer != nil {
		closeErr = wrapLogCloseErr("cli: close previous log writer", c.core.closer.Close())
		c.core.closer = nil
		c.core.root = slog.DiscardHandler
		c.core.gen++
	}

	newW, newCloser, openErr := openFn()
	if openErr != nil {
		return errors.Join(closeErr, fmt.Errorf("cli: open log writer: %w", openErr))
	}

	newRoot, err := newLogHandler(newW, c.core.levelVar, format)
	if err != nil {
		var discardCloseErr error
		if newCloser != nil {
			discardCloseErr = wrapLogCloseErr("cli: close discarded log writer", newCloser.Close())
		}
		return errors.Join(closeErr, err, discardCloseErr)
	}

	oldCloser := c.core.closer
	c.core.levelVar.Set(level)
	c.core.root = newRoot
	c.core.closer = newCloser
	c.core.gen++

	if oldCloser != nil {
		closeErr = wrapLogCloseErr("cli: close previous log writer", oldCloser.Close())
	}
	return closeErr
}

func (c *LogController) Close() error {
	if c == nil || !c.valid || c.core == nil {
		return nil
	}
	c.core.mu.Lock()
	defer c.core.mu.Unlock()
	if c.core.closed {
		return nil
	}
	c.core.closed = true
	c.core.root = slog.DiscardHandler
	c.core.gen++
	closer := c.core.closer
	c.core.closer = nil
	if closer != nil {
		return wrapLogCloseErr("cli: close log writer", closer.Close())
	}
	return nil
}

func wrapLogCloseErr(prefix string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func (h *reloadableHandler) Enabled(ctx context.Context, level slog.Level) bool {
	h.core.mu.RLock()
	defer h.core.mu.RUnlock()
	return h.core.root.Enabled(ctx, level)
}

func (h *reloadableHandler) Handle(ctx context.Context, r slog.Record) error {
	h.core.mu.RLock()
	defer h.core.mu.RUnlock()
	if h.core.closed {
		return nil
	}
	return h.resolveWithCoreRLock().Handle(ctx, r)
}

func (h *reloadableHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	nextOps := make([]handlerOp, len(h.ops)+1)
	copy(nextOps, h.ops)
	nextOps[len(h.ops)] = handlerOp{
		kind:  handlerOpAttrs,
		attrs: slices.Clone(attrs),
	}
	return &reloadableHandler{
		core: h.core,
		ops:  nextOps,
	}
}

func (h *reloadableHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	nextOps := make([]handlerOp, len(h.ops)+1)
	copy(nextOps, h.ops)
	nextOps[len(h.ops)] = handlerOp{
		kind:  handlerOpGroup,
		group: name,
	}
	return &reloadableHandler{
		core: h.core,
		ops:  nextOps,
	}
}

func (h *reloadableHandler) resolveWithCoreRLock() slog.Handler {
	if len(h.ops) == 0 {
		return h.core.root
	}
	gen := h.core.gen
	root := h.core.root

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cachedGen == gen && h.cached != nil {
		return h.cached
	}
	built := root
	for _, op := range h.ops {
		switch op.kind {
		case handlerOpAttrs:
			built = built.WithAttrs(op.attrs)
		case handlerOpGroup:
			built = built.WithGroup(op.group)
		}
	}
	h.cached = built
	h.cachedGen = gen
	return built
}
