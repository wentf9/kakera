# Kakera 通用文件自动重定位指南（Auto-Relocate）

> 导航：[用户文档首页](README.md) · [功能介绍](features.md) · [配置参考手册](configuration.md) · [使用指南](usage.md) · **自动重定位指南**

Kakera 内置与 Watch Directory、RSS 同级的**通用文件自动重定位子系统（`automation.relocate`）**。当外部文件整理器、网盘同步工具或媒体库管理器（例如 OpenList / AList、Radarr / Sonarr / Lidarr、rclone 包装脚本或自研整理脚本）将已下载完成的文件从暂存目录原样移动到最终存储目录后，Kakera 无需任何额外 sidecar 容器，自动在单进程内发现目标目录、执行密码学完整性验证，并以 **`move_files: false`（零双倍磁盘空间、零文件覆盖风险）** 原子切换任务路径并恢复做种。

---

## 目录

1. [工作原理与五阶段管线](#1-工作原理与五阶段管线)
2. [安全模型与 Fail-Closed 校验机制](#2-安全模型与-fail-closed-校验机制)
   - [无符号链接跟随与沙箱边界](#21-无符号链接跟随与沙箱边界)
   - [密码学 BT Piece SHA-1 校验（`verify_mode`）](#22-密码学-bt-piece-sha-1-校验verify_mode)
   - [稳定等待窗口（`settle_delay`）与唯一性不变式](#23-稳定等待窗口settle_delay与唯一性不变式)
   - [配置权限分级、密钥脱敏与环境变量白名单](#24-配置权限分级密钥脱敏与环境变量白名单)
3. [完整配置与规则 Schema 参考](#3-完整配置与规则-schema-参考)
   - [全局配置项（`automation.relocate.*`）](#31-全局配置项automationrelocate)
   - [单条规则顶层字段（`automation.relocate.rules[]`）](#32-单条规则顶层字段automationrelocaterules)
   - [4 类正交定位器与 `extract_spec` 语法](#33-4-类正交定位器与-extract_spec-语法)
   - [安全模板变量（`{{task.*}}`）](#34-安全模板变量task)
4. [第三方服务配置配方（参考起点）](#4-第三方服务配置配方参考起点)
   - [配方 1：OpenList / AList（含 Unraid / Docker 单容器卷映射）](#41-配方-1openlist--alist含-unraid--docker-单容器卷映射)
   - [配方 2：Radarr / Sonarr / Lidarr](#42-配方-2radarr--sonarr--lidarr)
   - [配方 3：rclone / 共享卷转移日志脚本（`file_json` NDJSON 与 `path_rewrite`）](#43-配方-3rclone--共享卷转移日志脚本file_json-ndjson-与-path_rewrite)
   - [配方 4：自研整理服务 / Webhook（`scope: "task"` POST 与主动推送 Hints）](#44-配方-4自研整理服务--webhookscope-task-post-与主动推送-hints)
5. [规则调试、CLI / WebUI 运维与 Prometheus 指标](#5-规则调试cli--webui-运维与-prometheus-指标)
   - [规则调试工作流（WebUI 规则测试器 & CLI `relocate test`）](#51-规则调试工作流webui-规则测试器--cli-relocate-test)
   - [CLI 全子命令速查](#52-cli-全子命令速查)
   - [Native API v1 端点与鉴权](#53-native-api-v1-端点与鉴权)
   - [Prometheus 监控指标](#54-prometheus-监控指标)
6. [常见问题排查（FAQ）](#6-常见问题排查faq)

---

## 1. 工作原理与五阶段管线

当外部工具把已完成或做种中的下载文件移走后，Kakera 内部事件驱动与周期对账协同工作：

- **零额外容器、零双倍磁盘空间**：`RelocateController` 直接内建于 `kakera serve` 进程，自动重定位阶段固定调用 `MoveLocation(..., move_files=false)`，仅更新任务目录指针并按配置恢复做种，绝不复制或搬运文件本身。
- **三路触发机制**：
  1. **事件驱动防抖**：订阅内核事件流，仅对 `TaskErrored(error_kind="not_found")`、`TaskStateChanged(seeding|completed|paused)` 与 `TaskCompleted` 做非阻塞信号唤醒（绝不阻塞事件流），经 `event_debounce`（默认 `2s`）合并突发事件后立即触发对账。
  2. **周期对账兜底**：按 `poll_interval`（默认 `15s`）定期巡检，并按 `history_retention_days`（默认 `90` 天）每 24 小时自动清理 SQLite `relocate_history` 过期审计记录。
  3. **手动触发与主动推送 Hints**：通过 `POST /kakera/api/v1/relocate/reconcile` 或 `kakera relocate run` 立即执行对账；外部脚本完成搬运后也可直接推送 `hints` 目标目录，实现 O(1) 零轮询重定位。

```mermaid
flowchart LR
    Trigger["触发层: 事件防抖 / 周期 Ticker / 手动与 Push Hints"] --> S1
    S1["Stage 1: 规则筛选 (match)"] --> S2
    S2["Stage 2: 源目录就绪检查 (source_check)"] --> S3
    S3["Stage 3: 定位器链 (hints -> path_rewrite / http_json / file_json / local_scan)"] --> S4
    S4["Stage 4: Fail-Closed 校验 (os.Root Lstat + Size + BT Piece SHA-1 + settle_delay + 唯一性)"] --> S5
    S5["Stage 5: 原子切目录 MoveLocation (move_files=false) + SQLite relocate_history"]
```

### 五阶段执行语义

1. **Stage 1 — 任务筛选（`match`）**：按声明顺序逐条评估已启用规则。每条规则必须至少指定 `source_prefixes`、`categories`、`tags` 之一（禁止无边界全盘规则）。**多规则仲裁原则**：若当前规则产生**唯一**已校验目录，则立即执行并结束该任务本轮评估；若产生 **`>1` 个不同规范目录（歧义）**，则立即 Fail-Closed 记录 `ambiguous` 并中止，绝不交由后续弱规则猜测；仅在 `0` 命中时继续尝试下一条匹配规则。
2. **Stage 2 — 源目录就绪检查（`source_check`）**：默认 `any_missing` 防止任务文件仍完整停留在源目录时被过早切走；任务已进入 `error:not_found`、源目录消失或任意已选文件离开源目录时即进入下一阶段（亦可选 `all_missing` 或 `always`；注意 `always` 会令匹配任务每轮无条件进入定位阶段，慎用）。
3. **Stage 3 — 定位器链与自动降级**：若本次调用携带 `hints`，先在规则允许根目录下 O(1) 校验 `hints`；未命中时按序执行规则内的 `locators`。例如前置 `http_json` 上游服务短暂不可用时，记录告警并自动无缝降级到后置 `local_scan`。同一对账轮次中，降级到相同 `(roots, max_depth, ignore_dirs)` 的多任务会合并为**单次目录树遍历**，大幅降低 NAS 磁盘扫描开销。
4. **Stage 4 — Fail-Closed 校验**：逐一验证沙箱边界、无跟随 `Lstat` 普通文件与精确字节数、密码学 BT Piece SHA-1（或配置的 `verify_mode`）、`settle_delay` 稳定性以及唯一性不变式。
5. **Stage 5 — 原子重定位与去重审计**：调用内核 `MoveLocation`（固定 `move_files: false`，支持 `auto_resume` / `resume` / `dry_run`），将结果持久化写入 SQLite `relocate_history` 表。对持续重复的相同非终态告警（`ambiguous` / `settling` / `error`），控制器在内存中自动降噪去重，避免周期轮询刷爆历史表；状态恢复为 `relocated` 或详情变更时立即落库。

---

## 2. 安全模型与 Fail-Closed 校验机制

### 2.1 无符号链接跟随与沙箱边界

所有候选目录在进入验证前必须同时满足四项硬性约束，违背任一项立即拒绝：

1. 必须是与当前宿主路径风味一致的合法绝对目录，且不含 ASCII 控制字符。
2. **禁止等于任务当前目录**（`same_as_task_dir`），**禁止落入 `match.source_prefixes`**（`within_source_prefixes`）。
3. **严格沙箱根约束**：必须落入对应定位器的允许根目录（`path_rewrite` 的 `allowed_roots` / 默认 `to_prefix`、`http_json`/`file_json` 的 `path_maps[].to` 与 `allowed_roots`、`local_scan` 的 `roots`；Push `hints` 必须落入该规则所有定位器允许根目录的并集内）。即使开启 `strip_file_suffixes: true` 反推父目录，结果也绝不允许越出沙箱根。
4. **无符号链接跟随 `Lstat`**：经 `core/osfs`（`os.Root`）对**每一个已选文件**沿路径逐级执行 `Lstat`，拒绝任何层级的符号链接、重解析点、`ELOOP`、设备文件、FIFO 或目录，并要求文件字节大小与 `file.Length` 精确一致。`file_json` 读取清单文件本身同样通过 `osfs.WithRoot` + 无跟随 `Lstat` 完成，拒绝符号链接和超大文件。

### 2.2 密码学 BT Piece SHA-1 校验（`verify_mode`）

仅比较文件名与字节大小在真实 NAS 场景下存在两类典型隐患：外部搬运工具先通过 `fallocate` / 稀疏文件预分配出与最终大小一致的全零空洞文件，或媒体库中恰好存在同目录结构与同体积的占位/旧文件导致误判或假歧义。Kakera 直接复用种子元数据中的 Piece SHA-1 哈希，经 `osfs` 随机只读句柄（`ReadAt`，64 KiB 复用缓冲、响应取消信号、自动处理 BEP-47 padding 文件）提供四档校验强度：

| `verify_mode` | 行为说明 | 适用场景 |
| :--- | :--- | :--- |
| **`auto`**（默认） | 若为 BT 任务且 `MetaBlob` 可解析出有效 Piece SHA-1，且存在完全被已选文件覆盖的可校验 Piece，则自动执行 **`quick_hash`**；否则（如 HTTP 任务或无完整覆盖 Piece 的极小多文件选区）自动退化为 **`size`** | **推荐绝大多数场景**，兼顾密码学安全性与 O(1) 延迟 |
| **`quick_hash`** | 对**每个已选文件**抽取其**首、尾**可校验 Piece 执行 SHA-1 比对；若任务不存在任何可校验 BT Piece，**Fail-Closed 拒绝**而不退化 | 强制要求内容指纹确认、杜绝 `fallocate` 预分配与同大小误判 |
| **`full_hash`** | 对所有被已选文件完全覆盖的可校验 Piece 执行 100% 全量 SHA-1 校验；无可用 Piece 时 Fail-Closed 拒绝 | 对一致性有极端要求的归档库校验 |
| **`size`** | 仅执行无跟随 `Lstat` 普通文件类型与精确字节大小比对，不读取文件内容 | 极慢远程挂载（如高延迟 FUSE / 云盘挂载）且配合 `settle_delay` |

### 2.3 稳定等待窗口（`settle_delay`）与唯一性不变式

- **稳定等待（`settle_delay`）**：全局默认 `"0s"`（配合 `verify_mode: "auto"` 对 BT 任务已具备首尾 Piece SHA-1 保护）。若目标位于纯大小校验（`verify_mode: "size"`）或非 BT 跨卷拷贝场景，可在全局 `automation.relocate.settle_delay` 或单条规则的 `settle_delay` 中设置非零窗口（如 `"10s"`，范围 `[0s, 10m]`）。命中唯一候选后，控制器会记录所有已选文件的 `(size, mtime)` 快照，仅当连续稳定满 `settle_delay` 才执行切目录，期间记录为 `settling`。
- **唯一性不变式**：
  - `0` 个目录通过校验：静默跳过，等待下一次事件或轮询重试。
  - `1` 个目录通过校验：满足 `settle_delay` 后原子切换。
  - `>1` 个不同规范目录通过校验：标记 `ambiguous` 并立即中止（绝不随机挑选或猜测）。

### 2.4 配置权限分级、密钥脱敏与环境变量白名单

- **`Tier 2 + Privileged + SecretComposite`**：`automation.relocate.rules` 归属 `Tier 2` 应用层，既可写在 `kakera.yaml` 中通过 `SIGHUP` 热重载，也可由已通过 `server.secret`（`Authorization: Bearer`）鉴权的管理员在 WebUI / API / CLI 中在线编辑并持久化到 SQLite `runtime_config`。**未通过有效凭据鉴权时（例如 `server.secret` 为空），修改规则、调用 `/relocate/test` 或在 `/relocate/reconcile` 中传入 `hints` 一律返回 HTTP `403 Forbidden`**。
- **凭据安全保活（`SecretComposite`）**：规则内 `http_json.headers` 的敏感请求头（如 `Authorization`、`X-Api-Key`、`Cookie` 等）在对外 API/WebUI/日志中一律脱敏为 `[REDACTED]`。通过 WebUI 或 `PATCH /kakera/api/v1/config` 编辑其他字段并保留 `[REDACTED]` 占位符提交时，服务端会按规则 `id`、同定位器索引与同 `url` 安全回填原密钥（若改了 `url` 则强制要求重新输入凭据，防止将旧凭据意外发往新主机）。
- **推荐：使用 `header_env` / `query_env` 注入环境变量**：
  - 为避免明文密钥进入 `kakera.yaml` 或 SQLite，推荐在 `http_json` 中使用 `header_env` 或 `query_env`。
  - **强制环境变量白名单**：引用的变量名必须严格匹配 **`^KAKERA_RELOCATE_SECRET_[A-Z0-9_]+$`**（总长度 ≤ 128 字节），例如 `KAKERA_RELOCATE_SECRET_OPENLIST`、`KAKERA_RELOCATE_SECRET_RADARR`。系统拒绝读取白名单前缀之外的任何宿主环境变量，若所需环境变量未设置则 Fail-Closed 报错。
- **HTTP 安全防线**：
  - `url` 仅允许 `http://` 或 `https://`，**禁止内嵌 `user:pass@` 凭据**，禁止在主机段、查询串或片段中写入 `{{...}}` 占位符。
  - `scope: "pass"` 下禁止在 `url`、`query`、`body_json` 中使用 `{{task.*}}`。
  - `allow_redirects` 默认 **`false`**（直接拒绝 HTTP 重定向）；若显式开启 `allow_redirects: true`，最多允许 5 跳，且发生跨源重定向或 HTTPS→HTTP 降级时自动剥离敏感头与全部 `header_env` 注入头。
  - 请求日志与错误信息均经过 `redact.URL` 与密钥清洗，永不泄漏 Token。

---

## 3. 完整配置与规则 Schema 参考

> 启用自动重定位前，须同时开启自动化总开关 `automation.enabled: true` 与子开关 `automation.relocate.enabled: true`。

### 3.1 全局配置项（`automation.relocate.*`）

| YAML 键 | 类型 | 默认值 | 约束 / 范围 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `automation.relocate.enabled` | bool | `false` | `true` \| `false` | `KAKERA_AUTOMATION_RELOCATE_ENABLED` | Tier 2 | 自动重定位子系统开关（须与 `automation.enabled: true` 同开） |
| `automation.relocate.poll_interval` | Duration | `"15s"` | `[1s, 24h]` | `KAKERA_AUTOMATION_RELOCATE_POLL_INTERVAL` | Tier 2 | 周期对账轮询间隔 |
| `automation.relocate.event_debounce` | Duration | `"2s"` | `[0s, 5m]` | `KAKERA_AUTOMATION_RELOCATE_EVENT_DEBOUNCE` | Tier 2 | 内核事件触发对账的防抖合并窗口 |
| `automation.relocate.settle_delay` | Duration | `"0s"` | `[0s, 10m]` | `KAKERA_AUTOMATION_RELOCATE_SETTLE_DELAY` | Tier 2 | 全局候选目录文件稳定等待时长（可被单条规则覆写） |
| `automation.relocate.http_timeout` | Duration | `"15s"` | `[1s, 5m]` | `KAKERA_AUTOMATION_RELOCATE_HTTP_TIMEOUT` | Tier 2 | `http_json` 定位器默认单次请求超时 |
| `automation.relocate.max_response_bytes` | ByteSize | `"4M"` | `(0, 16M]` | `KAKERA_AUTOMATION_RELOCATE_MAX_RESPONSE_BYTES` | Tier 2 | `http_json` 响应体与 `file_json` 文件默认最大读取字节数 |
| `automation.relocate.history_retention_days` | int | `90` | `[1, 3650]` | `KAKERA_AUTOMATION_RELOCATE_HISTORY_RETENTION_DAYS` | Tier 2 | SQLite `relocate_history` 审计历史保留天数 |
| `automation.relocate.rules` | `[]Rule` | `[]` | 最多 `64` 条，规则 `id` 唯一 | — | Tier 2, Privileged, Secret (`SecretComposite`) | 有序重定位规则列表 |

### 3.2 单条规则顶层字段（`automation.relocate.rules[]`）

| 字段 | 类型 | 必填 | 默认值 | 说明 |
| :--- | :--- | :---: | :--- | :--- |
| `id` | string | 是 | — | 规则唯一标识，须匹配 `[a-zA-Z0-9._-]+`（≤64B，不能为 `.` 或 `..`） |
| `enabled` | bool | 否 | `true` | 是否启用该规则 |
| `match` | object | 是 | — | 任务筛选条件（见下表；至少指定 `source_prefixes`、`categories`、`tags` 之一） |
| `source_check` | string | 否 | `"any_missing"` | 源目录就绪检查策略：`any_missing` \| `all_missing` \| `always`（`always` 每轮无条件进入定位，慎用） |
| `verify_mode` | string | 否 | `"auto"` | 内容校验模式：`auto` \| `quick_hash` \| `full_hash` \| `size` |
| `settle_delay` | Duration | 否 | 继承全局 | 单规则稳定等待覆写，范围 `[0s, 10m]` |
| `locators` | `[]Locator` | 是 | — | 有序定位器链（`1..16` 项），支持 `path_rewrite`、`http_json`、`file_json`、`local_scan` |
| `action` | object | 否 | 见下 | 执行动作：`auto_resume`（默认 `true`）、`resume`（默认 `true`）、`dry_run`（默认 `false`） |

**`match` 筛选子对象**：

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `source_prefixes` | `[]string` | `[]` | 绝对目录前缀列表（规范路径段边界比较，`/tmp/aria2` 不会误匹配 `/tmp/aria20`） |
| `protocols` | `[]string` | `["bt"]` | 允许的任务协议：`bt`、`http`、`hls`、`dash`、`ftp`、`sftp`、`webdav`、`s3` |
| `states` | `[]string` | `["seeding", "error:not_found"]` | 封闭状态枚举：`seeding`、`completed`、`paused`、`error:not_found`（禁止匹配活跃下载中任务） |
| `categories` | `[]string` | `[]` | 分类白名单（任一命中即匹配，OR 语义；留空不限） |
| `tags` | `[]string` | `[]` | 标签过滤（任务须同时包含全部指定标签，AND 语义；留空不限） |

### 3.3 4 类正交定位器与 `extract_spec` 语法

#### 1) `path_rewrite`（O(1) 确定性路径改写与模板目录）
至少配置 `from_prefix`+`to_prefix`、`match_regex`、`dirs` 之一：

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `type` | string | 固定 `"path_rewrite"` |
| `from_prefix` / `to_prefix` | string | 确定性绝对目录前缀替换（必须成对配置） |
| `match_regex` / `replace` | string | Go RE2 正则（≤1024B）改写 `task.dir`；`replace` 须配合 `match_regex`，支持 `${1}` 与 `{{task.*}}` |
| `dirs` | `[]string` | 静态或含 `{{task.*}}` 的候选目录模板列表（如 `["/data/{{task.category}}"]`） |
| `allowed_roots` | `[]string` | 沙箱根目录；若设置了 `to_prefix` 且省略此项，默认继承 `[to_prefix]`，否则必填 |

#### 2) `http_json`（声明式通用 HTTP JSON 适配器）

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `type` | string | 固定 `"http_json"` | 定位器类型 |
| `scope` | string | `"pass"` | `"pass"`（每轮请求一次并跨任务缓存响应）或 `"task"`（按就绪任务逐个请求，允许在请求中使用 `{{task.*}}`） |
| `method` | string | `"GET"` | `"GET"` 或 `"POST"` |
| `url` | string | *必填* | `http://` 或 `https://` URL（禁止内嵌 userinfo，禁止在 authority/query/fragment 中写 `{{...}}`；`scope: "task"` 可在路径段写 `{{task.*}}`） |
| `query` | `map[string]string` | `{}` | 查询参数（经 `url.QueryEscape` 编码；`scope: "task"` 时值支持 `{{task.*}}`；不可与 `query_env` 键重叠） |
| `query_env` | `map[string]string` | `{}` | 从 `KAKERA_RELOCATE_SECRET_*` 环境变量注入查询参数（如 `?apikey=...`） |
| `headers` | `map[string]string` | `{}` | 请求头（敏感头自动封装 `secret.Box` 并脱敏为 `[REDACTED]`；不可与 `header_env` 规范头名重叠） |
| `header_env` | `map[string]string` | `{}` | 从 `KAKERA_RELOCATE_SECRET_*` 环境变量注入请求头（推荐优先使用） |
| `body_json` | any | `null` | 仅 `POST` 可用；结构化 JSON 对象/数组，仅在字符串叶节点展开 `{{task.*}}` 并由 `encoding/json/v2` 编码（最大深度 64） |
| `timeout` | Duration | 继承全局 | 单定位器请求超时，范围 `[1s, 5m]` |
| `max_response_bytes` | int64 | 继承全局 | 单定位器响应体上限（**整数 Bytes**，范围 `(0, 16777216]`） |
| `max_requests_per_pass` | int | `50` | `scope: "task"` 单轮最大请求次数上限，范围 `[1, 500]` |
| `allow_redirects` | bool | `false` | 默认拒绝重定向；开启后限 5 跳且跨源/降级剥离敏感头与 `header_env` 头 |
| `extract_spec` | object | *必填* | 通用 JSON 提取规范（见下表） |
| `path_maps` | `[]PathMap` | `[]` | 虚拟路径到本地路径映射 `[{from: "/virtual", to: "/local"}]`（最长虚拟前缀优先，自动将 `to` 加入沙箱根） |
| `allowed_roots` | `[]string` | `[]` | 本地候选路径沙箱根（`path_maps` 为空时必填） |
| `strip_file_suffixes` | bool | `true` | 自动按任务已选文件相对路径逐级剥离文件/子目录后缀反推任务根目录（结果严格受限于沙箱根） |

#### 3) `file_json`（共享卷 JSON / NDJSON 清单与日志定位器）
与 `http_json` 共享同一 `extract_spec` / `path_maps` / `allowed_roots` / `strip_file_suffixes` 提取引擎，且每轮对账内按文件路径缓存一次读取结果：

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `type` | string | 固定 `"file_json"` | 定位器类型 |
| `path` | string | *必填* | 本地绝对文件路径（通过 `osfs.WithRoot` + 无跟随 `Lstat` 有界读取，拒绝符号链接） |
| `format` | string | `"json"` | `"json"`（单 JSON 文档）或 `"ndjson"`（逐行 JSON，如 `.jsonl`） |
| `max_bytes` | int64 | 继承全局 | 文件读取字节上限（**整数 Bytes**，范围 `(0, 16777216]`；读取前整文件检查上限，非尾部 seek，超限报 `ErrFileTooLarge`） |
| `max_lines` | int | `1000` | `ndjson` 模式环形缓冲保留末尾有效 JSON 行数，范围 `[1, 10000]`（坏行跳过并记录诊断警告） |
| `extract_spec` / `path_maps` / `allowed_roots` / `strip_file_suffixes` | 同 `http_json` | 同上 | 复用同一提取、映射与后缀反推管线 |

#### 4) `local_scan`（单轮多任务合并只读目录扫描）

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `type` | string | 固定 `"local_scan"` | 定位器类型 |
| `roots` | `[]string` | *必填* | 至少一个绝对本地扫描根目录（同时作为沙箱根） |
| `max_depth` | int | `6` | 最大递归深度，范围 `[0, 32]` |
| `ignore_dirs` | `[]string` | `[]` | 跳过的目录基名列表（不含 `/` 或 `\`，如 `["@eaDir", ".Recycle.Bin", "#recycle", ".git"]`） |

#### 通用提取引擎 `extract_spec` 字段与轻量 JSON 路径语法

- **JSON 路径语法**（纯 Go 零外部依赖）：
  - `""` 或 `"."`：当前节点本身
  - `a.b.c`：逐层读取对象字段
  - `a.0.b`：访问数组下标（若当前节点是对象则回退读取键 `"0"`）
  - `a[].b`：展开数组并扇出访问每项的 `b`
  - `a.*.b`：通配展开数组全部元素或对象全部键值（按键名排序）

| `extract_spec` 字段 | 类型 | 必填 | 说明 |
| :--- | :--- | :---: | :--- |
| `ok_path` | string | 否 | 可选成功断言 JSON 路径（须与 `ok_equals` 成对设置；缺失或不等立即 Fail-Closed 报错） |
| `ok_equals` | scalar | 条件必填 | `ok_path` 期望匹配的标量（字符串、数字或布尔值） |
| `items_path` | string | 否 | 定位候选条目列表的 JSON 路径（数组展开；单对象/标量自动包装为 1 项；`null`/缺失视为 0 项） |
| `skip_if_non_empty` | `[]string` | 否 | 条目内任意指定路径非空（非空串、`true`、非零数、非空数组/对象）即跳过该条目，如 `["error"]` |
| `require_equals` | `map[string]any` | 否 | 键值过滤器：键为条目内 JSON 路径，值为标量期望（字符串支持 `{{task.*}}`；展开为空时自动不匹配） |
| `ignore_case` | bool | 否 | 是否对 `require_equals` 的字符串比对忽略大小写（默认 `false`） |
| `extract` | `[]Entry` | 是 | 有序提取器列表（至少 1 项），每项含 `path`（必填）、可选 `regex`（RE2，≤1024B）、`template`（默认 `${1}` 或 `${0}`）、`subpath_template`（经 `path.Clean("/"+sub)` 沙箱拼接至 `template` 之下）与 `emit_base_also`（bool，同时产出基路径与拼接路径） |

### 3.4 安全模板变量（`{{task.*}}`）

单次遍历展开（绝不递归二次展开），支持如下 7 个任务变量：

| 变量名 | 说明 |
| :--- | :--- |
| `{{task.id}}` | 16 位小写十六进制 `TaskID` |
| `{{task.name}}` | 任务名称 |
| `{{task.dir}}` | 任务当前目录 |
| `{{task.info_hash}}` | BT InfoHash（小写十六进制；非 BT 任务为空） |
| `{{task.info_hash_upper}}` | BT InfoHash（大写十六进制，适配 Radarr / Sonarr `downloadId`） |
| `{{task.category}}` | 任务分类名（无分类为空） |
| `{{task.protocol}}` | 任务协议（`bt`、`http`、`hls`、`dash`、`ftp`、`sftp`、`webdav`、`s3`） |

---

## 4. 第三方服务配置配方（参考起点）

> 以下第三方配方均为**社区参考起点**（并非内置硬编码官方集成），全部 YAML 与折叠的单条规则 JSON 片段均经严格配置解码器（`KnownFields` / `RejectUnknownMembers`）自动校验。
>
> **推荐上线流**：展开对应配方的**单条规则 JSON**（默认已显式开启 `"dry_run": true`）→ 替换本地路径与服务地址 → 粘贴到 WebUI **规则测试器（Rule Tester）** 或 CLI `kakera relocate test --rule-file` 并配合真实响应样本验证输出 `would_relocate` → 确认无预检告警后再导入配置并关闭 `dry_run`。

### 4.1 配方 1：OpenList / AList（含 Unraid / Docker 单容器卷映射）

当 OpenList / AList 离线下载通过 Aria2 兼容接口提交给 Kakera 后，文件先下载至临时目录（例如 `/tmp/temp/aria2/<uuid>`），下载完成时由 OpenList 自动转移至最终存储（例如 `/data`）。旧版外置桥接进程已彻底移除，现在只需在 Kakera 主配置内启用内置 `automation.relocate`。

#### 方案 1A：极简纯 `local_scan`（通用目录扫描，零 API Token、零网络依赖）

本方案本质上是**厂商无关的通用目录扫描重定位**（不依赖 OpenList 专属 API，仅需替换 `source_prefixes` 与 `roots` 即可用于任意外部文件搬运工具）。如果你的媒体库目录层数不深，最简配置只需开启 `local_scan`：

<!-- relocate-recipe-yaml: openlist-local-scan -->
```yaml
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "15s"
    event_debounce: "2s"
    rules:
      - id: "openlist-local-scan"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: ["/tmp/temp/aria2"]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "local_scan"
            roots: ["/data"]
            max_depth: 6
            ignore_dirs: ["@eaDir", ".Recycle.Bin", "#recycle"]
        action:
          auto_resume: true
          resume: true
```

<details>
<summary>单条规则 JSON（默认 <code>dry_run: true</code>，可直接粘贴至 WebUI 规则测试器 / Raw JSON 导入 / CLI <code>--rule-file</code>）</summary>

<!-- relocate-recipe-json: openlist-local-scan -->
```json
{
  "id": "openlist-local-scan",
  "enabled": true,
  "match": {
    "protocols": ["bt"],
    "states": ["seeding", "error:not_found"],
    "source_prefixes": ["/tmp/temp/aria2"]
  },
  "source_check": "any_missing",
  "verify_mode": "auto",
  "locators": [
    {
      "type": "local_scan",
      "roots": ["/data"],
      "max_depth": 6,
      "ignore_dirs": ["@eaDir", ".Recycle.Bin", "#recycle"]
    }
  ],
  "action": {
    "auto_resume": true,
    "resume": true,
    "dry_run": true
  }
}
```

</details>

#### 方案 1B（推荐生产）：O(1) `http_json` 精准查询 + `local_scan` 自动降级兜底

先通过 OpenList 的 `/api/task/offline_download_transfer/done` 接口 O(1) 提取转移目标并映射路径；若 OpenList 暂时重启、历史记录被清空或上游任务文案变化，自动无缝降级到 `local_scan`：

<!-- relocate-recipe-yaml: openlist-transfer -->
```yaml
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "15s"
    event_debounce: "2s"
    rules:
      - id: "openlist-transfer"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: ["/tmp/temp/aria2"]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "http_json"
            scope: "pass"
            method: "GET"
            url: "http://10.0.0.6:5244/api/task/offline_download_transfer/done"
            header_env:
              Authorization: "KAKERA_RELOCATE_SECRET_OPENLIST"
            extract_spec:
              ok_path: "code"
              ok_equals: 200
              items_path: "data"
              skip_if_non_empty: ["error"]
              extract:
                - path: "destination"
                - path: "dst"
                - path: "name"
                  regex: '.* to \[([^\]]+)\]\((.+)\)$'
                  template: "${1}"
                  subpath_template: "${2}"
                  emit_base_also: true
                - path: "name"
                  regex: '.* to \[(.+)\]$'
                  template: "${1}"
                - path: "name"
                  regex: '.* to (/[^\x00]+)$'
                  template: "${1}"
                - path: "status"
                  regex: '.* to \[([^\]]+)\]\((.+)\)$'
                  template: "${1}"
                  subpath_template: "${2}"
                  emit_base_also: true
            path_maps:
              - from: "/unraid"
                to: "/data"
            strip_file_suffixes: true
          - type: "local_scan"
            roots: ["/data"]
            max_depth: 6
            ignore_dirs: ["@eaDir", ".Recycle.Bin", "#recycle"]
        action:
          auto_resume: true
          resume: true
```

<details>
<summary>单条规则 JSON（默认 <code>dry_run: true</code>，已处理 JSON 正则双反斜杠转义，可直接粘贴至 WebUI 规则测试器 / Raw JSON 导入 / CLI <code>--rule-file</code>）</summary>

<!-- relocate-recipe-json: openlist-transfer -->
```json
{
  "id": "openlist-transfer",
  "enabled": true,
  "match": {
    "protocols": ["bt"],
    "states": ["seeding", "error:not_found"],
    "source_prefixes": ["/tmp/temp/aria2"]
  },
  "source_check": "any_missing",
  "verify_mode": "auto",
  "locators": [
    {
      "type": "http_json",
      "scope": "pass",
      "method": "GET",
      "url": "http://10.0.0.6:5244/api/task/offline_download_transfer/done",
      "header_env": {
        "Authorization": "KAKERA_RELOCATE_SECRET_OPENLIST"
      },
      "extract_spec": {
        "ok_path": "code",
        "ok_equals": 200,
        "items_path": "data",
        "skip_if_non_empty": ["error"],
        "extract": [
          { "path": "destination" },
          { "path": "dst" },
          {
            "path": "name",
            "regex": ".* to \\[([^\\]]+)\\]\\((.+)\\)$",
            "template": "${1}",
            "subpath_template": "${2}",
            "emit_base_also": true
          },
          {
            "path": "name",
            "regex": ".* to \\[(.+)\\]$",
            "template": "${1}"
          },
          {
            "path": "name",
            "regex": ".* to (/[^\\x00]+)$",
            "template": "${1}"
          },
          {
            "path": "status",
            "regex": ".* to \\[([^\\]]+)\\]\\((.+)\\)$",
            "template": "${1}",
            "subpath_template": "${2}",
            "emit_base_also": true
          }
        ]
      },
      "path_maps": [
        { "from": "/unraid", "to": "/data" }
      ],
      "strip_file_suffixes": true
    },
    {
      "type": "local_scan",
      "roots": ["/data"],
      "max_depth": 6,
      "ignore_dirs": ["@eaDir", ".Recycle.Bin", "#recycle"]
    }
  ],
  "action": {
    "auto_resume": true,
    "resume": true,
    "dry_run": true
  }
}
```

</details>

> **OpenList / AList 实操注意事项**：
> - **正则提取脆弱性与兜底**：OpenList / AList 的任务列表 JSON 通常不包含结构化目标路径字段，上方 4 条正则依赖解析英文任务文案（`name` / `status`）；上游版本改动文案、启用非英文文案或路径含特殊括号均可能导致提取失效。**务必保留后置 `local_scan` 兜底**，且上线前先抓取一份真实 `/done` 响应粘贴到 Rule Tester 的「离线样本响应」验证提取结果。
> - **接口路径版本差异**：不同 OpenList / AList 版本或反向代理下，已完成任务端点可能为 `/api/admin/task/offline_download_transfer/done` 而非 `/api/task/offline_download_transfer/done`，请以实际部署版本为准。
> - **Token 格式与时效**：`Authorization` 通常需要管理后台提供的**静态管理员裸 Token（不要加 `Bearer ` 前缀）**；切勿直接复制浏览器登录后抓包得到的临时 JWT（默认 48 小时过期，失效后将持续返回 `401`）。
> - **多挂载点与纯云盘存储**：若 OpenList 挂载了多个本地存储目录，需在 `path_maps` 中逐一补全映射（未命中的虚拟路径会被丢弃为 `unmapped_path`）；目标位于纯远程云盘/对象存储（无本地落盘文件）的任务无法通过本地文件校验。

#### Unraid / Docker 单容器卷映射示例（无需 Sidecar 容器）

由于重定位引擎已内建于 Kakera，你**不再需要部署任何独立桥接容器**。只需在 Kakera 单容器中挂载与 OpenList 一致的临时目录与目标存储目录，并通过环境变量注入 OpenList Token（注意变量名必须以 `KAKERA_RELOCATE_SECRET_` 开头）：

```text
宿主机路径（Unraid 示例）         Kakera 容器内路径
-------------------------------  ---------------------------
/mnt/user/appdata/kakera         /state
/mnt/cache/openlist/temp         /tmp/temp/aria2
/mnt/user/media                  /data
```

```yaml
services:
  kakera:
    image: ghcr.io/wentf9/kakera:latest
    command: ["serve", "--config", "/etc/kakera/kakera.yaml"]
    environment:
      KAKERA_SECRET: "${KAKERA_SECRET}"
      KAKERA_COMPAT_ARIA2_SECRET: "${KAKERA_COMPAT_ARIA2_SECRET}"
      KAKERA_RELOCATE_SECRET_OPENLIST: "${OPENLIST_TOKEN}"
    volumes:
      - /mnt/user/appdata/kakera/kakera.yaml:/etc/kakera/kakera.yaml:ro
      - /mnt/user/appdata/kakera/state:/state
      - /mnt/cache/openlist/temp:/tmp/temp/aria2
      - /mnt/user/media:/data
    restart: unless-stopped
```

> 若 OpenList 对接 Kakera 的 Aria2 兼容插件，请记得在 `kakera.yaml` 中同时开启 `compat.aria2.enabled: true` 并配置独立的 `KAKERA_COMPAT_ARIA2_SECRET`。

---

### 4.2 配方 2：Radarr / Sonarr / Lidarr

> **适用前提（请先核对）**：`automation.relocate` 的 Stage 4 校验器要求目标目录中**每一个已选文件与种子内 `RelPath` 保持 100% 相同的相对路径与精确字节数**。因此本配方**仅适用于「移动导入 + 关闭 `*arr` 自动重命名（Rename Movies / Rename Episodes）+ 保持原文件结构（伴生文件完整或仅勾选主媒体文件）」**的场景。如果开启了文件重命名，或将含 `.nfo` / `Sample/` / 字幕 / 整季包的多文件种子拆散重组，校验器会持续拒绝；此类场景建议使用**同卷硬链做种**（原下载目录文件未被移走，无需重定位）。

在满足上述前提且 Radarr / Sonarr 通过移动导入整理完下载目录中的种子文件后，可通过 `/api/v3/history` 接口用 `downloadId: "{{task.info_hash_upper}}"` O(1) 精准定位已导入路径，并辅以 `local_scan` 兜底：

<!-- relocate-recipe-yaml: radarr-imported -->
```yaml
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "15s"
    event_debounce: "2s"
    rules:
      - id: "radarr-imported"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          categories: ["radarr"]
          source_prefixes: ["/downloads/radarr"]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "http_json"
            scope: "pass"
            method: "GET"
            url: "http://radarr:7878/api/v3/history"
            query:
              pageSize: "50"
              eventType: "3"
              sortKey: "date"
              sortDirection: "descending"
            header_env:
              X-Api-Key: "KAKERA_RELOCATE_SECRET_RADARR"
            extract_spec:
              items_path: "records"
              require_equals:
                eventType: "downloadFolderImported"
                downloadId: "{{task.info_hash_upper}}"
              ignore_case: true
              extract:
                - path: "data.importedPath"
            path_maps:
              - from: "/movies"
                to: "/data/movies"
            strip_file_suffixes: true
          - type: "local_scan"
            roots: ["/data/movies"]
            max_depth: 3
            ignore_dirs: ["@eaDir", ".Recycle.Bin", "#recycle"]
        action:
          auto_resume: true
          resume: true
```

<details>
<summary>单条规则 JSON（默认 <code>dry_run: true</code>，可直接粘贴至 WebUI 规则测试器 / Raw JSON 导入 / CLI <code>--rule-file</code>）</summary>

<!-- relocate-recipe-json: radarr-imported -->
```json
{
  "id": "radarr-imported",
  "enabled": true,
  "match": {
    "protocols": ["bt"],
    "states": ["seeding", "error:not_found"],
    "categories": ["radarr"],
    "source_prefixes": ["/downloads/radarr"]
  },
  "source_check": "any_missing",
  "verify_mode": "auto",
  "locators": [
    {
      "type": "http_json",
      "scope": "pass",
      "method": "GET",
      "url": "http://radarr:7878/api/v3/history",
      "query": {
        "pageSize": "50",
        "eventType": "3",
        "sortKey": "date",
        "sortDirection": "descending"
      },
      "header_env": {
        "X-Api-Key": "KAKERA_RELOCATE_SECRET_RADARR"
      },
      "extract_spec": {
        "items_path": "records",
        "require_equals": {
          "eventType": "downloadFolderImported",
          "downloadId": "{{task.info_hash_upper}}"
        },
        "ignore_case": true,
        "extract": [
          { "path": "data.importedPath" }
        ]
      },
      "path_maps": [
        { "from": "/movies", "to": "/data/movies" }
      ],
      "strip_file_suffixes": true
    },
    {
      "type": "local_scan",
      "roots": ["/data/movies"],
      "max_depth": 3,
      "ignore_dirs": ["@eaDir", ".Recycle.Bin", "#recycle"]
    }
  ],
  "action": {
    "auto_resume": true,
    "resume": true,
    "dry_run": true
  }
}
```

</details>

- **Sonarr 复用**：Sonarr v3 / v4 可直接复制上述规则，修改 `id`（如 `sonarr-imported`）、`categories`（`["sonarr"]`）、`source_prefixes`（`["/downloads/sonarr"]`）、`url`（`http://sonarr:8989/api/v3/history`）、`header_env`（`KAKERA_RELOCATE_SECRET_SONARR`）及 `path_maps` / `roots`（如 `/tv` -> `/data/tv`）。
- **Lidarr 差异（切勿直接照抄 `/api/v3/history`）**：Lidarr 使用 **`/api/v1/history`**（默认端口 `8686`），且历史事件为轨道级（如 `trackFileImported`，而非 `downloadFolderImported`）。对接 Lidarr 时请先请求实例的 `/api/v1/history` 响应并用 Rule Tester 离线样本调试 `extract_spec`（或仅使用 `local_scan` 兜底）。
- **分页截断与查询参数版本差异**：`http_json` 定位器不自动翻页，固定 `pageSize: "50"` 在一次批量导入整季剧集或高活跃库中可能将旧记录挤出首页（此时靠后置 `local_scan` 兜底）；此外新版 `*arr` API 在部分版本中存在 `eventType`（标量）与 `eventTypes`（数组）查询参数差异，请以实例 Swagger 文档与 Rule Tester 实测为准。
- **容器路径一致时**：若 Radarr / Sonarr 与 Kakera 使用完全相同的容器路径（无需映射），可省略 `path_maps`，改为配置 `allowed_roots: ["/data/movies"]`。
- **硬链场景与 `source_check: "always"` 风险警告**：硬链导入模式下原文件依然保留在下载目录正常做种，**通常完全不需要重定位**。如确有从硬链/复制源强制迁至媒体库的需求而将 `source_check` 改为 `"always"`，务必配合**严格的 `source_prefixes` 隔离**（切忌仅按 `categories` 匹配）与较宽的 `poll_interval`——否则 `always` 会使所有尚未导入或留在源目录的做种任务每轮（默认 15s）无条件触发 `http_json` 并降级执行 `local_scan` 扫描整个媒体库，持续唤醒 NAS 磁盘，且双副本场景易触发 `ambiguous`。

---

### 4.3 配方 3：rclone / 共享卷转移日志脚本（`file_json` NDJSON 与 `path_rewrite`）

面向不运行 HTTP 服务、仅通过定时任务或 `rclone` 包装脚本 / Shell 搬运脚本将文件移至最终目录的场景。

#### 方案 3A：`file_json` 读取自写脚本 / rclone 包装脚本的 NDJSON（`.jsonl`）转移日志

> **重要说明（非原生 `rclone --use-json-log` 格式）**：
> - 下方 `{"action":"moved","dest":"/data/..."}` 是**用户自写搬运脚本或 `rclone` 后处理包装脚本输出的自定义 NDJSON 约定，绝非原生 `rclone move --use-json-log` 的直接输出**。原生 `rclone --use-json-log` 输出的 `object` 是不带前导 `/` 的相对路径（会被 Kakera 路径沙箱拒绝），且 `msg` 会随同卷重命名/跨卷复制变化（如 `Moved (renamed)`、`Copied (new)`），**不可直接把原生 rclone 日志路径填进本配方**。
> - **必须配合日志轮转（`ErrFileTooLarge` 上限）**：`file_json` 在读取前会检查**整文件字节数上限**（继承全局 `max_response_bytes`，默认 `4M`、上限 `16M`，**并非尾部 seek 读取**；单定位器覆写 `max_bytes` 时须填整数 Bytes，如 `4194304`）。即便设置了 `max_lines: 1000`，日志持续追加超过大小上限仍会直接报 `ErrFileTooLarge` 导致定位器失效，请务必为 `.jsonl` 配置 `logrotate` 或定期截断。

假设你的搬运脚本（或包装 `rclone move` 的后处理脚本）在每次搬运成功后向共享卷文件 `/var/log/kakera-moves/transfers.jsonl` 追加一行带绝对路径的 NDJSON：

```json
{"level":"info","action":"moved","dest":"/data/archive/Ubuntu-24.04/ubuntu-24.04.iso"}
```

对应 `file_json` 规则（环形缓冲保留末尾最多 `1000` 条有效 JSON 行，自动跳过坏行并反推任务根目录）：

<!-- relocate-recipe-yaml: rclone-ndjson-log -->
```yaml
automation:
  enabled: true
  relocate:
    enabled: true
    rules:
      - id: "rclone-ndjson-log"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: ["/downloads/staging"]
        source_check: "any_missing"
        verify_mode: "auto"
        settle_delay: "5s"
        locators:
          - type: "file_json"
            path: "/var/log/kakera-moves/transfers.jsonl"
            format: "ndjson"
            max_lines: 1000
            extract_spec:
              require_equals:
                action: "moved"
              extract:
                - path: "dest"
            allowed_roots: ["/data/archive"]
            strip_file_suffixes: true
        action:
          auto_resume: true
          resume: true
```

<details>
<summary>单条规则 JSON（默认 <code>dry_run: true</code>，可直接粘贴至 WebUI 规则测试器 / Raw JSON 导入 / CLI <code>--rule-file</code>）</summary>

<!-- relocate-recipe-json: rclone-ndjson-log -->
```json
{
  "id": "rclone-ndjson-log",
  "enabled": true,
  "match": {
    "protocols": ["bt"],
    "states": ["seeding", "error:not_found"],
    "source_prefixes": ["/downloads/staging"]
  },
  "source_check": "any_missing",
  "verify_mode": "auto",
  "settle_delay": "5s",
  "locators": [
    {
      "type": "file_json",
      "path": "/var/log/kakera-moves/transfers.jsonl",
      "format": "ndjson",
      "max_lines": 1000,
      "extract_spec": {
        "require_equals": {
          "action": "moved"
        },
        "extract": [
          { "path": "dest" }
        ]
      },
      "allowed_roots": ["/data/archive"],
      "strip_file_suffixes": true
    }
  ],
  "action": {
    "auto_resume": true,
    "resume": true,
    "dry_run": true
  }
}
```

</details>

#### 方案 3B：确定性目录结构迁移（O(1) `path_rewrite`）

如果外部脚本总是按固定前缀或分类目录迁移（例如把 `/downloads/ssd/<subpath>` 原样搬到 `/data/hdd/<subpath>`，或按分类归档到 `/data/archive/{{task.category}}`），使用 `path_rewrite` 即可实现零网络、零扫描的 O(1) 定位：

<!-- relocate-recipe-yaml: ssd-to-hdd-archive -->
```yaml
automation:
  enabled: true
  relocate:
    enabled: true
    rules:
      - id: "ssd-to-hdd-archive"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: ["/downloads/ssd"]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "path_rewrite"
            from_prefix: "/downloads/ssd"
            to_prefix: "/data/hdd"
            dirs:
              - "/data/hdd/{{task.category}}"
            allowed_roots: ["/data/hdd"]
        action:
          auto_resume: true
          resume: true
```

<details>
<summary>单条规则 JSON（默认 <code>dry_run: true</code>，可直接粘贴至 WebUI 规则测试器 / Raw JSON 导入 / CLI <code>--rule-file</code>）</summary>

<!-- relocate-recipe-json: ssd-to-hdd-archive -->
```json
{
  "id": "ssd-to-hdd-archive",
  "enabled": true,
  "match": {
    "protocols": ["bt"],
    "states": ["seeding", "error:not_found"],
    "source_prefixes": ["/downloads/ssd"]
  },
  "source_check": "any_missing",
  "verify_mode": "auto",
  "locators": [
    {
      "type": "path_rewrite",
      "from_prefix": "/downloads/ssd",
      "to_prefix": "/data/hdd",
      "dirs": ["/data/hdd/{{task.category}}"],
      "allowed_roots": ["/data/hdd"]
    }
  ],
  "action": {
    "auto_resume": true,
    "resume": true,
    "dry_run": true
  }
}
```

</details>

---

### 4.4 配方 4：自研整理服务 / Webhook（`scope: "task"` POST 与主动推送 Hints）

#### 方案 4A（拉模式）：按任务 `POST` 查询自研 REST API

当自研整理服务需要按任务 ID 或 InfoHash 查询目标路径时，使用 `scope: "task"` + `method: "POST"` + `body_json`（字符串叶节点自动安全展开 `{{task.*}}` 并经 `encoding/json/v2` 编码，杜绝 JSON 注入）：

<!-- relocate-recipe-yaml: custom-organizer-api -->
```yaml
automation:
  enabled: true
  relocate:
    enabled: true
    rules:
      - id: "custom-organizer-api"
        enabled: true
        match:
          protocols: ["bt", "http"]
          states: ["seeding", "completed", "error:not_found"]
          source_prefixes: ["/downloads/incoming"]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "http_json"
            scope: "task"
            method: "POST"
            url: "https://organizer.internal:8443/v1/resolve"
            header_env:
              Authorization: "KAKERA_RELOCATE_SECRET_ORGANIZER"
            body_json:
              task_id: "{{task.id}}"
              info_hash: "{{task.info_hash}}"
              name: "{{task.name}}"
              from_dir: "{{task.dir}}"
            max_requests_per_pass: 50
            allow_redirects: false
            extract_spec:
              ok_path: "ok"
              ok_equals: true
              items_path: "candidates"
              extract:
                - path: "target_dir"
            allowed_roots: ["/data/library"]
            strip_file_suffixes: true
        action:
          auto_resume: true
          resume: true
```

<details>
<summary>单条规则 JSON（默认 <code>dry_run: true</code>，可直接粘贴至 WebUI 规则测试器 / Raw JSON 导入 / CLI <code>--rule-file</code>）</summary>

<!-- relocate-recipe-json: custom-organizer-api -->
```json
{
  "id": "custom-organizer-api",
  "enabled": true,
  "match": {
    "protocols": ["bt", "http"],
    "states": ["seeding", "completed", "error:not_found"],
    "source_prefixes": ["/downloads/incoming"]
  },
  "source_check": "any_missing",
  "verify_mode": "auto",
  "locators": [
    {
      "type": "http_json",
      "scope": "task",
      "method": "POST",
      "url": "https://organizer.internal:8443/v1/resolve",
      "header_env": {
        "Authorization": "KAKERA_RELOCATE_SECRET_ORGANIZER"
      },
      "body_json": {
        "task_id": "{{task.id}}",
        "info_hash": "{{task.info_hash}}",
        "name": "{{task.name}}",
        "from_dir": "{{task.dir}}"
      },
      "max_requests_per_pass": 50,
      "allow_redirects": false,
      "extract_spec": {
        "ok_path": "ok",
        "ok_equals": true,
        "items_path": "candidates",
        "extract": [
          { "path": "target_dir" }
        ]
      },
      "allowed_roots": ["/data/library"],
      "strip_file_suffixes": true
    }
  ],
  "action": {
    "auto_resume": true,
    "resume": true,
    "dry_run": true
  }
}
```

</details>

> 提示：由于本规则同时匹配非 BT 协议 `http`（`verify_mode: "auto"` 对 HTTP 任务会退化为 `size` 校验），若 HTTP 文件存在跨卷拷贝场景，建议按需补充 `settle_delay`（如 `"5s"`）。

#### 方案 4B（推模式，零轮询 O(1) 触发）：外部脚本推送 `hints`

如果外部脚本或 Webhook 处理器在搬运完文件后已经确切知道最终目标目录，只需在规则中配置好沙箱根目录（例如 `local_scan` 或 `path_rewrite` 的 `allowed_roots` / `roots`），搬完后直接向 Kakera 推送 `hints` 即可 O(1) 触发校验与切目录，无需等待轮询：

**方式一：直接调用 Native API v1（需 `Authorization: Bearer <KAKERA_SECRET>` 特权鉴权）**

```sh
curl -fsS -X POST "http://127.0.0.1:6800/kakera/api/v1/relocate/reconcile" \
  -H "Authorization: Bearer ${KAKERA_SECRET}" \
  -H "Content-Type: application/json" \
  -d '{
    "rule_id": "openlist-local-scan",
    "task_id": "0123456789abcdef",
    "hints": ["/data/Movies/Dune.2024"]
  }'
```

**方式二：使用 CLI 推送（支持重复传多个 `--hint`，单次最多 64 条）**

```sh
kakera relocate run \
  --rule openlist-local-scan \
  --task 0123456789abcdef \
  --hint /data/Movies/Dune.2024
```

> 推送的每个 `hint` 路径仍会严格受限于该规则已配置的沙箱根目录（`allowed_roots` / `path_maps[].to` / `roots`），并完整走完无跟随 `Lstat` + `verify_mode` + `settle_delay` 校验，不会绕过任何安全检查。若仅依赖 Push Hints 触发且不需要轮询扫描，可直接复用方案 1A / 3B 的规则，或配置一条最小 `path_rewrite` 规则作为校验边界（注意 `path_rewrite` 须至少声明 `dirs`（如 `dirs: ["/data"]` 配合 `allowed_roots: ["/data"]`）或成对 `from_prefix` / `to_prefix`）。

---

## 5. 规则调试、CLI / WebUI 运维与 Prometheus 指标

### 5.1 规则调试工作流（WebUI 规则测试器 & CLI `relocate test`）

对接新第三方服务时，建议遵循 **「离线样本测试 → 在线试运行（Dry-Run）→ 正式启用」** 三步流，零风险调通规则：

#### 使用 WebUI 可视化编辑与调试（推荐「复制 JSON → Rule Tester → 加入配置草稿 → 关闭 `dry_run`」）

1. **鉴权登录**：在 WebUI 顶栏输入 `server.secret` 并点击 **应用（Apply）**（规则编辑与规则诊断测试均属于特权操作，未鉴权将返回 HTTP `403`）。
2. **先在规则测试器离线验证**：进入 **全局设置（Settings）→ 运维管理（Operations）→ 监视、重定位与 RSS（Watch, Relocate & RSS）→ 自动重定位（Auto-Relocate）** 子页签，点击 **打开规则测试器（Rule Tester）**（只读诊断，绝不修改任务或写历史）：
   - 切换为 **草稿规则 JSON**，直接复制第 4 节折叠的**单条规则 JSON**（默认已开启 `"dry_run": true`）并按实际环境修改路径与 URL（也可测试已保存规则 `rule_id`）。
   - 可选指定单个 `任务 ID`、每行一条的 `主动推送提示路径（hints）`，以及粘贴第三方服务返回的真实 **离线样本响应（JSON 或 NDJSON）**。
   - 点击 **运行诊断测试**：顶部会优先展示**通用预检告警**（路径重叠、本地目录可访问性、`header_env`/`query_env` 是否已注入、`verify_mode`/`settle_delay` 风险，即使 0 匹配任务也会回报），下方按任务逐阶段展示 **Stage 1 规则筛选 → Stage 2 源目录就绪检查与缺失文件 → Stage 3/4 逐定位器提取/映射/候选目录验证明细（PASS/FAIL 及具体失败原因）→ 最终决策（`would_relocate` / `ambiguous` / `not_found` / `skipped` / `error`）**。
   - 验证通过后，直接点击 **加入配置草稿** 跳转到系统配置中的 Auto-Relocate 区域追加该规则（未直接写库，确认后统一保存）。
3. **在系统配置中复核、导入并保存规则**：进入 **全局设置（Settings）→ 系统配置（Configuration）→ 自动化（`automation.relocate.rules`）**：
   - 可通过结构化编辑器增删排序规则与定位器（支持一键插入 3 类厂商无关的机制预设脚手架、通过 **导入 JSON** 追加单条 `{...}` 或数组 `[...]` 规则，以及直接点击单条规则的 **Test** 按钮回送 Rule Tester 复测）。
   - 凭据请优先配置在 **Header Secret Env Vars（`header_env`）** 中引用 `KAKERA_RELOCATE_SECRET_*` 环境变量；若使用明文 `headers`，服务端会对敏感头脱敏为 `[REDACTED]` 并在修改其他字段时安全回填（更改规则 ID、定位器顺序/URL 或头名后会要求重新输入）。
   - 保存规则并确认 `automation.enabled` 与 `automation.relocate.enabled` 均已开启，先在自动重定位运维页执行一次 **试运行（Dry-Run）** 复核无误后，再将规则的 `dry_run` 关闭为 `false` 正式接管；下方分页历史表支持按规则 ID、任务 ID 与动作筛选查询 `relocate_history`。

> **重要提醒（SQLite `db` 层整数组遮蔽 `kakera.yaml`）**：`automation.relocate.rules` 在 6 层配置格中作为单一原子 JSON 数组键存储（不按元素合并）。一旦通过 WebUI 或 `PATCH /kakera/api/v1/config` 保存规则，该完整数组会写入 SQLite `db` 层并**整块遮蔽** `kakera.yaml` 中的 `automation.relocate.rules`；后续若想恢复由 `kakera.yaml` 管理，请执行 `kakera config reset automation.relocate.rules --scope db`（或在 WebUI 中重置该配置项）。

#### 使用 CLI 离线调试草稿规则

准备草稿规则 JSON 文件（严格遵循 `automation.relocate.rules[]` 单条元素 Schema，未知字段会被拒绝，单文件上限 `4 MiB`）与可选离线样本响应文件（支持 JSON 或 NDJSON，上限 `4 MiB`）：

```sh
# 1. 使用草稿规则 + 离线样本 JSON 测试提取与本地目录校验（不发起外部 HTTP 请求、不修改任务）
kakera relocate test \
  --rule-file ./draft-rule.json \
  --sample-file ./openlist-done-sample.json \
  --task 0123456789abcdef

# 2. 对已保存规则执行在线只读诊断（可附加 --hint 或 --json 机器输出）
kakera relocate test --rule openlist-transfer --json

# 3. 确认 Trace 结果为 would_relocate 后，执行一次全局/单规则试运行（Dry-Run）
kakera relocate run --rule openlist-transfer --dry-run

# 4. 试运行无误，正式执行或等待后台自动接管
kakera relocate run --rule openlist-transfer
```

> 提示：测试草稿规则且不传 `--sample-file` 时，若草稿 JSON 的 `headers` 中包含脱敏占位符 `[REDACTED]`，服务端会拒绝执行；请改用 `--rule <id>` 测试已保存凭据、配置 `header_env`、填入真实临时头或附加 `--sample-file` 进行离线测试。

### 5.2 CLI 全子命令速查

`kakera relocate` 统一承载**手动单任务切目录**与**自动重定位运维**（共享 `--api-url` / `--token` / `--secret` / `--json` / `--color` / `--timeout` 客户端参数）：

```sh
# 手动单任务重定位（默认 auto_resume=true、move_files=false）
kakera relocate --dir /data/Movies --resume <task-id>
kakera relocate -d /data/Movies --move-files --no-auto-resume <task-id>

# 查看自动重定位总状态、配置摘要与每条规则实时计数
kakera relocate status
kakera relocate status --json

# 手动触发一次立即对账（可选限定规则、任务、推送 hints 或仅试运行）
kakera relocate run
kakera relocate run --rule openlist-transfer --task <task-id> --hint /data/Movies --dry-run

# 只读逐阶段规则诊断（--rule 与 --rule-file 二选一互斥）
kakera relocate test --rule openlist-transfer [--task <task-id>] [--hint <dir>...] [--sample-file <path>]
kakera relocate test --rule-file ./rule.json [--task <task-id>] [--hint <dir>...] [--sample-file <path>] --json

# 分页查询持久化重定位审计历史（limit: 1-500，默认 50）
kakera relocate history
kakera relocate history --rule openlist-transfer --action relocated --limit 20 --offset 0
kakera relocate history --task <task-id> --action error --json
```

### 5.3 Native API v1 端点与鉴权

所有端点均挂载于 `/kakera/api/v1/relocate/*`，配置 `server.secret` 时仅支持 `Authorization: Bearer <secret>` 鉴权：

| 方法与路径 | 特权门控（需已鉴权） | 说明 |
| :--- | :---: | :--- |
| `GET /kakera/api/v1/relocate/status` | 常规鉴权 | 返回全局/子系统开关、运行状态、配置摘要、累计统计及每条规则状态（密钥已脱敏） |
| `POST /kakera/api/v1/relocate/reconcile` | 传非空 `hints` 时强制特权（未鉴权返回 `403`） | 立即触发对账；可选 JSON 体 `{"rule_id", "task_id", "dry_run", "hints"}`（`hints` 最多 64 条） |
| `POST /kakera/api/v1/relocate/test` | **强制特权**（未鉴权返回 `403`） | 只读逐阶段规则诊断；必填 JSON 体 `{"rule_id" \| "rule", "task_id"?, "hints"?, "sample_response"?}` |
| `GET /kakera/api/v1/relocate/history` | 常规鉴权 | 分页查询 `relocate_history`；查询参数 `rule_id`、`task_id`、`action`（`relocated` \| `dry_run` \| `ambiguous` \| `settling` \| `error`）、`limit`（`1..500`，默认 `50`）、`offset` |

### 5.4 Prometheus 监控指标

启用 `api.enable_metrics: true` 时，`GET /metrics` 导出以下 6 项自动重定位指标：

| 指标名 | 类型 | 说明 |
| :--- | :--- | :--- |
| `kakera_automation_relocate_rules_active` | gauge | 当前已启用的自动重定位规则数量 |
| `kakera_automation_relocate_runs_total` | counter | 已完成的对账轮次总数 |
| `kakera_automation_relocate_relocated_total` | counter | 自动重定位成功提交的任务总数 |
| `kakera_automation_relocate_ambiguous_total` | counter | 因多候选目录歧义而 Fail-Closed 中止的次数 |
| `kakera_automation_relocate_settling_total` | counter | 因 `settle_delay` 稳定窗口推迟执行的次数 |
| `kakera_automation_relocate_errors_total` | counter | 定位器失败或切目录执行错误总数 |

> 建议为 `increase(kakera_automation_relocate_ambiguous_total[15m]) > 0` 与 `increase(kakera_automation_relocate_errors_total[15m]) > 0` 配置告警，以便第一时间发现重复副本或外部接口鉴权失效。

---

## 6. 常见问题排查（FAQ）

1. **调用 `kakera relocate test`、WebUI 规则测试器或传 `--hint` 提示 `HTTP 403 Forbidden`？**
   - 规则编辑（`automation.relocate.rules`）、诊断测试（`/relocate/test`）和推送 `hints` 均受特权门控保护。请确保服务端已配置非空 `server.secret`（推荐 `KAKERA_SECRET`），并在 CLI（`--token`/`KAKERA_SECRET`）或 WebUI 顶栏完成鉴权。
2. **环境变量注入失败提示 `secret env var must start with KAKERA_RELOCATE_SECRET_`？**
   - 为防止配置文件意外读取宿主任意敏感变量（如 `AWS_SECRET_ACCESS_KEY` 或 `KAKERA_SECRET`），`header_env` 与 `query_env` 强制限定变量名必须匹配 `^KAKERA_RELOCATE_SECRET_[A-Z0-9_]+$`（≤128B）。请重命名环境变量（例如改为 `KAKERA_RELOCATE_SECRET_OPENLIST`）并确保在启动 `kakera serve` 时已注入进程环境。
3. **日志或历史记录出现 `piece_hash_mismatch`？**
   - 说明目标目录文件大小虽然一致，但内容与种子 Piece SHA-1 不符——最常见原因是外部工具正在跨卷复制或刚用 `fallocate` 预分配了空间。这正是密码学校验保护你免于误切目录的正常行为：待拷贝完成，下一次轮询会自动通过校验并切换；对于纯非 BT 或开启 `verify_mode: "size"` 的规则，请配合配置 `settle_delay: "10s"`。
4. **日志或历史记录出现 `ambiguous`（候选歧义）？**
   - 说明在同一规则下，同时有两个及以上不同的规范目标目录通过了全部文件与哈希校验（例如你在 `/data` 下手工保留了两份完全一致的副本）。请删除多余副本、收窄 `local_scan.roots` / `max_depth`，或优先使用带唯一记录匹配的 `http_json` / `file_json` / `path_rewrite` 定位器。
5. **为什么把 `source_prefixes` 和目标根目录设成包含关系会匹配不到？**
   - Stage 4 安全边界明令禁止目标目录落入 `match.source_prefixes`（避免把任务重定位到同一暂存区形成循环）。请确保暂存下载目录（如 `/tmp/temp/aria2` 或 `/downloads/incoming`）与最终存储根（如 `/data/library`）分属不同路径子树；使用 Rule Tester 诊断时，顶部预检告警与候选追踪也会直接标出路径重叠或 `within_source_prefixes`。
6. **需要部署独立桥接或 Sidecar 容器才能对接 OpenList / `*arr` 吗？**
   - 不需要。`automation.relocate` 已完全内建于 `kakera serve` 单进程内，只需确保 Kakera 单容器挂载了相同的暂存目录与目标存储目录，按 [配方 1：OpenList / AList](#41-配方-1openlist--alist含-unraid--docker-单容器卷映射) 或 [配方 2：Radarr / Sonarr / Lidarr](#42-配方-2radarr--sonarr--lidarr) 配置规则即可零 Sidecar、零双倍空间运行（对接 `*arr` 时请务必先核对配方 2 中的“关闭自动重命名与文件结构一致”前提及 Lidarr `/api/v1/history` 差异）。
