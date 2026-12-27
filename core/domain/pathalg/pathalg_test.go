package pathalg

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLocalPathFlavor(t *testing.T) {
	if LocalPathFlavorInvalid.IsValid() {
		t.Fatal("zero value LocalPathFlavorInvalid must be invalid")
	}
	if got := LocalPathFlavorInvalid.String(); got != "invalid" {
		t.Fatalf("LocalPathFlavorInvalid.String() = %q, want %q", got, "invalid")
	}
	if !LocalPathFlavorPOSIX.IsValid() || LocalPathFlavorPOSIX.String() != "posix" {
		t.Fatalf("LocalPathFlavorPOSIX invalid or bad String(): %v %q", LocalPathFlavorPOSIX.IsValid(), LocalPathFlavorPOSIX.String())
	}
	if !LocalPathFlavorWindows.IsValid() || LocalPathFlavorWindows.String() != "windows" {
		t.Fatalf("LocalPathFlavorWindows invalid or bad String(): %v %q", LocalPathFlavorWindows.IsValid(), LocalPathFlavorWindows.String())
	}
	unknown := LocalPathFlavor(99)
	if unknown.IsValid() || unknown.String() != "invalid" {
		t.Fatalf("unknown flavor must be fail-closed: valid=%v str=%q", unknown.IsValid(), unknown.String())
	}
}

func TestValidateLocalComponentForPOSIXExplicitlyAllowsNativeNames(t *testing.T) {
	allowed := []string{
		"video:1080p.mkv",
		"what?.txt",
		"glob*.tar.gz",
		`quoted"name".mp4`,
		"angle<brackets>.bin",
		"pipe|name.dat",
		`back\slash\name.txt`,
		"trailing.",
		"trailing...",
		"trailing ",
		"   ",
		"...",
		"CON",
		"con",
		"CON.txt",
		"PRN",
		"AUX",
		"NUL",
		"NUL.tar.gz",
		"CONIN$",
		"CONOUT$",
		"COM1",
		"COM9",
		"COM\u00b9",
		"LPT1",
		"LPT\u00b3",
		"tab\tname",
		"newline\nname",
		"C:\\Users\\fake",
		"中文文件名:测试?*.mkv",
		strings.Repeat("a", MaxComponentBytes),
	}
	for _, name := range allowed {
		if err := ValidateLocalComponentFor(name, LocalPathFlavorPOSIX); err != nil {
			t.Errorf("ValidateLocalComponentFor(%q, POSIX) unexpectedly failed: %v", name, err)
		}
	}
}

func TestValidateLocalComponentForPOSIXRejectsUniversalViolations(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		wantErr error
	}{
		{"empty", "", ErrEmptyPath},
		{"dot", ".", ErrPathTraversal},
		{"dotdot", "..", ErrPathTraversal},
		{"slash", "a/b", ErrInvalidComponent},
		{"leading_slash", "/a", ErrInvalidComponent},
		{"trailing_slash", "a/", ErrInvalidComponent},
		{"nul", "a\x00b", ErrContainsNUL},
		{"invalid_utf8", "bad\xffutf8", ErrInvalidUTF8},
		{"too_long", strings.Repeat("a", MaxComponentBytes+1), ErrComponentTooLong},
		{"too_long_utf8", strings.Repeat("汉", 86), ErrComponentTooLong},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLocalComponentFor(tc.input, LocalPathFlavorPOSIX)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateLocalComponentFor(%q, POSIX) = %v, want %v", tc.input, err, tc.wantErr)
			}
		})
	}
	if err := ValidateLocalComponentFor("ok.txt", LocalPathFlavorInvalid); !errors.Is(err, ErrInvalidFlavor) {
		t.Fatalf("invalid flavor err = %v, want %v", err, ErrInvalidFlavor)
	}
}

func TestValidateLocalComponentForWindowsRules(t *testing.T) {
	valid := []struct {
		name  string
		input string
	}{
		{"report_pdf", "report.pdf"},
		{"dotfile", ".gitignore"},
		{"parens_double_ext", "file (1).tar.gz"},
		{"com0", "COM0"},
		{"lpt0", "LPT0"},
		{"com10", "COM10"},
		{"lpt10", "LPT10"},
		{"conn", "CONN"},
		{"subslice_on_x", "CON.x"[1:]},
		{"leading_space_con", " CON"},
		{"kelvin_sign_no_ascii_fold", "CO\u212A"},
		{"long_s_no_ascii_fold", "PR\u017F"},
		{"non_ascii_o_umlaut", "C\u00d6N"},
		{"non_ascii_space_before_dot", "CON\u2000.txt"},
		{"con_prefix_longer_stem", "console.txt"},
		{"superscript_4_not_reserved", "com\u2074.txt"},
		{"cjk_unicode", "中文文件.mkv"},
		{"del_0x7f_allowed_on_ntfs", "file\x7fname"},
		{"interior_dots", "a.b.c"},
		{"leading_spaces", "  leading.docx"},
		{"max_component_bytes", strings.Repeat("a", MaxComponentBytes)},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateLocalComponentFor(tc.input, LocalPathFlavorWindows); err != nil {
				t.Errorf("ValidateLocalComponentFor(%q, Windows) unexpectedly failed: %v", tc.input, err)
			}
		})
	}

	rejected := []struct {
		name    string
		input   string
		wantErr error
	}{
		{"empty", "", ErrEmptyPath},
		{"dot", ".", ErrPathTraversal},
		{"dotdot", "..", ErrPathTraversal},
		{"slash", "a/b", ErrInvalidComponent},
		{"backslash", `a\b`, ErrInvalidComponent},
		{"nul", "a\x00b", ErrContainsNUL},
		{"ctrl_01", "a\x01b", ErrInvalidComponent},
		{"ctrl_1f", "a\x1fb", ErrInvalidComponent},
		{"ctrl_tab", "a\tb", ErrInvalidComponent},
		{"ctrl_nl", "a\nb", ErrInvalidComponent},
		{"lt", "a<b", ErrInvalidComponent},
		{"gt", "a>b", ErrInvalidComponent},
		{"colon_ads", "file.txt:stream:$DATA", ErrInvalidComponent},
		{"quote", `a"b`, ErrInvalidComponent},
		{"pipe", "a|b", ErrInvalidComponent},
		{"question", "a?b", ErrInvalidComponent},
		{"star", "a*b", ErrInvalidComponent},
		{"trailing_dot", "file.", ErrInvalidComponent},
		{"trailing_space", "file ", ErrInvalidComponent},
		{"only_dots", "...", ErrInvalidComponent},
		{"only_spaces", "   ", ErrInvalidComponent},
		{"invalid_utf8", "bad\xfe.txt", ErrInvalidUTF8},
		{"too_long", strings.Repeat("x", MaxComponentBytes+1), ErrComponentTooLong},
		{"CON", "CON", ErrReservedName},
		{"con_lower", "con", ErrReservedName},
		{"CoN_ext", "CoN.txt", ErrReservedName},
		{"CON_space_ext", "CON .txt", ErrReservedName},
		{"CON_multi_space_ext", "CON   .tar.gz", ErrReservedName},
		{"PRN", "PRN", ErrReservedName},
		{"PRN_ext", "prn.log", ErrReservedName},
		{"AUX", "AUX", ErrReservedName},
		{"NUL", "NUL", ErrReservedName},
		{"NUL_ext", "nul.bin", ErrReservedName},
		{"CONIN$", "CONIN$", ErrReservedName},
		{"conin$_ext", "conin$.txt", ErrReservedName},
		{"CONOUT$", "CONOUT$", ErrReservedName},
		{"conout$_ext", "ConOut$.bin", ErrReservedName},
		{"COM1", "COM1", ErrReservedName},
		{"COM9", "com9.dat", ErrReservedName},
		{"LPT1", "LPT1", ErrReservedName},
		{"LPT9", "lpt9.dat", ErrReservedName},
		{"COM_sup1", "COM\u00b9", ErrReservedName},
		{"COM_sup2_ext", "com\u00b2.txt", ErrReservedName},
		{"COM_sup3", "Com\u00b3", ErrReservedName},
		{"LPT_sup1", "LPT\u00b9", ErrReservedName},
		{"LPT_sup2", "lpt\u00b2.log", ErrReservedName},
		{"LPT_sup3", "LpT\u00b3", ErrReservedName},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLocalComponentFor(tc.input, LocalPathFlavorWindows)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateLocalComponentFor(%q, Windows) = %v, want %v", tc.input, err, tc.wantErr)
			}
		})
	}
}

func TestParseLocalDirForPOSIX(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{"/", "/"},
		{"///", "/"},
		{"/downloads", "/downloads"},
		{"/downloads/", "/downloads"},
		{"/var//lib///kakera/", "/var/lib/kakera"},
		{"/mnt/nas:1/CON/dir?*", "/mnt/nas:1/CON/dir?*"},
		{`/mnt/has\backslash/trailing.`, `/mnt/has\backslash/trailing.`},
	}
	for _, tc := range valid {
		d, err := ParseLocalDirFor(tc.raw, LocalPathFlavorPOSIX)
		if err != nil {
			t.Fatalf("ParseLocalDirFor(%q, POSIX) error = %v", tc.raw, err)
		}
		if !d.IsValid() || d.Flavor() != LocalPathFlavorPOSIX || d.Raw() != tc.want || d.String() != tc.want {
			t.Fatalf("ParseLocalDirFor(%q, POSIX) = (%v, %q), want %q", tc.raw, d.Flavor(), d.Raw(), tc.want)
		}
	}

	invalid := []struct {
		raw     string
		wantErr error
	}{
		{"", ErrEmptyPath},
		{"downloads", ErrNotAbsolute},
		{"./downloads", ErrNotAbsolute},
		{"../downloads", ErrNotAbsolute},
		{"/downloads/..", ErrPathTraversal},
		{"/downloads/../etc", ErrPathTraversal},
		{"/downloads/./sub", ErrPathTraversal},
		{"/bad\x00dir", ErrContainsNUL},
		{"/bad\xffdir", ErrInvalidUTF8},
		{"/" + strings.Repeat("a", MaxComponentBytes+1), ErrComponentTooLong},
	}
	for _, tc := range invalid {
		if d, err := ParseLocalDirFor(tc.raw, LocalPathFlavorPOSIX); !errors.Is(err, tc.wantErr) || d.IsValid() {
			t.Fatalf("ParseLocalDirFor(%q, POSIX) = (%v, %v), want %v", tc.raw, d, err, tc.wantErr)
		}
	}
}

func TestParseLocalDirForWindows(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{`C:\`, `C:\`},
		{`c:/`, `C:\`},
		{`c:\Users\Alice\Downloads`, `C:\Users\Alice\Downloads`},
		{`d:/Downloads/Kakera/`, `D:\Downloads\Kakera`},
		{`E:\a\\b/c\`, `E:\a\b\c`},
		{`Z:\中文目录\sub`, `Z:\中文目录\sub`},
	}
	for _, tc := range valid {
		d, err := ParseLocalDirFor(tc.raw, LocalPathFlavorWindows)
		if err != nil {
			t.Fatalf("ParseLocalDirFor(%q, Windows) error = %v", tc.raw, err)
		}
		if !d.IsValid() || d.Flavor() != LocalPathFlavorWindows || d.Raw() != tc.want {
			t.Fatalf("ParseLocalDirFor(%q, Windows) = (%v, %q), want %q", tc.raw, d.Flavor(), d.Raw(), tc.want)
		}
	}

	invalid := []struct {
		raw     string
		wantErr error
	}{
		{"", ErrEmptyPath},
		{"downloads", ErrNotAbsolute},
		{`\Users\Alice`, ErrNotAbsolute},
		{`/Users/Alice`, ErrNotAbsolute},
		{`C:`, ErrNotAbsolute},
		{`C:relative\dir`, ErrNotAbsolute},
		{`1:\bad`, ErrNotAbsolute},
		{`\\server\share\dir`, ErrInvalidDir},
		{`//server/share/dir`, ErrInvalidDir},
		{`\/server\share`, ErrInvalidDir},
		{`/\server/share`, ErrInvalidDir},
		{`\\?\C:\Users`, ErrInvalidDir},
		{`\/?\C:\Users`, ErrInvalidDir},
		{`\\.\PhysicalDrive0`, ErrInvalidDir},
		{`/\.\PhysicalDrive0`, ErrInvalidDir},
		{`\??\C:\Users`, ErrInvalidDir},
		{`\??/C:/Users`, ErrInvalidDir},
		{`/??\C:\Users`, ErrInvalidDir},
		{`/??/C:/Users`, ErrInvalidDir},
		{`C:\Users\..\Admin`, ErrPathTraversal},
		{`C:\Users\.\Admin`, ErrPathTraversal},
		{`C:\CON\sub`, ErrReservedName},
		{`C:\bad:ads\sub`, ErrInvalidComponent},
		{`C:\trailing.\sub`, ErrInvalidComponent},
		{`C:\bad` + "\x00" + `dir`, ErrContainsNUL},
		{`C:\bad` + "\xff" + `dir`, ErrInvalidUTF8},
	}
	for _, tc := range invalid {
		if d, err := ParseLocalDirFor(tc.raw, LocalPathFlavorWindows); !errors.Is(err, tc.wantErr) || d.IsValid() {
			t.Fatalf("ParseLocalDirFor(%q, Windows) = (%v, %v), want %v", tc.raw, d, err, tc.wantErr)
		}
	}
}

func TestLocalDirEqualityAndZeroValue(t *testing.T) {
	var zero LocalDir
	if zero.IsValid() || zero.Flavor() != LocalPathFlavorInvalid || zero.Raw() != "" || zero.String() != "" {
		t.Fatalf("zero LocalDir must be fail-closed: %+v", zero)
	}
	if zero.Equal(zero) {
		t.Fatal("invalid LocalDir must not compare equal to itself")
	}

	a, err := ParseLocalDirFor("/tmp/Kakera/", LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseLocalDirFor("/tmp//Kakera", LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Equal(b) {
		t.Fatalf("normalized equivalent dirs must be equal: %q vs %q", a.Raw(), b.Raw())
	}
	if a.Equal(zero) {
		t.Fatal("valid dir must not equal zero dir")
	}

	wa, err := ParseLocalDirFor(`c:/Temp/Downloads/`, LocalPathFlavorWindows)
	if err != nil {
		t.Fatal(err)
	}
	wb, err := ParseLocalDirFor(`C:\Temp\Downloads`, LocalPathFlavorWindows)
	if err != nil {
		t.Fatal(err)
	}
	if !wa.Equal(wb) || wa.Equal(a) {
		t.Fatal("Windows normalized dirs should equal each other and never equal POSIX dir")
	}
}

func TestLocalRootedDestZeroAndPOSIX(t *testing.T) {
	var zero LocalRootedDest
	if zero.IsValid() || zero.Flavor() != LocalPathFlavorInvalid || zero.SlashPath() != "" ||
		zero.Base() != "" || zero.Segments() != nil || zero.DirSegments() != nil {
		t.Fatalf("zero LocalRootedDest must be fail-closed: %+v", zero)
	}
	if zero.Equal(zero) {
		t.Fatal("invalid LocalRootedDest must not compare equal")
	}
	if _, err := zero.WithSuffix(".part"); !errors.Is(err, ErrInvalidFlavor) {
		t.Fatalf("zero.WithSuffix error = %v, want %v", err, ErrInvalidFlavor)
	}

	pd, err := ParseLocalRootedDestFor(`dir:1/sub\2/CON?.mkv`, LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor POSIX failed: %v", err)
	}
	if !pd.IsValid() || pd.Flavor() != LocalPathFlavorPOSIX {
		t.Fatalf("unexpected POSIX dest metadata: %+v", pd)
	}
	if pd.SlashPath() != `dir:1/sub\2/CON?.mkv` || pd.Base() != `CON?.mkv` {
		t.Fatalf("unexpected SlashPath=%q Base=%q", pd.SlashPath(), pd.Base())
	}
	segs := pd.Segments()
	wantSegs := []string{"dir:1", `sub\2`, "CON?.mkv"}
	if strings.Join(segs, "|") != strings.Join(wantSegs, "|") {
		t.Fatalf("Segments = %q, want %q", segs, wantSegs)
	}
	segs[0] = "MUTATED"
	if pd.Segments()[0] != "dir:1" {
		t.Fatal("Segments() leaked mutable internal slice")
	}
	dirs := pd.DirSegments()
	if len(dirs) != 2 || dirs[0] != "dir:1" || dirs[1] != `sub\2` {
		t.Fatalf("DirSegments = %q, want [dir:1 sub\\2]", dirs)
	}

	single, err := ParseLocalRootedDestFor("file.bin", LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if single.DirSegments() != nil || single.Base() != "file.bin" {
		t.Fatalf("single dest DirSegments=%v Base=%q", single.DirSegments(), single.Base())
	}
}

func TestLocalRootedDestWindowsAndMutations(t *testing.T) {
	pd, err := ParseLocalRootedDestFor(`dir:1/sub\2/CON?.mkv`, LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	wd, err := ParseLocalRootedDestFor(`movies\2026/clip.mp4`, LocalPathFlavorWindows)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor Windows failed: %v", err)
	}
	if wd.SlashPath() != "movies/2026/clip.mp4" || wd.Base() != "clip.mp4" {
		t.Fatalf("Windows dest SlashPath=%q Base=%q", wd.SlashPath(), wd.Base())
	}
	if wd.Equal(pd) {
		t.Fatal("cross-flavor dests must not compare equal")
	}

	part, err := wd.WithSuffix(".part")
	if err != nil {
		t.Fatalf("WithSuffix(.part) failed: %v", err)
	}
	if part.SlashPath() != "movies/2026/clip.mp4.part" || part.Flavor() != LocalPathFlavorWindows {
		t.Fatalf("unexpected part dest: %q (%v)", part.SlashPath(), part.Flavor())
	}
	for _, badSuffix := range []string{"", "/escape", ".part.", ":ads"} {
		if _, err := wd.WithSuffix(badSuffix); !errors.Is(err, ErrInvalidSuffix) {
			t.Fatalf("Windows WithSuffix(%q) err = %v, want %v", badSuffix, err, ErrInvalidSuffix)
		}
	}
	pPart, err := pd.WithSuffix(":part.")
	if err != nil || pPart.Base() != "CON?.mkv:part." {
		t.Fatalf("POSIX WithSuffix(:part.) = (%v, %v)", pPart, err)
	}

	longDest, err := ParseLocalRootedDestFor(strings.Repeat("a", MaxComponentBytes-2), LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := longDest.WithSuffix(".part"); !errors.Is(err, ErrComponentTooLong) || !errors.Is(err, ErrInvalidSuffix) {
		t.Fatalf("WithSuffix overflow err = %v, want ErrInvalidSuffix+ErrComponentTooLong", err)
	}

	renamed, err := wd.WithBase("clip (1).mp4")
	if err != nil || renamed.SlashPath() != "movies/2026/clip (1).mp4" {
		t.Fatalf("WithBase = (%q, %v)", renamed.SlashPath(), err)
	}
	if _, err := wd.WithBase("CON.mp4"); !errors.Is(err, ErrReservedName) {
		t.Fatalf("Windows WithBase(CON.mp4) err = %v, want %v", err, ErrReservedName)
	}
}

func TestParseLocalRootedDestRejections(t *testing.T) {
	bothBad := []struct {
		raw     string
		wantErr error
	}{
		{"", ErrEmptyPath},
		{"/", ErrPathTraversal},
		{"/a/b", ErrPathTraversal},
		{"a/b/", ErrPathTraversal},
		{"a//b", ErrPathTraversal},
		{".", ErrPathTraversal},
		{"..", ErrPathTraversal},
		{"a/../b", ErrPathTraversal},
		{"a/./b", ErrPathTraversal},
		{"../escape", ErrPathTraversal},
		{"a\x00b/c", ErrContainsNUL},
		{"a\xffb/c", ErrInvalidUTF8},
		{"dir/" + strings.Repeat("x", MaxComponentBytes+1), ErrComponentTooLong},
	}
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		for _, tc := range bothBad {
			if _, err := ParseLocalRootedDestFor(tc.raw, flavor); !errors.Is(err, tc.wantErr) {
				t.Errorf("ParseLocalRootedDestFor(%q, %v) = %v, want %v", tc.raw, flavor, err, tc.wantErr)
			}
		}
	}

	winBad := []struct {
		raw     string
		wantErr error
	}{
		{`\a\b`, ErrPathTraversal},
		{`a\b\`, ErrPathTraversal},
		{`a\\b`, ErrPathTraversal},
		{`a/\b`, ErrPathTraversal},
		{`a\..\b`, ErrPathTraversal},
		{`C:\foo.txt`, ErrInvalidComponent},
		{`dir\CON\file.txt`, ErrReservedName},
		{`dir\file:ads.txt`, ErrInvalidComponent},
		{`dir\trailing.`, ErrInvalidComponent},
	}
	for _, tc := range winBad {
		if _, err := ParseLocalRootedDestFor(tc.raw, LocalPathFlavorWindows); !errors.Is(err, tc.wantErr) {
			t.Errorf("ParseLocalRootedDestFor(%q, Windows) = %v, want %v", tc.raw, err, tc.wantErr)
		}
	}

	if _, err := LocalRootedDestFromComponentsFor(LocalPathFlavorWindows, `a\b`); !errors.Is(err, ErrInvalidComponent) {
		t.Fatalf("Windows component with backslash err = %v, want %v", err, ErrInvalidComponent)
	}
	d, err := LocalRootedDestFromComponentsFor(LocalPathFlavorPOSIX, `a\b`, "CON:1?")
	if err != nil || d.SlashPath() != `a\b/CON:1?` {
		t.Fatalf("POSIX FromComponents = (%q, %v)", d.SlashPath(), err)
	}
	if _, err := LocalRootedDestFromComponentsFor(LocalPathFlavorPOSIX); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("empty components err = %v, want %v", err, ErrEmptyPath)
	}
	if _, err := LocalRootedDestFromComponentsFor(LocalPathFlavorInvalid, "a"); !errors.Is(err, ErrInvalidFlavor) {
		t.Fatalf("invalid flavor err = %v, want %v", err, ErrInvalidFlavor)
	}
}

func TestSanitizeFileNameFor(t *testing.T) {
	if got := SanitizeFileNameFor("file.txt", LocalPathFlavorInvalid); got != "" {
		t.Fatalf("SanitizeFileNameFor with invalid flavor = %q, want empty", got)
	}

	posixCases := []struct {
		raw  string
		want string
	}{
		{`movie: 1080p? [x265]*"<1>|2\3.mkv`, `movie: 1080p? [x265]*"<1>|2\3.mkv`},
		{"CON", "CON"},
		{"NUL.txt", "NUL.txt"},
		{"AUX", "AUX"},
		{"COM1", "COM1"},
		{"trailing. ", "trailing. "},
		{"a/b/c.txt", "a_b_c.txt"},
		{"/report.pdf/", "report.pdf"},
		{"///", DefaultSanitizedFileName},
		{"", DefaultSanitizedFileName},
		{".", DefaultSanitizedFileName},
		{"..", DefaultSanitizedFileName},
		{"/./", DefaultSanitizedFileName},
		{"/../", DefaultSanitizedFileName},
		{"\x00\x01\r\n\x7f", DefaultSanitizedFileName},
		{"hello\x00world\n.txt", "helloworld.txt"},
		{"bad\xff\xfe.bin", "bad.bin"},
		{"\xff\xfe", DefaultSanitizedFileName},
	}
	for _, tc := range posixCases {
		got := SanitizeFileNameFor(tc.raw, LocalPathFlavorPOSIX)
		if got != tc.want {
			t.Errorf("SanitizeFileNameFor(%q, POSIX) = %q, want %q", tc.raw, got, tc.want)
		}
		if err := ValidateLocalComponentFor(got, LocalPathFlavorPOSIX); err != nil {
			t.Errorf("sanitized POSIX output %q failed validation: %v", got, err)
		}
	}

	winCases := []struct {
		raw  string
		want string
	}{
		{`movie: 1080p? [x265]*"<1>|2\3.mkv`, `movie_ 1080p_ [x265]___1__2_3.mkv`},
		{"CON", "_CON"},
		{"con.txt", "_con.txt"},
		{"CON .txt", "_CON .txt"},
		{"NUL.tar.gz", "_NUL.tar.gz"},
		{"COM\u00b9.log", "_COM\u00b9.log"},
		{"CONOUT$", "_CONOUT$"},
		{"trailing. . ", "trailing"},
		{"...", DefaultSanitizedFileName},
		{"   ", DefaultSanitizedFileName},
		{`\\foo\bar.txt\\`, "foo_bar.txt"},
		{"", DefaultSanitizedFileName},
		{".", DefaultSanitizedFileName},
		{"..", DefaultSanitizedFileName},
		{"\x00\x1f", DefaultSanitizedFileName},
		{"CON" + strings.Repeat(" ", 260) + "x", "_CON"},
	}
	for _, tc := range winCases {
		got := SanitizeFileNameFor(tc.raw, LocalPathFlavorWindows)
		if got != tc.want {
			t.Errorf("SanitizeFileNameFor(%q, Windows) = %q, want %q", tc.raw, got, tc.want)
		}
		if err := ValidateLocalComponentFor(got, LocalPathFlavorWindows); err != nil {
			t.Errorf("sanitized Windows output %q failed validation: %v", got, err)
		}
	}

	longUTF8 := strings.Repeat("汉", 100) + ".tar.gz"
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		got := SanitizeFileNameFor(longUTF8, flavor)
		if len(got) > MaxComponentBytes || !utf8.ValidString(got) {
			t.Fatalf("long UTF-8 sanitize (%v) invalid length=%d validUTF8=%v", flavor, len(got), utf8.ValidString(got))
		}
		if !strings.HasSuffix(got, ".gz") {
			t.Fatalf("long UTF-8 sanitize (%v) lost extension: %q", flavor, got)
		}
		if err := ValidateLocalComponentFor(got, flavor); err != nil {
			t.Fatalf("long UTF-8 sanitize (%v) failed validation: %v", flavor, err)
		}
	}

	longReserved := "CON." + strings.Repeat("a", 252)
	gotLongRes := SanitizeFileNameFor(longReserved, LocalPathFlavorWindows)
	if len(gotLongRes) > MaxComponentBytes || !strings.HasPrefix(gotLongRes, "_") {
		t.Fatalf("long reserved sanitize = %q (len %d)", gotLongRes, len(gotLongRes))
	}
	if err := ValidateLocalComponentFor(gotLongRes, LocalPathFlavorWindows); err != nil {
		t.Fatalf("long reserved sanitize failed validation: %v", err)
	}
}

func TestSanitizeFileNameWithMaxBytesForBounds(t *testing.T) {
	for _, badMax := range []int{-10, -1, 0} {
		for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows, LocalPathFlavorInvalid} {
			if got := SanitizeFileNameWithMaxBytesFor("file.txt", badMax, flavor); got != "" {
				t.Fatalf("maxBytes=%d flavor=%v got %q, want empty", badMax, flavor, got)
			}
		}
	}
	if got := SanitizeFileNameWithMaxBytesFor("file.txt", 32, LocalPathFlavorInvalid); got != "" {
		t.Fatalf("invalid flavor got %q, want empty", got)
	}

	huge := strings.Repeat("a", 400) + ".bin"
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		got := SanitizeFileNameWithMaxBytesFor(huge, 1000, flavor)
		if len(got) != MaxComponentBytes || !strings.HasSuffix(got, ".bin") {
			t.Fatalf("clamped maxBytes (%v) got len=%d suffix=.bin? %q", flavor, len(got), got)
		}
		if err := ValidateLocalComponentFor(got, flavor); err != nil {
			t.Fatalf("clamped maxBytes (%v) invalid: %v", flavor, err)
		}
	}

	smallInputs := []string{"", ".", "..", "..x", "CON", "CON   x", "😀", " x", "report.pdf"}
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		for maxB := 1; maxB <= 10; maxB++ {
			assertSmallMaxBytesSanitize(t, smallInputs, maxB, flavor)
		}
	}
}

func assertSmallMaxBytesSanitize(t *testing.T, inputs []string, maxB int, flavor LocalPathFlavor) {
	t.Helper()
	for _, raw := range inputs {
		got := SanitizeFileNameWithMaxBytesFor(raw, maxB, flavor)
		if len(got) == 0 || len(got) > maxB || !utf8.ValidString(got) {
			t.Fatalf("(%v, max=%d, raw=%q) bad output %q", flavor, maxB, raw, got)
		}
		if err := ValidateLocalComponentFor(got, flavor); err != nil {
			t.Fatalf("(%v, max=%d, raw=%q) invalid %q: %v", flavor, maxB, raw, got, err)
		}
	}
}

func TestSanitizeFileNameWithMaxBytesForPartBudget(t *testing.T) {
	const partSuffix = ".part"
	partBudget := MaxComponentBytes - len(partSuffix)
	inputs := []string{
		strings.Repeat("a", 255),
		strings.Repeat("a", 251) + ".mp4",
		strings.Repeat("汉", 90) + ".tar.gz",
		strings.Repeat("😀", 70) + ".mkv",
		"CON." + strings.Repeat("x", 260),
		"CON" + strings.Repeat(" ", 260) + "x",
		"",
		"..",
	}
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		for _, raw := range inputs {
			got := SanitizeFileNameWithMaxBytesFor(raw, partBudget, flavor)
			if len(got) > partBudget {
				t.Fatalf("(%v) len(%q)=%d > %d", flavor, got, len(got), partBudget)
			}
			dest, err := LocalRootedDestFromComponentsFor(flavor, "sub", got)
			if err != nil {
				t.Fatalf("(%v) LocalRootedDestFromComponentsFor(%q) err: %v", flavor, got, err)
			}
			partDest, err := dest.WithSuffix(partSuffix)
			if err != nil || len(partDest.Base()) > MaxComponentBytes {
				t.Fatalf("(%v) WithSuffix(%q) on %q failed: (%q, %v)", flavor, partSuffix, got, partDest.Base(), err)
			}
		}
	}
}

func TestResolveConflictNameFor(t *testing.T) {
	cases := []struct {
		base    string
		attempt int
		flavor  LocalPathFlavor
		want    string
	}{
		{"report.pdf", 1, LocalPathFlavorPOSIX, "report (1).pdf"},
		{"report.pdf", 2, LocalPathFlavorWindows, "report (2).pdf"},
		{"README", 1, LocalPathFlavorPOSIX, "README (1)"},
		{".env", 3, LocalPathFlavorWindows, ".env (3)"},
		{"archive.tar.gz", 1, LocalPathFlavorPOSIX, "archive.tar (1).gz"},
		{"a:b?*.mp4", 1, LocalPathFlavorPOSIX, "a:b?* (1).mp4"},
		{"CON.txt", 1, LocalPathFlavorPOSIX, "CON (1).txt"},
		{"file.", 1, LocalPathFlavorPOSIX, "file. (1)"},
	}
	for _, tc := range cases {
		got, err := ResolveConflictNameFor(tc.base, tc.attempt, tc.flavor)
		if err != nil {
			t.Fatalf("ResolveConflictNameFor(%q, %d, %v) error = %v", tc.base, tc.attempt, tc.flavor, err)
		}
		if got != tc.want {
			t.Errorf("ResolveConflictNameFor(%q, %d, %v) = %q, want %q", tc.base, tc.attempt, tc.flavor, got, tc.want)
		}
		if err := ValidateLocalComponentFor(got, tc.flavor); err != nil {
			t.Errorf("resolved conflict name %q invalid: %v", got, err)
		}
	}

	maxASCII := strings.Repeat("a", 251) + ".txt"
	gotASCII, err := ResolveConflictNameFor(maxASCII, 1, LocalPathFlavorWindows)
	if err != nil || len(gotASCII) != MaxComponentBytes || !strings.HasSuffix(gotASCII, " (1).txt") {
		t.Fatalf("maxASCII conflict = (%q, len=%d, err=%v)", gotASCII, len(gotASCII), err)
	}

	maxUTF8 := strings.Repeat("汉", 83) + ".txt"
	gotUTF8, err := ResolveConflictNameFor(maxUTF8, 12, LocalPathFlavorPOSIX)
	if err != nil || len(gotUTF8) > MaxComponentBytes || !utf8.ValidString(gotUTF8) || !strings.HasSuffix(gotUTF8, " (12).txt") {
		t.Fatalf("maxUTF8 conflict = (%q, len=%d, err=%v)", gotUTF8, len(gotUTF8), err)
	}

	hugeExt := "a." + strings.Repeat("x", 253)
	gotHugeExt, err := ResolveConflictNameFor(hugeExt, 1, LocalPathFlavorWindows)
	if err != nil || len(gotHugeExt) != MaxComponentBytes || !strings.HasSuffix(gotHugeExt, " (1)") {
		t.Fatalf("hugeExt conflict = (%q, len=%d, err=%v)", gotHugeExt, len(gotHugeExt), err)
	}

	if _, err := ResolveConflictNameFor("a.txt", 0, LocalPathFlavorPOSIX); !errors.Is(err, ErrInvalidConflictAttempt) {
		t.Fatalf("attempt 0 err = %v, want %v", err, ErrInvalidConflictAttempt)
	}
	if _, err := ResolveConflictNameFor("a.txt", -1, LocalPathFlavorPOSIX); !errors.Is(err, ErrInvalidConflictAttempt) {
		t.Fatalf("attempt -1 err = %v, want %v", err, ErrInvalidConflictAttempt)
	}
	if _, err := ResolveConflictNameFor("a.txt", 1, LocalPathFlavorInvalid); !errors.Is(err, ErrInvalidFlavor) {
		t.Fatalf("invalid flavor err = %v, want %v", err, ErrInvalidFlavor)
	}
	if _, err := ResolveConflictNameFor("CON.txt", 1, LocalPathFlavorWindows); !errors.Is(err, ErrReservedName) {
		t.Fatalf("Windows reserved base err = %v, want %v", err, ErrReservedName)
	}
}

func TestResolveConflictNameWithMaxBytesFor_NoSelfCollisionAndInjectivity(t *testing.T) {
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		t.Run(flavor.String(), func(t *testing.T) {
			assertConflictBug1Regressions(t, flavor)
			assertConflictExtremeBoundaries(t, flavor)
			assertConflictErrorBoundaries(t, flavor)
		})
	}
	if _, err := ResolveConflictNameWithMaxBytesFor("a.txt", 1, 20, LocalPathFlavorInvalid); !errors.Is(err, ErrInvalidFlavor) {
		t.Fatalf("invalid flavor err = %v, want ErrInvalidFlavor", err)
	}
	if _, err := ResolveConflictNameWithMaxBytesFor("CON.txt", 1, 20, LocalPathFlavorWindows); !errors.Is(err, ErrReservedName) {
		t.Fatalf("Windows reserved base err = %v, want ErrReservedName", err)
	}
}

func assertConflictBug1Regressions(t *testing.T, flavor LocalPathFlavor) {
	t.Helper()
	// BUG-1A: 255-byte extensionless name already ending in " (1)".
	bug1a := strings.Repeat("a", 251) + " (1)"
	assertValidDistinctConflict(t, "BUG-1A", bug1a, 1, MaxComponentBytes, flavor)

	// BUG-1B: re-conflicting output of first 255-byte conflict resolution.
	orig1b := strings.Repeat("a", 251) + ".txt"
	first1b := assertValidDistinctConflict(t, "BUG-1B first", orig1b, 1, MaxComponentBytes, flavor)
	second1b := assertValidDistinctConflict(t, "BUG-1B second", first1b, 1, MaxComponentBytes, flavor)
	if !strings.HasSuffix(second1b, ".txt") {
		t.Fatalf("BUG-1B second = %q, want .txt suffix", second1b)
	}

	// BUG-1C: cross-attempt non-injectivity (attempt=1 vs attempt=10000).
	bug1c := "aaaa (1)." + strings.Repeat("b", 238) + " (10000)"
	r1 := assertValidDistinctConflict(t, "BUG-1C a1", bug1c, 1, MaxComponentBytes, flavor)
	r10k := assertValidDistinctConflict(t, "BUG-1C a10k", bug1c, 10000, MaxComponentBytes, flavor)
	if r1 == r10k {
		t.Fatalf("BUG-1C attempts 1 and 10000 collided to %q", r1)
	}

	// BUG-1D: 250-byte .part-budgeted conflict resolution.
	const partSuffix = ".part"
	budget := MaxComponentBytes - len(partSuffix)
	bug1d := strings.Repeat("a", 246) + " (1)"
	got1d1 := assertValidDistinctConflict(t, "BUG-1D a1", bug1d, 1, budget, flavor)
	got1d2 := assertValidDistinctConflict(t, "BUG-1D a2", bug1d, 2, budget, flavor)
	if got1d1 == got1d2 {
		t.Fatalf("BUG-1D attempts 1 and 2 collided to %q", got1d1)
	}
	dest1d, err := LocalRootedDestFromComponentsFor(flavor, got1d1)
	if err != nil {
		t.Fatalf("BUG-1D dest err: %v", err)
	}
	if _, err := dest1d.WithSuffix(partSuffix); err != nil {
		t.Fatalf("BUG-1D dest.WithSuffix(.part) failed: %v", err)
	}
}

func assertConflictExtremeBoundaries(t *testing.T, flavor LocalPathFlavor) {
	t.Helper()
	cases := []struct {
		name     string
		base     string
		maxBytes int
	}{
		{"short_ext_self", "a (1).txt", 9},
		{"emoji_noext_self", "😀 (1)", 8},
		{"emoji_ext_self", "😀 (1).txt", 12},
		{"cjk_253_self", strings.Repeat("汉", 83) + " (1)", 253},
		{"emoji_tiny_budget", "😀.txt", 10},
		{"win_reserved_stem_prefix", "CON  x.txt", 11},
	}
	for _, tc := range cases {
		c1 := assertValidDistinctConflict(t, tc.name+"/a1", tc.base, 1, tc.maxBytes, flavor)
		c10 := assertValidDistinctConflict(t, tc.name+"/a10", tc.base, 10, tc.maxBytes, flavor)
		if c1 == c10 {
			t.Fatalf("%s attempts 1 and 10 collided to %q", tc.name, c1)
		}
	}
}

func assertConflictErrorBoundaries(t *testing.T, flavor LocalPathFlavor) {
	t.Helper()
	cases := []struct {
		name     string
		base     string
		attempt  int
		maxBytes int
		wantErr  error
	}{
		{"maxBytes_zero", "a.txt", 1, 0, ErrComponentTooLong},
		{"maxBytes_neg", "a.txt", 1, -5, ErrComponentTooLong},
		{"maxBytes_eq_tag", " (1)", 1, 4, ErrComponentTooLong},
		{"attempt_zero", "a.txt", 0, 20, ErrInvalidConflictAttempt},
	}
	for _, tc := range cases {
		if _, err := ResolveConflictNameWithMaxBytesFor(tc.base, tc.attempt, tc.maxBytes, flavor); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s err = %v, want %v", tc.name, err, tc.wantErr)
		}
	}
}

func assertValidDistinctConflict(t *testing.T, label, base string, attempt, maxBytes int, flavor LocalPathFlavor) string {
	t.Helper()
	got, err := ResolveConflictNameWithMaxBytesFor(base, attempt, maxBytes, flavor)
	if err != nil {
		t.Fatalf("%s (%v): ResolveConflictNameWithMaxBytesFor(%q, %d, %d) err = %v", label, flavor, base, attempt, maxBytes, err)
	}
	if got == base {
		t.Fatalf("%s (%v): self-collided on %q", label, flavor, base)
	}
	if len(got) > maxBytes || !utf8.ValidString(got) {
		t.Fatalf("%s (%v): output %q (len=%d) violates maxBytes=%d or UTF-8", label, flavor, got, len(got), maxBytes)
	}
	if err := ValidateLocalComponentFor(got, flavor); err != nil {
		t.Fatalf("%s (%v): output %q invalid: %v", label, flavor, got, err)
	}
	return got
}

func TestValidatePartSuffixFor(t *testing.T) {
	assertValidatePartSuffixRejections(t)
	assertValidatePartSuffixWindowsClosure(t)
}

func assertValidatePartSuffixRejections(t *testing.T) {
	t.Helper()
	if err := ValidatePartSuffixFor(".part", MinPartSuffixHeadroom, LocalPathFlavorInvalid); !errors.Is(err, ErrInvalidFlavor) {
		t.Fatalf("invalid flavor err = %v, want ErrInvalidFlavor", err)
	}
	for _, badHeadroom := range []int{-1, 0, MaxComponentBytes, MaxComponentBytes + 1} {
		if err := ValidatePartSuffixFor(".part", badHeadroom, LocalPathFlavorPOSIX); !errors.Is(err, ErrInvalidSuffix) {
			t.Fatalf("minHeadroom=%d err = %v, want ErrInvalidSuffix", badHeadroom, err)
		}
	}

	overLimit := "." + strings.Repeat("p", MaxComponentBytes-MinPartSuffixHeadroom)
	universalBad := []struct {
		name    string
		suffix  string
		wantErr error
	}{
		{"empty", "", ErrInvalidSuffix},
		{"dot_only", ".", ErrInvalidSuffix},
		{"no_leading_dot_tmp", "tmp", ErrInvalidSuffix},
		{"win_reserved_com1", "1.part", ErrInvalidSuffix},
		{"win_reserved_con", "n.part", ErrInvalidSuffix},
		{"win_reserved_aux", "x.tmp", ErrInvalidSuffix},
		{"win_reserved_lpt1", "1", ErrInvalidSuffix},
		{"win_reserved_nul", "l.part", ErrInvalidSuffix},
		{"win_reserved_conin", "nin$.part", ErrInvalidSuffix},
		{"win_reserved_conout", "nout$.part", ErrInvalidSuffix},
		{"slash", ".a/b", ErrInvalidSuffix},
		{"backslash", `.a\b`, ErrInvalidSuffix},
		{"nul", ".a\x00b", ErrContainsNUL},
		{"lf", ".a\nb", ErrInvalidSuffix},
		{"cr", ".a\rb", ErrInvalidSuffix},
		{"ctrl_1f", ".a\x1fb", ErrInvalidSuffix},
		{"del_7f", ".a\x7fb", ErrInvalidSuffix},
		{"invalid_utf8", ".bad\xffutf8", ErrInvalidUTF8},
		{"exceeds_headroom", overLimit, ErrComponentTooLong},
	}
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		for _, tc := range universalBad {
			err := ValidatePartSuffixFor(tc.suffix, MinPartSuffixHeadroom, flavor)
			if !errors.Is(err, ErrInvalidSuffix) || !errors.Is(err, tc.wantErr) {
				t.Fatalf("(%v) ValidatePartSuffixFor(%q) = %v, want ErrInvalidSuffix+%v", flavor, tc.suffix, err, tc.wantErr)
			}
		}
	}
	for _, winBad := range []string{".part.", ".part ", ".part:ads", ".part?", ".part*", ".."} {
		if err := ValidatePartSuffixFor(winBad, MinPartSuffixHeadroom, LocalPathFlavorWindows); !errors.Is(err, ErrInvalidSuffix) {
			t.Fatalf("Windows ValidatePartSuffixFor(%q) = %v, want ErrInvalidSuffix", winBad, err)
		}
	}
}

func assertValidatePartSuffixWindowsClosure(t *testing.T) {
	t.Helper()
	maxAllowed := "." + strings.Repeat("p", MaxComponentBytes-MinPartSuffixHeadroom-1)
	validSuffixes := []string{".part", ".tmp", ".p1", ".1", ".n.part", ".kakera.part", maxAllowed}
	winTraps := []string{
		"COM", "LPT", "co", "pr", "au", "nu", "CON", "CONIN", "CONOUT",
		"CON" + strings.Repeat(" ", 260) + "x",
		strings.Repeat("a", 300),
		"",
		"..",
	}
	for _, suf := range validSuffixes {
		assertValidPartSuffixBothFlavors(t, suf)
		assertWindowsClosureForSuffix(t, suf, winTraps)
	}
}

func assertValidPartSuffixBothFlavors(t *testing.T, suf string) {
	t.Helper()
	for _, flavor := range []LocalPathFlavor{LocalPathFlavorPOSIX, LocalPathFlavorWindows} {
		if err := ValidatePartSuffixFor(suf, MinPartSuffixHeadroom, flavor); err != nil {
			t.Fatalf("(%v) ValidatePartSuffixFor(%q) unexpectedly failed: %v", flavor, suf, err)
		}
	}
}

func assertWindowsClosureForSuffix(t *testing.T, suf string, traps []string) {
	t.Helper()
	budget := MaxComponentBytes - len(suf)
	for _, raw := range traps {
		san := SanitizeFileNameWithMaxBytesFor(raw, budget, LocalPathFlavorWindows)
		dest, err := LocalRootedDestFromComponentsFor(LocalPathFlavorWindows, "sub", san)
		if err != nil {
			t.Fatalf("dest(%q, suf=%q) failed: %v", raw, suf, err)
		}
		if _, err := dest.WithSuffix(suf); err != nil {
			t.Fatalf("Windows universal closure failed for raw=%q san=%q suf=%q: %v", raw, san, suf, err)
		}
	}
}
