# Kakera 完整配置参考手册

> 导航：[用户文档首页](README.md) · [功能介绍](features.md) · **配置参考手册** · [使用指南](usage.md) · [自动重定位指南](auto-relocate.md)

本文档提供 `kakera.yaml` 全部 15 个配置节的逐字段参考、合法取值约束、对应 `KAKERA_*` 环境变量、分层优先级、热重载与权限规则，以及 Hooks 与单位写法说明。完整可运行模板参见仓库根目录 [kakera.yaml](../../kakera.yaml)。

---

## 目录

1. [配置加载、分层优先级与热重载](#1-配置加载分层优先级与热重载)
2. [通用值类型与单位格式](#2-通用值类型与单位格式)
3. [15 节 YAML 配置逐字段详解](#3-15-节-yaml-配置逐字段详解)
   - [3.1 `server`（监听、认证、CORS 与 TLS）](#31-server监听认证cors-与-tls)
   - [3.2 `storage`（目录、缓冲、去重、清理与磁盘守护）](#32-storage目录缓冲去重清理与磁盘守护)
   - [3.3 `log`（日志级别、格式与滚动）](#33-log日志级别格式与滚动)
   - [3.4 `network`（DNS / DoH、HTTP/3、Cookie 与 `.netrc`）](#34-networkdns--dohhttp3cookie-与-netrc)
   - [3.5 `proxy`（全局代理、`no_proxy` 与规则路由）](#35-proxy全局代理no_proxy-与规则路由)
   - [3.6 `schedule`（分时段全局限速计划）](#36-schedule分时段全局限速计划)
   - [3.7 `bt` 与 `bt.anti_leech`（BitTorrent 与反吸血）](#37-bt-与-btanti_leechbittorrent-与反吸血)
   - [3.8 `webui`（内嵌与外部前端）](#38-webui内嵌与外部前端)
   - [3.9 `api`（原生 API v1、Metrics 与 pprof）](#39-api原生-api-v1metrics-与-pprof)
   - [3.10 `compat`（Aria2 / qBittorrent / Transmission 兼容插件）](#310-compataria2--qbittorrent--transmission-兼容插件)
   - [3.11 `automation`（Watch Directory、RSS 与 Auto-Relocate）](#311-automationwatch-directoryrss-与-auto-relocate)
   - [3.12 `streaming`（HLS 直播录制与 DASH 多轨）](#312-streaminghls-直播录制与-dash-多轨)
   - [3.13 `hooks`（Shell Hook 契约与 Webhook 重试）](#313-hooksshell-hook-契约与-webhook-重试)
   - [3.14 `extproto`（S3 与 SFTP 默认凭据）](#314-extprotos3-与-sftp-默认凭据)
   - [3.15 `download`（全局默认下载选项）](#315-download全局默认下载选项)
4. [安全与生产配置建议](#4-安全与生产配置建议)

---

## 1. 配置加载、分层优先级与热重载

### 加载规则
- Kakera **不会**隐式自动读取当前目录下的 `kakera.yaml`；仅在显式指定 `-c` / `--config <path>` 时加载配置文件。
- 配置文件单文件上限 **1 MiB**，仅允许单个 YAML 文档，且开启**严格字段校验**（`KnownFields(true)`）：任何拼写错误或未知键名都会导致启动或重载失败（fail-closed）。
- 所有文本字段禁止包含控制字符（NUL / CR / LF）。

### 宿主配置 6 层优先级格（覆盖全部 163 项 `AllFieldSpecs()`，从高到低）

```text
1. runtime  — 运行期内存临时覆盖（如 `kakera config set --temporary`；重启或 `reload --force` 失效）
2. cli      — `kakera serve` 命令行参数（如 `--dir`、`--listen-addr`、`--listen-port`、`--secret`、`--cors-allow-origin`）
3. env      — `KAKERA_*` 环境变量
4. db       — SQLite 单一 `runtime_config` 持久化稀疏层（含全部 23 项 `download.*`，无旧 `global_options` 表；经由 WebUI / API v1 / `kakera config set` 修改）
5. yaml     — `--config` 指定的 YAML 文件
6. default  — 程序内置默认值
```

> - 使用 `kakera config get` 或 `GET /kakera/api/v1/config` 可实时查看全部 163 个字段的当前生效值、来源层（`default` / `yaml` / `db` / `env` / `cli` / `runtime`）以及由服务端直接导出的结构化 `schema` 元数据。
> - **SQLite Schema 守卫（`PRAGMA user_version = 100`）**：全新规范 `001_init.sql` 写入 `PRAGMA user_version = 100`。启动打开已有库时，若检测到 `user_version = 0` 且存在旧表或 `schema_migrations` 记录（pre-v1.0.0 数据库），Kakera 将立即 Fail-Closed 拒绝启动并提示备份重建状态库。

### 单任务下载选项 4 层优先级格（与宿主 6 层格正交）

宿主 6 层配置格先解析出全局唯一的具象 `option.GlobalOptions`（全部 23 项 `download.*` + `storage.dir` / `storage.temp_dir`），随后每个具体下载任务在内核中严格按如下 **4 层正交格**确定性合并（与 `specs/lean/OptionResolve.lean` 1:1 对应）：

```text
task（单任务入队/修改选项）
  > category（所属分类绑定规则）
  > domain（域名规则）
  > global（宿主 6 层配置格解析出的全局默认下载选项）
```

> 在 `PATCH /kakera/api/v1/tasks/{id}/options` 与 `PATCH /kakera/api/v1/categories/{name}` 中遵循 **RFC 7396 三态语义**：字段缺省 = 不变、传 `null` = 清除覆盖（`ClearPatch`，恢复向上继承）、传具体值 = 覆盖设置（`SetPatch`）。

### 热重载与字段权限分级

通过 `kill -HUP <pid>`、`systemctl reload kakera.service`、`POST /kakera/api/v1/config/reload` 或 `kakera config reload` 可在不中断活跃下载的前提下重新读取 YAML 文件并应用变更（传 `--force` / `force=true` 可同步清除内存 `runtime` 临时覆盖）。

每个配置字段具有明确的分级属性：

| 属性标识 | 含义 |
| :--- | :--- |
| **`Tier 2`（应用层）** | 可通过 API / WebUI / `kakera config set` 持久化写入 SQLite `runtime_config`（`db` 层），支持立即热重载（全部 23 项 `download.*` 字段均归属本层） |
| **`Tier 1`（运维层）** | 禁止写入 SQLite `db` 层（仅可通过 YAML / Env / CLI 设置，或部分支持内存临时覆盖） |
| **`ReadOnly`** | 运行期只读，仅能在启动前配置（`storage.auto_resume`、`storage.db_name`、`storage.part_suffix`、`storage.state_dir`） |
| **`Privileged`** | 特权字段（涉及监听地址、TLS、密钥、CORS、兼容层前缀/关机开关、本地文件路径、Shell Hook 或 pprof）；**按调用方真实鉴权状态（`callerAuthenticated`）门控，未通过有效凭据鉴权时（如 `server.secret` 为空）禁止通过在线 API 修改** |
| **`Deferred`** | `DeferredWhenBTActive`：当存在活跃 BT 任务时先暂存新值，待所有 BT 任务空闲后自动重建 BT 客户端生效 |
| **`Secret`** | 敏感凭据字段（含标量密钥与组合含密字段如 `proxy.all_proxy`、`download.header`、`download.referer`），对外 API、CLI 输出与日志中严格脱敏，永不回显明文 |

---

## 2. 通用值类型与单位格式

| 类型 | 写法示例 | 解析规则 |
| :--- | :--- | :--- |
| **`ByteSize`** | `"0"`, `"512K"`, `"64M"`, `"2G"`, `"1048576"` | 非负整数，可选大小写无关后缀 `K`（1024）、`M`（1024²）、`G`（1024³）；不可含空格或 `iB`（仅 RSS 规则的 `--min-size`/`--max-size` 额外支持 `B`/`T`/`KiB`/`MiB`/`GiB`/`TiB`） |
| **`ByteRate`** | `"0"`, `"500K"`, `"10M"` | 每秒字节数，语法同 `ByteSize`；`"0"` 表示**不限速** |
| **`Duration`** | `"0s"`, `"500ms"`, `"30s"`, `"15m"`, `"24h"`, `"1h30m"` | 标准 Go `time.ParseDuration` 格式 |
| **`SeedTime`** | `"unlimited"`, `"0s"`, `"60m"`, `"24h"` | 做种时长代数类型：`"unlimited"` 表示无限时长做种，或非负 Go `Duration`（`"0s"` = 下载完立即停种） |
| **`ProxyOverride`** | `"direct"`, `"socks5h://127.0.0.1:1080"` | 仅单任务/分类作用域使用：`"direct"` 强制绕过全局 `ProxyRouter` 直连，或合法 `http`/`https`/`socks5`/`socks5h` 代理 URL（RFC 7396 `null` 清除恢复继承） |
| **`Checksum`** | `"sha-256=<64hex>"`, `"md5=<32hex>"` | 仅单任务使用；支持算法：`md5`、`sha-1`/`sha1`、`sha-224`/`sha224`、`sha-256`/`sha256`、`sha-384`/`sha384`、`sha-512`/`sha512` |
| **`FileSelection`** | `"0"`, `"0-2,4,7-9"` | 仅单任务使用；**0-based** 索引闭区间，逗号分隔，单索引合法范围 `0..1048575`（仅 `compat.aria2` 边界做 `1-based <-> 0-based` 转换） |

---

## 3. 15 节 YAML 配置逐字段详解

### 3.1 `server`（监听、认证、CORS 与 TLS）

主 HTTP(S) 监听器由独立网关 `internal/entry/httpserver` 统一托管，承载 `/`（WebUI）、`/kakera/api/v1/*`（原生 API/SSE；`/kakera/*` 子树永久专属原生 API，未匹配路径返回标准 JSON `404`）、`/healthz`、`/metrics`、`/debug/pprof/*`，以及按需启用的边缘兼容插件（默认无前缀直出标准路径 `/jsonrpc`、`/api/v2/*`、`/transmission/rpc`，亦支持自定义非重复 `path_prefix`）。

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `server.listen_addr` | string | `"127.0.0.1"` | 非空地址 | `KAKERA_LISTEN_ADDR` | Tier 1, Privileged | 监听地址；非回环监听建议配强 `server.secret` 或前置反代，且任意已启用 `compat.*` 插件必须配独立非空凭据（Fail-Closed） |
| `server.listen_port` | int | `6800` | `0`–`65535`（`0` 随机端口） | `KAKERA_LISTEN_PORT` | Tier 1 | 监听端口 |
| `server.secret` | string | `""` | 空表示禁用原生 API 认证 | `KAKERA_SECRET` | Tier 1, Privileged, Secret | 原生 API v1（仅 `Authorization: Bearer`）、`/metrics` 与 `/debug/pprof/*` 鉴权密钥；**绝不作为 `compat.*` 凭据回退值** |
| `server.cors_allow_origin` | string | `"*"` | `"*"` 或显式 `http(s)://host` 或 `""` | `KAKERA_CORS_ALLOW_ORIGIN` | Tier 1, Privileged | CORS `Access-Control-Allow-Origin` 策略（`""` 表示禁用 CORS 响应头） |
| `server.tls_cert` | string | `""` | 与 `tls_key` 必须同设或同空 | `KAKERA_TLS_CERT` | Tier 1, Privileged | PEM 证书文件路径，启用 HTTPS / WSS |
| `server.tls_key` | string | `""` | 与 `tls_cert` 必须同设或同空 | `KAKERA_TLS_KEY` | Tier 1, Privileged | PEM 私钥文件路径 |

---

### 3.2 `storage`（目录、缓冲、去重、清理与磁盘守护）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `storage.dir` | string | `"."`（模板设 `"./downloads"`） | 路径 | `KAKERA_DIR` | Tier 2 | 默认下载完成目标目录 |
| `storage.temp_dir` | string | `""` | 路径（空 = 与目标同目录） | `KAKERA_TEMP_DIR` | Tier 2 | 未完成 `.part` 文件统一暂存目录；跨卷时完成后原子复制提交 |
| `storage.state_dir` | string | `".kakera"`（模板设 `"./state"`） | 路径 | `KAKERA_STATE_DIR` | Tier 1, ReadOnly | SQLite 状态库目录 |
| `storage.db_name` | string | `"kakera.db"` | 单文件名，不含 `/` `\` `..` | `KAKERA_DB_NAME` | Tier 1, ReadOnly | SQLite 数据库文件名（WAL 模式） |
| `storage.part_suffix` | string | `".part"` | 须以 `.` 开头且 POSIX/Windows 安全 | `KAKERA_PART_SUFFIX` | Tier 1, ReadOnly | 下载中暂存文件后缀 |
| `storage.disk_buffer_budget` | ByteSize | `"64M"` | `> 0` 且 `>= disk_block_size` | `KAKERA_DISK_BUFFER_BUDGET` | Tier 2 | 全局共享写回缓冲内存预算；小内存设备可调至 `"16M"` |
| `storage.disk_block_size` | ByteSize | `"512K"` | `> 0` 且 `<= disk_buffer_budget` | `KAKERA_DISK_BLOCK_SIZE` | Tier 2 | 单块磁盘写缓冲大小 |
| `storage.duplicate_policy` | string | `"reject"` | `reject` \| `skip` \| `allow` | `KAKERA_DUPLICATE_POLICY` | Tier 2 | 重复活跃/等待任务 URI 的处理策略 |
| `storage.auto_resume` | bool | `true` | `true` \| `false` | `KAKERA_AUTO_RESUME` | Tier 1, ReadOnly, StartupOnly | 启动或崩溃恢复后是否自动续传未完成任务 |
| `storage.history_max_items` | int | `0` | `>= 0`（`0` 禁用） | `KAKERA_STORAGE_HISTORY_MAX_ITEMS` | Tier 2 | 历史记录最大保留条数（仅清 DB 记录，不删磁盘文件） |
| `storage.history_max_age_days` | int | `0` | `>= 0`（`0` 禁用） | `KAKERA_STORAGE_HISTORY_MAX_AGE_DAYS` | Tier 2 | 历史记录最大保留天数 |
| `storage.history_cleanup_scope` | string | `"completed"` | `completed` \| `all_stopped` | `KAKERA_STORAGE_HISTORY_CLEANUP_SCOPE` | Tier 2 | 自动清理范围：仅已完成，或含 error/removed 在内的所有已停止任务 |
| `storage.history_cleanup_interval` | Duration | `"1h"` | `>= 1s` | `KAKERA_STORAGE_HISTORY_CLEANUP_INTERVAL` | Tier 2 | 历史清理任务巡检周期 |
| `storage.disk_space_min_free` | ByteSize | `"0"` | `>= 0`（`0` 禁用） | `KAKERA_STORAGE_DISK_SPACE_MIN_FREE` | Tier 2 | 低磁盘空间守护阈值（如 `"2G"`）；可用空间低于此值自动暂停活跃下载 |
| `storage.disk_space_check_interval` | Duration | `"30s"` | `>= 1s` | `KAKERA_STORAGE_DISK_SPACE_CHECK_INTERVAL` | Tier 2 | 磁盘剩余空间检查间隔 |

---

### 3.3 `log`（日志级别、格式与滚动）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `log.level` | string | `"info"` | `debug` \| `info` \| `warn` \| `error` | `KAKERA_LOG_LEVEL` | Tier 2 | 日志输出级别（支持在线热调至 `debug` 排障） |
| `log.format` | string | `"text"` | `text` \| `json` | `KAKERA_LOG_FORMAT` | Tier 2 | 文本或结构化 JSON 日志 |
| `log.file` | string | `""` | 文件路径（空 = 输出到 `stderr`） | `KAKERA_LOG_FILE` | Tier 2, Privileged | 日志文件路径；启用后按 `max_size` 自动轮转 |
| `log.max_size` | ByteSize | `"50M"` | `> 0` | `KAKERA_LOG_MAX_SIZE` | Tier 2 | 单个日志文件触发轮转的体积上限 |
| `log.max_backups` | int | `3` | `>= 0` | `KAKERA_LOG_MAX_BACKUPS` | Tier 2 | 保留的历史归档日志文件数 |

---

### 3.4 `network`（DNS / DoH、HTTP/3、Cookie 与 `.netrc`）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `network.dns_servers` | `[]string` | `[]` | `host:port` 列表（Env 用逗号分隔） | `KAKERA_DNS_SERVERS` | Tier 2 | 自定义 UDP/TCP DNS 上游服务器 |
| `network.doh_url` | string | `""` | `https://...` DoH 端点 | `KAKERA_DOH_URL` | Tier 2 | DNS-over-HTTPS（RFC 8484）解析地址 |
| `network.ip_preference` | string | `"auto"` | `auto` \| `ipv4_first` \| `ipv6_first` \| `ipv4_only` \| `ipv6_only`（亦接受 `-` 写法） | `KAKERA_IP_PREFERENCE` | Tier 2, Deferred | IP 协议栈解析与拨号偏好 |
| `network.enable_http3` | bool | `true` | `true` \| `false` | `KAKERA_ENABLE_HTTP3` | Tier 2 | 启用 HTTP/3（QUIC）并自动回退 HTTP/2 / HTTP/1.1 |
| `network.cookies_file` | string | `""` | Netscape / JSON Cookie 文件路径 | `KAKERA_NETWORK_COOKIES_FILE` | Tier 2, Privileged | 启动加载并在 `SIGHUP` 时热重载的文件层 Cookie（不覆盖内存导入层） |
| `network.netrc_enabled` | bool | `false` | `true` \| `false` | `KAKERA_NETWORK_NETRC_ENABLED` | Tier 2 | 启用 `.netrc` 自动凭据查找（HTTP/WebDAV/FTP 回退，默认关闭） |
| `network.netrc_path` | string | `""` | 显式 `.netrc` 路径（空 = 探测 `$HOME/.netrc` 与 `_netrc`） | `KAKERA_NETWORK_NETRC_PATH` | Tier 2, Privileged | 自定义 `.netrc` 文件位置 |

---

### 3.5 `proxy`（全局代理、`no_proxy` 与规则路由）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `proxy.all_proxy` | string | `""` | `http://` \| `https://` \| `socks5://` \| `socks5h://`（可含认证） | `KAKERA_ALL_PROXY` | Tier 2, Secret | 全局唯一默认代理入口（单任务/分类可通过 `proxy_override` 设为 `"direct"` 或指定代理 URL） |
| `proxy.no_proxy` | `[]string` | `[]` | 域名、后缀、IP 或 CIDR（Env 逗号分隔） | `KAKERA_NO_PROXY` | Tier 2 | 直连豁免列表 |
| `proxy.rules` | `[]Rule` | `[]` | 顺序匹配，首条命中生效 | — | Tier 2, Secret | 细粒度规则代理路由（经由 `/kakera/api/v1/config` 热更新，字段见下表） |

**`proxy.rules[]` 单条规则字段**：

| 字段 | 类型 | 必填 | 取值与说明 |
| :--- | :--- | :---: | :--- |
| `kind` | string | 是 | `domain_suffix`（域名后缀）、`keyword`（域名关键字）、`cidr`（IP/CIDR）、`default`（兜底规则） |
| `pattern` | string | 非 `default` 必填 | 匹配模式；`kind: "default"` 时**必须为空** |
| `action` | string | 是 | `direct`（直连）或 `proxy`（走代理） |
| `proxy_url` | string | `action: "proxy"` 时必填 | 代理地址；`action: "direct"` 时**必须为空** |

> 若配置了 `proxy.rules` 但未包含 `default` 规则，且同时配置了 `proxy.all_proxy`，Kakera 会自动将 `proxy.all_proxy` 追加为兜底默认规则。

---

### 3.6 `schedule`（分时段全局限速计划）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `schedule.enabled` | bool | `false` | `true` \| `false` | Tier 2 | 是否启用分时段限速调度 |
| `schedule.default_limit` | ByteRate | `"0"` | `>= 0`（`"0"` 不限速） | Tier 2 | 未命中任何时间窗口时的全局下载限速 |
| `schedule.windows` | `[]Window` | `[]` | 时间窗口列表 | Tier 2 | 按星期与 `HH:MM` 匹配的时间段限速 |

**`schedule.windows[]` 单窗口字段**：
- `days`（`[]string`，可选，空表示每天）：支持 `sun`/`sunday`、`mon`/`monday`、`tue`/`tues`/`tuesday`、`wed`/`wednesday`、`thu`/`thur`/`thurs`/`thursday`、`fri`/`friday`、`sat`/`saturday`。
- `start`（string，必填）：`HH:MM` 格式（`00:00`–`23:59`）。
- `end`（string，必填）：`HH:MM` 格式（支持 `24:00` 表示午夜结束）。
- `limit`（ByteRate，可选，默认 `"0"`）：窗口内全局下载限速（如 `"10M"`）。

> **瞬态覆写与优先级语义**：`schedule` 仅通过内核内存瞬态接口（`SetDynamicDownloadLimit`）生效，**不会改写 `runtime_config` / SQLite 持久表**；禁用 `schedule` 或关闭守护进程时必清瞬态覆写。若 `download.max_overall_download_limit` 来源为 `env` 或 `cli`（Env/CLI 锁定），定时限速会跳过覆写并输出告警日志。实际生效限速可在 `GET /kakera/api/v1/stats`（`effective_download_limit` / `effective_upload_limit`）与 qB 传输接口查看，而 `GET /kakera/api/v1/config` 始终反映持久基准配置。

---

### 3.7 `bt` 与 `bt.anti_leech`（BitTorrent 与反吸血）

#### `bt` 基础配置

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `bt.enabled` | bool | `true` | `true` \| `false` | Tier 2, Deferred | 是否启用 BitTorrent 引擎 |
| `bt.listen_port` | int | `26881` | `0`–`65535`（`0` 随机端口） | Tier 2, Deferred | BT TCP/UDP（uTP/DHT）监听端口 |
| `bt.enable_dht` | bool | `true` | `true` \| `false` | Tier 2, Deferred | 公开种子 DHT（BEP-27 私有种子强制关闭） |
| `bt.enable_pex` | bool | `true` | `true` \| `false` | Tier 2, Deferred | 公开种子 PEX（私有种子强制关闭） |
| `bt.enable_lpd` | bool | `false` | `true` \| `false` | Tier 2, Deferred | 局域网本地节点发现（私有种子强制关闭） |
| `bt.enable_port_forwarding` | bool | `true` | `true` \| `false` | Tier 2, Deferred | 公开种子 UPnP/NAT-PMP 端口转发（私有种子强制关闭） |
| `bt.peer_id_prefix` | string | `"-KK0100-"` | `1`–`20` 可打印字符 | Tier 2, Deferred | BEP-20 Peer ID 前缀 |
| `bt.user_agent` | string | `"Kakera/0.1.0"` | `<= 256` 字符 | Tier 2, Deferred | BT 客户端 User-Agent 与扩展握手标识 |
| `bt.tracker_subscribe_urls` | `[]string` | `[]` | `http(s)://` URL 列表 | Tier 2 | 公开 Tracker 列表订阅 URL（私有种子自动跳过） |
| `bt.tracker_refresh_interval` | Duration | `"24h"` | `> 0` | Tier 2 | 公开 Tracker 列表刷新周期 |

#### `bt.anti_leech`（公开种子 4 阶段反吸血防护）

> 反吸血策略**仅作用于公开种子**，BEP-27 私有种子自动绕过。

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `bt.anti_leech.enabled` | bool | `false` | `true` \| `false` | Tier 2 | 反吸血总开关 |
| `bt.anti_leech.mode` | string | `"ban"` | `ban` \| `log_only` | Tier 2 | `ban` 实际封禁断开；`log_only` 仅观测写指标与日志 |
| `bt.anti_leech.ban_ttl` | Duration | `"24h"` | `1s`–`720h` | Tier 2 | 动态封禁有效期（IPv4 `/32`、IPv6 `/64`） |
| `bt.anti_leech.persist_bans` | bool | `true` | `true` \| `false` | Tier 2 | 将动态封禁持久化至 SQLite，重启自动恢复 |
| `bt.anti_leech.use_builtin_rules` | bool | `true` | `true` \| `false` | Tier 2 | 启用内置常见吸血客户端 PeerID/名称规则 |
| `bt.anti_leech.ignore_private_ips` | bool | `true` | `true` \| `false` | Tier 2 | 豁免回环/RFC1918/链路本地私网地址（不豁免 CGNAT `100.64.0.0/10`） |
| `bt.anti_leech.strict_tit_for_tat` | bool | `true` | `true` \| `false` | Tier 2, Deferred | 禁用公开客户端激进上传（严格一报还一报） |
| `bt.anti_leech.stall_upload_pause_enabled` | bool | `true` | `true` \| `false` | Tier 2 | 启用下载停滞时的上传自动暂停保护 |
| `bt.anti_leech.stall_upload_timeout` | Duration | `"10m"` | `1s`–`24h` | Tier 2 | 连续无下载进展触发上传暂停的时长 |
| `bt.anti_leech.stall_upload_min_bytes` | ByteSize | `"64M"` | `16K`–`1024G` | Tier 2 | 触发上传暂停前的最低已上传字节数 |
| `bt.anti_leech.progress_cheat_enabled` | bool | `true` | `true` \| `false` | Tier 2 | 启用跨重连进度作弊检测（倒退/停滞/超额上传） |
| `bt.anti_leech.min_torrent_size` | ByteSize | `"32M"` | `16K`–`1024G` | Tier 2 | 触发进度作弊检测的最小种子体积 |
| `bt.anti_leech.min_upload_bytes` | ByteSize | `"32M"` | `16K`–`1024G` | Tier 2 | 触发进度停滞/超额检测的最小上传量 |
| `bt.anti_leech.max_unreported_bytes` | ByteSize | `"64M"` | `16K`–`1024G` | Tier 2 | 容许的最大未汇报进度字节上限 |
| `bt.anti_leech.max_progress_diff` | float64 | `0.10` | `(0, 1]` | Tier 2 | 容许的上传量与汇报进度最大差值比例 |
| `bt.anti_leech.max_rewind_diff` | float64 | `0.05` | `(0, 1]` | Tier 2 | 容许的进度回退阈值（超过即判 `progress_rewind`） |
| `bt.anti_leech.max_upload_ratio` | float64 | `1.10` | `[1.0, 100.0]` | Tier 2 | 对单一 Peer 累计上传超过种子体积此倍数即判 `excessive_upload` |
| `bt.anti_leech.allowed_cidrs` | `[]string` | `[]` | 最多 `4096` 条 IP/CIDR | Tier 2 | 白名单 IP / CIDR（跳过所有反吸血拦截） |
| `bt.anti_leech.blocked_cidrs` | `[]string` | `[]` | 最多 `4096` 条 IP/CIDR | Tier 2 | 静态黑名单 IP / CIDR |
| `bt.anti_leech.allowed_peer_ids` | `[]string` | `[]` | 最多 `512` 条（支持 `re:` 正则） | Tier 2 | 白名单 PeerID 前缀或正则 |
| `bt.anti_leech.blocked_peer_ids` | `[]string` | `[]` | 最多 `512` 条（支持 `re:` 正则） | Tier 2 | 黑名单 PeerID 前缀或正则 |
| `bt.anti_leech.allowed_client_names` | `[]string` | `[]` | 最多 `512` 条（支持 `re:` 正则） | Tier 2 | 白名单客户端名称子串或正则 |
| `bt.anti_leech.blocked_client_names` | `[]string` | `[]` | 最多 `512` 条（支持 `re:` 正则） | Tier 2 | 黑名单客户端名称子串或正则 |
| `bt.anti_leech.rule_subscribe_urls` | `[]string` | `[]` | 最多 `16` 个 `http(s)://` URL | Tier 2 | 外部反吸血规则集订阅 URL（支持 JSON、文本与 PeerGuardian 范围） |
| `bt.anti_leech.rule_refresh_interval` | Duration | `"6h"` | `1m`–`720h` | Tier 2 | 外部反吸血规则集定时刷新间隔 |

---

### 3.8 `webui`（内嵌与外部前端）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `webui.enabled` | bool | `true` | `true` \| `false` | `KAKERA_WEB_UI` | Tier 1 | 是否在 `/` 托管 WebUI |
| `webui.dir` | string | `""` | 静态目录路径（空 = 内嵌 WebUI） | `KAKERA_WEB_UI_DIR` | Tier 1, Privileged | 外部 WebUI 静态资源目录（如 AriaNg）；设非空且未显式禁用 `webui.enabled` 时自动开启 |

---

### 3.9 `api`（原生 API v1、Metrics 与 pprof）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `api.enabled` | bool | `true` | `true` \| `false` | `KAKERA_API_ENABLED` | Tier 1 | 启用 `/kakera/api/v1/*`（`/kakera/*` 其余未匹配路径返回标准 JSON `404`；禁用后 `/metrics` 与 `/debug/pprof/*` 同步关闭；`/healthz` 不受影响） |
| `api.enable_metrics` | bool | `true` | `true` \| `false` | `KAKERA_ENABLE_METRICS` | Tier 1 | 启用 Prometheus `GET /metrics`（受 `server.secret` 的 `Authorization: Bearer` 鉴权保护） |
| `api.enable_pprof` | bool | `false` | `true` \| `false` | `KAKERA_ENABLE_PPROF` | Tier 1, Privileged | 按需开启 `/debug/pprof/*`；生产环境默认关闭 |

---

### 3.10 `compat`（Aria2 / qBittorrent / Transmission 兼容插件）

三大外部兼容协议均作为平等的边缘 `http.Handler` 插件挂载于主监听器，默认全部关闭并支持热重载：
- **独立凭据（零回退）**：各插件只认各自独立凭据（`compat.aria2.secret` / `compat.qbittorrent.password` / `compat.transmission.password`），**绝不回退至 `server.secret`**。
- **非回环 Fail-Closed 鉴权**：当 `server.listen_addr` 为**非回环地址**且任意兼容插件 `enabled: true` 时，其对应凭据**必须为非空**，否则启动与热重载一律返回 `config.ErrInvalidConfig` 拒绝；仅在回环监听下允许空密码用于本地开发。

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `compat.aria2.enabled` | bool | `false` | `true` \| `false` | `KAKERA_COMPAT_ARIA2_ENABLED` | Tier 1 | 启用 Aria2 JSON-RPC 2.0 边缘兼容插件（HTTP POST & WebSocket） |
| `compat.aria2.path_prefix` | string | `""` | 可选（留空或以 `/` 开头不以 `/` 结尾，≤128B） | `KAKERA_COMPAT_ARIA2_PATH_PREFIX` | Tier 1, Privileged | 挂载前缀（留空直接暴露 `/jsonrpc`；自定义如 `"/compat/aria2"` 则暴露 `/compat/aria2/jsonrpc`） |
| `compat.aria2.secret` | string | `""` | 非回环且启用时必填（独立凭据，不回退 `server.secret`） | `KAKERA_COMPAT_ARIA2_SECRET` | Tier 1, Privileged, Secret | Aria2 RPC `token:<secret>` 独立密钥（建议经由环境变量注入） |
| `compat.aria2.allow_shutdown` | bool | `false` | `true` \| `false` | `KAKERA_COMPAT_ARIA2_ALLOW_SHUTDOWN` | Tier 1, Privileged | 是否允许 `aria2.shutdown` / `aria2.forceShutdown` 关闭主进程（默认禁止） |
| `compat.qbittorrent.enabled` | bool | `false` | `true` \| `false` | `KAKERA_COMPAT_QBITTORRENT_ENABLED` | Tier 1 | 启用 qBittorrent WebUI API v2 兼容插件 |
| `compat.qbittorrent.path_prefix` | string | `""` | 可选（留空或以 `/` 开头不以 `/` 结尾，≤128B） | `KAKERA_COMPAT_QBITTORRENT_PATH_PREFIX` | Tier 1, Privileged | 挂载前缀（留空直接暴露 `/api/v2/*`；自定义如 `"/qb"` 则暴露 `/qb/api/v2/*`） |
| `compat.qbittorrent.username` | string | `"admin"` | 启用时非空，不含 `:`，≤128B | `KAKERA_COMPAT_QBITTORRENT_USERNAME` | Tier 1 | 登录用户名 |
| `compat.qbittorrent.password` | string | `""` | 非回环且启用时必填（独立凭据，不回退 `server.secret`） | `KAKERA_COMPAT_QBITTORRENT_PASSWORD` | Tier 1, Privileged, Secret | 登录密码（建议经由环境变量注入） |
| `compat.transmission.enabled` | bool | `false` | `true` \| `false` | `KAKERA_COMPAT_TRANSMISSION_ENABLED` | Tier 1 | 启用 Transmission RPC 兼容插件 |
| `compat.transmission.path_prefix` | string | `""` | 可选（留空或以 `/` 开头不以 `/` 结尾，≤128B） | `KAKERA_COMPAT_TRANSMISSION_PATH_PREFIX` | Tier 1, Privileged | 挂载前缀（留空直接暴露 `/transmission/rpc`；自定义如 `"/tr"` 则暴露 `/tr/transmission/rpc`） |
| `compat.transmission.username` | string | `"admin"` | 启用时非空，不含 `:`，≤128B | `KAKERA_COMPAT_TRANSMISSION_USERNAME` | Tier 1 | HTTP Basic 用户名 |
| `compat.transmission.password` | string | `""` | 非回环且启用时必填（独立凭据，不回退 `server.secret`） | `KAKERA_COMPAT_TRANSMISSION_PASSWORD` | Tier 1, Privileged, Secret | HTTP Basic 密码（建议经由环境变量注入） |

> **保留前缀与有效路由不交约束（`internal/routeprefix`）**：原生 API 退避至 `/kakera/api/v1/*`，系统仅保留 **`/kakera`、`/healthz`、`/metrics`、`/debug`** 及其子路径。各兼容插件允许留空 `path_prefix: ""`（直接使用协议标准根路径 `/jsonrpc`、`/api/v2/*`、`/transmission/rpc`，彼此天然不冲突）或配置非重复自定义前缀；所有兼容层的有效挂载路由必须两两子树不交。

---

### 3.11 `automation`（Watch Directory、RSS 与 Auto-Relocate）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `automation.enabled` | bool | `false` | `true` \| `false` | `KAKERA_AUTOMATION_ENABLED` | Tier 2 | 自动化模块总开关（须为 `true` 才会启动 Watch、RSS 或 Auto-Relocate） |
| `automation.watch.enabled` | bool | `false` | `true` \| `false` | `KAKERA_AUTOMATION_WATCH_ENABLED` | Tier 2 | 目录监听子开关 |
| `automation.watch.poll_interval` | Duration | `"10s"` | `>= 1s` | `KAKERA_AUTOMATION_WATCH_POLL_INTERVAL` | Tier 2 | 目录扫描周期 |
| `automation.watch.settle_delay` | Duration | `"2s"` | `>= 0s` | `KAKERA_AUTOMATION_WATCH_SETTLE_DELAY` | Tier 2 | 文件写入防抖静置时长（大小与 mtime 稳定满此时长后才处理） |
| `automation.watch.max_file_size` | ByteSize | `"10M"` | `(0, 32M]` | `KAKERA_AUTOMATION_WATCH_MAX_FILE_SIZE` | Tier 2 | 单个监听文件体积上限 |
| `automation.watch.dirs` | `[]WatchDir` | `[]` | 最多 `64` 个监听目录 | — | Tier 1, Privileged | 监听目录清单（字段见下表） |
| `automation.rss.enabled` | bool | `false` | `true` \| `false` | `KAKERA_AUTOMATION_RSS_ENABLED` | Tier 2 | RSS 订阅子开关 |
| `automation.rss.default_interval` | Duration | `"15m"` | `>= 1m` 且 `>= min_interval` | `KAKERA_AUTOMATION_RSS_DEFAULT_INTERVAL` | Tier 2 | 未单独指定轮询周期的 Feed 默认间隔 |
| `automation.rss.min_interval` | Duration | `"1m"` | `>= 30s` | `KAKERA_AUTOMATION_RSS_MIN_INTERVAL` | Tier 2 | 单个 Feed 允许设置的最小轮询周期 |
| `automation.rss.fetch_timeout` | Duration | `"30s"` | `>= 1s` | `KAKERA_AUTOMATION_RSS_FETCH_TIMEOUT` | Tier 2 | 拉取单个 Feed 的 HTTP 超时 |
| `automation.rss.max_feed_bytes` | ByteSize | `"4M"` | `(0, 16M]` | `KAKERA_AUTOMATION_RSS_MAX_FEED_BYTES` | Tier 2 | 单个 Feed XML 响应体上限 |
| `automation.rss.max_concurrent_fetches` | int | `3` | `1`–`16` | `KAKERA_AUTOMATION_RSS_MAX_CONCURRENT_FETCHES` | Tier 2 | 最大并发拉取 Feed 数 |
| `automation.rss.max_items_per_feed` | int | `200` | `1`–`2000` | `KAKERA_AUTOMATION_RSS_MAX_ITEMS_PER_FEED` | Tier 2 | 单次解析单 Feed 最大处理条目数 |
| `automation.rss.seen_retention_days` | int | `90` | `1`–`3650` | `KAKERA_AUTOMATION_RSS_SEEN_RETENTION_DAYS` | Tier 2 | 已见条目去重记录保留天数 |
| `automation.relocate.enabled` | bool | `false` | `true` \| `false` | `KAKERA_AUTOMATION_RELOCATE_ENABLED` | Tier 2 | 通用文件自动重定位子开关 |
| `automation.relocate.poll_interval` | Duration | `"15s"` | `[1s, 24h]` | `KAKERA_AUTOMATION_RELOCATE_POLL_INTERVAL` | Tier 2 | 自动重定位周期对账轮询间隔 |
| `automation.relocate.event_debounce` | Duration | `"2s"` | `[0s, 5m]` | `KAKERA_AUTOMATION_RELOCATE_EVENT_DEBOUNCE` | Tier 2 | 任务状态/缺文件事件唤醒的防抖合并窗口 |
| `automation.relocate.settle_delay` | Duration | `"0s"` | `[0s, 10m]` | `KAKERA_AUTOMATION_RELOCATE_SETTLE_DELAY` | Tier 2 | 全局候选目录文件稳定等待时长（可被单条规则覆写） |
| `automation.relocate.http_timeout` | Duration | `"15s"` | `[1s, 5m]` | `KAKERA_AUTOMATION_RELOCATE_HTTP_TIMEOUT` | Tier 2 | `http_json` 定位器默认单次请求超时 |
| `automation.relocate.max_response_bytes` | ByteSize | `"4M"` | `(0, 16M]` | `KAKERA_AUTOMATION_RELOCATE_MAX_RESPONSE_BYTES` | Tier 2 | `http_json` 响应体与 `file_json` 文件默认最大读取字节数 |
| `automation.relocate.history_retention_days` | int | `90` | `[1, 3650]` | `KAKERA_AUTOMATION_RELOCATE_HISTORY_RETENTION_DAYS` | Tier 2 | SQLite `relocate_history` 审计历史自动清理保留天数 |
| `automation.relocate.rules` | `[]Rule` | `[]` | 最多 `64` 条，每条 `1..16` 个定位器 | — | Tier 2, Privileged, Secret (`SecretComposite`) | 通用文件自动重定位规则清单（支持 WebUI / API 已鉴权编辑持久化与 `[REDACTED]` 密钥安全保活） |

**`automation.watch.dirs[]` 单目录字段**：

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `id` | string | *必填* | 目录唯一标识（仅允许 `[a-zA-Z0-9._-]`，≤64B） |
| `path` | string | *必填* | 监听目录路径（各目录不可重复） |
| `enabled` | bool | `true` | 是否启用此目录 |
| `recursive` | bool | `false` | 是否递归扫描子目录（最大深度 `4`） |
| `map_subdirs_to_category` | bool | `false` | 将一级子目录名自动映射为任务分类 |
| `auto_create_category` | bool | `false` | 映射的分类不存在时是否自动创建 |
| `category` | string | `""` | 默认归属分类 |
| `tags` | `[]string` | `[]` | 默认附加标签列表 |
| `save_dir` | string | `""` | 覆盖保存目录 |
| `paused` | bool | `false` | 入队后初始是否保持暂停 |
| `on_success` | string | `"rename"` | 成功后处理：`rename`（加 `.added`）\| `move`（移至 `.processed/`）\| `delete` \| `keep` |
| `on_error` | string | `"rename"` | 失败/部分失败后处理：`rename`（加 `.failed`）\| `move`（移至 `.failed/`）\| `keep`（不支持 `delete`） |
| `patterns` | `[]string` | `[".torrent",".magnet",".urls",".txt"]` | 匹配扩展名列表（须以 `.` 开头，最多 32 项） |

**`automation.relocate.rules[]` 规则简要说明**：
- 每条规则包含唯一 `id`（`[a-zA-Z0-9._-]+`，≤64B）、`enabled`（默认 `true`）、`match`（须至少指定 `source_prefixes`、`categories`、`tags` 之一，默认 `protocols: ["bt"]`、`states: ["seeding", "error:not_found"]`）、`source_check`（`any_missing` \| `all_missing` \| `always`）、`verify_mode`（`auto` \| `quick_hash` \| `full_hash` \| `size`）、可选 `settle_delay`、有序 `locators`（`1..16` 项，支持 `path_rewrite` / `http_json` / `file_json` / `local_scan`）及 `action`（`auto_resume` / `resume` / `dry_run`）。
- 权限与凭据安全：`automation.relocate.rules` 归属 **`Tier 2 + Privileged + SecretComposite`**，支持通过已鉴权的 WebUI / API / CLI 持久化编辑，敏感 `headers` 对外脱敏为 `[REDACTED]` 并在编辑保存时安全回填；推荐使用 `header_env` / `query_env` 引用严格白名单前缀 **`KAKERA_RELOCATE_SECRET_*`** 的环境变量注入凭据。
- 完整规则 Schema、模板变量与第三方服务开箱配方（OpenList / Radarr / Sonarr / rclone NDJSON / 自研 API / Push Hints）请参阅 **[自动重定位指南（auto-relocate.md）](auto-relocate.md)**。

---

### 3.12 `streaming`（HLS 直播录制与 DASH 多轨）

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `streaming.dash_enabled` | bool | `true` | `true` \| `false` | `KAKERA_STREAMING_DASH_ENABLED` | Tier 2 | 启用静态 VOD MPEG-DASH 引擎 |
| `streaming.track_selection` | string | `"default"` | `default` \| `all` \| `video_only` | `KAKERA_STREAMING_TRACK_SELECTION` | Tier 2 | HLS/DASH 多轨选择策略 |
| `streaming.audio_languages` | `[]string` | `[]` | 最多 64 项 BCP-47 代码（支持 `*`） | `KAKERA_STREAMING_AUDIO_LANGUAGES` | Tier 2 | 首选音轨语言顺序（如 `["zh","ja","en"]`） |
| `streaming.subtitle_languages` | `[]string` | `[]` | 最多 64 项 BCP-47 代码（支持 `*`） | `KAKERA_STREAMING_SUBTITLE_LANGUAGES` | Tier 2 | 首选字幕语言顺序 |
| `streaming.hls_live_max_duration` | Duration | `"0s"` | `>= 0s`（`0s` 不限） | `KAKERA_STREAMING_HLS_LIVE_MAX_DURATION` | Tier 2 | HLS 直播录制最大时长，达限后优雅封盘完成 |
| `streaming.hls_live_max_bytes` | ByteSize | `"0"` | `>= 0`（`"0"` 不限） | `KAKERA_STREAMING_HLS_LIVE_MAX_BYTES` | Tier 2 | HLS 直播录制最大总字节数，达限后优雅封盘完成 |
| `streaming.hls_live_stall_timeout` | Duration | `"60s"` | `>= 5s` | `KAKERA_STREAMING_HLS_LIVE_STALL_TIMEOUT` | Tier 2 | 直播播放列表停更超时（已有录制数据时正常交付） |
| `streaming.hls_live_from_start` | bool | `false` | `true` \| `false` | `KAKERA_STREAMING_HLS_LIVE_FROM_START` | Tier 2 | `false` 从尾部 3 分片开始；`true` 从当前窗口最旧分片开始 |

---

### 3.13 `hooks`（Shell Hook 契约与 Webhook 重试）

#### YAML 字段

| YAML 键 | 类型 | 默认值 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| `hooks.on_download_start` | string | `""` | Tier 2, Privileged | 任务开始时执行的脚本路径 |
| `hooks.on_download_pause` | string | `""` | Tier 2, Privileged | 任务暂停时执行的脚本路径 |
| `hooks.on_download_stop` | string | `""` | Tier 2, Privileged | 任务停止/移除时执行的脚本路径 |
| `hooks.on_download_complete` | string | `""` | Tier 2, Privileged | 任务完成时执行的脚本路径 |
| `hooks.on_download_error` | string | `""` | Tier 2, Privileged | 任务出错时执行的脚本路径 |
| `hooks.on_bt_download_complete` | string | `""` | Tier 2, Privileged | BT 任务下载完成（进入做种或结束）时执行的脚本路径 |
| `hooks.shell_timeout` | Duration | `"30s"` | Tier 2 | 单个 Shell 脚本执行超时（`> 0`） |
| `hooks.webhooks` | `[]Webhook` | `[]` | Tier 2, Secret | Webhook 推送目标列表（见下） |

**`hooks.webhooks[]` 字段**：
- `url`（string，必填）：`http://` 或 `https://` 目标地址。
- `secret`（string，可选）：非空时附加请求头 `X-Kakera-Signature-256: sha256=<hex>`（`HMAC-SHA256(secret, raw_json_body)`）。
- `headers`（`map[string]string`，可选）：附加自定义 HTTP 头。
- `events`（`[]string`，可选，空表示订阅全部 6 类事件）：支持 `on-download-start`、`on-download-pause`、`on-download-stop`、`on-download-complete`、`on-download-error`、`on-bt-download-complete`（下划线写法同样支持）。
- `timeout`（Duration，默认 `"10s"`）：单次请求超时。
- `max_retries`（int，默认 `3`，范围 `0`–`100`）：失败重试次数（仅对网络错误及 HTTP `408`/`429`/`5xx` 重试，不重试 `400`/`401`/`403`/`404`）。
- `retry_base_wait`（Duration，默认 `"500ms"`）：指数退避初始间隔（`base * 2^attempt`，上限 `30s`）。

#### Shell Hook 调用契约
- **位置参数**：`$1` = `TaskID`（定长 16 位小写 hex），`$2` = 已选文件数，`$3` = 首个已选文件的完整路径。
- **环境隔离（防密钥泄露）**：子进程**不继承**守护进程的 `KAKERA_SECRET`、`KAKERA_COMPAT_*` 等敏感环境变量，仅透传基础白名单（`PATH`/`HOME`/`USER`/`LOGNAME`/`TMPDIR`/`TEMP`/`TMP`/`LANG`/`LC_ALL`/`LC_CTYPE`/`TZ` 及 Windows 对应项），并额外注入 10 个已脱敏变量：
  `KAKERA_HOOK`、`KAKERA_TASK_ID`、`KAKERA_TASK_NAME`、`KAKERA_CATEGORY`、`KAKERA_TAGS`（逗号拼接）、`KAKERA_TARGET_DIR`、`KAKERA_FILE_COUNT`、`KAKERA_FIRST_FILE`、`KAKERA_ERROR_KIND`、`KAKERA_ERROR_MESSAGE`（旧变量已移除）。

#### Webhook 请求头与载荷示例
- 固定头：`Content-Type: application/json`、`User-Agent: Kakera-hook`、`X-Kakera-Hook: <event>`，及可选 `X-Kakera-Signature-256: sha256=<hmac-hex>`。
- JSON 体示例（`task_id` 为 16 位小写 hex 字符串，规避 JS 53-bit 截断；`files[].index` 统一 0-based；`error_kind` 为领域错误枚举字符串，无错为空串）：
```json
{
  "hook": "on-download-complete",
  "task_id": "0123456789abcdef",
  "name": "ubuntu-24.04.iso",
  "category": "linux",
  "tags": ["iso"],
  "target_dir": "/var/lib/kakera/downloads",
  "files": [
    {
      "index": 0,
      "path": "/var/lib/kakera/downloads/ubuntu-24.04.iso",
      "rel_path": "ubuntu-24.04.iso",
      "length": 1073741824,
      "completed_length": 1073741824,
      "selected": true
    }
  ],
  "error_kind": "",
  "error_message": "",
  "occurred_at": "2026-12-26T12:00:00Z"
}
```

---

### 3.14 `extproto`（S3 与 SFTP 默认凭据）

| YAML 键 | 类型 | 默认值 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| `extproto.s3.endpoint` | string | `""` | Tier 2 | 自定义 S3 兼容端点（如 MinIO / R2 的 `https://...`） |
| `extproto.s3.region` | string | `""`（运行时缺省 `us-east-1`） | Tier 2 | SigV4 签名 Region |
| `extproto.s3.access_key_id` | string | `""` | Tier 2 | Access Key ID |
| `extproto.s3.secret_access_key` | string | `""` | Tier 2, Secret | Secret Access Key |
| `extproto.s3.use_path_style` | bool | `false` | Tier 2 | 启用 Path-Style 寻址（MinIO 等自建对象存储常需开启） |
| `extproto.s3.skip_verify_tls` | bool | `false` | Tier 2 | 跳过 S3 端点 TLS 证书校验（仅限内网自签名环境） |
| `extproto.sftp.known_hosts_file` | string | `""` | Tier 2, Privileged | OpenSSH `known_hosts` 路径（**SFTP 强制启用主机密钥验证，缺省 fail-closed**） |
| `extproto.sftp.username` | string | `""` | Tier 2 | SFTP 默认用户名 |
| `extproto.sftp.password` | string | `""` | Tier 2, Secret | SFTP 默认密码 |
| `extproto.sftp.private_key_file` | string | `""` | Tier 2, Privileged | SSH 私钥路径 |
| `extproto.sftp.passphrase` | string | `""` | Tier 2, Secret | 加密 SSH 私钥的解密口令 |

---

### 3.15 `download`（全局默认下载选项）

> 注意：全部 23 项 `download.*` 字段已并入统一 163 字段 `runtime_config`（均属 `Tier 2`，可通过 `/kakera/api/v1/config`、WebUI 与 `kakera config set` 在线热修改）。全局默认保存/临时目录与全局代理已统一收敛至 `storage.dir`、`storage.temp_dir` 与 `proxy.all_proxy`；`out`、`checksum`、`select_file` 仅允许单任务作用域，`proxy_override` 仅允许单任务与分类作用域；`max_concurrent_downloads`、`max_overall_download_limit`、`max_overall_upload_limit` 仅允许全局作用域。

| YAML 键 | 类型 | 默认值 | 约束 / 取值 | 对应环境变量 | 属性 | 说明 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `download.max_concurrent_downloads` | int | `5` | `1`–`1000` | `KAKERA_MAX_CONCURRENT_DOWNLOADS` | Tier 2 | 最大同时活跃下载任务数 |
| `download.max_connection_per_server` | int | `16` | `1`–`256` | `KAKERA_MAX_CONNECTION_PER_SERVER` | Tier 2 | 单任务单服务器最大连接数 |
| `download.split` | int | `16` | `1`–`256` | `KAKERA_SPLIT` | Tier 2 | 单任务并发分片数 |
| `download.min_split_size` | ByteSize | `"2M"` | `1M`–`1G` | `KAKERA_MIN_SPLIT_SIZE` | Tier 2 | 触发切分的最小区间大小 |
| `download.max_download_limit` | ByteRate | `"0"` | `>= 0` | `KAKERA_MAX_DOWNLOAD_LIMIT` | Tier 2 | 单任务下载限速（`"0"` 不限） |
| `download.max_overall_download_limit` | ByteRate | `"0"` | `>= 0` | `KAKERA_MAX_OVERALL_DOWNLOAD_LIMIT` | Tier 2 | 全局总下载限速（`"0"` 不限；Env/CLI 设定时锁定，不被 `schedule` 覆写） |
| `download.max_upload_limit` | ByteRate | `"0"` | `>= 0` | `KAKERA_MAX_UPLOAD_LIMIT` | Tier 2 | 单任务上传限速（`"0"` 不限） |
| `download.max_overall_upload_limit` | ByteRate | `"0"` | `>= 0` | `KAKERA_MAX_OVERALL_UPLOAD_LIMIT` | Tier 2 | 全局总上传限速（`"0"` 不限） |
| `download.lowest_speed_limit` | ByteRate | `"0"` | `>= 0` | `KAKERA_LOWEST_SPEED_LIMIT` | Tier 2 | 最低速度保护阈值（`"0"` 关闭） |
| `download.header` | `[]string` | `[]` | `"Name: value"` 格式 | — | Tier 2, Secret | 全局默认 HTTP 请求头列表（对外响应与日志自动脱敏敏感头值） |
| `download.user_agent` | string | `"Kakera/0.1.0"` | `<= 4096B` | `KAKERA_USER_AGENT` | Tier 2 | 默认 HTTP User-Agent |
| `download.referer` | string | `""` | `<= 4096B` | `KAKERA_REFERER` | Tier 2, Secret | 默认 HTTP Referer（对外响应与日志自动脱敏） |
| `download.seed_ratio` | float64 | `1.0` | `>= 0`（`0` 表示持续做种至满足 `seed_time`） | `KAKERA_SEED_RATIO` | Tier 2 | BT 分享率达标停止做种阈值 |
| `download.seed_time` | SeedTime | `"unlimited"` | `"unlimited"` 或 `>= 0s`（`"0s"` 下载完即停，`"60m"` 做种 60 分钟） | `KAKERA_SEED_TIME` | Tier 2 | BT 最长做种时长 |
| `download.max_tries` | int | `5` | `0`–`1000000`（`0` 无限重试） | `KAKERA_MAX_TRIES` | Tier 2 | 瞬态错误最大重试次数 |
| `download.retry_wait` | Duration | `"5s"` | `0s`–`600s` | `KAKERA_RETRY_WAIT` | Tier 2 | 重试基础等待时间 |
| `download.timeout` | Duration | `"60s"` | `1s`–`600s` | `KAKERA_TIMEOUT` | Tier 2 | I/O 读写超时 |
| `download.connect_timeout` | Duration | `"30s"` | `1s`–`600s` | `KAKERA_CONNECT_TIMEOUT` | Tier 2 | 建连超时 |
| `download.auto_file_renaming` | bool | `true` | `true` \| `false` | `KAKERA_AUTO_FILE_RENAMING` | Tier 2 | 目标同名冲突时自动追加序号重命名 |
| `download.allow_overwrite` | bool | `false` | `true` \| `false` | `KAKERA_ALLOW_OVERWRITE` | Tier 2 | 是否允许覆盖已存在目标文件 |
| `download.continue` | bool | `true` | `true` \| `false` | `KAKERA_CONTINUE` | Tier 2 | 是否启用断点续传 |
| `download.check_certificate` | bool | `true` | `true` \| `false` | `KAKERA_CHECK_CERTIFICATE` | Tier 2 | 是否校验 HTTPS 服务端 TLS 证书 |
| `download.bt_sequential` | bool | `false` | `true` \| `false` | `KAKERA_BT_SEQUENTIAL` | Tier 2 | 默认开启 BT 顺序下载 |

---

## 4. 安全与生产配置建议

1. **公网/局域网暴露必设密钥（非回环 Fail-Closed）**：只要 `server.listen_addr` 非回环（如 `0.0.0.0`），请务必通过环境变量 `KAKERA_SECRET` 设置高强度随机密钥（否则 API 暴露且 `Privileged` 字段因 `callerAuthenticated=false` 拒绝在线修改）；同时，任何已启用的 `compat.*` 插件必须配置各自的非空独立凭据，否则启动与热重载会 Fail-Closed 拒绝。
2. **凭据不写入仓库配置**：将 `KAKERA_SECRET`、`KAKERA_COMPAT_ARIA2_SECRET`、`KAKERA_COMPAT_QBITTORRENT_PASSWORD`、`KAKERA_COMPAT_TRANSMISSION_PASSWORD`、`KAKERA_RELOCATE_SECRET_*`、`KAKERA_ALL_PROXY` 等放在 systemd `EnvironmentFile`（权限 `0600`）或 Docker `.env` / Secret 中，不要提交进 `kakera.yaml`。
3. **小内存设备调优**：在 256–512 MiB 内存的路由器或轻量容器上，将 `storage.disk_buffer_budget` 设为 `"16M"`、`storage.disk_block_size` 设为 `"256K"`，可将高并发峰值 `VmHWM` 压至约 `64 MiB` 仍保持高吞吐。
4. **精细限制 CORS**：对外提供 WebUI 时，若由独立域名访问，请将 `server.cors_allow_origin` 设为明确的来源（如 `"https://dl.example.com"`），或设为 `""` 完全禁用 CORS 响应头。
