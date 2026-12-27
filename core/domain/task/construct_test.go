package task_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
)

func TestValidateRawURI(t *testing.T) {
	for _, valid := range []string{
		"https://example.com/file.iso",
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=my file",
		"s3://bucket/key",
	} {
		if err := task.ValidateRawURI(valid); err != nil {
			t.Fatalf("ValidateRawURI(%q) = %v, want nil", valid, err)
		}
	}
	for _, bad := range []string{
		"",
		"   ",
		" https://example.com/a",
		"https://example.com/a ",
		"https://example.com/a\nb",
		"https://example.com/a\rb",
		"https://example.com/a\x00b",
	} {
		if err := task.ValidateRawURI(bad); !errors.Is(err, task.ErrInvalidURI) {
			t.Fatalf("ValidateRawURI(%q) = %v, want ErrInvalidURI", bad, err)
		}
	}
}

func TestClassifyAndSelectProtocolForURIs(t *testing.T) {
	cases := []struct {
		uri   string
		proto task.Protocol
	}{
		{"hls+https://cdn.example.com/live/stream", task.ProtocolHLS},
		{"hls+http://cdn.example.com/live/stream", task.ProtocolHLS},
		{"https://cdn.example.com/video/index.M3U8?token=abc", task.ProtocolHLS},
		{"dash+https://cdn.example.com/live/manifest", task.ProtocolDASH},
		{"dash+http://cdn.example.com/live/manifest", task.ProtocolDASH},
		{"https://cdn.example.com/video/manifest.MPD?token=abc", task.ProtocolDASH},
		{"http://example.com/archive.tar.gz", task.ProtocolHTTP},
		{"https://[::1]:8443/archive.tar.gz", task.ProtocolHTTP},
		{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", task.ProtocolBitTorrent},
		{"ftp://files.example.com/pub/file.bin", task.ProtocolFTP},
		{"ftps://user:pass@files.example.com/pub/file.bin", task.ProtocolFTP},
		{"sftp://user@host.example.com:22/path/file.bin", task.ProtocolSFTP},
		{"webdav://dav.example.com/share/file.bin", task.ProtocolWebDAV},
		{"webdavs://dav.example.com/share/file.bin", task.ProtocolWebDAV},
		{"s3://my-bucket/dir/object.bin", task.ProtocolS3},
	}
	for _, tc := range cases {
		got, ok := task.ClassifyURIProtocol(tc.uri)
		if !ok || got != tc.proto {
			t.Fatalf("ClassifyURIProtocol(%q) = (%v, %v), want (%v, true)", tc.uri, got, ok, tc.proto)
		}
		if !task.ProtocolCanHandleURI(tc.proto, tc.uri) {
			t.Fatalf("ProtocolCanHandleURI(%v, %q) = false, want true", tc.proto, tc.uri)
		}
		sel, err := task.SelectProtocolForURIs([]string{tc.uri})
		if err != nil || sel != tc.proto {
			t.Fatalf("SelectProtocolForURIs(%q) = (%v, %v), want (%v, nil)", tc.uri, sel, err, tc.proto)
		}
	}

	// HLS and DASH take precedence over HTTP and are rejected by HTTP handler.
	if task.ProtocolCanHandleURI(task.ProtocolHTTP, "https://cdn.example.com/a.m3u8") {
		t.Fatal("HTTP must not claim .m3u8 HLS URI")
	}
	if task.ProtocolCanHandleURI(task.ProtocolHTTP, "https://cdn.example.com/a.mpd") {
		t.Fatal("HTTP must not claim .mpd DASH URI")
	}
	if task.ProtocolCanHandleURI(task.ProtocolInvalid, "https://example.com/a") {
		t.Fatal("ProtocolInvalid must not handle any URI")
	}

	// Multi-mirror same protocol succeeds.
	proto, err := task.SelectProtocolForURIs([]string{
		"https://m1.example.com/a.iso",
		"http://m2.example.com/a.iso",
	})
	if err != nil || proto != task.ProtocolHTTP {
		t.Fatalf("same-protocol mirrors = (%v, %v), want (HTTP, nil)", proto, err)
	}

	// Mixed protocol rejected.
	if _, err := task.SelectProtocolForURIs([]string{
		"https://m1.example.com/a.iso",
		"ftp://m2.example.com/a.iso",
	}); !errors.Is(err, task.ErrInvalidURI) {
		t.Fatalf("mixed protocols err = %v, want ErrInvalidURI", err)
	}
	if _, err := task.SelectProtocolForURIs([]string{
		"https://m1.example.com/a.iso",
		"https://m2.example.com/live.m3u8",
	}); !errors.Is(err, task.ErrInvalidURI) {
		t.Fatalf("http+hls mixed err = %v, want ErrInvalidURI", err)
	}

	// Empty and invalid URIs rejected.
	if _, err := task.SelectProtocolForURIs(nil); !errors.Is(err, task.ErrInvalidURI) {
		t.Fatalf("empty uris err = %v, want ErrInvalidURI", err)
	}
	if _, err := task.SelectProtocolForURIs([]string{" https://example.com/a"}); !errors.Is(err, task.ErrInvalidURI) {
		t.Fatalf("untrimmed uri err = %v, want ErrInvalidURI", err)
	}

	// Unsupported protocol redacts secrets from URL in error message.
	_, err = task.SelectProtocolForURIs([]string{"gopher://alice:supersecret@example.com/x?token=tok999"})
	if !errors.Is(err, task.ErrUnsupportedProtocol) {
		t.Fatalf("unsupported protocol err = %v, want ErrUnsupportedProtocol", err)
	}
	if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "tok999") {
		t.Fatalf("ErrUnsupportedProtocol leaked credentials: %q", err.Error())
	}
}

func TestResolveTaskDirs(t *testing.T) {
	defaultTarget, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	defaultTemp, err := pathalg.ParseLocalDirFor("/tmp/dl", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	winTarget, err := pathalg.ParseLocalDirFor(`C:\Downloads`, pathalg.LocalPathFlavorWindows)
	if err != nil {
		t.Fatal(err)
	}

	// Default fallback.
	gotDirs, err := task.ResolveTaskDirs(option.EffectiveTaskOptions{}, defaultTarget, algebraic.Some(defaultTemp), pathalg.LocalPathFlavorPOSIX)
	if dt, ok := gotDirs.TempDir.Get(); err != nil || gotDirs.TargetDir != defaultTarget || !ok || dt != defaultTemp {
		t.Fatalf("default fallback = (%+v, %v)", gotDirs, err)
	}

	// Task overrides target and temp dirs.
	eff := option.EffectiveTaskOptions{
		Dir:     algebraic.Some("/custom/target"),
		TempDir: algebraic.Some("/custom/temp"),
	}
	gotDirs, err = task.ResolveTaskDirs(eff, defaultTarget, algebraic.Some(defaultTemp), pathalg.LocalPathFlavorPOSIX)
	if dt, ok := gotDirs.TempDir.Get(); err != nil || gotDirs.TargetDir.Raw() != "/custom/target" || !ok || dt.Raw() != "/custom/temp" {
		t.Fatalf("override = (%+v, %v)", gotDirs, err)
	}

	// Missing both eff.Dir and defaultTarget fails closed.
	var zeroDir pathalg.LocalDir
	if _, err := task.ResolveTaskDirs(option.EffectiveTaskOptions{}, zeroDir, algebraic.None[pathalg.LocalDir](), pathalg.LocalPathFlavorPOSIX); !errors.Is(err, pathalg.ErrInvalidDir) {
		t.Fatalf("missing target dir err = %v, want ErrInvalidDir", err)
	}

	// Flavor mismatch fails closed.
	if _, err := task.ResolveTaskDirs(option.EffectiveTaskOptions{}, winTarget, algebraic.None[pathalg.LocalDir](), pathalg.LocalPathFlavorPOSIX); !errors.Is(err, pathalg.ErrInvalidFlavor) {
		t.Fatalf("flavor mismatch err = %v, want ErrInvalidFlavor", err)
	}
	if _, err := task.ResolveTaskDirs(option.EffectiveTaskOptions{}, defaultTarget, algebraic.Some(winTarget), pathalg.LocalPathFlavorPOSIX); !errors.Is(err, pathalg.ErrInvalidFlavor) {
		t.Fatalf("temp flavor mismatch err = %v, want ErrInvalidFlavor", err)
	}
	if _, err := task.ResolveTaskDirs(option.EffectiveTaskOptions{}, defaultTarget, algebraic.None[pathalg.LocalDir](), pathalg.LocalPathFlavorInvalid); !errors.Is(err, pathalg.ErrInvalidFlavor) {
		t.Fatalf("invalid flavor err = %v, want ErrInvalidFlavor", err)
	}
}

func TestValidateOutputPathAndDeriveInitialName(t *testing.T) {
	dest, err := task.ValidateOutputPath("sub/file.iso", ".part", pathalg.LocalPathFlavorPOSIX)
	if err != nil || dest.Base() != "file.iso" {
		t.Fatalf("ValidateOutputPath = (%v, %v)", dest, err)
	}

	// Exceeding MaxComponentBytes after appending .part suffix fails closed.
	tooLong := strings.Repeat("a", pathalg.MaxComponentBytes-2)
	if _, err := task.ValidateOutputPath(tooLong, ".part", pathalg.LocalPathFlavorPOSIX); !errors.Is(err, pathalg.ErrInvalidSuffix) {
		t.Fatalf("part suffix overflow err = %v, want ErrInvalidSuffix", err)
	}

	// DeriveInitialName precedence: explicit -> out -> URL path base (sanitized + part-budgeted).
	if got := task.DeriveInitialName("explicit.bin", algebraic.Some("sub/out.bin"), []string{"https://example.com/url.bin"}, pathalg.LocalPathFlavorPOSIX, ".part"); got != "explicit.bin" {
		t.Fatalf("explicit precedence = %q", got)
	}
	if got := task.DeriveInitialName("", algebraic.Some("sub/out.bin"), []string{"https://example.com/url.bin"}, pathalg.LocalPathFlavorPOSIX, ".part"); got != "out.bin" {
		t.Fatalf("out precedence = %q", got)
	}
	longURLName := strings.Repeat("x", pathalg.MaxComponentBytes+20) + ".iso"
	got := task.DeriveInitialName("", algebraic.None[string](), []string{"https://example.com/dir/" + longURLName}, pathalg.LocalPathFlavorPOSIX, ".part")
	if got == "" || len(got) > pathalg.MaxComponentBytes-len(".part") || !strings.HasSuffix(got, ".iso") {
		t.Fatalf("sanitized URL name = %q (len %d)", got, len(got))
	}
}

func TestBuildInitialURITask(t *testing.T) {
	defaultTarget, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := task.ParseCategoryName("movies")
	if err != nil {
		t.Fatal(err)
	}
	tagZ, err := task.ParseTagName("zeta")
	if err != nil {
		t.Fatal(err)
	}
	tagA, err := task.ParseTagName("alpha")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Magnet task: auto-extracts InfoHash, deduplicates/sorts tags, respects Paused=true, passes Validate().
	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=ubuntu.iso"
	inURIs := []string{magnet}
	inTags := []task.TagName{tagZ, tagA, tagZ}
	built, err := task.BuildInitialURITask(task.InitialURITaskSpec{
		ID:               task.TaskID(101),
		Protocol:         task.ProtocolBitTorrent,
		QueueOrder:       7,
		URIs:             inURIs,
		Category:         algebraic.Some(cat),
		GlobalOptions:    option.DefaultGlobalOptions(),
		Tags:             inTags,
		DefaultTargetDir: defaultTarget,
		Flavor:           pathalg.LocalPathFlavorPOSIX,
		PartSuffix:       ".part",
		Paused:           true,
		Now:              now,
	})
	if err != nil {
		t.Fatalf("BuildInitialURITask(magnet): %v", err)
	}
	if err := built.Validate(); err != nil {
		t.Fatalf("built.Validate(): %v", err)
	}
	if built.State != task.StatePaused || built.FinalizingPhase != task.FinalizingPhaseNone || built.ErrorKind != task.ErrorNone {
		t.Fatalf("unexpected state/phase/err: %v / %v / %v", built.State, built.FinalizingPhase, built.ErrorKind)
	}
	ih, ok := built.InfoHash.Get()
	if !ok || ih.String() != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("auto-extracted InfoHash = (%v, %v)", ih, ok)
	}
	if !slices.Equal(built.Tags, []task.TagName{tagA, tagZ}) {
		t.Fatalf("normalized tags = %v, want [alpha zeta]", built.Tags)
	}
	inURIs[0] = "mutated"
	if built.URIs[0] != magnet {
		t.Fatal("BuildInitialURITask aliased input URIs")
	}

	// HTTP pending task with Out override.
	httpTask, err := task.BuildInitialURITask(task.InitialURITaskSpec{
		ID:               task.TaskID(102),
		Protocol:         task.ProtocolHTTP,
		QueueOrder:       8,
		URIs:             []string{"https://example.com/archive.tar.gz"},
		Options:          option.TaskOptions{Out: algebraic.Some("sub/renamed.tar.gz")},
		GlobalOptions:    option.DefaultGlobalOptions(),
		DefaultTargetDir: defaultTarget,
		Flavor:           pathalg.LocalPathFlavorPOSIX,
		PartSuffix:       ".part",
		Paused:           false,
		Now:              now,
	})
	if err != nil {
		t.Fatalf("BuildInitialURITask(http): %v", err)
	}
	if httpTask.State != task.StatePending || httpTask.Name != "renamed.tar.gz" {
		t.Fatalf("httpTask state=%v name=%q, want Pending/renamed.tar.gz", httpTask.State, httpTask.Name)
	}

	// Reject invalid ID / protocol / Out suffix overflow.
	if _, err := task.BuildInitialURITask(task.InitialURITaskSpec{
		ID:               0,
		Protocol:         task.ProtocolHTTP,
		URIs:             []string{"https://example.com/a.bin"},
		GlobalOptions:    option.DefaultGlobalOptions(),
		DefaultTargetDir: defaultTarget,
		Flavor:           pathalg.LocalPathFlavorPOSIX,
		PartSuffix:       ".part",
		Now:              now,
	}); !errors.Is(err, task.ErrInvalidTaskID) {
		t.Fatalf("invalid TaskID err = %v, want ErrInvalidTaskID", err)
	}
}
