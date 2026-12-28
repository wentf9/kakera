# Kakera 六层验证体系与形式化抽象分层规范

本文档定义 `Kakera` 中 **L0 无界语义与代数层**、**L1 协议与并发契约层** 与 **L2–L5 Go 工程验证层** 之间的职责边界、变更判定矩阵、反评审死循环规则与执行约定，旨在：

1. **避免逐行翻译 Go 代码**：L0 聚焦无界域代数律、解析边界与定宽算术，L1 聚焦并发交错、锁序与崩溃恢复协议契约；二者均非 Go 源码的逐行镜像。
2. **抑制无意义双边漂移**：让日常等价重构（`Refinement-Preserving`）、调参、日志与测试改动**无需修改形式化规约**，把精力集中在决定安全性、语义封闭性与活性的契约边界上。
3. **防止两类极端**：既防止**欠抽象 / 假绿**（合并影响不变量的解锁或崩溃提交窗口、使用弱化/空洞探针、用无界自然数掩盖定宽整数溢出），也防止**过具体 / 越层建模**（把 Go 行号、同锁串行分支、具体毫秒数或 UI/格式化细节塞进形式化层）。

TLA+ 规约清单与静态门禁位于 [manifest.json](../tla/manifest.json)、[state_contracts.json](../tla/state_contracts.json) 与 [gate.go](../../scripts/ci/gate.go)；统一验证入口位于 [verify.go](../../scripts/ci/verify.go)；自定义静态分析器位于 [tools/kakeravet](../../tools/kakeravet/cmd/kakeravet/main.go)。

> **治理约定**：本仓库**不设置客户端 `.githooks/`**，质量门禁统一通过 [AGENTS.md](../../AGENTS.md)、`scripts/ci/verify.go` 及 `.github/workflows/` CI/Release 工作流保障。

---

## 1. 六层验证职责矩阵（L0–L5）

`Kakera` 采用**六层互补**验证体系；每一层只解决自己最擅长的问题，禁止越层重复建模或把下层能低成本机械验证的细节塞进形式化层。

```mermaid
flowchart TD
    Change["Go 生产代码或规约变更"] --> Classify{"变更判定：触及哪类契约？"}
    Classify -->|"实现等价 (Refinement-Preserving)"| GoLayers["无需修改 .lean / .tla；由 Go 层验证守护"]
    Classify -->|"无界语义/代数/解析边界/定宽算术"| L0["L0: Lean 4 无界语义与代数层"]
    Classify -->|"协议/并发/锁序/崩溃恢复契约"| L1["L1: TLA+ 协议与并发契约层"]
    Classify -->|"底层原语假设变更"| CheckAssump{"底层假设是否仍成立？"}
    CheckAssump -->|"成立"| GoLayers
    CheckAssump -->|"变化/放宽"| Formal["同步更新受影响的 L0 / L1 规约或登记 boundary_gaps"]

    L0 -->|"全称证明 + 修前反例见证"| L2["L2: kakeravet + golangci-lint + 仓库卫生"]
    L1 -->|"有界安全/活性/无死锁 + 变异探针 + AST 契约"| L2
    Formal --> L2
    GoLayers --> L2
    L2 -->|"依赖矩阵/接缝防绕过/零隐式/代码预算"| L3["L3: Go 单测 + synctest + goleak + TCK + Fuzz"]
    L3 -->|"竞态/虚拟时钟/跨面契约/双实现一致性"| L4["L4: DST 确定性仿真测试"]
    L4 -->|"多组件随机故障注入 + 确定性重放"| L5["L5: 进程/浏览器 E2E + 跨平台 + 发布验证"]
```

| 层级 | 层名（EN / ZH） | `Kakera` 载体 | 擅长验证的问题（Owns） | 明确不负责的问题（Non-Responsibilities） | 验证入口（严禁外部设 `GOWORK=off`） | 典型耗时与执行策略 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **L0** | **Unbounded Semantics & Algebra**<br>无界语义与代数层 | [specs/lean/README.md](../../specs/lean/README.md)（[IntervalAlgebra.lean](../../specs/lean/IntervalAlgebra.lean)、[OptionResolve.lean](../../specs/lean/OptionResolve.lean)、[PathAlgConflict.lean](../../specs/lean/PathAlgConflict.lean)、[PathAlgMultiFile.lean](../../specs/lean/PathAlgMultiFile.lean)、[PathAlgSanitize.lean](../../specs/lean/PathAlgSanitize.lean)、[RangeStealMirror.lean](../../specs/lean/RangeStealMirror.lean)、[RangeStealSlice.lean](../../specs/lean/RangeStealSlice.lean)、[TaskFSM.lean](../../specs/lean/TaskFSM.lean)；纯 Lean 4 stdlib，零 Mathlib，单文件 `<= 400` 行，零 `sorry`，零自定义 `axiom`，强制 `#print axioms`） | 无限输入域全称量化（`∀`）、区间集合归一与二进制编解码单射/定宽 `Int64` 溢出边界、POSIX/Windows 文件名净化与截断后保留名重验、冲突命名非自碰撞/跨尝试单射与点前缀 `PartSuffix` Windows 封闭性、多文件/多轨道 `Targets ∩ Parts ∩ DirPrefixes = ∅` 与 Finalizer 顺序/拓扑保真、4 层任务选项优先级格（`task > category > domain > global`）、三态 `Patch[T]` 代数、`SeedTime`/`ProxyOverride` 与 0-based `FileSelection` 规范文本编解码、RangeSteal 定宽 `Int64` 分片/确认/退避/HTTP `Content-Range` 边界与无界区间划分守恒/镜像池探测对称性、任务 FSM 终态吸收与无界轨迹槽位释放守恒、修复前反例见证（counterexample witness）与修复后全称证明 | 跨 goroutine 交错与时序活性（L1）、真实锁/定时器（L3/L4）、逐行 Go→Lean 翻译、WebUI/CLI/协议 IO、密码学原语与 OS syscall | 现行：`go run ./scripts/ci/verify.go --stage=lean --require-lean`；`--layer=L0 --require-lean` | 数秒（纯 stdlib）；改 L0 域本地与 PR CI 必跑，Nightly CI 必跑 |
| **L1** | **Protocol & Concurrency Contract**<br>协议与并发契约层 | `docs/tla/*.{tla,cfg}`（7 个协议规约）、[manifest.json](../tla/manifest.json)（AST `contract_surface_sha256`、`invariants`、声明式 `mutation_probes`、`refinement_contract`、`delegated_to_go`、`budget_floors`/`set_size_floors`、`exemption_limits`、`legacy_overrides`）、[state_contracts.json](../tla/state_contracts.json)（核心并发 struct 状态字段对称性）、[gate.go](../../scripts/ci/gate.go)（含 `scripts/ci/internal/{tlacov,tlaaudit}`） | 有界状态空间内跨协程交错、两阶段崩溃提交与恢复、代际栅栏、无死锁、纯 `WF_vars` 活性、隔离临时目录变异探针（拒绝初始态空洞违规）、Fail-Closed TLC 覆盖率与传递纯停滞 DFS、`.cfg` 裁剪指令禁止与预算收缩护栏（`TLA-11`）、`TypeOK` 遮蔽检测（`TLA-06`）、零上限豁免账本（`TLA-12`）、AST 契约面漂移与状态字段轴对称性、分层影响分析（`preflight`）与复杂度棘轮（`metrics`） | 无限字符串/字节代数（L0）、具体毫秒超时数值（L3）、HTTP/RPC 文本格式、Go 源码行号（协议阶与 `docs/tla/README.md` 已禁止）、同锁串行逐行分支 | 现行：`go run ./scripts/ci/verify.go --stage=gate --strict [--diff-base=HEAD]`；`--stage=tla [--require-tlc]`；`--stage=mutate [--require-tlc]`；`--layer=L1 [--require-tlc]`；`go run ./scripts/ci/gate.go preflight --diff-base=HEAD`；`go run ./scripts/ci/gate.go metrics` | 静态 `gate` / `preflight` / `metrics`: `< 1s`（每次本地与 CI 必跑）；`tla`/`mutate`: 数十秒至数分钟（改协议契约按 `--tla-module` 跑，Nightly 全量） |
| **L2** | **Static Invariants & Hygiene**<br>静态不变量与仓库卫生层 | [tools/kakeravet](../../tools/kakeravet/cmd/kakeravet/main.go)（9 个 `go/analysis` 分析器）、[.golangci.yml](../../.golangci.yml) v2（12 linters + `gofmt`）、[verify.go](../../scripts/ci/verify.go) 前置自检与跨文件一致性检查（`scripts/ci/internal/parity`） | 3 模块六边形依赖矩阵（Fail-Closed 包注册）、零 CGO、架构接缝防绕过（`seamguard`）、零 `init()`/可变包级 `var`/隐式逃逸、OS 与 `secret.Box` 边界、封闭和类型与枚举 fail-closed 穷尽、单文件 `<= 800` 有效行、生产与 `synctest` 零 `time.Sleep`、无 `replace` 指令、Go 版本对齐、3 模块 `go mod verify` 与文档/Makefile/NFR 上限一致性 | 多步动态并发交错（L1）、运行时竞态（L3）、无界代数等价（L0） | 现行：`go run ./scripts/ci/verify.go --self-test`；`--stage=hygiene`；`--stage=kakeravet`；`--layer=L2`（纯静态校验，不跑业务单测，对应 `make vet`） | `self-test`/`hygiene`: `< 1s`；`--layer=L2`: `~10s`；`kakeravet`: `~12s`（每次本地与 PR CI 必跑） |
| **L3** | **Implementation, Timing, Fuzz & Contract Tests**<br>实现、时序、模糊与契约测试层 | `core/**` 与 root `cmd`/`internal`/`test/conformance` 全部 `*_test.go`、`testing/synctest`、`go.uber.org/goleak`、`core/ports/tck`、跨面契约测试（统一跨面配置契约（`config_surface_contract_test.go`）、WebUI 内嵌资产与契约、RPC/Option/Directive 契约）、`Fuzz*` 与 `Benchmark*` | 真实竞态（`-race -shuffle=on -count=1`）、虚拟时钟精确超时与退避（`synctest`）、goroutine 零泄漏（`goleak`）、L0/L1 `go_tests` 回归锚定、sim 与真实 host 适配器 TCK 契约等价、Fuzz 压测与 Benchmark 防腐烂 | 穷举所有异步交错（L1）、无限输入域全称证明（L0）、真实外部进程/浏览器边界（L5） | 现行：`go run ./scripts/ci/verify.go --stage=core [--pkg=...]`；`--stage=root [--pkg=...] [--require-node]`；`--stage=all`；`--stage=fuzz [--fuzz-time=3s]`；`--stage=bench`；`--layer=L3` | `core`: `~5s`；`root`: `~21s`（每次本地与 PR CI 必跑）；`fuzz`/`bench` 在 CI 与深度验证执行 |
| **L4** | **Deterministic Simulation Testing (DST)**<br>确定性仿真与组合层 | `core/internal/sim`（内存 FS/崩溃模拟/Fetcher/Sink/Repo/Clock）及 `TestDST_*` 套件（含 `TestDST_TranscriptReplayDeterminism`） | 多组件集成（WorkStealing、CrashRecovery、Backpressure、FinalizerCrossVolume、SchedulerShutdown）在千/万级随机种子下的长轨迹故障注入与单种子确定性重放（`KAKERA_DST_SEED`） | 穷举反例证明（L1）、真实 OS 内核与浏览器环境（L5） | 现行：`go run ./scripts/ci/verify.go --stage=dst [--dst-seeds=10000]`；`--layer=L4`（`core` 阶段默认跑 64 种子） | 64 种子: `~4.5s`；2,000 种子: `~1–2m`；10,000 种子: `~5m` |
| **L5** | **System, Cross-Platform & Release**<br>系统、跨平台与发布层 | `cmd/kakera/process_e2e*_test.go`（含静态二进制体积/RSS/吞吐 NFR 门禁）、`test/conformance/*_e2e*_test.go`（Chrome CDP 浏览器 E2E）、`--stage=cross`（4 OS `CGO_ENABLED=0`）、[package.go](../../scripts/release/package.go)、[Dockerfile](../../Dockerfile)、[.github/workflows/ci.yml](../../.github/workflows/ci.yml)、[.github/workflows/release.yml](../../.github/workflows/release.yml) | 真实编译二进制启动/信号/热重载/崩溃恢复、AriaNg 与内嵌 WebUI 真浏览器交互、Linux/Darwin/Windows/FreeBSD 交叉编译/vet/lint、9 平台确定性归档与校验和、容器冒烟与供应链校验 | 协议级穷举（L1）或代数级全称证明（L0） | 现行：`go run ./scripts/ci/verify.go --stage=e2e [--require-chrome]`；`--stage=cross`；`--layer=L5`；`--profile=quick\|pr\|ci\|full\|release`；`--plan --diff-base=HEAD [--json]` | `e2e`: `~1m`（单次预编译复用）；`cross`: `~1–2m`；原生多 OS CI 与 Release 按工作流触发 |

---

## 2. 形式化准入与禁止清单

### 2.1 L0 Lean 4 准入与禁止清单（[specs/lean/](../../specs/lean/README.md)）

**必须满足的建模准则：**

- **双边独立建模**：左侧忠实建模 Go 核心算法、多阶段执行顺序与定宽机器整型（`Int64`/`UInt64`）或 UTF-8 字节边界；右侧从独立参考语义或数学公理出发证明目标不变量，禁止同义复述 Go 代码。
- **证伪优先与公理洁净**：每个规约切片保留**修复前缺陷的可执行反例见证引理**（锚定真实 Go 回归测试）与**修复后无 `sorry` 的全称定理**，末尾以 `#print axioms` 审计仅依赖 Lean 标准公理（`propext`、`Classical.choice`、`Quot.sound`），零 `sorryAx`、零自定义 `axiom`。
- **单主题纯标准库轻量化**：零 Mathlib 与外部包依赖，单文件控制在 `<= 400` 行，聚焦高 ROI 的纯算法域（已落地 8 份规约：[IntervalAlgebra.lean](../../specs/lean/IntervalAlgebra.lean) 覆盖 `core/domain/interval` 区间归一/二进制编解码/位图投影，[OptionResolve.lean](../../specs/lean/OptionResolve.lean) 覆盖 `core/domain/option` 4 层任务选项优先级格、三态 `Patch[T]`、`SeedTime`/`ProxyOverride` 与 0-based `FileSelection` 规范编解码，[PathAlgConflict.lean](../../specs/lean/PathAlgConflict.lean) 覆盖 `core/domain/pathalg` 冲突命名非自碰撞/单射性与点前缀 `PartSuffix` Windows 封闭性，[PathAlgMultiFile.lean](../../specs/lean/PathAlgMultiFile.lean) 覆盖多文件/多轨道不交布局、DASH 去重与 Finalizer 顺序/拓扑保真，[PathAlgSanitize.lean](../../specs/lean/PathAlgSanitize.lean) 覆盖 `core/domain/pathalg` POSIX/Windows 文件名净化，[RangeStealMirror.lean](../../specs/lean/RangeStealMirror.lean) 覆盖 `core/internal/rangesteal` 与 `internal/host/engine/http` 镜像池不可变性/定宽退避/探测对称性与 `Content-Range` 溢出/漂移防线，[RangeStealSlice.lean](../../specs/lean/RangeStealSlice.lean) 覆盖 `core/internal/rangesteal` 定宽 `Int64` 分片与确认算术、无界区间划分守恒/窃取终止与断点完成完整性，[TaskFSM.lean](../../specs/lean/TaskFSM.lean) 覆盖 `core/domain/fsm` 终态吸收与槽位释放守恒）。

**禁止进入 Lean 4 的细节：**

- 逐行 Go→Lean 翻译，或引入日志、错误文案、CLI/WebUI/TUI 排版与透传编解码。
- 重复建模 L1 TLA+ 负责的跨 goroutine 锁交错、channel 阻塞唤醒与时序活性。
- 为消除 `sorry` 私加 Go 入口未强制的前置条件，或用无界 `Nat` 掩盖定宽整数溢出边界。

### 2.2 L1 TLA+ 准入与禁止清单（`docs/tla/`）

**必须保留在 TLA+ 的边界（绝不为了压低行数而合并）：**

- **真实解锁 / 异步回调窗口**：释放锁后发起 I/O、channel 通信、session 回调或取消操作，且该窗口对安全性或活性可见的状态转换。
- **两阶段持久化与崩溃恢复点**：如 `.part` 重命名、DB 状态推进、目录 `SyncDir`、跨卷复制清理、断点重启协调（`FinalizerRecovery`、`SchedulerLifecycle`、`DiskPipeline`）。
- **单调代际与线性化围栏**：`gen`、`evicted`、停止屏障、排空互斥、重校验取消与重入隔离。
- **反空洞与强验证护栏**：`Kakera` 全部 7 份规约均为 `protocol` 阶（零 `Bug*` 开关），通过 [manifest.json](../tla/manifest.json) 中隔离临时目录执行的声明式 `mutation_probes` 验证模型与不变量的检错力；禁止 `SF_`、禁止 `CHECK_DEADLOCK FALSE`、禁止逃逸析取、所有 `escape_hatches` 必须存在全关无逃逸规范配置（`no_escape`），并且每条核心不变量均须在 Go 测试中 AST 锚定。

**禁止进入 TLA+ 的细节：**

- **硬编码 Go 行号**：禁止在协议阶 `.tla`/`.cfg` 及 `docs/tla/README.md` 中写入 `.go:<line>` 或 `L123`，统一使用稳定语义锚点（`file.go (Symbol)` 或 `Refinement Mapping` 注释）。
- **同锁串行逐行 PC 拆分**：同一互斥锁内无外部可观察副作用、无阻塞/崩溃点的串行分支应合并为一个原子动作。
- **具体时间数值与数据结构内部细节**：具体毫秒超时/退避由 `testing/synctest` 与 L3 单测守护；纯数据结构与字节编解码归 L0/L3。
- **横向调用点与 API 胶水**：多入口（统一 `httpserver` 网关 / 原生 API v1 / WebUI / CLI / TUI 与可选 Aria2 / qBittorrent / Transmission 兼容插件）的调用约束由 L2 `tools/kakeravet` 与 L3 跨面契约测试守护，不在 TLA+ 中铺开。

---

## 3. 双向变更判定矩阵与反评审死循环规则

修改 Go 代码时，先运行 `go run ./scripts/ci/verify.go --stage=gate --strict --diff-base=HEAD` 与 `go run ./scripts/ci/gate.go preflight --diff-base=HEAD` 检查是否命中 `owned_go_files`、`shared_seam_files`、`assumption_sources`、`contract_surface_sha256` 或 `state_contracts.json`，再按下表判定：

| Go 改动类型 | 分类 | 修改 `.lean` (L0)? | 修改 `.tla` (L1)? | 修改 `manifest.json` / `state_contracts.json`? | 必需动作 |
| :--- | :--- | :---: | :---: | :---: | :--- |
| 重命名符号、拆文件、改注释/日志/错误文案、替换同锁内部实现、调整超时/容量常量 | `Refinement-Preserving` | **否** | **否** | 仅当移动文件、`go_tests` 改名、新增/重命名受监控 struct 字段，或确实触发 `contract_surface_sha256` 变更时审慎更新 | 运行 `verify.go --stage=gate --strict --diff-base=HEAD` + `--stage=all`（含 `synctest`/单测） |
| 修改 `*_test.go`、`internal/entry/*`（WebUI/CLI/TUI/RPC/API）、不触及核心协议契约的普通适配层 | `Non-Protocol` | **否** | **否** | **否** | 运行 `verify.go --stage=root [--pkg=...]`（改 WebUI 资产时同步 `go generate ./internal/entry/webui`） |
| 修改底层原语假设（如 `core/osfs/*`、`internal/host/sys/*`、`internal/host/storage/sqlite/*`） | `Assumption Check` | 通常**否** | 通常**否** | 仅当底层假设放宽或破坏时登记 `boundary_gaps` | 核对底层假设是否仍成立；运行 `--stage=all` + `--stage=cross` + TCK |
| 修改高 ROI 纯算法域语义（`interval` 区间归一/编解码/位图、`option` 优先级格/文件选择、`pathalg` 净化/保留名、`fsm` 终态/槽位转移等） | `Semantic / Algebraic Contract-Changing` | **是** | 仅当同步改变并发/崩溃契约 | 若触及 `contract_surface` 则同步刷新 | 运行 `verify.go --stage=lean --require-lean` + L3 单测与 Fuzz 回归 |
| 修改锁序、解锁/回调窗口、崩溃提交顺序、代际栅栏、停止排空屏障、状态字段对称性 | `Protocol / Concurrency Contract-Changing` | 仅当同步改变无界代数语义 | **是** | **是**（同步更新 `invariants` / `mutation_probes` / `state_contracts.json` 并配 Go 回归测试） | 运行 `--stage=gate --strict --diff-base=HEAD` + `--stage=tla --tla-module=<Mod>` + `--stage=mutate --tla-module=<Mod>` + `--stage=dst` |
| 规约或验证工具重构（`docs/tla/*`、`scripts/ci/*`、`tools/kakeravet/*`） | `Spec / Tooling Refactor` | 按改动文件 | 按改动文件 | 保持零未追踪漂移 | 运行 `--self-test` + `--stage=kakeravet` + `--stage=gate --strict --diff-base=HEAD` + 对应模块 `tla`/`mutate` |

### 反评审死循环铁律（Anti-Review-Loop Gate）

1. **禁止对 `Refinement-Preserving` 变更索要形式化改动**：评审者不得要求纯重构、调参、日志或测试 PR 修改 `.tla`/`.lean`，也不得要求向形式化规约塞入 Go 行号、具体毫秒数或外置实现细节。
2. **禁止 Goodhart 式绕过**：严禁通过合并真实锁/崩溃窗口、删除注释或弱化 `manifest.json`/`state_contracts.json` 规则来消除告警；任何修改 `manifest.json`/`state_contracts.json` 触发的 `[review-flag]` 必须经过显式人工复核。
3. **重复 Bug 类向下沉淀**：在代码审查或形式化验证中发现跨调用点重复出现的缺陷模式时，优先下沉为 L2 `tools/kakeravet`（如 `seamguard`）编译期规则并配齐 L3 回归测试，同时清扫同类调用点。
4. **自动门禁是入场券而非终局**：全绿的 `verify.go`/`gate.go` 是进入代码审查的门槛；人工/同行审查聚焦于：① Go 与规约的语义保真度与抽象边界；② 隐含假设、状态裁剪或豁免项的合理性；③ 跨文件一致性（“改一处不漏一处”）。

---

## 4. `Kakera` 工件映射与现行验证约定

### 4.1 核心工件索引

- **L0（现行）**：[specs/lean/README.md](../../specs/lean/README.md)（[IntervalAlgebra.lean](../../specs/lean/IntervalAlgebra.lean) 锚定 `core/domain/interval/{set,codec,bitfield,errors}.go` 与 `interval_test.go` `ErrRangeOverflow`/`TestProjectBitfield`；[OptionResolve.lean](../../specs/lean/OptionResolve.lean) 锚定 `core/domain/option/{resolve,selection,patch,seed_time,proxy_override}.go`、`core/domain/algebraic/{firstwins,patch}.go` 与 `patch_test.go`/`layer_test.go`/`values_test.go`；[PathAlgConflict.lean](../../specs/lean/PathAlgConflict.lean) 锚定 `core/domain/pathalg/{sanitize,component,errors}.go` 与 `pathalg_test.go`/`fuzz_test.go`；[PathAlgMultiFile.lean](../../specs/lean/PathAlgMultiFile.lean) 锚定 `core/domain/task/{torrent_files,metalink}.go`、`core/internal/scheduler/finalizer.go`、`internal/host/engine/{bt/layout,extproto/recursive,hls/tracks,dash/tracks}.go` 与对应回归测试；[PathAlgSanitize.lean](../../specs/lean/PathAlgSanitize.lean) 锚定 `core/domain/pathalg/{sanitize,component,errors}.go` 与 `pathalg_test.go` `"CON" + 260 spaces + "x"`；[RangeStealMirror.lean](../../specs/lean/RangeStealMirror.lean) 锚定 `core/internal/rangesteal/{mirror,mirror_probe,worker}.go`、`core/ports/httpfetch.go`、`internal/host/engine/http/fetch.go` 与对应回归/Fuzz 测试；[RangeStealSlice.lean](../../specs/lean/RangeStealSlice.lean) 锚定 `core/internal/rangesteal/{slice,actor_handlers,resolve,config}.go` 与对应回归/契约/Fuzz 测试；[TaskFSM.lean](../../specs/lean/TaskFSM.lean) 锚定 `core/domain/fsm/{state,transition,input,effect,event}.go` 与 `fsm_test.go`/`property_test.go`）。
- **L1（现行）**：`docs/tla/` 下 7 份协议规约（`DualActor.tla`、`OperationStream.tla`、`DiskPipeline.tla`、`FinalizerRecovery.tla`、`SchedulerLifecycle.tla`、`RangeSteal.tla`、`BTSessionHandshake.tla`）、[manifest.json](../tla/manifest.json)、[state_contracts.json](../tla/state_contracts.json)、[scripts/ci/gate.go](../../scripts/ci/gate.go)。
- **L2（现行）**：[tools/kakeravet](../../tools/kakeravet/cmd/kakeravet/main.go)（`archbound`、`codebudget`、`failclosed`、`linearlease`、`noimplicit`、`osboundary`、`seamguard`、`secretguard`、`sumexhaust`；其中 `vetutil/pkgclass.go` 对新建仓库包执行 Fail-Closed 注册校验）、[.golangci.yml](../../.golangci.yml)。
- **L3（现行）**：`core/` 与 root 模块全量 `-race -shuffle=on -count=1` 单测、`testing/synctest`、`go.uber.org/goleak`、`core/ports/tck`、跨面契约测试、`Fuzz*` 与 `Benchmark*`。
- **L4（现行）**：`core/internal/sim` 与 `TestDST_*`（含 `TestDST_TranscriptReplayDeterminism`），由 `KAKERA_DST_SEEDS` / `KAKERA_DST_SEED` 控制种子与单种子复现。
- **L5（现行）**：`cmd/kakera/process_e2e*_test.go`、`test/conformance/*_e2e*_test.go`（Chrome CDP，支持 `KAKERA_CHROME_BIN` / `KAKERA_REQUIRE_CHROME`）、`--stage=cross`（4 OS）、[scripts/release/package.go](../../scripts/release/package.go)、[Dockerfile](../../Dockerfile)、[.github/workflows/ci.yml](../../.github/workflows/ci.yml)、[.github/workflows/release.yml](../../.github/workflows/release.yml)、[.github/dependabot.yml](../../.github/dependabot.yml)。

### 4.2 `GOWORK` 隔离与验证命令

始终从仓库根目录运行验证命令，且**严禁在外部设置 `GOWORK=off`**（[verify.go](../../scripts/ci/verify.go) 按阶段自动管理 `GOWORK`：`tools/kakeravet`、`core`、`dst`、`gate`、`tla`、`mutate` 内部强制 `GOWORK=off`；root 与 `e2e` 默认启用 `go.work`）：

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

深度专项阶段、分层/组合入口与报告能力（现行已支持，亦可经由 [Makefile](../../Makefile) 对应目标调用）：

```sh
go run ./scripts/ci/verify.go --stage=kakeravet
go run ./scripts/ci/verify.go --stage=dst --dst-seeds=10000
go run ./scripts/ci/verify.go --stage=cross
go run ./scripts/ci/verify.go --stage=tla --tla-module=all
go run ./scripts/ci/verify.go --stage=mutate --tla-module=all
go run ./scripts/ci/verify.go --layer=L0
go run ./scripts/ci/verify.go --layer=L1
go run ./scripts/ci/verify.go --layer=L2 --json
go run ./scripts/ci/verify.go --profile=pr
go run ./scripts/ci/verify.go --profile=full
go run ./scripts/ci/gate.go preflight --diff-base=HEAD
go run ./scripts/ci/gate.go metrics
```
