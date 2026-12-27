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
type QueueMoveOrigin uint8

const (
	QueueMoveOriginInvalid QueueMoveOrigin = iota
	QueueStart
	QueueCurrent
	QueueEnd
)

func (o QueueMoveOrigin) IsValid() bool {
	switch o {
	case QueueStart, QueueCurrent, QueueEnd:
		return true
	default:
		return false
	}
}

func (o QueueMoveOrigin) String() string {
	switch o {
	case QueueStart:
		return "start"
	case QueueCurrent:
		return "current"
	case QueueEnd:
		return "end"
	default:
		return "invalid"
	}
}

type GlobalRuntimeSnapshot struct {
	Options          option.GlobalOptions
	DefaultTargetDir pathalg.LocalDir
	DefaultTempDir   algebraic.Option[pathalg.LocalDir]
	DuplicatePolicy  DuplicatePolicy
}

func (g GlobalRuntimeSnapshot) Clone() GlobalRuntimeSnapshot {
	return GlobalRuntimeSnapshot{
		Options:          g.Options.Clone(),
		DefaultTargetDir: g.DefaultTargetDir,
		DefaultTempDir:   g.DefaultTempDir,
		DuplicatePolicy:  g.DuplicatePolicy,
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

	GlobalOptions    algebraic.Option[option.GlobalOptions]
	DomainResolver   func(uris []string) option.DomainOptions
	DefaultTargetDir pathalg.LocalDir
	DefaultTempDir   algebraic.Option[pathalg.LocalDir]
	PartSuffix       string

	ProgressFlushInterval time.Duration
	AutoResumeOnBootstrap algebraic.Option[bool]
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
	globalOpts, err := c.validateGlobalOptionsAndPaths(flavor)
	if err != nil {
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
		globalOpts:            globalOpts,
		domainResolver:        c.DomainResolver,
		defaultTargetDir:      c.DefaultTargetDir,
		defaultTempDir:        c.DefaultTempDir,
		partSuffix:            partSuffix,
		progressFlushInterval: flushInterval,
		autoResumeOnBootstrap: c.AutoResumeOnBootstrap.OrElse(true),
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
	case len(c.Engines) == 0:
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

func (c *Config) validateGlobalOptionsAndPaths(flavor pathalg.LocalPathFlavor) (option.GlobalOptions, error) {
	globalOpts := option.DefaultGlobalOptions()
	if configured, ok := c.GlobalOptions.Get(); ok {
		if err := configured.Validate(); err != nil {
			return option.GlobalOptions{}, fmt.Errorf("%w: global options: %w", ErrInvalidConfig, err)
		}
		globalOpts = configured.Clone()
	}
	if c.DefaultTargetDir.IsValid() && c.DefaultTargetDir.Flavor() != flavor {
		return option.GlobalOptions{}, fmt.Errorf("%w: DefaultTargetDir flavor %s does not match filesystem flavor %s",
			ErrInvalidConfig, c.DefaultTargetDir.Flavor(), flavor)
	}
	if td, ok := c.DefaultTempDir.Get(); ok {
		if !td.IsValid() || td.Flavor() != flavor {
			return option.GlobalOptions{}, fmt.Errorf("%w: DefaultTempDir is invalid or flavor mismatch", ErrInvalidConfig)
		}
	}
	return globalOpts, nil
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
	globalOpts            option.GlobalOptions
	domainResolver        func(uris []string) option.DomainOptions
	defaultTargetDir      pathalg.LocalDir
	defaultTempDir        algebraic.Option[pathalg.LocalDir]
	partSuffix            string
	progressFlushInterval time.Duration
	autoResumeOnBootstrap bool
	duplicatePolicy       DuplicatePolicy
	acquireBuffer         int
}

type AddURIRequest struct {
	URIs     []string
	Options  option.TaskOptions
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
	Options  option.TaskOptions
	Category algebraic.Option[task.CategoryName]
	Tags     []task.TagName
	Position algebraic.Option[int]
	Paused   bool
}
