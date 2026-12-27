package task_test

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

type seqEntropy struct {
	mu   sync.Mutex
	next byte
}

func (r *seqEntropy) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range p {
		r.next++
		p[i] = r.next
	}
	return len(p), nil
}

type failingEntropy struct{}

func (failingEntropy) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func epochPlus(d time.Duration) time.Time {
	return task.SnowflakeEpoch().Add(d)
}

func TestTaskIDGeneratorMonotonicAndClockRegression(t *testing.T) {
	g := task.NewTaskIDGenerator()
	ent := &seqEntropy{}
	var prev task.TaskID
	times := []time.Duration{
		0, 0, time.Millisecond, time.Second, time.Second, 500 * time.Millisecond,
		0, time.Second + time.Millisecond, 2 * time.Second,
	}
	for i, off := range times {
		id, err := g.Next(epochPlus(off), ent)
		if err != nil {
			t.Fatalf("Next #%d: %v", i, err)
		}
		if !id.IsValid() || id <= prev {
			t.Fatalf("Next #%d not strictly increasing: prev=%d id=%d", i, prev, id)
		}
		if prev.IsValid() && prev.String() >= id.String() {
			t.Fatalf("Next #%d hex not lexicographically increasing: prev=%s id=%s", i, prev, id)
		}
		if parsed, err := task.ParseTaskID(id.String()); err != nil || parsed != id {
			t.Fatalf("ParseTaskID(%q) = (%d, %v)", id.String(), parsed, err)
		}
		prev = id
	}
	if ts := prev.Timestamp(); !ts.Equal(epochPlus(2 * time.Second)) {
		t.Fatalf("Timestamp = %v, want epoch+2s", ts)
	}
	if !task.TaskID(0).Timestamp().Equal(task.SnowflakeEpoch()) {
		t.Fatal("invalid TaskID timestamp must be epoch")
	}
}

func TestTaskIDGeneratorSequenceOverflowBorrowsNextMillisecond(t *testing.T) {
	g := task.NewTaskIDGenerator()
	ent := &seqEntropy{}
	now := epochPlus(10 * time.Millisecond)
	var prev task.TaskID
	for i := range 4096 + 10 {
		id, err := g.Next(now, ent)
		if err != nil {
			t.Fatalf("Next #%d: %v", i, err)
		}
		if id <= prev {
			t.Fatalf("Next #%d not increasing", i)
		}
		prev = id
	}
	if got := prev.Timestamp(); !got.Equal(epochPlus(11 * time.Millisecond)) {
		t.Fatalf("sequence overflow must borrow next millisecond, got %v", got.Sub(task.SnowflakeEpoch()))
	}
}

func TestTaskIDGeneratorErrorsLeaveStateUnchanged(t *testing.T) {
	g := task.NewTaskIDGenerator()
	if _, err := g.Next(epochPlus(time.Second), nil); !errors.Is(err, task.ErrNilEntropy) {
		t.Fatalf("nil entropy = %v", err)
	}
	if _, err := g.Next(task.SnowflakeEpoch().Add(-time.Millisecond), &seqEntropy{}); !errors.Is(err, task.ErrClockBeforeEpoch) {
		t.Fatalf("before epoch = %v", err)
	}
	if _, err := g.Next(epochPlus(time.Second), failingEntropy{}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("failing entropy = %v", err)
	}
	if _, err := g.Next(epochPlus(70*365*24*time.Hour), &seqEntropy{}); !errors.Is(err, task.ErrClockOverflow) {
		t.Fatalf("overflow = %v", err)
	}
	var nilGen *task.TaskIDGenerator
	if _, err := nilGen.Next(epochPlus(0), &seqEntropy{}); !errors.Is(err, task.ErrInvalidTaskID) {
		t.Fatalf("nil generator = %v", err)
	}
	nilGen.Observe(1)
	id, err := g.Next(task.SnowflakeEpoch(), &seqEntropy{next: 255})
	if err != nil || !id.IsValid() {
		t.Fatalf("first ID at exact epoch must be valid: %d %v", id, err)
	}
}

func TestTaskIDGeneratorObserveAcrossRestart(t *testing.T) {
	g1 := task.NewTaskIDGenerator()
	ent := &seqEntropy{}
	last, err := g1.Next(epochPlus(time.Hour), ent)
	if err != nil {
		t.Fatal(err)
	}
	g2 := task.NewTaskIDGenerator()
	g2.Observe(last)
	g2.Observe(1)
	g2.Observe(0)
	id, err := g2.Next(epochPlus(time.Minute), ent)
	if err != nil || id <= last {
		t.Fatalf("Observe must keep IDs monotonic across clock regression on restart: last=%d id=%d err=%v", last, id, err)
	}
}

func TestTaskIDGeneratorConcurrentUnique(t *testing.T) {
	defer goleak.VerifyNone(t)
	g := task.NewTaskIDGenerator()
	ent := &seqEntropy{}
	const workers, perWorker = 8, 500
	results := make([][]task.TaskID, workers)
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for w := range workers {
			if err := n.Go(func(context.Context) error {
				for i := range perWorker {
					id, err := g.Next(epochPlus(time.Duration(i%3)*time.Millisecond), ent)
					if err != nil {
						return err
					}
					results[w] = append(results[w], id)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent Next: %v", err)
	}
	var all []task.TaskID
	for w, ids := range results {
		if !slices.IsSorted(ids) {
			t.Fatalf("worker %d observed non-monotonic IDs", w)
		}
		all = append(all, ids...)
	}
	slices.Sort(all)
	if len(slices.Compact(all)) != workers*perWorker {
		t.Fatal("concurrent IDs must be unique")
	}
}

func TestInfoHash(t *testing.T) {
	v1Hex := "c12fe1c06bba254a9dc9f519b335aa7c1367a88a"
	h, err := task.ParseInfoHash(strings.ToUpper(v1Hex))
	if err != nil || !h.IsValid() || h.Version() != 1 || h.String() != v1Hex || len(h.Bytes()) != 20 {
		t.Fatalf("ParseInfoHash(v1) = (%v, %v)", h, err)
	}
	b32, err := task.ParseInfoHash("YEX6DQDLXISUVHOJ6UM3GNNKPQJWPKEK")
	if err != nil || !b32.Equal(h) {
		t.Fatalf("base32 btih must equal hex form: %v %v", b32, err)
	}
	fromBytes, err := task.InfoHashFromBytes(h.Bytes())
	if err != nil || !fromBytes.Equal(h) {
		t.Fatalf("InfoHashFromBytes round-trip: %v", err)
	}
	v2, err := task.ParseInfoHash(strings.Repeat("ab", 32))
	if err != nil || v2.Version() != 2 || len(v2.Bytes()) != 32 {
		t.Fatalf("ParseInfoHash(v2) = (%v, %v)", v2, err)
	}
	text, err := v2.MarshalText()
	if err != nil || string(text) != strings.Repeat("ab", 32) {
		t.Fatalf("MarshalText = (%s, %v)", text, err)
	}
	var dst task.InfoHash
	if err := dst.UnmarshalText([]byte(v1Hex)); err != nil || !dst.Equal(h) {
		t.Fatalf("UnmarshalText = %v", err)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("0", 40), strings.Repeat("g", 40), strings.Repeat("a", 41), "!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!"} {
		if h, err := task.ParseInfoHash(bad); !errors.Is(err, task.ErrInvalidInfoHash) || h.IsValid() {
			t.Fatalf("ParseInfoHash(%q) = (%v, %v)", bad, h, err)
		}
	}
	if _, err := task.InfoHashFromBytes(make([]byte, 16)); !errors.Is(err, task.ErrInvalidInfoHash) {
		t.Fatalf("InfoHashFromBytes(16) = %v", err)
	}
	if err := dst.UnmarshalText([]byte("bad")); !errors.Is(err, task.ErrInvalidInfoHash) || dst.IsValid() {
		t.Fatalf("UnmarshalText(bad) must reset: %v", err)
	}
	var zero task.InfoHash
	if zero.IsValid() || zero.Version() != 0 || zero.Bytes() != nil || zero.String() != "" || zero.Equal(zero) {
		t.Fatal("zero InfoHash must be fail-closed")
	}
	if _, err := zero.MarshalText(); !errors.Is(err, task.ErrInvalidInfoHash) {
		t.Fatalf("zero MarshalText = %v", err)
	}
	var nilH *task.InfoHash
	if err := nilH.UnmarshalText([]byte(v1Hex)); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil UnmarshalText = %v", err)
	}
}

func validTask(t *testing.T) task.Task {
	t.Helper()
	dir, err := pathalg.ParseLocalDirFor("/srv/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := pathalg.ParseLocalDirFor("/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	rel, err := pathalg.ParseLocalRootedDestFor("ubuntu/ubuntu.iso", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	segs, err := interval.New(interval.Range{Start: 0, End: 1024})
	if err != nil {
		t.Fatal(err)
	}
	return task.Task{
		ID: 42, Protocol: task.ProtocolHTTP, State: task.StateActive,
		FinalizingPhase: task.FinalizingPhaseNone, QueueOrder: 7,
		Name: "ubuntu.iso", URIs: []string{"https://mirror.example/ubuntu.iso"},
		TempDir: algebraic.Some(tmp), TargetDir: dir,
		Options: option.TaskOptions{Header: algebraic.Some([]string{"X-A: 1"})},
		Files:   []task.TaskFile{{Index: 0, RelPath: rel, Length: 4096, CompletedLength: 1024, Selected: true}},
		Progress: task.TaskProgress{
			TotalLength: 4096, CompletedLength: 1024, Segments: segs,
			Bitfield: []byte{0x80}, PieceLength: 1024, NumPieces: 4,
		},
		CreatedAt: epochPlus(time.Second), UpdatedAt: epochPlus(2 * time.Second),
	}
}

func TestTaskValidateAndClone(t *testing.T) {
	base := validTask(t)
	if err := base.Validate(); err != nil {
		t.Fatalf("valid task rejected: %v", err)
	}
	winDir, _ := pathalg.ParseLocalDirFor(`C:\dl`, pathalg.LocalPathFlavorWindows)
	mutations := map[string]func(*task.Task){
		"zero id":           func(x *task.Task) { x.ID = 0 },
		"invalid protocol":  func(x *task.Task) { x.Protocol = task.ProtocolInvalid },
		"invalid state":     func(x *task.Task) { x.State = task.StateInvalid },
		"no uris http":      func(x *task.Task) { x.URIs = nil },
		"bt without source": func(x *task.Task) { x.Protocol, x.URIs = task.ProtocolBitTorrent, nil },
		"bad infohash":      func(x *task.Task) { x.InfoHash = algebraic.Some(algebraic.Zero[task.InfoHash]()) },
		"bad target":        func(x *task.Task) { x.TargetDir = algebraic.Zero[pathalg.LocalDir]() },
		"temp flavor":       func(x *task.Task) { x.TempDir = algebraic.Some(winDir) },
		"invalid option":    func(x *task.Task) { x.Options.Split = algebraic.Some(0) },
		"file index neg":    func(x *task.Task) { x.Files[0].Index = -1 },
		"file index 1":      func(x *task.Task) { x.Files[0].Index = 1 },
		"file bad path":     func(x *task.Task) { x.Files[0].RelPath = algebraic.Zero[pathalg.LocalRootedDest]() },
		"file overflow":     func(x *task.Task) { x.Files[0].CompletedLength = 5000 },
		"file neg length":   func(x *task.Task) { x.Files[0].Length = -2 },
		"progress overflow": func(x *task.Task) { x.Progress.CompletedLength = 5000 },
		"metrics neg speed": func(x *task.Task) { x.Metrics.DownloadSpeed = -1 },
		"metrics neg ul":    func(x *task.Task) { x.Metrics.UploadSpeed = -1 },
		"metrics neg conn":  func(x *task.Task) { x.Metrics.Connections = -1 },
		"metrics neg seed":  func(x *task.Task) { x.Metrics.NumSeeders = -1 },
		"metrics neg ver":   func(x *task.Task) { x.Metrics.VerifiedLength = -1 },
		"metrics neg file":  func(x *task.Task) { x.Metrics.FileCompletedLengths = []int64{-1} },
		"file completed len mismatch": func(x *task.Task) {
			x.Metrics.FileCompletedLengths = []int64{10, 20}
		},
		"file completed without files": func(x *task.Task) {
			x.Files = nil
			x.Metrics.FileCompletedLengths = []int64{10}
		},
		"verified length outside verifying": func(x *task.Task) {
			x.State = task.StateActive
			x.Metrics.VerifiedLength = 128
		},
		"invalid error kind": func(x *task.Task) {
			x.ErrorKind = task.ErrorKind(99)
		},
		"error state with none kind": func(x *task.Task) {
			x.State = task.StateError
			x.ErrorKind = task.ErrorNone
		},
		"active state with error kind": func(x *task.Task) {
			x.State = task.StateActive
			x.ErrorKind = task.ErrorNetwork
		},
		"unredacted error url": func(x *task.Task) {
			x.State = task.StateError
			x.ErrorKind = task.ErrorNotFound
			x.ErrorMessage = "GET https://alice:topsecret@example.com/file.bin failed"
		},
		"unredacted error bearer": func(x *task.Task) {
			x.State = task.StateError
			x.ErrorKind = task.ErrorAuthFailed
			x.ErrorMessage = "Authorization: Bearer supersecrettoken"
		},
		"bitfield len":      func(x *task.Task) { x.Progress.Bitfield = []byte{1, 2} },
		"total length":      func(x *task.Task) { x.Progress.TotalLength = -5 },
		"neg piece":         func(x *task.Task) { x.Progress.PieceLength = -1 },
		"completed at":      func(x *task.Task) { x.CompletedAt = algebraic.Some(epochPlus(time.Hour)) },
		"completed at zero": func(x *task.Task) { x.State = task.StateCompleted; x.CompletedAt = algebraic.Some(time.Time{}) },
		"bad finalizing":    func(x *task.Task) { x.FinalizingPhase = task.FinalizingPhase("halfway") },
		"segments overflow": func(x *task.Task) {
			s, _ := interval.New(interval.Range{Start: 0, End: 1 << 40})
			x.Progress.Segments = s
		},
		"segments on zero total": func(x *task.Task) {
			x.Progress.TotalLength = 0
			x.Progress.CompletedLength = 0
		},
	}
	for name, mutate := range mutations {
		x := base.Clone()
		mutate(&x)
		if err := x.Validate(); !errors.Is(err, task.ErrInvalidTask) {
			t.Fatalf("%s: Validate() = %v, want ErrInvalidTask", name, err)
		}
	}
	assertTaskValidVariantsAndClone(t, base)
}

func assertTaskValidVariantsAndClone(t *testing.T, base task.Task) {
	t.Helper()
	bt := base.Clone()
	bt.Protocol, bt.URIs = task.ProtocolBitTorrent, nil
	h, _ := task.ParseInfoHash(strings.Repeat("ab", 20))
	bt.InfoHash = algebraic.Some(h)
	bt.State, bt.CompletedAt = task.StateSeeding, algebraic.Some(epochPlus(time.Hour))
	if err := bt.Validate(); err != nil {
		t.Fatalf("valid seeding BT task rejected: %v", err)
	}
	ver := bt.Clone()
	ver.State = task.StateVerifying
	ver.Metrics.VerifiedLength = 512
	ver.Metrics.FileCompletedLengths = []int64{1024}
	if err := ver.Validate(); err != nil {
		t.Fatalf("valid verifying task with CompletedAt, VerifiedLength, and FileCompletedLengths rejected: %v", err)
	}
	redactedErrTask := base.Clone()
	redactedErrTask.State = task.StateError
	redactedErrTask.ErrorKind = task.ErrorNotFound
	redactedErrTask.ErrorMessage = redact.Text("GET https://alice:topsecret@example.com/file.bin failed")
	if err := redactedErrTask.Validate(); err != nil {
		t.Fatalf("redacted ErrorMessage rejected: %v", err)
	}
	removedWithHistory := redactedErrTask.Clone()
	removedWithHistory.State = task.StateRemoved
	if err := removedWithHistory.Validate(); err != nil {
		t.Fatalf("StateRemoved retaining historical ErrorKind must validate: %v", err)
	}
	secretErrTask := base.Clone()
	secretErrTask.State = task.StateError
	secretErrTask.ErrorKind = task.ErrorNotFound
	secretErrTask.ErrorMessage = "GET https://alice:leakprobe99@example.com/file.bin failed"
	if err := secretErrTask.Validate(); !errors.Is(err, task.ErrInvalidTask) || strings.Contains(err.Error(), "leakprobe99") {
		t.Fatalf("unredacted ErrorMessage validation = %v, want ErrInvalidTask without leaking secret", err)
	}
	unknown := base.Clone()
	unknown.Progress.TotalLength, unknown.Files[0].Length = task.UnknownLength, task.UnknownLength
	if err := unknown.Validate(); err != nil {
		t.Fatalf("unknown lengths must be allowed: %v", err)
	}

	if err := (task.TaskLiveMetrics{}).Validate(-1, task.StateActive); !errors.Is(err, task.ErrInvalidTask) {
		t.Fatalf("TaskLiveMetrics.Validate(-1) = %v, want ErrInvalidTask", err)
	}
	if !(task.TaskLiveMetrics{}).IsZero() {
		t.Fatal("zero TaskLiveMetrics must report IsZero() == true")
	}

	base.Metrics.DownloadSpeed = 1024
	base.Metrics.FileCompletedLengths = []int64{1024}
	base.Metrics.VerifiedLength = 512
	if base.Metrics.IsZero() {
		t.Fatal("non-zero TaskLiveMetrics must report IsZero() == false")
	}
	clone := base.Clone()
	if clone.QueueOrder != base.QueueOrder || clone.FinalizingPhase != base.FinalizingPhase || clone.Metrics.VerifiedLength != 512 {
		t.Fatal("Task.Clone must preserve QueueOrder, FinalizingPhase, and Metrics.VerifiedLength")
	}
	clone.URIs[0] = "mutated"
	clone.Files[0].Selected = false
	clone.Progress.Bitfield[0] = 0
	clone.Metrics.FileCompletedLengths[0] = 9999
	h2, _ := clone.Options.Header.Get()
	h2[0] = "mutated"
	h1, _ := base.Options.Header.Get()
	if base.URIs[0] == "mutated" || !base.Files[0].Selected || base.Progress.Bitfield[0] != 0x80 ||
		base.Metrics.FileCompletedLengths[0] != 1024 || h1[0] == "mutated" {
		t.Fatal("Task.Clone must deep copy")
	}
	if !bytes.Equal((task.TaskProgress{}).Clone().Bitfield, nil) {
		t.Fatal("nil Bitfield in TaskProgress.Clone must stay nil")
	}
	if (task.TaskLiveMetrics{}).Clone().FileCompletedLengths != nil {
		t.Fatal("nil FileCompletedLengths in TaskLiveMetrics.Clone must stay nil")
	}
	type progressJSONProbe struct {
		task.TaskProgress
		Segments int
	}
	rawProg, err := jsonv2.Marshal(progressJSONProbe{TaskProgress: base.Progress})
	if err != nil {
		t.Fatalf("jsonv2.Marshal(progressJSONProbe): %v", err)
	}
	for _, transient := range []string{"DownloadSpeed", "UploadSpeed", "Connections", "NumSeeders", "FileCompletedLengths", "VerifiedLength"} {
		if strings.Contains(string(rawProg), transient) {
			t.Fatalf("TaskProgress must not contain transient field %s, got: %s", transient, rawProg)
		}
	}
}

func TestTaskCompletedAtAllowedAndDisallowedStates(t *testing.T) {
	base := validTask(t)
	doneAt := algebraic.Some(epochPlus(time.Hour))

	allowed := []task.TaskStateKind{
		task.StateCompleted, task.StateSeeding, task.StatePaused,
		task.StateError, task.StateRemoved, task.StatePending, task.StateVerifying,
	}
	for _, st := range allowed {
		x := base.Clone()
		x.State = st
		if st == task.StateError {
			x.ErrorKind = task.ErrorNetwork
		}
		x.CompletedAt = doneAt
		if err := x.Validate(); err != nil {
			t.Fatalf("CompletedAt must be allowed on state %s: %v", st, err)
		}
	}

	disallowed := []task.TaskStateKind{
		task.StateResolving, task.StateActive, task.StateFinalizing,
	}
	for _, st := range disallowed {
		x := base.Clone()
		x.State = st
		x.CompletedAt = doneAt
		if err := x.Validate(); !errors.Is(err, task.ErrInvalidTask) {
			t.Fatalf("CompletedAt must be rejected on state %s, got %v", st, err)
		}
	}
}

func TestTaskErrorKindStateMatrix(t *testing.T) {
	base := validTask(t)
	for _, st := range task.AllTaskStateKinds() {
		x := base.Clone()
		x.State = st
		x.ErrorKind = task.ErrorTimeout
		err := x.Validate()
		if st == task.StateError || st == task.StateRemoved {
			if err != nil {
				t.Fatalf("ErrorKind on state %s must be allowed: %v", st, err)
			}
			continue
		}
		if !errors.Is(err, task.ErrInvalidTask) {
			t.Fatalf("non-none ErrorKind on state %s = %v, want ErrInvalidTask", st, err)
		}
	}
}

func TestFinalizingPhaseContract(t *testing.T) {
	all := task.AllFinalizingPhases()
	if len(all) != 3 {
		t.Fatalf("AllFinalizingPhases len = %d, want 3", len(all))
	}
	want := []struct {
		p   task.FinalizingPhase
		raw string
	}{
		{task.FinalizingPhaseNone, ""},
		{task.FinalizingPhaseCopying, "copying"},
		{task.FinalizingPhaseCommitted, "committed"},
	}
	for _, tc := range want {
		if !tc.p.IsValid() || tc.p.String() != tc.raw {
			t.Fatalf("phase %q invalid or string mismatch", tc.raw)
		}
		parsed, err := task.ParseFinalizingPhase(tc.raw)
		if err != nil || parsed != tc.p {
			t.Fatalf("ParseFinalizingPhase(%q) = (%q, %v)", tc.raw, parsed, err)
		}
		raw, err := jsonv2.Marshal(tc.p)
		if err != nil || string(raw) != `"`+tc.raw+`"` {
			t.Fatalf("jsonv2.Marshal(%q) = (%s, %v)", tc.raw, raw, err)
		}
		var decoded task.FinalizingPhase
		if err := jsonv2.Unmarshal(raw, &decoded); err != nil || decoded != tc.p {
			t.Fatalf("jsonv2.Unmarshal(%s) = (%q, %v)", raw, decoded, err)
		}
	}

	for _, bad := range []string{"invalid", "Copying", "COPYING", " copying", "done"} {
		if p, err := task.ParseFinalizingPhase(bad); !errors.Is(err, task.ErrInvalidFinalizingPhase) || p != task.FinalizingPhaseNone {
			t.Fatalf("ParseFinalizingPhase(%q) = (%q, %v), want ErrInvalidFinalizingPhase", bad, p, err)
		}
		if _, err := task.FinalizingPhase(bad).MarshalText(); !errors.Is(err, task.ErrInvalidFinalizingPhase) {
			t.Fatalf("MarshalText(%q) = %v, want ErrInvalidFinalizingPhase", bad, err)
		}
	}

	dst := task.FinalizingPhaseCopying
	if err := dst.UnmarshalText([]byte("bogus")); !errors.Is(err, task.ErrInvalidFinalizingPhase) || dst != task.FinalizingPhaseNone {
		t.Fatalf("UnmarshalText(bogus) must reset: dst=%q err=%v", dst, err)
	}
	var nilPhase *task.FinalizingPhase
	if err := nilPhase.UnmarshalText([]byte("copying")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil UnmarshalText = %v, want ErrNilReceiver", err)
	}

	x := validTask(t)
	x.State = task.StateFinalizing
	x.FinalizingPhase = task.FinalizingPhaseCopying
	x.QueueOrder = -5
	if err := x.Validate(); err != nil {
		t.Fatalf("finalizing task with copying phase and negative queue order must validate: %v", err)
	}
	exactSegs, _ := interval.New(interval.Range{Start: 0, End: 4096})
	x.Progress.Segments = exactSegs
	if err := x.Validate(); err != nil {
		t.Fatalf("segments ending exactly at TotalLength must validate: %v", err)
	}
}

func TestTaskTaxonomyValidateAndClone(t *testing.T) {
	base := validTask(t)
	cat, err := task.ParseCategoryName("movies/4k")
	if err != nil {
		t.Fatal(err)
	}
	tag1, err := task.ParseTagName("4k")
	if err != nil {
		t.Fatal(err)
	}
	tag2, err := task.ParseTagName("pt")
	if err != nil {
		t.Fatal(err)
	}

	base.Category = algebraic.Some(cat)
	base.Tags = []task.TagName{tag1, tag2}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid task with category and tags rejected: %v", err)
	}

	cloned := base.Clone()
	if gotCat, ok := cloned.Category.Get(); !ok || !gotCat.Equal(cat) {
		t.Fatalf("Task.Clone did not preserve Category: %v", cloned.Category)
	}
	cloned.Tags[0] = tag2
	if !base.Tags[0].Equal(tag1) {
		t.Fatal("Task.Clone must deep-copy Tags")
	}

	noTags := validTask(t)
	if noTags.Clone().Tags != nil {
		t.Fatal("Task.Clone must preserve nil Tags")
	}

	badCat := base.Clone()
	badCat.Category = algebraic.Some(algebraic.Zero[task.CategoryName]())
	if err := badCat.Validate(); !errors.Is(err, task.ErrInvalidTask) || !errors.Is(err, task.ErrInvalidCategoryName) {
		t.Fatalf("invalid Category Validate() = %v, want ErrInvalidTask + ErrInvalidCategoryName", err)
	}

	badTag := base.Clone()
	badTag.Tags = []task.TagName{tag1, algebraic.Zero[task.TagName]()}
	if err := badTag.Validate(); !errors.Is(err, task.ErrInvalidTask) || !errors.Is(err, task.ErrInvalidTagName) {
		t.Fatalf("invalid Tag Validate() = %v, want ErrInvalidTask + ErrInvalidTagName", err)
	}

	dupTag := base.Clone()
	dupTag.Tags = []task.TagName{tag1, tag2, tag1}
	if err := dupTag.Validate(); !errors.Is(err, task.ErrInvalidTask) || !errors.Is(err, task.ErrInvalidTagName) {
		t.Fatalf("duplicate Tag Validate() = %v, want ErrInvalidTask + ErrInvalidTagName", err)
	}

	maxTags := make([]task.TagName, 0, task.MaxTagsPerTask)
	for i := range task.MaxTagsPerTask {
		tg, err := task.ParseTagName(fmt.Sprintf("t-%02d", i))
		if err != nil {
			t.Fatal(err)
		}
		maxTags = append(maxTags, tg)
	}
	atLimit := base.Clone()
	atLimit.Tags = maxTags
	if err := atLimit.Validate(); err != nil {
		t.Fatalf("Task with %d unique tags rejected: %v", task.MaxTagsPerTask, err)
	}
	overLimit := base.Clone()
	extra, _ := task.ParseTagName("t-extra")
	overLimit.Tags = append(slices.Clone(maxTags), extra)
	if err := overLimit.Validate(); !errors.Is(err, task.ErrInvalidTask) || !errors.Is(err, task.ErrTooManyTags) {
		t.Fatalf("over-limit Tags Validate() = %v, want ErrInvalidTask + ErrTooManyTags", err)
	}
}
