package http

import (
	"context"
	"errors"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

func TestReloadNilZeroClosedNoOp(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilFetcher *Fetcher
	nilFetcher.SetEnableHTTP3(true)
	nilFetcher.SetEnableHTTP3(false)
	nilFetcher.RetireIdleTransports()

	var zeroFetcher Fetcher
	zeroFetcher.SetEnableHTTP3(true)
	zeroFetcher.SetEnableHTTP3(false)
	zeroFetcher.RetireIdleTransports()
	if zeroFetcher.enableHTTP3.Load() {
		t.Fatal("zero Fetcher enableHTTP3 mutated")
	}
	if zeroFetcher.h3CooldownGen != 0 {
		t.Fatalf("zero Fetcher h3CooldownGen = %d, want 0", zeroFetcher.h3CooldownGen)
	}

	f, err := NewFetcher(Config{EnableHTTP3: true})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	savedBase := f.baseTransport
	f.baseTransport = nil
	f.RetireIdleTransports()
	f.baseTransport = savedBase

	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.h3CooldownMu.Lock()
	genAfterClose := f.h3CooldownGen
	f.h3CooldownMu.Unlock()

	f.SetEnableHTTP3(false)
	f.SetEnableHTTP3(true)
	f.RetireIdleTransports()

	if !f.enableHTTP3.Load() {
		t.Fatal("closed Fetcher enableHTTP3 mutated")
	}
	f.h3CooldownMu.Lock()
	genLater := f.h3CooldownGen
	f.h3CooldownMu.Unlock()
	if genLater != genAfterClose {
		t.Fatalf("closed Fetcher h3CooldownGen changed from %d to %d", genAfterClose, genLater)
	}
}

func TestSetEnableHTTP3TransitionsAndAcquireDisabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	f, err := NewFetcher(Config{EnableHTTP3: true})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	now := time.Date(2026, time.August, 1, 12, 0, 0, 0, time.UTC)
	f.recordHTTP3FailureAt("cdn.example:443", now)
	genBefore := cooldownGenOf(f)

	f.SetEnableHTTP3(true)
	if !f.isHTTP3InCooldownAt("cdn.example:443", now) || cooldownGenOf(f) != genBefore {
		t.Fatal("true -> true transition unexpectedly cleared cooldown")
	}

	idleEntry := &http3Entry{transport: &http3.Transport{}}
	activeEntry := &http3Entry{transport: &http3.Transport{}}
	activeEntry.refs.Store(1)
	staleClosed := &http3Entry{transport: &http3.Transport{}}
	staleClosed.closed.Store(true)

	f.h3PoolMu.Lock()
	f.h3Pool[http3Key{skipVerifyTLS: false, connectTimeout: time.Second}] = idleEntry
	f.h3Pool[http3Key{skipVerifyTLS: true, connectTimeout: time.Second}] = activeEntry
	f.h3Retired = []*http3Entry{staleClosed}
	f.h3PoolMu.Unlock()

	f.SetEnableHTTP3(false)
	assertDisabledH3State(t, f, idleEntry, activeEntry, now, genBefore)

	if got, acqErr := f.acquireHTTP3Transport(false, time.Second); !errors.Is(acqErr, errHTTP3Disabled) || got != nil {
		t.Fatalf("acquireHTTP3Transport while disabled = (%v, %v), want (nil, errHTTP3Disabled)", got, acqErr)
	}
	if h3PoolLen(f) != 0 {
		t.Fatalf("h3Pool len after disabled acquire = %d, want 0", h3PoolLen(f))
	}

	f.recordHTTP3FailureAt("cdn.example:443", now)
	if cooldownLenOf(f) != 0 {
		t.Fatalf("h3Cooldown len after disabled record = %d, want 0", cooldownLenOf(f))
	}

	activeEntry.release()
	if !activeEntry.closed.Load() {
		t.Fatal("activeEntry expected closed after final release")
	}

	genDisabled := cooldownGenOf(f)
	f.SetEnableHTTP3(false)
	if cooldownGenOf(f) != genDisabled {
		t.Fatalf("false -> false transition bumped gen from %d to %d", genDisabled, cooldownGenOf(f))
	}

	f.h3CooldownMu.Lock()
	f.h3Cooldown = map[string]time.Time{"stale.example:443": now.Add(time.Minute)}
	f.h3CooldownMu.Unlock()

	f.SetEnableHTTP3(true)
	if cooldownLenOf(f) != 0 || cooldownGenOf(f) != genDisabled+1 {
		t.Fatalf("false -> true did not clear cooldown/bump gen: len=%d gen=%d", cooldownLenOf(f), cooldownGenOf(f))
	}

	f.SetEnableHTTP3(false)
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, acqErr := f.acquireHTTP3Transport(false, time.Second); !errors.Is(acqErr, ErrFetcherClosed) {
		t.Fatalf("acquireHTTP3Transport after Close = %v, want ErrFetcherClosed", acqErr)
	}
}

func assertDisabledH3State(t *testing.T, f *Fetcher, idleEntry, activeEntry *http3Entry, now time.Time, genBefore uint64) {
	t.Helper()
	if f.enableHTTP3.Load() {
		t.Fatal("enableHTTP3 still true after SetEnableHTTP3(false)")
	}
	if h3PoolLen(f) != 0 {
		t.Fatalf("h3Pool len = %d, want 0", h3PoolLen(f))
	}
	if !idleEntry.retired.Load() || !idleEntry.closed.Load() {
		t.Fatalf("idleEntry retired=%v closed=%v, want true/true", idleEntry.retired.Load(), idleEntry.closed.Load())
	}
	if !activeEntry.retired.Load() || activeEntry.closed.Load() {
		t.Fatalf("activeEntry retired=%v closed=%v, want true/false", activeEntry.retired.Load(), activeEntry.closed.Load())
	}
	f.h3PoolMu.Lock()
	retiredLen := len(f.h3Retired)
	retiredCap := cap(f.h3Retired)
	var kept *http3Entry
	if retiredLen > 0 {
		kept = f.h3Retired[0]
	}
	var tailPtr *http3Entry
	if retiredCap > retiredLen {
		tailPtr = f.h3Retired[:retiredCap][retiredLen]
	}
	f.h3PoolMu.Unlock()
	if retiredLen != 1 || kept != activeEntry {
		t.Fatalf("h3Retired len=%d kept=%p, want 1 and %p", retiredLen, kept, activeEntry)
	}
	if tailPtr != nil {
		t.Fatal("h3Retired tail pointer was not cleared")
	}
	if f.isHTTP3InCooldownAt("cdn.example:443", now) || cooldownLenOf(f) != 0 {
		t.Fatal("cooldown not cleared on SetEnableHTTP3(false)")
	}
	if cooldownGenOf(f) != genBefore+1 {
		t.Fatalf("h3CooldownGen = %d, want %d", cooldownGenOf(f), genBefore+1)
	}
}

type roundTripResult struct {
	body string
	err  error
}

func TestAcquireHTTP3DisabledRaceCleanTCPFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write([]byte("tcp-ok"))
	}))
	defer srv.Close()

	t.Run("fallback_succeeds", func(t *testing.T) {
		runAcquireHTTP3DisabledRaceCase(t, srv.URL, false)
	})
	t.Run("canceled_does_not_leak_sentinel", func(t *testing.T) {
		runAcquireHTTP3DisabledRaceCase(t, srv.URL, true)
	})
}

func runAcquireHTTP3DisabledRaceCase(t *testing.T, baseURL string, cancelBeforeUnlock bool) {
	t.Helper()
	f, err := NewFetcher(Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := nethttp.NewRequestWithContext(reqCtx, nethttp.MethodGet, baseURL+"/ok", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	authority := http3AuthorityKey(req)

	f.h3CooldownMu.Lock()
	f.h3Cooldown = map[string]time.Time{authority: time.Now().Add(-time.Hour)}
	f.h3CooldownMu.Unlock()

	f.h3PoolMu.Lock()
	resCh := make(chan roundTripResult, 1)
	nursery := startAsyncRoundTrip(t, f, req, resCh)

	waitForCooldownEmpty(t, f)
	f.enableHTTP3.Store(false)
	if cancelBeforeUnlock {
		cancel()
	}
	f.h3PoolMu.Unlock()

	res := <-resCh
	if err := nursery.Close(); err != nil {
		t.Fatalf("nursery.Close: %v", err)
	}
	assertDisabledRaceResult(t, f, res, cancelBeforeUnlock)
}

func startAsyncRoundTrip(t *testing.T, f *Fetcher, req *nethttp.Request, resCh chan<- roundTripResult) *conc.Nursery {
	t.Helper()
	rt := &routingRoundTripper{
		fetcher:        f,
		skipVerifyTLS:  true,
		connectTimeout: f.cfg.DefaultConnectTimeout,
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		f.h3PoolMu.Unlock()
		t.Fatalf("NewNursery: %v", err)
	}
	if err := nursery.Go(func(_ context.Context) error {
		resp, rtErr := rt.RoundTrip(req)
		if rtErr != nil {
			resCh <- roundTripResult{err: rtErr}
			return nil
		}
		data, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		resCh <- roundTripResult{body: string(data), err: errors.Join(readErr, closeErr)}
		return nil
	}); err != nil {
		f.h3PoolMu.Unlock()
		_ = nursery.Close()
		t.Fatalf("nursery.Go: %v", err)
	}
	return nursery
}

func assertDisabledRaceResult(t *testing.T, f *Fetcher, res roundTripResult, canceled bool) {
	t.Helper()
	if canceled {
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("canceled RoundTrip err = %v, want context.Canceled (must not leak errHTTP3Disabled)", res.err)
		}
		if errors.Is(res.err, errHTTP3Disabled) {
			t.Fatal("errHTTP3Disabled sentinel leaked to caller")
		}
	} else if res.err != nil || res.body != "tcp-ok" {
		t.Fatalf("RoundTrip fallback = (%q, %v), want (%q, nil)", res.body, res.err, "tcp-ok")
	}
	if h3PoolLen(f) != 0 {
		t.Fatalf("h3Pool len = %d, want 0", h3PoolLen(f))
	}
	if cooldownLenOf(f) != 0 {
		t.Fatalf("h3Cooldown len = %d, want 0 (errHTTP3Disabled must not pollute cooldown)", cooldownLenOf(f))
	}
}

func TestHTTP3CooldownGenSuppressesStaleFailure(t *testing.T) {
	defer goleak.VerifyNone(t)

	f, err := NewFetcher(Config{EnableHTTP3: true})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	now := time.Date(2026, time.August, 2, 12, 0, 0, 0, time.UTC)
	inCD, gen0 := f.checkHTTP3CooldownAt("a.example:443", now)
	if inCD || gen0 != 0 {
		t.Fatalf("initial checkHTTP3CooldownAt = (%v, %d), want (false, 0)", inCD, gen0)
	}

	f.RetireIdleTransports()
	f.recordHTTP3FailureAtForGen("a.example:443", now, gen0)
	if f.isHTTP3InCooldownAt("a.example:443", now) {
		t.Fatal("stale failure recorded after RetireIdleTransports")
	}

	_, gen1 := f.checkHTTP3CooldownAt("a.example:443", now)
	if gen1 != 1 {
		t.Fatalf("gen after RetireIdleTransports = %d, want 1", gen1)
	}
	f.recordHTTP3FailureAtForGen("a.example:443", now, gen1)
	if !f.isHTTP3InCooldownAt("a.example:443", now) {
		t.Fatal("current-generation failure not recorded")
	}

	f.SetEnableHTTP3(false)
	f.SetEnableHTTP3(true)
	f.recordHTTP3FailureAtForGen("a.example:443", now, gen1)
	if f.isHTTP3InCooldownAt("a.example:443", now) {
		t.Fatal("stale failure recorded after true -> false -> true toggle")
	}
}

func TestRetireIdleTransportsPoolsH3AndPruning(t *testing.T) {
	defer goleak.VerifyNone(t)

	f, err := NewFetcher(Config{EnableHTTP3: true})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	idleTCP := &transportEntry{transport: &nethttp.Transport{}}
	activeTCP := &transportEntry{transport: &nethttp.Transport{}}
	activeTCP.refs.Store(1)

	idleH3 := &http3Entry{transport: &http3.Transport{}}
	activeH3 := &http3Entry{transport: &http3.Transport{}}
	activeH3.refs.Store(1)
	closedH3 := &http3Entry{transport: &http3.Transport{}}
	closedH3.closed.Store(true)

	f.poolMu.Lock()
	f.pool[transportKey{kind: ports.ProxyKindDirect, connectTimeout: time.Second}] = idleTCP
	f.pool[transportKey{kind: ports.ProxyKindDirect, connectTimeout: 2 * time.Second}] = activeTCP
	f.poolMu.Unlock()

	f.h3PoolMu.Lock()
	f.h3Pool[http3Key{connectTimeout: time.Second}] = idleH3
	f.h3Pool[http3Key{connectTimeout: 2 * time.Second}] = activeH3
	f.h3Retired = []*http3Entry{closedH3}
	f.h3PoolMu.Unlock()

	now := time.Date(2026, time.August, 3, 12, 0, 0, 0, time.UTC)
	f.recordHTTP3FailureAt("b.example:443", now)
	genBefore := cooldownGenOf(f)

	f.RetireIdleTransports()

	f.poolMu.Lock()
	tcpLen := len(f.pool)
	f.poolMu.Unlock()
	if tcpLen != 0 || !idleTCP.retired.Load() || !activeTCP.retired.Load() {
		t.Fatalf("TCP pool retire failed: len=%d idleRetired=%v activeRetired=%v", tcpLen, idleTCP.retired.Load(), activeTCP.retired.Load())
	}
	if h3PoolLen(f) != 0 || !idleH3.retired.Load() || !idleH3.closed.Load() || !activeH3.retired.Load() || activeH3.closed.Load() {
		t.Fatal("H3 pool retire state mismatch")
	}
	if cooldownLenOf(f) != 0 || cooldownGenOf(f) != genBefore+1 {
		t.Fatalf("cooldown not cleared/bumped: len=%d gen=%d", cooldownLenOf(f), cooldownGenOf(f))
	}

	activeH3.release()
	if !activeH3.closed.Load() {
		t.Fatal("activeH3 not closed after release")
	}
	f.RetireIdleTransports()

	f.h3PoolMu.Lock()
	retiredLen := len(f.h3Retired)
	var firstSlot *http3Entry
	if cap(f.h3Retired) > 0 {
		firstSlot = f.h3Retired[:cap(f.h3Retired)][0]
	}
	f.h3PoolMu.Unlock()
	if retiredLen != 0 || firstSlot != nil {
		t.Fatalf("h3Retired not pruned/cleared: len=%d firstSlot=%p", retiredLen, firstSlot)
	}

	activeTCP.release()
	if activeTCP.refs.Load() != 0 {
		t.Fatalf("activeTCP refs = %d, want 0", activeTCP.refs.Load())
	}
}

type orderCheckReadCloser struct {
	io.Reader
	closeCalls atomic.Int32
	onClose    func()
	closeErr   error
}

func (r *orderCheckReadCloser) Close() error {
	r.closeCalls.Add(1)
	if r.onClose != nil {
		r.onClose()
	}
	return r.closeErr
}

func TestTransportBodyReleaserIdempotentAndOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	entry := &transportEntry{transport: &nethttp.Transport{}}
	entry.refs.Store(1)
	entry.retired.Store(true)

	wantErr := errors.New("close boom")
	var refsDuringClose int64 = -1
	inner := &orderCheckReadCloser{
		Reader:   strings.NewReader("hello"),
		closeErr: wantErr,
		onClose: func() {
			refsDuringClose = entry.refs.Load()
		},
	}

	wrapped := &transportBodyReleaser{
		ReadCloser: inner,
		entry:      entry,
	}
	data, err := io.ReadAll(wrapped)
	if err != nil || string(data) != "hello" {
		t.Fatalf("ReadAll = (%q, %v)", data, err)
	}
	if entry.refs.Load() != 1 {
		t.Fatalf("refs before Close = %d, want 1", entry.refs.Load())
	}

	if err := wrapped.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("first Close err = %v, want %v", err, wantErr)
	}
	if refsDuringClose != 1 {
		t.Fatalf("entry.refs during inner Close = %d, want 1 (inner Close must run before release)", refsDuringClose)
	}
	if entry.refs.Load() != 0 {
		t.Fatalf("refs after first Close = %d, want 0", entry.refs.Load())
	}
	if err := wrapped.Close(); err != nil {
		t.Fatalf("second Close err = %v, want nil", err)
	}
	if inner.closeCalls.Load() != 1 || entry.refs.Load() != 0 {
		t.Fatalf("second Close not idempotent: calls=%d refs=%d", inner.closeCalls.Load(), entry.refs.Load())
	}

	nilWrapped := &transportBodyReleaser{}
	if err := nilWrapped.Close(); err != nil {
		t.Fatalf("nilWrapped.Close = %v, want nil", err)
	}
}

func TestReloadConcurrentSetEnableRetireAndRoundTrip(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	f, err := NewFetcher(Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 60 * time.Millisecond,
		DefaultRequestTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	startCh := make(chan struct{})
	var startOnce sync.Once
	releaseStart := func() { startOnce.Do(func() { close(startCh) }) }
	defer releaseStart()

	for w := range 4 {
		workerID := w
		if err := nursery.Go(func(ctx context.Context) error {
			<-startCh
			rt := &routingRoundTripper{
				fetcher:        f,
				skipVerifyTLS:  true,
				connectTimeout: time.Duration(40+workerID*10) * time.Millisecond,
			}
			for range 6 {
				req, reqErr := nethttp.NewRequestWithContext(ctx, nethttp.MethodGet, srv.URL+"/ping", nil)
				if reqErr != nil {
					return reqErr
				}
				resp, rtErr := rt.RoundTrip(req)
				if rtErr != nil {
					return rtErr
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			return nil
		}); err != nil {
			t.Fatalf("nursery.Go(roundtrip): %v", err)
		}
	}

	if err := nursery.Go(func(_ context.Context) error {
		<-startCh
		for i := range 30 {
			f.SetEnableHTTP3(i%2 == 0)
			runtime.Gosched()
		}
		f.SetEnableHTTP3(false)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(toggle): %v", err)
	}

	if err := nursery.Go(func(_ context.Context) error {
		<-startCh
		for range 30 {
			f.RetireIdleTransports()
			runtime.Gosched()
		}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(retire): %v", err)
	}

	releaseStart()
	if err := nursery.Wait(); err != nil {
		t.Fatalf("nursery.Wait: %v", err)
	}
	if h3PoolLen(f) != 0 {
		t.Fatalf("h3Pool len after final disable = %d, want 0", h3PoolLen(f))
	}
}

func cooldownGenOf(f *Fetcher) uint64 {
	f.h3CooldownMu.Lock()
	defer f.h3CooldownMu.Unlock()
	return f.h3CooldownGen
}

func cooldownLenOf(f *Fetcher) int {
	f.h3CooldownMu.Lock()
	defer f.h3CooldownMu.Unlock()
	return len(f.h3Cooldown)
}

func h3PoolLen(f *Fetcher) int {
	f.h3PoolMu.Lock()
	defer f.h3PoolMu.Unlock()
	return len(f.h3Pool)
}

func waitForCooldownEmpty(t *testing.T, f *Fetcher) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for cooldownLenOf(f) != 0 {
		if time.Now().After(deadline) {
			f.h3PoolMu.Unlock()
			t.Fatal("timed out waiting for RoundTrip to consume expired cooldown entry")
		}
		runtime.Gosched()
	}
}
