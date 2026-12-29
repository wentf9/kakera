------------------------- MODULE SchedulerLifecycle -------------------------
(***************************************************************************
 * Protocol-Level TLA+ Specification of Kakera's Core Scheduler & Pure
 * TaskFSM Orchestration Layer.
 *
 * Refinement Mapping (symbol-level only; see core/domain/task,
 * core/domain/fsm, core/internal/scheduler, core/engine):
 *   hasChecksum     <-> immutable per-task option eff.Checksum.IsSome()
 *   taskState       <-> taskEntry.task.State / taskEntry.fsmState (10-state
 *                       task.TaskStateKind: Pending..Removed)
 *   completedAt     <-> taskEntry.task.CompletedAt.IsSome()
 *   gen[t]          <-> taskDrainState / taskEntry monotonic session gen
 *                       (seq = lastSessionGen, evicted = evictedGen;
 *                       survives terminal eviction via taskDrains and
 *                       lookupOrLoadEntry restoration)
 *   act[t]          <-> actor-owned active handles on taskEntry
 *                       (sess = activeSessionGen, hasSess = session != nil,
 *                       verify = activeVerifyGen, fin = activeFinalizeGen,
 *                       recheck = recheckMode None|Fin|Unfin)
 *   ctrl[t]         <-> taskEntry.deferredControls (bounded to <= 1 / task;
 *                       kind = None|Pause|PauseBE|Remove, blocked = external
 *                       OpLifecycle caller waiting on reply; PauseBE models
 *                       handlePauseAll's ctx == nil, reply == nil entry)
 *   dirty[t]        <-> taskEntry.dirtyProgress (cleared by execPersistState;
 *                       set on transfer OnProgress and failed pause-snapshot
 *                       writes)
 *   btFinErr[t]     <-> pending BT ProtocolSession failure while Finalizing
 *                       (models FinalizedAwareSession.OnFinalized failing
 *                       closed in notifySessionFinalized; handleSessionError
 *                       itself ignores OnError during StateFinalizing)
 *   persistRetry[t] <-> taskEntry.persistRetry (persistRetryKind enum for
 *                       failed one-shot async callback DB transitions)
 *   sched           <-> Scheduler trigger state (needed = active
 *                       tryScheduleNext sweep; retry = scheduleRetryPending)
 *   sessState       <-> per-(task, gen) async session lifecycle across
 *                       inFlightStarts, attached session, stoppingSessions
 *                       ("Idle"|"Starting"|"Running"|"Parked"|"Errored"|
 *                       "Stopping"|"Stopped"; survives terminal eviction)
 *   verifiers       <-> in-flight checksum/recheck verifier worker gens
 *                       (taskDrainState.inFlightVerifiers)
 *   finalizers      <-> in-flight finalizer worker gens (inFlightFinalizers)
 *   pendingCb       <-> gen-tagged sessionBridge callbacks queued on the
 *                       DualActor FIFO control lane before ctrlSessionStopped
 *   shutdownPhase   <-> 2-stage Engine.performClose (OpLifecycle BeginClose/
 *                       Cancel/WaitDrain -> "OpDraining") and
 *                       Scheduler.Shutdown / checkDrainComplete
 *                       ("Open"|"OpDraining"|"ShuttingDown"|"Drained")
 *   repoFailsLeft   <-> finite budget of transient Repo.UpdateTask failures
 *   ScheduleNext    <-> tryScheduleNext + InputSchedule + execStartSession
 *   ScheduleSweepNoop <-> synchronous tryScheduleNext finding no eligible
 *                       task (unmasks sticky sched.needed)
 *   ScheduleRetryTick <-> runFlushTimer -> reqFlushProgress ->
 *                       retryPendingSchedule
 *   HandleSessionStarted* <-> handleSessionStarted (attach or orphan stop
 *                       with addStoppingSession before removeInFlightStart)
 *   HandleSessionMetadata <-> handleSessionMetadata (sync request-reply)
 *   HandleSessionProgress <-> handleSessionProgress (guarded by
 *                       isRunningTransferState and persistRetry == nil)
 *   HandleSessionCompleted <-> handleSessionCompleted / applySessionCompleted
 *   HandleSeedingFinished <-> handleSessionStateHint / handleSessionCompleted
 *                       (InputSeedingFinished; BT only)
 *   HandleSessionError <-> handleSessionError (gen-fenced queued + live)
 *   HandleSessionStopped <-> handleSessionStopped (gen-tagged
 *                       ctrlSessionStopped + canApplyPauseSnapshot)
 *   HandleVerifyDone* <-> handleVerifyDone / handleVerifyDoneReport /
 *                       handleVerifyExited
 *   HandleFinalizeDone* <-> handleFinalizeDone / commitFinalizeSucceeded /
 *                       commitFinalizeFailed / notifySessionFinalized /
 *                       processDeferredControls
 *   RetryFailedPersist <-> handleRetryPendingOps -> retryFailedPersists
 *   UserPause / UserUnpause / UserRemove / UserRecheck
 *                   <-> handlePause / handleUnpause / handleRemove (incl.
 *                       canDeferFinalizingControl) / handleRecheck +
 *                       execManualRecheck
 *   UserPauseAll    <-> handlePauseAll (suppressSchedule + deferred
 *                       best-effort pause PauseBE)
 *   EngineBeginClose / OpCallerCancelRelease / OpLifecycleDrainedToShutdown
 *                   <-> Engine.performClose + OpLifecycle +
 *                       handleBeginShutdown
 *
 * Abstracted out (verified in Layer-2/3 Go tests, DST & state_contracts.json):
 *   - tryScheduleNext's iterative clamped reservedSlots loop is abstracted to
 *     the equivalent declarative cardinality DrainingBefore (since
 *     holders + min(max(MaxConcurrent - holders, 0), d) < MaxConcurrent iff
 *     holders + d < MaxConcurrent);
 *   - Periodic flushDirtyProgress clearing (TRUE -> FALSE only) is omitted
 *     as a sound over-approximation for NoProgressMutationInFinalizing (while
 *     HandleSessionProgress has no WF so both dirty = FALSE and TRUE remain
 *     reachable on Seeding for NoDisallowedPauseSnapshot); stale queued
 *     callback draining shares HandleSessionError's identical gen fence;
 *   - Direct Resolving -> Completed two-step transition inside
 *     applySessionCompleted, pendingFinalized early callback, and
 *     retrySessionlessSeeding / Bootstrap recovery (FinalizerRecovery.tla);
 *   - Transient DB failure on notifySessionFinalized's follow-up
 *     InputFatalError (folded atomically into CommitFinalize; covered by
 *     TestRegression_CompletedAndSeedingFinishedPersistRetry), and transient DB
 *     failures inside applyDeferredControl (deferredPause/PauseBestEffort/
 *     Cancel/Remove);
 *   - BT shouldSeedTask == false (transitions directly from StateFinalizing to
 *     StateCompleted without entering StateSeeding or calling OnFinalized);
 *   - Contract-violating FinalizedAwareSession implementations that return nil
 *     from OnFinalized after emitting OnError during Finalizing (omitting
 *     FinalizedAwareSession on a seeding session is rejected at runtime by
 *     handleSessionStarted and notifySessionFinalized; bt.Session emits OnError
 *     strictly before OnCompleted and fails closed in OnFinalized);
 *   - Deferred queue depth > 1, deferredCancel vs deferredRemove, UnpauseAll,
 *     ChangePosition, ChangeOption, UpdateURIs, offlineImport, hook dispatch,
 *     RemoveWithOptions/pendingFileDeletes, MoveLocation/RenamePath/
 *     pendingFileMoves (atomic Paused/Error resume on MoveLocation), and no-op
 *     Pause/Remove/Unpause DB rollbacks on Pending/Paused/terminal states;
 *   - Manual recheck origin collapse (recheckFromError and recheckFromPaused
 *     both map to "Unfin", a sound over-approximation for safety; Go restricts
 *     VerifySuccessPaused to recheckFromPaused and persists verifyOutcome on
 *     persistRetryVerifyOk) and BT stageBTFilesForRepair disk-staging
 *     reconciliation across crash/Pause/persistRetryVerifyFail (see BG-SCH-06);
 *   - Concrete timer/watchdog durations (progressFlushInterval,
 *     persistRetryInterval, shutdownNoDeadlinePersistCap; see BG-SCH-02),
 *     atomic suppressSchedule ordering on finalize exit (see BG-SCH-01),
 *     OpLifecycle exact inflight count / WaitDrain timeout, and progress
 *     byte/speed counters;
 *   - "Parked" models both BT's waitForFinalized after one-shot OnCompleted
 *     DB failure and HTTP's already-exited rangesteal handle retained during
 *     Verifying or while awaiting DownloadFinished persist retry.
 *
 * Fairness boundaries:
 *   - Pure WF only (zero SF; CHECK_DEADLOCK enabled).
 *   - Unlimited BT seeding (SeedRatio == 0, SeedTime == None) is NOT assumed
 *     to finish: HandleSeedingFinished has no WF.
 *   - Spontaneous faults (HandleSessionStartedErr, live HandleSessionError,
 *     HandleVerifyDoneFail, HandleFinalizeDoneFail), user controls, progress
 *     updates, and EngineBeginClose have no WF. Only forward progress, stop
 *     and already-queued callback drains, and RetryFailedPersist carry WF,
 *     preventing error-escape liveness vacuity.
 *   - AllowShutdown = FALSE eliminates EngineBeginClose deadlock masking.
 *
 * Status, retired defects (TLA-10/15/16/17/20/21), boundary gaps, mutation
 * probes, and invariant-to-test links live in docs/tla/manifest.json.
 ***************************************************************************)

EXTENDS Integers, FiniteSets

CONSTANTS HttpTasks, BtTasks, MaxConcurrent, MaxGen, MaxRepoFails,
          AllowVerify, AllowRecheck, AllowProgress, AllowSyncStartFail, AllowShutdown

ASSUME /\ HttpTasks \subseteq Nat /\ BtTasks \subseteq Nat /\ HttpTasks \cap BtTasks = {} /\ (HttpTasks \cup BtTasks) /= {}
       /\ MaxConcurrent \in Nat /\ MaxConcurrent >= 1 /\ MaxGen \in Nat /\ MaxGen >= 2 /\ MaxRepoFails \in Nat
       /\ {AllowVerify, AllowRecheck, AllowProgress, AllowSyncStartFail, AllowShutdown} \subseteq BOOLEAN

Tasks          == HttpTasks \cup BtTasks
Gens           == 1..MaxGen
OptGens        == 0..MaxGen
ActiveStates   == {"Resolving", "Active", "Verifying", "Seeding"}
PausableStates == {"Pending"} \cup ActiveStates
TerminalStates == {"Completed", "Error", "Removed"}
TransferStates == {"Resolving", "Active", "Seeding"}
SlotStates     == {"Resolving", "Active", "Verifying", "Finalizing"}
TaskStates     == {"Pending", "Paused", "Finalizing"} \cup ActiveStates \cup TerminalStates
SessStates     == {"Idle", "Starting", "Running", "Parked", "Errored", "Stopping", "Stopped"}
DeferredKinds  == {"None", "Pause", "PauseBE", "Remove"}
ShutdownPhases == {"Open", "OpDraining", "ShuttingDown", "Drained"}
FinRetryKinds  == {"FinalizeOk", "FinalizeFail"}
ErrRetryKinds  == {"StartErr", "SessionError", "VerifyFail", "FinalizeFail"}
PersistRetryKinds == {"None", "StartErr", "DownloadFinished", "SeedingFinished",
                      "SessionError", "VerifyOk", "VerifyFail"} \cup FinRetryKinds
LiveStopStates == {"Running", "Parked", "Errored"}
RecheckKinds    == {"None", "Fin", "Unfin"}
EmptyAct        == [sess |-> 0, hasSess |-> FALSE, verify |-> 0, fin |-> 0, recheck |-> "None"]
EmptyCtrl      == [kind |-> "None", blocked |-> FALSE]

VARIABLES hasChecksum, completedAt, taskState, gen, act,
          ctrl, dirty, btFinErr, persistRetry,
          sessState, verifiers, finalizers, pendingCb,
          sched, shutdownPhase, repoFailsLeft

metaVars  == <<hasChecksum, completedAt>>
genVars   == <<gen, act>>
ctrlVars  == <<ctrl, dirty, btFinErr, persistRetry>>
asyncVars == <<sessState, verifiers, finalizers, pendingCb>>
sysVars   == <<sched, shutdownPhase, repoFailsLeft>>
stateVars == <<metaVars, taskState, genVars, ctrlVars, asyncVars>>
vars      == <<stateVars, sysVars>>

(* Domain, Reservation & Shared Transition Helpers *)

IsOpen    == shutdownPhase \in {"Open", "OpDraining"}
IsClosing == shutdownPhase \in {"ShuttingDown", "Drained"}
ConsumesSlot(s) == s \in SlotStates
IsResumeSeedingWith(t, comp) == comp[t] /\ t \in BtTasks
IsResumeSeeding(t) == IsResumeSeedingWith(t, completedAt)
IsDrainingWith(t, ss, vers) == (\E g \in Gens : ss[t][g] \in {"Starting", "Stopping"}) \/ vers[t] /= {}
IsDraining(t) == IsDrainingWith(t, sessState, verifiers)
SlotHoldersWith(st, ac) ==
    Cardinality({t \in Tasks : st[t] \in {"Resolving", "Active"} \/ (st[t] \in {"Verifying", "Finalizing"} /\ ac[t].recheck = "None")})
SlotHolders == SlotHoldersWith(taskState, act)
DrainingBefore(t, st, comp, ss, vers) ==
    Cardinality({u \in Tasks : u < t /\ st[u] = "Pending" /\ ~IsResumeSeedingWith(u, comp) /\ IsDrainingWith(u, ss, vers)})
CanScheduleWith(t, st, ac, comp, gn, ss, vers) ==
    /\ st[t] = "Pending" /\ ~IsDrainingWith(t, ss, vers) /\ gn[t].seq < MaxGen
    /\ IsResumeSeedingWith(t, comp) \/ SlotHoldersWith(st, ac) + DrainingBefore(t, st, comp, ss, vers) < MaxConcurrent
CanSchedule(t) == CanScheduleWith(t, taskState, act, completedAt, gen, sessState, verifiers)
IsFirstSchedulable(t) == CanSchedule(t) /\ \A u \in Tasks : u < t => ~CanSchedule(u)
TriggerSched(phase, st, cur) ==
    IF phase \in {"Open", "OpDraining"} /\ \E u \in Tasks : st[u] = "Pending" THEN [needed |-> TRUE, retry |-> cur.retry] ELSE cur
DrainComplete(ss, vers, fins, retries) ==
    \A t \in Tasks : (\A g \in Gens : ss[t][g] \notin {"Starting", "Stopping"}) /\ vers[t] = {} /\ fins[t] = {} /\ retries[t] \notin FinRetryKinds
NextPhase(cur, ss, vers, fins, retries) == IF cur = "ShuttingDown" /\ DrainComplete(ss, vers, fins, retries) THEN "Drained" ELSE cur
StopSess(t, ss, a) == IF a.hasSess /\ a.sess > 0 /\ ss[t][a.sess] \in LiveStopStates THEN [ss EXCEPT ![t][a.sess] = "Stopping"] ELSE ss
QueueCb(t, cbs, a) == IF a.hasSess /\ a.sess > 0 THEN [cbs EXCEPT ![t] = @ \cup {a.sess}] ELSE cbs
DropHttpSess(t, a) == IF t \in HttpTasks THEN [a EXCEPT !.sess = 0, !.hasSess = FALSE] ELSE a
ClearSessVerify(a) == [a EXCEPT !.sess = 0, !.hasSess = FALSE, !.verify = 0, !.recheck = "None"]
EvictIf(t, evict)  == IF evict THEN [gen EXCEPT ![t].evicted = gen[t].seq] ELSE gen
SpendFail          == repoFailsLeft > 0 /\ repoFailsLeft' = repoFailsLeft - 1
FailNoop           == SpendFail /\ UNCHANGED <<stateVars, sched, shutdownPhase>>
FailEnqueue(t, kind, nss, nv, nf, cbs) ==
    /\ SpendFail /\ persistRetry' = [persistRetry EXCEPT ![t] = kind]
    /\ sessState' = nss /\ verifiers' = nv /\ finalizers' = nf /\ pendingCb' = cbs
    /\ UNCHANGED <<metaVars, taskState, genVars, ctrl, dirty, btFinErr, sched, shutdownPhase>>

CommitExit(t, target, evict, clearRetry, baseSess, baseCbs, nextVer) ==
    LET a == act[t]  ns == [taskState EXCEPT ![t] = target] IN
    /\ taskState' = ns /\ gen' = EvictIf(t, evict) /\ act' = [act EXCEPT ![t] = ClearSessVerify(a)]
    /\ dirty' = [dirty EXCEPT ![t] = FALSE]
    /\ persistRetry' = IF clearRetry THEN [persistRetry EXCEPT ![t] = "None"] ELSE persistRetry
    /\ sessState' = StopSess(t, baseSess, a) /\ verifiers' = nextVer /\ pendingCb' = QueueCb(t, baseCbs, a)
    /\ sched' = IF ConsumesSlot(taskState[t]) THEN TriggerSched(shutdownPhase, ns, sched) ELSE sched
    /\ UNCHANGED <<metaVars, ctrl, btFinErr, finalizers, shutdownPhase, repoFailsLeft>>

CommitEnterFinalizing(t, g, nextVer, resumeBT, clearRetry) ==
    /\ taskState' = [taskState EXCEPT ![t] = "Finalizing"]
    /\ act' = [act EXCEPT ![t] = [DropHttpSess(t, @) EXCEPT !.verify = 0, !.fin = g]]
    /\ dirty' = [dirty EXCEPT ![t] = FALSE] /\ verifiers' = nextVer /\ finalizers' = [finalizers EXCEPT ![t] = @ \cup {g}]
    /\ persistRetry' = IF clearRetry THEN [persistRetry EXCEPT ![t] = "None"] ELSE persistRetry
    /\ sessState' = IF t \in HttpTasks /\ act[t].recheck = "None" THEN [sessState EXCEPT ![t][g] = "Stopped"]
                    ELSE IF resumeBT THEN [sessState EXCEPT ![t][g] = "Running"] ELSE sessState
    /\ UNCHANGED <<metaVars, gen, ctrl, btFinErr, pendingCb, sysVars>>

CommitEnterVerifying(t, g, resumeBT, clearRetry) ==
    /\ taskState' = [taskState EXCEPT ![t] = "Verifying"] /\ act' = [act EXCEPT ![t].verify = g]
    /\ dirty' = [dirty EXCEPT ![t] = FALSE] /\ verifiers' = [verifiers EXCEPT ![t] = @ \cup {g}]
    /\ persistRetry' = IF clearRetry THEN [persistRetry EXCEPT ![t] = "None"] ELSE persistRetry
    /\ sessState' = IF t \in HttpTasks THEN [sessState EXCEPT ![t][g] = "Parked"]
                    ELSE IF resumeBT THEN [sessState EXCEPT ![t][g] = "Running"] ELSE sessState
    /\ UNCHANGED <<metaVars, gen, ctrl, btFinErr, finalizers, pendingCb, sysVars>>

CommitFinalize(t, ok, nextFins, nextRetry) ==
    LET isBT == t \in BtTasks  btDead == ok /\ isBT /\ btFinErr[t] /\ IsOpen
        noLiveBT == ok /\ isBT /\ ~btDead /\ act[t].sess = 0 /\ IsOpen
        base == IF ~ok THEN "Error" ELSE IF ~isBT THEN "Completed" ELSE IF btDead THEN "Error"
                ELSE IF noLiveBT THEN (IF gen[t].seq < MaxGen THEN "Pending" ELSE "Paused") ELSE "Seeding"
        def == IF IsClosing \/ (shutdownPhase = "OpDraining" /\ ctrl[t].kind /= "PauseBE") THEN "None" ELSE ctrl[t].kind
        finSt == IF def = "Remove" THEN "Removed"
                 ELSE IF def \in {"Pause", "PauseBE"} /\ base \in {"Seeding", "Pending"} THEN "Paused" ELSE base
        stopS == ~ok \/ (isBT /\ (btDead \/ (def /= "None" /\ base = "Seeding")))
        a == act[t]  ns == [taskState EXCEPT ![t] = finSt]
        nss == IF stopS THEN StopSess(t, sessState, a) ELSE sessState
        np == NextPhase(shutdownPhase, nss, verifiers, nextFins, nextRetry) IN
    /\ taskState' = ns /\ completedAt' = IF ok THEN [completedAt EXCEPT ![t] = TRUE] ELSE completedAt
    /\ gen' = EvictIf(t, finSt \in TerminalStates)
    /\ act' = [act EXCEPT ![t] = IF stopS \/ noLiveBT THEN EmptyAct ELSE [@ EXCEPT !.fin = 0, !.recheck = "None"]]
    /\ ctrl' = [ctrl EXCEPT ![t] = EmptyCtrl] /\ dirty' = [dirty EXCEPT ![t] = FALSE] /\ btFinErr' = [btFinErr EXCEPT ![t] = FALSE]
    /\ persistRetry' = nextRetry /\ sessState' = nss /\ finalizers' = nextFins
    /\ pendingCb' = IF stopS THEN QueueCb(t, pendingCb, a) ELSE pendingCb
    /\ shutdownPhase' = np /\ sched' = TriggerSched(np, ns, sched) /\ UNCHANGED <<hasChecksum, verifiers, repoFailsLeft>>

CommitSeedingDone(t, g, stopLive, clearRetry) ==
    /\ taskState' = [taskState EXCEPT ![t] = "Completed"] /\ completedAt' = [completedAt EXCEPT ![t] = TRUE]
    /\ gen' = EvictIf(t, TRUE) /\ act' = [act EXCEPT ![t] = ClearSessVerify(@)] /\ dirty' = [dirty EXCEPT ![t] = FALSE]
    /\ persistRetry' = IF clearRetry THEN [persistRetry EXCEPT ![t] = "None"] ELSE persistRetry
    /\ sessState' = IF stopLive THEN [sessState EXCEPT ![t][g] = "Stopping"] ELSE sessState
    /\ pendingCb' = IF stopLive THEN QueueCb(t, pendingCb, act[t]) ELSE pendingCb
    /\ UNCHANGED <<hasChecksum, ctrl, btFinErr, verifiers, finalizers, sysVars>>

(* Initial State *)

InitHasChecksum ==
    IF ~AllowVerify THEN {[t \in Tasks |-> FALSE]}
    ELSE IF BtTasks /= {} /\ HttpTasks /= {} THEN {[t \in Tasks |-> t \in BtTasks], [t \in Tasks |-> t \in HttpTasks]}
    ELSE {[t \in Tasks |-> TRUE], [t \in Tasks |-> FALSE]}

Init ==
    /\ hasChecksum \in InitHasChecksum /\ completedAt = [t \in Tasks |-> FALSE] /\ taskState = [t \in Tasks |-> "Pending"]
    /\ gen = [t \in Tasks |-> [seq |-> 0, evicted |-> 0]] /\ act = [t \in Tasks |-> EmptyAct]
    /\ ctrl = [t \in Tasks |-> EmptyCtrl] /\ dirty = [t \in Tasks |-> FALSE] /\ btFinErr = [t \in Tasks |-> FALSE]
    /\ persistRetry = [t \in Tasks |-> "None"] /\ sessState = [t \in Tasks |-> [g \in Gens |-> "Idle"]]
    /\ verifiers = [t \in Tasks |-> {}] /\ finalizers = [t \in Tasks |-> {}] /\ pendingCb = [t \in Tasks |-> {}]
    /\ sched = [needed |-> TRUE, retry |-> FALSE] /\ shutdownPhase = "Open" /\ repoFailsLeft = MaxRepoFails

(* 1. Queue Scheduling, Session Callbacks, Verifier, Finalizer & Retry *)

ScheduleNext(t) ==
    /\ IsOpen /\ sched.needed /\ IsFirstSchedulable(t)
    /\ LET g == gen[t].seq + 1  ng == [gen EXCEPT ![t].seq = g]
           ns == [taskState EXCEPT ![t] = IF IsResumeSeeding(t) THEN "Seeding" ELSE "Resolving"]
           nc == IF IsResumeSeeding(t) THEN completedAt ELSE [completedAt EXCEPT ![t] = FALSE]
           StartWith(ssVal, cbs) == LET nss == [sessState EXCEPT ![t][g] = ssVal] IN
               /\ taskState' = ns /\ completedAt' = nc /\ gen' = ng /\ sessState' = nss /\ pendingCb' = cbs
               /\ act' = [act EXCEPT ![t] = [@ EXCEPT !.sess = g, !.hasSess = FALSE]]
               /\ dirty' = [dirty EXCEPT ![t] = FALSE] /\ btFinErr' = [btFinErr EXCEPT ![t] = FALSE]
               /\ sched' = [needed |-> \E u \in Tasks : CanScheduleWith(u, ns, act', nc, ng, nss, verifiers), retry |-> FALSE]
               /\ UNCHANGED <<hasChecksum, ctrl, persistRetry, verifiers, finalizers, shutdownPhase, repoFailsLeft>> IN
       \/ StartWith("Starting", pendingCb)
       \/ (AllowSyncStartFail /\ StartWith("Stopped", [pendingCb EXCEPT ![t] = @ \cup {g}]))
       \/ (SpendFail /\ sched' = [needed |-> FALSE, retry |-> TRUE] /\ UNCHANGED <<stateVars, shutdownPhase>>)

ScheduleSweepNoop ==
    /\ IsOpen /\ sched.needed /\ \A u \in Tasks : ~CanSchedule(u)
    /\ sched' = [needed |-> FALSE, retry |-> FALSE] /\ UNCHANGED <<stateVars, shutdownPhase, repoFailsLeft>>

\* cov:allow-MaxRepoFails-only
ScheduleRetryTick ==
    IsOpen /\ sched.retry /\ sched' = [needed |-> TRUE, retry |-> FALSE] /\ UNCHANGED <<stateVars, shutdownPhase, repoFailsLeft>>

HandleSessionStartedOk(t, g) ==
    /\ sessState[t][g] = "Starting"
    /\ IF taskState[t] = "Removed" \/ act[t].sess /= g \/ IsClosing
       THEN /\ sessState' = [sessState EXCEPT ![t][g] = "Stopping"]
            /\ UNCHANGED <<metaVars, taskState, genVars, ctrlVars, verifiers, finalizers, pendingCb, sysVars>>
       ELSE /\ sessState' = [sessState EXCEPT ![t][g] = "Running"] /\ act' = [act EXCEPT ![t].hasSess = TRUE]
            /\ UNCHANGED <<metaVars, taskState, gen, ctrlVars, verifiers, finalizers, pendingCb, sysVars>>

HandleSessionStartedErr(t, g) ==
    /\ sessState[t][g] = "Starting"
    /\ LET nss == [sessState EXCEPT ![t][g] = "Stopped"] IN
       IF taskState[t] = "Removed" \/ act[t].sess /= g \/ IsClosing
       THEN LET np == NextPhase(shutdownPhase, nss, verifiers, finalizers, persistRetry) IN
            /\ sessState' = nss /\ shutdownPhase' = np
            /\ sched' = IF taskState[t] \notin TerminalStates /\ ~IsDrainingWith(t, nss, verifiers) THEN TriggerSched(np, taskState, sched) ELSE sched
            /\ UNCHANGED <<metaVars, taskState, genVars, ctrlVars, verifiers, finalizers, pendingCb, repoFailsLeft>>
       ELSE \/ CommitExit(t, "Error", TRUE, FALSE, nss, pendingCb, verifiers)
            \/ FailEnqueue(t, "StartErr", nss, verifiers, finalizers, pendingCb)

HandleSessionMetadata(t, g) ==
    /\ IsOpen /\ act[t].sess = g /\ sessState[t][g] = "Running" /\ taskState[t] = "Resolving" /\ persistRetry[t] = "None"
    /\ \/ /\ taskState' = [taskState EXCEPT ![t] = "Active"] /\ dirty' = [dirty EXCEPT ![t] = FALSE]
          /\ UNCHANGED <<metaVars, genVars, ctrl, btFinErr, persistRetry, asyncVars, sysVars>>
       \/ FailNoop

HandleSessionProgress(t, g) ==
    /\ AllowProgress /\ IsOpen /\ act[t].sess = g /\ sessState[t][g] = "Running"
    /\ taskState[t] \in TransferStates /\ persistRetry[t] = "None" /\ ~dirty[t]
    /\ dirty' = [dirty EXCEPT ![t] = TRUE] /\ UNCHANGED <<metaVars, taskState, genVars, ctrl, btFinErr, persistRetry, asyncVars, sysVars>>

HandleSessionCompleted(t, g) ==
    /\ IsOpen /\ act[t].sess = g /\ sessState[t][g] = "Running" /\ taskState[t] = "Active" /\ persistRetry[t] = "None"
    /\ \/ (IF hasChecksum[t] THEN AllowVerify /\ CommitEnterVerifying(t, g, FALSE, FALSE)
           ELSE CommitEnterFinalizing(t, g, verifiers, FALSE, FALSE))
       \/ ((hasChecksum[t] => AllowVerify)
           /\ FailEnqueue(t, "DownloadFinished", [sessState EXCEPT ![t][g] = "Parked"], verifiers, finalizers, pendingCb))

\* cov:allow-BtTasks-only
HandleSeedingFinished(t, g) ==
    /\ IsOpen /\ act[t].sess = g /\ sessState[t][g] = "Running" /\ taskState[t] = "Seeding" /\ persistRetry[t] = "None"
    /\ \/ CommitSeedingDone(t, g, TRUE, FALSE)
       \/ FailEnqueue(t, "SeedingFinished", [sessState EXCEPT ![t][g] = "Parked"], verifiers, finalizers, pendingCb)

HandleSessionError(t, g) ==
    LET fromQ == g \in pendingCb[t]  fromL == sessState[t][g] = "Running" /\ act[t].sess = g /\ IsOpen IN
    /\ (fromQ \/ fromL)
    /\ IF taskState[t] = "Removed" \/ IsClosing \/ act[t].sess /= g
       THEN /\ fromQ /\ pendingCb' = [pendingCb EXCEPT ![t] = @ \ {g}]
            /\ UNCHANGED <<metaVars, taskState, genVars, ctrlVars, sessState, verifiers, finalizers, sysVars>>
       ELSE IF taskState[t] = "Finalizing"
       THEN fromL /\ t \in BtTasks /\ sessState' = [sessState EXCEPT ![t][g] = "Errored"] /\ btFinErr' = [btFinErr EXCEPT ![t] = TRUE]
            /\ UNCHANGED <<metaVars, taskState, genVars, ctrl, dirty, persistRetry, verifiers, finalizers, pendingCb, sysVars>>
       ELSE LET cbs == IF fromQ THEN [pendingCb EXCEPT ![t] = @ \ {g}] ELSE pendingCb
                nss == IF act[t].hasSess THEN [sessState EXCEPT ![t][g] = "Errored"] ELSE sessState IN
            /\ taskState[t] \in ActiveStates /\ persistRetry[t] = "None"
            /\ (CommitExit(t, "Error", TRUE, FALSE, sessState, cbs, verifiers)
                \/ FailEnqueue(t, "SessionError", nss, verifiers, finalizers, cbs))

HandleSessionStopped(t, g) ==
    /\ sessState[t][g] = "Stopping" /\ g \notin pendingCb[t]
    /\ LET nss == [sessState EXCEPT ![t][g] = "Stopped"]  np == NextPhase(shutdownPhase, nss, verifiers, finalizers, persistRetry)
           canSnap == g > gen[t].evicted /\ g = gen[t].seq /\ act[t].sess = 0
                      /\ taskState[t] \in {"Pending", "Paused", "Resolving", "Active"} IN
       /\ sessState' = nss /\ shutdownPhase' = np
       /\ sched' = IF taskState[t] \notin TerminalStates /\ ~IsDrainingWith(t, nss, verifiers) THEN TriggerSched(np, taskState, sched) ELSE sched
       /\ \/ (dirty' = (IF canSnap THEN [dirty EXCEPT ![t] = FALSE] ELSE dirty) /\ UNCHANGED repoFailsLeft)
          \/ (canSnap /\ SpendFail /\ dirty' = [dirty EXCEPT ![t] = TRUE])
       /\ UNCHANGED <<metaVars, taskState, genVars, ctrl, btFinErr, persistRetry, verifiers, finalizers, pendingCb>>

\* cov:allow-AllowVerify-only
HandleVerifyDoneOk(t, g) ==
    /\ g \in verifiers[t]
    /\ LET nv == [verifiers EXCEPT ![t] = @ \ {g}] IN
       IF act[t].verify /= g \/ IsClosing
       THEN /\ verifiers' = nv /\ shutdownPhase' = NextPhase(shutdownPhase, sessState, nv, finalizers, persistRetry) /\ UNCHANGED <<metaVars, taskState, genVars, ctrlVars, sessState, finalizers, pendingCb, repoFailsLeft>>
            /\ sched' = IF IsOpen /\ taskState[t] \notin TerminalStates /\ ~IsDrainingWith(t, sessState, nv) THEN TriggerSched(shutdownPhase, taskState, sched) ELSE sched
       ELSE taskState[t] = "Verifying" /\ persistRetry[t] = "None"
            /\ (\/ (act[t].recheck = "None" /\ CommitEnterFinalizing(t, g, nv, FALSE, FALSE))
                \/ (act[t].recheck = "Fin" /\ CommitExit(t, "Completed", TRUE, FALSE, sessState, pendingCb, nv))
                \/ (act[t].recheck = "Unfin" /\ (CommitEnterFinalizing(t, g, nv, FALSE, FALSE) \/ CommitExit(t, "Paused", FALSE, FALSE, sessState, pendingCb, nv)))
                \/ FailEnqueue(t, "VerifyOk", sessState, nv, finalizers, pendingCb))

\* cov:allow-AllowVerify-only
HandleVerifyDoneFail(t, g) ==
    /\ g \in verifiers[t] /\ act[t].verify = g /\ IsOpen /\ taskState[t] = "Verifying" /\ persistRetry[t] = "None"
    /\ LET nv == [verifiers EXCEPT ![t] = @ \ {g}]
           ns == [taskState EXCEPT ![t] = "Error"] IN
       \/ /\ taskState' = ns
          /\ completedAt' \in IF act[t].recheck = "Fin" THEN {completedAt, [completedAt EXCEPT ![t] = FALSE]} ELSE {completedAt}
          /\ gen' = EvictIf(t, TRUE) /\ act' = [act EXCEPT ![t] = ClearSessVerify(@)]
          /\ dirty' = [dirty EXCEPT ![t] = FALSE] /\ persistRetry' = [persistRetry EXCEPT ![t] = "None"]
          /\ sessState' = StopSess(t, sessState, act[t]) /\ verifiers' = nv /\ pendingCb' = QueueCb(t, pendingCb, act[t])
          /\ sched' = TriggerSched(shutdownPhase, ns, sched)
          /\ UNCHANGED <<hasChecksum, ctrl, btFinErr, finalizers, shutdownPhase, repoFailsLeft>>
       \/ FailEnqueue(t, "VerifyFail", sessState, nv, finalizers, pendingCb)

HandleFinalizeDoneOk(t, g) ==
    /\ g \in finalizers[t] /\ act[t].fin = g /\ taskState[t] = "Finalizing" /\ persistRetry[t] = "None"
    /\ LET nf == [finalizers EXCEPT ![t] = @ \ {g}] IN
       CommitFinalize(t, TRUE, nf, persistRetry) \/ FailEnqueue(t, "FinalizeOk", sessState, verifiers, nf, pendingCb)

HandleFinalizeDoneFail(t, g) ==
    /\ g \in finalizers[t] /\ act[t].fin = g /\ taskState[t] = "Finalizing" /\ persistRetry[t] = "None"
    /\ LET nf == [finalizers EXCEPT ![t] = @ \ {g}] IN
       \/ /\ shutdownPhase = "ShuttingDown" /\ act' = [act EXCEPT ![t].fin = 0] /\ ctrl' = [ctrl EXCEPT ![t] = EmptyCtrl]
          /\ finalizers' = nf /\ shutdownPhase' = NextPhase(shutdownPhase, sessState, verifiers, nf, persistRetry)
          /\ UNCHANGED <<metaVars, taskState, gen, dirty, btFinErr, persistRetry, sessState, verifiers, pendingCb, sched, repoFailsLeft>>
       \/ CommitFinalize(t, FALSE, nf, persistRetry)
       \/ FailEnqueue(t, "FinalizeFail", sessState, verifiers, nf, pendingCb)

\* cov:allow-MaxRepoFails-only
RetryFailedPersist(t) ==
    /\ persistRetry[t] /= "None"
    /\ LET k == persistRetry[t]  nr == [persistRetry EXCEPT ![t] = "None"]  g == act[t].sess IN
       \/ ((k \in FinRetryKinds \/ IsOpen) /\ FailNoop)
       \/ CASE k = "StartErr"         -> IsOpen /\ taskState[t] \in {"Resolving", "Seeding"}
                                         /\ CommitExit(t, "Error", TRUE, TRUE, sessState, pendingCb, verifiers)
            [] k = "DownloadFinished" -> IsOpen /\ taskState[t] = "Active"
                                         /\ IF hasChecksum[t] THEN CommitEnterVerifying(t, g, TRUE, TRUE)
                                            ELSE CommitEnterFinalizing(t, g, verifiers, TRUE, TRUE)
            [] k = "SeedingFinished"  -> IsOpen /\ taskState[t] = "Seeding" /\ CommitSeedingDone(t, g, TRUE, TRUE)
            [] k = "SessionError"     -> IsOpen /\ taskState[t] \in ActiveStates
                                         /\ CommitExit(t, "Error", TRUE, TRUE, sessState, pendingCb, verifiers)
            [] k = "VerifyOk"         -> IsOpen /\ taskState[t] = "Verifying"
                                         /\ (CASE act[t].recheck = "None"  -> CommitEnterFinalizing(t, act[t].verify, verifiers, FALSE, TRUE)
                                               [] act[t].recheck = "Fin"   -> CommitExit(t, "Completed", TRUE, TRUE, sessState, pendingCb, verifiers)
                                               [] act[t].recheck = "Unfin" -> (CommitEnterFinalizing(t, act[t].verify, verifiers, FALSE, TRUE)
                                                                               \/ CommitExit(t, "Paused", FALSE, TRUE, sessState, pendingCb, verifiers)))
            [] k = "VerifyFail"       -> IsOpen /\ taskState[t] = "Verifying"
                                         /\ taskState' = [taskState EXCEPT ![t] = "Error"]
                                         /\ completedAt' \in (IF act[t].recheck = "Fin" THEN {completedAt, [completedAt EXCEPT ![t] = FALSE]} ELSE {completedAt})
                                         /\ gen' = EvictIf(t, TRUE) /\ act' = [act EXCEPT ![t] = ClearSessVerify(@)]
                                         /\ dirty' = [dirty EXCEPT ![t] = FALSE] /\ persistRetry' = nr
                                         /\ sessState' = StopSess(t, sessState, act[t]) /\ pendingCb' = QueueCb(t, pendingCb, act[t])
                                         /\ sched' = TriggerSched(shutdownPhase, [taskState EXCEPT ![t] = "Error"], sched)
                                         /\ UNCHANGED <<hasChecksum, ctrl, btFinErr, verifiers, finalizers, shutdownPhase, repoFailsLeft>>
            [] k = "FinalizeOk"       -> taskState[t] = "Finalizing" /\ CommitFinalize(t, TRUE, finalizers, nr)
            [] k = "FinalizeFail"     -> taskState[t] = "Finalizing" /\ CommitFinalize(t, FALSE, finalizers, nr)

(* 2. User Controls & Two-Stage Engine.Close / Scheduler.Shutdown *)

UserStopOrDefer(t, kind, target, evict) ==
    IF taskState[t] = "Finalizing" THEN
        /\ act[t].fin /= 0 /\ ctrl[t].kind = "None" /\ ctrl' = [ctrl EXCEPT ![t] = [kind |-> kind, blocked |-> TRUE]]
        /\ UNCHANGED <<metaVars, taskState, genVars, dirty, btFinErr, persistRetry, asyncVars, sysVars>>
    ELSE IF taskState[t] \notin ActiveStates THEN
        LET ns == [taskState EXCEPT ![t] = target] IN
        /\ taskState' = ns /\ dirty' = [dirty EXCEPT ![t] = FALSE] /\ gen' = EvictIf(t, evict)
        /\ sched' = IF taskState[t] = "Pending" /\ IsDraining(t) THEN TriggerSched(shutdownPhase, ns, sched) ELSE sched
        /\ UNCHANGED <<metaVars, act, ctrl, btFinErr, persistRetry, asyncVars, shutdownPhase, repoFailsLeft>>
    ELSE CommitExit(t, target, evict, TRUE, sessState, pendingCb, verifiers) \/ FailNoop

UserPause(t)   == shutdownPhase = "Open" /\ taskState[t] \in PausableStates \cup {"Finalizing"} /\ UserStopOrDefer(t, "Pause", "Paused", FALSE)
UserRemove(t)  == shutdownPhase = "Open" /\ taskState[t] /= "Removed" /\ UserStopOrDefer(t, "Remove", "Removed", TRUE)
UserUnpause(t) ==
    /\ shutdownPhase = "Open" /\ taskState[t] \in {"Paused", "Error"} /\ gen[t].seq < MaxGen
    /\ taskState' = [taskState EXCEPT ![t] = "Pending"] /\ dirty' = [dirty EXCEPT ![t] = FALSE]
    /\ sched' = [needed |-> TRUE, retry |-> sched.retry]
    /\ UNCHANGED <<metaVars, genVars, ctrl, btFinErr, persistRetry, asyncVars, shutdownPhase, repoFailsLeft>>

UserRecheck(t) ==
    /\ AllowVerify /\ AllowRecheck /\ shutdownPhase = "Open" /\ taskState[t] \in {"Completed", "Error", "Paused"}
    /\ ~IsDraining(t) /\ act[t] = EmptyAct /\ gen[t].seq < MaxGen
    /\ LET g == gen[t].seq + 1
           rk == IF completedAt[t] THEN "Fin" ELSE "Unfin" IN
       /\ taskState' = [taskState EXCEPT ![t] = "Verifying"]
       /\ gen' = [gen EXCEPT ![t].seq = g]
       /\ act' = [act EXCEPT ![t] = [sess |-> 0, hasSess |-> FALSE, verify |-> g, fin |-> 0, recheck |-> rk]]
       /\ verifiers' = [verifiers EXCEPT ![t] = @ \cup {g}]
       /\ dirty' = [dirty EXCEPT ![t] = FALSE]
       /\ UNCHANGED <<metaVars, ctrl, btFinErr, persistRetry, sessState, finalizers, pendingCb, sysVars>>

ApplyPauseAll(skip) ==
    LET doP(t) == t \notin skip /\ taskState[t] \in PausableStates  doS(t) == t \notin skip /\ taskState[t] \in ActiveStates
        ns == [t \in Tasks |-> IF doP(t) THEN "Paused" ELSE taskState[t]] IN
    /\ taskState' = ns /\ act' = [t \in Tasks |-> IF doS(t) THEN ClearSessVerify(act[t]) ELSE act[t]]
    /\ ctrl' = [t \in Tasks |-> IF taskState[t] = "Finalizing" /\ act[t].fin /= 0 /\ ctrl[t].kind = "None"
                                THEN [kind |-> "PauseBE", blocked |-> FALSE] ELSE ctrl[t]]
    /\ dirty' = [t \in Tasks |-> IF doP(t) THEN FALSE ELSE dirty[t]]
    /\ persistRetry' = [t \in Tasks |-> IF doS(t) THEN "None" ELSE persistRetry[t]]
    /\ sessState' = [t \in Tasks |-> [g \in Gens |->
           IF doS(t) /\ act[t].hasSess /\ act[t].sess = g /\ sessState[t][g] \in LiveStopStates
           THEN "Stopping" ELSE sessState[t][g]]]
    /\ pendingCb' = [t \in Tasks |-> IF doS(t) /\ act[t].hasSess /\ act[t].sess > 0 THEN pendingCb[t] \cup {act[t].sess} ELSE pendingCb[t]]
    /\ sched' = IF skip = {} THEN [needed |-> FALSE, retry |-> sched.retry] ELSE TriggerSched(shutdownPhase, ns, sched)
    /\ UNCHANGED <<metaVars, gen, btFinErr, verifiers, finalizers, shutdownPhase>>

UserPauseAll ==
    /\ shutdownPhase = "Open"
    /\ \E t \in Tasks : taskState[t] \in PausableStates \/ (taskState[t] = "Finalizing" /\ act[t].fin /= 0 /\ ctrl[t].kind = "None")
    /\ \/ (ApplyPauseAll({}) /\ UNCHANGED repoFailsLeft)
       \/ /\ SpendFail
          /\ \E p \in Tasks : taskState[p] = "Pending" /\ (\E o \in Tasks \ {p} : taskState[o] \in PausableStates) /\ ApplyPauseAll({p})

ApplyBeginShutdown ==
    LET nss == [t \in Tasks |-> [g \in Gens |->
            IF act[t].hasSess /\ act[t].sess = g /\ sessState[t][g] \in LiveStopStates
            THEN "Stopping" ELSE sessState[t][g]]]
        nr == [t \in Tasks |-> IF persistRetry[t] \in FinRetryKinds THEN persistRetry[t] ELSE "None"] IN
    /\ act' = [t \in Tasks |-> [act[t] EXCEPT !.sess = 0, !.hasSess = FALSE, !.verify = 0, !.recheck = IF taskState[t] = "Verifying" THEN "None" ELSE @]]
    /\ ctrl' = [t \in Tasks |-> IF taskState[t] = "Finalizing" /\ act[t].fin /= 0 THEN ctrl[t] ELSE EmptyCtrl]
    /\ persistRetry' = nr /\ sessState' = nss /\ sched' = [needed |-> FALSE, retry |-> FALSE]
    /\ shutdownPhase' = NextPhase("ShuttingDown", nss, verifiers, finalizers, nr)
    /\ UNCHANGED <<metaVars, taskState, gen, dirty, btFinErr, verifiers, finalizers, pendingCb, repoFailsLeft>>

EngineBeginClose ==
    /\ AllowShutdown /\ shutdownPhase = "Open"
    /\ IF \E t \in Tasks : ctrl[t].blocked
       THEN shutdownPhase' = "OpDraining" /\ UNCHANGED <<stateVars, sched, repoFailsLeft>>
       ELSE ApplyBeginShutdown

\* cov:allow-AllowShutdown-only
OpCallerCancelRelease(t) ==
    /\ shutdownPhase = "OpDraining" /\ ctrl[t].blocked /\ ctrl' = [ctrl EXCEPT ![t].blocked = FALSE]
    /\ UNCHANGED <<metaVars, taskState, genVars, dirty, btFinErr, persistRetry, asyncVars, sysVars>>

\* cov:allow-AllowShutdown-only
OpLifecycleDrainedToShutdown == shutdownPhase = "OpDraining" /\ (\A t \in Tasks : ~ctrl[t].blocked) /\ ApplyBeginShutdown

TerminalStutter ==
    /\ \/ (shutdownPhase = "Drained" /\ \A t \in Tasks : verifiers[t] = {} /\ pendingCb[t] = {} /\ persistRetry[t] = "None")
       \/ (~AllowShutdown /\ shutdownPhase = "Open" /\ ~sched.needed /\ ~sched.retry
           /\ \A t \in Tasks : taskState[t] = "Removed" /\ ~IsDraining(t) /\ verifiers[t] = {}
                               /\ finalizers[t] = {} /\ pendingCb[t] = {} /\ persistRetry[t] = "None")
    /\ UNCHANGED vars

(* Next-State Relation & Fairness *)

Next ==
    \/ ScheduleSweepNoop \/ ScheduleRetryTick \/ UserPauseAll \/ EngineBeginClose \/ OpLifecycleDrainedToShutdown \/ TerminalStutter
    \/ \E t \in Tasks : ScheduleNext(t) \/ RetryFailedPersist(t) \/ OpCallerCancelRelease(t) \/ UserPause(t) \/ UserUnpause(t) \/ UserRemove(t) \/ UserRecheck(t)
    \/ \E t \in Tasks, g \in Gens :
           HandleSessionStartedOk(t, g) \/ HandleSessionStartedErr(t, g) \/ HandleSessionMetadata(t, g) \/ HandleSessionProgress(t, g)
           \/ HandleSessionCompleted(t, g) \/ HandleSeedingFinished(t, g) \/ HandleSessionError(t, g) \/ HandleSessionStopped(t, g)
           \/ HandleVerifyDoneOk(t, g) \/ HandleVerifyDoneFail(t, g) \/ HandleFinalizeDoneOk(t, g) \/ HandleFinalizeDoneFail(t, g)

TaskDownloadProgress(t) == \E g \in Gens : HandleSessionMetadata(t, g) \/ HandleSessionCompleted(t, g)
TaskAsyncDrain(t) == \E g \in Gens :
    HandleSessionStartedOk(t, g) \/ HandleSessionStopped(t, g) \/ (g \in pendingCb[t] /\ HandleSessionError(t, g))
    \/ HandleVerifyDoneOk(t, g) \/ HandleFinalizeDoneOk(t, g)

Fairness ==
    /\ WF_vars(\E t \in Tasks : ScheduleNext(t))
    /\ WF_vars(ScheduleRetryTick)
    /\ WF_vars(OpLifecycleDrainedToShutdown)
    /\ \A t \in Tasks :
           /\ WF_vars(TaskDownloadProgress(t))
           /\ WF_vars(TaskAsyncDrain(t))
           /\ WF_vars(RetryFailedPersist(t))
           /\ WF_vars(OpCallerCancelRelease(t))

Spec == Init /\ [][Next]_vars /\ Fairness

(* Safety Invariants *)

TypeOK ==
    /\ hasChecksum \in [Tasks -> BOOLEAN] /\ completedAt \in [Tasks -> BOOLEAN] /\ taskState \in [Tasks -> TaskStates]
    /\ gen \in [Tasks -> [seq : OptGens, evicted : OptGens]] /\ dirty \in [Tasks -> BOOLEAN] /\ btFinErr \in [Tasks -> BOOLEAN]
    /\ act \in [Tasks -> [sess : OptGens, hasSess : BOOLEAN, verify : OptGens, fin : OptGens, recheck : RecheckKinds]]
    /\ ctrl \in [Tasks -> [kind : DeferredKinds, blocked : BOOLEAN]] /\ persistRetry \in [Tasks -> PersistRetryKinds]
    /\ sessState \in [Tasks -> [Gens -> SessStates]] /\ verifiers \in [Tasks -> SUBSET Gens]
    /\ finalizers \in [Tasks -> SUBSET Gens] /\ pendingCb \in [Tasks -> SUBSET Gens]
    /\ sched \in [needed : BOOLEAN, retry : BOOLEAN] /\ shutdownPhase \in ShutdownPhases /\ repoFailsLeft \in 0..MaxRepoFails

DownloadSlotBound == IsOpen => SlotHolders <= MaxConcurrent
AtMostOneLiveSession == \A t \in Tasks : Cardinality({g \in Gens : sessState[t][g] \in {"Starting", "Running", "Parked", "Stopping"}}) <= 1
VerifierDrainExclusivity == \A t \in Tasks : Cardinality(verifiers[t]) <= 1 /\ (verifiers[t] /= {} =>
    taskState[t] \notin {"Resolving", "Active", "Finalizing", "Seeding"} /\ \A g \in verifiers[t], k \in Gens : sessState[t][k] \in {"Starting", "Running", "Parked", "Stopping"} => k = g)

StateSessionCoherence ==
    IsOpen => \A t \in Tasks : LET s == taskState[t] a == act[t] r == persistRetry[t] IN
        /\ (s = "Resolving" => a.sess > 0 /\ (
                (r = "None" /\ sessState[t][a.sess] \in {"Starting", "Running"} /\ (a.hasSess <=> sessState[t][a.sess] = "Running"))
             \/ (r = "None" /\ ~a.hasSess /\ sessState[t][a.sess] = "Stopped" /\ a.sess \in pendingCb[t])
             \/ (r = "StartErr" /\ ~a.hasSess /\ sessState[t][a.sess] = "Stopped")
             \/ (r = "SessionError" /\ ((a.hasSess /\ sessState[t][a.sess] = "Errored") \/ (~a.hasSess /\ sessState[t][a.sess] = "Stopped")))))
        /\ (s = "Active" => a.sess > 0 /\ a.hasSess /\ (
                (r = "None" /\ sessState[t][a.sess] = "Running") \/ (r = "DownloadFinished" /\ sessState[t][a.sess] = "Parked")
             \/ (r = "SessionError" /\ sessState[t][a.sess] = "Errored")))
        /\ (s = "Seeding" => a.sess > 0 /\ (
                (r = "None" /\ sessState[t][a.sess] \in {"Starting", "Running"} /\ (a.hasSess <=> sessState[t][a.sess] = "Running"))
             \/ (r = "None" /\ ~a.hasSess /\ sessState[t][a.sess] = "Stopped" /\ a.sess \in pendingCb[t])
             \/ (r = "StartErr" /\ ~a.hasSess /\ sessState[t][a.sess] = "Stopped")
             \/ (r = "SeedingFinished" /\ a.hasSess /\ sessState[t][a.sess] = "Parked")
             \/ (r = "SessionError" /\ ((a.hasSess /\ sessState[t][a.sess] = "Errored") \/ (~a.hasSess /\ sessState[t][a.sess] = "Stopped")))))
        /\ (s = "Verifying" => a.verify > 0 /\ (
                (a.recheck = "None" /\ a.sess = a.verify /\ a.hasSess
                 /\ (t \in HttpTasks => sessState[t][a.sess] = "Parked")
                 /\ (t \in BtTasks => IF r = "SessionError" THEN sessState[t][a.sess] = "Errored" ELSE sessState[t][a.sess] = "Running")
                 /\ ((r \in {"None", "SessionError"} /\ a.verify \in verifiers[t]) \/ (r \in {"VerifyOk", "VerifyFail"} /\ a.verify \notin verifiers[t])))
             \/ (a.recheck /= "None" /\ a.sess = 0 /\ ~a.hasSess
                 /\ ((r = "None" /\ a.verify \in verifiers[t]) \/ (r \in {"VerifyOk", "VerifyFail"} /\ a.verify \notin verifiers[t])))))
        /\ (s = "Finalizing" => a.fin > 0 /\ ((r = "None" /\ a.fin \in finalizers[t]) \/ (r \in FinRetryKinds /\ a.fin \notin finalizers[t])))
        /\ ((t \in HttpTasks /\ s = "Finalizing") => a.sess = 0 /\ ~a.hasSess)
        /\ (s \in {"Pending", "Paused"} \cup TerminalStates => a = EmptyAct /\ ctrl[t] = EmptyCtrl /\ r = "None")

CompletedAtStateInvariant ==
    \A t \in Tasks :
        /\ (completedAt[t] => taskState[t] \notin {"Resolving", "Active", "Finalizing"})
        /\ ((IsOpen /\ completedAt[t] /\ taskState[t] = "Verifying") => act[t].recheck = "Fin")
        /\ (t \in HttpTasks => taskState[t] /= "Seeding")
NoProgressMutationInFinalizing ==
    \A t \in Tasks : (taskState[t] \in {"Verifying", "Finalizing"} \cup TerminalStates => ~dirty[t])
                     /\ ((taskState[t] \in {"Pending", "Paused"} /\ gen[t].evicted = gen[t].seq) => ~dirty[t])
GenMonotonicAndBounded ==
    \A t \in Tasks : LET g == gen[t] a == act[t] IN
        {g.evicted, a.sess, a.verify, a.fin} \subseteq 0..g.seq /\ (taskState[t] = "Pending" => g.seq < MaxGen) /\ \A k \in Gens : k > g.seq => sessState[t][k] = "Idle"
SchedulablePendingHasTrigger == (IsOpen /\ \E t \in Tasks : CanSchedule(t)) => (sched.needed \/ sched.retry)
DrainBarrierSoundness ==
    /\ (IsClosing => \A t \in Tasks : act[t].sess = 0 /\ ~act[t].hasSess /\ act[t].verify = 0 /\ ~ctrl[t].blocked /\ (taskState[t] /= "Finalizing" => act[t].recheck = "None")
            /\ persistRetry[t] \in {"None"} \cup FinRetryKinds /\ \A g \in Gens : sessState[t][g] \notin {"Running", "Parked"})
    /\ (shutdownPhase = "Drained" => DrainComplete(sessState, verifiers, finalizers, persistRetry) /\ \A t \in Tasks : act[t].fin = 0 /\ ctrl[t].kind = "None" /\ persistRetry[t] = "None")
NoZombieStoppingSession ==
    IsOpen => \A t \in Tasks, g \in Gens : sessState[t][g] = "Stopping" => taskState[t] \notin SlotStates \cup {"Seeding"} /\ act[t].sess = 0

(* Action Safety & Temporal Liveness Properties *)

NoReservedSlotTheft ==
    [][\A t \in Tasks : (taskState[t] = "Pending" /\ taskState'[t] \in {"Resolving", "Seeding"}) =>
        /\ \A u \in Tasks : (u < t /\ taskState[u] = "Pending" /\ ~IsDraining(u)) =>
               ~IsResumeSeeding(u) /\ ~ConsumesSlot(taskState'[t]) /\ SlotHolders + DrainingBefore(u, taskState, completedAt, sessState, verifiers) >= MaxConcurrent
        /\ (ConsumesSlot(taskState'[t]) =>
               SlotHoldersWith(taskState', act') + Cardinality({u \in Tasks : u < t /\ taskState'[u] = "Pending" /\ ~IsResumeSeeding(u)}) <= MaxConcurrent)]_vars

AllowedPauseSnapshotTarget(t, g) ==
    /\ g > gen[t].evicted /\ g = gen[t].seq
    /\ ((IsOpen /\ taskState[t] \in {"Pending", "Paused"})
        \/ (shutdownPhase = "ShuttingDown" /\ taskState[t] \in {"Pending", "Paused", "Resolving", "Active"}))
NoDisallowedPauseSnapshot ==
    [][\A t \in Tasks, g \in Gens :
        (sessState[t][g] = "Stopping" /\ sessState'[t][g] = "Stopped" /\ ~AllowedPauseSnapshotTarget(t, g))
            => (dirty'[t] = dirty[t] /\ repoFailsLeft' = repoFailsLeft)]_vars

ShutdownAlwaysDrains == (shutdownPhase \in {"OpDraining", "ShuttingDown"}) ~> (shutdownPhase = "Drained")
\* Holds under finite MaxGen / finite requeues (unbounded Pause/Unpause on a lower-ID task
\* can preempt ScheduleNext under existential WF_vars; in Go only after a transient DB fail).
PendingEventuallyScheduled == \A t \in Tasks : (taskState[t] = "Pending") ~> (taskState[t] /= "Pending" \/ shutdownPhase /= "Open")
DeferredControlResolves == \A t \in Tasks : (ctrl[t].kind /= "None") ~> (ctrl[t].kind = "None")
InFlightEventuallyQuiesces == \A t \in Tasks : (taskState[t] \in SlotStates) ~> (taskState[t] \notin SlotStates \cup {"Pending"} \/ shutdownPhase /= "Open")
ErrorFreeState ==
    /\ shutdownPhase = "Open"
    /\ \A t \in Tasks :
           /\ taskState[t] \notin {"Paused", "Error", "Removed"} /\ ctrl[t].kind = "None" /\ ~btFinErr[t]
           /\ persistRetry[t] \notin ErrRetryKinds
           /\ act[t].recheck /= "Unfin"
           /\ ~(taskState[t] \in {"Resolving", "Seeding"} /\ ~act[t].hasSess /\ act[t].sess > 0 /\ act[t].sess \in pendingCb[t])
ErrorFreePendingEventuallyCompletes == ([]ErrorFreeState) => <>(\A t \in Tasks : taskState[t] \in {"Completed", "Seeding"})
PersistRetryEventuallyDrains == \A t \in Tasks : (persistRetry[t] /= "None") ~> (persistRetry[t] = "None")
=============================================================================
