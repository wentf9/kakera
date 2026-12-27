-------------------------- MODULE OperationStream --------------------------
(***************************************************************************
 * Protocol-Level TLA+ Specification of Kakera's OperationStream & Abstract
 * 1-Slot orderedStreamPump (dual-policy backpressure event stream).
 *
 * Refinement Mapping (symbol-level only; see core/events, core/internal/scheduler):
 *   queue                 <-> OperationStream.queue ring ([preface, ev, latchID])
 *   coalOrder/coalLatest  <-> OperationStream.coalOrder / coalLatest (FIFO evict)
 *   latches / nextLatch   <-> OperationStream.latches / nextLatch (terminal latch)
 *   HasQueuedStateFor(k)  <-> OperationStream.queuedStateCounts[k] > 0
 *   preferCoalesced       <-> OperationStream.preferCoalesced (lane alternation)
 *   streamClosed          <-> OperationStream.closed (Close)
 *   consPC (wait/woken)   <-> Next(ctx) caller & close-and-replace dataReady chan
 *   directPC (wait/woken) <-> direct Emit(ctx) caller & spaceReady chan
 *   pump                  <-> abstract 1-slot orderedStreamPump (slot, in-flight
 *                             cur, pc, mode for finishing/abort/emitCancel split,
 *                             wake for p.mu unlock vs non-blocking wakeCh split)
 *   DoEmitCoalesced       <-> OperationStream.emitCoalesced / upsertCoalescedLocked
 *   DoEnqueueState        <-> OperationStream.tryEnqueue (preface + latch update)
 *   ConsumerPop*          <-> OperationStream.popLocked / popEntryLocked /
 *                             firstEligibleCoalescedIndexLocked
 *   PumpCloseNowLock/Can  <-> orderedStreamPump.closeNow (unlock then emitCancel)
 *
 * Abstracted out (verified in Layer-2/3 Go tests & state_contracts.json):
 *   - 5 telemetry counters (published, delivered, coalesced, evicted, staleDropped)
 *     and OperationStreamStats conservation (assertCounterConservation in tests);
 *   - orderedStreamPump multi-slot ring growth, in-ring tryCoalesceLocked,
 *     sealGIDCoalesceLocked, and no-consumer drop-tail caps;
 *   - HasReader()/nextCalls tracking & 250ms stall watchdog timer duration
 *     (abstracted into SpecStalledConsumer; see BG-OS-01);
 *   - Consumer Next(ctx) cancellation & multiple producers racing on one GID.
 *
 * Status, retired defects, boundary gaps, and invariant-to-test links live
 * in docs/tla/manifest.json.
 ***************************************************************************)

EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    BufferCap,           \* Capacity of bounded state-event queue (>= 1)
    MaxCoalesceKeys,     \* Max simultaneous coalesced keys (>= 1)
    MaxPumpSeq,          \* Finite bound on non-deterministic pump emissions (>= 1)
    MaxDirectSeq,        \* Finite bound on non-deterministic direct emissions (>= 1)
    CyclicFairnessMode,  \* TRUE: unbounded cyclic producers for lane fairness
    AllowDirectCancel,   \* FALSE: disables DirectCancelBlocked (unmasks deadlock)
    AllowPumpAbort,      \* FALSE: disables PumpCloseNowLock (unmasks deadlock)
    AllowEarlyClose      \* FALSE: allows Close only after both producers finish

ASSUME /\ BufferCap \in Nat /\ BufferCap >= 1
       /\ MaxCoalesceKeys \in Nat /\ MaxCoalesceKeys >= 1
       /\ MaxPumpSeq \in Nat /\ MaxPumpSeq >= 1
       /\ MaxDirectSeq \in Nat /\ MaxDirectSeq >= 1
       /\ CyclicFairnessMode \in BOOLEAN
       /\ AllowDirectCancel \in BOOLEAN /\ AllowPumpAbort \in BOOLEAN /\ AllowEarlyClose \in BOOLEAN

TaskKeys  == {"g1", "g2"}
CoalKeys  == {"g1", "g2", "global-stat"}
Keys      == {"g1", "g2", "global", "global-stat"}
MaxSeq    == IF MaxPumpSeq >= MaxDirectSeq THEN MaxPumpSeq ELSE MaxDirectSeq
MaxLatch  == MaxPumpSeq + MaxDirectSeq
NONE      == [seq |-> 0, key |-> "none", bp |-> "none", terminal |-> FALSE]

PumpEvs(s) == {
    [seq |-> s, key |-> "g1",          bp |-> "prog",  terminal |-> FALSE],
    [seq |-> s, key |-> "g1",          bp |-> "state", terminal |-> FALSE],
    [seq |-> s, key |-> "g1",          bp |-> "state", terminal |-> TRUE],
    [seq |-> s, key |-> "global-stat", bp |-> "prog",  terminal |-> FALSE]
}

DirectEvs(s) == {
    [seq |-> s, key |-> "g2",     bp |-> "prog",  terminal |-> FALSE],
    [seq |-> s, key |-> "g2",     bp |-> "state", terminal |-> TRUE],
    [seq |-> s, key |-> "global", bp |-> "state", terminal |-> FALSE]
}

CyclicStateEv      == [seq |-> 1, key |-> "g2",          bp |-> "state", terminal |-> FALSE]
CyclicCoalEv       == [seq |-> 1, key |-> "g2",          bp |-> "prog",  terminal |-> FALSE]
CyclicG1CoalEv     == [seq |-> 1, key |-> "g1",          bp |-> "prog",  terminal |-> FALSE]
CyclicGlobalStatEv == [seq |-> 1, key |-> "global-stat", bp |-> "prog",  terminal |-> FALSE]

AllEvents ==
    (UNION {PumpEvs(s) : s \in 1..MaxPumpSeq})
    \cup (UNION {DirectEvs(s) : s \in 1..MaxDirectSeq})
    \cup {CyclicStateEv, CyclicCoalEv, CyclicG1CoalEv, CyclicGlobalStatEv}
EventOrNone == AllEvents \cup {NONE}

VARIABLES
    \* OperationStream core state
    queue, coalOrder, coalLatest, latches, nextLatch, preferCoalesced, streamClosed,
    \* Consumer, direct producer & abstract 1-slot pump state
    consPC, directPC, directCur, pump,
    \* Bounded monotonic producer emission counters
    pumpSeq, directSeq,
    \* Ghost observation state (never referenced in any transition guard)
    acceptedStates, coalArrival, obs

streamVars == <<queue, coalOrder, coalLatest, latches, nextLatch, preferCoalesced, streamClosed>>
actorVars  == <<consPC, directPC, directCur, pump>>
emitVars   == <<pumpSeq, directSeq>>
ghostVars  == <<acceptedStates, coalArrival, obs>>
vars       == <<streamVars, actorVars, emitVars, ghostVars>>

-----------------------------------------------------------------------------
(* Helpers & Initial State *)

Range(seq)        == {seq[i] : i \in 1..Len(seq)}
NoDuplicates(seq) == \A i, j \in 1..Len(seq) : i # j => seq[i] # seq[j]
MinSet(S)         == CHOOSE x \in S : \A y \in S : x <= y
MaxSet(S)         == CHOOSE x \in S : \A y \in S : x >= y
RemoveAt(seq, i)  == SubSeq(seq, 1, i - 1) \o SubSeq(seq, i + 1, Len(seq))

RemoveKey(ord, k) ==
    IF \E i \in 1..Len(ord) : ord[i] = k
    THEN RemoveAt(ord, CHOOSE i \in 1..Len(ord) : ord[i] = k)
    ELSE ord

HasQueuedStateFor(k) == \E i \in 1..Len(queue) : queue[i].ev.key = k
StreamHasEvent       == Len(queue) > 0 \/ Len(coalOrder) > 0
EligibleCoalIndices  == {i \in 1..Len(coalOrder) : ~HasQueuedStateFor(coalOrder[i])}

\* Independent semantic latch: true iff the newest queued state event for k is terminal.
SemanticallyLatched(k) ==
    LET idxs == {i \in 1..Len(queue) : queue[i].ev.key = k} IN
    idxs # {} /\ queue[MaxSet(idxs)].ev.terminal

AddSig(w)     == IF w \in {"wake", "both"} THEN "both" ELSE "sig"
TakeWake(w)   == IF w = "both" THEN "sig" ELSE "none"
HasSig(w)     == w \in {"sig", "both"}
HasWake(w)    == w \in {"wake", "both"}
WakeCons(pc)  == IF pc = "wait" THEN "woken" ELSE pc
WakeSpace(pc) == IF pc = "wait" THEN "woken" ELSE pc
WakePump(pc)  == IF pc = "wait_space" THEN "woken_space" ELSE pc
PumpNotAbort  == pump.mode \in {"open", "finishing"}

Init ==
    /\ queue = <<>> /\ coalOrder = <<>> /\ coalLatest = [k \in CoalKeys |-> NONE]
    /\ latches = [k \in TaskKeys |-> 0] /\ nextLatch = 0
    /\ preferCoalesced = FALSE /\ streamClosed = FALSE
    /\ consPC = "ready" /\ directPC = "ready" /\ directCur = NONE
    /\ pump = [slot |-> NONE, cur |-> NONE, pc |-> "poll", mode |-> "open", wake |-> "none"]
    /\ pumpSeq = 0 /\ directSeq = 0
    /\ acceptedStates = <<>> /\ coalArrival = <<>>
    /\ obs = [lastSeq |-> [k \in Keys |-> 0], lastProg |-> [k \in TaskKeys |-> 0],
              pumpSent |-> 0, pumpDeliv |-> 0,
              stateBit |-> FALSE, coalBit |-> FALSE, violations |-> {}]

-----------------------------------------------------------------------------
(* Core OperationStream Operations *)

DoEmitCoalesced(ev) ==
    LET k == ev.key
        badStale == (~CyclicFairnessMode) /\ (k \in TaskKeys) /\ SemanticallyLatched(k)
    IN
    IF k \in TaskKeys /\ latches[k] > 0 THEN
        UNCHANGED <<streamVars, consPC, ghostVars>>
    ELSE IF coalLatest[k] # NONE THEN
        /\ coalLatest' = [coalLatest EXCEPT ![k] = ev]
        /\ consPC'     = WakeCons(consPC)
        /\ obs'        = [obs EXCEPT !.violations = @ \cup (IF badStale THEN {"stale"} ELSE {})]
        /\ UNCHANGED <<queue, coalOrder, latches, nextLatch, preferCoalesced, streamClosed,
                       acceptedStates, coalArrival>>
    ELSE IF Len(coalOrder) >= MaxCoalesceKeys THEN
        LET oldK == Head(coalOrder)
            badEvict == oldK # Head(coalArrival)
        IN /\ coalOrder'   = Append(RemoveKey(coalOrder, oldK), k)
           /\ coalLatest'  = [coalLatest EXCEPT ![oldK] = NONE, ![k] = ev]
           /\ coalArrival' = Append(RemoveKey(coalArrival, oldK), k)
           /\ consPC'      = WakeCons(consPC)
           /\ obs'         = [obs EXCEPT !.violations = @ \cup (IF badEvict THEN {"evict"} ELSE {})
                                                          \cup (IF badStale THEN {"stale"} ELSE {})]
           /\ UNCHANGED <<queue, latches, nextLatch, preferCoalesced, streamClosed, acceptedStates>>
    ELSE
        /\ coalOrder'   = Append(coalOrder, k)
        /\ coalLatest'  = [coalLatest EXCEPT ![k] = ev]
        /\ coalArrival' = Append(coalArrival, k)
        /\ consPC'      = WakeCons(consPC)
        /\ obs'         = [obs EXCEPT !.violations = @ \cup (IF badStale THEN {"stale"} ELSE {})]
        /\ UNCHANGED <<queue, latches, nextLatch, preferCoalesced, streamClosed, acceptedStates>>

DoEnqueueState(ev) ==
    LET k == ev.key
        extractPref == k \in TaskKeys /\ coalLatest[k] # NONE
        pref        == IF extractPref THEN coalLatest[k] ELSE NONE
        newLatchID  == IF k \in TaskKeys /\ ev.terminal THEN nextLatch + 1 ELSE 0
        reqPre      == IF (~CyclicFairnessMode) /\ k \in TaskKeys /\ ev.terminal /\ coalLatest[k] # NONE
                       THEN coalLatest[k].seq ELSE 0
        entry       == [preface |-> pref, ev |-> ev, latchID |-> newLatchID]
    IN
    /\ queue'          = Append(queue, entry)
    /\ acceptedStates' = IF CyclicFairnessMode THEN acceptedStates
                         ELSE Append(acceptedStates, [ev |-> ev, reqPre |-> reqPre])
    /\ consPC'         = WakeCons(consPC)
    /\ IF extractPref THEN
           /\ coalOrder'   = RemoveKey(coalOrder, k)
           /\ coalLatest'  = [coalLatest EXCEPT ![k] = NONE]
           /\ coalArrival' = RemoveKey(coalArrival, k)
       ELSE UNCHANGED <<coalOrder, coalLatest, coalArrival>>
    /\ IF k \in TaskKeys /\ ev.terminal THEN
           /\ nextLatch' = newLatchID
           /\ latches'   = [latches EXCEPT ![k] = newLatchID]
       ELSE IF k \in TaskKeys THEN
           /\ latches' = [latches EXCEPT ![k] = 0]
           /\ UNCHANGED nextLatch
       ELSE UNCHANGED <<latches, nextLatch>>
    /\ UNCHANGED <<preferCoalesced, streamClosed, obs>>

-----------------------------------------------------------------------------
(* Producer A: Scheduler + Abstract 1-Slot orderedStreamPump *)

SchedEnqueue ==
    /\ ~HasSig(pump.wake) /\ pump.mode = "open" /\ pump.slot = NONE /\ pumpSeq < MaxPumpSeq
    /\ \E ev \in PumpEvs(pumpSeq + 1) :
           /\ pump'    = [pump EXCEPT !.slot = ev, !.wake = AddSig(@)]
           /\ pumpSeq' = pumpSeq + 1
           /\ obs'     = IF ev.bp = "state" THEN [obs EXCEPT !.pumpSent = @ + 1] ELSE obs
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, directSeq, acceptedStates, coalArrival>>

PumpFinishBody ==
    /\ ~HasSig(pump.wake) /\ pump.mode = "open" /\ pump.pc # "done"
    /\ pump' = [pump EXCEPT !.mode = "finishing", !.wake = AddSig(@)]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpFinishFull == pumpSeq = MaxPumpSeq /\ PumpFinishBody

\* Split closeNow(): lock p.mu (set aborting & clear slot), unlock, then emitCancel() + signalWake().
PumpCloseNowLock ==
    /\ AllowPumpAbort /\ ~HasSig(pump.wake) /\ pump.mode = "finishing" /\ pump.pc # "done"
    /\ pump' = [pump EXCEPT !.mode = "aborting", !.slot = NONE]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

\* Fair 250ms stall-watchdog trigger: matches Go p.emittingState (wait_space/woken_space only).
PumpWatchdogAbortLock == pump.pc \in {"wait_space", "woken_space"} /\ PumpCloseNowLock

PumpCloseNowCancel ==
    /\ pump.mode = "aborting"
    /\ pump' = [pump EXCEPT !.mode = "aborted", !.wake = AddSig(@)]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpSignalWake ==
    /\ HasSig(pump.wake)
    /\ pump' = [pump EXCEPT !.wake = "wake"]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpPollAbort ==
    /\ pump.pc = "poll" /\ ~PumpNotAbort
    /\ pump' = [pump EXCEPT !.pc = "done", !.slot = NONE]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpPollEmitClosed ==
    /\ pump.pc = "poll" /\ PumpNotAbort /\ pump.slot # NONE /\ streamClosed
    /\ pump' = [pump EXCEPT !.pc = "done", !.mode = "aborted", !.slot = NONE]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpPollEmitProg ==
    /\ pump.pc = "poll" /\ PumpNotAbort /\ pump.slot # NONE /\ ~streamClosed /\ pump.slot.bp = "prog"
    /\ DoEmitCoalesced(pump.slot)
    /\ pump' = [pump EXCEPT !.slot = NONE]
    /\ UNCHANGED <<directPC, directCur, emitVars>>

PumpPollEmitState ==
    /\ pump.pc = "poll" /\ PumpNotAbort /\ pump.slot # NONE /\ ~streamClosed /\ pump.slot.bp = "state"
    /\ IF Len(queue) < BufferCap THEN
           /\ DoEnqueueState(pump.slot)
           /\ pump' = [pump EXCEPT !.slot = NONE]
       ELSE
           /\ pump' = [pump EXCEPT !.pc = "wait_space", !.cur = pump.slot, !.slot = NONE]
           /\ UNCHANGED <<streamVars, consPC, ghostVars>>
    /\ UNCHANGED <<directPC, directCur, emitVars>>

PumpPollIdle ==
    /\ pump.pc = "poll" /\ PumpNotAbort /\ pump.slot = NONE
    /\ pump' = [pump EXCEPT !.pc = IF pump.mode = "finishing" THEN "done" ELSE "sleep"]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpSleepAbort ==
    /\ pump.pc = "sleep" /\ pump.mode = "aborted"
    /\ pump' = [pump EXCEPT !.pc = "done", !.slot = NONE]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpSleepWake ==
    /\ pump.pc = "sleep" /\ pump.mode # "aborted" /\ HasWake(pump.wake)
    /\ pump' = [pump EXCEPT !.pc = "poll", !.wake = TakeWake(@)]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpUnblockSpaceAbort ==
    /\ pump.pc \in {"wait_space", "woken_space"} /\ pump.mode = "aborted"
    /\ pump' = [pump EXCEPT !.pc = "done", !.cur = NONE, !.slot = NONE]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpUnblockSpaceClosed ==
    /\ pump.pc = "woken_space" /\ pump.mode # "aborted" /\ streamClosed
    /\ pump' = [pump EXCEPT !.pc = "done", !.mode = "aborted", !.cur = NONE, !.slot = NONE]
    /\ UNCHANGED <<streamVars, consPC, directPC, directCur, emitVars, ghostVars>>

PumpUnblockSpaceOpen ==
    /\ pump.pc = "woken_space" /\ pump.mode # "aborted" /\ ~streamClosed
    /\ IF Len(queue) < BufferCap THEN
           /\ DoEnqueueState(pump.cur)
           /\ pump' = [pump EXCEPT !.pc = "poll", !.cur = NONE]
       ELSE
           /\ pump' = [pump EXCEPT !.pc = "wait_space"]
           /\ UNCHANGED <<streamVars, consPC, ghostVars>>
    /\ UNCHANGED <<directPC, directCur, emitVars>>

-----------------------------------------------------------------------------
(* Producer B: Direct Concurrent Emit & Cyclic Fairness Producers *)

DirectEmitClosed ==
    /\ ((directPC = "ready" /\ directSeq < MaxDirectSeq) \/ directPC = "woken") /\ streamClosed
    /\ directPC' = "done" /\ directCur' = NONE
    /\ UNCHANGED <<streamVars, consPC, pump, emitVars, ghostVars>>

DirectEmit ==
    /\ directPC = "ready" /\ directSeq < MaxDirectSeq /\ ~streamClosed
    /\ \E ev \in DirectEvs(directSeq + 1) :
           IF ev.bp = "prog" THEN
               /\ DoEmitCoalesced(ev)
               /\ directSeq' = directSeq + 1
               /\ directPC'  = IF directSeq + 1 = MaxDirectSeq THEN "done" ELSE "ready"
               /\ UNCHANGED directCur
           ELSE IF Len(queue) < BufferCap THEN
               /\ DoEnqueueState(ev)
               /\ directSeq' = directSeq + 1
               /\ directPC'  = IF directSeq + 1 = MaxDirectSeq THEN "done" ELSE "ready"
               /\ UNCHANGED directCur
           ELSE
               /\ directPC'  = "wait" /\ directCur' = ev
               /\ UNCHANGED <<streamVars, consPC, directSeq, ghostVars>>
    /\ UNCHANGED <<pump, pumpSeq>>

DirectUnblockOpen ==
    /\ directPC = "woken" /\ ~streamClosed
    /\ IF Len(queue) < BufferCap THEN
           /\ DoEnqueueState(directCur)
           /\ directCur' = NONE
           /\ directSeq' = IF CyclicFairnessMode THEN directSeq ELSE directSeq + 1
           /\ directPC'  = IF (~CyclicFairnessMode) /\ directSeq + 1 = MaxDirectSeq THEN "done" ELSE "ready"
       ELSE
           /\ directPC' = "wait"
           /\ UNCHANGED <<streamVars, consPC, directCur, directSeq, ghostVars>>
    /\ UNCHANGED <<pump, pumpSeq>>

DirectCancelBlocked ==
    /\ AllowDirectCancel /\ directPC \in {"wait", "woken"}
    /\ directPC' = "done" /\ directCur' = NONE
    /\ UNCHANGED <<streamVars, consPC, pump, emitVars, ghostVars>>

CyclicEmitState ==
    /\ directPC = "ready" /\ ~streamClosed
    /\ IF Len(queue) < BufferCap THEN
           /\ DoEnqueueState(CyclicStateEv)
           /\ UNCHANGED <<directPC, directCur>>
       ELSE
           /\ directPC' = "wait" /\ directCur' = CyclicStateEv
           /\ UNCHANGED <<streamVars, consPC, ghostVars>>
    /\ UNCHANGED <<pump, emitVars>>

CyclicEmitCoal(ev) ==
    /\ ~streamClosed /\ DoEmitCoalesced(ev)
    /\ UNCHANGED <<directPC, directCur, pump, emitVars>>

-----------------------------------------------------------------------------
(* Stream Close & Consumer Next(ctx) *)

StreamCloseBody ==
    /\ ~streamClosed
    /\ streamClosed' = TRUE
    /\ consPC'       = WakeCons(consPC)
    /\ directPC'     = WakeSpace(directPC)
    /\ pump'         = [pump EXCEPT !.pc = WakePump(@)]
    /\ UNCHANGED <<queue, coalOrder, coalLatest, latches, nextLatch, preferCoalesced,
                   directCur, emitVars, ghostVars>>

StreamCloseEarly          == AllowEarlyClose /\ StreamCloseBody
StreamCloseAfterProducers == pump.pc = "done" /\ directPC = "done" /\ StreamCloseBody

RecordDelivery(ev, fromQueue, flipState, flipCoal) ==
    LET k == ev.key IN
    IF CyclicFairnessMode THEN
        /\ obs' = [obs EXCEPT !.stateBit = IF flipState THEN ~@ ELSE @,
                              !.coalBit  = IF flipCoal  THEN ~@ ELSE @]
        /\ UNCHANGED acceptedStates
    ELSE
        LET badCausal == ev.seq <= obs.lastSeq[k]
            progOver  == ev.bp = "prog" /\ \E j \in 1..Len(queue) :
                             queue[j].ev.key = k /\ queue[j].ev.terminal /\ queue[j].ev.seq < ev.seq
            termAfter == ev.terminal /\ obs.lastSeq[k] > ev.seq
            streamOk  == ~fromQueue \/ (Len(acceptedStates) > 0 /\ Head(acceptedStates).ev = ev)
            badPref   == fromQueue /\ ev.terminal /\ k \in TaskKeys /\ streamOk
                         /\ Head(acceptedStates).reqPre > 0
                         /\ ~(obs.lastProg[k] >= Head(acceptedStates).reqPre /\ obs.lastProg[k] < ev.seq)
            newViols  == obs.violations
                         \cup (IF badCausal             THEN {"causal"}   ELSE {})
                         \cup (IF progOver \/ termAfter THEN {"overtake"} ELSE {})
                         \cup (IF ~streamOk             THEN {"fifo"}     ELSE {})
                         \cup (IF badPref               THEN {"preface"}  ELSE {})
        IN
        /\ acceptedStates' = IF fromQueue /\ streamOk THEN Tail(acceptedStates) ELSE acceptedStates
        /\ obs' = [obs EXCEPT
               !.lastSeq[k]  = IF ev.seq > @ THEN ev.seq ELSE @,
               !.lastProg    = IF ev.bp = "prog" /\ k \in TaskKeys /\ ev.seq > @[k]
                               THEN [@ EXCEPT ![k] = ev.seq] ELSE @,
               !.pumpDeliv   = IF fromQueue /\ k = "g1" THEN @ + 1 ELSE @,
               !.violations  = newViols]

ConsumerPopPreface ==
    /\ consPC = "ready" /\ Len(queue) > 0 /\ queue[1].preface # NONE
    /\ queue' = [queue EXCEPT ![1].preface = NONE]
    /\ RecordDelivery(queue[1].preface, FALSE, FALSE, FALSE)
    /\ UNCHANGED <<coalOrder, coalLatest, latches, nextLatch, preferCoalesced, streamClosed,
                   actorVars, emitVars, coalArrival>>

ConsumerPopCoal ==
    /\ consPC = "ready" /\ ~(Len(queue) > 0 /\ queue[1].preface # NONE)
    /\ EligibleCoalIndices # {} /\ (Len(queue) = 0 \/ preferCoalesced)
    /\ LET idx == MinSet(EligibleCoalIndices)
           k   == coalOrder[idx]
       IN /\ preferCoalesced' = FALSE
          /\ coalOrder'       = IF idx = 1 THEN Tail(coalOrder) ELSE RemoveAt(coalOrder, idx)
          /\ coalLatest'      = [coalLatest EXCEPT ![k] = NONE]
          /\ coalArrival'     = RemoveKey(coalArrival, k)
          /\ RecordDelivery(coalLatest[k], FALSE, FALSE, TRUE)
    /\ UNCHANGED <<queue, latches, nextLatch, streamClosed, actorVars, emitVars>>

ConsumerPopState ==
    /\ consPC = "ready" /\ Len(queue) > 0 /\ queue[1].preface = NONE
    /\ ~(EligibleCoalIndices # {} /\ preferCoalesced)
    /\ LET entry == Head(queue)
           k     == entry.ev.key
       IN /\ preferCoalesced' = TRUE
          /\ queue'           = Tail(queue)
          /\ latches'         = IF k \in TaskKeys /\ latches[k] = entry.latchID /\ entry.latchID > 0
                                THEN [latches EXCEPT ![k] = 0] ELSE latches
          /\ directPC'        = WakeSpace(directPC)
          /\ pump'            = [pump EXCEPT !.pc = WakePump(@)]
          /\ RecordDelivery(entry.ev, TRUE, TRUE, FALSE)
    /\ UNCHANGED <<coalOrder, coalLatest, nextLatch, streamClosed, consPC, directCur, emitVars, coalArrival>>

ConsumerWaitOrEOF ==
    /\ consPC = "ready" /\ ~StreamHasEvent
    /\ consPC' = IF streamClosed THEN "eof" ELSE "wait"
    /\ UNCHANGED <<streamVars, directPC, directCur, pump, emitVars, ghostVars>>

ConsumerUnblock ==
    /\ consPC = "woken"
    /\ consPC' = "ready"
    /\ UNCHANGED <<streamVars, directPC, directCur, pump, emitVars, ghostVars>>

TerminalStutter ==
    /\ streamClosed /\ consPC = "eof" /\ pump.pc = "done" /\ directPC = "done" /\ ~HasSig(pump.wake)
    /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Next-State Relations, Fairness & Specifications *)

PumpCoreStep       == PumpPollEmitProg \/ PumpPollEmitState \/ PumpPollIdle
                      \/ PumpSleepWake \/ PumpUnblockSpaceOpen
PumpAbortStep      == PumpPollAbort \/ PumpSleepAbort \/ PumpUnblockSpaceAbort
PumpEarlyCloseStep == PumpPollEmitClosed \/ PumpUnblockSpaceClosed
DirectCoreStep     == DirectEmit \/ DirectUnblockOpen
ConsumerStep       == ConsumerPopPreface \/ ConsumerPopCoal \/ ConsumerPopState
                      \/ ConsumerWaitOrEOF \/ ConsumerUnblock

BaseNext == SchedEnqueue \/ PumpSignalWake \/ PumpCoreStep \/ DirectCoreStep \/ ConsumerStep \/ TerminalStutter

NextStrictDrain ==
    BaseNext \/ PumpFinishFull \/ StreamCloseAfterProducers
    \/ PumpCloseNowLock \/ DirectCancelBlocked \/ StreamCloseEarly

NextStalledConsumer ==
    BaseNext \/ PumpFinishBody \/ StreamCloseEarly \/ StreamCloseAfterProducers
    \/ PumpCloseNowLock \/ PumpCloseNowCancel \/ PumpAbortStep \/ PumpEarlyCloseStep
    \/ DirectEmitClosed \/ DirectCancelBlocked

NextCyclic ==
    CyclicEmitState \/ DirectUnblockOpen
    \/ CyclicEmitCoal(CyclicCoalEv) \/ CyclicEmitCoal(CyclicG1CoalEv) \/ CyclicEmitCoal(CyclicGlobalStatEv)
    \/ ConsumerStep

FairnessStrictDrain ==
    /\ WF_vars(ConsumerStep) /\ WF_vars(PumpCoreStep) /\ WF_vars(PumpSignalWake)
    /\ WF_vars(DirectCoreStep)

FairnessStalledConsumer ==
    /\ WF_vars(PumpCoreStep) /\ WF_vars(PumpSignalWake) /\ WF_vars(PumpCloseNowCancel)
    /\ WF_vars(PumpWatchdogAbortLock)
    /\ WF_vars(PumpAbortStep)
    /\ WF_vars(PumpEarlyCloseStep) /\ WF_vars(DirectEmitClosed)

FairnessCyclic ==
    /\ WF_vars(ConsumerStep) /\ WF_vars(DirectUnblockOpen)

SpecStrictDrain     == Init /\ [][NextStrictDrain]_vars     /\ FairnessStrictDrain
SpecStalledConsumer == Init /\ [][NextStalledConsumer]_vars /\ FairnessStalledConsumer
SpecFairness        == Init /\ [][NextCyclic]_vars          /\ FairnessCyclic

-----------------------------------------------------------------------------
(* Type Invariant, Safety Invariants & Liveness Properties *)

TypeOK ==
    /\ Len(queue) <= BufferCap
    /\ \A i \in 1..Len(queue) :
           queue[i].preface \in EventOrNone /\ queue[i].ev \in AllEvents /\ queue[i].latchID \in 0..MaxLatch
    /\ Len(coalOrder) <= MaxCoalesceKeys /\ Range(coalOrder) \subseteq CoalKeys /\ NoDuplicates(coalOrder)
    /\ DOMAIN coalLatest = CoalKeys /\ \A k \in CoalKeys : coalLatest[k] \in EventOrNone
    /\ \A k \in CoalKeys : (coalLatest[k] # NONE) <=> (k \in Range(coalOrder))
    /\ latches \in [TaskKeys -> 0..MaxLatch] /\ nextLatch \in 0..MaxLatch
    /\ preferCoalesced \in BOOLEAN /\ streamClosed \in BOOLEAN
    /\ consPC \in {"ready", "wait", "woken", "eof"}
    /\ directPC \in {"ready", "wait", "woken", "done"} /\ directCur \in EventOrNone
    /\ pump \in [slot : EventOrNone, cur : EventOrNone,
                 pc : {"poll", "sleep", "wait_space", "woken_space", "done"},
                 mode : {"open", "finishing", "aborting", "aborted"},
                 wake : {"none", "sig", "wake", "both"}]
    /\ pumpSeq \in 0..MaxPumpSeq /\ directSeq \in 0..MaxDirectSeq
    /\ Len(acceptedStates) <= BufferCap
    /\ \A i \in 1..Len(acceptedStates) : acceptedStates[i].ev \in AllEvents /\ acceptedStates[i].reqPre \in 0..MaxSeq
    /\ Len(coalArrival) <= MaxCoalesceKeys /\ Range(coalArrival) \subseteq CoalKeys /\ NoDuplicates(coalArrival)
    /\ obs \in [lastSeq : [Keys -> 0..MaxSeq], lastProg : [TaskKeys -> 0..MaxSeq],
                pumpSent : 0..MaxPumpSeq, pumpDeliv : 0..MaxPumpSeq,
                stateBit : BOOLEAN, coalBit : BOOLEAN,
                violations : SUBSET {"fifo", "causal", "overtake", "preface", "stale", "evict"}]

ZeroStateEventLossAndFIFO ==
    LET pumpBuf == (IF pump.slot # NONE /\ pump.slot.bp = "state" THEN 1 ELSE 0)
                 + (IF pump.cur  # NONE /\ pump.cur.bp  = "state" THEN 1 ELSE 0)
        qPump   == Cardinality({i \in 1..Len(queue) : queue[i].ev.key = "g1"})
    IN /\ "fifo" \notin obs.violations
       /\ Len(acceptedStates) = Len(queue)
       /\ PumpNotAbort => (obs.pumpSent = obs.pumpDeliv + pumpBuf + qPump)
       /\ consPC = "eof" => (Len(queue) = 0 /\ Len(coalOrder) = 0
                             /\ (pump.pc = "done" /\ PumpNotAbort => obs.pumpDeliv = obs.pumpSent))

PumpDoneQueueEmpty ==
    pump.pc = "done" => (pump.slot = NONE /\ pump.cur = NONE)

OldestKeyFIFOEviction ==
    "evict" \notin obs.violations /\ coalArrival = coalOrder

LastProgressBeforeTerminal == "preface" \notin obs.violations

NoStaleProgressDelivered ==
    "stale" \notin obs.violations /\ \A k \in TaskKeys : SemanticallyLatched(k) <=> (latches[k] > 0)

NoProgressOvertakingTerminal == "overtake" \notin obs.violations
PerGIDCausalOrder            == "causal" \notin obs.violations

NoLostWakeup ==
    /\ consPC = "wait"           => (~StreamHasEvent /\ ~streamClosed)
    /\ directPC = "wait"         => (Len(queue) >= BufferCap /\ ~streamClosed)
    /\ pump.pc = "wait_space"    => (Len(queue) >= BufferCap /\ ~streamClosed)
    /\ (pump.pc = "sleep" /\ (pump.slot # NONE \/ pump.mode # "open")) =>
           (pump.wake # "none" \/ pump.mode \in {"aborting", "aborted"})

CloseUnblocksProducers ==
    [](streamClosed => <>(directPC = "done" /\ pump.pc \notin {"wait_space", "woken_space"}))

CloseUnblocksStreamCallers ==
    [](streamClosed => <>(consPC = "eof" /\ directPC = "done" /\ pump.pc \notin {"wait_space", "woken_space"}))

BlockedConsumerEventuallyWakes ==
    []((consPC \in {"wait", "woken"} /\ (StreamHasEvent \/ streamClosed)) => <>(consPC \notin {"wait", "woken"}))

BlockedEmittersEventuallyUnblock ==
    /\ [](pump.pc \in {"wait_space", "woken_space"} => <>(pump.pc \notin {"wait_space", "woken_space"}))
    /\ [](directPC \in {"wait", "woken"} => <>(directPC \notin {"wait", "woken"}))

NeitherLaneStarves ==
    /\ \A b \in BOOLEAN : []((Len(queue) > 0 /\ obs.stateBit = b) => <>(obs.stateBit # b))
    /\ \A b \in BOOLEAN : []((EligibleCoalIndices # {} /\ obs.coalBit = b) => <>(obs.coalBit # b \/ EligibleCoalIndices = {}))

PumpFinishEventuallyTerminates ==
    [](pump.mode = "finishing" => <>(pump.pc = "done"))

=============================================================================
