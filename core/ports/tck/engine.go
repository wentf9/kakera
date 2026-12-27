package tck

import (
	"context"
	"sync"
	"testing"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type ProtocolEngineCase struct {
	Engine          ports.ProtocolEngine
	ValidURIs       []string
	InvalidURIs     []string
	CompleteTask    func(t *testing.T) (*task.Task, option.EffectiveTaskOptions)
	LongRunningTask func(t *testing.T) (*task.Task, option.EffectiveTaskOptions)
	FatalErrorTask  func(t *testing.T) (*task.Task, option.EffectiveTaskOptions)
	UpdatedOptions  func(base option.EffectiveTaskOptions) ports.SessionUpdate
	Pacer           Pacer
}

type ProtocolEngineFactory struct {
	NewCase func(t *testing.T) ProtocolEngineCase
	Bubble  Bubble
}

func RunProtocolEngineSuite(t *testing.T, factory ProtocolEngineFactory) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: ProtocolEngineFactory.NewCase is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, ProtocolEngineFactory)
	}{
		{"ProtocolAndCanHandle", engineProtocolAndCanHandle},
		{"StartCompletesCallbacks", engineStartCompletes},
		{"UpdateOptionsAndPause", engineUpdateOptionsAndPause},
		{"CancelStopsCleanly", engineCancel},
		{"FatalErrorCallback", engineFatalError},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func makeEngineCase(t *testing.T, f ProtocolEngineFactory) ProtocolEngineCase {
	t.Helper()
	c := f.NewCase(t)
	if c.Engine == nil || len(c.ValidURIs) == 0 || len(c.InvalidURIs) == 0 ||
		c.CompleteTask == nil || c.LongRunningTask == nil || c.FatalErrorTask == nil {
		t.Fatal("tck: ProtocolEngineCase requires Engine, ValidURIs, InvalidURIs, CompleteTask, LongRunningTask, and FatalErrorTask")
	}
	return c
}

type recordedCallbacks struct {
	mu           sync.Mutex
	metaCount    int
	lastMeta     ports.ResolvedMetadata
	progressCnt  int
	lastProgress task.TaskProgress
	lastMetrics  task.TaskLiveMetrics
	stateHints   []task.TaskStateKind
	completed    bool
	errKind      task.ErrorKind
	errVal       error

	metaCh     chan struct{}
	progressCh chan struct{}
	doneCh     chan struct{}
	errCh      chan struct{}
	metaOnce   sync.Once
	progOnce   sync.Once
	doneOnce   sync.Once
	errOnce    sync.Once
}

func newRecordedCallbacks() *recordedCallbacks {
	return &recordedCallbacks{
		metaCh:     make(chan struct{}),
		progressCh: make(chan struct{}),
		doneCh:     make(chan struct{}),
		errCh:      make(chan struct{}),
	}
}

func (r *recordedCallbacks) OnMetadataResolved(ctx context.Context, meta ports.ResolvedMetadata) error {
	if ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	r.metaCount++
	r.lastMeta = meta.Clone()
	r.mu.Unlock()
	r.metaOnce.Do(func() { close(r.metaCh) })
	return nil
}

func (r *recordedCallbacks) OnProgress(progress task.TaskProgress, metrics task.TaskLiveMetrics) {
	r.mu.Lock()
	r.progressCnt++
	r.lastProgress = progress.Clone()
	r.lastMetrics = metrics.Clone()
	r.mu.Unlock()
	r.progOnce.Do(func() { close(r.progressCh) })
}

func (r *recordedCallbacks) OnStateHint(state task.TaskStateKind) {
	r.mu.Lock()
	r.stateHints = append(r.stateHints, state)
	r.mu.Unlock()
}

func (r *recordedCallbacks) OnCompleted() {
	r.mu.Lock()
	r.completed = true
	r.mu.Unlock()
	r.doneOnce.Do(func() { close(r.doneCh) })
}

func (r *recordedCallbacks) OnError(kind task.ErrorKind, err error) {
	r.mu.Lock()
	r.errKind = kind
	r.errVal = err
	r.mu.Unlock()
	r.errOnce.Do(func() { close(r.errCh) })
}

func engineProtocolAndCanHandle(t *testing.T, f ProtocolEngineFactory) {
	c := makeEngineCase(t, f)
	if !c.Engine.Protocol().IsValid() {
		t.Errorf("tck: ProtocolEngine.Protocol() = %v, want valid Protocol", c.Engine.Protocol())
	}
	for _, uri := range c.ValidURIs {
		if !c.Engine.CanHandle(uri) {
			t.Errorf("tck: CanHandle(%q) = false, want true", uri)
		}
	}
	for _, uri := range c.InvalidURIs {
		if c.Engine.CanHandle(uri) {
			t.Errorf("tck: CanHandle(%q) = true, want false", uri)
		}
	}
	if c.Engine.CanHandle("") {
		t.Error("tck: CanHandle(\"\") = true, want false")
	}
	if opt, ok := c.Engine.(ports.OptionalProtocolEngine); ok {
		verifyOptionalEngineConcurrentReads(t, c.Engine, opt)
	}
}

func verifyOptionalEngineConcurrentReads(t *testing.T, eng ports.ProtocolEngine, opt ports.OptionalProtocolEngine) {
	t.Helper()
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 4 {
			if goErr := n.Go(func(_ context.Context) error {
				for range 32 {
					_ = opt.IsEnabled()
					if !eng.Protocol().IsValid() {
						t.Errorf("tck: OptionalProtocolEngine.Protocol() invalid: %v", eng.Protocol())
						return nil
					}
				}
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tck: concurrent OptionalProtocolEngine check: %v", err)
	}
}

func engineStartCompletes(t *testing.T, f ProtocolEngineFactory) {
	c := makeEngineCase(t, f)
	tk, opts := c.CompleteTask(t)
	cb := newRecordedCallbacks()

	beforeSession := goleak.IgnoreCurrent()

	sess, err := c.Engine.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("tck: ProtocolEngine.Start(CompleteTask): %v", err)
	}
	if sess == nil {
		t.Fatal("tck: ProtocolEngine.Start returned nil session")
	}

	await(t, c.Pacer, cb.doneCh, "ProtocolEngine OnCompleted")

	cb.mu.Lock()
	metaCnt := cb.metaCount
	metaFiles := len(cb.lastMeta.Files)
	progCnt := cb.progressCnt
	completed := cb.completed
	errKind := cb.errKind
	errVal := cb.errVal
	cb.mu.Unlock()

	if metaCnt == 0 {
		t.Error("tck: OnMetadataResolved was not invoked before completion")
	}
	if progCnt == 0 {
		t.Error("tck: OnProgress was not invoked before completion")
	}
	if !completed {
		t.Error("tck: OnCompleted was not recorded")
	}
	if errKind != task.ErrorNone || errVal != nil {
		t.Errorf("tck: unexpected OnError(%v, %v) on completing task", errKind, errVal)
	}
	snap, metrics := sess.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Errorf("tck: Session.Snapshot() progress invalid: %v", err)
	}
	fileCount := metaFiles
	if fileCount == 0 {
		fileCount = len(tk.Files)
	}
	if err := metrics.Validate(fileCount, task.StateCompleted); err != nil {
		t.Errorf("tck: Session.Snapshot() metrics invalid: %v", err)
	}
	_ = sess.Peers()

	goleak.VerifyNone(t, beforeSession)
}

func engineUpdateOptionsAndPause(t *testing.T, f ProtocolEngineFactory) {
	c := makeEngineCase(t, f)
	tk, opts := c.LongRunningTask(t)
	cb := newRecordedCallbacks()

	beforeSession := goleak.IgnoreCurrent()

	sess, err := c.Engine.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("tck: ProtocolEngine.Start(LongRunningTask): %v", err)
	}
	if sess == nil {
		t.Fatal("tck: ProtocolEngine.Start returned nil session")
	}

	var upd ports.SessionUpdate
	if c.UpdatedOptions != nil {
		upd = c.UpdatedOptions(opts)
	} else {
		nextOpts := opts.Clone()
		nextOpts.MaxDownloadLimit = mustRate(t, 512<<10)
		upd = ports.SessionUpdate{Options: nextOpts}
	}
	if err := sess.UpdateOptions(upd); err != nil {
		_ = sess.Cancel(context.Background())
		t.Fatalf("tck: ProtocolSession.UpdateOptions: %v", err)
	}

	cb.mu.Lock()
	if cb.errVal != nil || cb.errKind != task.ErrorNone {
		t.Errorf("tck: UpdateOptions disrupted active session with OnError(%v, %v)", cb.errKind, cb.errVal)
	}
	cb.mu.Unlock()

	if err := sess.Pause(context.Background()); err != nil {
		t.Fatalf("tck: ProtocolSession.Pause: %v", err)
	}
	goleak.VerifyNone(t, beforeSession)
}

func engineCancel(t *testing.T, f ProtocolEngineFactory) {
	c := makeEngineCase(t, f)
	tk, opts := c.LongRunningTask(t)
	cb := newRecordedCallbacks()

	beforeSession := goleak.IgnoreCurrent()

	sess, err := c.Engine.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("tck: ProtocolEngine.Start(LongRunningTask for cancel): %v", err)
	}
	if sess == nil {
		t.Fatal("tck: ProtocolEngine.Start returned nil session")
	}

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("tck: ProtocolSession.Cancel: %v", err)
	}
	goleak.VerifyNone(t, beforeSession)
}

func engineFatalError(t *testing.T, f ProtocolEngineFactory) {
	c := makeEngineCase(t, f)
	tk, opts := c.FatalErrorTask(t)
	cb := newRecordedCallbacks()

	beforeSession := goleak.IgnoreCurrent()

	sess, err := c.Engine.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("tck: ProtocolEngine.Start(FatalErrorTask) returned synchronous error %v; expected async OnError callback", err)
	}
	if sess == nil {
		t.Fatal("tck: ProtocolEngine.Start returned nil session")
	}

	await(t, c.Pacer, cb.errCh, "ProtocolEngine OnError")

	cb.mu.Lock()
	kind := cb.errKind
	errVal := cb.errVal
	completed := cb.completed
	cb.mu.Unlock()

	if !kind.IsError() {
		t.Errorf("tck: OnError kind = %v, want valid concrete ErrorKind", kind)
	}
	if errVal == nil {
		t.Error("tck: OnError err = nil, want non-nil error")
	}
	if completed {
		t.Error("tck: OnCompleted must not fire on fatal error")
	}

	goleak.VerifyNone(t, beforeSession)
}
