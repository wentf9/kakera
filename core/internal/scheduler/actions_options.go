package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) handleChangeOption(ctx context.Context, gid task.GID, patch option.TaskOptionLayer) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	if err := patch.ValidateTaskScope(); err != nil {
		return mapOptionErr(err)
	}
	entry, err := s.lookupOrLoadEntry(ctx, gid)
	if err != nil {
		return err
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.GID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID, entry.task.GID); err != nil {
		return err
	}
	if err := validateChangeOptionState(entry.task.State, patch); err != nil {
		return err
	}
	if patch.Checksum.IsSome() && len(entry.task.Files) > 1 && entry.task.Protocol != task.ProtocolBitTorrent {
		return fmt.Errorf("%w: single-file checksum is not supported for multi-file tasks", ErrInvalidOption)
	}

	merged := mergeOptionLayer(entry.task.Options, patch)
	eff, err := s.resolveOptionsForTaskLayers(merged, entry.task.Category, entry.task.URIs)
	if err != nil {
		return err
	}
	targetDir, tempDir, err := s.resolveTaskDirs(eff)
	if err != nil {
		return err
	}
	if outRaw, ok := eff.Out.Get(); ok {
		if err := s.validateOutputPath(outRaw); err != nil {
			return err
		}
	}

	candidate := entry.task.Clone()
	candidate.Options = merged
	if !isActiveReportState(entry.task.State) {
		if err := s.applyNonActiveOptionPaths(entry, &candidate, patch, targetDir, tempDir, eff.SelectFile); err != nil {
			return err
		}
	}
	if sel, hasSel := patch.SelectFile.Get(); hasSel && len(candidate.Files) > 0 {
		updatedFiles, selErr := applyCandidateSelectFile(&candidate, sel)
		if selErr != nil {
			return selErr
		}
		candidate.Files = updatedFiles
	}
	candidate.UpdatedAt = s.cfg.clock.Now()

	return s.commitTaskOptionChange(ctx, entry, candidate, eff)
}

func (s *Scheduler) applyNonActiveOptionPaths(
	entry *taskEntry,
	candidate *task.Task,
	patch option.TaskOptionLayer,
	targetDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
	selectFile algebraic.Option[option.FileSelection],
) error {
	preserveDirs := hasAnyTaskProgress(&entry.task) || entry.task.CompletedAt.IsSome() ||
		entry.hasLiveWorker() || s.isTaskDraining(entry.task.ID)
	if patch.Dir.IsSome() || !preserveDirs {
		candidate.TargetDir = targetDir
	}
	if patch.TempDir.IsSome() || !preserveDirs {
		candidate.TempDir = tempDir
	}
	if outVal, hasOut := patch.Out.Get(); hasOut && len(candidate.Files) == 1 {
		if err := s.applyCandidateOutOverride(candidate, outVal, selectFile); err != nil {
			return err
		}
	}
	return nil
}

func validateChangeOptionState(state task.TaskStateKind, patch option.TaskOptionLayer) error {
	if state == task.StateFinalizing {
		return fmt.Errorf("%w: cannot change options while finalizing", ErrNotInterruptible)
	}
	if state == task.StateCompleted || state == task.StateRemoved {
		return fmt.Errorf("%w: cannot change options in state %s", ErrIllegalState, state)
	}
	if isActiveReportState(state) && (patch.Dir.IsSome() || patch.Out.IsSome() || patch.TempDir.IsSome()) {
		return fmt.Errorf("%w: cannot change path options while task is %s", ErrIllegalState, state)
	}
	if patch.SelectFile.IsSome() && (state == task.StateSeeding || state == task.StateVerifying) {
		return fmt.Errorf("%w: cannot change select-file while %s", ErrIllegalState, state)
	}
	return nil
}

func hasPartialTaskData(t *task.Task) bool {
	if len(t.Files) > 0 && t.Files[0].CompletedLength > 0 {
		return true
	}
	return t.Progress.CompletedLength > 0 || !t.Progress.Segments.IsEmpty()
}

func (s *Scheduler) applyCandidateOutOverride(
	candidate *task.Task,
	rawOut string,
	sel algebraic.Option[option.FileSelection],
) error {
	var btMeta task.TorrentMeta
	isBT := candidate.Protocol == task.ProtocolBitTorrent
	if isBT {
		if len(candidate.MetaBlob) == 0 {
			return nil
		}
		parsed, err := task.ParseTorrentMeta(candidate.MetaBlob)
		if err != nil || parsed.Mode != "single" {
			return nil
		}
		btMeta = parsed
	}
	if hasPartialTaskData(candidate) {
		return fmt.Errorf("%w: cannot change out after partial data exists", ErrIllegalState)
	}
	outVal := strings.TrimSpace(rawOut)
	if outVal == "" {
		if !isBT {
			return nil
		}
		rebuilt, err := task.BuildTorrentTaskFiles(btMeta, sel, algebraic.None[string](), s.cfg.partSuffix, s.cfg.flavor)
		if err != nil {
			if errors.Is(err, option.ErrInvalidFileSelection) || errors.Is(err, task.ErrInvalidTorrent) {
				return mapOptionErr(err)
			}
			return mapPathErr(err)
		}
		if len(rebuilt) == 1 {
			candidate.Files[0].RelPath = rebuilt[0].RelPath
		}
		return nil
	}
	dest, err := pathalg.ParseLocalRootedDestFor(outVal, s.cfg.flavor)
	if err != nil {
		return mapPathErr(err)
	}
	if _, err := dest.WithSuffix(s.cfg.partSuffix); err != nil {
		return mapPathErr(err)
	}
	candidate.Files[0].RelPath = dest
	return nil
}

func applyCandidateSelectFile(candidate *task.Task, sel option.FileSelection) ([]task.TaskFile, error) {
	var metaPtr *task.TorrentMeta
	if len(candidate.MetaBlob) > 0 {
		if parsed, err := task.ParseTorrentMeta(candidate.MetaBlob); err == nil {
			metaPtr = &parsed
		}
	}
	updated, err := task.ApplyTorrentFileSelection(candidate.Files, metaPtr, sel)
	if err != nil {
		return nil, mapOptionErr(err)
	}
	return updated, nil
}

func (s *Scheduler) commitTaskOptionChange(
	ctx context.Context,
	entry *taskEntry,
	candidate task.Task,
	eff option.EffectiveTaskOptions,
) error {
	if entry.session != nil {
		prevEff, prevErr := s.resolveTaskOptions(&entry.task)
		if err := entry.session.UpdateOptions(ports.SessionUpdate{Options: eff}); err != nil {
			return mapSessionUpdateErr(err)
		}
		if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
			if prevErr == nil {
				_ = entry.session.UpdateOptions(ports.SessionUpdate{Options: prevEff})
			}
			return mapRepoErr(err)
		}
		entry.task = candidate
		return nil
	}

	if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
		return mapRepoErr(err)
	}
	entry.task = candidate
	if entry.activeSessionGen != 0 {
		entry.pendingOptsUpdate = true
	}
	return nil
}

func (s *Scheduler) handleChangeGlobalOption(ctx context.Context, patch option.GlobalOptionLayer) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	if err := patch.ValidateGlobalScope(); err != nil {
		return mapOptionErr(err)
	}
	if dirRaw, ok := patch.Dir.Get(); ok {
		if _, err := pathalg.ParseLocalDirFor(dirRaw, s.cfg.flavor); err != nil {
			return mapPathErr(err)
		}
	}
	if tmpRaw, ok := patch.TempDir.Get(); ok {
		if _, err := pathalg.ParseLocalDirFor(tmpRaw, s.cfg.flavor); err != nil {
			return mapPathErr(err)
		}
	}

	nextDyn := mergeOptionLayer(s.globalDyn, patch)
	nextEff, err := option.ResolveEffectiveGlobalOptions(nextDyn, s.cfg.staticLayers.EnvCLI, s.cfg.staticLayers.YAML)
	if err != nil {
		return mapOptionErr(err)
	}

	prevDownBps := s.effGlobal.MaxOverallDownloadLimit.BytesPerSec()
	prevUpBps := s.effGlobal.MaxOverallUploadLimit.BytesPerSec()
	nextDownBps := nextEff.MaxOverallDownloadLimit.BytesPerSec()
	nextUpBps := nextEff.MaxOverallUploadLimit.BytesPerSec()

	if err := s.globalLimiter.SetLimit(nextDownBps); err != nil {
		return err
	}
	if err := applyGlobalUploadLimitAtomic(s.cfg.engines, nextUpBps, prevUpBps); err != nil {
		_ = s.globalLimiter.SetLimit(prevDownBps)
		return err
	}

	now := s.cfg.clock.Now()
	if err := s.cfg.repo.SaveGlobalOptions(ctx, nextDyn, now); err != nil {
		_ = s.globalLimiter.SetLimit(prevDownBps)
		_ = s.applyGlobalUploadLimit(prevUpBps)
		return mapRepoErr(err)
	}

	prevMaxConcurrent := s.effGlobal.MaxConcurrentDownloads
	s.globalDyn = nextDyn
	s.effGlobal = nextEff

	s.pushGlobalOptionsToActiveSessions()

	changedKeys := collectChangedOptionKeys(patch)
	if len(changedKeys) > 0 {
		if ev, evErr := events.NewGlobalOptionsChanged(s.nextMeta(), changedKeys); evErr == nil {
			s.publishEvent(ev)
		}
	}

	if nextEff.MaxConcurrentDownloads > prevMaxConcurrent {
		s.tryScheduleNext()
	}
	return nil
}

func (s *Scheduler) pushGlobalOptionsToActiveSessions() {
	var running []*taskEntry
	for _, e := range s.tasks {
		if e.session != nil {
			running = append(running, e)
		} else if e.activeSessionGen != 0 {
			e.pendingOptsUpdate = true
		}
	}
	slices.SortFunc(running, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	for _, e := range running {
		if eff, err := s.resolveTaskOptions(&e.task); err == nil {
			_ = e.session.UpdateOptions(ports.SessionUpdate{Options: eff})
		}
	}
}

func attachGlobalDownloadLimiterToEngines(engines []ports.ProtocolEngine, lim ports.RateLimiter) error {
	for _, eng := range engines {
		aware, ok := eng.(ports.GlobalDownloadLimiterAwareEngine)
		if !ok {
			continue
		}
		if err := aware.SetGlobalDownloadLimiter(lim); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scheduler) applyGlobalUploadLimit(bps int64) error {
	return applyGlobalUploadLimitToEngines(s.cfg.engines, bps)
}

func applyGlobalUploadLimitToEngines(engines []ports.ProtocolEngine, bps int64) error {
	for _, eng := range engines {
		aware, ok := eng.(ports.GlobalUploadLimitAwareEngine)
		if !ok {
			continue
		}
		if err := aware.SetGlobalUploadLimit(bps); err != nil {
			return err
		}
	}
	return nil
}

func applyGlobalUploadLimitAtomic(engines []ports.ProtocolEngine, nextBps, prevBps int64) error {
	var applied []ports.GlobalUploadLimitAwareEngine
	for _, eng := range engines {
		aware, ok := eng.(ports.GlobalUploadLimitAwareEngine)
		if !ok {
			continue
		}
		if err := aware.SetGlobalUploadLimit(nextBps); err != nil {
			for i := len(applied) - 1; i >= 0; i-- {
				_ = applied[i].SetGlobalUploadLimit(prevBps)
			}
			return err
		}
		applied = append(applied, aware)
	}
	return nil
}

func mapSessionUpdateErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrInvalidOption),
		errors.Is(err, ErrIllegalState),
		errors.Is(err, ErrNotInterruptible),
		errors.Is(err, ErrInvalidPath),
		errors.Is(err, ErrInvalidURI),
		errors.Is(err, ErrSchedulerClosed):
		return err
	case errors.Is(err, ports.ErrInvalidArgument),
		errors.Is(err, option.ErrInvalidOption),
		errors.Is(err, option.ErrInvalidFileSelection),
		errors.Is(err, option.ErrOptionScope),
		errors.Is(err, option.ErrInvalidByteRate),
		errors.Is(err, option.ErrInvalidByteSize),
		errors.Is(err, option.ErrInvalidChecksum):
		return fmt.Errorf("%w: %w", ErrInvalidOption, err)
	case errors.Is(err, ports.ErrPathEscape), errors.Is(err, ports.ErrFlavorMismatch):
		return fmt.Errorf("%w: %w", ErrInvalidPath, err)
	case errors.Is(err, fsm.ErrNotInterruptible):
		return fmt.Errorf("%w: %w", ErrNotInterruptible, err)
	case errors.Is(err, fsm.ErrIllegalTransition),
		errors.Is(err, fsm.ErrAlreadyPaused),
		errors.Is(err, fsm.ErrTerminalState),
		errors.Is(err, fsm.ErrInvalidState):
		return fmt.Errorf("%w: %w", ErrIllegalState, err)
	default:
		return err
	}
}

func mergeOptionLayer(base, patch option.OptionLayer) option.OptionLayer {
	out := base.Clone()
	out.Dir = patch.Dir.Or(out.Dir)
	out.Out = patch.Out.Or(out.Out)
	out.TempDir = patch.TempDir.Or(out.TempDir)
	out.MaxConnectionPerServer = patch.MaxConnectionPerServer.Or(out.MaxConnectionPerServer)
	out.Split = patch.Split.Or(out.Split)
	out.MinSplitSize = patch.MinSplitSize.Or(out.MinSplitSize)
	out.MaxDownloadLimit = patch.MaxDownloadLimit.Or(out.MaxDownloadLimit)
	out.MaxOverallDownloadLimit = patch.MaxOverallDownloadLimit.Or(out.MaxOverallDownloadLimit)
	out.MaxUploadLimit = patch.MaxUploadLimit.Or(out.MaxUploadLimit)
	out.MaxOverallUploadLimit = patch.MaxOverallUploadLimit.Or(out.MaxOverallUploadLimit)
	out.MaxConcurrentDownloads = patch.MaxConcurrentDownloads.Or(out.MaxConcurrentDownloads)
	if h, ok := patch.Header.Get(); ok {
		out.Header = algebraic.Some(slices.Clone(h))
	}
	out.AllProxy = patch.AllProxy.Or(out.AllProxy)
	out.UserAgent = patch.UserAgent.Or(out.UserAgent)
	out.Referer = patch.Referer.Or(out.Referer)
	out.Checksum = patch.Checksum.Or(out.Checksum)
	out.SelectFile = patch.SelectFile.Or(out.SelectFile)
	out.SeedRatio = patch.SeedRatio.Or(out.SeedRatio)
	out.SeedTime = patch.SeedTime.Or(out.SeedTime)
	out.MaxTries = patch.MaxTries.Or(out.MaxTries)
	out.RetryWait = patch.RetryWait.Or(out.RetryWait)
	out.Timeout = patch.Timeout.Or(out.Timeout)
	out.ConnectTimeout = patch.ConnectTimeout.Or(out.ConnectTimeout)
	out.LowestSpeedLimit = patch.LowestSpeedLimit.Or(out.LowestSpeedLimit)
	out.AutoFileRenaming = patch.AutoFileRenaming.Or(out.AutoFileRenaming)
	out.AllowOverwrite = patch.AllowOverwrite.Or(out.AllowOverwrite)
	out.Continue = patch.Continue.Or(out.Continue)
	out.CheckCertificate = patch.CheckCertificate.Or(out.CheckCertificate)
	out.SequentialDownload = patch.SequentialDownload.Or(out.SequentialDownload)
	if len(patch.LegacyPassthrough) > 0 {
		if out.LegacyPassthrough == nil {
			out.LegacyPassthrough = make(map[string]string, len(patch.LegacyPassthrough))
		}
		maps.Copy(out.LegacyPassthrough, patch.LegacyPassthrough)
	}
	return out
}

func collectChangedOptionKeys(patch option.OptionLayer) []string {
	keys := patch.SetKeys()
	for k := range patch.LegacyPassthrough {
		keys = append(keys, k)
	}
	return keys
}

func (s *Scheduler) UpdateStaticConfig(ctx context.Context, upd StaticConfigUpdate) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	cloned := upd
	cloned.YAMLLayer = upd.YAMLLayer.Clone()
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlUpdateStaticConfig{upd: cloned, reply: reply}
	})
}

func (s *Scheduler) handleUpdateStaticConfig(upd StaticConfigUpdate) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	dupPolicy, err := s.validateStaticConfigUpdate(upd)
	if err != nil {
		return err
	}
	nextEff, err := option.ResolveEffectiveGlobalOptions(s.globalDyn, s.cfg.staticLayers.EnvCLI, upd.YAMLLayer)
	if err != nil {
		return mapOptionErr(err)
	}
	if err := s.applyGlobalRateLimitsDelta(s.effGlobal, nextEff); err != nil {
		return err
	}

	yamlChanged := diffGlobalOptionLayerKeys(s.cfg.staticLayers.YAML, upd.YAMLLayer)
	dirChanged := !s.cfg.defaultTargetDir.Equal(upd.DefaultTargetDir)
	tempDirChanged := !equalOptionalLocalDir(s.cfg.defaultTempDir, upd.DefaultTempDir)

	prevMaxConcurrent := s.effGlobal.MaxConcurrentDownloads
	s.cfg.staticLayers.YAML = upd.YAMLLayer
	s.cfg.defaultTargetDir = upd.DefaultTargetDir
	s.cfg.defaultTempDir = upd.DefaultTempDir
	s.cfg.duplicatePolicy = dupPolicy
	s.effGlobal = nextEff

	if len(yamlChanged) > 0 {
		s.pushGlobalOptionsToActiveSessions()
	}
	s.publishStaticConfigChanged(yamlChanged, dirChanged, tempDirChanged)
	if nextEff.MaxConcurrentDownloads > prevMaxConcurrent {
		s.tryScheduleNext()
	}
	return nil
}

func (s *Scheduler) validateStaticConfigUpdate(upd StaticConfigUpdate) (DuplicatePolicy, error) {
	if err := upd.YAMLLayer.ValidateGlobalScope(); err != nil {
		return DuplicatePolicyInvalid, mapOptionErr(err)
	}
	if dirRaw, ok := upd.YAMLLayer.Dir.Get(); ok {
		if _, err := pathalg.ParseLocalDirFor(dirRaw, s.cfg.flavor); err != nil {
			return DuplicatePolicyInvalid, mapPathErr(err)
		}
	}
	if tmpRaw, ok := upd.YAMLLayer.TempDir.Get(); ok {
		if _, err := pathalg.ParseLocalDirFor(tmpRaw, s.cfg.flavor); err != nil {
			return DuplicatePolicyInvalid, mapPathErr(err)
		}
	}
	if !upd.DefaultTargetDir.IsValid() {
		return DuplicatePolicyInvalid, fmt.Errorf("%w: DefaultTargetDir is required", ErrInvalidConfig)
	}
	if upd.DefaultTargetDir.Flavor() != s.cfg.flavor {
		return DuplicatePolicyInvalid, fmt.Errorf("%w: DefaultTargetDir flavor %s does not match filesystem flavor %s",
			ErrInvalidConfig, upd.DefaultTargetDir.Flavor(), s.cfg.flavor)
	}
	if td, ok := upd.DefaultTempDir.Get(); ok {
		if !td.IsValid() || td.Flavor() != s.cfg.flavor {
			return DuplicatePolicyInvalid, fmt.Errorf("%w: DefaultTempDir is invalid or flavor mismatch", ErrInvalidConfig)
		}
	}
	return normalizeDuplicatePolicy(upd.DuplicatePolicy)
}

func (s *Scheduler) applyGlobalRateLimitsDelta(prev, next option.EffectiveGlobalOptions) error {
	prevDownBps := prev.MaxOverallDownloadLimit.BytesPerSec()
	nextDownBps := next.MaxOverallDownloadLimit.BytesPerSec()
	prevUpBps := prev.MaxOverallUploadLimit.BytesPerSec()
	nextUpBps := next.MaxOverallUploadLimit.BytesPerSec()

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

func (s *Scheduler) publishStaticConfigChanged(yamlChanged []string, dirChanged, tempDirChanged bool) {
	keys := yamlChanged
	if dirChanged {
		keys = append(keys, option.KeyDir)
	}
	if tempDirChanged {
		keys = append(keys, option.KeyTempDir)
	}
	if len(keys) == 0 {
		return
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	for chunk := range slices.Chunk(keys, events.MaxOptionKeys) {
		if ev, evErr := events.NewGlobalOptionsChanged(s.nextMeta(), chunk); evErr == nil {
			s.publishEvent(ev)
		}
	}
}

func diffGlobalOptionLayerKeys(prev, next option.GlobalOptionLayer) []string {
	checks := []struct {
		key  string
		same bool
	}{
		{option.KeyDir, equalOption(prev.Dir, next.Dir)},
		{option.KeyTempDir, equalOption(prev.TempDir, next.TempDir)},
		{option.KeyMaxConnectionPerServer, equalOption(prev.MaxConnectionPerServer, next.MaxConnectionPerServer)},
		{option.KeySplit, equalOption(prev.Split, next.Split)},
		{option.KeyMinSplitSize, equalOption(prev.MinSplitSize, next.MinSplitSize)},
		{option.KeyMaxDownloadLimit, equalOption(prev.MaxDownloadLimit, next.MaxDownloadLimit)},
		{option.KeyMaxOverallDownloadLimit, equalOption(prev.MaxOverallDownloadLimit, next.MaxOverallDownloadLimit)},
		{option.KeyMaxUploadLimit, equalOption(prev.MaxUploadLimit, next.MaxUploadLimit)},
		{option.KeyMaxOverallUploadLimit, equalOption(prev.MaxOverallUploadLimit, next.MaxOverallUploadLimit)},
		{option.KeyMaxConcurrentDownloads, equalOption(prev.MaxConcurrentDownloads, next.MaxConcurrentDownloads)},
		{option.KeyHeader, equalOptionStringSlice(prev.Header, next.Header)},
		{option.KeyAllProxy, equalOption(prev.AllProxy, next.AllProxy)},
		{option.KeyUserAgent, equalOption(prev.UserAgent, next.UserAgent)},
		{option.KeyReferer, equalOption(prev.Referer, next.Referer)},
		{option.KeySeedRatio, equalOption(prev.SeedRatio, next.SeedRatio)},
		{option.KeySeedTime, equalOption(prev.SeedTime, next.SeedTime)},
		{option.KeyMaxTries, equalOption(prev.MaxTries, next.MaxTries)},
		{option.KeyRetryWait, equalOption(prev.RetryWait, next.RetryWait)},
		{option.KeyTimeout, equalOption(prev.Timeout, next.Timeout)},
		{option.KeyConnectTimeout, equalOption(prev.ConnectTimeout, next.ConnectTimeout)},
		{option.KeyLowestSpeedLimit, equalOption(prev.LowestSpeedLimit, next.LowestSpeedLimit)},
		{option.KeyAutoFileRenaming, equalOption(prev.AutoFileRenaming, next.AutoFileRenaming)},
		{option.KeyAllowOverwrite, equalOption(prev.AllowOverwrite, next.AllowOverwrite)},
		{option.KeyContinue, equalOption(prev.Continue, next.Continue)},
		{option.KeyCheckCertificate, equalOption(prev.CheckCertificate, next.CheckCertificate)},
		{option.KeySequentialDownload, equalOption(prev.SequentialDownload, next.SequentialDownload)},
	}
	var keys []string
	for _, c := range checks {
		if !c.same {
			keys = append(keys, c.key)
		}
	}
	return appendDiffPassthroughKeys(keys, prev.LegacyPassthrough, next.LegacyPassthrough)
}

func appendDiffPassthroughKeys(keys []string, prev, next map[string]string) []string {
	for k, pv := range prev {
		if nv, ok := next[k]; !ok || nv != pv {
			keys = append(keys, k)
		}
	}
	for k := range next {
		if _, ok := prev[k]; !ok {
			keys = append(keys, k)
		}
	}
	return keys
}

func equalOption[T comparable](a, b algebraic.Option[T]) bool {
	av, aok := a.Get()
	bv, bok := b.Get()
	return aok == bok && (!aok || av == bv)
}

func equalOptionStringSlice(a, b algebraic.Option[[]string]) bool {
	av, aok := a.Get()
	bv, bok := b.Get()
	return aok == bok && slices.Equal(av, bv)
}

func equalOptionalLocalDir(a, b algebraic.Option[pathalg.LocalDir]) bool {
	ad, aok := a.Get()
	bd, bok := b.Get()
	return aok == bok && (!aok || ad.Equal(bd))
}
