package sim_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func mustDir(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q, %s): %v", raw, flavor, err)
	}
	return d
}

func mustDest(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q, %s): %v", raw, flavor, err)
	}
	return d
}

func TestSim_SeededRandDeterminism(t *testing.T) {
	defer goleak.VerifyNone(t)

	r1 := sim.NewSeededRand(42)
	r2 := sim.NewSeededRand(42)
	if r1.Seed() != 42 {
		t.Fatalf("Seed() = %d, want 42", r1.Seed())
	}

	b1, b2 := make([]byte, 37), make([]byte, 37)
	if n, err := io.ReadFull(r1, b1); err != nil || n != len(b1) {
		t.Fatalf("ReadFull r1: n=%d err=%v", n, err)
	}
	if n, err := io.ReadFull(r2, b2); err != nil || n != len(b2) {
		t.Fatalf("ReadFull r2: n=%d err=%v", n, err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("SeededRand.Read is not deterministic")
	}
	assertRandHelpersEqual(t, r1, r2)
	if !slices.Equal(r1.Perm(12), r2.Perm(12)) {
		t.Fatalf("Perm mismatch for same seed")
	}
	if r1.Derive(99).Uint64() != r2.Derive(99).Uint64() {
		t.Fatalf("Derive mismatch for same seed")
	}
	if r1.Chance(0) || !r1.Chance(1) {
		t.Fatalf("Chance boundary values failed")
	}
}

func assertRandHelpersEqual(t *testing.T, r1, r2 *sim.SeededRand) {
	t.Helper()
	for range 16 {
		if r1.IntN(1000) != r2.IntN(1000) ||
			r1.Int64N(1<<40) != r2.Int64N(1<<40) ||
			r1.Float64() != r2.Float64() ||
			r1.Bool() != r2.Bool() ||
			r1.Chance(0.37) != r2.Chance(0.37) ||
			r1.DurationRange(time.Millisecond, time.Second) != r2.DurationRange(time.Millisecond, time.Second) {
			t.Fatalf("SeededRand helper mismatch for same seed")
		}
	}
}

func TestSim_DeterministicContentGenerator(t *testing.T) {
	defer goleak.VerifyNone(t)

	const seed uint64 = 0xdeadbeef12345678
	for _, off := range []int64{0, 1, 3, 7, 8, 13, 4095, (10 << 30) - 29} {
		buf := make([]byte, 29)
		sim.FillDeterministic(seed, off, buf)
		for i, got := range buf {
			if want := sim.DeterministicByteAt(seed, off+int64(i)); got != want {
				t.Fatalf("offset %d: FillDeterministic=%#x != DeterministicByteAt=%#x", off+int64(i), got, want)
			}
		}
		if badOff, ok := sim.VerifyDeterministicBytes(seed, off, buf); !ok {
			t.Fatalf("VerifyDeterministicBytes failed at %d", badOff)
		}
		buf[11] ^= 0xff
		if badOff, ok := sim.VerifyDeterministicBytes(seed, off, buf); ok || badOff != off+11 {
			t.Fatalf("VerifyDeterministicBytes corruption check got (%d, %v), want (%d, false)", badOff, ok, off+11)
		}
	}

	const total int64 = 150_003
	full := make([]byte, total)
	sim.FillDeterministic(seed, 0, full)
	if got, want := sim.DeterministicSHA256(seed, total), sha256.Sum256(full); got != want {
		t.Fatalf("DeterministicSHA256 mismatch: got %x, want %x", got, want)
	}
	if got, want := sim.DeterministicSHA256(seed, 0), sha256.Sum256(nil); got != want {
		t.Fatalf("DeterministicSHA256(0) mismatch")
	}
}

func TestSim_SynctestClockVirtualTimeAndSnowflake(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		base := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(base)
		if clk.IsManual() || !clk.Now().Equal(base) {
			t.Fatalf("unexpected synctest clock init: manual=%v now=%v", clk.IsManual(), clk.Now())
		}

		gen := task.NewTaskIDGenerator()
		id1, err := gen.Next(clk.Now(), sim.NewSeededRand(7))
		if err != nil || !id1.IsValid() {
			t.Fatalf("TaskIDGenerator.Next failed: id=%v err=%v", id1, err)
		}

		if err := clk.Sleep(t.Context(), 2*time.Hour); err != nil {
			t.Fatalf("Sleep(2h): %v", err)
		}
		if clk.Since(base) != 2*time.Hour {
			t.Fatalf("Since(base) = %v, want 2h", clk.Since(base))
		}

		tm := clk.NewTimer(30 * time.Minute)
		defer tm.Stop()
		if firedAt := <-tm.C(); !firedAt.Equal(base.Add(150 * time.Minute)) {
			t.Fatalf("timer firedAt = %v", firedAt)
		}
		tm.Reset(10 * time.Minute)
		if !tm.Stop() || tm.Stop() {
			t.Fatalf("unexpected Stop() return sequence")
		}
	})
}

func TestSim_SynctestClockCancelableSleep(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		cancelCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		err := conc.RunWait(t.Context(), func(_ context.Context, n *conc.Nursery) error {
			if goErr := n.Go(func(c context.Context) error {
				if slErr := clk.Sleep(c, 5*time.Second); slErr != nil {
					return slErr
				}
				cancel()
				return nil
			}); goErr != nil {
				return goErr
			}
			if sleepErr := clk.Sleep(cancelCtx, 10*time.Hour); !errors.Is(sleepErr, context.Canceled) {
				t.Errorf("Sleep error = %v, want context.Canceled", sleepErr)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunWait: %v", err)
		}
	})
}

func TestSim_ManualClockDeterministicOrdering(t *testing.T) {
	defer goleak.VerifyNone(t)

	base := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	clk := sim.NewManualClock(base)
	if !clk.IsManual() {
		t.Fatalf("expected manual mode clock")
	}

	t1 := clk.NewTimer(10 * time.Second)
	t2 := clk.NewTimer(10 * time.Second)
	t3 := clk.NewTimer(5 * time.Second)
	if !t3.Reset(15*time.Second) || !t2.Stop() || clk.PendingTimers() != 2 {
		t.Fatalf("unexpected timer state: pending=%d", clk.PendingTimers())
	}

	delta, ok := clk.AdvanceNext()
	if !ok || delta != 10*time.Second {
		t.Fatalf("AdvanceNext = (%v, %v), want (10s, true)", delta, ok)
	}
	select {
	case got := <-t1.C():
		if !got.Equal(base.Add(10 * time.Second)) {
			t.Fatalf("t1 fired at %v", got)
		}
	default:
		t.Fatalf("expected t1 to have fired")
	}

	err := conc.RunWait(t.Context(), func(ctx context.Context, n *conc.Nursery) error {
		sleepCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if goErr := n.Go(func(_ context.Context) error {
			if slErr := clk.Sleep(sleepCtx, time.Hour); !errors.Is(slErr, context.Canceled) {
				t.Errorf("manual Sleep err = %v, want context.Canceled", slErr)
			}
			return nil
		}); goErr != nil {
			return goErr
		}
		if waitErr := clk.WaitForPendingTimers(ctx, 2); waitErr != nil {
			return waitErr
		}
		cancel()
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	t3.Stop()
	if clk.PendingTimers() != 0 {
		t.Fatalf("PendingTimers after cleanup = %d, want 0", clk.PendingTimers())
	}
}

func TestSim_ScopedFSFlavorsVolumesAndSymlinks(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, tc := range []struct {
		name   string
		flavor pathalg.LocalPathFlavor
		dirA   string
		dirB   string
		file   string
	}{
		{name: "posix", flavor: pathalg.LocalPathFlavorPOSIX, dirA: "/tmp/kakera", dirB: "/mnt/nas", file: "sub/movie:1.part"},
		{name: "windows", flavor: pathalg.LocalPathFlavorWindows, dirA: `C:\Temp\Kakera`, dirB: `D:\Downloads`, file: `sub\movie.part`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runScopedFSFlavorCheck(t, tc.flavor, tc.dirA, tc.dirB, tc.file)
		})
	}
}

func runScopedFSFlavorCheck(t *testing.T, flavor pathalg.LocalPathFlavor, rawA, rawB, rawFile string) {
	t.Helper()
	sfs := sim.NewSimScopedFS(flavor)
	dirA := mustDir(t, rawA, flavor)
	dirB := mustDir(t, rawB, flavor)
	dest := mustDest(t, rawFile, flavor)

	if err := sfs.EnsureRoot(dirA, 0o755); err != nil {
		t.Fatalf("EnsureRoot(dirA): %v", err)
	}
	if err := sfs.EnsureRoot(dirA, 0o755); err != nil {
		t.Fatalf("EnsureRoot idempotent failed: %v", err)
	}
	if err := sfs.EnsureRoot(dirB, 0o755); err != nil {
		t.Fatalf("EnsureRoot(dirB): %v", err)
	}
	assertFlavorMismatchAndExpired(t, sfs, flavor, dirA, dest)
	assertSymlinkEscapeAndRename(t, sfs, flavor, dirA, dirB, dest)
}

func assertFlavorMismatchAndExpired(t *testing.T, sfs *sim.SimScopedFS, flavor pathalg.LocalPathFlavor, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) {
	t.Helper()
	otherFlavor := pathalg.LocalPathFlavorWindows
	otherRaw := `C:\Other`
	if flavor == pathalg.LocalPathFlavorWindows {
		otherFlavor = pathalg.LocalPathFlavorPOSIX
		otherRaw = "/other"
	}
	if err := sfs.EnsureRoot(mustDir(t, otherRaw, otherFlavor), 0o755); !errors.Is(err, ports.ErrFlavorMismatch) {
		t.Fatalf("expected ErrFlavorMismatch, got %v", err)
	}
	expired := sfs.ExpiredRootHandle(dir)
	if got := expired.Flavor(); got != pathalg.LocalPathFlavorInvalid {
		t.Fatalf("expired Flavor() = %v, want LocalPathFlavorInvalid", got)
	}
	if _, err := expired.Lstat(dest); !errors.Is(err, ports.ErrHandleExpired) {
		t.Fatalf("expired Lstat = %v, want ErrHandleExpired", err)
	}
	if _, err := expired.ReadFile(dest); !errors.Is(err, ports.ErrHandleExpired) {
		t.Fatalf("expired ReadFile = %v, want ErrHandleExpired", err)
	}
	if err := expired.SyncDir(algebraic.None[pathalg.LocalRootedDest]()); !errors.Is(err, ports.ErrHandleExpired) {
		t.Fatalf("expired SyncDir = %v, want ErrHandleExpired", err)
	}
}

func assertSymlinkEscapeAndRename(
	t *testing.T,
	sfs *sim.SimScopedFS,
	flavor pathalg.LocalPathFlavor,
	dirA, dirB pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) {
	t.Helper()
	escLink := mustDest(t, "escape.bin", flavor)
	if err := sfs.InjectSymlink(dirA, escLink, "../../etc/passwd"); err != nil {
		t.Fatalf("InjectSymlink: %v", err)
	}
	if err := sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		fi, lerr := root.Lstat(escLink)
		if lerr != nil || !fi.IsSymlink {
			t.Errorf("Lstat escaping symlink: fi=%+v err=%v", fi, lerr)
		}
		if _, rerr := root.ReadFile(escLink); !errors.Is(rerr, ports.ErrPathEscape) {
			t.Errorf("ReadFile escaping symlink = %v, want ErrPathEscape", rerr)
		}
		if _, werr := root.OpenWriteNew(escLink, 0o644); !errors.Is(werr, ports.ErrPathEscape) {
			t.Errorf("OpenWriteNew escaping symlink = %v, want ErrPathEscape", werr)
		}
		return root.MkdirAll(mustDest(t, "sub", flavor), 0o755)
	}); err != nil {
		t.Fatalf("WithRoot: %v", err)
	}

	sfs.SetVolume(dirA, "vol-ssd")
	sfs.SetVolume(dirB, "vol-hdd")
	finalDest := mustDest(t, "movie.mkv", flavor)
	if err := sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, []byte("payload-1234"), 0o644)
	}); err != nil {
		t.Fatalf("AtomicReplace: %v", err)
	}
	if err := sfs.RenameAcrossDirs(dirA, dest, dirB, finalDest); !errors.Is(err, ports.ErrCrossVolume) {
		t.Fatalf("cross-volume RenameAcrossDirs = %v, want ErrCrossVolume", err)
	}
	sfs.SetVolume(dirB, "vol-ssd")
	if err := sfs.RenameAcrossDirs(dirA, dest, dirB, finalDest); err != nil {
		t.Fatalf("same-volume RenameAcrossDirs: %v", err)
	}
	if !sfs.FileExists(dirB, finalDest) || sfs.FileExists(dirA, dest) {
		t.Fatalf("same-volume rename visibility mismatch")
	}
	if err := sfs.TightenDirOwnerOnly(dirB); err != nil {
		t.Fatalf("TightenDirOwnerOnly: %v", err)
	}
	if err := sfs.TightenFileOwnerOnly(dirB, finalDest); err != nil {
		t.Fatalf("TightenFileOwnerOnly: %v", err)
	}
	if err := sfs.WithRoot(dirB, func(root ports.RootHandle) error {
		fi, lerr := root.Lstat(finalDest)
		if lerr != nil || fi.Mode.Perm() != 0o600 {
			t.Errorf("TightenFileOwnerOnly mode = %v, err = %v", fi.Mode, lerr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithRoot check perm: %v", err)
	}
}

func TestSim_ScopedFSSpaceAndCrashDurability(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/data", pathalg.LocalPathFlavorPOSIX)
	if err := sfs.EnsureRoot(dir, 0o755); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	sfs.SetVolume(dir, "small")
	sfs.SetAvailableSpace("small", 100)

	fDest := mustDest(t, "nested/file.bin", pathalg.LocalPathFlavorPOSIX)
	raf, err := sfs.OpenRandomAccess(dir, fDest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}
	if err := raf.Preallocate(200); !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("Preallocate(200) = %v, want ErrInsufficientSpace", err)
	}
	if _, err := raf.WriteAt([]byte("durable-header"), 0); err != nil {
		t.Fatalf("WriteAt durable: %v", err)
	}
	if err := raf.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := raf.WriteAt([]byte("unsynced-tail"), 14); err != nil {
		t.Fatalf("WriteAt unsynced: %v", err)
	}
	if _, err := raf.WriteAt(make([]byte, 200), 30); !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("WriteAt(200) = %v, want ErrInsufficientSpace", err)
	}

	sfs.CrashAndReopen()
	if sfs.OpenHandleCount() != 0 {
		t.Fatalf("OpenHandleCount after crash = %d, want 0", sfs.OpenHandleCount())
	}
	if _, err := raf.WriteAt([]byte("x"), 0); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("WriteAt after crash = %v, want fs.ErrClosed", err)
	}
	if got, rerr := sfs.ReadFileDurable(dir, fDest); rerr != nil || string(got) != "durable-header" {
		t.Fatalf("ReadFileDurable after crash = (%q, %v)", got, rerr)
	}
	if gotVol, rerr := sfs.ReadFileVolatile(dir, fDest); rerr != nil || string(gotVol) != "durable-header" {
		t.Fatalf("ReadFileVolatile after crash = (%q, %v)", gotVol, rerr)
	}

	sfs.SetAvailableSpace("small", 0)
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		_, werr := root.OpenWriteNew(mustDest(t, "zero.bin", pathalg.LocalPathFlavorPOSIX), 0o644)
		if !errors.Is(werr, ports.ErrInsufficientSpace) {
			t.Errorf("OpenWriteNew at 0 space = %v, want ErrInsufficientSpace", werr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithRoot zero space: %v", err)
	}
}

func TestSim_ScopedFSPartialCrashDeterminismAndProcessCrash(t *testing.T) {
	defer goleak.VerifyNone(t)

	runPartial := func(seed uint64) []byte {
		sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
		dir := mustDir(t, "/p", pathalg.LocalPathFlavorPOSIX)
		_ = sfs.EnsureRoot(dir, 0o755)
		dest := mustDest(t, "pages.bin", pathalg.LocalPathFlavorPOSIX)
		raf, err := sfs.OpenRandomAccess(dir, dest, 0o644)
		if err != nil {
			t.Fatalf("OpenRandomAccess: %v", err)
		}
		synced := bytes.Repeat([]byte("S"), 4096)
		_, _ = raf.WriteAt(synced, 0)
		_ = raf.Sync()
		for pg := int64(1); pg <= 8; pg++ {
			_, _ = raf.WriteAt(bytes.Repeat([]byte{byte('A' + pg)}, 4096), pg*4096)
		}
		sfs.CrashAndReopenPartial(sim.NewSeededRand(seed))
		data, err := sfs.ReadFileVolatile(dir, dest)
		if err != nil {
			t.Fatalf("ReadFileVolatile: %v", err)
		}
		if !bytes.Equal(data[:4096], synced) {
			t.Fatalf("synced page 0 corrupted after partial crash")
		}
		return data
	}

	if !bytes.Equal(runPartial(2026), runPartial(2026)) {
		t.Fatalf("CrashAndReopenPartial is not deterministic for identical seed")
	}

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/kill9", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.EnsureRoot(dir, 0o755)
	dest := mustDest(t, "cache.part", pathalg.LocalPathFlavorPOSIX)
	raf, err := sfs.OpenRandomAccess(dir, dest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}
	_, _ = raf.WriteAt([]byte("in-page-cache"), 0)
	sfs.SimulateProcessCrash()
	if sfs.OpenHandleCount() != 0 {
		t.Fatalf("OpenHandleCount after kill-9 = %d, want 0", sfs.OpenHandleCount())
	}
	if got, err := sfs.ReadFileVolatile(dir, dest); err != nil || string(got) != "in-page-cache" {
		t.Fatalf("OS page cache lost after SimulateProcessCrash: (%q, %v)", got, err)
	}
}

func TestSim_ScopedFSReadOnlyOpenFaultHookAndSymlinkRoot(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/data", pathalg.LocalPathFlavorPOSIX)
	if err := sfs.EnsureRoot(dir, 0o755); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}

	missing := mustDest(t, "ghost/sub/file.bin", pathalg.LocalPathFlavorPOSIX)
	if _, err := sfs.OpenRandomAccessReadOnly(dir, missing); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("OpenRandomAccessReadOnly(missing) = %v, want ErrNotFound", err)
	}
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lerr := root.Lstat(mustDest(t, "ghost", pathalg.LocalPathFlavorPOSIX))
		return lerr
	}); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("OpenRandomAccessReadOnly created ghost parent dir: %v", err)
	}

	existing := mustDest(t, "media/video.bin", pathalg.LocalPathFlavorPOSIX)
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		if err := root.MkdirAll(mustDest(t, "media", pathalg.LocalPathFlavorPOSIX), 0o755); err != nil {
			return err
		}
		return root.AtomicReplace(existing, []byte("seed-bytes"), 0o644)
	}); err != nil {
		t.Fatalf("seed existing file: %v", err)
	}

	injected := errors.New("injected open-ro fault")
	sfs.SetFaultHook(func(op sim.FSOp, _ pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
		if op == sim.FSOpOpenRandomAccessReadOnly {
			return injected
		}
		return nil
	})
	if _, err := sfs.OpenRandomAccessReadOnly(dir, existing); !errors.Is(err, injected) {
		t.Fatalf("OpenRandomAccessReadOnly fault hook = %v, want %v", err, injected)
	}
	sfs.SetFaultHook(nil)

	raf, err := sfs.OpenRandomAccessReadOnly(dir, existing)
	if err != nil {
		t.Fatalf("OpenRandomAccessReadOnly(existing): %v", err)
	}
	if sfs.OpenHandleCount() != 1 {
		t.Fatalf("OpenHandleCount = %d, want 1", sfs.OpenHandleCount())
	}
	buf := make([]byte, 10)
	if n, rerr := raf.ReadAt(buf, 0); rerr != nil || n != 10 || string(buf) != "seed-bytes" {
		t.Fatalf("ReadAt = (%d, %q, %v)", n, buf, rerr)
	}
	if _, werr := raf.WriteAt([]byte("x"), 0); !errors.Is(werr, ports.ErrReadOnly) {
		t.Fatalf("WriteAt on read-only = %v, want ErrReadOnly", werr)
	}
	if perr := raf.Preallocate(16); !errors.Is(perr, ports.ErrReadOnly) {
		t.Fatalf("Preallocate on read-only = %v, want ErrReadOnly", perr)
	}
	if serr := raf.Sync(); !errors.Is(serr, ports.ErrReadOnly) {
		t.Fatalf("Sync on read-only = %v, want ErrReadOnly", serr)
	}
	if cerr := raf.Close(); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
	if sfs.OpenHandleCount() != 0 {
		t.Fatalf("OpenHandleCount after Close = %d, want 0", sfs.OpenHandleCount())
	}

	if err := sfs.InjectSymlink(dir, mustDest(t, "root-link", pathalg.LocalPathFlavorPOSIX), "/elsewhere"); err != nil {
		t.Fatalf("InjectSymlink(root-link): %v", err)
	}
	linkDir := mustDir(t, "/data/root-link", pathalg.LocalPathFlavorPOSIX)
	if err := sfs.EnsureRoot(linkDir, 0o755); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("EnsureRoot(symlink root) = %v, want ErrPathEscape", err)
	}
	if err := sfs.WithRoot(linkDir, func(ports.RootHandle) error { return nil }); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("WithRoot(symlink root) = %v, want ErrPathEscape", err)
	}
	if _, err := sfs.StatSpace(linkDir); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("StatSpace(symlink root) = %v, want ErrPathEscape", err)
	}
	if _, err := sfs.OpenRandomAccessReadOnly(linkDir, mustDest(t, "x.bin", pathalg.LocalPathFlavorPOSIX)); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("OpenRandomAccessReadOnly(symlink root) = %v, want ErrPathEscape", err)
	}
}

func TestSim_DiskSinkOutOfOrderAndBudgetCeiling(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		sfs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		dir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		if err := sfs.EnsureRoot(dir, 0o755); err != nil {
			t.Fatalf("EnsureRoot: %v", err)
		}

		const budgetLimit int64 = 8 * 1024
		const totalSize int64 = 64 * 1024
		const contentSeed uint64 = 777
		factory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
			Budget:          sim.NewSimBufferBudget(budgetLimit),
			Clock:           clk,
			Rand:            sim.NewSeededRand(12345),
			WriteLatency:    5 * time.Millisecond,
			OutOfOrderFlush: true,
		})

		dest := mustDest(t, "stream.part", pathalg.LocalPathFlavorPOSIX)
		var ackMu sync.Mutex
		acked := interval.Empty()
		sink, err := factory.OpenSimSink(t.Context(), ports.DiskSinkConfig{
			Dir:         dir,
			Dest:        dest,
			TotalLength: totalSize,
			Preallocate: true,
			OnAckFlushed: func(offset, length int64) {
				ackMu.Lock()
				next, addErr := acked.Add(offset, offset+length)
				if addErr == nil {
					acked = next
				}
				ackMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("OpenSimSink: %v", err)
		}

		if err := submitDeterministicWorkers(t.Context(), sink, contentSeed, totalSize, 4, 2048); err != nil {
			t.Fatalf("concurrent Submit: %v", err)
		}
		if err := sink.FlushAndSync(t.Context()); err != nil {
			t.Fatalf("FlushAndSync: %v", err)
		}
		if sink.PeakBufferedBytes() > budgetLimit || sink.CurrentBufferedBytes() != 0 {
			t.Fatalf("budget violation: peak=%d cur=%d limit=%d", sink.PeakBufferedBytes(), sink.CurrentBufferedBytes(), budgetLimit)
		}
		if err := sink.Close(); err != nil {
			t.Fatalf("sink.Close: %v", err)
		}
		if err := sink.Submit(t.Context(), 0, []byte("x")); !errors.Is(err, ports.ErrSinkClosed) {
			t.Fatalf("Submit after Close = %v, want ErrSinkClosed", err)
		}
		if !acked.ContainsRange(0, totalSize) {
			t.Fatalf("AckFlushed interval %v does not cover [0, %d)", acked.Ranges(), totalSize)
		}
		gotHash, err := sfs.SHA256FileDurable(dir, dest)
		if err != nil || gotHash != sim.DeterministicSHA256(contentSeed, totalSize) {
			t.Fatalf("SHA256FileDurable mismatch: err=%v", err)
		}
	})
}

func submitDeterministicWorkers(ctx context.Context, sink ports.DiskSink, seed uint64, total int64, workers, chunk int) error {
	return conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		part := total / int64(workers)
		for w := range workers {
			start := int64(w) * part
			end := start + part
			if err := n.Go(func(wctx context.Context) error {
				buf := make([]byte, chunk)
				for off := start; off < end; off += int64(chunk) {
					sim.FillDeterministic(seed, off, buf)
					if err := sink.Submit(wctx, off, buf); err != nil {
						return err
					}
					clear(buf)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func TestSim_DiskSinkBackpressureCancelAndCrash(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		sfs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		dir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = sfs.EnsureRoot(dir, 0o755)

		factory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
			Budget:       sim.NewSimBufferBudget(1024),
			Clock:        clk,
			WriteLatency: 10 * time.Second,
		})
		crashDest := mustDest(t, "crash.part", pathalg.LocalPathFlavorPOSIX)
		var crashAcks int
		crashSink, err := factory.OpenSimSink(t.Context(), ports.DiskSinkConfig{
			Dir:         dir,
			Dest:        crashDest,
			TotalLength: 4096,
			OnAckFlushed: func(_, _ int64) {
				crashAcks++
			},
		})
		if err != nil {
			t.Fatalf("OpenSimSink: %v", err)
		}
		if err := crashSink.Submit(t.Context(), 0, make([]byte, 1024)); err != nil {
			t.Fatalf("Submit filling budget: %v", err)
		}
		cancelCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if err := crashSink.Submit(cancelCtx, 1024, make([]byte, 512)); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked Submit err = %v, want DeadlineExceeded", err)
		}
		crashSink.SimulateCrash()
		if crashAcks != 0 || crashSink.CurrentBufferedBytes() != 0 || sfs.OpenHandleCount() != 0 {
			t.Fatalf("crash cleanup failed: acks=%d buf=%d handles=%d", crashAcks, crashSink.CurrentBufferedBytes(), sfs.OpenHandleCount())
		}
		if err := crashSink.Sync(t.Context()); !errors.Is(err, ports.ErrSinkClosed) {
			t.Fatalf("Sync after SimulateCrash = %v, want ErrSinkClosed", err)
		}
	})
}

func openSyncTestSink(
	t *testing.T,
	factory *sim.SimDiskSinkFactory,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	ackCh chan<- struct{},
) *sim.SimDiskSink {
	t.Helper()
	sink, err := factory.OpenSimSink(t.Context(), ports.DiskSinkConfig{
		Dir:         dir,
		Dest:        dest,
		TotalLength: 16 * 1024,
		Preallocate: true,
		OnAckFlushed: func(offset, length int64) {
			if offset == 0 && length == 8*1024 {
				select {
				case ackCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("OpenSimSink: %v", err)
	}
	return sink
}

func assertSyncFaultHookHonored(t *testing.T, factory *sim.SimDiskSinkFactory, sink *sim.SimDiskSink) {
	t.Helper()
	syncErr := errors.New("injected sync failure")
	factory.SetFaultHook(func(op sim.SinkOp, _, _ int64) error {
		if op == sim.SinkOpSync {
			return syncErr
		}
		return nil
	})
	defer factory.SetFaultHook(nil)
	if err := sink.Sync(t.Context()); !errors.Is(err, syncErr) {
		t.Fatalf("Sync with fault hook = %v, want %v", err, syncErr)
	}
}

func TestSim_DiskSinkNonDrainingSyncDurabilityAcrossPowerLoss(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		sfs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		dir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		if err := sfs.EnsureRoot(dir, 0o755); err != nil {
			t.Fatalf("EnsureRoot: %v", err)
		}

		factory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
			Budget: sim.NewSimBufferBudget(16 * 1024),
			Clock:  clk,
		})
		dest := mustDest(t, "durable.part", pathalg.LocalPathFlavorPOSIX)
		firstAckCh := make(chan struct{}, 1)
		sink := openSyncTestSink(t, factory, dir, dest, firstAckCh)

		chunk1 := make([]byte, 8*1024)
		chunk2 := make([]byte, 8*1024)
		sim.FillDeterministic(555, 0, chunk1)
		sim.FillDeterministic(555, 8*1024, chunk2)

		if err := sink.Submit(t.Context(), 0, chunk1); err != nil {
			t.Fatalf("Submit chunk1: %v", err)
		}
		<-firstAckCh

		factory.SetWriteLatency(10 * time.Second)
		if err := sink.Submit(t.Context(), 8*1024, chunk2); err != nil {
			t.Fatalf("Submit chunk2: %v", err)
		}

		beforeSync := clk.Now()
		if err := sink.Sync(t.Context()); err != nil {
			t.Fatalf("Sync while chunk2 queued: %v", err)
		}
		if elapsed := clk.Since(beforeSync); elapsed != 0 {
			t.Fatalf("Sync stalled for %v, want non-draining 0s", elapsed)
		}

		assertSyncFaultHookHonored(t, factory, sink)

		sink.SimulateCrash()
		sfs.CrashAndReopenPartial(sim.NewSeededRand(7777))

		gotDurable, err := sfs.ReadFileDurable(dir, dest)
		if err != nil {
			t.Fatalf("ReadFileDurable after CrashAndReopenPartial: %v", err)
		}
		if len(gotDurable) < len(chunk1) || !bytes.Equal(gotDurable[:len(chunk1)], chunk1) {
			t.Fatalf("chunk1 not preserved across power loss after Sync (len=%d)", len(gotDurable))
		}
	})
}

func TestSim_RangeFetcherVirtual10GBRedirectAndHotSwap(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		fetcher := sim.NewSimRangeFetcher(clk, sim.NewSeededRand(99))

		const tenGiB int64 = 10 << 30
		const seed uint64 = 0xabcdef
		fetcher.RegisterResource(sim.SimResource{
			URIs:              []string{"https://cdn1.example.com/big.iso", "https://cdn2.example.com/big.iso"},
			TotalLength:       tenGiB,
			ContentSeed:       seed,
			AcceptRanges:      true,
			ETag:              `"v1"`,
			LastModified:      "Mon, 01 Jun 2026 00:00:00 GMT",
			SuggestedFileName: "big.iso",
			ContentType:       "application/octet-stream",
		})
		fetcher.RegisterRedirect("https://short.example.com/big", "https://cdn1.example.com/big.iso")

		meta, err := fetcher.Probe(t.Context(), []string{"https://short.example.com/big"}, ports.FetchOptions{})
		if err != nil || meta.FinalURI != "https://cdn1.example.com/big.iso" || meta.ContentLength != tenGiB {
			t.Fatalf("Probe redirect: meta=%+v err=%v", meta, err)
		}

		rc, err := fetcher.FetchRange(t.Context(), meta.FinalURI, tenGiB-4096, tenGiB, ports.FetchOptions{})
		if err != nil {
			t.Fatalf("FetchRange 10GiB tail: %v", err)
		}
		tail, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || len(tail) != 4096 {
			t.Fatalf("ReadAll tail: len=%d err=%v", len(tail), err)
		}
		if badOff, ok := sim.VerifyDeterministicBytes(seed, tenGiB-4096, tail); !ok {
			t.Fatalf("10GiB tail mismatch at %d", badOff)
		}

		if !fetcher.MutateETag("https://cdn1.example.com/big.iso", `"v2"`) {
			t.Fatalf("MutateETag failed")
		}
		fetcher.SetFaultPolicy("https://cdn1.example.com/big.iso", sim.SimFetchFaultPolicy{HTTPStatus: 403})
		if _, err := fetcher.Probe(t.Context(), []string{"https://cdn1.example.com/big.iso"}, ports.FetchOptions{}); !errors.Is(err, ports.ErrLinkExpired) {
			t.Fatalf("expected ErrLinkExpired for 403, got %v", err)
		}
		if !fetcher.RegisterAlias("https://fresh.example.com/big.iso", "https://cdn1.example.com/big.iso") {
			t.Fatalf("RegisterAlias failed")
		}
		meta2, err := fetcher.Probe(t.Context(), []string{"https://fresh.example.com/big.iso"}, ports.FetchOptions{})
		if err != nil || meta2.ETag != `"v2"` {
			t.Fatalf("hot-swap probe: meta=%+v err=%v", meta2, err)
		}
		if fetcher.OpenStreamCount() != 0 {
			t.Fatalf("OpenStreamCount = %d, want 0", fetcher.OpenStreamCount())
		}
	})
}

func TestSim_RangeFetcherFaultsStallRSTAndUnknownLength(t *testing.T) {
	defer goleak.VerifyNone(t)

	newFetcher := func() (*sim.SynctestClock, *sim.SimRangeFetcher) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		fetcher := sim.NewSimRangeFetcher(clk, sim.NewSeededRand(101))
		fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{"https://dl.example.com/f.bin"},
			TotalLength:  1024,
			ContentSeed:  55,
			AcceptRanges: true,
		})
		return clk, fetcher
	}

	t.Run("HTTP429TransientAnd404Fatal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, fetcher := newFetcher()
			fetcher.SetFaultPolicy("https://dl.example.com/f.bin", sim.SimFetchFaultPolicy{HTTPStatus: 429, RetryAfter: 3 * time.Second})
			if _, err := fetcher.Probe(t.Context(), []string{"https://dl.example.com/f.bin"}, ports.FetchOptions{}); !errors.Is(err, ports.ErrTransientRemote) {
				t.Fatalf("expected ErrTransientRemote for 429, got %v", err)
			}
			if _, err := fetcher.Probe(t.Context(), []string{"https://missing.example.com/x"}, ports.FetchOptions{}); !errors.Is(err, ports.ErrFatalRemote) {
				t.Fatalf("expected ErrFatalRemote for 404, got %v", err)
			}
			fetcher.ClearFaultPolicy("https://dl.example.com/f.bin")
		})
	})

	t.Run("MidStreamTCPRSTAndStall", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clk, fetcher := newFetcher()
			fetcher.SetFaultHook(func(_ context.Context, call sim.SimFetchCall) sim.SimFetchFault {
				if call.Start == 0 {
					return sim.SimFetchFault{HasResetAfter: true, ResetAfterBytes: 100}
				}
				return sim.SimFetchFault{HasStallAfter: true, StallAfterBytes: 50, StallForever: true}
			})
			assertMidStreamRSTAndStall(t, clk, fetcher)
		})
	})

	t.Run("UnknownLengthNonRangedFallback", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, fetcher := newFetcher()
			fetcher.RegisterResource(sim.SimResource{
				URIs:               []string{"https://live.example.com/stream"},
				TotalLength:        task.UnknownLength,
				UnknownLengthBytes: 256,
				ContentSeed:        42,
				AcceptRanges:       false,
			})
			if _, err := fetcher.FetchRange(t.Context(), "https://live.example.com/stream", 0, 100, ports.FetchOptions{}); !errors.Is(err, ports.ErrUnsupportedRange) {
				t.Fatalf("expected ErrUnsupportedRange, got %v", err)
			}
			openStream, err := fetcher.FetchRange(t.Context(), "https://live.example.com/stream", 0, task.UnknownLength, ports.FetchOptions{})
			if err != nil {
				t.Fatalf("open-ended FetchRange: %v", err)
			}
			liveBytes, err := io.ReadAll(openStream)
			_ = openStream.Close()
			if err != nil || len(liveBytes) != 256 || fetcher.OpenStreamCount() != 0 {
				t.Fatalf("unknown-length stream: len=%d err=%v open=%d", len(liveBytes), err, fetcher.OpenStreamCount())
			}
		})
	})
}

func assertMidStreamRSTAndStall(t *testing.T, clk *sim.SynctestClock, fetcher *sim.SimRangeFetcher) {
	t.Helper()
	rstStream, err := fetcher.FetchRange(t.Context(), "https://dl.example.com/f.bin", 0, 500, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("FetchRange RST: %v", err)
	}
	gotRST, rerr := io.ReadAll(rstStream)
	_ = rstStream.Close()
	if len(gotRST) != 100 || !errors.Is(rerr, ports.ErrTransientRemote) || !errors.Is(rerr, io.ErrUnexpectedEOF) {
		t.Fatalf("RST read: len=%d err=%v", len(gotRST), rerr)
	}

	stallStream, err := fetcher.FetchRange(t.Context(), "https://dl.example.com/f.bin", 100, 500, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("FetchRange stall: %v", err)
	}
	first := make([]byte, 128)
	n, err := stallStream.Read(first)
	if err != nil || n != 50 {
		t.Fatalf("first read before stall = (%d, %v), want (50, nil)", n, err)
	}
	if err := conc.RunWait(t.Context(), func(_ context.Context, nur *conc.Nursery) error {
		if goErr := nur.Go(func(c context.Context) error {
			if slErr := clk.Sleep(c, 50*time.Millisecond); slErr != nil {
				return slErr
			}
			return stallStream.Close()
		}); goErr != nil {
			return goErr
		}
		if _, readErr := stallStream.Read(first); !errors.Is(readErr, fs.ErrClosed) {
			t.Errorf("stalled Read after Close = %v, want fs.ErrClosed", readErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("stall RunWait: %v", err)
	}
}

func makeSimTask(t *testing.T, id task.TaskID, state task.TaskStateKind, order int64, now time.Time) *task.Task {
	t.Helper()
	dir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
	dest := mustDest(t, "file.bin", pathalg.LocalPathFlavorPOSIX)
	return &task.Task{
		ID:         id,
		Protocol:   task.ProtocolHTTP,
		State:      state,
		QueueOrder: order,
		Name:       "file.bin",
		URIs:       []string{"https://example.com/file.bin"},
		TargetDir:  dir,
		Files: []task.TaskFile{{
			Index:    0,
			RelPath:  dest,
			Length:   4096,
			Selected: true,
		}},
		Progress:  task.TaskProgress{TotalLength: 4096},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func TestSim_TaskRepoCRUDAndQueries(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := t.Context()
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	t1 := makeSimTask(t, 100, task.StatePending, 20, now)
	t2 := makeSimTask(t, 200, task.StateActive, 10, now.Add(time.Second))
	ih, err := task.ParseInfoHash(strings.Repeat("ab", 20))
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	t2.InfoHash = algebraic.Some(ih)
	t3 := makeSimTask(t, 300, task.StateCompleted, 30, now.Add(2*time.Second))
	t3.CompletedAt = algebraic.Some(now.Add(5 * time.Second))

	for _, tk := range []*task.Task{t1, t2, t3} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask(%s): %v", tk.ID, err)
		}
	}
	if err := repo.CreateTask(ctx, t1); !errors.Is(err, ports.ErrDuplicateTask) {
		t.Fatalf("duplicate CreateTask = %v, want ErrDuplicateTask", err)
	}

	got1, err := repo.GetTask(ctx, t1.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	got1.URIs[0] = "https://mutated.example.com"
	if gotAgain, gerr := repo.GetTask(ctx, t1.ID); gerr != nil || gotAgain.URIs[0] != "https://example.com/file.bin" {
		t.Fatalf("repo aliased task URIs: err=%v", gerr)
	}

	if byIH, ferr := repo.FindByInfoHash(ctx, ih); ferr != nil || len(byIH) != 1 || byIH[0].ID != t2.ID {
		t.Fatalf("FindByInfoHash: len=%d err=%v", len(byIH), ferr)
	}
	if byURI, ferr := repo.FindByURI(ctx, "https://example.com/file.bin"); ferr != nil || len(byURI) != 3 {
		t.Fatalf("FindByURI: len=%d err=%v", len(byURI), ferr)
	}
	listed, err := repo.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Offset: 0, Limit: 2})
	if err != nil || len(listed) != 2 || listed[0].ID != t2.ID || listed[1].ID != t1.ID {
		t.Fatalf("ListTasks(QueueAsc): %+v err=%v", listed, err)
	}
	desc, err := repo.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderCompletedDesc})
	if err != nil || len(desc) != 3 || desc[0].ID != t3.ID {
		t.Fatalf("ListTasks(CompletedDesc): %+v err=%v", desc, err)
	}
}

func TestSim_TaskRepoAtomicityAndCrashSnapshot(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := t.Context()
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	t1 := makeSimTask(t, 100, task.StatePending, 20, now)
	t2 := makeSimTask(t, 200, task.StateActive, 10, now.Add(time.Second))
	t3 := makeSimTask(t, 300, task.StateCompleted, 30, now.Add(2*time.Second))
	for _, tk := range []*task.Task{t1, t2, t3} {
		_ = repo.CreateTask(ctx, tk)
	}

	err := repo.UpdateQueueOrder(ctx, []ports.QueueOrderUpdate{{ID: t1.ID, QueueOrder: 1}, {ID: 99999, QueueOrder: 2}}, now)
	if !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("UpdateQueueOrder missing = %v, want ErrNotFound", err)
	}
	if afterFail, _ := repo.GetTask(ctx, t1.ID); afterFail.QueueOrder != 20 {
		t.Fatalf("UpdateQueueOrder was not atomic: QueueOrder=%d", afterFail.QueueOrder)
	}

	segs, _ := interval.Empty().Add(0, 1024)
	if err := repo.BatchUpdateProgress(ctx, []ports.ProgressUpdate{
		{ID: t2.ID, Progress: task.TaskProgress{TotalLength: 4096, CompletedLength: 1024, Segments: segs}, UpdatedAt: now},
		{ID: 88888, Progress: task.TaskProgress{TotalLength: 100, CompletedLength: 50}, UpdatedAt: now},
	}); err != nil {
		t.Fatalf("BatchUpdateProgress: %v", err)
	}
	if err := repo.BatchUpdateProgress(ctx, []ports.ProgressUpdate{
		{ID: t2.ID, Progress: task.TaskProgress{TotalLength: 4096, CompletedLength: 2048}},
		{ID: t1.ID, Progress: task.TaskProgress{TotalLength: 10, CompletedLength: 99}},
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("invalid BatchUpdateProgress = %v, want ErrInvalidArgument", err)
	}
	if got2, _ := repo.GetTask(ctx, t2.ID); got2.Progress.CompletedLength != 1024 {
		t.Fatalf("invalid batch partially mutated task: completed=%d", got2.Progress.CompletedLength)
	}

	_ = repo.UpdateFinalizingPhase(ctx, t2.ID, task.FinalizingPhaseCopying, now)
	snap := repo.CrashSnapshot()

	if purged, perr := repo.PurgeStopped(ctx); perr != nil || purged != 1 {
		t.Fatalf("PurgeStopped = (%d, %v)", purged, perr)
	}
	_ = repo.DeleteTask(ctx, t1.ID)
	if maxID, merr := repo.MaxTaskID(ctx); merr != nil || maxID != t2.ID {
		t.Fatalf("MaxTaskID = (%v, %v)", maxID, merr)
	}

	repo.RestoreFromCrash(snap)
	counts, err := repo.CountByState(ctx)
	if err != nil || counts[task.StatePending] != 1 || counts[task.StateActive] != 1 || counts[task.StateCompleted] != 1 {
		t.Fatalf("CountByState after restore = (%v, %v)", counts, err)
	}
	if got2, gerr := repo.GetTask(ctx, t2.ID); gerr != nil || got2.FinalizingPhase != task.FinalizingPhaseCopying {
		t.Fatalf("GetTask(t2) after restore = (%+v, %v)", got2, gerr)
	}
}

type recordingSessionCallbacks struct {
	mu        sync.Mutex
	resolved  []ports.ResolvedMetadata
	progress  []task.TaskProgress
	metrics   []task.TaskLiveMetrics
	hints     []task.TaskStateKind
	completed int
	errKind   task.ErrorKind
	err       error
	doneCh    chan struct{}
	once      sync.Once
}

func newRecordingCallbacks() *recordingSessionCallbacks {
	return &recordingSessionCallbacks{doneCh: make(chan struct{})}
}

func (c *recordingSessionCallbacks) OnMetadataResolved(_ context.Context, meta ports.ResolvedMetadata) error {
	c.mu.Lock()
	c.resolved = append(c.resolved, meta.Clone())
	c.mu.Unlock()
	return nil
}

func (c *recordingSessionCallbacks) OnProgress(snap task.TaskProgress, metrics task.TaskLiveMetrics) {
	c.mu.Lock()
	c.progress = append(c.progress, snap.Clone())
	c.metrics = append(c.metrics, metrics.Clone())
	c.mu.Unlock()
}

func (c *recordingSessionCallbacks) OnStateHint(state task.TaskStateKind) {
	c.mu.Lock()
	c.hints = append(c.hints, state)
	c.mu.Unlock()
}

func (c *recordingSessionCallbacks) OnCompleted() {
	c.mu.Lock()
	c.completed++
	c.mu.Unlock()
	c.once.Do(func() { close(c.doneCh) })
}

func (c *recordingSessionCallbacks) OnError(kind task.ErrorKind, err error) {
	c.mu.Lock()
	c.errKind = kind
	c.err = err
	c.mu.Unlock()
	c.once.Do(func() { close(c.doneCh) })
}

func TestSim_ProtocolEngineCompleteAndUpdateOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolHTTP,
			Clock:    clk,
			DefaultBehavior: sim.SimSessionBehavior{
				ResolveDelay: 10 * time.Millisecond,
				StepDelay:    20 * time.Millisecond,
				Steps:        4,
				TotalLength:  4096,
				AcceptRanges: true,
			},
		})
		if eng.Protocol() != task.ProtocolHTTP || !eng.CanHandle("https://example.com/a") || eng.CanHandle("magnet:?xt=urn:btih:123") {
			t.Fatalf("unexpected Protocol/CanHandle behavior")
		}

		effOpts, err := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions())
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		tk := makeSimTask(t, 1, task.StatePending, 1, clk.Now())
		cb := newRecordingCallbacks()
		sess, err := eng.Start(t.Context(), tk, effOpts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.UpdateOptions(ports.SessionUpdate{
			Options: effOpts,
			URIs:    algebraic.Some([]string{"https://mirror.example.com/a"}),
		}); err != nil {
			t.Fatalf("UpdateOptions: %v", err)
		}
		<-cb.doneCh
		simSess := sess.(*sim.SimProtocolSession)
		<-simSess.Done()

		if cb.completed != 1 || len(cb.resolved) != 1 || len(cb.progress) != 4 || len(cb.metrics) != 4 || cb.metrics[0].Connections != 1 {
			t.Fatalf("callback counts: completed=%d resolved=%d progress=%d metrics=%+v", cb.completed, len(cb.resolved), len(cb.progress), cb.metrics)
		}
		finalProg, finalMetrics := sess.Snapshot()
		if finalProg.CompletedLength != 4096 || !finalMetrics.IsZero() || simSess.UpdateCount() != 1 || eng.ActiveSessions() != 0 {
			t.Fatalf("unexpected final session state: prog=%+v metrics=%+v", finalProg, finalMetrics)
		}
	})
}

func TestSim_ProtocolEnginePauseCancelAndError(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		effOpts, _ := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions())
		tk := makeSimTask(t, 2, task.StatePending, 1, clk.Now())

		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolHTTP,
			Clock:    clk,
			DefaultBehavior: sim.SimSessionBehavior{
				ResolveDelay:     5 * time.Millisecond,
				StepDelay:        5 * time.Millisecond,
				Steps:            2,
				HoldUntilStopped: true,
			},
		})
		cbPause := newRecordingCallbacks()
		sess, err := eng.Start(t.Context(), tk, effOpts, cbPause)
		if err != nil {
			t.Fatalf("Start held: %v", err)
		}
		_ = clk.Sleep(t.Context(), 50*time.Millisecond)
		if err := sess.Pause(t.Context()); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if _, pauseMetrics := sess.Snapshot(); !pauseMetrics.IsZero() || eng.ActiveSessions() != 0 || cbPause.completed != 0 || !sess.(*sim.SimProtocolSession).WasPaused() {
			t.Fatalf("Pause did not stop cleanly")
		}

		eng.SetDefaultBehavior(sim.SimSessionBehavior{
			StepDelay:         5 * time.Millisecond,
			Steps:             3,
			TransferError:     ports.ErrFatalRemote,
			TransferErrorKind: task.ErrorNotFound,
			ErrorAtStep:       2,
		})
		cbErr := newRecordingCallbacks()
		sessErr, err := eng.Start(t.Context(), tk, effOpts, cbErr)
		if err != nil {
			t.Fatalf("Start error case: %v", err)
		}
		<-cbErr.doneCh
		<-sessErr.(*sim.SimProtocolSession).Done()
		if cbErr.errKind != task.ErrorNotFound || !errors.Is(cbErr.err, ports.ErrFatalRemote) || eng.ActiveSessions() != 0 {
			t.Fatalf("expected error (ErrorNotFound, ErrFatalRemote), got (%v, %v)", cbErr.errKind, cbErr.err)
		}
	})
}

func TestSim_EnvDNSProxyAndHookDispatcher(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := sim.NewSimEnv(map[string]string{"B": "2", "A": "1"})
	env.Set("C", "3")
	env.Unset("B")
	if v, ok := env.LookupEnv("A"); !ok || v != "1" {
		t.Fatalf("LookupEnv(A) = (%q, %v)", v, ok)
	}
	if !slices.Equal(env.Environ(), []string{"A=1", "C=3"}) {
		t.Fatalf("Environ() = %v", env.Environ())
	}

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		dns := sim.NewSimDNSResolver(clk)
		dns.SetLatency(10 * time.Millisecond)
		ip := netip.MustParseAddr("127.0.0.1")
		dns.SetHost("CDN.Example.Com", []netip.Addr{ip})
		addrs, err := dns.LookupIPAddr(t.Context(), "cdn.example.com")
		if err != nil || len(addrs) != 1 || addrs[0] != ip {
			t.Fatalf("LookupIPAddr = (%v, %v)", addrs, err)
		}
		if _, err := dns.LookupIPAddr(t.Context(), "unknown.invalid"); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("unknown host err = %v", err)
		}

		proxy := sim.NewSimProxyRouter(ports.ProxyTarget{Kind: ports.ProxyKindDirect})
		wantProxy := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5, Address: "127.0.0.1:1080"}
		_ = proxy.SetHostRoute("blocked.example.com", wantProxy)
		if gotProxy, rerr := proxy.Route(t.Context(), "https://blocked.example.com/file"); rerr != nil || !gotProxy.Equal(wantProxy) {
			t.Fatalf("Route = (%+v, %v)", gotProxy, rerr)
		}

		hooks, err := sim.NewSimHookDispatcher(clk)
		if err != nil {
			t.Fatalf("NewSimHookDispatcher: %v", err)
		}
		defer func() { _ = hooks.Close() }()
		hooks.SetDeliveryLatency(5 * time.Millisecond)

		ev := ports.HookEvent{
			Hook:         fsm.HookError,
			TaskID:       7,
			Name:         "test.bin",
			TargetDir:    mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX),
			ErrorKind:    task.ErrorNotFound,
			ErrorMessage: "failed https://alice:secret@example.com/f?token=tok123",
			OccurredAt:   clk.Now(),
		}
		if err := hooks.Dispatch(t.Context(), ev); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if err := hooks.Flush(t.Context()); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		delivered := hooks.DeliveredEvents()
		if len(delivered) != 1 || strings.Contains(delivered[0].ErrorMessage, "secret") || strings.Contains(delivered[0].ErrorMessage, "tok123") {
			t.Fatalf("unexpected delivered hook events: %+v", delivered)
		}
	})
}

func TestSim_ScopedFSConcurrentRandomAccess(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/work", pathalg.LocalPathFlavorPOSIX)
	if err := sfs.EnsureRoot(dir, 0o755); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	dest := mustDest(t, "concurrent.part", pathalg.LocalPathFlavorPOSIX)
	raf, err := sfs.OpenRandomAccess(dir, dest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}

	const seed uint64 = 5150
	const stripe int64 = 1024
	if err := runConcurrentStripes(t.Context(), raf, seed, stripe, 8); err != nil {
		t.Fatalf("concurrent RandomAccessFile: %v", err)
	}
	if err := raf.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if sz, err := raf.Size(); err != nil || sz != 8*stripe {
		t.Fatalf("Size = (%d, %v), want %d", sz, err, 8*stripe)
	}
	if err := raf.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := raf.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
}

func runConcurrentStripes(ctx context.Context, raf ports.RandomAccessFile, seed uint64, stripe int64, workers int) error {
	return conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for w := range workers {
			off := int64(w) * stripe
			if err := n.Go(func(_ context.Context) error {
				buf := make([]byte, stripe)
				sim.FillDeterministic(seed, off, buf)
				if wn, werr := raf.WriteAt(buf, off); werr != nil || wn != len(buf) {
					return werr
				}
				got := make([]byte, stripe)
				if rn, rerr := raf.ReadAt(got, off); rerr != nil || rn != len(got) {
					return rerr
				}
				if !bytes.Equal(buf, got) {
					return errors.New("concurrent ReadAt/WriteAt mismatch")
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func TestSim_ScopedFSUnsyncedRenameRevertsOnCrash(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/work", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.EnsureRoot(dir, 0o755)
	dest := mustDest(t, "concurrent.part", pathalg.LocalPathFlavorPOSIX)
	finalDest := mustDest(t, "concurrent.bin", pathalg.LocalPathFlavorPOSIX)
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, []byte("hello"), 0o644)
	}); err != nil {
		t.Fatalf("AtomicReplace: %v", err)
	}

	sfs.SetAutoSyncDirOnRename(false)
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		if _, werr := root.OpenWriteNew(dest, 0o644); !errors.Is(werr, ports.ErrAlreadyExists) {
			t.Errorf("OpenWriteNew existing = %v, want ErrAlreadyExists", werr)
		}
		return root.Rename(dest, finalDest)
	}); err != nil {
		t.Fatalf("unsynced Rename: %v", err)
	}
	sfs.CrashAndReopen()
	if !sfs.FileExists(dir, dest) || sfs.FileExists(dir, finalDest) {
		t.Fatalf("unsynced rename was not reverted on CrashAndReopen")
	}
	sfs.SetAutoSyncDirOnRename(true)
	if err := sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.Rename(dest, finalDest)
	}); err != nil {
		t.Fatalf("synced Rename: %v", err)
	}
	sfs.CrashAndReopen()
	if !sfs.FileExistsDurable(dir, finalDest) || sfs.FileExistsDurable(dir, dest) {
		t.Fatalf("synced rename did not survive CrashAndReopen")
	}
}

func TestSim_RangeFetcherThrottleRedirectsAndZeroByte(t *testing.T) {
	defer goleak.VerifyNone(t)

	newFetcher := func() (*sim.SynctestClock, *sim.SimRangeFetcher) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		return clk, sim.NewSimRangeFetcher(clk, sim.NewSeededRand(7))
	}

	t.Run("ZeroByteResource", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, fetcher := newFetcher()
			fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{"https://example.com/empty"},
				TotalLength:  0,
				AcceptRanges: true,
			})
			rc, err := fetcher.FetchRange(t.Context(), "https://example.com/empty", 0, task.UnknownLength, ports.FetchOptions{})
			if err != nil {
				t.Fatalf("FetchRange empty: %v", err)
			}
			emptyData, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil || len(emptyData) != 0 {
				t.Fatalf("empty ReadAll = (%d, %v)", len(emptyData), err)
			}
		})
	})

	t.Run("RedirectLoopExceedsMaxRedirects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, fetcher := newFetcher()
			fetcher.RegisterRedirect("https://r.example.com/a", "https://r.example.com/b")
			fetcher.RegisterRedirect("https://r.example.com/b", "https://r.example.com/a")
			if _, err := fetcher.Probe(t.Context(), []string{"https://r.example.com/a"}, ports.FetchOptions{MaxRedirects: 3}); !errors.Is(err, ports.ErrFatalRemote) {
				t.Fatalf("redirect loop err = %v, want ErrFatalRemote", err)
			}
		})
	})

	t.Run("PerConnectionThrottleDeterminism", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clk, fetcher := newFetcher()
			fetcher.RegisterResource(sim.SimResource{
				URIs:         []string{"https://slow.example.com/file"},
				TotalLength:  2000,
				ContentSeed:  11,
				AcceptRanges: true,
			})
			fetcher.SetFaultPolicy("https://slow.example.com/file", sim.SimFetchFaultPolicy{
				BytesPerSecond: 1000,
				ReadChunkSize:  500,
			})
			t0 := clk.Now()
			s, err := fetcher.FetchRange(t.Context(), "https://slow.example.com/file", 0, 2000, ports.FetchOptions{})
			if err != nil {
				t.Fatalf("FetchRange throttled: %v", err)
			}
			data, err := io.ReadAll(s)
			_ = s.Close()
			if err != nil || len(data) != 2000 {
				t.Fatalf("throttled ReadAll = (%d, %v)", len(data), err)
			}
			if elapsed := clk.Since(t0); elapsed != 2*time.Second {
				t.Fatalf("throttled elapsed = %v, want 2s", elapsed)
			}
		})
	})
}

func TestSim_TaskRepoUpdateAndFaultHook(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := t.Context()
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	repo := sim.NewSimTaskRepo()
	t1 := makeSimTask(t, 10, task.StatePending, 1, now)
	t1.Metrics = task.TaskLiveMetrics{DownloadSpeed: 1024, Connections: 2}
	t2 := makeSimTask(t, 20, task.StatePending, 2, now)
	_ = repo.CreateTask(ctx, t1)
	_ = repo.CreateTask(ctx, t2)

	if stored1, err := repo.GetTask(ctx, t1.ID); err != nil || !stored1.Metrics.IsZero() {
		t.Fatalf("GetTask(t1) should strip transient metrics: err=%v metrics=%+v", err, stored1.Metrics)
	}

	missing := makeSimTask(t, 999, task.StatePending, 9, now)
	if err := repo.UpdateTask(ctx, missing); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("UpdateTask(missing) = %v, want ErrNotFound", err)
	}

	injected := errors.New("injected disk error")
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpGetTask {
			return injected
		}
		return nil
	})
	if _, err := repo.GetTask(ctx, t1.ID); !errors.Is(err, injected) {
		t.Fatalf("FaultHook GetTask = %v, want injected", err)
	}
	repo.SetFaultHook(nil)

	_ = repo.Close()
	if _, err := repo.GetTask(ctx, t1.ID); !errors.Is(err, sim.ErrRepoClosed) {
		t.Fatalf("GetTask after Close = %v, want ErrRepoClosed", err)
	}
	repo.Reopen()
	if got, err := repo.GetTask(ctx, t1.ID); err != nil || got.ID != t1.ID {
		t.Fatalf("GetTask after Reopen = (%v, %v)", got, err)
	}
	_ = repo.Close()
}

func TestSim_ProtocolEngineCancelPeersAndHooks(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewSynctestClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
		wantPeer := ports.PeerInfo{PeerID: "peer-1", IP: "10.0.0.1", Port: 6881, Seeder: true}
		eng := sim.NewSimProtocolEngine(sim.SimEngineConfig{
			Protocol: task.ProtocolBitTorrent,
			Clock:    clk,
			BehaviorHook: func(_ *task.Task, _ option.EffectiveTaskOptions) sim.SimSessionBehavior {
				return sim.SimSessionBehavior{
					HoldUntilStopped: true,
					Peers:            []ports.PeerInfo{wantPeer},
				}
			},
		})
		effOpts, _ := option.Resolve(option.TaskOptions{}, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions())
		tk := makeSimTask(t, 50, task.StatePending, 1, clk.Now())
		tk.Protocol = task.ProtocolBitTorrent
		tk.URIs = []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}

		cb := newRecordingCallbacks()
		sess, err := eng.Start(t.Context(), tk, effOpts, cb)
		if err != nil {
			t.Fatalf("Start BT: %v", err)
		}
		if peers := sess.Peers(); len(peers) != 1 || peers[0] != wantPeer {
			t.Fatalf("Peers = %+v, want [%+v]", peers, wantPeer)
		}
		if err := sess.Cancel(t.Context()); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if err := sess.UpdateOptions(ports.SessionUpdate{Options: effOpts}); !errors.Is(err, sim.ErrSessionClosed) {
			t.Fatalf("UpdateOptions after Cancel = %v, want ErrSessionClosed", err)
		}
		if !sess.(*sim.SimProtocolSession).WasCanceled() || eng.ActiveSessions() != 0 {
			t.Fatalf("Cancel state mismatch")
		}
	})
}

func TestSim_ScopedFSMultiCrashMonotonicity(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/multi", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.EnsureRoot(dir, 0o755)
	dest := mustDest(t, "pages.bin", pathalg.LocalPathFlavorPOSIX)
	raf, err := sfs.OpenRandomAccess(dir, dest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}
	_, _ = raf.WriteAt(bytes.Repeat([]byte("S"), 4096), 0)
	_ = raf.Sync()
	for pg := int64(1); pg <= 8; pg++ {
		_, _ = raf.WriteAt(bytes.Repeat([]byte{byte('A' + pg)}, 4096), pg*4096)
	}

	sfs.CrashAndReopenPartial(sim.NewSeededRand(777))
	afterCrash1Vol, err := sfs.ReadFileVolatile(dir, dest)
	if err != nil {
		t.Fatalf("ReadFileVolatile after crash 1: %v", err)
	}
	afterCrash1Dur, err := sfs.ReadFileDurable(dir, dest)
	if err != nil {
		t.Fatalf("ReadFileDurable after crash 1: %v", err)
	}
	if !bytes.Equal(afterCrash1Vol, afterCrash1Dur) {
		t.Fatalf("durable != volatile immediately after partial remount")
	}

	sfs.CrashAndReopen()
	afterCrash2, err := sfs.ReadFileDurable(dir, dest)
	if err != nil {
		t.Fatalf("ReadFileDurable after crash 2: %v", err)
	}
	if !bytes.Equal(afterCrash2, afterCrash1Dur) {
		t.Fatalf("second CrashAndReopen lost state that survived crash #1")
	}
}

func TestSim_ScopedFSRemoveSyncAndCrashQuotaConservation(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/quota", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.EnsureRoot(dir, 0o755)
	sfs.SetVolume(dir, "qvol")
	sfs.SetAvailableSpace("qvol", 1000)

	part := mustDest(t, "done.part", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(part, bytes.Repeat([]byte("x"), 400), 0o644)
	})
	_ = sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.Remove(part)
	})
	sfs.CrashAndReopen()
	if sfs.FileExists(dir, part) || sfs.FileExistsDurable(dir, part) {
		t.Fatalf("removed file resurrected after CrashAndReopen")
	}
	if info, err := sfs.StatSpace(dir); err != nil || info.AvailableBytes != 1000 {
		t.Fatalf("StatSpace after durable remove = (%+v, %v), want AvailableBytes=1000", info, err)
	}

	for i := range 30 {
		tmp := mustDest(t, "unsynced.tmp", pathalg.LocalPathFlavorPOSIX)
		raf, err := sfs.OpenRandomAccess(dir, tmp, 0o644)
		if err != nil {
			t.Fatalf("iter %d OpenRandomAccess: %v", i, err)
		}
		if _, err := raf.WriteAt(bytes.Repeat([]byte("u"), 600), 0); err != nil {
			t.Fatalf("iter %d WriteAt: %v", i, err)
		}
		sfs.CrashAndReopen()
		if info, err := sfs.StatSpace(dir); err != nil || info.AvailableBytes != 1000 {
			t.Fatalf("iter %d quota leaked: AvailableBytes=%d, want 1000 (err=%v)", i, info.AvailableBytes, err)
		}
	}

	keep := mustDest(t, "keep.part", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(keep, bytes.Repeat([]byte("k"), 300), 0o644)
	})
	sfs.SetFaultHook(func(op sim.FSOp, _ pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
		if op == sim.FSOpSyncDir {
			return errors.New("power lost before dir sync")
		}
		return nil
	})
	_ = sfs.WithRoot(dir, func(root ports.RootHandle) error { return root.Remove(keep) })
	sfs.SetFaultHook(nil)
	sfs.CrashAndReopen()
	if !sfs.FileExistsDurable(dir, keep) {
		t.Fatalf("unsynced Remove did not revert on CrashAndReopen")
	}
	if info, err := sfs.StatSpace(dir); err != nil || info.AvailableBytes != 700 {
		t.Fatalf("resurrected file quota mismatch: AvailableBytes=%d, want 700 (err=%v)", info.AvailableBytes, err)
	}
}

func TestSim_ScopedFSSymlinkEscapeSyncDirAndRenameAcrossDirs(t *testing.T) {
	defer goleak.VerifyNone(t)

	sfs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dirA := mustDir(t, "/esc-a", pathalg.LocalPathFlavorPOSIX)
	dirB := mustDir(t, "/esc-b", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.EnsureRoot(dirA, 0o755)
	_ = sfs.EnsureRoot(dirB, 0o755)

	fileLink := mustDest(t, "f-esc", pathalg.LocalPathFlavorPOSIX)
	dirLink := mustDest(t, "d-esc", pathalg.LocalPathFlavorPOSIX)
	inside := mustDest(t, "ok.txt", pathalg.LocalPathFlavorPOSIX)
	_ = sfs.InjectSymlink(dirA, fileLink, "/etc/passwd")
	_ = sfs.InjectSymlink(dirA, dirLink, "/etc")
	_ = sfs.InjectSymlink(dirB, fileLink, "/etc/passwd")
	_ = sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		return root.AtomicReplace(inside, []byte("ok"), 0o644)
	})

	if err := sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		if serr := root.SyncDir(algebraic.Some(dirLink)); !errors.Is(serr, ports.ErrPathEscape) {
			t.Errorf("SyncDir(dirLink) = %v, want ErrPathEscape", serr)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithRoot: %v", err)
	}
	if err := sfs.RenameAcrossDirs(dirA, fileLink, dirB, inside); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("RenameAcrossDirs(src leaf escape) = %v, want ErrPathEscape", err)
	}
	if err := sfs.RenameAcrossDirs(dirA, inside, dirB, fileLink); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("RenameAcrossDirs(dst leaf escape) = %v, want ErrPathEscape", err)
	}
	viaDir := mustDest(t, "d-esc/passwd", pathalg.LocalPathFlavorPOSIX)
	if err := sfs.RenameAcrossDirs(dirA, viaDir, dirB, inside); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("RenameAcrossDirs(src dir escape) = %v, want ErrPathEscape", err)
	}
}

func TestSim_ScopedFSRejectsIntraRootParentSymlinksParity(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		t.Run(flavor.String(), func(t *testing.T) {
			runIntraRootParentSymlinkParity(t, flavor)
		})
	}
}

func runIntraRootParentSymlinkParity(t *testing.T, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	sfs, dirA, dirB, realFile, seedFile := seedIntraRootSymlinkFixture(t, flavor)
	viaLink := mustDest(t, "sub-link/data.bin", flavor)
	newViaLink := mustDest(t, "sub-link/new.bin", flavor)
	childDirViaLink := mustDest(t, "sub-link/child", flavor)

	assertIntraRootFSSymlinkOpsRejected(t, sfs, dirA, dirB, viaLink, newViaLink, seedFile)
	if err := sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		assertIntraRootHandleSymlinkOpsRejected(t, root, flavor, viaLink, newViaLink, childDirViaLink, realFile)
		return nil
	}); err != nil {
		t.Fatalf("WithRoot: %v", err)
	}
	if _, err := sfs.ReadFileDurable(dirA, viaLink); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("ReadFileDurable(intra parent symlink) = %v, want ErrPathEscape", err)
	}
}

func seedIntraRootSymlinkFixture(
	t *testing.T, flavor pathalg.LocalPathFlavor,
) (*sim.SimScopedFS, pathalg.LocalDir, pathalg.LocalDir, pathalg.LocalRootedDest, pathalg.LocalRootedDest) {
	t.Helper()
	sfs := sim.NewSimScopedFS(flavor)
	rootRaw, otherRaw := "/intra-a", "/intra-b"
	if flavor == pathalg.LocalPathFlavorWindows {
		rootRaw, otherRaw = `C:\IntraA`, `C:\IntraB`
	}
	dirA := mustDir(t, rootRaw, flavor)
	dirB := mustDir(t, otherRaw, flavor)
	if err := sfs.EnsureRoot(dirA, 0o755); err != nil {
		t.Fatalf("EnsureRoot(dirA): %v", err)
	}
	if err := sfs.EnsureRoot(dirB, 0o755); err != nil {
		t.Fatalf("EnsureRoot(dirB): %v", err)
	}
	realSub := mustDest(t, "real-sub", flavor)
	realFile := mustDest(t, "real-sub/data.bin", flavor)
	seedFile := mustDest(t, "seed.bin", flavor)
	if err := sfs.WithRoot(dirA, func(root ports.RootHandle) error {
		if err := root.MkdirAll(realSub, 0o755); err != nil {
			return err
		}
		if err := root.AtomicReplace(realFile, []byte("intra-payload"), 0o644); err != nil {
			return err
		}
		return root.AtomicReplace(seedFile, []byte("seed"), 0o644)
	}); err != nil {
		t.Fatalf("seed dirA: %v", err)
	}
	if err := sfs.InjectSymlink(dirA, mustDest(t, "sub-link", flavor), "real-sub"); err != nil {
		t.Fatalf("InjectSymlink(sub-link): %v", err)
	}
	return sfs, dirA, dirB, realFile, seedFile
}

func assertIntraRootFSSymlinkOpsRejected(
	t *testing.T, sfs *sim.SimScopedFS, dirA, dirB pathalg.LocalDir,
	viaLink, newViaLink, seedFile pathalg.LocalRootedDest,
) {
	t.Helper()
	if raf, err := sfs.OpenRandomAccessReadOnly(dirA, viaLink); !errors.Is(err, ports.ErrPathEscape) {
		closeIfNonNil(raf)
		t.Fatalf("OpenRandomAccessReadOnly(intra parent symlink) = %v, want ErrPathEscape", err)
	}
	if raf, err := sfs.OpenRandomAccess(dirA, viaLink, 0o644); !errors.Is(err, ports.ErrPathEscape) {
		closeIfNonNil(raf)
		t.Fatalf("OpenRandomAccess(intra parent symlink) = %v, want ErrPathEscape", err)
	}
	if err := sfs.TightenFileOwnerOnly(dirA, viaLink); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("TightenFileOwnerOnly(intra parent symlink) = %v, want ErrPathEscape", err)
	}
	if err := sfs.RenameAcrossDirs(dirA, viaLink, dirB, seedFile); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("RenameAcrossDirs(src intra parent symlink) = %v, want ErrPathEscape", err)
	}
	if err := sfs.RenameAcrossDirs(dirA, seedFile, dirA, newViaLink); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("RenameAcrossDirs(dst intra parent symlink) = %v, want ErrPathEscape", err)
	}
}

func assertIntraRootHandleSymlinkOpsRejected(
	t *testing.T, root ports.RootHandle, flavor pathalg.LocalPathFlavor,
	viaLink, newViaLink, childDirViaLink, realFile pathalg.LocalRootedDest,
) {
	t.Helper()
	assertErrPathEscape := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, ports.ErrPathEscape) {
			t.Errorf("%s(intra parent symlink) = %v, want ErrPathEscape", label, err)
		}
	}
	_, err := root.Lstat(viaLink)
	assertErrPathEscape("Lstat", err)
	_, err = root.ReadFile(viaLink)
	assertErrPathEscape("ReadFile", err)
	rc, err := root.OpenRead(viaLink)
	closeIfNonNil(rc)
	assertErrPathEscape("OpenRead", err)
	w, err := root.OpenWriteNew(newViaLink, 0o644)
	closeIfNonNil(w)
	assertErrPathEscape("OpenWriteNew", err)
	assertErrPathEscape("AtomicReplace", root.AtomicReplace(newViaLink, []byte("x"), 0o644))
	assertErrPathEscape("MkdirAll", root.MkdirAll(childDirViaLink, 0o755))
	assertErrPathEscape("Rename", root.Rename(viaLink, mustDest(t, "moved.bin", flavor)))
	assertErrPathEscape("Remove", root.Remove(viaLink))
	assertErrPathEscape("SyncDir", root.SyncDir(algebraic.Some(childDirViaLink)))

	got, err := root.ReadFile(realFile)
	if err != nil || string(got) != "intra-payload" {
		t.Errorf("ReadFile(realFile) = (%q, %v), want (%q, nil)", got, err, "intra-payload")
	}
}

func closeIfNonNil(c io.Closer) {
	if c != nil {
		_ = c.Close()
	}
}

func TestSim_RangeFetcherExpectedValidatorsAndCOW(t *testing.T) {
	defer goleak.VerifyNone(t)

	const uri = "https://cdn.example.com/ver.bin"
	pinned := ports.FetchOptions{
		ExpectedETag:         `"etag-v1"`,
		ExpectedLastModified: "Mon, 01 Jun 2026 00:00:00 GMT",
	}
	newFetcher := func() *sim.SimRangeFetcher {
		clk := sim.NewSynctestClock(simTCKBaseTime())
		fetcher := sim.NewSimRangeFetcher(clk, sim.NewSeededRand(11))
		v1Body := bytes.Repeat([]byte("1"), 512)
		fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			TotalLength:  int64(len(v1Body)),
			Body:         v1Body,
			AcceptRanges: true,
			ETag:         `"etag-v1"`,
			LastModified: "Mon, 01 Jun 2026 00:00:00 GMT",
		})
		return fetcher
	}

	t.Run("MatchingValidatorsAndCOWStream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fetcher := newFetcher()
			stream, err := fetcher.FetchRange(t.Context(), uri, 0, 256, pinned)
			if err != nil {
				t.Fatalf("matching FetchRange: %v", err)
			}
			fetcher.MutateResource(uri, func(r *sim.SimResource) {
				r.Body[0] = '2'
			})
			got, err := io.ReadAll(stream)
			_ = stream.Close()
			if err != nil || len(got) != 256 || got[0] != '1' {
				t.Fatalf("COW stream check failed: len=%d first=%q err=%v", len(got), got[:1], err)
			}
		})
	})

	t.Run("InitialMismatchHTTP412", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fetcher := newFetcher()
			_, err := fetcher.FetchRange(t.Context(), uri, 0, 256, ports.FetchOptions{ExpectedETag: `"wrong"`})
			re, ok := errors.AsType[*ports.RemoteError](err)
			if !errors.Is(err, ports.ErrSourceChanged) || !ok || re.HTTPStatus != 412 {
				t.Fatalf("ETag mismatch err = %v, want 412 ErrSourceChanged", err)
			}
		})
	})

	t.Run("MidDownloadETagMutation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fetcher := newFetcher()
			fetcher.MutateETag(uri, `"etag-v2"`)
			if _, err := fetcher.FetchRange(t.Context(), uri, 256, 512, pinned); !errors.Is(err, ports.ErrSourceChanged) {
				t.Fatalf("post-MutateETag err = %v, want ErrSourceChanged", err)
			}
		})
	})

	t.Run("MidDownloadLastModifiedMutation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fetcher := newFetcher()
			fetcher.MutateLastModified(uri, "Tue, 02 Jun 2026 00:00:00 GMT")
			if _, err := fetcher.FetchRange(t.Context(), uri, 256, 512, pinned); !errors.Is(err, ports.ErrSourceChanged) {
				t.Fatalf("post-MutateLastModified err = %v, want ErrSourceChanged", err)
			}
		})
	})
}

func TestSim_TaskRepoTaxonomyCRUDFilterSnapshotAndFaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := t.Context()
	t0 := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	repo := sim.NewSimTaskRepo()

	catMovies, _ := task.ParseCategoryName("movies/4k")
	catAnime, _ := task.ParseCategoryName("anime")
	tag4k, _ := task.ParseTagName("4k")
	tagPT, _ := task.ParseTagName("pt")
	tagUnused, _ := task.ParseTagName("unused")

	cMovies := &task.Category{
		Name:      catMovies,
		Options:   option.CategoryOptions{Dir: algebraic.Some("movies/4k"), Header: algebraic.Some([]string{"X-A: 1"})},
		CreatedAt: t0,
		UpdatedAt: t0,
	}
	if err := repo.CreateCategory(ctx, cMovies); err != nil {
		t.Fatalf("CreateCategory(movies): %v", err)
	}
	if err := repo.CreateCategory(ctx, cMovies); !errors.Is(err, ports.ErrCategoryExists) {
		t.Fatalf("duplicate CreateCategory = %v, want ErrCategoryExists", err)
	}
	if err := repo.CreateCategory(ctx, &task.Category{Name: catAnime, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatalf("CreateCategory(anime): %v", err)
	}
	gotCat, err := repo.GetCategory(ctx, catMovies)
	if err != nil {
		t.Fatalf("GetCategory: %v", err)
	}
	h, _ := gotCat.Options.Header.Get()
	h[0] = "mutated"
	gotCatAgain, _ := repo.GetCategory(ctx, catMovies)
	if h2, _ := gotCatAgain.Options.Header.Get(); h2[0] != "X-A: 1" {
		t.Fatal("GetCategory leaked internal slice")
	}

	if err := repo.UpdateCategory(ctx, &task.Category{
		Name:      catMovies,
		Options:   option.CategoryOptions{SeedRatio: algebraic.Some(0.0)},
		CreatedAt: t1.Add(time.Hour),
		UpdatedAt: t1,
	}); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}
	afterUpd, _ := repo.GetCategory(ctx, catMovies)
	if !afterUpd.CreatedAt.Equal(t0) || !afterUpd.UpdatedAt.Equal(t1) || afterUpd.Options.SeedRatio.OrElse(-1) != 0.0 {
		t.Fatalf("UpdateCategory state mismatch: %+v", afterUpd)
	}

	missingCat, _ := task.ParseCategoryName("ghost")
	badTask := makeSimTask(t, 1, task.StatePending, 1, t0)
	badTask.Category = algebraic.Some(missingCat)
	if err := repo.CreateTask(ctx, badTask); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("CreateTask(missing category) = %v, want ErrNotFound", err)
	}

	assertSimRepoTaxonomyFilterAndCascades(t, ctx, repo, catMovies, catAnime, tag4k, tagPT, tagUnused, t0, t1)
}

func assertSimRepoTaxonomyFilterAndCascades(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	catMovies, catAnime task.CategoryName,
	tag4k, tagPT, tagUnused task.TagName,
	t0, t1 time.Time,
) {
	t.Helper()
	if err := repo.EnsureTags(ctx, []task.TagName{tagPT, tagUnused}, t0); err != nil {
		t.Fatalf("EnsureTags: %v", err)
	}
	t1Task := makeSimTask(t, 10, task.StatePending, 1, t0)
	t1Task.Category = algebraic.Some(catMovies)
	t1Task.Tags = []task.TagName{tagPT, tag4k}
	t2Task := makeSimTask(t, 20, task.StateActive, 2, t0)
	t2Task.Category = algebraic.Some(catMovies)
	t2Task.Tags = []task.TagName{tag4k}
	t3Task := makeSimTask(t, 30, task.StatePaused, 3, t0)
	for _, tk := range []*task.Task{t1Task, t2Task, t3Task} {
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask(%d): %v", tk.ID, err)
		}
	}

	fetched, _ := repo.GetTask(ctx, 10)
	if !slices.Equal(fetched.Tags, []task.TagName{tag4k, tagPT}) {
		t.Fatalf("stored tags = %v, want [4k pt]", fetched.Tags)
	}
	catCounts, err := repo.CountTasksByCategory(ctx)
	if err != nil || len(catCounts) != 1 || catCounts[catMovies] != 2 {
		t.Fatalf("CountTasksByCategory = (%v, %v)", catCounts, err)
	}
	tagList, err := repo.ListTags(ctx)
	if err != nil || len(tagList) != 3 || tagList[0].TaskCount != 2 || tagList[1].TaskCount != 1 || tagList[2].TaskCount != 0 {
		t.Fatalf("ListTags = (%+v, %v)", tagList, err)
	}

	assertSimListIDs(t, ctx, repo, ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(catMovies)}, []task.TaskID{10, 20})
	assertSimListIDs(t, ctx, repo, ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Uncategorized: true}, []task.TaskID{30})
	assertSimListIDs(t, ctx, repo, ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{tag4k, tagPT}}, []task.TaskID{10})
	assertSimListIDs(t, ctx, repo, ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Untagged: true}, []task.TaskID{30})

	snap := repo.CrashSnapshot()
	if aff, err := repo.DeleteCategory(ctx, catMovies); err != nil || aff != 2 {
		t.Fatalf("DeleteCategory(movies) = (%d, %v), want (2, nil)", aff, err)
	}
	if aff, err := repo.DeleteTag(ctx, tag4k); err != nil || aff != 2 {
		t.Fatalf("DeleteTag(4k) = (%d, %v), want (2, nil)", aff, err)
	}
	if gotAfter, _ := repo.GetTask(ctx, 10); gotAfter.Category.IsSome() || !slices.Equal(gotAfter.Tags, []task.TagName{tagPT}) {
		t.Fatalf("after deletes task 10 = (cat=%v tags=%v)", gotAfter.Category, gotAfter.Tags)
	}

	repo.RestoreFromCrash(snap)
	if cats, err := repo.ListCategories(ctx); err != nil || len(cats) != 2 || !cats[0].Name.Equal(catAnime) || !cats[1].Name.Equal(catMovies) {
		t.Fatalf("restored ListCategories = (%v, %v)", cats, err)
	}
	if gotRestored, _ := repo.GetTask(ctx, 10); !gotRestored.Category.OrElse(algebraic.Zero[task.CategoryName]()).Equal(catMovies) ||
		!slices.Equal(gotRestored.Tags, []task.TagName{tag4k, tagPT}) {
		t.Fatalf("restored task 10 mismatch: cat=%v tags=%v", gotRestored.Category, gotRestored.Tags)
	}

	boom := errors.New("injected taxonomy fault")
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpListCategories || op == sim.RepoOpDeleteTag || op == sim.RepoOpEnsureTags {
			return boom
		}
		return nil
	})
	if _, err := repo.ListCategories(ctx); !errors.Is(err, boom) {
		t.Fatalf("RepoOpListCategories fault = %v", err)
	}
	if err := repo.EnsureTags(ctx, []task.TagName{tag4k}, t1); !errors.Is(err, boom) {
		t.Fatalf("RepoOpEnsureTags fault = %v", err)
	}
	if _, err := repo.DeleteTag(ctx, tag4k); !errors.Is(err, boom) {
		t.Fatalf("RepoOpDeleteTag fault = %v", err)
	}
	repo.SetFaultHook(nil)
}

func assertSimListIDs(t *testing.T, ctx context.Context, repo *sim.SimTaskRepo, q ports.TaskQuery, want []task.TaskID) {
	t.Helper()
	got, err := repo.ListTasks(ctx, q)
	if err != nil {
		t.Fatalf("ListTasks(%+v): %v", q, err)
	}
	ids := make([]task.TaskID, len(got))
	for i, tk := range got {
		ids[i] = tk.ID
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("ListTasks(%+v) IDs = %v, want %v", q, ids, want)
	}
}
