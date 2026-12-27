package bt

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func TestComputePiecePriorities_NonSequentialTiersAndBoundary(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("without_low_tier_boundary_and_padding", func(t *testing.T) {
		layoutNoLow := &torrentLayout{
			pieceLength: 100,
			numPieces:   5,
			totalLength: 500,
			files: []layoutFile{
				{index: 0, offset: 0, length: 150, selected: true, priority: task.FilePriorityNormal},
				{index: 1, offset: 150, length: 150, selected: true, priority: task.FilePriorityHigh},
				{index: 2, offset: 300, length: 100, selected: true, priority: task.FilePriorityHighest},
				{index: 3, offset: 400, length: 100, selected: false, isPadding: true, priority: task.FilePriorityHighest},
			},
		}
		maskNoLow := []bool{true, true, true, true, false}
		selNoLow := []bool{true, true, true, false}
		gotNoLow := computePiecePriorities(layoutNoLow, maskNoLow, selNoLow, nil, nil, false)
		wantNoLow := []types.PiecePriority{
			types.PiecePriorityNormal,
			types.PiecePriorityHigh,
			types.PiecePriorityHigh,
			types.PiecePriorityNext,
			types.PiecePriorityNone,
		}
		if !slices.Equal(gotNoLow, wantNoLow) {
			t.Fatalf("non-seq without Low = %v, want %v", gotNoLow, wantNoLow)
		}
	})

	layoutWithLow := &torrentLayout{
		pieceLength: 100,
		numPieces:   5,
		totalLength: 500,
		files: []layoutFile{
			{index: 0, offset: 0, length: 100, selected: true, priority: task.FilePriorityLow},
			{index: 1, offset: 100, length: 100, selected: true, priority: task.FilePriorityNormal},
			{index: 2, offset: 200, length: 100, selected: true, priority: task.FilePriorityHigh},
			{index: 3, offset: 300, length: 100, selected: true, priority: task.FilePriorityHighest},
			{index: 4, offset: 400, length: 100, selected: false, priority: task.FilePriorityHighest},
		},
	}
	maskWithLow := []bool{true, true, true, true, false}
	selWithLow := []bool{true, true, true, true, false}

	t.Run("with_low_tier_shifts_up_by_one", func(t *testing.T) {
		gotWithLow := computePiecePriorities(layoutWithLow, maskWithLow, selWithLow, nil, nil, false)
		wantWithLow := []types.PiecePriority{
			types.PiecePriorityNormal,
			types.PiecePriorityHigh,
			types.PiecePriorityNext,
			types.PiecePriorityNow,
			types.PiecePriorityNone,
		}
		if !slices.Equal(gotWithLow, wantWithLow) {
			t.Fatalf("non-seq with Low = %v, want %v", gotWithLow, wantWithLow)
		}
	})

	t.Run("priority_override_vector_takes_precedence", func(t *testing.T) {
		override := []int{task.FilePriorityNormal, task.FilePriorityNormal, task.FilePriorityNormal, task.FilePriorityHighest, 0}
		gotOverride := computePiecePriorities(layoutWithLow, maskWithLow, selWithLow, override, nil, false)
		wantOverride := []types.PiecePriority{
			types.PiecePriorityNormal,
			types.PiecePriorityNormal,
			types.PiecePriorityNormal,
			types.PiecePriorityNext,
			types.PiecePriorityNone,
		}
		if !slices.Equal(gotOverride, wantOverride) {
			t.Fatalf("non-seq override = %v, want %v", gotOverride, wantOverride)
		}
	})
}

func TestComputePiecePriorities_SequentialTierHandoffAndDefaultRegression(t *testing.T) {
	defer goleak.VerifyNone(t)

	layout := &torrentLayout{
		pieceLength: 100,
		numPieces:   12,
		totalLength: 1200,
		files: []layoutFile{
			{index: 0, offset: 0, length: 900, selected: true, priority: task.FilePriorityHighest},
			{index: 1, offset: 900, length: 300, selected: true, priority: task.FilePriorityNormal},
		},
	}
	mask := slices.Repeat([]bool{true}, 12)
	sel := []bool{true, true}
	complete := make([]bool, 12)

	t.Run("top_tier_boosts_isolated_from_lower_tier", func(t *testing.T) {
		got := computePiecePriorities(layout, mask, sel, nil, complete, true)
		want := []types.PiecePriority{
			types.PiecePriorityNow,
			types.PiecePriorityNext,
			types.PiecePriorityNext,
			types.PiecePriorityReadahead,
			types.PiecePriorityReadahead,
			types.PiecePriorityReadahead,
			types.PiecePriorityReadahead,
			types.PiecePriorityHigh,
			types.PiecePriorityNow,
			types.PiecePriorityNormal,
			types.PiecePriorityNormal,
			types.PiecePriorityNormal,
		}
		if !slices.Equal(got, want) {
			t.Fatalf("sequential tier 1 = %v, want %v", got, want)
		}
	})

	t.Run("tier_handoff_when_top_tier_completes", func(t *testing.T) {
		for i := range 9 {
			complete[i] = true
		}
		gotAfter := computePiecePriorities(layout, mask, sel, nil, complete, true)
		if gotAfter[9] != types.PiecePriorityNow ||
			gotAfter[10] != types.PiecePriorityNext ||
			gotAfter[11] != types.PiecePriorityNow {
			t.Fatalf("sequential tier handoff = %v, want [9]=Now [10]=Next [11]=Now", gotAfter[9:])
		}
	})

	t.Run("all_default_priority_preserves_original_window", func(t *testing.T) {
		single := &torrentLayout{
			pieceLength: 100,
			numPieces:   10,
			totalLength: 1000,
			files:       []layoutFile{{index: 0, offset: 0, length: 1000, selected: true}},
		}
		gotDefault := computePiecePriorities(single, slices.Repeat([]bool{true}, 10), []bool{true}, []int{0}, make([]bool, 10), true)
		wantDefault := []types.PiecePriority{
			types.PiecePriorityNow,
			types.PiecePriorityNext,
			types.PiecePriorityNext,
			types.PiecePriorityReadahead,
			types.PiecePriorityReadahead,
			types.PiecePriorityReadahead,
			types.PiecePriorityReadahead,
			types.PiecePriorityNormal,
			types.PiecePriorityNormal,
			types.PiecePriorityNow,
		}
		if !slices.Equal(gotDefault, wantDefault) {
			t.Fatalf("all-default sequential = %v, want %v", gotDefault, wantDefault)
		}
	})
}

func TestBuildTorrentLayoutAndResolvedMetadata_PreservesPriorities(t *testing.T) {
	defer goleak.VerifyNone(t)

	info := &metainfo.Info{
		Name:        "album",
		PieceLength: 16384,
		Pieces:      make([]byte, 20),
		Files: []metainfo.FileInfo{
			{Path: []string{"a.bin"}, Length: 100},
			{Path: []string{".pad", "64"}, Length: 64, Attr: "p"},
			{Path: []string{"b.bin"}, Length: 200},
		},
	}
	destA, err := pathalg.ParseLocalRootedDestFor("album/a (1).bin", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	destPad, err := pathalg.ParseLocalRootedDestFor("album/.pad/64", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	destB, err := pathalg.ParseLocalRootedDestFor("album/b.bin", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	existing := []task.TaskFile{
		{Index: 0, RelPath: destA, Length: 100, Selected: true, Priority: task.FilePriorityHighest},
		{Index: 1, RelPath: destPad, Length: 64, Selected: false, Priority: task.FilePriorityHigh},
		{Index: 2, RelPath: destB, Length: 200, Selected: true, Priority: task.FilePriorityLow},
	}

	layout, err := buildTorrentLayout(info, option.EffectiveTaskOptions{}, existing, ".part", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	if layout.taskFiles[0].Index != 0 || !layout.files[0].relPath.Equal(destA) {
		t.Fatalf("resume failed to preserve 0-based existingFiles[0]: index=%d relPath=%s want (0, %s)",
			layout.taskFiles[0].Index, layout.files[0].relPath.SlashPath(), destA.SlashPath())
	}
	if layout.files[0].priority != 2 || layout.files[1].priority != 0 || layout.files[2].priority != -1 {
		t.Fatalf("layout.files priorities = (%d, %d, %d), want (2, 0, -1)",
			layout.files[0].priority, layout.files[1].priority, layout.files[2].priority)
	}
	if layout.taskFiles[0].Priority != 2 || layout.taskFiles[1].Priority != 0 || layout.taskFiles[2].Priority != -1 {
		t.Fatalf("layout.taskFiles priorities = (%d, %d, %d), want (2, 0, -1)",
			layout.taskFiles[0].Priority, layout.taskFiles[1].Priority, layout.taskFiles[2].Priority)
	}

	initPrios := resolveInitialFilePriorities(layout, []int{task.FilePriorityHigh, task.FilePriorityHighest, task.FilePriorityNormal})
	if !slices.Equal(initPrios, []int{1, 0, 0}) {
		t.Fatalf("resolveInitialFilePriorities = %v, want [1 0 0]", initPrios)
	}
	meta := buildResolvedMetadata(layout, []bool{true, false, true}, initPrios, nil)
	if meta.Files[0].Priority != 1 || meta.Files[1].Priority != 0 || meta.Files[2].Priority != 0 {
		t.Fatalf("buildResolvedMetadata priorities = (%d, %d, %d), want (1, 0, 0)",
			meta.Files[0].Priority, meta.Files[1].Priority, meta.Files[2].Priority)
	}
}

func TestSessionUpdateOptions_FilePrioritiesLifecycleAndLocks(t *testing.T) {
	defer goleak.VerifyNone(t)

	clk := newManualClock(time.Unix(0, 0))
	sess := &Session{
		valid:     true,
		dlLimiter: newByteRateLimiter(clk, 0),
		ulLimiter: newUploadRateLimiter(0),
	}
	if err := sess.UpdateOptions(ports.SessionUpdate{
		FilePriorities: algebraic.Some([]int{task.FilePriorityHighest, task.FilePriorityHigh}),
	}); err != nil {
		t.Fatalf("phaseInitializing UpdateOptions: %v", err)
	}
	sess.mu.RLock()
	gotInit := slices.Clone(sess.filePriorities)
	sess.mu.RUnlock()
	if !slices.Equal(gotInit, []int{2, 1}) {
		t.Fatalf("phaseInitializing filePriorities = %v, want [2 1]", gotInit)
	}

	sess.mu.Lock()
	sess.layout = &torrentLayout{
		numPieces:   2,
		pieceLength: 100,
		files: []layoutFile{
			{index: 0, offset: 0, length: 100, selected: true},
			{index: 1, offset: 100, length: 100, selected: false, isPadding: true},
		},
	}
	sess.phase.Store(int32(phaseDownloading))
	sess.mu.Unlock()

	if err := sess.UpdateOptions(ports.SessionUpdate{
		FilePriorities: algebraic.Some([]int{1}),
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("length mismatch err = %v, want ErrInvalidArgument", err)
	}
	if err := sess.UpdateOptions(ports.SessionUpdate{
		FilePriorities: algebraic.Some([]int{task.FilePriorityLow, task.FilePriorityHighest}),
	}); err != nil {
		t.Fatalf("phaseDownloading UpdateOptions: %v", err)
	}
	sess.mu.RLock()
	gotDL := slices.Clone(sess.filePriorities)
	sess.mu.RUnlock()
	if !slices.Equal(gotDL, []int{-1, 0}) {
		t.Fatalf("phaseDownloading filePriorities = %v, want [-1 0]", gotDL)
	}

	for _, p := range []btSessionPhase{phaseFinalizing, phaseSeeding, phaseClosed} {
		sess.phase.Store(int32(p))
		err := sess.UpdateOptions(ports.SessionUpdate{
			FilePriorities: algebraic.Some([]int{task.FilePriorityHighest, 0}),
		})
		if !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
			t.Fatalf("phase %s changed priority err = %v, want ErrIllegalState+ErrIllegalTransition", p, err)
		}
		if err := sess.UpdateOptions(ports.SessionUpdate{
			FilePriorities: algebraic.Some([]int{-1, 0}),
		}); err != nil {
			t.Fatalf("phase %s unchanged priority err = %v, want nil", p, err)
		}
	}

	seedSess := &Session{
		valid:       true,
		initialSeed: true,
		dlLimiter:   newByteRateLimiter(clk, 0),
		ulLimiter:   newUploadRateLimiter(0),
	}
	err := seedSess.UpdateOptions(ports.SessionUpdate{
		FilePriorities: algebraic.Some([]int{task.FilePriorityHigh}),
	})
	if !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("initialSeed changed priority err = %v, want ErrIllegalState+ErrIllegalTransition", err)
	}
}
