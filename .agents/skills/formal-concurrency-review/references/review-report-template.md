# Review Verdict & Evidence Template (`Kakera`)

Use this concise template for the final output of `formal-concurrency-review`.
Omit sections that truly do not apply (e.g., TLA+ fidelity on a Go-only change
with zero mapped modules), and **never** report a command as passed unless you
actually ran it.

```markdown
## Verdict: <APPROVE | REQUEST_CHANGES | BLOCK>

### 1. Entry-Ticket Machine Gate (without setting GOWORK=off externally)
- `go run ./scripts/ci/verify.go --self-test`: <PASS | FAIL | NOT RUN>
- `go run ./scripts/ci/verify.go --stage=gate --strict --diff-base=HEAD`: <PASS | FAIL | NOT RUN>
- `go run ./scripts/ci/gate.go preflight --diff-base=HEAD`: <PASS | FAIL | NOT RUN> (tier: `<...>`, impacted modules: `<...>`)
- `[exemption-ledger]`: <`0/0` across all 4 keys, or list any changed exemptions>
- `go run ./scripts/ci/verify.go --stage=tla --tla-module=<Mod|all> --require-tlc`: <PASS | FAIL | NOT APPLICABLE | NOT RUN>
- `go run ./scripts/ci/verify.go --stage=mutate --tla-module=<Mod|all> --require-tlc`: <PASS | FAIL | NOT APPLICABLE | NOT RUN>
- `go run ./scripts/ci/verify.go --stage=all`: <PASS | FAIL | NOT RUN>
- `go run ./scripts/ci/verify.go --stage=dst --dst-seeds=2000`: <PASS | FAIL | NOT APPLICABLE | NOT RUN>
- `go run ./scripts/ci/verify.go --stage=cross`: <PASS | FAIL | NOT APPLICABLE | NOT RUN>

### 2. Findings (Ordered by Severity)
<!-- For each finding: -->
- **[P0|P1|P2] <Short title>** — `path/to/file:line` (`SymbolName`)
  - **Category**: <TLA+ Fidelity | Telepathy/Pruning | Vacuity/Liveness | Goodhart | Go Bug | Horizontal Miss | Fix-Induced Regression | Lock Order | Platform/Layer>
  - **Why it fails / how it triggers**: <Concrete interleaving, missing call site, or counterexample>
  - **Closure criterion**: <Exact Go/TLA+ change + regression test / `mutation_probes` + command to re-run>

*(If none: "No P0/P1 findings.")*

### 3. Semantic Audit Notes (What Machines Did Not Check)
- **Change classification**: `<Non-Protocol | Refinement-Preserving | Assumption Check | Contract-Changing | Spec Refactor>`
- **Abstraction hygiene (anti-drift)**: <Confirmed no line-by-line over-specification, no `.go:line` refs in protocol specs or `docs/tla/README.md`, `delegated_to_go` intact, `gate.go metrics` clean>
- **Go <-> TLA+ lock-boundary parity**: <Confirmed split / gaps found>
- **Pruning, budgets & Goodhart check**: <Confirmed zero `.cfg` pruning directives, `budget_floors`/`set_size_floors` intact, no silent `.tla` pruning>
- **Horizontal sweep & DI wiring**: <Patterns grepped across `internal/entry/*`, `internal/host/*`, `cmd/kakera/`>
- **Mutation probe & `go_tests` anchor fidelity**: <Confirmed probes mirror real pre-fix guards, non-vacuous, and anchored to real Go tests>
- **Residual / disclosed boundaries**: <Accepted `boundary_gaps` / `refinement_contract.out_of_scope`>

### 4. Follow-Up Anti-Loop Promotion (Optional)
- <Any repeat bug class recommended for `tools/kakeravet/analyzers/seamguard` (with `targets_exist_test.go` coverage) or `docs/tla/manifest.json` `owned_go_files` / `assumption_sources`>
```
