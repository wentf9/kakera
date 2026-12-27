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
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func TestMapEngineError_All19SentinelsAndPrecedence(t *testing.T) {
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
		{"ErrInvalidGID", engine.ErrInvalidGID, CodeAria2InvalidOption},
		{"ErrInvalidChecksum", engine.ErrInvalidChecksum, CodeAria2InvalidOption},
		{"ErrInvalidConfig", engine.ErrInvalidConfig, CodeAria2InvalidOption},
		{"ErrIllegalState", engine.ErrIllegalState, CodeAria2IllegalState},
		{"ErrNotInterruptible", engine.ErrNotInterruptible, CodeAria2NotInterruptible},
		{"ErrInsufficientSpace", engine.ErrInsufficientSpace, CodeAria2InsufficientSpace},
		{"ErrChecksumMismatch", engine.ErrChecksumMismatch, CodeAria2ChecksumMismatch},
		{"ErrFileConflict", engine.ErrFileConflict, CodeAria2FileConflict},
		{"ErrSourceChanged", engine.ErrSourceChanged, CodeAria2SourceChanged},
		{"ErrLinkExpired", engine.ErrLinkExpired, CodeAria2LinkExpired},
		{"ErrRemoteFatal", engine.ErrRemoteFatal, CodeAria2RemoteFatal},
		{"ErrRemoteTransient", engine.ErrRemoteTransient, CodeAria2NetworkProblem},
		{"ErrUnsupportedProtocol", engine.ErrUnsupportedProtocol, CodeAria2InvalidURI},
	}
	if len(sentinels) != 20 {
		t.Fatalf("expected 20 sentinels, got %d", len(sentinels))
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

func TestOptionMapper_All29KeysRoundTripAndNoneVsZero(t *testing.T) {
	minSplit, err := option.NewByteSize(4 << 20)
	if err != nil {
		t.Fatalf("NewByteSize: %v", err)
	}
	taskLimit, err := option.NewByteRate(512 * 1024)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	uploadLimit, err := option.NewByteRate(256 * 1024)
	if err != nil {
		t.Fatalf("NewByteRate(upload): %v", err)
	}
	overallUploadLimit, err := option.NewByteRate(1 << 20)
	if err != nil {
		t.Fatalf("NewByteRate(overall upload): %v", err)
	}
	globalLimit := option.UnlimitedByteRate()
	lowSpeed := option.UnlimitedByteRate()
	cs, err := option.ParseChecksum("sha-256=" + strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	sel, err := option.ParseFileSelection("1-3,7")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}

	full := option.OptionLayer{
		Dir:                     algebraic.Some("/downloads"),
		Out:                     algebraic.Some("archive.tar.gz"),
		TempDir:                 algebraic.Some("/tmp/kakera"),
		MaxConnectionPerServer:  algebraic.Some(32),
		Split:                   algebraic.Some(24),
		MinSplitSize:            algebraic.Some(minSplit),
		MaxDownloadLimit:        algebraic.Some(taskLimit),
		MaxOverallDownloadLimit: algebraic.Some(globalLimit),
		MaxUploadLimit:          algebraic.Some(uploadLimit),
		MaxOverallUploadLimit:   algebraic.Some(overallUploadLimit),
		MaxConcurrentDownloads:  algebraic.Some(8),
		Header:                  algebraic.Some([]string{"X-Test: alpha", "X-Other: beta"}),
		AllProxy:                algebraic.Some("http://proxy.local:8080"),
		UserAgent:               algebraic.Some("Kakera-test/1.0"),
		Referer:                 algebraic.Some("https://example.com/page"),
		Checksum:                algebraic.Some(cs),
		SelectFile:              algebraic.Some(sel),
		SeedRatio:               algebraic.Some(1.5),
		SeedTime:                algebraic.Some(algebraic.FromStdDuration(90 * time.Minute)),
		MaxTries:                algebraic.Some(0),
		RetryWait:               algebraic.Some(algebraic.ZeroDuration()),
		Timeout:                 algebraic.Some(algebraic.FromStdDuration(45 * time.Second)),
		ConnectTimeout:          algebraic.Some(algebraic.FromStdDuration(15 * time.Second)),
		LowestSpeedLimit:        algebraic.Some(lowSpeed),
		AutoFileRenaming:        algebraic.Some(false),
		AllowOverwrite:          algebraic.Some(true),
		Continue:                algebraic.Some(false),
		CheckCertificate:        algebraic.Some(false),
		SequentialDownload:      algebraic.Some(true),
		LegacyPassthrough:       map[string]string{"file-allocation": "none", "enable-mmap": "false"},
	}

	encoded := MapOptionLayerToAria2(full)
	for _, key := range option.FirstClassKeys() {
		if _, ok := encoded[key]; !ok {
			t.Fatalf("MapOptionLayerToAria2 missing first-class key %q", key)
		}
	}
	if encoded[option.KeySeedTime] != "90" {
		t.Fatalf("seed-time = %q, want \"90\" minutes", encoded[option.KeySeedTime])
	}
	if encoded[option.KeyTimeout] != "45" || encoded[option.KeyConnectTimeout] != "15" || encoded[option.KeyRetryWait] != "0" {
		t.Fatalf("duration seconds mismatch: timeout=%q connect=%q retry=%q",
			encoded[option.KeyTimeout], encoded[option.KeyConnectTimeout], encoded[option.KeyRetryWait])
	}
	if encoded[option.KeyMaxOverallDownloadLimit] != "0" || encoded[option.KeyMaxTries] != "0" || encoded[option.KeyLowestSpeedLimit] != "0" {
		t.Fatalf("explicit Some(0) values must serialize as \"0\": %+v", encoded)
	}
	if encoded[option.KeyMaxUploadLimit] != "262144" || encoded[option.KeyMaxOverallUploadLimit] != "1048576" {
		t.Fatalf("upload limits mismatch: %+v", encoded)
	}
	if encoded[option.KeyCheckCertificate] != "false" {
		t.Fatalf("check-certificate = %q, want \"false\"", encoded[option.KeyCheckCertificate])
	}
	if encoded[option.KeySequentialDownload] != "true" {
		t.Fatalf("bt-sequential = %q, want \"true\"", encoded[option.KeySequentialDownload])
	}

	rawAny := make(map[string]any, len(encoded))
	for k, v := range encoded {
		rawAny[k] = v
	}
	decoded, err := MapAria2ToOptionLayer(rawAny)
	if err != nil {
		t.Fatalf("MapAria2ToOptionLayer round-trip failed: %v", err)
	}
	assertOptionLayersEqual(t, decoded, full)

	zeroDecoded := assertZeroLayerRoundTrip(t)

	assertCheckCertificateEffectiveRoundTrip(t, zeroDecoded)
	assertSequentialDownloadTriStateRoundTrip(t, zeroDecoded)
}

func assertZeroLayerRoundTrip(t *testing.T) option.TaskOptionLayer {
	t.Helper()
	emptyEncoded := MapOptionLayerToAria2(option.OptionLayer{})
	if len(emptyEncoded) != 0 {
		t.Fatalf("empty OptionLayer must omit all keys, got %v", emptyEncoded)
	}
	zeroLayer := option.OptionLayer{
		MaxDownloadLimit:   algebraic.Some(option.UnlimitedByteRate()),
		MaxUploadLimit:     algebraic.Some(option.UnlimitedByteRate()),
		MaxTries:           algebraic.Some(0),
		RetryWait:          algebraic.Some(algebraic.ZeroDuration()),
		SeedTime:           algebraic.Some(algebraic.ZeroDuration()),
		SeedRatio:          algebraic.Some(0.0),
		AllProxy:           algebraic.Some(""),
		Header:             algebraic.Some([]string{}),
		AutoFileRenaming:   algebraic.Some(false),
		CheckCertificate:   algebraic.Some(false),
		SequentialDownload: algebraic.Some(false),
	}
	zeroEncoded := MapOptionLayerToAria2(zeroLayer)
	zeroRaw := make(map[string]any, len(zeroEncoded))
	for k, v := range zeroEncoded {
		zeroRaw[k] = v
	}
	zeroDecoded, err := MapAria2ToTaskOptionLayer(zeroRaw)
	if err != nil {
		t.Fatalf("MapAria2ToTaskOptionLayer(zeroLayer): %v", err)
	}
	if !zeroDecoded.MaxDownloadLimit.IsSome() || !zeroDecoded.MaxUploadLimit.IsSome() || !zeroDecoded.MaxTries.IsSome() ||
		!zeroDecoded.RetryWait.IsSome() || !zeroDecoded.SeedTime.IsSome() ||
		!zeroDecoded.SeedRatio.IsSome() || !zeroDecoded.AllProxy.IsSome() ||
		!zeroDecoded.Header.IsSome() || !zeroDecoded.AutoFileRenaming.IsSome() ||
		!zeroDecoded.CheckCertificate.IsSome() || !zeroDecoded.SequentialDownload.IsSome() {
		t.Fatalf("explicit zero values collapsed to None: %+v", zeroDecoded)
	}
	if zeroDecoded.Timeout.IsSome() || zeroDecoded.Split.IsSome() {
		t.Fatalf("unset fields unexpectedly became Some: %+v", zeroDecoded)
	}
	return zeroDecoded
}

func assertSequentialDownloadTriStateRoundTrip(t *testing.T, falseTaskLayer option.TaskOptionLayer) {
	t.Helper()
	if v, ok := falseTaskLayer.SequentialDownload.Get(); !ok || v {
		t.Fatalf("bt-sequential=false decoded as (%v, %v)", v, ok)
	}
	trueGlobal, err := MapAria2ToGlobalOptionLayer(map[string]any{option.KeySequentialDownload: "true"})
	if err != nil {
		t.Fatalf("MapAria2ToGlobalOptionLayer(bt-sequential=true): %v", err)
	}
	if v, ok := trueGlobal.SequentialDownload.Get(); !ok || !v {
		t.Fatalf("bt-sequential=true decoded as (%v, %v)", v, ok)
	}
	effFalse, err := option.ResolveEffectiveOptions(falseTaskLayer, option.OptionLayer{}, trueGlobal, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(bt-sequential false > true): %v", err)
	}
	if mapped := MapEffectiveTaskOptionsToAria2(effFalse); mapped[option.KeySequentialDownload] != "false" {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 bt-sequential = %q, want \"false\"", mapped[option.KeySequentialDownload])
	}
	effTrue, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, trueGlobal, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(bt-sequential none > true): %v", err)
	}
	if mapped := MapEffectiveTaskOptionsToAria2(effTrue); mapped[option.KeySequentialDownload] != "true" {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 inherited bt-sequential = %q, want \"true\"", mapped[option.KeySequentialDownload])
	}
	effDefault, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(bt-sequential default): %v", err)
	}
	if mapped := MapEffectiveTaskOptionsToAria2(effDefault); mapped[option.KeySequentialDownload] != "false" {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 default bt-sequential = %q, want \"false\"", mapped[option.KeySequentialDownload])
	}
	globalEff, err := option.ResolveEffectiveGlobalOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions: %v", err)
	}
	globalSnap := MapGlobalOptionsSnapshotToAria2(engine.GlobalOptionsSnapshot{
		Global:   globalEff,
		Defaults: effTrue,
	})
	if globalSnap[option.KeySequentialDownload] != "true" {
		t.Fatalf("MapGlobalOptionsSnapshotToAria2 bt-sequential = %q, want \"true\"", globalSnap[option.KeySequentialDownload])
	}
}

func assertCheckCertificateEffectiveRoundTrip(t *testing.T, falseTaskLayer option.TaskOptionLayer) {
	t.Helper()
	trueLayer, err := MapAria2ToGlobalOptionLayer(map[string]any{"check-certificate": "true"})
	if err != nil {
		t.Fatalf("MapAria2ToGlobalOptionLayer(check-certificate=true): %v", err)
	}
	if v, ok := trueLayer.CheckCertificate.Get(); !ok || !v {
		t.Fatalf("check-certificate=true decoded as (%v, %v)", v, ok)
	}
	effFalse, err := option.ResolveEffectiveOptions(falseTaskLayer, option.OptionLayer{}, trueLayer, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(check-certificate): %v", err)
	}
	if mapped := MapEffectiveTaskOptionsToAria2(effFalse); mapped[option.KeyCheckCertificate] != "false" {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 check-certificate = %q, want \"false\"", mapped[option.KeyCheckCertificate])
	}
	effDefault, err := option.ResolveEffectiveOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions(default): %v", err)
	}
	if mapped := MapEffectiveTaskOptionsToAria2(effDefault); mapped[option.KeyCheckCertificate] != "true" {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 default check-certificate = %q, want \"true\"", mapped[option.KeyCheckCertificate])
	}
	globalEff, err := option.ResolveEffectiveGlobalOptions(option.OptionLayer{}, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions: %v", err)
	}
	globalSnap := MapGlobalOptionsSnapshotToAria2(engine.GlobalOptionsSnapshot{
		Global:   globalEff,
		Defaults: effFalse,
	})
	if globalSnap[option.KeyCheckCertificate] != "false" {
		t.Fatalf("MapGlobalOptionsSnapshotToAria2 check-certificate = %q, want \"false\"", globalSnap[option.KeyCheckCertificate])
	}
}

func TestOptionMapper_HeadersUnitsScopesAndCredentialGuard(t *testing.T) {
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
		layer, err := MapAria2ToTaskOptionLayer(map[string]any{"header": tc.in})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		got, ok := layer.Header.Get()
		if !ok || !slices.Equal(got, tc.want) {
			t.Fatalf("%s: got (%v, %v), want (%v, true)", tc.name, got, ok, tc.want)
		}
	}

	layer, err := MapAria2ToTaskOptionLayer(map[string]any{
		"max-download-limit": "10M",
		"max-upload-limit":   "256K",
		"min-split-size":     "2M",
		"lowest-speed-limit": "500K",
		"seed-time":          "1.5",
		"max-tries":          float64(3),
		"auto-file-renaming": true,
	})
	if err != nil {
		t.Fatalf("unit parsing failed: %v", err)
	}
	if v, _ := layer.MaxDownloadLimit.Get(); v.BytesPerSec() != 10<<20 {
		t.Fatalf("max-download-limit = %d, want %d", v.BytesPerSec(), 10<<20)
	}
	if v, _ := layer.MaxUploadLimit.Get(); v.BytesPerSec() != 256<<10 {
		t.Fatalf("max-upload-limit = %d, want %d", v.BytesPerSec(), 256<<10)
	}
	if v, _ := layer.SeedTime.Get(); v.Std() != 90*time.Second {
		t.Fatalf("seed-time = %v, want 90s", v.Std())
	}
	if encoded := MapOptionLayerToAria2(layer); encoded["seed-time"] != "1.5" {
		t.Fatalf("encoded fractional seed-time = %q, want \"1.5\"", encoded["seed-time"])
	}

	assertOptionScopesAndCredentials(t)
	assertGlobalSnapshotRedactionAndUploadKeys(t)
}

func assertOptionScopesAndCredentials(t *testing.T) {
	t.Helper()
	if _, err := MapAria2ToTaskOptionLayer(map[string]any{"max-concurrent-downloads": "5"}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for global key in task scope, got %v", err)
	}
	if _, err := MapAria2ToTaskOptionLayer(map[string]any{"max-overall-upload-limit": "512K"}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for max-overall-upload-limit in task scope, got %v", err)
	}
	globalUpload, err := MapAria2ToGlobalOptionLayer(map[string]any{"max-overall-upload-limit": "512K", "max-upload-limit": "128K"})
	if err != nil {
		t.Fatalf("MapAria2ToGlobalOptionLayer(upload limits): %v", err)
	}
	if v, ok := globalUpload.MaxOverallUploadLimit.Get(); !ok || v.BytesPerSec() != 512<<10 {
		t.Fatalf("max-overall-upload-limit = (%v, %v), want 524288", v, ok)
	}
	if v, ok := globalUpload.MaxUploadLimit.Get(); !ok || v.BytesPerSec() != 128<<10 {
		t.Fatalf("max-upload-limit = (%v, %v), want 131072", v, ok)
	}
	if _, err := MapAria2ToGlobalOptionLayer(map[string]any{"out": "foo.bin"}); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for task key in global scope, got %v", err)
	}
	if _, err := MapAria2ToTaskOptionLayer(map[string]any{"checksum": "sha-256=bad"}); !errors.Is(err, engine.ErrInvalidChecksum) {
		t.Fatalf("expected ErrInvalidChecksum for malformed checksum, got %v", err)
	}

	for _, key := range []string{"rpc-secret", "rpc-passwd", "all-proxy-passwd", "my-token"} {
		if _, err := MapAria2ToGlobalOptionLayer(map[string]any{key: "secret"}); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("expected ErrInvalidOption for credential key %q, got %v", key, err)
		}
	}
}

func assertGlobalSnapshotRedactionAndUploadKeys(t *testing.T) {
	t.Helper()
	defaults, err := option.ResolveEffectiveOptions(
		option.TaskOptionLayer{},
		option.TaskOptionLayer{},
		option.GlobalOptionLayer{
			AllProxy: algebraic.Some("http://alice:supersecret@proxy.example.com:8080"),
			Header:   algebraic.Some([]string{"Authorization: Bearer topsecret", "X-Safe: ok"}),
		},
		option.GlobalOptionLayer{},
		option.GlobalOptionLayer{},
	)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	defaults.LegacyPassthrough["rpc-secret"] = "must-not-leak"
	defaults.LegacyPassthrough["enable-mmap"] = "false"
	globalEff, err := option.ResolveEffectiveGlobalOptions(option.GlobalOptionLayer{}, option.GlobalOptionLayer{}, option.GlobalOptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveGlobalOptions: %v", err)
	}
	mappedGlobal := MapGlobalOptionsSnapshotToAria2(engine.GlobalOptionsSnapshot{
		Global:   globalEff,
		Defaults: defaults,
	})
	if _, leakedKey := mappedGlobal["rpc-secret"]; leakedKey {
		t.Fatalf("rpc-secret leaked in MapGlobalOptionsSnapshotToAria2: %v", mappedGlobal)
	}
	if strings.Contains(mappedGlobal["all-proxy"], "supersecret") {
		t.Fatalf("proxy password leaked: %q", mappedGlobal["all-proxy"])
	}
	if strings.Contains(mappedGlobal["header"], "topsecret") {
		t.Fatalf("Authorization header leaked: %q", mappedGlobal["header"])
	}
	if mappedGlobal["enable-mmap"] != "false" {
		t.Fatalf("expected non-credential passthrough preserved, got %q", mappedGlobal["enable-mmap"])
	}
	if mappedGlobal["max-concurrent-downloads"] != "5" ||
		mappedGlobal["max-overall-download-limit"] != "0" ||
		mappedGlobal["max-overall-upload-limit"] != "0" ||
		mappedGlobal["max-upload-limit"] != "0" {
		t.Fatalf("missing global effective keys: %v", mappedGlobal)
	}
	mappedTask := MapEffectiveTaskOptionsToAria2(defaults)
	if mappedTask[option.KeyMaxUploadLimit] != "0" {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 missing max-upload-limit: %v", mappedTask)
	}
	if _, leakedGlobal := mappedTask[option.KeyMaxOverallUploadLimit]; leakedGlobal {
		t.Fatalf("MapEffectiveTaskOptionsToAria2 leaked global-only key max-overall-upload-limit: %v", mappedTask)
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
	if !ok || len(files) != 1 || files[0].Path != "/downloads/iso/ubuntu.iso" || files[0].URIs[0].Status != "used" {
		t.Fatalf("unexpected files DTO: %+v", full["files"])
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

	gid, err := task.ParseGID("0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseGID: %v", err)
	}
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
		ID:        2,
		GID:       gid,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateSeeding,
		Name:      "Album",
		InfoHash:  algebraic.Some(ih),
		TargetDir: winDir,
		Files: []task.TaskFile{{
			Index:           1,
			RelPath:         winRel,
			Length:          1024,
			CompletedLength: 1024,
			Selected:        true,
		}},
		Progress: task.TaskProgress{
			TotalLength:     1024,
			CompletedLength: 1024,
			UploadedLength:  4096,
			UploadSpeed:     2048,
			Bitfield:        []byte{0xff, 0x80},
			PieceLength:     16384,
			NumPieces:       9,
			NumSeeders:      12,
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
	btDownloading.Progress.UploadSpeed = 128
	btDownloading.Progress.NumSeeders = 4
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
	if btFiles[0].Path != "D:/Media/album/track01.flac" {
		t.Fatalf("Windows file path = %q, want D:/Media/album/track01.flac", btFiles[0].Path)
	}

	assertDirAndFilePathJoining(t, winDir)
	if len(MapTaskFiles(nil)) != 0 {
		t.Fatal("MapTaskFiles(nil) must return empty slice")
	}
	if _, err := MapTaskStatus(nil, nil); !errors.Is(err, engine.ErrInvalidGID) {
		t.Fatalf("MapTaskStatus(nil) = %v, want ErrInvalidGID", err)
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

func TestOptionMapper_NumericTypesAndInvalidInputs(t *testing.T) {
	layer, err := MapAria2ToTaskOptionLayer(map[string]any{
		"max-download-limit": float64(4096),
		"min-split-size":     int64(2 << 20),
		"lowest-speed-limit": int(1024),
		"max-tries":          int64(4),
		"seed-ratio":         int(2),
		"seed-time":          int(30),
		"timeout":            float64(45),
		"retry-wait":         int(10),
		"allow-overwrite":    true,
		"enable-mmap":        false,
		"max-file-not-found": float64(5),
	})
	if err != nil {
		t.Fatalf("numeric options failed: %v", err)
	}
	if v, _ := layer.MaxDownloadLimit.Get(); v.BytesPerSec() != 4096 {
		t.Fatalf("max-download-limit = %d, want 4096", v.BytesPerSec())
	}
	if v, _ := layer.MinSplitSize.Get(); v.Bytes() != 2<<20 {
		t.Fatalf("min-split-size = %d, want %d", v.Bytes(), 2<<20)
	}
	if layer.LegacyPassthrough["enable-mmap"] != "false" || layer.LegacyPassthrough["max-file-not-found"] != "5" {
		t.Fatalf("unexpected passthrough: %+v", layer.LegacyPassthrough)
	}

	badInputs := []map[string]any{
		{"dir": 123},
		{"max-download-limit": -1},
		{"max-download-limit": 1.5},
		{"max-upload-limit": -1},
		{"max-upload-limit": 1.5},
		{"max-upload-limit": "invalid"},
		{"min-split-size": "invalid"},
		{"max-tries": 1.5},
		{"seed-time": -5},
		{"timeout": -1},
		{"auto-file-renaming": "yes"},
		{"check-certificate": "yes"},
		{"check-certificate": 1},
		{"bt-sequential": "yes"},
		{"bt-sequential": 1},
		{"header": []any{123}},
		{"header": "X-Bad: 1\r\nEvil: 2"},
		{"select-file": "0"},
		{"legacy-obj": map[string]any{"nested": true}},
	}
	for i, bad := range badInputs {
		if _, err := MapAria2ToTaskOptionLayer(bad); err == nil {
			t.Errorf("badInputs[%d] (%v): expected error, got nil", i, bad)
		}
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
	srvs := MapFileServers([]engine.FileServers{{
		Index: 1,
		Servers: []engine.ServerInfo{
			{URI: "https://mirror1.example.com/a.iso", CurrentURI: "https://cdn1.example.com/a.iso", DownloadSpeed: 409600},
			{URI: "https://mirror2.example.com/a.iso", CurrentURI: "", DownloadSpeed: -1},
		},
	}})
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
	gid, err := task.ParseGID("0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseGID: %v", err)
	}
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
		ID:        1,
		GID:       gid,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateActive,
		TargetDir: dir,
		URIs:      []string{"https://example.com/ubuntu.iso"},
		Files: []task.TaskFile{{
			Index:           1,
			RelPath:         rel,
			Length:          4 << 20,
			CompletedLength: 2 << 20,
			Selected:        true,
		}},
		Progress: task.TaskProgress{
			TotalLength:     4 << 20,
			CompletedLength: 2 << 20,
			DownloadSpeed:   102400,
			Connections:     8,
			Segments:        segs,
		},
	}
}

func assertOptionLayersEqual(t *testing.T, got, want option.OptionLayer) {
	t.Helper()
	if !algebraic.EqualOption(got.Dir, want.Dir) ||
		!algebraic.EqualOption(got.Out, want.Out) ||
		!algebraic.EqualOption(got.TempDir, want.TempDir) ||
		!algebraic.EqualOption(got.MaxConnectionPerServer, want.MaxConnectionPerServer) ||
		!algebraic.EqualOption(got.Split, want.Split) ||
		!algebraic.EqualOption(got.MinSplitSize, want.MinSplitSize) ||
		!algebraic.EqualOption(got.MaxDownloadLimit, want.MaxDownloadLimit) ||
		!algebraic.EqualOption(got.MaxOverallDownloadLimit, want.MaxOverallDownloadLimit) ||
		!algebraic.EqualOption(got.MaxUploadLimit, want.MaxUploadLimit) ||
		!algebraic.EqualOption(got.MaxOverallUploadLimit, want.MaxOverallUploadLimit) ||
		!algebraic.EqualOption(got.MaxConcurrentDownloads, want.MaxConcurrentDownloads) ||
		!algebraic.EqualOption(got.AllProxy, want.AllProxy) ||
		!algebraic.EqualOption(got.UserAgent, want.UserAgent) ||
		!algebraic.EqualOption(got.Referer, want.Referer) ||
		!algebraic.EqualOption(got.SeedRatio, want.SeedRatio) ||
		!algebraic.EqualOption(got.SeedTime, want.SeedTime) ||
		!algebraic.EqualOption(got.MaxTries, want.MaxTries) ||
		!algebraic.EqualOption(got.RetryWait, want.RetryWait) ||
		!algebraic.EqualOption(got.Timeout, want.Timeout) ||
		!algebraic.EqualOption(got.ConnectTimeout, want.ConnectTimeout) ||
		!algebraic.EqualOption(got.LowestSpeedLimit, want.LowestSpeedLimit) ||
		!algebraic.EqualOption(got.AutoFileRenaming, want.AutoFileRenaming) ||
		!algebraic.EqualOption(got.AllowOverwrite, want.AllowOverwrite) ||
		!algebraic.EqualOption(got.Continue, want.Continue) ||
		!algebraic.EqualOption(got.CheckCertificate, want.CheckCertificate) ||
		!algebraic.EqualOption(got.SequentialDownload, want.SequentialDownload) {
		t.Fatalf("scalar OptionLayer mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	gh, gok := got.Header.Get()
	wh, wok := want.Header.Get()
	if gok != wok || !slices.Equal(gh, wh) {
		t.Fatalf("Header mismatch: got (%v, %v), want (%v, %v)", gh, gok, wh, wok)
	}
	gcs, gcsOK := got.Checksum.Get()
	wcs, wcsOK := want.Checksum.Get()
	if gcsOK != wcsOK || (gcsOK && !gcs.Equal(wcs)) {
		t.Fatalf("Checksum mismatch: got %v, want %v", gcs, wcs)
	}
	gsel, gselOK := got.SelectFile.Get()
	wsel, wselOK := want.SelectFile.Get()
	if gselOK != wselOK || (gselOK && !gsel.Equal(wsel)) {
		t.Fatalf("SelectFile mismatch: got %v, want %v", gsel, wsel)
	}
	if len(got.LegacyPassthrough) != len(want.LegacyPassthrough) {
		t.Fatalf("LegacyPassthrough len mismatch: got %v, want %v", got.LegacyPassthrough, want.LegacyPassthrough)
	}
	for k, wv := range want.LegacyPassthrough {
		if got.LegacyPassthrough[k] != wv {
			t.Fatalf("LegacyPassthrough[%q] = %q, want %q", k, got.LegacyPassthrough[k], wv)
		}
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
	gid, err := task.ParseGID("0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseGID: %v", err)
	}
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}

	assertMultiFileTorrentMetadataMapping(t, gid, dir)
	assertSingleFileAndMinimalTorrentMetadataMapping(t, gid, dir)
	assertUnresolvedMagnetMetadataMapping(t, gid, dir)
}

func assertMultiFileTorrentMetadataMapping(t *testing.T, gid task.GID, dir pathalg.LocalDir) {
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
		ID:        10,
		GID:       gid,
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
		t.Fatalf("bittorrent.info.name = %#v, want LinuxDistro (fallback to meta.Name)", btMap["info"])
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

func assertSingleFileAndMinimalTorrentMetadataMapping(t *testing.T, gid task.GID, dir pathalg.LocalDir) {
	t.Helper()
	singleBlob := mustValidTorrentBytes("ubuntu.iso")
	singleTask := &task.Task{
		ID:        11,
		GID:       gid,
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

func assertUnresolvedMagnetMetadataMapping(t *testing.T, gid task.GID, dir pathalg.LocalDir) {
	t.Helper()
	magnetURI := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567" +
		"&tr=https%3A%2F%2Fpt.example.com%2Fannounce%3Fpasskey%3Dmagnetsecret" +
		"&tr=udp%3A%2F%2Ftracker.example.org%3A6969%2Fannounce" +
		"&tr=udp%3A%2F%2Ftracker.example.org%3A6969%2Fannounce"
	magTask := &task.Task{
		ID:        12,
		GID:       gid,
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
		ID:        13,
		GID:       gid,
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
		tk.Progress.VerifiedLength = 524288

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
	verifyingZero.Progress.VerifiedLength = 0
	zStatus, err := MapTaskStatus(&verifyingZero, []string{"gid", "verifiedLength"})
	if err != nil || len(zStatus) != 2 || zStatus["verifiedLength"] != "0" {
		t.Fatalf("StateVerifying zero verifiedLength projection = (%+v, %v)", zStatus, err)
	}
	verifyingNeg := base.Clone()
	verifyingNeg.State = task.StateVerifying
	verifyingNeg.Progress.VerifiedLength = -42
	nStatus, err := MapTaskStatus(&verifyingNeg, nil)
	if err != nil || nStatus["verifiedLength"] != "0" {
		t.Fatalf("StateVerifying negative verifiedLength must clamp to \"0\", got (%+v, %v)", nStatus, err)
	}
}

func TestServer_TellStatusMergesActivePublicBTTrackersAndRedacts(t *testing.T) {
	fb := newFakeBackend(t)
	var lookups int
	ih, err := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	srv, err := newServerWithBackend(Config{
		ActiveBTTrackers: func(gotIH string) []string {
			lookups++
			if !strings.EqualFold(gotIH, ih.String()) {
				return nil
			}
			return []string{
				"https://orig.example/announce",
				"udp://sub-new.example:6969/announce",
				"https://sub-auth.example/announce?passkey=topsecret999",
			}
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	blob := mustValidMultiFileTorrentBytes("PublicPack", [][]string{{"https://orig.example/announce"}}, 1700000100, "")
	activeGID := mustParseTestGID(t, "abcd000000000001")
	fb.seedTask(t, task.Task{
		ID:        501,
		GID:       activeGID,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateActive,
		Name:      "PublicPack",
		InfoHash:  algebraic.Some(ih),
		MetaBlob:  blob,
		TargetDir: fb.defaultDir,
	})

	pausedGID := mustParseTestGID(t, "abcd000000000002")
	fb.seedTask(t, task.Task{
		ID:        502,
		GID:       pausedGID,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StatePaused,
		Name:      "PublicPackPaused",
		InfoHash:  algebraic.Some(ih),
		MetaBlob:  blob,
		TargetDir: fb.defaultDir,
	})

	status := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+activeGID.String()+`"]`)
	wire, err := jsonv2.Marshal(status)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if strings.Contains(string(wire), "topsecret999") {
		t.Fatalf("tellStatus leaked passkey from extra trackers: %s", string(wire))
	}
	btMap, ok := status["bittorrent"].(map[string]any)
	if !ok {
		t.Fatalf("missing bittorrent map: %+v", status)
	}
	rawAL, ok := btMap["announceList"].([]any)
	if !ok || len(rawAL) != 3 {
		t.Fatalf("announceList = %#v, want 3 deduplicated tiers (orig + 2 subscribed)", btMap["announceList"])
	}
	if tier1, _ := rawAL[1].([]any); len(tier1) != 1 || tier1[0] != "udp://sub-new.example:6969/announce" {
		t.Fatalf("tier 1 = %#v, want [udp://sub-new.example:6969/announce]", rawAL[1])
	}

	beforeLookups := lookups
	_ = mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+activeGID.String()+`",["gid","status"]]`)
	if lookups != beforeLookups {
		t.Fatalf("keys projection without bittorrent unexpectedly invoked ActiveBTTrackers (%d -> %d)", beforeLookups, lookups)
	}

	pausedStatus := mustCallRPCOK[map[string]any](t, h, "aria2.tellStatus", `["`+pausedGID.String()+`"]`)
	if lookups != beforeLookups {
		t.Fatalf("paused task unexpectedly invoked ActiveBTTrackers (%d -> %d)", beforeLookups, lookups)
	}
	pausedBT := pausedStatus["bittorrent"].(map[string]any)
	if pausedAL, _ := pausedBT["announceList"].([]any); len(pausedAL) != 1 {
		t.Fatalf("paused announceList = %#v, want 1 original tier", pausedBT["announceList"])
	}
}
