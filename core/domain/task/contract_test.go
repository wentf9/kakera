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

func TestTaskIDContract(t *testing.T) {
	if task.TaskIDHexLen != 16 {
		t.Fatalf("TaskIDHexLen = %d, want 16", task.TaskIDHexLen)
	}
	assertTaskIDZeroAndInvalid(t)
	assertTaskIDValidAndMonotonic(t)
	assertTaskIDParseAndUnmarshal(t)
}

func assertTaskIDZeroAndInvalid(t *testing.T) {
	t.Helper()
	for _, bad := range []task.TaskID{0, -1, task.TaskID(math.MinInt64)} {
		if bad.IsValid() || bad.String() != "" || bad.Int64() != int64(bad) {
			t.Fatalf("invalid TaskID(%d) contract mismatch: valid=%v str=%q", bad, bad.IsValid(), bad.String())
		}
		if _, err := bad.MarshalText(); !errors.Is(err, task.ErrInvalidTaskID) {
			t.Fatalf("TaskID(%d).MarshalText = %v, want ErrInvalidTaskID", bad, err)
		}
		if _, err := jsonv2.Marshal(bad); !errors.Is(err, task.ErrInvalidTaskID) {
			t.Fatalf("jsonv2.Marshal(TaskID(%d)) = %v, want ErrInvalidTaskID", bad, err)
		}
		if got, err := task.TaskIDFromInt64(int64(bad)); !errors.Is(err, task.ErrInvalidTaskID) || got.IsValid() {
			t.Fatalf("TaskIDFromInt64(%d) = (%d, %v), want ErrInvalidTaskID", bad, got, err)
		}
	}
}

func assertTaskIDValidAndMonotonic(t *testing.T) {
	t.Helper()
	cases := []struct {
		v    int64
		want string
	}{
		{1, "0000000000000001"},
		{42, "000000000000002a"},
		{0xabcdef, "0000000000abcdef"},
		{0x2089b05ecca3d829, "2089b05ecca3d829"},
		{math.MaxInt64, "7fffffffffffffff"},
	}
	var prev task.TaskID
	for _, tc := range cases {
		id, err := task.TaskIDFromInt64(tc.v)
		if err != nil || !id.IsValid() || id.Int64() != tc.v || id.String() != tc.want {
			t.Fatalf("TaskIDFromInt64(%d) = (%v, %v), want %s", tc.v, id, err, tc.want)
		}
		if prev.IsValid() && (prev >= id || prev.String() >= id.String()) {
			t.Fatalf("lexicographic monotonicity failed: %s vs %s", prev, id)
		}
		appended, err := id.AppendText([]byte("id:"))
		if err != nil || string(appended) != "id:"+tc.want {
			t.Fatalf("AppendText(%d) = (%q, %v)", tc.v, appended, err)
		}
		raw, err := jsonv2.Marshal(id)
		if err != nil || string(raw) != `"`+tc.want+`"` {
			t.Fatalf("jsonv2.Marshal(%d) = (%s, %v), want JSON string", tc.v, raw, err)
		}
		var decoded task.TaskID
		if err := jsonv2.Unmarshal(raw, &decoded); err != nil || decoded != id {
			t.Fatalf("jsonv2.Unmarshal(%s) = (%v, %v)", raw, decoded, err)
		}
		prev = id
	}
}

func assertTaskIDParseAndUnmarshal(t *testing.T) {
	t.Helper()
	id, err := task.ParseTaskID("2089b05ecca3d829")
	if err != nil || !id.IsValid() || id.String() != "2089b05ecca3d829" {
		t.Fatalf("ParseTaskID valid = (%v, %v)", id, err)
	}
	for _, bad := range []string{
		"", "2089b05ecca3d82", "2089b05ecca3d8290", "2089B05ECCA3D829", "2089b05ecca3d82g",
		"0000000000000000", "8000000000000000", "ffffffffffffffff",
		" 089b05ecca3d829", "2089b05ecca3d82\x00", "-089b05ecca3d829",
	} {
		if got, err := task.ParseTaskID(bad); !errors.Is(err, task.ErrInvalidTaskID) || got.IsValid() {
			t.Fatalf("ParseTaskID(%q) = (%v, %v), want ErrInvalidTaskID", bad, got, err)
		}
	}
	dst := id
	if err := dst.UnmarshalText([]byte("XYZ")); !errors.Is(err, task.ErrInvalidTaskID) || dst != 0 {
		t.Fatalf("UnmarshalText(XYZ) must reset TaskID to 0: dst=%d err=%v", dst, err)
	}
	var nilID *task.TaskID
	if err := nilID.UnmarshalText([]byte("2089b05ecca3d829")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil TaskID UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func FuzzParseTaskID(f *testing.F) {
	for _, seed := range []string{
		"2089b05ecca3d829", "0000000000000001", "7fffffffffffffff",
		"0000000000000000", "8000000000000000", "ffffffffffffffff",
		"", "2089B05ECCA3D829", "000000000000000",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		id, err := task.ParseTaskID(raw)
		if err != nil {
			if !errors.Is(err, task.ErrInvalidTaskID) || id.IsValid() {
				t.Fatalf("ParseTaskID(%q) error contract violated: id=%d err=%v", raw, id, err)
			}
			return
		}
		if !id.IsValid() || id.String() != raw || len(raw) != task.TaskIDHexLen ||
			raw[0] < '0' || raw[0] > '7' ||
			strings.Trim(raw, "0123456789abcdef") != "" || strings.Trim(raw, "0") == "" {
			t.Fatalf("ParseTaskID(%q) accepted invalid input: %d", raw, id)
		}
		fromInt, err := task.TaskIDFromInt64(id.Int64())
		if err != nil || fromInt != id {
			t.Fatalf("TaskIDFromInt64(%d) = (%d, %v)", id.Int64(), fromInt, err)
		}
		text, err := id.MarshalText()
		if err != nil || string(text) != raw {
			t.Fatalf("TaskID MarshalText round-trip mismatch: %q vs %q (%v)", text, raw, err)
		}
	})
}

func TestErrorKindContract(t *testing.T) {
	var zero task.ErrorKind
	if zero != task.ErrorNone || !zero.IsValid() || zero.IsError() || zero.String() != "" {
		t.Fatalf("zero ErrorKind must be valid ErrorNone: %v", zero)
	}
	if text, err := zero.MarshalText(); err != nil || string(text) != "" {
		t.Fatalf("ErrorNone.MarshalText = (%q, %v), want empty", text, err)
	}
	if raw, err := jsonv2.Marshal(zero); err != nil || string(raw) != `""` {
		t.Fatalf("jsonv2.Marshal(ErrorNone) = (%s, %v)", raw, err)
	}
	if parsed, err := task.ParseErrorKind(""); err != nil || parsed != task.ErrorNone {
		t.Fatalf("ParseErrorKind(\"\") = (%v, %v)", parsed, err)
	}

	outOfRange := task.ErrorKind(200)
	if outOfRange.IsValid() || outOfRange.IsError() || outOfRange.String() != "invalid" {
		t.Fatalf("out-of-range ErrorKind contract violated: %v", outOfRange)
	}
	if _, err := outOfRange.MarshalText(); !errors.Is(err, task.ErrInvalidErrorKind) {
		t.Fatalf("out-of-range MarshalText = %v, want ErrInvalidErrorKind", err)
	}
	if _, err := jsonv2.Marshal(outOfRange); !errors.Is(err, task.ErrInvalidErrorKind) {
		t.Fatalf("jsonv2.Marshal(outOfRange) = %v, want ErrInvalidErrorKind", err)
	}

	want := map[task.ErrorKind]string{
		task.ErrorUnknown:           "unknown",
		task.ErrorTimeout:           "timeout",
		task.ErrorNotFound:          "not_found",
		task.ErrorNetwork:           "network",
		task.ErrorSourceChanged:     "source_changed",
		task.ErrorInsufficientSpace: "insufficient_space",
		task.ErrorFileConflict:      "file_conflict",
		task.ErrorDiskIO:            "disk_io",
		task.ErrorRemoteFatal:       "remote_fatal",
		task.ErrorAuthFailed:        "auth_failed",
		task.ErrorProtocol:          "protocol",
		task.ErrorInvalidInput:      "invalid_input",
		task.ErrorChecksumMismatch:  "checksum_mismatch",
		task.ErrorCanceled:          "canceled",
	}
	all := task.AllErrorKinds()
	if len(all) != len(want) || len(all) != 14 {
		t.Fatalf("AllErrorKinds() len = %d, want 14", len(all))
	}
	for _, k := range all {
		assertErrorKindRoundTrip(t, k, want[k])
	}
	all[0] = task.ErrorNone
	if task.AllErrorKinds()[0] != task.ErrorUnknown {
		t.Fatal("AllErrorKinds must return a defensive copy")
	}

	for _, bad := range []string{"invalid", "none", "UNKNOWN", " timeout", "timeout ", "error_timeout", "not-found"} {
		if k, err := task.ParseErrorKind(bad); !errors.Is(err, task.ErrInvalidErrorKind) || k != task.ErrorNone {
			t.Fatalf("ParseErrorKind(%q) = (%v, %v), want ErrInvalidErrorKind", bad, k, err)
		}
	}
	dst := task.ErrorTimeout
	if err := dst.UnmarshalText([]byte("bogus")); !errors.Is(err, task.ErrInvalidErrorKind) || dst != task.ErrorNone {
		t.Fatalf("UnmarshalText(bogus) must reset to ErrorNone: dst=%v err=%v", dst, err)
	}
	var nilKind *task.ErrorKind
	if err := nilKind.UnmarshalText([]byte("timeout")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil ErrorKind UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func assertErrorKindRoundTrip(t *testing.T, k task.ErrorKind, wantName string) {
	t.Helper()
	if !k.IsValid() || !k.IsError() || k.String() != wantName {
		t.Fatalf("ErrorKind(%d) mismatch: valid=%v isErr=%v str=%q want=%q", uint8(k), k.IsValid(), k.IsError(), k.String(), wantName)
	}
	parsed, err := task.ParseErrorKind(wantName)
	if err != nil || parsed != k {
		t.Fatalf("ParseErrorKind(%q) = (%v, %v)", wantName, parsed, err)
	}
	appended, err := k.AppendText([]byte("err:"))
	if err != nil || string(appended) != "err:"+wantName {
		t.Fatalf("AppendText(%v) = (%q, %v)", k, appended, err)
	}
	raw, err := jsonv2.Marshal(k)
	if err != nil || string(raw) != `"`+wantName+`"` {
		t.Fatalf("jsonv2.Marshal(%v) = (%s, %v)", k, raw, err)
	}
	var decoded task.ErrorKind
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil || decoded != k {
		t.Fatalf("jsonv2.Unmarshal(%s) = (%v, %v)", raw, decoded, err)
	}
}
