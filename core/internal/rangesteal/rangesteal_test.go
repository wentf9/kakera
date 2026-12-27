package rangesteal_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"go.uber.org/goleak"
)

type testCallbacks struct {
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

func newTestCallbacks() *testCallbacks {
	return &testCallbacks{
		metaCh:     make(chan struct{}),
		progressCh: make(chan struct{}),
		doneCh:     make(chan struct{}),
		errCh:      make(chan struct{}),
	}
}

func (c *testCallbacks) OnMetadataResolved(_ context.Context, meta ports.ResolvedMetadata) error {
	c.mu.Lock()
	c.metaCount++
	c.lastMeta = meta.Clone()
	c.mu.Unlock()
	c.metaOnce.Do(func() { close(c.metaCh) })
	return nil
}

func (c *testCallbacks) OnProgress(snapshot task.TaskProgress, metrics task.TaskLiveMetrics) {
	c.mu.Lock()
	c.progressCnt++
	c.lastProgress = snapshot.Clone()
	c.lastMetrics = metrics.Clone()
	c.mu.Unlock()
	c.progOnce.Do(func() { close(c.progressCh) })
}

func (c *testCallbacks) OnStateHint(state task.TaskStateKind) {
	c.mu.Lock()
	c.stateHints = append(c.stateHints, state)
	c.mu.Unlock()
}

func (c *testCallbacks) OnCompleted() {
	c.mu.Lock()
	c.completed = true
	c.mu.Unlock()
	c.doneOnce.Do(func() { close(c.doneCh) })
}

func (c *testCallbacks) OnError(kind task.ErrorKind, err error) {
	c.mu.Lock()
	c.errKind = kind
	c.errVal = err
	c.mu.Unlock()
	c.errOnce.Do(func() { close(c.errCh) })
}

func (c *testCallbacks) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-c.doneCh:
	case <-c.errCh:
		c.mu.Lock()
		kind, err := c.errKind, c.errVal
		c.mu.Unlock()
		t.Fatalf("unexpected OnError(%v, %v) while waiting for completion", kind, err)
	}
}

func (c *testCallbacks) waitError(t *testing.T) (task.ErrorKind, error) {
	t.Helper()
	select {
	case <-c.errCh:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.errKind, c.errVal
	case <-c.doneCh:
		t.Fatal("unexpected OnCompleted while waiting for OnError")
		return task.ErrorNone, nil
	}
}

func mustDir(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q, %v): %v", raw, flavor, err)
	}
	return d
}

func mustDest(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q, %v): %v", raw, flavor, err)
	}
	return d
}

func mustByteSize(t *testing.T, n int64) option.ByteSize {
	t.Helper()
	sz, err := option.NewByteSize(n)
	if err != nil {
		t.Fatalf("NewByteSize(%d): %v", n, err)
	}
	return sz
}

func mustByteRate(t *testing.T, bps int64) option.ByteRate {
	t.Helper()
	r, err := option.NewByteRate(bps)
	if err != nil {
		t.Fatalf("NewByteRate(%d): %v", bps, err)
	}
	return r
}

func defaultEffectiveOptions(t *testing.T) option.EffectiveTaskOptions {
	t.Helper()
	opts, err := option.Resolve(
		option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions(),
	)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return opts
}

func makeHTTPTask(t *testing.T, id int64, dir pathalg.LocalDir, uris []string) *task.Task {
	t.Helper()
	return &task.Task{
		ID:        task.TaskID(id),
		Protocol:  task.ProtocolHTTP,
		State:     task.StateResolving,
		URIs:      uris,
		TargetDir: dir,
		CreatedAt: testBaseTime(),
		UpdatedAt: testBaseTime(),
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func assertPartFileEquals(t *testing.T, sfs *sim.SimScopedFS, dir pathalg.LocalDir, partDest pathalg.LocalRootedDest, want []byte) {
	t.Helper()
	var got []byte
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		var err error
		got, err = root.ReadFile(partDest)
		return err
	}); err != nil {
		t.Fatalf("ReadFile(%s): %v", partDest, err)
	}
	if len(got) != len(want) || sha256Hex(got) != sha256Hex(want) {
		t.Fatalf("file %s mismatch: got %d bytes (%s), want %d bytes (%s)",
			partDest, len(got), sha256Hex(got), len(want), sha256Hex(want))
	}
}

type testEnv struct {
	clk         *sim.SynctestClock
	rng         *sim.SeededRand
	sfs         *sim.SimScopedFS
	fetcher     *sim.SimRangeFetcher
	sinkFactory *sim.SimDiskSinkFactory
	dir         pathalg.LocalDir
}

func newTestEnv(t *testing.T, flavor pathalg.LocalPathFlavor, sinkOpts sim.SimDiskSinkOptions) *testEnv {
	t.Helper()
	clk := sim.NewSynctestClock(testBaseTime())
	rng := sim.NewSeededRand(99)
	sfs := sim.NewSimScopedFSWithClock(flavor, clk)
	rawDir := "/downloads"
	if flavor == pathalg.LocalPathFlavorWindows {
		rawDir = `C:\Downloads`
	}
	dir := mustDir(t, rawDir, flavor)
	fetcher := sim.NewSimRangeFetcher(clk, rng)
	if sinkOpts.Clock == nil {
		sinkOpts.Clock = clk
	}
	if sinkOpts.Budget == nil {
		sinkOpts.Budget = sim.NewSimBufferBudget(4 << 20)
	}
	sinkFactory := sim.NewSimDiskSinkFactory(sfs, sinkOpts)
	return &testEnv{
		clk:         clk,
		rng:         rng,
		sfs:         sfs,
		fetcher:     fetcher,
		sinkFactory: sinkFactory,
		dir:         dir,
	}
}

func (e *testEnv) newEngine(t *testing.T, tweak func(*rangesteal.Config)) *rangesteal.Engine {
	t.Helper()
	cfg := rangesteal.Config{
		Fetcher:          e.fetcher,
		SinkFactory:      e.sinkFactory,
		FS:               e.sfs,
		Clock:            e.clk,
		ProgressInterval: 50 * time.Millisecond,
		WatchdogInterval: 100 * time.Millisecond,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	eng, err := rangesteal.New(cfg)
	if err != nil {
		t.Fatalf("rangesteal.New: %v", err)
	}
	return eng
}

func TestConfigValidationAndCanHandle(t *testing.T) {
	var zeroEng rangesteal.Engine
	if zeroEng.IsValid() || zeroEng.Protocol() != task.ProtocolInvalid || zeroEng.CanHandle("https://example.com/a") {
		t.Fatal("zero-value Engine must fail closed")
	}
	var zeroSess rangesteal.Session
	if zeroSess.IsValid() {
		t.Fatal("zero-value Session must fail closed")
	}
	if err := zeroSess.Pause(context.Background()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero Session.Pause = %v, want ErrInvalidArgument", err)
	}

	env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
	validCfg := rangesteal.Config{
		Fetcher:     env.fetcher,
		SinkFactory: env.sinkFactory,
		FS:          env.sfs,
		Clock:       env.clk,
	}
	badConfigs := []struct {
		name  string
		tweak func(*rangesteal.Config)
	}{
		{"nil Fetcher", func(c *rangesteal.Config) { c.Fetcher = nil }},
		{"nil SinkFactory", func(c *rangesteal.Config) { c.SinkFactory = nil }},
		{"nil FS", func(c *rangesteal.Config) { c.FS = nil }},
		{"nil Clock", func(c *rangesteal.Config) { c.Clock = nil }},
		{"uninit GlobalLimiter", func(c *rangesteal.Config) {
			var uninit limiter.Bucket
			c.GlobalLimiter = &uninit
		}},
		{"negative ReadBufferSize", func(c *rangesteal.Config) { c.ReadBufferSize = -1 }},
		{"negative StallTimeout", func(c *rangesteal.Config) { c.StallTimeout = -time.Second }},
		{"negative MaxConnectionsCap", func(c *rangesteal.Config) { c.MaxConnectionsCap = -1 }},
		{"bad PartSuffix slash", func(c *rangesteal.Config) { c.PartSuffix = "/bad" }},
		{"huge PartSuffix", func(c *rangesteal.Config) { c.PartSuffix = strings.Repeat("x", 245) }},
	}
	for _, tc := range badConfigs {
		cfg := validCfg
		tc.tweak(&cfg)
		if _, err := rangesteal.New(cfg); !errors.Is(err, rangesteal.ErrInvalidConfig) {
			t.Errorf("%s: New() err = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	eng := env.newEngine(t, nil)
	if eng.Protocol() != task.ProtocolHTTP {
		t.Fatalf("Protocol() = %v, want HTTP", eng.Protocol())
	}
	goodURIs := []string{
		"http://example.com",
		"https://example.com/a/b.bin",
		"HTTP://USER:PASS@HOST.EXAMPLE:8080/file?k=v#frag",
		"https://[2001:db8::1]:443/v6",
		"http://[::1]/local",
	}
	for _, u := range goodURIs {
		if !eng.CanHandle(u) {
			t.Errorf("CanHandle(%q) = false, want true", u)
		}
	}
	badURIs := []string{
		"",
		"http://",
		"https://",
		"http:///path",
		"http://:8080/path",
		"http://user@/path",
		"http://example.com:99999/path",
		"http://example.com:0/path",
		"http://exa mple.com/path",
		"http://[::1/path",
		"ftp://example.com/file",
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
	}
	for _, u := range badURIs {
		if eng.CanHandle(u) {
			t.Errorf("CanHandle(%q) = true, want false", u)
		}
	}

	cb := newTestCallbacks()
	opts := defaultEffectiveOptions(t)
	tk := makeHTTPTask(t, 1, env.dir, []string{"https://example.com/a.bin"})
	if _, err := eng.Start(context.Background(), nil, opts, cb); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Errorf("Start(nil task) = %v, want ErrInvalidArgument", err)
	}
	badProto := tk.Clone()
	badProto.Protocol = task.ProtocolBitTorrent
	if _, err := eng.Start(context.Background(), &badProto, opts, cb); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Errorf("Start(BT task) = %v, want ErrInvalidArgument", err)
	}
	winDir := mustDir(t, `C:\Downloads`, pathalg.LocalPathFlavorWindows)
	badFlavor := tk.Clone()
	badFlavor.TargetDir = winDir
	if _, err := eng.Start(context.Background(), &badFlavor, opts, cb); !errors.Is(err, ports.ErrFlavorMismatch) {
		t.Errorf("Start(wrong flavor) = %v, want ErrFlavorMismatch", err)
	}
}

func TestDownloadSizes_0B_1KB_10MiB_WorkStealing(t *testing.T) {
	t.Run("ZeroByteFile", testZeroByteFile)
	t.Run("Small1KB_SingleWorkerLazy", testSmall1KBSingleWorkerLazy)
	t.Run("Large10MiB_WorkStealing_4KiBAligned", testLarge10MiBWorkStealing)
}

func testZeroByteFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/empty.dat"
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:              []string{uri},
			TotalLength:       0,
			Body:              []byte{},
			AcceptRanges:      true,
			ETag:              `"empty-etag"`,
			SuggestedFileName: "empty.dat",
		})
		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		tk := makeHTTPTask(t, 10, env.dir, []string{uri})
		sess, err := eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if env.fetcher.FetchCount() != 0 {
			t.Fatalf("0-byte file called FetchRange %d times, want 0", env.fetcher.FetchCount())
		}
		snap, _ := sess.Snapshot()
		if snap.TotalLength != 0 || snap.CompletedLength != 0 || !snap.Segments.IsEmpty() {
			t.Fatalf("unexpected 0-byte snapshot: %+v", snap)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "empty.dat.part", pathalg.LocalPathFlavorPOSIX), []byte{})
		if env.sinkFactory.ActiveSinkCount() != 0 {
			t.Fatalf("ActiveSinkCount = %d, want 0", env.sinkFactory.ActiveSinkCount())
		}
		goleak.VerifyNone(t, before)
	})
}

func testSmall1KBSingleWorkerLazy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/tiny.bin"
		payload := tck.DeterministicPayload(101, 1024)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"tiny-v1"`,
		})
		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 16
		opts.MaxConnectionPerServer = 16
		opts.MinSplitSize = mustByteSize(t, 2<<20)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 11, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if env.fetcher.FetchCount() != 1 {
			t.Fatalf("1KB file should spawn 1 connection lazily, got %d FetchRange calls", env.fetcher.FetchCount())
		}
		snap, _ := sess.Snapshot()
		if snap.CompletedLength != 1024 || !snap.Segments.ContainsRange(0, 1024) {
			t.Fatalf("unexpected 1KB snapshot: %+v", snap)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "tiny.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func testLarge10MiBWorkStealing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{
			WriteLatency:    time.Millisecond,
			OutOfOrderFlush: true,
			Rand:            sim.NewSeededRand(1234),
		})
		const (
			uri      = "https://cdn.test/archive-10m.iso"
			totalLen = 10 << 20
			etag     = `"iso-10m-v1"`
			lastMod  = "Mon, 01 Jun 2026 12:00:00 GMT"
		)
		payload := tck.DeterministicPayload(404, totalLen)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         etag,
			LastModified: lastMod,
		})

		var (
			mu     sync.Mutex
			starts []int64
		)
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op != sim.FetchOpRange {
				return sim.SimFetchFault{}
			}
			mu.Lock()
			starts = append(starts, call.Start)
			mu.Unlock()
			if call.Options.ExpectedETag != etag || call.Options.ExpectedLastModified != lastMod {
				t.Errorf("FetchRange missing expected validators: got (%q, %q), want (%q, %q)",
					call.Options.ExpectedETag, call.Options.ExpectedLastModified, etag, lastMod)
			}
			const perConnStealRateBps = 2 * rangesteal.MiB
			return sim.SimFetchFault{
				Latency:        5 * time.Millisecond,
				BytesPerSecond: perConnStealRateBps,
				ReadChunkSize:  32 * rangesteal.KiB,
			}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 8
		opts.MaxConnectionPerServer = 8
		opts.MinSplitSize = mustByteSize(t, 1<<20)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 12, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)

		mu.Lock()
		gotStarts := append([]int64(nil), starts...)
		mu.Unlock()
		assertAlignedStealStarts(t, gotStarts, 4)
		snap, _ := sess.Snapshot()
		if snap.TotalLength != totalLen || snap.CompletedLength != totalLen || !snap.Segments.ContainsRange(0, totalLen) {
			t.Fatalf("unexpected 10MiB snapshot: total=%d completed=%d segs=%v",
				snap.TotalLength, snap.CompletedLength, snap.Segments.Ranges())
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "archive-10m.iso.part", pathalg.LocalPathFlavorPOSIX), payload)
		if env.fetcher.OpenStreamCount() != 0 || env.sinkFactory.ActiveSinkCount() != 0 {
			t.Fatalf("resource leak: streams=%d sinks=%d", env.fetcher.OpenStreamCount(), env.sinkFactory.ActiveSinkCount())
		}
		goleak.VerifyNone(t, before)
	})
}

func assertAlignedStealStarts(t *testing.T, starts []int64, minCount int) {
	t.Helper()
	if len(starts) < minCount {
		t.Fatalf("expected work-stealing to fan out across >= %d slices, got %d (%v)", minCount, len(starts), starts)
	}
	for _, st := range starts {
		if st%4096 != 0 {
			t.Errorf("work-stealing slice start %d is not 4 KiB aligned", st)
		}
	}
}

func TestUnknownLengthAndNonRangeFallback(t *testing.T) {
	t.Run("NoAcceptRanges_KnownLength", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			before := goleak.IgnoreCurrent()
			env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
			const uri = "https://cdn.test/norange.bin"
			payload := tck.DeterministicPayload(55, 128<<10)
			env.fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{uri},
				TotalLength:  int64(len(payload)),
				Body:         payload,
				AcceptRanges: false,
			})
			var rangeArgs [][2]int64
			env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
				if call.Op == sim.FetchOpRange {
					rangeArgs = append(rangeArgs, [2]int64{call.Start, call.End})
				}
				return sim.SimFetchFault{}
			})

			eng := env.newEngine(t, nil)
			opts := defaultEffectiveOptions(t)
			opts.Split = 8
			cb := newTestCallbacks()
			sess, err := eng.Start(context.Background(), makeHTTPTask(t, 20, env.dir, []string{uri}), opts, cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			cb.waitDone(t)
			if len(rangeArgs) != 1 || rangeArgs[0] != [2]int64{0, -1} {
				t.Fatalf("expected single open-ended FetchRange(0, -1), got %v", rangeArgs)
			}
			snap, _ := sess.Snapshot()
			if snap.CompletedLength != int64(len(payload)) || !snap.Segments.ContainsRange(0, int64(len(payload))) {
				t.Fatalf("unexpected snapshot: %+v", snap)
			}
			assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "norange.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
			goleak.VerifyNone(t, before)
		})
	})

	t.Run("UnknownLengthStream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			before := goleak.IgnoreCurrent()
			env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
			const (
				uri    = "https://cdn.test/stream.bin"
				length = 96 << 10
				seed   = 777
			)
			env.fetcher.RegisterResource(sim.SimResource{
				URIs:               []string{uri},
				TotalLength:        task.UnknownLength,
				UnknownLengthBytes: length,
				ContentSeed:        seed,
				AcceptRanges:       true,
			})
			eng := env.newEngine(t, nil)
			opts := defaultEffectiveOptions(t)
			opts.Split = 8
			cb := newTestCallbacks()
			sess, err := eng.Start(context.Background(), makeHTTPTask(t, 21, env.dir, []string{uri}), opts, cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			cb.waitDone(t)
			if env.fetcher.FetchCount() != 1 {
				t.Fatalf("unknown-length stream FetchCount = %d, want 1", env.fetcher.FetchCount())
			}
			snap, _ := sess.Snapshot()
			if snap.TotalLength != length || snap.CompletedLength != length || !snap.Segments.ContainsRange(0, length) {
				t.Fatalf("unexpected unknown-length final snapshot: %+v", snap)
			}
			want := make([]byte, length)
			sim.FillDeterministic(seed, 0, want)
			assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "stream.bin.part", pathalg.LocalPathFlavorPOSIX), want)
			goleak.VerifyNone(t, before)
		})
	})
}

func TestSlowAndStalledWorkerEviction(t *testing.T) {
	t.Run("StalledWorkerEvictedAndReplaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			before := goleak.IgnoreCurrent()
			env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
			const uri = "https://cdn.test/stall.bin"
			payload := tck.DeterministicPayload(301, 256<<10)
			env.fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{uri},
				TotalLength:  int64(len(payload)),
				Body:         payload,
				AcceptRanges: true,
			})
			var fetchAttempts atomic.Int64
			env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
				if call.Op == sim.FetchOpRange && fetchAttempts.Add(1) == 1 {
					return sim.SimFetchFault{
						HasStallAfter:   true,
						StallAfterBytes: 16 << 10,
						StallForever:    true,
					}
				}
				return sim.SimFetchFault{}
			})

			eng := env.newEngine(t, func(cfg *rangesteal.Config) {
				cfg.WatchdogInterval = 100 * time.Millisecond
				cfg.StallTimeout = 500 * time.Millisecond
			})
			opts := defaultEffectiveOptions(t)
			opts.Split = 1
			opts.MaxConnectionPerServer = 1
			opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)

			cb := newTestCallbacks()
			_, err := eng.Start(context.Background(), makeHTTPTask(t, 30, env.dir, []string{uri}), opts, cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			cb.waitDone(t)
			if fetchAttempts.Load() < 2 {
				t.Fatalf("expected stalled worker to be evicted and retried, got %d fetch attempts", fetchAttempts.Load())
			}
			assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "stall.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
			goleak.VerifyNone(t, before)
		})
	})

	t.Run("SlowWorkerEvictedBelowLowestSpeedLimit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			before := goleak.IgnoreCurrent()
			env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
			const uri = "https://cdn.test/slow.bin"
			payload := tck.DeterministicPayload(302, 256<<10)
			env.fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{uri},
				TotalLength:  int64(len(payload)),
				Body:         payload,
				AcceptRanges: true,
			})
			var fetchAttempts atomic.Int64
			const slowMirrorBpsBelowLowestLimit = 2 * rangesteal.KiB
			env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
				if call.Op == sim.FetchOpRange && fetchAttempts.Add(1) == 1 {
					return sim.SimFetchFault{
						BytesPerSecond: slowMirrorBpsBelowLowestLimit,
						ReadChunkSize:  rangesteal.KiB,
					}
				}
				return sim.SimFetchFault{}
			})

			eng := env.newEngine(t, func(cfg *rangesteal.Config) {
				cfg.WatchdogInterval = 100 * time.Millisecond
				cfg.SlowGracePeriod = 600 * time.Millisecond
				cfg.StallTimeout = 10 * time.Second
			})
			opts := defaultEffectiveOptions(t)
			opts.Split = 1
			opts.MaxConnectionPerServer = 1
			opts.LowestSpeedLimit = mustByteRate(t, 64<<10)
			opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)

			cb := newTestCallbacks()
			_, err := eng.Start(context.Background(), makeHTTPTask(t, 31, env.dir, []string{uri}), opts, cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			cb.waitDone(t)
			if fetchAttempts.Load() < 2 {
				t.Fatalf("expected slow worker to be evicted and replaced, got %d fetch attempts", fetchAttempts.Load())
			}
			assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "slow.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
			goleak.VerifyNone(t, before)
		})
	})
}

func TestMultiMirrorFailoverAndTransientRetry(t *testing.T) {
	t.Run("MirrorFailoverOn404And403AndRST", testMirrorFailoverOn404And403AndRST)
	t.Run("TransientRetryBackoffAndMaxTriesExhaustion", testTransientRetryBackoffAndExhaustion)
}

func testMirrorFailoverOn404And403AndRST(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			deadURI    = "https://mirror1.test/file.bin"
			expiredURI = "https://mirror2.test/file.bin"
			flakyURI   = "https://mirror3.test/file.bin"
			goodURI    = "https://mirror4.test/file.bin"
		)
		payload := tck.DeterministicPayload(401, 512<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{expiredURI, flakyURI, goodURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"mirror-v1"`,
		})
		var flakyCount atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op != sim.FetchOpRange {
				return sim.SimFetchFault{}
			}
			if call.URI == expiredURI {
				return sim.SimFetchFault{HTTPStatus: 403}
			}
			if call.URI == flakyURI && flakyCount.Add(1) <= 2 {
				return sim.SimFetchFault{HasResetAfter: true, ResetAfterBytes: 8 << 10}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 4
		opts.MaxConnectionPerServer = 4
		opts.MinSplitSize = mustByteSize(t, 64<<10)
		opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)

		cb := newTestCallbacks()
		tk := makeHTTPTask(t, 40, env.dir, []string{deadURI, expiredURI, flakyURI, goodURI})
		_, err := eng.Start(context.Background(), tk, opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "file.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func testTransientRetryBackoffAndExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			recoverURI = "https://retry.test/recover.bin"
			always503  = "https://retry.test/always503.bin"
		)
		payload := tck.DeterministicPayload(402, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{recoverURI, always503},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		var probeHits, fetchHits atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.URI == always503 {
				return sim.SimFetchFault{HTTPStatus: 503}
			}
			if call.Op == sim.FetchOpProbe && probeHits.Add(1) <= 2 {
				return sim.SimFetchFault{HTTPStatus: 429, RetryAfter: 200 * time.Millisecond}
			}
			if call.Op == sim.FetchOpRange && fetchHits.Add(1) <= 2 {
				return sim.SimFetchFault{HTTPStatus: 503}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.MaxTries = 4
		opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)

		cb := newTestCallbacks()
		_, err := eng.Start(context.Background(), makeHTTPTask(t, 41, env.dir, []string{recoverURI}), opts, cb)
		if err != nil {
			t.Fatalf("Start(recover): %v", err)
		}
		cb.waitDone(t)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "recover.bin.part", pathalg.LocalPathFlavorPOSIX), payload)

		cb2 := newTestCallbacks()
		opts.MaxTries = 3
		_, err = eng.Start(context.Background(), makeHTTPTask(t, 42, env.dir, []string{always503}), opts, cb2)
		if err != nil {
			t.Fatalf("Start(always503): %v", err)
		}
		kind, errVal := cb2.waitError(t)
		if kind != task.ErrorNetwork || !errors.Is(errVal, ports.ErrTransientRemote) {
			t.Fatalf("always503 error = (%v, %v), want (%v, ErrTransientRemote)", kind, errVal, task.ErrorNetwork)
		}
		goleak.VerifyNone(t, before)
	})
}

func TestMidDownloadETagMutation_ErrSourceChanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/mutating.bin"
		payload := tck.DeterministicPayload(501, 2<<20)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"v1"`,
		})
		var rangeCalls atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				if rangeCalls.Add(1) == 1 {
					env.fetcher.MutateETag(uri, `"v2"`)
					return sim.SimFetchFault{
						BytesPerSecond: 256 << 10,
						ReadChunkSize:  16 << 10,
					}
				}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 4
		opts.MaxConnectionPerServer = 4
		opts.MinSplitSize = mustByteSize(t, 256<<10)

		cb := newTestCallbacks()
		_, err := eng.Start(context.Background(), makeHTTPTask(t, 50, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		if kind != task.ErrorSourceChanged || !errors.Is(errVal, ports.ErrSourceChanged) {
			t.Fatalf("mid-download ETag mutation = (%v, %v), want (%v, ErrSourceChanged)", kind, errVal, task.ErrorSourceChanged)
		}
		goleak.VerifyNone(t, before)
	})
}

func TestLinkExpiredAndHotSwapURL(t *testing.T) {
	t.Run("LinkExpired403PreservesFlushedSegmentsThenResumes", testLinkExpired403PreservesThenResumes)
	t.Run("LiveHotSwapURLViaUpdateOptions", testLiveHotSwapURLViaUpdateOptions)
}

func testLinkExpired403PreservesThenResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			oldURI   = "https://signed.test/v1/file.bin?token=exp"
			freshURI = "https://signed.test/v2/file.bin?token=new"
		)
		payload := tck.DeterministicPayload(601, 512<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:              []string{oldURI},
			TotalLength:       int64(len(payload)),
			Body:              payload,
			AcceptRanges:      true,
			ETag:              `"signed-etag"`,
			SuggestedFileName: "signed.bin",
		})
		env.fetcher.RegisterAlias(freshURI, oldURI)

		var hits atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.URI != oldURI || call.Op != sim.FetchOpRange {
				return sim.SimFetchFault{}
			}
			if hits.Add(1) == 1 {
				return sim.SimFetchFault{
					HasResetAfter:   true,
					ResetAfterBytes: 128 << 10,
					ReadChunkSize:   32 << 10,
				}
			}
			return sim.SimFetchFault{HTTPStatus: 403}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1
		opts.RetryWait = algebraic.FromStdDuration(50 * time.Millisecond)

		cb1 := newTestCallbacks()
		sess1, err := eng.Start(context.Background(), makeHTTPTask(t, 60, env.dir, []string{oldURI}), opts, cb1)
		if err != nil {
			t.Fatalf("Start(oldURI): %v", err)
		}
		kind, errVal := cb1.waitError(t)
		if kind != task.ErrorAuthFailed || !errors.Is(errVal, ports.ErrLinkExpired) {
			t.Fatalf("403 error = (%v, %v), want (ErrorAuthFailed, ErrLinkExpired)", kind, errVal)
		}
		snap1, _ := sess1.Snapshot()
		if snap1.Segments.IsEmpty() || snap1.CompletedLength == 0 {
			t.Fatalf("expected flushedSegments to be preserved on 403, got %+v", snap1)
		}

		verifyResumedFreshURI(t, env, eng, opts, freshURI, cb1.lastMeta.Files, snap1, payload)
		goleak.VerifyNone(t, before)
	})
}

func verifyResumedFreshURI(
	t *testing.T,
	env *testEnv,
	eng *rangesteal.Engine,
	opts option.EffectiveTaskOptions,
	freshURI string,
	files []task.TaskFile,
	priorSnap task.TaskProgress,
	payload []byte,
) {
	t.Helper()
	var resumedStarts []int64
	env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op == sim.FetchOpRange {
			resumedStarts = append(resumedStarts, call.Start)
		}
		return sim.SimFetchFault{}
	})
	tk2 := makeHTTPTask(t, 61, env.dir, []string{freshURI})
	tk2.Files = files
	tk2.Progress = priorSnap
	cb2 := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk2, opts, cb2); err != nil {
		t.Fatalf("Start(freshURI resume): %v", err)
	}
	cb2.waitDone(t)
	for _, st := range resumedStarts {
		if st < priorSnap.CompletedLength {
			t.Errorf("resumed fetch re-downloaded already-flushed offset %d < %d", st, priorSnap.CompletedLength)
		}
	}
	assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "signed.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
}

func testLiveHotSwapURLViaUpdateOptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			staleURI = "https://old.test/live.bin"
			freshURI = "https://new.test/live.bin"
		)
		payload := tck.DeterministicPayload(602, 256<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{staleURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"live-v1"`,
		})
		env.fetcher.RegisterAlias(freshURI, staleURI)

		enteredRange := make(chan struct{})
		var enteredOnce sync.Once
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.URI == staleURI && call.Op == sim.FetchOpRange {
				enteredOnce.Do(func() { close(enteredRange) })
				return sim.SimFetchFault{
					HasStallAfter:   true,
					StallAfterBytes: 32 << 10,
					StallForever:    true,
				}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.StallTimeout = 30 * time.Second
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 62, env.dir, []string{staleURI}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-enteredRange

		if err := sess.UpdateOptions(ports.SessionUpdate{
			Options: opts,
			URIs:    algebraic.Some([]string{freshURI}),
		}); err != nil {
			t.Fatalf("UpdateOptions(HotSwap): %v", err)
		}
		cb.waitDone(t)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "live.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestRuntimeUpdateOptions_RateLimitAndGlobalLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/ratelimited.bin"
		payload := tck.DeterministicPayload(701, 512<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})

		globalBucket, err := limiter.NewBucket(env.clk, 0, 0)
		if err != nil {
			t.Fatalf("NewBucket: %v", err)
		}
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.GlobalLimiter = globalBucket
			cfg.ReadBufferSize = 16 << 10
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 2
		opts.MaxConnectionPerServer = 2
		opts.MinSplitSize = mustByteSize(t, 64<<10)
		const initialTaskThrottleBps = 32 * rangesteal.KiB
		opts.MaxDownloadLimit = mustByteRate(t, initialTaskThrottleBps)

		startAt := env.clk.Now()
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 70, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		if err := env.clk.Sleep(context.Background(), time.Second); err != nil {
			t.Fatalf("Sleep: %v", err)
		}
		select {
		case <-cb.doneCh:
			t.Fatal("download completed too fast; initial MaxDownloadLimit was not enforced")
		default:
		}

		nextOpts := opts.Clone()
		nextOpts.MaxDownloadLimit = option.UnlimitedByteRate()
		if err := sess.UpdateOptions(ports.SessionUpdate{Options: nextOpts}); err != nil {
			t.Fatalf("UpdateOptions: %v", err)
		}
		cb.waitDone(t)

		elapsed := env.clk.Since(startAt)
		if elapsed >= 5*time.Second {
			t.Fatalf("rate limit lift did not take effect promptly: elapsed %v", elapsed)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "ratelimited.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestStrictAckFlushedOnlySegmentsAccounting(t *testing.T) {
	t.Run("SegmentsStayEmptyUntilDiskSinkAcks", testSegmentsStayEmptyUntilDiskSinkAcks)
	t.Run("MissingRangeAfterFlushAndSyncIsRequeued", testMissingRangeAfterFlushAndSyncIsRequeued)
	t.Run("DurableSegmentsWaitForDiskSinkSync", testDurableSegmentsWaitForDiskSinkSync)
	t.Run("PowerLossDirtyPageDropZeroSilentHoles", testPowerLossDirtyPageDropZeroSilentHoles)
}

func testSegmentsStayEmptyUntilDiskSinkAcks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{
			WriteLatency: 2 * time.Second,
		})
		const uri = "https://cdn.test/ackseam.bin"
		payload := tck.DeterministicPayload(801, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.ReadBufferSize = 64 << 10
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 80, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		if err := env.clk.Sleep(context.Background(), 200*time.Millisecond); err != nil {
			t.Fatalf("Sleep: %v", err)
		}
		midSnap, _ := sess.Snapshot()
		if !midSnap.Segments.IsEmpty() || midSnap.CompletedLength != 0 {
			t.Fatalf("AckFlushed seam violated! Segments advanced before DiskSink ack: %+v", midSnap)
		}
		cb.waitDone(t)
		finalSnap, _ := sess.Snapshot()
		if !finalSnap.Segments.ContainsRange(0, int64(len(payload))) || finalSnap.CompletedLength != int64(len(payload)) {
			t.Fatalf("unexpected final snapshot after ack: %+v", finalSnap)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "ackseam.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func testMissingRangeAfterFlushAndSyncIsRequeued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/requeue.bin"
		payload := tck.DeterministicPayload(802, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		var droppedOnce atomic.Bool
		wrappingFactory := &ackDroppingSinkFactory{
			inner: env.sinkFactory,
			dropFilter: func(offset, _ int64) bool {
				return offset >= 32<<10 && droppedOnce.CompareAndSwap(false, true)
			},
		}
		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = wrappingFactory
			cfg.ReadBufferSize = 32 << 10
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 81, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if env.fetcher.FetchCount() < 2 {
			t.Fatalf("expected missing range to be re-fetched after FlushAndSync, FetchCount=%d", env.fetcher.FetchCount())
		}
		if finalSnap, _ := sess.Snapshot(); !finalSnap.Segments.ContainsRange(0, int64(len(payload))) {
			t.Fatalf("final segments incomplete: %v", finalSnap.Segments.Ranges())
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "requeue.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func testDurableSegmentsWaitForDiskSinkSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/sync-gate.bin"
		payload := tck.DeterministicPayload(803, 256<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"sync-gate-v1"`,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{BytesPerSecond: 128 << 10, ReadChunkSize: 16 << 10}
			}
			return sim.SimFetchFault{}
		})

		var (
			syncBlocked atomic.Bool
			syncHits    atomic.Int64
			ackCount    atomic.Int64
		)
		syncBlocked.Store(true)
		env.sinkFactory.SetFaultHook(func(op sim.SinkOp, _, _ int64) error {
			if op == sim.SinkOpSync {
				syncHits.Add(1)
				if syncBlocked.Load() {
					return errors.New("injected transient sync stall")
				}
			}
			return nil
		})
		obsFactory := &ackObservingSinkFactory{
			inner: env.sinkFactory,
			onAck: func(_, _ int64) { ackCount.Add(1) },
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.SinkFactory = obsFactory
			cfg.ProgressInterval = 50 * time.Millisecond
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 82, env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		if err := env.clk.Sleep(context.Background(), 600*time.Millisecond); err != nil {
			t.Fatalf("Sleep(blocked sync): %v", err)
		}
		if ackCount.Load() == 0 || syncHits.Load() == 0 {
			t.Fatalf("expected acks and sync attempts while blocked, got acks=%d syncHits=%d", ackCount.Load(), syncHits.Load())
		}
		if snap, _ := sess.Snapshot(); !snap.Segments.IsEmpty() || snap.CompletedLength != 0 {
			t.Fatalf("durableSegments advanced despite failed Sync: %+v", snap)
		}

		syncBlocked.Store(false)
		if err := env.clk.Sleep(context.Background(), 200*time.Millisecond); err != nil {
			t.Fatalf("Sleep(unblocked sync): %v", err)
		}
		if snap, _ := sess.Snapshot(); snap.Segments.IsEmpty() || snap.CompletedLength == 0 {
			t.Fatalf("expected durableSegments to advance after Sync succeeded, got %+v", snap)
		}
		cb.waitDone(t)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "sync-gate.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func testPowerLossDirtyPageDropZeroSilentHoles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{
			OutOfOrderFlush: true,
			Rand:            sim.NewSeededRand(804),
		})
		const uri = "https://cdn.test/powerloss.bin"
		payload := tck.DeterministicPayload(804, 512<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"powerloss-v1"`,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{BytesPerSecond: 128 << 10, ReadChunkSize: 16 << 10}
			}
			return sim.SimFetchFault{}
		})

		var syncCalls atomic.Int64
		env.sinkFactory.SetFaultHook(func(op sim.SinkOp, _, _ int64) error {
			if op == sim.SinkOpSync && syncCalls.Add(1) > 1 {
				return errors.New("sync paused before power loss")
			}
			return nil
		})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.ProgressInterval = 200 * time.Millisecond
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 2
		opts.MaxConnectionPerServer = 2
		opts.MinSplitSize = mustByteSize(t, 64<<10)

		cb1 := newTestCallbacks()
		sess1, err := eng.Start(context.Background(), makeHTTPTask(t, 83, env.dir, []string{uri}), opts, cb1)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb1.metaCh
		if err := env.clk.Sleep(context.Background(), 900*time.Millisecond); err != nil {
			t.Fatalf("Sleep: %v", err)
		}
		persistedSnap, _ := sess1.Snapshot()
		if persistedSnap.Segments.IsEmpty() || persistedSnap.CompletedLength == 0 || persistedSnap.CompletedLength >= int64(len(payload)) {
			t.Fatalf("expected partial durable snapshot before power loss, got %+v", persistedSnap)
		}

		env.sinkFactory.SimulateCrashAll()
		env.sfs.CrashAndReopenPartial(sim.NewSeededRand(9999))
		if err := sess1.Cancel(context.Background()); err != nil {
			t.Fatalf("Cancel crashed session: %v", err)
		}
		goleak.VerifyNone(t, before)

		env.sinkFactory.SetFaultHook(nil)
		tk2 := makeHTTPTask(t, 84, env.dir, []string{uri})
		tk2.Files = cb1.lastMeta.Files
		tk2.Progress = persistedSnap
		cb2 := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk2, opts, cb2); err != nil {
			t.Fatalf("Start(recovery): %v", err)
		}
		cb2.waitDone(t)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "powerloss.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

type ackObservingSinkFactory struct {
	inner ports.DiskSinkFactory
	onAck ports.AckFlushedFunc
}

func (f *ackObservingSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	orig := cfg.OnAckFlushed
	cfg.OnAckFlushed = func(offset, length int64) {
		if f.onAck != nil {
			f.onAck(offset, length)
		}
		if orig != nil {
			orig(offset, length)
		}
	}
	return f.inner.OpenSink(ctx, cfg)
}

type ackDroppingSinkFactory struct {
	inner      ports.DiskSinkFactory
	dropFilter func(offset, length int64) bool
}

func (f *ackDroppingSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	orig := cfg.OnAckFlushed
	cfg.OnAckFlushed = func(offset, length int64) {
		if f.dropFilter != nil && f.dropFilter(offset, length) {
			return
		}
		if orig != nil {
			orig(offset, length)
		}
	}
	return f.inner.OpenSink(ctx, cfg)
}

func TestResumeValidatorMismatchResetsSegments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/changed.bin"
		v2Payload := tck.DeterministicPayload(902, 128<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(v2Payload)),
			Body:         v2Payload,
			AcceptRanges: true,
			ETag:         `"v2"`,
			LastModified: "Tue, 02 Jun 2026 12:00:00 GMT",
		})
		if err := env.sfs.EnsureRoot(env.dir, 0o755); err != nil {
			t.Fatalf("EnsureRoot: %v", err)
		}
		stalePart := mustDest(t, "changed.bin.part", pathalg.LocalPathFlavorPOSIX)
		if err := env.sfs.WithRoot(env.dir, func(root ports.RootHandle) error {
			return root.AtomicReplace(stalePart, bytes.Repeat([]byte{0xEE}, 200<<10), 0o644)
		}); err != nil {
			t.Fatalf("seed stale part: %v", err)
		}

		priorSegs, err := interval.New(interval.Range{Start: 0, End: 64 << 10})
		if err != nil {
			t.Fatalf("interval.New: %v", err)
		}
		tk := makeHTTPTask(t, 90, env.dir, []string{uri})
		tk.Files = []task.TaskFile{{
			Index:    0,
			RelPath:  mustDest(t, "changed.bin", pathalg.LocalPathFlavorPOSIX),
			Length:   int64(len(v2Payload)),
			Selected: true,
		}}
		const mismatchedETag = `"v1"`
		tk.Progress = task.TaskProgress{
			TotalLength:     int64(len(v2Payload)),
			CompletedLength: 64 * rangesteal.KiB,
			Segments:        priorSegs,
			ETag:            mismatchedETag,
			AcceptRanges:    true,
		}

		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		_, err = eng.Start(context.Background(), tk, defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if !cb.lastMeta.ResetProgress {
			t.Fatal("ETag mismatch resume must emit ResolvedMetadata.ResetProgress = true")
		}
		if len(cb.lastMeta.Files) != 1 || cb.lastMeta.Files[0].CompletedLength != 0 {
			t.Fatalf("ETag mismatch resume must zero ResolvedMetadata.Files[0].CompletedLength, got %+v", cb.lastMeta.Files)
		}
		assertPartFileEquals(t, env.sfs, env.dir, stalePart, v2Payload)
		goleak.VerifyNone(t, before)
	})
}

func TestInsufficientSpacePreCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/big.bin"
		payload := tck.DeterministicPayload(1001, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		const insufficientFreeSpaceBytes = 4 * rangesteal.KiB
		env.sfs.SetAvailableSpace("", insufficientFreeSpaceBytes)

		eng := env.newEngine(t, nil)
		cb := newTestCallbacks()
		_, err := eng.Start(context.Background(), makeHTTPTask(t, 100, env.dir, []string{uri}), defaultEffectiveOptions(t), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		kind, errVal := cb.waitError(t)
		if kind != task.ErrorInsufficientSpace || !errors.Is(errVal, ports.ErrInsufficientSpace) {
			t.Fatalf("ENOSPC error = (%v, %v), want (%v, ErrInsufficientSpace)", kind, errVal, task.ErrorInsufficientSpace)
		}
		if env.fetcher.FetchCount() != 0 {
			t.Fatalf("ENOSPC pre-check must abort before FetchRange, got %d calls", env.fetcher.FetchCount())
		}
		goleak.VerifyNone(t, before)
	})
}

func TestFilenameResolutionAndLongSanitization(t *testing.T) {
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		t.Run(flavor.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := goleak.IgnoreCurrent()
				env := newTestEnv(t, flavor, sim.SimDiskSinkOptions{})
				const uri = "https://cdn.test/dl"
				longName := "../../" + strings.Repeat("a", 280) + ".tar.gz"
				payload := []byte("hello-sanitized")
				env.fetcher.RegisterResource(sim.SimResource{
					URIs:              []string{uri},
					TotalLength:       int64(len(payload)),
					Body:              payload,
					AcceptRanges:      true,
					SuggestedFileName: longName,
				})
				eng := env.newEngine(t, nil)
				cb := newTestCallbacks()
				_, err := eng.Start(context.Background(), makeHTTPTask(t, 110, env.dir, []string{uri}), defaultEffectiveOptions(t), cb)
				if err != nil {
					t.Fatalf("Start: %v", err)
				}
				cb.waitDone(t)
				if len(cb.lastMeta.Files) != 1 {
					t.Fatalf("expected 1 resolved file, got %d", len(cb.lastMeta.Files))
				}
				rel := cb.lastMeta.Files[0].RelPath
				partDest, err := rel.WithSuffix(rangesteal.DefaultPartSuffix)
				if err != nil {
					t.Fatalf("WithSuffix(.part) failed on sanitized name %q: %v", rel, err)
				}
				assertPartFileEquals(t, env.sfs, env.dir, partDest, payload)

				optsBad := defaultEffectiveOptions(t)
				optsBad.Out = algebraic.Some("../escape.bin")
				cbBad := newTestCallbacks()
				_, err = eng.Start(context.Background(), makeHTTPTask(t, 111, env.dir, []string{uri}), optsBad, cbBad)
				if err != nil {
					t.Fatalf("Start(bad Out): %v", err)
				}
				_, badErr := cbBad.waitError(t)
				if !errors.Is(badErr, pathalg.ErrPathTraversal) {
					t.Fatalf("hostile opts.Out error = %v, want ErrPathTraversal", badErr)
				}
				goleak.VerifyNone(t, before)
			})
		})
	}
}

func TestPauseFlushAndCancelZeroLeaks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{
			WriteLatency: 50 * time.Millisecond,
		})
		const uri = "https://cdn.test/pause-resume.bin"
		payload := tck.DeterministicPayload(1201, 512<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"pause-v1"`,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{BytesPerSecond: 128 << 10, ReadChunkSize: 16 << 10}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 2
		opts.MaxConnectionPerServer = 2
		opts.MinSplitSize = mustByteSize(t, 64<<10)

		files, pausedSnap := runPausedDownload(t, env, eng, uri, opts, int64(len(payload)))
		goleak.VerifyNone(t, before)

		resumeAndVerifyComplete(t, env, eng, uri, opts, files, pausedSnap, payload)
		verifyCancelZeroLeaks(t, env, eng, uri, opts)
		goleak.VerifyNone(t, before)
	})
}

func runPausedDownload(
	t *testing.T,
	env *testEnv,
	eng *rangesteal.Engine,
	uri string,
	opts option.EffectiveTaskOptions,
	totalLen int64,
) ([]task.TaskFile, task.TaskProgress) {
	t.Helper()
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeHTTPTask(t, 120, env.dir, []string{uri}), opts, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-cb.metaCh
	if err := env.clk.Sleep(context.Background(), time.Second); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	if err := sess.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	assertNoLeakedHandles(t, env, "Pause")
	snap, pauseMetrics := sess.Snapshot()
	if !pauseMetrics.IsZero() {
		t.Fatalf("Pause snapshot metrics must be zero, got %+v", pauseMetrics)
	}
	if snap.Segments.IsEmpty() || snap.CompletedLength == 0 || snap.CompletedLength >= totalLen {
		t.Fatalf("expected partial flushed progress on Pause, got %+v", snap)
	}
	if cb.completed || cb.errVal != nil {
		t.Fatalf("Pause must not emit OnCompleted/OnError: completed=%v err=%v", cb.completed, cb.errVal)
	}
	return cb.lastMeta.Files, snap
}

func resumeAndVerifyComplete(
	t *testing.T,
	env *testEnv,
	eng *rangesteal.Engine,
	uri string,
	opts option.EffectiveTaskOptions,
	files []task.TaskFile,
	pausedSnap task.TaskProgress,
	payload []byte,
) {
	t.Helper()
	tk := makeHTTPTask(t, 121, env.dir, []string{uri})
	tk.Files = files
	tk.Progress = pausedSnap
	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start(resume): %v", err)
	}
	cb.waitDone(t)
	assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "pause-resume.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
}

func verifyCancelZeroLeaks(
	t *testing.T,
	env *testEnv,
	eng *rangesteal.Engine,
	uri string,
	opts option.EffectiveTaskOptions,
) {
	t.Helper()
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeHTTPTask(t, 122, env.dir, []string{uri}), opts, cb)
	if err != nil {
		t.Fatalf("Start(cancel): %v", err)
	}
	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	assertNoLeakedHandles(t, env, "Cancel")
}

func assertNoLeakedHandles(t *testing.T, env *testEnv, op string) {
	t.Helper()
	if env.fetcher.OpenStreamCount() != 0 || env.sinkFactory.ActiveSinkCount() != 0 {
		t.Fatalf("%s leaked resources: streams=%d sinks=%d", op, env.fetcher.OpenStreamCount(), env.sinkFactory.ActiveSinkCount())
	}
}

func TestCheckCertificateSkipVerifyTLS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			uriDefault  = "https://tls-default.test/file.bin"
			uriInsecure = "https://tls-insecure.test/file.bin"
		)
		payload := tck.DeterministicPayload(1301, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uriDefault, uriInsecure},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})

		eng := env.newEngine(t, nil)

		cb1 := newTestCallbacks()
		optsDefault := defaultEffectiveOptions(t)
		if !optsDefault.CheckCertificate {
			t.Fatal("default CheckCertificate must be true")
		}
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 130, env.dir, []string{uriDefault}), optsDefault, cb1); err != nil {
			t.Fatalf("Start(default): %v", err)
		}
		cb1.waitDone(t)
		if last, ok := env.fetcher.LastFetchOptions(uriDefault); !ok || last.SkipVerifyTLS {
			t.Fatalf("default FetchOptions.SkipVerifyTLS = (%v, %v), want (false, true)", last.SkipVerifyTLS, ok)
		}

		var sawProbeSkip, sawRangeSkip atomic.Bool
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.URI == uriInsecure {
				if call.Op == sim.FetchOpProbe && call.Options.SkipVerifyTLS {
					sawProbeSkip.Store(true)
				}
				if call.Op == sim.FetchOpRange && call.Options.SkipVerifyTLS {
					sawRangeSkip.Store(true)
				}
			}
			return sim.SimFetchFault{}
		})
		cb2 := newTestCallbacks()
		optsInsecure := defaultEffectiveOptions(t)
		optsInsecure.CheckCertificate = false
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 131, env.dir, []string{uriInsecure}), optsInsecure, cb2); err != nil {
			t.Fatalf("Start(insecure): %v", err)
		}
		cb2.waitDone(t)
		if !sawProbeSkip.Load() || !sawRangeSkip.Load() {
			t.Fatalf("CheckCertificate=false did not propagate SkipVerifyTLS: probe=%v range=%v", sawProbeSkip.Load(), sawRangeSkip.Load())
		}
		goleak.VerifyNone(t, before)
	})
}

func TestConcurrentMultiMirrorProbeAndSizeValidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			slowMirror    = "https://slow-mirror.test/archive.bin"
			fastMirror    = "https://fast-mirror.test/archive.bin"
			corruptMirror = "https://corrupt-mirror.test/archive.bin"
		)
		payload := tck.DeterministicPayload(1401, 256<<10)
		corruptPayload := tck.DeterministicPayload(1402, 64<<10)

		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{slowMirror, fastMirror},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"good-v1"`,
		})
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{corruptMirror},
			TotalLength:  int64(len(corruptPayload)),
			Body:         corruptPayload,
			AcceptRanges: true,
			ETag:         `"corrupt-v1"`,
		})

		var (
			mu          sync.Mutex
			rangeOrder  []string
			corruptHits int
		)
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe {
				return probeLatencyForConcurrentTest(call.URI, slowMirror, fastMirror, corruptMirror)
			}
			mu.Lock()
			rangeOrder = append(rangeOrder, call.URI)
			if call.URI == corruptMirror {
				corruptHits++
			}
			mu.Unlock()
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		startAt := env.clk.Now()
		cb := newTestCallbacks()
		tk := makeHTTPTask(t, 140, env.dir, []string{slowMirror, fastMirror, corruptMirror})
		sess, err := eng.Start(context.Background(), tk, opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		probeElapsed := env.clk.Since(startAt)
		cb.waitDone(t)

		if probeElapsed >= 215*time.Millisecond {
			t.Fatalf("expected concurrent probing (~200ms), took %v", probeElapsed)
		}
		mu.Lock()
		gotOrder := append([]string(nil), rangeOrder...)
		gotCorrupt := corruptHits
		mu.Unlock()
		assertConcurrentProbeSelection(t, gotOrder, gotCorrupt, fastMirror, corruptMirror, sess)
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "archive.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func probeLatencyForConcurrentTest(uri, slowMirror, fastMirror, corruptMirror string) sim.SimFetchFault {
	switch uri {
	case slowMirror:
		return sim.SimFetchFault{Latency: 200 * time.Millisecond}
	case fastMirror:
		return sim.SimFetchFault{Latency: 15 * time.Millisecond}
	case corruptMirror:
		return sim.SimFetchFault{Latency: 5 * time.Millisecond}
	default:
		return sim.SimFetchFault{}
	}
}

func assertConcurrentProbeSelection(
	t *testing.T,
	rangeOrder []string,
	corruptHits int,
	fastMirror, corruptMirror string,
	sess ports.ProtocolSession,
) {
	t.Helper()
	if corruptHits != 0 {
		t.Fatalf("mismatched-size corrupt mirror received %d FetchRange calls, want 0", corruptHits)
	}
	if len(rangeOrder) == 0 || rangeOrder[0] != fastMirror {
		t.Fatalf("expected fastest healthy mirror %q first, got order %v", fastMirror, rangeOrder)
	}
	sp, ok := sess.(ports.ServerStatsProvider)
	if !ok {
		t.Fatal("rangesteal.Session must implement ports.ServerStatsProvider")
	}
	for _, srv := range sp.Servers() {
		if srv.URI == corruptMirror {
			t.Fatalf("Servers() unexpectedly included rejected corrupt mirror: %+v", sp.Servers())
		}
	}
}

func TestFastestMirrorDynamicAllocationAndServersStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			slowURI      = "https://slow-cdn.test/video.bin"
			fastURI      = "https://fast-cdn.test/video.bin"
			fastFinalURI = "https://edge01.fast-cdn.test/video.bin"
			totalLen     = int64(2 << 20)
		)
		payload := tck.DeterministicPayload(1501, int(totalLen))
		env.fetcher.RegisterRedirect(fastURI, fastFinalURI)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{slowURI, fastFinalURI},
			TotalLength:  totalLen,
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"vid-v1"`,
		})

		var fastHits, slowHits atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			return mirrorAllocationFault(call, slowURI, fastURI, &fastHits, &slowHits)
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 4
		opts.MaxConnectionPerServer = 4
		opts.MinSplitSize = mustByteSize(t, 128<<10)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 150, env.dir, []string{slowURI, fastURI}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		if err := env.clk.Sleep(context.Background(), 400*time.Millisecond); err != nil {
			t.Fatalf("Sleep: %v", err)
		}

		sp := assertHasServerStatsProvider(t, sess)
		assertFastMirrorServerStatsActive(t, sp.Servers(), fastURI, fastFinalURI)

		cb.waitDone(t)
		if fastHits.Load() <= slowHits.Load() {
			t.Fatalf("expected fast mirror to receive more slices than slow mirror: fast=%d slow=%d", fastHits.Load(), slowHits.Load())
		}
		assertZeroServerSpeeds(t, sp.Servers())
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "video.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func mirrorAllocationFault(call sim.SimFetchCall, slowURI, fastURI string, fastHits, slowHits *atomic.Int64) sim.SimFetchFault {
	if call.Op == sim.FetchOpProbe {
		if call.URI == slowURI {
			return sim.SimFetchFault{Latency: 150 * time.Millisecond}
		}
		return sim.SimFetchFault{Latency: 10 * time.Millisecond}
	}
	if call.URI == fastURI {
		fastHits.Add(1)
		return sim.SimFetchFault{BytesPerSecond: 1 << 20, ReadChunkSize: 32 << 10}
	}
	slowHits.Add(1)
	return sim.SimFetchFault{BytesPerSecond: 32 << 10, ReadChunkSize: 8 << 10}
}

func assertHasServerStatsProvider(t *testing.T, sess ports.ProtocolSession) ports.ServerStatsProvider {
	t.Helper()
	sp, ok := sess.(ports.ServerStatsProvider)
	if !ok {
		t.Fatal("rangesteal.Session must implement ports.ServerStatsProvider")
	}
	return sp
}

func assertFastMirrorServerStatsActive(t *testing.T, servers []ports.ServerInfo, fastURI, fastFinalURI string) {
	t.Helper()
	for _, srv := range servers {
		if srv.URI == fastURI && srv.CurrentURI == fastFinalURI && srv.DownloadSpeed > 0 {
			return
		}
	}
	t.Fatalf("expected fast mirror CurrentURI=%q with DownloadSpeed>0 during transfer, got %+v", fastFinalURI, servers)
}

func assertZeroServerSpeeds(t *testing.T, servers []ports.ServerInfo) {
	t.Helper()
	for _, srv := range servers {
		if srv.DownloadSpeed != 0 {
			t.Fatalf("completed session must report 0 server speed, got %+v", srv)
		}
	}
}

func TestConcurrentProbeTimeoutBoundsHangingMirror(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			hangURI = "https://hang-mirror.test/bound.bin"
			goodURI = "https://good-mirror.test/bound.bin"
		)
		payload := tck.DeterministicPayload(1601, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{hangURI, goodURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe && call.URI == hangURI {
				return sim.SimFetchFault{Latency: 30 * time.Second}
			}
			return sim.SimFetchFault{Latency: 5 * time.Millisecond}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.ConnectTimeout = algebraic.FromStdDuration(time.Second)

		startAt := env.clk.Now()
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 160, env.dir, []string{hangURI, goodURI}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		if elapsed := env.clk.Since(startAt); elapsed > 5*time.Second {
			t.Fatalf("ConnectTimeout did not bound hanging mirror probe: elapsed %v", elapsed)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "bound.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestProbeStragglerGraceBoundsBlackholedMirror(t *testing.T) {
	t.Run("Default60sConnectTimeoutCappedAt250ms", func(t *testing.T) {
		runProbeStragglerGraceCase(t, 60*time.Second, 500*time.Millisecond)
	})
	t.Run("ShortConnectTimeoutUsesQuarterGrace", func(t *testing.T) {
		runProbeStragglerGraceCase(t, 400*time.Millisecond, 200*time.Millisecond)
	})
}

func runProbeStragglerGraceCase(t *testing.T, connectTimeout, maxMetaElapsed time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			blackholeURI = "https://blackhole.test/grace.bin"
			fastURI      = "https://fast.test/grace.bin"
		)
		payload := tck.DeterministicPayload(1610, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{blackholeURI, fastURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"grace-v1"`,
		})
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe && call.URI == blackholeURI {
				return sim.SimFetchFault{Latency: 60 * time.Second}
			}
			return sim.SimFetchFault{Latency: 10 * time.Millisecond}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.ConnectTimeout = algebraic.FromStdDuration(connectTimeout)

		startAt := env.clk.Now()
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 161, env.dir, []string{blackholeURI, fastURI}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-cb.metaCh
		metaElapsed := env.clk.Since(startAt)
		cb.waitDone(t)

		if metaElapsed >= maxMetaElapsed {
			t.Fatalf("blackholed mirror stalled startup: metaElapsed=%v, want < %v (connectTimeout=%v)",
				metaElapsed, maxMetaElapsed, connectTimeout)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "grace.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestHotSwapURLDifferentETagSucceeds(t *testing.T) {
	t.Run("AlternateMirrorDistinctETag", func(t *testing.T) {
		runHotSwapDistinctETagCase(t, `"cdn-b-v9"`)
	})
	t.Run("AlternateMirrorEmptyETag", func(t *testing.T) {
		runHotSwapDistinctETagCase(t, "")
	})
}

func runHotSwapDistinctETagCase(t *testing.T, altETag string) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			primaryURI = "https://cdn-a.test/swap-etag.bin"
			altURI     = "https://cdn-b.test/swap-etag.bin"
		)
		payload := tck.DeterministicPayload(1620, 256<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{primaryURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"cdn-a-v1"`,
		})
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{altURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         altETag,
		})

		enteredRange := make(chan struct{})
		var enteredOnce sync.Once
		var (
			mu          sync.Mutex
			altRangeCnt int
			altGotETag  string
		)
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.URI == primaryURI && call.Op == sim.FetchOpRange {
				enteredOnce.Do(func() { close(enteredRange) })
				return sim.SimFetchFault{
					HasStallAfter:   true,
					StallAfterBytes: 32 << 10,
					StallForever:    true,
				}
			}
			if call.URI == altURI && call.Op == sim.FetchOpRange {
				mu.Lock()
				altRangeCnt++
				altGotETag = call.Options.ExpectedETag
				mu.Unlock()
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.StallTimeout = 30 * time.Second
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 162, env.dir, []string{primaryURI}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-enteredRange

		if err := sess.UpdateOptions(ports.SessionUpdate{
			Options: opts,
			URIs:    algebraic.Some([]string{altURI}),
		}); err != nil {
			t.Fatalf("UpdateOptions(HotSwap): %v", err)
		}
		cb.waitDone(t)

		mu.Lock()
		gotCnt, gotETag := altRangeCnt, altGotETag
		mu.Unlock()
		if gotCnt == 0 {
			t.Fatal("expected hot-swap mirror to receive FetchRange calls")
		}
		if gotETag != altETag {
			t.Fatalf("hot-swap mirror FetchRange ExpectedETag = %q, want %q", gotETag, altETag)
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "swap-etag.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestUnprobedMirrorMismatchedContentLengthRejected(t *testing.T) {
	t.Run("HotSwapMismatchedLengthAbortsWithoutFetchRange", testHotSwapMismatchedLengthRejected)
	t.Run("RecoveredSecondaryMismatchedLengthRejected", testRecoveredMirrorMismatchedLengthRejected)
}

func testHotSwapMismatchedLengthRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			goodURI   = "https://good.test/mismatch.bin"
			badLenURI = "https://badlen.test/mismatch.bin"
		)
		payload := tck.DeterministicPayload(1630, 256<<10)
		badPayload := tck.DeterministicPayload(1631, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{goodURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"good-v1"`,
		})
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{badLenURI},
			TotalLength:  int64(len(badPayload)),
			Body:         badPayload,
			AcceptRanges: true,
			ETag:         `"bad-v1"`,
		})

		enteredRange := make(chan struct{})
		var enteredOnce sync.Once
		var badRangeHits atomic.Int64
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.URI == goodURI && call.Op == sim.FetchOpRange {
				enteredOnce.Do(func() { close(enteredRange) })
				return sim.SimFetchFault{
					HasStallAfter:   true,
					StallAfterBytes: 16 << 10,
					StallForever:    true,
				}
			}
			if call.URI == badLenURI && call.Op == sim.FetchOpRange {
				badRangeHits.Add(1)
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.StallTimeout = 30 * time.Second
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 163, env.dir, []string{goodURI}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-enteredRange

		if err := sess.UpdateOptions(ports.SessionUpdate{
			Options: opts,
			URIs:    algebraic.Some([]string{badLenURI}),
		}); err != nil {
			t.Fatalf("UpdateOptions: %v", err)
		}
		kind, errVal := cb.waitError(t)
		if kind != task.ErrorSourceChanged || !errors.Is(errVal, ports.ErrSourceChanged) {
			t.Fatalf("hot-swap mismatched length err = (%v, %v), want (%v, ErrSourceChanged)", kind, errVal, task.ErrorSourceChanged)
		}
		if badRangeHits.Load() != 0 {
			t.Fatalf("mismatched-length hot-swap mirror received %d FetchRange calls, want 0", badRangeHits.Load())
		}
		goleak.VerifyNone(t, before)
	})
}

func testRecoveredMirrorMismatchedLengthRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			goodURI      = "https://good-rec.test/file.bin"
			badRecovered = "https://bad-rec.test/file.bin"
		)
		payload := tck.DeterministicPayload(1640, 256<<10)
		badPayload := tck.DeterministicPayload(1641, 64<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{goodURI},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"rec-good-v1"`,
		})
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{badRecovered},
			TotalLength:  int64(len(badPayload)),
			Body:         badPayload,
			AcceptRanges: true,
			ETag:         `"rec-bad-v1"`,
		})

		var (
			badProbeHits atomic.Int64
			badRangeHits atomic.Int64
		)
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.URI == badRecovered {
				if call.Op == sim.FetchOpProbe && badProbeHits.Add(1) == 1 {
					return sim.SimFetchFault{HTTPStatus: 503}
				}
				if call.Op == sim.FetchOpRange {
					badRangeHits.Add(1)
				}
				return sim.SimFetchFault{}
			}
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{BytesPerSecond: 128 << 10, ReadChunkSize: 16 << 10}
			}
			return sim.SimFetchFault{}
		})

		eng := env.newEngine(t, func(cfg *rangesteal.Config) {
			cfg.WatchdogInterval = 100 * time.Millisecond
		})
		opts := defaultEffectiveOptions(t)
		opts.Split = 4
		opts.MaxConnectionPerServer = 4
		opts.MinSplitSize = mustByteSize(t, 32<<10)
		opts.RetryWait = algebraic.FromStdDuration(100 * time.Millisecond)

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), makeHTTPTask(t, 164, env.dir, []string{goodURI, badRecovered}), opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)

		if badProbeHits.Load() < 2 {
			t.Fatalf("expected recovered mirror to be re-probed after backoff, probeHits=%d", badProbeHits.Load())
		}
		if badRangeHits.Load() != 0 {
			t.Fatalf("mismatched recovered mirror received %d FetchRange calls, want 0", badRangeHits.Load())
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "file.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestPerMirrorErrSourceChangedFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const (
			mutatingMirror = "https://mutating-a.test/archive.bin"
			healthyMirror  = "https://healthy-b.test/archive.bin"
		)
		payload := tck.DeterministicPayload(1650, 512<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{mutatingMirror},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"a-v1"`,
		})
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{healthyMirror},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"b-v1"`,
		})

		var (
			mutatedOnce  sync.Once
			mutatingHits atomic.Int64
			healthyHits  atomic.Int64
		)
		env.fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
			if call.Op == sim.FetchOpProbe {
				if call.URI == mutatingMirror {
					return sim.SimFetchFault{Latency: 5 * time.Millisecond}
				}
				return sim.SimFetchFault{Latency: 20 * time.Millisecond}
			}
			if call.URI == mutatingMirror {
				mutatingHits.Add(1)
				mutatedOnce.Do(func() {
					env.fetcher.MutateETag(mutatingMirror, `"a-v2"`)
				})
				return sim.SimFetchFault{HTTPStatus: 412}
			}
			healthyHits.Add(1)
			return sim.SimFetchFault{BytesPerSecond: 1 << 20, ReadChunkSize: 32 << 10}
		})

		eng := env.newEngine(t, nil)
		opts := defaultEffectiveOptions(t)
		opts.Split = 4
		opts.MaxConnectionPerServer = 4
		opts.MinSplitSize = mustByteSize(t, 64<<10)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, 165, env.dir, []string{mutatingMirror, healthyMirror}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)

		if mutatingHits.Load() == 0 {
			t.Fatal("expected mutating mirror to be tried before failing over")
		}
		if healthyHits.Load() == 0 {
			t.Fatal("expected healthy mirror to complete download after ErrSourceChanged failover")
		}
		sp := assertHasServerStatsProvider(t, sess)
		for _, srv := range sp.Servers() {
			if srv.URI == mutatingMirror {
				t.Fatalf("mutated mirror should be evicted from active Servers(), got %+v", sp.Servers())
			}
		}
		assertPartFileEquals(t, env.sfs, env.dir, mustDest(t, "archive.bin.part", pathalg.LocalPathFlavorPOSIX), payload)
		goleak.VerifyNone(t, before)
	})
}

func TestPartSuffixValidation_RejectsUnsafeSuffixes(t *testing.T) {
	badSuffixes := []string{
		"1.part",
		"n.part",
		"1",
		"tmp",
		".",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom),
	}
	goodSuffixes := []string{
		".part",
		".dl",
		".1.part",
		".n.part",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom-1),
	}

	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		t.Run(flavor.String(), func(t *testing.T) {
			env := newTestEnv(t, flavor, sim.SimDiskSinkOptions{})
			baseCfg := rangesteal.Config{
				Fetcher:     env.fetcher,
				SinkFactory: env.sinkFactory,
				FS:          env.sfs,
				Clock:       env.clk,
			}
			for _, suf := range badSuffixes {
				cfg := baseCfg
				cfg.PartSuffix = suf
				if _, err := rangesteal.New(cfg); !errors.Is(err, rangesteal.ErrInvalidConfig) {
					t.Fatalf("New(%s, PartSuffix=%q) err = %v, want ErrInvalidConfig", flavor, suf, err)
				}
			}
			for _, suf := range goodSuffixes {
				cfg := baseCfg
				cfg.PartSuffix = suf
				if _, err := rangesteal.New(cfg); err != nil {
					t.Fatalf("New(%s, PartSuffix=%q) unexpected err: %v", flavor, suf, err)
				}
			}
		})
	}
}

func TestRangeSteal_MetricsSeparationProxyOverrideAndZeroBasedFiles(t *testing.T) {
	urlProxy, err := option.ParseProxyOverride("http://alice:secret@127.0.0.1:8080")
	if err != nil {
		t.Fatalf("ParseProxyOverride: %v", err)
	}
	cases := []struct {
		name  string
		proxy option.ProxyOverride
	}{
		{"DirectProxyOverride", option.DirectProxyOverride()},
		{"URLProxyOverride", urlProxy},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runProxyOverrideMetricsCase(t, i, tc.name, tc.proxy)
		})
	}
}

func runProxyOverrideMetricsCase(t *testing.T, idx int, name string, proxy option.ProxyOverride) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		env := newTestEnv(t, pathalg.LocalPathFlavorPOSIX, sim.SimDiskSinkOptions{})
		const uri = "https://cdn.test/contract-proxy.bin"
		payload := tck.DeterministicPayload(uint64(9900+idx), 32<<10)
		env.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(payload)),
			Body:         payload,
			AcceptRanges: true,
		})

		var (
			mu         sync.Mutex
			probeProxy algebraic.Option[option.ProxyOverride]
			fetchProxy algebraic.Option[option.ProxyOverride]
		)
		fetcher := &hookRangeFetcher{
			inner: env.fetcher,
			onProbe: func(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error, bool) {
				mu.Lock()
				probeProxy = opts.ProxyOverride
				mu.Unlock()
				meta, err := env.fetcher.Probe(ctx, uris, opts)
				return meta, err, true
			},
			onFetchRange: func(ctx context.Context, u string, start, end int64, opts ports.FetchOptions) (io.ReadCloser, error, bool) {
				mu.Lock()
				fetchProxy = opts.ProxyOverride
				mu.Unlock()
				rc, err := env.fetcher.FetchRange(ctx, u, start, end, opts)
				return rc, err, true
			},
		}

		eng := env.newEngine(t, func(cfg *rangesteal.Config) { cfg.Fetcher = fetcher })
		opts := defaultEffectiveOptions(t)
		opts.Split = 1
		opts.MaxConnectionPerServer = 1
		opts.ProxyOverride = algebraic.Some(proxy)

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeHTTPTask(t, int64(9900+idx), env.dir, []string{uri}), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t)
		synctest.Wait()

		mu.Lock()
		gotProbeProxy, gotFetchProxy := probeProxy, fetchProxy
		mu.Unlock()
		assertProxyOverrideEqual(t, "Probe", gotProbeProxy, proxy)
		assertProxyOverrideEqual(t, "FetchRange", gotFetchProxy, proxy)
		assertZeroBasedTerminalMetrics(t, cb, sess, int64(len(payload)))
		assertNoLeakedHandles(t, env, name)
		goleak.VerifyNone(t, before)
	})
}

func assertProxyOverrideEqual(t *testing.T, label string, got algebraic.Option[option.ProxyOverride], want option.ProxyOverride) {
	t.Helper()
	if p, ok := got.Get(); !ok || !p.Equal(want) {
		t.Fatalf("%s ProxyOverride = (%v, %v), want %v", label, p, ok, want)
	}
}

func assertZeroBasedTerminalMetrics(t *testing.T, cb *testCallbacks, sess ports.ProtocolSession, wantLen int64) {
	t.Helper()
	cb.mu.Lock()
	meta := cb.lastMeta.Clone()
	lastProg := cb.lastProgress.Clone()
	lastMetrics := cb.lastMetrics.Clone()
	cb.mu.Unlock()
	if len(meta.Files) != 1 || meta.Files[0].Index != 0 {
		t.Fatalf("ResolvedMetadata.Files = %+v, want single file with 0-based Index 0", meta.Files)
	}
	if lastProg.CompletedLength != wantLen || !lastMetrics.IsZero() {
		t.Fatalf("terminal OnProgress = (prog=%+v, metrics=%+v), want complete progress & zero metrics", lastProg, lastMetrics)
	}
	snap, metrics := sess.Snapshot()
	if snap.CompletedLength != wantLen || !metrics.IsZero() {
		t.Fatalf("terminal Snapshot = (prog=%+v, metrics=%+v), want complete progress & zero metrics", snap, metrics)
	}
}
