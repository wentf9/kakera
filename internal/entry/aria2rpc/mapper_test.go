package aria2rpc

import (
	"context"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
	"go.uber.org/goleak"
)

func TestMapEngineError_All20SentinelsCompatAndPrecedence(t *testing.T) {
	sentinels := []struct {
		name     string
		err      error
		wantCode int
	}{
		{"ErrEngineClosed", engine.ErrEngineClosed, CodeAria2EngineClosed},
		{"ErrNotFound", engine.ErrNotFound, CodeAria2NotFound},
		{"ErrDuplicateTask", engine.ErrDuplicateTask, CodeAria2DuplicateTask},
		{"ErrCategoryExists", engine.ErrCategoryExists, CodeAria2IllegalState},
		{"ErrInvalidURI", engine.ErrInvalidURI, CodeAria2InvalidURI},
		{"ErrInvalidPath", engine.ErrInvalidPath, CodeAria2InvalidPath},
		{"ErrInvalidOption", engine.ErrInvalidOption, CodeAria2InvalidOption},
		{"ErrInvalidTaskID", engine.ErrInvalidTaskID, CodeAria2InvalidOption},
		{"ErrInvalidChecksum", engine.ErrInvalidChecksum, CodeAria2InvalidOption},
		{"ErrInvalidConfig", engine.ErrInvalidConfig, CodeAria2InvalidOption},
		{"ErrIllegalState", engine.ErrIllegalState, CodeAria2IllegalState},
		{"ErrNotInterruptible", engine.ErrNotInterruptible, CodeAria2NotInterruptible},
		{"ErrInsufficientSpace", engine.ErrInsufficientSpace, CodeAria2InsufficientSpace},
		{"ErrPermissionDenied", engine.ErrPermissionDenied, CodeAria2FileIO},
		{"ErrChecksumMismatch", engine.ErrChecksumMismatch, CodeAria2ChecksumMismatch},
		{"ErrFileConflict", engine.ErrFileConflict, CodeAria2FileConflict},
		{"ErrSourceChanged", engine.ErrSourceChanged, CodeAria2SourceChanged},
		{"ErrLinkExpired", engine.ErrLinkExpired, CodeAria2LinkExpired},
		{"ErrRemoteFatal", engine.ErrRemoteFatal, CodeAria2RemoteFatal},
		{"ErrRemoteTransient", engine.ErrRemoteTransient, CodeAria2NetworkProblem},
		{"ErrUnsupportedProtocol", engine.ErrUnsupportedProtocol, CodeAria2InvalidURI},
	}
	if len(sentinels) != 21 {
		t.Fatalf("expected 21 engine sentinels, got %d", len(sentinels))
	}

	fallbackCode, fallbackMsg := MapEngineError(errTestUnmapped())
	if fallbackCode != CodeAria2Unknown || !strings.Contains(fallbackMsg, "unknown error") {
		t.Fatalf("unexpected fallback mapping: (%d, %q)", fallbackCode, fallbackMsg)
	}

	for _, tc := range sentinels {
		code, msg := MapEngineError(tc.err)
		if code != tc.wantCode {
			t.Errorf("%s: code = %d, want %d (msg=%q)", tc.name, code, tc.wantCode, msg)
		}
		if code == fallbackCode {
			t.Errorf("%s: mapped to fallback code %d", tc.name, code)
		}
		if msg == "" || strings.Contains(strings.ToLower(msg), "unknown error") {
			t.Errorf("%s: unexpected message %q", tc.name, msg)
		}
	}

	assertCompatAndPrecedenceErrorMappings(t)
}

func assertCompatAndPrecedenceErrorMappings(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{"ErrConfigBridgeClosed", compat.ErrConfigBridgeClosed, CodeAria2EngineClosed},
		{"ErrConfigForbidden", compat.ErrConfigForbidden, CodeAria2Unauthorized},
		{"ErrConfigLocked", compat.ErrConfigLocked, CodeAria2IllegalState},
		{"ErrConfigReadOnly", compat.ErrConfigReadOnly, CodeAria2InvalidOption},
		{"ErrConfigInvalid", compat.ErrConfigInvalid, CodeAria2InvalidOption},
		{"ErrConfigInvalidPath", compat.ErrConfigInvalidPath, CodeAria2InvalidPath},
	} {
		code, msg := MapEngineError(tc.err)
		if code != tc.wantCode || msg == "" {
			t.Errorf("%s: got (%d, %q), want code %d", tc.name, code, msg, tc.wantCode)
		}
	}

	wrappedCancel := fmt.Errorf("%w: %w", engine.ErrEngineClosed, context.Canceled)
	if code, msg := MapEngineError(wrappedCancel); code != CodeAria2EngineClosed || !strings.Contains(msg, "engine closed") {
		t.Fatalf("ErrEngineClosed wrapping context.Canceled = (%d, %q), want (%d, engine closed)", code, msg, CodeAria2EngineClosed)
	}
	wrappedDeadline := fmt.Errorf("%w: %w", engine.ErrEngineClosed, context.DeadlineExceeded)
	if code, _ := MapEngineError(wrappedDeadline); code != CodeAria2EngineClosed {
		t.Fatalf("ErrEngineClosed wrapping DeadlineExceeded code = %d, want %d", code, CodeAria2EngineClosed)
	}
	if code, _ := MapEngineError(context.DeadlineExceeded); code != CodeAria2Timeout {
		t.Fatalf("context.DeadlineExceeded code = %d, want %d", code, CodeAria2Timeout)
	}
	if code, msg := MapEngineError(nil); code != 0 || msg != "" {
		t.Fatalf("MapEngineError(nil) = (%d, %q), want (0, \"\")", code, msg)
	}

	unauthErr := fmt.Errorf("%w: token:super-secret-value", ErrUnauthorized)
	if code, msg := MapEngineError(unauthErr); code != CodeAria2Unauthorized || msg != "Unauthorized" {
		t.Fatalf("ErrUnauthorized = (%d, %q), want (1, \"Unauthorized\")", code, msg)
	}

	secretErr := fmt.Errorf("%w: http://alice:hunter2@example.com/file?passkey=ptsecret123 token:myrpcsecret", engine.ErrInvalidURI)
	_, redactedMsg := MapEngineError(secretErr)
	for _, leaked := range []string{"hunter2", "ptsecret123", "myrpcsecret"} {
		if strings.Contains(redactedMsg, leaked) {
			t.Fatalf("MapEngineError leaked secret %q in %q", leaked, redactedMsg)
		}
	}
}

func TestAria2CodeForErrorKind_ExhaustiveAll15Variants(t *testing.T) {
	want := map[task.ErrorKind]int{
		task.ErrorNone:              0,
		task.ErrorUnknown:           CodeAria2Unknown,
		task.ErrorTimeout:           CodeAria2Timeout,
		task.ErrorNotFound:          CodeAria2NotFound,
		task.ErrorNetwork:           CodeAria2NetworkProblem,
		task.ErrorSourceChanged:     CodeAria2SourceChanged,
		task.ErrorInsufficientSpace: CodeAria2InsufficientSpace,
		task.ErrorFileConflict:      CodeAria2FileConflict,
		task.ErrorDiskIO:            CodeAria2InvalidPath,
		task.ErrorRemoteFatal:       CodeAria2RemoteFatal,
		task.ErrorAuthFailed:        CodeAria2LinkExpired,
		task.ErrorProtocol:          CodeAria2InvalidURI,
		task.ErrorInvalidInput:      CodeAria2InvalidOption,
		task.ErrorChecksumMismatch:  CodeAria2ChecksumMismatch,
		task.ErrorCanceled:          CodeAria2Unknown,
	}

	allErrKinds := task.AllErrorKinds()
	if len(allErrKinds) != 14 {
		t.Fatalf("task.AllErrorKinds() len = %d, want 14", len(allErrKinds))
	}
	if got := aria2CodeForErrorKind(task.ErrorNone); got != want[task.ErrorNone] {
		t.Fatalf("aria2CodeForErrorKind(ErrorNone) = %d, want 0", got)
	}
	for _, k := range allErrKinds {
		wantCode, ok := want[k]
		if !ok {
			t.Fatalf("untested ErrorKind variant %v (%d)", k, uint8(k))
		}
		if got := aria2CodeForErrorKind(k); got != wantCode {
			t.Errorf("aria2CodeForErrorKind(%v) = %d, want %d", k, got, wantCode)
		}
	}
	if got := aria2CodeForErrorKind(task.ErrorKind(255)); got != CodeAria2Unknown {
		t.Fatalf("aria2CodeForErrorKind(invalid) = %d, want %d", got, CodeAria2Unknown)
	}
}

func TestOptionMapper_TaskOptionsAndEffectiveRoundTrip(t *testing.T) {
	rawFull := map[string]any{
		optDir:                    "/downloads",
		optOut:                    "archive.tar.gz",
		optTempDir:                "/tmp/kakera",
		optMaxConnectionPerServer: "32",
		optSplit:                  "24",
		optMinSplitSize:           "4M",
		optMaxDownloadLimit:       "512K",
		optMaxUploadLimit:         "256K",
		optHeader:                 "X-Test: alpha\nAuthorization: Bearer secret-hdr",
		optAllProxy:               "http://alice:proxypass@proxy.local:8080",
		optUserAgent:              "Kakera-test/1.0",
		optReferer:                "https://u:refpw@example.com/page",
		optChecksum:               "sha-256=" + strings.Repeat("ab", 32),
		optSelectFile:             "1-3,7",
		optSeedRatio:              "1.5",
		optSeedTime:               "90",
		optMaxTries:               "0",
		optRetryWait:              "0",
		optTimeout:                "45",
		optConnectTimeout:         "15",
		optLowestSpeedLimit:       "0",
		optAutoFileRenaming:       "false",
		optAllowOverwrite:         "true",
		optContinue:               "false",
		optCheckCertificate:       "false",
		optBTSequential:           "true",
	}

	opts, err := MapAria2ToTaskOptions(rawFull)
	if err != nil {
		t.Fatalf("MapAria2ToTaskOptions(full): %v", err)
	}
	sel, hasSel := opts.SelectFile.Get()
	if !hasSel || !sel.Contains(0) || !sel.Contains(2) || sel.Contains(3) || !sel.Contains(6) {
		t.Fatalf("1-based select-file \"1-3,7\" did not translate to 0-based [0..2,6]: %v", sel)
	}
	eff, err := option.Resolve(opts, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions())
	if err != nil {
		t.Fatalf("option.Resolve: %v", err)
	}
	encoded := MapEffectiveTaskOptionsToAria2(eff)
	if len(encoded) != 26 {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 key count = %d, want 26: %v", len(encoded), encoded)
	}
	if encoded[optSelectFile] != "1-3,7" || encoded[optSeedTime] != "90" ||
		encoded[optTimeout] != "45" || encoded[optConnectTimeout] != "15" || encoded[optRetryWait] != "0" ||
		encoded[optMaxDownloadLimit] != "524288" || encoded[optMaxUploadLimit] != "262144" ||
		encoded[optCheckCertificate] != "false" || encoded[optBTSequential] != "true" {
		t.Fatalf("encoded effective task options mismatch: %+v", encoded)
	}
	for _, secretVal := range []string{"secret-hdr", "proxypass", "refpw"} {
		for k, v := range encoded {
			if strings.Contains(v, secretVal) {
				t.Fatalf("effective option %q leaked secret %q: %q", k, secretVal, v)
			}
		}
	}

	directOpts, err := MapAria2ToTaskOptions(map[string]any{optAllProxy: ""})
	if err != nil {
		t.Fatalf("all-proxy=\"\": %v", err)
	}
	po, ok := directOpts.ProxyOverride.Get()
	if !ok || !po.IsDirect() {
		t.Fatalf("all-proxy=\"\" did not produce DirectProxyOverride: (%v, %v)", po, ok)
	}
	directEff, err := option.Resolve(directOpts, option.CategoryOptions{}, option.DomainOptions{}, option.DefaultGlobalOptions())
	if err != nil {
		t.Fatalf("Resolve(direct): %v", err)
	}
	directEncoded := MapEffectiveTaskOptionsToAria2(directEff)
	if v, has := directEncoded[optAllProxy]; !has || v != "" {
		t.Fatalf("direct ProxyOverride must encode as all-proxy=\"\", got (%q, %v)", v, has)
	}
	if _, hasSeedTime := directEncoded[optSeedTime]; hasSeedTime {
		t.Fatalf("default SeedTimeUnlimited must omit seed-time, got %q", directEncoded[optSeedTime])
	}

	assertTaskOptionTriStateAndPatchSemantics(t)
}

func assertTaskOptionTriStateAndPatchSemantics(t *testing.T) {
	t.Helper()
	patch, err := MapAria2ToTaskOptionsPatch(map[string]any{
		optCheckCertificate: "false",
		optBTSequential:     "false",
		optSeedTime:         "1.5",
	})
	if err != nil {
		t.Fatalf("MapAria2ToTaskOptionsPatch: %v", err)
	}
	if !patch.CheckCertificate.IsSet() || !patch.SequentialDownload.IsSet() || patch.Split.IsSet() {
		t.Fatalf("patch set/unset mismatch: %+v", patch)
	}
	var base option.TaskOptions
	applied := base.ApplyPatch(patch)
	g := option.DefaultGlobalOptions()
	g.CheckCertificate = true
	g.SequentialDownload = true
	eff, err := option.Resolve(applied, option.CategoryOptions{}, option.DomainOptions{}, g)
	if err != nil {
		t.Fatalf("Resolve(tri-state): %v", err)
	}
	mapped := MapEffectiveTaskOptionsToAria2(eff)
	if mapped[optCheckCertificate] != "false" || mapped[optBTSequential] != "false" || mapped[optSeedTime] != "1.5" {
		t.Fatalf("tri-state effective mismatch: %+v", mapped)
	}
}

func TestOptionMapper_OneBasedSelectFileBoundaries(t *testing.T) {
	validCases := []struct {
		in      string
		wantFmt string
		check0  int
	}{
		{"1", "1", 0},
		{"1,3-5", "1,3-5", 2},
		{"5,1-3,2", "1-3,5", 4},
		{fmt.Sprintf("%d", option.MaxSelectableFileCount), fmt.Sprintf("%d", option.MaxSelectableFileCount), option.MaxSelectableFileCount - 1},
	}
	for _, tc := range validCases {
		sel, err := parseAria2FileSelection(tc.in)
		if err != nil {
			t.Fatalf("parseAria2FileSelection(%q): %v", tc.in, err)
		}
		if !sel.Contains(tc.check0) {
			t.Fatalf("parseAria2FileSelection(%q) missing 0-based index %d", tc.in, tc.check0)
		}
		if got := formatAria2FileSelection(sel); got != tc.wantFmt {
			t.Fatalf("formatAria2FileSelection(%q) = %q, want %q", tc.in, got, tc.wantFmt)
		}
	}

	invalidCases := []string{
		"",
		"0",
		"-1",
		"0-3",
		fmt.Sprintf("%d", option.MaxSelectableFileCount+1),
		"5-2",
		"1-2-3",
		"1,,2",
		"1,",
		",1",
		"a",
		"1-a",
		" 1 ",
		strings.Repeat("1,", maxAria2SelectFileLen),
	}
	for _, raw := range invalidCases {
		if _, err := parseAria2FileSelection(raw); !errors.Is(err, engine.ErrInvalidOption) {
			t.Errorf("parseAria2FileSelection(%q) err = %v, want engine.ErrInvalidOption", raw, err)
		}
	}
}

func TestOptionMapper_HeadersUnitsNumericAndInvalidInputs(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want []string
	}{
		{"single_string", "X-One: 1", []string{"X-One: 1"}},
		{"newline_string", "X-One: 1\nX-Two: 2", []string{"X-One: 1", "X-Two: 2"}},
		{"string_slice", []string{"X-A: a", "X-B: b"}, []string{"X-A: a", "X-B: b"}},
		{"any_slice", []any{"X-C: c", "X-D: d"}, []string{"X-C: c", "X-D: d"}},
		{"empty_string", "", []string{}},
	} {
		opts, err := MapAria2ToTaskOptions(map[string]any{"header": tc.in})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		got, ok := opts.Header.Get()
		if !ok || !slices.Equal(got, tc.want) {
			t.Fatalf("%s: got (%v, %v), want (%v, true)", tc.name, got, ok, tc.want)
		}
	}

	opts, err := MapAria2ToTaskOptions(map[string]any{
		"max-download-limit": float64(4096),
		"max-upload-limit":   "256K",
		"min-split-size":     int64(2 << 20),
		"lowest-speed-limit": int(1024),
		"max-tries":          int64(4),
		"seed-ratio":         int(2),
		"seed-time":          int(30),
		"timeout":            float64(45),
		"retry-wait":         int(10),
		"allow-overwrite":    true,
	})
	if err != nil {
		t.Fatalf("numeric options failed: %v", err)
	}
	if v, _ := opts.MaxDownloadLimit.Get(); v.BytesPerSec() != 4096 {
		t.Fatalf("max-download-limit = %d, want 4096", v.BytesPerSec())
	}
	if v, _ := opts.MaxUploadLimit.Get(); v.BytesPerSec() != 256<<10 {
		t.Fatalf("max-upload-limit = %d, want 262144", v.BytesPerSec())
	}
	if v, _ := opts.MinSplitSize.Get(); v.Bytes() != 2<<20 {
		t.Fatalf("min-split-size = %d, want %d", v.Bytes(), 2<<20)
	}

	if _, err := MapAria2ToTaskOptions(map[string]any{"checksum": "sha-256=bad"}); !errors.Is(err, engine.ErrInvalidChecksum) {
		t.Fatalf("malformed checksum err = %v, want ErrInvalidChecksum", err)
	}

	badInputs := []map[string]any{
		{"dir": 123},
		{"max-download-limit": -1},
		{"max-download-limit": 1.5},
		{"max-upload-limit": -1},
		{"max-upload-limit": "invalid"},
		{"min-split-size": "invalid"},
		{"max-tries": 1.5},
		{"seed-time": -5},
		{"timeout": -1},
		{"auto-file-renaming": "yes"},
		{"check-certificate": "yes"},
		{"bt-sequential": 1},
		{"header": []any{123}},
		{"header": "X-Bad: 1\r\nEvil: 2"},
		{"select-file": "0"},
		{"max-concurrent-downloads": "5"},
		{"max-overall-upload-limit": "512K"},
		{"rpc-secret": "secret"},
		{"enable-mmap": "false"},
		{"legacy-obj": map[string]any{"nested": true}},
	}
	for i, bad := range badInputs {
		if _, err := MapAria2ToTaskOptions(bad); err == nil {
			t.Errorf("badInputs[%d] (%v): expected error, got nil", i, bad)
		}
	}
}

func TestMapper_StatesAndHTTPBitfieldKeys(t *testing.T) {
	stateCases := []struct {
		in   task.TaskStateKind
		want string
	}{
		{task.StatePending, "waiting"},
		{task.StateResolving, "active"},
		{task.StateActive, "active"},
		{task.StateVerifying, "active"},
		{task.StateFinalizing, "active"},
		{task.StateSeeding, "active"},
		{task.StatePaused, "paused"},
		{task.StateCompleted, "complete"},
		{task.StateError, "error"},
		{task.StateRemoved, "removed"},
	}
	for _, tc := range stateCases {
		got, err := MapTaskState(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("MapTaskState(%v) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	if _, err := MapTaskState(task.StateInvalid); err == nil {
		t.Fatal("MapTaskState(StateInvalid) must fail closed")
	}

	httpTask := buildTestHTTPTask(t)
	full, err := MapTaskStatus(httpTask, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus: %v", err)
	}
	if full["bitfield"] != "c0" || full["pieceLength"] != "1048576" || full["numPieces"] != "4" {
		t.Fatalf("unexpected HTTP virtual bitfield: bf=%v pieceLen=%v numPieces=%v",
			full["bitfield"], full["pieceLength"], full["numPieces"])
	}
	if full["totalLength"] != "4194304" || full["completedLength"] != "2097152" ||
		full["downloadSpeed"] != "102400" || full["connections"] != "8" {
		t.Fatalf("numeric fields must be stringified: %+v", full)
	}
	files, ok := full["files"].([]FileDTO)
	if !ok || len(files) != 1 || files[0].Index != "1" || files[0].Path != "/downloads/iso/ubuntu.iso" || files[0].URIs[0].Status != "used" {
		t.Fatalf("unexpected files DTO: %+v", full["files"])
	}
	if files[0].CompletedLength != "2621440" {
		t.Fatalf("live FileCompletedLengths override not applied: got %q, want 2621440", files[0].CompletedLength)
	}

	proj, err := MapTaskStatus(httpTask, []string{"gid", "status", "bitfield", "nonexistent"})
	if err != nil {
		t.Fatalf("MapTaskStatus(keys): %v", err)
	}
	if len(proj) != 3 || proj["gid"] != "0123456789abcdef" || proj["status"] != "active" || proj["bitfield"] != "c0" {
		t.Fatalf("unexpected keys projection: %+v", proj)
	}
}

func TestMapper_UnknownLengthAndBTWindowsPaths(t *testing.T) {
	httpTask := buildTestHTTPTask(t)
	unknownTask := httpTask.Clone()
	unknownTask.Progress.TotalLength = task.UnknownLength
	unknownTask.Progress.Segments = interval.Set{}
	unkStatus, err := MapTaskStatus(&unknownTask, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(unknown len): %v", err)
	}
	if _, hasBF := unkStatus["bitfield"]; hasBF {
		t.Fatalf("bitfield must be omitted when totalLength is unknown, got %v", unkStatus["bitfield"])
	}

	id := mustParseTestTaskID(t, "0123456789abcdef")
	winDir, err := pathalg.ParseLocalDirFor(`D:\Media`, pathalg.LocalPathFlavorWindows)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(win): %v", err)
	}
	winRel, err := pathalg.ParseLocalRootedDestFor(`album/track01.flac`, pathalg.LocalPathFlavorWindows)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(win): %v", err)
	}
	ih, err := task.ParseInfoHash(strings.Repeat("ab", 20))
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	btTask := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateSeeding,
		Name:      "Album",
		InfoHash:  algebraic.Some(ih),
		TargetDir: winDir,
		Files: []task.TaskFile{{
			Index:           0,
			RelPath:         winRel,
			Length:          1024,
			CompletedLength: 1024,
			Selected:        true,
		}},
		Progress: task.TaskProgress{
			TotalLength:     1024,
			CompletedLength: 1024,
			UploadedLength:  4096,
			Bitfield:        []byte{0xff, 0x80},
			PieceLength:     16384,
			NumPieces:       9,
		},
		Metrics: task.TaskLiveMetrics{
			UploadSpeed: 2048,
			NumSeeders:  12,
		},
	}
	btStatus, err := MapTaskStatus(btTask, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(BT): %v", err)
	}
	if btStatus["bitfield"] != hex.EncodeToString([]byte{0xff, 0x80}) ||
		btStatus["seeder"] != "true" || btStatus["numSeeders"] != "12" || btStatus["infoHash"] != ih.String() ||
		btStatus["uploadLength"] != "4096" || btStatus["uploadSpeed"] != "2048" {
		t.Fatalf("unexpected BT seeding status: %+v", btStatus)
	}
	btDownloading := btTask.Clone()
	btDownloading.State = task.StateActive
	btDownloading.Progress.CompletedLength = 512
	btDownloading.Progress.UploadedLength = 256
	btDownloading.Metrics.UploadSpeed = 128
	btDownloading.Metrics.NumSeeders = 4
	btDLStatus, err := MapTaskStatus(&btDownloading, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(BT downloading): %v", err)
	}
	if btDLStatus["seeder"] != "false" || btDLStatus["numSeeders"] != "4" ||
		btDLStatus["infoHash"] != ih.String() || btDLStatus["uploadLength"] != "256" || btDLStatus["uploadSpeed"] != "128" {
		t.Fatalf("unexpected BT downloading status: %+v", btDLStatus)
	}
	if btStatus["dir"] != `D:\Media` {
		t.Fatalf("Windows task dir must stay untouched: got %q, want D:\\Media", btStatus["dir"])
	}
	btFiles := btStatus["files"].([]FileDTO)
	if btFiles[0].Index != "1" || btFiles[0].Path != "D:/Media/album/track01.flac" {
		t.Fatalf("Windows file = %+v, want index=1 path=D:/Media/album/track01.flac", btFiles[0])
	}

	assertDirAndFilePathJoining(t, winDir)
	if len(MapTaskFiles(nil)) != 0 {
		t.Fatal("MapTaskFiles(nil) must return empty slice")
	}
	if _, err := MapTaskStatus(nil, nil); !errors.Is(err, engine.ErrInvalidTaskID) {
		t.Fatalf("MapTaskStatus(nil) = %v, want ErrInvalidTaskID", err)
	}
	doneTask := httpTask.Clone()
	doneTask.State = task.StateCompleted
	doneStatus, err := MapTaskStatus(&doneTask, nil)
	if err != nil || doneStatus["errorCode"] != "0" || doneStatus["status"] != "complete" {
		t.Fatalf("completed status mismatch: %+v (err=%v)", doneStatus, err)
	}
}

func assertDirAndFilePathJoining(t *testing.T, winDir pathalg.LocalDir) {
	t.Helper()
	posixRoot, _ := pathalg.ParseLocalDirFor("/", pathalg.LocalPathFlavorPOSIX)
	posixDest, _ := pathalg.ParseLocalRootedDestFor("root.bin", pathalg.LocalPathFlavorPOSIX)
	winRoot, _ := pathalg.ParseLocalDirFor(`C:\`, pathalg.LocalPathFlavorWindows)
	winDest, _ := pathalg.ParseLocalRootedDestFor("win.bin", pathalg.LocalPathFlavorWindows)
	var invalidDest pathalg.LocalRootedDest
	if got := joinDirAndDest(posixRoot, posixDest); got != "/root.bin" {
		t.Fatalf("POSIX root join = %q, want /root.bin", got)
	}
	if got := joinDirAndDest(winRoot, winDest); got != "C:/win.bin" {
		t.Fatalf("Windows root join = %q, want C:/win.bin", got)
	}
	if got := joinDirAndDest(winDir, invalidDest); got != "D:/Media" {
		t.Fatalf("Windows invalid dest join = %q, want D:/Media", got)
	}
	if got := joinDirAndName(posixRoot, "a.bin"); got != "/a.bin" {
		t.Fatalf("POSIX root name join = %q, want /a.bin", got)
	}
	if got := joinDirAndName(winRoot, "a.bin"); got != "C:/a.bin" {
		t.Fatalf("Windows root name join = %q, want C:/a.bin", got)
	}
	if got := joinDirAndName(winDir, `sub\a.bin`); got != "D:/Media/sub/a.bin" {
		t.Fatalf("Windows nested name join = %q, want D:/Media/sub/a.bin", got)
	}
	if got := normalizeWindowsDirForFilePath(`\\server\share\`); got != "//server/share" {
		t.Fatalf("UNC dir normalize = %q, want //server/share", got)
	}
	if got := joinWindowsFilePath(`\\server\share\`, `sub\a.bin`); got != "//server/share/sub/a.bin" {
		t.Fatalf("UNC file path join = %q, want //server/share/sub/a.bin", got)
	}
	if got := joinWindowsFilePath(`\\server\share`, "sub/a.bin"); got != "//server/share/sub/a.bin" {
		t.Fatalf("UNC file path join (no trailing slash) = %q, want //server/share/sub/a.bin", got)
	}
}

func TestMapper_PeersAndFileServersDTO(t *testing.T) {
	if got := MapPeers(nil); got == nil || len(got) != 0 {
		t.Fatalf("MapPeers(nil) = %#v, want non-nil empty slice", got)
	}
	peers := MapPeers([]engine.PeerInfo{{
		PeerID:        "-KK0100-123456789012",
		IP:            "192.0.2.10",
		Port:          51413,
		Bitfield:      "ff00",
		AmChoking:     false,
		PeerChoking:   true,
		Seeder:        true,
		DownloadSpeed: 12345,
		UploadSpeed:   6789,
	}, {
		PeerID:        "-KK0100-negative",
		IP:            "2001:db8::1",
		Port:          -1,
		DownloadSpeed: -5,
		UploadSpeed:   -10,
	}})
	if len(peers) != 2 || peers[0].PeerID != "-KK0100-123456789012" || peers[0].Port != "51413" ||
		peers[0].AmChoking != "false" || peers[0].PeerChoking != "true" || peers[0].Seeder != "true" ||
		peers[0].DownloadSpeed != "12345" || peers[0].UploadSpeed != "6789" {
		t.Fatalf("unexpected PeerDTO[0]: %+v", peers)
	}
	if peers[1].Port != "0" || peers[1].DownloadSpeed != "0" || peers[1].UploadSpeed != "0" {
		t.Fatalf("negative peer metrics must clamp to 0: %+v", peers[1])
	}

	if got := MapFileServers(nil); got == nil || len(got) != 0 {
		t.Fatalf("MapFileServers(nil) = %#v, want non-nil empty slice", got)
	}
	srvs := MapFileServers([]engine.ServerInfo{
		{URI: "https://mirror1.example.com/a.iso", CurrentURI: "https://cdn1.example.com/a.iso", DownloadSpeed: 409600},
		{URI: "https://mirror2.example.com/a.iso", CurrentURI: "", DownloadSpeed: -1},
	})
	if len(srvs) != 1 || srvs[0].Index != "1" || len(srvs[0].Servers) != 2 ||
		srvs[0].Servers[0].URI != "https://mirror1.example.com/a.iso" ||
		srvs[0].Servers[0].CurrentURI != "https://cdn1.example.com/a.iso" ||
		srvs[0].Servers[0].DownloadSpeed != "409600" ||
		srvs[0].Servers[1].CurrentURI != "https://mirror2.example.com/a.iso" ||
		srvs[0].Servers[1].DownloadSpeed != "0" {
		t.Fatalf("unexpected FileServersDTO: %+v", srvs)
	}
}

func buildTestHTTPTask(t *testing.T) *task.Task {
	t.Helper()
	id := mustParseTestTaskID(t, "0123456789abcdef")
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	rel, err := pathalg.ParseLocalRootedDestFor("iso/ubuntu.iso", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	var segs interval.Set
	segs, err = segs.Add(0, 2<<20)
	if err != nil {
		t.Fatalf("segs.Add: %v", err)
	}
	return &task.Task{
		ID:        id,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateActive,
		TargetDir: dir,
		URIs:      []string{"https://example.com/ubuntu.iso"},
		Files: []task.TaskFile{{
			Index:           0,
			RelPath:         rel,
			Length:          4 << 20,
			CompletedLength: 2 << 20,
			Selected:        true,
		}},
		Progress: task.TaskProgress{
			TotalLength:     4 << 20,
			CompletedLength: 2 << 20,
			Segments:        segs,
		},
		Metrics: task.TaskLiveMetrics{
			DownloadSpeed:        102400,
			Connections:          8,
			FileCompletedLengths: []int64{2621440},
		},
	}
}

func bencodeStr(s string) string {
	return fmt.Sprintf("%d:%s", len(s), s)
}

func mustValidMultiFileTorrentBytes(name string, announceList [][]string, creationDate int64, comment string) []byte {
	pieces := strings.Repeat("a", 20)
	var b strings.Builder
	b.WriteByte('d')
	if len(announceList) > 0 {
		b.WriteString(bencodeStr("announce-list"))
		b.WriteByte('l')
		for _, tier := range announceList {
			b.WriteByte('l')
			for _, u := range tier {
				b.WriteString(bencodeStr(u))
			}
			b.WriteByte('e')
		}
		b.WriteByte('e')
	}
	if comment != "" {
		b.WriteString(bencodeStr("comment"))
		b.WriteString(bencodeStr(comment))
	}
	if creationDate != 0 {
		b.WriteString(bencodeStr("creation date"))
		fmt.Fprintf(&b, "i%de", creationDate)
	}
	b.WriteString(bencodeStr("info"))
	b.WriteByte('d')
	b.WriteString(bencodeStr("files"))
	b.WriteString("ld6:lengthi512e4:pathl8:a.bin.01eed6:lengthi512e4:pathl8:b.bin.02eee")
	b.WriteString(bencodeStr("name"))
	b.WriteString(bencodeStr(name))
	b.WriteString(bencodeStr("piece length"))
	b.WriteString("i16384e")
	b.WriteString(bencodeStr("pieces"))
	b.WriteString(bencodeStr(pieces))
	b.WriteString("ee")
	return []byte(b.String())
}

func TestMapper_BitTorrentMetadataAndMagnetTrackers(t *testing.T) {
	id := mustParseTestTaskID(t, "0123456789abcdef")
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}

	assertMultiFileTorrentMetadataMapping(t, id, dir)
	assertSingleFileAndMinimalTorrentMetadataMapping(t, id, dir)
	assertUnresolvedMagnetMetadataMapping(t, id, dir)
}

func assertMultiFileTorrentMetadataMapping(t *testing.T, id task.TaskID, dir pathalg.LocalDir) {
	t.Helper()
	blob := mustValidMultiFileTorrentBytes(
		"LinuxDistro",
		[][]string{
			{"https://pt.example.com/announce?passkey=supersecretkey", "http://alice:hunter2@backup.example.com:8080/announce"},
			{"udp://tracker.openbittorrent.com:6969/announce"},
		},
		1700000000,
		"Mirror from https://bob:pw123@site.example.com/?token=tok999",
	)
	btTask := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateActive,
		Name:      "",
		MetaBlob:  blob,
		TargetDir: dir,
	}
	status, err := MapTaskStatus(btTask, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(multi-file BT): %v", err)
	}
	btMap, ok := status["bittorrent"].(map[string]any)
	if !ok {
		t.Fatalf("missing bittorrent map: %+v", status)
	}
	if btMap["mode"] != "multi" {
		t.Fatalf("bittorrent.mode = %v, want multi", btMap["mode"])
	}
	if cd, ok := btMap["creationDate"].(int64); !ok || cd != 1700000000 {
		t.Fatalf("bittorrent.creationDate = %#v, want int64(1700000000)", btMap["creationDate"])
	}
	wireJSON, err := jsonv2.Marshal(status)
	if err != nil {
		t.Fatalf("jsonv2.Marshal(status): %v", err)
	}
	wireStr := string(wireJSON)
	if !strings.Contains(wireStr, `"creationDate":1700000000`) {
		t.Fatalf("creationDate must serialize as JSON integer, got: %s", wireStr)
	}
	for _, secretVal := range []string{"supersecretkey", "hunter2", "pw123", "tok999"} {
		if strings.Contains(wireStr, secretVal) {
			t.Fatalf("bittorrent status leaked secret %q: %s", secretVal, wireStr)
		}
	}
	al, ok := btMap["announceList"].([][]string)
	if !ok || len(al) != 2 || len(al[0]) != 2 || len(al[1]) != 1 {
		t.Fatalf("unexpected announceList structure: %#v", btMap["announceList"])
	}
	if al[1][0] != "udp://tracker.openbittorrent.com:6969/announce" {
		t.Fatalf("tier 1 tracker = %q", al[1][0])
	}
	infoMap, ok := btMap["info"].(map[string]any)
	if !ok || infoMap["name"] != "LinuxDistro" {
		t.Fatalf("bittorrent.info.name = %#v, want LinuxDistro", btMap["info"])
	}

	named := btTask.Clone()
	named.Name = "CustomDisplayName"
	namedStatus, err := MapTaskStatus(&named, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(named BT): %v", err)
	}
	namedInfo := namedStatus["bittorrent"].(map[string]any)["info"].(map[string]any)
	if namedInfo["name"] != "CustomDisplayName" {
		t.Fatalf("bittorrent.info.name = %v, want CustomDisplayName", namedInfo["name"])
	}
}

func assertSingleFileAndMinimalTorrentMetadataMapping(t *testing.T, id task.TaskID, dir pathalg.LocalDir) {
	t.Helper()
	singleBlob := mustValidTorrentBytes("ubuntu.iso")
	singleTask := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StatePaused,
		Name:      "ubuntu.iso",
		MetaBlob:  singleBlob,
		TargetDir: dir,
	}
	status, err := MapTaskStatus(singleTask, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(single BT): %v", err)
	}
	btMap, ok := status["bittorrent"].(map[string]any)
	if !ok {
		t.Fatalf("missing bittorrent map: %+v", status)
	}
	if btMap["mode"] != "single" {
		t.Fatalf("bittorrent.mode = %v, want single", btMap["mode"])
	}
	for _, omitted := range []string{"announceList", "creationDate", "comment"} {
		if _, exists := btMap[omitted]; exists {
			t.Fatalf("single torrent without %s must omit it, got %+v", omitted, btMap)
		}
	}
}

func assertUnresolvedMagnetMetadataMapping(t *testing.T, id task.TaskID, dir pathalg.LocalDir) {
	t.Helper()
	magnetURI := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567" +
		"&tr=https%3A%2F%2Fpt.example.com%2Fannounce%3Fpasskey%3Dmagnetsecret" +
		"&tr=udp%3A%2F%2Ftracker.example.org%3A6969%2Fannounce" +
		"&tr=udp%3A%2F%2Ftracker.example.org%3A6969%2Fannounce"
	magTask := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateResolving,
		Name:      "PendingMagnet",
		URIs:      []string{magnetURI},
		TargetDir: dir,
	}
	status, err := MapTaskStatus(magTask, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(magnet): %v", err)
	}
	btMap, ok := status["bittorrent"].(map[string]any)
	if !ok {
		t.Fatalf("missing bittorrent map for magnet: %+v", status)
	}
	al, ok := btMap["announceList"].([][]string)
	if !ok || len(al) != 2 || len(al[0]) != 1 || len(al[1]) != 1 {
		t.Fatalf("unexpected magnet announceList: %#v", btMap["announceList"])
	}
	if strings.Contains(al[0][0], "magnetsecret") {
		t.Fatalf("magnet announceList leaked passkey: %q", al[0][0])
	}
	magWire, err := jsonv2.Marshal(status)
	if err != nil {
		t.Fatalf("jsonv2.Marshal(magnet status): %v", err)
	}
	if strings.Contains(string(magWire), "magnetsecret") {
		t.Fatalf("magnet tellStatus JSON leaked passkey: %s", string(magWire))
	}
	if magFiles, ok := status["files"].([]FileDTO); !ok || len(magFiles) != 1 || len(magFiles[0].URIs) != 0 {
		t.Fatalf("magnet files[].uris must omit magnet URI, got: %+v", status["files"])
	}
	if al[1][0] != "udp://tracker.example.org:6969/announce" {
		t.Fatalf("magnet tier 1 = %q", al[1][0])
	}
	if info := btMap["info"].(map[string]any); info["name"] != "PendingMagnet" {
		t.Fatalf("magnet info.name = %v, want PendingMagnet", info["name"])
	}
	for _, omitted := range []string{"mode", "creationDate", "comment"} {
		if _, exists := btMap[omitted]; exists {
			t.Fatalf("unresolved magnet must omit %s, got %+v", omitted, btMap)
		}
	}

	bareMagnet := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateResolving,
		URIs:      []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
		TargetDir: dir,
	}
	bareStatus, err := MapTaskStatus(bareMagnet, nil)
	if err != nil {
		t.Fatalf("MapTaskStatus(bare magnet): %v", err)
	}
	if _, hasBT := bareStatus["bittorrent"]; hasBT {
		t.Fatalf("bare magnet with empty btMap must omit bittorrent, got %+v", bareStatus["bittorrent"])
	}
}

func TestMapper_VerifiedLengthOnlyInStateVerifying(t *testing.T) {
	states := task.AllTaskStateKinds()
	if len(states) != 10 {
		t.Fatalf("expected 10 task states, got %d", len(states))
	}
	base := buildTestHTTPTask(t)

	for _, st := range states {
		tk := base.Clone()
		tk.State = st
		tk.Metrics.VerifiedLength = 524288

		status, err := MapTaskStatus(&tk, nil)
		if err != nil {
			t.Fatalf("MapTaskStatus(%s): %v", st, err)
		}
		if _, hasPending := status["verifyIntegrityPending"]; hasPending {
			t.Fatalf("state %s unexpectedly emitted verifyIntegrityPending: %+v", st, status)
		}
		got, hasVerified := status["verifiedLength"]
		if st == task.StateVerifying {
			if !hasVerified || got != "524288" || status["status"] != "active" {
				t.Fatalf("StateVerifying must emit verifiedLength=\"524288\" and status=\"active\", got %+v", status)
			}
			continue
		}
		if hasVerified {
			t.Fatalf("state %s MUST NOT emit verifiedLength, got %v", st, got)
		}
	}

	verifyingZero := base.Clone()
	verifyingZero.State = task.StateVerifying
	verifyingZero.Metrics.VerifiedLength = 0
	zStatus, err := MapTaskStatus(&verifyingZero, []string{"gid", "verifiedLength"})
	if err != nil || len(zStatus) != 2 || zStatus["verifiedLength"] != "0" {
		t.Fatalf("StateVerifying zero verifiedLength projection = (%+v, %v)", zStatus, err)
	}
	verifyingNeg := base.Clone()
	verifyingNeg.State = task.StateVerifying
	verifyingNeg.Metrics.VerifiedLength = -42
	nStatus, err := MapTaskStatus(&verifyingNeg, nil)
	if err != nil || nStatus["verifiedLength"] != "0" {
		t.Fatalf("StateVerifying negative verifiedLength must clamp to \"0\", got (%+v, %v)", nStatus, err)
	}
}

func TestHandler_TellStatusMergesLiveTrackersAndRedacts(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	ih, err := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	blob := mustValidMultiFileTorrentBytes("PublicPack", [][]string{{"https://orig.example/announce"}}, 1700000100, "")
	activeID := mustParseTestTaskID(t, "0bcd000000000001")
	fb.seedTask(t, task.Task{
		ID:        activeID,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateActive,
		Name:      "PublicPack",
		InfoHash:  algebraic.Some(ih),
		MetaBlob:  blob,
		TargetDir: fb.defaultDir,
	})
	fb.trackers[activeID] = []engine.TrackerInfo{
		{URL: "https://sub-tier2.example/announce?passkey=topsecret999", Tier: 2},
		{URL: "https://orig.example/announce", Tier: 0},
		{URL: "udp://sub-tier1.example:6969/announce", Tier: 1},
	}

	pausedID := mustParseTestTaskID(t, "0bcd000000000002")
	fb.seedTask(t, task.Task{
		ID:        pausedID,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StatePaused,
		Name:      "PublicPackPaused",
		InfoHash:  algebraic.Some(ih),
		MetaBlob:  blob,
		TargetDir: fb.defaultDir,
	})
	fb.trackers[pausedID] = []engine.TrackerInfo{{URL: "udp://should-not-query.example:6969/announce", Tier: 1}}

	status := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+activeID.String()+`"]`)
	wire, err := jsonv2.Marshal(status)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if strings.Contains(string(wire), "topsecret999") {
		t.Fatalf("tellStatus leaked passkey from live trackers: %s", string(wire))
	}
	btMap, ok := status["bittorrent"].(map[string]any)
	if !ok {
		t.Fatalf("missing bittorrent map: %+v", status)
	}
	rawAL, ok := btMap["announceList"].([]any)
	if !ok || len(rawAL) != 3 {
		t.Fatalf("announceList = %#v, want 3 deduplicated tier-ordered entries", btMap["announceList"])
	}
	if tier1, _ := rawAL[1].([]any); len(tier1) != 1 || tier1[0] != "udp://sub-tier1.example:6969/announce" {
		t.Fatalf("tier 1 = %#v, want tier-sorted [udp://sub-tier1.example:6969/announce]", rawAL[1])
	}
	if tier2, _ := rawAL[2].([]any); len(tier2) != 1 || tier2[0] != "https://sub-tier2.example/announce?passkey=[REDACTED]" {
		t.Fatalf("tier 2 = %#v, want redacted tier-2 tracker", rawAL[2])
	}

	beforeLookups := fb.trackersCalls
	_ = mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+activeID.String()+`",["gid","status"]]`)
	if fb.trackersCalls != beforeLookups {
		t.Fatalf("keys projection without bittorrent unexpectedly invoked Trackers (%d -> %d)", beforeLookups, fb.trackersCalls)
	}

	pausedStatus := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+pausedID.String()+`"]`)
	if fb.trackersCalls != beforeLookups {
		t.Fatalf("paused task unexpectedly invoked Trackers (%d -> %d)", beforeLookups, fb.trackersCalls)
	}
	pausedBT := pausedStatus["bittorrent"].(map[string]any)
	if pausedAL, _ := pausedBT["announceList"].([]any); len(pausedAL) != 1 {
		t.Fatalf("paused announceList = %#v, want 1 original tier", pausedBT["announceList"])
	}
}
