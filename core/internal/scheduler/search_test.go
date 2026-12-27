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

func TestScheduler_OfflineImportAllV2Protocols(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(701),
			DefaultTargetDir: mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX),
			OfflineImport:    true,
		})
		if err != nil {
			t.Fatalf("scheduler.New(OfflineImport): %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		assertOfflineProtocolCases(t, ctx, sched)
		assertOfflineRejectionsAndUpdateURIs(t, ctx, sched)
	})
}

func assertOfflineProtocolCases(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	cases := []struct {
		uri   string
		proto task.Protocol
	}{
		{"https://cdn.example/files/archive.tar.gz", task.ProtocolHTTP},
		{"https://cdn.example/files/archive.bin?ref=master.m3u8", task.ProtocolHTTP},
		{"https://cdn.example/files/archive.bin?ref=manifest.mpd", task.ProtocolHTTP},
		{"https://cdn.example/live/master.m3u8?token=tok123", task.ProtocolHLS},
		{"http://cdn.example/vod/INDEX.M3U8#part", task.ProtocolHLS},
		{"hls+http://cdn.example/stream", task.ProtocolHLS},
		{"hls+https://cdn.example/stream", task.ProtocolHLS},
		{"https://cdn.example/vod/manifest.mpd?token=tok456", task.ProtocolDASH},
		{"http://cdn.example/vod/STREAM.MPD#part", task.ProtocolDASH},
		{"dash+http://cdn.example/stream", task.ProtocolDASH},
		{"dash+https://cdn.example/stream", task.ProtocolDASH},
		{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", task.ProtocolBitTorrent},
		{"ftp://user:pass@ftp.example/pub/debian.iso", task.ProtocolFTP},
		{"ftps://ftp.example:990/pub/alpine.iso", task.ProtocolFTP},
		{"sftp://user@sftp.example:2222/srv/backup.zst", task.ProtocolSFTP},
		{"webdav://dav.example/docs/report.pdf", task.ProtocolWebDAV},
		{"webdavs://dav.example/docs/slides.pdf", task.ProtocolWebDAV},
		{"s3://my-bucket/releases/v2/app.tar.gz", task.ProtocolS3},
	}
	for _, tc := range cases {
		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{tc.uri}})
		if err != nil {
			t.Fatalf("AddURI(%q) err = %v", tc.uri, err)
		}
		if added.Protocol != tc.proto || added.State != task.StatePending {
			t.Fatalf("AddURI(%q) = (%s, %s), want (%s, pending)", tc.uri, added.Protocol, added.State, tc.proto)
		}
	}
}

func assertOfflineRejectionsAndUpdateURIs(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	for _, bad := range []string{"gopher://example.com/1", "hls://cdn.example/stream", "dash://cdn.example/stream", "ftp://", "s3:///missing-bucket", "sftp://:22/x"} {
		if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{bad}}); !errors.Is(err, scheduler.ErrUnsupportedProtocol) {
			t.Fatalf("AddURI(%q) err = %v, want ErrUnsupportedProtocol", bad, err)
		}
	}
	hlsTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"hls+https://cdn.example/v1/live"}})
	if err != nil {
		t.Fatalf("AddURI(hls): %v", err)
	}
	if err := sched.UpdateURIs(ctx, hlsTask.GID, []string{"https://cdn.example/v2/live.m3u8"}); err != nil {
		t.Fatalf("UpdateURIs(hls -> .m3u8): %v", err)
	}
	if err := sched.UpdateURIs(ctx, hlsTask.GID, []string{"hls://cdn.example/v2/live"}); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("UpdateURIs(hls -> hls://) = %v, want ErrInvalidURI", err)
	}
	if err := sched.UpdateURIs(ctx, hlsTask.GID, []string{"https://cdn.example/v2/plain.bin"}); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("UpdateURIs(hls -> http) = %v, want ErrInvalidURI", err)
	}
	dashTask, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"dash+https://cdn.example/v1/vod"}})
	if err != nil {
		t.Fatalf("AddURI(dash): %v", err)
	}
	if err := sched.UpdateURIs(ctx, dashTask.GID, []string{"https://cdn.example/v2/vod.mpd"}); err != nil {
		t.Fatalf("UpdateURIs(dash -> .mpd): %v", err)
	}
	if err := sched.UpdateURIs(ctx, dashTask.GID, []string{"dash://cdn.example/v2/vod"}); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("UpdateURIs(dash -> dash://) = %v, want ErrInvalidURI", err)
	}
	if err := sched.UpdateURIs(ctx, dashTask.GID, []string{"https://cdn.example/v2/plain.bin"}); !errors.Is(err, scheduler.ErrInvalidURI) {
		t.Fatalf("UpdateURIs(dash -> http) = %v, want ErrInvalidURI", err)
	}
}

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
		waitTaskState(t, sched, clk, added.GID, task.StateActive)
		assertSequentialOptionTransitions(t, ctx, sched, btEng, added.GID)
	})
}

func assertSequentialOptionTransitions(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	btEng *controlledEngine,
	gid task.GID,
) {
	t.Helper()
	if eff, err := sched.GetEffectiveOptions(ctx, gid); err != nil || eff.SequentialDownload {
		t.Fatalf("initial SequentialDownload = (%v, %v), want (false, nil)", eff.SequentialDownload, err)
	}
	if err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{SequentialDownload: algebraic.Some(true)}); err != nil {
		t.Fatalf("ChangeGlobalOption: %v", err)
	}
	if eff, err := sched.GetEffectiveOptions(ctx, gid); err != nil || !eff.SequentialDownload {
		t.Fatalf("after global enable SequentialDownload = (%v, %v), want (true, nil)", eff.SequentialDownload, err)
	}
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{SequentialDownload: algebraic.Some(false)}); err != nil {
		t.Fatalf("ChangeOption: %v", err)
	}
	if eff, err := sched.GetEffectiveOptions(ctx, gid); err != nil || eff.SequentialDownload {
		t.Fatalf("after task override SequentialDownload = (%v, %v), want (false, nil)", eff.SequentialDownload, err)
	}
	sess := btEng.sessionFor(gid)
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
		gids := seedSearchFixtureTasks(t, ctx, sched, clk)

		assertSearchOrderAndCloneIsolation(t, ctx, sched, gids)
		assertSearchQueryAndRedaction(t, ctx, sched, gids)
		assertSearchFiltersAndPagination(t, ctx, sched, gids)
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
		StaticLayers: scheduler.StaticLayers{
			YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(2)},
		},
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
) [5]task.GID {
	t.Helper()
	t1 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Ubuntu-Server.iso",
		URIs: []string{"s3://releases-bucket/ubuntu/server.iso"},
	})
	waitTaskState(t, sched, clk, t1.GID, task.StateCompleted)

	t2 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Fedora-Workstation.iso",
		URIs: []string{"https://alice:hunter2secret@dl.example.org/fedora.iso?token=tokSecret99&passkey=ptKey88"},
	})
	waitTaskState(t, sched, clk, t2.GID, task.StateActive)

	t3 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Debian-Netinst.iso",
		URIs: []string{"ftp://bob:ftpPass77@ftp.debian.example/debian.iso"},
	})
	waitTaskState(t, sched, clk, t3.GID, task.StateActive)

	t4 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Ubuntu-Desktop.iso",
		URIs: []string{"https://mirror.example.org/ubuntu-desktop.iso"},
	})

	t5 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		Name: "Arch-Linux.iso",
		URIs: []string{"https://mirror.example.org/arch.iso"},
	})
	if err := sched.Pause(ctx, t5.GID, false); err != nil {
		t.Fatalf("Pause(t5): %v", err)
	}
	return [5]task.GID{t1.GID, t2.GID, t3.GID, t4.GID, t5.GID}
}

func assertSearchOrderAndCloneIsolation(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gids [5]task.GID) {
	t.Helper()
	allRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{})
	if err != nil {
		t.Fatalf("SearchTasks(empty): %v", err)
	}
	assertSearchGIDs(t, "all", allRes, 5, gids[:])

	allRes.Items[0].Name = "mutated-locally"
	checkAgain, err := sched.GetTask(ctx, gids[0])
	if err != nil || checkAgain.Name != "Ubuntu-Server.iso" {
		t.Fatalf("SearchTasks leaked internal pointer: got %q (%v)", checkAgain.Name, err)
	}
}

func assertSearchQueryAndRedaction(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gids [5]task.GID) {
	t.Helper()
	ubuntuRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: "  UBUNTU "})
	if err != nil {
		t.Fatalf("SearchTasks(ubuntu): %v", err)
	}
	assertSearchGIDs(t, "ubuntu", ubuntuRes, 2, []task.GID{gids[0], gids[3]})

	gidRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: strings.ToUpper(gids[2].String())})
	if err != nil {
		t.Fatalf("SearchTasks(gid): %v", err)
	}
	assertSearchGIDs(t, "gid", gidRes, 1, []task.GID{gids[2]})

	hostRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: "DL.EXAMPLE.ORG"})
	if err != nil {
		t.Fatalf("SearchTasks(host): %v", err)
	}
	assertSearchGIDs(t, "host", hostRes, 1, []task.GID{gids[1]})

	for _, secretTerm := range []string{"hunter2secret", "tokSecret99", "ptKey88", "ftpPass77", "alice", "bob"} {
		secRes, secErr := sched.SearchTasks(ctx, scheduler.TaskFilter{Query: secretTerm})
		if secErr != nil || secRes.Total != 0 || len(secRes.Items) != 0 {
			t.Fatalf("SearchTasks(%q) = (%d, %v), want 0 matches", secretTerm, secRes.Total, secErr)
		}
	}
}

func assertSearchFiltersAndPagination(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gids [5]task.GID) {
	t.Helper()
	liveOnly, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		States: []task.TaskStateKind{task.StateActive, task.StateActive, task.StatePaused},
	})
	if err != nil {
		t.Fatalf("SearchTasks(live states): %v", err)
	}
	assertSearchGIDs(t, "live_states", liveOnly, 3, []task.GID{gids[1], gids[2], gids[4]})

	protoRes, err := sched.SearchTasks(ctx, scheduler.TaskFilter{
		Protocols: []task.Protocol{task.ProtocolFTP, task.ProtocolS3},
	})
	if err != nil {
		t.Fatalf("SearchTasks(protocols): %v", err)
	}
	assertSearchGIDs(t, "protocols", protoRes, 2, []task.GID{gids[0], gids[2]})

	page, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Offset: 1, Limit: 2})
	if err != nil {
		t.Fatalf("SearchTasks(page): %v", err)
	}
	assertSearchGIDs(t, "page_1_2", page, 5, []task.GID{gids[1], gids[2]})

	maxLim, err := sched.SearchTasks(ctx, scheduler.TaskFilter{Offset: 3, Limit: math.MaxInt})
	if err != nil {
		t.Fatalf("SearchTasks(maxLim): %v", err)
	}
	assertSearchGIDs(t, "max_limit", maxLim, 5, []task.GID{gids[3], gids[4]})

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

func assertSearchGIDs(t *testing.T, label string, res scheduler.SearchResult, wantTotal int, wantGIDs []task.GID) {
	t.Helper()
	if res.Total != wantTotal {
		t.Fatalf("%s: Total = %d, want %d", label, res.Total, wantTotal)
	}
	got := make([]task.GID, len(res.Items))
	for i, item := range res.Items {
		got[i] = item.GID
	}
	if !slices.Equal(got, wantGIDs) {
		t.Fatalf("%s: GIDs = %v, want %v", label, got, wantGIDs)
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
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(3)},
			},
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
	waitTaskState(t, sched, clk, tResolving.GID, task.StateResolving)

	tActive := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/active.bin"}})
	waitTaskState(t, sched, clk, tActive.GID, task.StateResolving)
	actSess := httpEng.waitSession(t, tActive.GID)
	if err := actSess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name: "active.bin", TotalLength: 1000, AcceptRanges: true,
	}); err != nil {
		t.Fatalf("OnMetadataResolved(active): %v", err)
	}
	actSess.cb.OnProgress(task.TaskProgress{
		TotalLength: 1000, CompletedLength: 400, DownloadSpeed: 5000, Connections: 4, AcceptRanges: true,
	})
	waitTaskState(t, sched, clk, tActive.GID, task.StateActive)

	tSeed := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{
		URIs: []string{"magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc"},
	})
	waitTaskState(t, sched, clk, tSeed.GID, task.StateResolving)
	seedSess := btEng.waitSession(t, tSeed.GID)
	seedRel := mustDest(t, "seed.bin", pathalg.LocalPathFlavorPOSIX)
	seedPart, _ := seedRel.WithSuffix(".part")
	writeDurableFile(t, fs, mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX), seedPart, []byte("seed-data"))
	if err := seedSess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name: "seed.bin", TotalLength: 9,
		Files: []task.TaskFile{{Index: 1, RelPath: seedRel, Length: 9, Selected: true}},
	}); err != nil {
		t.Fatalf("OnMetadataResolved(seed): %v", err)
	}
	seedSess.cb.OnCompleted()
	waitTaskState(t, sched, clk, tSeed.GID, task.StateSeeding)
	seedSess.cb.OnProgress(task.TaskProgress{
		TotalLength: 9, CompletedLength: 9, UploadSpeed: 2200, Connections: 3,
	})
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
	waitTaskState(t, sched, clk, tErr.GID, task.StateResolving)
	httpEng.waitSession(t, tErr.GID).cb.OnError(22, errors.New("http 404"))
	waitTaskState(t, sched, clk, tErr.GID, task.StateError)

	tDone := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/done.bin"}})
	waitTaskState(t, sched, clk, tDone.GID, task.StateResolving)
	doneSess := httpEng.waitSession(t, tDone.GID)
	doneRel := mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX)
	donePart, _ := doneRel.WithSuffix(".part")
	writeDurableFile(t, fs, mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX), donePart, []byte("done"))
	if err := doneSess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name: "done.bin", TotalLength: 4,
		Files: []task.TaskFile{{Index: 1, RelPath: doneRel, Length: 4, Selected: true}},
	}); err != nil {
		t.Fatalf("OnMetadataResolved(done): %v", err)
	}
	doneSess.cb.OnCompleted()
	waitTaskState(t, sched, clk, tDone.GID, task.StateCompleted)

	tRem := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/rem.bin"}})
	waitTaskState(t, sched, clk, tRem.GID, task.StateResolving)
	if err := sched.Remove(ctx, tRem.GID, true); err != nil {
		t.Fatalf("Remove(tRem): %v", err)
	}
	waitTaskState(t, sched, clk, tRem.GID, task.StateRemoved)

	tRes2 := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/res2.bin"}})
	waitTaskState(t, sched, clk, tRes2.GID, task.StateResolving)
	_ = mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/pend.bin"}})
	tPaused := mustAddTask(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://sc.test/paused.bin"}})
	if err := sched.Pause(ctx, tPaused.GID, false); err != nil {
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
	if _, err := sched.PurgeDownloadResult(ctx); err != nil {
		t.Fatalf("PurgeDownloadResult: %v", err)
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
