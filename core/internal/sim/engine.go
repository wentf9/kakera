package sim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ProtocolEngine  = (*SimProtocolEngine)(nil)
	_ ports.ProtocolSession = (*SimProtocolSession)(nil)
)

var ErrSessionClosed = errors.New("sim: protocol session closed")

const (
	defaultSimEngineSteps       = 4
	defaultSimEngineTotalLength = 4096
)

type SimSessionBehavior struct {
	ResolveDelay      time.Duration
	StepDelay         time.Duration
	Steps             int
	TotalLength       int64
	ETag              string
	LastModified      string
	AcceptRanges      bool
	StartError        error
	ResolveError      error
	ResolveErrorKind  task.ErrorKind
	TransferError     error
	TransferErrorKind task.ErrorKind
	ErrorAtStep       int
	HoldUntilStopped  bool
	Peers             []ports.PeerInfo
}

type SimEngineConfig struct {
	Protocol        task.Protocol
	Schemes         []string
	Clock           ports.Clock
	DefaultBehavior SimSessionBehavior
	BehaviorHook    func(t *task.Task, opts option.EffectiveTaskOptions) SimSessionBehavior
}

type SimProtocolEngine struct {
	protocol task.Protocol
	schemes  []string
	clock    ports.Clock

	mu              sync.Mutex
	defaultBehavior SimSessionBehavior
	behaviorHook    func(t *task.Task, opts option.EffectiveTaskOptions) SimSessionBehavior
	activeSessions  atomic.Int64
}

func NewSimProtocolEngine(cfg SimEngineConfig) *SimProtocolEngine {
	proto := cfg.Protocol
	if !proto.IsValid() {
		proto = task.ProtocolHTTP
	}
	schemes := slices.Clone(cfg.Schemes)
	if len(schemes) == 0 {
		schemes = defaultSchemesForProtocol(proto)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = NewSynctestClock(time.Time{})
	}
	return &SimProtocolEngine{
		protocol:        proto,
		schemes:         schemes,
		clock:           clk,
		defaultBehavior: cfg.DefaultBehavior,
		behaviorHook:    cfg.BehaviorHook,
	}
}

func defaultSchemesForProtocol(proto task.Protocol) []string {
	switch proto {
	case task.ProtocolHTTP:
		return []string{"http://", "https://"}
	case task.ProtocolBitTorrent:
		return []string{"magnet:", "bt://"}
	case task.ProtocolHLS:
		return []string{"hls+http://", "hls+https://"}
	case task.ProtocolFTP:
		return []string{"ftp://", "ftps://"}
	case task.ProtocolSFTP:
		return []string{"sftp://"}
	case task.ProtocolWebDAV:
		return []string{"webdav://", "webdavs://"}
	case task.ProtocolS3:
		return []string{"s3://"}
	case task.ProtocolDASH:
		return []string{"dash+http://", "dash+https://"}
	default:
		return nil
	}
}

func (e *SimProtocolEngine) Protocol() task.Protocol {
	if e == nil {
		return task.ProtocolInvalid
	}
	return e.protocol
}

func (e *SimProtocolEngine) CanHandle(uri string) bool {
	if e == nil || uri == "" {
		return false
	}
	lower := strings.ToLower(uri)
	for _, prefix := range e.schemes {
		if strings.HasPrefix(lower, strings.ToLower(prefix)) {
			return true
		}
	}
	return false
}

func (e *SimProtocolEngine) SetDefaultBehavior(b SimSessionBehavior) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.defaultBehavior = b
	e.mu.Unlock()
}

func (e *SimProtocolEngine) SetBehaviorHook(fn func(t *task.Task, opts option.EffectiveTaskOptions) SimSessionBehavior) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.behaviorHook = fn
	e.mu.Unlock()
}

func (e *SimProtocolEngine) ActiveSessions() int {
	if e == nil {
		return 0
	}
	return int(e.activeSessions.Load())
}

func (e *SimProtocolEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if e == nil || ctx == nil || t == nil || cb == nil {
		return nil, ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.Protocol != e.protocol {
		return nil, fmt.Errorf("%w: protocol %s not handled by %s engine", ports.ErrInvalidArgument, t.Protocol, e.protocol)
	}
	behavior := e.resolveBehavior(t, opts)
	if behavior.StartError != nil {
		return nil, behavior.StartError
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	initialProg := t.Progress.Clone()
	totalLen := resolveSessionTotalLength(behavior, t)
	initialProg.TotalLength = totalLen
	if initialProg.CompletedLength > totalLen && totalLen >= 0 {
		initialProg.CompletedLength = totalLen
	}
	sess := &SimProtocolSession{
		engine:   e,
		task:     t.Clone(),
		opts:     opts.Clone(),
		cb:       cb,
		behavior: behavior,
		totalLen: totalLen,
		nursery:  nursery,
		progress: initialProg,
		peers:    slices.Clone(behavior.Peers),
		doneCh:   make(chan struct{}),
	}
	e.activeSessions.Add(1)
	if err := nursery.Go(sess.run); err != nil {
		sess.markInactive()
		_ = nursery.Close()
		return nil, err
	}
	return sess, nil
}

func (e *SimProtocolEngine) resolveBehavior(t *task.Task, opts option.EffectiveTaskOptions) SimSessionBehavior {
	e.mu.Lock()
	b := e.defaultBehavior
	hook := e.behaviorHook
	e.mu.Unlock()
	if hook != nil {
		b = hook(t, opts)
	}
	return b
}

func resolveSessionTotalLength(b SimSessionBehavior, t *task.Task) int64 {
	if b.TotalLength > 0 {
		return b.TotalLength
	}
	if t.Progress.TotalLength > 0 {
		return t.Progress.TotalLength
	}
	return defaultSimEngineTotalLength
}

type SimProtocolSession struct {
	engine   *SimProtocolEngine
	task     task.Task
	cb       ports.SessionCallbacks
	behavior SimSessionBehavior
	totalLen int64
	nursery  *conc.Nursery
	doneCh   chan struct{}

	inactiveOnce sync.Once
	stopping     atomic.Bool

	mu          sync.Mutex
	opts        option.EffectiveTaskOptions
	uris        []string
	progress    task.TaskProgress
	metrics     task.TaskLiveMetrics
	peers       []ports.PeerInfo
	paused      bool
	canceled    bool
	finished    bool
	updateCount int
	lastUpdate  algebraic.Option[ports.SessionUpdate]
}

func (s *SimProtocolSession) Pause(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.paused = true
	s.finished = true
	s.metrics = task.TaskLiveMetrics{}
	s.mu.Unlock()
	return s.stopSession()
}

func (s *SimProtocolSession) Cancel(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.canceled = true
	s.finished = true
	s.metrics = task.TaskLiveMetrics{}
	s.mu.Unlock()
	return s.stopSession()
}

func (s *SimProtocolSession) stopSession() error {
	s.stopping.Store(true)
	_ = s.nursery.Close()
	s.markInactive()
	return nil
}

func (s *SimProtocolSession) UpdateOptions(update ports.SessionUpdate) error {
	if s == nil {
		return ports.ErrInvalidArgument
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished || s.stopping.Load() {
		return ErrSessionClosed
	}
	cp := ports.SessionUpdate{
		Options: update.Options.Clone(),
	}
	if uris, ok := update.URIs.Get(); ok {
		clonedURIs := slices.Clone(uris)
		cp.URIs = algebraic.Some(clonedURIs)
		s.uris = clonedURIs
	}
	if prios, ok := update.FilePriorities.Get(); ok {
		cp.FilePriorities = algebraic.Some(slices.Clone(prios))
	}
	s.opts = cp.Options
	s.updateCount++
	s.lastUpdate = algebraic.Some(cp)
	return nil
}

func (s *SimProtocolSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	if s == nil {
		return task.TaskProgress{}, task.TaskLiveMetrics{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress.Clone(), s.metrics.Clone()
}

func (s *SimProtocolSession) Peers() []ports.PeerInfo {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.peers)
}

func (s *SimProtocolSession) WasPaused() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

func (s *SimProtocolSession) WasCanceled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.canceled
}

func (s *SimProtocolSession) UpdateCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateCount
}

func (s *SimProtocolSession) LastUpdate() (ports.SessionUpdate, bool) {
	if s == nil {
		return ports.SessionUpdate{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastUpdate.Get()
}

func (s *SimProtocolSession) Done() <-chan struct{} {
	return s.doneCh
}

func (s *SimProtocolSession) markInactive() {
	s.inactiveOnce.Do(func() {
		s.engine.activeSessions.Add(-1)
	})
}

func (s *SimProtocolSession) run(runCtx context.Context) error {
	defer close(s.doneCh)
	defer s.markInactive()
	defer s.nursery.Cancel(nil)

	if err := s.runResolvePhase(runCtx); err != nil {
		return nil
	}
	if err := s.runTransferPhase(runCtx); err != nil {
		return nil
	}
	if s.behavior.HoldUntilStopped {
		<-runCtx.Done()
		return nil
	}
	if s.stopping.Load() || runCtx.Err() != nil {
		return nil
	}
	s.mu.Lock()
	s.finished = true
	s.metrics = task.TaskLiveMetrics{}
	s.mu.Unlock()
	s.cb.OnCompleted()
	return nil
}

func (s *SimProtocolSession) runResolvePhase(runCtx context.Context) error {
	if s.behavior.ResolveDelay > 0 {
		if err := s.engine.clock.Sleep(runCtx, s.behavior.ResolveDelay); err != nil {
			return err
		}
	}
	if s.stopping.Load() {
		return ErrSessionClosed
	}
	if err := runCtx.Err(); err != nil {
		return err
	}
	if s.behavior.ResolveError != nil {
		s.reportError(s.behavior.ResolveErrorKind, s.behavior.ResolveError)
		return s.behavior.ResolveError
	}
	meta := ports.ResolvedMetadata{
		Name:         s.task.Name,
		TotalLength:  s.totalLen,
		Files:        slices.Clone(s.task.Files),
		ETag:         s.behavior.ETag,
		LastModified: s.behavior.LastModified,
		AcceptRanges: s.behavior.AcceptRanges,
	}
	if err := s.cb.OnMetadataResolved(runCtx, meta); err != nil {
		s.reportError(task.ErrorUnknown, err)
		return err
	}
	if s.stopping.Load() {
		return ErrSessionClosed
	}
	if err := runCtx.Err(); err != nil {
		return err
	}
	s.cb.OnStateHint(task.StateActive)
	return nil
}

func (s *SimProtocolSession) runTransferPhase(runCtx context.Context) error {
	steps := s.behavior.Steps
	if steps <= 0 {
		steps = defaultSimEngineSteps
	}
	errStep := s.behavior.ErrorAtStep
	if s.behavior.TransferError != nil && errStep <= 0 {
		errStep = 1
	}
	for step := 1; step <= steps; step++ {
		if s.behavior.StepDelay > 0 {
			if err := s.engine.clock.Sleep(runCtx, s.behavior.StepDelay); err != nil {
				return err
			}
		}
		if s.stopping.Load() {
			return ErrSessionClosed
		}
		if err := runCtx.Err(); err != nil {
			return err
		}
		if s.behavior.TransferError != nil && step == errStep {
			s.reportError(s.behavior.TransferErrorKind, s.behavior.TransferError)
			return s.behavior.TransferError
		}
		prog, metrics := s.advanceProgress(step, steps)
		s.cb.OnProgress(prog, metrics)
	}
	return nil
}

func (s *SimProtocolSession) advanceProgress(step, steps int) (task.TaskProgress, task.TaskLiveMetrics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totalLen > 0 {
		target := (s.totalLen * int64(step)) / int64(steps)
		if target > s.progress.CompletedLength {
			nextSegs, err := s.progress.Segments.Add(s.progress.CompletedLength, target)
			if err == nil {
				s.progress.Segments = nextSegs
			} else {
				s.progress.Segments = interval.Empty()
			}
			s.progress.CompletedLength = target
		}
	}
	s.metrics.Connections = 1
	return s.progress.Clone(), s.metrics.Clone()
}

func (s *SimProtocolSession) reportError(kind task.ErrorKind, err error) {
	if s.stopping.Load() {
		return
	}
	if !kind.IsError() {
		kind = task.ErrorUnknown
	}
	s.mu.Lock()
	s.finished = true
	s.metrics = task.TaskLiveMetrics{}
	s.mu.Unlock()
	s.cb.OnError(kind, err)
}
