package aria2rpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

const defaultListenerDrainGrace = 5 * time.Second

type dynamicTLSListener struct {
	net.Listener
	tlsCfg    atomic.Pointer[tls.Config]
	closed    atomic.Bool
	closeOnce sync.Once
}

func newDynamicTLSListener(ln net.Listener, cfg *tls.Config) *dynamicTLSListener {
	d := &dynamicTLSListener{Listener: ln}
	d.setTLSConfig(cfg)
	return d
}

func (l *dynamicTLSListener) setTLSConfig(cfg *tls.Config) {
	if cfg != nil {
		l.tlsCfg.Store(cfg.Clone())
		return
	}
	l.tlsCfg.Store(nil)
}

func (l *dynamicTLSListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if cfg := l.tlsCfg.Load(); cfg != nil {
		return tls.Server(conn, cfg), nil
	}
	return conn, nil
}

// Close returns nil on repeat calls so http.Server.Shutdown does not fail with net.ErrClosed after early listener close on Commit.
func (l *dynamicTLSListener) Close() error {
	var err error
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		err = l.Listener.Close()
	})
	return err
}

func (l *dynamicTLSListener) isClosed() bool {
	return l.closed.Load()
}

func parseTLSPEM(certPEM []byte, keyPEM secret.Box) (*tls.Config, error) {
	hasCert := len(certPEM) > 0
	hasKey := keyPEM.IsValid()
	if !hasCert && !hasKey {
		return nil, nil
	}
	if !hasCert || !hasKey {
		return nil, fmt.Errorf("%w: both TLSCertPEM and TLSKeyPEM must be provided", ErrInvalidConfig)
	}
	rawKey, _ := keyPEM.Reveal()
	cert, err := tls.X509KeyPair(certPEM, []byte(rawKey))
	if err != nil {
		return nil, fmt.Errorf("%w: load TLS cert/key PEM: %w", ErrInvalidConfig, err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

func (s *Server) newHTTPServer(srvNursery *conc.Nursery) *http.Server {
	return &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		IdleTimeout:       defaultIdleTimeout,
		BaseContext: func(net.Listener) context.Context {
			return srvNursery.Context()
		},
	}
}

func (s *Server) startServeLoopLocked(srvNursery *conc.Nursery, httpSrv *http.Server, dynLn *dynamicTLSListener) error {
	return srvNursery.Go(func(context.Context) error {
		serveErr := httpSrv.Serve(dynLn)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !dynLn.isClosed() {
			s.logger.Error("aria2rpc http serve error", slog.String("error", redact.Error(serveErr)))
		}
		return nil
	})
}

func (s *Server) checkListenerReadyLocked() error {
	if s.closed {
		return ErrServerClosed
	}
	if !s.started || s.starting || s.dynListener == nil || s.srvNursery == nil {
		return ErrServerNotStarted
	}
	return nil
}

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

func (p *PreparedListener) Abort() {
	_, _, _, _, ln, ok := p.consume()
	if ok && ln != nil {
		_ = ln.Close()
	}
}

func (p *PreparedListener) Commit() (boundAddr string, drainOld func(), err error) {
	srv, updateTLS, nextTLS, rebind, ln, ok := p.consume()
	if !ok {
		return "", nil, fmt.Errorf("%w: prepared listener is invalid or already consumed", ErrInvalidConfig)
	}
	srv.reloadMu.Lock()
	return srv.finishCommitAndUnlock(updateTLS, nextTLS, rebind, ln)
}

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
			return nil, fmt.Errorf("aria2rpc: listen %s: %w", trimmedAddr, err)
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
	if res.newNetAddr != nil {
		s.warnIfNonLoopbackUnauthenticated(res.newNetAddr, res.hasSecret)
	}
	return res.boundAddr, res.drainOld, nil
}

type commitResult struct {
	boundAddr  string
	drainOld   func()
	oldDynLn   *dynamicTLSListener
	newNetAddr net.Addr
	hasSecret  bool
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
		return commitResult{}, fmt.Errorf("aria2rpc: launch serve loop: %w", err)
	}

	oldSrv := s.httpServer
	oldDynLn := s.dynListener
	newNetAddr := ln.Addr()
	newBoundAddr := newNetAddr.String()

	s.httpServer = newSrv
	s.dynListener = newDynLn
	s.tlsConfig = effectiveTLS
	s.boundAddr = newBoundAddr
	s.boundNetAddr = newNetAddr
	if oldSrv != nil {
		s.drainingServers[oldSrv] = struct{}{}
	}
	hasSecret, _ := s.currentSecret()
	s.mu.Unlock()

	var drainOld func()
	if oldSrv != nil {
		drainOld = s.makeDrainOldFunc(srvNursery, oldSrv)
	}
	return commitResult{
		boundAddr:  newBoundAddr,
		drainOld:   drainOld,
		oldDynLn:   oldDynLn,
		newNetAddr: newNetAddr,
		hasSecret:  hasSecret,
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

func shutdownHTTPServers(ctx context.Context, active *http.Server, draining []*http.Server) []error {
	servers := make([]*http.Server, 0, 1+len(draining))
	if active != nil {
		servers = append(servers, active)
	}
	for _, srv := range draining {
		if srv != nil {
			servers = append(servers, srv)
		}
	}
	if len(servers) == 0 {
		return nil
	}
	if len(servers) == 1 {
		if err := servers[0].Shutdown(ctx); err != nil {
			_ = servers[0].Close()
			return []error{err}
		}
		return nil
	}
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		for _, srv := range servers {
			_ = srv.Close()
		}
		return []error{err}
	}
	slotErrs := make([]error, len(servers))
	for i, srv := range servers {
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
