package sim_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/sim"
)

const dstSuiteBackpressure = "TestDST_DiskBackpressureMemoryCeiling"

type bpSeedSpec struct {
	seed             uint64
	flavor           pathalg.LocalPathFlavor
	numTasks         int
	taskSize         int64
	conns            int
	budgetLimit      int64
	diskBps          int64
	diskLatency      time.Duration
	netBps           int64
	closeMidPressure bool
	forceControl     bool
	contentSeeds     []uint64
}

func TestDST_DiskBackpressureMemoryCeiling(t *testing.T) {
	runDSTSuite(t, dstSuiteBackpressure, runDSTBackpressureSeed)
}

func buildBPSeedSpec(seed uint64) bpSeedSpec {
	rng := sim.NewSeededRand(seed ^ dstSaltBackpressure)
	budgets := []int64{32 << 10, 48 << 10, 64 << 10, 96 << 10, 128 << 10}
	conns := []int{8, 16, 24, 32, 48, 64}
	diskRates := []int64{128 << 10, 256 << 10, 384 << 10, 512 << 10}
	numTasks := 1 + rng.IntN(4)
	cSeeds := make([]uint64, numTasks)
	for i := range numTasks {
		cSeeds[i] = rng.Uint64() | 1
	}
	diskBps := diskRates[rng.IntN(len(diskRates))]
	netFactor := int64(10 + rng.IntN(41))

	return bpSeedSpec{
		seed:             seed,
		flavor:           dstPickFlavor(rng),
		numTasks:         numTasks,
		taskSize:         (128 << 10) + rng.Int64N(128<<10),
		conns:            conns[rng.IntN(len(conns))],
		budgetLimit:      budgets[rng.IntN(len(budgets))],
		diskBps:          diskBps,
		diskLatency:      time.Duration(5+rng.IntN(16)) * time.Millisecond,
		netBps:           diskBps * netFactor,
		closeMidPressure: rng.Chance(0.40),
		forceControl:     rng.Bool(),
		contentSeeds:     cSeeds,
	}
}

func runDSTBackpressureSeed(t *testing.T, seed uint64) [32]byte {
	t.Helper()
	ctx := context.Background()
	spec := buildBPSeedSpec(seed)
	tr := newDSTTranscript(dstSuiteBackpressure, seed)
	tr.recordString("flavor", spec.flavor.String())
	tr.recordInt64("tasks", int64(spec.numTasks))
	tr.recordInt64("size", spec.taskSize)
	tr.recordInt64("budget", spec.budgetLimit)
	tr.recordBool("closeMid", spec.closeMidPressure)

	clk := sim.NewSynctestClock(dstBaseTime(seed))
	rng := sim.NewSeededRand(seed ^ dstSaltBackpressure ^ 0x33cc)
	sfs := sim.NewSimScopedFSWithClock(spec.flavor, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir, targetDir := dstDirsForFlavor(t, spec.flavor)
	ensureBPDirs(t, seed, sfs, tempDir, targetDir)

	fetcher, uris, outs := buildBPFetcher(spec, clk, rng.Derive(1))
	budget := sim.NewSimBufferBudget(spec.budgetLimit)
	sinkFactory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
		Budget:          budget,
		Clock:           clk,
		Rand:            rng.Derive(2),
		WriteLatency:    spec.diskLatency,
		BytesPerSecond:  spec.diskBps,
		OutOfOrderFlush: true,
	})

	eng := buildBPEngine(t, spec, repo, sfs, clk, rng.Derive(3), targetDir, tempDir, fetcher, sinkFactory)
	defer func() { _ = eng.Close(ctx) }()
	gids := addBPTasks(t, ctx, eng, spec, uris, outs)

	_ = clk.Sleep(ctx, 15*time.Millisecond)
	assertBPBudgetCeiling(t, seed, budget)

	removedLast, ctrlErr := runBPControlOps(t, seed, ctx, eng, clk, budget, gids, spec)
	if ctrlErr != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteBackpressure, seed, "backpressure control ops failed: %v", ctrlErr)
	}

	if spec.closeMidPressure {
		closeBPMidPressure(t, seed, ctx, eng, clk, sfs, fetcher, sinkFactory, budget, tr)
		return tr.sum()
	}

	verifyBPCompletedTasks(t, ctx, eng, clk, sfs, targetDir, budget, gids, outs, removedLast, spec, tr)
	if err := eng.Close(ctx); err != nil {
		dstFailf(t, dstSuiteBackpressure, seed, "Engine.Close: %v", err)
	}
	assertBPBudgetCeiling(t, seed, budget)
	dstAssertCleanResources(t, dstSuiteBackpressure, seed, sfs, fetcher, sinkFactory, budget)
	tr.recordBool("budgetOK", budget.PeakBufferedBytes() <= budget.Limit())
	tr.recordInt64("curBuf", budget.CurrentBufferedBytes())
	return tr.sum()
}

func ensureBPDirs(t *testing.T, seed uint64, sfs *sim.SimScopedFS, tempDir, targetDir pathalg.LocalDir) {
	t.Helper()
	if err := sfs.EnsureRoot(tempDir, 0o755); err != nil {
		dstFailf(t, dstSuiteBackpressure, seed, "EnsureRoot(temp): %v", err)
	}
	if err := sfs.EnsureRoot(targetDir, 0o755); err != nil {
		dstFailf(t, dstSuiteBackpressure, seed, "EnsureRoot(target): %v", err)
	}
}

func buildBPFetcher(spec bpSeedSpec, clk *sim.SynctestClock, rng *sim.SeededRand) (*sim.SimRangeFetcher, []string, []string) {
	fetcher := sim.NewSimRangeFetcher(clk, rng)
	uris := make([]string, spec.numTasks)
	outs := make([]string, spec.numTasks)
	for i := range spec.numTasks {
		uris[i] = fmt.Sprintf("https://fast.dst.test/bp-%d-%d.bin", spec.seed, i)
		outs[i] = fmt.Sprintf("bp-%d-%d.bin", spec.seed, i)
		fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uris[i]},
			TotalLength:  spec.taskSize,
			ContentSeed:  spec.contentSeeds[i],
			AcceptRanges: true,
			ETag:         fmt.Sprintf(`"bp-%d-%d"`, spec.seed, i),
		})
	}
	fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op == sim.FetchOpProbe {
			return sim.SimFetchFault{Latency: time.Millisecond}
		}
		return sim.SimFetchFault{
			Latency:        time.Millisecond,
			BytesPerSecond: spec.netBps,
			ReadChunkSize:  8 << 10,
		}
	})
	return fetcher, uris, outs
}

func buildBPEngine(
	t *testing.T,
	spec bpSeedSpec,
	repo *sim.SimTaskRepo,
	sfs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	rng *sim.SeededRand,
	targetDir, tempDir pathalg.LocalDir,
	fetcher *sim.SimRangeFetcher,
	sinkFactory *sim.SimDiskSinkFactory,
) *engine.Engine {
	t.Helper()
	eng, err := engine.New(engine.Config{
		Repo:                  repo,
		FS:                    sfs,
		Clock:                 clk,
		Entropy:               rng,
		DefaultTargetDir:      targetDir,
		DefaultTempDir:        algebraic.Some(tempDir),
		RangeFetcher:          fetcher,
		DiskSinkFactory:       sinkFactory,
		ProgressFlushInterval: 100 * time.Millisecond,
		StaticLayers: engine.StaticLayers{
			YAML: option.GlobalOptionLayer{
				MaxConcurrentDownloads: algebraic.Some(max(spec.numTasks, 4)),
			},
		},
		RangeStealConfig: engine.RangeStealConfig{
			ReadBufferSize:    8 << 10,
			ProgressInterval:  30 * time.Millisecond,
			WatchdogInterval:  500 * time.Millisecond,
			StallTimeout:      30 * time.Second,
			MaxConnectionsCap: 64,
		},
	})
	if err != nil {
		dstFailf(t, dstSuiteBackpressure, spec.seed, "engine.New: %v", err)
	}
	return eng
}

func addBPTasks(t *testing.T, ctx context.Context, eng *engine.Engine, spec bpSeedSpec, uris, outs []string) []task.GID {
	t.Helper()
	gids := make([]task.GID, spec.numTasks)
	for i := range spec.numTasks {
		tk, addErr := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{uris[i]},
			Options: option.TaskOptionLayer{
				Out:                    algebraic.Some(outs[i]),
				Split:                  algebraic.Some(spec.conns),
				MaxConnectionPerServer: algebraic.Some(spec.conns),
				MinSplitSize:           algebraic.Some(dstMustByteSize(t, 1<<20)),
			},
		})
		if addErr != nil {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteBackpressure, spec.seed, "AddURI(%d): %v", i, addErr)
		}
		gids[i] = tk.GID
	}
	return gids
}

func closeBPMidPressure(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	sfs *sim.SimScopedFS,
	fetcher *sim.SimRangeFetcher,
	sinkFactory *sim.SimDiskSinkFactory,
	budget *sim.SimBufferBudget,
	tr *dstTranscript,
) {
	t.Helper()
	closeStart := clk.Now()
	closeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if closeErr := eng.Close(closeCtx); closeErr != nil {
		dstFailf(t, dstSuiteBackpressure, seed, "mid-backpressure Engine.Close failed: %v", closeErr)
	}
	if elapsed := clk.Since(closeStart); elapsed > 10*time.Second {
		dstFailf(t, dstSuiteBackpressure, seed, "mid-backpressure Engine.Close took too long (%v)", elapsed)
	}
	assertBPBudgetCeiling(t, seed, budget)
	dstAssertCleanResources(t, dstSuiteBackpressure, seed, sfs, fetcher, sinkFactory, budget)
	dstAssertClosedFailClosed(t, dstSuiteBackpressure, seed, ctx, eng)
	tr.recordBool("budgetOK", budget.PeakBufferedBytes() <= budget.Limit())
	tr.recordInt64("curBuf", budget.CurrentBufferedBytes())
}

func verifyBPCompletedTasks(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	sfs *sim.SimScopedFS,
	targetDir pathalg.LocalDir,
	budget *sim.SimBufferBudget,
	gids []task.GID,
	outs []string,
	removedLast bool,
	spec bpSeedSpec,
	tr *dstTranscript,
) {
	t.Helper()
	for i, gid := range gids {
		finalTask := dstWaitTerminal(t, dstSuiteBackpressure, spec.seed, ctx, eng, clk, gid)
		assertBPBudgetCeiling(t, spec.seed, budget)
		if removedLast && i == len(gids)-1 {
			if finalTask.State != task.StateRemoved && finalTask.State != task.StateCompleted {
				_ = eng.Close(ctx)
				dstFailf(t, dstSuiteBackpressure, spec.seed, "removed task state = %s, want removed|completed", finalTask.State)
			}
			continue
		}
		if finalTask.State != task.StateCompleted {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteBackpressure, spec.seed, "task %d state = %s (err=%q), want completed", i, finalTask.State, finalTask.ErrorMessage)
		}
		dest := mustDest(t, outs[i], spec.flavor)
		gotHash, hErr := sfs.SHA256FileDurable(targetDir, dest)
		if hErr != nil || gotHash != sim.DeterministicSHA256(spec.contentSeeds[i], spec.taskSize) {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteBackpressure, spec.seed, "task %d SHA-256 mismatch: err=%v", i, hErr)
		}
		tr.recordBytes(fmt.Sprintf("sha.%d", i), gotHash[:])
	}
}

func runBPControlOps(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk *sim.SynctestClock,
	budget *sim.SimBufferBudget,
	gids []task.GID,
	spec bpSeedSpec,
) (bool, error) {
	t.Helper()
	removedLast := len(gids) >= 2 && !spec.closeMidPressure
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(c context.Context) error {
			return runBPPauseResumeCtrl(c, eng, clk, gids[0], spec.forceControl)
		}); gErr != nil {
			return gErr
		}
		if gErr := n.Go(func(c context.Context) error {
			return runBPRateUpdateCtrl(t, c, eng, clk, gids[0], spec.diskBps)
		}); gErr != nil {
			return gErr
		}
		if removedLast {
			lastGID := gids[len(gids)-1]
			if gErr := n.Go(func(c context.Context) error {
				return runBPRemoveCtrl(c, eng, clk, lastGID, spec.forceControl)
			}); gErr != nil {
				return gErr
			}
		}
		assertBPBudgetCeiling(t, seed, budget)
		return nil
	})
	return removedLast, err
}

func runBPPauseResumeCtrl(ctx context.Context, eng *engine.Engine, clk *sim.SynctestClock, gid task.GID, force bool) error {
	const maxCtrlLatency = 5 * time.Second
	start := clk.Now()
	var pErr error
	if force {
		pErr = eng.Tasks().ForcePause(ctx, gid)
	} else {
		pErr = eng.Tasks().Pause(ctx, gid)
	}
	if pErr != nil && !isExpectedBPCtrlRaceErr(pErr) {
		return fmt.Errorf("Pause(0): %w", pErr)
	}
	if clk.Since(start) > maxCtrlLatency {
		return fmt.Errorf("Pause(0) deadlocked/slow under backpressure: %v", clk.Since(start))
	}
	if pErr == nil {
		_ = clk.Sleep(ctx, 5*time.Millisecond)
		if uErr := eng.Tasks().Unpause(ctx, gid); uErr != nil && !isExpectedBPCtrlRaceErr(uErr) {
			return fmt.Errorf("Unpause(0): %w", uErr)
		}
	}
	return nil
}

func runBPRateUpdateCtrl(t *testing.T, ctx context.Context, eng *engine.Engine, clk *sim.SynctestClock, gid task.GID, diskBps int64) error {
	t.Helper()
	const maxCtrlLatency = 5 * time.Second
	start := clk.Now()
	if oErr := eng.Options().ChangeTaskOption(ctx, gid, option.TaskOptionLayer{
		MaxDownloadLimit: algebraic.Some(dstMustRate(t, diskBps*4)),
	}); oErr != nil && !isExpectedBPCtrlRaceErr(oErr) {
		return fmt.Errorf("ChangeTaskOption(0): %w", oErr)
	}
	if gOptErr := eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxOverallDownloadLimit: algebraic.Some(dstMustRate(t, diskBps*8)),
	}); gOptErr != nil {
		return fmt.Errorf("ChangeGlobalOption: %w", gOptErr)
	}
	if clk.Since(start) > maxCtrlLatency {
		return fmt.Errorf("ChangeOption deadlocked/slow under backpressure: %v", clk.Since(start))
	}
	return eng.Options().ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxOverallDownloadLimit: algebraic.Some(dstMustRate(t, 0)),
	})
}

func runBPRemoveCtrl(ctx context.Context, eng *engine.Engine, clk *sim.SynctestClock, gid task.GID, force bool) error {
	const maxCtrlLatency = 5 * time.Second
	start := clk.Now()
	var rErr error
	if force {
		rErr = eng.Tasks().ForceRemove(ctx, gid)
	} else {
		rErr = eng.Tasks().Remove(ctx, gid)
	}
	if rErr != nil && !isExpectedBPCtrlRaceErr(rErr) {
		return fmt.Errorf("Remove(last): %w", rErr)
	}
	if clk.Since(start) > maxCtrlLatency {
		return fmt.Errorf("Remove(last) deadlocked/slow under backpressure: %v", clk.Since(start))
	}
	return nil
}

func assertBPBudgetCeiling(t *testing.T, seed uint64, budget *sim.SimBufferBudget) {
	t.Helper()
	if peak, lim := budget.PeakBufferedBytes(), budget.Limit(); peak > lim {
		dstFailf(t, dstSuiteBackpressure, seed, "OOM CEILING VIOLATION: peak=%d > limit=%d", peak, lim)
	}
}

func isExpectedBPCtrlRaceErr(err error) bool {
	return errors.Is(err, engine.ErrIllegalState) ||
		errors.Is(err, engine.ErrNotInterruptible) ||
		errors.Is(err, engine.ErrEngineClosed)
}
