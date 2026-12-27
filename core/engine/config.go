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

type FileServers struct {
	Index   int
	Servers []ServerInfo
}

type GlobalStat = events.GlobalStat

type GlobalOptionsSnapshot struct {
	Global   option.EffectiveGlobalOptions
	Defaults option.EffectiveTaskOptions
}

func (s GlobalOptionsSnapshot) Clone() GlobalOptionsSnapshot {
	return GlobalOptionsSnapshot{
		Global:   s.Global,
		Defaults: s.Defaults.Clone(),
	}
}

func (s GlobalOptionsSnapshot) Redacted() GlobalOptionsSnapshot {
	return GlobalOptionsSnapshot{
		Global:   s.Global.Redacted(),
		Defaults: s.Defaults.Redacted(),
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

func toSchedulerPositionHow(h PositionHow) (scheduler.PositionHow, error) {
	switch h {
	case PositionSet:
		return scheduler.PositionSet, nil
	case PositionCur:
		return scheduler.PositionCur, nil
	case PositionEnd:
		return scheduler.PositionEnd, nil
	default:
		return scheduler.PositionHowInvalid, fmt.Errorf("%w: invalid position mode %v", ErrInvalidOption, h)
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

	StaticLayers          StaticLayers
	DefaultTempDir        algebraic.Option[pathalg.LocalDir]
	PartSuffix            string
	ProgressFlushInterval time.Duration
	AutoResumeOnBootstrap bool
	OfflineImport         bool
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
	staticLayers   scheduler.StaticLayers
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
	effGlobal, err := validateStaticAndTuning(cfg)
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
		staticLayers: scheduler.StaticLayers{
			EnvCLI:         cfg.StaticLayers.EnvCLI.Clone(),
			YAML:           cfg.StaticLayers.YAML.Clone(),
			DomainResolver: cfg.StaticLayers.DomainResolver,
		},
		initialRateBps: effGlobal.MaxOverallDownloadLimit.BytesPerSec(),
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
	if !cfg.OfflineImport && !hasFetcher && len(cfg.ExtraEngines) == 0 {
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

func validateStaticAndTuning(cfg Config) (option.EffectiveGlobalOptions, error) {
	if cfg.ProgressFlushInterval < 0 {
		return option.EffectiveGlobalOptions{}, fmt.Errorf("%w: negative ProgressFlushInterval %v", ErrInvalidConfig, cfg.ProgressFlushInterval)
	}
	if err := validateRangeStealConfig(cfg.RangeStealConfig); err != nil {
		return option.EffectiveGlobalOptions{}, err
	}
	if err := cfg.StaticLayers.EnvCLI.ValidateGlobalScope(); err != nil {
		return option.EffectiveGlobalOptions{}, fmt.Errorf("%w: env/cli static layer: %w", ErrInvalidConfig, err)
	}
	if err := cfg.StaticLayers.YAML.ValidateGlobalScope(); err != nil {
		return option.EffectiveGlobalOptions{}, fmt.Errorf("%w: yaml static layer: %w", ErrInvalidConfig, err)
	}
	effGlobal, err := option.ResolveEffectiveGlobalOptions(
		option.GlobalOptionLayer{},
		cfg.StaticLayers.EnvCLI,
		cfg.StaticLayers.YAML,
	)
	if err != nil {
		return option.EffectiveGlobalOptions{}, fmt.Errorf("%w: static global options: %w", ErrInvalidConfig, err)
	}
	return effGlobal, nil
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
