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
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/internal/entry/compat"
)

const (
	DefaultCORSAllowOrigin = "*"
	DefaultBuildVersion    = "1.37.0-Kakera"
	DefaultMaxBodyBytes    = int64(4 << 20)

	jsonRPCPath     = "/jsonrpc"
	wsShutdownGrace = 1 * time.Second
)

type Config struct {
	Engine          *engine.Engine
	GlobalConfig    compat.GlobalConfigBridge
	Credentials     compat.Credentials
	CORSAllowOrigin string
	BuildVersion    string
	Logger          *slog.Logger
	MaxBodyBytes    int64
	AllowShutdown   bool
	OnShutdown      func(force bool)
	DisableIPv6     bool
}

// Handler serves the Aria2 JSON-RPC 2.0 HTTP + WebSocket plugin on /jsonrpc.
// Lock order: eventSubMu -> mu -> credsMu.
//
//kakera:opaque
//kakera:failclosed
type Handler struct {
	backend      rpcBackend
	globalConfig compat.GlobalConfigBridge
	buildVersion string
	logger       *slog.Logger
	maxBodyBytes int64
	onShutdown   func(force bool)
	initialized  bool

	runtimeCfg    atomic.Pointer[handlerRuntimeConfig]
	allowShutdown atomic.Bool

	credsMu      sync.RWMutex
	creds        compat.Credentials
	authRequired bool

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

var _ http.Handler = (*Handler)(nil)

func NewHandler(cfg Config) (*Handler, error) {
	if cfg.Engine == nil || !cfg.Engine.IsValid() {
		return nil, fmt.Errorf("%w: valid Engine is required", ErrInvalidConfig)
	}
	return newHandlerWithBackend(cfg, engineBackend{eng: cfg.Engine})
}

func newHandlerWithBackend(cfg Config, backend rpcBackend) (*Handler, error) {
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

	h := &Handler{
		backend:           backend,
		globalConfig:      cfg.GlobalConfig,
		buildVersion:      buildVer,
		logger:            logger,
		maxBodyBytes:      maxBody,
		onShutdown:        cfg.OnShutdown,
		creds:             cfg.Credentials,
		authRequired:      cfg.Credentials.AuthRequired(),
		wsNursery:         wsNursery,
		shutdownCBNursery: shutdownCBNursery,
		activeWS:          make(map[*wsClient]struct{}),
		shutdownDone:      make(chan struct{}),
		initialized:       true,
	}
	h.allowShutdown.Store(cfg.AllowShutdown)
	h.runtimeCfg.Store(&handlerRuntimeConfig{
		corsAllowOrigin: corsOrigin,
		disableIPv6:     cfg.DisableIPv6,
	})
	return h, nil
}

func (h *Handler) IsValid() bool {
	return h != nil && h.initialized
}

// ServeHTTP serves /jsonrpc (POST JSON-RPC 2.0, GET WebSocket, OPTIONS preflight) and returns 404 elsewhere.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.IsValid() {
		writeServiceUnavailableRPC(w, CodeInternalError, ErrHandlerInvalid.Error())
		return
	}
	if h.isClosed() {
		writeServiceUnavailableRPC(w, CodeAria2EngineClosed, ErrHandlerClosed.Error())
		return
	}
	if r.URL.Path != jsonRPCPath {
		http.NotFound(w, r)
		return
	}
	h.handleJSONRPC(w, r)
}

func writeServiceUnavailableRPC(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write(marshalRPCPayload(rpcErrorResponse{
		JSONRPC: jsonRPCVersion,
		ID:      nullJSONID(),
		Error:   *newRPCErr(code, msg),
	}))
}

// Shutdown drains active WebSockets and clears credentials while keeping authRequired=true so post-shutdown auth stays fail-closed; idempotent.
func (h *Handler) Shutdown(ctx context.Context) error {
	if !h.IsValid() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if h.shutdownStarted.CompareAndSwap(false, true) {
		defer close(h.shutdownDone)
		return h.performShutdown(ctx)
	}
	select {
	case <-h.shutdownDone:
		return nil
	default:
	}
	select {
	case <-h.shutdownDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Handler) performShutdown(ctx context.Context) error {
	var errs []error

	eventSub, wsClients := h.markClosedAndSnapshot()

	if eventSub != nil {
		eventSub.Close()
	}
	h.closeActiveWebSockets(ctx, wsClients)
	if h.wsNursery != nil {
		if err := h.wsNursery.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	h.credsMu.Lock()
	h.creds = compat.Credentials{}
	h.authRequired = true
	h.credsMu.Unlock()

	// Skip Close when invoked synchronously from OnShutdown to avoid self-deadlock.
	if h.shutdownCBNursery != nil {
		h.shutdownCBNursery.Cancel(nil)
		if h.shutdownCBActive.Load() == 0 {
			if err := h.shutdownCBNursery.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}

	return errors.Join(errs...)
}

func (h *Handler) closeActiveWebSockets(ctx context.Context, wsClients []*wsClient) {
	if len(wsClients) == 0 {
		return
	}
	for _, c := range wsClients {
		c.stop()
	}

	wsGraceCtx, cancelWS := context.WithTimeout(ctx, wsShutdownGrace)
	defer cancelWS()

	forceClose := func() {
		if h.wsNursery != nil {
			h.wsNursery.Cancel(nil)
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

func (h *Handler) markClosedAndSnapshot() (*events.SystemSubscription, []*wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	sub := h.eventSub
	h.eventSub = nil
	clients := make([]*wsClient, 0, len(h.activeWS))
	for client := range h.activeWS {
		clients = append(clients, client)
	}
	clear(h.activeWS)
	return sub, clients
}

func (h *Handler) handleJSONRPC(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodOptions:
		h.handleCORSPreflight(w)
	case http.MethodPost:
		h.handleHTTPPost(w, r)
	case http.MethodGet:
		h.handleWebSocket(w, r)
	default:
		setCORSOriginHeader(w, h.corsOrigin())
		w.Header().Set("Allow", "POST, GET, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleCORSPreflight(w http.ResponseWriter) {
	if origin := h.corsOrigin(); origin != "" {
		setCORSOriginHeader(w, origin)
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleHTTPPost(w http.ResponseWriter, r *http.Request) {
	setCORSOriginHeader(w, h.corsOrigin())
	limited := http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		h.writeHTTPBodyReadError(w, err)
		return
	}
	res := h.handlePayloadWithHooks(r.Context(), body, nil)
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
	h.firePostWriteHooks(res.hooks)
}

func (h *Handler) writeHTTPBodyReadError(w http.ResponseWriter, err error) {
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

func (h *Handler) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if h.isClosed() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	h.ensureEventBroadcaster()
	acceptOpts, err := h.wsAcceptOptionsForRequest(r)
	if err != nil {
		h.logger.Debug("aria2rpc websocket origin rejected", slog.String("error", redact.Error(err)))
		http.Error(w, "websocket origin not allowed", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		h.logger.Debug("aria2rpc websocket accept failed", slog.String("error", redact.Error(err)))
		return
	}
	conn.SetReadLimit(h.maxBodyBytes)
	client := newWSClient(conn, false)
	if !h.registerWSConn(client) {
		client.stop()
		_ = conn.CloseNow()
		return
	}
	done := make(chan struct{})
	if err := h.wsNursery.Go(func(nCtx context.Context) error {
		defer close(done)
		defer h.unregisterWSConn(client)
		h.serveWSConn(nCtx, client)
		return nil
	}); err != nil {
		h.unregisterWSConn(client)
		client.stop()
		_ = conn.CloseNow()
		return
	}
	<-done
}

func (h *Handler) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *Handler) registerWSConn(client *wsClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if authReq, _ := h.currentCreds(); !authReq {
		client.markAuthed()
	}
	h.activeWS[client] = struct{}{}
	return true
}

func (h *Handler) unregisterWSConn(client *wsClient) {
	h.mu.Lock()
	delete(h.activeWS, client)
	h.mu.Unlock()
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

func (h *Handler) scheduleShutdownCallback(hooks *postWriteHooks, force bool) {
	if h.onShutdown == nil {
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
	h.dispatchShutdownCallback(force)
}

func (h *Handler) firePostWriteHooks(hooks *postWriteHooks) {
	if hooks == nil || h.onShutdown == nil {
		return
	}
	if hooks.shutdownForce {
		h.dispatchShutdownCallback(true)
	} else if hooks.shutdownSoft {
		h.dispatchShutdownCallback(false)
	}
	hooks.shutdownSoft = false
	hooks.shutdownForce = false
}

func (h *Handler) claimShutdownDispatch(force bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if force {
		if h.shutdownForceFired {
			return false
		}
		h.shutdownForceFired = true
		h.shutdownSoftFired = true
		return true
	}
	if h.shutdownSoftFired || h.shutdownForceFired {
		return false
	}
	h.shutdownSoftFired = true
	return true
}

func (h *Handler) dispatchShutdownCallback(force bool) {
	cb := h.onShutdown
	if cb == nil || h.shutdownCBNursery == nil {
		return
	}
	if !h.claimShutdownDispatch(force) {
		return
	}
	h.shutdownCBActive.Add(1)
	if err := h.shutdownCBNursery.Go(func(context.Context) error {
		defer h.shutdownCBActive.Add(-1)
		cb(force)
		return nil
	}); err != nil {
		h.shutdownCBActive.Add(-1)
		if !errors.Is(err, conc.ErrNurseryClosed) {
			h.logger.Debug("aria2rpc shutdown callback skipped", slog.String("error", redact.Error(err)))
		}
	}
}
