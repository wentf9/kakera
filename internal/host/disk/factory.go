package disk

import (
	"context"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.DiskSinkFactory  = (*SinkFactory)(nil)
	_ ports.DiskSink         = (*BufferedFileSink)(nil)
	_ ports.ReadableDiskSink = (*BufferedFileSink)(nil)
)

const (
	DefaultFlushTimeout  = 500 * time.Millisecond
	DefaultFilePerm      = fs.FileMode(0o644)
	DefaultDirPerm       = fs.FileMode(0o755)
	minQueueDepth        = 4
	maxDefaultQueueDepth = 4096
	maxPendingStreams    = 64
)

type FactoryConfig struct {
	FS           ports.ScopedRootFS
	Clock        ports.Clock
	Budget       *GlobalBufferBudget
	BlockSize    int
	FlushTimeout time.Duration
	QueueDepth   int
	FilePerm     fs.FileMode
}

//kakera:opaque
//kakera:failclosed
type SinkFactory struct {
	initialized      bool
	fs               ports.ScopedRootFS
	clock            ports.Clock
	budget           *GlobalBufferBudget
	flavor           pathalg.LocalPathFlavor
	flushTimeout     time.Duration
	customQueueDepth bool
	filePerm         fs.FileMode
	activeSinks      atomic.Int64
	metrics          diskMetrics

	cfgMu            sync.RWMutex
	pool             *BlockPool
	blockSize        int
	queueDepth       int
	activeBlockSizes map[int]int
}

func NewSinkFactory(cfg FactoryConfig) (*SinkFactory, error) {
	norm, flavor, budget, pool, err := validateFactoryConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &SinkFactory{
		initialized:      true,
		fs:               norm.FS,
		clock:            norm.Clock,
		budget:           budget,
		flavor:           flavor,
		flushTimeout:     norm.FlushTimeout,
		customQueueDepth: cfg.QueueDepth > 0,
		filePerm:         norm.FilePerm,
		pool:             pool,
		blockSize:        norm.BlockSize,
		queueDepth:       norm.QueueDepth,
		activeBlockSizes: make(map[int]int),
	}, nil
}

func (f *SinkFactory) IsValid() bool {
	return f != nil && f.initialized
}

func (f *SinkFactory) Budget() *GlobalBufferBudget {
	if !f.IsValid() {
		return nil
	}
	return f.budget
}

func (f *SinkFactory) BlockSize() int {
	if !f.IsValid() {
		return 0
	}
	f.cfgMu.RLock()
	size := f.blockSize
	f.cfgMu.RUnlock()
	return size
}

func (f *SinkFactory) QueueDepth() int {
	if !f.IsValid() {
		return 0
	}
	f.cfgMu.RLock()
	depth := f.queueDepth
	f.cfgMu.RUnlock()
	return depth
}

func (f *SinkFactory) MaxActiveBlockSize() int {
	if !f.IsValid() {
		return 0
	}
	f.cfgMu.RLock()
	maxSize := f.maxActiveBlockSizeLocked()
	f.cfgMu.RUnlock()
	return maxSize
}

func (f *SinkFactory) Reconfigure(budgetBytes int64, blockSize int) error {
	if !f.IsValid() {
		return fmt.Errorf("%w: SinkFactory is not initialized", ports.ErrInvalidArgument)
	}
	if budgetBytes <= 0 {
		return fmt.Errorf("%w: budgetBytes must be > 0, got %d", ports.ErrInvalidArgument, budgetBytes)
	}
	if blockSize <= 0 {
		return fmt.Errorf("%w: blockSize must be > 0, got %d", ports.ErrInvalidArgument, blockSize)
	}
	if int64(blockSize) > budgetBytes {
		return fmt.Errorf("%w: blockSize (%d) exceeds budgetBytes (%d)", ports.ErrInvalidArgument, blockSize, budgetBytes)
	}

	f.cfgMu.Lock()
	if maxActive := f.maxActiveBlockSizeLocked(); int64(maxActive) > budgetBytes {
		f.cfgMu.Unlock()
		return fmt.Errorf("%w: budgetBytes (%d) is below max active sink blockSize (%d)",
			ports.ErrInvalidArgument, budgetBytes, maxActive)
	}
	nextPool := f.pool
	if blockSize != f.blockSize {
		pool, err := NewBlockPool(blockSize)
		if err != nil {
			f.cfgMu.Unlock()
			return err
		}
		nextPool = pool
	}
	flushers, err := f.budget.setLimit(budgetBytes)
	if err != nil {
		f.cfgMu.Unlock()
		return err
	}
	f.blockSize = blockSize
	f.pool = nextPool
	if !f.customQueueDepth {
		f.queueDepth = defaultQueueDepth(budgetBytes, blockSize)
	}
	f.cfgMu.Unlock()

	triggerPressureFlushers(flushers)
	return nil
}

func (f *SinkFactory) ActiveSinkCount() int64 {
	if !f.IsValid() {
		return 0
	}
	return f.activeSinks.Load()
}

func (f *SinkFactory) MetricsSnapshot() DiskMetricsSnapshot {
	if !f.IsValid() {
		return DiskMetricsSnapshot{
			LatencyBucketBoundsSeconds: diskLatencyBoundsSeconds(),
			LatencyBucketCounts:        make([]uint64, diskLatencyBucketCount),
		}
	}
	return f.metrics.snapshot(f.budget)
}

func (f *SinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	return f.OpenBufferedSink(ctx, cfg)
}

func (f *SinkFactory) OpenBufferedSink(ctx context.Context, cfg ports.DiskSinkConfig) (*BufferedFileSink, error) {
	if err := f.validateOpenArgs(ctx, cfg); err != nil {
		return nil, err
	}
	if err := f.fs.EnsureRoot(cfg.Dir, DefaultDirPerm); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raf, err := f.fs.OpenRandomAccess(cfg.Dir, cfg.Dest, f.filePerm)
	if err != nil {
		return nil, err
	}
	if cfg.Preallocate && cfg.TotalLength > 0 {
		if err := raf.Preallocate(cfg.TotalLength); err != nil {
			_ = raf.Close()
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		_ = raf.Close()
		return nil, err
	}
	return f.startSink(raf, cfg.OnAckFlushed)
}

func (f *SinkFactory) startSink(raf ports.RandomAccessFile, onAck ports.AckFlushedFunc) (*BufferedFileSink, error) {
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = raf.Close()
		return nil, err
	}
	blockSize, pool, queueDepth, budgetLimit := f.acquireSinkConfig()
	maxPending := computeMaxPending(budgetLimit, blockSize)
	sink := &BufferedFileSink{
		initialized:     true,
		factory:         f,
		file:            raf,
		budget:          f.budget,
		pool:            pool,
		clock:           f.clock,
		blockSize:       blockSize,
		flushTimeout:    f.flushTimeout,
		queueDepth:      queueDepth,
		maxPending:      maxPending,
		onAckFlushed:    onAck,
		nursery:         nursery,
		writerWakeCh:    make(chan struct{}, 1),
		flushNowCh:      make(chan struct{}, 1),
		pendingAddedCh:  make(chan struct{}, 1),
		abortCh:         make(chan struct{}),
		closeFinishedCh: make(chan struct{}),
		pending:         make([]pendingEntry, 0, maxPending),
		ready:           newReadyRing(queueDepth),
		queueSpaceCh:    make(chan struct{}),
	}
	sink.flusherID = f.budget.registerFlusher(sink.triggerFlush)
	if err := nursery.Go(sink.writerLoop); err != nil {
		f.budget.unregisterFlusher(sink.flusherID)
		f.recordSinkClosed(blockSize)
		_ = nursery.Close()
		_ = raf.Close()
		return nil, err
	}
	f.activeSinks.Add(1)
	return sink, nil
}

func (f *SinkFactory) acquireSinkConfig() (blockSize int, pool *BlockPool, queueDepth int, budgetLimit int64) {
	f.cfgMu.Lock()
	blockSize = f.blockSize
	pool = f.pool
	queueDepth = f.queueDepth
	budgetLimit = f.budget.Limit()
	f.activeBlockSizes[blockSize]++
	f.cfgMu.Unlock()
	return blockSize, pool, queueDepth, budgetLimit
}

func (f *SinkFactory) recordSinkClosed(blockSize int) {
	if !f.IsValid() {
		return
	}
	f.cfgMu.Lock()
	if count := f.activeBlockSizes[blockSize]; count <= 1 {
		delete(f.activeBlockSizes, blockSize)
	} else {
		f.activeBlockSizes[blockSize] = count - 1
	}
	f.cfgMu.Unlock()
}

func (f *SinkFactory) maxActiveBlockSizeLocked() int {
	maxSize := 0
	for size, count := range f.activeBlockSizes {
		if count > 0 && size > maxSize {
			maxSize = size
		}
	}
	return maxSize
}

func validateFactoryConfig(
	cfg FactoryConfig,
) (FactoryConfig, pathalg.LocalPathFlavor, *GlobalBufferBudget, *BlockPool, error) {
	if cfg.FS == nil {
		return FactoryConfig{}, pathalg.LocalPathFlavorInvalid, nil, nil,
			fmt.Errorf("%w: ScopedRootFS is required", ports.ErrInvalidArgument)
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return FactoryConfig{}, pathalg.LocalPathFlavorInvalid, nil, nil,
			fmt.Errorf("%w: filesystem has invalid path flavor %v", ports.ErrInvalidArgument, flavor)
	}
	budget, err := resolveBudget(cfg.Budget)
	if err != nil {
		return FactoryConfig{}, pathalg.LocalPathFlavorInvalid, nil, nil, err
	}
	if err := validateFactoryLimits(cfg); err != nil {
		return FactoryConfig{}, pathalg.LocalPathFlavorInvalid, nil, nil, err
	}
	norm := normalizeFactoryConfig(cfg, budget.Limit())
	pool, err := NewBlockPool(norm.BlockSize)
	if err != nil {
		return FactoryConfig{}, pathalg.LocalPathFlavorInvalid, nil, nil, err
	}
	return norm, flavor, budget, pool, nil
}

func resolveBudget(budget *GlobalBufferBudget) (*GlobalBufferBudget, error) {
	if budget == nil {
		return NewGlobalBufferBudget(DefaultGlobalBufferBudgetBytes)
	}
	if !budget.IsValid() {
		return nil, fmt.Errorf("%w: GlobalBufferBudget is not initialized", ports.ErrInvalidArgument)
	}
	return budget, nil
}

func validateFactoryLimits(cfg FactoryConfig) error {
	switch {
	case cfg.BlockSize < 0:
		return fmt.Errorf("%w: BlockSize must be >= 0, got %d", ports.ErrInvalidArgument, cfg.BlockSize)
	case cfg.FlushTimeout < 0:
		return fmt.Errorf("%w: FlushTimeout must be >= 0, got %v", ports.ErrInvalidArgument, cfg.FlushTimeout)
	case cfg.QueueDepth < 0:
		return fmt.Errorf("%w: QueueDepth must be >= 0, got %d", ports.ErrInvalidArgument, cfg.QueueDepth)
	default:
		return nil
	}
}

func normalizeFactoryConfig(cfg FactoryConfig, budgetLimit int64) FactoryConfig {
	if cfg.BlockSize == 0 {
		cfg.BlockSize = DefaultBlockSize
	}
	if int64(cfg.BlockSize) > budgetLimit {
		cfg.BlockSize = int(budgetLimit)
	}
	if cfg.FlushTimeout == 0 {
		cfg.FlushTimeout = DefaultFlushTimeout
	}
	if cfg.QueueDepth == 0 {
		cfg.QueueDepth = defaultQueueDepth(budgetLimit, cfg.BlockSize)
	}
	if p := cfg.FilePerm.Perm(); p != 0 {
		cfg.FilePerm = p
	} else {
		cfg.FilePerm = DefaultFilePerm
	}
	return cfg
}

func defaultQueueDepth(budgetLimit int64, blockSize int) int {
	blocks := budgetLimit / int64(blockSize)
	return int(min(max(int64(minQueueDepth), blocks), int64(maxDefaultQueueDepth)))
}

func computeMaxPending(budgetLimit int64, blockSize int) int {
	blocks := budgetLimit / int64(blockSize)
	return int(min(int64(maxPendingStreams), max(1, blocks/2)))
}

func (f *SinkFactory) validateOpenArgs(ctx context.Context, cfg ports.DiskSinkConfig) error {
	if !f.IsValid() {
		return fmt.Errorf("%w: SinkFactory is not initialized", ports.ErrInvalidArgument)
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !cfg.Dir.IsValid() || !cfg.Dest.IsValid() {
		return fmt.Errorf("%w: valid Dir and Dest are required", ports.ErrInvalidArgument)
	}
	if cfg.Dir.Flavor() != f.flavor || cfg.Dest.Flavor() != f.flavor {
		return fmt.Errorf("%w: path flavor mismatch (fs=%s, dir=%s, dest=%s)",
			ports.ErrFlavorMismatch, f.flavor, cfg.Dir.Flavor(), cfg.Dest.Flavor())
	}
	if cfg.TotalLength < task.UnknownLength {
		return fmt.Errorf("%w: invalid TotalLength %d", ports.ErrInvalidArgument, cfg.TotalLength)
	}
	return nil
}
