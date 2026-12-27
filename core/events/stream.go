package events

import (
	"cmp"
	"context"
	"iter"
	"sync"
	"sync/atomic"
)

const UseDefaultMaxCoalesceKeys = 0

type OperationStreamConfig struct {
	Buffer          int
	MaxCoalesceKeys int
}

type OperationStreamStats struct {
	Published            uint64
	Delivered            uint64
	NextCalls            uint64
	Coalesced            uint64
	Evicted              uint64
	StaleDropped         uint64
	BufferedStateEvents  int
	PendingCoalescedKeys int
	Closed               bool
}

type streamEntry struct {
	preface  Event
	ev       Event
	stateKey string
	latchKey string
	latchID  uint64
}

// OperationStream maintains per-TaskID causal ordering across blocking state events and non-blocking coalesced progress:
// enqueuing any task state event atomically extracts pending progress as a preface; terminal events latch-drop late
// progress until consumed or reopened by a non-terminal state event; dequeue gates coalesced frames while same-TaskID
// state events remain queued so retry progress cannot overtake prior state/terminal events.
//
//kakera:opaque
//kakera:failclosed
type OperationStream struct {
	capacity, maxCoalesceKeys int

	mu                                   sync.Mutex
	initialized, closed, preferCoalesced bool
	queue                                []streamEntry
	head, count                          int
	coalOrder                            []string
	coalLatest                           map[string]Event
	queuedStateCounts                    map[string]int
	latches                              map[string]uint64
	nextLatch                            uint64
	dataReady, spaceReady                chan struct{}

	published, coalesced, evicted, staleDropped uint64
	delivered, nextCalls                        atomic.Uint64
	activeReaders                               atomic.Int64
}

func NewOperationStream(cfg OperationStreamConfig) (*OperationStream, error) {
	if cfg.Buffer <= 0 || cfg.MaxCoalesceKeys < 0 {
		return nil, ErrInvalidStreamConfig
	}
	return &OperationStream{
		capacity:          cfg.Buffer,
		maxCoalesceKeys:   cmp.Or(cfg.MaxCoalesceKeys, DefaultMaxCoalesceKeys),
		initialized:       true,
		queue:             make([]streamEntry, cfg.Buffer),
		coalLatest:        make(map[string]Event),
		queuedStateCounts: make(map[string]int),
		latches:           make(map[string]uint64),
		dataReady:         make(chan struct{}),
		spaceReady:        make(chan struct{}),
	}, nil
}

func (s *OperationStream) Emit(ctx context.Context, ev Event) error {
	if s == nil || !s.initialized {
		return ErrStreamNotInitialized
	}
	if ctx == nil {
		return ErrNilContext
	}
	if ev == nil || !ev.IsValid() {
		return ErrInvalidEvent
	}
	switch ev.Backpressure() {
	case BackpressureCoalesceLatest:
		return s.emitCoalesced(ctx, ev)
	case BackpressureBlockWithContext:
		return s.emitBlocking(ctx, ev)
	default:
		return ErrInvalidEvent
	}
}

func (s *OperationStream) emitCoalesced(ctx context.Context, ev Event) error {
	if s.IsClosed() {
		return ErrStreamClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := ev.CoalesceKey()
	if key == "" {
		return ErrInvalidEvent
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStreamClosed
	}
	if _, latched := s.latches[key]; latched {
		s.staleDropped++
		return nil
	}
	s.upsertCoalescedLocked(key, ev)
	s.published++
	s.notifyDataLocked()
	return nil
}

func (s *OperationStream) upsertCoalescedLocked(key string, ev Event) {
	if _, exists := s.coalLatest[key]; exists {
		s.coalLatest[key] = ev
		s.coalesced++
		return
	}
	if len(s.coalLatest) >= s.maxCoalesceKeys && len(s.coalOrder) > 0 {
		s.popCoalescedAtLocked(0)
		s.evicted++
	}
	s.coalOrder = append(s.coalOrder, key)
	s.coalLatest[key] = ev
}

func (s *OperationStream) emitBlocking(ctx context.Context, ev Event) error {
	for {
		if err := ctx.Err(); err != nil {
			if s.IsClosed() {
				return ErrStreamClosed
			}
			return err
		}
		waitCh, done, err := s.tryEnqueue(ev)
		if done {
			return err
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
		}
	}
}

func (s *OperationStream) tryEnqueue(ev Event) (<-chan struct{}, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, true, ErrStreamClosed
	}
	if s.count >= s.capacity {
		return s.spaceReady, false, nil
	}
	entry := streamEntry{ev: ev}
	if key := progressCoalesceKey(ev.TaskID()); key != "" {
		if frame, ok := s.removeCoalescedLocked(key); ok {
			entry.preface = frame
		}
		entry.stateKey = key
		s.queuedStateCounts[key]++
		if ev.IsTerminal() {
			s.nextLatch++
			entry.latchKey, entry.latchID = key, s.nextLatch
			s.latches[key] = s.nextLatch
		} else {
			delete(s.latches, key)
		}
	}
	s.queue[(s.head+s.count)%s.capacity] = entry
	s.count++
	s.published++
	s.notifyDataLocked()
	return nil, true, nil
}

func (s *OperationStream) Next(ctx context.Context) (Event, bool, error) {
	if s == nil || !s.initialized {
		return nil, false, ErrStreamNotInitialized
	}
	if ctx == nil {
		return nil, false, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	s.nextCalls.Add(1)
	s.activeReaders.Add(1)
	defer s.activeReaders.Add(-1)
	for {
		ev, ok, eof, waitCh := s.tryPop()
		if ok || eof {
			return ev, ok, nil
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (s *OperationStream) tryPop() (Event, bool, bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev := s.popLocked(); ev != nil {
		s.delivered.Add(1)
		return ev, true, false, nil
	}
	if s.closed {
		return nil, false, true, nil
	}
	return nil, false, false, s.dataReady
}

func (s *OperationStream) popLocked() Event {
	if s.count > 0 {
		if head := &s.queue[s.head]; head.preface != nil {
			ev := head.preface
			head.preface = nil
			return ev
		}
	}
	hasState := s.count > 0
	eligIdx := s.firstEligibleCoalescedIndexLocked()
	if eligIdx >= 0 && (!hasState || s.preferCoalesced) {
		s.preferCoalesced = false
		return s.popCoalescedAtLocked(eligIdx)
	}
	if hasState {
		s.preferCoalesced = true
		return s.popEntryLocked()
	}
	return nil
}

func (s *OperationStream) popEntryLocked() Event {
	entry := s.queue[s.head]
	s.queue[s.head] = streamEntry{}
	s.head = (s.head + 1) % s.capacity
	s.count--
	if entry.stateKey != "" {
		if rem := s.queuedStateCounts[entry.stateKey] - 1; rem > 0 {
			s.queuedStateCounts[entry.stateKey] = rem
		} else {
			delete(s.queuedStateCounts, entry.stateKey)
		}
	}
	if entry.latchKey != "" && s.latches[entry.latchKey] == entry.latchID {
		delete(s.latches, entry.latchKey)
	}
	s.notifySpaceLocked()
	return entry.ev
}

func (s *OperationStream) firstEligibleCoalescedIndexLocked() int {
	for i, key := range s.coalOrder {
		if s.queuedStateCounts[key] == 0 {
			return i
		}
	}
	return -1
}

func (s *OperationStream) popCoalescedAtLocked(idx int) Event {
	key := s.coalOrder[idx]
	copy(s.coalOrder[idx:], s.coalOrder[idx+1:])
	s.coalOrder[len(s.coalOrder)-1] = ""
	s.coalOrder = s.coalOrder[:len(s.coalOrder)-1]
	ev := s.coalLatest[key]
	delete(s.coalLatest, key)
	return ev
}

func (s *OperationStream) removeCoalescedLocked(key string) (Event, bool) {
	ev, ok := s.coalLatest[key]
	if !ok {
		return nil, false
	}
	delete(s.coalLatest, key)
	for i, k := range s.coalOrder {
		if k == key {
			copy(s.coalOrder[i:], s.coalOrder[i+1:])
			s.coalOrder[len(s.coalOrder)-1] = ""
			s.coalOrder = s.coalOrder[:len(s.coalOrder)-1]
			break
		}
	}
	return ev, true
}

func (s *OperationStream) All(ctx context.Context) iter.Seq2[Event, error] {
	return iterNextStream(ctx, s.Next)
}

func (s *OperationStream) Close() {
	if s == nil || !s.initialized {
		return
	}
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.dataReady)
		close(s.spaceReady)
	}
	s.mu.Unlock()
}

func (s *OperationStream) IsClosed() bool {
	if s == nil || !s.initialized {
		return true
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *OperationStream) HasReader() bool {
	if s == nil || !s.initialized {
		return false
	}
	return s.activeReaders.Load() > 0 || s.delivered.Load() > 0
}

func (s *OperationStream) Capacity() int {
	if s == nil || !s.initialized {
		return 0
	}
	return s.capacity
}

func (s *OperationStream) Stats() OperationStreamStats {
	if s == nil || !s.initialized {
		return OperationStreamStats{Closed: true}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return OperationStreamStats{
		Published:            s.published,
		Delivered:            s.delivered.Load(),
		NextCalls:            s.nextCalls.Load(),
		Coalesced:            s.coalesced,
		Evicted:              s.evicted,
		StaleDropped:         s.staleDropped,
		BufferedStateEvents:  s.count,
		PendingCoalescedKeys: len(s.coalLatest),
		Closed:               s.closed,
	}
}

func (s *OperationStream) notifyDataLocked() {
	if !s.closed {
		close(s.dataReady)
		s.dataReady = make(chan struct{})
	}
}

func (s *OperationStream) notifySpaceLocked() {
	if !s.closed {
		close(s.spaceReady)
		s.spaceReady = make(chan struct{})
	}
}
