# Lean 4 Bug-Hunting Theorem Patterns & Fake-Green Traps (`Kakera`)

配合 [SKILL.md](../SKILL.md) Phase 2–3 使用。不要从“我想把这个函数搬进 Lean 4”出发，而要从**下面 7 类通用高产定理模板**出发，反问目标代码能否经得起证伪。

> **披露边界**：本清单仅收录通用定理模式、抽象缺陷类型及已闭合的公开规格锚点，禁止记录尚未修复的具体代码漏洞或绕过载荷。

---

## 一、7 大高产证伪定理模板

### 1. 外部参考语义封闭性（Reference-Semantics Alias Closure）
- **适用领域**：POSIX/Windows 文件名净化与路径沙箱边界（如 `specs/lean/PathAlgSanitize.lean`）、跨平台文件系统/符号链接约束、网络地址/环回/来源校验、规则匹配。
- **核心思路**：独立建出目标 OS / 文件系统 / RFC 的**参考操作语义或有效性谓词**（如 `ValidPOSIX` / `ValidWindows`），证明实现侧对所有输入或语义等价别名保持封闭。
- **定理骨架**：
  ```lean
  theorem sanitize_sound :
      ∀ (raw : Name) (limit : Nat),
        1 ≤ limit → ValidTarget limit (implSanitize raw limit)

  theorem guard_closed_under_ref_equiv :
      ∀ (rule : Rule) (raw : String) (canon : CanonTarget),
        refEval raw = some canon →
        ruleMatchesCanon rule canon →
        implGuardMatches rule raw = true
  ```
- **专抓的通用缺陷类型**：
  - 截断后重新暴露尾随点/空格或 DOS 保留名（如 `PathAlgSanitize.lean` 锚定的 `"CON" + spaces + "x"`）；
  - 通用 Unicode 大小写折叠与严格 ASCII 折叠表不一致导致的保留名/域名绕过；
  - 多步规范化顺序错位或相对段/命名空间前缀漏拦。

### 2. Parser-Printer 往返与双层转义保义（Round-Trip & Injection Freedom）
- **适用领域**：二进制/文本编解码（如 `IntervalAlgebra.lean` `MarshalBinary`/`UnmarshalBinary`、`OptionResolve.lean` `FileSelection` 规范文本编解码）、Cookie/netrc/Metalink/M3U8/DASH 解析与净化、敏感信息脱敏。
- **核心思路**：建立独立合法性谓词与目标解析模型，证明编解码无损往返、净化器幂等且无控制字符/敏感字段泄漏。
- **定理骨架**：
  ```lean
  theorem roundtrip :
      ∀ (x : T), Canonical x → decode (encode x) = .ok x

  theorem sanitizer_idempotent :
      ∀ (s : String), implSanitize (implSanitize s) = implSanitize s
  ```
- **专抓的通用缺陷类型**：
  - 解码端未拒绝非规范输入、越界长度或定宽整数溢出（如 `UInt64 > MaxInt64` 截断为负 `Int64`）；
  - 多步净化顺序颠倒导致重组出非法序列或非幂等输出；
  - 非 ASCII / 控制字符 / 多字节 UTF-8 截断破坏目标语法合法性。

### 3. 格与幺半群代数律（Algebraic / Lattice / Monoid Laws）
- **适用领域**：区间集合合并（`IntervalAlgebra.lean` / `core/domain/interval`）、多层配置优先级求解与文件选择归一（`OptionResolve.lean` / `core/domain/option`）、任务 FSM 终态吸收与槽位释放守恒（`TaskFSM.lean` / `core/domain/fsm`）。
- **核心思路**：对 `Normalize` / `Merge` / `Join` / `Compose` / `Resolve` 检验**规范性保持、点集覆盖等价、结合律、幂等性、单调性、非法态封闭性**。
- **定理骨架**：
  ```lean
  theorem normalize_sound :
      ∀ (xs : List IRange),
        Canonical (normalize xs) ∧ (∀ p, InSet p (normalize xs) ↔ InRawSet p xs)

  theorem compose_preserves_validity :
      ∀ (a b : Layer), Valid (compose a b) ↔ Valid a ∧ Valid b
  ```
- **专抓的通用缺陷类型**：
  - 合并相邻/重叠区间遗漏边界等号（`end == start`）导致非规范碎裂或覆盖丢失；
  - 分层配置优先级错序或合并算子静默洗白非法值；
  - 批处理入口与单元素入口初值/顺序不一致。

### 4. 规范编码单射性与抗碰撞（Canonical / Key / Digest / ID Injectivity）
- **适用领域**：规范二进制/文本编码（`IntervalAlgebra.lean` `marshalBinary_injective`、`OptionResolve.lean` `marshalText_injective`）、派生 ID、缓存键、持久化文件名编解码。
- **核心思路**：直接证明编码函数在合法域上单射（静态分析器只检查字段是否被读取，无法发现定界歧义碰撞）。
- **定理骨架**：
  ```lean
  theorem encode_injective :
      ∀ (x y : T), Canonical x → Canonical y → encode x = encode y → x = y
  ```
- **专抓的通用缺陷类型**：
  - 多段变长字符串以普通分隔符拼接、缺少长度前缀或逃逸导致的跨字段碰撞；
  - 省略可选字段存在性标签或域标签导致的编码空间混叠。

### 5. 多阶段事务与结构不变量（Structural Integrity & Ordering）
- **适用领域**：多文件任务选择映射、分段位图投影、存在路径别名的目录/文件重写、增量状态转换。
- **核心思路**：对任意规模输入与多阶段管线（清洗 → 截断 → 重验 → 回退），证明全过程保持结构完整性、无悬空引用与不丢数据。
- **专抓的通用缺陷类型**：
  - 后置阶段破坏前置阶段已建立的不变量（如截断破坏保留名或尾随字符校验）；
  - 冲突回退路径忽略路径别名同一性导致误删或覆盖。

### 6. 定宽机器整数、字节偏移与资源终止性（Bounded Arithmetic & Termination）
- **适用领域**：区间编解码定宽边界（`IntervalAlgebra.lean` `Int64`/`UInt64`）、位图投影向上取整与倍增循环（`ceilDivPositive`、`pieceLen <<= 1`）、UTF-8 字节截断与分块边界。
- **核心思路**：使用定宽整型建模算术边界，严格证明无溢出回绕、切片偏移合法、所有循环具有严格递减终止测度。
- **定理骨架**：
  ```lean
  theorem prefix_overflow_witness :
      ∃ raw : UInt64, raw.toNat > maxInt64Nat ∧ (raw.toInt64 < 0)

  theorem select_piece_len_bounds :
      ∀ (total : Nat), total > 0 →
        let pl := selectPieceLen total
        pl ≥ defaultPieceLen ∧ ceilDivPos total pl ≤ maxBitfieldPieces
  ```
- **专抓的通用缺陷类型**：
  - 无符号整数转有符号整数（`uint64 -> int64`）缺少 `> math.MaxInt64` 守卫导致负区间绕过 `end > start`；
  - 向上取整 `(a + b - 1) / b` 在 `MaxInt64` 附近发生有符号溢出；
  - 倍增循环或按字节截断切碎多字节 UTF-8 或在极端输入下不终止。

### 7. 补齐 TLA+ 有界盲区的无界归纳（Unbounded-N Induction）
- **适用领域**：`docs/tla/manifest.json` 中显式列为 `delegated_to_go` 或 `out_of_scope` 的纯算法与无界结构核。
- **核心思路**：将 TLC 有限小常量提升为对任意 `N : Nat` 与任意字节/列表结构的归纳证明。

---

## 二、常见假绿与低效陷阱（Anti-Pattern Checklist）

在进入 Phase 3/5 前逐条自查，避免做出“全绿但抓不出任何真 bug”的形式化模型：

| 陷阱编号 | 假绿 / 返工反模式 | 正确做法 |
|---|---|---|
| **TRAP-01** | **用 `Nat` 建模 `int` / `int64` / `uint64`** | 涉及长度、偏移、编解码与扩容边界时，必须使用 `Int64`/`UInt64` 或显式位宽溢出演算。 |
| **TRAP-02** | **把 UTF-8 字符串简化为 ASCII 字符数** | 涉及按字节截断或大小写折叠的函数，必须显式建模 `utf8ByteLen` 与严格 ASCII 折叠。 |
| **TRAP-03** | **同义复述型规约（RHS 抄 LHS）** | 规约右侧必须来自独立参考语义（OS/RFC/集合与代数公理），禁止把 Go `if/else` 换种写法抄一遍。 |
| **TRAP-04** | **为消 `sorry` 悄悄加强前提** | 每次想加新前提 `h` 时，先查 Go 是否在**所有**入口强制了 `h`；若没有，这正是真 bug，禁止加前提掩盖！ |
| **TRAP-05** | **忽略跨阶段耦合，只孤立证单函数** | 高危缺陷常藏在两步组合缝隙（如“清洗 → 截断 → 重验”、“编码 → 解码”），建模必须覆盖完整组合管线。 |
| **TRAP-06** | **用 Lean 4 重造 `docs/tla/` 并发模型** | 锁/channel 交错与时序活性归 L1 TLA+/TLC；Lean 4 专注无界语义、定宽代数与纯算法核。 |
| **TRAP-07** | **纯纸面反例不回 Go 核实** | 任何 Lean 4 反例必须回到 Go 生产源码核验全链路并写出红灯单测，避免误报上游已拦状态。 |
| **TRAP-08** | **残留 `sorry` / 自定义 `axiom` / 漏 `#print axioms`** | 运行 `go run ./scripts/ci/verify.go --stage=lean --require-lean`，确认仅使用标准公理 `{propext, Classical.choice, Quot.sound}`。 |
