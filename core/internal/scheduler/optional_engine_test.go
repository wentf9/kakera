package scheduler

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"go.uber.org/goleak"
)

type toggleableTestEngine struct {
	proto    task.Protocol
	prefixes []string
	enabled  atomic.Bool

	canHandleCalls atomic.Int32
	startCalls     atomic.Int32

	mu          sync.Mutex
	dlLimiter   ports.RateLimiter
	dlCalls     int
	ulHistory   []int64
	ulErr       error
	startedGIDs []task.GID
}

var (
	_ ports.ProtocolEngine                   = (*toggleableTestEngine)(nil)
	_ ports.OptionalProtocolEngine           = (*toggleableTestEngine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*toggleableTestEngine)(nil)
	_ ports.GlobalUploadLimitAwareEngine     = (*toggleableTestEngine)(nil)
)

func newToggleableTestEngine(proto task.Protocol, enabled bool, prefixes ...string) *toggleableTestEngine {
	e := &toggleableTestEngine{proto: proto, prefixes: prefixes}
	e.enabled.Store(enabled)
	return e
}

func (e *toggleableTestEngine) Protocol() task.Protocol { return e.proto }
func (e *toggleableTestEngine) IsEnabled() bool         { return e.enabled.Load() }
func (e *toggleableTestEngine) setEnabled(v bool)       { e.enabled.Store(v) }

func (e *toggleableTestEngine) CanHandle(uri string) bool {
	e.canHandleCalls.Add(1)
	for _, p := range e.prefixes {
		if strings.HasPrefix(uri, p) {
			return true
		}
	}
	return false
}

func (e *toggleableTestEngine) Start(
	_ context.Context,
	tk *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.startCalls.Add(1)
	e.mu.Lock()
	e.startedGIDs = append(e.startedGIDs, tk.GID)
	e.mu.Unlock()
	if cb != nil {
		cb.OnStateHint(task.StateActive)
	}
	return &noopWhiteboxSession{}, nil
}

func (e *toggleableTestEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dlLimiter = lim
	e.dlCalls++
	return nil
}

func (e *toggleableTestEngine) SetGlobalUploadLimit(bps int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ulErr != nil {
		return e.ulErr
	}
	e.ulHistory = append(e.ulHistory, bps)
	return nil
}

func (e *toggleableTestEngine) uploadHistory() []int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.ulHistory)
}

func (e *toggleableTestEngine) startedSnapshot() []task.GID {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.startedGIDs)
}

type plainLimiterTestEngine struct {
	proto     task.Protocol
	prefixes  []string
	mu        sync.Mutex
	dlLimiter ports.RateLimiter
	ulHistory []int64
	ulErr     error
}

var (
	_ ports.ProtocolEngine                   = (*plainLimiterTestEngine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*plainLimiterTestEngine)(nil)
	_ ports.GlobalUploadLimitAwareEngine     = (*plainLimiterTestEngine)(nil)
)

func (e *plainLimiterTestEngine) Protocol() task.Protocol { return e.proto }

func (e *plainLimiterTestEngine) CanHandle(uri string) bool {
	for _, p := range e.prefixes {
		if strings.HasPrefix(uri, p) {
			return true
		}
	}
	return false
}

func (e *plainLimiterTestEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if cb != nil {
		cb.OnStateHint(task.StateActive)
	}
	return &noopWhiteboxSession{}, nil
}

func (e *plainLimiterTestEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dlLimiter = lim
	return nil
}

func (e *plainLimiterTestEngine) SetGlobalUploadLimit(bps int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ulErr != nil {
		return e.ulErr
	}
	e.ulHistory = append(e.ulHistory, bps)
	return nil
}

func newOptionalTestScheduler(
	t *testing.T,
	engines []ports.ProtocolEngine,
	yaml option.GlobalOptionLayer,
	offlineImport bool,
) *Scheduler {
	t.Helper()
	dir, err := pathalg.ParseLocalDirFor("/dl", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	s, err := New(Config{
		Repo:             sim.NewSimTaskRepo(),
		FS:               sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX),
		Clock:            sim.NewSynctestClock(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)),
		Entropy:          sim.NewSeededRand(106),
		Engines:          engines,
		StaticLayers:     StaticLayers{YAML: yaml},
		DefaultTargetDir: dir,
		OfflineImport:    offlineImport,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func makeOptionalTestTorrent(name string) []byte {
	const (
		length   = 16384
		pieceLen = 16384
	)
	var buf bytes.Buffer
	buf.WriteString("d4:infod6:lengthi")
	buf.WriteString(strconv.Itoa(length))
	buf.WriteString("e4:name")
	buf.WriteString(strconv.Itoa(len(name)))
	buf.WriteByte(':')
	buf.WriteString(name)
	buf.WriteString("12:piece lengthi")
	buf.WriteString(strconv.Itoa(pieceLen))
	buf.WriteString("e6:pieces20:")
	buf.Write(bytes.Repeat([]byte{0x42}, 20))
	buf.WriteString("ee")
	return buf.Bytes()
}

func mustTestByteRate(t *testing.T, bps int64) option.ByteRate {
	t.Helper()
	r, err := option.NewByteRate(bps)
	if err != nil {
		t.Fatalf("NewByteRate(%d): %v", bps, err)
	}
	return r
}

func TestIsEngineEnabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	if isEngineEnabled(nil) {
		t.Fatal("isEngineEnabled(nil) = true, want false")
	}
	if !isEngineEnabled(noopWhiteboxEngine{}) {
		t.Fatal("plain engine without OptionalProtocolEngine must default to enabled")
	}
	opt := newToggleableTestEngine(task.ProtocolBitTorrent, false, "magnet:")
	if isEngineEnabled(opt) {
		t.Fatal("disabled OptionalProtocolEngine reported enabled")
	}
	opt.setEnabled(true)
	if !isEngineEnabled(opt) {
		t.Fatal("enabled OptionalProtocolEngine reported disabled")
	}
}

func mustNoErr(t *testing.T, label string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
}

func assertProtocolsEqual(t *testing.T, label string, got, want []task.Protocol) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func assertTaskState(t *testing.T, s *Scheduler, gid task.GID, want task.TaskStateKind, label string) *task.Task {
	t.Helper()
	got, err := s.GetTask(context.Background(), gid)
	mustNoErr(t, label+" GetTask", err)
	if got.State != want {
		t.Fatalf("%s state = %s, want %s", label, got.State, want)
	}
	return got
}

func runConcurrentEnabledProtocolsCheck(t *testing.T, ctx context.Context, s *Scheduler, bt *toggleableTestEngine, wantHTTP, wantBoth []task.Protocol) {
	t.Helper()
	nursery, err := conc.NewNursery(ctx)
	mustNoErr(t, "NewNursery", err)
	mustNoErr(t, "nursery.Go writer", nursery.Go(func(_ context.Context) error {
		for i := range 200 {
			bt.setEnabled(i%2 == 0)
		}
		return nil
	}))
	mustNoErr(t, "nursery.Go reader", nursery.Go(func(_ context.Context) error {
		for range 200 {
			got := s.EnabledProtocols()
			if !slices.Equal(got, wantHTTP) && !slices.Equal(got, wantBoth) {
				return errors.New("unexpected protocol snapshot during concurrent toggle")
			}
		}
		return nil
	}))
	mustNoErr(t, "concurrent toggle wait", nursery.Wait())
}

func TestOptionalEngine_EnabledProtocolsToggleAndConcurrency(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		bt1 := newToggleableTestEngine(task.ProtocolBitTorrent, true, "magnet:")
		bt2 := newToggleableTestEngine(task.ProtocolBitTorrent, false, "bt://")
		httpEng := newToggleableTestEngine(task.ProtocolHTTP, true, "http://", "https://")
		initial := []ports.ProtocolEngine{bt1, bt2, httpEng}

		s := newOptionalTestScheduler(t, initial, option.GlobalOptionLayer{}, false)
		defer func() { _ = s.Shutdown(ctx) }()

		var invalid *Scheduler
		if got := invalid.EnabledProtocols(); got != nil {
			t.Fatalf("nil scheduler EnabledProtocols = %v, want nil", got)
		}

		bt2.setEnabled(true)
		wantBoth := []task.Protocol{task.ProtocolHTTP, task.ProtocolBitTorrent}
		wantHTTP := []task.Protocol{task.ProtocolHTTP}
		assertProtocolsEqual(t, "EnabledProtocols", s.EnabledProtocols(), wantBoth)

		bt1.setEnabled(false)
		assertProtocolsEqual(t, "EnabledProtocols with one BT enabled", s.EnabledProtocols(), wantBoth)

		bt2.setEnabled(false)
		assertProtocolsEqual(t, "EnabledProtocols with BT disabled", s.EnabledProtocols(), wantHTTP)

		httpEng.setEnabled(false)
		if got := s.EnabledProtocols(); got != nil {
			t.Fatalf("EnabledProtocols with all disabled = %v, want nil", got)
		}

		httpEng.setEnabled(true)
		runConcurrentEnabledProtocolsCheck(t, ctx, s, bt1, wantHTTP, wantBoth)

		if !slices.Equal(s.cfg.engines, initial) {
			t.Fatal("s.cfg.engines was mutated across toggles")
		}
	})
}

func TestOptionalEngine_AddURIAndAddTorrentAndFindByProtocol(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		hls := newToggleableTestEngine(task.ProtocolHLS, true, "https://cdn.example.com/")
		btPrimary := newToggleableTestEngine(task.ProtocolBitTorrent, true, "magnet:")
		btBackup := newToggleableTestEngine(task.ProtocolBitTorrent, false, "magnet:")
		httpPlain := &plainLimiterTestEngine{proto: task.ProtocolHTTP, prefixes: []string{"http://", "https://"}}

		s := newOptionalTestScheduler(t, []ports.ProtocolEngine{hls, btPrimary, btBackup, httpPlain}, option.GlobalOptionLayer{}, false)
		defer func() { _ = s.Shutdown(ctx) }()

		t1, err := s.AddURI(ctx, AddURIRequest{URIs: []string{"https://cdn.example.com/a.m3u8"}, Paused: true})
		if err != nil || t1.Protocol != task.ProtocolHLS {
			t.Fatalf("AddURI HLS enabled = (%v, %v), want HLS", t1, err)
		}
		hls.setEnabled(false)
		before := hls.canHandleCalls.Load()
		t2, err := s.AddURI(ctx, AddURIRequest{URIs: []string{"https://cdn.example.com/b.m3u8"}, Paused: true})
		if err != nil || t2.Protocol != task.ProtocolHTTP {
			t.Fatalf("AddURI HLS disabled = (%v, %v), want HTTP fallback", t2, err)
		}
		if hls.canHandleCalls.Load() != before {
			t.Fatal("disabled engine CanHandle must not be invoked by validateURIsAndSelectProtocol")
		}

		magnet := "magnet:?xt=urn:btih:1111111111111111111111111111111111111111"
		if _, err := s.AddURI(ctx, AddURIRequest{URIs: []string{magnet}, Paused: true}); err != nil {
			t.Fatalf("AddURI magnet enabled: %v", err)
		}
		if _, err := s.AddTorrent(ctx, AddTorrentRequest{MetaBlob: makeOptionalTestTorrent("one.bin"), Paused: true}); err != nil {
			t.Fatalf("AddTorrent enabled: %v", err)
		}

		btPrimary.setEnabled(false)
		if _, err := s.AddURI(ctx, AddURIRequest{URIs: []string{"magnet:?xt=urn:btih:2222222222222222222222222222222222222222"}, Paused: true}); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Fatalf("AddURI magnet disabled err = %v, want ErrUnsupportedProtocol", err)
		}
		if _, err := s.AddTorrent(ctx, AddTorrentRequest{MetaBlob: makeOptionalTestTorrent("two.bin"), Paused: true}); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Fatalf("AddTorrent disabled err = %v, want ErrUnsupportedProtocol", err)
		}

		btBackup.setEnabled(true)
		if got := s.findEngineByProtocol(task.ProtocolBitTorrent); got != btBackup {
			t.Fatalf("findEngineByProtocol = %v, want btBackup", got)
		}
		if _, err := s.AddTorrent(ctx, AddTorrentRequest{MetaBlob: makeOptionalTestTorrent("three.bin"), Paused: true}); err != nil {
			t.Fatalf("AddTorrent re-enabled: %v", err)
		}
	})
}

func TestOptionalEngine_OfflineImportDoesNotFallbackWhenEngineRegistered(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		bt := newToggleableTestEngine(task.ProtocolBitTorrent, false, "magnet:")
		s := newOptionalTestScheduler(t, []ports.ProtocolEngine{bt}, option.GlobalOptionLayer{}, true)
		defer func() { _ = s.Shutdown(ctx) }()

		magnet := "magnet:?xt=urn:btih:3333333333333333333333333333333333333333"
		if _, err := s.AddURI(ctx, AddURIRequest{URIs: []string{magnet}, Paused: true}); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Fatalf("offlineImport AddURI with disabled engine err = %v, want ErrUnsupportedProtocol", err)
		}
		if _, err := s.AddTorrent(ctx, AddTorrentRequest{MetaBlob: makeOptionalTestTorrent("off.bin"), Paused: true}); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Fatalf("offlineImport AddTorrent with disabled engine err = %v, want ErrUnsupportedProtocol", err)
		}
	})
}

func TestOptionalEngine_FindEngineForTaskBothLoops(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		btPrimary := newToggleableTestEngine(task.ProtocolBitTorrent, false, "magnet:")
		btFallback := newToggleableTestEngine(task.ProtocolBitTorrent, false, "bt://")

		s := newOptionalTestScheduler(t, []ports.ProtocolEngine{btPrimary, btFallback}, option.GlobalOptionLayer{}, false)
		defer func() { _ = s.Shutdown(ctx) }()

		magnetTask := &task.Task{Protocol: task.ProtocolBitTorrent, URIs: []string{"magnet:?xt=urn:btih:4444444444444444444444444444444444444444"}}
		emptyURITask := &task.Task{Protocol: task.ProtocolBitTorrent}

		before := btPrimary.canHandleCalls.Load()
		if got := s.findEngineForTask(magnetTask); got != nil {
			t.Fatalf("findEngineForTask(magnet) with all disabled = %v, want nil", got)
		}
		if btPrimary.canHandleCalls.Load() != before {
			t.Fatal("disabled engine CanHandle must not be invoked by findEngineForTask")
		}
		if got := s.findEngineForTask(emptyURITask); got != nil {
			t.Fatalf("findEngineForTask(empty URI) with all disabled = %v, want nil", got)
		}

		btFallback.setEnabled(true)
		if got := s.findEngineForTask(magnetTask); got != btFallback {
			t.Fatalf("findEngineForTask(magnet) fallback = %v, want btFallback", got)
		}
		if got := s.findEngineForTask(emptyURITask); got != btFallback {
			t.Fatalf("findEngineForTask(empty URI) fallback = %v, want btFallback", got)
		}

		btPrimary.setEnabled(true)
		if got := s.findEngineForTask(magnetTask); got != btPrimary {
			t.Fatalf("findEngineForTask(magnet) primary = %v, want btPrimary", got)
		}
		if got := s.findEngineForTask(emptyURITask); got != btPrimary {
			t.Fatalf("findEngineForTask(empty URI) primary = %v, want btPrimary", got)
		}
	})
}

func TestOptionalEngine_QueuedTaskErrorRecoveryAndNoSlotStarvation(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		httpEng := newToggleableTestEngine(task.ProtocolHTTP, true, "http://", "https://")
		btEng := newToggleableTestEngine(task.ProtocolBitTorrent, true, "magnet:")
		yaml := option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)}

		s := newOptionalTestScheduler(t, []ports.ProtocolEngine{httpEng, btEng}, yaml, false)
		defer func() { _ = s.Shutdown(ctx) }()

		h1, err := s.AddURI(ctx, AddURIRequest{URIs: []string{"https://example.com/1.bin"}})
		mustNoErr(t, "AddURI h1", err)
		synctest.Wait()

		btTask, err := s.AddTorrent(ctx, AddTorrentRequest{MetaBlob: makeOptionalTestTorrent("queued.bin")})
		mustNoErr(t, "AddTorrent btTask", err)
		h3, err := s.AddURI(ctx, AddURIRequest{URIs: []string{"https://example.com/3.bin"}})
		mustNoErr(t, "AddURI h3", err)
		synctest.Wait()

		btEng.setEnabled(false)
		mustNoErr(t, "Pause h1", s.Pause(ctx, h1.GID, true))
		synctest.Wait()

		gotBT := assertTaskState(t, s, btTask.GID, task.StateError, "queued BT task")
		if gotBT.ErrorCode != errCodeUnknown || !strings.Contains(gotBT.ErrorMessage, ErrUnsupportedProtocol.Error()) {
			t.Fatalf("queued BT task error = (code=%d, msg=%q), want (code=%d, substring %q)",
				gotBT.ErrorCode, gotBT.ErrorMessage, errCodeUnknown, ErrUnsupportedProtocol.Error())
		}
		if btEng.startCalls.Load() != 0 {
			t.Fatalf("disabled BT engine Start called %d times, want 0", btEng.startCalls.Load())
		}
		if !slices.Contains(httpEng.startedSnapshot(), h3.GID) {
			t.Fatalf("h3 was not scheduled after BT task failed; started=%v", httpEng.startedSnapshot())
		}

		mustNoErr(t, "Pause h3", s.Pause(ctx, h3.GID, true))
		synctest.Wait()
		btEng.setEnabled(true)

		mustNoErr(t, "UnpauseAll", s.UnpauseAll(ctx))
		synctest.Wait()
		assertTaskState(t, s, btTask.GID, task.StateError, "BT task after UnpauseAll")

		mustNoErr(t, "PauseAll", s.PauseAll(ctx, true))
		synctest.Wait()
		mustNoErr(t, "Unpause btTask", s.Unpause(ctx, btTask.GID))
		synctest.Wait()

		if btEng.startCalls.Load() != 1 {
			t.Fatalf("re-enabled BT engine Start calls = %d, want 1", btEng.startCalls.Load())
		}
		assertTaskState(t, s, btTask.GID, task.StateActive, "BT task after Unpause")
	})
}

func TestOptionalEngine_UpdateURIsAndChangeURIWhileDisabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		btEng := newToggleableTestEngine(task.ProtocolBitTorrent, true, "magnet:")
		s := newOptionalTestScheduler(t, []ports.ProtocolEngine{btEng}, option.GlobalOptionLayer{}, false)
		defer func() { _ = s.Shutdown(ctx) }()

		origMagnet := "magnet:?xt=urn:btih:5555555555555555555555555555555555555555"
		newMagnet := "magnet:?xt=urn:btih:6666666666666666666666666666666666666666"
		webSeed := "https://seed.example.com/file.bin"

		magnetTask, err := s.AddURI(ctx, AddURIRequest{URIs: []string{origMagnet}, Paused: true})
		if err != nil {
			t.Fatalf("AddURI magnet: %v", err)
		}
		torrentTask, err := s.AddTorrent(ctx, AddTorrentRequest{MetaBlob: makeOptionalTestTorrent("uri.bin"), Paused: true})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}

		btEng.setEnabled(false)

		if err := s.UpdateURIs(ctx, magnetTask.GID, []string{newMagnet}); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Fatalf("UpdateURIs disabled err = %v, want ErrUnsupportedProtocol", err)
		}
		if _, _, err := s.ChangeURI(ctx, magnetTask.GID, 1, nil, []string{webSeed}, algebraic.None[int]()); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Fatalf("ChangeURI magnet disabled err = %v, want ErrUnsupportedProtocol", err)
		}
		if _, _, err := s.ChangeURI(ctx, torrentTask.GID, 1, nil, []string{webSeed}, algebraic.None[int]()); !errors.Is(err, ErrUnsupportedProtocol) {
			t.Fatalf("ChangeURI torrent disabled err = %v, want ErrUnsupportedProtocol", err)
		}

		got, err := s.GetTask(ctx, magnetTask.GID)
		if err != nil {
			t.Fatalf("GetTask: %v", err)
		}
		if !slices.Equal(got.URIs, []string{origMagnet}) {
			t.Fatalf("URIs mutated while disabled: %v, want [%s]", got.URIs, origMagnet)
		}

		btEng.setEnabled(true)
		if err := s.UpdateURIs(ctx, magnetTask.GID, []string{newMagnet}); err != nil {
			t.Fatalf("UpdateURIs re-enabled: %v", err)
		}
		if del, add, err := s.ChangeURI(ctx, torrentTask.GID, 1, nil, []string{webSeed}, algebraic.None[int]()); err != nil || del != 0 || add != 1 {
			t.Fatalf("ChangeURI re-enabled = (%d, %d, %v), want (0, 1, nil)", del, add, err)
		}
	})
}

func TestOptionalEngine_GlobalLimitersReachDisabledEngine(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		disabledBT := newToggleableTestEngine(task.ProtocolBitTorrent, false, "magnet:")
		plainHTTP := &plainLimiterTestEngine{proto: task.ProtocolHTTP, prefixes: []string{"http://", "https://"}}
		initYAML := option.GlobalOptionLayer{
			MaxOverallUploadLimit: algebraic.Some(mustTestByteRate(t, 128<<10)),
		}

		s := newOptionalTestScheduler(t, []ports.ProtocolEngine{disabledBT, plainHTTP}, initYAML, false)
		defer func() { _ = s.Shutdown(ctx) }()

		if got := s.EnabledProtocols(); !slices.Equal(got, []task.Protocol{task.ProtocolHTTP}) {
			t.Fatalf("EnabledProtocols = %v, want [http]", got)
		}

		disabledBT.mu.Lock()
		gotLim, gotDLCalls := disabledBT.dlLimiter, disabledBT.dlCalls
		disabledBT.mu.Unlock()
		if gotLim != s.GlobalLimiter() || gotDLCalls != 1 {
			t.Fatalf("disabled BT download limiter = (%v, calls=%d), want shared limiter (calls=1)", gotLim, gotDLCalls)
		}
		if got := disabledBT.uploadHistory(); !slices.Equal(got, []int64{128 << 10}) {
			t.Fatalf("initial disabled BT upload history = %v, want [%d]", got, 128<<10)
		}

		if err := s.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			MaxOverallUploadLimit: algebraic.Some(mustTestByteRate(t, 256<<10)),
		}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}
		if got := disabledBT.uploadHistory(); !slices.Equal(got, []int64{128 << 10, 256 << 10}) {
			t.Fatalf("after ChangeGlobalOption upload history = %v, want [128KiB, 256KiB]", got)
		}

		engines := []ports.ProtocolEngine{disabledBT, plainHTTP}
		if err := attachGlobalDownloadLimiterToEngines(engines, s.GlobalLimiter()); err != nil {
			t.Fatalf("attachGlobalDownloadLimiterToEngines: %v", err)
		}
		if err := applyGlobalUploadLimitToEngines(engines, 512<<10); err != nil {
			t.Fatalf("applyGlobalUploadLimitToEngines: %v", err)
		}
		wantErr := errors.New("reject upload limit")
		plainHTTP.mu.Lock()
		plainHTTP.ulErr = wantErr
		plainHTTP.mu.Unlock()
		if err := applyGlobalUploadLimitAtomic(engines, 1024<<10, 512<<10); !errors.Is(err, wantErr) {
			t.Fatalf("applyGlobalUploadLimitAtomic err = %v, want %v", err, wantErr)
		}
		wantHist := []int64{128 << 10, 256 << 10, 512 << 10, 1024 << 10, 512 << 10}
		if got := disabledBT.uploadHistory(); !slices.Equal(got, wantHist) {
			t.Fatalf("disabled BT upload history after rollback = %v, want %v", got, wantHist)
		}
	})
}

func TestTCK_OptionalProtocolEngineAndSchedulerSessionCallbacks(t *testing.T) {
	tck.RunOptionalProtocolEngineSuite(t, tck.OptionalProtocolEngineFactory{
		NewCase: func(*testing.T) tck.OptionalProtocolEngineCase {
			eng := newToggleableTestEngine(task.ProtocolBitTorrent, true, "magnet:")
			return tck.OptionalProtocolEngineCase{
				Engine:     eng,
				Optional:   eng,
				SetEnabled: eng.setEnabled,
			}
		},
	})

	tck.RunSessionCallbacksSuite(t, tck.SessionCallbacksFactory{
		Bubble: synctest.Test,
		NewCase: func(t *testing.T) tck.SessionCallbacksCase {
			ctx := context.Background()
			clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
			sfs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
			repo := sim.NewSimTaskRepo()
			targetDir, err := pathalg.ParseLocalDirFor("/dl", pathalg.LocalPathFlavorPOSIX)
			if err != nil {
				t.Fatalf("ParseLocalDirFor: %v", err)
			}
			_ = sfs.EnsureRoot(targetDir, 0o755)
			cbCh := make(chan ports.SessionCallbacks, 1)
			eng := &callbackCapturingEngine{cbCh: cbCh}
			sched, err := New(Config{
				Repo:             repo,
				FS:               sfs,
				Clock:            clk,
				Entropy:          sim.NewSeededRand(707),
				Engines:          []ports.ProtocolEngine{eng},
				DefaultTargetDir: targetDir,
			})
			if err != nil {
				t.Fatalf("scheduler.New: %v", err)
			}
			t.Cleanup(func() {
				_ = sched.Shutdown(ctx)
				_ = repo.Close()
			})
			added, err := sched.AddURI(ctx, AddURIRequest{URIs: []string{"https://example.com/cb.bin"}})
			if err != nil {
				t.Fatalf("AddURI: %v", err)
			}
			synctest.Wait()
			cb := <-cbCh
			rel, _ := pathalg.ParseLocalRootedDestFor("cb.bin", pathalg.LocalPathFlavorPOSIX)
			return tck.SessionCallbacksCase{
				Callbacks: cb,
				SampleMeta: ports.ResolvedMetadata{
					Name:         "cb.bin",
					TotalLength:  4096,
					Files:        []task.TaskFile{{Index: 1, RelPath: rel, Length: 4096, Selected: true}},
					AcceptRanges: true,
				},
				VerifyResetProgress: func(t *testing.T) {
					got, gErr := sched.GetTask(ctx, added.GID)
					if gErr != nil {
						t.Fatalf("GetTask: %v", gErr)
					}
					if got.Progress.CompletedLength != 0 || !got.Progress.Segments.IsEmpty() {
						t.Fatalf("expected reset progress, got completed=%d segs=%v",
							got.Progress.CompletedLength, got.Progress.Segments.Ranges())
					}
				},
			}
		},
	})
}

type callbackCapturingEngine struct {
	cbCh chan ports.SessionCallbacks
}

func (e *callbackCapturingEngine) Protocol() task.Protocol { return task.ProtocolHTTP }
func (e *callbackCapturingEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(uri, "https://")
}
func (e *callbackCapturingEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	select {
	case e.cbCh <- cb:
	default:
	}
	return &noopWhiteboxSession{}, nil
}
