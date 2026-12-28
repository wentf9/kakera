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

  // Sparse client-side UX constraint hints (server config.Validate() remains SSOT).
  // Uses prefix/suffix helpers to avoid maintaining a 155-key duplicate schema table.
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
    getFieldHint,
    validateValueKind,
    validateField,
    toDraftValue,
    valuesEqual,
  });
})();
