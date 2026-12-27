/-!
# OptionResolve: 6-Layer Precedence Lattice & Canonical FileSelection Codec

Pure-stdlib Lean 4 formal specification (L0) for `core/domain/option/{resolve.go,selection.go}` and `core/domain/algebraic/firstwins.go`.
Anchored Go regression tests:
- `core/domain/option/layer_test.go` (`TestResolveFiveLayerPrecedence`, `TestResolveSixLayerOrderAndExplicitZero`, `TestResolveEffectiveOptionsWithCategoryPrecedence`)
- `core/domain/option/values_test.go` (`TestParseFileSelection`, `FuzzParseFileSelection`)
-/

namespace OptionResolve

/-! ## 1. `FirstWins` Monoid & Fold Homomorphism (`algebraic/firstwins.go`) -/

def firstWins {α : Type} (a b : Option α) : Option α := match a with | some x => some x | none => b
def foldFirstWins {α : Type} (xs : List (Option α)) : Option α := xs.foldl firstWins none
theorem firstWins_monoid_laws {α : Type} (a b c : Option α) :
    firstWins (firstWins a b) c = firstWins a (firstWins b c) ∧
    firstWins none a = a ∧ firstWins a none = a ∧ firstWins a a = a := by cases a <;> exact ⟨rfl, rfl, rfl, rfl⟩
theorem foldFirstWins_cons {α : Type} (x : Option α) (xs : List (Option α)) :
    foldFirstWins (x :: xs) = firstWins x (foldFirstWins xs) := by
  have shift : ∀ acc (ls : List (Option α)), ls.foldl firstWins acc = firstWins acc (foldFirstWins ls) := by
    intro acc ls; induction ls generalizing acc with
    | nil => cases acc <;> rfl
    | cons y _ ih => unfold foldFirstWins at ih ⊢; simp only [List.foldl_cons]; rw [show firstWins none y = y from rfl, ih (firstWins acc y), ih y, (firstWins_monoid_laws acc y _).1]
  unfold foldFirstWins; simp only [List.foldl_cons]; exact shift x xs
theorem foldFirstWins_append {α : Type} (xs ys : List (Option α)) :
    foldFirstWins (xs ++ ys) = firstWins (foldFirstWins xs) (foldFirstWins ys) := by
  induction xs with | nil => rfl | cons x _ ih => rw [List.cons_append, foldFirstWins_cons, foldFirstWins_cons, ih, (firstWins_monoid_laws x _ _).1]
private theorem foldFirstWins_spec {α : Type} (xs : List (Option α)) (v : α) :
    foldFirstWins xs = some v ↔ ∃ (i : Nat), xs[i]? = some (some v) ∧ ∀ j < i, xs[j]? = some none := by
  induction xs with | nil => simp [foldFirstWins] | cons x _ ih =>
    rw [foldFirstWins_cons]; cases x with
    | some u => simp only [firstWins, Option.some.injEq]; exact ⟨fun h => by subst h; exact ⟨0, rfl, fun _ hj => by omega⟩, fun ⟨i, hi, hlt⟩ => by cases i with | zero => simp at hi; exact hi | succ k => have := hlt 0 (Nat.succ_pos k); simp at this⟩
    | none => simp only [firstWins, ih]; exact ⟨fun ⟨i, hi, hlt⟩ => ⟨i + 1, by simpa using hi, fun j hj => by cases j with | zero => rfl | succ j' => exact hlt j' (by omega)⟩, fun ⟨i, hi, hlt⟩ => by cases i with | zero => simp at hi | succ k => exact ⟨k, by simpa using hi, fun j hj => hlt (j + 1) (by omega)⟩⟩

/-! ## 2. 6-Layer Precedence Lattice (`core/domain/option/resolve.go`) -/

inductive LayerId where | task | category | domain | envCli | globalDyn | yaml | builtin deriving DecidableEq, Repr
/-- Independent strict precedence order: `task > category > domain > envCli > globalDyn > yaml > builtin`. -/
def LayerId.rank : LayerId → Nat
  | .task => 0 | .category => 1 | .domain => 2 | .envCli => 3 | .globalDyn => 4 | .yaml => 5 | .builtin => 6
/-- Parameter-order stack matching Go `ResolveEffectiveOptionsWithCategory(task, category, domain, globalDyn, envCli, yaml)`. -/
structure LayerStack (α : Type) where
  task : Option α
  category : Option α
  domain : Option α
  globalDyn : Option α
  envCli : Option α
  yaml : Option α
  deriving DecidableEq, Repr
def LayerStack.get {α : Type} (s : LayerStack α) (d : Option α) : LayerId → Option α
  | .task => s.task | .category => s.category | .domain => s.domain | .envCli => s.envCli | .globalDyn => s.globalDyn | .yaml => s.yaml | .builtin => d
def LayerStack.toList {α : Type} (s : LayerStack α) (d : Option α) : List (Option α) :=
  [s.task, s.category, s.domain, s.envCli, s.globalDyn, s.yaml, d]
def WinsAt {α : Type} (s : LayerStack α) (d : Option α) (lid : LayerId) (v : α) : Prop :=
  s.get d lid = some v ∧ ∀ lid', lid'.rank < lid.rank → s.get d lid' = none
/-- Post-fix Go resolution (`resolve.go`): `envCli` precedes `globalDyn` (opposite of parameter order). -/
def resolveLayers {α : Type} (s : LayerStack α) (d : Option α) : Option α := foldFirstWins (s.toList d)
def resolveSwappedBuggy {α : Type} (s : LayerStack α) (d : Option α) : Option α :=
  foldFirstWins [s.task, s.category, s.domain, s.globalDyn, s.envCli, s.yaml, d]
def resolveGlobal {α : Type} (globalDyn envCli yaml : Option α) (d : Option α) : Option α :=
  foldFirstWins [envCli, globalDyn, yaml, d]
def mergePassthrough (layers : List (String → Option String)) (k : String) : Option String :=
  layers.reverse.foldl (fun acc m => match m k with | some v => some v | none => acc) none

theorem winsAt_unique {α : Type} {s : LayerStack α} {d : Option α} {l₁ l₂ : LayerId} {v₁ v₂ : α}
    (h₁ : WinsAt s d l₁ v₁) (h₂ : WinsAt s d l₂ v₂) : l₁ = l₂ ∧ v₁ = v₂ := by
  have hrank : l₁.rank = l₂.rank := by
    cases Nat.lt_trichotomy l₁.rank l₂.rank with
    | inl hlt => have := h₂.2 l₁ hlt; rw [h₁.1] at this; cases this
    | inr hge => cases hge with | inl h => exact h | inr hgt => have := h₁.2 l₂ hgt; rw [h₂.1] at this; cases this
  have hl : l₁ = l₂ := by cases l₁ <;> cases l₂ <;> simp [LayerId.rank] at hrank <;> rfl
  subst hl; have hv := h₁.1.symm.trans h₂.1; injection hv with hveq; exact ⟨rfl, hveq⟩

private theorem toList_getElem? {α : Type} (s : LayerStack α) (d : Option α) (lid : LayerId) :
    (s.toList d)[lid.rank]? = some (s.get d lid) := by cases lid <;> rfl
private theorem foldFirstWins_isSome_of_mem {α : Type} (xs : List (Option α)) {i : Nat} {x : α}
    (hi : xs[i]? = some (some x)) : ∃ v, foldFirstWins xs = some v := by
  induction xs generalizing i with
  | nil => simp at hi
  | cons hd _ ih => rw [foldFirstWins_cons]; cases hd with | some u => exact ⟨u, rfl⟩ | none => cases i with | zero => simp at hi | succ k => exact ih (by simpa using hi)

/-- Exact soundness & completeness: Go `resolveLayers` matches independent `WinsAt` reference semantics. -/
theorem resolveLayers_spec {α : Type} (s : LayerStack α) (d : Option α) (v : α) :
    resolveLayers s d = some v ↔ ∃ lid, WinsAt s d lid v := by
  have ofRank : ∀ {i : Nat}, i < 7 → ∃ lid : LayerId, lid.rank = i := fun {i} hi => by
    match i with
    | 0 => exact ⟨.task, rfl⟩ | 1 => exact ⟨.category, rfl⟩ | 2 => exact ⟨.domain, rfl⟩ | 3 => exact ⟨.envCli, rfl⟩
    | 4 => exact ⟨.globalDyn, rfl⟩ | 5 => exact ⟨.yaml, rfl⟩ | 6 => exact ⟨.builtin, rfl⟩ | _ + 7 => omega
  unfold resolveLayers; rw [foldFirstWins_spec]; constructor
  · rintro ⟨i, hi, hlt⟩
    have hib : i < 7 := by by_cases h : i < 7; exact h; rw [List.getElem?_eq_none (by simp [LayerStack.toList]; omega)] at hi; cases hi
    rcases ofRank hib with ⟨lid, rfl⟩; rw [toList_getElem?] at hi; injection hi with hval
    exact ⟨lid, hval, fun l' hl' => by have h0 := hlt l'.rank hl'; rw [toList_getElem?] at h0; injection h0⟩
  · rintro ⟨lid, hv, hlt⟩; refine ⟨lid.rank, by rw [toList_getElem?, hv], fun j hj => ?_⟩
    have h7 : lid.rank < 7 := by cases lid <;> decide
    rcases ofRank (i := j) (by omega) with ⟨l', rfl⟩; rw [toList_getElem?, hlt l' hj]

/-- Totality of `mustFoldDefault`: whenever `BuiltinDefaults` provides `some defVal`, resolution never fails. -/
theorem resolveConcrete_total {α : Type} (s : LayerStack α) (defVal : α) : ∃ v, resolveLayers s (some defVal) = some v :=
  foldFirstWins_isSome_of_mem (s.toList (some defVal)) (i := 6) rfl

/-- Precedence monotonicity: defining more layers preserves definedness and lowers or preserves winning rank. -/
theorem resolveLayers_monotone {α : Type} (s₁ s₂ : LayerStack α) (d₁ d₂ : Option α) (l₁ : LayerId) (v₁ : α)
    (hw₁ : WinsAt s₁ d₁ l₁ v₁) (hmono : ∀ lid, (s₁.get d₁ lid).isSome = true → (s₂.get d₂ lid).isSome = true) :
    ∃ l₂ v₂, resolveLayers s₂ d₂ = some v₂ ∧ WinsAt s₂ d₂ l₂ v₂ ∧ l₂.rank ≤ l₁.rank := by
  have hdef : (s₂.get d₂ l₁).isSome = true := hmono l₁ (by simp [hw₁.1])
  cases hx : s₂.get d₂ l₁ with
  | none => simp [hx] at hdef
  | some x =>
    rcases foldFirstWins_isSome_of_mem (s₂.toList d₂) (by rw [toList_getElem?, hx]) with ⟨v₂, hres⟩
    rcases (resolveLayers_spec s₂ d₂ v₂).mp hres with ⟨l₂, hw₂⟩
    refine ⟨l₂, v₂, hres, hw₂, ?_⟩
    by_cases hle : l₂.rank ≤ l₁.rank; exact hle; have hnone := hw₂.2 l₁ (by omega); rw [hx] at hnone; cases hnone

theorem resolveGlobal_eq_empty_task_layers {α : Type} (gd ec y d : Option α) :
    resolveGlobal gd ec y d = resolveLayers ⟨none, none, none, gd, ec, y⟩ d := by
  unfold resolveGlobal resolveLayers LayerStack.toList; cases ec <;> cases gd <;> cases y <;> rfl

/-- Pointwise equivalence between reverse map-copy (`resolve.go:mergePassthrough`) and forward `foldFirstWins`. -/
theorem mergePassthrough_eq_foldFirstWins (layers : List (String → Option String)) (k : String) :
    mergePassthrough layers k = foldFirstWins (layers.map (· k)) := by
  unfold mergePassthrough
  have aux : ∀ (ls : List (String → Option String)) (acc : Option String),
      ls.reverse.foldl (fun a m => match m k with | some v => some v | none => a) acc = firstWins (foldFirstWins (ls.map (· k))) acc := by
    intro ls; induction ls with
    | nil => intro acc; simp [foldFirstWins, firstWins]
    | cons m _ ih => intro acc; simp only [List.reverse_cons, List.foldl_append, List.foldl_cons, List.foldl_nil, List.map_cons, foldFirstWins_cons]; rw [ih acc]; cases m k <;> simp [firstWins]
  rw [aux layers none]; exact (firstWins_monoid_laws _ none none).2.2.1

/-- Pre-fix falsification witness anchored to `layer_test.go::TestResolveSixLayerOrderAndExplicitZero`:
    swapping `globalDyn` ahead of `envCli` causes `globalDyn=2M` to override `envCli=Some(0)` (explicit unlimited). -/
theorem prefix_swapped_globalDyn_envCli_breaks_precedence :
    let s : LayerStack Nat := ⟨none, none, none, some 2097152, some 0, some 1048576⟩
    WinsAt s (some 0) .envCli 0 ∧ resolveLayers s (some 0) = some 0 ∧
    resolveSwappedBuggy s (some 0) = some 2097152 ∧ ¬ WinsAt s (some 0) .globalDyn 2097152 := by
  refine ⟨⟨rfl, fun l hl => by cases l <;> simp [LayerId.rank] at hl <;> rfl⟩, by decide, by decide, ?_⟩
  intro h; have := h.2 .envCli (by decide); cases this

/-! ## 3. `FileSelection` Canonical Normalization (`core/domain/option/selection.go`) -/

def maxFileIndex : Nat := 1048576 -- 1 << 20
def maxSelectionSpecLen : Nat := 65536 -- 1 << 16
structure SelRange where
  lo : Nat
  hi : Nat
  deriving DecidableEq, Repr
def ValidSelRange (r : SelRange) : Prop := 1 ≤ r.lo ∧ r.lo ≤ r.hi ∧ r.hi ≤ maxFileIndex
def InSelRange (x : Nat) (r : SelRange) : Prop := r.lo ≤ x ∧ x ≤ r.hi
def InSelSet (x : Nat) (rs : List SelRange) : Prop := ∃ r ∈ rs, InSelRange x r
inductive CanonicalSel : List SelRange → Prop where
  | nil : CanonicalSel []
  | single {r} : ValidSelRange r → CanonicalSel [r]
  | cons {r₁ r₂ rest} : ValidSelRange r₁ → r₁.hi + 1 < r₂.lo → CanonicalSel (r₂ :: rest) → CanonicalSel (r₁ :: r₂ :: rest)
def addSelRange (n : SelRange) : List SelRange → List SelRange
  | [] => [n]
  | h :: t => if h.hi + 1 < n.lo then h :: addSelRange n t else if n.hi + 1 < h.lo then n :: h :: t else addSelRange ⟨min h.lo n.lo, max h.hi n.hi⟩ t
def normalizeRanges (rs : List SelRange) : List SelRange := rs.foldl (fun acc r => addSelRange r acc) []
def selectionCount (rs : List SelRange) : Nat := rs.foldl (fun acc r => acc + (r.hi - r.lo + 1)) 0

private theorem canonicalSel_tail {r : SelRange} {rs : List SelRange} (h : CanonicalSel (r :: rs)) : CanonicalSel rs := by
  cases h with | single _ => exact .nil | cons _ _ ht => exact ht
private theorem canonicalSel_head {r : SelRange} {rs : List SelRange} (h : CanonicalSel (r :: rs)) : ValidSelRange r := by
  cases h with | single hv => exact hv | cons hv _ _ => exact hv
private theorem canonicalSel_head_lt_all {r : SelRange} {rs : List SelRange} (hc : CanonicalSel (r :: rs)) : ∀ r' ∈ rs, r.hi + 1 < r'.lo := by
  induction rs generalizing r with | nil => intro _ hm; cases hm | cons _ _ ih => cases hc with | cons _ hlt ht =>
    intro r' hm; rcases List.mem_cons.mp hm with rfl | hmem; exact hlt; have hv₂ := canonicalSel_head ht; have h2 := ih ht r' hmem; unfold ValidSelRange at hv₂; omega

private theorem addSelRange_min_lo {rs : List SelRange} {n : SelRange} {lb : Nat} (hc : CanonicalSel rs)
    (hlb_n : lb < n.lo) (hlb_all : ∀ r ∈ rs, lb < r.lo) : ∀ h t, addSelRange n rs = h :: t → lb < h.lo := by
  induction rs generalizing n with
  | nil => intro _ _ heq; simp only [addSelRange, List.cons.injEq] at heq; rcases heq with ⟨rfl, _⟩; exact hlb_n
  | cons r _ ih =>
    intro h t heq; unfold addSelRange at heq; split at heq
    · injection heq with h1 _; subst h1; exact hlb_all r (by simp)
    · split at heq
      · injection heq with h1 _; subst h1; exact hlb_n
      · have hr := hlb_all r (by simp); exact ih (canonicalSel_tail hc) (by simp only; omega) (fun x hx => hlb_all x (by simp [hx])) h t heq
private theorem addSelRange_sound (rs : List SelRange) (n : SelRange) (hc : CanonicalSel rs) (hn : ValidSelRange n) :
    CanonicalSel (addSelRange n rs) ∧ addSelRange n rs ≠ [] ∧ ∀ x, InSelSet x (addSelRange n rs) ↔ InSelSet x rs ∨ InSelRange x n := by
  induction rs generalizing n with
  | nil => exact ⟨.single hn, by simp [addSelRange], fun _ => by simp [addSelRange, InSelSet]⟩
  | cons r tl ih =>
    have hvr := canonicalSel_head hc; have htc := canonicalSel_tail hc; unfold addSelRange; split
    · rename_i hlt; have ⟨hrc, _, hrm⟩ := ih n htc hn; refine ⟨?_, by simp, fun x => ?_⟩
      · cases hEq : addSelRange n tl with | nil => exact .single hvr | cons h' t' => rw [hEq] at hrc; exact .cons hvr (addSelRange_min_lo htc hlt (canonicalSel_head_lt_all hc) h' t' hEq) hrc
      · simp only [InSelSet, List.mem_cons] at hrm ⊢; constructor
        · rintro ⟨a, rfl | hm, hx⟩; exact Or.inl ⟨a, Or.inl rfl, hx⟩; rcases (hrm x).mp ⟨a, hm, hx⟩ with ⟨b, hmb, hxb⟩ | hxn; exact Or.inl ⟨b, Or.inr hmb, hxb⟩; exact Or.inr hxn
        · rintro (⟨a, rfl | hm, hx⟩ | hxn); exact ⟨a, Or.inl rfl, hx⟩; rcases (hrm x).mpr (Or.inl ⟨a, hm, hx⟩) with ⟨b, hmb, hxb⟩; exact ⟨b, Or.inr hmb, hxb⟩; rcases (hrm x).mpr (Or.inr hxn) with ⟨b, hmb, hxb⟩; exact ⟨b, Or.inr hmb, hxb⟩
    · split
      · rename_i _ hlt2; refine ⟨.cons hn hlt2 hc, by simp, fun x => ?_⟩; simp only [InSelSet, List.mem_cons]; constructor
        · rintro ⟨a, rfl | rfl | hm, hx⟩; exact Or.inr hx; exact Or.inl ⟨a, Or.inl rfl, hx⟩; exact Or.inl ⟨a, Or.inr hm, hx⟩
        · rintro (⟨a, rfl | hm, hx⟩ | hxn); exact ⟨a, Or.inr (Or.inl rfl), hx⟩; exact ⟨a, Or.inr (Or.inr hm), hx⟩; exact ⟨n, Or.inl rfl, hxn⟩
      · rename_i hge1 hge2; let m : SelRange := ⟨min r.lo n.lo, max r.hi n.hi⟩
        have hmv : ValidSelRange m := by unfold ValidSelRange at hvr hn ⊢; simp only [m]; omega
        have ⟨hrc, hne, hrm⟩ := ih m htc hmv; refine ⟨hrc, hne, fun x => ?_⟩
        have hpt : InSelRange x m ↔ InSelRange x r ∨ InSelRange x n := by unfold InSelRange; unfold ValidSelRange at hvr hn; simp only [m]; omega
        simp only [InSelSet, List.mem_cons] at hrm ⊢; constructor
        · intro h; rcases (hrm x).mp h with ⟨a, ha, hx⟩ | hxm; exact Or.inl ⟨a, Or.inr ha, hx⟩; rcases hpt.mp hxm with hxr | hxn; exact Or.inl ⟨r, Or.inl rfl, hxr⟩; exact Or.inr hxn
        · rintro (⟨a, rfl | ha, hx⟩ | hxn); exact (hrm x).mpr (Or.inr (hpt.mpr (Or.inl hx))); exact (hrm x).mpr (Or.inl ⟨a, ha, hx⟩); exact (hrm x).mpr (Or.inr (hpt.mpr (Or.inr hxn)))
/-- Universal soundness & point-set equivalence of `normalizeRanges`. -/
theorem normalizeRanges_sound (rs : List SelRange) (hvalid : ∀ r ∈ rs, ValidSelRange r) :
    CanonicalSel (normalizeRanges rs) ∧ (rs ≠ [] → normalizeRanges rs ≠ []) ∧ (∀ x, InSelSet x (normalizeRanges rs) ↔ InSelSet x rs) := by
  have aux : ∀ raw acc, CanonicalSel acc → (∀ r ∈ raw, ValidSelRange r) →
      CanonicalSel (raw.foldl (fun s r => addSelRange r s) acc) ∧ (acc ≠ [] ∨ raw ≠ [] → raw.foldl (fun s r => addSelRange r s) acc ≠ []) ∧
      (∀ x, InSelSet x (raw.foldl (fun s r => addSelRange r s) acc) ↔ InSelSet x acc ∨ InSelSet x raw) := by
    intro raw; induction raw with
    | nil => intro acc hacc _; exact ⟨hacc, fun h => by rcases h with h | h; exact h; exact False.elim (h rfl), fun _ => by simp [InSelSet]⟩
    | cons r _ ih =>
      intro acc hacc hraw; have ⟨hc1, hne1, hm1⟩ := addSelRange_sound acc r hacc (hraw r (by simp))
      have ⟨hcf, hnef, hmf⟩ := ih (addSelRange r acc) hc1 (fun y hy => hraw y (by simp [hy]))
      refine ⟨hcf, fun _ => hnef (Or.inl hne1), fun x => ?_⟩
      simp only [List.foldl_cons]; rw [hmf x, hm1 x]; simp only [InSelSet, List.mem_cons]; constructor
      · rintro ((⟨a, ha, hx⟩ | hxr) | ⟨a, ha, hx⟩); exact Or.inl ⟨a, ha, hx⟩; exact Or.inr ⟨r, Or.inl rfl, hxr⟩; exact Or.inr ⟨a, Or.inr ha, hx⟩
      · rintro (⟨a, ha, hx⟩ | ⟨a, rfl | ha, hx⟩); exact Or.inl (Or.inl ⟨a, ha, hx⟩); exact Or.inl (Or.inr hx); exact Or.inr ⟨a, ha, hx⟩
  have ⟨hc, hne, hm⟩ := aux rs [] .nil hvalid; exact ⟨hc, fun h => hne (Or.inr h), fun x => by rw [normalizeRanges, hm x]; simp [InSelSet]⟩
theorem normalizeRanges_canonical_fixed (cs : List SelRange) (hc : CanonicalSel cs) : normalizeRanges cs = cs := by
  have addApp : ∀ xs r, (∀ y ∈ xs, y.hi + 1 < r.lo) → addSelRange r xs = xs ++ [r] := by
    intro xs; induction xs with | nil => intros; rfl | cons y _ ih => intro r h; unfold addSelRange; simp [h y (by simp), ih r (fun z hz => h z (by simp [hz]))]
  have aux : ∀ acc rest, (∀ a ∈ acc, ∀ b ∈ rest, a.hi + 1 < b.lo) → CanonicalSel rest → rest.foldl (fun s r => addSelRange r s) acc = acc ++ rest := by
    intro acc rest; induction rest generalizing acc with | nil => intros; simp | cons r _ ih =>
      intro hlt hcr; simp only [List.foldl_cons]; rw [addApp acc r (fun a ha => hlt a ha r (by simp))]
      rw [ih (acc ++ [r]) (fun a ha b hb => by rcases List.mem_append.mp ha with h1 | h2; exact hlt a h1 b (by simp [hb]); simp at h2; subst h2; exact canonicalSel_head_lt_all hcr b hb) (canonicalSel_tail hcr)]; simp [List.append_assoc]
  simpa [normalizeRanges] using aux [] cs (fun _ hm => by cases hm) hc
theorem normalizeRanges_idempotent (rs : List SelRange) (hvalid : ∀ r ∈ rs, ValidSelRange r) :
    normalizeRanges (normalizeRanges rs) = normalizeRanges rs := normalizeRanges_canonical_fixed _ (normalizeRanges_sound rs hvalid).1

/-! ## 4. Text Codec: `ParseFileSelection` / `MarshalText` / `UnmarshalText` (`selection.go`) -/

def parseDigits (acc : Nat) : List Char → Option Nat
  | [] => some acc | c :: cs => if '0' ≤ c && c ≤ '9' then parseDigits (acc * 10 + (c.toNat - '0'.toNat)) cs else none
def parseFileIndex (raw : List Char) : Option Nat :=
  if raw.isEmpty || raw.length > 8 then none else match parseDigits 0 raw with | some n => if 1 ≤ n && n ≤ maxFileIndex then some n else none | none => none
def cutChar (sep : Char) : List Char → List Char × Option (List Char)
  | [] => ([], none) | c :: cs => if c == sep then ([], some cs) else let (l, r) := cutChar sep cs; (c :: l, r)
def splitChar (sep : Char) : List Char → List (List Char)
  | [] => [[]] | c :: rest => if c == sep then [] :: splitChar sep rest else match splitChar sep rest with | [] => [[c]] | h :: t => (c :: h) :: t
def parseIndexRange (part : List Char) : Option SelRange :=
  match cutChar '-' part with
  | (loRaw, none) => (parseFileIndex loRaw).map (fun n => ⟨n, n⟩)
  | (loRaw, some hiRaw) => match parseFileIndex loRaw, parseFileIndex hiRaw with | some lo, some hi => if lo ≤ hi then some ⟨lo, hi⟩ else none | _, _ => none
def parseIndexRangeUnguarded (part : List Char) : Option SelRange :=
  match cutChar '-' part with
  | (loRaw, none) => (parseDigits 0 loRaw).map (fun n => ⟨n, n⟩)
  | (loRaw, some hiRaw) => match parseDigits 0 loRaw, parseDigits 0 hiRaw with | some lo, some hi => some ⟨lo, hi⟩ | _, _ => none
def parseAllRanges : List (List Char) → Option (List SelRange)
  | [] => some [] | p :: ps => match parseIndexRange p, parseAllRanges ps with | some r, some rs => some (r :: rs) | _, _ => none
def parseFileSelection (raw : List Char) : Option (List SelRange) :=
  if raw.isEmpty || raw.length > maxSelectionSpecLen then none else (parseAllRanges (splitChar ',' raw)).map normalizeRanges
def parseUnnormalized (raw : List Char) : Option (List SelRange) :=
  if raw.isEmpty || raw.length > maxSelectionSpecLen then none else parseAllRanges (splitChar ',' raw)
def digitChar (d : Nat) : Char := Char.ofNat ('0'.toNat + d)
def natToCharsPos (n : Nat) : List Char := if n < 10 then [digitChar n] else natToCharsPos (n / 10) ++ [digitChar (n % 10)]
termination_by n
decreasing_by omega
def formatRange (r : SelRange) : List Char := if r.lo == r.hi then natToCharsPos r.lo else natToCharsPos r.lo ++ ['-'] ++ natToCharsPos r.hi
def formatSelection : List SelRange → List Char | [] => [] | [r] => formatRange r | r :: rs => formatRange r ++ [','] ++ formatSelection rs
def marshalText (rs : List SelRange) : Option (List Char) := if rs.isEmpty then none else some (formatSelection rs)
def unmarshalText (raw : List Char) : List SelRange × Bool := match parseFileSelection raw with | some rs => (rs, true) | none => ([], false)

theorem parseFileSelection_sound (raw : List Char) (rs : List SelRange) (h : parseFileSelection raw = some rs) : rs ≠ [] ∧ CanonicalSel rs := by
  have pIdxV : ∀ {cs n}, parseFileIndex cs = some n → 1 ≤ n ∧ n ≤ maxFileIndex := fun {cs n} hi => by
    unfold parseFileIndex at hi; split at hi; · cases hi
    · cases hd : parseDigits 0 cs with | none => simp [hd] at hi | some m => simp [hd] at hi; rcases hi with ⟨⟨h1, h2⟩, rfl⟩; exact ⟨h1, h2⟩
  have pRngV : ∀ {p r}, parseIndexRange p = some r → ValidSelRange r := fun {p r} hr => by
    unfold parseIndexRange at hr; cases hc : cutChar '-' p with | mk loRaw rest =>
      rw [hc] at hr; cases rest with
      | none => simp only [Option.map_eq_some_iff] at hr; rcases hr with ⟨n, hn, rfl⟩; have ⟨h1, h2⟩ := pIdxV hn; exact ⟨h1, Nat.le_refl _, h2⟩
      | some hiRaw => cases hlo : parseFileIndex loRaw with | none => simp [hlo] at hr | some lo =>
          cases hhi : parseFileIndex hiRaw with | none => simp [hlo, hhi] at hr | some hi =>
            simp [hlo, hhi] at hr; rcases hr with ⟨hle, rfl⟩; exact ⟨(pIdxV hlo).1, hle, (pIdxV hhi).2⟩
  have allValid : ∀ ps xs, parseAllRanges ps = some xs → (∀ r ∈ xs, ValidSelRange r) ∧ xs.length = ps.length := by
    intro ps; induction ps with
    | nil => intro xs hx; simp [parseAllRanges] at hx; subst hx; exact ⟨fun _ hm => (by cases hm), rfl⟩
    | cons p tl ih =>
      intro xs hx; unfold parseAllRanges at hx; cases hp : parseIndexRange p with | none => simp [hp] at hx | some r =>
        cases htl : parseAllRanges tl with | none => simp [hp, htl] at hx | some rs' =>
          simp [hp, htl] at hx; subst hx; have ⟨hv, hl⟩ := ih rs' htl
          refine ⟨fun x hmem => ?_, by simp [hl]⟩; rcases List.mem_cons.mp hmem with rfl | hm; exact pRngV hp; exact hv x hm
  have hsp : splitChar ',' raw ≠ [] := by
    cases raw with
    | nil => simp [splitChar]
    | cons _ tl =>
      unfold splitChar; split
      · simp
      · cases splitChar ',' tl <;> simp
  unfold parseFileSelection at h; split at h; · cases h
  · simp only [Option.map_eq_some_iff] at h; rcases h with ⟨rawRs, hparse, rfl⟩
    have ⟨hv, hlen⟩ := allValid _ _ hparse; have ⟨hc, hne', _⟩ := normalizeRanges_sound rawRs hv
    exact ⟨hne' (fun he => by rw [he] at hlen; exact hsp (List.eq_nil_of_length_eq_zero hlen.symm)), hc⟩
private theorem natToCharsPos_props (n : Nat) :
    parseDigits 0 (natToCharsPos n) = some n ∧ natToCharsPos n ≠ [] ∧
    (∀ k, n < 10 ^ k → 1 ≤ k → (natToCharsPos n).length ≤ k) ∧ (∀ c ∈ natToCharsPos n, c ≠ '-' ∧ c ≠ ',') := by
  have dOk : ∀ d, d < 10 → ('0' ≤ digitChar d && digitChar d ≤ '9') = true ∧ (digitChar d).toNat - '0'.toNat = d ∧ digitChar d ≠ '-' ∧ digitChar d ≠ ',' := by
    intro d hd; have h : d = 0 ∨ d = 1 ∨ d = 2 ∨ d = 3 ∨ d = 4 ∨ d = 5 ∨ d = 6 ∨ d = 7 ∨ d = 8 ∨ d = 9 := by omega
    rcases h with rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl <;> decide
  have pdApp : ∀ (acc : Nat) (a b : List Char), parseDigits acc (a ++ b) = (parseDigits acc a).bind (fun v => parseDigits v b) := by
    intro acc a b; induction a generalizing acc with | nil => rfl | cons c _ ih => simp only [List.cons_append, parseDigits]; split; exact ih _; rfl
  induction n using Nat.strongRecOn with | ind n ih =>
    unfold natToCharsPos; by_cases hlt : n < 10
    · simp only [hlt, ↓reduceIte]; have hd := dOk n hlt
      exact ⟨by unfold parseDigits; simp only [hd.1, ↓reduceIte, hd.2.1, parseDigits, Nat.zero_mul, Nat.zero_add], by simp, fun _ _ hk => by simp; omega, fun c hc => by simp at hc; subst hc; exact hd.2.2⟩
    · simp only [hlt, ↓reduceIte]; have ⟨hp, _, hlen, hch⟩ := ih (n / 10) (by omega); have hd := dOk (n % 10) (Nat.mod_lt _ (by omega))
      refine ⟨by rw [pdApp, hp]; unfold parseDigits; simp only [Option.bind_some, hd.1, ↓reduceIte, hd.2.1, parseDigits]; congr 1; omega, by simp, ?_, ?_⟩
      · intro k hk _; cases k with | zero => simp at hk; omega | succ k' => cases k' with | zero => simp at hk; omega | succ k'' =>
          have h := hlen (k'' + 1) (by rw [Nat.pow_succ] at hk; exact Nat.div_lt_of_lt_mul (by omega)) (by omega); simp; omega
      · intro c hc; rcases List.mem_append.mp hc with h1 | h2; exact hch c h1; simp at h2; subst h2; exact hd.2.2
private theorem parseIndexRange_format {r : SelRange} (hv : ValidSelRange r) :
    parseIndexRange (formatRange r) = some r ∧ ∀ c ∈ formatRange r, c ≠ ',' := by
  have pIdx : ∀ {n : Nat}, 1 ≤ n → n ≤ maxFileIndex → parseFileIndex (natToCharsPos n) = some n := fun {n} h1 h2 => by
    have ⟨hp, hne, hlen, _⟩ := natToCharsPos_props n; have hle8 : (natToCharsPos n).length ≤ 8 := hlen 8 (by unfold maxFileIndex at h2; omega) (by omega)
    have hguard : ((natToCharsPos n).isEmpty || (natToCharsPos n).length > 8) = false := by
      cases hEq : natToCharsPos n with | nil => exact False.elim (hne hEq) | cons _ _ => rw [hEq] at hle8; simp only [List.isEmpty_cons, Bool.false_or, decide_eq_false_iff_not]; omega
    unfold parseFileIndex; rw [hguard]; simp only [Bool.false_eq_true, ↓reduceIte, hp]
    have hok : (decide (1 ≤ n) && decide (n ≤ maxFileIndex)) = true := by simp; omega
    rw [hok]; rfl
  have cutNone : ∀ {sep : Char} {cs : List Char}, (∀ c ∈ cs, c ≠ sep) → cutChar sep cs = (cs, none) := fun {sep cs} h => by
    induction cs with | nil => rfl | cons c _ ih => unfold cutChar; simp [beq_false_of_ne (h c (by simp)), ih (fun x hx => h x (by simp [hx]))]
  have cutSep : ∀ {sep : Char} {a b : List Char}, (∀ c ∈ a, c ≠ sep) → cutChar sep (a ++ sep :: b) = (a, some b) := fun {sep a b} h => by
    induction a with | nil => simp [cutChar] | cons c _ ih => simp only [List.cons_append, cutChar]; simp [beq_false_of_ne (h c (by simp)), ih (fun x hx => h x (by simp [hx]))]
  have hlo_p := pIdx hv.1 (Nat.le_trans hv.2.1 hv.2.2); have hhi_p := pIdx (Nat.le_trans hv.1 hv.2.1) hv.2.2
  have hlo_c := (natToCharsPos_props r.lo).2.2.2; have hhi_c := (natToCharsPos_props r.hi).2.2.2
  unfold formatRange; split
  · rename_i heq; have hle : r.lo = r.hi := by simpa using heq
    refine ⟨?_, fun c hc => (hlo_c c hc).2⟩
    unfold parseIndexRange; rw [cutNone (fun c hc => (hlo_c c hc).1)]; simp only [hlo_p, Option.map_some, Option.some.injEq]; cases r; simp only [SelRange.mk.injEq] at hle ⊢; exact ⟨trivial, hle⟩
  · refine ⟨?_, fun c hc => by simp only [List.mem_append, List.mem_singleton] at hc; rcases hc with (h1 | rfl) | h2; exact (hlo_c c h1).2; decide; exact (hhi_c c h2).2⟩
    unfold parseIndexRange; have hcut : cutChar '-' (natToCharsPos r.lo ++ ['-'] ++ natToCharsPos r.hi) = (natToCharsPos r.lo, some (natToCharsPos r.hi)) := by
      simpa [List.append_assoc] using cutSep (sep := '-') (a := natToCharsPos r.lo) (b := natToCharsPos r.hi) (fun c hc => (hlo_c c hc).1)
    rw [hcut]; simp [hlo_p, hhi_p, hv.2.1]
/-- Universal round-trip & injectivity of `MarshalText` / `UnmarshalText` / `ParseFileSelection` on valid canonical `FileSelection`s. -/
theorem marshal_unmarshal_roundtrip (rs : List SelRange) (hne : rs ≠ []) (hc : CanonicalSel rs)
    (hlen : (formatSelection rs).length ≤ maxSelectionSpecLen) :
    ∃ txt, marshalText rs = some txt ∧ parseFileSelection txt = some rs ∧ unmarshalText txt = (rs, true) := by
  have allV : ∀ xs, CanonicalSel xs → ∀ r ∈ xs, ValidSelRange r := by
    intro xs hcx; induction hcx with | nil => intro _ hm; cases hm | single hv => intro _ hm; rw [List.mem_singleton.mp hm]; exact hv | cons hv _ _ ih => intro r hr; rcases List.mem_cons.mp hr with rfl | hm; exact hv; exact ih r hm
  have spNo : ∀ {sep : Char} {a : List Char}, (∀ c ∈ a, c ≠ sep) → splitChar sep a = [a] := fun {sep a} h => by
    induction a with | nil => rfl | cons c _ ih => unfold splitChar; simp [beq_false_of_ne (h c (by simp)), ih (fun x hx => h x (by simp [hx]))]
  have spApp : ∀ {sep : Char} {a b : List Char}, (∀ c ∈ a, c ≠ sep) → splitChar sep (a ++ sep :: b) = a :: splitChar sep b := fun {sep a b} h => by
    induction a with | nil => simp [splitChar] | cons c _ ih => simp only [List.cons_append, splitChar]; simp [beq_false_of_ne (h c (by simp)), ih (fun x hx => h x (by simp [hx]))]
  have spFmt : ∀ xs : List SelRange, xs ≠ [] → (∀ r ∈ xs, ValidSelRange r) → splitChar ',' (formatSelection xs) = xs.map formatRange := by
    intro xs; induction xs with | nil => intro h; exact False.elim (h rfl) | cons r tl ih =>
      intro _ hv; have hnc := (parseIndexRange_format (hv r (by simp))).2; cases tl with
      | nil => simp only [formatSelection, List.map_cons, List.map_nil]; exact spNo hnc
      | cons _ _ => simp only [formatSelection, List.append_assoc, List.singleton_append]; rw [spApp hnc, ih (by simp) (fun y hy => hv y (by simp [hy]))]; rfl
  have paFmt : ∀ xs : List SelRange, (∀ r ∈ xs, ValidSelRange r) → parseAllRanges (xs.map formatRange) = some xs := by
    intro xs; induction xs with | nil => intro _; rfl | cons r _ ih => intro hv; simp only [List.map_cons, parseAllRanges, (parseIndexRange_format (hv r (by simp))).1, ih (fun y hy => hv y (by simp [hy]))]
  have hne_b : rs.isEmpty = false := by cases rs with | nil => exact False.elim (hne rfl) | cons _ _ => rfl
  have htxt_ne : formatSelection rs ≠ [] := by
    cases rs with | nil => exact False.elim (hne rfl) | cons r tl =>
      have hfr : formatRange r ≠ [] := by unfold formatRange; split; exact (natToCharsPos_props r.lo).2.1; simp
      cases tl with | nil => exact hfr | cons _ _ => unfold formatSelection; simp
  have hguard : ((formatSelection rs).isEmpty || (formatSelection rs).length > maxSelectionSpecLen) = false := by
    cases hEq : formatSelection rs with | nil => exact False.elim (htxt_ne hEq) | cons _ _ => rw [hEq] at hlen; simp only [List.isEmpty_cons, Bool.false_or, decide_eq_false_iff_not]; omega
  have hparse : parseFileSelection (formatSelection rs) = some rs := by
    unfold parseFileSelection; rw [hguard]; simp only [Bool.false_eq_true, ↓reduceIte]
    have hv := allV rs hc; rw [spFmt rs hne hv, paFmt rs hv]; simp [normalizeRanges_canonical_fixed rs hc]
  exact ⟨formatSelection rs, by simp [marshalText, hne_b], hparse, by simp [unmarshalText, hparse]⟩
theorem marshalText_injective (a b : List SelRange) (ha : a ≠ []) (hb : b ≠ []) (hca : CanonicalSel a) (hcb : CanonicalSel b)
    (hla : (formatSelection a).length ≤ maxSelectionSpecLen) (hlb : (formatSelection b).length ≤ maxSelectionSpecLen)
    (heq : marshalText a = marshalText b) : a = b := by
  rcases marshal_unmarshal_roundtrip a ha hca hla with ⟨ta, hma, hpa, _⟩; rcases marshal_unmarshal_roundtrip b hb hcb hlb with ⟨tb, hmb, hpb, _⟩
  rw [heq, hmb] at hma; injection hma with ht; subst ht; rw [hpa] at hpb; injection hpb

/-- Pre-fix falsification witnesses & invalid-input rejections anchored to `values_test.go::TestParseFileSelection`. -/
theorem prefix_selection_counterexamples_and_rejections :
    parseFileSelection "9,8,1-5".toList = parseFileSelection "1-5,8,9".toList ∧
    parseUnnormalized "9,8,1-5".toList ≠ parseUnnormalized "1-5,8,9".toList ∧
    (parseUnnormalized "1-10,2-4,6-12".toList).map selectionCount = some 20 ∧
    (parseFileSelection "1-10,2-4,6-12".toList).map selectionCount = some 12 ∧
    (∃ r, parseIndexRangeUnguarded "0".toList = some r ∧ ¬ ValidSelRange r) ∧
    (∃ r, parseIndexRangeUnguarded "5-3".toList = some r ∧ ¬ ValidSelRange r) ∧
    parseFileSelection "".toList = none ∧ parseFileSelection "0".toList = none ∧
    parseFileSelection "-1".toList = none ∧ parseFileSelection "5-3".toList = none ∧
    parseFileSelection "1,,2".toList = none ∧ parseFileSelection "1048577".toList = none ∧
    parseFileSelection "123456789".toList = none ∧ marshalText [] = none ∧ unmarshalText "x".toList = ([], false) := by
  refine ⟨by decide, by decide, by decide, by decide, ⟨⟨0, 0⟩, by decide, by unfold ValidSelRange; simp⟩,
    ⟨⟨5, 3⟩, by decide, by unfold ValidSelRange; simp⟩, by decide, by decide, by decide, by decide, by decide, by decide, by decide, by decide, by decide⟩

#print axioms firstWins_monoid_laws
#print axioms foldFirstWins_cons
#print axioms foldFirstWins_append
#print axioms winsAt_unique
#print axioms resolveLayers_spec
#print axioms resolveConcrete_total
#print axioms resolveLayers_monotone
#print axioms resolveGlobal_eq_empty_task_layers
#print axioms mergePassthrough_eq_foldFirstWins
#print axioms prefix_swapped_globalDyn_envCli_breaks_precedence
#print axioms normalizeRanges_sound
#print axioms normalizeRanges_canonical_fixed
#print axioms normalizeRanges_idempotent
#print axioms parseFileSelection_sound
#print axioms marshal_unmarshal_roundtrip
#print axioms marshalText_injective
#print axioms prefix_selection_counterexamples_and_rejections

end OptionResolve
