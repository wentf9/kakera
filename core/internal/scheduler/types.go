package scheduler

import (
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultPartSuffix            = ".part"
	defaultProgressFlushInterval = time.Second
	defaultPersistRetryInterval  = 50 * time.Millisecond
	shutdownNoDeadlinePersistCap = 2 * time.Second
	defaultAcquireBuffer         = 256
	defaultStreamPumpQueueCap    = 1024
	streamDrainStallTimeout      = 250 * time.Millisecond
	defaultDirPerm               = 0o755
	defaultFilePerm              = 0o644
	maxConflictAttempts          = 100_000
)

//kakera:failclosed
type DuplicatePolicy uint8

const (
	DuplicatePolicyInvalid DuplicatePolicy = iota
	DuplicateReject
	DuplicateSkip
	DuplicateAllow
)

func (p DuplicatePolicy) IsValid() bool {
	switch p {
	case DuplicateReject, DuplicateSkip, DuplicateAllow:
		return true
	default:
		return false
	}
}

func (p DuplicatePolicy) String() string {
	switch p {
	case DuplicateReject:
		return "reject"
	case DuplicateSkip:
		return "skip"
	case DuplicateAllow:
		return "allow"
	default:
		return "invalid"
	}
}

//kakera:failclosed
type PositionHow uint8

const (
	PositionHowInvalid PositionHow = iota
	PositionSet
	PositionCur
	PositionEnd
)

func (h PositionHow) IsValid() bool {
	switch h {
	case PositionSet, PositionCur, PositionEnd:
		return true
	default:
		return false
	}
}

func (h PositionHow) String() string {
	switch h {
	case PositionSet:
		return "POS_SET"
	case PositionCur:
		return "POS_CUR"
	case PositionEnd:
		return "POS_END"
	default:
		return "invalid"
	}
}

type StaticLayers struct {
	EnvCLI         option.GlobalOptionLayer
	YAML           option.GlobalOptionLayer
	DomainResolver func(uris []string) option.TaskOptionLayer
}

type StaticConfigUpdate struct {
	YAMLLayer        option.GlobalOptionLayer
	DefaultTargetDir pathalg.LocalDir
	DefaultTempDir   algebraic.Option[pathalg.LocalDir]
	DuplicatePolicy  DuplicatePolicy
}

type GlobalOptionsSnapshot struct {
	Global   option.EffectiveGlobalOptions
	Defaults option.EffectiveTaskOptions
}

func (g GlobalOptionsSnapshot) Clone() GlobalOptionsSnapshot {
	return GlobalOptionsSnapshot{
		Global:   g.Global,
		Defaults: g.Defaults.Clone(),
	}
}

type Config struct {
	Repo    ports.TaskRepo
	FS      ports.ScopedRootFS
	Clock   ports.Clock
	Entropy ports.Entropy
	Engines []ports.ProtocolEngine

	Bus                  *events.SystemBus
	Stream               *events.OperationStream
	StreamBuffer         int
	StreamConsumerActive func() bool
	Hooks                ports.HookDispatcher
	GlobalLimiter        *limiter.Bucket

	StaticLayers     StaticLayers
	DefaultTargetDir pathalg.LocalDir
	DefaultTempDir   algebraic.Option[pathalg.LocalDir]
	PartSuffix       string

	ProgressFlushInterval time.Duration
	AutoResumeOnBootstrap algebraic.Option[bool]
	OfflineImport         bool
	DuplicatePolicy       DuplicatePolicy
	AcquireBuffer         int
}

func (c *Config) validateAndNormalize() (normalizedConfig, error) {
	if err := c.validateRequiredPorts(); err != nil {
		return normalizedConfig{}, err
	}
	flavor := c.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return normalizedConfig{}, fmt.Errorf("%w: filesystem returned invalid path flavor %v", ErrInvalidConfig, flavor)
	}
	if err := c.validateStaticLayersAndPaths(flavor); err != nil {
		return normalizedConfig{}, err
	}
	partSuffix, err := normalizePartSuffix(c.PartSuffix, flavor)
	if err != nil {
		return normalizedConfig{}, err
	}
	dupPolicy, err := normalizeDuplicatePolicy(c.DuplicatePolicy)
	if err != nil {
		return normalizedConfig{}, err
	}
	flushInterval := c.ProgressFlushInterval
	if flushInterval < 0 {
		return normalizedConfig{}, fmt.Errorf("%w: negative ProgressFlushInterval %v", ErrInvalidConfig, flushInterval)
	}
	if flushInterval == 0 {
		flushInterval = defaultProgressFlushInterval
	}
	acqBuf := c.AcquireBuffer
	if acqBuf < 0 {
		return normalizedConfig{}, fmt.Errorf("%w: negative AcquireBuffer %d", ErrInvalidConfig, acqBuf)
	}
	if acqBuf == 0 {
		acqBuf = defaultAcquireBuffer
	}
	if c.StreamBuffer < 0 {
		return normalizedConfig{}, fmt.Errorf("%w: negative StreamBuffer %d", ErrInvalidConfig, c.StreamBuffer)
	}
	if c.GlobalLimiter != nil && !c.GlobalLimiter.IsValid() {
		return normalizedConfig{}, fmt.Errorf("%w: GlobalLimiter is not initialized", ErrInvalidConfig)
	}
	return normalizedConfig{
		repo:                  c.Repo,
		fs:                    c.FS,
		flavor:                flavor,
		clock:                 c.Clock,
		entropy:               c.Entropy,
		engines:               slices.Clone(c.Engines),
		bus:                   c.Bus,
		stream:                c.Stream,
		streamBuffer:          c.StreamBuffer,
		streamConsumerActive:  c.StreamConsumerActive,
		hooks:                 c.Hooks,
		globalLimiter:         c.GlobalLimiter,
		staticLayers:          cloneStaticLayers(c.StaticLayers),
		defaultTargetDir:      c.DefaultTargetDir,
		defaultTempDir:        c.DefaultTempDir,
		partSuffix:            partSuffix,
		progressFlushInterval: flushInterval,
		autoResumeOnBootstrap: c.AutoResumeOnBootstrap.OrElse(true),
		offlineImport:         c.OfflineImport,
		duplicatePolicy:       dupPolicy,
		acquireBuffer:         acqBuf,
	}, nil
}

func (c *Config) validateRequiredPorts() error {
	switch {
	case c.Repo == nil:
		return fmt.Errorf("%w: Repo is required", ErrInvalidConfig)
	case c.FS == nil:
		return fmt.Errorf("%w: FS is required", ErrInvalidConfig)
	case c.Clock == nil:
		return fmt.Errorf("%w: Clock is required", ErrInvalidConfig)
	case c.Entropy == nil:
		return fmt.Errorf("%w: Entropy is required", ErrInvalidConfig)
	case !c.OfflineImport && len(c.Engines) == 0:
		return fmt.Errorf("%w: at least one ProtocolEngine is required", ErrInvalidConfig)
	}
	for i, eng := range c.Engines {
		if eng == nil {
			return fmt.Errorf("%w: Engines[%d] is nil", ErrInvalidConfig, i)
		}
		if !eng.Protocol().IsValid() {
			return fmt.Errorf("%w: Engines[%d] has invalid protocol %v", ErrInvalidConfig, i, eng.Protocol())
		}
	}
	return nil
}

func (c *Config) validateStaticLayersAndPaths(flavor pathalg.LocalPathFlavor) error {
	if err := c.StaticLayers.EnvCLI.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: env/cli static layer: %w", ErrInvalidConfig, err)
	}
	if err := c.StaticLayers.YAML.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: yaml static layer: %w", ErrInvalidConfig, err)
	}
	if c.DefaultTargetDir.IsValid() && c.DefaultTargetDir.Flavor() != flavor {
		return fmt.Errorf("%w: DefaultTargetDir flavor %s does not match filesystem flavor %s",
			ErrInvalidConfig, c.DefaultTargetDir.Flavor(), flavor)
	}
	if td, ok := c.DefaultTempDir.Get(); ok {
		if !td.IsValid() || td.Flavor() != flavor {
			return fmt.Errorf("%w: DefaultTempDir is invalid or flavor mismatch", ErrInvalidConfig)
		}
	}
	return nil
}

func normalizePartSuffix(raw string, flavor pathalg.LocalPathFlavor) (string, error) {
	if raw == "" {
		raw = defaultPartSuffix
	}
	if err := pathalg.ValidatePartSuffixFor(raw, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return "", fmt.Errorf("%w: invalid PartSuffix %q: %w", ErrInvalidConfig, raw, err)
	}
	return raw, nil
}

func normalizeDuplicatePolicy(p DuplicatePolicy) (DuplicatePolicy, error) {
	if p == DuplicatePolicyInvalid {
		return DuplicateReject, nil
	}
	if !p.IsValid() {
		return DuplicatePolicyInvalid, fmt.Errorf("%w: invalid DuplicatePolicy %d", ErrInvalidConfig, uint8(p))
	}
	return p, nil
}

func cloneStaticLayers(s StaticLayers) StaticLayers {
	return StaticLayers{
		EnvCLI:         s.EnvCLI.Clone(),
		YAML:           s.YAML.Clone(),
		DomainResolver: s.DomainResolver,
	}
}

type normalizedConfig struct {
	repo                  ports.TaskRepo
	fs                    ports.ScopedRootFS
	flavor                pathalg.LocalPathFlavor
	clock                 ports.Clock
	entropy               ports.Entropy
	engines               []ports.ProtocolEngine
	bus                   *events.SystemBus
	stream                *events.OperationStream
	streamBuffer          int
	streamConsumerActive  func() bool
	hooks                 ports.HookDispatcher
	globalLimiter         *limiter.Bucket
	staticLayers          StaticLayers
	defaultTargetDir      pathalg.LocalDir
	defaultTempDir        algebraic.Option[pathalg.LocalDir]
	partSuffix            string
	progressFlushInterval time.Duration
	autoResumeOnBootstrap bool
	offlineImport         bool
	duplicatePolicy       DuplicatePolicy
	acquireBuffer         int
}

type AddURIRequest struct {
	URIs     []string
	Options  option.TaskOptionLayer
	Category algebraic.Option[task.CategoryName]
	Tags     []task.TagName
	Position algebraic.Option[int]
	InfoHash algebraic.Option[task.InfoHash]
	MetaBlob []byte
	Name     string
	Paused   bool
}

type AddTorrentRequest struct {
	MetaBlob []byte
	URIs     []string
	Options  option.TaskOptionLayer
	Category algebraic.Option[task.CategoryName]
	Tags     []task.TagName
	Position algebraic.Option[int]
	Paused   bool
}

type FileServers struct {
	Index   int
	Servers []ports.ServerInfo
}

func PaginateAria2[T any](items []T, offset, num int) []T {
	n := len(items)
	if n == 0 || num <= 0 {
		return []T{}
	}
	if offset >= 0 {
		if offset >= n {
			return []T{}
		}
		count := min(num, n-offset)
		out := make([]T, count)
		copy(out, items[offset:offset+count])
		return out
	}
	start := n + offset
	if start < 0 {
		return []T{}
	}
	count := min(num, start+1)
	out := make([]T, count)
	for i := range count {
		out[i] = items[start-i]
	}
	return out
}
