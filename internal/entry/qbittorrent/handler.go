package qbittorrent

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/routeprefix"
)

type (
	Config struct {
		Engine            *engine.Engine
		GlobalConfig      compat.GlobalConfigBridge
		Credentials       compat.Credentials
		PathPrefix        string
		CORSAllowOrigin   string
		BuildVersion      string
		TorrentFetcher    compat.TorrentURLFetcher
		DiskSpaceFunc     compat.DiskSpaceFunc
		BTRuntimeInfoFunc compat.BTRuntimeInfoFunc
		Clock             func() time.Time
		Logger            *slog.Logger
		MaxBodyBytes      int64
	}
	RuntimeUpdate struct {
		Credentials     compat.Credentials
		PathPrefix      string
		CORSAllowOrigin string
	}
	qbBackend interface {
		compat.TaskLookup
		AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error)
		AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error)
		RenameTask(ctx context.Context, id task.TaskID, name string) (*task.Task, error)
		Pause(ctx context.Context, id task.TaskID, opts engine.PauseOptions) error
		Resume(ctx context.Context, id task.TaskID) error
		Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error)
		Recheck(ctx context.Context, id task.TaskID) error
		Reannounce(ctx context.Context, id task.TaskID) error
		PatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error
		SetFilePriorities(ctx context.Context, id task.TaskID, priorities map[int]int) error
		MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error)
		MoveLocation(ctx context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error)
		RenamePath(ctx context.Context, id task.TaskID, req engine.RenamePathRequest) (*task.Task, error)
		GlobalOptions(ctx context.Context) (engine.GlobalRuntimeSnapshot, error)
		GlobalStat(ctx context.Context) (engine.GlobalStat, error)
		Trackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error)
		Peers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error)
		ListCategories(ctx context.Context) ([]engine.CategorySummary, error)
		GetCategory(ctx context.Context, name task.CategoryName) (engine.CategorySummary, error)
		CreateCategory(ctx context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error)
		PatchCategory(ctx context.Context, name task.CategoryName, patch option.CategoryOptionsPatch) (engine.CategorySummary, error)
		DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error)
		SetTaskCategory(ctx context.Context, id task.TaskID, category algebraic.Option[task.CategoryName]) (*task.Task, error)
		ListTags(ctx context.Context) ([]task.TagSummary, error)
		CreateTags(ctx context.Context, names []task.TagName) ([]task.TagSummary, error)
		DeleteTag(ctx context.Context, name task.TagName) (int64, error)
		SetTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error)
		AddTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error)
		RemoveTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error)
	}
	engineBackend struct{ eng *engine.Engine }
)

var (
	_ http.Handler = (*Handler)(nil)
	_ qbBackend    = engineBackend{}
)

func (b engineBackend) Search(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	return b.eng.Tasks().Search(ctx, filter)
}
func (b engineBackend) Get(ctx context.Context, id task.TaskID) (*task.Task, error) {
	return b.eng.Tasks().Get(ctx, id)
}
func (b engineBackend) FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error) {
	return b.eng.Tasks().FindByInfoHash(ctx, ih)
}
func (b engineBackend) AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error) {
	return b.eng.Tasks().AddURI(ctx, req)
}
func (b engineBackend) AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error) {
	return b.eng.Tasks().AddTorrent(ctx, req)
}
func (b engineBackend) RenameTask(ctx context.Context, id task.TaskID, name string) (*task.Task, error) {
	return b.eng.Tasks().Rename(ctx, id, name)
}
func (b engineBackend) Pause(ctx context.Context, id task.TaskID, opts engine.PauseOptions) error {
	return b.eng.Tasks().Pause(ctx, id, opts)
}
func (b engineBackend) Resume(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Resume(ctx, id)
}
func (b engineBackend) Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	return b.eng.Tasks().Remove(ctx, id, opts)
}
func (b engineBackend) Recheck(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Recheck(ctx, id)
}
func (b engineBackend) Reannounce(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Reannounce(ctx, id)
}
func (b engineBackend) PatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	return b.eng.Tasks().PatchOptions(ctx, id, patch)
}
func (b engineBackend) SetFilePriorities(ctx context.Context, id task.TaskID, priorities map[int]int) error {
	return b.eng.Tasks().SetFilePriorities(ctx, id, priorities)
}
func (b engineBackend) MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	return b.eng.Queue().MovePosition(ctx, id, pos, origin)
}
func (b engineBackend) MoveLocation(ctx context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error) {
	return b.eng.Tasks().MoveLocation(ctx, id, req)
}
func (b engineBackend) RenamePath(ctx context.Context, id task.TaskID, req engine.RenamePathRequest) (*task.Task, error) {
	return b.eng.Tasks().RenamePath(ctx, id, req)
}
func (b engineBackend) GlobalOptions(ctx context.Context) (engine.GlobalRuntimeSnapshot, error) {
	return b.eng.RuntimeConfig().GlobalOptions(ctx)
}
func (b engineBackend) GlobalStat(ctx context.Context) (engine.GlobalStat, error) {
	return b.eng.Stats().GlobalStat(ctx)
}
func (b engineBackend) Trackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	return b.eng.Tasks().Trackers(ctx, id)
}
func (b engineBackend) Peers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	return b.eng.Tasks().Peers(ctx, id)
}
func (b engineBackend) ListCategories(ctx context.Context) ([]engine.CategorySummary, error) {
	return b.eng.Categories().List(ctx)
}
func (b engineBackend) GetCategory(ctx context.Context, name task.CategoryName) (engine.CategorySummary, error) {
	return b.eng.Categories().Get(ctx, name)
}
func (b engineBackend) CreateCategory(ctx context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error) {
	return b.eng.Categories().Create(ctx, req)
}
func (b engineBackend) PatchCategory(ctx context.Context, name task.CategoryName, patch option.CategoryOptionsPatch) (engine.CategorySummary, error) {
	return b.eng.Categories().Patch(ctx, name, patch)
}
func (b engineBackend) DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error) {
	return b.eng.Categories().Delete(ctx, name)
}
func (b engineBackend) SetTaskCategory(ctx context.Context, id task.TaskID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	return b.eng.Tasks().SetCategory(ctx, id, category)
}
func (b engineBackend) ListTags(ctx context.Context) ([]task.TagSummary, error) {
	return b.eng.Tags().List(ctx)
}
func (b engineBackend) CreateTags(ctx context.Context, names []task.TagName) ([]task.TagSummary, error) {
	return b.eng.Tags().Create(ctx, names)
}
func (b engineBackend) DeleteTag(ctx context.Context, name task.TagName) (int64, error) {
	return b.eng.Tags().Delete(ctx, name)
}
func (b engineBackend) SetTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().SetTags(ctx, id, tags)
}
func (b engineBackend) AddTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().AddTags(ctx, id, tags)
}
func (b engineBackend) RemoveTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().RemoveTags(ctx, id, tags)
}

// Handler lock order: mu -> credMu (sessions and bans are leaf locks).
//
//kakera:opaque
//kakera:failclosed
type Handler struct {
	backend           qbBackend
	globalConfig      compat.GlobalConfigBridge
	torrentFetcher    compat.TorrentURLFetcher
	diskSpaceFunc     compat.DiskSpaceFunc
	btRuntimeInfoFunc compat.BTRuntimeInfoFunc
	buildVersion      string
	clock             func() time.Time
	logger            *slog.Logger
	maxBodyBytes      int64
	sessions          *sessionStore
	bans              *compat.IPBanTracker
	mux               *http.ServeMux
	syncRID           atomic.Int64
	initialized       bool

	mu         sync.RWMutex
	closed     bool
	corsOrigin string
	cookiePath string

	credMu       sync.RWMutex
	creds        compat.Credentials
	authRequired bool
}

func NewHandler(cfg Config) (*Handler, error) {
	if cfg.Engine == nil || !cfg.Engine.IsValid() {
		return nil, fmt.Errorf("%w: valid Engine is required", ErrInvalidConfig)
	}
	return newHandlerWithBackend(cfg, engineBackend{eng: cfg.Engine})
}

func newHandlerWithBackend(cfg Config, backend qbBackend) (*Handler, error) {
	if backend == nil || cfg.MaxBodyBytes < 0 {
		return nil, fmt.Errorf("%w: valid backend and non-negative MaxBodyBytes are required", ErrInvalidConfig)
	}
	corsOrigin, cookiePath, err := validateRuntimeParams(cfg.CORSAllowOrigin, cfg.PathPrefix)
	if err != nil {
		return nil, err
	}
	buildVer := strings.TrimSpace(cfg.BuildVersion)
	if buildVer == "" {
		buildVer = DefaultBuildVersion
	}
	maxBody, clock, logger := cfg.MaxBodyBytes, cfg.Clock, cfg.Logger
	if maxBody == 0 {
		maxBody = DefaultMaxBodyBytes
	}
	if clock == nil {
		clock = time.Now
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	h := &Handler{
		backend: backend, globalConfig: cfg.GlobalConfig, torrentFetcher: cfg.TorrentFetcher, diskSpaceFunc: cfg.DiskSpaceFunc, btRuntimeInfoFunc: cfg.BTRuntimeInfoFunc,
		buildVersion: buildVer, clock: clock, logger: logger, maxBodyBytes: maxBody,
		sessions:   newSessionStore(defaultSessionTTL, defaultMaxSessions, clock),
		bans:       compat.NewIPBanTracker(0, 0, 0, clock),
		corsOrigin: corsOrigin, cookiePath: cookiePath,
		creds: cfg.Credentials, authRequired: cfg.Credentials.AuthRequired(), initialized: true,
	}
	h.mux = h.buildMux()
	return h, nil
}

func validateRuntimeParams(corsRaw, prefixRaw string) (string, string, error) {
	corsOrigin, err := compat.ValidateCORSAllowOrigin(corsRaw)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	cookiePath, err := routeprefix.CompatCookiePath(prefixRaw, routeprefix.QBittorrentIntrinsicRoute)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return corsOrigin, cookiePath, nil
}

func (h *Handler) IsValid() bool {
	if h == nil || !h.initialized || h.backend == nil {
		return false
	}
	h.mu.RLock()
	closed := h.closed
	h.mu.RUnlock()
	return !closed
}

func (h *Handler) UpdateRuntime(upd RuntimeUpdate) error {
	if h == nil || !h.initialized {
		return ErrHandlerInvalid
	}
	corsOrigin, cookiePath, err := validateRuntimeParams(upd.CORSAllowOrigin, upd.PathPrefix)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHandlerClosed
	}
	h.credMu.Lock()
	credChanged := !h.creds.Equal(upd.Credentials)
	h.creds, h.authRequired = upd.Credentials, upd.Credentials.AuthRequired()
	h.credMu.Unlock()
	h.corsOrigin, h.cookiePath = corsOrigin, cookiePath
	if credChanged {
		h.sessions.ClearAll()
		h.bans.Clear()
	}
	return nil
}

func (h *Handler) Shutdown(_ context.Context) error {
	if h == nil || !h.initialized {
		return nil
	}
	h.mu.Lock()
	h.closed = true
	h.credMu.Lock()
	h.creds, h.authRequired = compat.Credentials{}, true
	h.credMu.Unlock()
	h.sessions.ClearAll()
	h.bans.Clear()
	h.mu.Unlock()
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.IsValid() {
		writeText(w, http.StatusServiceUnavailable, ErrHandlerInvalid.Error())
		return
	}
	h.mu.RLock()
	origin := h.corsOrigin
	h.mu.RUnlock()
	if r.Method == http.MethodOptions {
		compat.SetCORSHeaders(w, origin, "GET, POST, OPTIONS", "Content-Type", "")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	compat.SetCORSHeaders(w, origin, "", "", "")
	if r.URL.Path != "/api/v2/auth/login" && r.URL.Path != "/api/v2/auth/logout" {
		if _, err := h.resolveCallerAuth(r); err != nil {
			writeText(w, http.StatusForbidden, "Forbidden")
			return
		}
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/auth/login", h.handleLogin)
	mux.HandleFunc("POST /api/v2/auth/logout", h.handleLogout)
	mux.HandleFunc("GET /api/v2/app/version", h.handleAppVersion)
	mux.HandleFunc("GET /api/v2/app/webapiVersion", h.handleWebAPIVersion)
	mux.HandleFunc("GET /api/v2/app/buildInfo", h.handleBuildInfo)
	mux.HandleFunc("GET /api/v2/app/defaultSavePath", h.handleDefaultSavePath)
	mux.HandleFunc("GET /api/v2/app/preferences", h.handleGetPreferences)
	mux.HandleFunc("POST /api/v2/app/setPreferences", h.handleSetPreferences)
	mux.HandleFunc("GET /api/v2/transfer/info", h.handleTransferInfo)
	mux.HandleFunc("GET /api/v2/transfer/speedLimitsMode", h.handleSpeedLimitsMode)
	mux.HandleFunc("POST /api/v2/transfer/toggleSpeedLimitsMode", h.handleToggleSpeedLimitsMode)
	mux.HandleFunc("GET /api/v2/transfer/downloadLimit", h.handleDownloadLimit)
	mux.HandleFunc("POST /api/v2/transfer/setDownloadLimit", h.handleSetDownloadLimit)
	mux.HandleFunc("GET /api/v2/transfer/uploadLimit", h.handleUploadLimit)
	mux.HandleFunc("POST /api/v2/transfer/setUploadLimit", h.handleSetUploadLimit)
	mux.HandleFunc("GET /api/v2/torrents/info", h.handleTorrentsInfo)
	mux.HandleFunc("GET /api/v2/torrents/properties", h.handleTorrentProperties)
	mux.HandleFunc("GET /api/v2/torrents/trackers", h.handleTorrentTrackers)
	mux.HandleFunc("GET /api/v2/torrents/files", h.handleTorrentFiles)
	mux.HandleFunc("GET /api/v2/torrents/pieceStates", h.handleTorrentPieceStates)
	mux.HandleFunc("POST /api/v2/torrents/add", h.handleTorrentsAdd)
	mux.HandleFunc("POST /api/v2/torrents/pause", h.batchActionHandler(true, func(ctx context.Context, t *task.Task) error {
		return h.backend.Pause(ctx, t.ID, engine.PauseOptions{})
	}))
	mux.HandleFunc("POST /api/v2/torrents/stop", h.batchActionHandler(true, func(ctx context.Context, t *task.Task) error {
		return h.backend.Pause(ctx, t.ID, engine.PauseOptions{})
	}))
	mux.HandleFunc("POST /api/v2/torrents/resume", h.batchActionHandler(true, func(ctx context.Context, t *task.Task) error { return h.backend.Resume(ctx, t.ID) }))
	mux.HandleFunc("POST /api/v2/torrents/start", h.batchActionHandler(true, func(ctx context.Context, t *task.Task) error { return h.backend.Resume(ctx, t.ID) }))
	mux.HandleFunc("POST /api/v2/torrents/delete", h.handleTorrentsDelete)
	mux.HandleFunc("POST /api/v2/torrents/recheck", h.batchActionHandler(false, func(ctx context.Context, t *task.Task) error { return h.backend.Recheck(ctx, t.ID) }))
	mux.HandleFunc("POST /api/v2/torrents/reannounce", h.batchActionHandler(true, func(ctx context.Context, t *task.Task) error { return h.backend.Reannounce(ctx, t.ID) }))
	mux.HandleFunc("POST /api/v2/torrents/filePrio", h.handleTorrentFilePrio)
	mux.HandleFunc("POST /api/v2/torrents/setDownloadLimit", h.speedLimitHandler(false))
	mux.HandleFunc("POST /api/v2/torrents/setUploadLimit", h.speedLimitHandler(true))
	mux.HandleFunc("POST /api/v2/torrents/setShareLimits", h.handleTorrentSetShareLimits)
	mux.HandleFunc("POST /api/v2/torrents/toggleSequentialDownload", h.handleToggleSequentialDownload)
	mux.HandleFunc("POST /api/v2/torrents/setForceStart", h.handleSetForceStart)
	mux.HandleFunc("POST /api/v2/torrents/setAutoManagement", h.handleSetAutoManagement)
	mux.HandleFunc("POST /api/v2/torrents/topPrio", h.queuePriorityHandler(0, engine.QueueStart, true))
	mux.HandleFunc("POST /api/v2/torrents/bottomPrio", h.queuePriorityHandler(0, engine.QueueEnd, false))
	mux.HandleFunc("POST /api/v2/torrents/increasePrio", h.queuePriorityHandler(-1, engine.QueueCurrent, false))
	mux.HandleFunc("POST /api/v2/torrents/decreasePrio", h.queuePriorityHandler(1, engine.QueueCurrent, true))
	mux.HandleFunc("POST /api/v2/torrents/setLocation", h.handleSetLocation)
	mux.HandleFunc("POST /api/v2/torrents/rename", h.handleRenameTorrent)
	mux.HandleFunc("POST /api/v2/torrents/renameFile", h.handleRenamePath)
	mux.HandleFunc("POST /api/v2/torrents/renameFolder", h.handleRenamePath)
	mux.HandleFunc("GET /api/v2/torrents/categories", h.handleListCategories)
	mux.HandleFunc("POST /api/v2/torrents/createCategory", h.handleCreateCategory)
	mux.HandleFunc("POST /api/v2/torrents/editCategory", h.handleEditCategory)
	mux.HandleFunc("POST /api/v2/torrents/removeCategories", h.handleRemoveCategories)
	mux.HandleFunc("POST /api/v2/torrents/setCategory", h.handleSetCategory)
	mux.HandleFunc("GET /api/v2/torrents/tags", h.handleListTags)
	mux.HandleFunc("POST /api/v2/torrents/createTags", h.handleCreateTags)
	mux.HandleFunc("POST /api/v2/torrents/deleteTags", h.handleDeleteTags)
	mux.HandleFunc("POST /api/v2/torrents/addTags", h.handleAddTags)
	mux.HandleFunc("POST /api/v2/torrents/removeTags", h.handleRemoveTags)
	mux.HandleFunc("GET /api/v2/sync/maindata", h.handleSyncMaindata)
	mux.HandleFunc("GET /api/v2/sync/torrentPeers", h.handleSyncTorrentPeers)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeText(w, http.StatusNotFound, "Not Found") })
	return mux
}

func (h *Handler) resolveCallerAuth(r *http.Request) (bool, error) {
	h.credMu.RLock()
	authReq, creds := h.authRequired, h.creds
	h.credMu.RUnlock()
	if !authReq {
		return false, nil
	}
	if !creds.AuthRequired() {
		return false, ErrForbidden
	}
	c, err := r.Cookie("SID")
	if err != nil || !h.sessions.Validate(c.Value) {
		return false, ErrForbidden
	}
	return true, nil
}

func (h *Handler) parseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		return fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return nil
}

func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := jsonv2.Marshal(payload)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "marshal response failed")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeEngineError(w http.ResponseWriter, err error) {
	if status, msg := MapEngineError(err); status != 0 {
		writeText(w, status, msg)
		return
	}
	writeText(w, http.StatusInternalServerError, "internal error")
}
