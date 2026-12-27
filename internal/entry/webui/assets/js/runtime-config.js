(() => {
  "use strict";

  const CONFIG_PATH = "/api/v2/config";
  const RESET_PATH = "/api/v2/config/reset";
  const RELOAD_PATH = "/api/v2/config/reload";
  const MAX_STRING_BYTES = 4096;
  const MAX_INT32 = 2147483647;
  const KIB = 1024;
  const MIB = 1024 * 1024;
  const GIB = 1024 * 1024 * 1024;

  const ROTATION_TIMEOUT_MS = 30000;

  const DANGER_KEYS = new Set([
    "server.rpc_secret",
    "server.listen_addr",
    "server.listen_port",
    "server.tls_cert",
    "server.tls_key",
  ]);
  const LISTENER_KEYS = new Set([
    "server.listen_addr",
    "server.listen_port",
    "server.tls_cert",
    "server.tls_key",
  ]);
  const ENTRY_TOGGLE_KEYS = new Set([
    "api.enabled",
    "webui.enabled",
  ]);
  const CRITICAL_ENTRY_KEYS = new Set([
    ...DANGER_KEYS,
    ...ENTRY_TOGGLE_KEYS,
  ]);

  const ALLOWED_PROXY_SCHEMES = new Set(["http:", "https:", "socks5:", "socks5h:"]);
  const DURATION_UNIT_NS = Object.freeze({
    ns: 1,
    us: 1000,
    "\u00b5s": 1000,
    "\u03bcs": 1000,
    ms: 1e6,
    s: 1e9,
    m: 60e9,
    h: 3600e9,
  });

  const WEEKDAYS = Object.freeze([
    Object.freeze({ value: "sunday", labelKey: "rt.weekday.sunday", label: "Sunday" }),
    Object.freeze({ value: "monday", labelKey: "rt.weekday.monday", label: "Monday" }),
    Object.freeze({ value: "tuesday", labelKey: "rt.weekday.tuesday", label: "Tuesday" }),
    Object.freeze({ value: "wednesday", labelKey: "rt.weekday.wednesday", label: "Wednesday" }),
    Object.freeze({ value: "thursday", labelKey: "rt.weekday.thursday", label: "Thursday" }),
    Object.freeze({ value: "friday", labelKey: "rt.weekday.friday", label: "Friday" }),
    Object.freeze({ value: "saturday", labelKey: "rt.weekday.saturday", label: "Saturday" }),
  ]);
  const WEEKDAY_ORDER = new Map(WEEKDAYS.map((d, i) => [d.value, i]));

  const WEBHOOK_EVENTS = Object.freeze([
    Object.freeze({ value: "on-download-start", labelKey: "rt.event.onDownloadStart", label: "Download Start" }),
    Object.freeze({ value: "on-download-pause", labelKey: "rt.event.onDownloadPause", label: "Download Pause" }),
    Object.freeze({ value: "on-download-stop", labelKey: "rt.event.onDownloadStop", label: "Download Stop" }),
    Object.freeze({ value: "on-download-complete", labelKey: "rt.event.onDownloadComplete", label: "Download Complete" }),
    Object.freeze({ value: "on-download-error", labelKey: "rt.event.onDownloadError", label: "Download Error" }),
    Object.freeze({ value: "on-bt-download-complete", labelKey: "rt.event.onBtDownloadComplete", label: "BT Download Complete" }),
  ]);
  const WEBHOOK_EVENT_ORDER = new Map(WEBHOOK_EVENTS.map((e, i) => [e.value, i]));

  const WATCH_ON_SUCCESS_OPTIONS = Object.freeze(["rename", "move", "delete", "keep"]);
  const WATCH_ON_ERROR_OPTIONS = Object.freeze(["rename", "move", "keep"]);
  const DEFAULT_WATCH_DIR_PATTERNS = Object.freeze([".torrent", ".magnet", ".urls", ".txt"]);
  const WATCH_DIR_ID_RE = /^[A-Za-z0-9._-]+$/;
  const MAX_WATCH_DIRS = 64;
  const MAX_WATCH_DIR_ID_BYTES = 64;
  const MAX_WATCH_DIR_PATTERNS = 32;
  const MAX_WATCH_DIR_PATTERN_BYTES = 32;
  const MAX_CATEGORY_BYTES = 128;
  const MAX_TAG_BYTES = 64;
  const MAX_TAGS_PER_TASK = 64;

  function i18nKey(key) {
    return key;
  }

  const SOURCE_META = Object.freeze({
    default: Object.freeze({ labelKey: "rt.source.default", label: "Default", cls: "badge-muted" }),
    yaml: Object.freeze({ labelKey: "rt.source.yaml", label: "YAML", cls: "badge-info" }),
    db: Object.freeze({ labelKey: "rt.source.db", label: "Saved (DB)", cls: "badge-ok" }),
    env: Object.freeze({ labelKey: "rt.source.env", label: "Env", cls: "badge-warn" }),
    cli: Object.freeze({ labelKey: "rt.source.cli", label: "CLI", cls: "badge-warn" }),
    runtime: Object.freeze({ labelKey: "rt.source.runtime", label: "Runtime", cls: "badge-active" }),
  });

  const SECTIONS = Object.freeze([
    Object.freeze({
      id: "rt-server",
      tier1: true,
      titleKey: "rt.section.server.title",
      descKey: "rt.section.server.desc",
      title: "Server & RPC Listener",
      desc: "Bind address, port, RPC secret, CORS origin policy, and TLS certificate/key paths.",
      fields: Object.freeze([
        Object.freeze({
          key: "server.listen_addr",
          type: "string",
          required: true,
          labelKey: "rt.server.listenAddr.label",
          descKey: "rt.server.listenAddr.desc",
          label: "Listen Address",
          desc: "IP address or hostname to bind for HTTP, JSON-RPC, WebSocket, and API v2.",
          placeholder: "127.0.0.1",
        }),
        Object.freeze({
          key: "server.listen_port",
          type: "int",
          min: 0,
          max: 65535,
          labelKey: "rt.server.listenPort.label",
          descKey: "rt.server.listenPort.desc",
          label: "Listen Port",
          desc: "TCP port to listen on (0 assigns an ephemeral port, 1-65535).",
          placeholder: "6800",
        }),
        Object.freeze({
          key: "server.rpc_secret",
          type: "secret",
          labelKey: "rt.server.rpcSecret.label",
          descKey: "rt.server.rpcSecret.desc",
          label: "RPC Secret",
          desc: "Shared bearer/token secret protecting JSON-RPC and API v2. Kept in memory only (never stored in SQLite).",
        }),
        Object.freeze({
          key: "server.cors_allow_origin",
          type: "string",
          labelKey: "rt.server.corsAllowOrigin.label",
          descKey: "rt.server.corsAllowOrigin.desc",
          label: "CORS Allow Origin",
          desc: "Allowed Access-Control-Allow-Origin header value (e.g. * or https://example.com). Editing this alone updates allow_origin_all automatically.",
          placeholder: "*",
        }),
        Object.freeze({
          key: "server.allow_origin_all",
          type: "bool",
          labelKey: "rt.server.allowOriginAll.label",
          descKey: "rt.server.allowOriginAll.desc",
          label: "Allow All Origins",
          desc: "When enabled, responds with Access-Control-Allow-Origin: *. Editing this alone reconciles cors_allow_origin automatically.",
        }),
        Object.freeze({
          key: "server.tls_cert",
          type: "path",
          labelKey: "rt.server.tlsCert.label",
          descKey: "rt.server.tlsCert.desc",
          label: "TLS Certificate File",
          desc: "Path to the PEM-encoded TLS certificate. Must be set together with TLS Private Key File.",
          placeholder: "/path/to/cert.pem",
        }),
        Object.freeze({
          key: "server.tls_key",
          type: "path",
          labelKey: "rt.server.tlsKey.label",
          descKey: "rt.server.tlsKey.desc",
          label: "TLS Private Key File",
          desc: "Path to the PEM-encoded TLS private key. Must be set together with TLS Certificate File.",
          placeholder: "/path/to/key.pem",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-storage",
      titleKey: "rt.section.storage.title",
      descKey: "rt.section.storage.desc",
      title: "Storage & Disk Pipeline",
      desc: "Default download and temporary directories, disk write buffer budget, block size, and duplicate policy.",
      fields: Object.freeze([
        Object.freeze({
          key: "storage.dir",
          type: "path",
          labelKey: "rt.storage.dir.label",
          descKey: "rt.storage.dir.desc",
          label: "Default Download Directory",
          desc: "Daemon fallback download directory. Does not overwrite the global 'dir' download option.",
          placeholder: "/downloads",
        }),
        Object.freeze({
          key: "storage.temp_dir",
          type: "path",
          labelKey: "rt.storage.tempDir.label",
          descKey: "rt.storage.tempDir.desc",
          label: "Default Temporary Directory",
          desc: "Daemon fallback directory for in-progress partial files. Does not overwrite the global 'temp-dir' download option.",
          placeholder: "/tmp/kakera",
        }),
        Object.freeze({
          key: "storage.disk_buffer_budget",
          type: "bytesize",
          minBytes: 1,
          labelKey: "rt.storage.diskBufferBudget.label",
          descKey: "rt.storage.diskBufferBudget.desc",
          label: "Disk Buffer Budget",
          desc: "Total memory budget for buffered disk writes (e.g. 64M). Must be at least the disk block size.",
          placeholder: "64M",
        }),
        Object.freeze({
          key: "storage.disk_block_size",
          type: "bytesize",
          minBytes: 1,
          labelKey: "rt.storage.diskBlockSize.label",
          descKey: "rt.storage.diskBlockSize.desc",
          label: "Disk Block Size",
          desc: "Size of each buffered disk write block (e.g. 512K).",
          placeholder: "512K",
        }),
        Object.freeze({
          key: "storage.duplicate_policy",
          type: "enum",
          options: Object.freeze(["reject", "skip", "allow"]),
          labelKey: "rt.storage.duplicatePolicy.label",
          descKey: "rt.storage.duplicatePolicy.desc",
          label: "Duplicate Download Policy",
          desc: "How to handle a new download that duplicates an existing task: reject, skip, or allow.",
        }),
        Object.freeze({
          key: "storage.history_max_items",
          type: "int",
          min: 0,
          labelKey: "rt.storage.historyMaxItems.label",
          descKey: "rt.storage.historyMaxItems.desc",
          label: "History Max Items",
          desc: "Maximum number of stopped task records to retain (0 disables count-based cleanup).",
        }),
        Object.freeze({
          key: "storage.history_max_age_days",
          type: "int",
          min: 0,
          labelKey: "rt.storage.historyMaxAgeDays.label",
          descKey: "rt.storage.historyMaxAgeDays.desc",
          label: "History Max Age (Days)",
          desc: "Maximum age in days to retain stopped task records (0 disables age-based cleanup).",
        }),
        Object.freeze({
          key: "storage.history_cleanup_scope",
          type: "enum",
          options: Object.freeze(["completed", "all_stopped"]),
          labelKey: "rt.storage.historyCleanupScope.label",
          descKey: "rt.storage.historyCleanupScope.desc",
          label: "History Cleanup Scope",
          desc: "Which terminal task records are eligible for auto-cleanup: completed or all_stopped.",
        }),
        Object.freeze({
          key: "storage.history_cleanup_interval",
          type: "duration",
          minNs: 1e9,
          minLabel: "1s",
          labelKey: "rt.storage.historyCleanupInterval.label",
          descKey: "rt.storage.historyCleanupInterval.desc",
          label: "History Cleanup Interval",
          desc: "How often automatic history cleanup runs (duration >= 1s, e.g. 1h).",
          placeholder: "1h",
        }),
        Object.freeze({
          key: "storage.disk_space_min_free",
          type: "bytesize",
          minBytes: 0,
          labelKey: "rt.storage.diskSpaceMinFree.label",
          descKey: "rt.storage.diskSpaceMinFree.desc",
          label: "Disk Space Min Free",
          desc: "Pause queued and active downloads when available space falls below this threshold (0 disables).",
          placeholder: "0",
        }),
        Object.freeze({
          key: "storage.disk_space_check_interval",
          type: "duration",
          minNs: 1e9,
          minLabel: "1s",
          labelKey: "rt.storage.diskSpaceCheckInterval.label",
          descKey: "rt.storage.diskSpaceCheckInterval.desc",
          label: "Disk Space Check Interval",
          desc: "How often disk free space is probed (duration >= 1s, e.g. 30s).",
          placeholder: "30s",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-log",
      titleKey: "rt.section.log.title",
      descKey: "rt.section.log.desc",
      title: "Logging & Rotation",
      desc: "Daemon log level, output format, log file path, and rotation limits.",
      fields: Object.freeze([
        Object.freeze({
          key: "log.level",
          type: "enum",
          options: Object.freeze(["debug", "info", "warn", "error"]),
          labelKey: "rt.log.level.label",
          descKey: "rt.log.level.desc",
          label: "Log Level",
          desc: "Daemon log verbosity: debug, info, warn, or error.",
        }),
        Object.freeze({
          key: "log.format",
          type: "enum",
          options: Object.freeze(["text", "json"]),
          labelKey: "rt.log.format.label",
          descKey: "rt.log.format.desc",
          label: "Log Format",
          desc: "Log output format: text or json.",
        }),
        Object.freeze({
          key: "log.file",
          type: "path",
          labelKey: "rt.log.file.label",
          descKey: "rt.log.file.desc",
          label: "Log File",
          desc: "Path to the log file. Leave empty to write logs to stderr only.",
          placeholder: "/var/log/kakera.log",
        }),
        Object.freeze({
          key: "log.max_size",
          type: "bytesize",
          minBytes: 1,
          labelKey: "rt.log.maxSize.label",
          descKey: "rt.log.maxSize.desc",
          label: "Max Log File Size",
          desc: "Rotate the log file when it reaches this size (e.g. 50M).",
          placeholder: "50M",
        }),
        Object.freeze({
          key: "log.max_backups",
          type: "int",
          min: 0,
          max: MAX_INT32,
          labelKey: "rt.log.maxBackups.label",
          descKey: "rt.log.maxBackups.desc",
          label: "Max Log Backups",
          desc: "Number of rotated log files to keep.",
          placeholder: "3",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-proxy",
      titleKey: "rt.section.proxy.title",
      descKey: "rt.section.proxy.desc",
      title: "Static Global Proxy",
      desc: "Static fallback proxy URL and bypass list. Dynamic per-host routing rules are managed in Proxy Routing Rules.",
      fields: Object.freeze([
        Object.freeze({
          key: "proxy.all_proxy",
          type: "proxy_url",
          labelKey: "rt.proxy.allProxy.label",
          descKey: "rt.proxy.allProxy.desc",
          label: "Global Proxy URL",
          desc: "HTTP, HTTPS, SOCKS5, or SOCKS5H proxy URL used when no routing rule matches. Credentials are redacted on read; clear to connect directly.",
          placeholder: "http://127.0.0.1:7890",
        }),
        Object.freeze({
          key: "proxy.no_proxy",
          type: "string_list",
          maxJoinedBytes: MAX_STRING_BYTES,
          labelKey: "rt.proxy.noProxy.label",
          descKey: "rt.proxy.noProxy.desc",
          label: "Bypass List (no_proxy)",
          desc: "Hosts, domain suffixes, or CIDR ranges that bypass the static global proxy (one per line).",
          placeholder: "localhost\n127.0.0.1\n10.0.0.0/8",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-schedule",
      titleKey: "rt.section.schedule.title",
      descKey: "rt.section.schedule.desc",
      title: "Bandwidth Schedule",
      desc: "Recurring weekly overall download speed limits and fallback rate.",
      fields: Object.freeze([
        Object.freeze({
          key: "schedule.enabled",
          type: "bool",
          labelKey: "rt.schedule.enabled.label",
          descKey: "rt.schedule.enabled.desc",
          label: "Enable Bandwidth Schedule",
          desc: "Enable automatic time-of-day download rate switching using the windows below.",
        }),
        Object.freeze({
          key: "schedule.default_limit",
          type: "bytesize",
          minBytes: 0,
          isRate: true,
          labelKey: "rt.schedule.defaultLimit.label",
          descKey: "rt.schedule.defaultLimit.desc",
          label: "Default Speed Limit",
          desc: "Overall download speed limit applied outside all active windows. Use 0 for unlimited, or a binary suffix (K, M, G).",
          placeholder: "0",
        }),
        Object.freeze({
          key: "schedule.windows",
          type: "windows_list",
          labelKey: "rt.schedule.windows.label",
          descKey: "rt.schedule.windows.desc",
          label: "Schedule Windows",
          desc: "Weekly time windows in HH:MM format. Start is 00:00-23:59, end is 00:00-24:00, and overnight windows (start > end) are allowed.",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-network",
      titleKey: "rt.section.network.title",
      descKey: "rt.section.network.desc",
      title: "Network, DNS & HTTP/3",
      desc: "Custom DNS resolvers, DNS-over-HTTPS, IP family preference, and HTTP/3 transport.",
      fields: Object.freeze([
        Object.freeze({
          key: "network.dns_servers",
          type: "string_list",
          labelKey: "rt.network.dnsServers.label",
          descKey: "rt.network.dnsServers.desc",
          label: "DNS Servers",
          desc: "Custom DNS resolver addresses (one per line, e.g. 1.1.1.1 or 8.8.8.8:53). Leave empty to use system DNS.",
          placeholder: "1.1.1.1\n8.8.8.8",
        }),
        Object.freeze({
          key: "network.doh_url",
          type: "http_url",
          labelKey: "rt.network.dohUrl.label",
          descKey: "rt.network.dohUrl.desc",
          label: "DNS-over-HTTPS (DoH) URL",
          desc: "Optional HTTPS endpoint for DNS-over-HTTPS queries.",
          placeholder: "https://dns.google/dns-query",
        }),
        Object.freeze({
          key: "network.ip_preference",
          type: "enum",
          options: Object.freeze(["auto", "ipv4_first", "ipv6_first", "ipv4_only", "ipv6_only"]),
          labelKey: "rt.network.ipPreference.label",
          descKey: "rt.network.ipPreference.desc",
          label: "IP Preference",
          desc: "Preferred IP address family. Switching to or from ipv4_only defers BitTorrent client rebuild until idle if torrents are active.",
        }),
        Object.freeze({
          key: "network.enable_http3",
          type: "bool",
          labelKey: "rt.network.enableHttp3.label",
          descKey: "rt.network.enableHttp3.desc",
          label: "Enable HTTP/3 (QUIC)",
          desc: "Allow HTTP/3 over QUIC for compatible HTTPS downloads.",
        }),
        Object.freeze({
          key: "network.cookies_file",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.network.cookiesFile.label",
          descKey: "rt.network.cookiesFile.desc",
          label: "Cookies File Path",
          desc: "Host path to a Netscape cookies.txt or JSON cookie file loaded on startup and SIGHUP reload. Protected privileged path.",
          placeholder: "/etc/kakera/cookies.txt",
        }),
        Object.freeze({
          key: "network.netrc_enabled",
          type: "bool",
          labelKey: "rt.network.netrcEnabled.label",
          descKey: "rt.network.netrcEnabled.desc",
          label: "Enable .netrc Authentication",
          desc: "Allow loading host credentials from .netrc for HTTP, HLS, DASH, WebDAV, and FTP requests (disabled by default).",
        }),
        Object.freeze({
          key: "network.netrc_path",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.network.netrcPath.label",
          descKey: "rt.network.netrcPath.desc",
          label: ".netrc File Path",
          desc: "Optional host path to a .netrc file (defaults to ~/.netrc when empty and enabled). Protected privileged path.",
          placeholder: "/etc/kakera/.netrc",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-bt",
      titleKey: "rt.section.bt.title",
      descKey: "rt.section.bt.desc",
      title: "BitTorrent Engine & Trackers",
      desc: "BitTorrent engine toggle, peer listener/discovery settings, client identity, and tracker subscriptions.",
      fields: Object.freeze([
        Object.freeze({
          key: "bt.enabled",
          type: "bool",
          labelKey: "rt.bt.enabled.label",
          descKey: "rt.bt.enabled.desc",
          label: "Enable BitTorrent",
          desc: "Enable or disable the BitTorrent engine. Disabling while torrents are active drains existing sessions until idle.",
        }),
        Object.freeze({
          key: "bt.listen_port",
          type: "int",
          min: 0,
          max: 65535,
          labelKey: "rt.bt.listenPort.label",
          descKey: "rt.bt.listenPort.desc",
          label: "BitTorrent Listen Port",
          desc: "TCP/UDP port for incoming BitTorrent peers (0-65535). Deferred until idle when BT sessions are active.",
          placeholder: "26881",
        }),
        Object.freeze({
          key: "bt.enable_dht",
          type: "bool",
          labelKey: "rt.bt.enableDht.label",
          descKey: "rt.bt.enableDht.desc",
          label: "Enable DHT",
          desc: "Enable Distributed Hash Table peer discovery. Deferred until idle when BT sessions are active.",
        }),
        Object.freeze({
          key: "bt.enable_pex",
          type: "bool",
          labelKey: "rt.bt.enablePex.label",
          descKey: "rt.bt.enablePex.desc",
          label: "Enable Peer Exchange (PEX)",
          desc: "Enable BEP-11 Peer Exchange for public torrents. Deferred until idle when BT sessions are active.",
        }),
        Object.freeze({
          key: "bt.enable_lpd",
          type: "bool",
          labelKey: "rt.bt.enableLpd.label",
          descKey: "rt.bt.enableLpd.desc",
          label: "Enable Local Peer Discovery (LPD)",
          desc: "Enable multicast peer discovery on the local network. Deferred until idle when BT sessions are active.",
        }),
        Object.freeze({
          key: "bt.enable_port_forwarding",
          type: "bool",
          labelKey: "rt.bt.enablePortForwarding.label",
          descKey: "rt.bt.enablePortForwarding.desc",
          label: "Enable UPnP/NAT-PMP Port Forwarding",
          desc: "Automatically map the public BitTorrent listen port via UPnP/NAT-PMP (always disabled for private torrents). Deferred until idle when BT sessions are active.",
        }),
        Object.freeze({
          key: "bt.peer_id_prefix",
          type: "string",
          required: true,
          maxLength: 20,
          noAnyControlChars: true,
          labelKey: "rt.bt.peerIdPrefix.label",
          descKey: "rt.bt.peerIdPrefix.desc",
          label: "Peer ID Prefix",
          desc: "Client peer ID prefix (1-20 bytes, preserved untrimmed). Deferred until idle when BT sessions are active.",
          placeholder: "-KK0100-",
        }),
        Object.freeze({
          key: "bt.user_agent",
          type: "string",
          maxLength: 256,
          noAnyControlChars: true,
          noWhitespaceOnly: true,
          labelKey: "rt.bt.userAgent.label",
          descKey: "rt.bt.userAgent.desc",
          label: "BitTorrent User-Agent",
          desc: "Client User-Agent announced in BitTorrent handshakes (0-256 bytes, empty allowed). Deferred until idle when BT sessions are active.",
          placeholder: "Kakera/0.1.0",
        }),
        Object.freeze({
          key: "bt.tracker_subscribe_urls",
          type: "string_list",
          itemFormat: "http_url",
          labelKey: "rt.bt.trackerSubscribeUrls.label",
          descKey: "rt.bt.trackerSubscribeUrls.desc",
          label: "Tracker Subscription URLs",
          desc: "HTTP/HTTPS URLs serving tracker lists to fetch periodically (one per line).",
          placeholder: "https://example.com/trackers_best.txt",
        }),
        Object.freeze({
          key: "bt.tracker_refresh_interval",
          type: "duration",
          labelKey: "rt.bt.trackerRefreshInterval.label",
          descKey: "rt.bt.trackerRefreshInterval.desc",
          label: "Tracker Refresh Interval",
          desc: "How often to refresh subscribed tracker lists (Go duration, e.g. 6h, 24h, 30m).",
          placeholder: "24h",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-bt-anti-leech",
      titleKey: "rt.section.btAntiLeech.title",
      descKey: "rt.section.btAntiLeech.desc",
      title: "BitTorrent Anti-Leech",
      desc: "Public-torrent anti-leech detection, dynamic bans, download tit-for-tat, and progress cheat thresholds. Private torrents are always exempt.",
      subgroups: Object.freeze([
        Object.freeze({ id: "core", titleKey: "rt.btAntiLeech.groupCore", title: "Core Switch & Mode" }),
        Object.freeze({ id: "download", titleKey: "rt.btAntiLeech.groupDownload", title: "Download-Phase Protection" }),
        Object.freeze({ id: "lists", titleKey: "rt.btAntiLeech.groupLists", title: "IP & Client Allow/Block Lists" }),
        Object.freeze({ id: "progress", titleKey: "rt.btAntiLeech.groupProgress", title: "Progress Cheat Detection" }),
      ]),
      fields: Object.freeze([
        Object.freeze({
          key: "bt.anti_leech.enabled",
          subgroup: "core",
          type: "bool",
          labelKey: "rt.btAntiLeech.enabled.label",
          descKey: "rt.btAntiLeech.enabled.desc",
          label: "Enable Anti-Leech",
          desc: "Applies immediately to public torrents only. Disabling clears dynamic bans, progress tracking, and stall pauses right away. When strict tit-for-tat is enabled during active BT sessions, that client toggle waits until idle.",
        }),
        Object.freeze({
          key: "bt.anti_leech.mode",
          subgroup: "core",
          type: "enum",
          options: Object.freeze(["ban", "log_only"]),
          labelKey: "rt.btAntiLeech.mode.label",
          descKey: "rt.btAntiLeech.mode.desc",
          label: "Enforcement Mode",
          desc: "Applies immediately. log_only puts automatic detections (fingerprint, progress cheat, and stall upload pause) into observation mode; static blocked_cidrs and manual bans remain enforced.",
        }),
        Object.freeze({
          key: "bt.anti_leech.ban_ttl",
          subgroup: "core",
          type: "duration",
          minNs: 1e9,
          maxNs: 720 * 3600e9,
          minLabel: "1s",
          maxLabel: "720h",
          noAnyControlChars: true,
          labelKey: "rt.btAntiLeech.banTtl.label",
          descKey: "rt.btAntiLeech.banTtl.desc",
          label: "Dynamic Ban TTL",
          desc: "Applies immediately. Duration for automatic and default manual bans (Go duration in 1s to 720h, e.g. 24h).",
          placeholder: "24h",
        }),
        Object.freeze({
          key: "bt.anti_leech.persist_bans",
          subgroup: "core",
          type: "bool",
          labelKey: "rt.btAntiLeech.persistBans.label",
          descKey: "rt.btAntiLeech.persistBans.desc",
          label: "Persist Dynamic Bans Across Restarts",
          desc: "Applies immediately. Saves active dynamic bans (auto and manual) to SQLite and restores unexpired entries on startup. Disabling keeps in-memory bans and flushes pending writes.",
        }),
        Object.freeze({
          key: "bt.anti_leech.use_builtin_rules",
          subgroup: "core",
          type: "bool",
          labelKey: "rt.btAntiLeech.useBuiltinRules.label",
          descKey: "rt.btAntiLeech.useBuiltinRules.desc",
          label: "Use Built-in Fingerprint Rules",
          desc: "Applies immediately. Enables conservative built-in peer ID and client-name rules for known leeching clients without blocking empty or unknown clients.",
        }),
        Object.freeze({
          key: "bt.anti_leech.ignore_private_ips",
          subgroup: "core",
          type: "bool",
          labelKey: "rt.btAntiLeech.ignorePrivateIps.label",
          descKey: "rt.btAntiLeech.ignorePrivateIps.desc",
          label: "Ignore Private & Local IPs",
          desc: "Applies immediately. Exempts loopback, private (RFC1918/fc00::/7), link-local, and unspecified addresses from all bans (excludes ISP CGNAT 100.64.0.0/10).",
        }),
        Object.freeze({
          key: "bt.anti_leech.strict_tit_for_tat",
          subgroup: "download",
          type: "bool",
          labelKey: "rt.btAntiLeech.strictTitForTat.label",
          descKey: "rt.btAntiLeech.strictTitForTat.desc",
          label: "Strict Download Tit-for-Tat",
          desc: "Disables aggressive upload on public torrents while downloading so peers without wanted pieces receive 0 bytes. Deferred until active BT sessions become idle.",
        }),
        Object.freeze({
          key: "bt.anti_leech.stall_upload_pause_enabled",
          subgroup: "download",
          type: "bool",
          labelKey: "rt.btAntiLeech.stallUploadPauseEnabled.label",
          descKey: "rt.btAntiLeech.stallUploadPauseEnabled.desc",
          label: "Pause Upload on Download Stall",
          desc: "Applies immediately. Pauses uploading a public torrent during downloading when no useful progress occurs before the timeout and upload reaches the byte threshold (observed only in log_only mode).",
        }),
        Object.freeze({
          key: "bt.anti_leech.stall_upload_timeout",
          subgroup: "download",
          type: "duration",
          minNs: 1e9,
          maxNs: 24 * 3600e9,
          minLabel: "1s",
          maxLabel: "24h",
          noAnyControlChars: true,
          labelKey: "rt.btAntiLeech.stallUploadTimeout.label",
          descKey: "rt.btAntiLeech.stallUploadTimeout.desc",
          label: "Stall Upload Timeout",
          desc: "Applies immediately. Consecutive downloading time without useful progress before pausing upload (Go duration in 1s to 24h, e.g. 10m).",
          placeholder: "10m",
        }),
        Object.freeze({
          key: "bt.anti_leech.stall_upload_min_bytes",
          subgroup: "download",
          type: "bytesize",
          minBytes: 16 * KIB,
          maxBytes: 1024 * GIB,
          minLabel: "16K",
          maxLabel: "1024G",
          noAnyControlChars: true,
          labelKey: "rt.btAntiLeech.stallUploadMinBytes.label",
          descKey: "rt.btAntiLeech.stallUploadMinBytes.desc",
          label: "Stall Upload Minimum Bytes",
          desc: "Applies immediately. Minimum uploaded bytes during a stall before pausing upload (16K to 1024G; integer bytes or K, M, G suffix only).",
          placeholder: "64M",
        }),
        Object.freeze({
          key: "bt.anti_leech.allowed_cidrs",
          subgroup: "lists",
          type: "string_list",
          itemFormat: "ip_or_cidr",
          maxItems: 4096,
          labelKey: "rt.btAntiLeech.allowedCidrs.label",
          descKey: "rt.btAntiLeech.allowedCidrs.desc",
          label: "Allowed IPs / CIDRs",
          desc: "Applies immediately. Highest-priority allowlist overriding static blocks, auto bans, and manual bans (one IP or CIDR per line, max 4096; any valid prefix length, no IPv6 zone).",
          placeholder: "203.0.113.10\n198.51.100.0/24\n2001:db8::/32",
        }),
        Object.freeze({
          key: "bt.anti_leech.blocked_cidrs",
          subgroup: "lists",
          type: "string_list",
          itemFormat: "ip_or_cidr",
          maxItems: 4096,
          labelKey: "rt.btAntiLeech.blockedCidrs.label",
          descKey: "rt.btAntiLeech.blockedCidrs.desc",
          label: "Static Blocked IPs / CIDRs",
          desc: "Applies immediately. Permanent blocklist without TTL while anti-leech is enabled, still enforced in log_only mode (one IP or CIDR per line, max 4096; no IPv6 zone).",
          placeholder: "192.0.2.0/24\n2001:db8:bad::/48",
        }),
        Object.freeze({
          key: "bt.anti_leech.allowed_peer_ids",
          subgroup: "lists",
          type: "string_list",
          itemFormat: "anti_leech_pattern",
          maxItems: 512,
          maxItemBytes: 256,
          preserveItemWhitespace: true,
          labelKey: "rt.btAntiLeech.allowedPeerIds.label",
          descKey: "rt.btAntiLeech.allowedPeerIds.desc",
          label: "Allowed Peer IDs",
          desc: "Applies immediately. Exempts fingerprint rules only, never progress cheat (one per line, max 512, <= 256B; case-sensitive prefix or re: Go RE2 regex).",
          placeholder: "-qB\nre:^-TR4",
        }),
        Object.freeze({
          key: "bt.anti_leech.blocked_peer_ids",
          subgroup: "lists",
          type: "string_list",
          itemFormat: "anti_leech_pattern",
          maxItems: 512,
          maxItemBytes: 256,
          preserveItemWhitespace: true,
          labelKey: "rt.btAntiLeech.blockedPeerIds.label",
          descKey: "rt.btAntiLeech.blockedPeerIds.desc",
          label: "Blocked Peer IDs",
          desc: "Applies immediately. Extra peer ID patterns to ban (one per line, max 512, <= 256B; case-sensitive prefix or re: Go RE2 regex).",
          placeholder: "-XL\nre:^-XX",
        }),
        Object.freeze({
          key: "bt.anti_leech.allowed_client_names",
          subgroup: "lists",
          type: "string_list",
          itemFormat: "anti_leech_pattern",
          maxItems: 512,
          maxItemBytes: 256,
          preserveItemWhitespace: true,
          labelKey: "rt.btAntiLeech.allowedClientNames.label",
          descKey: "rt.btAntiLeech.allowedClientNames.desc",
          label: "Allowed Client Names",
          desc: "Applies immediately. Client allowlist only exempts fingerprint rules, never progress cheat (one per line, max 512, <= 256B; case-insensitive substring or re: Go RE2 regex).",
          placeholder: "qBittorrent\nre:(?i)^transmission",
        }),
        Object.freeze({
          key: "bt.anti_leech.blocked_client_names",
          subgroup: "lists",
          type: "string_list",
          itemFormat: "anti_leech_pattern",
          maxItems: 512,
          maxItemBytes: 256,
          preserveItemWhitespace: true,
          labelKey: "rt.btAntiLeech.blockedClientNames.label",
          descKey: "rt.btAntiLeech.blockedClientNames.desc",
          label: "Blocked Client Names",
          desc: "Applies immediately. Extra BEP-10 client-name patterns to ban (one per line, max 512, <= 256B; case-insensitive substring or re: Go RE2 regex).",
          placeholder: "Xunlei\nre:(?i)leech",
        }),
        Object.freeze({
          key: "bt.anti_leech.rule_subscribe_urls",
          subgroup: "lists",
          type: "string_list",
          itemFormat: "http_url",
          maxItems: 16,
          labelKey: "rt.btAntiLeech.ruleSubscribeUrls.label",
          descKey: "rt.btAntiLeech.ruleSubscribeUrls.desc",
          label: "Rule Subscription URLs",
          desc: "Applies immediately. External HTTP/HTTPS anti-leech ruleset URLs fetched periodically (one per line, max 16).",
          placeholder: "https://example.com/anti-leech-rules.txt",
        }),
        Object.freeze({
          key: "bt.anti_leech.rule_refresh_interval",
          subgroup: "lists",
          type: "duration",
          minNs: 60e9,
          maxNs: 720 * 3600e9,
          minLabel: "1m",
          maxLabel: "720h",
          noAnyControlChars: true,
          labelKey: "rt.btAntiLeech.ruleRefreshInterval.label",
          descKey: "rt.btAntiLeech.ruleRefreshInterval.desc",
          label: "Rule Refresh Interval",
          desc: "Applies immediately. How often subscribed anti-leech rulesets are refreshed (Go duration in 1m to 720h, e.g. 6h).",
          placeholder: "6h",
        }),
        Object.freeze({
          key: "bt.anti_leech.progress_cheat_enabled",
          subgroup: "progress",
          type: "bool",
          labelKey: "rt.btAntiLeech.progressCheatEnabled.label",
          descKey: "rt.btAntiLeech.progressCheatEnabled.desc",
          label: "Enable Progress Cheat Detection",
          desc: "Applies immediately. Detects progress rewind, unreported upload stalls, and excessive upload ratio across reconnects.",
        }),
        Object.freeze({
          key: "bt.anti_leech.min_torrent_size",
          subgroup: "progress",
          type: "bytesize",
          minBytes: 16 * KIB,
          maxBytes: 1024 * GIB,
          minLabel: "16K",
          maxLabel: "1024G",
          noAnyControlChars: true,
          labelKey: "rt.btAntiLeech.minTorrentSize.label",
          descKey: "rt.btAntiLeech.minTorrentSize.desc",
          label: "Minimum Torrent Size",
          desc: "Applies immediately. Torrents smaller than this skip progress cheat detection (16K to 1024G; integer bytes or K, M, G suffix only).",
          placeholder: "32M",
        }),
        Object.freeze({
          key: "bt.anti_leech.min_upload_bytes",
          subgroup: "progress",
          type: "bytesize",
          minBytes: 16 * KIB,
          maxBytes: 1024 * GIB,
          minLabel: "16K",
          maxLabel: "1024G",
          noAnyControlChars: true,
          labelKey: "rt.btAntiLeech.minUploadBytes.label",
          descKey: "rt.btAntiLeech.minUploadBytes.desc",
          label: "Minimum Upload Bytes",
          desc: "Applies immediately. Minimum bytes uploaded to a peer before evaluating progress cheat (16K to 1024G; integer bytes or K, M, G suffix only).",
          placeholder: "32M",
        }),
        Object.freeze({
          key: "bt.anti_leech.max_unreported_bytes",
          subgroup: "progress",
          type: "bytesize",
          minBytes: 16 * KIB,
          maxBytes: 1024 * GIB,
          minLabel: "16K",
          maxLabel: "1024G",
          noAnyControlChars: true,
          labelKey: "rt.btAntiLeech.maxUnreportedBytes.label",
          descKey: "rt.btAntiLeech.maxUnreportedBytes.desc",
          label: "Max Unreported Bytes",
          desc: "Applies immediately. Absolute cap on unreported upload for large torrents (16K to 1024G; integer bytes or K, M, G suffix only).",
          placeholder: "64M",
        }),
        Object.freeze({
          key: "bt.anti_leech.max_progress_diff",
          subgroup: "progress",
          type: "float",
          min: 0,
          minExclusive: true,
          max: 1,
          step: "any",
          labelKey: "rt.btAntiLeech.maxProgressDiff.label",
          descKey: "rt.btAntiLeech.maxProgressDiff.desc",
          label: "Max Progress Diff Ratio",
          desc: "Applies immediately. Allowed fraction of unreported upload relative to torrent size in (0, 1] (default 0.10).",
          placeholder: "0.10",
        }),
        Object.freeze({
          key: "bt.anti_leech.max_rewind_diff",
          subgroup: "progress",
          type: "float",
          min: 0,
          minExclusive: true,
          max: 1,
          step: "any",
          labelKey: "rt.btAntiLeech.maxRewindDiff.label",
          descKey: "rt.btAntiLeech.maxRewindDiff.desc",
          label: "Max Progress Rewind Ratio",
          desc: "Applies immediately. Maximum allowed drop in reported peer progress after receiving uploads, in (0, 1] (default 0.05).",
          placeholder: "0.05",
        }),
        Object.freeze({
          key: "bt.anti_leech.max_upload_ratio",
          subgroup: "progress",
          type: "float",
          min: 1,
          minExclusive: false,
          max: 100,
          step: "any",
          labelKey: "rt.btAntiLeech.maxUploadRatio.label",
          descKey: "rt.btAntiLeech.maxUploadRatio.desc",
          label: "Max Upload Ratio",
          desc: "Applies immediately. Maximum cumulative upload ratio per peer per torrent before banning, in [1.0, 100.0] (default 1.10).",
          placeholder: "1.10",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-hooks",
      titleKey: "rt.section.hooks.title",
      descKey: "rt.section.hooks.desc",
      title: "Lifecycle Hooks & Webhooks",
      desc: "Shell hook scripts triggered on download events, shell timeout, and asynchronous HTTP webhooks.",
      fields: Object.freeze([
        Object.freeze({
          key: "hooks.on_download_start",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.hooks.onDownloadStart.label",
          descKey: "rt.hooks.onDownloadStart.desc",
          label: "On Download Start",
          desc: "Script executed when a download starts. Leave empty to disable.",
          placeholder: "/path/to/on-start.sh",
        }),
        Object.freeze({
          key: "hooks.on_download_pause",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.hooks.onDownloadPause.label",
          descKey: "rt.hooks.onDownloadPause.desc",
          label: "On Download Pause",
          desc: "Script executed when a download is paused. Leave empty to disable.",
          placeholder: "/path/to/on-pause.sh",
        }),
        Object.freeze({
          key: "hooks.on_download_stop",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.hooks.onDownloadStop.label",
          descKey: "rt.hooks.onDownloadStop.desc",
          label: "On Download Stop",
          desc: "Script executed when a download is stopped/removed. Leave empty to disable.",
          placeholder: "/path/to/on-stop.sh",
        }),
        Object.freeze({
          key: "hooks.on_download_complete",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.hooks.onDownloadComplete.label",
          descKey: "rt.hooks.onDownloadComplete.desc",
          label: "On Download Complete",
          desc: "Script executed when a download completes. Leave empty to disable.",
          placeholder: "/path/to/on-complete.sh",
        }),
        Object.freeze({
          key: "hooks.on_download_error",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.hooks.onDownloadError.label",
          descKey: "rt.hooks.onDownloadError.desc",
          label: "On Download Error",
          desc: "Script executed when a download fails with an error. Leave empty to disable.",
          placeholder: "/path/to/on-error.sh",
        }),
        Object.freeze({
          key: "hooks.on_bt_download_complete",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.hooks.onBtDownloadComplete.label",
          descKey: "rt.hooks.onBtDownloadComplete.desc",
          label: "On BT Download Complete",
          desc: "Script executed when a BitTorrent download finishes downloading. Leave empty to disable.",
          placeholder: "/path/to/on-bt-complete.sh",
        }),
        Object.freeze({
          key: "hooks.shell_timeout",
          type: "duration",
          labelKey: "rt.hooks.shellTimeout.label",
          descKey: "rt.hooks.shellTimeout.desc",
          label: "Shell Hook Timeout",
          desc: "Maximum execution time for each shell hook script (positive Go duration, e.g. 30s).",
          placeholder: "30s",
        }),
        Object.freeze({
          key: "hooks.webhooks",
          type: "webhooks_list",
          labelKey: "rt.hooks.webhooks.label",
          descKey: "rt.hooks.webhooks.desc",
          label: "Webhooks",
          desc: "Asynchronous HTTP webhook endpoints. Saved secrets and sensitive headers stay redacted on read unless replaced or cleared.",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-webui-api",
      tier1: true,
      titleKey: "rt.section.webuiApi.title",
      descKey: "rt.section.webuiApi.desc",
      title: "WebUI & API v2",
      desc: "Built-in or external WebUI serving, Native API v2 toggle, Prometheus metrics, and pprof.",
      fields: Object.freeze([
        Object.freeze({
          key: "webui.enabled",
          type: "bool",
          labelKey: "rt.webuiApi.webuiEnabled.label",
          descKey: "rt.webuiApi.webuiEnabled.desc",
          label: "Enable WebUI",
          desc: "Serve the WebUI over HTTP. Disabling stops serving new requests after the next page refresh.",
        }),
        Object.freeze({
          key: "webui.dir",
          type: "path",
          noWhitespaceOnly: true,
          labelKey: "rt.webuiApi.webuiDir.label",
          descKey: "rt.webuiApi.webuiDir.desc",
          label: "External WebUI Directory",
          desc: "Optional directory containing a custom static WebUI (e.g. AriaNg). Leave empty to serve the built-in WebUI.",
          placeholder: "/path/to/ariang",
        }),
        Object.freeze({
          key: "api.enabled",
          type: "bool",
          labelKey: "rt.webuiApi.apiEnabled.label",
          descKey: "rt.webuiApi.apiEnabled.desc",
          label: "Enable Native API v2",
          desc: "Expose /api/v2/* endpoints and SSE events. Disabling makes Daemon Configuration unavailable until re-enabled via YAML/CLI.",
        }),
        Object.freeze({
          key: "api.enable_metrics",
          type: "bool",
          labelKey: "rt.webuiApi.enableMetrics.label",
          descKey: "rt.webuiApi.enableMetrics.desc",
          label: "Enable Prometheus Metrics",
          desc: "Expose the /metrics Prometheus scrape endpoint.",
        }),
        Object.freeze({
          key: "api.enable_pprof",
          type: "bool",
          labelKey: "rt.webuiApi.enablePprof.label",
          descKey: "rt.webuiApi.enablePprof.desc",
          label: "Enable pprof Profiling",
          desc: "Expose /debug/pprof runtime profiling endpoints. Protected when no RPC secret is configured.",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-extproto",
      titleKey: "rt.section.extproto.title",
      descKey: "rt.section.extproto.desc",
      title: "External Protocols (S3 / SFTP)",
      desc: "Default S3-compatible object storage and SFTP authentication settings.",
      subgroups: Object.freeze([
        Object.freeze({ id: "s3", titleKey: "rt.extproto.groupS3", title: "S3 Object Storage" }),
        Object.freeze({ id: "sftp", titleKey: "rt.extproto.groupSftp", title: "SFTP" }),
      ]),
      fields: Object.freeze([
        Object.freeze({
          key: "extproto.s3.endpoint",
          subgroup: "s3",
          type: "http_url",
          labelKey: "rt.extproto.s3Endpoint.label",
          descKey: "rt.extproto.s3Endpoint.desc",
          label: "S3 Endpoint URL",
          desc: "Optional HTTP/HTTPS endpoint URL for custom S3-compatible services (e.g. MinIO, R2).",
          placeholder: "https://s3.example.com",
        }),
        Object.freeze({
          key: "extproto.s3.region",
          subgroup: "s3",
          type: "string",
          labelKey: "rt.extproto.s3Region.label",
          descKey: "rt.extproto.s3Region.desc",
          label: "S3 Region",
          desc: "AWS/S3 signing region (e.g. us-east-1).",
          placeholder: "us-east-1",
        }),
        Object.freeze({
          key: "extproto.s3.access_key_id",
          subgroup: "s3",
          type: "string",
          labelKey: "rt.extproto.s3AccessKeyId.label",
          descKey: "rt.extproto.s3AccessKeyId.desc",
          label: "S3 Access Key ID",
          desc: "Access key ID used for S3 request signing.",
        }),
        Object.freeze({
          key: "extproto.s3.secret_access_key",
          subgroup: "s3",
          type: "secret",
          labelKey: "rt.extproto.s3SecretAccessKey.label",
          descKey: "rt.extproto.s3SecretAccessKey.desc",
          label: "S3 Secret Access Key",
          desc: "Secret access key used for S3 request signing. Redacted on read.",
        }),
        Object.freeze({
          key: "extproto.s3.use_path_style",
          subgroup: "s3",
          type: "bool",
          labelKey: "rt.extproto.s3UsePathStyle.label",
          descKey: "rt.extproto.s3UsePathStyle.desc",
          label: "Use Path-Style Addressing",
          desc: "Use https://endpoint/bucket/key instead of virtual-hosted bucket subdomains.",
        }),
        Object.freeze({
          key: "extproto.s3.skip_verify_tls",
          subgroup: "s3",
          type: "bool",
          labelKey: "rt.extproto.s3SkipVerifyTls.label",
          descKey: "rt.extproto.s3SkipVerifyTls.desc",
          label: "Skip TLS Verification",
          desc: "Skip verifying the S3 endpoint TLS certificate. Use only in trusted environments.",
        }),
        Object.freeze({
          key: "extproto.sftp.known_hosts_file",
          subgroup: "sftp",
          type: "path",
          labelKey: "rt.extproto.sftpKnownHostsFile.label",
          descKey: "rt.extproto.sftpKnownHostsFile.desc",
          label: "Known Hosts File",
          desc: "Path to an OpenSSH known_hosts file for SFTP server host key verification.",
          placeholder: "/etc/kakera/known_hosts",
        }),
        Object.freeze({
          key: "extproto.sftp.username",
          subgroup: "sftp",
          type: "string",
          labelKey: "rt.extproto.sftpUsername.label",
          descKey: "rt.extproto.sftpUsername.desc",
          label: "SFTP Username",
          desc: "Default SSH/SFTP username when not specified in the URL.",
        }),
        Object.freeze({
          key: "extproto.sftp.password",
          subgroup: "sftp",
          type: "secret",
          labelKey: "rt.extproto.sftpPassword.label",
          descKey: "rt.extproto.sftpPassword.desc",
          label: "SFTP Password",
          desc: "Default SSH/SFTP password. Redacted on read.",
        }),
        Object.freeze({
          key: "extproto.sftp.private_key_file",
          subgroup: "sftp",
          type: "path",
          labelKey: "rt.extproto.sftpPrivateKeyFile.label",
          descKey: "rt.extproto.sftpPrivateKeyFile.desc",
          label: "SFTP Private Key File",
          desc: "Path to an SSH private key file for public-key authentication.",
          placeholder: "/etc/kakera/id_ed25519",
        }),
        Object.freeze({
          key: "extproto.sftp.passphrase",
          subgroup: "sftp",
          type: "secret",
          labelKey: "rt.extproto.sftpPassphrase.label",
          descKey: "rt.extproto.sftpPassphrase.desc",
          label: "Private Key Passphrase",
          desc: "Passphrase for an encrypted SFTP private key file. Redacted on read.",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-compat",
      tier1: true,
      titleKey: "rt.section.compat.title",
      descKey: "rt.section.compat.desc",
      title: "Client Compatibility (*arr)",
      desc: "qBittorrent WebUI API v2 and Transmission RPC compatibility endpoints for Sonarr, Radarr, Prowlarr, and third-party clients.",
      subgroups: Object.freeze([
        Object.freeze({ id: "qbittorrent", titleKey: "rt.compat.groupQbittorrent", title: "qBittorrent WebUI API v2" }),
        Object.freeze({ id: "transmission", titleKey: "rt.compat.groupTransmission", title: "Transmission RPC" }),
      ]),
      fields: Object.freeze([
        Object.freeze({
          key: "compat.qbittorrent.enabled",
          subgroup: "qbittorrent",
          type: "bool",
          labelKey: "rt.compat.qbEnabled.label",
          descKey: "rt.compat.qbEnabled.desc",
          label: "Enable qBittorrent API v2",
          desc: "Expose qBittorrent WebUI API v2 endpoints on the main HTTP/TLS listener.",
        }),
        Object.freeze({
          key: "compat.qbittorrent.path_prefix",
          subgroup: "qbittorrent",
          type: "string",
          format: "compat_path_prefix",
          maxLength: 128,
          noAnyControlChars: true,
          labelKey: "rt.compat.qbPathPrefix.label",
          descKey: "rt.compat.qbPathPrefix.desc",
          label: "qBittorrent URL Path Prefix",
          desc: "Optional URL base path (e.g. /qb) mounted before /api/v2/*. Leave empty to serve at /api/v2/*.",
          placeholder: "/qb",
        }),
        Object.freeze({
          key: "compat.qbittorrent.username",
          subgroup: "qbittorrent",
          type: "string",
          format: "compat_username",
          maxLength: 128,
          noAnyControlChars: true,
          noWhitespaceOnly: true,
          labelKey: "rt.compat.qbUsername.label",
          descKey: "rt.compat.qbUsername.desc",
          label: "qBittorrent Username",
          desc: "Login username for /api/v2/auth/login (default admin). Required when enabled.",
          placeholder: "admin",
        }),
        Object.freeze({
          key: "compat.qbittorrent.password",
          subgroup: "qbittorrent",
          type: "secret",
          noAnyControlChars: true,
          labelKey: "rt.compat.qbPassword.label",
          descKey: "rt.compat.qbPassword.desc",
          label: "qBittorrent Password",
          desc: "Dedicated login password. Leave empty to fall back to server.rpc_secret. Redacted on read.",
        }),
        Object.freeze({
          key: "compat.transmission.enabled",
          subgroup: "transmission",
          type: "bool",
          labelKey: "rt.compat.trEnabled.label",
          descKey: "rt.compat.trEnabled.desc",
          label: "Enable Transmission RPC",
          desc: "Expose Transmission RPC (/transmission/rpc) on the main HTTP/TLS listener.",
        }),
        Object.freeze({
          key: "compat.transmission.path_prefix",
          subgroup: "transmission",
          type: "string",
          format: "compat_path_prefix",
          maxLength: 128,
          noAnyControlChars: true,
          labelKey: "rt.compat.trPathPrefix.label",
          descKey: "rt.compat.trPathPrefix.desc",
          label: "Transmission URL Path Prefix",
          desc: "Optional URL base path (e.g. /tr) mounted before /transmission/rpc. Leave empty to serve at /transmission/rpc.",
          placeholder: "/tr",
        }),
        Object.freeze({
          key: "compat.transmission.username",
          subgroup: "transmission",
          type: "string",
          format: "compat_username",
          maxLength: 128,
          noAnyControlChars: true,
          noWhitespaceOnly: true,
          labelKey: "rt.compat.trUsername.label",
          descKey: "rt.compat.trUsername.desc",
          label: "Transmission Username",
          desc: "HTTP Basic Auth username for /transmission/rpc (default admin). Required when enabled.",
          placeholder: "admin",
        }),
        Object.freeze({
          key: "compat.transmission.password",
          subgroup: "transmission",
          type: "secret",
          noAnyControlChars: true,
          labelKey: "rt.compat.trPassword.label",
          descKey: "rt.compat.trPassword.desc",
          label: "Transmission Password",
          desc: "Dedicated HTTP Basic Auth password. Leave empty to fall back to server.rpc_secret. Redacted on read.",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-automation",
      titleKey: "rt.section.automation.title",
      descKey: "rt.section.automation.desc",
      title: "Automation (Watch & RSS)",
      desc: "Automated task ingestion via host watch directories and RSS feed subscriptions.",
      subgroups: Object.freeze([
        Object.freeze({ id: "general", titleKey: "rt.automation.groupGeneral", title: "General" }),
        Object.freeze({ id: "watch", titleKey: "rt.automation.groupWatch", title: "Watch Directories" }),
        Object.freeze({ id: "rss", titleKey: "rt.automation.groupRss", title: "RSS Subscriptions" }),
      ]),
      fields: Object.freeze([
        Object.freeze({
          key: "automation.enabled",
          subgroup: "general",
          type: "bool",
          labelKey: "rt.automation.enabled.label",
          descKey: "rt.automation.enabled.desc",
          label: "Enable Automation",
          desc: "Master switch enabling automated watch directory scanning and RSS feed polling.",
        }),
        Object.freeze({
          key: "automation.watch.enabled",
          subgroup: "watch",
          type: "bool",
          labelKey: "rt.automation.watchEnabled.label",
          descKey: "rt.automation.watchEnabled.desc",
          label: "Enable Watch Directories",
          desc: "Periodically scan configured host watch directories for .torrent, .magnet, and URL list files.",
        }),
        Object.freeze({
          key: "automation.watch.poll_interval",
          subgroup: "watch",
          type: "duration",
          minNs: 1e9,
          minLabel: "1s",
          labelKey: "rt.automation.watchPollInterval.label",
          descKey: "rt.automation.watchPollInterval.desc",
          label: "Watch Poll Interval",
          desc: "How often watch directories are scanned (duration >= 1s, default 10s).",
          placeholder: "10s",
        }),
        Object.freeze({
          key: "automation.watch.settle_delay",
          subgroup: "watch",
          type: "duration",
          allowZero: true,
          minNs: 0,
          minLabel: "0s",
          labelKey: "rt.automation.watchSettleDelay.label",
          descKey: "rt.automation.watchSettleDelay.desc",
          label: "File Settle Delay",
          desc: "Debounce window requiring file size and mtime to remain stable before ingestion (duration >= 0s, default 2s).",
          placeholder: "2s",
        }),
        Object.freeze({
          key: "automation.watch.max_file_size",
          subgroup: "watch",
          type: "bytesize",
          minBytes: 1,
          maxBytes: 32 * MIB,
          minLabel: "1B",
          maxLabel: "32M",
          labelKey: "rt.automation.watchMaxFileSize.label",
          descKey: "rt.automation.watchMaxFileSize.desc",
          label: "Max Watched File Size",
          desc: "Maximum size of a single watched file to read (1B to 32M, default 10M).",
          placeholder: "10M",
        }),
        Object.freeze({
          key: "automation.watch.dirs",
          subgroup: "watch",
          type: "watch_dirs_list",
          labelKey: "rt.automation.watchDirs.label",
          descKey: "rt.automation.watchDirs.desc",
          label: "Watch Directories",
          desc: "Host directories monitored for automatic task ingestion. Tier 1 privileged field (in-memory only; requires server.rpc_secret to edit remotely).",
        }),
        Object.freeze({
          key: "automation.rss.enabled",
          subgroup: "rss",
          type: "bool",
          labelKey: "rt.automation.rssEnabled.label",
          descKey: "rt.automation.rssEnabled.desc",
          label: "Enable RSS Subscriptions",
          desc: "Periodically poll configured RSS/Atom feeds and enqueue items matching active rules.",
        }),
        Object.freeze({
          key: "automation.rss.default_interval",
          subgroup: "rss",
          type: "duration",
          minNs: 60e9,
          minLabel: "1m",
          labelKey: "rt.automation.rssDefaultInterval.label",
          descKey: "rt.automation.rssDefaultInterval.desc",
          label: "Default RSS Poll Interval",
          desc: "Default poll interval for feeds without a custom interval (duration >= 1m and >= Min Interval, default 15m).",
          placeholder: "15m",
        }),
        Object.freeze({
          key: "automation.rss.min_interval",
          subgroup: "rss",
          type: "duration",
          minNs: 30e9,
          minLabel: "30s",
          labelKey: "rt.automation.rssMinInterval.label",
          descKey: "rt.automation.rssMinInterval.desc",
          label: "Minimum RSS Poll Interval",
          desc: "Lower bound for any RSS feed polling interval (duration >= 30s, default 1m).",
          placeholder: "1m",
        }),
        Object.freeze({
          key: "automation.rss.fetch_timeout",
          subgroup: "rss",
          type: "duration",
          minNs: 1e9,
          minLabel: "1s",
          labelKey: "rt.automation.rssFetchTimeout.label",
          descKey: "rt.automation.rssFetchTimeout.desc",
          label: "RSS Fetch Timeout",
          desc: "HTTP timeout for fetching an RSS feed or torrent metadata (duration >= 1s, default 30s).",
          placeholder: "30s",
        }),
        Object.freeze({
          key: "automation.rss.max_feed_bytes",
          subgroup: "rss",
          type: "bytesize",
          minBytes: 1,
          maxBytes: 16 * MIB,
          minLabel: "1B",
          maxLabel: "16M",
          labelKey: "rt.automation.rssMaxFeedBytes.label",
          descKey: "rt.automation.rssMaxFeedBytes.desc",
          label: "Max RSS Feed Size",
          desc: "Maximum response body size allowed when fetching an RSS/Atom feed (1B to 16M, default 4M).",
          placeholder: "4M",
        }),
        Object.freeze({
          key: "automation.rss.max_concurrent_fetches",
          subgroup: "rss",
          type: "int",
          min: 1,
          max: 16,
          labelKey: "rt.automation.rssMaxConcurrentFetches.label",
          descKey: "rt.automation.rssMaxConcurrentFetches.desc",
          label: "Max Concurrent RSS Fetches",
          desc: "Maximum number of RSS feeds fetched in parallel (1 to 16, default 3).",
          placeholder: "3",
        }),
        Object.freeze({
          key: "automation.rss.max_items_per_feed",
          subgroup: "rss",
          type: "int",
          min: 1,
          max: 2000,
          labelKey: "rt.automation.rssMaxItemsPerFeed.label",
          descKey: "rt.automation.rssMaxItemsPerFeed.desc",
          label: "Max Items Per Feed",
          desc: "Maximum number of entries parsed from a single RSS/Atom response (1 to 2000, default 200).",
          placeholder: "200",
        }),
        Object.freeze({
          key: "automation.rss.seen_retention_days",
          subgroup: "rss",
          type: "int",
          min: 1,
          max: 3650,
          labelKey: "rt.automation.rssSeenRetentionDays.label",
          descKey: "rt.automation.rssSeenRetentionDays.desc",
          label: "History Retention (Days)",
          desc: "Days to retain RSS seen items and watch ingestion history before pruning (1 to 3650, default 90).",
          placeholder: "90",
        }),
      ]),
    }),
    Object.freeze({
      id: "rt-streaming",
      titleKey: "rt.section.streaming.title",
      descKey: "rt.section.streaming.desc",
      title: "Streaming (HLS / DASH)",
      desc: "MPEG-DASH engine toggle, multi-track audio/subtitle selection, and HLS live recording limits.",
      fields: Object.freeze([
        Object.freeze({
          key: "streaming.dash_enabled",
          type: "bool",
          labelKey: "rt.streaming.dashEnabled.label",
          descKey: "rt.streaming.dashEnabled.desc",
          label: "Enable MPEG-DASH (.mpd)",
          desc: "Enable the static VOD MPEG-DASH protocol engine for dash+http(s):// and .mpd URLs.",
        }),
        Object.freeze({
          key: "streaming.track_selection",
          type: "enum",
          options: Object.freeze(["default", "all", "video_only"]),
          labelKey: "rt.streaming.trackSelection.label",
          descKey: "rt.streaming.trackSelection.desc",
          label: "Track Selection Mode",
          desc: "Multi-track selection policy for HLS and DASH streams: default, all, or video_only.",
        }),
        Object.freeze({
          key: "streaming.audio_languages",
          type: "string_list",
          maxItems: 64,
          maxItemBytes: 64,
          labelKey: "rt.streaming.audioLanguages.label",
          descKey: "rt.streaming.audioLanguages.desc",
          label: "Preferred Audio Languages",
          desc: "BCP-47 language tags to prefer for external audio tracks (one per line, e.g. en, ja, zh-CN, or * for all).",
          placeholder: "en\nja",
        }),
        Object.freeze({
          key: "streaming.subtitle_languages",
          type: "string_list",
          maxItems: 64,
          maxItemBytes: 64,
          labelKey: "rt.streaming.subtitleLanguages.label",
          descKey: "rt.streaming.subtitleLanguages.desc",
          label: "Preferred Subtitle Languages",
          desc: "BCP-47 language tags to select for subtitle tracks (one per line, e.g. zh-CN, en, or * for all).",
          placeholder: "zh-CN\nen",
        }),
        Object.freeze({
          key: "streaming.hls_live_max_duration",
          type: "duration",
          allowZero: true,
          minNs: 0,
          minLabel: "0s",
          noAnyControlChars: true,
          labelKey: "rt.streaming.hlsLiveMaxDuration.label",
          descKey: "rt.streaming.hlsLiveMaxDuration.desc",
          label: "HLS Live Max Duration",
          desc: "Stop and finalize HLS live recording after this duration (0s disables limit, e.g. 2h).",
          placeholder: "0s",
        }),
        Object.freeze({
          key: "streaming.hls_live_max_bytes",
          type: "bytesize",
          minBytes: 0,
          noAnyControlChars: true,
          labelKey: "rt.streaming.hlsLiveMaxBytes.label",
          descKey: "rt.streaming.hlsLiveMaxBytes.desc",
          label: "HLS Live Max Size",
          desc: "Stop and finalize HLS live recording after writing this many bytes (0 disables limit, e.g. 4G).",
          placeholder: "0",
        }),
        Object.freeze({
          key: "streaming.hls_live_stall_timeout",
          type: "duration",
          minNs: 5e9,
          minLabel: "5s",
          noAnyControlChars: true,
          labelKey: "rt.streaming.hlsLiveStallTimeout.label",
          descKey: "rt.streaming.hlsLiveStallTimeout.desc",
          label: "HLS Live Stall Timeout",
          desc: "Finalize an HLS live recording if no new media segments arrive within this duration (>= 5s, default 60s).",
          placeholder: "60s",
        }),
        Object.freeze({
          key: "streaming.hls_live_from_start",
          type: "bool",
          labelKey: "rt.streaming.hlsLiveFromStart.label",
          descKey: "rt.streaming.hlsLiveFromStart.desc",
          label: "Record HLS Live From Window Start",
          desc: "When enabled, start recording from the oldest segment in the current live playlist window instead of the live edge.",
        }),
      ]),
    }),
  ]);

  const SECTION_BY_ID = new Map(SECTIONS.map((sec) => [sec.id, sec]));
  const FIELD_BY_KEY = new Map();
  const SECTION_FOR_KEY = new Map();
  for (const sec of SECTIONS) {
    for (const field of sec.fields) {
      FIELD_BY_KEY.set(field.key, field);
      SECTION_FOR_KEY.set(field.key, sec.id);
    }
  }

  function isSectionId(id) {
    return typeof id === "string" && SECTION_BY_ID.has(id);
  }

  function asStringArray(val) {
    return Array.isArray(val) ? val.filter((v) => typeof v === "string") : [];
  }

  function cloneValue(val) {
    if (val === null || val === undefined || typeof val !== "object") return val;
    if (Array.isArray(val)) return val.map(cloneValue);
    const out = {};
    for (const k of Object.keys(val)) {
      out[k] = cloneValue(val[k]);
    }
    return out;
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(str).length;
    }
    return str.length;
  }

  const COMPAT_RESERVED_PREFIXES = Object.freeze(["/jsonrpc", "/healthz", "/metrics", "/debug", "/api"]);
  const COMPAT_PATH_SEGMENT_RE = /^[A-Za-z0-9._~-]+$/;

  function validateCompatPathPrefix(rawValue) {
    const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
    if (containsRedacted(str)) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(
          i18nKey("rt.err.redactedNotAllowed"),
          null,
          "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
        ),
      };
    }
    if (str === "") {
      return { ok: true, value: "", error: null };
    }
    if (hasAnyControlChar(str)) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks."),
      };
    }
    if (utf8ByteLength(str) > 128) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(i18nKey("rt.err.tooLong"), { max: 128 }, "Exceeds maximum length of 128 bytes."),
      };
    }
    if (!str.startsWith("/") || str.endsWith("/")) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(
          i18nKey("rt.err.invalidPathPrefix"),
          null,
          "Enter an empty value or a URL path prefix like /qb (starting with '/', no trailing '/', valid segments, and not colliding with reserved routes)."
        ),
      };
    }
    const segs = str.slice(1).split("/");
    for (const seg of segs) {
      if (!seg || seg === "." || seg === ".." || !COMPAT_PATH_SEGMENT_RE.test(seg)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(
            i18nKey("rt.err.invalidPathPrefix"),
            null,
            "Enter an empty value or a URL path prefix like /qb (starting with '/', no trailing '/', valid segments, and not colliding with reserved routes)."
          ),
        };
      }
    }
    const lower = str.toLowerCase();
    for (const reserved of COMPAT_RESERVED_PREFIXES) {
      if (lower === reserved || lower.startsWith(reserved + "/")) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(
            i18nKey("rt.err.invalidPathPrefix"),
            null,
            "Enter an empty value or a URL path prefix like /qb (starting with '/', no trailing '/', valid segments, and not colliding with reserved routes)."
          ),
        };
      }
    }
    return { ok: true, value: str, error: null };
  }

  function validateCompatUsername(rawValue) {
    const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
    if (containsRedacted(str)) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(
          i18nKey("rt.err.redactedNotAllowed"),
          null,
          "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
        ),
      };
    }
    if (hasAnyControlChar(str)) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks."),
      };
    }
    if (str.includes(":")) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(i18nKey("rt.err.compatUsernameColon"), null, "Username must not contain ':'."),
      };
    }
    const trimmed = str.trim();
    if (str !== "" && trimmed === "") {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(i18nKey("rt.err.whitespaceOnly"), null, "Value must not be whitespace-only."),
      };
    }
    if (utf8ByteLength(trimmed) > 128) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(i18nKey("rt.err.tooLong"), { max: 128 }, "Exceeds maximum length of 128 bytes."),
      };
    }
    return { ok: true, value: trimmed, error: null };
  }

  function compatMountPathsOverlap(qbPrefix, trPrefix) {
    const qbMount = String(qbPrefix || "").toLowerCase() + "/api/v2";
    const trMount = String(trPrefix || "").toLowerCase() + "/transmission/rpc";
    return qbMount === trMount || qbMount.startsWith(trMount + "/") || trMount.startsWith(qbMount + "/");
  }

  function hasLineOrNulControl(str) {
    return /[\x00\r\n]/.test(str);
  }

  function hasAnyControlChar(str) {
    return /[\x00-\x1f\x7f]/.test(str);
  }

  function containsRedacted(str) {
    const schema = globalThis.kakeraOptionsSchema;
    if (schema && typeof schema.isRedactedValue === "function") {
      return Boolean(schema.isRedactedValue(str));
    }
    return typeof str === "string" && /\[redacted\]/i.test(str);
  }

  function isRedactedForField(field, val) {
    if (!field || typeof val !== "string" || !val) return false;
    if (field.type === "secret") return val === "[REDACTED]";
    if (field.type === "proxy_url") return containsRedacted(val);
    return false;
  }

  function isValidHttpUrl(raw) {
    const trimmed = String(raw || "").trim();
    if (!trimmed || hasAnyControlChar(trimmed) || /\s/.test(trimmed)) return false;
    if (!/^https?:\/\/[^/?#]/i.test(trimmed)) return false;
    try {
      const u = new URL(trimmed);
      return (u.protocol === "http:" || u.protocol === "https:") && Boolean(u.hostname);
    } catch (_) {
      return false;
    }
  }

  function validateProxyUrl(raw) {
    const s = String(raw || "").trim();
    if (!s) return { ok: true, value: "", error: null };
    if (hasLineOrNulControl(s) || /\s/.test(s)) {
      return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
    }
    const sep = s.indexOf("://");
    if (sep <= 0 || !ALLOWED_PROXY_SCHEMES.has(s.slice(0, sep).toLowerCase() + ":")) {
      return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
    }
    if (containsRedacted(s)) {
      return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
    }
    const after = s.slice(sep + 3);
    const slashIdx = after.search(/[/?#]/);
    const authority = slashIdx === -1 ? after : after.slice(0, slashIdx);
    const atIdx = authority.lastIndexOf("@");
    if (atIdx !== -1) {
      const userinfo = authority.slice(0, atIdx);
      if (/\[redacted\]|\*\*\*/i.test(userinfo)) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
      }
      try {
        if (/\[redacted\]|\*\*\*/i.test(decodeURIComponent(userinfo))) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
        }
      } catch (_) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
      }
    }
    const hostPort = atIdx === -1 ? authority : authority.slice(atIdx + 1);
    if (!hostPort || hostPort === "[]") {
      return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
    }
    const hpMatch = hostPort.startsWith("[")
      ? /^\[[^\]]+\](?::(\d+))?$/.exec(hostPort)
      : /^[^:]+(?::(\d+))?$/.exec(hostPort);
    if (!hpMatch) {
      return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
    }
    if (hpMatch[1] !== undefined) {
      const port = Number(hpMatch[1]);
      if (!Number.isInteger(port) || port < 1 || port > 65535) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
      }
    }
    try {
      const parsed = new URL("http://" + after);
      if (!parsed.hostname || (parsed.pathname && parsed.pathname !== "/") || parsed.search || parsed.hash) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
      }
    } catch (_) {
      return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidProxyUrl"), null, "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://).") };
    }
    return { ok: true, value: s, error: null };
  }

  function parseGoDurationNs(raw) {
    if (typeof raw !== "string") return null;
    const s = raw.trim();
    if (!s || s === "0") return 0;
    if (s.startsWith("-")) return null;
    const body = s.startsWith("+") ? s.slice(1) : s;
    if (!body) return null;
    const tokenRE = /(\d+(?:\.\d+)?|\.\d+)(ns|us|\u00b5s|\u03bcs|ms|s|m|h)/g;
    let total = 0;
    let lastIndex = 0;
    let match;
    while ((match = tokenRE.exec(body)) !== null) {
      if (match.index !== lastIndex) return null;
      lastIndex = tokenRE.lastIndex;
      const num = Number(match[1]);
      const mult = DURATION_UNIT_NS[match[2]];
      if (!Number.isFinite(num) || !mult) return null;
      total += num * mult;
    }
    if (lastIndex !== body.length || !Number.isFinite(total)) return null;
    return total;
  }

  const STRICT_FLOAT_RE = /^[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$/;

  function parseStrictFloat(raw) {
    if (typeof raw === "number") {
      return Number.isFinite(raw) ? (raw === 0 ? 0 : raw) : null;
    }
    if (typeof raw !== "string") return null;
    if (hasAnyControlChar(raw)) return null;
    const trimmed = raw.trim();
    if (!trimmed || !STRICT_FLOAT_RE.test(trimmed)) return null;
    const n = Number(trimmed);
    if (!Number.isFinite(n)) return null;
    return n === 0 ? 0 : n;
  }

  function isValidIPv4(ip) {
    const parts = String(ip).split(".");
    if (parts.length !== 4) return false;
    for (const part of parts) {
      if (!/^(0|[1-9]\d{0,2})$/.test(part)) return false;
      const n = Number(part);
      if (n < 0 || n > 255) return false;
    }
    return true;
  }

  function isValidIPv6(ip) {
    const str = String(ip);
    if (!str || str.includes("%") || /\s/.test(str)) return false;
    const dblIdx = str.indexOf("::");
    if (dblIdx !== -1 && str.indexOf("::", dblIdx + 2) !== -1) {
      return false;
    }
    const hasCompression = dblIdx !== -1;
    const halves = hasCompression ? [str.slice(0, dblIdx), str.slice(dblIdx + 2)] : [str];
    let groupCount = 0;

    for (let h = 0; h < halves.length; h++) {
      const half = halves[h];
      if (!half) continue;
      const tokens = half.split(":");
      for (let tIdx = 0; tIdx < tokens.length; tIdx++) {
        const tok = tokens[tIdx];
        if (!tok) return false;
        const isLastToken = h === halves.length - 1 && tIdx === tokens.length - 1;
        if (tok.includes(".")) {
          if (!isLastToken || !isValidIPv4(tok)) return false;
          groupCount += 2;
        } else {
          if (!/^[0-9a-fA-F]{1,4}$/.test(tok)) return false;
          groupCount += 1;
        }
      }
    }

    return hasCompression ? groupCount < 8 : groupCount === 8;
  }

  function isValidIPOrCIDR(raw) {
    if (typeof raw !== "string") return false;
    if (!raw || raw.trim() !== raw || hasAnyControlChar(raw) || raw.includes("%") || /\s/.test(raw)) {
      return false;
    }
    const slashIdx = raw.indexOf("/");
    if (slashIdx === -1) {
      return isValidIPv4(raw) || isValidIPv6(raw);
    }
    const parts = raw.split("/");
    if (parts.length !== 2) return false;
    const ipStr = parts[0];
    const bitsStr = parts[1];
    if (!/^(0|[1-9]\d{0,2})$/.test(bitsStr)) return false;
    const bits = Number(bitsStr);
    if (isValidIPv4(ipStr)) return bits >= 0 && bits <= 32;
    if (isValidIPv6(ipStr)) return bits >= 0 && bits <= 128;
    return false;
  }

  function parseStringList(raw, preserveWhitespace) {
    if (Array.isArray(raw)) {
      if (preserveWhitespace) {
        return raw.map((v) => String(v === undefined || v === null ? "" : v)).filter((v) => v.trim() !== "");
      }
      return raw.map((v) => String(v === undefined || v === null ? "" : v).trim()).filter(Boolean);
    }
    const text = raw === undefined || raw === null ? "" : String(raw);
    const lines = text.split(/\r?\n/);
    if (preserveWhitespace) {
      return lines.filter((line) => line.trim() !== "");
    }
    return lines.map((line) => line.trim()).filter(Boolean);
  }

  function parseClockMinute(raw, allow2400) {
    if (typeof raw !== "string" || hasLineOrNulControl(raw)) return null;
    const trimmed = raw.trim();
    const m = /^(\d{2}):(\d{2})$/.exec(trimmed);
    if (!m) return null;
    const hh = Number(m[1]);
    const mm = Number(m[2]);
    if (hh === 24 && mm === 0 && allow2400) return 24 * 60;
    if (hh < 0 || hh > 23 || mm < 0 || mm > 59) return null;
    return hh * 60 + mm;
  }

  function normalizeWeekdays(raw) {
    const seen = new Set();
    if (Array.isArray(raw)) {
      for (const item of raw) {
        const v = String(item || "").trim().toLowerCase();
        if (WEEKDAY_ORDER.has(v)) seen.add(v);
      }
    }
    return Array.from(seen).sort((a, b) => WEEKDAY_ORDER.get(a) - WEEKDAY_ORDER.get(b));
  }

  function normalizeWebhookEvents(raw) {
    const seen = new Set();
    if (Array.isArray(raw)) {
      for (const item of raw) {
        const v = String(item || "").trim().toLowerCase();
        if (WEBHOOK_EVENT_ORDER.has(v)) seen.add(v);
      }
    }
    return Array.from(seen).sort((a, b) => WEBHOOK_EVENT_ORDER.get(a) - WEBHOOK_EVENT_ORDER.get(b));
  }

  function toWindowDraft(raw) {
    if (!Array.isArray(raw)) return [];
    return raw.map((w) => ({
      days: normalizeWeekdays(w && w.days),
      start: w && w.start !== undefined && w.start !== null ? String(w.start) : "",
      end: w && w.end !== undefined && w.end !== null ? String(w.end) : "",
      limit: w && w.limit !== undefined && w.limit !== null ? String(w.limit) : "",
    }));
  }

  function toWebhookDraft(raw) {
    if (!Array.isArray(raw)) return [];
    return raw.map((wh) => {
      const url = wh && wh.url !== undefined && wh.url !== null ? String(wh.url) : "";
      const rawSecret = wh && wh.secret !== undefined && wh.secret !== null ? String(wh.secret) : "";
      const origHasSecret = rawSecret === "[REDACTED]";
      const headers = [];
      if (wh && wh.headers && typeof wh.headers === "object" && !Array.isArray(wh.headers)) {
        const keys = Object.keys(wh.headers).sort();
        for (const k of keys) {
          const v = wh.headers[k] === undefined || wh.headers[k] === null ? "" : String(wh.headers[k]);
          const origRedacted = v === "[REDACTED]";
          headers.push({
            name: k,
            origName: k.trim().toLowerCase(),
            origRedacted,
            value: origRedacted ? "" : v,
            valueMode: origRedacted ? "keep" : "plain",
          });
        }
      }
      return {
        url,
        origUrl: url.trim(),
        origHasSecret,
        secret: origHasSecret ? "" : rawSecret,
        secretMode: origHasSecret ? "keep" : "plain",
        headers,
        events: normalizeWebhookEvents(wh && wh.events),
        timeout: wh && wh.timeout !== undefined && wh.timeout !== null && String(wh.timeout) !== "" ? String(wh.timeout) : "10s",
        max_retries: wh && wh.max_retries !== undefined && wh.max_retries !== null ? String(wh.max_retries) : "",
        retry_base_wait:
          wh && wh.retry_base_wait !== undefined && wh.retry_base_wait !== null && String(wh.retry_base_wait) !== ""
            ? String(wh.retry_base_wait)
            : "500ms",
      };
    });
  }

  function resolveWebhookSecretValue(row) {
    if (!row) return "";
    if (row.secretMode === "keep") return "[REDACTED]";
    if (row.secretMode === "clear") return "";
    if (row.secretMode === "replace") return row.secret === "" ? "[REDACTED]" : String(row.secret ?? "");
    return String(row.secret ?? "");
  }

  function resolveWebhookHeaderValue(hdr) {
    if (!hdr) return "";
    if (hdr.valueMode === "keep") return "[REDACTED]";
    if (hdr.valueMode === "clear") return "";
    if (hdr.valueMode === "replace") return hdr.value === "" ? "[REDACTED]" : String(hdr.value ?? "");
    return String(hdr.value ?? "");
  }

  function countTrimmedWebhookUrl(list, trimmedUrl) {
    if (!Array.isArray(list) || !trimmedUrl) return 0;
    let count = 0;
    for (const item of list) {
      if (String((item && item.url) || "").trim() === trimmedUrl) count++;
    }
    return count;
  }

  function canPreserveWebhookRedacted(row, allRows, serverWebhooks) {
    const trimmed = String((row && row.url) || "").trim();
    if (!trimmed || !row || !row.origUrl || trimmed !== row.origUrl) return false;
    if (countTrimmedWebhookUrl(allRows, trimmed) !== 1) return false;
    if (countTrimmedWebhookUrl(serverWebhooks, trimmed) !== 1) return false;
    return true;
  }

  function canPreserveHeaderRedacted(hdr, rowHeaders, row, allRows, serverWebhooks) {
    if (!hdr || !hdr.origRedacted) return false;
    if (!canPreserveWebhookRedacted(row, allRows, serverWebhooks)) return false;
    const norm = String(hdr.name || "").trim().toLowerCase();
    if (!norm || !hdr.origName || norm !== hdr.origName) return false;
    let draftCount = 0;
    for (const h of rowHeaders) {
      if (String((h && h.name) || "").trim().toLowerCase() === norm) draftCount++;
    }
    if (draftCount !== 1) return false;
    const trimmedUrl = String(row.url || "").trim();
    const matched = Array.isArray(serverWebhooks)
      ? serverWebhooks.find((w) => String((w && w.url) || "").trim() === trimmedUrl)
      : null;
    if (!matched || !matched.headers || typeof matched.headers !== "object") return false;
    let srvCount = 0;
    for (const k of Object.keys(matched.headers)) {
      if (k.trim().toLowerCase() === norm) srvCount++;
    }
    return srvCount === 1;
  }

  function computeWebhookPreserveSig(rows, serverWebhooks) {
    if (!Array.isArray(rows)) return "";
    return rows
      .map((row) => {
        const wOk = row && row.origHasSecret ? (canPreserveWebhookRedacted(row, rows, serverWebhooks) ? "1" : "0") : "-";
        const hSigs = Array.isArray(row && row.headers)
          ? row.headers
              .map((h) => (h && h.origRedacted ? (canPreserveHeaderRedacted(h, row.headers, row, rows, serverWebhooks) ? "1" : "0") : "-"))
              .join("")
          : "";
        return wOk + ":" + hSigs;
      })
      .join("|");
  }

  function canonicalizeWindow(row) {
    const start = String((row && row.start) || "").trim();
    const end = String((row && row.end) || "").trim();
    const limitRaw = String((row && row.limit) ?? "").trim();
    const limitParsed = parseByteSize(limitRaw);
    return {
      days: normalizeWeekdays(row && row.days),
      start,
      end,
      limit: limitParsed !== null ? limitParsed : "raw:" + limitRaw,
    };
  }

  function canonicalizeWebhook(row) {
    const headers = Array.isArray(row && row.headers)
      ? row.headers
          .map((h) => [String((h && h.name) || "").trim(), resolveWebhookHeaderValue(h)])
          .sort((a, b) => (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : a[1] < b[1] ? -1 : a[1] > b[1] ? 1 : 0))
      : [];
    const timeoutRaw = String((row && row.timeout) || "").trim();
    const timeoutNs = parseGoDurationNs(timeoutRaw);
    const waitRaw = String((row && row.retry_base_wait) || "").trim();
    const waitNs = parseGoDurationNs(waitRaw);
    const retriesRaw = String((row && row.max_retries) ?? "").trim();
    return {
      url: String((row && row.url) || "").trim(),
      secret: resolveWebhookSecretValue(row),
      headers,
      events: normalizeWebhookEvents(row && row.events),
      timeout: timeoutNs !== null && timeoutNs > 0 ? timeoutNs : "raw:" + timeoutRaw,
      max_retries: retriesRaw,
      retry_base_wait: waitNs !== null && waitNs > 0 ? waitNs : "raw:" + waitRaw,
    };
  }

  function validateWindows(rawValue) {
    const rows = Array.isArray(rawValue) ? rawValue : [];
    const out = [];
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const rowNum = i + 1;
      const startStr = String(row.start ?? "").trim();
      const endStr = String(row.end ?? "").trim();
      const limitStr = String(row.limit ?? "").trim();
      const startMin = parseClockMinute(startStr, false);
      if (startMin === null) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.windowInvalidStart"), { row: rowNum }, "Window " + rowNum + ": start time must be HH:MM (00:00-23:59)."),
        };
      }
      const endMin = parseClockMinute(endStr, true);
      if (endMin === null) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.windowInvalidEnd"), { row: rowNum }, "Window " + rowNum + ": end time must be HH:MM (00:00-24:00)."),
        };
      }
      if (startMin === endMin) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.windowSameTime"), { row: rowNum }, "Window " + rowNum + ": start and end times must differ."),
        };
      }
      if (hasLineOrNulControl(String(row.limit ?? ""))) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks."),
        };
      }
      const parsedLimit = parseByteSize(limitStr);
      if (!limitStr || parsedLimit === null || parsedLimit < 0) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.windowInvalidLimit"), { row: rowNum }, "Window " + rowNum + ": limit must be 0 or a byte rate (e.g. 512K, 2M, 1G)."),
        };
      }
      out.push({
        days: normalizeWeekdays(row.days),
        start: startStr,
        end: endStr,
        limit: limitStr,
      });
    }
    return { ok: true, value: out, error: null };
  }

  function validateWebhooks(rawValue, serverWebhooks) {
    const rows = Array.isArray(rawValue) ? rawValue : [];
    const srv = Array.isArray(serverWebhooks) ? serverWebhooks : [];
    const out = [];
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const rowNum = i + 1;
      const rawUrl = String(row.url ?? "");
      if (hasLineOrNulControl(rawUrl)) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks.") };
      }
      const trimmedUrl = rawUrl.trim();
      if (containsRedacted(trimmedUrl)) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
      }
      if (!trimmedUrl || !isValidHttpUrl(trimmedUrl)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.webhookInvalidUrl"), { row: rowNum }, "Webhook " + rowNum + ": enter a valid http:// or https:// URL."),
        };
      }

      const canPreserve = canPreserveWebhookRedacted(row, rows, srv);
      let secretOut = "";
      if (row.secretMode === "keep" || (row.secretMode === "replace" && String(row.secret ?? "") === "")) {
        if (!row.origHasSecret || !canPreserve) {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(
              i18nKey("rt.err.webhookReenterCredentials"),
              { row: rowNum },
              "Webhook " + rowNum + ": URL changed or is duplicated; re-enter or clear saved credentials."
            ),
          };
        }
        secretOut = "[REDACTED]";
      } else if (row.secretMode === "clear") {
        secretOut = "";
      } else {
        const s = String(row.secret ?? "");
        if (hasLineOrNulControl(s)) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks.") };
        }
        if (containsRedacted(s)) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
        }
        secretOut = s;
      }

      const headersArr = Array.isArray(row.headers) ? row.headers : [];
      const headersOut = {};
      const seenHeaderNorm = new Set();
      for (let j = 0; j < headersArr.length; j++) {
        const hdr = headersArr[j] || {};
        const rawName = String(hdr.name ?? "");
        const trimmedName = rawName.trim();
        if (!trimmedName || hasLineOrNulControl(rawName) || rawName.includes(":")) {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(i18nKey("rt.err.webhookInvalidHeaderName"), { row: rowNum }, "Webhook " + rowNum + ": header name must be non-empty and must not contain ':' or control characters."),
          };
        }
        if (containsRedacted(trimmedName)) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
        }
        const normName = trimmedName.toLowerCase();
        if (seenHeaderNorm.has(normName)) {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(i18nKey("rt.err.webhookDuplicateHeader"), { row: rowNum }, "Webhook " + rowNum + ": duplicate header name (case-insensitive)."),
          };
        }
        seenHeaderNorm.add(normName);

        let valOut = "";
        if (hdr.valueMode === "keep" || (hdr.valueMode === "replace" && String(hdr.value ?? "") === "")) {
          if (!canPreserveHeaderRedacted(hdr, headersArr, row, rows, srv)) {
            return {
              ok: false,
              value: null,
              error: makeErrDesc(
                i18nKey("rt.err.webhookHeaderReenter"),
                { row: rowNum },
                "Webhook " + rowNum + ": re-enter or clear the redacted header value after renaming it or changing the URL."
              ),
            };
          }
          valOut = "[REDACTED]";
        } else if (hdr.valueMode === "clear") {
          valOut = "";
        } else {
          const v = String(hdr.value ?? "");
          if (hasLineOrNulControl(v)) {
            return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks.") };
          }
          if (containsRedacted(v)) {
            return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
          }
          valOut = v;
        }
        headersOut[trimmedName] = valOut;
      }

      const timeoutStr = String(row.timeout ?? "").trim();
      if (hasLineOrNulControl(String(row.timeout ?? ""))) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks.") };
      }
      const timeoutNs = parseGoDurationNs(timeoutStr);
      if (!timeoutStr || timeoutNs === null || timeoutNs <= 0) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.webhookInvalidTimeout"), { row: rowNum }, "Webhook " + rowNum + ": timeout must be a positive Go duration (e.g. 10s)."),
        };
      }

      const waitStr = String(row.retry_base_wait ?? "").trim();
      if (hasLineOrNulControl(String(row.retry_base_wait ?? ""))) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks.") };
      }
      const waitNs = parseGoDurationNs(waitStr);
      if (!waitStr || waitNs === null || waitNs <= 0) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.webhookInvalidRetryWait"), { row: rowNum }, "Webhook " + rowNum + ": retry base wait must be a positive Go duration (e.g. 500ms)."),
        };
      }

      const retriesStr = String(row.max_retries ?? "").trim();
      let hasMaxRetries = false;
      let retriesNum = 0;
      if (retriesStr !== "") {
        if (!/^\d+$/.test(retriesStr)) {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(i18nKey("rt.err.webhookInvalidRetries"), { row: rowNum }, "Webhook " + rowNum + ": max retries must be an integer between 0 and 100, or blank for default."),
          };
        }
        retriesNum = Number(retriesStr);
        if (!Number.isSafeInteger(retriesNum) || retriesNum < 0 || retriesNum > 100) {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(i18nKey("rt.err.webhookInvalidRetries"), { row: rowNum }, "Webhook " + rowNum + ": max retries must be an integer between 0 and 100, or blank for default."),
          };
        }
        hasMaxRetries = true;
      }

      const dto = {
        url: trimmedUrl,
        secret: secretOut,
        headers: headersOut,
        events: normalizeWebhookEvents(row.events),
        timeout: timeoutStr,
        retry_base_wait: waitStr,
      };
      if (hasMaxRetries) {
        dto.max_retries = retriesNum;
      }
      out.push(dto);
    }
    return { ok: true, value: out, error: null };
  }

  function normalizeWatchDirPathKey(raw) {
    const trimmed = String(raw || "").trim();
    const replaced = trimmed.replace(/\\/g, "/");
    const isUNC = replaced.startsWith("//");
    const isAbs = replaced.startsWith("/");
    const parts = replaced.split("/");
    const stack = [];
    for (const part of parts) {
      if (!part || part === ".") continue;
      if (part === "..") {
        if (stack.length > 0 && stack[stack.length - 1] !== "..") {
          stack.pop();
        } else if (!isAbs) {
          stack.push("..");
        }
      } else {
        stack.push(part);
      }
    }
    let cleaned;
    if (isUNC) {
      cleaned = "//" + stack.join("/");
    } else if (isAbs) {
      cleaned = "/" + stack.join("/");
    } else {
      cleaned = stack.length > 0 ? stack.join("/") : ".";
    }
    if (cleaned.length >= 2 && cleaned[1] === ":" && /^[A-Za-z]$/.test(cleaned[0])) {
      return cleaned[0].toLowerCase() + cleaned.slice(1);
    }
    return cleaned;
  }

  function isValidWatchDirId(id) {
    if (!id || id === "." || id === "..") return false;
    if (utf8ByteLength(id) > MAX_WATCH_DIR_ID_BYTES) return false;
    return WATCH_DIR_ID_RE.test(id);
  }

  function isValidWatchDirPattern(pat) {
    if (!pat || hasAnyControlChar(pat) || pat.trim() !== pat) return false;
    const len = utf8ByteLength(pat);
    if (len < 2 || len > MAX_WATCH_DIR_PATTERN_BYTES) return false;
    if (!pat.startsWith(".") || pat.startsWith("..") || pat.endsWith(".")) return false;
    if (/[/\\*?\s]/.test(pat)) return false;
    return true;
  }

  function isValidCategoryName(raw) {
    if (!raw || raw.trim() !== raw || hasAnyControlChar(raw)) return false;
    if (utf8ByteLength(raw) > MAX_CATEGORY_BYTES) return false;
    if (raw.includes("\\") || raw.startsWith("/") || raw.endsWith("/")) return false;
    for (const seg of raw.split("/")) {
      if (!seg || seg === "." || seg === "..") return false;
    }
    return true;
  }

  function isValidTagName(raw) {
    if (!raw || raw.trim() !== raw || hasAnyControlChar(raw)) return false;
    if (utf8ByteLength(raw) > MAX_TAG_BYTES) return false;
    if (raw.includes(",")) return false;
    return true;
  }

  function parseWatchDirStringTokens(raw) {
    if (Array.isArray(raw)) {
      return raw.map((v) => String(v === undefined || v === null ? "" : v));
    }
    const str = String(raw === undefined || raw === null ? "" : raw);
    if (str.trim() === "") return [];
    return str.split(",").map((part) => part.trim());
  }

  function toWatchDirDraft(raw) {
    if (!Array.isArray(raw)) return [];
    return raw.map((d) => ({
      id: d && d.id !== undefined && d.id !== null ? String(d.id) : "",
      path: d && d.path !== undefined && d.path !== null ? String(d.path) : "",
      enabled: !(d && d.enabled === false),
      recursive: Boolean(d && d.recursive),
      map_subdirs_to_category: Boolean(d && d.map_subdirs_to_category),
      auto_create_category: Boolean(d && d.auto_create_category),
      category: d && d.category !== undefined && d.category !== null ? String(d.category) : "",
      tags: Array.isArray(d && d.tags) ? d.tags.map((v) => String(v ?? "")).join(", ") : "",
      save_dir: d && d.save_dir !== undefined && d.save_dir !== null ? String(d.save_dir) : "",
      paused: Boolean(d && d.paused),
      on_success: d && d.on_success ? String(d.on_success) : "rename",
      on_error: d && d.on_error ? String(d.on_error) : "rename",
      patterns:
        Array.isArray(d && d.patterns) && d.patterns.length > 0
          ? d.patterns.map((v) => String(v ?? "")).join(", ")
          : DEFAULT_WATCH_DIR_PATTERNS.join(", "),
    }));
  }

  function canonicalizeWatchDir(row) {
    const rawTags = parseWatchDirStringTokens(row && row.tags);
    const dedupTags = [];
    for (const tag of rawTags) {
      if (!dedupTags.includes(tag)) dedupTags.push(tag);
    }
    const rawPats = parseWatchDirStringTokens(row && row.patterns);
    const dedupPats = [];
    if (rawPats.length === 0) {
      dedupPats.push(...DEFAULT_WATCH_DIR_PATTERNS);
    } else {
      for (const pat of rawPats) {
        const norm = pat.toLowerCase();
        if (!dedupPats.includes(norm)) dedupPats.push(norm);
      }
    }
    return {
      id: String((row && row.id) ?? "").trim(),
      path: String((row && row.path) ?? "").trim(),
      enabled: !(row && row.enabled === false),
      recursive: Boolean(row && row.recursive),
      map_subdirs_to_category: Boolean(row && row.map_subdirs_to_category),
      auto_create_category: Boolean(row && row.auto_create_category),
      category: String((row && row.category) ?? ""),
      tags: dedupTags,
      save_dir: String((row && row.save_dir) ?? "").trim(),
      paused: Boolean(row && row.paused),
      on_success: String((row && row.on_success) || "rename").trim().toLowerCase(),
      on_error: String((row && row.on_error) || "rename").trim().toLowerCase(),
      patterns: dedupPats,
    };
  }

  function validateWatchDirs(rawValue) {
    const rows = Array.isArray(rawValue) ? rawValue : [];
    if (rows.length > MAX_WATCH_DIRS) {
      return {
        ok: false,
        value: null,
        error: makeErrDesc(
          i18nKey("rt.err.watchDirTooMany"),
          { max: MAX_WATCH_DIRS },
          "At most " + MAX_WATCH_DIRS + " watch directories are allowed."
        ),
      };
    }
    const seenIds = new Set();
    const seenPaths = new Set();
    const out = [];
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const rowNum = i + 1;
      const rawId = String(row.id ?? "");
      if (hasAnyControlChar(rawId)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidId"), { row: rowNum }, "Watch Directory " + rowNum + ": ID must be non-empty and contain only letters, digits, '.', '_', or '-'."),
        };
      }
      const id = rawId.trim();
      if (!isValidWatchDirId(id)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidId"), { row: rowNum }, "Watch Directory " + rowNum + ": ID must be non-empty and contain only letters, digits, '.', '_', or '-'."),
        };
      }
      if (seenIds.has(id)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirDuplicateId"), { row: rowNum }, "Watch Directory " + rowNum + ": duplicate ID."),
        };
      }
      seenIds.add(id);

      const rawPath = String(row.path ?? "");
      const pathTrimmed = rawPath.trim();
      if (hasAnyControlChar(rawPath) || !pathTrimmed) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirEmptyPath"), { row: rowNum }, "Watch Directory " + rowNum + ": directory path must be non-empty without control characters."),
        };
      }
      const pathKey = normalizeWatchDirPathKey(pathTrimmed);
      if (seenPaths.has(pathKey)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirDuplicatePath"), { row: rowNum }, "Watch Directory " + rowNum + ": duplicate directory path."),
        };
      }
      seenPaths.add(pathKey);

      const rawSaveDir = String(row.save_dir ?? "");
      const saveDir = rawSaveDir.trim();
      if (rawSaveDir !== "" && (hasAnyControlChar(rawSaveDir) || saveDir === "")) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidSaveDir"), { row: rowNum }, "Watch Directory " + rowNum + ": save directory must not be whitespace-only or contain control characters."),
        };
      }

      const rawCategory = String(row.category ?? "");
      if (rawCategory !== "" && !isValidCategoryName(rawCategory)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidCategory"), { row: rowNum }, "Watch Directory " + rowNum + ": invalid category name."),
        };
      }

      const rawTags = parseWatchDirStringTokens(row.tags);
      const tags = [];
      for (const tag of rawTags) {
        if (!isValidTagName(tag)) {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(i18nKey("rt.err.watchDirInvalidTag"), { row: rowNum }, "Watch Directory " + rowNum + ": invalid tag name (must be non-empty, <= 64 bytes, no commas or control characters)."),
          };
        }
        if (!tags.includes(tag)) tags.push(tag);
      }
      if (tags.length > MAX_TAGS_PER_TASK) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirTooManyTags"), { row: rowNum, max: MAX_TAGS_PER_TASK }, "Watch Directory " + rowNum + ": at most " + MAX_TAGS_PER_TASK + " tags are allowed."),
        };
      }

      const rawOnSuccess = String(row.on_success ?? "");
      if (hasAnyControlChar(rawOnSuccess)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidOnSuccess"), { row: rowNum }, "Watch Directory " + rowNum + ": on_success must be rename, move, delete, or keep."),
        };
      }
      const onSuccess = rawOnSuccess === "" ? "rename" : rawOnSuccess.trim().toLowerCase();
      if (!WATCH_ON_SUCCESS_OPTIONS.includes(onSuccess)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidOnSuccess"), { row: rowNum }, "Watch Directory " + rowNum + ": on_success must be rename, move, delete, or keep."),
        };
      }

      const rawOnError = String(row.on_error ?? "");
      if (hasAnyControlChar(rawOnError)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidOnError"), { row: rowNum }, "Watch Directory " + rowNum + ": on_error must be rename, move, or keep."),
        };
      }
      const onError = rawOnError === "" ? "rename" : rawOnError.trim().toLowerCase();
      if (!WATCH_ON_ERROR_OPTIONS.includes(onError)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirInvalidOnError"), { row: rowNum }, "Watch Directory " + rowNum + ": on_error must be rename, move, or keep."),
        };
      }

      const rawPatternsInput = parseWatchDirStringTokens(row.patterns);
      const patterns = [];
      if (rawPatternsInput.length === 0) {
        patterns.push(...DEFAULT_WATCH_DIR_PATTERNS);
      } else {
        for (const p of rawPatternsInput) {
          const norm = p.toLowerCase();
          if (!isValidWatchDirPattern(norm)) {
            return {
              ok: false,
              value: null,
              error: makeErrDesc(i18nKey("rt.err.watchDirInvalidPattern"), { row: rowNum }, "Watch Directory " + rowNum + ": each pattern must be a valid file extension starting with '.' (e.g. .torrent)."),
            };
          }
          if (!patterns.includes(norm)) patterns.push(norm);
        }
      }
      if (patterns.length > MAX_WATCH_DIR_PATTERNS) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.watchDirTooManyPatterns"), { row: rowNum, max: MAX_WATCH_DIR_PATTERNS }, "Watch Directory " + rowNum + ": at most " + MAX_WATCH_DIR_PATTERNS + " patterns are allowed."),
        };
      }

      out.push({
        id,
        path: pathTrimmed,
        enabled: !(row.enabled === false),
        recursive: Boolean(row.recursive),
        map_subdirs_to_category: Boolean(row.map_subdirs_to_category),
        auto_create_category: Boolean(row.auto_create_category),
        category: rawCategory,
        tags,
        save_dir: saveDir,
        paused: Boolean(row.paused),
        on_success: onSuccess,
        on_error: onError,
        patterns,
      });
    }
    return { ok: true, value: out, error: null };
  }

  function parseByteSize(raw) {
    const schema = globalThis.kakeraOptionsSchema;
    if (schema && typeof schema.parseByteSize === "function") {
      return schema.parseByteSize(raw);
    }
    if (typeof raw === "number") {
      return Number.isSafeInteger(raw) && raw >= 0 ? raw : null;
    }
    if (typeof raw !== "string") return null;
    const trimmed = raw.trim();
    if (!trimmed) return null;
    const m = /^(\d+)([kKmMgG])?$/.exec(trimmed);
    if (!m) return null;
    const n = Number(m[1]);
    if (!Number.isSafeInteger(n)) return null;
    const suffix = (m[2] || "").toUpperCase();
    const mult = suffix === "K" ? KIB : suffix === "M" ? MIB : suffix === "G" ? GIB : 1;
    const bytes = n * mult;
    return Number.isSafeInteger(bytes) ? bytes : null;
  }

  function normalizeSnapshot(raw) {
    if (!raw || typeof raw !== "object" || !raw.config || typeof raw.config !== "object") {
      return null;
    }
    return {
      config: raw.config,
      sources: raw.sources && typeof raw.sources === "object" ? raw.sources : {},
      db_overrides: asStringArray(raw.db_overrides),
      runtime_overrides: asStringArray(raw.runtime_overrides),
      pending_fields: asStringArray(raw.pending_fields),
      bound_addr: typeof raw.bound_addr === "string" ? raw.bound_addr : "",
      config_file: typeof raw.config_file === "string" ? raw.config_file : "",
      has_rpc_secret: raw.has_rpc_secret === true,
      tier1_fields: asStringArray(raw.tier1_fields),
      read_only_fields: asStringArray(raw.read_only_fields),
      privileged_fields: asStringArray(raw.privileged_fields),
    };
  }

  function readConfigValue(config, dottedKey) {
    let node = config;
    for (const part of dottedKey.split(".")) {
      if (!node || typeof node !== "object" || !Object.prototype.hasOwnProperty.call(node, part)) {
        return undefined;
      }
      node = node[part];
    }
    return node;
  }

  function makeErrDesc(key, params, fallback) {
    return { key, params: params || null, fallback: fallback || "" };
  }

  function toDraftValue(field, serverVal) {
    if (!field) return serverVal === undefined || serverVal === null ? "" : String(serverVal);
    if (field.type === "bool") return serverVal === true;
    if (field.type === "int" || field.type === "float") {
      return serverVal === undefined || serverVal === null ? "" : String(serverVal);
    }
    if (field.type === "string_list") {
      return parseStringList(serverVal, Boolean(field.preserveItemWhitespace)).join("\n");
    }
    if (field.type === "windows_list") {
      return toWindowDraft(serverVal);
    }
    if (field.type === "webhooks_list") {
      return toWebhookDraft(serverVal);
    }
    if (field.type === "watch_dirs_list") {
      return toWatchDirDraft(serverVal);
    }
    if (
      field.type === "bytesize" ||
      field.type === "duration" ||
      field.type === "path" ||
      field.type === "enum" ||
      field.type === "string" ||
      field.type === "http_url" ||
      field.type === "secret" ||
      field.type === "proxy_url"
    ) {
      return serverVal === undefined || serverVal === null ? "" : String(serverVal);
    }
    return cloneValue(serverVal);
  }

  function valuesEqual(field, a, b) {
    if (!field) return JSON.stringify(a) === JSON.stringify(b);
    if (field.type === "bool") {
      return Boolean(a) === Boolean(b);
    }
    if (field.type === "bytesize") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      const pa = parseByteSize(sa);
      const pb = parseByteSize(sb);
      return pa !== null && pb !== null && pa === pb;
    }
    if (field.type === "int") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      if (/^-?\d+$/.test(sa) && /^-?\d+$/.test(sb)) {
        return Number(sa) === Number(sb);
      }
      return false;
    }
    if (field.type === "float") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      const na = parseStrictFloat(sa);
      const nb = parseStrictFloat(sb);
      return na !== null && nb !== null && na === nb;
    }
    if (field.type === "string_list") {
      const preserve = Boolean(field.preserveItemWhitespace);
      const la = parseStringList(a, preserve);
      const lb = parseStringList(b, preserve);
      if (la.length !== lb.length) return false;
      for (let i = 0; i < la.length; i++) {
        if (la[i] !== lb[i]) return false;
      }
      return true;
    }
    if (field.type === "duration") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      const pa = parseGoDurationNs(sa);
      const pb = parseGoDurationNs(sb);
      return pa !== null && pb !== null && pa === pb;
    }
    if (field.type === "windows_list") {
      const la = Array.isArray(a) ? a.map(canonicalizeWindow) : [];
      const lb = Array.isArray(b) ? b.map(canonicalizeWindow) : [];
      return JSON.stringify(la) === JSON.stringify(lb);
    }
    if (field.type === "webhooks_list") {
      const la = Array.isArray(a) ? a.map(canonicalizeWebhook) : [];
      const lb = Array.isArray(b) ? b.map(canonicalizeWebhook) : [];
      return JSON.stringify(la) === JSON.stringify(lb);
    }
    if (field.type === "watch_dirs_list") {
      const la = Array.isArray(a) ? a.map(canonicalizeWatchDir) : [];
      const lb = Array.isArray(b) ? b.map(canonicalizeWatchDir) : [];
      return JSON.stringify(la) === JSON.stringify(lb);
    }
    if (
      field.type === "path" ||
      field.type === "enum" ||
      field.type === "string" ||
      field.type === "http_url" ||
      field.type === "secret" ||
      field.type === "proxy_url"
    ) {
      const sa = a === undefined || a === null ? "" : String(a);
      const sb = b === undefined || b === null ? "" : String(b);
      return sa === sb;
    }
    return JSON.stringify(a) === JSON.stringify(b);
  }

  function validateFieldValue(field, rawValue, serverConfig) {
    if (!field) return { ok: true, value: rawValue, error: null };
    if (field.type === "bool") {
      if (rawValue === true || rawValue === "true") return { ok: true, value: true, error: null };
      if (rawValue === false || rawValue === "false") return { ok: true, value: false, error: null };
      return {
        ok: false,
        value: null,
        error: makeErrDesc(i18nKey("rt.err.invalidBool"), null, "Select enabled or disabled."),
      };
    }
    if (field.type === "path" || field.type === "string" || field.type === "secret") {
      const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      if (field.format === "compat_path_prefix") {
        return validateCompatPathPrefix(str);
      }
      if (field.format === "compat_username") {
        return validateCompatUsername(str);
      }
      if (containsRedacted(str)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field."),
        };
      }
      const maxLen = typeof field.maxLength === "number" ? field.maxLength : MAX_STRING_BYTES;
      if (utf8ByteLength(str) > maxLen) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.tooLong"), { max: maxLen }, "Exceeds maximum length of " + maxLen + " bytes."),
        };
      }
      if (field.noAnyControlChars ? hasAnyControlChar(str) : hasLineOrNulControl(str)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks."),
        };
      }
      if (field.required && str.trim() === "") {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.required"), null, "This field is required."),
        };
      }
      if (field.noWhitespaceOnly && str !== "" && str.trim() === "") {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.whitespaceOnly"), null, "Value must not be whitespace-only."),
        };
      }
      return { ok: true, value: str, error: null };
    }
    if (field.type === "http_url") {
      const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      if (containsRedacted(str)) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
      }
      const trimmed = str.trim();
      if (!trimmed) {
        return { ok: true, value: "", error: null };
      }
      if (!isValidHttpUrl(trimmed)) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidHttpUrl"), null, "Enter a valid http:// or https:// URL.") };
      }
      return { ok: true, value: trimmed, error: null };
    }
    if (field.type === "proxy_url") {
      return validateProxyUrl(rawValue);
    }
    if (field.type === "duration") {
      const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      if (containsRedacted(str)) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
      }
      if (field.noAnyControlChars ? hasAnyControlChar(str) : hasLineOrNulControl(str)) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks.") };
      }
      const trimmed = str.trim();
      const ns = parseGoDurationNs(trimmed);
      if (field.allowZero) {
        if (!trimmed || ns === null || ns < 0) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidNonNegDuration"), null, "Enter 0s or a positive Go duration (e.g. 0s, 2s, 10s).") };
        }
      } else if (!trimmed || ns === null || ns <= 0) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidDuration"), null, "Enter a positive Go duration (e.g. 500ms, 30s, 6h, 24h).") };
      }
      if (
        (typeof field.minNs === "number" && ns < field.minNs) ||
        (typeof field.maxNs === "number" && ns > field.maxNs)
      ) {
        const minLbl = field.minLabel || String(field.minNs ?? 0);
        if (typeof field.maxNs !== "number") {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(
              i18nKey("rt.err.durationBelowMin"),
              { min: minLbl },
              "Enter a Go duration of at least " + minLbl + "."
            ),
          };
        }
        const maxLbl = field.maxLabel || String(field.maxNs ?? "");
        return {
          ok: false,
          value: null,
          error: makeErrDesc(
            i18nKey("rt.err.durationOutOfRange"),
            { min: minLbl, max: maxLbl },
            "Enter a Go duration between " + minLbl + " and " + maxLbl + "."
          ),
        };
      }
      return { ok: true, value: trimmed, error: null };
    }
    if (field.type === "string_list") {
      const items = parseStringList(rawValue, Boolean(field.preserveItemWhitespace));
      if (typeof field.maxItems === "number" && items.length > field.maxItems) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(
            i18nKey("rt.err.tooManyItems"),
            { max: field.maxItems },
            "At most " + field.maxItems + " entries are allowed."
          ),
        };
      }
      for (const item of items) {
        if (containsRedacted(item)) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.") };
        }
        if (hasAnyControlChar(item)) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks.") };
        }
        if (typeof field.maxItemBytes === "number" && utf8ByteLength(item) > field.maxItemBytes) {
          return {
            ok: false,
            value: null,
            error: makeErrDesc(
              i18nKey("rt.err.itemTooLong"),
              { max: field.maxItemBytes },
              "Each entry must be at most " + field.maxItemBytes + " bytes."
            ),
          };
        }
        if (field.itemFormat === "http_url" && !isValidHttpUrl(item)) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidHttpUrl"), null, "Enter a valid http:// or https:// URL.") };
        }
        if (field.itemFormat === "ip_or_cidr" && !isValidIPOrCIDR(item)) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.invalidIpOrCidr"), null, "Enter a valid IPv4/IPv6 address or CIDR prefix without zone identifier.") };
        }
        if (field.itemFormat === "anti_leech_pattern" && item.startsWith("re:") && item.length === 3) {
          return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.emptyRegex"), null, "Regex pattern after 're:' must not be empty.") };
        }
      }
      if (typeof field.maxJoinedBytes === "number" && utf8ByteLength(items.join(",")) > field.maxJoinedBytes) {
        return { ok: false, value: null, error: makeErrDesc(i18nKey("rt.err.tooLong"), { max: field.maxJoinedBytes }, "Exceeds maximum length of " + field.maxJoinedBytes + " bytes.") };
      }
      return { ok: true, value: items, error: null };
    }
    if (field.type === "bytesize") {
      const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      if (field.noAnyControlChars ? hasAnyControlChar(str) : hasLineOrNulControl(str)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks."),
        };
      }
      const trimmed = str.trim();
      const parsed = parseByteSize(trimmed);
      const minBytes = typeof field.minBytes === "number" ? field.minBytes : 1;
      const hasMax = typeof field.maxBytes === "number";
      if (!trimmed || parsed === null || parsed < minBytes || (hasMax && parsed > field.maxBytes)) {
        if (hasMax) {
          const minLbl = field.minLabel || String(minBytes);
          const maxLbl = field.maxLabel || String(field.maxBytes);
          return {
            ok: false,
            value: null,
            error: makeErrDesc(
              i18nKey("rt.err.byteSizeOutOfRange"),
              { min: minLbl, max: maxLbl },
              "Enter a byte size between " + minLbl + " and " + maxLbl + " (digits with optional K, M, or G suffix)."
            ),
          };
        }
        return {
          ok: false,
          value: null,
          error: field.isRate
            ? makeErrDesc(
                i18nKey("rt.err.invalidByteRate"),
                null,
                "Enter 0 (unlimited) or a byte rate with optional K, M, or G suffix (e.g. 512K, 2M, 1G)."
              )
            : makeErrDesc(
                i18nKey("rt.err.invalidByteSize"),
                null,
                "Enter a positive byte size (digits with optional K, M, or G suffix, e.g. 512K, 64M)."
              ),
        };
      }
      return { ok: true, value: trimmed, error: null };
    }
    if (field.type === "float") {
      if (typeof rawValue === "string" && hasAnyControlChar(rawValue)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.controlChars"), null, "Must not contain control characters or line breaks."),
        };
      }
      const n = parseStrictFloat(rawValue);
      if (n === null) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.invalidFloat"), null, "Enter a finite decimal number."),
        };
      }
      const hasMin = typeof field.min === "number";
      const hasMax = typeof field.max === "number";
      const below = hasMin && (field.minExclusive ? n <= field.min : n < field.min);
      const above = hasMax && n > field.max;
      if (below || above) {
        const op = field.minExclusive ? "(" : "[";
        const minLbl = hasMin ? String(field.min) : "";
        const maxLbl = hasMax ? String(field.max) : "";
        return {
          ok: false,
          value: null,
          error: makeErrDesc(
            i18nKey("rt.err.invalidFloatRange"),
            { op, min: minLbl, max: maxLbl },
            "Enter a finite number in " + op + minLbl + ", " + maxLbl + "]."
          ),
        };
      }
      return { ok: true, value: n, error: null };
    }
    if (field.type === "windows_list") {
      return validateWindows(rawValue);
    }
    if (field.type === "webhooks_list") {
      const srvWebhooks = serverConfig ? readConfigValue(serverConfig, "hooks.webhooks") : [];
      return validateWebhooks(rawValue, srvWebhooks);
    }
    if (field.type === "watch_dirs_list") {
      return validateWatchDirs(rawValue);
    }
    if (field.type === "int") {
      const trimmed = String(rawValue === undefined || rawValue === null ? "" : rawValue).trim();
      const min = typeof field.min === "number" ? field.min : 0;
      const max = typeof field.max === "number" ? field.max : MAX_INT32;
      if (!trimmed || !/^\d+$/.test(trimmed)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.invalidInt"), { min, max }, "Enter an integer between " + min + " and " + max + "."),
        };
      }
      const n = Number(trimmed);
      if (!Number.isSafeInteger(n) || n < min || n > max) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.invalidInt"), { min, max }, "Enter an integer between " + min + " and " + max + "."),
        };
      }
      return { ok: true, value: n, error: null };
    }
    if (field.type === "enum") {
      const str = String(rawValue === undefined || rawValue === null ? "" : rawValue);
      if (!Array.isArray(field.options) || !field.options.includes(str)) {
        return {
          ok: false,
          value: null,
          error: makeErrDesc(i18nKey("rt.err.invalidEnum"), null, "Select a valid option."),
        };
      }
      return { ok: true, value: str, error: null };
    }
    return { ok: true, value: rawValue, error: null };
  }

  const RT_STATUS = Object.freeze({
    IDLE: "idle",
    LOADING: "loading",
    READY: "ready",
    DISABLED: "disabled",
    NOT_IMPLEMENTED: "not_implemented",
    ERROR: "error",
  });

  const SECRET_INTENT = Object.freeze({
    REPLACE: "replace",
    CLEAR: "clear",
  });

  const CAP_STATE = Object.freeze({
    OK: "ok",
    API_OFF: "apiOff",
    AUTH: "auth",
    ABSENT: "absent",
  });

  const WEBHOOK_UPDATE_MODE = Object.freeze({
    INPLACE: "inplace",
    RERENDER: "rerender",
    CHECK_PRESERVE: "check-preserve",
  });

  function makeKnownUrlBanner(url) {
    return { url };
  }

  function makeUnknownUrlBanner() {
    return { unknown: true };
  }

  function create(host) {
    const kakera = host && host.kakera ? host.kakera : globalThis.kakera || null;

    const rt = {
      status: RT_STATUS.IDLE,
      snapshot: null,
      draftByKey: new Map(),
      secretIntentByKey: new Map(),
      conflictKeys: new Set(),
      fieldErrorByKey: new Map(),
      bannerError: null,
      bannerNotice: null,
      urlBanner: null,
      pending409Patch: null,
      temporaryMode: false,
      forceReload: false,
      mutating: false,
      loadSeq: 0,
      capKey: "",
      hadRuntimeConfig: false,
    };

    const fieldHandles = new Map();
    const badInputKeys = new Set();
    let activeErrorBannerEl = null;
    let webhookUiState = null;

    function t(key, params, fallback) {
      if (kakera && typeof kakera.t === "function") {
        return kakera.t(key, params, fallback);
      }
      if (fallback === undefined) return key;
      if (!params) return String(fallback);
      return String(fallback).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (m, name) =>
        Object.prototype.hasOwnProperty.call(params, name) ? String(params[name]) : m
      );
    }

    function renderErrDesc(desc) {
      if (!desc) return "";
      return t(desc.key, desc.params, desc.fallback);
    }

    function showToast(key, params, kind, fallback) {
      if (kakera && typeof kakera.showToast === "function") {
        kakera.showToast(key, params, kind, fallback);
      }
    }

    function makeEl(tag, className, text) {
      const node = document.createElement(tag);
      if (className) node.className = className;
      if (text !== undefined && text !== null) node.textContent = String(text);
      return node;
    }

    function getCapabilities() {
      return (kakera && kakera.state && kakera.state.capabilities) || {};
    }

    function capabilityState() {
      const caps = getCapabilities();
      if (!caps.apiV2) return CAP_STATE.API_OFF;
      if (caps.hasRuntimeConfig) return CAP_STATE.OK;
      if (!Array.isArray(caps.v2Features) || caps.v2Features.length === 0) return CAP_STATE.AUTH;
      return CAP_STATE.ABSENT;
    }

    function computeCapKey() {
      const caps = getCapabilities();
      return [Boolean(caps.apiV2), Boolean(caps.hasRuntimeConfig), Boolean(caps.hasConfigReload), capabilityState()].join(":");
    }

    function requestRender() {
      if (host && typeof host.requestRender === "function") {
        host.requestRender();
      }
    }

    function requestChromeRender() {
      if (host && typeof host.requestChromeRender === "function") {
        host.requestChromeRender();
      } else {
        requestRender();
      }
    }

    function requestRenderPreservingFocus() {
      const active = document.activeElement;
      const activeId = active && active.id ? active.id : "";
      let selStart = null;
      let selEnd = null;
      if (activeId && typeof active.selectionStart === "number") {
        try {
          selStart = active.selectionStart;
          selEnd = active.selectionEnd;
        } catch (_) {
          // selectionStart throws InvalidStateError on non-text input types.
        }
      }
      requestRender();
      if (activeId) {
        const next = document.getElementById(activeId);
        if (next && typeof next.focus === "function") {
          next.focus();
          if (selStart !== null && typeof next.setSelectionRange === "function") {
            try {
              next.setSelectionRange(selStart, selEnd === null ? selStart : selEnd);
            } catch (_) {
            }
          }
        }
      }
    }

    function isActiveSection() {
      if (!host || typeof host.getActiveSection !== "function") return false;
      const active = typeof host.isActive === "function" ? host.isActive() : true;
      const sec = host.getActiveSection();
      return active && (isSectionId(sec) || sec === "startup" || sec === "readonly");
    }

    function describeError(err) {
      const status = err && typeof err.status === "number" ? err.status : 0;
      let titleKey = i18nKey("rt.err.network");
      let fallback = "Network error";
      if (status === 400) {
        titleKey = i18nKey("rt.err.badRequest");
        fallback = "The daemon rejected the request";
      } else if (status === 401) {
        titleKey = i18nKey("rt.err.unauthorized");
        fallback = "Authentication required";
      } else if (status === 403) {
        titleKey = i18nKey("rt.err.forbidden");
        fallback = "Protected field change rejected (no RPC secret configured)";
      } else if (status === 404) {
        titleKey = i18nKey("rt.err.apiDisabled");
        fallback = "Native API v2 is disabled";
      } else if (status === 409) {
        titleKey = i18nKey("rt.err.configLocked");
        fallback = "Field is locked by an environment variable or CLI flag";
      } else if (status === 501) {
        titleKey = i18nKey("rt.err.notConfigured");
        fallback = "Runtime configuration API is not available";
      } else if (status === 503) {
        titleKey = i18nKey("rt.err.unavailable");
        fallback = "Daemon is temporarily unavailable";
      } else if (status === 408 || status === 504) {
        titleKey = i18nKey("rt.err.timeout");
        fallback = "Request timed out";
      } else if (status >= 500) {
        titleKey = i18nKey("rt.err.internal");
        fallback = "Daemon internal error";
      } else if (err && err.rtRotationTimeout) {
        titleKey = i18nKey("rt.err.rotationTimeout");
        fallback = "Request timed out — the result is unknown. Refresh the page to confirm before retrying.";
      } else if (err && err.rtInvalidResponse) {
        titleKey = i18nKey("rt.err.invalidResponse");
        fallback = "Invalid response from daemon";
      }
      let detail = "";
      if (err && !err.rtInvalidResponse && !err.rtRotationTimeout) {
        detail = kakera && typeof kakera.formatErrorDetail === "function" ? kakera.formatErrorDetail(err) : String(err.message || "");
      }
      return { titleKey, fallback, detail, status };
    }

    function sourceOf(key) {
      const snap = rt.snapshot;
      const src = snap && snap.sources ? snap.sources[key] : "";
      return Object.prototype.hasOwnProperty.call(SOURCE_META, src) ? src : "default";
    }

    function isS1Locked(key) {
      const snap = rt.snapshot;
      return Boolean(snap && !snap.has_rpc_secret && snap.privileged_fields.includes(key));
    }

    function isEnvCliLocked(key) {
      const snap = rt.snapshot;
      if (!snap || rt.temporaryMode) return false;
      if (isS1Locked(key) || snap.tier1_fields.includes(key)) return false;
      const src = sourceOf(key);
      return src === "env" || src === "cli";
    }

    function isOverridden(key) {
      const snap = rt.snapshot;
      if (!snap) return false;
      return snap.db_overrides.includes(key) || snap.runtime_overrides.includes(key);
    }

    function getServerDraftValue(key) {
      if (!rt.snapshot) return undefined;
      const field = FIELD_BY_KEY.get(key);
      return toDraftValue(field, readConfigValue(rt.snapshot.config, key));
    }

    function getMergedValue(key) {
      if (rt.draftByKey.has(key)) {
        return rt.draftByKey.get(key).value;
      }
      return getServerDraftValue(key);
    }

    function validateStorageBufferVsBlockSize() {
      const budgetKey = "storage.disk_buffer_budget";
      const blockKey = "storage.disk_block_size";
      if (
        (!rt.draftByKey.has(budgetKey) && !rt.draftByKey.has(blockKey)) ||
        rt.fieldErrorByKey.has(budgetKey) ||
        rt.fieldErrorByKey.has(blockKey)
      ) {
        return;
      }
      const budgetBytes = parseByteSize(String(getMergedValue(budgetKey) ?? "").trim());
      const blockBytes = parseByteSize(String(getMergedValue(blockKey) ?? "").trim());
      if (budgetBytes !== null && blockBytes !== null && budgetBytes < blockBytes) {
        const err = makeErrDesc(
          i18nKey("rt.err.bufferBelowBlock"),
          null,
          "Disk buffer budget must be greater than or equal to disk block size."
        );
        if (rt.draftByKey.has(budgetKey)) rt.fieldErrorByKey.set(budgetKey, err);
        if (rt.draftByKey.has(blockKey)) rt.fieldErrorByKey.set(blockKey, err);
      }
    }

    function validateCoupledCorsDraft() {
      const originKey = "server.cors_allow_origin";
      const allowAllKey = "server.allow_origin_all";
      if (
        !rt.draftByKey.has(originKey) ||
        !rt.draftByKey.has(allowAllKey) ||
        rt.fieldErrorByKey.has(originKey) ||
        rt.fieldErrorByKey.has(allowAllKey)
      ) {
        return;
      }
      const origin = String(rt.draftByKey.get(originKey).value ?? "").trim();
      const allowAll = Boolean(rt.draftByKey.get(allowAllKey).value);
      if ((allowAll && origin !== "*") || (!allowAll && origin === "*")) {
        const err = makeErrDesc(
          i18nKey("rt.err.corsConflict"),
          null,
          "CORS origin and Allow All Origins conflict (use '*' with Allow All enabled, or edit only one field)."
        );
        rt.fieldErrorByKey.set(originKey, err);
        rt.fieldErrorByKey.set(allowAllKey, err);
      }
    }

    function validateTlsCertKeyPair() {
      const certKey = "server.tls_cert";
      const keyKey = "server.tls_key";
      if (
        (!rt.draftByKey.has(certKey) && !rt.draftByKey.has(keyKey)) ||
        rt.fieldErrorByKey.has(certKey) ||
        rt.fieldErrorByKey.has(keyKey)
      ) {
        return;
      }
      const hasCert = String(getMergedValue(certKey) ?? "").trim() !== "";
      const hasKey = String(getMergedValue(keyKey) ?? "").trim() !== "";
      if (hasCert !== hasKey) {
        const err = makeErrDesc(
          i18nKey("rt.err.tlsPairRequired"),
          null,
          "TLS certificate and TLS private key must both be set or both be empty."
        );
        if (rt.draftByKey.has(certKey)) rt.fieldErrorByKey.set(certKey, err);
        if (rt.draftByKey.has(keyKey)) rt.fieldErrorByKey.set(keyKey, err);
      }
    }

    function revalidateAllDrafts() {
      rt.fieldErrorByKey.clear();
      if (!rt.snapshot) return;
      for (const [key, entry] of rt.draftByKey.entries()) {
        if (badInputKeys.has(key)) {
          rt.fieldErrorByKey.set(key, makeErrDesc(i18nKey("rt.err.invalidFloat"), null, "Enter a finite decimal number."));
          continue;
        }
        const field = FIELD_BY_KEY.get(key);
        const res = validateFieldValue(field, entry.value, rt.snapshot.config);
        if (!res.ok) {
          rt.fieldErrorByKey.set(key, res.error);
        }
      }
      validateStorageBufferVsBlockSize();
      validateCoupledCorsDraft();
      validateTlsCertKeyPair();
      validateCompatDrafts();
      validateAutomationDrafts();
    }

    function validateAutomationDrafts() {
      const defKey = "automation.rss.default_interval";
      const minKey = "automation.rss.min_interval";
      if (
        (!rt.draftByKey.has(defKey) && !rt.draftByKey.has(minKey)) ||
        rt.fieldErrorByKey.has(defKey) ||
        rt.fieldErrorByKey.has(minKey)
      ) {
        return;
      }
      const defNs = parseGoDurationNs(String(getMergedValue(defKey) ?? "").trim());
      const minNs = parseGoDurationNs(String(getMergedValue(minKey) ?? "").trim());
      if (defNs !== null && minNs !== null && defNs < minNs) {
        const err = makeErrDesc(
          i18nKey("rt.err.rssIntervalOrder"),
          null,
          "Default RSS poll interval must be greater than or equal to minimum RSS poll interval."
        );
        if (rt.draftByKey.has(defKey)) rt.fieldErrorByKey.set(defKey, err);
        if (rt.draftByKey.has(minKey)) rt.fieldErrorByKey.set(minKey, err);
      }
    }

    function validateCompatDrafts() {
      const pairs = [
        ["compat.qbittorrent.enabled", "compat.qbittorrent.username"],
        ["compat.transmission.enabled", "compat.transmission.username"],
      ];
      for (const [enKey, userKey] of pairs) {
        if (
          (!rt.draftByKey.has(enKey) && !rt.draftByKey.has(userKey)) ||
          rt.fieldErrorByKey.has(enKey) ||
          rt.fieldErrorByKey.has(userKey)
        ) {
          continue;
        }
        const enabled = Boolean(getMergedValue(enKey));
        const user = String(getMergedValue(userKey) ?? "").trim();
        if (enabled && user === "") {
          const err = makeErrDesc(
            i18nKey("rt.err.compatUsernameRequired"),
            null,
            "Username must not be empty when this compatibility layer is enabled."
          );
          if (rt.draftByKey.has(userKey)) rt.fieldErrorByKey.set(userKey, err);
          if (rt.draftByKey.has(enKey)) rt.fieldErrorByKey.set(enKey, err);
        }
      }

      const qbEnKey = "compat.qbittorrent.enabled";
      const trEnKey = "compat.transmission.enabled";
      const qbPreKey = "compat.qbittorrent.path_prefix";
      const trPreKey = "compat.transmission.path_prefix";
      if (
        (!rt.draftByKey.has(qbEnKey) && !rt.draftByKey.has(trEnKey) && !rt.draftByKey.has(qbPreKey) && !rt.draftByKey.has(trPreKey)) ||
        rt.fieldErrorByKey.has(qbPreKey) ||
        rt.fieldErrorByKey.has(trPreKey)
      ) {
        return;
      }
      if (Boolean(getMergedValue(qbEnKey)) && Boolean(getMergedValue(trEnKey))) {
        const qbPrefix = String(getMergedValue(qbPreKey) ?? "");
        const trPrefix = String(getMergedValue(trPreKey) ?? "");
        if (compatMountPathsOverlap(qbPrefix, trPrefix)) {
          const err = makeErrDesc(
            i18nKey("rt.err.compatPrefixCollision"),
            null,
            "qBittorrent and Transmission mount paths collide when both are enabled."
          );
          if (rt.draftByKey.has(qbPreKey)) rt.fieldErrorByKey.set(qbPreKey, err);
          if (rt.draftByKey.has(trPreKey)) rt.fieldErrorByKey.set(trPreKey, err);
          if (!rt.draftByKey.has(qbPreKey) && !rt.draftByKey.has(trPreKey)) {
            if (rt.draftByKey.has(qbEnKey)) rt.fieldErrorByKey.set(qbEnKey, err);
            if (rt.draftByKey.has(trEnKey)) rt.fieldErrorByKey.set(trEnKey, err);
          }
        }
      }
    }

    function applySnapshot(nextSnap, opts) {
      const savedKeys = opts && opts.savedKeys instanceof Set ? opts.savedKeys : null;
      if (savedKeys) {
        for (const key of savedKeys) {
          rt.draftByKey.delete(key);
          rt.secretIntentByKey.delete(key);
          rt.conflictKeys.delete(key);
          rt.fieldErrorByKey.delete(key);
          badInputKeys.delete(key);
        }
      }
      for (const [key, entry] of Array.from(rt.draftByKey.entries())) {
        const field = FIELD_BY_KEY.get(key);
        const nextServerVal = toDraftValue(field, readConfigValue(nextSnap.config, key));
        if (!badInputKeys.has(key) && valuesEqual(field, entry.value, nextServerVal)) {
          rt.draftByKey.delete(key);
          rt.secretIntentByKey.delete(key);
          rt.conflictKeys.delete(key);
          rt.fieldErrorByKey.delete(key);
        } else if (!valuesEqual(field, entry.base, nextServerVal)) {
          rt.conflictKeys.add(key);
        } else {
          rt.conflictKeys.delete(key);
        }
      }
      for (const key of Array.from(rt.secretIntentByKey.keys())) {
        if (rt.draftByKey.has(key)) continue;
        const field = FIELD_BY_KEY.get(key);
        const nextServerVal = toDraftValue(field, readConfigValue(nextSnap.config, key));
        if (!isRedactedForField(field, nextServerVal)) {
          rt.secretIntentByKey.delete(key);
        }
      }
      if (webhookUiState && webhookUiState.snapRef !== nextSnap) {
        webhookUiState = null;
      }
      rt.snapshot = nextSnap;
      rt.status = RT_STATUS.READY;
      revalidateAllDrafts();
    }

    function resetState() {
      rt.loadSeq++;
      rt.status = RT_STATUS.IDLE;
      rt.snapshot = null;
      rt.draftByKey.clear();
      rt.secretIntentByKey.clear();
      rt.conflictKeys.clear();
      rt.fieldErrorByKey.clear();
      badInputKeys.clear();
      rt.bannerError = null;
      rt.bannerNotice = null;
      rt.urlBanner = null;
      rt.pending409Patch = null;
      rt.temporaryMode = false;
      rt.forceReload = false;
      rt.mutating = false;
      fieldHandles.clear();
      webhookUiState = null;
    }

    function isAvailable() {
      return capabilityState() === CAP_STATE.OK && rt.status !== RT_STATUS.DISABLED && rt.status !== RT_STATUS.NOT_IMPLEMENTED;
    }

    function suppressRemote(ms) {
      if (host && typeof host.suppressRemoteChange === "function") {
        host.suppressRemoteChange(ms);
      }
    }

    function applyUnavailableStatus(err) {
      if (err && err.status === 404) {
        rt.status = RT_STATUS.DISABLED;
        return true;
      }
      if (err && err.status === 501) {
        rt.status = RT_STATUS.NOT_IMPLEMENTED;
        return true;
      }
      return false;
    }

    async function load(opts) {
      if (!kakera || typeof kakera.apiFetch !== "function" || rt.mutating) return false;
      const preserveBanner = Boolean(opts && opts.preserveBanner);
      const seq = ++rt.loadSeq;
      if (!rt.snapshot) {
        rt.status = RT_STATUS.LOADING;
      }
      if (!preserveBanner) {
        rt.bannerError = null;
        rt.pending409Patch = null;
      }
      requestRender();
      try {
        const raw = await kakera.apiFetch(CONFIG_PATH, { method: "GET", cache: "no-cache" });
        if (seq !== rt.loadSeq) return false;
        const snap = normalizeSnapshot(raw);
        if (!snap) {
          const invalid = new Error("invalid snapshot");
          invalid.rtInvalidResponse = true;
          throw invalid;
        }
        applySnapshot(snap);
        if (!preserveBanner) {
          rt.urlBanner = null;
        }
        requestRender();
        return true;
      } catch (err) {
        if (seq !== rt.loadSeq) return false;
        if (err && err.status === 404) {
          rt.status = RT_STATUS.DISABLED;
        } else if (err && err.status === 501) {
          rt.status = RT_STATUS.NOT_IMPLEMENTED;
        } else {
          if (!rt.snapshot) {
            rt.status = RT_STATUS.ERROR;
          }
          if (!preserveBanner) {
            rt.bannerError = describeError(err);
          }
        }
        requestRender();
        return false;
      }
    }

    function ensureLoaded(force) {
      if (capabilityState() !== CAP_STATE.OK || rt.mutating) return;
      if (!force && (rt.status === RT_STATUS.LOADING || rt.status === RT_STATUS.READY || rt.status === RT_STATUS.DISABLED || rt.status === RT_STATUS.NOT_IMPLEMENTED)) {
        return;
      }
      load();
    }

    function onStateChange() {
      const caps = getCapabilities();
      const key = computeCapKey();
      if (key === rt.capKey) return;
      const prevHasRt = rt.hadRuntimeConfig;
      const nextHasRt = Boolean(caps.apiV2 && caps.hasRuntimeConfig);
      rt.capKey = key;
      rt.hadRuntimeConfig = nextHasRt;

      if (!nextHasRt) {
        const savedUrl = rt.urlBanner;
        const savedNotice = rt.bannerNotice;
        resetState();
        rt.urlBanner = savedUrl;
        rt.bannerNotice = savedNotice;
        requestRender();
        return;
      }
      if (!prevHasRt) {
        resetState();
        if (isActiveSection()) {
          ensureLoaded(true);
          return;
        }
      }
      requestRender();
    }

    function onSessionReset() {
      rt.hadRuntimeConfig = false;
      resetState();
    }

    function onAuthChanged() {
      resetState();
      const caps = getCapabilities();
      rt.capKey = computeCapKey();
      rt.hadRuntimeConfig = Boolean(caps.apiV2 && caps.hasRuntimeConfig);
      if (isActiveSection()) {
        ensureLoaded(true);
      }
    }

    function getDirtyCount(sectionId) {
      if (!sectionId) return rt.draftByKey.size;
      const sec = SECTION_BY_ID.get(sectionId);
      if (!sec) return 0;
      let count = 0;
      for (const field of sec.fields) {
        if (rt.draftByKey.has(field.key)) count++;
      }
      return count;
    }

    function formatBytesHint(field, rawValue) {
      if (!field || field.type !== "bytesize") return "";
      const parsed = parseByteSize(String(rawValue === undefined || rawValue === null ? "" : rawValue).trim());
      if (parsed === null || parsed <= 0 || !kakera || typeof kakera.formatBytes !== "function") return "";
      return kakera.formatBytes(parsed) + (field.isRate ? "/s" : "");
    }

    function syncAllFieldHandles() {
      for (const [key, handle] of fieldHandles.entries()) {
        const isDirty = rt.draftByKey.has(key);
        const hasConflict = rt.conflictKeys.has(key);
        const errText = renderErrDesc(rt.fieldErrorByKey.get(key));
        handle.card.classList.toggle("is-dirty", isDirty);
        handle.card.classList.toggle("is-invalid", Boolean(errText));
        handle.card.classList.toggle("is-conflict", hasConflict);
        if (handle.dirtyBadge) {
          handle.dirtyBadge.classList.toggle("hidden", !isDirty);
        }
        if (handle.undoBtn) {
          handle.undoBtn.classList.toggle("hidden", !isDirty);
        }
        if (handle.errorEl) {
          handle.errorEl.textContent = errText;
          handle.errorEl.classList.toggle("hidden", !errText);
        }
        if (handle.conflictEl && !hasConflict && handle.conflictEl.parentNode) {
          handle.conflictEl.parentNode.removeChild(handle.conflictEl);
          handle.conflictEl = null;
        }
        if (handle.input) {
          handle.input.classList.toggle("field-invalid", Boolean(errText));
        }
        if (handle.bytesHint) {
          const field = FIELD_BY_KEY.get(key);
          const hint = formatBytesHint(field, getMergedValue(key));
          handle.bytesHint.textContent = hint;
          handle.bytesHint.classList.toggle("hidden", !hint);
        }
        if (handle.implicitHint) {
          handle.implicitHint.classList.toggle("hidden", !shouldShowWebUIImplicitHint());
        }
      }
    }

    function shouldShowWebUIImplicitHint() {
      if (!rt.snapshot) return false;
      const dir = String(getMergedValue("webui.dir") ?? "").trim();
      if (!dir) return false;
      return !Boolean(getMergedValue("webui.enabled")) && !rt.draftByKey.has("webui.enabled");
    }

    function handleSecretInput(field, rawValue) {
      if (!rt.snapshot || rt.mutating) return;
      const serverVal = getServerDraftValue(field.key);
      const isEmptyInput = field.type === "proxy_url" ? String(rawValue).trim() === "" : rawValue === "";
      if (isEmptyInput && rt.secretIntentByKey.get(field.key) === SECRET_INTENT.REPLACE && isRedactedForField(field, serverVal)) {
        rt.draftByKey.delete(field.key);
        rt.conflictKeys.delete(field.key);
        if (rt.pending409Patch) clearPending409(true);
        revalidateAllDrafts();
        syncAllFieldHandles();
        requestChromeRender();
        return;
      }
      handleFieldEdit(field, rawValue);
    }

    function handleFieldEdit(field, nextRawValue) {
      if (!rt.snapshot || rt.mutating) return;
      const serverVal = getServerDraftValue(field.key);
      if (!badInputKeys.has(field.key) && valuesEqual(field, nextRawValue, serverVal)) {
        rt.draftByKey.delete(field.key);
        rt.conflictKeys.delete(field.key);
      } else {
        const existing = rt.draftByKey.get(field.key);
        const base = existing ? existing.base : cloneValue(serverVal);
        rt.draftByKey.set(field.key, { value: cloneValue(nextRawValue), base });
      }
      if (rt.pending409Patch) {
        clearPending409(true);
      }
      revalidateAllDrafts();
      syncAllFieldHandles();
      requestChromeRender();
    }

    function clearPending409(removeBannerEl) {
      rt.pending409Patch = null;
      if (rt.bannerError && rt.bannerError.retry409) {
        rt.bannerError = null;
        if (removeBannerEl && activeErrorBannerEl && activeErrorBannerEl.parentNode) {
          activeErrorBannerEl.parentNode.removeChild(activeErrorBannerEl);
          activeErrorBannerEl = null;
        }
      }
    }

    function undoFieldDraft(key) {
      if (!rt.snapshot || rt.mutating) return;
      rt.draftByKey.delete(key);
      rt.secretIntentByKey.delete(key);
      if (key === "hooks.webhooks") webhookUiState = null;
      rt.conflictKeys.delete(key);
      rt.fieldErrorByKey.delete(key);
      badInputKeys.delete(key);
      clearPending409(false);
      revalidateAllDrafts();
      requestRender();
    }

    function resolveConflictKeepMine(key) {
      const entry = rt.draftByKey.get(key);
      if (!entry || !rt.snapshot) return;
      entry.base = cloneValue(getServerDraftValue(key));
      rt.conflictKeys.delete(key);
      revalidateAllDrafts();
      requestRender();
    }

    function resolveConflictUseServer(key) {
      undoFieldDraft(key);
    }

    function discardAllDrafts() {
      if (rt.mutating) return;
      rt.draftByKey.clear();
      rt.secretIntentByKey.clear();
      webhookUiState = null;
      rt.conflictKeys.clear();
      rt.fieldErrorByKey.clear();
      badInputKeys.clear();
      clearPending409(false);
      requestRender();
    }

    function formatResultSummary(result) {
      const applied = asStringArray(result && result.applied);
      const deferred = asStringArray(result && result.deferred_until_idle);
      const restart = asStringArray(result && result.requires_restart);
      const parts = [];
      if (applied.length > 0) {
        parts.push(t("rt.ui.summaryApplied", { count: applied.length, keys: applied.join(", ") }, applied.length + " applied (" + applied.join(", ") + ")"));
      }
      if (deferred.length > 0) {
        parts.push(t("rt.ui.summaryDeferred", { count: deferred.length, keys: deferred.join(", ") }, deferred.length + " pending idle (" + deferred.join(", ") + ")"));
      }
      if (restart.length > 0) {
        parts.push(t("rt.ui.summaryRestart", { count: restart.length, keys: restart.join(", ") }, restart.length + " require restart (" + restart.join(", ") + ")"));
      }
      return parts.join("; ");
    }

    function postMutationFollowUp(includeProxyRules, includeBTBans) {
      suppressRemote(4000);
      if (kakera && typeof kakera.refreshCapabilities === "function") {
        kakera.refreshCapabilities();
      }
      if (host && typeof host.refreshGlobalOptions === "function") {
        host.refreshGlobalOptions();
      }
      if (includeProxyRules && host && typeof host.refreshProxyRules === "function") {
        host.refreshProxyRules();
      }
      if (includeBTBans && host && typeof host.refreshBTBans === "function") {
        host.refreshBTBans();
      }
    }

    function buildPatchFromDrafts() {
      revalidateAllDrafts();
      if (rt.fieldErrorByKey.size > 0) {
        let firstSection = null;
        for (const key of rt.fieldErrorByKey.keys()) {
          const secId = SECTION_FOR_KEY.get(key);
          if (secId) {
            firstSection = secId;
            break;
          }
        }
        return { ok: false, patch: null, firstSection };
      }
      const patch = {};
      for (const [key, entry] of rt.draftByKey.entries()) {
        const field = FIELD_BY_KEY.get(key);
        const check = validateFieldValue(field, entry.value, rt.snapshot.config);
        if (!check.ok) {
          rt.fieldErrorByKey.set(key, check.error);
          return { ok: false, patch: null, firstSection: SECTION_FOR_KEY.get(key) || null };
        }
        patch[key] = check.value;
      }
      return { ok: true, patch, firstSection: null };
    }

    function formatBoundUrl(snap) {
      if (!snap || !snap.bound_addr) return "";
      const hasTLS = Boolean(
        readConfigValue(snap.config, "server.tls_cert") && readConfigValue(snap.config, "server.tls_key")
      );
      return (hasTLS ? "https://" : "http://") + snap.bound_addr + "/";
    }

    async function apiFetchWithOptionalTimeout(path, init, wrapTimeout) {
      if (!wrapTimeout || typeof AbortController !== "function") {
        return kakera.apiFetch(path, init);
      }
      const controller = new AbortController();
      let timedOut = false;
      const timerId = setTimeout(() => {
        timedOut = true;
        try {
          controller.abort();
        } catch (_) {
        }
      }, ROTATION_TIMEOUT_MS);
      try {
        const reqInit = Object.assign({}, init || {}, { signal: controller.signal });
        return await kakera.apiFetch(path, reqInit);
      } catch (err) {
        if (timedOut) {
          const timeoutErr = new Error("rotation request timed out");
          timeoutErr.rtRotationTimeout = true;
          throw timeoutErr;
        }
        throw err;
      } finally {
        clearTimeout(timerId);
      }
    }

    function refreshAfterApiDisabled() {
      if (typeof kakera.refreshCapabilities !== "function") return;
      kakera.refreshCapabilities().then((ok) => {
        if (ok && typeof kakera.reconnectTransports === "function") {
          kakera.reconnectTransports();
        }
      });
    }

    async function confirmAction(opts) {
      if (!kakera || typeof kakera.confirm !== "function") return false;
      return Boolean(await kakera.confirm(opts));
    }

    async function submitPatch(patch, temporary) {
      if (!kakera || typeof kakera.apiFetch !== "function" || rt.mutating || !rt.snapshot) return;
      const keys = Object.keys(patch);
      if (keys.length === 0) return;

      const prevSnap = rt.snapshot;
      const hasSecretKey = Object.prototype.hasOwnProperty.call(patch, "server.rpc_secret");
      const shouldRotate = hasSecretKey && typeof kakera.beginSecretRotation === "function";
      const mutationSeq = ++rt.loadSeq;
      rt.mutating = true;
      rt.bannerError = null;
      rt.bannerNotice = null;
      rt.pending409Patch = null;
      suppressRemote(4000);
      if (shouldRotate) {
        kakera.beginSecretRotation();
      }
      requestRender();

      let rotationEnded = false;
      let skipAbortReconnect = false;
      try {
        const res = await apiFetchWithOptionalTimeout(
          CONFIG_PATH,
          {
            method: "PATCH",
            body: { patch, temporary: Boolean(temporary) },
          },
          shouldRotate
        );
        if (mutationSeq !== rt.loadSeq) return;
        const nextSnap = normalizeSnapshot(res && res.snapshot);
        if (!nextSnap) {
          const invalid = new Error("invalid snapshot");
          invalid.rtInvalidResponse = true;
          throw invalid;
        }
        const applied = asStringArray(res && res.result && res.result.applied);
        const listenerMoved =
          applied.some((k) => LISTENER_KEYS.has(k)) ||
          Boolean(prevSnap && prevSnap.bound_addr && nextSnap.bound_addr && nextSnap.bound_addr !== prevSnap.bound_addr);
        const apiDisabled = readConfigValue(nextSnap.config, "api.enabled") === false;
        const webuiDisabled =
          readConfigValue(nextSnap.config, "webui.enabled") === false &&
          readConfigValue(prevSnap.config, "webui.enabled") !== false;
        skipAbortReconnect = listenerMoved || webuiDisabled;

        rt.mutating = false;
        rt.temporaryMode = false;
        applySnapshot(nextSnap, { savedKeys: new Set(keys) });

        const summary = formatResultSummary(res && res.result);
        if (summary) {
          showToast("rt.ui.toastSavedSummary", { summary }, "ok", "Configuration saved: " + summary);
        } else {
          showToast("rt.ui.toastNoChanges", null, "info", "No configuration changes were applied.");
        }

        if (listenerMoved) {
          const nextUrl = formatBoundUrl(nextSnap);
          rt.urlBanner = nextUrl ? makeKnownUrlBanner(nextUrl) : makeUnknownUrlBanner();
        }
        if (apiDisabled) {
          rt.status = RT_STATUS.DISABLED;
        }
        if (webuiDisabled) {
          rt.bannerNotice = makeErrDesc(
            i18nKey("rt.ui.webuiDisabledNotice"),
            null,
            "WebUI has been disabled and will be unavailable after refreshing this page."
          );
        }
        requestRender();

        if (hasSecretKey) {
          const nextSecret = String(patch["server.rpc_secret"] ?? "");
          if (nextSecret === "") {
            showToast(
              "rt.ui.toastSecretCleared",
              null,
              "warn",
              "RPC secret cleared. All 17 protected settings are now locked until a secret is reconfigured."
            );
          }
          if (typeof kakera.applySessionSecret === "function") {
            rotationEnded = true;
            await kakera.applySessionSecret(nextSecret, { skipReconnect: listenerMoved || webuiDisabled });
          }
        }

        if (listenerMoved || webuiDisabled) {
          return;
        }
        if (apiDisabled) {
          if (!hasSecretKey && typeof kakera.refreshCapabilities === "function") {
            kakera.refreshCapabilities();
          }
          return;
        }
        const touchesProxy = keys.some((k) => k.startsWith("proxy."));
        const touchesBT = keys.some((k) => k.startsWith("bt."));
        if (hasSecretKey) {
          suppressRemote(4000);
          if (host && typeof host.refreshGlobalOptions === "function") host.refreshGlobalOptions();
          if (touchesProxy && host && typeof host.refreshProxyRules === "function") host.refreshProxyRules();
          if (touchesBT && host && typeof host.refreshBTBans === "function") host.refreshBTBans();
        } else {
          postMutationFollowUp(touchesProxy, touchesBT);
        }
      } catch (err) {
        if (mutationSeq !== rt.loadSeq) return;
        rt.mutating = false;
        suppressRemote(0);
        if (applyUnavailableStatus(err)) {
          requestRender();
          return;
        }
        const desc = describeError(err);
        if (err && err.status === 409) {
          desc.retry409 = true;
          rt.pending409Patch = patch;
        }
        rt.bannerError = desc;
        requestRender();
        if (err && err.status === 403) {
          load({ preserveBanner: true });
        }
      } finally {
        if (shouldRotate && !rotationEnded && mutationSeq === rt.loadSeq && typeof kakera.abortSecretRotation === "function") {
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }
      }
    }

    async function saveDrafts() {
      if (rt.mutating || rt.draftByKey.size === 0 || rt.conflictKeys.size > 0 || !rt.snapshot) return;
      const built = buildPatchFromDrafts();
      if (!built.ok) {
        if (built.firstSection && host && typeof host.getActiveSection === "function" && host.getActiveSection() !== built.firstSection && typeof host.navigateSection === "function") {
          host.navigateSection(built.firstSection);
        }
        requestRender();
        showToast("rt.ui.validationFailed", null, "error", "Please fix validation errors before saving.");
        return;
      }
      const patch = built.patch;
      const temporary = rt.temporaryMode;
      const affected = Object.keys(patch)
        .filter((k) => DANGER_KEYS.has(k) || (ENTRY_TOGGLE_KEYS.has(k) && patch[k] === false))
        .sort();
      if (affected.length > 0) {
        const confirmSnap = rt.snapshot;
        const clearingSecret =
          Object.prototype.hasOwnProperty.call(patch, "server.rpc_secret") && patch["server.rpc_secret"] === "";
        const confirmed = await confirmAction(
          clearingSecret
            ? {
                titleKey: "rt.confirm.saveClearSecretTitle",
                titleFallback: "Clear RPC Secret & Save Changes?",
                messageKey: "rt.confirm.saveClearSecretMessage",
                messageParams: { keys: affected.join("\n") },
                messageFallback:
                  "Clearing server.rpc_secret will lock all 17 protected fields until a secret is reconfigured via YAML reload or env/CLI restart. Affected settings:\n" +
                  affected.join("\n"),
                confirmKey: "rt.confirm.saveCriticalConfirm",
                confirmFallback: "Save & Apply",
                danger: true,
              }
            : {
                titleKey: "rt.confirm.saveCriticalTitle",
                titleFallback: "Confirm Critical Server Changes?",
                messageKey: "rt.confirm.saveCriticalMessage",
                messageParams: { keys: affected.join("\n") },
                messageFallback:
                  "These changes affect authentication, listener binding, or endpoint availability and may disconnect or require reconnecting:\n" +
                  affected.join("\n"),
                confirmKey: "rt.confirm.saveCriticalConfirm",
                confirmFallback: "Save & Apply",
                danger: true,
              }
        );
        if (!confirmed || !rt.snapshot || rt.snapshot !== confirmSnap || rt.mutating || rt.draftByKey.size === 0 || rt.conflictKeys.size > 0) return;
      }
      await submitPatch(patch, temporary);
    }

    async function retryPending409() {
      if (!rt.pending409Patch || !rt.snapshot || rt.mutating) return;
      const patch = rt.pending409Patch;
      const allKeys = Object.keys(patch).sort();
      const tier2Keys = allKeys.filter((k) => !rt.snapshot.tier1_fields.includes(k));
      const listedKeys = tier2Keys.length > 0 ? tier2Keys : allKeys;
      if (kakera && typeof kakera.confirm === "function") {
        const confirmed = await kakera.confirm({
          titleKey: "rt.confirm.retry409Title",
          titleFallback: "Save as Temporary Override?",
          messageKey: "rt.confirm.retry409Message",
          messageParams: { keys: listedKeys.join("\n") },
          messageFallback:
            "Temporary override applies to the entire save batch. These Tier 2 settings will only stay active in memory until restart:\n" +
            listedKeys.join("\n"),
          confirmKey: "rt.confirm.retry409Confirm",
          confirmFallback: "Save Temporarily",
          danger: true,
        });
        if (!confirmed || !rt.snapshot || rt.pending409Patch !== patch || rt.mutating) return;
      }
      await submitPatch(patch, true);
    }

    async function resetKeys(keys) {
      if (!kakera || typeof kakera.apiFetch !== "function" || rt.mutating || !rt.snapshot) return;
      const allowed = keys.filter((k) => isOverridden(k) && !isS1Locked(k));
      if (allowed.length === 0) return;

      const critical = allowed.filter((k) => CRITICAL_ENTRY_KEYS.has(k)).sort();
      if (critical.length > 0) {
        const confirmSnap = rt.snapshot;
        const confirmed = await confirmAction({
          titleKey: "rt.confirm.resetCriticalTitle",
          titleFallback: "Confirm Critical Setting Reset?",
          messageKey: "rt.confirm.resetCriticalMessage",
          messageParams: { keys: critical.join("\n") },
          messageFallback:
            "Resetting these overrides reverts them to YAML/env/CLI defaults and may change the RPC secret, listener address, or disable API/WebUI:\n" +
            critical.join("\n"),
          confirmKey: "rt.confirm.resetCriticalConfirm",
          confirmFallback: "Reset",
          danger: true,
        });
        if (!confirmed || !rt.snapshot || rt.snapshot !== confirmSnap || rt.mutating) return;
      }

      const prevSnap = rt.snapshot;
      const shouldRotate = allowed.includes("server.rpc_secret") && typeof kakera.beginSecretRotation === "function";
      const mutationSeq = ++rt.loadSeq;
      rt.mutating = true;
      rt.bannerError = null;
      rt.bannerNotice = null;
      rt.pending409Patch = null;
      suppressRemote(4000);
      if (shouldRotate) {
        kakera.beginSecretRotation();
      }
      requestRender();

      let rotationEnded = false;
      let skipAbortReconnect = false;
      try {
        const res = await apiFetchWithOptionalTimeout(
          RESET_PATH,
          {
            method: "POST",
            body: { keys: allowed },
          },
          shouldRotate
        );
        if (mutationSeq !== rt.loadSeq) return;
        const nextSnap = normalizeSnapshot(res && res.snapshot);
        if (!nextSnap) {
          const invalid = new Error("invalid snapshot");
          invalid.rtInvalidResponse = true;
          throw invalid;
        }
        const applied = asStringArray(res && res.result && res.result.applied);
        const secretChanged = applied.includes("server.rpc_secret");
        const listenerMoved =
          applied.some((k) => LISTENER_KEYS.has(k)) ||
          Boolean(prevSnap && prevSnap.bound_addr && nextSnap.bound_addr && nextSnap.bound_addr !== prevSnap.bound_addr);
        const apiDisabled = readConfigValue(nextSnap.config, "api.enabled") === false;
        const webuiDisabled =
          readConfigValue(nextSnap.config, "webui.enabled") === false &&
          readConfigValue(prevSnap.config, "webui.enabled") !== false;
        skipAbortReconnect = listenerMoved || webuiDisabled || apiDisabled;

        rt.mutating = false;
        applySnapshot(nextSnap, { savedKeys: new Set(allowed) });
        const summary = formatResultSummary(res && res.result);
        if (summary) {
          showToast("rt.ui.toastResetSummary", { summary }, "ok", "Configuration reset: " + summary);
        } else {
          showToast("rt.ui.toastNoChanges", null, "info", "No configuration changes were applied.");
        }

        if (listenerMoved) {
          const nextUrl = formatBoundUrl(nextSnap);
          rt.urlBanner = nextUrl ? makeKnownUrlBanner(nextUrl) : makeUnknownUrlBanner();
        }
        if (apiDisabled) {
          rt.status = RT_STATUS.DISABLED;
        }
        if (webuiDisabled) {
          rt.bannerNotice = makeErrDesc(
            i18nKey("rt.ui.webuiDisabledNotice"),
            null,
            "WebUI has been disabled and will be unavailable after refreshing this page."
          );
        }
        requestRender();

        if (secretChanged) {
          showToast(
            "rt.ui.toastSecretReverted",
            null,
            "warn",
            "RPC secret changed on the daemon. Enter the configured RPC secret in the top bar."
          );
          if (shouldRotate && typeof kakera.abortSecretRotation === "function") {
            rotationEnded = true;
            kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
          }
          if (apiDisabled && !listenerMoved && !webuiDisabled) {
            refreshAfterApiDisabled();
          }
          return;
        }
        if (shouldRotate && typeof kakera.abortSecretRotation === "function") {
          rotationEnded = true;
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }
        if (listenerMoved || webuiDisabled) {
          return;
        }
        if (apiDisabled) {
          refreshAfterApiDisabled();
          return;
        }
        const touchesProxy = allowed.some((k) => k.startsWith("proxy."));
        const touchesBT = allowed.some((k) => k.startsWith("bt."));
        postMutationFollowUp(touchesProxy, touchesBT);
      } catch (err) {
        if (mutationSeq !== rt.loadSeq) return;
        rt.mutating = false;
        suppressRemote(0);
        if (applyUnavailableStatus(err)) {
          requestRender();
          return;
        }
        rt.bannerError = describeError(err);
        requestRender();
        if (err && err.status === 403) {
          load({ preserveBanner: true });
        }
      } finally {
        if (shouldRotate && !rotationEnded && mutationSeq === rt.loadSeq && typeof kakera.abortSecretRotation === "function") {
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }
      }
    }

    async function reloadFromConfigFile() {
      if (!kakera || typeof kakera.apiFetch !== "function" || rt.mutating) return;
      const force = Boolean(rt.forceReload);
      if (force && rt.snapshot) {
        const critical = rt.snapshot.runtime_overrides.filter((k) => CRITICAL_ENTRY_KEYS.has(k)).sort();
        if (critical.length > 0) {
          const confirmSnap = rt.snapshot;
          const confirmed = await confirmAction({
            titleKey: "rt.confirm.reloadForceTitle",
            titleFallback: "Force Reload & Clear Runtime Overrides?",
            messageKey: "rt.confirm.reloadForceMessage",
            messageParams: { keys: critical.join("\n") },
            messageFallback:
              "Forcing a reload will clear temporary runtime overrides on these critical settings and revert them to YAML/env/CLI:\n" +
              critical.join("\n"),
            confirmKey: "rt.confirm.reloadForceConfirm",
            confirmFallback: "Force Reload",
            danger: true,
          });
          if (!confirmed || rt.snapshot !== confirmSnap || rt.mutating) return;
        }
      }

      const prevWebui = rt.snapshot ? readConfigValue(rt.snapshot.config, "webui.enabled") : undefined;
      const shouldRotate = typeof kakera.beginSecretRotation === "function";
      const mutationSeq = ++rt.loadSeq;
      rt.mutating = true;
      rt.bannerError = null;
      rt.bannerNotice = null;
      rt.pending409Patch = null;
      suppressRemote(4000);
      if (shouldRotate) {
        kakera.beginSecretRotation();
      }
      requestRender();

      let rotationEnded = false;
      let skipAbortReconnect = false;
      try {
        const result = await apiFetchWithOptionalTimeout(
          RELOAD_PATH,
          {
            method: "POST",
            body: force ? { force: true } : {},
          },
          shouldRotate
        );
        if (mutationSeq !== rt.loadSeq) return;
        rt.mutating = false;
        rt.forceReload = false;

        const applied = asStringArray(result && result.applied);
        const summary = formatResultSummary(result);
        if (result && result.unchanged && !summary) {
          showToast("rt.ui.toastReloadUnchanged", null, "info", "Config file reloaded: no changes.");
        } else if (summary) {
          showToast("rt.ui.toastReloadSummary", { summary }, "ok", "Config file reloaded: " + summary);
        } else {
          showToast("rt.ui.toastReloadUnchanged", null, "info", "Config file reloaded: no changes.");
        }

        const secretChanged = applied.includes("server.rpc_secret");
        const listenerMoved = applied.some((k) => LISTENER_KEYS.has(k));
        const apiChanged = applied.includes("api.enabled");
        const webuiChanged = applied.includes("webui.enabled");
        const webuiDisabled = webuiChanged && prevWebui !== false;
        skipAbortReconnect = listenerMoved || webuiDisabled || apiChanged;

        if (listenerMoved) {
          rt.urlBanner = makeUnknownUrlBanner();
        }
        if (apiChanged) {
          rt.status = RT_STATUS.DISABLED;
        }
        if (webuiDisabled) {
          rt.bannerNotice = makeErrDesc(
            i18nKey("rt.ui.webuiDisabledNotice"),
            null,
            "WebUI has been disabled and will be unavailable after refreshing this page."
          );
        }
        if (secretChanged) {
          showToast(
            "rt.ui.toastSecretReverted",
            null,
            "warn",
            "RPC secret changed on the daemon. Enter the configured RPC secret in the top bar."
          );
        }

        if (shouldRotate && typeof kakera.abortSecretRotation === "function") {
          rotationEnded = true;
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }

        if (apiChanged && !listenerMoved && !webuiDisabled) {
          requestRender();
          refreshAfterApiDisabled();
          return;
        }
        if (secretChanged || listenerMoved || webuiChanged || apiChanged) {
          requestRender();
          return;
        }

        const reloaded = await load();
        if (reloaded) {
          postMutationFollowUp(true, true);
        }
      } catch (err) {
        if (mutationSeq !== rt.loadSeq) return;
        rt.mutating = false;
        suppressRemote(0);
        if (!applyUnavailableStatus(err)) {
          rt.bannerError = describeError(err);
        }
        requestRender();
      } finally {
        if (shouldRotate && !rotationEnded && mutationSeq === rt.loadSeq && typeof kakera.abortSecretRotation === "function") {
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }
      }
    }

    async function handleTemporaryToggle(checkbox) {
      if (rt.mutating || !rt.snapshot) {
        checkbox.checked = rt.temporaryMode;
        return;
      }
      const next = Boolean(checkbox.checked);
      if (next) {
        rt.temporaryMode = true;
        requestRender();
        return;
      }
      const lockedDraftKeys = Array.from(rt.draftByKey.keys())
        .filter((k) => {
          if (rt.snapshot.tier1_fields.includes(k)) return false;
          const src = sourceOf(k);
          return src === "env" || src === "cli";
        })
        .sort();
      if (lockedDraftKeys.length > 0) {
        checkbox.checked = true;
        let confirmed = false;
        if (kakera && typeof kakera.confirm === "function") {
          confirmed = await kakera.confirm({
            titleKey: "rt.confirm.disableTempTitle",
            titleFallback: "Discard Locked Draft Changes?",
            messageKey: "rt.confirm.disableTempMessage",
            messageParams: { keys: lockedDraftKeys.join("\n") },
            messageFallback:
              "Turning off temporary override will discard unsaved edits to environment/CLI-locked settings:\n" +
              lockedDraftKeys.join("\n"),
            confirmKey: "rt.confirm.disableTempConfirm",
            confirmFallback: "Discard & Disable",
            danger: true,
          });
        }
        if (!confirmed || !rt.snapshot || rt.mutating) return;
        for (const k of lockedDraftKeys) {
          rt.draftByKey.delete(k);
          rt.secretIntentByKey.delete(k);
          rt.conflictKeys.delete(k);
          rt.fieldErrorByKey.delete(k);
          badInputKeys.delete(k);
        }
        clearPending409(false);
        revalidateAllDrafts();
      }
      for (const k of Array.from(rt.secretIntentByKey.keys())) {
        if (!rt.snapshot.tier1_fields.includes(k)) {
          const src = sourceOf(k);
          if (src === "env" || src === "cli") {
            rt.secretIntentByKey.delete(k);
          }
        }
      }
      if (webhookUiState && !rt.snapshot.tier1_fields.includes("hooks.webhooks")) {
        const whSrc = sourceOf("hooks.webhooks");
        if (whSrc === "env" || whSrc === "cli") {
          webhookUiState = null;
        }
      }
      rt.temporaryMode = false;
      requestRender();
    }

    function makeSourceBadge(key) {
      const src = sourceOf(key);
      const meta = SOURCE_META[src];
      const badge = makeEl("span", "badge rt-source-badge " + meta.cls, t(meta.labelKey, null, meta.label));
      badge.setAttribute("data-rt-source", src);
      return badge;
    }

    function formatValuePreview(field, value) {
      if (field && field.type === "bool") {
        return value === true ? t("opt.boolTrue", null, "Enabled (true)") : t("opt.boolFalse", null, "Disabled (false)");
      }
      if (field && field.type === "secret") {
        return isRedactedForField(field, value)
          ? t("rt.ui.secretSavedBadge", null, "Saved (hidden)")
          : t("rt.ui.valueEmpty", null, "(empty)");
      }
      if (field && field.type === "proxy_url") {
        if (!value) return t("rt.ui.valueEmpty", null, "(empty)");
        return String(value);
      }
      if (field && field.type === "string_list") {
        const items = parseStringList(value, Boolean(field.preserveItemWhitespace));
        return items.length > 0 ? items.join(", ") : t("rt.ui.valueEmpty", null, "(empty)");
      }
      if (field && field.type === "windows_list") {
        const count = Array.isArray(value) ? value.length : 0;
        return t("rt.ui.windowCount", { count }, count + " window(s)");
      }
      if (field && field.type === "webhooks_list") {
        const count = Array.isArray(value) ? value.length : 0;
        return t("rt.ui.webhookCount", { count }, count + " webhook(s)");
      }
      if (field && field.type === "watch_dirs_list") {
        const count = Array.isArray(value) ? value.length : 0;
        return t("rt.ui.watchDirCount", { count }, count + " watch directory(ies)");
      }
      if (value === undefined || value === null || value === "") {
        return t("rt.ui.valueEmpty", null, "(empty)");
      }
      if (field && field.type === "bytesize") {
        const hint = formatBytesHint(field, value);
        return hint ? String(value) + " (" + hint + ")" : String(value);
      }
      return String(value);
    }

    function buildSecretControl(field, inputId, disabled, errText) {
      const isProxy = field.type === "proxy_url";
      const serverVal = getServerDraftValue(field.key);
      const hasSaved = isRedactedForField(field, serverVal);
      const intent = rt.secretIntentByKey.get(field.key) || "";
      const wrap = makeEl("div", "rt-secret-wrap");

      if (hasSaved && intent === "") {
        const box = makeEl("div", "rt-secret-box");
        if (isProxy) {
          const main = makeEl("div", "rt-secret-box-main");
          const code = makeEl("code", "proxy-locked-url", serverVal);
          code.setAttribute("dir", "ltr");
          main.append(code, makeEl("span", "proxy-saved-badge", t("rt.ui.proxyCredsSaved", null, "Credentials saved")));
          box.appendChild(main);
        } else {
          box.appendChild(makeEl("span", "proxy-saved-badge", t("rt.ui.secretSavedBadge", null, "Saved (hidden)")));
        }
        const acts = makeEl("div", "rt-secret-actions");
        const btnReplace = makeEl(
          "button",
          "btn btn-secondary btn-xs",
          isProxy ? t("rt.ui.proxyReplace", null, "Replace URL") : t("rt.ui.secretReplace", null, "Replace")
        );
        btnReplace.type = "button";
        btnReplace.disabled = Boolean(disabled);
        btnReplace.setAttribute("data-rt-secret-replace", field.key);
        btnReplace.addEventListener("click", () => {
          rt.secretIntentByKey.set(field.key, SECRET_INTENT.REPLACE);
          requestRender();
          const el = document.getElementById(inputId);
          if (el && typeof el.focus === "function") el.focus();
        });
        const btnClear = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.secretClear", null, "Clear"));
        btnClear.type = "button";
        btnClear.disabled = Boolean(disabled);
        btnClear.setAttribute("data-rt-secret-clear", field.key);
        btnClear.addEventListener("click", () => {
          rt.secretIntentByKey.set(field.key, SECRET_INTENT.CLEAR);
          rt.draftByKey.set(field.key, { value: "", base: serverVal });
          rt.conflictKeys.delete(field.key);
          if (rt.pending409Patch) clearPending409(false);
          revalidateAllDrafts();
          requestRender();
        });
        acts.append(btnReplace, btnClear);
        box.appendChild(acts);
        wrap.appendChild(box);
        return { element: wrap, input: null };
      }

      if (hasSaved && intent === SECRET_INTENT.CLEAR) {
        const box = makeEl("div", "rt-secret-box is-clearing");
        box.appendChild(makeEl("span", "badge badge-warn", t("rt.ui.secretClearingBadge", null, "Will be cleared on save")));
        const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.secretKeep", null, "Keep existing"));
        btnKeep.type = "button";
        btnKeep.disabled = Boolean(disabled);
        btnKeep.setAttribute("data-rt-secret-keep", field.key);
        btnKeep.addEventListener("click", () => undoFieldDraft(field.key));
        box.appendChild(btnKeep);
        wrap.appendChild(box);
        return { element: wrap, input: null };
      }

      const row = makeEl("div", "rt-secret-row");
      const input = document.createElement("input");
      input.type = isProxy ? "text" : "password";
      input.id = inputId;
      input.autocomplete = isProxy ? "off" : "new-password";
      input.spellcheck = false;
      if (isProxy) input.setAttribute("dir", "ltr");
      input.disabled = Boolean(disabled);
      input.setAttribute("data-rt-input", field.key);
      if (isProxy) {
        input.placeholder = hasSaved
          ? t("rt.ui.proxyReplacePlaceholder", null, "Enter new proxy URL (e.g. http://user:pass@host:7890)")
          : field.placeholder || "http://127.0.0.1:7890";
      } else {
        input.placeholder = hasSaved
          ? t("rt.ui.secretReplacePlaceholder", null, "Enter new value (or click Clear to remove)")
          : t("rt.ui.secretEmptyPlaceholder", null, "Enter value");
      }
      input.value = rt.draftByKey.has(field.key)
        ? String(rt.draftByKey.get(field.key).value ?? "")
        : hasSaved
          ? ""
          : String(serverVal ?? "");
      if (errText) input.classList.add("field-invalid");
      input.addEventListener("input", () => handleSecretInput(field, input.value));
      row.appendChild(input);

      if (hasSaved) {
        const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.secretKeep", null, "Keep existing"));
        btnKeep.type = "button";
        btnKeep.disabled = Boolean(disabled);
        btnKeep.setAttribute("data-rt-secret-keep", field.key);
        btnKeep.addEventListener("click", () => undoFieldDraft(field.key));
        const btnClear = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.secretClear", null, "Clear"));
        btnClear.type = "button";
        btnClear.disabled = Boolean(disabled);
        btnClear.setAttribute("data-rt-secret-clear", field.key);
        btnClear.addEventListener("click", () => {
          rt.secretIntentByKey.set(field.key, SECRET_INTENT.CLEAR);
          rt.draftByKey.set(field.key, { value: "", base: serverVal });
          rt.conflictKeys.delete(field.key);
          if (rt.pending409Patch) clearPending409(false);
          revalidateAllDrafts();
          requestRender();
        });
        row.append(btnKeep, btnClear);
      }
      wrap.appendChild(row);
      return { element: wrap, input };
    }

    function getWorkingWindows() {
      const cur = getMergedValue("schedule.windows");
      return Array.isArray(cur) ? cur : [];
    }

    function updateWindows(nextRows, rerender) {
      const field = FIELD_BY_KEY.get("schedule.windows");
      if (!field || !rt.snapshot || rt.mutating) return;
      handleFieldEdit(field, nextRows);
      if (rerender) requestRender();
    }

    function buildWindowsEditor(field, disabled) {
      const rows = getWorkingWindows();
      const wrap = makeEl("div", "rt-editor-list");
      wrap.setAttribute("data-rt-editor", "windows");

      if (rows.length === 0) {
        wrap.appendChild(makeEl("div", "rt-editor-empty", t("rt.ui.windowsEmpty", null, "No schedule windows configured.")));
      }

      for (let i = 0; i < rows.length; i++) {
        const row = rows[i] || { days: [], start: "", end: "", limit: "" };
        const card = makeEl("div", "rt-editor-row");
        card.setAttribute("data-rt-window-row", String(i));

        const head = makeEl("div", "rt-editor-row-head");
        head.appendChild(makeEl("span", "rt-editor-row-title", t("rt.ui.windowRowTitle", { index: i + 1 }, "Window #" + (i + 1))));
        const acts = makeEl("div", "rt-editor-row-actions");

        const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.moveUp", null, "Up"));
        btnUp.type = "button";
        btnUp.disabled = Boolean(disabled) || i === 0;
        btnUp.setAttribute("data-rt-window-up", String(i));
        btnUp.addEventListener("click", () => {
          const next = cloneValue(getWorkingWindows());
          if (i <= 0 || i >= next.length) return;
          const tmp = next[i - 1];
          next[i - 1] = next[i];
          next[i] = tmp;
          updateWindows(next, true);
        });

        const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.moveDown", null, "Down"));
        btnDown.type = "button";
        btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
        btnDown.setAttribute("data-rt-window-down", String(i));
        btnDown.addEventListener("click", () => {
          const next = cloneValue(getWorkingWindows());
          if (i < 0 || i >= next.length - 1) return;
          const tmp = next[i + 1];
          next[i + 1] = next[i];
          next[i] = tmp;
          updateWindows(next, true);
        });

        const btnDel = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.remove", null, "Remove"));
        btnDel.type = "button";
        btnDel.disabled = Boolean(disabled);
        btnDel.setAttribute("data-rt-window-remove", String(i));
        btnDel.addEventListener("click", () => {
          const next = cloneValue(getWorkingWindows());
          next.splice(i, 1);
          updateWindows(next, true);
        });

        acts.append(btnUp, btnDown, btnDel);
        head.appendChild(acts);
        card.appendChild(head);

        const daysLabel = makeEl("div", "rt-editor-sublabel", t("rt.ui.windowDays", null, "Days (leave empty for every day)"));
        card.appendChild(daysLabel);
        const daysGrid = makeEl("div", "rt-days-grid");
        const selectedDays = new Set(Array.isArray(row.days) ? row.days : []);
        for (const wd of WEEKDAYS) {
          const lbl = makeEl("label", "checkbox-label rt-day-chip");
          const cb = document.createElement("input");
          cb.type = "checkbox";
          cb.checked = selectedDays.has(wd.value);
          cb.disabled = Boolean(disabled);
          cb.setAttribute("data-rt-window-day", wd.value);
          cb.addEventListener("change", () => {
            const next = cloneValue(getWorkingWindows());
            const set = new Set(Array.isArray(next[i].days) ? next[i].days : []);
            if (cb.checked) set.add(wd.value);
            else set.delete(wd.value);
            next[i].days = normalizeWeekdays(Array.from(set));
            updateWindows(next, false);
          });
          lbl.append(cb, makeEl("span", "", t(wd.labelKey, null, wd.label)));
          daysGrid.appendChild(lbl);
        }
        card.appendChild(daysGrid);

        const fieldsGrid = makeEl("div", "rt-editor-grid-3");

        const startCell = makeEl("div", "rt-editor-cell");
        const startId = "rt-win-" + i + "-start";
        const startLbl = makeEl("label", "rt-editor-sublabel", t("rt.ui.windowStart", null, "Start (HH:MM)"));
        startLbl.setAttribute("for", startId);
        const startIn = document.createElement("input");
        startIn.type = "text";
        startIn.id = startId;
        startIn.autocomplete = "off";
        startIn.spellcheck = false;
        startIn.placeholder = "01:00";
        startIn.value = String(row.start ?? "");
        startIn.disabled = Boolean(disabled);
        startIn.setAttribute("dir", "ltr");
        startIn.setAttribute("data-rt-window-start", String(i));
        startIn.addEventListener("input", () => {
          const next = cloneValue(getWorkingWindows());
          next[i].start = startIn.value;
          updateWindows(next, false);
        });
        startCell.append(startLbl, startIn);

        const endCell = makeEl("div", "rt-editor-cell");
        const endId = "rt-win-" + i + "-end";
        const endLbl = makeEl("label", "rt-editor-sublabel", t("rt.ui.windowEnd", null, "End (HH:MM)"));
        endLbl.setAttribute("for", endId);
        const endIn = document.createElement("input");
        endIn.type = "text";
        endIn.id = endId;
        endIn.autocomplete = "off";
        endIn.spellcheck = false;
        endIn.placeholder = "06:00";
        endIn.value = String(row.end ?? "");
        endIn.disabled = Boolean(disabled);
        endIn.setAttribute("dir", "ltr");
        endIn.setAttribute("data-rt-window-end", String(i));
        endIn.addEventListener("input", () => {
          const next = cloneValue(getWorkingWindows());
          next[i].end = endIn.value;
          updateWindows(next, false);
        });
        endCell.append(endLbl, endIn);

        const limitCell = makeEl("div", "rt-editor-cell");
        const limitId = "rt-win-" + i + "-limit";
        const limitLbl = makeEl("label", "rt-editor-sublabel", t("rt.ui.windowLimit", null, "Speed Limit"));
        limitLbl.setAttribute("for", limitId);
        const limitIn = document.createElement("input");
        limitIn.type = "text";
        limitIn.id = limitId;
        limitIn.autocomplete = "off";
        limitIn.spellcheck = false;
        limitIn.placeholder = "1M";
        limitIn.value = String(row.limit ?? "");
        limitIn.disabled = Boolean(disabled);
        limitIn.setAttribute("dir", "ltr");
        limitIn.setAttribute("data-rt-window-limit", String(i));
        limitIn.addEventListener("input", () => {
          const next = cloneValue(getWorkingWindows());
          next[i].limit = limitIn.value;
          updateWindows(next, false);
        });
        limitCell.append(limitLbl, limitIn);

        fieldsGrid.append(startCell, endCell, limitCell);
        card.appendChild(fieldsGrid);
        wrap.appendChild(card);
      }

      const footer = makeEl("div", "rt-editor-footer");
      const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.addWindow", null, "Add Window"));
      btnAdd.type = "button";
      btnAdd.disabled = Boolean(disabled);
      btnAdd.setAttribute("data-rt-window-add", "");
      btnAdd.addEventListener("click", () => {
        const next = cloneValue(getWorkingWindows());
        next.push({ days: [], start: "00:00", end: "06:00", limit: "0" });
        updateWindows(next, true);
      });
      footer.appendChild(btnAdd);
      wrap.appendChild(footer);
      return wrap;
    }

    function getWorkingWebhooks() {
      if (rt.draftByKey.has("hooks.webhooks")) {
        const val = rt.draftByKey.get("hooks.webhooks").value;
        return Array.isArray(val) ? val : [];
      }
      if (webhookUiState && webhookUiState.snapRef === rt.snapshot && Array.isArray(webhookUiState.rows)) {
        return webhookUiState.rows;
      }
      const srv = getServerDraftValue("hooks.webhooks");
      return Array.isArray(srv) ? srv : [];
    }

    function updateWebhooks(nextRows, mode) {
      const field = FIELD_BY_KEY.get("hooks.webhooks");
      if (!field || !rt.snapshot || rt.mutating) return;
      const srvWebhooks = readConfigValue(rt.snapshot.config, "hooks.webhooks");
      const prevSig = mode === WEBHOOK_UPDATE_MODE.CHECK_PRESERVE ? computeWebhookPreserveSig(getWorkingWebhooks(), srvWebhooks) : "";
      const serverDraft = getServerDraftValue("hooks.webhooks");
      if (valuesEqual(field, nextRows, serverDraft)) {
        rt.draftByKey.delete(field.key);
        rt.conflictKeys.delete(field.key);
        webhookUiState = { snapRef: rt.snapshot, rows: nextRows };
      } else {
        webhookUiState = null;
        const existing = rt.draftByKey.get(field.key);
        const base = existing ? existing.base : cloneValue(serverDraft);
        rt.draftByKey.set(field.key, { value: cloneValue(nextRows), base });
      }
      if (rt.pending409Patch) {
        clearPending409(true);
      }
      revalidateAllDrafts();
      if (mode === WEBHOOK_UPDATE_MODE.RERENDER) {
        requestRender();
      } else if (mode === WEBHOOK_UPDATE_MODE.CHECK_PRESERVE && computeWebhookPreserveSig(nextRows, srvWebhooks) !== prevSig) {
        requestRenderPreservingFocus();
      } else {
        syncAllFieldHandles();
        requestChromeRender();
      }
    }

    function buildWebhooksEditor(field, disabled) {
      const rows = getWorkingWebhooks();
      const srvWebhooks = rt.snapshot ? readConfigValue(rt.snapshot.config, "hooks.webhooks") : [];
      const wrap = makeEl("div", "rt-editor-list");
      wrap.setAttribute("data-rt-editor", "webhooks");

      if (rows.length === 0) {
        wrap.appendChild(makeEl("div", "rt-editor-empty", t("rt.ui.webhooksEmpty", null, "No webhooks configured.")));
      }

      for (let i = 0; i < rows.length; i++) {
        const row = rows[i];
        const canPreserve = canPreserveWebhookRedacted(row, rows, srvWebhooks);
        const card = makeEl("div", "rt-webhook-card");
        card.setAttribute("data-rt-webhook-row", String(i));

        const head = makeEl("div", "rt-editor-row-head");
        head.appendChild(makeEl("span", "rt-editor-row-title", t("rt.ui.webhookRowTitle", { index: i + 1 }, "Webhook #" + (i + 1))));
        const acts = makeEl("div", "rt-editor-row-actions");

        const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.moveUp", null, "Up"));
        btnUp.type = "button";
        btnUp.disabled = Boolean(disabled) || i === 0;
        btnUp.setAttribute("data-rt-webhook-up", String(i));
        btnUp.addEventListener("click", () => {
          const next = cloneValue(getWorkingWebhooks());
          if (i <= 0 || i >= next.length) return;
          const tmp = next[i - 1];
          next[i - 1] = next[i];
          next[i] = tmp;
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
        });

        const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.moveDown", null, "Down"));
        btnDown.type = "button";
        btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
        btnDown.setAttribute("data-rt-webhook-down", String(i));
        btnDown.addEventListener("click", () => {
          const next = cloneValue(getWorkingWebhooks());
          if (i < 0 || i >= next.length - 1) return;
          const tmp = next[i + 1];
          next[i + 1] = next[i];
          next[i] = tmp;
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
        });

        const btnDel = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.remove", null, "Remove"));
        btnDel.type = "button";
        btnDel.disabled = Boolean(disabled);
        btnDel.setAttribute("data-rt-webhook-remove", String(i));
        btnDel.addEventListener("click", () => {
          const next = cloneValue(getWorkingWebhooks());
          next.splice(i, 1);
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
        });

        acts.append(btnUp, btnDown, btnDel);
        head.appendChild(acts);
        card.appendChild(head);

        const urlCell = makeEl("div", "rt-editor-cell");
        const urlId = "rt-wh-" + i + "-url";
        const urlLbl = makeEl("label", "rt-editor-sublabel", t("rt.ui.webhookUrl", null, "Endpoint URL"));
        urlLbl.setAttribute("for", urlId);
        const urlIn = document.createElement("input");
        urlIn.type = "text";
        urlIn.id = urlId;
        urlIn.autocomplete = "off";
        urlIn.spellcheck = false;
        urlIn.placeholder = "https://example.com/webhook";
        urlIn.value = String(row.url ?? "");
        urlIn.disabled = Boolean(disabled);
        urlIn.setAttribute("dir", "ltr");
        urlIn.setAttribute("data-rt-webhook-url", String(i));
        urlIn.addEventListener("input", () => {
          const next = cloneValue(getWorkingWebhooks());
          next[i].url = urlIn.value;
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.CHECK_PRESERVE);
        });
        urlCell.append(urlLbl, urlIn);
        card.appendChild(urlCell);

        const secCell = makeEl("div", "rt-editor-cell");
        const secId = "rt-wh-" + i + "-secret";
        const secHasInput = row.secretMode === "plain" || row.secretMode === "replace";
        const secLbl = secHasInput
          ? makeEl("label", "rt-editor-sublabel", t("rt.ui.webhookSecret", null, "HMAC Secret"))
          : makeEl("span", "rt-editor-sublabel", t("rt.ui.webhookSecret", null, "HMAC Secret"));
        if (secHasInput) secLbl.setAttribute("for", secId);
        secCell.appendChild(secLbl);

        if (row.secretMode === "keep") {
          const box = makeEl("div", "rt-secret-box" + (canPreserve ? "" : " is-clearing"));
          box.appendChild(
            canPreserve
              ? makeEl("span", "proxy-saved-badge", t("rt.ui.secretSavedBadge", null, "Saved (hidden)"))
              : makeEl("span", "badge badge-warn", t("rt.ui.webhookReenterBadge", null, "Re-entry required"))
          );
          const sActs = makeEl("div", "rt-secret-actions");
          const btnRep = makeEl("button", "btn btn-secondary btn-xs", t("rt.ui.secretReplace", null, "Replace"));
          btnRep.type = "button";
          btnRep.disabled = Boolean(disabled);
          btnRep.setAttribute("data-rt-webhook-secret-replace", String(i));
          btnRep.addEventListener("click", () => {
            const next = cloneValue(getWorkingWebhooks());
            next[i].secretMode = "replace";
            next[i].secret = "";
            updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
            const el = document.getElementById(secId);
            if (el && typeof el.focus === "function") el.focus();
          });
          const btnClr = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.secretClear", null, "Clear"));
          btnClr.type = "button";
          btnClr.disabled = Boolean(disabled);
          btnClr.setAttribute("data-rt-webhook-secret-clear", String(i));
          btnClr.addEventListener("click", () => {
            const next = cloneValue(getWorkingWebhooks());
            next[i].secretMode = "clear";
            next[i].secret = "";
            updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
          });
          sActs.append(btnRep, btnClr);
          box.appendChild(sActs);
          secCell.appendChild(box);
        } else if (row.secretMode === "clear") {
          const box = makeEl("div", "rt-secret-box is-clearing");
          box.appendChild(makeEl("span", "badge badge-warn", t("rt.ui.secretClearingBadge", null, "Will be cleared on save")));
          const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.secretKeep", null, "Keep existing"));
          btnKeep.type = "button";
          btnKeep.disabled = Boolean(disabled);
          btnKeep.setAttribute("data-rt-webhook-secret-keep", String(i));
          btnKeep.addEventListener("click", () => {
            const next = cloneValue(getWorkingWebhooks());
            next[i].secretMode = "keep";
            next[i].secret = "";
            updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
          });
          box.appendChild(btnKeep);
          secCell.appendChild(box);
        } else {
          const sRow = makeEl("div", "rt-secret-row");
          const secIn = document.createElement("input");
          secIn.type = "password";
          secIn.id = secId;
          secIn.autocomplete = "new-password";
          secIn.spellcheck = false;
          secIn.disabled = Boolean(disabled);
          secIn.setAttribute("data-rt-webhook-secret", String(i));
          secIn.placeholder =
            row.secretMode === "replace"
              ? t("rt.ui.secretReplacePlaceholder", null, "Enter new value (or click Clear to remove)")
              : t("rt.ui.secretEmptyPlaceholder", null, "Enter value");
          secIn.value = String(row.secret ?? "");
          secIn.addEventListener("input", () => {
            const next = cloneValue(getWorkingWebhooks());
            next[i].secret = secIn.value;
            updateWebhooks(next, WEBHOOK_UPDATE_MODE.INPLACE);
          });
          sRow.appendChild(secIn);
          if (row.origHasSecret) {
            const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.secretKeep", null, "Keep existing"));
            btnKeep.type = "button";
            btnKeep.disabled = Boolean(disabled);
            btnKeep.setAttribute("data-rt-webhook-secret-keep", String(i));
            btnKeep.addEventListener("click", () => {
              const next = cloneValue(getWorkingWebhooks());
              next[i].secretMode = "keep";
              next[i].secret = "";
              updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
            });
            const btnClr = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.secretClear", null, "Clear"));
            btnClr.type = "button";
            btnClr.disabled = Boolean(disabled);
            btnClr.setAttribute("data-rt-webhook-secret-clear", String(i));
            btnClr.addEventListener("click", () => {
              const next = cloneValue(getWorkingWebhooks());
              next[i].secretMode = "clear";
              next[i].secret = "";
              updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
            });
            sRow.append(btnKeep, btnClr);
          }
          secCell.appendChild(sRow);
        }
        card.appendChild(secCell);

        card.appendChild(makeEl("div", "rt-editor-sublabel", t("rt.ui.webhookEvents", null, "Events (leave empty for all)")));
        const evGrid = makeEl("div", "rt-events-grid");
        const selectedEvents = new Set(Array.isArray(row.events) ? row.events : []);
        for (const ev of WEBHOOK_EVENTS) {
          const lbl = makeEl("label", "checkbox-label rt-day-chip");
          const cb = document.createElement("input");
          cb.type = "checkbox";
          cb.checked = selectedEvents.has(ev.value);
          cb.disabled = Boolean(disabled);
          cb.setAttribute("data-rt-webhook-event", ev.value);
          cb.addEventListener("change", () => {
            const next = cloneValue(getWorkingWebhooks());
            const set = new Set(Array.isArray(next[i].events) ? next[i].events : []);
            if (cb.checked) set.add(ev.value);
            else set.delete(ev.value);
            next[i].events = normalizeWebhookEvents(Array.from(set));
            updateWebhooks(next, WEBHOOK_UPDATE_MODE.INPLACE);
          });
          lbl.append(cb, makeEl("span", "", t(ev.labelKey, null, ev.label)));
          evGrid.appendChild(lbl);
        }
        card.appendChild(evGrid);

        const hdrHead = makeEl("div", "rt-editor-row-head");
        hdrHead.appendChild(makeEl("span", "rt-editor-sublabel", t("rt.ui.webhookHeaders", null, "HTTP Headers")));
        const btnAddHdr = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.addHeader", null, "Add Header"));
        btnAddHdr.type = "button";
        btnAddHdr.disabled = Boolean(disabled);
        btnAddHdr.setAttribute("data-rt-webhook-header-add", String(i));
        btnAddHdr.addEventListener("click", () => {
          const next = cloneValue(getWorkingWebhooks());
          next[i].headers.push({ name: "", origName: "", origRedacted: false, value: "", valueMode: "plain" });
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
        });
        hdrHead.appendChild(btnAddHdr);
        card.appendChild(hdrHead);

        const hdrList = makeEl("div", "rt-headers-list");
        const headers = Array.isArray(row.headers) ? row.headers : [];
        for (let j = 0; j < headers.length; j++) {
          const hdr = headers[j];
          const canPreserveHdr = canPreserveHeaderRedacted(hdr, headers, row, rows, srvWebhooks);
          const hRow = makeEl("div", "rt-header-row");
          hRow.setAttribute("data-rt-webhook-header-row", i + ":" + j);

          const nameIn = document.createElement("input");
          nameIn.type = "text";
          nameIn.id = "rt-wh-" + i + "-hdr-" + j + "-name";
          nameIn.autocomplete = "off";
          nameIn.spellcheck = false;
          nameIn.placeholder = t("rt.ui.headerNamePlaceholder", null, "Header name (e.g. Authorization)");
          nameIn.setAttribute("aria-label", t("rt.ui.headerNamePlaceholder", null, "Header name (e.g. Authorization)"));
          nameIn.value = String(hdr.name ?? "");
          nameIn.disabled = Boolean(disabled);
          nameIn.setAttribute("dir", "ltr");
          nameIn.setAttribute("data-rt-webhook-header-name", i + ":" + j);
          nameIn.addEventListener("input", () => {
            const next = cloneValue(getWorkingWebhooks());
            next[i].headers[j].name = nameIn.value;
            updateWebhooks(next, WEBHOOK_UPDATE_MODE.CHECK_PRESERVE);
          });
          hRow.appendChild(nameIn);

          const valWrap = makeEl("div", "rt-header-val");
          const valId = "rt-wh-" + i + "-hdr-" + j + "-val";
          if (hdr.valueMode === "keep") {
            const box = makeEl("div", "rt-secret-box" + (canPreserveHdr ? "" : " is-clearing"));
            box.appendChild(
              canPreserveHdr
                ? makeEl("span", "proxy-saved-badge", t("rt.ui.secretSavedBadge", null, "Saved (hidden)"))
                : makeEl("span", "badge badge-warn", t("rt.ui.webhookReenterBadge", null, "Re-entry required"))
            );
            const hActs = makeEl("div", "rt-secret-actions");
            const btnRep = makeEl("button", "btn btn-secondary btn-xs", t("rt.ui.secretReplace", null, "Replace"));
            btnRep.type = "button";
            btnRep.disabled = Boolean(disabled);
            btnRep.setAttribute("data-rt-webhook-header-replace", i + ":" + j);
            btnRep.addEventListener("click", () => {
              const next = cloneValue(getWorkingWebhooks());
              next[i].headers[j].valueMode = "replace";
              next[i].headers[j].value = "";
              updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
              const el = document.getElementById(valId);
              if (el && typeof el.focus === "function") el.focus();
            });
            const btnClr = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.secretClear", null, "Clear"));
            btnClr.type = "button";
            btnClr.disabled = Boolean(disabled);
            btnClr.setAttribute("data-rt-webhook-header-clear", i + ":" + j);
            btnClr.addEventListener("click", () => {
              const next = cloneValue(getWorkingWebhooks());
              next[i].headers[j].valueMode = "clear";
              next[i].headers[j].value = "";
              updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
            });
            hActs.append(btnRep, btnClr);
            box.appendChild(hActs);
            valWrap.appendChild(box);
          } else if (hdr.valueMode === "clear") {
            const box = makeEl("div", "rt-secret-box is-clearing");
            box.appendChild(makeEl("span", "badge badge-warn", t("rt.ui.secretClearingBadge", null, "Will be cleared on save")));
            const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.secretKeep", null, "Keep existing"));
            btnKeep.type = "button";
            btnKeep.disabled = Boolean(disabled);
            btnKeep.setAttribute("data-rt-webhook-header-keep", i + ":" + j);
            btnKeep.addEventListener("click", () => {
              const next = cloneValue(getWorkingWebhooks());
              next[i].headers[j].valueMode = "keep";
              next[i].headers[j].value = "";
              updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
            });
            box.appendChild(btnKeep);
            valWrap.appendChild(box);
          } else {
            const vRow = makeEl("div", "rt-secret-row");
            const valIn = document.createElement("input");
            valIn.type = hdr.valueMode === "replace" ? "password" : "text";
            valIn.id = valId;
            valIn.autocomplete = hdr.valueMode === "replace" ? "new-password" : "off";
            valIn.spellcheck = false;
            valIn.placeholder = t("rt.ui.headerValuePlaceholder", null, "Header value");
            valIn.setAttribute("aria-label", t("rt.ui.headerValuePlaceholder", null, "Header value"));
            valIn.value = String(hdr.value ?? "");
            valIn.disabled = Boolean(disabled);
            valIn.setAttribute("dir", "ltr");
            valIn.setAttribute("data-rt-webhook-header-value", i + ":" + j);
            valIn.addEventListener("input", () => {
              const next = cloneValue(getWorkingWebhooks());
              next[i].headers[j].value = valIn.value;
              updateWebhooks(next, WEBHOOK_UPDATE_MODE.INPLACE);
            });
            vRow.appendChild(valIn);
            if (hdr.origRedacted) {
              const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.secretKeep", null, "Keep existing"));
              btnKeep.type = "button";
              btnKeep.disabled = Boolean(disabled);
              btnKeep.setAttribute("data-rt-webhook-header-keep", i + ":" + j);
              btnKeep.addEventListener("click", () => {
                const next = cloneValue(getWorkingWebhooks());
                next[i].headers[j].valueMode = "keep";
                next[i].headers[j].value = "";
                updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
              });
              const btnClr = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.secretClear", null, "Clear"));
              btnClr.type = "button";
              btnClr.disabled = Boolean(disabled);
              btnClr.setAttribute("data-rt-webhook-header-clear", i + ":" + j);
              btnClr.addEventListener("click", () => {
                const next = cloneValue(getWorkingWebhooks());
                next[i].headers[j].valueMode = "clear";
                next[i].headers[j].value = "";
                updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
              });
              vRow.append(btnKeep, btnClr);
            }
            valWrap.appendChild(vRow);
          }
          hRow.appendChild(valWrap);

          const btnRemHdr = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.remove", null, "Remove"));
          btnRemHdr.type = "button";
          btnRemHdr.disabled = Boolean(disabled);
          btnRemHdr.setAttribute("data-rt-webhook-header-remove", i + ":" + j);
          btnRemHdr.addEventListener("click", () => {
            const next = cloneValue(getWorkingWebhooks());
            next[i].headers.splice(j, 1);
            updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
          });
          hRow.appendChild(btnRemHdr);
          hdrList.appendChild(hRow);
        }
        if (headers.length > 0) {
          card.appendChild(hdrList);
        }

        const timingGrid = makeEl("div", "rt-editor-grid-3");

        const tCell = makeEl("div", "rt-editor-cell");
        const tId = "rt-wh-" + i + "-timeout";
        const tLbl = makeEl("label", "rt-editor-sublabel", t("rt.ui.webhookTimeout", null, "Timeout"));
        tLbl.setAttribute("for", tId);
        const tIn = document.createElement("input");
        tIn.type = "text";
        tIn.id = tId;
        tIn.autocomplete = "off";
        tIn.spellcheck = false;
        tIn.placeholder = "10s";
        tIn.value = String(row.timeout ?? "");
        tIn.disabled = Boolean(disabled);
        tIn.setAttribute("dir", "ltr");
        tIn.setAttribute("data-rt-webhook-timeout", String(i));
        tIn.addEventListener("input", () => {
          const next = cloneValue(getWorkingWebhooks());
          next[i].timeout = tIn.value;
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.INPLACE);
        });
        tCell.append(tLbl, tIn);

        const rCell = makeEl("div", "rt-editor-cell");
        const rId = "rt-wh-" + i + "-retries";
        const rLbl = makeEl("label", "rt-editor-sublabel", t("rt.ui.webhookMaxRetries", null, "Max Retries (0-100)"));
        rLbl.setAttribute("for", rId);
        const rIn = document.createElement("input");
        rIn.type = "number";
        rIn.inputMode = "numeric";
        rIn.step = "1";
        rIn.min = "0";
        rIn.max = "100";
        rIn.id = rId;
        rIn.placeholder = t("rt.ui.webhookMaxRetriesPlaceholder", null, "Default (3)");
        rIn.value = String(row.max_retries ?? "");
        rIn.disabled = Boolean(disabled);
        rIn.setAttribute("data-rt-webhook-max-retries", String(i));
        rIn.addEventListener("input", () => {
          const next = cloneValue(getWorkingWebhooks());
          next[i].max_retries = rIn.value;
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.INPLACE);
        });
        rCell.append(rLbl, rIn);

        const wCell = makeEl("div", "rt-editor-cell");
        const wId = "rt-wh-" + i + "-wait";
        const wLbl = makeEl("label", "rt-editor-sublabel", t("rt.ui.webhookRetryBaseWait", null, "Retry Base Wait"));
        wLbl.setAttribute("for", wId);
        const wIn = document.createElement("input");
        wIn.type = "text";
        wIn.id = wId;
        wIn.autocomplete = "off";
        wIn.spellcheck = false;
        wIn.placeholder = "500ms";
        wIn.value = String(row.retry_base_wait ?? "");
        wIn.disabled = Boolean(disabled);
        wIn.setAttribute("dir", "ltr");
        wIn.setAttribute("data-rt-webhook-retry-base-wait", String(i));
        wIn.addEventListener("input", () => {
          const next = cloneValue(getWorkingWebhooks());
          next[i].retry_base_wait = wIn.value;
          updateWebhooks(next, WEBHOOK_UPDATE_MODE.INPLACE);
        });
        wCell.append(wLbl, wIn);

        timingGrid.append(tCell, rCell, wCell);
        card.appendChild(timingGrid);
        wrap.appendChild(card);
      }

      const footer = makeEl("div", "rt-editor-footer");
      const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.addWebhook", null, "Add Webhook"));
      btnAdd.type = "button";
      btnAdd.disabled = Boolean(disabled);
      btnAdd.setAttribute("data-rt-webhook-add", "");
      btnAdd.addEventListener("click", () => {
        const next = cloneValue(getWorkingWebhooks());
        next.push({
          url: "",
          origUrl: "",
          origHasSecret: false,
          secret: "",
          secretMode: "plain",
          headers: [],
          events: [],
          timeout: "10s",
          max_retries: "",
          retry_base_wait: "500ms",
        });
        updateWebhooks(next, WEBHOOK_UPDATE_MODE.RERENDER);
      });
      footer.appendChild(btnAdd);
      wrap.appendChild(footer);
      return wrap;
    }

    function getWorkingWatchDirs() {
      const cur = getMergedValue("automation.watch.dirs");
      return Array.isArray(cur) ? cur : [];
    }

    function updateWatchDirs(nextRows, rerender) {
      const field = FIELD_BY_KEY.get("automation.watch.dirs");
      if (!field || !rt.snapshot || rt.mutating) return;
      handleFieldEdit(field, nextRows);
      if (rerender) requestRender();
    }

    function buildWatchDirsEditor(field, disabled) {
      const rows = getWorkingWatchDirs();
      const wrap = makeEl("div", "rt-editor-list");
      wrap.setAttribute("data-rt-editor", "watch-dirs");

      if (rows.length === 0) {
        wrap.appendChild(makeEl("div", "rt-editor-empty", t("rt.ui.watchDirsEmpty", null, "No watch directories configured.")));
      }

      for (let i = 0; i < rows.length; i++) {
        const row = rows[i] || {};
        const card = makeEl("div", "rt-editor-row");
        card.setAttribute("data-rt-watch-dir-row", String(i));

        const head = makeEl("div", "rt-editor-row-head");
        head.appendChild(makeEl("span", "rt-editor-row-title", t("rt.ui.watchDirRowTitle", { index: i + 1 }, "Watch Directory #" + (i + 1))));
        const acts = makeEl("div", "rt-editor-row-actions");

        const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.moveUp", null, "Up"));
        btnUp.type = "button";
        btnUp.disabled = Boolean(disabled) || i === 0;
        btnUp.setAttribute("data-rt-watch-dir-up", String(i));
        btnUp.addEventListener("click", () => {
          const next = cloneValue(getWorkingWatchDirs());
          if (i <= 0 || i >= next.length) return;
          const tmp = next[i - 1];
          next[i - 1] = next[i];
          next[i] = tmp;
          updateWatchDirs(next, true);
        });

        const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("rt.ui.moveDown", null, "Down"));
        btnDown.type = "button";
        btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
        btnDown.setAttribute("data-rt-watch-dir-down", String(i));
        btnDown.addEventListener("click", () => {
          const next = cloneValue(getWorkingWatchDirs());
          if (i < 0 || i >= next.length - 1) return;
          const tmp = next[i + 1];
          next[i + 1] = next[i];
          next[i] = tmp;
          updateWatchDirs(next, true);
        });

        const btnDel = makeEl("button", "btn btn-danger btn-xs", t("rt.ui.remove", null, "Remove"));
        btnDel.type = "button";
        btnDel.disabled = Boolean(disabled);
        btnDel.setAttribute("data-rt-watch-dir-remove", String(i));
        btnDel.addEventListener("click", () => {
          const next = cloneValue(getWorkingWatchDirs());
          next.splice(i, 1);
          updateWatchDirs(next, true);
        });

        acts.append(btnUp, btnDown, btnDel);
        head.appendChild(acts);
        card.appendChild(head);

        function makeTextCell(prop, labelKey, labelFallback, placeholder, ltr) {
          const cell = makeEl("div", "rt-editor-cell");
          const id = "rt-wd-" + i + "-" + prop;
          const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
          lbl.setAttribute("for", id);
          const inp = document.createElement("input");
          inp.type = "text";
          inp.id = id;
          inp.autocomplete = "off";
          inp.spellcheck = false;
          if (placeholder) inp.placeholder = placeholder;
          if (ltr) inp.setAttribute("dir", "ltr");
          inp.value = String(row[prop] ?? "");
          inp.disabled = Boolean(disabled);
          inp.setAttribute("data-rt-watch-dir-" + prop.replace(/_/g, "-"), String(i));
          inp.addEventListener("input", () => {
            const next = cloneValue(getWorkingWatchDirs());
            next[i][prop] = inp.value;
            updateWatchDirs(next, false);
          });
          cell.append(lbl, inp);
          return cell;
        }

        function makeSelectCell(prop, labelKey, labelFallback, options) {
          const cell = makeEl("div", "rt-editor-cell");
          const id = "rt-wd-" + i + "-" + prop;
          const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
          lbl.setAttribute("for", id);
          const sel = document.createElement("select");
          sel.className = "select-control";
          sel.id = id;
          sel.disabled = Boolean(disabled);
          sel.setAttribute("data-rt-watch-dir-" + prop.replace(/_/g, "-"), String(i));
          for (const optVal of options) {
            const opt = document.createElement("option");
            opt.value = optVal;
            opt.textContent = optVal;
            if (String(row[prop] || "rename") === optVal) opt.selected = true;
            sel.appendChild(opt);
          }
          sel.addEventListener("change", () => {
            const next = cloneValue(getWorkingWatchDirs());
            next[i][prop] = sel.value;
            updateWatchDirs(next, false);
          });
          cell.append(lbl, sel);
          return cell;
        }

        const primaryGrid = makeEl("div", "rt-editor-grid-3");
        primaryGrid.append(
          makeTextCell("id", i18nKey("rt.ui.watchDirId"), "ID", "main", true),
          makeTextCell("path", i18nKey("rt.ui.watchDirPath"), "Directory Path", "/watch/torrents", true),
          makeTextCell("save_dir", i18nKey("rt.ui.watchDirSaveDir"), "Save Directory (optional)", "/downloads", true)
        );
        card.appendChild(primaryGrid);

        const metaGrid = makeEl("div", "rt-editor-grid-3");
        metaGrid.append(
          makeTextCell("category", i18nKey("rt.ui.watchDirCategory"), "Category (optional)", "anime", false),
          makeTextCell("tags", i18nKey("rt.ui.watchDirTags"), "Tags (comma-separated)", "pt, 1080p", false),
          makeTextCell("patterns", i18nKey("rt.ui.watchDirPatterns"), "File Extensions", ".torrent, .magnet, .urls, .txt", true)
        );
        card.appendChild(metaGrid);

        const policyGrid = makeEl("div", "rt-editor-grid-3");
        policyGrid.append(
          makeSelectCell("on_success", i18nKey("rt.ui.watchDirOnSuccess"), "On Success", WATCH_ON_SUCCESS_OPTIONS),
          makeSelectCell("on_error", i18nKey("rt.ui.watchDirOnError"), "On Error", WATCH_ON_ERROR_OPTIONS)
        );
        card.appendChild(policyGrid);

        const flagsGrid = makeEl("div", "rt-days-grid");
        const flagDefs = [
          { prop: "enabled", labelKey: "rt.ui.watchDirEnabled", label: "Enabled" },
          { prop: "recursive", labelKey: "rt.ui.watchDirRecursive", label: "Recursive" },
          { prop: "map_subdirs_to_category", labelKey: "rt.ui.watchDirMapSubdirs", label: "Map Subdirs to Category" },
          { prop: "auto_create_category", labelKey: "rt.ui.watchDirAutoCreateCat", label: "Auto-Create Category" },
          { prop: "paused", labelKey: "rt.ui.watchDirPaused", label: "Add Paused" },
        ];
        for (const fd of flagDefs) {
          const lbl = makeEl("label", "checkbox-label rt-day-chip");
          const cb = document.createElement("input");
          cb.type = "checkbox";
          cb.checked = fd.prop === "enabled" ? row.enabled !== false : Boolean(row[fd.prop]);
          cb.disabled = Boolean(disabled);
          cb.setAttribute("data-rt-watch-dir-" + fd.prop.replace(/_/g, "-"), String(i));
          cb.addEventListener("change", () => {
            const next = cloneValue(getWorkingWatchDirs());
            next[i][fd.prop] = Boolean(cb.checked);
            updateWatchDirs(next, false);
          });
          lbl.append(cb, makeEl("span", "", t(fd.labelKey, null, fd.label)));
          flagsGrid.appendChild(lbl);
        }
        card.appendChild(flagsGrid);
        wrap.appendChild(card);
      }

      const footer = makeEl("div", "rt-editor-footer");
      const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.addWatchDir", null, "Add Watch Directory"));
      btnAdd.type = "button";
      btnAdd.disabled = Boolean(disabled);
      btnAdd.setAttribute("data-rt-watch-dir-add", "");
      btnAdd.addEventListener("click", () => {
        const next = cloneValue(getWorkingWatchDirs());
        next.push({
          id: "watch-" + (next.length + 1),
          path: "",
          enabled: true,
          recursive: false,
          map_subdirs_to_category: false,
          auto_create_category: false,
          category: "",
          tags: "",
          save_dir: "",
          paused: false,
          on_success: "rename",
          on_error: "rename",
          patterns: DEFAULT_WATCH_DIR_PATTERNS.join(", "),
        });
        updateWatchDirs(next, true);
      });
      footer.appendChild(btnAdd);
      wrap.appendChild(footer);
      return wrap;
    }

    function buildControl(field, currentVal, inputId, disabled) {
      let input;
      if (field.type === "bool") {
        input = document.createElement("select");
        input.className = "select-control";
        const trueOpt = document.createElement("option");
        trueOpt.value = "true";
        trueOpt.textContent = t("opt.boolTrue", null, "Enabled (true)");
        const falseOpt = document.createElement("option");
        falseOpt.value = "false";
        falseOpt.textContent = t("opt.boolFalse", null, "Disabled (false)");
        input.append(trueOpt, falseOpt);
        input.value = currentVal === true ? "true" : "false";
        input.addEventListener("change", () => handleFieldEdit(field, input.value === "true"));
      } else if (field.type === "enum") {
        input = document.createElement("select");
        input.className = "select-control";
        for (const optVal of field.options) {
          const opt = document.createElement("option");
          opt.value = optVal;
          opt.textContent = optVal;
          if (String(currentVal) === optVal) opt.selected = true;
          input.appendChild(opt);
        }
        input.addEventListener("change", () => handleFieldEdit(field, input.value));
      } else if (field.type === "int") {
        input = document.createElement("input");
        input.type = "number";
        input.inputMode = "numeric";
        input.step = "1";
        if (typeof field.min === "number") input.min = String(field.min);
        if (typeof field.max === "number") input.max = String(field.max);
        if (field.placeholder) input.placeholder = field.placeholder;
        input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
        input.addEventListener("input", () => handleFieldEdit(field, input.value));
      } else if (field.type === "float") {
        input = document.createElement("input");
        input.type = "number";
        input.inputMode = "decimal";
        input.step = typeof field.step === "string" ? field.step : "any";
        if (typeof field.min === "number") input.min = String(field.min);
        if (typeof field.max === "number") input.max = String(field.max);
        if (field.placeholder) input.placeholder = field.placeholder;
        input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
        input.addEventListener("input", () => {
          if (input.validity && input.validity.badInput) {
            badInputKeys.add(field.key);
          } else {
            badInputKeys.delete(field.key);
          }
          handleFieldEdit(field, input.value);
        });
      } else if (field.type === "string_list") {
        input = document.createElement("textarea");
        input.rows = 4;
        input.spellcheck = false;
        if (field.placeholder) input.placeholder = field.placeholder;
        input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
        input.addEventListener("input", () => handleFieldEdit(field, input.value));
      } else {
        input = document.createElement("input");
        input.type = "text";
        input.autocomplete = "off";
        input.spellcheck = false;
        if (field.placeholder) input.placeholder = field.placeholder;
        input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
        input.addEventListener("input", () => handleFieldEdit(field, input.value));
      }
      input.id = inputId;
      input.disabled = Boolean(disabled);
      input.setAttribute("data-rt-input", field.key);
      return input;
    }

    function buildFieldCard(field) {
      const s1Locked = isS1Locked(field.key);
      const envLocked = isEnvCliLocked(field.key);
      const disabled = s1Locked || envLocked || rt.mutating;
      const isDirty = rt.draftByKey.has(field.key);
      const hasConflict = rt.conflictKeys.has(field.key);
      const errText = renderErrDesc(rt.fieldErrorByKey.get(field.key));
      const currentVal = getMergedValue(field.key);
      const inputId = "rt-field-" + field.key;

      const card = makeEl(
        "div",
        "opt-card rt-field" + (isDirty ? " is-dirty" : "") + (errText ? " is-invalid" : "") + (hasConflict ? " is-conflict" : "")
      );
      card.setAttribute("data-rt-key", field.key);

      const head = makeEl("div", "opt-card-head");
      const titleGroup = makeEl("div", "opt-card-title-group");
      const isRedactedType = field.type === "secret" || field.type === "proxy_url";
      const isComplexType = field.type === "windows_list" || field.type === "webhooks_list" || field.type === "watch_dirs_list";
      const secretIntent = isRedactedType ? (rt.secretIntentByKey.get(field.key) || "") : "";
      const hasRenderedInput =
        !isComplexType &&
        (!isRedactedType || !(isRedactedForField(field, getServerDraftValue(field.key)) && secretIntent !== SECRET_INTENT.REPLACE));
      const labelEl = hasRenderedInput
        ? makeEl("label", "opt-label", t(field.labelKey, null, field.label))
        : makeEl("span", "opt-label", t(field.labelKey, null, field.label));
      if (hasRenderedInput) {
        labelEl.setAttribute("for", inputId);
      }
      titleGroup.append(labelEl, makeEl("code", "opt-key-code", field.key));

      const badges = makeEl("div", "opt-card-badges");
      badges.appendChild(makeSourceBadge(field.key));

      if (rt.snapshot && rt.snapshot.pending_fields.includes(field.key)) {
        const pendingBadge = makeEl("span", "badge badge-info", t("rt.ui.pendingBadge", null, "Pending Idle"));
        pendingBadge.setAttribute("data-rt-pending", field.key);
        badges.appendChild(pendingBadge);
      }

      const dirtyBadge = makeEl("span", "badge badge-active" + (isDirty ? "" : " hidden"), t("rt.ui.modifiedBadge", null, "Modified"));
      badges.appendChild(dirtyBadge);

      const undoBtn = makeEl("button", "btn btn-ghost btn-xs" + (isDirty ? "" : " hidden"), t("rt.ui.undoField", null, "Undo"));
      undoBtn.type = "button";
      undoBtn.disabled = rt.mutating;
      undoBtn.setAttribute("data-rt-undo", field.key);
      undoBtn.addEventListener("click", () => undoFieldDraft(field.key));
      badges.appendChild(undoBtn);

      if (isOverridden(field.key) && !s1Locked) {
        const resetBtn = makeEl("button", "btn btn-secondary btn-xs", t("rt.ui.resetField", null, "Reset"));
        resetBtn.type = "button";
        resetBtn.disabled = rt.mutating;
        resetBtn.setAttribute("data-rt-reset", field.key);
        resetBtn.addEventListener("click", () => resetKeys([field.key]));
        badges.appendChild(resetBtn);
      }

      head.append(titleGroup, badges);
      card.appendChild(head);

      const controlWrap = makeEl("div", "opt-control-wrap");
      let input = null;
      if (isRedactedType) {
        const built = buildSecretControl(field, inputId, disabled, errText);
        input = built.input;
        controlWrap.appendChild(built.element);
      } else if (field.type === "windows_list") {
        controlWrap.appendChild(buildWindowsEditor(field, disabled));
      } else if (field.type === "webhooks_list") {
        controlWrap.appendChild(buildWebhooksEditor(field, disabled));
      } else if (field.type === "watch_dirs_list") {
        controlWrap.appendChild(buildWatchDirsEditor(field, disabled));
      } else {
        input = buildControl(field, currentVal, inputId, disabled);
        if (errText) input.classList.add("field-invalid");
        controlWrap.appendChild(input);
      }

      let bytesHint = null;
      if (field.type === "bytesize") {
        const hintStr = formatBytesHint(field, currentVal);
        bytesHint = makeEl("div", "rt-field-meta" + (hintStr ? "" : " hidden"), hintStr);
        controlWrap.appendChild(bytesHint);
      }
      let implicitHint = null;
      if (field.key === "webui.dir") {
        implicitHint = makeEl(
          "div",
          "rt-implicit-hint" + (shouldShowWebUIImplicitHint() ? "" : " hidden"),
          t(
            "rt.ui.webuiDirImplicitEnable",
            null,
            "Note: setting a non-empty WebUI directory implicitly enables webui.enabled unless you explicitly set it to disabled."
          )
        );
        controlWrap.appendChild(implicitHint);
      }
      card.appendChild(controlWrap);

      let conflictEl = null;
      if (hasConflict) {
        const serverPreview = formatValuePreview(field, getServerDraftValue(field.key));
        const conflictBox = makeEl("div", "rt-conflict-banner");
        conflictEl = conflictBox;
        conflictBox.setAttribute("role", "alert");
        conflictBox.appendChild(
          makeEl(
            "span",
            "",
            t(
              "rt.ui.conflictField",
              { value: serverPreview },
              "Changed on the daemon to " + serverPreview + " since you started editing."
            )
          )
        );
        const cActions = makeEl("div", "rt-conflict-actions");
        const btnKeep = makeEl("button", "btn btn-secondary btn-xs", t("rt.ui.conflictKeepMine", null, "Keep mine"));
        btnKeep.type = "button";
        btnKeep.disabled = rt.mutating;
        btnKeep.setAttribute("data-rt-conflict-keep", field.key);
        btnKeep.addEventListener("click", () => resolveConflictKeepMine(field.key));
        const btnServer = makeEl("button", "btn btn-secondary btn-xs", t("rt.ui.conflictUseServer", null, "Use server"));
        btnServer.type = "button";
        btnServer.disabled = rt.mutating;
        btnServer.setAttribute("data-rt-conflict-use-server", field.key);
        btnServer.addEventListener("click", () => resolveConflictUseServer(field.key));
        cActions.append(btnKeep, btnServer);
        conflictBox.appendChild(cActions);
        card.appendChild(conflictBox);
      }

      card.appendChild(makeEl("div", "opt-hint", t(field.descKey, null, field.desc)));

      if (s1Locked) {
        card.appendChild(
          makeEl(
            "div",
            "rt-lock-hint",
            t(
              "rt.ui.lockPrivileged",
              null,
              "Protected field: set server.rpc_secret in your YAML config and click Reload, or set it via env/CLI and restart."
            )
          )
        );
      } else if (envLocked) {
        card.appendChild(
          makeEl(
            "div",
            "rt-lock-hint",
            t(
              "rt.ui.lockEnvCli",
              null,
              "Locked by an environment variable or CLI flag. Enable Temporary override above to edit it for this run only."
            )
          )
        );
      }

      const errorEl = makeEl("div", "opt-error" + (errText ? "" : " hidden"), errText);
      errorEl.setAttribute("role", "alert");
      card.appendChild(errorEl);

      fieldHandles.set(field.key, { card, input, dirtyBadge, undoBtn, errorEl, bytesHint, implicitHint, conflictEl });
      return card;
    }

    function buildToolbar() {
      const snap = rt.snapshot;
      const caps = getCapabilities();
      const bar = makeEl("div", "rt-toolbar");
      const info = makeEl("div", "rt-toolbar-info");
      if (snap) {
        const fileText = snap.config_file
          ? t("rt.ui.configFile", { path: snap.config_file }, "Config file: " + snap.config_file)
          : t("rt.ui.noConfigFile", null, "No config file in use");
        const fileEl = makeEl("span", "rt-toolbar-file", fileText);
        fileEl.setAttribute("dir", "auto");
        info.appendChild(fileEl);
      }

      const actions = makeEl("div", "rt-toolbar-actions");

      if (snap) {
        const tempLabel = makeEl("label", "checkbox-label rt-toolbar-toggle");
        const tempCheck = document.createElement("input");
        tempCheck.type = "checkbox";
        tempCheck.id = "rt-temporary-toggle";
        tempCheck.checked = rt.temporaryMode;
        tempCheck.disabled = rt.mutating;
        tempCheck.setAttribute("data-rt-action", "temporary");
        tempCheck.addEventListener("change", () => handleTemporaryToggle(tempCheck));
        tempLabel.append(tempCheck, makeEl("span", "", t("rt.ui.temporaryOverride", null, "Temporary override")));
        actions.appendChild(tempLabel);
      }

      if (caps.hasConfigReload) {
        if (snap) {
          const forceLabel = makeEl("label", "checkbox-label rt-toolbar-toggle");
          const forceCheck = document.createElement("input");
          forceCheck.type = "checkbox";
          forceCheck.id = "rt-force-reload-toggle";
          forceCheck.checked = rt.forceReload;
          forceCheck.disabled = rt.mutating || rt.status === RT_STATUS.LOADING;
          forceCheck.setAttribute("data-rt-action", "force-reload");
          forceCheck.addEventListener("change", () => {
            rt.forceReload = Boolean(forceCheck.checked);
          });
          forceLabel.append(forceCheck, makeEl("span", "", t("rt.ui.forceReload", null, "Force clear temporary overrides")));
          actions.appendChild(forceLabel);
        }
        const btnReload = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.reload", null, "Reload from Config File"));
        btnReload.type = "button";
        btnReload.disabled = rt.mutating || rt.status === RT_STATUS.LOADING;
        btnReload.setAttribute("data-rt-action", "reload");
        btnReload.addEventListener("click", () => reloadFromConfigFile());
        actions.appendChild(btnReload);
      }

      const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.refresh", null, "Refresh"));
      btnRefresh.type = "button";
      btnRefresh.disabled = rt.mutating || rt.status === RT_STATUS.LOADING;
      btnRefresh.setAttribute("data-rt-action", "refresh");
      btnRefresh.addEventListener("click", () => ensureLoaded(true));
      actions.appendChild(btnRefresh);

      bar.append(info, actions);
      return bar;
    }

    function buildErrorBanner(desc) {
      const banner = makeEl("div", "settings-notice settings-notice--warn rt-error-banner");
      banner.setAttribute("role", "alert");
      banner.appendChild(makeEl("strong", "", t(desc.titleKey, null, desc.fallback)));
      if (desc.detail) {
        banner.appendChild(makeEl("div", "rt-error-detail", desc.detail));
      }
      if (desc.retry409 && rt.pending409Patch) {
        const row = makeEl("div", "rt-error-actions");
        const btnRetry = makeEl("button", "btn btn-primary btn-sm", t("rt.ui.retry409", null, "Retry as temporary override"));
        btnRetry.type = "button";
        btnRetry.disabled = rt.mutating;
        btnRetry.setAttribute("data-rt-action", "retry-409");
        btnRetry.addEventListener("click", () => retryPending409());
        row.appendChild(btnRetry);
        banner.appendChild(row);
      }
      return banner;
    }

    function buildNotice(text) {
      return makeEl("div", "settings-notice settings-notice--info", text);
    }

    function renderSection(id) {
      fieldHandles.clear();
      activeErrorBannerEl = null;
      const section = SECTION_BY_ID.get(id);
      const sec = makeEl("section", "settings-section rt-section");
      if (!section) return sec;
      sec.setAttribute("data-rt-section", section.id);

      const head = makeEl("div", "settings-section-head");
      const titleWrap = makeEl("div", "");
      titleWrap.appendChild(makeEl("h3", "settings-section-title", t(section.titleKey, null, section.title)));
      titleWrap.appendChild(makeEl("p", "settings-section-desc", t(section.descKey, null, section.desc)));
      head.appendChild(titleWrap);

      const capState = capabilityState();
      if (isAvailable() && rt.snapshot) {
        const resettableKeys = section.fields
          .map((f) => f.key)
          .filter((k) => isOverridden(k) && !isS1Locked(k));
        const headActions = makeEl("div", "settings-section-actions");
        const btnResetSec = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.resetSection", null, "Reset Section"));
        btnResetSec.type = "button";
        btnResetSec.disabled = rt.mutating || resettableKeys.length === 0;
        btnResetSec.setAttribute("data-rt-reset-section", section.id);
        btnResetSec.addEventListener("click", () => resetKeys(resettableKeys));
        headActions.appendChild(btnResetSec);
        head.appendChild(headActions);
      }
      sec.appendChild(head);

      function appendPostMutationBanners() {
        if (rt.urlBanner) {
          const urlEl = makeEl(
            "div",
            "rt-url-hint",
            rt.urlBanner.url
              ? t("rt.ui.listenerMovedUrl", { url: rt.urlBanner.url }, "Listener updated. New address: " + rt.urlBanner.url)
              : t("rt.ui.listenerMovedReload", null, "Listener changed per config file. Reconnect using the configured address.")
          );
          urlEl.setAttribute("role", "status");
          sec.appendChild(urlEl);
        }
        if (rt.bannerNotice) {
          const noticeEl = makeEl("div", "settings-notice settings-notice--warn", renderErrDesc(rt.bannerNotice));
          noticeEl.setAttribute("role", "status");
          sec.appendChild(noticeEl);
        }
      }

      if (capState === CAP_STATE.API_OFF || rt.status === RT_STATUS.DISABLED) {
        appendPostMutationBanners();
        sec.appendChild(
          buildNotice(
            t(
              "rt.ui.apiV2Disabled",
              null,
              "Daemon configuration requires Native API v2 (/api/v2/config), which is disabled on this daemon."
            )
          )
        );
        return sec;
      }
      if (capState === CAP_STATE.AUTH) {
        sec.appendChild(
          buildNotice(t("rt.ui.authRequired", null, "Enter the RPC secret in the top bar to load daemon configuration."))
        );
        return sec;
      }
      if (capState === CAP_STATE.ABSENT || rt.status === RT_STATUS.NOT_IMPLEMENTED) {
        sec.appendChild(
          buildNotice(t("rt.ui.notConfigured", null, "This daemon does not expose the runtime configuration API (/api/v2/config)."))
        );
        return sec;
      }

      sec.appendChild(buildToolbar());
      appendPostMutationBanners();

      if (rt.bannerError) {
        activeErrorBannerEl = buildErrorBanner(rt.bannerError);
        sec.appendChild(activeErrorBannerEl);
      }

      const snap = rt.snapshot;
      if (!snap) {
        if (rt.status === RT_STATUS.LOADING || rt.status === RT_STATUS.IDLE) {
          sec.appendChild(makeEl("div", "settings-loading", t("rt.ui.loading", null, "Loading daemon configuration...")));
        }
        return sec;
      }

      if (section.tier1) {
        const t1 = makeEl(
          "div",
          "rt-tier1-banner",
          t("rt.ui.tier1Banner", null, "Tier 1 (in-memory only): changes here apply to the runtime layer and revert to YAML/env/CLI on restart.")
        );
        sec.appendChild(t1);
      }

      if (section.id === "rt-server" && snap.bound_addr) {
        const bound = makeEl("div", "rt-bound-addr");
        bound.appendChild(makeEl("span", "", t("rt.ui.boundAddrLabel", null, "Currently bound address:")));
        const code = makeEl("code", "opt-key-code", snap.bound_addr);
        code.setAttribute("dir", "ltr");
        bound.appendChild(code);
        sec.appendChild(bound);
      }

      if (snap.pending_fields.length > 0) {
        const pending = makeEl(
          "div",
          "rt-pending-banner",
          t(
            "rt.ui.pending",
            { keys: snap.pending_fields.join(", ") },
            "Pending idle before applying: " + snap.pending_fields.join(", ")
          )
        );
        pending.setAttribute("role", "status");
        sec.appendChild(pending);
      }

      if (section.id === "rt-proxy") {
        const linkBar = makeEl("div", "rt-section-link-bar");
        linkBar.appendChild(
          makeEl(
            "span",
            "rt-section-link-text",
            t("rt.ui.proxyRulesHint", null, "Need per-host, domain, or CIDR routing? Manage dynamic rules in Proxy Routing Rules.")
          )
        );
        const btnRules = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.openProxyRules", null, "Open Proxy Routing Rules"));
        btnRules.type = "button";
        btnRules.setAttribute("data-rt-action", "open-proxy-rules");
        btnRules.addEventListener("click", () => {
          if (host && typeof host.navigateSection === "function") {
            host.navigateSection("proxy-rules");
          }
        });
        linkBar.appendChild(btnRules);
        sec.appendChild(linkBar);
      }

      if (section.id === "rt-bt-anti-leech") {
        const linkBar = makeEl("div", "rt-section-link-bar");
        linkBar.appendChild(
          makeEl(
            "span",
            "rt-section-link-text",
            t("rt.ui.btBansHint", null, "Inspect active dynamic bans, add temporary manual bans, or unban peers in BT Anti-Leech Bans.")
          )
        );
        const btnBans = makeEl("button", "btn btn-secondary btn-sm", t("rt.ui.openBtBans", null, "Open BT Anti-Leech Bans"));
        btnBans.type = "button";
        btnBans.setAttribute("data-rt-action", "open-bt-bans");
        btnBans.addEventListener("click", () => {
          if (host && typeof host.navigateSection === "function") {
            host.navigateSection("bt-bans");
          }
        });
        linkBar.appendChild(btnBans);
        sec.appendChild(linkBar);
      }

      if (Array.isArray(section.subgroups) && section.subgroups.length > 0) {
        for (const sg of section.subgroups) {
          const sub = makeEl("div", "rt-subcard");
          sub.setAttribute("data-rt-subgroup", sg.id);
          sub.appendChild(makeEl("h4", "rt-subcard-title", t(sg.titleKey, null, sg.title)));
          const list = makeEl("div", "opt-list");
          for (const field of section.fields) {
            if (field.subgroup === sg.id) {
              list.appendChild(buildFieldCard(field));
            }
          }
          sub.appendChild(list);
          sec.appendChild(sub);
        }
      } else {
        const list = makeEl("div", "opt-list");
        for (const field of section.fields) {
          list.appendChild(buildFieldCard(field));
        }
        sec.appendChild(list);
      }
      return sec;
    }

    function renderSaveBar(container) {
      if (!container) return false;
      container.replaceChildren();
      container.setAttribute("aria-label", t("rt.ui.saveBarAria", null, "Unsaved daemon configuration changes"));
      const activeSec = host && typeof host.getActiveSection === "function" ? host.getActiveSection() : "";
      if (!isAvailable() || rt.draftByKey.size === 0 || !isSectionId(activeSec)) {
        container.classList.remove("is-temporary");
        return false;
      }
      container.classList.toggle("is-temporary", rt.temporaryMode);

      const info = makeEl("div", "rt-save-bar-info");
      const count = rt.draftByKey.size;
      const topLine = makeEl("div", "rt-save-bar-summary");
      topLine.appendChild(
        makeEl("span", "rt-save-bar-count", t("rt.ui.dirtyCount", { count }, count + " unsaved change(s)"))
      );
      const keys = Array.from(rt.draftByKey.keys()).sort();
      const keysWrap = makeEl("div", "rt-save-bar-keys");
      const maxShown = 6;
      for (let i = 0; i < Math.min(keys.length, maxShown); i++) {
        keysWrap.appendChild(makeEl("span", "rt-save-bar-key-chip", keys[i]));
      }
      if (keys.length > maxShown) {
        keysWrap.appendChild(makeEl("span", "rt-save-bar-key-chip", "+" + (keys.length - maxShown)));
      }
      topLine.appendChild(keysWrap);
      info.appendChild(topLine);

      if (rt.temporaryMode && rt.snapshot) {
        const tier2Keys = keys.filter((k) => !rt.snapshot.tier1_fields.includes(k));
        if (tier2Keys.length > 0) {
          info.appendChild(
            makeEl(
              "div",
              "rt-save-bar-temp-note",
              t(
                "rt.ui.saveBarTempNote",
                { keys: tier2Keys.join(", ") },
                "Temporary override enabled — these Tier 2 settings will only apply until restart: " + tier2Keys.join(", ")
              )
            )
          );
        }
      }

      if (rt.conflictKeys.size > 0) {
        info.appendChild(
          makeEl(
            "div",
            "rt-save-bar-conflicts",
            t(
              "rt.ui.conflictCount",
              { count: rt.conflictKeys.size },
              rt.conflictKeys.size + " conflict(s) must be resolved before saving."
            )
          )
        );
      }

      const actions = makeEl("div", "rt-save-bar-actions");
      const btnDiscard = makeEl("button", "btn btn-secondary", t("rt.ui.discard", null, "Discard"));
      btnDiscard.type = "button";
      btnDiscard.disabled = rt.mutating;
      btnDiscard.setAttribute("data-rt-action", "discard");
      btnDiscard.addEventListener("click", () => discardAllDrafts());

      const btnSave = makeEl(
        "button",
        "btn btn-primary",
        rt.mutating
          ? t("rt.ui.saving", null, "Saving...")
          : rt.temporaryMode
            ? t("rt.ui.saveTemporary", null, "Save Temporarily")
            : t("rt.ui.save", null, "Save Changes")
      );
      btnSave.type = "button";
      btnSave.disabled = rt.mutating || rt.conflictKeys.size > 0;
      btnSave.setAttribute("data-rt-action", "save");
      btnSave.addEventListener("click", () => saveDrafts());

      actions.append(btnDiscard, btnSave);
      container.append(info, actions);
      return true;
    }

    function getReadOnlyInfo(key) {
      if (!isAvailable() || !rt.snapshot || typeof key !== "string") return null;
      const val = readConfigValue(rt.snapshot.config, key);
      if (val === undefined) return null;
      const src = sourceOf(key);
      const meta = SOURCE_META[src];
      return {
        value: val,
        source: src,
        sourceLabelKey: meta.labelKey,
        sourceLabel: meta.label,
        sourceCls: meta.cls,
      };
    }

    const initCaps = getCapabilities();
    rt.capKey = computeCapKey();
    rt.hadRuntimeConfig = Boolean(initCaps.apiV2 && initCaps.hasRuntimeConfig);

    return Object.freeze({
      SECTIONS,
      isSectionId,
      renderSection,
      renderSaveBar,
      getDirtyCount,
      getReadOnlyInfo,
      ensureLoaded,
      onStateChange,
      onSessionReset,
      onAuthChanged,
    });
  }

  function validateFieldByKey(key, rawValue) {
    return validateFieldValue(FIELD_BY_KEY.get(key), rawValue, null);
  }

  globalThis.kakeraRuntimeConfig = Object.freeze({
    SECTIONS,
    isSectionId,
    create,
    validateFieldByKey,
    validateProxyUrl,
    validateCompatPathPrefix,
    validateCompatUsername,
    compatMountPathsOverlap,
    validateWatchDirs,
  });
})();
