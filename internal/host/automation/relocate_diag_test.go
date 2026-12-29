package automation_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/host/automation"
)

type panicOnCallHTTPProvider struct {
	hits atomic.Int32
}

func (p *panicOnCallHTTPProvider) SubscriptionHTTPClient(time.Duration) *http.Client {
	p.hits.Add(1)
	return &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("unexpected live HTTP request during offline TestRule")
		}),
	}
}

func (p *panicOnCallHTTPProvider) FetchTorrentMeta(context.Context, string, string, int64, time.Duration) ([]byte, error) {
	p.hits.Add(1)
	return nil, errors.New("unexpected FetchTorrentMeta")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRelocateTestRuleDraftAndOfflineSampleResponse(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "data")
	dstMovie := filepath.Join(dstRoot, "Movies", "SampleFilm")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstMovie, 0o755)

	payload := []byte("offline-sample-response-diagnostic-payload-123456")
	nfo := []byte("sample-film-nfo")
	t1 := makeBTTaskFromSpecs(t, 801, srcDir, "SampleFilm", 16384, []testTorrentFileSpec{
		{Path: []string{"movie.mkv"}, Data: payload},
		{Path: []string{"info.nfo"}, Data: nfo},
	}, []bool{true, true})
	mustWriteFile(t, filepath.Join(dstRoot, "Movies", "SampleFilm", "movie.mkv"), payload)
	mustWriteFile(t, filepath.Join(dstRoot, "Movies", "SampleFilm", "info.nfo"), nfo)

	clk := newManualWatchClock(time.Date(2026, 5, 1, 18, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	httpProv := &panicOnCallHTTPProvider{}

	// Controller is DISABLED globally; TestRule must still run read-only diagnostics!
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: false, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store, HTTP: httpProv,
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	draft := automation.RelocateRuleConfig{
		ID:    "draft-transfer",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{
			{
				Type: automation.RelocateLocatorHTTPJSON,
				URL:  "http://127.0.0.1:9/api/done",
				ExtractSpec: &automation.RelocateJSONExtractSpec{
					OKPath:         "code",
					OKEquals:       200,
					ItemsPath:      "data",
					SkipIfNonEmpty: []string{"error"},
					Extract: []automation.RelocateJSONExtractEntry{
						{
							Path:            "name",
							Regex:           `.* to \[([^\]]+)\]\((.+)\)$`,
							Template:        "${1}",
							SubpathTemplate: "${2}",
							EmitBaseAlso:    true,
						},
					},
				},
				PathMaps: []automation.RelocatePathMap{
					{From: "/storage", To: dstRoot},
				},
			},
		},
	}

	sample := []byte(`{"code":200,"data":[{"name":"transfer file to [/storage/Movies](/SampleFilm/movie.mkv)","error":""}]}`)
	res, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{
		Rule:           &draft,
		SampleResponse: sample,
	})
	if err != nil {
		t.Fatalf("TestRule: %v", err)
	}
	if res.RuleID != "draft-transfer" || len(res.Tasks) != 1 {
		t.Fatalf("unexpected TestRule result: %+v", res)
	}
	tr := res.Tasks[0]
	if !tr.Matched || !tr.SourceReady || len(tr.MissingFiles) != 2 {
		t.Fatalf("expected matched & source ready with 2 missing files, got %+v", tr)
	}
	if tr.Decision != automation.RelocateTestDecisionWouldRelocate || tr.Action != automation.RelocateActionDryRun {
		t.Fatalf("expected would_relocate / dry_run, got decision=%q action=%v detail=%q", tr.Decision, tr.Action, tr.Detail)
	}
	if !automation.SameRelocateLocalDir(tr.SelectedDir, filepath.Join(dstRoot, "Movies")) {
		t.Fatalf("SelectedDir = %q, want %q", tr.SelectedDir, filepath.Join(dstRoot, "Movies"))
	}
	if len(tr.Locators) != 1 || len(tr.Locators[0].Extracted) == 0 || len(tr.Locators[0].Mapped) == 0 {
		t.Fatalf("expected populated locator trace, got %+v", tr.Locators)
	}

	// Strictly read-only invariants: 0 HTTP hits, 0 moves, 0 history rows, 0 controller counter mutations!
	if httpProv.hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits with sample_response, got %d", httpProv.hits.Load())
	}
	if len(backend.moves()) != 0 || len(store.snapshot()) != 0 {
		t.Fatalf("TestRule must never mutate tasks or history: moves=%d hist=%d", len(backend.moves()), len(store.snapshot()))
	}
	if ctrl.Metrics().RunsTotal != 0 || !ctrl.Status().LastRunAt.IsZero() {
		t.Fatalf("TestRule must never mutate controller counters or LastRunAt")
	}
}

func makeDiagDraftRule(srcDir, dstRoot string) automation.RelocateRuleConfig {
	return automation.RelocateRuleConfig{
		ID:    "diag-rule",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{
			{
				Type: automation.RelocateLocatorHTTPJSON,
				URL:  "http://127.0.0.1:9/api",
				Headers: map[string]string{
					"Authorization": "Bearer super-secret-diag-token",
				},
				ExtractSpec: &automation.RelocateJSONExtractSpec{
					OKPath:    "code",
					OKEquals:  200,
					ItemsPath: "items",
					Extract:   []automation.RelocateJSONExtractEntry{{Path: "path"}},
				},
				PathMaps: []automation.RelocatePathMap{{From: "/vroot", To: dstRoot}},
			},
		},
	}
}

func TestRelocateTestRuleValidationAndSavedRuleSkip(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "data")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstRoot, 0o755)

	payload := []byte("diag-validation-payload-000111222333")
	t1 := makeSimpleRelocateTask(t, 901, srcDir, "clip.mkv", payload)
	catMovies, _ := task.ParseCategoryName("movies")
	t1.Category = algebraic.Some(catMovies)

	clk := newManualWatchClock(time.Date(2026, 5, 1, 19, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	disabled := false
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &panicOnCallHTTPProvider{},
		Rules: []automation.RelocateRuleConfig{
			{
				ID:       "saved-disabled",
				Enabled:  &disabled,
				Match:    automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}, Categories: []string{"anime"}},
				Locators: []automation.RelocateLocatorConfig{{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	draft := makeDiagDraftRule(srcDir, dstRoot)
	if _, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("empty TestRule err = %v, want ErrInvalidArgument", err)
	}
	if _, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{RuleID: "missing"}); !errors.Is(err, automation.ErrNotFound) {
		t.Fatalf("missing RuleID err = %v, want ErrNotFound", err)
	}
	if _, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{RuleID: "saved-disabled", Rule: &draft}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("both RuleID and Rule err = %v, want ErrInvalidArgument", err)
	}

	resSkip, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{RuleID: "saved-disabled", TaskID: t1.ID})
	if err != nil || len(resSkip.Tasks) != 1 {
		t.Fatalf("TestRule(saved-disabled) = %+v, err = %v", resSkip, err)
	}
	if resSkip.Tasks[0].Matched || resSkip.Tasks[0].MatchReason != "category_mismatch" || resSkip.Tasks[0].Decision != automation.RelocateTestDecisionSkipped {
		t.Fatalf("expected category_mismatch skipped, got %+v", resSkip.Tasks[0])
	}
}

func assertDiagCandidateDetails(t *testing.T, cands []automation.RelocateTestCandidateTrace, hasSymlink bool) {
	t.Helper()
	var sawUnmapped, sawSizeMismatch, sawSymlink bool
	for _, ct := range cands {
		switch {
		case ct.Detail == "unmapped_path":
			sawUnmapped = true
		case strings.Contains(ct.Detail, "size_mismatch"):
			sawSizeMismatch = true
		case strings.Contains(ct.Detail, "symlink_or_escape"):
			sawSymlink = true
		}
	}
	if !sawUnmapped || !sawSizeMismatch || (hasSymlink && !sawSymlink) {
		t.Fatalf("missing expected diagnostics (unmapped=%v size=%v symlink=%v/%v) in %+v",
			sawUnmapped, sawSizeMismatch, sawSymlink, hasSymlink, cands)
	}
}

func TestRelocateTestRuleFailureDiagnosticsAndHints(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "data")
	badSizeDir := filepath.Join(dstRoot, "wrong-size")
	symlinkDir := filepath.Join(dstRoot, "symlink-dir")
	realTarget := filepath.Join(root, "external-target")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(badSizeDir, 0o755)
	_ = os.MkdirAll(symlinkDir, 0o755)
	_ = os.MkdirAll(realTarget, 0o755)

	payload := []byte("diag-failure-expected-content-000111222333")
	t1 := makeSimpleRelocateTask(t, 902, srcDir, "clip.mkv", payload)
	mustWriteFile(t, filepath.Join(badSizeDir, "clip.mkv"), []byte("short"))
	mustWriteFile(t, filepath.Join(realTarget, "clip.mkv"), payload)
	hasSymlink := false
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(realTarget, "clip.mkv"), filepath.Join(symlinkDir, "clip.mkv")); err == nil {
			hasSymlink = true
		}
	}

	clk := newManualWatchClock(time.Date(2026, 5, 1, 19, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &panicOnCallHTTPProvider{},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	draft := makeDiagDraftRule(srcDir, dstRoot)
	sampleDiag := []byte(`{"code":200,"items":[{"path":"/unmapped/clip"},{"path":"/vroot/wrong-size"},{"path":"/vroot/symlink-dir"}]}`)
	resDiag, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{
		Rule: &draft, TaskID: t1.ID, SampleResponse: sampleDiag,
	})
	if err != nil || len(resDiag.Tasks) != 1 {
		t.Fatalf("TestRule(diag) = %+v, err = %v", resDiag, err)
	}
	tr := resDiag.Tasks[0]
	if tr.Decision != automation.RelocateTestDecisionNotFound || len(tr.Locators) != 1 {
		t.Fatalf("expected not_found with 1 locator trace, got %+v", tr)
	}
	assertDiagCandidateDetails(t, tr.Locators[0].Candidates, hasSymlink)

	// ok_path mismatch -> error decision, zero secret leak.
	resOKMismatch, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{
		Rule: &draft, TaskID: t1.ID, SampleResponse: []byte(`{"code":500,"items":[]}`),
	})
	if err != nil || len(resOKMismatch.Tasks) != 1 {
		t.Fatalf("TestRule(ok_path mismatch) = %+v, err = %v", resOKMismatch, err)
	}
	trErr := resOKMismatch.Tasks[0]
	if trErr.Decision != automation.RelocateTestDecisionError || trErr.Action != automation.RelocateActionError ||
		len(trErr.Locators) != 1 || trErr.Locators[0].Error == "" {
		t.Fatalf("expected error decision on ok_path mismatch, got %+v", trErr)
	}
	if strings.Contains(trErr.Detail, "super-secret-diag-token") || strings.Contains(trErr.Locators[0].Error, "super-secret-diag-token") {
		t.Fatalf("secret leaked in diagnostic trace: %+v", trErr)
	}

	// Hints trace in TestRule: LocatorKind == hints, LocatorIndex == -1.
	validDir := filepath.Join(dstRoot, "good-hint")
	mustWriteFile(t, filepath.Join(validDir, "clip.mkv"), payload)
	resHint, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{
		Rule: &draft, TaskID: t1.ID, Hints: []string{validDir},
	})
	if err != nil || len(resHint.Tasks) != 1 {
		t.Fatalf("TestRule(hints) = %+v, err = %v", resHint, err)
	}
	trHint := resHint.Tasks[0]
	if trHint.Decision != automation.RelocateTestDecisionWouldRelocate || len(trHint.Locators) != 1 ||
		trHint.Locators[0].Kind != automation.RelocateLocatorHints || trHint.Locators[0].LocatorIndex != -1 {
		t.Fatalf("expected hints match trace, got %+v", trHint)
	}
	if len(backend.moves()) != 0 || len(store.snapshot()) != 0 {
		t.Fatalf("TestRule must never mutate backend or store")
	}
}

func TestRelocateTestRuleMultiTaskLocalScanAndAmbiguous(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(filepath.Join(dstRoot, "a1"), 0o755)
	_ = os.MkdirAll(filepath.Join(dstRoot, "a2"), 0o755)

	d1 := []byte("diag-amb-payload-11111")
	d2 := []byte("diag-present-payload-22222")
	tAmb := makeSimpleRelocateTask(t, 951, srcDir, "dup.bin", d1)
	tPres := makeSimpleRelocateTask(t, 952, srcDir, "stay.bin", d2)
	mustWriteFile(t, filepath.Join(dstRoot, "a1", "dup.bin"), d1)
	mustWriteFile(t, filepath.Join(dstRoot, "a2", "dup.bin"), d1)
	mustWriteFile(t, filepath.Join(srcDir, "stay.bin"), d2)

	cfs := &countingRelocateFS{realRelocateFS: newRealRelocateFS(), counts: make(map[string]int)}
	backend := newFakeRelocateTaskBackend(tAmb, tPres)
	backend.searchOmitFiles = true
	store := &fakeRelocateStore{}
	clk := newManualWatchClock(time.Date(2026, 5, 1, 21, 0, 0, 0, time.UTC))

	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: true, Clock: clk, FS: cfs, Tasks: backend, Store: store,
		HTTP: &panicOnCallHTTPProvider{},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	draft := automation.RelocateRuleConfig{
		ID:    "diag-scan",
		Match: automation.RelocateMatchConfig{SourcePrefixes: []string{srcDir}},
		Locators: []automation.RelocateLocatorConfig{
			{Type: automation.RelocateLocatorLocalScan, Roots: []string{dstRoot}},
		},
	}
	res, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{Rule: &draft})
	if err != nil || len(res.Tasks) != 2 {
		t.Fatalf("TestRule(multi) = %+v, err = %v", res, err)
	}
	if res.Tasks[0].Decision != automation.RelocateTestDecisionAmbiguous || res.Tasks[0].Action != automation.RelocateActionAmbiguous {
		t.Fatalf("task 0 expected ambiguous, got %+v", res.Tasks[0])
	}
	if res.Tasks[1].Decision != automation.RelocateTestDecisionSkipped || res.Tasks[1].SourceReady || res.Tasks[1].Detail != "source_present" {
		t.Fatalf("task 1 expected source_present skipped, got %+v", res.Tasks[1])
	}
	if len(backend.moves()) != 0 || len(store.snapshot()) != 0 {
		t.Fatalf("TestRule must never mutate backend or store")
	}
}

func TestRelocateTestRuleCapsLargeExtractedAndMappedTracesWhileVerifyingBeyondCap(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstRoot := filepath.Join(root, "data")
	matchDir := filepath.Join(dstRoot, "real-match")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(matchDir, 0o755)

	payload := []byte("bounded-diag-trace-beyond-50-payload-xyz")
	t1 := makeSimpleRelocateTask(t, 960, srcDir, "bounded.mkv", payload)
	mustWriteFile(t, filepath.Join(matchDir, "bounded.mkv"), payload)

	// Build 65 extracted/mapped entries: first 64 miss, entry #65 (index 64 > 50) matches!
	var sb strings.Builder
	sb.WriteString(`{"code":200,"items":[`)
	for i := range 64 {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`{"path":"/vroot/miss-`)
		sb.WriteString(string(rune('a' + (i / 26))))
		sb.WriteString(string(rune('a' + (i % 26))))
		sb.WriteString(`"}`)
	}
	sb.WriteString(`,{"path":"/vroot/real-match"}]}`)

	clk := newManualWatchClock(time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC))
	backend := newFakeRelocateTaskBackend(t1)
	store := &fakeRelocateStore{}
	ctrl, err := automation.NewRelocateController(automation.RelocateControllerConfig{
		Enabled: false, Clock: clk, FS: newRealRelocateFS(), Tasks: backend, Store: store,
		HTTP: &panicOnCallHTTPProvider{},
	})
	if err != nil {
		t.Fatalf("NewRelocateController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	draft := makeDiagDraftRule(srcDir, dstRoot)
	res, err := ctrl.TestRule(context.Background(), automation.RelocateTestRequest{
		Rule:           &draft,
		TaskID:         t1.ID,
		SampleResponse: []byte(sb.String()),
	})
	if err != nil || len(res.Tasks) != 1 {
		t.Fatalf("TestRule(large) = %+v, err = %v", res, err)
	}
	tr := res.Tasks[0]
	if tr.Decision != automation.RelocateTestDecisionWouldRelocate || !automation.SameRelocateLocalDir(tr.SelectedDir, matchDir) {
		t.Fatalf("expected match beyond index 50 to still verify, got %+v", tr)
	}
	if len(tr.Locators) != 1 {
		t.Fatalf("expected 1 locator trace, got %d", len(tr.Locators))
	}
	lt := tr.Locators[0]
	if len(lt.Extracted) != 51 || lt.Extracted[50] != "... (15 more omitted)" {
		t.Fatalf("expected Extracted capped at 51 with omission summary, got len=%d last=%q", len(lt.Extracted), lt.Extracted[len(lt.Extracted)-1])
	}
	if len(lt.Mapped) != 51 || lt.Mapped[50] != "... (15 more omitted)" {
		t.Fatalf("expected Mapped capped at 51 with omission summary, got len=%d last=%q", len(lt.Mapped), lt.Mapped[len(lt.Mapped)-1])
	}
	if len(lt.Candidates) != 52 || !strings.Contains(lt.Candidates[len(lt.Candidates)-1].Detail, "14 more rejected candidates omitted") {
		t.Fatalf("expected Candidates capped at 52 (50 rejected + 1 verified + omission), got len=%d last=%+v", len(lt.Candidates), lt.Candidates[len(lt.Candidates)-1])
	}
}
