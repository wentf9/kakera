package sys

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const (
	minutesPerDay     = 24 * 60
	daysPerWeek       = 7
	scheduleLookahead = 8
)

type RateScheduleWindow struct {
	Days        []time.Weekday
	StartMinute int
	EndMinute   int
	Limit       option.ByteRate
}

func (w RateScheduleWindow) Validate() error {
	_, err := compileScheduleWindow(w)
	return err
}

func (w RateScheduleWindow) Matches(at time.Time) bool {
	if w.StartMinute < 0 || w.StartMinute >= minutesPerDay ||
		w.EndMinute < 0 || w.EndMinute > minutesPerDay ||
		w.StartMinute == w.EndMinute {
		return false
	}
	var mask [daysPerWeek]bool
	if len(w.Days) == 0 {
		for i := range mask {
			mask[i] = true
		}
	} else {
		for _, d := range w.Days {
			if d < time.Sunday || d > time.Saturday {
				return false
			}
			mask[d] = true
		}
	}
	compiled := compiledScheduleWindow{
		dayMask:              mask,
		startMinuteInclusive: w.StartMinute,
		endMinuteExclusive:   w.EndMinute,
		limit:                w.Limit,
	}
	return compiled.matches(at)
}

type compiledScheduleWindow struct {
	dayMask              [daysPerWeek]bool
	startMinuteInclusive int
	endMinuteExclusive   int
	limit                option.ByteRate
}

func (w compiledScheduleWindow) isOvernightWrap() bool {
	return w.startMinuteInclusive > w.endMinuteExclusive
}

func compileScheduleWindow(w RateScheduleWindow) (compiledScheduleWindow, error) {
	if w.StartMinute < 0 || w.StartMinute >= minutesPerDay {
		return compiledScheduleWindow{}, fmt.Errorf("%w: StartMinute %d out of range [0, 1439]", ErrInvalidSchedule, w.StartMinute)
	}
	if w.EndMinute < 0 || w.EndMinute > minutesPerDay {
		return compiledScheduleWindow{}, fmt.Errorf("%w: EndMinute %d out of range [0, 1440]", ErrInvalidSchedule, w.EndMinute)
	}
	if w.StartMinute == w.EndMinute {
		return compiledScheduleWindow{}, fmt.Errorf("%w: StartMinute and EndMinute must not be equal (%d)", ErrInvalidSchedule, w.StartMinute)
	}
	var mask [daysPerWeek]bool
	if len(w.Days) == 0 {
		for i := range mask {
			mask[i] = true
		}
	} else {
		for _, d := range w.Days {
			if d < time.Sunday || d > time.Saturday {
				return compiledScheduleWindow{}, fmt.Errorf("%w: invalid weekday %d", ErrInvalidSchedule, d)
			}
			mask[d] = true
		}
	}
	return compiledScheduleWindow{
		dayMask:              mask,
		startMinuteInclusive: w.StartMinute,
		endMinuteExclusive:   w.EndMinute,
		limit:                w.Limit,
	}, nil
}

func (w compiledScheduleWindow) matches(at time.Time) bool {
	wd := at.Weekday()
	minOfDay := at.Hour()*60 + at.Minute()
	if !w.isOvernightWrap() {
		return w.dayMask[wd] && minOfDay >= w.startMinuteInclusive && minOfDay < w.endMinuteExclusive
	}
	if w.dayMask[wd] && minOfDay >= w.startMinuteInclusive {
		return true
	}
	prev := (wd + daysPerWeek - 1) % daysPerWeek
	return w.endMinuteExclusive > 0 && w.dayMask[prev] && minOfDay < w.endMinuteExclusive
}

type RateScheduleConfig struct {
	Clock        ports.Clock
	Windows      []RateScheduleWindow
	DefaultLimit option.ByteRate
	OnChange     func(ctx context.Context, limit option.ByteRate) error
	Logger       *slog.Logger
}

//kakera:opaque
//kakera:failclosed
type RateScheduleController struct {
	mu           sync.Mutex
	valid        bool
	starting     bool
	started      bool
	closed       bool
	clock        ports.Clock
	windows      []compiledScheduleWindow
	boundaryMins []int
	defaultLimit option.ByteRate
	onChange     func(ctx context.Context, limit option.ByteRate) error
	logger       *slog.Logger
	nursery      *conc.Nursery
	currentLimit option.ByteRate
	hasCurrent   bool
}

func NewRateScheduleController(cfg RateScheduleConfig) (*RateScheduleController, error) {
	if cfg.Clock == nil {
		return nil, fmt.Errorf("%w: Clock is required", ErrInvalidSchedule)
	}
	if cfg.OnChange == nil {
		return nil, fmt.Errorf("%w: OnChange callback is required", ErrInvalidSchedule)
	}
	compiled := make([]compiledScheduleWindow, len(cfg.Windows))
	for i, w := range cfg.Windows {
		cw, err := compileScheduleWindow(w)
		if err != nil {
			return nil, fmt.Errorf("window[%d]: %w", i, err)
		}
		compiled[i] = cw
	}
	return &RateScheduleController{
		valid:        true,
		clock:        cfg.Clock,
		windows:      compiled,
		boundaryMins: collectBoundaryMinutes(compiled),
		defaultLimit: cfg.DefaultLimit,
		onChange:     cfg.OnChange,
		logger:       cfg.Logger,
	}, nil
}

func (c *RateScheduleController) IsValid() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid && !c.closed
}

func (c *RateScheduleController) Evaluate(at time.Time) option.ByteRate {
	if !c.IsValid() {
		return option.UnlimitedByteRate()
	}
	return c.evaluateAt(at)
}

func (c *RateScheduleController) CurrentLimit() (option.ByteRate, bool) {
	if c == nil {
		return option.UnlimitedByteRate(), false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasCurrent {
		return option.UnlimitedByteRate(), false
	}
	return c.currentLimit, true
}

func (c *RateScheduleController) Start(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return ErrSchedulerClosed
	}

	if err := c.beginStart(); err != nil {
		return err
	}

	now := c.clock.Now()
	initial := c.evaluateAt(now)
	if err := c.onChange(ctx, initial); err != nil {
		c.abortStart()
		return err
	}

	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		c.abortStart()
		return err
	}

	var initialTimer ports.Timer
	if nextAt, hasNext := c.nextChangeAfter(now, initial); hasNext {
		initialTimer = c.clock.NewTimer(positiveDuration(nextAt.Sub(now)))
	}

	if err := c.commitStart(nursery, initial, initialTimer); err != nil {
		if initialTimer != nil {
			initialTimer.Stop()
		}
		_ = nursery.Close()
		return err
	}
	return nil
}

func (c *RateScheduleController) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		nursery := c.nursery
		c.mu.Unlock()
		if nursery != nil {
			_ = nursery.Close()
		}
		return nil
	}
	c.closed = true
	c.valid = false
	nursery := c.nursery
	c.mu.Unlock()

	if nursery != nil {
		_ = nursery.Close()
	}
	return nil
}

func (c *RateScheduleController) beginStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		return ErrSchedulerClosed
	}
	if c.started || c.starting {
		return ErrSchedulerStarted
	}
	c.starting = true
	return nil
}

func (c *RateScheduleController) abortStart() {
	c.mu.Lock()
	c.starting = false
	c.mu.Unlock()
}

func (c *RateScheduleController) commitStart(
	nursery *conc.Nursery,
	initial option.ByteRate,
	initialTimer ports.Timer,
) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.valid {
		c.starting = false
		return ErrSchedulerClosed
	}
	c.currentLimit = initial
	c.hasCurrent = true
	c.nursery = nursery
	c.started = true
	c.starting = false

	if err := nursery.Go(func(runCtx context.Context) error {
		c.runLoop(runCtx, initial, initialTimer)
		return nil
	}); err != nil {
		c.started = false
		c.nursery = nil
		return err
	}
	return nil
}

func (c *RateScheduleController) runLoop(
	runCtx context.Context,
	lastApplied option.ByteRate,
	timer ports.Timer,
) {
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		if timer == nil {
			<-runCtx.Done()
			return
		}
		select {
		case <-runCtx.Done():
			return
		case <-timer.C():
		}

		now := c.clock.Now()
		nextLimit := c.evaluateAt(now)

		if nextAt, hasNext := c.nextWakeAfter(now, nextLimit, lastApplied); hasNext {
			timer.Reset(positiveDuration(nextAt.Sub(now)))
		} else {
			timer.Stop()
			timer = nil
		}

		if nextLimit.Equal(lastApplied) {
			continue
		}
		if err := c.onChange(runCtx, nextLimit); err != nil {
			if runCtx.Err() == nil && c.logger != nil {
				c.logger.Warn("rate schedule change callback failed",
					slog.Int64("limit_bps", nextLimit.BytesPerSec()),
					slog.String("error", redact.Error(err)),
				)
			}
			continue
		}
		c.setCurrentLimit(nextLimit)
		lastApplied = nextLimit
	}
}

func (c *RateScheduleController) setCurrentLimit(limit option.ByteRate) {
	c.mu.Lock()
	c.currentLimit = limit
	c.hasCurrent = true
	c.mu.Unlock()
}

func (c *RateScheduleController) evaluateAt(at time.Time) option.ByteRate {
	for _, w := range c.windows {
		if w.matches(at) {
			return w.limit
		}
	}
	return c.defaultLimit
}

func (c *RateScheduleController) nextWakeAfter(
	now time.Time,
	nextLimit, lastApplied option.ByteRate,
) (time.Time, bool) {
	nextAt, hasNext := c.nextChangeAfter(now, nextLimit)
	if nextLimit.Equal(lastApplied) {
		return nextAt, hasNext
	}
	if retryAt, hasRetry := c.nextChangeAfter(now, lastApplied); hasRetry && (!hasNext || retryAt.Before(nextAt)) {
		return retryAt, true
	}
	return nextAt, hasNext
}

func (c *RateScheduleController) nextChangeAfter(now time.Time, curLimit option.ByteRate) (time.Time, bool) {
	if len(c.boundaryMins) == 0 {
		return time.Time{}, false
	}
	loc := now.Location()
	horizon := now.Add((scheduleLookahead + 1) * 24 * time.Hour)
	spanStart := now

	// Split by ZoneBounds constant-offset spans so DST spring-forward gaps fire at the jump and fall-back hours evaluate both passes.
	const maxZoneSpans = 32
	for range maxZoneSpans {
		_, offset := spanStart.Zone()
		_, zoneEnd := spanStart.ZoneBounds()

		segEnd := horizon
		hasTransition := false
		if !zoneEnd.IsZero() && zoneEnd.After(spanStart) && !zoneEnd.After(horizon) {
			segEnd = zoneEnd
			hasTransition = true
		}

		if cand, ok := c.nextChangeInFixedSpan(now, spanStart, segEnd, offset, loc, curLimit); ok {
			return cand, true
		}
		if !hasTransition {
			return time.Time{}, false
		}

		tTrans := zoneEnd.In(loc)
		if !c.evaluateAt(tTrans).Equal(curLimit) {
			return tTrans, true
		}
		if !tTrans.Before(horizon) {
			return time.Time{}, false
		}
		spanStart = tTrans
	}
	return time.Time{}, false
}

func (c *RateScheduleController) nextChangeInFixedSpan(
	now, spanStart, segEnd time.Time,
	offset int,
	loc *time.Location,
	curLimit option.ByteRate,
) (time.Time, bool) {
	fixedLoc := time.FixedZone("", offset)
	startLocal := spanStart.In(fixedLoc)
	y, m, d := startLocal.Date()
	dayBase := time.Date(y, m, d, 0, 0, 0, 0, fixedLoc)

	for ; dayBase.Before(segEnd); dayBase = dayBase.Add(24 * time.Hour) {
		dy, dm, dd := dayBase.Date()
		for _, minOfDay := range c.boundaryMins {
			candFixed := time.Date(dy, dm, dd, minOfDay/60, minOfDay%60, 0, 0, fixedLoc)
			if !candFixed.After(now) || candFixed.Before(spanStart) {
				continue
			}
			if !candFixed.Before(segEnd) {
				return time.Time{}, false
			}
			cand := candFixed.In(loc)
			if !c.evaluateAt(cand).Equal(curLimit) {
				return cand, true
			}
		}
	}
	return time.Time{}, false
}

func collectBoundaryMinutes(windows []compiledScheduleWindow) []int {
	if len(windows) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(windows)*2)
	mins := make([]int, 0, len(windows)*2)
	add := func(m int) {
		if m == minutesPerDay {
			m = 0
		}
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			mins = append(mins, m)
		}
	}
	for _, w := range windows {
		add(w.startMinuteInclusive)
		add(w.endMinuteExclusive)
	}
	slices.Sort(mins)
	return mins
}

func positiveDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Nanosecond
	}
	return d
}
