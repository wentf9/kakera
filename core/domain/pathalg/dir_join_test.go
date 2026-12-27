package pathalg

import (
	"errors"
	"testing"
)

func TestLocalDirJoinPOSIX(t *testing.T) {
	cases := []struct {
		name string
		base string
		rel  string
		want string
	}{
		{"root_single", "/", "movies", "/movies"},
		{"root_nested", "/", "movies/4k/hdr", "/movies/4k/hdr"},
		{"normal_single", "/srv/downloads", "movies", "/srv/downloads/movies"},
		{"normal_nested", "/srv/downloads/", "movies/4k", "/srv/downloads/movies/4k"},
		{"posix_native_chars", "/mnt/nas:1", `sub\2/CON?.dir`, `/mnt/nas:1/sub\2/CON?.dir`},
		{"unicode", "/数据/下载", "电影/4K 高清", "/数据/下载/电影/4K 高清"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := ParseLocalDirFor(tc.base, LocalPathFlavorPOSIX)
			if err != nil {
				t.Fatalf("ParseLocalDirFor(%q): %v", tc.base, err)
			}
			rel, err := ParseLocalRootedDestFor(tc.rel, LocalPathFlavorPOSIX)
			if err != nil {
				t.Fatalf("ParseLocalRootedDestFor(%q): %v", tc.rel, err)
			}
			joined, err := base.Join(rel)
			if err != nil {
				t.Fatalf("Join(%q, %q) error = %v", tc.base, tc.rel, err)
			}
			if !joined.IsValid() || joined.Flavor() != LocalPathFlavorPOSIX || joined.Raw() != tc.want {
				t.Fatalf("Join(%q, %q) = (%v, %q), want %q", tc.base, tc.rel, joined.Flavor(), joined.Raw(), tc.want)
			}
		})
	}
}

func TestLocalDirJoinWindows(t *testing.T) {
	cases := []struct {
		name string
		base string
		rel  string
		want string
	}{
		{"drive_root_single", `C:\`, "movies", `C:\movies`},
		{"drive_root_nested", `c:/`, `movies\4k/hdr`, `C:\movies\4k\hdr`},
		{"normal_single", `D:\Downloads`, "movies", `D:\Downloads\movies`},
		{"normal_nested", `d:/Downloads/`, `movies/4k`, `D:\Downloads\movies\4k`},
		{"unicode", `E:\下载`, `电影\4K`, `E:\下载\电影\4K`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := ParseLocalDirFor(tc.base, LocalPathFlavorWindows)
			if err != nil {
				t.Fatalf("ParseLocalDirFor(%q): %v", tc.base, err)
			}
			rel, err := ParseLocalRootedDestFor(tc.rel, LocalPathFlavorWindows)
			if err != nil {
				t.Fatalf("ParseLocalRootedDestFor(%q): %v", tc.rel, err)
			}
			joined, err := base.Join(rel)
			if err != nil {
				t.Fatalf("Join(%q, %q) error = %v", tc.base, tc.rel, err)
			}
			if !joined.IsValid() || joined.Flavor() != LocalPathFlavorWindows || joined.Raw() != tc.want {
				t.Fatalf("Join(%q, %q) = (%v, %q), want %q", tc.base, tc.rel, joined.Flavor(), joined.Raw(), tc.want)
			}
		})
	}
}

func TestLocalDirJoinFailClosed(t *testing.T) {
	posixDir, err := ParseLocalDirFor("/downloads", LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	winDir, err := ParseLocalDirFor(`C:\Downloads`, LocalPathFlavorWindows)
	if err != nil {
		t.Fatal(err)
	}
	posixRel, err := ParseLocalRootedDestFor("movies/4k", LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	winRel, err := ParseLocalRootedDestFor(`movies\4k`, LocalPathFlavorWindows)
	if err != nil {
		t.Fatal(err)
	}

	var zeroDir LocalDir
	var zeroRel LocalRootedDest

	cases := []struct {
		name    string
		base    LocalDir
		rel     LocalRootedDest
		wantErr error
	}{
		{"zero_base", zeroDir, posixRel, ErrInvalidFlavor},
		{"zero_rel", posixDir, zeroRel, ErrInvalidFlavor},
		{"both_zero", zeroDir, zeroRel, ErrInvalidFlavor},
		{"posix_base_win_rel", posixDir, winRel, ErrInvalidFlavor},
		{"win_base_posix_rel", winDir, posixRel, ErrInvalidFlavor},
		{"empty_raw_base", LocalDir{flavor: LocalPathFlavorPOSIX}, posixRel, ErrInvalidDir},
		{"empty_slash_rel", posixDir, LocalRootedDest{flavor: LocalPathFlavorPOSIX}, ErrEmptyPath},
		{"unknown_base_flavor", LocalDir{flavor: LocalPathFlavor(99), raw: "/x"}, posixRel, ErrInvalidFlavor},
		{"unknown_rel_flavor", posixDir, LocalRootedDest{flavor: LocalPathFlavor(99), slashPath: "x"}, ErrInvalidFlavor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			joined, err := tc.base.Join(tc.rel)
			if !errors.Is(err, tc.wantErr) || joined.IsValid() {
				t.Fatalf("Join() = (%v, %v), want invalid dir with %v", joined, err, tc.wantErr)
			}
		})
	}
}
