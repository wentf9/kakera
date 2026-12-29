# Kakera 功能详细介绍

> 导航：[用户文档首页](README.md) · **功能介绍** · [配置参考手册](configuration.md) · [使用指南](usage.md) · [自动重定位指南](auto-relocate.md)

Kakera 是一款使用纯 Go（`CGO_ENABLED=0`）编写的高并发、断电安全多协议下载引擎，兼具 **现代 REST/SSE API v1**、**内嵌单协议 WebUI / 交互式 TUI / 全功能 CLI**、面向 NAS / HomeLab / PT 的自动化能力，以及按需启用的 **Aria2 / qBittorrent / Transmission 边缘兼容插件**。

---

## 目录

1. [核心架构与可靠性保障](#1-核心架构与可靠性保障)
2. [多协议下载矩阵](#2-多协议下载矩阵)
   - [HTTP / HTTPS 与 HTTP/3（QUIC）](#21-http--https-与-http3quic)
   - [HTTP 认证（Cookie / `.netrc`）与 Metalink](#22-http-认证cookie--netrc与-metalink)
   - [BitTorrent / Magnet、BEP-27 私有种子隔离与反吸血](#23-bittorrent--magnetbep-27-私有种子隔离与反吸血)
   - [流媒体下载（HLS 与静态 VOD MPEG-DASH）](#24-流媒体下载hls-与静态-vod-mpeg-dash)
   - [扩展协议（FTP/FTPS、SFTP v3、S3、WebDAV/WebDAVS）](#25-扩展协议ftpftpssftp-v3s3webdavwebdavs)
3. [多接入层与交互体验](#3-多接入层与交互体验)
4. [任务管理、自动化与 `*arr` 生态](#4-任务管理自动化与-arr-生态)
5. [网络控制、通知钩子与运维守护](#5-网络控制通知钩子与运维守护)
6. [可观测性与工程验证体系](#6-可观测性与工程验证体系)

---

## 1. 核心架构与可靠性保障

### 单静态二进制、零 CGO 与三模块隔离
- **零外部运行时依赖**：全链路使用 `CGO_ENABLED=0` 编译，Linux/macOS/Windows/FreeBSD 共 9 平台产物均为单文件静态二进制，内置纯 Go SQLite（`modernc.org/sqlite`）与 `go:embed` WebUI 资产，无需安装系统动态库或额外 Web 服务器。
- **独立可嵌入纯内核（`core/`）**：调度器、状态机、分片窃取算法、沙箱文件系统封装在独立的 Go 子模块 `github.com/wentf9/kakera/core` 中，与宿主网络/存储驱动及入口层解耦。

### `RangeSteal` 动态分片窃取与多镜像容错
- **突破 16 连接上限**：单任务支持最高 `256` 并发连接（`split` / `max-connection-per-server` 合法范围 `1–256`，默认 `16`），适用于高延迟或单连接限速的广域网与对象存储链路。
- **动态尾延迟消解**：当部分连接完成分配区间后，自动从剩余未完成区间及慢速连接（Straggler）动态切分窃取工作，避免单条慢连接拖垮整体耗时。
- **多镜像健康度调度与热替换**：同一任务支持传入多个镜像 URL；当镜像超时、返回永久错误或出现限流退避时自动切换健康镜像。网盘直链过期（403/410 等）时，可通过 `hotswap` 在保留已下载进度与 `.part` 数据的前提下无损替换新 URL 与请求头。

### 断电安全与零脏文件暴露
- **目录沙箱（`core/osfs`）**：基于 Go `os.Root` 严格限制文件读写范围，杜绝路径穿越（`..` / 符号链接逃逸）；自动净化跨平台非法文件名与 Windows 保留名（如 `CON`、`NUL`），并计算 `.part` 后缀长度预算，避免长文件名冲突。
- **两阶段原子落盘**：
  1. 下载期间所有写入均隔离在带 `.part` 后缀的暂存文件（或独立的 `storage.temp_dir`）中，**绝不提前生成最终目标文件名**，避免 Plex / Jellyfin / Sonarr 等下游扫描器误读半成品或损坏文件。
  2. 下载完成后，执行数据 `fsync` → 目标冲突重命名保护 → 原子 `rename`（跨卷时先复制到目标卷临时文件并 `fsync` 再原子提交）→ 父目录 `SyncDir` → SQLite 状态提交。
- **开箱即用的 `SIGKILL` 崩溃恢复与数据完整性守卫**：全栈统一单一强类型 `TaskID`（定长 16 位小写 hex）、Fail-Closed 领域错误枚举 `ErrorKind`（`error_kind`），并将持久化进度 `TaskProgress` 与瞬态遥测 `TaskLiveMetrics` 彻底解耦。任务与全部 163 项配置均持久化于 SQLite WAL 单库（统一 `runtime_config` 表，无旧 `global_options` 表；内置 `PRAGMA user_version = 100` pre-v1.0.0 旧库防误开守卫），遭遇突发掉电或 `kill -9` 后重启即默认自动恢复原 `TaskID` 并续传未完成区间（参见 [aria2c 端到端对比报告](../benchmarks/aria2c-comparison.md)）。

### 全局有界写回内存（`GlobalBufferBudget`）
- 通过异步 `DiskPipeline` 将网络收包与随机磁盘写解耦，由全局共享的 `storage.disk_buffer_budget`（默认 `64M`，可按需下调至 `16M` 等）与 `storage.disk_block_size`（默认 `512K`）统一控流。
- 无论同时运行多少任务或连接，总写缓冲内存严格受限于预算并在高负载时优雅背压，支持运行期在线扩缩容。

---

## 2. 多协议下载矩阵

### 2.1 HTTP / HTTPS 与 HTTP/3（QUIC）
- 原生支持 **HTTP/1.1**、**HTTP/2** 与 **HTTP/3（QUIC）**（默认开启 HTTP/3，连接失败自动回退）。
- 支持 `Content-Disposition`（含 RFC 5987 UTF-8 中文文件名解析）、`ETag` / `If-Range` 一致性校验、长度漂移防线与可配置哈希校验（`md5`、`sha-1`、`sha-224`、`sha-256`、`sha-384`、`sha-512`）。
- 支持自定义请求头（`-H`）、`User-Agent`、`Referer` 及 TLS 证书校验开关（`check_certificate`）。

### 2.2 HTTP 认证（Cookie / `.netrc`）与 Metalink
- **双层 RFC 6265 Cookie 存储**：
  - **文件层**：通过 `network.cookies_file` 加载 Netscape 格式或 JSON 格式 Cookie 文件，支持 `SIGHUP` 热重载。
  - **内存导入层**：通过 CLI `kakera cookies import`、API `POST /kakera/api/v1/http/cookies/import` 或 WebUI 在线导入（支持 `merge` 合并与 `replace` 替换），重载文件层时自动保留内存层。
  - **安全防泄露**：跨源重定向不转发原域 Cookie；HTTPS 降级至 HTTP 时严格阻断 `Secure` Cookie；所有对外状态接口均只返回按域名脱敏的统计摘要，永不回显 Cookie 明文。
- **`.netrc` 凭证解析**：默认关闭（fail-closed）；启用 `network.netrc_enabled: true` 后可自动按主机匹配凭证，支持 HTTP、WebDAV 与 FTP 回退认证。
- **Metalink v4 / v3（`.meta4` / `.metalink`）**：纯 Go 防 XXE（禁用外部实体）解析，自动拆单入队，继承优先序多镜像窃取与内置哈希校验；支持 `aria2.addMetalink`、`POST /kakera/api/v1/tasks/metalink`、CLI `add-metalink` 及 WebUI 上传。

### 2.3 BitTorrent / Magnet、BEP-27 私有种子隔离与反吸血
- **完整 BT 能力**：支持 `.torrent` 文件（含 HTTP WebSeed）与 `magnet:` 磁力链；默认监听端口 `26881`（TCP + UDP），BEP-20 Peer ID 前缀 `-KK0100-`；支持 DHT、PEX、LPD（默认关）、UPnP/NAT-PMP 端口转发（默认开）、按文件选择（0-based `select_file`，单索引合法范围 `0..1048575`）、**文件级优先级调度**（整数范围 `[-1, 2]`，依次对应 `low` / `norm` / `high` / `max`）与**顺序下载**（`bt_sequential`，边下边播友好）。
- **BEP-27 私有种子物理隔离（PT 友好）**：
  - 内部维护与公开 BT 客户端物理隔离的独立 `privateClient`，对 `private=1` 的种子强制关闭 DHT、PEX、LPD、UPnP 端口转发、公开 Tracker 订阅注入及反吸血封禁，并清除握手中的 DHT 扩展位。
  - 即便通过 `magnet:` 磁力链解析出私有种子元数据，也会在禁止数据传输状态下完成元数据解析后，向原客户端发送 `event=stopped` 避免幽灵 Peer，并无缝迁移至 `privateClient` 下载。
- **外部公开 Tracker 订阅**：通过 `bt.tracker_subscribe_urls` 定时拉取最新公开 Tracker 列表并自动注入公开种子（严格跳过私有种子）。
- **4 阶段反吸血防护（仅作用于公开种子）**：
  1. **IP / CIDR 封禁拦截**：合并静态 `blocked_cidrs`、外部规则订阅 CIDR 与动态/手动封禁（IPv4 按 `/32`，IPv6 按 `/64`），支持 SQLite 持久化与 TTL 过期清理。
  2. **PeerID 与客户端名指纹识别**：内置迅雷/QQ 旋风/百度网盘/快车等常见吸血客户端规则（`use_builtin_rules`），支持用户自定义前缀/子串/RE2 正则（`re:`）与外部规则集订阅（支持 JSON、文本及 PeerGuardian 地址段格式）。
  3. **跨重连进度作弊检测**：跨重连追踪 `(IP前缀, InfoHash)`，识别进度倒退（`progress_rewind`）、持续上传但不汇报进度（`progress_stall`）与超额异常上传（`excessive_upload`）。
  4. **上传保护**：默认启用严格一报还一报（`strict_tit_for_tat`）与停滞上传自动暂停（下载长时间无有效进展但持续大量上传时自动暂停该公开种子上传，恢复下载后自动解除）。
  - 支持 `ban`（实际封禁）与 `log_only`（仅观测记录指标与日志）两种模式，并支持 `allowed_cidrs` / `allowed_peer_ids` / `allowed_client_names` 白名单及内网 IP 豁免（注意：RFC 6598 CGNAT `100.64.0.0/10` 不会被误当内网放行）。

### 2.4 流媒体下载（HLS 与静态 VOD MPEG-DASH）
- **HLS（`.m3u8` / `hls+http://` / `hls+https://`）**：
  - 支持主播放列表自动选轨与 `#EXT-X-MEDIA` 独立音轨/字幕轨道下载（通过 `streaming.track_selection`：`default` / `all` / `video_only` 及 BCP-47 语言偏好过滤，亦支持 0-based `select_file`）。
  - 支持 `AES-128-CBC` 分片加密解密（对不支持的 `SAMPLE-AES` 或非标准 `KEYFORMAT` fail-closed 报错）。
  - 纯 Go 流式 WebVTT 字幕合并清洗（自动去重头部）。
  - **直播 / Event 滑动窗口并发录制**：默认从尾部 3 个分片窗口开始（可设 `hls_live_from_start: true` 从最旧分片开始），支持按最大时长（`hls_live_max_duration`）、最大字节数（`hls_live_max_bytes`）与停更超时（`hls_live_stall_timeout`）自动收口，支持暂停续录、链接热替换，以及通过 `POST /kakera/api/v1/tasks/{id}/finish`、CLI `kakera finish <id>`、WebUI「结束录制并保存」或直下模式首次 `Ctrl+C` **优雅交付已录制内容**。
- **MPEG-DASH（`.mpd` / `dash+http://` / `dash+https://`）**：
  - 静态 VOD 引擎，支持多 `<Period>`、`<SegmentTemplate>`（`$Number$` / `$Time$` / `<SegmentTimeline>`）、`<SegmentList>` 与 `<SegmentBase>`/`BaseURL`，复用统一多轨语言筛选与 0-based `select_file`。
  - **严格安全边界（Fail-Closed）**：检测到 `<ContentProtection>`（DRM 加密）或 `type="dynamic"`（动态直播流）时立即明确拒收；XML 解析严格禁止 `DOCTYPE`/`ENTITY` 以防 XXE 与实体炸弹。

### 2.5 扩展协议（FTP/FTPS、SFTP v3、S3、WebDAV/WebDAVS）
- **统一并发与递归底座**：全部 4 类协议共享多连接动态 Range 窃取、单任务多文件递归目录拉取（最大递归深度 `16`、单任务最多 `4096` 文件）、虚拟连续字节空间非连续断点续传、引用计数 FD 池（严格控制文件句柄数）及递归任务 0-based `select_file` 选文件能力（多文件任务主动拦截单文件 `checksum`）。
- **支持协议与特性**：
  - **FTP / FTPS**：`ftp://`（默认 21 端口）与 `ftps://`（990 端口隐式 TLS 或显式 AUTH TLS）；支持 `MLSD`/`LIST` 自动回退、连接复用、`421` 并发数自适应降级；凭证优先级 `URL > 配置 > .netrc > anonymous`。
  - **SFTP v3**：`sftp://`（默认 22 端口）；支持多 SSH 连接分片与异步 `SSH_FXP_READ` 流水线（默认 32 KiB 块、16 深度）；**强制主机公钥校验（Fail-Closed）**，必须通过 `extproto.sftp.known_hosts_file` 校验 OpenSSH `known_hosts`（支持哈希主机名 `|1|` 与 `@revoked`，拒绝不安全的通配符 `*`），支持密码及私钥+口令认证。
  - **S3（SigV4）**：`s3://<bucket>/<key>`，AWS `AWS4-HMAC-SHA256` 签名；兼容 AWS S3、MinIO、Cloudflare R2 等自定义 Endpoint 与 Path-Style；路径以 `/` 结尾或指向前缀时自动 `ListObjectsV2` 分页递归下载。
  - **WebDAV / WebDAVS**：使用 **`webdav://`**（映射到 HTTP）与 **`webdavs://`**（映射到 HTTPS）（注意：不解析 `dav://`/`davs://`）；通过 `HEAD` + `PROPFIND Depth: 0/1` 实现同源防环 BFS 递归下载（拦截跨源 `PROPFIND` 重定向）；凭证优先级 `URL > 配置 > .netrc > 无认证`。

---

## 3. 多接入层与交互体验

| 入口 | 路径 / 启动方式 | 核心能力 |
| :--- | :--- | :--- |
| **内嵌 WebUI** | `http://<host>:6800/` | `go:embed` 零依赖内嵌的**纯 `/kakera/api/v1/*` + SSE 单协议前端**（无 `/jsonrpc`、无 WebSocket、无远程关机按钮）；支持亮/暗主题与 **4 种语言**（`en`、`zh-CN`、`zh-TW`、`ja`）；含「下载」「设置」「状态」三大视图，由 `/kakera/api/v1/config` 下发的 163 字段 `schema` 元数据驱动单一配置面板（含 `automation.relocate.rules` 结构化规则编辑器），并内置任务管理、Metalink/种子上传、直播结束保存、分类标签、Cookie、BT 反吸血与 Watch/Auto-Relocate（含交互式规则测试器）/RSS 自动化面板；亦可配置 `webui.dir` 挂载外部前端 |
| **原生 REST & SSE API v1** | `/kakera/api/v1/*` & `/kakera/api/v1/events` | 现代 Fail-Closed RESTful JSON 接口 + 实时 Server-Sent Events 推送（`/kakera/*` 永久专属原生 API，向兼容层让出 `/api/*` 等根路径，未匹配路径返回标准 JSON `404`）；全量 `RejectUnknownMembers`、纯 `snake_case`、**仅支持 `Authorization: Bearer <secret>` 鉴权**、RFC 7396 `null` 清除补丁、统一 `TaskID`/`error_kind`/`progress`+`metrics`/0-based `files[].index`，内置 `/kakera/api/v1/relocate/*` 自动重定位运维与诊断端点，并由 `GET /kakera/api/v1/config` 导出 163 字段 `schema` 元数据 |
| **Aria2 JSON-RPC 2.0（可选插件）** | `POST/WS /jsonrpc`（可选自定义 `<prefix>/jsonrpc`） | 默认禁用（`compat.aria2.enabled: false`）；启用后默认直出 `/jsonrpc`（开箱兼容 Aria2 Explorer 与 AriaNg），提供标准 Aria2 RPC 方法、事件推送与 `system.multicall`，使用独立 `compat.aria2.secret`（非回环 Fail-Closed）且默认禁用远程关机（`allow_shutdown: false`），仅在插件边界做 `TaskID <-> GID` 与 `0-based <-> 1-based` 映射；通过未修改官方 **AriaNg 1.3.15** 的纯 Go 契约 + Chrome CDP 测试 |
| **CLI 与直下模式** | `kakera <cmd>` / `kakera <url>` | 20+ 管理子命令，支持 JSON 输出与彩色终端；支持双模式 `import-session`（`--api-url` 守护进程模式 / `EXCLUSIVE` 锁离线模式）及类 `aria2c` 的一次性前台直下模式（`kakera <url>` / `kakera get`，自带实时进度条） |
| **交互式 TUI** | `kakera tui` | 基于 Bubble Tea v2 与 Native API v1 + SSE 的终端仪表盘：4 个状态分组 Tab、4 个任务详情子 Tab（总览 / 0-based 文件与 `[-1, 2]` 优先级 / Peers / 分块热力图）、搜索/分类/标签过滤与批量操作 |

---

## 4. 任务管理、自动化与 `*arr` 生态

### 任务控制与分类/标签
- **完整生命周期操作**：暂停（普通/强制）、恢复、错误重试（单个或 `--all` 批量）、**手动重新校验（`recheck`）**、删除任务并可选同步清理磁盘文件（`delete_files`）与历史记录彻底清除（`purge`）。
- **分类（Categories）与标签（Tags）**：分类可绑定专属下载目录、临时目录、单任务限速、代理覆写（`proxy_override`：`"direct"` 强制直连或代理 URL）、做种比例/时长（`seed_time`：`"unlimited"` / `"0s"` / `"60m"`）、顺序下载及其他下载选项（参与核心 4 层任务选项格 `task > category > domain > global`，支持 RFC 7396 `null` 清除恢复继承）；标签支持多对多打标与组合检索。

### Watch Directory（目录监听自动入队）
- 在 `osfs` 沙箱内防抖扫描配置目录（默认 `settle_delay: 2s` 防止读取写入中的半截文件，默认每 `10s` 轮询）。
- 支持 `.torrent`、`.magnet`、`.urls`、`.txt`（支持注释 `#`、多行 URI、最大 500 条/文件）；支持最多 4 层子目录递归，开启 `map_subdirs_to_category` 可按一级子目录名自动映射任务分类。
- 基于 `(watch_id, rel_path, sha256)` 持久化去重；成功/失败后置处理支持 `rename`（加 `.added`/`.failed`）、`move`（移入 `.processed`/`.failed` 子目录）、`delete`（仅成功时）或 `keep`。

### RSS / Torznab 订阅引擎
- 支持 **RSS 2.0**、**Atom 1.0**、**RSS 1.0 / RDF** 及 **Torznab / Newznab** 扩展属性（`magneturl`、`infohash`、`size`、`category` 等），支持 `ETag`/`Last-Modified` 条件请求与同源 Cookie 转发。
- **灵活规则引擎**：支持按优先级排序的多条规则、Go RE2 包含/排除正则（可选大小写敏感、指定匹配字段 `title`/`description`/`category`/`link`）、文件体积上下限、剧集过滤表达式（季集 `S01E01-24`、绝对集数 `1-12;15;20-`、日期 `YYYY-MM-DD`）与单次轮询配额（`max_downloads_per_poll`）。
- **Smart Episode 智能剧集去重**：自动从标题解析季集（`S01E02`）、日期或中文/日文/英文集数（`第05话`、`EP05`、`[05]` 等，自动过滤分辨率/编码/CRC32 干扰），按 `(rule_id, episode_key)` 持久化去重，避免重复下载不同字幕组或重压版本；支持随时重置去重记录及 **零副作用 Dry-Run 试跑**（`POST /kakera/api/v1/rss/rules/test` / `kakera rss rule test`）。

### 通用文件自动重定位（Auto-Relocate）
- **零 Sidecar、零双倍空间**：直接内置于守护进程的 `automation.relocate` 子系统，结合任务缺文件/状态变更事件防抖（`event_debounce`）、周期对账（`poll_interval`）与主动推送 `hints`，当外部文件整理器（如 OpenList / AList、Radarr / Sonarr / Lidarr、rclone 或自研脚本）将已完成文件移至最终库后，以 `move_files: false` 原子切目录并恢复做种。
- **4 类正交定位器与自动降级**：按序组合 `path_rewrite`（O(1) 前缀/正则/模板改写）、`http_json`（声明式通用 HTTP JSON 适配器，支持 `pass`/`task` 作用域与 `KAKERA_RELOCATE_SECRET_*` 环境变量白名单注入）、`file_json`（共享卷 JSON / NDJSON 清单与日志，复用同一提取引擎）与 `local_scan`（单轮多任务合并只读目录扫描）。
- **密码学与 Fail-Closed 校验**：基于 `core/osfs` 无符号链接跟随逐级 `Lstat` 与沙箱根边界约束，内置 **BT Piece SHA-1 密码学校验**（`verify_mode: auto | quick_hash | full_hash | size`）彻底杜绝 `fallocate` 预分配与同体积假阳性，配合 `settle_delay`、唯一性不变式与持久化 SQLite `relocate_history` 去重审计，并提供交互式规则诊断测试器（WebUI、`POST /kakera/api/v1/relocate/test` 与 `kakera relocate test`）。完整架构与第三方配方见 **[自动重定位指南](auto-relocate.md)**。

### `*arr` 生态薄兼容适配层
- 经由统一 `internal/entry/httpserver` 网关按需挂载（默认均禁用）；三大兼容插件均默认 `path_prefix: ""`（直接使用各自原生标准路径，彼此互不冲突），同时允许按需配置非重复自定义 `path_prefix`，均使用**独立凭据（绝不回退 `server.secret`；非回环监听时缺失凭据一律 Fail-Closed 拒绝启动/重载）**：
  - **qBittorrent WebUI API v2**（默认 `/api/v2/*`，自定义 `<prefix>/api/v2/*`）：回报版本 `v4.6.7` / WebAPI `2.9.3`；`buildInfo` 诚实返回 `{"kakera_version": ..., "bitness": 64}`；不提供虚假 `altSpeedMode` 开关（`speedLimitsMode` 固定返回 `"0"`，`toggleSpeedLimitsMode` 返回 `501 Not Implemented`）。
  - **Transmission RPC**（默认 `/transmission/rpc`，自定义 `<prefix>/transmission/rpc`）：协议版本 `17` / `4.0.6 (Kakera)`。
  - 无需额外部署胶水桥接器即可直接对接 **Sonarr、Radarr、Prowlarr、Lidarr**。
- **落盘原子性保护**：当任务处于 `finalizing` 落盘/跨卷移动阶段时，兼容层主动上报进行中状态（qB `moving` / `<= 99.99%`，Transmission `downloading` / `leftUntilDone >= 1`），防止 `*arr` 抢在原子提交前导入未就绪文件。
- 内置认证暴力破解防护：同一来源 IP 连续 5 次认证失败自动封禁 5 分钟。

---

## 5. 网络控制、通知钩子与运维守护

- **自定义 DNS 与代理路由**：支持自定义上游 DNS 服务器、DNS-over-HTTPS（DoH）、IP 协议栈偏好（`auto` / `ipv4_first` / `ipv6_first` / `ipv4_only` / `ipv6_only`）、全局代理（`proxy.all_proxy`：HTTP/HTTPS/SOCKS5/SOCKS5h）+ `no_proxy` 及按顺序匹配的规则代理（`domain_suffix` / `keyword` / `cidr` / `default`，经由 `/kakera/api/v1/config` 与 WebUI 热更新）；单任务与分类支持强类型 `proxy_override`（`"direct"` 强制直连或指定代理 URL）。
- **分时段限速计划（`schedule`）**：按星期与 `HH:MM` 时间窗口通过内存瞬态覆盖（`SetDynamicDownloadLimit`）动态调整全局下载限速，不改写持久配置表；关闭 `schedule` 或进程退出时必然清空；若 `download.max_overall_download_limit` 由 `env`/`cli` 锁定则跳过动态覆写并记录告警；当前实际生效上限可通过 `/kakera/api/v1/stats`（`effective_download_limit` / `effective_upload_limit`）与 qB 传输接口读取。
- **事件钩子（Shell Hook & Webhook）**：覆盖 6 个任务生命周期事件（`on-download-start`、`on-download-pause`、`on-download-stop`、`on-download-complete`、`on-download-error`、`on-bt-download-complete`）。Shell Hook 位置参数 `$1 = TaskID`（16 位 hex），仅传递白名单环境变量与 10 个 `KAKERA_*` 变量（含 `KAKERA_TASK_ID`、`KAKERA_ERROR_KIND`，防密钥泄露）；Webhook 使用 16 位 hex 字符串 `task_id`、`error_kind` 与 0-based `files[].index`，支持自定义头、`X-Kakera-Signature-256`（HMAC-SHA256）签名校验与指数退避自动重试。
- **自动维护与磁盘空间守护**：
  - 按条数（`history_max_items`）或保留天数（`history_max_age_days`）定期清理已停止任务历史（不删磁盘文件）。
  - 定期巡检下载/临时目录剩余空间，低于 `disk_space_min_free` 时自动暂停活跃下载防止撑爆磁盘。
- **统一 163 字段分层配置热重载**：支持通过 `SIGHUP`、`POST /kakera/api/v1/config/reload`、CLI `kakera config` 或 WebUI 在线修改全部 `runtime_config` 配置并原子生效（无需重启中断下载）。

---

## 6. 可观测性与工程验证体系

- **健康检查与指标**：
  - `GET /healthz`（免鉴权存活探针）与 `GET /kakera/api/v1/health`（免鉴权 API 健康检查）。
  - `GET /metrics` 导出 **44 项 `kakera_*` Prometheus 指标**，涵盖传输速率、各状态任务数、磁盘写回缓冲与延迟直方图、BT 反吸血统计、历史清理与低磁盘保护、Watch/Auto-Relocate/RSS 自动化及 Go 运行时指标。
  - 按需启用 `GET /debug/pprof/*` 用于线上 CPU/内存性能剖析。
- **L0–L5 六层验证体系**：Kakera 在工程上建立了涵盖 Lean 4 无界代数证明（L0）、7 份 TLA+ 协议/并发规约（L1，`defects=0`、`open boundary_gaps=0`）、9 项 `kakeravet` 静态分析器（L2）、全量竞态/虚拟时钟/TCK/Fuzz（L3）、万级种子确定性仿真 DST（L4）以及进程/Chrome CDP E2E 与 9 平台发布校验（L5）的质量护栏，详情见 [六层验证体系文档](../development/formal-abstraction-layering.md)。
