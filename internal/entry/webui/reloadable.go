package webui

import (
	"io"
	"net/http"
	"sync"
	"sync/atomic"
)

var (
	_ http.Handler = (*ReloadableHandler)(nil)
	_ io.Closer    = (*ReloadableHandler)(nil)
)

type uiEntry struct {
	handler   *Handler
	closer    io.Closer
	refs      atomic.Int64
	closeOnce sync.Once
	closeErr  error
}

func newUIEntry(h *Handler, closer io.Closer) *uiEntry {
	e := &uiEntry{
		handler: h,
		closer:  closer,
	}
	e.refs.Store(1)
	return e
}

func (e *uiEntry) release() error {
	if e == nil {
		return nil
	}
	if e.refs.Add(-1) != 0 {
		return nil
	}
	e.closeOnce.Do(func() {
		if e.closer != nil {
			e.closeErr = e.closer.Close()
		}
	})
	return e.closeErr
}

func closeDiscarded(closer io.Closer) {
	if closer != nil {
		_ = closer.Close()
	}
}

//kakera:opaque
//kakera:failclosed
type ReloadableHandler struct {
	initialized bool
	mu          sync.RWMutex
	closed      bool
	cur         *uiEntry
}

func NewReloadableHandler(h *Handler, closer io.Closer) *ReloadableHandler {
	r := &ReloadableHandler{initialized: true}
	if h == nil || !h.IsValid() {
		closeDiscarded(closer)
		return r
	}
	r.cur = newUIEntry(h, closer)
	return r
}

func (r *ReloadableHandler) IsValid() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	valid := r.initialized && !r.closed
	r.mu.RUnlock()
	return valid
}

func (r *ReloadableHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r == nil {
		setSecurityHeaders(w)
		writeStatusText(w, req, http.StatusServiceUnavailable, ErrHandlerInvalid.Error())
		return
	}

	r.mu.RLock()
	if !r.initialized {
		r.mu.RUnlock()
		setSecurityHeaders(w)
		writeStatusText(w, req, http.StatusServiceUnavailable, ErrHandlerInvalid.Error())
		return
	}
	if r.closed || r.cur == nil {
		r.mu.RUnlock()
		http.NotFound(w, req)
		return
	}
	entry := r.cur
	entry.refs.Add(1)
	r.mu.RUnlock()

	defer func() { _ = entry.release() }()
	entry.handler.ServeHTTP(w, req)
}

func (r *ReloadableHandler) Swap(h *Handler, closer io.Closer) {
	if r == nil {
		closeDiscarded(closer)
		return
	}

	var next *uiEntry
	if h != nil && h.IsValid() {
		next = newUIEntry(h, closer)
	} else {
		closeDiscarded(closer)
	}

	r.mu.Lock()
	if !r.initialized || r.closed {
		r.mu.Unlock()
		_ = next.release()
		return
	}
	old := r.cur
	r.cur = next
	r.mu.Unlock()

	_ = old.release()
}

func (r *ReloadableHandler) Close() error {
	if r == nil {
		return nil
	}

	r.mu.Lock()
	if !r.initialized {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	old := r.cur
	r.cur = nil
	r.mu.Unlock()

	return old.release()
}
