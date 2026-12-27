---------------------------- MODULE DualActor ----------------------------
(***************************************************************************
 * Protocol-Level TLA+ Specification of Kakera's DualActor[Req, Ctrl]
 *
 * Refinement Mapping (symbol-level only; see core/internal/foundation/actor):
 *   acquireCh / AcquireBufCap <-> DualActor.acquireCh (bounded request chan)
 *   ctrlQueue                 <-> DualActor.ctrlQueue (ringQueue[Ctrl])
 *   controlReady              <-> DualActor.controlReady (1-slot wakeup chan)
 *   acqClosed                 <-> DualActor.acqClosed (guarded by acqMu)
 *   ctrlClosed                <-> DualActor.ctrlClosed (guarded by ctrlMu)
 *   stopCh                    <-> DualActor.stopCh (closed via stopOnce)
 *   phase = "done"            <-> DualActor.actorDone closed on Run exit
 *   pendingReq                <-> req popped from acquireCh before onRequest
 *   runCtxCanceled / ExitErr  <-> Run(ctx) cancellation & returned error
 *   reqState                  <-> concurrent SendAcquire callers & acqSenders
 *   ctrlState                 <-> concurrent SendControl callers (2-step push
 *                                 then non-blocking controlReady signal)
 *
 * Abstracted out (verified in Layer-2/3 Go tests & kakeravet):
 *   - ringQueue wrap-around, grow, shrink, and reset mechanics;
 *   - local drainBatch / finalCtrlBatch slices (modeled directly on ctrlQueue);
 *   - internal multi-step isShutdown checks and repeated drainControls call sites;
 *   - panic-cleanup defer in Run and re-entrant Stop/SendControl inside onRequest.
 *
 * Status, boundary gaps, and invariant-to-test links live in manifest.json.
 ***************************************************************************)

EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    AcquireBufCap,     \* Capacity of bounded acquireCh (>= 1)
    ReqIds,            \* Finite set of distinct request IDs
    CtrlIds,           \* Finite set of distinct control IDs
    StopCtrls,         \* Subset of CtrlIds whose onControl calls Stop()
    AllowCtrlFlood,    \* TRUE: non-stop controls re-arm while ~ctrlClosed
    AllowCallerCancel  \* FALSE: disables SendAcquire ctx cancel (unmasks deadlock)

NONE == 0

ASSUME /\ AcquireBufCap \in Nat /\ AcquireBufCap >= 1
       /\ IsFiniteSet(ReqIds) /\ ReqIds # {} /\ NONE \notin ReqIds
       /\ IsFiniteSet(CtrlIds) /\ CtrlIds # {} /\ StopCtrls \subseteq CtrlIds
       /\ AllowCtrlFlood \in BOOLEAN /\ AllowCallerCancel \in BOOLEAN

VARIABLES
    \* Lane & wakeup state
    acquireCh, ctrlQueue, controlReady,
    \* Actor lifecycle & 3-domain stop state
    acqClosed, ctrlClosed, stopCh, phase, pendingReq, runCtxCanceled, runExitErr,
    \* Concurrent caller state
    reqState, ctrlState,
    \* Observation (ghost) state — never read in protocol guards, except ctrlHandled
    \* which SendControlReArm checks solely to recycle a completed flood control ID.
    stopOrigin, reqExpected, ctrlExpected, reqOutcome, ctrlHandled, violations

laneVars   == <<acquireCh, ctrlQueue, controlReady>>
actorVars  == <<acqClosed, ctrlClosed, stopCh, phase, pendingReq, runCtxCanceled, runExitErr>>
callerVars == <<reqState, ctrlState>>
obsVars    == <<stopOrigin, reqExpected, ctrlExpected, reqOutcome, ctrlHandled, violations>>
vars       == <<laneVars, actorVars, callerVars, obsVars>>

Phases == {"running", "waiting", "picked", "draining_senders", "draining_ctrl", "draining_acq", "done"}
ActorDone == phase = "done"
AcqSenderCount == Cardinality({r \in ReqIds : reqState[r] = "registered"})
AllAcceptedCtrlsHandled == \A c \in CtrlIds : ctrlState[c] \in {"signaling", "done_true"} => ctrlHandled[c]

Init ==
    /\ acquireCh = <<>> /\ ctrlQueue = <<>> /\ controlReady = FALSE
    /\ acqClosed = FALSE /\ ctrlClosed = FALSE /\ stopCh = FALSE
    /\ phase = "running" /\ pendingReq = NONE /\ runCtxCanceled = FALSE /\ runExitErr = "none"
    /\ reqState = [r \in ReqIds |-> "idle"] /\ ctrlState = [c \in CtrlIds |-> "idle"]
    /\ stopOrigin = "none" /\ reqExpected = <<>> /\ ctrlExpected = <<>>
    /\ reqOutcome = [r \in ReqIds |-> "none"] /\ ctrlHandled = [c \in CtrlIds |-> FALSE]
    /\ violations = {}

-----------------------------------------------------------------------------
(* Online Observation Helpers *)

RecordCtrl(c) ==
    LET badFifo == ~(Len(ctrlExpected) > 0 /\ Head(ctrlExpected) = c)
        badDup  == ctrlHandled[c]
    IN /\ ctrlHandled'  = [ctrlHandled EXCEPT ![c] = TRUE]
       /\ ctrlExpected' = IF badFifo THEN ctrlExpected ELSE Tail(ctrlExpected)
       /\ violations'   = violations \cup (IF badFifo THEN {"fifo"} ELSE {})
                                     \cup (IF badDup  THEN {"dup"}  ELSE {})
       /\ UNCHANGED <<reqExpected, reqOutcome>>

RecordReq(r, kind, prioBad) ==
    LET badFifo == ~(Len(reqExpected) > 0 /\ Head(reqExpected) = r)
        badDup  == reqOutcome[r] # "none"
    IN /\ reqOutcome'  = [reqOutcome EXCEPT ![r] = kind]
       /\ reqExpected' = IF badFifo THEN reqExpected ELSE Tail(reqExpected)
       /\ violations'  = violations \cup (IF badFifo THEN {"fifo"}     ELSE {})
                                    \cup (IF badDup  THEN {"dup"}      ELSE {})
                                    \cup (IF prioBad THEN {"priority"} ELSE {})
       /\ UNCHANGED <<ctrlExpected, ctrlHandled>>

MarkExplicitStop == IF stopOrigin = "none" THEN "explicit" ELSE stopOrigin

-----------------------------------------------------------------------------
(* External Stop (3 sync domains), Context Cancel & Callers *)

ExternalStopCloseAcq ==
    /\ ~acqClosed /\ ~ActorDone
    /\ acqClosed'  = TRUE
    /\ stopOrigin' = MarkExplicitStop
    /\ UNCHANGED <<laneVars, ctrlClosed, stopCh, phase, pendingReq, runCtxCanceled, runExitErr,
                   callerVars, reqExpected, ctrlExpected, reqOutcome, ctrlHandled, violations>>

StopCloseCtrl ==
    /\ acqClosed /\ ~ctrlClosed
    /\ ctrlClosed' = TRUE
    /\ UNCHANGED <<laneVars, acqClosed, stopCh, phase, pendingReq, runCtxCanceled, runExitErr, callerVars, obsVars>>

StopCloseCh ==
    /\ ctrlClosed /\ ~stopCh
    /\ stopCh'     = TRUE
    /\ stopOrigin' = IF ~runCtxCanceled THEN "before_cancel" ELSE stopOrigin
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, phase, pendingReq, runCtxCanceled, runExitErr,
                   callerVars, reqExpected, ctrlExpected, reqOutcome, ctrlHandled, violations>>

RunCtxCancel ==
    /\ ~runCtxCanceled /\ ~ActorDone
    /\ runCtxCanceled' = TRUE
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, stopCh, phase, pendingReq, runExitErr, callerVars, obsVars>>

SendControlPush(c) ==
    /\ ctrlState[c] = "idle" /\ ~ActorDone /\ ~ctrlClosed
    /\ ctrlQueue'    = Append(ctrlQueue, c)
    /\ ctrlState'    = [ctrlState EXCEPT ![c] = "signaling"]
    /\ ctrlExpected' = Append(ctrlExpected, c)
    /\ UNCHANGED <<acquireCh, controlReady, actorVars, reqState,
                   stopOrigin, reqExpected, reqOutcome, ctrlHandled, violations>>

SendControlSignal(c) ==
    /\ ctrlState[c] = "signaling"
    /\ controlReady' = TRUE
    /\ ctrlState'    = [ctrlState EXCEPT ![c] = "done_true"]
    /\ UNCHANGED <<acquireCh, ctrlQueue, actorVars, reqState, obsVars>>

SendControlReject(c) ==
    /\ ctrlState[c] = "idle" /\ (ActorDone \/ ctrlClosed)
    /\ ctrlState' = [ctrlState EXCEPT ![c] = "done_false"]
    /\ UNCHANGED <<laneVars, actorVars, reqState, obsVars>>

SendControlReArm(c) ==
    /\ c \in (CtrlIds \ StopCtrls) /\ ctrlState[c] = "done_true" /\ ctrlHandled[c]
    /\ ~ctrlClosed /\ ~ActorDone
    /\ ctrlState'   = [ctrlState EXCEPT ![c] = "idle"]
    /\ ctrlHandled' = [ctrlHandled EXCEPT ![c] = FALSE]
    /\ UNCHANGED <<laneVars, actorVars, reqState, stopOrigin, reqExpected, ctrlExpected, reqOutcome, violations>>

SendAcquireRegister(r) ==
    /\ reqState[r] = "idle" /\ ~ActorDone /\ ~stopCh /\ ~acqClosed
    /\ reqState' = [reqState EXCEPT ![r] = "registered"]
    /\ UNCHANGED <<laneVars, actorVars, ctrlState, obsVars>>

SendAcquireRejectStopped(r) ==
    /\ reqState[r] = "idle" /\ (ActorDone \/ stopCh \/ acqClosed)
    /\ reqState' = [reqState EXCEPT ![r] = "done_stopped"]
    /\ UNCHANGED <<laneVars, actorVars, ctrlState, obsVars>>

SendAcquireFastCancel(r) ==
    /\ reqState[r] = "idle" /\ ~ActorDone /\ ~stopCh
    /\ reqState' = [reqState EXCEPT ![r] = "done_canceled"]
    /\ UNCHANGED <<laneVars, actorVars, ctrlState, obsVars>>

SendAcquireEnqueue(r) ==
    /\ reqState[r] = "registered" /\ Len(acquireCh) < AcquireBufCap
    /\ acquireCh'   = Append(acquireCh, r)
    /\ reqState'    = [reqState EXCEPT ![r] = "done_ok"]
    /\ reqExpected' = Append(reqExpected, r)
    /\ UNCHANGED <<ctrlQueue, controlReady, actorVars, ctrlState,
                   stopOrigin, ctrlExpected, reqOutcome, ctrlHandled, violations>>

SendAcquireUnblockStop(r) ==
    /\ reqState[r] = "registered" /\ (stopCh \/ ActorDone)
    /\ reqState' = [reqState EXCEPT ![r] = "done_stopped"]
    /\ UNCHANGED <<laneVars, actorVars, ctrlState, obsVars>>

SendAcquireUnblockCancel(r) ==
    /\ reqState[r] = "registered"
    /\ reqState' = [reqState EXCEPT ![r] = "done_canceled"]
    /\ UNCHANGED <<laneVars, actorVars, ctrlState, obsVars>>

-----------------------------------------------------------------------------
(* Actor Protocol Steps *)

ActorHandleControl ==
    /\ phase \in {"running", "picked"} /\ ~runCtxCanceled /\ Len(ctrlQueue) > 0
    /\ LET c == Head(ctrlQueue) IN
       /\ ctrlQueue'  = Tail(ctrlQueue)
       /\ RecordCtrl(c)
       /\ IF c \in StopCtrls THEN
              /\ acqClosed'  = TRUE
              /\ stopOrigin' = MarkExplicitStop
          ELSE UNCHANGED <<acqClosed, stopOrigin>>
    /\ UNCHANGED <<acquireCh, controlReady, ctrlClosed, stopCh, phase, pendingReq, runCtxCanceled, runExitErr, callerVars>>

ActorEnterWaiting ==
    /\ phase = "running" /\ Len(ctrlQueue) = 0 /\ ~stopCh /\ ~runCtxCanceled
    /\ phase' = "waiting"
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, stopCh, pendingReq, runCtxCanceled, runExitErr, callerVars, obsVars>>

ActorWakeControl ==
    /\ phase = "waiting" /\ controlReady
    /\ controlReady' = FALSE
    /\ phase'        = "running"
    /\ UNCHANGED <<acquireCh, ctrlQueue, acqClosed, ctrlClosed, stopCh, pendingReq, runCtxCanceled, runExitErr, callerVars, obsVars>>

ActorPickRequest ==
    /\ phase = "waiting" /\ Len(acquireCh) > 0
    /\ pendingReq' = Head(acquireCh)
    /\ acquireCh'  = Tail(acquireCh)
    /\ phase'      = "picked"
    /\ UNCHANGED <<ctrlQueue, controlReady, acqClosed, ctrlClosed, stopCh, runCtxCanceled, runExitErr, callerVars, obsVars>>

ActorDispatchRequest ==
    /\ phase = "picked" /\ Len(ctrlQueue) = 0 /\ ~stopCh /\ ~runCtxCanceled
    \* Normal-mode control priority is enforced directly by Len(ctrlQueue) = 0 above;
    \* ControlPriorityBeforeRequest independently checks the drain-phase barrier.
    /\ RecordReq(pendingReq, "normal", FALSE)
    /\ pendingReq' = NONE
    /\ phase'      = "running"
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, stopCh, runCtxCanceled, runExitErr, callerVars, stopOrigin>>

EnterStopping ==
    /\ phase \in {"running", "waiting", "picked"} /\ (stopCh \/ runCtxCanceled)
    /\ phase'      = "draining_senders"
    /\ runExitErr' = IF stopCh THEN "nil" ELSE "canceled"
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, stopCh, pendingReq, runCtxCanceled, callerVars, obsVars>>

ActorBeginStop ==
    /\ phase = "draining_senders" /\ ~acqClosed
    /\ acqClosed' = TRUE
    /\ UNCHANGED <<laneVars, ctrlClosed, stopCh, phase, pendingReq, runCtxCanceled, runExitErr, callerVars, obsVars>>

ActorWaitSendersDone ==
    /\ phase = "draining_senders" /\ stopCh /\ AcqSenderCount = 0
    /\ phase' = "draining_ctrl"
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, stopCh, pendingReq, runCtxCanceled, runExitErr, callerVars, obsVars>>

ActorDrainCtrlOne ==
    /\ phase = "draining_ctrl" /\ Len(ctrlQueue) > 0
    /\ ctrlQueue' = Tail(ctrlQueue)
    /\ RecordCtrl(Head(ctrlQueue))
    /\ UNCHANGED <<acquireCh, controlReady, actorVars, callerVars, stopOrigin>>

ActorDrainCtrlDone ==
    /\ phase = "draining_ctrl" /\ Len(ctrlQueue) = 0
    /\ IF pendingReq # NONE THEN
           /\ RecordReq(pendingReq, "drained", ~AllAcceptedCtrlsHandled)
           /\ pendingReq' = NONE
       ELSE UNCHANGED <<pendingReq, reqExpected, reqOutcome, ctrlExpected, ctrlHandled, violations>>
    /\ phase' = "draining_acq"
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, stopCh, runCtxCanceled, runExitErr, callerVars, stopOrigin>>

ActorDrainAcqOne ==
    /\ phase = "draining_acq" /\ Len(acquireCh) > 0
    /\ acquireCh' = Tail(acquireCh)
    /\ RecordReq(Head(acquireCh), "drained", ~AllAcceptedCtrlsHandled)
    /\ UNCHANGED <<ctrlQueue, controlReady, actorVars, callerVars, stopOrigin>>

ActorFinish ==
    /\ phase = "draining_acq" /\ Len(acquireCh) = 0
    /\ phase' = "done"
    /\ UNCHANGED <<laneVars, acqClosed, ctrlClosed, stopCh, pendingReq, runCtxCanceled, runExitErr, callerVars, obsVars>>

TerminalStutter ==
    /\ ActorDone /\ (acqClosed => stopCh)
    /\ \A r \in ReqIds  : reqState[r]  # "registered"
    /\ \A c \in CtrlIds : ctrlState[c] # "signaling"
    /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Next-State Relation, Fairness & Specifications *)

ActorStep ==
    \/ ActorHandleControl \/ ActorEnterWaiting \/ ActorWakeControl
    \/ ActorPickRequest   \/ ActorDispatchRequest \/ EnterStopping
    \/ ActorBeginStop     \/ ActorWaitSendersDone
    \/ ActorDrainCtrlOne  \/ ActorDrainCtrlDone
    \/ ActorDrainAcqOne   \/ ActorFinish

StopAdvance == StopCloseCtrl \/ StopCloseCh

BaseNext ==
    \/ ActorStep \/ ExternalStopCloseAcq \/ StopAdvance \/ RunCtxCancel \/ TerminalStutter
    \/ \E r \in ReqIds :
           SendAcquireRegister(r) \/ SendAcquireRejectStopped(r)
           \/ SendAcquireEnqueue(r) \/ SendAcquireUnblockStop(r)
    \/ \E c \in CtrlIds :
           SendControlPush(c) \/ SendControlSignal(c) \/ SendControlReject(c)

CallerCancelActions == \E r \in ReqIds : SendAcquireFastCancel(r) \/ SendAcquireUnblockCancel(r)
CtrlFloodActions    == \E c \in (CtrlIds \ StopCtrls) : SendControlReArm(c)

Next ==
    \/ BaseNext
    \/ (AllowCallerCancel /\ CallerCancelActions)
    \/ (AllowCtrlFlood    /\ CtrlFloodActions)

Fairness ==
    /\ WF_vars(ActorStep)
    /\ WF_vars(StopAdvance)
    /\ \A c \in CtrlIds : WF_vars(SendControlSignal(c))
    /\ \A r \in ReqIds  : WF_vars(SendAcquireEnqueue(r) \/ SendAcquireUnblockStop(r))

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* Type Invariant & Protocol Safety / Liveness Contracts *)

TypeOK ==
    /\ acquireCh \in Seq(ReqIds) /\ Len(acquireCh) <= AcquireBufCap
    /\ ctrlQueue \in Seq(CtrlIds) /\ Len(ctrlQueue) <= Cardinality(CtrlIds)
    /\ controlReady \in BOOLEAN
    /\ acqClosed \in BOOLEAN /\ ctrlClosed \in BOOLEAN /\ stopCh \in BOOLEAN
    /\ phase \in Phases /\ pendingReq \in (ReqIds \cup {NONE})
    /\ runCtxCanceled \in BOOLEAN /\ runExitErr \in {"none", "nil", "canceled"}
    /\ reqState \in [ReqIds -> {"idle", "registered", "done_ok", "done_stopped", "done_canceled"}]
    /\ ctrlState \in [CtrlIds -> {"idle", "signaling", "done_true", "done_false"}]
    /\ stopOrigin \in {"none", "explicit", "before_cancel"}
    /\ reqExpected \in Seq(ReqIds) /\ Len(reqExpected) <= Cardinality(ReqIds)
    /\ ctrlExpected \in Seq(CtrlIds) /\ Len(ctrlExpected) <= Cardinality(CtrlIds)
    /\ reqOutcome \in [ReqIds -> {"none", "normal", "drained"}]
    /\ ctrlHandled \in [CtrlIds -> BOOLEAN]
    /\ violations \subseteq {"fifo", "dup", "priority"}

StopPhaseOrdering ==
    /\ stopCh => ctrlClosed
    /\ ctrlClosed => acqClosed

ExactOnceAndFIFO ==
    /\ "fifo" \notin violations /\ "dup" \notin violations
    /\ \A r \in ReqIds  : reqOutcome[r] # "none" => reqState[r] = "done_ok"
    /\ \A c \in CtrlIds : ctrlHandled[c]         => ctrlState[c] \in {"signaling", "done_true"}

\* Drain-phase control priority (AllAcceptedCtrlsHandled before draining pending/acquireCh).
ControlPriorityBeforeRequest ==
    "priority" \notin violations

NoLostWakeup ==
    (phase = "waiting" /\ Len(ctrlQueue) > 0) =>
        (controlReady \/ \E c \in CtrlIds : ctrlState[c] = "signaling")

PostDoneQuiescence ==
    ActorDone =>
        /\ acqClosed /\ ctrlClosed /\ stopCh /\ AcqSenderCount = 0
        /\ acquireCh = <<>> /\ ctrlQueue = <<>> /\ pendingReq = NONE
        /\ reqExpected = <<>> /\ ctrlExpected = <<>>
        /\ \A r \in ReqIds  : reqState[r] = "done_ok" <=> reqOutcome[r] \in {"normal", "drained"}
        /\ \A c \in CtrlIds : ctrlState[c] \in {"signaling", "done_true"} <=> ctrlHandled[c]
        /\ runExitErr \in {"nil", "canceled"}

StopPriorityOverCtxCancel ==
    (stopOrigin = "before_cancel" /\ ActorDone) => (runExitErr = "nil")

PureCtxCancelReturnsCanceled ==
    (stopOrigin = "none" /\ runCtxCanceled /\ ActorDone) => (runExitErr = "canceled")

EventuallyAllAcceptedReqsHandled ==
    \A r \in ReqIds : [](reqState[r] = "done_ok" => <>(reqOutcome[r] \in {"normal", "drained"}))

EventuallyAllAcceptedCtrlsHandled ==
    \A c \in CtrlIds : [](ctrlState[c] \in {"signaling", "done_true"} => <>(ctrlHandled[c]))

RegisteredSendersEventuallyUnblock ==
    \A r \in ReqIds : [](reqState[r] = "registered" => <>(reqState[r] # "registered"))

StopEventuallyReachesDone ==
    []((acqClosed \/ stopCh \/ runCtxCanceled) => <>(ActorDone))

=============================================================================
