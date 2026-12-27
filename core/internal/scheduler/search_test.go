package scheduler_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func TestScheduler_SequentialDownloadOptionMerge(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.July, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(702),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		added := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		})
		waitTaskState(t, sched, clk, added.ID, task.StateActive)
		assertSequentialOptionTransitions(t, ctx, sched, btEng, added.ID)
	})
}

func assertSequentialOptionTransitions(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	btEng *controlledEngine,
	id task.TaskID,
) {
	t.Helper()
	if eff, err := sched.GetEffectiveOptions(ctx, id); err != nil || eff.SequentialDownload {
		t.Fatalf("initial SequentialDownload = (%v, %v), want (false, nil)", eff.SequentialDownload, err)
	}
	if err := applyGlobalOptsMutate(t, ctx, sched, func(s *scheduler.GlobalRuntimeSnapshot) {
		s.Options.SequentialDownload = true
	}); err != nil {
		t.Fatalf("ApplyGlobalOptions: %v", err)
	}
	if eff, err := sched.GetEffectiveOptions(ctx, id); err != nil || !eff.SequentialDownload {
		t.Fatalf("after global enable SequentialDownload = (%v, %v), want (true, nil)", eff.SequentialDownload, err)
	}
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{SequentialDownload: algebraic.SetPatch(false)}); err != nil {
		t.Fatalf("PatchOptions: %v", err)
	}
	if eff, err := sched.GetEffectiveOptions(ctx, id); err != nil || eff.SequentialDownload {
		t.Fatalf("after task override SequentialDownload = (%v, %v), want (false, nil)", eff.SequentialDownload, err)
	}
	sess := btEng.sessionFor(id)
	if sess == nil {
		t.Fatal("expected active session")
	}
	if upd, ok := sess.lastUpdate(); !ok || upd.Options.SequentialDownload {
		t.Fatalf("live session update SequentialDownload = (%v, ok=%v), want (false, true)", upd.Options.SequentialDownload, ok)
	}
}

func TestScheduler_SearchTasksAndRedactionSafety(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		sched := newSearchTestScheduler(t, ctx, clk, fs, repo)
		ids := seedSearchFixtureTasks(t, ctx, sched, clk)

		assertSearchOrderAndCloneIsolation(t, ctx, sched, ids)
		assertSearchQueryAndRedaction(t, ctx, sched, ids)
		assertSearchFiltersAndPagination(t, ctx, sched, ids)
		assertInvalidSearchFilters(t, ctx, sched)
		assertSearchClosedBehavior(t, ctx, sched)
	})
}

func newSearchTestScheduler(
	t *testing.T,
	ctx context.Context,
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	repo *sim.SimTaskRepo,
) *scheduler.Scheduler {
	t.Helper()
	httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
	httpEng.holdStart = true
	ftpEng := newControlledEngine(task.ProtocolFTP, fs, clk)
	ftpEng.schemes = []string{"ftp://", "ftps://"}
	ftpEng.holdStart = true
	s3Eng := newControlledEngine(task.ProtocolS3, fs, clk)
	s3Eng.schemes = []string{"s3://"}

	sched, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(703),
		Engines:          []ports.ProtocolEngine{httpEng, ftpEng, s3Eng},
		DefaultTargetDir: mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX),
		GlobalOptions: globalOptsWith(func(g *option.GlobalOptions) {
			g.MaxConcurrentDownloads = 2
		}),
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	if err := sched.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	return sched
}

func seedSearchFixtureTasks(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
) [5]task.TaskID {
	t.Helper()
	t1 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Ubuntu-Server.iso",
		URIs: []string{"s3://releases-bucket/ubuntu/server.iso"},
	})
	waitTaskState(t, sched, clk, t1.ID, task.StateCompleted)

	t2 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Fedora-Workstation.iso",
		URIs: []string{"https://alice:hunter2secret@dl.example.org/fedora.iso?token=tokSecret99&passkey=ptKey88"},
	})
	waitTaskState(t, sched, clk, t2.ID, task.StateActive)

	t3 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Debian-Netinst.iso",
		URIs: []string{"ftp://bob:ftpPass77@ftp.debian.example/debian.iso"},
	})
	waitTaskState(t, sched, clk, t3.ID, task.StateActive)

	t4 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Ubuntu-Desktop.iso",
		URIs: []string{"https://mirror.example.org/ubuntu-desktop.iso"},
	})

	t5 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Arch-Linux.iso",
		URIs: []string{"https://mirror.example.org/arch.iso"},
	})
	if err := sched.Pause(ctx, t5.ID, false); err != nil {
		t.Fatalf("Pause(t5): %v", err)
	}
	return [5]task.TaskID{t1.ID, t2.ID, t3.ID, t4.ID, t5.ID}
}

func assertSearchOrderAndCloneIsolation(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, ids [5]task.TaskID) {
	t.Helper()
	allRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{})
	if err != nil {
		t.Fatalf("SearchTasks(empty): %v", err)
	}
	assertSearchIDs(t, "all", allRes, 5, ids[:])

	allRes.Items[0].Name = "mutated-locally"
	checkAgain, err := sched.GetTask(ctx, ids[0])
	if err != nil || checkAgain.Name != "Ubuntu-Server.iso" {
		t.Fatalf("SearchTasks leaked internal pointer: got %q (%v)", checkAgain.Name, err)
	}
}

func assertSearchQueryAndRedaction(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, ids [5]task.TaskID) {
	t.Helper()
	ubuntuRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: "  UBUNTU "})
	if err != nil {
		t.Fatalf("SearchTasks(ubuntu): %v", err)
	}
	assertSearchIDs(t, "ubuntu", ubuntuRes, 2, []task.TaskID{ids[0], ids[3]})

	idRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: strings.ToUpper(ids[2].String())})
	if err != nil {
		t.Fatalf("SearchTasks(id): %v", err)
	}
	assertSearchIDs(t, "id", idRes, 1, []task.TaskID{ids[2]})

	hostRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: "DL.EXAMPLE.ORG"})
	if err != nil {
		t.Fatalf("SearchTasks(host): %v", err)
	}
	assertSearchIDs(t, "host", hostRes, 1, []task.TaskID{ids[1]})

	for _, secretTerm := range []string{"hunter2secret", "tokSecret99", "ptKey88", "ftpPass77", "alice", "bob"} {
		secRes, secErr := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: secretTerm})
		if secErr != nil || secRes.Total != 0 || len(secRes.Items) != 0 {
			t.Fatalf("SearchTasks(%q) = (%d, %v), want 0 matches", secretTerm, secRes.Total, secErr)
		}
	}
}

func assertSearchFiltersAndPagination(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, ids [5]task.TaskID) {
	t.Helper()
	liveOnly, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		States: []task.TaskStateKind{task.StateActive, task.StateActive, task.StatePaused},
	})
	if err != nil {
		t.Fatalf("SearchTasks(live states): %v", err)
	}
	assertSearchIDs(t, "live_states", liveOnly, 3, []task.TaskID{ids[1], ids[2], ids[4]})

	protoRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		Protocols: []task.Protocol{task.ProtocolFTP, task.ProtocolS3},
	})
	if err != nil {
		t.Fatalf("SearchTasks(protocols): %v", err)
	}
	assertSearchIDs(t, "protocols", protoRes, 2, []task.TaskID{ids[0], ids[2]})

	page, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Offset: 1, Limit: 2})
	if err != nil {
		t.Fatalf("SearchTasks(page): %v", err)
	}
	assertSearchIDs(t, "page_1_2", page, 5, []task.TaskID{ids[1], ids[2]})

	maxLim, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Offset: 3, Limit: math.MaxInt})
	if err != nil {
		t.Fatalf("SearchTasks(maxLim): %v", err)
	}
	assertSearchIDs(t, "max_limit", maxLim, 5, []task.TaskID{ids[3], ids[4]})

	pastEnd, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Offset: math.MaxInt, Limit: math.MaxInt})
	if err != nil || pastEnd.Total != 5 || pastEnd.Items == nil || len(pastEnd.Items) != 0 {
		t.Fatalf("pastEnd = (%d, len=%d, nil=%v, err=%v)", pastEnd.Total, len(pastEnd.Items), pastEnd.Items == nil, err)
	}
}

func assertSearchClosedBehavior(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	if err := sched.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := sched.SearchTasks(ctx, scheduler.TaskFilter{}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("SearchTasks after Shutdown = %v, want ErrSchedulerClosed", err)
	}
	var zero scheduler.Scheduler
	if _, err := zero.SearchTasks(ctx, scheduler.TaskFilter{}); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("zero.SearchTasks = %v, want ErrSchedulerClosed", err)
	}
}

func assertSearchIDs(t *testing.T, label string, res scheduler.SearchResult, wantTotal int, wantIDs []task.TaskID) {
	t.Helper()
	if res.Total != wantTotal {
		t.Fatalf("%s: Total = %d, want %d", label, res.Total, wantTotal)
	}
	got := make([]task.TaskID, len(res.Items))
	for i, item := range res.Items {
		got[i] = item.ID
	}
	if !slices.Equal(got, wantIDs) {
		t.Fatalf("%s: IDs = %v, want %v", label, got, wantIDs)
	}
}

func assertInvalidSearchFilters(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	badFilters := []scheduler.TaskFilter{
		{Offset: -1},
		{Limit: -1},
		{States: []task.TaskStateKind{task.StateInvalid}},
		{States: []task.TaskStateKind{task.TaskStateKind(99)}},
		{Protocols: []task.Protocol{task.ProtocolInvalid}},
		{Protocols: []task.Protocol{task.Protocol(99)}},
	}
	for i, f := range badFilters {
		if _, err := sched.SearchTasks(ctx, f); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("badFilters[%d] err = %v, want ErrInvalidOption", i, err)
		}
	}
}

func TestScheduler_StateCountsAllStatesAndLiveMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.July, 4, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		httpEng := &schemeManualEngine{manualCallbackEngine: newManualCallbackEngine(task.ProtocolHTTP), prefix: "http"}
		btEng := &schemeManualEngine{manualCallbackEngine: newManualCallbackEngine(task.ProtocolBitTorrent), prefix: "magnet:"}
		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(704),
			Engines:          []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir: mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX),
			GlobalOptions: globalOptsWith(func(g *option.GlobalOptions) {
				g.MaxConcurrentDownloads = 3
			}),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		seedStateCountsLiveTasks(t, ctx, sched, clk, fs, httpEng, btEng)
		seedStateCountsTerminalAndWaitingTasks(t, ctx, sched, clk, fs, httpEng)
		synctest.Wait()

		assertStateCountsAndGlobalStat(t, ctx, sched)
		assertStateCountsPurgeAndClosed(t, ctx, sched)
	})
}

func seedStateCountsLiveTasks(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	httpEng, btEng *schemeManualEngine,
) {
	t.Helper()
	tResolving := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/resolving.bin"}})
	waitTaskState(t, sched, clk, tResolving.ID, task.StateResolving)

	tActive := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/active.bin"}})
	waitTaskState(t, sched, clk, tActive.ID, task.StateResolving)
	actSess := httpEng.waitSession(t, tActive.ID)
	if err := actSess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name: "active.bin", TotalLength: 1000, AcceptRanges: true,
	}); err != nil {
		t.Fatalf("OnMetadataResolved(active): %v", err)
	}
	actSess.cb.OnProgress(
		task.TaskProgress{TotalLength: 1000, CompletedLength: 400, AcceptRanges: true},
		task.TaskLiveMetrics{DownloadSpeed: 5000, Connections: 4},
	)
	waitTaskState(t, sched, clk, tActive.ID, task.StateActive)

	tSeed := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc"},
	})
	waitTaskState(t, sched, clk, tSeed.ID, task.StateResolving)
	seedSess := btEng.waitSession(t, tSeed.ID)
	seedRel := mustDest(t, "seed.bin", pathalg.LocalPathFlavorPOSIX)
	seedPart, _ := seedRel.WithSuffix(".part")
	writeDurableFile(t, fs, mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX), seedPart, []byte("seed-data"))
	if err := seedSess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name: "seed.bin", TotalLength: 9,
		Files: []task.TaskFile{{Index: 0, RelPath: seedRel, Length: 9, Selected: true}},
	}); err != nil {
		t.Fatalf("OnMetadataResolved(seed): %v", err)
	}
	seedSess.cb.OnCompleted()
	waitTaskState(t, sched, clk, tSeed.ID, task.StateSeeding)
	seedSess.cb.OnProgress(
		task.TaskProgress{TotalLength: 9, CompletedLength: 9},
		task.TaskLiveMetrics{UploadSpeed: 2200, Connections: 3},
	)
}

func seedStateCountsTerminalAndWaitingTasks(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	httpEng *schemeManualEngine,
) {
	t.Helper()
	tErr := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/err.bin"}})
	waitTaskState(t, sched, clk, tErr.ID, task.StateResolving)
	httpEng.waitSession(t, tErr.ID).cb.OnError(task.ErrorNotFound, errors.New("http 404"))
	waitTaskState(t, sched, clk, tErr.ID, task.StateError)

	tDone := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/done.bin"}})
	waitTaskState(t, sched, clk, tDone.ID, task.StateResolving)
	doneSess := httpEng.waitSession(t, tDone.ID)
	doneRel := mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX)
	donePart, _ := doneRel.WithSuffix(".part")
	writeDurableFile(t, fs, mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX), donePart, []byte("done"))
	if err := doneSess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name: "done.bin", TotalLength: 4,
		Files: []task.TaskFile{{Index: 0, RelPath: doneRel, Length: 4, Selected: true}},
	}); err != nil {
		t.Fatalf("OnMetadataResolved(done): %v", err)
	}
	doneSess.cb.OnCompleted()
	waitTaskState(t, sched, clk, tDone.ID, task.StateCompleted)

	tRem := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/rem.bin"}})
	waitTaskState(t, sched, clk, tRem.ID, task.StateResolving)
	if _, err := sched.Remove(ctx, tRem.ID, scheduler.RemoveOptions{Force: true}); err != nil {
		t.Fatalf("Remove(tRem): %v", err)
	}
	waitTaskState(t, sched, clk, tRem.ID, task.StateRemoved)

	tRes2 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/res2.bin"}})
	waitTaskState(t, sched, clk, tRes2.ID, task.StateResolving)
	_ = mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/pend.bin"}})
	tPaused := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/paused.bin"}})
	if err := sched.Pause(ctx, tPaused.ID, false); err != nil {
		t.Fatalf("Pause(tPaused): %v", err)
	}
}

func assertStateCountsAndGlobalStat(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	counts, err := sched.StateCounts(ctx)
	if err != nil {
		t.Fatalf("StateCounts: %v", err)
	}
	want := scheduler.StateCounts{
		Pending:           1,
		Resolving:         2,
		Active:            1,
		Paused:            1,
		Seeding:           1,
		Completed:         1,
		Error:             1,
		Removed:           1,
		ActiveConnections: 7,
		DownloadSpeed:     5000,
		UploadSpeed:       2200,
	}
	if counts != want {
		t.Fatalf("StateCounts = %+v, want %+v", counts, want)
	}
	gStat, err := sched.GlobalStat(ctx)
	if err != nil {
		t.Fatalf("GlobalStat: %v", err)
	}
	activeSum := counts.Resolving + counts.Active + counts.Verifying + counts.Finalizing + counts.Seeding
	waitingSum := counts.Pending + counts.Paused
	stoppedSum := counts.Completed + counts.Error + counts.Removed
	if gStat.NumActive != activeSum || gStat.NumWaiting != waitingSum || gStat.NumStopped != stoppedSum ||
		gStat.DownloadSpeed != counts.DownloadSpeed || gStat.UploadSpeed != counts.UploadSpeed {
		t.Fatalf("GlobalStat %+v inconsistent with StateCounts %+v", gStat, counts)
	}
}

func assertStateCountsPurgeAndClosed(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	if _, err := sched.PurgeStopped(ctx); err != nil {
		t.Fatalf("PurgeStopped: %v", err)
	}
	afterPurge, err := sched.StateCounts(ctx)
	if err != nil {
		t.Fatalf("StateCounts(after purge): %v", err)
	}
	if afterPurge.Completed != 0 || afterPurge.Error != 0 || afterPurge.Removed != 0 {
		t.Fatalf("terminal counts after purge = (%d,%d,%d), want (0,0,0)", afterPurge.Completed, afterPurge.Error, afterPurge.Removed)
	}
	if err := sched.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := sched.StateCounts(ctx); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("StateCounts after Shutdown = %v, want ErrSchedulerClosed", err)
	}
	var zero scheduler.Scheduler
	if _, err := zero.StateCounts(ctx); !errors.Is(err, scheduler.ErrSchedulerClosed) {
		t.Fatalf("zero.StateCounts = %v, want ErrSchedulerClosed", err)
	}
}

func mustAddTask(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, req scheduler.AddURIRequest) *task.Task {
	t.Helper()
	added, err := sched.AddURI(ctx, req)
	if err != nil {
		t.Fatalf("AddURI(%v): %v", req.URIs, err)
	}
	return added
}

type schemeManualEngine struct {
	*manualCallbackEngine
	prefix string
}

func (e *schemeManualEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(strings.ToLower(uri), e.prefix)
}
