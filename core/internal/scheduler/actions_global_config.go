package scheduler

import (
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/events"
)

const keyDuplicatePolicy = "duplicate_policy"

func (s *Scheduler) effectiveGlobalDownloadLimit() option.ByteRate {
	return s.dynamicDownloadLimit.OrElse(s.globalOpts.MaxOverallDownloadLimit)
}

func (s *Scheduler) handleApplyGlobalOptions(snap GlobalRuntimeSnapshot) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	dupPolicy, err := s.validateGlobalRuntimeSnapshot(snap)
	if err != nil {
		return err
	}

	prevDownBps := s.effectiveGlobalDownloadLimit().BytesPerSec()
	nextDownBps := s.dynamicDownloadLimit.OrElse(snap.Options.MaxOverallDownloadLimit).BytesPerSec()
	prevUpBps := s.globalOpts.MaxOverallUploadLimit.BytesPerSec()
	nextUpBps := snap.Options.MaxOverallUploadLimit.BytesPerSec()

	downChanged := nextDownBps != prevDownBps
	upChanged := nextUpBps != prevUpBps
	if err := s.applyGlobalRateLimitsAtomic(prevDownBps, nextDownBps, prevUpBps, nextUpBps); err != nil {
		return err
	}

	optChanged := s.globalOpts.DiffKeys(snap.Options)
	dirChanged := !s.cfg.defaultTargetDir.Equal(snap.DefaultTargetDir)
	tempDirChanged := !equalOptionalLocalDir(s.cfg.defaultTempDir, snap.DefaultTempDir)
	dupChanged := s.cfg.duplicatePolicy != dupPolicy

	prevMaxConcurrent := s.globalOpts.MaxConcurrentDownloads
	s.globalOpts = snap.Options.Clone()
	s.cfg.defaultTargetDir = snap.DefaultTargetDir
	s.cfg.defaultTempDir = snap.DefaultTempDir
	s.cfg.duplicatePolicy = dupPolicy

	if len(optChanged) > 0 {
		s.pushGlobalOptionsToActiveSessions()
	}
	s.publishGlobalConfigChanged(optChanged, dirChanged, tempDirChanged, dupChanged)
	if downChanged || upChanged {
		if ev, evErr := events.NewGlobalStatUpdated(s.nextMeta(), s.computeGlobalStat()); evErr == nil {
			s.publishEvent(ev)
		}
	}
	if s.globalOpts.MaxConcurrentDownloads > prevMaxConcurrent {
		s.tryScheduleNext()
	}
	return nil
}

func (s *Scheduler) handleSetDynamicDownloadLimit(limit algebraic.Option[option.ByteRate]) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	if rate, ok := limit.Get(); ok && rate.BytesPerSec() < 0 {
		return fmt.Errorf("%w: negative download limit %d", ErrInvalidOption, rate.BytesPerSec())
	}

	prevEff := s.effectiveGlobalDownloadLimit()
	nextEff := limit.OrElse(s.globalOpts.MaxOverallDownloadLimit)
	changed := !nextEff.Equal(prevEff)
	if changed {
		if err := s.globalLimiter.SetLimit(nextEff.BytesPerSec()); err != nil {
			return err
		}
	}
	s.dynamicDownloadLimit = limit
	if changed {
		if ev, evErr := events.NewGlobalStatUpdated(s.nextMeta(), s.computeGlobalStat()); evErr == nil {
			s.publishEvent(ev)
		}
	}
	return nil
}

func (s *Scheduler) validateGlobalRuntimeSnapshot(snap GlobalRuntimeSnapshot) (DuplicatePolicy, error) {
	if err := snap.Options.Validate(); err != nil {
		return DuplicatePolicyInvalid, mapOptionErr(err)
	}
	if !snap.DefaultTargetDir.IsValid() {
		return DuplicatePolicyInvalid, fmt.Errorf("%w: DefaultTargetDir is required", ErrInvalidConfig)
	}
	if snap.DefaultTargetDir.Flavor() != s.cfg.flavor {
		return DuplicatePolicyInvalid, fmt.Errorf("%w: DefaultTargetDir flavor %s does not match filesystem flavor %s",
			ErrInvalidConfig, snap.DefaultTargetDir.Flavor(), s.cfg.flavor)
	}
	if td, ok := snap.DefaultTempDir.Get(); ok {
		if !td.IsValid() || td.Flavor() != s.cfg.flavor {
			return DuplicatePolicyInvalid, fmt.Errorf("%w: DefaultTempDir is invalid or flavor mismatch", ErrInvalidConfig)
		}
	}
	return normalizeDuplicatePolicy(snap.DuplicatePolicy)
}

func (s *Scheduler) applyGlobalRateLimitsAtomic(prevDownBps, nextDownBps, prevUpBps, nextUpBps int64) error {
	downChanged := nextDownBps != prevDownBps
	if downChanged {
		if err := s.globalLimiter.SetLimit(nextDownBps); err != nil {
			return err
		}
	}
	if nextUpBps != prevUpBps {
		if err := applyGlobalUploadLimitAtomic(s.cfg.engines, nextUpBps, prevUpBps); err != nil {
			if downChanged {
				_ = s.globalLimiter.SetLimit(prevDownBps)
			}
			return err
		}
	}
	return nil
}

func (s *Scheduler) publishGlobalConfigChanged(optChanged []string, dirChanged, tempDirChanged, dupChanged bool) {
	keys := slices.Clone(optChanged)
	if dirChanged {
		keys = append(keys, option.KeyDir)
	}
	if tempDirChanged {
		keys = append(keys, option.KeyTempDir)
	}
	if dupChanged {
		keys = append(keys, keyDuplicatePolicy)
	}
	if len(keys) == 0 {
		return
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	for chunk := range slices.Chunk(keys, events.MaxOptionKeys) {
		if ev, evErr := events.NewGlobalConfigChanged(s.nextMeta(), chunk); evErr == nil {
			s.publishEvent(ev)
		}
	}
}
