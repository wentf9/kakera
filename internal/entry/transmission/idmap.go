package transmission

import (
	"cmp"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/compat"
)

// IDMap maps 64-bit task IDs to compact positive int32 IDs so *arr and JS clients never overflow int32/2^53.
//
//kakera:opaque
type IDMap struct {
	mu       sync.Mutex
	next     int32
	taskToID map[task.TaskID]int32
	idToTask map[int32]task.TaskID
}

func NewIDMap() *IDMap {
	return &IDMap{next: 1, taskToID: make(map[task.TaskID]int32), idToTask: make(map[int32]task.TaskID)}
}

func (m *IDMap) Assign(tid task.TaskID) int32 {
	if m == nil || !tid.IsValid() {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.allocLocked(tid)
}

func (m *IDMap) ID(tid task.TaskID) (int32, bool) {
	if m == nil || !tid.IsValid() {
		return 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.taskToID[tid]
	return id, ok
}

func (m *IDMap) Sync(tasks []*task.Task) map[task.TaskID]int32 {
	if m == nil {
		return map[task.TaskID]int32{}
	}
	ordered := filterBTTasks(tasks)
	slices.SortFunc(ordered, func(a, b *task.Task) int {
		return cmp.Compare(a.ID, b.ID)
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	live := make(map[task.TaskID]struct{}, len(ordered))
	for _, t := range ordered {
		live[t.ID] = struct{}{}
	}
	for tid, id := range m.taskToID {
		if _, ok := live[tid]; !ok {
			delete(m.taskToID, tid)
			delete(m.idToTask, id)
		}
	}
	out := make(map[task.TaskID]int32, len(ordered))
	for _, t := range ordered {
		out[t.ID] = m.allocLocked(t.ID)
	}
	return out
}

func (m *IDMap) ResolveIDs(tasks []*task.Task, rawIDs jsontext.Value) ([]*task.Task, error) {
	if m == nil {
		return nil, ErrHandlerInvalid
	}
	active := filterBTTasks(tasks)
	taskToID := m.Sync(active)
	if len(rawIDs) == 0 || rawIDs.Kind() == 'n' {
		return active, nil
	}
	idToTask, hashToTask := make(map[int32]*task.Task, len(active)), make(map[string]*task.Task, len(active))
	for _, t := range active {
		if id := taskToID[t.ID]; id > 0 {
			idToTask[id] = t
		}
		if h := compat.TaskHash(t); h != "" {
			hashToTask[h] = t
		}
	}
	if rawIDs.Kind() == '"' {
		var s string
		if err := jsonv2.Unmarshal(rawIDs, &s); err != nil {
			return nil, fmt.Errorf("%w: invalid string id", ErrBadRequest)
		}
		if s == "recently-active" {
			return active, nil
		}
	}
	if rawIDs.Kind() == '[' {
		return resolveIDArray(rawIDs, idToTask, hashToTask)
	}
	t, err := resolveIDElement(rawIDs, idToTask, hashToTask)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return []*task.Task{}, nil
	}
	return []*task.Task{t}, nil
}

func resolveIDArray(rawIDs jsontext.Value, idToTask map[int32]*task.Task, hashToTask map[string]*task.Task) ([]*task.Task, error) {
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(rawIDs, &items); err != nil {
		return nil, fmt.Errorf("%w: invalid ids array", ErrBadRequest)
	}
	out, seen := make([]*task.Task, 0, len(items)), make(map[task.TaskID]struct{}, len(items))
	for _, item := range items {
		t, err := resolveIDElement(item, idToTask, hashToTask)
		if err != nil {
			return nil, err
		}
		if t != nil {
			if _, dup := seen[t.ID]; !dup {
				seen[t.ID] = struct{}{}
				out = append(out, t)
			}
		}
	}
	return out, nil
}

func resolveIDElement(raw jsontext.Value, idToTask map[int32]*task.Task, hashToTask map[string]*task.Task) (*task.Task, error) {
	switch raw.Kind() {
	case '0':
		var id int32
		if err := jsonv2.Unmarshal(raw, &id); err != nil || id <= 0 {
			return nil, fmt.Errorf("%w: torrent id must be a positive int32", ErrBadRequest)
		}
		return idToTask[id], nil
	case '"':
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("%w: invalid hashString", ErrBadRequest)
		}
		norm := strings.ToLower(strings.TrimSpace(s))
		if norm == "" {
			return nil, fmt.Errorf("%w: empty hashString", ErrBadRequest)
		}
		return hashToTask[norm], nil
	default:
		return nil, fmt.Errorf("%w: invalid torrent id selector", ErrBadRequest)
	}
}

func filterBTTasks(tasks []*task.Task) []*task.Task {
	out := make([]*task.Task, 0, len(tasks))
	for _, t := range tasks {
		if t != nil && t.ID.IsValid() && t.State != task.StateRemoved && (!t.Protocol.IsValid() || t.Protocol == task.ProtocolBitTorrent) {
			out = append(out, t)
		}
	}
	return out
}

func (m *IDMap) allocLocked(tid task.TaskID) int32 {
	if m.taskToID == nil {
		m.taskToID, m.idToTask = make(map[task.TaskID]int32), make(map[int32]task.TaskID)
	}
	if m.next <= 0 {
		m.next = 1
	}
	if id, ok := m.taskToID[tid]; ok {
		return id
	}
	for {
		cand := m.next
		if m.next == math.MaxInt32 {
			m.next = 1
		} else {
			m.next++
		}
		if _, used := m.idToTask[cand]; !used {
			m.taskToID[tid], m.idToTask[cand] = cand, tid
			return cand
		}
	}
}
