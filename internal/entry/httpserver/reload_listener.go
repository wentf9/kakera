package httpserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
)

const defaultListenerDrainGrace = 5 * time.Second

func (s *Server) checkListenerReadyLocked() error {
	if s.closed {
		return ErrServerClosed
	}
	if !s.started || s.starting || s.dynListener == nil || s.srvNursery == nil {
		return ErrServerNotStarted
	}
	return nil
}

// PreparedListener holds validated TLS state and an optional newly bound listener
// prepared during phase 1 of a two-phase listener reload.
//
//kakera:opaque
//kakera:failclosed
type PreparedListener struct {
	initialized bool
	mu          sync.Mutex
	consumed    bool
	srv         *Server
	updateTLS   bool
	nextTLSCfg  *tls.Config
	rebind      bool
	ln          net.Listener
}

// IsValid reports whether p is initialized and has not yet been committed or aborted.
func (p *PreparedListener) IsValid() bool {
	if p == nil || !p.initialized {
		return false
	}
	p.mu.Lock()
	valid := !p.consumed && p.srv != nil
	p.mu.Unlock()
	return valid
}

func (p *PreparedListener) consume() (srv *Server, updateTLS bool, nextTLS *tls.Config, rebind bool, ln net.Listener, ok bool) {
	if p == nil || !p.initialized {
		return nil, false, nil, false, nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.consumed || p.srv == nil {
		return nil, false, nil, false, nil, false
	}
	p.consumed = true
	ln = p.ln
	p.ln = nil
	return p.srv, p.updateTLS, p.nextTLSCfg, p.rebind, ln, true
}

// Abort releases any prepared listener without mutating live server state. Idempotent.
func (p *PreparedListener) Abort() {
	_, _, _, _, ln, ok := p.consume()
	if ok && ln != nil {
		_ = ln.Close()
	}
}

// Commit atomically applies the prepared TLS/listener change to the server.
// Lock order: reloadMu -> mu; old listener is closed only after reloadMu is released.
func (p *PreparedListener) Commit() (boundAddr string, drainOld func(), err error) {
	srv, updateTLS, nextTLS, rebind, ln, ok := p.consume()
	if !ok {
		return "", nil, fmt.Errorf("%w: prepared listener is invalid or already consumed", ErrInvalidConfig)
	}
	srv.reloadMu.Lock()
	return srv.finishCommitAndUnlock(updateTLS, nextTLS, rebind, ln)
}

// PrepareListener executes phase 1 of listener/TLS reload: parses TLS PEM and, when
// rebind is true, binds the new TCP listener without disrupting the active listener.
func (s *Server) PrepareListener(
	ctx context.Context,
	listenAddr string,
	updateTLS bool,
	tlsCertPEM []byte,
	tlsKeyPEM secret.Box,
	rebind bool,
) (*PreparedListener, error) {
	if !s.IsValid() {
		return nil, ErrServerInvalid
	}
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidConfig)
	}
	trimmedAddr := strings.TrimSpace(listenAddr)
	if rebind && trimmedAddr == "" {
		return nil, fmt.Errorf("%w: listenAddr is required when rebind is true", ErrInvalidConfig)
	}
	s.mu.Lock()
	readyErr := s.checkListenerReadyLocked()
	s.mu.Unlock()
	if readyErr != nil {
		return nil, readyErr
	}

	var nextTLS *tls.Config
	if updateTLS {
		var err error
		nextTLS, err = parseTLSPEM(tlsCertPEM, tlsKeyPEM)
		if err != nil {
			return nil, err
		}
	}

	var ln net.Listener
	if rebind {
		var err error
		ln, err = (&net.ListenConfig{}).Listen(ctx, "tcp", trimmedAddr)
		if err != nil {
			return nil, fmt.Errorf("httpserver: listen %s: %w", trimmedAddr, err)
		}
	}

	return &PreparedListener{
		initialized: true,
		srv:         s,
		updateTLS:   updateTLS,
		nextTLSCfg:  nextTLS,
		rebind:      rebind,
		ln:          ln,
	}, nil
}

// ReloadListener performs a serialized single-call TLS swap or listener rebind.
func (s *Server) ReloadListener(
	ctx context.Context,
	listenAddr string,
	updateTLS bool,
	tlsCertPEM []byte,
	tlsKeyPEM secret.Box,
	rebind bool,
) (boundAddr string, drainOld func(), err error) {
	if !s.IsValid() {
		return "", nil, ErrServerInvalid
	}
	s.reloadMu.Lock()
	prepared, err := s.PrepareListener(ctx, listenAddr, updateTLS, tlsCertPEM, tlsKeyPEM, rebind)
	if err != nil {
		s.reloadMu.Unlock()
		return "", nil, err
	}
	_, uTLS, nextTLS, rb, ln, ok := prepared.consume()
	if !ok {
		s.reloadMu.Unlock()
		prepared.Abort()
		return "", nil, fmt.Errorf("%w: prepared listener is invalid or already consumed", ErrInvalidConfig)
	}
	return s.finishCommitAndUnlock(uTLS, nextTLS, rb, ln)
}

func (s *Server) finishCommitAndUnlock(
	updateTLS bool,
	nextTLS *tls.Config,
	rebind bool,
	ln net.Listener,
) (boundAddr string, drainOld func(), err error) {
	res, err := s.commitPreparedLocked(updateTLS, nextTLS, rebind, ln)
	s.reloadMu.Unlock()
	if err != nil {
		return "", nil, err
	}
	if res.oldDynLn != nil {
		_ = res.oldDynLn.Close()
	}
	return res.boundAddr, res.drainOld, nil
}

type commitResult struct {
	boundAddr string
	drainOld  func()
	oldDynLn  *dynamicTLSListener
}

func (s *Server) commitPreparedLocked(
	updateTLS bool,
	nextTLS *tls.Config,
	rebind bool,
	ln net.Listener,
) (commitResult, error) {
	s.mu.Lock()
	if err := s.checkListenerReadyLocked(); err != nil {
		s.mu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		return commitResult{}, err
	}
	effectiveTLS := s.tlsConfig
	if updateTLS {
		effectiveTLS = nextTLS
	}
	if !rebind {
		if updateTLS {
			s.dynListener.setTLSConfig(effectiveTLS)
			s.tlsConfig = effectiveTLS
		}
		addr := s.boundAddr
		s.mu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		return commitResult{boundAddr: addr}, nil
	}

	srvNursery := s.srvNursery
	newDynLn := newDynamicTLSListener(ln, effectiveTLS)
	newSrv := s.newHTTPServer(srvNursery)
	if err := s.startServeLoopLocked(srvNursery, newSrv, newDynLn); err != nil {
		s.mu.Unlock()
		_ = newDynLn.Close()
		return commitResult{}, fmt.Errorf("httpserver: launch serve loop: %w", err)
	}

	oldSrv := s.httpServer
	oldDynLn := s.dynListener
	newBoundAddr := ln.Addr().String()

	s.httpServer = newSrv
	s.dynListener = newDynLn
	s.tlsConfig = effectiveTLS
	s.boundAddr = newBoundAddr
	if oldSrv != nil {
		s.drainingServers[oldSrv] = struct{}{}
	}
	s.mu.Unlock()

	var drainOld func()
	if oldSrv != nil {
		drainOld = s.makeDrainOldFunc(srvNursery, oldSrv)
	}
	return commitResult{
		boundAddr: newBoundAddr,
		drainOld:  drainOld,
		oldDynLn:  oldDynLn,
	}, nil
}

func (s *Server) makeDrainOldFunc(srvNursery *conc.Nursery, oldSrv *http.Server) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			if err := srvNursery.Go(func(nCtx context.Context) error {
				defer s.removeDrainingServer(oldSrv)
				graceCtx, cancel := context.WithTimeout(nCtx, defaultListenerDrainGrace)
				defer cancel()
				if sErr := oldSrv.Shutdown(graceCtx); sErr != nil {
					_ = oldSrv.Close()
				}
				return nil
			}); err != nil {
				_ = oldSrv.Close()
				s.removeDrainingServer(oldSrv)
			}
		})
	}
}

func (s *Server) removeDrainingServer(srv *http.Server) {
	s.mu.Lock()
	delete(s.drainingServers, srv)
	s.mu.Unlock()
}

func closeHTTPServers(servers []*http.Server, dynLn *dynamicTLSListener) []error {
	var errs []error
	if dynLn != nil {
		if err := dynLn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	seen := make(map[*http.Server]struct{}, len(servers))
	for _, srv := range servers {
		if srv == nil {
			continue
		}
		if _, dup := seen[srv]; dup {
			continue
		}
		seen[srv] = struct{}{}
		if err := srv.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errs
}

func shutdownHTTPServers(ctx context.Context, servers []*http.Server) []error {
	unique := make([]*http.Server, 0, len(servers))
	seen := make(map[*http.Server]struct{}, len(servers))
	for _, srv := range servers {
		if srv == nil {
			continue
		}
		if _, dup := seen[srv]; dup {
			continue
		}
		seen[srv] = struct{}{}
		unique = append(unique, srv)
	}
	if len(unique) == 0 {
		return nil
	}
	if len(unique) == 1 {
		if err := unique[0].Shutdown(ctx); err != nil {
			_ = unique[0].Close()
			return []error{err}
		}
		return nil
	}
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		for _, srv := range unique {
			_ = srv.Close()
		}
		return []error{err}
	}
	slotErrs := make([]error, len(unique))
	for i, srv := range unique {
		idx, target := i, srv
		if goErr := n.Go(func(context.Context) error {
			if sErr := target.Shutdown(ctx); sErr != nil {
				slotErrs[idx] = sErr
				_ = target.Close()
			}
			return nil
		}); goErr != nil {
			slotErrs[idx] = goErr
			_ = target.Close()
		}
	}
	if wErr := n.Close(); wErr != nil {
		slotErrs = append(slotErrs, wErr)
	}
	var out []error
	for _, e := range slotErrs {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}
