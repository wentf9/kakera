package option_test

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
)

func TestTaskOptionsPatchRFC7396RoundTripAndInheritanceRestore(t *testing.T) {
	var empty option.TaskOptionsPatch
	if !empty.IsEmpty() || len(empty.ChangedKeys()) != 0 {
		t.Fatal("zero TaskOptionsPatch must be empty")
	}
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty TaskOptionsPatch.Validate: %v", err)
	}
	rawEmpty, err := jsonv2.Marshal(empty, jsonv2.Deterministic(true))
	if err != nil || string(rawEmpty) != `{}` {
		t.Fatalf("Marshal(empty TaskOptionsPatch) = (%s, %v), want {}", rawEmpty, err)
	}

	sel, err := option.ParseFileSelection("0,2-4")
	if err != nil {
		t.Fatal(err)
	}
	patch := option.TaskOptionsPatch{
		Dir:           algebraic.ClearPatch[string](),
		Out:           algebraic.SetPatch("override.iso"),
		ProxyOverride: algebraic.SetPatch(option.DirectProxyOverride()),
		SelectFile:    algebraic.SetPatch(sel),
		Header:        algebraic.SetPatch([]string{}),
		Referer:       algebraic.SetPatch(""),
		SeedTime:      algebraic.ClearPatch[option.SeedTime](),
		MaxTries:      algebraic.SetPatch(0),
		Continue:      algebraic.SetPatch(false),
	}
	if patch.IsEmpty() {
		t.Fatal("non-empty TaskOptionsPatch reported IsEmpty")
	}
	if err := patch.Validate(); err != nil {
		t.Fatalf("valid TaskOptionsPatch.Validate failed: %v", err)
	}

	raw, err := jsonv2.Marshal(patch, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("Marshal TaskOptionsPatch: %v", err)
	}
	want := `{"dir":null,"out":"override.iso","proxy_override":"direct","select_file":"0,2-4",` +
		`"header":[],"referer":"","seed_time":null,"max_tries":0,"continue":false}`
	if string(raw) != want {
		t.Fatalf("TaskOptionsPatch JSON mismatch:\n got: %s\nwant: %s", raw, want)
	}

	var decoded option.TaskOptionsPatch
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal TaskOptionsPatch: %v", err)
	}
	if !slices.Equal(decoded.ChangedKeys(), patch.ChangedKeys()) {
		t.Fatalf("ChangedKeys mismatch: got=%v want=%v", decoded.ChangedKeys(), patch.ChangedKeys())
	}
	if !decoded.Dir.IsClear() || !decoded.SeedTime.IsClear() || !decoded.TempDir.IsUnset() {
		t.Fatalf("RFC 7396 three-state decode mismatch: dir=%+v seedTime=%+v tempDir=%+v", decoded.Dir, decoded.SeedTime, decoded.TempDir)
	}
	if h, ok := decoded.Header.Get(); !ok || h == nil || len(h) != 0 {
		t.Fatalf("explicit empty Header patch lost: (%#v, %v)", h, ok)
	}

	baseTask := option.TaskOptions{
		Dir:      algebraic.Some("/srv/task-old"),
		TempDir:  algebraic.Some("/tmp/task-keep"),
		SeedTime: algebraic.Some(mustSeedTime(t, "5m")),
		Header:   algebraic.Some([]string{"X-Old: 1"}),
		MaxTries: algebraic.Some(3),
	}
	applied := baseTask.ApplyPatch(decoded)
	if applied.Dir.IsSome() || applied.SeedTime.IsSome() {
		t.Fatalf("ClearPatch must restore inheritance (None): dir=%+v seedTime=%+v", applied.Dir, applied.SeedTime)
	}
	if td, ok := applied.TempDir.Get(); !ok || td != "/tmp/task-keep" {
		t.Fatalf("UnsetPatch must preserve existing value: (%q, %v)", td, ok)
	}
	if h, ok := applied.Header.Get(); !ok || h == nil || len(h) != 0 {
		t.Fatalf("ApplyPatch must preserve explicit empty Header slice: (%#v, %v)", h, ok)
	}

	cat := option.CategoryOptions{
		Dir:      algebraic.Some("/srv/cat-inherited"),
		SeedTime: algebraic.Some(mustSeedTime(t, "45m")),
	}
	eff, err := option.Resolve(applied, cat, option.DomainOptions{}, option.DefaultGlobalOptions())
	if err != nil {
		t.Fatalf("Resolve after ApplyPatch: %v", err)
	}
	if d, _ := eff.Dir.Get(); d != "/srv/cat-inherited" || !eff.SeedTime.Equal(mustSeedTime(t, "45m")) {
		t.Fatalf("Cleared task options did not inherit from category: dir=%q seedTime=%v", d, eff.SeedTime)
	}
}

func TestCategoryAndTaskPatchComposeCloneRedactedAndValidate(t *testing.T) {
	p1 := option.CategoryOptionsPatch{
		Dir:           algebraic.SetPatch("/srv/a"),
		ProxyOverride: algebraic.SetPatch(mustProxy(t, "http://alice:p1-secret@proxy.lan:8080")),
		Header:        algebraic.SetPatch([]string{"Authorization: Bearer p1-tok", "X-One: 1"}),
		Referer:       algebraic.SetPatch("https://a.example/?token=p1-ref"),
		Split:         algebraic.SetPatch(4),
		SeedTime:      algebraic.SetPatch(mustSeedTime(t, "10m")),
	}
	p2 := option.CategoryOptionsPatch{
		Dir:      algebraic.ClearPatch[string](),
		Split:    algebraic.SetPatch(8),
		SeedTime: algebraic.SetPatch(option.SeedTimeUnlimited()),
		Timeout:  algebraic.SetPatch(algebraic.FromStdDuration(20 * time.Second)),
	}
	baseCat := option.CategoryOptions{
		Dir:     algebraic.Some("/srv/init"),
		TempDir: algebraic.Some("/tmp/init"),
		Header:  algebraic.Some([]string{"X-Init: 0"}),
	}

	composed := p1.Compose(p2)
	seq := baseCat.ApplyPatch(p1).ApplyPatch(p2)
	direct := baseCat.ApplyPatch(composed)
	if !slices.Equal(seq.SetKeys(), direct.SetKeys()) {
		t.Fatalf("CategoryOptionsPatch action homomorphism SetKeys mismatch: seq=%v direct=%v", seq.SetKeys(), direct.SetKeys())
	}
	if seq.Dir.IsSome() || direct.Dir.IsSome() {
		t.Fatal("Dir should be cleared after Compose/ApplyPatch")
	}
	if s1, _ := seq.Split.Get(); s1 != 8 {
		t.Fatalf("Split after sequential ApplyPatch = %d, want 8", s1)
	}
	if s2, _ := direct.Split.Get(); s2 != 8 {
		t.Fatalf("Split after composed ApplyPatch = %d, want 8", s2)
	}
	if st, _ := direct.SeedTime.Get(); !st.IsUnlimited() {
		t.Fatalf("SeedTime after composed ApplyPatch = %v, want unlimited", st)
	}

	// Verify deep copy on Clone, Compose, and ApplyPatch.
	p1Clone := p1.Clone()
	hClone, _ := p1Clone.Header.Get()
	hClone[1] = "mutated-clone"
	hComp, _ := composed.Header.Get()
	hComp[1] = "mutated-comp"
	hDir, _ := direct.Header.Get()
	hDir[1] = "mutated-applied"
	if orig, _ := p1.Header.Get(); orig[1] != "X-One: 1" {
		t.Fatalf("p1.Header was aliased and mutated: %v", orig)
	}

	// Verify Unset Header patch still deep-copies baseCat.Header on ApplyPatch.
	noHeaderPatch := option.CategoryOptionsPatch{Split: algebraic.SetPatch(6)}
	appliedNoHeader := baseCat.ApplyPatch(noHeaderPatch)
	hApplied, _ := appliedNoHeader.Header.Get()
	hApplied[0] = "mutated-base"
	if orig, _ := baseCat.Header.Get(); orig[0] != "X-Init: 0" {
		t.Fatalf("baseCat.Header was aliased on Unset Header ApplyPatch: %v", orig)
	}

	// Verify Redacted preserves Unset/Clear and redacts Set secrets.
	catPatchWithClear := p1.Clone()
	catPatchWithClear.Referer = algebraic.ClearPatch[string]()
	redCat := catPatchWithClear.Redacted()
	if !redCat.Referer.IsClear() || !redCat.TempDir.IsUnset() {
		t.Fatalf("CategoryOptionsPatch.Redacted altered Clear/Unset states: %+v", redCat)
	}
	rh, _ := redCat.Header.Get()
	rp, _ := redCat.ProxyOverride.Get()
	p1RedRef, _ := p1.Redacted().Referer.Get()
	assertPatchRedacted(t, "CategoryOptionsPatch", rh, p1RedRef, rp, "p1-tok", "p1-ref", "p1-secret")

	tPatch1 := option.TaskOptionsPatch{
		Out:           algebraic.SetPatch("a.bin"),
		ProxyOverride: algebraic.SetPatch(mustProxy(t, "socks5://bob:t-secret@proxy.lan:1080")),
		Header:        algebraic.SetPatch([]string{"Authorization: Bearer t-tok"}),
		Referer:       algebraic.SetPatch("https://t.example/?token=t-ref"),
	}
	tPatch2 := option.TaskOptionsPatch{
		Out:      algebraic.ClearPatch[string](),
		Checksum: algebraic.ClearPatch[option.Checksum](),
	}
	tComposed := tPatch1.Compose(tPatch2)
	if !tComposed.Out.IsClear() || !tComposed.Checksum.IsClear() || !tComposed.ProxyOverride.IsSet() {
		t.Fatalf("TaskOptionsPatch.Compose mismatch: %+v", tComposed)
	}
	tRed := tPatch1.Redacted()
	trh, _ := tRed.Header.Get()
	trp, _ := tRed.ProxyOverride.Get()
	trRef, _ := tRed.Referer.Get()
	assertPatchRedacted(t, "TaskOptionsPatch", trh, trRef, trp, "t-tok", "t-ref", "t-secret")

	// Validation: ClearPatch is always valid, invalid SetPatch fails closed.
	allClearCat := option.CategoryOptionsPatch{
		Dir:           algebraic.ClearPatch[string](),
		ProxyOverride: algebraic.ClearPatch[option.ProxyOverride](),
		SeedTime:      algebraic.ClearPatch[option.SeedTime](),
		Split:         algebraic.ClearPatch[int](),
	}
	if err := allClearCat.Validate(); err != nil {
		t.Fatalf("ClearPatch must always validate: %v", err)
	}

	badCat := option.CategoryOptionsPatch{
		Dir:           algebraic.SetPatch(""),
		ProxyOverride: algebraic.SetPatch(algebraic.Zero[option.ProxyOverride]()),
		SeedTime:      algebraic.SetPatch(algebraic.Zero[option.SeedTime]()),
	}
	if err := badCat.Validate(); !errors.Is(err, option.ErrInvalidOption) ||
		!errors.Is(err, option.ErrInvalidProxyOverride) ||
		!errors.Is(err, option.ErrInvalidSeedTime) {
		t.Fatalf("bad CategoryOptionsPatch.Validate = %v", err)
	}

	badTask := option.TaskOptionsPatch{
		Out:        algebraic.SetPatch(""),
		Checksum:   algebraic.SetPatch(algebraic.Zero[option.Checksum]()),
		SelectFile: algebraic.SetPatch(algebraic.Zero[option.FileSelection]()),
	}
	if err := badTask.Validate(); !errors.Is(err, option.ErrInvalidOption) ||
		!errors.Is(err, option.ErrInvalidChecksum) ||
		!errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("bad TaskOptionsPatch.Validate = %v", err)
	}

	// CategoryOptionsPatch JSON round-trip check.
	catJSON, err := jsonv2.Marshal(p2, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("Marshal CategoryOptionsPatch: %v", err)
	}
	if !strings.Contains(string(catJSON), `"dir":null`) || !strings.Contains(string(catJSON), `"seed_time":"unlimited"`) {
		t.Fatalf("CategoryOptionsPatch JSON unexpected: %s", catJSON)
	}
	var catDecoded option.CategoryOptionsPatch
	if err := jsonv2.Unmarshal(catJSON, &catDecoded); err != nil {
		t.Fatalf("Unmarshal CategoryOptionsPatch: %v", err)
	}
	if !catDecoded.Dir.IsClear() || !slices.Equal(catDecoded.ChangedKeys(), p2.ChangedKeys()) {
		t.Fatalf("CategoryOptionsPatch round-trip mismatch: %+v", catDecoded)
	}
}

func assertPatchRedacted(
	t *testing.T,
	label string,
	headers []string,
	referer string,
	proxy option.ProxyOverride,
	hdrSecret, refSecret, proxySecret string,
) {
	t.Helper()
	joined := strings.Join(headers, "\n")
	if strings.Contains(joined, hdrSecret) || !strings.Contains(joined, redact.Placeholder) {
		t.Fatalf("%s.Redacted() failed to redact Header: %v", label, headers)
	}
	if strings.Contains(referer, refSecret) || !strings.Contains(referer, redact.Placeholder) {
		t.Fatalf("%s.Redacted() failed to redact Referer: %q", label, referer)
	}
	text, err := proxy.MarshalText()
	if err != nil || strings.Contains(string(text), proxySecret) || !strings.Contains(string(text), redact.Placeholder) {
		t.Fatalf("%s.Redacted() failed to redact ProxyOverride: (%q, %v)", label, text, err)
	}
}
