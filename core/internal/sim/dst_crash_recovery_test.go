package sim_test

import (
	"context"
	"fmt"
	"io/fs"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

const dstSuiteCrashRecovery = "TestDST_CrashRecoveryNoSilentHoles"

type crashMode uint8

const (
	crashModeProcessKill9 crashMode = iota
	crashModePowerLossFull
	crashModePowerLossPartial
	crashModeMissingPart
	crashModePausedMissingPart
	crashModePausedTruncatedPart
	crashModeETagChangeAfterResolve
)

type crashSeedSpec struct {
	seed           uint64
	contentSeed    uint64
	flavor         pathalg.LocalPathFlavor
	size           int64
	concurrency    int
	crashes        int
	mode           crashMode
	flushInterval  time.Duration
	writeLatency   time.Duration
	crashDelays    []time.Duration
	truncKind      uint8
	v2ContentSeed  uint64
	v2Size         int64
	etagCrashWrite bool
}

func TestDST_CrashRecoveryNoSilentHoles(t *testing.T) {
	runDSTSuite(t, dstSuiteCrashRecovery, runDSTCrashRecoverySeed)
}

func buildCrashSeedSpec(seed uint64) crashSeedSpec {
	rng := sim.NewSeededRand(seed ^ dstSaltCrashRecov)
	conns := []int{4, 8, 12, 16, 24, 32}
	modes := []crashMode{
		crashModeProcessKill9,
		crashModeProcessKill9,
		crashModePowerLossFull,
		crashModePowerLossPartial,
		crashModeMissingPart,
		crashModePausedMissingPart,
		crashModePausedTruncatedPart,
		crashModeETagChangeAfterResolve,
	}

	flushInterval := time.Duration(30+rng.IntN(170)) * time.Millisecond
	if seed%20 == 0 {
		flushInterval = time.Second
	}
	crashes := 1 + rng.IntN(3)
	delays := make([]time.Duration, crashes)
	for i := range crashes {
		delays[i] = rng.DurationRange(500*time.Microsecond, flushInterval+45*time.Millisecond)
	}

	size := (96 << 10) + rng.Int64N(160<<10)
	if seed%10 == 0 {
		size = (1 << 20) + (256 << 10) + rng.Int64N(768<<10)
	}
	mode := modes[rng.IntN(len(modes))]
	contentSeed := rng.Uint64() | 1
	v2ContentSeed := contentSeed
	v2Size := size
	var etagCrashWrite bool
	if mode == crashModeETagChangeAfterResolve {
		v2ContentSeed = (contentSeed ^ 0x55aa55aa12345678) | 1
		if v2ContentSeed == contentSeed {
			v2ContentSeed ^= 2
		}
		if rng.Chance(0.50) {
			v2Size = (4 << 10) + rng.Int64N(11<<10)
		}
		etagCrashWrite = rng.Chance(0.50)
	}
	return crashSeedSpec{
		seed:           seed,
		contentSeed:    contentSeed,
		flavor:         dstPickFlavor(rng),
		size:           size,
		concurrency:    conns[rng.IntN(len(conns))],
		crashes:        crashes,
		mode:           mode,
		flushInterval:  flushInterval,
		writeLatency:   time.Duration(2+rng.IntN(5)) * time.Millisecond,
		crashDelays:    delays,
		truncKind:      uint8(rng.IntN(3)),
		v2ContentSeed:  v2ContentSeed,
		v2Size:         v2Size,
		etagCrashWrite: etagCrashWrite,
	}
}

type crashEnv struct {
	spec               crashSeedSpec
	clk                *sim.SynctestClock
	rng                *sim.SeededRand
	sfs                *sim.SimScopedFS
	repo               *sim.SimTaskRepo
	fetcher            *sim.SimRangeFetcher
	tempDir            pathalg.LocalDir
	targetDir          pathalg.LocalDir
	dest               pathalg.LocalRootedDest
	partDest           pathalg.LocalRootedDest
	fsFrozen           atomic.Bool
	partWrites         atomic.Int64
	etagCrashOp        atomic.Uint32
	etagCrashTriggered atomic.Bool
	etagCrashSnap      atomic.Pointer[sim.RepoSnapshot]
}

func newCrashEnv(t *testing.T, spec crashSeedSpec) (*crashEnv, string, string) {
	t.Helper()
	clk := sim.NewSynctestClock(dstBaseTime(spec.seed))
	rng := sim.NewSeededRand(spec.seed ^ dstSaltCrashRecov ^ 0xa5a5)
	sfs := sim.NewSimScopedFSWithClock(spec.flavor, clk)
	repo := sim.NewSimTaskRepo()

	tempDir, targetDir := dstDirsForFlavor(t, spec.flavor)
	if err := sfs.EnsureRoot(tempDir, 0o755); err != nil {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "EnsureRoot(temp): %v", err)
	}
	if err := sfs.EnsureRoot(targetDir, 0o755); err != nil {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "EnsureRoot(target): %v", err)
	}

	uri := fmt.Sprintf("https://crash.dst.test/payload-%d.bin", spec.seed)
	outName := fmt.Sprintf("crash-%d.bin", spec.seed)
	dest := mustDest(t, outName, spec.flavor)
	partDest, err := dest.WithSuffix(".part")
	if err != nil {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "WithSuffix: %v", err)
	}

	fetcher := sim.NewSimRangeFetcher(clk, rng.Derive(1))
	fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		TotalLength:  spec.size,
		ContentSeed:  spec.contentSeed,
		AcceptRanges: true,
		ETag:         fmt.Sprintf(`"crash-etag-%d"`, spec.seed),
	})
	chunkSz := 16 << 10
	bps := int64(512 << 10)
	if spec.size >= 1<<20 {
		chunkSz = 64 << 10
		bps = 2 << 20
	}
	fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op == sim.FetchOpProbe {
			return sim.SimFetchFault{Latency: 2 * time.Millisecond}
		}
		return sim.SimFetchFault{
			Latency:        3 * time.Millisecond,
			BytesPerSecond: bps,
			ReadChunkSize:  chunkSz,
		}
	})

	env := &crashEnv{
		spec:      spec,
		clk:       clk,
		rng:       rng,
		sfs:       sfs,
		repo:      repo,
		fetcher:   fetcher,
		tempDir:   tempDir,
		targetDir: targetDir,
		dest:      dest,
		partDest:  partDest,
	}
	sfs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
		if env.fsFrozen.Load() {
			return fs.ErrClosed
		}
		isPart := dir.Equal(env.tempDir) && dest.Equal(env.partDest)
		if isPart && op == sim.FSOpWriteAt {
			env.partWrites.Add(1)
		}
		if armedOp := sim.FSOp(env.etagCrashOp.Load()); armedOp != 0 && isPart && op == armedOp {
			if env.etagCrashTriggered.CompareAndSwap(false, true) {
				env.etagCrashSnap.Store(env.repo.CrashSnapshot())
				env.fsFrozen.Store(true)
				return errDSTSimulatedPowerLoss
			}
			return fs.ErrClosed
		}
		return nil
	})
	return env, uri, outName
}

func (e *crashEnv) newEngine(t *testing.T, bootIdx int) (*engine.Engine, *sim.SimDiskSinkFactory, *sim.SimBufferBudget) {
	t.Helper()
	readBuf := 16 << 10
	budgetBytes := int64(64 << 10)
	if e.spec.size >= 1<<20 {
		readBuf = 64 << 10
		budgetBytes = 512 << 10
	}
	budget := sim.NewSimBufferBudget(budgetBytes)
	sf := sim.NewSimDiskSinkFactory(e.sfs, sim.SimDiskSinkOptions{
		Budget:          budget,
		Clock:           e.clk,
		Rand:            e.rng.Derive(uint64(100 + bootIdx)),
		WriteLatency:    e.spec.writeLatency,
		OutOfOrderFlush: true,
	})
	eng, err := engine.New(engine.Config{
		Repo:                  e.repo,
		FS:                    e.sfs,
		Clock:                 e.clk,
		Entropy:               e.rng.Derive(uint64(200 + bootIdx)),
		DefaultTargetDir:      e.targetDir,
		DefaultTempDir:        algebraic.Some(e.tempDir),
		RangeFetcher:          e.fetcher,
		DiskSinkFactory:       sf,
		ProgressFlushInterval: e.spec.flushInterval,
		AutoResumeOnBootstrap: true,
		RangeStealConfig: engine.RangeStealConfig{
			ReadBufferSize:    readBuf,
			ProgressInterval:  20 * time.Millisecond,
			WatchdogInterval:  200 * time.Millisecond,
			StallTimeout:      5 * time.Second,
			MaxConnectionsCap: 64,
		},
	})
	if err != nil {
		dstFailf(t, dstSuiteCrashRecovery, e.spec.seed, "engine.New(boot=%d): %v", bootIdx, err)
	}
	return eng, sf, budget
}

func (e *crashEnv) injectCrashAndReboot(
	t *testing.T,
	ctx context.Context,
	crashIdx int,
	eng *engine.Engine,
	sf *sim.SimDiskSinkFactory,
	budget *sim.SimBufferBudget,
) (*engine.Engine, *sim.SimDiskSinkFactory, *sim.SimBufferBudget) {
	t.Helper()
	repoSnap := e.repo.CrashSnapshot()
	_ = e.repo.Close()
	e.fsFrozen.Store(true)
	sf.SimulateCrashAll()

	switch e.spec.mode {
	case crashModeProcessKill9, crashModeMissingPart:
		e.sfs.SimulateProcessCrash()
	case crashModePowerLossFull:
		e.sfs.CrashAndReopen()
	case crashModePowerLossPartial:
		e.sfs.CrashAndReopenPartial(e.rng.Derive(uint64(500 + crashIdx)))
	default:
		e.sfs.CrashAndReopen()
	}

	_ = eng.Close(ctx)
	dstAssertCleanResources(t, dstSuiteCrashRecovery, e.spec.seed, e.sfs, e.fetcher, sf, budget)

	e.fsFrozen.Store(false)
	e.repo.RestoreFromCrash(repoSnap)
	if e.spec.mode == crashModeMissingPart {
		_ = dstRemoveFileIfPresent(e.sfs, e.tempDir, e.partDest)
	}

	nextEng, nextSF, nextBudget := e.newEngine(t, crashIdx+1)
	if err := nextEng.Bootstrap(ctx); err != nil {
		_ = nextEng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, e.spec.seed, "Bootstrap(crash=%d): %v", crashIdx+1, err)
	}
	return nextEng, nextSF, nextBudget
}

func runDSTCrashRecoverySeed(t *testing.T, seed uint64) [32]byte {
	t.Helper()
	ctx := context.Background()
	spec := buildCrashSeedSpec(seed)
	tr := newDSTTranscript(dstSuiteCrashRecovery, seed)
	tr.recordString("flavor", spec.flavor.String())
	tr.recordInt64("size", spec.size)
	tr.recordInt64("v2Size", spec.v2Size)
	tr.recordInt64("crashes", int64(spec.crashes))
	tr.recordInt64("mode", int64(spec.mode))

	env, uri, outName := newCrashEnv(t, spec)
	defer func() { _ = env.repo.Close() }()

	eng, sf, budget := env.newEngine(t, 0)
	defer func() {
		env.etagCrashOp.Store(0)
		env.fsFrozen.Store(false)
		if eng != nil {
			_ = eng.Close(ctx)
		}
	}()
	tk, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs: []string{uri},
		Options: option.TaskOptionLayer{
			Out:                    algebraic.Some(outName),
			Split:                  algebraic.Some(spec.concurrency),
			MaxConnectionPerServer: algebraic.Some(spec.concurrency),
			MinSplitSize:           algebraic.Some(dstMustByteSize(t, 1<<20)),
			MaxTries:               algebraic.Some(10),
			RetryWait:              algebraic.Some(dstMustDuration(t, 20*time.Millisecond)),
		},
	})
	if err != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, seed, "AddURI: %v", err)
	}
	gid := tk.GID

	switch spec.mode {
	case crashModePausedMissingPart, crashModePausedTruncatedPart:
		eng, sf, budget = drivePausedPartRegression(t, ctx, env, eng, sf, budget, gid)
	case crashModeETagChangeAfterResolve:
		eng, sf, budget = driveETagChangeAfterResolve(t, ctx, env, eng, sf, budget, gid, uri)
	default:
		for crashIdx := range spec.crashes {
			if slErr := env.clk.Sleep(ctx, spec.crashDelays[crashIdx]); slErr != nil {
				dstFailf(t, dstSuiteCrashRecovery, seed, "crash sleep: %v", slErr)
			}
			cur, getErr := eng.Tasks().Get(ctx, gid)
			if getErr == nil && cur.State.IsTerminal() {
				break
			}
			eng, sf, budget = env.injectCrashAndReboot(t, ctx, crashIdx, eng, sf, budget)
		}
	}

	finalTask := dstWaitTerminal(t, dstSuiteCrashRecovery, seed, ctx, eng, env.clk, gid)
	gotHash := verifyCrashRecoveryBytes(t, env, finalTask, eng, ctx)

	if err := eng.Close(ctx); err != nil {
		dstFailf(t, dstSuiteCrashRecovery, seed, "final Engine.Close: %v", err)
	}
	dstAssertCleanResources(t, dstSuiteCrashRecovery, seed, env.sfs, env.fetcher, sf, budget)

	tr.recordTaskSummary("final", finalTask)
	tr.recordBytes("sha256", gotHash[:])
	tr.recordInt64("handles", int64(env.sfs.OpenHandleCount()))
	return tr.sum()
}

func pauseWithPersistedSegments(
	t *testing.T,
	ctx context.Context,
	env *crashEnv,
	eng *engine.Engine,
	sf *sim.SimDiskSinkFactory,
	gid task.GID,
) *task.Task {
	t.Helper()
	for range 400 {
		if env.partWrites.Load() >= 2 {
			break
		}
		if slErr := env.clk.Sleep(ctx, 5*time.Millisecond); slErr != nil {
			dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "wait writes sleep: %v", slErr)
		}
	}
	if env.partWrites.Load() < 2 {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "timed out waiting for >=2 .part writes (got %d)", env.partWrites.Load())
	}
	if err := eng.Tasks().Pause(ctx, gid); err != nil {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "Pause mid-download: %v", err)
	}
	var paused *task.Task
	for range 400 {
		if sf.ActiveSinkCount() == 0 {
			synctest.Wait()
			tk, err := env.repo.GetTaskByGID(ctx, gid)
			if err == nil && tk.State == task.StatePaused && !tk.Progress.Segments.IsEmpty() {
				paused = tk
				break
			}
		}
		if slErr := env.clk.Sleep(ctx, 5*time.Millisecond); slErr != nil {
			dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "wait paused sleep: %v", slErr)
		}
	}
	if paused == nil {
		tk, gErr := env.repo.GetTaskByGID(ctx, gid)
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed,
			"timed out waiting for paused task with durable segments (sinks=%d task=%+v err=%v)",
			sf.ActiveSinkCount(), tk, gErr)
	}
	if paused.Progress.CompletedLength <= 0 || paused.Progress.CompletedLength >= env.spec.size {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed,
			"expected partial paused progress in (0, %d), got %d", env.spec.size, paused.Progress.CompletedLength)
	}
	return paused
}

func maxSegmentEndForTask(tk *task.Task) int64 {
	var maxEnd int64
	for _, r := range tk.Progress.Segments.Ranges() {
		if r.End > maxEnd {
			maxEnd = r.End
		}
	}
	return maxEnd
}

func corruptPausedPartFile(t *testing.T, env *crashEnv, maxSegEnd int64) {
	t.Helper()
	if env.spec.mode == crashModePausedMissingPart {
		if err := dstRemoveFileIfPresent(env.sfs, env.tempDir, env.partDest); err != nil {
			dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "remove paused .part: %v", err)
		}
		if dstFileExistsIn(env.sfs, env.tempDir, env.partDest) {
			dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "paused .part still exists after removal")
		}
		return
	}
	err := env.sfs.WithRoot(env.tempDir, func(root ports.RootHandle) error {
		data, rErr := root.ReadFile(env.partDest)
		if rErr != nil {
			return rErr
		}
		truncLen := computePausedTruncLen(env.spec.truncKind, maxSegEnd, int64(len(data)))
		if wErr := root.AtomicReplace(env.partDest, data[:truncLen], 0o644); wErr != nil {
			return wErr
		}
		info, sErr := root.Lstat(env.partDest)
		if sErr != nil {
			return sErr
		}
		if info.Size != truncLen || info.Size >= maxSegEnd {
			return fmt.Errorf("unexpected truncated .part size %d (want %d < maxSegEnd %d)", info.Size, truncLen, maxSegEnd)
		}
		return nil
	})
	if err != nil {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "truncate paused .part: %v", err)
	}
}

func computePausedTruncLen(kind uint8, maxSegEnd, curLen int64) int64 {
	var truncLen int64
	switch kind {
	case 0:
		truncLen = 0
	case 1:
		truncLen = 1
	default:
		truncLen = maxSegEnd / 2
	}
	if truncLen >= maxSegEnd {
		truncLen = max(maxSegEnd-1, 0)
	}
	if truncLen > curLen {
		truncLen = curLen
	}
	return truncLen
}

func drivePausedPartRegression(
	t *testing.T,
	ctx context.Context,
	env *crashEnv,
	eng *engine.Engine,
	sf *sim.SimDiskSinkFactory,
	budget *sim.SimBufferBudget,
	gid task.GID,
) (*engine.Engine, *sim.SimDiskSinkFactory, *sim.SimBufferBudget) {
	t.Helper()
	paused := pauseWithPersistedSegments(t, ctx, env, eng, sf, gid)
	maxSegEnd := maxSegmentEndForTask(paused)
	if maxSegEnd <= 0 {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "paused task has maxSegEnd=%d, want >0", maxSegEnd)
	}
	corruptPausedPartFile(t, env, maxSegEnd)
	if err := eng.Tasks().Unpause(ctx, gid); err != nil {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "Unpause after .part tamper: %v", err)
	}
	if env.spec.crashes >= 2 {
		if slErr := env.clk.Sleep(ctx, env.spec.crashDelays[0]); slErr != nil {
			dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "post-unpause crash sleep: %v", slErr)
		}
		cur, getErr := eng.Tasks().Get(ctx, gid)
		if getErr == nil && !cur.State.IsTerminal() {
			eng, sf, budget = env.injectCrashAndReboot(t, ctx, 0, eng, sf, budget)
		}
	}
	return eng, sf, budget
}

func driveETagChangeAfterResolve(
	t *testing.T,
	ctx context.Context,
	env *crashEnv,
	eng *engine.Engine,
	sf *sim.SimDiskSinkFactory,
	budget *sim.SimBufferBudget,
	gid task.GID,
	uri string,
) (*engine.Engine, *sim.SimDiskSinkFactory, *sim.SimBufferBudget) {
	t.Helper()
	spec := env.spec
	paused := pauseWithPersistedSegments(t, ctx, env, eng, sf, gid)
	maxSegEnd := maxSegmentEndForTask(paused)
	if spec.v2Size < spec.size && spec.v2Size >= maxSegEnd {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed,
			"expected shrunk v2Size %d < persisted v1 maxSegEnd %d", spec.v2Size, maxSegEnd)
	}

	v2ETag := fmt.Sprintf(`"crash-etag-v2-%d"`, spec.seed)
	if !env.fetcher.MutateResource(uri, func(r *sim.SimResource) {
		r.ETag = v2ETag
		r.ContentSeed = spec.v2ContentSeed
		r.TotalLength = spec.v2Size
	}) {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "MutateResource(%s) failed", uri)
	}

	targetOp := sim.FSOpOpenRandomAccess
	if spec.etagCrashWrite {
		targetOp = sim.FSOpWriteAt
	}
	env.etagCrashTriggered.Store(false)
	env.etagCrashSnap.Store(nil)
	env.etagCrashOp.Store(uint32(targetOp))

	if err := eng.Tasks().Unpause(ctx, gid); err != nil {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "Unpause after ETag mutation: %v", err)
	}
	for range 1000 {
		if env.etagCrashTriggered.Load() {
			break
		}
		if slErr := env.clk.Sleep(ctx, 5*time.Millisecond); slErr != nil {
			dstFailf(t, dstSuiteCrashRecovery, spec.seed, "wait etag crash sleep: %v", slErr)
		}
	}
	if !env.etagCrashTriggered.Load() {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "expected post-OnMetadataResolved crash hook (%s) to trigger", targetOp)
	}

	snap := env.etagCrashSnap.Load()
	if snap == nil {
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "missing RepoSnapshot at post-OnMetadataResolved crash")
	}
	_ = env.repo.Close()
	env.fsFrozen.Store(true)
	sf.SimulateCrashAll()
	if spec.etagCrashWrite {
		env.sfs.SimulateProcessCrash()
	} else {
		env.sfs.CrashAndReopen()
	}
	_ = eng.Close(ctx)
	dstAssertCleanResources(t, dstSuiteCrashRecovery, spec.seed, env.sfs, env.fetcher, sf, budget)

	env.etagCrashOp.Store(0)
	env.fsFrozen.Store(false)
	env.repo.RestoreFromCrash(snap)
	assertPostResolveRepoReset(t, ctx, env, gid, v2ETag)

	nextEng, nextSF, nextBudget := env.newEngine(t, 1)
	if err := nextEng.Bootstrap(ctx); err != nil {
		_ = nextEng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "Bootstrap(post-ETag-crash): %v", err)
	}
	return nextEng, nextSF, nextBudget
}

func assertPostResolveRepoReset(t *testing.T, ctx context.Context, env *crashEnv, gid task.GID, wantETag string) {
	t.Helper()
	snapped, err := env.repo.GetTaskByGID(ctx, gid)
	if err != nil {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed, "GetTaskByGID after ETag crash: %v", err)
	}
	if snapped.Progress.ETag != wantETag || snapped.Progress.TotalLength != env.spec.v2Size {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed,
			"post-resolve persisted metadata mismatch: etag=%q total=%d, want etag=%q total=%d",
			snapped.Progress.ETag, snapped.Progress.TotalLength, wantETag, env.spec.v2Size)
	}
	if !snapped.Progress.Segments.IsEmpty() || snapped.Progress.CompletedLength != 0 {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed,
			"stale v1 segments survived OnMetadataResolved ETag reset: completed=%d segs=%v",
			snapped.Progress.CompletedLength, snapped.Progress.Segments.Ranges())
	}
	if len(snapped.Files) != 1 || snapped.Files[0].CompletedLength != 0 {
		dstFailf(t, dstSuiteCrashRecovery, env.spec.seed,
			"stale v1 file CompletedLength survived ETag reset: files=%+v", snapped.Files)
	}
}

func verifyCrashRecoveryBytes(
	t *testing.T,
	env *crashEnv,
	finalTask *task.Task,
	eng *engine.Engine,
	ctx context.Context,
) [32]byte {
	t.Helper()
	spec := env.spec
	wantSize := spec.v2Size
	wantSeed := spec.v2ContentSeed
	if finalTask.State != task.StateCompleted {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "final state after crash recovery = %s (code=%d msg=%q), want completed",
			finalTask.State, finalTask.ErrorCode, finalTask.ErrorMessage)
	}
	if finalTask.Progress.CompletedLength != wantSize {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "CompletedLength = %d, want %d", finalTask.Progress.CompletedLength, wantSize)
	}
	gotBytes, rErr := env.sfs.ReadFileDurable(env.targetDir, env.dest)
	if rErr != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "ReadFileDurable(%s): %v", env.dest, rErr)
	}
	if int64(len(gotBytes)) != wantSize {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "file length = %d, want %d", len(gotBytes), wantSize)
	}
	if badOff, ok := sim.VerifyDeterministicBytes(wantSeed, 0, gotBytes); !ok {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed,
			"SILENT DATA CORRUPTION / 0x00 HOLE at byte offset %d (got=%#02x want=%#02x, mode=%d, crashes=%d)",
			badOff, gotBytes[badOff], sim.DeterministicByteAt(wantSeed, badOff), spec.mode, spec.crashes)
	}
	gotHash, hErr := env.sfs.SHA256FileDurable(env.targetDir, env.dest)
	if hErr != nil || gotHash != sim.DeterministicSHA256(wantSeed, wantSize) {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "SHA-256 mismatch: err=%v", hErr)
	}
	if dstFileExistsIn(env.sfs, env.tempDir, env.partDest) {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteCrashRecovery, spec.seed, "leftover .part file after crash recovery")
	}
	return gotHash
}
