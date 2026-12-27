package pathalg

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzValidateAndSanitizePOSIX(f *testing.F) {
	seeds := []string{
		"",
		".",
		"..",
		"/",
		"///",
		"../etc/passwd",
		"a/b/c.txt",
		"file\x00name",
		"\xff\xfe\xfd",
		`video:1080p?*"<>|\CON.mkv`,
		"CON",
		"NUL.txt",
		"trailing. ",
		strings.Repeat("a", 300) + ".tar.gz",
		strings.Repeat("a", 251) + " (1)",
		strings.Repeat("a", 247) + " (1).txt",
		"aaaa (1)." + strings.Repeat("b", 238) + " (10000)",
		strings.Repeat("a", 246) + " (1)",
		strings.Repeat("汉", 100) + ".mkv",
		strings.Repeat("😀", 80) + ".bin",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		assertSanitizeFuzzInvariants(t, raw, LocalPathFlavorPOSIX)
	})
}

func assertSanitizeFuzzInvariants(t *testing.T, raw string, flavor LocalPathFlavor) {
	t.Helper()
	sanitized := SanitizeFileNameFor(raw, flavor)
	if err := ValidateLocalComponentFor(sanitized, flavor); err != nil {
		t.Fatalf("%v sanitized %q (from %q) failed validation: %v", flavor, sanitized, raw, err)
	}
	if len(sanitized) > MaxComponentBytes || !utf8.ValidString(sanitized) {
		t.Fatalf("%v sanitized %q violates bounds/UTF-8", flavor, sanitized)
	}
	if again := SanitizeFileNameFor(sanitized, flavor); again != sanitized {
		t.Fatalf("%v sanitize not idempotent: %q -> %q -> %q", flavor, raw, sanitized, again)
	}
	assertConflictInvariants(t, sanitized, MaxComponentBytes, flavor)

	maxLenSuffix := "." + strings.Repeat("p", MaxComponentBytes-MinPartSuffixHeadroom-1)
	for _, partSuffix := range []string{".part", ".1", ".n.part", maxLenSuffix} {
		if err := ValidatePartSuffixFor(partSuffix, MinPartSuffixHeadroom, flavor); err != nil {
			t.Fatalf("%v ValidatePartSuffixFor(%q) failed: %v", flavor, partSuffix, err)
		}
		budget := MaxComponentBytes - len(partSuffix)
		budgeted := SanitizeFileNameWithMaxBytesFor(raw, budget, flavor)
		if len(budgeted) > budget {
			t.Fatalf("%v budgeted %q len=%d > %d", flavor, budgeted, len(budgeted), budget)
		}
		dest, err := LocalRootedDestFromComponentsFor(flavor, budgeted)
		if err != nil {
			t.Fatalf("%v budgeted %q failed dest construction: %v", flavor, budgeted, err)
		}
		if _, err := dest.WithSuffix(partSuffix); err != nil {
			t.Fatalf("%v budgeted %q failed WithSuffix(%q): %v", flavor, budgeted, partSuffix, err)
		}
		if partSuffix == ".part" || partSuffix == maxLenSuffix {
			c1 := assertConflictInvariants(t, budgeted, budget, flavor)
			altDest, err := dest.WithBase(c1)
			if err != nil {
				t.Fatalf("%v conflict dest WithBase(%q) failed: %v", flavor, c1, err)
			}
			if _, err := altDest.WithSuffix(partSuffix); err != nil {
				t.Fatalf("%v conflict dest %q failed WithSuffix(%q): %v", flavor, c1, partSuffix, err)
			}
		}
	}
}

func assertConflictInvariants(t *testing.T, base string, maxBytes int, flavor LocalPathFlavor) string {
	t.Helper()
	attempts := []int{1, 2, 10000}
	seen := make(map[string]int, len(attempts))
	var first string
	for _, attempt := range attempts {
		resolved, err := ResolveConflictNameWithMaxBytesFor(base, attempt, maxBytes, flavor)
		if err != nil {
			t.Fatalf("%v ResolveConflictNameWithMaxBytesFor(%q, %d, %d) failed: %v", flavor, base, attempt, maxBytes, err)
		}
		if err := ValidateLocalComponentFor(resolved, flavor); err != nil {
			t.Fatalf("%v conflict name %q failed validation: %v", flavor, resolved, err)
		}
		if len(resolved) > maxBytes || !utf8.ValidString(resolved) {
			t.Fatalf("%v conflict name %q violates maxBytes=%d or UTF-8", flavor, resolved, maxBytes)
		}
		if resolved == base {
			t.Fatalf("%v conflict name self-collided for base=%q attempt=%d maxBytes=%d", flavor, base, attempt, maxBytes)
		}
		if prevAttempt, dup := seen[resolved]; dup {
			t.Fatalf("%v conflict attempts %d and %d collided to %q for base=%q maxBytes=%d", flavor, prevAttempt, attempt, resolved, base, maxBytes)
		}
		seen[resolved] = attempt
		if attempt == 1 {
			first = resolved
		}
	}
	return first
}

func FuzzValidateAndSanitizeWindows(f *testing.F) {
	seeds := []string{
		"",
		".",
		"..",
		"/",
		`\`,
		"CON",
		"COM",
		"LPT",
		"co",
		"au",
		"nu",
		"pr",
		"con.txt",
		"CON .txt",
		"CONOUT$.bin",
		"COM\u00b9.log",
		"LPT\u00b3",
		`C:\Windows\System32:ads`,
		"trailing...",
		"trailing   ",
		"CON" + strings.Repeat(" ", 260) + "x",
		"CON." + strings.Repeat("a", 260),
		strings.Repeat("a", 251) + " (1)",
		strings.Repeat("a", 247) + " (1).txt",
		"aaaa (1)." + strings.Repeat("b", 238) + " (10000)",
		strings.Repeat("a", 246) + " (1)",
		"a\x00\x01\x1fb",
		"\xff\xfe",
		strings.Repeat("汉", 100) + ".mp4",
		strings.Repeat("😀", 80) + ".zip",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		assertSanitizeFuzzInvariants(t, raw, LocalPathFlavorWindows)
	})
}

func FuzzParseLocalRootedDest(f *testing.F) {
	seeds := []string{
		"",
		"file.txt",
		"dir/sub/file.mp4",
		`dir\sub\file.mp4`,
		"../escape",
		`a\..\b`,
		"/abs/path",
		"trailing/",
		"a//b",
		"dir/CON/file.txt",
		"dir:1/file?*.mkv",
		"a\x00b",
		"\xff/bad",
	}
	for _, s := range seeds {
		f.Add(s, uint8(LocalPathFlavorPOSIX))
		f.Add(s, uint8(LocalPathFlavorWindows))
		f.Add(s, uint8(LocalPathFlavorInvalid))
	}
	f.Fuzz(func(t *testing.T, raw string, rawFlavor uint8) {
		flavor := LocalPathFlavor(rawFlavor % 4)
		dest, err := ParseLocalRootedDestFor(raw, flavor)
		if !flavor.IsValid() {
			if err == nil || dest.IsValid() {
				t.Fatalf("invalid flavor %v accepted %q", flavor, raw)
			}
			return
		}
		if err != nil {
			if dest.IsValid() {
				t.Fatalf("failed parse returned valid dest for %q", raw)
			}
			return
		}
		assertParsedRootedDestInvariants(t, dest, flavor)
	})
}

func assertParsedRootedDestInvariants(t *testing.T, dest LocalRootedDest, flavor LocalPathFlavor) {
	t.Helper()
	if !dest.IsValid() || dest.Flavor() != flavor {
		t.Fatalf("parsed dest invalid or wrong flavor: %+v", dest)
	}
	segs := dest.Segments()
	if len(segs) == 0 {
		t.Fatalf("parsed dest %q has empty segments", dest.SlashPath())
	}
	for _, seg := range segs {
		if err := ValidateLocalComponentFor(seg, flavor); err != nil {
			t.Fatalf("parsed dest %q segment %q fails component validation: %v", dest.SlashPath(), seg, err)
		}
	}
	reparsed, err := ParseLocalRootedDestFor(dest.SlashPath(), flavor)
	if err != nil || !dest.Equal(reparsed) {
		t.Fatalf("round-trip ParseLocalRootedDestFor(%q) failed: (%v, %v)", dest.SlashPath(), reparsed, err)
	}
	rebuilt, err := LocalRootedDestFromComponentsFor(flavor, segs...)
	if err != nil || !dest.Equal(rebuilt) {
		t.Fatalf("round-trip FromComponents(%q) failed: (%v, %v)", segs, rebuilt, err)
	}
}
