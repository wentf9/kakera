package scheduler

import (
	"errors"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/pathalg"
)

func TestConflictDestWithPart_NoSelfCollisionAt250B(t *testing.T) {
	base250 := strings.Repeat("a", 246) + " (1)"
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		cand, err := pathalg.ParseLocalRootedDestFor("pkg/"+base250, flavor)
		if err != nil {
			t.Fatalf("ParseLocalRootedDestFor(%s): %v", flavor, err)
		}
		alt1, part1, err := conflictDestWithPart(cand, 1, flavor, ".part")
		if err != nil {
			t.Fatalf("conflictDestWithPart(%s, attempt=1): %v", flavor, err)
		}
		if alt1.Equal(cand) {
			t.Fatalf("conflictDestWithPart(%s, attempt=1) self-collided: %q", flavor, alt1.SlashPath())
		}
		if !alt1.IsValid() || !part1.IsValid() || len(part1.Base()) > pathalg.MaxComponentBytes {
			t.Fatalf("conflictDestWithPart(%s, attempt=1) invalid: alt=%q part=%q", flavor, alt1.SlashPath(), part1.SlashPath())
		}
		alt2, part2, err := conflictDestWithPart(cand, 2, flavor, ".part")
		if err != nil {
			t.Fatalf("conflictDestWithPart(%s, attempt=2): %v", flavor, err)
		}
		if alt2.Equal(cand) || alt2.Equal(alt1) || part2.Equal(part1) {
			t.Fatalf("conflictDestWithPart(%s, attempt=2) collided: alt1=%q alt2=%q", flavor, alt1.SlashPath(), alt2.SlashPath())
		}
	}
}

func TestOrderSameDirPlans_ChainAndCycleFailClosed(t *testing.T) {
	flavor := pathalg.LocalPathFlavorPOSIX
	dir, err := pathalg.ParseLocalDirFor("/dl", flavor)
	if err != nil {
		t.Fatal(err)
	}
	mustRel := func(s string) pathalg.LocalRootedDest {
		d, pErr := pathalg.ParseLocalRootedDestFor(s, flavor)
		if pErr != nil {
			t.Fatalf("ParseLocalRootedDestFor(%q): %v", s, pErr)
		}
		return d
	}

	chain := []fileCommitPlan{
		{fileSliceIdx: 0, fileIndex: 1, partDest: mustRel("pkg/f.part.part.part"), finalDest: mustRel("pkg/f.part.part")},
		{fileSliceIdx: 1, fileIndex: 2, partDest: mustRel("pkg/f.part.part"), finalDest: mustRel("pkg/f.part")},
		{fileSliceIdx: 2, fileIndex: 3, partDest: mustRel("pkg/f.part"), finalDest: mustRel("pkg/f")},
	}
	ordered, err := orderSameDirPlans(dir, dir, chain)
	if err != nil {
		t.Fatalf("orderSameDirPlans(chain): %v", err)
	}
	if len(ordered) != 3 || ordered[0].fileIndex != 3 || ordered[1].fileIndex != 2 || ordered[2].fileIndex != 1 {
		t.Fatalf("chain order = [%d, %d, %d], want [3, 2, 1]", ordered[0].fileIndex, ordered[1].fileIndex, ordered[2].fileIndex)
	}

	cyclic := []fileCommitPlan{
		{fileSliceIdx: 0, fileIndex: 1, partDest: mustRel("pkg/a"), finalDest: mustRel("pkg/b")},
		{fileSliceIdx: 1, fileIndex: 2, partDest: mustRel("pkg/b"), finalDest: mustRel("pkg/a")},
	}
	if _, err := orderSameDirPlans(dir, dir, cyclic); !errors.Is(err, ErrFileConflict) {
		t.Fatalf("orderSameDirPlans(cyclic) err = %v, want ErrFileConflict", err)
	}
}
