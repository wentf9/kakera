package engine

import (
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/ports"
)

const (
	DefaultBusSubscriberBuffer = 256
	DefaultStreamBuffer        = 256
)

type PeerInfo = ports.PeerInfo

type ServerInfo = ports.ServerInfo

type GlobalStat = events.GlobalStat

type GlobalRuntimeSnapshot struct {
	Options          option.GlobalOptions
	DefaultTargetDir pathalg.LocalDir
	DefaultTempDir   algebraic.Option[pathalg.LocalDir]
	DuplicatePolicy  DuplicatePolicy
}

func (s GlobalRuntimeSnapshot) Clone() GlobalRuntimeSnapshot {
	return GlobalRuntimeSnapshot{
		Options:          s.Options.Clone(),
		DefaultTargetDir: s.DefaultTargetDir,
		DefaultTempDir:   s.DefaultTempDir,
		DuplicatePolicy:  s.DuplicatePolicy,
	}
}

func (s GlobalRuntimeSnapshot) Redacted() GlobalRuntimeSnapshot {
	return GlobalRuntimeSnapshot{
		Options:          s.Options.Redacted(),
		DefaultTargetDir: s.DefaultTargetDir,
		DefaultTempDir:   s.DefaultTempDir,
		DuplicatePolicy:  s.DuplicatePolicy,
	}
}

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

func toSchedulerDuplicatePolicy(p DuplicatePolicy) (scheduler.DuplicatePolicy, error) {
	switch p {
	case DuplicatePolicyInvalid, DuplicateReject:
		return scheduler.DuplicateReject, nil
	case DuplicateSkip:
		return scheduler.DuplicateSkip, nil
	case DuplicateAllow:
		return scheduler.DuplicateAllow, nil
	default:
		return scheduler.DuplicatePolicyInvalid, fmt.Errorf("%w: invalid DuplicatePolicy %d", ErrInvalidConfig, uint8(p))
	}
}

func fromSchedulerDuplicatePolicy(p scheduler.DuplicatePolicy) DuplicatePolicy {
	switch p {
	case scheduler.DuplicateReject:
		return DuplicateReject
	case scheduler.DuplicateSkip:
		return DuplicateSkip
	case scheduler.DuplicateAllow:
		return DuplicateAllow
	case scheduler.DuplicatePolicyInvalid:
		return DuplicatePolicyInvalid
	default:
		return DuplicatePolicyInvalid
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

func toSchedulerQueueMoveOrigin(o QueueMoveOrigin) (scheduler.QueueMoveOrigin, error) {
	switch o {
	case QueueStart:
		return scheduler.QueueStart, nil
	case QueueCurrent:
		return scheduler.QueueCurrent, nil
	case QueueEnd:
		return scheduler.QueueEnd, nil
	case QueueMoveOriginInvalid:
		return scheduler.QueueMoveOriginInvalid, fmt.Errorf("%w: invalid queue move origin %v", ErrInvalidOption, o)
	default:
		return scheduler.QueueMoveOriginInvalid, fmt.Errorf("%w: invalid queue move origin %v", ErrInvalidOption, o)
	}
}

type PauseOptions struct {
	Force bool
}

type RangeStealConfig struct {
	ReadBufferSize    int
	ProgressInterval  time.Duration
	WatchdogInterval  time.Duration
	StallTimeout      time.Duration
	SlowGracePeriod   time.Duration
	MaxConnectionsCap int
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

type Config struct {
	Repo             ports.TaskRepo
	FS               ports.ScopedRootFS
	Clock            ports.Clock
	Entropy          ports.Entropy
	DefaultTargetDir pathalg.LocalDir

	RangeFetcher    ports.RangeFetcher
	DiskSinkFactory ports.DiskSinkFactory

	ExtraEngines []ports.ProtocolEngine

	Hooks ports.HookDispatcher

	GlobalOptions         algebraic.Option[option.GlobalOptions]
	DomainResolver        func(uris []string) option.DomainOptions
	DefaultTempDir        algebraic.Option[pathalg.LocalDir]
	PartSuffix            string
	ProgressFlushInterval time.Duration
	AutoResumeOnBootstrap bool
	DuplicatePolicy       DuplicatePolicy

	BusConfig        events.SystemBusConfig
	StreamConfig     events.OperationStreamConfig
	RangeStealConfig RangeStealConfig
}

type normalizedConfig struct {
	cfg            Config
	flavor         pathalg.LocalPathFlavor
	dupPolicy      scheduler.DuplicatePolicy
	busCfg         events.SystemBusConfig
	streamCfg      events.OperationStreamConfig
	extraEngines   []ports.ProtocolEngine
	useBuiltInHTTP bool
	globalOpts     option.GlobalOptions
	initialRateBps int64
}

func validateAndNormalizeConfig(cfg Config) (normalizedConfig, error) {
	flavor, err := validateRequiredPortsAndDirs(cfg)
	if err != nil {
		return normalizedConfig{}, err
	}
	useHTTP, err := validateEnginesConfig(cfg)
	if err != nil {
		return normalizedConfig{}, err
	}
	globalOpts, err := validateGlobalOptionsAndTuning(cfg)
	if err != nil {
		return normalizedConfig{}, err
	}
	dupPolicy, err := toSchedulerDuplicatePolicy(cfg.DuplicatePolicy)
	if err != nil {
		return normalizedConfig{}, err
	}
	busCfg, streamCfg, err := normalizeEventConfigs(cfg.BusConfig, cfg.StreamConfig)
	if err != nil {
		return normalizedConfig{}, err
	}
	return normalizedConfig{
		cfg:            cfg,
		flavor:         flavor,
		dupPolicy:      dupPolicy,
		busCfg:         busCfg,
		streamCfg:      streamCfg,
		extraEngines:   slices.Clone(cfg.ExtraEngines),
		useBuiltInHTTP: useHTTP,
		globalOpts:     globalOpts,
		initialRateBps: globalOpts.MaxOverallDownloadLimit.BytesPerSec(),
	}, nil
}

func validateRequiredPortsAndDirs(cfg Config) (pathalg.LocalPathFlavor, error) {
	switch {
	case cfg.Repo == nil:
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: Repo is required", ErrInvalidConfig)
	case cfg.FS == nil:
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: FS is required", ErrInvalidConfig)
	case cfg.Clock == nil:
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: Clock is required", ErrInvalidConfig)
	case cfg.Entropy == nil:
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: Entropy is required", ErrInvalidConfig)
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: filesystem returned invalid path flavor %v", ErrInvalidConfig, flavor)
	}
	if !cfg.DefaultTargetDir.IsValid() {
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: DefaultTargetDir is required", ErrInvalidConfig)
	}
	if cfg.DefaultTargetDir.Flavor() != flavor {
		return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: DefaultTargetDir flavor %s does not match filesystem flavor %s",
			ErrInvalidConfig, cfg.DefaultTargetDir.Flavor(), flavor)
	}
	if td, ok := cfg.DefaultTempDir.Get(); ok {
		if !td.IsValid() || td.Flavor() != flavor {
			return pathalg.LocalPathFlavorInvalid, fmt.Errorf("%w: DefaultTempDir is invalid or flavor mismatch", ErrInvalidConfig)
		}
	}
	return flavor, nil
}

func validateEnginesConfig(cfg Config) (bool, error) {
	hasFetcher := cfg.RangeFetcher != nil
	hasSink := cfg.DiskSinkFactory != nil
	if hasFetcher != hasSink {
		return false, fmt.Errorf("%w: RangeFetcher and DiskSinkFactory must both be provided or both omitted", ErrInvalidConfig)
	}
	if !hasFetcher && len(cfg.ExtraEngines) == 0 {
		return false, fmt.Errorf("%w: at least one protocol engine must be configured via RangeFetcher+DiskSinkFactory or ExtraEngines", ErrInvalidConfig)
	}
	for i, eng := range cfg.ExtraEngines {
		if eng == nil {
			return false, fmt.Errorf("%w: ExtraEngines[%d] is nil", ErrInvalidConfig, i)
		}
		if !eng.Protocol().IsValid() {
			return false, fmt.Errorf("%w: ExtraEngines[%d] has invalid protocol %v", ErrInvalidConfig, i, eng.Protocol())
		}
	}
	return hasFetcher, nil
}

func validateGlobalOptionsAndTuning(cfg Config) (option.GlobalOptions, error) {
	if cfg.ProgressFlushInterval < 0 {
		return option.GlobalOptions{}, fmt.Errorf("%w: negative ProgressFlushInterval %v", ErrInvalidConfig, cfg.ProgressFlushInterval)
	}
	if err := validateRangeStealConfig(cfg.RangeStealConfig); err != nil {
		return option.GlobalOptions{}, err
	}
	globalOpts := option.DefaultGlobalOptions()
	if configured, ok := cfg.GlobalOptions.Get(); ok {
		if err := configured.Validate(); err != nil {
			return option.GlobalOptions{}, fmt.Errorf("%w: global options: %w", ErrInvalidConfig, err)
		}
		globalOpts = configured.Clone()
	}
	return globalOpts, nil
}

func validateRangeStealConfig(rc RangeStealConfig) error {
	switch {
	case rc.ReadBufferSize < 0:
		return fmt.Errorf("%w: RangeStealConfig.ReadBufferSize must be >= 0", ErrInvalidConfig)
	case rc.ProgressInterval < 0:
		return fmt.Errorf("%w: RangeStealConfig.ProgressInterval must be >= 0", ErrInvalidConfig)
	case rc.WatchdogInterval < 0:
		return fmt.Errorf("%w: RangeStealConfig.WatchdogInterval must be >= 0", ErrInvalidConfig)
	case rc.StallTimeout < 0:
		return fmt.Errorf("%w: RangeStealConfig.StallTimeout must be >= 0", ErrInvalidConfig)
	case rc.SlowGracePeriod < 0:
		return fmt.Errorf("%w: RangeStealConfig.SlowGracePeriod must be >= 0", ErrInvalidConfig)
	case rc.MaxConnectionsCap < 0:
		return fmt.Errorf("%w: RangeStealConfig.MaxConnectionsCap must be >= 0", ErrInvalidConfig)
	default:
		return nil
	}
}

func normalizeEventConfigs(
	busCfg events.SystemBusConfig,
	streamCfg events.OperationStreamConfig,
) (events.SystemBusConfig, events.OperationStreamConfig, error) {
	if busCfg.DefaultSubscriberBuffer < 0 || busCfg.MaxSubscribers < 0 {
		return events.SystemBusConfig{}, events.OperationStreamConfig{}, fmt.Errorf("%w: invalid BusConfig", ErrInvalidConfig)
	}
	if busCfg.DefaultSubscriberBuffer == 0 {
		busCfg.DefaultSubscriberBuffer = DefaultBusSubscriberBuffer
	}
	if streamCfg.Buffer < 0 || streamCfg.MaxCoalesceKeys < 0 {
		return events.SystemBusConfig{}, events.OperationStreamConfig{}, fmt.Errorf("%w: invalid StreamConfig", ErrInvalidConfig)
	}
	if streamCfg.Buffer == 0 {
		streamCfg.Buffer = DefaultStreamBuffer
	}
	return busCfg, streamCfg, nil
}
