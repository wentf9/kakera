package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func buildCompatTestTorrent(name string, announce string, announceList [][]string) []byte {
	pieces := strings.Repeat("a", 20)
	info := fmt.Sprintf("d6:lengthi1024e4:name%d:%s12:piece lengthi1024e6:pieces20:%se", len(name), name, pieces)
	var b strings.Builder
	b.WriteByte('d')
	if announce != "" {
		fmt.Fprintf(&b, "8:announce%d:%s", len(announce), announce)
	}
	if len(announceList) > 0 {
		b.WriteString("13:announce-listl")
		for _, tier := range announceList {
			b.WriteByte('l')
			for _, u := range tier {
				fmt.Fprintf(&b, "%d:%s", len(u), u)
			}
			b.WriteByte('e')
		}
		b.WriteByte('e')
	}
	fmt.Fprintf(&b, "4:info%s", info)
	b.WriteByte('e')
	return []byte(b.String())
}

type btCompatMockEngine struct {
	mu          sync.Mutex
	withLiveAPI bool
	trackers    []ports.TrackerInfo
	reannFn     func(ctx context.Context) error
	stayResolve bool
	sessions    map[task.GID]*btCompatMockSession
}

func newBTCompatMockEngine(withLiveAPI bool) *btCompatMockEngine {
	return &btCompatMockEngine{
		withLiveAPI: withLiveAPI,
		sessions:    make(map[task.GID]*btCompatMockSession),
	}
}

func (*btCompatMockEngine) Protocol() task.Protocol { return task.ProtocolBitTorrent }

func (*btCompatMockEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(strings.ToLower(uri), "magnet:")
}

func (e *btCompatMockEngine) Start(
	_ context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.mu.Lock()
	withLive := e.withLiveAPI
	trackers := slices.Clone(e.trackers)
	stayResolve := e.stayResolve
	e.mu.Unlock()

	base := &btCompatMockSession{
		eng:      e,
		trackers: trackers,
	}
	e.mu.Lock()
	e.sessions[t.GID] = base
	e.mu.Unlock()

	if !stayResolve && t.State != task.StateSeeding {
		cb.OnStateHint(task.StateActive)
	}
	if withLive {
		return &btCompatLiveSession{btCompatMockSession: base}, nil
	}
	return base, nil
}

type btCompatMockSession struct {
	eng      *btCompatMockEngine
	mu       sync.Mutex
	trackers []ports.TrackerInfo
	calls    int
}

func (*btCompatMockSession) Pause(context.Context) error             { return nil }
func (*btCompatMockSession) Cancel(context.Context) error            { return nil }
func (*btCompatMockSession) UpdateOptions(ports.SessionUpdate) error { return nil }
func (*btCompatMockSession) Snapshot() task.TaskProgress             { return task.TaskProgress{} }
func (*btCompatMockSession) Peers() []ports.PeerInfo                 { return nil }
func (*btCompatMockSession) OnFinalized([]task.TaskFile) error       { return nil }

type btCompatLiveSession struct {
	*btCompatMockSession
}

func (s *btCompatLiveSession) Trackers() []ports.TrackerInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.trackers)
}

func (s *btCompatLiveSession) Reannounce(ctx context.Context) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	s.eng.mu.Lock()
	fn := s.eng.reannFn
	s.eng.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

type compatSchedEnv struct {
	clk       *sim.SynctestClock
	fs        *sim.SimScopedFS
	repo      *sim.SimTaskRepo
	targetDir pathalg.LocalDir
	httpEng   *controlledEngine
	btEng     *btCompatMockEngine
	sched     *scheduler.Scheduler
}

func newCompatSchedEnv(t *testing.T, seed uint64, withLiveAPI bool) *compatSchedEnv {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	targetDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
	httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
	httpEng.holdStart = true
	btEng := newBTCompatMockEngine(withLiveAPI)

	sched, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(seed),
		Engines:          []ports.ProtocolEngine{httpEng, btEng},
		DefaultTargetDir: targetDir,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	return &compatSchedEnv{
		clk:       clk,
		fs:        fs,
		repo:      repo,
		targetDir: targetDir,
		httpEng:   httpEng,
		btEng:     btEng,
		sched:     sched,
	}
}

func TestScheduler_GetTrackers_StaticFallbackAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newCompatSchedEnv(t, 101, false)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		assertGetTrackersValidationAndHTTP(t, ctx, env.sched)
		pausedGID := assertPausedTorrentStaticTrackers(t, ctx, env.sched)
		assertActiveMagnetFallbackTrackers(t, ctx, env.sched)
		assertCompletedHybridFallbackTrackers(t, ctx, env)

		if err := env.sched.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if _, err := env.sched.GetTrackers(ctx, pausedGID); !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Fatalf("closed GetTrackers err = %v, want ErrSchedulerClosed", err)
		}
	})
}

func assertGetTrackersValidationAndHTTP(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	var invalidGID task.GID
	if _, err := sched.GetTrackers(ctx, invalidGID); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("invalid gid err = %v, want ErrNotFound", err)
	}
	missingGID, _ := task.ParseGID("fedcba9876543210")
	if _, err := sched.GetTrackers(ctx, missingGID); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("missing gid err = %v, want ErrNotFound", err)
	}

	httpTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:   []string{"https://example.com/file.bin"},
		Paused: true,
	})
	if err != nil {
		t.Fatalf("AddURI http: %v", err)
	}
	httpTrackers, err := sched.GetTrackers(ctx, httpTask.GID)
	if err != nil {
		t.Fatalf("GetTrackers(http): %v", err)
	}
	if httpTrackers == nil || len(httpTrackers) != 0 {
		t.Fatalf("GetTrackers(http) = %#v, want non-nil empty slice", httpTrackers)
	}
}

func assertPausedTorrentStaticTrackers(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) task.GID {
	t.Helper()
	blob := buildCompatTestTorrent("movie.mkv", "", [][]string{
		{
			"https://pt.example.com/0123456789abcdef0123456789abcdef/announce?passkey=secret111",
			"https://backup.example.com/announce",
		},
		{
			"udp://tracker.example.org:6969/announce",
		},
	})
	pausedTor, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{MetaBlob: blob, Paused: true})
	if err != nil {
		t.Fatalf("AddTorrent(paused): %v", err)
	}
	got, err := sched.GetTrackers(ctx, pausedTor.GID)
	if err != nil {
		t.Fatalf("GetTrackers(paused): %v", err)
	}
	if len(got) != 3 || got[0].Tier != 0 || got[1].Tier != 0 || got[2].Tier != 1 {
		t.Fatalf("unexpected paused trackers/tiers: %+v", got)
	}
	for _, tr := range got {
		if tr.Status != ports.TrackerStatusDisabled {
			t.Errorf("paused tracker status = %v, want Disabled", tr.Status)
		}
		if tr.NumSeeds != -1 || tr.NumLeeches != -1 || tr.NumDownloaded != -1 || tr.NumPeers != 0 {
			t.Errorf("unexpected static counts: %+v", tr)
		}
		if strings.Contains(tr.URL, "0123456789abcdef0123456789abcdef") || strings.Contains(tr.URL, "secret111") {
			t.Errorf("tracker URL leaked passkey: %q", tr.URL)
		}
	}
	return pausedTor.GID
}

func assertActiveMagnetFallbackTrackers(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	magnetURI := "magnet:?xt=urn:btih:1111111111111111111111111111111111111111" +
		"&tr=https%3A%2F%2Fpt.example.net%2Fannounce%3Fpasskey%3Dmagsecret222" +
		"&tr=udp%3A%2F%2Fopen.example.net%3A1337%2Fannounce"
	magTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{magnetURI}})
	if err != nil {
		t.Fatalf("AddURI magnet: %v", err)
	}
	synctest.Wait()
	got, err := sched.GetTrackers(ctx, magTask.GID)
	if err != nil {
		t.Fatalf("GetTrackers(magnet): %v", err)
	}
	if len(got) != 2 || got[0].Tier != 0 || got[1].Tier != 1 {
		t.Fatalf("magnet trackers/tiers = %+v, want 2 trackers at tiers 0,1", got)
	}
	if got[0].Status != ports.TrackerStatusNotContacted || strings.Contains(got[0].URL, "magsecret222") {
		t.Fatalf("magnet tracker[0] = %+v, want NotContacted & redacted", got[0])
	}
}

func assertCompletedHybridFallbackTrackers(t *testing.T, ctx context.Context, env *compatSchedEnv) {
	t.Helper()
	doneID := task.TaskID(9901)
	doneGID, _ := task.GIDFromTaskID(doneID)
	singleBlob := buildCompatTestTorrent("done.bin", "https://t1.example.com/announce?passkey=donekey333", nil)
	hybridMagnet := "magnet:?xt=urn:btih:2222222222222222222222222222222222222222" +
		"&tr=https%3A%2F%2Ft1.example.com%2Fannounce%3Fpasskey%3Ddonekey333" +
		"&tr=udp%3A%2F%2Fextra.example.com%3A80"
	doneTask := task.Task{
		ID:          doneID,
		GID:         doneGID,
		Protocol:    task.ProtocolBitTorrent,
		State:       task.StateCompleted,
		Name:        "done.bin",
		TargetDir:   env.targetDir,
		MetaBlob:    singleBlob,
		URIs:        []string{hybridMagnet},
		CompletedAt: algebraic.Some(env.clk.Now()),
		CreatedAt:   env.clk.Now(),
		UpdatedAt:   env.clk.Now(),
	}
	if err := env.repo.CreateTask(ctx, &doneTask); err != nil {
		t.Fatalf("repo.CreateTask: %v", err)
	}
	got, err := env.sched.GetTrackers(ctx, doneGID)
	if err != nil {
		t.Fatalf("GetTrackers(completed): %v", err)
	}
	if len(got) != 2 || got[0].Tier != 0 || got[1].Tier != 1 {
		t.Fatalf("completed hybrid trackers = %+v, want 2 deduped trackers at tiers 0,1", got)
	}
	if got[0].Status != ports.TrackerStatusDisabled || got[1].Status != ports.TrackerStatusDisabled {
		t.Fatalf("completed trackers must be Disabled: %+v", got)
	}
	if strings.Contains(got[0].URL, "donekey333") {
		t.Fatalf("completed tracker URL leaked passkey: %q", got[0].URL)
	}
}

func TestScheduler_GetTrackers_LiveProviderRedacted(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newCompatSchedEnv(t, 102, true)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		env.btEng.trackers = []ports.TrackerInfo{
			{
				URL:             "https://pt.live.example/announce?passkey=livepasskey444",
				Tier:            0,
				Status:          ports.TrackerStatusWorking,
				NumPeers:        15,
				NumSeeds:        8,
				NumLeeches:      3,
				NumDownloaded:   -1,
				Message:         "ok via https://pt.live.example/announce?passkey=msgsecret555",
				LastAnnounceAt:  env.clk.Now(),
				NextAnnounceAt:  env.clk.Now().Add(30 * time.Minute),
				AnnounceSuccess: true,
			},
		}

		tk, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:3333333333333333333333333333333333333333"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, tk.GID, task.StateActive)

		got, err := env.sched.GetTrackers(ctx, tk.GID)
		if err != nil || len(got) != 1 {
			t.Fatalf("GetTrackers(live) = (%+v, %v), want 1 tracker", got, err)
		}
		if got[0].Status != ports.TrackerStatusWorking || got[0].NumPeers != 15 || got[0].NumSeeds != 8 || !got[0].AnnounceSuccess {
			t.Fatalf("unexpected live tracker stats: %+v", got[0])
		}
		if strings.Contains(got[0].URL, "livepasskey444") || strings.Contains(got[0].Message, "msgsecret555") {
			t.Fatalf("live tracker leaked secret: %+v", got[0])
		}

		// Empty live response stays authoritative non-nil empty slice even when magnet has tr=.
		env.btEng.mu.Lock()
		env.btEng.trackers = nil
		env.btEng.mu.Unlock()
		tkEmpty, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:4444444444444444444444444444444444444444&tr=http%3A%2F%2Ffallback.example%2Fannounce"},
		})
		if err != nil {
			t.Fatalf("AddURI empty live: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, tkEmpty.GID, task.StateActive)
		gotEmpty, err := env.sched.GetTrackers(ctx, tkEmpty.GID)
		if err != nil || gotEmpty == nil || len(gotEmpty) != 0 {
			t.Fatalf("expected non-nil empty live tracker slice, got (%#v, %v)", gotEmpty, err)
		}
	})
}

func TestScheduler_Reannounce_StatesAndNonBlocking(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newCompatSchedEnv(t, 103, true)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		assertReannounceRejections(t, ctx, env)
		assertReannounceOutsideActorLoop(t, ctx, env)
		assertReannounceResolvingAndSeeding(t, ctx, env)
	})
}

func assertReannounceRejections(t *testing.T, ctx context.Context, env *compatSchedEnv) {
	t.Helper()
	var invalidGID task.GID
	if err := env.sched.Reannounce(ctx, invalidGID); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("Reannounce(invalid gid) err = %v, want ErrNotFound", err)
	}
	httpTask, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs:   []string{"https://example.com/a.bin"},
		Paused: true,
	})
	if err != nil {
		t.Fatalf("AddURI http: %v", err)
	}
	if err := env.sched.Reannounce(ctx, httpTask.GID); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
		t.Fatalf("Reannounce(http) err = %v, want ErrUnsupportedProtocol", err)
	}
	pausedTor, err := env.sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
		MetaBlob: buildCompatTestTorrent("paused.bin", "http://t.example/announce", nil),
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("AddTorrent paused: %v", err)
	}
	if err := env.sched.Reannounce(ctx, pausedTor.GID); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("Reannounce(paused) err = %v, want ErrIllegalState", err)
	}

	env.btEng.mu.Lock()
	env.btEng.withLiveAPI = false
	env.btEng.mu.Unlock()
	noCapBT, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:7777777777777777777777777777777777777777"},
	})
	if err != nil {
		t.Fatalf("AddURI noCapBT: %v", err)
	}
	waitTaskState(t, env.sched, env.clk, noCapBT.GID, task.StateActive)
	if err := env.sched.Reannounce(ctx, noCapBT.GID); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("Reannounce(non-ReannounceableSession) err = %v, want ErrIllegalState", err)
	}
	env.btEng.mu.Lock()
	env.btEng.withLiveAPI = true
	env.btEng.mu.Unlock()
}

func assertReannounceOutsideActorLoop(t *testing.T, ctx context.Context, env *compatSchedEnv) {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	env.btEng.mu.Lock()
	env.btEng.reannFn = func(rctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-rctx.Done():
			return rctx.Err()
		}
	}
	env.btEng.mu.Unlock()

	activeBT, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:5555555555555555555555555555555555555555"},
	})
	if err != nil {
		t.Fatalf("AddURI activeBT: %v", err)
	}
	waitTaskState(t, env.sched, env.clk, activeBT.GID, task.StateActive)

	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	if err := nursery.Go(func(gctx context.Context) error {
		errCh <- env.sched.Reannounce(gctx, activeBT.GID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	<-entered
	if _, err := env.sched.GlobalStat(ctx); err != nil {
		t.Fatalf("GlobalStat blocked during Reannounce: %v", err)
	}
	close(release)
	if err := nursery.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Reannounce(active) err = %v, want nil", err)
	}
}

func assertReannounceResolvingAndSeeding(t *testing.T, ctx context.Context, env *compatSchedEnv) {
	t.Helper()
	env.btEng.mu.Lock()
	env.btEng.stayResolve = true
	env.btEng.reannFn = nil
	env.btEng.mu.Unlock()

	resolvingBT, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:6666666666666666666666666666666666666666"},
	})
	if err != nil {
		t.Fatalf("AddURI resolvingBT: %v", err)
	}
	waitTaskState(t, env.sched, env.clk, resolvingBT.GID, task.StateResolving)
	synctest.Wait()
	if err := env.sched.Reannounce(ctx, resolvingBT.GID); err != nil {
		t.Fatalf("Reannounce(resolving) err = %v, want nil", err)
	}
}

func TestScheduler_Reannounce_SeedingAndErrorPropagation(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newCompatSchedEnv(t, 105, true)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		seedID := task.TaskID(9910)
		seedGID, _ := task.GIDFromTaskID(seedID)
		seedTask := task.Task{
			ID:          seedID,
			GID:         seedGID,
			Protocol:    task.ProtocolBitTorrent,
			State:       task.StateSeeding,
			Name:        "seed.mkv",
			TargetDir:   env.targetDir,
			MetaBlob:    buildCompatTestTorrent("seed.mkv", "http://t.example/announce", nil),
			CompletedAt: algebraic.Some(env.clk.Now()),
			CreatedAt:   env.clk.Now(),
			UpdatedAt:   env.clk.Now(),
		}
		if err := env.repo.CreateTask(ctx, &seedTask); err != nil {
			t.Fatalf("repo.CreateTask: %v", err)
		}
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, seedGID, task.StateSeeding)
		synctest.Wait()

		if err := env.sched.Reannounce(ctx, seedGID); err != nil {
			t.Fatalf("Reannounce(seeding) err = %v, want nil", err)
		}

		wantErr := errors.New("tracker announce failed")
		env.btEng.mu.Lock()
		env.btEng.reannFn = func(context.Context) error { return wantErr }
		env.btEng.mu.Unlock()
		if err := env.sched.Reannounce(ctx, seedGID); !errors.Is(err, wantErr) {
			t.Fatalf("Reannounce(error) err = %v, want %v", err, wantErr)
		}
	})
}

func TestScheduler_Reannounce_ShutdownAndCancel(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newCompatSchedEnv(t, 104, true)
		defer func() { _ = env.sched.Shutdown(context.Background()) }()

		entered := make(chan struct{})
		env.btEng.mu.Lock()
		env.btEng.reannFn = func(rctx context.Context) error {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-rctx.Done()
			return rctx.Err()
		}
		env.btEng.mu.Unlock()

		btTask, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:8888888888888888888888888888888888888888"},
		})
		if err != nil {
			t.Fatalf("AddURI btTask: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, btTask.GID, task.StateActive)

		// Caller context cancellation returns context.Canceled.
		callCtx, cancelCall := context.WithCancel(ctx)
		n1, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cancelErrCh := make(chan error, 1)
		if err := n1.Go(func(_ context.Context) error {
			cancelErrCh <- env.sched.Reannounce(callCtx, btTask.GID)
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
			t.Fatalf("caller canceled Reannounce err = %v, want context.Canceled", err)
		}

		// Shutdown interrupts blocked Reannounce cleanly with ErrSchedulerClosed.
		shutEntered := make(chan struct{})
		env.btEng.mu.Lock()
		env.btEng.reannFn = func(rctx context.Context) error {
			close(shutEntered)
			<-rctx.Done()
			return rctx.Err()
		}
		env.btEng.mu.Unlock()

		n2, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatal(err)
		}
		shutErrCh := make(chan error, 1)
		if err := n2.Go(func(gctx context.Context) error {
			shutErrCh <- env.sched.Reannounce(gctx, btTask.GID)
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
			t.Fatalf("shutdown Reannounce err = %v, want ErrSchedulerClosed", err)
		}
	})
}
