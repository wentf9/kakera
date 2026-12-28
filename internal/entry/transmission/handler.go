package transmission

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

const (
	SessionIDHeader     = "X-Transmission-Session-Id"
	DefaultBuildVersion = "4.0.6 (Kakera)"
	DefaultMaxBodyBytes = int64(48 << 20)
	RPCVersion          = 17
	RPCVersionMinimum   = 14
	sessionIDTokenBytes = 24
	rpcPath             = "/transmission/rpc"
	rpcPathSlash        = "/transmission/rpc/"
	corsMethods         = "GET, POST, OPTIONS"
	rpcPostAllowMethods = "POST, OPTIONS"
	corsAllowHeaders    = "Content-Type, Authorization, X-Transmission-Session-Id"
)

type (
	Config struct {
		Engine            *engine.Engine
		GlobalConfig      compat.GlobalConfigBridge
		Credentials       compat.Credentials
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
		CORSAllowOrigin string
	}
	trBackend interface {
		IsValid() bool
		compat.TaskLookup
		GlobalOptions(ctx context.Context) (engine.GlobalRuntimeSnapshot, error)
		GlobalStat(ctx context.Context) (engine.GlobalStat, error)
		EffectiveOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error)
		Trackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error)
		Peers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error)
		AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error)
		AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error)
		SetFilePriorities(ctx context.Context, id task.TaskID, priorities map[int]int) error
		Pause(ctx context.Context, id task.TaskID, opts engine.PauseOptions) error
		Resume(ctx context.Context, id task.TaskID) error
		Recheck(ctx context.Context, id task.TaskID) error
		Reannounce(ctx context.Context, id task.TaskID) error
		Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error)
		MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error)
		PatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error
		SetTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error)
		MoveLocation(ctx context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error)
		RenamePath(ctx context.Context, id task.TaskID, req engine.RenamePathRequest) (*task.Task, error)
	}
	engineBackend struct{ eng *engine.Engine }
	emptyArgs     struct{}
	rpcRequest    struct {
		Method    string         `json:"method"`
		Arguments jsontext.Value `json:"arguments"`
		Tag       jsontext.Value `json:"tag"`
	}
	rpcResponse struct {
		Result    string         `json:"result"`
		Arguments any            `json:"arguments"`
		Tag       jsontext.Value `json:"tag,omitzero"`
	}
	authDecision struct {
		closed              bool
		origin              string
		authErr             error
		callerAuthenticated bool
		bannedIP            string
		sessionID           string
		sessionOK           bool
		wrongPath           bool
		preflight           bool
		wrongMeth           bool
		allowHdr            string
	}
)

func DefaultConfig(eng *engine.Engine) Config {
	return Config{Engine: eng, BuildVersion: DefaultBuildVersion, MaxBodyBytes: DefaultMaxBodyBytes}
}

func (b engineBackend) IsValid() bool { return b.eng != nil && b.eng.IsValid() }

func (b engineBackend) Search(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	return b.eng.Tasks().Search(ctx, filter)
}

func (b engineBackend) Get(ctx context.Context, id task.TaskID) (*task.Task, error) {
	return b.eng.Tasks().Get(ctx, id)
}

func (b engineBackend) FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error) {
	return b.eng.Tasks().FindByInfoHash(ctx, ih)
}

func (b engineBackend) GlobalOptions(ctx context.Context) (engine.GlobalRuntimeSnapshot, error) {
	return b.eng.RuntimeConfig().GlobalOptions(ctx)
}

func (b engineBackend) GlobalStat(ctx context.Context) (engine.GlobalStat, error) {
	return b.eng.Stats().GlobalStat(ctx)
}

func (b engineBackend) EffectiveOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	return b.eng.Tasks().EffectiveOptions(ctx, id)
}

func (b engineBackend) Trackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	return b.eng.Tasks().Trackers(ctx, id)
}

func (b engineBackend) Peers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	return b.eng.Tasks().Peers(ctx, id)
}

func (b engineBackend) AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error) {
	return b.eng.Tasks().AddTorrent(ctx, req)
}

func (b engineBackend) AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error) {
	return b.eng.Tasks().AddURI(ctx, req)
}

func (b engineBackend) SetFilePriorities(ctx context.Context, id task.TaskID, priorities map[int]int) error {
	return b.eng.Tasks().SetFilePriorities(ctx, id, priorities)
}

func (b engineBackend) Pause(ctx context.Context, id task.TaskID, opts engine.PauseOptions) error {
	return b.eng.Tasks().Pause(ctx, id, opts)
}

func (b engineBackend) Resume(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Resume(ctx, id)
}

func (b engineBackend) Recheck(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Recheck(ctx, id)
}

func (b engineBackend) Reannounce(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Reannounce(ctx, id)
}

func (b engineBackend) Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	return b.eng.Tasks().Remove(ctx, id, opts)
}

func (b engineBackend) MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	return b.eng.Queue().MovePosition(ctx, id, pos, origin)
}

func (b engineBackend) PatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	return b.eng.Tasks().PatchOptions(ctx, id, patch)
}

func (b engineBackend) SetTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().SetTags(ctx, id, tags)
}

func (b engineBackend) MoveLocation(ctx context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error) {
	return b.eng.Tasks().MoveLocation(ctx, id, req)
}

func (b engineBackend) RenamePath(ctx context.Context, id task.TaskID, req engine.RenamePathRequest) (*task.Task, error) {
	return b.eng.Tasks().RenamePath(ctx, id, req)
}

// Handler serves the Transmission RPC v17 compatibility endpoint. Lock order: mu -> bans.
//
//kakera:opaque
//kakera:failclosed
type Handler struct {
	backend        trBackend
	globalConfig   compat.GlobalConfigBridge
	torrentFetcher compat.TorrentURLFetcher
	diskSpace      compat.DiskSpaceFunc
	btInfo         compat.BTRuntimeInfoFunc
	clock          func() time.Time
	startedAt      time.Time
	logger         *slog.Logger
	buildVersion   string
	maxBodyBytes   int64
	bans           *compat.IPBanTracker
	ids            *IDMap
	initialized    bool

	mu              sync.RWMutex
	closed          bool
	creds           compat.Credentials
	authRequired    bool
	corsAllowOrigin string
	sessionID       string
}

var _ http.Handler = (*Handler)(nil)

func NewHandler(cfg Config) (*Handler, error) {
	if cfg.Engine == nil || !cfg.Engine.IsValid() {
		return nil, fmt.Errorf("%w: valid Engine is required", ErrInvalidConfig)
	}
	return newHandlerWithBackend(cfg, engineBackend{eng: cfg.Engine})
}

func newHandlerWithBackend(cfg Config, backend trBackend) (*Handler, error) {
	if backend == nil || !backend.IsValid() {
		return nil, fmt.Errorf("%w: valid backend is required", ErrInvalidConfig)
	}
	if cfg.MaxBodyBytes < 0 {
		return nil, fmt.Errorf("%w: MaxBodyBytes must be >= 0", ErrInvalidConfig)
	}
	if err := validateUsername(cfg.Credentials.Username); err != nil {
		return nil, err
	}
	corsOrigin, err := compat.ValidateCORSAllowOrigin(cfg.CORSAllowOrigin)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	sid, err := generateSessionID()
	if err != nil {
		return nil, fmt.Errorf("%w: generate session id: %w", ErrInvalidConfig, err)
	}
	clock, logger := cfg.Clock, cfg.Logger
	if clock == nil {
		clock = time.Now
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	buildVer := strings.TrimSpace(cfg.BuildVersion)
	if buildVer == "" {
		buildVer = DefaultBuildVersion
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody == 0 {
		maxBody = DefaultMaxBodyBytes
	}
	return &Handler{
		backend: backend, globalConfig: cfg.GlobalConfig, torrentFetcher: cfg.TorrentFetcher, diskSpace: cfg.DiskSpaceFunc, btInfo: cfg.BTRuntimeInfoFunc,
		clock: clock, startedAt: clock(), logger: logger, buildVersion: buildVer, maxBodyBytes: maxBody,
		bans: compat.NewIPBanTracker(0, 0, 0, clock), ids: NewIDMap(), initialized: true,
		creds: cfg.Credentials, authRequired: cfg.Credentials.AuthRequired(),
		corsAllowOrigin: corsOrigin, sessionID: sid,
	}, nil
}

func (h *Handler) IsValid() bool {
	if h == nil || !h.initialized || h.backend == nil || !h.backend.IsValid() {
		return false
	}
	h.mu.RLock()
	closed := h.closed
	h.mu.RUnlock()
	return !closed
}

func (h *Handler) BuildVersion() string {
	if h == nil || !h.initialized {
		return ""
	}
	return h.buildVersion
}

func (h *Handler) UpdateRuntime(upd RuntimeUpdate) error {
	if h == nil || !h.initialized {
		return ErrHandlerInvalid
	}
	if err := validateUsername(upd.Credentials.Username); err != nil {
		return err
	}
	corsOrigin, err := compat.ValidateCORSAllowOrigin(upd.CORSAllowOrigin)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHandlerClosed
	}
	if !h.creds.Equal(upd.Credentials) {
		sid, err := generateSessionID()
		if err != nil {
			return fmt.Errorf("rotate session id: %w", err)
		}
		h.sessionID = sid
		h.bans.Clear()
	}
	h.creds = upd.Credentials
	h.authRequired = upd.Credentials.AuthRequired()
	h.corsAllowOrigin = corsOrigin
	return nil
}

func (h *Handler) Shutdown(_ context.Context) error {
	if h == nil || !h.initialized {
		return nil
	}
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		h.creds = compat.Credentials{}
		h.authRequired = true
		h.sessionID = ""
		h.bans.Clear()
	}
	h.mu.Unlock()
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h == nil || !h.initialized || h.backend == nil || !h.backend.IsValid() {
		writeRPCJSON(w, http.StatusServiceUnavailable, rpcResponse{Result: ErrHandlerInvalid.Error(), Arguments: emptyArgs{}})
		return
	}
	dec := h.authorizeRequest(r)
	if dec.closed {
		writeRPCJSON(w, http.StatusServiceUnavailable, rpcResponse{Result: ErrHandlerClosed.Error(), Arguments: emptyArgs{}})
		return
	}
	compat.SetCORSHeaders(w, dec.origin, corsMethods, corsAllowHeaders, SessionIDHeader)
	switch {
	case dec.wrongPath:
		writeRPCJSON(w, http.StatusNotFound, rpcResponse{Result: "not found", Arguments: emptyArgs{}})
	case dec.preflight:
		w.WriteHeader(http.StatusNoContent)
	case dec.authErr != nil:
		if dec.bannedIP != "" {
			h.logger.Warn("transmission rpc client banned after repeated auth failures", "client_ip", dec.bannedIP)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="Transmission"`)
		writeRPCJSON(w, http.StatusUnauthorized, rpcResponse{Result: MapEngineError(dec.authErr), Arguments: emptyArgs{}})
	case dec.wrongMeth:
		w.Header().Set("Allow", dec.allowHdr)
		writeRPCJSON(w, http.StatusMethodNotAllowed, rpcResponse{Result: "method not allowed", Arguments: emptyArgs{}})
	case !dec.sessionOK:
		writeConflict(w, dec.sessionID)
	default:
		h.serveRPC(w, r, dec.callerAuthenticated)
	}
}

// authorizeRequest evaluates closed state, Basic Auth + IPBanTracker, and CSRF session ID under one RLock to prevent TOCTOU races with UpdateRuntime/Shutdown.
// GET is permitted through auth and the 409 X-Transmission-Session-Id handshake because *arr TransmissionProxy authenticates via GET /transmission/rpc.
func (h *Handler) authorizeRequest(r *http.Request) authDecision {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.closed {
		return authDecision{closed: true}
	}
	dec := authDecision{origin: h.corsAllowOrigin}
	if r.URL.Path != rpcPath && r.URL.Path != rpcPathSlash {
		dec.wrongPath = true
		return dec
	}
	if r.Method == http.MethodOptions {
		dec.preflight = true
		return dec
	}
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		dec.wrongMeth = true
		dec.allowHdr = corsMethods
		return dec
	}
	dec.bannedIP, dec.authErr = h.checkBasicAuthLocked(r)
	if dec.authErr != nil {
		return dec
	}
	dec.callerAuthenticated = h.authRequired && h.creds.AuthRequired()
	dec.sessionID = h.sessionID
	dec.sessionOK = dec.sessionID != "" &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get(SessionIDHeader)), []byte(dec.sessionID)) == 1
	if dec.sessionOK && r.Method != http.MethodPost {
		dec.wrongMeth = true
		dec.allowHdr = rpcPostAllowMethods
	}
	return dec
}

func (h *Handler) checkBasicAuthLocked(r *http.Request) (string, error) {
	if !h.authRequired {
		return "", nil
	}
	if !h.creds.AuthRequired() {
		return "", ErrUnauthorized
	}
	ip := compat.ClientIP(r.RemoteAddr)
	if h.bans.IsBanned(ip) {
		return "", ErrUnauthorized
	}
	if user, pass, ok := r.BasicAuth(); ok && h.creds.Verify(user, pass) {
		h.bans.RecordSuccess(ip)
		return "", nil
	}
	if r.Header.Get("Authorization") != "" && h.bans.RecordFailure(ip) {
		return ip, ErrUnauthorized
	}
	return "", ErrUnauthorized
}

func (h *Handler) serveRPC(w http.ResponseWriter, r *http.Request, callerAuthed bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBodyBytes))
	if err != nil {
		status, msg := http.StatusBadRequest, "failed to read request body"
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			status, msg = http.StatusRequestEntityTooLarge, "request body too large"
		}
		writeRPCJSON(w, status, rpcResponse{Result: msg, Arguments: emptyArgs{}})
		return
	}
	trimmed := bytes.TrimSpace(body)
	var req rpcRequest
	if len(trimmed) == 0 || trimmed[0] != '{' || jsonv2.Unmarshal(trimmed, &req) != nil {
		writeRPCJSON(w, http.StatusBadRequest, rpcResponse{Result: "invalid json request", Arguments: emptyArgs{}})
		return
	}
	tag, err := parseRPCTag(req.Tag)
	if err != nil {
		writeRPCJSON(w, http.StatusBadRequest, rpcResponse{Result: MapEngineError(err), Arguments: emptyArgs{}})
		return
	}
	if len(req.Arguments) > 0 && req.Arguments.Kind() != 'n' && req.Arguments.Kind() != '{' {
		writeRPCJSON(w, http.StatusOK, rpcResponse{Result: "bad request: arguments must be a JSON object", Arguments: emptyArgs{}, Tag: tag})
		return
	}
	res, err := h.dispatchMethod(r.Context(), req.Method, req.Arguments, callerAuthed)
	if err != nil {
		writeRPCJSON(w, http.StatusOK, rpcResponse{Result: MapEngineError(err), Arguments: emptyArgs{}, Tag: tag})
		return
	}
	if res == nil {
		res = emptyArgs{}
	}
	writeRPCJSON(w, http.StatusOK, rpcResponse{Result: "success", Arguments: res, Tag: tag})
}

func (h *Handler) dispatchMethod(ctx context.Context, method string, rawArgs jsontext.Value, callerAuthed bool) (any, error) {
	switch method {
	case "session-get":
		return h.handleSessionGet(ctx, rawArgs)
	case "session-set":
		return h.handleSessionSet(ctx, rawArgs, callerAuthed)
	case "session-stats":
		return h.handleSessionStats(ctx)
	case "free-space":
		return h.handleFreeSpace(ctx, rawArgs)
	case "torrent-get":
		return h.handleTorrentGet(ctx, rawArgs)
	case "torrent-add":
		return h.handleTorrentAdd(ctx, rawArgs)
	case "torrent-start", "torrent-start-now":
		return h.forEachResolvedTask(ctx, rawArgs, true, func(c context.Context, t *task.Task) error { return h.backend.Resume(c, t.ID) })
	case "torrent-stop":
		return h.forEachResolvedTask(ctx, rawArgs, true, func(c context.Context, t *task.Task) error { return h.backend.Pause(c, t.ID, engine.PauseOptions{}) })
	case "torrent-verify":
		return h.forEachResolvedTask(ctx, rawArgs, false, func(c context.Context, t *task.Task) error { return h.backend.Recheck(c, t.ID) })
	case "torrent-reannounce":
		return h.forEachResolvedTask(ctx, rawArgs, true, func(c context.Context, t *task.Task) error { return h.backend.Reannounce(c, t.ID) })
	case "torrent-remove":
		return h.handleTorrentRemove(ctx, rawArgs)
	case "queue-move-top":
		return h.handleQueueMove(ctx, rawArgs, 0, engine.QueueStart, true)
	case "queue-move-up":
		return h.handleQueueMove(ctx, rawArgs, -1, engine.QueueCurrent, false)
	case "queue-move-down":
		return h.handleQueueMove(ctx, rawArgs, 1, engine.QueueCurrent, true)
	case "queue-move-bottom":
		return h.handleQueueMove(ctx, rawArgs, 0, engine.QueueEnd, false)
	case "torrent-set":
		return h.handleTorrentSet(ctx, rawArgs)
	case "torrent-set-location":
		return h.handleTorrentSetLocation(ctx, rawArgs)
	case "torrent-rename-path":
		return h.handleTorrentRenamePath(ctx, rawArgs)
	default:
		return nil, errMethodNotRecognized
	}
}

func validateUsername(user string) error {
	if strings.ContainsAny(user, ":\r\n\x00") || strings.IndexFunc(user, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("%w: username contains invalid characters", ErrInvalidConfig)
	}
	return nil
}

func parseRPCTag(raw jsontext.Value) (jsontext.Value, error) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return nil, nil
	}
	var n int64
	if raw.Kind() != '0' || jsonv2.Unmarshal(raw, &n) != nil {
		return nil, fmt.Errorf("%w: tag must be an integer", ErrBadRequest)
	}
	return raw.Clone(), nil
}

func generateSessionID() (string, error) {
	var buf [sessionIDTokenBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func writeConflict(w http.ResponseWriter, sid string) {
	w.Header().Set(SessionIDHeader, sid)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	_, _ = io.WriteString(w, "<h1>409: Conflict</h1><p>Your request had an invalid session-id header.</p><p><code>X-Transmission-Session-Id: "+sid+"</code></p>")
}

func writeRPCJSON(w http.ResponseWriter, status int, resp rpcResponse) {
	raw, err := jsonv2.Marshal(resp)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"result":"internal error","arguments":{}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
