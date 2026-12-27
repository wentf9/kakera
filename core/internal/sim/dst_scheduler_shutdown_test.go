package sim_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/sim"
)

const dstSuiteScheduler = "TestDST_SchedulerQueueAndGracefulShutdown"

type schedSeedSpec struct {
	seed         uint64
	flavor       pathalg.LocalPathFlavor
	dupPolicy    engine.DuplicatePolicy
	initMaxConc  int
	nextMaxConc  int
	numTasks     int
	taskSize     int64
	closeMidRun  bool
	contentSeeds []uint64
}

func TestDST_SchedulerQueueAndGracefulShutdown(t *testing.T) {
	runDSTSuite(t, dstSuiteScheduler, runDSTSchedulerShutdownSeed)
}

func buildSchedSeedSpec(seed uint64) schedSeedSpec {
	rng := sim.NewSeededRand(seed ^ dstSaltScheduler)
	policies := []engine.DuplicatePolicy{
		engine.DuplicateReject,
		engine.DuplicateSkip,
		engine.DuplicateAllow,
	}
	initMax := 1 + rng.IntN(3)
	nextMax := 1 + rng.IntN(4)
	numTasks := 5 + rng.IntN(5)
	cSeeds := make([]uint64, numTasks)
	for i := range numTasks {
		cSeeds[i] = rng.Uint64() | 1
	}

	return schedSeedSpec{
		seed:         seed,
		flavor:       dstPickFlavor(rng),
		dupPolicy:    policies[seed%uint64(len(policies))],
		initMaxConc:  initMax,
		nextMaxConc:  nextMax,
		numTasks:     numTasks,
		taskSize:     (16 << 10) + rng.Int64N(32<<10),
		closeMidRun:  rng.Chance(0.45),
		contentSeeds: cSeeds,
	}
}

func runDSTSchedulerShutdownSeed(t *testing.T, seed uint64) [32]byte {
	t.Helper()
	ctx := context.Background()
	spec := buildSchedSeedSpec(seed)
	tr := newDSTTranscript(dstSuiteScheduler, seed)
	tr.recordString("flavor", spec.flavor.String())
	tr.recordString("dupPolicy", spec.dupPolicy.String())
	tr.recordInt64("initMaxConc", int64(spec.initMaxConc))
	tr.recordInt64("nextMaxConc", int64(spec.nextMaxConc))
	tr.recordInt64("numTasks", int64(spec.numTasks))
	tr.recordBool("closeMidRun", spec.closeMidRun)

	clk := sim.NewSynctestClock(dstBaseTime(seed))
	rng := sim.NewSeededRand(seed ^ dstSaltScheduler ^ 0x9966)
	sfs := sim.NewSimScopedFSWithClock(spec.flavor, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir, targetDir := dstDirsForFlavor(t, spec.flavor)
	ensureSchedDirs(t, seed, sfs, tempDir, targetDir)

	fetcher, uris, outs := buildSchedFetcher(spec, clk, rng.Derive(1))
	budget := sim.NewSimBufferBudget(512 << 10)
	sinkFactory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
		Budget:          budget,
		Clock:           clk,
		Rand:            rng.Derive(2),
		WriteLatency:    2 * time.Millisecond,
		OutOfOrderFlush: true,
	})
	eng := buildSchedEngine(t, spec, repo, sfs, clk, rng.Derive(3), targetDir, tempDir, fetcher, sinkFactory)
	defer func() { _ = eng.Close(ctx) }()

	sub, err := eng.Events().SubscribeWithBuffer(ctx, 1024)
	if err != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteScheduler, seed, "Events.Subscribe: %v", err)
	}

	gids := addSchedTasksAndVerifyDup(t, seed, ctx, eng, spec, uris, outs, tr)
	assertSchedActiveSlotsBounded(t, seed, ctx, eng, spec.initMaxConc)
	verifySchedQueueReorderingAndPagination(t, seed, ctx, eng, tr)

	removedIdx := runSchedConcurrentMutations(t, seed, ctx, eng, clk, gids, spec)
	maxAllowedCap := max(spec.initMaxConc, spec.nextMaxConc)
	assertSchedActiveSlotsBounded(t, seed, ctx, eng, maxAllowedCap)

	if spec.closeMidRun {
		if closeErr := eng.Close(ctx); closeErr != nil {
			dstFailf(t, dstSuiteScheduler, seed, "mid-flight Engine.Close: %v", closeErr)
		}
		verifySchedEventStreamClosed(t, seed, ctx, sub, maxAllowedCap)
		dstAssertCleanResources(t, dstSuiteScheduler, seed, sfs, fetcher, sinkFactory, budget)
		dstAssertClosedFailClosed(t, dstSuiteScheduler, seed, ctx, eng)
		tr.recordBool("midCloseOK", true)
		tr.recordInt64("handles", int64(sfs.OpenHandleCount()))
		return tr.sum()
	}

	verifySchedCompletionAndStoppedPagination(t, seed, ctx, eng, clk, sfs, targetDir, gids, outs, removedIdx, spec, maxAllowedCap, tr)

	if closeErr := eng.Close(ctx); closeErr != nil {
		dstFailf(t, dstSuiteScheduler, seed, "Engine.Close: %v", closeErr)
	}
	verifySchedEventStreamClosed(t, seed, ctx, sub, maxAllowedCap)
	dstAssertCleanResources(t, dstSuiteScheduler, seed, sfs, fetcher, sinkFactory, budget)
	dstAssertClosedFailClosed(t, dstSuiteScheduler, seed, ctx, eng)

	tr.recordInt64("handles", int64(sfs.OpenHandleCount()))
	tr.recordInt64("streams", int64(fetcher.OpenStreamCount()))
	return tr.sum()
}

func ensureSchedDirs(t *testing.T, seed uint64, sfs *sim.SimScopedFS, tempDir, targetDir pathalg.LocalDir) {
	t.Helper()
	if err := sfs.EnsureRoot(tempDir, 0o755); err != nil {
		dstFailf(t, dstSuiteScheduler, seed, "EnsureRoot(temp): %v", err)
	}
	if err := sfs.EnsureRoot(targetDir, 0o755); err != nil {
		dstFailf(t, dstSuiteScheduler, seed, "EnsureRoot(target): %v", err)
	}
}

func buildSchedFetcher(spec schedSeedSpec, clk *sim.SynctestClock, rng *sim.SeededRand) (*sim.SimRangeFetcher, []string, []string) {
	fetcher := sim.NewSimRangeFetcher(clk, rng)
	uris := make([]string, spec.numTasks)
	outs := make([]string, spec.numTasks)
	for i := range spec.numTasks {
		uris[i] = fmt.Sprintf("https://sched.dst.test/q-%d-%d.bin", spec.seed, i)
		outs[i] = fmt.Sprintf("q-%d-%d.bin", spec.seed, i)
		fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uris[i]},
			TotalLength:  spec.taskSize,
			ContentSeed:  spec.contentSeeds[i],
			AcceptRanges: true,
			ETag:         fmt.Sprintf(`"q-%d-%d"`, spec.seed, i),
		})
	}
	fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op == sim.FetchOpProbe {
			return sim.SimFetchFault{Latency: 3 * time.Millisecond}
		}
		return sim.SimFetchFault{
			Latency:        3 * time.Millisecond,
			BytesPerSecond: 256 << 10,
			ReadChunkSize:  4 << 10,
		}
	})
	return fetcher, uris, outs
}

func buildSchedEngine(
	t *testing.T,
	spec schedSeedSpec,
	repo *sim.SimTaskRepo,
	sfs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	rng *sim.SeededRand,
	targetDir, tempDir pathalg.LocalDir,
	fetcher *sim.SimRangeFetcher,
	sinkFactory *sim.SimDiskSinkFactory,
) *engine.Engine {
	t.Helper()
	hooks, err := sim.NewSimHookDispatcher(clk)
	if err != nil {
		dstFailf(t, dstSuiteScheduler, spec.seed, "NewSimHookDispatcher: %v", err)
	}
	eng, err := engine.New(engine.Config{
		Repo:                  repo,
		FS:                    sfs,
		Clock:                 clk,
		Entropy:               rng,
		DefaultTargetDir:      targetDir,
		DefaultTempDir:        algebraic.Some(tempDir),
		RangeFetcher:          fetcher,
		DiskSinkFactory:       sinkFactory,
		Hooks:                 hooks,
		DuplicatePolicy:       spec.dupPolicy,
		ProgressFlushInterval: 100 * time.Millisecond,
		StaticLayers: engine.StaticLayers{
			YAML: option.GlobalOptionLayer{
				MaxConcurrentDownloads: algebraic.Some(spec.initMaxConc),
			},
		},
		RangeStealConfig: engine.RangeStealConfig{
			ReadBufferSize:   4 << 10,
			ProgressInterval: 30 * time.Millisecond,
			WatchdogInterval: 500 * time.Millisecond,
		},
	})
	if err != nil {
		_ = hooks.Close()
		dstFailf(t, dstSuiteScheduler, spec.seed, "engine.New: %v", err)
	}
	return eng
}

func addSchedTasksAndVerifyDup(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	spec schedSeedSpec,
	uris, outs []string,
	tr *dstTranscript,
) []task.GID {
	t.Helper()
	gids := make([]task.GID, spec.numTasks)
	for i := range spec.numTasks {
		tk, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{uris[i]},
			Options: option.TaskOptionLayer{
				Out:                    algebraic.Some(outs[i]),
				Split:                  algebraic.Some(4),
				MaxConnectionPerServer: algebraic.Some(4),
				MinSplitSize:           algebraic.Some(dstMustByteSize(t, 1<<20)),
			},
		})
		if err != nil {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteScheduler, seed, "AddURI(%d): %v", i, err)
		}
		gids[i] = tk.GID
	}

	dupReq := engine.AddURIRequest{
		URIs: []string{uris[0]},
		Options: option.TaskOptionLayer{
			Out: algebraic.Some(outs[0]),
		},
	}
	if spec.dupPolicy == engine.DuplicateAllow {
		dupReq.Options.Out = algebraic.Some(fmt.Sprintf("q-%d-dup-allow.bin", seed))
	}
	dupTask, dupErr := eng.Tasks().AddURI(ctx, dupReq)
	switch spec.dupPolicy {
	case engine.DuplicateReject:
		if !errors.Is(dupErr, engine.ErrDuplicateTask) {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteScheduler, seed, "DuplicateReject: got (%v, %v), want ErrDuplicateTask", dupTask, dupErr)
		}
		tr.recordString("dupResult", "rejected")
	case engine.DuplicateSkip:
		if dupErr != nil || dupTask == nil || !dupTask.GID.Equal(gids[0]) {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteScheduler, seed, "DuplicateSkip: got (%v, %v), want existing GID %s", dupTask, dupErr, gids[0])
		}
		tr.recordString("dupResult", "skipped")
	case engine.DuplicateAllow:
		if dupErr != nil || dupTask == nil || dupTask.GID.Equal(gids[0]) {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteScheduler, seed, "DuplicateAllow: got (%v, %v), want distinct new GID", dupTask, dupErr)
		}
		tr.recordString("dupResult", "allowed")
	}
	return gids
}

func verifySchedQueueReorderingAndPagination(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	tr *dstTranscript,
) {
	t.Helper()
	waiting, err := eng.Queue().TellWaiting(ctx, 0, 100)
	if err != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteScheduler, seed, "TellWaiting: %v", err)
	}
	if len(waiting) < 2 {
		tr.recordInt64("waitingReorderLen", int64(len(waiting)))
		return
	}

	targetGID := waiting[len(waiting)-1].GID
	if pos, pErr := eng.Queue().ChangePosition(ctx, targetGID, 0, engine.PositionSet); pErr == nil && pos != 0 {
		dstFailf(t, dstSuiteScheduler, seed, "ChangePosition(SET, 0) = %d, want 0", pos)
	}
	if _, pErr := eng.Queue().ChangePosition(ctx, targetGID, 1, engine.PositionCur); pErr != nil && !isExpectedBPCtrlRaceErr(pErr) {
		dstFailf(t, dstSuiteScheduler, seed, "ChangePosition(CUR, 1): %v", pErr)
	}
	if _, pErr := eng.Queue().ChangePosition(ctx, targetGID, 0, engine.PositionEnd); pErr != nil && !isExpectedBPCtrlRaceErr(pErr) {
		dstFailf(t, dstSuiteScheduler, seed, "ChangePosition(END, 0): %v", pErr)
	}

	full, err := eng.Queue().TellWaiting(ctx, 0, 100)
	if err != nil {
		dstFailf(t, dstSuiteScheduler, seed, "TellWaiting(full): %v", err)
	}
	if len(full) >= 2 {
		neg, nErr := eng.Queue().TellWaiting(ctx, -1, 2)
		if nErr != nil {
			dstFailf(t, dstSuiteScheduler, seed, "TellWaiting(-1, 2): %v", nErr)
		}
		if len(neg) != 2 || !neg[0].GID.Equal(full[len(full)-1].GID) || !neg[1].GID.Equal(full[len(full)-2].GID) {
			dstFailf(t, dstSuiteScheduler, seed, "TellWaiting(-1, 2) order mismatch: got [%s,%s], want [%s,%s]",
				neg[0].GID, neg[1].GID, full[len(full)-1].GID, full[len(full)-2].GID)
		}
	}
	tr.recordBool("waitingNegPageOK", true)
}

func runSchedConcurrentMutations(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	gids []task.GID,
	spec schedSeedSpec,
) int {
	t.Helper()
	removedIdx := len(gids) - 1
	maxCap := max(spec.initMaxConc, spec.nextMaxConc)

	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(c context.Context) error {
			return runSchedPauseWorker(c, eng, clk, gids[0], seed%2 != 0)
		}); gErr != nil {
			return gErr
		}
		if gErr := n.Go(func(c context.Context) error {
			return runSchedGlobalOptWorker(t, c, eng, clk, spec.nextMaxConc)
		}); gErr != nil {
			return gErr
		}
		if gErr := n.Go(func(c context.Context) error {
			return runSchedRemoveWorker(c, eng, clk, gids[removedIdx], seed%3 == 0)
		}); gErr != nil {
			return gErr
		}
		return n.Go(func(c context.Context) error {
			return runSchedSlotPollerWorker(c, eng, clk, maxCap)
		})
	})
	if err != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteScheduler, seed, "concurrent scheduler mutations failed: %v", err)
	}
	return removedIdx
}

func runSchedPauseWorker(ctx context.Context, eng *engine.Engine, clk *sim.SynctestClock, gid task.GID, force bool) error {
	_ = clk.Sleep(ctx, 5*time.Millisecond)
	var pErr error
	if force {
		pErr = eng.Tasks().ForcePause(ctx, gid)
	} else {
		pErr = eng.Tasks().Pause(ctx, gid)
	}
	if pErr != nil && !isExpectedBPCtrlRaceErr(pErr) {
		return fmt.Errorf("Pause(0): %w", pErr)
	}
	_ = clk.Sleep(ctx, 5*time.Millisecond)
	if pErr == nil {
		if uErr := eng.Tasks().Unpause(ctx, gid); uErr != nil && !isExpectedBPCtrlRaceErr(uErr) {
			return fmt.Errorf("Unpause(0): %w", uErr)
		}
	}
	return nil
}

func runSchedGlobalOptWorker(t *testing.T, ctx context.Context, eng *engine.Engine, clk *sim.SynctestClock, nextMax int) error {
	t.Helper()
	_ = clk.Sleep(ctx, 8*time.Millisecond)
	if gOptErr := eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxConcurrentDownloads:  algebraic.Some(nextMax),
		MaxOverallDownloadLimit: algebraic.Some(dstMustRate(t, 1<<20)),
	}); gOptErr != nil {
		return fmt.Errorf("ChangeGlobalOption: %w", gOptErr)
	}
	_ = clk.Sleep(ctx, 10*time.Millisecond)
	return eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxOverallDownloadLimit: algebraic.Some(dstMustRate(t, 0)),
	})
}

func runSchedRemoveWorker(ctx context.Context, eng *engine.Engine, clk *sim.SynctestClock, gid task.GID, force bool) error {
	_ = clk.Sleep(ctx, 6*time.Millisecond)
	var rErr error
	if force {
		rErr = eng.Tasks().ForceRemove(ctx, gid)
	} else {
		rErr = eng.Tasks().Remove(ctx, gid)
	}
	if rErr != nil && !isExpectedBPCtrlRaceErr(rErr) {
		return fmt.Errorf("Remove(last): %w", rErr)
	}
	return nil
}

func runSchedSlotPollerWorker(ctx context.Context, eng *engine.Engine, clk *sim.SynctestClock, maxCap int) error {
	for range 6 {
		active, aErr := eng.Queue().TellActive(ctx)
		if aErr != nil {
			return aErr
		}
		if slots := countActiveDownloadSlots(active); slots > maxCap {
			return fmt.Errorf("active download slots %d exceeded max cap %d", slots, maxCap)
		}
		if _, sErr := eng.Stats().GlobalStat(ctx); sErr != nil {
			return sErr
		}
		_ = clk.Sleep(ctx, 5*time.Millisecond)
	}
	return nil
}

func verifySchedCompletionAndStoppedPagination(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	sfs *sim.SimScopedFS,
	targetDir pathalg.LocalDir,
	gids []task.GID,
	outs []string,
	removedIdx int,
	spec schedSeedSpec,
	maxCap int,
	tr *dstTranscript,
) {
	t.Helper()
	completedCount := verifySchedPrimaryTasks(t, seed, ctx, eng, clk, sfs, targetDir, gids, outs, removedIdx, spec, maxCap, tr)
	if spec.dupPolicy == engine.DuplicateAllow {
		verifySchedDupAllowTask(t, seed, ctx, eng, clk, sfs, targetDir, spec, tr)
	}
	verifySchedStoppedNegPagination(t, seed, ctx, eng)
	tr.recordInt64("completedCount", int64(completedCount))
	tr.recordBool("stoppedNegPageOK", true)
}

func verifySchedPrimaryTasks(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	sfs *sim.SimScopedFS,
	targetDir pathalg.LocalDir,
	gids []task.GID,
	outs []string,
	removedIdx int,
	spec schedSeedSpec,
	maxCap int,
	tr *dstTranscript,
) int {
	t.Helper()
	completedCount := 0
	for i, gid := range gids {
		finalTask := dstWaitTerminal(t, dstSuiteScheduler, seed, ctx, eng, clk, gid)
		assertSchedActiveSlotsBounded(t, seed, ctx, eng, maxCap)
		if i == removedIdx {
			if finalTask.State != task.StateRemoved && finalTask.State != task.StateCompleted {
				_ = eng.Close(ctx)
				dstFailf(t, dstSuiteScheduler, seed, "removed task state = %s", finalTask.State)
			}
			continue
		}
		if finalTask.State != task.StateCompleted {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteScheduler, seed, "task %d state = %s (err=%q), want completed", i, finalTask.State, finalTask.ErrorMessage)
		}
		completedCount++
		dest := mustDest(t, outs[i], spec.flavor)
		gotHash, hErr := sfs.SHA256FileDurable(targetDir, dest)
		if hErr != nil || gotHash != sim.DeterministicSHA256(spec.contentSeeds[i], spec.taskSize) {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteScheduler, seed, "task %d SHA-256 mismatch (err=%v)", i, hErr)
		}
		tr.recordBytes(fmt.Sprintf("sha.%d", i), gotHash[:])
	}
	return completedCount
}

func verifySchedDupAllowTask(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	sfs *sim.SimScopedFS,
	targetDir pathalg.LocalDir,
	spec schedSeedSpec,
	tr *dstTranscript,
) {
	t.Helper()
	dupDest := mustDest(t, fmt.Sprintf("q-%d-dup-allow.bin", seed), spec.flavor)
	for range 2000 {
		active, aErr := eng.Queue().TellActive(ctx)
		waiting, wErr := eng.Queue().TellWaiting(ctx, 0, 10)
		if aErr == nil && wErr == nil && len(active) == 0 && len(waiting) == 0 {
			break
		}
		_ = clk.Sleep(ctx, 25*time.Millisecond)
	}
	gotHash, hErr := sfs.SHA256FileDurable(targetDir, dupDest)
	if hErr != nil || gotHash != sim.DeterministicSHA256(spec.contentSeeds[0], spec.taskSize) {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteScheduler, seed, "DuplicateAllow file %s mismatch: err=%v", dupDest, hErr)
	}
	tr.recordBytes("dupAllow.sha", gotHash[:])
}

func verifySchedStoppedNegPagination(t *testing.T, seed uint64, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	stopped, err := eng.Queue().TellStopped(ctx, 0, 100)
	if err != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteScheduler, seed, "TellStopped(full): %v", err)
	}
	if len(stopped) < 3 {
		return
	}
	neg, nErr := eng.Queue().TellStopped(ctx, -1, 3)
	if nErr != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteScheduler, seed, "TellStopped(-1, 3): %v", nErr)
	}
	expected := []task.GID{
		stopped[len(stopped)-1].GID,
		stopped[len(stopped)-2].GID,
		stopped[len(stopped)-3].GID,
	}
	got := []task.GID{neg[0].GID, neg[1].GID, neg[2].GID}
	if !slices.Equal(got, expected) {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteScheduler, seed, "TellStopped(-1, 3) = %v, want %v", got, expected)
	}
}

func assertSchedActiveSlotsBounded(t *testing.T, seed uint64, ctx context.Context, eng *engine.Engine, maxCap int) {
	t.Helper()
	active, err := eng.Queue().TellActive(ctx)
	if err != nil {
		dstFailf(t, dstSuiteScheduler, seed, "TellActive: %v", err)
	}
	if slots := countActiveDownloadSlots(active); slots > maxCap {
		dstFailf(t, dstSuiteScheduler, seed, "active download slots %d > max-concurrent-downloads %d", slots, maxCap)
	}
}

func countActiveDownloadSlots(tasks []*task.Task) int {
	n := 0
	for _, tk := range tasks {
		if isDownloadSlotState(tk.State) {
			n++
		}
	}
	return n
}

func isDownloadSlotState(st task.TaskStateKind) bool {
	switch st {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing:
		return true
	default:
		return false
	}
}

func verifySchedEventStreamClosed(t *testing.T, seed uint64, ctx context.Context, sub *events.SystemSubscription, maxCap int) {
	t.Helper()
	stateByGID := make(map[task.GID]task.TaskStateKind)
	activeSlots := 0
	for ev, iterErr := range sub.All(ctx) {
		if iterErr != nil {
			dstFailf(t, dstSuiteScheduler, seed, "SystemSubscription.All error after Close: %v", iterErr)
		}
		sc, ok := ev.(*events.TaskStateChanged)
		if !ok {
			continue
		}
		prev := stateByGID[sc.GID()]
		wasSlot := isDownloadSlotState(prev)
		nowSlot := isDownloadSlotState(sc.To())
		if !wasSlot && nowSlot {
			activeSlots++
		} else if wasSlot && !nowSlot && activeSlots > 0 {
			activeSlots--
		}
		stateByGID[sc.GID()] = sc.To()
		if activeSlots > maxCap {
			dstFailf(t, dstSuiteScheduler, seed, "event stream observed %d concurrent download slots > cap %d", activeSlots, maxCap)
		}
	}
}
