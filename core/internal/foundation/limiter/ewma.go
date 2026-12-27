package limiter

import (
	"math"
	"sync"
	"time"
)

//kakera:opaque
//kakera:failclosed
type EWMA struct {
	mu           sync.RWMutex
	clk          Clock
	window       time.Duration
	last         time.Time
	decayedBytes float64
	initialized  bool
}

func NewEWMA(clk Clock, window time.Duration) *EWMA {
	if clk == nil || window <= 0 {
		return &EWMA{}
	}
	return &EWMA{
		clk:         clk,
		window:      window,
		last:        clk.Now(),
		initialized: true,
	}
}

func (e *EWMA) IsValid() bool {
	return e != nil && e.initialized
}

func (e *EWMA) Add(bytes int64) {
	if e == nil || !e.initialized || bytes <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.clk.Now()
	if dt := now.Sub(e.last); dt > 0 {
		e.decayedBytes *= math.Exp(-dt.Seconds() / e.window.Seconds())
		e.last = now
	}
	e.decayedBytes += float64(bytes)
}

func (e *EWMA) Rate() int64 {
	if e == nil || !e.initialized {
		return 0
	}
	e.mu.RLock()
	now := e.clk.Now()
	s := e.decayedBytes
	dt := now.Sub(e.last)
	winSec := e.window.Seconds()
	e.mu.RUnlock()

	if s <= 0 {
		return 0
	}
	if dt > 0 {
		s *= math.Exp(-dt.Seconds() / winSec)
	}
	est := s / winSec
	if math.IsNaN(est) || est < 0.5 {
		return 0
	}
	if math.IsInf(est, 1) || est >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(math.Round(est))
}

func (e *EWMA) Reset() {
	if e == nil || !e.initialized {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	e.decayedBytes = 0
	e.last = e.clk.Now()
}
