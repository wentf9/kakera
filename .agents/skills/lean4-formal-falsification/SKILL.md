---
name: lean4-formal-falsification
description: >-
  Bug-hunting formal verification workflow using pure-stdlib Lean 4 as Kakera's
  L0 unbounded semantic and algebraic falsification layer complementary to
  L1-L5 (TLA+/gate.go, kakeravet/golangci-lint, race/synctest/goleak/TCK/fuzz,
  DST, and E2E/cross). Use when identifying high-ROI targets for Lean 4 formal
  proofs, designing minimal faithful models and falsification theorems to
  uncover deep bugs missed by ordinary audits/tests, extracting concrete Go
  counterexamples, or closing proved fixes in specs/lean/.
  中文触发：Lean 4 形式化找 bug、形式化证伪、Lean 4 选点与建模、代数律/语义等价证明、补齐 TLA+ 有界盲区。
---

# Lean 4 Formal Falsification Workflow (`Kakera`)

用纯标准库 Lean 4 做**证伪驱动（falsification-first）的深层找 bug**，而不是逐行把 Go 翻译成 Lean 4，也不是为了“证明代码没 bug”而软化命题。

> **核心信条**：证明**卡住的子目标（stuck subgoal）或被证伪的反例**才是首要产出。
> 每一个无法在不加私货前提下闭合的证明目标，要么对应一个普通审计和单测抓不到的真实 Go 缺陷，要么暴露了一条未文档化、未强制执行的安全/领域假设。

## 在 `Kakera` 六层验证体系中的职责边界

遵循 [formal-abstraction-layering.md](../../../docs/development/formal-abstraction-layering.md)、[specs/lean/README.md](../../../specs/lean/README.md) 与 [docs/tla/manifest.json](../../../docs/tla/manifest.json)，Lean 4 位于六层体系的 **`L0` 无界语义与代数层**，与 `L1..L5` 严格互补：

- **L1 TLA+ / `gate.go` / TLC（`docs/tla/`）**：负责有限界下的跨协程交错、锁序、两阶段崩溃提交点与时序活性；**不**用 Lean 4 重做已有 7 份 TLA+ 并发交错模型。
- **L2 `tools/kakeravet` + `.golangci.yml`**：负责静态依赖矩阵、架构接缝（`seamguard`）与代码预算；无法校验二进制编解码单射性、区间规范等价性、优先级格律或全称字符串净化安全性。
- **L0 Lean 4（`specs/lean/`）**：专攻上述层次的结构性盲区——无限字符串/字节/区间域上的全称量化（`∀`）、定宽整型溢出边界、代数/格不变量与无界轨迹守恒，现已落地 6 份高 ROI 规约：
  - `specs/lean/IntervalAlgebra.lean`（锚定 `core/domain/interval/{set,codec,bitfield,errors}.go` 与 `interval_test.go` `ErrRangeOverflow` / `TestProjectBitfield`）
  - `specs/lean/OptionResolve.lean`（锚定 `core/domain/option/{resolve,selection}.go`、`core/domain/algebraic/firstwins.go` 与 `layer_test.go` `TestResolveSixLayerOrderAndExplicitZero` / `values_test.go` `TestParseFileSelection`）
  - `specs/lean/PathAlgConflict.lean`（锚定 `core/domain/pathalg/{sanitize,component,errors}.go` 与 `pathalg_test.go` `TestResolveConflictNameWithMaxBytesFor_NoSelfCollisionAndInjectivity` / `TestValidatePartSuffixFor` / `fuzz_test.go` `FuzzValidateAndSanitizePOSIX` / `FuzzValidateAndSanitizeWindows`）
  - `specs/lean/PathAlgMultiFile.lean`（锚定 `core/domain/task/{torrent_files,metalink}.go`、`core/internal/scheduler/finalizer.go`、`internal/host/engine/{bt/layout,extproto/recursive,hls/tracks,dash/tracks}.go` 与多文件/多轨道/Finalizer 隔离回归测试）
  - `specs/lean/PathAlgSanitize.lean`（锚定 `core/domain/pathalg/{sanitize,component,errors}.go` 与 `pathalg_test.go` `"CON" + 260 spaces + "x"`）
  - `specs/lean/TaskFSM.lean`（锚定 `core/domain/fsm/{state,transition,input,effect,event}.go` 与 `fsm_test.go` `TestTransitionTableExhaustive` / `TestGoldenEffectSequences` / `property_test.go`）
- **与兄弟 skill 的协作**：
  - 本 skill 负责**选点 → 精简双边建模 → 证伪提取反例 → Go 复现锚定 → 补证防漂移**。
  - 当进入多条缺陷的 Go 修复与收口阶段，交由 [convergent-review-fix](../convergent-review-fix/SKILL.md) 控制单模块切片与逐项 5 查；若修复触及 `docs/tla/manifest.json` 映射路径，叠加 [formal-concurrency-review](../formal-concurrency-review/SKILL.md)。

```text
Phase 1 选点准入 ─▶ Phase 2 双边精简建模 ─▶ Phase 3 对抗试证/提反例
                                                     │
Phase 6 诚实验证 ◀─ Phase 5 修复/补证/防漂移 ◀─ Phase 4 Go 复核与失败锚定
```

## 硬性预算（Anti-Translation & Anti-Goodhart Invariants）

- **单切片纯标准库轻量化**：零 Mathlib、零外部依赖，单份 `specs/lean/*.lean` 控制在 **`<= 400` 行**（绝不写通用 Go→Lean 翻译器）。
- **零 `sorry`、零自定义 `axiom`、强制 `#print axioms`**：`scripts/ci/verify.go --stage=lean --require-lean`（`scripts/ci/internal/verifykit/lean.go`）会自动校验 `specs/lean/README.md` 双向同步、源码无 `sorry`/`axiom`、至少包含 `#print axioms` 且输出公理严格限于 `{propext, Classical.choice, Quot.sound}`。
- **禁止为凑绿软化命题**：证明卡住时，**禁止**随手给定理加上“Go 实际并未校验的前置条件”或放宽结论来消掉 `sorry`；必须先核查 `¬H` 是否是真实可达输入。
- **禁止“抄 Go 当规约”**：定理右侧的参考语义/数学性质必须**独立于 Go 实现**写出（如 `Canonical` + `InSet`、`ValidPOSIX` / `ValidWindows`）。
- **绝不信未落地 Go 复核的纯纸面反例**：任何从 Lean 4 提取的反例，报告为真实缺陷前必须回溯 Go 全调用链确认无上游拦截，并用失败单测锚定。
- **公开仓库披露卫生**：在漏洞完成修复与验证闭合前，禁止将未修绕过载荷写入已追踪文档或 skill；仅随修复提交以回归测试与已闭合反例见证留档。

---

## Phase 1 — 选点准入与盲区定位

在写任何 Lean 4 代码前，先用准入矩阵筛掉低收益点位（按 [hunt-report-template.md](./references/hunt-report-template.md) 登记）：

### 必须命中 ≥ 1 类高产盲区（Admission Gate）
1. **无限输入域与外部参考语义对齐**：POSIX/Windows 文件名净化与路径沙箱边界（`core/domain/pathalg`、`core/osfs`）、HTTP/Magnet/Metalink/M3U8/DASH/Cookie/netrc 解析与脱敏边界。
2. **代数律、格、区间集合与单射编码**：区间集合归一与点集等价、定宽 `Int64`/`UInt64` 二进制编解码单射与溢出边界（`core/domain/interval`）、分层配置优先级格与文件选择归一（`core/domain/option`）、任务 FSM 终态吸收与槽位守恒（`core/domain/fsm`）。
3. **补齐 `docs/tla/manifest.json` 显式披露的 TLC 有界盲区与 `delegated_to_go` 纯核**：任意大小位图投影、任意长度分段队列与有界算术终止性。

### 明确排除区（Exclusion Zone — 拒绝立项）
- 重做 `docs/tla/` 已有 7 份 TLA+ 规约覆盖的跨协程锁/channel 交错与时序活性；
- WebUI/CLI/TUI 排版、RPC/API 文本格式胶水与日志输出；
- 密码学原语本身与 OS syscall 底层实现。

---

## Phase 2 — 双边精简建模（Faithful Model + Independent Spec）

打开 [references/theorem-patterns-and-traps.md](./references/theorem-patterns-and-traps.md)，按两条原则建出最小纯 stdlib Lean 4 模型：

1. **左侧（Go 行为模型）—— 忠实保留会出 bug 的边界，裁掉无关噪声**：
   - 忠实保留真实多阶段顺序（如 `pathalg` 截断前清洗 vs 截断后二次重验、预处理与过滤顺序、循环终止条件）。
   - 算术/容量边界**必须**用定宽整型（`Int64`/`UInt64`）或显式位宽转换（如 `UInt64.toInt64`），**严禁**偷偷用无界 `Nat` 掩盖溢出。
   - 字符串/文件名核**必须**区分 UTF-8 字节长度（`utf8ByteLen`）与码点长度、区分严格 ASCII 大小写折叠（`toASCIIUpper`）与通用 Unicode 折叠。
2. **右侧（目标性质 / 参考语义）—— 从领域真理出发独立书写**：
   - 依据 OS/RFC/数学定义写出独立参考谓词（如 `Canonical`、`InSet`、`ValidPOSIX`、`ValidWindows`），对照模板库列出 2–5 条最锋利的定理。

---

## Phase 3 — 对抗试证与反例提取

1. **先证“修前 / 候选 Go 模型”**：用 `decide` / `omega` / `simp` 探路边界构造（空值、定宽极值 `MaxInt64 + 1`、多字节 UTF-8、尾点/尾空格、保留名截断暴露），观察精确卡住的子目标。
2. **把每个卡住的子目标分流到 3 个桶**：
   - **`Confirmed Bug (P0/P1)`**：子目标否定条件在 Go 真实入口可达，违背安全/数据完整性/不 panic 契约。
   - **`Contract / Symmetry Gap (P1/P2)`**：导致兄弟 API 分裂、不幂等或静默洗白非法态。
   - **`Real Upstream Precondition`**：由上游强不变式保证（必须标出具体 Go 校验符号或 `kakeravet` 规则）。
3. **沉淀反例见证**：对每条被证伪的定理，提取最小具体反例并在 Lean 4 中写成可编译的证伪引理（如 `prefix_unmarshal_overflow_corrupts_int64`、`prefix_truncation_exposes_reserved_con`）。

---

## Phase 4 — Go 源码复核与红灯锚定

1. **全链路核验**：顺着真实 Go 代码从 `entry -> validation -> domain/core -> consumer` 走完反例路径，确认没有上游守卫提前拦截（若上游已拦，排查其他兄弟入口是否漏拦）。
2. **写最小 Go 红灯单测**：在对应 `*_test.go` 写下针对该反例的回归测试，并在未修代码上确认红灯失败。
3. **横向兄弟点清扫**：对发现的缺陷模式跑 `git grep` 扫全库同类调用点，一次收齐。

---

## Phase 5 — 修复、补证与防漂移闭合

1. **收敛式修复 Go 代码**：多条缺陷按 [convergent-review-fix](../convergent-review-fix/SKILL.md) 单模块小切片修复并做逐项 5 查；若命中 `docs/tla/manifest.json` 映射路径，叠加 [formal-concurrency-review](../formal-concurrency-review/SKILL.md)。
2. **更新 `specs/lean/*.lean` 并跑通无 `sorry` 证明**：
   - 保留修前反例见证引理 + 补齐修后全称定理（`∀`）；
   - 在文件末尾对每条主定理追加 `#print axioms <thm>`；
   - 同步更新 `specs/lean/README.md` 与 [formal-abstraction-layering.md](../../../docs/development/formal-abstraction-layering.md) L0 索引表。
3. **防漂移桥与规则下沉**：
   - 同步补齐对应包的 Go `Fuzz*` / 属性测试（`--stage=fuzz`），避免后续 Go 重构与 Lean 模型语义漂移；
   - 若缺陷属于可静态拦截的 API 误用类，评估下沉到 `tools/kakeravet/analyzers/seamguard`（配 `targets_exist_test.go`）。

---

## Phase 6 — 诚实验证与交付报告

从仓库根目录运行对应命令（**严禁外部设 `GOWORK=off`；未执行的命令严禁声称通过**）：

```sh
go run ./scripts/ci/verify.go --stage=lean --require-lean
go run ./scripts/ci/verify.go --layer=L0 --require-lean --json
go run ./scripts/ci/verify.go --self-test
go run ./scripts/ci/verify.go --stage=hygiene
go run ./scripts/ci/verify.go --stage=gate --strict --diff-base=HEAD
# 对应 Go 域包单测与 fuzz 回归（示例）：
go run ./scripts/ci/verify.go --stage=core --pkg=./domain/interval/...
go run ./scripts/ci/verify.go --stage=core --pkg=./domain/option/...
go run ./scripts/ci/verify.go --stage=core --pkg=./domain/pathalg/...
go run ./scripts/ci/verify.go --stage=core --pkg=./domain/fsm/...
go run ./scripts/ci/verify.go --stage=fuzz --fuzz-time=3s
```

最终按 [references/hunt-report-template.md](./references/hunt-report-template.md) 输出结构化战果单。
