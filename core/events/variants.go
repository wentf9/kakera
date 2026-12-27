package events

import (
	"slices"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

//kakera:failclosed
type Event interface {
	sealedEvent()
	Kind() EventKind
	Meta() EventMeta
	TaskID() task.TaskID
	Backpressure() BackpressurePolicy
	CoalesceKey() string
	IsTerminal() bool
	IsValid() bool
}

type ProgressSnapshot struct {
	TotalLength     int64
	CompletedLength int64
	UploadedLength  int64
	DownloadSpeed   int64
	UploadSpeed     int64
	Connections     int
	NumSeeders      int
}

func (p ProgressSnapshot) IsValid() bool {
	if p.TotalLength < task.UnknownLength || p.CompletedLength < 0 || p.UploadedLength < 0 ||
		p.DownloadSpeed < 0 || p.UploadSpeed < 0 || p.Connections < 0 || p.NumSeeders < 0 {
		return false
	}
	return p.TotalLength < 0 || p.CompletedLength <= p.TotalLength
}

type GlobalStat struct {
	DownloadSpeed          int64
	UploadSpeed            int64
	EffectiveDownloadLimit int64
	EffectiveUploadLimit   int64
	NumActive              int
	NumWaiting             int
	NumStopped             int
	NumStoppedTotal        int
}

func (s GlobalStat) IsValid() bool {
	return s.DownloadSpeed >= 0 && s.UploadSpeed >= 0 &&
		s.EffectiveDownloadLimit >= 0 && s.EffectiveUploadLimit >= 0 &&
		s.NumActive >= 0 && s.NumWaiting >= 0 &&
		s.NumStopped >= 0 && s.NumStoppedTotal >= s.NumStopped
}

const globalStatCoalesceKey = "global-stat"

func progressCoalesceKey(id task.TaskID) string {
	if !id.IsValid() {
		return ""
	}
	return "task:" + id.String()
}

type sealedEventBase struct {
	kind   EventKind
	meta   EventMeta
	taskID task.TaskID
	valid  bool
}

func (*sealedEventBase) sealedEvent() {}

func (b *sealedEventBase) baseValid() bool {
	if b == nil || !b.valid || !b.kind.IsValid() || !b.meta.IsValid() {
		return false
	}
	switch b.kind {
	case EventKindGlobalConfigChanged, EventKindGlobalStatUpdated:
		return b.taskID == 0
	default:
		return b.taskID.IsValid()
	}
}

func (b *sealedEventBase) eventKind() EventKind {
	if !b.baseValid() {
		return EventKindInvalid
	}
	return b.kind
}

func (b *sealedEventBase) eventMeta() EventMeta {
	if !b.baseValid() {
		return EventMeta{}
	}
	return b.meta
}

func (b *sealedEventBase) eventTaskID() task.TaskID {
	if !b.baseValid() {
		return 0
	}
	return b.taskID
}

func newTaskBase(kind EventKind, meta EventMeta, id task.TaskID) (sealedEventBase, error) {
	if !meta.IsValid() {
		return sealedEventBase{}, ErrInvalidEventMeta
	}
	if !id.IsValid() {
		return sealedEventBase{}, ErrInvalidTaskID
	}
	return sealedEventBase{kind: kind, meta: meta, taskID: id, valid: true}, nil
}

func newGlobalBase(kind EventKind, meta EventMeta) (sealedEventBase, error) {
	if !meta.IsValid() {
		return sealedEventBase{}, ErrInvalidEventMeta
	}
	return sealedEventBase{kind: kind, meta: meta, valid: true}, nil
}

//kakera:opaque
//kakera:failclosed
type TaskAdded struct {
	sealedEventBase
	protocol task.Protocol
}

func NewTaskAdded(meta EventMeta, id task.TaskID, protocol task.Protocol) (*TaskAdded, error) {
	base, err := newTaskBase(EventKindTaskAdded, meta, id)
	if err != nil {
		return nil, err
	}
	if !protocol.IsValid() {
		return nil, ErrInvalidProtocol
	}
	return &TaskAdded{sealedEventBase: base, protocol: protocol}, nil
}

func (e *TaskAdded) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *TaskAdded) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindTaskAdded && e.protocol.IsValid()
}

func (e *TaskAdded) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *TaskAdded) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *TaskAdded) TaskID() task.TaskID { return e.hdr().eventTaskID() }

func (e *TaskAdded) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *TaskAdded) CoalesceKey() string { return "" }

func (e *TaskAdded) IsTerminal() bool { return false }

func (e *TaskAdded) Protocol() task.Protocol {
	if !e.IsValid() {
		return task.ProtocolInvalid
	}
	return e.protocol
}

//kakera:opaque
//kakera:failclosed
type TaskStateChanged struct {
	sealedEventBase
	from, to task.TaskStateKind
	protocol task.Protocol
}

func NewTaskStateChanged(meta EventMeta, id task.TaskID, from, to task.TaskStateKind) (*TaskStateChanged, error) {
	base, err := newTaskBase(EventKindTaskStateChanged, meta, id)
	if err != nil {
		return nil, err
	}
	if !from.IsValid() || !to.IsValid() || from == to {
		return nil, ErrInvalidStateKind
	}
	return &TaskStateChanged{sealedEventBase: base, from: from, to: to}, nil
}

func NewTaskStateChangedWithProtocol(
	meta EventMeta,
	id task.TaskID,
	from, to task.TaskStateKind,
	protocol task.Protocol,
) (*TaskStateChanged, error) {
	base, err := newTaskBase(EventKindTaskStateChanged, meta, id)
	if err != nil {
		return nil, err
	}
	if !from.IsValid() || !to.IsValid() || from == to {
		return nil, ErrInvalidStateKind
	}
	if !protocol.IsValid() {
		return nil, ErrInvalidProtocol
	}
	return &TaskStateChanged{sealedEventBase: base, from: from, to: to, protocol: protocol}, nil
}

func (e *TaskStateChanged) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *TaskStateChanged) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindTaskStateChanged &&
		e.from.IsValid() && e.to.IsValid() && e.from != e.to &&
		(e.protocol == task.ProtocolInvalid || e.protocol.IsValid())
}

func (e *TaskStateChanged) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *TaskStateChanged) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *TaskStateChanged) TaskID() task.TaskID { return e.hdr().eventTaskID() }

func (e *TaskStateChanged) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *TaskStateChanged) CoalesceKey() string { return "" }

func (e *TaskStateChanged) IsTerminal() bool { return e.IsValid() && e.to.IsTerminal() }

func (e *TaskStateChanged) From() task.TaskStateKind {
	if !e.IsValid() {
		return task.StateInvalid
	}
	return e.from
}

func (e *TaskStateChanged) To() task.TaskStateKind {
	if !e.IsValid() {
		return task.StateInvalid
	}
	return e.to
}

func (e *TaskStateChanged) Protocol() task.Protocol {
	if !e.IsValid() {
		return task.ProtocolInvalid
	}
	return e.protocol
}

//kakera:opaque
//kakera:failclosed
type TaskProgressUpdated struct {
	sealedEventBase
	progress ProgressSnapshot
}

func NewTaskProgressUpdated(meta EventMeta, id task.TaskID, progress ProgressSnapshot) (*TaskProgressUpdated, error) {
	base, err := newTaskBase(EventKindTaskProgressUpdated, meta, id)
	if err != nil {
		return nil, err
	}
	if !progress.IsValid() {
		return nil, ErrInvalidProgress
	}
	return &TaskProgressUpdated{sealedEventBase: base, progress: progress}, nil
}

func (e *TaskProgressUpdated) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *TaskProgressUpdated) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindTaskProgressUpdated && e.progress.IsValid()
}

func (e *TaskProgressUpdated) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *TaskProgressUpdated) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *TaskProgressUpdated) TaskID() task.TaskID { return e.hdr().eventTaskID() }

func (e *TaskProgressUpdated) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *TaskProgressUpdated) CoalesceKey() string {
	if !e.IsValid() {
		return ""
	}
	return progressCoalesceKey(e.taskID)
}

func (e *TaskProgressUpdated) IsTerminal() bool { return false }

func (e *TaskProgressUpdated) Progress() ProgressSnapshot {
	if !e.IsValid() {
		return ProgressSnapshot{}
	}
	return e.progress
}

//kakera:opaque
//kakera:failclosed
type TaskCompleted struct {
	sealedEventBase
}

func NewTaskCompleted(meta EventMeta, id task.TaskID) (*TaskCompleted, error) {
	base, err := newTaskBase(EventKindTaskCompleted, meta, id)
	if err != nil {
		return nil, err
	}
	return &TaskCompleted{sealedEventBase: base}, nil
}

func (e *TaskCompleted) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *TaskCompleted) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindTaskCompleted
}

func (e *TaskCompleted) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *TaskCompleted) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *TaskCompleted) TaskID() task.TaskID { return e.hdr().eventTaskID() }

func (e *TaskCompleted) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *TaskCompleted) CoalesceKey() string { return "" }

func (e *TaskCompleted) IsTerminal() bool { return e.IsValid() }

//kakera:opaque
//kakera:failclosed
type TaskErrored struct {
	sealedEventBase
	errKind task.ErrorKind
	message string
}

func NewTaskErrored(meta EventMeta, id task.TaskID, kind task.ErrorKind, rawMessage string) (*TaskErrored, error) {
	base, err := newTaskBase(EventKindTaskErrored, meta, id)
	if err != nil {
		return nil, err
	}
	if !kind.IsError() {
		return nil, ErrInvalidErrorKind
	}
	return &TaskErrored{sealedEventBase: base, errKind: kind, message: sanitizeErrorMessage(rawMessage)}, nil
}

func sanitizeErrorMessage(raw string) string {
	msg := redact.Text(raw)
	if len(msg) <= MaxErrorMessageBytes {
		return msg
	}
	cut := MaxErrorMessageBytes
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut]
}

func (e *TaskErrored) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *TaskErrored) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindTaskErrored && e.errKind.IsError()
}

func (e *TaskErrored) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *TaskErrored) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *TaskErrored) TaskID() task.TaskID { return e.hdr().eventTaskID() }

func (e *TaskErrored) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *TaskErrored) CoalesceKey() string { return "" }

func (e *TaskErrored) IsTerminal() bool { return e.IsValid() }

func (e *TaskErrored) ErrorKind() task.ErrorKind {
	if !e.IsValid() {
		return task.ErrorNone
	}
	return e.errKind
}

func (e *TaskErrored) Message() string {
	if !e.IsValid() {
		return ""
	}
	return e.message
}

//kakera:opaque
//kakera:failclosed
type TaskRemoved struct {
	sealedEventBase
}

func NewTaskRemoved(meta EventMeta, id task.TaskID) (*TaskRemoved, error) {
	base, err := newTaskBase(EventKindTaskRemoved, meta, id)
	if err != nil {
		return nil, err
	}
	return &TaskRemoved{sealedEventBase: base}, nil
}

func (e *TaskRemoved) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *TaskRemoved) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindTaskRemoved
}

func (e *TaskRemoved) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *TaskRemoved) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *TaskRemoved) TaskID() task.TaskID { return e.hdr().eventTaskID() }

func (e *TaskRemoved) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *TaskRemoved) CoalesceKey() string { return "" }

func (e *TaskRemoved) IsTerminal() bool { return e.IsValid() }

// GlobalConfigChanged intentionally omits config values so secret settings cannot leak over event streams.
//
//kakera:opaque
//kakera:failclosed
type GlobalConfigChanged struct {
	sealedEventBase
	keys []string
}

func NewGlobalConfigChanged(meta EventMeta, keys []string) (*GlobalConfigChanged, error) {
	base, err := newGlobalBase(EventKindGlobalConfigChanged, meta)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 || len(keys) > MaxOptionKeys {
		return nil, ErrInvalidOptionKeys
	}
	for _, k := range keys {
		if !isValidOptionKey(k) {
			return nil, ErrInvalidOptionKeys
		}
	}
	norm := slices.Clone(keys)
	slices.Sort(norm)
	norm = slices.Compact(norm)
	return &GlobalConfigChanged{sealedEventBase: base, keys: slices.Clip(norm)}, nil
}

func isValidOptionKey(k string) bool {
	if k == "" || len(k) > MaxOptionKeyBytes {
		return false
	}
	for i := range len(k) {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

func (e *GlobalConfigChanged) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *GlobalConfigChanged) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindGlobalConfigChanged && len(e.keys) > 0
}

func (e *GlobalConfigChanged) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *GlobalConfigChanged) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *GlobalConfigChanged) TaskID() task.TaskID { return 0 }

func (e *GlobalConfigChanged) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *GlobalConfigChanged) CoalesceKey() string { return "" }

func (e *GlobalConfigChanged) IsTerminal() bool { return false }

func (e *GlobalConfigChanged) Keys() []string {
	if !e.IsValid() {
		return nil
	}
	return slices.Clone(e.keys)
}

//kakera:opaque
//kakera:failclosed
type GlobalStatUpdated struct {
	sealedEventBase
	stat GlobalStat
}

func NewGlobalStatUpdated(meta EventMeta, stat GlobalStat) (*GlobalStatUpdated, error) {
	base, err := newGlobalBase(EventKindGlobalStatUpdated, meta)
	if err != nil {
		return nil, err
	}
	if !stat.IsValid() {
		return nil, ErrInvalidGlobalStat
	}
	return &GlobalStatUpdated{sealedEventBase: base, stat: stat}, nil
}

func (e *GlobalStatUpdated) hdr() *sealedEventBase {
	if e == nil {
		return nil
	}
	return &e.sealedEventBase
}

func (e *GlobalStatUpdated) IsValid() bool {
	return e != nil && e.hdr().baseValid() && e.kind == EventKindGlobalStatUpdated && e.stat.IsValid()
}

func (e *GlobalStatUpdated) Kind() EventKind { return validKind(e.IsValid(), e.hdr()) }

func (e *GlobalStatUpdated) Meta() EventMeta { return e.hdr().eventMeta() }

func (e *GlobalStatUpdated) TaskID() task.TaskID { return 0 }

func (e *GlobalStatUpdated) Backpressure() BackpressurePolicy { return e.Kind().Backpressure() }

func (e *GlobalStatUpdated) CoalesceKey() string {
	if !e.IsValid() {
		return ""
	}
	return globalStatCoalesceKey
}

func (e *GlobalStatUpdated) IsTerminal() bool { return false }

func (e *GlobalStatUpdated) Stat() GlobalStat {
	if !e.IsValid() {
		return GlobalStat{}
	}
	return e.stat
}

func validKind(valid bool, b *sealedEventBase) EventKind {
	if !valid {
		return EventKindInvalid
	}
	return b.eventKind()
}
