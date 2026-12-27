# Kakera

**Pure-Go, zero-CGO high-concurrency download engine with Aria2 compatibility, crash-safe atomic storage, built-in WebUI/TUI, and 6-layer formal verification.**

English | [简体中文](README_zh.md)

[![CI](https://github.com/wentf9/kakera/actions/workflows/ci.yml/badge.svg)](https://github.com/wentf9/kakera/actions/workflows/ci.yml)
[![Release](https://github.com/wentf9/kakera/actions/workflows/release.yml/badge.svg)](https://github.com/wentf9/kakera/actions/workflows/release.yml)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

---

## Highlights

- **Single Static Binary (`CGO_ENABLED=0`)**: Zero runtime shared-library dependencies, pure-Go SQLite (WAL mode), embeddable pure scheduling kernel (`core/`), and deterministic 9-platform release archives (`linux`, `darwin`, `windows`, `freebsd`).
- **Crash-Safe Storage by Default**: Scoped `os.Root` filesystem sandbox (`core/osfs`), `.part` staging with `fsync` + parent `SyncDir` + atomic rename, bounded global write-back buffer (`GlobalBufferBudget`), and out-of-the-box `SIGKILL` recovery with zero dirty target-file exposure.
- **Broad Protocol Matrix**:
  - **HTTP/1.1, HTTP/2, HTTP/3 (QUIC)** with dynamic `RangeSteal` multi-connection & multi-mirror work stealing , hot-swappable URLs/headers (`hotswap`), RFC 6265 dual-layer Cookie store, `.netrc`, and XXE-safe Metalink v4/v3.
  - **BitTorrent & Magnet** with BEP-27 private-torrent physical isolation, per-file priority & sequential download, external tracker subscriptions, and 4-stage anti-leech protection (persistent SQLite bans + external rule subscriptions).
  - **Streaming**: HLS (`.m3u8`, AES-128-CBC, `#EXT-X-MEDIA` multi-track audio/WebVTT subtitles, sliding-window live/event recording with graceful `finish`) and static VOD MPEG-DASH (`.mpd`, fail-closed on DRM & dynamic streams).
  - **Extended Protocols**: S3 (SigV4), WebDAV/WebDAVS, FTP/FTPS, and SFTP v3 with concurrent range stealing, multi-file recursive downloads, and non-contiguous resume.
- **Rich Interfaces & Ecosystem Integration**:
  - **Aria2 JSON-RPC 2.0** (HTTP + WebSocket + `system.multicall`) verified against unmodified AriaNg 1.3.15 in headless Chrome CDP E2E tests.
  - **Native REST & SSE API v2** (`/api/v2/*`), Prometheus `/metrics`, on-demand `/debug/pprof/*`, and 8-stage layered hot-reload (`SIGHUP` / API / WebUI).
  - **Embedded WebUI** (`go:embed`, i18n `en`/`zh-CN`/`zh-TW`/`ja`), **Bubble Tea v2 TUI** (`kakera tui`), full **CLI** (including foreground `aria2c`-style `kakera <url>` / `kakera get` and `import-session`).
  - **HomeLab / NAS Automation**: Task categories & tags, Watch Directory scanner, RSS/Atom/RDF/Torznab engine with Smart Episode deduplication, and thin **qBittorrent WebUI API v2** & **Transmission RPC** adapters for Sonarr / Radarr / Prowlarr / Lidarr.
- **Six-Layer Formal & Engineering Verification (L0–L5)**: Pure-stdlib Lean 4 proofs (`specs/lean/`), 7 protocol-tier TLA+ specifications (`docs/tla/`, `defects=0`, `open boundary_gaps=0`), custom `tools/kakeravet` AST analyzers, `-race`/`synctest`/`goleak`/TCK/Fuzz, 10,000-seed Deterministic Simulation Testing (DST), and compiled-binary/browser E2E.

---

## Benchmark Summary (Kakera vs `aria2c 1.36.0`)

Measured side-by-side in an identical Linux container (`debian:bookworm-slim`) backed by real host XFS NVMe storage (non-`tmpfs`). See the full methodology, raw numbers, and reproduction commands in [docs/benchmarks/aria2c-comparison.md](docs/benchmarks/aria2c-comparison.md) and [scripts/bench/aria2c_compare.go](scripts/bench/aria2c_compare.go).

| Benchmark Scenario | Kakera (`v0.1.0`, static) | `aria2c 1.36.0` | Key Takeaway |
| :--- | :--- | :--- | :--- |
| **Cold-Start Idle RSS** | **31.25 MiB** (WebUI + API v2 + BT + SQLite) | **14.23 MiB** (RPC only) | `aria2c` uses less idle RAM; Kakera stays below its 40 MiB NFR budget |
| **Single 512 MiB (16 conns, 16M buffer)** | **973.1 MiB/s** (`VmHWM` 64.1 MiB) | **582.2 MiB/s** (`VmHWM` 29.6 MiB) | **1.67× faster** at matched 16M buffer; peak RSS scales cleanly with budget |
| **Multi-Task 4×128 MiB (64 streams)** | **1,038.2 MiB/s** (peak **2,184.6**, `VmHWM` 133.1 MiB) | **606.7 MiB/s** (16M) / **557.8 MiB/s** (64M) | **1.71×–1.86× faster** via multi-core scheduling + bounded shared buffer |
| **`SIGKILL` Mid-Download (Default)** | **3/3** auto-recovered, **0/3** dirty target exposed, **3/3** SHA-256 OK | **0/3** auto-recovered, **3/3** corrupt target file exposed | Zero-config crash durability & atomic `.part` isolation |
| **`SIGKILL` Mid-Download (`aria2c` 1s tuned)** | **3/3** auto-recovered, **0/3** dirty target exposed, same GID | **3/3** auto-recovered, **3/3** dirty target file exposed, new GID | Even tuned to 1s saves, `aria2c` still writes in-place to the final filename |

---

## Quick Start

### Build from Source

Requires **Go 1.27+** (no C compiler or CGO required):

```sh
git clone https://github.com/wentf9/kakera.git
cd kakera
make build
./bin/kakera version
```

### Run the Daemon

Start Kakera with the bundled configuration template [kakera.yaml](kakera.yaml):

```sh
KAKERA_RPC_SECRET="change-me" ./bin/kakera serve --config ./kakera.yaml
```

Default endpoints on `http://127.0.0.1:6800`:

| Endpoint | Purpose |
| :--- | :--- |
| `/` | Built-in WebUI (or external WebUI via `webui.dir`) |
| `/jsonrpc` | Aria2 JSON-RPC 2.0 (HTTP POST & WebSocket) |
| `/api/v2/*` | Native REST API v2 & `/api/v2/events` SSE stream |
| `/healthz` | Liveness probe (`200 OK`) |
| `/metrics` | Prometheus metrics |
| `[<prefix>]/api/v2/{auth,app,torrents,transfer}/*`, `[<prefix>]/transmission/rpc` | Optional qBittorrent / Transmission compat adapters (enable in `compat.*`) |

### CLI & Direct Download Examples

```sh
# Foreground one-shot download (aria2c-style, with live progress bar)
kakera https://example.com/archive.tar.zst -d ./downloads -s 16
kakera get magnet:?xt=urn:btih:...

# Talk to a running daemon via Native API v2
export KAKERA_RPC_SECRET="change-me"
kakera add https://example.com/file.iso --category linux --tag distro
kakera add-torrent ./ubuntu.torrent --bt-sequential
kakera add-metalink ./release.meta4
kakera ls
kakera status <gid>
kakera recheck <gid>
kakera rm <gid> --delete-files

# Launch interactive terminal dashboard
kakera tui

# Import an existing aria2.session file
kakera import-session --state-dir ./state /path/to/aria2.session
```

---

## Deployment

### Docker Compose

A hardened, non-root (`65532:65532`, distroless, read-only rootfs, `cap_drop: ALL`) template is provided in [docker-compose.yml](docker-compose.yml):

```sh
KAKERA_RPC_SECRET="change-me" docker compose up -d --build
```

Open `http://127.0.0.1:6800/`. To expose externally, place Kakera behind a TLS reverse proxy or set `KAKERA_BIND_ADDR=0.0.0.0` together with a strong `KAKERA_RPC_SECRET`.

### Linux systemd Service

A hardened unit template is provided at [deploy/systemd/kakera.service](deploy/systemd/kakera.service):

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

# Hot-reload YAML config without interrupting active downloads
sudo systemctl reload kakera.service
```

---

## Documentation

- **[User Guide Home (简体中文)](docs/guide/README.md)**
  - **[Features Overview](docs/guide/features.md)** — Protocols, crash-safe storage, BEP-27 isolation, anti-leech, streaming, automation & `*arr` adapters
  - **[Configuration Reference](docs/guide/configuration.md)** — Complete field-by-field reference for all 15 YAML sections, `KAKERA_*` env vars, precedence, hot-reload tiers & Hooks contracts
  - **[Usage & Workflows Guide](docs/guide/usage.md)** — Installation, reverse proxies, direct mode, CLI/TUI/WebUI manuals, `aria2c` migration, Sonarr/Radarr, Watch/RSS, Prometheus & FAQ
- **[Benchmark Report vs `aria2c`](docs/benchmarks/aria2c-comparison.md)**

---

## Configuration

See [kakera.yaml](kakera.yaml) for the complete, strictly validated configuration template covering all 15 sections (`server`, `storage`, `log`, `network`, `proxy`, `schedule`, `bt`, `webui`, `api`, `compat`, `automation`, `streaming`, `hooks`, `extproto`, `download`), and [docs/guide/configuration.md](docs/guide/configuration.md) for field-by-field documentation.

Configuration precedence (highest to lowest):

```text
CLI flags > KAKERA_* env vars > SQLite runtime sparse layer > kakera.yaml > built-in defaults
```

Per-task download options additionally resolve across 6 layers (`task > category > domain > env/cli > global_dyn > yaml > builtin`).

---

## Architecture & Six-Layer Verification

Kakera uses a 3-module Go workspace (`go.work`) with zero `replace` directives:

- `core/` (`github.com/wentf9/kakera/core`): Pure scheduling kernel, domain algebra, FSM, `rangesteal`, `osfs`, and deterministic simulation (`core/internal/sim`). Independently verifiable with `GOWORK=off`.
- `internal/` & `cmd/kakera/`: Host drivers (SQLite, disk pipeline, HTTP/BT/HLS/DASH/ExtProto engines, hooks, Watch/RSS automation) and entrypoints (Aria2 RPC, API v2, qBittorrent/Transmission compat, embedded WebUI, CLI, TUI).
- `tools/kakeravet/`: Custom `go/analysis` static analyzers enforcing hexagonal boundaries, zero CGO, secret isolation, fail-closed enums, and architectural seam guards.

Run verification from the repository root (do **not** set `GOWORK=off` externally; `scripts/ci/verify.go` manages module isolation per stage):

```sh
go run ./scripts/ci/verify.go --self-test
go run ./scripts/ci/verify.go --stage=hygiene
go run ./scripts/ci/verify.go --stage=gate --strict
go run ./scripts/ci/verify.go --stage=all
go run ./scripts/ci/verify.go --stage=e2e
go run ./scripts/ci/verify.go --stage=lean
```

See [docs/development/formal-abstraction-layering.md](docs/development/formal-abstraction-layering.md), [docs/tla/README.md](docs/tla/README.md), [specs/lean/README.md](specs/lean/README.md), and [docs/ROADMAP.md](docs/ROADMAP.md) for full details.

---

## License

Released under the [MIT License](LICENSE). See [CHANGELOG.md](CHANGELOG.md) for full change history.
