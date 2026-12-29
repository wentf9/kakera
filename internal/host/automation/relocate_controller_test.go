package automation_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
)

type fakeMoveCall struct {
	TaskID     task.TaskID
	Dir        string
	AutoResume bool
	Resume     bool
}

type fakeRelocateTaskBackend struct {
	mu              sync.Mutex
	tasks           map[task.TaskID]*task.Task
	order           []task.TaskID
	searchOmitFiles bool
	searchCalls     int
	getCalls        int
	getErrFn        func(id task.TaskID) error
	moveCalls       []fakeMoveCall
	moveErrFn       func(id task.TaskID, dir string) error
}

func newFakeRelocateTaskBackend(tasks ...*task.Task) *fakeRelocateTaskBackend {
	b := &fakeRelocateTaskBackend{tasks: make(map[task.TaskID]*task.Task, len(tasks))}
	for _, t := range tasks {
		b.add(t)
	}
	return b
}

func (b *fakeRelocateTaskBackend) add(t *task.Task) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := t.Clone()
	if _, exists := b.tasks[cp.ID]; !exists {
		b.order = append(b.order, cp.ID)
	}
	b.tasks[cp.ID] = &cp
}

func (b *fakeRelocateTaskBackend) SearchTasks(ctx context.Context, filter automation.RelocateTaskFilter) ([]*task.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.searchCalls++
	var matched []*task.Task
	for _, id := range b.order {
		t := b.tasks[id]
		if t == nil {
			continue
		}
		if len(filter.States) > 0 && !slices.Contains(filter.States, t.State) {
			continue
		}
		if len(filter.Protocols) > 0 && !slices.Contains(filter.Protocols, t.Protocol) {
			continue
		}
		cp := t.Clone()
		if b.searchOmitFiles {
			cp.Files = nil
		}
		matched = append(matched, &cp)
	}
	if filter.Offset >= len(matched) {
		return nil, nil
	}
	matched = matched[filter.Offset:]
	if filter.Limit > 0 && len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	return matched, nil
}

func (b *fakeRelocateTaskBackend) GetTask(ctx context.Context, id task.TaskID) (*task.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getCalls++
	if b.getErrFn != nil {
		if err := b.getErrFn(id); err != nil {
			return nil, err
		}
	}
	t, ok := b.tasks[id]
	if !ok {
		return nil, ports.ErrNotFound
	}
	cp := t.Clone()
	return &cp, nil
}

func (b *fakeRelocateTaskBackend) MoveLocation(
	ctx context.Context,
	id task.TaskID,
	dir string,
	autoResume, resume bool,
) (*task.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.moveErrFn != nil {
		if err := b.moveErrFn(id, dir); err != nil {
			return nil, err
		}
	}
	t, ok := b.tasks[id]
	if !ok {
		return nil, ports.ErrNotFound
	}
	b.moveCalls = append(b.moveCalls, fakeMoveCall{
		TaskID: id, Dir: dir, AutoResume: autoResume, Resume: resume,
	})
	flavor := t.TargetDir.Flavor()
	if parsed, err := automation.ParseRelocateLocalDir(dir, flavor); err == nil {
		t.TargetDir = parsed
	}
	if autoResume && resume {
		t.State = task.StateSeeding
		t.ErrorKind = task.ErrorNone
	}
	cp := t.Clone()
	return &cp, nil
}

func (b *fakeRelocateTaskBackend) moves() []fakeMoveCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.moveCalls)
}

type fakeRelocateStore struct {
	mu         sync.Mutex
	nextID     int64
	records    []automation.RelocateHistoryRecord
	pruneCalls []time.Time
	insertErr  error
	listErr    error
	pruneErr   error
}

func (s *fakeRelocateStore) InsertRelocateHistory(ctx context.Context, rec automation.RelocateHistoryRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.insertErr != nil {
		return s.insertErr
	}
	s.nextID++
	rec.ID = s.nextID
	s.records = append(s.records, rec)
	return nil
}

func (s *fakeRelocateStore) ListRelocateHistory(
	ctx context.Context,
	filter automation.RelocateHistoryFilter,
) (automation.RelocateHistoryPage, error) {
	if err := ctx.Err(); err != nil {
		return automation.RelocateHistoryPage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return automation.RelocateHistoryPage{}, s.listErr
	}
	var filtered []automation.RelocateHistoryRecord
	for i := len(s.records) - 1; i >= 0; i-- {
		r := s.records[i]
		if filter.RuleID != "" && r.RuleID != filter.RuleID {
			continue
		}
		if filter.TaskID > 0 && r.TaskID != filter.TaskID {
			continue
		}
		if filter.Action != automation.RelocateActionKindInvalid && r.Action != filter.Action {
			continue
		}
		filtered = append(filtered, r)
	}
	total := int64(len(filtered))
	if filter.Offset >= len(filtered) {
		return automation.RelocateHistoryPage{Items: []automation.RelocateHistoryRecord{}, Total: total}, nil
	}
	filtered = filtered[filter.Offset:]
	if filter.Limit > 0 && len(filtered) > filter.Limit {
		filtered = filtered[:filter.Limit]
	}
	return automation.RelocateHistoryPage{Items: slices.Clone(filtered), Total: total}, nil
}

func (s *fakeRelocateStore) PruneRelocateHistory(ctx context.Context, cutoff time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneCalls = append(s.pruneCalls, cutoff)
	if s.pruneErr != nil {
		return 0, s.pruneErr
	}
	var kept []automation.RelocateHistoryRecord
	var deleted int64
	for _, r := range s.records {
		if r.ProcessedAt.Before(cutoff) {
			deleted++
			continue
		}
		kept = append(kept, r)
	}
	s.records = kept
	return deleted, nil
}

func (s *fakeRelocateStore) snapshot() []automation.RelocateHistoryRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.records)
}

func (s *fakeRelocateStore) prunes() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.pruneCalls)
}

type busEventSubscriber struct {
	bus *events.SystemBus
}

func (s *busEventSubscriber) Subscribe(ctx context.Context) (*events.SystemSubscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.bus.Subscribe()
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func makeSimpleRelocateTask(t *testing.T, id task.TaskID, dir, rel string, data []byte) *task.Task {
	t.Helper()
	segs := strings.Split(rel, "/")
	name := segs[0]
	filePath := segs
	if len(segs) > 1 {
		filePath = segs[1:]
	}
	return makeBTTaskFromSpecs(t, int64(id), dir, name, 16384, []testTorrentFileSpec{{Path: filePath, Data: data}}, []bool{true})
}

func relocateEventMeta(seq uint64, at time.Time) events.EventMeta {
	m, err := events.NewEventMeta(seq, at)
	if err != nil {
		panic(err)
	}
	return m
}

func TestRelocateControllerFailClosedAndConfigBounds(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Zero-value and nil receivers fail closed.
	var nilCtrl *automation.RelocateController
	var zeroCtrl automation.RelocateController
	for _, c := range []*automation.RelocateController{nilCtrl, &zeroCtrl} {
		if c.IsValid() || c.Enabled() {
			t.Fatalf("expected invalid/disabled for zero or nil controller")
		}
		if err := c.Start(context.Background()); !errors.Is(err, automation.ErrControllerClosed) {
			t.Fatalf("Start err = %v, want ErrControllerClosed", err)
		}
		if _, err := c.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{}); !errors.Is(err, automation.ErrControllerClosed) {
			t.Fatalf("ReconcileNow err = %v, want ErrControllerClosed", err)
		}
		if _, err := c.TestRule(context.Background(), automation.RelocateTestRequest{RuleID: "r1"}); !errors.Is(err, automation.ErrControllerClosed) {
			t.Fatalf("TestRule err = %v, want ErrControllerClosed", err)
		}
		if _, err := c.ListHistory(context.Background(), automation.RelocateHistoryFilter{}); !errors.Is(err, automation.ErrControllerClosed) {
			t.Fatalf("ListHistory err = %v, want ErrControllerClosed", err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close err = %v", err)
		}
		_ = c.Status()
		_ = c.Metrics()
	}

	rfs := newRealRelocateFS()
	clk := newManualWatchClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend()
	store := &fakeRelocateStore{}
	httpProv := &testHTTPProvider{client: &http.Client{}}
	root := t.TempDir()
	srcRoot := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	baseRule := func(id string) automation.RelocateRuleConfig {
		return automation.RelocateRuleConfig{
			ID:       id,
			Match:    automation.RelocateMatchConfig{SourcePrefixes: []string{srcRoot}},
			Locators: []automation.RelocateLocatorConfig{{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}}},
		}
	}

	oversizeBytes, err := option.NewByteSize(automation.MaxRelocateResponseBytes + 1)
	if err != nil {
		t.Fatalf("NewByteSize: %v", err)
	}
	badConfigs := []struct {
		name string
		cfg  automation.RelocateControllerConfig
		want error
	}{
		{"missing_deps", automation.RelocateControllerConfig{}, automation.ErrInvalidArgument},
		{"small_poll", automation.RelocateControllerConfig{
			Clock: clk, FS: rfs, Tasks: backend, Store: store, HTTP: httpProv,
			PollInterval: algebraic.FromStdDuration(500 * time.Millisecond),
		}, automation.ErrInvalidArgument},
		{"oversize_resp", automation.RelocateControllerConfig{
			Clock: clk, FS: rfs, Tasks: backend, Store: store, HTTP: httpProv,
			MaxResponseBytes: oversizeBytes,
		}, automation.ErrInvalidArgument},
		{"bad_retention", automation.RelocateControllerConfig{
			Clock: clk, FS: rfs, Tasks: backend, Store: store, HTTP: httpProv,
			HistoryRetentionDays: automation.MaxRelocateHistoryRetentionDays + 1,
		}, automation.ErrInvalidArgument},
		{"dup_rule", automation.RelocateControllerConfig{
			Clock: clk, FS: rfs, Tasks: backend, Store: store, HTTP: httpProv,
			Rules: []automation.RelocateRuleConfig{baseRule("dup"), baseRule("dup")},
		}, automation.ErrConflict},
	}
	for _, tc := range badConfigs {
		if _, err := automation.NewRelocateController(tc.cfg); !errors.Is(err, tc.want) {
			t.Fatalf("%s err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestRelocateControllerLifecycleStartCloseAndDisabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	rfs := newRealRelocateFS()
	clk := newManualWatchClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend()
	store := &fakeRelocateStore{}
	httpProv := &testHTTPProvider{client: &http.Client{}}
	root := t.TempDir()
	rule := automation.RelocateRuleConfig{
		ID:       "r1",
		Match:    automation.RelocateMatchConfig{SourcePrefixes: []string{filepath.Join(root, "src")}},
		Locators: []automation.RelocateLocatorConfig{{Type: automation.RelocateLocatorLocalScan, Roots: []string{filepath.Join(root, "dst")}}},
	}

	disabledCtrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: false, Clock: clk, FS: rfs, Tasks: backend, Store: store, HTTP: httpProv,
		Rules: []automation.RelocateRuleConfig{rule},
	})
	if err != nil {
		t.Fatalf("NewRelocateController(disabled): %v", err)
	}
	if !disabledCtrl.IsValid() || disabledCtrl.Enabled() {
		t.Fatalf("expected valid but disabled controller")
	}
	if err := disabledCtrl.Start(context.Background()); err != nil {
		t.Fatalf("Start(disabled): %v", err)
	}
	if disabledCtrl.Status().Running || disabledCtrl.Metrics().RulesActive != 0 {
		t.Fatalf("disabled controller should not report running/active")
	}
	if _, err := disabledCtrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{RuleID: "missing"}); !errors.Is(err, automation.ErrNotFound) {
		t.Fatalf("ReconcileNow(missing) err = %v, want ErrNotFound", err)
	}
	if res, err := disabledCtrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{RuleID: "r1"}); err != nil || res.Evaluated != 0 {
		t.Fatalf("ReconcileNow(disabled) = %+v, err = %v", res, err)
	}
	if err := disabledCtrl.Close(); err != nil {
		t.Fatalf("Close(disabled): %v", err)
	}

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 16})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: rfs, Tasks: backend, Store: store, HTTP: httpProv,
		Events: &busEventSubscriber{bus: bus},
		Rules:  []automation.RelocateRuleConfig{rule},
	})
	if err != nil {
		t.Fatalf("NewRelocateController(enabled): %v", err)
	}
	var nilCtx context.Context
	if err := ctrl.Start(nilCtx); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("Start(nil) err = %v, want ErrInvalidArgument", err)
	}
	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := ctrl.Start(context.Background()); !errors.Is(err, automation.ErrControllerStarted) {
		t.Fatalf("second Start err = %v, want ErrControllerStarted", err)
	}
	if bus.Stats().ActiveSubscribers != 1 {
		t.Fatalf("expected 1 active subscriber after Start, got %d", bus.Stats().ActiveSubscribers)
	}
	waitUntil(t, 2*time.Second, "initial run", func() bool { return ctrl.Metrics().RunsTotal >= 1 })
	if !ctrl.Status().Running || ctrl.Metrics().RulesActive != 1 {
		t.Fatalf("expected running status and 1 active rule, got status=%+v metrics=%+v", ctrl.Status(), ctrl.Metrics())
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if ctrl.IsValid() || ctrl.Enabled() || ctrl.Status().Running || bus.Stats().ActiveSubscribers != 0 {
		t.Fatalf("expected closed controller & subscription torn down")
	}
	if _, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("post-close ReconcileNow err = %v, want ErrControllerClosed", err)
	}
}

func TestRelocateControllerEventDebounceAndNonBlocking(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	dstDir := filepath.Join(dstRoot, "moved")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatalf("mkdir dst: %v", err)
	}

	payload := []byte("debounced-event-relocate-payload-1234567890")
	btTask := makeSimpleRelocateTask(t, 101, srcDir, "video.mkv", payload)
	// Initially present in source so initial startup pass does not relocate.
	mustWriteFile(t, filepath.Join(srcDir, "video.mkv"), payload)

	clk := newManualWatchClock(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 32})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	backend := newFakeRelocateTaskBackend(btTask)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled:       true,
		PollInterval:  algebraic.FromStdDuration(time.Minute),
		EventDebounce: algebraic.FromStdDuration(2 * time.Second),
		Clock:         clk,
		FS:            newRealRelocateFS(),
		Tasks:         backend,
		Store:         store,
		HTTP:          &testHTTPProvider{client: &http.Client{}},
		Events:        &busEventSubscriber{bus: bus},
		Rules: []automation.RelocateRuleConfig{
			{
				ID: "ev-rule",
				Match: automation.RelocateMatchConfig{
					SourcePrefixes: []string{srcDir},
				},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 2*time.Second, "initial pass & poll timer", func() bool {
		return ctrl.Metrics().RunsTotal == 1 && clk.active.Load() >= 1
	})
	if len(backend.moves()) != 0 {
		t.Fatalf("expected 0 moves while source still present")
	}

	// Simulate external move: remove source file and place at dstDir.
	if err := os.Remove(filepath.Join(srcDir, "video.mkv")); err != nil {
		t.Fatalf("remove src: %v", err)
	}
	mustWriteFile(t, filepath.Join(dstDir, "video.mkv"), payload)

	// Burst of 5 TaskErrored(ErrorNotFound) events + irrelevant error event.
	for i := uint64(1); i <= 5; i++ {
		ev, err := events.NewTaskErrored(relocateEventMeta(i, clk.Now()), btTask.ID, task.ErrorNotFound, "missing")
		if err != nil {
			t.Fatalf("NewTaskErrored: %v", err)
		}
		if err := bus.Publish(ev); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}
	netEv, _ := events.NewTaskErrored(relocateEventMeta(6, clk.Now()), btTask.ID, task.ErrorNetwork, "net")
	_ = bus.Publish(netEv)

	// Wait until debounce timer is armed (active timers: poll + debounce == 2).
	waitUntil(t, 2*time.Second, "debounce timer armed", func() bool {
		return clk.active.Load() >= 2
	})
	if ctrl.Metrics().RunsTotal != 1 {
		t.Fatalf("expected no reconcile before debounce elapses, got runs=%d", ctrl.Metrics().RunsTotal)
	}

	// Advance 1s and emit 3 more events: must NOT reset debounce timer (no starvation).
	clk.Advance(time.Second)
	for i := uint64(7); i <= 9; i++ {
		ev, _ := events.NewTaskErrored(relocateEventMeta(i, clk.Now()), btTask.ID, task.ErrorNotFound, "missing")
		_ = bus.Publish(ev)
	}
	if ctrl.Metrics().RunsTotal != 1 {
		t.Fatalf("expected still 1 run after 1s, got %d", ctrl.Metrics().RunsTotal)
	}

	// Advance remaining 1s -> single debounced pass fires!
	clk.Advance(time.Second)
	waitUntil(t, 2*time.Second, "debounced reconcile", func() bool {
		return ctrl.Metrics().RunsTotal >= 2
	})
	if got := ctrl.Metrics().RunsTotal; got != 2 {
		t.Fatalf("expected exactly 1 debounced pass (total 2), got %d", got)
	}
	moves := backend.moves()
	if len(moves) != 1 || moves[0].TaskID != btTask.ID || !automation.SameRelocateLocalDir(moves[0].Dir, dstDir) {
		t.Fatalf("unexpected moves: %+v", moves)
	}
	if bus.Stats().Dropped != 0 {
		t.Fatalf("expected 0 dropped bus events, got %d", bus.Stats().Dropped)
	}
}

func TestRelocateControllerPeriodicPollAndRetentionPrune(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	dstDir := filepath.Join(dstRoot, "item")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	payload := []byte("periodic-poll-payload-data-9876543210")
	btTask := makeSimpleRelocateTask(t, 202, srcDir, "episode.mkv", payload)
	mustWriteFile(t, filepath.Join(srcDir, "episode.mkv"), payload)

	t0 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	clk := newManualWatchClock(t0)
	backend := newFakeRelocateTaskBackend(btTask)
	store := &fakeRelocateStore{}
	_ = store.InsertRelocateHistory(context.Background(), automation.RelocateHistoryRecord{
		RuleID: "poll-rule", TaskID: 9, FromDir: srcDir, Action: automation.RelocateActionError,
		ProcessedAt: t0.Add(-40 * 24 * time.Hour),
	})
	_ = store.InsertRelocateHistory(context.Background(), automation.RelocateHistoryRecord{
		RuleID: "poll-rule", TaskID: 10, FromDir: srcDir, Action: automation.RelocateActionAmbiguous,
		ProcessedAt: t0.Add(-5 * 24 * time.Hour),
	})

	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled:              true,
		PollInterval:         algebraic.FromStdDuration(15 * time.Second),
		HistoryRetentionDays: 30,
		Clock:                clk,
		FS:                   newRealRelocateFS(),
		Tasks:                backend,
		Store:                store,
		HTTP:                 &testHTTPProvider{client: &http.Client{}},
		Rules: []automation.RelocateRuleConfig{
			{
				ID: "poll-rule",
				Match: automation.RelocateMatchConfig{
					SourcePrefixes: []string{srcDir},
				},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 2*time.Second, "startup prune and pass", func() bool {
		return ctrl.Metrics().RunsTotal >= 1 && len(store.prunes()) >= 1 && clk.active.Load() >= 1
	})
	if len(store.snapshot()) != 1 || store.snapshot()[0].TaskID != 10 {
		t.Fatalf("expected startup prune to delete 40d-old row, got %+v", store.snapshot())
	}

	// Move file and advance PollInterval.
	_ = os.Remove(filepath.Join(srcDir, "episode.mkv"))
	mustWriteFile(t, filepath.Join(dstDir, "episode.mkv"), payload)
	clk.Advance(15 * time.Second)
	waitUntil(t, 2*time.Second, "periodic poll relocate", func() bool {
		return ctrl.Metrics().RunsTotal >= 2 && len(backend.moves()) == 1
	})

	// Advance 24h -> periodic prune fires with exact cutoff.
	clk.Advance(automation.RelocatePruneInterval)
	waitUntil(t, 2*time.Second, "periodic retention prune", func() bool {
		return len(store.prunes()) >= 2
	})
	prunes := store.prunes()
	wantCutoff := t0.Add(15*time.Second + automation.RelocatePruneInterval).Add(-30 * 24 * time.Hour)
	if !prunes[1].Equal(wantCutoff) {
		t.Fatalf("2nd prune cutoff = %s, want %s", prunes[1], wantCutoff)
	}

	// Verify ListHistory filtering + pagination + invalid filter rejection.
	page, err := ctrl.ListHistory(context.Background(), automation.RelocateHistoryFilter{
		RuleID: "poll-rule", Action: automation.RelocateActionRelocated, Limit: 10,
	})
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].TaskID != btTask.ID {
		t.Fatalf("ListHistory filtered = %+v, err = %v", page, err)
	}
	if _, err := ctrl.ListHistory(context.Background(), automation.RelocateHistoryFilter{Limit: -1}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("ListHistory negative limit err = %v, want ErrInvalidArgument", err)
	}
}

func TestRelocateControllerMultiRuleArbitration(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dst1 := filepath.Join(root, "dst1")
	dst2 := filepath.Join(root, "dst2")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dst1, 0o755)
	_ = os.MkdirAll(dst2, 0o755)

	dataWin := []byte("rule1-wins-payload-aaaa")
	dataAmb := []byte("rule1-ambiguous-payload-bbbb")
	dataFall := []byte("rule1-zero-fallthrough-cccc")

	tWin := makeSimpleRelocateTask(t, 301, srcDir, "win.bin", dataWin)
	tAmb := makeSimpleRelocateTask(t, 302, srcDir, "amb.bin", dataAmb)
	tFall := makeSimpleRelocateTask(t, 303, srcDir, "fall.bin", dataFall)

	// tWin uniquely in dst1/a AND also in dst2/a -> Rule 1 must win dst1/a!
	mustWriteFile(t, filepath.Join(dst1, "a", "win.bin"), dataWin)
	mustWriteFile(t, filepath.Join(dst2, "a", "win.bin"), dataWin)

	// tAmb has 2 copies in dst1 -> Rule 1 hits ambiguous and MUST fail-closed (not fall through to Rule 2 dst2/amb)!
	mustWriteFile(t, filepath.Join(dst1, "amb1", "amb.bin"), dataAmb)
	mustWriteFile(t, filepath.Join(dst1, "amb2", "amb.bin"), dataAmb)
	mustWriteFile(t, filepath.Join(dst2, "amb", "amb.bin"), dataAmb)

	// tFall has 0 copies in dst1 -> falls through to Rule 2 dst2/fall!
	mustWriteFile(t, filepath.Join(dst2, "fall", "fall.bin"), dataFall)

	// Rule 1 also has an HTTP 500 locator[0] before local_scan locator[1] to verify error fallthrough within a rule.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	clk := newManualWatchClock(time.Date(2026, 5, 1, 13, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(tWin, tAmb, tFall)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &testHTTPProvider{client: srv.Client()},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:    "rule-1",
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{
						Type: automation.RelocateLocatorHTTPJSON,
						URL:  srv.URL + "/done",
						ExtractSpec: &automation.RelocateJSONExtractSpec{
							Extract: []automation.RelocateJSONExtractEntry{{Path: "dir"}},
						},
						AllowedRoots: []string{dst1},
					},
					{Type: automation.RelocateLocatorLocalScan, Roots: []string{dst1}},
				},
			},
			{
				ID:    "rule-2",
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorLocalScan, Roots: []string{dst2}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	res, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil {
		t.Fatalf("ReconcileNow: %v", err)
	}
	if res.Relocated != 2 || res.Ambiguous != 1 || res.Errors != 0 {
		t.Fatalf("unexpected counts: %+v", res)
	}
	moves := backend.moves()
	if len(moves) != 2 {
		t.Fatalf("expected 2 moves (tWin + tFall, NOT tAmb), got %+v", moves)
	}
	byTask := make(map[task.TaskID]string, len(moves))
	for _, m := range moves {
		byTask[m.TaskID] = m.Dir
	}
	if !automation.SameRelocateLocalDir(byTask[tWin.ID], filepath.Join(dst1, "a")) {
		t.Fatalf("tWin expected dst1/a from rule-1, got %q", byTask[tWin.ID])
	}
	if !automation.SameRelocateLocalDir(byTask[tFall.ID], filepath.Join(dst2, "fall")) {
		t.Fatalf("tFall expected dst2/fall from rule-2, got %q", byTask[tFall.ID])
	}
	if _, moved := byTask[tAmb.ID]; moved {
		t.Fatalf("tAmb must NOT be moved on ambiguity")
	}
}

func TestRelocateControllerMultiTaskLocalScanBatching(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(filepath.Join(dstRoot, "subA"), 0o755)
	_ = os.MkdirAll(filepath.Join(dstRoot, "subB"), 0o755)
	_ = os.MkdirAll(filepath.Join(dstRoot, "subC"), 0o755)

	d1 := []byte("batch-task-1-content-1111")
	d2 := []byte("batch-task-2-content-2222")
	d3 := []byte("batch-task-3-content-3333")
	t1 := makeSimpleRelocateTask(t, 401, srcDir, "f1.mkv", d1)
	t2 := makeSimpleRelocateTask(t, 402, srcDir, "f2.mkv", d2)
	t3 := makeSimpleRelocateTask(t, 403, srcDir, "f3.mkv", d3)
	mustWriteFile(t, filepath.Join(dstRoot, "subA", "f1.mkv"), d1)
	mustWriteFile(t, filepath.Join(dstRoot, "subB", "f2.mkv"), d2)
	mustWriteFile(t, filepath.Join(dstRoot, "subC", "f3.mkv"), d3)

	cfs := &countingRelocateFS{realRelocateFS: newRealRelocateFS(), counts: make(map[string]int)}
	backend := newFakeRelocateTaskBackend(t1, t2, t3)
	backend.searchOmitFiles = true // also exercises lazy GetTask hydration!
	store := &fakeRelocateStore{}
	clk := newManualWatchClock(time.Date(2026, 5, 1, 14, 0, 0, 0, time.UTC))

	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: cfs, Tasks: backend, Store: store,
		HTTP: &testHTTPProvider{client: &http.Client{}},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:    "scan-batch",
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	res, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil {
		t.Fatalf("ReconcileNow: %v", err)
	}
	if res.Relocated != 3 || len(backend.moves()) != 3 {
		t.Fatalf("expected 3 relocated tasks, got res=%+v moves=%d", res, len(backend.moves()))
	}
	// Single-pass walk reads each dir ONCE (root ".", subA, subB, subC), not 3 times!
	for _, dirName := range []string{".", "subA", "subB", "subC"} {
		if got := cfs.counts[dirName]; got != 1 {
			t.Fatalf("expected ReadDir(%q) == 1 for single-pass multi-task walk, got %d (all=%v)", dirName, got, cfs.counts)
		}
	}
}

func TestRelocateControllerPushHintsAndConfinement(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	allowedRoot := filepath.Join(root, "allowed")
	outsideRoot := filepath.Join(root, "outside")
	inRootDir := filepath.Join(allowedRoot, "movie")
	inRootDup := filepath.Join(allowedRoot, "movie-dup")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(inRootDir, 0o755)
	_ = os.MkdirAll(outsideRoot, 0o755)

	payload := []byte("hint-o1-relocate-payload-7777")
	t1 := makeSimpleRelocateTask(t, 501, srcDir, "film.mkv", payload)
	mustWriteFile(t, filepath.Join(outsideRoot, "film.mkv"), payload)

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	clk := newManualWatchClock(time.Date(2026, 5, 1, 15, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &testHTTPProvider{client: srv.Client()},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:    "hint-rule",
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{
						Type: automation.RelocateLocatorHTTPJSON,
						URL:  srv.URL + "/list",
						ExtractSpec: &automation.RelocateJSONExtractSpec{
							ItemsPath: "items",
							Extract:   []automation.RelocateJSONExtractEntry{{Path: "dir"}},
						},
						AllowedRoots: []string{allowedRoot},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	// 1. Out-of-root hint must be rejected fail-closed (no relocation).
	resOut, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{
		Hints: []string{outsideRoot},
	})
	if err != nil {
		t.Fatalf("ReconcileNow(outside hint): %v", err)
	}
	if resOut.Relocated != 0 || len(backend.moves()) != 0 {
		t.Fatalf("outside hint must be rejected, got res=%+v moves=%+v", resOut, backend.moves())
	}

	// 2. Two valid in-root hints -> ambiguous fail-closed without calling HTTP locator.
	mustWriteFile(t, filepath.Join(inRootDir, "film.mkv"), payload)
	mustWriteFile(t, filepath.Join(inRootDup, "film.mkv"), payload)
	hitsBefore := httpHits.Load()
	resAmb, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{
		Hints: []string{inRootDir, inRootDup},
	})
	if err != nil {
		t.Fatalf("ReconcileNow(ambiguous hints): %v", err)
	}
	if resAmb.Ambiguous != 1 || len(backend.moves()) != 0 || httpHits.Load() != hitsBefore {
		t.Fatalf("expected ambiguous hints without HTTP hit, got res=%+v hits=%d->%d", resAmb, hitsBefore, httpHits.Load())
	}

	// 3. Unique valid in-root hint -> O(1) relocate without calling HTTP locator!
	resOK, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{
		Hints: []string{inRootDir},
	})
	if err != nil {
		t.Fatalf("ReconcileNow(valid hint): %v", err)
	}
	if resOK.Relocated != 1 || len(resOK.Items) != 1 || httpHits.Load() != hitsBefore {
		t.Fatalf("expected O(1) hint relocate without HTTP hit, got res=%+v hits=%d->%d", resOK, hitsBefore, httpHits.Load())
	}
	if resOK.Items[0].LocatorKind != automation.RelocateLocatorHints || resOK.Items[0].LocatorIndex != -1 {
		t.Fatalf("expected locator_kind=hints index=-1, got %+v", resOK.Items[0])
	}
}

func TestRelocateControllerSettleDelayStabilityWindow(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstDir := filepath.Join(root, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	payload := []byte("settle-window-payload-abcdef123456")
	t1 := makeSimpleRelocateTask(t, 601, srcDir, "show.mkv", payload)
	mustWriteFile(t, filepath.Join(dstDir, "show.mkv"), payload)
	dstFile := filepath.Join(dstDir, "show.mkv")
	mt1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(dstFile, mt1, mt1); err != nil {
		t.Fatalf("Chtimes mt1: %v", err)
	}

	clk := newManualWatchClock(time.Date(2026, 5, 1, 16, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled:     true,
		SettleDelay: algebraic.FromStdDuration(10 * time.Second),
		Clock:       clk,
		FS:          newRealRelocateFS(),
		Tasks:       backend,
		Store:       store,
		HTTP:        &testHTTPProvider{client: &http.Client{}},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:    "settle-rule",
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorPathRewrite, FromPrefix: srcDir, ToPrefix: dstDir},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	// Pass 1 (t=0): first seen -> settling.
	r1, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil || r1.Settling != 1 || r1.Relocated != 0 || len(backend.moves()) != 0 {
		t.Fatalf("pass 1 expected settling, got %+v err=%v", r1, err)
	}
	if len(store.snapshot()) != 1 || store.snapshot()[0].Action != automation.RelocateActionSettling {
		t.Fatalf("pass 1 expected 1 settling history row, got %+v", store.snapshot())
	}

	// Advance +6s and bump file mtime -> resets settle timer!
	clk.Advance(6 * time.Second)
	mt2 := mt1.Add(3 * time.Second)
	if err := os.Chtimes(dstFile, mt2, mt2); err != nil {
		t.Fatalf("Chtimes mt2: %v", err)
	}
	r2, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil || r2.Settling != 1 || len(backend.moves()) != 0 {
		t.Fatalf("pass 2 (mtime changed) expected settling, got %+v err=%v", r2, err)
	}
	if len(store.snapshot()) != 1 {
		t.Fatalf("pass 2 settling history should be deduplicated (1 row), got %d", len(store.snapshot()))
	}

	// Advance +6s (total 12s from pass 1, but only 6s since mtime change < 10s) -> still settling!
	clk.Advance(6 * time.Second)
	r3, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil || r3.Settling != 1 || len(backend.moves()) != 0 {
		t.Fatalf("pass 3 (6s since reset) expected settling, got %+v err=%v", r3, err)
	}

	// Advance +4s (10s since reset >= 10s) -> stable -> relocated!
	clk.Advance(4 * time.Second)
	r4, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil || r4.Relocated != 1 || len(backend.moves()) != 1 {
		t.Fatalf("pass 4 (settled) expected relocated, got %+v err=%v", r4, err)
	}
	if len(store.snapshot()) != 2 || store.snapshot()[1].Action != automation.RelocateActionRelocated {
		t.Fatalf("expected 2 history rows (settling -> relocated), got %+v", store.snapshot())
	}
}

func TestRelocateControllerHistoryDedupDryRunAndConcurrentStateChange(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstRoot, 0o755)

	d1 := []byte("dedup-task-payload-alpha")
	d2 := []byte("concurrent-task-payload-beta")
	t1 := makeSimpleRelocateTask(t, 701, srcDir, "a.bin", d1)
	t2 := makeSimpleRelocateTask(t, 702, srcDir, "b.bin", d2)

	copyA1 := filepath.Join(dstRoot, "a1")
	copyA2 := filepath.Join(dstRoot, "a2")
	copyB := filepath.Join(dstRoot, "b1")
	mustWriteFile(t, filepath.Join(copyA1, "a.bin"), d1)
	mustWriteFile(t, filepath.Join(copyA2, "a.bin"), d1)
	mustWriteFile(t, filepath.Join(copyB, "b.bin"), d2)

	clk := newManualWatchClock(time.Date(2026, 5, 1, 17, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1, t2)
	// t2 simulates concurrent ErrIllegalState during MoveLocation; must NOT abort t1 or fail pass!
	backend.moveErrFn = func(id task.TaskID, _ string) error {
		if id == t2.ID {
			return fmt.Errorf("%w: task became active", automation.ErrIllegalState)
		}
		return nil
	}
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &testHTTPProvider{client: &http.Client{}},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:    "dedup-rule",
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	// Dry-run first: writes ZERO history rows and calls ZERO MoveLocation!
	dryRes, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{DryRun: true})
	if err != nil {
		t.Fatalf("ReconcileNow(DryRun): %v", err)
	}
	if dryRes.DryRun != 1 || dryRes.Ambiguous != 1 || len(store.snapshot()) != 0 || len(backend.moves()) != 0 {
		t.Fatalf("dry-run unexpected result=%+v history=%d moves=%d", dryRes, len(store.snapshot()), len(backend.moves()))
	}

	// Pass 1 (real): t1 ambiguous (inserts 1 history row); t2 hits concurrent ErrIllegalState (gracefully skipped).
	r1, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	if r1.Ambiguous != 1 || r1.Errors != 0 || len(store.snapshot()) != 1 {
		t.Fatalf("pass 1 expected 1 ambiguous row & 0 errors, got r1=%+v hist=%+v", r1, store.snapshot())
	}

	// Pass 2 (still ambiguous): deduplicated -> still 1 history row!
	r2, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if r2.Ambiguous != 1 || len(store.snapshot()) != 1 {
		t.Fatalf("pass 2 expected deduped history (1 row), got r2=%+v hist=%d", r2, len(store.snapshot()))
	}

	// Remove duplicate copy of t1 -> recovery to relocated inserts 2nd row!
	if err := os.RemoveAll(copyA2); err != nil {
		t.Fatalf("remove copyA2: %v", err)
	}
	r3, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil {
		t.Fatalf("pass 3: %v", err)
	}
	if r3.Relocated != 1 || len(backend.moves()) != 1 || len(store.snapshot()) != 2 {
		t.Fatalf("pass 3 expected recovery to relocated (2 rows), got r3=%+v moves=%d hist=%+v", r3, len(backend.moves()), store.snapshot())
	}
	if store.snapshot()[0].Action != automation.RelocateActionAmbiguous || store.snapshot()[1].Action != automation.RelocateActionRelocated {
		t.Fatalf("expected [ambiguous, relocated], got %+v", store.snapshot())
	}
}

func TestRelocateControllerEventStateChangedZeroDebounceAndRuleSettleOverride(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstDir := filepath.Join(root, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	payload := []byte("zero-debounce-state-changed-payload-xyz")
	t1 := makeSimpleRelocateTask(t, 750, srcDir, "track.bin", payload)
	mustWriteFile(t, filepath.Join(srcDir, "track.bin"), payload)

	clk := newManualWatchClock(time.Date(2026, 5, 1, 20, 0, 0, 0, time.UTC))
	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 16})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	zeroSettle := algebraic.FromStdDuration(0)
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled:       true,
		PollInterval:  algebraic.FromStdDuration(time.Minute),
		EventDebounce: algebraic.FromStdDuration(0),
		SettleDelay:   algebraic.FromStdDuration(30 * time.Second), // global 30s overridden by rule 0s
		Clock:         clk,
		FS:            newRealRelocateFS(),
		Tasks:         backend,
		Store:         store,
		HTTP:          &testHTTPProvider{client: &http.Client{}},
		Events:        &busEventSubscriber{bus: bus},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:          "immediate-rule",
				SettleDelay: &zeroSettle,
				Match:       automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorPathRewrite, FromPrefix: srcDir, ToPrefix: dstDir},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 2*time.Second, "initial run", func() bool { return ctrl.Metrics().RunsTotal >= 1 })

	_ = os.Remove(filepath.Join(srcDir, "track.bin"))
	mustWriteFile(t, filepath.Join(dstDir, "track.bin"), payload)

	scEv, err := events.NewTaskStateChanged(relocateEventMeta(1, clk.Now()), t1.ID, task.StateActive, task.StateSeeding)
	if err != nil {
		t.Fatalf("NewTaskStateChanged: %v", err)
	}
	if err := bus.Publish(scEv); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// With EventDebounce == 0 and rule SettleDelay == 0, relocates immediately without advancing clock!
	waitUntil(t, 2*time.Second, "immediate relocate on state changed", func() bool {
		return len(backend.moves()) == 1
	})
}

func TestRelocateControllerCanaryRuleDryRunHistoryAndOneShotDryRun(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	dst1 := filepath.Join(dstRoot, "loc1")
	dst2 := filepath.Join(dstRoot, "loc2")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dst1, 0o755)
	_ = os.MkdirAll(dst2, 0o755)

	payload := []byte("canary-rule-dry-run-payload-11223344")
	t1 := makeSimpleRelocateTask(t, 760, srcDir, "canary.mkv", payload)
	mustWriteFile(t, filepath.Join(dst1, "canary.mkv"), payload)

	clk := newManualWatchClock(time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &testHTTPProvider{client: &http.Client{}},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:     "canary-rule",
				Match:  automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Action: automation.RelocateActionConfig{DryRun: true},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	// One-shot req.DryRun == true: 0 moves, 0 history rows, 0 RunsTotal/LastRunAt mutations.
	rReqDry, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{DryRun: true})
	if err != nil || rReqDry.DryRun != 1 || len(backend.moves()) != 0 || len(store.snapshot()) != 0 {
		t.Fatalf("one-shot DryRun unexpected res=%+v moves=%d hist=%d err=%v", rReqDry, len(backend.moves()), len(store.snapshot()), err)
	}
	if ctrl.Metrics().RunsTotal != 0 || !ctrl.Status().LastRunAt.IsZero() {
		t.Fatalf("one-shot DryRun must not mutate RunsTotal or LastRunAt: metrics=%+v status=%+v", ctrl.Metrics(), ctrl.Status())
	}

	// Persistent canary rule pass 1 (req.DryRun == false): 0 moves, persists 1 dry_run history row!
	r1, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil || r1.DryRun != 1 || r1.Relocated != 0 || len(backend.moves()) != 0 {
		t.Fatalf("canary pass 1 unexpected res=%+v moves=%d err=%v", r1, len(backend.moves()), err)
	}
	if hist := store.snapshot(); len(hist) != 1 || hist[0].Action != automation.RelocateActionDryRun || !automation.SameRelocateLocalDir(hist[0].ToDir, dst1) {
		t.Fatalf("canary pass 1 expected 1 dry_run row for dst1, got %+v", hist)
	}

	// Pass 2 (same target dir): deduplicated -> still 1 history row!
	r2, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil || r2.DryRun != 1 || len(store.snapshot()) != 1 {
		t.Fatalf("canary pass 2 expected deduped history (1 row), got r2=%+v hist=%d err=%v", r2, len(store.snapshot()), err)
	}

	// Move file to a different target dir (dst2) -> dedup signature changes -> inserts 2nd dry_run row!
	_ = os.Remove(filepath.Join(dst1, "canary.mkv"))
	mustWriteFile(t, filepath.Join(dst2, "canary.mkv"), payload)
	r3, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil || r3.DryRun != 1 || len(backend.moves()) != 0 {
		t.Fatalf("canary pass 3 unexpected res=%+v moves=%d err=%v", r3, len(backend.moves()), err)
	}
	if hist := store.snapshot(); len(hist) != 2 || !automation.SameRelocateLocalDir(hist[1].ToDir, dst2) {
		t.Fatalf("canary pass 3 expected 2nd dry_run row for dst2, got %+v", hist)
	}
}

func TestRelocateControllerHydrateGetTaskErrorRecorded(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstDir := filepath.Join(root, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	d1 := []byte("hydrate-err-payload-111")
	d2 := []byte("hydrate-gone-payload-222")
	d3 := []byte("hydrate-ok-payload-333")
	tErr := makeSimpleRelocateTask(t, 771, srcDir, "err.bin", d1)
	tGone := makeSimpleRelocateTask(t, 772, srcDir, "gone.bin", d2)
	tOK := makeSimpleRelocateTask(t, 773, srcDir, "ok.bin", d3)
	mustWriteFile(t, filepath.Join(dstDir, "ok.bin"), d3)

	backend := newFakeRelocateTaskBackend(tErr, tGone, tOK)
	backend.searchOmitFiles = true
	backend.getErrFn = func(id task.TaskID) error {
		switch id {
		case tErr.ID:
			return errors.New("backend db disk io failure")
		case tGone.ID:
			return ports.ErrNotFound
		default:
			return nil
		}
	}
	store := &fakeRelocateStore{}
	clk := newManualWatchClock(time.Date(2026, 5, 2, 11, 0, 0, 0, time.UTC))

	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &testHTTPProvider{client: &http.Client{}},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:    "hydrate-rule",
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{
					{Type: automation.RelocateLocatorPathRewrite, FromPrefix: srcDir, ToPrefix: dstDir},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	res, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{})
	if err != nil {
		t.Fatalf("ReconcileNow: %v", err)
	}
	if res.Errors != 1 || res.Relocated != 1 || len(backend.moves()) != 1 {
		t.Fatalf("expected 1 error (tErr) + 1 relocated (tOK) + tGone skipped, got res=%+v moves=%d", res, len(backend.moves()))
	}
	if ctrl.Metrics().ErrorsTotal != 1 {
		t.Fatalf("expected ErrorsTotal == 1, got %d", ctrl.Metrics().ErrorsTotal)
	}
	st := ctrl.Status()
	if len(st.Rules) != 1 || st.Rules[0].ErrorsTotal != 1 || !strings.Contains(st.Rules[0].LastError, "get_task:") {
		t.Fatalf("expected rule status error & get_task LastError, got %+v", st.Rules)
	}
	hist := store.snapshot()
	if len(hist) != 2 || hist[0].Action != automation.RelocateActionError || !strings.Contains(hist[0].Detail, "get_task:") ||
		hist[1].Action != automation.RelocateActionRelocated {
		t.Fatalf("expected [error(get_task), relocated] history rows, got %+v", hist)
	}
	// Pass 2 repeats the same GetTask error on tErr: history row is deduplicated (still 2 rows).
	if _, err := ctrl.ReconcileNow(context.Background(), automation.RelocateReconcileRequest{}); err != nil {
		t.Fatalf("ReconcileNow pass 2: %v", err)
	}
	if len(store.snapshot()) != 2 {
		t.Fatalf("expected deduped get_task error history (2 rows), got %d", len(store.snapshot()))
	}
}
