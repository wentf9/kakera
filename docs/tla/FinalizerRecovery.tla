--------------------------- MODULE FinalizerRecovery ---------------------------
(***************************************************************************
 * Protocol-Level TLA+ Specification of Kakera's Crash-Safe Finalizer &
 * Bootstrap Recovery Protocol (volatile/durable FS + SQLite TaskRepo).
 *
 * Refinement Mapping (symbol-level only; see core/internal/scheduler,
 * core/domain/task, core/osfs, internal/host/storage/sqlite):
 *   dWork / vWork   <-> durable / volatile workDir .part slot per task
 *   dTarget/vTarget <-> durable / volatile targetDir entries (post-SyncDir)
 *   dStage / vStage <-> durable / volatile cross-volume staging file
 *   db[t]           <-> TaskRepo row (Task.State, FinalizingPhase, RelPath)
 *   pc[t]           <-> Finalizer / actor / Bootstrap protocol phase
 *   liveSeed        <-> tasks holding an attached/live BT ProtocolSession
 *   claimed         <-> Finalizer.claimed / taskSlots (guarded by slotMu)
 *   defCtrl[t]      <-> taskEntry.deferredControls (bounded to <= 1 / task)
 *   sys             <-> Scheduler lifecycle (running/draining/timed_out/crashed)
 *   bootPending     <-> tasks queued in Scheduler.handleBootstrap
 *   Step0*          <-> Finalizer.resolveStep0Conflicts + Repo.UpdateTask
 *   Step1*          <-> Finalizer.executePlans (RenameAcrossDirs or
 *                       copyCrossVolume: write, dst.Sync, Rename + SyncDir)
 *   Step2Commit     <-> Repo.UpdateFinalizingPhase(FinalizingPhaseCommitted)
 *   Step6*          <-> handleFinalizeDone / commitFinalizeSucceeded +
 *                       taskEntry.persistRetry (retryFailedPersists)
 *   Step7*          <-> cleanupOrEnqueueSourceParts / retryPendingPartCleanups,
 *                       ReleaseTaskSlots, notifySessionFinalized,
 *                       processDeferredControls, reconcileRecoveredSeeding
 *   Bootstrap*      <-> handleBootstrap, reserveBootstrapFinalizingSlots,
 *                       cleanupBootstrapOrphanParts, CleanupStagingFiles,
 *                       reconcileEntry, finishCommittedOnBootstrap
 *   ScheduleResume* <-> tryScheduleNext (InputSchedule ResumeSeeding)
 *
 * Abstracted out (verified in Layer-2/3 Go tests, DST & state_contracts.json):
 *   - Multi-file BT finalization and checksum verification details;
 *   - Shared DefaultTempDir (model assumes isolated workDir per task; see
 *     boundary_gaps BG-FIN-01 / BG-FIN-02 in manifest.json);
 *   - Unix syncDirFileUnix swallowing EINVAL/EROFS/EBADF/EOPNOTSUPP, Windows
 *     no-op SyncDir, Step 0/1/2 DB & FS errors, concurrent Bootstrap calls,
 *     and retry timer / shutdown watchdog durations;
 *   - Step 0 volatile-to-durable workDir rename split (serialized under slotMu
 *     with isolated workDir) and cross-volume post-rename SyncDir split
 *     (merged into Step1CrossVolRename while keeping dStage -> dTarget);
 *   - Option profile fixed to AllowOverwrite=FALSE, AutoFileRenaming=TRUE,
 *     AutoResumeOnBootstrap=TRUE; Init assumes durable workDir entry at s0.
 *
 * SQLite WAL + synchronous(FULL) durability is assumed across PowerCrash.
 * Because faults and defCtrl are finite monotonic budgets, the liveness
 * properties verify non-deadlock convergence under finite faults (not infinite).
 *
 * Status, retired defects, boundary gaps, and invariant-to-test links live
 * in docs/tla/manifest.json.
 ***************************************************************************)

EXTENDS Naturals, FiniteSets

CONSTANTS
    Tasks,          \* Finite set of concurrent finalizing tasks
    CrossVolTasks,  \* Subset of Tasks using cross-volume staging copy
    SeedTasks,      \* Subset of Tasks transitioning Finalizing -> Seeding (BT)
    MaxCrashes,     \* Bound on injected power-loss crashes
    MaxStep6Faults  \* Bound on transient Step-6 Repo.UpdateTask failures

ASSUME /\ IsFiniteSet(Tasks) /\ Tasks /= {}
       /\ CrossVolTasks \subseteq Tasks
       /\ SeedTasks \subseteq Tasks
       /\ CrossVolTasks \cap SeedTasks /= {}
       /\ MaxCrashes \in Nat
       /\ MaxStep6Faults \in Nat

Slots          == {"s0", "s1", "s2"}
WorkLocs       == Slots \cup {"NONE"}
TargetContents == {"NONE", "PRE", "PARTIAL"} \cup Tasks
StageContents  == {"NONE", "PARTIAL"} \cup Tasks
DBStates       == {"Finalizing", "Completed", "Seeding", "Pending", "Paused", "Removed"}
DBPhases       == {"None", "Copying", "Committed"}
DefCtrlStates  == {"none", "pause", "remove", "done"}
SysStates      == {"running", "draining", "timed_out", "crashed"}
Phases         == {
    "idle", "s0_check", "s0_persist",
    "s1_start", "s1_sv_sync_dst", "s1_sv_sync_src",
    "s1_cv_write", "s1_cv_sync", "s1_cv_rename",
    "s2_commit", "s6_commit", "s6_retry",
    "s7_remove", "s7_post", "s7_retry", "boot_s7",
    "resume_seed", "done"
}

StageActivePCs   == {"s1_cv_write", "s1_cv_sync", "s1_cv_rename"}
CtxCancelablePCs == {"s0_check", "s0_persist", "s1_start", "s1_cv_write", "s2_commit"}
ActiveWorkerPCs  == {"s0_check", "s0_persist", "s1_start", "s1_sv_sync_dst", "s1_sv_sync_src",
                     "s1_cv_write", "s1_cv_sync", "s1_cv_rename", "s2_commit", "s6_commit"}
QuiescentPCs     == {"idle", "resume_seed", "done"}

VARIABLES
    \* Durable vs volatile filesystem state
    dWork, vWork, dTarget, vTarget, dStage, vStage,
    \* Durable SQLite TaskRepo row per task
    db,
    \* Volatile finalizer / scheduler / bootstrap control state
    pc, liveSeed, claimed, defCtrl, sys, bootPending,
    \* Initial environment flag & finite monotonic fault budgets
    preExisting, faults

workVars   == <<dWork, vWork>>
targetVars == <<dTarget, vTarget>>
stageVars  == <<dStage, vStage>>
fsVars     == <<workVars, targetVars, stageVars>>
ctrlVars   == <<pc, liveSeed, claimed, defCtrl, sys, bootPending>>
envVars    == <<preExisting, faults>>
vars       == <<fsVars, db, ctrlVars, envVars>>

-----------------------------------------------------------------------------
(* Helpers & Initial State *)

SystemRunning       == sys /= "crashed" /\ bootPending = {}
WorkerActive(t)     == pc[t] \in ActiveWorkerPCs
PostFinalizeState(t) == IF t \in SeedTasks THEN "Seeding" ELSE "Completed"
IsPostFinalizing(s) == s \in {"Completed", "Seeding", "Paused", "Removed"}
IsCommittedDB(s)    == s \in {"Completed", "Seeding", "Pending", "Paused", "Removed"}
SlotFree(s)         == vTarget[s] = "NONE" /\ s \notin claimed

PickConflictSlot(t) ==
    IF SlotFree("s1") /\ vWork[t] /= "s1" THEN "s1"
    ELSE IF SlotFree("s2") /\ vWork[t] /= "s2" THEN "s2"
    ELSE "NONE"

BootQueueFor(rows, wloc) ==
    {t \in Tasks :
        \/ rows[t].state \in {"Finalizing", "Seeding"}
        \/ (rows[t].state \in {"Completed", "Pending", "Paused", "Removed"} /\ wloc[t] /= "NONE")}

ReconstructedClaims ==
    {db[t].dest : t \in {u \in Tasks : db[u].state = "Finalizing" /\ db[u].phase \in {"Copying", "Committed"}}}

ResetPC ==
    [t \in Tasks |->
        IF db[t].state = "Finalizing" THEN "idle"
        ELSE IF db[t].state = "Pending" THEN "resume_seed"
        ELSE "done"]

ClearDef(d) == [t \in Tasks |-> IF d[t] = "none" THEN "none" ELSE "done"]

AllDone ==
    /\ SystemRunning /\ sys /= "timed_out"
    /\ \A t \in Tasks :
           /\ defCtrl[t] \notin {"pause", "remove"}
           /\ IF sys = "draining" THEN
                  \/ (IsPostFinalizing(db[t].state) /\ pc[t] = "done")
                  \/ (db[t].state = "Pending" /\ pc[t] = "resume_seed")
              ELSE
                  /\ IsPostFinalizing(db[t].state) /\ pc[t] = "done"
                  /\ (db[t].state = "Seeding" => t \in liveSeed)

Init ==
    /\ preExisting \in BOOLEAN
    /\ dTarget = [s \in Slots |-> IF s = "s0" /\ preExisting THEN "PRE" ELSE "NONE"]
    /\ vTarget = dTarget
    /\ dWork = [t \in Tasks |-> "s0"]
    /\ vWork = dWork
    /\ dStage = [t \in Tasks |-> "NONE"]
    /\ vStage = dStage
    /\ db = [t \in Tasks |-> [state |-> "Finalizing", phase |-> "None", dest |-> "s0"]]
    /\ pc = [t \in Tasks |-> "s0_check"]
    /\ liveSeed = SeedTasks
    /\ claimed = {}
    /\ defCtrl = [t \in Tasks |-> "none"]
    /\ sys = "running"
    /\ bootPending = {}
    /\ faults = [crashes |-> MaxCrashes, step6 |-> MaxStep6Faults, step7 |-> FALSE, timeout |-> FALSE]

-----------------------------------------------------------------------------
(* Step 0: Slot Reservation, Optional .part Rename & Atomic DB Persist *)

Step0Check(t) ==
    /\ SystemRunning /\ sys /= "timed_out"
    /\ pc[t] = "s0_check" /\ db[t].state = "Finalizing" /\ db[t].phase = "None"
    /\ vWork[t] /= "NONE"
    /\ IF SlotFree(vWork[t]) THEN
           /\ claimed' = claimed \cup {vWork[t]}
           /\ UNCHANGED workVars
       ELSE
           LET alt == PickConflictSlot(t) IN
           /\ alt /= "NONE"
           /\ vWork' = [vWork EXCEPT ![t] = alt]
           /\ dWork' = [dWork EXCEPT ![t] = alt]
           /\ claimed' = claimed \cup {alt}
    /\ pc' = [pc EXCEPT ![t] = "s0_persist"]
    /\ UNCHANGED <<targetVars, stageVars, db, liveSeed, defCtrl, sys, bootPending, envVars>>

Step0Persist(t) ==
    /\ SystemRunning /\ sys /= "timed_out" /\ pc[t] = "s0_persist"
    /\ vWork[t] \in Slots
    /\ db' = [db EXCEPT ![t] = [@ EXCEPT !.phase = "Copying", !.dest = vWork[t]]]
    /\ pc' = [pc EXCEPT ![t] = "s1_start"]
    /\ UNCHANGED <<fsVars, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

-----------------------------------------------------------------------------
(* Step 1: Same-Volume Rename or Cross-Volume Stage, Sync & Rename *)

Step1Start(t) ==
    /\ SystemRunning /\ sys /= "timed_out"
    /\ pc[t] = "s1_start" /\ db[t].state = "Finalizing" /\ db[t].phase = "Copying"
    /\ LET dest == db[t].dest IN
       /\ vWork[t] = dest
       /\ IF t \notin CrossVolTasks THEN
              /\ vTarget' = [vTarget EXCEPT ![dest] = t]
              /\ vWork' = [vWork EXCEPT ![t] = "NONE"]
              /\ pc' = [pc EXCEPT ![t] = "s1_sv_sync_dst"]
              /\ UNCHANGED <<dWork, dTarget, stageVars>>
          ELSE
              /\ vStage' = [vStage EXCEPT ![t] = "PARTIAL"]
              /\ dStage' = [dStage EXCEPT ![t] = "PARTIAL"]
              /\ pc' = [pc EXCEPT ![t] = "s1_cv_write"]
              /\ UNCHANGED <<workVars, targetVars>>
    /\ UNCHANGED <<db, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

\* cov:cfg-FinalizerRecovery-only cov:cfg-FinalizerRecovery_SameVolSeed-only
Step1SameVolSyncDst(t) ==
    /\ SystemRunning /\ pc[t] = "s1_sv_sync_dst"
    /\ dTarget' = [dTarget EXCEPT ![db[t].dest] = vTarget[db[t].dest]]
    /\ pc' = [pc EXCEPT ![t] = "s1_sv_sync_src"]
    /\ UNCHANGED <<workVars, vTarget, stageVars, db, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

\* cov:cfg-FinalizerRecovery-only cov:cfg-FinalizerRecovery_SameVolSeed-only
Step1SameVolSyncSrc(t) ==
    /\ SystemRunning /\ pc[t] = "s1_sv_sync_src"
    /\ dWork' = [dWork EXCEPT ![t] = vWork[t]]
    /\ pc' = [pc EXCEPT ![t] = "s2_commit"]
    /\ UNCHANGED <<vWork, targetVars, stageVars, db, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

Step1CrossVolWrite(t) ==
    /\ SystemRunning /\ sys /= "timed_out" /\ pc[t] = "s1_cv_write"
    /\ vStage' = [vStage EXCEPT ![t] = t]
    /\ pc' = [pc EXCEPT ![t] = "s1_cv_sync"]
    /\ UNCHANGED <<workVars, targetVars, dStage, db, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

Step1CrossVolSync(t) ==
    /\ SystemRunning /\ pc[t] = "s1_cv_sync"
    /\ dStage' = [dStage EXCEPT ![t] = vStage[t]]
    /\ pc' = [pc EXCEPT ![t] = "s1_cv_rename"]
    /\ UNCHANGED <<workVars, targetVars, vStage, db, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

\* POSIX rename + SyncDir links target durably to the staging inode's durable data (dStage[t]).
Step1CrossVolRename(t) ==
    /\ SystemRunning /\ pc[t] = "s1_cv_rename"
    /\ vTarget' = [vTarget EXCEPT ![db[t].dest] = vStage[t]]
    /\ dTarget' = [dTarget EXCEPT ![db[t].dest] = dStage[t]]
    /\ vStage' = [vStage EXCEPT ![t] = "NONE"]
    /\ dStage' = [dStage EXCEPT ![t] = "NONE"]
    /\ pc' = [pc EXCEPT ![t] = "s2_commit"]
    /\ UNCHANGED <<workVars, db, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

-----------------------------------------------------------------------------
(* Step 2, Step 6, Step 7 & Seeding Recovery *)

Step2Commit(t) ==
    /\ SystemRunning /\ sys /= "timed_out" /\ pc[t] = "s2_commit"
    /\ db' = [db EXCEPT ![t].phase = "Committed"]
    /\ pc' = [pc EXCEPT ![t] = "s6_commit"]
    /\ UNCHANGED <<fsVars, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

Step6Commit(t) ==
    /\ SystemRunning /\ (pc[t] = "s6_commit" \/ (pc[t] = "s6_retry" /\ sys /= "timed_out"))
    /\ db[t].state = "Finalizing" /\ db[t].phase = "Committed"
    /\ db' = [db EXCEPT ![t] = [@ EXCEPT !.state = PostFinalizeState(t), !.phase = "None"]]
    /\ pc' = [pc EXCEPT ![t] = IF t \in CrossVolTasks /\ vWork[t] /= "NONE" THEN "s7_remove" ELSE "s7_post"]
    /\ UNCHANGED <<fsVars, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

Step6Fail(t) ==
    /\ SystemRunning /\ (pc[t] = "s6_commit" \/ (pc[t] = "s6_retry" /\ sys /= "timed_out")) /\ faults.step6 > 0
    /\ db[t].state = "Finalizing" /\ db[t].phase = "Committed"
    /\ faults' = [faults EXCEPT !.step6 = @ - 1]
    /\ pc' = [pc EXCEPT ![t] = "s6_retry"]
    /\ UNCHANGED <<fsVars, db, liveSeed, claimed, defCtrl, sys, bootPending, preExisting>>

\* Unified source .part removal for initial Step 7 and actor-owned pendingPartCleanups retry.
\* Disabled during timed_out because buildRuntimeProtectedPartPaths fails closed on runCtx.Err().
Step7RemoveOK(t) ==
    /\ SystemRunning /\ sys /= "timed_out" /\ pc[t] \in {"s7_remove", "s7_retry"}
    /\ IsCommittedDB(db[t].state) /\ vWork[t] /= "NONE"
    /\ vWork' = [vWork EXCEPT ![t] = "NONE"]
    /\ dWork' = [dWork EXCEPT ![t] = "NONE"]
    /\ pc' = [pc EXCEPT ![t] =
           IF pc[t] = "s7_remove" THEN "s7_post"
           ELSE IF db[t].state = "Pending" THEN "resume_seed"
           ELSE "done"]
    /\ UNCHANGED <<targetVars, stageVars, db, liveSeed, claimed, defCtrl, sys, bootPending, envVars>>

Step7RemoveFail(t) ==
    /\ SystemRunning /\ sys /= "timed_out" /\ pc[t] = "s7_remove" /\ vWork[t] /= "NONE" /\ ~faults.step7
    /\ faults' = [faults EXCEPT !.step7 = TRUE]
    /\ pc' = [pc EXCEPT ![t] = "s7_post"]
    /\ UNCHANGED <<fsVars, db, liveSeed, claimed, defCtrl, sys, bootPending, preExisting>>

Step7Post(t) ==
    /\ SystemRunning /\ pc[t] = "s7_post" /\ db[t].state \in {"Completed", "Seeding"}
    /\ LET draining    == sys \in {"draining", "timed_out"}
           hasDef      == defCtrl[t] \in {"pause", "remove"}
           postState   == IF ~hasDef \/ draining THEN db[t].state
                          ELSE IF defCtrl[t] = "remove" THEN "Removed"
                          ELSE IF db[t].state = "Seeding" THEN "Paused"
                          ELSE db[t].state
           needSeedRec == postState = "Seeding" /\ ~draining /\ t \notin liveSeed
           nextState   == IF needSeedRec THEN "Pending" ELSE postState
           nextPC      == IF vWork[t] /= "NONE" THEN "s7_retry"
                          ELSE IF needSeedRec THEN "resume_seed"
                          ELSE "done"
       IN /\ db' = [db EXCEPT ![t].state = nextState]
          /\ pc' = [pc EXCEPT ![t] = nextPC]
          /\ liveSeed' = IF postState = "Seeding" /\ ~draining /\ t \in liveSeed
                         THEN liveSeed ELSE liveSeed \ {t}
          /\ defCtrl' = IF hasDef THEN [defCtrl EXCEPT ![t] = "done"] ELSE defCtrl
    /\ claimed' = claimed \ {db[t].dest}
    /\ UNCHANGED <<fsVars, sys, bootPending, envVars>>

ScheduleResumeSeeding(t) ==
    /\ SystemRunning /\ sys = "running"
    /\ db[t].state = "Pending" /\ pc[t] = "resume_seed"
    /\ db' = [db EXCEPT ![t].state = "Seeding"]
    /\ liveSeed' = liveSeed \cup {t}
    /\ pc' = [pc EXCEPT ![t] = "done"]
    /\ UNCHANGED <<fsVars, claimed, defCtrl, sys, bootPending, envVars>>

-----------------------------------------------------------------------------
(* Deferred Controls, Graceful Shutdown & Timeout Restart *)

RequestDeferredControl(t, kind) ==
    /\ SystemRunning /\ sys = "running" /\ db[t].state = "Finalizing"
    /\ (WorkerActive(t) \/ pc[t] = "s6_retry")
    /\ defCtrl[t] = "none" /\ kind \in {"pause", "remove"}
    /\ defCtrl' = [defCtrl EXCEPT ![t] = kind]
    /\ UNCHANGED <<fsVars, db, pc, liveSeed, claimed, sys, bootPending, envVars>>

BeginShutdown ==
    /\ SystemRunning /\ sys = "running"
    /\ \E t \in Tasks : pc[t] \notin QuiescentPCs
    /\ sys' = "draining" /\ liveSeed' = {}
    /\ UNCHANGED <<fsVars, db, pc, claimed, defCtrl, bootPending, envVars>>

TriggerShutdownTimeout ==
    /\ SystemRunning /\ sys = "draining" /\ ~faults.timeout
    /\ \E t \in Tasks : pc[t] \in CtxCancelablePCs \cup {"s6_retry"}
    /\ sys' = "timed_out"
    /\ faults' = [faults EXCEPT !.timeout = TRUE]
    /\ UNCHANGED <<fsVars, db, pc, liveSeed, claimed, defCtrl, bootPending, preExisting>>

\* Graceful cancel removes uncommitted staging file via defer dstRoot.Remove.
FinalizeCanceledOnShutdown(t) ==
    /\ SystemRunning /\ sys = "timed_out" /\ pc[t] \in CtxCancelablePCs
    /\ defCtrl' = [defCtrl EXCEPT ![t] = IF @ = "none" THEN "none" ELSE "done"]
    /\ IF pc[t] = "s1_cv_write"
       THEN /\ vStage' = [vStage EXCEPT ![t] = "NONE"]
            /\ dStage' = [dStage EXCEPT ![t] = "NONE"]
       ELSE UNCHANGED stageVars
    \* Context cancel on timed-out shutdown preserves Finalizing for Bootstrap.
    /\ pc' = [pc EXCEPT ![t] = "idle"] /\ UNCHANGED db
    /\ UNCHANGED <<workVars, targetVars, liveSeed, claimed, sys, bootPending, envVars>>

RestartAfterShutdown ==
    /\ SystemRunning /\ sys = "timed_out"
    /\ \A t \in Tasks : pc[t] \in QuiescentPCs \cup {"s6_retry", "s7_remove", "s7_retry"}
    /\ sys' = "running"
    /\ bootPending' = BootQueueFor(db, vWork)
    /\ claimed' = ReconstructedClaims
    /\ pc' = ResetPC /\ liveSeed' = {} /\ defCtrl' = ClearDef(defCtrl)
    /\ UNCHANGED <<fsVars, db, envVars>>

-----------------------------------------------------------------------------
(* Power-Loss Crash & Bootstrap Reconciliation *)

PowerCrash ==
    /\ sys /= "crashed" /\ faults.crashes > 0 /\ ~AllDone
    /\ sys' = "crashed" /\ faults' = [faults EXCEPT !.crashes = @ - 1]
    /\ vWork' = dWork /\ vTarget' = dTarget /\ vStage' = dStage
    /\ pc' = ResetPC /\ liveSeed' = {} /\ claimed' = {}
    /\ defCtrl' = ClearDef(defCtrl) /\ bootPending' = {}
    /\ UNCHANGED <<dWork, dTarget, dStage, db, preExisting>>

BootstrapStart ==
    /\ sys = "crashed"
    /\ sys' = "running"
    /\ bootPending' = BootQueueFor(db, vWork)
    /\ claimed' = ReconstructedClaims
    /\ UNCHANGED <<fsVars, db, pc, liveSeed, defCtrl, envVars>>

BootstrapReconcile(t) ==
    /\ sys /= "crashed" /\ t \in bootPending /\ pc[t] /= "boot_s7"
    /\ IF db[t].state \in {"Completed", "Pending", "Paused", "Removed"} THEN
           /\ bootPending' = bootPending \ {t}
           /\ vWork' = [vWork EXCEPT ![t] = "NONE"]
           /\ dWork' = [dWork EXCEPT ![t] = "NONE"]
           /\ UNCHANGED <<stageVars, db, pc, claimed>>
       ELSE IF db[t].state = "Seeding" THEN
           /\ bootPending' = bootPending \ {t}
           /\ vWork' = [vWork EXCEPT ![t] = "NONE"]
           /\ dWork' = [dWork EXCEPT ![t] = "NONE"]
           /\ db' = [db EXCEPT ![t].state = "Pending"]
           /\ pc' = [pc EXCEPT ![t] = "resume_seed"]
           /\ UNCHANGED <<stageVars, claimed>>
       ELSE
           /\ db[t].state = "Finalizing"
           /\ vStage' = [vStage EXCEPT ![t] = "NONE"]
           /\ dStage' = [dStage EXCEPT ![t] = "NONE"]
           /\ CASE db[t].phase = "Committed" ->
                   /\ db' = [db EXCEPT ![t] = [@ EXCEPT !.state = PostFinalizeState(t), !.phase = "None"]]
                   /\ pc' = [pc EXCEPT ![t] = "boot_s7"]
                   /\ UNCHANGED <<workVars, bootPending, claimed>>
              [] db[t].phase = "None" ->
                   /\ vWork[t] /= "NONE"
                   /\ bootPending' = bootPending \ {t}
                   /\ pc' = [pc EXCEPT ![t] = "s0_check"]
                   /\ UNCHANGED <<workVars, db, claimed>>
              [] db[t].phase = "Copying" ->
                   /\ bootPending' = bootPending \ {t}
                   /\ IF vWork[t] = db[t].dest THEN
                          /\ pc' = [pc EXCEPT ![t] = "s1_start"]
                          /\ UNCHANGED <<workVars, db, claimed>>
                      ELSE
                          /\ vTarget[db[t].dest] /= "NONE"
                          /\ db' = [db EXCEPT ![t] = [@ EXCEPT
                                 !.state = IF t \in SeedTasks THEN "Pending" ELSE "Completed",
                                 !.phase = "None"]]
                          /\ claimed' = claimed \ {db[t].dest}
                          /\ pc' = [pc EXCEPT ![t] = IF t \in SeedTasks THEN "resume_seed" ELSE "done"]
                          /\ UNCHANGED workVars
    /\ UNCHANGED <<targetVars, liveSeed, defCtrl, sys, envVars>>

BootstrapStep7(t) ==
    /\ sys /= "crashed" /\ t \in bootPending /\ pc[t] = "boot_s7"
    /\ db[t].state \in {"Completed", "Seeding"}
    /\ bootPending' = bootPending \ {t}
    /\ vWork' = [vWork EXCEPT ![t] = "NONE"]
    /\ dWork' = [dWork EXCEPT ![t] = "NONE"]
    /\ claimed' = claimed \ {db[t].dest}
    /\ db' = IF db[t].state = "Seeding" THEN [db EXCEPT ![t].state = "Pending"] ELSE db
    /\ pc' = [pc EXCEPT ![t] = IF db[t].state = "Seeding" THEN "resume_seed" ELSE "done"]
    /\ UNCHANGED <<targetVars, stageVars, liveSeed, defCtrl, sys, envVars>>

TerminatedStutter == AllDone /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Next-State Relation, Fairness & Specification *)

WorkerProgress(t) ==
    \/ Step0Check(t) \/ Step0Persist(t)
    \/ Step1Start(t) \/ Step1SameVolSyncDst(t) \/ Step1SameVolSyncSrc(t)
    \/ Step1CrossVolWrite(t) \/ Step1CrossVolSync(t) \/ Step1CrossVolRename(t)
    \/ Step2Commit(t) \/ Step6Commit(t)
    \/ Step7RemoveOK(t) \/ Step7Post(t)
    \/ ScheduleResumeSeeding(t) \/ FinalizeCanceledOnShutdown(t)

Next ==
    \/ \E t \in Tasks : WorkerProgress(t) \/ Step6Fail(t) \/ Step7RemoveFail(t)
    \/ \E t \in Tasks, k \in {"pause", "remove"} : RequestDeferredControl(t, k)
    \/ BeginShutdown \/ TriggerShutdownTimeout \/ RestartAfterShutdown
    \/ PowerCrash \/ BootstrapStart
    \/ \E t \in Tasks : BootstrapReconcile(t) \/ BootstrapStep7(t)
    \/ TerminatedStutter

Fairness ==
    /\ WF_vars(BootstrapStart)
    /\ WF_vars(RestartAfterShutdown)
    /\ \A t \in Tasks : WF_vars(BootstrapReconcile(t))
    /\ \A t \in Tasks : WF_vars(BootstrapStep7(t))
    /\ \A t \in Tasks : WF_vars(WorkerProgress(t))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* Type Invariant, Safety Invariants & Temporal Properties *)

TypeOK ==
    /\ dWork \in [Tasks -> WorkLocs] /\ vWork \in [Tasks -> WorkLocs]
    /\ dTarget \in [Slots -> TargetContents] /\ vTarget \in [Slots -> TargetContents]
    /\ dStage \in [Tasks -> StageContents] /\ vStage \in [Tasks -> StageContents]
    /\ db \in [Tasks -> [state : DBStates, phase : DBPhases, dest : Slots]]
    /\ pc \in [Tasks -> Phases] /\ liveSeed \subseteq SeedTasks /\ claimed \subseteq Slots
    /\ defCtrl \in [Tasks -> DefCtrlStates] /\ sys \in SysStates /\ bootPending \subseteq Tasks
    /\ preExisting \in BOOLEAN
    /\ faults \in [crashes : 0..MaxCrashes, step6 : 0..MaxStep6Faults, step7 : BOOLEAN, timeout : BOOLEAN]

NoDataLoss ==
    \A t \in Tasks : dWork[t] /= "NONE" \/ dTarget[db[t].dest] = t

NoSilentOverwrite ==
    /\ (preExisting => dTarget["s0"] = "PRE" /\ vTarget["s0"] = "PRE")
    /\ \A t \in Tasks :
           (db[t].phase = "Committed" \/ IsCommittedDB(db[t].state)) =>
               (dTarget[db[t].dest] = t /\ vTarget[db[t].dest] = t)

NoPartialTargetExposed ==
    \A s \in Slots : vTarget[s] /= "PARTIAL" /\ dTarget[s] /= "PARTIAL"

ExclusiveTargetSlots ==
    \A t1, t2 \in Tasks :
        LET hasSlot(u) == db[u].phase \in {"Copying", "Committed"} \/ IsCommittedDB(db[u].state) IN
        /\ (hasSlot(t1) /\ preExisting => db[t1].dest /= "s0")
        /\ (t1 /= t2 /\ hasSlot(t1) /\ hasSlot(t2) => db[t1].dest /= db[t2].dest)

FinalizingWorkerCoherence ==
    (SystemRunning /\ sys /= "timed_out") =>
        \A t \in Tasks : db[t].state = "Finalizing" => (WorkerActive(t) \/ pc[t] = "s6_retry")

SeedingSessionCoherence ==
    (SystemRunning /\ sys = "running") =>
        \A t \in Tasks : (db[t].state = "Seeding" /\ pc[t] = "done") => t \in liveSeed

NoOrphanPartsWhenDone ==
    SystemRunning =>
        \A t \in Tasks :
            ((IsPostFinalizing(db[t].state) /\ pc[t] = "done")
             \/ (db[t].state = "Pending" /\ pc[t] = "resume_seed")) =>
                (dWork[t] = "NONE" /\ vWork[t] = "NONE")

NoStagingOrphanCollision ==
    SystemRunning =>
        \A t \in Tasks : pc[t] \notin StageActivePCs => (vStage[t] = "NONE" /\ dStage[t] = "NONE")

PartCleanupStrictlyAfterTerminalDB ==
    [][\A t \in CrossVolTasks :
        (vWork[t] /= "NONE" /\ vWork'[t] = "NONE") => IsCommittedDB(db[t].state)]_vars

Step6RetryEventuallyCommits ==
    \A t \in Tasks : (pc[t] = "s6_retry") ~> IsCommittedDB(db[t].state)

DeferredControlsEventuallyResolved ==
    \A t \in Tasks : (defCtrl[t] \in {"pause", "remove"}) ~> (defCtrl[t] = "done")

ShutdownTimeoutRecoversCleanly ==
    (sys = "timed_out") ~> (SystemRunning /\ sys /= "timed_out" /\ \A t \in Tasks : db[t].state /= "Finalizing")

EventuallyNoStagingLeftovers ==
    <>[] (SystemRunning /\ \A t \in Tasks : dStage[t] = "NONE" /\ vStage[t] = "NONE")

=============================================================================
