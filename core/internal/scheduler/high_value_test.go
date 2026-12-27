package scheduler_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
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

func buildMultiFileTorrentBlob(name string, files []struct {
	path    []string
	length  int64
	padding bool
}) []byte {
	const pieceLen = 16384
	var total int64
	var list bytes.Buffer
	list.WriteByte('l')
	for _, f := range files {
		total += f.length
		list.WriteByte('d')
		if f.padding {
			list.WriteString("4:attr1:p")
		}
		list.WriteString("6:lengthi")
		list.WriteString(strconv.FormatInt(f.length, 10))
		list.WriteString("e4:pathl")
		for _, seg := range f.path {
			list.WriteString(strconv.Itoa(len(seg)))
			list.WriteByte(':')
			list.WriteString(seg)
		}
		list.WriteString("ee")
	}
	list.WriteByte('e')

	numPieces := 0
	if total > 0 {
		numPieces = int((total-1)/pieceLen + 1)
	}
	pieces := bytes.Repeat([]byte{0x42}, numPieces*20)
	var info bytes.Buffer
	info.WriteString("d5:files")
	info.Write(list.Bytes())
	info.WriteString("4:name")
	info.WriteString(strconv.Itoa(len(name)))
	info.WriteByte(':')
	info.WriteString(name)
	info.WriteString("12:piece lengthi")
	info.WriteString(strconv.Itoa(pieceLen))
	info.WriteString("e6:pieces")
	info.WriteString(strconv.Itoa(len(pieces)))
	info.WriteByte(':')
	info.Write(pieces)
	info.WriteByte('e')

	var root bytes.Buffer
	root.WriteString("d4:info")
	root.Write(info.Bytes())
	root.WriteByte('e')
	return root.Bytes()
}

type uploadAwareTestEngine struct {
	*controlledEngine
	ulMu         sync.Mutex
	uploadLimits []int64
	uploadErr    error
	customStart  func(context.Context, *task.Task, option.EffectiveTaskOptions, ports.SessionCallbacks) (ports.ProtocolSession, error)
}

var _ ports.GlobalUploadLimitAwareEngine = (*uploadAwareTestEngine)(nil)

func (e *uploadAwareTestEngine) SetGlobalUploadLimit(bps int64) error {
	e.ulMu.Lock()
	defer e.ulMu.Unlock()
	if e.uploadErr != nil {
		return e.uploadErr
	}
	e.uploadLimits = append(e.uploadLimits, bps)
	return nil
}

func (e *uploadAwareTestEngine) recordedUploadLimits() []int64 {
	e.ulMu.Lock()
	defer e.ulMu.Unlock()
	return slices.Clone(e.uploadLimits)
}

func (e *uploadAwareTestEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if e.customStart != nil {
		return e.customStart(ctx, t, opts, cb)
	}
	return e.controlledEngine.Start(ctx, t, opts, cb)
}

type hookableSession struct {
	mu          sync.Mutex
	opts        option.EffectiveTaskOptions
	updates     []ports.SessionUpdate
	updateFn    func(ports.SessionUpdate) error
	snap        task.TaskProgress
	cb          ports.SessionCallbacks
	pausedCh    chan struct{}
	pauseOnce   sync.Once
	finalizedCh chan []task.TaskFile
}

var _ ports.FinalizedAwareSession = (*hookableSession)(nil)

func newHookableSession(opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) *hookableSession {
	return &hookableSession{
		opts:        opts.Clone(),
		cb:          cb,
		pausedCh:    make(chan struct{}),
		finalizedCh: make(chan []task.TaskFile, 1),
	}
}

func (s *hookableSession) Pause(_ context.Context) error {
	s.pauseOnce.Do(func() { close(s.pausedCh) })
	return nil
}

func (s *hookableSession) Cancel(_ context.Context) error {
	s.pauseOnce.Do(func() { close(s.pausedCh) })
	return nil
}

func (s *hookableSession) UpdateOptions(update ports.SessionUpdate) error {
	s.mu.Lock()
	fn := s.updateFn
	s.mu.Unlock()
	if fn != nil {
		if err := fn(update); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.opts = update.Options.Clone()
	cp := ports.SessionUpdate{Options: update.Options.Clone()}
	if u, ok := update.URIs.Get(); ok {
		cp.URIs = algebraic.Some(slices.Clone(u))
	}
	if p, ok := update.FilePriorities.Get(); ok {
		cp.FilePriorities = algebraic.Some(slices.Clone(p))
	}
	s.updates = append(s.updates, cp)
	s.mu.Unlock()
	return nil
}

func (s *hookableSession) Snapshot() task.TaskProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap.Clone()
}

func (s *hookableSession) Peers() []ports.PeerInfo { return nil }

func (s *hookableSession) OnFinalized(finalFiles []task.TaskFile) error {
	select {
	case s.finalizedCh <- slices.Clone(finalFiles):
	default:
	}
	return nil
}

func (s *hookableSession) setSnapshot(p task.TaskProgress) {
	s.mu.Lock()
	s.snap = p.Clone()
	s.mu.Unlock()
}

func (s *hookableSession) recordedUpdates() []ports.SessionUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.updates)
}

func TestScheduler_EnabledProtocols(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero scheduler.Scheduler
	if got := zero.EnabledProtocols(); got != nil {
		t.Fatalf("zero EnabledProtocols() = %v, want nil", got)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eSFTP := newControlledEngine(task.ProtocolSFTP, fs, clk)
		eBT1 := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		eHTTP := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eBT2 := newControlledEngine(task.ProtocolBitTorrent, fs, clk)

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(11),
			Engines:          []ports.ProtocolEngine{eSFTP, eBT1, eHTTP, eBT2},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		got := sched.EnabledProtocols()
		want := []task.Protocol{task.ProtocolHTTP, task.ProtocolBitTorrent, task.ProtocolSFTP}
		if !slices.Equal(got, want) {
			t.Fatalf("EnabledProtocols() = %v, want %v", got, want)
		}
		got[0] = task.ProtocolS3
		if !slices.Equal(sched.EnabledProtocols(), want) {
			t.Fatal("EnabledProtocols() mutated internal state")
		}
	})
}

func TestScheduler_GetEffectiveOptionsBackfillsDirAndTempDir(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		defaultDir := mustDir(t, "/srv/default-dl", pathalg.LocalPathFlavorPOSIX)
		defaultTmp := mustDir(t, "/srv/default-tmp", pathalg.LocalPathFlavorPOSIX)

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(12),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: defaultDir,
			DefaultTempDir:   algebraic.Some(defaultTmp),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		tk1, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:   []string{"https://example.com/a.bin"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI(tk1): %v", err)
		}
		eff1, err := sched.GetEffectiveOptions(ctx, tk1.GID)
		if err != nil {
			t.Fatalf("GetEffectiveOptions(tk1): %v", err)
		}
		if d, ok := eff1.Dir.Get(); !ok || d != "/srv/default-dl" {
			t.Fatalf("eff1.Dir = (%q, %v), want /srv/default-dl", d, ok)
		}
		if td, ok := eff1.TempDir.Get(); !ok || td != "/srv/default-tmp" {
			t.Fatalf("eff1.TempDir = (%q, %v), want /srv/default-tmp", td, ok)
		}

		tk2, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/b.bin"},
			Options: option.TaskOptionLayer{
				Dir:     algebraic.Some("/srv/custom-dl"),
				TempDir: algebraic.Some("/srv/custom-tmp"),
			},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI(tk2): %v", err)
		}
		eff2, err := sched.GetEffectiveOptions(ctx, tk2.GID)
		if err != nil {
			t.Fatalf("GetEffectiveOptions(tk2): %v", err)
		}
		if d, ok := eff2.Dir.Get(); !ok || d != "/srv/custom-dl" {
			t.Fatalf("eff2.Dir = (%q, %v), want /srv/custom-dl", d, ok)
		}
		if td, ok := eff2.TempDir.Get(); !ok || td != "/srv/custom-tmp" {
			t.Fatalf("eff2.TempDir = (%q, %v), want /srv/custom-tmp", td, ok)
		}
	})
}

func TestScheduler_GlobalUploadLimitSyncPoints(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		if err := repo.SaveGlobalOptions(ctx, option.GlobalOptionLayer{
			MaxOverallUploadLimit: algebraic.Some(mustRate(t, 512<<10)),
		}, clk.Now()); err != nil {
			t.Fatalf("SaveGlobalOptions: %v", err)
		}

		btEng := &uploadAwareTestEngine{
			controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk),
		}
		var activeSess *hookableSession
		btEng.customStart = func(_ context.Context, _ *task.Task, opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
			activeSess = newHookableSession(opts, cb)
			return activeSess, nil
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(13),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{
					MaxOverallUploadLimit: algebraic.Some(mustRate(t, 128<<10)),
				},
			},
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if got := btEng.recordedUploadLimits(); !slices.Equal(got, []int64{128 << 10}) {
			t.Fatalf("after New uploadLimits = %v, want [%d]", got, 128<<10)
		}

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		if got := btEng.recordedUploadLimits(); !slices.Equal(got, []int64{128 << 10, 512 << 10}) {
			t.Fatalf("after Bootstrap uploadLimits = %v", got)
		}

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		synctest.Wait()
		if activeSess == nil {
			t.Fatal("expected active session to start")
		}

		if err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			MaxOverallUploadLimit: algebraic.Some(mustRate(t, 1<<20)),
			MaxUploadLimit:        algebraic.Some(mustRate(t, 256<<10)),
		}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}
		if got := btEng.recordedUploadLimits(); !slices.Equal(got, []int64{128 << 10, 512 << 10, 1 << 20}) {
			t.Fatalf("after ChangeGlobalOption uploadLimits = %v", got)
		}
		updates := activeSess.recordedUpdates()
		if len(updates) == 0 || updates[len(updates)-1].Options.MaxUploadLimit.BytesPerSec() != 256<<10 {
			t.Fatalf("active session did not receive updated MaxUploadLimit: %+v", updates)
		}
		_ = tk
	})
}

func TestScheduler_PausedTorrentFilesAndSelectFileEndToEnd(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		btEng := &uploadAwareTestEngine{
			controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk),
		}
		var activeSess *hookableSession
		btEng.customStart = func(_ context.Context, _ *task.Task, opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
			activeSess = newHookableSession(opts, cb)
			return activeSess, nil
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(14),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		blob := buildMultiFileTorrentBlob("bundle", []struct {
			path    []string
			length  int64
			padding bool
		}{
			{path: []string{"doc.txt"}, length: 10000},
			{path: []string{".pad", "6384"}, length: 6384, padding: true},
			{path: []string{"video.mkv"}, length: 20000},
		})

		const paddingOnlyFileSelection = "2"
		badSel, _ := option.ParseFileSelection(paddingOnlyFileSelection)
		if _, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: blob,
			Options:  option.TaskOptionLayer{SelectFile: algebraic.Some(badSel)},
			Paused:   true,
		}); !errors.Is(err, scheduler.ErrInvalidOption) {
			t.Fatalf("AddTorrent(padding-only) err = %v, want ErrInvalidOption", err)
		}

		tk, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: blob,
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddTorrent(paused): %v", err)
		}
		assertSelectionFlags(t, "paused AddTorrent", tk.Files, true, false, true)
		if tk.Progress.NumPieces != 3 || len(tk.Progress.Bitfield) != 1 {
			t.Fatalf("paused AddTorrent piece geometry = (numPieces=%d, bf=%d), want (3, 1)", tk.Progress.NumPieces, len(tk.Progress.Bitfield))
		}

		assertPausedSelectFileBehavior(t, ctx, sched, tk.GID)

		if err := sched.Unpause(ctx, tk.GID); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		synctest.Wait()
		if activeSess == nil {
			t.Fatal("expected active session")
		}
		activeSess.cb.OnStateHint(task.StateActive)
		synctest.Wait()

		assertActiveAndSeedingSelectFileBehavior(t, ctx, sched, fs, clk, tk.GID, activeSess)
	})
}

func assertSelectionFlags(t *testing.T, label string, files []task.TaskFile, want ...bool) {
	t.Helper()
	if len(files) != len(want) {
		t.Fatalf("%s len(Files) = %d, want %d", label, len(files), len(want))
	}
	for i, w := range want {
		if files[i].Selected != w {
			t.Fatalf("%s Files[%d].Selected = %v, want %v (all=%+v)", label, i, files[i].Selected, w, files)
		}
	}
}

func assertPausedSelectFileBehavior(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gid task.GID) {
	t.Helper()
	sel3, _ := option.ParseFileSelection("3")
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{SelectFile: algebraic.Some(sel3)}); err != nil {
		t.Fatalf("ChangeOption(paused select-file=3): %v", err)
	}
	afterPaused, err := sched.GetTask(ctx, gid)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	assertSelectionFlags(t, "paused ChangeOption(3)", afterPaused.Files, false, false, true)

	sel99, _ := option.ParseFileSelection("99")
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{SelectFile: algebraic.Some(sel99)}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("ChangeOption(99) err = %v, want ErrInvalidOption", err)
	}
}

func assertActiveAndSeedingSelectFileBehavior(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	fs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	gid task.GID,
	activeSess *hookableSession,
) {
	t.Helper()
	activeSess.mu.Lock()
	activeSess.updateFn = func(_ ports.SessionUpdate) error {
		return fmt.Errorf("bt rejected selection: %w", ports.ErrInvalidArgument)
	}
	activeSess.mu.Unlock()

	sel1, _ := option.ParseFileSelection("1")
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{SelectFile: algebraic.Some(sel1)}); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("active ChangeOption session error = %v, want ErrInvalidOption", err)
	}
	unchanged, _ := sched.GetTask(ctx, gid)
	assertSelectionFlags(t, "after rejected active UpdateOptions", unchanged.Files, false, false, true)

	activeSess.mu.Lock()
	activeSess.updateFn = nil
	activeSess.mu.Unlock()
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{SelectFile: algebraic.Some(sel1)}); err != nil {
		t.Fatalf("active ChangeOption(1): %v", err)
	}
	synced, _ := sched.GetTask(ctx, gid)
	assertSelectionFlags(t, "after active ChangeOption(1)", synced.Files, true, false, false)

	partDest, _ := synced.Files[0].RelPath.WithSuffix(".part")
	writeDurableFile(t, fs, synced.TargetDir, partDest, bytes.Repeat([]byte("z"), 10000))
	activeSess.cb.OnCompleted()
	seeding := waitTaskState(t, sched, clk, gid, task.StateSeeding)
	assertCompletedLengths(t, "finalized seeding", seeding.Files, 10000, 0, 0)

	sel3, _ := option.ParseFileSelection("3")
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{SelectFile: algebraic.Some(sel3)}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("ChangeOption(select-file in StateSeeding) = %v, want ErrIllegalState", err)
	}
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{MaxUploadLimit: algebraic.Some(mustRate(t, 64<<10))}); err != nil {
		t.Fatalf("ChangeOption(max-upload-limit in StateSeeding): %v", err)
	}
}

func assertCompletedLengths(t *testing.T, label string, files []task.TaskFile, want ...int64) {
	t.Helper()
	if len(files) != len(want) {
		t.Fatalf("%s len(Files) = %d, want %d", label, len(files), len(want))
	}
	for i, w := range want {
		if files[i].CompletedLength != w {
			t.Fatalf("%s Files[%d].CompletedLength = %d, want %d", label, i, files[i].CompletedLength, w)
		}
	}
}

func TestScheduler_MultiFileProgressLivePausePersistAndRepoRollback(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		btEng := &uploadAwareTestEngine{
			controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk),
		}
		var activeSess *hookableSession
		btEng.customStart = func(_ context.Context, _ *task.Task, opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
			activeSess = newHookableSession(opts, cb)
			return activeSess, nil
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(15),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		blob := buildMultiFileTorrentBlob("set", []struct {
			path    []string
			length  int64
			padding bool
		}{
			{path: []string{"a.bin"}, length: 1000},
			{path: []string{"b.bin"}, length: 2000},
			{path: []string{"c.bin"}, length: 3000},
		})
		sel13, _ := option.ParseFileSelection("1,3")
		tk, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: blob,
			Options:  option.TaskOptionLayer{SelectFile: algebraic.Some(sel13)},
		})
		if err != nil {
			t.Fatalf("AddTorrent: %v", err)
		}
		synctest.Wait()
		if activeSess == nil {
			t.Fatal("expected session")
		}
		activeSess.cb.OnStateHint(task.StateActive)
		synctest.Wait()

		liveSnap := task.TaskProgress{
			TotalLength:          6000,
			CompletedLength:      2500,
			PieceLength:          16384,
			NumPieces:            1,
			Bitfield:             []byte{0x00},
			FileCompletedLengths: []int64{1500, 999, 1500},
		}
		activeSess.setSnapshot(task.TaskProgress{
			TotalLength:          6000,
			CompletedLength:      2700,
			PieceLength:          16384,
			NumPieces:            1,
			Bitfield:             []byte{0x00},
			FileCompletedLengths: []int64{1000, 500, 1700},
		})
		activeSess.cb.OnProgress(liveSnap)
		synctest.Wait()

		liveTask, err := sched.GetTask(ctx, tk.GID)
		if err != nil {
			t.Fatalf("GetTask(live): %v", err)
		}
		assertCompletedLengths(t, "live multi-file", liveTask.Files, 1000, 0, 1500)

		assertRepoFaultRollback(t, ctx, sched, repo, tk.GID, activeSess)

		if err := sched.Pause(ctx, tk.GID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		synctest.Wait()

		persisted, err := repo.GetTaskByGID(ctx, tk.GID)
		if err != nil {
			t.Fatalf("repo.GetTaskByGID: %v", err)
		}
		assertCompletedLengths(t, "paused persisted", persisted.Files, 1000, 0, 1700)
		if persisted.Progress.FileCompletedLengths != nil {
			t.Fatalf("transient FileCompletedLengths must be cleared after pause: %v", persisted.Progress.FileCompletedLengths)
		}
	})
}

func assertRepoFaultRollback(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	repo *sim.SimTaskRepo,
	gid task.GID,
	activeSess *hookableSession,
) {
	t.Helper()
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateTask {
			return errors.New("simulated repo failure")
		}
		return nil
	})
	err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{
		MaxUploadLimit: algebraic.Some(mustRate(t, 100<<10)),
	})
	repo.SetFaultHook(nil)
	if err == nil {
		t.Fatal("expected ChangeOption to fail on repo fault")
	}
	upd := activeSess.recordedUpdates()
	if len(upd) < 2 || !upd[len(upd)-1].Options.MaxUploadLimit.IsUnlimited() {
		t.Fatalf("expected rollback UpdateOptions to unlimited, got %+v", upd)
	}
}

func TestVerifyFileChecksumWithProgress_ThrottlingAndAlgorithms(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	dir := mustDir(t, "/verify", pathalg.LocalPathFlavorPOSIX)
	dest := mustDest(t, "big.bin.part", pathalg.LocalPathFlavorPOSIX)

	const (
		verifyProgressStepBytes = 256 * option.KiB
		multiChunkVerifyBytes   = 2*verifyProgressStepBytes + 88*option.KiB
	)
	data := make([]byte, multiChunkVerifyBytes)
	sim.FillDeterministic(77, 0, data)
	writeDurableFile(t, fs, dir, dest, data)

	s224 := sha256.Sum224(data)
	s384 := sha512.Sum384(data)
	s512 := sha512.Sum512(data)
	for _, spec := range []string{
		"sha-224=" + hex.EncodeToString(s224[:]),
		"sha-384=" + hex.EncodeToString(s384[:]),
		"sha-512=" + hex.EncodeToString(s512[:]),
	} {
		cs := mustChecksum(t, spec)
		var reports []int64
		if err := scheduler.VerifyFileChecksumWithProgress(ctx, fs, dir, dest, cs, func(v int64) {
			reports = append(reports, v)
		}); err != nil {
			t.Fatalf("VerifyFileChecksumWithProgress(%s): %v", cs.Algorithm(), err)
		}
		want := []int64{256 * 1024, 512 * 1024, 600 * 1024}
		if !slices.Equal(reports, want) {
			t.Fatalf("%s progress reports = %v, want %v", cs.Algorithm(), reports, want)
		}
	}
}

type gatedReadFS struct {
	*sim.SimScopedFS
	gateMu    sync.Mutex
	onFirst   chan struct{}
	releaseCh chan struct{}
	hooked    bool
}

func (g *gatedReadFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	return fn(&gatedRootHandle{parent: g, dir: dir})
}

type gatedRootHandle struct {
	parent *gatedReadFS
	dir    pathalg.LocalDir
}

func (h *gatedRootHandle) Flavor() pathalg.LocalPathFlavor {
	return h.parent.LocalPathFlavor()
}

func (h *gatedRootHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	var fi ports.FileInfo
	err := h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var lErr error
		fi, lErr = root.Lstat(dest)
		return lErr
	})
	return fi, err
}

func (h *gatedRootHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	var data []byte
	err := h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	return data, err
}

func (h *gatedRootHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	data, err := h.ReadFile(dest)
	if err != nil {
		return nil, err
	}
	h.parent.gateMu.Lock()
	shouldGate := !h.parent.hooked
	if shouldGate {
		h.parent.hooked = true
	}
	onFirst := h.parent.onFirst
	releaseCh := h.parent.releaseCh
	h.parent.gateMu.Unlock()
	if !shouldGate {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return &gatedReadCloser{
		reader:    bytes.NewReader(data),
		onFirst:   onFirst,
		releaseCh: releaseCh,
		gateAt:    256 * 1024,
	}, nil
}

func (h *gatedRootHandle) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	var swc ports.SyncWriteCloser
	err := h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var oErr error
		swc, oErr = root.OpenWriteNew(dest, perm)
		return oErr
	})
	return swc, err
}

func (h *gatedRootHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	return h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.MkdirAll(dest, perm)
	})
}

func (h *gatedRootHandle) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	return h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, perm)
	})
}

func (h *gatedRootHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	return h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Rename(src, dst)
	})
}

func (h *gatedRootHandle) Remove(dest pathalg.LocalRootedDest) error {
	return h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Remove(dest)
	})
}

func (h *gatedRootHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	return h.parent.SimScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.SyncDir(dest)
	})
}

type gatedReadCloser struct {
	reader    *bytes.Reader
	readBytes int64
	gateAt    int64
	gated     bool
	onFirst   chan struct{}
	releaseCh chan struct{}
}

func (r *gatedReadCloser) Read(p []byte) (int, error) {
	if !r.gated && r.readBytes >= r.gateAt {
		r.gated = true
		close(r.onFirst)
		<-r.releaseCh
	}
	n, err := r.reader.Read(p)
	r.readBytes += int64(n)
	return n, err
}

func (r *gatedReadCloser) Close() error { return nil }

func TestScheduler_VerifyProgressLiveAndZeroOnDoneAndCancel(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		gfs := &gatedReadFS{
			SimScopedFS: baseFS,
			onFirst:     make(chan struct{}),
			releaseCh:   make(chan struct{}),
		}
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		payload := make([]byte, 320*1024)
		sim.FillDeterministic(91, 0, payload)
		sum512 := sha512.Sum512(payload)
		cs := mustChecksum(t, "sha-512="+hex.EncodeToString(sum512[:]))

		eng := newControlledEngine(task.ProtocolHTTP, baseFS, clk)
		eng.setPayload("https://example.com/ver.bin", payload)

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               gfs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(16),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/ver.bin"},
			Options: option.TaskOptionLayer{Checksum: algebraic.Some(cs)},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}

		<-gfs.onFirst
		synctest.Wait()
		assertVerifyingProgressAndRejectSelectFile(t, ctx, sched, tk.GID, 256*1024)

		close(gfs.releaseCh)
		done := waitTaskState(t, sched, clk, tk.GID, task.StateCompleted)
		if done.Progress.VerifiedLength != 0 {
			t.Fatalf("completed task VerifiedLength = %d, want 0", done.Progress.VerifiedLength)
		}

		gfs.gateMu.Lock()
		gfs.hooked = false
		gfs.onFirst = make(chan struct{})
		gfs.releaseCh = make(chan struct{})
		gfs.gateMu.Unlock()

		eng.setPayload("https://example.com/ver2.bin", payload)
		tk2, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/ver2.bin"},
			Options: option.TaskOptionLayer{Checksum: algebraic.Some(cs)},
		})
		if err != nil {
			t.Fatalf("AddURI(tk2): %v", err)
		}
		<-gfs.onFirst
		synctest.Wait()

		if err := conc.RunWait(ctx, func(nCtx context.Context, n *conc.Nursery) error {
			if err := sched.Pause(nCtx, tk2.GID, false); err != nil {
				return err
			}
			close(gfs.releaseCh)
			return nil
		}); err != nil {
			t.Fatalf("Pause during verifying: %v", err)
		}
		synctest.Wait()

		paused2, err := sched.GetTask(ctx, tk2.GID)
		if err != nil {
			t.Fatalf("GetTask(paused2): %v", err)
		}
		if paused2.State != task.StatePaused || paused2.Progress.VerifiedLength != 0 {
			t.Fatalf("paused verifying task = (state=%s, verified=%d), want (paused, 0)", paused2.State, paused2.Progress.VerifiedLength)
		}
	})
}

func assertVerifyingProgressAndRejectSelectFile(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	gid task.GID,
	wantVerified int64,
) {
	t.Helper()
	mid, err := sched.GetTask(ctx, gid)
	if err != nil {
		t.Fatalf("GetTask(verifying): %v", err)
	}
	if mid.State != task.StateVerifying || mid.Progress.VerifiedLength != wantVerified {
		t.Fatalf("mid = (state=%s, verified=%d), want (verifying, %d)", mid.State, mid.Progress.VerifiedLength, wantVerified)
	}
	sel1, _ := option.ParseFileSelection("1")
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{
		SelectFile: algebraic.Some(sel1),
	}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("ChangeOption(select-file in StateVerifying) = %v, want ErrIllegalState", err)
	}
}

func buildSingleFileTorrentBlob(name string, length int64) []byte {
	const pieceLen = 16384
	numPieces := 0
	if length > 0 {
		numPieces = int((length-1)/pieceLen + 1)
	}
	pieces := bytes.Repeat([]byte{0x55}, numPieces*20)
	var info bytes.Buffer
	info.WriteString("d6:lengthi")
	info.WriteString(strconv.FormatInt(length, 10))
	info.WriteString("e4:name")
	info.WriteString(strconv.Itoa(len(name)))
	info.WriteByte(':')
	info.WriteString(name)
	info.WriteString("12:piece lengthi")
	info.WriteString(strconv.Itoa(pieceLen))
	info.WriteString("e6:pieces")
	info.WriteString(strconv.Itoa(len(pieces)))
	info.WriteByte(':')
	info.Write(pieces)
	info.WriteByte('e')

	var root bytes.Buffer
	root.WriteString("d4:info")
	root.Write(info.Bytes())
	root.WriteByte('e')
	return root.Bytes()
}

func TestScheduler_PausedSingleFileOutOverrideAndGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		btEng := &uploadAwareTestEngine{
			controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk),
		}
		var startedTask *task.Task
		var activeSess *hookableSession
		btEng.customStart = func(_ context.Context, tk *task.Task, opts option.EffectiveTaskOptions, cb ports.SessionCallbacks) (ports.ProtocolSession, error) {
			cp := tk.Clone()
			startedTask = &cp
			activeSess = newHookableSession(opts, cb)
			return activeSess, nil
		}

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(17),
			Engines:          []ports.ProtocolEngine{btEng},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		singleBlob := buildSingleFileTorrentBlob("orig.iso", 20480)
		tkSingle, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
			MetaBlob: singleBlob,
			Paused:   true,
		})
		if err != nil {
			t.Fatalf("AddTorrent(single): %v", err)
		}
		assertTaskSingleRelPath(t, tkSingle, "orig.iso")
		assertSingleFileOutLifecycle(t, ctx, sched, tkSingle.GID, &startedTask, &activeSess)
		assertOneFileMultiIgnoresOut(t, ctx, sched)
	})
}

func assertTaskSingleRelPath(t *testing.T, tk *task.Task, want string) {
	t.Helper()
	if tk == nil || len(tk.Files) != 1 || tk.Files[0].RelPath.SlashPath() != want {
		t.Fatalf("Files = %+v, want single RelPath %q", tk, want)
	}
}

func assertSingleFileOutLifecycle(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	gid task.GID,
	startedTask **task.Task,
	activeSess **hookableSession,
) {
	t.Helper()
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{
		Out: algebraic.Some("custom/renamed.iso"),
	}); err != nil {
		t.Fatalf("ChangeOption(out): %v", err)
	}
	afterOut, _ := sched.GetTask(ctx, gid)
	assertTaskSingleRelPath(t, afterOut, "custom/renamed.iso")

	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{
		Out: algebraic.Some(" "),
	}); err != nil {
		t.Fatalf("ChangeOption(clear out): %v", err)
	}
	afterClear, _ := sched.GetTask(ctx, gid)
	assertTaskSingleRelPath(t, afterClear, "orig.iso")

	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{
		Out: algebraic.Some("final/custom.iso"),
	}); err != nil {
		t.Fatalf("ChangeOption(out 2): %v", err)
	}
	if err := sched.Unpause(ctx, gid); err != nil {
		t.Fatalf("Unpause: %v", err)
	}
	synctest.Wait()
	assertTaskSingleRelPath(t, *startedTask, "final/custom.iso")

	sess := *activeSess
	sess.cb.OnStateHint(task.StateActive)
	sess.setSnapshot(task.TaskProgress{
		TotalLength:     20480,
		CompletedLength: 4096,
		PieceLength:     16384,
		NumPieces:       2,
		Bitfield:        []byte{0x00},
	})
	if err := sched.Pause(ctx, gid, false); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	synctest.Wait()
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{
		Out: algebraic.Some("too-late.iso"),
	}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("ChangeOption(out after partial data) = %v, want ErrIllegalState", err)
	}
}

func assertOneFileMultiIgnoresOut(t *testing.T, ctx context.Context, sched *scheduler.Scheduler) {
	t.Helper()
	oneFileMultiBlob := buildMultiFileTorrentBlob("folder", []struct {
		path    []string
		length  int64
		padding bool
	}{{path: []string{"only.bin"}, length: 1024}})
	tkMulti, err := sched.AddTorrent(ctx, scheduler.AddTorrentRequest{
		MetaBlob: oneFileMultiBlob,
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("AddTorrent(1-file multi): %v", err)
	}
	if err := sched.ChangeOption(ctx, tkMulti.GID, option.TaskOptionLayer{
		Out: algebraic.Some("should-not-override.bin"),
	}); err != nil {
		t.Fatalf("ChangeOption(out on 1-file multi): %v", err)
	}
	afterMulti, _ := sched.GetTask(ctx, tkMulti.GID)
	assertTaskSingleRelPath(t, afterMulti, "folder/only.bin")
}

func TestScheduler_ChangeGlobalOptionAtomicRollback(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng1 := &uploadAwareTestEngine{controlledEngine: newControlledEngine(task.ProtocolBitTorrent, fs, clk)}
		eng2 := &uploadAwareTestEngine{controlledEngine: newControlledEngine(task.ProtocolHTTP, fs, clk)}

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(18),
			Engines:          []ports.ProtocolEngine{eng1, eng2},
			DefaultTargetDir: mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 256<<10)),
			MaxOverallUploadLimit:   algebraic.Some(mustRate(t, 128<<10)),
		}); err != nil {
			t.Fatalf("baseline ChangeGlobalOption: %v", err)
		}

		assertGlobalOptionRollbackOnEngineError(t, ctx, sched, repo, eng1, eng2)

		assertGlobalOptionRollbackOnRepoFault(t, ctx, sched, repo, eng2)
	})
}

func assertGlobalOptionRollbackOnEngineError(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	repo *sim.SimTaskRepo,
	eng1, eng2 *uploadAwareTestEngine,
) {
	t.Helper()
	eng2.ulMu.Lock()
	eng2.uploadErr = errors.New("simulated upload limit rejection")
	eng2.ulMu.Unlock()

	err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxOverallDownloadLimit: algebraic.Some(mustRate(t, 512<<10)),
		MaxOverallUploadLimit:   algebraic.Some(mustRate(t, 64<<10)),
		MaxConcurrentDownloads:  algebraic.Some(9),
	})
	eng2.ulMu.Lock()
	eng2.uploadErr = nil
	eng2.ulMu.Unlock()
	if err == nil {
		t.Fatal("expected ChangeGlobalOption to fail when engine rejects upload limit")
	}

	gotEng1 := eng1.recordedUploadLimits()
	wantEng1 := []int64{0, 128 << 10, 64 << 10, 128 << 10}
	if !slices.Equal(gotEng1, wantEng1) {
		t.Fatalf("eng1 uploadLimits = %v, want %v", gotEng1, wantEng1)
	}
	effGlobal, dynGlobal, err := sched.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("GetGlobalOptions: %v", err)
	}
	if effGlobal.MaxOverallDownloadLimit.BytesPerSec() != 256<<10 ||
		effGlobal.MaxOverallUploadLimit.BytesPerSec() != 128<<10 ||
		effGlobal.MaxConcurrentDownloads != option.DefaultMaxConcurrentDownloads ||
		dynGlobal.MaxConcurrentDownloads.IsSome() {
		t.Fatalf("global options mutated on engine error: eff=%+v dyn=%+v", effGlobal, dynGlobal)
	}
	persisted, err := repo.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("repo.GetGlobalOptions: %v", err)
	}
	persistedUp, hasUp := persisted.MaxOverallUploadLimit.Get()
	if persisted.MaxConcurrentDownloads.IsSome() || !hasUp || persistedUp.BytesPerSec() != 128<<10 {
		t.Fatalf("repo persisted partial global options: %+v", persisted)
	}
}

func assertGlobalOptionRollbackOnRepoFault(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	repo *sim.SimTaskRepo,
	eng2 *uploadAwareTestEngine,
) {
	t.Helper()
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpSaveGlobalOptions {
			return errors.New("simulated sqlite failure")
		}
		return nil
	})
	err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
		MaxOverallUploadLimit: algebraic.Some(mustRate(t, 32<<10)),
	})
	repo.SetFaultHook(nil)
	if err == nil {
		t.Fatal("expected ChangeGlobalOption to fail on repo fault")
	}
	gotEng2 := eng2.recordedUploadLimits()
	if len(gotEng2) == 0 || gotEng2[len(gotEng2)-1] != 128<<10 {
		t.Fatalf("eng2 not rolled back after repo fault: %v", gotEng2)
	}
}

func TestScheduler_GetEffectiveOptionsDoesNotBackfillTempDirForExistingTaskWithoutTempDir(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		defaultDir := mustDir(t, "/srv/dl", pathalg.LocalPathFlavorPOSIX)

		sched1, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(19),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: defaultDir,
		})
		if err != nil {
			t.Fatalf("scheduler.New(1): %v", err)
		}
		tk, err := sched1.AddURI(ctx, scheduler.AddURIRequest{
			URIs:   []string{"https://example.com/no-temp.bin"},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		if err := sched1.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown(1): %v", err)
		}

		sched2, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(20),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: defaultDir,
			DefaultTempDir:   algebraic.Some(mustDir(t, "/srv/new-tmp", pathalg.LocalPathFlavorPOSIX)),
		})
		if err != nil {
			t.Fatalf("scheduler.New(2): %v", err)
		}
		defer func() { _ = sched2.Shutdown(ctx) }()
		if err := sched2.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap(2): %v", err)
		}

		eff, err := sched2.GetEffectiveOptions(ctx, tk.GID)
		if err != nil {
			t.Fatalf("GetEffectiveOptions: %v", err)
		}
		if td, ok := eff.TempDir.Get(); ok {
			t.Fatalf("eff.TempDir = %q, want None for persisted task created with TargetDir workdir", td)
		}
		if d, ok := eff.Dir.Get(); !ok || d != "/srv/dl" {
			t.Fatalf("eff.Dir = (%q, %v), want /srv/dl", d, ok)
		}
	})
}
