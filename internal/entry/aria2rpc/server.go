package aria2rpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
)

const (
	DefaultListenAddr      = "127.0.0.1:6800"
	DefaultCORSAllowOrigin = "*"
	DefaultBuildVersion    = "1.37.0-Kakera"
	DefaultMaxBodyBytes    = int64(4 << 20)

	defaultReadHeaderTimeout = 10 * time.Second
	defaultIdleTimeout       = 60 * time.Second
	wsShutdownGrace          = 1 * time.Second
)

type Config struct {
	Engine                *engine.Engine
	ListenAddr            string
	Secret                secret.Box
	CORSAllowOrigin       string
	TLSConfig             *tls.Config
	TLSCertPEM            []byte
	TLSKeyPEM             secret.Box
	BuildVersion          string
	Logger                *slog.Logger
	MaxBodyBytes          int64
	WebUI                 http.Handler
	NativeAPI             http.Handler
	Compat                *CompatMount
	OnShutdown            func(force bool)
	DisableIPv6           bool
	ReadOnlyGlobalOptions map[string]string
	RuntimeOptionsStore   RuntimeOptionsStore
	ActiveBTTrackers      func(infoHash string) []string
}

//kakera:opaque
//kakera:failclosed
type Server struct {
	backend          rpcBackend
	listenAddr       string
	tlsConfig        *tls.Config
	buildVersion     string
	logger           *slog.Logger
	maxBodyBytes     int64
	onShutdown       func(force bool)
	runtimeOptions   RuntimeOptionsStore
	activeBTTrackers func(infoHash string) []string
	initialized      bool

	runtimeCfg atomic.Pointer[serverRuntimeConfig]
	webUI      atomic.Pointer[http.Handler]
	nativeAPI  atomic.Pointer[http.Handler]
	compat     atomic.Pointer[compatRouteTable]

	// reloadMu lock ordering: reloadMu -> s.mu -> s.secretMu (Shutdown never acquires reloadMu).
	reloadMu  sync.Mutex
	secretMu  sync.RWMutex
	secret    secret.Box
	hasSecret bool

	handler           http.Handler
	wsNursery         *conc.Nursery
	shutdownCBNursery *conc.Nursery
	eventSubMu        sync.Mutex

	mu                 sync.Mutex
	starting           bool
	started            bool
	closed             bool
	broadcasterStarted bool
	shutdownSoftFired  bool
	shutdownForceFired bool
	boundAddr          string
	boundNetAddr       net.Addr
	httpServer         *http.Server
	dynListener        *dynamicTLSListener
	drainingServers    map[*http.Server]struct{}
	srvNursery         *conc.Nursery
	eventSub           *events.SystemSubscription
	activeWS           map[*wsClient]struct{}

	shutdownCBActive atomic.Int32
	shutdownStarted  atomic.Bool
	shutdownDone     chan struct{}
}

func NewServer(cfg Config) (*Server, error) {
	if cfg.Engine == nil || !cfg.Engine.IsValid() {
		return nil, fmt.Errorf("%w: valid Engine is required", ErrInvalidConfig)
	}
	return newServerWithBackend(cfg, engineBackend{eng: cfg.Engine})
}

func newServerWithBackend(cfg Config, backend rpcBackend) (*Server, error) {
	if backend == nil {
		return nil, fmt.Errorf("%w: backend is required", ErrInvalidConfig)
	}
	if cfg.MaxBodyBytes < 0 {
		return nil, fmt.Errorf("%w: MaxBodyBytes must be >= 0", ErrInvalidConfig)
	}
	listenAddr := strings.TrimSpace(cfg.ListenAddr)
	if listenAddr == "" {
		listenAddr = DefaultListenAddr
	}
	corsOrigin, err := normalizeCORSAllowOrigin(cfg.CORSAllowOrigin)
	if err != nil {
		return nil, err
	}
	tlsCfg, err := resolveTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	readOnlyGlobalOpts, err := sanitizeReadOnlyGlobalOptions(cfg.ReadOnlyGlobalOptions)
	if err != nil {
		return nil, err
	}
	compatTable, err := buildCompatRouteTable(cfg.Compat)
	if err != nil {
		return nil, err
	}
	buildVer := strings.TrimSpace(cfg.BuildVersion)
	if buildVer == "" {
		buildVer = DefaultBuildVersion
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody == 0 {
		maxBody = DefaultMaxBodyBytes
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	wsNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		return nil, fmt.Errorf("%w: init ws nursery: %w", ErrInvalidConfig, err)
	}
	shutdownCBNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = wsNursery.Close()
		return nil, fmt.Errorf("%w: init shutdown callback nursery: %w", ErrInvalidConfig, err)
	}

	s := &Server{
		backend:           backend,
		listenAddr:        listenAddr,
		tlsConfig:         tlsCfg,
		buildVersion:      buildVer,
		logger:            logger,
		maxBodyBytes:      maxBody,
		onShutdown:        cfg.OnShutdown,
		runtimeOptions:    cfg.RuntimeOptionsStore,
		activeBTTrackers:  cfg.ActiveBTTrackers,
		hasSecret:         cfg.Secret.IsValid(),
		secret:            cfg.Secret,
		wsNursery:         wsNursery,
		shutdownCBNursery: shutdownCBNursery,
		activeWS:          make(map[*wsClient]struct{}),
		drainingServers:   make(map[*http.Server]struct{}),
		shutdownDone:      make(chan struct{}),
		initialized:       true,
	}
	s.runtimeCfg.Store(&serverRuntimeConfig{
		corsAllowOrigin:       corsOrigin,
		disableIPv6:           cfg.DisableIPv6,
		readOnlyGlobalOptions: readOnlyGlobalOpts,
	})
	if cfg.WebUI != nil {
		ui := cfg.WebUI
		s.webUI.Store(&ui)
	}
	if cfg.NativeAPI != nil {
		api := cfg.NativeAPI
		s.nativeAPI.Store(&api)
	}
	if compatTable != nil {
		s.compat.Store(compatTable)
	}
	s.handler = s.buildHandler()
	return s, nil
}

func resolveTLSConfig(cfg Config) (*tls.Config, error) {
	hasPEM := len(cfg.TLSCertPEM) > 0 || cfg.TLSKeyPEM.IsValid()
	if cfg.TLSConfig != nil && hasPEM {
		return nil, fmt.Errorf("%w: TLSConfig and TLSCertPEM/TLSKeyPEM are mutually exclusive", ErrInvalidConfig)
	}
	if cfg.TLSConfig != nil {
		return cfg.TLSConfig.Clone(), nil
	}
	return parseTLSPEM(cfg.TLSCertPEM, cfg.TLSKeyPEM)
}

func (s *Server) IsValid() bool {
	return s != nil && s.initialized
}

func (s *Server) Handler() http.Handler {
	if !s.IsValid() {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(marshalRPCPayload(rpcErrorResponse{
				JSONRPC: jsonRPCVersion,
				ID:      nullJSONID(),
				Error:   *newRPCErr(CodeInternalError, ErrServerInvalid.Error()),
			}))
		})
	}
	return s.handler
}

func (s *Server) Addr() string {
	if !s.IsValid() {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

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
		s.abortStart()
		return fmt.Errorf("aria2rpc: listen %s: %w", s.listenAddr, err)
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

func (s *Server) abortStart() {
	s.mu.Lock()
	s.starting = false
	s.mu.Unlock()
}

func (s *Server) finishStart(ln net.Listener) error {
	srvNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		s.abortStart()
		return fmt.Errorf("aria2rpc: create server nursery: %w", err)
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
		return fmt.Errorf("aria2rpc: launch serve loop: %w", err)
	}
	s.boundAddr = ln.Addr().String()
	s.boundNetAddr = ln.Addr()
	s.httpServer = httpSrv
	s.dynListener = dynLn
	s.srvNursery = srvNursery
	s.started = true
	s.starting = false
	hasSecret, _ := s.currentSecret()
	s.mu.Unlock()

	s.ensureEventBroadcaster()
	s.warnIfNonLoopbackUnauthenticated(ln.Addr(), hasSecret)
	return nil
}

func (s *Server) warnIfNonLoopbackUnauthenticated(addr net.Addr, hasSecret bool) {
	if hasSecret || addr == nil {
		return
	}
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return
	}
	if tcpAddr.IP == nil || !tcpAddr.IP.IsLoopback() {
		s.logger.Warn(
			"aria2rpc listening on non-loopback address without rpc-secret authentication",
			slog.String("addr", addr.String()),
		)
	}
}

// Shutdown clears secret.Box while keeping hasSecret unchanged so post-shutdown auth stays fail-closed; idempotent.
func (s *Server) Shutdown(ctx context.Context) error {
	if !s.IsValid() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.shutdownStarted.CompareAndSwap(false, true) {
		defer close(s.shutdownDone)
		return s.performShutdown(ctx)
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

func (s *Server) performShutdown(ctx context.Context) error {
	var errs []error

	httpSrv, draining, srvNursery, eventSub, wsClients := s.markClosedAndSnapshot()

	if eventSub != nil {
		eventSub.Close()
	}
	s.closeActiveWebSockets(ctx, wsClients)
	if s.wsNursery != nil {
		if err := s.wsNursery.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	errs = append(errs, shutdownHTTPServers(ctx, httpSrv, draining)...)
	if srvNursery != nil {
		if err := srvNursery.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	s.secretMu.Lock()
	s.secret = secret.None()
	s.secretMu.Unlock()
	s.compat.Store(nil)

	// Skip Close when invoked synchronously from OnShutdown to avoid self-deadlock.
	if s.shutdownCBNursery != nil {
		s.shutdownCBNursery.Cancel(nil)
		if s.shutdownCBActive.Load() == 0 {
			if err := s.shutdownCBNursery.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}

func (s *Server) closeActiveWebSockets(ctx context.Context, wsClients []*wsClient) {
	if len(wsClients) == 0 {
		return
	}
	for _, c := range wsClients {
		c.stop()
	}

	wsGraceCtx, cancelWS := context.WithTimeout(ctx, wsShutdownGrace)
	defer cancelWS()

	forceClose := func() {
		if s.wsNursery != nil {
			s.wsNursery.Cancel(nil)
		}
		for _, c := range wsClients {
			if c.conn != nil {
				_ = c.conn.CloseNow()
			}
		}
	}

	if wsGraceCtx.Err() != nil {
		forceClose()
		return
	}

	afterDone := make(chan struct{})
	stopAfter := context.AfterFunc(wsGraceCtx, func() {
		defer close(afterDone)
		forceClose()
	})
	defer func() {
		if !stopAfter() {
			<-afterDone
		}
	}()

	closeNursery, err := conc.NewNursery(wsGraceCtx)
	if err != nil {
		forceClose()
		return
	}
	for _, c := range wsClients {
		client := c
		if client.conn == nil {
			continue
		}
		if err := closeNursery.Go(func(context.Context) error {
			_ = client.conn.Close(websocket.StatusGoingAway, "server shutting down")
			return nil
		}); err != nil {
			_ = client.conn.CloseNow()
		}
	}
	_ = closeNursery.Wait()
}

func (s *Server) markClosedAndSnapshot() (*http.Server, []*http.Server, *conc.Nursery, *events.SystemSubscription, []*wsClient) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	sub := s.eventSub
	s.eventSub = nil
	draining := make([]*http.Server, 0, len(s.drainingServers))
	for srv := range s.drainingServers {
		draining = append(draining, srv)
	}
	clear(s.drainingServers)
	clients := make([]*wsClient, 0, len(s.activeWS))
	for client := range s.activeWS {
		clients = append(clients, client)
	}
	clear(s.activeWS)
	return s.httpServer, draining, s.srvNursery, sub, clients
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/jsonrpc", s.handleJSONRPC)
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/api/v2/", s.handleAPIv2)
	mux.HandleFunc("/metrics", s.handleNativeAPI)
	mux.HandleFunc("/debug/pprof/", s.handleNativeAPI)
	mux.HandleFunc("/debug/pprof", s.handleNativeAPI)
	mux.HandleFunc("/", s.handleRoot)
	return mux
}

func (s *Server) handleJSONRPC(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodOptions:
		s.handleCORSPreflight(w)
	case http.MethodPost:
		s.handleHTTPPost(w, r)
	case http.MethodGet:
		s.handleWebSocket(w, r)
	default:
		setCORSOriginHeader(w, s.corsOrigin())
		w.Header().Set("Allow", "POST, GET, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleCORSPreflight(w http.ResponseWriter) {
	if origin := s.corsOrigin(); origin != "" {
		setCORSOriginHeader(w, origin)
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	origin := s.corsOrigin()
	setCORSOriginHeader(w, origin)
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	case http.MethodOptions:
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleHTTPPost(w http.ResponseWriter, r *http.Request) {
	setCORSOriginHeader(w, s.corsOrigin())
	limited := http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		s.writeHTTPBodyReadError(w, err)
		return
	}
	res := s.handlePayloadWithHooks(r.Context(), body, nil)
	if len(res.body) == 0 {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if res.isSingleError {
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write(res.body)
	}
	_ = http.NewResponseController(w).Flush()
	s.firePostWriteHooks(res.hooks)
}

func (s *Server) writeHTTPBodyReadError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write(marshalRPCPayload(rpcErrorResponse{
			JSONRPC: jsonRPCVersion,
			ID:      nullJSONID(),
			Error:   *newRPCErr(CodeInvalidRequest, "request body exceeds maximum size"),
		}))
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(marshalRPCPayload(rpcErrorResponse{
		JSONRPC: jsonRPCVersion,
		ID:      nullJSONID(),
		Error:   *newRPCErr(CodeParseError, "Parse error"),
	}))
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if s.isClosed() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	s.ensureEventBroadcaster()
	acceptOpts, err := s.wsAcceptOptionsForRequest(r)
	if err != nil {
		s.logger.Debug("aria2rpc websocket origin rejected", slog.String("error", redact.Error(err)))
		http.Error(w, "websocket origin not allowed", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		s.logger.Debug("aria2rpc websocket accept failed", slog.String("error", redact.Error(err)))
		return
	}
	conn.SetReadLimit(s.maxBodyBytes)
	client := newWSClient(conn, false)
	if !s.registerWSConn(client) {
		client.stop()
		_ = conn.CloseNow()
		return
	}
	done := make(chan struct{})
	if err := s.wsNursery.Go(func(nCtx context.Context) error {
		defer close(done)
		defer s.unregisterWSConn(client)
		s.serveWSConn(nCtx, client)
		return nil
	}); err != nil {
		s.unregisterWSConn(client)
		client.stop()
		_ = conn.CloseNow()
		return
	}
	<-done
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Server) registerWSConn(client *wsClient) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	hasSecret, _ := s.currentSecret()
	if !hasSecret {
		client.markAuthed()
	}
	s.activeWS[client] = struct{}{}
	return true
}

func (s *Server) unregisterWSConn(client *wsClient) {
	s.mu.Lock()
	delete(s.activeWS, client)
	s.mu.Unlock()
}

func setCORSOriginHeader(w http.ResponseWriter, origin string) {
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
}

type postWriteHooks struct {
	shutdownSoft  bool
	shutdownForce bool
}

func (s *Server) scheduleShutdownCallback(hooks *postWriteHooks, force bool) {
	if s.onShutdown == nil {
		return
	}
	if hooks != nil {
		if force {
			hooks.shutdownForce = true
		} else {
			hooks.shutdownSoft = true
		}
		return
	}
	s.dispatchShutdownCallback(force)
}

func (s *Server) firePostWriteHooks(hooks *postWriteHooks) {
	if hooks == nil || s.onShutdown == nil {
		return
	}
	if hooks.shutdownForce {
		s.dispatchShutdownCallback(true)
	} else if hooks.shutdownSoft {
		s.dispatchShutdownCallback(false)
	}
	hooks.shutdownSoft = false
	hooks.shutdownForce = false
}

func (s *Server) claimShutdownDispatch(force bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if force {
		if s.shutdownForceFired {
			return false
		}
		s.shutdownForceFired = true
		s.shutdownSoftFired = true
		return true
	}
	if s.shutdownSoftFired || s.shutdownForceFired {
		return false
	}
	s.shutdownSoftFired = true
	return true
}

func (s *Server) dispatchShutdownCallback(force bool) {
	cb := s.onShutdown
	if cb == nil || s.shutdownCBNursery == nil {
		return
	}
	if !s.claimShutdownDispatch(force) {
		return
	}
	s.shutdownCBActive.Add(1)
	if err := s.shutdownCBNursery.Go(func(context.Context) error {
		defer s.shutdownCBActive.Add(-1)
		cb(force)
		return nil
	}); err != nil {
		s.shutdownCBActive.Add(-1)
		if !errors.Is(err, conc.ErrNurseryClosed) {
			s.logger.Debug("aria2rpc shutdown callback skipped", slog.String("error", redact.Error(err)))
		}
	}
}
