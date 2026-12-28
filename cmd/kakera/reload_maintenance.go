package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
)

const maintenanceSearchPageSize = 500

type managedCtrl interface {
	Start(context.Context) error
	Close() error
}

type stagedCtrl[T managedCtrl] struct {
	consumed bool
	next     T
}

func (s *stagedCtrl[T]) abort() {
	if s == nil || s.consumed {
		return
	}
	s.consumed = true
	_ = s.next.Close()
}

//kakera:opaque
//kakera:failclosed
type ctrlSlot[T managedCtrl] struct {
	runCtx    context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	valid     bool
	closed    bool
	ctrl      T
	hasCtrl   bool
	prevTotal uint64
	totalFn   func(T) uint64
}

func newCtrlSlot[T managedCtrl](lifeCtx context.Context, totalFn func(T) uint64) (*ctrlSlot[T], error) {
	if lifeCtx == nil || totalFn == nil {
		return nil, fmt.Errorf("%w: incomplete maintenance controller slot", config.ErrInvalidConfig)
	}
	runCtx, cancel := context.WithCancel(lifeCtx)
	return &ctrlSlot[T]{runCtx: runCtx, cancel: cancel, valid: true, totalFn: totalFn}, nil
}

func (s *ctrlSlot[T]) checkOpen() error {
	if s == nil {
		return sys.ErrSchedulerClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.valid || s.closed {
		return sys.ErrSchedulerClosed
	}
	return s.runCtx.Err()
}

func (s *ctrlSlot[T]) commit(st *stagedCtrl[T]) error {
	if s == nil {
		st.abort()
		return sys.ErrSchedulerClosed
	}
	if st == nil || st.consumed {
		return fmt.Errorf("%w: invalid staged maintenance reload", config.ErrInvalidConfig)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.valid || s.closed {
		st.abort()
		return sys.ErrSchedulerClosed
	}
	if err := s.runCtx.Err(); err != nil {
		st.abort()
		return err
	}
	st.consumed = true
	if s.hasCtrl {
		_ = s.ctrl.Close()
		s.prevTotal += s.totalFn(s.ctrl)
		s.hasCtrl = false
	}
	s.ctrl = st.next
	s.hasCtrl = true
	if err := s.ctrl.Start(s.runCtx); err != nil {
		_ = s.ctrl.Close()
		s.hasCtrl = false
		return err
	}
	return nil
}

func (s *ctrlSlot[T]) close() error {
	if s == nil {
		return nil
	}
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed, s.valid = true, false
	if !s.hasCtrl {
		return nil
	}
	ctrl := s.ctrl
	s.hasCtrl = false
	err := ctrl.Close()
	s.prevTotal += s.totalFn(ctrl)
	return err
}

type stagedMaintenanceReload struct {
	hist    *stagedCtrl[*sys.HistoryCleanupController]
	disk    *stagedCtrl[*sys.DiskSpaceGuardController]
	prevCfg *config.Config
}

func (s *stagedMaintenanceReload) abort() {
	if s == nil {
		return
	}
	s.hist.abort()
	s.disk.abort()
	s.hist, s.disk = nil, nil
}

type maintenanceDeps struct {
	clk       ports.Clock
	fs        ports.ScopedRootFS
	listFn    func(context.Context, sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error)
	deleteFn  func(context.Context, task.TaskID) error
	inspectFn func(context.Context) ([]sys.DiskGuardTask, error)
	pauseFn   func(context.Context, task.TaskID) error
	subFn     func(context.Context) (*events.SystemSubscription, error)
	logger    *slog.Logger
}

//kakera:opaque
//kakera:failclosed
type maintenanceHolder struct {
	valid   bool
	history *ctrlSlot[*sys.HistoryCleanupController]
	disk    *ctrlSlot[*sys.DiskSpaceGuardController]
	deps    maintenanceDeps
}

func newMaintenanceHolder(lifeCtx context.Context, deps maintenanceDeps) (*maintenanceHolder, error) {
	if deps.clk == nil || deps.fs == nil || deps.listFn == nil || deps.deleteFn == nil || deps.inspectFn == nil || deps.pauseFn == nil {
		return nil, fmt.Errorf("%w: incomplete maintenanceHolder dependencies", config.ErrInvalidConfig)
	}
	hs, err := newCtrlSlot(lifeCtx, func(c *sys.HistoryCleanupController) uint64 { return c.DeletedTotal() })
	if err != nil {
		return nil, err
	}
	ds, err := newCtrlSlot(lifeCtx, func(c *sys.DiskSpaceGuardController) uint64 { return c.Snapshot().PausesTotal })
	if err != nil {
		_ = hs.close()
		return nil, err
	}
	return &maintenanceHolder{valid: true, history: hs, disk: ds, deps: deps}, nil
}

func (m *maintenanceHolder) prepareHistory(cfg *config.Config) (*stagedCtrl[*sys.HistoryCleanupController], error) {
	if m == nil || !m.valid || cfg == nil {
		return nil, sys.ErrSchedulerClosed
	}
	if err := m.history.checkOpen(); err != nil {
		return nil, err
	}
	st := cfg.Storage
	ctrl, err := sys.NewHistoryCleanupController(sys.HistoryCleanupConfig{
		Clock: m.deps.clk,
		Policy: sys.HistoryCleanupPolicy{
			MaxItems: st.HistoryMaxItems, MaxAgeDays: st.HistoryMaxAgeDays,
			Scope: sys.HistoryCleanupScope(st.HistoryCleanupScope), Interval: st.HistoryCleanupInterval,
		},
		ListCandidates: m.deps.listFn, DeleteRecord: m.deps.deleteFn, Logger: m.deps.logger,
	})
	if err != nil {
		return nil, err
	}
	return &stagedCtrl[*sys.HistoryCleanupController]{next: ctrl}, nil
}

func (m *maintenanceHolder) prepareDisk(cfg *config.Config, target pathalg.LocalDir, temp algebraic.Option[pathalg.LocalDir]) (*stagedCtrl[*sys.DiskSpaceGuardController], error) {
	if m == nil || !m.valid || cfg == nil {
		return nil, sys.ErrSchedulerClosed
	}
	if err := m.disk.checkOpen(); err != nil {
		return nil, err
	}
	minFree := cfg.Storage.DiskSpaceMinFree.Bytes()
	if minFree < 0 {
		return nil, fmt.Errorf("%w: storage.disk_space_min_free must be >= 0", config.ErrInvalidConfig)
	}
	dirs := make([]pathalg.LocalDir, 0, 2)
	if target.IsValid() {
		dirs = append(dirs, target)
	}
	if td, ok := temp.Get(); ok && td.IsValid() {
		dirs = append(dirs, td)
	}
	ctrl, err := sys.NewDiskSpaceGuardController(sys.DiskSpaceGuardConfig{
		Clock: m.deps.clk, FS: m.deps.fs,
		Policy: sys.DiskSpaceGuardPolicy{
			MinFreeBytes: uint64(minFree), CheckInterval: cfg.Storage.DiskSpaceCheckInterval, DefaultDirs: dirs,
		},
		InspectTasks: m.deps.inspectFn, PauseTask: m.deps.pauseFn, SubscribeEvents: m.deps.subFn, Logger: m.deps.logger,
	})
	if err != nil {
		return nil, err
	}
	return &stagedCtrl[*sys.DiskSpaceGuardController]{next: ctrl}, nil
}

func (m *maintenanceHolder) Apply(cfg *config.Config, target pathalg.LocalDir, temp algebraic.Option[pathalg.LocalDir]) error {
	hs, err := m.prepareHistory(cfg)
	if err != nil {
		return err
	}
	ds, err := m.prepareDisk(cfg, target, temp)
	if err != nil {
		hs.abort()
		return err
	}
	return m.Commit(&stagedMaintenanceReload{hist: hs, disk: ds})
}

func (m *maintenanceHolder) Prepare(prevCfg, nextCfg *config.Config, nextTarget pathalg.LocalDir, nextTemp algebraic.Option[pathalg.LocalDir]) (*stagedMaintenanceReload, error) {
	if m == nil {
		return nil, nil
	}
	if !m.valid || prevCfg == nil || nextCfg == nil {
		return nil, sys.ErrSchedulerClosed
	}
	prev, next := prevCfg.Storage, nextCfg.Storage
	histChanged := prev.HistoryMaxItems != next.HistoryMaxItems || prev.HistoryMaxAgeDays != next.HistoryMaxAgeDays ||
		prev.HistoryCleanupScope != next.HistoryCleanupScope || !prev.HistoryCleanupInterval.Equal(next.HistoryCleanupInterval)
	diskChanged := prev.DiskSpaceMinFree != next.DiskSpaceMinFree || !prev.DiskSpaceCheckInterval.Equal(next.DiskSpaceCheckInterval) ||
		prev.Dir != next.Dir || prev.TempDir != next.TempDir
	if !histChanged && !diskChanged {
		return nil, nil
	}
	prevCopy := cloneConfig(prevCfg)
	out := stagedMaintenanceReload{prevCfg: &prevCopy}
	if histChanged {
		hs, err := m.prepareHistory(nextCfg)
		if err != nil {
			return nil, err
		}
		out.hist = hs
	}
	if diskChanged {
		ds, err := m.prepareDisk(nextCfg, nextTarget, nextTemp)
		if err != nil {
			out.abort()
			return nil, err
		}
		out.disk = ds
	}
	return &out, nil
}

func (m *maintenanceHolder) Commit(st *stagedMaintenanceReload) error {
	if m == nil || st == nil {
		return nil
	}
	histCommitted := false
	if st.hist != nil {
		hs := st.hist
		st.hist = nil
		if err := m.history.commit(hs); err != nil {
			st.abort()
			return err
		}
		histCommitted = true
	}
	if st.disk != nil {
		ds := st.disk
		st.disk = nil
		if err := m.disk.commit(ds); err != nil {
			if histCommitted && st.prevCfg != nil {
				if prevHist, pErr := m.prepareHistory(st.prevCfg); pErr == nil {
					_ = m.history.commit(prevHist)
				}
			}
			return err
		}
	}
	return nil
}

func (m *maintenanceHolder) Rollback(prevCfg *config.Config, prevTarget pathalg.LocalDir, prevTemp algebraic.Option[pathalg.LocalDir]) {
	if m == nil || !m.valid || prevCfg == nil {
		return
	}
	if hs, err := m.prepareHistory(prevCfg); err == nil {
		_ = m.history.commit(hs)
	}
	if ds, err := m.prepareDisk(prevCfg, prevTarget, prevTemp); err == nil {
		_ = m.disk.commit(ds)
	}
}

func (m *maintenanceHolder) Metrics() api.MaintenanceMetricsSnapshot {
	if m == nil || !m.valid {
		return api.MaintenanceMetricsSnapshot{}
	}
	m.history.mu.Lock()
	deleted := m.history.prevTotal
	if m.history.hasCtrl {
		deleted += m.history.totalFn(m.history.ctrl)
	}
	m.history.mu.Unlock()

	m.disk.mu.Lock()
	var ds sys.DiskSpaceGuardSnapshot
	if m.disk.hasCtrl {
		ds = m.disk.ctrl.Snapshot()
	}
	ds.PausesTotal += m.disk.prevTotal
	m.disk.mu.Unlock()
	return api.MaintenanceMetricsSnapshot{
		HistoryCleanupDeletedTotal: deleted,
		DiskGuardLowSpace:          ds.LowSpace,
		DiskGuardMinAvailableBytes: ds.MinAvailableBytes,
		DiskGuardPausesTotal:       ds.PausesTotal,
	}
}

func (m *maintenanceHolder) Close() error {
	if m == nil || !m.valid {
		return nil
	}
	e1 := m.disk.close()
	if e2 := m.history.close(); e1 == nil {
		e1 = e2
	}
	return e1
}

func wireMaintenance(
	ctx context.Context, cfg *config.Config, clk ports.Clock, fs ports.ScopedRootFS, eng *engine.Engine,
	target pathalg.LocalDir, temp algebraic.Option[pathalg.LocalDir], logger *slog.Logger, stack *shutdownStack,
) (*maintenanceHolder, error) {
	holder, err := newMaintenanceHolder(ctx, maintenanceDeps{
		clk: clk, fs: fs, logger: logger,
		listFn: func(cbCtx context.Context, scope sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) {
			return listHistoryCandidates(cbCtx, eng, scope)
		},
		deleteFn: func(cbCtx context.Context, id task.TaskID) error {
			_, err := eng.Tasks().Remove(cbCtx, id, engine.RemoveOptions{Purge: true, OnlyIfStopped: true})
			return err
		},
		inspectFn: func(cbCtx context.Context) ([]sys.DiskGuardTask, error) { return inspectDiskGuardTasks(cbCtx, eng) },
		pauseFn: func(cbCtx context.Context, id task.TaskID) error {
			return eng.Tasks().Pause(cbCtx, id, engine.PauseOptions{})
		},
		subFn: func(cbCtx context.Context) (*events.SystemSubscription, error) { return eng.Events().Subscribe(cbCtx) },
	})
	if err != nil {
		return nil, fmt.Errorf("init maintenance holder: %w", err)
	}
	stack.Add("maintenance-guards", func(context.Context) error { return holder.Close() })
	if err := holder.Apply(cfg, target, temp); err != nil {
		return nil, err
	}
	return holder, nil
}

func listHistoryCandidates(ctx context.Context, eng *engine.Engine, scope sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) {
	states := []task.TaskStateKind{task.StateCompleted}
	if scope == sys.HistoryCleanupScopeAllStopped {
		states = []task.TaskStateKind{task.StateCompleted, task.StateError, task.StateRemoved}
	}
	var out []sys.HistoryCandidate
	for offset := 0; ; {
		res, err := eng.Tasks().Search(ctx, engine.TaskFilter{States: states, Offset: offset, Limit: maintenanceSearchPageSize})
		if err != nil {
			return nil, err
		}
		for _, t := range res.Items {
			out = append(out, sys.HistoryCandidate{ID: t.ID, State: t.State, CompletedAt: t.CompletedAt, UpdatedAt: t.UpdatedAt})
		}
		offset += len(res.Items)
		if len(res.Items) == 0 || offset >= res.Total {
			break
		}
	}
	return out, nil
}

func inspectDiskGuardTasks(ctx context.Context, eng *engine.Engine) ([]sys.DiskGuardTask, error) {
	states := []task.TaskStateKind{
		task.StatePending,
		task.StateResolving,
		task.StateActive,
		task.StateVerifying,
	}
	var out []sys.DiskGuardTask
	for offset := 0; ; {
		res, err := eng.Tasks().Search(ctx, engine.TaskFilter{
			States: states,
			Offset: offset,
			Limit:  maintenanceSearchPageSize,
		})
		if err != nil {
			return nil, err
		}
		for _, t := range res.Items {
			out = append(out, sys.DiskGuardTask{
				ID:        t.ID,
				State:     t.State,
				TargetDir: t.TargetDir,
				TempDir:   t.TempDir,
			})
		}
		offset += len(res.Items)
		if len(res.Items) == 0 || offset >= res.Total {
			break
		}
	}
	return out, nil
}
