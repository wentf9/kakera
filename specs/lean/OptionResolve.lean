/-!
# OptionResolve: Patch Algebra, 4-Layer Task Lattice & 0-Based FileSelection Codec

Pure-stdlib Lean 4 L0 spec for `core/domain/algebraic/{firstwins,patch}.go` and `core/domain/option/{resolve,selection,patch,seed_time,proxy_override}.go`.
Anchored Go tests: `algebraic/patch_test.go::TestPatchMonoidAndActionLaws`, `option/layer_test.go::TestResolveFourLayerPrecedenceAndExplicitZeroOverrides`,
`option/patch_test.go::TestTaskOptionsPatchRFC7396RoundTripAndInheritanceRestore`, `option/values_test.go::{TestParseFileSelectionZeroBased,FuzzParseFileSelection}`.
-/

namespace OptionResolve

/-! ## 1. `FirstWins` Monoid & `Patch[T]` Three-State Algebra (`algebraic/{firstwins,patch}.go`) -/

def firstWins {α : Type} (a b : Option α) : Option α := match a with | some x => some x | none => b
def foldFirstWins {α : Type} (xs : List (Option α)) : Option α := xs.foldl firstWins none
theorem firstWins_monoid_laws {α : Type} (a b c : Option α) :
    firstWins (firstWins a b) c = firstWins a (firstWins b c) ∧
    firstWins none a = a ∧ firstWins a none = a ∧ firstWins a a = a := by cases a <;> exact ⟨rfl, rfl, rfl, rfl⟩
theorem foldFirstWins_cons {α : Type} (x : Option α) (xs : List (Option α)) :
    foldFirstWins (x :: xs) = firstWins x (foldFirstWins xs) := by
  have shift : ∀ acc (ls : List (Option α)), ls.foldl firstWins acc = firstWins acc (foldFirstWins ls) := by
    intro acc ls; induction ls generalizing acc with | nil => cases acc <;> rfl | cons y _ ih =>
      unfold foldFirstWins at ih ⊢; simp only [List.foldl_cons]; rw [show firstWins none y = y from rfl, ih (firstWins acc y), ih y, (firstWins_monoid_laws acc y _).1]
  unfold foldFirstWins; simp only [List.foldl_cons]; exact shift x xs
theorem foldFirstWins_append {α : Type} (xs ys : List (Option α)) :
    foldFirstWins (xs ++ ys) = firstWins (foldFirstWins xs) (foldFirstWins ys) := by
  induction xs with | nil => rfl | cons x _ ih => rw [List.cons_append, foldFirstWins_cons, foldFirstWins_cons, ih, (firstWins_monoid_laws x _ _).1]
theorem foldFirstWins_spec {α : Type} (xs : List (Option α)) (v : α) :
    foldFirstWins xs = some v ↔ ∃ (i : Nat), xs[i]? = some (some v) ∧ ∀ j < i, xs[j]? = some none := by
  induction xs with | nil => simp [foldFirstWins] | cons x _ ih =>
    rw [foldFirstWins_cons]; cases x with
    | some u => simp only [firstWins, Option.some.injEq]; exact ⟨fun h => by subst h; exact ⟨0, rfl, fun _ hj => by omega⟩, fun ⟨i, hi, hlt⟩ => by cases i with | zero => simp at hi; exact hi | succ k => have := hlt 0 (Nat.succ_pos k); simp at this⟩
    | none => simp only [firstWins, ih]; exact ⟨fun ⟨i, hi, hlt⟩ => ⟨i + 1, by simpa using hi, fun j hj => by cases j with | zero => rfl | succ j' => exact hlt j' (by omega)⟩, fun ⟨i, hi, hlt⟩ => by cases i with | zero => simp at hi | succ k => exact ⟨k, by simpa using hi, fun j hj => hlt (j + 1) (by omega)⟩⟩

/-- Three-state RFC 7396 patch matching `algebraic.Patch[T]`: `.unset` (omitted), `.set v` (override), `.clear` (`null`). -/
inductive Patch (α : Type) where | unset | set (v : α) | clear deriving DecidableEq, Repr
def Patch.apply {α : Type} : Patch α → Option α → Option α | .unset, cur => cur | .set v, _ => some v | .clear, _ => none
def Patch.compose {α : Type} (p next : Patch α) : Patch α := match next with | .unset => p | .set v => .set v | .clear => .clear
def mergeTwoState {α : Type} (patch cur : Option α) : Option α := firstWins patch cur
theorem patch_monoid_laws {α : Type} (p q r : Patch α) :
    (p.compose q).compose r = p.compose (q.compose r) ∧
    Patch.unset.compose p = p ∧ p.compose .unset = p ∧ p.compose p = p := by cases r <;> cases q <;> cases p <;> exact ⟨rfl, rfl, rfl, rfl⟩
theorem patch_apply_homomorphism {α : Type} (p q : Patch α) (cur : Option α) :
    (p.compose q).apply cur = q.apply (p.apply cur) ∧ Patch.unset.apply cur = cur := by cases q <;> cases p <;> exact ⟨rfl, rfl⟩
theorem patch_clear_and_set_absorption {α : Type} (p : Patch α) (v : α) (cur : Option α) :
    p.compose .clear = .clear ∧ p.compose (.set v) = .set v ∧ Patch.clear.apply cur = none ∧
    (Patch.set v).apply cur = some v ∧ (Patch.set v).compose .clear ≠ Patch.clear.compose (.set v) :=
  ⟨rfl, rfl, rfl, rfl, fun h => by cases h⟩
/-- Pre-fix falsification witness: 2-state `Option` merge (`firstWins`) can never clear an existing override
    back to `none`, whereas 3-state `Patch.clear` restores inheritance (`none`). -/
theorem prefix_two_state_option_cannot_clear :
    (∀ p : Option Nat, mergeTwoState p (some 60) ≠ none) ∧ Patch.clear.apply (some 60) = none :=
  ⟨fun p => by cases p <;> simp [mergeTwoState, firstWins], rfl⟩

/-! ## 2. 4-Layer Core Task Option Lattice (`core/domain/option/{resolve,patch,seed_time,proxy_override}.go`) -/

inductive LayerId where | task | category | domain | global deriving DecidableEq, Repr
/-- Independent strict precedence order: `task > category > domain > global`. -/
def LayerId.rank : LayerId → Nat | .task => 0 | .category => 1 | .domain => 2 | .global => 3
/-- 4-layer task stack matching `option.Resolve(task, category, domain, global)` with concrete `GlobalOptions`. -/
structure TaskStack (α : Type) where
  task : Option α
  category : Option α
  domain : Option α
  global : α
  deriving DecidableEq, Repr
def TaskStack.get {α : Type} (s : TaskStack α) : LayerId → Option α
  | .task => s.task | .category => s.category | .domain => s.domain | .global => some s.global
def TaskStack.applyTaskPatch {α : Type} (s : TaskStack α) (p : Patch α) : TaskStack α := { s with task := p.apply s.task }
/-- Independent reference predicate: `lid` supplies `v` and every strictly higher-precedence layer is `none`. -/
def WinsAt {α : Type} (s : TaskStack α) (lid : LayerId) (v : α) : Prop :=
  s.get lid = some v ∧ ∀ lid', lid'.rank < lid.rank → s.get lid' = none
/-- Go-faithful `resolve4` (`resolve.go`): folds `task > category > domain` with concrete `global` fallback. -/
def resolveTask {α : Type} (s : TaskStack α) : α := (foldFirstWins [s.task, s.category, s.domain]).getD s.global
/-- Go-faithful `resolve3` (`resolve.go`): optional 3-layer fold for `Dir`, `TempDir`, and `ProxyOverride`. -/
def resolveOptional {α : Type} (t c d : Option α) : Option α := foldFirstWins [t, c, d]

theorem winsAt_unique {α : Type} {s : TaskStack α} {l₁ l₂ : LayerId} {v₁ v₂ : α}
    (h₁ : WinsAt s l₁ v₁) (h₂ : WinsAt s l₂ v₂) : l₁ = l₂ ∧ v₁ = v₂ := by
  have hrank : l₁.rank = l₂.rank := by
    cases Nat.lt_trichotomy l₁.rank l₂.rank with
    | inl hlt => have := h₂.2 l₁ hlt; rw [h₁.1] at this; cases this
    | inr hge => cases hge with | inl h => exact h | inr hgt => have := h₁.2 l₂ hgt; rw [h₂.1] at this; cases this
  have hl : l₁ = l₂ := by cases l₁ <;> cases l₂ <;> simp [LayerId.rank] at hrank <;> rfl
  subst hl; have hv := h₁.1.symm.trans h₂.1; injection hv with hveq; exact ⟨rfl, hveq⟩
private theorem resolveTask_eq_fold {α : Type} (s : TaskStack α) :
    some (resolveTask s) = foldFirstWins [s.task, s.category, s.domain, some s.global] := by rcases s with ⟨t, c, d, g⟩; cases t <;> cases c <;> cases d <;> rfl
private theorem taskStack_toList_getElem? {α : Type} (s : TaskStack α) (lid : LayerId) :
    ([s.task, s.category, s.domain, some s.global] : List (Option α))[lid.rank]? = some (s.get lid) := by cases lid <;> rfl
/-- Exact soundness, completeness, and totality (zero panic): Go `resolveTask` matches independent `WinsAt`. -/
theorem resolveTask_spec {α : Type} (s : TaskStack α) (v : α) : resolveTask s = v ↔ ∃ lid, WinsAt s lid v := by
  have ofRank : ∀ {i : Nat}, i < 4 → ∃ lid : LayerId, lid.rank = i := fun {i} hi => by
    match i with | 0 => exact ⟨.task, rfl⟩ | 1 => exact ⟨.category, rfl⟩ | 2 => exact ⟨.domain, rfl⟩ | 3 => exact ⟨.global, rfl⟩ | _ + 4 => omega
  rw [← Option.some.injEq, resolveTask_eq_fold, foldFirstWins_spec]; constructor
  · rintro ⟨i, hi, hlt⟩
    have hib : i < 4 := by by_cases h : i < 4; exact h; rw [List.getElem?_eq_none (by simp; omega)] at hi; cases hi
    rcases ofRank hib with ⟨lid, rfl⟩; rw [taskStack_toList_getElem?] at hi; injection hi with hval
    exact ⟨lid, hval, fun l' hl' => by have h0 := hlt l'.rank hl'; rw [taskStack_toList_getElem?] at h0; injection h0⟩
  · rintro ⟨lid, hv, hlt⟩; refine ⟨lid.rank, by rw [taskStack_toList_getElem?, hv], fun j hj => ?_⟩
    have h4 : lid.rank < 4 := by cases lid <;> decide
    rcases ofRank (i := j) (by omega) with ⟨l', rfl⟩; rw [taskStack_toList_getElem?, hlt l' hj]
theorem resolveOptional_spec {α : Type} (t c d : Option α) (v : α) :
    (resolveOptional t c d = some v ↔ t = some v ∨ (t = none ∧ c = some v) ∨ (t = none ∧ c = none ∧ d = some v)) ∧
    (resolveOptional t c d = none ↔ t = none ∧ c = none ∧ d = none) := by cases t <;> cases c <;> cases d <;> simp [resolveOptional, foldFirstWins, firstWins]
/-- Precedence monotonicity: defining at least all layers defined in `s₁` lowers or preserves the winning rank. -/
theorem resolveTask_monotone {α : Type} (s₁ s₂ : TaskStack α) (l₁ : LayerId) (v₁ : α)
    (hw₁ : WinsAt s₁ l₁ v₁) (hmono : ∀ lid, (s₁.get lid).isSome = true → (s₂.get lid).isSome = true) :
    ∃ l₂, WinsAt s₂ l₂ (resolveTask s₂) ∧ l₂.rank ≤ l₁.rank := by
  rcases (resolveTask_spec s₂ (resolveTask s₂)).mp rfl with ⟨l₂, hw₂⟩; refine ⟨l₂, hw₂, ?_⟩
  by_cases hle : l₂.rank ≤ l₁.rank; exact hle; have hnone := hw₂.2 l₁ (by omega); have hsome := hmono l₁ (by simp [hw₁.1]); rw [hnone] at hsome; cases hsome
/-- Applying `Patch.clear` to `task` restores `category > domain > global` inheritance (never wins at `.task`),
    `Patch.set v` forces `.task` to win with `v`, and `Patch.unset` preserves resolution; identically for `resolveOptional`. -/
theorem resolveTask_patch_clear_restores_inheritance {α : Type} (s : TaskStack α) (v : α) :
    resolveTask (s.applyTaskPatch .clear) = (foldFirstWins [s.category, s.domain]).getD s.global ∧
    (∃ lid, lid ≠ .task ∧ WinsAt (s.applyTaskPatch .clear) lid (resolveTask (s.applyTaskPatch .clear))) ∧
    resolveTask (s.applyTaskPatch (.set v)) = v ∧ WinsAt (s.applyTaskPatch (.set v)) .task v ∧
    resolveTask (s.applyTaskPatch .unset) = resolveTask s ∧
    resolveOptional (Patch.clear.apply s.task) s.category s.domain = foldFirstWins [s.category, s.domain] ∧
    resolveOptional ((Patch.set v).apply s.task) s.category s.domain = some v ∧
    resolveOptional (Patch.unset.apply s.task) s.category s.domain = resolveOptional s.task s.category s.domain := by
  refine ⟨by simp [TaskStack.applyTaskPatch, Patch.apply, resolveTask, foldFirstWins_cons, firstWins], ?_,
    by simp [TaskStack.applyTaskPatch, Patch.apply, resolveTask, foldFirstWins_cons, firstWins], ⟨rfl, fun l' hl' => by cases l' <;> simp [LayerId.rank] at hl'⟩, rfl,
    by simp [resolveOptional, Patch.apply, foldFirstWins_cons, firstWins], by simp [resolveOptional, Patch.apply, foldFirstWins_cons, firstWins], rfl⟩
  rcases (resolveTask_spec (s.applyTaskPatch .clear) (resolveTask (s.applyTaskPatch .clear))).mp rfl with ⟨lid, hw⟩
  refine ⟨lid, ?_, hw⟩; rintro rfl; have h := hw.1; simp [TaskStack.applyTaskPatch, TaskStack.get, Patch.apply] at h

inductive SeedTimeVal where | unlimited | duration (secs : Nat) deriving DecidableEq, Repr
inductive ProxyOverrideVal where | direct | url (raw : String) deriving DecidableEq, Repr
/-- Concrete witnesses for `SeedTime`, `ProxyOverride`, and explicit-zero overrides (`layer_test.go`, `patch_test.go`). -/
theorem seedTime_and_proxyOverride_patch_witnesses :
    let st : TaskStack SeedTimeVal := ⟨some .unlimited, none, none, .duration 3600⟩
    let catP : ProxyOverrideVal := .url "http://proxy.cat:8080"; let domP : ProxyOverrideVal := .url "socks5://proxy.domain:1080"
    let mt : TaskStack Nat := ⟨some 0, some 8, some 4, 10⟩
    resolveTask st = .unlimited ∧ WinsAt st .task .unlimited ∧
    resolveTask (st.applyTaskPatch .clear) = .duration 3600 ∧ WinsAt (st.applyTaskPatch .clear) .global (.duration 3600) ∧
    resolveTask { st with task := mergeTwoState none st.task } = .unlimited ∧
    resolveOptional (some .direct) (some catP) (some domP) = some .direct ∧
    resolveOptional (Patch.clear.apply (some .direct)) (some catP) (some domP) = some catP ∧
    resolveOptional (Patch.clear.apply (some .direct)) none (some domP) = some domP ∧
    resolveOptional (Patch.clear.apply (some ProxyOverrideVal.direct)) none none = none ∧
    resolveOptional (mergeTwoState none (some .direct)) (some catP) (some domP) = some .direct ∧
    resolveTask mt = 0 ∧ resolveTask (mt.applyTaskPatch .clear) = 8 := by
  refine ⟨rfl, ⟨rfl, fun l hl => by cases l <;> simp [LayerId.rank] at hl⟩, rfl,
    ⟨rfl, fun l hl => by cases l <;> simp [LayerId.rank] at hl <;> rfl⟩, rfl, rfl, rfl, rfl, rfl, rfl, rfl, rfl⟩

/-! ## 3. 0-Based `FileSelection` Canonical Normalization (`core/domain/option/selection.go`) -/

def maxFileIndex : Nat := 1048576 -- 1 << 20 (MaxSelectableFileCount; valid indices are 0..1048575)
def maxSelectionSpecLen : Nat := 65536 -- 1 << 16
structure SelRange where
  lo : Nat
  hi : Nat
  deriving DecidableEq, Repr
def ValidSelRange (r : SelRange) : Prop := r.lo ≤ r.hi ∧ r.hi < maxFileIndex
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

private theorem canonicalSel_tail {r : SelRange} {rs : List SelRange} (h : CanonicalSel (r :: rs)) : CanonicalSel rs := by cases h with | single _ => exact .nil | cons _ _ ht => exact ht
private theorem canonicalSel_head {r : SelRange} {rs : List SelRange} (h : CanonicalSel (r :: rs)) : ValidSelRange r := by cases h with | single hv => exact hv | cons hv _ _ => exact hv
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
/-- Universal soundness & point-set equivalence of 0-based `normalizeRanges`. -/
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

/-! ## 4. 0-Based Text Codec: `ParseFileSelection` / `MarshalText` / `UnmarshalText` (`selection.go`) -/

def parseDigits (acc : Nat) : List Char → Option Nat | [] => some acc | c :: cs => if '0' ≤ c && c ≤ '9' then parseDigits (acc * 10 + (c.toNat - '0'.toNat)) cs else none
def parseFileIndex (raw : List Char) : Option Nat := if raw.isEmpty || raw.length > 8 then none else match parseDigits 0 raw with | some n => if n < maxFileIndex then some n else none | none => none
def cutChar (sep : Char) : List Char → List Char × Option (List Char) | [] => ([], none) | c :: cs => if c == sep then ([], some cs) else let (l, r) := cutChar sep cs; (c :: l, r)
def splitChar (sep : Char) : List Char → List (List Char) | [] => [[]] | c :: rest => if c == sep then [] :: splitChar sep rest else match splitChar sep rest with | [] => [[c]] | h :: t => (c :: h) :: t
def parseIndexRange (part : List Char) : Option SelRange := match cutChar '-' part with
  | (loRaw, none) => (parseFileIndex loRaw).map (fun n => ⟨n, n⟩)
  | (loRaw, some hiRaw) => match parseFileIndex loRaw, parseFileIndex hiRaw with | some lo, some hi => if lo ≤ hi then some ⟨lo, hi⟩ else none | _, _ => none
def parseIndexRangeUnguarded (part : List Char) : Option SelRange := match cutChar '-' part with
  | (loRaw, none) => (parseDigits 0 loRaw).map (fun n => ⟨n, n⟩)
  | (loRaw, some hiRaw) => match parseDigits 0 loRaw, parseDigits 0 hiRaw with | some lo, some hi => some ⟨lo, hi⟩ | _, _ => none
def parseAllRanges : List (List Char) → Option (List SelRange) | [] => some [] | p :: ps => match parseIndexRange p, parseAllRanges ps with | some r, some rs => some (r :: rs) | _, _ => none
def parseFileSelection (raw : List Char) : Option (List SelRange) := if raw.isEmpty || raw.length > maxSelectionSpecLen then none else (parseAllRanges (splitChar ',' raw)).map normalizeRanges
def parseUnnormalized (raw : List Char) : Option (List SelRange) := if raw.isEmpty || raw.length > maxSelectionSpecLen then none else parseAllRanges (splitChar ',' raw)
def digitChar (d : Nat) : Char := Char.ofNat ('0'.toNat + d)
def natToChars (n : Nat) : List Char := if n < 10 then [digitChar n] else natToChars (n / 10) ++ [digitChar (n % 10)]
termination_by n
decreasing_by omega
def formatRange (r : SelRange) : List Char := if r.lo == r.hi then natToChars r.lo else natToChars r.lo ++ ['-'] ++ natToChars r.hi
def formatSelection : List SelRange → List Char | [] => [] | [r] => formatRange r | r :: rs => formatRange r ++ [','] ++ formatSelection rs
def marshalText (rs : List SelRange) : Option (List Char) := if rs.isEmpty then none else some (formatSelection rs)
def unmarshalText (raw : List Char) : List SelRange × Bool := match parseFileSelection raw with | some rs => (rs, true) | none => ([], false)

theorem parseFileSelection_sound (raw : List Char) (rs : List SelRange) (h : parseFileSelection raw = some rs) : rs ≠ [] ∧ CanonicalSel rs := by
  have pIdxV : ∀ {cs n}, parseFileIndex cs = some n → n < maxFileIndex := fun {cs n} hi => by
    unfold parseFileIndex at hi; split at hi; · cases hi
    · cases hd : parseDigits 0 cs with | none => simp [hd] at hi | some m => simp [hd] at hi; rcases hi with ⟨hlt, rfl⟩; exact hlt
  have pRngV : ∀ {p r}, parseIndexRange p = some r → ValidSelRange r := fun {p r} hr => by
    unfold parseIndexRange at hr; cases hc : cutChar '-' p with | mk loRaw rest =>
      rw [hc] at hr; cases rest with
      | none => simp only [Option.map_eq_some_iff] at hr; rcases hr with ⟨n, hn, rfl⟩; exact ⟨Nat.le_refl _, pIdxV hn⟩
      | some hiRaw => cases hlo : parseFileIndex loRaw with | none => simp [hlo] at hr | some lo =>
          cases hhi : parseFileIndex hiRaw with | none => simp [hlo, hhi] at hr | some hi => simp [hlo, hhi] at hr; rcases hr with ⟨hle, rfl⟩; exact ⟨hle, pIdxV hhi⟩
  have allValid : ∀ ps xs, parseAllRanges ps = some xs → (∀ r ∈ xs, ValidSelRange r) ∧ xs.length = ps.length := by
    intro ps; induction ps with
    | nil => intro xs hx; simp [parseAllRanges] at hx; subst hx; exact ⟨fun _ hm => (by cases hm), rfl⟩
    | cons p tl ih =>
      intro xs hx; unfold parseAllRanges at hx; cases hp : parseIndexRange p with | none => simp [hp] at hx | some r =>
        cases htl : parseAllRanges tl with | none => simp [hp, htl] at hx | some rs' =>
          simp [hp, htl] at hx; subst hx; have ⟨hv, hl⟩ := ih rs' htl
          refine ⟨fun x hmem => ?_, by simp [hl]⟩; rcases List.mem_cons.mp hmem with rfl | hm; exact pRngV hp; exact hv x hm
  have hsp : splitChar ',' raw ≠ [] := by cases raw with | nil => simp [splitChar] | cons _ tl => unfold splitChar; split; exact List.cons_ne_nil _ _; cases splitChar ',' tl <;> simp
  unfold parseFileSelection at h; split at h; · cases h
  · simp only [Option.map_eq_some_iff] at h; rcases h with ⟨rawRs, hparse, rfl⟩
    have ⟨hv, hlen⟩ := allValid _ _ hparse; have ⟨hc, hne', _⟩ := normalizeRanges_sound rawRs hv
    exact ⟨hne' (fun he => by rw [he] at hlen; exact hsp (List.eq_nil_of_length_eq_zero hlen.symm)), hc⟩
private theorem natToChars_props (n : Nat) :
    parseDigits 0 (natToChars n) = some n ∧ natToChars n ≠ [] ∧
    (∀ k, n < 10 ^ k → 1 ≤ k → (natToChars n).length ≤ k) ∧ (∀ c ∈ natToChars n, c ≠ '-' ∧ c ≠ ',') := by
  have dOk : ∀ d, d < 10 → ('0' ≤ digitChar d && digitChar d ≤ '9') = true ∧ (digitChar d).toNat - '0'.toNat = d ∧ digitChar d ≠ '-' ∧ digitChar d ≠ ',' := by
    intro d hd; have h : d = 0 ∨ d = 1 ∨ d = 2 ∨ d = 3 ∨ d = 4 ∨ d = 5 ∨ d = 6 ∨ d = 7 ∨ d = 8 ∨ d = 9 := by omega
    rcases h with rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl | rfl <;> decide
  have pdApp : ∀ (acc : Nat) (a b : List Char), parseDigits acc (a ++ b) = (parseDigits acc a).bind (fun v => parseDigits v b) := by
    intro acc a b; induction a generalizing acc with | nil => rfl | cons c _ ih => simp only [List.cons_append, parseDigits]; split; exact ih _; rfl
  induction n using Nat.strongRecOn with | ind n ih =>
    unfold natToChars; by_cases hlt : n < 10
    · simp only [hlt, ↓reduceIte]; have hd := dOk n hlt
      exact ⟨by unfold parseDigits; simp only [hd.1, ↓reduceIte, hd.2.1, parseDigits, Nat.zero_mul, Nat.zero_add], by simp, fun _ _ hk => by simp; omega, fun c hc => by simp at hc; subst hc; exact hd.2.2⟩
    · simp only [hlt, ↓reduceIte]; have ⟨hp, _, hlen, hch⟩ := ih (n / 10) (by omega); have hd := dOk (n % 10) (Nat.mod_lt _ (by omega))
      refine ⟨by rw [pdApp, hp]; unfold parseDigits; simp only [Option.bind_some, hd.1, ↓reduceIte, hd.2.1, parseDigits]; congr 1; omega, by simp, ?_, ?_⟩
      · intro k hk _; cases k with | zero => simp at hk; omega | succ k' => cases k' with | zero => simp at hk; omega | succ k'' =>
          have h := hlen (k'' + 1) (by rw [Nat.pow_succ] at hk; exact Nat.div_lt_of_lt_mul (by omega)) (by omega); simp; omega
      · intro c hc; rcases List.mem_append.mp hc with h1 | h2; exact hch c h1; simp at h2; subst h2; exact hd.2.2
private theorem parseIndexRange_format {r : SelRange} (hv : ValidSelRange r) :
    parseIndexRange (formatRange r) = some r ∧ ∀ c ∈ formatRange r, c ≠ ',' := by
  have pIdx : ∀ {n : Nat}, n < maxFileIndex → parseFileIndex (natToChars n) = some n := fun {n} hlt => by
    have ⟨hp, hne, hlen, _⟩ := natToChars_props n; have hle8 : (natToChars n).length ≤ 8 := hlen 8 (by unfold maxFileIndex at hlt; omega) (by omega)
    have hguard : ((natToChars n).isEmpty || (natToChars n).length > 8) = false := by
      cases hEq : natToChars n with | nil => exact False.elim (hne hEq) | cons _ _ => rw [hEq] at hle8; simp only [List.isEmpty_cons, Bool.false_or, decide_eq_false_iff_not]; omega
    unfold parseFileIndex; rw [hguard]; simp only [Bool.false_eq_true, ↓reduceIte, hp, hlt, ↓reduceIte]
  have cutNone : ∀ {sep : Char} {cs : List Char}, (∀ c ∈ cs, c ≠ sep) → cutChar sep cs = (cs, none) := fun {sep cs} h => by
    induction cs with | nil => rfl | cons c _ ih => unfold cutChar; simp [beq_false_of_ne (h c (by simp)), ih (fun x hx => h x (by simp [hx]))]
  have cutSep : ∀ {sep : Char} {a b : List Char}, (∀ c ∈ a, c ≠ sep) → cutChar sep (a ++ sep :: b) = (a, some b) := fun {sep a b} h => by
    induction a with | nil => simp [cutChar] | cons c _ ih => simp only [List.cons_append, cutChar]; simp [beq_false_of_ne (h c (by simp)), ih (fun x hx => h x (by simp [hx]))]
  have hlo_p := pIdx (Nat.lt_of_le_of_lt hv.1 hv.2); have hhi_p := pIdx hv.2
  have hlo_c := (natToChars_props r.lo).2.2.2; have hhi_c := (natToChars_props r.hi).2.2.2
  unfold formatRange; split
  · rename_i heq; have hle : r.lo = r.hi := by simpa using heq
    refine ⟨?_, fun c hc => (hlo_c c hc).2⟩
    unfold parseIndexRange; rw [cutNone (fun c hc => (hlo_c c hc).1)]; simp only [hlo_p, Option.map_some, Option.some.injEq]; cases r; simp only [SelRange.mk.injEq] at hle ⊢; exact ⟨trivial, hle⟩
  · refine ⟨?_, fun c hc => by simp only [List.mem_append, List.mem_singleton] at hc; rcases hc with (h1 | rfl) | h2; exact (hlo_c c h1).2; decide; exact (hhi_c c h2).2⟩
    unfold parseIndexRange; have hcut : cutChar '-' (natToChars r.lo ++ ['-'] ++ natToChars r.hi) = (natToChars r.lo, some (natToChars r.hi)) := by
      simpa [List.append_assoc] using cutSep (sep := '-') (a := natToChars r.lo) (b := natToChars r.hi) (fun c hc => (hlo_c c hc).1)
    rw [hcut]; simp [hlo_p, hhi_p, hv.1]
/-- Universal round-trip & injectivity of 0-based `MarshalText` / `UnmarshalText` / `ParseFileSelection`. -/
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
      have hfr : formatRange r ≠ [] := by unfold formatRange; split; exact (natToChars_props r.lo).2.1; simp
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

/-- Boundary & falsification witnesses anchored to `values_test.go::TestParseFileSelectionZeroBased`. -/
theorem selection_zero_based_boundaries_and_rejections :
    parseFileSelection "0".toList = some [⟨0, 0⟩] ∧ parseFileSelection "0-3,5".toList = some [⟨0, 3⟩, ⟨5, 5⟩] ∧
    parseFileSelection "1048575".toList = some [⟨1048575, 1048575⟩] ∧ parseFileSelection "1048576".toList = none ∧
    marshalText [⟨0, 0⟩] = some "0".toList ∧ parseFileSelection "9,8,0-5".toList = parseFileSelection "0-5,8,9".toList ∧
    parseFileSelection "9,8,0-5".toList = some [⟨0, 5⟩, ⟨8, 9⟩] ∧ parseUnnormalized "9,8,0-5".toList ≠ parseUnnormalized "0-5,8,9".toList ∧
    (parseUnnormalized "0-10,2-4,6-12".toList).map selectionCount = some 21 ∧ (parseFileSelection "0-10,2-4,6-12".toList).map selectionCount = some 13 ∧
    (∃ r, parseIndexRangeUnguarded "5-3".toList = some r ∧ ¬ ValidSelRange r) ∧
    (∃ r, parseIndexRangeUnguarded "1048576".toList = some r ∧ ¬ ValidSelRange r) ∧
    parseFileSelection "".toList = none ∧ parseFileSelection "-1".toList = none ∧ parseFileSelection "5-3".toList = none ∧
    parseFileSelection "1,,2".toList = none ∧ parseFileSelection "123456789".toList = none ∧ marshalText [] = none ∧ unmarshalText "x".toList = ([], false) := by
  refine ⟨by decide, by decide, by decide, by decide, by simp [marshalText, formatSelection, formatRange, natToChars, digitChar],
    by decide, by decide, by decide, by decide, by decide,
    ⟨⟨5, 3⟩, by decide, by simp [ValidSelRange]⟩, ⟨⟨1048576, 1048576⟩, by decide, by simp [ValidSelRange, maxFileIndex]⟩,
    by decide, by decide, by decide, by decide, by decide, by decide, by decide⟩

#print axioms firstWins_monoid_laws
#print axioms foldFirstWins_cons
#print axioms foldFirstWins_append
#print axioms foldFirstWins_spec
#print axioms patch_monoid_laws
#print axioms patch_apply_homomorphism
#print axioms patch_clear_and_set_absorption
#print axioms prefix_two_state_option_cannot_clear
#print axioms winsAt_unique
#print axioms resolveTask_spec
#print axioms resolveOptional_spec
#print axioms resolveTask_monotone
#print axioms resolveTask_patch_clear_restores_inheritance
#print axioms seedTime_and_proxyOverride_patch_witnesses
#print axioms normalizeRanges_sound
#print axioms normalizeRanges_canonical_fixed
#print axioms normalizeRanges_idempotent
#print axioms parseFileSelection_sound
#print axioms marshal_unmarshal_roundtrip
#print axioms marshalText_injective
#print axioms selection_zero_based_boundaries_and_rejections

end OptionResolve
