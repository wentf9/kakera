package sim_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/rangesteal"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

const dstSuiteWorkStealing = "TestDST_WorkStealingConcurrencyAndFaults"

type wsFaultMode uint8

const (
	wsModeStorm wsFaultMode = iota
	wsModeStallEvict
	wsModeMultiMirror
	wsModeHotSwap403
	wsModeETagMutate
	wsModeNoRangeOrUnknown
)

type wsSeedSpec struct {
	seed         uint64
	contentSeed  uint64
	flavor       pathalg.LocalPathFlavor
	size         int64
	unknownLen   bool
	acceptRanges bool
	concurrency  int
	minSplit     int64
	mode         wsFaultMode
	virtual10GiB bool
	highFanout64 bool
	outOfOrder   bool
}

func TestDST_WorkStealingConcurrencyAndFaults(t *testing.T) {
	runDSTSuite(t, dstSuiteWorkStealing, runDSTWorkStealingSeed)
}

func buildWSSeedSpec(seed uint64) wsSeedSpec {
	rng := sim.NewSeededRand(seed ^ dstSaltWorkStealing)
	spec := wsSeedSpec{
		seed:         seed,
		contentSeed:  rng.Uint64() | 1,
		flavor:       dstPickFlavor(rng),
		acceptRanges: true,
		minSplit:     option.MinMinSplitSize,
		outOfOrder:   rng.Bool(),
	}

	conns := []int{1, 2, 4, 8, 16, 24, 32, 48, 64}
	spec.concurrency = conns[rng.IntN(len(conns))]

	if special, ok := buildWSSpecialSizeSpec(spec, seed, rng); ok {
		return special
	}

	spec.size = (1 << 20) + (64 << 10) + rng.Int64N(192<<10)
	if seed%10 == 0 {
		spec.size = (2 << 20) + rng.Int64N(1<<20)
	}
	modes := []wsFaultMode{wsModeStorm, wsModeStorm, wsModeStallEvict, wsModeMultiMirror, wsModeHotSwap403, wsModeETagMutate, wsModeNoRangeOrUnknown}
	spec.mode = modes[rng.IntN(len(modes))]
	return tuneWSModeSpec(spec, rng)
}

func buildWSSpecialSizeSpec(spec wsSeedSpec, seed uint64, rng *sim.SeededRand) (wsSeedSpec, bool) {
	spec.mode = wsModeStorm
	switch {
	case seed%100 == 0:
		spec.size = 0
	case seed%100 == 1:
		spec.size = 1
	case seed%100 == 2:
		spec.size = 1024
	case seed%100 == 3:
		spec.size = 4095 + 2*rng.Int64N(2)
	case seed%500 == 4:
		spec.size = 5 << 20
		spec.concurrency = max(spec.concurrency, 16)
	case seed%250 == 5:
		spec.virtual10GiB = true
		spec.size = (2 << 20) + rng.Int64N(4096)
	case seed%100 == 6:
		spec.highFanout64 = true
		spec.size = (2 << 20) + rng.Int64N(4096)
		spec.concurrency = 64
	default:
		return spec, false
	}
	return spec, true
}

func tuneWSModeSpec(spec wsSeedSpec, rng *sim.SeededRand) wsSeedSpec {
	switch spec.mode {
	case wsModeStallEvict, wsModeETagMutate:
		spec.concurrency = max(spec.concurrency, 4)
		spec.size = max(spec.size, (1<<20)+(128<<10))
	case wsModeNoRangeOrUnknown:
		spec.acceptRanges = false
		spec.unknownLen = rng.Bool()
		spec.size = (64 << 10) + rng.Int64N(128<<10)
	}
	return spec
}

func runDSTWorkStealingSeed(t *testing.T, seed uint64) [32]byte {
	t.Helper()
	ctx := context.Background()
	spec := buildWSSeedSpec(seed)
	tr := newDSTTranscript(dstSuiteWorkStealing, seed)
	tr.recordString("flavor", spec.flavor.String())
	tr.recordInt64("size", spec.size)
	tr.recordInt64("mode", int64(spec.mode))
	tr.recordInt64("conns", int64(spec.concurrency))
	tr.recordBool("acceptRanges", spec.acceptRanges)
	tr.recordBool("unknownLen", spec.unknownLen)

	clk := sim.NewSynctestClock(dstBaseTime(seed))
	rng := sim.NewSeededRand(seed ^ dstSaltWorkStealing ^ 0x55aa)
	sfs := sim.NewSimScopedFSWithClock(spec.flavor, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir, targetDir := dstDirsForFlavor(t, spec.flavor)
	ensureWSDirs(t, seed, sfs, tempDir, targetDir)

	fetcher := sim.NewSimRangeFetcher(clk, rng.Derive(1))
	if spec.virtual10GiB {
		verifyVirtual10GiBMathAndRange(t, seed, ctx, fetcher, spec.contentSeed, tr)
	}
	if spec.highFanout64 {
		verifyHighFanout64WorkerSteal(t, seed, ctx, spec, clk, rng.Derive(9), tr)
	}

	budget := sim.NewSimBufferBudget(8 << 20)
	sinkFactory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
		Budget:          budget,
		Clock:           clk,
		Rand:            rng.Derive(2),
		WriteLatency:    time.Millisecond,
		OutOfOrderFlush: spec.outOfOrder,
	})

	uris, primaryURI, freshURI, etagMutated := configureWSResourceAndFaults(fetcher, spec)

	readBuf := 256 << 10
	if spec.size < 256<<10 {
		readBuf = 16 << 10
	}
	eng, err := engine.New(engine.Config{
		Repo:                  repo,
		FS:                    sfs,
		Clock:                 clk,
		Entropy:               rng.Derive(3),
		DefaultTargetDir:      targetDir,
		DefaultTempDir:        algebraic.Some(tempDir),
		RangeFetcher:          fetcher,
		DiskSinkFactory:       sinkFactory,
		ProgressFlushInterval: 100 * time.Millisecond,
		AutoResumeOnBootstrap: true,
		RangeStealConfig: engine.RangeStealConfig{
			ReadBufferSize:    readBuf,
			ProgressInterval:  50 * time.Millisecond,
			WatchdogInterval:  100 * time.Millisecond,
			StallTimeout:      300 * time.Millisecond,
			SlowGracePeriod:   200 * time.Millisecond,
			MaxConnectionsCap: 64,
		},
	})
	if err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "engine.New: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	outName := fmt.Sprintf("ws-%d.bin", seed)
	if spec.flavor == pathalg.LocalPathFlavorPOSIX && seed%7 == 0 {
		outName = fmt.Sprintf("ws:%d*ok.bin", seed)
	}

	taskOpts := option.TaskOptions{
		Out:                    algebraic.Some(outName),
		Split:                  algebraic.Some(spec.concurrency),
		MaxConnectionPerServer: algebraic.Some(spec.concurrency),
		MinSplitSize:           algebraic.Some(dstMustByteSize(t, spec.minSplit)),
		MaxTries:               algebraic.Some(12),
		RetryWait:              algebraic.Some(dstMustDuration(t, 20*time.Millisecond)),
	}
	if spec.mode == wsModeStorm && spec.size >= 1<<20 && spec.concurrency >= 4 {
		taskOpts.LowestSpeedLimit = algebraic.Some(dstMustRate(t, 16<<10))
	}

	tk, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:    uris,
		Options: taskOpts,
	})
	if err != nil {
		_ = eng.Close(ctx)
		dstFailf(t, dstSuiteWorkStealing, seed, "AddURI: %v", err)
	}

	if spec.mode == wsModeHotSwap403 {
		driveWSHotSwap403(t, seed, ctx, eng, clk, fetcher, tk.ID, primaryURI, freshURI)
	}

	finalTask := dstWaitTerminal(t, dstSuiteWorkStealing, seed, ctx, eng, clk, tk.ID)
	verifyWSOutcome(t, spec, sfs, tempDir, targetDir, outName, finalTask, etagMutated, tr)

	if err := eng.Close(ctx); err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "Engine.Close: %v", err)
	}
	dstAssertCleanResources(t, dstSuiteWorkStealing, seed, sfs, fetcher, sinkFactory, budget)
	dstAssertClosedFailClosed(t, dstSuiteWorkStealing, seed, ctx, eng)

	tr.recordInt64("handles", int64(sfs.OpenHandleCount()))
	tr.recordInt64("streams", int64(fetcher.OpenStreamCount()))
	return tr.sum()
}

func ensureWSDirs(t *testing.T, seed uint64, sfs *sim.SimScopedFS, tempDir, targetDir pathalg.LocalDir) {
	t.Helper()
	if err := sfs.EnsureRoot(tempDir, 0o755); err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "EnsureRoot(temp): %v", err)
	}
	if err := sfs.EnsureRoot(targetDir, 0o755); err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "EnsureRoot(target): %v", err)
	}
}

func configureWSResourceAndFaults(
	fetcher *sim.SimRangeFetcher,
	spec wsSeedSpec,
) (uris []string, primaryURI, freshURI string, etagMutated *atomic.Bool) {
	primaryURI = fmt.Sprintf("https://cdn1.dst.test/obj-%d.bin", spec.seed)
	mirror2 := fmt.Sprintf("https://cdn2.dst.test/obj-%d.bin", spec.seed)
	mirror3 := fmt.Sprintf("https://cdn3.dst.test/obj-%d.bin", spec.seed)
	corruptMirror := fmt.Sprintf("https://corrupt.dst.test/obj-%d.bin", spec.seed)
	freshURI = fmt.Sprintf("https://fresh.dst.test/obj-%d.bin?token=renewed", spec.seed)
	etagMutated = &atomic.Bool{}

	totalLen := spec.size
	unknownBytes := int64(0)
	if spec.unknownLen {
		totalLen = task.UnknownLength
		unknownBytes = spec.size
	}

	resURIs := []string{primaryURI}
	uris = []string{primaryURI}
	if spec.mode == wsModeMultiMirror {
		resURIs = []string{primaryURI, mirror2, mirror3}
		uris = []string{primaryURI, mirror2, mirror3}
		if totalLen > 1 && spec.seed%2 == 0 {
			uris = append(uris, corruptMirror)
			fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{corruptMirror},
				TotalLength:  totalLen / 2,
				ContentSeed:  spec.contentSeed ^ 0xdeadbeef,
				AcceptRanges: true,
				ETag:         fmt.Sprintf(`"corrupt-%d"`, spec.seed),
			})
		}
	}

	fetcher.RegisterResource(sim.SimResource{
		URIs:               resURIs,
		TotalLength:        totalLen,
		UnknownLengthBytes: unknownBytes,
		ContentSeed:        spec.contentSeed,
		AcceptRanges:       spec.acceptRanges,
		ETag:               fmt.Sprintf(`"etag-%d-v1"`, spec.seed),
		LastModified:       "Wed, 01 Jul 2026 00:00:00 GMT",
		SuggestedFileName:  fmt.Sprintf("srv-%d.bin", spec.seed),
	})

	installWSFaultHook(fetcher, spec, primaryURI, mirror2, mirror3, corruptMirror, etagMutated)
	return uris, primaryURI, freshURI, etagMutated
}

func installWSFaultHook(
	fetcher *sim.SimRangeFetcher,
	spec wsSeedSpec,
	primaryURI, mirror2, mirror3, corruptMirror string,
	etagMutated *atomic.Bool,
) {
	var mu sync.Mutex
	attempts := make(map[string]int)
	stalledOnce := false
	slowTriggered := false

	nextAttempt := func(call sim.SimFetchCall) int {
		key := fmt.Sprintf("%d|%s|%d", call.Op, call.URI, call.Start)
		mu.Lock()
		attempts[key]++
		n := attempts[key]
		mu.Unlock()
		return n
	}

	fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		attempt := nextAttempt(call)
		switch spec.mode {
		case wsModeStorm:
			return evalWSStormFault(spec, call, attempt, &mu, &slowTriggered)
		case wsModeStallEvict:
			return evalWSStallFault(spec, call, &mu, &stalledOnce)
		case wsModeMultiMirror:
			return evalWSMultiMirrorFault(spec, call, attempt, primaryURI, mirror2, mirror3, corruptMirror)
		case wsModeHotSwap403:
			return evalWSHotSwapFault(spec, call, primaryURI)
		case wsModeETagMutate:
			return evalWSETagMutateFault(fetcher, spec, call, primaryURI, etagMutated)
		case wsModeNoRangeOrUnknown:
			return evalWSNoRangeFault(spec, call, attempt)
		default:
			return sim.SimFetchFault{}
		}
	})
}

func evalWSStormFault(
	spec wsSeedSpec,
	call sim.SimFetchCall,
	attempt int,
	mu *sync.Mutex,
	slowTriggered *bool,
) sim.SimFetchFault {
	h := dstMixHash(spec.seed, uint64(call.Start), dstHashString(call.URI)+uint64(call.Op))
	chunkSz := 256 << 10
	if spec.size < 256<<10 {
		chunkSz = 8 << 10
	}
	fault := sim.SimFetchFault{
		Latency:       time.Duration(1+h%5) * time.Millisecond,
		ReadChunkSize: chunkSz,
	}
	if call.Op == sim.FetchOpProbe {
		if attempt == 1 && h%5 == 0 {
			fault.HTTPStatus = 503
		}
		return fault
	}
	if attempt == 1 {
		return applyWSFirstAttemptStorm(spec, h, fault, mu, slowTriggered)
	}
	return fault
}

func applyWSFirstAttemptStorm(
	spec wsSeedSpec,
	h uint64,
	fault sim.SimFetchFault,
	mu *sync.Mutex,
	slowTriggered *bool,
) sim.SimFetchFault {
	switch h % 7 {
	case 0:
		fault.HTTPStatus = 429
		fault.RetryAfter = 25 * time.Millisecond
	case 1:
		fault.HTTPStatus = 503
	case 2:
		if spec.size >= 16<<10 {
			fault.HasResetAfter = true
			fault.ResetAfterBytes = int64((h>>8)%32768) + 1
		}
	case 3:
		if spec.size >= 1<<20 && spec.concurrency >= 4 {
			mu.Lock()
			triggerSlow := !*slowTriggered
			if triggerSlow {
				*slowTriggered = true
			}
			mu.Unlock()
			if triggerSlow {
				fault.BytesPerSecond = 2048
				fault.ReadChunkSize = 512
			}
		}
	}
	return fault
}

func evalWSStallFault(
	spec wsSeedSpec,
	call sim.SimFetchCall,
	mu *sync.Mutex,
	stalledOnce *bool,
) sim.SimFetchFault {
	if call.Op != sim.FetchOpRange {
		return sim.SimFetchFault{Latency: time.Millisecond}
	}
	mu.Lock()
	doStall := !*stalledOnce
	if doStall {
		*stalledOnce = true
	}
	mu.Unlock()
	if doStall {
		return sim.SimFetchFault{
			Latency:         time.Millisecond,
			ReadChunkSize:   64 << 10,
			HasStallAfter:   true,
			StallAfterBytes: int64(spec.seed%4096) + 1024,
			StallForever:    true,
		}
	}
	return sim.SimFetchFault{Latency: 2 * time.Millisecond, ReadChunkSize: 128 << 10}
}

func evalWSMultiMirrorFault(spec wsSeedSpec, call sim.SimFetchCall, attempt int, primaryURI, mirror2, mirror3, corruptMirror string) sim.SimFetchFault {
	if call.URI == corruptMirror {
		return sim.SimFetchFault{Latency: time.Millisecond}
	}
	if call.URI == primaryURI {
		switch spec.seed % 3 {
		case 0:
			return sim.SimFetchFault{HTTPStatus: 404}
		case 1:
			return sim.SimFetchFault{HTTPStatus: 403}
		default:
			if call.Op == sim.FetchOpRange {
				return sim.SimFetchFault{HasResetAfter: true, ResetAfterBytes: 4096}
			}
			return sim.SimFetchFault{HTTPStatus: 503}
		}
	}
	if call.URI == mirror2 {
		if call.Op == sim.FetchOpProbe {
			return sim.SimFetchFault{Latency: 15 * time.Millisecond}
		}
		if attempt == 1 && call.Op == sim.FetchOpRange {
			return sim.SimFetchFault{HTTPStatus: 503}
		}
		return sim.SimFetchFault{Latency: 5 * time.Millisecond, BytesPerSecond: 256 << 10, ReadChunkSize: 64 << 10}
	}
	if call.URI == mirror3 && call.Op == sim.FetchOpProbe {
		return sim.SimFetchFault{Latency: 2 * time.Millisecond}
	}
	return sim.SimFetchFault{Latency: 2 * time.Millisecond, ReadChunkSize: 128 << 10}
}

func evalWSHotSwapFault(spec wsSeedSpec, call sim.SimFetchCall, primaryURI string) sim.SimFetchFault {
	if call.URI != primaryURI {
		return sim.SimFetchFault{Latency: time.Millisecond, ReadChunkSize: 128 << 10}
	}
	if call.Op == sim.FetchOpProbe {
		if spec.seed%2 == 0 {
			return sim.SimFetchFault{Latency: time.Millisecond}
		}
		return sim.SimFetchFault{HTTPStatus: 403}
	}
	if call.Start == 0 && spec.seed%2 == 0 {
		return sim.SimFetchFault{
			Latency:         time.Millisecond,
			ReadChunkSize:   64 << 10,
			HasResetAfter:   true,
			ResetAfterBytes: min(spec.size/4, 256<<10),
		}
	}
	return sim.SimFetchFault{HTTPStatus: 403}
}

func evalWSETagMutateFault(
	fetcher *sim.SimRangeFetcher,
	spec wsSeedSpec,
	call sim.SimFetchCall,
	primaryURI string,
	etagMutated *atomic.Bool,
) sim.SimFetchFault {
	if call.Op == sim.FetchOpProbe {
		return sim.SimFetchFault{Latency: time.Millisecond}
	}
	if !etagMutated.Swap(true) {
		fetcher.MutateETag(primaryURI, fmt.Sprintf(`"etag-%d-v2"`, spec.seed))
		return sim.SimFetchFault{
			Latency:         5 * time.Millisecond,
			ReadChunkSize:   64 << 10,
			HasResetAfter:   true,
			ResetAfterBytes: min(spec.size/4, 128<<10),
		}
	}
	return sim.SimFetchFault{Latency: time.Millisecond, ReadChunkSize: 128 << 10}
}

func evalWSNoRangeFault(spec wsSeedSpec, call sim.SimFetchCall, attempt int) sim.SimFetchFault {
	if call.Op == sim.FetchOpRange && attempt == 1 && spec.size >= 8<<10 {
		return sim.SimFetchFault{
			Latency:         time.Millisecond,
			ReadChunkSize:   16 << 10,
			HasResetAfter:   true,
			ResetAfterBytes: spec.size / 3,
		}
	}
	return sim.SimFetchFault{Latency: time.Millisecond, ReadChunkSize: 32 << 10}
}

func driveWSHotSwap403(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk ports.Clock,
	fetcher *sim.SimRangeFetcher,
	id task.TaskID,
	primaryURI, freshURI string,
) {
	t.Helper()
	errored := dstWaitTask(t, dstSuiteWorkStealing, seed, ctx, eng, clk, id, 20*time.Millisecond, 1000, func(tk *task.Task) bool {
		return tk.State == task.StateError || tk.State == task.StateCompleted
	})
	if errored.State == task.StateCompleted {
		return
	}
	if !fetcher.RegisterAlias(freshURI, primaryURI) {
		dstFailf(t, dstSuiteWorkStealing, seed, "RegisterAlias(%s, %s) failed", freshURI, primaryURI)
	}
	if err := eng.Tasks().UpdateURIs(ctx, id, []string{freshURI}); err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "UpdateURIs hot-swap failed: %v", err)
	}
	if err := eng.Tasks().Resume(ctx, id); err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "Resume after hot-swap failed: %v", err)
	}
}

func verifyWSOutcome(
	t *testing.T,
	spec wsSeedSpec,
	sfs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	outName string,
	finalTask *task.Task,
	etagMutated *atomic.Bool,
	tr *dstTranscript,
) {
	t.Helper()
	dest := mustDest(t, outName, spec.flavor)
	partDest, err := dest.WithSuffix(".part")
	if err != nil {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "WithSuffix: %v", err)
	}

	if spec.mode == wsModeETagMutate {
		verifyWSETagAborted(t, spec, sfs, targetDir, dest, finalTask, etagMutated, tr)
		return
	}

	if finalTask.State != task.StateCompleted {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "final state = %s (kind=%s msg=%q), want completed",
			finalTask.State, finalTask.ErrorKind, finalTask.ErrorMessage)
	}
	if finalTask.Progress.CompletedLength != spec.size {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "CompletedLength = %d, want %d", finalTask.Progress.CompletedLength, spec.size)
	}
	if len(finalTask.Files) != 1 || finalTask.Files[0].Length != spec.size {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "Files = %+v, want 1 file with Length=%d", finalTask.Files, spec.size)
	}
	assertWSExactSegments(t, spec, finalTask)

	if dstFileExistsIn(sfs, tempDir, partDest) {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "leftover .part file %s after completion", partDest)
	}
	gotHash, err := sfs.SHA256FileDurable(targetDir, dest)
	if err != nil {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "SHA256FileDurable(%s): %v", dest, err)
	}
	wantHash := sim.DeterministicSHA256(spec.contentSeed, spec.size)
	if gotHash != wantHash {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "SHA-256 mismatch: got %x, want %x (size=%d)", gotHash, wantHash, spec.size)
	}
	tr.recordString("outcome", "completed")
	tr.recordTaskSummary("final", finalTask)
	tr.recordBytes("sha256", gotHash[:])
}

func verifyWSETagAborted(
	t *testing.T,
	spec wsSeedSpec,
	sfs *sim.SimScopedFS,
	targetDir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	finalTask *task.Task,
	etagMutated *atomic.Bool,
	tr *dstTranscript,
) {
	t.Helper()
	if !etagMutated.Load() {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "ETag mutation was never triggered")
	}
	if finalTask.State != task.StateError {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "ETag mutation must abort with StateError, got %s", finalTask.State)
	}
	if finalTask.ErrorKind == task.ErrorNone || !finalTask.ErrorKind.IsValid() {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "ETag mutation ErrorKind = %s, want valid non-none ErrorKind", finalTask.ErrorKind)
	}
	if dstFileExistsIn(sfs, targetDir, dest) {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "ETag mutation delivered stitched target file %s", dest)
	}
	tr.recordString("outcome", "etag-aborted")
	tr.recordString("state", finalTask.State.String())
	tr.recordString("errkind", finalTask.ErrorKind.String())
	tr.recordBool("targetExists", false)
}

func assertWSExactSegments(t *testing.T, spec wsSeedSpec, finalTask *task.Task) {
	t.Helper()
	if spec.size == 0 {
		if !finalTask.Progress.Segments.IsEmpty() {
			dstFailf(t, dstSuiteWorkStealing, spec.seed, "0-byte task has non-empty segments %v", finalTask.Progress.Segments.Ranges())
		}
		return
	}
	if ranges := finalTask.Progress.Segments.Ranges(); len(ranges) != 1 || ranges[0].Start != 0 || ranges[0].End != spec.size {
		dstFailf(t, dstSuiteWorkStealing, spec.seed, "IntervalSet = %v, want single exact range [0, %d)", ranges, spec.size)
	}
}

func verifyVirtual10GiBMathAndRange(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	fetcher *sim.SimRangeFetcher,
	contentSeed uint64,
	tr *dstTranscript,
) {
	t.Helper()
	const tenGiB int64 = 10 << 30
	uri := fmt.Sprintf("https://virtual10g.dst.test/iso-%d.bin", seed)
	fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		TotalLength:  tenGiB,
		ContentSeed:  contentSeed,
		AcceptRanges: true,
		ETag:         `"v10g"`,
	})

	meta, err := fetcher.Probe(ctx, []string{uri}, ports.FetchOptions{})
	if err != nil || meta.ContentLength != tenGiB || !meta.AcceptRanges {
		dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB Probe failed: meta=%+v err=%v", meta, err)
	}

	probes := [][2]int64{{0, 4096}, {(tenGiB / 2) &^ 4095, ((tenGiB / 2) &^ 4095) + 4096}, {tenGiB - 4096, tenGiB}}
	set := interval.Empty()
	for _, r := range probes {
		rc, fetchErr := fetcher.FetchRange(ctx, uri, r[0], r[1], ports.FetchOptions{ExpectedETag: `"v10g"`})
		if fetchErr != nil {
			dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB FetchRange[%d,%d): %v", r[0], r[1], fetchErr)
		}
		buf, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil || int64(len(buf)) != r[1]-r[0] {
			dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB ReadAll[%d,%d): len=%d err=%v", r[0], r[1], len(buf), readErr)
		}
		if badOff, ok := sim.VerifyDeterministicBytes(contentSeed, r[0], buf); !ok {
			dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB deterministic byte mismatch at %d", badOff)
		}
		set, err = set.Add(r[0], r[1])
		if err != nil {
			dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB IntervalSet.Add: %v", err)
		}
	}

	fullSet, err := interval.Empty().Add(0, tenGiB/2)
	if err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB fullSet.Add: %v", err)
	}
	missing := fullSet.Missing(tenGiB)
	if len(missing) != 1 || missing[0].Start != tenGiB/2 || missing[0].End != tenGiB {
		dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB Missing = %v", missing)
	}
	fullSet, err = fullSet.Add(missing[0].Start, missing[0].End)
	if err != nil || !fullSet.ContainsRange(0, tenGiB) || fullSet.TotalCovered() != tenGiB {
		dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB full cover failed: err=%v covered=%d", err, fullSet.TotalCovered())
	}
	bfHex, pieceLen, numPieces := interval.ProjectBitfield(tenGiB, fullSet)
	if numPieces <= 0 || numPieces > 4096 || pieceLen <= 0 || bfHex == "" {
		dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB ProjectBitfield invalid: pieceLen=%d numPieces=%d", pieceLen, numPieces)
	}
	rawBF, err := hex.DecodeString(bfHex)
	if err != nil || len(rawBF) == 0 {
		dstFailf(t, dstSuiteWorkStealing, seed, "10 GiB bitfield decode failed: %v", err)
	}
	tr.recordInt64("v10g.pieceLen", pieceLen)
	tr.recordInt64("v10g.numPieces", int64(numPieces))
	tr.recordInt64("v10g.probedCovered", set.TotalCovered())
}

func verifyHighFanout64WorkerSteal(
	t *testing.T,
	seed uint64,
	ctx context.Context,
	spec wsSeedSpec,
	clk *sim.SynctestClock,
	rng *sim.SeededRand,
	tr *dstTranscript,
) {
	t.Helper()
	const payloadSize int64 = (512 << 10) + 137
	sfs := sim.NewSimScopedFSWithClock(spec.flavor, clk)
	_, dir := dstDirsForFlavor(t, spec.flavor)
	if err := sfs.EnsureRoot(dir, 0o755); err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "highFanout64 EnsureRoot: %v", err)
	}
	fetcher := sim.NewSimRangeFetcher(clk, rng.Derive(1))
	uri := fmt.Sprintf("https://fanout64.dst.test/f-%d.bin", seed)
	fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		TotalLength:  payloadSize,
		ContentSeed:  spec.contentSeed ^ 0x6464,
		AcceptRanges: true,
		ETag:         `"fanout64"`,
	})
	fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op == sim.FetchOpProbe {
			return sim.SimFetchFault{Latency: time.Millisecond}
		}
		return sim.SimFetchFault{
			Latency:        2 * time.Millisecond,
			BytesPerSecond: 64 << 10,
			ReadChunkSize:  2 << 10,
		}
	})

	budget := sim.NewSimBufferBudget(2 << 20)
	sf := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
		Budget:          budget,
		Clock:           clk,
		Rand:            rng.Derive(2),
		OutOfOrderFlush: true,
	})
	rsEng, err := rangesteal.New(rangesteal.Config{
		Fetcher:           fetcher,
		SinkFactory:       sf,
		FS:                sfs,
		Clock:             clk,
		ReadBufferSize:    4 << 10,
		MaxConnectionsCap: 64,
	})
	if err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "rangesteal.New(fanout64): %v", err)
	}

	eff, err := option.Resolve(
		option.TaskOptions{}, option.CategoryOptions{},
		option.DomainOptions{}, option.DefaultGlobalOptions(),
	)
	if err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "option.Resolve: %v", err)
	}
	eff.Split = 64
	eff.MaxConnectionPerServer = 64
	eff.MinSplitSize = dstMustByteSize(t, 4<<10)

	dest := mustDest(t, "fanout64.bin", spec.flavor)
	tk := &task.Task{
		ID:        task.TaskID(seed + 1),
		Protocol:  task.ProtocolHTTP,
		State:     task.StateResolving,
		Name:      "fanout64.bin",
		URIs:      []string{uri},
		TargetDir: dir,
		Files:     []task.TaskFile{{Index: 0, RelPath: dest, Length: payloadSize, Selected: true}},
	}
	doneCh := make(chan error, 1)
	cb := &wsFanoutCallbacks{doneCh: doneCh}
	sess, err := rsEng.Start(ctx, tk, eff, cb)
	if err != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "rangesteal.Start(fanout64): %v", err)
	}
	if runErr := <-doneCh; runErr != nil {
		dstFailf(t, dstSuiteWorkStealing, seed, "fanout64 session failed: %v", runErr)
	}
	snap, _ := sess.Snapshot()
	if snap.CompletedLength != payloadSize || !snap.Segments.ContainsRange(0, payloadSize) {
		dstFailf(t, dstSuiteWorkStealing, seed, "fanout64 segments incomplete: %v", snap.Segments.Ranges())
	}
	partDest, _ := dest.WithSuffix(".part")
	gotHash, err := sfs.SHA256FileDurable(dir, partDest)
	if err != nil || gotHash != sim.DeterministicSHA256(spec.contentSeed^0x6464, payloadSize) {
		dstFailf(t, dstSuiteWorkStealing, seed, "fanout64 SHA-256 mismatch: err=%v", err)
	}
	dstAssertCleanResources(t, dstSuiteWorkStealing, seed, sfs, fetcher, sf, budget)
	tr.recordBytes("fanout64.sha256", gotHash[:])
}

type wsFanoutCallbacks struct {
	doneCh chan error
}

func (*wsFanoutCallbacks) OnMetadataResolved(context.Context, ports.ResolvedMetadata) error {
	return nil
}
func (*wsFanoutCallbacks) OnProgress(task.TaskProgress, task.TaskLiveMetrics) {}
func (*wsFanoutCallbacks) OnStateHint(task.TaskStateKind)                     {}
func (c *wsFanoutCallbacks) OnCompleted()                                     { c.doneCh <- nil }
func (c *wsFanoutCallbacks) OnError(_ task.ErrorKind, err error)              { c.doneCh <- err }
