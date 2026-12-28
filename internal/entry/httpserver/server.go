package httpserver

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

const (
	// DefaultListenAddr is the default TCP bind address when Config.ListenAddr is blank.
	DefaultListenAddr = "127.0.0.1:6800"
	// DefaultReadHeaderTimeout bounds HTTP header read duration.
	DefaultReadHeaderTimeout = 10 * time.Second
	// DefaultIdleTimeout bounds keep-alive idle connection lifetime.
	DefaultIdleTimeout = 60 * time.Second
)

// Config configures a unified HTTP/TLS gateway Server.
type Config struct {
	ListenAddr        string
	CORSAllowOrigin   string
	TLSConfig         *tls.Config
	TLSCertPEM        []byte
	TLSKeyPEM         secret.Box
	NativeAPI         http.Handler
	WebUI             http.Handler
	EnableMetrics     bool
	EnablePprof       bool
	CompatMounts      []CompatMount
	ReadHeaderTimeout time.Duration
	IdleTimeout       time.Duration
	Logger            *slog.Logger
}

// Server hosts the unified HTTP/TLS listener and route dispatcher.
// Lock order: reloadMu -> mu. Shutdown and Close never acquire reloadMu.
//
//kakera:opaque
//kakera:failclosed
type Server struct {
	initialized       bool
	listenAddr        string
	readHeaderTimeout time.Duration
	idleTimeout       time.Duration
	logger            *slog.Logger
	router            *gatewayRouter

	reloadMu sync.Mutex

	mu                  sync.Mutex
	tlsConfig           *tls.Config
	starting            bool
	started             bool
	closed              bool
	forceCloseRequested bool
	boundAddr           string
	httpServer          *http.Server
	dynListener         *dynamicTLSListener
	drainingServers     map[*http.Server]struct{}
	closingServers      []*http.Server
	srvNursery          *conc.Nursery

	shutdownStarted atomic.Bool
	shutdownDone    chan struct{}
}

// NewServer validates cfg and constructs an initialized Server ready for Start or Handler use.
func NewServer(cfg Config) (*Server, error) {
	if cfg.ReadHeaderTimeout < 0 {
		return nil, fmt.Errorf("%w: ReadHeaderTimeout must be >= 0", ErrInvalidConfig)
	}
	if cfg.IdleTimeout < 0 {
		return nil, fmt.Errorf("%w: IdleTimeout must be >= 0", ErrInvalidConfig)
	}
	listenAddr := strings.TrimSpace(cfg.ListenAddr)
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	tlsCfg, err := resolveTLSConfig(cfg.TLSConfig, cfg.TLSCertPEM, cfg.TLSKeyPEM)
	if err != nil {
		return nil, err
	}
	router, err := newGatewayRouter(
		RuntimeUpdate{
			CORSAllowOrigin: cfg.CORSAllowOrigin,
			EnableMetrics:   cfg.EnableMetrics,
			EnablePprof:     cfg.EnablePprof,
		},
		cfg.NativeAPI,
		cfg.WebUI,
		cfg.CompatMounts,
	)
	if err != nil {
		return nil, err
	}
	readHeaderTimeout := cfg.ReadHeaderTimeout
	if readHeaderTimeout == 0 {
		readHeaderTimeout = DefaultReadHeaderTimeout
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = DefaultIdleTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Server{
		initialized:       true,
		listenAddr:        listenAddr,
		readHeaderTimeout: readHeaderTimeout,
		idleTimeout:       idleTimeout,
		logger:            logger,
		router:            router,
		tlsConfig:         tlsCfg,
		drainingServers:   make(map[*http.Server]struct{}),
		shutdownDone:      make(chan struct{}),
	}, nil
}

// IsValid reports whether s was constructed via NewServer.
func (s *Server) IsValid() bool {
	return s != nil && s.initialized
}

// Handler returns the root HTTP handler. Invalid servers fail closed with 503 JSON.
func (s *Server) Handler() http.Handler {
	if !s.IsValid() {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusServiceUnavailable, codeServiceUnavailable, ErrServerInvalid.Error())
		})
	}
	return s.router
}

// Addr returns the bound TCP address after Start, or "" if not yet started.
func (s *Server) Addr() string {
	if !s.IsValid() {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

// UpdateRuntime atomically replaces hot-reloadable CORS and diagnostic route flags.
func (s *Server) UpdateRuntime(upd RuntimeUpdate) error {
	if !s.IsValid() {
		return ErrServerInvalid
	}
	corsOrigin, err := normalizeCORSAllowOrigin(upd.CORSAllowOrigin)
	if err != nil {
		return err
	}
	upd.CORSAllowOrigin = corsOrigin
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrServerClosed
	}
	return s.router.updateRuntime(upd)
}

// SetNativeAPI installs or clears the /kakera/api/v1, /metrics, and /debug/pprof delegate.
func (s *Server) SetNativeAPI(h http.Handler) {
	if !s.IsValid() {
		return
	}
	norm := normalizeSubHandler(h)
	s.mu.Lock()
	defer s.mu.Unlock()
	if norm == nil {
		s.router.setNativeAPI(nil)
		return
	}
	if !s.closed {
		s.router.setNativeAPI(norm)
	}
}

// SetWebUI installs or clears the root fallback WebUI delegate.
func (s *Server) SetWebUI(h http.Handler) {
	if !s.IsValid() {
		return
	}
	norm := normalizeSubHandler(h)
	s.mu.Lock()
	defer s.mu.Unlock()
	if norm == nil {
		s.router.setWebUI(nil)
		return
	}
	if !s.closed {
		s.router.setWebUI(norm)
	}
}

// UpdateCompatMounts atomically replaces the entire compatibility mount table.
// Invalid or conflicting mounts leave the live routing table unchanged.
func (s *Server) UpdateCompatMounts(mounts []CompatMount) error {
	if !s.IsValid() {
		return ErrServerInvalid
	}
	tbl, err := buildCompatRouteTable(mounts)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrServerClosed
	}
	s.router.compatMounts.Store(tbl)
	return nil
}

// Start binds the TCP listener and begins serving requests.
func (s *Server) Start(ctx context.Context) error {
	if !s.IsValid() {
		return ErrServerInvalid
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidConfig)
	}
	if err := s.beginStart(); err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.listenAddr)
	if err != nil {
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return fmt.Errorf("httpserver: listen %s: %w", s.listenAddr, err)
	}
	return s.finishStart(ln)
}

func (s *Server) beginStart() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrServerClosed
	}
	if s.started || s.starting {
		return ErrServerAlreadyStarted
	}
	s.starting = true
	return nil
}

func (s *Server) finishStart(ln net.Listener) error {
	srvNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		s.mu.Lock()
		s.starting = false
		s.mu.Unlock()
		return fmt.Errorf("httpserver: create server nursery: %w", err)
	}
	httpSrv := s.newHTTPServer(srvNursery)

	s.mu.Lock()
	if s.closed {
		s.starting = false
		s.mu.Unlock()
		_ = ln.Close()
		_ = srvNursery.Close()
		return ErrServerClosed
	}
	dynLn := newDynamicTLSListener(ln, s.tlsConfig)
	if err := s.startServeLoopLocked(srvNursery, httpSrv, dynLn); err != nil {
		s.starting = false
		s.mu.Unlock()
		_ = dynLn.Close()
		_ = srvNursery.Close()
		return fmt.Errorf("httpserver: launch serve loop: %w", err)
	}
	s.boundAddr = ln.Addr().String()
	s.httpServer = httpSrv
	s.dynListener = dynLn
	s.srvNursery = srvNursery
	s.started = true
	s.starting = false
	s.mu.Unlock()
	return nil
}

func (s *Server) newHTTPServer(srvNursery *conc.Nursery) *http.Server {
	return &http.Server{
		Handler:           s.router,
		ReadHeaderTimeout: s.readHeaderTimeout,
		IdleTimeout:       s.idleTimeout,
		BaseContext: func(net.Listener) context.Context {
			return srvNursery.Context()
		},
	}
}

func (s *Server) startServeLoopLocked(srvNursery *conc.Nursery, httpSrv *http.Server, dynLn *dynamicTLSListener) error {
	return srvNursery.Go(func(context.Context) error {
		serveErr := httpSrv.Serve(dynLn)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !dynLn.isClosed() {
			s.logger.Error("httpserver serve error", slog.String("error", redact.Error(serveErr)))
		}
		return nil
	})
}

// Shutdown gracefully drains active HTTP connections and waits for server goroutines.
// It is idempotent and concurrency-safe with Close.
func (s *Server) Shutdown(ctx context.Context) error {
	if !s.IsValid() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.shutdownStarted.CompareAndSwap(false, true) {
		defer close(s.shutdownDone)
		return s.performShutdown(ctx, false)
	}
	select {
	case <-s.shutdownDone:
		return nil
	default:
	}
	select {
	case <-s.shutdownDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close immediately closes active listeners and connections and waits for nursery drain.
// It is idempotent and unblocks any concurrent Shutdown call.
func (s *Server) Close() error {
	if !s.IsValid() {
		return nil
	}
	if s.shutdownStarted.CompareAndSwap(false, true) {
		defer close(s.shutdownDone)
		return s.performShutdown(context.Background(), true)
	}
	s.mu.Lock()
	s.closed = true
	s.forceCloseRequested = true
	servers := s.collectAllServersLocked()
	dynLn := s.dynListener
	s.mu.Unlock()
	_ = closeHTTPServers(servers, dynLn)
	<-s.shutdownDone
	return nil
}

func (s *Server) collectAllServersLocked() []*http.Server {
	servers := make([]*http.Server, 0, 1+len(s.drainingServers)+len(s.closingServers))
	servers = append(servers, s.closingServers...)
	if s.httpServer != nil {
		servers = append(servers, s.httpServer)
	}
	for srv := range s.drainingServers {
		if srv != nil {
			servers = append(servers, srv)
		}
	}
	return servers
}

func (s *Server) performShutdown(ctx context.Context, immediate bool) error {
	s.mu.Lock()
	s.closed = true
	if immediate {
		s.forceCloseRequested = true
	}
	servers := s.collectAllServersLocked()
	clear(s.drainingServers)
	s.closingServers = servers
	dynLn, srvNursery, force := s.dynListener, s.srvNursery, s.forceCloseRequested
	s.mu.Unlock()

	var errs []error
	if force {
		errs = append(errs, closeHTTPServers(servers, dynLn)...)
	} else {
		errs = append(errs, shutdownHTTPServers(ctx, servers)...)
	}
	if srvNursery != nil {
		if err := srvNursery.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	s.router.clearCompatMounts()
	s.mu.Lock()
	s.closingServers = nil
	s.mu.Unlock()
	return errors.Join(errs...)
}
