package algebraic

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"slices"
	"testing"
	"time"
)

func TestOptionZeroAndExplicitZeroSemantics(t *testing.T) {
	none := None[int]()
	if none.IsSome() || !none.IsNone() || !none.IsZero() {
		t.Fatalf("None zero predicates invalid: some=%v none=%v zero=%v", none.IsSome(), none.IsNone(), none.IsZero())
	}
	if v, ok := none.Get(); ok || v != 0 || none.OrElse(42) != 42 {
		t.Fatalf("None extraction invalid: v=%d ok=%v orElse=%d", v, ok, none.OrElse(42))
	}

	someZero := Some(0)
	if !someZero.IsSome() || someZero.IsNone() || someZero.IsZero() {
		t.Fatalf("Some(0) predicates invalid: some=%v none=%v zero=%v", someZero.IsSome(), someZero.IsNone(), someZero.IsZero())
	}
	if v, ok := someZero.Get(); !ok || v != 0 || someZero.OrElse(42) != 0 {
		t.Fatalf("Some(0) extraction invalid: v=%d ok=%v orElse=%d", v, ok, someZero.OrElse(42))
	}
	if EqualOption(none, someZero) {
		t.Fatal("None and Some(0) must not be equal")
	}

	if !OptionFromPtr((*int)(nil)).IsNone() {
		t.Fatal("OptionFromPtr(nil) must return None")
	}
	raw := 7
	fromPtr := OptionFromPtr(&raw)
	raw = 99
	if got := fromPtr.OrElse(-1); got != 7 {
		t.Fatalf("OptionFromPtr must copy by value, got=%d", got)
	}
}

func TestOptionMonoidLaws(t *testing.T) {
	none := None[int]()
	samples := []Option[int]{none, Some(0), Some(1), Some(2)}
	for _, a := range samples {
		if !EqualOption(none.Or(a), a) || !EqualOption(a.Or(none), a) {
			t.Fatalf("Option.Or violated identity law: a=%+v", a)
		}
		if !EqualOption(a.Or(a), a) {
			t.Fatalf("Option.Or violated idempotence law: a=%+v", a)
		}
		assertOptionAssociative(t, a, samples)
	}
}

func assertOptionAssociative(t *testing.T, a Option[int], samples []Option[int]) {
	t.Helper()
	for _, b := range samples {
		for _, c := range samples {
			if !EqualOption(a.Or(b).Or(c), a.Or(b.Or(c))) {
				t.Fatalf("Option.Or violated associativity: a=%+v b=%+v c=%+v", a, b, c)
			}
		}
	}
}

func TestOptionJSONv2RoundTripAndOmitZero(t *testing.T) {
	type payload struct {
		Port    Option[uint16]   `json:"port,omitzero"`
		Timeout Option[Duration] `json:"timeout,omitzero"`
		Label   Option[string]   `json:"label"`
	}

	rawEmpty, err := jsonv2.Marshal(payload{}, jsonv2.Deterministic(true))
	if err != nil || string(rawEmpty) != `{"label":null}` {
		t.Fatalf("Marshal(empty) = (%s, %v), want %s", rawEmpty, err, `{"label":null}`)
	}

	explicitZero := payload{
		Port:    Some[uint16](0),
		Timeout: Some(ZeroDuration()),
		Label:   Some(""),
	}
	rawZero, err := jsonv2.Marshal(explicitZero, jsonv2.Deterministic(true))
	wantZero := `{"port":0,"timeout":"0s","label":""}`
	if err != nil || string(rawZero) != wantZero {
		t.Fatalf("Marshal(explicitZero) = (%s, %v), want %s", rawZero, err, wantZero)
	}

	var decoded payload
	if err := jsonv2.Unmarshal(rawZero, &decoded); err != nil {
		t.Fatalf("Unmarshal(rawZero) failed: %v", err)
	}
	if !EqualOption(decoded.Port, Some[uint16](0)) ||
		!EqualOption(decoded.Timeout, Some(ZeroDuration())) ||
		!EqualOption(decoded.Label, Some("")) {
		t.Fatalf("Unmarshal(rawZero) did not preserve explicit zero values: %+v", decoded)
	}
}

func TestOptionJSONv2ResetAndNilReceiver(t *testing.T) {
	opt := Some(123)
	if err := jsonv2.Unmarshal([]byte(`null`), &opt); err != nil || !opt.IsNone() {
		t.Fatalf("Unmarshal(null) = (%+v, %v), want None", opt, err)
	}
	opt = Some(456)
	if err := jsonv2.Unmarshal([]byte(`"not-an-int"`), &opt); err == nil || !opt.IsNone() {
		t.Fatalf("Unmarshal error must reset to None: opt=%+v err=%v", opt, err)
	}
	var nilOpt *Option[int]
	dec := jsontext.NewDecoder(bytes.NewReader([]byte(`1`)))
	if err := nilOpt.UnmarshalJSONFrom(dec); !errors.Is(err, ErrNilReceiver) {
		t.Fatalf("nil Option.UnmarshalJSONFrom = %v, want ErrNilReceiver", err)
	}
}

func TestNonEmptyZeroAndConstructors(t *testing.T) {
	var zero NonEmpty[string]
	if zero.IsValid() || !zero.IsZero() || zero.Len() != 0 || zero.Slice() != nil || zero.Tail() != nil {
		t.Fatalf("NonEmpty zero state invalid: valid=%v zero=%v len=%d", zero.IsValid(), zero.IsZero(), zero.Len())
	}
	if _, ok := zero.Head(); ok {
		t.Fatal("zero Head() must return false")
	}
	if _, ok := zero.At(0); ok {
		t.Fatal("zero At(0) must return false")
	}
	if EqualNonEmpty(zero, zero) || zero.Append("x").IsValid() {
		t.Fatal("zero NonEmpty Equal and Append must fail closed")
	}
	if _, err := NonEmptyFromSlice([]string(nil)); !errors.Is(err, ErrEmptySlice) {
		t.Fatalf("NonEmptyFromSlice(nil) = %v, want ErrEmptySlice", err)
	}
	if _, err := NonEmptyFromSlice([]string{}); !errors.Is(err, ErrEmptySlice) {
		t.Fatalf("NonEmptyFromSlice([]) = %v, want ErrEmptySlice", err)
	}
}

func TestNonEmptyImmutabilityAndIteration(t *testing.T) {
	src := []string{"a", "b", "c"}
	ne, err := NonEmptyFromSlice(src)
	if err != nil {
		t.Fatalf("NonEmptyFromSlice unexpected error: %v", err)
	}
	src[0] = "mutated-src"
	exported := ne.Slice()
	exported[1] = "mutated-export"
	tail := ne.Tail()
	tail[0] = "mutated-tail"
	if got := ne.Slice(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("defensive copy failed, internal elements mutated: %v", got)
	}

	h, okHead := ne.Head()
	v, okAt := ne.At(2)
	_, okNeg := ne.At(-1)
	_, okOOB := ne.At(3)
	if !okHead || h != "a" || !okAt || v != "c" || okNeg || okOOB {
		t.Fatalf("Head/At unexpected: head=(%q,%v) at2=(%q,%v) neg=%v oob=%v", h, okHead, v, okAt, okNeg, okOOB)
	}

	var collected []string
	for item := range ne.All() {
		collected = append(collected, item)
	}
	if !slices.Equal(collected, []string{"a", "b", "c"}) {
		t.Fatalf("All() = %v, want [a b c]", collected)
	}
	earlyCount := 0
	for range ne.All() {
		earlyCount++
		break
	}
	if earlyCount != 1 {
		t.Fatalf("All() early break count = %d, want 1", earlyCount)
	}
}

func TestNonEmptyForEachSyncClosureAndFailClosed(t *testing.T) {
	var zero NonEmpty[string]
	if err := zero.ForEach(func(string) error { return nil }); !errors.Is(err, ErrEmptySlice) {
		t.Fatalf("zero ForEach = %v, want ErrEmptySlice", err)
	}
	ne := NewNonEmpty("a", "b", "c")
	if err := ne.ForEach(nil); !errors.Is(err, ErrNilCallback) {
		t.Fatalf("ForEach(nil) = %v, want ErrNilCallback", err)
	}

	var visited []string
	if err := ne.ForEach(func(item string) error {
		visited = append(visited, item)
		return nil
	}); err != nil || !slices.Equal(visited, []string{"a", "b", "c"}) {
		t.Fatalf("ForEach full traversal invalid: visited=%v err=%v", visited, err)
	}

	stopErr := errors.New("stop-early")
	visited = nil
	err := ne.ForEach(func(item string) error {
		visited = append(visited, item)
		if item == "b" {
			return stopErr
		}
		return nil
	})
	if !errors.Is(err, stopErr) || !slices.Equal(visited, []string{"a", "b"}) {
		t.Fatalf("ForEach error short-circuit invalid: visited=%v err=%v", visited, err)
	}
}

func TestNonEmptySemigroupLaws(t *testing.T) {
	var zero NonEmpty[string]
	a := NewNonEmpty("a")
	b := NewNonEmpty("b", "c")
	c := NewNonEmpty("d")
	if !EqualNonEmpty(a.Concat(b).Concat(c), a.Concat(b.Concat(c))) {
		t.Fatal("NonEmpty.Concat violated associativity")
	}
	if !slices.Equal(a.Append("x", "y").Slice(), []string{"a", "x", "y"}) {
		t.Fatalf("Append result unexpected: %v", a.Append("x", "y").Slice())
	}
	if a.Concat(zero).IsValid() || zero.Concat(a).IsValid() || zero.Concat(zero).IsValid() {
		t.Fatal("invalid zero NonEmpty must be fail-closed absorbing in Concat")
	}
}

func TestNonEmptyJSONv2RoundTripAndErrors(t *testing.T) {
	var zero NonEmpty[string]
	if _, err := jsonv2.Marshal(zero); !errors.Is(err, ErrEmptySlice) {
		t.Fatalf("Marshal(zero NonEmpty) = %v, want ErrEmptySlice", err)
	}
	ne := NewNonEmpty("a", "b", "c")
	data, err := jsonv2.Marshal(ne, jsonv2.Deterministic(true))
	if err != nil || string(data) != `["a","b","c"]` {
		t.Fatalf("Marshal(ne) = (%s, %v)", data, err)
	}
	var roundTripped NonEmpty[string]
	if err := jsonv2.Unmarshal(data, &roundTripped); err != nil || !EqualNonEmpty(ne, roundTripped) {
		t.Fatalf("NonEmpty JSON round-trip failed: got=%v err=%v", roundTripped.Slice(), err)
	}

	for _, bad := range []string{`[]`, `null`, `"not-array"`, `[123]`} {
		target := NewNonEmpty("keep")
		if err := jsonv2.Unmarshal([]byte(bad), &target); err == nil || target.IsValid() {
			t.Fatalf("Unmarshal(%s) must fail and reset to zero: target=%v err=%v", bad, target.Slice(), err)
		}
	}
	malformedTarget := NewNonEmpty("keep")
	malformedErr := jsonv2.Unmarshal([]byte(`nul`), &malformedTarget)
	if _, ok := errors.AsType[*jsontext.SyntacticError](malformedErr); !ok || errors.Is(malformedErr, ErrEmptySlice) || malformedTarget.IsValid() {
		t.Fatalf("Unmarshal(nul) want *jsontext.SyntacticError (not ErrEmptySlice) and reset: target=%v err=%v", malformedTarget.Slice(), malformedErr)
	}
	var nilNE *NonEmpty[string]
	dec := jsontext.NewDecoder(bytes.NewReader([]byte(`["x"]`)))
	if err := nilNE.UnmarshalJSONFrom(dec); !errors.Is(err, ErrNilReceiver) {
		t.Fatalf("nil NonEmpty.UnmarshalJSONFrom = %v, want ErrNilReceiver", err)
	}
}

func TestFirstWinsSemanticsAndConversion(t *testing.T) {
	unset := UnsetFirstWins[string]()
	if unset.IsSet() || !unset.IsUnset() || !unset.IsZero() || !unset.ToOption().IsNone() {
		t.Fatal("UnsetFirstWins zero predicates invalid")
	}
	if v, ok := unset.Get(); ok || v != "" || unset.OrElse("fallback") != "fallback" {
		t.Fatalf("Unset extraction invalid: v=%q ok=%v", v, ok)
	}

	a := NewFirstWins("rpc")
	b := NewFirstWins("domain")
	c := NewFirstWins("yaml")
	if EqualFirstWins(a.Combine(b), b.Combine(a)) {
		t.Fatal("distinct set FirstWins values must not commute")
	}
	if got := FoldFirstWins(unset, a, b, c).OrElse(""); got != "rpc" {
		t.Fatalf("FoldFirstWins = %q, want rpc", got)
	}
	if !FoldFirstWins[string]().IsUnset() {
		t.Fatal("empty FoldFirstWins must return Unset identity")
	}
	if !EqualFirstWins(FirstWinsFromOption(Some("x")), NewFirstWins("x")) ||
		!FirstWinsFromOption(None[string]()).IsUnset() ||
		!EqualOption(a.ToOption(), Some("rpc")) {
		t.Fatal("FirstWins and Option conversion mismatch")
	}
}

func TestFirstWinsMonoidLaws(t *testing.T) {
	unset := UnsetFirstWins[string]()
	samples := []FirstWins[string]{unset, NewFirstWins(""), NewFirstWins("rpc"), NewFirstWins("yaml")}
	for _, x := range samples {
		if !EqualFirstWins(unset.Combine(x), x) || !EqualFirstWins(x.Combine(unset), x) {
			t.Fatalf("FirstWins violated identity law: x=%+v", x)
		}
		if !EqualFirstWins(x.Combine(x), x) {
			t.Fatalf("FirstWins violated idempotence law: x=%+v", x)
		}
		assertFirstWinsLeftAbsorbAndAssoc(t, x, samples)
	}
}

func assertFirstWinsLeftAbsorbAndAssoc(t *testing.T, x FirstWins[string], samples []FirstWins[string]) {
	t.Helper()
	for _, y := range samples {
		if x.IsSet() && !EqualFirstWins(x.Combine(y), x) {
			t.Fatalf("FirstWins violated left-absorbing law: x=%+v y=%+v", x, y)
		}
		for _, z := range samples {
			if !EqualFirstWins(x.Combine(y).Combine(z), x.Combine(y.Combine(z))) {
				t.Fatalf("FirstWins violated associativity: x=%+v y=%+v z=%+v", x, y, z)
			}
		}
	}
}

func TestFirstWinsJSONv2(t *testing.T) {
	a := NewFirstWins("rpc")
	raw, err := jsonv2.Marshal(a, jsonv2.Deterministic(true))
	if err != nil || string(raw) != `"rpc"` {
		t.Fatalf("Marshal(FirstWins) = (%s, %v)", raw, err)
	}
	var dst FirstWins[string]
	if err := jsonv2.Unmarshal(raw, &dst); err != nil || !EqualFirstWins(dst, a) {
		t.Fatalf("Unmarshal(FirstWins) = (%+v, %v)", dst, err)
	}
	if err := jsonv2.Unmarshal([]byte(`null`), &dst); err != nil || !dst.IsUnset() {
		t.Fatalf("Unmarshal(null) = (%+v, %v)", dst, err)
	}
	dst = a
	if err := jsonv2.Unmarshal([]byte(`123`), &dst); err == nil || !dst.IsUnset() {
		t.Fatalf("Unmarshal invalid value must reset to Unset: dst=%+v err=%v", dst, err)
	}
	var nilFW *FirstWins[string]
	dec := jsontext.NewDecoder(bytes.NewReader([]byte(`"x"`)))
	if err := nilFW.UnmarshalJSONFrom(dec); !errors.Is(err, ErrNilReceiver) {
		t.Fatalf("nil FirstWins.UnmarshalJSONFrom = %v, want ErrNilReceiver", err)
	}
}

func TestDurationJSONv2RoundTrip(t *testing.T) {
	_, bareErr := jsonv2.Marshal(5 * time.Second)
	if _, ok := errors.AsType[*jsonv2.SemanticError](bareErr); !ok {
		t.Fatalf("expected Go 1.27 json/v2 *SemanticError for bare time.Duration, got=%v", bareErr)
	}

	cases := []time.Duration{
		0,
		time.Nanosecond,
		500 * time.Millisecond,
		30 * time.Second,
		-5 * time.Minute,
		2*time.Hour + 3*time.Minute + 4*time.Second,
		time.Duration(math.MaxInt64),
		time.Duration(math.MinInt64),
	}
	for _, std := range cases {
		assertDurationRoundTrip(t, std)
	}
}

func assertDurationRoundTrip(t *testing.T, std time.Duration) {
	t.Helper()
	d := FromStdDuration(std)
	if d.Std() != std || d.IsZero() != (std == 0) || d.IsPositive() != (std > 0) || d.IsNegative() != (std < 0) {
		t.Fatalf("Duration properties invalid: d=%v std=%v", d, std)
	}
	appended, err := d.AppendText([]byte("prefix:"))
	marshaled, mErr := d.MarshalText()
	if err != nil || mErr != nil || string(appended) != "prefix:"+string(marshaled) {
		t.Fatalf("AppendText/MarshalText mismatch: appended=%q marshaled=%q errs=(%v,%v)", appended, marshaled, err, mErr)
	}
	raw, err := jsonv2.Marshal(d, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("jsonv2.Marshal(%v) failed: %v", std, err)
	}
	var out Duration
	if err := jsonv2.Unmarshal(raw, &out); err != nil || !out.Equal(d) || out.Compare(d) != 0 {
		t.Fatalf("Duration JSON round-trip failed: got=%v want=%v err=%v", out, d, err)
	}
	var buf bytes.Buffer
	if err := jsonv2.MarshalWrite(&buf, d, jsonv2.Deterministic(true)); err != nil || !bytes.Equal(buf.Bytes(), raw) {
		t.Fatalf("MarshalWrite(%v) mismatch: got=%q want=%q err=%v", std, buf.Bytes(), raw, err)
	}
}

func TestDurationDeterministicMapOverflowAndErrors(t *testing.T) {
	m := map[string]Duration{
		"zeta":  FromStdDuration(10 * time.Second),
		"alpha": FromStdDuration(250 * time.Millisecond),
		"mid":   ZeroDuration(),
	}
	wantMap := `{"alpha":"250ms","mid":"0s","zeta":"10s"}`
	for range 10 {
		raw, err := jsonv2.Marshal(m, jsonv2.Deterministic(true))
		if err != nil || string(raw) != wantMap {
			t.Fatalf("Deterministic map encode = (%s, %v), want %s", raw, err, wantMap)
		}
	}

	sum, err := FromStdDuration(2 * time.Second).CheckedAdd(FromStdDuration(3 * time.Second))
	if err != nil || !sum.Equal(FromStdDuration(5*time.Second)) {
		t.Fatalf("CheckedAdd(2s, 3s) = (%v, %v)", sum, err)
	}
	if _, err := FromStdDuration(time.Duration(math.MaxInt64)).CheckedAdd(FromStdDuration(1)); !errors.Is(err, ErrDurationOverflow) {
		t.Fatalf("positive overflow want ErrDurationOverflow, got=%v", err)
	}
	if _, err := FromStdDuration(time.Duration(math.MinInt64)).CheckedAdd(FromStdDuration(-1)); !errors.Is(err, ErrDurationOverflow) {
		t.Fatalf("negative overflow want ErrDurationOverflow, got=%v", err)
	}

	for _, bad := range []string{"", " ", "5s ", " 5s", "10", "abc", "1d", "9999999999999999999h"} {
		if _, err := ParseDuration(bad); !errors.Is(err, ErrInvalidDuration) {
			t.Fatalf("ParseDuration(%q) = %v, want ErrInvalidDuration", bad, err)
		}
	}
	dst := FromStdDuration(9 * time.Second)
	if err := jsonv2.Unmarshal([]byte(`5000`), &dst); err == nil {
		t.Fatal("Unmarshal JSON number into Duration must fail")
	}
	if err := dst.UnmarshalText([]byte("invalid")); !errors.Is(err, ErrInvalidDuration) || !dst.IsZero() {
		t.Fatalf("UnmarshalText error must zero dst and return ErrInvalidDuration: dst=%v err=%v", dst, err)
	}
	var nilDur *Duration
	if err := nilDur.UnmarshalText([]byte("5s")); !errors.Is(err, ErrNilReceiver) {
		t.Fatalf("nil Duration UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func TestRejectJSONNullAndUnmarshalJSONNoNull(t *testing.T) {
	baseErr := errors.New("custom-base")
	nilErr := errors.New("custom-nil")

	if isNull, err := RejectJSONNull(nil, baseErr); !isNull || !errors.Is(err, ErrNilReceiver) {
		t.Fatalf("RejectJSONNull(nil) = (%v, %v), want (true, ErrNilReceiver)", isNull, err)
	}

	decNull := jsontext.NewDecoder(bytes.NewReader([]byte(`null`)))
	if isNull, err := RejectJSONNull(decNull, baseErr); !isNull || !errors.Is(err, baseErr) || !errors.Is(err, ErrJSONNullForbidden) {
		t.Fatalf("RejectJSONNull(null, baseErr) = (%v, %v)", isNull, err)
	}

	decNullNoBase := jsontext.NewDecoder(bytes.NewReader([]byte(`null`)))
	if isNull, err := RejectJSONNull(decNullNoBase, nil); !isNull || !errors.Is(err, ErrJSONNullForbidden) {
		t.Fatalf("RejectJSONNull(null, nil) = (%v, %v)", isNull, err)
	}

	decBad := jsontext.NewDecoder(bytes.NewReader([]byte(`nul`)))
	isNull, err := RejectJSONNull(decBad, baseErr)
	if _, ok := errors.AsType[*jsontext.SyntacticError](err); !isNull || !ok || errors.Is(err, ErrJSONNullForbidden) {
		t.Fatalf("RejectJSONNull(nul) = (%v, %v), want syntactic error", isNull, err)
	}

	decStr := jsontext.NewDecoder(bytes.NewReader([]byte(`"ok"`)))
	if isNull, err := RejectJSONNull(decStr, baseErr); isNull || err != nil {
		t.Fatalf("RejectJSONNull(\"ok\") = (%v, %v), want (false, nil)", isNull, err)
	}

	var dst string
	build := func(w string) (string, error) {
		if w == "bad" {
			return "", baseErr
		}
		return "built:" + w, nil
	}
	if err := UnmarshalJSONNoNull((*string)(nil), decStr, nilErr, baseErr, build); !errors.Is(err, nilErr) {
		t.Fatalf("nil dst = %v, want nilErr", err)
	}
	if err := UnmarshalJSONNoNull(&dst, nil, nil, baseErr, build); !errors.Is(err, ErrNilReceiver) {
		t.Fatalf("nil dec with nil nilErr = %v, want ErrNilReceiver", err)
	}
	if err := UnmarshalJSONNoNull[string, string](&dst, jsontext.NewDecoder(bytes.NewReader([]byte(`"x"`))), nilErr, baseErr, nil); !errors.Is(err, ErrNilCallback) {
		t.Fatalf("nil build = %v, want ErrNilCallback", err)
	}

	dst = "stale"
	if err := UnmarshalJSONNoNull(&dst, jsontext.NewDecoder(bytes.NewReader([]byte(`null`))), nilErr, baseErr, build); !errors.Is(err, baseErr) || dst != "" {
		t.Fatalf("null input = (dst=%q, err=%v), want empty dst and baseErr", dst, err)
	}
	dst = "stale"
	if err := UnmarshalJSONNoNull(&dst, jsontext.NewDecoder(bytes.NewReader([]byte(`"bad"`))), nilErr, baseErr, build); !errors.Is(err, baseErr) || dst != "" {
		t.Fatalf("build error = (dst=%q, err=%v), want empty dst and baseErr", dst, err)
	}
	if err := UnmarshalJSONNoNull(&dst, jsontext.NewDecoder(bytes.NewReader([]byte(`"good"`))), nilErr, baseErr, build); err != nil || dst != "built:good" {
		t.Fatalf("valid input = (dst=%q, err=%v), want built:good", dst, err)
	}
}

func FuzzParseDuration(f *testing.F) {
	for _, seed := range []string{"0s", "1ns", "-5s", "1h30m", "250ms", "", "invalid", "1000000000h"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		d, err := ParseDuration(raw)
		if err != nil {
			if !errors.Is(err, ErrInvalidDuration) {
				t.Fatalf("ParseDuration(%q) error did not wrap ErrInvalidDuration: %v", raw, err)
			}
			return
		}
		text, err := d.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%v) failed: %v", d, err)
		}
		d2, err := ParseDuration(string(text))
		if err != nil || !d.Equal(d2) {
			t.Fatalf("Duration canonical round-trip broke idempotence: raw=%q text=%q d=%v d2=%v err=%v", raw, text, d, d2, err)
		}
	})
}
