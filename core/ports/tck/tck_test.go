package tck_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
)

type memRepoFull struct {
	*memRepo
	globalOpt option.GlobalOptionLayer
}

func newMemRepoFull() *memRepoFull {
	return &memRepoFull{memRepo: newMemRepo()}
}

func (r *memRepoFull) GetGlobalOptions(_ context.Context) (option.GlobalOptionLayer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.globalOpt.Clone(), nil
}

func (r *memRepoFull) SaveGlobalOptions(_ context.Context, opts option.GlobalOptionLayer, _ time.Time) error {
	if err := opts.ValidateGlobalScope(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.globalOpt = opts.Clone()
	return nil
}

func TestTCK_TaskRepoSuite(t *testing.T) {
	tck.RunTaskRepoSuite(t, func(*testing.T) ports.TaskRepo {
		return newMemRepoFull()
	})
}

type stdTimer struct{ t *time.Timer }

func (s *stdTimer) C() <-chan time.Time        { return s.t.C }
func (s *stdTimer) Stop() bool                 { return s.t.Stop() }
func (s *stdTimer) Reset(d time.Duration) bool { return s.t.Reset(d) }

type stdClock struct{}

func (stdClock) Now() time.Time                  { return time.Now() }
func (stdClock) Since(t time.Time) time.Duration { return time.Since(t) }
func (stdClock) NewTimer(d time.Duration) ports.Timer {
	return &stdTimer{t: time.NewTimer(d)}
}
func (stdClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type manualTimer struct {
	clk    *manualClock
	ch     chan time.Time
	fireAt time.Time
	active bool
}

func (m *manualTimer) C() <-chan time.Time { return m.ch }

func (m *manualTimer) Stop() bool {
	m.clk.mu.Lock()
	defer m.clk.mu.Unlock()
	was := m.active
	m.active = false
	return was
}

func (m *manualTimer) Reset(d time.Duration) bool {
	m.clk.mu.Lock()
	defer m.clk.mu.Unlock()
	was := m.active
	m.active = true
	m.fireAt = m.clk.now.Add(max(d, 0))
	if !m.fireAt.After(m.clk.now) {
		m.active = false
		select {
		case m.ch <- m.clk.now:
		default:
		}
	}
	return was
}

type manualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*manualTimer
}

func newManualClock() *manualClock {
	return &manualClock{now: time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *manualClock) NewTimer(d time.Duration) ports.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &manualTimer{
		clk:    c,
		ch:     make(chan time.Time, 1),
		fireAt: c.now.Add(max(d, 0)),
		active: true,
	}
	if d <= 0 {
		tm.active = false
		tm.ch <- c.now
	} else {
		c.timers = append(c.timers, tm)
	}
	return tm
}

func (c *manualClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	tm := c.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, tm := range c.timers {
		if tm.active && !tm.fireAt.After(c.now) {
			tm.active = false
			select {
			case tm.ch <- c.now:
			default:
			}
		}
	}
}

func TestTCK_ClockAndLimiterSuite_Real(t *testing.T) {
	tck.RunClockAndLimiterSuite(t, tck.ClockFactory{
		NewClock: func(*testing.T) (ports.Clock, func(time.Duration)) {
			return stdClock{}, nil
		},
	})
}

func TestTCK_ClockAndLimiterSuite_Manual(t *testing.T) {
	tck.RunClockAndLimiterSuite(t, tck.ClockFactory{
		NewClock: func(*testing.T) (ports.Clock, func(time.Duration)) {
			clk := newManualClock()
			return clk, clk.Advance
		},
	})
}

func TestTCK_ClockAndLimiterSuite_Synctest(t *testing.T) {
	tck.RunClockAndLimiterSuite(t, tck.ClockFactory{
		NewClock: func(*testing.T) (ports.Clock, func(time.Duration)) {
			return stdClock{}, nil
		},
		Bubble: synctest.Test,
	})
}

type memFetcher struct {
	payload   []byte
	etag      string
	lastMod   string
	suggested string
}

func (f *memFetcher) Probe(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error) {
	if err := ctx.Err(); err != nil {
		return ports.ResourceMeta{}, err
	}
	if len(uris) == 0 {
		return ports.ResourceMeta{}, ports.ErrInvalidArgument
	}
	switch uris[0] {
	case "https://tck.test/ok", "https://tck.test/redirect":
		return ports.ResourceMeta{
			FinalURI:          "https://tck.test/ok",
			ContentLength:     int64(len(f.payload)),
			AcceptRanges:      true,
			ETag:              f.etag,
			LastModified:      f.lastMod,
			SuggestedFileName: f.suggested,
		}, nil
	case "https://tck.test/loop":
		if opts.MaxRedirects > 0 {
			return ports.ResourceMeta{}, ports.ErrFatalRemote
		}
		return ports.ResourceMeta{}, ports.ErrFatalRemote
	case "https://tck.test/unknown":
		return ports.ResourceMeta{
			FinalURI:      uris[0],
			ContentLength: task.UnknownLength,
			AcceptRanges:  false,
		}, nil
	case "https://tck.test/norange":
		return ports.ResourceMeta{FinalURI: uris[0], ContentLength: int64(len(f.payload)), AcceptRanges: false}, nil
	case "https://tck.test/404":
		return ports.ResourceMeta{}, &ports.RemoteError{HTTPStatus: 404}
	case "https://tck.test/403":
		return ports.ResourceMeta{}, &ports.RemoteError{HTTPStatus: 403}
	case "https://tck.test/429":
		return ports.ResourceMeta{}, &ports.RemoteError{HTTPStatus: 429}
	default:
		return ports.ResourceMeta{}, ports.ErrFatalRemote
	}
}

func (f *memFetcher) FetchRange(ctx context.Context, uri string, start, end int64, opts ports.FetchOptions) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if start < 0 || (end >= 0 && end <= start) {
		return nil, ports.ErrInvalidArgument
	}
	switch uri {
	case "https://tck.test/404":
		return nil, &ports.RemoteError{HTTPStatus: 404}
	case "https://tck.test/403":
		return nil, &ports.RemoteError{HTTPStatus: 403}
	case "https://tck.test/429":
		return nil, &ports.RemoteError{HTTPStatus: 429}
	case "https://tck.test/norange":
		if end > start {
			return nil, ports.ErrUnsupportedRange
		}
		return io.NopCloser(bytes.NewReader(f.payload[start:])), nil
	case "https://tck.test/unknown":
		if end > start {
			return nil, ports.ErrUnsupportedRange
		}
		return io.NopCloser(bytes.NewReader(f.payload[:1024])), nil
	case "https://tck.test/slow":
		<-ctx.Done()
		return nil, ctx.Err()
	case "https://tck.test/ok":
		if opts.ExpectedETag != "" && opts.ExpectedETag != f.etag {
			return nil, &ports.RemoteError{Kind: ports.ErrSourceChanged, HTTPStatus: 412, Message: "etag mismatch"}
		}
		if opts.ExpectedLastModified != "" && opts.ExpectedLastModified != f.lastMod {
			return nil, &ports.RemoteError{Kind: ports.ErrSourceChanged, HTTPStatus: 412, Message: "last-modified mismatch"}
		}
		if end < 0 || end > int64(len(f.payload)) {
			end = int64(len(f.payload))
		}
		return io.NopCloser(bytes.NewReader(bytes.Clone(f.payload[start:end]))), nil
	default:
		return nil, ports.ErrFatalRemote
	}
}

type memSinkFactory struct{ fs ports.ScopedRootFS }

func (f *memSinkFactory) OpenSink(_ context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	raf, err := f.fs.OpenRandomAccess(cfg.Dir, cfg.Dest, 0o644)
	if err != nil {
		return nil, err
	}
	if cfg.Preallocate && cfg.TotalLength > 0 {
		if err := raf.Preallocate(cfg.TotalLength); err != nil {
			_ = raf.Close()
			return nil, err
		}
	}
	return &memSink{raf: raf, ack: cfg.OnAckFlushed}, nil
}

type memSink struct {
	mu     sync.Mutex
	raf    ports.RandomAccessFile
	ack    ports.AckFlushedFunc
	closed bool
}

func (s *memSink) Submit(ctx context.Context, offset int64, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if offset < 0 {
		return ports.ErrInvalidArgument
	}
	cp := bytes.Clone(data)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ports.ErrSinkClosed
	}
	if _, err := s.raf.WriteAt(cp, offset); err != nil {
		return err
	}
	if s.ack != nil && len(cp) > 0 {
		s.ack(offset, int64(len(cp)))
	}
	return nil
}

func (s *memSink) Sync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ports.ErrSinkClosed
	}
	return s.raf.Sync()
}

func (s *memSink) FlushAndSync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ports.ErrSinkClosed
	}
	return s.raf.Sync()
}

func (s *memSink) Flush(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ports.ErrSinkClosed
	}
	return nil
}

func (s *memSink) ReadAt(ctx context.Context, dst []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, ports.ErrInvalidArgument
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ports.ErrSinkClosed
	}
	return s.raf.ReadAt(dst, off)
}

func (s *memSink) Size(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ports.ErrSinkClosed
	}
	return s.raf.Size()
}

func (s *memSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.raf.Close()
}

func TestTCK_RangeFetcherAndSinkSuite(t *testing.T) {
	payload := tck.DeterministicPayload(999, 32768)
	fetchF := tck.RangeFetcherFactory{
		NewCase: func(*testing.T) tck.RangeFetcherCase {
			return tck.RangeFetcherCase{
				Fetcher: &memFetcher{
					payload:   payload,
					etag:      `"tck-etag"`,
					lastMod:   "Mon, 15 Jun 2026 12:00:00 GMT",
					suggested: "中文-测试.bin",
				},
				Payload:             payload,
				ValidURI:            "https://tck.test/ok",
				ETag:                `"tck-etag"`,
				LastModified:        "Mon, 15 Jun 2026 12:00:00 GMT",
				SuggestedFileName:   "中文-测试.bin",
				NotFoundURI:         "https://tck.test/404",
				ExpiredURI:          "https://tck.test/403",
				TransientURI:        "https://tck.test/429",
				NoRangeURI:          "https://tck.test/norange",
				SlowURI:             "https://tck.test/slow",
				RedirectURI:         "https://tck.test/redirect",
				TooManyRedirectsURI: "https://tck.test/loop",
				UnknownLengthURI:    "https://tck.test/unknown",
			}
		},
	}
	sinkF := tck.DiskSinkFactoryFixture{
		NewCase: func(*testing.T) tck.DiskSinkCase {
			m := newMemFS(pathalg.LocalPathFlavorPOSIX)
			dir, _ := pathalg.ParseLocalDirFor("/tck/sink", pathalg.LocalPathFlavorPOSIX)
			return tck.DiskSinkCase{
				Factory: &memSinkFactory{fs: m},
				FS:      m,
				Dir:     dir,
			}
		},
	}
	tck.RunRangeFetcherAndSinkSuite(t, fetchF, sinkF)
	t.Run("ReadableDiskSink", func(t *testing.T) {
		tck.RunReadableDiskSinkSuite(t, sinkF)
	})
}

type memEngine struct{}

func (memEngine) Protocol() task.Protocol { return task.ProtocolHTTP }

func (memEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://")
}

func (memEngine) Start(ctx context.Context, tk *task.Task, _ option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	sess := &memSession{nursery: nursery, uri: tk.URIs[0]}
	if err := nursery.Go(func(childCtx context.Context) error {
		switch sess.uri {
		case "https://tck.test/complete":
			_ = cb.OnMetadataResolved(childCtx, ports.ResolvedMetadata{Name: "done.bin", TotalLength: 1024, AcceptRanges: true})
			cb.OnProgress(task.TaskProgress{TotalLength: 1024, CompletedLength: 1024})
			cb.OnCompleted()
		case "https://tck.test/fatal":
			cb.OnError(3, ports.ErrFatalRemote)
		default:
			_ = cb.OnMetadataResolved(childCtx, ports.ResolvedMetadata{Name: "long.bin", TotalLength: 4096, AcceptRanges: true})
			cb.OnProgress(task.TaskProgress{TotalLength: 4096, CompletedLength: 512})
			<-childCtx.Done()
		}
		return nil
	}); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	return sess, nil
}

type memSession struct {
	nursery *conc.Nursery
	uri     string
	updated atomic.Int32
}

func (s *memSession) Pause(_ context.Context) error  { return s.nursery.Close() }
func (s *memSession) Cancel(_ context.Context) error { return s.nursery.Close() }
func (s *memSession) UpdateOptions(_ ports.SessionUpdate) error {
	s.updated.Add(1)
	return nil
}
func (s *memSession) Snapshot() task.TaskProgress {
	return task.TaskProgress{TotalLength: 1024, CompletedLength: 512}
}
func (s *memSession) Peers() []ports.PeerInfo { return nil }

func makeEngineTask(t *testing.T, id task.TaskID, uri string) (*task.Task, option.EffectiveTaskOptions) {
	t.Helper()
	dir, err := pathalg.ParseLocalDirFor("/tck/engine", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	opts, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	return &task.Task{
		ID:        id,
		GID:       gid,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateActive,
		URIs:      []string{uri},
		TargetDir: dir,
	}, opts
}

func TestTCK_ProtocolEngineSuite(t *testing.T) {
	tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
		NewCase: func(*testing.T) tck.ProtocolEngineCase {
			return tck.ProtocolEngineCase{
				Engine:      memEngine{},
				ValidURIs:   []string{"https://example.com/a.bin", "http://example.com/b.bin"},
				InvalidURIs: []string{"magnet:?xt=urn:btih:1234", "ftp://example.com/file"},
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeEngineTask(t, 1, "https://tck.test/complete")
				},
				LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeEngineTask(t, 2, "https://tck.test/long")
				},
				FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeEngineTask(t, 3, "https://tck.test/fatal")
				},
			}
		},
	})
}

func TestTCK_HelpersAndNoErrors(t *testing.T) {
	p1 := tck.DeterministicPayload(42, 128)
	p2 := tck.DeterministicPayload(42, 128)
	if !bytes.Equal(p1, p2) || len(tck.DeterministicPayload(42, 0)) != 0 {
		t.Fatal("DeterministicPayload mismatch")
	}
	if !tck.HostLocalPathFlavor().IsValid() {
		t.Fatal("HostLocalPathFlavor must be valid")
	}
	if errors.Is(ports.ErrDuplicateTask, ports.ErrAlreadyExists) {
		t.Fatal("ErrDuplicateTask and ErrAlreadyExists must be distinct")
	}
}

type memHookDispatcher struct {
	mu        sync.Mutex
	closed    bool
	delivered []ports.HookEvent
}

func (d *memHookDispatcher) Dispatch(ctx context.Context, ev ports.HookEvent) error {
	if ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ev.Validate(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("hook dispatcher closed")
	}
	d.delivered = append(d.delivered, ev.Redacted())
	return nil
}

func (d *memHookDispatcher) Flush(ctx context.Context) error {
	if ctx == nil {
		return ports.ErrInvalidArgument
	}
	return ctx.Err()
}

func (d *memHookDispatcher) Close() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

func (d *memHookDispatcher) Delivered() []ports.HookEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]ports.HookEvent, len(d.delivered))
	for i, ev := range d.delivered {
		out[i] = ev.Clone()
	}
	return out
}

func TestTCK_HookDispatcherSuite(t *testing.T) {
	tck.RunHookDispatcherSuite(t, tck.HookDispatcherFactory{
		NewCase: func(*testing.T) tck.HookDispatcherCase {
			d := &memHookDispatcher{}
			return tck.HookDispatcherCase{
				Dispatcher:      d,
				DeliveredEvents: d.Delivered,
				Flavor:          pathalg.LocalPathFlavorPOSIX,
			}
		},
	})
}

type memSessionCallbacks struct {
	mu    sync.Mutex
	reset bool
}

func (c *memSessionCallbacks) OnMetadataResolved(ctx context.Context, meta ports.ResolvedMetadata) error {
	if ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if meta.ResetProgress {
		c.reset = true
	}
	c.mu.Unlock()
	return nil
}

func (c *memSessionCallbacks) OnProgress(task.TaskProgress)   {}
func (c *memSessionCallbacks) OnStateHint(task.TaskStateKind) {}
func (c *memSessionCallbacks) OnCompleted()                   {}
func (c *memSessionCallbacks) OnError(int, error)             {}

func TestTCK_SessionCallbacksSuite(t *testing.T) {
	tck.RunSessionCallbacksSuite(t, tck.SessionCallbacksFactory{
		NewCase: func(*testing.T) tck.SessionCallbacksCase {
			cb := &memSessionCallbacks{}
			return tck.SessionCallbacksCase{
				Callbacks: cb,
				VerifyResetProgress: func(t *testing.T) {
					cb.mu.Lock()
					reset := cb.reset
					cb.mu.Unlock()
					if !reset {
						t.Fatal("expected ResetProgress to be observed")
					}
				},
			}
		},
	})
}

type memOptionalAndLimitedEngine struct {
	memEngine
	enabled atomic.Bool
	mu      sync.Mutex
	limiter ports.RateLimiter
}

func (e *memOptionalAndLimitedEngine) IsEnabled() bool {
	return e.enabled.Load()
}

func (e *memOptionalAndLimitedEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	e.mu.Lock()
	e.limiter = lim
	e.mu.Unlock()
	return nil
}

func (e *memOptionalAndLimitedEngine) Start(
	ctx context.Context,
	tk *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.mu.Lock()
	lim := e.limiter
	e.mu.Unlock()
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	sess := &memSession{nursery: nursery, uri: tk.URIs[0]}
	if err := nursery.Go(func(childCtx context.Context) error {
		if lim != nil {
			if err := lim.WaitN(childCtx, 1024); err != nil {
				cb.OnError(1, err)
				return nil
			}
		}
		_ = cb.OnMetadataResolved(childCtx, ports.ResolvedMetadata{Name: "done.bin", TotalLength: 1024, AcceptRanges: true})
		cb.OnProgress(task.TaskProgress{TotalLength: 1024, CompletedLength: 1024})
		cb.OnCompleted()
		return nil
	}); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	return sess, nil
}

func TestTCK_OptionalAndGlobalLimiterEngineSuites(t *testing.T) {
	tck.RunOptionalProtocolEngineSuite(t, tck.OptionalProtocolEngineFactory{
		NewCase: func(*testing.T) tck.OptionalProtocolEngineCase {
			eng := &memOptionalAndLimitedEngine{}
			eng.enabled.Store(true)
			return tck.OptionalProtocolEngineCase{
				Engine:     eng,
				Optional:   eng,
				SetEnabled: eng.enabled.Store,
			}
		},
	})
	tck.RunGlobalDownloadLimiterAwareEngineSuite(t, tck.GlobalDownloadLimiterEngineFactory{
		NewCase: func(*testing.T) tck.GlobalDownloadLimiterEngineCase {
			eng := &memOptionalAndLimitedEngine{}
			eng.enabled.Store(true)
			return tck.GlobalDownloadLimiterEngineCase{
				Engine: eng,
				Aware:  eng,
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					return makeEngineTask(t, 11, "https://tck.test/complete")
				},
			}
		},
	})
}
