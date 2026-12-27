package engine_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type testHarness struct {
	clk         *sim.SynctestClock
	rng         *sim.SeededRand
	fs          *sim.SimScopedFS
	repo        *sim.SimTaskRepo
	fetcher     *sim.SimRangeFetcher
	sinkFactory *sim.SimDiskSinkFactory
	hooks       *sim.SimHookDispatcher
	targetDir   pathalg.LocalDir
	tempDir     pathalg.LocalDir
}

func newTestHarness(t *testing.T, seed uint64) *testHarness {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewSeededRand(seed)
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	fetcher := sim.NewSimRangeFetcher(clk, rng.Derive(1))
	sinkFactory := sim.NewSimDiskSinkFactory(fs, sim.SimDiskSinkOptions{
		Clock: clk,
		Rand:  rng.Derive(2),
	})
	hooks, err := sim.NewSimHookDispatcher(clk)
	if err != nil {
		t.Fatalf("NewSimHookDispatcher: %v", err)
	}
	return &testHarness{
		clk:         clk,
		rng:         rng,
		fs:          fs,
		repo:        repo,
		fetcher:     fetcher,
		sinkFactory: sinkFactory,
		hooks:       hooks,
		targetDir:   mustLocalDir(t, "/downloads"),
		tempDir:     mustLocalDir(t, "/temp"),
	}
}

func (h *testHarness) baseConfig() engine.Config {
	return engine.Config{
		Repo:                  h.repo,
		FS:                    h.fs,
		Clock:                 h.clk,
		Entropy:               h.rng,
		DefaultTargetDir:      h.targetDir,
		RangeFetcher:          h.fetcher,
		DiskSinkFactory:       h.sinkFactory,
		Hooks:                 h.hooks,
		ProgressFlushInterval: 200 * time.Millisecond,
		AutoResumeOnBootstrap: true,
		RangeStealConfig: engine.RangeStealConfig{
			ProgressInterval: 50 * time.Millisecond,
			WatchdogInterval: 200 * time.Millisecond,
		},
	}
}

func mustLocalDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q): %v", raw, err)
	}
	return d
}

func mustLocalDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func mustRate(t *testing.T, bps int64) option.ByteRate {
	t.Helper()
	r, err := option.NewByteRate(bps)
	if err != nil {
		t.Fatalf("NewByteRate(%d): %v", bps, err)
	}
	return r
}

func mustByteSize(t *testing.T, n int64) option.ByteSize {
	t.Helper()
	s, err := option.NewByteSize(n)
	if err != nil {
		t.Fatalf("NewByteSize(%d): %v", n, err)
	}
	return s
}

func sha256Checksum(t *testing.T, data []byte) option.Checksum {
	t.Helper()
	sum := sha256.Sum256(data)
	cs, err := option.ParseChecksum("sha-256=" + hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	return cs
}

func readFileMust(t *testing.T, fs *sim.SimScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) []byte {
	t.Helper()
	var data []byte
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		var err error
		data, err = root.ReadFile(dest)
		return err
	}); err != nil {
		t.Fatalf("ReadFile(%s/%s): %v", dir, dest, err)
	}
	return data
}

func assertFileExists(t *testing.T, fs *sim.SimScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, want bool) {
	t.Helper()
	exists := false
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(dest)
		if lErr == nil {
			exists = true
			return nil
		}
		if errors.Is(lErr, ports.ErrNotFound) {
			return nil
		}
		return lErr
	})
	if err != nil && !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("Lstat(%s/%s): %v", dir, dest, err)
	}
	if exists != want {
		t.Fatalf("file %s/%s exists=%v, want %v", dir, dest, exists, want)
	}
}

func waitTaskState(t *testing.T, eng *engine.Engine, clk ports.Clock, gid task.GID, want task.TaskStateKind) *task.Task {
	t.Helper()
	ctx := context.Background()
	for range 400 {
		tk, err := eng.Tasks().Get(ctx, gid)
		if err == nil && tk.State == want {
			return tk
		}
		_ = clk.Sleep(ctx, 25*time.Millisecond)
	}
	tk, err := eng.Tasks().Get(ctx, gid)
	t.Fatalf("timed out waiting for task %s to reach %s (got task=%+v, err=%v)", gid, want, tk, err)
	return nil
}

func assertCompletedDeliveryArtifacts(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	h *testHarness,
	gid task.GID,
	uri string,
	payload []byte,
) {
	t.Helper()
	dest := mustLocalDest(t, "archive.bin")
	partDest, err := dest.WithSuffix(".part")
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	if !bytes.Equal(readFileMust(t, h.fs, h.targetDir, dest), payload) {
		t.Fatal("downloaded payload does not match source bytes")
	}
	assertFileExists(t, h.fs, h.targetDir, partDest, false)

	files, err := eng.Tasks().Files(ctx, gid)
	if err != nil || len(files) != 1 || files[0].RelPath.SlashPath() != "archive.bin" {
		t.Fatalf("Tasks.Files = %+v, err=%v", files, err)
	}
	uris, err := eng.Tasks().URIs(ctx, gid)
	if err != nil || !slices.Equal(uris, []string{uri}) {
		t.Fatalf("Tasks.URIs = %v, err=%v", uris, err)
	}
	peers, err := eng.Tasks().Peers(ctx, gid)
	if err != nil || len(peers) != 0 {
		t.Fatalf("Tasks.Peers for HTTP = %v, err=%v", peers, err)
	}
	stat, err := eng.Stats().GlobalStat(ctx)
	if err != nil || stat.NumActive != 0 || stat.NumStopped != 1 || stat.NumStoppedTotal < 1 {
		t.Fatalf("Stats.GlobalStat = %+v, err=%v", stat, err)
	}
}

func assertClosedEventsAndHooks(
	t *testing.T,
	ctx context.Context,
	sub *events.SystemSubscription,
	stream *events.OperationStream,
	hooks *sim.SimHookDispatcher,
	gid task.GID,
) {
	t.Helper()
	var busStates []task.TaskStateKind
	sawCompleted := false
	for ev, iterErr := range sub.All(ctx) {
		if iterErr != nil {
			t.Fatalf("sub.All error: %v", iterErr)
		}
		switch e := ev.(type) {
		case *events.TaskStateChanged:
			busStates = append(busStates, e.To())
		case *events.TaskCompleted:
			sawCompleted = true
		case *events.TaskAdded, *events.TaskProgressUpdated, *events.TaskErrored,
			*events.TaskRemoved, *events.GlobalOptionsChanged, *events.GlobalStatUpdated:
		default:
			t.Fatalf("unexpected event variant %T", ev)
		}
	}
	for _, ws := range []task.TaskStateKind{
		task.StateResolving,
		task.StateActive,
		task.StateVerifying,
		task.StateFinalizing,
		task.StateCompleted,
	} {
		if !slices.Contains(busStates, ws) {
			t.Fatalf("SystemBus missed state %s; observed %v", ws, busStates)
		}
	}
	if !sawCompleted {
		t.Fatal("SystemBus missed TaskCompleted event")
	}

	streamSawCompleted := false
	for ev, iterErr := range stream.All(ctx) {
		if iterErr != nil {
			t.Fatalf("stream.All error: %v", iterErr)
		}
		if ev.Kind() == events.EventKindTaskCompleted {
			streamSawCompleted = true
		}
	}
	if !streamSawCompleted {
		t.Fatal("OperationStream missed TaskCompleted event")
	}

	delivered := hooks.DeliveredEvents()
	if !slices.ContainsFunc(delivered, func(he ports.HookEvent) bool {
		return he.Hook == fsm.HookComplete && he.GID.Equal(gid)
	}) {
		t.Fatalf("expected HookComplete in delivered hooks, got %+v", delivered)
	}
}

func TestEngine_EndToEndHTTPWorkStealingAndSHA256(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 42)
		payload := make([]byte, 5<<20)
		sim.FillDeterministic(777, 0, payload)

		uri := "https://cdn.example.com/releases/archive.bin"
		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			Body:         payload,
			AcceptRanges: true,
			ETag:         `"etag-v1"`,
		})

		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		if !eng.IsValid() {
			t.Fatal("engine must be valid after New")
		}

		sub, err := eng.Events().Subscribe(ctx)
		if err != nil {
			t.Fatalf("Events.Subscribe: %v", err)
		}
		defer sub.Close()

		if err := eng.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{uri},
			Options: option.TaskOptionLayer{
				Out:                    algebraic.Some("archive.bin"),
				Split:                  algebraic.Some(4),
				MaxConnectionPerServer: algebraic.Some(4),
				MinSplitSize:           algebraic.Some(mustByteSize(t, 1<<20)),
				Checksum:               algebraic.Some(sha256Checksum(t, payload)),
			},
		})
		if err != nil {
			t.Fatalf("Tasks.AddURI: %v", err)
		}

		done := waitTaskState(t, eng, h.clk, added.GID, task.StateCompleted)
		if done.Progress.TotalLength != int64(len(payload)) || done.Progress.CompletedLength != int64(len(payload)) {
			t.Fatalf("unexpected progress: %+v", done.Progress)
		}
		if h.fetcher.FetchCount() < 2 {
			t.Fatalf("expected work-stealing multi-range fetch, got FetchCount=%d", h.fetcher.FetchCount())
		}

		assertCompletedDeliveryArtifacts(t, ctx, eng, h, added.GID, uri, payload)
		if err := eng.Close(ctx); err != nil {
			t.Fatalf("engine.Close: %v", err)
		}
		assertClosedEventsAndHooks(t, ctx, sub, eng.Events().Stream(), h.hooks, added.GID)
	})
}

func TestEngine_SHA256ChecksumMismatchFailsVerification(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 99)
		payload := []byte("real-content-for-checksum-verification")
		wrongChecksum := sha256Checksum(t, []byte("different-content"))

		uri := "https://cdn.example.com/corrupt.bin"
		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			Body:         payload,
			AcceptRanges: true,
		})

		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()

		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{uri},
			Options: option.TaskOptionLayer{
				Out:      algebraic.Some("corrupt.bin"),
				Checksum: algebraic.Some(wrongChecksum),
			},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}

		errored := waitTaskState(t, eng, h.clk, added.GID, task.StateError)
		if errored.ErrorCode != 32 {
			t.Fatalf("expected checksum mismatch error code 32, got %d (%s)", errored.ErrorCode, errored.ErrorMessage)
		}
		assertFileExists(t, h.fs, h.targetDir, mustLocalDest(t, "corrupt.bin"), false)
	})
}

func TestEngine_ConfigValidationFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		h := newTestHarness(t, 123)
		defer func() { _ = h.hooks.Close() }()

		winDir, err := pathalg.ParseLocalDirFor(`C:\downloads`, pathalg.LocalPathFlavorWindows)
		if err != nil {
			t.Fatalf("ParseLocalDirFor windows: %v", err)
		}
		invalidStatic := option.GlobalOptionLayer{Out: algebraic.Some("illegal-in-global.bin")}
		var zeroDir pathalg.LocalDir

		badConfigs := []struct {
			name   string
			mutate func(*engine.Config)
		}{
			{name: "missing Repo", mutate: func(c *engine.Config) { c.Repo = nil }},
			{name: "missing FS", mutate: func(c *engine.Config) { c.FS = nil }},
			{name: "missing Clock", mutate: func(c *engine.Config) { c.Clock = nil }},
			{name: "missing Entropy", mutate: func(c *engine.Config) { c.Entropy = nil }},
			{name: "missing DefaultTargetDir", mutate: func(c *engine.Config) { c.DefaultTargetDir = zeroDir }},
			{name: "target dir flavor mismatch", mutate: func(c *engine.Config) { c.DefaultTargetDir = winDir }},
			{name: "temp dir flavor mismatch", mutate: func(c *engine.Config) { c.DefaultTempDir = algebraic.Some(winDir) }},
			{name: "only RangeFetcher", mutate: func(c *engine.Config) { c.DiskSinkFactory = nil }},
			{name: "only DiskSinkFactory", mutate: func(c *engine.Config) { c.RangeFetcher = nil }},
			{name: "no engines configured", mutate: func(c *engine.Config) { c.RangeFetcher = nil; c.DiskSinkFactory = nil }},
			{name: "nil ExtraEngines entry", mutate: func(c *engine.Config) { c.ExtraEngines = []ports.ProtocolEngine{nil} }},
			{name: "invalid DuplicatePolicy", mutate: func(c *engine.Config) { c.DuplicatePolicy = engine.DuplicatePolicy(99) }},
			{name: "negative flush interval", mutate: func(c *engine.Config) { c.ProgressFlushInterval = -time.Second }},
			{name: "negative bus buffer", mutate: func(c *engine.Config) { c.BusConfig.DefaultSubscriberBuffer = -1 }},
			{name: "negative stream buffer", mutate: func(c *engine.Config) { c.StreamConfig.Buffer = -1 }},
			{name: "negative rangesteal read buffer", mutate: func(c *engine.Config) { c.RangeStealConfig.ReadBufferSize = -1 }},
			{name: "negative rangesteal stall timeout", mutate: func(c *engine.Config) { c.RangeStealConfig.StallTimeout = -time.Second }},
			{name: "invalid EnvCLI scope", mutate: func(c *engine.Config) { c.StaticLayers.EnvCLI = invalidStatic }},
			{name: "invalid YAML scope", mutate: func(c *engine.Config) { c.StaticLayers.YAML = invalidStatic }},
		}

		for _, tc := range badConfigs {
			cfg := h.baseConfig()
			cfg.Hooks = nil
			tc.mutate(&cfg)
			eng, err := engine.New(cfg)
			if !errors.Is(err, engine.ErrInvalidConfig) || eng != nil {
				t.Fatalf("New(%s) = (%v, %v), want (nil, ErrInvalidConfig)", tc.name, eng, err)
			}
		}
	})
}

func assertInvalidEngineFailClosed(t *testing.T, ctx context.Context, target *engine.Engine, validGID task.GID) {
	t.Helper()
	if target.IsValid() {
		t.Fatal("zero/nil engine must report IsValid()==false")
	}
	checks := []struct {
		name string
		err  error
	}{
		{"Bootstrap", target.Bootstrap(ctx)},
		{"Tasks.Get", func() error { _, err := target.Tasks().Get(ctx, validGID); return err }()},
		{"Queue.TellActive", func() error { _, err := target.Queue().TellActive(ctx); return err }()},
		{"Options.GetGlobalOption", func() error { _, err := target.Options().GetGlobalOption(ctx); return err }()},
		{"Options.GetEffectiveGlobalOptions", func() error { _, err := target.Options().GetEffectiveGlobalOptions(ctx); return err }()},
		{"Options.ReloadStaticConfig", target.Options().ReloadStaticConfig(ctx, engine.StaticConfigUpdate{})},
		{"Stats.GlobalStat", func() error { _, err := target.Stats().GlobalStat(ctx); return err }()},
		{"Events.Subscribe", func() error { _, err := target.Events().Subscribe(ctx); return err }()},
	}
	for _, c := range checks {
		if !errors.Is(c.err, engine.ErrEngineClosed) {
			t.Fatalf("%s on invalid engine = %v, want ErrEngineClosed", c.name, c.err)
		}
	}
	if target.Events().Bus() != nil || target.Events().Stream() != nil {
		t.Fatal("invalid engine Events().Bus/Stream must be nil")
	}
	if err := target.Close(ctx); err != nil {
		t.Fatalf("Close on invalid engine = %v, want nil", err)
	}
}

func TestEngine_ZeroValueAndBoundaryArgumentValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		validGID, err := task.ParseGID("0123456789abcdef")
		if err != nil {
			t.Fatalf("ParseGID: %v", err)
		}

		var zero engine.Engine
		var nilEng *engine.Engine
		assertInvalidEngineFailClosed(t, ctx, &zero, validGID)
		assertInvalidEngineFailClosed(t, ctx, nilEng, validGID)

		if engine.DuplicatePolicyInvalid.IsValid() || !engine.DuplicateReject.IsValid() ||
			engine.DuplicateSkip.String() != "skip" || engine.DuplicateAllow.String() != "allow" {
			t.Fatal("unexpected DuplicatePolicy enum behavior")
		}
		if engine.PositionHowInvalid.IsValid() || !engine.PositionSet.IsValid() ||
			engine.PositionCur.String() != "POS_CUR" || engine.PositionEnd.String() != "POS_END" {
			t.Fatal("unexpected PositionHow enum behavior")
		}

		h := newTestHarness(t, 124)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()

		assertBoundaryGIDAndChecksumErrors(t, ctx, eng, validGID)
	})
}

func assertBoundaryGIDAndChecksumErrors(t *testing.T, ctx context.Context, eng *engine.Engine, validGID task.GID) {
	t.Helper()
	var invalidGID task.GID
	gidChecks := []struct {
		name string
		err  error
	}{
		{"Get", func() error { _, err := eng.Tasks().Get(ctx, invalidGID); return err }()},
		{"Peers", func() error { _, err := eng.Tasks().Peers(ctx, invalidGID); return err }()},
		{"Pause", eng.Tasks().Pause(ctx, invalidGID)},
		{"Unpause", eng.Tasks().Unpause(ctx, invalidGID)},
		{"Remove", eng.Tasks().Remove(ctx, invalidGID)},
		{"RemoveDownloadResult", eng.Tasks().RemoveDownloadResult(ctx, invalidGID)},
		{"UpdateURIs", eng.Tasks().UpdateURIs(ctx, invalidGID, []string{"https://a.test/x"})},
		{"ChangePosition", func() error { _, err := eng.Queue().ChangePosition(ctx, invalidGID, 0, engine.PositionSet); return err }()},
		{"GetTaskOption", func() error { _, err := eng.Options().GetTaskOption(ctx, invalidGID); return err }()},
		{"GetTaskOptionLayer", func() error { _, err := eng.Options().GetTaskOptionLayer(ctx, invalidGID); return err }()},
		{"ChangeTaskOption", eng.Options().ChangeTaskOption(ctx, invalidGID, option.TaskOptionLayer{})},
	}
	for _, c := range gidChecks {
		if !errors.Is(c.err, engine.ErrInvalidGID) {
			t.Fatalf("%s(invalidGID) = %v, want ErrInvalidGID", c.name, c.err)
		}
	}

	if _, err := eng.Queue().ChangePosition(ctx, validGID, 0, engine.PositionHowInvalid); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("ChangePosition(invalidHow) = %v, want ErrInvalidOption", err)
	}
	var zeroChecksum option.Checksum
	if _, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{"https://example.com/a.bin"},
		Options: option.TaskOptionLayer{Checksum: algebraic.Some(zeroChecksum)},
	}); !errors.Is(err, engine.ErrInvalidChecksum) {
		t.Fatalf("AddURI(invalidChecksum) = %v, want ErrInvalidChecksum", err)
	}
	if err := eng.Options().ChangeTaskOption(ctx, validGID, option.TaskOptionLayer{
		Checksum: algebraic.Some(zeroChecksum),
	}); !errors.Is(err, engine.ErrInvalidChecksum) {
		t.Fatalf("ChangeTaskOption(invalidChecksum) = %v, want ErrInvalidChecksum", err)
	}
}

type gatedProtocolEngine struct {
	protocol task.Protocol
	scheme   string
	fs       *sim.SimScopedFS
	mu       sync.Mutex
	sessions map[task.GID]*gatedSession
}

func newGatedEngine(proto task.Protocol, scheme string, fs *sim.SimScopedFS) *gatedProtocolEngine {
	return &gatedProtocolEngine{
		protocol: proto,
		scheme:   scheme,
		fs:       fs,
		sessions: make(map[task.GID]*gatedSession),
	}
}

func (e *gatedProtocolEngine) Protocol() task.Protocol { return e.protocol }
func (e *gatedProtocolEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(strings.ToLower(uri), e.scheme)
}

func (e *gatedProtocolEngine) session(gid task.GID) *gatedSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sessions[gid]
}

func (e *gatedProtocolEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	sess := &gatedSession{
		engine:    e,
		task:      t.Clone(),
		opts:      opts.Clone(),
		cb:        cb,
		nursery:   nursery,
		startedCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	e.mu.Lock()
	e.sessions[t.GID] = sess
	e.mu.Unlock()
	if err := nursery.Go(sess.run); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	return sess, nil
}

type gatedSession struct {
	engine      *gatedProtocolEngine
	task        task.Task
	cb          ports.SessionCallbacks
	nursery     *conc.Nursery
	startedCh   chan struct{}
	releaseOnce sync.Once
	releaseCh   chan struct{}

	mu      sync.Mutex
	opts    option.EffectiveTaskOptions
	updates []ports.SessionUpdate
}

func (s *gatedSession) release() {
	s.releaseOnce.Do(func() { close(s.releaseCh) })
}

func (s *gatedSession) Pause(context.Context) error  { s.release(); return s.nursery.Close() }
func (s *gatedSession) Cancel(context.Context) error { s.release(); return s.nursery.Close() }

func (s *gatedSession) UpdateOptions(update ports.SessionUpdate) error {
	s.mu.Lock()
	s.opts = update.Options.Clone()
	cp := ports.SessionUpdate{Options: update.Options.Clone()}
	if u, ok := update.URIs.Get(); ok {
		cp.URIs = algebraic.Some(slices.Clone(u))
	}
	s.updates = append(s.updates, cp)
	s.mu.Unlock()
	return nil
}

func (s *gatedSession) Snapshot() task.TaskProgress {
	return task.TaskProgress{TotalLength: 1024, CompletedLength: 512}
}

func (s *gatedSession) Peers() []ports.PeerInfo {
	if s.task.Protocol == task.ProtocolBitTorrent {
		return []ports.PeerInfo{{PeerID: "bt-peer-01", IP: "10.0.0.2", Port: 6881, Seeder: true}}
	}
	return nil
}

func (s *gatedSession) run(ctx context.Context) error {
	defer s.nursery.Cancel(nil)
	dest, err := pathalg.LocalRootedDestFromComponentsFor(pathalg.LocalPathFlavorPOSIX, s.task.GID.String()+".dat")
	if err != nil {
		s.cb.OnError(1, err)
		return nil
	}
	if err := s.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name:         dest.Base(),
		TotalLength:  16,
		Files:        []task.TaskFile{{Index: 1, RelPath: dest, Length: 16, Selected: true}},
		AcceptRanges: true,
	}); err != nil {
		return nil
	}
	s.cb.OnStateHint(task.StateActive)
	close(s.startedCh)

	select {
	case <-s.releaseCh:
	case <-ctx.Done():
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}

	partDest, err := dest.WithSuffix(".part")
	if err != nil {
		s.cb.OnError(16, err)
		return nil
	}
	workDir := s.task.TempDir.OrElse(s.task.TargetDir)
	if err := s.engine.fs.EnsureRoot(workDir, 0o755); err != nil {
		s.cb.OnError(16, err)
		return nil
	}
	if err := s.engine.fs.WithRoot(workDir, func(root ports.RootHandle) error {
		return root.AtomicReplace(partDest, []byte("0123456789abcdef"), 0o644)
	}); err != nil {
		s.cb.OnError(16, err)
		return nil
	}
	segs, _ := interval.New(interval.Range{Start: 0, End: 16})
	s.cb.OnProgress(task.TaskProgress{
		TotalLength:     16,
		CompletedLength: 16,
		Segments:        segs,
		AcceptRanges:    true,
	})
	s.cb.OnCompleted()
	return nil
}

func verifyEventsFacadeLimits(t *testing.T, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	sub1, err := eng.Events().Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub1.Close()
	sub2, err := eng.Events().SubscribeWithBuffer(ctx, 16)
	if err != nil {
		t.Fatalf("SubscribeWithBuffer: %v", err)
	}
	defer sub2.Close()
	if _, err := eng.Events().SubscribeWithBuffer(ctx, 0); !errors.Is(err, engine.ErrInvalidConfig) {
		t.Fatalf("SubscribeWithBuffer(0) = %v, want ErrInvalidConfig", err)
	}
	if _, err := eng.Events().Subscribe(ctx); !errors.Is(err, engine.ErrIllegalState) {
		t.Fatalf("Subscribe past MaxSubscribers = %v, want ErrIllegalState", err)
	}
}

func verifyQueueOrderingAndPagination(t *testing.T, ctx context.Context, eng *engine.Engine, t1, t2, t3 task.GID) {
	t.Helper()
	active, err := eng.Queue().TellActive(ctx)
	if err != nil || len(active) != 1 || !active[0].GID.Equal(t1) {
		t.Fatalf("TellActive = %+v, err=%v", active, err)
	}
	waitingPos, err := eng.Queue().TellWaiting(ctx, 0, 10)
	if err != nil || len(waitingPos) != 2 || !waitingPos[0].GID.Equal(t2) || !waitingPos[1].GID.Equal(t3) {
		t.Fatalf("TellWaiting(0,10) = %+v, err=%v", waitingPos, err)
	}
	waitingNeg, err := eng.Queue().TellWaiting(ctx, -1, 2)
	if err != nil || len(waitingNeg) != 2 || !waitingNeg[0].GID.Equal(t3) || !waitingNeg[1].GID.Equal(t2) {
		t.Fatalf("TellWaiting(-1,2) = %+v, err=%v", waitingNeg, err)
	}

	if pos, err := eng.Queue().ChangePosition(ctx, t3, 0, engine.PositionSet); err != nil || pos != 0 {
		t.Fatalf("ChangePosition(SET 0) = %d, err=%v", pos, err)
	}
	if pos, err := eng.Queue().ChangePosition(ctx, t3, 1, engine.PositionCur); err != nil || pos != 1 {
		t.Fatalf("ChangePosition(CUR +1) = %d, err=%v", pos, err)
	}
	if pos, err := eng.Queue().ChangePosition(ctx, t2, 0, engine.PositionEnd); err != nil || pos != 1 {
		t.Fatalf("ChangePosition(END 0) = %d, err=%v", pos, err)
	}
}

func verifyOptionsAndHotSwap(t *testing.T, ctx context.Context, eng *engine.Engine, gid task.GID) {
	t.Helper()
	effT1, err := eng.Options().GetTaskOption(ctx, gid)
	if err != nil || effT1.UserAgent != "Kakera-domain" {
		t.Fatalf("GetTaskOption(t1) UserAgent=%q, err=%v", effT1.UserAgent, err)
	}
	if err := eng.Options().ChangeTaskOption(ctx, gid, option.TaskOptionLayer{
		MaxDownloadLimit: algebraic.Some(mustRate(t, 128<<10)),
	}); err != nil {
		t.Fatalf("ChangeTaskOption: %v", err)
	}
	layerT1, err := eng.Options().GetTaskOptionLayer(ctx, gid)
	if err != nil {
		t.Fatalf("GetTaskOptionLayer: %v", err)
	}
	if rate, ok := layerT1.MaxDownloadLimit.Get(); !ok || rate.BytesPerSec() != 128<<10 {
		t.Fatalf("GetTaskOptionLayer MaxDownloadLimit = %v (%v), want 131072", rate, ok)
	}

	newURIs := []string{"https://special.test/1-refreshed.bin"}
	if err := eng.Tasks().UpdateURIs(ctx, gid, newURIs); err != nil {
		t.Fatalf("UpdateURIs: %v", err)
	}
	gotURIs, err := eng.Tasks().URIs(ctx, gid)
	if err != nil || !slices.Equal(gotURIs, newURIs) {
		t.Fatalf("URIs after hot-swap = %v, err=%v", gotURIs, err)
	}
}

func verifyStoppedAndPurge(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	h *testHarness,
	httpGate *gatedProtocolEngine,
	t1, t2, t3, btGID task.GID,
) {
	t.Helper()
	if err := eng.Tasks().Remove(ctx, btGID); err != nil {
		t.Fatalf("Remove(btTask): %v", err)
	}
	waitTaskState(t, eng, h.clk, btGID, task.StateRemoved)

	waitTaskState(t, eng, h.clk, t1, task.StateActive)
	waitTaskState(t, eng, h.clk, t2, task.StateActive)
	httpGate.session(t1).release()
	waitTaskState(t, eng, h.clk, t1, task.StateCompleted)
	_ = h.clk.Sleep(ctx, 10*time.Millisecond)
	httpGate.session(t2).release()
	waitTaskState(t, eng, h.clk, t2, task.StateCompleted)

	stoppedPos, err := eng.Queue().TellStopped(ctx, 0, 10)
	if err != nil || len(stoppedPos) != 4 {
		t.Fatalf("TellStopped(0,10) len=%d, err=%v", len(stoppedPos), err)
	}
	stoppedNeg, err := eng.Queue().TellStopped(ctx, -1, 2)
	if err != nil || len(stoppedNeg) != 2 || !stoppedNeg[0].GID.Equal(stoppedPos[len(stoppedPos)-1].GID) {
		t.Fatalf("TellStopped(-1,2) = %+v vs stoppedPos=%+v, err=%v", stoppedNeg, stoppedPos, err)
	}

	if err := eng.Tasks().RemoveDownloadResult(ctx, t3); err != nil {
		t.Fatalf("RemoveDownloadResult: %v", err)
	}
	if _, err := eng.Tasks().Get(ctx, t3); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("Get after RemoveDownloadResult = %v, want ErrNotFound", err)
	}

	purged, err := eng.Tasks().PurgeDownloadResult(ctx)
	if err != nil || purged != 3 {
		t.Fatalf("PurgeDownloadResult = %d, err=%v, want 3", purged, err)
	}
	stat, err := eng.Stats().GlobalStat(ctx)
	if err != nil || stat.NumActive != 0 || stat.NumWaiting != 0 || stat.NumStopped != 0 || stat.NumStoppedTotal < 4 {
		t.Fatalf("GlobalStat after purge = %+v, err=%v", stat, err)
	}
}

func verifyPauseResumeAndGlobalOptions(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	h *testHarness,
	t1, t3 task.GID,
) task.GID {
	t.Helper()
	if err := eng.Tasks().Pause(ctx, t1); err != nil {
		t.Fatalf("Pause(t1): %v", err)
	}
	waitTaskState(t, eng, h.clk, t1, task.StatePaused)
	waitTaskState(t, eng, h.clk, t3, task.StateActive)

	if err := eng.Tasks().ForcePause(ctx, t3); err != nil {
		t.Fatalf("ForcePause(t3): %v", err)
	}
	waitTaskState(t, eng, h.clk, t3, task.StatePaused)
	if err := eng.Tasks().Unpause(ctx, t1); err != nil {
		t.Fatalf("Unpause(t1): %v", err)
	}
	if err := eng.Tasks().ForceRemove(ctx, t3); err != nil {
		t.Fatalf("ForceRemove(t3): %v", err)
	}
	waitTaskState(t, eng, h.clk, t3, task.StateRemoved)

	if err := eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxConcurrentDownloads:  algebraic.Some(3),
		MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 2<<20)),
	}); err != nil {
		t.Fatalf("ChangeGlobalOption: %v", err)
	}
	effGlobal, err := eng.Options().GetGlobalOption(ctx)
	if err != nil || effGlobal.MaxConcurrentDownloads != 3 || effGlobal.MaxOverallDownloadLimit.BytesPerSec() != 2<<20 {
		t.Fatalf("GetGlobalOption = %+v, err=%v", effGlobal, err)
	}
	dynGlobal, err := eng.Options().GetGlobalOptionLayer(ctx)
	if err != nil {
		t.Fatalf("GetGlobalOptionLayer: %v", err)
	}
	if mc, ok := dynGlobal.MaxConcurrentDownloads.Get(); !ok || mc != 3 {
		t.Fatalf("GetGlobalOptionLayer MaxConcurrentDownloads = %d (%v), want 3", mc, ok)
	}

	btTask, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
	})
	if err != nil {
		t.Fatalf("AddURI btTask: %v", err)
	}
	waitTaskState(t, eng, h.clk, btTask.GID, task.StateActive)
	peers, err := eng.Tasks().Peers(ctx, btTask.GID)
	if err != nil || len(peers) != 1 || peers[0].PeerID != "bt-peer-01" {
		t.Fatalf("Tasks.Peers(btTask) = %+v, err=%v", peers, err)
	}
	return btTask.GID
}

func TestEngine_AllFiveSubFacades(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 202)
		httpGate := newGatedEngine(task.ProtocolHTTP, "http", h.fs)
		btGate := newGatedEngine(task.ProtocolBitTorrent, "magnet:", h.fs)

		cfg := h.baseConfig()
		cfg.RangeFetcher = nil
		cfg.DiskSinkFactory = nil
		cfg.ExtraEngines = []ports.ProtocolEngine{httpGate, btGate}
		cfg.StaticLayers = engine.StaticLayers{
			YAML: option.GlobalOptionLayer{
				MaxConcurrentDownloads: algebraic.Some(1),
				UserAgent:              algebraic.Some("Kakera-yaml"),
			},
			DomainResolver: func(uris []string) option.TaskOptionLayer {
				if len(uris) > 0 && strings.Contains(uris[0], "special.test") {
					return option.TaskOptionLayer{UserAgent: algebraic.Some("Kakera-domain")}
				}
				return option.TaskOptionLayer{}
			},
		}
		cfg.BusConfig = events.SystemBusConfig{DefaultSubscriberBuffer: 32, MaxSubscribers: 2}
		cfg.DuplicatePolicy = engine.DuplicateReject

		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()

		verifyEventsFacadeLimits(t, ctx, eng)

		t1, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://special.test/1.bin"}})
		if err != nil {
			t.Fatalf("AddURI t1: %v", err)
		}
		if _, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://special.test/1.bin"}}); !errors.Is(err, engine.ErrDuplicateTask) {
			t.Fatalf("duplicate AddURI = %v, want ErrDuplicateTask", err)
		}
		t2, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://example.test/2.bin"}})
		if err != nil {
			t.Fatalf("AddURI t2: %v", err)
		}
		t3, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://example.test/3.bin"}})
		if err != nil {
			t.Fatalf("AddURI t3: %v", err)
		}
		waitTaskState(t, eng, h.clk, t1.GID, task.StateActive)

		verifyQueueOrderingAndPagination(t, ctx, eng, t1.GID, t2.GID, t3.GID)
		verifyOptionsAndHotSwap(t, ctx, eng, t1.GID)
		btGID := verifyPauseResumeAndGlobalOptions(t, ctx, eng, h, t1.GID, t3.GID)
		verifyStoppedAndPurge(t, ctx, eng, h, httpGate, t1.GID, t2.GID, t3.GID, btGID)
	})
}

type gatingTaskRepo struct {
	*sim.SimTaskRepo
	mu               sync.Mutex
	onGetEntered     chan struct{}
	releaseGet       chan struct{}
	respectCtxOnGet  bool
	interceptEnabled bool
	eventsLog        *[]string
	logMu            *sync.Mutex
}

func (r *gatingTaskRepo) record(ev string) {
	if r.eventsLog == nil {
		return
	}
	r.logMu.Lock()
	*r.eventsLog = append(*r.eventsLog, ev)
	r.logMu.Unlock()
}

func (r *gatingTaskRepo) GetTaskByGID(ctx context.Context, gid task.GID) (*task.Task, error) {
	r.mu.Lock()
	enabled := r.interceptEnabled
	entered := r.onGetEntered
	release := r.releaseGet
	respectCtx := r.respectCtxOnGet
	if enabled {
		r.interceptEnabled = false
	}
	r.mu.Unlock()

	if enabled {
		close(entered)
		if respectCtx {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			<-release
		}
		r.record("inflight-get-exiting")
	}
	return r.SimTaskRepo.GetTaskByGID(ctx, gid)
}

type tracingHooks struct {
	inner ports.HookDispatcher
	mu    *sync.Mutex
	log   *[]string
}

func (h *tracingHooks) Dispatch(ctx context.Context, ev ports.HookEvent) error {
	return h.inner.Dispatch(ctx, ev)
}

func (h *tracingHooks) Flush(ctx context.Context) error {
	h.mu.Lock()
	*h.log = append(*h.log, "hooks-flush")
	h.mu.Unlock()
	return h.inner.Flush(ctx)
}

func (h *tracingHooks) Close() error {
	h.mu.Lock()
	*h.log = append(*h.log, "hooks-close")
	h.mu.Unlock()
	return h.inner.Close()
}

func TestEngine_InflightCancelPrioritizesErrEngineClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 303)
		entered := make(chan struct{})
		release := make(chan struct{})
		gateRepo := &gatingTaskRepo{
			SimTaskRepo:      h.repo,
			onGetEntered:     entered,
			releaseGet:       release,
			respectCtxOnGet:  true,
			interceptEnabled: true,
		}
		cfg := h.baseConfig()
		cfg.Repo = gateRepo
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		gid, _ := task.ParseGID("0123456789abcdef")
		errCh := make(chan error, 1)

		if runErr := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
			if err := n.Go(func(context.Context) error {
				_, gErr := eng.Tasks().Get(context.Background(), gid)
				errCh <- gErr
				return nil
			}); err != nil {
				return err
			}
			<-entered
			return eng.Close(ctx)
		}); runErr != nil {
			t.Fatalf("RunWait: %v", runErr)
		}

		if gotErr := <-errCh; !errors.Is(gotErr, engine.ErrEngineClosed) {
			t.Fatalf("in-flight Get on Close = %v, want ErrEngineClosed priority over context.Canceled", gotErr)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := eng.Tasks().Get(canceledCtx, gid); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("post-Close Get(canceledCtx) = %v, want ErrEngineClosed", err)
		}
		if err := eng.Bootstrap(canceledCtx); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("post-Close Bootstrap(canceledCtx) = %v, want ErrEngineClosed", err)
		}
		if _, err := eng.Events().Subscribe(canceledCtx); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("post-Close Subscribe(canceledCtx) = %v, want ErrEngineClosed", err)
		}
		if err := eng.Close(ctx); err != nil {
			t.Fatalf("second Close = %v, want nil", err)
		}
	})
}

func runConcurrentShutdownDrain(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	clk ports.Clock,
	gid task.GID,
	entered <-chan struct{},
	release chan struct{},
) chan error {
	t.Helper()
	closeDone := make(chan error, 2)
	runErr := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			_, _ = eng.Tasks().Get(context.Background(), gid)
			return nil
		}); err != nil {
			return err
		}
		<-entered

		for range 2 {
			if err := n.Go(func(context.Context) error {
				closeDone <- eng.Close(ctx)
				return nil
			}); err != nil {
				return err
			}
		}

		_ = clk.Sleep(ctx, 20*time.Millisecond)
		if eng.Events().Bus().IsClosed() {
			t.Error("SystemBus closed prematurely before shutdown drained")
		}
		close(release)
		return nil
	})
	if runErr != nil {
		t.Fatalf("RunWait: %v", runErr)
	}
	return closeDone
}

func TestEngine_StrictReverseOrderShutdownAndIdempotency(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 404)
		var logMu sync.Mutex
		var order []string
		entered := make(chan struct{})
		release := make(chan struct{})

		gateRepo := &gatingTaskRepo{
			SimTaskRepo:      h.repo,
			onGetEntered:     entered,
			releaseGet:       release,
			respectCtxOnGet:  false,
			interceptEnabled: true,
			eventsLog:        &order,
			logMu:            &logMu,
		}
		cfg := h.baseConfig()
		cfg.Repo = gateRepo
		cfg.Hooks = &tracingHooks{inner: h.hooks, mu: &logMu, log: &order}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		sub, err := eng.Events().Subscribe(ctx)
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		defer sub.Close()

		gid, _ := task.ParseGID("0123456789abcdef")
		closeDone := runConcurrentShutdownDrain(t, ctx, eng, h.clk, gid, entered, release)

		for range 2 {
			if err := <-closeDone; err != nil {
				t.Fatalf("Close returned error: %v", err)
			}
		}
		if !eng.Events().Bus().IsClosed() || !eng.Events().Stream().IsClosed() {
			t.Fatal("Bus and Stream must be closed after Engine.Close")
		}
		wantOrder := []string{"inflight-get-exiting", "hooks-flush", "hooks-close"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("shutdown order = %v, want %v", order, wantOrder)
		}
	})
}

func simulateMidDownloadCrash(
	t *testing.T,
	ctx context.Context,
	h *testHarness,
	uri, outName string,
	payload []byte,
	throttleBps int64,
	runDur time.Duration,
	withChecksum bool,
) task.GID {
	t.Helper()
	h.fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		Body:         payload,
		AcceptRanges: true,
		ETag:         `"recover-v1"`,
	})
	h.fetcher.SetFaultPolicy(uri, sim.SimFetchFaultPolicy{BytesPerSecond: throttleBps})

	eng1, err := engine.New(h.baseConfig())
	if err != nil {
		t.Fatalf("engine1 New: %v", err)
	}
	if err := eng1.Bootstrap(ctx); err != nil {
		t.Fatalf("engine1 Bootstrap: %v", err)
	}
	opts := option.TaskOptionLayer{
		Out:   algebraic.Some(outName),
		Split: algebraic.Some(2),
	}
	if withChecksum {
		opts.Checksum = algebraic.Some(sha256Checksum(t, payload))
	}
	added, err := eng1.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{uri},
		Options: opts,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	waitTaskState(t, eng1, h.clk, added.GID, task.StateActive)
	_ = h.clk.Sleep(ctx, runDur)

	repoSnap := h.repo.CrashSnapshot()
	h.sinkFactory.SimulateCrashAll()
	if err := eng1.Close(ctx); err != nil {
		t.Fatalf("engine1 Close: %v", err)
	}
	h.repo.RestoreFromCrash(repoSnap)
	h.fs.CrashAndReopen()
	h.fetcher.ClearFaultPolicy(uri)
	return added.GID
}

func TestEngine_BootstrapCrashRecoveryAutoResume(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 505)
		payload := make([]byte, 2<<20)
		sim.FillDeterministic(888, 0, payload)

		gid := simulateMidDownloadCrash(
			t, ctx, h,
			"https://cdn.example.com/recover.bin",
			"recover.bin",
			payload,
			256<<10,
			1500*time.Millisecond,
			true,
		)

		hooks2, err := sim.NewSimHookDispatcher(h.clk)
		if err != nil {
			t.Fatalf("NewSimHookDispatcher 2: %v", err)
		}
		cfg2 := h.baseConfig()
		cfg2.Hooks = hooks2
		cfg2.AutoResumeOnBootstrap = true
		eng2, err := engine.New(cfg2)
		if err != nil {
			t.Fatalf("engine2 New: %v", err)
		}
		defer func() { _ = eng2.Close(ctx) }()

		if err := eng2.Bootstrap(ctx); err != nil {
			t.Fatalf("engine2 Bootstrap: %v", err)
		}
		waitTaskState(t, eng2, h.clk, gid, task.StateCompleted)

		got := readFileMust(t, h.fs, h.targetDir, mustLocalDest(t, "recover.bin"))
		if !bytes.Equal(got, payload) {
			t.Fatal("recovered file bytes differ from original payload")
		}
	})
}

func TestEngine_BootstrapCrashRecoveryPausedMode(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 606)
		payload := make([]byte, 512<<10)
		sim.FillDeterministic(999, 0, payload)

		gid := simulateMidDownloadCrash(
			t, ctx, h,
			"https://cdn.example.com/manual-resume.bin",
			"manual-resume.bin",
			payload,
			64<<10,
			500*time.Millisecond,
			false,
		)

		cfg2 := h.baseConfig()
		cfg2.Hooks = nil
		cfg2.AutoResumeOnBootstrap = false
		eng2, err := engine.New(cfg2)
		if err != nil {
			t.Fatalf("engine2 New: %v", err)
		}
		defer func() { _ = eng2.Close(ctx) }()

		if err := eng2.Bootstrap(ctx); err != nil {
			t.Fatalf("engine2 Bootstrap: %v", err)
		}
		recovered, err := eng2.Tasks().Get(ctx, gid)
		if err != nil || recovered.State != task.StatePaused {
			t.Fatalf("recovered state = %v (err=%v), want StatePaused", recovered, err)
		}
		if err := eng2.Tasks().Unpause(ctx, gid); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		waitTaskState(t, eng2, h.clk, gid, task.StateCompleted)
		got := readFileMust(t, h.fs, h.targetDir, mustLocalDest(t, "manual-resume.bin"))
		if !bytes.Equal(got, payload) {
			t.Fatal("manual-resumed file bytes differ from original payload")
		}
	})
}

func TestEngine_SharedGlobalLimiterLiveUpdateWithRangeSteal(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 707)
		payload := make([]byte, 512<<10)
		sim.FillDeterministic(321, 0, payload)

		uri := "https://cdn.example.com/throttled.bin"
		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			Body:         payload,
			AcceptRanges: true,
		})

		cfg := h.baseConfig()
		cfg.StaticLayers = engine.StaticLayers{
			YAML: option.GlobalOptionLayer{
				MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 64<<10)),
			},
		}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()

		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{uri},
			Options: option.TaskOptionLayer{
				Out:      algebraic.Some("throttled.bin"),
				Checksum: algebraic.Some(sha256Checksum(t, payload)),
			},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		waitTaskState(t, eng, h.clk, added.GID, task.StateActive)
		_ = h.clk.Sleep(ctx, 500*time.Millisecond)

		mid, err := eng.Tasks().Get(ctx, added.GID)
		if err != nil || mid.State != task.StateActive {
			t.Fatalf("expected task to still be active under 64 KiB/s global cap, got %+v (err=%v)", mid, err)
		}

		if err := eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			MaxOverallDownloadLimit: algebraic.Some(option.UnlimitedByteRate()),
		}); err != nil {
			t.Fatalf("ChangeGlobalOption unlimited: %v", err)
		}

		beforeFinish := h.clk.Now()
		waitTaskState(t, eng, h.clk, added.GID, task.StateCompleted)
		if elapsed := h.clk.Since(beforeFinish); elapsed > 2*time.Second {
			t.Fatalf("uncapped transfer took %v, expected immediate completion after live GlobalLimiter uncap", elapsed)
		}

		got := readFileMust(t, h.fs, h.targetDir, mustLocalDest(t, "throttled.bin"))
		if !bytes.Equal(got, payload) {
			t.Fatal("payload mismatch after live global rate-limit uncap")
		}
	})
}

func assertSnapshotInitialLayers(t *testing.T, snap engine.GlobalOptionsSnapshot, targetDir, tempDir pathalg.LocalDir) {
	t.Helper()
	if snap.Global.MaxConcurrentDownloads != 8 || snap.Global.MaxOverallDownloadLimit.BytesPerSec() != 4<<20 {
		t.Fatalf("unexpected Global options: %+v", snap.Global)
	}
	if dir, ok := snap.Defaults.Dir.Get(); !ok || dir != targetDir.Raw() {
		t.Fatalf("Defaults.Dir = (%q, %v), want %q", dir, ok, targetDir.Raw())
	}
	if tmp, ok := snap.Defaults.TempDir.Get(); !ok || tmp != tempDir.Raw() {
		t.Fatalf("Defaults.TempDir = (%q, %v), want %q", tmp, ok, tempDir.Raw())
	}
	if snap.Defaults.UserAgent != "Kakera-yaml" || snap.Defaults.Split != 12 || snap.Defaults.MaxTries != option.DefaultMaxTries {
		t.Fatalf("unexpected resolved defaults: ua=%q split=%d maxTries=%d", snap.Defaults.UserAgent, snap.Defaults.Split, snap.Defaults.MaxTries)
	}
	if snap.Defaults.LegacyPassthrough["enable-mmap"] != "true" || snap.Defaults.LegacyPassthrough["file-allocation"] != "trunc" {
		t.Fatalf("unexpected merged LegacyPassthrough: %v", snap.Defaults.LegacyPassthrough)
	}
}

func assertSnapshotCloneAndRedacted(t *testing.T, snap engine.GlobalOptionsSnapshot) {
	t.Helper()
	cloned := snap.Clone()
	cloned.Defaults.LegacyPassthrough["enable-mmap"] = "mutated"
	if snap.Defaults.LegacyPassthrough["enable-mmap"] != "true" {
		t.Fatal("GlobalOptionsSnapshot.Clone aliased LegacyPassthrough")
	}
	red := snap.Redacted()
	if proxy, ok := red.Defaults.AllProxy.Get(); !ok || strings.Contains(proxy, "secretpass") {
		t.Fatalf("GlobalOptionsSnapshot.Redacted leaked proxy secret: (%q, %v)", proxy, ok)
	}
	if origProxy, _ := snap.Defaults.AllProxy.Get(); !strings.Contains(origProxy, "secretpass") {
		t.Fatal("GlobalOptionsSnapshot.Redacted mutated original snapshot")
	}
}

func TestEngine_GetEffectiveGlobalOptionsMergesLayersAndUpdates(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 808)
		cfg := h.baseConfig()
		cfg.DefaultTempDir = algebraic.Some(h.tempDir)
		cfg.StaticLayers = engine.StaticLayers{
			YAML: option.GlobalOptionLayer{
				MaxConcurrentDownloads: algebraic.Some(4),
				UserAgent:              algebraic.Some("Kakera-yaml"),
				Split:                  algebraic.Some(6),
				LegacyPassthrough: map[string]string{
					"enable-mmap":     "true",
					"file-allocation": "falloc",
				},
			},
			EnvCLI: option.GlobalOptionLayer{
				MaxConcurrentDownloads:  algebraic.Some(8),
				MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 4<<20)),
				Split:                   algebraic.Some(12),
				AllProxy:                algebraic.Some("http://alice:secretpass@127.0.0.1:8080"),
				LegacyPassthrough: map[string]string{
					"file-allocation": "trunc",
				},
			},
		}

		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		snap, err := eng.Options().GetEffectiveGlobalOptions(ctx)
		if err != nil {
			t.Fatalf("GetEffectiveGlobalOptions initial: %v", err)
		}
		assertSnapshotInitialLayers(t, snap, h.targetDir, h.tempDir)
		assertSnapshotCloneAndRedacted(t, snap)

		if err := eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			Dir:                    algebraic.Some("/override-dir"),
			MaxConcurrentDownloads: algebraic.Some(10),
			UserAgent:              algebraic.Some("Kakera-dynamic"),
			LegacyPassthrough:      map[string]string{"disk-cache": "64M", "file-allocation": "none"},
		}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}

		updated, err := eng.Options().GetEffectiveGlobalOptions(ctx)
		if err != nil {
			t.Fatalf("GetEffectiveGlobalOptions after update: %v", err)
		}
		if updated.Global.MaxConcurrentDownloads != 8 || updated.Defaults.UserAgent != "Kakera-dynamic" {
			t.Fatalf("updated snapshot precedence mismatch (EnvCLI > globalDyn > YAML): %+v", updated)
		}
		if dir, ok := updated.Defaults.Dir.Get(); !ok || dir != "/override-dir" {
			t.Fatalf("updated Defaults.Dir = (%q, %v), want /override-dir", dir, ok)
		}
		if updated.Defaults.LegacyPassthrough["disk-cache"] != "64M" ||
			updated.Defaults.LegacyPassthrough["enable-mmap"] != "true" ||
			updated.Defaults.LegacyPassthrough["file-allocation"] != "trunc" {
			t.Fatalf("updated LegacyPassthrough = %v", updated.Defaults.LegacyPassthrough)
		}
		if dyn, err := eng.Options().GetGlobalOptionLayer(ctx); err != nil || dyn.MaxConcurrentDownloads.OrElse(0) != 10 {
			t.Fatalf("persisted globalDyn = (%+v, %v), want MaxConcurrentDownloads=10", dyn, err)
		}

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Options().GetEffectiveGlobalOptions(ctx); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("GetEffectiveGlobalOptions after Close = %v, want ErrEngineClosed", err)
		}
	})
}

func buildEngineTestTorrent(name string, length int64) []byte {
	const pieceLen = 16384
	numPieces := 0
	if length > 0 {
		numPieces = int((length-1)/pieceLen + 1)
	}
	pieces := strings.Repeat("\xcd", numPieces*20)
	info := fmt.Sprintf(
		"d6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces%d:%se",
		length, len(name), name, pieceLen, len(pieces), pieces,
	)
	return []byte("d4:info" + info + "e")
}

func TestEngine_V1Facades_AddTorrentPauseAllChangeURIServersAndHookBT(t *testing.T) {
	defer goleak.VerifyNone(t)
	assertZeroEngineV1FacadesFailClosed(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 909)
		const (
			httpURI1  = "https://cdn1.v1.test/pack.bin"
			httpURI2  = "https://cdn2.v1.test/pack.bin"
			httpRedir = "https://edge.cdn1.v1.test/pack.bin"
		)
		seedV1HTTPResource(h.fetcher, httpURI1, httpURI2, httpRedir)

		btGate := newGatedEngine(task.ProtocolBitTorrent, "magnet:", h.fs)
		cfg := h.baseConfig()
		cfg.ExtraEngines = []ports.ProtocolEngine{btGate}

		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()

		httpTask := mustAddV1HTTPTask(t, ctx, eng, httpURI1)
		waitTaskState(t, eng, h.clk, httpTask.GID, task.StateActive)
		if err := h.clk.Sleep(ctx, 300*time.Millisecond); err != nil {
			t.Fatalf("Sleep: %v", err)
		}
		assertActiveRedirectedServerStats(t, ctx, eng, httpTask.GID, httpURI1, httpRedir)

		if delCnt, addCnt, cErr := eng.Tasks().ChangeURI(ctx, httpTask.GID, 1, nil, []string{httpURI2}, algebraic.None[int]()); cErr != nil || delCnt != 0 || addCnt != 1 {
			t.Fatalf("ChangeURI(add mirror) = (%d, %d, %v), want (0, 1, nil)", delCnt, addCnt, cErr)
		}

		btTask, err := eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: buildEngineTestTorrent("v1-release.tar", 64),
			Options:  option.TaskOptionLayer{SeedTime: algebraic.Some(algebraic.FromStdDuration(0))},
		})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}
		waitTaskState(t, eng, h.clk, btTask.GID, task.StateActive)

		assertPauseAllIdleServersAndResume(t, ctx, eng, h, btGate, httpTask.GID, btTask.GID)
		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func assertZeroEngineV1FacadesFailClosed(t *testing.T) {
	t.Helper()
	var zeroEng engine.Engine
	validGID, _ := task.GIDFromTaskID(task.TaskID(1))
	ctx := context.Background()
	if _, err := zeroEng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero AddTorrent = %v, want ErrEngineClosed", err)
	}
	if err := zeroEng.Tasks().PauseAll(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero PauseAll = %v, want ErrEngineClosed", err)
	}
	if err := zeroEng.Tasks().ForcePauseAll(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero ForcePauseAll = %v, want ErrEngineClosed", err)
	}
	if err := zeroEng.Tasks().UnpauseAll(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero UnpauseAll = %v, want ErrEngineClosed", err)
	}
	if _, _, err := zeroEng.Tasks().ChangeURI(ctx, validGID, 1, nil, nil, algebraic.None[int]()); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero ChangeURI = %v, want ErrEngineClosed", err)
	}
	if _, err := zeroEng.Tasks().Servers(ctx, validGID); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero Servers = %v, want ErrEngineClosed", err)
	}
}

func seedV1HTTPResource(fetcher *sim.SimRangeFetcher, uri1, uri2, redir string) {
	payload := make([]byte, 512<<10)
	sim.FillDeterministic(909, 0, payload)
	fetcher.RegisterRedirect(uri1, redir)
	fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{redir, uri2},
		TotalLength:  int64(len(payload)),
		Body:         payload,
		AcceptRanges: true,
		ETag:         `"v1-pack"`,
	})
	fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op == sim.FetchOpRange {
			return sim.SimFetchFault{BytesPerSecond: 128 << 10, ReadChunkSize: 16 << 10}
		}
		return sim.SimFetchFault{Latency: 5 * time.Millisecond}
	})
}

func mustAddV1HTTPTask(t *testing.T, ctx context.Context, eng *engine.Engine, uri string) *task.Task {
	t.Helper()
	tk, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs: []string{uri},
		Options: option.TaskOptionLayer{
			Split:                  algebraic.Some(1),
			MaxConnectionPerServer: algebraic.Some(1),
		},
	})
	if err != nil {
		t.Fatalf("AddURI(http): %v", err)
	}
	return tk
}

func assertActiveRedirectedServerStats(t *testing.T, ctx context.Context, eng *engine.Engine, gid task.GID, uri, redir string) {
	t.Helper()
	liveServers, err := eng.Tasks().Servers(ctx, gid)
	if err != nil || len(liveServers) != 1 || len(liveServers[0].Servers) != 1 {
		t.Fatalf("Servers(active) = (%+v, %v)", liveServers, err)
	}
	srv := liveServers[0].Servers[0]
	if srv.URI != uri || srv.CurrentURI != redir || srv.DownloadSpeed <= 0 {
		t.Fatalf("expected live redirected ServerInfo with speed>0, got %+v", srv)
	}
}

func assertPauseAllIdleServersAndResume(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	h *testHarness,
	btGate *gatedProtocolEngine,
	httpGID, btGID task.GID,
) {
	t.Helper()
	if err := eng.Tasks().PauseAll(ctx); err != nil {
		t.Fatalf("PauseAll: %v", err)
	}
	idleServers, err := eng.Tasks().Servers(ctx, httpGID)
	if err != nil || len(idleServers) != 1 || len(idleServers[0].Servers) != 2 {
		t.Fatalf("Servers(paused) = (%+v, %v), want 2 fallback URIs", idleServers, err)
	}
	for _, srv := range idleServers[0].Servers {
		if srv.DownloadSpeed != 0 {
			t.Fatalf("paused Servers() must report 0 speed, got %+v", srv)
		}
	}
	if err := eng.Tasks().UnpauseAll(ctx); err != nil {
		t.Fatalf("UnpauseAll: %v", err)
	}
	waitTaskState(t, eng, h.clk, btGID, task.StateActive)
	btGate.session(btGID).release()
	waitTaskState(t, eng, h.clk, btGID, task.StateCompleted)
	waitTaskState(t, eng, h.clk, httpGID, task.StateCompleted)

	if err := h.hooks.Flush(ctx); err != nil {
		t.Fatalf("hooks.Flush: %v", err)
	}
	if !slices.ContainsFunc(h.hooks.DeliveredEvents(), func(he ports.HookEvent) bool {
		return he.GID.Equal(btGID) && he.Hook == fsm.HookBtComplete
	}) {
		t.Fatalf("expected HookBtComplete for BT task %s, got %+v", btGID, h.hooks.DeliveredEvents())
	}
}

func TestEngine_OfflineImportModeZeroSideEffects(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 910)
		defer func() {
			_ = h.hooks.Close()
			_ = h.repo.Close()
		}()
		assertOfflinePartialHTTPRejected(t, h)
		preTasks := seedEnginePreExistingOfflineTasks(t, ctx, h)

		eng, err := engine.New(engine.Config{
			Repo:             h.repo,
			FS:               h.fs,
			Clock:            h.clk,
			Entropy:          h.rng,
			DefaultTargetDir: h.targetDir,
			OfflineImport:    true,
		})
		if err != nil {
			t.Fatalf("engine.New(OfflineImport): %v", err)
		}
		if err := eng.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap(OfflineImport): %v", err)
		}

		importedQueued, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://import.test/queued.bin"}})
		if err != nil {
			t.Fatalf("AddURI(queued): %v", err)
		}
		importedPaused, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://import.test/paused.bin"}})
		if err != nil {
			t.Fatalf("AddURI(paused): %v", err)
		}
		if err := eng.Tasks().Pause(ctx, importedPaused.GID); err != nil {
			t.Fatalf("Pause(imported): %v", err)
		}
		importedTorrent, err := eng.Tasks().AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: buildEngineTestTorrent("offline-import.iso", 32768),
		})
		if err != nil {
			t.Fatalf("AddTorrent(OfflineImport): %v", err)
		}

		synctest.Wait()
		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close(OfflineImport): %v", err)
		}

		assertEnginePreExistingTasksUntouched(t, ctx, h.repo, preTasks)
		assertEngineRepoState(t, ctx, h.repo, importedQueued.ID, task.ProtocolHTTP, task.StatePending)
		assertEngineRepoState(t, ctx, h.repo, importedPaused.ID, task.ProtocolHTTP, task.StatePaused)
		assertEngineRepoState(t, ctx, h.repo, importedTorrent.ID, task.ProtocolBitTorrent, task.StatePending)
	})
}

func assertOfflinePartialHTTPRejected(t *testing.T, h *testHarness) {
	t.Helper()
	if _, err := engine.New(engine.Config{
		Repo:             h.repo,
		FS:               h.fs,
		Clock:            h.clk,
		Entropy:          h.rng,
		DefaultTargetDir: h.targetDir,
		RangeFetcher:     h.fetcher,
		OfflineImport:    true,
	}); !errors.Is(err, engine.ErrInvalidConfig) {
		t.Fatalf("partial RangeFetcher in OfflineImport err = %v, want ErrInvalidConfig", err)
	}
}

func seedEnginePreExistingOfflineTasks(t *testing.T, ctx context.Context, h *testHarness) []*task.Task {
	t.Helper()
	if err := h.fs.EnsureRoot(h.targetDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	finRel := mustLocalDest(t, "pre-fin.bin")
	finPart, _ := finRel.WithSuffix(".part")
	if err := h.fs.WithRoot(h.targetDir, func(root ports.RootHandle) error {
		return root.AtomicReplace(finPart, []byte("keep-fin-part"), 0o644)
	}); err != nil {
		t.Fatalf("seed part: %v", err)
	}
	preFin := seedEngineOfflineTask(t, ctx, h.repo, 9501, task.ProtocolHTTP, task.StateFinalizing, h.targetDir,
		[]string{"https://pre.test/fin.bin"}, finRel)
	preAct := seedEngineOfflineTask(t, ctx, h.repo, 9502, task.ProtocolHTTP, task.StateActive, h.targetDir,
		[]string{"https://pre.test/act.bin"}, mustLocalDest(t, "pre-act.bin"))
	prePend := seedEngineOfflineTask(t, ctx, h.repo, 9503, task.ProtocolBitTorrent, task.StatePending, h.targetDir,
		[]string{"magnet:?xt=urn:btih:3333333333333333333333333333333333333333"}, mustLocalDest(t, "pre-pend.bin"))
	return []*task.Task{preFin, preAct, prePend}
}

func assertEnginePreExistingTasksUntouched(t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, preTasks []*task.Task) {
	t.Helper()
	for _, pre := range preTasks {
		got, err := repo.GetTask(ctx, pre.ID)
		if err != nil {
			t.Fatalf("GetTask(%d): %v", pre.ID, err)
		}
		if got.State != pre.State || !got.UpdatedAt.Equal(pre.UpdatedAt) {
			t.Fatalf("pre-existing task %d mutated: got (%s, %v), want (%s, %v)",
				pre.ID, got.State, got.UpdatedAt, pre.State, pre.UpdatedAt)
		}
	}
}

func seedEngineOfflineTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	rawID task.TaskID,
	proto task.Protocol,
	state task.TaskStateKind,
	targetDir pathalg.LocalDir,
	uris []string,
	rel pathalg.LocalRootedDest,
) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(rawID)
	if err != nil {
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	ts := time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC)
	tk := &task.Task{
		ID:         rawID,
		GID:        gid,
		Protocol:   proto,
		State:      state,
		QueueOrder: int64(rawID),
		Name:       rel.Base(),
		URIs:       uris,
		TargetDir:  targetDir,
		Files:      []task.TaskFile{{Index: 1, RelPath: rel, Length: 512, Selected: true}},
		CreatedAt:  ts,
		UpdatedAt:  ts,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask(%d): %v", rawID, err)
	}
	return tk
}

func assertEngineRepoState(t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, id task.TaskID, wantProto task.Protocol, wantState task.TaskStateKind) {
	t.Helper()
	got, err := repo.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("GetTask(%d): %v", id, err)
	}
	if got.Protocol != wantProto || got.State != wantState {
		t.Fatalf("task %d = (%s, %s), want (%s, %s)", id, got.Protocol, got.State, wantProto, wantState)
	}
}

func TestEngine_TasksSearchStateCountsAndPhase7Options(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 920)
		defer func() {
			_ = h.hooks.Close()
			_ = h.repo.Close()
		}()

		httpGate := newGatedEngine(task.ProtocolHTTP, "http", h.fs)
		s3Gate := newGatedEngine(task.ProtocolS3, "s3://", h.fs)
		ftpGate := newGatedEngine(task.ProtocolFTP, "ftp://", h.fs)
		eng, err := engine.New(engine.Config{
			Repo:                  h.repo,
			FS:                    h.fs,
			Clock:                 h.clk,
			Entropy:               h.rng,
			DefaultTargetDir:      h.targetDir,
			ExtraEngines:          []ports.ProtocolEngine{httpGate, s3Gate, ftpGate},
			Hooks:                 h.hooks,
			ProgressFlushInterval: 200 * time.Millisecond,
			StaticLayers: engine.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(2)},
			},
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		if err := eng.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		gids := seedEngineSearchFixture(t, ctx, eng, h.clk, s3Gate)
		assertEngineSequentialOption(t, ctx, eng, gids[3])
		assertEngineSearchChecks(t, ctx, eng, gids[0], gids[1], gids[2], gids[3], gids[4])
		assertEngineStateCountsAndClose(t, ctx, eng)
	})
}

func seedEngineSearchFixture(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	s3Gate *gatedProtocolEngine,
) [5]task.GID {
	t.Helper()
	t1 := mustEngineAddURI(t, ctx, eng, engine.AddURIRequest{
		Name: "Alpha-Archive.tar.gz",
		URIs: []string{"s3://prod-bucket/alpha.tar.gz"},
	})
	waitTaskState(t, eng, clk, t1.GID, task.StateActive)
	s3Gate.session(t1.GID).release()
	waitTaskState(t, eng, clk, t1.GID, task.StateCompleted)

	t2 := mustEngineAddURI(t, ctx, eng, engine.AddURIRequest{
		Name: "Beta-Image.iso",
		URIs: []string{"https://user:secretPwd42@mirror.test/beta.iso?token=hiddenTok"},
	})
	waitTaskState(t, eng, clk, t2.GID, task.StateActive)

	t3 := mustEngineAddURI(t, ctx, eng, engine.AddURIRequest{
		Name: "Gamma-Backup.zst",
		URIs: []string{"ftp://ftp.test/gamma.zst"},
	})
	waitTaskState(t, eng, clk, t3.GID, task.StateActive)

	t4 := mustEngineAddURI(t, ctx, eng, engine.AddURIRequest{
		Name: "Alpha-Patch.bin",
		URIs: []string{"https://mirror.test/alpha-patch.bin"},
	})
	t5 := mustEngineAddURI(t, ctx, eng, engine.AddURIRequest{
		Name: "Delta-Paused.bin",
		URIs: []string{"https://mirror.test/delta.bin"},
	})
	if err := eng.Tasks().Pause(ctx, t5.GID); err != nil {
		t.Fatalf("Pause(t5): %v", err)
	}
	return [5]task.GID{t1.GID, t2.GID, t3.GID, t4.GID, t5.GID}
}

func mustEngineAddURI(t *testing.T, ctx context.Context, eng *engine.Engine, req engine.AddURIRequest) *task.Task {
	t.Helper()
	added, err := eng.Tasks().AddURI(ctx, req)
	if err != nil {
		t.Fatalf("AddURI(%v): %v", req.URIs, err)
	}
	return added
}

func assertEngineSequentialOption(t *testing.T, ctx context.Context, eng *engine.Engine, gid task.GID) {
	t.Helper()
	if err := eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		SequentialDownload: algebraic.Some(true),
	}); err != nil {
		t.Fatalf("ChangeGlobalOption(bt-sequential): %v", err)
	}
	if eff, err := eng.Options().GetTaskOption(ctx, gid); err != nil || !eff.SequentialDownload {
		t.Fatalf("GetTaskOption SequentialDownload = (%v, %v), want (true, nil)", eff.SequentialDownload, err)
	}
	if err := eng.Options().ChangeTaskOption(ctx, gid, option.TaskOptionLayer{
		SequentialDownload: algebraic.Some(false),
	}); err != nil {
		t.Fatalf("ChangeTaskOption(bt-sequential=false): %v", err)
	}
	if eff, err := eng.Options().GetTaskOption(ctx, gid); err != nil || eff.SequentialDownload {
		t.Fatalf("GetTaskOption after override = (%v, %v), want (false, nil)", eff.SequentialDownload, err)
	}
}

func assertEngineStateCountsAndClose(t *testing.T, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	counts, err := eng.Stats().StateCounts(ctx)
	if err != nil {
		t.Fatalf("StateCounts: %v", err)
	}
	want := engine.StateCounts{
		Pending:   1,
		Active:    2,
		Paused:    1,
		Completed: 1,
	}
	if counts.Pending != want.Pending || counts.Active != want.Active || counts.Paused != want.Paused ||
		counts.Completed != want.Completed || counts.Resolving != 0 || counts.Verifying != 0 ||
		counts.Finalizing != 0 || counts.Seeding != 0 || counts.Error != 0 || counts.Removed != 0 {
		t.Fatalf("unexpected StateCounts: %+v", counts)
	}
	gStat, err := eng.Stats().GlobalStat(ctx)
	if err != nil {
		t.Fatalf("GlobalStat: %v", err)
	}
	if gStat.NumActive != 2 || gStat.NumWaiting != 2 || gStat.NumStopped != 1 ||
		gStat.DownloadSpeed != counts.DownloadSpeed || gStat.UploadSpeed != counts.UploadSpeed {
		t.Fatalf("GlobalStat %+v vs StateCounts %+v mismatch", gStat, counts)
	}

	var zeroEng engine.Engine
	if _, err := zeroEng.Tasks().Search(ctx, engine.TaskFilter{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero.Tasks().Search = %v, want ErrEngineClosed", err)
	}
	if _, err := zeroEng.Stats().StateCounts(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero.Stats().StateCounts = %v, want ErrEngineClosed", err)
	}
	if err := eng.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := eng.Tasks().Search(ctx, engine.TaskFilter{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("closed Tasks().Search = %v, want ErrEngineClosed", err)
	}
	if _, err := eng.Stats().StateCounts(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("closed Stats().StateCounts = %v, want ErrEngineClosed", err)
	}
}

func assertEngineSearchChecks(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	g1, g2, g3, g4, g5 task.GID,
) {
	t.Helper()
	res, err := eng.Tasks().Search(ctx, engine.TaskFilter{Query: "alpha"})
	if err != nil {
		t.Fatalf("Search(alpha): %v", err)
	}
	if res.Total != 2 || len(res.Items) != 2 || !res.Items[0].GID.Equal(g1) || !res.Items[1].GID.Equal(g4) {
		t.Fatalf("Search(alpha) = total=%d items=%d", res.Total, len(res.Items))
	}

	for _, secretTerm := range []string{"secretPwd42", "hiddenTok"} {
		secRes, secErr := eng.Tasks().Search(ctx, engine.TaskFilter{Query: secretTerm})
		if secErr != nil || secRes.Total != 0 || len(secRes.Items) != 0 {
			t.Fatalf("Search(%q) = (%d, %v), want 0 matches", secretTerm, secRes.Total, secErr)
		}
	}

	paged, err := eng.Tasks().Search(ctx, engine.TaskFilter{
		States:    []task.TaskStateKind{task.StateActive, task.StatePaused},
		Protocols: []task.Protocol{task.ProtocolHTTP, task.ProtocolFTP},
		Offset:    1,
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("Search(paged): %v", err)
	}
	if paged.Total != 3 || len(paged.Items) != 1 || !paged.Items[0].GID.Equal(g3) {
		t.Fatalf("Search(paged) = total=%d items=%v, want total=3 [%s]", paged.Total, paged.Items, g3)
	}

	overflowRes, err := eng.Tasks().Search(ctx, engine.TaskFilter{Offset: 2, Limit: math.MaxInt})
	if err != nil || overflowRes.Total != 5 || len(overflowRes.Items) != 3 || !overflowRes.Items[2].GID.Equal(g5) {
		t.Fatalf("Search(overflow) = (total=%d, len=%d, err=%v)", overflowRes.Total, len(overflowRes.Items), err)
	}
	_ = g2

	for _, bad := range []engine.TaskFilter{
		{Offset: -1},
		{Limit: -2},
		{States: []task.TaskStateKind{task.StateInvalid}},
		{Protocols: []task.Protocol{task.ProtocolInvalid}},
	} {
		if _, err := eng.Tasks().Search(ctx, bad); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("Search(%+v) = %v, want ErrInvalidOption", bad, err)
		}
	}
}

func TestEngine_EnabledProtocols(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroEng engine.Engine
	if got := zeroEng.EnabledProtocols(); got != nil {
		t.Fatalf("zero Engine.EnabledProtocols() = %v, want nil", got)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 921)
		cfg := h.baseConfig()
		cfg.ExtraEngines = []ports.ProtocolEngine{
			newGatedEngine(task.ProtocolSFTP, "sftp://", h.fs),
			newGatedEngine(task.ProtocolBitTorrent, "magnet:", h.fs),
		}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(ctx) }()

		want := []task.Protocol{task.ProtocolHTTP, task.ProtocolBitTorrent, task.ProtocolSFTP}
		if got := eng.EnabledProtocols(); !slices.Equal(got, want) {
			t.Fatalf("Engine.EnabledProtocols() = %v, want %v", got, want)
		}
	})
}

func TestEngine_OptionsReloadStaticConfig(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroOpts engine.OptionsFacade
	var nilOpts *engine.OptionsFacade
	if err := zeroOpts.ReloadStaticConfig(context.Background(), engine.StaticConfigUpdate{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero OptionsFacade.ReloadStaticConfig = %v, want ErrEngineClosed", err)
	}
	if err := nilOpts.ReloadStaticConfig(context.Background(), engine.StaticConfigUpdate{}); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("nil OptionsFacade.ReloadStaticConfig = %v, want ErrEngineClosed", err)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 922)
		cfg := h.baseConfig()
		cfg.DefaultTempDir = algebraic.Some(h.tempDir)
		cfg.DuplicatePolicy = engine.DuplicateReject
		cfg.StaticLayers = engine.StaticLayers{
			EnvCLI: option.GlobalOptionLayer{UserAgent: algebraic.Some("env-ua")},
			YAML: option.GlobalOptionLayer{
				UserAgent:              algebraic.Some("yaml-ua-1"),
				Split:                  algebraic.Some(4),
				MaxTries:               algebraic.Some(2),
				MaxConcurrentDownloads: algebraic.Some(2),
			},
		}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		sub, err := eng.Events().Subscribe(ctx)
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		defer sub.Close()

		assertReloadStaticConfigValidation(t, ctx, eng, h.targetDir)

		if err := eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			Split: algebraic.Some(6),
		}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}
		drainEngineGlobalOptionEvents(sub)

		dir2, err := pathalg.ParseLocalDirFor("/downloads-v2", pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			t.Fatalf("ParseLocalDirFor: %v", err)
		}
		upd := engine.StaticConfigUpdate{
			YAMLLayer: option.GlobalOptionLayer{
				UserAgent:              algebraic.Some("yaml-ua-2"),
				Split:                  algebraic.Some(10),
				MaxConcurrentDownloads: algebraic.Some(5),
			},
			DefaultTargetDir: dir2,
			DefaultTempDir:   algebraic.None[pathalg.LocalDir](),
			DuplicatePolicy:  engine.DuplicateSkip,
		}
		if err := eng.Options().ReloadStaticConfig(ctx, upd); err != nil {
			t.Fatalf("ReloadStaticConfig: %v", err)
		}
		assertReloadedEngineOptions(t, ctx, eng, sub, dir2)
		if err := eng.Options().ReloadStaticConfig(ctx, upd); err != nil {
			t.Fatalf("ReloadStaticConfig(noop): %v", err)
		}
		if evs := drainEngineGlobalOptionEvents(sub); len(evs) != 0 {
			t.Fatalf("no-op ReloadStaticConfig emitted events: %v", evs)
		}
		assertEngineDuplicatePolicyReload(t, ctx, eng, upd)

		if err := eng.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := eng.Options().ReloadStaticConfig(ctx, upd); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("ReloadStaticConfig after Close = %v, want ErrEngineClosed", err)
		}
	})
}

func assertReloadStaticConfigValidation(t *testing.T, ctx context.Context, eng *engine.Engine, targetDir pathalg.LocalDir) {
	t.Helper()
	var zeroDir pathalg.LocalDir
	var nilCtx context.Context
	winDir, err := pathalg.ParseLocalDirFor(`C:\downloads`, pathalg.LocalPathFlavorWindows)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(win): %v", err)
	}
	if err := eng.Options().ReloadStaticConfig(nilCtx, engine.StaticConfigUpdate{DefaultTargetDir: targetDir}); !errors.Is(err, engine.ErrInvalidConfig) {
		t.Fatalf("nil ctx = %v, want ErrInvalidConfig", err)
	}
	cases := []struct {
		name string
		upd  engine.StaticConfigUpdate
		want error
	}{
		{"zero DefaultTargetDir", engine.StaticConfigUpdate{DefaultTargetDir: zeroDir}, engine.ErrInvalidConfig},
		{"wrong-flavor DefaultTargetDir", engine.StaticConfigUpdate{DefaultTargetDir: winDir}, engine.ErrInvalidConfig},
		{"Some(zero) DefaultTempDir", engine.StaticConfigUpdate{DefaultTargetDir: targetDir, DefaultTempDir: algebraic.Some(zeroDir)}, engine.ErrInvalidConfig},
		{"wrong-flavor DefaultTempDir", engine.StaticConfigUpdate{DefaultTargetDir: targetDir, DefaultTempDir: algebraic.Some(winDir)}, engine.ErrInvalidConfig},
		{"unknown DuplicatePolicy", engine.StaticConfigUpdate{DefaultTargetDir: targetDir, DuplicatePolicy: engine.DuplicatePolicy(99)}, engine.ErrInvalidConfig},
		{"task-only out", engine.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Out: algebraic.Some("x")}, DefaultTargetDir: targetDir}, engine.ErrInvalidOption},
		{"relative yaml dir", engine.StaticConfigUpdate{YAMLLayer: option.GlobalOptionLayer{Dir: algebraic.Some("rel/dir")}, DefaultTargetDir: targetDir}, engine.ErrInvalidPath},
	}
	for _, tc := range cases {
		if got := eng.Options().ReloadStaticConfig(ctx, tc.upd); !errors.Is(got, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func assertReloadedEngineOptions(t *testing.T, ctx context.Context, eng *engine.Engine, sub *events.SystemSubscription, wantDir pathalg.LocalDir) {
	t.Helper()
	snap, err := eng.Options().GetEffectiveGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("GetEffectiveGlobalOptions: %v", err)
	}
	if snap.Defaults.UserAgent != "env-ua" || snap.Defaults.Split != 6 || snap.Defaults.MaxTries != option.DefaultMaxTries {
		t.Fatalf("unexpected precedence defaults: %+v", snap.Defaults)
	}
	if d, ok := snap.Defaults.Dir.Get(); !ok || d != wantDir.Raw() || snap.Defaults.TempDir.IsSome() {
		t.Fatalf("unexpected dirs: dir=(%q,%v) temp=%v", d, ok, snap.Defaults.TempDir)
	}
	eff, err := eng.Options().GetGlobalOption(ctx)
	if err != nil || eff.MaxConcurrentDownloads != 5 {
		t.Fatalf("GetGlobalOption = (%+v, %v), want MaxConcurrentDownloads=5", eff, err)
	}
	evs := drainEngineGlobalOptionEvents(sub)
	wantKeys := []string{
		option.KeyDir, option.KeyMaxConcurrentDownloads, option.KeyMaxTries,
		option.KeySplit, option.KeyTempDir, option.KeyUserAgent,
	}
	if len(evs) != 1 || !slices.Equal(evs[0].Keys(), wantKeys) {
		t.Fatalf("events = %v, want [%v]", evs, wantKeys)
	}
}

func assertEngineDuplicatePolicyReload(t *testing.T, ctx context.Context, eng *engine.Engine, base engine.StaticConfigUpdate) {
	t.Helper()
	t1, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://example.com/e.bin"}, Paused: true})
	if err != nil || t1.TargetDir.Raw() != base.DefaultTargetDir.Raw() {
		t.Fatalf("AddURI t1 = (%v, %v)", t1, err)
	}
	if dup, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://example.com/e.bin"}, Paused: true}); err != nil || dup.GID != t1.GID {
		t.Fatalf("DuplicateSkip = (%v, %v), want GID %s", dup, err, t1.GID)
	}
	base.DuplicatePolicy = engine.DuplicateAllow
	if err := eng.Options().ReloadStaticConfig(ctx, base); err != nil {
		t.Fatalf("ReloadStaticConfig(allow): %v", err)
	}
	if t2, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://example.com/e.bin"}, Paused: true}); err != nil || t2.GID == t1.GID {
		t.Fatalf("DuplicateAllow = (%v, %v), want distinct GID", t2, err)
	}
	base.DuplicatePolicy = engine.DuplicatePolicyInvalid
	if err := eng.Options().ReloadStaticConfig(ctx, base); err != nil {
		t.Fatalf("ReloadStaticConfig(invalid->reject): %v", err)
	}
	if _, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{URIs: []string{"https://example.com/e.bin"}, Paused: true}); !errors.Is(err, engine.ErrDuplicateTask) {
		t.Fatalf("normalized DuplicateReject = %v, want ErrDuplicateTask", err)
	}
}

func drainEngineGlobalOptionEvents(sub *events.SystemSubscription) []*events.GlobalOptionsChanged {
	var out []*events.GlobalOptionsChanged
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		ev, ok, err := sub.Next(ctx)
		cancel()
		if err != nil || !ok {
			return out
		}
		if goc, isGOC := ev.(*events.GlobalOptionsChanged); isGOC {
			out = append(out, goc)
		}
	}
}
