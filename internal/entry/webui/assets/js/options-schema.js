(() => {
  "use strict";

  const KIB = 1024;
  const MIB = 1024 * 1024;
  const GIB = 1024 * 1024 * 1024;
  const MAX_STRING_BYTES = 4096;
  const MAX_PASSTHROUGH_KEY_LEN = 64;
  const MAX_SELECTABLE_FILE_INDEX = 1048576;
  const MAX_SELECTION_SPEC_LEN = 65536;

  function i18nKey(key) {
    return key;
  }

  const CHECKSUM_HEX_LENGTHS = Object.freeze({
    md5: 32,
    "sha-1": 40,
    sha1: 40,
    "sha-224": 56,
    sha224: 56,
    "sha-256": 64,
    sha256: 64,
    "sha-384": 96,
    sha384: 96,
    "sha-512": 128,
    sha512: 128,
  });

  const CATEGORIES = Object.freeze([
    Object.freeze({
      id: "files",
      labelKey: "opt.category.files",
      descKey: "opt.category.filesDesc",
      label: "Directories & Files",
      desc: "Output paths, file conflict handling, and resume behavior.",
    }),
    Object.freeze({
      id: "connections",
      labelKey: "opt.category.connections",
      descKey: "opt.category.connectionsDesc",
      label: "Concurrency & Segmentation",
      desc: "Concurrent download queue slots, per-server connections, and segment splitting.",
    }),
    Object.freeze({
      id: "speed",
      labelKey: "opt.category.speed",
      descKey: "opt.category.speedDesc",
      label: "Speed & Bandwidth",
      desc: "Global and per-task transfer rate limits and minimum speed thresholds.",
    }),
    Object.freeze({
      id: "network",
      labelKey: "opt.category.network",
      descKey: "opt.category.networkDesc",
      label: "HTTP, Proxy & TLS",
      desc: "User-Agent, referer, custom headers, proxy override, and TLS verification.",
    }),
    Object.freeze({
      id: "retries",
      labelKey: "opt.category.retries",
      descKey: "opt.category.retriesDesc",
      label: "Retries & Timeouts",
      desc: "Retry policy, backoff delay, and network timeouts.",
    }),
    Object.freeze({
      id: "bt",
      labelKey: "opt.category.bt",
      descKey: "opt.category.btDesc",
      label: "BitTorrent & Integrity",
      desc: "Sequential download mode, seeding goals, file selection, and checksum verification.",
    }),
  ]);

  const OPTIONS = Object.freeze([
    Object.freeze({
      key: "dir",
      v2Key: "dir",
      category: "files",
      scope: "G+T",
      type: "path",
      defaultValue: "",
      immutableWhenActive: true,
      labelKey: "opt.dir.label",
      descKey: "opt.dir.desc",
      label: "Download Directory",
      desc: "Canonical absolute directory path where downloaded files are stored. Cannot change while task is active.",
      placeholder: "/downloads",
    }),
    Object.freeze({
      key: "temp-dir",
      v2Key: "temp_dir",
      category: "files",
      scope: "G+T",
      type: "path",
      defaultValue: "",
      immutableWhenActive: true,
      labelKey: "opt.tempDir.label",
      descKey: "opt.tempDir.desc",
      label: "Temporary Directory",
      desc: "Optional absolute directory for in-progress partial files. Cannot change while task is active.",
      placeholder: "/tmp/kakera",
    }),
    Object.freeze({
      key: "out",
      v2Key: "out",
      category: "files",
      scope: "T",
      type: "relpath",
      defaultValue: "",
      immutableWhenActive: true,
      immutableAfterPartial: true,
      labelKey: "opt.out.label",
      descKey: "opt.out.desc",
      label: "Output Filename",
      desc: "Relative file path inside the target directory. Cannot change while active or after partial data exists.",
      placeholder: "archive.tar.gz",
    }),
    Object.freeze({
      key: "auto-file-renaming",
      v2Key: "auto_file_renaming",
      category: "files",
      scope: "G+T",
      type: "bool",
      defaultValue: "true",
      labelKey: "opt.autoFileRenaming.label",
      descKey: "opt.autoFileRenaming.desc",
      label: "Auto File Renaming",
      desc: "Automatically append a numeric suffix when a destination file already exists.",
    }),
    Object.freeze({
      key: "allow-overwrite",
      v2Key: "allow_overwrite",
      category: "files",
      scope: "G+T",
      type: "bool",
      defaultValue: "false",
      labelKey: "opt.allowOverwrite.label",
      descKey: "opt.allowOverwrite.desc",
      label: "Allow Overwrite",
      desc: "Restart and overwrite existing files if a control file is not present.",
    }),
    Object.freeze({
      key: "continue",
      v2Key: "continue",
      category: "files",
      scope: "G+T",
      type: "bool",
      defaultValue: "true",
      labelKey: "opt.continue.label",
      descKey: "opt.continue.desc",
      label: "Continue Partial Downloads",
      desc: "Resume partially downloaded files when supported by the server.",
    }),

    Object.freeze({
      key: "max-concurrent-downloads",
      v2Key: "max_concurrent_downloads",
      category: "connections",
      scope: "G",
      type: "int",
      defaultValue: "5",
      min: 1,
      max: 1000,
      labelKey: "opt.maxConcurrentDownloads.label",
      descKey: "opt.maxConcurrentDownloads.desc",
      label: "Max Concurrent Downloads",
      desc: "Maximum number of parallel downloads (1 to 1000). Increasing wakes queued tasks immediately.",
      placeholder: "5",
    }),
    Object.freeze({
      key: "max-connection-per-server",
      v2Key: "max_connection_per_server",
      category: "connections",
      scope: "G+T",
      type: "int",
      defaultValue: "16",
      min: 1,
      max: 256,
      labelKey: "opt.maxConnectionPerServer.label",
      descKey: "opt.maxConnectionPerServer.desc",
      label: "Max Connections Per Server",
      desc: "Maximum simultaneous connections to one server per download (1 to 256).",
      placeholder: "16",
    }),
    Object.freeze({
      key: "split",
      v2Key: "split",
      category: "connections",
      scope: "G+T",
      type: "int",
      defaultValue: "16",
      min: 1,
      max: 256,
      labelKey: "opt.split.label",
      descKey: "opt.split.desc",
      label: "Split Segments",
      desc: "Number of concurrent range segments per download (1 to 256).",
      placeholder: "16",
    }),
    Object.freeze({
      key: "min-split-size",
      v2Key: "min_split_size",
      category: "connections",
      scope: "G+T",
      type: "bytesize",
      defaultValue: "2M",
      minBytes: MIB,
      maxBytes: GIB,
      unit: "bytes",
      unitKey: i18nKey("opt.unit.bytes"),
      labelKey: "opt.minSplitSize.label",
      descKey: "opt.minSplitSize.desc",
      label: "Minimum Split Size",
      desc: "Minimum segment size before splitting (1M to 1G, e.g. 2M, 4M).",
      placeholder: "2M",
    }),

    Object.freeze({
      key: "max-overall-download-limit",
      v2Key: "max_overall_download_limit",
      category: "speed",
      scope: "G",
      type: "byterate",
      defaultValue: "0",
      minBytes: 0,
      unit: "bytes/s",
      unitKey: i18nKey("opt.unit.bytesPerSec"),
      labelKey: "opt.maxOverallDownloadLimit.label",
      descKey: "opt.maxOverallDownloadLimit.desc",
      label: "Max Overall Download Limit",
      desc: "Global download bandwidth cap across all tasks (0 = unlimited, e.g. 10M, 500K).",
      placeholder: "0",
    }),
    Object.freeze({
      key: "max-overall-upload-limit",
      v2Key: "max_overall_upload_limit",
      category: "speed",
      scope: "G",
      type: "byterate",
      defaultValue: "0",
      minBytes: 0,
      unit: "bytes/s",
      unitKey: i18nKey("opt.unit.bytesPerSec"),
      labelKey: "opt.maxOverallUploadLimit.label",
      descKey: "opt.maxOverallUploadLimit.desc",
      label: "Max Overall Upload Limit",
      desc: "Global BitTorrent upload bandwidth cap across public and private torrents (0 = unlimited).",
      placeholder: "0",
    }),
    Object.freeze({
      key: "max-download-limit",
      v2Key: "max_download_limit",
      category: "speed",
      scope: "G+T",
      type: "byterate",
      defaultValue: "0",
      minBytes: 0,
      unit: "bytes/s",
      unitKey: i18nKey("opt.unit.bytesPerSec"),
      labelKey: "opt.maxDownloadLimit.label",
      descKey: "opt.maxDownloadLimit.desc",
      label: "Per-Task Download Limit",
      desc: "Download speed cap for a single task (0 = unlimited, e.g. 5M, 500K).",
      placeholder: "0",
    }),
    Object.freeze({
      key: "max-upload-limit",
      v2Key: "max_upload_limit",
      category: "speed",
      scope: "G+T",
      type: "byterate",
      defaultValue: "0",
      minBytes: 0,
      unit: "bytes/s",
      unitKey: i18nKey("opt.unit.bytesPerSec"),
      labelKey: "opt.maxUploadLimit.label",
      descKey: "opt.maxUploadLimit.desc",
      label: "Per-Task Upload Limit",
      desc: "BitTorrent upload speed cap for a single task (0 = unlimited).",
      placeholder: "0",
    }),
    Object.freeze({
      key: "lowest-speed-limit",
      v2Key: "lowest_speed_limit",
      category: "speed",
      scope: "G+T",
      type: "byterate",
      defaultValue: "0",
      minBytes: 0,
      unit: "bytes/s",
      unitKey: i18nKey("opt.unit.bytesPerSec"),
      labelKey: "opt.lowestSpeedLimit.label",
      descKey: "opt.lowestSpeedLimit.desc",
      label: "Lowest Speed Limit",
      desc: "Abort/retry slow connections falling below this speed (0 = disabled).",
      placeholder: "0",
    }),

    Object.freeze({
      key: "user-agent",
      v2Key: "user_agent",
      category: "network",
      scope: "G+T",
      type: "string",
      defaultValue: "Kakera/0.1.0",
      maxLength: MAX_STRING_BYTES,
      allowEmpty: true,
      labelKey: "opt.userAgent.label",
      descKey: "opt.userAgent.desc",
      label: "User-Agent",
      desc: "HTTP User-Agent string sent with download requests.",
      placeholder: "Kakera/0.1.0",
    }),
    Object.freeze({
      key: "referer",
      v2Key: "referer",
      category: "network",
      scope: "G+T",
      type: "string",
      defaultValue: "",
      maxLength: MAX_STRING_BYTES,
      allowEmpty: true,
      redacted: true,
      labelKey: "opt.referer.label",
      descKey: "opt.referer.desc",
      label: "Referer",
      desc: "HTTP Referer header value. Sensitive query parameters are redacted on read.",
      placeholder: "https://example.com/",
    }),
    Object.freeze({
      key: "header",
      v2Key: "headers",
      category: "network",
      scope: "G+T",
      type: "headers",
      defaultValue: "",
      maxLength: MAX_STRING_BYTES,
      allowEmpty: true,
      redacted: true,
      labelKey: "opt.header.label",
      descKey: "opt.header.desc",
      placeholderKey: "settings.headerPlaceholder",
      label: "Custom HTTP Headers",
      desc: "One 'Name: value' header per line. Authorization/Cookie values are redacted on read.",
      placeholder: "Header-Name: value (one per line)",
    }),
    Object.freeze({
      key: "all-proxy",
      v2Key: "all_proxy",
      category: "network",
      scope: "G+T",
      type: "string",
      defaultValue: "",
      maxLength: MAX_STRING_BYTES,
      allowEmpty: true,
      redacted: true,
      labelKey: "opt.allProxy.label",
      descKey: "opt.allProxy.desc",
      label: "Proxy URL Override",
      desc: "HTTP/HTTPS/SOCKS5 proxy URL override (empty clears override). Credentials are redacted on read.",
      placeholder: "http://127.0.0.1:7890",
    }),
    Object.freeze({
      key: "check-certificate",
      v2Key: "check_certificate",
      category: "network",
      scope: "G+T",
      type: "bool",
      defaultValue: "true",
      labelKey: "opt.checkCertificate.label",
      descKey: "opt.checkCertificate.desc",
      label: "Verify TLS Certificates",
      desc: "Verify remote TLS certificates on HTTPS/FTPS/WebDAVS connections.",
    }),

    Object.freeze({
      key: "max-tries",
      v2Key: "max_tries",
      category: "retries",
      scope: "G+T",
      type: "int",
      defaultValue: "5",
      min: 0,
      max: 1000000,
      labelKey: "opt.maxTries.label",
      descKey: "opt.maxTries.desc",
      label: "Max Retries",
      desc: "Maximum retry attempts on transient errors (0 = unlimited, max 1000000).",
      placeholder: "5",
    }),
    Object.freeze({
      key: "retry-wait",
      v2Key: "retry_wait",
      category: "retries",
      scope: "G+T",
      type: "duration_sec",
      defaultValue: "5",
      min: 0,
      max: 600,
      unit: "seconds",
      unitKey: i18nKey("opt.unit.seconds"),
      labelKey: "opt.retryWait.label",
      descKey: "opt.retryWait.desc",
      label: "Retry Wait (seconds)",
      desc: "Seconds to wait between retry attempts (0 to 600).",
      placeholder: "5",
    }),
    Object.freeze({
      key: "timeout",
      v2Key: "timeout",
      category: "retries",
      scope: "G+T",
      type: "duration_sec",
      defaultValue: "60",
      min: 1,
      max: 600,
      unit: "seconds",
      unitKey: i18nKey("opt.unit.seconds"),
      labelKey: "opt.timeout.label",
      descKey: "opt.timeout.desc",
      label: "Read/Transfer Timeout (seconds)",
      desc: "Network transfer stall timeout in seconds (1 to 600).",
      placeholder: "60",
    }),
    Object.freeze({
      key: "connect-timeout",
      v2Key: "connect_timeout",
      category: "retries",
      scope: "G+T",
      type: "duration_sec",
      defaultValue: "30",
      min: 1,
      max: 600,
      unit: "seconds",
      unitKey: i18nKey("opt.unit.seconds"),
      labelKey: "opt.connectTimeout.label",
      descKey: "opt.connectTimeout.desc",
      label: "Connect Timeout (seconds)",
      desc: "TCP/TLS connection establishment timeout in seconds (1 to 600).",
      placeholder: "30",
    }),

    Object.freeze({
      key: "bt-sequential",
      v2Key: "bt_sequential",
      category: "bt",
      scope: "G+T",
      type: "bool",
      defaultValue: "false",
      labelKey: "opt.btSequential.label",
      descKey: "opt.btSequential.desc",
      label: "Sequential BitTorrent Download",
      desc: "Download torrent pieces sequentially from first to last for streaming/preview.",
    }),
    Object.freeze({
      key: "seed-ratio",
      v2Key: "seed_ratio",
      category: "bt",
      scope: "G+T",
      type: "float",
      defaultValue: "1",
      min: 0,
      labelKey: "opt.seedRatio.label",
      descKey: "opt.seedRatio.desc",
      label: "Seed Ratio",
      desc: "Target share ratio before stopping seeding (0 = seed regardless of ratio until seed-time).",
      placeholder: "1.0",
    }),
    Object.freeze({
      key: "seed-time",
      v2Key: "seed_time",
      category: "bt",
      scope: "G+T",
      type: "duration_min",
      defaultValue: "",
      min: 0,
      unit: "minutes",
      unitKey: i18nKey("opt.unit.minutes"),
      labelKey: "opt.seedTime.label",
      descKey: "opt.seedTime.desc",
      label: "Seed Time (minutes)",
      desc: "Seeding duration in minutes after completion (0 disables seeding immediately).",
      placeholder: "0",
    }),
    Object.freeze({
      key: "select-file",
      v2Key: "select_file",
      category: "bt",
      scope: "T",
      type: "file_selection",
      defaultValue: "",
      disallowedStates: Object.freeze(["verifying", "seeding"]),
      labelKey: "opt.selectFile.label",
      descKey: "opt.selectFile.desc",
      label: "Select Files",
      desc: "1-based comma/range file indices (e.g. 1-5,8,9). Disallowed during verifying or seeding.",
      placeholder: "1-5,8,9",
    }),
    Object.freeze({
      key: "checksum",
      v2Key: "checksum",
      category: "bt",
      scope: "T",
      type: "checksum",
      defaultValue: "",
      labelKey: "opt.checksum.label",
      descKey: "opt.checksum.desc",
      label: "Integrity Checksum",
      desc: "Expected digest in TYPE=HEX format (md5, sha-1, sha-224, sha-256, sha-384, sha-512).",
      placeholder: "sha-256=...",
    }),
  ]);

  const READONLY_KEYS = Object.freeze([
    Object.freeze({
      key: "listen-port",
      group: "bt",
      groupKey: "opt.readonlyGroup.bt",
      type: "int",
      defaultValue: "26881",
      rtKey: "bt.listen_port",
      rtSection: "rt-bt",
      labelKey: "opt.readonly.listenPort.label",
      descKey: "opt.readonly.listenPort.desc",
      label: "BitTorrent Listen Port",
      desc: "TCP/UDP port bound for incoming BitTorrent peers (0-65535).",
    }),
    Object.freeze({
      key: "enable-dht",
      group: "bt",
      groupKey: "opt.readonlyGroup.bt",
      type: "bool",
      defaultValue: "true",
      rtKey: "bt.enable_dht",
      rtSection: "rt-bt",
      labelKey: "opt.readonly.enableDht.label",
      descKey: "opt.readonly.enableDht.desc",
      label: "Enable DHT",
      desc: "Whether BitTorrent Distributed Hash Table peer discovery is enabled.",
    }),
    Object.freeze({
      key: "enable-peer-exchange",
      group: "bt",
      groupKey: "opt.readonlyGroup.bt",
      type: "bool",
      defaultValue: "true",
      rtKey: "bt.enable_pex",
      rtSection: "rt-bt",
      labelKey: "opt.readonly.enablePeerExchange.label",
      descKey: "opt.readonly.enablePeerExchange.desc",
      label: "Enable Peer Exchange (PEX)",
      desc: "Whether BEP-11 Peer Exchange is enabled for public torrents.",
    }),
    Object.freeze({
      key: "bt-enable-lpd",
      group: "bt",
      groupKey: "opt.readonlyGroup.bt",
      type: "bool",
      defaultValue: "false",
      rtKey: "bt.enable_lpd",
      rtSection: "rt-bt",
      labelKey: "opt.readonly.btEnableLpd.label",
      descKey: "opt.readonly.btEnableLpd.desc",
      label: "Enable Local Peer Discovery (LPD)",
      desc: "Whether local network multicast peer discovery is enabled.",
    }),
    Object.freeze({
      key: "peer-id-prefix",
      group: "bt",
      groupKey: "opt.readonlyGroup.bt",
      type: "string",
      defaultValue: "-KK0100-",
      rtKey: "bt.peer_id_prefix",
      rtSection: "rt-bt",
      labelKey: "opt.readonly.peerIdPrefix.label",
      descKey: "opt.readonly.peerIdPrefix.desc",
      label: "Peer ID Prefix",
      desc: "Client peer ID prefix announced to BitTorrent trackers and peers.",
    }),
    Object.freeze({
      key: "peer-agent",
      group: "bt",
      groupKey: "opt.readonlyGroup.bt",
      type: "string",
      defaultValue: "Kakera/0.1.0",
      rtKey: "bt.user_agent",
      rtSection: "rt-bt",
      labelKey: "opt.readonly.peerAgent.label",
      descKey: "opt.readonly.peerAgent.desc",
      label: "Peer Agent",
      desc: "Client User-Agent string announced in BitTorrent handshakes.",
    }),
    Object.freeze({
      key: "no-proxy",
      group: "proxy",
      groupKey: "opt.readonlyGroup.proxy",
      type: "string",
      defaultValue: "",
      rtKey: "proxy.no_proxy",
      rtSection: "rt-proxy",
      labelKey: "opt.readonly.noProxy.label",
      descKey: "opt.readonly.noProxy.desc",
      label: "Proxy Bypass List (no-proxy)",
      desc: "Comma-separated hosts and CIDR ranges bypassing the static global proxy.",
    }),
    Object.freeze({
      key: "log-level",
      group: "logging",
      groupKey: "opt.readonlyGroup.logging",
      type: "string",
      defaultValue: "info",
      rtKey: "log.level",
      rtSection: "rt-log",
      labelKey: "opt.readonly.logLevel.label",
      descKey: "opt.readonly.logLevel.desc",
      label: "Log Level",
      desc: "Active daemon log verbosity (debug, info, warn, error).",
    }),
  ]);

  const ARIA2_ROUTED_RUNTIME_KEYS = Object.freeze([
    Object.freeze({ key: "log", rtKey: "log.file", rtSection: "rt-log" }),
    Object.freeze({ key: "disk-cache", rtKey: "storage.disk_buffer_budget", rtSection: "rt-storage" }),
    Object.freeze({ key: "async-dns-server", rtKey: "network.dns_servers", rtSection: "rt-network" }),
    Object.freeze({ key: "disable-ipv6", rtKey: "network.ip_preference", rtSection: "rt-network" }),
    Object.freeze({ key: "on-download-start", rtKey: "hooks.on_download_start", rtSection: "rt-hooks" }),
    Object.freeze({ key: "on-download-pause", rtKey: "hooks.on_download_pause", rtSection: "rt-hooks" }),
    Object.freeze({ key: "on-download-stop", rtKey: "hooks.on_download_stop", rtSection: "rt-hooks" }),
    Object.freeze({ key: "on-download-complete", rtKey: "hooks.on_download_complete", rtSection: "rt-hooks" }),
    Object.freeze({ key: "on-download-error", rtKey: "hooks.on_download_error", rtSection: "rt-hooks" }),
    Object.freeze({ key: "on-bt-download-complete", rtKey: "hooks.on_bt_download_complete", rtSection: "rt-hooks" }),
  ]);

  const STARTUP_ONLY_GROUPS = Object.freeze([
    Object.freeze({
      id: "storage",
      prefix: "storage.*",
      titleKey: "opt.startup.storage.title",
      descKey: "opt.startup.storage.desc",
      title: "Storage & State (storage.*)",
      desc: "Read-only SQLite state file paths and startup auto-resume behavior. Editable storage and disk pipeline settings are in Daemon Configuration.",
      keys: Object.freeze(["storage.state_dir", "storage.db_name", "storage.part_suffix", "storage.auto_resume"]),
      items: Object.freeze([
        Object.freeze({ key: "storage.state_dir", defaultValueKey: i18nKey("opt.startup.valPlatformDefault"), defaultValue: "platform default" }),
        Object.freeze({ key: "storage.db_name", defaultValue: "kakera.db" }),
        Object.freeze({ key: "storage.part_suffix", defaultValue: ".part" }),
        Object.freeze({ key: "storage.auto_resume", defaultValue: "true", startupOnly: true }),
      ]),
    }),
  ]);

  const KNOWN_PLANE1_SET = new Set(OPTIONS.map((o) => o.key));
  const READONLY_KEY_SET = new Set(READONLY_KEYS.map((o) => o.key));
  const ROUTED_RUNTIME_KEY_SET = new Set(ARIA2_ROUTED_RUNTIME_KEYS.map((o) => o.key));
  const OPTION_BY_KEY = new Map();
  for (const def of OPTIONS) {
    OPTION_BY_KEY.set(def.key, def);
    if (def.v2Key && def.v2Key !== def.key) {
      OPTION_BY_KEY.set(def.v2Key, def);
    }
  }

  function getOptionsForScope(scope) {
    const s = String(scope || "").toUpperCase();
    if (s === "G" || s === "GLOBAL") {
      return OPTIONS.filter((o) => o.scope === "G" || o.scope === "G+T");
    }
    if (s === "T" || s === "TASK") {
      return OPTIONS.filter((o) => o.scope === "T" || o.scope === "G+T");
    }
    return OPTIONS.slice();
  }

  function getOptionDef(key) {
    if (typeof key !== "string") return null;
    return OPTION_BY_KEY.get(key) || null;
  }

  function isForbiddenCustomKey(key) {
    if (typeof key !== "string") return true;
    const k = key.trim().toLowerCase();
    if (!k) return false;
    if (k === "rpc" || k.startsWith("rpc-")) return true;
    const markers = ["passwd", "password", "secret", "token", "passkey", "credential", "cookie", "authorization"];
    for (const marker of markers) {
      if (k.includes(marker)) return true;
    }
    const segs = k.split("-");
    for (const seg of segs) {
      if (seg === "key" || seg === "keys" || seg === "user") return true;
    }
    return false;
  }

  function isRoutedRuntimeKey(key) {
    return typeof key === "string" && ROUTED_RUNTIME_KEY_SET.has(key);
  }

  function isValidCustomKey(key) {
    if (typeof key !== "string") return false;
    if (key.length === 0 || key.length > MAX_PASSTHROUGH_KEY_LEN) return false;
    if (!/^[a-z0-9][a-z0-9-]*$/.test(key)) return false;
    if (KNOWN_PLANE1_SET.has(key) || READONLY_KEY_SET.has(key)) return false;
    return true;
  }

  function parseByteSize(raw) {
    if (typeof raw === "number") {
      if (Number.isSafeInteger(raw) && raw >= 0) return raw;
      return null;
    }
    if (typeof raw !== "string") return null;
    const trimmed = raw.trim();
    if (!trimmed) return null;
    let digits = trimmed;
    let mult = 1;
    const last = trimmed[trimmed.length - 1];
    if (last === "K" || last === "k") {
      digits = trimmed.slice(0, -1);
      mult = KIB;
    } else if (last === "M" || last === "m") {
      digits = trimmed.slice(0, -1);
      mult = MIB;
    } else if (last === "G" || last === "g") {
      digits = trimmed.slice(0, -1);
      mult = GIB;
    }
    if (!digits || !/^\d+$/.test(digits)) return null;
    const n = Number(digits);
    if (!Number.isSafeInteger(n) || n < 0) return null;
    const bytes = n * mult;
    if (!Number.isSafeInteger(bytes)) return null;
    return bytes;
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(str).length;
    }
    return str.length;
  }

  function hasControlChars(str) {
    return /[\x00\r\n]/.test(str);
  }

  function hasAnyControlChar(str) {
    return /[\x00-\x1f\x7f]/.test(str);
  }

  function isRedactedValue(str) {
    if (typeof str !== "string") return false;
    return /\[redacted\]/i.test(str);
  }

  function looksLikeRedactedProxy(str) {
    if (typeof str !== "string") return false;
    const trimmed = str.trim();
    if (!trimmed) return false;
    if (isRedactedValue(trimmed)) return true;
    const schemeIdx = trimmed.indexOf("://");
    if (schemeIdx > 0) {
      const afterScheme = trimmed.slice(schemeIdx + 3);
      const slashIdx = afterScheme.indexOf("/");
      const authority = slashIdx === -1 ? afterScheme : afterScheme.slice(0, slashIdx);
      const atIdx = authority.lastIndexOf("@");
      if (atIdx !== -1) {
        const userinfo = authority.slice(0, atIdx);
        if (userinfo.includes("***") || isRedactedValue(userinfo)) {
          return true;
        }
      }
    }
    return false;
  }

  function hasDotDotSegment(p) {
    return p.split(/[\\/]/).some((seg) => seg === "..");
  }

  function isAbsolutePath(p) {
    return p.startsWith("/") || /^[A-Za-z]:[\\/]/.test(p) || p.startsWith("\\\\");
  }

  function interpolateFallback(template, params) {
    if (!params || typeof params !== "object") return String(template);
    return String(template).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => {
      if (!Object.prototype.hasOwnProperty.call(params, name)) return match;
      const val = params[name];
      return val === undefined || val === null ? "" : String(val);
    });
  }

  function defaultTranslate(key, params, fallback) {
    if (globalThis.kakera && typeof globalThis.kakera.t === "function") {
      return globalThis.kakera.t(key, params, fallback);
    }
    if (globalThis.kakeraI18n && typeof globalThis.kakeraI18n.t === "function") {
      return globalThis.kakeraI18n.t(key, params, fallback);
    }
    return fallback !== undefined ? interpolateFallback(fallback, params) : key;
  }

  function validateFail(errorKey, errorParams, fallback, translateFn) {
    const tr = typeof translateFn === "function" ? translateFn : defaultTranslate;
    const translated = tr(errorKey, errorParams || null, fallback);
    return {
      valid: false,
      ok: false,
      errorKey: errorKey,
      errorParams: errorParams || null,
      error: fallback,
      fallback: fallback,
      message: translated,
    };
  }

  function validateOK(normalized) {
    return {
      valid: true,
      ok: true,
      value: normalized,
      errorKey: "",
      errorParams: null,
      error: "",
      fallback: "",
      message: "",
    };
  }

  function validateTextConstraints(str, maxLen, translateFn) {
    const limit = maxLen || MAX_STRING_BYTES;
    if (utf8ByteLength(str) > limit) {
      return validateFail(
        i18nKey("opt.err.tooLong"),
        { max: limit },
        "Exceeds maximum length of " + limit + " bytes.",
        translateFn
      );
    }
    if (hasControlChars(str)) {
      return validateFail(
        i18nKey("opt.err.controlChars"),
        null,
        "Must not contain NUL, CR, or LF characters.",
        translateFn
      );
    }
    return null;
  }

  function validateCustomValue(raw, translateFn) {
    const s = raw === undefined || raw === null ? "" : String(raw);
    if (utf8ByteLength(s) > MAX_STRING_BYTES) {
      return validateFail(
        i18nKey("opt.err.tooLong"),
        { max: MAX_STRING_BYTES },
        "Exceeds maximum length of " + MAX_STRING_BYTES + " bytes.",
        translateFn
      );
    }
    if (hasAnyControlChar(s)) {
      return validateFail(
        i18nKey("opt.err.controlChars"),
        null,
        "Must not contain NUL, CR, or LF characters.",
        translateFn
      );
    }
    return validateOK(s);
  }

  function normalizeHeadersForCompare(raw) {
    const text = Array.isArray(raw) ? raw.join("\n") : raw === undefined || raw === null ? "" : String(raw);
    const lines = text.replace(/\r\n/g, "\n").split("\n");
    const clean = [];
    for (const line of lines) {
      if (line.trim() !== "") {
        clean.push(line);
      }
    }
    return clean.join("\n");
  }

  function valuesEqual(defOrKey, a, b) {
    const def = typeof defOrKey === "string" ? getOptionDef(defOrKey) : defOrKey;
    const type = def && def.type ? def.type : "";
    const strA = a === undefined || a === null ? "" : Array.isArray(a) ? a.join("\n") : String(a);
    const strB = b === undefined || b === null ? "" : Array.isArray(b) ? b.join("\n") : String(b);

    if (!def) {
      return strA === strB;
    }

    if (type === "bool" || type === "boolean") {
      const normBool = (v) => {
        if (v === true || v === "true") return "true";
        if (v === false || v === "false") return "false";
        return String(v === undefined || v === null ? "" : v).trim().toLowerCase();
      };
      return normBool(a) === normBool(b);
    }

    if (type === "headers" || type === "headerList" || type === "multiline") {
      return normalizeHeadersForCompare(a) === normalizeHeadersForCompare(b);
    }

    const trimA = strA.trim();
    const trimB = strB.trim();
    if (trimA === trimB) return true;
    if (!trimA || !trimB) return false;

    if (type === "bytesize" || type === "byte_size" || type === "byterate" || type === "byte_rate") {
      const pA = parseByteSize(trimA);
      const pB = parseByteSize(trimB);
      if (pA !== null && pB !== null) {
        return pA === pB;
      }
      return false;
    }

    if (type === "duration_sec") {
      const stripSec = (s) => (s.endsWith("s") || s.endsWith("S") ? s.slice(0, -1) : s);
      const sA = stripSec(trimA);
      const sB = stripSec(trimB);
      if (/^\d+$/.test(sA) && /^\d+$/.test(sB)) {
        return Number(sA) === Number(sB);
      }
      return sA === sB;
    }

    if (type === "int") {
      if (/^\d+$/.test(trimA) && /^\d+$/.test(trimB)) {
        return Number(trimA) === Number(trimB);
      }
      return false;
    }

    if (type === "float" || type === "duration_min") {
      const nA = Number(trimA);
      const nB = Number(trimB);
      if (Number.isFinite(nA) && Number.isFinite(nB)) {
        return nA === nB;
      }
      return false;
    }

    return trimA === trimB;
  }

  function validateHeadersValue(raw, translateFn) {
    const text = Array.isArray(raw) ? raw.join("\n") : String(raw || "");
    if (text.trim() === "") {
      return validateOK("");
    }
    const lines = text.split(/\r?\n/);
    const clean = [];
    for (const line of lines) {
      if (line.trim() === "") continue;
      if (utf8ByteLength(line) > MAX_STRING_BYTES) {
        return validateFail(
          i18nKey("opt.err.tooLong"),
          { max: MAX_STRING_BYTES },
          "Exceeds maximum length of " + MAX_STRING_BYTES + " bytes.",
          translateFn
        );
      }
      if (line.includes("\x00")) {
        return validateFail(
          i18nKey("opt.err.controlChars"),
          null,
          "Must not contain NUL, CR, or LF characters.",
          translateFn
        );
      }
      const colonIdx = line.indexOf(":");
      if (colonIdx <= 0) {
        return validateFail(
          i18nKey("opt.err.invalidHeader"),
          null,
          "Each header line must be 'Name: value' with a valid HTTP header name.",
          translateFn
        );
      }
      const name = line.slice(0, colonIdx).trim();
      if (!/^[A-Za-z0-9!#$%&'*+\-.^_`|~]+$/.test(name)) {
        return validateFail(
          i18nKey("opt.err.invalidHeader"),
          null,
          "Each header line must be 'Name: value' with a valid HTTP header name.",
          translateFn
        );
      }
      clean.push(line);
    }
    return validateOK(clean.join("\n"));
  }

  function validateFileSelectionValue(raw, translateFn) {
    if (!raw) {
      return validateFail(i18nKey("opt.err.required"), null, "Value is required.", translateFn);
    }
    if (raw.length > MAX_SELECTION_SPEC_LEN) {
      return validateFail(
        i18nKey("opt.err.invalidSelectFile"),
        null,
        "Use 1-based file indices or ranges (e.g. 1-5,8,9).",
        translateFn
      );
    }
    const parts = raw.split(",");
    for (const part of parts) {
      const dashIdx = part.indexOf("-");
      if (dashIdx === -1) {
        if (!/^\d{1,8}$/.test(part)) {
          return validateFail(
            i18nKey("opt.err.invalidSelectFile"),
            null,
            "Use 1-based file indices or ranges (e.g. 1-5,8,9).",
            translateFn
          );
        }
        const idx = Number(part);
        if (idx < 1 || idx > MAX_SELECTABLE_FILE_INDEX) {
          return validateFail(
            i18nKey("opt.err.invalidSelectFile"),
            null,
            "Use 1-based file indices or ranges (e.g. 1-5,8,9).",
            translateFn
          );
        }
      } else {
        const loRaw = part.slice(0, dashIdx);
        const hiRaw = part.slice(dashIdx + 1);
        if (!/^\d{1,8}$/.test(loRaw) || !/^\d{1,8}$/.test(hiRaw)) {
          return validateFail(
            i18nKey("opt.err.invalidSelectFile"),
            null,
            "Use 1-based file indices or ranges (e.g. 1-5,8,9).",
            translateFn
          );
        }
        const lo = Number(loRaw);
        const hi = Number(hiRaw);
        if (lo < 1 || hi > MAX_SELECTABLE_FILE_INDEX || hi < lo) {
          return validateFail(
            i18nKey("opt.err.invalidSelectFile"),
            null,
            "Use 1-based file indices or ranges (e.g. 1-5,8,9).",
            translateFn
          );
        }
      }
    }
    return validateOK(raw);
  }

  function validateChecksumValue(raw, translateFn) {
    const eqIdx = raw.indexOf("=");
    if (eqIdx <= 0) {
      return validateFail(
        i18nKey("opt.err.invalidChecksum"),
        null,
        "Use 'TYPE=HEX' (md5, sha-1, sha-224, sha-256, sha-384, sha-512) with exact hex length.",
        translateFn
      );
    }
    const algo = raw.slice(0, eqIdx).toLowerCase();
    const hex = raw.slice(eqIdx + 1);
    const expectedLen = CHECKSUM_HEX_LENGTHS[algo];
    if (!expectedLen || hex.length !== expectedLen || !/^[0-9a-fA-F]+$/.test(hex)) {
      return validateFail(
        i18nKey("opt.err.invalidChecksum"),
        null,
        "Use 'TYPE=HEX' (md5, sha-1, sha-224, sha-256, sha-384, sha-512) with exact hex length.",
        translateFn
      );
    }
    return validateOK(raw);
  }

  function validateOption(defOrKey, rawValue, translateFn) {
    const def = typeof defOrKey === "string" ? getOptionDef(defOrKey) : defOrKey;
    if (!def) {
      const s = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      const err = validateTextConstraints(s, MAX_STRING_BYTES, translateFn);
      return err || validateOK(s);
    }

    if (def.redacted) {
      const checkText = Array.isArray(rawValue)
        ? rawValue.join("\n")
        : rawValue === undefined || rawValue === null
          ? ""
          : String(rawValue);
      if (isRedactedValue(checkText)) {
        return validateFail(
          i18nKey("opt.err.redactedNotAllowed"),
          null,
          "Replace redacted placeholder with a real value before saving.",
          translateFn
        );
      }
    }

    if (def.type === "headers") {
      return validateHeadersValue(rawValue, translateFn);
    }

    if (def.type === "bool") {
      if (rawValue === true || rawValue === "true") return validateOK("true");
      if (rawValue === false || rawValue === "false") return validateOK("false");
      return validateFail(i18nKey("opt.err.invalidBool"), null, "Must be true or false.", translateFn);
    }

    const rawStr = rawValue === undefined || rawValue === null ? "" : String(rawValue);
    const trimmed = rawStr.trim();

    if (def.type === "string") {
      const err = validateTextConstraints(rawStr, def.maxLength, translateFn);
      return err || validateOK(rawStr);
    }

    if (!trimmed) {
      if (def.allowEmpty) return validateOK("");
      return validateFail(i18nKey("opt.err.required"), null, "Value is required.", translateFn);
    }

    if (def.type === "path") {
      const textErr = validateTextConstraints(trimmed, MAX_STRING_BYTES, translateFn);
      if (textErr) return textErr;
      if (!isAbsolutePath(trimmed) || hasDotDotSegment(trimmed)) {
        return validateFail(
          i18nKey("opt.err.invalidAbsPath"),
          null,
          "Must be an absolute path without '..' segments.",
          translateFn
        );
      }
      return validateOK(trimmed);
    }

    if (def.type === "relpath") {
      const textErr = validateTextConstraints(trimmed, MAX_STRING_BYTES, translateFn);
      if (textErr) return textErr;
      if (isAbsolutePath(trimmed) || trimmed.startsWith("\\") || hasDotDotSegment(trimmed)) {
        return validateFail(
          i18nKey("opt.err.invalidRelPath"),
          null,
          "Must be a relative path without '..' segments.",
          translateFn
        );
      }
      return validateOK(trimmed);
    }

    if (def.type === "int") {
      if (!/^\d+$/.test(trimmed)) {
        return validateFail(
          i18nKey("opt.err.invalidInt"),
          { min: def.min, max: def.max },
          "Must be an integer between " + def.min + " and " + def.max + ".",
          translateFn
        );
      }
      const n = Number(trimmed);
      if (!Number.isSafeInteger(n) || n < def.min || n > def.max) {
        return validateFail(
          i18nKey("opt.err.invalidInt"),
          { min: def.min, max: def.max },
          "Must be an integer between " + def.min + " and " + def.max + ".",
          translateFn
        );
      }
      return validateOK(String(n));
    }

    if (def.type === "float") {
      const n = Number(trimmed);
      const minVal = def.min !== undefined ? def.min : 0;
      if (!Number.isFinite(n) || n < minVal) {
        return validateFail(
          i18nKey("opt.err.invalidFloat"),
          { min: minVal },
          "Must be a number >= " + minVal + ".",
          translateFn
        );
      }
      return validateOK(trimmed);
    }

    if (def.type === "bytesize") {
      const parsed = parseByteSize(trimmed);
      if (parsed === null || parsed < def.minBytes || parsed > def.maxBytes) {
        return validateFail(
          i18nKey("opt.err.invalidByteSize"),
          { min: "1M", max: "1G" },
          "Must be a valid byte size (e.g. 2M, 16M) between 1M and 1G.",
          translateFn
        );
      }
      return validateOK(trimmed);
    }

    if (def.type === "byterate") {
      const parsed = parseByteSize(trimmed);
      if (parsed === null || parsed < 0) {
        return validateFail(
          i18nKey("opt.err.invalidByteRate"),
          null,
          "Must be a non-negative rate (e.g. 0, 500K, 10M).",
          translateFn
        );
      }
      return validateOK(trimmed);
    }

    if (def.type === "duration_sec") {
      const secStr = trimmed.endsWith("s") || trimmed.endsWith("S") ? trimmed.slice(0, -1) : trimmed;
      if (!/^\d+$/.test(secStr)) {
        return validateFail(
          i18nKey("opt.err.invalidDurationSec"),
          { min: def.min, max: def.max },
          "Must be an integer duration in seconds between " + def.min + " and " + def.max + ".",
          translateFn
        );
      }
      const n = Number(secStr);
      if (!Number.isSafeInteger(n) || n < def.min || n > def.max) {
        return validateFail(
          i18nKey("opt.err.invalidDurationSec"),
          { min: def.min, max: def.max },
          "Must be an integer duration in seconds between " + def.min + " and " + def.max + ".",
          translateFn
        );
      }
      return validateOK(String(n));
    }

    if (def.type === "duration_min") {
      const n = Number(trimmed);
      if (!Number.isFinite(n) || n < 0) {
        return validateFail(
          i18nKey("opt.err.invalidDurationMin"),
          null,
          "Must be a non-negative duration in minutes.",
          translateFn
        );
      }
      return validateOK(trimmed);
    }

    if (def.type === "file_selection") {
      return validateFileSelectionValue(trimmed, translateFn);
    }

    if (def.type === "checksum") {
      return validateChecksumValue(trimmed, translateFn);
    }

    return validateOK(trimmed);
  }

  function unitFallback(unit) {
    if (unit === "bytes") return "B/K/M/G";
    if (unit === "bytes/s") return "B/K/M/G per sec";
    if (unit === "seconds") return "sec";
    if (unit === "minutes") return "min";
    return unit || "";
  }

  function buildOptionField(def, initialValue, opts) {
    const cfg = opts || {};
    const t = typeof cfg.t === "function" ? cfg.t : defaultTranslate;
    const rawPrefix = cfg.idPrefix ? String(cfg.idPrefix) : "opt-";
    const idPrefix = rawPrefix.endsWith("-") ? rawPrefix : rawPrefix + "-";
    const fieldId = idPrefix + def.key;

    const wrap = document.createElement("div");
    wrap.className = "field opt-field";
    wrap.setAttribute("data-option-key", def.key);
    if (cfg.disabled) {
      wrap.classList.add("field-readonly");
    }

    if (!cfg.hideHeader) {
      const labelRow = document.createElement("div");
      labelRow.className = "field-label-row";

      const labelEl = document.createElement("label");
      labelEl.className = "field-label";
      labelEl.setAttribute("for", fieldId);
      labelEl.textContent = t(def.labelKey, null, def.label || def.key);
      labelRow.appendChild(labelEl);

      const tagRow = document.createElement("span");
      tagRow.className = "chip-group";

      const keyTag = document.createElement("span");
      keyTag.className = "field-key-tag";
      keyTag.textContent = def.key;
      tagRow.appendChild(keyTag);

      if (def.unitKey) {
        const unitChip = document.createElement("span");
        unitChip.className = "chip chip-muted";
        unitChip.textContent = t(def.unitKey, null, unitFallback(def.unit));
        tagRow.appendChild(unitChip);
      }

      if (def.redacted) {
        const redChip = document.createElement("span");
        redChip.className = "chip chip-warn";
        redChip.textContent = t("opt.redactedHint", null, "Redacted on read");
        tagRow.appendChild(redChip);
      }

      labelRow.appendChild(tagRow);
      wrap.appendChild(labelRow);
    }

    let control;
    if (def.type === "bool") {
      control = document.createElement("select");
      control.id = fieldId;
      control.className = "select-control";

      const hasEmpty = initialValue === undefined || initialValue === null || initialValue === "";
      if (hasEmpty || cfg.allowInherit) {
        const inheritOpt = document.createElement("option");
        inheritOpt.value = "";
        inheritOpt.textContent = t("opt.boolInherit", null, "Default (inherit)");
        control.appendChild(inheritOpt);
      }
      const trueOpt = document.createElement("option");
      trueOpt.value = "true";
      trueOpt.textContent = t("opt.boolTrue", null, "Enabled (true)");
      const falseOpt = document.createElement("option");
      falseOpt.value = "false";
      falseOpt.textContent = t("opt.boolFalse", null, "Disabled (false)");
      control.append(trueOpt, falseOpt);

      if (initialValue === true || initialValue === "true") {
        control.value = "true";
      } else if (initialValue === false || initialValue === "false") {
        control.value = "false";
      } else {
        control.value = "";
      }
    } else if (def.type === "headers") {
      control = document.createElement("textarea");
      control.id = fieldId;
      control.rows = 3;
      control.spellcheck = false;
      control.placeholder = def.placeholderKey
        ? t(def.placeholderKey, null, def.placeholder || "")
        : def.placeholder || "";
      control.value = Array.isArray(initialValue) ? initialValue.join("\n") : initialValue !== undefined && initialValue !== null ? String(initialValue) : "";
    } else {
      control = document.createElement("input");
      control.id = fieldId;
      control.autocomplete = "off";
      control.spellcheck = false;
      if (def.type === "int" || def.type === "duration_sec") {
        control.type = "number";
        control.step = "1";
        if (def.min !== undefined) control.min = String(def.min);
        if (def.max !== undefined) control.max = String(def.max);
      } else if (def.type === "float" || def.type === "duration_min") {
        control.type = "number";
        control.step = "any";
        if (def.min !== undefined) control.min = String(def.min);
      } else {
        control.type = "text";
      }
      if (def.placeholderKey || def.placeholder) {
        control.placeholder = def.placeholderKey
          ? t(def.placeholderKey, null, def.placeholder || "")
          : def.placeholder || "";
      }
      control.value = initialValue !== undefined && initialValue !== null ? String(initialValue) : "";
    }

    if (cfg.disabled) {
      control.disabled = true;
    }
    wrap.appendChild(control);

    if (!cfg.hideHeader) {
      const hintEl = document.createElement("div");
      hintEl.className = "field-hint";
      hintEl.textContent = t(def.descKey, null, def.desc || "");
      wrap.appendChild(hintEl);
    }

    const disabledEl = document.createElement("div");
    disabledEl.className = "field-disabled-note" + (cfg.disabled && cfg.disabledReason ? "" : " hidden");
    disabledEl.textContent = cfg.disabledReason || "";
    wrap.appendChild(disabledEl);

    const errorEl = document.createElement("div");
    errorEl.className = "field-error hidden";
    wrap.appendChild(errorEl);

    function setError(msg) {
      if (msg) {
        errorEl.textContent = msg;
        errorEl.classList.remove("hidden");
        control.classList.add("field-invalid");
      } else {
        errorEl.textContent = "";
        errorEl.classList.add("hidden");
        control.classList.remove("field-invalid");
      }
    }

    function setDisabled(flag, reason) {
      control.disabled = Boolean(flag);
      wrap.classList.toggle("field-readonly", Boolean(flag));
      if (flag && reason) {
        disabledEl.textContent = reason;
        disabledEl.classList.remove("hidden");
      } else {
        disabledEl.textContent = "";
        disabledEl.classList.add("hidden");
      }
    }

    function getValue() {
      return control.value;
    }

    function setValue(val) {
      if (def.type === "headers" && Array.isArray(val)) {
        control.value = val.join("\n");
      } else if (def.type === "bool") {
        if (val === true || val === "true") control.value = "true";
        else if (val === false || val === "false") control.value = "false";
        else control.value = "";
      } else {
        control.value = val !== undefined && val !== null ? String(val) : "";
      }
      setError("");
    }

    const emptyAllowed = Boolean(
      cfg.allowInherit ||
        cfg.optional ||
        def.allowEmpty ||
        initialValue === "" ||
        initialValue === undefined ||
        initialValue === null
    );

    function handleValueChange() {
      const val = control.value;
      let res = validateOK(val);
      if (val !== "" || !emptyAllowed) {
        res = validateOption(def, val, t);
      }
      if (!res.valid) {
        setError(t(res.errorKey, res.errorParams, res.error));
      } else {
        setError("");
      }
      if (typeof cfg.onChange === "function") {
        cfg.onChange(def.key, val, res);
      }
    }

    const eventName = def.type === "bool" ? "change" : "input";
    control.addEventListener(eventName, handleValueChange);

    wrap.el = wrap;
    wrap.input = control;
    wrap.errorEl = errorEl;
    wrap.getValue = getValue;
    wrap.setValue = setValue;
    wrap.setError = setError;
    wrap.setDisabled = setDisabled;
    return wrap;
  }

  const schema = Object.freeze({
    CATEGORIES,
    OPTIONS,
    READONLY_KEYS,
    ARIA2_ROUTED_RUNTIME_KEYS,
    STARTUP_ONLY_GROUPS,
    KNOWN_PLANE1_SET,
    READONLY_KEY_SET,
    ROUTED_RUNTIME_KEY_SET,
    getOptionsForScope,
    getOptionDef,
    isRoutedRuntimeKey,
    isValidCustomKey,
    isForbiddenCustomKey,
    isRedactedValue,
    looksLikeRedactedProxy,
    validateOption,
    validateCustomValue,
    valuesEqual,
    parseByteSize,
    buildOptionField,
  });

  globalThis.kakeraOptionsSchema = schema;
})();
