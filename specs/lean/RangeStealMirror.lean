/-!
# RangeStealMirror: Mirror Pool Algebra, Backoff Bounds, Probe Symmetry & HTTP Range Safety

Pure-stdlib Lean 4 formal specification (L0) for `core/internal/rangesteal` & HTTP range boundary:
- `mirror.go` (`recordMirrorFailure`, `recordEvictionPenalty`, `computeBackoff`, `selectForWorker`, `mirrorBetter`)
- `mirror_probe.go` (`validateDynamicMirrorProbe`, straggler-grace cancellation)
- `worker.go` (`probeOneRound`, `probeMirrorsWithRetry`, `selectPrimaryProbeSlot`, `validateMirrorCompatibility`)
- `internal/host/engine/http/fetch.go` (`parseContentRange`, `wrapPartialContentBody`, `buildFetchRangeRequest`)
-/

namespace RangeStealMirror

/-! ## 1. `RS-01`: Dead Mirror `lastErr` Immutability & Retry-Budget Conservation (`mirror.go`) -/

inductive ErrClass where
  | none | linkExpired | fatalRemote | sourceChanged | unsupportedRange | transientRemote | invalidArgument | fetcherClosed
  deriving DecidableEq, Repr

structure MirrorFailState where
  expired         : Bool
  fatal           : Bool
  lastErr         : ErrClass
  consecutiveErrs : Nat
  deriving DecidableEq, Repr

def isPermPoolFixed : ErrClass → Bool
  | .linkExpired | .fatalRemote | .sourceChanged | .unsupportedRange | .invalidArgument | .fetcherClosed => true | _ => false
def isPermProbeFixed : ErrClass → Bool
  | .linkExpired | .fatalRemote | .sourceChanged | .unsupportedRange | .invalidArgument | .fetcherClosed => true | _ => false
def recordFailurePre (m : MirrorFailState) (tries : Nat) (e : ErrClass) (countSess : Bool) : MirrorFailState × Nat :=
  let m1 := { m with lastErr := e, consecutiveErrs := m.consecutiveErrs + 1 }
  match e with
  | .linkExpired => ({ m1 with expired := true }, tries)
  | .fatalRemote | .sourceChanged | .unsupportedRange => ({ m1 with fatal := true }, tries)
  | _ => (m1, if countSess then tries + 1 else tries)
def recordEvictionPre (m : MirrorFailState) (tries : Nat) (e : ErrClass) (countSess : Bool) : MirrorFailState × Nat :=
  ({ m with lastErr := e, consecutiveErrs := m.consecutiveErrs + 1 }, if countSess then tries + 1 else tries)
def recordFailureFixed (m : MirrorFailState) (tries : Nat) (e : ErrClass) (countSess : Bool) : MirrorFailState × Nat :=
  if m.expired || m.fatal then (m, tries)
  else
    let m1 := { m with lastErr := e, consecutiveErrs := m.consecutiveErrs + 1 }
    if e == .linkExpired then ({ m1 with expired := true }, tries)
    else if isPermPoolFixed e then ({ m1 with fatal := true }, tries) else (m1, if countSess then tries + 1 else tries)
def recordEvictionFixed (m : MirrorFailState) (tries : Nat) (e : ErrClass) (countSess : Bool) : MirrorFailState × Nat :=
  if m.expired || m.fatal then (m, tries) else ({ m with lastErr := e, consecutiveErrs := m.consecutiveErrs + 1 }, if countSess then tries + 1 else tries)

theorem prefix_rs01_dead_mirror_lastErr_overwritten_and_budget_burned :
    let mExp : MirrorFailState := ⟨true, false, .linkExpired, 1⟩
    let (mF, tF) := recordFailurePre mExp 0 .transientRemote true
    let (mE, tE) := recordEvictionPre mExp 0 .transientRemote true
    mF.lastErr = .transientRemote ∧ tF = 1 ∧ mE.lastErr = .transientRemote ∧ tE = 1 := by decide

theorem fix_rs01_dead_mirror_immutable (m : MirrorFailState) (tries : Nat) (e : ErrClass) (countSess : Bool)
    (hdead : m.expired = true ∨ m.fatal = true) :
    recordFailureFixed m tries e countSess = (m, tries) ∧ recordEvictionFixed m tries e countSess = (m, tries) := by
  have hd : (m.expired || m.fatal) = true := by rcases hdead with h | h <;> simp [h]
  simp [recordFailureFixed, recordEvictionFixed, hd]

/-! ## 2. `RS-09`: Fixed-Width `Int64` Backoff, Capped `Retry-After` & Shift Safety (`mirror.go`) -/

def minBackoffNs    : Int64 := 10_000_000       -- 10ms
def maxBackoffFloor : Int64 := 60_000_000_000   -- 60s
def maxRetryWaitCap : Int64 := 600_000_000_000  -- 600s (`option.MaxRetryWait`)

def computeBackoffPre (base attempt retryAfter : Int64) : Int64 :=
  let b := if base ≤ 0 then minBackoffNs else base
  let b0 := b <<< (max (min (attempt - 1) 4) 0)
  let capDur := max (b <<< 4) maxBackoffFloor
  let b1 := if b0 > capDur || b0 ≤ 0 then capDur else b0
  if retryAfter > b1 then retryAfter else b1

def shiftMul (attempt : Int64) : Int64 :=
  if attempt ≤ 1 then 1 else if attempt ≤ 2 then 2 else if attempt ≤ 3 then 4 else if attempt ≤ 4 then 8 else 16

def computeBackoffFixed (base attempt retryAfter : Int64) : Int64 :=
  let b := if base ≤ 0 then minBackoffNs else if base > maxRetryWaitCap then maxRetryWaitCap else base
  let capDur := max (min (b * 16) maxRetryWaitCap) maxBackoffFloor
  max (min (b * shiftMul attempt) capDur) (min retryAfter maxRetryWaitCap)

theorem prefix_rs09_retry_after_dos_and_shift_wrap :
    computeBackoffPre 5_000_000_000 1 Int64.maxValue = Int64.maxValue ∧
    computeBackoffPre (((1 : Int64) <<< 60) + (1 : Int64)) 5 0 = 16 := by decide

private theorem toInt_mul_bounded {a b : Int64} (ha0 : 0 ≤ a.toInt) (ha1 : a.toInt ≤ 600_000_000_000)
    (hb0 : 0 ≤ b.toInt) (hb1 : b.toInt ≤ 16) : (a * b).toInt = a.toInt * b.toInt := by
  have h0 : 0 ≤ a.toInt * b.toInt := Int.mul_nonneg ha0 hb0
  have h1 : a.toInt * b.toInt ≤ 600_000_000_000 * 16 := Int.mul_le_mul ha1 hb1 hb0 (by omega)
  rw [Int64.toInt_mul]; exact Int.bmod_eq_of_le (m := 2 ^ 64) (by omega) (by omega)

private theorem shiftMul_cases (x : Int64) :
    (x.toInt ≤ 1 ∧ (shiftMul x).toInt = 1) ∨ (x.toInt = 2 ∧ (shiftMul x).toInt = 2) ∨
    (x.toInt = 3 ∧ (shiftMul x).toInt = 4) ∨ (x.toInt = 4 ∧ (shiftMul x).toInt = 8) ∨
    (5 ≤ x.toInt ∧ (shiftMul x).toInt = 16) := by
  have h1 : (1 : Int64).toInt = 1 := rfl; have h2 : (2 : Int64).toInt = 2 := rfl
  have h3 : (3 : Int64).toInt = 3 := rfl; have h4 : (4 : Int64).toInt = 4 := rfl
  unfold shiftMul
  split; (rename_i h; rw [Int64.le_iff_toInt_le] at h; exact Or.inl ⟨by omega, rfl⟩)
  rename_i h; rw [Int64.le_iff_toInt_le] at h
  split; (rename_i g; rw [Int64.le_iff_toInt_le] at g; exact Or.inr (Or.inl ⟨by omega, rfl⟩))
  rename_i g; rw [Int64.le_iff_toInt_le] at g
  split; (rename_i f; rw [Int64.le_iff_toInt_le] at f; exact Or.inr (Or.inr (Or.inl ⟨by omega, rfl⟩)))
  rename_i f; rw [Int64.le_iff_toInt_le] at f
  split; (rename_i k; rw [Int64.le_iff_toInt_le] at k; exact Or.inr (Or.inr (Or.inr (Or.inl ⟨by omega, rfl⟩))))
  rename_i k; rw [Int64.le_iff_toInt_le] at k; exact Or.inr (Or.inr (Or.inr (Or.inr ⟨by omega, rfl⟩)))
private theorem shiftMul_spec (a : Int64) : 1 ≤ (shiftMul a).toInt ∧ (shiftMul a).toInt ≤ 16 := by
  rcases shiftMul_cases a with ⟨_, h⟩ | ⟨_, h⟩ | ⟨_, h⟩ | ⟨_, h⟩ | ⟨_, h⟩ <;> omega
private theorem shiftMul_mono {a₁ a₂ : Int64} (hle : a₁.toInt ≤ a₂.toInt) : (shiftMul a₁).toInt ≤ (shiftMul a₂).toInt := by
  rcases shiftMul_cases a₁ with ⟨_, h⟩ | ⟨_, h⟩ | ⟨_, h⟩ | ⟨_, h⟩ | ⟨_, h⟩ <;>
  rcases shiftMul_cases a₂ with ⟨_, g⟩ | ⟨_, g⟩ | ⟨_, g⟩ | ⟨_, g⟩ | ⟨_, g⟩ <;> omega

theorem fix_rs09_backoff_bounded_and_mono (base a₁ a₂ retryAfter : Int64) (hle : a₁.toInt ≤ a₂.toInt) :
    0 < (computeBackoffFixed base a₁ retryAfter).toInt ∧
    (computeBackoffFixed base a₁ retryAfter).toInt ≤ maxRetryWaitCap.toInt ∧
    (computeBackoffFixed base a₁ retryAfter).toInt ≤ (computeBackoffFixed base a₂ retryAfter).toInt := by
  have hmin : minBackoffNs.toInt = 10_000_000 := rfl; have hflr : maxBackoffFloor.toInt = 60_000_000_000 := rfl
  have hcap : maxRetryWaitCap.toInt = 600_000_000_000 := rfl; have h16 : (16 : Int64).toInt = 16 := rfl
  let b := if base ≤ 0 then minBackoffNs else if base > maxRetryWaitCap then maxRetryWaitCap else base
  have hb_rng : 1 ≤ b.toInt ∧ b.toInt ≤ 600_000_000_000 := by
    dsimp only [b]; split; omega; rename_i hpos; split; omega
    rename_i hle_c; rw [Int64.le_iff_toInt_le, Int64.toInt_zero] at hpos; rw [gt_iff_lt, Int64.lt_iff_toInt_lt, hcap] at hle_c; omega
  have hs1 := shiftMul_spec a₁; have hs2 := shiftMul_spec a₂
  have hm1 : (b * shiftMul a₁).toInt = b.toInt * (shiftMul a₁).toInt := toInt_mul_bounded (by omega) hb_rng.2 (by omega) hs1.2
  have hm2 : (b * shiftMul a₂).toInt = b.toInt * (shiftMul a₂).toInt := toInt_mul_bounded (by omega) hb_rng.2 (by omega) hs2.2
  have hm16 : (b * 16).toInt = b.toInt * 16 := toInt_mul_bounded (by omega) hb_rng.2 (by omega) (by omega)
  have hmul_le : b.toInt * (shiftMul a₁).toInt ≤ b.toInt * (shiftMul a₂).toInt := Int.mul_le_mul_of_nonneg_left (shiftMul_mono hle) (by omega)
  have hmul_lo : 1 ≤ b.toInt * (shiftMul a₁).toInt := by have := Int.mul_le_mul hb_rng.1 hs1.1 (by omega) (by omega); omega
  have hmax_toInt : ∀ x y : Int64, (max x y).toInt = max x.toInt y.toInt := fun x y => by simp only [max, Int64.le_iff_toInt_le]; split <;> omega
  have hmin_toInt : ∀ x y : Int64, (min x y).toInt = min x.toInt y.toInt := fun x y => by simp only [min, Int64.le_iff_toInt_le]; split <;> omega
  let capDur := max (min (b * 16) maxRetryWaitCap) maxBackoffFloor
  have hcapD : capDur.toInt = max (min (b.toInt * 16) 600_000_000_000) 60_000_000_000 := by
    dsimp only [capDur]; rw [hmax_toInt, hmin_toInt, hm16, hcap, hflr]
  unfold computeBackoffFixed
  change 0 < (max (min (b * shiftMul a₁) capDur) (min retryAfter maxRetryWaitCap)).toInt ∧
         (max (min (b * shiftMul a₁) capDur) (min retryAfter maxRetryWaitCap)).toInt ≤ maxRetryWaitCap.toInt ∧
         (max (min (b * shiftMul a₁) capDur) (min retryAfter maxRetryWaitCap)).toInt ≤
         (max (min (b * shiftMul a₂) capDur) (min retryAfter maxRetryWaitCap)).toInt
  simp only [hmax_toInt, hmin_toInt, hm1, hm2, hcap]; omega

/-! ## 3. `RS-10` Straggler-Grace Failover, Comparator Order & Exhausted-Pool Termination -/

structure MirrorEntry where
  probed          : Bool
  probing         : Bool
  expired         : Bool
  fatal           : Bool
  consecutiveErrs : Nat
  inFlight        : Nat
  ewmaRate        : Nat
  bytesObserved   : Nat
  probeRTTMs      : Nat
  penalizedUntil  : Int
  deriving DecidableEq, Repr

abbrev RatPos := Nat × Nat
def ratGt (a b : RatPos) : Bool := a.1 * b.2 > b.1 * a.2
def ratEq (a b : RatPos) : Bool := a.1 * b.2 == b.1 * a.2
def effRTTMs (m : MirrorEntry) : Nat := if m.probed then max m.probeRTTMs 1 else 50
def mirrorHealthScore (m : MirrorEntry) : RatPos :=
  let d := m.inFlight + 1
  if m.ewmaRate > 0 then (m.ewmaRate, d) else if m.inFlight > 0 then (if m.bytesObserved > 0 then 2 else 1, d) else (65536000, effRTTMs m * d)
def mirrorBetter (cand cur : MirrorEntry) : Bool :=
  if cand.consecutiveErrs != cur.consecutiveErrs then cand.consecutiveErrs < cur.consecutiveErrs
  else let cs := mirrorHealthScore cand; let bs := mirrorHealthScore cur; if !ratEq cs bs then ratGt cs bs else cand.inFlight < cur.inFlight

theorem mirrorHealthScore_den_pos (m : MirrorEntry) : 0 < (mirrorHealthScore m).2 := by
  unfold mirrorHealthScore effRTTMs; split; exact Nat.succ_pos _; split; exact Nat.succ_pos _; exact Nat.mul_pos (by split <;> omega) (Nat.succ_pos _)

theorem fix_g6_blackhole_no_inversion (m1 m2 : MirrorEntry)
    (herr : m1.consecutiveErrs = m2.consecutiveErrs) (hinf : m1.inFlight = m2.inFlight) (hpos : 0 < m1.inFlight)
    (he1 : m1.ewmaRate = 0) (he2 : m2.ewmaRate = 0) (hb : m2.bytesObserved ≤ m1.bytesObserved) :
    mirrorBetter m2 m1 = false := by
  unfold mirrorBetter mirrorHealthScore ratEq ratGt
  have hpos2 : 0 < m2.inFlight := by omega
  simp only [herr, hinf, he1, he2, hpos2, bne_self_eq_false, Bool.false_eq_true, gt_iff_lt, Nat.not_lt_zero, ↓reduceIte]
  by_cases hb1 : 0 < m1.bytesObserved <;> by_cases hb2 : 0 < m2.bytesObserved <;> simp [hb1, hb2] <;> omega

theorem mirrorBetter_irrefl (m : MirrorEntry) : mirrorBetter m m = false := by unfold mirrorBetter ratEq; simp

theorem mirrorBetter_asymm (a b : MirrorEntry) : mirrorBetter a b = true → mirrorBetter b a = false := by
  unfold mirrorBetter ratEq ratGt
  by_cases h1 : a.consecutiveErrs = b.consecutiveErrs
  · simp only [h1, bne_self_eq_false, Bool.false_eq_true, ↓reduceIte]
    by_cases h2 : (mirrorHealthScore a).1 * (mirrorHealthScore b).2 = (mirrorHealthScore b).1 * (mirrorHealthScore a).2
    · have ha : ((mirrorHealthScore a).1 * (mirrorHealthScore b).2 == (mirrorHealthScore b).1 * (mirrorHealthScore a).2) = true := beq_iff_eq.mpr h2
      have hb : ((mirrorHealthScore b).1 * (mirrorHealthScore a).2 == (mirrorHealthScore a).1 * (mirrorHealthScore b).2) = true := beq_iff_eq.mpr h2.symm
      simp only [ha, hb, Bool.not_true, Bool.false_eq_true, ↓reduceIte, decide_eq_true_eq, decide_eq_false_iff_not]; omega
    · have ha : ((mirrorHealthScore a).1 * (mirrorHealthScore b).2 == (mirrorHealthScore b).1 * (mirrorHealthScore a).2) = false := beq_eq_false_iff_ne.mpr h2
      have hb : ((mirrorHealthScore b).1 * (mirrorHealthScore a).2 == (mirrorHealthScore a).1 * (mirrorHealthScore b).2) = false := beq_eq_false_iff_ne.mpr (Ne.symm h2)
      simp only [ha, hb, Bool.not_false, ↓reduceIte, decide_eq_true_eq, decide_eq_false_iff_not]; omega
  · have ha : (a.consecutiveErrs != b.consecutiveErrs) = true := bne_iff_ne.mpr h1
    have hb : (b.consecutiveErrs != a.consecutiveErrs) = true := bne_iff_ne.mpr (Ne.symm h1)
    simp only [ha, hb, ↓reduceIte, decide_eq_true_eq, decide_eq_false_iff_not]; omega

abbrev MirrorPool := List MirrorEntry × Nat -- `(entries, consecutiveTransient)`
inductive SelectOutcome where | selected | probing | retryWait | terminalTransient | terminalDead deriving DecidableEq, Repr

def isExhausted (p : MirrorPool) (maxTries : Nat) : Bool := maxTries > 0 && p.2 ≥ maxTries
def isHealthyProbed (now : Int) (m : MirrorEntry) : Bool := !m.fatal && !m.expired && m.probed && !(m.penalizedUntil > now)
def hasProbing (p : MirrorPool) : Bool := p.1.any (fun m => !m.fatal && !m.expired && m.probing)
def hasUnprobedReady (p : MirrorPool) (now : Int) (maxTries : Nat) : Bool :=
  let ex := isExhausted p maxTries
  p.1.any (fun m => !m.fatal && !m.expired && !m.probed && !m.probing && !(m.penalizedUntil > now) && !(ex && m.consecutiveErrs > 0))
def hasViable (p : MirrorPool) : Bool := p.1.any (fun m => !m.fatal && !m.expired)

def selectOutcome (p : MirrorPool) (now : Int) (maxTries : Nat) : SelectOutcome :=
  let ex := isExhausted p maxTries
  if p.1.any (fun m => isHealthyProbed now m && (!ex || m.consecutiveErrs == 0)) then .selected
  else if hasProbing p || hasUnprobedReady p now maxTries then .probing
  else if hasViable p then if ex then .terminalTransient else .retryWait
  else .terminalDead

def applyGraceCancelPre (tCancel retryWait : Int) : MirrorEntry := ⟨false, false, false, false, 1, 0, 0, 0, 250, tCancel + retryWait⟩
def applyGraceCancelFixed : MirrorEntry := ⟨false, false, false, false, 0, 0, 0, 0, 0, 0⟩

theorem prefix_rs10_straggler_grace_starves_secondary :
    let m0 : MirrorEntry := ⟨true, false, false, false, 1, 0, 0, 0, 5, 600⟩
    selectOutcome ([m0, applyGraceCancelPre 255 100], 1) 500 1 = .terminalTransient := by decide

theorem fix_rs10_straggler_grace_allows_failover (m0 : MirrorEntry) (now : Int) (hnow : 0 ≤ now) :
    let out := selectOutcome ([m0, applyGraceCancelFixed], 1) now 1
    out = .selected ∨ out = .probing := by
  have hunp : hasUnprobedReady ([m0, applyGraceCancelFixed], 1) now 1 = true := by
    unfold hasUnprobedReady applyGraceCancelFixed isExhausted
    have hng : ¬ ((0 : Int) > now) := by omega
    simp [hng]
  unfold selectOutcome; dsimp only; split
  · exact Or.inl rfl
  · exact Or.inr (by simp [hunp])

theorem exhausted_all_errored_terminates (p : MirrorPool) (now : Int) (maxTries : Nat)
    (hmt : maxTries > 0) (hex : p.2 ≥ maxTries)
    (hprobed : ∀ m ∈ p.1, m.fatal = false → m.expired = false → m.probed = true ∧ m.probing = false ∧ m.consecutiveErrs > 0) :
    selectOutcome p now maxTries = .terminalTransient ∨ selectOutcome p now maxTries = .terminalDead := by
  have hexB : isExhausted p maxTries = true := by unfold isExhausted; simp [hmt, hex]
  have hnoS : p.1.any (fun m => isHealthyProbed now m && (!true || m.consecutiveErrs == 0)) = false := by
    rw [List.any_eq_false]; intro m hm; unfold isHealthyProbed
    cases hf : m.fatal <;> cases he : m.expired <;> simp
    have := (hprobed m hm hf he).2.2; intros; omega
  have hnoP : hasProbing p = false := by
    unfold hasProbing; rw [List.any_eq_false]; intro m hm
    cases hf : m.fatal <;> cases he : m.expired <;> simp; exact (hprobed m hm hf he).2.1
  have hnoU : hasUnprobedReady p now maxTries = false := by
    unfold hasUnprobedReady; rw [List.any_eq_false]; intro m hm
    cases hf : m.fatal <;> cases he : m.expired <;> simp; intro hnp; exact absurd (hprobed m hm hf he).1 (by simp [hnp])
  unfold selectOutcome; dsimp only; simp only [hexB, hnoS, hnoP, hnoU, Bool.or_self, Bool.false_eq_true, ↓reduceIte]
  split <;> simp

/-! ## 4. `RS-11`, `RS-12`, `RS-13`, `RS-14`: Error Parity, Consensus, Multi-Round Expired & Dynamic Compat -/

def isPermProbePre : ErrClass → Bool | .linkExpired | .fatalRemote | .sourceChanged => true | _ => false
def isPermPoolPre : ErrClass → Bool | .linkExpired | .fatalRemote | .sourceChanged | .unsupportedRange => true | _ => false

theorem prefix_rs11_permanent_errors_treated_as_transient :
    isPermProbePre .unsupportedRange = false ∧ isPermProbePre .invalidArgument = false ∧
    isPermPoolPre .invalidArgument = false ∧ isPermPoolPre .fetcherClosed = false := by decide

theorem fix_rs11_probe_pool_permanent_agreement (e : ErrClass) (m : MirrorFailState) (tries : Nat) :
    isPermProbeFixed e = isPermPoolFixed e ∧
    ((e = .unsupportedRange ∨ e = .invalidArgument ∨ e = .fetcherClosed) →
      isPermProbeFixed e = true ∧
      ((recordFailureFixed m tries e true).1.expired = true ∨ (recordFailureFixed m tries e true).1.fatal = true) ∧
      (recordFailureFixed m tries e true).2 = tries) := by
  refine ⟨by cases e <;> rfl, fun h => ?_⟩
  rcases h with rfl | rfl | rfl <;> (unfold recordFailureFixed isPermProbeFixed isPermPoolFixed; cases hx : m.expired <;> cases hf : m.fatal <;> simp [hx, hf])

abbrev ProbeMeta := Int × Bool -- `(contentLength, acceptRanges)`
abbrev ProbeOutcome := Nat × ProbeMeta × Nat -- `(index, meta, rtt)`

def probeBetter (c b : ProbeOutcome) : Bool :=
  let cr := c.2.1.2 && decide (c.2.1.1 > 0); let br := b.2.1.2 && decide (b.2.1.1 > 0)
  if cr != br then cr else if c.2.2 != b.2.2 then c.2.2 < b.2.2 else c.1 < b.1
def bestProbe : List ProbeOutcome → Option ProbeOutcome
  | [] => none | h :: t => some (t.foldl (fun b c => if probeBetter c b then c else b) h)
def countSize (xs : List ProbeOutcome) (sz : Int) : Nat := (xs.filter (fun o => o.2.1.1 == sz)).length

def pickConsensus (xs : List ProbeOutcome) : List ProbeOutcome :=
  if xs.length < 3 then []
  else
    let nn := xs.filter (fun o => decide (o.2.1.1 ≥ 0))
    let bestC := nn.foldl (fun mx o => max mx (countSize nn o.2.1.1)) 0
    if bestC < 2 then []
    else match bestProbe (nn.filter (fun o => countSize nn o.2.1.1 == bestC)) with
         | none => [] | some rep => nn.filter (fun o => o.2.1.1 == rep.2.1.1)

def selectPrimaryPre (xs : List ProbeOutcome) (priorHasSegs : Bool) (priorTotal : Int) : Option ProbeOutcome :=
  bestProbe (if priorHasSegs && decide (priorTotal ≥ 0) then let m := xs.filter (fun o => o.2.1.1 == priorTotal); if !m.isEmpty then m else xs
    else let c := pickConsensus xs; if !c.isEmpty then c else xs)
def selectPrimaryFixed (xs : List ProbeOutcome) (allowContinue priorHasSegs : Bool) (priorTotal : Int) : Option ProbeOutcome :=
  let matched := if allowContinue && priorHasSegs && decide (priorTotal ≥ 0) then xs.filter (fun o => o.2.1.1 == priorTotal) else []
  bestProbe (if !matched.isEmpty then matched else let c := pickConsensus xs; if !c.isEmpty then c else xs)
theorem prefix_rs12_stale_prior_skips_consensus :
    let xs : List ProbeOutcome := [(0, (500, true), 1), (1, (2000, true), 20), (2, (2000, true), 25)]
    selectPrimaryPre xs true 1000 = some (0, (500, true), 1) ∧
    selectPrimaryFixed xs true true 1000 = some (1, (2000, true), 20) ∧
    selectPrimaryFixed xs false true 500 = some (1, (2000, true), 20) := by decide
theorem fix_rs12_consensus_selected_when_unmatched_or_no_continue (xs : List ProbeOutcome)
    (allowContinue priorHasSegs : Bool) (priorTotal : Int)
    (hno : allowContinue = false ∨ (xs.filter (fun o => o.2.1.1 == priorTotal)).isEmpty = true)
    (hcons : (pickConsensus xs).isEmpty = false) :
    selectPrimaryFixed xs allowContinue priorHasSegs priorTotal = bestProbe (pickConsensus xs) := by
  unfold selectPrimaryFixed; dsimp only
  have hm : (if allowContinue && priorHasSegs && decide (priorTotal ≥ 0)
             then xs.filter (fun o => o.2.1.1 == priorTotal) else []).isEmpty = true := by
    rcases hno with rfl | hemp; simp; (split; exact hemp; rfl)
  simp only [hm, hcons, Bool.not_true, Bool.not_false, Bool.false_eq_true, ↓reduceIte]
def multiRoundTermErrPre (_round1Perm round2Perm : List ErrClass) : ErrClass := if round2Perm.contains .linkExpired then .linkExpired else .fatalRemote
def multiRoundTermErrFixed (permByIdx : List ErrClass) : ErrClass := if permByIdx.contains .linkExpired then .linkExpired else .fatalRemote
theorem prefix_rs13_multi_round_forgets_link_expired :
    multiRoundTermErrPre [.linkExpired] [.fatalRemote] = .fatalRemote ∧ multiRoundTermErrFixed [.linkExpired, .fatalRemote] = .linkExpired := by decide
theorem fix_rs13_expired_persists_across_rounds (acc : List ErrClass) (h : .linkExpired ∈ acc) :
    multiRoundTermErrFixed acc = .linkExpired := by unfold multiRoundTermErrFixed; simp [List.contains_eq_mem, h]
def initialCompatAccepts (primary cand : ProbeMeta) : Bool := let pr := primary.2 && decide (primary.1 > 0); !(cand.1 != primary.1) && !(pr && !cand.2)
def dynamicCompatPre (sessionTotal : Int) (rangedMode : Bool) (cand : ProbeMeta) : Bool :=
  !(decide (sessionTotal ≥ 0) && cand.1 != sessionTotal) && !(rangedMode && !cand.2)
def dynamicCompatFixed (sessionTotal : Int) (rangedMode : Bool) (cand : ProbeMeta) : Bool := !(cand.1 != sessionTotal) && !(rangedMode && !cand.2)
theorem prefix_rs14_dynamic_probe_unknownLen_asymmetry :
    initialCompatAccepts (-1, false) (0, false) = false ∧ dynamicCompatPre (-1) false (0, false) = true := by decide
theorem fix_rs14_initial_dynamic_universal_symmetry (primary cand : ProbeMeta) :
    initialCompatAccepts primary cand = dynamicCompatFixed primary.1 (primary.2 && decide (primary.1 > 0)) cand := by rfl

/-! ## 5. `RS-15`: `Content-Range` `Int64` Span Overflow & `ExpectedTotalLength` Drift (`http/fetch.go`) -/

abbrev ContentRange := Int64 × Int64 × Int64 -- `(start, endIncl, total)`
def crValidPre (cr : ContentRange) : Bool :=
  decide (cr.1 ≥ 0) && decide (cr.2.1 ≥ cr.1) && (decide (cr.2.2 < 0) || decide (cr.2.1 < cr.2.2))
def crValidFixed (cr : ContentRange) : Bool :=
  crValidPre cr && decide (cr.2.1 < Int64.maxValue)
def crAcceptsFixed (expectedTotal : Int64) (cr : ContentRange) (start : Int64) : Bool :=
  crValidFixed cr && cr.1 == start &&
  !(decide (expectedTotal > 0) && ((decide (cr.2.2 ≥ 0) && cr.2.2 != expectedTotal) || decide (cr.2.1 ≥ expectedTotal)))

theorem prefix_rs15_overflow_and_total_drift :
    let crOv : ContentRange := (0, Int64.maxValue, -1); let crDr : ContentRange := (500, 999, 2000)
    let crStarGrow : ContentRange := (500, 1500, -1)
    crValidPre crOv = true ∧ (crOv.2.1 - crOv.1 + 1) = Int64.minValue ∧ crValidFixed crOv = false ∧
    crValidPre crDr = true ∧ crAcceptsFixed 1000 crDr 500 = false ∧ crAcceptsFixed 1000 crStarGrow 500 = false := by decide

theorem fix_rs15a_content_range_span_positive (cr : ContentRange) (hv : crValidFixed cr = true) :
    (cr.2.1 - cr.1 + 1).toInt = cr.2.1.toInt - cr.1.toInt + 1 ∧ 0 < (cr.2.1 - cr.1 + 1).toInt ∧
    (cr.2.1 + 1).toInt = cr.2.1.toInt + 1 := by
  unfold crValidFixed crValidPre at hv; simp only [Bool.and_eq_true, decide_eq_true_eq] at hv
  rcases hv with ⟨⟨⟨hs, hle⟩, _⟩, hmax⟩
  have h0 : (0 : Int64).toInt = 0 := rfl; have h1 : (1 : Int64).toInt = 1 := rfl
  have hs' : 0 ≤ cr.1.toInt := by rw [← h0]; exact Int64.le_iff_toInt_le.mp hs
  have hle' : cr.1.toInt ≤ cr.2.1.toInt := Int64.le_iff_toInt_le.mp hle
  have hltM : cr.2.1.toInt < 2 ^ 63 - 1 := by have := Int64.lt_iff_toInt_lt.mp hmax; rw [Int64.toInt_maxValue] at this; exact this
  have hsub : (cr.2.1 - cr.1).toInt = cr.2.1.toInt - cr.1.toInt := by rw [Int64.toInt_sub]; exact Int.bmod_eq_of_le (m := 2 ^ 64) (by omega) (by omega)
  have hadd : (cr.2.1 - cr.1 + 1).toInt = cr.2.1.toInt - cr.1.toInt + 1 := by rw [Int64.toInt_add, hsub, h1]; exact Int.bmod_eq_of_le (m := 2 ^ 64) (by omega) (by omega)
  have hend1 : (cr.2.1 + 1).toInt = cr.2.1.toInt + 1 := by rw [Int64.toInt_add, h1]; exact Int.bmod_eq_of_le (m := 2 ^ 64) (by omega) (by omega)
  exact ⟨hadd, by omega, hend1⟩

theorem fix_rs15b_total_drift_rejected (expectedTotal : Int64) (cr : ContentRange) (start : Int64)
    (he : 0 < expectedTotal.toInt)
    (hdrift : (0 ≤ cr.2.2.toInt ∧ cr.2.2 ≠ expectedTotal) ∨ expectedTotal.toInt ≤ cr.2.1.toInt) :
    crAcceptsFixed expectedTotal cr start = false := by
  unfold crAcceptsFixed
  have h1 : decide (expectedTotal > 0) = true := decide_eq_true (Int64.lt_iff_toInt_lt.mpr (by rw [Int64.toInt_zero]; exact he))
  rcases hdrift with ⟨ht, hne⟩ | hgrow
  · have h2 : decide (cr.2.2 ≥ 0) = true := decide_eq_true (Int64.le_iff_toInt_le.mpr (by rw [Int64.toInt_zero]; exact ht))
    have h3 : (cr.2.2 != expectedTotal) = true := bne_iff_ne.mpr hne; simp [h1, h2, h3]
  · have h2 : decide (cr.2.1 ≥ expectedTotal) = true := decide_eq_true (Int64.le_iff_toInt_le.mpr hgrow); simp [h1, h2]

theorem half_open_to_inclusive_exact (start stop : Int64) (hs : 0 ≤ start.toInt) (hlt : start.toInt < stop.toInt) :
    let endIncl : Int64 := stop - 1
    start.toInt ≤ endIncl.toInt ∧ (endIncl - start + 1).toInt = stop.toInt - start.toInt ∧ 0 < (endIncl - start + 1).toInt := by
  have hsm := Int64.toInt_lt stop; have h1 : (1 : Int64).toInt = 1 := rfl
  have hs1 : (stop - 1).toInt = stop.toInt - 1 := by rw [Int64.toInt_sub, h1]; exact Int.bmod_eq_of_le (m := 2 ^ 64) (by omega) (by omega)
  have hs2 : ((stop - 1) - start).toInt = stop.toInt - 1 - start.toInt := by rw [Int64.toInt_sub, hs1]; exact Int.bmod_eq_of_le (m := 2 ^ 64) (by omega) (by omega)
  have ha : ((stop - 1) - start + 1).toInt = stop.toInt - start.toInt := by rw [Int64.toInt_add, hs2, h1]; rw [Int.bmod_eq_of_le (m := 2 ^ 64) (by omega) (by omega)]; omega
  exact ⟨by omega, ha, by omega⟩

#print axioms prefix_rs01_dead_mirror_lastErr_overwritten_and_budget_burned
#print axioms fix_rs01_dead_mirror_immutable
#print axioms prefix_rs09_retry_after_dos_and_shift_wrap
#print axioms fix_rs09_backoff_bounded_and_mono
#print axioms mirrorHealthScore_den_pos
#print axioms fix_g6_blackhole_no_inversion
#print axioms mirrorBetter_irrefl
#print axioms mirrorBetter_asymm
#print axioms prefix_rs10_straggler_grace_starves_secondary
#print axioms fix_rs10_straggler_grace_allows_failover
#print axioms exhausted_all_errored_terminates
#print axioms prefix_rs11_permanent_errors_treated_as_transient
#print axioms fix_rs11_probe_pool_permanent_agreement
#print axioms prefix_rs12_stale_prior_skips_consensus
#print axioms fix_rs12_consensus_selected_when_unmatched_or_no_continue
#print axioms prefix_rs13_multi_round_forgets_link_expired
#print axioms fix_rs13_expired_persists_across_rounds
#print axioms prefix_rs14_dynamic_probe_unknownLen_asymmetry
#print axioms fix_rs14_initial_dynamic_universal_symmetry
#print axioms prefix_rs15_overflow_and_total_drift
#print axioms fix_rs15a_content_range_span_positive
#print axioms fix_rs15b_total_drift_rejected
#print axioms half_open_to_inclusive_exact

end RangeStealMirror
