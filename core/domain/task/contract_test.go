package task_test

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/task"
)

func TestTaskStateKindContract(t *testing.T) {
	var zero task.TaskStateKind
	if zero != task.StateInvalid || zero.IsValid() || zero.IsTerminal() || zero.String() != "invalid" {
		t.Fatalf("zero TaskStateKind must be fail-closed StateInvalid: %v", zero)
	}
	if _, err := zero.MarshalText(); !errors.Is(err, task.ErrInvalidTaskState) {
		t.Fatalf("StateInvalid.MarshalText() = %v, want ErrInvalidTaskState", err)
	}
	if _, err := task.TaskStateKind(200).MarshalText(); !errors.Is(err, task.ErrInvalidTaskState) {
		t.Fatalf("unknown state MarshalText() = %v, want ErrInvalidTaskState", err)
	}
	want := map[task.TaskStateKind]struct {
		name     string
		terminal bool
	}{
		task.StatePending:    {"pending", false},
		task.StateResolving:  {"resolving", false},
		task.StateActive:     {"active", false},
		task.StateVerifying:  {"verifying", false},
		task.StateFinalizing: {"finalizing", false},
		task.StateSeeding:    {"seeding", false},
		task.StatePaused:     {"paused", false},
		task.StateCompleted:  {"completed", true},
		task.StateError:      {"error", true},
		task.StateRemoved:    {"removed", true},
	}
	all := task.AllTaskStateKinds()
	if len(all) != len(want) || len(all) != 10 {
		t.Fatalf("AllTaskStateKinds() len = %d, want 10", len(all))
	}
	for _, k := range all {
		w, ok := want[k]
		if !ok {
			t.Fatalf("unexpected state %d", uint8(k))
		}
		assertStateKindRoundTrip(t, k, w.name, w.terminal)
	}
	for _, bad := range []string{"", "invalid", "Pending", "PENDING", " pending", "waiting", "complete"} {
		if k, err := task.ParseTaskStateKind(bad); !errors.Is(err, task.ErrInvalidTaskState) || k != task.StateInvalid {
			t.Fatalf("ParseTaskStateKind(%q) = (%v, %v), want ErrInvalidTaskState", bad, k, err)
		}
	}
	dst := task.StateActive
	if err := dst.UnmarshalText([]byte("bogus")); !errors.Is(err, task.ErrInvalidTaskState) || dst != task.StateInvalid {
		t.Fatalf("UnmarshalText(bogus) must reset to StateInvalid: dst=%v err=%v", dst, err)
	}
	var nilKind *task.TaskStateKind
	if err := nilKind.UnmarshalText([]byte("pending")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func assertStateKindRoundTrip(t *testing.T, k task.TaskStateKind, name string, terminal bool) {
	t.Helper()
	if !k.IsValid() || k.String() != name || k.IsTerminal() != terminal {
		t.Fatalf("state %d mismatch: name=%q terminal=%v valid=%v", uint8(k), k.String(), k.IsTerminal(), k.IsValid())
	}
	parsed, err := task.ParseTaskStateKind(name)
	if err != nil || parsed != k {
		t.Fatalf("ParseTaskStateKind(%q) = (%v, %v)", name, parsed, err)
	}
	raw, err := jsonv2.Marshal(k)
	if err != nil || string(raw) != `"`+name+`"` {
		t.Fatalf("jsonv2.Marshal(%v) = (%s, %v)", k, raw, err)
	}
	var decoded task.TaskStateKind
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil || decoded != k {
		t.Fatalf("jsonv2.Unmarshal(%s) = (%v, %v)", raw, decoded, err)
	}
}

func TestProtocolContract(t *testing.T) {
	var zero task.Protocol
	if zero != task.ProtocolInvalid || zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero Protocol must be fail-closed ProtocolInvalid: %v", zero)
	}
	if _, err := zero.MarshalText(); !errors.Is(err, task.ErrInvalidProtocol) {
		t.Fatalf("ProtocolInvalid.MarshalText() = %v, want ErrInvalidProtocol", err)
	}
	want := map[task.Protocol]string{
		task.ProtocolHTTP:       "http",
		task.ProtocolBitTorrent: "bt",
		task.ProtocolHLS:        "hls",
		task.ProtocolFTP:        "ftp",
		task.ProtocolSFTP:       "sftp",
		task.ProtocolWebDAV:     "webdav",
		task.ProtocolS3:         "s3",
		task.ProtocolDASH:       "dash",
	}
	all := task.AllProtocols()
	if len(all) != len(want) || len(all) != 8 {
		t.Fatalf("AllProtocols() len = %d, want 8", len(all))
	}
	for _, p := range all {
		if !p.IsValid() || p.String() != want[p] {
			t.Fatalf("protocol %d mismatch: %q", uint8(p), p.String())
		}
		parsed, err := task.ParseProtocol(want[p])
		if err != nil || parsed != p {
			t.Fatalf("ParseProtocol(%q) = (%v, %v)", want[p], parsed, err)
		}
		raw, err := p.MarshalText()
		if err != nil || string(raw) != want[p] {
			t.Fatalf("MarshalText(%v) = (%s, %v)", p, raw, err)
		}
	}
	for _, bad := range []string{"", "invalid", "HTTP", "https", "bittorrent", "gopher"} {
		if p, err := task.ParseProtocol(bad); !errors.Is(err, task.ErrInvalidProtocol) || p != task.ProtocolInvalid {
			t.Fatalf("ParseProtocol(%q) = (%v, %v), want ErrInvalidProtocol", bad, p, err)
		}
	}
	dst := task.ProtocolHTTP
	if err := dst.UnmarshalText([]byte("gopher")); !errors.Is(err, task.ErrInvalidProtocol) || dst != task.ProtocolInvalid {
		t.Fatalf("UnmarshalText(gopher) must reset: dst=%v err=%v", dst, err)
	}
	var nilProto *task.Protocol
	if err := nilProto.UnmarshalText([]byte("http")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func TestTaskIDAndGIDContract(t *testing.T) {
	if task.TaskID(0).IsValid() || task.TaskID(-1).IsValid() || !task.TaskID(1).IsValid() || task.TaskID(42).String() != "42" {
		t.Fatal("TaskID validity/String contract violated")
	}
	assertGIDParse(t)
	assertGIDFromTaskID(t)
}

func assertGIDParse(t *testing.T) {
	t.Helper()
	var zero task.GID
	if zero.IsValid() || zero.String() != "" || zero.Equal(zero) {
		t.Fatal("zero GID must be fail-closed")
	}
	if _, err := zero.MarshalText(); !errors.Is(err, task.ErrInvalidGID) {
		t.Fatalf("zero GID MarshalText = %v, want ErrInvalidGID", err)
	}
	if _, err := jsonv2.Marshal(zero); !errors.Is(err, task.ErrInvalidGID) {
		t.Fatalf("jsonv2.Marshal(zero GID) = %v, want ErrInvalidGID", err)
	}

	g, err := task.ParseGID("2089b05ecca3d829")
	if err != nil || !g.IsValid() || g.String() != "2089b05ecca3d829" || !g.Equal(g) {
		t.Fatalf("ParseGID valid = (%v, %v)", g, err)
	}
	raw, err := jsonv2.Marshal(g)
	if err != nil || string(raw) != `"2089b05ecca3d829"` {
		t.Fatalf("jsonv2.Marshal(GID) = (%s, %v)", raw, err)
	}
	var decoded task.GID
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil || !decoded.Equal(g) {
		t.Fatalf("jsonv2.Unmarshal(GID) = (%v, %v)", decoded, err)
	}

	for _, bad := range []string{
		"", "2089b05ecca3d82", "2089b05ecca3d8290", "2089B05ECCA3D829", "2089b05ecca3d82g",
		"0000000000000000", " 089b05ecca3d829", "2089b05ecca3d82\x00", "-089b05ecca3d829",
	} {
		if g, err := task.ParseGID(bad); !errors.Is(err, task.ErrInvalidGID) || g.IsValid() {
			t.Fatalf("ParseGID(%q) = (%v, %v), want ErrInvalidGID", bad, g, err)
		}
	}
	dst := g
	if err := dst.UnmarshalText([]byte("XYZ")); !errors.Is(err, task.ErrInvalidGID) || dst.IsValid() {
		t.Fatalf("UnmarshalText(XYZ) must reset GID: dst=%v err=%v", dst, err)
	}
	var nilGID *task.GID
	if err := nilGID.UnmarshalText([]byte("2089b05ecca3d829")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil GID UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func assertGIDFromTaskID(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		id   task.TaskID
		want string
	}{
		{1, "0000000000000001"},
		{0xabcdef, "0000000000abcdef"},
		{task.TaskID(math.MaxInt64), "7fffffffffffffff"},
	} {
		g, err := task.GIDFromTaskID(tc.id)
		if err != nil || g.String() != tc.want {
			t.Fatalf("GIDFromTaskID(%d) = (%v, %v), want %s", tc.id, g, err, tc.want)
		}
		if round, err := task.ParseGID(g.String()); err != nil || !round.Equal(g) {
			t.Fatalf("GIDFromTaskID(%d) not ParseGID round-trippable: %v", tc.id, err)
		}
	}
	for _, bad := range []task.TaskID{0, -1, task.TaskID(math.MinInt64)} {
		if g, err := task.GIDFromTaskID(bad); !errors.Is(err, task.ErrInvalidTaskID) || g.IsValid() {
			t.Fatalf("GIDFromTaskID(%d) = (%v, %v), want ErrInvalidTaskID", bad, g, err)
		}
	}
}

func FuzzParseGID(f *testing.F) {
	for _, seed := range []string{"2089b05ecca3d829", "0000000000000000", "", "2089B05ECCA3D829", "ffffffffffffffff", "0000000000000001"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		g, err := task.ParseGID(raw)
		if err != nil {
			if !errors.Is(err, task.ErrInvalidGID) || g.IsValid() {
				t.Fatalf("ParseGID(%q) error contract violated: g=%v err=%v", raw, g, err)
			}
			return
		}
		if !g.IsValid() || g.String() != raw || len(raw) != 16 || strings.Trim(raw, "0123456789abcdef") != "" || strings.Trim(raw, "0") == "" {
			t.Fatalf("ParseGID(%q) accepted invalid input: %v", raw, g)
		}
		text, err := g.MarshalText()
		if err != nil || string(text) != raw {
			t.Fatalf("GID MarshalText round-trip mismatch: %q vs %q (%v)", text, raw, err)
		}
	})
}
