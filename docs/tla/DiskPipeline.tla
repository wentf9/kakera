---------------------------- MODULE DiskPipeline ----------------------------
(***************************************************************************
 * Protocol-Level TLA+ Specification of Kakera's Multi-Sink Disk Pipeline
 * and Shared FIFO Global Memory Budget (Clock == nil regime).
 *
 * Refinement Mapping (symbol-level only; see internal/host/disk):
 *   bCur / BudgetLimit    <-> GlobalBufferBudget.cur / limit (1-block units)
 *   bWaitQ                <-> GlobalBufferBudget FIFO waitHead..waitTail
 *   bGranted              <-> budgetWaiter.granted awaiting awaitWaiter
 *   bFlushers             <-> GlobalBufferBudget.flushers (pressure callbacks)
 *   sLife                 <-> monotone Close lifecycle on BufferedFileSink:
 *                             open -> closing (closed/abortCh) -> draining
 *                             (opMu.Lock, unregisterFlusher, nursery.Close)
 *                             -> closed (file.Close, closeFinishedCh)
 *   sErr                  <-> sticky writeErr & recordWriteError lock split:
 *                             ok -> draining (writeErr under mu) -> aborted
 *                             (signalAbort after mu.Unlock)
 *   sPending              <-> BufferedFileSink.pending coalescing entries
 *   sReady                <-> BufferedFileSink.ready FIFO readyRing (chunks
 *                             and barriers); ChunkCount derives readyChunks
 *   sSig (wake, flush)    <-> 1-slot writerWakeCh and flushNowCh channels
 *   sWriter               <-> writerLoop phase (sleeping/idle/writing/
 *                             releasing/ack_pending/write_err/write_err_rel/
 *                             exited), activeWrite, blockHeld, and drained
 *                             blocks/barriers across recordWriteError unlock
 *   sDisk / sSynced       <-> volatile RandomAccessFile (WriteAt) vs durable
 *                             fsynced state (file.Sync) per logical block
 *   caller                <-> concurrent Submit, ReadAt, FlushAndSync, Close
 *                             goroutines; OpReaders derives opMu.RLock set
 *   SubmitPrepare/Commit  <-> waitQueueRoom, tryCoalesceOrPrepare,
 *                             submitFreshBlock, commitPartialLocked
 *   SubmitPostPark        <-> unlocked HasWaiters() -> triggerFlush() check
 *                             after parking a fresh or coalesced partial block
 *   SubmitAcquire/Trigger <-> GlobalBufferBudget.acquireUntil snapshot under
 *                             b.mu and unlocked triggerPressureFlushers
 *   CallerSignalWriter    <-> unlocked non-blocking signalWriter() send
 *   ReadPushBarrier       <-> flushOverlappingForRead selective skip/barrier
 *   FlushPushBarrier/Sync <-> flushAndAwaitBarrier and syncFile (non-syncing
 *                             Flush is subsumed minus syncFile; Sync is
 *                             subsumed minus flushAndAwaitBarrier)
 *   WriterExec/Release/Ack<-> executeWriteChunk split: WriteAt -> releaseBlock
 *                             -> onAckFlushed (reclaim strictly before ack)
 *   WriterRecordError*    <-> recordWriteError split under/outside s.mu
 *
 * Abstracted out (verified in Layer-2/3 Go tests & state_contracts.json):
 *   - Clock != nil FlushTimeout timers & reconcileFlushTimer re-arming
 *     (omitted so TLC proves deadlock freedom without timer rescue; see
 *     covered boundary gap BG-DISK-01 in manifest.json);
 *   - Uniform 1-block budget weights (heterogeneous cancelWaiter notify is
 *     covered by TestGlobalBufferBudget_FailClosedAndFIFO);
 *   - Byte-level offset arrays, multi-iteration submitLoop, coalesceAtLocked
 *     hitIdx re-lookup after neighbor overlap, MaxPending oldest-entry
 *     eviction, readyRing growth, and BlockPool / SinkFactory / metrics;
 *   - Redundant readyChunks mirror counter (derived via ChunkCount(sReady));
 *   - Unlocked waitQueueRoom re-check interval and zero-value validation;
 *   - Symmetric WLOG pruning: first op targets FirstSink; each untouched
 *     sink's first op targets FirstBlock; only the canonical idle caller
 *     starts each new operation. SpecPartial limits Submit entry to "partial"
 *     (still exercising coalesce-partial, coalesce-full, and overwrite) for
 *     tractable 4-op close-drain liveness checking.
 *
 * Status, boundary gaps, and invariant-to-test links live in manifest.json.
 ***************************************************************************)

EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Sinks, Callers, Blocks,       \* Finite sets of sinks, callers, logical blocks
    BudgetLimit, QueueDepth,      \* Global 1-block budget & per-sink queue threshold
    MaxOps, MaxFaults,            \* Finite bounds on started ops & injected faults
    AllowWriteError, AllowCancel, \* Allow WriteAt/Sync faults; allow ctx cancel (escape)
    AllowClose                    \* Allow Close() calls on sinks

None == "NONE"

ASSUME /\ IsFiniteSet(Sinks) /\ Sinks # {} /\ IsFiniteSet(Callers) /\ Callers # {}
       /\ IsFiniteSet(Blocks) /\ Blocks # {} /\ None \notin (Sinks \cup Callers \cup Blocks)
       /\ BudgetLimit \in Nat /\ BudgetLimit >= 1 /\ QueueDepth \in Nat /\ QueueDepth >= 1
       /\ MaxOps \in Nat /\ MaxOps >= 1 /\ MaxFaults \in Nat
       /\ AllowWriteError \in BOOLEAN /\ AllowCancel \in BOOLEAN /\ AllowClose \in BOOLEAN

FirstSink  == CHOOSE s \in Sinks : TRUE
FirstBlock == CHOOSE b \in Blocks : TRUE
ZeroDisk   == [b \in Blocks |-> 0]
NoChunk    == [kind |-> "chunk", blk |-> None, last |-> 0, vers |-> {}]
InitWriter == [pc |-> "sleeping", active |-> NoChunk, blockHeld |-> FALSE, drainedBlocks |-> 0, drainedBarriers |-> {}]
IdleCaller == [pc |-> "idle", sink |-> None, blk |-> None, mode |-> "partial", ver |-> 0, snap |-> {}, qWoken |-> FALSE, wakePend |-> FALSE, barRes |-> "none"]

ClosePCs   == {"cl_wait_opmu", "cl_wait_nursery", "cl_wait_other"}
ActiveWPCs == {"writing", "releasing", "ack_pending", "write_err", "write_err_rel"}
WriterPCs  == {"idle", "sleeping", "exited"} \cup ActiveWPCs
CallerPCs  == {"idle", "sub_wait_q", "sub_prep", "sub_post_park", "sub_sig_done",
               "sub_acq", "sub_trigger_flush", "sub_await_budget", "sub_commit",
               "fs_push", "fs_await", "fs_sync", "fs_check",
               "rd_push", "rd_await", "rd_exec"} \cup ClosePCs

VARIABLES
    \* Shared FIFO GlobalBufferBudget
    bCur, bWaitQ, bGranted, bFlushers,
    \* Per-sink lifecycle, queues, signals, writer & volatile/durable disk
    sLife, sErr, sPending, sReady, sSig, sWriter, sDisk, sSynced,
    \* Concurrent caller state, finite trace bounds & ghost observation state
    caller, nextOp, faults, obs

budgetVars == <<bCur, bWaitQ, bGranted, bFlushers>>
sinkVars   == <<sLife, sErr, sPending, sReady, sSig, sWriter, sDisk, sSynced>>
boundVars  == <<nextOp, faults>>
vars       == <<budgetVars, sinkVars, caller, boundVars, obs>>

-----------------------------------------------------------------------------
(* Helpers, Derived Predicates & Initial State *)

NewChunk(b, v)     == [kind |-> "chunk", blk |-> b, last |-> v, vers |-> {v}]
BarrierMsg(c, op)  == [kind |-> "barrier", caller |-> c, op |-> op]
ChunkPairs(e)      == {<<e.blk, v>> : v \in e.vers}
RemoveAt(seq, i)   == SubSeq(seq, 1, i - 1) \o SubSeq(seq, i + 1, Len(seq))
SelectBlk(pend, b) == SelectSeq(pend, LAMBDA e : e.blk = b)
DropBlk(pend, b)   == SelectSeq(pend, LAMBDA e : e.blk # b)
RemoveWaiter(q, t) == SelectSeq(q, LAMBDA x : x # t)
HasReadyBlk(rq, b) == \E i \in 1..Len(rq) : rq[i].kind = "chunk" /\ rq[i].blk = b
ChunkCount(rq)     == Cardinality({i \in 1..Len(rq) : rq[i].kind = "chunk"})
BarrierPairsIn(rq) == {<<rq[i].caller, rq[i].op>> : i \in {j \in 1..Len(rq) : rq[j].kind = "barrier"}}
FindBlk(pend, b)   == IF \E i \in 1..Len(pend) : pend[i].blk = b THEN CHOOSE i \in 1..Len(pend) : pend[i].blk = b ELSE 0

IsClosed(s)        == sLife[s] # "open"
IsCloseDone(s)     == sLife[s] = "closed"
NurseryCanceled(s) == sLife[s] \in {"draining", "closed"}
OpWriterHeld(s)    == sLife[s] = "draining"
HasWriteErr(s)     == sErr[s] # "ok"
IsAborted(s)       == IsClosed(s) \/ sErr[s] = "aborted"
OpReaders(s)       == {c \in Callers : caller[c].sink = s /\ caller[c].pc \notin ({"idle"} \cup ClosePCs)}
CanStartCaller(c)  == c = CHOOSE x \in Callers : caller[x].pc = "idle"
CanStartOp(c, s)   == caller[c].pc = "idle" /\ CanStartCaller(c) /\ nextOp < MaxOps /\ ~OpWriterHeld(s) /\ ~IsClosed(s) /\ ~HasWriteErr(s)
SinkHasActivity(s) == sPending[s] # <<>> \/ sReady[s] # <<>> \/ sWriter[s].pc \notin {"idle", "sleeping"}
                      \/ (\E b \in Blocks : sDisk[s][b] # 0) \/ (\E c \in Callers : caller[c].sink = s)

RECURSIVE NotifyWaiters(_, _, _)
NotifyWaiters(cur, wq, gr) ==
    IF wq = <<>> \/ cur >= BudgetLimit THEN [cur |-> cur, wq |-> wq, gr |-> gr]
    ELSE NotifyWaiters(cur + 1, Tail(wq), gr \cup {Head(wq)})

ApplyRelease(k, baseGr) ==
    LET res == NotifyWaiters(IF bCur >= k THEN bCur - k ELSE 0, bWaitQ, baseGr)
    IN bCur' = res.cur /\ bWaitQ' = res.wq /\ bGranted' = res.gr

RECURSIVE SumOver(_, _)
SumOver(S, f) ==
    IF S = {} THEN 0 ELSE LET x == CHOOSE y \in S : TRUE IN f[x] + SumOver(S \ {x}, f)

TotalHeldBlocks ==
    Cardinality(bGranted) + Cardinality({c \in Callers : caller[c].pc = "sub_commit"})
    + SumOver(Sinks, [s \in Sinks |-> Len(sPending[s]) + ChunkCount(sReady[s])
                                      + (IF sWriter[s].blockHeld THEN 1 ELSE 0) + sWriter[s].drainedBlocks])

WakeQueueWaiters(s) ==
    [c \in Callers |-> IF caller[c].pc = "sub_wait_q" /\ caller[c].sink = s
                       THEN [caller[c] EXCEPT !.qWoken = TRUE] ELSE caller[c]]

WithViol(o, flag, tag) == IF flag THEN [o EXCEPT !.violations = @ \cup {tag}] ELSE o
PruneDoneObs(o, opId)  == IF opId = MaxOps THEN [o EXCEPT !.completed = [s \in Sinks |-> {}]] ELSE o
RecordCompleted(o, s, b, v) ==
    IF nextOp < MaxOps /\ ~IsClosed(s) /\ ~HasWriteErr(s)
    THEN [o EXCEPT !.completed[s] = @ \cup {[blk |-> b, ver |-> v]}] ELSE o
ClearCaller(c) == caller' = [caller EXCEPT ![c] = IdleCaller] /\ obs' = [obs EXCEPT !.preds[c] = {}]
PruneSinkObs(o, s, cond) == IF cond THEN [o EXCEPT !.mustPrecede[s] = {}, !.written[s] = {}, !.acked[s] = {}] ELSE o
PruneSinkDisk(s, noR)    == sDisk' = (IF noR THEN [sDisk EXCEPT ![s] = ZeroDisk] ELSE sDisk)
                            /\ sSynced' = (IF noR THEN [sSynced EXCEPT ![s] = ZeroDisk] ELSE sSynced)
BlocksRespectPreds(s, mem, blks, preds) ==
    \A p \in preds : p.blk \in blks => <<p.blk, p.ver>> \in obs.written[s] /\ mem[p.blk] # 0 /\ <<p.blk, mem[p.blk], p.ver>> \notin obs.mustPrecede[s]

Init ==
    /\ bCur = 0 /\ bWaitQ = <<>> /\ bGranted = {} /\ bFlushers = Sinks
    /\ sLife = [s \in Sinks |-> "open"] /\ sErr = [s \in Sinks |-> "ok"]
    /\ sPending = [s \in Sinks |-> <<>>] /\ sReady = [s \in Sinks |-> <<>>]
    /\ sSig = [s \in Sinks |-> [wake |-> FALSE, flush |-> FALSE]] /\ sWriter = [s \in Sinks |-> InitWriter]
    /\ sDisk = [s \in Sinks |-> ZeroDisk] /\ sSynced = [s \in Sinks |-> ZeroDisk]
    /\ caller = [c \in Callers |-> IdleCaller] /\ nextOp = 0 /\ faults = 0
    /\ obs = [completed |-> [s \in Sinks |-> {}], mustPrecede |-> [s \in Sinks |-> {}],
              written |-> [s \in Sinks |-> {}], acked |-> [s \in Sinks |-> {}],
              preds |-> [c \in Callers |-> {}], violations |-> {}]

-----------------------------------------------------------------------------
(* Caller Entry, Submit Pipeline & Shared Budget Actions *)

StartSubmit(c, s, b, mode) ==
    /\ CanStartOp(c, s) /\ (nextOp = 0 => s = FirstSink) /\ (~SinkHasActivity(s) => b = FirstBlock)
    /\ LET v == nextOp + 1  edges == {<<b, p.ver, v>> : p \in {q \in obs.completed[s] : q.blk = b}}
       IN nextOp' = v /\ obs' = PruneDoneObs([obs EXCEPT !.mustPrecede[s] = @ \cup edges], v)
          /\ caller' = [caller EXCEPT ![c] = [IdleCaller EXCEPT !.pc = "sub_prep", !.sink = s, !.blk = b, !.mode = mode, !.ver = v]]
    /\ UNCHANGED <<budgetVars, sinkVars, faults>>

StartReadAt(c, s, b) ==
    /\ CanStartOp(c, s) /\ SinkHasActivity(s)
    /\ nextOp' = nextOp + 1 /\ obs' = PruneDoneObs([obs EXCEPT !.preds[c] = {q \in obs.completed[s] : q.blk = b}], nextOp + 1)
    /\ caller' = [caller EXCEPT ![c] = [IdleCaller EXCEPT !.pc = "rd_push", !.sink = s, !.blk = b, !.ver = nextOp + 1]]
    /\ UNCHANGED <<budgetVars, sinkVars, faults>>

StartFlushAndSync(c, s) ==
    /\ CanStartOp(c, s) /\ SinkHasActivity(s)
    /\ nextOp' = nextOp + 1 /\ obs' = PruneDoneObs([obs EXCEPT !.preds[c] = obs.completed[s]], nextOp + 1)
    /\ caller' = [caller EXCEPT ![c] = [IdleCaller EXCEPT !.pc = "fs_push", !.sink = s, !.ver = nextOp + 1]]
    /\ UNCHANGED <<budgetVars, sinkVars, faults>>

StartClose(c, s) ==
    /\ AllowClose /\ caller[c].pc = "idle" /\ CanStartCaller(c) /\ nextOp > 0 /\ nextOp < MaxOps /\ ~IsCloseDone(s)
    /\ nextOp' = nextOp + 1 /\ obs' = PruneDoneObs(obs, nextOp + 1)
    /\ IF ~IsClosed(s) THEN sLife' = [sLife EXCEPT ![s] = "closing"] /\ caller' = [caller EXCEPT ![c] = [IdleCaller EXCEPT !.pc = "cl_wait_opmu", !.sink = s]]
       ELSE UNCHANGED sLife /\ caller' = [caller EXCEPT ![c] = [IdleCaller EXCEPT !.pc = "cl_wait_other", !.sink = s]]
    /\ UNCHANGED <<budgetVars, sErr, sPending, sReady, sSig, sWriter, sDisk, sSynced, faults>>

SubmitWaitQueueWake(c) ==
    /\ caller[c].pc = "sub_wait_q"
    /\ \/ (caller[c].qWoken /\ caller' = [caller EXCEPT ![c].pc = "sub_prep", ![c].qWoken = FALSE])
       \/ (IsAborted(caller[c].sink) /\ caller' = [caller EXCEPT ![c] = IdleCaller])
    /\ UNCHANGED <<budgetVars, sinkVars, boundVars, obs>>

SubmitPrepare(c) ==
    /\ caller[c].pc = "sub_prep"
    /\ LET st == caller[c]  s == st.sink  b == st.blk
       IN IF IsClosed(s) \/ HasWriteErr(s) THEN caller' = [caller EXCEPT ![c] = IdleCaller] /\ UNCHANGED <<sPending, sReady>>
          ELSE IF ChunkCount(sReady[s]) >= QueueDepth THEN
              caller' = [caller EXCEPT ![c].pc = "sub_wait_q", ![c].qWoken = FALSE] /\ UNCHANGED <<sPending, sReady>>
          ELSE LET hit == FindBlk(sPending[s], b)  ov == SelectBlk(sPending[s], b)  rem == DropBlk(sPending[s], b)
               IN \/ (hit > 0 /\ st.mode = "partial"
                      /\ LET upd == [sPending[s][hit] EXCEPT !.last = st.ver, !.vers = @ \cup {st.ver}]
                         IN \/ (sPending' = [sPending EXCEPT ![s][hit] = upd] /\ caller' = [caller EXCEPT ![c].pc = "sub_post_park"] /\ UNCHANGED sReady)
                            \/ (sPending' = [sPending EXCEPT ![s] = RemoveAt(@, hit)] /\ sReady' = [sReady EXCEPT ![s] = @ \o <<upd>>]
                                /\ caller' = [caller EXCEPT ![c].pc = "sub_sig_done", ![c].wakePend = TRUE]))
                  \/ (sPending' = [sPending EXCEPT ![s] = rem] /\ sReady' = [sReady EXCEPT ![s] = @ \o ov]
                      /\ caller' = [caller EXCEPT ![c].pc = "sub_acq", ![c].wakePend = (ov # <<>>)])
    /\ UNCHANGED <<budgetVars, sLife, sErr, sSig, sWriter, sDisk, sSynced, boundVars, obs>>

SubmitAcquireBudget(c) ==
    /\ caller[c].pc = "sub_acq"
    /\ IF IsAborted(caller[c].sink) THEN caller' = [caller EXCEPT ![c] = IdleCaller] /\ UNCHANGED budgetVars
       ELSE IF bWaitQ = <<>> /\ bCur < BudgetLimit
            THEN bCur' = bCur + 1 /\ caller' = [caller EXCEPT ![c].pc = "sub_commit"]
                 /\ UNCHANGED <<bWaitQ, bGranted, bFlushers>>
            ELSE bWaitQ' = Append(bWaitQ, c) /\ bGranted' = bGranted \ {c}
                 /\ caller' = [caller EXCEPT ![c].pc = "sub_trigger_flush", ![c].snap = bFlushers]
                 /\ UNCHANGED <<bCur, bFlushers>>
    /\ UNCHANGED <<sinkVars, boundVars, obs>>

SubmitTriggerPressureFlush(c) ==
    /\ caller[c].pc = "sub_trigger_flush"
    /\ sSig' = [s \in Sinks |-> [sSig[s] EXCEPT !.flush = @ \/ (s \in caller[c].snap)]]
    /\ caller' = [caller EXCEPT ![c].pc = "sub_await_budget", ![c].snap = {}]
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sWriter, sDisk, sSynced, boundVars, obs>>

CancelBudgetWaiter(c) ==
    /\ IF c \in bGranted THEN ApplyRelease(1, bGranted \ {c}) /\ obs' = WithViol(obs, bCur < 1, "underflow")
       ELSE bWaitQ' = RemoveWaiter(bWaitQ, c) /\ UNCHANGED <<bCur, bGranted, obs>>
    /\ caller' = [caller EXCEPT ![c] = IdleCaller] /\ UNCHANGED <<bFlushers, sinkVars>>

SubmitAwaitBudget(c) ==
    /\ caller[c].pc = "sub_await_budget" /\ UNCHANGED boundVars
    /\ \/ (c \in bGranted /\ IF IsAborted(caller[c].sink) THEN CancelBudgetWaiter(c)
                             ELSE bGranted' = bGranted \ {c} /\ caller' = [caller EXCEPT ![c].pc = "sub_commit"]
                                  /\ UNCHANGED <<bCur, bWaitQ, bFlushers, sinkVars, obs>>)
       \/ (IsAborted(caller[c].sink) /\ CancelBudgetWaiter(c))

SubmitCommit(c) ==
    /\ caller[c].pc = "sub_commit"
    /\ LET st == caller[c]  s == st.sink  b == st.blk  entry == NewChunk(b, st.ver)
       IN IF IsClosed(s) \/ HasWriteErr(s)
          THEN ApplyRelease(1, bGranted) /\ caller' = [caller EXCEPT ![c] = IdleCaller]
               /\ obs' = WithViol(obs, bCur < 1, "underflow") /\ UNCHANGED <<bFlushers, sPending, sReady>>
          ELSE LET ov == SelectBlk(sPending[s], b)  rem == DropBlk(sPending[s], b)
                   pushNow == st.mode = "full" \/ bWaitQ # <<>>
                   addMsgs == IF pushNow THEN ov \o <<entry>> ELSE ov
               IN sPending' = [sPending EXCEPT ![s] = IF pushNow THEN rem ELSE Append(rem, entry)]
                  /\ sReady' = [sReady EXCEPT ![s] = @ \o addMsgs]
                  /\ caller' = [caller EXCEPT ![c].pc = IF pushNow THEN "sub_sig_done" ELSE "sub_post_park",
                                              ![c].wakePend = (addMsgs # <<>>)]
                  /\ UNCHANGED <<budgetVars, obs>>
    /\ UNCHANGED <<sLife, sErr, sSig, sWriter, sDisk, sSynced, boundVars>>

SubmitPostPark(c) ==
    /\ caller[c].pc = "sub_post_park"
    /\ LET st == caller[c]  s == st.sink  hasWait == bWaitQ # <<>>
       IN sSig' = [sSig EXCEPT ![s].flush = @ \/ hasWait]
          /\ caller' = [caller EXCEPT ![c] = IdleCaller]
          /\ obs' = RecordCompleted(obs, s, st.blk, st.ver)
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sWriter, sDisk, sSynced, boundVars>>

-----------------------------------------------------------------------------
(* FlushAndSync, ReadAt, Unlocked Signal, Close & Fault Actions *)

FlushPushBarrier(c) ==
    /\ caller[c].pc = "fs_push"
    /\ LET s == caller[c].sink
       IN IF IsClosed(s) \/ HasWriteErr(s) THEN ClearCaller(c) /\ UNCHANGED <<sPending, sReady>>
          ELSE sPending' = [sPending EXCEPT ![s] = <<>>]
               /\ sReady' = [sReady EXCEPT ![s] = @ \o sPending[s] \o <<BarrierMsg(c, caller[c].ver)>>]
               /\ caller' = [caller EXCEPT ![c].pc = "fs_await", ![c].wakePend = TRUE, ![c].barRes = "none"]
               /\ UNCHANGED obs
    /\ UNCHANGED <<budgetVars, sLife, sErr, sSig, sWriter, sDisk, sSynced, boundVars>>

ReadPushBarrier(c) ==
    /\ caller[c].pc = "rd_push"
    /\ LET st == caller[c]  s == st.sink  b == st.blk  ov == SelectBlk(sPending[s], b)
       IN IF IsClosed(s) \/ HasWriteErr(s) THEN ClearCaller(c) /\ UNCHANGED <<sPending, sReady>>
          ELSE IF ~(ov # <<>> \/ sWriter[s].active.blk = b \/ HasReadyBlk(sReady[s], b))
               THEN caller' = [caller EXCEPT ![c].pc = "rd_exec"] /\ UNCHANGED <<sPending, sReady, obs>>
               ELSE sPending' = [sPending EXCEPT ![s] = DropBlk(@, b)]
                    /\ sReady' = [sReady EXCEPT ![s] = @ \o ov \o <<BarrierMsg(c, st.ver)>>]
                    /\ caller' = [caller EXCEPT ![c].pc = "rd_await", ![c].wakePend = TRUE, ![c].barRes = "none"]
                    /\ UNCHANGED obs
    /\ UNCHANGED <<budgetVars, sLife, sErr, sSig, sWriter, sDisk, sSynced, boundVars>>

AwaitBarrier(c, pc, nextPc) ==
    /\ caller[c].pc = pc
    /\ LET s == caller[c].sink
           syncPreFail == nextPc = "fs_sync" /\ (IsClosed(s) \/ HasWriteErr(s))
       IN \/ (caller[c].barRes = "ok" /\ ~syncPreFail /\ caller' = [caller EXCEPT ![c].pc = nextPc] /\ UNCHANGED obs)
          \/ ((caller[c].barRes \in {"closed", "write_err"} \/ IsAborted(s) \/ (caller[c].barRes = "ok" /\ syncPreFail)) /\ ClearCaller(c))
    /\ UNCHANGED <<budgetVars, sinkVars, boundVars>>

\* Runs file.Sync() after the closed/stickyWriteErr pre-check in AwaitBarrier so
\* "closing" interleavings and opMu-guarded "io_after_close" are genuinely exercised.
FlushExecSync(c) ==
    /\ caller[c].pc = "fs_sync"
    /\ LET s == caller[c].sink
       IN sSynced' = [sSynced EXCEPT ![s] = sDisk[s]]
          /\ obs' = WithViol(obs, IsCloseDone(s), "io_after_close")
          /\ caller' = [caller EXCEPT ![c].pc = "fs_check"]
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sSig, sWriter, sDisk, boundVars>>

FinishCheckedIO(c) ==
    /\ caller[c].pc \in {"fs_check", "rd_exec"}
    /\ caller' = [caller EXCEPT ![c] = IdleCaller]
    /\ obs' = WithViol([obs EXCEPT !.preds[c] = {}],
                       caller[c].pc = "rd_exec" /\ IsCloseDone(caller[c].sink), "io_after_close")
    /\ UNCHANGED <<budgetVars, sinkVars, boundVars>>

CallerSignalWriter(c) ==
    /\ caller[c].wakePend
    /\ LET st == caller[c]  s == st.sink
       IN /\ sSig' = [sSig EXCEPT ![s].wake = TRUE]
          /\ IF st.pc = "sub_sig_done"
             THEN caller' = [caller EXCEPT ![c] = IdleCaller] /\ obs' = RecordCompleted(obs, s, st.blk, st.ver)
             ELSE caller' = [caller EXCEPT ![c].wakePend = FALSE] /\ UNCHANGED obs
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sWriter, sDisk, sSynced, boundVars>>

CloseAcquireOpMu(c) ==
    /\ caller[c].pc = "cl_wait_opmu" /\ OpReaders(caller[c].sink) = {} /\ ~OpWriterHeld(caller[c].sink)
    /\ LET s == caller[c].sink
       IN sLife' = [sLife EXCEPT ![s] = "draining"] /\ bFlushers' = bFlushers \ {s}
          /\ caller' = [caller EXCEPT ![c].pc = "cl_wait_nursery"]
    /\ UNCHANGED <<bCur, bWaitQ, bGranted, sErr, sPending, sReady, sSig, sWriter, sDisk, sSynced, boundVars, obs>>

CloseFinish(c) ==
    /\ caller[c].pc = "cl_wait_nursery"
    /\ LET s == caller[c].sink  rel == Len(sPending[s]) + ChunkCount(sReady[s])
           o1 == PruneSinkObs([obs EXCEPT !.completed[s] = {}], s, TRUE)
       IN sWriter[s].pc = "exited" /\ ApplyRelease(rel, bGranted) /\ PruneSinkDisk(s, TRUE)
          /\ sLife' = [sLife EXCEPT ![s] = "closed"] /\ sPending' = [sPending EXCEPT ![s] = <<>>] /\ sReady' = [sReady EXCEPT ![s] = <<>>]
          /\ sSig' = [sSig EXCEPT ![s] = [wake |-> FALSE, flush |-> FALSE]] /\ caller' = [caller EXCEPT ![c] = IdleCaller]
          /\ obs' = WithViol(o1, bCur < rel, "underflow")
    /\ UNCHANGED <<bFlushers, sErr, sWriter, boundVars>>

CloseWaitOther(c) ==
    /\ caller[c].pc = "cl_wait_other" /\ IsCloseDone(caller[c].sink)
    /\ caller' = [caller EXCEPT ![c] = IdleCaller] /\ UNCHANGED <<budgetVars, sinkVars, boundVars, obs>>

CallerFaultStep(c) ==
    /\ ~caller[c].wakePend /\ faults < MaxFaults /\ faults' = faults + 1 /\ UNCHANGED nextOp
    /\ \/ (AllowCancel /\ caller[c].pc \in {"sub_wait_q", "fs_await", "rd_await"}
           /\ ClearCaller(c) /\ UNCHANGED <<budgetVars, sinkVars>>)
       \/ (AllowCancel /\ caller[c].pc = "sub_await_budget" /\ CancelBudgetWaiter(c))
       \/ (AllowWriteError /\ caller[c].pc = "fs_sync"
           /\ caller' = [caller EXCEPT ![c] = IdleCaller]
           /\ obs' = WithViol([obs EXCEPT !.preds[c] = {}], IsCloseDone(caller[c].sink), "io_after_close")
           /\ UNCHANGED <<budgetVars, sinkVars>>)

-----------------------------------------------------------------------------
(* Asynchronous Writer Goroutine Actions *)

\* cov:allow-AllowClose-only
WriterExitOnCancel(s) ==
    /\ sWriter[s].pc \in {"idle", "sleeping"} /\ NurseryCanceled(s)
    /\ sSig' = [sSig EXCEPT ![s].wake = FALSE] /\ sWriter' = [sWriter EXCEPT ![s].pc = "exited"]
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sDisk, sSynced, caller, boundVars, obs>>

WriterSleep(s) ==
    /\ sWriter[s].pc = "idle" /\ ~NurseryCanceled(s) /\ ~sSig[s].flush /\ sReady[s] = <<>>
    /\ sWriter' = [sWriter EXCEPT ![s].pc = "sleeping"]
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sSig, sDisk, sSynced, caller, boundVars, obs>>

WriterWakeSignal(s) ==
    /\ sWriter[s].pc = "sleeping" /\ ~NurseryCanceled(s) /\ sSig[s].wake
    /\ sSig' = [sSig EXCEPT ![s].wake = FALSE] /\ sWriter' = [sWriter EXCEPT ![s].pc = "idle"]
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sDisk, sSynced, caller, boundVars, obs>>

WriterHandleFlushNow(s) ==
    /\ sWriter[s].pc \in {"idle", "sleeping"} /\ ~NurseryCanceled(s) /\ sSig[s].flush
    /\ sSig' = [sSig EXCEPT ![s].flush = FALSE]
    /\ IF IsClosed(s) \/ HasWriteErr(s) \/ sPending[s] = <<>>
       THEN sWriter' = [sWriter EXCEPT ![s].pc = IF @ = "sleeping" /\ sReady[s] = <<>> THEN "sleeping" ELSE "idle"]
            /\ UNCHANGED <<sPending, sReady>>
       ELSE sWriter' = [sWriter EXCEPT ![s].pc = "idle"]
            /\ sPending' = [sPending EXCEPT ![s] = <<>>] /\ sReady' = [sReady EXCEPT ![s] = @ \o sPending[s]]
    /\ UNCHANGED <<budgetVars, sLife, sErr, sDisk, sSynced, caller, boundVars, obs>>

WriterPopNext(s) ==
    /\ sWriter[s].pc = "idle" /\ ~NurseryCanceled(s) /\ ~sSig[s].flush /\ sReady[s] # <<>>
    /\ LET msg == Head(sReady[s])  rest == Tail(sReady[s])
       IN /\ sReady' = [sReady EXCEPT ![s] = rest]
          /\ IF msg.kind = "barrier" THEN
                 LET mc == msg.caller  act == caller[mc].pc \in {"fs_await", "rd_await"} /\ caller[mc].ver = msg.op
                 IN caller' = (IF act THEN [caller EXCEPT ![mc].barRes = IF IsClosed(s) THEN "closed" ELSE "ok"] ELSE caller)
                    /\ UNCHANGED <<budgetVars, sWriter, obs>>
             ELSE
                 LET doWake == ChunkCount(sReady[s]) >= QueueDepth /\ ChunkCount(rest) < QueueDepth
                 IN /\ caller' = IF doWake THEN WakeQueueWaiters(s) ELSE caller
                    /\ IF IsClosed(s)
                       THEN ApplyRelease(1, bGranted) /\ obs' = WithViol(obs, bCur < 1, "underflow")
                            /\ UNCHANGED <<bFlushers, sWriter>>
                       ELSE sWriter' = [sWriter EXCEPT ![s].pc = "writing", ![s].active = msg, ![s].blockHeld = TRUE]
                            /\ UNCHANGED <<budgetVars, obs>>
    /\ UNCHANGED <<sLife, sErr, sPending, sSig, sDisk, sSynced, boundVars>>

WriterExecWriteOK(s) ==
    /\ sWriter[s].pc = "writing"
    /\ LET aw == sWriter[s].active
       IN sDisk' = [sDisk EXCEPT ![s][aw.blk] = aw.last] /\ sWriter' = [sWriter EXCEPT ![s].pc = "releasing"]
          /\ obs' = WithViol([obs EXCEPT !.written[s] = @ \cup ChunkPairs(aw)], IsCloseDone(s), "io_after_close")
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sSig, sSynced, caller, boundVars>>

WriterReleaseAfterWriteOK(s) ==
    /\ sWriter[s].pc = "releasing" /\ ApplyRelease(1, bGranted)
    /\ obs' = WithViol(obs, bCur < 1, "underflow")
    /\ sWriter' = IF ~IsClosed(s)
                  THEN [sWriter EXCEPT ![s].pc = "ack_pending", ![s].blockHeld = FALSE]
                  ELSE [sWriter EXCEPT ![s].pc = "idle", ![s].active = NoChunk, ![s].blockHeld = FALSE]
    /\ UNCHANGED <<bFlushers, sLife, sErr, sPending, sReady, sSig, sDisk, sSynced, caller, boundVars>>

WriterInvokeAck(s) ==
    /\ sWriter[s].pc = "ack_pending"
    /\ obs' = WithViol([obs EXCEPT !.acked[s] = @ \cup ChunkPairs(sWriter[s].active)], IsCloseDone(s), "ack_after_close")
    /\ sWriter' = [sWriter EXCEPT ![s].pc = "idle", ![s].active = NoChunk]
    /\ UNCHANGED <<budgetVars, sLife, sErr, sPending, sReady, sSig, sDisk, sSynced, caller, boundVars>>

WriterExecWriteErr(s) ==
    /\ AllowWriteError /\ faults < MaxFaults /\ sWriter[s].pc = "writing"
    /\ faults' = faults + 1 /\ UNCHANGED nextOp /\ ApplyRelease(1, bGranted)
    /\ obs' = WithViol(WithViol(obs, bCur < 1, "underflow"), IsCloseDone(s), "io_after_close")
    /\ sWriter' = [sWriter EXCEPT ![s].pc = "write_err", ![s].blockHeld = FALSE]
    /\ UNCHANGED <<bFlushers, sLife, sErr, sPending, sReady, sSig, sDisk, sSynced, caller>>

\* cov:allow-AllowWriteError-only
WriterRecordErrorDrain(s) ==
    /\ sWriter[s].pc = "write_err"
    /\ LET noR == OpReaders(s) = {}
       IN sErr' = [sErr EXCEPT ![s] = "draining"] /\ sPending' = [sPending EXCEPT ![s] = <<>>] /\ sReady' = [sReady EXCEPT ![s] = <<>>]
          /\ caller' = WakeQueueWaiters(s) /\ PruneSinkDisk(s, noR) /\ obs' = PruneSinkObs([obs EXCEPT !.completed[s] = {}], s, noR)
          /\ sWriter' = [sWriter EXCEPT ![s].pc = "write_err_rel", ![s].drainedBlocks = Len(sPending[s]) + ChunkCount(sReady[s]),
                                        ![s].drainedBarriers = BarrierPairsIn(sReady[s])]
    /\ UNCHANGED <<budgetVars, sLife, sSig, boundVars>>

\* cov:allow-AllowWriteError-only
WriterRecordErrorRelease(s) ==
    /\ sWriter[s].pc = "write_err_rel"
    /\ LET w == sWriter[s]  noR == OpReaders(s) = {}
       IN sErr' = [sErr EXCEPT ![s] = "aborted"] /\ ApplyRelease(w.drainedBlocks, bGranted) /\ PruneSinkDisk(s, noR)
          /\ sWriter' = [sWriter EXCEPT ![s].pc = "idle", ![s].active = NoChunk, ![s].drainedBlocks = 0, ![s].drainedBarriers = {}]
          /\ caller' = [c \in Callers |-> IF <<c, caller[c].ver>> \in w.drainedBarriers /\ caller[c].pc \in {"fs_await", "rd_await"}
                                          THEN [caller[c] EXCEPT !.barRes = "write_err"] ELSE caller[c]]
          /\ obs' = WithViol(PruneSinkObs(obs, s, noR), bCur < w.drainedBlocks, "underflow")
    /\ UNCHANGED <<bFlushers, sLife, sPending, sReady, sSig, boundVars>>

QuiescentStutter ==
    /\ (nextOp = MaxOps \/ \A s \in Sinks : IsCloseDone(s)) /\ (\A c \in Callers : caller[c].pc = "idle") /\ bWaitQ = <<>>
    /\ \A s \in Sinks : sWriter[s].pc = "exited" \/ (sWriter[s].pc = "sleeping" /\ ~NurseryCanceled(s) /\ ~sSig[s].flush /\ ~sSig[s].wake /\ sReady[s] = <<>>)
    /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Next-State Relation, Fairness & Specification *)

CallerStartStep(c, modes) ==
    \/ \E s \in Sinks, b \in Blocks, m \in modes : StartSubmit(c, s, b, m)
    \/ \E s \in Sinks, b \in Blocks : StartReadAt(c, s, b)
    \/ \E s \in Sinks : StartFlushAndSync(c, s) \/ StartClose(c, s)

CallerProgressStep(c) ==
    IF caller[c].wakePend THEN CallerSignalWriter(c)
    ELSE \/ SubmitWaitQueueWake(c) \/ SubmitPrepare(c) \/ SubmitAcquireBudget(c)
         \/ SubmitTriggerPressureFlush(c) \/ SubmitAwaitBudget(c) \/ SubmitCommit(c) \/ SubmitPostPark(c)
         \/ FlushPushBarrier(c) \/ AwaitBarrier(c, "fs_await", "fs_sync") \/ FlushExecSync(c)
         \/ ReadPushBarrier(c) \/ AwaitBarrier(c, "rd_await", "rd_exec") \/ FinishCheckedIO(c)
         \/ CloseAcquireOpMu(c) \/ CloseFinish(c) \/ CloseWaitOther(c)

\* Pure forward progress & post-error drain; spontaneous WriteAt failure stays unfair.
WriterProgressStep(s) ==
    \/ WriterExitOnCancel(s) \/ WriterSleep(s) \/ WriterWakeSignal(s) \/ WriterHandleFlushNow(s)
    \/ WriterPopNext(s) \/ WriterExecWriteOK(s) \/ WriterReleaseAfterWriteOK(s)
    \/ WriterInvokeAck(s) \/ WriterRecordErrorDrain(s) \/ WriterRecordErrorRelease(s)

NextWith(modes) ==
    \/ \E c \in Callers : CallerStartStep(c, modes) \/ CallerProgressStep(c) \/ CallerFaultStep(c)
    \/ \E s \in Sinks : WriterProgressStep(s) \/ WriterExecWriteErr(s)
    \/ QuiescentStutter

Fairness == (\A s \in Sinks : WF_vars(WriterProgressStep(s))) /\ (\A c \in Callers : WF_vars(CallerProgressStep(c)))

Spec        == Init /\ [][NextWith({"partial", "full"})]_vars /\ Fairness
SpecPartial == Init /\ [][NextWith({"partial"})]_vars /\ Fairness

-----------------------------------------------------------------------------
(* Type Invariant, Safety Contracts & Liveness Properties *)

IsChunk(e)    == e.kind = "chunk" /\ e.blk \in Blocks /\ e.last \in 1..MaxOps /\ e.vers \subseteq (1..MaxOps) /\ e.last \in e.vers
IsReadyMsg(m) == IsChunk(m) \/ (m.kind = "barrier" /\ m.caller \in Callers /\ m.op \in 1..MaxOps)

TypeOK ==
    /\ bCur \in 0..(BudgetLimit + 1) /\ bWaitQ \in Seq(Callers) /\ bGranted \subseteq Callers /\ bFlushers \subseteq Sinks
    /\ sLife \in [Sinks -> {"open", "closing", "draining", "closed"}] /\ sErr \in [Sinks -> {"ok", "draining", "aborted"}]
    /\ DOMAIN sPending = Sinks /\ DOMAIN sReady = Sinks /\ DOMAIN sWriter = Sinks /\ sSig \in [Sinks -> [wake : BOOLEAN, flush : BOOLEAN]]
    /\ sDisk \in [Sinks -> [Blocks -> 0..MaxOps]] /\ sSynced \in [Sinks -> [Blocks -> 0..MaxOps]]
    /\ \A s \in Sinks : (\A i \in 1..Len(sPending[s]) : IsChunk(sPending[s][i])) /\ (\A i \in 1..Len(sReady[s]) : IsReadyMsg(sReady[s][i]))
                        /\ sWriter[s].pc \in WriterPCs /\ sWriter[s].blockHeld \in BOOLEAN /\ sWriter[s].drainedBlocks \in 0..BudgetLimit
                        /\ sWriter[s].drainedBarriers \subseteq (Callers \X (1..MaxOps))
                        /\ (sWriter[s].pc \in ActiveWPCs => IsChunk(sWriter[s].active))
                        /\ (sWriter[s].pc \notin ActiveWPCs => sWriter[s].active = NoChunk /\ ~sWriter[s].blockHeld)
                        /\ (sWriter[s].pc # "write_err_rel" => sWriter[s].drainedBlocks = 0 /\ sWriter[s].drainedBarriers = {})
    /\ DOMAIN caller = Callers /\ nextOp \in 0..MaxOps /\ faults \in 0..MaxFaults
    /\ \A c \in Callers : caller[c].pc \in CallerPCs /\ caller[c].sink \in (Sinks \cup {None}) /\ caller[c].blk \in (Blocks \cup {None})
                          /\ caller[c].mode \in {"partial", "full"} /\ caller[c].ver \in 0..MaxOps /\ caller[c].snap \subseteq Sinks
                          /\ caller[c].qWoken \in BOOLEAN /\ caller[c].wakePend \in BOOLEAN /\ caller[c].barRes \in {"none", "ok", "closed", "write_err"}
                          /\ (caller[c].pc = "idle" <=> caller[c] = IdleCaller) /\ (caller[c].pc = "sub_sig_done" => caller[c].wakePend)
    /\ DOMAIN obs.completed = Sinks /\ DOMAIN obs.mustPrecede = Sinks /\ DOMAIN obs.written = Sinks /\ DOMAIN obs.acked = Sinks
    /\ \A s \in Sinks : (\A p \in obs.completed[s] : p.blk \in Blocks /\ p.ver \in 1..MaxOps)
                        /\ (\A t \in obs.mustPrecede[s] : t \in (Blocks \X (1..MaxOps) \X (1..MaxOps)) /\ t[2] < t[3])
                        /\ obs.written[s] \subseteq (Blocks \X (1..MaxOps)) /\ obs.acked[s] \subseteq (Blocks \X (1..MaxOps))
    /\ DOMAIN obs.preds = Callers /\ (\A c \in Callers : \A p \in obs.preds[c] : p.blk \in Blocks /\ p.ver \in 1..MaxOps)
    /\ obs.violations \subseteq {"underflow", "ack_after_close", "io_after_close"}

BudgetBoundsAndNoUnderflow == 0 <= bCur /\ bCur <= BudgetLimit /\ "underflow" \notin obs.violations
LinearBlockConservation    == bCur = TotalHeldBlocks
PendingDisjoint            == \A s \in Sinks : \A i, j \in 1..Len(sPending[s]) : i # j => sPending[s][i].blk # sPending[s][j].blk
WAWOrdering                == \A s \in Sinks : \A t \in obs.mustPrecede[s] :
                                  <<t[1], t[3]>> \in obs.written[s] => <<t[1], t[2]>> \in obs.written[s]

AllClosedImpliesBudgetZero ==
    /\ (\A s \in Sinks : IsCloseDone(s)) => (bCur = 0 /\ bWaitQ = <<>>)
    /\ \A s \in Sinks : IsCloseDone(s) =>
           (sPending[s] = <<>> /\ sReady[s] = <<>> /\ ~sWriter[s].blockHeld /\ sWriter[s].drainedBlocks = 0)

NoWriterLostWakeup ==
    \A s \in Sinks : (sWriter[s].pc = "sleeping" /\ ~NurseryCanceled(s) /\ sReady[s] # <<>>) =>
                         (sSig[s].wake \/ \E c \in Callers : caller[c].sink = s /\ caller[c].wakePend)

RAWAndDurability ==
    \A c \in Callers :
        /\ (caller[c].pc = "rd_exec" =>
                BlocksRespectPreds(caller[c].sink, sDisk[caller[c].sink], {caller[c].blk}, obs.preds[c]))
        /\ (caller[c].pc = "fs_check" =>
                LET s == caller[c].sink IN
                (\A p \in obs.preds[c] : <<p.blk, p.ver>> \in obs.acked[s])
                /\ BlocksRespectPreds(s, sSynced[s], Blocks, obs.preds[c]))

AckOnlyAfterWriteAndRelease ==
    \A s \in Sinks : obs.acked[s] \subseteq obs.written[s]
                     /\ (sWriter[s].pc = "ack_pending" =>
                             ChunkPairs(sWriter[s].active) \subseteq obs.written[s] /\ ~sWriter[s].blockHeld)

CloseLifecycleSafety ==
    /\ "ack_after_close" \notin obs.violations /\ "io_after_close" \notin obs.violations
    /\ \A s \in Sinks :
           /\ (OpWriterHeld(s) => OpReaders(s) = {})
           /\ Cardinality({c \in Callers : caller[c].sink = s /\ caller[c].pc \in {"cl_wait_opmu", "cl_wait_nursery"}}) <= 1
           /\ (IsCloseDone(s) => sWriter[s].pc = "exited" /\ sPending[s] = <<>> /\ sReady[s] = <<>> /\ s \notin bFlushers)

WaitQueueWellFormed ==
    (\A i, j \in 1..Len(bWaitQ) : i # j => bWaitQ[i] # bWaitQ[j])
    /\ (\A i \in 1..Len(bWaitQ) : bWaitQ[i] \notin bGranted) /\ (bWaitQ # <<>> => bCur = BudgetLimit)

AllCallersTerminate    == \A c \in Callers : (caller[c].pc # "idle") ~> (caller[c].pc = "idle")
WritersEventuallyDrain == \A s \in Sinks : (sReady[s] # <<>>) ~> (sReady[s] = <<>>)

=============================================================================
