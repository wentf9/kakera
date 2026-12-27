package sim_test

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

const (
	dstEnvSingleSeed     = "KAKERA_DST_SEED"
	dstEnvSeedCount      = "KAKERA_DST_SEEDS"
	dstDefaultSeedCount  = 64
	dstReplayEveryNSeeds = 250
	dstReplayFirstNSeeds = 16

	dstSaltWorkStealing uint64 = 0x1001a11ce5eeda01
	dstSaltCrashRecov   uint64 = 0x2002c0a545eeda02
	dstSaltBackpressure uint64 = 0x3003bacc95eeda03
	dstSaltFinalizer    uint64 = 0x4004f1aa15eeda04
	dstSaltScheduler    uint64 = 0x50055c4ed5eeda05
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type dstSeedPlan struct {
	seeds      []uint64
	singleMode bool
}

func loadDSTSeedPlan(t *testing.T) dstSeedPlan {
	t.Helper()
	if raw := strings.TrimSpace(os.Getenv(dstEnvSingleSeed)); raw != "" {
		seed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid %s=%q: %v", dstEnvSingleSeed, raw, err)
		}
		return dstSeedPlan{
			seeds:      []uint64{seed},
			singleMode: true,
		}
	}
	count := dstDefaultSeedCount
	if raw := strings.TrimSpace(os.Getenv(dstEnvSeedCount)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid %s=%q (want positive integer): %v", dstEnvSeedCount, raw, err)
		}
		count = n
	}
	seeds := make([]uint64, count)
	for i := range count {
		seeds[i] = uint64(i)
	}
	return dstSeedPlan{seeds: seeds}
}

func shouldVerifyDSTReplay(plan dstSeedPlan, seed uint64) bool {
	if plan.singleMode {
		return true
	}
	return seed < dstReplayFirstNSeeds || seed%dstReplayEveryNSeeds == 0
}

type dstSeedRunner func(t *testing.T, seed uint64) [32]byte

func runDSTSuite(t *testing.T, suiteName string, runOne dstSeedRunner) {
	t.Helper()
	plan := loadDSTSeedPlan(t)
	if plan.singleMode {
		runDSTSeedWithOptionalReplay(t, suiteName, plan.seeds[0], true, runOne)
		return
	}

	shards := min(max(runtime.GOMAXPROCS(0), 1), len(plan.seeds))
	for shardIdx := range shards {
		start := shardIdx * len(plan.seeds) / shards
		end := (shardIdx + 1) * len(plan.seeds) / shards
		shardSeeds := plan.seeds[start:end]
		t.Run(fmt.Sprintf("shard-%02d", shardIdx), func(t *testing.T) {
			t.Parallel()
			for _, seed := range shardSeeds {
				runDSTSeedWithOptionalReplay(t, suiteName, seed, shouldVerifyDSTReplay(plan, seed), runOne)
			}
		})
	}
}

func runDSTSeedWithOptionalReplay(
	t *testing.T,
	suiteName string,
	seed uint64,
	verifyReplay bool,
	runOne dstSeedRunner,
) {
	t.Helper()
	var d1 [32]byte
	synctest.Test(t, func(t *testing.T) {
		d1 = runOne(t, seed)
	})
	if !verifyReplay || t.Failed() {
		return
	}
	var d2 [32]byte
	synctest.Test(t, func(t *testing.T) {
		d2 = runOne(t, seed)
	})
	if d1 != d2 {
		t.Fatalf("%s seed=%d transcript replay nondeterminism: run1=%x != run2=%x\nrepro: %s=%d go test -race -count=1 -run ^%s$ ./internal/sim",
			suiteName, seed, d1, d2, dstEnvSingleSeed, seed, suiteName)
	}
}

func dstFailf(t *testing.T, suiteName string, seed uint64, format string, args ...any) {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	t.Fatalf("[%s seed=%d] %s\nrepro: %s=%d go test -race -count=1 -run ^%s$ ./internal/sim",
		suiteName, seed, msg, dstEnvSingleSeed, seed, suiteName)
}

type dstTranscript struct {
	h hash.Hash
}

func newDSTTranscript(suite string, seed uint64) *dstTranscript {
	tr := &dstTranscript{h: sha256.New()}
	tr.recordString("suite", suite)
	tr.recordUint64("seed", seed)
	return tr
}

func (tr *dstTranscript) recordString(key, val string) {
	tr.writeField(key, []byte(val))
}

func (tr *dstTranscript) recordBool(key string, val bool) {
	if val {
		tr.writeField(key, []byte{1})
		return
	}
	tr.writeField(key, []byte{0})
}

func (tr *dstTranscript) recordInt64(key string, val int64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(val))
	tr.writeField(key, buf[:])
}

func (tr *dstTranscript) recordUint64(key string, val uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], val)
	tr.writeField(key, buf[:])
}

func (tr *dstTranscript) recordBytes(key string, val []byte) {
	tr.writeField(key, val)
}

func (tr *dstTranscript) recordTaskSummary(label string, tk *task.Task) {
	if tk == nil {
		tr.recordString(label+".nil", "true")
		return
	}
	tr.recordString(label+".state", tk.State.String())
	tr.recordString(label+".phase", string(tk.FinalizingPhase))
	tr.recordString(label+".errkind", tk.ErrorKind.String())
	tr.recordInt64(label+".total", tk.Progress.TotalLength)
	tr.recordInt64(label+".completed", tk.Progress.CompletedLength)
	tr.recordInt64(label+".covered", tk.Progress.Segments.TotalCovered())
	tr.recordInt64(label+".segcount", int64(len(tk.Progress.Segments.Ranges())))
	for i, r := range tk.Progress.Segments.Ranges() {
		tr.recordInt64(fmt.Sprintf("%s.seg.%d.s", label, i), r.Start)
		tr.recordInt64(fmt.Sprintf("%s.seg.%d.e", label, i), r.End)
	}
	tr.recordInt64(label+".files", int64(len(tk.Files)))
	for i, f := range tk.Files {
		tr.recordString(fmt.Sprintf("%s.file.%d.path", label, i), f.RelPath.SlashPath())
		tr.recordInt64(fmt.Sprintf("%s.file.%d.len", label, i), f.Length)
	}
}

func (tr *dstTranscript) writeField(key string, val []byte) {
	var lenBuf [8]byte
	binary.LittleEndian.PutUint32(lenBuf[0:4], uint32(len(key)))
	binary.LittleEndian.PutUint32(lenBuf[4:8], uint32(len(val)))
	_, _ = tr.h.Write(lenBuf[:])
	_, _ = tr.h.Write([]byte(key))
	_, _ = tr.h.Write(val)
}

func (tr *dstTranscript) sum() [32]byte {
	var out [32]byte
	tr.h.Sum(out[:0])
	return out
}

func dstBaseTime(seed uint64) time.Time {
	offsetSec := int64(seed % 86400)
	return time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(offsetSec) * time.Second)
}

func dstPickFlavor(rng *sim.SeededRand) pathalg.LocalPathFlavor {
	if rng.Chance(0.40) {
		return pathalg.LocalPathFlavorWindows
	}
	return pathalg.LocalPathFlavorPOSIX
}

func dstDirsForFlavor(t *testing.T, flavor pathalg.LocalPathFlavor) (tempDir, targetDir pathalg.LocalDir) {
	t.Helper()
	if flavor == pathalg.LocalPathFlavorWindows {
		return mustDir(t, `C:\DST\Temp`, flavor), mustDir(t, `D:\DST\Downloads`, flavor)
	}
	return mustDir(t, "/dst/temp", flavor), mustDir(t, "/dst/downloads", flavor)
}

func dstMustRate(t *testing.T, bps int64) option.ByteRate {
	t.Helper()
	r, err := option.NewByteRate(bps)
	if err != nil {
		t.Fatalf("NewByteRate(%d): %v", bps, err)
	}
	return r
}

func dstMustByteSize(t *testing.T, n int64) option.ByteSize {
	t.Helper()
	s, err := option.NewByteSize(n)
	if err != nil {
		t.Fatalf("NewByteSize(%d): %v", n, err)
	}
	return s
}

func dstMustDuration(t *testing.T, d time.Duration) algebraic.Duration {
	t.Helper()
	return algebraic.FromStdDuration(d)
}

func dstGlobalOptsWith(fn func(*option.GlobalOptions)) option.GlobalOptions {
	g := option.DefaultGlobalOptions()
	if fn != nil {
		fn(&g)
	}
	return g
}

func dstChecksumFor(t *testing.T, algo string, contentSeed uint64, total int64) option.Checksum {
	t.Helper()
	var sumHex string
	switch algo {
	case "sha-256":
		sum := sim.DeterministicSHA256(contentSeed, total)
		sumHex = hex.EncodeToString(sum[:])
	case "md5":
		h := md5.New()
		dstHashDeterministic(h, contentSeed, total)
		sumHex = hex.EncodeToString(h.Sum(nil))
	case "sha-1":
		h := sha1.New()
		dstHashDeterministic(h, contentSeed, total)
		sumHex = hex.EncodeToString(h.Sum(nil))
	default:
		t.Fatalf("unsupported checksum algo %q", algo)
	}
	cs, err := option.ParseChecksum(algo + "=" + sumHex)
	if err != nil {
		t.Fatalf("ParseChecksum(%s): %v", algo, err)
	}
	return cs
}

func dstHashDeterministic(h hash.Hash, contentSeed uint64, total int64) {
	if total <= 0 {
		return
	}
	var buf [32 * 1024]byte
	var off int64
	for off < total {
		n := int(min(int64(len(buf)), total-off))
		sim.FillDeterministic(contentSeed, off, buf[:n])
		_, _ = h.Write(buf[:n])
		off += int64(n)
	}
}

func dstWaitTask(
	t *testing.T,
	suite string,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk ports.Clock,
	id task.TaskID,
	step time.Duration,
	maxSteps int,
	pred func(*task.Task) bool,
) *task.Task {
	t.Helper()
	for range maxSteps {
		tk, err := eng.Tasks().Get(ctx, id)
		if err == nil && pred(tk) {
			return tk
		}
		if slErr := clk.Sleep(ctx, step); slErr != nil {
			dstFailf(t, suite, seed, "wait task %s sleep failed: %v", id, slErr)
		}
	}
	tk, err := eng.Tasks().Get(ctx, id)
	dstFailf(t, suite, seed, "timed out waiting for task %s (last=%+v err=%v)", id, tk, err)
	return nil
}

func dstWaitTerminal(
	t *testing.T,
	suite string,
	seed uint64,
	ctx context.Context,
	eng *engine.Engine,
	clk ports.Clock,
	id task.TaskID,
) *task.Task {
	t.Helper()
	return dstWaitTask(t, suite, seed, ctx, eng, clk, id, 50*time.Millisecond, 6000, func(tk *task.Task) bool {
		return tk.State.IsTerminal()
	})
}

func dstAssertCleanResources(
	t *testing.T,
	suite string,
	seed uint64,
	sfs *sim.SimScopedFS,
	fetcher *sim.SimRangeFetcher,
	sinkFactory *sim.SimDiskSinkFactory,
	budget *sim.SimBufferBudget,
) {
	t.Helper()
	if handles := sfs.OpenHandleCount(); handles != 0 {
		dstFailf(t, suite, seed, "leaked FS handles after Close: %d", handles)
	}
	if fetcher != nil {
		if streams := fetcher.OpenStreamCount(); streams != 0 {
			dstFailf(t, suite, seed, "leaked fetcher streams after Close: %d", streams)
		}
	}
	if sinkFactory != nil {
		if active := sinkFactory.ActiveSinkCount(); active != 0 {
			dstFailf(t, suite, seed, "leaked active disk sinks after Close: %d", active)
		}
	}
	if budget != nil {
		if cur := budget.CurrentBufferedBytes(); cur != 0 {
			dstFailf(t, suite, seed, "leaked buffered bytes after Close: %d", cur)
		}
		if peak, lim := budget.PeakBufferedBytes(), budget.Limit(); peak > lim {
			dstFailf(t, suite, seed, "buffer ceiling violated: peak=%d > limit=%d", peak, lim)
		}
	}
}

func dstAssertClosedFailClosed(t *testing.T, suite string, seed uint64, ctx context.Context, eng *engine.Engine) {
	t.Helper()
	if _, err := eng.Stats().GlobalStat(ctx); !errors.Is(err, engine.ErrEngineClosed) {
		dstFailf(t, suite, seed, "GlobalStat after Close = %v, want ErrEngineClosed", err)
	}
}

func dstMixHash(a, b, c uint64) uint64 {
	x := a ^ (b * 0x9e3779b97f4a7c15) ^ (c * 0xbf58476d1ce4e5b9)
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func dstHashString(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

func dstFileExistsIn(sfs *sim.SimScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) bool {
	return sfs.FileExists(dir, dest)
}

func dstRemoveFileIfPresent(sfs *sim.SimScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		if rmErr := root.Remove(dest); rmErr != nil && !errors.Is(rmErr, ports.ErrNotFound) {
			return rmErr
		}
		return nil
	})
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func TestDST_TranscriptReplayDeterminism(t *testing.T) {
	plan := loadDSTSeedPlan(t)
	var seeds []uint64
	if plan.singleMode {
		seeds = plan.seeds
	} else {
		seeds = []uint64{0, 1, 2, 3, 4, 5, 7, 13, 42, 100, 250, 504}
	}

	suites := []struct {
		name string
		fn   dstSeedRunner
	}{
		{name: "WorkStealing", fn: runDSTWorkStealingSeed},
		{name: "CrashRecovery", fn: runDSTCrashRecoverySeed},
		{name: "Backpressure", fn: runDSTBackpressureSeed},
		{name: "FinalizerCrash", fn: runDSTFinalizerCrashSeed},
		{name: "SchedulerShutdown", fn: runDSTSchedulerShutdownSeed},
	}

	for _, sc := range suites {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			for _, seed := range seeds {
				runDSTSeedWithOptionalReplay(t, "TestDST_TranscriptReplayDeterminism/"+sc.name, seed, true, sc.fn)
			}
		})
	}
}
