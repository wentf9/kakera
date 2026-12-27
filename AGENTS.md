# Kakera

## Verification

Run verification from the repo root **without** setting `GOWORK=off` externally (`scripts/ci/verify.go` manages `GOWORK` per stage):

```sh
go run ./scripts/ci/verify.go --self-test
go run ./scripts/ci/verify.go --stage=hygiene
go run ./scripts/ci/verify.go --stage=all
go run ./scripts/ci/verify.go --stage=core
go run ./scripts/ci/verify.go --stage=root
go run ./scripts/ci/verify.go --stage=gate
go run ./scripts/ci/verify.go --stage=gate --diff-base=HEAD
go run ./scripts/ci/verify.go --stage=gate --strict
go run ./scripts/ci/verify.go --stage=e2e
go run ./scripts/ci/verify.go --stage=lean
go run ./scripts/ci/verify.go --stage=fuzz
go run ./scripts/ci/verify.go --stage=bench
go run ./scripts/ci/verify.go --layer=L2
go run ./scripts/ci/verify.go --profile=quick
go run ./scripts/ci/verify.go --plan --diff-base=HEAD --json
```

## Six-Layer Architecture & Anti-Review-Loop Gate

- Follow the six-layer verification boundaries in [formal-abstraction-layering.md](docs/development/formal-abstraction-layering.md): **L0** unbounded semantics & algebra (Lean 4, `specs/lean/`, `--stage=lean` / `--layer=L0`), **L1** TLA+ protocol/concurrency contracts (`docs/tla/`, `scripts/ci/gate.go`, `--layer=L1`), **L2** static invariants (`tools/kakeravet`, `.golangci.yml`, `--layer=L2`), **L3** Go `-race` / `synctest` / `goleak` / TCK / Fuzz / Bench (`--layer=L3`, `--stage=fuzz`, `--stage=bench`), **L4** deterministic simulation (`core/internal/sim`, `--stage=dst` / `--layer=L4`), and **L5** process/browser E2E & cross-platform builds (`--stage=e2e`, `--stage=cross`, `--layer=L5`).
- Distinguish **refinement-preserving** Go edits (refactors, parameter tuning, logging, comments, tests—do **not** edit `.tla`/`.lean`) from **contract-changing** edits (lock order, unlock/callback windows, crash-commit steps, fencing, state-field symmetry, or algebraic boundaries).
- Never translate Go line-by-line into formal specs, never write hardcoded `.go:<line>` references in protocol-tier TLA+ specs, and never weaken `docs/tla/manifest.json` or `docs/tla/state_contracts.json` to silence warnings or `[review-flag]` alerts.
- Treat green automated gates as the entry ticket to review; promote recurring cross-call-site bug classes into `tools/kakeravet` (`seamguard`) and L3 regression tests.

## Non-Negotiable Safety Rules

- Never run `git push` or force-push.
- Never bypass verification gates or claim unexecuted commands passed.
