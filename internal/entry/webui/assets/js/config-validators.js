(() => {
  "use strict";

  const KIB = 1024;
  const MIB = 1024 * 1024;
  const GIB = 1024 * 1024 * 1024;
  const TIB = 1024 * GIB;
  const MAX_STRING_BYTES = 4096;
  const MAX_INT32 = 2147483647;
  const MAX_SELECTABLE_FILE_INDEX = 1048575; // 0-based [0, 1<<20 - 1]
  const MAX_SELECTION_SPEC_LEN = 65536;

  const SUPPORTED_VALUE_KINDS = Object.freeze([
    "string",
    "bool",
    "int",
    "float",
    "duration",
    "byte_size",
    "byte_rate",
    "seed_time",
    "enum",
    "string_slice",
    "json",
  ]);
  const SUPPORTED_VALUE_KIND_SET = new Set(SUPPORTED_VALUE_KINDS);

  const ALLOWED_PROXY_SCHEMES = new Set(["http:", "https:", "socks5:", "socks5h:"]);
  const COMPAT_RESERVED_PREFIXES = Object.freeze(["/kakera", "/healthz", "/metrics", "/debug"]);
  const COMPAT_INTRINSIC_ROUTES = Object.freeze({
    aria2: "/jsonrpc",
    qbittorrent: "/api/v2",
    transmission: "/transmission/rpc",
  });
  const COMPAT_PATH_SEGMENT_RE = /^[A-Za-z0-9._~-]+$/;
  const HEADER_NAME_RE = /^[A-Za-z0-9!#$%&'*+\-.^_`|~]+$/;
  const STRICT_FLOAT_RE = /^[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$/;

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

  const WEEKDAYS = Object.freeze([
    Object.freeze({ value: "sunday", labelKey: "cfg.weekday.sunday", label: "Sunday" }),
    Object.freeze({ value: "monday", labelKey: "cfg.weekday.monday", label: "Monday" }),
    Object.freeze({ value: "tuesday", labelKey: "cfg.weekday.tuesday", label: "Tuesday" }),
    Object.freeze({ value: "wednesday", labelKey: "cfg.weekday.wednesday", label: "Wednesday" }),
    Object.freeze({ value: "thursday", labelKey: "cfg.weekday.thursday", label: "Thursday" }),
    Object.freeze({ value: "friday", labelKey: "cfg.weekday.friday", label: "Friday" }),
    Object.freeze({ value: "saturday", labelKey: "cfg.weekday.saturday", label: "Saturday" }),
  ]);
  const WEEKDAY_ORDER = new Map(WEEKDAYS.map((d, i) => [d.value, i]));

  const WEBHOOK_EVENTS = Object.freeze([
    Object.freeze({ value: "on-download-start", labelKey: "cfg.event.onDownloadStart", label: "Download Start" }),
    Object.freeze({ value: "on-download-pause", labelKey: "cfg.event.onDownloadPause", label: "Download Pause" }),
    Object.freeze({ value: "on-download-stop", labelKey: "cfg.event.onDownloadStop", label: "Download Stop" }),
    Object.freeze({ value: "on-download-complete", labelKey: "cfg.event.onDownloadComplete", label: "Download Complete" }),
    Object.freeze({ value: "on-download-error", labelKey: "cfg.event.onDownloadError", label: "Download Error" }),
    Object.freeze({ value: "on-bt-download-complete", labelKey: "cfg.event.onBtDownloadComplete", label: "BT Download Complete" }),
  ]);
  const WEBHOOK_EVENT_ORDER = new Map(WEBHOOK_EVENTS.map((e, i) => [e.value, i]));

  const PROXY_KINDS = Object.freeze(["domain_suffix", "keyword", "cidr", "default"]);
  const PROXY_ACTIONS = Object.freeze(["direct", "proxy"]);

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

  const RELOCATE_SOURCE_CHECKS = Object.freeze(["any_missing", "all_missing", "always"]);
  const RELOCATE_VERIFY_MODES = Object.freeze(["auto", "quick_hash", "full_hash", "size"]);
  const RELOCATE_LOCATOR_TYPES = Object.freeze(["path_rewrite", "http_json", "file_json", "local_scan"]);
  const RELOCATE_PRESETS = Object.freeze(["local_scan", "path_rewrite", "http_fallback_scan"]);
  const RELOCATE_HTTP_SCOPES = Object.freeze(["pass", "task"]);
  const RELOCATE_HTTP_METHODS = Object.freeze(["GET", "POST"]);
  const RELOCATE_FILE_FORMATS = Object.freeze(["json", "ndjson"]);
  const RELOCATE_MATCH_PROTOCOLS = Object.freeze(["bt", "http", "hls", "dash", "ftp", "sftp", "webdav", "s3"]);
  const RELOCATE_MATCH_STATES = Object.freeze(["seeding", "completed", "paused", "error:not_found"]);
  const RELOCATE_SECRET_ENV_RE = /^KAKERA_RELOCATE_SECRET_[A-Z0-9_]+$/;
  const RELOCATE_TASK_PLACEHOLDER_KEYS = new Set([
    "task.id",
    "task.name",
    "task.dir",
    "task.info_hash",
    "task.info_hash_upper",
    "task.category",
    "task.protocol",
  ]);
  const MAX_RELOCATE_RULES = 64;
  const MAX_RELOCATE_LOCATORS = 16;
  const MAX_RELOCATE_SECRET_ENV_BYTES = 128;
  const MAX_RELOCATE_RESPONSE_BYTES = 16 * MIB;
  const MAX_RELOCATE_NDJSON_LINES = 10000;
  const MAX_RELOCATE_TASK_HTTP_REQS = 500;
  const MAX_RELOCATE_SCAN_DEPTH = 32;
  const SENSITIVE_HEADER_SET = new Set([
    "authorization",
    "proxy-authorization",
    "cookie",
    "set-cookie",
    "x-api-key",
    "x-auth-token",
    "x-access-token",
    "x-session-token",
    "x-csrf-token",
    "x-xsrf-token",
    "x-amz-security-token",
    "x-secret",
    "x-rpc-secret",
  ]);

  function i18nKey(key) {
    return key;
  }

  function makeErrDesc(key, params, fallback) {
    return { key: key || "", params: params || null, fallback: fallback || "" };
  }

  function okResult(value) {
    return { ok: true, value, error: null };
  }

  function failResult(key, params, fallback) {
    return { ok: false, value: null, error: makeErrDesc(key, params, fallback) };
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

  function readConfigValue(valuesObj, dottedKey) {
    let node = valuesObj;
    for (const part of String(dottedKey || "").split(".")) {
      if (!node || typeof node !== "object" || !Object.prototype.hasOwnProperty.call(node, part)) {
        return undefined;
      }
      node = node[part];
    }
    return node;
  }

  function utf8ByteLength(str) {
    const s = String(str === undefined || str === null ? "" : str);
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(s).length;
    }
    return unescape(encodeURIComponent(s)).length;
  }

  function hasControlChars(str) {
    return /[\x00\r\n]/.test(String(str === undefined || str === null ? "" : str));
  }

  function hasAnyControlChar(str) {
    return /[\x00-\x1f\x7f]/.test(String(str === undefined || str === null ? "" : str));
  }

  function isRedactedValue(str) {
    if (typeof str !== "string") return false;
    return /\[redacted\]/i.test(str);
  }

  function hasDotDotSegment(p) {
    return String(p || "").split(/[\\/]/).some((seg) => seg === "..");
  }

  function isAbsolutePath(p) {
    const s = String(p || "");
    return s.startsWith("/") || /^[A-Za-z]:[\\/]/.test(s) || s.startsWith("\\\\");
  }

  function parseByteSize(raw) {
    if (typeof raw === "number") {
      return Number.isSafeInteger(raw) && raw >= 0 ? raw : null;
    }
    if (typeof raw !== "string") return null;
    if (hasAnyControlChar(raw)) return null;
    const trimmed = raw.trim();
    if (!trimmed) return null;
    const m = /^(\d+)([kKmMgG])?$/.exec(trimmed);
    if (!m) return null;
    const n = Number(m[1]);
    if (!Number.isSafeInteger(n) || n < 0) return null;
    const suffix = (m[2] || "").toUpperCase();
    const mult = suffix === "K" ? KIB : suffix === "M" ? MIB : suffix === "G" ? GIB : 1;
    const bytes = n * mult;
    return Number.isSafeInteger(bytes) ? bytes : null;
  }

  function parseGoDurationNs(raw) {
    if (typeof raw !== "string") return null;
    const s = raw.trim();
    if (!s) return null;
    if (s === "0") return 0;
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

  function parseIPv6Groups(ip) {
    const str = String(ip || "");
    if (!str || str.includes("%") || /\s/.test(str)) return null;
    const dblIdx = str.indexOf("::");
    if (dblIdx !== -1 && str.indexOf("::", dblIdx + 2) !== -1) {
      return null;
    }
    const hasCompression = dblIdx !== -1;
    const leftRaw = hasCompression ? str.slice(0, dblIdx) : str;
    const rightRaw = hasCompression ? str.slice(dblIdx + 2) : "";

    function parseHalf(half, allowIPv4Tail) {
      if (!half) return [];
      const tokens = half.split(":");
      const out = [];
      for (let i = 0; i < tokens.length; i++) {
        const tok = tokens[i];
        if (!tok) return null;
        if (tok.includes(".")) {
          if (!allowIPv4Tail || i !== tokens.length - 1 || !isValidIPv4(tok)) return null;
          const octets = tok.split(".").map(Number);
          out.push((octets[0] << 8) | octets[1], (octets[2] << 8) | octets[3]);
        } else {
          if (!/^[0-9a-fA-F]{1,4}$/.test(tok)) return null;
          out.push(parseInt(tok, 16));
        }
      }
      return out;
    }

    const left = parseHalf(leftRaw, !hasCompression);
    if (!left) return null;
    const right = hasCompression ? parseHalf(rightRaw, true) : [];
    if (!right) return null;

    if (hasCompression) {
      const missing = 8 - (left.length + right.length);
      if (missing < 1) return null;
      return left.concat(new Array(missing).fill(0), right);
    }
    return left.length === 8 ? left : null;
  }

  function isValidIPv6(ip) {
    return parseIPv6Groups(ip) !== null;
  }

  function isValidCIDR(raw) {
    const s = String(raw || "").trim();
    if (!s || hasAnyControlChar(s) || s.includes("%") || /\s/.test(s)) return false;
    const parts = s.split("/");
    if (parts.length !== 2) return false;
    const ipStr = parts[0];
    const prefixStr = parts[1];
    if (!/^(0|[1-9]\d{0,2})$/.test(prefixStr)) return false;
    const prefix = Number(prefixStr);
    if (isValidIPv4(ipStr)) return prefix >= 0 && prefix <= 32;
    if (isValidIPv6(ipStr)) return prefix >= 0 && prefix <= 128;
    return false;
  }

  function isValidIPOrCIDR(raw) {
    if (typeof raw !== "string") return false;
    if (!raw || raw.trim() !== raw || hasAnyControlChar(raw) || raw.includes("%") || /\s/.test(raw)) {
      return false;
    }
    if (!raw.includes("/")) {
      return isValidIPv4(raw) || isValidIPv6(raw);
    }
    return isValidCIDR(raw);
  }

  function isLoopbackListenAddr(listenAddr) {
    let host = String(listenAddr || "").trim();
    if (!host) return false;
    if (host.toLowerCase() === "localhost") return true;
    let bracketed = false;
    if (host.startsWith("[") && host.endsWith("]")) {
      host = host.slice(1, -1);
      bracketed = true;
    }
    const zoneIdx = host.indexOf("%");
    if (zoneIdx !== -1) host = host.slice(0, zoneIdx);
    if (isValidIPv4(host)) {
      if (bracketed) return false;
      return host.startsWith("127.");
    }
    const groups = parseIPv6Groups(host);
    if (!groups) return false;
    if (
      groups[0] === 0 && groups[1] === 0 && groups[2] === 0 && groups[3] === 0 &&
      groups[4] === 0 && groups[5] === 0 && groups[6] === 0 && groups[7] === 1
    ) {
      return true;
    }
    // ::ffff:127.x.y.z IPv4-mapped loopback
    if (
      groups[0] === 0 && groups[1] === 0 && groups[2] === 0 && groups[3] === 0 &&
      groups[4] === 0 && groups[5] === 0xffff && ((groups[6] >> 8) & 0xff) === 127
    ) {
      return true;
    }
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

  function isValidDomainSuffix(raw) {
    let norm = String(raw || "").trim().toLowerCase();
    if (norm.startsWith(".")) norm = norm.slice(1);
    if (norm.endsWith(".")) norm = norm.slice(0, -1);
    if (!norm) return false;
    if (norm.startsWith(".") || norm.endsWith(".") || norm.includes("..")) return false;
    if (/[ \t/:*?#@[\]]/.test(norm)) return false;
    return true;
  }

  function validateProxyUrl(raw, opts) {
    const allowEmpty = !opts || opts.allowEmpty !== false;
    const str = raw === undefined || raw === null ? "" : String(raw);
    const s = str.trim();
    if (!s) {
      if (allowEmpty) return okResult("");
      return failResult(
        i18nKey("cfg.err.proxyUrlRequired"),
        null,
        "Proxy URL is required when action is Proxy."
      );
    }
    if (hasControlChars(s) || /\s/.test(s)) {
      return failResult(
        i18nKey("cfg.err.invalidProxyUrl"),
        null,
        "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
      );
    }
    const sep = s.indexOf("://");
    if (sep <= 0 || !ALLOWED_PROXY_SCHEMES.has(s.slice(0, sep).toLowerCase() + ":")) {
      return failResult(
        i18nKey("cfg.err.invalidProxyUrl"),
        null,
        "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
      );
    }
    if (isRedactedValue(s)) {
      return failResult(
        i18nKey("cfg.err.redactedNotAllowed"),
        null,
        "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
      );
    }
    const after = s.slice(sep + 3);
    const slashIdx = after.search(/[/?#]/);
    const authority = slashIdx === -1 ? after : after.slice(0, slashIdx);
    const atIdx = authority.lastIndexOf("@");
    if (atIdx !== -1) {
      const userinfo = authority.slice(0, atIdx);
      if (/\[redacted\]|\*\*\*/i.test(userinfo)) {
        return failResult(
          i18nKey("cfg.err.redactedNotAllowed"),
          null,
          "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
        );
      }
      try {
        if (/\[redacted\]|\*\*\*/i.test(decodeURIComponent(userinfo))) {
          return failResult(
            i18nKey("cfg.err.redactedNotAllowed"),
            null,
            "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
          );
        }
      } catch (_) {
        return failResult(
          i18nKey("cfg.err.invalidProxyUrl"),
          null,
          "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
        );
      }
    }
    const hostPort = atIdx === -1 ? authority : authority.slice(atIdx + 1);
    if (!hostPort || hostPort === "[]") {
      return failResult(
        i18nKey("cfg.err.invalidProxyUrl"),
        null,
        "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
      );
    }
    const hpMatch = hostPort.startsWith("[")
      ? /^\[[^\]]+\](?::(\d+))?$/.exec(hostPort)
      : /^[^:]+(?::(\d+))?$/.exec(hostPort);
    if (!hpMatch) {
      return failResult(
        i18nKey("cfg.err.invalidProxyUrl"),
        null,
        "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
      );
    }
    if (hpMatch[1] !== undefined) {
      const port = Number(hpMatch[1]);
      if (!Number.isInteger(port) || port < 1 || port > 65535) {
        return failResult(
          i18nKey("cfg.err.invalidProxyUrl"),
          null,
          "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
        );
      }
    }
    try {
      const parsed = new URL("http://" + after);
      if (!parsed.hostname || (parsed.pathname && parsed.pathname !== "/") || parsed.search || parsed.hash) {
        return failResult(
          i18nKey("cfg.err.invalidProxyUrl"),
          null,
          "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
        );
      }
    } catch (_) {
      return failResult(
        i18nKey("cfg.err.invalidProxyUrl"),
        null,
        "Enter a valid proxy URL (http://, https://, socks5://, or socks5h://)."
      );
    }
    return okResult(s);
  }

  function validateProxyOverride(raw) {
    const str = raw === undefined || raw === null ? "" : String(raw);
    const trimmed = str.trim();
    if (!trimmed) return okResult("");
    if (trimmed === "direct") {
      if (str !== "direct") {
        return failResult(
          i18nKey("cfg.err.invalidProxyOverride"),
          null,
          'Enter "direct" or a valid proxy URL (http://, https://, socks5://, or socks5h://).'
        );
      }
      return okResult("direct");
    }
    if (str !== trimmed || hasAnyControlChar(str)) {
      return failResult(
        i18nKey("cfg.err.invalidProxyOverride"),
        null,
        'Enter "direct" or a valid proxy URL (http://, https://, socks5://, or socks5h://).'
      );
    }
    const res = validateProxyUrl(trimmed, { allowEmpty: false });
    if (!res.ok) {
      if (res.error && res.error.key === "cfg.err.redactedNotAllowed") {
        return res;
      }
      return failResult(
        i18nKey("cfg.err.invalidProxyOverride"),
        null,
        'Enter "direct" or a valid proxy URL (http://, https://, socks5://, or socks5h://).'
      );
    }
    return okResult(trimmed);
  }

  function validateSeedTime(raw) {
    const str = raw === undefined || raw === null ? "" : String(raw);
    if (hasAnyControlChar(str)) {
      return failResult(
        i18nKey("cfg.err.controlChars"),
        null,
        "Must not contain control characters or line breaks."
      );
    }
    const trimmed = str.trim();
    if (!trimmed) {
      return failResult(
        i18nKey("cfg.err.invalidSeedTime"),
        null,
        'Enter "unlimited" or a non-negative Go duration (e.g. 0s, 30m, 2h).'
      );
    }
    if (trimmed === "unlimited") {
      return okResult("unlimited");
    }
    if (trimmed === "0") {
      return failResult(
        i18nKey("cfg.err.invalidSeedTime"),
        null,
        'Enter "unlimited" or a non-negative Go duration (e.g. 0s, 30m, 2h).'
      );
    }
    const ns = parseGoDurationNs(trimmed);
    if (ns === null || ns < 0) {
      return failResult(
        i18nKey("cfg.err.invalidSeedTime"),
        null,
        'Enter "unlimited" or a non-negative Go duration (e.g. 0s, 30m, 2h).'
      );
    }
    return okResult(trimmed);
  }

  function validateCompatPathPrefix(rawValue) {
    const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
    if (isRedactedValue(str)) {
      return failResult(
        i18nKey("cfg.err.redactedNotAllowed"),
        null,
        "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
      );
    }
    if (str === "") {
      return okResult("");
    }
    if (hasAnyControlChar(str)) {
      return failResult(
        i18nKey("cfg.err.controlChars"),
        null,
        "Must not contain control characters or line breaks."
      );
    }
    if (utf8ByteLength(str) > 128) {
      return failResult(
        i18nKey("cfg.err.tooLong"),
        { max: 128 },
        "Exceeds maximum length of 128 bytes."
      );
    }
    if (!str.startsWith("/") || str.endsWith("/")) {
      return failResult(
        i18nKey("cfg.err.invalidPathPrefix"),
        null,
        "Leave empty for the default protocol path, or enter a URL path prefix like /compat/qbittorrent (starting with '/', no trailing '/', valid segments, and not colliding with reserved routes)."
      );
    }
    const segs = str.slice(1).split("/");
    for (const seg of segs) {
      if (!seg || seg === "." || seg === ".." || !COMPAT_PATH_SEGMENT_RE.test(seg)) {
        return failResult(
          i18nKey("cfg.err.invalidPathPrefix"),
          null,
          "Leave empty for the default protocol path, or enter a URL path prefix like /compat/qbittorrent (starting with '/', no trailing '/', valid segments, and not colliding with reserved routes)."
        );
      }
    }
    const lower = str.toLowerCase();
    for (const reserved of COMPAT_RESERVED_PREFIXES) {
      if (lower === reserved || lower.startsWith(reserved + "/")) {
        return failResult(
          i18nKey("cfg.err.invalidPathPrefix"),
          null,
          "Leave empty for the default protocol path, or enter a URL path prefix like /compat/qbittorrent (starting with '/', no trailing '/', valid segments, and not colliding with reserved routes)."
        );
      }
    }
    return okResult(str);
  }

  function hasCanonicalSlashShape(p) {
    return typeof p === "string" && p.length > 0 && p.startsWith("/") && !p.endsWith("/");
  }

  function compatPrefixesOverlap(a, b) {
    if (!hasCanonicalSlashShape(a) || !hasCanonicalSlashShape(b)) {
      return true;
    }
    const la = a.toLowerCase();
    const lb = b.toLowerCase();
    return la === lb || la.startsWith(lb + "/") || lb.startsWith(la + "/");
  }

  function compatEffectivePrefix(adapter, rawPrefix) {
    const str = rawPrefix === undefined || rawPrefix === null ? "" : String(rawPrefix);
    return str || COMPAT_INTRINSIC_ROUTES[adapter] || "";
  }

  function validateCompatPrefixesDisjoint(aria2PrefixOrObj, qbPrefix, trPrefix) {
    let a = aria2PrefixOrObj;
    let q = qbPrefix;
    let tr = trPrefix;
    if (aria2PrefixOrObj && typeof aria2PrefixOrObj === "object") {
      a = aria2PrefixOrObj.aria2;
      q = aria2PrefixOrObj.qbittorrent;
      tr = aria2PrefixOrObj.transmission;
    }
    const pairs = [
      ["compat.aria2.path_prefix", compatEffectivePrefix("aria2", a)],
      ["compat.qbittorrent.path_prefix", compatEffectivePrefix("qbittorrent", q)],
      ["compat.transmission.path_prefix", compatEffectivePrefix("transmission", tr)],
    ];
    const collisions = [];
    for (let i = 0; i < pairs.length; i++) {
      for (let j = i + 1; j < pairs.length; j++) {
        if (compatPrefixesOverlap(pairs[i][1], pairs[j][1])) {
          collisions.push([pairs[i][0], pairs[j][0]]);
        }
      }
    }
    return { ok: collisions.length === 0, collisions };
  }

  function validateCompatUsername(rawValue) {
    const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
    if (isRedactedValue(str)) {
      return failResult(
        i18nKey("cfg.err.redactedNotAllowed"),
        null,
        "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
      );
    }
    if (hasAnyControlChar(str)) {
      return failResult(
        i18nKey("cfg.err.controlChars"),
        null,
        "Must not contain control characters or line breaks."
      );
    }
    if (str.includes(":")) {
      return failResult(
        i18nKey("cfg.err.compatUsernameColon"),
        null,
        "Username must not contain ':'."
      );
    }
    const trimmed = str.trim();
    if (str !== "" && trimmed === "") {
      return failResult(
        i18nKey("cfg.err.whitespaceOnly"),
        null,
        "Value must not be whitespace-only."
      );
    }
    if (utf8ByteLength(trimmed) > 128) {
      return failResult(
        i18nKey("cfg.err.tooLong"),
        { max: 128 },
        "Exceeds maximum length of 128 bytes."
      );
    }
    return okResult(trimmed);
  }

  function validateFileSelection(raw) {
    const s = raw === undefined || raw === null ? "" : String(raw).trim();
    if (!s) {
      return failResult(i18nKey("cfg.err.required"), null, "This field is required.");
    }
    if (s.length > MAX_SELECTION_SPEC_LEN) {
      return failResult(
        i18nKey("cfg.err.invalidSelectFile"),
        null,
        "Use 0-based file indices or ranges (e.g. 0-4,7,8)."
      );
    }
    const parts = s.split(",");
    for (const part of parts) {
      const dashIdx = part.indexOf("-");
      if (dashIdx === -1) {
        if (!/^\d{1,8}$/.test(part)) {
          return failResult(
            i18nKey("cfg.err.invalidSelectFile"),
            null,
            "Use 0-based file indices or ranges (e.g. 0-4,7,8)."
          );
        }
        const idx = Number(part);
        if (!Number.isSafeInteger(idx) || idx < 0 || idx > MAX_SELECTABLE_FILE_INDEX) {
          return failResult(
            i18nKey("cfg.err.invalidSelectFile"),
            null,
            "Use 0-based file indices or ranges (e.g. 0-4,7,8)."
          );
        }
      } else {
        const loRaw = part.slice(0, dashIdx);
        const hiRaw = part.slice(dashIdx + 1);
        if (!/^\d{1,8}$/.test(loRaw) || !/^\d{1,8}$/.test(hiRaw)) {
          return failResult(
            i18nKey("cfg.err.invalidSelectFile"),
            null,
            "Use 0-based file indices or ranges (e.g. 0-4,7,8)."
          );
        }
        const lo = Number(loRaw);
        const hi = Number(hiRaw);
        if (
          !Number.isSafeInteger(lo) ||
          !Number.isSafeInteger(hi) ||
          lo < 0 ||
          hi > MAX_SELECTABLE_FILE_INDEX ||
          hi < lo
        ) {
          return failResult(
            i18nKey("cfg.err.invalidSelectFile"),
            null,
            "Use 0-based file indices or ranges (e.g. 0-4,7,8)."
          );
        }
      }
    }
    return okResult(s);
  }

  function validateChecksum(raw) {
    const s = raw === undefined || raw === null ? "" : String(raw).trim();
    const eqIdx = s.indexOf("=");
    if (eqIdx <= 0) {
      return failResult(
        i18nKey("cfg.err.invalidChecksum"),
        null,
        "Use 'TYPE=HEX' (md5, sha-1, sha-224, sha-256, sha-384, sha-512) with exact hex length."
      );
    }
    const algo = s.slice(0, eqIdx).toLowerCase();
    const hex = s.slice(eqIdx + 1);
    const expectedLen = CHECKSUM_HEX_LENGTHS[algo];
    if (!expectedLen || hex.length !== expectedLen || !/^[0-9a-fA-F]+$/.test(hex)) {
      return failResult(
        i18nKey("cfg.err.invalidChecksum"),
        null,
        "Use 'TYPE=HEX' (md5, sha-1, sha-224, sha-256, sha-384, sha-512) with exact hex length."
      );
    }
    return okResult(s);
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

  function validateHeadersText(raw, opts) {
    const serverHeaders = opts && Array.isArray(opts.serverHeaders) ? opts.serverHeaders : null;
    const allowRedactedPreserve = Boolean(opts && opts.allowRedactedPreserve && serverHeaders);
    const lines = Array.isArray(raw)
      ? raw.map((v) => String(v === undefined || v === null ? "" : v))
      : String(raw === undefined || raw === null ? "" : raw).split(/\r?\n/);

    const clean = [];
    for (const line of lines) {
      if (line.trim() === "") continue;
      if (utf8ByteLength(line) > MAX_STRING_BYTES) {
        return failResult(
          i18nKey("cfg.err.tooLong"),
          { max: MAX_STRING_BYTES },
          "Exceeds maximum length of " + MAX_STRING_BYTES + " bytes."
        );
      }
      if (hasControlChars(line)) {
        return failResult(
          i18nKey("cfg.err.controlChars"),
          null,
          "Must not contain control characters or line breaks."
        );
      }
      const colonIdx = line.indexOf(":");
      if (colonIdx <= 0) {
        return failResult(
          i18nKey("cfg.err.invalidHeader"),
          null,
          "Each header line must be 'Name: value' with a valid HTTP header name."
        );
      }
      const name = line.slice(0, colonIdx).trim();
      if (!HEADER_NAME_RE.test(name)) {
        return failResult(
          i18nKey("cfg.err.invalidHeader"),
          null,
          "Each header line must be 'Name: value' with a valid HTTP header name."
        );
      }
      clean.push(line);
    }

    const redactedCounts = new Map();
    for (const line of clean) {
      if (isRedactedValue(line)) {
        redactedCounts.set(line, (redactedCounts.get(line) || 0) + 1);
      }
    }
    if (redactedCounts.size > 0) {
      if (!allowRedactedPreserve) {
        return failResult(
          i18nKey("cfg.err.redactedNotAllowed"),
          null,
          "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
        );
      }
      for (const [line, count] of redactedCounts.entries()) {
        if (count > 1) {
          return failResult(
            i18nKey("cfg.err.redactedNotAllowed"),
            null,
            "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
          );
        }
        let srvMatches = 0;
        for (const srvLine of serverHeaders) {
          if (String(srvLine) === line) srvMatches++;
        }
        if (srvMatches !== 1) {
          return failResult(
            i18nKey("cfg.err.redactedNotAllowed"),
            null,
            "Modified values must not contain [REDACTED]. Enter a real value or clear the field."
          );
        }
      }
    }
    return okResult(clean);
  }

  // --- Structured JSON Validators (4 json fields) ---

  function normalizeProxyKind(kind) {
    const k = String(kind || "").toLowerCase().trim();
    if (k === "domain-suffix") return "domain_suffix";
    if (PROXY_KINDS.includes(k)) return k;
    return "domain_suffix";
  }

  function normalizeProxyAction(action) {
    const a = String(action || "").toLowerCase().trim();
    return PROXY_ACTIONS.includes(a) ? a : "direct";
  }

  function toProxyRulesDraft(raw) {
    if (!Array.isArray(raw)) return [];
    return raw.map((r) => {
      const kind = normalizeProxyKind(r && r.kind);
      const pattern = kind === "default" ? "" : (r && r.pattern ? String(r.pattern) : "");
      const action = normalizeProxyAction(r && r.action);
      const proxyUrl = action === "direct" ? "" : (r && r.proxy_url ? String(r.proxy_url) : "");
      const hasSavedCredentials = Boolean(
        r && r.hasSavedCredentials !== undefined
          ? r.hasSavedCredentials
          : action === "proxy" && isRedactedValue(proxyUrl)
      );
      const savedRedactedUrl =
        r && r.savedRedactedUrl !== undefined
          ? String(r.savedRedactedUrl)
          : hasSavedCredentials
            ? proxyUrl
            : "";
      const replacingCredentials = Boolean(r && r.replacingCredentials);
      return {
        kind,
        pattern,
        action,
        proxy_url: proxyUrl,
        hasSavedCredentials,
        savedRedactedUrl,
        replacingCredentials,
      };
    });
  }

  function canonicalizeProxyRule(r) {
    const kind = normalizeProxyKind(r && r.kind);
    const action = normalizeProxyAction(r && r.action);
    const preserving = Boolean(
      action === "proxy" &&
        r &&
        r.hasSavedCredentials &&
        !r.replacingCredentials &&
        r.savedRedactedUrl &&
        String(r.proxy_url || "") === String(r.savedRedactedUrl)
    );
    return {
      kind,
      pattern: kind === "default" ? "" : String((r && r.pattern) || "").trim(),
      action,
      proxy_url:
        action === "direct"
          ? ""
          : preserving
            ? String(r.savedRedactedUrl)
            : String((r && r.proxy_url) || "").trim(),
    };
  }

  function validateProxyRuleRow(rule, rowNum) {
    const r = rule || {};
    if (
      hasControlChars(r.kind) ||
      hasControlChars(r.pattern) ||
      hasControlChars(r.action) ||
      hasControlChars(r.proxy_url)
    ) {
      return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
    }
    const kind = String(r.kind || "").trim().toLowerCase();
    if (!PROXY_KINDS.includes(kind)) {
      return failResult(i18nKey("cfg.err.proxyInvalidKind"), { row: rowNum }, "Rule " + rowNum + ": select a valid match kind.");
    }
    const pattern = String(r.pattern || "").trim();
    if (kind === "default") {
      if (pattern !== "") {
        return failResult(i18nKey("cfg.err.proxyDefaultPattern"), { row: rowNum }, "Rule " + rowNum + ": pattern must be empty for a default rule.");
      }
    } else if (!pattern) {
      return failResult(i18nKey("cfg.err.proxyPatternRequired"), { row: rowNum }, "Rule " + rowNum + ": pattern is required.");
    } else if (kind === "cidr" && !isValidCIDR(pattern)) {
      return failResult(i18nKey("cfg.err.proxyInvalidCidr"), { row: rowNum }, "Rule " + rowNum + ": enter a valid CIDR prefix (e.g. 10.0.0.0/8).");
    } else if (kind === "domain_suffix" && !isValidDomainSuffix(pattern)) {
      return failResult(i18nKey("cfg.err.proxyInvalidDomainSuffix"), { row: rowNum }, "Rule " + rowNum + ": enter a valid domain suffix (e.g. example.com).");
    }
    const action = String(r.action || "").trim().toLowerCase();
    if (!PROXY_ACTIONS.includes(action)) {
      return failResult(i18nKey("cfg.err.proxyInvalidAction"), { row: rowNum }, "Rule " + rowNum + ": action must be direct or proxy.");
    }
    const urlStr = String(r.proxy_url || "").trim();
    if (action === "direct") {
      if (urlStr !== "") {
        return failResult(i18nKey("cfg.err.proxyDirectUrl"), { row: rowNum }, "Rule " + rowNum + ": proxy URL must be empty when action is Direct.");
      }
      return okResult({ kind, pattern, action, proxy_url: "" });
    }
    const preserving = Boolean(
      r.hasSavedCredentials && !r.replacingCredentials && r.savedRedactedUrl && urlStr === String(r.savedRedactedUrl)
    );
    if (preserving) {
      if (!urlStr) {
        return failResult(i18nKey("cfg.err.proxyUrlRequired"), { row: rowNum }, "Rule " + rowNum + ": proxy URL is required when action is Proxy.");
      }
      return okResult({ kind, pattern, action, proxy_url: urlStr });
    }
    const urlRes = validateProxyUrl(urlStr, { allowEmpty: false });
    if (!urlRes.ok) {
      return urlRes;
    }
    return okResult({ kind, pattern, action, proxy_url: urlRes.value });
  }

  function validateProxyRules(rawValue) {
    const rows = Array.isArray(rawValue) ? rawValue : [];
    const out = [];
    for (let i = 0; i < rows.length; i++) {
      const res = validateProxyRuleRow(rows[i], i + 1);
      if (!res.ok) return res;
      out.push(res.value);
    }
    return okResult(out);
  }

  function parseClockMinute(raw, allow2400) {
    if (typeof raw !== "string" || hasControlChars(raw)) return null;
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

  function validateScheduleWindows(rawValue) {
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
        return failResult(i18nKey("cfg.err.windowInvalidStart"), { row: rowNum }, "Window " + rowNum + ": start time must be HH:MM (00:00-23:59).");
      }
      const endMin = parseClockMinute(endStr, true);
      if (endMin === null) {
        return failResult(i18nKey("cfg.err.windowInvalidEnd"), { row: rowNum }, "Window " + rowNum + ": end time must be HH:MM (00:00-24:00).");
      }
      if (startMin === endMin) {
        return failResult(i18nKey("cfg.err.windowSameTime"), { row: rowNum }, "Window " + rowNum + ": start and end times must differ.");
      }
      if (hasControlChars(String(row.limit ?? ""))) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      const parsedLimit = parseByteSize(limitStr);
      if (!limitStr || parsedLimit === null || parsedLimit < 0) {
        return failResult(i18nKey("cfg.err.windowInvalidLimit"), { row: rowNum }, "Window " + rowNum + ": limit must be 0 or a byte rate (e.g. 512K, 2M, 1G).");
      }
      out.push({
        days: normalizeWeekdays(row.days),
        start: startStr,
        end: endStr,
        limit: limitStr,
      });
    }
    return okResult(out);
  }

  function toWebhookDraft(raw) {
    if (!Array.isArray(raw)) return [];
    return raw.map((wh) => {
      const url = wh && wh.url !== undefined && wh.url !== null ? String(wh.url) : "";
      const rawSecret = wh && wh.secret !== undefined && wh.secret !== null ? String(wh.secret) : "";
      const origHasSecret = rawSecret === "[REDACTED]";
      const headers = [];
      if (wh && wh.headers && typeof wh.headers === "object" && !Array.isArray(wh.headers)) {
        for (const k of Object.keys(wh.headers).sort()) {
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

  function validateWebhooks(rawValue, serverWebhooks) {
    const rows = Array.isArray(rawValue) ? rawValue : [];
    const srv = Array.isArray(serverWebhooks) ? serverWebhooks : [];
    const out = [];
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const rowNum = i + 1;
      const rawUrl = String(row.url ?? "");
      if (hasControlChars(rawUrl)) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      const trimmedUrl = rawUrl.trim();
      if (isRedactedValue(trimmedUrl)) {
        return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
      }
      if (!trimmedUrl || !isValidHttpUrl(trimmedUrl)) {
        return failResult(i18nKey("cfg.err.webhookInvalidUrl"), { row: rowNum }, "Webhook " + rowNum + ": enter a valid http:// or https:// URL.");
      }

      const canPreserve = canPreserveWebhookRedacted(row, rows, srv);
      let secretOut = "";
      if (row.secretMode === "keep" || (row.secretMode === "replace" && String(row.secret ?? "") === "")) {
        if (!row.origHasSecret || !canPreserve) {
          return failResult(i18nKey("cfg.err.webhookReenterCredentials"), { row: rowNum }, "Webhook " + rowNum + ": URL changed or is duplicated; re-enter or clear saved credentials.");
        }
        secretOut = "[REDACTED]";
      } else if (row.secretMode === "clear") {
        secretOut = "";
      } else {
        const s = String(row.secret ?? "");
        if (hasControlChars(s)) {
          return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
        }
        if (isRedactedValue(s)) {
          return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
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
        if (!trimmedName || hasControlChars(rawName) || rawName.includes(":")) {
          return failResult(i18nKey("cfg.err.webhookInvalidHeaderName"), { row: rowNum }, "Webhook " + rowNum + ": header name must be non-empty and must not contain ':' or control characters.");
        }
        if (isRedactedValue(trimmedName)) {
          return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
        }
        const normName = trimmedName.toLowerCase();
        if (seenHeaderNorm.has(normName)) {
          return failResult(i18nKey("cfg.err.webhookDuplicateHeader"), { row: rowNum }, "Webhook " + rowNum + ": duplicate header name (case-insensitive).");
        }
        seenHeaderNorm.add(normName);

        let valOut = "";
        if (hdr.valueMode === "keep" || (hdr.valueMode === "replace" && String(hdr.value ?? "") === "")) {
          if (!canPreserveHeaderRedacted(hdr, headersArr, row, rows, srv)) {
            return failResult(i18nKey("cfg.err.webhookHeaderReenter"), { row: rowNum }, "Webhook " + rowNum + ": re-enter or clear the redacted header value after renaming it or changing the URL.");
          }
          valOut = "[REDACTED]";
        } else if (hdr.valueMode === "clear") {
          valOut = "";
        } else {
          const v = String(hdr.value ?? "");
          if (hasControlChars(v)) {
            return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
          }
          if (isRedactedValue(v)) {
            return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
          }
          valOut = v;
        }
        headersOut[trimmedName] = valOut;
      }

      const timeoutStr = String(row.timeout ?? "").trim();
      if (hasControlChars(String(row.timeout ?? ""))) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      const timeoutNs = parseGoDurationNs(timeoutStr);
      if (!timeoutStr || timeoutNs === null || timeoutNs <= 0) {
        return failResult(i18nKey("cfg.err.webhookInvalidTimeout"), { row: rowNum }, "Webhook " + rowNum + ": timeout must be a positive Go duration (e.g. 10s).");
      }

      const waitStr = String(row.retry_base_wait ?? "").trim();
      if (hasControlChars(String(row.retry_base_wait ?? ""))) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      const waitNs = parseGoDurationNs(waitStr);
      if (!waitStr || waitNs === null || waitNs <= 0) {
        return failResult(i18nKey("cfg.err.webhookInvalidRetryWait"), { row: rowNum }, "Webhook " + rowNum + ": retry base wait must be a positive Go duration (e.g. 500ms).");
      }

      const retriesStr = String(row.max_retries ?? "").trim();
      let hasMaxRetries = false;
      let retriesNum = 0;
      if (retriesStr !== "") {
        if (!/^\d+$/.test(retriesStr)) {
          return failResult(i18nKey("cfg.err.webhookInvalidRetries"), { row: rowNum }, "Webhook " + rowNum + ": max retries must be an integer between 0 and 100, or blank for default.");
        }
        retriesNum = Number(retriesStr);
        if (!Number.isSafeInteger(retriesNum) || retriesNum < 0 || retriesNum > 100) {
          return failResult(i18nKey("cfg.err.webhookInvalidRetries"), { row: rowNum }, "Webhook " + rowNum + ": max retries must be an integer between 0 and 100, or blank for default.");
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
    return okResult(out);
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
    if (isUNC) cleaned = "//" + stack.join("/");
    else if (isAbs) cleaned = "/" + stack.join("/");
    else cleaned = stack.length > 0 ? stack.join("/") : ".";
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
      return failResult(i18nKey("cfg.err.watchDirTooMany"), { max: MAX_WATCH_DIRS }, "At most " + MAX_WATCH_DIRS + " watch directories are allowed.");
    }
    const seenIds = new Set();
    const seenPaths = new Set();
    const out = [];
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const rowNum = i + 1;
      const rawId = String(row.id ?? "");
      if (hasAnyControlChar(rawId)) {
        return failResult(i18nKey("cfg.err.watchDirInvalidId"), { row: rowNum }, "Watch Directory " + rowNum + ": ID must be non-empty and contain only letters, digits, '.', '_', or '-'.");
      }
      const id = rawId.trim();
      if (!isValidWatchDirId(id)) {
        return failResult(i18nKey("cfg.err.watchDirInvalidId"), { row: rowNum }, "Watch Directory " + rowNum + ": ID must be non-empty and contain only letters, digits, '.', '_', or '-'.");
      }
      if (seenIds.has(id)) {
        return failResult(i18nKey("cfg.err.watchDirDuplicateId"), { row: rowNum }, "Watch Directory " + rowNum + ": duplicate ID.");
      }
      seenIds.add(id);

      const rawPath = String(row.path ?? "");
      const pathTrimmed = rawPath.trim();
      if (hasAnyControlChar(rawPath) || !pathTrimmed) {
        return failResult(i18nKey("cfg.err.watchDirEmptyPath"), { row: rowNum }, "Watch Directory " + rowNum + ": directory path must be non-empty without control characters.");
      }
      const pathKey = normalizeWatchDirPathKey(pathTrimmed);
      if (seenPaths.has(pathKey)) {
        return failResult(i18nKey("cfg.err.watchDirDuplicatePath"), { row: rowNum }, "Watch Directory " + rowNum + ": duplicate directory path.");
      }
      seenPaths.add(pathKey);

      const rawSaveDir = String(row.save_dir ?? "");
      const saveDir = rawSaveDir.trim();
      if (rawSaveDir !== "" && (hasAnyControlChar(rawSaveDir) || saveDir === "")) {
        return failResult(i18nKey("cfg.err.watchDirInvalidSaveDir"), { row: rowNum }, "Watch Directory " + rowNum + ": save directory must not be whitespace-only or contain control characters.");
      }

      const rawCategory = String(row.category ?? "");
      if (rawCategory !== "" && !isValidCategoryName(rawCategory)) {
        return failResult(i18nKey("cfg.err.watchDirInvalidCategory"), { row: rowNum }, "Watch Directory " + rowNum + ": invalid category name.");
      }

      const rawTags = parseWatchDirStringTokens(row.tags);
      const tags = [];
      for (const tag of rawTags) {
        if (!isValidTagName(tag)) {
          return failResult(i18nKey("cfg.err.watchDirInvalidTag"), { row: rowNum }, "Watch Directory " + rowNum + ": invalid tag name (must be non-empty, <= 64 bytes, no commas or control characters).");
        }
        if (!tags.includes(tag)) tags.push(tag);
      }
      if (tags.length > MAX_TAGS_PER_TASK) {
        return failResult(i18nKey("cfg.err.watchDirTooManyTags"), { row: rowNum, max: MAX_TAGS_PER_TASK }, "Watch Directory " + rowNum + ": at most " + MAX_TAGS_PER_TASK + " tags are allowed.");
      }

      const rawOnSuccess = String(row.on_success ?? "");
      if (hasAnyControlChar(rawOnSuccess)) {
        return failResult(i18nKey("cfg.err.watchDirInvalidOnSuccess"), { row: rowNum }, "Watch Directory " + rowNum + ": on_success must be rename, move, delete, or keep.");
      }
      const onSuccess = rawOnSuccess === "" ? "rename" : rawOnSuccess.trim().toLowerCase();
      if (!WATCH_ON_SUCCESS_OPTIONS.includes(onSuccess)) {
        return failResult(i18nKey("cfg.err.watchDirInvalidOnSuccess"), { row: rowNum }, "Watch Directory " + rowNum + ": on_success must be rename, move, delete, or keep.");
      }

      const rawOnError = String(row.on_error ?? "");
      if (hasAnyControlChar(rawOnError)) {
        return failResult(i18nKey("cfg.err.watchDirInvalidOnError"), { row: rowNum }, "Watch Directory " + rowNum + ": on_error must be rename, move, or keep.");
      }
      const onError = rawOnError === "" ? "rename" : rawOnError.trim().toLowerCase();
      if (!WATCH_ON_ERROR_OPTIONS.includes(onError)) {
        return failResult(i18nKey("cfg.err.watchDirInvalidOnError"), { row: rowNum }, "Watch Directory " + rowNum + ": on_error must be rename, move, or keep.");
      }

      const rawPatternsInput = parseWatchDirStringTokens(row.patterns);
      const patterns = [];
      if (rawPatternsInput.length === 0) {
        patterns.push(...DEFAULT_WATCH_DIR_PATTERNS);
      } else {
        for (const p of rawPatternsInput) {
          const norm = p.toLowerCase();
          if (!isValidWatchDirPattern(norm)) {
            return failResult(i18nKey("cfg.err.watchDirInvalidPattern"), { row: rowNum }, "Watch Directory " + rowNum + ": each pattern must be a valid file extension starting with '.' (e.g. .torrent).");
          }
          if (!patterns.includes(norm)) patterns.push(norm);
        }
      }
      if (patterns.length > MAX_WATCH_DIR_PATTERNS) {
        return failResult(i18nKey("cfg.err.watchDirTooManyPatterns"), { row: rowNum, max: MAX_WATCH_DIR_PATTERNS }, "Watch Directory " + rowNum + ": at most " + MAX_WATCH_DIR_PATTERNS + " patterns are allowed.");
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
    return okResult(out);
  }

  function isSensitiveHeaderName(name) {
    return SENSITIVE_HEADER_SET.has(String(name || "").trim().toLowerCase());
  }

  function isValidRelocateAbsDir(p) {
    const s = String(p ?? "");
    if (!s || s.trim() === "" || hasAnyControlChar(s)) return false;
    const isPosix = s.startsWith("/");
    const isWin = /^[A-Za-z]:[\\/]/.test(s);
    if (!isPosix && !isWin) return false;
    if (s.startsWith("\\\\") || s.startsWith("//")) return false;
    const segs = isWin ? s.slice(3).split(/[\\/]/) : s.slice(1).split("/");
    for (const seg of segs) {
      if (seg === "." || seg === "..") return false;
    }
    return true;
  }

  function isValidRelocateAbsFile(p) {
    const s = String(p ?? "");
    if (!isValidRelocateAbsDir(s)) return false;
    if (s.endsWith("/") || (/^[A-Za-z]:[\\/]/.test(s) && s.endsWith("\\"))) return false;
    if (s === "/" || (/^[A-Za-z]:[\\/]$/.test(s))) return false;
    return true;
  }

  function hasRelocateTaskPlaceholder(str) {
    let rest = String(str ?? "");
    while (rest.length > 0) {
      const start = rest.indexOf("{{");
      if (start < 0) return false;
      const after = rest.slice(start + 2);
      const end = after.indexOf("}}");
      if (end < 0) return false;
      if (RELOCATE_TASK_PLACEHOLDER_KEYS.has(after.slice(0, end).trim())) return true;
      rest = after.slice(end + 2);
    }
    return false;
  }

  function jsonNodeHasRelocateTaskPlaceholder(node, depth) {
    if (depth > 64) return false;
    if (typeof node === "string") return hasRelocateTaskPlaceholder(node);
    if (Array.isArray(node)) {
      return node.some((el) => jsonNodeHasRelocateTaskPlaceholder(el, depth + 1));
    }
    if (node && typeof node === "object") {
      return Object.values(node).some((el) => jsonNodeHasRelocateTaskPlaceholder(el, depth + 1));
    }
    return false;
  }

  function isValidRelocateHttpUrl(raw) {
    const s = String(raw ?? "");
    if (!s || hasAnyControlChar(s) || s.trim() !== s) return false;
    const sep = s.indexOf("://");
    if (sep <= 0) return false;
    const scheme = s.slice(0, sep).toLowerCase();
    if (scheme !== "http" && scheme !== "https") return false;
    const rest = s.slice(sep + 3);
    const authEnd = rest.search(/[/?#]/);
    const authority = authEnd < 0 ? rest : rest.slice(0, authEnd);
    if (!authority || authority.includes("{{") || authority.includes("}}") || authority.includes("@")) return false;
    try {
      const u = new URL(s);
      if (!u.hostname || u.username || u.password) return false;
      if (u.search.includes("{{") || u.search.includes("}}") || u.hash.includes("{{") || u.hash.includes("}}")) return false;
      return true;
    } catch (_) {
      return false;
    }
  }

  function kvMapToRows(obj) {
    if (!obj || typeof obj !== "object" || Array.isArray(obj)) return [];
    return Object.keys(obj)
      .sort()
      .map((k) => ({ key: k, value: obj[k] === undefined || obj[k] === null ? "" : String(obj[k]) }));
  }

  function headerMapToDraftRows(headers, serverHeaders) {
    if (!headers || typeof headers !== "object" || Array.isArray(headers)) return [];
    const srvMap = serverHeaders && typeof serverHeaders === "object" && !Array.isArray(serverHeaders) ? serverHeaders : null;
    return Object.keys(headers)
      .sort()
      .map((k) => {
        const v = headers[k] === undefined || headers[k] === null ? "" : String(headers[k]);
        const norm = k.trim().toLowerCase();
        const isRed = v === "[REDACTED]" && isSensitiveHeaderName(k);
        let origRedacted = isRed;
        if (srvMap && isRed) {
          origRedacted = Object.keys(srvMap).some((sk) => sk.trim().toLowerCase() === norm && srvMap[sk] === "[REDACTED]");
        }
        return {
          name: k,
          origName: norm,
          origRedacted,
          value: isRed ? "" : v,
          valueMode: isRed ? "keep" : "plain",
        };
      });
  }

  function makeEmptyRelocateLocator(type) {
    const t = RELOCATE_LOCATOR_TYPES.includes(type) ? type : "local_scan";
    return {
      type: t,
      origIndex: -1,
      from_prefix: "",
      to_prefix: "",
      match_regex: "",
      replace: "",
      dirs: "",
      scope: "pass",
      method: "GET",
      url: "",
      query: [],
      query_env: [],
      headers: [],
      header_env: [],
      body_json_text: "",
      timeout: "",
      max_response_bytes: "",
      max_requests_per_pass: "",
      allow_redirects: false,
      path: "",
      format: "json",
      max_bytes: "",
      max_lines: "",
      extract_spec_text: t === "http_json" || t === "file_json" ? JSON.stringify({ extract: [{ path: "destination" }] }, null, 2) : "",
      path_maps: [],
      allowed_roots: "",
      strip_file_suffixes: true,
      roots: "",
      max_depth: "",
      ignore_dirs: "",
    };
  }

  function makeEmptyRelocateRule(idx) {
    return {
      id: "relocate-" + (Number(idx || 0) + 1),
      origId: "",
      enabled: true,
      source_prefixes: "",
      protocols: ["bt"],
      states: ["seeding", "error:not_found"],
      categories: "",
      tags: "",
      source_check: "any_missing",
      verify_mode: "auto",
      settle_delay: "",
      locators: [makeEmptyRelocateLocator("local_scan")],
      auto_resume: true,
      resume: true,
      dry_run: false,
    };
  }

  function uniqueRelocateRuleId(baseId, existingRules) {
    let clean = String(baseId ?? "").trim().replace(/[^a-zA-Z0-9._-]+/g, "-");
    if (!clean || clean === "." || clean === "..") clean = "relocate-rule";
    if (clean.length > 64) clean = clean.slice(0, 64);
    const used = new Set((Array.isArray(existingRules) ? existingRules : []).map((r) => String((r && r.id) ?? "").trim()).filter(Boolean));
    if (!used.has(clean)) return clean;
    for (let n = 2; n <= 1000; n++) {
      const suffix = "-" + String(n);
      let prefix = clean.slice(0, Math.max(1, 64 - suffix.length));
      if (prefix === "." || prefix === "..") prefix = "rule";
      if (!used.has(prefix + suffix)) return prefix + suffix;
    }
    return clean;
  }

  function makeRelocatePresetRule(presetId, existingRules) {
    const kind = RELOCATE_PRESETS.includes(presetId) ? presetId : "local_scan";
    if (kind === "path_rewrite") {
      return Object.assign(makeEmptyRelocateRule(0), {
        id: uniqueRelocateRuleId("rewrite-relocate", existingRules),
        source_prefixes: "/downloads/staging",
        locators: [Object.assign(makeEmptyRelocateLocator("path_rewrite"), { from_prefix: "/downloads/staging", to_prefix: "/data/archive", allowed_roots: "/data/archive" })],
        dry_run: true,
      });
    }
    if (kind === "http_fallback_scan") {
      return Object.assign(makeEmptyRelocateRule(0), {
        id: uniqueRelocateRuleId("http-scan-relocate", existingRules),
        source_prefixes: "/downloads/incoming",
        locators: [
          Object.assign(makeEmptyRelocateLocator("http_json"), {
            url: "https://service.example/transfers/done",
            header_env: [{ key: "Authorization", value: "KAKERA_RELOCATE_SECRET_SERVICE" }],
            extract_spec_text: JSON.stringify({ items_path: "items", extract: [{ path: "destination" }] }, null, 2),
            path_maps: [{ from: "/remote", to: "/data/library" }],
          }),
          Object.assign(makeEmptyRelocateLocator("local_scan"), { roots: "/data/library", max_depth: "4" }),
        ],
        dry_run: true,
      });
    }
    return Object.assign(makeEmptyRelocateRule(0), {
      id: uniqueRelocateRuleId("scan-relocate", existingRules),
      source_prefixes: "/downloads/incoming",
      locators: [Object.assign(makeEmptyRelocateLocator("local_scan"), { roots: "/data/library", max_depth: "6", ignore_dirs: "@eaDir, .Recycle.Bin, #recycle" })],
      dry_run: true,
    });
  }

  function parseRelocateImportJson(rawText, existingRules) {
    const invalid = () =>
      failResult(
        i18nKey("cfg.ui.relocateImportJsonInvalid"),
        null,
        "Enter a valid relocate rule JSON object or non-empty array with non-empty id and locators."
      );
    const trimmed = String(rawText ?? "").trim();
    if (!trimmed) return invalid();
    let parsed;
    try {
      parsed = JSON.parse(trimmed);
    } catch (_) {
      return invalid();
    }
    const items = Array.isArray(parsed) ? parsed : parsed && typeof parsed === "object" ? [parsed] : null;
    if (!items || items.length === 0) return invalid();
    const existing = Array.isArray(existingRules) ? existingRules : [];
    if (existing.length + items.length > MAX_RELOCATE_RULES) {
      return failResult(i18nKey("cfg.err.relocateTooManyRules"), { max: MAX_RELOCATE_RULES }, "At most " + MAX_RELOCATE_RULES + " relocate rules are allowed.");
    }
    const seen = existing.slice();
    const rules = [];
    const wireRules = [];
    const renamedIds = [];
    for (const el of items) {
      if (!el || typeof el !== "object" || Array.isArray(el) || typeof el.id !== "string" || !el.id.trim() || !Array.isArray(el.locators) || el.locators.length === 0) {
        return invalid();
      }
      const origId = el.id.trim();
      const uniqueId = uniqueRelocateRuleId(origId, seen);
      if (uniqueId !== origId) renamedIds.push({ from: origId, to: uniqueId });
      const wireClone = cloneValue(el);
      wireClone.id = uniqueId;
      const draftRule = toRelocateRulesDraft([wireClone], [])[0];
      seen.push(draftRule);
      rules.push(draftRule);
      wireRules.push(wireClone);
    }
    return { ok: true, rules, wireRules, renamedIds };
  }

  function toRelocateLocatorDraft(loc, locIdx, srvRule) {
    const l = loc && typeof loc === "object" ? loc : {};
    const type = typeof l.type === "string" && l.type ? l.type : "local_scan";
    const srvLoc = srvRule && Array.isArray(srvRule.locators) && srvRule.locators[locIdx] ? srvRule.locators[locIdx] : null;
    const srvHeaders = srvLoc && srvLoc.type === "http_json" ? srvLoc.headers : null;
    return {
      type,
      origIndex: locIdx,
      from_prefix: l.from_prefix !== undefined && l.from_prefix !== null ? String(l.from_prefix) : "",
      to_prefix: l.to_prefix !== undefined && l.to_prefix !== null ? String(l.to_prefix) : "",
      match_regex: l.match_regex !== undefined && l.match_regex !== null ? String(l.match_regex) : "",
      replace: l.replace !== undefined && l.replace !== null ? String(l.replace) : "",
      dirs: Array.isArray(l.dirs) ? l.dirs.map((d) => String(d ?? "")).join("\n") : "",
      scope: l.scope ? String(l.scope) : "pass",
      method: l.method ? String(l.method).toUpperCase() : "GET",
      url: l.url !== undefined && l.url !== null ? String(l.url) : "",
      query: kvMapToRows(l.query),
      query_env: kvMapToRows(l.query_env),
      headers: headerMapToDraftRows(l.headers, srvHeaders),
      header_env: kvMapToRows(l.header_env),
      body_json_text: l.body_json !== undefined && l.body_json !== null ? JSON.stringify(l.body_json, null, 2) : "",
      timeout: l.timeout !== undefined && l.timeout !== null ? String(l.timeout) : "",
      max_response_bytes: l.max_response_bytes ? String(l.max_response_bytes) : "",
      max_requests_per_pass: l.max_requests_per_pass ? String(l.max_requests_per_pass) : "",
      allow_redirects: Boolean(l.allow_redirects),
      path: l.path !== undefined && l.path !== null ? String(l.path) : "",
      format: l.format ? String(l.format) : "json",
      max_bytes: l.max_bytes ? String(l.max_bytes) : "",
      max_lines: l.max_lines ? String(l.max_lines) : "",
      extract_spec_text: l.extract_spec !== undefined && l.extract_spec !== null ? JSON.stringify(l.extract_spec, null, 2) : "",
      path_maps: Array.isArray(l.path_maps)
        ? l.path_maps.map((m) => ({
            from: m && m.from !== undefined && m.from !== null ? String(m.from) : "",
            to: m && m.to !== undefined && m.to !== null ? String(m.to) : "",
          }))
        : [],
      allowed_roots: Array.isArray(l.allowed_roots) ? l.allowed_roots.map((r) => String(r ?? "")).join("\n") : "",
      strip_file_suffixes: l.strip_file_suffixes !== false,
      roots: Array.isArray(l.roots) ? l.roots.map((r) => String(r ?? "")).join("\n") : "",
      max_depth: l.max_depth !== undefined && l.max_depth !== null ? String(l.max_depth) : "",
      ignore_dirs: Array.isArray(l.ignore_dirs) ? l.ignore_dirs.map((d) => String(d ?? "")).join(", ") : "",
    };
  }

  function toRelocateRulesDraft(raw, serverRules) {
    if (!Array.isArray(raw)) return [];
    const srvList = Array.isArray(serverRules) ? serverRules : raw;
    return raw.map((r) => {
      const rule = r && typeof r === "object" ? r : {};
      const id = rule.id !== undefined && rule.id !== null ? String(rule.id) : "";
      const srvRule = srvList.find((sr) => sr && String(sr.id || "") === id) || null;
      const match = rule.match && typeof rule.match === "object" ? rule.match : {};
      const action = rule.action && typeof rule.action === "object" ? rule.action : {};
      const locs = Array.isArray(rule.locators) ? rule.locators : [];
      return {
        id,
        origId: srvRule ? id : "",
        enabled: rule.enabled !== false,
        source_prefixes: Array.isArray(match.source_prefixes) ? match.source_prefixes.map((s) => String(s ?? "")).join("\n") : "",
        protocols: Array.isArray(match.protocols) && match.protocols.length > 0 ? match.protocols.map(String) : ["bt"],
        states: Array.isArray(match.states) && match.states.length > 0 ? match.states.map(String) : ["seeding", "error:not_found"],
        categories: Array.isArray(match.categories) ? match.categories.map((c) => String(c ?? "")).join(", ") : "",
        tags: Array.isArray(match.tags) ? match.tags.map((tg) => String(tg ?? "")).join(", ") : "",
        source_check: rule.source_check ? String(rule.source_check) : "any_missing",
        verify_mode: rule.verify_mode ? String(rule.verify_mode) : "auto",
        settle_delay: rule.settle_delay !== undefined && rule.settle_delay !== null ? String(rule.settle_delay) : "",
        locators: locs.map((loc, idx) => toRelocateLocatorDraft(loc, idx, srvRule)),
        auto_resume: action.auto_resume !== false,
        resume: action.resume !== false,
        dry_run: Boolean(action.dry_run),
      };
    });
  }

  function isRelocateDraftRuleShape(rule) {
    return Boolean(rule && typeof rule === "object" && !Object.prototype.hasOwnProperty.call(rule, "match") && Object.prototype.hasOwnProperty.call(rule, "source_prefixes"));
  }

  function canPreserveRelocateHeaderRedacted(hdrName, locIdx, locType, ruleId, allRules, serverRules, locUrl) {
    if (locType !== "http_json") return false;
    const id = String(ruleId || "");
    if (!id) return false;
    const normHdr = String(hdrName || "").trim().toLowerCase();
    if (!normHdr || !isSensitiveHeaderName(normHdr)) return false;
    if (!Array.isArray(serverRules)) return false;
    let draftRuleCount = 0;
    for (const r of allRules || []) {
      if (String((r && r.id) || "") === id) draftRuleCount++;
    }
    if (draftRuleCount !== 1) return false;
    const matchedSrv = serverRules.filter((r) => String((r && r.id) || "") === id);
    if (matchedSrv.length !== 1) return false;
    const srvLocs = Array.isArray(matchedSrv[0].locators) ? matchedSrv[0].locators : [];
    if (locIdx < 0 || locIdx >= srvLocs.length) return false;
    const srvLoc = srvLocs[locIdx];
    if (!srvLoc || srvLoc.type !== "http_json" || !srvLoc.headers || typeof srvLoc.headers !== "object") return false;
    if (String(srvLoc.url || "").trim() !== String(locUrl || "").trim()) return false;
    let srvHdrCount = 0;
    for (const k of Object.keys(srvLoc.headers)) {
      if (k.trim().toLowerCase() === normHdr && srvLoc.headers[k] === "[REDACTED]") {
        srvHdrCount++;
      }
    }
    return srvHdrCount === 1;
  }

  function hasRelocateRedactedHeaders(wireRule) {
    if (!wireRule || typeof wireRule !== "object") return false;
    for (const loc of Array.isArray(wireRule.locators) ? wireRule.locators : []) {
      if (!loc || loc.type !== "http_json" || !loc.headers || typeof loc.headers !== "object") continue;
      for (const v of Object.values(loc.headers)) {
        if (isRedactedValue(v)) return true;
      }
    }
    return false;
  }

  function computeRelocatePreserveSig(rows, serverRules) {
    if (!Array.isArray(rows)) return "";
    return rows
      .map((row) =>
        (Array.isArray(row && row.locators) ? row.locators : [])
          .map((loc, j) =>
            !loc || loc.type !== "http_json" || !Array.isArray(loc.headers)
              ? "-"
              : loc.headers
                  .map((h) => (h && h.origRedacted ? (canPreserveRelocateHeaderRedacted(h.name, j, loc.type, row && row.id, rows, serverRules, loc.url) ? "1" : "0") : "-"))
                  .join("")
          )
          .join(",")
      )
      .join("|");
  }

  function normalizeRelocateComparableDir(p) {
    const s = String(p ?? "").trim();
    if (!isValidRelocateAbsDir(s)) return null;
    if (s.startsWith("/")) {
      const c = s.replace(/\/+/g, "/");
      return { flavor: "posix", norm: c.length > 1 && c.endsWith("/") ? c.slice(0, -1) : c };
    }
    const w = s.replace(/\\+/g, "/").replace(/\/+/g, "/").toLowerCase();
    return { flavor: "win", norm: w.length > 3 && w.endsWith("/") ? w.slice(0, -1) : w };
  }

  function isRelocateDirWithinPrefix(dir, prefix) {
    const d = normalizeRelocateComparableDir(dir);
    const p = normalizeRelocateComparableDir(prefix);
    if (!d || !p || d.flavor !== p.flavor) return false;
    if (d.flavor === "posix" && p.norm === "/") return true;
    if (d.flavor === "win" && p.norm.length === 3 && p.norm.endsWith(":/")) return d.norm.startsWith(p.norm);
    return d.norm === p.norm || d.norm.startsWith(p.norm + "/");
  }

  function extractRelocateRuleList(workingRules) {
    if (typeof workingRules === "string") {
      try {
        const parsed = JSON.parse(workingRules);
        return Array.isArray(parsed) ? parsed : [];
      } catch (_) {
        return [];
      }
    }
    return Array.isArray(workingRules) ? workingRules : [];
  }

  function findRelocatePathOverlaps(workingRules) {
    const rules = extractRelocateRuleList(workingRules);
    const overlaps = [];
    const seen = new Set();
    const collectDirs = (val, dst) => {
      const list = Array.isArray(val) ? val : typeof val === "string" ? parseStringList(val, false) : [];
      for (const x of list) {
        const s = String(x ?? "").trim();
        if (s) dst.push(s);
      }
    };
    for (let i = 0; i < rules.length; i++) {
      const r = rules[i];
      if (!r || typeof r !== "object" || Array.isArray(r)) continue;
      const ruleId = String(r.id ?? "").trim() || "#" + String(i + 1);
      const srcs = [];
      collectDirs(isRelocateDraftRuleShape(r) ? r.source_prefixes : r.match && r.match.source_prefixes, srcs);
      if (srcs.length === 0) continue;
      for (const loc of Array.isArray(r.locators) ? r.locators : []) {
        if (!loc || typeof loc !== "object") continue;
        const type = String(loc.type || "").trim();
        const dests = [];
        if (type === "path_rewrite") {
          collectDirs([loc.to_prefix], dests);
          collectDirs(loc.allowed_roots, dests);
        } else if (type === "http_json" || type === "file_json") {
          if (Array.isArray(loc.path_maps)) collectDirs(loc.path_maps.map((m) => m && m.to), dests);
          collectDirs(loc.allowed_roots, dests);
        } else if (type === "local_scan") {
          collectDirs(loc.roots, dests);
        }
        for (const dest of dests) {
          for (const src of srcs) {
            const k = ruleId + "\u0000" + src + "\u0000" + dest;
            if (isRelocateDirWithinPrefix(dest, src) && !seen.has(k)) {
              seen.add(k);
              overlaps.push({ ruleId, src, dest });
            }
          }
        }
      }
    }
    return overlaps;
  }

  function computeRelocateEditorHints(workingRules, getMergedFn, fieldSource, opts) {
    const cfg = opts || {};
    const rules = extractRelocateRuleList(workingRules);
    const hasEnabledRule = rules.some((r) => r && typeof r === "object" && !Array.isArray(r) && r.enabled !== false);
    const disabledSwitches = [];
    if (hasEnabledRule && typeof getMergedFn === "function") {
      if (getMergedFn("automation.enabled") === false) disabledSwitches.push("automation.enabled");
      if (getMergedFn("automation.relocate.enabled") === false) disabledSwitches.push("automation.relocate.enabled");
    }
    const yamlShadowRisk = !Boolean(cfg.temporaryMode) && (fieldSource === "yaml" || (Boolean(cfg.hasConfigFile) && Boolean(cfg.isDirty)));
    return { disabledSwitches, yamlShadowRisk, pathOverlaps: findRelocatePathOverlaps(workingRules) };
  }

  function draftLocatorToWire(loc, loose) {
    const type = String((loc && loc.type) || "");
    const out = { type };
    if (type === "path_rewrite") {
      if (loc.from_prefix) out.from_prefix = String(loc.from_prefix).trim();
      if (loc.to_prefix) out.to_prefix = String(loc.to_prefix).trim();
      if (loc.match_regex) out.match_regex = String(loc.match_regex);
      if (loc.replace) out.replace = String(loc.replace);
      const dirs = parseStringList(loc.dirs, false);
      if (dirs.length > 0) out.dirs = dirs;
      const roots = parseStringList(loc.allowed_roots, false);
      if (roots.length > 0) out.allowed_roots = roots;
      return out;
    }
    if (type === "http_json") {
      if (loc.scope && loc.scope !== "pass") out.scope = String(loc.scope);
      const method = String(loc.method || "GET").trim().toUpperCase();
      if (method && method !== "GET") out.method = method;
      if (loc.url) out.url = String(loc.url).trim();
      const q = {};
      for (const row of Array.isArray(loc.query) ? loc.query : []) {
        const k = String((row && row.key) ?? "").trim();
        if (k) q[k] = String((row && row.value) ?? "");
      }
      if (Object.keys(q).length > 0) out.query = q;
      const qe = {};
      for (const row of Array.isArray(loc.query_env) ? loc.query_env : []) {
        const k = String((row && row.key) ?? "").trim();
        if (k) qe[k] = String((row && row.value) ?? "").trim();
      }
      if (Object.keys(qe).length > 0) out.query_env = qe;
      const hdrs = {};
      for (const h of Array.isArray(loc.headers) ? loc.headers : []) {
        const k = String((h && h.name) ?? "").trim();
        if (!k || h.valueMode === "clear") continue;
        if (h.valueMode === "keep" || (h.valueMode === "replace" && String(h.value ?? "") === "")) {
          hdrs[k] = "[REDACTED]";
        } else {
          hdrs[k] = String((h && h.value) ?? "");
        }
      }
      if (Object.keys(hdrs).length > 0) out.headers = hdrs;
      const he = {};
      for (const row of Array.isArray(loc.header_env) ? loc.header_env : []) {
        const k = String((row && row.key) ?? "").trim();
        if (k) he[k] = String((row && row.value) ?? "").trim();
      }
      if (Object.keys(he).length > 0) out.header_env = he;
      if (method === "POST" && String(loc.body_json_text ?? "").trim() !== "") {
        try {
          out.body_json = JSON.parse(String(loc.body_json_text));
        } catch (_) {
          if (loose) out.body_json = String(loc.body_json_text);
        }
      }
      if (String(loc.timeout ?? "").trim() !== "") out.timeout = String(loc.timeout).trim();
      const maxRespRaw = String(loc.max_response_bytes ?? "").trim();
      if (maxRespRaw !== "") {
        if (/^[1-9]\d*$/.test(maxRespRaw)) out.max_response_bytes = Number(maxRespRaw);
        else out.max_response_bytes = maxRespRaw;
      }
      const maxReqsRaw = String(loc.max_requests_per_pass ?? "").trim();
      if (maxReqsRaw !== "") {
        if (/^[1-9]\d*$/.test(maxReqsRaw)) out.max_requests_per_pass = Number(maxReqsRaw);
        else out.max_requests_per_pass = maxReqsRaw;
      }
      if (loc.allow_redirects) out.allow_redirects = true;
      if (String(loc.extract_spec_text ?? "").trim() !== "") {
        try {
          out.extract_spec = JSON.parse(String(loc.extract_spec_text));
        } catch (_) {
          if (loose) out.extract_spec = String(loc.extract_spec_text);
        }
      }
      const pms = (Array.isArray(loc.path_maps) ? loc.path_maps : [])
        .filter((m) => m && (String(m.from || "").trim() || String(m.to || "").trim()))
        .map((m) => ({ from: String(m.from || "").trim(), to: String(m.to || "").trim() }));
      if (pms.length > 0) out.path_maps = pms;
      const roots = parseStringList(loc.allowed_roots, false);
      if (roots.length > 0) out.allowed_roots = roots;
      if (loc.strip_file_suffixes === false) out.strip_file_suffixes = false;
      return out;
    }
    if (type === "file_json") {
      if (loc.path) out.path = String(loc.path).trim();
      if (loc.format && loc.format !== "json") out.format = String(loc.format);
      const maxBytesRaw = String(loc.max_bytes ?? "").trim();
      if (maxBytesRaw !== "") {
        if (/^[1-9]\d*$/.test(maxBytesRaw)) out.max_bytes = Number(maxBytesRaw);
        else out.max_bytes = maxBytesRaw;
      }
      const maxLinesRaw = String(loc.max_lines ?? "").trim();
      if (maxLinesRaw !== "") {
        if (/^[1-9]\d*$/.test(maxLinesRaw)) out.max_lines = Number(maxLinesRaw);
        else out.max_lines = maxLinesRaw;
      }
      if (String(loc.extract_spec_text ?? "").trim() !== "") {
        try {
          out.extract_spec = JSON.parse(String(loc.extract_spec_text));
        } catch (_) {
          if (loose) out.extract_spec = String(loc.extract_spec_text);
        }
      }
      const pms = (Array.isArray(loc.path_maps) ? loc.path_maps : [])
        .filter((m) => m && (String(m.from || "").trim() || String(m.to || "").trim()))
        .map((m) => ({ from: String(m.from || "").trim(), to: String(m.to || "").trim() }));
      if (pms.length > 0) out.path_maps = pms;
      const roots = parseStringList(loc.allowed_roots, false);
      if (roots.length > 0) out.allowed_roots = roots;
      if (loc.strip_file_suffixes === false) out.strip_file_suffixes = false;
      return out;
    }
    if (type === "local_scan") {
      const roots = parseStringList(loc.roots, false);
      if (roots.length > 0) out.roots = roots;
      const maxDepthRaw = String(loc.max_depth ?? "").trim();
      if (maxDepthRaw !== "") {
        if (/^\d+$/.test(maxDepthRaw)) out.max_depth = Number(maxDepthRaw);
        else out.max_depth = maxDepthRaw;
      }
      const ig = parseWatchDirStringTokens(loc.ignore_dirs).filter(Boolean);
      if (ig.length > 0) out.ignore_dirs = ig;
      return out;
    }
    return out;
  }

  function draftRuleToWire(rule, loose) {
    const match = {};
    const prefixes = parseStringList(rule.source_prefixes, false);
    if (prefixes.length > 0) match.source_prefixes = prefixes;
    const protos = Array.isArray(rule.protocols) ? rule.protocols.filter(Boolean) : [];
    if (protos.length > 0) match.protocols = protos;
    const states = Array.isArray(rule.states) ? rule.states.filter(Boolean) : [];
    if (states.length > 0) match.states = states;
    const cats = parseWatchDirStringTokens(rule.categories).filter(Boolean);
    if (cats.length > 0) match.categories = cats;
    const tags = parseWatchDirStringTokens(rule.tags).filter(Boolean);
    if (tags.length > 0) match.tags = tags;

    const out = {
      id: String(rule.id ?? "").trim(),
      match,
      locators: (Array.isArray(rule.locators) ? rule.locators : []).map((l) => draftLocatorToWire(l, loose)),
    };
    if (rule.enabled === false) out.enabled = false;
    if (rule.source_check && rule.source_check !== "any_missing") out.source_check = String(rule.source_check);
    if (rule.verify_mode && rule.verify_mode !== "auto") out.verify_mode = String(rule.verify_mode);
    if (String(rule.settle_delay ?? "").trim() !== "") out.settle_delay = String(rule.settle_delay).trim();
    const action = {};
    if (rule.auto_resume === false) action.auto_resume = false;
    if (rule.resume === false) action.resume = false;
    if (rule.dry_run === true) action.dry_run = true;
    if (Object.keys(action).length > 0) out.action = action;
    return out;
  }

  function serializeRelocateDraftToJson(val) {
    if (typeof val === "string") return val;
    const arr = Array.isArray(val) ? val : [];
    const wire = arr.map((r) => (isRelocateDraftRuleShape(r) ? draftRuleToWire(r, true) : r));
    return JSON.stringify(wire, null, 2);
  }

  function canonicalizeJsonValue(v) {
    if (Array.isArray(v)) return v.map(canonicalizeJsonValue);
    if (v && typeof v === "object") {
      const out = {};
      for (const k of Object.keys(v).sort()) {
        out[k] = canonicalizeJsonValue(v[k]);
      }
      return out;
    }
    return v;
  }

  function canonicalizeStringMap(m) {
    const out = {};
    if (!m || typeof m !== "object" || Array.isArray(m)) return out;
    for (const k of Object.keys(m).sort()) {
      out[k] = m[k] === undefined || m[k] === null ? "" : String(m[k]);
    }
    return out;
  }

  function canonicalizeOptionalPosInt(v) {
    if (v === undefined || v === null || v === "" || v === 0) return 0;
    if (typeof v === "number" && Number.isSafeInteger(v) && v > 0) return v;
    return "raw:" + String(v);
  }

  function canonicalizeOptionalNonNegInt(v) {
    if (v === undefined || v === null || v === "") return null;
    if (typeof v === "number" && Number.isSafeInteger(v) && v >= 0) return v;
    return "raw:" + String(v);
  }

  function canonicalizeRelocatePathMaps(pms) {
    if (!Array.isArray(pms)) return [];
    return pms
      .filter((m) => m && (String(m.from ?? "").trim() || String(m.to ?? "").trim()))
      .map((m) => ({ from: String(m.from ?? "").trim(), to: String(m.to ?? "").trim() }));
  }

  function canonicalizeRelocateWireLocator(loc) {
    const l = loc && typeof loc === "object" && !Array.isArray(loc) ? loc : {};
    const type = String(l.type || "").trim();
    if (type === "path_rewrite") {
      return {
        type,
        from_prefix: String(l.from_prefix ?? "").trim(),
        to_prefix: String(l.to_prefix ?? "").trim(),
        match_regex: String(l.match_regex ?? ""),
        replace: String(l.replace ?? ""),
        dirs: Array.isArray(l.dirs) ? l.dirs.map((d) => String(d ?? "").trim()).filter(Boolean) : [],
        allowed_roots: Array.isArray(l.allowed_roots) ? l.allowed_roots.map((r) => String(r ?? "").trim()).filter(Boolean) : [],
      };
    }
    if (type === "http_json") {
      const method = l.method ? String(l.method).trim().toUpperCase() : "GET";
      const timeoutRaw = l.timeout !== undefined && l.timeout !== null ? String(l.timeout).trim() : "";
      const timeoutNs = timeoutRaw ? parseGoDurationNs(timeoutRaw) : null;
      return {
        type,
        scope: l.scope ? String(l.scope).trim() : "pass",
        method,
        url: String(l.url ?? "").trim(),
        query: canonicalizeStringMap(l.query),
        query_env: canonicalizeStringMap(l.query_env),
        headers: canonicalizeStringMap(l.headers),
        header_env: canonicalizeStringMap(l.header_env),
        body_json: method === "POST" && l.body_json !== undefined && l.body_json !== null ? canonicalizeJsonValue(l.body_json) : null,
        timeout: timeoutRaw ? (timeoutNs !== null ? timeoutNs : "raw:" + timeoutRaw) : "",
        max_response_bytes: canonicalizeOptionalPosInt(l.max_response_bytes),
        max_requests_per_pass: canonicalizeOptionalPosInt(l.max_requests_per_pass),
        allow_redirects: Boolean(l.allow_redirects),
        extract_spec: l.extract_spec !== undefined && l.extract_spec !== null ? canonicalizeJsonValue(l.extract_spec) : null,
        path_maps: canonicalizeRelocatePathMaps(l.path_maps),
        allowed_roots: Array.isArray(l.allowed_roots) ? l.allowed_roots.map((r) => String(r ?? "").trim()).filter(Boolean) : [],
        strip_file_suffixes: l.strip_file_suffixes !== false,
      };
    }
    if (type === "file_json") {
      return {
        type,
        path: String(l.path ?? "").trim(),
        format: l.format ? String(l.format).trim() : "json",
        max_bytes: canonicalizeOptionalPosInt(l.max_bytes),
        max_lines: canonicalizeOptionalPosInt(l.max_lines),
        extract_spec: l.extract_spec !== undefined && l.extract_spec !== null ? canonicalizeJsonValue(l.extract_spec) : null,
        path_maps: canonicalizeRelocatePathMaps(l.path_maps),
        allowed_roots: Array.isArray(l.allowed_roots) ? l.allowed_roots.map((r) => String(r ?? "").trim()).filter(Boolean) : [],
        strip_file_suffixes: l.strip_file_suffixes !== false,
      };
    }
    if (type === "local_scan") {
      return {
        type,
        roots: Array.isArray(l.roots) ? l.roots.map((r) => String(r ?? "").trim()).filter(Boolean) : [],
        max_depth: canonicalizeOptionalNonNegInt(l.max_depth),
        ignore_dirs: Array.isArray(l.ignore_dirs) ? l.ignore_dirs.map((d) => String(d ?? "").trim()).filter(Boolean) : [],
      };
    }
    return canonicalizeJsonValue(l);
  }

  function canonicalizeRelocateWireRule(r) {
    const rule = r && typeof r === "object" ? r : {};
    const m = rule.match && typeof rule.match === "object" ? rule.match : {};
    const a = rule.action && typeof rule.action === "object" ? rule.action : {};
    const settleRaw = rule.settle_delay ? String(rule.settle_delay).trim() : "";
    const settleNs = settleRaw ? parseGoDurationNs(settleRaw) : null;
    return {
      id: String(rule.id ?? "").trim(),
      enabled: rule.enabled !== false,
      match: {
        source_prefixes: Array.isArray(m.source_prefixes) ? m.source_prefixes.map(String) : [],
        protocols: Array.isArray(m.protocols) && m.protocols.length > 0 ? m.protocols.map(String) : ["bt"],
        states: Array.isArray(m.states) && m.states.length > 0 ? m.states.map(String) : ["seeding", "error:not_found"],
        categories: Array.isArray(m.categories) ? m.categories.map(String) : [],
        tags: Array.isArray(m.tags) ? m.tags.map(String) : [],
      },
      source_check: rule.source_check ? String(rule.source_check) : "any_missing",
      verify_mode: rule.verify_mode ? String(rule.verify_mode) : "auto",
      settle_delay: settleRaw ? (settleNs !== null ? settleNs : "raw:" + settleRaw) : "",
      locators: Array.isArray(rule.locators) ? rule.locators.map(canonicalizeRelocateWireLocator) : [],
      action: {
        auto_resume: a.auto_resume !== false,
        resume: a.resume !== false,
        dry_run: Boolean(a.dry_run),
      },
    };
  }

  function canonicalizeRelocateValue(val) {
    if (typeof val === "string") {
      try {
        const parsed = JSON.parse(val);
        if (!Array.isArray(parsed)) return null;
        return parsed.map(canonicalizeRelocateWireRule);
      } catch (_) {
        return null;
      }
    }
    if (!Array.isArray(val)) return null;
    return val.map((r) => canonicalizeRelocateWireRule(isRelocateDraftRuleShape(r) ? draftRuleToWire(r, true) : r));
  }

  function validateRelocateExtractAndRoots(loc, rowNum, locNum, out) {
    if (loc.extract_spec === undefined || loc.extract_spec === null) {
      return failResult(
        i18nKey("cfg.err.relocateExtractRequired"),
        { row: rowNum, loc: locNum },
        "Rule " + rowNum + " locator " + locNum + ": extract_spec must include at least one extract entry."
      );
    }
    if (typeof loc.extract_spec !== "object" || Array.isArray(loc.extract_spec)) {
      return failResult(
        i18nKey("cfg.err.relocateInvalidJsonField"),
        { row: rowNum, loc: locNum },
        "Rule " + rowNum + " locator " + locNum + ": enter valid JSON for extract_spec or body_json."
      );
    }
    if (!Array.isArray(loc.extract_spec.extract) || loc.extract_spec.extract.length === 0) {
      return failResult(
        i18nKey("cfg.err.relocateExtractRequired"),
        { row: rowNum, loc: locNum },
        "Rule " + rowNum + " locator " + locNum + ": extract_spec must include at least one extract entry."
      );
    }
    out.extract_spec = loc.extract_spec;

    const pms = Array.isArray(loc.path_maps) ? loc.path_maps : [];
    const outPms = [];
    for (const pm of pms) {
      const from = String((pm && pm.from) ?? "").trim();
      const to = String((pm && pm.to) ?? "").trim();
      if (!from.startsWith("/") || !isValidRelocateAbsDir(from) || !isValidRelocateAbsDir(to)) {
        return failResult(
          i18nKey("cfg.err.relocateInvalidPath"),
          { row: rowNum },
          "Rule " + rowNum + ": path must be an absolute directory without control characters or '..' segments."
        );
      }
      outPms.push({ from, to });
    }
    if (outPms.length > 0) out.path_maps = outPms;

    const roots = Array.isArray(loc.allowed_roots) ? loc.allowed_roots.map((r) => String(r ?? "").trim()).filter(Boolean) : [];
    for (const rt of roots) {
      if (!isValidRelocateAbsDir(rt)) {
        return failResult(
          i18nKey("cfg.err.relocateInvalidPath"),
          { row: rowNum },
          "Rule " + rowNum + ": path must be an absolute directory without control characters or '..' segments."
        );
      }
    }
    if (roots.length > 0) out.allowed_roots = roots;
    if (roots.length === 0 && outPms.length === 0) {
      return failResult(
        i18nKey("cfg.err.relocateRootsRequired"),
        { row: rowNum, loc: locNum },
        "Rule " + rowNum + " locator " + locNum + ": configure at least one allowed root or path map."
      );
    }
    if (loc.strip_file_suffixes === false) out.strip_file_suffixes = false;
    return okResult(out);
  }

  function validateRelocateWireLocator(loc, locIdx, ruleId, allWireRules, serverRules, rowNum) {
    const locNum = locIdx + 1;
    if (!loc || typeof loc !== "object" || Array.isArray(loc)) {
      return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
    }
    const type = String(loc.type || "").trim();
    if (!RELOCATE_LOCATOR_TYPES.includes(type)) {
      return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
    }
    const out = { type };
    if (type === "path_rewrite") {
      const fp = String(loc.from_prefix ?? "").trim();
      const tp = String(loc.to_prefix ?? "").trim();
      if ((fp === "") !== (tp === "")) {
        return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
      }
      if (fp) {
        if (!isValidRelocateAbsDir(fp) || !isValidRelocateAbsDir(tp)) {
          return failResult(i18nKey("cfg.err.relocateInvalidPath"), { row: rowNum }, "Rule " + rowNum + ": path must be an absolute directory without control characters or '..' segments.");
        }
        out.from_prefix = fp;
        out.to_prefix = tp;
      }
      const rx = String(loc.match_regex ?? "");
      const rep = String(loc.replace ?? "");
      if (rep && (!rx || hasAnyControlChar(rep))) {
        return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
      }
      if (rx) {
        if (utf8ByteLength(rx) > 1024) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
        out.match_regex = rx;
        if (rep) out.replace = rep;
      }
      const dirs = Array.isArray(loc.dirs) ? loc.dirs.map((d) => String(d ?? "")).filter((d) => d.trim() !== "") : [];
      for (const d of dirs) {
        if (hasAnyControlChar(d)) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
      }
      if (dirs.length > 0) out.dirs = dirs;
      if (!fp && !rx && dirs.length === 0) {
        return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
      }
      const roots = Array.isArray(loc.allowed_roots) ? loc.allowed_roots.map((r) => String(r ?? "").trim()).filter(Boolean) : [];
      for (const rt of roots) {
        if (!isValidRelocateAbsDir(rt)) {
          return failResult(i18nKey("cfg.err.relocateInvalidPath"), { row: rowNum }, "Rule " + rowNum + ": path must be an absolute directory without control characters or '..' segments.");
        }
      }
      if (roots.length > 0) out.allowed_roots = roots;
      if (roots.length === 0 && !tp) {
        return failResult(i18nKey("cfg.err.relocateRootsRequired"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": configure at least one allowed root or path map.");
      }
      return okResult(out);
    }

    if (type === "http_json") {
      const scope = loc.scope ? String(loc.scope).trim() : "pass";
      if (!RELOCATE_HTTP_SCOPES.includes(scope)) {
        return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
      }
      if (scope !== "pass") out.scope = scope;
      const method = loc.method ? String(loc.method).trim().toUpperCase() : "GET";
      if (!RELOCATE_HTTP_METHODS.includes(method)) {
        return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
      }
      if (method !== "GET") out.method = method;
      const url = String(loc.url ?? "").trim();
      if (!isValidRelocateHttpUrl(url)) {
        return failResult(i18nKey("cfg.err.relocateInvalidUrl"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": enter a valid http:// or https:// URL without embedded credentials.");
      }
      out.url = url;
      if (method === "GET" && loc.body_json !== undefined && loc.body_json !== null) {
        return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
      }
      if (loc.body_json !== undefined && loc.body_json !== null) {
        out.body_json = loc.body_json;
      }

      const seenQuery = new Set();
      if (loc.query && typeof loc.query === "object" && !Array.isArray(loc.query)) {
        const qOut = {};
        for (const k of Object.keys(loc.query)) {
          const v = String(loc.query[k] ?? "");
          if (!k || hasAnyControlChar(k) || hasAnyControlChar(v)) {
            return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
          }
          if (seenQuery.has(k)) {
            return failResult(i18nKey("cfg.err.relocateDuplicateQuery"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping query parameter (query / query_env).");
          }
          seenQuery.add(k);
          qOut[k] = v;
        }
        if (Object.keys(qOut).length > 0) out.query = qOut;
      }
      if (loc.query_env && typeof loc.query_env === "object" && !Array.isArray(loc.query_env)) {
        const qeOut = {};
        for (const k of Object.keys(loc.query_env)) {
          const envName = String(loc.query_env[k] ?? "").trim();
          if (!k || hasAnyControlChar(k)) {
            return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
          }
          if (!RELOCATE_SECRET_ENV_RE.test(envName) || utf8ByteLength(envName) > MAX_RELOCATE_SECRET_ENV_BYTES) {
            return failResult(i18nKey("cfg.err.relocateInvalidSecretEnv"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": secret env var must match KAKERA_RELOCATE_SECRET_[A-Z0-9_]+.");
          }
          if (seenQuery.has(k)) {
            return failResult(i18nKey("cfg.err.relocateDuplicateQuery"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping query parameter (query / query_env).");
          }
          seenQuery.add(k);
          qeOut[k] = envName;
        }
        if (Object.keys(qeOut).length > 0) out.query_env = qeOut;
      }

      const seenHeaders = new Set();
      if (loc.headers && typeof loc.headers === "object" && !Array.isArray(loc.headers)) {
        const hOut = {};
        for (const k of Object.keys(loc.headers)) {
          const v = String(loc.headers[k] ?? "");
          if (!k || !HEADER_NAME_RE.test(k) || hasAnyControlChar(v)) {
            return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
          }
          const canon = k.toLowerCase();
          if (seenHeaders.has(canon)) {
            return failResult(i18nKey("cfg.err.relocateDuplicateHeader"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping header name (headers / header_env).");
          }
          seenHeaders.add(canon);
          if (isSensitiveHeaderName(k) && v === "[REDACTED]") {
            if (!canPreserveRelocateHeaderRedacted(k, locIdx, type, ruleId, allWireRules, serverRules, url)) {
              return failResult(
                i18nKey("cfg.err.relocateHeaderReenter"),
                { row: rowNum, loc: locNum },
                "Rule " + rowNum + " locator " + locNum + ": re-enter or clear redacted header after changing rule ID, locator position/type/URL, or header name."
              );
            }
          } else if (isRedactedValue(v)) {
            return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
          }
          hOut[k] = v;
        }
        if (Object.keys(hOut).length > 0) out.headers = hOut;
      }
      if (loc.header_env && typeof loc.header_env === "object" && !Array.isArray(loc.header_env)) {
        const heOut = {};
        for (const k of Object.keys(loc.header_env)) {
          const envName = String(loc.header_env[k] ?? "").trim();
          if (!k || !HEADER_NAME_RE.test(k)) {
            return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
          }
          if (!RELOCATE_SECRET_ENV_RE.test(envName) || utf8ByteLength(envName) > MAX_RELOCATE_SECRET_ENV_BYTES) {
            return failResult(i18nKey("cfg.err.relocateInvalidSecretEnv"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": secret env var must match KAKERA_RELOCATE_SECRET_[A-Z0-9_]+.");
          }
          const canon = k.toLowerCase();
          if (seenHeaders.has(canon)) {
            return failResult(i18nKey("cfg.err.relocateDuplicateHeader"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping header name (headers / header_env).");
          }
          seenHeaders.add(canon);
          heOut[k] = envName;
        }
        if (Object.keys(heOut).length > 0) out.header_env = heOut;
      }

      if (scope === "pass") {
        if (
          hasRelocateTaskPlaceholder(url) ||
          (out.query && Object.values(out.query).some(hasRelocateTaskPlaceholder)) ||
          (out.body_json !== undefined && jsonNodeHasRelocateTaskPlaceholder(out.body_json, 0))
        ) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
      }
      if (loc.timeout !== undefined && loc.timeout !== null && String(loc.timeout).trim() !== "") {
        const ts = String(loc.timeout).trim();
        const ns = parseGoDurationNs(ts);
        if (ns === null || ns < 1e9 || ns > 5 * 60e9) {
          return failResult(i18nKey("cfg.err.relocateInvalidDuration"), { row: rowNum }, "Rule " + rowNum + ": duration value is invalid or out of range.");
        }
        out.timeout = ts;
      }
      if (loc.max_response_bytes !== undefined && loc.max_response_bytes !== null && loc.max_response_bytes !== 0) {
        if (typeof loc.max_response_bytes !== "number" || !Number.isSafeInteger(loc.max_response_bytes) || loc.max_response_bytes < 1 || loc.max_response_bytes > MAX_RELOCATE_RESPONSE_BYTES) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
        out.max_response_bytes = loc.max_response_bytes;
      }
      if (loc.max_requests_per_pass !== undefined && loc.max_requests_per_pass !== null && loc.max_requests_per_pass !== 0) {
        if (typeof loc.max_requests_per_pass !== "number" || !Number.isSafeInteger(loc.max_requests_per_pass) || loc.max_requests_per_pass < 1 || loc.max_requests_per_pass > MAX_RELOCATE_TASK_HTTP_REQS) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
        out.max_requests_per_pass = loc.max_requests_per_pass;
      }
      if (loc.allow_redirects) out.allow_redirects = true;
      return validateRelocateExtractAndRoots(loc, rowNum, locNum, out);
    }

    if (type === "file_json") {
      const fp = String(loc.path ?? "").trim();
      if (!isValidRelocateAbsFile(fp)) {
        return failResult(i18nKey("cfg.err.relocateInvalidPath"), { row: rowNum }, "Rule " + rowNum + ": path must be an absolute directory without control characters or '..' segments.");
      }
      out.path = fp;
      const fmt = loc.format ? String(loc.format).trim() : "json";
      if (!RELOCATE_FILE_FORMATS.includes(fmt)) {
        return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
      }
      if (fmt !== "json") out.format = fmt;
      if (loc.max_bytes !== undefined && loc.max_bytes !== null && loc.max_bytes !== 0) {
        if (typeof loc.max_bytes !== "number" || !Number.isSafeInteger(loc.max_bytes) || loc.max_bytes < 1 || loc.max_bytes > MAX_RELOCATE_RESPONSE_BYTES) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
        out.max_bytes = loc.max_bytes;
      }
      if (loc.max_lines !== undefined && loc.max_lines !== null && loc.max_lines !== 0) {
        if (typeof loc.max_lines !== "number" || !Number.isSafeInteger(loc.max_lines) || loc.max_lines < 1 || loc.max_lines > MAX_RELOCATE_NDJSON_LINES) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
        out.max_lines = loc.max_lines;
      }
      return validateRelocateExtractAndRoots(loc, rowNum, locNum, out);
    }

    // local_scan
    const roots = Array.isArray(loc.roots) ? loc.roots.map((r) => String(r ?? "").trim()).filter(Boolean) : [];
    if (roots.length === 0) {
      return failResult(i18nKey("cfg.err.relocateRootsRequired"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": configure at least one allowed root or path map.");
    }
    for (const rt of roots) {
      if (!isValidRelocateAbsDir(rt)) {
        return failResult(i18nKey("cfg.err.relocateInvalidPath"), { row: rowNum }, "Rule " + rowNum + ": path must be an absolute directory without control characters or '..' segments.");
      }
    }
    out.roots = roots;
    if (loc.max_depth !== undefined && loc.max_depth !== null && loc.max_depth !== "") {
      const n = Number(loc.max_depth);
      if (!Number.isSafeInteger(n) || n < 0 || n > MAX_RELOCATE_SCAN_DEPTH) {
        return failResult(i18nKey("cfg.err.relocateInvalidScanDepth"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": max_depth must be an integer between 0 and 32.");
      }
      out.max_depth = n;
    }
    if (Array.isArray(loc.ignore_dirs) && loc.ignore_dirs.length > 0) {
      const ig = [];
      for (const d of loc.ignore_dirs) {
        const t = String(d ?? "").trim();
        if (!t || hasAnyControlChar(t) || t.includes("/") || t.includes("\\")) {
          return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
        }
        ig.push(t);
      }
      out.ignore_dirs = ig;
    }
    return okResult(out);
  }

  function validateRelocateRules(rawValue, serverRules) {
    let rawList = rawValue;
    if (typeof rawValue === "string") {
      const trimmed = rawValue.trim();
      if (!trimmed) {
        return failResult(i18nKey("cfg.err.invalidJson"), null, "Enter valid JSON.");
      }
      try {
        rawList = JSON.parse(trimmed);
      } catch (_) {
        return failResult(i18nKey("cfg.err.invalidJson"), null, "Enter valid JSON.");
      }
    }
    if (!Array.isArray(rawList)) {
      return failResult(i18nKey("cfg.err.relocateRulesMustBeArray"), null, "Relocate rules must be a JSON array.");
    }
    if (rawList.length > MAX_RELOCATE_RULES) {
      return failResult(i18nKey("cfg.err.relocateTooManyRules"), { max: MAX_RELOCATE_RULES }, "At most " + MAX_RELOCATE_RULES + " relocate rules are allowed.");
    }

    // Check raw draft JSON text fields before converting to wire objects so syntax errors are caught.
    const wireRules = [];
    for (let i = 0; i < rawList.length; i++) {
      const r = rawList[i];
      const rowNum = i + 1;
      if (!r || typeof r !== "object" || Array.isArray(r)) {
        return failResult(i18nKey("cfg.err.relocateInvalidRuleId"), { row: rowNum }, "Rule " + rowNum + ": ID must be non-empty (<= 64 bytes) and contain only letters, digits, '.', '_', or '-'.");
      }
      if (isRelocateDraftRuleShape(r)) {
        const locs = Array.isArray(r.locators) ? r.locators : [];
        for (let j = 0; j < locs.length; j++) {
          const l = locs[j] || {};
          const locNum = j + 1;
          if ((l.type === "http_json" || l.type === "file_json") && String(l.extract_spec_text ?? "").trim() !== "") {
            try {
              JSON.parse(String(l.extract_spec_text));
            } catch (_) {
              return failResult(i18nKey("cfg.err.relocateInvalidJsonField"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": enter valid JSON for extract_spec or body_json.");
            }
          }
          if (l.type === "http_json" && String(l.method || "GET").trim().toUpperCase() === "POST" && String(l.body_json_text ?? "").trim() !== "") {
            try {
              JSON.parse(String(l.body_json_text));
            } catch (_) {
              return failResult(i18nKey("cfg.err.relocateInvalidJsonField"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": enter valid JSON for extract_spec or body_json.");
            }
          }
          if (l.type === "http_json") {
            const seenH = new Set();
            for (const h of Array.isArray(l.headers) ? l.headers : []) {
              const name = String((h && h.name) ?? "").trim();
              if (!name || h.valueMode === "clear") continue;
              const canon = name.toLowerCase();
              if (seenH.has(canon)) {
                return failResult(i18nKey("cfg.err.relocateDuplicateHeader"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping header name (headers / header_env).");
              }
              seenH.add(canon);
            }
            for (const he of Array.isArray(l.header_env) ? l.header_env : []) {
              const name = String((he && he.key) ?? "").trim();
              if (!name) continue;
              const canon = name.toLowerCase();
              if (seenH.has(canon)) {
                return failResult(i18nKey("cfg.err.relocateDuplicateHeader"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping header name (headers / header_env).");
              }
              seenH.add(canon);
            }
            const seenQ = new Set();
            for (const q of Array.isArray(l.query) ? l.query : []) {
              const key = String((q && q.key) ?? "").trim();
              if (!key) continue;
              if (seenQ.has(key)) {
                return failResult(i18nKey("cfg.err.relocateDuplicateQuery"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping query parameter (query / query_env).");
              }
              seenQ.add(key);
            }
            for (const qe of Array.isArray(l.query_env) ? l.query_env : []) {
              const key = String((qe && qe.key) ?? "").trim();
              if (!key) continue;
              if (seenQ.has(key)) {
                return failResult(i18nKey("cfg.err.relocateDuplicateQuery"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": duplicate or overlapping query parameter (query / query_env).");
              }
              seenQ.add(key);
            }
            const maxRespStr = String(l.max_response_bytes ?? "").trim();
            if (maxRespStr !== "" && (!/^[1-9]\d*$/.test(maxRespStr) || Number(maxRespStr) > MAX_RELOCATE_RESPONSE_BYTES)) {
              return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
            }
            const maxReqsStr = String(l.max_requests_per_pass ?? "").trim();
            if (maxReqsStr !== "" && (!/^[1-9]\d*$/.test(maxReqsStr) || Number(maxReqsStr) > MAX_RELOCATE_TASK_HTTP_REQS)) {
              return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
            }
          }
          if (l.type === "file_json") {
            const maxBytesStr = String(l.max_bytes ?? "").trim();
            if (maxBytesStr !== "" && (!/^[1-9]\d*$/.test(maxBytesStr) || Number(maxBytesStr) > MAX_RELOCATE_RESPONSE_BYTES)) {
              return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
            }
            const maxLinesStr = String(l.max_lines ?? "").trim();
            if (maxLinesStr !== "" && (!/^[1-9]\d*$/.test(maxLinesStr) || Number(maxLinesStr) > MAX_RELOCATE_NDJSON_LINES)) {
              return failResult(i18nKey("cfg.err.relocateLocatorInvalid"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": invalid locator configuration.");
            }
          }
          if (l.type === "local_scan" && String(l.max_depth ?? "").trim() !== "") {
            const md = String(l.max_depth).trim();
            if (!/^\d+$/.test(md) || Number(md) > MAX_RELOCATE_SCAN_DEPTH) {
              return failResult(i18nKey("cfg.err.relocateInvalidScanDepth"), { row: rowNum, loc: locNum }, "Rule " + rowNum + " locator " + locNum + ": max_depth must be an integer between 0 and 32.");
            }
          }
        }
        wireRules.push(draftRuleToWire(r, false));
      } else {
        wireRules.push(r);
      }
    }

    const seenIds = new Set();
    const out = [];
    for (let i = 0; i < wireRules.length; i++) {
      const r = wireRules[i];
      const rowNum = i + 1;
      const rawId = String(r.id ?? "");
      if (hasAnyControlChar(rawId) || rawId.trim() !== rawId || !isValidWatchDirId(rawId)) {
        return failResult(i18nKey("cfg.err.relocateInvalidRuleId"), { row: rowNum }, "Rule " + rowNum + ": ID must be non-empty (<= 64 bytes) and contain only letters, digits, '.', '_', or '-'.");
      }
      if (seenIds.has(rawId)) {
        return failResult(i18nKey("cfg.err.relocateDuplicateRuleId"), { row: rowNum }, "Rule " + rowNum + ": duplicate rule ID.");
      }
      seenIds.add(rawId);

      const m = r.match && typeof r.match === "object" && !Array.isArray(r.match) ? r.match : {};
      const prefixes = Array.isArray(m.source_prefixes) ? m.source_prefixes.map((s) => String(s ?? "").trim()).filter(Boolean) : [];
      const cats = Array.isArray(m.categories) ? m.categories.map((c) => String(c ?? "")).filter((c) => c !== "") : [];
      const tags = Array.isArray(m.tags) ? m.tags.map((tg) => String(tg ?? "")).filter((tg) => tg !== "") : [];
      if (prefixes.length === 0 && cats.length === 0 && tags.length === 0) {
        return failResult(i18nKey("cfg.err.relocateEmptyMatch"), { row: rowNum }, "Rule " + rowNum + ": configure at least one of source_prefixes, categories, or tags.");
      }
      for (const p of prefixes) {
        if (!isValidRelocateAbsDir(p)) {
          return failResult(i18nKey("cfg.err.relocateInvalidPath"), { row: rowNum }, "Rule " + rowNum + ": path must be an absolute directory without control characters or '..' segments.");
        }
      }
      for (const c of cats) {
        if (!isValidCategoryName(c)) {
          return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
        }
      }
      for (const tg of tags) {
        if (!isValidTagName(tg)) {
          return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
        }
      }
      const protos = Array.isArray(m.protocols) ? m.protocols.map(String) : [];
      for (const p of protos) {
        if (!RELOCATE_MATCH_PROTOCOLS.includes(p)) {
          return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
        }
      }
      const states = Array.isArray(m.states) ? m.states.map(String) : [];
      for (const st of states) {
        if (!RELOCATE_MATCH_STATES.includes(st)) {
          return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
        }
      }

      const srcCheck = r.source_check ? String(r.source_check) : "any_missing";
      if (!RELOCATE_SOURCE_CHECKS.includes(srcCheck)) {
        return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
      }
      const verifyMode = r.verify_mode ? String(r.verify_mode) : "auto";
      if (!RELOCATE_VERIFY_MODES.includes(verifyMode)) {
        return failResult(i18nKey("cfg.err.relocateInvalidEnum"), { row: rowNum }, "Rule " + rowNum + ": invalid option value.");
      }
      let settleStr = "";
      if (r.settle_delay !== undefined && r.settle_delay !== null && String(r.settle_delay).trim() !== "") {
        settleStr = String(r.settle_delay).trim();
        const ns = parseGoDurationNs(settleStr);
        if (ns === null || ns < 0 || ns > 10 * 60e9) {
          return failResult(i18nKey("cfg.err.relocateInvalidDuration"), { row: rowNum }, "Rule " + rowNum + ": duration value is invalid or out of range.");
        }
      }

      const locs = Array.isArray(r.locators) ? r.locators : [];
      if (locs.length === 0 || locs.length > MAX_RELOCATE_LOCATORS) {
        return failResult(i18nKey("cfg.err.relocateNoLocators"), { row: rowNum, max: MAX_RELOCATE_LOCATORS }, "Rule " + rowNum + ": configure between 1 and " + MAX_RELOCATE_LOCATORS + " locators.");
      }
      const outLocs = [];
      for (let j = 0; j < locs.length; j++) {
        const lres = validateRelocateWireLocator(locs[j], j, rawId, wireRules, serverRules, rowNum);
        if (!lres.ok) return lres;
        outLocs.push(lres.value);
      }

      const matchOut = {};
      if (prefixes.length > 0) matchOut.source_prefixes = prefixes;
      if (protos.length > 0) matchOut.protocols = protos;
      if (states.length > 0) matchOut.states = states;
      if (cats.length > 0) matchOut.categories = cats;
      if (tags.length > 0) matchOut.tags = tags;

      const ruleOut = {
        id: rawId,
        match: matchOut,
        locators: outLocs,
      };
      if (r.enabled === false) ruleOut.enabled = false;
      if (srcCheck !== "any_missing") ruleOut.source_check = srcCheck;
      if (verifyMode !== "auto") ruleOut.verify_mode = verifyMode;
      if (settleStr !== "") ruleOut.settle_delay = settleStr;
      if (r.action && typeof r.action === "object" && !Array.isArray(r.action)) {
        const actOut = {};
        if (r.action.auto_resume === false) actOut.auto_resume = false;
        if (r.action.resume === false) actOut.resume = false;
        if (r.action.dry_run === true) actOut.dry_run = true;
        if (Object.keys(actOut).length > 0) ruleOut.action = actOut;
      }
      out.push(ruleOut);
    }
    return okResult(out);
  }

  // Sparse client-side UX constraint hints (server config.Validate() remains SSOT).
  // Uses prefix/suffix helpers to avoid maintaining a 163-key duplicate schema table.
  const ANTI_LEECH_BYTE_BOUNDS = Object.freeze({
    minBytes: 16 * KIB,
    maxBytes: TIB,
    minLabel: "16K",
    maxLabel: "1024G",
    noAnyControlChars: true,
  });
  const ANTI_LEECH_PATTERN_LIST = Object.freeze({
    itemFormat: "anti_leech_pattern",
    maxItems: 512,
    maxItemBytes: 256,
    preserveItemWhitespace: true,
  });
  const ANTI_LEECH_CIDR_LIST = Object.freeze({
    itemFormat: "ip_or_cidr",
    maxItems: 4096,
  });
  const DOWNLOAD_TIMEOUT_BOUNDS = Object.freeze({
    minNs: 1e9,
    maxNs: 600e9,
    minLabel: "1s",
    maxLabel: "10m",
  });
  const STREAMING_LANG_LIST = Object.freeze({
    maxItems: 64,
    maxItemBytes: 64,
  });

  function getFieldHint(key, valueKind, secretKind) {
    const k = String(key || "");
    if (k.startsWith("compat.")) {
      if (k.endsWith(".path_prefix")) return { format: "compat_path_prefix", maxStringBytes: 128, noAnyControlChars: true };
      if (k.endsWith(".username")) return { format: "compat_username", maxStringBytes: 128, noAnyControlChars: true, noWhitespaceOnly: true };
      if (secretKind === "scalar") return { noAnyControlChars: true };
    }
    if (k.startsWith("hooks.on_")) {
      return { noWhitespaceOnly: true };
    }
    if (k.startsWith("bt.anti_leech.")) {
      if (k.endsWith("_cidrs")) return ANTI_LEECH_CIDR_LIST;
      if (k.endsWith("_peer_ids") || k.endsWith("_client_names")) return ANTI_LEECH_PATTERN_LIST;
      if (valueKind === "byte_size") return ANTI_LEECH_BYTE_BOUNDS;
      if (k === "bt.anti_leech.ban_ttl") return { minNs: 1e9, maxNs: 720 * 3600e9, minLabel: "1s", maxLabel: "720h", noAnyControlChars: true };
      if (k === "bt.anti_leech.stall_upload_timeout") return { minNs: 1e9, maxNs: 24 * 3600e9, minLabel: "1s", maxLabel: "24h", noAnyControlChars: true };
      if (k === "bt.anti_leech.rule_refresh_interval") return { minNs: 60e9, maxNs: 720 * 3600e9, minLabel: "1m", maxLabel: "720h", noAnyControlChars: true };
      if (k === "bt.anti_leech.rule_subscribe_urls") return { itemFormat: "http_url", maxItems: 16 };
      if (k === "bt.anti_leech.max_progress_diff" || k === "bt.anti_leech.max_rewind_diff") return { min: 0, minExclusive: true, max: 1 };
      if (k === "bt.anti_leech.max_upload_ratio") return { min: 1, minExclusive: false, max: 100 };
    }
    switch (k) {
      case "server.listen_addr":
        return { required: true };
      case "server.listen_port":
      case "bt.listen_port":
        return { min: 0, max: 65535 };
      case "storage.disk_buffer_budget":
      case "storage.disk_block_size":
      case "log.max_size":
        return { minBytes: 1 };
      case "storage.disk_space_min_free":
        return { minBytes: 0 };
      case "storage.history_cleanup_interval":
      case "storage.disk_space_check_interval":
      case "automation.watch.poll_interval":
      case "automation.rss.fetch_timeout":
        return { minNs: 1e9, minLabel: "1s" };
      case "proxy.all_proxy":
        return { format: "proxy_url" };
      case "proxy.no_proxy":
        return { maxJoinedBytes: MAX_STRING_BYTES };
      case "network.doh_url":
      case "extproto.s3.endpoint":
        return { format: "http_url" };
      case "network.cookies_file":
      case "network.netrc_path":
      case "webui.dir":
        return { noWhitespaceOnly: true };
      case "bt.peer_id_prefix":
        return { required: true, maxStringBytes: 20, noAnyControlChars: true };
      case "bt.user_agent":
        return { maxStringBytes: 256, noAnyControlChars: true, noWhitespaceOnly: true };
      case "bt.tracker_subscribe_urls":
        return { itemFormat: "http_url" };
      case "automation.watch.settle_delay":
        return { allowZero: true, minNs: 0, minLabel: "0s" };
      case "automation.watch.max_file_size":
        return { minBytes: 1, maxBytes: 32 * MIB, minLabel: "1B", maxLabel: "32M" };
      case "automation.rss.default_interval":
        return { minNs: 60e9, minLabel: "1m" };
      case "automation.rss.min_interval":
        return { minNs: 30e9, minLabel: "30s" };
      case "automation.rss.max_feed_bytes":
        return { minBytes: 1, maxBytes: 16 * MIB, minLabel: "1B", maxLabel: "16M" };
      case "automation.rss.max_concurrent_fetches":
        return { min: 1, max: 16 };
      case "automation.rss.max_items_per_feed":
        return { min: 1, max: 2000 };
      case "automation.rss.seen_retention_days":
        return { min: 1, max: 3650 };
      case "automation.relocate.poll_interval":
        return { minNs: 1e9, maxNs: 24 * 3600e9, minLabel: "1s", maxLabel: "24h" };
      case "automation.relocate.event_debounce":
        return { allowZero: true, minNs: 0, maxNs: 5 * 60e9, minLabel: "0s", maxLabel: "5m" };
      case "automation.relocate.settle_delay":
        return { allowZero: true, minNs: 0, maxNs: 10 * 60e9, minLabel: "0s", maxLabel: "10m" };
      case "automation.relocate.http_timeout":
        return { minNs: 1e9, maxNs: 5 * 60e9, minLabel: "1s", maxLabel: "5m" };
      case "automation.relocate.max_response_bytes":
        return { minBytes: 1, maxBytes: 16 * MIB, minLabel: "1B", maxLabel: "16M" };
      case "automation.relocate.history_retention_days":
        return { min: 1, max: 3650 };
      case "streaming.audio_languages":
      case "streaming.subtitle_languages":
        return STREAMING_LANG_LIST;
      case "streaming.hls_live_max_duration":
        return { allowZero: true, minNs: 0, minLabel: "0s", noAnyControlChars: true };
      case "streaming.hls_live_max_bytes":
        return { minBytes: 0, noAnyControlChars: true };
      case "streaming.hls_live_stall_timeout":
        return { minNs: 5e9, minLabel: "5s", noAnyControlChars: true };
      case "download.max_concurrent_downloads":
        return { min: 1, max: 1000 };
      case "download.max_connection_per_server":
      case "download.split":
        return { min: 1, max: 256 };
      case "download.min_split_size":
        return { minBytes: MIB, maxBytes: GIB, minLabel: "1M", maxLabel: "1G" };
      case "download.max_tries":
        return { min: 0, max: 1000000 };
      case "download.retry_wait":
        return { allowZero: true, minNs: 0, maxNs: 600e9, minLabel: "0s", maxLabel: "10m" };
      case "download.timeout":
      case "download.connect_timeout":
        return DOWNLOAD_TIMEOUT_BOUNDS;
      case "download.seed_ratio":
        return { min: 0 };
      case "download.header":
        return { itemFormat: "http_header", allowRedactedPreserve: true };
      default:
        return {};
    }
  }

  function validateValueKind(kind, rawValue, opts) {
    const cfg = opts || {};
    if (!SUPPORTED_VALUE_KIND_SET.has(kind)) {
      return failResult(i18nKey("cfg.err.unsupportedKind"), { kind: String(kind) }, "Unsupported value kind: " + kind);
    }

    if (kind === "bool") {
      if (rawValue === true || rawValue === "true") return okResult(true);
      if (rawValue === false || rawValue === "false") return okResult(false);
      return failResult(i18nKey("cfg.err.invalidBool"), null, "Select enabled or disabled.");
    }

    if (kind === "enum") {
      const str = String(rawValue === undefined || rawValue === null ? "" : rawValue);
      const allowed = Array.isArray(cfg.enumValues) ? cfg.enumValues : [];
      if (!allowed.includes(str)) {
        return failResult(i18nKey("cfg.err.invalidEnum"), null, "Select a valid option.");
      }
      return okResult(str);
    }

    if (kind === "int") {
      const trimmed = String(rawValue === undefined || rawValue === null ? "" : rawValue).trim();
      const min = typeof cfg.min === "number" ? cfg.min : 0;
      const max = typeof cfg.max === "number" ? cfg.max : MAX_INT32;
      if (!trimmed || !/^\d+$/.test(trimmed)) {
        return failResult(i18nKey("cfg.err.invalidInt"), { min, max }, "Enter an integer between " + min + " and " + max + ".");
      }
      const n = Number(trimmed);
      if (!Number.isSafeInteger(n) || n < min || n > max) {
        return failResult(i18nKey("cfg.err.invalidInt"), { min, max }, "Enter an integer between " + min + " and " + max + ".");
      }
      return okResult(n);
    }

    if (kind === "float") {
      if (typeof rawValue === "string" && hasAnyControlChar(rawValue)) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      const n = parseStrictFloat(rawValue);
      if (n === null) {
        return failResult(i18nKey("cfg.err.invalidFloat"), null, "Enter a finite decimal number.");
      }
      const hasMin = typeof cfg.min === "number";
      const hasMax = typeof cfg.max === "number";
      const below = hasMin && (cfg.minExclusive ? n <= cfg.min : n < cfg.min);
      const above = hasMax && n > cfg.max;
      if (below || above) {
        if (!hasMax) {
          return failResult(i18nKey("cfg.err.invalidFloatMin"), { min: String(cfg.min) }, "Enter a finite number >= " + cfg.min + ".");
        }
        const op = cfg.minExclusive ? "(" : "[";
        return failResult(
          i18nKey("cfg.err.invalidFloatRange"),
          { op, min: String(cfg.min), max: String(cfg.max) },
          "Enter a finite number in " + op + cfg.min + ", " + cfg.max + "]."
        );
      }
      return okResult(n);
    }

    if (kind === "duration") {
      const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      if (isRedactedValue(str)) {
        return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
      }
      if (cfg.noAnyControlChars ? hasAnyControlChar(str) : hasControlChars(str)) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      const trimmed = str.trim();
      const ns = parseGoDurationNs(trimmed);
      if (cfg.allowZero) {
        if (!trimmed || ns === null || ns < 0) {
          return failResult(i18nKey("cfg.err.invalidNonNegDuration"), null, "Enter 0s or a positive Go duration (e.g. 0s, 2s, 10s).");
        }
      } else if (!trimmed || ns === null || ns <= 0) {
        return failResult(i18nKey("cfg.err.invalidDuration"), null, "Enter a positive Go duration (e.g. 500ms, 30s, 6h, 24h).");
      }
      if ((typeof cfg.minNs === "number" && ns < cfg.minNs) || (typeof cfg.maxNs === "number" && ns > cfg.maxNs)) {
        const minLbl = cfg.minLabel || String(cfg.minNs ?? 0);
        if (typeof cfg.maxNs !== "number") {
          return failResult(i18nKey("cfg.err.durationBelowMin"), { min: minLbl }, "Enter a Go duration of at least " + minLbl + ".");
        }
        const maxLbl = cfg.maxLabel || String(cfg.maxNs ?? "");
        return failResult(i18nKey("cfg.err.durationOutOfRange"), { min: minLbl, max: maxLbl }, "Enter a Go duration between " + minLbl + " and " + maxLbl + ".");
      }
      return okResult(trimmed);
    }

    if (kind === "seed_time") {
      return validateSeedTime(rawValue);
    }

    if (kind === "byte_size" || kind === "byte_rate") {
      const isRate = kind === "byte_rate";
      const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      if (cfg.noAnyControlChars ? hasAnyControlChar(str) : hasControlChars(str)) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      const trimmed = str.trim();
      const parsed = parseByteSize(trimmed);
      const minBytes = typeof cfg.minBytes === "number" ? cfg.minBytes : (isRate ? 0 : 0);
      const hasMax = typeof cfg.maxBytes === "number";
      if (!trimmed || parsed === null || parsed < minBytes || (hasMax && parsed > cfg.maxBytes)) {
        if (hasMax) {
          const minLbl = cfg.minLabel || String(minBytes);
          const maxLbl = cfg.maxLabel || String(cfg.maxBytes);
          return failResult(
            i18nKey("cfg.err.byteSizeOutOfRange"),
            { min: minLbl, max: maxLbl },
            "Enter a byte size between " + minLbl + " and " + maxLbl + " (digits with optional K, M, or G suffix)."
          );
        }
        return isRate
          ? failResult(i18nKey("cfg.err.invalidByteRate"), null, "Enter 0 (unlimited) or a byte rate with optional K, M, or G suffix (e.g. 512K, 2M, 1G).")
          : failResult(i18nKey("cfg.err.invalidByteSize"), null, "Enter a valid byte size (digits with optional K, M, or G suffix, e.g. 512K, 64M).");
      }
      return okResult(trimmed);
    }

    if (kind === "string") {
      const str = rawValue === undefined || rawValue === null ? "" : String(rawValue);
      if (cfg.format === "compat_path_prefix") return validateCompatPathPrefix(str);
      if (cfg.format === "compat_username") return validateCompatUsername(str);
      if (cfg.format === "proxy_url") return validateProxyUrl(str, { allowEmpty: true });
      if (cfg.format === "proxy_override") return validateProxyOverride(str);
      if (cfg.format === "http_url") {
        if (isRedactedValue(str)) {
          return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
        }
        const trimmed = str.trim();
        if (!trimmed) return okResult("");
        if (!isValidHttpUrl(trimmed)) {
          return failResult(i18nKey("cfg.err.invalidHttpUrl"), null, "Enter a valid http:// or https:// URL.");
        }
        return okResult(trimmed);
      }
      if (isRedactedValue(str)) {
        return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
      }
      const maxLen = typeof cfg.maxStringBytes === "number" ? cfg.maxStringBytes : MAX_STRING_BYTES;
      if (utf8ByteLength(str) > maxLen) {
        return failResult(i18nKey("cfg.err.tooLong"), { max: maxLen }, "Exceeds maximum length of " + maxLen + " bytes.");
      }
      if (cfg.noAnyControlChars ? hasAnyControlChar(str) : hasControlChars(str)) {
        return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
      }
      if (cfg.required && str.trim() === "") {
        return failResult(i18nKey("cfg.err.required"), null, "This field is required.");
      }
      if (cfg.noWhitespaceOnly && str !== "" && str.trim() === "") {
        return failResult(i18nKey("cfg.err.whitespaceOnly"), null, "Value must not be whitespace-only.");
      }
      return okResult(str);
    }

    if (kind === "string_slice") {
      if (cfg.itemFormat === "http_header") {
        return validateHeadersText(rawValue, {
          serverHeaders: cfg.serverHeaders,
          allowRedactedPreserve: cfg.allowRedactedPreserve,
        });
      }
      const items = parseStringList(rawValue, Boolean(cfg.preserveItemWhitespace));
      if (typeof cfg.maxItems === "number" && items.length > cfg.maxItems) {
        return failResult(i18nKey("cfg.err.tooManyItems"), { max: cfg.maxItems }, "At most " + cfg.maxItems + " entries are allowed.");
      }
      for (const item of items) {
        if (isRedactedValue(item)) {
          return failResult(i18nKey("cfg.err.redactedNotAllowed"), null, "Modified values must not contain [REDACTED]. Enter a real value or clear the field.");
        }
        if (hasAnyControlChar(item)) {
          return failResult(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.");
        }
        if (typeof cfg.maxItemBytes === "number" && utf8ByteLength(item) > cfg.maxItemBytes) {
          return failResult(i18nKey("cfg.err.itemTooLong"), { max: cfg.maxItemBytes }, "Each entry must be at most " + cfg.maxItemBytes + " bytes.");
        }
        if (cfg.itemFormat === "http_url" && !isValidHttpUrl(item)) {
          return failResult(i18nKey("cfg.err.invalidHttpUrl"), null, "Enter a valid http:// or https:// URL.");
        }
        if (cfg.itemFormat === "ip_or_cidr" && !isValidIPOrCIDR(item)) {
          return failResult(i18nKey("cfg.err.invalidIpOrCidr"), null, "Enter a valid IPv4/IPv6 address or CIDR prefix without zone identifier.");
        }
        if (cfg.itemFormat === "anti_leech_pattern" && item.startsWith("re:") && item.length === 3) {
          return failResult(i18nKey("cfg.err.emptyRegex"), null, "Regex pattern after 're:' must not be empty.");
        }
      }
      if (typeof cfg.maxJoinedBytes === "number" && utf8ByteLength(items.join(",")) > cfg.maxJoinedBytes) {
        return failResult(i18nKey("cfg.err.tooLong"), { max: cfg.maxJoinedBytes }, "Exceeds maximum length of " + cfg.maxJoinedBytes + " bytes.");
      }
      return okResult(items);
    }

    if (kind === "json") {
      const key = cfg.key || "";
      if (key === "proxy.rules") return validateProxyRules(rawValue);
      if (key === "schedule.windows") return validateScheduleWindows(rawValue);
      if (key === "hooks.webhooks") return validateWebhooks(rawValue, cfg.serverWebhooks);
      if (key === "automation.watch.dirs") return validateWatchDirs(rawValue);
      if (key === "automation.relocate.rules") return validateRelocateRules(rawValue, cfg.serverRelocateRules);
      if (typeof rawValue === "string") {
        const trimmed = rawValue.trim();
        if (!trimmed) return failResult(i18nKey("cfg.err.invalidJson"), null, "Enter valid JSON.");
        try {
          const parsed = JSON.parse(trimmed);
          if (parsed === null) {
            return failResult(i18nKey("cfg.err.invalidJson"), null, "Enter valid JSON.");
          }
          return okResult(parsed);
        } catch (_) {
          return failResult(i18nKey("cfg.err.invalidJson"), null, "Enter valid JSON.");
        }
      }
      if (rawValue === null || rawValue === undefined) {
        return failResult(i18nKey("cfg.err.invalidJson"), null, "Enter valid JSON.");
      }
      return okResult(rawValue);
    }

    return okResult(rawValue);
  }

  function validateField(fieldSchema, rawValue, serverValues) {
    if (!fieldSchema || !fieldSchema.key) return okResult(rawValue);
    const hint = getFieldHint(fieldSchema.key, fieldSchema.value_kind, fieldSchema.secret_kind);
    const opts = Object.assign({}, hint, {
      key: fieldSchema.key,
      enumValues: fieldSchema.enum_values,
    });
    if (fieldSchema.key === "hooks.webhooks" && serverValues) {
      opts.serverWebhooks = readConfigValue(serverValues, "hooks.webhooks");
    }
    if (fieldSchema.key === "automation.relocate.rules" && serverValues) {
      opts.serverRelocateRules = readConfigValue(serverValues, "automation.relocate.rules");
    }
    if (fieldSchema.key === "download.header" && serverValues) {
      opts.serverHeaders = readConfigValue(serverValues, "download.header");
    }
    return validateValueKind(fieldSchema.value_kind, rawValue, opts);
  }

  function toDraftValue(fieldSchema, serverVal) {
    if (!fieldSchema) return serverVal === undefined || serverVal === null ? "" : String(serverVal);
    const kind = fieldSchema.value_kind;
    if (kind === "bool") return serverVal === true;
    if (kind === "int" || kind === "float") {
      return serverVal === undefined || serverVal === null ? "" : String(serverVal);
    }
    if (kind === "string_slice") {
      const hint = getFieldHint(fieldSchema.key, kind, fieldSchema.secret_kind);
      return parseStringList(serverVal, Boolean(hint.preserveItemWhitespace || hint.itemFormat === "http_header")).join("\n");
    }
    if (kind === "json") {
      if (fieldSchema.key === "proxy.rules") return toProxyRulesDraft(serverVal);
      if (fieldSchema.key === "schedule.windows") return toWindowDraft(serverVal);
      if (fieldSchema.key === "hooks.webhooks") return toWebhookDraft(serverVal);
      if (fieldSchema.key === "automation.watch.dirs") return toWatchDirDraft(serverVal);
      if (fieldSchema.key === "automation.relocate.rules") return toRelocateRulesDraft(serverVal);
      try {
        return JSON.stringify(serverVal === undefined ? [] : serverVal, null, 2);
      } catch (_) {
        return "";
      }
    }
    return serverVal === undefined || serverVal === null ? "" : String(serverVal);
  }

  function valuesEqual(fieldSchema, a, b) {
    if (!fieldSchema) return JSON.stringify(a) === JSON.stringify(b);
    const kind = fieldSchema.value_kind;
    if (kind === "bool") return Boolean(a) === Boolean(b);
    if (kind === "byte_size" || kind === "byte_rate") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      const pa = parseByteSize(sa);
      const pb = parseByteSize(sb);
      return pa !== null && pb !== null && pa === pb;
    }
    if (kind === "int") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      return /^-?\d+$/.test(sa) && /^-?\d+$/.test(sb) && Number(sa) === Number(sb);
    }
    if (kind === "float") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      const na = parseStrictFloat(sa);
      const nb = parseStrictFloat(sb);
      return na !== null && nb !== null && na === nb;
    }
    if (kind === "duration") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      const pa = parseGoDurationNs(sa);
      const pb = parseGoDurationNs(sb);
      return pa !== null && pb !== null && pa === pb;
    }
    if (kind === "seed_time") {
      const sa = String(a === undefined || a === null ? "" : a).trim();
      const sb = String(b === undefined || b === null ? "" : b).trim();
      if (sa === sb) return true;
      if (sa === "unlimited" || sb === "unlimited") return sa === sb;
      const pa = parseGoDurationNs(sa);
      const pb = parseGoDurationNs(sb);
      return pa !== null && pb !== null && pa === pb;
    }
    if (kind === "string_slice") {
      const hint = getFieldHint(fieldSchema.key, kind, fieldSchema.secret_kind);
      const preserve = Boolean(hint.preserveItemWhitespace || hint.itemFormat === "http_header");
      const la = parseStringList(a, preserve);
      const lb = parseStringList(b, preserve);
      if (la.length !== lb.length) return false;
      for (let i = 0; i < la.length; i++) {
        if (la[i] !== lb[i]) return false;
      }
      return true;
    }
    if (kind === "json") {
      if (fieldSchema.key === "proxy.rules") {
        const la = Array.isArray(a) ? a.map(canonicalizeProxyRule) : [];
        const lb = Array.isArray(b) ? b.map(canonicalizeProxyRule) : [];
        return JSON.stringify(la) === JSON.stringify(lb);
      }
      if (fieldSchema.key === "schedule.windows") {
        const la = Array.isArray(a) ? a.map(canonicalizeWindow) : [];
        const lb = Array.isArray(b) ? b.map(canonicalizeWindow) : [];
        return JSON.stringify(la) === JSON.stringify(lb);
      }
      if (fieldSchema.key === "hooks.webhooks") {
        const la = Array.isArray(a) ? a.map(canonicalizeWebhook) : [];
        const lb = Array.isArray(b) ? b.map(canonicalizeWebhook) : [];
        return JSON.stringify(la) === JSON.stringify(lb);
      }
      if (fieldSchema.key === "automation.watch.dirs") {
        const la = Array.isArray(a) ? a.map(canonicalizeWatchDir) : [];
        const lb = Array.isArray(b) ? b.map(canonicalizeWatchDir) : [];
        return JSON.stringify(la) === JSON.stringify(lb);
      }
      if (fieldSchema.key === "automation.relocate.rules") {
        const ca = canonicalizeRelocateValue(a);
        const cb = canonicalizeRelocateValue(b);
        if (ca === null || cb === null) return false;
        return JSON.stringify(ca) === JSON.stringify(cb);
      }
      try {
        const pa = typeof a === "string" ? JSON.parse(a) : a;
        const pb = typeof b === "string" ? JSON.parse(b) : b;
        return JSON.stringify(pa) === JSON.stringify(pb);
      } catch (_) {
        return String(a ?? "") === String(b ?? "");
      }
    }
    return String(a === undefined || a === null ? "" : a) === String(b === undefined || b === null ? "" : b);
  }

  globalThis.kakeraConfigValidators = Object.freeze({
    SUPPORTED_VALUE_KINDS,
    WEEKDAYS,
    WEBHOOK_EVENTS,
    PROXY_KINDS,
    PROXY_ACTIONS,
    WATCH_ON_SUCCESS_OPTIONS,
    WATCH_ON_ERROR_OPTIONS,
    DEFAULT_WATCH_DIR_PATTERNS,
    RELOCATE_SOURCE_CHECKS,
    RELOCATE_VERIFY_MODES,
    RELOCATE_LOCATOR_TYPES,
    RELOCATE_PRESETS,
    RELOCATE_HTTP_SCOPES,
    RELOCATE_HTTP_METHODS,
    RELOCATE_FILE_FORMATS,
    RELOCATE_MATCH_PROTOCOLS,
    RELOCATE_MATCH_STATES,
    MAX_STRING_BYTES,
    MAX_SELECTABLE_FILE_INDEX,
    makeErrDesc,
    cloneValue,
    readConfigValue,
    utf8ByteLength,
    hasControlChars,
    hasAnyControlChar,
    isRedactedValue,
    hasDotDotSegment,
    isAbsolutePath,
    parseByteSize,
    parseGoDurationNs,
    parseStrictFloat,
    isValidIPv4,
    parseIPv6Groups,
    isValidIPv6,
    isValidCIDR,
    isValidIPOrCIDR,
    isLoopbackListenAddr,
    isValidHttpUrl,
    isValidDomainSuffix,
    parseStringList,
    validateProxyUrl,
    validateProxyOverride,
    validateSeedTime,
    COMPAT_INTRINSIC_ROUTES,
    validateCompatPathPrefix,
    compatEffectivePrefix,
    compatPrefixesOverlap,
    validateCompatPrefixesDisjoint,
    validateCompatUsername,
    validateFileSelection,
    validateChecksum,
    validateHeadersText,
    toProxyRulesDraft,
    canonicalizeProxyRule,
    validateProxyRuleRow,
    validateProxyRules,
    toWindowDraft,
    canonicalizeWindow,
    validateScheduleWindows,
    toWebhookDraft,
    canonicalizeWebhook,
    resolveWebhookSecretValue,
    resolveWebhookHeaderValue,
    canPreserveWebhookRedacted,
    canPreserveHeaderRedacted,
    computeWebhookPreserveSig,
    validateWebhooks,
    toWatchDirDraft,
    canonicalizeWatchDir,
    validateWatchDirs,
    makeEmptyRelocateRule,
    makeEmptyRelocateLocator,
    uniqueRelocateRuleId,
    makeRelocatePresetRule,
    parseRelocateImportJson,
    toRelocateRulesDraft,
    draftRuleToWire,
    serializeRelocateDraftToJson,
    canPreserveRelocateHeaderRedacted,
    hasRelocateRedactedHeaders,
    computeRelocatePreserveSig,
    findRelocatePathOverlaps,
    computeRelocateEditorHints,
    isSensitiveHeaderName,
    validateRelocateRules,
    getFieldHint,
    validateValueKind,
    validateField,
    toDraftValue,
    valuesEqual,
  });
})();
