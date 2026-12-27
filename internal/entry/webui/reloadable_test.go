package webui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"go.uber.org/goleak"
)

type spyCloser struct {
	closes  atomic.Int64
	err     error
	onClose func()
}

func (s *spyCloser) Close() error {
	s.closes.Add(1)
	if s.onClose != nil {
		s.onClose()
	}
	return s.err
}

func (s *spyCloser) count() int64 {
	return s.closes.Load()
}

type closableFileInfo struct {
	name string
	size int64
}

func (fi closableFileInfo) Name() string       { return fi.name }
func (fi closableFileInfo) Size() int64        { return fi.size }
func (fi closableFileInfo) Mode() fs.FileMode  { return 0o444 }
func (fi closableFileInfo) ModTime() time.Time { return time.Time{} }
func (fi closableFileInfo) IsDir() bool        { return false }
func (fi closableFileInfo) Sys() any           { return nil }

type guardedFS struct {
	body        []byte
	closed      atomic.Bool
	closes      atomic.Int64
	closeErr    error
	errClosed   atomic.Int64
	enteredRead chan struct{}
	releaseRead <-chan struct{}
	enterOnce   sync.Once
}

func (g *guardedFS) Close() error {
	g.closed.Store(true)
	g.closes.Add(1)
	return g.closeErr
}

func (g *guardedFS) Open(name string) (fs.File, error) {
	if g.closed.Load() {
		g.errClosed.Add(1)
		return nil, fs.ErrClosed
	}
	if name != defaultIndexFile {
		return nil, fs.ErrNotExist
	}
	return &guardedFile{parent: g}, nil
}

type guardedFile struct {
	parent *guardedFS
	offset int
}

func (f *guardedFile) Stat() (fs.FileInfo, error) {
	if f.parent.closed.Load() {
		f.parent.errClosed.Add(1)
		return nil, fs.ErrClosed
	}
	return closableFileInfo{name: defaultIndexFile, size: int64(len(f.parent.body))}, nil
}

func (f *guardedFile) Read(p []byte) (int, error) {
	if f.parent.closed.Load() {
		f.parent.errClosed.Add(1)
		return 0, fs.ErrClosed
	}
	if f.offset >= len(f.parent.body) {
		return 0, io.EOF
	}
	if f.offset == 0 && f.parent.enteredRead != nil {
		f.parent.enterOnce.Do(func() { close(f.parent.enteredRead) })
		<-f.parent.releaseRead
		if f.parent.closed.Load() {
			f.parent.errClosed.Add(1)
			return 0, fs.ErrClosed
		}
	}
	chunk := max(len(f.parent.body)/2, 1)
	n := copy(p, f.parent.body[f.offset:min(f.offset+chunk, len(f.parent.body))])
	f.offset += n
	if f.offset >= len(f.parent.body) {
		return n, io.EOF
	}
	return n, nil
}

func (f *guardedFile) Close() error { return nil }

func newStaticHandler(t *testing.T, body string) *Handler {
	t.Helper()
	h, err := NewHandler(Config{
		ExternalFS: fstest.MapFS{
			defaultIndexFile: &fstest.MapFile{Data: []byte(body)},
		},
	})
	if err != nil {
		t.Fatalf("NewHandler(%q): %v", body, err)
	}
	return h
}

func newGuardedHandler(t *testing.T, g *guardedFS) *Handler {
	t.Helper()
	h, err := NewHandler(Config{ExternalFS: g})
	if err != nil {
		t.Fatalf("NewHandler(guardedFS): %v", err)
	}
	return h
}

func doGet(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func assertNotFoundWithoutWebUIHeaders(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("%s: status = %d, want 404", label, rec.Code)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "" {
		t.Errorf("%s: Referrer-Policy = %q, want empty", label, got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "" {
		t.Errorf("%s: X-Frame-Options = %q, want empty", label, got)
	}
}

func waitChan(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestReloadableHandler_NilAndZeroValueFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	valid := newStaticHandler(t, "ok")
	boom := errors.New("close failed")

	var nilRH *ReloadableHandler
	if nilRH.IsValid() {
		t.Fatal("nil ReloadableHandler.IsValid() = true, want false")
	}
	recNil := doGet(nilRH, "/")
	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil ServeHTTP status = %d, want 503", recNil.Code)
	}
	assertSecurityHeaders(t, recNil.Header())

	cNil := &spyCloser{err: boom}
	nilRH.Swap(valid, cNil)
	if cNil.count() != 1 {
		t.Fatalf("nil Swap closer count = %d, want 1", cNil.count())
	}
	nilRH.Swap(nil, nil)
	if err := nilRH.Close(); err != nil {
		t.Fatalf("nil Close() = %v, want nil", err)
	}

	var zero ReloadableHandler
	if zero.IsValid() {
		t.Fatal("zero ReloadableHandler.IsValid() = true, want false")
	}
	recZero := doGet(&zero, "/")
	if recZero.Code != http.StatusServiceUnavailable {
		t.Fatalf("zero ServeHTTP status = %d, want 503", recZero.Code)
	}
	assertSecurityHeaders(t, recZero.Header())

	recHead := httptest.NewRecorder()
	zero.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, "/", nil))
	if recHead.Code != http.StatusServiceUnavailable || recHead.Body.Len() != 0 {
		t.Fatalf("zero HEAD status=%d bodyLen=%d, want 503 empty", recHead.Code, recHead.Body.Len())
	}

	for name, h := range map[string]*Handler{
		"valid":   valid,
		"nil":     nil,
		"invalid": {},
	} {
		c := &spyCloser{err: boom}
		zero.Swap(h, c)
		if c.count() != 1 {
			t.Fatalf("zero Swap(%s) closer count = %d, want 1", name, c.count())
		}
	}
	if err := zero.Close(); err != nil {
		t.Fatalf("zero Close() = %v, want nil", err)
	}
	if zero.IsValid() {
		t.Fatal("zero ReloadableHandler.IsValid() after Swap/Close = true, want false")
	}
	if rec := doGet(&zero, "/"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("zero ServeHTTP after Close status = %d, want 503", rec.Code)
	}
}

func TestReloadableHandler_NewEmptyAndInvalidHandler(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name   string
		h      *Handler
		closer *spyCloser
	}{
		{name: "nil_nil", h: nil, closer: nil},
		{name: "nil_with_closer", h: nil, closer: &spyCloser{err: errors.New("discard")}},
		{name: "zero_handler", h: &Handler{}, closer: &spyCloser{}},
		{name: "initialized_without_rootFS", h: &Handler{initialized: true}, closer: &spyCloser{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cl io.Closer
			if tc.closer != nil {
				cl = tc.closer
			}
			rh := NewReloadableHandler(tc.h, cl)
			if tc.closer != nil && tc.closer.count() != 1 {
				t.Fatalf("closer count = %d, want 1", tc.closer.count())
			}
			if !rh.IsValid() {
				t.Fatal("IsValid() = false, want true for valid empty handler")
			}
			assertNotFoundWithoutWebUIHeaders(t, doGet(rh, "/"), "empty before close")
			if err := rh.Close(); err != nil {
				t.Fatalf("Close() = %v, want nil", err)
			}
			if rh.IsValid() {
				t.Fatal("IsValid() = true after Close, want false")
			}
			assertNotFoundWithoutWebUIHeaders(t, doGet(rh, "/"), "empty after close")
		})
	}
}

func TestReloadableHandler_SwapAndCloseLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	var c1SawValid bool
	c1 := &spyCloser{err: errors.New("ignored swap close err")}
	rh := NewReloadableHandler(newStaticHandler(t, "v1"), c1)
	c1.onClose = func() { c1SawValid = rh.IsValid() }
	if !rh.IsValid() {
		t.Fatal("IsValid() = false, want true")
	}
	if rec := doGet(rh, "/"); rec.Code != http.StatusOK || rec.Body.String() != "v1" {
		t.Fatalf("v1 response = %d %q", rec.Code, rec.Body.String())
	}
	assertSecurityHeaders(t, doGet(rh, "/").Header())

	var c2 *spyCloser
	t.Run("valid_swap_closes_old_outside_lock", func(t *testing.T) {
		c2 = assertReloadableValidSwap(t, rh, c1, &c1SawValid)
	})
	t.Run("invalid_swap_closes_incoming_and_serves_404", func(t *testing.T) {
		assertReloadableInvalidSwap(t, rh, c2)
	})
	t.Run("swap_nil_clears_to_404", func(t *testing.T) {
		assertReloadableNilSwap(t, rh)
	})
	t.Run("sync_close_returns_error_outside_lock_idempotent", func(t *testing.T) {
		assertReloadableSyncClose(t, rh)
	})
	t.Run("swap_after_close_discards_incoming", func(t *testing.T) {
		assertReloadableSwapAfterClose(t, rh)
	})
}

func assertReloadableValidSwap(t *testing.T, rh *ReloadableHandler, c1 *spyCloser, c1SawValid *bool) *spyCloser {
	t.Helper()
	c2 := &spyCloser{}
	rh.Swap(newStaticHandler(t, "v2"), c2)
	if c1.count() != 1 || !*c1SawValid {
		t.Fatalf("c1 count=%d sawValid=%v, want 1 and true", c1.count(), *c1SawValid)
	}
	if c2.count() != 0 {
		t.Fatalf("c2 count = %d, want 0", c2.count())
	}
	if rec := doGet(rh, "/"); rec.Code != http.StatusOK || rec.Body.String() != "v2" {
		t.Fatalf("v2 response = %d %q", rec.Code, rec.Body.String())
	}
	return c2
}

func assertReloadableInvalidSwap(t *testing.T, rh *ReloadableHandler, c2 *spyCloser) {
	t.Helper()
	cInvalid := &spyCloser{}
	rh.Swap(&Handler{}, cInvalid)
	if cInvalid.count() != 1 || c2.count() != 1 {
		t.Fatalf("counts invalid=%d c2=%d, want 1 and 1", cInvalid.count(), c2.count())
	}
	if !rh.IsValid() {
		t.Fatal("IsValid() = false after invalid swap, want true")
	}
	assertNotFoundWithoutWebUIHeaders(t, doGet(rh, "/"), "after invalid swap")
}

func assertReloadableNilSwap(t *testing.T, rh *ReloadableHandler) {
	t.Helper()
	c3 := &spyCloser{}
	rh.Swap(newStaticHandler(t, "v3"), c3)
	rh.Swap(nil, nil)
	if c3.count() != 1 {
		t.Fatalf("c3 count = %d, want 1", c3.count())
	}
	assertNotFoundWithoutWebUIHeaders(t, doGet(rh, "/"), "after Swap(nil, nil)")
}

func assertReloadableSyncClose(t *testing.T, rh *ReloadableHandler) {
	t.Helper()
	wantErr := errors.New("root close failure")
	c4SawValid := true
	c4 := &spyCloser{
		err:     wantErr,
		onClose: func() { c4SawValid = rh.IsValid() },
	}
	rh.Swap(newStaticHandler(t, "v4"), c4)
	if err := rh.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("Close() = %v, want %v", err, wantErr)
	}
	if c4.count() != 1 || c4SawValid {
		t.Fatalf("c4 count=%d sawValid=%v, want 1 and false", c4.count(), c4SawValid)
	}
	if rh.IsValid() {
		t.Fatal("IsValid() = true after Close, want false")
	}
	assertNotFoundWithoutWebUIHeaders(t, doGet(rh, "/"), "after Close")
	if err := rh.Close(); err != nil {
		t.Fatalf("second Close() = %v, want nil", err)
	}
	if c4.count() != 1 {
		t.Fatalf("c4 count after second Close = %d, want 1", c4.count())
	}
}

func assertReloadableSwapAfterClose(t *testing.T, rh *ReloadableHandler) {
	t.Helper()
	c5 := &spyCloser{}
	rh.Swap(newStaticHandler(t, "v5"), c5)
	c6 := &spyCloser{}
	rh.Swap(nil, c6)
	if c5.count() != 1 || c6.count() != 1 {
		t.Fatalf("post-close closer counts c5=%d c6=%d, want 1 and 1", c5.count(), c6.count())
	}
	assertNotFoundWithoutWebUIHeaders(t, doGet(rh, "/"), "after post-close Swap")
}

func TestReloadableHandler_SwapDefersCloseWhileInFlight(t *testing.T) {
	defer goleak.VerifyNone(t)

	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	fs1 := &guardedFS{
		body:        []byte("payload-v1"),
		enteredRead: make(chan struct{}),
		releaseRead: release,
	}
	fs2 := &guardedFS{body: []byte("payload-v2")}

	rh := NewReloadableHandler(newGuardedHandler(t, fs1), fs1)
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}

	rec1 := httptest.NewRecorder()
	if err := nursery.Go(func(_ context.Context) error {
		rh.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/", nil))
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	waitChan(t, fs1.enteredRead, "in-flight read to start")

	rh.Swap(newGuardedHandler(t, fs2), fs2)
	if fs1.closes.Load() != 0 {
		t.Fatalf("fs1 closed early while request in flight: count=%d", fs1.closes.Load())
	}
	if rec2 := doGet(rh, "/"); rec2.Code != http.StatusOK || rec2.Body.String() != "payload-v2" {
		t.Fatalf("new request during in-flight swap = %d %q", rec2.Code, rec2.Body.String())
	}

	unlock()
	if err := nursery.Wait(); err != nil {
		t.Fatalf("nursery.Wait: %v", err)
	}
	if rec1.Code != http.StatusOK || rec1.Body.String() != "payload-v1" {
		t.Fatalf("in-flight request = %d %q, want 200 payload-v1", rec1.Code, rec1.Body.String())
	}
	if fs1.errClosed.Load() != 0 {
		t.Fatalf("fs1 saw %d fs.ErrClosed errors", fs1.errClosed.Load())
	}
	if fs1.closes.Load() != 1 {
		t.Fatalf("fs1 close count = %d, want 1", fs1.closes.Load())
	}
	if err := rh.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fs2.closes.Load() != 1 {
		t.Fatalf("fs2 close count = %d, want 1", fs2.closes.Load())
	}
}

func TestReloadableHandler_CloseDefersWhileInFlightAndIdempotent(t *testing.T) {
	defer goleak.VerifyNone(t)

	release := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	fs1 := &guardedFS{
		body:        []byte("inflight-close"),
		closeErr:    errors.New("deferred close error"),
		enteredRead: make(chan struct{}),
		releaseRead: release,
	}
	rh := NewReloadableHandler(newGuardedHandler(t, fs1), fs1)

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	rec1 := httptest.NewRecorder()
	if err := nursery.Go(func(_ context.Context) error {
		rh.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/", nil))
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	waitChan(t, fs1.enteredRead, "in-flight read to start")

	if err := rh.Close(); err != nil {
		t.Fatalf("deferred Close() = %v, want nil", err)
	}
	if rh.IsValid() {
		t.Fatal("IsValid() = true after Close, want false")
	}
	if fs1.closes.Load() != 0 {
		t.Fatalf("fs1 closed early during Close: count=%d", fs1.closes.Load())
	}
	assertNotFoundWithoutWebUIHeaders(t, doGet(rh, "/"), "ServeHTTP after Close")

	if err := rh.Close(); err != nil {
		t.Fatalf("second Close() = %v, want nil", err)
	}
	cLate := &spyCloser{}
	rh.Swap(newStaticHandler(t, "late"), cLate)
	if cLate.count() != 1 {
		t.Fatalf("late Swap closer count = %d, want 1", cLate.count())
	}

	unlock()
	if err := nursery.Wait(); err != nil {
		t.Fatalf("nursery.Wait: %v", err)
	}
	if rec1.Code != http.StatusOK || rec1.Body.String() != "inflight-close" {
		t.Fatalf("in-flight request = %d %q", rec1.Code, rec1.Body.String())
	}
	if fs1.errClosed.Load() != 0 || fs1.closes.Load() != 1 {
		t.Fatalf("fs1 errClosed=%d closes=%d, want 0 and 1", fs1.errClosed.Load(), fs1.closes.Load())
	}
	if err := rh.Close(); err != nil {
		t.Fatalf("third Close() = %v, want nil", err)
	}
	if fs1.closes.Load() != 1 {
		t.Fatalf("fs1 closes after third Close = %d, want 1", fs1.closes.Load())
	}
}

type trackedClosers struct {
	mu      sync.Mutex
	allFS   []*guardedFS
	closers []*spyCloser
}

func (tc *trackedClosers) newFS(body string) *guardedFS {
	g := &guardedFS{body: []byte(body)}
	tc.mu.Lock()
	tc.allFS = append(tc.allFS, g)
	tc.mu.Unlock()
	return g
}

func (tc *trackedClosers) newSpy() *spyCloser {
	c := &spyCloser{}
	tc.mu.Lock()
	tc.closers = append(tc.closers, c)
	tc.mu.Unlock()
	return c
}

func (tc *trackedClosers) assertAllClosedOnce(t *testing.T) {
	t.Helper()
	for i, g := range tc.allFS {
		if g.closes.Load() != 1 || g.errClosed.Load() != 0 {
			t.Errorf("guardedFS[%d] closes=%d errClosed=%d, want 1 and 0", i, g.closes.Load(), g.errClosed.Load())
		}
	}
	for i, c := range tc.closers {
		if c.count() != 1 {
			t.Errorf("spyCloser[%d] closes=%d, want 1", i, c.count())
		}
	}
}

func mustNurseryGo(t *testing.T, nursery *conc.Nursery, label string, fn func(context.Context) error) {
	t.Helper()
	if err := nursery.Go(fn); err != nil {
		t.Fatalf("nursery.Go %s: %v", label, err)
	}
}

func runSwapWriter(rh *ReloadableHandler, tracked *trackedClosers, writerID, swaps int) error {
	for i := range swaps {
		switch i % 4 {
		case 0, 1:
			g := tracked.newFS(fmt.Sprintf("writer-%d-iter-%d", writerID, i))
			h, err := NewHandler(Config{ExternalFS: g})
			if err != nil {
				return err
			}
			rh.Swap(h, g)
		case 2:
			rh.Swap(nil, nil)
		case 3:
			rh.Swap(&Handler{}, tracked.newSpy())
		}
	}
	return nil
}

func checkServeStatus(rh *ReloadableHandler) error {
	rec := doGet(rh, "/")
	if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
		return fmt.Errorf("unexpected status %d", rec.Code)
	}
	return nil
}

func TestReloadableHandler_ConcurrentServeAndSwapRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		readerCount = 6
		writerCount = 3
		swapsEach   = 80
	)

	var (
		tracked   trackedClosers
		stopRead  atomic.Bool
		writersWG sync.WaitGroup
	)
	initial := tracked.newFS("gen-init-body")
	rh := NewReloadableHandler(newGuardedHandler(t, initial), initial)

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}

	for w := range writerCount {
		writersWG.Add(1)
		mustNurseryGo(t, nursery, fmt.Sprintf("writer %d", w), func(_ context.Context) error {
			defer writersWG.Done()
			return runSwapWriter(rh, &tracked, w, swapsEach)
		})
	}
	mustNurseryGo(t, nursery, "stopper", func(_ context.Context) error {
		writersWG.Wait()
		stopRead.Store(true)
		return nil
	})
	for r := range readerCount {
		mustNurseryGo(t, nursery, fmt.Sprintf("reader %d", r), func(_ context.Context) error {
			for !stopRead.Load() {
				if err := checkServeStatus(rh); err != nil {
					return err
				}
				_ = rh.IsValid()
			}
			return nil
		})
	}

	if err := nursery.Wait(); err != nil {
		t.Fatalf("nursery.Wait: %v", err)
	}
	if err := rh.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	tracked.assertAllClosedOnce(t)
}

func runConcurrentCloseRound(t *testing.T) {
	t.Helper()

	var tracked trackedClosers
	initial := tracked.newFS("init-payload")
	rh := NewReloadableHandler(newGuardedHandler(t, initial), initial)

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	for range 4 {
		mustNurseryGo(t, nursery, "reader", func(_ context.Context) error {
			for range 25 {
				if err := checkServeStatus(rh); err != nil {
					return err
				}
			}
			return nil
		})
	}
	for w := range 2 {
		mustNurseryGo(t, nursery, "writer", func(_ context.Context) error {
			return runSwapWriter(rh, &tracked, w, 20)
		})
	}
	mustNurseryGo(t, nursery, "closer", func(_ context.Context) error {
		return rh.Close()
	})

	if err := nursery.Wait(); err != nil {
		t.Fatalf("nursery.Wait: %v", err)
	}
	if err := rh.Close(); err != nil {
		t.Fatalf("final Close: %v", err)
	}
	tracked.assertAllClosedOnce(t)
}

func TestReloadableHandler_ConcurrentCloseWithServeAndSwap(t *testing.T) {
	defer goleak.VerifyNone(t)

	for range 20 {
		runConcurrentCloseRound(t)
	}
}
