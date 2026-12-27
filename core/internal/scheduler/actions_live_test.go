package scheduler_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type liveMockEngine struct {
	mu           sync.Mutex
	withLiveStop bool
	stayResolve  bool
	finishFn     func(ctx context.Context, cb ports.SessionCallbacks) error
	sessions     map[task.GID]*liveMockSession
}

func newLiveMockEngine(withLiveStop bool) *liveMockEngine {
	return &liveMockEngine{
		withLiveStop: withLiveStop,
		sessions:     make(map[task.GID]*liveMockSession),
	}
}

func (*liveMockEngine) Protocol() task.Protocol { return task.ProtocolHLS }

func (*liveMockEngine) CanHandle(uri string) bool {
	lower := strings.ToLower(uri)
	return strings.HasPrefix(lower, "hls+http://") || strings.HasPrefix(lower, "hls+https://")
}

func (e *liveMockEngine) Start(
	_ context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.mu.Lock()
	withLive := e.withLiveStop
	stayResolve := e.stayResolve
	e.mu.Unlock()

	base := &liveMockSession{eng: e, cb: cb}
	e.mu.Lock()
	e.sessions[t.GID] = base
	e.mu.Unlock()

	if !stayResolve {
		cb.OnStateHint(task.StateActive)
	}
	if withLive {
		return &liveStoppableMockSession{liveMockSession: base}, nil
	}
	return base, nil
}

type liveMockSession struct {
	eng   *liveMockEngine
	cb    ports.SessionCallbacks
	mu    sync.Mutex
	calls int
}

func (*liveMockSession) Pause(context.Context) error             { return nil }
func (*liveMockSession) Cancel(context.Context) error            { return nil }
func (*liveMockSession) UpdateOptions(ports.SessionUpdate) error { return nil }
func (*liveMockSession) Snapshot() task.TaskProgress             { return task.TaskProgress{} }
func (*liveMockSession) Peers() []ports.PeerInfo                 { return nil }

type liveStoppableMockSession struct {
	*liveMockSession
}

func (s *liveStoppableMockSession) FinishRecording(ctx context.Context) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	s.eng.mu.Lock()
	fn := s.eng.finishFn
	s.eng.mu.Unlock()
	if fn != nil {
		return fn(ctx, s.cb)
	}
	return nil
}

type liveSchedEnv struct {
	clk       *sim.SynctestClock
	fs        *sim.SimScopedFS
	repo      *sim.SimTaskRepo
	targetDir pathalg.LocalDir
	httpEng   *controlledEngine
	hlsEng    *liveMockEngine
	sched     *scheduler.Scheduler
}

func newLiveSchedEnv(t *testing.T, seed uint64, withLiveStop bool) *liveSchedEnv {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	targetDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
	httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
	httpEng.holdStart = true
	hlsEng := newLiveMockEngine(withLiveStop)

	sched, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(seed),
		Engines:          []ports.ProtocolEngine{hlsEng, httpEng},
		DefaultTargetDir: targetDir,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	return &liveSchedEnv{
		clk:       clk,
		fs:        fs,
		repo:      repo,
		targetDir: targetDir,
		httpEng:   httpEng,
		hlsEng:    hlsEng,
		sched:     sched,
	}
}

func TestScheduler_FinishRecording_StatesAndNonBlocking(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newLiveSchedEnv(t, 201, true)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		assertFinishRecordingRejections(t, ctx, env)
		assertFinishRecordingOutsideActorLoop(t, ctx, env)
		assertFinishRecordingResolvingAndError(t, ctx, env)
	})
}

func assertFinishRecordingRejections(t *testing.T, ctx context.Context, env *liveSchedEnv) {
	t.Helper()
	var invalidGID task.GID
	if err := env.sched.FinishRecording(ctx, invalidGID); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("FinishRecording(invalid gid) = %v, want ErrNotFound", err)
	}
	missingGID, _ := task.ParseGID("fedcba9876543210")
	if err := env.sched.FinishRecording(ctx, missingGID); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("FinishRecording(missing gid) = %v, want ErrNotFound", err)
	}

	// 暂停态任务返回 ErrIllegalState。
	pausedHLS, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:   []string{"hls+https://live.example/paused.m3u8"},
		Paused: true,
	})
	if err != nil {
		t.Fatalf("AddURI paused hls: %v", err)
	}
	if err := env.sched.FinishRecording(ctx, pausedHLS.GID); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("FinishRecording(paused) = %v, want ErrIllegalState", err)
	}

	// 终态已完成任务返回 ErrIllegalState。
	doneID := task.TaskID(9951)
	doneGID, _ := task.GIDFromTaskID(doneID)
	doneTask := task.Task{
		ID:          doneID,
		GID:         doneGID,
		Protocol:    task.ProtocolHLS,
		State:       task.StateCompleted,
		Name:        "done.ts",
		URIs:        []string{"hls+https://live.example/done.m3u8"},
		TargetDir:   env.targetDir,
		CompletedAt: algebraic.Some(env.clk.Now()),
		CreatedAt:   env.clk.Now(),
		UpdatedAt:   env.clk.Now(),
	}
	if err := env.repo.CreateTask(ctx, &doneTask); err != nil {
		t.Fatalf("repo.CreateTask: %v", err)
	}
	if err := env.sched.FinishRecording(ctx, doneGID); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("FinishRecording(completed) = %v, want ErrIllegalState", err)
	}

	// 活跃 HTTP 任务不支持 LiveStoppableSession，返回 ErrUnsupportedProtocol。
	httpTask, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"https://example.com/static.bin"},
	})
	if err != nil {
		t.Fatalf("AddURI http: %v", err)
	}
	waitTaskState(t, env.sched, env.clk, httpTask.GID, task.StateActive)
	if err := env.sched.FinishRecording(ctx, httpTask.GID); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
		t.Fatalf("FinishRecording(http active) = %v, want ErrUnsupportedProtocol", err)
	}

	// 未实现 LiveStoppableSession 的 HLS 会话返回 ErrUnsupportedProtocol。
	env.hlsEng.mu.Lock()
	env.hlsEng.withLiveStop = false
	env.hlsEng.mu.Unlock()
	noCapHLS, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"hls+https://live.example/nocap.m3u8"},
	})
	if err != nil {
		t.Fatalf("AddURI noCapHLS: %v", err)
	}
	waitTaskState(t, env.sched, env.clk, noCapHLS.GID, task.StateActive)
	if err := env.sched.FinishRecording(ctx, noCapHLS.GID); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
		t.Fatalf("FinishRecording(non-LiveStoppableSession) = %v, want ErrUnsupportedProtocol", err)
	}
	env.hlsEng.mu.Lock()
	env.hlsEng.withLiveStop = true
	env.hlsEng.mu.Unlock()
}

func assertFinishRecordingOutsideActorLoop(t *testing.T, ctx context.Context, env *liveSchedEnv) {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	env.hlsEng.mu.Lock()
	env.hlsEng.finishFn = func(rctx context.Context, _ ports.SessionCallbacks) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-rctx.Done():
			return rctx.Err()
		}
	}
	env.hlsEng.mu.Unlock()

	activeHLS, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"hls+https://live.example/stream1.m3u8"},
	})
	if err != nil {
		t.Fatalf("AddURI activeHLS: %v", err)
	}
	waitTaskState(t, env.sched, env.clk, activeHLS.GID, task.StateActive)

	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	if err := nursery.Go(func(gctx context.Context) error {
		errCh <- env.sched.FinishRecording(gctx, activeHLS.GID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	// 验证在 FinishRecording 执行期间 Actor 循环不被阻塞。
	if _, err := env.sched.GlobalStat(ctx); err != nil {
		t.Fatalf("GlobalStat blocked during FinishRecording: %v", err)
	}
	close(release)
	if err := nursery.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("FinishRecording(active) = %v, want nil", err)
	}
}

func assertFinishRecordingResolvingAndError(t *testing.T, ctx context.Context, env *liveSchedEnv) {
	t.Helper()
	env.hlsEng.mu.Lock()
	env.hlsEng.stayResolve = true
	env.hlsEng.finishFn = nil
	env.hlsEng.mu.Unlock()

	resolvingHLS, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"hls+https://live.example/resolving.m3u8"},
	})
	if err != nil {
		t.Fatalf("AddURI resolvingHLS: %v", err)
	}
	waitTaskState(t, env.sched, env.clk, resolvingHLS.GID, task.StateResolving)
	synctest.Wait()
	if err := env.sched.FinishRecording(ctx, resolvingHLS.GID); err != nil {
		t.Fatalf("FinishRecording(resolving) = %v, want nil", err)
	}

	// 会话返回非直播状态错误（如 VOD 包装 fsm.ErrIllegalTransition）时应原样透传。
	vodErr := fsm.ErrIllegalTransition
	env.hlsEng.mu.Lock()
	env.hlsEng.finishFn = func(context.Context, ports.SessionCallbacks) error { return vodErr }
	env.hlsEng.mu.Unlock()
	if err := env.sched.FinishRecording(ctx, resolvingHLS.GID); !errors.Is(err, vodErr) {
		t.Fatalf("FinishRecording(vod error) = %v, want %v", err, vodErr)
	}
}

func TestScheduler_FinishRecording_ShutdownAndCancel(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newLiveSchedEnv(t, 202, true)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		entered := make(chan struct{})
		env.hlsEng.mu.Lock()
		env.hlsEng.finishFn = func(rctx context.Context, _ ports.SessionCallbacks) error {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-rctx.Done()
			return rctx.Err()
		}
		env.hlsEng.mu.Unlock()

		liveTask, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"hls+https://live.example/cancel.m3u8"},
		})
		if err != nil {
			t.Fatalf("AddURI liveTask: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, liveTask.GID, task.StateActive)

		// 调用方取消 ctx 返回 context.Canceled。
		callCtx, cancelCall := context.WithCancel(ctx)
		n1, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cancelErrCh := make(chan error, 1)
		if err := n1.Go(func(_ context.Context) error {
			cancelErrCh <- env.sched.FinishRecording(callCtx, liveTask.GID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		<-entered
		cancelCall()
		if err := n1.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-cancelErrCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller canceled FinishRecording = %v, want context.Canceled", err)
		}

		// Shutdown 期间中断阻塞中的 FinishRecording 并返回 ErrSchedulerClosed。
		shutEntered := make(chan struct{})
		env.hlsEng.mu.Lock()
		env.hlsEng.finishFn = func(rctx context.Context, _ ports.SessionCallbacks) error {
			close(shutEntered)
			<-rctx.Done()
			return rctx.Err()
		}
		env.hlsEng.mu.Unlock()

		n2, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatal(err)
		}
		shutErrCh := make(chan error, 1)
		if err := n2.Go(func(gctx context.Context) error {
			shutErrCh <- env.sched.FinishRecording(gctx, liveTask.GID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		<-shutEntered
		if err := env.sched.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if err := n2.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-shutErrCh; !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Fatalf("shutdown FinishRecording = %v, want ErrSchedulerClosed", err)
		}
	})
}

func TestScheduler_PrecheckAddURIs_AllOrNothingValidation(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newLiveSchedEnv(t, 203, true)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		// 合法批次应通过预校验。
		okReqs := []scheduler.AddURIRequest{
			{
				URIs:    []string{"https://m1.example/a.bin", "http://m2.example/a.bin"},
				Options: option.TaskOptionLayer{Out: algebraic.Some("sub/a.bin")},
			},
			{
				URIs:    []string{"https://m1.example/b.bin"},
				Options: option.TaskOptionLayer{Out: algebraic.Some("sub/b.bin")},
			},
		}
		if err := env.sched.PrecheckAddURIs(ctx, okReqs); err != nil {
			t.Fatalf("PrecheckAddURIs(ok) = %v, want nil", err)
		}

		// 第二项协议不支持（FTP 未注册）应拒绝。
		badProtoReqs := []scheduler.AddURIRequest{
			{URIs: []string{"https://m1.example/a.bin"}},
			{URIs: []string{"ftp://ftp.example/b.bin"}},
		}
		if err := env.sched.PrecheckAddURIs(ctx, badProtoReqs); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
			t.Fatalf("PrecheckAddURIs(bad proto) = %v, want ErrUnsupportedProtocol", err)
		}

		// 输出路径加 .part 后缀超出 255 字节上限应拒绝。
		longName := strings.Repeat("a", pathalg.MaxComponentBytes-2)
		badPathReqs := []scheduler.AddURIRequest{
			{
				URIs:    []string{"https://m1.example/long.bin"},
				Options: option.TaskOptionLayer{Out: algebraic.Some(longName)},
			},
		}
		if err := env.sched.PrecheckAddURIs(ctx, badPathReqs); !errors.Is(err, scheduler.ErrInvalidPath) {
			t.Fatalf("PrecheckAddURIs(too long with .part) = %v, want ErrInvalidPath", err)
		}

		// 批次内重复镜像 URI 在 DuplicateReject 下应拒绝。
		dupBatchReqs := []scheduler.AddURIRequest{
			{URIs: []string{"https://m1.example/same.bin"}},
			{URIs: []string{"https://m1.example/same.bin"}},
		}
		if err := env.sched.PrecheckAddURIs(ctx, dupBatchReqs); !errors.Is(err, scheduler.ErrDuplicateTask) {
			t.Fatalf("PrecheckAddURIs(batch duplicate) = %v, want ErrDuplicateTask", err)
		}
	})
}
