package automation_test

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
)

type testEnvMap map[string]string

func (m testEnvMap) LookupEnv(key string) (string, bool) {
	v, ok := m[key]
	return v, ok
}

func (m testEnvMap) Environ() []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

type testHTTPProvider struct {
	client *http.Client
}

func (p *testHTTPProvider) SubscriptionHTTPClient(timeout time.Duration) *http.Client {
	if p.client != nil {
		c := *p.client
		c.Timeout = timeout
		return &c
	}
	return &http.Client{Timeout: timeout}
}

func (p *testHTTPProvider) FetchTorrentMeta(context.Context, string, string, int64, time.Duration) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func TestEvaluatePathRewriteLocator(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcRoot := filepath.Join(base, "dl")
	srcSub := filepath.Join(srcRoot, "movies")
	dstRoot := filepath.Join(base, "data")
	dstSub := filepath.Join(dstRoot, "movies")
	dstCat := filepath.Join(dstRoot, "by-cat", "films")
	outside := filepath.Join(base, "outside")

	data := makePatternBytes(20<<10, 9)
	mustWriteFile(t, filepath.Join(dstSub, "film.mkv"), data)
	mustWriteFile(t, filepath.Join(outside, "film.mkv"), data)

	tk := makeBTTaskFromSpecs(t, 10, srcSub, "film.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"film.mkv"}, Data: data}}, []bool{true})
	cat, err := task.ParseCategoryName("films")
	if err != nil {
		t.Fatal(err)
	}
	tk.Category = algebraic.Some(cat)

	rule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "rewrite-test",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcRoot}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:         automation.RelocateLocatorPathRewrite,
			FromPrefix:   srcRoot,
			ToPrefix:     dstRoot,
			MatchRegex:   `^` + strings.ReplaceAll(srcRoot, `\`, `\\`) + `/(.+)$`,
			Replace:      dstRoot + `/by-cat/{{task.category}}`,
			Dirs:         []string{outside, dstCat, dstRoot + "/../outside"},
			AllowedRoots: []string{dstRoot},
		}},
	}, rfs.LocalPathFlavor(), nil)
	if err != nil {
		t.Fatalf("CompileRelocateRule: %v", err)
	}
	res := automation.EvaluateRelocateLocator(context.Background(), rfs, nil, rule, 0, tk, nil)
	if res.Err != nil {
		t.Fatalf("EvaluateRelocateLocator err: %v", res.Err)
	}
	if len(res.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(res.VerifiedDirs[0], dstSub) {
		t.Fatalf("expected unique rewrite match %q, got %v (traces=%+v)", dstSub, res.VerifiedDirs, res.VerifiedTraces)
	}
	// Outside and traversal candidates must NOT appear in Mapped/CandidateDirs.
	for _, c := range res.CandidateDirs {
		if automation.SameRelocateLocalDir(c, outside) {
			t.Fatalf("outside dir %q leaked past allowed_roots confinement", outside)
		}
	}
}

func TestEvaluateHTTPJSONLocator_PassCacheAndOfflineSample(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	dataRoot := filepath.Join(base, "data")
	dirA := filepath.Join(dataRoot, "movies", "Alpha")
	dirB := filepath.Join(dataRoot, "movies", "Beta")

	dataA := makePatternBytes(18<<10, 1)
	dataB := makePatternBytes(18<<10, 2)
	mustWriteFile(t, filepath.Join(dirA, "alpha.mkv"), dataA)
	mustWriteFile(t, filepath.Join(dirB, "beta.mkv"), dataB)

	tkA := makeBTTaskFromSpecs(t, 11, srcDir, "alpha.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"alpha.mkv"}, Data: dataA}}, []bool{true})
	tkB := makeBTTaskFromSpecs(t, 12, srcDir, "beta.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"beta.mkv"}, Data: dataB}}, []bool{true})

	var hits atomic.Int32
	payload := `{"code":200,"data":[{"name":"transfer alpha.mkv to [/virtual](/movies/Alpha/alpha.mkv)","error":""},{"name":"transfer beta.mkv to [/virtual](/movies/Beta/beta.mkv)","error":""}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "tok-pass-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	env := testEnvMap{"KAKERA_RELOCATE_SECRET_PASS": "tok-pass-secret"}
	rule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "http-pass",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:      automation.RelocateLocatorHTTPJSON,
			Scope:     automation.RelocateHTTPScopePass,
			URL:       srv.URL + "/api/done",
			HeaderEnv: map[string]string{"Authorization": "KAKERA_RELOCATE_SECRET_PASS"},
			ExtractSpec: &automation.RelocateJSONExtractSpec{
				OKPath:         "code",
				OKEquals:       200,
				ItemsPath:      "data",
				SkipIfNonEmpty: []string{"error"},
				Extract: []automation.RelocateJSONExtractEntry{{
					Path:            "name",
					Regex:           `.* to \[([^\]]+)\]\((.+)\)$`,
					Template:        "${1}",
					SubpathTemplate: "${2}",
					EmitBaseAlso:    true,
				}},
			},
			PathMaps: []automation.RelocatePathMap{{From: "/virtual", To: dataRoot}},
		}},
	}, rfs.LocalPathFlavor(), env)
	if err != nil {
		t.Fatalf("CompileRelocateRule: %v", err)
	}

	cache := automation.NewRelocateLocatorPassCache(automation.RelocatePassOptions{})
	hp := &testHTTPProvider{client: srv.Client()}
	resA := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, rule, 0, tkA, cache)
	resB := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, rule, 0, tkB, cache)
	if resA.Err != nil || resB.Err != nil {
		t.Fatalf("pass HTTP errors: A=%v B=%v", resA.Err, resB.Err)
	}
	if hits.Load() != 1 {
		t.Fatalf("pass-scoped HTTP server expected exactly 1 hit for 2 tasks, got %d", hits.Load())
	}
	if len(resA.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(resA.VerifiedDirs[0], dirA) {
		t.Fatalf("task A expected %q, got %v", dirA, resA.VerifiedDirs)
	}
	if len(resB.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(resB.VerifiedDirs[0], dirB) {
		t.Fatalf("task B expected %q, got %v", dirB, resB.VerifiedDirs)
	}

	// Offline sample_response works with nil httpProvider and zero network hits!
	sampleCache := automation.NewRelocateLocatorPassCache(automation.RelocatePassOptions{
		SampleResponse:    []byte(payload),
		HasSampleResponse: true,
	})
	resOffline := automation.EvaluateRelocateLocator(context.Background(), rfs, nil, rule, 0, tkA, sampleCache)
	if resOffline.Err != nil || len(resOffline.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(resOffline.VerifiedDirs[0], dirA) {
		t.Fatalf("offline sample_response failed: %+v", resOffline)
	}
}

func TestEvaluateHTTPJSONLocator_TaskScopePOSTCapRedirectsAndSecretScrub(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	dataRoot := filepath.Join(base, "data")
	targetDir := filepath.Join(dataRoot, "imported")

	data := makePatternBytes(18<<10, 5)
	mustWriteFile(t, filepath.Join(targetDir, "item.mkv"), data)
	ih, err := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	tk := makeBTTaskFromSpecs(t, 13, srcDir, "item.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"item.mkv"}, Data: data}}, []bool{true})
	tk.InfoHash = algebraic.Some(ih)

	// 1. Task-scoped POST with body_json, query_env, and max_requests_per_pass=1 cap.
	var gotBody map[string]any
	var gotAPIKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		gotAPIKey = r.URL.Query().Get("apikey")
		bodyBytes, _ := io.ReadAll(r.Body)
		_ = jsonv2.Unmarshal(bodyBytes, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"dest":%q}`, filepath.Join(targetDir, "item.mkv"))
	}))
	defer srv.Close()

	env := testEnvMap{
		"KAKERA_RELOCATE_SECRET_QKEY": "ultra-secret-query-999",
		"KAKERA_RELOCATE_SECRET_AUTH": "Bearer ultra-secret-header-888",
	}
	rule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "http-task-post",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:               automation.RelocateLocatorHTTPJSON,
			Scope:              automation.RelocateHTTPScopeTask,
			Method:             "POST",
			URL:                srv.URL + "/lookup",
			QueryEnv:           map[string]string{"apikey": "KAKERA_RELOCATE_SECRET_QKEY"},
			HeaderEnv:          map[string]string{"Authorization": "KAKERA_RELOCATE_SECRET_AUTH"},
			BodyJSON:           map[string]any{"hash": "{{task.info_hash_upper}}"},
			MaxRequestsPerPass: 1,
			ExtractSpec:        &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots:       []string{dataRoot},
		}},
	}, rfs.LocalPathFlavor(), env)
	if err != nil {
		t.Fatalf("CompileRelocateRule: %v", err)
	}
	cache := automation.NewRelocateLocatorPassCache(automation.RelocatePassOptions{})
	hp := &testHTTPProvider{client: srv.Client()}
	res := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, rule, 0, tk, cache)
	if res.Err != nil || len(res.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(res.VerifiedDirs[0], targetDir) {
		t.Fatalf("task POST failed: %+v", res)
	}
	if gotAPIKey != "ultra-secret-query-999" || gotBody["hash"] != "0123456789ABCDEF0123456789ABCDEF01234567" {
		t.Fatalf("unexpected POST request details: apikey=%q body=%#v", gotAPIKey, gotBody)
	}
	// Second task in same pass exceeds max_requests_per_pass=1.
	resCap := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, rule, 0, tk, cache)
	if !errors.Is(resCap.Err, automation.ErrConflict) {
		t.Fatalf("expected ErrConflict on max_requests_per_pass cap, got %v", resCap.Err)
	}

	// 2. Redirect rejection (allow_redirects=false) & cross-origin sensitive + header_env stripping (allow_redirects=true).
	var destAuth, destCustomSecret, destCustom string
	destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destAuth = r.Header.Get("Authorization")
		destCustomSecret = r.Header.Get("X-Vendor-Secret")
		destCustom = r.Header.Get("X-Custom")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"dest":%q}`, targetDir)
	}))
	defer destSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destSrv.URL+"/final", http.StatusFound)
	}))
	defer redirSrv.Close()

	noRedirRule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "no-redir",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:           automation.RelocateLocatorHTTPJSON,
			URL:            redirSrv.URL + "/start",
			AllowRedirects: false,
			ExtractSpec:    &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots:   []string{dataRoot},
		}},
	}, rfs.LocalPathFlavor(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := automation.EvaluateRelocateLocator(context.Background(), rfs, &testHTTPProvider{client: redirSrv.Client()}, noRedirRule, 0, tk, nil); res.Err == nil {
		t.Fatal("expected redirect rejection when allow_redirects=false")
	}

	allowRedirRule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "allow-redir",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:           automation.RelocateLocatorHTTPJSON,
			URL:            redirSrv.URL + "/start",
			Headers:        map[string]string{"X-Custom": "keep-me"},
			HeaderEnv:      map[string]string{"Authorization": "KAKERA_RELOCATE_SECRET_AUTH", "X-Vendor-Secret": "KAKERA_RELOCATE_SECRET_QKEY"},
			AllowRedirects: true,
			ExtractSpec:    &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots:   []string{dataRoot},
		}},
	}, rfs.LocalPathFlavor(), env)
	if err != nil {
		t.Fatal(err)
	}
	resRedir := automation.EvaluateRelocateLocator(context.Background(), rfs, &testHTTPProvider{client: redirSrv.Client()}, allowRedirRule, 0, tk, nil)
	if resRedir.Err != nil || len(resRedir.VerifiedDirs) != 1 {
		t.Fatalf("cross-origin redirect with allow_redirects=true failed: %+v", resRedir)
	}
	if destAuth != "" || destCustomSecret != "" || destCustom != "keep-me" {
		t.Fatalf("expected Authorization & custom header_env stripped on cross-origin redirect and X-Custom kept, got auth=%q vendor=%q custom=%q", destAuth, destCustomSecret, destCustom)
	}

	// 3. Secret scrubbing on transport error.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()
	errRule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "secret-scrub",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:         automation.RelocateLocatorHTTPJSON,
			URL:          closedURL + "/fail",
			QueryEnv:     map[string]string{"apikey": "KAKERA_RELOCATE_SECRET_QKEY"},
			HeaderEnv:    map[string]string{"Authorization": "KAKERA_RELOCATE_SECRET_AUTH"},
			ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots: []string{dataRoot},
		}},
	}, rfs.LocalPathFlavor(), env)
	if err != nil {
		t.Fatal(err)
	}
	resErr := automation.EvaluateRelocateLocator(context.Background(), rfs, &testHTTPProvider{}, errRule, 0, tk, nil)
	if resErr.Err == nil {
		t.Fatal("expected transport error against closed server")
	}
	if strings.Contains(resErr.Err.Error(), "ultra-secret-query-999") || strings.Contains(resErr.Err.Error(), "ultra-secret-header-888") {
		t.Fatalf("secret leaked in error message: %s", resErr.Err.Error())
	}
}

func TestEvaluateFileJSONLocator_JSONNDJSONAndSymlinkRejection(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	dataRoot := filepath.Join(base, "data")
	destDir := filepath.Join(dataRoot, "movies", "Dune")
	data := makePatternBytes(18<<10, 4)
	mustWriteFile(t, filepath.Join(destDir, "dune.mkv"), data)

	tk := makeBTTaskFromSpecs(t, 14, srcDir, "dune.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"dune.mkv"}, Data: data}}, []bool{true})

	// NDJSON transfer log with blank line and malformed line.
	logPath := filepath.Join(base, "logs", "sync.jsonl")
	logContent := strings.Join([]string{
		"",
		"{bad json line",
		fmt.Sprintf(`{"level":"info","msg":"Copied (new)","object":%q}`, filepath.Join(destDir, "dune.mkv")),
	}, "\n")
	mustWriteFile(t, logPath, []byte(logContent))

	rule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "file-ndjson",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:   automation.RelocateLocatorFileJSON,
			Path:   logPath,
			Format: automation.RelocateFileFormatNDJSON,
			ExtractSpec: &automation.RelocateJSONExtractSpec{
				RequireEquals: map[string]any{"msg": "Copied (new)"},
				Extract:       []automation.RelocateJSONExtractEntry{{Path: "object"}},
			},
			AllowedRoots: []string{dataRoot},
		}},
	}, rfs.LocalPathFlavor(), nil)
	if err != nil {
		t.Fatalf("CompileRelocateRule: %v", err)
	}
	cache := automation.NewRelocateLocatorPassCache(automation.RelocatePassOptions{})
	res := automation.EvaluateRelocateLocator(context.Background(), rfs, nil, rule, 0, tk, cache)
	if res.Err != nil || len(res.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(res.VerifiedDirs[0], destDir) {
		t.Fatalf("file_json NDJSON failed: %+v", res)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("expected 1 parse warning for malformed line, got %v", res.Warnings)
	}

	// Single JSON format + max_bytes enforcement (ErrFileTooLarge).
	jsonPath := filepath.Join(base, "logs", "manifest.json")
	mustWriteFile(t, jsonPath, []byte(fmt.Sprintf(`{"items":[{"dest":%q}]}`, destDir)))
	jsonRule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
		ID:    "file-json",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:         automation.RelocateLocatorFileJSON,
			Path:         jsonPath,
			Format:       automation.RelocateFileFormatJSON,
			MaxBytes:     16,
			ExtractSpec:  &automation.RelocateJSONExtractSpec{ItemsPath: "items", Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots: []string{dataRoot},
		}},
	}, rfs.LocalPathFlavor(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resBig := automation.EvaluateRelocateLocator(context.Background(), rfs, nil, jsonRule, 0, tk, nil); !errors.Is(resBig.Err, automation.ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge when file exceeds max_bytes, got %v", resBig.Err)
	}

	// Symlink manifest must be rejected fail-closed.
	if runtime.GOOS != "windows" {
		symLog := filepath.Join(base, "logs", "sym.jsonl")
		if err := os.Symlink(logPath, symLog); err != nil {
			t.Fatal(err)
		}
		symRule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
			ID:    "file-sym",
			Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
			Locators: []automation.RelocateLocatorConfig{{
				Type:         automation.RelocateLocatorFileJSON,
				Path:         symLog,
				Format:       automation.RelocateFileFormatNDJSON,
				ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "object"}}},
				AllowedRoots: []string{dataRoot},
			}},
		}, rfs.LocalPathFlavor(), nil)
		if err != nil {
			t.Fatal(err)
		}
		resSym := automation.EvaluateRelocateLocator(context.Background(), rfs, nil, symRule, 0, tk, nil)
		if !errors.Is(resSym.Err, ports.ErrPathEscape) {
			t.Fatalf("expected ErrPathEscape on symlink manifest, got %v", resSym.Err)
		}
	}
}

type countingReadDirFS struct {
	fs.FS
	mu     sync.Mutex
	counts map[string]int
}

func (c *countingReadDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	c.mu.Lock()
	c.counts[name]++
	c.mu.Unlock()
	return fs.ReadDir(c.FS, name)
}

func (c *countingReadDirFS) Lstat(name string) (fs.FileInfo, error) {
	type lstatFS interface {
		Lstat(name string) (fs.FileInfo, error)
	}
	return c.FS.(lstatFS).Lstat(name)
}

type countingRelocateFS struct {
	*realRelocateFS
	counts map[string]int
}

func (c *countingRelocateFS) OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error) {
	rofs, closer, err := osfs.OpenReadOnlyFS(dir)
	if err != nil {
		return nil, nil, err
	}
	return &countingReadDirFS{FS: rofs, counts: c.counts}, closer, nil
}

func TestScanRootsMultiTask_SinglePassIgnoreDepthPermissionAndAmbiguity(t *testing.T) {
	defer goleak.VerifyNone(t)
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	scanRoot := filepath.Join(base, "nas")

	// Task A: unique in nas/movies/A, plus duplicate inside ignored @eaDir (must be ignored) and beyond max_depth (depth 4 > 2).
	dataA := makePatternBytes(18<<10, 11)
	dirA := filepath.Join(scanRoot, "movies", "A")
	mustWriteFile(t, filepath.Join(dirA, "a.mkv"), dataA)
	mustWriteFile(t, filepath.Join(scanRoot, "@eaDir", "A", "a.mkv"), dataA)
	mustWriteFile(t, filepath.Join(scanRoot, "d1", "d2", "d3", "a.mkv"), dataA)

	// Task B: unique in nas/tv/B, plus symlink dir nas/link_to_B -> nas/tv/B (must be skipped, no ambiguity!).
	dataB := makePatternBytes(18<<10, 12)
	dirB := filepath.Join(scanRoot, "tv", "B")
	mustWriteFile(t, filepath.Join(dirB, "b.mkv"), dataB)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(dirB, filepath.Join(scanRoot, "link_to_B")); err != nil {
			t.Fatal(err)
		}
	}

	// Task C: two genuine copies -> ambiguous (len(VerifiedDirs) == 2).
	dataC := makePatternBytes(18<<10, 13)
	mustWriteFile(t, filepath.Join(scanRoot, "music", "C1", "c.flac"), dataC)
	mustWriteFile(t, filepath.Join(scanRoot, "music", "C2", "c.flac"), dataC)

	tkA := makeBTTaskFromSpecs(t, 21, srcDir, "a.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"a.mkv"}, Data: dataA}}, []bool{true})
	tkB := makeBTTaskFromSpecs(t, 22, srcDir, "b.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"b.mkv"}, Data: dataB}}, []bool{true})
	tkC := makeBTTaskFromSpecs(t, 23, srcDir, "c.flac", 16<<10, []testTorrentFileSpec{{Path: []string{"c.flac"}, Data: dataC}}, []bool{true})

	cfs := &countingRelocateFS{realRelocateFS: newRealRelocateFS(), counts: make(map[string]int)}
	outcomes, warnings, err := automation.ScanRootsMultiTask(
		context.Background(),
		cfs,
		[]string{scanRoot},
		2,
		[]string{"@eaDir", ".git"},
		[]automation.RelocateScanTask{
			{Task: tkA, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcDir}},
			{Task: tkB, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcDir}},
			{Task: tkC, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcDir}},
		},
	)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("ScanRootsMultiTask err=%v warnings=%v", err, warnings)
	}
	// Single-pass invariant: every visited directory was ReadDir'd AT MOST ONCE across all 3 tasks!
	if cfs.counts["."] != 1 {
		t.Fatalf("expected root ReadDir count == 1 for 3 tasks, got %d (counts=%v)", cfs.counts["."], cfs.counts)
	}
	for dir, cnt := range cfs.counts {
		if cnt != 1 {
			t.Fatalf("directory %q was scanned %d times (expected single pass == 1)", dir, cnt)
		}
		if strings.Contains(dir, "@eaDir") || strings.Contains(dir, "d3") {
			t.Fatalf("ignored or over-depth directory %q should not have been scanned", dir)
		}
	}
	if gotA := outcomes[tkA.ID].VerifiedDirs; len(gotA) != 1 || !automation.SameRelocateLocalDir(gotA[0], dirA) {
		t.Fatalf("task A expected unique %q, got %v", dirA, gotA)
	}
	if gotB := outcomes[tkB.ID].VerifiedDirs; len(gotB) != 1 || !automation.SameRelocateLocalDir(gotB[0], dirB) {
		t.Fatalf("task B expected unique %q (ignoring symlink), got %v", dirB, gotB)
	}
	if gotC := outcomes[tkC.ID].VerifiedDirs; len(gotC) != 2 {
		t.Fatalf("task C expected 2 ambiguous matches, got %v", gotC)
	}
}

func TestScanRootsMultiTask_PermissionWarningWithoutAbort(t *testing.T) {
	defer goleak.VerifyNone(t)
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX non-root permission test")
	}
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	permRoot := filepath.Join(base, "perm_root")
	locked := filepath.Join(permRoot, "aaa_locked")
	readable := filepath.Join(permRoot, "zzz_readable")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	dataA := makePatternBytes(18<<10, 11)
	mustWriteFile(t, filepath.Join(readable, "a.mkv"), dataA)
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(locked, 0o755) }()

	tkA := makeBTTaskFromSpecs(t, 24, srcDir, "a.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"a.mkv"}, Data: dataA}}, []bool{true})
	permOut, permWarn, permErr := automation.ScanRootsMultiTask(
		context.Background(),
		newRealRelocateFS(),
		[]string{permRoot},
		2,
		nil,
		[]automation.RelocateScanTask{{Task: tkA, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcDir}}},
	)
	if permErr != nil {
		t.Fatalf("permission denied sibling must not abort scan: %v", permErr)
	}
	if len(permWarn) == 0 || !strings.Contains(permWarn[0], "permission denied") {
		t.Fatalf("expected permission warning, got %v", permWarn)
	}
	if got := permOut[tkA.ID].VerifiedDirs; len(got) != 1 || !automation.SameRelocateLocalDir(got[0], readable) {
		t.Fatalf("expected readable sibling match %q despite locked sibling, got %v", readable, got)
	}
}

func TestEvaluateHTTPJSONLocator_SharedPassCacheMultiRuleIsolationAndCanceledCtx(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	dataRoot := filepath.Join(base, "data")
	dirA := filepath.Join(dataRoot, "ruleA")
	dirB := filepath.Join(dataRoot, "ruleB")

	dataA := makePatternBytes(18<<10, 21)
	dataB := makePatternBytes(18<<10, 22)
	mustWriteFile(t, filepath.Join(dirA, "a.mkv"), dataA)
	mustWriteFile(t, filepath.Join(dirB, "b.mkv"), dataB)
	tkA := makeBTTaskFromSpecs(t, 31, srcDir, "a.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"a.mkv"}, Data: dataA}}, []bool{true})
	tkB := makeBTTaskFromSpecs(t, 32, srcDir, "b.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"b.mkv"}, Data: dataB}}, []bool{true})

	var hitsA, hitsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsA.Add(1)
		_, _ = fmt.Fprintf(w, `{"dest":%q}`, dirA)
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		_, _ = fmt.Fprintf(w, `{"dest":%q}`, dirB)
	}))
	defer srvB.Close()

	compileHTTPRule := func(id, u string) *automation.CompiledRelocateRule {
		r, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
			ID:    id,
			Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
			Locators: []automation.RelocateLocatorConfig{{
				Type:         automation.RelocateLocatorHTTPJSON,
				Scope:        automation.RelocateHTTPScopePass,
				URL:          u,
				ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
				AllowedRoots: []string{dataRoot},
			}},
		}, rfs.LocalPathFlavor(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ruleA := compileHTTPRule("rule-a", srvA.URL)
	ruleB := compileHTTPRule("rule-b", srvB.URL)

	// Shared pass cache across distinct rules at the same locatorIdx=0 MUST NOT collide.
	cache := automation.NewRelocateLocatorPassCache(automation.RelocatePassOptions{})
	hp := &testHTTPProvider{client: srvA.Client()}
	resA := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, ruleA, 0, tkA, cache)
	resB := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, ruleB, 0, tkB, cache)
	if resA.Err != nil || len(resA.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(resA.VerifiedDirs[0], dirA) {
		t.Fatalf("rule A failed under shared cache: %+v", resA)
	}
	if resB.Err != nil || len(resB.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(resB.VerifiedDirs[0], dirB) {
		t.Fatalf("rule B collided with rule A in shared cache: %+v", resB)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("expected 1 hit each, got A=%d B=%d", hitsA.Load(), hitsB.Load())
	}

	// Canceled ctx error must NOT be cached into the pass cache.
	ruleC := compileHTTPRule("rule-c", srvA.URL)
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if resCancel := automation.EvaluateRelocateLocator(cctx, rfs, hp, ruleC, 0, tkA, cache); !errors.Is(resCancel.Err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", resCancel.Err)
	}
	if resRetry := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, ruleC, 0, tkA, cache); resRetry.Err != nil || len(resRetry.VerifiedDirs) != 1 {
		t.Fatalf("canceled error poisoned pass cache: %+v", resRetry)
	}
}

func TestEvaluateHTTPJSONLocator_UnconditionalRedirectCapAndSchemeCheck(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	dataRoot := filepath.Join(base, "data")
	data := makePatternBytes(18<<10, 25)
	tk := makeBTTaskFromSpecs(t, 33, srcDir, "x.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"x.mkv"}, Data: data}}, []bool{true})

	// Permissive base CheckRedirect that allows unlimited hops and any scheme; wrapper MUST still enforce <=5 and http(s)!
	permissiveClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return nil },
	}
	hp := &testHTTPProvider{client: permissiveClient}

	var srvURL string
	chainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ftp":
			http.Redirect(w, r, "ftp://example.invalid/file", http.StatusFound)
		default:
			http.Redirect(w, r, srvURL+"/loop", http.StatusFound)
		}
	}))
	defer chainSrv.Close()
	srvURL = chainSrv.URL

	for name, path := range map[string]string{"too_many_hops": "/loop", "non_http_scheme": "/ftp"} {
		t.Run(name, func(t *testing.T) {
			rule, err := automation.CompileRelocateRule(automation.RelocateRuleConfig{
				ID:    "redir-" + name,
				Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
				Locators: []automation.RelocateLocatorConfig{{
					Type:           automation.RelocateLocatorHTTPJSON,
					URL:            chainSrv.URL + path,
					AllowRedirects: true,
					ExtractSpec:    &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots:   []string{dataRoot},
				}},
			}, rfs.LocalPathFlavor(), nil)
			if err != nil {
				t.Fatal(err)
			}
			res := automation.EvaluateRelocateLocator(context.Background(), rfs, hp, rule, 0, tk, nil)
			if res.Err == nil {
				t.Fatalf("%s: expected redirect rejection despite permissive base CheckRedirect", name)
			}
		})
	}
}

func TestScanRootsMultiTask_SymlinkRootWarningAndCaps(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	data := makePatternBytes(18<<10, 30)
	tk := makeBTTaskFromSpecs(t, 34, srcDir, "a.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"a.mkv"}, Data: data}}, []bool{true})

	// 1. Symlink root + missing root must emit warnings (not silent nil).
	if runtime.GOOS != "windows" {
		realRoot := filepath.Join(base, "real_root")
		linkRoot := filepath.Join(base, "link_root")
		if err := os.MkdirAll(realRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realRoot, linkRoot); err != nil {
			t.Fatal(err)
		}
		_, warns, err := automation.ScanRootsMultiTask(
			context.Background(), rfs, []string{linkRoot, filepath.Join(base, "missing_root")}, 1, nil,
			[]automation.RelocateScanTask{{Task: tk, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcDir}}},
		)
		if err != nil || len(warns) != 2 {
			t.Fatalf("expected 2 warnings for symlink+missing scan roots, got err=%v warns=%v", err, warns)
		}
	}

	// 2. Rejected candidate traces are capped while verified match trace is always retained.
	capRoot := filepath.Join(base, "cap_root")
	for i := range 65 {
		mustWriteFile(t, filepath.Join(capRoot, fmt.Sprintf("bad_%03d", i), "a.mkv"), []byte("wrong-size"))
	}
	validDir := filepath.Join(capRoot, "zzz_valid")
	mustWriteFile(t, filepath.Join(validDir, "a.mkv"), data)

	outcomes, _, err := automation.ScanRootsMultiTask(
		context.Background(), rfs, []string{capRoot}, 1, nil,
		[]automation.RelocateScanTask{{Task: tk, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcDir}}},
	)
	if err != nil {
		t.Fatalf("ScanRootsMultiTask cap test failed: %v", err)
	}
	out := outcomes[tk.ID]
	if len(out.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(out.VerifiedDirs[0], validDir) {
		t.Fatalf("expected valid match %q, got %v", validDir, out.VerifiedDirs)
	}
	// 50 rejected + 1 verified + 1 omission summary = 52 traces.
	if len(out.VerifiedTraces) != 52 || !strings.Contains(out.VerifiedTraces[len(out.VerifiedTraces)-1].Detail, "15 more rejected candidates omitted") {
		t.Fatalf("expected capped traces (52 with omission summary), got len=%d last=%+v", len(out.VerifiedTraces), out.VerifiedTraces[len(out.VerifiedTraces)-1])
	}

	// 3. Scan warnings are capped at MaxRelocateNDJSONWarnings + 1 summary.
	missingRoots := make([]string, 0, automation.MaxRelocateNDJSONWarnings+12)
	for i := range automation.MaxRelocateNDJSONWarnings + 12 {
		missingRoots = append(missingRoots, filepath.Join(base, fmt.Sprintf("missing_%03d", i)))
	}
	_, cappedWarns, err := automation.ScanRootsMultiTask(
		context.Background(), rfs, missingRoots, 0, nil,
		[]automation.RelocateScanTask{{Task: tk, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcDir}}},
	)
	if err != nil {
		t.Fatalf("missing roots scan err: %v", err)
	}
	if len(cappedWarns) != automation.MaxRelocateNDJSONWarnings+1 || !strings.Contains(cappedWarns[len(cappedWarns)-1], "12 more warnings omitted") {
		t.Fatalf("expected capped warnings (%d + summary), got len=%d last=%q", automation.MaxRelocateNDJSONWarnings, len(cappedWarns), cappedWarns[len(cappedWarns)-1])
	}
}

func TestScanRootsMultiTask_WithinSourcePrefixesBoundedTraceAndReadDirCount(t *testing.T) {
	defer goleak.VerifyNone(t)

	base := t.TempDir()
	srcRoot := filepath.Join(base, "incoming")
	taskDir := filepath.Join(srcRoot, "task0")
	validDir := filepath.Join(base, "zzz_library")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := makePatternBytes(18<<10, 41)
	tk := makeBTTaskFromSpecs(t, 41, taskDir, "clip.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"clip.mkv"}, Data: data}}, []bool{true})

	// Create 55 matching filenames in subdirs under srcRoot (distinct from taskDir) and 1 real match outside srcRoot.
	for i := range 55 {
		mustWriteFile(t, filepath.Join(srcRoot, fmt.Sprintf("dup_%03d", i), "clip.mkv"), data)
	}
	mustWriteFile(t, filepath.Join(validDir, "clip.mkv"), data)

	cfs := &countingRelocateFS{realRelocateFS: newRealRelocateFS(), counts: make(map[string]int)}
	outcomes, _, err := automation.ScanRootsMultiTask(
		context.Background(), cfs, []string{base}, 3, nil,
		[]automation.RelocateScanTask{{Task: tk, VerifyMode: automation.RelocateVerifyModeAuto, SourcePrefixes: []string{srcRoot}}},
	)
	if err != nil {
		t.Fatalf("ScanRootsMultiTask: %v", err)
	}
	out := outcomes[tk.ID]
	if out == nil || len(out.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(out.VerifiedDirs[0], validDir) {
		t.Fatalf("expected unique verified match %q, got %+v", validDir, out)
	}
	withinCount := 0
	for _, tr := range out.VerifiedTraces {
		if !tr.Verified && tr.Detail == "within_source_prefixes" {
			withinCount++
		}
	}
	if withinCount != 50 {
		t.Fatalf("expected 50 bounded within_source_prefixes traces, got %d (total=%d)", withinCount, len(out.VerifiedTraces))
	}
	if len(out.VerifiedTraces) != 52 || !strings.Contains(out.VerifiedTraces[len(out.VerifiedTraces)-1].Detail, "5 more rejected candidates omitted") {
		t.Fatalf("expected 52 traces (50 within_source_prefixes + 1 verified + omission), got len=%d last=%+v", len(out.VerifiedTraces), out.VerifiedTraces[len(out.VerifiedTraces)-1])
	}
	for dir, cnt := range cfs.counts {
		if cnt != 1 {
			t.Fatalf("expected ReadDir(%q) == 1, got %d", dir, cnt)
		}
	}
}
