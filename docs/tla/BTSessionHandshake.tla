------------------------- MODULE BTSessionHandshake -------------------------
(***************************************************************************
 * Protocol-Level TLA+ Specification of Kakera's BitTorrent Dual-Client
 * BEP-27 Private-Magnet Upgrade, Coupled Session/Storage 2-FSM, and Core
 * Finalizer-to-Seeding Handshake.
 *
 * Refinement Mapping (symbol-level only; see internal/host/engine/bt and
 * core/internal/scheduler):
 *   cfg                   <-> immutable scenario & shouldSeedTask choice
 *   phase                 <-> bt.Session.phase (btSessionPhase monotonic FSM)
 *   storage               <-> scopedTorrentStorage.mode (storageMode), open
 *                             .part/DiskSink handles, and target rebind flag
 *   runPC                 <-> Session.run goroutine protocol phase
 *   pub / priv            <-> Engine.publicClient / privateClient attachment
 *                             (live, ever, public data/storage, stopped count)
 *   subTrackers           <-> clients receiving trackerSubscriber injection
 *   sess                  <-> published Session.client/tor, layout != nil,
 *                             isPrivate, stoppedSent CAS, finalizedCh closed,
 *                             and seeding stopAnnounceSnapshot client
 *   stopped / canceled    <-> Session.stopped / nursery.Context().Err() != nil
 *   sel                   <-> UpdateOptions select-file state (updateMu held,
 *                             selected & announced versions, pieces complete)
 *   onFin                 <-> Session.OnFinalized split across pre-commit
 *                             (ApplyFinalizedAndEnterSeeding + AllowDataUpload)
 *                             and atomic s.mu.Lock() commit with rollback
 *   coreState             <-> Scheduler task state across the handshake seam
 *   cb                    <-> unified 2-step unlocked SessionCallbacks call
 *                             (pre-call guard -> DeliverCallback TOCTOU window)
 *   shut                  <-> Session.shutdown actor (stopped -> cancel ->
 *                             markClosed -> nursery.Close -> drainUpdateOptions
 *                             -> stopTorrentAndAnnounce) and caller ctx expiry
 *   trackerSub            <-> bounded pre/post-layout trackerSubscriber ticks
 *   obs                   <-> pure ghost latches (never read in action guards)
 *   Setup*                <-> setupFromMetaBlob, setupFromMagnet,
 *                             publishResolvingMagnet, openAndAttachPublicMagnet,
 *                             detachPublicUpgradeTorrent,
 *                             attachPrivateUpgradedMagnet, abortSetupTorrent,
 *                             reconcileAndPublishMetadata,
 *                             emitMetadataWithReconcile, OnStateHint
 *   FinishDownload*       <-> finishDownloadAndNotify, SyncAndReleaseForFinalize
 *   CoreFinalize*         <-> handleFinalizeDone, notifySessionFinalized,
 *                             Session.OnFinalized
 *   RunWaitFinalizedWake  <-> waitForFinalized
 *   RunEnterSeeding       <-> enterSeedingPhase
 *   SeedingGoal*          <-> runSeedingPhase seedingGoalReached +
 *                             stopTorrentAndAnnounce (context.WithoutCancel)
 *   SeedingMissing*       <-> runSeedingPhase abortSeedingOnError
 *                             (markClosed -> cleanupOnExit -> OnError) on
 *                             missing-file or initialSeed EnterSeedingMode error
 *   UpdateOptions*        <-> Session.UpdateOptions (prepareSelectionUpdate /
 *                             commitOptionsUpdate)
 *   TrackerSubTick        <-> trackerSubscriber -> applySubscribedTrackers
 *
 * Abstracted out (verified in Layer-2/3 Go tests & state_contracts.json):
 *   - Periodic OnProgress, EWMA speed meters, rate limiters, piece priority
 *     sync, WebSeed URIs, sequential mode, and Snapshot/Peers lock ordering;
 *   - Session.syncOnStop fsync-on-pause durability flag (verified by
 *     TestBT_PauseSyncsPartFilesBeforeDropAndReportsLiveLeft and
 *     TestBT_AbortSetupTorrentPauseSyncsBufferedDiskSink);
 *   - isGracefulSetupAbortErr substring scoping on metadataCallbackError
 *     (verified by TestSessionHandshake_UntrustedMagnetSchedulerSubstringEmitsOnError);
 *   - anacrolix/torrent pre-GotInfo wire-level DHT/PEX/LPD behavior;
 *   - st.mu x anacrolix Client._mu x DiskPipeline lock order and backpressure
 *     (accepted non-goal BG-BT-01 in manifest.json; PeerWriteDownloading
 *     models handle-open exclusivity only);
 *   - Multi-file layouts, cross-file boundary cache, and timer durations;
 *   - drainUpdateOptionsAndMarkClosed on abortSetupTorrent/cleanupOnExit is
 *     over-approximated by immediate phaseClosed + teardown (preserving the
 *     ~stopped /\ phaseClosed race against UpdateOptions); Session.shutdown's
 *     post-nursery updateMu drain is enforced directly in ShutdownFinishOnDone;
 *   - Redundant shutRequested mirror (derived via shut.pc # "Idle"),
 *     AwaitingNursery shutPC (merged into WaitingDone + shut.ctxExpired,
 *     allowing ctx expiry any time in WaitingDone including after RunExited),
 *     separate SetupErrNotify/SyncErrNotify PCs (merged into ErrNotify), and
 *     merged RunExitOnStop across Downloading / WaitFinalized / Seeding.
 *
 * Fairness boundaries:
 *   - InternalFairness covers bt.Session forward steps plus already-invoked
 *     external callbacks (DeliverCallback), in-flight UpdateOptions, and
 *     in-flight OnFinalized commit; it does NOT assume Scheduler Finalizer
 *     liveness (CoreFinalizeSeedPrep / CoreFinalizeSucceedNoSeed).
 *   - CrossModuleFinalizerFairness models the Core Scheduler / Finalizer
 *     contract (verified in FinalizerRecovery.tla & SchedulerLifecycle.tla).
 *   - NormalProgressFairness (with AllowShutdown = FALSE) adds WF on swarm/goal
 *     events so disabling any normal-path transition triggers TLC deadlock.
 *
 * Status, retired defects (TLA-05..09), boundary gaps, and invariant-to-test
 * links live in docs/tla/manifest.json.
 ***************************************************************************)

EXTENDS Naturals, FiniteSets

CONSTANTS AllowShutdown \* TRUE enables StartShutdown/ParentCtxCancel; FALSE unmasks normal-path deadlocks
ASSUME AllowShutdown \in BOOLEAN

Scenarios     == {"PublicMeta", "PrivateMeta", "PublicMagnet", "PrivateMagnet", "PrivateInitialSeed"}
Phases        == {"Initializing", "Downloading", "Finalizing", "Seeding", "Closed"}
StorageModes  == {"Unopened", "Downloading", "Finalizing", "Seeding", "Closed"}
RealClients   == {"Public", "Private"}
Clients       == {"None"} \cup RealClients
CoreStates    == {"Resolving", "Active", "Finalizing", "Seeding", "Completed", "Error"}
CallbackKinds == {"None", "MetaResolved", "StateActive", "DownloadCompleted", "StateSeeding", "SeedingCompleted", "Error"}
ShutPCs       == {"Idle", "StoppedSet", "WaitingDone", "Done"}
OnFinPCs      == {"Idle", "PreCommit"}
RunPCs        == {"SetupStart", "MagAddedPub", "MagWaitInfo", "MagPubStorageOpened", "MagDetachPub",
                  "MagAttachPriv", "PrivOrMetaAdded", "ReconcileChecked", "EmitMetadata", "EmitMetadataCheck",
                  "ErrNotify", "Downloading", "FinalizingSync", "FinalizingNotify", "WaitFinalized",
                  "EnterSeeding", "Seeding", "SeedingStopClaimed", "SeedingNotifyDone",
                  "SeedingMissingClosed", "SeedingMissingStopClaimed", "SeedingMissingNotify", "RunExited"}

IdleCB == [kind |-> "None", initStopped |-> FALSE, metaVer |-> 0]
PhaseRank(p) == CASE p = "Initializing" -> 0 [] p = "Downloading" -> 1
                  [] p = "Finalizing" -> 2 [] p = "Seeding" -> 3 [] OTHER -> 4

VARIABLES
    cfg, phase, storage, runPC,      \* Immutable [scenario, wantSeed], coupled 2-FSM & Session.run PC
    pub, priv, subTrackers,          \* Dual-client physical state & injected subscribed trackers
    sess, stopped, canceled,         \* Published Session refs, stop flag & nursery cancel
    sel, onFin, coreState, cb, shut, \* UpdateOptions, OnFinalized, Scheduler, callback & shutdown
    trackerSub, obs                  \* Bounded trackerSub tick latches & pure ghost latches

torVars    == <<pub, priv>>
clientVars == <<pub, priv, subTrackers>>
sessVars   == <<sess, stopped, canceled>>
actorVars  == <<sel, onFin, coreState, cb, shut>>
tailVars   == <<trackerSub, obs>>
stopVars   == <<cfg, subTrackers, stopped, canceled>>
setupVars  == <<stopVars, sel, onFin, coreState, shut, trackerSub>>
vars       == <<cfg, phase, storage, runPC, clientVars, sessVars, actorVars, tailVars>>

isMagnet      == cfg.scenario \in {"PublicMagnet", "PrivateMagnet"}
isPrivate     == cfg.scenario \in {"PrivateMeta", "PrivateMagnet", "PrivateInitialSeed"}
initialSeed   == cfg.scenario = "PrivateInitialSeed"
wantSeed      == cfg.wantSeed
targetClient  == IF isPrivate THEN "Private" ELSE "Public"
targetLive    == IF isPrivate THEN priv.live ELSE pub.live
targetData    == IF isPrivate THEN priv.data ELSE pub.data
ShutRequested == shut.pc # "Idle"

IsLegalPhaseTransition(from, to, initSeed) ==
    IF PhaseRank(to) <= PhaseRank(from) THEN FALSE
    ELSE IF to = "Closed" THEN TRUE
    ELSE IF initSeed THEN from = "Initializing" /\ to = "Seeding"
    ELSE <<from, to>> \in {<<"Initializing", "Downloading">>, <<"Downloading", "Finalizing">>, <<"Finalizing", "Seeding">>}

CanTransitionPhase(from, to, initSeed) ==
    IF from = to THEN to \in {"Seeding", "Closed"} ELSE IsLegalPhaseTransition(from, to, initSeed)

NextPhaseOrSame(from, to, initSeed) == IF IsLegalPhaseTransition(from, to, initSeed) THEN to ELSE from

SessionTerminated ==
    runPC = "RunExited" /\ shut.pc \in {"Idle", "Done"} /\ ~sel.inFlight /\ cb.kind = "None" /\ onFin = "Idle"

-----------------------------------------------------------------------------
(* Initial State & Teardown Helpers *)

Init ==
    /\ cfg \in {c \in [scenario : Scenarios, wantSeed : BOOLEAN] : c.scenario = "PrivateInitialSeed" => c.wantSeed}
    /\ phase = "Initializing" /\ runPC = "SetupStart" /\ subTrackers = {} /\ trackerSub = {}
    /\ storage = [mode |-> "Unopened", openPart |-> FALSE, rebound |-> FALSE]
    /\ pub = [live |-> FALSE, ever |-> FALSE, data |-> FALSE, storage |-> FALSE, stopped |-> 0]
    /\ priv = [live |-> FALSE, ever |-> FALSE, data |-> FALSE, stopped |-> 0]
    /\ sess = [client |-> "None", layoutSet |-> FALSE, isPrivate |-> FALSE,
               stoppedSent |-> FALSE, finClosed |-> FALSE, seedAnnCl |-> "None"]
    /\ stopped = FALSE /\ canceled = FALSE /\ cb = IdleCB /\ onFin = "Idle"
    /\ sel = [inFlight |-> FALSE, ver |-> 1, announced |-> 0, complete |-> FALSE]
    /\ coreState = IF cfg.scenario = "PrivateInitialSeed" THEN "Seeding" ELSE "Resolving"
    /\ shut = [pc |-> "Idle", ctxExpired |-> FALSE] /\ obs = [spuriousErr |-> FALSE, selAtStart |-> 0]

StartCallback(kind, mver) == cb' = [kind |-> kind, initStopped |-> stopped, metaVer |-> mver]

AttachClient(cl, data, st) ==
    /\ pub'  = IF cl = "Public" THEN [pub EXCEPT !.live = TRUE, !.ever = TRUE, !.data = data, !.storage = st] ELSE pub
    /\ priv' = IF cl = "Private" THEN [priv EXCEPT !.live = TRUE, !.ever = TRUE, !.data = data] ELSE priv

SetTargetData(v) ==
    /\ pub'  = IF ~isPrivate /\ (v => pub.live)  THEN [pub EXCEPT !.data = v]  ELSE pub
    /\ priv' = IF isPrivate  /\ (v => priv.live) THEN [priv EXCEPT !.data = v] ELSE priv

DropClient(cl, ann) ==
    /\ pub'  = IF cl = "Public" THEN [pub EXCEPT !.live = FALSE, !.data = FALSE, !.stopped = @ + (IF ann THEN 1 ELSE 0)] ELSE pub
    /\ priv' = IF cl = "Private" THEN [priv EXCEPT !.live = FALSE, !.data = FALSE, !.stopped = @ + (IF ann THEN 1 ELSE 0)] ELSE priv

AbortSetupCore(cl, hadSt) ==
    /\ phase' = "Closed" /\ DropClient(cl, ~sess.stoppedSent)
    /\ sess' = [sess EXCEPT !.client = IF @ = cl THEN "None" ELSE @, !.stoppedSent = TRUE]
    /\ storage' = [storage EXCEPT !.mode = IF hadSt \/ @ # "Unopened" THEN "Closed" ELSE @, !.openPart = FALSE]

AbortSetupCleanup(cl, hadSt) == AbortSetupCore(cl, hadSt) /\ runPC' = "RunExited"

AbortSetupToExitOrError(cl, hadSt, markSpurious) ==
    /\ AbortSetupCore(cl, hadSt)
    /\ IF ~canceled /\ ~stopped THEN
         /\ StartCallback("Error", 0) /\ runPC' = "ErrNotify"
         /\ obs' = IF markSpurious THEN [obs EXCEPT !.spuriousErr = TRUE] ELSE obs
       ELSE cb' = IdleCB /\ runPC' = "RunExited" /\ UNCHANGED obs

StopTorrentAndAnnounce(ctxCanceled) ==
    LET hadCl == sess.client  hadSt == hadCl # "None" /\ sess.layoutSet  canAnn == hadCl # "None" /\ ~sess.stoppedSent IN
    /\ phase' = "Closed" /\ DropClient(hadCl, canAnn /\ ~ctxCanceled)
    /\ sess' = [sess EXCEPT !.client = "None", !.stoppedSent = IF canAnn THEN TRUE ELSE @]
    /\ storage' = IF hadSt THEN [storage EXCEPT !.mode = IF @ # "Unopened" THEN "Closed" ELSE @, !.openPart = FALSE] ELSE storage

CleanupAndExit ==
    /\ runPC' = "RunExited"
    /\ IF ~stopped THEN StopTorrentAndAnnounce(FALSE) ELSE phase' = "Closed" /\ UNCHANGED <<storage, torVars, sess>>

TriggerShutdownIfIdle ==
    IF shut.pc = "Idle"
    THEN shut' = [shut EXCEPT !.pc = "WaitingDone"] /\ phase' = "Closed" /\ stopped' = TRUE /\ canceled' = TRUE
    ELSE UNCHANGED <<shut, phase, stopped, canceled>>

-----------------------------------------------------------------------------
(* 1. Setup & BEP-27 Private-Magnet Upgrade *)

SetupMetaAddTorrent ==
    /\ runPC = "SetupStart" /\ ~isMagnet
    /\ IF canceled \/ stopped THEN phase' = "Closed" /\ runPC' = "RunExited" /\ UNCHANGED <<storage, torVars>>
       ELSE /\ storage' = [storage EXCEPT !.mode = IF initialSeed THEN "Seeding" ELSE "Downloading"]
            /\ AttachClient(targetClient, TRUE, targetClient = "Public")
            /\ runPC' = "PrivOrMetaAdded" /\ UNCHANGED phase
    /\ UNCHANGED <<cfg, subTrackers, sessVars, actorVars, tailVars>>

SetupInitialSeedVerifyMissing ==
    /\ runPC = "SetupStart" /\ initialSeed /\ ~isMagnet /\ cb.kind = "None" /\ ~canceled /\ ~stopped
    /\ phase' = "Closed" /\ storage' = [storage EXCEPT !.mode = "Closed", !.openPart = FALSE]
    /\ StartCallback("Error", 0) /\ runPC' = "ErrNotify"
    /\ UNCHANGED <<cfg, clientVars, sessVars, sel, onFin, coreState, shut, tailVars>>

SetupMagnetAddPublic ==
    /\ runPC = "SetupStart" /\ isMagnet
    /\ IF canceled \/ stopped THEN phase' = "Closed" /\ runPC' = "RunExited" /\ UNCHANGED torVars
       ELSE AttachClient("Public", FALSE, FALSE) /\ runPC' = "MagAddedPub" /\ UNCHANGED phase
    /\ UNCHANGED <<cfg, storage, subTrackers, sessVars, actorVars, tailVars>>

SetupMagnetPublishPublic ==
    /\ runPC = "MagAddedPub"
    /\ IF canceled \/ stopped \/ phase = "Closed" THEN AbortSetupToExitOrError("Public", FALSE, TRUE)
       ELSE sess' = [sess EXCEPT !.client = "Public"] /\ runPC' = "MagWaitInfo" /\ UNCHANGED <<phase, storage, torVars, cb, obs>>
    /\ UNCHANGED setupVars

\* cov:allow-AllowShutdown-only
SetupMagnetWaitInfoCanceled ==
    /\ runPC = "MagWaitInfo" /\ (canceled \/ ~pub.live)
    /\ AbortSetupCleanup("Public", FALSE)
    /\ UNCHANGED <<stopVars, actorVars, tailVars>>

SetupMagnetGotInfo ==
    /\ runPC = "MagWaitInfo" /\ pub.live
    /\ IF isPrivate THEN runPC' = "MagDetachPub" /\ UNCHANGED <<phase, storage, torVars, sess>>
       ELSE IF canceled \/ stopped THEN AbortSetupCleanup("Public", TRUE)
       ELSE storage' = [storage EXCEPT !.mode = "Downloading"] /\ pub' = [pub EXCEPT !.storage = TRUE]
            /\ runPC' = "MagPubStorageOpened" /\ UNCHANGED <<phase, priv, sess>>
    /\ UNCHANGED <<stopVars, actorVars, tailVars>>

SetupMagnetPubOpenPost ==
    /\ runPC = "MagPubStorageOpened"
    /\ IF canceled \/ stopped \/ ~pub.live THEN AbortSetupCleanup("Public", TRUE)
       ELSE pub' = [pub EXCEPT !.data = TRUE] /\ runPC' = "PrivOrMetaAdded" /\ UNCHANGED <<phase, storage, priv, sess>>
    /\ UNCHANGED <<stopVars, actorVars, tailVars>>

SetupMagnetDetachPublic ==
    /\ runPC = "MagDetachPub"
    /\ IF sess.client = "Public" /\ ~stopped /\ ~canceled /\ phase # "Closed" THEN
         /\ sess' = [sess EXCEPT !.client = "None"] /\ DropClient("Public", TRUE)
         /\ runPC' = "MagAttachPriv" /\ UNCHANGED <<phase, storage, cb, obs>>
       ELSE AbortSetupToExitOrError("Public", TRUE, TRUE)
    /\ UNCHANGED setupVars

SetupMagnetAttachPrivate ==
    /\ runPC = "MagAttachPriv"
    /\ IF canceled \/ stopped THEN phase' = "Closed" /\ runPC' = "RunExited" /\ UNCHANGED <<storage, torVars>>
       ELSE AttachClient("Private", TRUE, FALSE) /\ storage' = [storage EXCEPT !.mode = "Downloading"]
            /\ runPC' = "PrivOrMetaAdded" /\ UNCHANGED phase
    /\ UNCHANGED <<cfg, subTrackers, sessVars, actorVars, tailVars>>

SetupReconcilePreCheck ==
    /\ runPC = "PrivOrMetaAdded" /\ ~sel.inFlight
    /\ IF canceled \/ stopped \/ phase = "Closed" \/ ~targetLive THEN AbortSetupToExitOrError(targetClient, TRUE, TRUE)
       ELSE runPC' = "ReconcileChecked" /\ UNCHANGED <<phase, storage, torVars, sess, cb, obs>>
    /\ UNCHANGED setupVars

SetupReconcileInitialSeedMissing ==
    /\ runPC = "PrivOrMetaAdded" /\ initialSeed /\ ~sel.inFlight /\ cb.kind = "None"
    /\ ~canceled /\ ~stopped /\ phase # "Closed" /\ targetLive
    /\ AbortSetupToExitOrError(targetClient, TRUE, FALSE)
    /\ UNCHANGED setupVars

SetupReconcilePublish ==
    /\ runPC = "ReconcileChecked"
    /\ IF canceled \/ stopped \/ phase = "Closed" \/ ~targetLive
          \/ (~initialSeed /\ ~CanTransitionPhase(phase, "Downloading", FALSE))
       THEN AbortSetupToExitOrError(targetClient, TRUE, TRUE)
       ELSE /\ sess' = [sess EXCEPT !.client = targetClient, !.layoutSet = TRUE, !.isPrivate = isPrivate]
            /\ phase' = IF ~initialSeed THEN "Downloading" ELSE phase
            /\ runPC' = (IF ~initialSeed THEN "EmitMetadata" ELSE "EnterSeeding") /\ UNCHANGED <<storage, torVars, cb, obs>>
    /\ UNCHANGED setupVars

SetupEmitMetadata ==
    /\ runPC = "EmitMetadata" /\ cb.kind = "None"
    /\ IF canceled \/ stopped \/ phase # "Downloading" THEN AbortSetupToExitOrError(targetClient, TRUE, TRUE)
       ELSE StartCallback("MetaResolved", sel.ver) /\ UNCHANGED <<phase, storage, runPC, torVars, sess, obs>>
    /\ UNCHANGED setupVars

SetupEmitMetadataCheck ==
    /\ runPC = "EmitMetadataCheck" /\ cb.kind = "None" /\ ~sel.inFlight
    /\ IF canceled \/ stopped \/ phase # "Downloading" THEN AbortSetupToExitOrError(targetClient, TRUE, TRUE)
       ELSE IF sel.announced = sel.ver THEN
         /\ StartCallback("StateActive", 0) /\ obs' = [obs EXCEPT !.selAtStart = sel.ver]
         /\ UNCHANGED <<phase, storage, runPC, torVars, sess>>
       ELSE runPC' = "EmitMetadata" /\ UNCHANGED <<phase, storage, torVars, sess, cb, obs>>
    /\ UNCHANGED setupVars

-----------------------------------------------------------------------------
(* 2. Downloading, Finalize Sync & Seeding Handshake *)

PeerWriteDownloading ==
    /\ storage.mode = "Downloading" /\ ~storage.openPart /\ targetData
    /\ storage' = [storage EXCEPT !.openPart = TRUE]
    /\ UNCHANGED <<cfg, phase, runPC, clientVars, sessVars, actorVars, tailVars>>

DownloadPiecesComplete ==
    /\ runPC = "Downloading" /\ ~sel.complete /\ ~stopped /\ ~canceled
    /\ sel' = [sel EXCEPT !.complete = TRUE]
    /\ UNCHANGED <<cfg, phase, storage, runPC, clientVars, sessVars, onFin, coreState, cb, shut, tailVars>>

RunExitOnStop ==
    /\ runPC \in {"Downloading", "WaitFinalized", "Seeding"} /\ (stopped \/ canceled)
    /\ CleanupAndExit
    /\ UNCHANGED <<stopVars, actorVars, tailVars>>

FinishDownloadBegin ==
    /\ runPC = "Downloading" /\ ~sel.inFlight /\ sel.complete /\ ~stopped /\ ~canceled /\ phase = "Downloading"
    /\ phase' = "Finalizing" /\ SetTargetData(FALSE) /\ runPC' = "FinalizingSync"
    /\ UNCHANGED <<cfg, storage, subTrackers, sessVars, actorVars, tailVars>>

FinishDownloadSyncOK ==
    /\ runPC = "FinalizingSync" /\ storage.mode = "Downloading"
    /\ storage' = [storage EXCEPT !.openPart = FALSE, !.mode = "Finalizing"] /\ runPC' = "FinalizingNotify"
    /\ UNCHANGED <<cfg, phase, clientVars, sessVars, actorVars, tailVars>>

FinishDownloadSyncErr ==
    /\ runPC = "FinalizingSync" /\ cb.kind = "None" /\ storage.mode = "Downloading"
    /\ IF ~stopped THEN
         /\ StopTorrentAndAnnounce(FALSE)
         /\ IF ~canceled THEN StartCallback("Error", 0) /\ runPC' = "ErrNotify" ELSE runPC' = "RunExited" /\ UNCHANGED cb
       ELSE phase' = "Closed" /\ runPC' = "RunExited" /\ UNCHANGED <<storage, torVars, sess, cb>>
    /\ UNCHANGED <<stopVars, sel, onFin, coreState, shut, tailVars>>

FinishDownloadEmitCompleted ==
    /\ runPC = "FinalizingNotify" /\ cb.kind = "None"
    /\ IF canceled \/ stopped \/ phase # "Finalizing" THEN CleanupAndExit /\ UNCHANGED cb
       ELSE StartCallback("DownloadCompleted", 0) /\ UNCHANGED <<phase, storage, runPC, torVars, sess>>
    /\ UNCHANGED <<stopVars, sel, onFin, coreState, shut, tailVars>>

CoreFinalizeSeedPrep ==
    /\ coreState = "Finalizing" /\ wantSeed /\ ~storage.openPart /\ onFin = "Idle"
    /\ IF stopped \/ canceled \/ phase = "Closed" \/ storage.mode = "Closed" \/ sess.client = "None"
       THEN coreState' = "Error" /\ UNCHANGED <<storage, torVars, onFin>>
       ELSE /\ storage' = [storage EXCEPT !.rebound = TRUE, !.mode = "Seeding"]
            /\ SetTargetData(TRUE)
            /\ onFin' = "PreCommit" /\ UNCHANGED coreState
    /\ UNCHANGED <<cfg, phase, runPC, subTrackers, sessVars, sel, cb, shut, tailVars>>

CoreFinalizeSeedCommit ==
    /\ onFin = "PreCommit"
    /\ IF stopped \/ canceled \/ phase = "Closed" \/ storage.mode = "Closed" \/ sess.client = "None" THEN
         /\ onFin' = "Idle" /\ SetTargetData(FALSE)
         /\ coreState' = "Error" /\ UNCHANGED <<phase, sess>>
       ELSE /\ phase' = NextPhaseOrSame(phase, "Seeding", initialSeed) /\ sess' = [sess EXCEPT !.finClosed = TRUE]
            /\ onFin' = "Idle" /\ coreState' = "Seeding" /\ UNCHANGED torVars
    /\ UNCHANGED <<cfg, storage, runPC, subTrackers, stopped, canceled, sel, cb, shut, tailVars>>

CoreFinalizeSucceedNoSeed ==
    /\ coreState = "Finalizing" /\ ~wantSeed /\ ~storage.openPart /\ onFin = "Idle"
    /\ coreState' = "Completed" /\ TriggerShutdownIfIdle
    /\ UNCHANGED <<cfg, storage, runPC, clientVars, sess, sel, onFin, cb, tailVars>>

CoreFinalizeFail ==
    /\ coreState = "Finalizing" /\ onFin = "Idle" /\ coreState' = "Error" /\ TriggerShutdownIfIdle
    /\ UNCHANGED <<cfg, storage, runPC, clientVars, sess, sel, onFin, cb, tailVars>>

RunWaitFinalizedWake ==
    /\ runPC = "WaitFinalized" /\ sess.finClosed /\ ~stopped /\ ~canceled /\ runPC' = "EnterSeeding"
    /\ UNCHANGED <<cfg, phase, storage, clientVars, sessVars, actorVars, tailVars>>

RunEnterSeeding ==
    /\ runPC = "EnterSeeding" /\ cb.kind = "None"
    /\ IF CanTransitionPhase(phase, "Seeding", initialSeed) /\ storage.mode # "Closed" /\ ~stopped /\ ~canceled THEN
         /\ phase' = "Seeding" /\ storage' = [storage EXCEPT !.mode = "Seeding"]
         /\ SetTargetData(TRUE)
         /\ (IF ~initialSeed THEN StartCallback("StateSeeding", 0) /\ UNCHANGED runPC ELSE runPC' = "Seeding" /\ UNCHANGED cb)
         /\ UNCHANGED sess
       ELSE CleanupAndExit /\ UNCHANGED cb
    /\ UNCHANGED <<stopVars, sel, onFin, coreState, shut, tailVars>>

SeedingGoalReachedClaim ==
    /\ runPC = "Seeding" /\ ~stopped /\ ~canceled
    /\ LET hadCl == sess.client  canAnn == hadCl # "None" /\ ~sess.stoppedSent IN
       /\ phase' = "Closed" /\ DropClient(hadCl, FALSE) /\ runPC' = "SeedingStopClaimed"
       /\ storage' = [storage EXCEPT !.mode = IF @ # "Unopened" THEN "Closed" ELSE @, !.openPart = FALSE]
       /\ sess' = [sess EXCEPT !.client = "None", !.stoppedSent = IF canAnn THEN TRUE ELSE @,
                               !.seedAnnCl = IF canAnn THEN hadCl ELSE "None"]
    /\ UNCHANGED <<stopVars, actorVars, tailVars>>

SeedingGoalSendAnnounce ==
    /\ runPC = "SeedingStopClaimed" /\ DropClient(sess.seedAnnCl, TRUE) \* context.WithoutCancel
    /\ sess' = [sess EXCEPT !.seedAnnCl = "None"] /\ runPC' = "SeedingNotifyDone"
    /\ UNCHANGED <<cfg, phase, storage, subTrackers, stopped, canceled, actorVars, tailVars>>

SeedingGoalEmitCompleted ==
    /\ runPC = "SeedingNotifyDone" /\ cb.kind = "None"
    /\ IF stopped \/ canceled THEN runPC' = "RunExited" /\ UNCHANGED cb
       ELSE StartCallback("SeedingCompleted", 0) /\ UNCHANGED runPC
    /\ UNCHANGED <<cfg, phase, storage, clientVars, sessVars, sel, onFin, coreState, shut, tailVars>>

SeedingMissingMarkClosed ==
    /\ (runPC = "Seeding" \/ (runPC = "EnterSeeding" /\ initialSeed /\ storage.mode # "Closed"))
    /\ cb.kind = "None" /\ ~stopped /\ ~canceled
    /\ phase' = "Closed" /\ runPC' = "SeedingMissingClosed"
    /\ UNCHANGED <<cfg, storage, clientVars, sessVars, actorVars, tailVars>>

SeedingMissingCleanupClaim ==
    /\ runPC = "SeedingMissingClosed"
    /\ IF ~stopped THEN
         LET hadCl == sess.client  canAnn == hadCl # "None" /\ ~sess.stoppedSent IN
         /\ DropClient(hadCl, FALSE) /\ runPC' = "SeedingMissingStopClaimed"
         /\ storage' = [storage EXCEPT !.mode = IF @ # "Unopened" THEN "Closed" ELSE @, !.openPart = FALSE]
         /\ sess' = [sess EXCEPT !.client = "None", !.stoppedSent = IF canAnn THEN TRUE ELSE @,
                                 !.seedAnnCl = IF canAnn THEN hadCl ELSE "None"]
       ELSE runPC' = "SeedingMissingNotify" /\ UNCHANGED <<storage, torVars, sess>>
    /\ UNCHANGED <<cfg, phase, subTrackers, stopped, canceled, actorVars, tailVars>>

SeedingMissingSendAnnounce ==
    /\ runPC = "SeedingMissingStopClaimed" /\ DropClient(sess.seedAnnCl, TRUE) \* context.WithoutCancel
    /\ sess' = [sess EXCEPT !.seedAnnCl = "None"] /\ runPC' = "SeedingMissingNotify"
    /\ UNCHANGED <<cfg, phase, storage, subTrackers, stopped, canceled, actorVars, tailVars>>

SeedingMissingNotify ==
    /\ runPC = "SeedingMissingNotify" /\ cb.kind = "None"
    /\ IF stopped \/ canceled THEN runPC' = "RunExited" /\ UNCHANGED cb
       ELSE StartCallback("Error", 0) /\ runPC' = "ErrNotify"
    /\ UNCHANGED <<cfg, phase, storage, clientVars, sessVars, sel, onFin, coreState, shut, tailVars>>

DeliverCallback ==
    LET k == cb.kind IN
    /\ k # "None" /\ cb' = IdleCB
    /\ sel' = IF k = "MetaResolved" THEN [sel EXCEPT !.announced = cb.metaVer] ELSE sel
    /\ coreState' =
        IF ~stopped THEN CASE k = "MetaResolved"      -> IF coreState = "Resolving" THEN "Active"     ELSE coreState
                           [] k = "DownloadCompleted" -> IF coreState = "Active"    THEN "Finalizing" ELSE coreState
                           [] k = "SeedingCompleted"  -> IF coreState = "Seeding"   THEN "Completed"  ELSE coreState
                           [] k = "Error" -> "Error" [] OTHER -> coreState
        ELSE coreState
    /\ runPC' = CASE k = "MetaResolved" -> "EmitMetadataCheck" [] k = "StateActive" -> "Downloading"
                  [] k = "StateSeeding" -> "Seeding" [] k = "DownloadCompleted" -> "WaitFinalized" [] OTHER -> "RunExited"
    /\ UNCHANGED <<cfg, phase, storage, clientVars, sessVars, onFin, shut, tailVars>>

DeliverCallbackMetaErr ==
    /\ cb.kind = "MetaResolved" /\ AbortSetupToExitOrError(targetClient, TRUE, FALSE) /\ UNCHANGED setupVars

-----------------------------------------------------------------------------
(* 3. Concurrent Environment Actors & Fairness *)

StartShutdown ==
    /\ AllowShutdown /\ shut.pc = "Idle" /\ runPC # "RunExited" /\ shut' = [shut EXCEPT !.pc = "StoppedSet"]
    /\ stopped' = TRUE /\ canceled' = TRUE /\ UNCHANGED phase
    /\ UNCHANGED <<cfg, storage, runPC, clientVars, sess, sel, onFin, coreState, cb, tailVars>>

\* cov:allow-AllowShutdown-only
ShutdownFinishInit ==
    /\ shut.pc = "StoppedSet" /\ phase' = "Closed" /\ shut' = [shut EXCEPT !.pc = "WaitingDone"]
    /\ UNCHANGED <<cfg, storage, runPC, clientVars, sessVars, sel, onFin, coreState, cb, tailVars>>

ShutdownCallerCtxExpires ==
    /\ shut.pc = "WaitingDone" /\ ~shut.ctxExpired /\ shut' = [shut EXCEPT !.ctxExpired = TRUE]
    /\ UNCHANGED <<cfg, phase, storage, runPC, clientVars, sessVars, sel, onFin, coreState, cb, tailVars>>

ShutdownFinishOnDone ==
    /\ shut.pc = "WaitingDone" /\ runPC = "RunExited" /\ ~sel.inFlight /\ shut' = [shut EXCEPT !.pc = "Done"]
    /\ StopTorrentAndAnnounce(shut.ctxExpired)
    /\ UNCHANGED <<stopVars, runPC, sel, onFin, coreState, cb, tailVars>>

ParentCtxCancel ==
    /\ AllowShutdown /\ ~canceled /\ runPC # "RunExited" /\ canceled' = TRUE
    /\ UNCHANGED <<cfg, phase, storage, runPC, clientVars, sess, stopped, actorVars, tailVars>>

UpdateOptionsSelectFileBegin ==
    /\ ~sel.inFlight /\ sel.ver = 1 /\ ~initialSeed /\ ~stopped
    /\ phase \in {"Initializing", "Downloading"} /\ runPC # "ReconcileChecked"
    /\ sel' = [sel EXCEPT !.inFlight = TRUE]
    /\ UNCHANGED <<cfg, phase, storage, runPC, clientVars, sessVars, onFin, coreState, cb, shut, tailVars>>

UpdateOptionsSelectFileCommit ==
    /\ sel.inFlight
    /\ sel' = IF stopped \/ phase = "Closed" THEN [sel EXCEPT !.inFlight = FALSE]
              ELSE [sel EXCEPT !.inFlight = FALSE, !.ver = 2, !.complete = FALSE]
    /\ UNCHANGED <<cfg, phase, storage, runPC, clientVars, sessVars, onFin, coreState, cb, shut, tailVars>>

TrackerSubTick ==
    LET slot == IF sess.layoutSet THEN "post" ELSE "pre"
        pass == ~stopped /\ phase # "Closed" /\ ~sess.isPrivate /\ sess.client # "None" /\ sess.layoutSet IN
    /\ runPC # "RunExited" /\ slot \notin trackerSub /\ trackerSub' = trackerSub \cup {slot}
    /\ subTrackers' = IF pass THEN subTrackers \cup {sess.client} ELSE subTrackers
    /\ UNCHANGED <<cfg, phase, storage, runPC, torVars, sessVars, actorVars, obs>>

StutterTerminal == SessionTerminated /\ UNCHANGED vars

Next ==
    \/ SetupMetaAddTorrent \/ SetupInitialSeedVerifyMissing \/ SetupMagnetAddPublic \/ SetupMagnetPublishPublic
    \/ SetupMagnetWaitInfoCanceled \/ SetupMagnetGotInfo \/ SetupMagnetPubOpenPost \/ SetupMagnetDetachPublic
    \/ SetupMagnetAttachPrivate \/ SetupReconcilePreCheck \/ SetupReconcileInitialSeedMissing
    \/ SetupReconcilePublish \/ SetupEmitMetadata \/ SetupEmitMetadataCheck
    \/ DeliverCallback \/ DeliverCallbackMetaErr \/ PeerWriteDownloading \/ DownloadPiecesComplete
    \/ RunExitOnStop \/ FinishDownloadBegin \/ FinishDownloadSyncOK \/ FinishDownloadSyncErr
    \/ FinishDownloadEmitCompleted \/ CoreFinalizeSeedPrep \/ CoreFinalizeSeedCommit \/ CoreFinalizeSucceedNoSeed
    \/ CoreFinalizeFail \/ RunWaitFinalizedWake \/ RunEnterSeeding \/ SeedingGoalReachedClaim
    \/ SeedingGoalSendAnnounce \/ SeedingGoalEmitCompleted \/ SeedingMissingMarkClosed
    \/ SeedingMissingCleanupClaim \/ SeedingMissingSendAnnounce \/ SeedingMissingNotify
    \/ StartShutdown \/ ShutdownFinishInit \/ ShutdownCallerCtxExpires \/ ShutdownFinishOnDone
    \/ ParentCtxCancel \/ UpdateOptionsSelectFileBegin \/ UpdateOptionsSelectFileCommit
    \/ TrackerSubTick \/ StutterTerminal

InternalFairness ==
    /\ WF_vars(SetupMetaAddTorrent) /\ WF_vars(SetupMagnetAddPublic) /\ WF_vars(SetupMagnetPublishPublic)
    /\ WF_vars(SetupMagnetWaitInfoCanceled) /\ WF_vars(SetupMagnetPubOpenPost) /\ WF_vars(SetupMagnetDetachPublic)
    /\ WF_vars(SetupMagnetAttachPrivate) /\ WF_vars(SetupReconcilePreCheck) /\ WF_vars(SetupReconcilePublish)
    /\ WF_vars(SetupEmitMetadata) /\ WF_vars(SetupEmitMetadataCheck) /\ WF_vars(DeliverCallback)
    /\ WF_vars(RunExitOnStop) /\ WF_vars(FinishDownloadBegin) /\ WF_vars(FinishDownloadEmitCompleted)
    /\ WF_vars(FinishDownloadSyncOK)
    /\ WF_vars(CoreFinalizeSeedCommit) /\ WF_vars(RunWaitFinalizedWake) /\ WF_vars(RunEnterSeeding)
    /\ WF_vars(SeedingGoalSendAnnounce) /\ WF_vars(SeedingGoalEmitCompleted)
    /\ WF_vars(SeedingMissingCleanupClaim) /\ WF_vars(SeedingMissingSendAnnounce) /\ WF_vars(SeedingMissingNotify)
    /\ WF_vars(ShutdownFinishInit) /\ WF_vars(ShutdownFinishOnDone) /\ WF_vars(UpdateOptionsSelectFileCommit)

CrossModuleFinalizerFairness == WF_vars(CoreFinalizeSeedPrep) /\ WF_vars(CoreFinalizeSucceedNoSeed)

NormalProgressFairness ==
    /\ InternalFairness /\ CrossModuleFinalizerFairness
    /\ WF_vars(SetupMagnetGotInfo) /\ WF_vars(DownloadPiecesComplete) /\ WF_vars(SeedingGoalReachedClaim)

Spec               == Init /\ [][Next]_vars /\ InternalFairness /\ CrossModuleFinalizerFairness
InternalSpec       == Init /\ [][Next]_vars /\ InternalFairness
NormalProgressSpec == Init /\ [][Next]_vars /\ NormalProgressFairness

-----------------------------------------------------------------------------
(* 4. Safety Invariants & Temporal Properties *)

TypeOK ==
    /\ cfg \in [scenario : Scenarios, wantSeed : BOOLEAN] /\ phase \in Phases /\ runPC \in RunPCs /\ coreState \in CoreStates
    /\ storage \in [mode : StorageModes, openPart : BOOLEAN, rebound : BOOLEAN] /\ subTrackers \subseteq RealClients
    /\ pub \in [live : BOOLEAN, ever : BOOLEAN, data : BOOLEAN, storage : BOOLEAN, stopped : 0..2]
    /\ priv \in [live : BOOLEAN, ever : BOOLEAN, data : BOOLEAN, stopped : 0..2] /\ stopped \in BOOLEAN /\ canceled \in BOOLEAN
    /\ sess \in [client : Clients, layoutSet : BOOLEAN, isPrivate : BOOLEAN,
                 stoppedSent : BOOLEAN, finClosed : BOOLEAN, seedAnnCl : Clients]
    /\ sel \in [inFlight : BOOLEAN, ver : {1, 2}, announced : 0..2, complete : BOOLEAN]
    /\ onFin \in OnFinPCs
    /\ cb \in [kind : CallbackKinds, initStopped : BOOLEAN, metaVer : 0..2] /\ shut \in [pc : ShutPCs, ctxExpired : BOOLEAN]
    /\ trackerSub \subseteq {"pre", "post"} /\ obs \in [spuriousErr : BOOLEAN, selAtStart : 0..2]

BEP27ZeroLeakIsolation ==
    isPrivate => /\ ~pub.data /\ ~pub.storage /\ subTrackers = {}
                 /\ (~isMagnet => ~pub.ever) /\ ((isMagnet /\ priv.ever) => (pub.stopped >= 1 /\ ~pub.live))

PhaseStorageCoherence ==
    /\ (initialSeed => phase \notin {"Downloading", "Finalizing"} /\ storage.mode \notin {"Downloading", "Finalizing"})
    /\ (phase = "Downloading" => storage.mode = "Downloading") /\ (phase = "Seeding" => storage.mode = "Seeding")
    /\ (storage.mode = "Finalizing" => phase \in {"Finalizing", "Closed"})
    /\ ((phase = "Seeding" /\ ~initialSeed) => storage.rebound) /\ (priv.live => isPrivate) /\ ~(pub.live /\ priv.live)
    /\ ((~initialSeed /\ phase \in {"Downloading", "Finalizing", "Seeding"} /\ runPC \notin {"EmitMetadata", "EmitMetadataCheck"})
        => (sel.announced > 0 /\ sel.announced = obs.selAtStart))

FinalizerHandleExclusivity ==
    /\ (storage.mode = "Finalizing" => ~storage.openPart)
    /\ ((coreState = "Finalizing" /\ onFin = "Idle") => (~storage.openPart /\ storage.mode \in {"Finalizing", "Closed"}))
    /\ (storage.mode = "Seeding" => (~storage.openPart /\ (storage.rebound \/ initialSeed)))

AtMostOnceStoppedPerClient ==
    pub.stopped <= 1 /\ priv.stopped <= 1 /\ (pub.stopped > 0 => pub.ever) /\ (priv.stopped > 0 => priv.ever)

NoLeakedResourcesOnShutdown ==
    SessionTerminated =>
        /\ ~pub.live /\ ~priv.live /\ sess.client = "None"
        /\ ~storage.openPart /\ storage.mode \in {"Unopened", "Closed"} /\ phase = "Closed"

StoppedAnnouncedOnCleanShutdown ==
    (SessionTerminated /\ ~shut.ctxExpired) => (pub.ever => pub.stopped = 1) /\ (priv.ever => priv.stopped = 1)

NoCallbackAfterShutdownReturned == (cb.kind # "None") => (shut.pc # "Done")
NoCallbackInitiatedAfterStopped == (cb.kind # "None") => ~cb.initStopped
NoSpuriousErrorOnShutdown       == ~obs.spuriousErr
NoStrandedSeedingAfterShutdown ==
    [][(coreState # "Seeding" /\ coreState' = "Seeding" /\ ~initialSeed) =>
        (~stopped' /\ ~canceled' /\ phase' = "Seeding" /\ storage'.mode = "Seeding" /\ targetLive' /\ targetData')]_vars

MonotonicPhaseAndSelectionLock ==
    /\ [][phase' = phase \/ IsLegalPhaseTransition(phase, phase', initialSeed)]_vars
    /\ [][(initialSeed \/ stopped \/ phase \in {"Finalizing", "Seeding", "Closed"}) => (sel'.ver = sel.ver)]_vars

NoStuckWaitFinalized     == [](runPC = "WaitFinalized" => <>(runPC # "WaitFinalized"))
NoStuckFinalizing        == [](phase = "Finalizing" => <>(phase \in {"Seeding", "Closed"}))
ShutdownAlwaysTerminates == [](ShutRequested => <>(SessionTerminated /\ shut.pc = "Done" /\ phase = "Closed"))

NormalSetupEventuallyReachesDownloadOrSeed ==
    ([](~ShutRequested /\ ~canceled /\ coreState # "Error")
     /\ (~isMagnet \/ <>(runPC \in {"MagPubStorageOpened", "MagDetachPub"}))) => <>(runPC \in {"Downloading", "Seeding"})

NormalPathEventuallyTerminates ==
    <>(SessionTerminated) /\ ([](coreState # "Error") => <>(SessionTerminated /\ coreState = "Completed"))
NormalPathEventuallyReachesDownloadOrSeed == [](coreState # "Error") => <>(runPC \in {"Downloading", "Seeding"})

=============================================================================
