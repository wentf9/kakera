package disk

import (
	"sync/atomic"
	"time"
)

const diskLatencyBucketCount = 12

type DiskMetricsSnapshot struct {
	WritesTotal                uint64
	BytesWrittenTotal          uint64
	WriteErrorsTotal           uint64
	WriteLatencySumSeconds     float64
	LatencyBucketBoundsSeconds []float64
	LatencyBucketCounts        []uint64
	BufferInFlightBytes        int64
	BufferPeakBytes            int64
	BufferLimitBytes           int64
	BufferWaiters              int64
}

type diskMetrics struct {
	writesTotal     atomic.Uint64
	bytesWritten    atomic.Uint64
	writeErrors     atomic.Uint64
	latencySumNanos atomic.Uint64
	buckets         [diskLatencyBucketCount]atomic.Uint64
}

func (m *diskMetrics) observeWrite(dur time.Duration, writtenBytes int, failed bool) {
	ns := dur.Nanoseconds()
	if ns < 0 {
		ns = 0
	}
	m.latencySumNanos.Add(uint64(ns))
	if idx := latencyBucketIndex(ns); idx < diskLatencyBucketCount {
		m.buckets[idx].Add(1)
	}
	if writtenBytes > 0 {
		m.bytesWritten.Add(uint64(writtenBytes))
	}
	if failed {
		m.writeErrors.Add(1)
	}
	m.writesTotal.Add(1)
}

func (m *diskMetrics) snapshot(budget *GlobalBufferBudget) DiskMetricsSnapshot {
	counts := make([]uint64, diskLatencyBucketCount)
	var cumulative uint64
	for i := range diskLatencyBucketCount {
		cumulative += m.buckets[i].Load()
		counts[i] = cumulative
	}
	writesTotal := max(m.writesTotal.Load(), cumulative)
	snap := DiskMetricsSnapshot{
		WritesTotal:                writesTotal,
		BytesWrittenTotal:          m.bytesWritten.Load(),
		WriteErrorsTotal:           m.writeErrors.Load(),
		WriteLatencySumSeconds:     float64(m.latencySumNanos.Load()) / float64(time.Second),
		LatencyBucketBoundsSeconds: diskLatencyBoundsSeconds(),
		LatencyBucketCounts:        counts,
	}
	if budget != nil && budget.IsValid() {
		snap.BufferInFlightBytes = budget.InFlight()
		snap.BufferPeakBytes = budget.PeakInFlight()
		snap.BufferLimitBytes = budget.Limit()
		snap.BufferWaiters = budget.WaiterCount()
	}
	return snap
}

func diskLatencyBoundsSeconds() []float64 {
	return []float64{
		0.0005,
		0.001,
		0.0025,
		0.005,
		0.01,
		0.025,
		0.05,
		0.1,
		0.25,
		0.5,
		1.0,
		2.5,
	}
}

func latencyBucketIndex(ns int64) int {
	switch {
	case ns <= 500_000:
		return 0
	case ns <= 1_000_000:
		return 1
	case ns <= 2_500_000:
		return 2
	case ns <= 5_000_000:
		return 3
	case ns <= 10_000_000:
		return 4
	case ns <= 25_000_000:
		return 5
	case ns <= 50_000_000:
		return 6
	case ns <= 100_000_000:
		return 7
	case ns <= 250_000_000:
		return 8
	case ns <= 500_000_000:
		return 9
	case ns <= 1_000_000_000:
		return 10
	case ns <= 2_500_000_000:
		return 11
	default:
		return diskLatencyBucketCount
	}
}
