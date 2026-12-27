package api

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
)

const (
	DefaultBuildVersion    = "v0.1.0"
	DefaultMaxBodyBytes    = int64(4 << 20)
	DefaultSSEKeepalive    = 15 * time.Second
	DefaultSSEWriteTimeout = 5 * time.Second
)

type Config struct {
	Engine                 *engine.Engine
	Secret                 secret.Box
	ProxyRuleStore         ProxyRuleStore
	RuntimeConfigStore     RuntimeConfigStore
	BTAntiLeechStore       BTAntiLeechStore
	AutomationStore        AutomationStore
	HTTPCookieStore        HTTPCookieStore
	DiskMetricsFunc        func() DiskMetricsSnapshot
	BTAntiLeechMetricsFunc func() BTAntiLeechMetricsSnapshot
	MaintenanceMetricsFunc func() MaintenanceMetricsSnapshot
	AutomationMetricsFunc  func() AutomationMetricsSnapshot
	EnableMetrics          bool
	MetricsRequireAuth     bool
	EnablePprof            bool
	CORSAllowOrigin        string
	BuildVersion           string
	Logger                 *slog.Logger
	MaxBodyBytes           int64
	SSEKeepaliveInterval   algebraic.Duration
	SSEWriteTimeout        algebraic.Duration
}

func DefaultConfig(eng *engine.Engine) Config {
	return Config{
		Engine:        eng,
		EnableMetrics: true,
		EnablePprof:   false,
		BuildVersion:  DefaultBuildVersion,
	}
}

// Handler lock order: sseMu -> secretMu -> cfgMu. Call Shutdown(ctx) on teardown to drain SSE streams and clear Secret.
//
//kakera:opaque
//kakera:failclosed
type Handler struct {
	backend                apiBackend
	proxyRuleStore         ProxyRuleStore
	runtimeConfigStore     RuntimeConfigStore
	btAntiLeechStore       BTAntiLeechStore
	automationStore        AutomationStore
	httpCookieStore        HTTPCookieStore
	diskMetricsFunc        func() DiskMetricsSnapshot
	btAntiLeechMetricsFunc func() BTAntiLeechMetricsSnapshot
	maintenanceMetricsFunc func() MaintenanceMetricsSnapshot
	automationMetricsFunc  func() AutomationMetricsSnapshot
	metricsRequireAuth     bool
	enableMetrics          atomic.Bool
	enablePprof            atomic.Bool
	buildVersion           string
	logger                 *slog.Logger
	maxBodyBytes           int64
	sseKeepalive           time.Duration
	sseWriteTimeout        time.Duration
	initialized            bool

	cfgMu           sync.RWMutex
	corsAllowOrigin string

	secretMu  sync.RWMutex
	secret    secret.Box
	hasSecret bool

	mux *http.ServeMux

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc

	sseMu        sync.Mutex
	closed       bool
	activeSSE    int
	sseDrainedCh chan struct{}

	shutdownStarted atomic.Bool
	shutdownDone    chan struct{}
}

var _ http.Handler = (*Handler)(nil)

type RuntimeUpdate struct {
	CORSAllowOrigin string
	EnableMetrics   bool
	EnablePprof     bool
	Secret          secret.Box
}

func NewHandler(cfg Config) (*Handler, error) {
	if cfg.Engine == nil || !cfg.Engine.IsValid() {
		return nil, fmt.Errorf("%w: valid Engine is required", ErrInvalidConfig)
	}
	return newHandlerWithBackend(cfg, engineBackend{eng: cfg.Engine})
}

func newHandlerWithBackend(cfg Config, backend apiBackend) (*Handler, error) {
	if backend == nil {
		return nil, fmt.Errorf("%w: backend is required", ErrInvalidConfig)
	}
	if cfg.MetricsRequireAuth && !cfg.Secret.IsValid() {
		return nil, fmt.Errorf("%w: MetricsRequireAuth requires a valid Secret", ErrInvalidConfig)
	}
	if cfg.MaxBodyBytes < 0 {
		return nil, fmt.Errorf("%w: MaxBodyBytes must be >= 0", ErrInvalidConfig)
	}
	if cfg.SSEKeepaliveInterval.IsNegative() {
		return nil, fmt.Errorf("%w: SSEKeepaliveInterval must be >= 0", ErrInvalidConfig)
	}
	if cfg.SSEWriteTimeout.IsNegative() {
		return nil, fmt.Errorf("%w: SSEWriteTimeout must be >= 0", ErrInvalidConfig)
	}
	corsOrigin, err := sanitizeCORSOrigin(cfg.CORSAllowOrigin)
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
	keepalive := cfg.SSEKeepaliveInterval.Std()
	if keepalive == 0 {
		keepalive = DefaultSSEKeepalive
	}
	writeTimeout := cfg.SSEWriteTimeout.Std()
	if writeTimeout == 0 {
		writeTimeout = DefaultSSEWriteTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	shutCtx, shutCancel := context.WithCancel(context.Background())

	h := &Handler{
		backend:                backend,
		proxyRuleStore:         cfg.ProxyRuleStore,
		runtimeConfigStore:     cfg.RuntimeConfigStore,
		btAntiLeechStore:       cfg.BTAntiLeechStore,
		automationStore:        cfg.AutomationStore,
		httpCookieStore:        cfg.HTTPCookieStore,
		diskMetricsFunc:        cfg.DiskMetricsFunc,
		btAntiLeechMetricsFunc: cfg.BTAntiLeechMetricsFunc,
		maintenanceMetricsFunc: cfg.MaintenanceMetricsFunc,
		automationMetricsFunc:  cfg.AutomationMetricsFunc,
		metricsRequireAuth:     cfg.MetricsRequireAuth,
		corsAllowOrigin:        corsOrigin,
		buildVersion:           buildVer,
		logger:                 logger,
		maxBodyBytes:           maxBody,
		sseKeepalive:           keepalive,
		sseWriteTimeout:        writeTimeout,
		hasSecret:              cfg.Secret.IsValid(),
		secret:                 cfg.Secret,
		shutdownCtx:            shutCtx,
		shutdownCancel:         shutCancel,
		shutdownDone:           make(chan struct{}),
		initialized:            true,
	}
	h.enableMetrics.Store(cfg.EnableMetrics)
	h.enablePprof.Store(cfg.EnablePprof)
	h.mux = h.buildMux()
	return h, nil
}

func (h *Handler) IsValid() bool {
	if h == nil || !h.initialized {
		return false
	}
	h.sseMu.Lock()
	closed := h.closed
	h.sseMu.Unlock()
	return !closed
}

func (h *Handler) UpdateRuntime(upd RuntimeUpdate) error {
	if h == nil || !h.initialized {
		return ErrHandlerInvalid
	}
	corsOrigin, err := sanitizeCORSOrigin(upd.CORSAllowOrigin)
	if err != nil {
		return err
	}
	if h.metricsRequireAuth && !upd.Secret.IsValid() {
		return fmt.Errorf("%w: MetricsRequireAuth requires a valid Secret", ErrInvalidConfig)
	}

	h.sseMu.Lock()
	defer h.sseMu.Unlock()
	if h.closed {
		return ErrHandlerClosed
	}
	h.secretMu.Lock()
	defer h.secretMu.Unlock()
	h.cfgMu.Lock()
	defer h.cfgMu.Unlock()

	h.secret = upd.Secret
	h.hasSecret = upd.Secret.IsValid()
	h.corsAllowOrigin = corsOrigin
	h.enableMetrics.Store(upd.EnableMetrics)
	h.enablePprof.Store(upd.EnablePprof)
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.IsValid() {
		writeJSON(w, http.StatusServiceUnavailable, APIError{
			Code:    CodeServiceUnavailable,
			Message: ErrHandlerInvalid.Error(),
		})
		return
	}
	origin := h.corsOrigin()
	setCORSHeaders(w, origin)
	if r.Method == http.MethodOptions {
		handleCORSPreflight(w, origin)
		return
	}
	if !isPublicEndpoint(r) {
		if err := h.authenticateRequest(r); err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kakera"`)
			writeJSON(w, http.StatusUnauthorized, APIError{
				Code:    CodeUnauthorized,
				Message: CodeUnauthorized,
			})
			return
		}
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) Shutdown(ctx context.Context) error {
	if h == nil || !h.initialized {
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
	h.sseMu.Lock()
	h.closed = true
	var waitCh chan struct{}
	if h.activeSSE > 0 {
		if h.sseDrainedCh == nil {
			h.sseDrainedCh = make(chan struct{})
		}
		waitCh = h.sseDrainedCh
	}
	h.sseMu.Unlock()

	h.shutdownCancel()

	var waitErr error
	if waitCh != nil {
		select {
		case <-waitCh:
		case <-ctx.Done():
			waitErr = ctx.Err()
		}
	}

	h.secretMu.Lock()
	h.secret = secret.None()
	h.secretMu.Unlock()

	return waitErr
}

func (h *Handler) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/health", h.handleHealth)
	mux.HandleFunc("GET /api/v2/version", h.handleVersion)
	mux.HandleFunc("GET /api/v2/stats", h.handleStats)
	mux.HandleFunc("GET /api/v2/tasks", h.handleListTasks)
	mux.HandleFunc("POST /api/v2/tasks", h.handleAddTask)
	mux.HandleFunc("POST /api/v2/tasks/torrent", h.handleAddTorrent)
	mux.HandleFunc("POST /api/v2/tasks/metalink", h.handleAddMetalink)
	mux.HandleFunc("GET /api/v2/tasks/{gid}", h.handleGetTask)
	mux.HandleFunc("GET /api/v2/tasks/{gid}/peers", h.handleGetTaskPeers)
	mux.HandleFunc("GET /api/v2/tasks/{gid}/options", h.handleGetTaskOptions)
	mux.HandleFunc("PATCH /api/v2/tasks/{gid}/options", h.handlePatchTaskOptions)
	mux.HandleFunc("PATCH /api/v2/tasks/{gid}/files", h.handlePatchTaskFiles)
	mux.HandleFunc("POST /api/v2/tasks/{gid}/hotswap", h.handleHotSwapTask)
	mux.HandleFunc("POST /api/v2/tasks/{gid}/pause", h.handlePauseTask)
	mux.HandleFunc("POST /api/v2/tasks/{gid}/resume", h.handleResumeTask)
	mux.HandleFunc("POST /api/v2/tasks/{gid}/recheck", h.handleRecheckTask)
	mux.HandleFunc("POST /api/v2/tasks/{gid}/finish", h.handleFinishTask)
	mux.HandleFunc("DELETE /api/v2/tasks/{gid}", h.handleDeleteTask)
	mux.HandleFunc("PUT /api/v2/tasks/{gid}/category", h.handleSetTaskCategory)
	mux.HandleFunc("PUT /api/v2/tasks/{gid}/tags", h.handleSetTaskTags)
	mux.HandleFunc("POST /api/v2/tasks/{gid}/tags", h.handleAddTaskTags)
	mux.HandleFunc("DELETE /api/v2/tasks/{gid}/tags", h.handleRemoveTaskTags)
	mux.HandleFunc("DELETE /api/v2/tasks/{gid}/tags/{name...}", h.handleRemoveTaskTag)
	mux.HandleFunc("GET /api/v2/categories", h.handleListCategories)
	mux.HandleFunc("POST /api/v2/categories", h.handleCreateCategory)
	mux.HandleFunc("GET /api/v2/categories/{name...}", h.handleGetCategory)
	mux.HandleFunc("PUT /api/v2/categories/{name...}", h.handleUpdateCategory)
	mux.HandleFunc("PATCH /api/v2/categories/{name...}", h.handlePatchCategory)
	mux.HandleFunc("DELETE /api/v2/categories/{name...}", h.handleDeleteCategory)
	mux.HandleFunc("GET /api/v2/tags", h.handleListTags)
	mux.HandleFunc("POST /api/v2/tags", h.handleCreateTags)
	mux.HandleFunc("DELETE /api/v2/tags/{name...}", h.handleDeleteTag)
	mux.HandleFunc("GET /api/v2/options", h.handleGetGlobalOptions)
	mux.HandleFunc("PATCH /api/v2/options", h.handlePatchGlobalOptions)
	mux.HandleFunc("GET /api/v2/config", h.handleGetConfig)
	mux.HandleFunc("PATCH /api/v2/config", h.handlePatchConfig)
	mux.HandleFunc("POST /api/v2/config/reset", h.handleResetConfig)
	mux.HandleFunc("POST /api/v2/config/reload", h.handleReloadConfig)
	mux.HandleFunc("GET /api/v2/proxy/rules", h.handleGetProxyRules)
	mux.HandleFunc("PUT /api/v2/proxy/rules", h.handlePutProxyRules)
	mux.HandleFunc("GET /api/v2/http/cookies", h.handleGetHTTPCookies)
	mux.HandleFunc("POST /api/v2/http/cookies/import", h.handleImportHTTPCookies)
	mux.HandleFunc("DELETE /api/v2/http/cookies", h.handleDeleteHTTPCookies)
	mux.HandleFunc("GET /api/v2/bt/bans", h.handleGetBTBans)
	mux.HandleFunc("POST /api/v2/bt/bans", h.handlePostBTBan)
	mux.HandleFunc("DELETE /api/v2/bt/bans", h.handleDeleteBTBans)
	mux.HandleFunc("POST /api/v2/bt/rules/refresh", h.handlePostBTRulesRefresh)
	mux.HandleFunc("GET /api/v2/watch/status", h.handleGetWatchStatus)
	mux.HandleFunc("POST /api/v2/watch/scan", h.handlePostWatchScan)
	mux.HandleFunc("GET /api/v2/watch/history", h.handleListWatchHistory)
	mux.HandleFunc("GET /api/v2/rss/feeds", h.handleListRSSFeeds)
	mux.HandleFunc("POST /api/v2/rss/feeds", h.handleCreateRSSFeed)
	mux.HandleFunc("GET /api/v2/rss/feeds/{id}", h.handleGetRSSFeed)
	mux.HandleFunc("PATCH /api/v2/rss/feeds/{id}", h.handlePatchRSSFeed)
	mux.HandleFunc("DELETE /api/v2/rss/feeds/{id}", h.handleDeleteRSSFeed)
	mux.HandleFunc("POST /api/v2/rss/feeds/{id}/refresh", h.handleRefreshRSSFeed)
	mux.HandleFunc("POST /api/v2/rss/refresh", h.handleRefreshAllRSSFeeds)
	mux.HandleFunc("GET /api/v2/rss/rules", h.handleListRSSRules)
	mux.HandleFunc("POST /api/v2/rss/rules", h.handleCreateRSSRule)
	mux.HandleFunc("GET /api/v2/rss/rules/{id}", h.handleGetRSSRule)
	mux.HandleFunc("PATCH /api/v2/rss/rules/{id}", h.handlePatchRSSRule)
	mux.HandleFunc("DELETE /api/v2/rss/rules/{id}", h.handleDeleteRSSRule)
	mux.HandleFunc("POST /api/v2/rss/rules/test", h.handleTestRSSRule)
	mux.HandleFunc("DELETE /api/v2/rss/rules/{id}/episodes", h.handleResetRSSRuleEpisodes)
	mux.HandleFunc("GET /api/v2/rss/items", h.handleListRSSItems)
	mux.HandleFunc("GET /api/v2/events", h.handleEvents)
	mux.HandleFunc("GET /metrics", h.guardRoute(&h.enableMetrics, h.handleMetrics))
	mux.HandleFunc("GET /debug/pprof/", h.guardRoute(&h.enablePprof, pprof.Index))
	mux.HandleFunc("GET /debug/pprof", h.guardRoute(&h.enablePprof, pprof.Index))
	mux.HandleFunc("GET /debug/pprof/cmdline", h.guardRoute(&h.enablePprof, pprof.Cmdline))
	mux.HandleFunc("GET /debug/pprof/profile", h.guardRoute(&h.enablePprof, pprof.Profile))
	mux.HandleFunc("GET /debug/pprof/symbol", h.guardRoute(&h.enablePprof, pprof.Symbol))
	mux.HandleFunc("POST /debug/pprof/symbol", h.guardRoute(&h.enablePprof, pprof.Symbol))
	mux.HandleFunc("GET /debug/pprof/trace", h.guardRoute(&h.enablePprof, pprof.Trace))
	mux.HandleFunc("/", h.handleNotFound)
	return mux
}

func (h *Handler) guardRoute(enabled *atomic.Bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !enabled.Load() {
			h.handleNotFound(w, r)
			return
		}
		next(w, r)
	}
}

func isPublicEndpoint(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == "/api/v2/health"
}

func (h *Handler) authenticateRequest(r *http.Request) error {
	h.secretMu.RLock()
	box := h.secret
	hasSecret := h.hasSecret
	h.secretMu.RUnlock()
	if !hasSecret {
		return nil
	}
	cand, ok := extractAuthCandidate(r)
	if !ok {
		return ErrUnauthorized
	}
	if !box.EqualString(cand) {
		return ErrUnauthorized
	}
	return nil
}

func extractAuthCandidate(r *http.Request) (string, bool) {
	if auth := r.Header.Get("Authorization"); auth != "" {
		if len(auth) <= len("Bearer ") || !strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
			return "", false
		}
		tok := auth[len("Bearer "):]
		if tok == "" {
			return "", false
		}
		return tok, true
	}
	if tok := r.Header.Get("X-Kakera-Token"); tok != "" {
		return tok, true
	}
	return "", false
}

func (h *Handler) verifySecretCandidate(candidate string) error {
	h.secretMu.RLock()
	box := h.secret
	h.secretMu.RUnlock()
	if !box.EqualString(candidate) {
		return ErrUnauthorized
	}
	return nil
}

func sanitizeCORSOrigin(raw string) (string, error) {
	origin := strings.TrimSpace(raw)
	if strings.ContainsAny(origin, "\r\n\x00") {
		return "", fmt.Errorf("%w: CORSAllowOrigin contains control characters", ErrInvalidConfig)
	}
	return origin, nil
}

func (h *Handler) corsOrigin() string {
	h.cfgMu.RLock()
	origin := h.corsAllowOrigin
	h.cfgMu.RUnlock()
	return origin
}

func setCORSHeaders(w http.ResponseWriter, origin string) {
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
}

func handleCORSPreflight(w http.ResponseWriter, origin string) {
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Kakera-Token")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleNotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, APIError{
		Code:    CodeNotFound,
		Message: "endpoint not found",
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := jsonv2.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"internal_error","message":"marshal response failed"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeEngineError(w http.ResponseWriter, err error) {
	status, code, msg := MapEngineError(err)
	if status == 0 {
		status = http.StatusInternalServerError
		code = CodeInternalError
		msg = "internal error"
	}
	writeJSON(w, status, APIError{Code: code, Message: msg})
}
