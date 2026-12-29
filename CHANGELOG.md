# 更新日志（Changelog）

本项目遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/) 规范，版本号遵循 [语义化版本（Semantic Versioning）](https://semver.org/lang/zh-CN/)。

> 当前处于 `v1.0.0` 正式发布前的收敛阶段（开发基线版本 `v0.1.0`），所有已落地的核心架构、协议、生态与验证能力归档于 `[Unreleased]`。

---

## [Unreleased]

### 新增（Added）

#### 核心调度内核与存储安全（`core/`）
- **纯 Go、零 CGO 三模块工作区架构**：将无外部网络/存储依赖的可嵌入调度内核 `core/`（`github.com/wentf9/kakera/core`）、宿主实现 `internal/` 与定制静态分析器 `tools/kakeravet` 严格隔离，全链路 `CGO_ENABLED=0` 静态构建。
- **确定性任务状态机与并发控制**：实现 `TaskFSM` 确定性状态迁移、`conc.Nursery` 结构化并发原语、基于 `OperationStream` 的有序事件流以及 `DualActor` 调度循环。
- **`RangeSteal` 动态分片窃取引擎**：支持多连接与多镜像动态切片/窃取、慢连接尾延迟消解、链接过期恢复（`ErrLinkExpired`）与定宽整型边界保护。
- **领域模型净化与崩溃安全存储**：
  - 全栈统一单一强类型 `task.TaskID`（63-bit 正 Snowflake，规范 16 位小写 hex）、封闭枚举 `task.ErrorKind`（受 `sumexhaust` 穷尽检查，零 Aria2 魔法退出码污染）、持久化 `TaskProgress` 与瞬态 `TaskLiveMetrics` 结构解耦，以及全栈 0-based `TaskFile.Index` / `FileSelection`（`0..1048575`）与 `[-1, 2]` 文件优先级。
  - `core/osfs` 基于 `os.Root` 的目录沙箱，防路径穿越并对新建目录/文件父目录执行 `SyncDir`。
  - `.part` 暂存隔离、长度预算冲突重命名与两阶段崩溃恢复 Finalizer（支持跨卷复制与断电恢复零损坏）。
  - `DiskPipeline` 异步落盘与全局 `GlobalBufferBudget` 内存上限守护，支持运行期动态扩缩容。
  - 纯 Go SQLite（`modernc.org/sqlite`）WAL 模式持久化，统一规范 `001_init.sql`（单一 `runtime_config` 表，无 `gid` 列与 `global_options` 表）与 `PRAGMA user_version = 100` pre-v1.0.0 旧库防误开守卫，支持异常 `SIGKILL` 断电重启自动恢复任务队列与断点进度。
- **两套正交配置/选项格与三态补丁代数**：宿主 6 层配置格（`runtime > cli > env > db > yaml > default` → 具体 `GlobalOptions`）与内核 4 层任务选项格（`task > category > domain > global`）正交解耦，内置三态 `algebraic.Patch[T]`（支持 RFC 7396 `null` 清除恢复继承）、强类型 `option.SeedTime`（`"unlimited"` / `"0s"` / `"60m"`）与 `option.ProxyOverride`（`"direct"` / 代理 URL）。

#### 协议矩阵（`internal/host/engine/`）
- **HTTP / HTTPS**：支持 HTTP/1.1、HTTP/2、HTTP/3（QUIC，默认开启并自动回退）、自定义 DNS / DoH、规则代理路由（直连 / HTTP / HTTPS / SOCKS5 / SOCKS5h + `no_proxy`）、动态 URI/Header 热替换（`hotswap`）。
- **HTTP 认证与 Metalink**：
  - 双层（文件层 + 运行时内存层）RFC 6265 Cookie 存储（支持 Netscape / JSON 导入与 `SIGHUP` 热重载，防跨源重定向泄露与 HTTPS→HTTP 降级阻断 `Secure` Cookie）。
  - `.netrc` 凭证解析（默认 fail-closed 关闭，支持 HTTP / WebDAV / FTP 回退认证）。
  - 纯 Go 防 XXE Metalink v4 / v3 解析与多镜像拆单入队（含优先序镜像窃取与自动哈希校验）。
- **BitTorrent / Magnet**：
  - BEP-27 私有种子物理隔离（独立客户端实例，强制关闭 DHT / PEX / LPD / UPnP 端口转发与公开 Tracker 订阅）。
  - 按文件优先级调度与顺序下载（`bt_sequential`）、外部公开 Tracker 订阅定时刷新、默认监听端口 `26881` 与 `BEP-20` 无冲突 Peer ID 前缀 `-KK0100-`。
  - 4 阶段反吸血防护：内置与自定义客户端/PeerID/CIDR 规则、停滞上传/进度作弊检测、SQLite 动态封禁持久化与 TTL 过期清理、外部黑名单规则集定时订阅。
- **流媒体下载**：
  - **HLS（`.m3u8`）**：支持 AES-128-CBC 解密、`#EXT-X-MEDIA` 独立音轨与字幕选轨、纯 Go 流式 WebVTT 合并清洗、直播/Event 滑动窗口并发有序增量录制、`LiveMaxDuration`/`LiveMaxBytes`/停更超时保护与优雅结束保存（`finish`）。
  - **MPEG-DASH（`.mpd`）**：静态 VOD 引擎，覆盖 `SegmentTemplate`/`SegmentTimeline`/`SegmentList`/`SegmentBase` 与多轨道落盘，对 DRM `<ContentProtection>` 与 `type="dynamic"` 直播流执行 fail-closed 拒收。
- **扩展协议（`extproto`）**：支持 S3（SigV4 `ListObjectsV2` 分页与整桶/前缀递归）、WebDAV/WebDAVS（`PROPFIND Depth: 0/1` 同源防环 BFS 递归）、FTP/FTPS（`MLSD`/`LIST` 回退与 `421` 自降级）、SFTP v3（多连接 `SSH_FXP_READ` 异步流水线），统一支持多连接 Range 并发下载、单任务多文件递归、虚拟连续字节空间非连续断点续传与引用计数 `fileSinkPool`。

#### 接入层、兼容生态与自动化（`internal/entry/`、`internal/host/automation/`）
- **独立 HTTP 网关与路由命名空间隔离**：新建 `internal/entry/httpserver` 统一托管 Listener/TLS/CORS/优雅排空与 `internal/routeprefix` 有效路由不交校验；原生 API 前缀退避至 `/kakera/api/v1/*`（`/kakera/*` 永久归原生 API 专属，未匹配路径返回标准 JSON `404`，向兼容层让出 `/api/*` 等根路径）。
- **原生 REST & SSE API v1**：提供 `/kakera/api/v1/*` 与 `/kakera/api/v1/events` SSE 实时事件流，全量启用 `RejectUnknownMembers(true)`、纯 `snake_case`、统一 Go duration、仅 `Authorization: Bearer` 鉴权（移除 `X-Kakera-Token`）、RFC 7396 `null` 清除覆盖、`GET /kakera/api/v1/config` 下发 163 字段结构化 `schema` 元数据（移除冗余 `/options` 与 `/proxy/rules` 入口），新增 `/kakera/api/v1/relocate/{status,reconcile,test,history}` 自动重定位运维与诊断接口，并内置 44 项 Prometheus `/metrics` 与按需 `/debug/pprof/*`。
- **统一 163 字段 `SparseLayer` 配置热重载与瞬态定时限速**：将全部 `download.*` 与 `automation.relocate.*`（8 项，含 `Tier 2 + Privileged + SecretComposite` 规则字段）并入单一 `runtime_config` / `AllFieldSpecs()`（移除 `server.allow_origin_all` 与 `download.{dir,temp_dir,all_proxy}`），规范化 `server.secret`（`KAKERA_SECRET`）与 `KAKERA_LISTEN_ADDR`，以调用方真实鉴权态 `callerAuthenticated` 守卫特权字段；`schedule` 改走内存瞬态动态限速（`SetDynamicDownloadLimit`、禁用必清、遵循 Env/CLI 优先级、`effective_*_limit` 实时可见）。
- **三大平等可选边缘兼容插件（默认均关闭）**：
  - **Aria2 JSON-RPC 2.0**（`compat.aria2`，默认无前缀 `/jsonrpc`，HTTP POST & WebSocket + `system.multicall`，默认 `allow_shutdown: false`，仅在边界做 `TaskID <-> GID` 与 `0-based <-> 1-based` 映射），开箱兼容 Aria2 Explorer 浏览器插件并通过未修改官方 AriaNg 1.3.15 的纯 Go 契约与真浏览器 Chrome CDP 双层测试。
  - **qBittorrent WebUI API v2**（`compat.qbittorrent`，默认无前缀 `/api/v2/*`，诚实 `buildInfo` 并移除假 `altSpeedMode`）与 **Transmission RPC**（`compat.transmission`，默认无前缀 `/transmission/rpc`，自定义前缀则暴露 `<prefix>/transmission/rpc`），共享 `compat.GlobalConfigBridge`，直接对接 Sonarr / Radarr / Prowlarr / Lidarr。
  - 三大插件默认不配前缀（`path_prefix: ""`）且彼此天然零路径冲突，亦支持按需配置非重复自定义前缀（有效路由两两不交）、独立凭据（不再回退 `server.secret`），且在非回环监听下对未配置凭据的已启用插件执行 **Fail-Closed 拒绝启动/热重载**。
- **内嵌 WebUI、TUI 与 CLI**：
  - 通过 `go:embed` 直接内嵌纯 `/kakera/api/v1/*` + SSE 单协议 WebUI（支持 `en` / `zh-CN` / `zh-TW` / `ja` 4 种语言、由 `/kakera/api/v1/config` `schema` 驱动的 163 字段单一配置面板及 `automation.relocate.rules` 结构化规则编辑器，移除 `/jsonrpc`/WS/双配置面板与远程 Shutdown 按钮，涵盖任务/文件/Peer 详情、反吸血封禁、Cookie、Metalink 上传、直播录制停止、Watch/Auto-Relocate（含交互式规则测试器）/RSS 自动化面板），亦支持挂载外部 WebUI 目录（`webui.dir`）。
  - 基于 Bubble Tea v2 的交互式终端面板 `kakera tui`（基于 Native API v1 + SSE，支持任务详情、状态过滤 Tab、批量操作与 0-based 文件优先级调节）。
  - 完整 CLI 客户端子命令（`serve` 规范化为 `--listen-addr`/`--listen-port`/`--secret`/`--cors-allow-origin`；统一 `config` 移除旧 `config options`；双模式 `import-session` 支持 `--api-url` 在线导入守护进程与离线 `PRAGMA locking_mode = EXCLUSIVE` 写库；`relocate` 统一支持手动单任务切目录及 `status`/`run`/`test`/`history` 自动重定位运维；涵盖 `get`、`add`、`add-torrent`、`add-metalink`、`ls`、`status`、`pause`、`resume`、`retry`、`recheck`、`finish`、`relocate`、`rm`、`hotswap`、`cookies`、`bt-bans`、`category`、`tag`、`watch`、`rss`）。
- **NAS / HomeLab 自动化与任务守护**：
  - 任务分类（Categories，可绑定保存目录、限速、代理覆盖与做种规则）与标签（Tags）。
  - Watch Directory 目录自动监听（防抖扫描 `.torrent`/`.magnet`/`.urls`/`.txt`、`osfs` 沙箱、子目录自动映射分类）与 RSS 订阅引擎（RSS 2.0 / Atom / RDF / Torznab 解析、RE2 过滤、Smart Episode 剧集去重、Dry-Run 试跑）。
  - **内置通用文件自动重定位子系统（`automation.relocate`）**：零厂商硬编码、零额外 Sidecar 容器、零双倍空间（固定 `move_files: false`）；整合内核事件防抖 + 周期对账 + 主动推送 `hints`，提供 4 类正交定位器（`path_rewrite` / `http_json` / `file_json` / 单轮多任务合并 `local_scan`）、`KAKERA_RELOCATE_SECRET_*` 环境变量白名单注入、`core/osfs` 无符号链接跟随逐级 `Lstat` + **密码学 BT Piece SHA-1 校验**（`verify_mode: auto | quick_hash | full_hash | size`）+ `settle_delay`、SQLite `relocate_history` 去重审计与自动清理、6 项 `kakera_automation_relocate_*` Prometheus 指标，以及 WebUI / API / CLI 交互式逐阶段规则诊断测试器（附完整用户指南与第三方配方 `docs/guide/auto-relocate.md`）。
  - 删除任务可选同步删除磁盘文件（`delete_files`）、手动触发重新校验（`recheck`）、已完成历史按条数/天数自动清理、低磁盘空间自动暂停守护、Shell Hook（`$1 = TaskID`、`KAKERA_TASK_ID` / `KAKERA_ERROR_KIND`，移除 `KAKERA_GID` / `KAKERA_ERROR_CODE`）与指数退避重试 Webhook（16-hex 字符串 `task_id`、`error_kind`、0-based `files[].index`）。

#### 六层验证体系、发布基建与开源文档
- **L0–L5 六层验证体系**：
  - **L0**：8 份纯标准库 Lean 4 规约（`specs/lean/`，覆盖区间代数、4 层任务选项优先级格 / `Patch[T]` / `SeedTime` / `ProxyOverride` / 0-based `FileSelection`、文件名净化与冲突命名、多文件不交布局、RangeSteal 分片/镜像池与任务 FSM，零 `sorry`、零自定义 `axiom`）。
  - **L1**：7 份协议阶 TLA+ 规约（`docs/tla/`，`defects=0`、`open boundary_gaps=0`，`scripts/ci/verify.go --stage=gate --strict` 全绿）及声明式变异探针与 AST 状态字段对称性门禁。
  - **L2–L5**：9 项自定义 `tools/kakeravet` 静态分析器、`golangci-lint` v2、全量 `-race`/`synctest`/`goleak`/TCK/Fuzz/Bench、万级种子 DST 确定性仿真、进程与 Chrome CDP E2E 及 4 OS 交叉校验。
- **自动化 CI / Release 与容器基建**：
  - 6 层差异感知 GitHub Actions CI（`.github/workflows/ci.yml`）与 Dependabot 配置（`.github/dependabot.yml`）。
  - 9 平台静态交叉编译打包器（`scripts/release/package.go`）、`checksums.txt` 与 SLSA Build Provenance 发布工作流（`.github/workflows/release.yml`）。
  - 非 root `gcr.io/distroless/static-debian12:nonroot`（UID/GID `65532`）容器镜像（`Dockerfile`）及冒烟验证。
- **开源文档、部署模板与性能对比**：
  - 补齐仓库根目录 `README.md`、`README_zh.md`、`LICENSE`（MIT）、`CHANGELOG.md`、严格校验示例 `kakera.yaml`、`docker-compose.yml` 与加固版 `deploy/systemd/kakera.service`。
  - 补齐完整中文用户文档体系（[docs/guide/README.md](docs/guide/README.md)）：涵盖功能全景介绍（`docs/guide/features.md`）、15 节全量配置参考手册（`docs/guide/configuration.md`）、使用指南/场景实战/排障手册（`docs/guide/usage.md`）以及通用文件自动重定位指南与第三方配置配方（`docs/guide/auto-relocate.md`）。
  - 新增可复现端到端基准对比工具 `scripts/bench/aria2c_compare.go` 及实测对比报告 [docs/benchmarks/aria2c-comparison.md](docs/benchmarks/aria2c-comparison.md)（覆盖冷启动/峰值 RSS、单任务与多任务吞吐、慢连接尾延迟与 `SIGKILL` 异常断电恢复）。

### 变更（Changed）
- 项目正式更名为 **Kakera**，统一模块路径（`github.com/wentf9/kakera`）、环境变量前缀（`KAKERA_*`）、Prometheus 指标前缀（`kakera_*`）、分析器与指令（`tools/kakeravet`、`//kakera:*`）及默认 User-Agent（`Kakera/0.1.0`）。
- 优化开箱默认配置：默认启用内嵌 WebUI 与 HTTP/3，BT 默认端口调整为 `26881` 并默认启用公开种子 UPnP/NAT-PMP 端口转发（私有种子强制关闭），统一 `connect_timeout` 为 `30s`、BT Tracker 刷新周期为 `24h`。
- 重构内嵌 WebUI 为纯 `/kakera/api/v1/*` + SSE 与 163 字段 Schema 驱动单协议架构，支持 4 种语言并移除外部构建打包依赖直接由 `go:embed` 静态嵌入。

### 移除（Removed）
- 彻底移除旧版外置厂商耦合桥接子命令 `kakera openlist-bridge`、硬编码环境变量 `OPENLIST_TOKEN` 及 `deploy/openlist-bridge/` Sidecar 部署文档，由内置零厂商耦合的通用文件自动重定位子系统 `automation.relocate`（详见 [docs/guide/auto-relocate.md](docs/guide/auto-relocate.md)）全面替代。
