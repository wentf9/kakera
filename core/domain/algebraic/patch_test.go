package algebraic

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"testing"
	"time"
)

func TestPatchZeroAndExplicitZeroSemantics(t *testing.T) {
	var zero Patch[int]
	assertPatchState(t, "zero", zero, true, true, false, false, 0, false)
	assertPatchState(t, "UnsetPatch", UnsetPatch[int](), true, true, false, false, 0, false)
	assertPatchState(t, "Zero[Patch]", Zero[Patch[int]](), true, true, false, false, 0, false)
	assertPatchState(t, "ClearPatch", ClearPatch[int](), false, false, false, true, 0, false)
	assertPatchState(t, "SetPatch(0)", SetPatch(0), false, false, true, false, 0, true)

	setEmptyStr := SetPatch("")
	if !setEmptyStr.IsSet() || setEmptyStr.IsUnset() || setEmptyStr.IsZero() || setEmptyStr.IsClear() {
		t.Fatalf("SetPatch(\"\") predicates invalid: %+v", setEmptyStr)
	}
	if v, ok := setEmptyStr.Get(); !ok || v != "" {
		t.Fatalf("SetPatch(\"\").Get() = (%q, %v), want (\"\", true)", v, ok)
	}

	setFalse := SetPatch(false)
	if !setFalse.IsSet() || setFalse.IsUnset() || setFalse.IsZero() || setFalse.IsClear() {
		t.Fatalf("SetPatch(false) predicates invalid: %+v", setFalse)
	}
	if v, ok := setFalse.Get(); !ok || v {
		t.Fatalf("SetPatch(false).Get() = (%v, %v), want (false, true)", v, ok)
	}

	if EqualPatch(UnsetPatch[int](), SetPatch(0)) ||
		EqualPatch(UnsetPatch[int](), ClearPatch[int]()) ||
		EqualPatch(ClearPatch[int](), SetPatch(0)) {
		t.Fatal("UnsetPatch, SetPatch(0), and ClearPatch must be pairwise distinct")
	}
	if EqualPatch(UnsetPatch[string](), SetPatch("")) || EqualPatch(ClearPatch[string](), SetPatch("")) {
		t.Fatal("string Unset/Clear/Set(\"\") must be pairwise distinct")
	}
	if EqualPatch(UnsetPatch[bool](), SetPatch(false)) || EqualPatch(ClearPatch[bool](), SetPatch(false)) {
		t.Fatal("bool Unset/Clear/Set(false) must be pairwise distinct")
	}

	invalid := Patch[int]{kind: patchKind(99), val: 42}
	assertPatchState(t, "invalid", invalid, false, false, false, false, 0, false)
}

func assertPatchState(
	t *testing.T,
	label string,
	p Patch[int],
	wantUnset, wantZero, wantSet, wantClear bool,
	wantVal int,
	wantOK bool,
) {
	t.Helper()
	if p.IsUnset() != wantUnset || p.IsZero() != wantZero || p.IsSet() != wantSet || p.IsClear() != wantClear {
		t.Fatalf(
			"%s predicates = (unset=%v zero=%v set=%v clear=%v), want (%v %v %v %v)",
			label, p.IsUnset(), p.IsZero(), p.IsSet(), p.IsClear(),
			wantUnset, wantZero, wantSet, wantClear,
		)
	}
	if v, ok := p.Get(); v != wantVal || ok != wantOK {
		t.Fatalf("%s.Get() = (%d, %v), want (%d, %v)", label, v, ok, wantVal, wantOK)
	}
}

func TestPatchMonoidAndActionLaws(t *testing.T) {
	unset := UnsetPatch[int]()
	samples := []Patch[int]{unset, SetPatch(0), SetPatch(1), ClearPatch[int]()}
	states := []Option[int]{None[int](), Some(0), Some(2)}

	for _, p := range samples {
		if !EqualPatch(unset.Compose(p), p) || !EqualPatch(p.Compose(unset), p) {
			t.Fatalf("Patch.Compose violated identity law: p=%+v", p)
		}
		if !EqualPatch(p.Compose(p), p) {
			t.Fatalf("Patch.Compose violated idempotence law: p=%+v", p)
		}
		assertPatchAssociative(t, p, samples)
		assertPatchActionHomomorphism(t, p, samples, states)
	}

	for _, cur := range states {
		if !EqualOption(unset.Apply(cur), cur) {
			t.Fatalf("UnsetPatch.Apply(%+v) = %+v, want unchanged", cur, unset.Apply(cur))
		}
	}

	if EqualPatch(SetPatch(0).Compose(SetPatch(1)), SetPatch(1).Compose(SetPatch(0))) {
		t.Fatal("distinct SetPatch compositions must not commute")
	}
	if EqualPatch(SetPatch(1).Compose(ClearPatch[int]()), ClearPatch[int]().Compose(SetPatch(1))) {
		t.Fatal("SetPatch and ClearPatch compositions must not commute")
	}

	invalid := Patch[int]{kind: patchKind(99), val: 7}
	for _, cur := range states {
		if !EqualOption(invalid.Apply(cur), cur) {
			t.Fatalf("invalid Patch.Apply(%+v) = %+v, want fail-closed cur", cur, invalid.Apply(cur))
		}
	}
	if !EqualPatch(SetPatch(5).Compose(invalid), SetPatch(5)) {
		t.Fatal("SetPatch(5).Compose(invalid) must fail closed to left receiver")
	}
	if !EqualPatch(invalid.Compose(SetPatch(5)), SetPatch(5)) {
		t.Fatal("invalid.Compose(SetPatch(5)) must return SetPatch(5)")
	}
	if !EqualPatch(invalid.Compose(ClearPatch[int]()), ClearPatch[int]()) {
		t.Fatal("invalid.Compose(ClearPatch()) must return ClearPatch()")
	}
	if got := invalid.Compose(unset); !EqualOption(got.Apply(Some(2)), Some(2)) {
		t.Fatalf("invalid.Compose(Unset).Apply(Some(2)) = %+v, want Some(2)", got.Apply(Some(2)))
	}
}

func assertPatchAssociative(t *testing.T, p Patch[int], samples []Patch[int]) {
	t.Helper()
	for _, q := range samples {
		for _, r := range samples {
			lhs := p.Compose(q).Compose(r)
			rhs := p.Compose(q.Compose(r))
			if !EqualPatch(lhs, rhs) {
				t.Fatalf("Patch.Compose violated associativity: p=%+v q=%+v r=%+v lhs=%+v rhs=%+v", p, q, r, lhs, rhs)
			}
		}
	}
}

func assertPatchActionHomomorphism(t *testing.T, p Patch[int], samples []Patch[int], states []Option[int]) {
	t.Helper()
	for _, q := range samples {
		composed := p.Compose(q)
		for _, cur := range states {
			lhs := composed.Apply(cur)
			rhs := q.Apply(p.Apply(cur))
			if !EqualOption(lhs, rhs) {
				t.Fatalf("Patch action homomorphism failed: p=%+v q=%+v cur=%+v lhs=%+v rhs=%+v", p, q, cur, lhs, rhs)
			}
		}
	}
}

func TestPatchEqualSymmetryAndEdgeCases(t *testing.T) {
	invalid := Patch[int]{kind: patchKind(99), val: 1}
	dirtyUnset := Patch[int]{kind: patchUnset, val: 7}
	dirtyClear := Patch[int]{kind: patchClear, val: 7}

	if EqualPatch(invalid, invalid) {
		t.Fatal("EqualPatch(invalid, invalid) must fail closed and return false")
	}
	if !EqualPatch(dirtyUnset, UnsetPatch[int]()) {
		t.Fatal("EqualPatch must treat all patchUnset values as equal regardless of stale val")
	}
	if !EqualPatch(dirtyClear, ClearPatch[int]()) {
		t.Fatal("EqualPatch must treat all patchClear values as equal regardless of stale val")
	}

	all := []Patch[int]{
		UnsetPatch[int](),
		dirtyUnset,
		SetPatch(0),
		SetPatch(1),
		ClearPatch[int](),
		dirtyClear,
		invalid,
	}
	for _, a := range all {
		for _, b := range all {
			if EqualPatch(a, b) != EqualPatch(b, a) {
				t.Fatalf("EqualPatch violated symmetry: a=%+v b=%+v", a, b)
			}
		}
	}
}

func TestPatchJSONv2RFC7396RoundTrip(t *testing.T) {
	type patchPayload struct {
		Count   Patch[int]      `json:"count,omitzero"`
		Name    Patch[string]   `json:"name,omitzero"`
		Flag    Patch[bool]     `json:"flag,omitzero"`
		Timeout Patch[Duration] `json:"timeout,omitzero"`
	}

	rawEmpty, err := jsonv2.Marshal(patchPayload{}, jsonv2.Deterministic(true))
	if err != nil || string(rawEmpty) != `{}` {
		t.Fatalf("Marshal(all unset) = (%s, %v), want {}", rawEmpty, err)
	}
	var decodedEmpty patchPayload
	if err := jsonv2.Unmarshal(rawEmpty, &decodedEmpty); err != nil {
		t.Fatalf("Unmarshal({}) failed: %v", err)
	}
	if !decodedEmpty.Count.IsUnset() || !decodedEmpty.Name.IsUnset() || !decodedEmpty.Flag.IsUnset() || !decodedEmpty.Timeout.IsUnset() {
		t.Fatalf("Unmarshal({}) expected all Unset: %+v", decodedEmpty)
	}

	explicitZerosAndClear := patchPayload{
		Count:   SetPatch(0),
		Name:    SetPatch(""),
		Flag:    SetPatch(false),
		Timeout: ClearPatch[Duration](),
	}
	rawZero, err := jsonv2.Marshal(explicitZerosAndClear, jsonv2.Deterministic(true))
	wantZero := `{"count":0,"name":"","flag":false,"timeout":null}`
	if err != nil || string(rawZero) != wantZero {
		t.Fatalf("Marshal(explicitZerosAndClear) = (%s, %v), want %s", rawZero, err, wantZero)
	}

	var decodedZero patchPayload
	if err := jsonv2.Unmarshal(rawZero, &decodedZero); err != nil {
		t.Fatalf("Unmarshal(rawZero) failed: %v", err)
	}
	if !EqualPatch(decodedZero.Count, SetPatch(0)) ||
		!EqualPatch(decodedZero.Name, SetPatch("")) ||
		!EqualPatch(decodedZero.Flag, SetPatch(false)) ||
		!EqualPatch(decodedZero.Timeout, ClearPatch[Duration]()) {
		t.Fatalf("Unmarshal(rawZero) mismatch: %+v", decodedZero)
	}

	partial := patchPayload{
		Count:   ClearPatch[int](),
		Timeout: SetPatch(FromStdDuration(5 * time.Second)),
	}
	rawPartial, err := jsonv2.Marshal(partial, jsonv2.Deterministic(true))
	wantPartial := `{"count":null,"timeout":"5s"}`
	if err != nil || string(rawPartial) != wantPartial {
		t.Fatalf("Marshal(partial) = (%s, %v), want %s", rawPartial, err, wantPartial)
	}

	var decodedPartial patchPayload
	if err := jsonv2.Unmarshal(rawPartial, &decodedPartial); err != nil {
		t.Fatalf("Unmarshal(rawPartial) failed: %v", err)
	}
	if !EqualPatch(decodedPartial.Count, ClearPatch[int]()) ||
		!decodedPartial.Name.IsUnset() ||
		!decodedPartial.Flag.IsUnset() ||
		!EqualPatch(decodedPartial.Timeout, SetPatch(FromStdDuration(5*time.Second))) {
		t.Fatalf("Unmarshal(rawPartial) mismatch: %+v", decodedPartial)
	}

	p := SetPatch(42)
	if err := jsonv2.Unmarshal([]byte(`null`), &p); err != nil || !p.IsClear() {
		t.Fatalf("Unmarshal(null) over Set = (%+v, %v), want Clear", p, err)
	}
	if err := jsonv2.Unmarshal([]byte(`7`), &p); err != nil || !EqualPatch(p, SetPatch(7)) {
		t.Fatalf("Unmarshal(7) over Clear = (%+v, %v), want Set(7)", p, err)
	}
}

func TestPatchJSONv2FailClosedAndErrors(t *testing.T) {
	if _, err := jsonv2.Marshal(UnsetPatch[int]()); !errors.Is(err, ErrUnsetPatchMarshal) {
		t.Fatalf("Marshal(UnsetPatch) = %v, want ErrUnsetPatchMarshal", err)
	}

	type missingOmitZero struct {
		Count Patch[int] `json:"count"`
	}
	if _, err := jsonv2.Marshal(missingOmitZero{}); !errors.Is(err, ErrUnsetPatchMarshal) {
		t.Fatalf("Marshal(struct without omitzero) = %v, want ErrUnsetPatchMarshal", err)
	}

	type withOmitZero struct {
		Count Patch[int] `json:"count,omitzero"`
	}
	invalid := Patch[int]{kind: patchKind(99)}
	if _, err := jsonv2.Marshal(invalid); !errors.Is(err, ErrUnsetPatchMarshal) {
		t.Fatalf("Marshal(invalid Patch) = %v, want ErrUnsetPatchMarshal", err)
	}
	if _, err := jsonv2.Marshal(withOmitZero{Count: invalid}); !errors.Is(err, ErrUnsetPatchMarshal) {
		t.Fatalf("Marshal(struct with omitzero and invalid Patch) = %v, want ErrUnsetPatchMarshal", err)
	}

	var nilPatch *Patch[int]
	dec := jsontext.NewDecoder(bytes.NewReader([]byte(`1`)))
	if err := nilPatch.UnmarshalJSONFrom(dec); !errors.Is(err, ErrNilReceiver) {
		t.Fatalf("nil Patch.UnmarshalJSONFrom = %v, want ErrNilReceiver", err)
	}

	p := SetPatch(123)
	if err := p.UnmarshalJSONFrom(nil); !errors.Is(err, ErrNilReceiver) || !p.IsUnset() {
		t.Fatalf("UnmarshalJSONFrom(nil dec) = (%+v, %v), want Unset and ErrNilReceiver", p, err)
	}

	p = SetPatch(456)
	if err := jsonv2.Unmarshal([]byte(`"not-an-int"`), &p); err == nil || !p.IsUnset() {
		t.Fatalf("Unmarshal type error from Set must reset to Unset: p=%+v err=%v", p, err)
	}

	p = ClearPatch[int]()
	if err := jsonv2.Unmarshal([]byte(`"not-an-int"`), &p); err == nil || !p.IsUnset() {
		t.Fatalf("Unmarshal type error from Clear must reset to Unset: p=%+v err=%v", p, err)
	}

	p = SetPatch(789)
	malformedErr := jsonv2.Unmarshal([]byte(`nul`), &p)
	if _, ok := errors.AsType[*jsontext.SyntacticError](malformedErr); !ok || !p.IsUnset() {
		t.Fatalf("Unmarshal(nul) want *jsontext.SyntacticError and reset to Unset: p=%+v err=%v", p, malformedErr)
	}
}
