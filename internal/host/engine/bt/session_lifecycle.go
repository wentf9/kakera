package bt

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
)

type btSessionPhase int32

const (
	phaseInitializing btSessionPhase = iota
	phaseDownloading
	phaseFinalizing
	phaseSeeding
	phaseClosed
)

func (p btSessionPhase) String() string {
	switch p {
	case phaseInitializing:
		return "initializing"
	case phaseDownloading:
		return "downloading"
	case phaseFinalizing:
		return "finalizing"
	case phaseSeeding:
		return "seeding"
	case phaseClosed:
		return "closed"
	default:
		return "unknown"
	}
}

func (s *Session) currentPhase() btSessionPhase {
	return btSessionPhase(s.phase.Load())
}

func (s *Session) effectivePhase() btSessionPhase {
	if s.stopped.Load() {
		return phaseClosed
	}
	return s.currentPhase()
}

func (s *Session) transitionPhaseLocked(target btSessionPhase) bool {
	for {
		cur := s.currentPhase()
		if cur == target {
			return target == phaseSeeding || target == phaseClosed
		}
		if !isLegalPhaseTransition(cur, target, s.initialSeed) {
			return false
		}
		if s.phase.CompareAndSwap(int32(cur), int32(target)) {
			return true
		}
	}
}

func isLegalPhaseTransition(from, to btSessionPhase, initialSeed bool) bool {
	if to <= from {
		return false
	}
	if to == phaseClosed {
		return true
	}
	if initialSeed {
		return from == phaseInitializing && to == phaseSeeding
	}
	switch from {
	case phaseInitializing:
		return to == phaseDownloading
	case phaseDownloading:
		return to == phaseFinalizing
	case phaseFinalizing:
		return to == phaseSeeding
	default:
		return false
	}
}

func (s *Session) markClosed() {
	s.mu.Lock()
	s.markClosedLocked()
	s.mu.Unlock()
}

func (s *Session) markClosedLocked() {
	_ = s.transitionPhaseLocked(phaseClosed)
	s.progress.DownloadSpeed = 0
	s.progress.UploadSpeed = 0
	s.progress.Connections = 0
	s.progress.NumSeeders = 0
}

func selectFileLockedErr(phase btSessionPhase) error {
	return fmt.Errorf("%w: %w: cannot change select-file in phase %s", ErrIllegalState, fsm.ErrIllegalTransition, phase)
}

func filePriorityLockedErr(phase btSessionPhase) error {
	return fmt.Errorf("%w: %w: cannot change file priorities in phase %s", ErrIllegalState, fsm.ErrIllegalTransition, phase)
}

func prepareIncomingFilePriorities(
	layout *torrentLayout,
	prev []int,
	opt algebraic.Option[[]int],
) ([]int, bool, error) {
	raw, ok := opt.Get()
	if !ok {
		return nil, false, nil
	}
	next, err := normalizeIncomingFilePriorities(layout, raw)
	if err != nil {
		return nil, false, err
	}
	return next, !slices.Equal(prev, next), nil
}

func normalizeIncomingFilePriorities(layout *torrentLayout, raw []int) ([]int, error) {
	out := slices.Clone(raw)
	if layout != nil {
		if len(out) != len(layout.files) {
			return nil, fmt.Errorf("%w: file priorities length %d != %d", ports.ErrInvalidArgument, len(out), len(layout.files))
		}
		for i, lf := range layout.files {
			if lf.isPadding {
				out[i] = 0
			}
		}
	}
	return out, nil
}

func fileSelectionEqual(a, b algebraic.Option[option.FileSelection]) bool {
	sa, okA := a.Get()
	sb, okB := b.Get()
	if okA != okB {
		return false
	}
	if !okA {
		return true
	}
	if !sa.IsValid() && !sb.IsValid() {
		return true
	}
	return sa.Equal(sb)
}

// UpdateOptions serializes mutations under s.updateMu (outermost over s.mu, st.mu, prioMu, Client._mu); select-file and FilePriorities fail closed with ErrIllegalState from phaseFinalizing onward or on initialSeed, and non-locked updates in phaseClosed are no-ops.
func (s *Session) UpdateOptions(update ports.SessionUpdate) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}

	s.updateMu.Lock()
	defer s.updateMu.Unlock()

	s.mu.RLock()
	phase := s.effectivePhase()
	curOpts := s.opts.Clone()
	prevSelectedFiles := slices.Clone(s.selectedFiles)
	prevFilePriorities := slices.Clone(s.filePriorities)
	tor := s.tor
	st := s.storage
	layout := s.layout
	s.mu.RUnlock()

	selectChanged := !fileSelectionEqual(curOpts.SelectFile, update.Options.SelectFile)
	nextPrios, prioChanged, err := prepareIncomingFilePriorities(layout, prevFilePriorities, update.FilePriorities)
	if err != nil {
		return err
	}
	selectionLocked := s.initialSeed || phase >= phaseFinalizing
	if selectionLocked && selectChanged {
		return selectFileLockedErr(phase)
	}
	if selectionLocked && prioChanged {
		return filePriorityLockedErr(phase)
	}
	if phase == phaseClosed {
		return nil
	}

	activeDownload := !selectionLocked && phase == phaseDownloading && tor != nil && st != nil && layout != nil
	nextMask, nextFiles, updateSelection, err := s.prepareSelectionUpdate(activeDownload, selectChanged, st, layout, update.Options)
	if err != nil {
		return err
	}

	committed, err := s.commitOptionsUpdate(
		update.Options, selectChanged, updateSelection, nextMask, nextFiles, prioChanged, nextPrios,
	)
	if err != nil {
		if updateSelection && st != nil && len(prevSelectedFiles) == len(layout.files) {
			_ = st.ApplySelection(prevSelectedFiles)
		}
		return err
	}
	if !committed {
		return nil
	}

	s.dlLimiter.SetLimit(update.Options.MaxDownloadLimit.BytesPerSec())
	setUploadRateLimiter(s.ulLimiter, update.Options.MaxUploadLimit.BytesPerSec())

	if activeDownload && !s.stopped.Load() && s.currentPhase() == phaseDownloading {
		s.syncPiecePriorities()
	}
	if !selectionLocked && tor != nil && !s.stopped.Load() && s.currentPhase() != phaseClosed {
		if uris, ok := update.URIs.Get(); ok {
			if webSeeds := filterHTTPWebSeedURIs(uris); len(webSeeds) > 0 {
				tor.AddWebSeeds(webSeeds)
			}
		}
	}
	return nil
}

func (s *Session) prepareSelectionUpdate(
	activeDownload, selectChanged bool,
	st *scopedTorrentStorage,
	layout *torrentLayout,
	opts option.EffectiveTaskOptions,
) ([]bool, []bool, bool, error) {
	if !activeDownload || !selectChanged {
		return nil, nil, false, nil
	}
	if curPhase := s.effectivePhase(); s.initialSeed || curPhase >= phaseFinalizing {
		return nil, nil, false, selectFileLockedErr(curPhase)
	}
	mask, selFiles, err := s.reapplySelection(st, layout, opts)
	if err != nil {
		if errors.Is(err, ErrStorageClosed) || errors.Is(err, ports.ErrReadOnly) {
			if curPhase := s.effectivePhase(); s.initialSeed || curPhase >= phaseFinalizing {
				return nil, nil, false, selectFileLockedErr(curPhase)
			}
		}
		return nil, nil, false, err
	}
	return mask, selFiles, true, nil
}

func (s *Session) commitOptionsUpdate(
	opts option.EffectiveTaskOptions,
	selectChanged, updateSelection bool,
	nextMask, nextFiles []bool,
	prioChanged bool,
	nextPrios []int,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	curPhase := s.effectivePhase()
	curLocked := s.initialSeed || curPhase >= phaseFinalizing
	if curLocked && selectChanged {
		return false, selectFileLockedErr(curPhase)
	}
	if curLocked && prioChanged {
		return false, filePriorityLockedErr(curPhase)
	}
	if curPhase == phaseClosed {
		return false, nil
	}
	s.opts = opts.Clone()
	if updateSelection {
		s.selectedMask = nextMask
		s.selectedFiles = nextFiles
	}
	if prioChanged {
		s.filePriorities = slices.Clone(nextPrios)
	}
	return true, nil
}

func (s *Session) reapplySelection(
	st *scopedTorrentStorage,
	layout *torrentLayout,
	opts option.EffectiveTaskOptions,
) ([]bool, []bool, error) {
	sel, hasSel := opts.SelectFile.Get()
	next := make([]bool, len(layout.files))
	selectedCount := 0
	for i, lf := range layout.files {
		if lf.isPadding {
			continue
		}
		want := !hasSel || sel.Contains(lf.index)
		next[i] = want
		if want {
			selectedCount++
		}
	}
	if selectedCount == 0 {
		return nil, nil, fmt.Errorf("%w: %w", ErrEmptySelection, ports.ErrInvalidArgument)
	}
	if err := st.ApplySelection(next); err != nil {
		return nil, nil, err
	}
	return st.SelectedPieceMask(), slices.Clone(next), nil
}

func (s *Session) syncPiecePriorities() {
	s.syncPiecePrioritiesWithCompletion(nil)
}

func (s *Session) syncPiecePrioritiesWithCompletion(complete []bool) {
	if s.stopped.Load() || s.initialSeed || s.currentPhase() != phaseDownloading {
		return
	}
	s.prioMu.Lock()
	defer s.prioMu.Unlock()

	if s.stopped.Load() || s.initialSeed || s.currentPhase() != phaseDownloading {
		return
	}
	s.mu.RLock()
	tor := s.tor
	layout := s.layout
	mask := slices.Clone(s.selectedMask)
	selectedFiles := slices.Clone(s.selectedFiles)
	filePriorities := slices.Clone(s.filePriorities)
	sequential := s.opts.SequentialDownload
	s.mu.RUnlock()

	if tor == nil || layout == nil || tor.Info() == nil {
		return
	}
	if sequential && len(complete) < layout.numPieces {
		complete = snapshotPieceCompletion(tor, layout.numPieces)
	}
	desired := computePiecePriorities(layout, mask, selectedFiles, filePriorities, complete, sequential)
	s.lastPiecePrio = applyComputedPiecePriorities(tor, desired, s.lastPiecePrio)
}

func filterHTTPWebSeedURIs(uris []string) []string {
	var out []string
	for _, raw := range uris {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Host == "" {
			continue
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme == "http" || scheme == "https" {
			out = append(out, raw)
		}
	}
	return out
}
