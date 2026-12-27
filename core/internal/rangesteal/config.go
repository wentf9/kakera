package rangesteal

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/foundation/actor"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ProtocolEngine      = (*Engine)(nil)
	_ ports.ProtocolSession     = (*Session)(nil)
	_ ports.ServerStatsProvider = (*Session)(nil)
)

const (
	KiB = 1 << 10
	MiB = 1 << 20

	DefaultPartSuffix        = ".part"
	DefaultReadBufferSize    = 64 * KiB
	DefaultProgressInterval  = 250 * time.Millisecond
	DefaultWatchdogInterval  = time.Second
	DefaultStallTimeout      = 15 * time.Second
	DefaultSlowGracePeriod   = 5 * time.Second
	DefaultMaxConnectionsCap = 128

	fsPageAlignBytes      int64 = 4 * KiB
	defaultSessionEWMAWin       = 2 * time.Second
	minWorkerEWMAWin            = 50 * time.Millisecond
	actorAcquireBuffer          = 128
	dirPerm                     = 0o755
)

type Config struct {
	Fetcher     ports.RangeFetcher
	SinkFactory ports.DiskSinkFactory
	FS          ports.ScopedRootFS
	Clock       ports.Clock

	GlobalLimiter *limiter.Bucket

	PartSuffix        string
	ReadBufferSize    int
	ProgressInterval  time.Duration
	WatchdogInterval  time.Duration
	StallTimeout      time.Duration
	SlowGracePeriod   time.Duration
	MaxConnectionsCap int
}

//kakera:opaque
//kakera:failclosed
type Engine struct {
	cfg           Config
	fetcher       ports.RangeFetcher
	sinkFactory   ports.DiskSinkFactory
	fs            ports.ScopedRootFS
	clock         ports.Clock
	globalLimiter *limiter.Bucket
	flavor        pathalg.LocalPathFlavor
	initialized   bool
}

func New(cfg Config) (*Engine, error) {
	norm, flavor, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Engine{
		cfg:           norm,
		fetcher:       norm.Fetcher,
		sinkFactory:   norm.SinkFactory,
		fs:            norm.FS,
		clock:         norm.Clock,
		globalLimiter: norm.GlobalLimiter,
		flavor:        flavor,
		initialized:   true,
	}, nil
}

func validateAndNormalizeConfig(cfg Config) (Config, pathalg.LocalPathFlavor, error) {
	if err := validateRequiredPorts(cfg); err != nil {
		return Config{}, pathalg.LocalPathFlavorInvalid, err
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return Config{}, pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: filesystem has invalid path flavor %v", ErrInvalidConfig, flavor)
	}
	if err := validateNumericConfig(cfg); err != nil {
		return Config{}, pathalg.LocalPathFlavorInvalid, err
	}
	norm := applyConfigDefaults(cfg)
	if err := validatePartSuffix(norm.PartSuffix, flavor); err != nil {
		return Config{}, pathalg.LocalPathFlavorInvalid, err
	}
	return norm, flavor, nil
}

func validateRequiredPorts(cfg Config) error {
	switch {
	case cfg.Fetcher == nil:
		return fmt.Errorf("%w: Fetcher is required", ErrInvalidConfig)
	case cfg.SinkFactory == nil:
		return fmt.Errorf("%w: SinkFactory is required", ErrInvalidConfig)
	case cfg.FS == nil:
		return fmt.Errorf("%w: FS is required", ErrInvalidConfig)
	case cfg.Clock == nil:
		return fmt.Errorf("%w: Clock is required", ErrInvalidConfig)
	case cfg.GlobalLimiter != nil && !cfg.GlobalLimiter.IsValid():
		return fmt.Errorf("%w: GlobalLimiter is not initialized", ErrInvalidConfig)
	default:
		return nil
	}
}

func validateNumericConfig(cfg Config) error {
	switch {
	case cfg.ReadBufferSize < 0:
		return fmt.Errorf("%w: ReadBufferSize must be >= 0", ErrInvalidConfig)
	case cfg.ProgressInterval < 0:
		return fmt.Errorf("%w: ProgressInterval must be >= 0", ErrInvalidConfig)
	case cfg.WatchdogInterval < 0:
		return fmt.Errorf("%w: WatchdogInterval must be >= 0", ErrInvalidConfig)
	case cfg.StallTimeout < 0:
		return fmt.Errorf("%w: StallTimeout must be >= 0", ErrInvalidConfig)
	case cfg.SlowGracePeriod < 0:
		return fmt.Errorf("%w: SlowGracePeriod must be >= 0", ErrInvalidConfig)
	case cfg.MaxConnectionsCap < 0:
		return fmt.Errorf("%w: MaxConnectionsCap must be >= 0", ErrInvalidConfig)
	default:
		return nil
	}
}

func applyConfigDefaults(cfg Config) Config {
	if cfg.PartSuffix == "" {
		cfg.PartSuffix = DefaultPartSuffix
	}
	if cfg.ReadBufferSize == 0 {
		cfg.ReadBufferSize = DefaultReadBufferSize
	}
	if cfg.ProgressInterval == 0 {
		cfg.ProgressInterval = DefaultProgressInterval
	}
	if cfg.WatchdogInterval == 0 {
		cfg.WatchdogInterval = DefaultWatchdogInterval
	}
	if cfg.StallTimeout == 0 {
		cfg.StallTimeout = DefaultStallTimeout
	}
	if cfg.SlowGracePeriod == 0 {
		cfg.SlowGracePeriod = DefaultSlowGracePeriod
	}
	if cfg.MaxConnectionsCap == 0 {
		cfg.MaxConnectionsCap = DefaultMaxConnectionsCap
	}
	return cfg
}

func validatePartSuffix(suffix string, flavor pathalg.LocalPathFlavor) error {
	if err := pathalg.ValidatePartSuffixFor(suffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return fmt.Errorf("%w: PartSuffix %q: %w", ErrInvalidConfig, suffix, err)
	}
	return nil
}

func (e *Engine) IsValid() bool {
	return e != nil && e.initialized
}

func (e *Engine) Protocol() task.Protocol {
	if !e.IsValid() {
		return task.ProtocolInvalid
	}
	return task.ProtocolHTTP
}

func (e *Engine) CanHandle(uri string) bool {
	if !e.IsValid() {
		return false
	}
	return isSupportedHTTPURI(uri)
}

func (e *Engine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if err := e.validateStartArgs(ctx, t, cb); err != nil {
		return nil, err
	}
	taskBucket, rateChain, err := e.buildRateLimiter(opts.MaxDownloadLimit.BytesPerSec())
	if err != nil {
		return nil, err
	}
	rootNursery, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := e.initSession(rootNursery, t, opts, cb, taskBucket, rateChain)
	if err != nil {
		_ = rootNursery.Close()
		return nil, err
	}
	if err := rootNursery.Go(sess.runSession); err != nil {
		_ = rootNursery.Close()
		return nil, err
	}
	return sess, nil
}

func (e *Engine) validateStartArgs(ctx context.Context, t *task.Task, cb ports.SessionCallbacks) error {
	if !e.IsValid() {
		return fmt.Errorf("%w: engine is not initialized", ErrInvalidConfig)
	}
	if ctx == nil || t == nil || cb == nil {
		return fmt.Errorf("%w: ctx, task, and callbacks are required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.Protocol != task.ProtocolHTTP {
		return fmt.Errorf("%w: unsupported protocol %s", ports.ErrInvalidArgument, t.Protocol)
	}
	if len(t.URIs) == 0 {
		return fmt.Errorf("%w: at least one HTTP URI is required", ports.ErrInvalidArgument)
	}
	for _, u := range t.URIs {
		if !isSupportedHTTPURI(u) {
			return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, ErrUnsupportedURI)
		}
	}
	if err := e.validateTaskDirs(t); err != nil {
		return err
	}
	return nil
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
	if len(t.Files) > 0 && t.Files[0].RelPath.IsValid() && t.Files[0].RelPath.Flavor() != e.flavor {
		return fmt.Errorf("%w: file relpath flavor %s != fs flavor %s", ports.ErrFlavorMismatch, t.Files[0].RelPath.Flavor(), e.flavor)
	}
	return nil
}

func (e *Engine) buildRateLimiter(taskBps int64) (*limiter.Bucket, *limiter.Chain, error) {
	taskBucket, err := limiter.NewBucket(e.clock, taskBps, 0)
	if err != nil {
		return nil, nil, err
	}
	if e.globalLimiter != nil {
		chain, chainErr := limiter.NewChain(e.globalLimiter, taskBucket)
		if chainErr != nil {
			return nil, nil, chainErr
		}
		return taskBucket, chain, nil
	}
	chain, err := limiter.NewChain(taskBucket)
	if err != nil {
		return nil, nil, err
	}
	return taskBucket, chain, nil
}

func (e *Engine) initSession(
	rootNursery *conc.Nursery,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
	taskBucket *limiter.Bucket,
	rateChain *limiter.Chain,
) (*Session, error) {
	clonedTask := t.Clone()
	clonedOpts := opts.Clone()
	initialSnap := clonedTask.Progress.Clone()
	initialSnap.DownloadSpeed = 0
	initialSnap.UploadSpeed = 0
	initialSnap.Connections = 0
	initialSnap.NumSeeders = 0

	sess := &Session{
		engine:           e,
		task:             clonedTask,
		workDir:          clonedTask.TempDir.OrElse(clonedTask.TargetDir),
		cb:               cb,
		rootNursery:      rootNursery,
		doneCh:           make(chan struct{}),
		progressNotifyCh: make(chan struct{}, 1),
		opts:             clonedOpts,
		fetchOpts:        buildFetchOptions(clonedOpts, "", "", 0),
		taskBucket:       taskBucket,
		rateChain:        rateChain,
		sessionEWMA:      limiter.NewEWMA(e.clock, defaultSessionEWMAWin),
		mirrors:          newMirrorPool(slices.Clone(clonedTask.URIs), e.clock),
		activeWorkers:    make(map[int]*workerState),
		liveWorkers:      make(map[int]struct{}),
		maxWorkers:       computeConcurrencyTarget(clonedOpts, e.cfg.MaxConnectionsCap),
		minSplitSize:     effectiveMinSplitSize(clonedOpts),
		meta: ports.ResourceMeta{
			ContentLength: clonedTask.Progress.TotalLength,
			ETag:          clonedTask.Progress.ETag,
			LastModified:  clonedTask.Progress.LastModified,
			AcceptRanges:  clonedTask.Progress.AcceptRanges,
		},
		flushedSegments: clonedTask.Progress.Segments,
		durableSegments: clonedTask.Progress.Segments,
		totalLength:     clonedTask.Progress.TotalLength,
		snapshot:        initialSnap,
		initialized:     true,
	}

	act, err := actor.NewDualActor(actor.DualActorConfig[actorReq, actorCtrl]{
		AcquireBuffer:  actorAcquireBuffer,
		OnRequest:      sess.handleRequest,
		OnControl:      sess.handleControl,
		OnDrainRequest: sess.handleDrainRequest,
	})
	if err != nil {
		return nil, err
	}
	sess.actor = act
	sess.publishServerEntries()
	sess.actor.SendControl(&ctrlStart{})
	return sess, nil
}

func isSupportedHTTPURI(uri string) bool {
	if uri == "" || hasControlOrWhitespace(uri) {
		return false
	}
	rest, ok := cutHTTPScheme(uri)
	if !ok || rest == "" {
		return false
	}
	authEnd := indexAuthorityEnd(rest)
	authority := rest[:authEnd]
	if authority == "" {
		return false
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		if !isValidUserinfo(authority[:at]) {
			return false
		}
		authority = authority[at+1:]
	}
	if !isValidHostPort(authority) {
		return false
	}
	return isValidPathAndFragment(rest[authEnd:])
}

func isValidUserinfo(userinfo string) bool {
	if !hasValidPercentEscapes(userinfo) {
		return false
	}
	for i := range len(userinfo) {
		c := userinfo[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '-', '.', '_', ':', '~', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', '%':
			continue
		default:
			return false
		}
	}
	return true
}

func isValidPathAndFragment(tail string) bool {
	if tail == "" {
		return true
	}
	pathPart := tail
	fragPart := ""
	if hash := strings.IndexByte(tail, '#'); hash >= 0 {
		fragPart = tail[hash+1:]
		pathPart = tail[:hash]
	}
	if q := strings.IndexByte(pathPart, '?'); q >= 0 {
		pathPart = pathPart[:q]
	}
	return hasValidPercentEscapes(pathPart) && hasValidPercentEscapes(fragPart)
}

func hasValidPercentEscapes(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		if i+2 >= len(s) || !isHexDigit(s[i+1]) || !isHexDigit(s[i+2]) {
			return false
		}
		i += 2
	}
	return true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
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

func cutHTTPScheme(uri string) (string, bool) {
	if len(uri) > len("http://") && strings.EqualFold(uri[:len("http://")], "http://") {
		return uri[len("http://"):], true
	}
	if len(uri) > len("https://") && strings.EqualFold(uri[:len("https://")], "https://") {
		return uri[len("https://"):], true
	}
	return "", false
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

func isValidHostPort(hostPort string) bool {
	if hostPort == "" {
		return false
	}
	if hostPort[0] == '[' {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx <= 1 || !isValidIPv6Host(hostPort[1:closeIdx]) {
			return false
		}
		tail := hostPort[closeIdx+1:]
		if tail == "" || tail == ":" {
			return true
		}
		return tail[0] == ':' && isValidPortDigits(tail[1:])
	}
	host := hostPort
	if colon := strings.LastIndexByte(hostPort, ':'); colon >= 0 {
		port := hostPort[colon+1:]
		if port != "" && !isValidPortDigits(port) {
			return false
		}
		host = hostPort[:colon]
	}
	return isValidHostName(host)
}

func isValidIPv6Host(inside string) bool {
	addr := inside
	if pct := strings.IndexByte(inside, '%'); pct >= 0 {
		if pct+3 >= len(inside) || inside[pct+1] != '2' || inside[pct+2] != '5' {
			return false
		}
		zone := inside[pct+3:]
		if zone == "" || !isValidZone(zone) {
			return false
		}
		addr = inside[:pct]
	}
	return isValidIPv6Address(addr)
}

func isValidZone(zone string) bool {
	for i := 0; i < len(zone); i++ {
		c := zone[i]
		if c == '%' {
			if i+2 >= len(zone) || !isHexDigit(zone[i+1]) || !isHexDigit(zone[i+2]) {
				return false
			}
			v := hexVal(zone[i+1])<<4 | hexVal(zone[i+2])
			if zone[i:i+3] != "%25" && v != ' ' && !isValidHostByte(v) && v != ':' && v != '[' && v != ']' {
				return false
			}
			i += 2
			continue
		}
		if !isValidHostByte(c) && c != ':' {
			return false
		}
	}
	return true
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

func isValidHostByte(c byte) bool {
	if c >= 0x80 {
		return true
	}
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '-', '_', '.', '~', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', '<', '>', '"':
		return true
	default:
		return false
	}
}

func isValidIPv6Address(s string) bool {
	if s == "" {
		return false
	}
	left, right, hasDouble := strings.Cut(s, "::")
	if hasDouble && strings.Contains(right, "::") {
		return false
	}
	leftCount, leftOK := countIPv6Groups(left, false)
	if !leftOK {
		return false
	}
	if !hasDouble {
		// Re-check allowing IPv4-mapped suffix when no "::".
		fullCount, fullOK := countIPv6Groups(s, true)
		return fullOK && fullCount == 8
	}
	rightCount, rightOK := countIPv6Groups(right, true)
	return rightOK && leftCount+rightCount < 8
}

func countIPv6Groups(part string, allowIPv4Tail bool) (int, bool) {
	if part == "" {
		return 0, true
	}
	if part[0] == ':' || part[len(part)-1] == ':' {
		return 0, false
	}
	segs := strings.Split(part, ":")
	groups := 0
	for i, seg := range segs {
		if allowIPv4Tail && i == len(segs)-1 && strings.ContainsRune(seg, '.') {
			if !isValidIPv4(seg) {
				return 0, false
			}
			groups += 2
			continue
		}
		if len(seg) == 0 || len(seg) > 4 {
			return 0, false
		}
		for j := range len(seg) {
			if !isHexDigit(seg[j]) {
				return 0, false
			}
		}
		groups++
	}
	return groups, true
}

func isValidIPv4(s string) bool {
	octets := strings.Split(s, ".")
	if len(octets) != 4 {
		return false
	}
	for _, oct := range octets {
		if len(oct) == 0 || len(oct) > 3 || (len(oct) > 1 && oct[0] == '0') {
			return false
		}
		val := 0
		for i := range len(oct) {
			c := oct[i]
			if c < '0' || c > '9' {
				return false
			}
			val = val*10 + int(c-'0')
		}
		if val > 255 {
			return false
		}
	}
	return true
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
	for i := 0; i < len(host); i++ {
		c := host[i]
		if c == '%' {
			if i+2 >= len(host) || !isHexDigit(host[i+1]) || !isHexDigit(host[i+2]) {
				return false
			}
			if hexVal(host[i+1]) < 8 && host[i:i+3] != "%25" {
				return false
			}
			i += 2
			continue
		}
		if !isValidHostByte(c) {
			return false
		}
	}
	return true
}

func computeConcurrencyTarget(opts option.EffectiveTaskOptions, capLimit int) int {
	target := min(opts.Split, opts.MaxConnectionPerServer)
	if target <= 0 {
		target = 1
	}
	if capLimit > 0 && target > capLimit {
		target = capLimit
	}
	return target
}

func effectiveMinSplitSize(opts option.EffectiveTaskOptions) int64 {
	v := opts.MinSplitSize.Bytes()
	if v <= 0 {
		return option.DefaultMinSplitSize
	}
	if v < fsPageAlignBytes {
		return fsPageAlignBytes
	}
	return v
}
