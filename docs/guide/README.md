# Kakera 用户文档

欢迎阅读 **Kakera** 用户文档。本目录提供面向终端用户、NAS / HomeLab 运维人员与自动化集成者的完整功能说明、配置参考与操作指南。

---

## 文档导航

| 文档 | 内容摘要 | 适合读者 |
| :--- | :--- | :--- |
| **[功能详细介绍](features.md)** | 核心架构、断电安全机制、多协议下载矩阵（HTTP/3、BT/PT、反吸血、HLS/DASH、FTP/SFTP/S3/WebDAV）、WebUI/TUI/CLI、自动化与 `*arr` 生态全景 | 首次了解 Kakera 能力边界与架构特性的用户 |
| **[完整配置参考手册](configuration.md)** | 宿主 6 层配置格与单任务 4 层选项格、统一 163 字段 `runtime_config` 热重载与字段权限分级、全 15 个 YAML 配置节逐字段详解（含默认值、范围约束、对应 `KAKERA_*` 环境变量）、Hooks 契约与单位格式 | 编写或调优 `kakera.yaml`、容器环境变量与在线配置的用户 |
| **[使用指南与场景实战](usage.md)** | 安装部署（二进制 / Docker / systemd / 反向代理）、直下模式、全部 CLI 子命令、TUI 快捷键、WebUI / AriaNg、从 `aria2c` 迁移、`*arr` 对接、Watch/RSS/Auto-Relocate 自动化、Prometheus 监控与 FAQ | 日常使用、搭建 HomeLab 自动化流水线与排障运维的用户 |
| **[自动重定位指南（Auto-Relocate）](auto-relocate.md)** | 内置通用 `automation.relocate` 五阶段管线、无符号链接跟随与密码学 BT Piece SHA-1 校验、4 类正交定位器与完整规则 Schema、OpenList / Radarr / Sonarr / rclone NDJSON / 自研 API 与 Push Hints 配方及调试运维 | 需要零 Sidecar、零双倍空间自动追随外部文件整理器并恢复做种的 NAS / PT 用户 |

---

## 相关仓库文档与模板

- **项目主页**：[README_zh.md](../../README_zh.md) | [README.md](../../README.md)
- **开箱配置与部署模板**：
  - [kakera.yaml](../../kakera.yaml) — 完整且通过严格校验的配置模板
  - [docker-compose.yml](../../docker-compose.yml) — 非 root distroless 容器编排模板
  - [deploy/systemd/kakera.service](../../deploy/systemd/kakera.service) — 加固版 Linux systemd 服务单元
- **性能与工程文档**：
  - [与 `aria2c` 端到端基准对比报告](../benchmarks/aria2c-comparison.md)（含可复现套件 `scripts/bench/aria2c_compare.go`）
  - [更新日志（CHANGELOG）](../../CHANGELOG.md)
  - [六层验证体系与形式化抽象分层规范](../development/formal-abstraction-layering.md)
  - [迭代路线图（ROADMAP）](../ROADMAP.md)

---

## 推荐阅读顺序

1. **想 3 分钟跑起来**：直接前往 [使用指南 — 安装与快速启动](usage.md#1-安装与快速启动) 与 [前台一次性直下模式](usage.md#2-前台一次性直下模式get--裸链接)。
2. **想全面了解功能与协议边界**：阅读 [功能详细介绍](features.md)。
3. **准备长期运行于 NAS / 服务器**：参照 [完整配置参考手册](configuration.md) 定制 [kakera.yaml](../../kakera.yaml)，并按 [使用指南 — 典型场景实战](usage.md#6-典型场景实战) 与 [自动重定位指南](auto-relocate.md) 对接 Sonarr / Radarr / OpenList / rclone / RSS / PT 保种与监控告警。
