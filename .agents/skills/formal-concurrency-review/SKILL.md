---
name: formal-concurrency-review
description: >-
  Adversarial review and pre-review self-audit workflow for Kakera L1 TLA+
  protocol specifications (docs/tla/**, scripts/ci/gate.go) and Go concurrency,
  persistence, or crash-recovery bug fixes. Use when reviewing a PR/diff,
  auditing docs/tla/**, docs/tla/manifest.json, docs/tla/state_contracts.json,
  or mapped Go sources, or preparing concurrency/protocol changes for review to
  prevent multi-round review loops and Goodhart fake-green passes.
  中文触发：TLA+ 并发审查、形式化并发审计、契约漂移审查、反假绿自检。
---

# Formal & Concurrency Review (`Kakera`)

Prevent multi-round review loops on `Kakera`'s 7 protocol-tier TLA+ specs (`docs/tla/*.tla`: `DualActor`, `OperationStream`, `DiskPipeline`, `FinalizerRecovery`, `SchedulerLifecycle`, `RangeSteal`, `BTSessionHandshake`), [manifest.json](../../../docs/tla/manifest.json), [state_contracts.json](../../../docs/tla/state_contracts.json), and concurrent / crash-recovery Go code.

This skill serves **both** modes:
- **Reviewer mode**: audit a diff/PR and emit a single, complete, actionable verdict.
- **Author pre-review mode**: run the exact same checks *before* asking for review.

> **Core Principle**: Passing automated gates is the **entry ticket** to review,
> not proof of correctness. Machines (`scripts/ci/gate.go`, `tools/kakeravet`, TLC)
> verify AST contract-surface hashes, state-field symmetry, coverage, exemption
> ceilings, and known seam rules; **your job is to audit what machines cannot
> verify**: Go-to-TLA+ fidelity, hidden pruning/telepathy, exemption legitimacy,
> horizontal sibling misses, and fix-induced regressions.

## Step 1 — Run the Entry-Ticket Machine Gate

Never spend review bandwidth on mechanical drift that existing Go gates already catch.
Run from the repo root (**never** set `GOWORK=off` externally):

```sh
go run ./scripts/ci/verify.go --self-test
go run ./scripts/ci/verify.go --stage=gate --strict --diff-base=HEAD
go run ./scripts/ci/gate.go preflight --diff-base=HEAD
go run ./scripts/ci/gate.go metrics
```

- If `--stage=gate --strict --diff-base=HEAD` fails (or emits unexpected `[review-flag]` on `manifest.json` / `state_contracts.json`), inspect every failing check and return `BLOCK` if mechanical invariants fail.
- Inspect `gate.go preflight`'s reported impact tier (`tooling > spec > contract > assumption`) and `required_commands`:
  - If any module is impacted at tier `spec` (`.tla`/`.cfg` edited) or `tooling` (`gate.go`, `manifest.json`, `scripts/ci/internal/tla*`), verify real TLC model checking and mutation probes passed:
    ```sh
    go run ./scripts/ci/verify.go --stage=tla --tla-module=<Mod> --require-tlc
    go run ./scripts/ci/verify.go --stage=mutate --tla-module=<Mod> --require-tlc
    # Full 7-module + 81-probe run when tooling/manifest changed:
    # go run ./scripts/ci/verify.go --stage=tla --tla-module=all --require-tlc
    # go run ./scripts/ci/verify.go --stage=mutate --tla-module=all --require-tlc
    ```
  - If modules are impacted only at tier `contract` or `assumption` (Go-only edit), do **not** demand a redundant TLC re-run unless Step 2 determines the edit is `Contract-Changing` or breaks an assumption (requiring a `.tla` update).
- If any Go file changed, require full cross-module verification (including `tools/kakeravet` + `core/` + root `-race -shuffle=on -count=1`):
  ```sh
  go run ./scripts/ci/verify.go --stage=all
  ```
- Confirm zero TLC `Warning:` lines, zero vacuous initial-state mutation violations, zero dead actions or transitive pure-stutter actions, zero silent `.cfg` budget shrinkage, and inspect `[exemption-ledger]` (`audit:allow-no-deadlock=0/0 audit:allow-sf=0/0 audit:allow-typeok-bound=0/0 cov:defensive-unreachable=0/0`).

## Step 2 — Classify the Diff & Inspect Real Code

1. Run `git diff --stat HEAD` (or target `<base>`) and inspect the full diff of every touched `.tla`, `.cfg`, `manifest.json`, `state_contracts.json`, and production `.go` file.
2. **Classify the change along the abstraction boundary** (see [formal-abstraction-layering.md](../../../docs/development/formal-abstraction-layering.md)):
   - `Non-Protocol`: `*_test.go`, `internal/entry/*` glue, unmapped helpers honoring `kakeravet`.
   - `Refinement-Preserving`: symbol renames, file splits, logging/comments, same-lock internal refactors, numeric timeout/capacity tuning preserving contracts.
   - `Assumption Check`: `assumption_sources` changed (`core/osfs/*`, `internal/host/sys/*`, `internal/host/storage/sqlite/*`); verify underlying primitive axioms still hold.
   - `Contract-Changing`: lock order, unlock/callback window, 2-phase crash-commit order, generation fencing, stop-drain barrier, or state-field symmetry changed.
   - **Anti-Review-Loop Rule**: Do **not** demand `.tla` edits on `Refinement-Preserving` Go PRs, and do **not** demand pushing data structures, millisecond constants, or hardcoded `.go:<line>` references into `.tla`.
3. Check whether the diff crosses **layer boundaries**:
   - Modeled core (`owned_go_files` & `contract_surface` in `docs/tla/manifest.json`)
   - Shared seams (`shared_seam_files`) & lower-layer assumptions (`assumption_sources`)
   - State-field symmetry (`docs/tla/state_contracts.json`)
   - Outer DI wiring (`cmd/kakera/`) and multi-surface entry adapters (`internal/entry/{aria2rpc,api,compat,qbittorrent,transmission,cli,tui,webui}`)
4. Check for **Goodhart gaming** in the diff:
   - Did the author silence warnings by merging lock-separated actions into one atomic step, deleting comments, or weakening `manifest.json` / `state_contracts.json`? **Reject.**
   - Did the author introduce `Bug*` toggles into protocol-tier `.tla` files instead of isolated temp-dir declarative `mutation_probes`? **Reject.**
   - Did the author add `.cfg` pruning directives (`SYMMETRY`, `CONSTRAINT`, `ACTION_CONSTRAINT`, `VIEW`) or silent `.tla` guard pruning? **Reject.**
   - Did the author bypass `tools/kakeravet/analyzers/seamguard` (`SG-01`..`SG-07`) via wrapper indirection instead of fixing the underlying invariant? **Reject.**

## Step 3 — Perform the Adversarial Semantic Audit

Read and apply both reference checklists against the actual diff in **one thorough pass** (surface all defect classes together rather than drip-feeding one per round):

1. **TLA+ fidelity & anti-vacuity audit** (whenever `docs/tla/**` or mapped Go files changed):
   - Follow [references/tla-fidelity-checklist.md](./references/tla-fidelity-checklist.md).
   - Verify every Go `Unlock() -> I/O / callback / channel send -> Lock()` and every 2-phase crash-commit step (`.part` rename, DB phase advance, `SyncDir`, cross-volume copy cleanup) is split across distinct TLA+ steps.
   - Verify every new/modified `mutation_probes` entry in `docs/tla/manifest.json` mirrors removing a **real** Go invariant guard, violates the expected property cleanly (non-vacuous), and is anchored via `go_tests` to a real Go regression test that fails when the Go fix is reverted.
   - Audit every `[exemption-ledger]` entry and any `manifest.json` `[review-flag]` change (`budget_floors`, `set_size_floors`, `exemption_limits`, `contract_surface_sha256`, `boundary_gaps`).
2. **Go regression, horizontal sweep & boundary audit** (whenever `.go` files changed):
   - Follow [references/go-regression-checklist.md](./references/go-regression-checklist.md).
   - Run targeted `git grep` sweeps for the fixed pattern across **all** sibling packages (`internal/entry/*`, `internal/host/*`, `cmd/kakera/`).
   - Audit the fix itself for **fix-induced regressions** (conflated read vs mutate/evict helpers, post-close resurrection, callback errors mistaken for lock errors, asymmetric two-sided fixes, calling `cancel()` or callbacks under lock).

## Step 4 — Check Anti-Loop Promotion & Cross-Platform Scope

- **Repeat bug class?** If the same cross-call-site bug pattern recurred (or can recur across sibling packages), promote it into `tools/kakeravet/analyzers/seamguard` (supporting call, call-under-lock, and `RuleKindReturnSymbol` rules, verified against real repo AST via `targets_exist_test.go`) plus an L3 regression test.
- **Cross-platform paths touched?** (`core/osfs/`, `core/domain/pathalg/`, `internal/host/sys/`, `cmd/kakera/`, `scripts/release/`): require `go run ./scripts/ci/verify.go --stage=cross`.
- **Simulation coverage?** If scheduler/finalizer/rangesteal/disk protocols changed, also run `go run ./scripts/ci/verify.go --stage=dst --dst-seeds=2000` (and verify deterministic single-seed replay via `KAKERA_DST_SEED`).

## Step 5 — Emit the Structured Verdict

Format your final output using [references/review-report-template.md](./references/review-report-template.md):

- **`BLOCK`**: Entry-ticket machine gate failed, missing required evidence, or Goodhart gaming detected.
- **`REQUEST_CHANGES`**: Concrete semantic fidelity gap, vacuity/telepathy/pruning defect, Go bug, horizontal miss, or fix-induced regression. Group by severity (`P0`/`P1`/`P2`), cite exact `file:line` and symbols, and state the exact closure criterion.
- **`APPROVE`**: All entry-ticket gates ran and passed (never claim unexecuted commands passed), zero unresolved `P0`/`P1` findings, every `[review-flag]` / exemption justified, and known modeling boundaries honestly documented in `manifest.json` (`refinement_contract`, `delegated_to_go`, `boundary_gaps`).
