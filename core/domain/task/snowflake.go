package task

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	snowflakeTimeBits = 41
	snowflakeNodeBits = 10
	snowflakeSeqBits  = 12
	snowflakeNodeMask = (1 << snowflakeNodeBits) - 1
	snowflakeSeqMask  = (1 << snowflakeSeqBits) - 1
	snowflakeMaxMilli = (1 << snowflakeTimeBits) - 1
	snowflakeShiftMs  = snowflakeNodeBits + snowflakeSeqBits

	_ uint = 63 - (snowflakeTimeBits + snowflakeNodeBits + snowflakeSeqBits)
	_ uint = (snowflakeTimeBits + snowflakeNodeBits + snowflakeSeqBits) - 63
)

var ErrClockBeforeEpoch = errors.New("task: clock is before snowflake epoch")

var ErrClockOverflow = errors.New("task: snowflake timestamp overflow")

var ErrNilEntropy = errors.New("task: entropy source must not be nil")

func SnowflakeEpoch() time.Time {
	return time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
}

func (id TaskID) Timestamp() time.Time {
	if !id.IsValid() {
		return SnowflakeEpoch()
	}
	return SnowflakeEpoch().Add(time.Duration(int64(id)>>snowflakeShiftMs) * time.Millisecond)
}

//kakera:opaque
type TaskIDGenerator struct {
	mu     sync.Mutex
	lastMs int64
	node   int64
	seq    int64
	issued bool
}

func NewTaskIDGenerator() *TaskIDGenerator {
	return &TaskIDGenerator{}
}

func (g *TaskIDGenerator) Observe(id TaskID) {
	if g == nil || !id.IsValid() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.issued && TaskID(g.lastMs<<snowflakeShiftMs|g.node<<snowflakeSeqBits|g.seq) >= id {
		return
	}
	v := int64(id)
	g.lastMs = v >> snowflakeShiftMs
	g.node = (v >> snowflakeSeqBits) & snowflakeNodeMask
	g.seq = v & snowflakeSeqMask
	g.issued = true
}

func (g *TaskIDGenerator) Next(now time.Time, entropy io.Reader) (TaskID, error) {
	if g == nil {
		return 0, ErrInvalidTaskID
	}
	if entropy == nil {
		return 0, ErrNilEntropy
	}
	ms := now.Sub(SnowflakeEpoch()).Milliseconds()
	if now.Before(SnowflakeEpoch()) {
		return 0, fmt.Errorf("%w: %s", ErrClockBeforeEpoch, now.UTC().Format(time.RFC3339Nano))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	nextMs, node, seq := ms, g.node, int64(0)
	switch {
	case g.issued && ms <= g.lastMs && g.seq < snowflakeSeqMask:
		nextMs, seq = g.lastMs, g.seq+1
	case g.issued && ms <= g.lastMs:
		nextMs = g.lastMs + 1
	}
	if nextMs > snowflakeMaxMilli {
		return 0, ErrClockOverflow
	}
	if !g.issued || nextMs != g.lastMs {
		var buf [2]byte
		if _, err := io.ReadFull(entropy, buf[:]); err != nil {
			return 0, fmt.Errorf("task: read snowflake entropy: %w", err)
		}
		node = int64(binary.BigEndian.Uint16(buf[:])) & snowflakeNodeMask
	}
	if nextMs == 0 && node == 0 && seq == 0 {
		seq = 1
	}
	g.lastMs, g.node, g.seq, g.issued = nextMs, node, seq, true
	return TaskID(nextMs<<snowflakeShiftMs | node<<snowflakeSeqBits | seq), nil
}
