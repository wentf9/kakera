package scheduler_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func mustDir(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q, %v): %v", raw, flavor, err)
	}
	return d
}

func mustDest(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q, %v): %v", raw, flavor, err)
	}
	return d
}

func mustRate(t *testing.T, bps int64) option.ByteRate {
	t.Helper()
	r, err := option.NewByteRate(bps)
	if err != nil {
		t.Fatalf("NewByteRate(%d): %v", bps, err)
	}
	return r
}

func globalOptsWith(mutate func(*option.GlobalOptions)) algebraic.Option[option.GlobalOptions] {
	g := option.DefaultGlobalOptions()
	if mutate != nil {
		mutate(&g)
	}
	return algebraic.Some(g)
}

func applyGlobalOptsMutate(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, mutate func(*scheduler.GlobalRuntimeSnapshot)) error {
	t.Helper()
	snap, err := sched.GetGlobalRuntimeSnapshot(ctx)
	if err != nil {
		return err
	}
	if mutate != nil {
		mutate(&snap)
	}
	return sched.ApplyGlobalOptions(ctx, snap)
}

func mustChecksum(t *testing.T, spec string) option.Checksum {
	t.Helper()
	c, err := option.ParseChecksum(spec)
	if err != nil {
		t.Fatalf("ParseChecksum(%q): %v", spec, err)
	}
	return c
}

func sha256Checksum(t *testing.T, data []byte) option.Checksum {
	t.Helper()
	sum := sha256.Sum256(data)
	return mustChecksum(t, "sha-256="+hex.EncodeToString(sum[:]))
}

func writeDurableFile(t *testing.T, fs *sim.SimScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, data []byte) {
	t.Helper()
	if err := fs.EnsureRoot(dir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(%s): %v", dir, err)
	}
	if dirSegs := dest.DirSegments(); len(dirSegs) > 0 {
		parent, err := pathalg.LocalRootedDestFromComponentsFor(dest.Flavor(), dirSegs...)
		if err != nil {
			t.Fatalf("parent dest: %v", err)
		}
		if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
			return root.MkdirAll(parent, 0o755)
		}); err != nil {
			t.Fatalf("MkdirAll(%s): %v", parent, err)
		}
	}
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, 0o644)
	}); err != nil {
		t.Fatalf("AtomicReplace(%s/%s): %v", dir, dest, err)
	}
}

func readFileMust(t *testing.T, fs *sim.SimScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) []byte {
	t.Helper()
	var data []byte
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		var err error
		data, err = root.ReadFile(dest)
		return err
	}); err != nil {
		t.Fatalf("ReadFile(%s/%s): %v", dir, dest, err)
	}
	return data
}

func assertFileExists(t *testing.T, fs *sim.SimScopedFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, want bool) {
	t.Helper()
	exists := false
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(dest)
		if lErr == nil {
			exists = true
			return nil
		}
		if errors.Is(lErr, ports.ErrNotFound) {
			return nil
		}
		return lErr
	})
	if err != nil && !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("Lstat(%s/%s): %v", dir, dest, err)
	}
	if exists != want {
		t.Fatalf("file %s/%s exists=%v, want %v", dir, dest, exists, want)
	}
}

type controlledEngine struct {
	protocol task.Protocol
	schemes  []string
	fs       *sim.SimScopedFS
	clock    ports.Clock

	mu           sync.Mutex
	payloadByURI map[string][]byte
	defaultBytes []byte
	stepDelay    time.Duration
	steps        int
	holdStart    bool
	panicOnStart bool
	startErr     error
	sessions     map[task.TaskID]*controlledSession
	startedOrder []task.TaskID
}

func newControlledEngine(proto task.Protocol, fs *sim.SimScopedFS, clk ports.Clock) *controlledEngine {
	schemes := []string{"http://", "https://"}
	if proto == task.ProtocolBitTorrent {
		schemes = []string{"magnet:", "bt://"}
	}
	return &controlledEngine{
		protocol:     proto,
		schemes:      schemes,
		fs:           fs,
		clock:        clk,
		payloadByURI: make(map[string][]byte),
		defaultBytes: []byte("Kakera-default-payload-bytes"),
		steps:        2,
		sessions:     make(map[task.TaskID]*controlledSession),
	}
}

func (e *controlledEngine) Protocol() task.Protocol { return e.protocol }

func (e *controlledEngine) CanHandle(uri string) bool {
	lower := strings.ToLower(uri)
	for _, s := range e.schemes {
		if strings.HasPrefix(lower, s) {
			return true
		}
	}
	return false
}

func (e *controlledEngine) setPayload(uri string, data []byte) {
	e.mu.Lock()
	e.payloadByURI[uri] = slices.Clone(data)
	e.mu.Unlock()
}

func (e *controlledEngine) sessionFor(id task.TaskID) *controlledSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sessions[id]
}

func (e *controlledEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	e.mu.Lock()
	if e.panicOnStart {
		e.mu.Unlock()
		panic("simulated engine panic")
	}
	if e.startErr != nil {
		err := e.startErr
		e.mu.Unlock()
		return nil, err
	}
	payload := e.defaultBytes
	if len(t.URIs) > 0 {
		if p, ok := e.payloadByURI[t.URIs[0]]; ok {
			payload = p
		}
	}
	hold := e.holdStart
	delay := e.stepDelay
	steps := e.steps
	e.mu.Unlock()

	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	sess := &controlledSession{
		engine:    e,
		task:      t.Clone(),
		opts:      opts.Clone(),
		cb:        cb,
		payload:   slices.Clone(payload),
		hold:      hold,
		stepDelay: delay,
		steps:     max(steps, 1),
		nursery:   nursery,
		releaseCh: make(chan struct{}),
		startedCh: make(chan struct{}),
		doneCh:    make(chan struct{}),
	}

	e.mu.Lock()
	e.sessions[t.ID] = sess
	e.startedOrder = append(e.startedOrder, t.ID)
	e.mu.Unlock()

	if err := nursery.Go(sess.run); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	return sess, nil
}

type controlledSession struct {
	engine    *controlledEngine
	task      task.Task
	cb        ports.SessionCallbacks
	payload   []byte
	hold      bool
	stepDelay time.Duration
	steps     int
	nursery   *conc.Nursery

	releaseOnce sync.Once
	releaseCh   chan struct{}
	startedCh   chan struct{}
	doneCh      chan struct{}

	mu          sync.Mutex
	opts        option.EffectiveTaskOptions
	progress    task.TaskProgress
	metrics     task.TaskLiveMetrics
	updates     []ports.SessionUpdate
	paused      bool
	canceled    bool
	failErr     error
	failKind    task.ErrorKind
	failTrigger bool
}

func (s *controlledSession) release() {
	s.releaseOnce.Do(func() { close(s.releaseCh) })
}

func (s *controlledSession) triggerError(kind task.ErrorKind, err error) {
	s.mu.Lock()
	s.failKind = kind
	s.failErr = err
	s.failTrigger = true
	s.mu.Unlock()
	s.release()
}

func (s *controlledSession) Pause(ctx context.Context) error {
	s.mu.Lock()
	s.paused = true
	s.mu.Unlock()
	s.release()
	return s.nursery.Close()
}

func (s *controlledSession) Cancel(ctx context.Context) error {
	s.mu.Lock()
	s.canceled = true
	s.mu.Unlock()
	s.release()
	return s.nursery.Close()
}

func (s *controlledSession) UpdateOptions(update ports.SessionUpdate) error {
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

func (s *controlledSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress.Clone(), s.metrics
}

func (s *controlledSession) Peers() []ports.PeerInfo {
	if s.task.Protocol == task.ProtocolBitTorrent {
		return []ports.PeerInfo{{PeerID: "peer-1", IP: "127.0.0.1", Port: 6881, Seeder: true}}
	}
	return nil
}

var _ ports.FinalizedAwareSession = (*controlledSession)(nil)

func (s *controlledSession) OnFinalized(_ []task.TaskFile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused || s.canceled || s.failTrigger {
		return errors.New("controlled session stopped")
	}
	return nil
}

func (s *controlledSession) lastUpdate() (ports.SessionUpdate, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.updates) == 0 {
		return ports.SessionUpdate{}, false
	}
	return s.updates[len(s.updates)-1], true
}

func (s *controlledSession) run(ctx context.Context) error {
	defer close(s.doneCh)
	defer s.nursery.Cancel(nil)

	isSeedingResume := s.task.State == task.StateSeeding
	total := int64(len(s.payload))
	relDest, err := s.resolveFileDest()
	if err != nil {
		s.cb.OnError(task.ErrorUnknown, err)
		return nil
	}

	if !isSeedingResume {
		meta := ports.ResolvedMetadata{
			Name:         relDest.Base(),
			TotalLength:  total,
			Files:        []task.TaskFile{{Index: 0, RelPath: relDest, Length: total, Selected: true}},
			AcceptRanges: true,
		}
		if err := s.cb.OnMetadataResolved(ctx, meta); err != nil {
			return nil
		}
		s.cb.OnStateHint(task.StateActive)
	}
	close(s.startedCh)

	if !isSeedingResume {
		if err := s.runDownloadSteps(ctx, relDest, total); err != nil {
			return nil
		}
	}

	if s.hold {
		select {
		case <-s.releaseCh:
		case <-ctx.Done():
			return nil
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	s.mu.Lock()
	fail := s.failTrigger
	failKind := s.failKind
	failErr := s.failErr
	s.mu.Unlock()
	if fail {
		s.cb.OnError(failKind, failErr)
		return nil
	}
	s.cb.OnCompleted()
	return nil
}

func (s *controlledSession) runDownloadSteps(ctx context.Context, relDest pathalg.LocalRootedDest, total int64) error {
	workDir := s.task.TempDir.OrElse(s.task.TargetDir)
	if err := s.engine.fs.EnsureRoot(workDir, 0o755); err != nil {
		s.cb.OnError(task.ErrorDiskIO, err)
		return err
	}
	partDest, err := relDest.WithSuffix(".part")
	if err != nil {
		s.cb.OnError(task.ErrorDiskIO, err)
		return err
	}

	for step := 1; step <= s.steps; step++ {
		if err := s.runOneStep(ctx, workDir, partDest, step, total); err != nil {
			return err
		}
	}
	return nil
}

func (s *controlledSession) runOneStep(
	ctx context.Context,
	workDir pathalg.LocalDir,
	partDest pathalg.LocalRootedDest,
	step int,
	total int64,
) error {
	if s.stepDelay > 0 {
		if err := s.engine.clock.Sleep(ctx, s.stepDelay); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	target := (total * int64(step)) / int64(s.steps)
	if step == s.steps {
		target = total
	}
	if err := writePartInRoot(s.engine.fs, workDir, partDest, s.payload[:target]); err != nil {
		s.cb.OnError(task.ErrorDiskIO, err)
		return err
	}
	s.recordStepProgress(target, total)
	return nil
}

func writePartInRoot(fs *sim.SimScopedFS, workDir pathalg.LocalDir, partDest pathalg.LocalRootedDest, data []byte) error {
	return fs.WithRoot(workDir, func(root ports.RootHandle) error {
		if dirSegs := partDest.DirSegments(); len(dirSegs) > 0 {
			parent, pErr := pathalg.LocalRootedDestFromComponentsFor(partDest.Flavor(), dirSegs...)
			if pErr != nil {
				return pErr
			}
			if mErr := root.MkdirAll(parent, 0o755); mErr != nil {
				return mErr
			}
		}
		return root.AtomicReplace(partDest, data, 0o644)
	})
}

func (s *controlledSession) recordStepProgress(target, total int64) {
	segs := interval.Empty()
	if target > 0 {
		segs, _ = interval.New(interval.Range{Start: 0, End: target})
	}
	snap := task.TaskProgress{
		TotalLength:     total,
		CompletedLength: target,
		Segments:        segs,
		AcceptRanges:    true,
	}
	metrics := task.TaskLiveMetrics{
		DownloadSpeed: 1024,
		Connections:   1,
	}
	s.mu.Lock()
	s.progress = snap.Clone()
	s.metrics = metrics
	s.mu.Unlock()
	s.cb.OnProgress(snap, metrics)
}

func (s *controlledSession) resolveFileDest() (pathalg.LocalRootedDest, error) {
	if len(s.task.Files) > 0 {
		return s.task.Files[0].RelPath, nil
	}
	flavor := s.engine.fs.LocalPathFlavor()
	s.mu.Lock()
	outOpt := s.opts.Out
	s.mu.Unlock()
	if outRaw, ok := outOpt.Get(); ok {
		return pathalg.ParseLocalRootedDestFor(outRaw, flavor)
	}
	name := s.task.Name
	if name == "" {
		name = "download.bin"
	}
	return pathalg.LocalRootedDestFromComponentsFor(flavor, pathalg.SanitizeFileNameFor(name, flavor))
}

func waitTaskState(t *testing.T, sched *scheduler.Scheduler, clk *sim.SynctestClock, id task.TaskID, want task.TaskStateKind) *task.Task {
	t.Helper()
	ctx := context.Background()
	for range 200 {
		tk, err := sched.GetTask(ctx, id)
		if err == nil && tk.State == want {
			return tk
		}
		_ = clk.Sleep(ctx, 10*time.Millisecond)
	}
	tk, err := sched.GetTask(ctx, id)
	t.Fatalf("timed out waiting for task %s to reach %s (got state=%v, err=%v)", id, want, tk, err)
	return nil
}

func failUpdateTimesWhen(repo *sim.SimTaskRepo, times int32, failErr error, match func(*task.Task) bool) {
	var remaining atomic.Int32
	remaining.Store(times)
	repo.SetUpdateTaskHook(func(tk *task.Task) error {
		if !match(tk) {
			return nil
		}
		if remaining.Add(-1) >= 0 {
			return failErr
		}
		return nil
	})
}
