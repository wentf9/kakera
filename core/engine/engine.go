package engine

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine/internal/assembly"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/ports"
)

//kakera:opaque
//kakera:failclosed
type Engine struct {
	lifecycle     *assembly.OpLifecycle
	sched         *scheduler.Scheduler
	bus           *events.SystemBus
	stream        *events.OperationStream
	hooks         ports.HookDispatcher
	tasks         *TasksFacade
	queue         *QueueFacade
	runtimeConfig *RuntimeConfigFacade
	stats         *StatsFacade
	events        *EventsFacade
	categories    *CategoriesFacade
	tags          *TagsFacade
	initialized   bool

	closeStarted atomic.Bool
	closeDone    chan struct{}
}

type initFactory struct {
	newBus        func(events.SystemBusConfig) (*events.SystemBus, error)
	newStream     func(events.OperationStreamConfig) (*events.OperationStream, error)
	newRangeSteal func(rangesteal.Config) (*rangesteal.Engine, error)
	newScheduler  func(scheduler.Config) (*scheduler.Scheduler, error)
}

func defaultInitFactory() initFactory {
	return initFactory{
		newBus:        events.NewSystemBus,
		newStream:     events.NewOperationStream,
		newRangeSteal: rangesteal.New,
		newScheduler:  scheduler.New,
	}
}

func New(cfg Config) (*Engine, error) {
	return newWithFactory(cfg, defaultInitFactory())
}

func newWithFactory(cfg Config, factory initFactory) (*Engine, error) {
	nc, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return nil, err
	}

	var rollbacks []func()
	committed := false
	defer func() {
		if committed {
			return
		}
		for i := len(rollbacks) - 1; i >= 0; i-- {
			rollbacks[i]()
		}
	}()

	globalLimiter, err := limiter.NewBucket(nc.cfg.Clock, nc.initialRateBps, 0)
	if err != nil {
		return nil, mapError(err)
	}

	bus, err := factory.newBus(nc.busCfg)
	if err != nil {
		return nil, mapError(err)
	}
	rollbacks = append(rollbacks, bus.Close)

	stream, err := factory.newStream(nc.streamCfg)
	if err != nil {
		return nil, mapError(err)
	}
	rollbacks = append(rollbacks, stream.Close)

	lifecycle := assembly.NewOpLifecycle()
	rollbacks = append(rollbacks, func() { _ = lifecycle.Close(ErrEngineClosed) })

	engines, err := buildProtocolEngines(nc, globalLimiter, factory.newRangeSteal)
	if err != nil {
		return nil, mapError(err)
	}

	eng := &Engine{
		lifecycle:   lifecycle,
		bus:         bus,
		stream:      stream,
		hooks:       nc.cfg.Hooks,
		initialized: true,
		closeDone:   make(chan struct{}),
	}

	sched, err := factory.newScheduler(scheduler.Config{
		Repo:                  nc.cfg.Repo,
		FS:                    nc.cfg.FS,
		Clock:                 nc.cfg.Clock,
		Entropy:               nc.cfg.Entropy,
		Engines:               engines,
		Bus:                   bus,
		Stream:                stream,
		StreamBuffer:          nc.streamCfg.Buffer,
		Hooks:                 nc.cfg.Hooks,
		GlobalLimiter:         globalLimiter,
		GlobalOptions:         algebraic.Some(nc.globalOpts.Clone()),
		DomainResolver:        nc.cfg.DomainResolver,
		DefaultTargetDir:      nc.cfg.DefaultTargetDir,
		DefaultTempDir:        nc.cfg.DefaultTempDir,
		PartSuffix:            nc.cfg.PartSuffix,
		ProgressFlushInterval: nc.cfg.ProgressFlushInterval,
		AutoResumeOnBootstrap: algebraic.Some(nc.cfg.AutoResumeOnBootstrap),
		DuplicatePolicy:       nc.dupPolicy,
	})
	if err != nil {
		return nil, mapError(err)
	}

	eng.sched = sched
	eng.tasks = &TasksFacade{engine: eng}
	eng.queue = &QueueFacade{engine: eng}
	eng.runtimeConfig = &RuntimeConfigFacade{engine: eng}
	eng.stats = &StatsFacade{engine: eng}
	eng.events = &EventsFacade{engine: eng}
	eng.categories = &CategoriesFacade{engine: eng}
	eng.tags = &TagsFacade{engine: eng}
	committed = true
	return eng, nil
}

func buildProtocolEngines(
	nc normalizedConfig,
	globalLimiter *limiter.Bucket,
	newRangeSteal func(rangesteal.Config) (*rangesteal.Engine, error),
) ([]ports.ProtocolEngine, error) {
	extraCount := len(nc.extraEngines)
	if nc.useBuiltInHTTP {
		extraCount++
	}
	engines := make([]ports.ProtocolEngine, 0, extraCount)
	// ExtraEngines must precede built-in rangesteal so specialized http(s) matchers (e.g. HLS .m3u8) win over catch-all HTTP.
	engines = append(engines, nc.extraEngines...)
	if nc.useBuiltInHTTP {
		rs, err := newRangeSteal(rangesteal.Config{
			Fetcher:           nc.cfg.RangeFetcher,
			SinkFactory:       nc.cfg.DiskSinkFactory,
			FS:                nc.cfg.FS,
			Clock:             nc.cfg.Clock,
			GlobalLimiter:     globalLimiter,
			PartSuffix:        nc.cfg.PartSuffix,
			ReadBufferSize:    nc.cfg.RangeStealConfig.ReadBufferSize,
			ProgressInterval:  nc.cfg.RangeStealConfig.ProgressInterval,
			WatchdogInterval:  nc.cfg.RangeStealConfig.WatchdogInterval,
			StallTimeout:      nc.cfg.RangeStealConfig.StallTimeout,
			SlowGracePeriod:   nc.cfg.RangeStealConfig.SlowGracePeriod,
			MaxConnectionsCap: nc.cfg.RangeStealConfig.MaxConnectionsCap,
		})
		if err != nil {
			return nil, err
		}
		engines = append(engines, rs)
	}
	return engines, nil
}

func (e *Engine) IsValid() bool {
	return e != nil && e.initialized
}

func (e *Engine) EnabledProtocols() []task.Protocol {
	if !e.IsValid() {
		return nil
	}
	return e.sched.EnabledProtocols()
}

func (e *Engine) Bootstrap(ctx context.Context) error {
	runCtx, release, err := e.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()
	return e.mapOpErr(runCtx, e.sched.Bootstrap(runCtx))
}

func (e *Engine) Close(ctx context.Context) error {
	if !e.IsValid() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if e.closeStarted.CompareAndSwap(false, true) {
		defer close(e.closeDone)
		return e.performClose(ctx)
	}
	select {
	case <-e.closeDone:
		return nil
	default:
	}
	select {
	case <-e.closeDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) performClose(ctx context.Context) error {
	var errs []error
	if err := e.drainInFlightOps(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := e.shutdownScheduler(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := e.flushAndCloseHooks(ctx); err != nil {
		errs = append(errs, err)
	}
	e.closeEventStreams()
	return errors.Join(errs...)
}

func (e *Engine) drainInFlightOps(ctx context.Context) error {
	waitCh := e.lifecycle.BeginClose(nil)
	e.lifecycle.Cancel(ErrEngineClosed)
	return e.lifecycle.WaitDrain(ctx, waitCh)
}

func (e *Engine) shutdownScheduler(ctx context.Context) error {
	return e.sched.Shutdown(ctx)
}

func (e *Engine) flushAndCloseHooks(ctx context.Context) error {
	if e.hooks == nil {
		return nil
	}
	return errors.Join(e.hooks.Flush(ctx), e.hooks.Close())
}

func (e *Engine) closeEventStreams() {
	e.stream.Close()
	e.bus.Close()
}

func (e *Engine) Tasks() *TasksFacade {
	if !e.IsValid() {
		return &TasksFacade{}
	}
	return e.tasks
}

func (e *Engine) Queue() *QueueFacade {
	if !e.IsValid() {
		return &QueueFacade{}
	}
	return e.queue
}

func (e *Engine) RuntimeConfig() *RuntimeConfigFacade {
	if !e.IsValid() {
		return &RuntimeConfigFacade{}
	}
	return e.runtimeConfig
}

func (e *Engine) Stats() *StatsFacade {
	if !e.IsValid() {
		return &StatsFacade{}
	}
	return e.stats
}

func (e *Engine) Events() *EventsFacade {
	if !e.IsValid() {
		return &EventsFacade{}
	}
	return e.events
}

func (e *Engine) Categories() *CategoriesFacade {
	if !e.IsValid() {
		return &CategoriesFacade{}
	}
	return e.categories
}

func (e *Engine) Tags() *TagsFacade {
	if !e.IsValid() {
		return &TagsFacade{}
	}
	return e.tags
}

func (e *Engine) beginOp(ctx context.Context) (context.Context, func(), error) {
	if !e.IsValid() {
		return nil, nil, ErrEngineClosed
	}
	runCtx, release, err := e.lifecycle.BeginOp(ctx)
	if err != nil {
		return nil, nil, mapError(err)
	}
	return runCtx, release, nil
}

func (e *Engine) mapOpErr(runCtx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if runCtx != nil && errors.Is(context.Cause(runCtx), ErrEngineClosed) {
		return wrapSentinel(ErrEngineClosed, err)
	}
	if (!e.IsValid() || e.lifecycle.IsClosed()) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return wrapSentinel(ErrEngineClosed, err)
	}
	return mapError(err)
}
