package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) Bootstrap(ctx context.Context) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlBootstrap{ctx: ctx, reply: reply}
	})
}

func (s *Scheduler) handleBootstrap(ctx context.Context) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	s.bootstrapMode = true
	defer func() {
		s.bootstrapMode = false
	}()

	if err := s.bootstrapIdentityAndGlobals(ctx); err != nil {
		return err
	}
	toReconcile, err := s.loadNonTerminalTasks(ctx)
	if err != nil {
		return err
	}
	if s.cfg.offlineImport {
		return nil
	}
	s.reserveBootstrapFinalizingSlots()
	if err := s.reconcileBootstrapStagedBTParts(ctx); err != nil {
		return err
	}
	if err := s.cleanupBootstrapOrphanParts(ctx); err != nil {
		return err
	}
	for _, entry := range toReconcile {
		if !entry.needsBootReconcile {
			continue
		}
		if entry.hasLiveWorker() {
			entry.needsBootReconcile = false
			continue
		}
		if fsm.NeedsRecovery(entry.fsmState) {
			if err := s.reconcileEntry(ctx, entry); err != nil {
				return err
			}
		}
		entry.needsBootReconcile = false
	}

	s.bootstrapMode = false
	s.tryScheduleNext()
	return nil
}

func (s *Scheduler) bootstrapIdentityAndGlobals(ctx context.Context) error {
	maxID, err := s.cfg.repo.MaxTaskID(ctx)
	if err != nil {
		return mapRepoErr(err)
	}
	s.idGen.Observe(maxID)

	globalDyn, err := s.cfg.repo.GetGlobalOptions(ctx)
	if err != nil {
		return mapRepoErr(err)
	}
	effGlobal, err := option.ResolveEffectiveGlobalOptions(
		globalDyn,
		s.cfg.staticLayers.EnvCLI,
		s.cfg.staticLayers.YAML,
	)
	if err != nil {
		return mapOptionErr(err)
	}
	s.globalDyn = globalDyn
	s.effGlobal = effGlobal
	if err := s.globalLimiter.SetLimit(effGlobal.MaxOverallDownloadLimit.BytesPerSec()); err != nil {
		return err
	}
	if err := s.applyGlobalUploadLimit(effGlobal.MaxOverallUploadLimit.BytesPerSec()); err != nil {
		return err
	}

	counts, err := s.cfg.repo.CountByState(ctx)
	if err != nil {
		return mapRepoErr(err)
	}
	stopped := counts[task.StateCompleted] + counts[task.StateError] + counts[task.StateRemoved]
	s.stoppedCount = stopped
	if stopped > s.stoppedTotal {
		s.stoppedTotal = stopped
	}
	return nil
}

func (s *Scheduler) loadNonTerminalTasks(ctx context.Context) ([]*taskEntry, error) {
	nonTerminal := []task.TaskStateKind{
		task.StatePending,
		task.StateResolving,
		task.StateActive,
		task.StateVerifying,
		task.StateFinalizing,
		task.StateSeeding,
		task.StatePaused,
	}
	persisted, err := s.cfg.repo.ListTasks(ctx, ports.TaskQuery{
		States: nonTerminal,
		Order:  ports.TaskOrderQueueAsc,
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}

	var toReconcile []*taskEntry
	for _, t := range persisted {
		if t.QueueOrder >= s.nextQueueOrder {
			s.nextQueueOrder = t.QueueOrder + 1
		}
		if existing, exists := s.tasks[t.ID]; exists {
			if existing.needsBootReconcile {
				if existing.hasLiveWorker() {
					existing.needsBootReconcile = false
				} else {
					toReconcile = append(toReconcile, existing)
				}
			}
			continue
		}
		st, err := fsm.RestoreState(t.State, t.ErrorCode, t.ErrorMessage)
		if err != nil {
			return nil, mapFSMErr(err)
		}
		entry := &taskEntry{
			task:               t.Clone(),
			fsmState:           st,
			needsBootReconcile: fsm.NeedsRecovery(st),
		}
		s.tasks[t.ID] = entry
		s.byGID[t.GID] = t.ID
		if entry.needsBootReconcile {
			toReconcile = append(toReconcile, entry)
		}
	}
	return toReconcile, nil
}

func (s *Scheduler) reconcileEntry(ctx context.Context, entry *taskEntry) error {
	if entry.hasLiveWorker() {
		entry.needsBootReconcile = false
		return nil
	}
	switch entry.task.State {
	case task.StateFinalizing:
		return s.reconcileFinalizing(ctx, entry)
	case task.StateResolving, task.StateActive:
		partMissing, err := s.isAnyPartMissing(&entry.task)
		if err != nil {
			return err
		}
		return s.applyTransition(entry, &fsm.InputRecover{
			Resume:      s.cfg.autoResumeOnBootstrap,
			PartMissing: partMissing,
		})
	case task.StateVerifying:
		return s.reconcileVerifying(ctx, entry)
	case task.StateSeeding:
		return s.applyTransition(entry, &fsm.InputRecover{
			Resume:      s.cfg.autoResumeOnBootstrap,
			PartMissing: false,
		})
	case task.StatePending, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return nil
	default:
		return fmt.Errorf("%w: unexpected state %s during bootstrap", ErrIllegalState, entry.task.State)
	}
}

func (s *Scheduler) reconcileFinalizing(ctx context.Context, entry *taskEntry) error {
	t := &entry.task
	workDir := t.TempDir.OrElse(t.TargetDir)
	eff, err := s.resolveTaskOptions(t)
	if err != nil {
		return s.failFinalizingOnBootstrap(entry, errCodeUnknown, redact.Error(err))
	}
	seed := shouldSeedTask(t, eff)

	_ = s.finalizer.CleanupStagingFiles(t)

	switch t.FinalizingPhase {
	case task.FinalizingPhaseCommitted:
		return s.finishCommittedOnBootstrap(entry, workDir, seed)
	case task.FinalizingPhaseNone:
		return s.reconcileFinalizingPhaseNone(entry, workDir, eff, seed)
	case task.FinalizingPhaseCopying:
		return s.reconcileFinalizingPhaseCopying(ctx, entry, workDir, eff, seed)
	default:
		return s.failFinalizingOnBootstrap(entry, errCodeUnknown, fmt.Sprintf("unknown finalizing phase %q", t.FinalizingPhase))
	}
}

func (s *Scheduler) failFinalizingOnBootstrap(entry *taskEntry, code int, msg string) error {
	if err := s.applyTransition(entry, &fsm.InputFatalError{
		Code:    code,
		Message: msg,
	}); err != nil {
		return err
	}
	s.finalizer.ReleaseTaskSlots(entry.task.ID)
	s.processDeferredControls(entry)
	return nil
}

func (s *Scheduler) reconcileFinalizingPhaseNone(
	entry *taskEntry,
	workDir pathalg.LocalDir,
	eff option.EffectiveTaskOptions,
	seed bool,
) error {
	t := &entry.task
	if countSelectedFiles(t.Files) == 0 {
		if err := s.applyTransition(entry, &fsm.InputFinalizeSucceeded{Seed: seed}); err != nil {
			return err
		}
		s.finalizer.ReleaseTaskSlots(entry.task.ID)
		s.processDeferredControls(entry)
		return s.reconcileRecoveredSeeding(entry)
	}
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		ready, err := s.hasPartForPhaseNone(t.ID, t.GID, t.TargetDir, workDir, tf, eff)
		if err != nil {
			return err
		}
		if !ready {
			return s.failFinalizingOnBootstrap(entry, errCodeFileIO, "finalizing recovery failed: source .part missing before commit")
		}
	}
	return s.applyTransition(entry, &fsm.InputRecover{Resume: true})
}

func (s *Scheduler) hasPartForPhaseNone(
	taskID task.TaskID,
	gid task.GID,
	targetDir, workDir pathalg.LocalDir,
	tf task.TaskFile,
	eff option.EffectiveTaskOptions,
) (bool, error) {
	_, exists, err := resolveTaskPartDest(s.cfg.fs, workDir, gid, tf, s.cfg.partSuffix)
	if err != nil {
		return false, err
	}
	if exists {
		return true, nil
	}
	if !eff.AutoFileRenaming || eff.AllowOverwrite {
		return false, nil
	}
	foreignParts := s.collectForeignUnfinishedPartKeys(taskID, nil)
	_, found, err := s.finalizer.hasAlreadyRenamedConflictPart(taskID, workDir, targetDir, tf.RelPath, foreignParts)
	return found, err
}

func (s *Scheduler) reconcileFinalizingPhaseCopying(
	ctx context.Context,
	entry *taskEntry,
	workDir pathalg.LocalDir,
	eff option.EffectiveTaskOptions,
	seed bool,
) error {
	t := &entry.task
	probe, err := s.probeFinalizingFiles(t, workDir)
	if err != nil {
		return err
	}
	if probe.selectedCount == 0 {
		if err := s.applyTransition(entry, &fsm.InputFinalizeSucceeded{Seed: seed}); err != nil {
			return err
		}
		s.finalizer.ReleaseTaskSlots(entry.task.ID)
		s.processDeferredControls(entry)
		return s.reconcileRecoveredSeeding(entry)
	}
	if probe.anyMissingBoth {
		return s.failFinalizingOnBootstrap(entry, errCodeFileIO, "finalizing recovery failed: source .part and target destination are both missing")
	}
	if probe.anyPartExists {
		return s.applyTransition(entry, &fsm.InputRecover{Resume: true})
	}

	if probe.selectedCount == 1 {
		if cs, hasCS := eff.Checksum.Get(); hasCS {
			if vErr := VerifyFileChecksum(ctx, s.cfg.fs, t.TargetDir, probe.singleTarget, cs); vErr != nil {
				return s.failFinalizingOnBootstrap(entry, errorCodeFromErr(vErr), redact.Error(vErr))
			}
		}
	}
	prevFiles := slices.Clone(entry.task.Files)
	markSelectedFilesCompleted(entry.task.Files)
	if err := s.applyTransition(entry, &fsm.InputFinalizeSucceeded{Seed: seed}); err != nil {
		entry.task.Files = prevFiles
		return err
	}
	s.finalizer.ReleaseTaskSlots(entry.task.ID)
	s.processDeferredControls(entry)
	return s.reconcileRecoveredSeeding(entry)
}

func (s *Scheduler) finishCommittedOnBootstrap(
	entry *taskEntry,
	workDir pathalg.LocalDir,
	seed bool,
) error {
	leftoverParts := s.collectExistingParts(&entry.task, workDir)
	prevFiles := slices.Clone(entry.task.Files)
	markSelectedFilesCompleted(entry.task.Files)
	if err := s.applyTransition(entry, &fsm.InputFinalizeSucceeded{Seed: seed}); err != nil {
		entry.task.Files = prevFiles
		return err
	}
	s.cleanupOrEnqueueSourceParts(entry.task.ID, workDir, leftoverParts)
	s.finalizer.ReleaseTaskSlots(entry.task.ID)
	s.processDeferredControls(entry)
	return s.reconcileRecoveredSeeding(entry)
}

func (s *Scheduler) reconcileRecoveredSeeding(entry *taskEntry) error {
	if s.shuttingDown || entry.task.State != task.StateSeeding {
		return nil
	}
	if entry.session != nil || entry.activeSessionGen != 0 {
		return nil
	}
	return s.applyTransition(entry, &fsm.InputRecover{
		Resume:      s.cfg.autoResumeOnBootstrap,
		PartMissing: false,
	})
}

type finalizingProbe struct {
	selectedCount  int
	anyPartExists  bool
	anyMissingBoth bool
	singleTarget   pathalg.LocalRootedDest
}

func (s *Scheduler) probeFinalizingFiles(t *task.Task, workDir pathalg.LocalDir) (finalizingProbe, error) {
	var p finalizingProbe
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		p.selectedCount++
		p.singleTarget = tf.RelPath
		_, partExists, err := resolveTaskPartDest(s.cfg.fs, workDir, t.GID, tf, s.cfg.partSuffix)
		if err != nil {
			return finalizingProbe{}, err
		}
		targetExists, err := fileExistsInRoot(s.cfg.fs, t.TargetDir, tf.RelPath)
		if err != nil {
			return finalizingProbe{}, err
		}
		if partExists {
			p.anyPartExists = true
		} else if !targetExists {
			p.anyMissingBoth = true
		}
	}
	return p, nil
}

func (s *Scheduler) collectExistingParts(t *task.Task, workDir pathalg.LocalDir) []pathalg.LocalRootedDest {
	var parts []pathalg.LocalRootedDest
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		partDest, exists, statErr := resolveTaskPartDest(s.cfg.fs, workDir, t.GID, tf, s.cfg.partSuffix)
		if statErr == nil && exists {
			if isOwnTaskFinalPath(t, workDir, partDest, s.cfg.flavor) {
				continue
			}
			parts = append(parts, partDest)
		}
	}
	return parts
}

func (s *Scheduler) isAnyPartMissing(t *task.Task) (bool, error) {
	if len(t.Files) == 0 {
		return false, nil
	}
	if t.Progress.Segments.IsEmpty() && t.Progress.CompletedLength == 0 {
		return false, nil
	}
	if len(t.Files) > 1 && t.Protocol != task.ProtocolBitTorrent {
		return s.isAnyMultiFileNonBTPartMissing(t)
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	for _, tf := range t.Files {
		if !tf.Selected {
			continue
		}
		partDest, err := tf.RelPath.WithSuffix(s.cfg.partSuffix)
		if err != nil {
			return false, mapPathErr(err)
		}
		exists, err := fileExistsInRoot(s.cfg.fs, workDir, partDest)
		if err != nil {
			return false, err
		}
		if !exists {
			return true, nil
		}
	}
	return false, nil
}

type partPathKey struct {
	workDir  string
	partPath string
}

type orphanPartCandidate struct {
	taskID   task.TaskID
	partDest pathalg.LocalRootedDest
}

type orphanWorkDirGroup struct {
	workDir    pathalg.LocalDir
	candidates []orphanPartCandidate
}

func normalizeDirKey(dir pathalg.LocalDir, flavor pathalg.LocalPathFlavor) string {
	raw := dir.Raw()
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(raw)
	}
	return raw
}

func makePartPathKey(
	workDir pathalg.LocalDir,
	partDest pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
) partPathKey {
	relKey := partDest.SlashPath()
	if flavor == pathalg.LocalPathFlavorWindows {
		relKey = strings.ToLower(relKey)
	}
	return partPathKey{
		workDir:  normalizeDirKey(workDir, flavor),
		partPath: relKey,
	}
}

func (s *Scheduler) reserveBootstrapFinalizingSlots() {
	if s.finalizer == nil {
		return
	}
	var entries []*taskEntry
	for _, entry := range s.tasks {
		if entry.task.State != task.StateFinalizing {
			continue
		}
		if entry.task.FinalizingPhase == task.FinalizingPhaseCopying ||
			entry.task.FinalizingPhase == task.FinalizingPhaseCommitted {
			entries = append(entries, entry)
		}
	}
	slices.SortFunc(entries, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	for _, entry := range entries {
		s.finalizer.ReserveTaskSlots(&entry.task)
	}
}

func (s *Scheduler) cleanupBootstrapOrphanParts(ctx context.Context) error {
	if s.cfg.fs == nil || s.cfg.repo == nil {
		return nil
	}
	terminalTasks, err := s.cfg.repo.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{
			task.StateCompleted,
			task.StateRemoved,
			task.StateError,
		},
		Order: ports.TaskOrderQueueAsc,
	})
	if err != nil {
		return mapRepoErr(err)
	}

	stagedRemoved, err := s.collectStagedRemovedBTTaskIDs(terminalTasks)
	if err != nil {
		return err
	}
	protected := s.buildProtectedPartPaths(terminalTasks, stagedRemoved)
	groups := s.collectBootstrapOrphanPartGroups(terminalTasks, stagedRemoved, protected)
	if len(groups) == 0 {
		return nil
	}
	dirKeys := make([]string, 0, len(groups))
	for k := range groups {
		dirKeys = append(dirKeys, k)
	}
	slices.Sort(dirKeys)
	for _, k := range dirKeys {
		s.cleanupOrphanWorkDirGroup(groups[k])
	}
	return nil
}

func (s *Scheduler) filterUnprotectedParts(
	workDir pathalg.LocalDir,
	parts []pathalg.LocalRootedDest,
	protected map[partPathKey]struct{},
) []pathalg.LocalRootedDest {
	if len(parts) == 0 || len(protected) == 0 {
		return parts
	}
	flavor := s.cfg.flavor
	var out []pathalg.LocalRootedDest
	for _, p := range parts {
		if _, isProtected := protected[makePartPathKey(workDir, p, flavor)]; isProtected {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (s *Scheduler) buildProtectedPartPaths(
	terminalTasks []*task.Task,
	stagedRemoved map[task.TaskID]struct{},
) map[partPathKey]struct{} {
	protected := make(map[partPathKey]struct{})
	flavor := s.cfg.flavor
	seenIDs := make(map[task.TaskID]struct{}, len(s.tasks)+len(terminalTasks))
	var toProtect []*task.Task
	for _, entry := range s.tasks {
		if !s.protectsTaskParts(&entry.task) {
			continue
		}
		if _, dup := seenIDs[entry.task.ID]; dup {
			continue
		}
		seenIDs[entry.task.ID] = struct{}{}
		toProtect = append(toProtect, &entry.task)
	}
	for _, t := range terminalTasks {
		if t == nil {
			continue
		}
		_, isStagedRemoved := stagedRemoved[t.ID]
		if (t.State == task.StateError && t.CompletedAt.IsNone()) || isStagedRemoved {
			if _, dup := seenIDs[t.ID]; dup {
				continue
			}
			seenIDs[t.ID] = struct{}{}
			toProtect = append(toProtect, t)
		}
	}
	slices.SortFunc(toProtect, func(a, b *task.Task) int {
		return cmp.Compare(a.ID, b.ID)
	})
	for _, t := range toProtect {
		s.protectDirectTaskParts(protected, t, flavor)
	}
	claimedLegacy := make(map[partPathKey]struct{})
	for _, t := range toProtect {
		s.protectLegacyRenamedTaskParts(protected, claimedLegacy, t, flavor, terminalTasks)
	}
	return protected
}

func (s *Scheduler) collectForeignUnfinishedPartKeys(excludeID task.TaskID, extra []*task.Task) map[partPathKey]struct{} {
	flavor := s.cfg.flavor
	owned := make(map[partPathKey]struct{})
	addTask := func(t *task.Task) {
		if t == nil || t.ID == excludeID || !s.protectsTaskParts(t) {
			return
		}
		wd := t.TempDir.OrElse(t.TargetDir)
		if !wd.IsValid() {
			return
		}
		for _, tf := range t.Files {
			if !tf.Selected || !tf.RelPath.IsValid() {
				continue
			}
			if p, err := tf.RelPath.WithSuffix(s.cfg.partSuffix); err == nil {
				owned[makePartPathKey(wd, p, flavor)] = struct{}{}
			}
			if t.GID.IsValid() {
				if p, err := step0PartDestFor(t.GID, tf.Index, tf.RelPath, s.cfg.partSuffix); err == nil {
					owned[makePartPathKey(wd, p, flavor)] = struct{}{}
				}
			}
		}
	}
	for _, entry := range s.tasks {
		addTask(&entry.task)
	}
	for _, t := range extra {
		addTask(t)
	}
	return owned
}

func (s *Scheduler) protectDirectTaskParts(
	protected map[partPathKey]struct{},
	t *task.Task,
	flavor pathalg.LocalPathFlavor,
) {
	if t == nil || len(t.Files) == 0 {
		return
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	if !workDir.IsValid() {
		return
	}
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		if origPart, err := tf.RelPath.WithSuffix(s.cfg.partSuffix); err == nil {
			protected[makePartPathKey(workDir, origPart, flavor)] = struct{}{}
		}
		if t.GID.IsValid() {
			if step0Part, err := step0PartDestFor(t.GID, tf.Index, tf.RelPath, s.cfg.partSuffix); err == nil {
				protected[makePartPathKey(workDir, step0Part, flavor)] = struct{}{}
			}
		}
	}
}

func (s *Scheduler) protectLegacyRenamedTaskParts(
	protected map[partPathKey]struct{},
	claimedLegacy map[partPathKey]struct{},
	t *task.Task,
	flavor pathalg.LocalPathFlavor,
	extra []*task.Task,
) {
	if t == nil || len(t.Files) == 0 || s.finalizer == nil || !t.TargetDir.IsValid() {
		return
	}
	eligible := (t.State == task.StateFinalizing && t.FinalizingPhase == task.FinalizingPhaseNone) ||
		(t.State == task.StateError && t.CompletedAt.IsNone())
	if !eligible {
		return
	}
	eff, err := s.resolveTaskOptions(t)
	if err != nil || !eff.AutoFileRenaming || eff.AllowOverwrite {
		return
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	if !workDir.IsValid() {
		return
	}
	foreignParts := s.collectForeignUnfinishedPartKeys(t.ID, extra)
	for k := range claimedLegacy {
		foreignParts[k] = struct{}{}
	}
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		if _, exists, rErr := resolveTaskPartDest(s.cfg.fs, workDir, t.GID, tf, s.cfg.partSuffix); rErr == nil && exists {
			continue
		}
		if renamedPart, found, hErr := s.finalizer.hasAlreadyRenamedConflictPart(t.ID, workDir, t.TargetDir, tf.RelPath, foreignParts); hErr == nil && found {
			key := makePartPathKey(workDir, renamedPart, flavor)
			protected[key] = struct{}{}
			claimedLegacy[key] = struct{}{}
			foreignParts[key] = struct{}{}
		}
	}
}

func (s *Scheduler) collectBootstrapOrphanPartGroups(
	terminalTasks []*task.Task,
	stagedRemoved map[task.TaskID]struct{},
	protected map[partPathKey]struct{},
) map[string]*orphanWorkDirGroup {
	flavor := s.cfg.flavor
	groups := make(map[string]*orphanWorkDirGroup)
	seen := make(map[partPathKey]struct{})

	var activePost []*taskEntry
	for _, entry := range s.tasks {
		if !s.protectsTaskParts(&entry.task) {
			activePost = append(activePost, entry)
		}
	}
	slices.SortFunc(activePost, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	for _, entry := range activePost {
		s.appendPostFinalizePartCandidates(groups, seen, protected, &entry.task, flavor)
	}

	var terminalPost []*task.Task
	for _, t := range terminalTasks {
		if t == nil {
			continue
		}
		_, isStagedRemoved := stagedRemoved[t.ID]
		if isPostFinalizeTask(t) && !isStagedRemoved {
			terminalPost = append(terminalPost, t)
		}
	}
	slices.SortFunc(terminalPost, func(a, b *task.Task) int {
		return cmp.Compare(a.ID, b.ID)
	})
	for _, t := range terminalPost {
		s.appendPostFinalizePartCandidates(groups, seen, protected, t, flavor)
	}
	return groups
}

func (s *Scheduler) appendPostFinalizePartCandidates(
	groups map[string]*orphanWorkDirGroup,
	seen map[partPathKey]struct{},
	protected map[partPathKey]struct{},
	t *task.Task,
	flavor pathalg.LocalPathFlavor,
) {
	if t == nil || len(t.Files) == 0 {
		return
	}
	workDir := t.TempDir.OrElse(t.TargetDir)
	if !workDir.IsValid() {
		return
	}
	dirKey := normalizeDirKey(workDir, flavor)
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		var candidates []pathalg.LocalRootedDest
		if t.GID.IsValid() {
			if step0Part, sErr := step0PartDestFor(t.GID, tf.Index, tf.RelPath, s.cfg.partSuffix); sErr == nil {
				candidates = append(candidates, step0Part)
			}
		}
		if origPart, err := tf.RelPath.WithSuffix(s.cfg.partSuffix); err == nil {
			candidates = append(candidates, origPart)
		}
		for _, partDest := range candidates {
			key := makePartPathKey(workDir, partDest, flavor)
			if skipOrphanPartCandidate(t, workDir, partDest, key, protected, seen, flavor) {
				continue
			}
			seen[key] = struct{}{}
			g := groups[dirKey]
			if g == nil {
				g = &orphanWorkDirGroup{workDir: workDir}
				groups[dirKey] = g
			}
			g.candidates = append(g.candidates, orphanPartCandidate{
				taskID:   t.ID,
				partDest: partDest,
			})
		}
	}
}

func (s *Scheduler) cleanupOrphanWorkDirGroup(group *orphanWorkDirGroup) {
	failedByTask := make(map[task.TaskID][]pathalg.LocalRootedDest)
	entered := false
	err := s.cfg.fs.WithRoot(group.workDir, func(root ports.RootHandle) error {
		entered = true
		for _, cand := range group.candidates {
			_, lErr := root.Lstat(cand.partDest)
			if errors.Is(lErr, ports.ErrNotFound) {
				continue
			}
			if lErr != nil {
				failedByTask[cand.taskID] = append(failedByTask[cand.taskID], cand.partDest)
				continue
			}
			if rErr := root.Remove(cand.partDest); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
				failedByTask[cand.taskID] = append(failedByTask[cand.taskID], cand.partDest)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, ports.ErrNotFound) && !entered {
		for _, cand := range group.candidates {
			failedByTask[cand.taskID] = append(failedByTask[cand.taskID], cand.partDest)
		}
	}
	if len(failedByTask) == 0 {
		return
	}
	failedIDs := make([]task.TaskID, 0, len(failedByTask))
	for id := range failedByTask {
		failedIDs = append(failedIDs, id)
	}
	slices.Sort(failedIDs)
	for _, id := range failedIDs {
		s.enqueuePendingPartCleanup(id, group.workDir, failedByTask[id])
	}
}
