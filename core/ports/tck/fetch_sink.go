package tck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type RangeFetcherCase struct {
	Fetcher             ports.RangeFetcher
	Payload             []byte
	ValidURI            string
	ETag                string
	LastModified        string
	SuggestedFileName   string
	NotFoundURI         string
	ExpiredURI          string
	TransientURI        string
	NoRangeURI          string
	SlowURI             string
	RedirectURI         string
	TooManyRedirectsURI string
	UnknownLengthURI    string
}

type RangeFetcherFactory struct {
	NewCase func(t *testing.T) RangeFetcherCase
	Bubble  Bubble
	Pacer   Pacer
}

type DiskSinkCase struct {
	Factory ports.DiskSinkFactory
	FS      ports.ScopedRootFS
	Dir     pathalg.LocalDir
}

type DiskSinkFactoryFixture struct {
	NewCase func(t *testing.T) DiskSinkCase
	Bubble  Bubble
}

func RunRangeFetcherSuite(t *testing.T, factory RangeFetcherFactory) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: RangeFetcherFactory.NewCase is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, RangeFetcherFactory)
	}{
		{"ProbeMetadata", fetcherProbe},
		{"FetchRangeSlicesAndOpenEnded", fetcherSlices},
		{"ExpectedValidatorAndSourceChanged", fetcherExpectedValidator},
		{"InvalidBounds", fetcherInvalidBounds},
		{"ErrorClassification", fetcherErrorClassification},
		{"ContextCancellation", fetcherCancellation},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func RunDiskSinkSuite(t *testing.T, factory DiskSinkFactoryFixture) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: DiskSinkFactoryFixture.NewCase is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, DiskSinkFactoryFixture)
	}{
		{"OutOfOrderCopySafetyAndAckFlushed", sinkOutOfOrderAndCopySafety},
		{"NonDrainingSyncSemantics", sinkSyncSemantics},
		{"CloseRejectsSubsequentSubmitAndSync", sinkCloseSemantics},
		{"InvalidSubmitRejected", sinkInvalidSubmit},
		{"ReadableExtensionIfSupported", sinkReadableExtensionIfSupported},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func RunRangeFetcherAndSinkSuite(t *testing.T, fetchFactory RangeFetcherFactory, sinkFactory DiskSinkFactoryFixture) {
	t.Helper()
	t.Run("RangeFetcher", func(t *testing.T) {
		RunRangeFetcherSuite(t, fetchFactory)
	})
	t.Run("DiskSink", func(t *testing.T) {
		RunDiskSinkSuite(t, sinkFactory)
	})
	runCase(t, fetchFactory.Bubble, "IntegratedFetchToSink", func(t *testing.T) {
		integratedFetchToSink(t, fetchFactory, sinkFactory)
	})
}

func makeFetcherCase(t *testing.T, f RangeFetcherFactory) RangeFetcherCase {
	t.Helper()
	c := f.NewCase(t)
	if c.Fetcher == nil || len(c.Payload) < 4096 || c.ValidURI == "" {
		t.Fatalf("tck: RangeFetcherCase requires non-nil Fetcher, ValidURI, and Payload >= 4096 bytes (got len=%d)", len(c.Payload))
	}
	return c
}

func makeSinkCase(t *testing.T, f DiskSinkFactoryFixture) DiskSinkCase {
	t.Helper()
	c := f.NewCase(t)
	if c.Factory == nil || c.FS == nil || !c.Dir.IsValid() {
		t.Fatal("tck: DiskSinkCase requires non-nil Factory, FS, and valid Dir")
	}
	if err := c.FS.EnsureRoot(c.Dir, tckDirPerm); err != nil {
		t.Fatalf("tck: EnsureRoot(DiskSinkCase.Dir): %v", err)
	}
	return c
}

func fetcherProbe(t *testing.T, f RangeFetcherFactory) {
	c := makeFetcherCase(t, f)
	ctx := context.Background()

	meta, err := c.Fetcher.Probe(ctx, []string{c.ValidURI}, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("tck: Probe(%q): %v", c.ValidURI, err)
	}
	if meta.ContentLength != int64(len(c.Payload)) {
		t.Errorf("tck: Probe.ContentLength = %d, want %d", meta.ContentLength, len(c.Payload))
	}
	if !meta.AcceptRanges {
		t.Error("tck: Probe.AcceptRanges = false, want true")
	}
	if meta.FinalURI == "" {
		t.Error("tck: Probe.FinalURI must not be empty")
	}
	if c.ETag != "" && meta.ETag != c.ETag {
		t.Errorf("tck: Probe.ETag = %q, want %q", meta.ETag, c.ETag)
	}
	if c.LastModified != "" && meta.LastModified != c.LastModified {
		t.Errorf("tck: Probe.LastModified = %q, want %q", meta.LastModified, c.LastModified)
	}
	if c.SuggestedFileName != "" && meta.SuggestedFileName != c.SuggestedFileName {
		t.Errorf("tck: Probe.SuggestedFileName = %q, want %q", meta.SuggestedFileName, c.SuggestedFileName)
	}

	if _, err := c.Fetcher.Probe(ctx, nil, ports.FetchOptions{}); err == nil {
		t.Error("tck: Probe(empty uris) must fail")
	}

	if c.NoRangeURI != "" {
		noMeta, err := c.Fetcher.Probe(ctx, []string{c.NoRangeURI}, ports.FetchOptions{})
		if err != nil {
			t.Fatalf("tck: Probe(NoRangeURI): %v", err)
		}
		if noMeta.AcceptRanges {
			t.Error("tck: Probe(NoRangeURI).AcceptRanges = true, want false")
		}
		rc, err := c.Fetcher.FetchRange(ctx, c.NoRangeURI, 16, 64, ports.FetchOptions{})
		if rc != nil {
			_ = rc.Close()
		}
		expectIs(t, "FetchRange(NoRangeURI, [16,64))", err, ports.ErrUnsupportedRange)
	}
	fetcherProbeRedirectsAndUnknownLength(t, ctx, c)
}

func fetcherProbeRedirectsAndUnknownLength(t *testing.T, ctx context.Context, c RangeFetcherCase) {
	t.Helper()
	if c.RedirectURI != "" {
		meta, err := c.Fetcher.Probe(ctx, []string{c.RedirectURI}, ports.FetchOptions{MaxRedirects: 5})
		if err != nil {
			t.Fatalf("tck: Probe(RedirectURI): %v", err)
		}
		if meta.FinalURI != c.ValidURI {
			t.Errorf("tck: Probe(RedirectURI).FinalURI = %q, want %q", meta.FinalURI, c.ValidURI)
		}
		if meta.ContentLength != int64(len(c.Payload)) {
			t.Errorf("tck: Probe(RedirectURI).ContentLength = %d, want %d", meta.ContentLength, len(c.Payload))
		}
	}
	if c.TooManyRedirectsURI != "" {
		if _, err := c.Fetcher.Probe(ctx, []string{c.TooManyRedirectsURI}, ports.FetchOptions{MaxRedirects: 1}); err == nil {
			t.Error("tck: Probe(TooManyRedirectsURI, MaxRedirects=1) must fail")
		}
	}
	if c.UnknownLengthURI != "" {
		uMeta, err := c.Fetcher.Probe(ctx, []string{c.UnknownLengthURI}, ports.FetchOptions{})
		if err != nil {
			t.Fatalf("tck: Probe(UnknownLengthURI): %v", err)
		}
		if uMeta.ContentLength != task.UnknownLength {
			t.Errorf("tck: Probe(UnknownLengthURI).ContentLength = %d, want %d", uMeta.ContentLength, task.UnknownLength)
		}
		rc, err := c.Fetcher.FetchRange(ctx, c.UnknownLengthURI, 0, task.UnknownLength, ports.FetchOptions{})
		if err != nil {
			t.Fatalf("tck: FetchRange(UnknownLengthURI, open-ended): %v", err)
		}
		got, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("tck: FetchRange(UnknownLengthURI) read=%v close=%v", readErr, closeErr)
		}
		if len(got) == 0 {
			t.Error("tck: FetchRange(UnknownLengthURI) returned 0 bytes")
		}
	}
}

func fetcherSlices(t *testing.T, f RangeFetcherFactory) {
	c := makeFetcherCase(t, f)
	ctx := context.Background()
	n := int64(len(c.Payload))
	mid := n / 2

	slicesToCheck := []struct {
		name       string
		start, end int64
		want       []byte
	}{
		{"Start", 0, 1024, c.Payload[:1024]},
		{"Middle", mid - 333, mid + 777, c.Payload[mid-333 : mid+777]},
		{"Tail", n - 513, n, c.Payload[n-513:]},
		{"OneByteFirst", 0, 1, c.Payload[:1]},
		{"OneByteLast", n - 1, n, c.Payload[n-1:]},
		{"OpenEndedFull", 0, -1, c.Payload},
		{"OpenEndedFromMid", mid, -1, c.Payload[mid:]},
	}

	for _, sc := range slicesToCheck {
		rc, err := c.Fetcher.FetchRange(ctx, c.ValidURI, sc.start, sc.end, ports.FetchOptions{})
		if err != nil {
			t.Fatalf("tck: FetchRange(%s [%d,%d)): %v", sc.name, sc.start, sc.end, err)
		}
		got, readErr := io.ReadAll(rc)
		closeErr := rc.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("tck: FetchRange(%s) read=%v close=%v", sc.name, readErr, closeErr)
		}
		if sha256Hex(got) != sha256Hex(sc.want) || len(got) != len(sc.want) {
			t.Errorf("tck: FetchRange(%s [%d,%d)) got %d bytes (sha256 %s), want %d bytes (sha256 %s)",
				sc.name, sc.start, sc.end, len(got), sha256Hex(got), len(sc.want), sha256Hex(sc.want))
		}
	}
}

func fetcherExpectedValidator(t *testing.T, f RangeFetcherFactory) {
	c := makeFetcherCase(t, f)
	ctx := context.Background()

	meta, err := c.Fetcher.Probe(ctx, []string{c.ValidURI}, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("tck: Probe(%q): %v", c.ValidURI, err)
	}
	if meta.ETag == "" && meta.LastModified == "" {
		t.Skip("tck: RangeFetcherCase provides neither ETag nor LastModified validators")
	}

	matchOpts := ports.FetchOptions{
		ExpectedETag:         meta.ETag,
		ExpectedLastModified: meta.LastModified,
	}
	rc, err := c.Fetcher.FetchRange(ctx, c.ValidURI, 0, 512, matchOpts)
	if err != nil {
		t.Fatalf("tck: FetchRange(matching validators): %v", err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("tck: FetchRange(matching validators) read=%v close=%v", readErr, closeErr)
	}
	if sha256Hex(got) != sha256Hex(c.Payload[:512]) {
		t.Errorf("tck: FetchRange(matching validators) payload mismatch")
	}

	if meta.ETag != "" {
		rc, err = c.Fetcher.FetchRange(ctx, c.ValidURI, 0, 512, ports.FetchOptions{
			ExpectedETag: `"tck-mismatched-etag"`,
		})
		if rc != nil {
			_ = rc.Close()
		}
		expectIs(t, "FetchRange(mismatched ExpectedETag)", err, ports.ErrSourceChanged)

		rc, err = c.Fetcher.FetchRange(ctx, c.ValidURI, 0, -1, ports.FetchOptions{
			ExpectedETag: `"tck-mismatched-etag"`,
		})
		if rc != nil {
			_ = rc.Close()
		}
		expectIs(t, "FetchRange(open-ended, mismatched ExpectedETag)", err, ports.ErrSourceChanged)
	}

	if meta.LastModified != "" {
		rc, err = c.Fetcher.FetchRange(ctx, c.ValidURI, 0, 512, ports.FetchOptions{
			ExpectedLastModified: "Thu, 01 Jan 1970 00:00:00 GMT",
		})
		if rc != nil {
			_ = rc.Close()
		}
		expectIs(t, "FetchRange(mismatched ExpectedLastModified)", err, ports.ErrSourceChanged)
	}
}

func fetcherInvalidBounds(t *testing.T, f RangeFetcherFactory) {
	c := makeFetcherCase(t, f)
	ctx := context.Background()

	bad := [][2]int64{
		{-1, 10},
		{-5, -1},
		{10, 10},
		{20, 10},
		{0, 0},
	}
	for _, b := range bad {
		rc, err := c.Fetcher.FetchRange(ctx, c.ValidURI, b[0], b[1], ports.FetchOptions{})
		if rc != nil {
			_ = rc.Close()
		}
		expectIs(t, fmt.Sprintf("FetchRange([%d,%d))", b[0], b[1]), err, ports.ErrInvalidArgument)
	}
}

func fetcherErrorClassification(t *testing.T, f RangeFetcherFactory) {
	c := makeFetcherCase(t, f)
	ctx := context.Background()

	checks := []struct {
		name string
		uri  string
		want error
	}{
		{"404->ErrFatalRemote", c.NotFoundURI, ports.ErrFatalRemote},
		{"403->ErrLinkExpired", c.ExpiredURI, ports.ErrLinkExpired},
		{"429/503->ErrTransientRemote", c.TransientURI, ports.ErrTransientRemote},
	}
	for _, tc := range checks {
		if tc.uri == "" {
			t.Fatalf("tck: RangeFetcherCase missing URI for %s", tc.name)
		}
		_, perr := c.Fetcher.Probe(ctx, []string{tc.uri}, ports.FetchOptions{})
		expectIs(t, "Probe("+tc.name+")", perr, tc.want)

		rc, ferr := c.Fetcher.FetchRange(ctx, tc.uri, 0, 64, ports.FetchOptions{})
		if rc != nil {
			_ = rc.Close()
		}
		expectIs(t, "FetchRange("+tc.name+")", ferr, tc.want)
	}
}

func fetcherCancellation(t *testing.T, f RangeFetcherFactory) {
	c := makeFetcherCase(t, f)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Fetcher.Probe(canceled, []string{c.ValidURI}, ports.FetchOptions{}); !errorsIsCanceled(err) {
		t.Errorf("tck: Probe(canceled) = %v, want context.Canceled", err)
	}
	rc, err := c.Fetcher.FetchRange(canceled, c.ValidURI, 0, 1024, ports.FetchOptions{})
	if rc != nil {
		_ = rc.Close()
	}
	if !errorsIsCanceled(err) {
		t.Errorf("tck: FetchRange(canceled) = %v, want context.Canceled", err)
	}

	if c.SlowURI == "" {
		return
	}
	midCtx, midCancel := context.WithCancel(context.Background())
	defer midCancel()
	entered := make(chan struct{})
	done := make(chan struct{})
	var midErr error
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(_ context.Context) error {
			defer close(done)
			close(entered)
			stream, serr := c.Fetcher.FetchRange(midCtx, c.SlowURI, 0, -1, ports.FetchOptions{})
			if serr != nil {
				midErr = serr
				return nil
			}
			_, midErr = io.Copy(io.Discard, stream)
			_ = stream.Close()
			return nil
		}); goErr != nil {
			return goErr
		}
		<-entered
		waitForMidStreamEntry(f.Pacer)
		midCancel()
		await(t, f.Pacer, done, "SlowURI FetchRange cancellation")
		return nil
	})
	if err != nil {
		t.Fatalf("tck: SlowURI cancellation nursery: %v", err)
	}
	if midErr == nil {
		t.Error("tck: canceled SlowURI FetchRange must fail with an error")
	}
}

func waitForMidStreamEntry(p Pacer) {
	if p.Tick != nil {
		for range 32 {
			runtime.Gosched()
		}
		p.Tick()
		for range 32 {
			runtime.Gosched()
		}
		return
	}
	tm := time.NewTimer(15 * time.Millisecond)
	defer tm.Stop()
	<-tm.C
}

func errorsIsCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func sinkOutOfOrderAndCopySafety(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	flavor := c.FS.LocalPathFlavor()
	dest := mustDest(t, "sink/download.part", flavor)

	const total = 65536
	payload := DeterministicPayload(77, total)

	var (
		ackMu    sync.Mutex
		ackSet   interval.Set
		ackCalls int
	)
	sink, err := c.Factory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         c.Dir,
		Dest:        dest,
		TotalLength: total,
		Preallocate: true,
		OnAckFlushed: func(offset, length int64) {
			ackMu.Lock()
			defer ackMu.Unlock()
			ackCalls++
			if offset < 0 || length <= 0 {
				t.Errorf("tck: AckFlushed received invalid range [%d, +%d)", offset, length)
				return
			}
			next, addErr := ackSet.Add(offset, offset+length)
			if addErr != nil {
				t.Errorf("tck: AckFlushed interval.Add(%d, %d): %v", offset, offset+length, addErr)
				return
			}
			ackSet = next
		},
	})
	if err != nil {
		t.Fatalf("tck: OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	segments := [][2]int{
		{49152, 65536},
		{16384, 32768},
		{0, 12288},
		{10240, 20480},
		{32768, 49152},
	}
	scratch := make([]byte, 20480)
	for _, seg := range segments {
		n := seg[1] - seg[0]
		buf := scratch[:n]
		copy(buf, payload[seg[0]:seg[1]])
		if err := sink.Submit(ctx, int64(seg[0]), buf); err != nil {
			t.Fatalf("tck: Submit([%d,%d)): %v", seg[0], seg[1], err)
		}
		for i := range buf {
			buf[i] = 0xAA
		}
	}

	if err := sink.FlushAndSync(ctx); err != nil {
		t.Fatalf("tck: FlushAndSync: %v", err)
	}

	ackMu.Lock()
	finalAck := ackSet
	calls := ackCalls
	ackMu.Unlock()

	if calls == 0 {
		t.Error("tck: OnAckFlushed was never invoked")
	}
	if missing := finalAck.Missing(total); len(missing) != 0 {
		t.Errorf("tck: AckFlushed intervals missing ranges after FlushAndSync: %v", missing)
	}
	if !finalAck.ContainsRange(0, total) {
		t.Errorf("tck: AckFlushed intervals %v do not cover [0, %d)", finalAck.Ranges(), total)
	}

	if err := sink.Close(); err != nil {
		t.Fatalf("tck: DiskSink.Close: %v", err)
	}
	expectFile(t, c.FS, c.Dir, dest, payload)
}

func sinkSyncSemantics(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	dest := mustDest(t, "sink/sync.part", c.FS.LocalPathFlavor())

	const total = 8192
	payload := DeterministicPayload(88, total)
	sink, err := c.Factory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         c.Dir,
		Dest:        dest,
		TotalLength: total,
		Preallocate: true,
	})
	if err != nil {
		t.Fatalf("tck: OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	if err := sink.Submit(ctx, 0, payload[:4096]); err != nil {
		t.Fatalf("tck: Submit first half: %v", err)
	}
	if err := sink.Sync(ctx); err != nil {
		t.Fatalf("tck: Sync during active writes: %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sink.Sync(canceled); err == nil {
		t.Error("tck: Sync with canceled context must fail")
	}
	if err := sink.Submit(ctx, 4096, payload[4096:]); err != nil {
		t.Fatalf("tck: Submit after Sync: %v", err)
	}
	if err := sink.FlushAndSync(ctx); err != nil {
		t.Fatalf("tck: FlushAndSync: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("tck: Close: %v", err)
	}
	expectIs(t, "Sync after Close", sink.Sync(ctx), ports.ErrSinkClosed)
	expectFile(t, c.FS, c.Dir, dest, payload)
}

func sinkCloseSemantics(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	dest := mustDest(t, "sink/closed.part", c.FS.LocalPathFlavor())

	sink, err := c.Factory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         c.Dir,
		Dest:        dest,
		TotalLength: 1024,
	})
	if err != nil {
		t.Fatalf("tck: OpenSink: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("tck: first Close(): %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Errorf("tck: second Close() must be idempotent: %v", err)
	}
	expectIs(t, "Submit after Close", sink.Submit(ctx, 0, []byte("late")), ports.ErrSinkClosed)
	expectIs(t, "Sync after Close", sink.Sync(ctx), ports.ErrSinkClosed)
}

func sinkInvalidSubmit(t *testing.T, f DiskSinkFactoryFixture) {
	c := makeSinkCase(t, f)
	ctx := context.Background()
	dest := mustDest(t, "sink/invalid.part", c.FS.LocalPathFlavor())

	sink, err := c.Factory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         c.Dir,
		Dest:        dest,
		TotalLength: 1024,
	})
	if err != nil {
		t.Fatalf("tck: OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	expectIs(t, "Submit(negative offset)", sink.Submit(ctx, -1, []byte("x")), ports.ErrInvalidArgument)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sink.Submit(canceled, 0, []byte("canceled")); err == nil {
		t.Error("tck: Submit with canceled context must fail")
	}
}

func integratedFetchToSink(t *testing.T, fetchF RangeFetcherFactory, sinkF DiskSinkFactoryFixture) {
	fc := makeFetcherCase(t, fetchF)
	sc := makeSinkCase(t, sinkF)
	ctx := context.Background()
	dest := mustDest(t, "integrated/fetched.part", sc.FS.LocalPathFlavor())

	meta, err := fc.Fetcher.Probe(ctx, []string{fc.ValidURI}, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("tck: integrated Probe: %v", err)
	}
	total := meta.ContentLength
	if total != int64(len(fc.Payload)) {
		t.Fatalf("tck: integrated Probe ContentLength = %d, want %d", total, len(fc.Payload))
	}

	var (
		ackMu  sync.Mutex
		ackSet interval.Set
	)
	sink, err := sc.Factory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         sc.Dir,
		Dest:        dest,
		TotalLength: total,
		Preallocate: true,
		OnAckFlushed: func(offset, length int64) {
			ackMu.Lock()
			defer ackMu.Unlock()
			if next, addErr := ackSet.Add(offset, offset+length); addErr == nil {
				ackSet = next
			}
		},
	})
	if err != nil {
		t.Fatalf("tck: integrated OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	const parts = 4
	partLen := total / parts
	err = conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for i := range parts {
			idx := parts - 1 - i
			start, end := sliceBounds(idx, parts, partLen, total)
			if goErr := n.Go(func(childCtx context.Context) error {
				return fetchAndSubmitRange(childCtx, fc.Fetcher, fc.ValidURI, sink, start, end)
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tck: integrated concurrent fetch->sink: %v", err)
	}
	if err := sink.FlushAndSync(ctx); err != nil {
		t.Fatalf("tck: integrated FlushAndSync: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("tck: integrated Close: %v", err)
	}

	ackMu.Lock()
	missing := ackSet.Missing(total)
	ackMu.Unlock()
	if len(missing) != 0 {
		t.Errorf("tck: integrated AckFlushed missing ranges: %v", missing)
	}
	expectFile(t, sc.FS, sc.Dir, dest, fc.Payload)
}

func sliceBounds(idx, parts int, partLen, total int64) (int64, int64) {
	start := int64(idx) * partLen
	if idx == parts-1 {
		return start, total
	}
	return start, start + partLen
}

func fetchAndSubmitRange(ctx context.Context, fetcher ports.RangeFetcher, uri string, sink ports.DiskSink, start, end int64) error {
	rc, ferr := fetcher.FetchRange(ctx, uri, start, end, ports.FetchOptions{})
	if ferr != nil {
		return ferr
	}
	data, rerr := io.ReadAll(rc)
	cerr := rc.Close()
	if rerr != nil {
		return rerr
	}
	if cerr != nil {
		return cerr
	}
	return sink.Submit(ctx, start, data)
}
