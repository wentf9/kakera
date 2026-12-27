package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) lookupOrLoadEntry(ctx context.Context, id task.TaskID) (*taskEntry, error) {
	if entry, exists := s.tasks[id]; exists {
		return entry, nil
	}
	t, err := s.cfg.repo.GetTask(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	st, err := fsm.RestoreState(t.State, t.ErrorKind, t.ErrorMessage)
	if err != nil {
		return nil, mapFSMErr(err)
	}
	entry := &taskEntry{
		task:     t.Clone(),
		fsmState: st,
	}
	if d, exists := s.taskDrains[t.ID]; exists {
		entry.lastSessionGen = d.lastSessionGen
		entry.evictedGen = d.evictedGen
	}
	return entry, nil
}

func (s *Scheduler) handleGetTask(ctx context.Context, id task.TaskID) (*task.Task, error) {
	if entry, exists := s.tasks[id]; exists {
		cp := entry.task.Clone()
		return &cp, nil
	}
	t, err := s.cfg.repo.GetTask(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return t, nil
}

func (s *Scheduler) handleFindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error) {
	if !ih.IsValid() {
		return nil, fmt.Errorf("%w: invalid info hash", ErrInvalidOption)
	}
	persisted, err := s.cfg.repo.FindByInfoHash(ctx, ih)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	byID := make(map[task.TaskID]*task.Task, len(persisted))
	for _, t := range persisted {
		if t == nil {
			continue
		}
		cp := t.Clone()
		byID[cp.ID] = &cp
	}
	for id, entry := range s.tasks {
		if entryIH, ok := entry.task.InfoHash.Get(); ok && entryIH.Equal(ih) {
			cp := entry.task.Clone()
			byID[id] = &cp
		} else if _, existed := byID[id]; existed {
			delete(byID, id)
		}
	}
	out := make([]*task.Task, 0, len(byID))
	for _, t := range byID {
		out = append(out, t)
	}
	slices.SortFunc(out, compareTaskQueueAsc)
	return out, nil
}

func (s *Scheduler) sortedWaitingEntries() []*taskEntry {
	var waiting []*taskEntry
	for _, e := range s.tasks {
		if isWaitingReportState(e.task.State) {
			waiting = append(waiting, e)
		}
	}
	slices.SortFunc(waiting, compareEntryQueueAsc)
	return waiting
}

func (s *Scheduler) computeGlobalStat() events.GlobalStat {
	var stat events.GlobalStat
	for _, e := range s.tasks {
		switch {
		case isActiveReportState(e.task.State):
			stat.NumActive++
			stat.DownloadSpeed += e.task.Metrics.DownloadSpeed
			stat.UploadSpeed += e.task.Metrics.UploadSpeed
		case isWaitingReportState(e.task.State):
			stat.NumWaiting++
		}
	}
	stat.NumStopped = s.stoppedCount
	stat.NumStoppedTotal = max(s.stoppedTotal, s.stoppedCount)
	stat.EffectiveDownloadLimit = s.effectiveGlobalDownloadLimit().BytesPerSec()
	stat.EffectiveUploadLimit = s.globalOpts.MaxOverallUploadLimit.BytesPerSec()
	return stat
}

func (s *Scheduler) handleGetGlobalRuntimeSnapshot() GlobalRuntimeSnapshot {
	return GlobalRuntimeSnapshot{
		Options:          s.globalOpts.Clone(),
		DefaultTargetDir: s.cfg.defaultTargetDir,
		DefaultTempDir:   s.cfg.defaultTempDir,
		DuplicatePolicy:  s.cfg.duplicatePolicy,
	}
}

func (s *Scheduler) handleGetEffectiveOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	t, err := s.handleGetTask(ctx, id)
	if err != nil {
		return option.EffectiveTaskOptions{}, err
	}
	eff, err := s.resolveTaskOptions(t)
	if err != nil {
		return option.EffectiveTaskOptions{}, err
	}
	if eff.Dir.IsNone() {
		if t.TargetDir.IsValid() {
			eff.Dir = algebraic.Some(t.TargetDir.Raw())
		} else if s.cfg.defaultTargetDir.IsValid() {
			eff.Dir = algebraic.Some(s.cfg.defaultTargetDir.Raw())
		}
	}
	if eff.TempDir.IsNone() {
		if td, ok := t.TempDir.Get(); ok && td.IsValid() {
			eff.TempDir = algebraic.Some(td.Raw())
		} else if !t.TargetDir.IsValid() {
			if td, ok := s.cfg.defaultTempDir.Get(); ok && td.IsValid() {
				eff.TempDir = algebraic.Some(td.Raw())
			}
		}
	}
	return eff, nil
}

func (s *Scheduler) handleGetPeers(id task.TaskID) ([]ports.PeerInfo, error) {
	entry, ok := s.tasks[id]
	if !ok {
		if _, err := s.cfg.repo.GetTask(s.persistCtx(), id); err != nil {
			return nil, mapRepoErr(err)
		}
		return nil, nil
	}
	if entry == nil || entry.session == nil {
		return nil, nil
	}
	return entry.session.Peers(), nil
}

func (s *Scheduler) nextMeta() events.EventMeta {
	s.nextEventSeq++
	meta, _ := events.NewEventMeta(s.nextEventSeq, s.cfg.clock.Now())
	return meta
}

func (s *Scheduler) publishEvent(ev events.Event) {
	if ev == nil || !ev.IsValid() {
		return
	}
	if s.cfg.bus != nil {
		_ = s.cfg.bus.Publish(ev)
	}
	if s.streamPump != nil {
		s.streamPump.enqueue(ev)
	}
}

type orderedStreamPump struct {
	stream      *events.OperationStream
	streamCap   int
	maxCap      int
	hasConsumer func() bool
	clock       ports.Clock
	wakeCh      chan struct{}
	doneCh      chan struct{}

	mu            sync.Mutex
	ring          []events.Event
	head          int
	count         int
	headPos       uint64
	coalPos       map[string]uint64
	coalKeyByTask map[task.TaskID]string
	emittingState bool
	emitted       uint64
	finishing     bool
	abort         bool
	cancelFn      context.CancelFunc
}

func newOrderedStreamPump(
	stream *events.OperationStream,
	streamCap int,
	hasConsumer func() bool,
	clock ports.Clock,
) *orderedStreamPump {
	if streamCap <= 0 && stream != nil {
		streamCap = stream.Capacity()
	}
	return &orderedStreamPump{
		stream:      stream,
		streamCap:   streamCap,
		maxCap:      max(defaultStreamPumpQueueCap, streamCap),
		hasConsumer: hasConsumer,
		clock:       clock,
		wakeCh:      make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
	}
}

func (p *orderedStreamPump) signalWake() {
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

func (p *orderedStreamPump) consumerActive() bool {
	if p.hasConsumer != nil && p.hasConsumer() {
		return true
	}
	return p.stream != nil && p.stream.HasReader()
}

func (p *orderedStreamPump) enqueue(ev events.Event) {
	p.mu.Lock()
	if p.finishing || p.abort {
		p.mu.Unlock()
		return
	}
	active := p.consumerActive()
	if ev.Backpressure() == events.BackpressureCoalesceLatest {
		if p.tryCoalesceLocked(ev) {
			p.mu.Unlock()
			return
		}
		if !active && p.count >= p.maxCap/2 {
			p.mu.Unlock()
			return
		}
	}
	if !active && p.count >= p.maxCap {
		p.mu.Unlock()
		return
	}
	p.pushLocked(ev, !active)
	p.mu.Unlock()

	p.signalWake()
}

func (p *orderedStreamPump) tryCoalesceLocked(ev events.Event) bool {
	if p.count == 0 || len(p.coalPos) == 0 {
		return false
	}
	key := ev.CoalesceKey()
	if key == "" {
		return false
	}
	pos, ok := p.coalPos[key]
	if !ok || pos < p.headPos {
		delete(p.coalPos, key)
		return false
	}
	offset := int(pos - p.headPos)
	if offset >= p.count {
		delete(p.coalPos, key)
		return false
	}
	idx := (p.head + offset) % len(p.ring)
	p.ring[idx] = ev
	return true
}

func (p *orderedStreamPump) pushLocked(ev events.Event, bounded bool) {
	if p.count == len(p.ring) {
		nextCap := max(len(p.ring)*2, 16)
		if bounded {
			nextCap = min(nextCap, p.maxCap)
		}
		next := make([]events.Event, nextCap)
		for i := range p.count {
			next[i] = p.ring[(p.head+i)%len(p.ring)]
		}
		p.ring = next
		p.head = 0
	}
	pos := p.headPos + uint64(p.count)
	p.ring[(p.head+p.count)%len(p.ring)] = ev
	p.count++
	p.indexPushedEventLocked(ev, pos)
}

func (p *orderedStreamPump) indexPushedEventLocked(ev events.Event, pos uint64) {
	if ev.Backpressure() == events.BackpressureCoalesceLatest {
		key := ev.CoalesceKey()
		if key == "" {
			return
		}
		if p.coalPos == nil {
			p.coalPos = make(map[string]uint64)
		}
		p.coalPos[key] = pos
		if id := ev.TaskID(); id.IsValid() {
			if p.coalKeyByTask == nil {
				p.coalKeyByTask = make(map[task.TaskID]string)
			}
			p.coalKeyByTask[id] = key
		}
		return
	}
	if id := ev.TaskID(); id.IsValid() {
		p.sealTaskCoalesceLocked(id)
	}
}

func (p *orderedStreamPump) sealTaskCoalesceLocked(id task.TaskID) {
	key, ok := p.coalKeyByTask[id]
	if !ok {
		return
	}
	delete(p.coalKeyByTask, id)
	delete(p.coalPos, key)
}

func (p *orderedStreamPump) popLocked() events.Event {
	pos := p.headPos
	ev := p.ring[p.head]
	p.ring[p.head] = nil
	p.head = (p.head + 1) % len(p.ring)
	p.headPos++
	p.count--
	if p.count == 0 {
		p.ring = nil
		p.head = 0
		p.coalPos = nil
		p.coalKeyByTask = nil
		return ev
	}
	if ev.Backpressure() == events.BackpressureCoalesceLatest {
		key := ev.CoalesceKey()
		if curPos, ok := p.coalPos[key]; ok && curPos == pos {
			delete(p.coalPos, key)
			if id := ev.TaskID(); id.IsValid() && p.coalKeyByTask[id] == key {
				delete(p.coalKeyByTask, id)
			}
		}
	}
	return ev
}

func (p *orderedStreamPump) clearQueueLocked() {
	for i := range p.count {
		p.ring[(p.head+i)%len(p.ring)] = nil
	}
	p.ring = nil
	p.head = 0
	p.headPos += uint64(p.count)
	p.count = 0
	p.coalPos = nil
	p.coalKeyByTask = nil
}

func (p *orderedStreamPump) isFullWithNoConsumerLocked() bool {
	st := p.stream.Stats()
	if st.Closed {
		return true
	}
	if p.streamCap <= 0 {
		return false
	}
	return !p.consumerActive() &&
		st.Delivered == 0 && st.BufferedStateEvents >= p.streamCap
}

func (p *orderedStreamPump) finishAndWait(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	p.finishing = true
	shouldAbort := p.emittingState && p.isFullWithNoConsumerLocked()
	if shouldAbort {
		p.abort = true
		p.clearQueueLocked()
	}
	cancel := p.cancelFn
	lastEmitted := p.emitted
	p.mu.Unlock()

	if shouldAbort {
		if cancel != nil {
			cancel()
		}
		p.signalWake()
		<-p.doneCh
		return nil
	}
	p.signalWake()

	select {
	case <-p.doneCh:
		return nil
	default:
	}
	return p.waitDrainWithStallWatchdog(ctx, lastEmitted)
}

func (p *orderedStreamPump) abortOnContextDone(ctx context.Context) error {
	select {
	case <-p.doneCh:
		return nil
	default:
	}
	p.closeNow()
	<-p.doneCh
	return ctx.Err()
}

func (p *orderedStreamPump) waitDrainWithStallWatchdog(ctx context.Context, lastEmitted uint64) error {
	_, hasDeadline := ctx.Deadline()
	if p.consumerActive() && hasDeadline {
		select {
		case <-p.doneCh:
			return nil
		case <-ctx.Done():
			return p.abortOnContextDone(ctx)
		}
	}
	lastDelivered := p.stream.Stats().Delivered
	var timer ports.Timer
	var timerCh <-chan time.Time
	if p.clock != nil {
		timer = p.clock.NewTimer(streamDrainStallTimeout)
		defer timer.Stop()
		timerCh = timer.C()
	}
	for {
		select {
		case <-p.doneCh:
			return nil
		case <-ctx.Done():
			return p.abortOnContextDone(ctx)
		case <-timerCh:
			p.mu.Lock()
			inEmit := p.emittingState
			curEmitted := p.emitted
			p.mu.Unlock()
			curDelivered := p.stream.Stats().Delivered
			if inEmit && curEmitted == lastEmitted && curDelivered == lastDelivered {
				p.closeNow()
				<-p.doneCh
				return nil
			}
			lastEmitted = curEmitted
			lastDelivered = curDelivered
			timer.Reset(streamDrainStallTimeout)
		}
	}
}

func (p *orderedStreamPump) closeNow() {
	p.mu.Lock()
	p.finishing = true
	p.abort = true
	p.clearQueueLocked()
	cancel := p.cancelFn
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.signalWake()
}

func (p *orderedStreamPump) run(ctx context.Context) error {
	defer close(p.doneCh)
	emitCtx, emitCancel := context.WithCancel(ctx)
	defer emitCancel()

	p.mu.Lock()
	p.cancelFn = emitCancel
	alreadyAbort := p.abort
	if alreadyAbort {
		p.clearQueueLocked()
	}
	p.mu.Unlock()
	if alreadyAbort {
		return nil
	}

	for {
		ev, done := p.popOrCheckDone()
		if done {
			return nil
		}
		if ev == nil {
			select {
			case <-p.wakeCh:
			case <-emitCtx.Done():
				p.mu.Lock()
				p.abort = true
				p.clearQueueLocked()
				p.mu.Unlock()
				return nil
			}
			continue
		}
		if err := p.emitOne(emitCtx, ev); err != nil {
			if errors.Is(err, errStreamPumpStopped) || emitCtx.Err() != nil || p.stream.IsClosed() {
				p.mu.Lock()
				p.abort = true
				p.clearQueueLocked()
				p.mu.Unlock()
				return nil
			}
		}
	}
}

var errStreamPumpStopped = errors.New("scheduler: stream pump stopped")

func (p *orderedStreamPump) emitOne(emitCtx context.Context, ev events.Event) error {
	isBlocking := ev.Backpressure() == events.BackpressureBlockWithContext
	if isBlocking {
		p.mu.Lock()
		if p.abort || (p.finishing && p.isFullWithNoConsumerLocked()) {
			p.abort = true
			p.clearQueueLocked()
			p.mu.Unlock()
			return errStreamPumpStopped
		}
		p.emittingState = true
		p.mu.Unlock()
	}

	err := p.stream.Emit(emitCtx, ev)

	p.mu.Lock()
	if isBlocking {
		p.emittingState = false
	}
	if err == nil {
		p.emitted++
	} else if emitCtx.Err() != nil || errors.Is(err, events.ErrStreamClosed) || p.stream.IsClosed() {
		p.abort = true
		p.clearQueueLocked()
	}
	p.mu.Unlock()
	return err
}

func (p *orderedStreamPump) popOrCheckDone() (events.Event, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.abort {
		p.clearQueueLocked()
		return nil, true
	}
	if p.count > 0 {
		return p.popLocked(), false
	}
	if p.finishing {
		return nil, true
	}
	return nil, false
}
