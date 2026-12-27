package dash

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

var (
	_ ports.ProtocolEngine                   = (*Engine)(nil)
	_ ports.OptionalProtocolEngine           = (*Engine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*Engine)(nil)
	_ ports.TaskArtifactCleaner              = (*Engine)(nil)
)

const (
	kiB = 1 << 10
	miB = 1 << 20
)

const (
	// DefaultPartSuffix 为默认未完成文件后缀。
	DefaultPartSuffix = ".part"
	// DefaultMaxSegmentBytes 为单个媒体分片的最大体积上限（256 MiB）。
	DefaultMaxSegmentBytes = int64(256 * miB)
	// DefaultMaxWorkersCap 为单会话最大并发分片下载协程数上限。
	DefaultMaxWorkersCap = 32
	// DefaultProgressInterval 为默认进度推送周期。
	DefaultProgressInterval = 200 * time.Millisecond

	defaultDirPerm        = 0o755
	defaultFilePerm       = 0o644
	defaultCloseTimeout   = 5 * time.Second
	defaultRateBurstBytes = 32 * kiB
)

// Config 定义静态 VOD MPEG-DASH 引擎的构造配置。
type Config struct {
	FS         ports.ScopedRootFS
	Fetcher    ports.RangeFetcher
	Clock      ports.Clock
	Logger     *slog.Logger
	PartSuffix string

	Enabled          bool
	StreamingPolicy  StreamingPolicy
	MaxManifestBytes int64
	MaxSegmentBytes  int64
	MaxSegments      int
	MaxWorkersCap    int
	ProgressInterval time.Duration
}

// DefaultConfig 返回启用状态的默认 DASH 引擎配置。
func DefaultConfig(fs ports.ScopedRootFS, fetcher ports.RangeFetcher, clock ports.Clock) Config {
	return Config{
		FS:               fs,
		Fetcher:          fetcher,
		Clock:            clock,
		PartSuffix:       DefaultPartSuffix,
		Enabled:          true,
		StreamingPolicy:  DefaultStreamingPolicy(),
		MaxManifestBytes: DefaultMaxManifestBytes,
		MaxSegmentBytes:  DefaultMaxSegmentBytes,
		MaxSegments:      DefaultMaxSegments,
		MaxWorkersCap:    DefaultMaxWorkersCap,
		ProgressInterval: DefaultProgressInterval,
	}
}

//kakera:opaque
//kakera:failclosed
type Engine struct {
	cfg                   Config
	flavor                pathalg.LocalPathFlavor
	logger                *slog.Logger
	dlLimitMu             sync.RWMutex
	globalDownloadLimiter ports.RateLimiter
	policyMu              sync.RWMutex
	policy                StreamingPolicy

	mu       sync.Mutex
	sessions map[*Session]struct{}

	valid   bool
	enabled atomic.Bool
	closed  atomic.Bool
}

// NewEngine 校验配置并创建静态 VOD MPEG-DASH 协议引擎。
func NewEngine(cfg Config) (*Engine, error) {
	norm, flavor, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	eng := &Engine{
		cfg:      norm,
		flavor:   flavor,
		logger:   newRedactedLogger(norm.Logger),
		policy:   norm.StreamingPolicy.Clone(),
		sessions: make(map[*Session]struct{}),
		valid:    true,
	}
	eng.enabled.Store(norm.Enabled)
	return eng, nil
}

// IsValid 返回引擎是否已初始化且未关闭。
func (e *Engine) IsValid() bool {
	return e != nil && e.valid && !e.closed.Load()
}

// IsEnabled 实现 ports.OptionalProtocolEngine，支持配置热重载即时开关 DASH 协议。
func (e *Engine) IsEnabled() bool {
	return e.IsValid() && e.enabled.Load()
}

// SetEnabled 原子切换 DASH 协议引擎的启用状态（不影响已运行的会话）。
func (e *Engine) SetEnabled(enabled bool) {
	if e == nil || !e.valid {
		return
	}
	e.enabled.Store(enabled)
}

// SetStreamingPolicy 线程安全地热更新流媒体多轨道与语言选择策略。
func (e *Engine) SetStreamingPolicy(policy StreamingPolicy) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	norm, err := normalizeStreamingPolicy(policy)
	if err != nil {
		return err
	}
	e.policyMu.Lock()
	e.policy = norm
	e.policyMu.Unlock()
	return nil
}

func (e *Engine) currentStreamingPolicy() StreamingPolicy {
	if e == nil {
		return DefaultStreamingPolicy()
	}
	e.policyMu.RLock()
	p := e.policy.Clone()
	e.policyMu.RUnlock()
	return p
}

// SetGlobalDownloadLimiter 实现 ports.GlobalDownloadLimiterAwareEngine。
func (e *Engine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	e.dlLimitMu.Lock()
	e.globalDownloadLimiter = lim
	e.dlLimitMu.Unlock()
	return nil
}

func (e *Engine) currentGlobalDownloadLimiter() ports.RateLimiter {
	if e == nil {
		return nil
	}
	e.dlLimitMu.RLock()
	lim := e.globalDownloadLimiter
	e.dlLimitMu.RUnlock()
	return lim
}

// Protocol 返回 task.ProtocolDASH（处于禁用但未关闭状态时仍返回有效协议以符合 OptionalProtocolEngine 契约）。
func (e *Engine) Protocol() task.Protocol {
	if !e.IsValid() {
		return task.ProtocolInvalid
	}
	return task.ProtocolDASH
}

// CanHandle 判断当前引擎是否已启用并能处理给定 URI。
func (e *Engine) CanHandle(uri string) bool {
	if !e.IsEnabled() {
		return false
	}
	return isDASHURI(uri)
}

// Start 启动单个静态 VOD MPEG-DASH 下载会话。
func (e *Engine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if err := e.validateStartArgs(ctx, t, cb); err != nil {
		return nil, err
	}
	return newSession(ctx, e, t, opts, cb)
}

// CleanupTaskArtifacts 实现 ports.TaskArtifactCleaner，清理所有轨道的暂存目录与合并临时文件。
func (e *Engine) CleanupTaskArtifacts(ctx context.Context, t *task.Task) error {
	if err := e.checkUsable(); err != nil {
		return err
	}
	if ctx == nil || t == nil {
		return fmt.Errorf("%w: ctx and task are required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.Protocol != task.ProtocolDASH {
		return fmt.Errorf("%w: expected protocol %s, got %s", ports.ErrInvalidArgument, task.ProtocolDASH, t.Protocol)
	}
	if !t.GID.IsValid() {
		return fmt.Errorf("%w: valid task GID is required", ports.ErrInvalidArgument)
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	if !workDir.IsValid() {
		return fmt.Errorf("%w: invalid work directory", ports.ErrInvalidArgument)
	}
	if workDir.Flavor() != e.flavor {
		return fmt.Errorf("%w: work dir flavor %s != fs flavor %s", ports.ErrFlavorMismatch, workDir.Flavor(), e.flavor)
	}
	dests := make([]pathalg.LocalRootedDest, 0, len(t.Files))
	for _, f := range t.Files {
		if !f.RelPath.IsValid() {
			continue
		}
		if f.RelPath.Flavor() != e.flavor {
			return fmt.Errorf("%w: file relpath flavor %s != fs flavor %s", ports.ErrFlavorMismatch, f.RelPath.Flavor(), e.flavor)
		}
		dests = append(dests, f.RelPath)
	}

	gidStr := t.GID.String()
	stageErr := cleanupStaging(e.cfg.FS, workDir, gidStr, stageIndexMeta{})
	mergeErr := cleanupMergeTemps(e.cfg.FS, workDir, gidStr, dests)
	return errors.Join(stageErr, mergeErr)
}

// Close 使用默认超时优雅停止全部活跃会话并关闭引擎。
func (e *Engine) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
	defer cancel()
	return e.CloseContext(ctx)
}

// CloseContext 按调用方 ctx 优雅停止全部活跃会话并关闭引擎。
func (e *Engine) CloseContext(ctx context.Context) error {
	if e == nil || !e.valid {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.closed.Swap(true) {
		return nil
	}
	e.enabled.Store(false)

	e.mu.Lock()
	active := make([]*Session, 0, len(e.sessions))
	for s := range e.sessions {
		active = append(active, s)
	}
	e.mu.Unlock()

	var errs []error
	if len(active) > 0 {
		stopErrs := make([]error, len(active))
		_ = conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
			for i, sess := range active {
				idx := i
				target := sess
				_ = n.Go(func(gCtx context.Context) error {
					stopErrs[idx] = target.Pause(gCtx)
					return nil
				})
			}
			return nil
		})
		errs = append(errs, stopErrs...)
	}

	e.mu.Lock()
	clear(e.sessions)
	e.mu.Unlock()
	return errors.Join(errs...)
}

func (e *Engine) checkUsable() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	return nil
}

func (e *Engine) registerSession(s *Session) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	e.sessions[s] = struct{}{}
	return nil
}

func (e *Engine) unregisterSession(s *Session) {
	e.mu.Lock()
	delete(e.sessions, s)
	e.mu.Unlock()
}

func (e *Engine) validateStartArgs(ctx context.Context, t *task.Task, cb ports.SessionCallbacks) error {
	if err := e.checkUsable(); err != nil {
		return err
	}
	if !e.enabled.Load() {
		return ErrEngineDisabled
	}
	if ctx == nil || t == nil || cb == nil {
		return fmt.Errorf("%w: ctx, task, and callbacks are required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.Protocol != task.ProtocolDASH {
		return fmt.Errorf("%w: expected protocol %s, got %s", ports.ErrInvalidArgument, task.ProtocolDASH, t.Protocol)
	}
	if !t.GID.IsValid() {
		return fmt.Errorf("%w: valid task GID is required", ports.ErrInvalidArgument)
	}
	if len(t.URIs) == 0 {
		return fmt.Errorf("%w: at least one DASH URI is required", ports.ErrInvalidArgument)
	}
	for _, rawURI := range t.URIs {
		if !isDASHURI(rawURI) {
			return fmt.Errorf("%w: %w: %s", ports.ErrInvalidArgument, ErrUnsupportedURI, redact.URL(rawURI))
		}
	}
	return e.validateTaskDirs(t)
}

func (e *Engine) validateTaskDirs(t *task.Task) error {
	if !t.TargetDir.IsValid() {
		return fmt.Errorf("%w: invalid target directory", ports.ErrInvalidArgument)
	}
	if t.TargetDir.Flavor() != e.flavor {
		return fmt.Errorf("%w: target dir flavor %s != fs flavor %s", ports.ErrFlavorMismatch, t.TargetDir.Flavor(), e.flavor)
	}
	if td, ok := t.TempDir.Get(); ok {
		if !td.IsValid() {
			return fmt.Errorf("%w: invalid temp directory", ports.ErrInvalidArgument)
		}
		if td.Flavor() != e.flavor {
			return fmt.Errorf("%w: temp dir flavor %s != fs flavor %s", ports.ErrFlavorMismatch, td.Flavor(), e.flavor)
		}
	}
	for _, f := range t.Files {
		if f.RelPath.IsValid() && f.RelPath.Flavor() != e.flavor {
			return fmt.Errorf("%w: file relpath flavor %s != fs flavor %s", ports.ErrFlavorMismatch, f.RelPath.Flavor(), e.flavor)
		}
	}
	return nil
}

func validateAndNormalizeConfig(cfg Config) (Config, pathalg.LocalPathFlavor, error) {
	if err := validateRequiredPorts(cfg); err != nil {
		return Config{}, pathalg.LocalPathFlavorInvalid, err
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return Config{}, pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: %w: invalid FS flavor %v", ErrInvalidConfig, ports.ErrInvalidArgument, flavor)
	}
	if err := validateConfigBounds(cfg); err != nil {
		return Config{}, pathalg.LocalPathFlavorInvalid, err
	}
	policy, err := normalizeStreamingPolicy(cfg.StreamingPolicy)
	if err != nil {
		return Config{}, pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	norm := applyConfigDefaults(cfg)
	norm.StreamingPolicy = policy
	if err := validatePartSuffix(norm.PartSuffix, flavor); err != nil {
		return Config{}, pathalg.LocalPathFlavorInvalid, err
	}
	return norm, flavor, nil
}

func validateRequiredPorts(cfg Config) error {
	switch {
	case cfg.FS == nil:
		return fmt.Errorf("%w: %w: FS is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.Fetcher == nil:
		return fmt.Errorf("%w: %w: Fetcher is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.Clock == nil:
		return fmt.Errorf("%w: %w: Clock is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	default:
		return nil
	}
}

func validateConfigBounds(cfg Config) error {
	switch {
	case cfg.MaxManifestBytes < 0:
		return fmt.Errorf("%w: %w: MaxManifestBytes must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxSegmentBytes < 0:
		return fmt.Errorf("%w: %w: MaxSegmentBytes must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxSegments < 0:
		return fmt.Errorf("%w: %w: MaxSegments must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxWorkersCap < 0:
		return fmt.Errorf("%w: %w: MaxWorkersCap must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.ProgressInterval < 0:
		return fmt.Errorf("%w: %w: ProgressInterval must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	default:
		return nil
	}
}

func applyConfigDefaults(cfg Config) Config {
	if cfg.PartSuffix == "" {
		cfg.PartSuffix = DefaultPartSuffix
	}
	if cfg.MaxManifestBytes == 0 {
		cfg.MaxManifestBytes = DefaultMaxManifestBytes
	}
	if cfg.MaxSegmentBytes == 0 {
		cfg.MaxSegmentBytes = DefaultMaxSegmentBytes
	}
	if cfg.MaxSegments == 0 {
		cfg.MaxSegments = DefaultMaxSegments
	}
	if cfg.MaxWorkersCap == 0 {
		cfg.MaxWorkersCap = DefaultMaxWorkersCap
	}
	if cfg.ProgressInterval == 0 {
		cfg.ProgressInterval = DefaultProgressInterval
	}
	return cfg
}

func validatePartSuffix(suffix string, flavor pathalg.LocalPathFlavor) error {
	if err := pathalg.ValidatePartSuffixFor(suffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return fmt.Errorf("%w: %w: invalid PartSuffix %q: %w", ErrInvalidConfig, ports.ErrInvalidArgument, suffix, err)
	}
	return nil
}

// isDASHURI 采用纯字符串解析（零 error 吞咽，满足 kakeravet/failclosed 约束）。
// 匹配 dash+http://、dash+https:// 以及路径以 .mpd 结尾的 http(s):// URI（忽略 query/fragment）。
func isDASHURI(uri string) bool {
	if uri == "" || hasControlOrWhitespace(uri) {
		return false
	}
	if rest, ok := cutExplicitDASHScheme(uri); ok {
		return hasValidAuthority(rest)
	}
	rest, ok := cutHTTPScheme(uri)
	if !ok || !hasValidAuthority(rest) {
		return false
	}
	authEnd := indexAuthorityEnd(rest)
	tail := rest[authEnd:]
	if tail == "" || tail[0] != '/' {
		return false
	}
	pathPart := stripQueryAndFragment(tail)
	return hasMPDExtension(pathPart)
}

func isHotSwapManifestURI(uri string) bool {
	if uri == "" || hasControlOrWhitespace(uri) {
		return false
	}
	if rest, ok := cutExplicitDASHScheme(uri); ok {
		return hasValidAuthority(rest)
	}
	rest, ok := cutHTTPScheme(uri)
	return ok && hasValidAuthority(rest)
}

func stripDASHSchemePrefix(uri string) (string, bool) {
	if uri == "" || hasControlOrWhitespace(uri) {
		return "", false
	}
	if len(uri) > len("dash+http://") && strings.EqualFold(uri[:len("dash+http://")], "dash+http://") {
		rest := uri[len("dash+http://"):]
		if !hasValidAuthority(rest) {
			return "", false
		}
		return "http://" + rest, true
	}
	if len(uri) > len("dash+https://") && strings.EqualFold(uri[:len("dash+https://")], "dash+https://") {
		rest := uri[len("dash+https://"):]
		if !hasValidAuthority(rest) {
			return "", false
		}
		return "https://" + rest, true
	}
	if len(uri) > len("http://") && strings.EqualFold(uri[:len("http://")], "http://") {
		rest := uri[len("http://"):]
		if !hasValidAuthority(rest) {
			return "", false
		}
		return "http://" + rest, true
	}
	if len(uri) > len("https://") && strings.EqualFold(uri[:len("https://")], "https://") {
		rest := uri[len("https://"):]
		if !hasValidAuthority(rest) {
			return "", false
		}
		return "https://" + rest, true
	}
	return "", false
}

func cutExplicitDASHScheme(uri string) (string, bool) {
	if len(uri) > len("dash+http://") && strings.EqualFold(uri[:len("dash+http://")], "dash+http://") {
		return uri[len("dash+http://"):], true
	}
	if len(uri) > len("dash+https://") && strings.EqualFold(uri[:len("dash+https://")], "dash+https://") {
		return uri[len("dash+https://"):], true
	}
	return "", false
}

func cutHTTPScheme(uri string) (string, bool) {
	if len(uri) > len("http://") && strings.EqualFold(uri[:len("http://")], "http://") {
		return uri[len("http://"):], true
	}
	if len(uri) > len("https://") && strings.EqualFold(uri[:len("https://")], "https://") {
		return uri[len("https://"):], true
	}
	return "", false
}

func hasControlOrWhitespace(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b <= 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func hasValidAuthority(rest string) bool {
	if rest == "" {
		return false
	}
	authEnd := indexAuthorityEnd(rest)
	authority := rest[:authEnd]
	if authority == "" {
		return false
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	return isValidHostPort(authority)
}

func indexAuthorityEnd(rest string) int {
	for i := range len(rest) {
		switch rest[i] {
		case '/', '?', '#':
			return i
		}
	}
	return len(rest)
}

func stripQueryAndFragment(s string) string {
	for i := range len(s) {
		if s[i] == '?' || s[i] == '#' {
			return s[:i]
		}
	}
	return s
}

func hasMPDExtension(pathPart string) bool {
	const ext = ".mpd"
	if len(pathPart) < len(ext) {
		return false
	}
	return strings.EqualFold(pathPart[len(pathPart)-len(ext):], ext)
}

func isValidHostPort(hostPort string) bool {
	if hostPort == "" {
		return false
	}
	if hostPort[0] == '[' {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx <= 1 {
			return false
		}
		tail := hostPort[closeIdx+1:]
		if tail == "" {
			return true
		}
		return tail[0] == ':' && isValidPortDigits(tail[1:])
	}
	host := hostPort
	if colon := strings.LastIndexByte(hostPort, ':'); colon >= 0 {
		if !isValidPortDigits(hostPort[colon+1:]) {
			return false
		}
		host = hostPort[:colon]
	}
	return isValidHostName(host)
}

func isValidPortDigits(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	val := 0
	for i := range len(port) {
		c := port[i]
		if c < '0' || c > '9' {
			return false
		}
		val = val*10 + int(c-'0')
	}
	return val >= 1 && val <= 65535
}

func isValidHostName(host string) bool {
	if host == "" {
		return false
	}
	for i := range len(host) {
		switch host[i] {
		case '/', '\\', '@', ':', '[', ']', '?', '#':
			return false
		}
	}
	return true
}

func newByteRateLimiter(clock ports.Clock, bps int64) *sys.ByteRateLimiter {
	return sys.NewByteRateLimiter(clock, bps, defaultRateBurstBytes)
}

var _ slog.Handler = (*redactingHandler)(nil)

type redactingHandler struct {
	next slog.Handler
}

func newRedactedLogger(base *slog.Logger) *slog.Logger {
	if base == nil {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(&redactingHandler{next: base.Handler()})
}

func (h *redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if h == nil || h.next == nil {
		return false
	}
	return h.next.Enabled(ctx, level)
}

func (h *redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	if h == nil || h.next == nil {
		return nil
	}
	clean := slog.NewRecord(r.Time, r.Level, redact.Text(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, clean)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h == nil || h.next == nil {
		return slog.DiscardHandler
	}
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = redactAttr(a)
	}
	return &redactingHandler{next: h.next.WithAttrs(clean)}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	if h == nil || h.next == nil {
		return slog.DiscardHandler
	}
	return &redactingHandler{next: h.next.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	if isFullyRedactedAttrKey(a.Key) {
		return slog.String(a.Key, redact.Placeholder)
	}
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, redactStringForKey(a.Key, v.String()))
	case slog.KindGroup:
		group := v.Group()
		out := make([]slog.Attr, len(group))
		for i, ga := range group {
			out[i] = redactAttr(ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	case slog.KindAny:
		return redactAnyAttr(a.Key, v.Any())
	default:
		return slog.Attr{Key: a.Key, Value: v}
	}
}

func redactAnyAttr(key string, val any) slog.Attr {
	switch x := val.(type) {
	case nil:
		return slog.Attr{Key: key, Value: slog.AnyValue(nil)}
	case error:
		return slog.String(key, redact.Error(x))
	case fmt.Stringer:
		return slog.String(key, redactStringForKey(key, x.String()))
	default:
		return slog.String(key, redactStringForKey(key, fmt.Sprint(x)))
	}
}

func isFullyRedactedAttrKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if redact.IsSensitiveQueryParam(lower) || redact.IsSensitiveHeader(lower) {
		return true
	}
	return slices.Contains([]string{
		"rpc-secret", "rpc_secret", "passkey", "password", "passwd", "secret", "token",
	}, lower)
}

func redactStringForKey(key, val string) string {
	lower := strings.ToLower(strings.TrimSpace(key))
	if strings.Contains(lower, "url") || strings.Contains(lower, "uri") {
		return redact.URL(val)
	}
	return redact.Text(val)
}
