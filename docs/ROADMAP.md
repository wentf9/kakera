# Kakera 临时迭代路线图（Working Draft）

> 状态：临时工作草案（Working Draft）— 可按优先级随时调整、拆解或裁剪  
> 制定日期：`2026-12-20`  
> 基线提交：`5500135`

---

## 当前基线快照

Kakera 已完成核心架构与主要功能底座，进入「工程收敛 → 正式发布 / 生态放量」阶段：

- **内核与架构**：纯 Go、零 CGO（`CGO_ENABLED=0`），三模块工作区隔离纯调度内核 `core/`（`go.mod` 独立、可嵌入）与宿主实现 `internal/`。
- **协议矩阵**：HTTP/1.1/2/3（`rangesteal` 动态分片窃取）、BitTorrent / Magnet（BEP-27 私有种子物理隔离、顺序下载、Tracker 订阅）、HLS（M3U8 解析、AES-128-CBC 解密）、扩展协议（FTP/FTPS、SFTP v3、S3 SigV4、WebDAV/WebDAVS）。
- **配置与反吸血**：统一 163 字段 `runtime_config` 分层配置热重载（单一 `SparseLayer` 管线、`GET /kakera/api/v1/config` 下发 Schema、YAML / Env / CLI / SQLite / 内存临时覆盖、`SIGHUP`、WebUI/API 在线修改）、4 阶段 BT 反吸血（检测/规则/封禁 API 与指标/WebUI 管理视图）。
- **接入层与体验**：独立 `internal/entry/httpserver` 网关、原生 REST/SSE API v1（前缀退避至 `/kakera/api/v1/*`，仅 `Authorization: Bearer` 鉴权）、可选边缘兼容插件（Aria2 JSON-RPC 2.0 / qBittorrent WebUI API v2 / Transmission RPC，默认无前缀直出标准路径、支持可选非重复自定义前缀与独立鉴权）、Prometheus `/metrics` 与按需 `/debug/pprof/*`、纯 `/kakera/api/v1/*` + SSE 内嵌 WebUI、Bubble Tea v2 TUI、CLI 子命令。
- **工程护栏**：7 个 TLA+ 协议规约（`docs/tla/`，`defects=0`）、`tools/kakeravet` 静态分析器、DST 确定性仿真与跨平台发布脚本（`scripts/release/package.go`、`Dockerfile`）。

---

## Milestone 1（短期 / P0）：工程收敛与 v1.0.0 正式发布闭环

目标：让严格形式化门禁全绿，并补齐对外可发现、可一键安装与自动化发版基建。

### 1.1 清零 `verify-gate-strict` 的 8 个已知 TLA+ 边界缺口

来源：`docs/tla/manifest.json`（当前 `defects=0`，`open boundary_gaps=8`）。

**Medium（5 项）：**

- [x] **`BG-FIN-03`（`FinalizerRecovery`）**：在进入 `StateFinalizing` 前对 `.part` 创建与 `MkdirAll` 的父目录执行 `SyncDir`，并明确约束/记录非 fsync 文件系统（如 FUSE/exFAT/FAT32 及 Windows）的落盘语义。
  - 涉及：`core/osfs/scoped_fs.go`、`core/osfs/ops_unix.go`、`core/osfs/ops_windows.go`
- [x] **`BG-FIN-04`（`FinalizerRecovery`）**：消歧共享 `DefaultTempDir` 下 Step-0 重命名 `.part` 的任务归属（如嵌入任务 `TaskID` 或重命名前持久化待定目标），并在 `protectTaskParts` 中追踪已匹配文件及 `StateError` 保护。
  - 涉及：`core/internal/scheduler/finalizer.go`、`core/internal/scheduler/finalizer_slots.go`、`core/internal/scheduler/bootstrap.go`
- [x] **`BG-FIN-05`（`FinalizerRecovery`）**：对 Step-2 `UpdateFinalizingPhase` 瞬态 DB 失败增加重试，或在目标提交状态收敛前保留 `FinalizingPhase=Copying`，并补齐 Layer-3 回归测试。
  - 涉及：`core/internal/scheduler/finalizer.go`、`core/internal/scheduler/callbacks.go`、`core/internal/scheduler/actor_loop.go`
- [x] **`BG-BT-05`（`BTSessionHandshake`）**：向 `scopedTorrentStorage` 的 `DiskSink` 调用（`SyncAndReleaseForFinalize`、`SyncAndCloseWriters`、`CloseOpenHandles`、`statSelectedFileLocked`）透传 session/shutdown `context`，并让 `sessionBridge.OnMetadataResolved` 响应 `nursery.Context()` 取消，补齐阻塞取消测试。
  - 涉及：`core/internal/scheduler/messages.go`、`internal/host/engine/bt/storage.go`、`internal/host/engine/bt/session_setup.go`、`internal/host/engine/bt/session.go`
- [x] **`BG-RS-04`（`RangeSteal`）**：补齐 `phaseErrorFlushing` 阶段 `FlushAndSync` I/O 错误与 `runCtx` 取消的确定性测试，并收紧 `ErrLinkExpired` 下的持久性语义或恢复逻辑。
  - 涉及：`core/internal/rangesteal/actor_handlers.go`、`core/internal/rangesteal/lifecycle.go`、`core/internal/rangesteal/regressions_test.go`

**Low（3 项）：**

- [x] **`BG-DISK-03`（`DiskPipeline`）**：补齐异构 block size 等待者共享预算、单次大释放唤醒多等待者以及 `maxPending` 淘汰的确定性 Layer-3 测试。
  - 涉及：`internal/host/disk/`
- [x] **`BG-DISK-04`（`DiskPipeline`）**：补齐 `GlobalBufferBudget.SetLimit` 动态缩容/扩容与并发 `Submit`/`Flush`/`Close` 交错的确定性回归测试（必要时同步评估协议模型边界）。
  - 涉及：`internal/host/disk/reload_test.go`
- [x] **`BG-OS-02`（`OperationStream`）**：补齐慢消费者进度下 `timer.Reset(250ms)` 的 `synctest` 回归测试，并评估零交付即取消的 `Next(ctx)` 是否应永久保持 `HasReader()==true`。
  - 涉及：`core/events/stream.go`、`core/internal/scheduler/queries.go`

**验收标准：**

- [x] `go run ./scripts/ci/verify.go --stage=gate --strict` 退出码为 `0`（`open boundary_gaps=0`）。

### 1.2 发布基建与开源文档

- [x] 补齐仓库根目录文档与配置模板：`README.md`、`README_zh.md`、`LICENSE`、`CHANGELOG.md`、示例 `kakera.yaml`、`docker-compose.yml`、systemd service unit（`deploy/systemd/kakera.service`）。
- [x] 新增 `.github/workflows/` CI 与 Release 工作流（含 `.github/dependabot.yml`），接入 6 层差异感知 CI、`scripts/release/package.go`（9 平台交叉编译归档 + `checksums.txt` + SLSA Build Provenance）与 `Dockerfile` 非 root 容器冒烟验证。
- [x] 补齐与 `aria2c` 的端到端基准对比报告（吞吐、RSS 内存占用、异常断电恢复）：[aria2c-comparison.md](benchmarks/aria2c-comparison.md)（可复现基准套件 `scripts/bench/aria2c_compare.go`）。
- [x] 完成 Pre-v1.0.0 架构重构收敛：独立 `httpserver` 网关与 `routeprefix`、全局单一 `TaskID` / `ErrorKind` / `TaskLiveMetrics` / 0-based 文件索引、统一 163 字段 `runtime_config` + `PRAGMA user_version = 100` 守卫、原生 API v1 前缀退避（`/kakera/api/v1/*`）、纯 `/kakera/api/v1/*` + SSE Schema 驱动 WebUI，以及三大可选边缘兼容插件（默认无前缀直出标准路径、支持可选非重复自定义前缀 + 非回环 Fail-Closed 鉴权）。
- [ ] 切出首个正式版本 tag：`v1.0.0`。

---

## Milestone 2（中期 / P1）：主力下载器高频体验补齐

目标：补足日常高频操作短板，让已铺好的基础设施真正闭环。

### 2.1 核心任务控制

- [x] **删除任务可选同步删除磁盘文件（`delete_files`）**：贯通 `core/internal/scheduler/actions.go` -> API v1 -> WebUI / CLI / TUI。
- [x] **BT 按文件优先级生效**：将已持久化的 `TaskFile.Priority`（`core/domain/task/model.go`、`task_files.priority`）接入 `internal/host/engine/bt/sequential.go` 的 piece 优先级调度。
- [x] **手动触发重新校验（Recheck）**：复用 `StateVerifying` 支持用户主动校验已完成或异常任务。
- [x] **自动清理与磁盘空间守护**：支持已完成历史按条数/天数自动清理策略，以及运行期低磁盘空间自动暂停守护。

### 2.2 BT 反吸血增强

- [x] **动态封禁持久化**：将 `internal/host/engine/bt/anti_leech_guard.go` 中的动态封禁持久化至 SQLite，支持重启恢复与 TTL 过期清理。
- [x] **外部规则集订阅**：支持定期订阅外部反吸血客户端/IP 黑名单并热更新生效。

### 2.3 CLI / TUI 与 API v1 对齐

- [x] **CLI 子命令补齐（`internal/entry/cli/`）**：新增 `rm`、`add-torrent`、`retry`、`config`、`bt-bans`，以及类 `aria2c <url>` 的一次性前台直下模式（含实时进度条）。
- [x] **TUI 交互增强（`internal/entry/tui/`）**：补齐任务详情视图（文件/Peers/分块）、状态过滤 Tab 与批量操作。

---

## Milestone 3（中期 / P1-P2）：NAS / HomeLab / PT 自动化生态

目标：打通 7x24 家庭服务器、PT 保种与自动化追剧工作流。

- [x] **任务分类与标签（Categories / Tags）**：扩展领域模型与 SQLite migration，支持按分类自动映射保存目录、限速与做种规则。
- [x] **`*arr` 生态兼容适配层**：在 `internal/entry/qbittorrent`（qBittorrent WebUI API v2）与 `internal/entry/transmission`（Transmission RPC）新增薄协议适配层，与 `internal/entry/aria2rpc` 共享 `internal/entry/compat` 适配底座，挂载于统一 `internal/entry/httpserver` 网关，支持无前缀标准路径或非重复自定义 `path_prefix`、独立鉴权（非回环 Fail-Closed）与热重载，对接 Sonarr / Radarr / Prowlarr / Lidarr。
- [x] **自动化入队与自动重定位闭环**：在 `internal/host/automation` 实现零外部依赖 Watch Directory（防抖扫描 `.torrent`/`.magnet`/`.urls`/`.txt`、`osfs` 沙箱、子目录自动分类与后处理策略）、RSS 订阅引擎（RSS 2.0 / Atom / RDF / Torznab 解析、RE2 过滤、多维/Smart Episode 剧集去重、Dry-Run 试跑与凭据脱敏）与通用文件自动重定位（`automation.relocate`，事件防抖 + 周期对账 + 4 类正交定位器 + Push Hints + 密码学 BT Piece SHA-1 校验 + `relocate_history` 去重审计），贯通规范 `001_init.sql`（`PRAGMA user_version = 100`）、热重载配置面、REST API v1、Prometheus `/metrics`、CLI `watch`/`rss`/`relocate` 子命令及 WebUI 自动化管理面板与规则测试器。

---

## Milestone 4（远期 / P2）：协议纵深与开发者生态

目标：提升极端链路与专业协议吞吐能力，降低第三方集成与内核嵌入门槛。

- [x] **ExtProto 并发与递归（`internal/host/engine/extproto/`）**：为 S3（SigV4 `ListObjectsV2` 分页与整桶/前缀自动探测）、WebDAV/WebDAVS（`PROPFIND Depth: 0/1` 同源防环 BFS 递归与 Collection 自动探测）、FTP/FTPS（`MLSD`/`LIST` 回退、连接复用与 `421` 自降级）及 SFTP v3（多 SSH 连接分片、`request-id` 异步 `SSH_FXP_READ` 流水线与短读尾段补读）实现多连接动态分片窃取 Range 并发下载与单任务多文件递归下载，配齐虚拟连续字节空间非连续断点续传、引用计数 `fileSinkPool`（FD `<= totalWorkers`）、内核多文件非 BT 崩溃恢复/手动 Recheck/多文件 `checksum` fail-closed 拦截与全栈 `core/engine`+SQLite+`osfs` 端到端集成测试。
- [x] **HTTP 认证与流媒体补强**：
  - [x] HTTP Cookie 导入（Netscape/JSON `load-cookies`）、`.netrc` 支持与极简 Metalink 解析：在 `internal/host/httpauth` 实现双层（文件层 + 运行时内存层）RFC 6265 Cookie 存储与 `.netrc` 凭证解析，贯通 HTTP 跨源重定向防泄露与 HTTPS→HTTP 降级阻断 `Secure` Cookie、WebDAV/FTP `.netrc` 回退认证、SIGHUP 文件热重载（保留内存导入层）及 API v1/CLI/WebUI 脱敏管理面板；在 `core/domain/task` 与 `core/engine` 落地纯 Go 防 XXE Metalink v4/v3 解析与拆单入队（含优先序多镜像窃取与自动哈希校验），补齐 `aria2.addMetalink`、`POST /kakera/api/v1/tasks/metalink`、CLI `add-metalink`/`cookies` 与 WebUI Metalink 上传标签页。
  - [x] HLS 补齐 `#EXT-X-MEDIA` 独立音轨/字幕与直播录制；评估扩展 DASH（`.mpd`）：为 `internal/host/engine/hls` 补齐 `#EXT-X-MEDIA` 多轨选轨、0-based `select_file`、纯 Go 流式 WebVTT 合并清洗、直播/Event 滑动窗口并发有序增量录制、`LiveMaxDuration`/`LiveMaxBytes`/停更超时交付与暂停续录，贯通 `ports.LiveStoppableSession`、`POST /kakera/api/v1/tasks/{id}/finish`、CLI `finish`、直下模式首次 `Ctrl+C` 优雅交付与 WebUI「结束录制并保存」；新建 `internal/host/engine/dash` 静态 VOD MPEG-DASH 引擎（覆盖 `SegmentTemplate`/`SegmentTimeline`/`SegmentList`/`SegmentBase`、多轨道落盘，对 DRM `<ContentProtection>` 与 `type="dynamic"` fail-closed 拒收）。
- [ ] **开发者生态**：输出 API v1 OpenAPI 3.1 规范文档；独立发布可嵌入子模块 `core/vX.Y.Z` 并提供最小嵌入示例。

---

## 验证约定

完整六层验证边界与变更判定规则见 [formal-abstraction-layering.md](development/formal-abstraction-layering.md)。从仓库根目录运行验证命令，且**不要**在外部手动设置 `GOWORK=off`（`scripts/ci/verify.go` 会按阶段自动管理 `GOWORK`）：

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
