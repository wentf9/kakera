package events

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/task"
)

var _ Event = (*TaskAdded)(nil)

func mustTaskID(t testing.TB, n int64) task.TaskID {
	t.Helper()
	id, err := task.TaskIDFromInt64(n)
	if err != nil {
		t.Fatalf("TaskIDFromInt64(%d) failed: %v", n, err)
	}
	return id
}

func mustMeta(t testing.TB, seq uint64) EventMeta {
	t.Helper()
	m, err := NewEventMeta(seq, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(seq)*time.Millisecond))
	if err != nil {
		t.Fatalf("NewEventMeta(%d) failed: %v", seq, err)
	}
	return m
}

func mustProgress(t testing.TB, seq uint64, id task.TaskID, completed int64) *TaskProgressUpdated {
	t.Helper()
	ev, err := NewTaskProgressUpdated(mustMeta(t, seq), id, ProgressSnapshot{TotalLength: 1 << 20, CompletedLength: completed})
	if err != nil {
		t.Fatalf("NewTaskProgressUpdated failed: %v", err)
	}
	return ev
}

func mustAdded(t testing.TB, seq uint64, id task.TaskID) *TaskAdded {
	t.Helper()
	ev, err := NewTaskAdded(mustMeta(t, seq), id, task.ProtocolHTTP)
	if err != nil {
		t.Fatalf("NewTaskAdded failed: %v", err)
	}
	return ev
}

func mustStateChanged(t testing.TB, seq uint64, id task.TaskID, from, to task.TaskStateKind) *TaskStateChanged {
	t.Helper()
	ev, err := NewTaskStateChanged(mustMeta(t, seq), id, from, to)
	if err != nil {
		t.Fatalf("NewTaskStateChanged failed: %v", err)
	}
	return ev
}

func mustCompleted(t testing.TB, seq uint64, id task.TaskID) *TaskCompleted {
	t.Helper()
	ev, err := NewTaskCompleted(mustMeta(t, seq), id)
	if err != nil {
		t.Fatalf("NewTaskCompleted failed: %v", err)
	}
	return ev
}

func mustErrored(t testing.TB, seq uint64, id task.TaskID) *TaskErrored {
	t.Helper()
	ev, err := NewTaskErrored(mustMeta(t, seq), id, task.ErrorNetwork, "boom")
	if err != nil {
		t.Fatalf("NewTaskErrored failed: %v", err)
	}
	return ev
}

func mustRemoved(t testing.TB, seq uint64, id task.TaskID) *TaskRemoved {
	t.Helper()
	ev, err := NewTaskRemoved(mustMeta(t, seq), id)
	if err != nil {
		t.Fatalf("NewTaskRemoved failed: %v", err)
	}
	return ev
}

func mustGlobalStat(t testing.TB, seq uint64, active int) *GlobalStatUpdated {
	t.Helper()
	ev, err := NewGlobalStatUpdated(mustMeta(t, seq), GlobalStat{NumActive: active})
	if err != nil {
		t.Fatalf("NewGlobalStatUpdated failed: %v", err)
	}
	return ev
}

func eventLabel(t *testing.T, ev Event) string {
	t.Helper()
	switch e := ev.(type) {
	case *TaskAdded:
		return "added:" + e.Protocol().String()
	case *TaskStateChanged:
		return "state:" + e.From().String() + "->" + e.To().String()
	case *TaskProgressUpdated:
		return fmt.Sprintf("progress:%d", e.Progress().CompletedLength)
	case *TaskCompleted:
		return "completed"
	case *TaskErrored:
		return "errored:" + e.ErrorKind().String()
	case *TaskRemoved:
		return "removed"
	case *GlobalConfigChanged:
		return "config:" + strings.Join(e.Keys(), ",")
	case *GlobalStatUpdated:
		return fmt.Sprintf("stat:%d", e.Stat().NumActive)
	default:
		t.Fatalf("unexpected event variant %T", ev)
		return ""
	}
}

func TestEventMetaFailClosed(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := NewEventMeta(0, at); !errors.Is(err, ErrInvalidEventMeta) {
		t.Fatalf("NewEventMeta(0) = %v, want ErrInvalidEventMeta", err)
	}
	if _, err := NewEventMeta(1, time.Time{}); !errors.Is(err, ErrInvalidEventMeta) {
		t.Fatalf("NewEventMeta(zero time) = %v, want ErrInvalidEventMeta", err)
	}
	var zero EventMeta
	if zero.IsValid() || zero.Seq() != 0 || !zero.At().IsZero() {
		t.Fatal("zero EventMeta must be invalid with zero accessors")
	}
	m, err := NewEventMeta(7, at)
	if err != nil || !m.IsValid() || m.Seq() != 7 || !m.At().Equal(at) {
		t.Fatalf("NewEventMeta(7) = %+v, %v", m, err)
	}
}

func TestEnumStringsAndPolicies(t *testing.T) {
	want := map[EventKind]struct {
		name string
		bp   BackpressurePolicy
	}{
		EventKindTaskAdded:            {"task_added", BackpressureBlockWithContext},
		EventKindTaskStateChanged:     {"task_state_changed", BackpressureBlockWithContext},
		EventKindTaskProgressUpdated:  {"task_progress_updated", BackpressureCoalesceLatest},
		EventKindTaskCompleted:        {"task_completed", BackpressureBlockWithContext},
		EventKindTaskErrored:          {"task_errored", BackpressureBlockWithContext},
		EventKindTaskRemoved:         {"task_removed", BackpressureBlockWithContext},
		EventKindGlobalConfigChanged: {"global_config_changed", BackpressureBlockWithContext},
		EventKindGlobalStatUpdated:   {"global_stat_updated", BackpressureCoalesceLatest},
	}
	for k, w := range want {
		if !k.IsValid() || k.String() != w.name || k.Backpressure() != w.bp {
			t.Fatalf("kind %d: valid=%v name=%q bp=%v, want %q/%v", k, k.IsValid(), k.String(), k.Backpressure(), w.name, w.bp)
		}
	}
	for _, k := range []EventKind{EventKindInvalid, EventKindGlobalStatUpdated + 1} {
		if k.IsValid() || k.String() != "invalid" || k.Backpressure() != BackpressureInvalid {
			t.Fatalf("kind %d must be invalid", k)
		}
	}
	if BackpressureBlockWithContext.String() != "block_with_context" || BackpressureCoalesceLatest.String() != "coalesce_latest" {
		t.Fatal("unexpected BackpressurePolicy names")
	}
	if BackpressureInvalid.IsValid() || BackpressureInvalid.String() != "invalid" || BackpressurePolicy(9).IsValid() {
		t.Fatal("invalid BackpressurePolicy must fail closed")
	}
}

func TestVariantConstructorsAndAccessors(t *testing.T) {
	id := mustTaskID(t, 0xabc)
	cfg, err := NewGlobalConfigChanged(mustMeta(t, 7), []string{"max-overall-download-limit", "dir", "dir"})
	if err != nil {
		t.Fatalf("NewGlobalConfigChanged failed: %v", err)
	}
	statEv, err := NewGlobalStatUpdated(mustMeta(t, 9), GlobalStat{
		DownloadSpeed:          1024,
		UploadSpeed:            512,
		EffectiveDownloadLimit: 4096,
		EffectiveUploadLimit:   2048,
		NumActive:              3,
	})
	if err != nil {
		t.Fatalf("NewGlobalStatUpdated failed: %v", err)
	}
	if statEv.Stat().EffectiveDownloadLimit != 4096 || statEv.Stat().EffectiveUploadLimit != 2048 {
		t.Fatalf("GlobalStat limits = %+v, want 4096/2048", statEv.Stat())
	}
	cases := []struct {
		ev       Event
		kind     EventKind
		coalKey  string
		terminal bool
		label    string
		global   bool
	}{
		{mustAdded(t, 1, id), EventKindTaskAdded, "", false, "added:http", false},
		{mustStateChanged(t, 2, id, task.StatePending, task.StateActive), EventKindTaskStateChanged, "", false, "state:pending->active", false},
		{mustStateChanged(t, 3, id, task.StateActive, task.StateCompleted), EventKindTaskStateChanged, "", true, "state:active->completed", false},
		{mustProgress(t, 4, id, 42), EventKindTaskProgressUpdated, "task:" + id.String(), false, "progress:42", false},
		{mustCompleted(t, 5, id), EventKindTaskCompleted, "", true, "completed", false},
		{mustErrored(t, 6, id), EventKindTaskErrored, "", true, "errored:network", false},
		{mustRemoved(t, 8, id), EventKindTaskRemoved, "", true, "removed", false},
		{cfg, EventKindGlobalConfigChanged, "", false, "config:dir,max-overall-download-limit", true},
		{statEv, EventKindGlobalStatUpdated, globalStatCoalesceKey, false, "stat:3", true},
	}
	for _, tc := range cases {
		ev := tc.ev
		if !ev.IsValid() || ev.Kind() != tc.kind || ev.Backpressure() != tc.kind.Backpressure() ||
			ev.CoalesceKey() != tc.coalKey || ev.IsTerminal() != tc.terminal || !ev.Meta().IsValid() {
			t.Fatalf("%T: valid=%v kind=%v bp=%v key=%q terminal=%v", ev, ev.IsValid(), ev.Kind(), ev.Backpressure(), ev.CoalesceKey(), ev.IsTerminal())
		}
		if tc.global == ev.TaskID().IsValid() {
			t.Fatalf("%T: TaskID validity = %v, global = %v", ev, ev.TaskID().IsValid(), tc.global)
		}
		if tc.global && ev.TaskID() != 0 {
			t.Fatalf("%T: global event TaskID = %v, want 0", ev, ev.TaskID())
		}
		if !tc.global && ev.TaskID() != id {
			t.Fatalf("%T: TaskID = %v, want %v", ev, ev.TaskID(), id)
		}
		if got := eventLabel(t, ev); got != tc.label {
			t.Fatalf("%T: label = %q, want %q", ev, got, tc.label)
		}
	}
}

func TestVariantConstructorRejections(t *testing.T) {
	id := mustTaskID(t, 1)
	m := mustMeta(t, 1)
	var zeroMeta EventMeta
	const (
		zeroID task.TaskID = 0
		negID  task.TaskID = -1
	)
	checks := []struct {
		name string
		err  error
		want error
	}{
		{"added_meta", second(NewTaskAdded(zeroMeta, id, task.ProtocolHTTP)), ErrInvalidEventMeta},
		{"added_id_zero", second(NewTaskAdded(m, zeroID, task.ProtocolHTTP)), ErrInvalidTaskID},
		{"added_id_negative", second(NewTaskAdded(m, negID, task.ProtocolHTTP)), ErrInvalidTaskID},
		{"added_protocol", second(NewTaskAdded(m, id, task.ProtocolInvalid)), ErrInvalidProtocol},
		{"state_same", second(NewTaskStateChanged(m, id, task.StateActive, task.StateActive)), ErrInvalidStateKind},
		{"state_invalid_from", second(NewTaskStateChanged(m, id, task.StateInvalid, task.StateActive)), ErrInvalidStateKind},
		{"state_invalid_to", second(NewTaskStateChanged(m, id, task.StateActive, task.StateInvalid)), ErrInvalidStateKind},
		{"state_id_zero", second(NewTaskStateChanged(m, zeroID, task.StatePending, task.StateActive)), ErrInvalidTaskID},
		{"state_id_negative", second(NewTaskStateChanged(m, negID, task.StatePending, task.StateActive)), ErrInvalidTaskID},
		{"progress_negative", second(NewTaskProgressUpdated(m, id, ProgressSnapshot{TotalLength: 10, CompletedLength: -1})), ErrInvalidProgress},
		{"progress_overflow", second(NewTaskProgressUpdated(m, id, ProgressSnapshot{TotalLength: 10, CompletedLength: 11})), ErrInvalidProgress},
		{"progress_total", second(NewTaskProgressUpdated(m, id, ProgressSnapshot{TotalLength: -2})), ErrInvalidProgress},
		{"progress_meta", second(NewTaskProgressUpdated(zeroMeta, id, ProgressSnapshot{})), ErrInvalidEventMeta},
		{"progress_id_zero", second(NewTaskProgressUpdated(m, zeroID, ProgressSnapshot{})), ErrInvalidTaskID},
		{"progress_id_negative", second(NewTaskProgressUpdated(m, negID, ProgressSnapshot{})), ErrInvalidTaskID},
		{"completed_id_zero", second(NewTaskCompleted(m, zeroID)), ErrInvalidTaskID},
		{"completed_id_negative", second(NewTaskCompleted(m, negID)), ErrInvalidTaskID},
		{"errored_kind_none", second(NewTaskErrored(m, id, task.ErrorNone, "x")), ErrInvalidErrorKind},
		{"errored_kind_invalid", second(NewTaskErrored(m, id, task.ErrorKind(255), "x")), ErrInvalidErrorKind},
		{"errored_id_zero", second(NewTaskErrored(m, zeroID, task.ErrorNetwork, "x")), ErrInvalidTaskID},
		{"errored_id_negative", second(NewTaskErrored(m, negID, task.ErrorNetwork, "x")), ErrInvalidTaskID},
		{"removed_meta", second(NewTaskRemoved(zeroMeta, id)), ErrInvalidEventMeta},
		{"removed_id_zero", second(NewTaskRemoved(m, zeroID)), ErrInvalidTaskID},
		{"removed_id_negative", second(NewTaskRemoved(m, negID)), ErrInvalidTaskID},
		{"config_empty", second(NewGlobalConfigChanged(m, nil)), ErrInvalidOptionKeys},
		{"config_bad_key", second(NewGlobalConfigChanged(m, []string{"Dir"})), ErrInvalidOptionKeys},
		{"config_space", second(NewGlobalConfigChanged(m, []string{"a b"})), ErrInvalidOptionKeys},
		{"config_long", second(NewGlobalConfigChanged(m, []string{strings.Repeat("a", MaxOptionKeyBytes+1)})), ErrInvalidOptionKeys},
		{"config_too_many", second(NewGlobalConfigChanged(m, make([]string, MaxOptionKeys+1))), ErrInvalidOptionKeys},
		{"config_meta", second(NewGlobalConfigChanged(zeroMeta, []string{"dir"})), ErrInvalidEventMeta},
		{"stat_negative_speed", second(NewGlobalStatUpdated(m, GlobalStat{DownloadSpeed: -1})), ErrInvalidGlobalStat},
		{"stat_negative_download_limit", second(NewGlobalStatUpdated(m, GlobalStat{EffectiveDownloadLimit: -1})), ErrInvalidGlobalStat},
		{"stat_negative_upload_limit", second(NewGlobalStatUpdated(m, GlobalStat{EffectiveUploadLimit: -1})), ErrInvalidGlobalStat},
		{"stat_stopped", second(NewGlobalStatUpdated(m, GlobalStat{NumStopped: 2, NumStoppedTotal: 1})), ErrInvalidGlobalStat},
		{"stat_meta", second(NewGlobalStatUpdated(zeroMeta, GlobalStat{})), ErrInvalidEventMeta},
	}
	for _, c := range checks {
		if !errors.Is(c.err, c.want) {
			t.Fatalf("%s: err = %v, want %v", c.name, c.err, c.want)
		}
	}
}

func second[T any](_ T, err error) error { return err }

func TestNilAndZeroVariantsFailClosed(t *testing.T) {
	variants := []Event{
		(*TaskAdded)(nil), &TaskAdded{},
		(*TaskStateChanged)(nil), &TaskStateChanged{},
		(*TaskProgressUpdated)(nil), &TaskProgressUpdated{},
		(*TaskCompleted)(nil), &TaskCompleted{},
		(*TaskErrored)(nil), &TaskErrored{},
		(*TaskRemoved)(nil), &TaskRemoved{},
		(*GlobalConfigChanged)(nil), &GlobalConfigChanged{},
		(*GlobalStatUpdated)(nil), &GlobalStatUpdated{},
	}
	for _, ev := range variants {
		if ev.IsValid() || ev.Kind() != EventKindInvalid || ev.Backpressure() != BackpressureInvalid ||
			ev.CoalesceKey() != "" || ev.IsTerminal() || ev.TaskID().IsValid() || ev.Meta().IsValid() {
			t.Fatalf("%T (%v) must fail closed", ev, ev == nil)
		}
	}
	var nilAdded *TaskAdded
	var nilState *TaskStateChanged
	var nilProgress *TaskProgressUpdated
	var nilErr *TaskErrored
	var nilCfg *GlobalConfigChanged
	var nilStat *GlobalStatUpdated
	if nilAdded.Protocol() != task.ProtocolInvalid || nilState.From() != task.StateInvalid || nilState.To() != task.StateInvalid ||
		nilState.Protocol() != task.ProtocolInvalid ||
		nilProgress.Progress() != (ProgressSnapshot{}) || nilErr.ErrorKind() != task.ErrorNone || nilErr.Message() != "" ||
		nilCfg.Keys() != nil || nilStat.Stat() != (GlobalStat{}) {
		t.Fatal("nil variant accessors must return zero values")
	}
	var zeroState TaskStateChanged
	if zeroState.Protocol() != task.ProtocolInvalid {
		t.Fatalf("zero TaskStateChanged.Protocol() = %v, want ProtocolInvalid", zeroState.Protocol())
	}
	var zeroErr TaskErrored
	if zeroErr.ErrorKind() != task.ErrorNone {
		t.Fatalf("zero TaskErrored.ErrorKind() = %v, want ErrorNone", zeroErr.ErrorKind())
	}
	forgedGlobal := &GlobalStatUpdated{
		sealedEventBase: sealedEventBase{
			kind:   EventKindGlobalStatUpdated,
			meta:   mustMeta(t, 1),
			taskID: task.TaskID(-1),
			valid:  true,
		},
	}
	if forgedGlobal.IsValid() {
		t.Fatal("forged global event with negative TaskID must fail closed")
	}
}

func TestTaskStateChangedWithProtocolAndBackwardsCompatibility(t *testing.T) {
	meta := mustMeta(t, 10)
	id := mustTaskID(t, 42)

	compat, err := NewTaskStateChanged(meta, id, task.StateFinalizing, task.StateCompleted)
	if err != nil {
		t.Fatalf("NewTaskStateChanged: %v", err)
	}
	if !compat.IsValid() || compat.Protocol() != task.ProtocolInvalid {
		t.Fatalf("compat valid=%v protocol=%v, want (true, ProtocolInvalid)", compat.IsValid(), compat.Protocol())
	}

	btEv, err := NewTaskStateChangedWithProtocol(meta, id, task.StateFinalizing, task.StateCompleted, task.ProtocolBitTorrent)
	if err != nil {
		t.Fatalf("NewTaskStateChangedWithProtocol(BT): %v", err)
	}
	if !btEv.IsValid() || btEv.From() != task.StateFinalizing || btEv.To() != task.StateCompleted ||
		btEv.Protocol() != task.ProtocolBitTorrent || !btEv.IsTerminal() {
		t.Fatalf("unexpected BT TaskStateChanged: valid=%v from=%v to=%v proto=%v",
			btEv.IsValid(), btEv.From(), btEv.To(), btEv.Protocol())
	}

	httpEv, err := NewTaskStateChangedWithProtocol(meta, id, task.StatePending, task.StateResolving, task.ProtocolHTTP)
	if err != nil {
		t.Fatalf("NewTaskStateChangedWithProtocol(HTTP): %v", err)
	}
	if !httpEv.IsValid() || httpEv.Protocol() != task.ProtocolHTTP || httpEv.IsTerminal() {
		t.Fatalf("unexpected HTTP TaskStateChanged: valid=%v proto=%v terminal=%v",
			httpEv.IsValid(), httpEv.Protocol(), httpEv.IsTerminal())
	}

	if _, err := NewTaskStateChangedWithProtocol(meta, id, task.StatePending, task.StateResolving, task.ProtocolInvalid); !errors.Is(err, ErrInvalidProtocol) {
		t.Fatalf("invalid protocol err = %v, want ErrInvalidProtocol", err)
	}
	if _, err := NewTaskStateChangedWithProtocol(meta, id, task.StateActive, task.StateActive, task.ProtocolHTTP); !errors.Is(err, ErrInvalidStateKind) {
		t.Fatalf("same state err = %v, want ErrInvalidStateKind", err)
	}
	if _, err := NewTaskStateChangedWithProtocol(EventMeta{}, id, task.StatePending, task.StateResolving, task.ProtocolHTTP); !errors.Is(err, ErrInvalidEventMeta) {
		t.Fatalf("invalid meta err = %v, want ErrInvalidEventMeta", err)
	}
	if _, err := NewTaskStateChangedWithProtocol(meta, 0, task.StatePending, task.StateResolving, task.ProtocolHTTP); !errors.Is(err, ErrInvalidTaskID) {
		t.Fatalf("invalid task id err = %v, want ErrInvalidTaskID", err)
	}
	if _, err := NewTaskStateChangedWithProtocol(meta, task.TaskID(-1), task.StatePending, task.StateResolving, task.ProtocolHTTP); !errors.Is(err, ErrInvalidTaskID) {
		t.Fatalf("negative task id err = %v, want ErrInvalidTaskID", err)
	}
}

func TestTaskErroredRedactsAndTruncates(t *testing.T) {
	id := mustTaskID(t, 2)
	raw := "fetch https://alice:hunter2@example.com/f.iso?token=s3cr3t failed: Authorization: Bearer abcdef"
	ev, err := NewTaskErrored(mustMeta(t, 1), id, task.ErrorRemoteFatal, raw)
	if err != nil {
		t.Fatalf("NewTaskErrored failed: %v", err)
	}
	for _, leaked := range []string{"hunter2", "s3cr3t", "abcdef"} {
		if strings.Contains(ev.Message(), leaked) {
			t.Fatalf("Message() leaked %q: %q", leaked, ev.Message())
		}
	}
	if ev.ErrorKind() != task.ErrorRemoteFatal || !strings.Contains(ev.Message(), "example.com") {
		t.Fatalf("unexpected errored event: kind=%v msg=%q", ev.ErrorKind(), ev.Message())
	}

	long := strings.Repeat("é", MaxErrorMessageBytes)
	ev2, err := NewTaskErrored(mustMeta(t, 2), id, task.ErrorNotFound, long)
	if err != nil {
		t.Fatalf("NewTaskErrored(long) failed: %v", err)
	}
	if n := len(ev2.Message()); n > MaxErrorMessageBytes || n < MaxErrorMessageBytes-3 || !utf8.ValidString(ev2.Message()) {
		t.Fatalf("truncated message len=%d valid=%v", n, utf8.ValidString(ev2.Message()))
	}
}

func TestGlobalConfigChangedKeysAreSortedDedupedCopies(t *testing.T) {
	in := []string{"split", "dir", "split", "all-proxy"}
	ev, err := NewGlobalConfigChanged(mustMeta(t, 1), in)
	if err != nil {
		t.Fatalf("NewGlobalConfigChanged failed: %v", err)
	}
	in[0] = "mutated"
	keys := ev.Keys()
	if !slices.Equal(keys, []string{"all-proxy", "dir", "split"}) {
		t.Fatalf("Keys() = %v", keys)
	}
	keys[0] = "mutated"
	if ev.Keys()[0] != "all-proxy" {
		t.Fatal("Keys() must return a defensive copy")
	}
}
