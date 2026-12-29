# Kakera 使用指南与场景实战

> 导航：[用户文档首页](README.md) · [功能介绍](features.md) · [配置参考手册](configuration.md) · **使用指南** · [自动重定位指南](auto-relocate.md)

本文档面向日常下载、服务器/NAS 部署与自动化集成场景，提供从快速启动到 CLI、TUI、WebUI、`*arr` 对接、RSS/Watch 自动化、监控与排障的完整操作指南。

---

## 目录

1. [安装与快速启动](#1-安装与快速启动)
   - [源码构建与单机启动](#11-源码构建与单机启动)
   - [Docker Compose 部署](#12-docker-compose-部署)
   - [Linux systemd 服务部署](#13-linux-systemd-服务部署)
   - [Nginx / Caddy 反向代理配置](#14-nginx--caddy-反向代理配置)
2. [前台一次性直下模式（`get` / 裸链接）](#2-前台一次性直下模式get--裸链接)
3. [守护进程 CLI 全命令手册](#3-守护进程-cli-全命令手册)
4. [交互式终端面板（`kakera tui`）](#4-交互式终端面板kakera-tui)
5. [内嵌 WebUI 与外接 AriaNg](#5-内嵌-webui-与外接-ariang)
6. [典型场景实战](#6-典型场景实战)
   - [6.1 从 `aria2c` 平滑迁移](#61-从-aria2c-平滑迁移)
   - [6.2 对接 Sonarr / Radarr / Prowlarr / Lidarr（`*arr`）](#62-对接-sonarr--radarr--prowlarr--lidarrarr)
   - [6.3 Watch Directory 与 RSS Smart Episode 自动追剧](#63-watch-directory-与-rss-smart-episode-自动追剧)
   - [6.4 PT 保种与公开种子反吸血实践](#64-pt-保种与公开种子反吸血实践)
   - [6.5 鉴权下载、过期链接热替换、HLS 直播与扩展协议](#65-鉴权下载过期链接热替换hls-直播与扩展协议)
   - [6.6 通用文件自动重定位（Auto-Relocate）](#66-通用文件自动重定位auto-relocate)
7. [API、Prometheus 监控与排障 FAQ](#7-apiprometheus-监控与排障-faq)

---

## 1. 安装与快速启动

### 1.1 源码构建与单机启动

构建需要 **Go 1.27+**（无需 C 编译器，默认 `CGO_ENABLED=0` 静态构建）：

```sh
git clone https://github.com/wentf9/kakera.git
cd kakera
make build
./bin/kakera version
```

使用仓库内置模板 [kakera.yaml](../../kakera.yaml) 启动后台守护进程：

```sh
KAKERA_SECRET="change-me" ./bin/kakera serve --config ./kakera.yaml
```

若不使用配置文件，也可直接通过命令行参数启动：

```sh
./bin/kakera serve \
  --dir ./downloads \
  --state-dir ./state \
  --listen-addr 127.0.0.1 \
  --listen-port 6800 \
  --secret "change-me"
```

启动后浏览器打开 `http://127.0.0.1:6800/` 即可进入内嵌 WebUI。

> 常用 `kakera serve` 参数还包括 `--temp-dir`、`--cors-allow-origin`、`--web-ui`、`--web-ui-dir`、`--max-concurrent-downloads`、`--log-level`、`--log-format`、`--log-file`，均可通过 `kakera serve --help` 查看。

---

### 1.2 Docker Compose 部署

仓库根目录已提供加固版 [docker-compose.yml](../../docker-compose.yml)（非 root `65532:65532` distroless 镜像、只读根文件系统、`cap_drop: ALL`）：

```sh
KAKERA_SECRET="change-me" docker compose up -d --build
```

- 默认通过 `${KAKERA_HOST_ADDR:-127.0.0.1}` 将 `6800` 绑定至宿主机 `127.0.0.1:6800`，BT 端口映射 `26881/tcp` 与 `26881/udp`。容器内监听 `0.0.0.0`（非回环），如在容器中启用任意 `compat.*` 插件，必须同时设置对应非空独立凭据环境变量（`KAKERA_COMPAT_ARIA2_SECRET` / `KAKERA_COMPAT_QBITTORRENT_PASSWORD` / `KAKERA_COMPAT_TRANSMISSION_PASSWORD`），否则容器启动会 Fail-Closed 退出。
- 如需改用宿主机目录挂载（替代命名卷），请先执行：
  ```sh
  mkdir -p ./downloads ./state
  sudo chown -R 65532:65532 ./downloads ./state
  ```
- 如需挂载自定义 `kakera.yaml`，取消 `docker-compose.yml` 中 `./kakera.yaml:/etc/kakera/kakera.yaml:ro` 与 `command:` 注释即可。

---

### 1.3 Linux systemd 服务部署

使用加固版 [deploy/systemd/kakera.service](../../deploy/systemd/kakera.service)：

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin kakera
sudo install -Dm755 ./bin/kakera /usr/local/bin/kakera
sudo install -d -o kakera -g kakera -m 0750 /etc/kakera
sudo install -d -o kakera -g kakera -m 0755 /var/lib/kakera/downloads
sudo install -d -o kakera -g kakera -m 0700 /var/lib/kakera/state
sudo install -o kakera -g kakera -m 0640 ./kakera.yaml /etc/kakera/kakera.yaml

# 将密钥写入独立环境文件（权限 0600，不落入 YAML；如启用 compat 插件且非回环监听，同步写入各自独立凭据）
echo 'KAKERA_SECRET=replace-with-strong-secret' | sudo tee /etc/kakera/kakera.env >/dev/null
sudo chown kakera:kakera /etc/kakera/kakera.env
sudo chmod 0600 /etc/kakera/kakera.env

sudo install -Dm644 ./deploy/systemd/kakera.service /etc/systemd/system/kakera.service
sudo systemctl daemon-reload
sudo systemctl enable --now kakera.service
```

修改 `/etc/kakera/kakera.yaml` 后，可**无损热重载**而不中断正在进行的下载：

```sh
sudo systemctl reload kakera.service
```

---

### 1.4 Nginx / Caddy 反向代理配置

如果通过 HTTPS 域名访问 WebUI、原生 API SSE 事件流（`/kakera/api/v1/events`）以及可选启用的 Aria2 兼容插件 WebSocket（默认 `/jsonrpc`），务必开启 WebSocket 升级并**关闭 SSE 路径的代理缓冲**：

**Nginx 示例**：

```nginx
server {
    listen 443 ssl http2;
    server_name dl.example.com;

    # TLS 证书配置省略...
    client_max_body_size 48M; # 适配大体积 .torrent / 兼容层上传

    location / {
        proxy_pass http://127.0.0.1:6800;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        # 支持可选 /jsonrpc WebSocket 升级
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_read_timeout 3600s;
    }

    location = /kakera/api/v1/events {
        proxy_pass http://127.0.0.1:6800;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header Connection "";
        proxy_buffering off;
        proxy_cache off;
        chunked_transfer_encoding off;
        proxy_read_timeout 3600s;
    }
}
```

**Caddy 示例**：

```caddyfile
dl.example.com {
    reverse_proxy 127.0.0.1:6800 {
        flush_interval -1
    }
}
```

---

## 2. 前台一次性直下模式（`get` / 裸链接）

无需先启动 `kakera serve`，可直接像 `aria2c <url>` 一样在前台下载并展示实时进度条（内部使用临时 SQLite 状态目录，退出自动清理）。以下两种写法等价：

```sh
kakera [flags] <target...>
kakera get [flags] <target...>
```

### 常用直下示例

```sh
# 1. 多连接 + 哈希校验 + 指定输出目录与文件名
kakera -d ./downloads -o ubuntu.iso -s 16 -x 16 \
  --checksum "sha-256=<64位十六进制>" \
  https://mirror1.example.com/ubuntu.iso \
  https://mirror2.example.com/ubuntu.iso

# 2. 使用 Cookie 文件或 .netrc 下载鉴权资源
kakera --load-cookies ./cookies.txt https://private.example.com/archive.tar.gz
kakera --netrc --netrc-path ~/.netrc https://files.example.com/build.zip

# 3. 磁力链 / 本地 .torrent（0-based 文件索引；支持附带 HTTP WebSeed，默认下载完即退出不做种）
kakera --bt-sequential --select-file "0,2-4" --proxy-override direct ./release.torrent https://cdn.example.com/webseed/
kakera --seed-ratio 1.5 --seed-time unlimited "magnet:?xt=urn:btih:..."

# 4. 本地 Metalink (.meta4 / .metalink) 批量下载
kakera -d ./downloads ./release.meta4

# 5. HLS 直播录制（自动限时/限量，或手动按一次 Ctrl+C 优雅保存！）
kakera --hls-live-duration 30m --hls-live-max-bytes 2G \
  https://live.example.com/stream.m3u8

# 6. 多轨 HLS / DASH 指定语言与选轨策略
kakera --track-selection all --audio-lang zh,ja --sub-lang zh \
  https://vod.example.com/manifest.mpd

# 7. 脚本集成：静默模式或输出结构化 JSON 结果
kakera --json -d /tmp https://example.com/file.bin | jq '.id, .state'
```

> **HLS 直播直下 `Ctrl+C` 行为**：录制单条活跃 HLS 直播任务时，**第一次按 `Ctrl+C`** 会自动触发优雅结束录制（排空在途分片、`fsync` 并完整落盘，以退出码 `0` 退出）；若在收尾期间**第二次按 `Ctrl+C`** 则立即强制中止退出。普通点播或多任务直下首次 `Ctrl+C` 即直接中断。

---

## 3. 守护进程 CLI 全命令手册

除 `serve`、`get`、`version`、`help` 以及离线模式的 `import-session` 外，所有客户端子命令均通过 **Native API v1**（`/kakera/api/v1/*`）与运行中的守护进程通信，支持将参数与位置参数自由混排，并共享以下连接选项：

| 参数 | 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--api-url <url>` | `KAKERA_API_URL` | `http://127.0.0.1:6800` | 守护进程地址（注：`import-session` 须显式传 `--api-url` 才进入守护进程模式） |
| `--token <secret>`（别名 `--secret`） | `KAKERA_SECRET` | `""` | `Authorization: Bearer` 认证密钥 |
| `--json` | — | `false` | 输出机器可读 JSON |
| `--color <mode>` | — | `auto` | `auto` \| `always` \| `never` |
| `--timeout <duration>` | — | `15s` | HTTP 请求超时（`100ms`–`10m`） |

推荐在终端先导出环境变量以省去重复传参：

```sh
export KAKERA_API_URL="http://127.0.0.1:6800"
export KAKERA_SECRET="change-me"
```

### 任务提交与控制

```sh
# 提交 HTTP / Magnet / HLS / DASH / FTP / SFTP / S3 / WebDAV 任务（支持多镜像与单任务代理覆写）
kakera add -d /downloads -o app.tar.gz -s 16 --max-download-limit 20M \
  --proxy-override direct \
  -H "Authorization: Bearer xxx" --load-cookies ./cookies.txt \
  --category software --tag release,linux \
  https://mirror1.example.com/app.tar.gz https://mirror2.example.com/app.tar.gz

# 提交本地 .torrent（0-based 选文件；可选 WebSeed、代理覆写、做种规则、顺序下载、入队位置）
kakera add-torrent ./movie.torrent --select-file 0-1 --bt-sequential \
  --seed-ratio 2.0 --seed-time 48h --category movies --tag 4k

# 提交本地 Metalink（可选初始暂停）
kakera add-metalink ./distro.meta4 --paused --category iso

# 列表与多维检索（支持关键字、状态、协议、分类、标签 AND 组合）
kakera ls
kakera ls --state active,pending --protocol bt --category movies --tag 4k --limit 20
kakera ls --q ubuntu --uncategorized --untagged

# 查看详情（TaskID 为定长 16 位小写十六进制）
kakera status <id>

# 暂停 / 恢复 / 重试错误任务 / 重新校验 / 结束 HLS 直播录制
kakera pause <id>              # 加 -f / --force 强制暂停
kakera resume <id>
kakera retry <id>              # 仅针对 error 状态任务
kakera retry --all             # 批量重试全部 error 任务
kakera recheck <id>            # 重新校验已完成/异常/暂停任务文件
kakera finish <id>             # 优雅停止活跃 HLS 直播录制并保存

# 删除任务（可选同时清除历史记录与删除磁盘文件）
kakera rm <id>
kakera rm <id> --purge --delete-files

# 热替换过期链接与请求头（保留已下进度）
kakera hotswap <id> -H "Referer: https://pan.example.com/" "https://new-signed-url.example.com/file.zip"
```

### 在线配置、Cookie 与 BT 反吸血管理

```sh
# 查看生效配置与来源层（支持节前缀或通配符，涵盖全部 163 项配置含 download.* 与 automation.relocate.*）
kakera config get
kakera config get storage.* download.* bt.anti_leech.*
kakera config get --overrides-only

# 在线修改并持久化（写入 SQLite runtime_config db 层，立即热生效）
kakera config set log.level=debug storage.disk_buffer_budget=32M
kakera config set download.max_concurrent_downloads=8 download.max_overall_download_limit=50M

# 仅修改内存临时层（进程重启或 reload --force 后恢复）
kakera config set --temporary log.level=debug

# 重置覆盖项（scope: all | db | runtime）
kakera config reset log.level --scope all

# 重新加载 YAML 配置（-f / --force 同步清除临时内存覆盖）
kakera config reload
kakera config reload --force

# HTTP Cookie 管理（绝不回显明文值）
kakera cookies status
kakera cookies import ./cookies.txt            # 默认 merge 合并导入内存层
kakera cookies import --replace ./cookies.txt  # 替换内存层
kakera cookies clear --domain example.com      # 清空指定域名（省略则全清）

# BT 反吸血封禁管理
kakera bt-bans ls
kakera bt-bans add 203.0.113.42 --ttl 48h --reason "manual block"
kakera bt-bans add 2001:db8:abcd:1234::/64 --ttl 24h
kakera bt-bans rm 203.0.113.42
kakera bt-bans clear
kakera bt-bans refresh                         # 立即刷新外部黑名单规则订阅
```

### 分类、标签、Watch、Auto-Relocate 与 RSS 自动化管理

```sh
# 分类管理（绑定目录、限速、代理覆写、做种、顺序下载等规则；支持 RFC 7396 null 清除）
kakera category ls
kakera category add anime -d /data/anime --max-download-limit 15M --proxy-override direct --seed-ratio 1.5 --seed-time unlimited --bt-sequential
kakera category set anime --max-upload-limit 5M --clear max_download_limit
kakera category assign <id> anime
kakera category clear <id>
kakera category rm anime

# 标签管理
kakera tag ls
kakera tag create 4k hdr remux
kakera tag add <id> 4k hdr
kakera tag del <id> hdr
kakera tag set <id> 4k remux
kakera tag set <id> --clear

# Watch Directory 检查与手动触发扫描
kakera watch status
kakera watch scan --id inbox
kakera watch history --status enqueued --limit 20

# 手动切目录与内置通用自动重定位（Auto-Relocate）运维
kakera relocate --dir /data/movies --resume <id>
kakera relocate status
kakera relocate run --rule openlist-transfer --dry-run
kakera relocate run --rule openlist-transfer --hint /data/movies/Dune
kakera relocate test --rule openlist-transfer
kakera relocate test --rule-file ./draft-rule.json --sample-file ./sample.json
kakera relocate history --rule openlist-transfer --action relocated --limit 20

# RSS 订阅源、规则、Dry-Run 试跑与条目记录
kakera rss feed add --name "OpenSub" --url "https://rss.example.com/feed.xml" \
  --interval 15m --category anime --tags auto
kakera rss feed ls
kakera rss feed refresh <feed-id>
kakera rss refresh                             # 刷新全部订阅源

kakera rss rule add --name "Frieren 1080p" --priority 50 \
  --include "Frieren.*1080p" --exclude "CAM|TS" \
  --min-size 200MiB --max-size 4GiB \
  --episode-filter "S01E01-28" --smart-episode \
  --category anime --auto-create-category --tags 1080p

# Dry-Run 试跑（零副作用：不入队、不写已见记录）
kakera rss rule test --rule-id <rule-id> --feed <feed-id>
kakera rss rule test --include "Frieren.*1080p" --smart-episode \
  --sample "[Sub] Frieren - 01 [1080p].mkv" \
  --sample "[Other] Frieren - 01 [1080p].mkv"

# 重置某条规则的智能剧集去重记录 / 查看历史条目
kakera rss rule reset-episodes <rule-id>
kakera rss items --feed <feed-id> --status enqueued --limit 30
```

---

## 4. 交互式终端面板（`kakera tui`）

```sh
kakera tui --refresh 1s
```

TUI 自动通过 SSE `/kakera/api/v1/events` 实时订阅状态变更，并辅以定时轮询兜底，支持全屏双视图与多选批量操作。

### 视图结构
- **列表视图（4 个状态 Tab）**：
  - `1:All`（全部）、`2:Active`（活跃/解析/校验/落盘/做种）、`3:Waiting`（等待/暂停）、`4:Stopped`（已完成/错误/已移除）
- **详情视图（按 `Enter` 进入，4 个子 Tab）**：
  - `1:Overview`（任务元数据、`TaskID`、目录、速率、做种比、已脱敏 URI 与 `error_kind` / 错误详情）
  - `2:Files`（0-based 文件列表，支持在线勾选/取消勾选文件及调整 BT 文件优先级）
  - `3:Peers`（BT 连接节点、客户端解码、进度与上下行速率）
  - `4:Chunks`（十六进制 Bitfield 分块热力图 `█`/`▓`/`▒`/`░` 与持久化字节段明细）

### 快捷键速查

| 作用域 | 按键 | 操作 |
| :--- | :--- | :--- |
| **全局** | `Ctrl+C` | 退出 TUI |
| **导航** | `j`/`↓`、`k`/`↑`、`g`/`Home`、`G`/`End`、`PgUp`/`PgDown` | 上下移动、跳至首/尾、翻页 |
| **Tab 切换** | `1`–`4`、`Tab`/`]`/`→`、`Shift+Tab`/`[`/`←` | 切换状态 Tab 或详情子 Tab |
| **视图与刷新** | `Enter`（列表）/ `Esc`、`Backspace`（详情）/ `R` / `q` | 进入详情 / 返回列表 / 手动刷新 / 退出 |
| **过滤与搜索** | `/`、`c`、`t`、`Esc` | 搜索框 / 轮换分类过滤 / 轮换标签过滤 / 逐层清除（先清选中→清搜索→清分类标签） |
| **多选（列表）** | `Space`、`A` | 勾选当前行 / 全选（或全不选）当前可见行 |
| **任务操作** | `a`、`h`、`p`、`r`、`v`、`C`、`T` | 添加 URI / 热替换 URI / 暂停 / 恢复 / 重新校验 / 改分类 / 改标签（支持批量） |
| **删除与清理** | `d`、`D`、`X` | 删除任务 / 删除任务并删文件（二次确认）/ 彻底清除已终止历史（二次确认） |
| **文件控制（详情 `Files`）** | `Space`、`+`/`=`、`-` | 切换文件选中状态 / 提高或降低 BT 文件优先级（`[-1, 2]`：`low` / `norm` / `high` / `max`） |

> 在标签编辑框（`T`）中支持：`tag1,tag2`（覆盖）、`+tag1,tag2`（追加）、`-tag1,tag2`（移除）、留空（清空全部标签）。

---

## 5. 内嵌 WebUI 与外接 AriaNg

### 内嵌 WebUI
默认开启（`webui.enabled: true`），访问 `http://<host>:6800/` 即可使用。内嵌 WebUI 是**纯 `/kakera/api/v1/*` + `/kakera/api/v1/events` SSE 单协议前端**（完全不依赖 `/jsonrpc` 或 WebSocket）：
- **顶栏**：输入会话级 `API Secret`（对应 `server.secret`，经 `Authorization: Bearer` 鉴权）并点 **Apply**、新建下载（支持 URI / `.torrent` / `.meta4` 上传）、手动刷新、开关实时自动刷新、切换明暗主题、切换 **4 种界面语言**（English / 简体中文 / 繁體中文 / 日本語）。
- **Downloads 视图**：全局速度、当前生效限速（`effective_*_limit`）与连接数统计、任务筛选与批量操作、任务详情抽屉（0-based 文件/优先级/Peers/分块/热替换）、活跃 HLS 直播任务提供**「结束录制并保存」**按钮，删除与清理弹窗支持勾选**同步删除磁盘文件**。
- **Settings 视图**：由 `GET /kakera/api/v1/config` 下发的 **163 字段 `schema` 元数据驱动的单一统一配置面板**（覆盖全部 15 个配置节含 `download`/`proxy`/`compat` 及 `automation.relocate.rules` 结构化规则编辑器，含热重载与重置），以及 4 个运维子面板（`Watch, Relocate & RSS` 含「自动重定位」子页签与交互式规则测试器、`Categories & Tags`、`HTTP Cookies`、`BT Anti-Leech Bans`）。
- **Status 视图**：服务端版本、健康检查、磁盘写回缓冲与 Prometheus 指标总览（不包含远程 Shutdown 关机按钮）。

### 外接 AriaNg / Aria2 Explorer（或其他 Aria2 WebUI）
Aria2 JSON-RPC 2.0 现为默认关闭的可选边缘插件。使用前请先启用 `compat.aria2.enabled: true`（`KAKERA_COMPAT_ARIA2_ENABLED=true`）；若 `server.listen_addr` 为非回环地址，还必须设置独立的 `compat.aria2.secret`（`KAKERA_COMPAT_ARIA2_SECRET`，不回退 `server.secret`；`compat.aria2.allow_shutdown` 默认 `false`）：
- **方式一（直接连接）**：默认 `compat.aria2.path_prefix: ""` 直接暴露标准 `http://<host>:6800/jsonrpc`（与 `ws://<host>:6800/jsonrpc`），可直接对接 **Aria2 Explorer Chrome 插件**（不支持自定义路径）或独立部署的 AriaNg（默认 RPC Path `jsonrpc`），密钥填入 `compat.aria2.secret`；如需自定义前缀（如 `"/compat/aria2"`）则对应 `<prefix>/jsonrpc`。
- **方式二（由 Kakera 托管）**：下载 AriaNg 静态文件解压至目录，启用 `compat.aria2.enabled: true` 并通过 `--web-ui-dir /path/to/ariang` 或配置 `webui.dir: "/path/to/ariang"` 启动，AriaNg 默认指向 `/jsonrpc` 即可开箱使用。

---

## 6. 典型场景实战

### 6.1 从 `aria2c` 平滑迁移

`kakera import-session` 支持**守护进程模式**与**离线独占锁模式**两种互斥导入方式（均支持最大 16 MiB 的 `aria2.session`、多镜像、缩进选项、`--dry-run` 与 `--json`）：

1. **方式 A：守护进程模式（向运行中的 Kakera 在线导入）**
   显式传入 `--api-url`（注意：环境变量 `KAKERA_API_URL` **不会**自动触发守护进程模式；鉴权可通过 `--token`/`--secret` 或 `KAKERA_SECRET` 传入），经由 `POST /kakera/api/v1/tasks` 逐条入队：
   ```sh
   kakera import-session --dry-run --api-url http://127.0.0.1:6800 /path/to/aria2.session
   KAKERA_SECRET="change-me" kakera import-session --api-url http://127.0.0.1:6800 /path/to/aria2.session
   ```
2. **方式 B：离线模式（省略 `--api-url`，独占锁直写 SQLite）**
   以 `PRAGMA locking_mode = EXCLUSIVE` + 立即写事务打开状态库（若运行中的守护进程已占用该库会立即 Fail-Closed 报错退出）：
   ```sh
   kakera import-session --dry-run --state-dir ./state /path/to/aria2.session
   kakera import-session --config ./kakera.yaml /path/to/aria2.session
   ```
3. 启动 `kakera serve --config ./kakera.yaml`，导入的未完成任务将自动按原配置（含 `pause=true` 状态）出现在队列中。若需继续使用原有 AriaNg、Aria2 Explorer 或 Aria2 RPC 脚本，请在配置中开启 `compat.aria2.enabled: true`（非回环监听需配置独立 `compat.aria2.secret`），默认即在标准路径 `/jsonrpc` 提供服务。

---

### 6.2 对接 Sonarr / Radarr / Prowlarr / Lidarr（`*arr`）

在 `kakera.yaml` 中启用 qBittorrent 或 Transmission 兼容插件（默认 `path_prefix: ""` 直接暴露标准路径 `/api/v2/*` 与 `/transmission/rpc`，亦支持按需配置非重复自定义前缀；推荐通过环境变量注入独立密码——**绝不回退 `server.secret`，且非回环监听时缺失密码会 Fail-Closed 拒绝启动/重载**）：

```yaml
compat:
  qbittorrent:
    enabled: true
    path_prefix: ""   # 默认无前缀，直接暴露 /api/v2/*（也可自定义如 "/qb" 暴露 /qb/api/v2/*）
    username: "admin"
    # 独立密码通过环境变量 KAKERA_COMPAT_QBITTORRENT_PASSWORD 设置
  transmission:
    enabled: true
    path_prefix: ""   # 默认无前缀，直接暴露 /transmission/rpc（自定义 "/tr" 则暴露 /tr/transmission/rpc）
    username: "admin"
    # 独立密码通过环境变量 KAKERA_COMPAT_TRANSMISSION_PASSWORD 设置
```

在 Sonarr / Radarr → **Settings → Download Clients** 中添加客户端：
- **选用 qBittorrent**：
  - Host: Kakera 主机地址，Port: `6800`
  - URL Base: 留空（使用默认 `/api/v2/*`；若设置了自定义 `path_prefix` 如 `/qb` 则填 `/qb`）
  - Username / Password: 对应 `compat.qbittorrent` 独立凭据（不回退 `server.secret`）
  - Category: 如 `sonarr` / `radarr`（首次添加任务时可自动创建并绑定保存目录）
- **选用 Transmission**：
  - Host: Kakera 主机地址，Port: `6800`，URL Base: `/transmission/`（保持 `*arr` 默认值即可直接命中 `/transmission/rpc`；若自定义 `path_prefix: "/tr"` 则填 `/tr/transmission/` 以命中 `/tr/transmission/rpc`）
  - Username / Password: 对应 `compat.transmission` 独立凭据（不回退 `server.secret`）

> **安全与稳定性提示**：
> - 兼容层仅暴露 BT 任务，HTTP 等其他协议任务不会干扰 `*arr` 队列。
> - qBittorrent 兼容层诚实回报 `buildInfo`（`{"kakera_version": ..., "bitness": 64}`）且不伪造 `altSpeedMode`（`speedLimitsMode` 固定返回 `"0"`，`toggleSpeedLimitsMode` 返回 `501 Not Implemented`）。
> - 当大文件处于 `finalizing` 原子移动/跨卷复制阶段时，兼容层会自动上报未完工状态，确保 `*arr` 不会提前抓取半成品文件。
> - 连续 5 次认证失败将自动封禁来源 IP 5 分钟；如修改密码后触发封禁，重载/更新凭据会立即清空封禁记录。

---

### 6.3 Watch Directory 与 RSS Smart Episode 自动追剧

1. 在 `kakera.yaml` 中启用自动化总开关与子模块：
   ```yaml
   automation:
     enabled: true
     watch:
       enabled: true
       poll_interval: "10s"
       settle_delay: "2s"
       dirs:
         - id: "inbox"
           path: "/var/lib/kakera/watch"
           recursive: true
           map_subdirs_to_category: true
           auto_create_category: true
           on_success: "move"    # 成功后移入 .processed/
           on_error: "move"      # 失败后移入 .failed/
           patterns: [".torrent", ".magnet", ".urls", ".txt"]
     rss:
       enabled: true
       default_interval: "15m"
       seen_retention_days: 90
   ```
2. 向 `/var/lib/kakera/watch/anime/` 丢入 `.torrent`、`.magnet` 或多行 `.urls` 文件，Kakera 静置 `2s` 确认写入完毕后自动归入 `anime` 分类并入队。
3. 通过 `kakera rss feed add` 添加字幕组或 Prowlarr Torznab RSS，使用 `kakera rss rule test` 零副作用验证正则与 Smart Episode 解析结果，确认无误后再用 `kakera rss rule add` 正式启用。

---

### 6.4 PT 保种与公开种子反吸血实践

- **PT 私有种子无需额外开关**：凡元数据带有 `private=1`（BEP-27）的种子，Kakera 自动路由至完全隔离的 `privateClient`（强制禁用 DHT、PEX、LPD、UPnP 端口转发、公开 Tracker 订阅注入与反吸血封禁）。建议为 PT 分类设置独立目录与合理的 `seed_ratio` / `seed_time`（`seed_ratio: 0` 且 `seed_time: "unlimited"` 表示持续保种，`"0s"` 表示下载完立即停种）。
- **公开种子开启反吸血**：先以观测模式运行一段时间观察指标，再切为实际封禁：
  ```yaml
  bt:
    anti_leech:
      enabled: true
      mode: "log_only"   # 观察无误后在线改 `kakera config set bt.anti_leech.mode=ban`
      ban_ttl: "24h"
      persist_bans: true
      use_builtin_rules: true
      # 如有信任的对端或自有节点，加入白名单：
      allowed_cidrs: ["198.51.100.10/32"]
  ```

---

### 6.5 鉴权下载、过期链接热替换、HLS 直播与扩展协议

- **Cookie 持久化与临时导入**：长期有效 Cookie 配置 `network.cookies_file`（更新文件后发 `SIGHUP` 热重载）；临时浏览器导出 Cookie 用 `kakera cookies import ./site-cookies.json` 导入内存层，互不覆盖。
- **网盘直链过期抢救**：当下载中途触发 `403`/`410` 等链接过期错误，任务保留 `.part` 进度；获取新直链后直接执行 `kakera hotswap <id> "<new-url>"` 并 `kakera resume <id>` 即可接着下。
- **HLS 直播手动收尾**：后台提交直播 `.m3u8` 后，随时在 WebUI 点击「结束录制并保存」或执行 `kakera finish <id>`，将已录制分片完整合并落盘。
- **扩展协议 URL 写法**：
  - FTP / FTPS：`ftp://user:pass@host/path/dir/`、`ftps://host:990/file.bin`
  - SFTP v3：`sftp://user@host:22/srv/releases/`（须先在 `extproto.sftp.known_hosts_file` 配置对应主机公钥条目，可用 `ssh-keyscan -H host >> /etc/kakera/known_hosts` 生成）
  - S3：`s3://my-bucket/prefix/`（末尾带 `/` 触发 `ListObjectsV2` 递归目录下载；自建 MinIO 请配置 `extproto.s3.endpoint` 与 `use_path_style: true`）
  - WebDAV / WebDAVS：`webdav://host/share/dir/`、`webdavs://nas.example.com/dav/archive.zip`（**请使用 `webdav://` / `webdavs://` 协议头**）

---

### 6.6 通用文件自动重定位（Auto-Relocate）

当 OpenList / AList、Radarr / Sonarr / Lidarr、rclone 或自研整理脚本将已下载完成的文件从暂存目录移动到最终存储目录后，可直接启用 Kakera 内置的 `automation.relocate`（无需额外 Sidecar 容器，固定 `move_files: false` 零双倍空间）：

1. 在 `kakera.yaml` 中同时开启 `automation.enabled: true` 与 `automation.relocate.enabled: true`，并按需组合 `path_rewrite` / `http_json` / `file_json` / `local_scan` 定位器规则（第三方 Token 通过 `KAKERA_RELOCATE_SECRET_*` 环境变量注入）。
2. 上线前，通过 WebUI **全局设置 → 运维管理 → 监视、重定位与 RSS → 自动重定位 → 规则测试器**，或使用 CLI `kakera relocate test --rule-file ./draft-rule.json --sample-file ./sample.json` 执行只读逐阶段诊断，确认输出 `would_relocate` 且密码学 BT Piece SHA-1 校验通过。
3. 执行 `kakera relocate run --dry-run` 复核后正式启用；也可由外部整理脚本在搬运完成后调用 `POST /kakera/api/v1/relocate/reconcile` 传入 `hints` 实现 O(1) 零轮询触发。

完整安全模型、规则 Schema 与 OpenList / Radarr / Sonarr / rclone NDJSON / 自研 API 复制即用配方请参阅 **[自动重定位指南（auto-relocate.md）](auto-relocate.md)**。

---

## 7. API、Prometheus 监控与排障 FAQ

### 端点与鉴权规则

| 端点 | 是否需要鉴权 | 受控配置项 |
| :--- | :--- | :--- |
| `GET /healthz` | **否**（始终开放） | 无（独立于 `api.enabled`） |
| `GET /kakera/api/v1/health` | **否** | `api.enabled` |
| `/kakera/api/v1/*`、`/kakera/api/v1/events` | 配置 `server.secret` 时仅支持 `Authorization: Bearer <secret>`（`/kakera/*` 未匹配路径返回标准 JSON `404`；其中 `/kakera/api/v1/relocate/test` 与携带 `hints` 的 `/kakera/api/v1/relocate/reconcile` 为特权操作，未鉴权一律返回 `403`） | `api.enabled`、`server.secret` |
| `GET /metrics` | 同上（配置 `server.secret` 时仅支持 `Authorization: Bearer`） | `api.enabled`、`api.enable_metrics` |
| `/debug/pprof/*` | 同上 | `api.enabled`、`api.enable_pprof`（默认 `false`） |
| `POST/WS /jsonrpc`（或 `<prefix>/jsonrpc`） | 独立 `compat.aria2.secret`（`token:<secret>`；不回退 `server.secret`，非回环必填） | `compat.aria2.*`（默认禁用，`allow_shutdown: false`） |
| `/api/v2/*`（或 `<prefix>/api/v2/*`） | 独立 `compat.qbittorrent.{username,password}`（非回环必填） | `compat.qbittorrent.*`（默认禁用） |
| `/transmission/rpc`（或 `<prefix>/transmission/rpc`） | 独立 `compat.transmission.{username,password}` HTTP Basic（非回环必填） | `compat.transmission.*`（默认禁用） |

### Prometheus 抓取配置与核心指标

```yaml
# prometheus.yml
scrape_configs:
  - job_name: "kakera"
    static_configs:
      - targets: ["127.0.0.1:6800"]
    authorization:
      type: Bearer
      credentials: "change-me"   # 未配置 server.secret 时可省略
```

`/metrics` 导出 6 大类共 **44 项 `kakera_*` 指标**：
- **传输与任务**：`kakera_download_speed_bytes_per_second`、`kakera_upload_speed_bytes_per_second`、`kakera_active_connections`、`kakera_tasks_by_state{state}`
- **磁盘流水线**：`kakera_disk_buffer_{in_flight,peak,limit}_bytes`、`kakera_disk_buffer_waiters`、`kakera_disk_writes_total`、`kakera_disk_bytes_written_total`、`kakera_disk_write_errors_total`、`kakera_disk_write_latency_seconds`
- **BT 反吸血**：`kakera_bt_anti_leech_{active_bans,static_blocked_cidrs,subscribed_cidrs,subscribed_patterns,tracked_peers,stall_paused_torrents}`、`kakera_bt_anti_leech_{blocked_connections,stall_pauses,bans,observed,rule_refreshes,persist_errors}_total`
- **运维守护**：`kakera_history_cleanup_deleted_total`、`kakera_disk_guard_low_space`、`kakera_disk_guard_min_available_bytes`、`kakera_disk_guard_pauses_total`
- **自动化**：`kakera_automation_watch_{dirs_active,scans_total,files_total}`、`kakera_automation_rss_{feeds_active,rules_active,polls_total,items_total}`、`kakera_automation_relocate_{rules_active,runs_total,relocated_total,ambiguous_total,settling_total,errors_total}`
- **运行时**：`kakera_goroutines`、`kakera_memory_alloc_bytes`、`kakera_memory_sys_bytes`

### 常见问题排查（FAQ）

1. **启动报错 `unknown field ...`？**
   - Kakera 采用严格 YAML 解析以防止拼写错误静默失效，请对照 [完整配置参考手册](configuration.md) 检查键名层级与拼写。
2. **在线修改 `log.file` / `api.enable_pprof` / `hooks.*` 等字段时被拒绝？**
   - 这些字段标记为 `Privileged` 且按调用方真实鉴权状态（`callerAuthenticated`）门控；请先通过环境变量或 YAML 配置非空 `server.secret` 并以 `Authorization: Bearer` 鉴权后再通过 API/CLI 修改，或直接改 YAML 后发 `SIGHUP` 重载。
3. **修改了 `bt.listen_port` 或 `bt.enable_dht` 但尚未立刻生效？**
   - BT 客户端核心字段属于 `DeferredWhenBTActive`：有活跃 BT 任务时会先暂存，待所有 BT 任务暂停或完成后自动重建生效，避免强制中断正在传输的种子。
4. **SFTP 下载失败提示 host key 缺失或校验失败？**
   - Kakera 对 SFTP 采取 fail-closed 策略，拒绝无验证信任；请配置 `extproto.sftp.known_hosts_file` 并写入目标服务器真实公钥（禁止 `*` 通配行）。
5. **DASH `.mpd` 下载提示不支持 DRM 或 dynamic 流？**
   - 当前 DASH 引擎仅支持无 DRM 静态点播（`type="static"`）；遇到 `<ContentProtection>` 或直播流会主动拒收。
6. **低磁盘守护触发后如何恢复？**
   - 清理目标/临时目录磁盘空间使其回升至 `storage.disk_space_min_free` 以上，或调低阈值，然后对已暂停任务执行 `kakera resume <id>`。
7. **如何临时开启线上性能分析而不重启？**
   - 在已配置 `server.secret` 并鉴权的前提下执行 `kakera config set --temporary api.enable_pprof=true`，使用 `go tool pprof` 采样完成后再执行 `kakera config reset api.enable_pprof --scope runtime` 关闭。
8. **启动报错提示 `pre-v1.0.0 database detected` 或 `user_version` 不匹配？**
   - v1.0.0 起 SQLite 采用统一规范 `001_init.sql`（`PRAGMA user_version = 100`，纯 `TaskID`、`error_kind`、0-based 文件索引及单一 `runtime_config` 表），启动时对旧开发版数据库执行 Fail-Closed 保护。请先备份旧状态目录，移除旧库文件后重新启动（需要迁移队列可配合 `kakera import-session`）。
9. **将 `server.listen_addr` 设为 `0.0.0.0`（或容器部署）启用 `compat.*` 时启动/热重载失败？**
   - 非回环监听下，所有已启用的兼容插件实行 **Fail-Closed 独立鉴权**（绝不回退 `server.secret`）。请为每个启用的插件分别配置非空 `KAKERA_COMPAT_ARIA2_SECRET`、`KAKERA_COMPAT_QBITTORRENT_PASSWORD` 或 `KAKERA_COMPAT_TRANSMISSION_PASSWORD`。
