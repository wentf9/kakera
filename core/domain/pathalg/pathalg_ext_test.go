package pathalg_test

import (
	"testing"

	"github.com/wentf9/kakera/core/domain/pathalg"
)

func TestExternalConsumerFailClosedDefaults(t *testing.T) {
	var flavor pathalg.LocalPathFlavor
	if flavor.IsValid() {
		t.Fatal("zero LocalPathFlavor must be invalid from external package")
	}

	var dir pathalg.LocalDir
	if dir.IsValid() || dir.Raw() != "" || dir.Flavor() != pathalg.LocalPathFlavorInvalid {
		t.Fatalf("zero LocalDir must be fail-closed: valid=%v raw=%q flavor=%v", dir.IsValid(), dir.Raw(), dir.Flavor())
	}

	var dest pathalg.LocalRootedDest
	if dest.IsValid() || dest.SlashPath() != "" || dest.Base() != "" || dest.Segments() != nil {
		t.Fatalf("zero LocalRootedDest must be fail-closed: valid=%v slash=%q", dest.IsValid(), dest.SlashPath())
	}

	pDir, err := pathalg.ParseLocalDirFor("/var/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil || !pDir.IsValid() {
		t.Fatalf("ParseLocalDirFor failed: (%v, %v)", pDir, err)
	}
	pDest, err := pathalg.LocalRootedDestFromComponentsFor(pathalg.LocalPathFlavorPOSIX, "album:2026", "track?1*.flac")
	if err != nil || !pDest.IsValid() {
		t.Fatalf("LocalRootedDestFromComponentsFor failed: (%v, %v)", pDest, err)
	}
	if pDest.SlashPath() != "album:2026/track?1*.flac" {
		t.Fatalf("SlashPath = %q", pDest.SlashPath())
	}
}
