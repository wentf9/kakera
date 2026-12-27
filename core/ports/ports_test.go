package ports_test

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ interface {
		Now() time.Time
		Sleep(ctx context.Context, d time.Duration) error
	} = (ports.Clock)(nil)
	_ io.ReaderAt         = (ports.RandomAccessFile)(nil)
	_ io.WriterAt         = (ports.RandomAccessFile)(nil)
	_ io.Reader           = (ports.Entropy)(nil)
	_ io.WriteCloser      = (ports.SyncWriteCloser)(nil)
	_ ports.TaskStore     = (ports.TaskRepo)(nil)
	_ ports.CategoryStore = (ports.TaskRepo)(nil)
	_ ports.TagStore      = (ports.TaskRepo)(nil)
)

func TestSentinelErrorsDistinct(t *testing.T) {
	sentinels := []error{
		ports.ErrNotFound,
		ports.ErrAlreadyExists,
		ports.ErrDuplicateTask,
		ports.ErrCategoryExists,
		ports.ErrHandleExpired,
		ports.ErrFlavorMismatch,
		ports.ErrPathEscape,
		ports.ErrInsufficientSpace,
		ports.ErrUnsupportedRange,
		ports.ErrSourceChanged,
		ports.ErrLinkExpired,
		ports.ErrFatalRemote,
		ports.ErrTransientRemote,
		ports.ErrSinkClosed,
		ports.ErrFetcherClosed,
		ports.ErrInvalidArgument,
		ports.ErrReadOnly,
		ports.ErrCrossVolume,
		ports.ErrChecksumMismatch,
	}

	for i, a := range sentinels {
		if a == nil {
			t.Fatalf("sentinel[%d] is nil", i)
		}
		if !strings.HasPrefix(a.Error(), "ports: ") {
			t.Errorf("sentinel[%d] %q missing \"ports: \" prefix", i, a.Error())
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Errorf("sentinel[%d] (%v) unexpectedly matches sentinel[%d] (%v)", i, a, j, b)
			}
		}
	}
}

func TestClassifyHTTPStatus(t *testing.T) {
	tests := []struct {
		status int
		want   error
	}{
		{status: -1, want: nil},
		{status: 0, want: nil},
		{status: 200, want: nil},
		{status: 206, want: nil},
		{status: 302, want: nil},
		{status: 399, want: nil},
		{status: 400, want: ports.ErrFatalRemote},
		{status: 401, want: ports.ErrLinkExpired},
		{status: 403, want: ports.ErrLinkExpired},
		{status: 404, want: ports.ErrFatalRemote},
		{status: 405, want: ports.ErrFatalRemote},
		{status: 408, want: ports.ErrTransientRemote},
		{status: 410, want: ports.ErrLinkExpired},
		{status: 412, want: ports.ErrSourceChanged},
		{status: 416, want: ports.ErrUnsupportedRange},
		{status: 429, want: ports.ErrTransientRemote},
		{status: 451, want: ports.ErrFatalRemote},
		{status: 500, want: ports.ErrTransientRemote},
		{status: 502, want: ports.ErrTransientRemote},
		{status: 503, want: ports.ErrTransientRemote},
		{status: 504, want: ports.ErrTransientRemote},
		{status: 599, want: ports.ErrTransientRemote},
		{status: 600, want: nil},
	}

	for _, tc := range tests {
		got := ports.ClassifyHTTPStatus(tc.status)
		if !errors.Is(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("ClassifyHTTPStatus(%d) = %v, want %v", tc.status, got, tc.want)
		}
	}
}

func TestRemoteErrorClassificationAndUnwrap(t *testing.T) {
	cause := fmt.Errorf("stream failed: %w", io.ErrUnexpectedEOF)
	re := &ports.RemoteError{
		HTTPStatus: 429,
		RetryAfter: 7 * time.Second,
		Message:    "rate limited by upstream",
		Cause:      cause,
	}
	wrapped := fmt.Errorf("fetch range: %w", re)

	if !errors.Is(wrapped, ports.ErrTransientRemote) {
		t.Fatalf("expected wrapped 429 RemoteError to match ErrTransientRemote")
	}
	if errors.Is(wrapped, ports.ErrFatalRemote) {
		t.Fatalf("429 RemoteError must not match ErrFatalRemote")
	}
	if !errors.Is(wrapped, io.ErrUnexpectedEOF) {
		t.Fatalf("expected wrapped RemoteError to unwrap to io.ErrUnexpectedEOF")
	}

	got, ok := errors.AsType[*ports.RemoteError](wrapped)
	if !ok {
		t.Fatalf("errors.AsType[*ports.RemoteError] failed")
	}
	if got.HTTPStatus != 429 || got.RetryAfter != 7*time.Second {
		t.Fatalf("got status=%d retryAfter=%v, want 429 / 7s", got.HTTPStatus, got.RetryAfter)
	}

	override := &ports.RemoteError{
		Kind:       ports.ErrFatalRemote,
		HTTPStatus: 503,
	}
	if !errors.Is(override, ports.ErrFatalRemote) {
		t.Fatalf("expected explicit Kind ErrFatalRemote to match")
	}
	if errors.Is(override, ports.ErrTransientRemote) {
		t.Fatalf("explicit Kind must override 503 -> ErrTransientRemote")
	}

	causeOnly := &ports.RemoteError{Cause: ports.ErrTransientRemote}
	if !errors.Is(causeOnly, ports.ErrTransientRemote) {
		t.Fatalf("expected cause-only RemoteError to match wrapped sentinel")
	}
	if causeOnly.Category() != nil {
		t.Fatalf("expected nil Category() for cause-only RemoteError, got %v", causeOnly.Category())
	}
}

func TestRemoteErrorRedactionAndNilReceiver(t *testing.T) {
	re := &ports.RemoteError{
		HTTPStatus: 403,
		Message:    "GET https://alice:supersecret@cdn.example.com/f?passkey=ptsecret123 failed",
		Cause:      errors.New("Authorization: Bearer topsecretjwt"),
	}
	msg := re.Error()
	for _, secretStr := range []string{"alice", "supersecret", "ptsecret123", "topsecretjwt"} {
		if strings.Contains(msg, secretStr) {
			t.Errorf("RemoteError.Error() leaked secret %q in %q", secretStr, msg)
		}
	}
	if !strings.Contains(msg, "http 403") || !strings.Contains(msg, "[REDACTED]") {
		t.Errorf("unexpected redacted message: %q", msg)
	}

	dup := &ports.RemoteError{
		HTTPStatus: 503,
		Cause:      ports.ErrTransientRemote,
	}
	if strings.Count(dup.Error(), ports.ErrTransientRemote.Error()) != 1 {
		t.Errorf("expected single category prefix in %q", dup.Error())
	}

	var nilErr *ports.RemoteError
	if nilErr.Category() != nil || nilErr.Unwrap() != nil || nilErr.Is(ports.ErrFatalRemote) {
		t.Fatalf("nil RemoteError returned unexpected non-zero classification")
	}
	if nilErr.Error() == "" {
		t.Fatalf("nil RemoteError.Error() returned empty string")
	}
}

func TestProxyKindAndTargetFailClosed(t *testing.T) {
	var zeroKind ports.ProxyKind
	if zeroKind != ports.ProxyKindInvalid || zeroKind.IsValid() {
		t.Fatalf("zero ProxyKind must be fail-closed invalid")
	}
	if zeroKind.String() != "invalid" {
		t.Fatalf("zero ProxyKind.String() = %q, want \"invalid\"", zeroKind.String())
	}
	if ports.ProxyKind(99).IsValid() || ports.ProxyKind(99).String() != "invalid" {
		t.Fatalf("out-of-range ProxyKind must be fail-closed invalid")
	}

	wantNames := map[ports.ProxyKind]string{
		ports.ProxyKindDirect: "direct",
		ports.ProxyKindHTTP:   "http",
		ports.ProxyKindHTTPS:  "https",
		ports.ProxyKindSOCKS5: "socks5",
	}
	all := ports.AllProxyKinds()
	if len(all) != len(wantNames) {
		t.Fatalf("AllProxyKinds() len = %d, want %d", len(all), len(wantNames))
	}
	for _, k := range all {
		if !k.IsValid() {
			t.Errorf("ProxyKind %v should be valid", k)
		}
		if got := k.String(); got != wantNames[k] {
			t.Errorf("ProxyKind(%d).String() = %q, want %q", k, got, wantNames[k])
		}
	}

	var zeroTarget ports.ProxyTarget
	if zeroTarget.IsValid() || zeroTarget.String() != "invalid" {
		t.Fatalf("zero ProxyTarget must be invalid, got valid=%v str=%q", zeroTarget.IsValid(), zeroTarget.String())
	}

	direct := ports.ProxyTarget{Kind: ports.ProxyKindDirect}
	if !direct.IsValid() || direct.String() != "direct" {
		t.Fatalf("direct target unexpected: valid=%v str=%q", direct.IsValid(), direct.String())
	}

	missingAddr := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5}
	if missingAddr.IsValid() || missingAddr.String() != "invalid" {
		t.Fatalf("SOCKS5 target without Address must be invalid")
	}

	pw := secret.New("proxy-pass-999")
	authed := ports.ProxyTarget{
		Kind:     ports.ProxyKindSOCKS5,
		Address:  "127.0.0.1:1080",
		Username: "proxyuser",
		Password: pw,
	}
	if !authed.IsValid() {
		t.Fatalf("expected authed SOCKS5 ProxyTarget to be valid")
	}
	str := authed.String()
	if strings.Contains(str, "proxyuser") || strings.Contains(str, "proxy-pass-999") {
		t.Fatalf("ProxyTarget.String() leaked credentials: %q", str)
	}
	if str != "socks5://[REDACTED]@127.0.0.1:1080" {
		t.Fatalf("ProxyTarget.String() = %q, want %q", str, "socks5://[REDACTED]@127.0.0.1:1080")
	}
	emptyPW := ports.ProxyTarget{
		Kind:     ports.ProxyKindHTTP,
		Address:  "127.0.0.1:8080",
		Password: secret.New(""),
	}
	if got := emptyPW.String(); got != "http://[REDACTED]@127.0.0.1:8080" {
		t.Fatalf("ProxyTarget.String() with empty password = %q, want redacted", got)
	}
	noAuth := ports.ProxyTarget{
		Kind:    ports.ProxyKindHTTP,
		Address: "127.0.0.1:8080",
	}
	if got := noAuth.String(); got != "http://127.0.0.1:8080" {
		t.Fatalf("ProxyTarget.String() without auth = %q, want unredacted host", got)
	}
}

func TestProxyTargetEqual(t *testing.T) {
	base := ports.ProxyTarget{Kind: ports.ProxyKindHTTP, Address: "127.0.0.1:8080", Username: "u"}
	withPW := func(user, pw string) ports.ProxyTarget {
		return ports.ProxyTarget{Kind: base.Kind, Address: base.Address, Username: user, Password: secret.New(pw)}
	}
	cases := []struct {
		name string
		a, b ports.ProxyTarget
		want bool
	}{
		{"both_none", base, base, true},
		{"one_none", base, withPW("u", "p"), false},
		{"none_vs_empty", base, withPW("u", ""), false},
		{"both_empty", withPW("", ""), withPW("", ""), true},
		{"same_secret", withPW("u", "pw"), withPW("u", "pw"), true},
		{"diff_secret", withPW("u", "pw1"), withPW("u", "pw2"), false},
		{"diff_kind", ports.ProxyTarget{Kind: ports.ProxyKindHTTP, Address: base.Address}, ports.ProxyTarget{Kind: ports.ProxyKindHTTPS, Address: base.Address}, false},
		{"diff_addr", ports.ProxyTarget{Kind: base.Kind, Address: "127.0.0.1:8080"}, ports.ProxyTarget{Kind: base.Kind, Address: "127.0.0.1:8081"}, false},
		{"diff_user", ports.ProxyTarget{Kind: base.Kind, Address: base.Address, Username: "u1"}, ports.ProxyTarget{Kind: base.Kind, Address: base.Address, Username: "u2"}, false},
	}
	for _, tc := range cases {
		if got := tc.a.Equal(tc.b); got != tc.want {
			t.Errorf("%s: a.Equal(b) = %v, want %v", tc.name, got, tc.want)
		}
		if got := tc.b.Equal(tc.a); got != tc.want {
			t.Errorf("%s: b.Equal(a) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBoxNotComparable(t *testing.T) {
	fset := token.NewFileSet()
	secretDir := filepath.Join("..", "domain", "secret")
	var files []*ast.File
	for _, name := range []string{"box.go", "doc.go"} {
		f, err := parser.ParseFile(fset, filepath.Join(secretDir, name), nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		files = append(files, f)
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("github.com/wentf9/kakera/core/domain/secret", fset, files, nil)
	if err != nil {
		t.Fatalf("type-check core/domain/secret: %v", err)
	}
	boxObj := pkg.Scope().Lookup("Box")
	if boxObj == nil {
		t.Fatal("secret.Box type not found")
	}
	if types.Comparable(boxObj.Type()) {
		t.Fatal("secret.Box must not be comparable at compile time")
	}
	const wantBoxAMD64Bytes = 24
	if got := types.SizesFor("gc", "amd64").Sizeof(boxObj.Type()); got != wantBoxAMD64Bytes {
		t.Fatalf("secret.Box amd64 size = %d, want %d", got, wantBoxAMD64Bytes)
	}
}

func TestTaskOrderAndTaskQueryValidation(t *testing.T) {
	var zeroOrder ports.TaskOrder
	if zeroOrder != ports.TaskOrderInvalid || zeroOrder.IsValid() || zeroOrder.String() != "invalid" {
		t.Fatalf("zero TaskOrder must be fail-closed invalid")
	}
	if ports.TaskOrder(42).IsValid() || ports.TaskOrder(42).String() != "invalid" {
		t.Fatalf("unknown TaskOrder must be fail-closed invalid")
	}
	wantOrders := map[ports.TaskOrder]string{
		ports.TaskOrderQueueAsc:      "queue-asc",
		ports.TaskOrderCompletedDesc: "completed-desc",
	}
	for _, o := range ports.AllTaskOrders() {
		if !o.IsValid() || o.String() != wantOrders[o] {
			t.Errorf("TaskOrder %d unexpected: valid=%v str=%q", o, o.IsValid(), o.String())
		}
	}

	validCat, err := task.ParseCategoryName("movies/4k")
	if err != nil {
		t.Fatalf("ParseCategoryName: %v", err)
	}
	validTag, err := task.ParseTagName("pt")
	if err != nil {
		t.Fatalf("ParseTagName: %v", err)
	}

	invalidQueries := []ports.TaskQuery{
		{},
		{Order: ports.TaskOrderQueueAsc, Offset: -1},
		{Order: ports.TaskOrderQueueAsc, Limit: -5},
		{Order: ports.TaskOrderQueueAsc, States: []task.TaskStateKind{task.StateInvalid}},
		{Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(validCat), Uncategorized: true},
		{Order: ports.TaskOrderQueueAsc, Category: algebraic.Some(algebraic.Zero[task.CategoryName]())},
		{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{validTag}, Untagged: true},
		{Order: ports.TaskOrderQueueAsc, Tags: []task.TagName{validTag, algebraic.Zero[task.TagName]()}},
	}
	for i, q := range invalidQueries {
		err := q.Validate()
		if !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("invalidQueries[%d]: got err=%v, want ErrInvalidArgument", i, err)
		}
	}

	validQueries := []ports.TaskQuery{
		{
			States:   []task.TaskStateKind{task.StatePending, task.StateActive},
			Category: algebraic.Some(validCat),
			Tags:     []task.TagName{validTag},
			Order:    ports.TaskOrderQueueAsc,
		},
		{
			Uncategorized: true,
			Untagged:      true,
			Order:         ports.TaskOrderCompletedDesc,
		},
	}
	for i, q := range validQueries {
		if err := q.Validate(); err != nil {
			t.Fatalf("validQueries[%d].Validate() failed: %v", i, err)
		}
	}
}

func TestFetchOptionsCloneAndRedacted(t *testing.T) {
	proxyURL, err := option.ParseProxyOverride("http://u:p@127.0.0.1:8080")
	if err != nil {
		t.Fatalf("ParseProxyOverride: %v", err)
	}
	orig := ports.FetchOptions{
		Headers: map[string][]string{
			"Authorization": {"Bearer secret-token"},
			"X-Custom":      {"keep-me"},
		},
		UserAgent:            "Kakera/1.0",
		Referer:              "https://ref.example.com/page?token=refsecret",
		ProxyOverride:        algebraic.Some(proxyURL),
		ExpectedETag:         `"v1-abcdef"`,
		ExpectedLastModified: "Sun, 13 Dec 2026 00:00:00 GMT",
		ExpectedTotalLength:  4096,
	}

	cloned := orig.Clone()
	cloned.Headers["X-Custom"][0] = "mutated"
	cloned.ExpectedETag = `"v2-mutated"`
	cloned.ExpectedLastModified = "Mon, 14 Dec 2026 00:00:00 GMT"
	cloned.ExpectedTotalLength = 8192
	if orig.Headers["X-Custom"][0] != "keep-me" {
		t.Fatalf("FetchOptions.Clone() aliased header slice")
	}
	if orig.ExpectedETag != `"v1-abcdef"` || orig.ExpectedLastModified != "Sun, 13 Dec 2026 00:00:00 GMT" || orig.ExpectedTotalLength != 4096 {
		t.Fatalf("FetchOptions.Clone() mutated original validators")
	}
	preserved := orig.Clone()
	if preserved.ExpectedETag != orig.ExpectedETag || preserved.ExpectedLastModified != orig.ExpectedLastModified || preserved.ExpectedTotalLength != orig.ExpectedTotalLength {
		t.Fatalf("FetchOptions.Clone() did not preserve validators: got etag=%q lm=%q total=%d", preserved.ExpectedETag, preserved.ExpectedLastModified, preserved.ExpectedTotalLength)
	}

	red := orig.Redacted()
	if red.Headers["Authorization"][0] != "[REDACTED]" {
		t.Fatalf("Authorization header not redacted: %q", red.Headers["Authorization"][0])
	}
	if strings.Contains(red.Referer, "refsecret") {
		t.Fatalf("Referer secret not redacted: %q", red.Referer)
	}
	redProxy, ok := red.ProxyOverride.Get()
	if !ok {
		t.Fatalf("Redacted() dropped ProxyOverride")
	}
	redProxyURL, ok := redProxy.URL()
	if !ok || strings.Contains(redProxyURL, "u:p") || !strings.Contains(redProxyURL, "127.0.0.1:8080") {
		t.Fatalf("ProxyOverride credentials not redacted properly: %q", redProxyURL)
	}
	if red.ExpectedETag != orig.ExpectedETag || red.ExpectedLastModified != orig.ExpectedLastModified || red.ExpectedTotalLength != orig.ExpectedTotalLength {
		t.Fatalf("FetchOptions.Redacted() altered validators: got etag=%q lm=%q total=%d", red.ExpectedETag, red.ExpectedLastModified, red.ExpectedTotalLength)
	}
	if orig.Headers["Authorization"][0] != "Bearer secret-token" {
		t.Fatalf("FetchOptions.Redacted() mutated original headers")
	}
	if origPO, ok := orig.ProxyOverride.Get(); !ok {
		t.Fatalf("FetchOptions.Redacted() cleared original ProxyOverride")
	} else if origURL, _ := origPO.URL(); !strings.Contains(origURL, "u:p") {
		t.Fatalf("FetchOptions.Redacted() mutated original ProxyOverride")
	}

	directOpt := ports.FetchOptions{ProxyOverride: algebraic.Some(option.DirectProxyOverride())}.Redacted()
	if directPO, ok := directOpt.ProxyOverride.Get(); !ok || !directPO.IsDirect() {
		t.Fatalf("Redacted() did not preserve DirectProxyOverride: %+v", directOpt.ProxyOverride)
	}
	noneOpt := ports.FetchOptions{}.Redacted()
	if noneOpt.ProxyOverride.IsSome() {
		t.Fatalf("Redacted() turned None ProxyOverride into Some")
	}
}

func TestResolvedMetadataClone(t *testing.T) {
	dest, err := pathalg.ParseLocalRootedDestFor("dir/file.bin", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	orig := ports.ResolvedMetadata{
		Name:          "file.bin",
		TotalLength:   1024,
		Files:         []task.TaskFile{{Index: 0, RelPath: dest, Length: 1024, Selected: true}},
		ETag:          `"etag-v2"`,
		LastModified:  "Sun, 13 Dec 2026 00:00:00 GMT",
		AcceptRanges:  true,
		ResetProgress: true,
		MetaBlob:      []byte("torrent-bytes"),
	}
	cp := orig.Clone()
	if !cp.ResetProgress || !cp.AcceptRanges || cp.ETag != orig.ETag || cp.LastModified != orig.LastModified {
		t.Fatalf("ResolvedMetadata.Clone() did not preserve scalar fields: %+v", cp)
	}
	cp.ResetProgress = false
	cp.Files[0].Length = 9999
	cp.MetaBlob[0] = 'X'

	if !orig.ResetProgress || orig.Files[0].Length != 1024 || orig.MetaBlob[0] != 't' {
		t.Fatalf("ResolvedMetadata.Clone() aliased fields or slices")
	}
}

func TestHookEventValidateCloneAndRedacted(t *testing.T) {
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	dest, err := pathalg.ParseLocalRootedDestFor("movie.mkv", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	winDest, err := pathalg.ParseLocalRootedDestFor("movie.mkv", pathalg.LocalPathFlavorWindows)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(windows): %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	valid := ports.HookEvent{
		Hook:         fsm.HookError,
		TaskID:       task.TaskID(42),
		Name:         "movie.mkv",
		TargetDir:    dir,
		Files:        []task.TaskFile{{Index: 0, RelPath: dest, Length: 100, Selected: true}},
		ErrorKind:    task.ErrorNotFound,
		ErrorMessage: "failed fetching https://user:pw@dl.example.com/a?token=tok123",
		OccurredAt:   now,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid HookEvent failed validation: %v", err)
	}

	cp := valid.Clone()
	cp.Files[0].Length = 777
	if valid.Files[0].Length != 100 {
		t.Fatalf("HookEvent.Clone() aliased Files slice")
	}

	red := valid.Redacted()
	if strings.Contains(red.ErrorMessage, "pw") || strings.Contains(red.ErrorMessage, "tok123") {
		t.Fatalf("HookEvent.Redacted() leaked secret: %q", red.ErrorMessage)
	}
	if !strings.Contains(valid.ErrorMessage, "tok123") {
		t.Fatalf("HookEvent.Redacted() mutated original")
	}

	badHook := valid
	badHook.Hook = fsm.HookInvalid
	if !errors.Is(badHook.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for HookInvalid")
	}

	badTime := valid
	badTime.OccurredAt = time.Time{}
	if !errors.Is(badTime.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for zero OccurredAt")
	}

	errHookNone := valid
	errHookNone.ErrorKind = task.ErrorNone
	if !errors.Is(errHookNone.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for HookError with ErrorNone")
	}

	errHookInvalid := valid
	errHookInvalid.ErrorKind = task.ErrorKind(255)
	if !errors.Is(errHookInvalid.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for out-of-range ErrorKind")
	}

	completeHookWithErr := valid
	completeHookWithErr.Hook = fsm.HookComplete
	if !errors.Is(completeHookWithErr.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for non-error hook with concrete ErrorKind")
	}

	completeHookValid := valid
	completeHookValid.Hook = fsm.HookComplete
	completeHookValid.ErrorKind = task.ErrorNone
	if err := completeHookValid.Validate(); err != nil {
		t.Errorf("expected valid non-error hook with ErrorNone, got %v", err)
	}

	badFlavor := valid.Clone()
	badFlavor.Files[0].RelPath = winDest
	if !errors.Is(badFlavor.Validate(), ports.ErrFlavorMismatch) {
		t.Errorf("expected ErrFlavorMismatch for cross-flavor file, got %v", badFlavor.Validate())
	}

	assertHookEventTaxonomyValidateAndClone(t, valid)
}

func assertHookEventTaxonomyValidateAndClone(t *testing.T, base ports.HookEvent) {
	t.Helper()
	cat, err := task.ParseCategoryName("movies/4k")
	if err != nil {
		t.Fatal(err)
	}
	tag4k, err := task.ParseTagName("4k")
	if err != nil {
		t.Fatal(err)
	}
	tagHDR, err := task.ParseTagName("hdr")
	if err != nil {
		t.Fatal(err)
	}

	ev := base.Clone()
	ev.Category = algebraic.Some(cat)
	ev.Tags = []task.TagName{tag4k, tagHDR}
	if err := ev.Validate(); err != nil {
		t.Fatalf("HookEvent with taxonomy failed Validate: %v", err)
	}

	cp := ev.Clone()
	cp.Tags[0] = tagHDR
	if !ev.Tags[0].Equal(tag4k) {
		t.Fatal("HookEvent.Clone() aliased Tags slice")
	}

	badCat := ev.Clone()
	badCat.Category = algebraic.Some(algebraic.Zero[task.CategoryName]())
	if !errors.Is(badCat.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for zero Category, got %v", badCat.Validate())
	}

	badTag := ev.Clone()
	badTag.Tags = []task.TagName{algebraic.Zero[task.TagName]()}
	if !errors.Is(badTag.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for zero Tag, got %v", badTag.Validate())
	}

	dupTag := ev.Clone()
	dupTag.Tags = []task.TagName{tag4k, tag4k}
	if !errors.Is(dupTag.Validate(), ports.ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for duplicate Tag, got %v", dupTag.Validate())
	}

	tooMany := ev.Clone()
	tooMany.Tags = make([]task.TagName, task.MaxTagsPerTask+1)
	for i := range tooMany.Tags {
		tg, pErr := task.ParseTagName(fmt.Sprintf("tag-%03d", i))
		if pErr != nil {
			t.Fatal(pErr)
		}
		tooMany.Tags[i] = tg
	}
	if err := tooMany.Validate(); !errors.Is(err, ports.ErrInvalidArgument) || !errors.Is(err, task.ErrTooManyTags) {
		t.Errorf("expected ErrInvalidArgument+ErrTooManyTags for >64 tags, got %v", err)
	}
}

func TestPortsDirectiveContracts(t *testing.T) {
	typeDirs, ifaceMethodDirs := parsePortDirectives(t, "engine.go", "system.go", "localfs.go", "repo.go")

	assertHasDirectives(t, "type TrackerStatus", typeDirs["TrackerStatus"], "//kakera:failclosed")
	assertHasDirectives(t, "type ProxyKind", typeDirs["ProxyKind"], "//kakera:failclosed")
	assertHasDirectives(t, "type TaskOrder", typeDirs["TaskOrder"], "//kakera:failclosed")
	assertHasDirectives(t, "ScopedRootFS.WithRoot", ifaceMethodDirs["ScopedRootFS.WithRoot"],
		"//kakera:syncclosure", "//kakera:borrowed")
}

func TestTrackerStatusAndInfoRedaction(t *testing.T) {
	var zeroStatus ports.TrackerStatus
	if zeroStatus != ports.TrackerStatusInvalid || zeroStatus.IsValid() || zeroStatus.String() != "invalid" {
		t.Fatalf("zero TrackerStatus must be fail-closed invalid, got valid=%v str=%q", zeroStatus.IsValid(), zeroStatus.String())
	}
	if ports.TrackerStatus(99).IsValid() || ports.TrackerStatus(99).String() != "invalid" {
		t.Fatalf("out-of-range TrackerStatus must be fail-closed invalid")
	}

	wantNames := map[ports.TrackerStatus]string{
		ports.TrackerStatusDisabled:     "disabled",
		ports.TrackerStatusNotContacted: "not-contacted",
		ports.TrackerStatusWorking:      "working",
		ports.TrackerStatusUpdating:     "updating",
		ports.TrackerStatusNotWorking:   "not-working",
	}
	all := ports.AllTrackerStatuses()
	if len(all) != len(wantNames) {
		t.Fatalf("AllTrackerStatuses() len = %d, want %d", len(all), len(wantNames))
	}
	for _, st := range all {
		if !st.IsValid() || st.String() != wantNames[st] {
			t.Errorf("TrackerStatus(%d) unexpected: valid=%v str=%q", st, st.IsValid(), st.String())
		}
	}

	raw := ports.TrackerInfo{
		URL:             "https://user:pw@pt.example.com/0123456789abcdef0123456789abcdef/announce?passkey=secretkey999",
		Tier:            1,
		Status:          ports.TrackerStatusNotWorking,
		NumPeers:        4,
		NumSeeds:        -1,
		NumLeeches:      -1,
		NumDownloaded:   -1,
		Message:         "GET https://pt.example.com/announce?passkey=msgsecret888 failed: Authorization: Bearer jwtsecret777",
		AnnounceSuccess: false,
	}
	red := raw.Redacted()
	for _, secretStr := range []string{"user", "pw", "0123456789abcdef0123456789abcdef", "secretkey999"} {
		if strings.Contains(red.URL, secretStr) {
			t.Errorf("TrackerInfo.Redacted().URL leaked %q in %q", secretStr, red.URL)
		}
	}
	for _, secretStr := range []string{"msgsecret888", "jwtsecret777"} {
		if strings.Contains(red.Message, secretStr) {
			t.Errorf("TrackerInfo.Redacted().Message leaked %q in %q", secretStr, red.Message)
		}
	}
	if !strings.Contains(raw.URL, "secretkey999") || !strings.Contains(raw.Message, "msgsecret888") {
		t.Fatalf("TrackerInfo.Redacted() must not mutate original")
	}
}

func parsePortDirectives(t *testing.T, files ...string) (map[string][]string, map[string][]string) {
	t.Helper()
	fset := token.NewFileSet()
	typeDirs := make(map[string][]string)
	methodDirs := make(map[string][]string)
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		collectFileDirectives(f, typeDirs, methodDirs)
	}
	return typeDirs, methodDirs
}

func collectFileDirectives(f *ast.File, typeDirs, methodDirs map[string][]string) {
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok {
				collectTypeSpecDirectives(gd, ts, typeDirs, methodDirs)
			}
		}
	}
}

func collectTypeSpecDirectives(gd *ast.GenDecl, ts *ast.TypeSpec, typeDirs, methodDirs map[string][]string) {
	if ts.Name == nil {
		return
	}
	doc := ts.Doc
	if doc == nil && len(gd.Specs) == 1 {
		doc = gd.Doc
	}
	typeDirs[ts.Name.Name] = extractKakeraDirectives(doc)
	iface, ok := ts.Type.(*ast.InterfaceType)
	if !ok || iface.Methods == nil {
		return
	}
	for _, m := range iface.Methods.List {
		if len(m.Names) > 0 {
			methodDirs[ts.Name.Name+"."+m.Names[0].Name] = extractKakeraDirectives(m.Doc)
		}
	}
}

func extractKakeraDirectives(cg *ast.CommentGroup) []string {
	if cg == nil {
		return nil
	}
	var out []string
	for _, c := range cg.List {
		if strings.HasPrefix(c.Text, "//kakera:") {
			out = append(out, strings.TrimSpace(c.Text))
		}
	}
	return out
}

func assertHasDirectives(t *testing.T, target string, got []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Fatalf("%s missing directive %s (got %v)", target, w, got)
		}
	}
}
