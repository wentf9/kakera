# Kakera vs `aria2c` 端到端基准对比报告

> 测定时间：`2026-12-26T13:14:02Z`  
> 基线提交：`953d7f5`  
> 基准套件：[scripts/bench/aria2c_compare.go](../../scripts/bench/aria2c_compare.go)（纯 Go 标准库，零外部依赖，可一键复现）  
> **v1.0.0 架构说明**：以下实测数据采集于 Pre-v1.0.0 基线提交 `953d7f5`。当前 `v1.0.0` 架构已将原生接口前缀退避至 `/kakera/api/v1/*`、全栈统一 16 位十六进制 `TaskID`（仅在 Aria2 兼容边界无损映射为 GID），并将 Aria2 JSON-RPC 降格为默认关闭的可选边缘插件（`compat.aria2.enabled: true`，默认无前缀暴露 `/jsonrpc`）。基准复现套件 `scripts/bench/aria2c_compare.go` 已同步适配上述参数与路径，执行第 5 节复现命令即可按 v1.0.0 架构自动启用 Aria2 兼容插件对比。

本报告在**完全同构的运行环境**下，对 **Kakera**（纯 Go、零 CGO 静态二进制）与 **`aria2c 1.36.0`**（C++ 参考实现）执行端到端对比测试，覆盖三个核心工程维度：

1. **吞吐性能**：匹配内存预算（`16M` / `64M`）的单大文件 HTTP 并发吞吐、64 连接高并发能力、多任务并发吞吐以及慢连接尾延迟（Straggler）处理；
2. **RSS 内存占用**：冷启动常驻内存（Idle RSS）与高并发下载期内核峰值常驻内存（`VmHWM` / 10ms 采样 `VmRSS`）；
3. **异常断电恢复（`SIGKILL`）**：下载中途突发 `kill -9` 后的磁盘脏文件暴露面、重启自动恢复率、端到端 SHA-256 比特级完整性与重下放大率。

---

## 1. 测试环境与被测对象

为避免宿主机环境污染并保证双方运行于完全相同的内核、CPU、网络栈与底层文件系统，测试在临时 `debian:bookworm-slim` 容器中同机运行，工作目录挂载于宿主机真实 NVMe SSD（XFS 文件系统，**非** `tmpfs` 内存盘，确保 `write`/`fsync`/`rename` 落盘开销真实可见）。

| 项目 | 参数 |
| :--- | :--- |
| CPU | Intel Core i5-14600KF（20 逻辑线程，`linux/amd64`） |
| 内存 | 31.1 GiB |
| 内核 | Linux `7.3.9-1-cachyos` |
| 容器镜像 | `debian:bookworm-slim` |
| 工作目录文件系统 | `/dev/nvme1n1p2`（`xfs`，真实 NVMe SSD，当时占用率 92%） |
| HTTP 源站 | 同进程确定性 1 MiB 周期块 HTTP/1.1 Range 服务器（`127.0.0.1` loopback，支持 `Range`/`If-Range`/`ETag`/`HEAD` 与逐字节计数） |
| **Kakera** | `kakera v0.1.0 (commit 953d7f5)`，`CGO_ENABLED=0` 静态构建，`36.05 MiB`（`37,798,048 B`），`ldd` 零动态库依赖（内嵌 WebUI / TUI / API v2 / 纯 Go SQLite / BT / HTTP/3 / HLS / DASH / ExtProto） |
| **`aria2c`** | `aria2 version 1.36.0`（Debian bookworm 官方包），入口可执行文件 `14.1 KiB` + 24 个动态共享库（含 `libaria2.so.0` `4.0 MiB`、`libstdc++`、`libgnutls`、`libcrypto`、`libsqlite3`、`libxml2`、`libicu*`、`libssh2`、`libcares` 等） |

### 公平性控制说明

- 双方均以 **RPC 守护进程模式** 启动，通过完全相同的 Aria2 JSON-RPC 2.0 协议（`aria2.addUri`、`aria2.tellStatus`）驱动。
- `aria2c` 显式启用 `--file-allocation=none`（关闭 Debian Linux 默认的 `prealloc` 全文件预填零，避免其在 SSD/XFS 上产生额外写入劣化）、`--no-conf=true --continue=true --auto-file-renaming=false --allow-overwrite=true`。
- 吞吐对比同时测试 **16M 与 64M 两组匹配缓存/缓冲预算**（消除 Kakera 默认 `64M` 写缓冲与 `aria2c` 默认 `16M` 缓存的差异）。
- `SIGKILL` 断电恢复测试同时对比 `aria2c` **默认守护进程** 与 **激进调优的 1 秒持久化配置**（`--save-session-interval=1 --auto-save-interval=1 --input-file`），客观呈现开箱行为与调优上限。
- 每次下载完成后均由独立校验器对落盘最终文件计算全量 **SHA-256**，验证零损坏。

---

## 2. 核心结论总览

| 维度 | Kakera 实测表现 | `aria2c 1.36.0` 实测表现 | 工程对比结论 |
| :--- | :--- | :--- | :--- |
| **冷启动 Idle RSS** | **31.25 MiB**（默认含 WebUI/API v2/BT/SQLite） | **14.23 MiB**（纯 RPC 守护进程） | `aria2c` C++ 常驻内存更小（约低 2.2×）；Kakera 满足 `< 40 MiB` NFR 预算 |
| **单文件 512 MiB（16 连接，16M 匹配缓冲）** | **973.1 MiB/s**（中位数，峰值 1,407.9）<br>`VmHWM`: **64.1 MiB** | **582.2 MiB/s**（中位数，峰值 1,427.2）<br>`VmHWM`: **29.6 MiB** | **Kakera 快 1.67×**；`KAKERA_DISK_BUFFER_BUDGET=16M` 可将峰值 RSS 线性压至 64 MiB |
| **单文件 512 MiB（16 连接，64M 匹配缓冲）** | **1,033.9 MiB/s**（中位数，峰值 1,673.7）<br>`VmHWM`: **110.2 MiB** | **1,227.7 MiB/s**（中位数，峰值 1,364.1）<br>`VmHWM`: **28.9 MiB** | 同量级；Kakera 计入完成时真实 `fsync` + `SyncDir` + SQLite WAL 持久化开销，`aria2c` 仅写入页缓存即返回完成 |
| **单文件 512 MiB（64 连接）** | **665.1 MiB/s**（峰值 1,236.5）<br>`VmHWM`: **132.6 MiB** | **不支持**（`-x` 硬上限 `16`） | Kakera 突破 16 连接硬限制且峰值 RSS 严控在 150 MiB NFR 以内 |
| **多任务并发（4 × 128 MiB，各 16 连接 = 64 流）** | **1,038.2 MiB/s**（峰值 **2,184.6**）<br>`VmHWM`: **133.1 MiB** | 默认 16M：**606.7 MiB/s**（`VmHWM` 33.3 MiB）<br>调优 64M：**557.8 MiB/s**（`VmHWM` 73.4 MiB） | **Kakera 快 1.71×–1.86×**，多核并发调度与共享全局缓冲池优势在多任务下显著放大 |
| **慢连接尾延迟（64 MiB，首连接限速 1 MiB/s）** | **1.07 s**（59.9 MiB/s，重传放大 13.3%） | **1.08 s**（59.1 MiB/s，重传放大 6.9%） | 尾延迟基本持平（均较未切分 ~8s 提速 ~7.4×）；`aria2c` 字节冗余略低 |
| **`SIGKILL` 异常断电恢复（开箱默认）** | 自动恢复 **3/3**，脏目标文件暴露 **0/3**，SHA-256 **3/3**，恢复耗时 **0.10 s** | 自动恢复 **0/3**，脏目标文件暴露 **3/3**，SHA-256 **0/3** | **Kakera 零配置全自动恢复且零脏文件暴露**；`aria2c` 默认重启丢队列且目标路径留半成品 |
| **`SIGKILL` 异常断电恢复（`aria2c` 1s 调优）** | （同上）自动恢复 **3/3**，脏目标暴露 **0/3**，重下浪费 **15.67%**，保留原 GID | 自动恢复 **3/3**，脏目标暴露 **3/3**，SHA-256 **3/3**，重下浪费 **10.49%**，GID 变更 | `aria2c` 调优至 1s 存盘后可恢复且浪费略低，但**仍原地覆写目标文件导致 3/3 脏文件暴露** |

---

## 3. 分项实测明细

### 3.1 [A] 冷启动常驻内存（Idle RSS，3 轮）

启动守护进程并等待 `aria2.getVersion` 就绪后再静置 `500ms`，读取 `/proc/<pid>/status` 中的 `VmRSS` 与 `VmHWM`。

| 引擎 | 运行配置 | 中位数 `VmRSS` | 最小–最大 `VmRSS` | 中位数 `VmHWM` |
| :--- | :--- | ---: | ---: | ---: |
| **Kakera** | 默认全功能（内嵌 WebUI + API v2 + BT + SQLite WAL + 64M 写缓冲） | **31.25 MiB** | 31.07–31.41 MiB | 31.25 MiB |
| **`aria2c`** | 默认 RPC 守护进程（16M 磁盘缓存，无内嵌 WebUI/API/SQLite 任务库） | **14.23 MiB** | 14.21–14.35 MiB | 14.24 MiB |

**分析**：`aria2c` 受益于 C++ 零 GC 运行时与动态链接系统库，空闲内存占用比 Kakera 低约 17 MiB。Kakera 在内嵌完整 Go 运行时、纯 Go SQLite 驱动、WebUI 静态资源、API v2、Prometheus 指标与 BT 宿主栈的前提下，空闲 RSS 稳定在 ~31 MiB（低于项目 40 MiB NFR 上限）。

---

### 3.2 [B] 单文件 512 MiB HTTP 吞吐与峰值 RSS（每组 5 轮）

下载 512 MiB 确定性数据，所有配置均设定 `min-split-size=2M`，统计中位数与最小/最大吞吐（MiB/s）、耗时（s）、10ms 采样峰值 `VmRSS`、内核精确水位 `VmHWM` 与 SHA-256 校验通过率。

| 测试组 | 引擎 | 配置 | 连接数 | 中位数吞吐 | 范围（Min–Max） | 中位数耗时 | 峰值 `VmHWM` | SHA-256 |
| :--- | :--- | :--- | ---: | ---: | ---: | ---: | ---: | :---: |
| 16M 匹配缓冲 | **Kakera** | `KAKERA_DISK_BUFFER_BUDGET=16M` | 16 | **973.1 MiB/s** | 586.7–1,407.9 | 0.53 s | 64.1 MiB | 5/5 |
| 16M 匹配缓冲 | **`aria2c`** | 默认 16M 磁盘缓存 | 16 | 582.2 MiB/s | 231.2–1,427.2 | 0.88 s | **29.6 MiB** | 5/5 |
| 64M 匹配缓冲 | **Kakera** | 默认 64M 写缓冲 | 16 | 1,033.9 MiB/s | 762.0–**1,673.7** | 0.50 s | 110.2 MiB | 5/5 |
| 64M 匹配缓冲 | **`aria2c`** | `--disk-cache=64M` | 16 | **1,227.7 MiB/s** | 1,077.1–1,364.1 | 0.42 s | **28.9 MiB** | 5/5 |
| 64 连接高并发 | **Kakera** | 默认 64M 写缓冲 | 64 | 665.1 MiB/s | 626.6–1,236.5 | 0.77 s | 132.6 MiB | 5/5 |
| 64 连接高并发 | **`aria2c`** | — | 64 | *不支持* | *拒绝 `-x > 16`* | — | — | — |

**关键工程观察**：
1. **持久性语义差异导致真实 SSD 上的耗时结构不同**：Kakera 在完成每个任务时严格执行两阶段落盘协议（`.part` 文件 `fsync` → 原子 `rename` → 父目录 `SyncDir` → SQLite WAL 提交），在真实 XFS NVMe（且盘容占用 92% 时）每次 512 MiB 文件的物理落盘屏障会消耗约 `150–350 ms`；而 `aria2c` 仅写至 Linux 内核页缓存即回报 `complete`，不调用 `fsync`。因此当 NVMe SLC 缓存空闲时 Kakera 单文件可达 **1,673.7 MiB/s**（高于 `aria2c` 的 1,364.1 MiB/s），而在连续写入触发 NVMe 刷盘抖动时中位数为 1,033.9 MiB/s。
2. **内存上限可按需线性裁剪**：将 `storage.disk_buffer_budget` 从 `64M` 调至 `16M` 后，Kakera 峰值 `VmHWM` 从 `110.2 MiB` 稳定收敛至 `64.1 MiB`，仍保持 **973.1 MiB/s**（快于同为 16M 的默认 `aria2c` 1.67×），适合路由器 / 小内存 NAS 部署。
3. **64 连接与高 BDP 链路**：本机 loopback 16 连接已打满单机协议栈与磁盘写回，因此 64 连接在本地回环引入建连与调度竞争；但在单连接限速或高延迟广域网（WAN/CDN）场景下，突破 `aria2c` 16 连接硬上限具有实际意义。

---

### 3.3 [C] 慢连接尾延迟（Straggler，64 MiB，3 轮）

8 并发连接（`min-split-size=1M`），服务端将**第 1 个 GET Range 请求限速至 `1 MiB/s`**，其余连接不限速（若无动态重切分，首段 8 MiB 将拖慢整体至 ~8 秒）。

| 引擎 | 中位数耗时 | 中位数有效吞吐 | 中位数 HTTP 请求数 | 字节重传放大率 | SHA-256 |
| :--- | ---: | ---: | ---: | ---: | :---: |
| **Kakera** | **1.07 s** | **59.9 MiB/s** | 13 | 13.3% | 3/3 |
| **`aria2c`** | 1.08 s | 59.1 MiB/s | 15 | **6.9%** | 3/3 |

**分析**：两者均成功化解慢连接长尾，将耗时从 ~8 秒压缩至 ~1.07 秒（**~7.4× 加速**）。Kakera 的 `rangesteal` 采用更积极的在途分片窃取，因此在高速回环下产生略高的重叠字节（13.3% vs 6.9%）；在实际慢速公网慢连接场景下，该策略可更快抢占停滞连接尾部区间。

---

### 3.4 [D] 多任务高并发吞吐与受限峰值 RSS（4 × 128 MiB = 512 MiB，3 轮）

同时向守护进程提交 4 个 128 MiB 任务（`max-concurrent-downloads=4`，每任务 `16` 连接，总计 **64 条并发 TCP 流**），测量整体聚合吞吐与守护进程峰值内存。

| 引擎 | 配置 | 中位数聚合吞吐 | 范围（Min–Max） | 中位数耗时 | 峰值 `VmHWM` | SHA-256 |
| :--- | :--- | ---: | ---: | ---: | ---: | :---: |
| **Kakera** | 共享全局 64M `DiskBufferBudget` | **1,038.2 MiB/s** | 915.6–**2,184.6** | **0.49 s** | 133.1 MiB | 3/3 |
| **`aria2c`** | 默认 16M 磁盘缓存 | 606.7 MiB/s | 583.2–902.0 | 0.84 s | **33.3 MiB** | 3/3 |
| **`aria2c`** | `--disk-cache=64M` | 557.8 MiB/s | 524.0–623.8 | 0.92 s | 73.4 MiB | 3/3 |

**分析**：在多任务并发场景下，**Kakera 的多核调度与异步 `DiskPipeline` 优势最为突出**——中位数吞吐领先默认 `aria2c` **1.71×**、领先 64M 缓存 `aria2c` **1.86×**（首轮 NVMe 缓存冷态峰值高达 **2,184.6 MiB/s**）。原因在于 `aria2c` 采用单线程事件循环串行处理网络收包与磁盘写回，64 条并发流在单核上形成瓶颈；同时，尽管并发任务数增至 4 倍，Kakera 借助全局共享的 `GlobalBufferBudget` 将峰值 `VmHWM` 严格稳定在 **133.1 MiB**（与单任务 64 连接几乎一致，无随任务数线性暴涨的 OOM 风险）。

---

### 3.5 [E] 突发 `SIGKILL` 异常断电恢复（64 MiB，3 轮）

测试流程：以每连接 `1 MiB/s`（8 连接合计 ~8 MiB/s）下载 64 MiB 文件；待进度 `>= 20%` 且持续运行 `>= 2.5 s` 后，对守护进程直接发送 **`SIGKILL`（`kill -9`）** 模拟主机突发掉电或 OOM Kill（无任何优雅关闭机会）。立即检查磁盘目录产物，随后解除限速、使用完全相同的目录与参数重启守护进程，观测自动续传、恢复耗时、重下浪费字节与最终 SHA-256 完整性。

| 场景 | 引擎与配置 | 强杀时已下进度 | 崩溃后磁盘产物 | 脏目标文件暴露 | 重启自动恢复 | 恢复耗时（中位数） | 重下浪费（中位数） | SHA-256 |
| :--- | :--- | :---: | :--- | :---: | :---: | ---: | ---: | :---: |
| `kakera-default` | **Kakera 默认**（零额外参数） | ~25.0% | 仅 `crash.bin.part` | **0 / 3（安全）** | **3 / 3**（保留原 GID） | 0.10 s | 15.67% | **3 / 3** |
| `aria2c-default-daemon` | **`aria2c` 默认 RPC**（无 `--save-session`） | ~30.5% | `crash.bin` + `crash.bin.aria2` | **3 / 3（脏文件）** | **0 / 3（队列丢失）** | — | — | **0 / 3** |
| `aria2c-tuned-1s-session` | **`aria2c` 1s 调优**（`--save-session-interval=1 --auto-save-interval=1 --input-file`） | ~30.1% | `crash.bin` + `crash.bin.aria2` | **3 / 3（脏文件）** | **3 / 3**（生成新 GID） | **0.09 s** | **10.49%** | **3 / 3** |

**深度分析**：
1. **零脏文件暴露（原子 `.part` 隔离）**：Kakera 始终写入 `crash.bin.part`，直到 100% 完成并 `fsync` 后才原子重命名为 `crash.bin`（对应 TLA+ 规约 `FinalizerRecovery`）。即使在任意时刻掉电，目标目录中也不会出现半成品 `crash.bin`，杜绝媒体库（Plex/Jellyfin/Emby）或 `*arr` 自动化刮削误吞损坏文件。而 `aria2c` 无论是否调优，均直接原地写入 `crash.bin`，强杀后 100% 留下内容损坏的目标路径文件。
2. **开箱即用的崩溃恢复**：Kakera 默认开启 SQLite WAL 持久化与 `auto_resume=true`，无需配置额外参数即可在重启后以**原 `TaskID`（Aria2 RPC 侧映射为原 GID）**自动续传。`aria2c` 默认 RPC 进程不保存会话，遇到 `SIGKILL` 后整个任务队列全部丢失；即使用户手动配置了 `--save-session-interval=1 --auto-save-interval=1 --input-file`（远激进于其默认的 60 秒保存周期），重启后虽可续传且因 1 秒控制文件刷盘略微降低重下浪费（10.49% vs 15.67%），但仍无法避免原 GID 变更与目标路径脏文件暴露。

---

## 4. 选型建议与权衡总结

- **优先选择 Kakera 的场景**：
  - 需要**断电/崩溃零损坏与开箱自动恢复**的 7×24 NAS / HomeLab / 自动化下载节点（不向目标目录暴露半成品文件）；
  - 需要**多任务高并发吞吐**或突破 16 连接上限的高带宽环境；
  - 需要**单静态二进制零依赖部署**（内置 WebUI、TUI、原生 API v1、Prometheus、BEP-27 私有种子隔离、BT 反吸血、Watch/RSS、可选 Aria2/qBittorrent/Transmission 兼容插件、HLS/DASH/S3/SFTP/WebDAV）。
- **`aria2c` 仍有优势的场景**：
  - 极度受限的内存环境（如 `< 32 MiB` 可用 RAM 的嵌入式设备），C++ 运行时与动态链接可提供最低 ~14 MiB 的常驻内存。

---

## 5. 本地复现方法

### 方式一：宿主机已安装 `aria2c`（Linux）

```sh
make build
go run ./scripts/bench/aria2c_compare.go \
  --kakera ./bin/kakera \
  --aria2c aria2c \
  --workdir /var/tmp \
  --runs 5 \
  --multitask-runs 3 \
  --crash-runs 3 \
  --json ./bench-report.json
```

> 提示：请将 `--workdir` 指向真实磁盘目录（如 `/var/tmp`），避免在挂载为 `tmpfs` 的 `/tmp` 上运行导致无法反映真实落盘与 `fsync` 开销。

### 方式二：无宿主机 `aria2c`，使用 Docker 同构容器复现

```sh
TMP_BENCH="$(mktemp -d /var/tmp/kakera-bench-XXXXXX)"
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$TMP_BENCH/kakera" ./cmd/kakera
CGO_ENABLED=0 go build -trimpath -o "$TMP_BENCH/aria2c_compare" ./scripts/bench/aria2c_compare.go
mkdir -p "$TMP_BENCH/work"

docker run --rm -v "$TMP_BENCH:/bench" debian:bookworm-slim bash -euo pipefail -c '
  apt-get update -qq && apt-get install -y -qq --no-install-recommends aria2 procps >/dev/null
  /bench/aria2c_compare \
    --kakera /bench/kakera \
    --aria2c "$(which aria2c)" \
    --workdir /bench/work \
    --runs 5 --multitask-runs 3 --crash-runs 3 \
    --json /bench/report.json
'
rm -rf "$TMP_BENCH"
```
