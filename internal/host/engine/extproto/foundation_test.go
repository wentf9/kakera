package extproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

func newValidatedTestInfra(t *testing.T) (BaseConfig, pathalg.LocalDir) {
	t.Helper()
	raw, dir := newTestInfra(t)
	norm, err := validateBaseConfig(raw)
	if err != nil {
		t.Fatalf("validateBaseConfig: %v", err)
	}
	return norm, dir
}

func TestFoundation_BaseConfigValidationAndHelpers(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("config_defaults_and_negatives", testFoundationBaseConfigDefaults)
	t.Run("workers_split_backoff_and_errors", testFoundationWorkersAndBackoff)
	t.Run("non_contiguous_resume_and_part_validation", testFoundationResumeRangesAndPart)
}

func testFoundationBaseConfigDefaults(t *testing.T) {
	base, _ := newTestInfra(t)
	norm, err := validateBaseConfig(base)
	if err != nil {
		t.Fatalf("validateBaseConfig(defaults): %v", err)
	}
	if norm.MaxWorkersCap != DefaultMaxWorkersCap ||
		norm.MaxRecursiveDepth != DefaultMaxRecursiveDepth ||
		norm.MaxRecursiveFiles != DefaultMaxRecursiveFiles ||
		norm.MaxListingBytes != DefaultMaxListingBytes {
		t.Fatalf("unexpected defaults: %+v", norm)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*BaseConfig)
	}{
		{"neg_workers", func(c *BaseConfig) { c.MaxWorkersCap = -1 }},
		{"neg_depth", func(c *BaseConfig) { c.MaxRecursiveDepth = -1 }},
		{"neg_files", func(c *BaseConfig) { c.MaxRecursiveFiles = -1 }},
		{"neg_listing", func(c *BaseConfig) { c.MaxListingBytes = -1 }},
	} {
		cfg := base
		tc.mutate(&cfg)
		if _, err := validateBaseConfig(cfg); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("validateBaseConfig(%s) = %v, want ErrInvalidConfig+ErrInvalidArgument", tc.name, err)
		}
	}
}

func testFoundationWorkersAndBackoff(t *testing.T) {
	opts := defaultTestOpts()
	opts.Split = 8
	opts.MaxConnectionPerServer = 4
	if got := computeWorkerCount(opts, 16); got != 4 {
		t.Fatalf("computeWorkerCount(8,4,16) = %d, want 4", got)
	}
	if got := computeWorkerCount(opts, 2); got != 2 {
		t.Fatalf("computeWorkerCount(8,4,2) = %d, want 2", got)
	}
	opts.Split = 0
	if got := computeWorkerCount(opts, 8); got != 1 {
		t.Fatalf("computeWorkerCount(0,4,8) = %d, want 1", got)
	}

	smallSplit, _ := option.NewByteSize(512)
	opts.MinSplitSize = smallSplit
	if got := effectiveMinSplitSize(opts); got != fsPageAlignBytes {
		t.Fatalf("effectiveMinSplitSize(512) = %d, want %d", got, fsPageAlignBytes)
	}
	zeroSplit, _ := option.NewByteSize(0)
	opts.MinSplitSize = zeroSplit
	if got := effectiveMinSplitSize(opts); got != defaultMinSplitSize {
		t.Fatalf("effectiveMinSplitSize(0) = %d, want %d", got, defaultMinSplitSize)
	}

	for _, tc := range []struct {
		base, retryAfter, want time.Duration
		attempt                int
	}{
		{time.Second, 0, time.Second, 1},
		{time.Second, 0, 4 * time.Second, 3},
		{time.Second, 12 * time.Second, 12 * time.Second, 2},
		{time.Hour, 0, maxRetryBackoffCap, 5},
		{0, 5 * time.Second, 5 * time.Second, 1},
	} {
		if got := computeRetryBackoff(tc.base, tc.attempt, tc.retryAfter); got != tc.want {
			t.Fatalf("computeRetryBackoff(%v,%d,%v) = %v, want %v", tc.base, tc.attempt, tc.retryAfter, got, tc.want)
		}
	}

	assertExtProtoErrorKindTable(t)
	trErr := newTransientTransferErr("GET https://user:secretpass@example.com/a", errors.New("boom"), 7*time.Second)
	if !isTransientTransferErr(trErr) || transientRetryAfter(trErr) != 7*time.Second || strings.Contains(trErr.Error(), "secretpass") {
		t.Fatalf("unexpected transient error: %v (retryAfter=%v)", trErr, transientRetryAfter(trErr))
	}

	// Wrapped redacted/transient errors with sensitive outer text must still be redacted.
	outerRedacted := redactExternalErr(fmt.Errorf("GET https://u:outersecret@host/x: %w", wrapRedactedErr(ErrProtocol, "inner", nil)))
	if strings.Contains(outerRedacted.Error(), "outersecret") || !errors.Is(outerRedacted, ErrProtocol) {
		t.Fatalf("wrapped redacted error leak or wrong sentinel: %v", outerRedacted)
	}
	outerTransient := redactExternalErr(fmt.Errorf("GET https://u:tokensecret@host/y: %w", newTransientTransferErr("503", nil, 0)))
	if strings.Contains(outerTransient.Error(), "tokensecret") || !errors.Is(outerTransient, ports.ErrTransientRemote) {
		t.Fatalf("wrapped transient error leak or wrong sentinel: %v", outerTransient)
	}

	// prepareSingleFilePlan must fail closed for unknown-length single files.
	base, dir := newValidatedTestInfra(t)
	life := newEngineLifecycle()
	cb := newTestCallbacks()
	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/unknown.bin")
	sess, err := startSession(context.Background(), base, task.ProtocolS3, func(string) bool { return true }, &life, tk, defaultTestOpts(), cb, func(ctx context.Context, s *Session) error {
		_, _, pErr := s.prepareSingleFilePlan(ctx, remoteResource{SuggestedName: "unknown.bin", TotalLength: task.UnknownLength}, "unknown.bin")
		return pErr
	})
	if err != nil {
		t.Fatalf("startSession(unknown len): %v", err)
	}
	_, unkErr := cb.waitError(t, 5*time.Second)
	_ = sess.Cancel(context.Background())
	if !errors.Is(unkErr, ports.ErrInvalidArgument) {
		t.Fatalf("prepareSingleFilePlan(UnknownLength) = %v, want ErrInvalidArgument", unkErr)
	}
}

func testFoundationResumeRangesAndPart(t *testing.T) {
	base, dir := newValidatedTestInfra(t)
	disjointSegs := mustIntervalSet(t,
		interval.Range{Start: 0, End: 16 * kiB},
		interval.Range{Start: 32 * kiB, End: 48 * kiB},
	)
	prior := task.TaskProgress{
		TotalLength:  64 * kiB,
		Segments:     disjointSegs,
		ETag:         `"v1"`,
		LastModified: "Mon, 01 Jan 2024 00:00:00 GMT",
		AcceptRanges: true,
	}
	meta := remoteResource{
		TotalLength:  64 * kiB,
		ETag:         `"v1"`,
		LastModified: "Mon, 01 Jan 2024 00:00:00 GMT",
		AcceptRanges: true,
	}
	gotRanges, reset := computeInitialResumeRanges(prior, meta, true)
	if reset || len(gotRanges) != 2 || gotRanges[1] != (interval.Range{Start: 32 * kiB, End: 48 * kiB}) {
		t.Fatalf("computeInitialResumeRanges = (%v, %v), want 2 ranges, reset=false", gotRanges, reset)
	}
	metaNoETag := meta
	metaNoETag.ETag = ""
	if got, r := computeInitialResumeRanges(prior, metaNoETag, true); !r || len(got) != 0 {
		t.Fatalf("missing ETag should reset resume, got (%v, %v)", got, r)
	}
	gapPrior := task.TaskProgress{
		TotalLength: 64 * kiB,
		Segments:    mustIntervalSet(t, interval.Range{Start: 16 * kiB, End: 32 * kiB}),
	}
	if off, r := computeInitialResumeOffset(gapPrior, remoteResource{TotalLength: 64 * kiB, AcceptRanges: true}, true); !r || off != 0 {
		t.Fatalf("gap at 0 should reset single-offset resume, got (%d, %v)", off, r)
	}

	partDest, err := pathalg.LocalRootedDestFromComponentsFor(base.FS.LocalPathFlavor(), "disjoint.bin.part")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	if res, pReset, pErr := preparePartFileForRanges(base.FS, dir, partDest, 64*kiB, gotRanges); pErr != nil || !pReset || len(res) != 0 {
		t.Fatalf("preparePartFileForRanges(missing) = (%v, %v, %v)", res, pReset, pErr)
	}
	writeFileBytes(t, base.FS, dir, partDest, make([]byte, 40*kiB))
	if res, pReset, pErr := preparePartFileForRanges(base.FS, dir, partDest, 64*kiB, gotRanges); pErr != nil || !pReset || len(res) != 0 {
		t.Fatalf("preparePartFileForRanges(truncated) = (%v, %v, %v)", res, pReset, pErr)
	}
	writeFileBytes(t, base.FS, dir, partDest, make([]byte, 48*kiB))
	if res, pReset, pErr := preparePartFileForRanges(base.FS, dir, partDest, 64*kiB, gotRanges); pErr != nil || pReset || len(res) != 2 {
		t.Fatalf("preparePartFileForRanges(valid) = (%v, %v, %v)", res, pReset, pErr)
	}
}

func TestFoundation_RangeSchedulerStealIssuedCursorAndCapReduction(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("steal_issued_cursor_and_cap", testFoundationSchedulerStealAndCap)
	t.Run("concurrent_issue_vs_steal_zero_overlap", testFoundationConcurrentIssueVsSteal)
	t.Run("concurrent_claim_write_vs_steal_zero_overlap", testFoundationConcurrentClaimWriteVsSteal)
	t.Run("non_range_and_fail_wakeup", testFoundationSchedulerNonRangeAndFail)
}

func testFoundationSchedulerStealAndCap(t *testing.T) {
	const total = 16 * miB
	const minSplit = 1 * miB
	sched := newExtRangeScheduler(
		[]rangeFileSpec{{fileIdx: 0, length: total, acceptRanges: true}},
		[]filePendingRange{{fileIdx: 0, r: interval.Range{Start: 0, End: total}}},
		4,
		minSplit,
	)
	defer sched.close()

	ctx := context.Background()
	sl0, ok, err := sched.acquire(ctx, 0)
	if err != nil || !ok || sl0.start != 0 || sl0.end.Load() != total {
		t.Fatalf("acquire(0) = (%+v, %v, %v)", sl0, ok, err)
	}
	if off, n, reserved := sl0.tryReserveIssue(14 * miB); !reserved || off != 0 || n != 14*miB {
		t.Fatalf("tryReserveIssue(14MiB) = (%d, %d, %v)", off, n, reserved)
	}
	sl1, ok, err := sched.acquire(ctx, 1)
	if err != nil || !ok {
		t.Fatalf("acquire(1) steal = (%v, %v)", ok, err)
	}
	if sl1.start < 14*miB || sl1.start%fsPageAlignBytes != 0 || sl1.start != sl0.end.Load() || sl1.end.Load() != total {
		t.Fatalf("invalid stolen slice: sl0=[%d,%d) sl1=[%d,%d)", sl0.start, sl0.end.Load(), sl1.start, sl1.end.Load())
	}

	if retired := sched.requeue(1, sl1, true); !retired || sched.currentCap() != 3 {
		t.Fatalf("requeue(reduceCap) retired=%v cap=%d, want true,3", retired, sched.currentCap())
	}
	if slAgain, okAgain, acqErr := sched.acquire(ctx, 1); acqErr != nil || okAgain || slAgain != nil {
		t.Fatalf("retired worker acquire = (%v, %v, %v), want (nil, false, nil)", slAgain, okAgain, acqErr)
	}

	sl0.readCursor.Store(10 * miB)
	if fileDone := sched.complete(0, sl0); fileDone {
		t.Fatal("expected fileDone=false when remainder exists")
	}

	covered := []interval.Range{{Start: 0, End: 10 * miB}}
	for {
		sl, more, acqErr := sched.acquire(ctx, 0)
		if acqErr != nil {
			t.Fatalf("drain acquire: %v", acqErr)
		}
		if !more {
			break
		}
		end := sl.end.Load()
		covered = append(covered, interval.Range{Start: sl.start, End: end})
		sl.readCursor.Store(end)
		sched.complete(0, sl)
	}
	covSet := mustIntervalSet(t, covered...)
	if covSet.TotalCovered() != total || !covSet.ContainsRange(0, total) {
		t.Fatalf("scheduler did not cover exact [0, %d): %v", total, covSet.Ranges())
	}
}

func testFoundationConcurrentIssueVsSteal(t *testing.T) {
	slRace := newRangeSlice(99, 0, 0, 8*miB)
	var stolenMu, issuedMu sync.Mutex
	var stolenRanges, issuedRanges []interval.Range

	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error {
			for {
				iOff, iLen, reserved := slRace.tryReserveIssue(32 * kiB)
				if !reserved {
					return nil
				}
				issuedMu.Lock()
				issuedRanges = append(issuedRanges, interval.Range{Start: iOff, End: iOff + iLen})
				issuedMu.Unlock()
			}
		})
		_ = n.Go(func(context.Context) error {
			for range 64 {
				if stolen, ok := slRace.trySteal(64 * kiB); ok {
					stolenMu.Lock()
					stolenRanges = append(stolenRanges, stolen)
					stolenMu.Unlock()
				}
			}
			return nil
		})
		return nil
	}); err != nil {
		t.Fatalf("concurrent steal/issue: %v", err)
	}
	assertDisjointRanges(t, issuedRanges, stolenRanges)
}

func testFoundationConcurrentClaimWriteVsSteal(t *testing.T) {
	slRace := newRangeSlice(101, 0, 0, 8*miB)
	var writtenMu, stolenMu sync.Mutex
	var writtenRanges, stolenRanges []interval.Range

	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error {
			var off int64
			for {
				allowed, reachedEnd := slRace.claimWriteSpan(off, 32*kiB)
				if allowed <= 0 {
					return nil
				}
				writtenMu.Lock()
				writtenRanges = append(writtenRanges, interval.Range{Start: off, End: off + allowed})
				writtenMu.Unlock()
				off += allowed
				slRace.readCursor.Store(off)
				if reachedEnd {
					return nil
				}
			}
		})
		_ = n.Go(func(context.Context) error {
			for range 64 {
				if stolen, ok := slRace.trySteal(64 * kiB); ok {
					stolenMu.Lock()
					stolenRanges = append(stolenRanges, stolen)
					stolenMu.Unlock()
				}
			}
			return nil
		})
		return nil
	}); err != nil {
		t.Fatalf("concurrent claimWriteSpan/steal: %v", err)
	}
	assertDisjointRanges(t, writtenRanges, stolenRanges)
}

func assertDisjointRanges(t *testing.T, a, b []interval.Range) {
	t.Helper()
	for _, ir := range a {
		for _, sr := range b {
			if ir.Start < sr.End && sr.Start < ir.End {
				t.Fatalf("overlap between issued %v and stolen %v", ir, sr)
			}
		}
	}
}

func testFoundationSchedulerNonRangeAndFail(t *testing.T) {
	ctx := context.Background()
	sched := newExtRangeScheduler(
		[]rangeFileSpec{{fileIdx: 0, length: 16 * miB, acceptRanges: false}},
		[]filePendingRange{{fileIdx: 0, r: interval.Range{Start: 0, End: 16 * miB}}},
		2,
		1*miB,
	)
	if _, ok, err := sched.acquire(ctx, 0); err != nil || !ok {
		t.Fatalf("acquire(noRange, 0) = (%v, %v)", ok, err)
	}
	errCh := make(chan error, 1)
	wantFatal := errors.New("boom")
	if err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(gCtx context.Context) error {
			_, _, aErr := sched.acquire(gCtx, 1)
			errCh <- aErr
			return nil
		})
		_ = n.Go(func(context.Context) error {
			sched.fail(wantFatal)
			return nil
		})
		return nil
	}); err != nil {
		t.Fatalf("fail wakeup test: %v", err)
	}
	if got := <-errCh; !errors.Is(got, wantFatal) {
		t.Fatalf("blocked acquire woke with %v, want %v", got, wantFatal)
	}
}

type controllableSinkFactory struct {
	inner       ports.DiskSinkFactory
	mu          sync.Mutex
	active      int
	peakActive  int
	openCount   map[string]int
	syncErrByFn map[string]error
}

func newControllableSinkFactory(inner ports.DiskSinkFactory) *controllableSinkFactory {
	return &controllableSinkFactory{
		inner:       inner,
		openCount:   make(map[string]int),
		syncErrByFn: make(map[string]error),
	}
}

func (f *controllableSinkFactory) setSyncErr(destSlash string, err error) {
	f.mu.Lock()
	if err == nil {
		delete(f.syncErrByFn, destSlash)
	} else {
		f.syncErrByFn[destSlash] = err
	}
	f.mu.Unlock()
}

func (f *controllableSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	s, err := f.inner.OpenSink(ctx, cfg)
	if err != nil {
		return nil, err
	}
	key := cfg.Dest.SlashPath()
	f.mu.Lock()
	f.active++
	if f.active > f.peakActive {
		f.peakActive = f.active
	}
	f.openCount[key]++
	f.mu.Unlock()
	return &controllableSink{DiskSink: s, factory: f, key: key}, nil
}

type controllableSink struct {
	ports.DiskSink
	factory *controllableSinkFactory
	key     string
	closed  atomic.Bool
}

func (s *controllableSink) Sync(ctx context.Context) error {
	s.factory.mu.Lock()
	injErr := s.factory.syncErrByFn[s.key]
	s.factory.mu.Unlock()
	if injErr != nil {
		return injErr
	}
	return s.DiskSink.Sync(ctx)
}

func (s *controllableSink) Close() error {
	err := s.DiskSink.Close()
	if s.closed.CompareAndSwap(false, true) {
		s.factory.mu.Lock()
		s.factory.active--
		s.factory.mu.Unlock()
	}
	return err
}

func TestFoundation_FileSinkPoolPerFileDurabilityIsolationAndRefCount(t *testing.T) {
	defer verifyNoLeaks(t)

	base, dir := newValidatedTestInfra(t)
	ctrlSF := newControllableSinkFactory(base.SinkFactory)
	baseCtrl := base
	baseCtrl.SinkFactory = ctrlSF

	flavor := base.FS.LocalPathFlavor()
	destA, _ := pathalg.LocalRootedDestFromComponentsFor(flavor, "dir", "a.bin")
	partA, _ := destA.WithSuffix(DefaultPartSuffix)
	destB, _ := pathalg.LocalRootedDestFromComponentsFor(flavor, "dir", "b.bin")
	partB, _ := destB.WithSuffix(DefaultPartSuffix)

	const lenA = 64 * kiB
	const lenB = 64 * kiB
	files := []transferFileItem{
		{Index: 0, RelPath: destA, PartDest: partA, Length: lenA, Selected: true, VirtualStart: 0},
		{Index: 1, RelPath: destB, PartDest: partB, Length: lenB, Selected: true, VirtualStart: lenA},
	}

	sess := &Session{
		base:        baseCtrl,
		workDir:     dir,
		valid:       true,
		totalLength: lenA + lenB,
		fileLayouts: []fileVirtualLayout{
			{virtualStart: 0, length: lenA, selected: true},
			{virtualStart: lenA, length: lenB, selected: true},
		},
	}
	pool := newFileSinkPool(sess, files)
	ctx := context.Background()

	sinkA1, err := pool.acquire(ctx, 0)
	if err != nil {
		t.Fatalf("acquire(A1): %v", err)
	}
	sinkA2, err := pool.acquire(ctx, 0)
	if err != nil || sinkA1 != sinkA2 {
		t.Fatalf("acquire(A2) = (%v, %v), want shared sinkA1", sinkA2, err)
	}
	sinkB, err := pool.acquire(ctx, 1)
	if err != nil || pool.openCount() != 2 {
		t.Fatalf("acquire(B) err=%v openCount=%d", err, pool.openCount())
	}

	if err := sinkA1.Submit(ctx, 0, makeTestPayload(lenA, 0x11)); err != nil {
		t.Fatalf("Submit(A): %v", err)
	}
	if err := sinkB.Submit(ctx, 0, makeTestPayload(lenB, 0x22)); err != nil {
		t.Fatalf("Submit(B): %v", err)
	}
	pool.onFileAckFlushed(0, 0, lenA)
	pool.onFileAckFlushed(1, 0, lenB)

	syncFailB := errors.New("injected sync failure on B")
	ctrlSF.setSyncErr(partB.SlashPath(), syncFailB)

	if err := pool.release(ctx, 0, false); err != nil || pool.openCount() != 2 {
		t.Fatalf("first release(A) err=%v openCount=%d", err, pool.openCount())
	}
	if err := pool.release(ctx, 0, true); err != nil || pool.openCount() != 1 {
		t.Fatalf("second release(A) err=%v openCount=%d", err, pool.openCount())
	}

	snapAfterA, metricsAfterA := sess.Snapshot()
	if snapAfterA.CompletedLength != lenA || len(metricsAfterA.FileCompletedLengths) != 2 ||
		metricsAfterA.FileCompletedLengths[0] != lenA || metricsAfterA.FileCompletedLengths[1] != 0 {
		t.Fatalf("Sync on A leaked into B durable state: snap=%+v metrics=%+v", snapAfterA, metricsAfterA)
	}

	if err := pool.syncDirty(ctx); !errors.Is(err, syncFailB) {
		t.Fatalf("syncDirty(B fail) = %v, want %v", err, syncFailB)
	}
	if snap, metrics := sess.Snapshot(); metrics.FileCompletedLengths[1] != 0 || snap.CompletedLength != lenA {
		t.Fatalf("File B promoted despite Sync failure: snap=%+v metrics=%+v", snap, metrics)
	}

	ctrlSF.setSyncErr(partB.SlashPath(), nil)
	if err := pool.syncDirty(ctx); err != nil {
		t.Fatalf("syncDirty(B ok): %v", err)
	}
	if snap, metrics := sess.Snapshot(); snap.CompletedLength != lenA+lenB || metrics.FileCompletedLengths[1] != lenB {
		t.Fatalf("expected both files durable after B sync, got snap=%+v metrics=%+v", snap, metrics)
	}
	sess.activeConns.Store(4)
	sess.progMu.Lock()
	sess.metrics.DownloadSpeed = 9999
	sess.progMu.Unlock()
	sess.stopped.Store(true)
	if _, stoppedMetrics := sess.Snapshot(); stoppedMetrics.DownloadSpeed != 0 || stoppedMetrics.Connections != 0 ||
		!slices.Equal(stoppedMetrics.FileCompletedLengths, []int64{lenA, lenB}) {
		t.Fatalf("stopped Snapshot metrics = %+v, want speeds/conns=0 and FileCompletedLengths=[%d %d]", stoppedMetrics, lenA, lenB)
	}
	if err := pool.finalizeAll(ctx, true); err != nil || pool.openCount() != 0 {
		t.Fatalf("finalizeAll err=%v openCount=%d", err, pool.openCount())
	}

	testFoundationPoolPauseRaceAndBoundedFinalize(t)
}

type pauseRetryTestSink struct {
	ports.DiskSink
	firstFlushCanceled atomic.Bool
	secondFlushOK      atomic.Bool
}

func (s *pauseRetryTestSink) FlushAndSync(ctx context.Context) error {
	if s.firstFlushCanceled.CompareAndSwap(false, true) && ctx.Err() != nil {
		return ctx.Err()
	}
	err := s.DiskSink.FlushAndSync(ctx)
	if err == nil {
		s.secondFlushOK.Store(true)
	}
	return err
}

func testFoundationPoolPauseRaceAndBoundedFinalize(t *testing.T) {
	t.Helper()
	base, dir := newValidatedTestInfra(t)
	flavor := base.FS.LocalPathFlavor()
	dest, _ := pathalg.LocalRootedDestFromComponentsFor(flavor, "pause-race.bin")
	part, _ := dest.WithSuffix(DefaultPartSuffix)

	sess := &Session{
		base:        base,
		workDir:     dir,
		valid:       true,
		totalLength: 32 * kiB,
	}
	files := []transferFileItem{{Index: 0, RelPath: dest, PartDest: part, Length: 32 * kiB, Selected: true}}
	pool := newFileSinkPool(sess, files)

	rawSink, err := pool.acquire(context.Background(), 0)
	if err != nil {
		t.Fatalf("acquire(pause-race): %v", err)
	}
	if err := rawSink.Submit(context.Background(), 0, makeTestPayload(32*kiB, 0xCC)); err != nil {
		t.Fatalf("Submit(pause-race): %v", err)
	}

	// Simulate wCtx canceled mid-FlushAndSync after pauseRequested is set: must retry and commit durable!
	sess.pauseRequested.Store(true)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	wrapped := &pauseRetryTestSink{DiskSink: rawSink}
	if err := pool.flushAndCloseEntry(canceledCtx, 0, wrapped, true); err != nil {
		t.Fatalf("flushAndCloseEntry(pause race): %v", err)
	}
	if !wrapped.secondFlushOK.Load() {
		t.Fatal("expected flushAndCloseEntry to retry FlushAndSync on pauseRequested")
	}
	if snap, _ := sess.Snapshot(); snap.CompletedLength != 32*kiB {
		t.Fatalf("durable completed after pause-race retry = %d, want %d", snap.CompletedLength, 32*kiB)
	}

	// Simulate an entry stuck in closing state: finalizeAll must respect ctx deadline rather than hanging.
	stuckPool := newFileSinkPool(sess, files)
	stuckCh := make(chan struct{})
	stuckPool.mu.Lock()
	stuckPool.sinks[0] = &pooledSinkEntry{closing: true, closedCh: stuckCh}
	stuckPool.mu.Unlock()
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if fErr := stuckPool.finalizeAll(shortCtx, false); !errors.Is(fErr, context.DeadlineExceeded) {
		t.Fatalf("finalizeAll(stuck) = %v, want context.DeadlineExceeded", fErr)
	}
}

func TestFoundation_RecursivePlanResolutionCollisionsAndGuards(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("determinism_roots_and_select_file", testFoundationRecursiveDeterminismAndSelection)
	t.Run("windows_collisions_file_vs_dir_and_part_budget", testFoundationRecursiveCollisions)
	t.Run("fail_closed_guards", testFoundationRecursiveGuards)
}

func testFoundationRecursiveDeterminismAndSelection(t *testing.T) {
	entries := []remoteListedEntry{
		{RelSegments: []string{"sub", "b.bin"}, RemoteKey: "sub/b.bin", Size: 200, ETag: `"e2"`, AcceptRanges: true},
		{RelSegments: []string{"a.bin"}, RemoteKey: "a.bin", Size: 100, ETag: `"e1"`, AcceptRanges: true},
		{RelSegments: []string{"empty.txt"}, RemoteKey: "empty.txt", Size: 0, ETag: `"e0"`, AcceptRanges: true},
	}

	opts := defaultTestOpts()
	spec1, err := resolveRecursivePlan(entries, opts, "", "s3://my-bucket/releases/v2/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100)
	if err != nil {
		t.Fatalf("resolveRecursivePlan(1): %v", err)
	}
	rev := slices.Clone(entries)
	slices.Reverse(rev)
	spec2, err := resolveRecursivePlan(rev, opts, "", "s3://my-bucket/releases/v2/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100)
	if err != nil {
		t.Fatalf("resolveRecursivePlan(2): %v", err)
	}
	if spec1.ManifestETag != spec2.ManifestETag || !strings.HasPrefix(spec1.ManifestETag, "manifest:sha256:") {
		t.Fatalf("manifest ETag mismatch: %q vs %q", spec1.ManifestETag, spec2.ManifestETag)
	}
	if spec1.Name != "v2" || spec1.TotalLength != 300 || !spec1.AcceptRanges {
		t.Fatalf("unexpected spec1 metadata: %+v", spec1)
	}
	if spec1.Files[0].RelPath.SlashPath() != "v2/a.bin" || spec1.Files[0].VirtualStart != 0 ||
		spec1.Files[1].RelPath.SlashPath() != "v2/empty.txt" || spec1.Files[1].VirtualStart != 100 ||
		spec1.Files[2].RelPath.SlashPath() != "v2/sub/b.bin" || spec1.Files[2].VirtualStart != 100 {
		t.Fatalf("unexpected virtual layout: %+v", spec1.Files)
	}

	specRootS3, err := resolveRecursivePlan(entries[:1], opts, "", "s3://release-bucket/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100)
	if err != nil || specRootS3.Name != "release-bucket" {
		t.Fatalf("s3 root spec = (%+v, %v)", specRootS3, err)
	}
	specRootFTP, err := resolveRecursivePlan(entries[:1], opts, "", "ftp://alice:topsecret@files.example.org:21/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100)
	if err != nil || specRootFTP.Name != "files.example.org" || strings.Contains(specRootFTP.Files[0].RelPath.SlashPath(), "topsecret") {
		t.Fatalf("ftp root spec = (%+v, %v)", specRootFTP, err)
	}

	optsOut := defaultTestOpts()
	optsOut.Out = algebraic.Some("backups/daily")
	specOut, err := resolveRecursivePlan(entries[:1], optsOut, "", "s3://bucket/dir/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100)
	if err != nil || specOut.Files[0].RelPath.SlashPath() != "backups/daily/sub/b.bin" {
		t.Fatalf("opts.Out recursive path = (%+v, %v)", specOut, err)
	}
	optsBadOut := defaultTestOpts()
	optsBadOut.Out = algebraic.Some("../escape")
	if _, err := resolveRecursivePlan(entries[:1], optsBadOut, "", "s3://bucket/dir/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100); !errors.Is(err, pathalg.ErrPathTraversal) {
		t.Fatalf("traversal opts.Out = %v, want ErrPathTraversal", err)
	}

	sel, _ := option.ParseFileSelection("0,2")
	optsSel := defaultTestOpts()
	optsSel.SelectFile = algebraic.Some(sel)
	specSel, err := resolveRecursivePlan(entries, optsSel, "root", "s3://bucket/root/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100)
	if err != nil || specSel.TotalLength != 300 || !specSel.Files[0].Selected || specSel.Files[1].Selected || !specSel.Files[2].Selected {
		t.Fatalf("unexpected select-file result: err=%v spec=%+v", err, specSel)
	}
	if specSel.Files[0].Index != 0 || specSel.Files[1].Index != 1 || specSel.Files[2].Index != 2 {
		t.Fatalf("expected 0-based recursive indices [0,1,2], got %+v", specSel.Files)
	}
	if specSel.ManifestETag == spec1.ManifestETag {
		t.Fatal("manifest ETag must change when select-file changes")
	}
	selNone, _ := option.ParseFileSelection("99")
	optsSel.SelectFile = algebraic.Some(selNone)
	if _, err := resolveRecursivePlan(entries, optsSel, "root", "s3://bucket/root/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("unmatched select-file = %v, want ErrInvalidArgument", err)
	}
}

func testFoundationRecursiveCollisions(t *testing.T) {
	opts := defaultTestOpts()
	longLeaf := strings.Repeat("a", 248) + ".bin"
	collideEntries := []remoteListedEntry{
		{RelSegments: []string{"README.md"}, RemoteKey: "1", Size: 10},
		{RelSegments: []string{"readme.md"}, RemoteKey: "2", Size: 20},
		{RelSegments: []string{"foo"}, RemoteKey: "3", Size: 30},
		{RelSegments: []string{"foo", "child.txt"}, RemoteKey: "4", Size: 40},
		{RelSegments: []string{"CON"}, RemoteKey: "5", Size: 50},
		{RelSegments: []string{longLeaf}, RemoteKey: "6", Size: 60},
		{RelSegments: []string{longLeaf + "extra"}, RemoteKey: "7", Size: 70},
	}
	specWin, err := resolveRecursivePlan(collideEntries, opts, "winroot", "s3://b/winroot/", DefaultPartSuffix, pathalg.LocalPathFlavorWindows, 16, 100)
	if err != nil {
		t.Fatalf("resolveRecursivePlan(windows collisions): %v", err)
	}
	seenWin := make(map[string]struct{})
	for _, f := range specWin.Files {
		k := strings.ToLower(f.RelPath.SlashPath())
		if _, dup := seenWin[k]; dup {
			t.Fatalf("duplicate Windows path after dedup: %s", f.RelPath.SlashPath())
		}
		seenWin[k] = struct{}{}
		if _, sufErr := f.RelPath.WithSuffix(DefaultPartSuffix); sufErr != nil {
			t.Fatalf("deduped path %s failed WithSuffix: %v", f.RelPath.SlashPath(), sufErr)
		}
	}
	if specWin.Files[2].RelPath.SlashPath() == "winroot/foo" {
		t.Fatalf("expected file 'foo' to be renamed to avoid dir collision, got %s", specWin.Files[2].RelPath.SlashPath())
	}

	// PartDest vs directory collision: "foo.part/child.txt" + "foo" must not leave PartDest == "root/foo.part"!
	base, dir := newValidatedTestInfra(t)
	partDirEntries := []remoteListedEntry{
		{RelSegments: []string{"foo.part", "child.txt"}, RemoteKey: "foo.part/child.txt", Size: 16, AcceptRanges: true},
		{RelSegments: []string{"foo"}, RemoteKey: "foo", Size: 16, AcceptRanges: true},
	}
	specPartDir, err := resolveRecursivePlan(partDirEntries, opts, "root", "s3://b/root/", DefaultPartSuffix, base.FS.LocalPathFlavor(), 16, 100)
	if err != nil {
		t.Fatalf("resolveRecursivePlan(part-vs-dir): %v", err)
	}
	for _, f := range specPartDir.Files {
		if f.PartDest.SlashPath() == "root/foo.part" {
			t.Fatalf("PartDest collided with directory root/foo.part: %+v", f)
		}
		sink, openErr := base.SinkFactory.OpenSink(context.Background(), ports.DiskSinkConfig{
			Dir: dir, Dest: f.PartDest, TotalLength: f.Length,
		})
		if openErr != nil {
			t.Fatalf("OpenSink(%s) failed: %v", f.PartDest.SlashPath(), openErr)
		}
		_ = sink.Close()
	}

	// Manifest ETag must include RemoteKey even when sanitized RelPath/Length/ETag match.
	e1 := []remoteListedEntry{{RelSegments: []string{"a:b.txt"}, RemoteKey: "a:b.txt", Size: 10}}
	m1, err := resolveRecursivePlan(e1, opts, "r", "ftp://h/r/", DefaultPartSuffix, pathalg.LocalPathFlavorWindows, 16, 100)
	if err != nil {
		t.Fatalf("resolveRecursivePlan(m1): %v", err)
	}
	e2 := []remoteListedEntry{{RelSegments: []string{"a?b.txt"}, RemoteKey: "a?b.txt", Size: 10}}
	m2, err := resolveRecursivePlan(e2, opts, "r", "ftp://h/r/", DefaultPartSuffix, pathalg.LocalPathFlavorWindows, 16, 100)
	if err != nil {
		t.Fatalf("resolveRecursivePlan(m2): %v", err)
	}
	if m1.Files[0].RelPath.SlashPath() != m2.Files[0].RelPath.SlashPath() {
		t.Fatalf("expected identical sanitized Windows RelPath, got %q vs %q", m1.Files[0].RelPath.SlashPath(), m2.Files[0].RelPath.SlashPath())
	}
	if m1.ManifestETag == m2.ManifestETag {
		t.Fatal("manifest ETag must differ when RemoteKey differs")
	}
}

func testFoundationRecursiveGuards(t *testing.T) {
	opts := defaultTestOpts()
	entries := []remoteListedEntry{
		{RelSegments: []string{"a.bin"}, RemoteKey: "a.bin", Size: 10},
		{RelSegments: []string{"b.bin"}, RemoteKey: "b.bin", Size: 20},
	}
	if _, err := resolveRecursivePlan(nil, opts, "r", "s3://b/r/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100); !errors.Is(err, ErrEmptyDirectory) {
		t.Fatalf("empty entries = %v, want ErrEmptyDirectory", err)
	}
	cs, _ := option.ParseChecksum("sha-256=" + strings.Repeat("a", 64))
	optsCS := defaultTestOpts()
	optsCS.Checksum = algebraic.Some(cs)
	if _, err := resolveRecursivePlan(entries, optsCS, "r", "s3://b/r/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("multi-file with checksum = %v, want ErrInvalidArgument", err)
	}
	if _, err := resolveRecursivePlan(entries[:1], optsCS, "r", "s3://b/r/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100); err != nil {
		t.Fatalf("single-file dir with checksum failed: %v", err)
	}
	deepEntry := []remoteListedEntry{{RelSegments: []string{"d1", "d2", "d3", "leaf.bin"}, RemoteKey: "d1/d2/d3/leaf.bin", Size: 10}}
	if _, err := resolveRecursivePlan(deepEntry, opts, "r", "s3://b/r/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 2, 100); !errors.Is(err, ErrRecursiveLimitExceeded) {
		t.Fatalf("depth limit = %v, want ErrRecursiveLimitExceeded", err)
	}
	if _, err := resolveRecursivePlan(entries, opts, "r", "s3://b/r/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 1); !errors.Is(err, ErrRecursiveLimitExceeded) {
		t.Fatalf("file count limit = %v, want ErrRecursiveLimitExceeded", err)
	}
	for _, badSeg := range []string{"", ".", "..", "a/b", "bad\x00name"} {
		bad := []remoteListedEntry{{RelSegments: []string{badSeg}, RemoteKey: "k", Size: 1}}
		if _, err := resolveRecursivePlan(bad, opts, "r", "s3://b/r/", DefaultPartSuffix, pathalg.LocalPathFlavorPOSIX, 16, 100); err == nil {
			t.Fatalf("expected error for untrusted segment %q", badSeg)
		}
	}
}

type fakeSliceWorker struct {
	payloads     map[string][]byte
	fetchCalls   *atomic.Int64
	activeNow    *atomic.Int32
	peakActive   *atomic.Int32
	fetchedSpans *[]fetchedSpan
	spansMu      *sync.Mutex
	onFetch      func(workerID int, file *transferFileItem, sl *rangeSlice, write sliceWriteFunc) (handled bool, err error)
	workerID     int
	chunkSize    int
	delayPerChk  time.Duration
	clock        ports.Clock
}

type fetchedSpan struct {
	key   string
	start int64
	end   int64
}

func (w *fakeSliceWorker) recordPeakStart() func() {
	if w.activeNow == nil || w.peakActive == nil {
		return func() {}
	}
	cur := w.activeNow.Add(1)
	for {
		prev := w.peakActive.Load()
		if cur <= prev || w.peakActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	return func() { w.activeNow.Add(-1) }
}

func (w *fakeSliceWorker) FetchSlice(ctx context.Context, file *transferFileItem, sl *rangeSlice, write sliceWriteFunc) error {
	if w.fetchCalls != nil {
		w.fetchCalls.Add(1)
	}
	defer w.recordPeakStart()()
	if w.onFetch != nil {
		if handled, err := w.onFetch(w.workerID, file, sl, write); handled {
			return err
		}
	}
	data, ok := w.payloads[file.RemoteKey]
	if !ok {
		return wrapRedactedErr(ErrRemoteNotFound, "missing fake key "+file.RemoteKey, nil)
	}
	chunk := max(w.chunkSize, 8*kiB)
	off := max(sl.start, sl.readCursor.Load())
	startOff := off
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		curEnd := sl.end.Load()
		if off >= curEnd {
			break
		}
		n := min(int64(chunk), curEnd-off)
		if err := write(off, data[off:off+n]); err != nil {
			return err
		}
		off += n
		if w.delayPerChk > 0 && w.clock != nil {
			if err := w.clock.Sleep(ctx, w.delayPerChk); err != nil {
				return err
			}
		}
	}
	if w.spansMu != nil && w.fetchedSpans != nil {
		w.spansMu.Lock()
		*w.fetchedSpans = append(*w.fetchedSpans, fetchedSpan{key: file.RemoteKey, start: startOff, end: off})
		w.spansMu.Unlock()
	}
	return nil
}

func (w *fakeSliceWorker) Close() error { return nil }

func TestFoundation_RunTransferPlanStealRetryCapFallbackAndLimits(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("multi_worker_steal_and_non_contiguous_resume", testFoundationMultiWorkerStealResume)
	t.Run("transient_retry_and_conn_limit_scale_down", testFoundationRetryAndConnLimitScaleDown)
	t.Run("range_not_supported_fallback_single_stream", testFoundationExplicitRangeFallback)
	t.Run("auto_fallback_and_max_tries_exhausted", testFoundationAutoFallbackAndExhaustion)
}

func testFoundationMultiWorkerStealResume(t *testing.T) {
	base, dir := newValidatedTestInfra(t)
	payload := makeTestPayload(256*kiB, 0x33)
	wantSum := sha256.Sum256(payload)

	dest, _ := pathalg.LocalRootedDestFromComponentsFor(base.FS.LocalPathFlavor(), "big.bin")
	partDest, _ := dest.WithSuffix(DefaultPartSuffix)
	seed := make([]byte, 160*kiB)
	copy(seed[0:32*kiB], payload[0:32*kiB])
	copy(seed[128*kiB:160*kiB], payload[128*kiB:160*kiB])
	writeFileBytes(t, base.FS, dir, partDest, seed)

	priorSegs := mustIntervalSet(t,
		interval.Range{Start: 0, End: 32 * kiB},
		interval.Range{Start: 128 * kiB, End: 160 * kiB},
	)
	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/big.bin")
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	tk.Progress = task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: 64 * kiB,
		Segments:        priorSegs,
		ETag:            `"etag-1"`,
		AcceptRanges:    true,
	}

	opts := defaultTestOpts()
	opts.Split = 4
	opts.MaxConnectionPerServer = 4
	ms, _ := option.NewByteSize(32 * kiB)
	opts.MinSplitSize = ms

	spyGL := &spyGlobalLimiter{}
	life := newEngineLifecycle()
	life.setGlobalDownloadLimiter(spyGL)

	var activeNow, peakActive atomic.Int32
	var spansMu sync.Mutex
	var spans []fetchedSpan
	cb := newTestCallbacks()

	sess, err := startSession(context.Background(), base, task.ProtocolS3, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		plan, complete, pErr := s.prepareSingleFilePlan(ctx, remoteResource{
			SuggestedName: "big.bin",
			TotalLength:   int64(len(payload)),
			ETag:          `"etag-1"`,
			AcceptRanges:  true,
		}, "big.bin")
		if pErr != nil || complete {
			return pErr
		}
		return s.runTransferPlan(ctx, plan, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads:     map[string][]byte{"big.bin": payload},
				activeNow:    &activeNow,
				peakActive:   &peakActive,
				fetchedSpans: &spans,
				spansMu:      &spansMu,
				workerID:     wid,
				chunkSize:    8 * kiB,
				delayPerChk:  3 * time.Millisecond,
				clock:        base.Clock,
			}, nil
		}, nil)
	})
	if err != nil {
		t.Fatalf("startSession: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if peakActive.Load() < 2 {
		t.Fatalf("expected multi-worker concurrency >= 2, got peak=%d", peakActive.Load())
	}
	for _, sp := range spans {
		if sp.start < 32*kiB || (sp.start < 160*kiB && sp.end > 128*kiB) {
			t.Fatalf("re-downloaded already covered bytes: %+v", sp)
		}
	}
	if spyGL.bytes.Load() != 192*kiB {
		t.Fatalf("global limiter paced %d bytes, want %d", spyGL.bytes.Load(), 192*kiB)
	}
	gotSum, gotSz := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSz != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("non-contiguous resumed file mismatch: size=%d", gotSz)
	}
}

func testFoundationRetryAndConnLimitScaleDown(t *testing.T) {
	base, dir := newValidatedTestInfra(t)
	payload := makeTestPayload(128*kiB, 0x44)
	wantSum := sha256.Sum256(payload)

	tk := makeExtTask(t, task.ProtocolFTP, dir, "ftp://127.0.0.1/data.bin")
	opts := defaultTestOpts()
	opts.Split = 4
	opts.MaxConnectionPerServer = 4
	opts.MaxTries = 4
	opts.RetryWait = algebraic.FromStdDuration(5 * time.Millisecond)
	ms, _ := option.NewByteSize(32 * kiB)
	opts.MinSplitSize = ms

	var w0Injected atomic.Bool
	life := newEngineLifecycle()
	cb := newTestCallbacks()
	sess, err := startSession(context.Background(), base, task.ProtocolFTP, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		plan, complete, pErr := s.prepareSingleFilePlan(ctx, remoteResource{
			SuggestedName: "data.bin",
			TotalLength:   int64(len(payload)),
			AcceptRanges:  true,
		}, "data.bin")
		if pErr != nil || complete {
			return pErr
		}
		return s.runTransferPlan(ctx, plan, func(_ context.Context, wid int) (sliceWorker, error) {
			if wid > 0 {
				return nil, wrapRedactedErr(errConnLimitReached, "421 too many connections", nil)
			}
			return &fakeSliceWorker{
				payloads: map[string][]byte{"data.bin": payload},
				workerID: wid,
				onFetch: func(_ int, _ *transferFileItem, sl *rangeSlice, write sliceWriteFunc) (bool, error) {
					if w0Injected.CompareAndSwap(false, true) {
						if err := write(sl.start, payload[sl.start:sl.start+16*kiB]); err != nil {
							return true, err
						}
						return true, newTransientTransferErr("503 temporary", nil, 5*time.Millisecond)
					}
					return false, nil
				},
			}, nil
		}, nil)
	})
	if err != nil {
		t.Fatalf("startSession: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	gotSum, gotSz := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSz != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("scale-down + retry SHA-256 mismatch: size=%d", gotSz)
	}
}

func testFoundationExplicitRangeFallback(t *testing.T) {
	base, dir := newValidatedTestInfra(t)
	payload := makeTestPayload(96*kiB, 0x55)
	wantSum := sha256.Sum256(payload)

	tk := makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://127.0.0.1/noranges.bin")
	opts := defaultTestOpts()
	opts.Split = 3
	opts.MaxConnectionPerServer = 3
	ms, _ := option.NewByteSize(32 * kiB)
	opts.MinSplitSize = ms

	var fallbackCalled atomic.Bool
	life := newEngineLifecycle()
	cb := newTestCallbacks()
	sess, err := startSession(context.Background(), base, task.ProtocolWebDAV, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		plan, complete, pErr := s.prepareSingleFilePlan(ctx, remoteResource{
			SuggestedName: "noranges.bin",
			TotalLength:   int64(len(payload)),
			AcceptRanges:  true,
		}, "noranges.bin")
		if pErr != nil || complete {
			return pErr
		}
		return s.runTransferPlan(ctx, plan, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads: map[string][]byte{"noranges.bin": payload},
				workerID: wid,
				onFetch: func(_ int, _ *transferFileItem, _ *rangeSlice, _ sliceWriteFunc) (bool, error) {
					return true, errRangeNotSupported
				},
			}, nil
		}, func(fbCtx context.Context) error {
			fallbackCalled.Store(true)
			_, err := s.streamFromReader(fbCtx, bytes.NewReader(payload), 0, int64(len(payload)))
			return err
		})
	})
	if err != nil {
		t.Fatalf("startSession: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if !fallbackCalled.Load() {
		t.Fatal("expected single-stream fallback to be invoked")
	}
	gotSum, gotSz := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSz != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("fallback SHA-256 mismatch: size=%d", gotSz)
	}
}

func testFoundationAutoFallbackAndExhaustion(t *testing.T) {
	base, dir := newValidatedTestInfra(t)
	payload := makeTestPayload(64*kiB, 0x66)
	wantSum := sha256.Sum256(payload)

	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/auto-fb.bin")
	opts := defaultTestOpts()
	opts.Split = 2
	opts.MaxConnectionPerServer = 2
	ms, _ := option.NewByteSize(16 * kiB)
	opts.MinSplitSize = ms

	life := newEngineLifecycle()
	cb := newTestCallbacks()
	sess, err := startSession(context.Background(), base, task.ProtocolS3, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		plan, complete, pErr := s.prepareSingleFilePlan(ctx, remoteResource{
			SuggestedName: "auto-fb.bin",
			TotalLength:   int64(len(payload)),
			AcceptRanges:  true,
		}, "auto-fb.bin")
		if pErr != nil || complete {
			return pErr
		}
		return s.runTransferPlan(ctx, plan, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads: map[string][]byte{"auto-fb.bin": payload},
				workerID: wid,
				onFetch: func(_ int, file *transferFileItem, _ *rangeSlice, _ sliceWriteFunc) (bool, error) {
					if file.AcceptRanges {
						return true, errRangeNotSupported
					}
					return false, nil
				},
			}, nil
		}, nil)
	})
	if err != nil {
		t.Fatalf("startSession(auto-fb): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	gotSum, gotSz := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSz != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("auto-fallback SHA-256 mismatch: size=%d", gotSz)
	}

	dir2, _ := osfs.ResolveLocalDir(t.TempDir())
	optsFail := defaultTestOpts()
	optsFail.Split = 1
	optsFail.MaxConnectionPerServer = 1
	optsFail.MaxTries = 2
	optsFail.RetryWait = algebraic.FromStdDuration(2 * time.Millisecond)
	cbFail := newTestCallbacks()
	tkFail := makeExtTask(t, task.ProtocolS3, dir2, "s3://bucket/fail.bin")
	sessFail, err := startSession(context.Background(), base, task.ProtocolS3, func(string) bool { return true }, &life, tkFail, optsFail, cbFail, func(ctx context.Context, s *Session) error {
		plan, complete, pErr := s.prepareSingleFilePlan(ctx, remoteResource{
			SuggestedName: "fail.bin",
			TotalLength:   32 * kiB,
			AcceptRanges:  true,
		}, "fail.bin")
		if pErr != nil || complete {
			return pErr
		}
		return s.runTransferPlan(ctx, plan, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				workerID: wid,
				onFetch: func(_ int, _ *transferFileItem, _ *rangeSlice, _ sliceWriteFunc) (bool, error) {
					return true, newTransientTransferErr("503 https://u:pass123@host/fail.bin", nil, 0)
				},
			}, nil
		}, nil)
	})
	if err != nil {
		t.Fatalf("startSession(exhaust): %v", err)
	}
	_, gotErr := cbFail.waitError(t, 10*time.Second)
	_ = sessFail.Cancel(context.Background())
	if !isTransientTransferErr(gotErr) || strings.Contains(gotErr.Error(), "pass123") {
		t.Fatalf("exhausted retry error = %v, want redacted transient error", gotErr)
	}
}

func TestFoundation_RecursiveDownloadFDLimitAndResumeReconciliation(t *testing.T) {
	defer verifyNoLeaks(t)

	base, dir := newValidatedTestInfra(t)
	ctrlSF := newControllableSinkFactory(base.SinkFactory)
	baseCtrl := base
	baseCtrl.SinkFactory = ctrlSF

	const numWorkers = 3
	entries, payloads := buildRecursiveTestDataset(12)

	opts := defaultTestOpts()
	opts.Split = numWorkers
	opts.MaxConnectionPerServer = numWorkers
	ms, _ := option.NewByteSize(16 * kiB)
	opts.MinSplitSize = ms

	life := newEngineLifecycle()
	cb := newTestCallbacks()
	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/dataset/")
	sess, err := startSession(context.Background(), baseCtrl, task.ProtocolS3, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		return s.runRecursivePlan(ctx, "dataset", entries, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads:    payloads,
				workerID:    wid,
				chunkSize:   8 * kiB,
				delayPerChk: 2 * time.Millisecond,
				clock:       baseCtrl.Clock,
			}, nil
		})
	})
	if err != nil {
		t.Fatalf("startSession(recursive): %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	_, finalMetrics := sess.Snapshot()
	_ = sess.Cancel(context.Background())

	ctrlSF.mu.Lock()
	peak, activeAfter := ctrlSF.peakActive, ctrlSF.active
	ctrlSF.mu.Unlock()
	if peak > numWorkers || activeAfter != 0 {
		t.Fatalf("sink pool bounds violated: peak=%d (cap=%d) activeAfter=%d", peak, numWorkers, activeAfter)
	}
	verifyRecursiveDatasetOnDisk(t, base.FS, dir, meta, finalMetrics, entries, payloads)

	testFoundationRecursivePartialResume(t, base, dir, opts, meta, entries, payloads)
	testFoundationNonRangeRecursiveResume(t)
	testFoundationRecursiveRangeFallback(t)
}

func makeRecursiveFallbackOnFetch(
	ctx context.Context,
	sess *Session,
	clock ports.Clock,
	d0 []byte,
	lenD1 int64,
	f0FetchCount *atomic.Int32,
	f1Triggered *atomic.Bool,
) func(int, *transferFileItem, *rangeSlice, sliceWriteFunc) (bool, error) {
	wantF0 := int64(len(d0))
	return func(_ int, file *transferFileItem, sl *rangeSlice, write sliceWriteFunc) (bool, error) {
		if file.RemoteKey == "f0" {
			f0FetchCount.Add(1)
			if err := write(0, d0); err != nil {
				return true, err
			}
			return true, nil
		}
		if file.AcceptRanges {
			deadline := clock.Now().Add(5 * time.Second)
			for ctx.Err() == nil && clock.Now().Before(deadline) {
				_, metrics := sess.Snapshot()
				if len(metrics.FileCompletedLengths) > 0 && metrics.FileCompletedLengths[0] >= wantF0 {
					break
				}
				_ = clock.Sleep(ctx, time.Millisecond)
			}
			f1Triggered.Store(true)
			return true, errRangeNotSupported
		}
		if sl.start != 0 || sl.end.Load() != lenD1 {
			return true, fmt.Errorf("expected full non-ranged slice [0,%d), got [%d,%d)", lenD1, sl.start, sl.end.Load())
		}
		return false, nil
	}
}

func testFoundationRecursiveRangeFallback(t *testing.T) {
	t.Helper()
	base, dir := newValidatedTestInfra(t)
	d0 := makeTestPayload(16*kiB, 0xD0)
	d1 := makeTestPayload(64*kiB, 0xD1)
	payloads := map[string][]byte{"f0": d0, "f1": d1}
	entries := []remoteListedEntry{
		{RelSegments: []string{"f0.bin"}, RemoteKey: "f0", Size: int64(len(d0)), AcceptRanges: true},
		{RelSegments: []string{"f1.bin"}, RemoteKey: "f1", Size: int64(len(d1)), AcceptRanges: true},
	}

	opts := defaultTestOpts()
	opts.Split = 2
	opts.MaxConnectionPerServer = 2
	ms, _ := option.NewByteSize(16 * kiB)
	opts.MinSplitSize = ms

	var f1TriggeredFallback atomic.Bool
	var f0FetchCount atomic.Int32
	life := newEngineLifecycle()
	cb := newTestCallbacks()
	tk := makeExtTask(t, task.ProtocolFTP, dir, "ftp://host/fallback-dir/")
	sess, err := startSession(context.Background(), base, task.ProtocolFTP, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		onFetch := makeRecursiveFallbackOnFetch(ctx, s, base.Clock, d0, int64(len(d1)), &f0FetchCount, &f1TriggeredFallback)
		return s.runRecursivePlan(ctx, "fallback-dir", entries, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{payloads: payloads, workerID: wid, onFetch: onFetch}, nil
		})
	})
	if err != nil {
		t.Fatalf("startSession(recursive range fallback): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if !f1TriggeredFallback.Load() || meta.AcceptRanges || !meta.ResetProgress || f0FetchCount.Load() != 1 {
		t.Fatalf("unexpected fallback result: triggered=%v acceptRanges=%v reset=%v f0Fetches=%d",
			f1TriggeredFallback.Load(), meta.AcceptRanges, meta.ResetProgress, f0FetchCount.Load())
	}
	for i, key := range []string{"f0", "f1"} {
		want := payloads[key]
		gotSum, gotSz := readPartSHA256(t, base.FS, dir, meta.Files[i].RelPath)
		if gotSz != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("fallback file %s mismatch: size=%d", key, gotSz)
		}
	}
}

func buildRecursiveTestDataset(count int) ([]remoteListedEntry, map[string][]byte) {
	payloads := make(map[string][]byte, count)
	entries := make([]remoteListedEntry, 0, count)
	for i := range count {
		key := fmt.Sprintf("dir/file-%02d.bin", i)
		var data []byte
		if i > 0 {
			data = makeTestPayload(24*kiB, byte(i+1))
		}
		payloads[key] = data
		entries = append(entries, remoteListedEntry{
			RelSegments:  []string{"sub", fmt.Sprintf("file-%02d.bin", i)},
			RemoteKey:    key,
			Size:         int64(len(data)),
			ETag:         fmt.Sprintf(`"e-%d"`, i),
			AcceptRanges: true,
		})
	}
	return entries, payloads
}

func verifyRecursiveDatasetOnDisk(
	t *testing.T,
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	meta ports.ResolvedMetadata,
	metrics task.TaskLiveMetrics,
	entries []remoteListedEntry,
	payloads map[string][]byte,
) {
	t.Helper()
	if len(metrics.FileCompletedLengths) != len(entries) {
		t.Fatalf("FileCompletedLengths len = %d, want %d", len(metrics.FileCompletedLengths), len(entries))
	}
	for i, tf := range meta.Files {
		want := payloads[entries[i].RemoteKey]
		gotSum, gotSz := readPartSHA256(t, fs, dir, tf.RelPath)
		if gotSz != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("file %d (%s) mismatch: got size=%d want=%d", i, tf.RelPath.SlashPath(), gotSz, len(want))
		}
		if metrics.FileCompletedLengths[i] != int64(len(want)) {
			t.Fatalf("FileCompletedLengths[%d] = %d, want %d", i, metrics.FileCompletedLengths[i], len(want))
		}
	}
}

func testFoundationRecursivePartialResume(
	t *testing.T,
	base BaseConfig,
	dir pathalg.LocalDir,
	opts option.EffectiveTaskOptions,
	meta ports.ResolvedMetadata,
	entries []remoteListedEntry,
	payloads map[string][]byte,
) {
	t.Helper()
	part2, _ := meta.Files[2].RelPath.WithSuffix(DefaultPartSuffix)
	part3, _ := meta.Files[3].RelPath.WithSuffix(DefaultPartSuffix)
	if err := base.FS.WithRoot(dir, func(root ports.RootHandle) error {
		return root.Remove(part2)
	}); err != nil {
		t.Fatalf("remove part2: %v", err)
	}
	writeFileBytes(t, base.FS, dir, part3, payloads[entries[3].RemoteKey][:8*kiB])

	priorSegs := mustIntervalSet(t,
		interval.Range{Start: 0, End: 56 * kiB},
		interval.Range{Start: 72 * kiB, End: 11 * 24 * kiB},
	)
	tkResume := makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/dataset/")
	tkResume.Progress = task.TaskProgress{
		TotalLength:     meta.TotalLength,
		CompletedLength: priorSegs.TotalCovered(),
		Segments:        priorSegs,
		ETag:            meta.ETag,
		AcceptRanges:    true,
	}

	var spansMu sync.Mutex
	var resumedSpans []fetchedSpan
	life := newEngineLifecycle()
	cbRes := newTestCallbacks()
	sessRes, err := startSession(context.Background(), base, task.ProtocolS3, func(string) bool { return true }, &life, tkResume, opts, cbRes, func(ctx context.Context, s *Session) error {
		return s.runRecursivePlan(ctx, "dataset", entries, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads:     payloads,
				workerID:     wid,
				fetchedSpans: &resumedSpans,
				spansMu:      &spansMu,
			}, nil
		})
	})
	if err != nil {
		t.Fatalf("startSession(resume): %v", err)
	}
	metaRes := cbRes.waitDone(t, 10*time.Second)
	_ = sessRes.Cancel(context.Background())

	if !metaRes.ResetProgress {
		t.Fatal("expected ResetProgress=true when file 2 .part was missing on disk")
	}
	for _, sp := range resumedSpans {
		if sp.key != entries[2].RemoteKey && (sp.key != entries[3].RemoteKey || sp.start < 8*kiB) {
			t.Fatalf("unexpected fetched span during resume: %+v", sp)
		}
	}
	for _, idx := range []int{2, 3} {
		want := payloads[entries[idx].RemoteKey]
		gotSum, gotSz := readPartSHA256(t, base.FS, dir, metaRes.Files[idx].RelPath)
		if gotSz != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("resumed file %d mismatch: size=%d", idx, gotSz)
		}
	}
}

func testFoundationNonRangeRecursiveResume(t *testing.T) {
	t.Helper()
	base, dir := newValidatedTestInfra(t)
	d0 := makeTestPayload(16*kiB, 0xA1)
	d1 := makeTestPayload(16*kiB, 0xB2)
	payloads := map[string][]byte{"k0": d0, "k1": d1}
	entries := []remoteListedEntry{
		{RelSegments: []string{"f0.bin"}, RemoteKey: "k0", Size: int64(len(d0)), AcceptRanges: false},
		{RelSegments: []string{"f1.bin"}, RemoteKey: "k1", Size: int64(len(d1)), AcceptRanges: false},
	}
	opts := defaultTestOpts()
	opts.Split = 2
	opts.MaxConnectionPerServer = 2
	spec, err := resolveRecursivePlan(entries, opts, "nr", "ftp://host/nr/", DefaultPartSuffix, base.FS.LocalPathFlavor(), 16, 100)
	if err != nil || spec.AcceptRanges {
		t.Fatalf("resolveRecursivePlan(non-range) = (%+v, %v)", spec, err)
	}
	writeFileBytes(t, base.FS, dir, spec.Files[0].PartDest, d0)
	writeFileBytes(t, base.FS, dir, spec.Files[1].PartDest, d1[:8*kiB])

	priorSegs := mustIntervalSet(t, interval.Range{Start: 0, End: 24 * kiB})
	tk := makeExtTask(t, task.ProtocolFTP, dir, "ftp://host/nr/")
	tk.Progress = task.TaskProgress{
		TotalLength:     spec.TotalLength,
		CompletedLength: priorSegs.TotalCovered(),
		Segments:        priorSegs,
		ETag:            spec.ManifestETag,
		AcceptRanges:    false,
	}

	var spansMu sync.Mutex
	var spans []fetchedSpan
	life := newEngineLifecycle()
	cb := newTestCallbacks()
	sess, err := startSession(context.Background(), base, task.ProtocolFTP, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		return s.runRecursivePlan(ctx, "nr", entries, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads:     payloads,
				workerID:     wid,
				fetchedSpans: &spans,
				spansMu:      &spansMu,
			}, nil
		})
	})
	if err != nil {
		t.Fatalf("startSession(non-range resume): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if meta.AcceptRanges {
		t.Fatal("ResolvedMetadata.AcceptRanges = true, want false")
	}
	if len(spans) != 1 || spans[0].key != "k1" || spans[0].start != 0 || spans[0].end != int64(len(d1)) {
		t.Fatalf("non-range recursive resume fetched %+v, want only full k1 [0,%d)", spans, len(d1))
	}
}

func TestFoundation_HTTPRangeParsingAndStreamValidation(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("transport_headers_and_parsers", testFoundationHTTPParsersAndHeaders)
	t.Run("bounded_stream_responses_and_steal", testFoundationHTTPBoundedStream)
	t.Run("pause_flushes_pooled_sink", testFoundationPauseFlushesPooledSink)
}

func testFoundationHTTPParsersAndHeaders(t *testing.T) {
	defClient := newDefaultHTTPClient(nil, false)
	tr, ok := defClient.Transport.(*http.Transport)
	if !ok || tr.MaxIdleConns != 64 || tr.MaxIdleConnsPerHost != 32 || !tr.DisableCompression {
		t.Fatalf("unexpected default HTTP transport pool: %+v", tr)
	}

	if s, e, tot, err := parseStrictContentRange("bytes 10-99/100"); err != nil || s != 10 || e != 99 || tot != 100 {
		t.Fatalf("parseStrictContentRange(valid) = (%d,%d,%d,%v)", s, e, tot, err)
	}
	if s, e, tot, err := parseStrictContentRange("BYTES 0-15/*"); err != nil || s != 0 || e != 15 || tot != task.UnknownLength {
		t.Fatalf("parseStrictContentRange(wildcard) = (%d,%d,%d,%v)", s, e, tot, err)
	}
	for _, bad := range []string{"items 0-9/10", "bytes */10", "bytes 10-5/20", "bytes 0-10/10", "bytes -1-5/10", "bytes 0-5"} {
		if _, _, _, err := parseStrictContentRange(bad); err == nil {
			t.Fatalf("parseStrictContentRange(%q) succeeded, want error", bad)
		}
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"12", 12 * time.Second},
		{"999", maxRetryBackoffCap},
		{now.Add(8 * time.Second).Format(http.TimeFormat), 8 * time.Second},
		{now.Add(-5 * time.Second).Format(http.TimeFormat), 0},
	} {
		if got := parseRetryAfter(tc.raw, now); got != tc.want {
			t.Fatalf("parseRetryAfter(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	reqS3, _ := http.NewRequest(http.MethodGet, "http://example.test/obj", nil)
	sentRange, sentIfRange := applyHTTPRangeHeaders(reqS3, &transferFileItem{AcceptRanges: true, ETag: `"abc"`}, 0, 100, true)
	if !sentRange || sentIfRange != httpIfRangeNone || reqS3.Header.Get("Range") != "bytes=0-99" || reqS3.Header.Get("If-Match") != `"abc"` {
		t.Fatalf("S3 range headers mismatch: range=%q if-match=%q", reqS3.Header.Get("Range"), reqS3.Header.Get("If-Match"))
	}
	reqDAVWeak, _ := http.NewRequest(http.MethodGet, "http://example.test/obj", nil)
	sentRange, sentIfRange = applyHTTPRangeHeaders(reqDAVWeak, &transferFileItem{AcceptRanges: true, ETag: `W/"weak"`, LastModified: "Mon, 01 Jan 2024 00:00:00 GMT"}, 10, 50, false)
	if !sentRange || sentIfRange != httpIfRangeLastModified || reqDAVWeak.Header.Get("If-Range") != "Mon, 01 Jan 2024 00:00:00 GMT" {
		t.Fatalf("WebDAV weak-ETag headers mismatch: kind=%v if-range=%q", sentIfRange, reqDAVWeak.Header.Get("If-Range"))
	}
}

func newHTTPRangeTestServer(payload []byte) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok206":
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload)
		case "/short-eof":
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:8*kiB])
		case "/wildcard-oversend":
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/*", len(payload)+100))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload)
		case "/capped206":
			// Legitimately caps single 206 response to 16 KiB chunks.
			start, _, _ := parseContentRange(strings.Replace(r.Header.Get("Range"), "bytes=", "bytes ", 1) + "/*")
			if start < 0 || start >= int64(len(payload)) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			endExcl := min(start+16*kiB, int64(len(payload)))
			chunk := payload[start:endExcl]
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, endExcl-1, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(chunk)
		case "/etag-changed":
			w.Header().Set("ETag", `"v2"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload)
		case "/200-no-range":
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case "/200-missing-validator":
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case "/429":
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/412":
			w.WriteHeader(http.StatusPreconditionFailed)
		case "/401":
			w.WriteHeader(http.StatusUnauthorized)
		case "/404":
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func testFoundationHTTPBoundedStream(t *testing.T) {
	payload := makeTestPayload(64*kiB, 0x77)
	srv := newHTTPRangeTestServer(payload)
	defer srv.Close()

	file := &transferFileItem{Length: int64(len(payload)), ETag: `"v1"`, AcceptRanges: true}
	ctx := context.Background()

	slSteal := newRangeSlice(1, 0, 0, int64(len(payload)))
	resp, err := srv.Client().Get(srv.URL + "/ok206")
	if err != nil {
		t.Fatalf("GET /ok206: %v", err)
	}
	var gotBuf bytes.Buffer
	err = streamHTTPBoundedSlice(ctx, resp, file, slSteal, httpSliceExpect{
		Op: "TEST", TargetURL: srv.URL + "/ok206", ReqStart: 0, ReqEnd: int64(len(payload)), SentRange: true,
	}, func(localOff int64, data []byte) error {
		gotBuf.Write(data)
		if localOff == 0 {
			slSteal.end.Store(16 * kiB)
		}
		return nil
	})
	if err != nil || int64(gotBuf.Len()) > int64(defaultStreamBufBytes) || int64(gotBuf.Len()) < 16*kiB {
		t.Fatalf("streamHTTPBoundedSlice(steal) len=%d err=%v", gotBuf.Len(), err)
	}

	for _, tc := range []struct {
		path           string
		sentIfRange    httpIfRangeKind
		wantErr        error
		wantRetryAfter time.Duration
	}{
		{"/short-eof", httpIfRangeNone, errTransientTransfer, 0},
		{"/wildcard-oversend", httpIfRangeNone, ports.ErrSourceChanged, 0},
		{"/etag-changed", httpIfRangeNone, ports.ErrSourceChanged, 0},
		{"/200-no-range", httpIfRangeETag, errRangeNotSupported, 0},
		{"/200-missing-validator", httpIfRangeETag, ports.ErrSourceChanged, 0},
		{"/429", httpIfRangeNone, errTransientTransfer, 9 * time.Second},
		{"/412", httpIfRangeNone, ports.ErrSourceChanged, 0},
		{"/401", httpIfRangeNone, ErrAuthFailed, 0},
		{"/404", httpIfRangeNone, ErrRemoteNotFound, 0},
	} {
		r, gErr := srv.Client().Get(srv.URL + tc.path)
		if gErr != nil {
			t.Fatalf("GET %s: %v", tc.path, gErr)
		}
		sl := newRangeSlice(2, 0, 0, int64(len(payload)))
		sErr := streamHTTPBoundedSlice(ctx, r, file, sl, httpSliceExpect{
			Op: "TEST", TargetURL: srv.URL + tc.path, ReqStart: 0, ReqEnd: int64(len(payload)),
			SentRange: true, SentIfRange: tc.sentIfRange,
		}, func(int64, []byte) error { return nil })
		if !errors.Is(sErr, tc.wantErr) {
			t.Fatalf("streamHTTPBoundedSlice(%s) = %v, want %v", tc.path, sErr, tc.wantErr)
		}
		if tc.wantRetryAfter > 0 && transientRetryAfter(sErr) != tc.wantRetryAfter {
			t.Fatalf("streamHTTPBoundedSlice(%s) RetryAfter = %v, want %v", tc.path, transientRetryAfter(sErr), tc.wantRetryAfter)
		}
	}

	respOK, err := srv.Client().Get(srv.URL + "/200-no-range")
	if err != nil {
		t.Fatalf("GET /200-no-range: %v", err)
	}
	slFull := newRangeSlice(3, 0, 0, int64(len(payload)))
	var fullOut bytes.Buffer
	if err := streamHTTPBoundedSlice(ctx, respOK, file, slFull, httpSliceExpect{
		Op: "TEST", TargetURL: srv.URL + "/200-no-range", ReqStart: 0, ReqEnd: int64(len(payload)), SentRange: false,
	}, func(_ int64, data []byte) error {
		fullOut.Write(data)
		return nil
	}); err != nil || !bytes.Equal(fullOut.Bytes(), payload) {
		t.Fatalf("streamHTTPBoundedSlice(200 un-ranged) err=%v equal=%v", err, bytes.Equal(fullOut.Bytes(), payload))
	}

	doErr := classifyHTTPDoError(ctx, "S3 GET", "https://u:pw@host/obj", errors.New("connection reset by peer"))
	if !isTransientTransferErr(doErr) || strings.Contains(doErr.Error(), "pw") {
		t.Fatalf("classifyHTTPDoError = %v, want redacted transient error", doErr)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if cErr := classifyHTTPDoError(canceledCtx, "S3 GET", "https://host/obj", errors.New("aborted")); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("classifyHTTPDoError(canceled) = %v, want context.Canceled", cErr)
	}

	// Short capped 206 responses (16 KiB per response on 64 KiB file) succeed under MaxTries=1 without retry penalty.
	testFoundationCapped206UnderMaxTriesOne(t, srv, payload)
}

func testFoundationCapped206UnderMaxTriesOne(t *testing.T, srv *httptest.Server, payload []byte) {
	t.Helper()
	base, dir := newValidatedTestInfra(t)
	opts := defaultTestOpts()
	opts.Split = 1
	opts.MaxConnectionPerServer = 1
	opts.MaxTries = 1
	opts.RetryWait = algebraic.FromStdDuration(10 * time.Second)

	life := newEngineLifecycle()
	cb := newTestCallbacks()
	tk := makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://127.0.0.1/capped206")
	sess, err := startSession(context.Background(), base, task.ProtocolWebDAV, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		plan, complete, pErr := s.prepareSingleFilePlan(ctx, remoteResource{
			SuggestedName: "capped.bin",
			TotalLength:   int64(len(payload)),
			ETag:          `"v1"`,
			AcceptRanges:  true,
		}, srv.URL+"/capped206")
		if pErr != nil || complete {
			return pErr
		}
		return s.runTransferPlan(ctx, plan, func(_ context.Context, _ int) (sliceWorker, error) {
			return &httpCappedTestWorker{client: srv.Client(), clock: base.Clock}, nil
		}, nil)
	})
	if err != nil {
		t.Fatalf("startSession(capped206): %v", err)
	}
	meta := cb.waitDone(t, 5*time.Second)
	_ = sess.Cancel(context.Background())

	gotSum, gotSz := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSz != int64(len(payload)) || gotSum != sha256.Sum256(payload) {
		t.Fatalf("capped206 SHA-256 mismatch: size=%d", gotSz)
	}
}

type httpCappedTestWorker struct {
	client *http.Client
	clock  ports.Clock
}

func (w *httpCappedTestWorker) FetchSlice(ctx context.Context, file *transferFileItem, sl *rangeSlice, write sliceWriteFunc) error {
	reqStart := max(sl.start, sl.readCursor.Load())
	reqEnd := sl.end.Load()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.RemoteKey, nil)
	if err != nil {
		return err
	}
	sentRange, sentIfRange := applyHTTPRangeHeaders(req, file, reqStart, reqEnd, false)
	resp, err := w.client.Do(req)
	if err != nil {
		return classifyHTTPDoError(ctx, "TEST GET", file.RemoteKey, err)
	}
	return streamHTTPBoundedSlice(ctx, resp, file, sl, httpSliceExpect{
		Op: "TEST GET", TargetURL: file.RemoteKey, ReqStart: reqStart, ReqEnd: reqEnd,
		SentRange: sentRange, SentIfRange: sentIfRange, Clock: w.clock,
	}, write)
}

func (w *httpCappedTestWorker) Close() error { return nil }

func testFoundationPauseFlushesPooledSink(t *testing.T) {
	base, dir := newValidatedTestInfra(t)
	payload := makeTestPayload(128*kiB, 0x99)
	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/pause.bin")

	opts := defaultTestOpts()
	opts.Split = 2
	opts.MaxConnectionPerServer = 2
	ms, _ := option.NewByteSize(32 * kiB)
	opts.MinSplitSize = ms

	wroteFirst := make(chan struct{})
	var wroteOnce sync.Once
	life := newEngineLifecycle()
	cb := newTestCallbacks()
	sess, err := startSession(context.Background(), base, task.ProtocolS3, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		plan, complete, pErr := s.prepareSingleFilePlan(ctx, remoteResource{
			SuggestedName: "pause.bin",
			TotalLength:   int64(len(payload)),
			AcceptRanges:  true,
		}, "pause.bin")
		if pErr != nil || complete {
			return pErr
		}
		return s.runTransferPlan(ctx, plan, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads: map[string][]byte{"pause.bin": payload},
				workerID: wid,
				onFetch: func(_ int, _ *transferFileItem, sl *rangeSlice, write sliceWriteFunc) (bool, error) {
					if err := write(sl.start, payload[sl.start:sl.start+16*kiB]); err != nil {
						return true, err
					}
					wroteOnce.Do(func() { close(wroteFirst) })
					<-ctx.Done()
					return true, ctx.Err()
				},
			}, nil
		}, nil)
	})
	if err != nil {
		t.Fatalf("startSession(pause): %v", err)
	}
	select {
	case <-wroteFirst:
	case err := <-cb.errCh:
		t.Fatalf("unexpected OnError before pause: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first write before pause")
	}
	pauseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sess.Pause(pauseCtx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	snap, _ := sess.Snapshot()
	if snap.CompletedLength < 16*kiB || snap.Segments.TotalCovered() != snap.CompletedLength {
		t.Fatalf("Pause did not flush durable bytes: completed=%d segments=%v", snap.CompletedLength, snap.Segments.Ranges())
	}
}

func TestFoundation_FileCompletionForcesProgressEmit(t *testing.T) {
	defer verifyNoLeaks(t)

	base, dir := newValidatedTestInfra(t)
	d0 := makeTestPayload(16*kiB, 0xE0)
	d1 := makeTestPayload(16*kiB, 0xE1)
	payloads := map[string][]byte{"f0": d0, "f1": d1}
	entries := []remoteListedEntry{
		{RelSegments: []string{"f0.bin"}, RemoteKey: "f0", Size: int64(len(d0)), AcceptRanges: true},
		{RelSegments: []string{"f1.bin"}, RemoteKey: "f1", Size: int64(len(d1)), AcceptRanges: true},
	}

	opts := defaultTestOpts()
	opts.Split = 1
	opts.MaxConnectionPerServer = 1
	ms, _ := option.NewByteSize(64 * kiB)
	opts.MinSplitSize = ms

	f1Started := make(chan struct{})
	releaseF1 := make(chan struct{})
	var f1Once sync.Once
	life := newEngineLifecycle()
	cb := newTestCallbacks()
	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/emit-check/")
	sess, err := startSession(context.Background(), base, task.ProtocolS3, func(string) bool { return true }, &life, tk, opts, cb, func(ctx context.Context, s *Session) error {
		return s.runRecursivePlan(ctx, "emit-check", entries, func(_ context.Context, wid int) (sliceWorker, error) {
			return &fakeSliceWorker{
				payloads: payloads,
				workerID: wid,
				onFetch: func(_ int, file *transferFileItem, _ *rangeSlice, write sliceWriteFunc) (bool, error) {
					if file.RemoteKey == "f0" {
						return true, write(0, d0)
					}
					f1Once.Do(func() { close(f1Started) })
					select {
					case <-releaseF1:
						return true, write(0, d1)
					case <-ctx.Done():
						return true, ctx.Err()
					}
				},
			}, nil
		})
	})
	if err != nil {
		t.Fatalf("startSession: %v", err)
	}
	defer func() { _ = sess.Cancel(context.Background()) }()

	select {
	case <-f1Started:
	case err := <-cb.errCh:
		t.Fatalf("unexpected OnError: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for f1 to start")
	}

	cb.mu.Lock()
	var sawF0Durable bool
	for i, p := range cb.progresses {
		if i < len(cb.metrics) && p.CompletedLength >= int64(len(d0)) &&
			len(cb.metrics[i].FileCompletedLengths) == 2 && cb.metrics[i].FileCompletedLengths[0] == int64(len(d0)) {
			sawF0Durable = true
			break
		}
	}
	cb.mu.Unlock()
	if !sawF0Durable {
		close(releaseF1)
		t.Fatalf("expected forced OnProgress after f0 completed (< tick interval), got progresses=%+v metrics=%+v", cb.progresses, cb.metrics)
	}

	close(releaseF1)
	_ = cb.waitDone(t, 10*time.Second)
}

func assertExtProtoErrorKindTable(t *testing.T) {
	t.Helper()
	cases := []struct {
		name string
		err  error
		want task.ErrorKind
	}{
		{name: "nil_unknown", err: nil, want: task.ErrorUnknown},
		{name: "not_found", err: ErrRemoteNotFound, want: task.ErrorNotFound},
		{name: "empty_dir", err: ErrEmptyDirectory, want: task.ErrorNotFound},
		{name: "disk_full", err: ports.ErrInsufficientSpace, want: task.ErrorInsufficientSpace},
		{name: "auth_failed", err: ErrAuthFailed, want: task.ErrorAuthFailed},
		{name: "link_expired", err: ports.ErrLinkExpired, want: task.ErrorAuthFailed},
		{name: "host_key", err: ErrHostKeyRejected, want: task.ErrorAuthFailed},
		{name: "unsupported_uri", err: ErrUnsupportedURI, want: task.ErrorInvalidInput},
		{name: "invalid_arg", err: ports.ErrInvalidArgument, want: task.ErrorInvalidInput},
		{name: "recursive_limit", err: ErrRecursiveLimitExceeded, want: task.ErrorInvalidInput},
		{name: "invalid_config", err: ErrInvalidConfig, want: task.ErrorInvalidInput},
		{name: "source_changed", err: ports.ErrSourceChanged, want: task.ErrorSourceChanged},
		{name: "unsupported_range", err: ports.ErrUnsupportedRange, want: task.ErrorProtocol},
		{name: "protocol", err: ErrProtocol, want: task.ErrorProtocol},
		{name: "truncated", err: ErrTruncatedTransfer, want: task.ErrorProtocol},
		{name: "deadline", err: context.DeadlineExceeded, want: task.ErrorTimeout},
		{name: "transient", err: newTransientTransferErr("503", nil, 0), want: task.ErrorNetwork},
		{name: "path_escape", err: ports.ErrPathEscape, want: task.ErrorDiskIO},
		{name: "read_only", err: ports.ErrReadOnly, want: task.ErrorDiskIO},
		{name: "already_exists", err: ports.ErrAlreadyExists, want: task.ErrorDiskIO},
		{name: "sink_closed", err: ports.ErrSinkClosed, want: task.ErrorDiskIO},
		{name: "unknown", err: errors.New("boom"), want: task.ErrorUnknown},
	}
	for _, tc := range cases {
		if got := errorKindForExtProto(tc.err); got != tc.want || !got.IsError() {
			t.Fatalf("errorKindForExtProto(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.com/file.bin", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	optsRef := defaultTestOpts()
	optsRef.Referer = "https://ref.example/dir"
	applyCustomHTTPHeaders(req, optsRef)
	if got := req.Header.Get("Referer"); got != "https://ref.example/dir" {
		t.Fatalf("applyCustomHTTPHeaders Referer = %q, want https://ref.example/dir", got)
	}
}

func mustIntervalSet(t *testing.T, ranges ...interval.Range) interval.Set {
	t.Helper()
	set, err := interval.New(ranges...)
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	return set
}

func writeFileBytes(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, data []byte) {
	t.Helper()
	if err := fs.EnsureRoot(dir, defaultDirPerm); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	raf, err := fs.OpenRandomAccess(dir, dest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess(%s): %v", dest.SlashPath(), err)
	}
	if len(data) > 0 {
		if _, err := raf.WriteAt(data, 0); err != nil {
			_ = raf.Close()
			t.Fatalf("WriteAt: %v", err)
		}
	}
	if err := errors.Join(raf.Sync(), raf.Close()); err != nil {
		t.Fatalf("Sync/Close: %v", err)
	}
}

type flavorOverrideExtFS struct {
	ports.ScopedRootFS
	flavor pathalg.LocalPathFlavor
}

func (f flavorOverrideExtFS) LocalPathFlavor() pathalg.LocalPathFlavor { return f.flavor }

func TestExtProto_PartSuffixAndRecursiveDisjointness(t *testing.T) {
	badSuffixes := []string{
		"1.part",
		"n.part",
		"tmp",
		".",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom),
	}
	opts := option.EffectiveTaskOptions{}
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		assertExtProtoBadSuffixesRejected(t, badSuffixes, opts, flavor)
		assertExtProtoRecursiveDisjoint(t, opts, flavor)
	}
}

func assertExtProtoBadSuffixesRejected(t *testing.T, badSuffixes []string, opts option.EffectiveTaskOptions, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	base, _ := newValidatedTestInfra(t)
	entries := []remoteListedEntry{{RelSegments: []string{"a.bin"}, RemoteKey: "a.bin", Size: 10}}

	for _, suf := range badSuffixes {
		cfg := BaseConfig{
			FS:          flavorOverrideExtFS{ScopedRootFS: base.FS, flavor: flavor},
			SinkFactory: base.SinkFactory,
			Clock:       base.Clock,
			PartSuffix:  suf,
		}
		if _, err := validateBaseConfig(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("validateBaseConfig(%s, %q) err = %v, want ErrInvalidConfig", flavor, suf, err)
		}
		if _, _, err := resolveTargetAndPartDest(&task.Task{}, opts, "co", "ftp://h/co", suf, flavor); !errors.Is(err, pathalg.ErrInvalidSuffix) {
			t.Fatalf("resolveTargetAndPartDest(%s, %q) err = %v, want ErrInvalidSuffix", flavor, suf, err)
		}
		if _, err := resolveRecursivePlan(entries, opts, "pkg", "s3://b/pkg/", suf, flavor, 16, 100); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("resolveRecursivePlan(%s, %q) err = %v, want ErrInvalidArgument", flavor, suf, err)
		}
	}
}

func assertExtProtoRecursiveDisjoint(t *testing.T, opts option.EffectiveTaskOptions, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	bug1dName := strings.Repeat("a", 246) + " (1)"
	cases := []struct {
		name    string
		entries []remoteListedEntry
	}{
		{
			name: "bug1d_250b_conflict",
			entries: []remoteListedEntry{
				{RelSegments: []string{bug1dName}, RemoteKey: "1", Size: 10},
				{RelSegments: []string{bug1dName}, RemoteKey: "2", Size: 10},
			},
		},
		{
			name: "bug4a_part_first",
			entries: []remoteListedEntry{
				{RelSegments: []string{"data.bin.part"}, RemoteKey: "1", Size: 10},
				{RelSegments: []string{"data.bin"}, RemoteKey: "2", Size: 10},
			},
		},
		{
			name: "bug4a_target_first",
			entries: []remoteListedEntry{
				{RelSegments: []string{"data.bin"}, RemoteKey: "1", Size: 10},
				{RelSegments: []string{"data.bin.part"}, RemoteKey: "2", Size: 10},
			},
		},
	}

	norm := func(s string) string {
		if flavor == pathalg.LocalPathFlavorWindows {
			return strings.ToLower(s)
		}
		return s
	}
	for _, tc := range cases {
		spec, err := resolveRecursivePlan(tc.entries, opts, "pkg", "s3://b/pkg/", DefaultPartSuffix, flavor, 16, 100)
		if err != nil {
			t.Fatalf("resolveRecursivePlan(%s/%s): %v", flavor, tc.name, err)
		}
		occupied := make(map[string]struct{}, len(spec.Files)*2)
		for _, f := range spec.Files {
			tk := norm(f.RelPath.SlashPath())
			pk := norm(f.PartDest.SlashPath())
			if _, dup := occupied[tk]; dup {
				t.Fatalf("%s/%s: target %q collided", flavor, tc.name, f.RelPath.SlashPath())
			}
			occupied[tk] = struct{}{}
			if _, dup := occupied[pk]; dup {
				t.Fatalf("%s/%s: part %q collided", flavor, tc.name, f.PartDest.SlashPath())
			}
			occupied[pk] = struct{}{}
		}
	}
}
