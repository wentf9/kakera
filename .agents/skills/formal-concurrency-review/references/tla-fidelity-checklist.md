# TLA+ Fidelity & Anti-Vacuity Checklist (`Kakera`)

Use this checklist for every change touching `docs/tla/**` or Go sources mapped
in `docs/tla/manifest.json` and `docs/tla/state_contracts.json`. Inspect the
**actual Go code** side-by-side with the `.tla` diff; never trust comments or
coverage numbers alone.

## 1. Lock-Boundary & Non-Atomic Step Parity

> **Balance rule**: Only split boundaries that are **observable across concurrency/crash domains and affect at least one safety or liveness property** (see [formal-abstraction-layering.md](../../../../docs/development/formal-abstraction-layering.md)). Keep same-lock sequential `if`/assignment blocks atomic; do not demand line-by-line Go translation.

For every Go function touched by the diff, verify none of the following invariant-relevant boundaries were collapsed into a single atomic TLA+ transition:

- `mu.Unlock() -> I/O / channel send / callback / cancel() -> mu.Lock()`
  *(e.g., `DualActor` caller cancel & control flood windows, `OperationStream` slow-consumer delivery & unsubscribe, `DiskPipeline` global buffer budget wait/wake & writer flush, `BTSessionHandshake` metadata/finalization callbacks outside `anacrolix/torrent` locks).*
- Two-phase persistence and crash-recovery commits
  *(e.g., `FinalizerRecovery` Step-0 `.part` rename -> `SyncDir` -> DB `StateFinalizing` -> cross-volume copy/rename -> cleanup; `SchedulerLifecycle` bootstrap recovery, stop-drain barrier, and manual `Recheck`).*
- Monotonic generation fencing & linearizing barriers (`gen`, `evicted`, `RangeSteal` error-flush vs `runCtx` cancel, BT two-phase `phaseFinalizing`/`waitForFinalized`).

## 2. Zero Telepathy & Oracle Guards

Reject any action whose guard reads state that the real Go goroutine cannot observe without a synchronization mechanism:

- An actor or worker peeking at another goroutine's private local state without going through a channel, shared mutex, or persisted DB/FS transition.
- Stale-generation or peer-race actions disabled while the primary driver is in active/draining phases, or guarded by "no conflict exists" instead of modeling the real lock/fencing barrier.
- Local close/exit wiping in-flight peer messages or resetting monotonic observers.

## 3. Invariant Vacuity, Circularity & Temporal Modality

- **Tautological domains**: Are supposedly independent values forced equal?
- **Conditional weakening**: Does a safety invariant only hold under a condition that excludes the actual failure mode?
- **Circular ghost variables**: Do runtime actions read a ghost/spec variable in guards and then check the invariant against that same variable?
- **History erasure**: Do terminal transitions wipe fields that invariants inspect?
- **Monotonicity modality**: For "once `P` holds, it never reverts" (e.g., irreversible terminal states or drain barriers), verify it uses `[][P => P']_vars` (action safety), **not** `closed ~> []P`.
- **Bi-directional ownership**: For mutex/slot/map invariants, verify **both** directions.
- **`TypeOK` shadowing**: Confirm `TypeOK` does not pre-truncate a counter or bounded resource to the exact safety limit checked by an `INVARIANT` (distinguishing real safety bounds from pure fuel counters like `MaxFaults`/`MaxCrashes`/`MaxRepoFails`/`MaxTries`/`MaxIncompleteFlushes`).

## 4. Topology, Budget, Fault Model & Hidden Pruning

- **Backpressure & overflow actually reachable**: Verify `.cfg` capacities let queues/buffers/slots actually saturate and trigger waiters, evictions, and steals.
- **No `.cfg` pruning directives**: `SYMMETRY`, `CONSTRAINT`, `ACTION_CONSTRAINT`, and `VIEW` are strictly forbidden by `gate.go`.
- **No silent `.tla` pruning (anti-Goodhart check)**: Even if `.cfg` constants stay at or above `budget_floors`/`set_size_floors`, inspect any new guard (e.g., `FaultCount < K`, `~AnyUnlockWindow`, `CHOOSE` tie-breaking) to ensure reachable interleavings are not dropped and distinct state counts do not collapse.
- **No unjustified fault immunity**: Verify transient DB failures, partial flushes, cross-volume rename errors, and mid-operation cancellations remain reachable where Go can encounter them.

## 5. Fairness, Coverage & Liveness Masking

- **Pure `WF_vars` only**: Reject unexempted `SF_*` and `CHECK_DEADLOCK FALSE` (`exemption_limits` must stay `0/0`).
- **No helper-mechanism masking**: Could a liveness property pass even if the primary wakeup/drain code were deleted? Verify composite `WF_vars` fairness does not bundle unrelated spontaneous fault actions (audit any `[info]` fault-fairness notices printed by `gate.go`).
- **`Allow*`-aware coverage & transitive stutter**: Verify every enabled action hits `total > 0` across enabled configs (no dead actions), non-terminal actions with `distinct == 0` are not pure `UNCHANGED` stutters (only recognized terminal stutter names `TerminalStutter`, `TerminatedStutter`, `QuiescentStutter`, `StutterTerminal` are exempt), and every `escape_hatches` constant has an all-off `no_escape` config.

## 6. Declarative Mutation Probes & Exemption Ledger

- **Zero `Bug*` toggles in protocol-tier `.tla`**: All 7 specs are `protocol` tier; fault verification lives in isolated temp-dir `mutation_probes` inside `docs/tla/manifest.json` (81 probes).
- **Non-vacuous probes**: Confirm each probe mutates a real invariant guard, fails TLC **after** the initial state (never `is violated by the initial state`), and has `go_tests` anchored to real Go regression tests verified via AST by `gate.go`.
- **Exemption ledger review**: Inspect `[exemption-ledger]` output from `gate.go audit --strict`; keep all 4 ceilings at `0/0` unless an explicit, documented invariant-protected justification is reviewed.

## 7. Over-Specification & Bilateral Drift Check

Audit symmetrically to prevent turning TLA+ into a fragile line-by-line Go mirror:

- **No hardcoded Go line numbers**: Reject `.go:<line>` or `L123` anchors in protocol-tier `.tla`/`.cfg` and `docs/tla/README.md`; use stable `file.go (Symbol)` anchors.
- **No irrelevant same-lock PC states**: Flag newly added `*_pc` states inside a single mutex with no external I/O, blocking, or crash point.
- **No Go implementation leaks**: Keep data-structure internals, concrete millisecond durations, formatting/logging, and pure algebraic bounds out of `.tla`; verify they are recorded in `manifest.json` `delegated_to_go` and tested in L0/L2/L3/L4.
- **Complexity ratchets**: Run `go run ./scripts/ci/gate.go metrics` and verify specs stay within configured limits without weakening `legacy_overrides`.
