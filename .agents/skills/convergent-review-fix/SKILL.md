---
name: convergent-review-fix
description: >-
  Bounded, convergent workflow for running code/formal review, triaging findings
  with hard stopping criteria, fixing defects in small single-module slices
  within Kakera's 500-line non-test diff budget, running a 5-point per-fix
  self-audit (preventing half-fixes and rework), and closing with delta-only
  re-review. Use when asked to review a branch or PR, address review feedback,
  fix multiple issues from an audit, or stop multi-round review loops
  (especially on Go concurrency, persistence, TLA+, or Lean 4 changes).
  中文触发：收敛式 review、处理 review 意见、防反复 review、分批修复、增量复审、大分支收口。
---

# Convergent Review & Fix Workflow (`Kakera`)

把 review → 修复 → 复审收敛在 **1–2 轮**内，消除三类导致无限循环的根因：
1. 跨多模块巨型提交导致的“半截修复 / 二次返工”；
2. 每轮无界重扫全库历史债与注释/措辞咬文嚼字；
3. 防护门禁/分析规则在修复过程中不断扩张并引入假绿。

> **与 [formal-concurrency-review](../formal-concurrency-review/SKILL.md) 的分工**：
> 本 skill 负责**流程控制**（范围锁定、分级止损、切片粒度、提交前 5 查、收敛判定）；
> 当某个切片涉及 `docs/tla/**`、[manifest.json](../../../docs/tla/manifest.json) 或 [state_contracts.json](../../../docs/tla/state_contracts.json) 映射的 Go 源码时，
> 调用 `formal-concurrency-review` 执行该切片内的 TLA+ 与 Go 并发语义清单，勿在本文重复清单。
> 六层验证边界见 [formal-abstraction-layering.md](../../../docs/development/formal-abstraction-layering.md)。

```text
Phase 1 锁范围 ─▶ Phase 2 分级止损 ─▶ Phase 3 单模块小批修复
                                              │
Phase 6 增量复审/收敛 ◀─ Phase 5 最小诚实验证 ◀─ Phase 4 逐项 5 查
```

## 硬性预算与安全红线（Anti-Loop Invariants）

- **单切片单模块与 500 行非测试预算**：严格遵守 `scripts/ci/gate.go` 策略（`max_modules_per_change = 1`、`max_non_test_lines_per_change = 500`），禁止把多个核心子系统 + 工具链塞进同一个 mega-commit；超出预算时按模块拆成原子切片顺序提交。
- **最多 2 轮复审**：单个切片默认最多经历 `Round 1` + `Round 2`（共 2 轮）；若第 2 轮结束后仍有 `P0/P1`，必须停止自动循环，改为拆分或向用户升级决策。
- **冻结门禁扩张**：业务/并发修复切片中**不得**顺手扩张 `scripts/ci/gate.go` / `scripts/ci/internal/` 静态检查或新增“防假设性恶意绕过”的规则；仅当现有门禁对**真实仓库代码**产生假绿（如 `seamguard` 目标符号漂移）时，作为独立最小项修复。
- **严禁外部设 `GOWORK=off`、严禁 `git push`**：始终从仓库根目录运行 `go run ./scripts/ci/verify.go ...`（由 `verify.go` 按阶段内部管理 `GOWORK`）；绝不执行 `git push` 或强制推送；绝不绕过门禁或虚报未运行命令通过。

---

## Phase 1 — 锁定范围与轮次模式

开始前先明确本次属于哪一种模式，**严禁混用**：

| 模式 | 对比基线 `<base>` | 允许审查的范围 | 允许做出的改动 |
| --- | --- | --- | --- |
| `Round 1`（首次切片审） | `HEAD` / `origin/master` 或切片起点 | 当前切片的 `git diff <base>` 及直接邻接调用链 | 修复本切片引入或直接暴露的 `P0/P1` |
| `Round 2+`（增量复审） | 上一轮修复提交 `<prev_sha>` | **仅限** `<prev_sha>..HEAD` 及该增量直接触及的上下游边界 | 修复上一轮引入的回归、半截修复、漏扫兄弟点 |
| `Debt Audit`（历史债专项） | 显式指定目标包 | 指定目录/模块 | **只输出清单或单开 PR**，不得阻断正在收口的分支 |

先执行规模与差异规划检查（在仓库根目录，不设 `GOWORK=off`）：

```sh
git diff --stat <base>
go run ./scripts/ci/verify.go --plan --diff-base=<base> --json
```

若改动跨越多个受控模块或非测试 Go 改动超过 500 行，先按模块拆成独立切片，或切回 `Round 2+` 锁定到 `<prev_sha>..HEAD`。

---

## Phase 2 — 分级分流（硬停止准则）

每条 review 发现**必须**落入以下 4 个桶之一，按 [triage-and-fix-sheet.md](./references/triage-and-fix-sheet.md) 的模板登记：

| 桶 | 判定标准 | 是否阻断当前合入？ | 处理方式 |
| --- | --- | --- | --- |
| **`Blocker (P0/P1)`** | 真实 Go 正确性/并发/死锁/数据损坏/fail-open 缺陷；使既有 TLA+ 安全/活性/变异探针或 Lean 4 证明失真的模型失真；门禁对**真实代码**的假绿（如错写 `seamguard` 目标符号） | **是** | 纳入本切片修复 |
| **`Deferred — 历史债`** | `<base>` 之前早已存在、且未被本切片 Diff 改动或新暴露的缺陷 | **否**（除非本切片直接触发 P0） | 登记为后续独立 issue/PR |
| **`Deferred — 披露/措辞 (P2)`** | `out_of_scope`、`budget_notes`、注释精确度微调、README 措辞收紧（代码与证明行为未变） | **否** | 记录留档，**禁止因此打回开启新一轮 review** |
| **`Deferred — 门禁加固 (P2)`** | 针对假设性恶意绕过的解析/规则增强（未命中真实代码） | **否** | 默认拒绝在业务修复中顺手加入；确需增强时单开独立任务 |

> **关键规则**：若 `Blocker` 数量为 0，即使 3 个 `Deferred` 桶非空，也必须直接给出 `APPROVE & MERGE`。

---

## Phase 3 — 分批执行修复（单切片）

1. **按模块排队列**：将所有 `Blocker` 按 `Kakera` 模块分组（如 `scheduler`、`rangesteal`、`disk`、`engine/bt`、`engine/hls`、`engine/dash`、`engine/extproto`、`osfs`、`storage/sqlite`、`entry/*`、`tooling`）。每次只激活 **1 个模块切片**。
2. **修一项、清一项**：每修完 **1 条 `Blocker`**，立刻在同一上下文里完成兄弟点清扫与 L3 回归单测，再进入下一条。
3. **跨层接缝顺手登记**：若某条修复源于 `docs/tla/manifest.json` 漏映射的底层依赖（如 `core/osfs/`、`internal/host/sys/`、`internal/host/storage/sqlite/`），仅补充直接相关文件到 `assumption_sources`（勿整目录倾倒）。
4. **真实符号约束**：新增或修改 `tools/kakeravet/analyzers/seamguard` 规则时，**必须**通过 `tools/kakeravet/analyzers/seamguard/targets_exist_test.go` 在真实仓库 AST 上校验 `PkgPath`、`Receiver`、`Method`、字段与 `AllowFuncs` 均真实存在，禁止仅靠 `analysistest` 假类型宣称有效。

---

## Phase 4 — 提交前逐项 5 查（消除半截修复）

在运行最终验证前，对**每一条已修复的 `Blocker`** 逐条核对以下 5 项（填写 [triage-and-fix-sheet.md](./references/triage-and-fix-sheet.md) 中的 5 查表）：

1. **返回值与签名** — 改了函数签名或新增返回值？确认 diff 中无新增静默丢弃：
   ```sh
   git diff -U0 <base> -- '*.go' ':!*_test.go' | grep -E '^\+[^+].*\b_\s*=' || true
   ```
2. **错误全链路** — 改了错误判断、sentinel 或 wrap？从 **产生点 → 中转/重试层 → 最终消费/协议映射层**（Aria2 RPC / API v2 / qBittorrent / Transmission / CLI / WebUI）追到底，确认重试耗尽或解包后不会被误判或吞掉。
3. **兄弟点清零** — 抽了统一 helper 或修了某类模式？对等价语句/同类函数跑 `git grep`，确认同文件、同包、所有协议入口及 `cmd/kakera/` DI 接线**零残留**。
4. **锁边界与清理上下文** — 在锁附近移动了语句？写明与持锁者的 `happens-before`。新增失败清理 / `evict` / `rollback` / `Close` / `Finalize` 路径？
   - 默认假设进入清理时 `ctx` 可能已取消，改用 `context.WithoutCancel(ctx)` + 有界超时；
   - `Close` / 回调 / hook 路径若可能 panic，确认用 `defer` 关闭通道、释放锁并通知所有等待者；
   - 严禁在持锁状态下调用外部回调、`cancel()` 或阻塞 I/O（遵守 `seamguard`）。
5. **形式化对偶与测试真实性** — 改了 `.tla` / `.lean` 守卫、状态或属性？
   - 同步检查对偶项（不变量、无逃逸配置、`mutation_probes`、活性前提、`#print axioms`）；
   - 确认新增/修改的 Go 测试能在**修前代码上真实失败**，且覆盖失败保持 fail-closed 与并发/重复关闭路径。

---

## Phase 5 — 最小诚实验证

按切片实际影响运行对应命令（**不设 `GOWORK=off`；未执行的命令严禁声称通过**）：

- **任何改动（基础卫生 + 门禁）**：
  ```sh
  go run ./scripts/ci/verify.go --self-test
  go run ./scripts/ci/verify.go --stage=hygiene
  go run ./scripts/ci/verify.go --stage=gate --strict --diff-base=HEAD
  ```
- **快速常规改动（本地推荐）**：
  ```sh
  go run ./scripts/ci/verify.go --profile=quick
  ```
- **仅静态 L2 校验（`kakeravet` + `golangci-lint`）**：
  ```sh
  go run ./scripts/ci/verify.go --layer=L2
  ```
- **改了 Go 代码 / `tools/kakeravet`**：
  ```sh
  go run ./scripts/ci/verify.go --stage=all
  ```
- **改了单模块 `.tla` / `.cfg` 或 `mutation_probes`**：
  ```sh
  go run ./scripts/ci/gate.go preflight --diff-base=HEAD
  go run ./scripts/ci/verify.go --stage=tla --tla-module=<Mod> --require-tlc
  go run ./scripts/ci/verify.go --stage=mutate --tla-module=<Mod> --require-tlc
  ```
- **改了 L0 算法域（`core/domain/interval`、`core/domain/pathalg`、`core/domain/option`、`core/domain/algebraic/firstwins.go`、`core/domain/fsm`、`core/domain/task/{torrent_files,metalink}.go`、`core/internal/scheduler/finalizer.go`、`internal/host/engine/{bt/layout,extproto/recursive,hls/tracks,dash/tracks}.go`）或 `specs/lean/`**：
  ```sh
  go run ./scripts/ci/verify.go --stage=lean --require-lean
  ```
- **触及跨平台路径（`core/osfs/`、`core/domain/pathalg/`、`internal/host/sys/`、`cmd/kakera/`、`scripts/release/`）**：
  ```sh
  go run ./scripts/ci/verify.go --stage=cross
  ```
- **返工热点自检**（仅 `Round 2+` 执行）：对比上一轮修复提交的 Go 生产文件重叠度；若重叠率 `> 40%`，必须在总结中说明返因并确认已清光兄弟点：
  ```sh
  comm -12 \
    <(git show --name-only --format="" <prev_sha> | grep -E '\.go$' | grep -v '_test\.go$' | sort) \
    <(git diff --name-only <prev_sha> | grep -E '\.go$' | grep -v '_test\.go$' | sort)
  ```

验证全绿后，按**单切片 1 commit** 的粒度提交，不要把下一个模块的改动混入本次 commit。

---

## Phase 6 — 增量复审与收敛判定

- 复审者**只能**以 `Round 2+` 模式审查 `<prev_sha>..HEAD` 及其直接邻接边界，不得回溯整条历史分支重开全库审计。
- 按以下规则输出最终裁决（使用 [triage-and-fix-sheet.md](./references/triage-and-fix-sheet.md)）：
  - **`APPROVE & MERGE`**：增量中 `0` 条 `P0/P1` `Blocker` 且必需验证全部通过。`Deferred` 清单随附供后续跟进，**不阻断合入**。
  - **`NEXT DELTA ROUND (2/2)`**：增量中仍有 `>= 1` 条 `P0/P1` `Blocker`，且当前为 `Round 1`。仅修复这几条，再做最后一次增量复审。
  - **`STOP & ESCALATE`**：已完成 `Round 2` 仍有未解 `P0/P1` `Blocker`（或单切片返工重叠持续 `> 40%`）。**立刻停止自动循环**，向用户汇报剩余争议项，拆出独立分支或做设计取舍。
