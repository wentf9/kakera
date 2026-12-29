# Kakera

**纯 Go、零 CGO 高并发下载引擎：断电安全原子落盘、内嵌 WebUI / TUI、可选 Aria2 / qBittorrent / Transmission 兼容插件，并经六层形式化验证守护。**

[English](README.md) | 简体中文

[![CI](https://github.com/wentf9/kakera/actions/workflows/ci.yml/badge.svg)](https://github.com/wentf9/kakera/actions/workflows/ci.yml)
[![Release](https://github.com/wentf9/kakera/actions/workflows/release.yml/badge.svg)](https://github.com/wentf9/kakera/actions/workflows/release.yml)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

---

## 核心特性

- **单静态二进制、零 CGO（`CGO_ENABLED=0`）**：零运行时动态库依赖，纯 Go SQLite（WAL 模式），三模块工作区将可嵌入纯调度内核 `core/` 与宿主实现严格隔离，支持 9 平台确定性交叉发布（`linux` / `darwin` / `windows` / `freebsd`）。
- **开箱即用的崩溃安全存储**：基于 `os.Root` 的 `core/osfs` 沙箱、`.part` 隔离写入 + `fsync` + 父目录 `SyncDir` + 原子重命名、全局内存写回预算（`GlobalBufferBudget`），遭遇 `SIGKILL` 突发断电后重启自动恢复，绝不向目标目录暴露半成品脏文件。
- **全协议下载矩阵**：
  - **HTTP/1.1、HTTP/2、HTTP/3（QUIC）**：`RangeSteal` 多连接/多镜像动态分片窃取、运行期链接与 Header 热替换（`hotswap`）、双层 RFC 6265 Cookie 存储（文件 + 内存热重载）、`.netrc` 与防 XXE Metalink v4/v3 解析。
  - **BitTorrent / Magnet**：BEP-27 私有种子物理隔离（强制关闭 DHT/PEX/LPD/端口转发/公开 Tracker 订阅）、按文件优先级与顺序下载、外部 Tracker 订阅，以及 4 阶段反吸血防护（SQLite 动态封禁持久化 + 外部黑名单订阅）。
  - **流媒体**：HLS（`.m3u8`、AES-128-CBC 解密、`#EXT-X-MEDIA` 多音轨/WebVTT 字幕、直播/Event 滑动窗口并发录制与优雅结束保存 `finish`）与静态 VOD MPEG-DASH（`.mpd`，对 DRM 与动态流 fail-closed 拒收）。
  - **扩展协议**：S3（SigV4）、WebDAV/WebDAVS、FTP/FTPS、SFTP v3，统一支持多连接分片窃取、单任务多文件递归下载与非连续断点续传。
- **多接入层与 HomeLab / `*arr` 生态**：
  - **原生 REST & SSE API v1**（`/kakera/api/v1/*`，`/kakera/*` 永久专属，向兼容层彻底让出 `/api/*` 等根路径）：严格拒绝未知键、仅 `Authorization: Bearer` 鉴权、RFC 7396 `null` 清除覆盖、`GET /kakera/api/v1/config` 下发统一 163 字段 `schema` 元数据、Prometheus `/metrics`、按需 `/debug/pprof/*` 与统一分层配置热重载（`SIGHUP` / API / WebUI）。
  - **内嵌 WebUI**（`go:embed`，纯 `/kakera/api/v1/*` + SSE、163 字段 Schema 驱动统一配置面板、支持英/简中/繁中/日 4 种语言）、**Bubble Tea v2 TUI**（`kakera tui`）与完整 **CLI**（支持类 `aria2c <url>` 前台直下模式 `kakera get` 及双模式 `import-session`）。
  - **可选边缘兼容插件**（默认均关闭，默认无前缀直出标准路径、同时支持配置非重复自定义 `path_prefix`，配独立凭据与非回环 Fail-Closed 鉴权）：**Aria2 JSON-RPC 2.0**（`/jsonrpc`，HTTP + WebSocket + `system.multicall`，默认 `allow_shutdown: false`，通过未修改官方 AriaNg 1.3.15 Chrome CDP E2E 测试并开箱兼容 Aria2 Explorer 浏览器插件）、**qBittorrent WebUI API v2**（`/api/v2/*`）与 **Transmission RPC**（`/transmission/rpc`），直接对接 Sonarr / Radarr / Prowlarr / Lidarr。
  - **NAS / PT 自动化**：任务分类与标签、Watch Directory 目录自动入队、RSS / Atom / RDF / Torznab 订阅与 Smart Episode 智能剧集去重，以及内置零厂商耦合**通用文件自动重定位（Auto-Relocate，`automation.relocate`）**（事件防抖 + 周期对账、4 类正交定位器 + Push Hints、密码学 BT Piece SHA-1 校验，零额外 Sidecar 容器与零双倍磁盘空间）。
- **六层形式化与工程验证体系（L0–L5）**：8 份纯标准库 Lean 4 规约（`specs/lean/`）、7 份协议阶 TLA+ 规约（`docs/tla/`，`defects=0`、`open boundary_gaps=0`）、9 项定制 `tools/kakeravet` 静态分析器、`-race`/`synctest`/`goleak`/TCK/Fuzz、万级种子 DST 确定性仿真及进程/浏览器 E2E。

---

## 与 `aria2c 1.36.0` 端到端基准对比摘要

双方在同构 `debian:bookworm-slim` 容器与宿主机真实 XFS NVMe 磁盘（非 `tmpfs`）下实测。完整环境、测试方法、全量数据与一键复现步骤见 [docs/benchmarks/aria2c-comparison.md](docs/benchmarks/aria2c-comparison.md) 及 [scripts/bench/aria2c_compare.go](scripts/bench/aria2c_compare.go)。

| 对比场景 | Kakera（`v0.1.0` 基线 `953d7f5`，静态二进制） | `aria2c 1.36.0` | 核心结论 |
| :--- | :--- | :--- | :--- |
| **冷启动 Idle RSS** | **31.25 MiB**（含 WebUI / 原生 API / BT / SQLite） | **14.23 MiB**（纯 RPC 进程） | `aria2c` 空闲内存更低；Kakera 稳低于 40 MiB NFR 上限 |
| **单文件 512 MiB（16 连接，16M 缓冲）** | **973.1 MiB/s**（`VmHWM` 64.1 MiB） | **582.2 MiB/s**（`VmHWM` 29.6 MiB） | 匹配 16M 缓冲下 **Kakera 快 1.67×**，峰值内存可随预算线性下调 |
| **多任务 4×128 MiB（64 并发流）** | **1,038.2 MiB/s**（峰值 **2,184.6**，`VmHWM` 133.1 MiB） | **606.7 MiB/s**（16M）/ **557.8 MiB/s**（64M） | 多核调度 + 共享全局写缓冲，**Kakera 快 1.71×–1.86×** 且峰值内存有界 |
| **`SIGKILL` 中途强杀（开箱默认）** | 自动恢复 **3/3**，脏目标暴露 **0/3**，SHA-256 **3/3** | 自动恢复 **0/3**，损坏目标文件暴露 **3/3** | 零配置自动续传且 `.part` 隔离杜绝脏文件暴露 |
| **`SIGKILL` 中途强杀（`aria2c` 1s 调优）** | 自动恢复 **3/3**，脏目标暴露 **0/3**，保留原 `TaskID`（Aria2 RPC 侧原 GID） | 自动恢复 **3/3**，脏目标暴露 **3/3**，GID 变更 | `aria2c` 即使调优至 1s 刷盘，仍原地写入最终文件名 |

---

## 快速上手

### 源码构建

需要 **Go 1.27+**（无需 C 编译器 / CGO）：

```sh
git clone https://github.com/wentf9/kakera.git
cd kakera
make build
./bin/kakera version
```

### 启动守护进程

使用仓库根目录配置模板 [kakera.yaml](kakera.yaml) 启动：

```sh
KAKERA_SECRET="change-me" ./bin/kakera serve --config ./kakera.yaml
```

默认监听 `http://127.0.0.1:6800`，提供以下入口：

| 路径 | 用途 |
| :--- | :--- |
| `/` | 内嵌 WebUI（纯 `/kakera/api/v1/*` + SSE，亦可通过 `webui.dir` 挂载外部前端） |
| `/kakera/api/v1/*` | 原生 REST API v1 与 `/kakera/api/v1/events` SSE 实时事件流（仅 `Authorization: Bearer`；`/kakera/*` 永久专属） |
| `/healthz` | 存活健康检查（`200 OK`） |
| `/metrics` | Prometheus 指标导出（配置 `server.secret` 时需 `Authorization: Bearer`） |
| `/jsonrpc` | 可选 Aria2 JSON-RPC 2.0 兼容插件（HTTP POST 与 WebSocket；默认关闭，经 `compat.aria2.*` 启用，可选自定义 `path_prefix`） |
| `/api/v2/*`、`/transmission/rpc` | 可选 qBittorrent / Transmission 兼容插件（默认关闭，经 `compat.{qbittorrent,transmission}.*` 启用；默认无前缀，亦支持非重复自定义 `path_prefix` 与独立凭据） |

### 常用 CLI 与直下命令

```sh
# 一次性前台直下模式（类 aria2c，带实时进度条）
kakera https://example.com/archive.tar.zst -d ./downloads -s 16
kakera get magnet:?xt=urn:btih:...

# 通过 Native API v1 管理后台守护进程
export KAKERA_SECRET="change-me"
kakera add https://example.com/file.iso --category linux --tag distro
kakera add-torrent ./ubuntu.torrent --bt-sequential
kakera add-metalink ./release.meta4
kakera ls
kakera status <id>
kakera recheck <id>
kakera rm <id> --delete-files

# 启动交互式终端面板
kakera tui

# 从已有 aria2.session 导入历史队列（支持在线守护进程模式与离线 EXCLUSIVE 锁模式）
kakera import-session --api-url http://127.0.0.1:6800 /path/to/aria2.session
kakera import-session --state-dir ./state /path/to/aria2.session
```

---

## 部署指南

### Docker Compose

仓库提供非 root（`65532:65532` distroless、只读根文件系统、`cap_drop: ALL`）编排模板 [docker-compose.yml](docker-compose.yml)：

```sh
KAKERA_SECRET="change-me" docker compose up -d --build
```

启动后访问 `http://127.0.0.1:6800/`。如需对外暴露，请配合 TLS 反向代理，或在设置强口令 `KAKERA_SECRET` 后为 Docker Compose 宿主机端口映射设置 `KAKERA_HOST_ADDR=0.0.0.0`（裸机运行 `kakera serve` 时则设置 `KAKERA_LISTEN_ADDR=0.0.0.0`）。非回环监听下，所有已启用的 `compat.*` 插件必须分别配置非空独立凭据（Fail-Closed）。

### Linux systemd 服务

仓库提供安全加固版 systemd unit 模板 [deploy/systemd/kakera.service](deploy/systemd/kakera.service)：

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin kakera
sudo install -Dm755 ./bin/kakera /usr/local/bin/kakera
sudo install -d -o kakera -g kakera -m 0750 /etc/kakera
sudo install -d -o kakera -g kakera -m 0755 /var/lib/kakera/downloads
sudo install -d -o kakera -g kakera -m 0700 /var/lib/kakera/state
sudo install -o kakera -g kakera -m 0640 ./kakera.yaml /etc/kakera/kakera.yaml
sudo install -Dm644 ./deploy/systemd/kakera.service /etc/systemd/system/kakera.service
sudo systemctl daemon-reload
sudo systemctl enable --now kakera.service

# 不中断活跃下载热重载 YAML 配置
sudo systemctl reload kakera.service
```

---

## 用户文档

- **[用户文档导航](docs/guide/README.md)**
  - **[功能详细介绍](docs/guide/features.md)** — 核心架构、断电安全、全协议矩阵、反吸血、流媒体、自动化与 `*arr` 生态全景
  - **[完整配置参考手册](docs/guide/configuration.md)** — 全 15 节 YAML 逐字段详解、环境变量、分层优先级、热重载权限分级与 Hooks 契约
  - **[使用指南与场景实战](docs/guide/usage.md)** — 安装部署、反向代理、直下模式、CLI/TUI/WebUI 手册、`aria2c` 迁移、`*arr` 对接、Watch/RSS/Auto-Relocate 自动化、Prometheus 监控与 FAQ
  - **[自动重定位指南与第三方配方](docs/guide/auto-relocate.md)** — 内置通用 `automation.relocate` 管线、密码学 BT Piece SHA-1 校验、OpenList / Radarr / Sonarr / rclone NDJSON / 自研 API 与 Push Hints 配方及规则调试
- **[与 `aria2c` 端到端基准对比报告](docs/benchmarks/aria2c-comparison.md)**

---

## 配置说明

完整且通过严格校验（`KnownFields`）的 15 节 / 163 项统一 `runtime_config` 配置模板见 [kakera.yaml](kakera.yaml)（涵盖 `server`、`storage`、`log`、`network`、`proxy`、`schedule`、`bt`、`webui`、`api`、`compat`、`automation`、`streaming`、`hooks`、`extproto`、`download`），逐字段约束与环境变量请查阅 [完整配置参考手册](docs/guide/configuration.md)。

宿主配置优先级（6 层格，从高到低）：

```text
内存临时覆盖 > CLI 参数 > KAKERA_* 环境变量 > SQLite runtime_config 稀疏层 > kakera.yaml > 内置默认值
```

单任务下载选项另按正交的 4 层格确定性解析：`task > category > domain > global`（与 [OptionResolve.lean](specs/lean/OptionResolve.lean) 1:1 对齐），支持 RFC 7396 `null` 清除覆盖、强类型 `seed_time`（`"unlimited"` / `"0s"` / `"60m"`）与 `proxy_override`（`"direct"` / 代理 URL）。

---

## 架构与六层验证

项目采用三模块 Go 工作区（`go.work`），禁止 `replace` 指令：

- `core/`（`github.com/wentf9/kakera/core`）：纯调度内核、领域代数、状态机、`rangesteal`、`osfs` 与确定性仿真（`core/internal/sim`），可在 `GOWORK=off` 下独立验证与嵌入。
- `internal/` 与 `cmd/kakera/`：宿主驱动（含 `PRAGMA user_version = 100` 守卫的 SQLite、磁盘流水线、HTTP/BT/HLS/DASH/ExtProto 引擎、Hooks、Watch/RSS/Auto-Relocate 自动化）与接入层（统一 `httpserver` 网关、原生 API v1、内嵌 WebUI、CLI、TUI 及可选 Aria2/qBittorrent/Transmission 兼容插件）。
- `tools/kakeravet/`：自定义 `go/analysis` 静态分析器，强制执行六边形依赖矩阵、零 CGO、密钥隔离、封闭枚举穷尽与接缝防绕过。

在仓库根目录执行统一验证入口（**不要**在外部手动设置 `GOWORK=off`，`scripts/ci/verify.go` 按阶段自动管理）：

```sh
go run ./scripts/ci/verify.go --self-test
go run ./scripts/ci/verify.go --stage=hygiene
go run ./scripts/ci/verify.go --stage=gate --strict
go run ./scripts/ci/verify.go --stage=all
go run ./scripts/ci/verify.go --stage=e2e
go run ./scripts/ci/verify.go --stage=lean
```

更多细节请参阅 [docs/development/formal-abstraction-layering.md](docs/development/formal-abstraction-layering.md)、[docs/tla/README.md](docs/tla/README.md)、[specs/lean/README.md](specs/lean/README.md) 与 [docs/ROADMAP.md](docs/ROADMAP.md)。

---

## 许可证

基于 [MIT License](LICENSE) 开源。完整变更记录见 [CHANGELOG.md](CHANGELOG.md)。
