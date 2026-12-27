package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const alreadyRenamedLookahead = 64

type targetSlotKey struct {
	targetDir string
	relPath   string
}

type slotReservation struct {
	slot    targetSlotKey
	part    partPathKey
	hasPart bool
}

type step0PartRename struct {
	from pathalg.LocalRootedDest
	to   pathalg.LocalRootedDest
}

func makeTargetSlotKey(
	targetDir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
) targetSlotKey {
	dirKey := targetDir.Raw()
	relKey := dest.SlashPath()
	if flavor == pathalg.LocalPathFlavorWindows {
		dirKey = strings.ToLower(dirKey)
		relKey = strings.ToLower(relKey)
	}
	return targetSlotKey{
		targetDir: dirKey,
		relPath:   relKey,
	}
}

func (f *Finalizer) ReserveTaskSlots(t *task.Task) {
	if f == nil || f.fs == nil || t == nil || !t.TargetDir.IsValid() {
		return
	}
	flavor := f.fs.LocalPathFlavor()
	workDir := t.TempDir.OrElse(t.TargetDir)
	f.slotMu.Lock()
	defer f.slotMu.Unlock()
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		slot := makeTargetSlotKey(t.TargetDir, tf.RelPath, flavor)
		res := slotReservation{slot: slot}
		if workDir.IsValid() {
			if partDest, err := tf.RelPath.WithSuffix(f.partSuffix); err == nil {
				res.part = makePartPathKey(workDir, partDest, flavor)
				res.hasPart = true
			}
		}
		f.claimSlotLocked(t.ID, res)
		if workDir.IsValid() && t.GID.IsValid() {
			if step0Part, err := step0PartDestFor(t.GID, tf.Index, tf.RelPath, f.partSuffix); err == nil {
				f.claimSlotLocked(t.ID, slotReservation{
					slot:    slot,
					part:    makePartPathKey(workDir, step0Part, flavor),
					hasPart: true,
				})
			}
		}
	}
}

func (f *Finalizer) ReleaseTaskSlots(id task.TaskID) {
	if f == nil {
		return
	}
	f.slotMu.Lock()
	defer f.slotMu.Unlock()
	keys := f.taskSlots[id]
	if len(keys) == 0 {
		return
	}
	for _, r := range keys {
		deleteOwner(f.claimed, r.slot, id)
		if r.hasPart {
			deleteOwner(f.claimedParts, r.part, id)
		}
	}
	delete(f.taskSlots, id)
}

func (f *Finalizer) ClaimedTargetsSnapshot(excludeID task.TaskID) map[targetSlotKey]struct{} {
	if f == nil {
		return nil
	}
	f.slotMu.Lock()
	defer f.slotMu.Unlock()
	return snapshotOtherOwnedKeys(f.claimed, excludeID)
}

func (f *Finalizer) ClaimedPartsSnapshot(excludeID task.TaskID) map[partPathKey]struct{} {
	if f == nil {
		return nil
	}
	f.slotMu.Lock()
	defer f.slotMu.Unlock()
	return snapshotOtherOwnedKeys(f.claimedParts, excludeID)
}

func snapshotOtherOwnedKeys[K comparable](m map[K]map[task.TaskID]struct{}, excludeID task.TaskID) map[K]struct{} {
	if len(m) == 0 {
		return nil
	}
	var out map[K]struct{}
	for key := range m {
		if !hasOtherOwner(m, key, excludeID) {
			continue
		}
		if out == nil {
			out = make(map[K]struct{})
		}
		out[key] = struct{}{}
	}
	return out
}

func (f *Finalizer) releaseTaskSlotKeys(id task.TaskID, keys []slotReservation) {
	if f == nil || len(keys) == 0 {
		return
	}
	f.slotMu.Lock()
	defer f.slotMu.Unlock()
	f.releaseSlotsLocked(id, keys)
}

func addOwner[K comparable](m map[K]map[task.TaskID]struct{}, key K, id task.TaskID) bool {
	owners := m[key]
	if owners == nil {
		owners = make(map[task.TaskID]struct{}, 1)
		m[key] = owners
	}
	if _, exists := owners[id]; exists {
		return false
	}
	owners[id] = struct{}{}
	return true
}

func deleteOwner[K comparable](m map[K]map[task.TaskID]struct{}, key K, id task.TaskID) {
	if owners, ok := m[key]; ok {
		delete(owners, id)
		if len(owners) == 0 {
			delete(m, key)
		}
	}
}

func hasOtherOwner[K comparable](m map[K]map[task.TaskID]struct{}, key K, id task.TaskID) bool {
	owners, ok := m[key]
	if !ok || len(owners) == 0 {
		return false
	}
	if len(owners) == 1 {
		_, self := owners[id]
		return !self
	}
	return true
}

func (f *Finalizer) claimSlotLocked(taskID task.TaskID, res slotReservation) bool {
	if f.claimed == nil {
		f.claimed = make(map[targetSlotKey]map[task.TaskID]struct{})
	}
	if f.claimedParts == nil {
		f.claimedParts = make(map[partPathKey]map[task.TaskID]struct{})
	}
	if f.taskSlots == nil {
		f.taskSlots = make(map[task.TaskID][]slotReservation)
	}
	addedSlot := addOwner(f.claimed, res.slot, taskID)
	addedPart := res.hasPart && addOwner(f.claimedParts, res.part, taskID)
	if !addedSlot && !addedPart {
		return false
	}
	f.taskSlots[taskID] = append(f.taskSlots[taskID], res)
	return true
}

func (f *Finalizer) releaseSlotsLocked(taskID task.TaskID, keys []slotReservation) {
	if len(keys) == 0 {
		return
	}
	removeSet := make(map[slotReservation]struct{}, len(keys))
	for _, r := range keys {
		removeSet[r] = struct{}{}
		deleteOwner(f.claimed, r.slot, taskID)
		if r.hasPart {
			deleteOwner(f.claimedParts, r.part, taskID)
		}
	}
	if existing, ok := f.taskSlots[taskID]; ok {
		kept := existing[:0]
		for _, r := range existing {
			if _, drop := removeSet[r]; !drop {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(f.taskSlots, taskID)
		} else {
			f.taskSlots[taskID] = kept
		}
	}
}

func (f *Finalizer) isSlotClaimedByOtherLocked(
	targetDir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	taskID task.TaskID,
) bool {
	if f.fs == nil {
		return false
	}
	return hasOtherOwner(f.claimed, makeTargetSlotKey(targetDir, dest, f.fs.LocalPathFlavor()), taskID)
}

func (f *Finalizer) isPartClaimedByOtherLocked(
	workDir pathalg.LocalDir,
	part pathalg.LocalRootedDest,
	taskID task.TaskID,
) bool {
	if f.fs == nil || !workDir.IsValid() {
		return false
	}
	return hasOtherOwner(f.claimedParts, makePartPathKey(workDir, part, f.fs.LocalPathFlavor()), taskID)
}

type ownTaskSlots struct {
	targets map[targetSlotKey]struct{}
	parts   map[partPathKey]struct{}
}

func (f *Finalizer) collectOwnTaskSlots(gid task.GID, files []task.TaskFile, workDir, targetDir pathalg.LocalDir) *ownTaskSlots {
	own := &ownTaskSlots{make(map[targetSlotKey]struct{}, len(files)), make(map[partPathKey]struct{}, len(files)*2)}
	for _, tf := range files {
		if tf.Selected {
			own.record(gid, tf.Index, tf.RelPath, workDir, targetDir, f.partSuffix, f.fs.LocalPathFlavor())
		}
	}
	return own
}

func (o *ownTaskSlots) record(gid task.GID, fileIndex int, rel pathalg.LocalRootedDest, workDir, targetDir pathalg.LocalDir, partSuffix string, flavor pathalg.LocalPathFlavor) {
	if o == nil || !rel.IsValid() {
		return
	}
	o.targets[makeTargetSlotKey(targetDir, rel, flavor)] = struct{}{}
	if workDir.IsValid() {
		if p, err := rel.WithSuffix(partSuffix); err == nil {
			o.parts[makePartPathKey(workDir, p, flavor)] = struct{}{}
		}
		if gid.IsValid() {
			if p, err := step0PartDestFor(gid, fileIndex, rel, partSuffix); err == nil {
				o.parts[makePartPathKey(workDir, p, flavor)] = struct{}{}
			}
		}
	}
}

func (o *ownTaskSlots) ownsPart(altPart pathalg.LocalRootedDest, workDir, targetDir pathalg.LocalDir, flavor pathalg.LocalPathFlavor) bool {
	if o == nil || !workDir.IsValid() {
		return false
	}
	_, hitP := o.parts[makePartPathKey(workDir, altPart, flavor)]
	_, hitT := o.targets[makeTargetSlotKey(targetDir, altPart, flavor)]
	return hitP || (hitT && normalizeDirKey(workDir, flavor) == normalizeDirKey(targetDir, flavor))
}

func (o *ownTaskSlots) clashes(altDest, altPart pathalg.LocalRootedDest, workDir, targetDir pathalg.LocalDir, flavor pathalg.LocalPathFlavor) bool {
	if o == nil {
		return false
	}
	_, hitT := o.targets[makeTargetSlotKey(targetDir, altDest, flavor)]
	_, hitP := o.parts[makePartPathKey(workDir, altDest, flavor)]
	return hitT || o.ownsPart(altPart, workDir, targetDir, flavor) || (workDir.IsValid() && hitP && normalizeDirKey(workDir, flavor) == normalizeDirKey(targetDir, flavor))
}

func (f *Finalizer) stageIntraTaskCollidingPartsLocked(gid task.GID, files []task.TaskFile, workDir, targetDir pathalg.LocalDir, renames *[]step0PartRename) error {
	flavor := f.fs.LocalPathFlavor()
	if !gid.IsValid() || !workDir.IsValid() || !targetDir.IsValid() || normalizeDirKey(workDir, flavor) != normalizeDirKey(targetDir, flavor) {
		return nil
	}
	ownFinals := make(map[string]struct{}, len(files))
	for _, tf := range files {
		if tf.Selected && tf.RelPath.IsValid() {
			ownFinals[normalizePathKey(tf.RelPath.SlashPath(), flavor)] = struct{}{}
		}
	}
	for _, tf := range files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		if err := f.stageSingleIntraTaskPartLocked(gid, tf, workDir, ownFinals, flavor, renames); err != nil {
			return err
		}
	}
	return nil
}

func (f *Finalizer) stageSingleIntraTaskPartLocked(
	gid task.GID, tf task.TaskFile, workDir pathalg.LocalDir,
	ownFinals map[string]struct{}, flavor pathalg.LocalPathFlavor, renames *[]step0PartRename,
) error {
	origPart, err := tf.RelPath.WithSuffix(f.partSuffix)
	if err != nil {
		return mapPathErr(err)
	}
	if _, collides := ownFinals[normalizePathKey(origPart.SlashPath(), flavor)]; !collides {
		return nil
	}
	step0Part, err := step0PartDestFor(gid, tf.Index, tf.RelPath, f.partSuffix)
	if err != nil {
		return mapPathErr(err)
	}
	if _, collides := ownFinals[normalizePathKey(step0Part.SlashPath(), flavor)]; collides {
		return fmt.Errorf("%w: step0 part %s collides with task target", ports.ErrAlreadyExists, step0Part.SlashPath())
	}
	step0Exists, sErr := fileExistsInRoot(f.fs, workDir, step0Part)
	origPartExists, oErr := fileExistsInRoot(f.fs, workDir, origPart)
	if err := errors.Join(sErr, oErr); err != nil {
		return err
	}
	if step0Exists && origPartExists {
		return fmt.Errorf("%w: step0 part %s and source part %s both exist", ports.ErrAlreadyExists, step0Part.SlashPath(), origPart.SlashPath())
	}
	if step0Exists || !origPartExists {
		return nil
	}
	if err := f.fs.WithRoot(workDir, func(root ports.RootHandle) error { return root.Rename(origPart, step0Part) }); err != nil {
		return err
	}
	*renames = append(*renames, step0PartRename{from: origPart, to: step0Part})
	return nil
}

func (f *Finalizer) resolveStep0Conflicts(
	ctx context.Context,
	t *task.Task,
	workDir, targetDir pathalg.LocalDir,
	opts option.EffectiveTaskOptions,
) ([]task.TaskFile, []slotReservation, []step0PartRename, error) {
	f.slotMu.Lock()
	defer f.slotMu.Unlock()

	var foreignParts map[partPathKey]struct{}
	resolvedFiles := slices.Clone(t.Files)
	var newlyClaimed []slotReservation
	var renames []step0PartRename
	if err := f.stageIntraTaskCollidingPartsLocked(t.GID, resolvedFiles, workDir, targetDir, &renames); err != nil {
		f.rollbackStep0RenamesLocked(workDir, renames)
		return nil, nil, nil, err
	}
	own := f.collectOwnTaskSlots(t.GID, resolvedFiles, workDir, targetDir)
	flavor := f.fs.LocalPathFlavor()
	for i, tf := range resolvedFiles {
		if !tf.Selected {
			continue
		}
		resolvedDest, claimedRes, added, rename, renamed, err := f.prepareFileForStep0Locked(ctx, t.ID, t.GID, tf, workDir, targetDir, opts, &foreignParts, own)
		if err != nil {
			f.rollbackStep0RenamesLocked(workDir, renames)
			f.releaseSlotsLocked(t.ID, newlyClaimed)
			return nil, nil, nil, err
		}
		if added {
			newlyClaimed = append(newlyClaimed, claimedRes)
		}
		if renamed {
			renames = append(renames, rename)
		}
		resolvedFiles[i].RelPath = resolvedDest
		own.record(t.GID, tf.Index, resolvedDest, workDir, targetDir, f.partSuffix, flavor)
		if claimedRes.hasPart {
			own.parts[claimedRes.part] = struct{}{}
		}
	}
	return resolvedFiles, newlyClaimed, renames, nil
}

func (f *Finalizer) rollbackStep0Renames(workDir pathalg.LocalDir, renames []step0PartRename) {
	if f == nil || f.fs == nil || len(renames) == 0 || !workDir.IsValid() {
		return
	}
	f.slotMu.Lock()
	defer f.slotMu.Unlock()
	f.rollbackStep0RenamesLocked(workDir, renames)
}

func (f *Finalizer) rollbackStep0RenamesLocked(workDir pathalg.LocalDir, renames []step0PartRename) {
	if f == nil || f.fs == nil || len(renames) == 0 || !workDir.IsValid() {
		return
	}
	_ = f.fs.WithRoot(workDir, func(root ports.RootHandle) error {
		for i := len(renames) - 1; i >= 0; i-- {
			r := renames[i]
			if _, lErr := root.Lstat(r.from); !errors.Is(lErr, ports.ErrNotFound) {
				continue
			}
			_ = root.Rename(r.to, r.from)
		}
		return nil
	})
}

func (f *Finalizer) loadForeignUnfinishedParts(
	ctx context.Context,
	taskID task.TaskID,
	workDir pathalg.LocalDir,
) (map[partPathKey]struct{}, error) {
	if f == nil || f.repo == nil || f.fs == nil || !workDir.IsValid() {
		return nil, nil
	}
	tasks, err := f.repo.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{
			task.StatePending,
			task.StateResolving,
			task.StateActive,
			task.StateVerifying,
			task.StateFinalizing,
			task.StatePaused,
			task.StateError,
		},
		Order: ports.TaskOrderQueueAsc,
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}
	flavor := f.fs.LocalPathFlavor()
	wantDir := normalizeDirKey(workDir, flavor)
	owned := make(map[partPathKey]struct{})
	for _, other := range tasks {
		if other == nil || other.ID == taskID || !isUnfinishedPartOwner(other) {
			continue
		}
		otherDir := other.TempDir.OrElse(other.TargetDir)
		if !otherDir.IsValid() || normalizeDirKey(otherDir, flavor) != wantDir {
			continue
		}
		addTaskPartKeys(owned, workDir, other, f.partSuffix, flavor)
	}
	return owned, nil
}

func addTaskPartKeys(
	owned map[partPathKey]struct{},
	workDir pathalg.LocalDir,
	t *task.Task,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) {
	for _, tf := range t.Files {
		if !tf.Selected || !tf.RelPath.IsValid() {
			continue
		}
		if p, pErr := tf.RelPath.WithSuffix(partSuffix); pErr == nil {
			owned[makePartPathKey(workDir, p, flavor)] = struct{}{}
		}
		if t.GID.IsValid() {
			if p, pErr := step0PartDestFor(t.GID, tf.Index, tf.RelPath, partSuffix); pErr == nil {
				owned[makePartPathKey(workDir, p, flavor)] = struct{}{}
			}
		}
	}
}

func (f *Finalizer) isForeignPartLocked(
	ctx context.Context,
	taskID task.TaskID,
	workDir pathalg.LocalDir,
	altPart pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
	foreignParts *map[partPathKey]struct{},
) (bool, error) {
	pk := makePartPathKey(workDir, altPart, flavor)
	if foreignParts != nil && *foreignParts != nil {
		if _, owned := (*foreignParts)[pk]; owned {
			return true, nil
		}
	}
	if ctx == nil || foreignParts == nil {
		return false, nil
	}
	// Happens-before barrier: ListTasks must run AFTER Lstat observes altPart (CreateTask -> create(.part) -> Lstat -> ListTasks) so concurrent owners cannot be missed.
	fresh, err := f.loadForeignUnfinishedParts(ctx, taskID, workDir)
	if err != nil {
		return false, err
	}
	*foreignParts = fresh
	_, owned := fresh[pk]
	return owned, nil
}

func (f *Finalizer) prepareFileForStep0Locked(
	ctx context.Context,
	taskID task.TaskID,
	gid task.GID,
	tf task.TaskFile,
	workDir, targetDir pathalg.LocalDir,
	opts option.EffectiveTaskOptions,
	foreignParts *map[partPathKey]struct{},
	own *ownTaskSlots,
) (pathalg.LocalRootedDest, slotReservation, bool, step0PartRename, bool, error) {
	var zeroDest pathalg.LocalRootedDest
	var zeroRes slotReservation
	var zeroRen step0PartRename
	origDest := tf.RelPath
	origPart, err := origDest.WithSuffix(f.partSuffix)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, mapPathErr(err)
	}
	if err := ensureParentDirs(f.fs, targetDir, origDest); err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	targetExists, err := fileExistsInRoot(f.fs, targetDir, origDest)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	origConflict := targetExists || f.isSlotClaimedByOtherLocked(targetDir, origDest, taskID)
	if gid.IsValid() {
		step0Part, sErr := step0PartDestFor(gid, tf.Index, origDest, f.partSuffix)
		if sErr != nil {
			return zeroDest, zeroRes, false, zeroRen, false, mapPathErr(sErr)
		}
		step0Exists, statErr := fileExistsInRoot(f.fs, workDir, step0Part)
		if statErr != nil {
			return zeroDest, zeroRes, false, zeroRen, false, statErr
		}
		if step0Exists {
			return f.prepareExistingStep0PartLocked(taskID, origDest, step0Part, workDir, targetDir, origConflict, opts, own)
		}
	}
	origPartExists, err := fileExistsInRoot(f.fs, workDir, origPart)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	if origPartExists {
		return f.preparePresentPartStep0Locked(taskID, gid, tf.Index, origDest, origPart, workDir, targetDir, origConflict, opts, own)
	}
	if origConflict && !opts.AllowOverwrite && !opts.AutoFileRenaming {
		return zeroDest, zeroRes, false, zeroRen, false, fmt.Errorf("%w: %s", ErrFileConflict, origDest.SlashPath())
	}
	if !opts.AutoFileRenaming || opts.AllowOverwrite {
		return zeroDest, zeroRes, false, zeroRen, false, fmt.Errorf("%w: part file %s missing", ports.ErrNotFound, origPart.SlashPath())
	}
	return f.recoverAlreadyRenamedStep0Locked(ctx, taskID, origDest, origPart, workDir, targetDir, foreignParts, own)
}

func (f *Finalizer) prepareExistingStep0PartLocked(
	taskID task.TaskID,
	origDest, step0Part pathalg.LocalRootedDest,
	workDir, targetDir pathalg.LocalDir,
	origConflict bool,
	opts option.EffectiveTaskOptions,
	own *ownTaskSlots,
) (pathalg.LocalRootedDest, slotReservation, bool, step0PartRename, bool, error) {
	var zeroDest pathalg.LocalRootedDest
	var zeroRes slotReservation
	var zeroRen step0PartRename
	flavor := f.fs.LocalPathFlavor()
	if !origConflict || opts.AllowOverwrite {
		res := slotReservation{
			slot:    makeTargetSlotKey(targetDir, origDest, flavor),
			part:    makePartPathKey(workDir, step0Part, flavor),
			hasPart: workDir.IsValid(),
		}
		return origDest, res, f.claimSlotLocked(taskID, res), zeroRen, false, nil
	}
	if !opts.AutoFileRenaming {
		return zeroDest, zeroRes, false, zeroRen, false, fmt.Errorf("%w: %s", ErrFileConflict, origDest.SlashPath())
	}
	resolvedDest, _, err := f.findAvailableConflictDestLocked(taskID, workDir, targetDir, origDest, own)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	res := slotReservation{
		slot:    makeTargetSlotKey(targetDir, resolvedDest, flavor),
		part:    makePartPathKey(workDir, step0Part, flavor),
		hasPart: workDir.IsValid(),
	}
	return resolvedDest, res, f.claimSlotLocked(taskID, res), zeroRen, false, nil
}

func (f *Finalizer) preparePresentPartStep0Locked(
	taskID task.TaskID,
	gid task.GID,
	fileIndex int,
	origDest, origPart pathalg.LocalRootedDest,
	workDir, targetDir pathalg.LocalDir,
	origConflict bool,
	opts option.EffectiveTaskOptions,
	own *ownTaskSlots,
) (pathalg.LocalRootedDest, slotReservation, bool, step0PartRename, bool, error) {
	var zeroDest pathalg.LocalRootedDest
	var zeroRes slotReservation
	var zeroRen step0PartRename
	flavor := f.fs.LocalPathFlavor()
	if !origConflict || opts.AllowOverwrite {
		res := slotReservation{
			slot:    makeTargetSlotKey(targetDir, origDest, flavor),
			part:    makePartPathKey(workDir, origPart, flavor),
			hasPart: workDir.IsValid(),
		}
		return origDest, res, f.claimSlotLocked(taskID, res), zeroRen, false, nil
	}
	if !opts.AutoFileRenaming {
		return zeroDest, zeroRes, false, zeroRen, false, fmt.Errorf("%w: %s", ErrFileConflict, origDest.SlashPath())
	}
	resolvedDest, _, err := f.findAvailableConflictDestLocked(taskID, workDir, targetDir, origDest, own)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	step0Part, err := step0PartDestFor(gid, fileIndex, origDest, f.partSuffix)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, mapPathErr(err)
	}
	if !step0Part.Equal(origPart) {
		step0Exists, sErr := fileExistsInRoot(f.fs, workDir, step0Part)
		if sErr != nil {
			return zeroDest, zeroRes, false, zeroRen, false, sErr
		}
		if step0Exists {
			return zeroDest, zeroRes, false, zeroRen, false, fmt.Errorf("%w: step0 part file %s already exists", ports.ErrAlreadyExists, step0Part.SlashPath())
		}
		if err := f.fs.WithRoot(workDir, func(root ports.RootHandle) error {
			return root.Rename(origPart, step0Part)
		}); err != nil {
			return zeroDest, zeroRes, false, zeroRen, false, err
		}
	}
	res := slotReservation{
		slot:    makeTargetSlotKey(targetDir, resolvedDest, flavor),
		part:    makePartPathKey(workDir, step0Part, flavor),
		hasPart: workDir.IsValid(),
	}
	ren := step0PartRename{from: origPart, to: step0Part}
	return resolvedDest, res, f.claimSlotLocked(taskID, res), ren, !step0Part.Equal(origPart), nil
}

func (f *Finalizer) recoverAlreadyRenamedStep0Locked(
	ctx context.Context,
	taskID task.TaskID,
	origDest, origPart pathalg.LocalRootedDest,
	workDir, targetDir pathalg.LocalDir,
	foreignParts *map[partPathKey]struct{},
	own *ownTaskSlots,
) (pathalg.LocalRootedDest, slotReservation, bool, step0PartRename, bool, error) {
	var zeroDest pathalg.LocalRootedDest
	var zeroRes slotReservation
	var zeroRen step0PartRename
	flavor := f.fs.LocalPathFlavor()
	existingDest, existingPart, found, err := f.findAlreadyRenamedConflictDestLocked(ctx, taskID, workDir, targetDir, origDest, foreignParts, own)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	if !found {
		return zeroDest, zeroRes, false, zeroRen, false, fmt.Errorf("%w: part file %s missing", ports.ErrNotFound, origPart.SlashPath())
	}
	existingTargetExists, err := fileExistsInRoot(f.fs, targetDir, existingDest)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	if !existingTargetExists && !f.isSlotClaimedByOtherLocked(targetDir, existingDest, taskID) && !own.clashes(existingDest, existingPart, workDir, targetDir, flavor) {
		res := slotReservation{
			slot:    makeTargetSlotKey(targetDir, existingDest, flavor),
			part:    makePartPathKey(workDir, existingPart, flavor),
			hasPart: workDir.IsValid(),
		}
		return existingDest, res, f.claimSlotLocked(taskID, res), zeroRen, false, nil
	}
	resolvedDest, resolvedPart, err := f.findAvailableConflictDestLocked(taskID, workDir, targetDir, origDest, own)
	if err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	if err := f.fs.WithRoot(workDir, func(root ports.RootHandle) error {
		return root.Rename(existingPart, resolvedPart)
	}); err != nil {
		return zeroDest, zeroRes, false, zeroRen, false, err
	}
	res := slotReservation{
		slot:    makeTargetSlotKey(targetDir, resolvedDest, flavor),
		part:    makePartPathKey(workDir, resolvedPart, flavor),
		hasPart: workDir.IsValid(),
	}
	return resolvedDest, res, f.claimSlotLocked(taskID, res), step0PartRename{from: existingPart, to: resolvedPart}, true, nil
}

func (f *Finalizer) hasAlreadyRenamedConflictPart(
	taskID task.TaskID,
	workDir, targetDir pathalg.LocalDir,
	candidate pathalg.LocalRootedDest,
	foreignParts map[partPathKey]struct{},
) (pathalg.LocalRootedDest, bool, error) {
	var zeroDest pathalg.LocalRootedDest
	if f == nil || f.fs == nil {
		return zeroDest, false, nil
	}
	f.slotMu.Lock()
	defer f.slotMu.Unlock()
	var noCtx context.Context
	_, partDest, found, err := f.findAlreadyRenamedConflictDestLocked(noCtx, taskID, workDir, targetDir, candidate, &foreignParts, nil)
	return partDest, found, err
}

func (f *Finalizer) findAvailableConflictDestLocked(
	taskID task.TaskID,
	workDir, targetDir pathalg.LocalDir,
	candidate pathalg.LocalRootedDest,
	own *ownTaskSlots,
) (finalDest, partDest pathalg.LocalRootedDest, err error) {
	flavor := f.fs.LocalPathFlavor()
	for attempt := 1; attempt <= maxConflictAttempts; attempt++ {
		altDest, altPart, nameErr := conflictDestWithPart(candidate, attempt, flavor, f.partSuffix)
		if nameErr != nil {
			return finalDest, partDest, nameErr
		}
		if own.clashes(altDest, altPart, workDir, targetDir, flavor) {
			continue
		}
		if f.isSlotClaimedByOtherLocked(targetDir, altDest, taskID) {
			continue
		}
		targetExists, tErr := fileExistsInRoot(f.fs, targetDir, altDest)
		if tErr != nil {
			return finalDest, partDest, tErr
		}
		if targetExists {
			continue
		}
		partExists, pErr := fileExistsInRoot(f.fs, workDir, altPart)
		if pErr != nil {
			return finalDest, partDest, pErr
		}
		if partExists {
			continue
		}
		return altDest, altPart, nil
	}
	return finalDest, partDest, fmt.Errorf("%w: exhausted %d rename attempts for %s", ErrFileConflict, maxConflictAttempts, candidate.SlashPath())
}

func (f *Finalizer) findAlreadyRenamedConflictDestLocked(
	ctx context.Context,
	taskID task.TaskID,
	workDir, targetDir pathalg.LocalDir,
	candidate pathalg.LocalRootedDest,
	foreignParts *map[partPathKey]struct{},
	own *ownTaskSlots,
) (finalDest, partDest pathalg.LocalRootedDest, found bool, err error) {
	flavor := f.fs.LocalPathFlavor()
	consecutiveEmpty := 0
	for attempt := 1; attempt <= maxConflictAttempts; attempt++ {
		altDest, altPart, nameErr := conflictDestWithPart(candidate, attempt, flavor, f.partSuffix)
		if nameErr != nil {
			return finalDest, partDest, false, nameErr
		}
		if own.ownsPart(altPart, workDir, targetDir, flavor) || f.isSlotClaimedByOtherLocked(targetDir, altDest, taskID) || f.isPartClaimedByOtherLocked(workDir, altPart, taskID) {
			consecutiveEmpty = 0
			continue
		}
		partExists, pErr := fileExistsInRoot(f.fs, workDir, altPart)
		if pErr != nil {
			return finalDest, partDest, false, pErr
		}
		if partExists {
			owned, fErr := f.isForeignPartLocked(ctx, taskID, workDir, altPart, flavor, foreignParts)
			if fErr != nil {
				return finalDest, partDest, false, fErr
			}
			if owned {
				consecutiveEmpty = 0
				continue
			}
			return altDest, altPart, true, nil
		}
		targetExists, tErr := fileExistsInRoot(f.fs, targetDir, altDest)
		if tErr != nil {
			return finalDest, partDest, false, tErr
		}
		if targetExists {
			consecutiveEmpty = 0
			continue
		}
		consecutiveEmpty++
		if consecutiveEmpty >= alreadyRenamedLookahead {
			return finalDest, partDest, false, nil
		}
	}
	return finalDest, partDest, false, nil
}

func conflictDestWithPart(
	candidate pathalg.LocalRootedDest,
	attempt int,
	flavor pathalg.LocalPathFlavor,
	partSuffix string,
) (finalDest, partDest pathalg.LocalRootedDest, err error) {
	maxLeafBytes := pathalg.MaxComponentBytes - len(partSuffix)
	altBase, nameErr := pathalg.ResolveConflictNameWithMaxBytesFor(candidate.Base(), attempt, maxLeafBytes, flavor)
	if nameErr != nil {
		return finalDest, partDest, mapPathErr(nameErr)
	}
	altDest, destErr := candidate.WithBase(altBase)
	if destErr != nil {
		return finalDest, partDest, mapPathErr(destErr)
	}
	altPart, partErr := altDest.WithSuffix(partSuffix)
	if partErr != nil {
		return finalDest, partDest, mapPathErr(partErr)
	}
	return altDest, altPart, nil
}
