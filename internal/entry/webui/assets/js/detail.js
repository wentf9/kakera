(() => {
  "use strict";

  const POLL_MS = 2000;
  const PIECE_GRID_THRESHOLD = 1024;
  const TAB_IDS = ["overview", "files", "uris", "servers", "peers", "pieces", "options"];

  const PEER_CLIENT_MAP = {
    AG: "Ares",
    AR: "aria2",
    AZ: "Azureus/Vuze",
    BC: "BitComet",
    BT: "BitTorrent",
    DE: "Deluge",
    FD: "Free Download Manager",
    KK: "Kakera",
    KT: "KTorrent",
    LT: "libtorrent",
    lt: "libTorrent",
    qB: "qBittorrent",
    RT: "rTorrent",
    SD: "Thunder",
    TR: "Transmission",
    UT: "uTorrent",
    XL: "Xunlei",
  };

  const PROTOCOL_FALLBACKS = {
    http: "HTTP",
    bt: "BT",
    hls: "HLS",
    dash: "DASH",
    ftp: "FTP",
    sftp: "SFTP",
    webdav: "WebDAV",
    s3: "S3",
    unknown: "Other",
  };

  let kakera = null;
  let mountEl = null;
  let rootEl = null;
  let drawerEl = null;
  let headerEl = null;
  let tabsEl = null;
  let bodyEl = null;
  let prevFocusedEl = null;
  let releaseFocusTrap = null;
  let themeObserver = null;
  let colorSchemeMedia = null;
  let piecesResizeObserver = null;
  let piecesResizeFallbackHandler = null;
  let piecesResizeRaf = null;
  let piecesCanvasCtx = null;

  const state = {
    open: false,
    gid: "",
    activeTab: "overview",
    loading: false,
    notFound: false,
    loadError: null,
    actionBusy: false,
    fetchSeq: 0,
    inFlight: false,
    pollTimer: null,
    refreshTimer: null,
    lastTheme: "",

    status: null,
    files: [],
    uris: [],
    servers: [],
    peers: [],
    options: {},
    v2Task: null,
    lastOptionsSig: "",

    baselineFiles: new Set(),
    selectedFiles: new Set(),
    filesDirty: false,
    filesError: null,
    filesSaving: false,
    priorityBusy: new Set(),

    delUris: new Set(),
    uriFileIndex: "1",
    uriPosition: "",
    uriAddText: "",
    uriError: null,
    uriSaving: false,
    hotswapUrisText: "",
    hotswapHeadersText: "",
    hotswapError: null,
    hotswapSaving: false,

    piecesSig: "",
    pieceCanvasMeta: null,

    dirtyOptions: new Map(),
    optionControllers: new Map(),
    addedCustomKeys: new Set(),
    customNewKey: "",
    customNewVal: "",
    customError: null,
    optionsError: null,
    optionsSaving: false,
    optionsDomSig: "",

    taxonomySaving: false,
    taxonomyError: null,
    tagInputDraft: "",
  };

  // Keep bare t/i18nKey/makeLocalizedError wrappers so i18n_test.go's static key scanner discovers all keys.

  function i18nKey(key) {
    if (kakera && typeof kakera.i18nKey === "function") {
      return kakera.i18nKey(key);
    }
    return key;
  }

  function t(key, params, fallback) {
    if (kakera && typeof kakera.t === "function") {
      return kakera.t(key, params, fallback);
    }
    return fallback !== undefined ? fallback : key;
  }

  function makeLocalizedError(key, params, fallback) {
    if (kakera && typeof kakera.makeLocalizedError === "function") {
      return kakera.makeLocalizedError(key, params, fallback);
    }
    const err = new Error(t(key, params, fallback));
    err.i18nKey = key;
    err.i18nParams = params || null;
    err.i18nFallback = fallback;
    return err;
  }

  function makeMsgDesc(key, params, err, fallback) {
    return {
      key: key || "",
      params: params || null,
      err: err || null,
      fallback: fallback,
    };
  }

  function renderMsgDesc(desc) {
    if (!desc) return "";
    if (typeof desc === "string") return desc;
    if (kakera && typeof kakera.renderMessage === "function") {
      return kakera.renderMessage(desc);
    }
    if (desc.key) {
      const params = Object.assign({}, desc.params || null);
      if (desc.err) {
        params.message = formatErrMsg(desc.err);
      }
      return t(desc.key, params, desc.fallback);
    }
    if (desc.err) {
      return formatErrMsg(desc.err);
    }
    return desc.fallback ? String(desc.fallback) : "";
  }

  function normalizeRpcError(errObj, fallbackKey, fallbackMsg) {
    if (!errObj) {
      return makeLocalizedError(fallbackKey, null, fallbackMsg);
    }
    if (errObj.i18nKey) {
      return errObj;
    }
    if (errObj.message) {
      const hasCode = errObj.code !== undefined && errObj.code !== null;
      const msgStr = String(errObj.message);
      const fullMsg =
        hasCode && !msgStr.includes("[" + errObj.code + "]")
          ? msgStr + " [" + errObj.code + "]"
          : msgStr;
      const e = new Error(fullMsg);
      if (hasCode) e.code = errObj.code;
      return e;
    }
    if (errObj.code !== undefined && errObj.code !== null) {
      const e = makeLocalizedError(
        "error.rpcGenericWithCode",
        { code: errObj.code },
        "RPC error [" + errObj.code + "]"
      );
      e.code = errObj.code;
      return e;
    }
    return makeLocalizedError(fallbackKey, null, fallbackMsg);
  }

  function showToast(key, params, kind, fallback) {
    if (kakera && typeof kakera.showToast === "function") {
      kakera.showToast(key, params, kind, fallback);
    }
  }

  function showError(key, params, err, fallback) {
    if (kakera && typeof kakera.showError === "function") {
      kakera.showError(key, params, err, fallback);
    }
  }

  function formatErrMsg(err) {
    if (kakera && typeof kakera.formatErrorDetail === "function") {
      return kakera.formatErrorDetail(err);
    }
    if (err && err.message) return String(err.message);
    return String(err || t("common.unknown", null, "unknown"));
  }

  function parseNum(v) {
    if (kakera && typeof kakera.parseNum === "function") {
      return kakera.parseNum(v);
    }
    const n = Number(v);
    return Number.isFinite(n) && n >= 0 ? n : 0;
  }

  function formatBytes(v) {
    if (kakera && typeof kakera.formatBytes === "function") {
      return kakera.formatBytes(v);
    }
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let val = parseNum(v);
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    return (idx === 0 ? String(Math.round(val)) : val.toFixed(val >= 100 ? 0 : 1)) + " " + units[idx];
  }

  function formatSpeed(v) {
    if (kakera && typeof kakera.formatSpeed === "function") {
      return kakera.formatSpeed(v);
    }
    return formatBytes(v) + "/s";
  }

  function formatETA(total, completed, speed) {
    if (kakera && typeof kakera.formatETA === "function") {
      return kakera.formatETA(total, completed, speed);
    }
    return t("time.etaUnknown", null, "--");
  }

  function formatTimestamp(ts) {
    if (!ts) return "--";
    if (kakera && typeof kakera.formatTimestamp === "function") {
      return kakera.formatTimestamp(ts);
    }
    try {
      const d = ts instanceof Date ? ts : new Date(ts);
      if (Number.isNaN(d.getTime())) return String(ts);
      return d.toLocaleString();
    } catch (_) {
      return String(ts);
    }
  }

  function formatStatusLabel(status) {
    if (kakera && typeof kakera.formatStatusLabel === "function") {
      return kakera.formatStatusLabel(status);
    }
    return String(status || t("common.unknown", null, "unknown"));
  }

  function formatStateLabel(fineState) {
    if (kakera && typeof kakera.formatStateLabel === "function") {
      return kakera.formatStateLabel(fineState);
    }
    return String(fineState || t("common.unknown", null, "unknown"));
  }

  function statusBadgeClass(status) {
    if (kakera && typeof kakera.statusBadgeClass === "function") {
      return kakera.statusBadgeClass(status);
    }
    return "badge badge-muted";
  }

  function taskDisplayName(task) {
    if (kakera && typeof kakera.taskDisplayName === "function") {
      return kakera.taskDisplayName(task);
    }
    return (task && task.gid) || t("common.unknown", null, "unknown");
  }

  function isBitTorrentTask(task) {
    if (!task) return false;
    if (kakera && typeof kakera.isBitTorrentTask === "function") {
      return Boolean(kakera.isBitTorrentTask(task));
    }
    return Boolean(task.bittorrent || task.infoHash || (state.v2Task && state.v2Task.protocol === "bt"));
  }

  function inferProtocol(task) {
    if (state.v2Task && state.v2Task.protocol) {
      return String(state.v2Task.protocol).toLowerCase();
    }
    if (kakera && typeof kakera.inferProtocol === "function" && task) {
      return String(kakera.inferProtocol(task) || "http").toLowerCase();
    }
    return isBitTorrentTask(task) ? "bt" : "http";
  }

  function formatProtocolLabel(proto) {
    if (kakera && typeof kakera.formatProtocolLabel === "function") {
      return kakera.formatProtocolLabel(proto);
    }
    const raw = String(proto || "").trim().toLowerCase();
    let norm = "unknown";
    if (raw === "http" || raw === "https") norm = "http";
    else if (raw === "bt" || raw === "bittorrent" || raw === "magnet" || raw === "torrent") norm = "bt";
    else if (raw === "hls" || raw === "hls+http" || raw === "hls+https" || raw === "m3u8") norm = "hls";
    else if (raw === "dash" || raw === "dash+http" || raw === "dash+https" || raw === "mpd") norm = "dash";
    else if (raw === "ftp" || raw === "ftps") norm = "ftp";
    else if (raw === "sftp") norm = "sftp";
    else if (raw === "webdav" || raw === "webdavs" || raw === "dav" || raw === "davs") norm = "webdav";
    else if (raw === "s3") norm = "s3";
    return t("protocol." + norm, null, PROTOCOL_FALLBACKS[norm] || PROTOCOL_FALLBACKS.unknown);
  }

  async function copyToClipboard(text) {
    if (!text) return;
    if (kakera && typeof kakera.copyText === "function") {
      await kakera.copyText(text);
      return;
    }
    try {
      if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
        await navigator.clipboard.writeText(text);
      }
    } catch (_) {
    }
  }

  async function confirmDialog(opts) {
    if (kakera && typeof kakera.confirm === "function") {
      const res = await kakera.confirm(opts);
      return opts && opts.checkbox ? res : Boolean(res);
    }
    return opts && opts.checkbox ? { confirmed: true, checked: false } : true;
  }

  function deleteFilesCheckboxOpt() {
    if (!hasApiV2()) return null;
    return {
      labelKey: "confirm.deleteFilesLabel",
      labelFallback: "Also delete files from disk",
      defaultChecked: false,
    };
  }

  function unwrapConfirmResult(res, hasCheckbox) {
    if (hasCheckbox) {
      return {
        confirmed: Boolean(res && res.confirmed),
        checked: Boolean(res && res.confirmed && res.checked),
      };
    }
    return { confirmed: Boolean(res), checked: false };
  }

  function dom(tag, props, children) {
    const node = document.createElement(tag);
    if (props) {
      for (const [k, v] of Object.entries(props)) {
        if (v === undefined || v === null || v === false) continue;
        if (k === "className") {
          node.className = String(v);
        } else if (k === "textContent") {
          node.textContent = String(v);
        } else if (k === "value") {
          node.value = String(v);
        } else if (k === "checked") {
          node.checked = Boolean(v);
        } else if (k === "disabled") {
          node.disabled = Boolean(v);
        } else if (k === "dataset" && typeof v === "object") {
          for (const [dk, dv] of Object.entries(v)) {
            if (dv !== undefined && dv !== null) node.dataset[dk] = String(dv);
          }
        } else if (k.startsWith("on") && typeof v === "function") {
          node.addEventListener(k.slice(2).toLowerCase(), v);
        } else if (v === true) {
          node.setAttribute(k, "");
        } else {
          node.setAttribute(k, String(v));
        }
      }
    }
    if (children !== undefined && children !== null) {
      appendChildren(node, children);
    }
    return node;
  }

  function appendChildren(parent, children) {
    if (Array.isArray(children)) {
      for (const ch of children) {
        appendChildren(parent, ch);
      }
      return;
    }
    if (children === undefined || children === null || children === false) return;
    if (children instanceof Node) {
      parent.appendChild(children);
    } else {
      parent.appendChild(document.createTextNode(String(children)));
    }
  }

  async function callApiJson(path, init) {
    const res = await kakera.apiFetch(path, init);
    if (res && typeof res.json === "function" && "ok" in res) {
      let body = null;
      try {
        body = await res.json();
      } catch (_) {
        body = null;
      }
      if (!res.ok) {
        const err =
          body && body.message
            ? new Error(String(body.message))
            : makeLocalizedError("error.apiHttp", { status: res.status }, "API HTTP " + res.status);
        err.status = res.status;
        if (body && body.code) {
          err.code = String(body.code);
        }
        throw err;
      }
      return body;
    }
    return res;
  }

  function normalizeMulticallResults(rawResults) {
    if (!Array.isArray(rawResults) || rawResults.length === 0) return [];
    const isAria2Tuple = rawResults.some((entry) => Array.isArray(entry));
    const isResultWrapper =
      !isAria2Tuple &&
      rawResults[0] &&
      typeof rawResults[0] === "object" &&
      "ok" in rawResults[0];

    return rawResults.map((entry) => {
      if (isAria2Tuple) {
        if (Array.isArray(entry)) {
          return { ok: true, value: entry[0], error: null };
        }
        return { ok: false, value: null, error: entry };
      }
      if (isResultWrapper) {
        if (entry && entry.ok) {
          return { ok: true, value: "result" in entry ? entry.result : entry.value, error: null };
        }
        return { ok: false, value: null, error: (entry && entry.error) || entry };
      }
      if (
        entry &&
        typeof entry === "object" &&
        !Array.isArray(entry) &&
        entry.code !== undefined &&
        entry.message !== undefined &&
        !("gid" in entry)
      ) {
        return { ok: false, value: null, error: entry };
      }
      return { ok: true, value: entry, error: null };
    });
  }

  async function runBatchedRpc(calls) {
    if (kakera && typeof kakera.rpcMulticall === "function") {
      const raw = await kakera.rpcMulticall(calls);
      return normalizeMulticallResults(raw);
    }
    const settled = await Promise.allSettled(
      calls.map((c) => kakera.rpcCall(c.methodName, c.params))
    );
    return settled.map((item) =>
      item.status === "fulfilled"
        ? { ok: true, value: item.value, error: null }
        : { ok: false, value: null, error: item.reason }
    );
  }

  function hasApiV2() {
    return Boolean(kakera && kakera.state && kakera.state.capabilities && kakera.state.capabilities.apiV2);
  }

  function hasHotswapCapability() {
    const caps = kakera && kakera.state && kakera.state.capabilities;
    return Boolean(caps && caps.apiV2 && caps.hasHotswap);
  }

  function hasCategoriesCap() {
    return Boolean(kakera && kakera.taxonomy && typeof kakera.taxonomy.hasCategories === "function" && kakera.taxonomy.hasCategories());
  }

  function hasTagsCap() {
    return Boolean(kakera && kakera.taxonomy && typeof kakera.taxonomy.hasTags === "function" && kakera.taxonomy.hasTags());
  }

  function getCurrentTaskTaxonomy() {
    const v2 = state.v2Task || (state.gid ? findCachedV2Meta(state.gid) : null);
    const category = v2 && typeof v2.category === "string" ? v2.category : "";
    const tags = v2 && Array.isArray(v2.tags) ? v2.tags.map((tg) => String(tg)).filter(Boolean) : [];
    return { category: category, tags: tags };
  }

  function isLivePolling() {
    return Boolean(kakera && kakera.state && kakera.state.polling);
  }

  function findCachedTask(gid) {
    const tasks = kakera && kakera.state && kakera.state.tasks;
    if (!tasks) return null;
    const buckets = [tasks.active, tasks.waiting, tasks.stopped];
    for (const list of buckets) {
      if (!Array.isArray(list)) continue;
      for (const item of list) {
        if (item && item.gid === gid) return item;
      }
    }
    return null;
  }

  function findCachedV2Meta(gid) {
    const map = kakera && kakera.state && kakera.state.tasks && kakera.state.tasks.v2MetaByGid;
    if (!map) return null;
    if (typeof map.get === "function") return map.get(gid) || null;
    return map[gid] || null;
  }

  function getVerifiedLengthValue(statusObj) {
    if (statusObj && Object.prototype.hasOwnProperty.call(statusObj, "verifiedLength")) {
      const v = statusObj.verifiedLength;
      if (v !== undefined && v !== null && String(v) !== "") return parseNum(v);
    }
    if (statusObj && Object.prototype.hasOwnProperty.call(statusObj, "verified_length")) {
      const v = statusObj.verified_length;
      if (v !== undefined && v !== null && String(v) !== "") return parseNum(v);
    }
    const v2 =
      state.v2Task && statusObj && state.v2Task.gid === statusObj.gid
        ? state.v2Task
        : statusObj && statusObj.gid
          ? findCachedV2Meta(statusObj.gid)
          : null;
    if (
      v2 &&
      String(v2.state || "").toLowerCase() === "verifying" &&
      v2.verified_length !== undefined &&
      v2.verified_length !== null &&
      String(v2.verified_length) !== ""
    ) {
      return parseNum(v2.verified_length);
    }
    return null;
  }

  function hasVerifiedLength(statusObj) {
    return getVerifiedLengthValue(statusObj) !== null;
  }

  function resolveFineState(statusObj, v2Task) {
    if (v2Task && v2Task.state) {
      return String(v2Task.state).toLowerCase();
    }
    const cachedV2 = statusObj && statusObj.gid ? findCachedV2Meta(statusObj.gid) : null;
    if (cachedV2 && cachedV2.state) {
      return String(cachedV2.state).toLowerCase();
    }
    if (!statusObj) return "unknown";
    if (hasVerifiedLength(statusObj)) return "verifying";
    if (statusObj.status === "active" && String(statusObj.seeder) === "true") return "seeding";
    if (statusObj.status === "waiting") return "pending";
    if (statusObj.status === "complete") return "completed";
    return String(statusObj.status || "unknown").toLowerCase();
  }

  function computeMutability(statusObj, v2Task) {
    const coarse = String((statusObj && statusObj.status) || "unknown").toLowerCase();
    const fine = resolveFineState(statusObj, v2Task);
    const isFinalizing = fine === "finalizing";
    const isTerminal =
      fine === "completed" ||
      fine === "removed" ||
      coarse === "complete" ||
      coarse === "removed";
    const allLocked = isFinalizing || isTerminal;
    const isActiveReport =
      coarse === "active" ||
      fine === "resolving" ||
      fine === "active" ||
      fine === "verifying" ||
      fine === "finalizing" ||
      fine === "seeding";
    const hasPartialData = parseNum(statusObj && statusObj.completedLength) > 0;
    const isVerifyingOrSeeding =
      fine === "verifying" ||
      fine === "seeding" ||
      hasVerifiedLength(statusObj) ||
      String((statusObj && statusObj.seeder) || "") === "true";

    return {
      coarse,
      fine,
      isFinalizing,
      isTerminal,
      allLocked,
      isActiveReport,
      hasPartialData,
      isVerifyingOrSeeding,
      canEditSelectFile: !allLocked && !isVerifyingOrSeeding,
      canEditUris: !allLocked,
      canEditOptions: !allLocked,
    };
  }

  function compressFileSelection(indices) {
    const sorted = Array.from(
      new Set(indices.filter((n) => Number.isInteger(n) && n >= 1))
    ).sort((a, b) => a - b);
    if (sorted.length === 0) return "";
    const parts = [];
    let start = sorted[0];
    let end = sorted[0];
    for (let i = 1; i < sorted.length; i++) {
      if (sorted[i] === end + 1) {
        end = sorted[i];
      } else {
        parts.push(start === end ? String(start) : start + "-" + end);
        start = sorted[i];
        end = sorted[i];
      }
    }
    parts.push(start === end ? String(start) : start + "-" + end);
    return parts.join(",");
  }

  function setsEqual(a, b) {
    if (a.size !== b.size) return false;
    for (const v of a) {
      if (!b.has(v)) return false;
    }
    return true;
  }

  function decodeBitfield(hexStr, numPieces) {
    const hex = String(hexStr || "").trim();
    const total = Math.max(0, Math.floor(numPieces));
    if (!hex || total === 0) {
      return { bits: null, total: total, completed: 0 };
    }
    const bits = new Uint8Array(total);
    let completed = 0;
    for (let i = 0; i < total; i++) {
      const nibbleIdx = i >> 2;
      if (nibbleIdx >= hex.length) break;
      const nibble = parseInt(hex[nibbleIdx], 16);
      if (Number.isNaN(nibble)) continue;
      if (((nibble >> (3 - (i & 3))) & 1) === 1) {
        bits[i] = 1;
        completed++;
      }
    }
    return { bits: bits, total: total, completed: completed };
  }

  function decodePeerIdBytes(raw) {
    const s = String(raw || "");
    const bytes = [];
    for (let i = 0; i < s.length; i++) {
      if (s[i] === "%" && i + 2 < s.length) {
        const hex = s.slice(i + 1, i + 3);
        if (/^[0-9a-fA-F]{2}$/.test(hex)) {
          bytes.push(parseInt(hex, 16));
          i += 2;
          continue;
        }
      }
      bytes.push(s.charCodeAt(i) & 0xff);
    }
    return bytes;
  }

  function formatPeerId(raw) {
    if (!raw) return "--";
    const bytes = decodePeerIdBytes(raw);
    if (bytes.length === 0) return "--";
    if (bytes.length >= 8 && bytes[0] === 45 && bytes[7] === 45) {
      const code = String.fromCharCode(bytes[1], bytes[2]);
      const ver = String.fromCharCode(bytes[3], bytes[4], bytes[5], bytes[6]);
      if (PEER_CLIENT_MAP[code] && /^[0-9A-Za-z]+$/.test(ver)) {
        return PEER_CLIENT_MAP[code] + " (" + code + ver + ")";
      }
      if (/^[A-Za-z]{2}[0-9A-Za-z]{4}$/.test(code + ver)) {
        return "-" + code + ver + "-";
      }
    }
    let asciiPrefix = "";
    for (let i = 0; i < bytes.length; i++) {
      const b = bytes[i];
      if (b >= 32 && b <= 126) asciiPrefix += String.fromCharCode(b);
      else break;
    }
    if (asciiPrefix.length >= 4) {
      return asciiPrefix.slice(0, 20);
    }
    const printable = bytes
      .map((b) => (b >= 32 && b <= 126 ? String.fromCharCode(b) : ""))
      .join("");
    if (printable.length >= 4) {
      return printable.slice(0, 20);
    }
    const hex = bytes
      .slice(0, 8)
      .map((b) => b.toString(16).padStart(2, "0"))
      .join("");
    return bytes.length > 8 ? hex + "..." : hex;
  }

  function formatPeerAddress(ip, port) {
    const host = String(ip || "");
    const p = String(port || "");
    if (!host) return "--";
    if (!p) return host;
    if (host.includes(":") && !host.startsWith("[")) {
      return "[" + host + "]:" + p;
    }
    return host + ":" + p;
  }

  function computePeerProgress(peer, totalPieces) {
    if (String(peer.seeder) === "true" && !peer.bitfield) {
      return 100;
    }
    const hex = String(peer.bitfield || "").trim();
    if (!hex) return 0;
    const total = totalPieces > 0 ? totalPieces : hex.length * 4;
    if (total <= 0) return 0;
    const decoded = decodeBitfield(hex, total);
    return Math.min(100, (decoded.completed / total) * 100);
  }

  function isValidHeaderLine(line) {
    if (!line || /[\r\n\0]/.test(line)) return false;
    const idx = line.indexOf(":");
    if (idx <= 0) return false;
    const name = line.slice(0, idx).trim();
    return /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/.test(name);
  }

  function isValidCustomKey(key) {
    const schema = window.kakeraOptionsSchema;
    if (schema && typeof schema.isValidCustomKey === "function") {
      return Boolean(schema.isValidCustomKey(key));
    }
    return typeof key === "string" && key.length > 0 && key.length <= 64 && /^[a-z0-9][a-z0-9-]*$/.test(key);
  }

  function isForbiddenCustomKey(key) {
    const schema = window.kakeraOptionsSchema;
    if (schema && typeof schema.isForbiddenCustomKey === "function") {
      return Boolean(schema.isForbiddenCustomKey(key));
    }
    const k = String(key || "").toLowerCase().trim();
    if (k === "rpc" || k.startsWith("rpc-")) return true;
    const blockedSubstrings = [
      "passwd",
      "password",
      "secret",
      "token",
      "passkey",
      "credential",
      "cookie",
      "authorization",
    ];
    for (const marker of blockedSubstrings) {
      if (k.includes(marker)) return true;
    }
    const segs = k.split("-");
    return segs.includes("key") || segs.includes("keys") || segs.includes("user");
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(str).length;
    }
    return str.length;
  }

  function isRedactedPlaceholder(val) {
    const str = Array.isArray(val)
      ? val.join("\n")
      : String(val === undefined || val === null ? "" : val);
    const schema = window.kakeraOptionsSchema;
    if (schema && typeof schema.isRedactedValue === "function") {
      return Boolean(schema.isRedactedValue(str));
    }
    return str.toUpperCase().includes("[REDACTED]");
  }

  function normalizeValidationResult(res, fallbackVal) {
    if (res === undefined || res === null || res === true || res === "") {
      return { ok: true, error: "", errorKey: "", errorParams: null, fallback: "", value: fallbackVal };
    }
    if (typeof res === "string") {
      return { ok: false, error: res, errorKey: "", errorParams: null, fallback: res, value: fallbackVal };
    }
    if (typeof res === "object") {
      if (res.ok === true || res.valid === true) {
        return {
          ok: true,
          error: "",
          errorKey: "",
          errorParams: null,
          fallback: "",
          value: res.value !== undefined ? res.value : fallbackVal,
        };
      }
      if (res.ok === false || res.valid === false) {
        const fb = String(res.message || res.error || "Invalid value");
        const errorKey = res.errorKey ? String(res.errorKey) : "";
        const errorParams = res.errorParams || null;
        const msg = errorKey ? t(errorKey, errorParams, fb) : fb;
        return {
          ok: false,
          error: msg,
          errorKey: errorKey,
          errorParams: errorParams,
          fallback: fb,
          value: fallbackVal,
        };
      }
    }
    return { ok: true, error: "", errorKey: "", errorParams: null, fallback: "", value: fallbackVal };
  }

  function validateTaskOptionValue(schema, def, rawVal) {
    let check = { ok: true, error: "", errorKey: "", errorParams: null, fallback: "", value: rawVal };
    if (schema && typeof schema.validateOption === "function") {
      check = normalizeValidationResult(schema.validateOption(def, rawVal), rawVal);
    }
    if (check.ok && def && def.redacted && isRedactedPlaceholder(rawVal)) {
      const fb = "Replace redacted placeholder with a real value before saving.";
      const errKey = i18nKey("opt.err.redactedNotAllowed");
      return {
        ok: false,
        error: t(errKey, null, fb),
        errorKey: errKey,
        errorParams: null,
        fallback: fb,
        value: rawVal,
      };
    }
    return check;
  }

  function validateCustomOptionValue(rawVal) {
    const schema = window.kakeraOptionsSchema;
    if (schema && typeof schema.validateCustomValue === "function") {
      return normalizeValidationResult(schema.validateCustomValue(rawVal, t), rawVal);
    }
    const s = rawVal === undefined || rawVal === null ? "" : String(rawVal);
    if (utf8ByteLength(s) > 4096) {
      const fb = "Exceeds maximum length of 4096 bytes.";
      const errKey = i18nKey("opt.err.tooLong");
      return {
        ok: false,
        error: t(errKey, { max: 4096 }, fb),
        errorKey: errKey,
        errorParams: { max: 4096 },
        fallback: fb,
        value: s,
      };
    }
    if (/[\x00-\x1f\x7f]/.test(s)) {
      const fb = "Must not contain NUL, CR, or LF characters.";
      const errKey = i18nKey("opt.err.controlChars");
      return {
        ok: false,
        error: t(errKey, null, fb),
        errorKey: errKey,
        errorParams: null,
        fallback: fb,
        value: s,
      };
    }
    return { ok: true, error: "", errorKey: "", errorParams: null, fallback: "", value: s };
  }

  function makeCheckDetailError(check) {
    if (check && check.errorKey) {
      return makeLocalizedError(
        check.errorKey,
        check.errorParams || null,
        check.fallback || check.error || check.errorKey
      );
    }
    return new Error((check && (check.error || check.fallback)) || "Invalid value");
  }

  function hasUnsavedUrisEdits() {
    return (
      state.delUris.size > 0 ||
      state.uriAddText.trim() !== "" ||
      state.uriPosition.trim() !== ""
    );
  }

  function hasUnsavedHotswapEdits() {
    return (
      state.hotswapUrisText.trim() !== "" ||
      state.hotswapHeadersText.trim() !== ""
    );
  }

  function hasUnsavedOptionsEdits() {
    return state.dirtyOptions.size > 0;
  }

  function hasAnyUnsavedEdits() {
    return (
      state.filesDirty ||
      hasUnsavedUrisEdits() ||
      hasUnsavedHotswapEdits() ||
      hasUnsavedOptionsEdits()
    );
  }

  function isFocusInside(container) {
    const active = document.activeElement;
    return Boolean(container && active && container.contains(active));
  }

  function clearCachedTaskData() {
    state.status = null;
    state.files = [];
    state.uris = [];
    state.servers = [];
    state.peers = [];
    state.options = {};
    state.v2Task = null;
    state.lastOptionsSig = "";

    state.baselineFiles = new Set();
    state.selectedFiles = new Set();
    state.filesDirty = false;

    state.delUris = new Set();

    state.piecesSig = "";
    state.pieceCanvasMeta = null;

    state.dirtyOptions = new Map();
    state.optionControllers = new Map();
    state.addedCustomKeys = new Set();
    state.optionsDomSig = "";
  }

  function resetTaskDrafts() {
    clearCachedTaskData();
    state.notFound = false;
    state.loadError = null;
    state.actionBusy = false;

    state.filesError = null;
    state.filesSaving = false;

    state.uriFileIndex = "1";
    state.uriPosition = "";
    state.uriAddText = "";
    state.uriError = null;
    state.uriSaving = false;
    state.hotswapUrisText = "";
    state.hotswapHeadersText = "";
    state.hotswapError = null;
    state.hotswapSaving = false;

    state.customNewKey = "";
    state.customNewVal = "";
    state.customError = null;
    state.optionsError = null;
    state.optionsSaving = false;

    state.taxonomySaving = false;
    state.taxonomyError = null;
    state.tagInputDraft = "";
  }

  function teardownPiecesResizeObserver() {
    if (piecesResizeObserver) {
      try {
        piecesResizeObserver.disconnect();
      } catch (_) {
      }
      piecesResizeObserver = null;
    }
    if (piecesResizeFallbackHandler) {
      window.removeEventListener("resize", piecesResizeFallbackHandler);
      piecesResizeFallbackHandler = null;
    }
    if (piecesResizeRaf !== null) {
      if (typeof cancelAnimationFrame === "function") {
        cancelAnimationFrame(piecesResizeRaf);
      } else {
        clearTimeout(piecesResizeRaf);
      }
      piecesResizeRaf = null;
    }
    piecesCanvasCtx = null;
  }

  function openDrawer(gid, tab) {
    if (!gid || !rootEl) return;
    const cleanGid = String(gid).trim();
    if (!cleanGid) return;

    const switchingTask = state.gid !== cleanGid;
    const wasOpen = state.open;
    if (!wasOpen) {
      prevFocusedEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }

    state.open = true;
    state.gid = cleanGid;
    if (tab && TAB_IDS.includes(tab)) {
      state.activeTab = tab;
    } else if (switchingTask) {
      state.activeTab = "overview";
    }

    if (switchingTask) {
      teardownPiecesResizeObserver();
      resetTaskDrafts();
      const cached = findCachedTask(cleanGid);
      if (cached) {
        state.status = cached;
        state.files = Array.isArray(cached.files) ? cached.files : [];
        syncFileSelectionBaseline(state.files, true);
      }
      const cachedV2 = findCachedV2Meta(cleanGid);
      if (cachedV2) {
        state.v2Task = cachedV2;
      }
      state.loading = !cached;
    }

    rootEl.classList.add("detail-open");
    rootEl.setAttribute("aria-hidden", "false");
    renderAll(true);

    if (!releaseFocusTrap && kakera && typeof kakera.trapFocus === "function" && drawerEl) {
      releaseFocusTrap = kakera.trapFocus(drawerEl);
    }

    if (drawerEl) {
      drawerEl.focus({ preventScroll: true });
    }

    startAutoRefresh();
    fetchDetailData({ force: true });
  }

  function closeDrawer() {
    state.inFlight = false;
    teardownPiecesResizeObserver();
    if (!state.open) return;
    state.open = false;
    state.fetchSeq++;
    stopAutoRefresh();
    if (state.refreshTimer !== null) {
      clearTimeout(state.refreshTimer);
      state.refreshTimer = null;
    }
    if (rootEl) {
      rootEl.classList.remove("detail-open");
      rootEl.setAttribute("aria-hidden", "true");
    }
    if (releaseFocusTrap) {
      const rel = releaseFocusTrap;
      releaseFocusTrap = null;
      try {
        rel();
      } catch (_) {
      }
    }
    if (prevFocusedEl && document.contains(prevFocusedEl) && document.activeElement !== prevFocusedEl) {
      try {
        prevFocusedEl.focus({ preventScroll: true });
      } catch (_) {
      }
    }
    prevFocusedEl = null;
  }

  function startAutoRefresh() {
    stopAutoRefresh();
    if (!state.open) return;
    state.pollTimer = setInterval(() => {
      if (state.open && !document.hidden && isLivePolling()) {
        fetchDetailData({ force: false });
      }
    }, POLL_MS);
  }

  function stopAutoRefresh() {
    if (state.pollTimer !== null) {
      clearInterval(state.pollTimer);
      state.pollTimer = null;
    }
  }

  function scheduleImmediateRefresh() {
    if (!state.open || !state.gid) return;
    if (state.refreshTimer !== null) {
      clearTimeout(state.refreshTimer);
    }
    state.refreshTimer = setTimeout(() => {
      state.refreshTimer = null;
      if (state.open && state.gid) {
        fetchDetailData({ force: true });
      }
    }, 140);
  }

  function handleProgressEvent(payload) {
    if (!state.open || !payload || payload.gid !== state.gid || !state.status || !payload.progress) {
      return;
    }
    const p = payload.progress;
    const next = Object.assign({}, state.status);
    if (p.total_length !== undefined) next.totalLength = String(p.total_length);
    if (p.completed_length !== undefined) next.completedLength = String(p.completed_length);
    if (p.uploaded_length !== undefined) next.uploadLength = String(p.uploaded_length);
    if (p.download_speed !== undefined) next.downloadSpeed = String(p.download_speed);
    if (p.upload_speed !== undefined) next.uploadSpeed = String(p.upload_speed);
    if (p.connections !== undefined) next.connections = String(p.connections);
    if (p.num_seeders !== undefined && isBitTorrentTask(next)) {
      next.numSeeders = String(p.num_seeders);
    }
    state.status = next;
    if (state.activeTab === "overview") {
      renderOverviewTab(false);
    }
  }

  function syncFileSelectionBaseline(files, forceDraftReset) {
    const nextBase = new Set();
    for (const f of files) {
      const idx = parseInt(f && f.index, 10);
      if (!Number.isInteger(idx) || idx < 1) continue;
      if (String(f.selected) === "true") {
        nextBase.add(idx);
      }
    }
    state.baselineFiles = nextBase;
    if (forceDraftReset || !state.filesDirty) {
      state.selectedFiles = new Set(nextBase);
      state.filesDirty = false;
    }
  }

  async function fetchDetailData(opts) {
    const force = Boolean(opts && opts.force);
    if (!state.open || !state.gid) return;
    if (state.inFlight && !force) return;

    const gid = state.gid;
    const seq = ++state.fetchSeq;
    state.inFlight = true;

    const knownBT = isBitTorrentTask(state.status);
    const calls = [
      { methodName: "aria2.tellStatus", params: [gid] },
      { methodName: "aria2.getFiles", params: [gid] },
      { methodName: "aria2.getUris", params: [gid] },
      { methodName: "aria2.getServers", params: [gid] },
      { methodName: "aria2.getOption", params: [gid] },
    ];
    if (knownBT) {
      calls.push({ methodName: "aria2.getPeers", params: [gid] });
    }

    const v2Promise = hasApiV2()
      ? callApiJson("/api/v2/tasks/" + encodeURIComponent(gid), { method: "GET" }).catch(() => null)
      : Promise.resolve(null);

    try {
      const [rpcResults, v2Task] = await Promise.all([runBatchedRpc(calls), v2Promise]);
      if (seq !== state.fetchSeq || !state.open || state.gid !== gid) {
        return;
      }

      const statusRes = rpcResults[0];
      if (!statusRes || !statusRes.ok || !statusRes.value) {
        const errObj = statusRes && statusRes.error;
        const code = errObj && Number(errObj.code);
        state.loading = false;
        if (code === 3) {
          state.notFound = true;
          state.loadError = null;
        } else {
          if (code === 1) {
            clearCachedTaskData();
          }
          const normErr = normalizeRpcError(errObj, i18nKey("error.rpcGeneric"), "RPC error");
          state.loadError = makeMsgDesc(
            i18nKey("detail.loadFailed"),
            null,
            normErr,
            "Failed to load task details: " + formatErrMsg(normErr)
          );
        }
        renderAll(false);
        return;
      }

      const statusObj = statusRes.value;
      const filesRes = rpcResults[1];
      const urisRes = rpcResults[2];
      const serversRes = rpcResults[3];
      const optionsRes = rpcResults[4];
      const peersRes = knownBT ? rpcResults[5] : null;

      state.status = statusObj;
      state.notFound = false;
      state.loadError = null;
      state.loading = false;
      if (v2Task && typeof v2Task === "object") {
        state.v2Task = v2Task;
      }

      const freshFiles =
        filesRes && filesRes.ok && Array.isArray(filesRes.value)
          ? filesRes.value
          : Array.isArray(statusObj.files)
            ? statusObj.files
            : [];
      state.files = freshFiles;
      syncFileSelectionBaseline(freshFiles, false);

      if (urisRes && urisRes.ok && Array.isArray(urisRes.value)) {
        state.uris = urisRes.value;
        const currentSet = new Set(state.uris.map((u) => u && u.uri).filter(Boolean));
        for (const marked of Array.from(state.delUris)) {
          if (!currentSet.has(marked) || isRedactedPlaceholder(marked)) {
            state.delUris.delete(marked);
          }
        }
      }

      if (serversRes && serversRes.ok && Array.isArray(serversRes.value)) {
        state.servers = serversRes.value;
      }

      if (optionsRes && optionsRes.ok && optionsRes.value && typeof optionsRes.value === "object") {
        state.options = optionsRes.value;
      }

      const nowBT = isBitTorrentTask(statusObj);
      if (nowBT && peersRes && peersRes.ok && Array.isArray(peersRes.value)) {
        state.peers = peersRes.value;
      } else if (nowBT && !knownBT) {
        kakera
          .rpcCall("aria2.getPeers", [gid])
          .then((peers) => {
            if (seq === state.fetchSeq && state.open && state.gid === gid && Array.isArray(peers)) {
              state.peers = peers;
              renderTabs();
              if (state.activeTab === "peers") {
                renderPeersTab();
              }
            }
          })
          .catch(() => {});
      } else if (!nowBT) {
        state.peers = [];
        if (state.activeTab === "peers") {
          state.activeTab = "overview";
        }
      }

      renderAll(false);
    } catch (err) {
      if (seq !== state.fetchSeq || !state.open || state.gid !== gid) {
        return;
      }
      state.loading = false;
      const errCode = err && (Number(err.code) || Number(err.rpcCode));
      const errStatus = err && Number(err.status);
      if (errCode === 1 || errStatus === 401) {
        clearCachedTaskData();
      }
      state.loadError = makeMsgDesc(
        i18nKey("detail.loadFailed"),
        null,
        err,
        "Failed to load task details: " + formatErrMsg(err)
      );
      renderAll(false);
    } finally {
      if (seq === state.fetchSeq) {
        state.inFlight = false;
      }
    }
  }

  async function runQuickAction(kind) {
    if (!state.status || state.actionBusy) return;
    const gid = state.gid;
    const name = taskDisplayName(state.status);

    let deleteFiles = false;
    const checkboxOpt = deleteFilesCheckboxOpt();
    if (kind === "remove") {
      const opts = {
        titleKey: "detail.confirm.removeTitle",
        titleFallback: "Remove download?",
        messageKey: "detail.confirm.removeMessage",
        messageParams: { name: name },
        messageFallback: 'Remove "' + name + '" from the download queue?',
        confirmKey: "detail.action.remove",
        confirmFallback: "Remove",
        danger: true,
      };
      if (checkboxOpt) opts.checkbox = checkboxOpt;
      const result = unwrapConfirmResult(await confirmDialog(opts), Boolean(checkboxOpt));
      if (!result.confirmed) return;
      deleteFiles = result.checked;
    } else if (kind === "forceRemove") {
      const opts = {
        titleKey: "detail.confirm.forceRemoveTitle",
        titleFallback: "Force remove download?",
        messageKey: "detail.confirm.forceRemoveMessage",
        messageParams: { name: name },
        messageFallback: 'Immediately force-remove "' + name + '" without waiting for graceful stop?',
        confirmKey: "detail.action.forceRemove",
        confirmFallback: "Force Remove",
        danger: true,
      };
      if (checkboxOpt) opts.checkbox = checkboxOpt;
      const result = unwrapConfirmResult(await confirmDialog(opts), Boolean(checkboxOpt));
      if (!result.confirmed) return;
      deleteFiles = result.checked;
    } else if (kind === "removeResult") {
      const opts = {
        titleKey: "detail.confirm.removeResultTitle",
        titleFallback: "Delete download record?",
        messageKey: "detail.confirm.removeResultMessage",
        messageParams: { name: name },
        messageFallback: 'Permanently delete the saved record for "' + name + '"?',
        confirmKey: "detail.action.removeResult",
        confirmFallback: "Remove Result",
        danger: true,
      };
      if (checkboxOpt) opts.checkbox = checkboxOpt;
      const result = unwrapConfirmResult(await confirmDialog(opts), Boolean(checkboxOpt));
      if (!result.confirmed) return;
      deleteFiles = result.checked;
    } else if (kind === "purge") {
      const opts = {
        titleKey: "detail.confirm.purgeTitle",
        titleFallback: "Remove and purge task?",
        messageKey: "detail.confirm.purgeMessage",
        messageParams: { name: name },
        messageFallback: 'Remove "' + name + '" and permanently delete its record from storage?',
        confirmKey: "detail.action.purge",
        confirmFallback: "Purge",
        danger: true,
      };
      if (checkboxOpt) opts.checkbox = checkboxOpt;
      const result = unwrapConfirmResult(await confirmDialog(opts), Boolean(checkboxOpt));
      if (!result.confirmed) return;
      deleteFiles = result.checked;
    }

    state.actionBusy = true;
    renderHeader();

    let methodLabel = kind;
    try {
      let deletedRecord = false;
      let deleteWarnings = [];
      if (kind === "pause") {
        methodLabel = "aria2.pause";
        await kakera.rpcCall("aria2.pause", [gid]);
      } else if (kind === "forcePause") {
        methodLabel = "aria2.forcePause";
        await kakera.rpcCall("aria2.forcePause", [gid]);
      } else if (kind === "unpause") {
        methodLabel = "aria2.unpause";
        await kakera.rpcCall("aria2.unpause", [gid]);
      } else if (kind === "recheck") {
        methodLabel = "POST /api/v2/tasks/" + gid + "/recheck";
        await callApiJson("/api/v2/tasks/" + encodeURIComponent(gid) + "/recheck", {
          method: "POST",
        });
      } else if (kind === "finish") {
        methodLabel = "POST /api/v2/tasks/" + gid + "/finish";
        await callApiJson("/api/v2/tasks/" + encodeURIComponent(gid) + "/finish", {
          method: "POST",
        });
      } else if (kind === "remove") {
        if (deleteFiles) {
          methodLabel = "DELETE /api/v2/tasks/" + gid + "?delete_files=true";
          const res = await callApiJson("/api/v2/tasks/" + encodeURIComponent(gid) + "?delete_files=true", {
            method: "DELETE",
          });
          if (res && Array.isArray(res.warnings)) deleteWarnings = res.warnings.filter(Boolean).map(String);
        } else {
          methodLabel = "aria2.remove";
          await kakera.rpcCall("aria2.remove", [gid]);
        }
      } else if (kind === "forceRemove") {
        if (deleteFiles) {
          methodLabel = "DELETE /api/v2/tasks/" + gid + "?force=true&delete_files=true";
          const res = await callApiJson("/api/v2/tasks/" + encodeURIComponent(gid) + "?force=true&delete_files=true", {
            method: "DELETE",
          });
          if (res && Array.isArray(res.warnings)) deleteWarnings = res.warnings.filter(Boolean).map(String);
        } else {
          methodLabel = "aria2.forceRemove";
          await kakera.rpcCall("aria2.forceRemove", [gid]);
        }
      } else if (kind === "removeResult") {
        if (deleteFiles) {
          methodLabel = "DELETE /api/v2/tasks/" + gid + "?purge=true&delete_files=true";
          const res = await callApiJson("/api/v2/tasks/" + encodeURIComponent(gid) + "?purge=true&delete_files=true", {
            method: "DELETE",
          });
          if (res && Array.isArray(res.warnings)) deleteWarnings = res.warnings.filter(Boolean).map(String);
        } else {
          methodLabel = "aria2.removeDownloadResult";
          await kakera.rpcCall("aria2.removeDownloadResult", [gid]);
        }
        deletedRecord = true;
      } else if (kind === "purge") {
        const query = deleteFiles ? "?purge=true&delete_files=true" : "?purge=true";
        methodLabel = "DELETE /api/v2/tasks/" + gid + query;
        const res = await callApiJson("/api/v2/tasks/" + encodeURIComponent(gid) + query, {
          method: "DELETE",
        });
        if (res && Array.isArray(res.warnings)) deleteWarnings = res.warnings.filter(Boolean).map(String);
        deletedRecord = true;
      }

      if (kind === "recheck") {
        showToast("toast.recheckStarted", null, "ok", "Integrity recheck started.");
      } else if (kind === "finish") {
        showToast("toast.finishRecordingStarted", null, "ok", "Finishing live recording and saving file...");
      } else if (deleteWarnings.length > 0) {
        const joinedWarnings = deleteWarnings.join("; ");
        showToast(
          "toast.deleteFilesWarnings",
          { warnings: joinedWarnings },
          "warn",
          "Removed with warnings: " + joinedWarnings
        );
      } else {
        showToast("detail.actionSuccess", null, "ok", "Action completed.");
      }
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
      if (deletedRecord) {
        closeDrawer();
      } else {
        await fetchDetailData({ force: true });
      }
    } catch (err) {
      if (kind === "finish" && err && (err.status === 409 || err.code === "illegal_state")) {
        showError("toast.finishRecordingNotLive", null, null, "This task is not an active live recording.");
      } else {
        showError(
          "error.actionFailed",
          { method: methodLabel },
          err,
          methodLabel + " failed: " + formatErrMsg(err)
        );
      }
    } finally {
      state.actionBusy = false;
      if (state.open) {
        renderHeader();
      }
    }
  }

  function renderAll(forceBodyRebuild) {
    if (!state.open || !headerEl || !tabsEl || !bodyEl) return;
    renderHeader();
    renderTabs();
    renderActiveTab(forceBodyRebuild);
  }

  function renderHeader() {
    if (!headerEl) return;
    const task = state.status;
    const mut = computeMutability(task, state.v2Task);
    const titleText = task ? taskDisplayName(task) : state.gid;

    const metaChildren = [];
    if (state.gid) {
      const copyGidBtn = dom("button", {
        type: "button",
        className: "btn btn-ghost btn-sm",
        textContent: t("detail.copyGid", null, "Copy GID"),
        onClick: () => copyToClipboard(state.gid),
      });
      metaChildren.push(
        dom("span", { className: "detail-gid-chip" }, [
          dom("span", { textContent: state.gid }),
          copyGidBtn,
        ])
      );
    }

    if (task) {
      const status = String(task.status || "unknown");
      const statusLabel = formatStatusLabel(status);
      metaChildren.push(
        dom("span", {
          className: statusBadgeClass(status),
          textContent: statusLabel,
        })
      );

      const isExtraFineState =
        mut.fine === "verifying" ||
        mut.fine === "seeding" ||
        mut.fine === "resolving" ||
        mut.fine === "finalizing";
      const fineLabel = formatStateLabel(mut.fine);
      if (isExtraFineState && fineLabel && fineLabel !== statusLabel) {
        metaChildren.push(
          dom("span", {
            className: "detail-state-chip detail-state-" + mut.fine,
            dataset: { state: mut.fine },
            textContent: fineLabel,
          })
        );
      }

      const proto = inferProtocol(task);
      metaChildren.push(
        dom("span", {
          className: "detail-proto-chip",
          dataset: { protocol: proto },
          textContent: formatProtocolLabel(proto),
        })
      );

      const headerTax = getCurrentTaskTaxonomy();
      if (hasCategoriesCap() && headerTax.category && kakera.taxonomy) {
        metaChildren.push(kakera.taxonomy.createCategoryBadge(headerTax.category));
      }
    }

    const headerControls = dom("div", { className: "detail-header-controls" }, [
      dom("button", {
        type: "button",
        className: "btn btn-secondary btn-sm",
        textContent: t("detail.refresh", null, "Refresh"),
        title: t("detail.refreshTitle", null, "Refresh task details"),
        disabled: state.actionBusy,
        onClick: () => fetchDetailData({ force: true }),
      }),
      dom("button", {
        type: "button",
        className: "btn btn-ghost btn-sm",
        textContent: t("detail.close", null, "Close"),
        "aria-label": t("detail.closeAriaLabel", null, "Close task details"),
        onClick: () => closeDrawer(),
      }),
    ]);

    const topRow = dom("div", { className: "detail-header-top" }, [
      dom("div", { className: "detail-title-group" }, [
        dom("h2", { id: "detail-drawer-title", className: "detail-title", textContent: titleText }),
        dom("div", { className: "detail-meta-strip" }, metaChildren),
      ]),
      headerControls,
    ]);

    const actionButtons = [];
    if (task && !state.notFound) {
      const coarse = mut.coarse;
      const busyOrFinalizing = state.actionBusy || mut.isFinalizing;
      if (coarse === "active" || coarse === "waiting") {
        if (coarse === "active" && inferProtocol(task) === "hls" && hasApiV2()) {
          actionButtons.push(
            dom("button", {
              type: "button",
              className: "btn btn-primary btn-sm",
              dataset: { action: "finish" },
              textContent: t("detail.action.finishRecording", null, "Finish Recording"),
              disabled: busyOrFinalizing,
              onClick: () => runQuickAction("finish"),
            })
          );
        }
        actionButtons.push(
          dom("button", {
            type: "button",
            className: "btn btn-secondary btn-sm",
            textContent: t("detail.action.pause", null, "Pause"),
            disabled: busyOrFinalizing,
            onClick: () => runQuickAction("pause"),
          }),
          dom("button", {
            type: "button",
            className: "btn btn-secondary btn-sm",
            textContent: t("detail.action.forcePause", null, "Force Pause"),
            disabled: busyOrFinalizing,
            onClick: () => runQuickAction("forcePause"),
          }),
          dom("button", {
            type: "button",
            className: "btn btn-danger btn-sm",
            textContent: t("detail.action.remove", null, "Remove"),
            disabled: busyOrFinalizing,
            onClick: () => runQuickAction("remove"),
          }),
          dom("button", {
            type: "button",
            className: "btn btn-danger btn-sm",
            textContent: t("detail.action.forceRemove", null, "Force Remove"),
            disabled: busyOrFinalizing,
            onClick: () => runQuickAction("forceRemove"),
          })
        );
      } else if (coarse === "paused") {
        actionButtons.push(
          dom("button", {
            type: "button",
            className: "btn btn-primary btn-sm",
            textContent: t("detail.action.resume", null, "Resume"),
            disabled: state.actionBusy,
            onClick: () => runQuickAction("unpause"),
          })
        );
        if (hasApiV2() && mut.fine !== "verifying") {
          actionButtons.push(
            dom("button", {
              type: "button",
              className: "btn btn-secondary btn-sm",
              textContent: t("detail.action.recheck", null, "Recheck"),
              disabled: state.actionBusy,
              onClick: () => runQuickAction("recheck"),
            })
          );
        }
        actionButtons.push(
          dom("button", {
            type: "button",
            className: "btn btn-danger btn-sm",
            textContent: t("detail.action.remove", null, "Remove"),
            disabled: state.actionBusy,
            onClick: () => runQuickAction("remove"),
          }),
          dom("button", {
            type: "button",
            className: "btn btn-danger btn-sm",
            textContent: t("detail.action.forceRemove", null, "Force Remove"),
            disabled: state.actionBusy,
            onClick: () => runQuickAction("forceRemove"),
          })
        );
      } else {
        if (coarse === "error") {
          actionButtons.push(
            dom("button", {
              type: "button",
              className: "btn btn-primary btn-sm",
              textContent: t("detail.action.retry", null, "Retry"),
              disabled: state.actionBusy,
              onClick: () => runQuickAction("unpause"),
            })
          );
        }
        if (hasApiV2() && (coarse === "complete" || coarse === "error") && mut.fine !== "verifying") {
          actionButtons.push(
            dom("button", {
              type: "button",
              className: "btn btn-secondary btn-sm",
              textContent: t("detail.action.recheck", null, "Recheck"),
              disabled: state.actionBusy,
              onClick: () => runQuickAction("recheck"),
            })
          );
        }
        actionButtons.push(
          dom("button", {
            type: "button",
            className: "btn btn-danger btn-sm",
            textContent: t("detail.action.removeResult", null, "Remove Result"),
            disabled: state.actionBusy,
            onClick: () => runQuickAction("removeResult"),
          })
        );
      }

      if (hasApiV2()) {
        actionButtons.push(
          dom("button", {
            type: "button",
            className: "btn btn-danger btn-sm",
            textContent: t("detail.action.purge", null, "Purge"),
            disabled: busyOrFinalizing,
            onClick: () => runQuickAction("purge"),
          })
        );
      }
    }

    const actionsRow =
      actionButtons.length > 0 ? dom("div", { className: "detail-actions" }, actionButtons) : null;

    headerEl.replaceChildren(topRow);
    if (actionsRow) headerEl.appendChild(actionsRow);
  }

  function renderTabs() {
    if (!tabsEl) return;
    const isBT = isBitTorrentTask(state.status);
    const serverCount = state.servers.reduce(
      (acc, grp) => acc + (grp && Array.isArray(grp.servers) ? grp.servers.length : 0),
      0
    );

    const defs = [
      { id: "overview", label: t("detail.tab.overview", null, "Overview"), count: null, dirty: false },
      { id: "files", label: t("detail.tab.files", null, "Files"), count: state.files.length, dirty: state.filesDirty },
      {
        id: "uris",
        label: t("detail.tab.uris", null, "URIs & Hot-Swap"),
        count: state.uris.length,
        dirty: hasUnsavedUrisEdits() || hasUnsavedHotswapEdits(),
      },
      { id: "servers", label: t("detail.tab.servers", null, "Servers"), count: serverCount, dirty: false },
    ];
    if (isBT) {
      defs.push({
        id: "peers",
        label: t("detail.tab.peers", null, "Peers"),
        count: state.peers.length,
        dirty: false,
      });
    }
    defs.push(
      { id: "pieces", label: t("detail.tab.pieces", null, "Pieces"), count: null, dirty: false },
      {
        id: "options",
        label: t("detail.tab.options", null, "Options"),
        count: state.dirtyOptions.size > 0 ? state.dirtyOptions.size : null,
        dirty: hasUnsavedOptionsEdits(),
      }
    );

    const frag = document.createDocumentFragment();
    for (const def of defs) {
      const selected = state.activeTab === def.id;
      const children = [dom("span", { textContent: def.label })];
      if (def.count !== null) {
        children.push(dom("span", { className: "detail-tab-count", textContent: String(def.count) }));
      }
      if (def.dirty) {
        children.push(
          dom("span", {
            className: "detail-dirty-dot",
            title: t("detail.unsavedChanges", null, "Unsaved changes"),
          })
        );
      }
      frag.appendChild(
        dom(
          "button",
          {
            type: "button",
            role: "tab",
            className: "detail-tab" + (selected ? " detail-tab-active" : ""),
            "aria-selected": String(selected),
            dataset: { detailTab: def.id },
            onClick: () => switchTab(def.id),
          },
          children
        )
      );
    }
    tabsEl.replaceChildren(frag);
  }

  function switchTab(tabId) {
    if (!TAB_IDS.includes(tabId)) return;
    if (tabId === "peers" && !isBitTorrentTask(state.status)) {
      tabId = "overview";
    }
    if (state.activeTab === tabId) return;
    if (state.activeTab === "pieces") {
      teardownPiecesResizeObserver();
    }
    state.activeTab = tabId;
    state.piecesSig = "";
    state.optionsDomSig = "";
    renderTabs();
    renderActiveTab(true);
  }

  function syncLoadErrorBanner() {
    if (!bodyEl) return;
    const existing = bodyEl.querySelector(".detail-load-error-banner");
    if (!state.loadError) {
      if (existing) existing.remove();
      return;
    }
    const text = renderMsgDesc(state.loadError);
    if (existing) {
      const span = existing.querySelector("span");
      if (span) span.textContent = text;
      else existing.textContent = text;
      return;
    }
    const banner = dom("div", { className: "detail-error-box detail-load-error-banner", role: "alert" }, [
      dom("span", { textContent: text }),
    ]);
    bodyEl.prepend(banner);
  }

  function renderActiveTab(forceRebuild) {
    if (!bodyEl) return;

    if (state.loading && !state.status) {
      teardownPiecesResizeObserver();
      bodyEl.replaceChildren(
        dom("div", {
          className: "detail-loading",
          textContent: t("detail.loading", null, "Loading task details..."),
        })
      );
      return;
    }

    if (state.notFound) {
      teardownPiecesResizeObserver();
      bodyEl.replaceChildren(
        dom("div", {
          className: "detail-empty",
          textContent: t("detail.notFound", null, "This task is no longer available."),
        })
      );
      return;
    }

    if (state.loadError && !state.status) {
      teardownPiecesResizeObserver();
      bodyEl.replaceChildren(
        dom("div", { className: "detail-error-box detail-load-error-banner", role: "alert" }, [
          dom("span", {
            textContent: renderMsgDesc(state.loadError),
          }),
        ])
      );
      return;
    }

    if (!state.status) return;

    switch (state.activeTab) {
      case "overview":
        renderOverviewTab(forceRebuild);
        break;
      case "files":
        renderFilesTab(forceRebuild);
        break;
      case "uris":
        renderUrisTab(forceRebuild);
        break;
      case "servers":
        renderServersTab();
        break;
      case "peers":
        renderPeersTab();
        break;
      case "pieces":
        renderPiecesTab(forceRebuild);
        break;
      case "options":
        renderOptionsTab(forceRebuild);
        break;
      default:
        renderOverviewTab();
        break;
    }

    syncLoadErrorBanner();
  }

  async function handleDetailCategoryChange(nextCategory) {
    if (!state.open || !state.gid || state.taxonomySaving || !kakera || !kakera.taxonomy) return;
    const gid = state.gid;
    state.taxonomySaving = true;
    state.taxonomyError = null;
    renderOverviewTab(true);

    try {
      const updated = await kakera.taxonomy.setTaskCategory(gid, nextCategory);
      if (state.open && state.gid === gid && updated) {
        state.v2Task = updated;
      }
      if (nextCategory) {
        showToast(
          "detail.taxonomy.categoryUpdated",
          { name: nextCategory },
          "ok",
          'Task category updated to "' + nextCategory + '".'
        );
      } else {
        showToast("detail.taxonomy.categoryCleared", null, "ok", "Task category cleared.");
      }
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
      if (state.open && state.gid === gid) {
        await fetchDetailData({ force: true });
      }
    } catch (err) {
      state.taxonomyError = makeMsgDesc(
        i18nKey("detail.taxonomy.categoryFailed"),
        null,
        err,
        "Failed to update category: " + formatErrMsg(err)
      );
      showError("detail.taxonomy.categoryFailed", null, err, "Failed to update category: " + formatErrMsg(err));
    } finally {
      state.taxonomySaving = false;
      if (state.open && state.gid === gid) {
        renderHeader();
        if (state.activeTab === "overview") {
          renderOverviewTab(true);
        }
      }
    }
  }

  async function handleDetailAddTags(rawInput) {
    if (!state.open || !state.gid || state.taxonomySaving || !kakera || !kakera.taxonomy) return;
    const parsed = kakera.taxonomy.parseTagInput(rawInput);
    if (!parsed.ok) {
      state.taxonomyError = makeMsgDesc(parsed.errorKey, parsed.errorParams, null, parsed.fallback);
      renderOverviewTab(true);
      return;
    }
    if (parsed.tags.length === 0) {
      return;
    }
    const gid = state.gid;
    state.taxonomySaving = true;
    state.taxonomyError = null;
    renderOverviewTab(true);

    try {
      const updated = await kakera.taxonomy.addTaskTags(gid, parsed.tags);
      if (state.open && state.gid === gid) {
        if (updated) state.v2Task = updated;
        state.tagInputDraft = "";
      }
      showToast("detail.taxonomy.tagsAdded", null, "ok", "Tags updated.");
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
      if (state.open && state.gid === gid) {
        await fetchDetailData({ force: true });
      }
    } catch (err) {
      state.taxonomyError = makeMsgDesc(
        i18nKey("detail.taxonomy.tagsFailed"),
        null,
        err,
        "Failed to update tags: " + formatErrMsg(err)
      );
      showError("detail.taxonomy.tagsFailed", null, err, "Failed to update tags: " + formatErrMsg(err));
    } finally {
      state.taxonomySaving = false;
      if (state.open && state.gid === gid && state.activeTab === "overview") {
        renderOverviewTab(true);
      }
    }
  }

  async function handleDetailRemoveTag(tagName) {
    if (!state.open || !state.gid || !tagName || state.taxonomySaving || !kakera || !kakera.taxonomy) return;
    const gid = state.gid;
    state.taxonomySaving = true;
    state.taxonomyError = null;
    renderOverviewTab(true);

    try {
      const updated = await kakera.taxonomy.removeTaskTag(gid, tagName);
      if (state.open && state.gid === gid && updated) {
        state.v2Task = updated;
      }
      showToast(
        "detail.taxonomy.tagRemoved",
        { name: tagName },
        "ok",
        'Removed tag "' + tagName + '".'
      );
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
      if (state.open && state.gid === gid) {
        await fetchDetailData({ force: true });
      }
    } catch (err) {
      state.taxonomyError = makeMsgDesc(
        i18nKey("detail.taxonomy.tagsFailed"),
        null,
        err,
        "Failed to update tags: " + formatErrMsg(err)
      );
      showError("detail.taxonomy.tagsFailed", null, err, "Failed to update tags: " + formatErrMsg(err));
    } finally {
      state.taxonomySaving = false;
      if (state.open && state.gid === gid && state.activeTab === "overview") {
        renderOverviewTab(true);
      }
    }
  }

  function populateDetailTagSuggestions(wrapEl, currentTags, filterText, disabled) {
    if (!wrapEl || !kakera || !kakera.taxonomy) return;
    const currentSet = new Set(currentTags);
    const needle = String(filterText || "").trim().toLowerCase();
    const candidates = kakera.taxonomy.getTags().filter((item) => {
      if (!item || !item.name) return false;
      const name = String(item.name);
      if (currentSet.has(name)) return false;
      if (needle && !name.toLowerCase().includes(needle)) return false;
      return true;
    });
    if (candidates.length === 0) {
      wrapEl.classList.add("hidden");
      wrapEl.replaceChildren();
      return;
    }
    const labelEl = dom("span", {
      className: "detail-card-sub",
      textContent: t("detail.taxonomy.suggestionsLabel", null, "Suggestions:"),
    });
    const chips = candidates.slice(0, 16).map((item) =>
      kakera.taxonomy.createTagChip(String(item.name), {
        disabled: disabled,
        onClick: () => handleDetailAddTags(String(item.name)),
      })
    );
    wrapEl.replaceChildren(labelEl, dom("div", { className: "chip-group" }, chips));
    wrapEl.classList.remove("hidden");
  }

  function buildOverviewTaxonomyCard(mut) {
    const catsEnabled = hasCategoriesCap();
    const tagsEnabled = hasTagsCap();
    if (!catsEnabled && !tagsEnabled) return null;

    const tax = getCurrentTaskTaxonomy();
    const locked = state.taxonomySaving || mut.isFinalizing;
    const cardChildren = [
      dom("h3", {
        className: "detail-card-title",
        textContent: t("detail.taxonomy.title", null, "Category & Tags"),
      }),
    ];

    if (mut.isFinalizing) {
      cardChildren.push(
        dom("div", {
          className: "detail-notice detail-notice-warn",
          textContent: t("detail.taxonomy.lockedFinalizing", null, "Category and tags cannot be modified while finalizing."),
        })
      );
    }

    if (catsEnabled && kakera.taxonomy) {
      const categories = kakera.taxonomy.getCategories();
      const catOptions = [
        dom("option", {
          value: "",
          textContent: t("taxonomy.uncategorized", null, "Uncategorized"),
        }),
      ];
      const seen = new Set();
      for (const cat of categories) {
        if (!cat || !cat.name) continue;
        const name = String(cat.name);
        seen.add(name);
        catOptions.push(dom("option", { value: name, textContent: name }));
      }
      if (tax.category && !seen.has(tax.category)) {
        catOptions.push(dom("option", { value: tax.category, textContent: tax.category }));
      }
      const catSelect = dom(
        "select",
        {
          id: "detail-category-select",
          className: "select-control detail-category-select",
          disabled: locked,
          onChange: (evt) => handleDetailCategoryChange(evt.target.value || ""),
        },
        catOptions
      );
      catSelect.value = tax.category || "";

      const catFieldChildren = [
        dom("label", {
          for: "detail-category-select",
          textContent: t("detail.taxonomy.categoryLabel", null, "Category"),
        }),
        catSelect,
      ];

      if (tax.category) {
        const catObj = kakera.taxonomy.getCategory(tax.category);
        if (catObj) {
          const summaryParts = kakera.taxonomy.formatCategorySummary(catObj);
          if (summaryParts.length > 0) {
            catFieldChildren.push(
              dom("div", {
                className: "detail-taxonomy-preview",
                textContent: summaryParts.join("  •  "),
              })
            );
          }
        }
      }

      cardChildren.push(dom("div", { className: "detail-field" }, catFieldChildren));
    }

    if (tagsEnabled && kakera.taxonomy) {
      const tagChipsNodes =
        tax.tags.length > 0
          ? tax.tags.map((tg) =>
              kakera.taxonomy.createTagChip(tg, {
                disabled: locked,
                onRemove: () => handleDetailRemoveTag(tg),
              })
            )
          : [
              dom("span", {
                className: "detail-card-sub",
                textContent: t("detail.taxonomy.noTags", null, "No tags assigned."),
              }),
            ];

      const suggestionsWrap = dom("div", { className: "detail-tag-suggestions hidden" });
      populateDetailTagSuggestions(suggestionsWrap, tax.tags, state.tagInputDraft, locked);

      const tagInput = dom("input", {
        id: "detail-tag-input",
        type: "text",
        className: "detail-tag-input",
        value: state.tagInputDraft,
        placeholder: t("detail.taxonomy.addTagPlaceholder", null, "Add tag (press Enter)..."),
        disabled: locked,
        onInput: (evt) => {
          state.tagInputDraft = evt.target.value;
          if (state.taxonomyError) {
            state.taxonomyError = null;
          }
          populateDetailTagSuggestions(suggestionsWrap, tax.tags, state.tagInputDraft, locked);
        },
        onKeydown: (evt) => {
          if (evt.key === "Enter") {
            evt.preventDefault();
            handleDetailAddTags(state.tagInputDraft);
          }
        },
      });

      const addTagBtn = dom("button", {
        type: "button",
        className: "btn btn-secondary btn-sm",
        textContent: t("detail.taxonomy.addTagBtn", null, "Add"),
        disabled: locked,
        onClick: () => handleDetailAddTags(state.tagInputDraft),
      });

      cardChildren.push(
        dom("div", { className: "detail-field" }, [
          dom("label", {
            for: "detail-tag-input",
            textContent: t("detail.taxonomy.tagsLabel", null, "Tags"),
          }),
          dom("div", { className: "chip-group detail-tags-list" }, tagChipsNodes),
          dom("div", { className: "detail-tag-add-row" }, [tagInput, addTagBtn]),
          suggestionsWrap,
        ])
      );
    }

    if (state.taxonomyError) {
      cardChildren.push(
        dom("div", {
          className: "detail-inline-error",
          role: "alert",
          textContent: renderMsgDesc(state.taxonomyError),
        })
      );
    }

    return dom(
      "section",
      {
        className: "detail-card detail-taxonomy-card",
        dataset: { taxonomyEditor: "true" },
      },
      cardChildren
    );
  }

  function makeKv(label, value, opts) {
    const cls = "detail-kv" + (opts && opts.wide ? " detail-kv-wide" : "");
    const valEl =
      value instanceof Node
        ? value
        : dom("div", {
            className: "detail-kv-value" + (opts && opts.mono ? " detail-mono" : ""),
            textContent: String(value),
          });
    return dom("div", { className: cls }, [
      dom("span", { className: "detail-kv-label", textContent: label }),
      valEl,
    ]);
  }

  function renderOverviewTab(forceRebuild) {
    const existingTaxCard = bodyEl ? bodyEl.querySelector('[data-taxonomy-editor="true"]') : null;
    if (!forceRebuild && existingTaxCard && isFocusInside(existingTaxCard)) {
      return;
    }

    const task = state.status;
    const mut = computeMutability(task, state.v2Task);
    const total = parseNum(task.totalLength);
    const completed = parseNum(task.completedLength);
    const uploaded = parseNum(task.uploadLength);
    const dlSpeed = parseNum(task.downloadSpeed);
    const ulSpeed = parseNum(task.uploadSpeed);
    const conns = parseNum(task.connections);
    const pieceLen = parseNum(task.pieceLength);
    const numPieces = parseNum(task.numPieces);
    const pct = total > 0 ? Math.min(100, (completed / total) * 100) : mut.coarse === "complete" ? 100 : 0;

    const frag = document.createDocumentFragment();

    const errCode = task.errorCode ? String(task.errorCode) : "";
    const errMsg = task.errorMessage ? String(task.errorMessage) : "";
    if (errMsg || (errCode && errCode !== "0")) {
      const errHeading =
        errCode && errCode !== "0"
          ? t("detail.overview.errorTitleWithCode", { code: errCode }, "Task Error (Code " + errCode + ")")
          : t("detail.overview.errorTitle", null, "Task Error");
      frag.appendChild(
        dom("div", { className: "detail-error-box", role: "alert" }, [
          dom("span", { className: "detail-error-title", textContent: errHeading }),
          errMsg ? dom("span", { textContent: errMsg }) : null,
        ])
      );
    }

    const fillCls =
      "detail-progress-fill" +
      (mut.coarse === "complete"
        ? " detail-fill-complete"
        : mut.coarse === "error"
          ? " detail-fill-error"
          : "");
    const fillEl = dom("div", { className: fillCls });
    fillEl.style.width = pct.toFixed(1) + "%";

    const progressChildren = [
      dom("div", { className: "detail-progress-head" }, [
        dom("span", {
          className: "detail-card-title",
          textContent: t("detail.overview.progress", null, "Transfer Progress"),
        }),
        dom("span", { className: "detail-progress-pct", textContent: pct.toFixed(1) + "%" }),
      ]),
      dom("div", { className: "detail-progress-bar" }, [fillEl]),
      dom("div", { className: "detail-progress-head" }, [
        dom("span", {
          textContent: formatBytes(completed) + " / " + (total > 0 ? formatBytes(total) : "?"),
        }),
        dom("span", {
          textContent:
            formatSpeed(dlSpeed) +
            (ulSpeed > 0 ? "  ↑ " + formatSpeed(ulSpeed) : "") +
            "  •  " +
            formatETA(total, completed, dlSpeed),
        }),
      ]),
    ];

    const verifiedVal = getVerifiedLengthValue(task);
    if (verifiedVal !== null) {
      const verified = verifiedVal;
      const vPct = total > 0 ? Math.min(100, (verified / total) * 100) : 0;
      const vFill = dom("div", { className: "detail-verify-fill" });
      vFill.style.width = vPct.toFixed(1) + "%";
      progressChildren.push(
        dom("div", { className: "detail-verify-box", dataset: { verifying: "true" } }, [
          dom("div", { className: "detail-progress-head" }, [
            dom("strong", { textContent: t("detail.overview.verifying", null, "Verifying Integrity") }),
            dom("span", {
              textContent:
                formatBytes(verified) +
                " / " +
                (total > 0 ? formatBytes(total) : "?") +
                " (" +
                vPct.toFixed(1) +
                "%)",
            }),
          ]),
          dom("div", { className: "detail-progress-bar" }, [vFill]),
        ])
      );
    }

    frag.appendChild(dom("section", { className: "detail-card" }, progressChildren));

    const taxonomyCard = buildOverviewTaxonomyCard(mut);
    if (taxonomyCard) {
      frag.appendChild(taxonomyCard);
    }

    const piecesVal =
      numPieces > 0 || pieceLen > 0
        ? t(
            "detail.overview.piecesValue",
            { count: numPieces, size: formatBytes(pieceLen) },
            numPieces + " × " + formatBytes(pieceLen)
          )
        : "--";

    const kvItems = [
      makeKv(
        t("detail.overview.completedTotal", null, "Downloaded / Total"),
        formatBytes(completed) + " / " + (total > 0 ? formatBytes(total) : "?")
      ),
      makeKv(t("detail.overview.uploaded", null, "Uploaded"), formatBytes(uploaded)),
      makeKv(t("detail.overview.downloadSpeed", null, "Download Speed"), formatSpeed(dlSpeed)),
      makeKv(t("detail.overview.uploadSpeed", null, "Upload Speed"), formatSpeed(ulSpeed)),
      makeKv(t("detail.overview.connections", null, "Connections"), String(conns)),
      makeKv(t("detail.overview.eta", null, "Estimated Time"), formatETA(total, completed, dlSpeed)),
      makeKv(t("detail.overview.protocol", null, "Protocol"), formatProtocolLabel(inferProtocol(task))),
      makeKv(t("detail.overview.exactState", null, "Engine State"), formatStateLabel(mut.fine)),
      makeKv(t("detail.overview.pieces", null, "Pieces"), piecesVal),
      makeKv(t("detail.overview.dir", null, "Target Directory"), task.dir || "--", { wide: true, mono: true }),
    ];

    frag.appendChild(
      dom("section", { className: "detail-card" }, [
        dom("h3", {
          className: "detail-card-title",
          textContent: t("detail.overview.details", null, "Task Information"),
        }),
        dom("div", { className: "detail-kv-grid" }, kvItems),
      ])
    );

    if (state.v2Task && (state.v2Task.created_at || state.v2Task.updated_at || state.v2Task.completed_at)) {
      frag.appendChild(
        dom("section", { className: "detail-card" }, [
          dom("h3", {
            className: "detail-card-title",
            textContent: t("detail.overview.timestamps", null, "Timestamps"),
          }),
          dom("div", { className: "detail-kv-grid" }, [
            makeKv(t("detail.overview.createdAt", null, "Created"), formatTimestamp(state.v2Task.created_at)),
            makeKv(t("detail.overview.updatedAt", null, "Last Updated"), formatTimestamp(state.v2Task.updated_at)),
            makeKv(
              t("detail.overview.completedAt", null, "Completed"),
              state.v2Task.completed_at ? formatTimestamp(state.v2Task.completed_at) : "--"
            ),
          ]),
        ])
      );
    }

    if (isBitTorrentTask(task)) {
      const bt = task.bittorrent || {};
      const infoHash = task.infoHash || (state.v2Task && state.v2Task.info_hash) || "";
      const modeRaw = bt.mode ? String(bt.mode).toLowerCase() : "";
      const modeText =
        modeRaw === "single"
          ? t("detail.overview.btModeSingle", null, "Single file")
          : modeRaw === "multi"
            ? t("detail.overview.btModeMulti", null, "Multi-file")
            : modeRaw || "--";
      const isSeeder = String(task.seeder) === "true";
      const seedersCount = parseNum(task.numSeeders);
      const ratio = completed > 0 ? (uploaded / completed).toFixed(2) : "0.00";
      const creationDateRaw = Number(bt.creationDate);
      const creationDateText =
        Number.isFinite(creationDateRaw) && creationDateRaw > 0
          ? formatTimestamp(new Date(creationDateRaw * 1000))
          : "--";

      const infoHashNode = infoHash
        ? dom("div", { className: "detail-inline-copy" }, [
            dom("span", { className: "detail-kv-value detail-mono", textContent: infoHash }),
            dom("button", {
              type: "button",
              className: "btn btn-secondary btn-sm",
              textContent: t("detail.copyInfoHash", null, "Copy"),
              onClick: () => copyToClipboard(infoHash),
            }),
          ])
        : dom("div", { className: "detail-kv-value", textContent: "--" });

      const btKv = [
        makeKv(t("detail.overview.infoHash", null, "InfoHash"), infoHashNode, { wide: true }),
        makeKv(t("detail.overview.btMode", null, "Mode"), modeText),
        makeKv(
          t("detail.overview.seeder", null, "Seeding"),
          isSeeder ? t("detail.overview.yes", null, "Yes") : t("detail.overview.no", null, "No")
        ),
        makeKv(t("detail.overview.seeders", null, "Seeders"), String(seedersCount)),
        makeKv(t("detail.overview.shareRatio", null, "Share Ratio"), ratio),
        makeKv(t("detail.overview.creationDate", null, "Creation Date"), creationDateText),
      ];
      if (bt.comment) {
        btKv.push(makeKv(t("detail.overview.comment", null, "Comment"), String(bt.comment), { wide: true }));
      }

      const trackerItems = [];
      const announceList = Array.isArray(bt.announceList) ? bt.announceList : [];
      announceList.forEach((tier, tierIdx) => {
        if (!Array.isArray(tier)) return;
        for (const tracker of tier) {
          if (!tracker) continue;
          const tierTag = t("detail.overview.tierPrefix", { tier: tierIdx + 1 }, "T" + (tierIdx + 1));
          trackerItems.push(
            dom("li", {
              className: "detail-tracker-item",
              textContent: "[" + tierTag + "] " + String(tracker),
            })
          );
        }
      });

      const btCardChildren = [
        dom("h3", {
          className: "detail-card-title",
          textContent: t("detail.overview.btTitle", null, "BitTorrent Metadata"),
        }),
        dom("div", { className: "detail-kv-grid" }, btKv),
        dom("div", { className: "detail-field" }, [
          dom("label", {
            textContent: t(
              "detail.overview.trackers",
              { count: trackerItems.length },
              "Trackers (" + trackerItems.length + ")"
            ),
          }),
          trackerItems.length > 0
            ? dom("ul", { className: "detail-tracker-list" }, trackerItems)
            : dom("div", {
                className: "detail-card-sub",
                textContent: t("detail.overview.noTrackers", null, "No trackers listed."),
              }),
        ]),
      ];

      frag.appendChild(dom("section", { className: "detail-card", dataset: { btMeta: "true" } }, btCardChildren));
    }

    bodyEl.replaceChildren(frag);
  }

  function updateFilesDirtyFlag() {
    state.filesDirty = !setsEqual(state.selectedFiles, state.baselineFiles);
    state.filesError = null;
  }

  async function applyFileSelection() {
    const expr = compressFileSelection(Array.from(state.selectedFiles));
    if (!expr) {
      state.filesError = makeMsgDesc(
        i18nKey("detail.files.noneSelectedError"),
        null,
        null,
        "Select at least one file before applying."
      );
      renderFilesTab(true);
      return;
    }

    state.filesSaving = true;
    state.filesError = null;
    renderFilesTab(true);

    try {
      await kakera.rpcCall("aria2.changeOption", [state.gid, { "select-file": expr }]);
      state.filesDirty = false;
      state.baselineFiles = new Set(state.selectedFiles);
      showToast("detail.files.saved", { expr: expr }, "ok", "File selection updated (" + expr + ").");
      await fetchDetailData({ force: true });
    } catch (err) {
      const msg = formatErrMsg(err);
      state.filesError = makeMsgDesc(
        i18nKey("detail.files.saveFailed"),
        null,
        err,
        "Failed to update file selection: " + msg
      );
      showError(
        "detail.files.saveFailed",
        null,
        err,
        "Failed to update file selection: " + msg
      );
    } finally {
      state.filesSaving = false;
      if (state.open && state.activeTab === "files") {
        renderFilesTab(true);
      }
      renderTabs();
    }
  }

  function normalizeFilePriorityValue(raw) {
    const n = parseInt(raw, 10);
    if (!Number.isFinite(n)) return 0;
    if (n < -1) return -1;
    if (n > 2) return 2;
    return n;
  }

  function filePriorityOptions() {
    return [
      { value: -1, label: t("detail.files.priorityLow", null, "Low") },
      { value: 0, label: t("detail.files.priorityNormal", null, "Normal") },
      { value: 1, label: t("detail.files.priorityHigh", null, "High") },
      { value: 2, label: t("detail.files.priorityHighest", null, "Highest") },
    ];
  }

  function filePriorityLabel(prio, opts) {
    for (const opt of opts) {
      if (opt.value === prio) return opt.label;
    }
    return opts[1].label;
  }

  async function updateFilePriority(gid, fileIndex, nextPriority, prevPriority, selectEl, canEdit) {
    const busyKey = gid + ":" + fileIndex;
    state.priorityBusy.add(busyKey);
    if (selectEl) selectEl.disabled = true;
    try {
      const updated = await callApiJson(
        "/api/v2/tasks/" + encodeURIComponent(gid) + "/files",
        {
          method: "PATCH",
          body: { files: [{ index: fileIndex, priority: nextPriority }] },
        }
      );
      state.priorityBusy.delete(busyKey);
      if (state.open && state.gid === gid && updated) {
        state.v2Task = updated;
      }
      showToast("detail.files.prioritySaved", null, "ok", "File priority updated.");
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
      if (state.open && state.gid === gid) {
        await fetchDetailData({ force: true });
      }
    } catch (err) {
      if (selectEl) selectEl.value = String(prevPriority);
      showError(
        "detail.files.prioritySaveFailed",
        null,
        err,
        "Failed to update file priority: " + formatErrMsg(err)
      );
    } finally {
      state.priorityBusy.delete(busyKey);
      if (selectEl && selectEl.isConnected) {
        selectEl.disabled = !canEdit || state.filesSaving;
      } else if (state.open && state.gid === gid && state.activeTab === "files") {
        renderFilesTab(true);
      }
    }
  }

  function renderFilesTab(forceRebuild) {
    if (!forceRebuild && state.filesDirty && isFocusInside(bodyEl)) {
      return;
    }

    const files = state.files;
    const mut = computeMutability(state.status, state.v2Task);
    const editable = mut.canEditSelectFile && files.length > 0;
    const showPriority = isBitTorrentTask(state.status) && hasApiV2();
    const prioOptions = showPriority ? filePriorityOptions() : [];
    const v2PriorityByIndex = new Map();
    if (showPriority && state.v2Task && Array.isArray(state.v2Task.files)) {
      for (const vf of state.v2Task.files) {
        const vIdx = parseInt(vf.index, 10);
        if (Number.isInteger(vIdx) && vIdx >= 1) {
          v2PriorityByIndex.set(vIdx, normalizeFilePriorityValue(vf.priority));
        }
      }
    }

    if (!files || files.length === 0) {
      bodyEl.replaceChildren(
        dom("div", {
          className: "detail-empty",
          textContent: t("detail.files.empty", null, "No file metadata available for this task yet."),
        })
      );
      return;
    }

    let selectedBytes = 0;
    let totalBytes = 0;
    const allIndices = [];
    for (const f of files) {
      const idx = parseInt(f.index, 10);
      const len = parseNum(f.length);
      totalBytes += len;
      if (Number.isInteger(idx) && idx >= 1) {
        allIndices.push(idx);
        if (state.selectedFiles.has(idx)) {
          selectedBytes += len;
        }
      }
    }

    const expr = compressFileSelection(Array.from(state.selectedFiles));
    const frag = document.createDocumentFragment();

    if (!mut.canEditSelectFile) {
      const stateLabel = formatStateLabel(mut.fine);
      frag.appendChild(
        dom("div", {
          className: "detail-notice detail-notice-warn",
          textContent: t(
            "detail.files.disabledReason",
            { state: stateLabel },
            'File selection cannot be changed while the task is in "' + stateLabel + '" state.'
          ),
        })
      );
    }

    const summaryEl = dom("div", { className: "file-summary" }, [
      dom("span", {
        textContent: t(
          "detail.files.summary",
          {
            selected: state.selectedFiles.size,
            total: files.length,
            selectedSize: formatBytes(selectedBytes),
            totalSize: formatBytes(totalBytes),
          },
          state.selectedFiles.size +
            " / " +
            files.length +
            " files selected (" +
            formatBytes(selectedBytes) +
            " / " +
            formatBytes(totalBytes) +
            ")"
        ),
      }),
      expr
        ? dom("span", {
            className: "file-expr-chip",
            title: expr,
            textContent: t("detail.files.exprPreview", { expr: expr }, "select-file: " + expr),
          })
        : null,
    ]);

    const actions = [
      dom("button", {
        type: "button",
        className: "btn btn-secondary btn-sm",
        textContent: t("detail.files.selectAll", null, "Select All"),
        disabled: !editable || state.filesSaving,
        onClick: () => {
          state.selectedFiles = new Set(allIndices);
          updateFilesDirtyFlag();
          renderTabs();
          renderFilesTab(true);
        },
      }),
      dom("button", {
        type: "button",
        className: "btn btn-secondary btn-sm",
        textContent: t("detail.files.selectNone", null, "Select None"),
        disabled: !editable || state.filesSaving,
        onClick: () => {
          state.selectedFiles = new Set();
          updateFilesDirtyFlag();
          renderTabs();
          renderFilesTab(true);
        },
      }),
      dom("button", {
        type: "button",
        className: "btn btn-secondary btn-sm",
        textContent: t("detail.files.invert", null, "Invert"),
        disabled: !editable || state.filesSaving,
        onClick: () => {
          const inverted = new Set();
          for (const idx of allIndices) {
            if (!state.selectedFiles.has(idx)) inverted.add(idx);
          }
          state.selectedFiles = inverted;
          updateFilesDirtyFlag();
          renderTabs();
          renderFilesTab(true);
        },
      }),
    ];

    if (state.filesDirty) {
      actions.push(
        dom("button", {
          type: "button",
          className: "btn btn-ghost btn-sm",
          textContent: t("detail.files.reset", null, "Reset"),
          disabled: state.filesSaving,
          onClick: () => {
            state.selectedFiles = new Set(state.baselineFiles);
            updateFilesDirtyFlag();
            renderTabs();
            renderFilesTab(true);
          },
        })
      );
    }

    actions.push(
      dom("button", {
        type: "button",
        className: "btn btn-primary btn-sm",
        textContent: t("detail.files.apply", null, "Apply File Selection"),
        disabled: !editable || !state.filesDirty || state.selectedFiles.size === 0 || state.filesSaving,
        onClick: () => applyFileSelection(),
      })
    );

    const cardChildren = [
      dom("div", { className: "file-toolbar" }, [
        summaryEl,
        dom("div", { className: "file-toolbar-actions" }, actions),
      ]),
    ];

    if (editable && state.selectedFiles.size === 0) {
      cardChildren.push(
        dom("div", {
          className: "detail-inline-error",
          textContent: t("detail.files.noneSelectedError", null, "Select at least one file before applying."),
        })
      );
    } else if (state.filesError) {
      cardChildren.push(dom("div", { className: "detail-inline-error", textContent: renderMsgDesc(state.filesError) }));
    }

    const tbody = dom("tbody");
    for (const f of files) {
      const idx = parseInt(f.index, 10);
      const checked = Number.isInteger(idx) && state.selectedFiles.has(idx);
      const len = parseNum(f.length);
      const done = parseNum(f.completedLength);
      const pct = len > 0 ? Math.min(100, (done / len) * 100) : done > 0 ? 100 : 0;

      const cb = dom("input", {
        type: "checkbox",
        checked: checked,
        disabled: !editable || state.filesSaving,
        "aria-label": String(f.path || f.index || ""),
        onChange: () => {
          if (!Number.isInteger(idx) || idx < 1) return;
          if (cb.checked) state.selectedFiles.add(idx);
          else state.selectedFiles.delete(idx);
          updateFilesDirtyFlag();
          renderTabs();
          renderFilesTab(true);
        },
      });

      const fill = dom("div", {
        className: "file-progress-fill" + (pct >= 100 ? " file-progress-done" : ""),
      });
      fill.style.width = pct.toFixed(1) + "%";

      const rowCells = [
        dom("td", null, [cb]),
        dom("td", { className: "detail-num", textContent: String(f.index || "") }),
        dom("td", {
          className: "file-path detail-mono",
          title: String(f.path || ""),
          textContent: String(f.path || "--"),
        }),
        dom("td", null, [
          dom("div", { className: "file-progress-cell" }, [
            dom("div", { className: "file-progress-track" }, [fill]),
            dom("span", { className: "file-progress-text", textContent: pct.toFixed(1) + "%" }),
          ]),
        ]),
        dom("td", {
          className: "detail-num",
          textContent: formatBytes(done) + " / " + (len > 0 ? formatBytes(len) : "?"),
        }),
      ];

      if (showPriority) {
        const curPrio = v2PriorityByIndex.has(idx) ? v2PriorityByIndex.get(idx) : 0;
        const canEditPrio = editable && checked && Number.isInteger(idx) && idx >= 1;
        const busyKey = state.gid + ":" + idx;
        if (canEditPrio) {
          const selEl = dom(
            "select",
            {
              className: "file-priority-select",
              disabled: state.filesSaving || state.priorityBusy.has(busyKey),
              "aria-label": t(
                "detail.files.priorityAria",
                { path: String(f.path || idx) },
                "Priority for " + String(f.path || idx)
              ),
              onChange: () => {
                const nextPrio = normalizeFilePriorityValue(selEl.value);
                if (nextPrio === curPrio) return;
                updateFilePriority(state.gid, idx, nextPrio, curPrio, selEl, canEditPrio);
              },
            },
            prioOptions.map((opt) =>
              dom("option", { value: String(opt.value), textContent: opt.label })
            )
          );
          selEl.value = String(curPrio);
          rowCells.push(dom("td", null, [selEl]));
        } else {
          rowCells.push(
            dom("td", {
              className: "detail-muted",
              textContent: checked ? filePriorityLabel(curPrio, prioOptions) : "--",
            })
          );
        }
      }

      tbody.appendChild(
        dom("tr", { className: checked ? "" : "file-row-unselected" }, rowCells)
      );
    }

    const headerCells = [
      dom("th", { textContent: t("detail.files.colSelect", null, "Select") }),
      dom("th", { textContent: t("detail.files.colIndex", null, "#") }),
      dom("th", { textContent: t("detail.files.colPath", null, "Path") }),
      dom("th", { textContent: t("detail.files.colProgress", null, "Progress") }),
      dom("th", { textContent: t("detail.files.colSize", null, "Size") }),
    ];
    if (showPriority) {
      headerCells.push(dom("th", { textContent: t("detail.files.colPriority", null, "Priority") }));
    }

    const tableWrap = dom("div", { className: "detail-table-wrap" }, [
      dom("table", { className: "detail-table" }, [
        dom("thead", null, [dom("tr", null, headerCells)]),
        tbody,
      ]),
    ]);

    cardChildren.push(tableWrap);
    frag.appendChild(dom("section", { className: "detail-card" }, cardChildren));
    bodyEl.replaceChildren(frag);
  }

  async function submitChangeUri(evt) {
    evt.preventDefault();
    const mut = computeMutability(state.status, state.v2Task);
    if (!mut.canEditUris || state.uriSaving) return;

    const fileIndex = parseInt(state.uriFileIndex, 10) || 1;
    const delUris = Array.from(state.delUris).filter((u) => !isRedactedPlaceholder(u));
    const addUris = state.uriAddText
      .split(/\r?\n/)
      .map((s) => s.trim())
      .filter(Boolean);

    if (delUris.length === 0 && addUris.length === 0) {
      state.uriError = makeMsgDesc(
        i18nKey("detail.uris.nothingToChange"),
        null,
        null,
        "Select at least one URI to remove or enter at least one URI to add."
      );
      renderUrisTab(true);
      return;
    }

    const isBT = isBitTorrentTask(state.status);
    if (!isBT) {
      const currentCount = state.uris.length;
      const remaining = currentCount - delUris.length + addUris.length;
      if (remaining < 1) {
        state.uriError = makeMsgDesc(
          i18nKey("detail.uris.lastUriGuard"),
          null,
          null,
          "Non-BitTorrent tasks must keep at least one URI."
        );
        renderUrisTab(true);
        return;
      }
    }

    let position = null;
    const posRaw = state.uriPosition.trim();
    if (posRaw !== "") {
      if (!/^\d+$/.test(posRaw)) {
        state.uriError = makeMsgDesc(
          i18nKey("detail.uris.invalidPosition"),
          null,
          null,
          "Insert position must be a non-negative integer."
        );
        renderUrisTab(true);
        return;
      }
      position = parseInt(posRaw, 10);
    }

    state.uriSaving = true;
    state.uriError = null;
    renderUrisTab(true);

    try {
      const params =
        position !== null
          ? [state.gid, fileIndex, delUris, addUris, position]
          : [state.gid, fileIndex, delUris, addUris];
      const res = await kakera.rpcCall("aria2.changeUri", params);
      const deleted = Array.isArray(res) ? Number(res[0] || 0) : delUris.length;
      const added = Array.isArray(res) ? Number(res[1] || 0) : addUris.length;

      state.delUris.clear();
      state.uriAddText = "";
      state.uriPosition = "";
      showToast(
        "detail.uris.changeSuccess",
        { deleted: deleted, added: added },
        "ok",
        "URIs updated (" + deleted + " removed, " + added + " added)."
      );
      await fetchDetailData({ force: true });
    } catch (err) {
      const msg = formatErrMsg(err);
      state.uriError = makeMsgDesc(
        i18nKey("detail.uris.changeFailed"),
        null,
        err,
        "Failed to update URIs: " + msg
      );
      showError("detail.uris.changeFailed", null, err, "Failed to update URIs: " + msg);
    } finally {
      state.uriSaving = false;
      renderTabs();
      if (state.open && state.activeTab === "uris") {
        renderUrisTab(true);
      }
    }
  }

  async function submitHotSwap(evt) {
    evt.preventDefault();
    const mut = computeMutability(state.status, state.v2Task);
    if (!hasHotswapCapability() || !mut.canEditUris || state.hotswapSaving) return;

    const uris = state.hotswapUrisText
      .split(/\r?\n/)
      .map((s) => s.trim())
      .filter(Boolean);
    const headers = state.hotswapHeadersText
      .split(/\r?\n/)
      .map((s) => s.trim())
      .filter(Boolean);

    if (uris.length === 0 && headers.length === 0) {
      state.hotswapError = makeMsgDesc(
        i18nKey("detail.hotswap.emptyInput"),
        null,
        null,
        "Provide at least one replacement URL or header."
      );
      renderUrisTab(true);
      return;
    }

    for (let i = 0; i < headers.length; i++) {
      if (!isValidHeaderLine(headers[i])) {
        state.hotswapError = makeMsgDesc(
          i18nKey("detail.hotswap.invalidHeader"),
          { line: i + 1 },
          null,
          'Invalid header format on line ' + (i + 1) + '. Expected "Name: Value".'
        );
        renderUrisTab(true);
        return;
      }
    }

    const payload = {};
    if (uris.length > 0) payload.uris = uris;
    if (headers.length > 0) payload.headers = headers;

    state.hotswapSaving = true;
    state.hotswapError = null;
    renderUrisTab(true);

    try {
      const updated = await callApiJson(
        "/api/v2/tasks/" + encodeURIComponent(state.gid) + "/hotswap",
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        }
      );
      if (updated && typeof updated === "object") {
        state.v2Task = updated;
      }
      state.hotswapUrisText = "";
      state.hotswapHeadersText = "";
      showToast("detail.hotswap.success", null, "ok", "Task URIs / headers hot-swapped.");
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
      await fetchDetailData({ force: true });
    } catch (err) {
      const msg = formatErrMsg(err);
      state.hotswapError = makeMsgDesc(
        i18nKey("detail.hotswap.failed"),
        null,
        err,
        "Hot-Swap failed: " + msg
      );
      showError("detail.hotswap.failed", null, err, "Hot-Swap failed: " + msg);
    } finally {
      state.hotswapSaving = false;
      renderTabs();
      if (state.open && state.activeTab === "uris") {
        renderUrisTab(true);
      }
    }
  }

  function renderUrisTab(forceRebuild) {
    if (!forceRebuild && (hasUnsavedUrisEdits() || hasUnsavedHotswapEdits() || isFocusInside(bodyEl))) {
      return;
    }

    const mut = computeMutability(state.status, state.v2Task);
    const stateLabel = formatStateLabel(mut.fine);
    const frag = document.createDocumentFragment();

    const uriCardChildren = [
      dom("h3", {
        className: "detail-card-title",
        textContent: t("detail.uris.currentTitle", null, "Source URIs"),
      }),
    ];

    if (state.uris.length === 0) {
      uriCardChildren.push(
        dom("div", {
          className: "detail-card-sub",
          textContent: t("detail.uris.empty", null, "No source URIs recorded for this task."),
        })
      );
    } else {
      const listEl = dom("div", { className: "detail-uri-list" });
      let hasRedactedUri = false;
      for (const entry of state.uris) {
        const uriStr = String((entry && entry.uri) || "");
        const used = String((entry && entry.status) || "") === "used";
        const isRedacted = isRedactedPlaceholder(uriStr);
        if (isRedacted) {
          hasRedactedUri = true;
          state.delUris.delete(uriStr);
        }
        const marked = !isRedacted && state.delUris.has(uriStr);
        const redactedDisabledTitle = isRedacted
          ? t("detail.uris.redactedRemoveDisabled", null, "Redacted URIs cannot be removed with aria2.changeUri")
          : undefined;

        const cb = dom("input", {
          type: "checkbox",
          checked: marked,
          disabled: isRedacted || !mut.canEditUris || state.uriSaving,
          title: redactedDisabledTitle,
          "aria-label": isRedacted
            ? redactedDisabledTitle
            : t("detail.uris.markRemoveAria", null, "Mark URI for removal"),
          onChange: () => {
            if (isRedacted) return;
            if (cb.checked) state.delUris.add(uriStr);
            else state.delUris.delete(uriStr);
            state.uriError = null;
            renderTabs();
            renderUrisTab(true);
          },
        });

        const rowChildren = [
          cb,
          dom("span", {
            className: used ? "badge badge-active" : "badge badge-muted",
            textContent: used
              ? t("detail.uris.statusUsed", null, "Used")
              : t("detail.uris.statusWaiting", null, "Waiting"),
          }),
          dom("span", { className: "detail-uri-text", textContent: uriStr }),
        ];
        if (isRedacted) {
          rowChildren.push(
            dom("span", {
              className: "detail-uri-redacted-tag",
              textContent: t("detail.uris.redactedTag", null, "Redacted"),
            })
          );
        }
        rowChildren.push(
          dom("button", {
            type: "button",
            className: "btn btn-ghost btn-sm",
            textContent: t("detail.copyUri", null, "Copy"),
            onClick: () => copyToClipboard(uriStr),
          })
        );

        listEl.appendChild(
          dom("div", { className: "detail-uri-row" + (marked ? " detail-uri-marked" : "") }, rowChildren)
        );
      }
      uriCardChildren.push(listEl);
      if (hasRedactedUri) {
        uriCardChildren.push(
          dom("div", {
            className: "detail-notice detail-notice-info detail-uri-redacted-hint",
            textContent: t(
              "detail.uris.redactedRemoveHint",
              null,
              "Redacted URIs cannot be matched by aria2.changeUri for removal. Use Atomic Hot-Swap below to replace URLs containing credentials or tokens."
            ),
          })
        );
      }
    }

    const maxFileIndex = Math.max(1, state.files.length);
    let fileIndexInput;
    if (state.files.length > 1) {
      const opts = state.files.map((f) => {
        const idx = String(f.index || "1");
        const label = "#" + idx + (f.path ? " — " + f.path : "");
        return dom("option", { value: idx, textContent: label });
      });
      fileIndexInput = dom(
        "select",
        {
          id: "detail-uri-file-index",
          className: "select-control",
          disabled: !mut.canEditUris || state.uriSaving,
          onChange: (e) => {
            state.uriFileIndex = e.target.value;
          },
        },
        opts
      );
      fileIndexInput.value = state.uriFileIndex;
    } else {
      fileIndexInput = dom("input", {
        id: "detail-uri-file-index",
        type: "number",
        min: "1",
        max: String(maxFileIndex),
        value: state.uriFileIndex,
        disabled: !mut.canEditUris || state.uriSaving,
        onInput: (e) => {
          state.uriFileIndex = e.target.value;
        },
      });
    }

    const posInput = dom("input", {
      id: "detail-uri-position",
      type: "number",
      min: "0",
      value: state.uriPosition,
      placeholder: t("detail.uris.positionPlaceholder", null, "Append"),
      disabled: !mut.canEditUris || state.uriSaving,
      onInput: (e) => {
        state.uriPosition = e.target.value;
        state.uriError = null;
        renderTabs();
      },
    });

    const addTextarea = dom("textarea", {
      id: "detail-uri-add",
      rows: "3",
      value: state.uriAddText,
      placeholder: t("detail.uris.addPlaceholder", null, "https://mirror.example.com/file.iso"),
      disabled: !mut.canEditUris || state.uriSaving,
      onInput: (e) => {
        state.uriAddText = e.target.value;
        state.uriError = null;
        renderTabs();
      },
    });

    const changeFormChildren = [
      dom("h4", {
        className: "detail-card-title",
        textContent: t("detail.uris.changeTitle", null, "Modify URIs (aria2.changeUri)"),
      }),
    ];

    if (!mut.canEditUris) {
      changeFormChildren.push(
        dom("div", {
          className: "detail-notice detail-notice-warn",
          textContent: t(
            "detail.uris.disabledReason",
            { state: stateLabel },
            'URIs cannot be modified while the task is in "' + stateLabel + '" state.'
          ),
        })
      );
    }

    changeFormChildren.push(
      dom("div", { className: "detail-form-row" }, [
        dom("div", { className: "detail-field" }, [
          dom("label", {
            for: "detail-uri-file-index",
            textContent: t("detail.uris.fileIndexLabel", null, "File Index (1-based)"),
          }),
          fileIndexInput,
        ]),
        dom("div", { className: "detail-field" }, [
          dom("label", {
            for: "detail-uri-position",
            textContent: t("detail.uris.positionLabel", null, "Insert Position (optional)"),
          }),
          posInput,
        ]),
      ]),
      dom("div", { className: "detail-field" }, [
        dom("label", {
          for: "detail-uri-add",
          textContent: t("detail.uris.addLabel", null, "Add URI(s) (one per line)"),
        }),
        addTextarea,
      ])
    );

    if (state.uriError) {
      changeFormChildren.push(dom("div", { className: "detail-inline-error", textContent: renderMsgDesc(state.uriError) }));
    }

    changeFormChildren.push(
      dom("div", { className: "detail-form-footer" }, [
        dom("span", {
          className: "detail-card-sub",
          textContent: t(
            "detail.uris.markedCount",
            { count: state.delUris.size },
            state.delUris.size + " URI(s) marked for removal"
          ),
        }),
        dom("button", {
          type: "submit",
          className: "btn btn-primary btn-sm",
          textContent: t("detail.uris.applyChange", null, "Apply URI Changes"),
          disabled: !mut.canEditUris || state.uriSaving,
        }),
      ])
    );

    uriCardChildren.push(
      dom("form", { className: "detail-uri-form", onSubmit: submitChangeUri }, changeFormChildren)
    );
    frag.appendChild(dom("section", { className: "detail-card" }, uriCardChildren));

    const hotswapChildren = [
      dom("div", { className: "detail-card-head" }, [
        dom("h3", {
          className: "detail-card-title",
          textContent: t("detail.hotswap.title", null, "Atomic Hot-Swap (API v2)"),
        }),
        dom("span", {
          className: "hotswap-badge",
          textContent: t("detail.hotswap.badge", null, "API v2"),
        }),
      ]),
      dom("p", {
        className: "detail-card-sub",
        textContent: t(
          "detail.hotswap.desc",
          null,
          "Atomically replace expired signed URLs and/or HTTP headers without restarting the download."
        ),
      }),
    ];

    if (!hasHotswapCapability()) {
      hotswapChildren.push(
        dom("div", {
          className: "hotswap-unavailable",
          textContent: t(
            "detail.hotswap.unavailable",
            null,
            "Atomic Hot-Swap requires Native API v2 (api.enabled: true). Currently connected via JSON-RPC only."
          ),
        })
      );
    } else {
      const hotswapFormChildren = [];
      if (!mut.canEditUris) {
        hotswapFormChildren.push(
          dom("div", {
            className: "detail-notice detail-notice-warn",
            textContent: t(
              "detail.hotswap.disabledReason",
              { state: stateLabel },
              'Atomic Hot-Swap cannot run while the task is in "' + stateLabel + '" state.'
            ),
          })
        );
      }

      const hsUris = dom("textarea", {
        id: "detail-hotswap-uris",
        rows: "3",
        value: state.hotswapUrisText,
        placeholder: t("detail.hotswap.urisPlaceholder", null, "https://cdn.example.com/file.bin?sig=fresh"),
        disabled: !mut.canEditUris || state.hotswapSaving,
        onInput: (e) => {
          state.hotswapUrisText = e.target.value;
          state.hotswapError = null;
          renderTabs();
        },
      });

      const hsHeaders = dom("textarea", {
        id: "detail-hotswap-headers",
        rows: "3",
        value: state.hotswapHeadersText,
        placeholder: t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ..."),
        disabled: !mut.canEditUris || state.hotswapSaving,
        onInput: (e) => {
          state.hotswapHeadersText = e.target.value;
          state.hotswapError = null;
          renderTabs();
        },
      });

      hotswapFormChildren.push(
        dom("div", { className: "detail-field" }, [
          dom("label", {
            for: "detail-hotswap-uris",
            textContent: t("detail.hotswap.urisLabel", null, "Replacement URL(s) (one per line, optional)"),
          }),
          hsUris,
        ]),
        dom("div", { className: "detail-field" }, [
          dom("label", {
            for: "detail-hotswap-headers",
            textContent: t(
              "detail.hotswap.headersLabel",
              null,
              "Replacement Headers (Header: Value, one per line, optional)"
            ),
          }),
          hsHeaders,
        ])
      );

      if (state.hotswapError) {
        hotswapFormChildren.push(
          dom("div", { className: "detail-inline-error", textContent: renderMsgDesc(state.hotswapError) })
        );
      }

      hotswapFormChildren.push(
        dom("div", { className: "detail-form-footer" }, [
          dom("span"),
          dom("button", {
            type: "submit",
            className: "btn btn-primary btn-sm",
            textContent: t("detail.hotswap.submit", null, "Apply Hot-Swap"),
            disabled: !mut.canEditUris || state.hotswapSaving,
          }),
        ])
      );

      hotswapChildren.push(
        dom("form", { className: "hotswap-form", onSubmit: submitHotSwap }, hotswapFormChildren)
      );
    }

    frag.appendChild(dom("section", { className: "detail-card hotswap-panel" }, hotswapChildren));
    bodyEl.replaceChildren(frag);
  }

  function renderServersTab() {
    const rows = [];
    for (const group of state.servers) {
      if (!group || !Array.isArray(group.servers)) continue;
      for (const srv of group.servers) {
        rows.push({
          index: String(group.index || "1"),
          uri: String((srv && srv.uri) || ""),
          currentUri: String((srv && srv.currentUri) || (srv && srv.uri) || ""),
          downloadSpeed: parseNum(srv && srv.downloadSpeed),
        });
      }
    }

    if (rows.length === 0) {
      bodyEl.replaceChildren(
        dom("div", {
          className: "detail-empty",
          textContent: t("detail.servers.empty", null, "No active server connections for this task."),
        })
      );
      return;
    }

    const tbody = dom("tbody");
    for (const r of rows) {
      const redirected = Boolean(r.currentUri && r.uri && r.currentUri !== r.uri);
      const currentCellChildren = [dom("span", { className: "detail-mono", textContent: r.currentUri || "--" })];
      if (redirected) {
        currentCellChildren.push(
          dom("span", {
            className: "detail-redirect-tag",
            textContent: t("detail.servers.redirected", null, "Redirected"),
          })
        );
      }
      tbody.appendChild(
        dom("tr", null, [
          dom("td", { className: "detail-num", textContent: r.index }),
          dom("td", { className: "detail-mono", textContent: r.uri || "--" }),
          dom("td", null, currentCellChildren),
          dom("td", { className: "detail-num", textContent: formatSpeed(r.downloadSpeed) }),
        ])
      );
    }

    bodyEl.replaceChildren(
      dom("div", { className: "detail-table-wrap" }, [
        dom("table", { className: "detail-table" }, [
          dom("thead", null, [
            dom("tr", null, [
              dom("th", { textContent: t("detail.servers.colFile", null, "File #") }),
              dom("th", { textContent: t("detail.servers.colUri", null, "Original URI") }),
              dom("th", { textContent: t("detail.servers.colCurrentUri", null, "Current URI") }),
              dom("th", { textContent: t("detail.servers.colSpeed", null, "Download Speed") }),
            ]),
          ]),
          tbody,
        ]),
      ])
    );
  }

  function renderPeersTab() {
    if (!isBitTorrentTask(state.status)) {
      state.activeTab = "overview";
      renderOverviewTab();
      return;
    }

    const peers = state.peers;
    if (!peers || peers.length === 0) {
      bodyEl.replaceChildren(
        dom("div", {
          className: "detail-empty",
          textContent: t("detail.peers.empty", null, "No BitTorrent peers connected."),
        })
      );
      return;
    }

    const totalPieces = parseNum(state.status && state.status.numPieces);
    let seeders = 0;
    for (const p of peers) {
      if (String(p && p.seeder) === "true") seeders++;
    }

    const summary = dom("div", { className: "peer-summary" }, [
      dom("span", {
        className: "peer-stat-pill",
        textContent: t("detail.peers.totalCount", { count: peers.length }, "Peers: " + peers.length),
      }),
      dom("span", {
        className: "peer-stat-pill",
        textContent: t("detail.peers.seederCount", { count: seeders }, "Seeders: " + seeders),
      }),
    ]);

    const tbody = dom("tbody");
    for (const p of peers) {
      const addr = formatPeerAddress(p.ip, p.port);
      const client = formatPeerId(p.peerId);
      const pct = computePeerProgress(p, totalPieces);
      const isSeeder = String(p.seeder) === "true";
      const amChoking = String(p.amChoking) === "true";
      const peerChoking = String(p.peerChoking) === "true";

      const fill = dom("div", {
        className: "file-progress-fill" + (pct >= 100 ? " file-progress-done" : ""),
      });
      fill.style.width = pct.toFixed(1) + "%";

      tbody.appendChild(
        dom("tr", null, [
          dom("td", { className: "peer-addr", textContent: addr }),
          dom("td", { className: "peer-client detail-mono", title: String(p.peerId || ""), textContent: client }),
          dom("td", null, [
            dom("div", { className: "peer-progress" }, [
              dom("div", { className: "file-progress-track" }, [fill]),
              dom("span", { className: "file-progress-text", textContent: pct.toFixed(1) + "%" }),
            ]),
          ]),
          dom("td", null, [
            dom("span", {
              className: isSeeder ? "badge badge-ok" : "badge badge-muted",
              textContent: isSeeder
                ? t("detail.peers.roleSeeder", null, "Seeder")
                : t("detail.peers.rolePeer", null, "Peer"),
            }),
          ]),
          dom("td", null, [
            dom("div", { className: "peer-flags" }, [
              dom("span", {
                className: "peer-flag " + (amChoking ? "peer-flag-choked" : "peer-flag-open"),
                textContent: amChoking
                  ? t("detail.peers.amChoking", null, "Me: Choking")
                  : t("detail.peers.amUnchoked", null, "Me: Open"),
              }),
              dom("span", {
                className: "peer-flag " + (peerChoking ? "peer-flag-choked" : "peer-flag-open"),
                textContent: peerChoking
                  ? t("detail.peers.peerChoking", null, "Peer: Choking")
                  : t("detail.peers.peerUnchoked", null, "Peer: Open"),
              }),
            ]),
          ]),
          dom("td", { className: "detail-num", textContent: formatSpeed(p.downloadSpeed) }),
          dom("td", { className: "detail-num", textContent: formatSpeed(p.uploadSpeed) }),
        ])
      );
    }

    const frag = document.createDocumentFragment();
    frag.appendChild(summary);
    frag.appendChild(
      dom("div", { className: "detail-table-wrap" }, [
        dom("table", { className: "detail-table peer-table" }, [
          dom("thead", null, [
            dom("tr", null, [
              dom("th", { textContent: t("detail.peers.colAddress", null, "Address") }),
              dom("th", { textContent: t("detail.peers.colClient", null, "Client / Peer ID") }),
              dom("th", { textContent: t("detail.peers.colProgress", null, "Progress") }),
              dom("th", { textContent: t("detail.peers.colRole", null, "Role") }),
              dom("th", { textContent: t("detail.peers.colFlags", null, "Choke State") }),
              dom("th", { textContent: t("detail.peers.colDl", null, "DL Speed") }),
              dom("th", { textContent: t("detail.peers.colUl", null, "UL Speed") }),
            ]),
          ]),
          tbody,
        ]),
      ])
    );
    bodyEl.replaceChildren(frag);
  }

  function readThemeColor(varName, fallback) {
    try {
      const val = getComputedStyle(document.documentElement).getPropertyValue(varName).trim();
      return val || fallback;
    } catch (_) {
      return fallback;
    }
  }

  function attachPiecesResizeObserver(wrap, canvas, decoded, allDone) {
    teardownPiecesResizeObserver();
    piecesCanvasCtx = {
      wrap: wrap,
      canvas: canvas,
      decoded: decoded,
      allDone: allDone,
      lastWidth: wrap.clientWidth,
    };
    const scheduleRepaint = () => {
      if (!state.open || state.activeTab !== "pieces" || !piecesCanvasCtx) return;
      if (piecesResizeRaf !== null) return;
      const run = () => {
        piecesResizeRaf = null;
        if (!state.open || state.activeTab !== "pieces" || !piecesCanvasCtx) return;
        if (!document.contains(piecesCanvasCtx.canvas)) return;
        const w = piecesCanvasCtx.wrap.clientWidth;
        if (w > 0 && Math.abs(w - piecesCanvasCtx.lastWidth) >= 2) {
          piecesCanvasCtx.lastWidth = w;
          paintPieceCanvas(piecesCanvasCtx.canvas, piecesCanvasCtx.decoded, piecesCanvasCtx.allDone);
        }
      };
      if (typeof requestAnimationFrame === "function") {
        piecesResizeRaf = requestAnimationFrame(run);
      } else {
        piecesResizeRaf = setTimeout(run, 16);
      }
    };

    if (typeof ResizeObserver === "function") {
      piecesResizeObserver = new ResizeObserver(scheduleRepaint);
      piecesResizeObserver.observe(wrap);
    } else {
      piecesResizeFallbackHandler = scheduleRepaint;
      window.addEventListener("resize", piecesResizeFallbackHandler);
    }
  }

  function paintPieceCanvas(canvas, decoded, allDone) {
    const total = decoded.total;
    const bits = decoded.bits;
    let availWidth = 760;
    if (canvas.parentElement) {
      const cs = getComputedStyle(canvas.parentElement);
      const padX = (parseFloat(cs.paddingLeft) || 0) + (parseFloat(cs.paddingRight) || 0);
      const inner = canvas.parentElement.clientWidth - padX;
      if (inner > 0) availWidth = inner;
    }
    const cssWidth = Math.max(180, Math.min(820, Math.floor(availWidth)));

    let cellSize = 6;
    let gap = 1;
    if (total > 65536) {
      cellSize = 2;
      gap = 0;
    } else if (total > 16384) {
      cellSize = 3;
      gap = 1;
    } else if (total > 4096) {
      cellSize = 4;
      gap = 1;
    }

    const stride = cellSize + gap;
    const cols = Math.max(1, Math.floor((cssWidth + gap) / stride));
    const maxHeight = 360;
    const maxRows = Math.max(1, Math.floor((maxHeight + gap) / stride));
    const maxCells = cols * maxRows;
    const piecesPerCell = total > maxCells ? Math.ceil(total / maxCells) : 1;
    const cellCount = Math.ceil(total / piecesPerCell);
    const rows = Math.max(1, Math.ceil(cellCount / cols));
    const cssHeight = Math.max(cellSize, rows * stride - gap);

    const dpr = Math.min(2, window.devicePixelRatio || 1);
    canvas.width = Math.round(cssWidth * dpr);
    canvas.height = Math.round(cssHeight * dpr);
    canvas.style.width = "";
    canvas.style.height = "";

    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);

    const bgColor = readThemeColor("--surface-alt", "#1f2630");
    const todoColor = readThemeColor("--track", "#e2e8f0");
    const doneColor = allDone
      ? readThemeColor("--ok", "#22c55e")
      : readThemeColor("--accent", "#3b82f6");

    ctx.fillStyle = bgColor;
    ctx.fillRect(0, 0, cssWidth, cssHeight);

    for (let cellIdx = 0; cellIdx < cellCount; cellIdx++) {
      const startPiece = cellIdx * piecesPerCell;
      const endPiece = Math.min(total, startPiece + piecesPerCell);
      let doneCount = 0;
      for (let p = startPiece; p < endPiece; p++) {
        if (bits[p] === 1) doneCount++;
      }
      const x = (cellIdx % cols) * stride;
      const y = Math.floor(cellIdx / cols) * stride;
      if (doneCount === 0) {
        ctx.fillStyle = todoColor;
        ctx.fillRect(x, y, cellSize, cellSize);
      } else {
        const ratio = doneCount / (endPiece - startPiece);
        ctx.fillStyle = todoColor;
        ctx.fillRect(x, y, cellSize, cellSize);
        ctx.globalAlpha = 0.35 + ratio * 0.65;
        ctx.fillStyle = doneColor;
        ctx.fillRect(x, y, cellSize, cellSize);
        ctx.globalAlpha = 1;
      }
    }

    state.pieceCanvasMeta = {
      cssWidth: cssWidth,
      cssHeight: cssHeight,
      cols: cols,
      rows: rows,
      stride: stride,
      cellSize: cellSize,
      cellCount: cellCount,
      piecesPerCell: piecesPerCell,
      total: total,
      bits: bits,
    };
  }

  function renderPiecesTab(forceRebuild) {
    const task = state.status;
    const totalLength = parseNum(task && task.totalLength);
    const pieceLength = parseNum(task && task.pieceLength);
    const numPieces = parseNum(task && task.numPieces);
    const bitfield = String((task && task.bitfield) || "").trim();

    if (!bitfield || numPieces <= 0 || totalLength <= 0) {
      teardownPiecesResizeObserver();
      state.piecesSig = "";
      bodyEl.replaceChildren(
        dom("div", {
          className: "detail-empty",
          textContent: t(
            "detail.pieces.empty",
            null,
            "Piece map is not available until the download size is known."
          ),
        })
      );
      return;
    }

    const themeKey = document.documentElement.getAttribute("data-theme") || "auto";
    const osScheme =
      typeof window.matchMedia === "function" && window.matchMedia("(prefers-color-scheme: dark)").matches
        ? "dark"
        : "light";
    const sig = bitfield + "|" + numPieces + "|" + pieceLength + "|" + themeKey + "|" + osScheme;
    if (!forceRebuild && sig === state.piecesSig) {
      return;
    }
    state.piecesSig = sig;
    teardownPiecesResizeObserver();

    const decoded = decodeBitfield(bitfield, numPieces);
    const pct = decoded.total > 0 ? ((decoded.completed / decoded.total) * 100).toFixed(1) : "0.0";
    const allDone = decoded.total > 0 && decoded.completed === decoded.total;

    const summaryBar = dom("div", { className: "piece-summary" }, [
      dom("div", { className: "piece-stats" }, [
        dom("strong", {
          textContent: t(
            "detail.pieces.completedStats",
            { completed: decoded.completed, total: decoded.total, pct: pct },
            decoded.completed + " / " + decoded.total + " pieces (" + pct + "%)"
          ),
        }),
        dom("span", {
          textContent: t(
            "detail.pieces.pieceSize",
            { size: formatBytes(pieceLength) },
            "Piece size: " + formatBytes(pieceLength)
          ),
        }),
      ]),
      dom("div", { className: "piece-legend" }, [
        dom("span", { className: "piece-legend-item" }, [
          dom("span", { className: "piece-swatch piece-swatch-done" + (allDone ? " piece-all-done" : "") }),
          dom("span", { textContent: t("detail.pieces.legendDone", null, "Completed") }),
        ]),
        dom("span", { className: "piece-legend-item" }, [
          dom("span", { className: "piece-swatch piece-swatch-todo" }),
          dom("span", { textContent: t("detail.pieces.legendTodo", null, "Remaining") }),
        ]),
      ]),
    ]);

    const cardChildren = [summaryBar];

    if (decoded.total <= PIECE_GRID_THRESHOLD) {
      const grid = dom("div", {
        className: "piece-grid" + (allDone ? " piece-all-done" : ""),
        dataset: { pieceRenderer: "grid" },
      });
      const gridFrag = document.createDocumentFragment();
      for (let i = 0; i < decoded.total; i++) {
        const done = decoded.bits[i] === 1;
        gridFrag.appendChild(
          dom("div", {
            className: "piece-cell" + (done ? " piece-done" : ""),
            title: done
              ? t("detail.pieces.cellTitleDone", { index: i }, "Piece #" + i + " — Completed")
              : t("detail.pieces.cellTitleTodo", { index: i }, "Piece #" + i + " — Remaining"),
          })
        );
      }
      grid.appendChild(gridFrag);
      cardChildren.push(grid);
      bodyEl.replaceChildren(dom("section", { className: "detail-card" }, cardChildren));
      return;
    }

    const tooltip = dom("div", {
      className: "piece-tooltip",
      textContent: t(
        "detail.pieces.canvasHint",
        { total: decoded.total },
        "Hover over the heatmap to inspect piece indices (" + decoded.total + " pieces)."
      ),
    });
    const canvas = dom("canvas", {
      className: "piece-canvas",
      dataset: { pieceRenderer: "canvas" },
    });

    canvas.addEventListener("mousemove", (evt) => {
      const meta = state.pieceCanvasMeta;
      if (!meta) return;
      const rect = canvas.getBoundingClientRect();
      if (rect.width <= 0 || rect.height <= 0) return;
      const scaleX = meta.cssWidth / rect.width;
      const scaleY = meta.cssHeight / rect.height;
      const x = (evt.clientX - rect.left) * scaleX;
      const y = (evt.clientY - rect.top) * scaleY;
      const col = Math.floor(x / meta.stride);
      const row = Math.floor(y / meta.stride);
      if (col < 0 || col >= meta.cols || row < 0 || row >= meta.rows) return;
      const cellIdx = row * meta.cols + col;
      if (cellIdx < 0 || cellIdx >= meta.cellCount) return;

      const startPiece = cellIdx * meta.piecesPerCell;
      const endPiece = Math.min(meta.total - 1, startPiece + meta.piecesPerCell - 1);
      if (startPiece === endPiece) {
        const statusText =
          meta.bits[startPiece] === 1
            ? t("detail.pieces.legendDone", null, "Completed")
            : t("detail.pieces.legendTodo", null, "Remaining");
        tooltip.textContent = t(
          "detail.pieces.canvasSingle",
          { index: startPiece, status: statusText },
          "Piece #" + startPiece + ": " + statusText
        );
      } else {
        let doneCnt = 0;
        for (let p = startPiece; p <= endPiece; p++) {
          if (meta.bits[p] === 1) doneCnt++;
        }
        const cnt = endPiece - startPiece + 1;
        tooltip.textContent = t(
          "detail.pieces.canvasRange",
          { start: startPiece, end: endPiece, done: doneCnt, count: cnt },
          "Pieces #" + startPiece + "–#" + endPiece + ": " + doneCnt + " / " + cnt + " completed"
        );
      }
    });

    const canvasWrap = dom("div", { className: "piece-canvas-wrap" }, [canvas, tooltip]);
    cardChildren.push(canvasWrap);
    bodyEl.replaceChildren(dom("section", { className: "detail-card" }, cardChildren));
    paintPieceCanvas(canvas, decoded, allDone);
    attachPiecesResizeObserver(canvasWrap, canvas, decoded, allDone);
  }

  function getOptionLockInfo(key, mut) {
    if (mut.allLocked) {
      return {
        disabled: true,
        reasonKey: i18nKey("detail.options.disabledTerminal"),
        reason: t("detail.options.disabledTerminal", null, "Task is in a read-only state."),
      };
    }
    if (key === "dir" || key === "temp-dir") {
      if (mut.isActiveReport) {
        return {
          disabled: true,
          reasonKey: i18nKey("detail.options.disabledActivePath"),
          reason: t(
            "detail.options.disabledActivePath",
            null,
            "Cannot be changed while the task is active."
          ),
        };
      }
    } else if (key === "out") {
      if (mut.isActiveReport || mut.hasPartialData) {
        return {
          disabled: true,
          reasonKey: i18nKey("detail.options.disabledOutPartial"),
          reason: t(
            "detail.options.disabledOutPartial",
            null,
            "Cannot be changed while active or after partial data exists."
          ),
        };
      }
    } else if (key === "select-file") {
      if (mut.isVerifyingOrSeeding) {
        return {
          disabled: true,
          reasonKey: i18nKey("detail.options.disabledSelectFileState"),
          reason: t(
            "detail.options.disabledSelectFileState",
            null,
            "Cannot be changed while verifying or seeding."
          ),
        };
      }
    }
    return { disabled: false, reasonKey: "", reason: "" };
  }

  function normalizeBaselineValue(key) {
    const raw = state.options && Object.prototype.hasOwnProperty.call(state.options, key)
      ? state.options[key]
      : "";
    return raw === undefined || raw === null ? "" : String(raw);
  }

  function handleOptionFieldChange(key, nextRaw) {
    const valStr = typeof nextRaw === "boolean" ? String(nextRaw) : String(nextRaw === undefined || nextRaw === null ? "" : nextRaw);
    const baseline = normalizeBaselineValue(key);
    if (valStr === baseline && !state.addedCustomKeys.has(key)) {
      state.dirtyOptions.delete(key);
    } else {
      state.dirtyOptions.set(key, valStr);
    }
    const schema = window.kakeraOptionsSchema;
    const def = schema && typeof schema.getOptionDef === "function" ? schema.getOptionDef(key) : null;
    const ctrl = state.optionControllers.get(key);
    if (def && ctrl && typeof ctrl.setError === "function") {
      if (!state.dirtyOptions.has(key)) {
        ctrl.setError("");
      } else {
        const emptyAllowed = Boolean(def.allowEmpty || baseline === "");
        if (valStr !== "" || !emptyAllowed) {
          const check = validateTaskOptionValue(schema, def, valStr);
          ctrl.setError(check.ok ? "" : check.error);
        } else {
          ctrl.setError("");
        }
      }
    }
    state.optionsError = null;
    renderTabs();
    updateOptionsDirtyBarAndHighlights();
  }

  function updateOptionsDirtyBarAndHighlights() {
    if (!bodyEl || state.activeTab !== "options") return;
    bodyEl.querySelectorAll("[data-opt-key]").forEach((el) => {
      const k = el.getAttribute("data-opt-key");
      el.classList.toggle("detail-opt-dirty", Boolean(k && state.dirtyOptions.has(k)));
    });
    const existingBar = bodyEl.querySelector(".detail-dirty-bar");
    if (state.dirtyOptions.size === 0) {
      if (existingBar) existingBar.remove();
      return;
    }
    const bar = buildOptionsDirtyBar();
    if (existingBar) {
      existingBar.replaceWith(bar);
    } else {
      bodyEl.appendChild(bar);
    }
  }

  function buildOptionsDirtyBar() {
    return dom("div", { className: "detail-dirty-bar" }, [
      dom("span", {
        className: "detail-dirty-text",
        textContent: t(
          "detail.options.dirtyCount",
          { count: state.dirtyOptions.size },
          state.dirtyOptions.size + " unsaved option change(s)"
        ),
      }),
      dom("div", { className: "detail-dirty-actions" }, [
        dom("button", {
          type: "button",
          className: "btn btn-secondary btn-sm",
          textContent: t("detail.options.discard", null, "Discard"),
          disabled: state.optionsSaving,
          onClick: () => {
            state.dirtyOptions.clear();
            state.addedCustomKeys.clear();
            state.optionsError = null;
            state.customError = null;
            renderTabs();
            renderOptionsTab(true);
          },
        }),
        dom("button", {
          type: "button",
          className: "btn btn-primary btn-sm",
          textContent: t("detail.options.save", null, "Save Options"),
          disabled: state.optionsSaving,
          onClick: () => saveTaskOptions(),
        }),
      ]),
    ]);
  }

  async function saveTaskOptions() {
    if (state.dirtyOptions.size === 0 || state.optionsSaving) return;
    const schema = window.kakeraOptionsSchema;
    const mut = computeMutability(state.status, state.v2Task);
    if (mut.allLocked) return;

    const patch = {};
    for (const [key, rawVal] of state.dirtyOptions.entries()) {
      const lock = getOptionLockInfo(key, mut);
      if (lock.disabled) {
        const lockErr = lock.reasonKey
          ? makeLocalizedError(lock.reasonKey, null, lock.reason)
          : new Error(lock.reason);
        state.optionsError = makeMsgDesc(
          i18nKey("detail.options.validationFailed"),
          { key: key },
          lockErr,
          'Option "' + key + '": ' + lock.reason
        );
        renderOptionsTab(true);
        return;
      }

      const def = schema && typeof schema.getOptionDef === "function" ? schema.getOptionDef(key) : null;
      if (def) {
        const check = validateTaskOptionValue(schema, def, rawVal);
        if (!check.ok) {
          state.optionsError = makeMsgDesc(
            i18nKey("detail.options.validationFailed"),
            { key: key },
            makeCheckDetailError(check),
            'Option "' + key + '": ' + check.error
          );
          renderOptionsTab(true);
          return;
        }
        patch[key] = check.value;
      } else {
        if (isForbiddenCustomKey(key)) {
          state.optionsError = makeMsgDesc(
            i18nKey("detail.options.customForbiddenKey"),
            { key: key },
            null,
            'Key "' + key + '" is forbidden (credential or rpc-* keys are blocked).'
          );
          renderOptionsTab(true);
          return;
        }
        if (!isValidCustomKey(key)) {
          state.optionsError = makeMsgDesc(
            i18nKey("detail.options.customInvalidKey"),
            null,
            null,
            "Key must use lowercase [a-z0-9-], not start with '-', and be <= 64 chars."
          );
          renderOptionsTab(true);
          return;
        }
        const valCheck = validateCustomOptionValue(rawVal);
        if (!valCheck.ok) {
          state.optionsError = makeMsgDesc(
            i18nKey("detail.options.validationFailed"),
            { key: key },
            makeCheckDetailError(valCheck),
            'Option "' + key + '": ' + valCheck.error
          );
          renderOptionsTab(true);
          return;
        }
        patch[key] = valCheck.value;
      }
    }

    state.optionsSaving = true;
    state.optionsError = null;
    renderOptionsTab(true);

    try {
      await kakera.rpcCall("aria2.changeOption", [state.gid, patch]);
      state.dirtyOptions.clear();
      state.addedCustomKeys.clear();
      showToast("detail.options.saved", null, "ok", "Task options updated.");
      await fetchDetailData({ force: true });
      renderOptionsTab(true);
    } catch (err) {
      const msg = formatErrMsg(err);
      state.optionsError = makeMsgDesc(
        i18nKey("detail.options.saveFailed"),
        null,
        err,
        "Failed to save task options: " + msg
      );
      showError(
        "detail.options.saveFailed",
        null,
        err,
        "Failed to save task options: " + msg
      );
    } finally {
      state.optionsSaving = false;
      renderTabs();
      if (state.open && state.activeTab === "options") {
        renderOptionsTab(true);
      }
    }
  }

  function buildFallbackOptionControl(def, initialValue, opts) {
    const id = "detail-opt-" + def.key;
    const labelText = def.labelKey ? t(def.labelKey, null, def.label || def.key) : def.label || def.key;
    const isBool = def.type === "bool" || def.type === "boolean";
    const isMultiline = def.type === "headers" || def.type === "string[]" || def.multiline === true;

    let control;
    if (isBool) {
      const checked = String(initialValue) === "true";
      control = dom("select", {
        id: id,
        className: "select-control",
        disabled: opts.disabled,
        onChange: (e) => opts.onChange(e.target.value),
      }, [
        dom("option", { value: "true", textContent: "true" }),
        dom("option", { value: "false", textContent: "false" }),
      ]);
      control.value = checked ? "true" : "false";
    } else if (isMultiline) {
      control = dom("textarea", {
        id: id,
        rows: "3",
        value: String(initialValue || ""),
        placeholder: def.placeholder || "",
        disabled: opts.disabled,
        onInput: (e) => opts.onChange(e.target.value),
      });
    } else {
      control = dom("input", {
        id: id,
        type: def.type === "int" || def.type === "integer" || def.type === "float" ? "number" : "text",
        step: def.type === "float" ? "any" : undefined,
        value: String(initialValue || ""),
        placeholder: def.placeholder || (def.defaultValue !== undefined ? String(def.defaultValue) : ""),
        disabled: opts.disabled,
        onInput: (e) => opts.onChange(e.target.value),
      });
    }

    const parts = [
      dom("div", { className: "detail-opt-label-row" }, [
        dom("label", { for: id, textContent: labelText }),
        dom("span", { className: "detail-opt-key", textContent: def.key }),
      ]),
      control,
    ];
    if (opts.disabled && opts.disabledReason) {
      parts.push(dom("span", { className: "detail-opt-reason", textContent: opts.disabledReason }));
    }
    return dom("div", { className: "detail-field" }, parts);
  }

  function renderOptionFieldNode(schema, def, currentValue, lockInfo) {
    const onFieldChange = (...args) => {
      const nextVal = args.length >= 2 && args[0] === def.key ? args[1] : args[0];
      handleOptionFieldChange(def.key, nextVal);
    };

    let built = null;
    let fieldNode = null;
    if (schema && typeof schema.buildOptionField === "function") {
      try {
        built = schema.buildOptionField(def, currentValue, {
          idPrefix: "detail-opt",
          scope: "T",
          t: t,
          onChange: onFieldChange,
          disabled: lockInfo.disabled || state.optionsSaving,
          disabledReason: lockInfo.reason,
        });
        if (built instanceof Node) {
          fieldNode = built;
        } else if (built && built.root instanceof Node) {
          fieldNode = built.root;
        } else if (built && built.el instanceof Node) {
          fieldNode = built.el;
        } else if (built && built.element instanceof Node) {
          fieldNode = built.element;
        }
      } catch (_) {
        built = null;
        fieldNode = null;
      }
    }

    if (!fieldNode) {
      fieldNode = buildFallbackOptionControl(def, currentValue, {
        disabled: lockInfo.disabled || state.optionsSaving,
        disabledReason: lockInfo.reason,
        onChange: onFieldChange,
      });
    }

    if (built && typeof built === "object") {
      state.optionControllers.set(def.key, built);
    }

    const isDirty = state.dirtyOptions.has(def.key);
    if (isDirty && built && typeof built.setError === "function" && !lockInfo.disabled) {
      const baseline = normalizeBaselineValue(def.key);
      const emptyAllowed = Boolean(def.allowEmpty || baseline === "");
      if (currentValue !== "" || !emptyAllowed) {
        const check = validateTaskOptionValue(schema, def, currentValue);
        if (!check.ok) {
          built.setError(check.error);
        }
      }
    }

    return dom(
      "div",
      {
        className:
          "detail-opt-item" +
          (isDirty ? " detail-opt-dirty" : "") +
          (lockInfo.disabled ? " detail-opt-disabled" : ""),
        dataset: { optKey: def.key },
      },
      [fieldNode]
    );
  }

  function handleAddCustomOption() {
    const schema = window.kakeraOptionsSchema;
    const key = state.customNewKey.trim();
    const val = state.customNewVal;

    if (isForbiddenCustomKey(key)) {
      state.customError = makeMsgDesc(
        i18nKey("detail.options.customForbiddenKey"),
        { key: key },
        null,
        'Key "' + key + '" is forbidden (credential or rpc-* keys are blocked).'
      );
      renderOptionsTab(true);
      return;
    }
    if (schema && schema.KNOWN_PLANE1_SET && schema.KNOWN_PLANE1_SET.has(key)) {
      state.customError = makeMsgDesc(
        i18nKey("detail.options.customKnownKey"),
        { key: key },
        null,
        '"' + key + '" is a built-in option — edit it in its category above.'
      );
      renderOptionsTab(true);
      return;
    }
    if (schema && schema.READONLY_KEY_SET && schema.READONLY_KEY_SET.has(key)) {
      state.customError = makeMsgDesc(
        i18nKey("detail.options.customReadonlyKey"),
        { key: key },
        null,
        '"' + key + '" is a read-only runtime key and cannot be set on a task.'
      );
      renderOptionsTab(true);
      return;
    }
    if (!isValidCustomKey(key)) {
      state.customError = makeMsgDesc(
        i18nKey("detail.options.customInvalidKey"),
        null,
        null,
        "Key must use lowercase [a-z0-9-], not start with '-', and be <= 64 chars."
      );
      renderOptionsTab(true);
      return;
    }
    const valCheck = validateCustomOptionValue(val);
    if (!valCheck.ok) {
      state.customError = makeMsgDesc(
        valCheck.errorKey || "",
        valCheck.errorParams || null,
        valCheck.errorKey ? null : new Error(valCheck.error),
        valCheck.fallback || valCheck.error
      );
      renderOptionsTab(true);
      return;
    }

    state.addedCustomKeys.add(key);
    state.dirtyOptions.set(key, valCheck.value);
    state.customNewKey = "";
    state.customNewVal = "";
    state.customError = null;
    renderTabs();
    renderOptionsTab(true);
  }

  function renderOptionsTab(forceRebuild) {
    const mut = computeMutability(state.status, state.v2Task);
    const sig =
      JSON.stringify(state.options) +
      "|" +
      mut.allLocked +
      "|" +
      mut.isActiveReport +
      "|" +
      mut.hasPartialData +
      "|" +
      mut.isVerifyingOrSeeding;

    if (!forceRebuild && (hasUnsavedOptionsEdits() || isFocusInside(bodyEl) || sig === state.optionsDomSig)) {
      return;
    }
    state.optionsDomSig = sig;
    state.optionControllers.clear();

    const schema = window.kakeraOptionsSchema;
    const frag = document.createDocumentFragment();

    if (mut.allLocked) {
      const stateLabel = formatStateLabel(mut.fine);
      frag.appendChild(
        dom("div", {
          className: "detail-notice detail-notice-warn",
          textContent: t(
            "detail.options.lockedBanner",
            { state: stateLabel },
            'Task options are read-only while the task is in "' + stateLabel + '" state.'
          ),
        })
      );
    } else {
      frag.appendChild(
        dom("div", {
          className: "detail-notice detail-notice-info",
          textContent: t(
            "detail.options.redactedNote",
            null,
            "Sensitive fields (referer, header, all-proxy) are redacted on read and are only sent if you edit them."
          ),
        })
      );
    }

    if (state.optionsError) {
      frag.appendChild(
        dom("div", { className: "detail-error-box", role: "alert" }, [
          dom("span", { textContent: renderMsgDesc(state.optionsError) }),
        ])
      );
    }

    const taskDefs =
      schema && typeof schema.getOptionsForScope === "function"
        ? schema.getOptionsForScope("T")
        : [];

    if (!Array.isArray(taskDefs) || taskDefs.length === 0) {
      frag.appendChild(
        dom("div", {
          className: "detail-empty",
          textContent: t("detail.options.emptySchema", null, "Task option schema is unavailable."),
        })
      );
    } else {
      const byCategory = new Map();
      for (const def of taskDefs) {
        const catId = def.category || "other";
        if (!byCategory.has(catId)) byCategory.set(catId, []);
        byCategory.get(catId).push(def);
      }

      const orderedCategories = Array.isArray(schema.CATEGORIES) ? schema.CATEGORIES : [];
      const visited = new Set();
      const groupsWrap = dom("div", { className: "detail-opt-groups" });

      const appendCategoryCard = (catId, catLabel) => {
        const defs = byCategory.get(catId);
        if (!defs || defs.length === 0) return;
        visited.add(catId);
        const grid = dom("div", { className: "detail-opt-grid" });
        for (const def of defs) {
          const val = state.dirtyOptions.has(def.key)
            ? state.dirtyOptions.get(def.key)
            : normalizeBaselineValue(def.key);
          const lockInfo = getOptionLockInfo(def.key, mut);
          grid.appendChild(renderOptionFieldNode(schema, def, val, lockInfo));
        }
        groupsWrap.appendChild(
          dom("section", { className: "detail-card" }, [
            dom("h3", { className: "detail-card-title", textContent: catLabel }),
            grid,
          ])
        );
      };

      for (const cat of orderedCategories) {
        const catId = typeof cat === "string" ? cat : cat.id || cat.key;
        const catLabel =
          typeof cat === "object" && cat.labelKey
            ? t(cat.labelKey, null, cat.label || catId)
            : typeof cat === "object" && cat.titleKey
              ? t(cat.titleKey, null, cat.title || catId)
              : (typeof cat === "object" && (cat.label || cat.title)) || String(catId);
        appendCategoryCard(catId, catLabel);
      }

      for (const catId of byCategory.keys()) {
        if (!visited.has(catId)) {
          appendCategoryCard(catId, t("detail.options.categoryFallback", null, "Task Options"));
        }
      }

      frag.appendChild(groupsWrap);
    }

    const knownPlane1 = (schema && schema.KNOWN_PLANE1_SET) || new Set(taskDefs.map((d) => d.key));
    const readonlySet = (schema && schema.READONLY_KEY_SET) || new Set();
    const customKeys = new Set();
    for (const k of Object.keys(state.options || {})) {
      if (!knownPlane1.has(k) && !readonlySet.has(k) && !isForbiddenCustomKey(k)) {
        customKeys.add(k);
      }
    }
    for (const k of state.addedCustomKeys) {
      customKeys.add(k);
    }

    const customListChildren = [];
    const sortedCustom = Array.from(customKeys).sort();
    if (sortedCustom.length === 0) {
      customListChildren.push(
        dom("div", {
          className: "detail-card-sub",
          textContent: t("detail.options.customEmpty", null, "No custom passthrough options set on this task."),
        })
      );
    } else {
      for (const key of sortedCustom) {
        const curVal = state.dirtyOptions.has(key)
          ? state.dirtyOptions.get(key)
          : normalizeBaselineValue(key);
        const isAddedUnsaved = state.addedCustomKeys.has(key);
        const valInput = dom("input", {
          type: "text",
          value: curVal,
          "aria-label": t("detail.options.customValueAria", { key: key }, "Value for custom option " + key),
          disabled: mut.allLocked || state.optionsSaving,
          onInput: (e) => handleOptionFieldChange(key, e.target.value),
        });
        const removeBtn = isAddedUnsaved
          ? dom("button", {
              type: "button",
              className: "btn btn-ghost btn-sm",
              textContent: t("detail.options.customRemove", null, "Remove"),
              disabled: mut.allLocked || state.optionsSaving,
              onClick: () => {
                state.addedCustomKeys.delete(key);
                state.dirtyOptions.delete(key);
                renderTabs();
                renderOptionsTab(true);
              },
            })
          : dom("span");
        customListChildren.push(
          dom("div", { className: "detail-custom-row", dataset: { optKey: key } }, [
            dom("span", { className: "detail-mono", textContent: key }),
            valInput,
            removeBtn,
          ])
        );
      }
    }

    const addKeyInput = dom("input", {
      type: "text",
      value: state.customNewKey,
      placeholder: t("detail.options.customKeyPlaceholder", null, "custom-option-key"),
      "aria-label": t("detail.options.customKeyAria", null, "Custom option key"),
      disabled: mut.allLocked || state.optionsSaving,
      onInput: (e) => {
        state.customNewKey = e.target.value;
        state.customError = null;
      },
    });
    const addValInput = dom("input", {
      type: "text",
      value: state.customNewVal,
      placeholder: t("detail.options.customValuePlaceholder", null, "Value"),
      "aria-label": t("detail.options.customNewValueAria", null, "Custom option value"),
      disabled: mut.allLocked || state.optionsSaving,
      onInput: (e) => {
        state.customNewVal = e.target.value;
        state.customError = null;
      },
    });

    const customCardChildren = [
      dom("h3", {
        className: "detail-card-title",
        textContent: t("detail.options.customTitle", null, "Custom Passthrough Options"),
      }),
      dom("p", {
        className: "detail-card-sub",
        textContent: t(
          "detail.options.customDesc",
          null,
          "Safe lowercase [a-z0-9-] passthrough keys stored with this task. Credential and rpc-* keys are rejected."
        ),
      }),
      dom("div", { className: "detail-custom-list" }, customListChildren),
      dom("div", { className: "detail-custom-add" }, [
        addKeyInput,
        addValInput,
        dom("button", {
          type: "button",
          className: "btn btn-secondary btn-sm",
          textContent: t("detail.options.customAdd", null, "Add"),
          disabled: mut.allLocked || state.optionsSaving,
          onClick: () => handleAddCustomOption(),
        }),
      ]),
    ];

    if (state.customError) {
      customCardChildren.push(
        dom("div", { className: "detail-inline-error", textContent: renderMsgDesc(state.customError) })
      );
    }

    frag.appendChild(dom("section", { className: "detail-card" }, customCardChildren));

    if (state.dirtyOptions.size > 0) {
      frag.appendChild(buildOptionsDirtyBar());
    }

    bodyEl.replaceChildren(frag);
  }

  function mount(ctx) {
    kakera = ctx || window.kakera;
    mountEl = document.getElementById("detail-drawer-mount");
    if (!mountEl || !kakera) return;

    const backdrop = dom("div", {
      className: "detail-backdrop",
      onClick: () => closeDrawer(),
    });

    headerEl = dom("header", { className: "detail-header" });
    tabsEl = dom("nav", {
      className: "detail-tabs",
      role: "tablist",
      "aria-label": t("detail.tabsAriaLabel", null, "Task detail sections"),
    });
    bodyEl = dom("div", { className: "detail-body" });

    drawerEl = dom(
      "aside",
      {
        className: "detail-drawer",
        role: "dialog",
        "aria-modal": "true",
        "aria-labelledby": "detail-drawer-title",
        tabindex: "-1",
      },
      [headerEl, tabsEl, bodyEl]
    );

    rootEl = dom(
      "div",
      {
        className: "detail-root",
        "aria-hidden": "true",
        "aria-label": t("detail.dialogAriaLabel", null, "Task details"),
      },
      [backdrop, drawerEl]
    );

    mountEl.replaceChildren(rootEl);

    if (kakera.bus && typeof kakera.bus.on === "function") {
      kakera.bus.on("detail:open", (payload) => {
        if (typeof payload === "string") {
          openDrawer(payload, null);
        } else if (payload && payload.gid) {
          openDrawer(payload.gid, payload.tab || null);
        }
      });

      kakera.bus.on("detail:close", () => {
        closeDrawer();
      });

      kakera.bus.on("ws:notification", (payload) => {
        if (state.open && payload && payload.gid === state.gid) {
          scheduleImmediateRefresh();
        }
      });

      kakera.bus.on("task:changed", (payload) => {
        if (state.open && (!payload || !payload.gid || payload.gid === state.gid)) {
          scheduleImmediateRefresh();
        }
      });

      kakera.bus.on("task:progress", (payload) => {
        handleProgressEvent(payload);
      });

      kakera.bus.on("auth:changed", () => {
        if (state.open) {
          fetchDetailData({ force: true });
        }
      });

      kakera.bus.on("view:changed", (payload) => {
        if (payload && payload.view !== "tasks" && state.open) {
          closeDrawer();
        }
      });

      kakera.bus.on("session:reset", () => {
        if (state.open) {
          closeDrawer();
        }
        state.gid = "";
        resetTaskDrafts();
      });

      kakera.bus.on("taxonomy:changed", () => {
        if (state.open) {
          renderHeader();
          if (state.activeTab === "overview") {
            renderOverviewTab(false);
          }
        }
      });
    }

    document.addEventListener("keydown", (evt) => {
      if (evt.key !== "Escape" || !state.open) return;
      const confirmMount = document.getElementById("confirm-dialog-mount");
      if (
        confirmMount &&
        (confirmMount.children.length > 0 ||
          confirmMount.querySelector(".modal-backdrop, .modal-dialog, [role='dialog'], [role='alertdialog']"))
      ) {
        return;
      }
      evt.preventDefault();
      closeDrawer();
    });

    if (typeof MutationObserver === "function" && !themeObserver) {
      themeObserver = new MutationObserver(() => {
        if (state.open && state.activeTab === "pieces") {
          state.piecesSig = "";
          renderPiecesTab(true);
        }
      });
      themeObserver.observe(document.documentElement, {
        attributes: true,
        attributeFilter: ["data-theme"],
      });
    }

    if (typeof window.matchMedia === "function" && !colorSchemeMedia) {
      colorSchemeMedia = window.matchMedia("(prefers-color-scheme: dark)");
      const onColorSchemeChange = () => {
        if (state.open && state.activeTab === "pieces") {
          state.piecesSig = "";
          renderPiecesTab(true);
        }
      };
      if (typeof colorSchemeMedia.addEventListener === "function") {
        colorSchemeMedia.addEventListener("change", onColorSchemeChange);
      } else if (typeof colorSchemeMedia.addListener === "function") {
        colorSchemeMedia.addListener(onColorSchemeChange);
      }
    }

    state.lastTheme = (kakera.state && kakera.state.theme) || "";
  }

  function onStateChange(appState) {
    if (!state.open) return;
    if (state.pollTimer === null) {
      startAutoRefresh();
    }
    const nextTheme = (appState && appState.theme) || "";
    if (nextTheme !== state.lastTheme) {
      state.lastTheme = nextTheme;
      if (state.activeTab === "pieces") {
        state.piecesSig = "";
        renderPiecesTab(true);
      }
    }
  }

  function onLocaleChange() {
    if (tabsEl) {
      tabsEl.setAttribute("aria-label", t("detail.tabsAriaLabel", null, "Task detail sections"));
    }
    if (rootEl) {
      rootEl.setAttribute("aria-label", t("detail.dialogAriaLabel", null, "Task details"));
    }
    if (!state.open) return;
    state.piecesSig = "";
    state.optionsDomSig = "";
    renderAll(true);
  }

  if (window.kakera && typeof window.kakera.register === "function") {
    window.kakera.register("detail", {
      mount: mount,
      onStateChange: onStateChange,
      onLocaleChange: onLocaleChange,
    });
  }
})();
