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

func mustGID(t testing.TB, n uint64) task.GID {
	t.Helper()
	gid, err := task.ParseGID(fmt.Sprintf("%016x", n))
	if err != nil {
		t.Fatalf("ParseGID(%d) failed: %v", n, err)
	}
	return gid
}

func mustMeta(t testing.TB, seq uint64) EventMeta {
	t.Helper()
	m, err := NewEventMeta(seq, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(seq)*time.Millisecond))
	if err != nil {
		t.Fatalf("NewEventMeta(%d) failed: %v", seq, err)
	}
	return m
}

func mustProgress(t testing.TB, seq uint64, gid task.GID, completed int64) *TaskProgressUpdated {
	t.Helper()
	ev, err := NewTaskProgressUpdated(mustMeta(t, seq), gid, ProgressSnapshot{TotalLength: 1 << 20, CompletedLength: completed})
	if err != nil {
		t.Fatalf("NewTaskProgressUpdated failed: %v", err)
	}
	return ev
}

func mustAdded(t testing.TB, seq uint64, gid task.GID) *TaskAdded {
	t.Helper()
	ev, err := NewTaskAdded(mustMeta(t, seq), gid, task.ProtocolHTTP)
	if err != nil {
		t.Fatalf("NewTaskAdded failed: %v", err)
	}
	return ev
}

func mustStateChanged(t testing.TB, seq uint64, gid task.GID, from, to task.TaskStateKind) *TaskStateChanged {
	t.Helper()
	ev, err := NewTaskStateChanged(mustMeta(t, seq), gid, from, to)
	if err != nil {
		t.Fatalf("NewTaskStateChanged failed: %v", err)
	}
	return ev
}

func mustCompleted(t testing.TB, seq uint64, gid task.GID) *TaskCompleted {
	t.Helper()
	ev, err := NewTaskCompleted(mustMeta(t, seq), gid)
	if err != nil {
		t.Fatalf("NewTaskCompleted failed: %v", err)
	}
	return ev
}

func mustErrored(t testing.TB, seq uint64, gid task.GID) *TaskErrored {
	t.Helper()
	ev, err := NewTaskErrored(mustMeta(t, seq), gid, 1, "boom")
	if err != nil {
		t.Fatalf("NewTaskErrored failed: %v", err)
	}
	return ev
}

func mustRemoved(t testing.TB, seq uint64, gid task.GID) *TaskRemoved {
	t.Helper()
	ev, err := NewTaskRemoved(mustMeta(t, seq), gid)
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
		return fmt.Sprintf("errored:%d", e.Code())
	case *TaskRemoved:
		return "removed"
	case *GlobalOptionsChanged:
		return "options:" + strings.Join(e.Keys(), ",")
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
		EventKindTaskRemoved:          {"task_removed", BackpressureBlockWithContext},
		EventKindGlobalOptionsChanged: {"global_options_changed", BackpressureBlockWithContext},
		EventKindGlobalStatUpdated:    {"global_stat_updated", BackpressureCoalesceLatest},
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
	gid := mustGID(t, 0xabc)
	opts, err := NewGlobalOptionsChanged(mustMeta(t, 7), []string{"max-overall-download-limit", "dir", "dir"})
	if err != nil {
		t.Fatalf("NewGlobalOptionsChanged failed: %v", err)
	}
	cases := []struct {
		ev       Event
		kind     EventKind
		coalKey  string
		terminal bool
		label    string
		global   bool
	}{
		{mustAdded(t, 1, gid), EventKindTaskAdded, "", false, "added:http", false},
		{mustStateChanged(t, 2, gid, task.StatePending, task.StateActive), EventKindTaskStateChanged, "", false, "state:pending->active", false},
		{mustStateChanged(t, 3, gid, task.StateActive, task.StateCompleted), EventKindTaskStateChanged, "", true, "state:active->completed", false},
		{mustProgress(t, 4, gid, 42), EventKindTaskProgressUpdated, "task:" + gid.String(), false, "progress:42", false},
		{mustCompleted(t, 5, gid), EventKindTaskCompleted, "", true, "completed", false},
		{mustErrored(t, 6, gid), EventKindTaskErrored, "", true, "errored:1", false},
		{mustRemoved(t, 8, gid), EventKindTaskRemoved, "", true, "removed", false},
		{opts, EventKindGlobalOptionsChanged, "", false, "options:dir,max-overall-download-limit", true},
		{mustGlobalStat(t, 9, 3), EventKindGlobalStatUpdated, globalStatCoalesceKey, false, "stat:3", true},
	}
	for _, tc := range cases {
		ev := tc.ev
		if !ev.IsValid() || ev.Kind() != tc.kind || ev.Backpressure() != tc.kind.Backpressure() ||
			ev.CoalesceKey() != tc.coalKey || ev.IsTerminal() != tc.terminal || !ev.Meta().IsValid() {
			t.Fatalf("%T: valid=%v kind=%v bp=%v key=%q terminal=%v", ev, ev.IsValid(), ev.Kind(), ev.Backpressure(), ev.CoalesceKey(), ev.IsTerminal())
		}
		if tc.global == ev.GID().IsValid() {
			t.Fatalf("%T: GID validity = %v, global = %v", ev, ev.GID().IsValid(), tc.global)
		}
		if !tc.global && !ev.GID().Equal(gid) {
			t.Fatalf("%T: GID = %v, want %v", ev, ev.GID(), gid)
		}
		if got := eventLabel(t, ev); got != tc.label {
			t.Fatalf("%T: label = %q, want %q", ev, got, tc.label)
		}
	}
}

func TestVariantConstructorRejections(t *testing.T) {
	gid := mustGID(t, 1)
	m := mustMeta(t, 1)
	var zeroMeta EventMeta
	var zeroGID task.GID
	checks := []struct {
		name string
		err  error
		want error
	}{
		{"added_meta", second(NewTaskAdded(zeroMeta, gid, task.ProtocolHTTP)), ErrInvalidEventMeta},
		{"added_gid", second(NewTaskAdded(m, zeroGID, task.ProtocolHTTP)), ErrInvalidGID},
		{"added_protocol", second(NewTaskAdded(m, gid, task.ProtocolInvalid)), ErrInvalidProtocol},
		{"state_same", second(NewTaskStateChanged(m, gid, task.StateActive, task.StateActive)), ErrInvalidStateKind},
		{"state_invalid_from", second(NewTaskStateChanged(m, gid, task.StateInvalid, task.StateActive)), ErrInvalidStateKind},
		{"state_invalid_to", second(NewTaskStateChanged(m, gid, task.StateActive, task.StateInvalid)), ErrInvalidStateKind},
		{"state_gid", second(NewTaskStateChanged(m, zeroGID, task.StatePending, task.StateActive)), ErrInvalidGID},
		{"progress_negative", second(NewTaskProgressUpdated(m, gid, ProgressSnapshot{TotalLength: 10, CompletedLength: -1})), ErrInvalidProgress},
		{"progress_overflow", second(NewTaskProgressUpdated(m, gid, ProgressSnapshot{TotalLength: 10, CompletedLength: 11})), ErrInvalidProgress},
		{"progress_total", second(NewTaskProgressUpdated(m, gid, ProgressSnapshot{TotalLength: -2})), ErrInvalidProgress},
		{"progress_meta", second(NewTaskProgressUpdated(zeroMeta, gid, ProgressSnapshot{})), ErrInvalidEventMeta},
		{"completed_gid", second(NewTaskCompleted(m, zeroGID)), ErrInvalidGID},
		{"errored_code_zero", second(NewTaskErrored(m, gid, 0, "x")), ErrInvalidErrorCode},
		{"errored_code_negative", second(NewTaskErrored(m, gid, -1, "x")), ErrInvalidErrorCode},
		{"errored_gid", second(NewTaskErrored(m, zeroGID, 1, "x")), ErrInvalidGID},
		{"removed_meta", second(NewTaskRemoved(zeroMeta, gid)), ErrInvalidEventMeta},
		{"options_empty", second(NewGlobalOptionsChanged(m, nil)), ErrInvalidOptionKeys},
		{"options_bad_key", second(NewGlobalOptionsChanged(m, []string{"Dir"})), ErrInvalidOptionKeys},
		{"options_space", second(NewGlobalOptionsChanged(m, []string{"a b"})), ErrInvalidOptionKeys},
		{"options_long", second(NewGlobalOptionsChanged(m, []string{strings.Repeat("a", MaxOptionKeyBytes+1)})), ErrInvalidOptionKeys},
		{"options_too_many", second(NewGlobalOptionsChanged(m, make([]string, MaxOptionKeys+1))), ErrInvalidOptionKeys},
		{"options_meta", second(NewGlobalOptionsChanged(zeroMeta, []string{"dir"})), ErrInvalidEventMeta},
		{"stat_negative", second(NewGlobalStatUpdated(m, GlobalStat{DownloadSpeed: -1})), ErrInvalidGlobalStat},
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
		(*GlobalOptionsChanged)(nil), &GlobalOptionsChanged{},
		(*GlobalStatUpdated)(nil), &GlobalStatUpdated{},
	}
	for _, ev := range variants {
		if ev.IsValid() || ev.Kind() != EventKindInvalid || ev.Backpressure() != BackpressureInvalid ||
			ev.CoalesceKey() != "" || ev.IsTerminal() || ev.GID().IsValid() || ev.Meta().IsValid() {
			t.Fatalf("%T (%v) must fail closed", ev, ev == nil)
		}
	}
	var nilAdded *TaskAdded
	var nilState *TaskStateChanged
	var nilProgress *TaskProgressUpdated
	var nilErr *TaskErrored
	var nilOpts *GlobalOptionsChanged
	var nilStat *GlobalStatUpdated
	if nilAdded.Protocol() != task.ProtocolInvalid || nilState.From() != task.StateInvalid || nilState.To() != task.StateInvalid ||
		nilState.Protocol() != task.ProtocolInvalid ||
		nilProgress.Progress() != (ProgressSnapshot{}) || nilErr.Code() != 0 || nilErr.Message() != "" ||
		nilOpts.Keys() != nil || nilStat.Stat() != (GlobalStat{}) {
		t.Fatal("nil variant accessors must return zero values")
	}
	var zeroState TaskStateChanged
	if zeroState.Protocol() != task.ProtocolInvalid {
		t.Fatalf("zero TaskStateChanged.Protocol() = %v, want ProtocolInvalid", zeroState.Protocol())
	}
}

func TestTaskStateChangedWithProtocolAndBackwardsCompatibility(t *testing.T) {
	meta := mustMeta(t, 10)
	gid := mustGID(t, 42)

	compat, err := NewTaskStateChanged(meta, gid, task.StateFinalizing, task.StateCompleted)
	if err != nil {
		t.Fatalf("NewTaskStateChanged: %v", err)
	}
	if !compat.IsValid() || compat.Protocol() != task.ProtocolInvalid {
		t.Fatalf("compat valid=%v protocol=%v, want (true, ProtocolInvalid)", compat.IsValid(), compat.Protocol())
	}

	btEv, err := NewTaskStateChangedWithProtocol(meta, gid, task.StateFinalizing, task.StateCompleted, task.ProtocolBitTorrent)
	if err != nil {
		t.Fatalf("NewTaskStateChangedWithProtocol(BT): %v", err)
	}
	if !btEv.IsValid() || btEv.From() != task.StateFinalizing || btEv.To() != task.StateCompleted ||
		btEv.Protocol() != task.ProtocolBitTorrent || !btEv.IsTerminal() {
		t.Fatalf("unexpected BT TaskStateChanged: valid=%v from=%v to=%v proto=%v",
			btEv.IsValid(), btEv.From(), btEv.To(), btEv.Protocol())
	}

	httpEv, err := NewTaskStateChangedWithProtocol(meta, gid, task.StatePending, task.StateResolving, task.ProtocolHTTP)
	if err != nil {
		t.Fatalf("NewTaskStateChangedWithProtocol(HTTP): %v", err)
	}
	if !httpEv.IsValid() || httpEv.Protocol() != task.ProtocolHTTP || httpEv.IsTerminal() {
		t.Fatalf("unexpected HTTP TaskStateChanged: valid=%v proto=%v terminal=%v",
			httpEv.IsValid(), httpEv.Protocol(), httpEv.IsTerminal())
	}

	if _, err := NewTaskStateChangedWithProtocol(meta, gid, task.StatePending, task.StateResolving, task.ProtocolInvalid); !errors.Is(err, ErrInvalidProtocol) {
		t.Fatalf("invalid protocol err = %v, want ErrInvalidProtocol", err)
	}
	if _, err := NewTaskStateChangedWithProtocol(meta, gid, task.StateActive, task.StateActive, task.ProtocolHTTP); !errors.Is(err, ErrInvalidStateKind) {
		t.Fatalf("same state err = %v, want ErrInvalidStateKind", err)
	}
	if _, err := NewTaskStateChangedWithProtocol(EventMeta{}, gid, task.StatePending, task.StateResolving, task.ProtocolHTTP); !errors.Is(err, ErrInvalidEventMeta) {
		t.Fatalf("invalid meta err = %v, want ErrInvalidEventMeta", err)
	}
	var invalidGID task.GID
	if _, err := NewTaskStateChangedWithProtocol(meta, invalidGID, task.StatePending, task.StateResolving, task.ProtocolHTTP); !errors.Is(err, ErrInvalidGID) {
		t.Fatalf("invalid gid err = %v, want ErrInvalidGID", err)
	}
}

func TestTaskErroredRedactsAndTruncates(t *testing.T) {
	gid := mustGID(t, 2)
	raw := "fetch https://alice:hunter2@example.com/f.iso?token=s3cr3t failed: Authorization: Bearer abcdef"
	ev, err := NewTaskErrored(mustMeta(t, 1), gid, 22, raw)
	if err != nil {
		t.Fatalf("NewTaskErrored failed: %v", err)
	}
	for _, leaked := range []string{"hunter2", "s3cr3t", "abcdef"} {
		if strings.Contains(ev.Message(), leaked) {
			t.Fatalf("Message() leaked %q: %q", leaked, ev.Message())
		}
	}
	if ev.Code() != 22 || !strings.Contains(ev.Message(), "example.com") {
		t.Fatalf("unexpected errored event: code=%d msg=%q", ev.Code(), ev.Message())
	}

	long := strings.Repeat("é", MaxErrorMessageBytes)
	ev2, err := NewTaskErrored(mustMeta(t, 2), gid, 3, long)
	if err != nil {
		t.Fatalf("NewTaskErrored(long) failed: %v", err)
	}
	if n := len(ev2.Message()); n > MaxErrorMessageBytes || n < MaxErrorMessageBytes-3 || !utf8.ValidString(ev2.Message()) {
		t.Fatalf("truncated message len=%d valid=%v", n, utf8.ValidString(ev2.Message()))
	}
}

func TestGlobalOptionsChangedKeysAreSortedDedupedCopies(t *testing.T) {
	in := []string{"split", "dir", "split", "all-proxy"}
	ev, err := NewGlobalOptionsChanged(mustMeta(t, 1), in)
	if err != nil {
		t.Fatalf("NewGlobalOptionsChanged failed: %v", err)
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
