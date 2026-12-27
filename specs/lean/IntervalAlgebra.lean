/-!
# IntervalAlgebra: Canonical Interval Sets, Binary Codec Overflow Safety & Bitfield Projection

Pure-stdlib Lean 4 formal specification (L0) for `core/domain/interval/{set.go,codec.go,bitfield.go,errors.go}`.
Anchored Go regression tests:
- `core/domain/interval/interval_test.go` (`ErrRangeOverflow`, `TestProjectBitfield`)
- `core/domain/interval/fuzz_test.go` (`FuzzIntervalAddAndMissing`, `FuzzIntervalBinaryCodec`, `FuzzProjectBitfield`)
-/

namespace IntervalAlgebra

/-! ## 1. Independent Mathematical Reference Semantics -/

structure IRange where
  start : Int
  stop  : Int
  deriving DecidableEq, Repr

def ValidRange (r : IRange) : Prop := 0 ≤ r.start ∧ r.start < r.stop
def InRange (x : Int) (r : IRange) : Prop := r.start ≤ x ∧ x < r.stop
def InSet (x : Int) (rs : List IRange) : Prop := ∃ r ∈ rs, InRange x r

/-- Independent canonical representation: valid, strictly ordered, disjoint, and non-adjacent (`r₁.stop < r₂.start`). -/
inductive Canonical : List IRange → Prop where
  | nil : Canonical []
  | single {r} : ValidRange r → Canonical [r]
  | cons {r₁ r₂ rest} :
      ValidRange r₁ → r₁.stop < r₂.start → Canonical (r₂ :: rest) → Canonical (r₁ :: r₂ :: rest)

theorem canonical_tail {r : IRange} {rs : List IRange} (h : Canonical (r :: rs)) : Canonical rs := by
  cases h with | single _ => exact .nil | cons _ _ htail => exact htail

theorem canonical_head_valid {r : IRange} {rs : List IRange} (h : Canonical (r :: rs)) : ValidRange r := by
  cases h with | single hv => exact hv | cons hv _ _ => exact hv

theorem canonical_all_valid {rs : List IRange} (h : Canonical rs) : ∀ r ∈ rs, ValidRange r := by
  induction h with
  | nil => intro _ hr; cases hr
  | single hv => intro _ hr; rw [List.mem_singleton.mp hr]; exact hv
  | cons hv _ _ ih =>
    intro r hr
    rcases List.mem_cons.mp hr with rfl | hmem
    · exact hv
    · exact ih r hmem

private theorem canonical_head_lt_all {r : IRange} {rs : List IRange} (hc : Canonical (r :: rs)) :
    ∀ r' ∈ rs, r.stop < r'.start := by
  induction rs generalizing r with
  | nil => intro _ hm; cases hm
  | cons r₂ rest ih =>
    cases hc with
    | cons _ hlt htail =>
      intro r' hm
      rcases List.mem_cons.mp hm with rfl | hmem
      · exact hlt
      · have hv₂ := canonical_head_valid htail
        have hlt₂ := ih htail r' hmem
        unfold ValidRange at hv₂; omega

/-! ## 2. Canonical Insertion & Coalescing (`Set.Add` / `Set.New`) -/

/-- Recursive model of `Set.Add` coalescing overlapping or adjacent intervals (`h.stop ≥ n.start ∧ n.stop ≥ h.start`). -/
def addRange (n : IRange) : List IRange → List IRange
  | [] => [n]
  | h :: t =>
    if h.stop < n.start then h :: addRange n t
    else if n.stop < h.start then n :: h :: t
    else addRange ⟨min h.start n.start, max h.stop n.stop⟩ t

private theorem addRange_min_start {rs : List IRange} {n : IRange} {lb : Int}
    (hc : Canonical rs) (hlb_n : lb < n.start) (hlb_all : ∀ r ∈ rs, lb < r.start) :
    ∀ h t, addRange n rs = h :: t → lb < h.start := by
  induction rs generalizing n with
  | nil =>
    intro h t heq; simp only [addRange, List.cons.injEq] at heq
    rcases heq with ⟨rfl, _⟩; exact hlb_n
  | cons r rest ih =>
    intro h t heq; unfold addRange at heq
    split at heq
    · injection heq with h1 _; subst h1; exact hlb_all r (by simp)
    · split at heq
      · injection heq with h1 _; subst h1; exact hlb_n
      · have hr : lb < r.start := hlb_all r (by simp)
        have hrest : ∀ x ∈ rest, lb < x.start := fun x hx => hlb_all x (by simp [hx])
        have hmin : lb < ({ start := min r.start n.start, stop := max r.stop n.stop } : IRange).start := by
          simp only; omega
        exact ih (canonical_tail hc) hmin hrest h t heq

/-- Universal soundness: `addRange` always preserves the independent `Canonical` invariant. -/
theorem addRange_preserves_canonical (rs : List IRange) (n : IRange)
    (hc : Canonical rs) (hn : ValidRange n) : Canonical (addRange n rs) := by
  induction rs generalizing n with
  | nil => simp only [addRange]; exact .single hn
  | cons r rest ih =>
    unfold addRange
    split
    · rename_i hlt
      have hv_r := canonical_head_valid hc
      have htail_c := canonical_tail hc
      have hrec := ih n htail_c hn
      cases hEq : addRange n rest with
      | nil => exact .single hv_r
      | cons h' t' =>
        rw [hEq] at hrec
        exact .cons hv_r (addRange_min_start htail_c hlt (canonical_head_lt_all hc) h' t' hEq) hrec
    · split
      · rename_i _ hlt2; exact .cons hn hlt2 hc
      · have hv_r := canonical_head_valid hc
        have hm : ValidRange ⟨min r.start n.start, max r.stop n.stop⟩ := by
          unfold ValidRange at hv_r hn ⊢; simp only; omega
        exact ih ⟨min r.start n.start, max r.stop n.stop⟩ (canonical_tail hc) hm

/-- Independent point-set coverage equivalence for `addRange`. -/
theorem addRange_mem_equiv (rs : List IRange) (n : IRange) (x : Int)
    (hc : Canonical rs) (hn : ValidRange n) :
    InSet x (addRange n rs) ↔ InSet x rs ∨ InRange x n := by
  induction rs generalizing n with
  | nil => simp [addRange, InSet]
  | cons r rest ih =>
    unfold addRange
    split
    · have hrec := ih n (canonical_tail hc) hn
      simp only [InSet, List.mem_cons] at hrec ⊢
      constructor
      · rintro ⟨a, rfl | hm, hx⟩
        · exact Or.inl ⟨a, Or.inl rfl, hx⟩
        · rcases hrec.mp ⟨a, hm, hx⟩ with ⟨b, hmb, hxb⟩ | hxn
          · exact Or.inl ⟨b, Or.inr hmb, hxb⟩
          · exact Or.inr hxn
      · rintro (⟨a, rfl | hm, hx⟩ | hxn)
        · exact ⟨a, Or.inl rfl, hx⟩
        · rcases hrec.mpr (Or.inl ⟨a, hm, hx⟩) with ⟨b, hmb, hxb⟩; exact ⟨b, Or.inr hmb, hxb⟩
        · rcases hrec.mpr (Or.inr hxn) with ⟨b, hmb, hxb⟩; exact ⟨b, Or.inr hmb, hxb⟩
    · split
      · simp only [InSet, List.mem_cons]
        constructor
        · rintro ⟨a, rfl | rfl | hm, hx⟩
          · exact Or.inr hx
          · exact Or.inl ⟨a, Or.inl rfl, hx⟩
          · exact Or.inl ⟨a, Or.inr hm, hx⟩
        · rintro (⟨a, rfl | hm, hx⟩ | hxn)
          · exact ⟨a, Or.inr (Or.inl rfl), hx⟩
          · exact ⟨a, Or.inr (Or.inr hm), hx⟩
          · exact ⟨n, Or.inl rfl, hxn⟩
      · rename_i hge1 hge2
        have hv_r := canonical_head_valid hc
        let m : IRange := ⟨min r.start n.start, max r.stop n.stop⟩
        have hm_valid : ValidRange m := by unfold ValidRange at hv_r hn ⊢; simp only [m]; omega
        have hrec := ih m (canonical_tail hc) hm_valid
        have hmerge_pt : InRange x m ↔ InRange x r ∨ InRange x n := by
          unfold InRange; unfold ValidRange at hv_r hn; simp only [m]; omega
        simp only [InSet, List.mem_cons] at hrec ⊢
        constructor
        · intro h
          rcases hrec.mp h with ⟨a, ha, hx⟩ | hxm
          · exact Or.inl ⟨a, Or.inr ha, hx⟩
          · rcases hmerge_pt.mp hxm with hxr | hxn
            · exact Or.inl ⟨r, Or.inl rfl, hxr⟩
            · exact Or.inr hxn
        · rintro (⟨a, rfl | ha, hx⟩ | hxn)
          · exact hrec.mpr (Or.inr (hmerge_pt.mpr (Or.inl hx)))
          · exact hrec.mpr (Or.inl ⟨a, ha, hx⟩)
          · exact hrec.mpr (Or.inr (hmerge_pt.mpr (Or.inr hxn)))

def normalize (raw : List IRange) : List IRange :=
  raw.foldl (fun acc r => addRange r acc) []

private theorem foldl_addRange_sound (raw acc : List IRange)
    (hacc : Canonical acc) (hraw : ∀ r ∈ raw, ValidRange r) :
    Canonical (raw.foldl (fun s r => addRange r s) acc) ∧
    (∀ x, InSet x (raw.foldl (fun s r => addRange r s) acc) ↔ InSet x acc ∨ InSet x raw) := by
  induction raw generalizing acc with
  | nil => exact ⟨hacc, fun _ => by simp [InSet]⟩
  | cons r rest ih =>
    have hvr := hraw r (by simp)
    have ⟨hc_fin, heq_fin⟩ := ih (addRange r acc) (addRange_preserves_canonical acc r hacc hvr) (fun y hy => hraw y (by simp [hy]))
    refine ⟨hc_fin, fun x => ?_⟩
    simp only [List.foldl_cons]
    rw [heq_fin x, addRange_mem_equiv acc r x hacc hvr]
    simp only [InSet, List.mem_cons]
    constructor
    · rintro ((⟨a, ha, hx⟩ | hxr) | ⟨a, ha, hx⟩)
      · exact Or.inl ⟨a, ha, hx⟩
      · exact Or.inr ⟨r, Or.inl rfl, hxr⟩
      · exact Or.inr ⟨a, Or.inr ha, hx⟩
    · rintro (⟨a, ha, hx⟩ | ⟨a, rfl | ha, hx⟩)
      · exact Or.inl (Or.inl ⟨a, ha, hx⟩)
      · exact Or.inl (Or.inr hx)
      · exact Or.inr ⟨a, ha, hx⟩

theorem normalize_sound (raw : List IRange) (hraw : ∀ r ∈ raw, ValidRange r) :
    Canonical (normalize raw) ∧ (∀ x, InSet x (normalize raw) ↔ InSet x raw) := by
  have ⟨hc, heq⟩ := foldl_addRange_sound raw [] .nil hraw
  exact ⟨hc, fun x => by rw [normalize, heq x]; simp [InSet]⟩

/-! ## 3. Binary Codec & `UInt64 → Int64` Overflow Safety (`codec.go`) -/

def maxInt64Nat : Nat := 9223372036854775807 -- 2^63 - 1
def maxBinaryRanges : Nat := 65536

/-- Two's-complement conversion matching Go's `int64(u)` for a `uint64` value. -/
def toSigned64 (u : UInt64) : Int :=
  if u.toNat ≤ maxInt64Nat then Int.ofNat u.toNat else Int.ofNat u.toNat - Int.ofNat (2 ^ 64)

/-- Pre-fix vulnerable decoder: casts `uint64` directly to `int64` without checking `> MaxInt64`. -/
def unmarshalPairUnsafe (uStart uEnd : UInt64) : Option IRange :=
  if toSigned64 uEnd > toSigned64 uStart then some ⟨toSigned64 uStart, toSigned64 uEnd⟩ else none

/-- Post-fix guarded decoder matching `codec.go:38-46` (`ErrRangeOverflow` + `ErrInvalidRange`). -/
def unmarshalPairSafe (uStart uEnd : UInt64) : Option IRange :=
  if uStart.toNat > maxInt64Nat || uEnd.toNat > maxInt64Nat then none
  else if Int.ofNat uEnd.toNat > Int.ofNat uStart.toNat then some ⟨Int.ofNat uStart.toNat, Int.ofNat uEnd.toNat⟩
  else none

/-- Pre-fix falsification counterexample anchored to `interval_test.go:223` (`overflow_start`). -/
theorem prefix_unmarshal_overflow_corrupts_int64 :
    let uStart : UInt64 := UInt64.ofNat (maxInt64Nat + 1)
    let uEnd   : UInt64 := UInt64.ofNat (2 ^ 64 - 1)
    (∃ r, unmarshalPairUnsafe uStart uEnd = some r ∧ ¬ ValidRange r) ∧
    unmarshalPairSafe uStart uEnd = none := by
  refine ⟨⟨⟨-(2 ^ 63), -1⟩, by decide, ?_⟩, by decide⟩
  unfold ValidRange; simp only; omega

def marshalBinary (rs : List IRange) : List (UInt64 × UInt64) :=
  rs.map fun r => (UInt64.ofNat r.start.toNat, UInt64.ofNat r.stop.toNat)

def unmarshalLoop (prevEnd : Option Int) : List (UInt64 × UInt64) → Option (List IRange)
  | [] => some []
  | (us, ue) :: rest =>
    match unmarshalPairSafe us ue with
    | none => none
    | some r =>
      match prevEnd with
      | some pe => if pe ≥ r.start then none else (unmarshalLoop (some r.stop) rest).map (r :: ·)
      | none    => (unmarshalLoop (some r.stop) rest).map (r :: ·)

def unmarshalBinary (pairs : List (UInt64 × UInt64)) : Option (List IRange) :=
  if pairs.length > maxBinaryRanges then none else unmarshalLoop none pairs

private theorem unmarshalPairSafe_valid {us ue : UInt64} {r : IRange}
    (h : unmarshalPairSafe us ue = some r) : ValidRange r := by
  unfold unmarshalPairSafe at h
  split at h
  · cases h
  · split at h
    · rename_i _ hgt
      injection h with hEq; subst hEq
      unfold ValidRange; simp only [Int.ofNat_eq_natCast] at hgt ⊢; omega
    · cases h

private theorem unmarshalLoop_sound (pairs : List (UInt64 × UInt64)) (prev : Option Int) (rs : List IRange)
    (h : unmarshalLoop prev pairs = some rs) :
    Canonical rs ∧ rs.length = pairs.length ∧ (∀ pe, prev = some pe → ∀ h' t', rs = h' :: t' → pe < h'.start) := by
  induction pairs generalizing prev rs with
  | nil => simp [unmarshalLoop] at h; subst h; exact ⟨.nil, rfl, fun _ _ _ _ hEq => by cases hEq⟩
  | cons p rest ih =>
    rcases p with ⟨us, ue⟩; unfold unmarshalLoop at h
    cases hp : unmarshalPairSafe us ue with
    | none => simp [hp] at h
    | some r =>
      have hvr := unmarshalPairSafe_valid hp
      simp only [hp] at h
      cases prev with
      | none =>
        cases hrest : unmarshalLoop (some r.stop) rest with
        | none => simp [hrest] at h
        | some tl =>
          simp [hrest] at h; subst h
          have ⟨htc, hlen, hgt⟩ := ih (some r.stop) tl hrest
          refine ⟨?_, by simp [hlen], fun _ hC => by cases hC⟩
          cases tl with | nil => exact .single hvr | cons r₂ tl' => exact .cons hvr (hgt r.stop rfl r₂ tl' rfl) htc
      | some pe =>
        simp only at h
        split at h
        · cases h
        · cases hrest : unmarshalLoop (some r.stop) rest with
          | none => simp [hrest] at h
          | some tl =>
            simp [hrest] at h; subst h
            have ⟨htc, hlen, hgt⟩ := ih (some r.stop) tl hrest
            refine ⟨?_, by simp [hlen], fun pe' hpe h' t' hEq => ?_⟩
            · cases tl with | nil => exact .single hvr | cons r₂ tl' => exact .cons hvr (hgt r.stop rfl r₂ tl' rfl) htc
            · injection hpe with h1; injection hEq with h2 _; subst h1; subst h2; omega

/-- Universal post-fix soundness: any decoded wire payload is strictly `Canonical` and within `MaxBinaryRanges`. -/
theorem unmarshalBinary_sound (pairs : List (UInt64 × UInt64)) (rs : List IRange)
    (h : unmarshalBinary pairs = some rs) :
    Canonical rs ∧ rs.length ≤ maxBinaryRanges := by
  unfold unmarshalBinary at h
  split at h
  · cases h
  · have ⟨hc, hlen, _⟩ := unmarshalLoop_sound pairs none rs h
    exact ⟨hc, by omega⟩

private theorem uint64_toNat_ofNat_small {n : Nat} (hn : n ≤ maxInt64Nat) :
    (UInt64.ofNat n).toNat = n := by
  have hlt : n < 2 ^ 64 := by unfold maxInt64Nat at hn; omega
  simpa [UInt64.toNat, UInt64.ofNat, BitVec.toNat_ofNat] using Nat.mod_eq_of_lt hlt

private theorem unmarshalLoop_marshal (rs : List IRange) (prev : Option Int)
    (hc : Canonical rs) (hbnd : ∀ r ∈ rs, r.stop ≤ maxInt64Nat)
    (hprev : ∀ pe, prev = some pe → ∀ h t, rs = h :: t → pe < h.start) :
    unmarshalLoop prev (marshalBinary rs) = some rs := by
  induction rs generalizing prev with
  | nil => simp [marshalBinary, unmarshalLoop]
  | cons r rest ih =>
    have hvr := canonical_head_valid hc
    have hrb := hbnd r (by simp)
    have hsb : r.start.toNat ≤ maxInt64Nat := by unfold ValidRange at hvr; omega
    have heb : r.stop.toNat ≤ maxInt64Nat := by unfold ValidRange at hvr; omega
    have hu_s := uint64_toNat_ofNat_small hsb
    have hu_e := uint64_toNat_ofNat_small heb
    have hpair : unmarshalPairSafe (UInt64.ofNat r.start.toNat) (UInt64.ofNat r.stop.toNat) = some r := by
      unfold unmarshalPairSafe; rw [hu_s, hu_e]
      have hg : (decide (r.start.toNat > maxInt64Nat) || decide (r.stop.toNat > maxInt64Nat)) = false := by
        simp; omega
      have hgt : Int.ofNat r.stop.toNat > Int.ofNat r.start.toNat := by
        unfold ValidRange at hvr; simp only [Int.ofNat_eq_natCast]; omega
      have hrEq : ({ start := Int.ofNat r.start.toNat, stop := Int.ofNat r.stop.toNat } : IRange) = r := by
        cases r with | mk s e => unfold ValidRange at hvr; simp only [IRange.mk.injEq, Int.ofNat_eq_natCast] at hvr ⊢; omega
      rw [hg]; simp only [Bool.false_eq_true, ↓reduceIte, hgt, hrEq]
    have hrest_ih : unmarshalLoop (some r.stop) (marshalBinary rest) = some rest := by
      refine ih (some r.stop) (canonical_tail hc) (fun y hy => hbnd y (by simp [hy])) ?_
      intro pe hpe h' t' hEq; injection hpe with h1; subst h1
      exact canonical_head_lt_all hc h' (by simp [hEq])
    simp only [marshalBinary, List.map_cons, unmarshalLoop, hpair]
    cases prev with
    | none => simpa [marshalBinary] using hrest_ih
    | some pe =>
      have hnot : ¬ (pe ≥ r.start) := by have := hprev pe rfl r rest rfl; omega
      simp only [hnot, ↓reduceIte]
      simpa [marshalBinary] using hrest_ih

/-- Universal round-trip injectivity of `MarshalBinary` / `UnmarshalBinary`. -/
theorem marshal_unmarshal_roundtrip (rs : List IRange)
    (hc : Canonical rs) (hbnd : ∀ r ∈ rs, r.stop ≤ maxInt64Nat) (hlen : rs.length ≤ maxBinaryRanges) :
    unmarshalBinary (marshalBinary rs) = some rs := by
  unfold unmarshalBinary
  have hmlen : ¬ ((marshalBinary rs).length > maxBinaryRanges) := by simp [marshalBinary]; omega
  simp only [hmlen, ↓reduceIte]
  exact unmarshalLoop_marshal rs none hc hbnd (fun _ hC => by cases hC)

theorem marshalBinary_injective (a b : List IRange)
    (ha : Canonical a) (hb : Canonical b)
    (hba : ∀ r ∈ a, r.stop ≤ maxInt64Nat) (hbb : ∀ r ∈ b, r.stop ≤ maxInt64Nat)
    (hla : a.length ≤ maxBinaryRanges) (hlb : b.length ≤ maxBinaryRanges)
    (heq : marshalBinary a = marshalBinary b) : a = b := by
  have h1 := marshal_unmarshal_roundtrip a ha hba hla
  have h2 := marshal_unmarshal_roundtrip b hb hbb hlb
  rw [heq] at h1; rw [h1] at h2; injection h2

/-! ## 4. `ProjectBitfield` Ceiling Division & Doubling Loop Termination (`bitfield.go`) -/

def defaultBitfieldPieceLen : Nat := 1048576 -- 1 << 20
def maxBitfieldPieces : Nat := 4096
def ceilDivPos (total step : Nat) : Nat := (total - 1) / step + 1

/-- Independent mathematical ceiling specification for `ceilDivPositive`. -/
theorem ceilDivPos_spec (total step : Nat) (ht : 0 < total) (hs : 0 < step) :
    (ceilDivPos total step - 1) * step < total ∧ total ≤ ceilDivPos total step * step := by
  unfold ceilDivPos
  simp only [Nat.add_sub_cancel]
  have hdiv := Nat.div_add_mod (total - 1) step
  have hmod := Nat.mod_lt (total - 1) hs
  have hmul : ((total - 1) / step + 1) * step = (total - 1) / step * step + step := by
    rw [Nat.add_mul, Nat.one_mul]
  have hcomm : step * ((total - 1) / step) = (total - 1) / step * step := Nat.mul_comm _ _
  omega

/-- Models `for ceilDivPositive(total, pieceLen) > MaxBitfieldPieces { pieceLen <<= 1 }` with formal termination proof. -/
def selectPieceLen (total pieceLen : Nat) (hp : 0 < pieceLen) : Nat :=
  if ceilDivPos total pieceLen > maxBitfieldPieces then
    selectPieceLen total (2 * pieceLen) (by omega)
  else pieceLen
termination_by (total - 1) / pieceLen
decreasing_by
  rename_i hgt; unfold ceilDivPos maxBitfieldPieces at hgt
  have hpos : 0 < (total - 1) / pieceLen := by omega
  rw [Nat.mul_comm, ← Nat.div_div_eq_div_mul]; exact Nat.div_lt_self hpos (by omega)

/-- Universal bounds matching `interval_test.go:409` & `fuzz_test.go:184`. -/
theorem selectPieceLen_bounds (total pieceLen : Nat) (_ht : 0 < total) (hp : 0 < pieceLen) :
    pieceLen ≤ selectPieceLen total pieceLen hp ∧
    1 ≤ ceilDivPos total (selectPieceLen total pieceLen hp) ∧
    ceilDivPos total (selectPieceLen total pieceLen hp) ≤ maxBitfieldPieces := by
  fun_induction selectPieceLen total pieceLen hp with
  | case1 pieceLen hp hgt ih => rcases ih with ⟨hge, hlo, hhi⟩; exact ⟨by omega, hlo, hhi⟩
  | case2 pieceLen hp hle => exact ⟨Nat.le_refl _, Nat.succ_pos _, by omega⟩

#print axioms addRange_preserves_canonical
#print axioms addRange_mem_equiv
#print axioms normalize_sound
#print axioms prefix_unmarshal_overflow_corrupts_int64
#print axioms unmarshalBinary_sound
#print axioms marshal_unmarshal_roundtrip
#print axioms marshalBinary_injective
#print axioms ceilDivPos_spec
#print axioms selectPieceLen_bounds

end IntervalAlgebra
