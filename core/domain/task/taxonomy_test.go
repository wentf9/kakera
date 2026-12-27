package task_test

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
)

func TestCategoryNameContract(t *testing.T) {
	assertCategoryNameZeroAndValid(t)
	assertCategoryNameInvalidAndJSON(t)
}

func assertCategoryNameZeroAndValid(t *testing.T) {
	t.Helper()
	var zero task.CategoryName
	if zero.IsValid() || zero.String() != "" || zero.Equal(zero) || zero.Segments() != nil {
		t.Fatalf("zero CategoryName must be fail-closed: valid=%v str=%q segs=%v", zero.IsValid(), zero.String(), zero.Segments())
	}
	if _, err := zero.MarshalText(); !errors.Is(err, task.ErrInvalidCategoryName) {
		t.Fatalf("zero CategoryName MarshalText = %v, want ErrInvalidCategoryName", err)
	}
	if _, err := zero.AppendText([]byte("p:")); !errors.Is(err, task.ErrInvalidCategoryName) {
		t.Fatalf("zero CategoryName AppendText = %v, want ErrInvalidCategoryName", err)
	}
	if _, err := jsonv2.Marshal(zero); !errors.Is(err, task.ErrInvalidCategoryName) {
		t.Fatalf("jsonv2.Marshal(zero CategoryName) = %v, want ErrInvalidCategoryName", err)
	}

	validCases := []struct {
		raw  string
		segs []string
	}{
		{"movies", []string{"movies"}},
		{"movies/4k", []string{"movies", "4k"}},
		{"pt/movies/4k-hdr", []string{"pt", "movies", "4k-hdr"}},
		{"TV Shows", []string{"TV Shows"}},
		{"电影/4K 高清", []string{"电影", "4K 高清"}},
		{"a/.../b", []string{"a", "...", "b"}},
		{"a,b", []string{"a,b"}},
		{strings.Repeat("a", task.MaxCategoryNameBytes), []string{strings.Repeat("a", task.MaxCategoryNameBytes)}},
		{strings.Repeat("汉", 42) + "ab", []string{strings.Repeat("汉", 42) + "ab"}},
	}
	for _, tc := range validCases {
		assertValidCategoryNameRoundTrip(t, tc.raw, tc.segs, zero)
	}
}

func assertValidCategoryNameRoundTrip(t *testing.T, raw string, wantSegs []string, zero task.CategoryName) {
	t.Helper()
	c, err := task.ParseCategoryName(raw)
	if err != nil {
		t.Fatalf("ParseCategoryName(%q) error = %v", raw, err)
	}
	if !c.IsValid() || c.String() != raw || !c.Equal(c) || c.Equal(zero) {
		t.Fatalf("CategoryName(%q) contract mismatch: valid=%v str=%q", raw, c.IsValid(), c.String())
	}
	segs := c.Segments()
	if !slices.Equal(segs, wantSegs) {
		t.Fatalf("CategoryName(%q).Segments() = %v, want %v", raw, segs, wantSegs)
	}
	segs[0] = "mutated"
	if !slices.Equal(c.Segments(), wantSegs) {
		t.Fatalf("CategoryName(%q).Segments() aliased internal storage", raw)
	}
	appended, err := c.AppendText([]byte("cat:"))
	if err != nil || string(appended) != "cat:"+raw {
		t.Fatalf("AppendText(%q) = (%q, %v)", raw, appended, err)
	}
	rawJSON, err := jsonv2.Marshal(c)
	if err != nil {
		t.Fatalf("jsonv2.Marshal(%q): %v", raw, err)
	}
	var decoded task.CategoryName
	if err := jsonv2.Unmarshal(rawJSON, &decoded); err != nil || !decoded.Equal(c) {
		t.Fatalf("jsonv2.Unmarshal(%s) = (%v, %v)", rawJSON, decoded, err)
	}
}

func assertCategoryNameInvalidAndJSON(t *testing.T) {
	t.Helper()
	var zero task.CategoryName
	c1, _ := task.ParseCategoryName("movies")
	c2, _ := task.ParseCategoryName("music")
	if c1.Equal(c2) {
		t.Fatal("distinct CategoryName values must not compare equal")
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"space_only", "   "},
		{"leading_space", " movies"},
		{"trailing_space", "movies "},
		{"leading_unicode_space", "\u3000movies"},
		{"trailing_nbsp", "movies\u00a0"},
		{"invalid_utf8", "bad\xffname"},
		{"too_long_ascii", strings.Repeat("a", task.MaxCategoryNameBytes+1)},
		{"too_long_utf8", strings.Repeat("汉", 43)},
		{"nul", "a\x00b"},
		{"tab", "a\tb"},
		{"cr", "a\rb"},
		{"lf", "a\nb"},
		{"ctrl_1f", "a\x1fb"},
		{"del_7f", "a\x7fb"},
		{"backslash", `movies\4k`},
		{"root_slash", "/"},
		{"leading_slash", "/movies"},
		{"trailing_slash", "movies/"},
		{"double_slash", "movies//4k"},
		{"dot", "."},
		{"dotdot", ".."},
		{"leading_dot_seg", "./movies"},
		{"trailing_dot_seg", "movies/."},
		{"mid_dot_seg", "movies/./4k"},
		{"leading_dotdot_seg", "../movies"},
		{"trailing_dotdot_seg", "movies/.."},
		{"mid_dotdot_seg", "movies/../4k"},
	}
	for _, tc := range invalidCases {
		if c, err := task.ParseCategoryName(tc.raw); !errors.Is(err, task.ErrInvalidCategoryName) || c.IsValid() {
			t.Fatalf("ParseCategoryName(%s=%q) = (%v, %v), want ErrInvalidCategoryName", tc.name, tc.raw, c, err)
		}
	}

	dst := c1
	if err := dst.UnmarshalText([]byte("../escape")); !errors.Is(err, task.ErrInvalidCategoryName) || dst.IsValid() {
		t.Fatalf("UnmarshalText invalid must reset CategoryName: dst=%v err=%v", dst, err)
	}
	var nilCat *task.CategoryName
	if err := nilCat.UnmarshalText([]byte("movies")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil CategoryName UnmarshalText = %v, want ErrNilReceiver", err)
	}

	opt := algebraic.Some(c1)
	rawOpt, err := jsonv2.Marshal(opt)
	if err != nil || string(rawOpt) != `"movies"` {
		t.Fatalf("jsonv2.Marshal(Some(CategoryName)) = (%s, %v)", rawOpt, err)
	}
	var decOpt algebraic.Option[task.CategoryName]
	if err := jsonv2.Unmarshal(rawOpt, &decOpt); err != nil || !decOpt.OrElse(zero).Equal(c1) {
		t.Fatalf("jsonv2.Unmarshal(Option[CategoryName]) = (%v, %v)", decOpt, err)
	}
	counts := map[task.CategoryName]int{c1: 3, c2: 1}
	rawMap, err := jsonv2.Marshal(counts, jsonv2.Deterministic(true))
	if err != nil || string(rawMap) != `{"movies":3,"music":1}` {
		t.Fatalf("jsonv2.Marshal(map[CategoryName]int) = (%s, %v)", rawMap, err)
	}
}

func TestTagNameContract(t *testing.T) {
	assertTagNameZeroAndValid(t)
	assertTagNameInvalidAndUnmarshal(t)
}

func assertTagNameZeroAndValid(t *testing.T) {
	t.Helper()
	var zero task.TagName
	if zero.IsValid() || zero.String() != "" || zero.Equal(zero) {
		t.Fatalf("zero TagName must be fail-closed: valid=%v str=%q", zero.IsValid(), zero.String())
	}
	if _, err := zero.MarshalText(); !errors.Is(err, task.ErrInvalidTagName) {
		t.Fatalf("zero TagName MarshalText = %v, want ErrInvalidTagName", err)
	}
	if _, err := zero.AppendText([]byte("p:")); !errors.Is(err, task.ErrInvalidTagName) {
		t.Fatalf("zero TagName AppendText = %v, want ErrInvalidTagName", err)
	}
	if _, err := jsonv2.Marshal(zero); !errors.Is(err, task.ErrInvalidTagName) {
		t.Fatalf("jsonv2.Marshal(zero TagName) = %v, want ErrInvalidTagName", err)
	}

	validTags := []string{
		"4k",
		"pt",
		"HDR 10",
		"year/2026",
		`a\b`,
		"中文标签",
		strings.Repeat("x", task.MaxTagNameBytes),
		strings.Repeat("汉", 21) + "a",
	}
	for _, raw := range validTags {
		tag, err := task.ParseTagName(raw)
		if err != nil {
			t.Fatalf("ParseTagName(%q) error = %v", raw, err)
		}
		if !tag.IsValid() || tag.String() != raw || !tag.Equal(tag) || tag.Equal(zero) {
			t.Fatalf("TagName(%q) contract mismatch", raw)
		}
		appended, err := tag.AppendText([]byte("tag:"))
		if err != nil || string(appended) != "tag:"+raw {
			t.Fatalf("AppendText(%q) = (%q, %v)", raw, appended, err)
		}
		rawJSON, err := jsonv2.Marshal(tag)
		if err != nil {
			t.Fatalf("jsonv2.Marshal(%q): %v", raw, err)
		}
		var decoded task.TagName
		if err := jsonv2.Unmarshal(rawJSON, &decoded); err != nil || !decoded.Equal(tag) {
			t.Fatalf("jsonv2.Unmarshal(%s) = (%v, %v)", rawJSON, decoded, err)
		}
	}
}

func assertTagNameInvalidAndUnmarshal(t *testing.T) {
	t.Helper()
	t1, _ := task.ParseTagName("4k")
	t2, _ := task.ParseTagName("pt")
	if t1.Equal(t2) {
		t.Fatal("distinct TagName values must not compare equal")
	}

	invalidTags := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"space_only", "  "},
		{"leading_space", " 4k"},
		{"trailing_space", "4k "},
		{"leading_unicode_space", "\u30004k"},
		{"trailing_nbsp", "4k\u00a0"},
		{"invalid_utf8", "bad\xfe"},
		{"too_long_ascii", strings.Repeat("x", task.MaxTagNameBytes+1)},
		{"too_long_utf8", strings.Repeat("汉", 22)},
		{"nul", "a\x00b"},
		{"tab", "a\tb"},
		{"cr", "a\rb"},
		{"lf", "a\nb"},
		{"ctrl_1f", "a\x1fb"},
		{"del_7f", "a\x7fb"},
		{"comma_only", ","},
		{"comma_mid", "4k,pt"},
		{"comma_lead", ",4k"},
		{"comma_trail", "4k,"},
	}
	for _, tc := range invalidTags {
		if tag, err := task.ParseTagName(tc.raw); !errors.Is(err, task.ErrInvalidTagName) || tag.IsValid() {
			t.Fatalf("ParseTagName(%s=%q) = (%v, %v), want ErrInvalidTagName", tc.name, tc.raw, tag, err)
		}
	}

	dst := t1
	if err := dst.UnmarshalText([]byte("a,b")); !errors.Is(err, task.ErrInvalidTagName) || dst.IsValid() {
		t.Fatalf("UnmarshalText invalid must reset TagName: dst=%v err=%v", dst, err)
	}
	var nilTag *task.TagName
	if err := nilTag.UnmarshalText([]byte("4k")); !errors.Is(err, task.ErrNilReceiver) {
		t.Fatalf("nil TagName UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func TestNormalizeTagNames(t *testing.T) {
	if got, err := task.NormalizeTagNames(nil); err != nil || got != nil {
		t.Fatalf("NormalizeTagNames(nil) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := task.NormalizeTagNames([]task.TagName{}); err != nil || got != nil {
		t.Fatalf("NormalizeTagNames(empty) = (%v, %v), want (nil, nil)", got, err)
	}

	mustTag := func(raw string) task.TagName {
		t.Helper()
		tag, err := task.ParseTagName(raw)
		if err != nil {
			t.Fatal(err)
		}
		return tag
	}

	tZ, tA, tM := mustTag("zeta"), mustTag("alpha"), mustTag("mid")
	input := []task.TagName{tZ, tA, tM, tA, tZ}
	origOrder := slices.Clone(input)

	got, err := task.NormalizeTagNames(input)
	if err != nil {
		t.Fatalf("NormalizeTagNames: %v", err)
	}
	if !slices.Equal(got, []task.TagName{tA, tM, tZ}) {
		t.Fatalf("NormalizeTagNames = %v, want [alpha mid zeta]", got)
	}
	if !slices.Equal(input, origOrder) {
		t.Fatal("NormalizeTagNames must not mutate caller slice")
	}

	if _, err := task.NormalizeTagNames([]task.TagName{tA, algebraic.Zero[task.TagName]()}); !errors.Is(err, task.ErrInvalidTagName) {
		t.Fatalf("NormalizeTagNames with zero tag = %v, want ErrInvalidTagName", err)
	}

	maxTags := make([]task.TagName, 0, task.MaxTagsPerTask)
	for i := range task.MaxTagsPerTask {
		maxTags = append(maxTags, mustTag(fmt.Sprintf("tag-%02d", i)))
	}
	normMax, err := task.NormalizeTagNames(maxTags)
	if err != nil || len(normMax) != task.MaxTagsPerTask {
		t.Fatalf("NormalizeTagNames(64) = (len=%d, %v), want 64", len(normMax), err)
	}
	withDups := append(slices.Clone(maxTags), maxTags[0], maxTags[1])
	normDups, err := task.NormalizeTagNames(withDups)
	if err != nil || len(normDups) != task.MaxTagsPerTask {
		t.Fatalf("NormalizeTagNames(64 unique + dups) = (len=%d, %v), want 64", len(normDups), err)
	}

	tooMany := append(slices.Clone(maxTags), mustTag("tag-overflow"))
	if _, err := task.NormalizeTagNames(tooMany); !errors.Is(err, task.ErrTooManyTags) {
		t.Fatalf("NormalizeTagNames(65 unique) = %v, want ErrTooManyTags", err)
	}
}

func TestCategoryValidateCloneAndTagSummary(t *testing.T) {
	catName, err := task.ParseCategoryName("movies/4k")
	if err != nil {
		t.Fatal(err)
	}
	rate, err := option.ParseByteRate("5M")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	cat := task.Category{
		Name: catName,
		Options: option.CategoryOptionLayer{
			Dir:                algebraic.Some("movies/4k"),
			TempDir:            algebraic.Some("/ssd/tmp"),
			MaxDownloadLimit:   algebraic.Some(rate),
			MaxUploadLimit:     algebraic.Some(option.UnlimitedByteRate()),
			SeedRatio:          algebraic.Some(0.0),
			SeedTime:           algebraic.Some(algebraic.FromStdDuration(2 * time.Hour)),
			SequentialDownload: algebraic.Some(true),
			Header:             algebraic.Some([]string{"X-Test: 1"}),
			LegacyPassthrough:  map[string]string{"enable-mmap": "true"},
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := cat.Validate(); err != nil {
		t.Fatalf("valid Category rejected: %v", err)
	}

	cloned := cat.Clone()
	h, _ := cloned.Options.Header.Get()
	h[0] = "X-Test: mutated"
	cloned.Options.LegacyPassthrough["enable-mmap"] = "false"
	origH, _ := cat.Options.Header.Get()
	if origH[0] != "X-Test: 1" || cat.Options.LegacyPassthrough["enable-mmap"] != "true" {
		t.Fatal("Category.Clone must deep-copy Options")
	}

	zeroCat := cat.Clone()
	zeroCat.Name = algebraic.Zero[task.CategoryName]()
	if err := zeroCat.Validate(); !errors.Is(err, task.ErrInvalidCategoryName) {
		t.Fatalf("zero-name Category.Validate() = %v, want ErrInvalidCategoryName", err)
	}

	cs, _ := option.ParseChecksum("md5=" + strings.Repeat("a", 32))
	sel, _ := option.ParseFileSelection("1")
	badOpts := []option.CategoryOptionLayer{
		{MaxOverallDownloadLimit: algebraic.Some(rate)},
		{MaxOverallUploadLimit: algebraic.Some(rate)},
		{MaxConcurrentDownloads: algebraic.Some(4)},
		{Out: algebraic.Some("file.mkv")},
		{Checksum: algebraic.Some(cs)},
		{SelectFile: algebraic.Some(sel)},
	}
	for i, opts := range badOpts {
		c := task.Category{Name: catName, Options: opts}
		if err := c.Validate(); !errors.Is(err, option.ErrOptionScope) {
			t.Fatalf("badOpts[%d] Category.Validate() = %v, want option.ErrOptionScope", i, err)
		}
	}

	badVal := task.Category{
		Name:    catName,
		Options: option.CategoryOptionLayer{SeedRatio: algebraic.Some(-1.0)},
	}
	if err := badVal.Validate(); !errors.Is(err, option.ErrInvalidOption) {
		t.Fatalf("negative SeedRatio Category.Validate() = %v, want option.ErrInvalidOption", err)
	}

	tagName, err := task.ParseTagName("4k")
	if err != nil {
		t.Fatal(err)
	}
	summary := task.TagSummary{Name: tagName, TaskCount: 7, CreatedAt: now}
	if !summary.Name.Equal(tagName) || summary.TaskCount != 7 || !summary.CreatedAt.Equal(now) {
		t.Fatalf("TagSummary mismatch: %+v", summary)
	}
}

func FuzzParseCategoryName(f *testing.F) {
	for _, seed := range []string{"movies", "movies/4k", "", "/", "a//b", "a/../b", "movies\\4k", " movies", "a\x00b", "电影/4K"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		c, err := task.ParseCategoryName(raw)
		if err != nil {
			if !errors.Is(err, task.ErrInvalidCategoryName) || c.IsValid() {
				t.Fatalf("ParseCategoryName(%q) error contract violated: c=%v err=%v", raw, c, err)
			}
			return
		}
		if !c.IsValid() || c.String() != raw || len(raw) > task.MaxCategoryNameBytes || !utf8.ValidString(raw) || strings.TrimSpace(raw) != raw {
			t.Fatalf("ParseCategoryName(%q) accepted invalid input", raw)
		}
		if strings.ContainsRune(raw, '\\') || strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") {
			t.Fatalf("ParseCategoryName(%q) accepted forbidden slash/backslash", raw)
		}
		for _, seg := range c.Segments() {
			if seg == "" || seg == "." || seg == ".." {
				t.Fatalf("ParseCategoryName(%q) produced bad segment %q", raw, seg)
			}
		}
		text, err := c.MarshalText()
		if err != nil || string(text) != raw {
			t.Fatalf("CategoryName MarshalText round-trip mismatch: %q vs %q (%v)", text, raw, err)
		}
	})
}

func FuzzParseTagName(f *testing.F) {
	for _, seed := range []string{"4k", "pt", "", "4k,pt", " 4k", "a\nb", "中文标签", "HDR 10"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		tag, err := task.ParseTagName(raw)
		if err != nil {
			if !errors.Is(err, task.ErrInvalidTagName) || tag.IsValid() {
				t.Fatalf("ParseTagName(%q) error contract violated: tag=%v err=%v", raw, tag, err)
			}
			return
		}
		if !tag.IsValid() || tag.String() != raw || len(raw) > task.MaxTagNameBytes || !utf8.ValidString(raw) || strings.TrimSpace(raw) != raw || strings.ContainsRune(raw, ',') {
			t.Fatalf("ParseTagName(%q) accepted invalid input", raw)
		}
		text, err := tag.MarshalText()
		if err != nil || string(text) != raw {
			t.Fatalf("TagName MarshalText round-trip mismatch: %q vs %q (%v)", text, raw, err)
		}
	})
}
