# Go Regression, Horizontal Sweep & Boundary Checklist (`Kakera`)

Use this checklist for every Go production/test diff touching concurrency,
locking, lifecycle, recovery, security boundaries, or persistence.

## 1. Horizontal Sweep (Prevent Multi-Round Partial Patches)

Whenever a fix enforces a cross-cutting invariant at one call site, run `git grep`
to verify **every** sibling call site and entry surface handles it identically:

- **Multi-surface entry parity**: Check Aria2 JSON-RPC (`internal/entry/aria2rpc`),
  native REST/SSE API v2 (`internal/entry/api`), qBittorrent/Transmission
  compat layers (`internal/entry/qbittorrent`, `internal/entry/transmission`,
  `internal/entry/compat`), CLI (`internal/entry/cli`), TUI (`internal/entry/tui`),
  and embedded WebUI (`internal/entry/webui`, remembering `go generate ./internal/entry/webui`
  when WebUI assets change).
- **Engine & protocol sibling sweep**: Check `internal/host/engine/{http,bt,hls,dash,extproto}`
  and `core/internal/rangesteal` for consistent cancellation, error mapping,
  redirect/cookie/secret redaction, and disk handle release.
- **State-field symmetry**: Whenever adding or mutating fields on core concurrent
  structs tracked by `docs/tla/state_contracts.json`, verify reset, bootstrap
  recovery, recheck, pause/unpause, and remove paths maintain exact symmetry.
- **Outer DI & config reload wiring**: Sweep `cmd/kakera/` and hot-reload
  config surfaces (YAML / Env / SQLite sparse / SIGHUP / API v2) so every mode
  wires hooks, budgets, and policies consistently.

## 2. Fix-Induced Regressions (Audit the Fix Itself!)

Ask: *"What new bug could this fix itself introduce?"*

- **Shared helper conflation**: Did a helper reuse degraded read semantics for
  a security-critical or destructive operation (`Delete`, `Evict`, `Ban`,
  `Finalize`, `Revoke`), turning it fail-open?
- **Post-`Close()` / post-drain resurrection**: If a fix adds pending counters,
  `WaitGroup.Add()`, or map insertion from a caller not awaited by `Close()` /
  `Shutdown()`, is there a monotonic seal preventing late callers from
  resurrecting work or leaking goroutines (`goleak.VerifyNone`)?
- **Two-phase crash & partial cleanup**: On `.part` rename, cross-volume copy,
  SQLite `UpdateFinalizingPhase`, or `SyncDir` failure, verify orphan files are
  neither silently lost nor mistakenly pruned for another task sharing `DefaultTempDir`.
- **Asymmetric two-sided protocol changes**: If one actor/engine starts
  rejecting a state or phase transition (e.g., `SchedulerLifecycle` vs
  `BTSessionHandshake` `phaseFinalizing`/`waitForFinalized`), verify both sides
  converge without livelock.
- **Panic & `select` randomness**: Ensure `defer` cleanup on callback/hook panic
  releases locks, closes channels, and wakes waiters; after `select` racing data
  vs `done`/`ctx.Done()`, re-check closed state when both cases can be ready.
- **Timeout & virtual-clock discipline**: Never add `time.Sleep` in production
  or `testing/synctest` tests (enforced by `kakeravet/codebudget`); use injected
  clock ports and `testing/synctest` for deterministic timing tests.

## 3. Lock Hygiene & Cross-Package Coupling

- **No cancel / callback / hook / I/O under mutex** unless explicitly part of
  an acyclic lock order (`tools/kakeravet/analyzers/seamguard` enforces `SG-01`..`SG-07`;
  collect callbacks/cancels into a slice under lock and invoke after `Unlock()`).
- **Verify acyclic lock order** across the diff (e.g., `anacrolix/torrent`
  callbacks vs `internal/host/engine/bt` outer locks `updateMu`/`stopMu`/`prioMu`/`configMu`,
  `DiskPipeline` `GlobalBufferBudget` vs writer locks).
- **Cross-package re-entrancy**: When adding a lock around a port/hook/sink
  call, inspect downstream adapters and `core/ports/tck` tests for synchronous
  re-entrant calls back into the locked component.

## 4. Adjacent-Layer, TCK & Platform Assumptions

- **TCK & sim parity**: Verify host adapters (`internal/host/disk`, `internal/host/hook`,
  `internal/host/storage/sqlite`) match `core/internal/sim` fakes via `core/ports/tck`
  suites without weakening TCK assertions.
- **Windows vs POSIX (`core/osfs/`, `core/domain/pathalg/`, `internal/host/sys/`)**:
  Verify DOS reserved names (incl. `CONIN$`/`CONOUT$`/`COM1..9`/`LPT1..9`/superscripts),
  trailing dot/space rules, rename-over-open-handle constraints, and parent-dir
  fsync limitations on Windows/FUSE/exFAT/FAT32.
- **Secret & redaction boundaries**: Confirm `core/domain/secret` (`secret.Box`)
  and `core/domain/redact` invariants hold across logs, errors, and HTTP/RPC
  responses (`kakeravet/secretguard`).
- **Reverse-boundary test coverage**: Confirm tests verify (a) persistent
  failure stays fail-closed, (b) late post-`Close()` callbacks do not resurrect
  state or leak goroutines, and (c) new locks/hooks do not self-deadlock.
