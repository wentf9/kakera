# Lean 4 Formal Falsification Templates (`Kakera`)

配合 [SKILL.md](../SKILL.md) 使用；按当前任务实际执行的阶段裁剪区块，**未执行的命令必须明确写 `NOT RUN`**。

> **披露提示**：在缺陷尚未完成修复与验证闭合前，含具体反例与可利用路径的登记单仅保存在本地工作区或私密追踪中，勿提前提交至公开仓库。

---

## 1. 选点准入卡（Phase 1）

```markdown
### Slice & Admission
- **Topic Slice**: `<short-name>` (e.g. `interval-algebra`, `pathalg-sanitize`, `option-resolve`)
- **Go Scope**: `<list of 1-6 core production files / symbols>`
- **Blind-Spot Class**: `<Infinite Input / Ref Semantics | Algebraic & Lattice Law | TLA+ Unbounded-N / Machine-Width>`
- **Why L1..L5 Miss It**: `<why TLA+/gate.go, kakeravet, unit tests, and DST cannot catch this>`
- **Existing Test Blind Spots Observed**: `<what current *_test.go mocked away or assumed>`
- **Target Lean Spec Budget**: `<= 400 LOC` (`specs/lean/<Topic>.lean`)
```

---

## 2. 证伪战果登记单（Phase 3 & Phase 4）

每条被试证的定理占一行；一旦某条定理卡住或证伪，必须填写反例与 Go 全链路核验结果。

```markdown
### Falsification Ledger
| # | 定理名与核心性质 | 试证结果 (`FALSIFIED` / `STUCK-ASSUMPTION` / `PROVED`) | 最小反例 / 卡住子目标 | Go 真实锚点 (`file (Symbol)`) | 分类 (`Confirmed Bug P0/P1` / `Contract Gap` / `Upstream Precondition`) | Go 红灯单测 (`*_test.go::Test*`) | 兄弟点 `git grep` 清扫 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | `<thm_name>` | `FALSIFIED` | `<minimal input / sequence>` | `<path> (<Symbol>)` | `Confirmed Bug (P0)` | `<test_ref>` (`FAIL` on pre-fix) | `<grep query -> N hits>` |
```

---

## 3. 闭合与防漂移交付报告（Phase 5 & Phase 6）

```markdown
## Outcome: <BUGS_FOUND_ONLY | FIXED_AND_PROVED | ESCALATE_DESIGN_DECISION>

### Lean 4 Artifacts & Axiom Check
- **Spec File**: `specs/lean/<Topic>.lean` (`<LOC>` lines, `<= 400`)
- **Pre-Fix Counterexamples Preserved**: `<list of counterexample lemmas>`
- **Post-Fix Proved Theorems**: `<list of proved theorems>`
- **`#print axioms` Audit**: `<PASS (standard axioms only, 0 sorryAx) | N/A>`

### Verification (without setting GOWORK=off externally)
- `go run ./scripts/ci/verify.go --stage=lean --require-lean`: `<PASS | FAIL | NOT RUN>`
- `go run ./scripts/ci/verify.go --layer=L0 --require-lean --json`: `<PASS | FAIL | NOT RUN>`
- `go run ./scripts/ci/verify.go --self-test`: `<PASS | FAIL | NOT RUN>`
- `go run ./scripts/ci/verify.go --stage=hygiene`: `<PASS | FAIL | NOT RUN>`
- `go run ./scripts/ci/verify.go --stage=gate --strict --diff-base=HEAD`: `<PASS | FAIL | NOT RUN>`
- `go run ./scripts/ci/verify.go --stage=core --pkg=<pkg>`: `<PASS | FAIL | NOT RUN | N/A>`
- `go run ./scripts/ci/verify.go --stage=fuzz --fuzz-time=3s`: `<PASS | FAIL | NOT RUN | N/A>`

### Anti-Drift & Promotion
- **Differential / Fuzz Bridge Added**: `<path/to/fuzz_test.go | Existing | Deferred>`
- **`tools/kakeravet` (`seamguard`) Promotion Candidate**: `<Yes (rule idea) | No>`
- **Follow-Up / Next Slice**: `<next module or handoff to convergent-review-fix>`
```
