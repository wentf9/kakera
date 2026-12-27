/-!
# RangeStealSlice: Fixed-Width Int64 Split/Ack Math, Unbounded Partition Conservation & Completion/Resume Integrity

Pure-stdlib Lean 4 formal specification (L0) for `core/internal/rangesteal`:
- `slice.go` (`alignDown`, `alignUp`, `computeSplitPoint`)
- `actor_handlers.go` (`handleAckFlushed`, `verifyCompletionAfterFlush`, `publishSnapshot`)
- `resolve.go` (`inspectOrResetPartFile`, `resolveInitialSegments`)
- `config.go` (`computeConcurrencyTarget`)
Closes `docs/tla/RangeSteal.tla`'s bounded `TotalBlocks ≤ 4, Workers ≤ 2` blind spots.
-/

namespace RangeStealSlice

/-! ## 1. Fixed-Width `Int64` Arithmetic & `computeSplitPoint` (`slice.go`) -/

def fsPageAlign64 : Int64 := 4096

private theorem bmod64_id {x : Int} (hlo : -(2 ^ 63) ≤ x) (hhi : x < 2 ^ 63) : x.bmod (2 ^ 64) = x :=
  Int.bmod_eq_of_le (n := x) (m := 2 ^ 64) (by omega) (by omega)
private theorem toInt_add_exact {a b : Int64} (hlo : -(2 ^ 63) ≤ a.toInt + b.toInt) (hhi : a.toInt + b.toInt < 2 ^ 63) :
    (a + b).toInt = a.toInt + b.toInt := by rw [Int64.toInt_add, bmod64_id hlo hhi]
private theorem toInt_sub_exact {a b : Int64} (hlo : -(2 ^ 63) ≤ a.toInt - b.toInt) (hhi : a.toInt - b.toInt < 2 ^ 63) :
    (a - b).toInt = a.toInt - b.toInt := by rw [Int64.toInt_sub, bmod64_id hlo hhi]
private theorem toInt_mul_exact {a b : Int64} (hlo : -(2 ^ 63) ≤ a.toInt * b.toInt) (hhi : a.toInt * b.toInt < 2 ^ 63) :
    (a * b).toInt = a.toInt * b.toInt := by rw [Int64.toInt_mul, bmod64_id hlo hhi]
private theorem toInt_div_nonneg {a b : Int64} (ha : 0 ≤ a.toInt) (hb : 0 < b.toInt) :
    (a / b).toInt = a.toInt / b.toInt := by
  rw [Int64.toInt_div, Int.tdiv_eq_ediv]; simp only [ha, true_or, ↓reduceIte, Int.add_zero]
  have hlt := Int64.toInt_lt a; have hq0 : 0 ≤ a.toInt / b.toInt := Int.ediv_nonneg ha (by omega)
  have hqle : a.toInt / b.toInt ≤ a.toInt := Int.ediv_le_self b.toInt ha; exact bmod64_id (by omega) (by omega)

def alignDown64 (v align : Int64) : Int64 := (v / align) * align
def alignUp64 (v align : Int64) : Int64 := ((v + align - 1) / align) * align

def computeSplitPoint64 (cursor stop minSplit : Int64) : Option Int64 :=
  let ms := if minSplit < fsPageAlign64 then fsPageAlign64 else minSplit
  let rem := stop - cursor
  if rem < ms then none
  else
    let rawMid := cursor + rem / 2
    let mid0 := alignDown64 rawMid fsPageAlign64
    let mid := if mid0 ≤ cursor then alignUp64 rawMid fsPageAlign64 else mid0
    if mid ≤ cursor || mid ≥ stop then none else some mid

/-- Standalone `alignUp64` overflows `Int64` near `MaxInt64` (guarded inside `computeSplitPoint64`). -/
theorem prefix_alignUp64_overflow_witness :
    let v : Int64 := Int64.maxValue - 4094; 0 < v.toInt ∧ (alignUp64 v fsPageAlign64).toInt < 0 := by decide

private theorem alignDown64_nonneg {v : Int64} (hv : 0 ≤ v.toInt) :
    (alignDown64 v fsPageAlign64).toInt = (v.toInt / 4096) * 4096 := by
  unfold alignDown64; have ha : fsPageAlign64.toInt = 4096 := rfl; have hlt := Int64.toInt_lt v
  have hdiv : (v / fsPageAlign64).toInt = v.toInt / 4096 := by rw [toInt_div_nonneg hv (by omega), ha]
  rw [toInt_mul_exact (by rw [hdiv, ha]; omega) (by rw [hdiv, ha]; omega), hdiv, ha]
private theorem alignUp64_safe {v : Int64} (hv0 : 0 ≤ v.toInt) (hvhi : v.toInt ≤ 2 ^ 63 - 4097) :
    (alignUp64 v fsPageAlign64).toInt = ((v.toInt + 4095) / 4096) * 4096 := by
  unfold alignUp64; have ha : fsPageAlign64.toInt = 4096 := rfl; have h1 : (1 : Int64).toInt = 1 := rfl
  have hsum : (v + fsPageAlign64).toInt = v.toInt + 4096 := by rw [toInt_add_exact (by rw [ha]; omega) (by rw [ha]; omega), ha]
  have hsub : (v + fsPageAlign64 - 1).toInt = v.toInt + 4095 := by rw [toInt_sub_exact (by rw [hsum, h1]; omega) (by rw [hsum, h1]; omega), hsum, h1]; omega
  have hdiv : ((v + fsPageAlign64 - 1) / fsPageAlign64).toInt = (v.toInt + 4095) / 4096 := by rw [toInt_div_nonneg (by rw [hsub]; omega) (by omega), hsub, ha]
  rw [toInt_mul_exact (by rw [hdiv, ha]; omega) (by rw [hdiv, ha]; omega), hdiv, ha]
private theorem rawMid64_exact {cursor stop : Int64} (hc : 0 ≤ cursor.toInt) (hle : cursor.toInt ≤ stop.toInt) :
    (cursor + (stop - cursor) / 2).toInt = cursor.toInt + (stop.toInt - cursor.toInt) / 2 := by
  have hclt := Int64.toInt_lt cursor; have helt := Int64.toInt_lt stop; have h2 : (2 : Int64).toInt = 2 := rfl
  have hrem : (stop - cursor).toInt = stop.toInt - cursor.toInt := toInt_sub_exact (by omega) (by omega)
  have hhalf : ((stop - cursor) / 2).toInt = (stop.toInt - cursor.toInt) / 2 := by rw [toInt_div_nonneg (by rw [hrem]; omega) (by omega), hrem, h2]
  rw [toInt_add_exact (by rw [hhalf]; omega) (by rw [hhalf]; omega), hhalf]

/-- Universal `[0, MaxInt64]` `Int64` soundness: zero overflow, strict interiority, 4 KiB alignment, and shrinkage. -/
theorem computeSplitPoint64_sound (cursor stop minSplit : Int64) (hc : 0 ≤ cursor.toInt) (he : 0 ≤ stop.toInt) :
    ∀ mid, computeSplitPoint64 cursor stop minSplit = some mid →
      cursor.toInt < mid.toInt ∧ mid.toInt < stop.toInt ∧ mid.toInt % 4096 = 0 ∧
      mid.toInt - cursor.toInt < stop.toInt - cursor.toInt ∧ stop.toInt - mid.toInt < stop.toInt - cursor.toInt := by
  intro mid hEq; unfold computeSplitPoint64 at hEq
  have ha : fsPageAlign64.toInt = 4096 := rfl; have hclt := Int64.toInt_lt cursor; have helt := Int64.toInt_lt stop
  have hrem : (stop - cursor).toInt = stop.toInt - cursor.toInt := toInt_sub_exact (by omega) (by omega)
  let ms := if minSplit < fsPageAlign64 then fsPageAlign64 else minSplit
  have hms_ge : 4096 ≤ ms.toInt := by dsimp only [ms]; split; omega; rename_i hlt; rw [Int64.lt_iff_toInt_lt, ha] at hlt; omega
  dsimp only at hEq; change (if stop - cursor < ms then none else _) = some mid at hEq
  split at hEq
  · cases hEq
  · rename_i hge; rw [Int64.lt_iff_toInt_lt, hrem] at hge
    let rawMid := cursor + (stop - cursor) / 2
    have hraw : rawMid.toInt = cursor.toInt + (stop.toInt - cursor.toInt) / 2 := rawMid64_exact hc (by omega)
    have hdown : (alignDown64 rawMid fsPageAlign64).toInt = (rawMid.toInt / 4096) * 4096 := alignDown64_nonneg (by omega)
    let mid' := if alignDown64 rawMid fsPageAlign64 ≤ cursor then alignUp64 rawMid fsPageAlign64 else alignDown64 rawMid fsPageAlign64
    have hmod : mid'.toInt % 4096 = 0 := by
      dsimp only [mid']; split
      · rename_i hle; rw [Int64.le_iff_toInt_le, hdown] at hle; rw [alignUp64_safe (by omega) (by omega)]; omega
      · rw [hdown]; omega
    change (if (decide (mid' ≤ cursor) || decide (mid' ≥ stop)) = true then none else some mid') = some mid at hEq
    split at hEq
    · cases hEq
    · rename_i hok; injection hEq with hm; subst hm
      simp only [Bool.or_eq_true, decide_eq_true_eq, not_or, ge_iff_le, Int64.le_iff_toInt_le] at hok
      exact ⟨by omega, by omega, hmod, by omega, by omega⟩

/-- For all `minSplit ≥ 8192` (`option.MinMinSplitSize = 1 MiB`), `alignDown64` always succeeds
    and both halves are bounded below by `minSplit / 2 - 4095`. -/
theorem computeSplitPoint64_ge_two_pages_complete (cursor stop minSplit : Int64)
    (hc : 0 ≤ cursor.toInt) (he : 0 ≤ stop.toInt) (hms : 8192 ≤ minSplit.toInt) (hrem : minSplit.toInt ≤ stop.toInt - cursor.toInt) :
    ∃ mid, computeSplitPoint64 cursor stop minSplit = some mid ∧
      mid = alignDown64 (cursor + (stop - cursor) / 2) fsPageAlign64 ∧
      minSplit.toInt / 2 - 4095 ≤ mid.toInt - cursor.toInt ∧ minSplit.toInt / 2 ≤ stop.toInt - mid.toInt := by
  have ha : fsPageAlign64.toInt = 4096 := rfl; have hclt := Int64.toInt_lt cursor; have helt := Int64.toInt_lt stop
  have hsub : (stop - cursor).toInt = stop.toInt - cursor.toInt := toInt_sub_exact (by omega) (by omega)
  let rawMid := cursor + (stop - cursor) / 2
  have hraw : rawMid.toInt = cursor.toInt + (stop.toInt - cursor.toInt) / 2 := rawMid64_exact hc (by omega)
  let mid := alignDown64 rawMid fsPageAlign64
  have hmid : mid.toInt = (rawMid.toInt / 4096) * 4096 := alignDown64_nonneg (by omega)
  have h1 : ¬ (minSplit < fsPageAlign64) := by rw [Int64.lt_iff_toInt_lt, ha]; omega
  have h2 : ¬ (stop - cursor < minSplit) := by rw [Int64.lt_iff_toInt_lt, hsub]; omega
  have h3 : ¬ (mid ≤ cursor) := by rw [Int64.le_iff_toInt_le]; omega
  have h4 : ¬ (mid ≥ stop) := by rw [ge_iff_le, Int64.le_iff_toInt_le]; omega
  refine ⟨mid, ?_, rfl, by omega, by omega⟩
  unfold computeSplitPoint64; simp only [h1, ↓reduceIte, h2]
  change (if (decide ((if mid ≤ cursor then alignUp64 rawMid fsPageAlign64 else mid) ≤ cursor) ||
              decide ((if mid ≤ cursor then alignUp64 rawMid fsPageAlign64 else mid) ≥ stop)) = true
          then none else some (if mid ≤ cursor then alignUp64 rawMid fsPageAlign64 else mid)) = some mid
  simp [h3, h4]

/-! ## 2. Unbounded Ranged-Mode Partition Conservation & Steal Termination (Closes TLC Blind Spot) -/

structure Slice where
  id     : Nat
  start  : Nat
  cursor : Nat
  stop   : Nat
  deriving DecidableEq, Repr

structure RangedState where
  totalSize : Nat
  pending   : Nat → Prop
  active    : List Slice
  submitted : Nat → Prop
  flushed   : Nat → Prop
  durable   : Nat → Prop

def InSpan (p a b : Nat) : Prop := a ≤ p ∧ p < b
def ActiveUncovered (p : Nat) (s : Slice) : Prop := max s.start s.cursor ≤ p ∧ p < s.stop
def DisjSlices (a b : Slice) : Prop := ∀ p, ¬ (InSpan p a.start a.stop ∧ InSpan p b.start b.stop)

structure StateInv (st : RangedState) : Prop where
  pending_bnd   : ∀ p, st.pending p → p < st.totalSize
  flushed_bnd   : ∀ p, st.flushed p → p < st.totalSize
  durable_sub   : ∀ p, st.durable p → st.flushed p
  flushed_sub   : ∀ p, st.flushed p → st.submitted p
  active_bounds : ∀ s ∈ st.active, s.start ≤ s.stop ∧ s.start ≤ s.cursor ∧ s.stop ≤ st.totalSize
  active_disj_p : ∀ s ∈ st.active, ∀ p, InSpan p s.start s.stop → ¬ st.pending p
  active_pair   : st.active.Pairwise DisjSlices
  conservation  : ∀ p, p < st.totalSize → st.flushed p ∨ st.submitted p ∨ st.pending p ∨ (∃ s ∈ st.active, ActiveUncovered p s)

inductive Step : RangedState → RangedState → Prop where
  | popToActive {st : RangedState} {a b id : Nat} (hlt : a < b) (hsub : ∀ p, InSpan p a b → st.pending p) :
      Step st { st with pending := fun p => st.pending p ∧ ¬ InSpan p a b, active := ⟨id, a, a, b⟩ :: st.active }
  | steal {st : RangedState} {pre post : List Slice} {v : Slice} {mid newId : Nat}
      (hact : st.active = pre ++ v :: post) (hlo : max v.start v.cursor < mid) (hhi : mid < v.stop) :
      Step st { st with active := ⟨newId, mid, mid, v.stop⟩ :: (pre ++ { v with stop := mid } :: post) }
  | submitAndAdvance {st : RangedState} {pre post : List Slice} {v : Slice} {take : Nat}
      (hact : st.active = pre ++ v :: post) (htake : 0 < take) (hbnd : v.cursor + take ≤ st.totalSize) :
      Step st { st with active := pre ++ { v with cursor := v.cursor + take } :: post,
                        submitted := fun p => st.submitted p ∨ InSpan p v.cursor (v.cursor + take) }
  | sliceDoneRecycle {st : RangedState} {pre post : List Slice} {v : Slice} (hact : st.active = pre ++ v :: post) :
      Step st { st with active := pre ++ post, pending := fun p => st.pending p ∨ InSpan p (max v.start v.cursor) v.stop }
  | ackFlushed {st : RangedState} {off stop : Nat} (hbnd : stop ≤ st.totalSize) (hsub : ∀ p, InSpan p off stop → st.submitted p) :
      Step st { st with flushed := fun p => st.flushed p ∨ InSpan p off stop }
  | ackDurable {st : RangedState} {cand : Nat → Prop} (hsub : ∀ p, cand p → st.flushed p) :
      Step st { st with durable := cand }

inductive Steps : RangedState → RangedState → Prop where
  | refl (st : RangedState) : Steps st st
  | tail {a b c : RangedState} : Steps a b → Step b c → Steps a c

private theorem disj_symm {a b : Slice} (h : DisjSlices a b) : DisjSlices b a := fun p ⟨h1, h2⟩ => h p ⟨h2, h1⟩
private theorem pairwise_replace {pre post : List Slice} {x y : Slice}
    (hpw : (pre ++ x :: post).Pairwise DisjSlices) (himp : ∀ z, DisjSlices x z → DisjSlices y z) :
    (pre ++ y :: post).Pairwise DisjSlices := by
  rw [List.pairwise_append] at hpw ⊢; rcases hpw with ⟨hpre, hxp, hcross⟩; rw [List.pairwise_cons] at hxp ⊢
  refine ⟨hpre, ⟨fun z hz => himp z (hxp.1 z hz), hxp.2⟩, fun a ha b hb => ?_⟩
  rcases List.mem_cons.mp hb with rfl | hb'; exact disj_symm (himp a (disj_symm (hcross a ha x (by simp)))); exact hcross a ha b (by simp [hb'])
private theorem pairwise_remove {pre post : List Slice} {x : Slice}
    (hpw : (pre ++ x :: post).Pairwise DisjSlices) : (pre ++ post).Pairwise DisjSlices := by
  rw [List.pairwise_append] at hpw ⊢; rcases hpw with ⟨hpre, hxp, hcross⟩; rw [List.pairwise_cons] at hxp
  exact ⟨hpre, hxp.2, fun a ha b hb => hcross a ha b (by simp [hb])⟩

/-- Universal single-step preservation for arbitrary unbounded `totalSize` and arbitrary worker counts. -/
theorem step_preserves_inv {st st' : RangedState} (hinv : StateInv st) (hstep : Step st st') : StateInv st' := by
  cases hstep with
  | popToActive hlt hsub =>
    rename_i a b id
    have hb_le : b ≤ st.totalSize := by have := hinv.pending_bnd (b - 1) (hsub (b - 1) ⟨by omega, by omega⟩); omega
    refine ⟨fun p hp => hinv.pending_bnd p hp.1, hinv.flushed_bnd, hinv.durable_sub, hinv.flushed_sub, ?_, ?_,
      List.pairwise_cons.mpr ⟨fun s hs p ⟨hab, hs'⟩ => hinv.active_disj_p s hs p hs' (hsub p hab), hinv.active_pair⟩, fun p hp => ?_⟩
    · intro s hs; rcases List.mem_cons.mp hs with rfl | hs'; (dsimp only; exact ⟨by omega, Nat.le_refl _, hb_le⟩); exact hinv.active_bounds s hs'
    · intro s hs p hp hpend; rcases List.mem_cons.mp hs with rfl | hs'; exact hpend.2 hp; exact hinv.active_disj_p s hs' p hp hpend.1
    · rcases hinv.conservation p hp with hf | hs | hpend | ⟨s, hsm, hsu⟩
      · exact Or.inl hf
      · exact Or.inr (Or.inl hs)
      · by_cases hin : InSpan p a b
        · exact Or.inr (Or.inr (Or.inr ⟨⟨id, a, a, b⟩, List.mem_cons_self, by unfold ActiveUncovered InSpan at *; simp only; omega⟩))
        · exact Or.inr (Or.inr (Or.inl ⟨hpend, hin⟩))
      · exact Or.inr (Or.inr (Or.inr ⟨s, List.mem_cons_of_mem _ hsm, hsu⟩))
  | steal hact hlo hhi =>
    rename_i pre post v mid newId
    have hv_mem : v ∈ st.active := by rw [hact]; simp
    have hv_bnd := hinv.active_bounds v hv_mem; have hpw := hinv.active_pair; rw [hact] at hpw
    have hpw_s := pairwise_replace hpw (y := { v with stop := mid }) (fun z hz p ⟨hv', hz'⟩ => hz p ⟨by unfold InSpan at *; simp only at hv' ⊢; omega, hz'⟩)
    refine ⟨hinv.pending_bnd, hinv.flushed_bnd, hinv.durable_sub, hinv.flushed_sub, ?_, ?_, ?_, fun p hp => ?_⟩
    · intro s hs; rcases List.mem_cons.mp hs with rfl | hs'
      · dsimp only; exact ⟨by omega, Nat.le_refl _, hv_bnd.2.2⟩
      · simp only [List.mem_append, List.mem_cons] at hs'
        rcases hs' with h1 | rfl | h2; exact hinv.active_bounds s (by rw [hact]; simp [h1]); (dsimp only; exact ⟨by omega, hv_bnd.2.1, by omega⟩); exact hinv.active_bounds s (by rw [hact]; simp [h2])
    · intro s hs p hp; rcases List.mem_cons.mp hs with rfl | hs'
      · exact hinv.active_disj_p v hv_mem p (by unfold InSpan at *; simp only at hp ⊢; omega)
      · simp only [List.mem_append, List.mem_cons] at hs'
        rcases hs' with h1 | rfl | h2; exact hinv.active_disj_p s (by rw [hact]; simp [h1]) p hp
        · exact hinv.active_disj_p v hv_mem p (by unfold InSpan at *; simp only at hp ⊢; omega)
        · exact hinv.active_disj_p s (by rw [hact]; simp [h2]) p hp
    · refine List.pairwise_cons.mpr ⟨fun b hb p ⟨hth, hbp⟩ => ?_, hpw_s⟩
      simp only [List.mem_append, List.mem_cons] at hb
      rcases hb with h1 | rfl | h2
      · rw [List.pairwise_append] at hpw; exact hpw.2.2 b h1 v (by simp) p ⟨hbp, by unfold InSpan at *; simp only at hth ⊢; omega⟩
      · unfold InSpan at hth hbp; simp only at hth hbp; omega
      · rw [List.pairwise_append] at hpw; rw [List.pairwise_cons] at hpw; exact hpw.2.1.1 b h2 p ⟨by unfold InSpan at *; simp only at hth ⊢; omega, hbp⟩
    · rcases hinv.conservation p hp with hf | hs | hpend | ⟨s, hsm, hsu⟩; exact Or.inl hf; exact Or.inr (Or.inl hs); exact Or.inr (Or.inr (Or.inl hpend))
      rw [hact] at hsm; simp only [List.mem_append, List.mem_cons] at hsm
      rcases hsm with h1 | hEq | h2; exact Or.inr (Or.inr (Or.inr ⟨s, by simp [h1], hsu⟩))
      · rw [hEq] at hsu; by_cases hpm : p < mid
        · exact Or.inr (Or.inr (Or.inr ⟨{ v with stop := mid }, by simp, by unfold ActiveUncovered at *; simp only; omega⟩))
        · exact Or.inr (Or.inr (Or.inr ⟨⟨newId, mid, mid, v.stop⟩, List.mem_cons_self, by unfold ActiveUncovered at *; simp only; omega⟩))
      · exact Or.inr (Or.inr (Or.inr ⟨s, by simp [h2], hsu⟩))
  | submitAndAdvance hact htake hbnd =>
    rename_i pre post v take
    have hv_mem : v ∈ st.active := by rw [hact]; simp
    have hv_bnd := hinv.active_bounds v hv_mem; have hpw := hinv.active_pair; rw [hact] at hpw
    refine ⟨hinv.pending_bnd, hinv.flushed_bnd, hinv.durable_sub, fun p hp => Or.inl (hinv.flushed_sub p hp), ?_, ?_, pairwise_replace hpw (fun _ h => h), fun p hp => ?_⟩
    · intro s hs; simp only [List.mem_append, List.mem_cons] at hs
      rcases hs with h1 | rfl | h2; exact hinv.active_bounds s (by rw [hact]; simp [h1]); (dsimp only; exact ⟨hv_bnd.1, by omega, hv_bnd.2.2⟩); exact hinv.active_bounds s (by rw [hact]; simp [h2])
    · intro s hs p hp; simp only [List.mem_append, List.mem_cons] at hs
      rcases hs with h1 | rfl | h2; exact hinv.active_disj_p s (by rw [hact]; simp [h1]) p hp; exact hinv.active_disj_p v hv_mem p hp; exact hinv.active_disj_p s (by rw [hact]; simp [h2]) p hp
    · rcases hinv.conservation p hp with hf | hs | hpend | ⟨s, hsm, hsu⟩; exact Or.inl hf; exact Or.inr (Or.inl (Or.inl hs)); exact Or.inr (Or.inr (Or.inl hpend))
      rw [hact] at hsm; simp only [List.mem_append, List.mem_cons] at hsm
      rcases hsm with h1 | hEq | h2; exact Or.inr (Or.inr (Or.inr ⟨s, by simp [h1], hsu⟩))
      · rw [hEq] at hsu; by_cases hlt : p < v.cursor + take
        · exact Or.inr (Or.inl (Or.inr ⟨by unfold ActiveUncovered at hsu; omega, hlt⟩))
        · exact Or.inr (Or.inr (Or.inr ⟨{ v with cursor := v.cursor + take }, by simp, by unfold ActiveUncovered at *; simp only; omega⟩))
      · exact Or.inr (Or.inr (Or.inr ⟨s, by simp [h2], hsu⟩))
  | sliceDoneRecycle hact =>
    rename_i pre post v
    have hv_mem : v ∈ st.active := by rw [hact]; simp
    have hv_bnd := hinv.active_bounds v hv_mem; have hpw := hinv.active_pair; rw [hact] at hpw
    refine ⟨fun p hp => by rcases hp with ho | hn; exact hinv.pending_bnd p ho; (dsimp only; unfold InSpan at hn; omega),
      hinv.flushed_bnd, hinv.durable_sub, hinv.flushed_sub, ?_, ?_, pairwise_remove hpw, fun p hp => ?_⟩
    · intro s hs; simp only [List.mem_append] at hs
      rcases hs with h1 | h2; exact hinv.active_bounds s (by rw [hact]; simp [h1]); exact hinv.active_bounds s (by rw [hact]; simp [h2])
    · intro s hs p hp hpend; rcases hpend with hp_old | hp_v
      · simp only [List.mem_append] at hs
        rcases hs with h1 | h2; exact hinv.active_disj_p s (by rw [hact]; simp [h1]) p hp hp_old; exact hinv.active_disj_p s (by rw [hact]; simp [h2]) p hp hp_old
      · simp only [List.mem_append] at hs; rw [List.pairwise_append] at hpw; rw [List.pairwise_cons] at hpw
        have hp_v' : InSpan p v.start v.stop := by unfold InSpan at *; omega
        rcases hs with h1 | h2; exact hpw.2.2 s h1 v (by simp) p ⟨hp, hp_v'⟩; exact hpw.2.1.1 s h2 p ⟨hp_v', hp⟩
    · rcases hinv.conservation p hp with hf | hs | hpend | ⟨s, hsm, hsu⟩; exact Or.inl hf; exact Or.inr (Or.inl hs); exact Or.inr (Or.inr (Or.inl (Or.inl hpend)))
      rw [hact] at hsm; simp only [List.mem_append, List.mem_cons] at hsm
      rcases hsm with h1 | hEq | h2; exact Or.inr (Or.inr (Or.inr ⟨s, by simp [h1], hsu⟩)); (rw [hEq] at hsu; exact Or.inr (Or.inr (Or.inl (Or.inr hsu)))); exact Or.inr (Or.inr (Or.inr ⟨s, by simp [h2], hsu⟩))
  | ackFlushed hbnd hsub =>
    refine ⟨hinv.pending_bnd, fun p hp => by rcases hp with ho | hn; exact hinv.flushed_bnd p ho; (dsimp only; unfold InSpan at hn; omega),
      fun p hp => Or.inl (hinv.durable_sub p hp), fun p hp => by rcases hp with ho | hn; exact hinv.flushed_sub p ho; exact hsub p hn,
      hinv.active_bounds, hinv.active_disj_p, hinv.active_pair, fun p hp => ?_⟩
    rcases hinv.conservation p hp with hf | hs | hpend | hact; exact Or.inl (Or.inl hf); exact Or.inr (Or.inl hs); exact Or.inr (Or.inr (Or.inl hpend)); exact Or.inr (Or.inr (Or.inr hact))
  | ackDurable hsub => exact ⟨hinv.pending_bnd, hinv.flushed_bnd, hsub, hinv.flushed_sub, hinv.active_bounds, hinv.active_disj_p, hinv.active_pair, hinv.conservation⟩

theorem trace_preserves_inv {s₀ sₙ : RangedState} (hinv : StateInv s₀) (ht : Steps s₀ sₙ) : StateInv sₙ := by
  induction ht with | refl => exact hinv | tail _ hstep ih => exact step_preserves_inv ih hstep

def internalPageBoundaries (c e : Nat) : Nat := if c + 1 < e then (e - 1) / 4096 - c / 4096 else 0
def stealPotential : List Slice → Nat | [] => 0 | s :: rest => internalPageBoundaries (max s.start s.cursor) s.stop + stealPotential rest

theorem stealPotential_strict_decrease (pre post : List Slice) (v : Slice) (mid newId : Nat)
    (hlo : max v.start v.cursor < mid) (hhi : mid < v.stop) (halign : mid % 4096 = 0) :
    stealPotential (⟨newId, mid, mid, v.stop⟩ :: (pre ++ { v with stop := mid } :: post)) + 1 = stealPotential (pre ++ v :: post) := by
  have hsum : ∀ xs ys : List Slice, stealPotential (xs ++ ys) = stealPotential xs + stealPotential ys := by
    intro xs ys; induction xs with | nil => simp [stealPotential] | cons a t ih => simp [stealPotential, ih, Nat.add_assoc]
  have hdec : internalPageBoundaries (max v.start v.cursor) mid + internalPageBoundaries mid v.stop + 1 = internalPageBoundaries (max v.start v.cursor) v.stop := by
    unfold internalPageBoundaries; have h1 : (mid - 1) / 4096 + 1 = mid / 4096 := by omega
    have h2 : max v.start v.cursor / 4096 ≤ (mid - 1) / 4096 := Nat.div_le_div_right (by omega)
    have h3 : mid / 4096 ≤ (v.stop - 1) / 4096 := Nat.div_le_div_right (by omega); split <;> split <;> split <;> omega
  simp only [stealPotential, hsum, Nat.max_self]; omega

/-! ## 3. Pre-Fix Falsifications & Post-Fix Universal Theorems (`RS-04`, `G5`, `RS-03`, `RS-02`/`G3`) -/

def concurrencyTargetPre (split maxConn cap : Nat) : Nat := let t := max (max split maxConn) 1; if cap > 0 && t > cap then cap else t
def concurrencyTargetFixed (split maxConn cap : Nat) : Nat := let t := max (min split maxConn) 1; if cap > 0 && t > cap then cap else t
theorem prefix_rs04_concurrency_max_violates_caps : concurrencyTargetPre 1 16 128 = 16 ∧ concurrencyTargetPre 16 1 128 = 16 := by decide
theorem fix_rs04_concurrency_respects_caps (split maxConn cap : Nat) (hs : 0 < split) (hm : 0 < maxConn) (hc : 0 < cap) :
    let r := concurrencyTargetFixed split maxConn cap; 1 ≤ r ∧ r ≤ split ∧ r ≤ maxConn ∧ r ≤ cap := by
  unfold concurrencyTargetFixed; dsimp only; split
  · rename_i h; simp only [Bool.and_eq_true, decide_eq_true_eq, gt_iff_lt] at h; omega
  · rename_i h; simp only [Bool.and_eq_true, decide_eq_true_eq, gt_iff_lt, not_and] at h; omega

def ackFlushedRangePre (total offset length : Int64) : Option (Int64 × Int64) :=
  let end0 := offset + length
  if total ≥ 0 then if offset ≥ total then none else let end1 := if end0 > total then total else end0; if end1 ≤ offset then none else some (offset, end1)
  else if end0 ≤ offset then none else some (offset, end0)
def ackFlushedRangeFixed (total offset length : Int64) : Option (Int64 × Int64) :=
  if offset < 0 || length ≤ 0 then none
  else if total ≥ 0 then if offset ≥ total then none else some (offset, if length > total - offset then total else offset + length)
  else if length > Int64.maxValue - offset then none else some (offset, offset + length)

theorem prefix_g5_ackFlushed_int64_overflow_drops_ack :
    let total : Int64 := Int64.maxValue; let off : Int64 := Int64.maxValue - 100; let len : Int64 := 200
    ackFlushedRangePre total off len = none ∧ ackFlushedRangeFixed total off len = some (off, total) := by decide
theorem fix_g5_ackFlushed_exact (total offset length : Int64)
    (hoff : 0 ≤ offset.toInt) (hlt : offset.toInt < total.toInt) (hlen : 0 < length.toInt) :
    ∃ e, ackFlushedRangeFixed total offset length = some (offset, e) ∧ e.toInt = min (offset.toInt + length.toInt) total.toInt := by
  have htlt := Int64.toInt_lt total; have hllt := Int64.toInt_lt length
  have hmax : (total - offset).toInt = total.toInt - offset.toInt := toInt_sub_exact (by omega) (by omega)
  have h1 : ¬ (offset < 0) := by rw [Int64.lt_iff_toInt_lt, Int64.toInt_zero]; omega
  have h2 : ¬ (length ≤ 0) := by rw [Int64.le_iff_toInt_le, Int64.toInt_zero]; omega
  have h3 : total ≥ 0 := by rw [ge_iff_le, Int64.le_iff_toInt_le, Int64.toInt_zero]; omega
  have h4 : ¬ (offset ≥ total) := by rw [ge_iff_le, Int64.le_iff_toInt_le]; omega
  unfold ackFlushedRangeFixed; simp only [h1, h2, Bool.or_self, decide_false, Bool.false_eq_true, ↓reduceIte, h3, h4]
  split
  · rename_i hgt; rw [gt_iff_lt, Int64.lt_iff_toInt_lt, hmax] at hgt; exact ⟨total, rfl, by omega⟩
  · rename_i hle; rw [gt_iff_lt, Int64.lt_iff_toInt_lt, hmax] at hle; exact ⟨offset + length, rfl, by rw [toInt_add_exact (by omega) (by omega)]; omega⟩

def inspectPartPre (segsEmpty : Bool) (maxSegEnd partSize : Int) : Bool × Int :=
  if segsEmpty || partSize < maxSegEnd then (true, 0) else (false, partSize)
def inspectPartFixed (segsEmpty : Bool) (contentLength maxSegEnd partSize : Int) : Bool × Int :=
  if segsEmpty || partSize < maxSegEnd || (contentLength ≥ 0 && partSize > contentLength) then (true, 0) else (false, partSize)
theorem prefix_rs03_oversized_part_corrupts_output :
    let (wiped, kept) := inspectPartPre false 50 500; wiped = false ∧ max kept 100 = 500 ∧ max kept 100 ≠ 100 := by decide
theorem fix_rs03_inspectPart_exact_final_size (segsEmpty : Bool) (contentLength maxSegEnd partSize : Int) (hcl : 0 < contentLength) :
    max (inspectPartFixed segsEmpty contentLength maxSegEnd partSize).2 contentLength = contentLength := by
  unfold inspectPartFixed; split
  · dsimp only; omega
  · rename_i h; simp only [Bool.or_eq_true, decide_eq_true_eq, Bool.and_eq_true, ge_iff_le, gt_iff_lt, not_or, not_and] at h; have := h.2 (by omega); dsimp only; omega

abbrev IRange := Int × Int
def segsCovered : List IRange → Int | [] => 0 | r :: rs => (r.2 - r.1) + segsCovered rs
def segsContains (rs : List IRange) (s e : Int) : Bool := rs.any (fun r => r.1 ≤ s && e ≤ r.2)
abbrev TaskProg := Int × Int × List IRange -- `(totalLength, completedLength, segments)`
def TaskProgressValid (p : TaskProg) : Prop :=
  (-1 : Int) ≤ p.1 ∧ 0 ≤ p.2.1 ∧ (0 ≤ p.1 → p.2.1 ≤ p.1) ∧ (0 ≤ p.1 → ∀ r ∈ p.2.2, r.2 ≤ p.1)
def CompletionIntegrity (p : TaskProg) (diskSize : Int) : Prop :=
  TaskProgressValid p ∧ 0 ≤ p.1 ∧ p.2.1 = p.1 ∧ segsCovered p.2.2 = p.1 ∧ diskSize = p.1
inductive CompOutcome where | completed | errFlushIncomplete deriving DecidableEq, Repr
abbrev UnknownSess := List IRange × Int × Int -- `(flushed, streamEOFSize, diskSize)`

def verifyUnknownPre (s : UnknownSess) : CompOutcome × TaskProg :=
  let ok := s.2.1 == 0 || (segsCovered s.1 == s.2.1 && segsContains s.1 0 s.2.1)
  let tot := if ok then s.2.1 else (-1 : Int); let cov := segsCovered s.1
  (if ok then .completed else .errFlushIncomplete, (tot, if tot ≥ 0 && cov > tot then tot else cov, s.1))
def verifyUnknownFixed (s : UnknownSess) : CompOutcome × TaskProg :=
  let ok := (s.2.1 == 0 && s.1.isEmpty && s.2.2 == 0) ||
            (s.2.1 > 0 && segsCovered s.1 == s.2.1 && segsContains s.1 0 s.2.1 && s.2.2 == s.2.1)
  if ok then (.completed, (s.2.1, s.2.1, s.1)) else (.errFlushIncomplete, (-1, segsCovered s.1, s.1))

theorem prefix_rs02_unknownLen_zero_eof_corrupts_completion :
    let res := verifyUnknownPre ([(0, 400)], 0, 400)
    res.1 = .completed ∧ res.2 = (0, 0, [(0, 400)]) ∧ ¬ TaskProgressValid res.2 := by
  refine ⟨by decide, by decide, fun hv => ?_⟩
  have h400 : (400 : Int) ≤ 0 := hv.2.2.2 (by decide) (0, 400) (by decide); omega
theorem prefix_g3_unknownLen_shorter_eof_stitched_durable :
    let res := verifyUnknownPre ([(0, 4096)], 2048, 4096); res.1 = .errFlushIncomplete ∧ res.2.2.2 = [(0, 4096)] := by decide
theorem fix_rs02_g3_verifyCompletion_sound (s : UnknownSess)
    (hcanon : ∀ L > 0, segsCovered s.1 = L → segsContains s.1 0 L = true → s.1 = [(0, L)])
    (hcomp : (verifyUnknownFixed s).1 = .completed) : CompletionIntegrity (verifyUnknownFixed s).2 s.2.2 := by
  unfold verifyUnknownFixed at hcomp ⊢; dsimp only at hcomp ⊢; split at hcomp
  · rename_i hok; simp only [hok, ↓reduceIte]
    simp only [Bool.or_eq_true, Bool.and_eq_true, beq_iff_eq, List.isEmpty_iff, decide_eq_true_eq] at hok
    rcases hok with ⟨⟨h0, hnil⟩, hdisk⟩ | ⟨⟨⟨hgt, hcov⟩, hcont⟩, hdisk⟩
    · simp [CompletionIntegrity, TaskProgressValid, h0, hnil, hdisk, segsCovered]
    · have hfl := hcanon s.2.1 hgt hcov hcont; simp [CompletionIntegrity, TaskProgressValid, hfl, hdisk, segsCovered]; omega
  · cases hcomp

#print axioms prefix_alignUp64_overflow_witness
#print axioms computeSplitPoint64_sound
#print axioms computeSplitPoint64_ge_two_pages_complete
#print axioms step_preserves_inv
#print axioms trace_preserves_inv
#print axioms stealPotential_strict_decrease
#print axioms prefix_rs04_concurrency_max_violates_caps
#print axioms fix_rs04_concurrency_respects_caps
#print axioms prefix_g5_ackFlushed_int64_overflow_drops_ack
#print axioms fix_g5_ackFlushed_exact
#print axioms prefix_rs03_oversized_part_corrupts_output
#print axioms fix_rs03_inspectPart_exact_final_size
#print axioms prefix_rs02_unknownLen_zero_eof_corrupts_completion
#print axioms prefix_g3_unknownLen_shorter_eof_stitched_durable
#print axioms fix_rs02_g3_verifyCompletion_sound

end RangeStealSlice
