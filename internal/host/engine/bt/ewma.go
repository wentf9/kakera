package bt

import (
	"math"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultSpeedWindow   = 3 * time.Second
	minSpeedWarmupFloor  = 500 * time.Millisecond
	idleZeroWindowFactor = 5
)

//kakera:opaque
//kakera:failclosed
type ewmaMeter struct {
	mu           sync.RWMutex
	window       time.Duration
	startedAt    time.Time
	lastAt       time.Time
	decayedBytes float64
	hasData      bool
	initialized  bool
}

func newEWMAMeter(clk ports.Clock, window time.Duration) *ewmaMeter {
	if clk == nil || window <= 0 {
		return &ewmaMeter{}
	}
	return newEWMAMeterAt(clk.Now(), window)
}

func newEWMAMeterAt(now time.Time, window time.Duration) *ewmaMeter {
	if window <= 0 {
		return &ewmaMeter{}
	}
	return &ewmaMeter{
		window:      window,
		startedAt:   now,
		lastAt:      now,
		initialized: true,
	}
}

func (e *ewmaMeter) IsValid() bool {
	return e != nil && e.initialized
}

func (e *ewmaMeter) AddAt(now time.Time, bytes int64) {
	if !e.IsValid() || bytes <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if !e.hasData {
		e.startedAt = now
		e.lastAt = now
		e.decayedBytes = float64(bytes)
		e.hasData = true
		return
	}
	if dt := now.Sub(e.lastAt); dt > 0 {
		e.decayedBytes *= math.Exp(-dt.Seconds() / e.window.Seconds())
		e.lastAt = now
	}
	e.decayedBytes += float64(bytes)
}

func (e *ewmaMeter) Reset() {
	if !e.IsValid() {
		return
	}
	e.mu.Lock()
	e.decayedBytes = 0
	e.hasData = false
	e.mu.Unlock()
}

func (e *ewmaMeter) RateAt(now time.Time) int64 {
	if !e.IsValid() {
		return 0
	}
	e.mu.RLock()
	hasData := e.hasData
	s := e.decayedBytes
	startedAt := e.startedAt
	lastAt := e.lastAt
	win := e.window
	e.mu.RUnlock()

	if !hasData || s <= 0 {
		return 0
	}
	winSec := win.Seconds()
	if dt := now.Sub(lastAt); dt > 0 {
		if dt >= win*idleZeroWindowFactor {
			return 0
		}
		s *= math.Exp(-dt.Seconds() / winSec)
	}
	age := max(now.Sub(startedAt), minSpeedWarmupFloor)
	effWin := winSec * (1 - math.Exp(-age.Seconds()/winSec))
	if effWin <= 0 {
		return 0
	}
	est := s / effWin
	if math.IsNaN(est) || est < 0.5 {
		return 0
	}
	if math.IsInf(est, 1) || est >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(math.Round(est))
}
