----------------------------- MODULE RangeSteal -----------------------------
(***************************************************************************
 * Protocol-Level TLA+ Specification of Kakera's HTTP Work-Stealing
 * Download Engine (core/internal/rangesteal).
 *
 * Refinement Mapping (symbol-level only; see core/internal/rangesteal):
 *   phase      <-> Session.phase (sessionPhase: probing, transferring,
 *                  flushing, pausing, errorFlushing, stopping)
 *   sess       <-> Session control & lifecycle record:
 *                    outcome   = Session.outcome (terminalOutcome)
 *                    termErr   = Session.termErr class (linkExpired|other)
 *                    stopReq   = Session.stopRequested (atomic.Bool)
 *                    pausePend = queued ctrlStop{pause: true} on control lane
 *                    runCtx    = async runCtx cancellation state
 *                                (live|canceled|afterErr for BG-RS-04)
 *                    cleaned   = post-actor runSession teardown completed
 *                    resolved  = Session.metaResolved (atomic.Bool)
 *                    ver       = Session.meta.ETag (resolved or seeded)
 *                    sinkOpen  = Session.sink != nil
 *                    sched     = synchronous scheduleNext() trigger pending
 *                    retry     = Session.waitingRetry
 *   probe      <-> initial executeProbe / ctrlProbeDone lifecycle:
 *                    st      = none|running|partReset|doneOK|doneErr
 *                    mGen    = ctrlProbeDone.mirrorGen
 *                    ver     = probed primary ETag
 *                    wiped   = unified partWiped / priorProgressWiped
 *                              (persists across Cancel/RunCtxCancel to
 *                              runSession's resetProbedProgress fallback)
 *                    reprobe = Session.reprobeRequested
 *   prior      <-> resumed TaskProgress (Segments, ETag) before resolution
 *   mpool      <-> mirrorPool {gen, tries = consecutiveTransient}
 *   mirrors[m] <-> mirrorEntry health & remote server version:
 *                    remote  = v1|v2|badMeta (incompatible length or !range)
 *                    st      = unprobed|probing|healthy|penalized|expired|fatal
 *                    hasErr  = consecutiveErrs > 0
 *                    etag    = probed per-mirror ExpectedETag (If-Match)
 *                    lastErr = mirrorEntry.lastErr class (immutable once
 *                              expired|fatal; never poisoned by selfCanceled)
 *   mProbeGen[m] <-> in-flight dynamic mirror probe {gen, can} (gen = 0 idle;
 *                    can = TRUE once dynamicProbeGen bumped by cancelMirrorProbes;
 *                    MirrorProbesInFlight models Session.mirrorProbesInFlight)
 *   pending    <-> coalesced Session.pendingQueue (enqueuePending/popPending)
 *   wStage[w]  <-> worker goroutine stage (idle|acquiring|fetching|
 *                  submitting|sliceDone|exiting)
 *   wSlice[w]  <-> ActiveSlice + workerState (start, cursor = ReadCursor,
 *                  end = End, mirror, mGen, etag, evict = evictReason,
 *                  subEnd = submitted end before ReadCursor.Store, err)
 *   disk       <-> DiskSink & OS page-cache durability layers:
 *                    pending[b] = submitted writes awaiting WriteAt
 *                    written[b] = OS page cache (post-WriteAt, unsynced)
 *                    synced[b]  = power-loss durable bytes (post-Sync/Flush)
 *                    acks       = queued ctrlAckFlushed messages
 *   prog       <-> Session progress & snapshot state:
 *                    flushed  = Session.flushedSegments
 *                    durable  = Session.durableSegments
 *                    snap     = Session.snapshot.Segments
 *                    snapETag = Session.snapshot.ETag
 *   sync       <-> checkpoint Sync lifecycle {st, cand} (handleCheckpointTick,
 *                  startCheckpointSync, handleAckDurable)
 *   flush      <-> FlushAndSync lifecycle {st = none|comp|term,
 *                  termStarted = terminalFlushStarted,
 *                  lastCov = lastFlushCovered, repeats = incompleteFlushRepeats}
 *   fault      <-> finite adversarial fault budget {budget, seen}
 *
 *   ProbeWipePartOnMismatch / ProbeFinish* / HandleProbeDone
 *              <-> launchProbe / executeProbe / inspectOrResetPartFile /
 *                  handleProbeDone / resetProbedProgress / enterTransferPhase
 *   ScheduleNext <-> single-clock scheduleNext / maybeProbeReadyMirrors /
 *                  maybeSpawnWorkers / startCompletionFlush / abortWithError
 *   HandleMirrorProbed* <-> handleMirrorProbed / validateDynamicMirrorProbe /
 *                  mirrorPool.applyDynamicProbeOutcome
 *   MirrorPenaltyExpire <-> wall-clock passing mirrorEntry.penalizedUntil
 *   AllocateSlice <-> handleRequest / allocateSliceForWorker / claimNextSlice /
 *                  stealFromActive
 *   WorkerReadAndSubmit / WorkerAdvanceCursor / WorkerFinishSlice*
 *              <-> runWorker / executeSlice / processReadChunk (models the
 *                  lock-free Submit-before-ReadCursor.Store steal overlap)
 *   HandleSliceDone / HandleWorkerExit <-> handleSliceDone / handleWorkerExit
 *   DiskWriteBlock / HandleAckFlushed <-> DiskSink WriteAt / onAckFlushed /
 *                  handleAckFlushed
 *   StartCheckpointSync / DiskFinishSync / ActorHandleAckDurable
 *              <-> handleCheckpointTick / startCheckpointSync /
 *                  handleAckDurable
 *   HandleFlushDone* / StartTerminalFlush / HandlePauseFlushDone*
 *              <-> handleFlushDone / verifyCompletionAfterFlush /
 *                  maybeStartTerminalFlush / handlePauseFlushDone
 *   HandleRetryWakeup / WatchdogEvictWorker / UserHotSwapURIs
 *              <-> handleRetryWakeup / handleWatchdogTick / applyHotSwapURIs
 *   UserRequestPause / ActorHandlePause / UserCancel / RunCtxCancel /
 *   StopCleanup <-> Session.Pause / Session.Cancel / handleStop / runSession
 *
 * Abstracted out (verified in Layer-2/3 Go tests, DST & state_contracts.json):
 *   - Dual-read clock.Now() TOCTOU in scheduleNext (single-clock in Go;
 *     covered by TestRegression_ScheduleNextDualClockTOCTOU), separate
 *     priorProgressWiped vs ctrlProbeDone.partWiped atomic/flag plumbing
 *     (unified into probe.wiped; note Go keeps priorProgressWiped
 *     monotonically true once set so emitTerminalCallbacks can emit
 *     OnProgress on post-wipe error, whereas emitTerminalCallbacks is outside
 *     the model and probe.wiped clears on relaunch/StopCleanup), and mirror
 *     penalty timestamps / backoff durations / EWMA / RTT scoring / rate
 *     limiters.
 *   - Non-ranged mode (!rangedMode), task.UnknownLength, and totalLength == 0.
 *   - DiskSink write/sync/flush/close I/O errors (msg.diskErr, sticky sink
 *     errors; DiskPipeline.tla verifies the sink's internal sticky-error
 *     contract, not Session's caller-side handlers — see BG-RS-04 in manifest.json).
 *   - Cross-mirror content identity at probe time (validateDynamicMirrorProbe
 *     checks ContentLength and AcceptRanges only; same-mirror mid-transfer
 *     mutation is enforced by per-mirror If-Match: m.etag).
 *   - Dynamic mirror probes are tracked per mirror index (at most one active
 *     per slot); in Go mirrorProbesInFlight is an integer counter allowing
 *     overlapping probes after HotSwapURIs, so stale HandleMirrorProbedNormal
 *     re-arms sess.sched to avoid artificial slot starvation.
 *   - TriggerRunCtxCancel models async runCtx cancellation across all active
 *     phases (probing, transferring, flushing, pausing, errorFlushing) while
 *     DualActor drains in-flight canceled control messages before RunCtxCancel
 *     completes teardown: pure runCtx cancel suppresses spurious outcomeError
 *     (NoSpuriousErrorOnRunCtxCancel), whereas hard runCtx cancel during
 *     errorFlushing (runCtx = "afterErr", BG-RS-04) aborts FlushAndSync while
 *     preserving pre-existing outcomeError/ErrLinkExpired.
 *   - Single initial probe goroutine (probeGen fencing beyond mirrorGen is
 *     structurally enforced by !probeActive and covered by Go tests);
 *     maybeSpawnWorkers suppresses spawning once stopReq is set (in Go a
 *     late-spawned worker receives sliceGrant{stop: true} after ctrlStop).
 *   - ActorHandleAckDurable triggers completion flush when no work remains
 *     but omits re-running scheduleNext when work remains.
 *   - Canonicalization of dead mirror/pool/flush fields on pausing,
 *     errorFlushing, and stopping (preserving mProbeGen[m] /= 0 occupancy
 *     and probe.wiped until StopCleanup).
 *
 * Status, retired defects (TLA-01..04/11), boundary gaps, mutation probes,
 * and invariant-to-test links live in docs/tla/manifest.json.
 ***************************************************************************)

EXTENDS Naturals, FiniteSets

CONSTANTS TotalBlocks, MinSplit, Workers, Mirrors, MaxMirrorGen, MaxTries, MaxFaults,
          EnableCheckpointSync, MaxIncompleteFlushes, AllowUserStop, AllowUnboundedStall, AllowUnboundedIncompleteFlush

ASSUME /\ TotalBlocks \in Nat /\ TotalBlocks >= 2 /\ MinSplit \in Nat /\ MinSplit >= 2 /\ MinSplit <= TotalBlocks
       /\ Workers /= {} /\ Mirrors /= {} /\ MaxMirrorGen >= 2 /\ MaxTries >= 1 /\ MaxFaults >= 0 /\ MaxIncompleteFlushes \in Nat
       /\ (AllowUnboundedIncompleteFlush => MaxIncompleteFlushes >= 1)
       /\ {EnableCheckpointSync, AllowUserStop, AllowUnboundedStall, AllowUnboundedIncompleteFlush} \subseteq BOOLEAN

Blocks == 0..(TotalBlocks - 1)   Versions == {"v1", "v2"}   OptVers == {"none", "v1", "v2"}
MinSet(S)      == CHOOSE x \in S : \A y \in S : x <= y   MaxVal(a, b) == IF a >= b THEN a ELSE b
IncCap(x, cap) == IF x < cap THEN x + 1 ELSE cap         RangeSet(a, b) == IF a < b THEN a..(b - 1) ELSE {}
PrimaryMirror  == MinSet(Mirrors)   SplitMid(c, e) == c + ((e - c) \div 2)
CanSplit(c, e) == e > c /\ (e - c) >= MinSplit /\ SplitMid(c, e) > c /\ SplitMid(c, e) < e
FirstPendingEnd(S, s) == MinSet({k \in (s + 1)..TotalBlocks : k = TotalBlocks \/ k \notin S})

EmptyPrior  == [segs |-> {}, etag |-> "none"]   EmptySync == [st |-> "none", cand |-> {}]
EmptyProbe  == [st |-> "none", mGen |-> 0, ver |-> "none", wiped |-> FALSE, reprobe |-> FALSE]
EmptySlice  == [start |-> 0, cursor |-> 0, end |-> 0, mirror |-> PrimaryMirror, mGen |-> 0, etag |-> "none", evict |-> "none", subEnd |-> 0, err |-> "none"]
EmptyMProbe == [gen |-> 0, can |-> FALSE]       DeadPool  == [gen |-> 1, tries |-> 0]
EmptySink   == [b \in Blocks |-> {}]            EmptyDisk == [b \in Blocks |-> "none"]
EmptyProg   == [flushed |-> {}, durable |-> {}, snap |-> {}, snapETag |-> "none"]
EmptyFlush  == [st |-> "none", termStarted |-> FALSE, lastCov |-> 0, repeats |-> 0]
DeadMirrors == [m \in Mirrors |-> [remote |-> "v1", st |-> "unprobed", hasErr |-> FALSE, etag |-> "none", lastErr |-> "none"]]
WriteBlockVal(cur, ver) == IF cur = "none" \/ cur = ver THEN ver ELSE "corrupt"
IsDeadMirror(me)  == me.st \in {"expired", "fatal"}
CancelMProbes(pg) == [m \in Mirrors |-> IF pg[m].gen /= 0 THEN [pg[m] EXCEPT !.can = TRUE] ELSE pg[m]]
TermDeadIsExpired(ms) == LET es == {m \in Mirrors : ms[m].st = "expired" /\ ms[m].lastErr /= "none"} IN es /= {} /\ ms[MinSet(es)].lastErr = "expired"

VARIABLES phase, sess, probe, prior, mpool, mirrors, mProbeGen, pending, wStage, wSlice, disk, prog, sync, flush, fault
ctrlVars   == <<phase, sess, probe, prior>>    mirrorVars == <<mpool, mirrors, mProbeGen>>
workVars   == <<pending, wStage, wSlice>>      ioVars     == <<disk, prog, sync, flush>>
vars       == <<ctrlVars, mirrorVars, workVars, ioVars, fault>>

\* --- Derived predicates & shared transition helpers ---

ProbeActive == probe.st /= "none"              MirrorProbesInFlight == Cardinality({m \in Mirrors : mProbeGen[m].gen /= 0})
LiveWorkers == {w \in Workers : wStage[w] /= "idle"}
ActiveWorkers == {w \in Workers : wStage[w] \in {"fetching", "submitting", "sliceDone"}}
FlushingInFlight == flush.st /= "none"         SyncInFlight == sync.st /= "none"
FlushDoneFastExitClear    == ~ProbeActive /\ MirrorProbesInFlight = 0 /\ LiveWorkers = {} /\ ~SyncInFlight
TerminalFlushBarrierClear == FlushDoneFastExitClear /\ ~FlushingInFlight
HasRemainingWork          == pending /= {} \/ ActiveWorkers /= {}

StealableWorkers == {w \in Workers : wStage[w] \in {"fetching", "submitting"} /\ wSlice[w].evict = "none"
                                     /\ CanSplit(MaxVal(wSlice[w].start, wSlice[w].cursor), wSlice[w].end)}
BestStealWorker  == CHOOSE w \in StealableWorkers :
    LET wr == wSlice[w].end - MaxVal(wSlice[w].start, wSlice[w].cursor) IN
    \A u \in StealableWorkers : LET ur == wSlice[u].end - MaxVal(wSlice[u].start, wSlice[u].cursor) IN wr > ur \/ (wr = ur /\ w <= u)
HasAssignableWork == pending /= {} \/ StealableWorkers /= {}

Exhausted == mpool.tries >= MaxTries            Healthy(ms) == {m \in Mirrors : ms[m].st = "healthy"}
EligibleHealthy(ms)  == {m \in Mirrors : ms[m].st = "healthy" /\ (~Exhausted \/ ~ms[m].hasErr)}
EligibleUnprobed(ms) == {m \in Mirrors : ms[m].st = "unprobed" /\ (~Exhausted \/ ~ms[m].hasErr)}
Probing(ms)    == {m \in Mirrors : ms[m].st = "probing"}   Viable(ms) == {m \in Mirrors : ~IsDeadMirror(ms[m])}
NeedsRetry(ms) == {m \in Mirrors : ms[m].st = "penalized"} /= {}
IfMatchValid(sl) == mirrors[sl.mirror].remote = sl.etag
BestHealthyMirror == LET eh == EligibleHealthy(mirrors) IN
    IF \E m \in eh : ~mirrors[m].hasErr THEN CHOOSE m \in eh : ~mirrors[m].hasErr /\ \A n \in eh : ~mirrors[n].hasErr => m <= n ELSE MinSet(eh)

SinkPendingBlocks == {b \in Blocks : disk.pending[b] /= {}}   WrittenDomain == {b \in Blocks : disk.written[b] /= "none"}
SyncedDomain == {b \in Blocks : disk.synced[b] /= "none"}     ActiveUncoveredBlocks == UNION {RangeSet(MaxVal(wSlice[w].start, wSlice[w].cursor), wSlice[w].end) : w \in ActiveWorkers}
AllQuiesced == phase = "stopping" /\ sess.cleaned /\ ~sess.pausePend /\ ~sess.sinkOpen /\ ~sess.sched /\ ~sess.retry /\ TerminalFlushBarrierClear
SetSnap(s, v)     == [prog EXCEPT !.snap = s, !.snapETag = v]       SetDur(d) == [prog EXCEPT !.durable = d, !.snap = d, !.snapETag = sess.ver]
WithSched(s, fl)  == IF fl /\ ~s.sched THEN [s EXCEPT !.sched = TRUE] ELSE s
Penalize(ms, m)   == IF IsDeadMirror(ms[m]) THEN ms
                     ELSE [ms EXCEPT ![m].st = IF @ = "healthy" THEN "penalized" ELSE @, ![m].hasErr = TRUE, ![m].lastErr = "transient"]
Thaw(me)          == [me EXCEPT !.st = IF me.etag /= "none" THEN "healthy" ELSE "unprobed"]   CanLagFlush == AllowUnboundedIncompleteFlush \/ MaxIncompleteFlushes > 0
SpendFault(free)  == (free \/ fault.budget > 0) /\ fault' = [budget |-> IF free THEN fault.budget ELSE fault.budget - 1, seen |-> TRUE]
EvictPeers(skip, filt, m, g) == [u \in Workers |-> IF u \in skip THEN EmptySlice
    ELSE IF u \in ActiveWorkers /\ wSlice[u].evict = "none" /\ (~filt \/ (wSlice[u].mirror = m /\ wSlice[u].mGen = g))
         THEN [wSlice[u] EXCEPT !.evict = "hotSwap"] ELSE wSlice[u]]

ClearDeadFields ==
    /\ prior' = EmptyPrior /\ mpool' = DeadPool /\ mirrors' = DeadMirrors /\ mProbeGen' = [m \in Mirrors |-> EmptyMProbe]
    /\ pending' = {} /\ wStage' = [w \in Workers |-> "idle"] /\ wSlice' = [w \in Workers |-> EmptySlice]
    /\ disk' = [disk EXCEPT !.pending = EmptySink, !.acks = {}] /\ sync' = EmptySync /\ flush' = EmptyFlush
    /\ fault' = [fault EXCEPT !.budget = 0]

EnterDrain(ph, out, err, clrPause, nextPG) ==
    /\ phase' = ph /\ pending' = {} /\ mpool' = DeadPool /\ mirrors' = DeadMirrors
    /\ mProbeGen' = [m \in Mirrors |-> IF nextPG[m].gen /= 0 THEN [gen |-> 1, can |-> TRUE] ELSE EmptyMProbe]
    /\ sess' = [sess EXCEPT !.pausePend = IF clrPause THEN FALSE ELSE @, !.outcome = out, !.termErr = err, !.sched = FALSE, !.retry = FALSE]
    /\ flush' = [flush EXCEPT !.lastCov = 0, !.repeats = 0]

FastStop(out, err, rc, pub) ==
    /\ phase' = "stopping" /\ probe' = [EmptyProbe EXCEPT !.wiped = probe.wiped]
    /\ sess' = [sess EXCEPT !.stopReq = TRUE, !.pausePend = FALSE, !.outcome = out, !.termErr = err, !.runCtx = rc, !.sched = FALSE, !.retry = FALSE]
    /\ prog' = (IF pub THEN SetSnap(prog.durable, sess.ver) ELSE prog) /\ ClearDeadFields

TriggerRunCtxDrain ==
    /\ mpool' = DeadPool /\ mirrors' = DeadMirrors /\ mProbeGen' = [m \in Mirrors |-> EmptyMProbe]
    /\ sync' = EmptySync /\ fault' = [fault EXCEPT !.budget = 0]

\* --- Initial state (4 canonical modes) ---

Init == \E mode \in {"fresh", "resumeMatch", "resumeMismatch", "singleViable"} :
    LET pSegs == IF mode \in {"fresh", "singleViable"} THEN {} ELSE {0}
        pETag == IF mode \in {"fresh", "singleViable"} THEN "none" ELSE IF mode = "resumeMatch" THEN "v1" ELSE "v2"
        iDisk == [b \in Blocks |-> IF b \in pSegs THEN pETag ELSE "none"] IN
    /\ phase = "probing" /\ prior = [segs |-> pSegs, etag |-> pETag]
    /\ sess = [outcome |-> "none", termErr |-> "none", stopReq |-> FALSE, pausePend |-> FALSE, runCtx |-> "live",
               cleaned |-> FALSE, resolved |-> FALSE, ver |-> pETag, sinkOpen |-> FALSE, sched |-> FALSE, retry |-> FALSE]
    /\ probe = [st |-> "running", mGen |-> 1, ver |-> "v1", wiped |-> FALSE, reprobe |-> FALSE]
    /\ mpool = DeadPool /\ mProbeGen = [m \in Mirrors |-> EmptyMProbe]
    /\ mirrors = [m \in Mirrors |-> [remote |-> IF mode = "singleViable" /\ m /= PrimaryMirror THEN "badMeta" ELSE "v1",
                                     st |-> "unprobed", hasErr |-> FALSE, etag |-> "none", lastErr |-> "none"]]
    /\ pending = {} /\ wStage = [w \in Workers |-> "idle"] /\ wSlice = [w \in Workers |-> EmptySlice]
    /\ disk = [pending |-> EmptySink, written |-> iDisk, synced |-> iDisk, acks |-> {}]
    /\ prog = [flushed |-> pSegs, durable |-> pSegs, snap |-> pSegs, snapETag |-> pETag]
    /\ sync = EmptySync /\ flush = EmptyFlush /\ fault = [budget |-> MaxFaults, seen |-> FALSE]

\* --- 1. Initial probe phase ---

ProbeWipePartOnMismatch ==
    /\ probe.st = "running" /\ phase \in {"probing", "pausing"} /\ prior.segs /= {} /\ prior.etag /= probe.ver
    /\ disk' = [pending |-> EmptySink, written |-> EmptyDisk, synced |-> EmptyDisk, acks |-> {}]
    /\ sess' = [sess EXCEPT !.sinkOpen = TRUE] /\ probe' = [probe EXCEPT !.st = "partReset", !.wiped = TRUE]
    /\ UNCHANGED <<phase, prior, mirrorVars, workVars, prog, sync, flush, fault>>

ProbeFinishOK ==
    /\ phase \in {"probing", "pausing"} /\ sess.runCtx = "live" /\ probe' = [probe EXCEPT !.st = "doneOK"]
    /\ \/ (probe.st = "running" /\ (prior.segs = {} \/ prior.etag = probe.ver) /\ sess' = [sess EXCEPT !.sinkOpen = TRUE])
       \/ (probe.st = "partReset" /\ UNCHANGED sess)
    /\ UNCHANGED <<phase, prior, mirrorVars, workVars, ioVars, fault>>

ProbeFinishErr ==
    /\ probe.st \in {"running", "partReset"} /\ (sess.runCtx /= "live" \/ phase = "pausing" \/ probe.reprobe \/ (phase = "probing" /\ fault.budget > 0))
    /\ IF sess.runCtx /= "live" \/ phase = "pausing" \/ probe.reprobe THEN UNCHANGED fault ELSE SpendFault(FALSE)
    /\ probe' = [probe EXCEPT !.st = "doneErr"] /\ sess' = [sess EXCEPT !.sinkOpen = FALSE]
    /\ UNCHANGED <<phase, prior, mirrorVars, workVars, ioVars>>

HandleProbeDone ==
    /\ probe.st \in {"doneOK", "doneErr"} /\ phase /= "stopping"
    /\ LET reprobeNow == probe.reprobe \/ probe.mGen /= mpool.gen
           initSegs == IF probe.wiped THEN {} ELSE prior.segs
           nDur == IF probe.wiped THEN {} ELSE prog.durable  nVer == IF probe.wiped THEN "none" ELSE sess.ver IN
       IF phase = "pausing" THEN
           /\ probe' = EmptyProbe /\ prior' = EmptyPrior
           /\ IF probe.wiped THEN prog' = EmptyProg /\ sess' = [sess EXCEPT !.ver = "none"] ELSE UNCHANGED <<prog, sess>>
           /\ UNCHANGED <<phase, mirrorVars, pending>>
       ELSE IF reprobeNow /\ sess.runCtx = "live" THEN
           /\ probe' = [st |-> "running", mGen |-> mpool.gen, ver |-> mirrors[PrimaryMirror].remote, wiped |-> FALSE, reprobe |-> FALSE]
           /\ prior' = (IF probe.wiped THEN EmptyPrior ELSE prior) /\ prog' = (IF probe.wiped THEN EmptyProg ELSE prog)
           /\ sess' = [sess EXCEPT !.sinkOpen = FALSE, !.ver = nVer] /\ UNCHANGED <<phase, mirrorVars, pending>>
       ELSE IF probe.st = "doneErr" THEN
           /\ phase' = "stopping" /\ probe' = EmptyProbe /\ prior' = EmptyPrior
           /\ sess' = IF sess.runCtx = "canceled"
                      THEN [sess EXCEPT !.stopReq = TRUE, !.outcome = "canceled", !.termErr = "none", !.sinkOpen = FALSE, !.ver = nVer]
                      ELSE [sess EXCEPT !.outcome = "error", !.termErr = "other", !.sinkOpen = FALSE, !.ver = nVer]
           /\ prog' = [flushed |-> IF probe.wiped THEN {} ELSE prog.flushed, durable |-> nDur, snap |-> nDur, snapETag |-> nVer]
           /\ UNCHANGED <<mirrorVars, pending>>
       ELSE
           /\ phase' = "transferring" /\ probe' = EmptyProbe /\ prior' = EmptyPrior /\ pending' = Blocks \ initSegs
           /\ sess' = [sess EXCEPT !.resolved = TRUE, !.ver = probe.ver, !.sched = (sess.runCtx = "live")]
           /\ prog' = [flushed |-> initSegs, durable |-> initSegs, snap |-> initSegs, snapETag |-> probe.ver]
           /\ mirrors' = IF probe.mGen = mpool.gen THEN [m \in Mirrors |-> [mirrors[m] EXCEPT
                !.st = IF m = PrimaryMirror THEN "healthy" ELSE "unprobed", !.hasErr = FALSE, !.lastErr = "none",
                !.etag = IF m = PrimaryMirror THEN probe.ver ELSE "none"]] ELSE mirrors
           /\ UNCHANGED <<mpool, mProbeGen>>
    /\ UNCHANGED <<wStage, wSlice, disk, sync, flush, fault>>

\* --- 2. Event-driven single-clock scheduleNext() ---

ScheduleNext ==
    /\ phase = "transferring" /\ sess.sched /\ sess.runCtx = "live"
    /\ IF ~HasRemainingWork THEN
           /\ sess' = [sess EXCEPT !.sched = FALSE, !.retry = FALSE]
           /\ IF LiveWorkers = {} /\ ~FlushingInFlight /\ ~SyncInFlight
              THEN phase' = "flushing" /\ flush' = [flush EXCEPT !.st = "comp"] /\ mProbeGen' = CancelMProbes(mProbeGen) /\ UNCHANGED <<mpool, mirrors>>
              ELSE UNCHANGED <<phase, flush, mirrorVars>>
           /\ UNCHANGED <<pending, wStage, prog>>
       ELSE
           LET targets == {m \in EligibleUnprobed(mirrors) : mProbeGen[m].gen = 0}
               nm == [m \in Mirrors |-> IF m \in targets THEN [mirrors[m] EXCEPT !.st = "probing"] ELSE mirrors[m]]
               npg == [m \in Mirrors |-> IF m \in targets THEN [gen |-> mpool.gen, can |-> FALSE] ELSE mProbeGen[m]]
               hasH == EligibleHealthy(nm) /= {}  isPr == Probing(nm) /= {} \/ EligibleUnprobed(nm) /= {}
               viable == Viable(nm) /= {}  allExp == ~viable /\ TermDeadIsExpired(nm)
               idle == {u \in Workers : wStage[u] = "idle"}
               spawn == hasH /\ ~sess.stopReq /\ HasAssignableWork /\ (\A u \in Workers : wStage[u] /= "acquiring") /\ idle /= {}
               abort == ~hasH /\ ~isPr /\ ~(viable /\ ~Exhausted) /\ ActiveWorkers = {} IN
           IF abort /\ allExp /\ sess.sinkOpen THEN
               EnterDrain("errorFlushing", "error", "linkExpired", FALSE, npg) /\ UNCHANGED <<wStage, prog>>
           ELSE
               /\ mirrors' = nm /\ mProbeGen' = npg /\ UNCHANGED <<mpool, flush>>
               /\ phase' = (IF abort THEN "stopping" ELSE phase) /\ pending' = (IF abort THEN {} ELSE pending)
               /\ wStage' = IF spawn THEN [wStage EXCEPT ![MinSet(idle)] = "acquiring"] ELSE wStage
               /\ prog' = IF abort THEN SetSnap(prog.durable, sess.ver) ELSE prog
               /\ sess' = IF abort THEN [sess EXCEPT !.sched = FALSE, !.retry = FALSE, !.outcome = "error",
                                                     !.termErr = IF allExp THEN "linkExpired" ELSE "other"]
                          ELSE [sess EXCEPT !.sched = FALSE,
                                            !.retry = IF ~hasH /\ ~Exhausted /\ ActiveWorkers = {} /\ NeedsRetry(nm)
                                                      THEN TRUE ELSE @]
    /\ UNCHANGED <<probe, prior, wSlice, disk, sync, fault>>

\* --- 3. Dynamic mirror probing & penalty expiration ---

HandleMirrorProbedNormal(m) ==
    /\ mProbeGen[m].gen /= 0 /\ phase /= "stopping" /\ sess.runCtx = "live" /\ mProbeGen' = [mProbeGen EXCEPT ![m] = EmptyMProbe]
    /\ LET pg == mProbeGen[m] IN
       IF phase \in {"pausing", "errorFlushing"} THEN UNCHANGED <<sess, mpool, mirrors>>
       ELSE IF pg.gen /= mpool.gen THEN sess' = WithSched(sess, phase = "transferring" /\ sess.runCtx = "live") /\ UNCHANGED <<mpool, mirrors>>
       ELSE IF phase /= "transferring" THEN mirrors' = [mirrors EXCEPT ![m].st = IF @ = "probing" THEN "unprobed" ELSE @] /\ UNCHANGED <<sess, mpool>>
       ELSE IF pg.can THEN
           mirrors' = [mirrors EXCEPT ![m].st = IF @ = "probing" THEN "unprobed" ELSE @] /\ sess' = WithSched(sess, sess.runCtx = "live") /\ UNCHANGED mpool
       ELSE IF mirrors[m].remote /= "badMeta" THEN
           /\ mirrors' = [mirrors EXCEPT ![m].st = "healthy", ![m].hasErr = FALSE, ![m].etag = mirrors[m].remote, ![m].lastErr = "none"]
           /\ mpool' = [mpool EXCEPT !.tries = 0] /\ sess' = WithSched(sess, sess.runCtx = "live")
       ELSE mirrors' = [mirrors EXCEPT ![m].st = "fatal", ![m].lastErr = "fatal"] /\ sess' = WithSched(sess, sess.runCtx = "live") /\ UNCHANGED mpool
    /\ UNCHANGED <<phase, probe, prior, workVars, ioVars, fault>>

HandleMirrorProbedFault(m) ==
    /\ mProbeGen[m].gen /= 0 /\ ~mProbeGen[m].can /\ phase = "transferring" /\ sess.runCtx = "live" /\ mProbeGen[m].gen = mpool.gen
    /\ \E kind \in {"transient", "expired"} :
        /\ SpendFault(kind = "transient" /\ AllowUnboundedStall)
        /\ mProbeGen' = [mProbeGen EXCEPT ![m] = EmptyMProbe] /\ sess' = [sess EXCEPT !.sched = TRUE]
        /\ mirrors' = IF kind = "expired" THEN [mirrors EXCEPT ![m].st = "expired", ![m].lastErr = "expired"]
                      ELSE [mirrors EXCEPT ![m].st = "penalized", ![m].hasErr = TRUE, ![m].lastErr = "transient"]
        /\ mpool' = IF kind = "transient" /\ ActiveWorkers = {} /\ Healthy(mirrors) = {}
                    THEN [mpool EXCEPT !.tries = IncCap(@, MaxTries)] ELSE mpool
    /\ UNCHANGED <<phase, probe, prior, workVars, ioVars>>

MirrorPenaltyExpire(m) ==
    /\ phase = "transferring" /\ sess.runCtx = "live" /\ ~sess.sched /\ mirrors[m].st = "penalized"
    /\ mirrors' = [mirrors EXCEPT ![m] = Thaw(@)] /\ UNCHANGED <<ctrlVars, mpool, mProbeGen, workVars, ioVars, fault>>

\* --- 4. Dual-cursor work-stealing & slice execution ---

AllocateSlice(w) ==
    /\ wStage[w] = "acquiring" /\ phase /= "stopping" /\ sess.runCtx = "live"
    /\ IF phase = "transferring" /\ sess.runCtx = "live" /\ HasAssignableWork /\ EligibleHealthy(mirrors) /= {} THEN
           LET m == BestHealthyMirror  hasIdle == \E u \in Workers : u /= w /\ wStage[u] = "idle"
               mk(s, e) == [start |-> s, cursor |-> s, end |-> e, mirror |-> m, mGen |-> mpool.gen,
                            etag |-> mirrors[m].etag, evict |-> "none", subEnd |-> 0, err |-> "none"] IN
           /\ wStage' = [wStage EXCEPT ![w] = "fetching"]
           /\ IF pending /= {} THEN
                  LET st == MinSet(pending)  en == FirstPendingEnd(pending, st)  np == pending \ RangeSet(st, en) IN
                  /\ pending' = np /\ wSlice' = [wSlice EXCEPT ![w] = mk(st, en)]
                  /\ sess' = WithSched(sess, hasIdle /\ (np /= {} \/ CanSplit(st, en)))
              ELSE
                  LET v == BestStealWorker  vc == MaxVal(wSlice[v].start, wSlice[v].cursor)
                      ve == wSlice[v].end   mid == SplitMid(vc, ve) IN
                  /\ wSlice' = [wSlice EXCEPT ![v].end = mid, ![w] = mk(mid, ve)]
                  /\ sess' = WithSched(sess, hasIdle /\ (CanSplit(vc, mid) \/ CanSplit(mid, ve))) /\ UNCHANGED pending
       ELSE
           LET tr == phase = "transferring" /\ sess.runCtx = "live" /\ HasAssignableWork
               unp == tr /\ EligibleUnprobed(mirrors) /= {}
               wait == tr /\ NeedsRetry(mirrors) /\ ~Exhausted IN
           /\ wStage' = [wStage EXCEPT ![w] = "exiting"] /\ UNCHANGED <<pending, wSlice>>
           /\ sess' = WithSched(IF wait /\ ~sess.retry THEN [sess EXCEPT !.retry = TRUE] ELSE sess, unp)
    /\ UNCHANGED <<phase, probe, prior, mirrorVars, ioVars, fault>>

WorkerReadAndSubmit(w) ==
    /\ wStage[w] = "fetching" /\ phase = "transferring" /\ sess.runCtx = "live" /\ wSlice[w].evict = "none"
    /\ LET sl == wSlice[w]  cur == sl.cursor  sizes == IF CanSplit(cur, sl.end) THEN {1, 2} ELSE {1} IN
       /\ cur < sl.end /\ IfMatchValid(sl)
       /\ \E sz \in sizes :
           LET se == IF cur + sz <= sl.end THEN cur + sz ELSE sl.end  ver == mirrors[sl.mirror].remote IN
           /\ se > cur /\ wStage' = [wStage EXCEPT ![w] = "submitting"] /\ wSlice' = [wSlice EXCEPT ![w].subEnd = se]
           /\ disk' = [disk EXCEPT !.pending =
                  [b \in Blocks |-> IF b \in RangeSet(cur, se) THEN disk.pending[b] \cup {ver} ELSE disk.pending[b]]]
    /\ UNCHANGED <<ctrlVars, mirrorVars, pending, prog, sync, flush, fault>>

WorkerAdvanceCursor(w) ==
    /\ wStage[w] = "submitting" /\ phase /= "stopping" /\ UNCHANGED <<ctrlVars, mirrorVars, pending, ioVars, fault>>
    /\ LET sl == wSlice[w]  nc == sl.subEnd  done == nc >= sl.end \/ sl.evict /= "none" \/ phase \in {"pausing", "errorFlushing"} \/ sess.runCtx /= "live" IN
       /\ wStage' = [wStage EXCEPT ![w] = IF done THEN "sliceDone" ELSE "fetching"]
       /\ wSlice' = [wSlice EXCEPT ![w].cursor = nc, ![w].subEnd = 0, ![w].err = IF ~done \/ nc >= sl.end THEN "none" ELSE "canceled"]

WorkerFinishSliceNormal(w) ==
    /\ wStage[w] = "fetching" /\ phase /= "stopping" /\ wSlice[w].cursor < wSlice[w].end
    /\ wStage' = [wStage EXCEPT ![w] = "sliceDone"] /\ UNCHANGED <<ctrlVars, mirrorVars, pending, ioVars, fault>>
    /\ \/ ((wSlice[w].evict /= "none" \/ phase \in {"pausing", "errorFlushing"} \/ sess.runCtx /= "live") /\ wSlice' = [wSlice EXCEPT ![w].err = "canceled"])
       \/ (wSlice[w].evict = "none" /\ phase = "transferring" /\ sess.runCtx = "live" /\ ~IfMatchValid(wSlice[w])
           /\ wSlice' = [wSlice EXCEPT ![w].err = "sourceChanged"])

WorkerFinishSliceFault(w) ==
    /\ wStage[w] = "fetching" /\ phase = "transferring" /\ sess.runCtx = "live" /\ wSlice[w].evict = "none" /\ wSlice[w].cursor < wSlice[w].end
    /\ UNCHANGED <<ctrlVars, mirrorVars, pending, ioVars>>
    /\ \E ek \in {"transient", "expired"} :
        SpendFault(ek = "transient" /\ AllowUnboundedStall) /\ wStage' = [wStage EXCEPT ![w] = "sliceDone"] /\ wSlice' = [wSlice EXCEPT ![w].err = ek]

HandleSliceDone(w) ==
    /\ wStage[w] = "sliceDone" /\ phase /= "stopping"
    /\ LET sl == wSlice[w]  rem == RangeSet(MaxVal(sl.start, sl.cursor), sl.end)
           sameGen == sl.mGen = mpool.gen  grew == sl.cursor > sl.start  deadM == IsDeadMirror(mirrors[sl.mirror])
           nt == IF grew THEN 0 ELSE IF deadM THEN mpool.tries ELSE IncCap(mpool.tries, MaxTries) IN
       /\ wStage' = [wStage EXCEPT ![w] = IF sess.stopReq \/ sess.runCtx /= "live" THEN "exiting" ELSE "acquiring"]
       /\ IF phase \in {"pausing", "errorFlushing"} THEN
              wSlice' = [wSlice EXCEPT ![w] = EmptySlice] /\ UNCHANGED <<phase, sess, mirrorVars, pending, prog, flush>>
          ELSE IF sess.runCtx /= "live" THEN
              pending' = pending \cup rem /\ wSlice' = [wSlice EXCEPT ![w] = EmptySlice] /\ UNCHANGED <<phase, sess, mirrorVars, prog, flush>>
          ELSE IF sl.err = "sourceChanged" /\ sl.evict = "none" THEN
              LET nm == IF deadM THEN mirrors ELSE [mirrors EXCEPT ![sl.mirror].st = "fatal", ![sl.mirror].lastErr = "fatal"]
                  dead == Viable(nm) = {}  expDead == dead /\ TermDeadIsExpired(nm) IN
              IF expDead /\ sess.sinkOpen THEN
                  EnterDrain("errorFlushing", "error", "linkExpired", FALSE, mProbeGen) /\ wSlice' = [wSlice EXCEPT ![w] = EmptySlice] /\ UNCHANGED prog
              ELSE
                  /\ mirrors' = nm /\ UNCHANGED <<mpool, mProbeGen, flush>> /\ phase' = IF dead THEN "stopping" ELSE phase
                  /\ pending' = (IF dead THEN {} ELSE pending \cup rem) /\ prog' = (IF dead THEN SetSnap(prog.durable, sess.ver) ELSE prog)
                  /\ wSlice' = IF dead THEN [wSlice EXCEPT ![w] = EmptySlice] ELSE EvictPeers({w}, TRUE, sl.mirror, sl.mGen)
                  /\ sess' = IF dead THEN [sess EXCEPT !.outcome = "error", !.termErr = IF expDead THEN "linkExpired" ELSE "other", !.sched = FALSE]
                             ELSE [sess EXCEPT !.sched = TRUE]
          ELSE
              /\ pending' = pending \cup rem /\ wSlice' = [wSlice EXCEPT ![w] = EmptySlice]
              /\ sess' = [sess EXCEPT !.sched = TRUE] /\ UNCHANGED <<phase, prog, mProbeGen, flush>>
              /\ IF sl.evict = "watchdog" THEN
                     /\ mirrors' = IF sameGen THEN Penalize(mirrors, sl.mirror) ELSE mirrors
                     /\ mpool' = [mpool EXCEPT !.tries = IF sameGen THEN nt ELSE IF grew THEN 0 ELSE @]
                 ELSE IF sl.evict = "hotSwap" THEN UNCHANGED <<mpool, mirrors>>
                 ELSE IF sl.err = "none" THEN
                     /\ mirrors' = [mirrors EXCEPT ![sl.mirror].st = IF @ = "penalized" THEN "healthy" ELSE @,
                                                   ![sl.mirror].hasErr = FALSE, ![sl.mirror].lastErr = IF deadM THEN @ ELSE "none"]
                     /\ mpool' = [mpool EXCEPT !.tries = 0]
                 ELSE IF sl.err = "expired" THEN
                     /\ mirrors' = IF deadM THEN mirrors ELSE [mirrors EXCEPT ![sl.mirror].st = "expired", ![sl.mirror].lastErr = "expired",
                                                                              ![sl.mirror].hasErr = IF grew THEN FALSE ELSE @]
                     /\ mpool' = [mpool EXCEPT !.tries = IF grew THEN 0 ELSE @]
                 ELSE mirrors' = Penalize(mirrors, sl.mirror) /\ mpool' = [mpool EXCEPT !.tries = nt]
    /\ UNCHANGED <<probe, prior, disk, sync, fault>>

HandleWorkerExit(w) ==
    /\ wStage[w] = "exiting" /\ phase /= "stopping" /\ sess.runCtx = "live"
    /\ wStage' = [wStage EXCEPT ![w] = "idle"] /\ wSlice' = [wSlice EXCEPT ![w] = EmptySlice]
    /\ sess' = IF phase = "transferring" THEN [sess EXCEPT !.sched = TRUE] ELSE sess
    /\ UNCHANGED <<phase, probe, prior, mirrorVars, pending, ioVars, fault>>

\* --- 5. Asynchronous DiskSink, checkpoint Sync & FlushAndSync ---

DiskWriteBlock(b) ==
    /\ disk.pending[b] /= {} /\ phase /= "stopping" /\ sess.runCtx = "live" /\ UNCHANGED <<ctrlVars, mirrorVars, workVars, prog, sync, flush, fault>>
    /\ \E v \in disk.pending[b] : disk' = [disk EXCEPT !.pending[b] = @ \ {v}, !.written[b] = WriteBlockVal(@, v), !.acks = @ \cup {b}]

HandleAckFlushed(b) ==
    /\ b \in disk.acks /\ phase /= "stopping" /\ sess.runCtx = "live" /\ UNCHANGED <<phase, probe, prior, mirrors, mProbeGen, workVars, sync, fault>>
    /\ LET nf == prog.flushed \cup {b}  unexh == b \notin prog.flushed /\ Exhausted IN
       /\ disk' = [disk EXCEPT !.acks = @ \ {b}] /\ prog' = [prog EXCEPT !.flushed = nf]
       /\ mpool' = (IF b \notin prog.flushed THEN [mpool EXCEPT !.tries = 0] ELSE mpool) /\ sess' = WithSched(sess, unexh /\ phase = "transferring")
       /\ flush' = (IF Cardinality(nf) > flush.lastCov THEN [flush EXCEPT !.repeats = 0] ELSE flush)

StartCheckpointSync ==
    /\ EnableCheckpointSync /\ phase = "transferring" /\ sess.runCtx = "live" /\ sess.sinkOpen /\ sync.st = "none" /\ prog.flushed /= prog.durable
    /\ sync' = [st |-> "running", cand |-> prog.flushed] /\ UNCHANGED <<ctrlVars, mirrorVars, workVars, disk, prog, flush, fault>>

DiskFinishSync ==
    /\ sync.st = "running" /\ phase /= "stopping" /\ sess.runCtx = "live" /\ UNCHANGED <<ctrlVars, mirrorVars, workVars, prog, flush, fault>>
    /\ \/ (disk' = [disk EXCEPT !.synced = disk.written] /\ sync' = [sync EXCEPT !.st = "readyOK"])
       \/ ((phase \in {"pausing", "errorFlushing"} \/ (~HasRemainingWork /\ LiveWorkers = {}))
           /\ sync' = [sync EXCEPT !.st = "readyErr"] /\ UNCHANGED disk)

ActorHandleAckDurable ==
    /\ sync.st \in {"readyOK", "readyErr"} /\ phase /= "stopping" /\ sess.runCtx = "live" /\ UNCHANGED <<probe, prior, mpool, mirrors, workVars, disk, fault>>
    /\ LET go == phase = "transferring" /\ ~HasRemainingWork /\ LiveWorkers = {} /\ ~FlushingInFlight IN
       /\ sync' = EmptySync /\ prog' = (IF sync.st = "readyOK" THEN SetDur(sync.cand) ELSE prog)
       /\ phase' = (IF go THEN "flushing" ELSE phase) /\ flush' = (IF go THEN [flush EXCEPT !.st = "comp"] ELSE flush)
       /\ mProbeGen' = (IF go THEN CancelMProbes(mProbeGen) ELSE mProbeGen)
       /\ sess' = (IF go THEN [sess EXCEPT !.retry = FALSE, !.sched = FALSE] ELSE sess)

FlushDoneBody ==
    /\ flush.st = "comp" /\ phase \in {"flushing", "pausing"} /\ sess.runCtx = "live" /\ disk.pending = EmptySink
    /\ disk' = [disk EXCEPT !.synced = disk.written]
    /\ IF phase = "pausing" THEN
           /\ prog' = IF FlushDoneFastExitClear THEN SetDur(prog.flushed) ELSE [prog EXCEPT !.durable = prog.flushed]
           /\ phase' = IF FlushDoneFastExitClear THEN "stopping" ELSE phase
           /\ flush' = [flush EXCEPT !.st = "none", !.termStarted = IF FlushDoneFastExitClear THEN TRUE ELSE @] /\ UNCHANGED <<sess, pending>>
       ELSE
           LET cov == Cardinality(prog.flushed)  nc == MaxVal(cov, flush.lastCov)
               nr == IF cov <= flush.lastCov THEN IncCap(flush.repeats, MaxIncompleteFlushes) ELSE 0
               done == prog.flushed = Blocks  giveUp == ~done /\ nr >= MaxIncompleteFlushes IN
           /\ prog' = SetDur(prog.flushed) /\ phase' = IF done \/ giveUp THEN "stopping" ELSE "transferring"
           /\ pending' = IF done \/ giveUp THEN pending ELSE pending \cup (Blocks \ prog.flushed)
           /\ sess' = IF done THEN [sess EXCEPT !.outcome = "completed", !.termErr = "none"]
                      ELSE IF giveUp THEN [sess EXCEPT !.outcome = "error", !.termErr = "other"]
                      ELSE [sess EXCEPT !.sched = TRUE]
           /\ flush' = IF done THEN [flush EXCEPT !.st = "none"]
                       ELSE IF giveUp THEN [flush EXCEPT !.st = "none", !.lastCov = 0, !.repeats = 0]
                       ELSE [flush EXCEPT !.st = "none", !.lastCov = nc, !.repeats = nr]
    /\ UNCHANGED <<probe, prior, mirrorVars, wStage, wSlice, sync>>

HandleFlushDoneNormal  == disk.acks = {} /\ FlushDoneBody /\ UNCHANGED fault
HandleFlushDoneLagging == disk.acks /= {} /\ CanLagFlush /\ SpendFault(AllowUnboundedIncompleteFlush) /\ FlushDoneBody

HandleFlushDonePauseTimeout ==
    /\ flush.st = "comp" /\ UNCHANGED <<probe, prior, mirrorVars, workVars, disk, sync>>
    /\ \/ /\ phase = "pausing" /\ SpendFault(FALSE) /\ UNCHANGED sess
          /\ phase' = IF FlushDoneFastExitClear THEN "stopping" ELSE phase
          /\ prog' = IF FlushDoneFastExitClear THEN SetSnap(prog.durable, sess.ver) ELSE prog
          /\ flush' = [flush EXCEPT !.st = "none", !.termStarted = IF FlushDoneFastExitClear THEN TRUE ELSE @]
       \/ /\ AllowUserStop /\ phase = "flushing" /\ sess.runCtx = "canceled" /\ UNCHANGED fault
          /\ phase' = "stopping" /\ prog' = SetSnap(prog.durable, sess.ver) /\ flush' = [flush EXCEPT !.st = "none"]
          /\ sess' = [sess EXCEPT !.stopReq = TRUE, !.outcome = "canceled", !.termErr = "none"]

StartTerminalFlush ==
    /\ phase \in {"pausing", "errorFlushing"} /\ sess.runCtx = "live" /\ ~flush.termStarted /\ TerminalFlushBarrierClear
    /\ phase' = (IF ~sess.sinkOpen THEN "stopping" ELSE phase) /\ prog' = (IF ~sess.sinkOpen THEN SetSnap(prog.durable, sess.ver) ELSE prog)
    /\ flush' = [flush EXCEPT !.termStarted = TRUE, !.st = IF sess.sinkOpen THEN "term" ELSE @]
    /\ UNCHANGED <<sess, probe, prior, mirrorVars, workVars, disk, sync, fault>>

PauseFlushDoneBody ==
    /\ flush.st = "term" /\ phase \in {"pausing", "errorFlushing"} /\ sess.runCtx = "live" /\ disk.pending = EmptySink
    /\ disk' = [disk EXCEPT !.synced = disk.written] /\ flush' = [flush EXCEPT !.st = "none"]
    /\ prog' = SetDur(prog.flushed) /\ phase' = "stopping" /\ UNCHANGED <<sess, probe, prior, mirrorVars, workVars, sync>>

HandlePauseFlushDoneNormal  == disk.acks = {} /\ PauseFlushDoneBody /\ UNCHANGED fault
HandlePauseFlushDoneLagging == disk.acks /= {} /\ CanLagFlush /\ SpendFault(AllowUnboundedIncompleteFlush) /\ PauseFlushDoneBody

HandlePauseFlushDoneTimeout ==
    /\ flush.st = "term" /\ phase = "pausing" /\ sess.runCtx = "live" /\ SpendFault(FALSE) /\ UNCHANGED <<sess, probe, prior, mirrorVars, workVars, disk, sync>>
    /\ flush' = [flush EXCEPT !.st = "none"] /\ prog' = SetSnap(prog.durable, sess.ver) /\ phase' = "stopping"

\* --- 6. Retry wakeup, watchdog, faults, external controls & teardown ---

HandleRetryWakeup ==
    /\ sess.retry /\ phase /= "stopping" /\ sess.runCtx = "live"
    /\ mirrors' = [m \in Mirrors |-> IF mirrors[m].st = "penalized" THEN Thaw(mirrors[m]) ELSE mirrors[m]]
    /\ sess' = [sess EXCEPT !.retry = FALSE, !.sched = IF phase = "transferring" THEN TRUE ELSE @]
    /\ UNCHANGED <<phase, probe, prior, mpool, mProbeGen, workVars, ioVars, fault>>

WatchdogEvictWorker(w) ==
    /\ phase = "transferring" /\ sess.runCtx = "live" /\ w \in ActiveWorkers /\ wSlice[w].evict = "none" /\ SpendFault(AllowUnboundedStall)
    /\ wSlice' = [wSlice EXCEPT ![w].evict = "watchdog"] /\ UNCHANGED <<ctrlVars, mirrorVars, pending, wStage, ioVars>>

RemoteMutateMirror(m) ==
    /\ phase = "transferring" /\ sess.runCtx = "live" /\ mirrors[m].st = "healthy" /\ mirrors[m].etag \in Versions /\ mirrors[m].remote = mirrors[m].etag
    /\ SpendFault(FALSE) /\ mirrors' = [mirrors EXCEPT ![m].remote = IF @ = "v1" THEN "v2" ELSE "v1"]
    /\ UNCHANGED <<ctrlVars, mpool, mProbeGen, workVars, ioVars>>

UserHotSwapURIs ==
    /\ phase \in {"probing", "transferring", "flushing"} /\ ~sess.stopReq /\ sess.runCtx = "live" /\ mpool.gen < MaxMirrorGen /\ SpendFault(FALSE)
    /\ LET nv == IF phase = "probing" THEN IF mirrors[PrimaryMirror].remote = "v1" THEN "v2" ELSE "v1" ELSE sess.ver IN
       /\ mpool' = [gen |-> mpool.gen + 1, tries |-> 0] /\ mProbeGen' = CancelMProbes(mProbeGen)
       /\ mirrors' = [m \in Mirrors |-> [remote |-> nv, st |-> "unprobed", hasErr |-> FALSE, etag |-> "none", lastErr |-> "none"]]
    /\ sess' = [sess EXCEPT !.retry = FALSE, !.sched = IF phase = "transferring" THEN TRUE ELSE @]
    /\ probe' = [probe EXCEPT !.reprobe = IF phase = "probing" THEN TRUE ELSE @]
    /\ wSlice' = IF phase = "transferring" THEN EvictPeers({}, FALSE, PrimaryMirror, 0) ELSE wSlice
    /\ UNCHANGED <<phase, prior, pending, wStage, ioVars>>

UserRequestPause ==
    /\ AllowUserStop /\ sess.runCtx = "live" /\ phase \in {"probing", "transferring", "flushing", "errorFlushing"} /\ ~sess.stopReq /\ ~sess.pausePend
    /\ sess' = [sess EXCEPT !.stopReq = TRUE, !.pausePend = TRUE] /\ UNCHANGED <<phase, probe, prior, mirrorVars, workVars, ioVars, fault>>

ActorHandlePause ==
    /\ sess.pausePend /\ ~sess.cleaned /\ sess.runCtx = "live"
    /\ IF phase \in {"stopping", "pausing"} THEN
           sess' = [sess EXCEPT !.pausePend = FALSE] /\ UNCHANGED <<phase, probe, mirrorVars, pending, flush>>
       ELSE EnterDrain("pausing", "paused", "none", TRUE, mProbeGen) /\ probe' = [probe EXCEPT !.reprobe = FALSE]
    /\ UNCHANGED <<prior, wStage, wSlice, disk, prog, sync, fault>>

UserCancel == AllowUserStop /\ sess.runCtx = "live" /\ phase /= "stopping" /\ FastStop("canceled", "none", sess.runCtx, TRUE)

TriggerRunCtxCancel ==
    /\ AllowUserStop /\ sess.runCtx = "live" /\ phase /= "stopping"
    /\ IF phase \in {"pausing", "errorFlushing"} \/ (phase = "transferring" /\ ActiveWorkers = {}) THEN
           FastStop(IF sess.outcome = "none" THEN "canceled" ELSE sess.outcome,
                    IF sess.outcome = "error" THEN sess.termErr ELSE "none",
                    IF sess.outcome = "error" THEN "afterErr" ELSE "canceled", FALSE)
       ELSE
           /\ sess' = [sess EXCEPT !.runCtx = "canceled", !.sched = FALSE, !.retry = FALSE]
           /\ TriggerRunCtxDrain /\ UNCHANGED <<phase, probe, prior, workVars, disk, prog, flush>>

RunCtxCancel ==
    /\ AllowUserStop /\ sess.runCtx /= "live" /\ phase /= "stopping"
    /\ FastStop(IF sess.outcome = "none" THEN "canceled" ELSE sess.outcome,
                IF sess.outcome = "error" THEN sess.termErr ELSE "none", sess.runCtx, FALSE)

StopCleanup ==
    /\ phase = "stopping" /\ ~sess.cleaned
    /\ LET rst == probe.wiped /\ ~sess.resolved  nDur == IF rst THEN {} ELSE prog.durable  nVer == IF rst THEN "none" ELSE sess.ver IN
       /\ sess' = [sess EXCEPT !.cleaned = TRUE, !.pausePend = FALSE, !.sinkOpen = FALSE, !.ver = nVer, !.sched = FALSE, !.retry = FALSE]
       /\ prog' = [flushed |-> IF rst THEN {} ELSE prog.flushed, durable |-> nDur, snap |-> nDur, snapETag |-> nVer] /\ probe' = EmptyProbe
    /\ ClearDeadFields /\ UNCHANGED phase

TerminatedStutter == AllQuiesced /\ UNCHANGED vars

\* --- Next-state relation & pure weak fairness ---

WorkerProgress(w) ==
    \/ AllocateSlice(w) \/ WorkerReadAndSubmit(w) \/ WorkerAdvanceCursor(w)
    \/ WorkerFinishSliceNormal(w) \/ HandleSliceDone(w) \/ HandleWorkerExit(w)

InternalProgress ==
    \/ ScheduleNext \/ RunCtxCancel
    \/ /\ ~sess.sched
       /\ \/ ProbeWipePartOnMismatch \/ ProbeFinishOK \/ HandleProbeDone \/ (\E m \in Mirrors : HandleMirrorProbedNormal(m))
          \/ (\E w \in Workers : WorkerProgress(w)) \/ (\E b \in Blocks : DiskWriteBlock(b) \/ HandleAckFlushed(b))
          \/ DiskFinishSync \/ ActorHandleAckDurable \/ HandleFlushDoneNormal \/ StartTerminalFlush
          \/ HandlePauseFlushDoneNormal \/ HandleRetryWakeup \/ ActorHandlePause \/ StopCleanup

Next ==
    \/ InternalProgress \/ (\E m \in Mirrors : MirrorPenaltyExpire(m))
    \/ /\ ~sess.sched
       /\ \/ ProbeFinishErr \/ (\E m \in Mirrors : HandleMirrorProbedFault(m) \/ RemoteMutateMirror(m))
          \/ (\E w \in Workers : WorkerFinishSliceFault(w) \/ WatchdogEvictWorker(w))
          \/ StartCheckpointSync \/ HandleFlushDoneLagging \/ HandleFlushDonePauseTimeout
          \/ HandlePauseFlushDoneLagging \/ HandlePauseFlushDoneTimeout
          \/ UserHotSwapURIs \/ UserRequestPause \/ UserCancel \/ TriggerRunCtxCancel \/ TerminatedStutter

Fairness ==
    /\ WF_vars(InternalProgress) /\ WF_vars(ScheduleNext) /\ WF_vars(~sess.sched /\ ActorHandlePause)
    /\ \A w \in Workers : WF_vars(~sess.sched /\ WorkerProgress(w))
    /\ (~AllowUnboundedIncompleteFlush => \A b \in Blocks : WF_vars(~sess.sched /\ HandleAckFlushed(b)))

Spec == Init /\ [][Next]_vars /\ Fairness

\* --- Type invariant, safety invariants & liveness properties ---

TypeOK ==
    /\ phase \in {"probing", "transferring", "flushing", "pausing", "errorFlushing", "stopping"}
    /\ sess.outcome \in {"none", "completed", "error", "paused", "canceled"} /\ sess.termErr \in {"none", "linkExpired", "other"}
    /\ sess.ver \in OptVers /\ sess.runCtx \in {"live", "canceled", "afterErr"}
    /\ {sess.stopReq, sess.pausePend, sess.cleaned, sess.resolved, sess.sinkOpen, sess.sched, sess.retry} \subseteq BOOLEAN
    /\ probe.st \in {"none", "running", "partReset", "doneOK", "doneErr"} /\ probe.mGen \in 0..MaxMirrorGen /\ probe.ver \in OptVers
    /\ {probe.wiped, probe.reprobe} \subseteq BOOLEAN /\ prior.segs \subseteq Blocks /\ prior.etag \in OptVers
    /\ mpool.gen \in 1..MaxMirrorGen /\ mpool.tries \in 0..MaxTries /\ pending \subseteq Blocks
    /\ \A m \in Mirrors :
        /\ mirrors[m].remote \in {"v1", "v2", "badMeta"} /\ mirrors[m].st \in {"unprobed", "probing", "healthy", "penalized", "expired", "fatal"}
        /\ mirrors[m].hasErr \in BOOLEAN /\ mirrors[m].etag \in OptVers /\ mirrors[m].lastErr \in {"none", "expired", "transient", "fatal", "selfCanceled"}
        /\ mProbeGen[m].gen \in 0..MaxMirrorGen /\ mProbeGen[m].can \in BOOLEAN
    /\ wStage \in [Workers -> {"idle", "acquiring", "fetching", "submitting", "sliceDone", "exiting"}]
    /\ \A w \in Workers :
        /\ {wSlice[w].start, wSlice[w].cursor, wSlice[w].end, wSlice[w].subEnd} \subseteq 0..TotalBlocks /\ wSlice[w].mirror \in Mirrors
        /\ wSlice[w].mGen \in 0..MaxMirrorGen /\ wSlice[w].etag \in OptVers /\ wSlice[w].evict \in {"none", "watchdog", "hotSwap"}
        /\ wSlice[w].err \in {"none", "transient", "expired", "sourceChanged", "canceled"}
    /\ disk.pending \in [Blocks -> SUBSET Versions] /\ disk.acks \subseteq Blocks /\ {disk.written, disk.synced} \subseteq [Blocks -> {"none", "v1", "v2", "corrupt"}]
    /\ {prog.flushed, prog.durable, prog.snap} \subseteq SUBSET Blocks /\ prog.snapETag \in OptVers
    /\ sync.st \in {"none", "running", "readyOK", "readyErr"} /\ sync.cand \subseteq Blocks
    /\ flush.st \in {"none", "comp", "term"} /\ flush.termStarted \in BOOLEAN /\ flush.lastCov \in 0..TotalBlocks /\ flush.repeats \in 0..MaxIncompleteFlushes
    /\ fault.budget \in 0..MaxFaults /\ fault.seen \in BOOLEAN

DiskAlignmentCheckPoint ==
    phase \in {"transferring", "flushing", "errorFlushing"} \/ (phase = "pausing" /\ ~ProbeActive) \/ (phase = "stopping" /\ sess.cleaned)

\* S1: Durability monotonicity & crash-consistency (all outcomes incl. canceled).
DurableSubsetOfFlushed == prog.durable \subseteq prog.flushed
FlushedSubsetOfWritten == DiskAlignmentCheckPoint => (prog.flushed \subseteq WrittenDomain)
DurableSubsetOfSynced  == DiskAlignmentCheckPoint => (prog.durable \subseteq SyncedDomain)
SnapshotConsistentWithDisk == DiskAlignmentCheckPoint =>
    /\ prog.snap \subseteq SyncedDomain /\ (prog.snap /= {} => \A b \in prog.snap : prog.snapETag = disk.synced[b])
    /\ ((~sess.resolved /\ prog.snap = {}) => prog.snapETag = "none")

\* S2: No cross-version byte stitching in page cache or synced disk.
NoCrossVersionStitching ==
    /\ \A b \in Blocks : disk.written[b] /= "corrupt" /\ disk.synced[b] /= "corrupt"
    /\ \A b1, b2 \in Blocks : (disk.written[b1] /= "none" /\ disk.written[b2] /= "none") => disk.written[b1] = disk.written[b2]
    /\ \A b1, b2 \in Blocks : (disk.synced[b1] /= "none" /\ disk.synced[b2] /= "none") => disk.synced[b1] = disk.synced[b2]

\* S3: Byte-range conservation across splits, lock-free overlaps, evictions & retries.
ByteRangeConservation == (phase \in {"transferring", "flushing"}) =>
    Blocks \subseteq (prog.flushed \cup disk.acks \cup SinkPendingBlocks \cup pending \cup ActiveUncoveredBlocks)

\* S4: Work-stealing slice geometry & pairwise-disjoint ownership.
SliceBoundsValid ==
    /\ \A w \in ActiveWorkers : wSlice[w].start <= wSlice[w].end /\ wSlice[w].start <= wSlice[w].cursor /\ RangeSet(wSlice[w].start, wSlice[w].end) \cap pending = {}
    /\ \A w1, w2 \in ActiveWorkers : w1 /= w2 => RangeSet(wSlice[w1].start, wSlice[w1].end) \cap RangeSet(wSlice[w2].start, wSlice[w2].end) = {}

\* S5: Sync/FlushAndSync mutual exclusion & 5-way terminal flush barrier.
SyncFlushMutualExclusion  == ~(SyncInFlight /\ FlushingInFlight)
TerminalFlushBarrierSound == (flush.st = "term") => FlushDoneFastExitClear

\* S6: Completed session guarantees all blocks durably synced with sess.ver.
CompletedDataIntact == (phase = "stopping" /\ sess.outcome = "completed") =>
    prog.durable = Blocks /\ prog.snap = Blocks /\ sess.ver \in Versions /\ \A b \in Blocks : disk.synced[b] = sess.ver

\* S7-S12: Terminal outcome, ErrLinkExpired durability & dead-mirror lastErr immutability,
\* dynamic-probe cancellation fencing, pure runCtx cancel suppression & anti-starvation.
StoppingHasOutcome == (phase = "stopping") => (sess.outcome /= "none")
ErrLinkExpiredPreservesFlushed ==
    (phase = "stopping" /\ sess.outcome = "error" /\ sess.termErr = "linkExpired" /\ sess.runCtx = "live") =>
        (prog.flushed \subseteq prog.durable)
DeadExpiredPreservesFlushed ==
    /\ \A m \in Mirrors : (mirrors[m].st = "expired" => mirrors[m].lastErr = "expired") /\ (mirrors[m].st = "fatal" => mirrors[m].lastErr = "fatal")
    /\ (phase = "stopping" /\ ~sess.cleaned /\ sess.outcome = "error" /\ sess.runCtx = "live" /\
        (\E m \in Mirrors : mirrors[m].st = "expired") /\ Viable(mirrors) = {}) => (prog.flushed \subseteq prog.durable)
NoSelfCanceledProbePoison == \A m \in Mirrors : mirrors[m].lastErr /= "selfCanceled"
NoSpuriousErrorOnRunCtxCancel == (sess.runCtx = "canceled") => (sess.outcome /= "error")
NoThawedMirrorStarvedByProbe ==
    ~( /\ phase = "transferring" /\ ~sess.stopReq /\ sess.runCtx = "live" /\ ~sess.sched /\ ~sess.retry
       /\ ActiveWorkers = {} /\ LiveWorkers = {} /\ HasRemainingWork /\ EligibleHealthy(mirrors) /= {} /\ MirrorProbesInFlight > 0 )

\* L1-L2: Eventual quiesced termination & fault-free strict completion.
EventuallyTerminates         == <>(AllQuiesced)
FaultFreeEventuallyCompletes == ([](~sess.stopReq /\ ~fault.seen)) => <>(AllQuiesced /\ sess.outcome = "completed")
=============================================================================
