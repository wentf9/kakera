/-!
# TaskFSM: Terminal State Absorption, Slot-Release Conservation & Exhaustive Transitions

Pure-stdlib Lean 4 formal specification (L0) for `core/domain/fsm/{state.go,transition.go,input.go,effect.go,event.go}`.
Anchored Go regression tests:
- `core/domain/fsm/fsm_test.go` (`TestTransitionTableExhaustive`, `TestGoldenEffectSequences`, `TestNeedsRecovery`)
- `core/domain/fsm/property_test.go` (`assertTerminalAbsorption`, `assertEffectsWellFormed`, `TestPropertyReachabilityFromPending`)
- `core/domain/fsm/fsm_ext_test.go` (`TestExternalConsumerDrivesLifecycle`)
-/

namespace TaskFSM

/-! ## 1. States, Inputs, Effects, Events & Predicates (`state.go`, `input.go`, `effect.go`, `event.go`) -/

inductive StateKind where
  | pending | resolving | active | verifying | finalizing
  | seeding | paused | completed | error | removed
  deriving DecidableEq, Repr

def allStates : List StateKind :=
  [.pending, .resolving, .active, .verifying, .finalizing, .seeding, .paused, .completed, .error, .removed]

def isTerminal : StateKind → Bool
  | .completed | .error | .removed => true | _ => false

def needsRecovery : StateKind → Bool
  | .resolving | .active | .verifying | .finalizing | .seeding => true | _ => false

/-- Download-slot occupancy (`state.go:occupiesSlot`): `Seeding` intentionally holds NO download slot. -/
def occupiesSlot : StateKind → Bool
  | .resolving | .active | .verifying | .finalizing => true | _ => false

inductive VerifyOutcome where | finalize | completed | paused | invalid deriving DecidableEq, Repr
inductive HookKind where | start | pause | stop | complete | error | btComplete deriving DecidableEq, Repr

inductive TaskInput where
  | schedule (resumeSeeding : Bool) | metadataResolved | downloadFinished (verifyChecksum : Bool)
  | verifySucceeded (outcome : VerifyOutcome) | recheck | verifyFailed
  | finalizeSucceeded (seed : Bool) | seedingFinished | pause (force : Bool)
  | unpause | requeue | remove (force : Bool) | fatalError
  | recover (resume partMissing restoreComplete : Bool)
  deriving DecidableEq, Repr

inductive TaskEffect where
  | persistState (to : StateKind) | startSession | pauseSession (force : Bool)
  | cancelSession (force : Bool) | verifyChecksum | finalizeFiles
  | dispatchHook (hook : HookKind) | scheduleNext | resetProgress
  deriving DecidableEq, Repr

inductive TaskEvent where
  | stateChanged (from_ to : StateKind) | completed | errored | removed
  deriving DecidableEq, Repr

inductive RejectReason where
  | invalidInput | terminalState | notInterruptible | alreadyPaused | illegalTransition
  deriving DecidableEq, Repr

structure StepOk where
  next    : StateKind
  effects : List TaskEffect
  events  : List TaskEvent
  deriving DecidableEq, Repr

inductive StepResult where | ok (res : StepOk) | err (reason : RejectReason) deriving DecidableEq, Repr

/-! ## 2. Exact Transition Function (`core/domain/fsm/transition.go`) -/

def commit (from_ to : StateKind) (beforePersist afterPersist : List TaskEffect)
    (postHook : Option HookKind := none) : StepResult :=
  let hookEff := match postHook with | some h => [.dispatchHook h] | none => []
  let schedEff := if (occupiesSlot from_ && !occupiesSlot to) || (to == .pending && from_ != .pending)
                  then [.scheduleNext] else []
  let effects := beforePersist ++ [.persistState to] ++ afterPersist ++ hookEff ++ schedEff
  let extraEv := match to with | .completed => [.completed] | .error => [.errored] | .removed => [.removed] | _ => []
  .ok ⟨to, effects, .stateChanged from_ to :: extraEv⟩

def illegal (s : StateKind) : StepResult :=
  if isTerminal s then .err .terminalState else .err .illegalTransition

/-- Faithful model of `core/domain/fsm/transition.go:TransitionTask` for every `(StateKind, TaskInput)` pair. -/
def transition (s : StateKind) (inp : TaskInput) : StepResult :=
  match inp with
  | .schedule resumeSeeding =>
    if s == .pending then commit s (if resumeSeeding then .seeding else .resolving) [] [.startSession] (some .start)
    else illegal s
  | .metadataResolved => if s == .resolving then commit s .active [] [] else illegal s
  | .downloadFinished verifyChecksum =>
    if s == .active then
      if verifyChecksum then commit s .verifying [] [.verifyChecksum] else commit s .finalizing [] [.finalizeFiles]
    else illegal s
  | .verifySucceeded outcome =>
    if s == .verifying then
      match outcome with
      | .finalize => commit s .finalizing [] [.finalizeFiles]
      | .completed => commit s .completed [] []
      | .paused => commit s .paused [] []
      | .invalid => .err .invalidInput
    else illegal s
  | .recheck =>
    match s with | .completed | .error | .paused => commit s .verifying [] [.verifyChecksum] | _ => illegal s
  | .verifyFailed =>
    if s == .verifying then commit s .error [] [.cancelSession true] (some .error) else illegal s
  | .finalizeSucceeded seed =>
    if s == .finalizing then
      if seed then commit s .seeding [] [] (some .btComplete) else commit s .completed [] [] (some .complete)
    else illegal s
  | .seedingFinished =>
    if s == .seeding then commit s .completed [] [.cancelSession false] (some .complete) else illegal s
  | .pause force =>
    match s with
    | .pending => commit s .paused [] [] (some .pause)
    | .resolving | .active | .verifying | .seeding => commit s .paused [] [.pauseSession force] (some .pause)
    | .finalizing => .err .notInterruptible
    | .paused => .err .alreadyPaused
    | _ => illegal s
  | .unpause => match s with | .paused | .error => commit s .pending [] [] | _ => illegal s
  | .requeue =>
    match s with | .resolving | .active | .verifying => commit s .pending [] [.cancelSession false] | _ => illegal s
  | .remove force =>
    match s with
    | .pending | .paused => commit s .removed [] [] (some .stop)
    | .resolving | .active | .verifying | .seeding => commit s .removed [] [.cancelSession force] (some .stop)
    | .completed | .error => commit s .removed [] []
    | .finalizing => .err .notInterruptible
    | .removed => illegal s
  | .fatalError =>
    match s with
    | .resolving | .active | .verifying | .seeding => commit s .error [] [.cancelSession true] (some .error)
    | .finalizing => commit s .error [] [] (some .error)
    | _ => illegal s
  | .recover resume partMissing restoreComplete =>
    match s with
    | .verifying =>
      if restoreComplete then commit s .completed [] []
      else commit s (if resume then .pending else .paused) (if partMissing then [.resetProgress] else []) []
    | .resolving | .active | .seeding =>
      commit s (if resume then .pending else .paused) (if partMissing then [.resetProgress] else []) []
    | .finalizing => .ok ⟨.finalizing, [.finalizeFiles], []⟩
    | _ => illegal s

/-! ## 3. Independent Reference Predicates & Multi-Step Trace Accounting -/

def countScheduleNext (effs : List TaskEffect) : Nat := effs.countP (fun | .scheduleNext => true | _ => false)
def countPersistState (to : StateKind) (effs : List TaskEffect) : Nat := effs.countP (fun | .persistState s => s == to | _ => false)
def isTeardownEffect : TaskEffect → Bool | .pauseSession _ | .cancelSession _ => true | _ => false

/-- Independent crash-safety ordering: no session teardown effect may appear at or before `persistState`. -/
def TeardownAfterPersist : Bool → List TaskEffect → Prop
  | _, [] => True
  | seenPersist, e :: rest =>
    (isTeardownEffect e = true → seenPersist = true) ∧
    TeardownAfterPersist (seenPersist || match e with | .persistState _ => true | _ => false) rest

/-- Independent terminal-state exit policy (`property_test.go:assertTerminalAbsorption`). -/
def TerminalPolicy (s : StateKind) (inp : TaskInput) (to : StateKind) : Prop :=
  match s with
  | .removed => False
  | .completed => (inp = .recheck ∧ to = .verifying) ∨ (∃ f, inp = .remove f ∧ to = .removed)
  | .error => (inp = .recheck ∧ to = .verifying) ∨ (inp = .unpause ∧ to = .pending) ∨ (∃ f, inp = .remove f ∧ to = .removed)
  | _ => True

/-- Independent slot-release & queueing schedule specification (`property_test.go:assertEffectsWellFormed`). -/
def SlotScheduleSpec (from_ to : StateKind) (effs : List TaskEffect) : Prop :=
  countScheduleNext effs ≤ 1 ∧
  (countScheduleNext effs = 1 ↔ (occupiesSlot from_ = true ∧ occupiesSlot to = false) ∨ (to = .pending ∧ from_ ≠ .pending))

def slotVal (s : StateKind) : Nat := if occupiesSlot s then 1 else 0

structure TraceAcc where
  state    : StateKind
  acquired : Nat
  released : Nat
  scheds   : Nat
  deriving DecidableEq, Repr

def stepTrace (acc : TraceAcc) (inp : TaskInput) : TraceAcc :=
  match transition acc.state inp with
  | .err _ => acc
  | .ok res =>
    let acq := if !occupiesSlot acc.state && occupiesSlot res.next then 1 else 0
    let rel := if occupiesSlot acc.state && !occupiesSlot res.next then 1 else 0
    ⟨res.next, acc.acquired + acq, acc.released + rel, acc.scheds + countScheduleNext res.effects⟩

def runTrace (s₀ : StateKind) (trace : List TaskInput) : TraceAcc := trace.foldl stepTrace ⟨s₀, 0, 0, 0⟩

/-! ## 4. Universal Safety, Conservation & Reachability Theorems (`∀`) -/

theorem removed_strictly_absorbing (inp : TaskInput) : transition .removed inp = .err .terminalState := by
  cases inp <;> rfl

/-- Unbounded-trace absorption: once `Removed`, no finite trace of arbitrary length can escape. -/
theorem removed_trace_absorbing (trace : List TaskInput) : (runTrace .removed trace).state = .removed := by
  unfold runTrace
  have aux : ∀ (acc : TraceAcc) (ts : List TaskInput), acc.state = .removed → (ts.foldl stepTrace acc).state = .removed := by
    intro acc ts; induction ts generalizing acc with
    | nil => intro h; exact h
    | cons inp rest ih => intro h; simp only [List.foldl_cons]; apply ih; unfold stepTrace; rw [h, removed_strictly_absorbing]; exact h
  exact aux ⟨.removed, 0, 0, 0⟩ trace rfl

theorem terminal_absorption_sound (s : StateKind) (inp : TaskInput) (res : StepOk)
    (h : transition s inp = .ok res) : TerminalPolicy s inp res.next := by
  cases s with
  | removed => rw [removed_strictly_absorbing] at h; cases h
  | completed =>
    cases inp with
    | recheck => simp [transition, commit] at h; subst h; exact Or.inl ⟨rfl, rfl⟩
    | remove f => simp [transition, commit] at h; subst h; exact Or.inr ⟨f, rfl, rfl⟩
    | _ => simp [transition, illegal, isTerminal] at h
  | error =>
    cases inp with
    | recheck => simp [transition, commit] at h; subst h; exact Or.inl ⟨rfl, rfl⟩
    | unpause => simp [transition, commit] at h; subst h; exact Or.inr (Or.inl ⟨rfl, rfl⟩)
    | remove f => simp [transition, commit] at h; subst h; exact Or.inr (Or.inr ⟨f, rfl, rfl⟩)
    | _ => simp [transition, illegal, isTerminal] at h
  | _ => trivial

theorem finalizing_not_interruptible (f : Bool) :
    transition .finalizing (.pause f) = .err .notInterruptible ∧
    transition .finalizing (.remove f) = .err .notInterruptible := ⟨rfl, rfl⟩

theorem invalid_verify_outcome_rejected (s : StateKind) :
    ∀ res, transition s (.verifySucceeded .invalid) ≠ .ok res := by
  cases s <;> intro res h <;> simp [transition, illegal, isTerminal] at h

theorem needsRecovery_iff_recover_accepted (s : StateKind) (r pm rc : Bool) :
    (∃ res, transition s (.recover r pm rc) = .ok res) ↔ needsRecovery s = true := by
  cases s <;> cases r <;> cases pm <;> cases rc <;> simp [transition, commit, illegal, isTerminal, needsRecovery]

/-- Universal active-slot release & `EffectScheduleNext` conservation on every valid transition. -/
theorem slot_release_emits_schedule_next (s : StateKind) (inp : TaskInput) (res : StepOk)
    (h : transition s inp = .ok res) : SlotScheduleSpec s res.next res.effects := by
  cases s <;> cases inp with
  | schedule b => cases b <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [SlotScheduleSpec, countScheduleNext, occupiesSlot]
  | downloadFinished b => cases b <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [SlotScheduleSpec, countScheduleNext, occupiesSlot]
  | verifySucceeded o => cases o <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [SlotScheduleSpec, countScheduleNext, occupiesSlot]
  | finalizeSucceeded b => cases b <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [SlotScheduleSpec, countScheduleNext, occupiesSlot]
  | recover r pm rc => cases r <;> cases pm <;> cases rc <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [SlotScheduleSpec, countScheduleNext, occupiesSlot]
  | _ => simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [SlotScheduleSpec, countScheduleNext, occupiesSlot]

/-- Unbounded-trace slot conservation: for ANY trace length, `slot₀ + acquired = slotₙ + released` and `released ≤ scheds`. -/
theorem trace_slot_conservation (s₀ : StateKind) (trace : List TaskInput) :
    let fin := runTrace s₀ trace
    slotVal s₀ + fin.acquired = slotVal fin.state + fin.released ∧ fin.released ≤ fin.scheds := by
  unfold runTrace
  have aux : ∀ (ts : List TaskInput) (acc : TraceAcc),
      slotVal s₀ + acc.acquired = slotVal acc.state + acc.released → acc.released ≤ acc.scheds →
      let fin := ts.foldl stepTrace acc
      slotVal s₀ + fin.acquired = slotVal fin.state + fin.released ∧ fin.released ≤ fin.scheds := by
    intro ts; induction ts with
    | nil => intro acc h1 h2; exact ⟨h1, h2⟩
    | cons inp rest ih =>
      intro acc h1 h2; simp only [List.foldl_cons]; apply ih
      · unfold stepTrace
        cases hstep : transition acc.state inp with
        | err _ => exact h1
        | ok res =>
          simp only; unfold slotVal at h1 ⊢
          cases ho1 : occupiesSlot acc.state <;> cases ho2 : occupiesSlot res.next <;> simp only [ho1] at h1 ⊢ <;> simp at h1 ⊢ <;> omega
      · unfold stepTrace
        cases hstep : transition acc.state inp with
        | err _ => exact h2
        | ok res =>
          have hspec := slot_release_emits_schedule_next acc.state inp res hstep
          simp only
          cases ho1 : occupiesSlot acc.state <;> cases ho2 : occupiesSlot res.next <;> simp
          · omega
          · omega
          · have hsc : countScheduleNext res.effects = 1 := hspec.2.mpr (Or.inl ⟨ho1, ho2⟩); omega
          · omega
  exact aux trace ⟨s₀, 0, 0, 0⟩ (by simp) (by simp)

/-- Persist-before-teardown & state-change effect/event soundness across every `(StateKind, TaskInput)`. -/
theorem persist_before_teardown_sound (s : StateKind) (inp : TaskInput) (res : StepOk)
    (h : transition s inp = .ok res) :
    TeardownAfterPersist false res.effects ∧
    (s ≠ res.next → countPersistState res.next res.effects = 1 ∧ .stateChanged s res.next ∈ res.events) ∧
    (s = res.next → res.effects = [.finalizeFiles] ∧ res.events = []) ∧
    (.completed ∈ res.events ↔ s ≠ res.next ∧ res.next = .completed) ∧
    (.errored ∈ res.events ↔ s ≠ res.next ∧ res.next = .error) ∧
    (.removed ∈ res.events ↔ s ≠ res.next ∧ res.next = .removed) := by
  cases s <;> cases inp with
  | schedule b => cases b <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [TeardownAfterPersist, isTeardownEffect, countPersistState, occupiesSlot]
  | downloadFinished b => cases b <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [TeardownAfterPersist, isTeardownEffect, countPersistState, occupiesSlot]
  | verifySucceeded o => cases o <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [TeardownAfterPersist, isTeardownEffect, countPersistState, occupiesSlot]
  | finalizeSucceeded b => cases b <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [TeardownAfterPersist, isTeardownEffect, countPersistState, occupiesSlot]
  | recover r pm rc => cases r <;> cases pm <;> cases rc <;> simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [TeardownAfterPersist, isTeardownEffect, countPersistState, occupiesSlot]
  | _ => simp [transition, commit, illegal, isTerminal] at h <;> (try subst h) <;> simp [TeardownAfterPersist, isTeardownEffect, countPersistState, occupiesSlot]

theorem all_states_reachable_from_pending (target : StateKind) :
    ∃ trace : List TaskInput, (runTrace .pending trace).state = target := by
  cases target with
  | pending    => exact ⟨[], rfl⟩
  | resolving  => exact ⟨[.schedule false], rfl⟩
  | active     => exact ⟨[.schedule false, .metadataResolved], rfl⟩
  | verifying  => exact ⟨[.schedule false, .metadataResolved, .downloadFinished true], rfl⟩
  | finalizing => exact ⟨[.schedule false, .metadataResolved, .downloadFinished false], rfl⟩
  | seeding    => exact ⟨[.schedule true], rfl⟩
  | paused     => exact ⟨[.pause false], rfl⟩
  | completed  => exact ⟨[.schedule false, .metadataResolved, .downloadFinished false, .finalizeSucceeded false], rfl⟩
  | error      => exact ⟨[.schedule false, .fatalError], rfl⟩
  | removed    => exact ⟨[.remove false], rfl⟩

/-- Matrix cross-check anchored to `fsm_test.go::TestTransitionTableExhaustive`: 25 canonical inputs × 10 states = 76 accepted. -/
def canonicalTestInputs : List TaskInput :=
  [.schedule false, .schedule true, .metadataResolved, .downloadFinished false, .downloadFinished true,
   .verifySucceeded .finalize, .verifySucceeded .completed, .verifySucceeded .paused, .recheck, .verifyFailed,
   .finalizeSucceeded false, .finalizeSucceeded true, .seedingFinished, .pause false, .pause true, .unpause,
   .requeue, .remove false, .remove true, .fatalError, .recover true false false, .recover false false false,
   .recover true true false, .recover false true false, .recover false false true]

theorem canonical_matrix_accepted_count_76 :
    (allStates.flatMap fun s => canonicalTestInputs.filter fun inp =>
      match transition s inp with | .ok _ => true | .err _ => false).length = 76 := by decide

/-! ## 5. Pre-Fix Falsification Counterexamples -/

/-- Pre-fix buggy `commit`: omits `EffectScheduleNext` on active-slot release (`occupiesSlot from && !occupiesSlot to`). -/
def commitBuggyNoSlotRelease (from_ to : StateKind) (postHook : Option HookKind) : StepOk :=
  let hookEff := match postHook with | some h => [.dispatchHook h] | none => []
  let schedEff := if to == .pending && from_ != .pending then [.scheduleNext] else []
  ⟨to, [.persistState to] ++ hookEff ++ schedEff, [.stateChanged from_ to]⟩

/-- Witness anchored to `fsm_test.go::TestGoldenEffectSequences` (`Finalizing -> Seeding`):
    forgetting that `Seeding` holds no download slot starves queued downloads by omitting `EffectScheduleNext`. -/
theorem prefix_missing_schedule_on_slot_release :
    let buggy := commitBuggyNoSlotRelease .finalizing .seeding (some .btComplete)
    ¬ SlotScheduleSpec .finalizing buggy.next buggy.effects ∧
    ∃ res, transition .finalizing (.finalizeSucceeded true) = .ok res ∧
      SlotScheduleSpec .finalizing res.next res.effects ∧ countScheduleNext res.effects = 1 := by
  refine ⟨?_, ⟨⟨.seeding, [.persistState .seeding, .dispatchHook .btComplete, .scheduleNext],
      [.stateChanged .finalizing .seeding]⟩, rfl, ?_, rfl⟩⟩
  · intro h; have h1 := h.2.mpr (Or.inl ⟨rfl, rfl⟩); cases h1
  · simp [SlotScheduleSpec, countScheduleNext, occupiesSlot]

/-- Pre-fix buggy `pause`: omits `isTerminal` check and lets terminal states transition to `Paused`. -/
def transitionBuggyUnguardedPause (s : StateKind) (inp : TaskInput) : StepResult :=
  match inp with
  | .pause _ => match s with | .finalizing => .err .notInterruptible | .paused => .err .alreadyPaused | _ => commit s .paused [] [] (some .pause)
  | _ => transition s inp

/-- Witness anchored to `property_test.go::assertTerminalAbsorption` & `fsm_ext_test.go`:
    an unguarded `Pause` lets `Removed` and `Completed` escape terminal absorption, whereas `transition` rejects both. -/
theorem prefix_unguarded_terminal_exit :
    (∃ r1, transitionBuggyUnguardedPause .removed (.pause false) = .ok r1 ∧ ¬ TerminalPolicy .removed (.pause false) r1.next) ∧
    (∃ r2, transitionBuggyUnguardedPause .completed (.pause false) = .ok r2 ∧ ¬ TerminalPolicy .completed (.pause false) r2.next) ∧
    transition .removed (.pause false) = .err .terminalState ∧
    transition .completed (.pause false) = .err .terminalState := by
  refine ⟨⟨_, rfl, fun h => h⟩, ⟨_, rfl, ?_⟩, rfl, rfl⟩
  rintro (⟨h, _⟩ | ⟨_, h, _⟩) <;> cases h

#print axioms removed_strictly_absorbing
#print axioms removed_trace_absorbing
#print axioms terminal_absorption_sound
#print axioms finalizing_not_interruptible
#print axioms invalid_verify_outcome_rejected
#print axioms needsRecovery_iff_recover_accepted
#print axioms slot_release_emits_schedule_next
#print axioms trace_slot_conservation
#print axioms persist_before_teardown_sound
#print axioms all_states_reachable_from_pending
#print axioms canonical_matrix_accepted_count_76
#print axioms prefix_missing_schedule_on_slot_release
#print axioms prefix_unguarded_terminal_exit

end TaskFSM
