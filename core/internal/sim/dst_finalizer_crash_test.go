package sim_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

const dstSuiteFinalizer = "TestDST_FinalizerCrossVolumeCrashReconcile"

var errDSTSimulatedPowerLoss = errors.New("dst: simulated power loss")

type finCrashPoint uint8

const (
	finCrashDuringVerify finCrashPoint = iota
	finCrashBeforeCopying
	finCrashAfterCopying
	finCrashMidStagingCopy
	finCrashAfterStagingSync
	finCrashBeforeSyncDir
	finCrashAfterRenameBeforeCommitted
	finCrashAfterCommittedBeforeCompleted
	finCrashBeforeDeletePart
	finCrashAfterDeletePart
	finCrashPointCount
)

type finConflictMode uint8

const (
	finConflictNone finConflictMode = iota
	finConflictAutoRename
	finConflictAllowOverwrite
	finConflictStrictNoPreexisting
)

type finSeedSpec struct {
	seed         uint64
	contentSeed  uint64
	flavor       pathalg.LocalPathFlavor
	size         int64
	crossVolume  bool
	checksumAlgo string
	conflict     finConflictMode
	crashPoint   finCrashPoint
	doubleCrash  bool
	secondPoint  finCrashPoint
}

func TestDST_FinalizerCrossVolumeCrashReconcile(t *testing.T) {
	runDSTSuite(t, dstSuiteFinalizer, runDSTFinalizerCrashSeed)
}

func buildFinSeedSpec(seed uint64) finSeedSpec {
	rng := sim.NewSeededRand(seed ^ dstSaltFinalizer)
	algos := []string{"", "sha-256", "md5", "sha-1"}
	conflicts := []finConflictMode{
		finConflictNone,
		finConflictAutoRename,
		finConflictAllowOverwrite,
		finConflictStrictNoPreexisting,
	}
	point := finCrashPoint(seed % uint64(finCrashPointCount))
	algo := algos[rng.IntN(len(algos))]
	if point == finCrashDuringVerify && algo == "" {
		algo = "sha-256"
	}

	crossVol := rng.Chance(0.85)
	if point >= finCrashAfterCopying && point <= finCrashBeforeDeletePart {
		crossVol = true
	}

	secondPoints := []finCrashPoint{
		finCrashAfterCopying,
		finCrashMidStagingCopy,
		finCrashAfterStagingSync,
		finCrashAfterRenameBeforeCommitted,
	}

	doubleCrash := rng.Chance(0.25) && point < finCrashAfterCommittedBeforeCompleted
	secondPoint := secondPoints[rng.IntN(len(secondPoints))]
	if !crossVol {
		secondPoint = finCrashAfterRenameBeforeCommitted
	}

	return finSeedSpec{
		seed:         seed,
		contentSeed:  rng.Uint64() | 1,
		flavor:       dstPickFlavor(rng),
		size:         (80 << 10) + rng.Int64N(96<<10),
		crossVolume:  crossVol,
		checksumAlgo: algo,
		conflict:     conflicts[rng.IntN(len(conflicts))],
		crashPoint:   point,
		doubleCrash:  doubleCrash,
		secondPoint:  secondPoint,
	}
}

type finCrashInjector struct {
	mu            sync.Mutex
	active        bool
	target        finCrashPoint
	targetDir     pathalg.LocalDir
	tempDir       pathalg.LocalDir
	sfs           *sim.SimScopedFS
	repo          *sim.SimTaskRepo
	stageWrites   int
	inFinalizer   bool
	seenStep0     bool
	seenCommit    bool
	triggered     atomic.Bool
	frozen        atomic.Bool
	crashRepoSnap *sim.RepoSnapshot
}

func (ci *finCrashInjector) arm(point finCrashPoint) {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	ci.active = true
	ci.target = point
	ci.stageWrites = 0
	ci.inFinalizer = false
	ci.seenStep0 = false
	ci.seenCommit = false
	ci.crashRepoSnap = nil
	ci.triggered.Store(false)
	ci.frozen.Store(false)
}

func (ci *finCrashInjector) disarm() {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	ci.active = false
	ci.frozen.Store(false)
}

func (ci *finCrashInjector) snapshot() *sim.RepoSnapshot {
	ci.mu.Lock()
	defer ci.mu.Unlock()
	return ci.crashRepoSnap
}

func (ci *finCrashInjector) tripLocked() error {
	if ci.triggered.Swap(true) {
		return errDSTSimulatedPowerLoss
	}
	ci.crashRepoSnap = ci.repo.CrashSnapshot()
	ci.frozen.Store(true)
	return errDSTSimulatedPowerLoss
}

func (ci *finCrashInjector) onFS(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	if ci.frozen.Load() {
		return fs.ErrClosed
	}
	ci.mu.Lock()
	defer ci.mu.Unlock()
	if !ci.active || ci.triggered.Load() {
		return nil
	}
	if ci.shouldTripFSLocked(op, dir, dest) {
		return ci.tripLocked()
	}
	return nil
}

func (ci *finCrashInjector) shouldTripFSLocked(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) bool {
	if op == sim.FSOpEnsureRoot && dir.Equal(ci.targetDir) {
		ci.inFinalizer = true
	}
	isStaging := dest.IsValid() && strings.HasPrefix(dest.Base(), ".kakera-stage-")
	isAnyPart := dest.IsValid() && strings.HasSuffix(dest.Base(), ".part")
	switch ci.target {
	case finCrashDuringVerify:
		return op == sim.FSOpOpenRead && dir.Equal(ci.tempDir) && isAnyPart && !ci.inFinalizer
	case finCrashAfterCopying:
		return op == sim.FSOpOpenWriteNew && dir.Equal(ci.targetDir) && isStaging
	case finCrashMidStagingCopy:
		if op == sim.FSOpWriteAt && dir.Equal(ci.targetDir) && isStaging {
			ci.stageWrites++
			return ci.stageWrites == 2
		}
		return false
	case finCrashAfterStagingSync:
		return op == sim.FSOpRename && dir.Equal(ci.targetDir)
	case finCrashBeforeSyncDir:
		return op == sim.FSOpSyncDir && dir.Equal(ci.targetDir) && !isStaging
	case finCrashBeforeDeletePart:
		return op == sim.FSOpRemove && dir.Equal(ci.tempDir) && isAnyPart && ci.seenCommit
	default:
		return false
	}
}

func (ci *finCrashInjector) onRepo(op sim.RepoOp) error {
	if ci.frozen.Load() {
		return sim.ErrRepoClosed
	}
	ci.mu.Lock()
	defer ci.mu.Unlock()
	if !ci.active || ci.triggered.Load() {
		return nil
	}
	switch op {
	case sim.RepoOpUpdateTask:
		if ci.inFinalizer && !ci.seenStep0 {
			ci.seenStep0 = true
			if ci.target == finCrashBeforeCopying {
				return ci.tripLocked()
			}
			return nil
		}
		if ci.seenCommit && ci.target == finCrashAfterCommittedBeforeCompleted {
			return ci.tripLocked()
		}
	case sim.RepoOpUpdateFinalizingPhase:
		if ci.target == finCrashAfterRenameBeforeCommitted {
			return ci.tripLocked()
		}
		ci.seenCommit = true
	}
	return nil
}

type finEnv struct {
	spec             finSeedSpec
	clk              *sim.SynctestClock
	rng              *sim.SeededRand
	sfs              *sim.SimScopedFS
	repo             *sim.SimTaskRepo
	fetcher          *sim.SimRangeFetcher
	injector         *finCrashInjector
	tempDir          pathalg.LocalDir
	targetDir        pathalg.LocalDir
	origDest         pathalg.LocalRootedDest
	partDest         pathalg.LocalRootedDest
	preExistingBytes []byte
}

func newFinEnv(t *testing.T, spec finSeedSpec) (*finEnv, string, string) {
	t.Helper()
	clk := sim.NewSynctestClock(dstBaseTime(spec.seed))
	rng := sim.NewSeededRand(spec.seed ^ dstSaltFinalizer ^ 0x77ee)
	sfs := sim.NewSimScopedFSWithClock(spec.flavor, clk)
	repo := sim.NewSimTaskRepo()

	tempDir, targetDir := dstDirsForFlavor(t, spec.flavor)
	if spec.crossVolume {
		sfs.SetVolume(tempDir, "vol-ssd")
		sfs.SetVolume(targetDir, "vol-hdd")
	} else {
		sfs.SetVolume(tempDir, "vol-shared")
		sfs.SetVolume(targetDir, "vol-shared")
	}
	if err := sfs.EnsureRoot(tempDir, 0o755); err != nil {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "EnsureRoot(temp): %v", err)
	}
	if err := sfs.EnsureRoot(targetDir, 0o755); err != nil {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "EnsureRoot(target): %v", err)
	}

	outName := fmt.Sprintf("fin-%d.bin", spec.seed)
	origDest := mustDest(t, outName, spec.flavor)
	partDest, err := origDest.WithSuffix(".part")
	if err != nil {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "WithSuffix: %v", err)
	}

	preExistingBytes := []byte(fmt.Sprintf("pre-existing-conflict-file-%d", spec.seed))
	if spec.conflict == finConflictAutoRename || spec.conflict == finConflictAllowOverwrite {
		if wErr := sfs.WithRoot(targetDir, func(root ports.RootHandle) error {
			return root.AtomicReplace(origDest, preExistingBytes, 0o644)
		}); wErr != nil {
			dstFailf(t, dstSuiteFinalizer, spec.seed, "seed conflict file: %v", wErr)
		}
	}

	uri := fmt.Sprintf("https://fin.dst.test/%s", outName)
	fetcher := sim.NewSimRangeFetcher(clk, rng.Derive(1))
	fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		TotalLength:  spec.size,
		ContentSeed:  spec.contentSeed,
		AcceptRanges: true,
		ETag:         fmt.Sprintf(`"fin-etag-%d"`, spec.seed),
	})

	injector := &finCrashInjector{
		targetDir: targetDir,
		tempDir:   tempDir,
		sfs:       sfs,
		repo:      repo,
	}
	sfs.SetFaultHook(injector.onFS)
	repo.SetFaultHook(injector.onRepo)

	return &finEnv{
		spec:             spec,
		clk:              clk,
		rng:              rng,
		sfs:              sfs,
		repo:             repo,
		fetcher:          fetcher,
		injector:         injector,
		tempDir:          tempDir,
		targetDir:        targetDir,
		origDest:         origDest,
		partDest:         partDest,
		preExistingBytes: preExistingBytes,
	}, uri, outName
}

func (e *finEnv) newEngine(t *testing.T, boot int) (*engine.Engine, *sim.SimDiskSinkFactory, *sim.SimBufferBudget) {
	t.Helper()
	budget := sim.NewSimBufferBudget(2 << 20)
	sf := sim.NewSimDiskSinkFactory(e.sfs, sim.SimDiskSinkOptions{
		Budget: budget,
		Clock:  e.clk,
		Rand:   e.rng.Derive(uint64(10 + boot)),
	})
	eng, err := engine.New(engine.Config{
		Repo:                  e.repo,
		FS:                    e.sfs,
		Clock:                 e.clk,
		Entropy:               e.rng.Derive(uint64(50 + boot)),
		DefaultTargetDir:      e.targetDir,
		DefaultTempDir:        algebraic.Some(e.tempDir),
		RangeFetcher:          e.fetcher,
		DiskSinkFactory:       sf,
		ProgressFlushInterval: 100 * time.Millisecond,
		AutoResumeOnBootstrap: true,
	})
	if err != nil {
		dstFailf(t, dstSuiteFinalizer, e.spec.seed, "engine.New(%d): %v", boot, err)
	}
	return eng, sf, budget
}

func runDSTFinalizerCrashSeed(t *testing.T, seed uint64) [32]byte {
	t.Helper()
	ctx := context.Background()
	spec := buildFinSeedSpec(seed)
	tr := newDSTTranscript(dstSuiteFinalizer, seed)
	tr.recordString("flavor", spec.flavor.String())
	tr.recordInt64("size", spec.size)
	tr.recordBool("crossVol", spec.crossVolume)
	tr.recordString("algo", spec.checksumAlgo)
	tr.recordInt64("conflict", int64(spec.conflict))
	tr.recordInt64("point", int64(spec.crashPoint))
	tr.recordBool("doubleCrash", spec.doubleCrash)

	env, uri, outName := newFinEnv(t, spec)
	defer func() { _ = env.repo.Close() }()

	if spec.crashPoint != finCrashAfterDeletePart {
		env.injector.arm(spec.crashPoint)
	}

	eng, sf, budget := env.newEngine(t, 0)
	defer func() {
		env.injector.disarm()
		if eng != nil {
			_ = eng.Close(ctx)
		}
	}()
	tk, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    []string{uri},
		Options: buildFinTaskOptions(t, spec, outName),
	})
	if err != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteFinalizer, seed, "AddURI: %v", err)
	}

	eng, sf, budget = driveFinCrashCycle(t, ctx, env, eng, sf, budget, tk.GID)
	finalTask := dstWaitTerminal(t, dstSuiteFinalizer, seed, ctx, eng, env.clk, tk.GID)
	verifyFinRecoveryOutcome(t, env, finalTask, tr)

	if err := eng.Close(ctx); err != nil {
		dstFailf(t, dstSuiteFinalizer, seed, "Engine.Close: %v", err)
	}
	dstAssertCleanResources(t, dstSuiteFinalizer, seed, env.sfs, env.fetcher, sf, budget)

	tr.recordInt64("handles", int64(env.sfs.OpenHandleCount()))
	return tr.sum()
}

func driveFinCrashCycle(
	t *testing.T,
	ctx context.Context,
	env *finEnv,
	eng *engine.Engine,
	sf *sim.SimDiskSinkFactory,
	budget *sim.SimBufferBudget,
	gid task.GID,
) (*engine.Engine, *sim.SimDiskSinkFactory, *sim.SimBufferBudget) {
	t.Helper()
	spec := env.spec
	if spec.crashPoint == finCrashAfterDeletePart {
		_ = dstWaitTerminal(t, dstSuiteFinalizer, spec.seed, ctx, eng, env.clk, gid)
		repoSnap := env.repo.CrashSnapshot()
		_ = eng.Close(ctx)
		env.sfs.CrashAndReopen()
		env.repo.RestoreFromCrash(repoSnap)
		eng, sf, budget = env.newEngine(t, 1)
		if bErr := eng.Bootstrap(ctx); bErr != nil {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteFinalizer, spec.seed, "Bootstrap(post-delete): %v", bErr)
		}
		return eng, sf, budget
	}

	eng, sf, budget = waitCrashAndRebootFin(t, ctx, env, eng, sf, budget, gid, 1, spec.crashPoint, true)
	if spec.doubleCrash {
		env.injector.arm(spec.secondPoint)
		if bErr := eng.Bootstrap(ctx); bErr != nil {
			_ = eng.Close(ctx)
			dstFailf(t, dstSuiteFinalizer, spec.seed, "Bootstrap(double-crash boot 1): %v", bErr)
		}
		eng, sf, budget = waitCrashAndRebootFin(t, ctx, env, eng, sf, budget, gid, 2, spec.secondPoint, true)
	}
	env.injector.disarm()
	if bErr := eng.Bootstrap(ctx); bErr != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteFinalizer, spec.seed, "Bootstrap(final recovery): %v", bErr)
	}
	return eng, sf, budget
}

func buildFinTaskOptions(t *testing.T, spec finSeedSpec, outName string) option.TaskOptionLayer {
	t.Helper()
	opts := option.TaskOptionLayer{
		Out:                    algebraic.Some(outName),
		Split:                  algebraic.Some(4),
		MaxConnectionPerServer: algebraic.Some(4),
		MinSplitSize:           algebraic.Some(dstMustByteSize(t, 1<<20)),
	}
	if spec.checksumAlgo != "" {
		opts.Checksum = algebraic.Some(dstChecksumFor(t, spec.checksumAlgo, spec.contentSeed, spec.size))
	}
	switch spec.conflict {
	case finConflictAutoRename:
		opts.AutoFileRenaming = algebraic.Some(true)
		opts.AllowOverwrite = algebraic.Some(false)
	case finConflictAllowOverwrite:
		opts.AutoFileRenaming = algebraic.Some(false)
		opts.AllowOverwrite = algebraic.Some(true)
	case finConflictStrictNoPreexisting:
		opts.AutoFileRenaming = algebraic.Some(false)
		opts.AllowOverwrite = algebraic.Some(false)
	}
	return opts
}

func waitCrashAndRebootFin(
	t *testing.T,
	ctx context.Context,
	env *finEnv,
	eng *engine.Engine,
	sf *sim.SimDiskSinkFactory,
	budget *sim.SimBufferBudget,
	gid task.GID,
	nextBoot int,
	point finCrashPoint,
	requireTrigger bool,
) (*engine.Engine, *sim.SimDiskSinkFactory, *sim.SimBufferBudget) {
	t.Helper()
	for range 2000 {
		if env.injector.triggered.Load() {
			break
		}
		tk, err := eng.Tasks().Get(ctx, gid)
		if err == nil && tk.State.IsTerminal() {
			break
		}
		_ = env.clk.Sleep(ctx, 10*time.Millisecond)
	}
	if requireTrigger && !env.injector.triggered.Load() {
		dstFailf(t, dstSuiteFinalizer, env.spec.seed,
			"expected crash point %d to trigger before boot %d (crossVol=%v conflict=%d algo=%q)",
			point, nextBoot, env.spec.crossVolume, env.spec.conflict, env.spec.checksumAlgo)
	}

	snap := env.injector.snapshot()
	if snap == nil {
		snap = env.repo.CrashSnapshot()
	}
	_ = env.repo.Close()
	env.injector.frozen.Store(true)
	sf.SimulateCrashAll()
	env.sfs.CrashAndReopen()
	_ = eng.Close(ctx)
	dstAssertCleanResources(t, dstSuiteFinalizer, env.spec.seed, env.sfs, nil, sf, budget)

	env.injector.disarm()
	env.repo.RestoreFromCrash(snap)
	return env.newEngine(t, nextBoot)
}

func verifyFinRecoveryOutcome(t *testing.T, env *finEnv, finalTask *task.Task, tr *dstTranscript) {
	t.Helper()
	spec := env.spec
	if finalTask.State != task.StateCompleted {
		dstFailf(t, dstSuiteFinalizer, spec.seed,
			"final state after Finalizer crash recovery = %s (code=%d msg=%q, point=%d, conflict=%d, crossVol=%v), want completed",
			finalTask.State, finalTask.ErrorCode, finalTask.ErrorMessage, spec.crashPoint, spec.conflict, spec.crossVolume)
	}
	if finalTask.FinalizingPhase != task.FinalizingPhaseNone {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "FinalizingPhase = %q, want empty", finalTask.FinalizingPhase)
	}
	if len(finalTask.Files) != 1 {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "Files len = %d, want 1", len(finalTask.Files))
	}

	deliveredDest := finalTask.Files[0].RelPath
	gotHash, hErr := env.sfs.SHA256FileDurable(env.targetDir, deliveredDest)
	if hErr != nil {
		dstFailf(t, dstSuiteFinalizer, spec.seed,
			"SHA256FileDurable(target=%s, point=%d, conflict=%d): %v", deliveredDest, spec.crashPoint, spec.conflict, hErr)
	}
	wantHash := sim.DeterministicSHA256(spec.contentSeed, spec.size)
	if gotHash != wantHash {
		dstFailf(t, dstSuiteFinalizer, spec.seed,
			"final file SHA-256 mismatch at %s (point=%d, conflict=%d): got %x want %x",
			deliveredDest, spec.crashPoint, spec.conflict, gotHash, wantHash)
	}

	if spec.conflict == finConflictAutoRename {
		if deliveredDest.Equal(env.origDest) {
			dstFailf(t, dstSuiteFinalizer, spec.seed,
				"AutoFileRenaming overwrote/pointed to original conflict path %s (point=%d)", env.origDest, spec.crashPoint)
		}
		kept, rErr := env.sfs.ReadFileDurable(env.targetDir, env.origDest)
		if rErr != nil || !bytes.Equal(kept, env.preExistingBytes) {
			dstFailf(t, dstSuiteFinalizer, spec.seed,
				"AutoFileRenaming corrupted pre-existing file %s: err=%v", env.origDest, rErr)
		}
	}

	stageDest, sErr := deliveredDest.WithBase(".kakera-stage-" + finalTask.GID.String() + "-1.tmp")
	if sErr == nil && dstFileExistsIn(env.sfs, env.targetDir, stageDest) {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "leftover staging file %s after completion", stageDest)
	}
	if dstFileExistsIn(env.sfs, env.tempDir, env.partDest) {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "leftover source .part file %s after completion (point=%d)", env.partDest, spec.crashPoint)
	}
	if delPart, pErr := deliveredDest.WithSuffix(".part"); pErr == nil && dstFileExistsIn(env.sfs, env.tempDir, delPart) {
		dstFailf(t, dstSuiteFinalizer, spec.seed, "leftover renamed .part file %s after completion (point=%d)", delPart, spec.crashPoint)
	}

	tr.recordString("state", finalTask.State.String())
	tr.recordString("phase", string(finalTask.FinalizingPhase))
	tr.recordString("delivered", deliveredDest.SlashPath())
	tr.recordBytes("sha256", gotHash[:])
}
