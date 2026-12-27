package aria2rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	DefaultCORSAllowOrigin = "*"
	DefaultBuildVersion    = "1.37.0-Kakera"
	DefaultMaxBodyBytes    = int64(4 << 20)

	wsShutdownGrace = 1 * time.Second
)

type Config struct {
	Engine          *engine.Engine
	Secret          secret.Box
	CORSAllowOrigin string
	BuildVersion    string
	Logger          *slog.Logger
	MaxBodyBytes    int64
	OnShutdown      func(force bool)
	DisableIPv6     bool
}

//kakera:opaque
//kakera:failclosed
type Server struct {
	backend      rpcBackend
	buildVersion string
	logger       *slog.Logger
	maxBodyBytes int64
	onShutdown   func(force bool)
	initialized  bool

	runtimeCfg atomic.Pointer[serverRuntimeConfig]

	secretMu  sync.RWMutex
	secret    secret.Box
	hasSecret bool

	wsNursery         *conc.Nursery
	shutdownCBNursery *conc.Nursery
	eventSubMu        sync.Mutex

	mu                 sync.Mutex
	closed             bool
	broadcasterStarted bool
	shutdownSoftFired  bool
	shutdownForceFired bool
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
	corsOrigin, err := normalizeCORSAllowOrigin(cfg.CORSAllowOrigin)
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
		buildVersion:      buildVer,
		logger:            logger,
		maxBodyBytes:      maxBody,
		onShutdown:        cfg.OnShutdown,
		hasSecret:         cfg.Secret.IsValid(),
		secret:            cfg.Secret,
		wsNursery:         wsNursery,
		shutdownCBNursery: shutdownCBNursery,
		activeWS:          make(map[*wsClient]struct{}),
		shutdownDone:      make(chan struct{}),
		initialized:       true,
	}
	s.runtimeCfg.Store(&serverRuntimeConfig{
		corsAllowOrigin: corsOrigin,
		disableIPv6:     cfg.DisableIPv6,
	})
	return s, nil
}

func (s *Server) IsValid() bool {
	return s != nil && s.initialized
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

	eventSub, wsClients := s.markClosedAndSnapshot()

	if eventSub != nil {
		eventSub.Close()
	}
	s.closeActiveWebSockets(ctx, wsClients)
	if s.wsNursery != nil {
		if err := s.wsNursery.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	s.secretMu.Lock()
	s.secret = secret.None()
	s.secretMu.Unlock()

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

func (s *Server) markClosedAndSnapshot() (*events.SystemSubscription, []*wsClient) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	sub := s.eventSub
	s.eventSub = nil
	clients := make([]*wsClient, 0, len(s.activeWS))
	for client := range s.activeWS {
		clients = append(clients, client)
	}
	clear(s.activeWS)
	return sub, clients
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
