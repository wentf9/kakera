(() => {
  "use strict";

  const TEN_STATES = [
    "pending",
    "resolving",
    "active",
    "paused",
    "verifying",
    "finalizing",
    "seeding",
    "completed",
    "error",
    "removed",
  ];

  const METRICS_REFRESH_MS = 5000;
  const HEALTH_STATUS = Object.freeze({
    IDLE: "idle",
    CHECKING: "checking",
    OK: "ok",
    ERROR: "error",
  });

  const CHAR_TAB = 9;
  const CHAR_SPACE = 32;
  const CHAR_DQUOTE = 34;
  const CHAR_HASH = 35;
  const CHAR_COMMA = 44;
  const CHAR_DIGIT_0 = 48;
  const CHAR_DIGIT_9 = 57;
  const CHAR_COLON = 58;
  const CHAR_EQUALS = 61;
  const CHAR_UPPER_A = 65;
  const CHAR_UPPER_Z = 90;
  const CHAR_BACKSLASH = 92;
  const CHAR_UNDERSCORE = 95;
  const CHAR_LOWER_A = 97;
  const CHAR_LOWER_N = 110;
  const CHAR_LOWER_Z = 122;
  const CHAR_LBRACE = 123;
  const CHAR_RBRACE = 125;

  let kakera = null;
  let rootEl = null;
  let isMounted = false;
  let isActive = false;
  let metricsTimerId = null;
  let metricsInFlight = false;
  let healthInFlight = false;
  let rpcInFlight = false;
  let shutdownInFlight = false;
  let rawDetailsOpen = false;
  let lastMetricsCapKey = "";
  let lastHasMetricsCap = false;
  let metricsLoadSeq = 0;
  let rpcLoadSeq = 0;

  const localState = {
    health: {
      status: HEALTH_STATUS.IDLE,
      latencyMs: null,
      checkedAt: null,
      error: null,
    },
    metrics: {
      loading: false,
      loaded: false,
      error: null,
      rawText: "",
      parsed: null,
      updatedAt: null,
    },
    rpc: {
      loading: false,
      loaded: false,
      error: null,
      methods: [],
      notifications: [],
      filter: "",
    },
  };

  const refs = {};

  function i18nKey(key) {
    return key;
  }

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

  function showError(key, params, err, fallback) {
    if (kakera && typeof kakera.showError === "function") {
      kakera.showError(key, params, err, fallback);
    }
  }

  function showToast(key, params, kind, fallback) {
    if (kakera && typeof kakera.showToast === "function") {
      kakera.showToast(key, params, kind, fallback);
    }
  }

  function parseNum(v) {
    if (kakera && typeof kakera.parseNum === "function") {
      return kakera.parseNum(v);
    }
    const n = Number(v);
    return Number.isFinite(n) && n >= 0 ? n : 0;
  }

  function formatBytes(n) {
    if (kakera && typeof kakera.formatBytes === "function") {
      return kakera.formatBytes(n);
    }
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let val = parseNum(n);
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    return (idx === 0 ? String(Math.round(val)) : val.toFixed(val >= 100 ? 0 : 1)) + " " + units[idx];
  }

  function formatSpeed(bps) {
    if (kakera && typeof kakera.formatSpeed === "function") {
      return kakera.formatSpeed(bps);
    }
    return formatBytes(bps) + "/s";
  }

  function formatInt(n) {
    const num = Number(n);
    if (!Number.isFinite(num)) return "0";
    if (globalThis.kakeraI18n && typeof globalThis.kakeraI18n.formatNumber === "function") {
      return globalThis.kakeraI18n.formatNumber(Math.round(num));
    }
    return String(Math.round(num));
  }

  function formatTimeValue(date) {
    if (!date) return "--";
    if (globalThis.kakeraI18n && typeof globalThis.kakeraI18n.formatTime === "function") {
      return globalThis.kakeraI18n.formatTime(date);
    }
    if (kakera && typeof kakera.formatTimestamp === "function") {
      return kakera.formatTimestamp(date);
    }
    const dt = date instanceof Date ? date : new Date(date);
    return Number.isNaN(dt.getTime()) ? "--" : dt.toLocaleTimeString();
  }

  function formatLatencySeconds(sec) {
    if (!Number.isFinite(sec) || sec < 0) return "--";
    if (sec === 0) return "0 ms";
    if (sec < 0.001) {
      return (sec * 1e6).toFixed(0) + " \u00B5s";
    }
    if (sec < 1) {
      const ms = sec * 1000;
      return (ms >= 100 ? ms.toFixed(0) : ms >= 10 ? ms.toFixed(1) : ms.toFixed(2)) + " ms";
    }
    return sec.toFixed(2) + " s";
  }

  function formatErrorMessage(err) {
    if (kakera && typeof kakera.formatErrorDetail === "function") {
      return kakera.formatErrorDetail(err);
    }
    return err && err.message ? String(err.message) : t("diag.unknownError", null, "Unknown error");
  }

  function makeErrorDesc(key, params, fallback, err) {
    return {
      key: key || "",
      params: params || null,
      err: err || null,
      fallback: fallback !== undefined ? fallback : "",
    };
  }

  function renderDescriptor(desc) {
    if (!desc) return "";
    if (typeof desc === "string") return desc;
    if (kakera && typeof kakera.renderMessage === "function") {
      return kakera.renderMessage(desc);
    }
    const params = desc.params ? Object.assign({}, desc.params) : {};
    if (desc.err) {
      params.message = formatErrorMessage(desc.err);
    }
    if (desc.key) {
      return t(desc.key, params, desc.fallback !== undefined ? desc.fallback : desc.key);
    }
    if (desc.err) {
      return formatErrorMessage(desc.err);
    }
    return desc.fallback !== undefined ? String(desc.fallback) : "";
  }

  function formatEngineStateLabel(stateName) {
    if (kakera && typeof kakera.formatStateLabel === "function") {
      const lbl = kakera.formatStateLabel(stateName);
      if (lbl && lbl !== stateName) return lbl;
    }
    const s = String(stateName || "");
    return s ? s.charAt(0).toUpperCase() + s.slice(1) : "";
  }

  function formatTransportLabel(mode) {
    switch (mode) {
      case "sse":
        return t("diag.transportSse", null, "SSE (Native API v2)");
      case "ws":
        return t("diag.transportWs", null, "WebSocket (/jsonrpc)");
      case "poll":
        return t("diag.transportPoll", null, "HTTP Polling");
      case "paused":
        return t("diag.transportPaused", null, "Paused");
      default:
        return String(mode || t("common.unknown", null, "unknown"));
    }
  }

  function formatLinkStateLabel(linkState) {
    switch (linkState) {
      case "authed":
        return t("diag.linkAuthed", null, "Connected (Authenticated)");
      case "connected":
      case "open":
        return t("diag.linkConnected", null, "Connected");
      case "connecting":
        return t("diag.linkConnecting", null, "Connecting");
      case "reconnecting":
        return t("diag.linkReconnecting", null, "Reconnecting");
      case "unauthorized":
        return t("diag.linkUnauthorized", null, "Unauthorized");
      case "disconnected":
      case "closed":
        return t("diag.linkDisconnected", null, "Disconnected");
      case "disabled":
      case "unavailable":
      case "unsupported":
      case "off":
        return t("diag.linkUnavailable", null, "Unavailable");
      default:
        return linkState ? String(linkState) : t("diag.linkIdle", null, "Idle");
    }
  }

  function isPromMetricNameStart(code) {
    return (
      (code >= CHAR_UPPER_A && code <= CHAR_UPPER_Z) ||
      (code >= CHAR_LOWER_A && code <= CHAR_LOWER_Z) ||
      code === CHAR_UNDERSCORE ||
      code === CHAR_COLON
    );
  }

  function isPromMetricNameChar(code) {
    return isPromMetricNameStart(code) || (code >= CHAR_DIGIT_0 && code <= CHAR_DIGIT_9);
  }

  function isPromLabelNameStart(code) {
    return (
      (code >= CHAR_UPPER_A && code <= CHAR_UPPER_Z) ||
      (code >= CHAR_LOWER_A && code <= CHAR_LOWER_Z) ||
      code === CHAR_UNDERSCORE
    );
  }

  function isPromLabelNameChar(code) {
    return isPromLabelNameStart(code) || (code >= CHAR_DIGIT_0 && code <= CHAR_DIGIT_9);
  }

  function isPromSpace(code) {
    return code === CHAR_SPACE || code === CHAR_TAB;
  }

  function parsePrometheusLabelValue(line, startIndex) {
    const len = line.length;
    let i = startIndex;
    if (i >= len || line.charCodeAt(i) !== CHAR_DQUOTE) return null;
    i++;

    let labelVal = "";
    while (i < len) {
      const ch = line.charCodeAt(i);
      if (ch === CHAR_DQUOTE) {
        return { value: labelVal, nextIndex: i + 1 };
      }
      if (ch === CHAR_BACKSLASH) {
        i++;
        if (i >= len) return null;
        const esc = line.charCodeAt(i);
        if (esc === CHAR_LOWER_N) {
          labelVal += "\n";
        } else if (esc === CHAR_DQUOTE) {
          labelVal += '"';
        } else if (esc === CHAR_BACKSLASH) {
          labelVal += "\\";
        } else {
          labelVal += "\\" + line[i];
        }
        i++;
      } else {
        labelVal += line[i];
        i++;
      }
    }
    return null;
  }

  function parsePrometheusLabels(line, startIndex) {
    const len = line.length;
    let i = startIndex + 1;
    const labels = Object.create(null);
    let hasLabels = false;

    while (i < len) {
      while (i < len && isPromSpace(line.charCodeAt(i))) i++;
      if (i >= len) return null;
      if (line.charCodeAt(i) === CHAR_RBRACE) {
        return { labels, hasLabels, nextIndex: i + 1 };
      }

      const keyStart = i;
      if (!isPromLabelNameStart(line.charCodeAt(i))) return null;
      i++;
      while (i < len && isPromLabelNameChar(line.charCodeAt(i))) i++;
      const labelKey = line.slice(keyStart, i);

      while (i < len && isPromSpace(line.charCodeAt(i))) i++;
      if (i >= len || line.charCodeAt(i) !== CHAR_EQUALS) return null;
      i++;

      while (i < len && isPromSpace(line.charCodeAt(i))) i++;
      const parsedVal = parsePrometheusLabelValue(line, i);
      if (!parsedVal) return null;

      labels[labelKey] = parsedVal.value;
      hasLabels = true;
      i = parsedVal.nextIndex;

      while (i < len && isPromSpace(line.charCodeAt(i))) i++;
      if (i >= len) return null;
      const sep = line.charCodeAt(i);
      if (sep === CHAR_COMMA) {
        i++;
        continue;
      }
      if (sep === CHAR_RBRACE) {
        return { labels, hasLabels, nextIndex: i + 1 };
      }
      return null;
    }

    return null;
  }

  function parsePrometheusNumber(raw) {
    const s = String(raw || "").trim();
    if (!s) return NaN;
    const lower = s.toLowerCase();
    if (lower === "+inf" || lower === "inf") return Infinity;
    if (lower === "-inf") return -Infinity;
    if (lower === "nan" || lower === "+nan" || lower === "-nan") return NaN;
    const n = Number(s);
    return Number.isNaN(n) ? NaN : n;
  }

  function parsePrometheusLine(rawLine) {
    const line = String(rawLine || "");
    const len = line.length;
    let i = 0;

    while (i < len && isPromSpace(line.charCodeAt(i))) i++;
    if (i >= len || line.charCodeAt(i) === CHAR_HASH) return null;

    const nameStart = i;
    if (!isPromMetricNameStart(line.charCodeAt(i))) return null;
    i++;
    while (i < len && isPromMetricNameChar(line.charCodeAt(i))) i++;
    const name = line.slice(nameStart, i);

    const afterName = i;
    while (i < len && isPromSpace(line.charCodeAt(i))) i++;
    if (i >= len) return null;

    let labels = null;
    let hasLabels = false;
    let hadSpaceBeforeVal = i > afterName;

    if (line.charCodeAt(i) === CHAR_LBRACE) {
      const parsedLabels = parsePrometheusLabels(line, i);
      if (!parsedLabels) return null;
      labels = parsedLabels.labels;
      hasLabels = parsedLabels.hasLabels;
      i = parsedLabels.nextIndex;
      const afterBrace = i;
      while (i < len && isPromSpace(line.charCodeAt(i))) i++;
      hadSpaceBeforeVal = i > afterBrace;
    }

    if (!hadSpaceBeforeVal || i >= len) return null;

    const valStart = i;
    while (i < len && !isPromSpace(line.charCodeAt(i))) i++;
    const rawVal = line.slice(valStart, i);
    if (!rawVal) return null;

    // OpenMetrics/Prometheus allows optional trailing timestamp and/or # exemplar comment.
    while (i < len && isPromSpace(line.charCodeAt(i))) i++;
    if (i < len && line.charCodeAt(i) !== CHAR_HASH) {
      while (i < len && !isPromSpace(line.charCodeAt(i))) i++;
      while (i < len && isPromSpace(line.charCodeAt(i))) i++;
      if (i < len && line.charCodeAt(i) !== CHAR_HASH) return null;
    }

    return {
      name,
      labels: hasLabels ? labels : null,
      value: parsePrometheusNumber(rawVal),
    };
  }

  function parsePrometheusText(text) {
    const scalars = new Map();
    const samples = new Map();
    const lines = String(text || "").split(/\r?\n/);

    for (const rawLine of lines) {
      const entry = parsePrometheusLine(rawLine);
      if (!entry) continue;

      if (!entry.labels) {
        scalars.set(entry.name, entry.value);
      }
      let list = samples.get(entry.name);
      if (!list) {
        list = [];
        samples.set(entry.name, list);
      }
      list.push({ labels: entry.labels || Object.create(null), value: entry.value });
    }

    return { scalars, samples };
  }

  function getMetricScalar(parsed, name) {
    if (!parsed) return null;
    if (parsed.scalars.has(name)) {
      const v = parsed.scalars.get(name);
      return Number.isFinite(v) ? v : null;
    }
    const list = parsed.samples.get(name);
    if (list && list.length > 0 && Number.isFinite(list[0].value)) {
      return list[0].value;
    }
    return null;
  }

  function getMetricLabeledValue(parsed, name, labelName, labelValue) {
    if (!parsed) return null;
    const list = parsed.samples.get(name);
    if (!Array.isArray(list)) return null;
    for (const sample of list) {
      if (sample && sample.labels && sample.labels[labelName] === labelValue && Number.isFinite(sample.value)) {
        return sample.value;
      }
    }
    return null;
  }

  function extractAutomationMetrics(parsed) {
    if (!parsed) return null;
    const watchDirsActive = getMetricScalar(parsed, "kakera_automation_watch_dirs_active");
    const watchScansTotal = getMetricScalar(parsed, "kakera_automation_watch_scans_total");
    const watchFilesEnqueued = getMetricLabeledValue(parsed, "kakera_automation_watch_files_total", "result", "enqueued");
    const watchFilesDuplicate = getMetricLabeledValue(parsed, "kakera_automation_watch_files_total", "result", "duplicate");
    const watchFilesError = getMetricLabeledValue(parsed, "kakera_automation_watch_files_total", "result", "error");

    const rssFeedsActive = getMetricScalar(parsed, "kakera_automation_rss_feeds_active");
    const rssRulesActive = getMetricScalar(parsed, "kakera_automation_rss_rules_active");
    const rssPollsOk = getMetricLabeledValue(parsed, "kakera_automation_rss_polls_total", "result", "ok");
    const rssPollsNotModified = getMetricLabeledValue(parsed, "kakera_automation_rss_polls_total", "result", "not_modified");
    const rssPollsError = getMetricLabeledValue(parsed, "kakera_automation_rss_polls_total", "result", "error");

    const rssItemsSeeded = getMetricLabeledValue(parsed, "kakera_automation_rss_items_total", "result", "seeded");
    const rssItemsEnqueued = getMetricLabeledValue(parsed, "kakera_automation_rss_items_total", "result", "enqueued");
    const rssItemsDuplicate = getMetricLabeledValue(parsed, "kakera_automation_rss_items_total", "result", "duplicate");
    const rssItemsEpisodeDup = getMetricLabeledValue(parsed, "kakera_automation_rss_items_total", "result", "episode_dup");
    const rssItemsFiltered = getMetricLabeledValue(parsed, "kakera_automation_rss_items_total", "result", "filtered");
    const rssItemsError = getMetricLabeledValue(parsed, "kakera_automation_rss_items_total", "result", "error");

    const present =
      watchDirsActive !== null ||
      watchScansTotal !== null ||
      watchFilesEnqueued !== null ||
      watchFilesDuplicate !== null ||
      watchFilesError !== null ||
      rssFeedsActive !== null ||
      rssRulesActive !== null ||
      rssPollsOk !== null ||
      rssPollsNotModified !== null ||
      rssPollsError !== null ||
      rssItemsSeeded !== null ||
      rssItemsEnqueued !== null ||
      rssItemsDuplicate !== null ||
      rssItemsEpisodeDup !== null ||
      rssItemsFiltered !== null ||
      rssItemsError !== null;

    if (!present) return null;

    return {
      watchDirsActive,
      watchScansTotal,
      watchFiles: {
        enqueued: watchFilesEnqueued,
        duplicate: watchFilesDuplicate,
        error: watchFilesError,
        total: (watchFilesEnqueued || 0) + (watchFilesDuplicate || 0) + (watchFilesError || 0),
      },
      rssFeedsActive,
      rssRulesActive,
      rssPolls: {
        ok: rssPollsOk,
        notModified: rssPollsNotModified,
        error: rssPollsError,
        total: (rssPollsOk || 0) + (rssPollsNotModified || 0) + (rssPollsError || 0),
      },
      rssItems: {
        seeded: rssItemsSeeded,
        enqueued: rssItemsEnqueued,
        duplicate: rssItemsDuplicate,
        episodeDup: rssItemsEpisodeDup,
        filtered: rssItemsFiltered,
        error: rssItemsError,
        total:
          (rssItemsSeeded || 0) +
          (rssItemsEnqueued || 0) +
          (rssItemsDuplicate || 0) +
          (rssItemsEpisodeDup || 0) +
          (rssItemsFiltered || 0) +
          (rssItemsError || 0),
      },
    };
  }

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function makeKvRow(label, valueNodeOrText, mono) {
    const row = makeEl("div", "diag-kv-row");
    const lbl = makeEl("span", "diag-kv-label", label);
    let valEl;
    if (valueNodeOrText instanceof Node) {
      valEl = valueNodeOrText;
    } else {
      valEl = makeEl("span", mono ? "diag-kv-val diag-kv-val--mono" : "diag-kv-val", valueNodeOrText);
    }
    row.append(lbl, valEl);
    return row;
  }

  function makeChipList(items, chipClass, emptyText) {
    const wrap = makeEl("div", "diag-chip-list");
    if (!Array.isArray(items) || items.length === 0) {
      wrap.appendChild(makeEl("span", "diag-kv-label", emptyText));
      return wrap;
    }
    for (const item of items) {
      wrap.appendChild(makeEl("span", "diag-chip " + chipClass, String(item)));
    }
    return wrap;
  }

  function makeMetricCard(label, valueText, opts) {
    const options = opts || {};
    const card = makeEl("div", "metric-card" + (options.wide ? " metric-card--wide" : ""));
    card.appendChild(makeEl("span", "metric-label", label));
    const valCls = options.tone ? "metric-value metric-value--" + options.tone : "metric-value";
    card.appendChild(makeEl("span", valCls, valueText));
    if (options.subText) {
      card.appendChild(makeEl("span", "metric-sub", options.subText));
    }
    if (typeof options.barPct === "number" && Number.isFinite(options.barPct)) {
      const clamped = Math.max(0, Math.min(100, options.barPct));
      const track = makeEl("div", "metric-bar-track");
      const barTone = clamped >= 90 ? " metric-bar-fill--err" : clamped >= 75 ? " metric-bar-fill--warn" : "";
      const fill = makeEl("div", "metric-bar-fill" + barTone);
      fill.style.width = clamped.toFixed(1) + "%";
      track.appendChild(fill);
      card.appendChild(track);
    }
    return card;
  }

  function getAppState() {
    return (kakera && kakera.state) || {};
  }

  function getCapabilities() {
    const st = getAppState();
    return st.capabilities || {};
  }

  function resetMetricsState() {
    metricsLoadSeq++;
    metricsInFlight = false;
    localState.metrics.loading = false;
    localState.metrics.loaded = false;
    localState.metrics.error = null;
    localState.metrics.rawText = "";
    localState.metrics.parsed = null;
    localState.metrics.updatedAt = null;
  }

  function resetSessionData() {
    resetMetricsState();
    rpcLoadSeq++;
    rpcInFlight = false;
    localState.rpc.loading = false;
    localState.rpc.loaded = false;
    localState.rpc.error = null;
    localState.rpc.methods = [];
    localState.rpc.notifications = [];
  }

  async function checkHealthz() {
    if (healthInFlight) return;
    healthInFlight = true;
    localState.health.status = HEALTH_STATUS.CHECKING;
    localState.health.error = null;
    renderIdentitySection();

    const start = typeof performance !== "undefined" && typeof performance.now === "function" ? performance.now() : Date.now();
    try {
      const resp = await fetch("/healthz", {
        method: "GET",
        cache: "no-store",
        headers: { Accept: "application/json" },
      });
      const end = typeof performance !== "undefined" && typeof performance.now === "function" ? performance.now() : Date.now();
      const ct = resp.headers.get("content-type") || "";
      let data = null;
      if (ct.includes("application/json")) {
        data = await resp.json();
      }
      if (resp.ok && data && data.status === "ok") {
        localState.health.status = HEALTH_STATUS.OK;
        localState.health.latencyMs = Math.max(0, Math.round(end - start));
        localState.health.checkedAt = new Date();
        localState.health.error = null;
      } else {
        localState.health.status = HEALTH_STATUS.ERROR;
        localState.health.latencyMs = null;
        localState.health.checkedAt = new Date();
        localState.health.error = makeErrorDesc(i18nKey("error.apiHttp"), { status: resp.status }, "HTTP " + resp.status);
      }
    } catch (err) {
      localState.health.status = HEALTH_STATUS.ERROR;
      localState.health.latencyMs = null;
      localState.health.checkedAt = new Date();
      localState.health.error = makeErrorDesc("", null, "", err);
    } finally {
      healthInFlight = false;
      renderIdentitySection();
    }
  }

  async function fetchMetrics(manual) {
    const caps = getCapabilities();
    if (!caps.apiV2 || !caps.hasMetrics) {
      renderMetricsSection();
      return;
    }
    if (metricsInFlight && !manual) return;
    const seq = ++metricsLoadSeq;
    metricsInFlight = true;
    if (manual || !localState.metrics.loaded) {
      localState.metrics.loading = true;
      renderMetricsSection();
    }
    try {
      const text = await kakera.apiFetchText("/metrics", { method: "GET" });
      if (seq !== metricsLoadSeq) return;
      localState.metrics.rawText = String(text || "");
      localState.metrics.parsed = parsePrometheusText(localState.metrics.rawText);
      localState.metrics.loaded = true;
      localState.metrics.error = null;
      localState.metrics.updatedAt = new Date();
    } catch (err) {
      if (seq !== metricsLoadSeq) return;
      localState.metrics.error = makeErrorDesc(
        i18nKey("diag.metricsError"),
        null,
        "Failed to fetch /metrics: {message}",
        err
      );
    } finally {
      if (seq !== metricsLoadSeq) return;
      localState.metrics.loading = false;
      metricsInFlight = false;
      renderMetricsSection();
    }
  }

  async function loadRpcIntrospection() {
    if (rpcInFlight || !kakera) return;
    const seq = ++rpcLoadSeq;
    rpcInFlight = true;
    localState.rpc.loading = true;
    localState.rpc.error = null;
    renderRpcSection();

    try {
      const [methods, notifications] = await Promise.all([
        kakera.rpcCall("system.listMethods", []),
        kakera.rpcCall("system.listNotifications", []),
      ]);
      if (seq !== rpcLoadSeq) return;
      localState.rpc.methods = Array.isArray(methods) ? methods.map(String) : [];
      localState.rpc.notifications = Array.isArray(notifications) ? notifications.map(String) : [];
      localState.rpc.loaded = true;
      localState.rpc.error = null;
    } catch (err) {
      if (seq !== rpcLoadSeq) return;
      localState.rpc.error = makeErrorDesc(
        i18nKey("diag.rpcError"),
        null,
        "RPC introspection failed: {message}",
        err
      );
      showError("diag.rpcLoadFailed", null, err, "Failed to load RPC methods: {message}");
    } finally {
      if (seq !== rpcLoadSeq) return;
      localState.rpc.loading = false;
      rpcInFlight = false;
      renderRpcSection();
    }
  }

  async function handleShutdown(force) {
    if (shutdownInFlight || !kakera) return;
    const confirmed = await kakera.confirm(
      force
        ? {
            titleKey: "diag.forceShutdownTitle",
            titleFallback: "Force Shutdown Daemon",
            messageKey: "diag.forceShutdownMessage",
            messageFallback: "Force shutdown terminates Kakera immediately without waiting for active connections to close. Continue?",
            confirmKey: "diag.forceShutdownConfirm",
            confirmFallback: "Force Shutdown",
            danger: true,
          }
        : {
            titleKey: "diag.shutdownTitle",
            titleFallback: "Graceful Shutdown Daemon",
            messageKey: "diag.shutdownMessage",
            messageFallback: "Gracefully stop the Kakera daemon after flushing active disk writes? This WebUI will disconnect.",
            confirmKey: "diag.shutdownConfirm",
            confirmFallback: "Shutdown",
            danger: true,
          }
    );
    if (!confirmed) return;

    const method = force ? "aria2.forceShutdown" : "aria2.shutdown";
    shutdownInFlight = true;
    renderDangerSection();
    try {
      await kakera.rpcCall(method, []);
      stopMetricsTimer();
      if (typeof kakera.markDaemonShuttingDown === "function") {
        kakera.markDaemonShuttingDown();
      }
      if (force) {
        showToast("diag.forceShutdownSent", null, "warn", "Force shutdown requested. Daemon is stopping.");
      } else {
        showToast("diag.shutdownSent", null, "warn", "Graceful shutdown requested. Daemon is stopping.");
      }
    } catch (err) {
      showError("diag.shutdownFailed", { method: method }, err, "{method} failed: {message}");
    } finally {
      shutdownInFlight = false;
      renderDangerSection();
    }
  }

  function startMetricsTimer() {
    stopMetricsTimer();
    metricsTimerId = setInterval(() => {
      const st = getAppState();
      const caps = getCapabilities();
      if (isActive && !document.hidden && st.polling !== false && caps.apiV2 && caps.hasMetrics) {
        fetchMetrics(false);
      }
    }, METRICS_REFRESH_MS);
  }

  function stopMetricsTimer() {
    if (metricsTimerId !== null) {
      clearInterval(metricsTimerId);
      metricsTimerId = null;
    }
  }

  function buildShell() {
    rootEl.replaceChildren();

    const shell = makeEl("div", "diag-shell");

    const header = makeEl("div", "diag-header");
    const headText = makeEl("div", "diag-header-text");
    refs.title = makeEl("h2", "diag-title");
    refs.subtitle = makeEl("p", "diag-subtitle");
    headText.append(refs.title, refs.subtitle);

    const headActions = makeEl("div", "diag-header-actions");
    refs.btnRefreshAll = makeEl("button", "btn btn-secondary");
    refs.btnRefreshAll.type = "button";
    refs.btnRefreshAll.addEventListener("click", () => {
      if (kakera && typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
      checkHealthz();
      fetchMetrics(true);
    });
    headActions.appendChild(refs.btnRefreshAll);
    header.append(headText, headActions);

    refs.topGrid = makeEl("div", "diag-grid");
    refs.identityCard = makeEl("section", "diag-card");
    refs.transportCard = makeEl("section", "diag-card");
    refs.persistenceCard = makeEl("section", "diag-card diag-persistence-card");
    refs.topGrid.append(refs.identityCard, refs.transportCard, refs.persistenceCard);

    refs.stateCard = makeEl("section", "diag-card");

    refs.metricsCard = makeEl("section", "diag-card");

    refs.rpcCard = makeEl("section", "diag-card");

    refs.dangerCard = makeEl("section", "diag-card diag-danger-zone");

    shell.append(
      header,
      refs.topGrid,
      refs.stateCard,
      refs.metricsCard,
      refs.rpcCard,
      refs.dangerCard
    );

    rootEl.appendChild(shell);
  }

  function renderHeader() {
    if (!refs.title) return;
    refs.title.textContent = t("diag.title", null, "Server Status & Diagnostics");
    refs.subtitle.textContent = t(
      "diag.subtitle",
      null,
      "Inspect daemon capabilities, live transport, 10-state engine counts, Prometheus metrics, and RPC methods."
    );
    refs.btnRefreshAll.textContent = t("diag.refresh", null, "Refresh Diagnostics");
  }

  function renderIdentitySection() {
    if (!refs.identityCard) return;
    refs.identityCard.replaceChildren();

    const st = getAppState();
    const caps = getCapabilities();

    const head = makeEl("div", "diag-card-head");
    head.appendChild(makeEl("h3", "diag-card-title", t("diag.identityTitle", null, "Server Identity & Capabilities")));

    const healthBadge = makeEl("span", "badge badge-muted");
    if (localState.health.status === HEALTH_STATUS.OK) {
      healthBadge.className = "badge badge-ok";
      healthBadge.textContent =
        localState.health.latencyMs !== null
          ? t("diag.healthOkLatency", { ms: localState.health.latencyMs }, "/healthz OK (" + localState.health.latencyMs + " ms)")
          : t("diag.healthOk", null, "/healthz OK");
    } else if (localState.health.status === HEALTH_STATUS.CHECKING) {
      healthBadge.className = "badge badge-muted";
      healthBadge.textContent = t("diag.healthChecking", null, "Checking /healthz...");
    } else if (localState.health.status === HEALTH_STATUS.ERROR) {
      healthBadge.className = "badge badge-err";
      healthBadge.textContent = t("diag.healthFailed", null, "/healthz Unreachable");
      const errDetail = renderDescriptor(localState.health.error);
      if (errDetail) {
        healthBadge.title = errDetail;
      }
    } else {
      healthBadge.textContent = t("diag.healthUnknown", null, "/healthz --");
    }
    head.appendChild(healthBadge);
    refs.identityCard.appendChild(head);

    const kv = makeEl("div", "diag-kv-list");
    const rpcVer = st.version || t("common.unknown", null, "unknown");
    kv.appendChild(makeKvRow(t("diag.rpcVersion", null, "JSON-RPC Version"), rpcVer, true));

    if (caps.apiV2 && caps.v2Version) {
      kv.appendChild(makeKvRow(t("diag.apiV2Version", null, "API v2 Build"), String(caps.v2Version), true));
    }

    const v2Badge = makeEl("span", caps.apiV2 ? "badge badge-ok" : "badge badge-warn");
    v2Badge.textContent = caps.apiV2
      ? t("diag.apiV2Enabled", null, "Enabled")
      : t("diag.apiV2Disabled", null, "Disabled (RPC-only)");
    kv.appendChild(makeKvRow(t("diag.apiV2Status", null, "Native API v2"), v2Badge));

    if (localState.health.checkedAt) {
      kv.appendChild(
        makeKvRow(t("diag.healthCheckedAt", null, "Health Check Time"), formatTimeValue(localState.health.checkedAt))
      );
    }
    refs.identityCard.appendChild(kv);

    const rpcFeatBlock = makeEl("div", "diag-subblock");
    rpcFeatBlock.appendChild(makeEl("div", "diag-subblock-label", t("diag.enabledFeatures", null, "Enabled Features (aria2.getVersion)")));
    rpcFeatBlock.appendChild(
      makeChipList(
        Array.isArray(st.features) ? st.features : [],
        "diag-chip--feature",
        t("diag.noneReported", null, "None reported")
      )
    );
    refs.identityCard.appendChild(rpcFeatBlock);

    if (caps.apiV2) {
      const protoBlock = makeEl("div", "diag-subblock");
      protoBlock.appendChild(makeEl("div", "diag-subblock-label", t("diag.v2Protocols", null, "Supported Protocols (/api/v2/version)")));
      protoBlock.appendChild(
        makeChipList(
          Array.isArray(caps.v2Protocols) ? caps.v2Protocols : [],
          "diag-chip--proto",
          t("diag.noneReported", null, "None reported")
        )
      );
      refs.identityCard.appendChild(protoBlock);

      const v2FeatBlock = makeEl("div", "diag-subblock");
      v2FeatBlock.appendChild(makeEl("div", "diag-subblock-label", t("diag.v2Features", null, "API v2 Capabilities")));
      v2FeatBlock.appendChild(
        makeChipList(
          Array.isArray(caps.v2Features) ? caps.v2Features : [],
          "",
          t("diag.noneReported", null, "None reported")
        )
      );
      refs.identityCard.appendChild(v2FeatBlock);
    }
  }

  function renderTransportSection() {
    if (!refs.transportCard) return;
    refs.transportCard.replaceChildren();

    const st = getAppState();
    const caps = getCapabilities();

    const head = makeEl("div", "diag-card-head");
    head.appendChild(makeEl("h3", "diag-card-title", t("diag.transportTitle", null, "Live Transport Diagnostics")));

    const connBadge = makeEl("span", "badge badge-muted");
    if (st.connectionState === "connected") {
      connBadge.className = "badge badge-ok";
      connBadge.textContent = t("diag.linkConnected", null, "Connected");
    } else if (st.connectionState === "disconnected") {
      connBadge.className = "badge badge-err";
      connBadge.textContent = t("diag.linkDisconnected", null, "Disconnected");
    } else {
      connBadge.textContent = t("diag.linkConnecting", null, "Connecting");
    }
    head.appendChild(connBadge);
    refs.transportCard.appendChild(head);

    const kv = makeEl("div", "diag-kv-list");
    kv.appendChild(makeKvRow(t("diag.activeTransport", null, "Active Transport"), formatTransportLabel(st.transport)));
    kv.appendChild(
      makeKvRow(
        t("diag.sseStream", null, "SSE Stream (/api/v2/events)"),
        caps.hasSSE
          ? formatLinkStateLabel(st.sseState)
          : st.sseState === "unauthorized"
            ? formatLinkStateLabel("unauthorized")
            : t("diag.linkUnavailable", null, "Unavailable")
      )
    );
    kv.appendChild(makeKvRow(t("diag.wsStream", null, "WebSocket (/jsonrpc)"), formatLinkStateLabel(st.wsState)));
    kv.appendChild(
      makeKvRow(
        t("diag.liveUpdates", null, "Live Auto-Refresh"),
        st.polling !== false ? t("diag.enabled", null, "Enabled") : t("diag.paused", null, "Paused")
      )
    );
    kv.appendChild(
      makeKvRow(
        t("diag.authMode", null, "Session Token"),
        st.secret ? t("diag.authConfigured", null, "Configured (Session)") : t("diag.authNone", null, "None")
      )
    );
    kv.appendChild(
      makeKvRow(
        t("diag.lastSync", null, "Last State Sync"),
        st.lastUpdatedAt ? formatTimeValue(st.lastUpdatedAt) : "--"
      )
    );
    refs.transportCard.appendChild(kv);
  }

  function renderPersistenceSection() {
    if (!refs.persistenceCard) return;
    refs.persistenceCard.replaceChildren();

    const head = makeEl("div", "diag-card-head");
    head.appendChild(makeEl("h3", "diag-card-title", t("diag.persistenceTitle", null, "Automatic State Persistence")));
    head.appendChild(makeEl("span", "badge badge-ok", t("diag.persistenceBadge", null, "SQLite WAL Auto-Persist")));
    refs.persistenceCard.appendChild(head);

    refs.persistenceCard.appendChild(
      makeEl(
        "p",
        "diag-persistence-desc",
        t(
          "diag.persistenceDesc",
          null,
          "Kakera continuously persists every task transition, progress checkpoint, and global option change to its embedded SQLite WAL database. No manual Save Session action is needed."
        )
      )
    );

    const kv = makeEl("div", "diag-kv-list");
    kv.appendChild(makeKvRow(t("diag.persistenceEngine", null, "Storage Engine"), t("diag.persistenceSqlite", null, "SQLite (WAL Mode)")));
    kv.appendChild(
      makeKvRow(t("diag.persistenceManualSave", null, "Manual Session Save"), t("diag.persistenceNotRequired", null, "Not required (automatic)"))
    );
    refs.persistenceCard.appendChild(kv);
  }

  function renderStateBreakdownSection() {
    if (!refs.stateCard) return;
    refs.stateCard.replaceChildren();

    const st = getAppState();
    const gs = st.globalStat || {};
    const caps = getCapabilities();
    const counts = gs.stateCounts && typeof gs.stateCounts === "object" ? gs.stateCounts : null;

    const head = makeEl("div", "diag-card-head");
    head.appendChild(makeEl("h3", "diag-card-title", t("diag.stateBreakdownTitle", null, "10-State Engine Breakdown")));
    const modeBadge = makeEl("span", counts ? "badge badge-active" : "badge badge-muted");
    modeBadge.textContent = counts
      ? t("diag.stateSourceV2", null, "API v2 /api/v2/stats")
      : t("diag.stateSourceRpc", null, "JSON-RPC Fallback");
    head.appendChild(modeBadge);
    refs.stateCard.appendChild(head);

    const summaryGrid = makeEl("div", "state-bar-summary");
    summaryGrid.appendChild(makeMetricCard(t("diag.summaryDlSpeed", null, "Download Speed"), formatSpeed(gs.downloadSpeed)));
    summaryGrid.appendChild(makeMetricCard(t("diag.summaryUlSpeed", null, "Upload Speed"), formatSpeed(gs.uploadSpeed)));
    const connVal =
      gs.activeConnections !== undefined &&
      gs.activeConnections !== null &&
      Number.isFinite(Number(gs.activeConnections))
        ? formatInt(gs.activeConnections)
        : "--";
    summaryGrid.appendChild(makeMetricCard(t("diag.summaryConnections", null, "Active Connections"), connVal));

    let entries = [];
    let totalTasks = 0;

    if (counts) {
      for (const stateName of TEN_STATES) {
        const count = parseNum(counts[stateName]);
        totalTasks += count;
        entries.push({
          key: stateName,
          label: formatEngineStateLabel(stateName),
          count: count,
        });
      }
    } else {
      const numActive = parseNum(gs.numActive);
      const numWaiting = parseNum(gs.numWaiting);
      const numStopped = parseNum(gs.numStoppedTotal !== undefined ? gs.numStoppedTotal : gs.numStopped);
      totalTasks = numActive + numWaiting + numStopped;
      entries = [
        { key: "active", label: t("diag.bucketActive", null, "Active"), count: numActive },
        { key: "waiting", label: t("diag.bucketWaiting", null, "Waiting / Paused"), count: numWaiting },
        { key: "stopped", label: t("diag.bucketStopped", null, "Stopped"), count: numStopped },
      ];
    }

    summaryGrid.appendChild(makeMetricCard(t("diag.summaryTotalTasks", null, "Total Tasks"), formatInt(totalTasks)));
    refs.stateCard.appendChild(summaryGrid);

    if (!counts) {
      refs.stateCard.appendChild(
        makeEl(
          "div",
          "diag-notice",
          t(
            "diag.stateFallbackNotice",
            null,
            "Native API v2 is disabled or unavailable. Showing 3-bucket summary from aria2.getGlobalStat."
          )
        )
      );
    }

    const barWrap = makeEl("div", "state-bar-wrap");
    const bar = makeEl("div", "state-bar");
    bar.setAttribute("role", "img");
    bar.setAttribute("aria-label", t("diag.stateBarAria", null, "Proportional task distribution by engine state"));

    if (totalTasks > 0) {
      for (const item of entries) {
        if (item.count <= 0) continue;
        const pct = (item.count / totalTasks) * 100;
        const seg = makeEl("div", "state-bar-seg state-bar-seg--" + item.key);
        seg.style.width = pct.toFixed(2) + "%";
        seg.title = item.label + ": " + formatInt(item.count) + " (" + pct.toFixed(1) + "%)";
        bar.appendChild(seg);
      }
    }
    barWrap.appendChild(bar);

    const legend = makeEl("div", "state-bar-legend");
    for (const item of entries) {
      const cell = makeEl("div", "state-bar-item");
      const left = makeEl("span", "state-bar-item-left");
      left.appendChild(makeEl("span", "state-bar-dot state-bar-dot--" + item.key));
      left.appendChild(makeEl("span", "state-bar-name", item.label));

      const pctText = totalTasks > 0 ? " (" + Math.round((item.count / totalTasks) * 100) + "%)" : "";
      const right = makeEl("span", "state-bar-count", formatInt(item.count) + pctText);
      cell.append(left, right);
      legend.appendChild(cell);
    }
    barWrap.appendChild(legend);
    refs.stateCard.appendChild(barWrap);
  }

  function renderMetricsSection() {
    if (!refs.metricsCard) return;
    refs.metricsCard.replaceChildren();

    const caps = getCapabilities();
    lastMetricsCapKey = String(Boolean(caps.apiV2)) + ":" + String(Boolean(caps.hasMetrics));
    const head = makeEl("div", "diag-card-head");
    head.appendChild(makeEl("h3", "diag-card-title", t("diag.metricsTitle", null, "Prometheus /metrics Diagnostics")));

    const actions = makeEl("div", "diag-card-actions");
    if (caps.apiV2 && caps.hasMetrics && localState.metrics.updatedAt) {
      actions.appendChild(
        makeEl(
          "span",
          "diag-kv-label",
          t("diag.metricsUpdatedAt", { time: formatTimeValue(localState.metrics.updatedAt) }, "Fetched " + formatTimeValue(localState.metrics.updatedAt))
        )
      );
    }
    if (caps.apiV2 && caps.hasMetrics) {
      const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("diag.metricsRefresh", null, "Refresh Metrics"));
      btnRefresh.type = "button";
      btnRefresh.disabled = localState.metrics.loading;
      btnRefresh.addEventListener("click", () => fetchMetrics(true));
      actions.appendChild(btnRefresh);
    }
    head.appendChild(actions);
    refs.metricsCard.appendChild(head);

    if (!caps.apiV2 || !caps.hasMetrics) {
      refs.metricsCard.appendChild(
        makeEl(
          "div",
          "diag-notice",
          t(
            "diag.metricsUnavailable",
            null,
            "Prometheus /metrics endpoint is unavailable. Enable api.enabled and api.enable_metrics in the daemon configuration to inspect disk pipeline and Go runtime telemetry."
          )
        )
      );
      return;
    }

    if (localState.metrics.error) {
      refs.metricsCard.appendChild(
        makeEl("div", "diag-notice diag-notice--error", renderDescriptor(localState.metrics.error))
      );
    }

    if (localState.metrics.loading && !localState.metrics.loaded) {
      refs.metricsCard.appendChild(makeEl("div", "settings-loading", t("diag.metricsLoading", null, "Loading /metrics telemetry...")));
      return;
    }

    const parsed = localState.metrics.parsed;
    if (!parsed) {
      refs.metricsCard.appendChild(makeEl("div", "settings-empty", t("diag.metricsEmpty", null, "No metrics loaded yet.")));
      return;
    }

    const groups = makeEl("div", "metric-groups");

    const dlSpeed = getMetricScalar(parsed, "kakera_download_speed_bytes_per_second");
    const ulSpeed = getMetricScalar(parsed, "kakera_upload_speed_bytes_per_second");
    const activeConns = getMetricScalar(parsed, "kakera_active_connections");

    const transferGroup = makeEl("div", "metric-group");
    transferGroup.appendChild(makeEl("h4", "metric-group-title", t("diag.metricsTransfer", null, "Transfer")));
    const transferCards = makeEl("div", "metric-cards");
    transferCards.appendChild(
      makeMetricCard(t("diag.metricDlSpeed", null, "Download Speed"), dlSpeed !== null ? formatSpeed(dlSpeed) : "--")
    );
    transferCards.appendChild(
      makeMetricCard(t("diag.metricUlSpeed", null, "Upload Speed"), ulSpeed !== null ? formatSpeed(ulSpeed) : "--")
    );
    transferCards.appendChild(
      makeMetricCard(t("diag.metricActiveConns", null, "Active Connections"), activeConns !== null ? formatInt(activeConns) : "--")
    );
    transferGroup.appendChild(transferCards);
    groups.appendChild(transferGroup);

    const inFlight = getMetricScalar(parsed, "kakera_disk_buffer_in_flight_bytes");
    const peakBytes = getMetricScalar(parsed, "kakera_disk_buffer_peak_bytes");
    const limitBytes = getMetricScalar(parsed, "kakera_disk_buffer_limit_bytes");
    const waiters = getMetricScalar(parsed, "kakera_disk_buffer_waiters");
    const writesTotal = getMetricScalar(parsed, "kakera_disk_writes_total");
    const bytesWritten = getMetricScalar(parsed, "kakera_disk_bytes_written_total");
    const writeErrors = getMetricScalar(parsed, "kakera_disk_write_errors_total");
    const latencySum = getMetricScalar(parsed, "kakera_disk_write_latency_seconds_sum");
    const latencyCount = getMetricScalar(parsed, "kakera_disk_write_latency_seconds_count");

    let bufferPct = 0;
    let hasLimit = limitBytes !== null && limitBytes > 0;
    if (hasLimit && inFlight !== null && inFlight >= 0) {
      bufferPct = Math.min(100, (inFlight / limitBytes) * 100);
    }

    const avgLatencySec =
      latencyCount !== null && latencyCount > 0 && latencySum !== null && latencySum >= 0
        ? latencySum / latencyCount
        : null;

    const diskGroup = makeEl("div", "metric-group");
    diskGroup.appendChild(makeEl("h4", "metric-group-title", t("diag.metricsDisk", null, "Disk Write Pipeline")));
    const diskCards = makeEl("div", "metric-cards");

    const bufferValueText =
      inFlight !== null && hasLimit
        ? formatBytes(inFlight) + " / " + formatBytes(limitBytes)
        : inFlight !== null
          ? formatBytes(inFlight)
          : "--";
    const bufferSubText = t(
      "diag.metricBufferSub",
      {
        pct: hasLimit ? bufferPct.toFixed(1) + "%" : "--",
        peak: peakBytes !== null ? formatBytes(peakBytes) : "--",
      },
      "Utilization: " + (hasLimit ? bufferPct.toFixed(1) + "%" : "--") + " | Peak: " + (peakBytes !== null ? formatBytes(peakBytes) : "--")
    );
    diskCards.appendChild(
      makeMetricCard(t("diag.metricBufferUsage", null, "Disk Buffer In-Flight / Limit"), bufferValueText, {
        wide: true,
        subText: bufferSubText,
        barPct: hasLimit ? bufferPct : undefined,
      })
    );
    diskCards.appendChild(
      makeMetricCard(
        t("diag.metricBufferWaiters", null, "Buffer Backpressure Waiters"),
        waiters !== null ? formatInt(waiters) : "--",
        { tone: waiters !== null && waiters > 0 ? "warn" : "" }
      )
    );
    const sampleCount = latencyCount !== null ? Math.round(latencyCount) : null;
    diskCards.appendChild(
      makeMetricCard(
        t("diag.metricAvgWriteLatency", null, "Avg Write Latency"),
        avgLatencySec !== null ? formatLatencySeconds(avgLatencySec) : "--",
        {
          subText:
            sampleCount !== null
              ? t(
                  "diag.metricLatencySamples",
                  { count: sampleCount, countText: formatInt(sampleCount) },
                  sampleCount === 1 ? formatInt(sampleCount) + " sample" : formatInt(sampleCount) + " samples"
                )
              : "",
        }
      )
    );
    diskCards.appendChild(
      makeMetricCard(t("diag.metricWritesTotal", null, "Total Disk Writes"), writesTotal !== null ? formatInt(writesTotal) : "--")
    );
    diskCards.appendChild(
      makeMetricCard(t("diag.metricBytesWritten", null, "Total Bytes Written"), bytesWritten !== null ? formatBytes(bytesWritten) : "--")
    );
    diskCards.appendChild(
      makeMetricCard(
        t("diag.metricWriteErrors", null, "Disk Write Errors"),
        writeErrors !== null ? formatInt(writeErrors) : "--",
        { tone: writeErrors !== null && writeErrors > 0 ? "err" : "ok" }
      )
    );
    diskGroup.appendChild(diskCards);
    groups.appendChild(diskGroup);

    const autoMetrics = extractAutomationMetrics(parsed);
    if (autoMetrics) {
      const autoGroup = makeEl("div", "metric-group");
      autoGroup.setAttribute("data-metrics-group", "automation");
      autoGroup.appendChild(makeEl("h4", "metric-group-title", t("diag.metricsAutomation", null, "Automation (Watch & RSS)")));
      const autoCards = makeEl("div", "metric-cards");

      autoCards.appendChild(
        makeMetricCard(
          t("diag.metricAutoWatchDirs", null, "Active Watch Dirs"),
          autoMetrics.watchDirsActive !== null ? formatInt(autoMetrics.watchDirsActive) : "--"
        )
      );
      autoCards.appendChild(
        makeMetricCard(
          t("diag.metricAutoWatchScans", null, "Watch Scans"),
          autoMetrics.watchScansTotal !== null ? formatInt(autoMetrics.watchScansTotal) : "--"
        )
      );
      autoCards.appendChild(
        makeMetricCard(
          t("diag.metricAutoWatchFiles", null, "Watch Files Processed"),
          formatInt(autoMetrics.watchFiles.total),
          {
            wide: true,
            tone: autoMetrics.watchFiles.error > 0 ? "err" : "",
            subText: t(
              "diag.metricAutoWatchFilesSub",
              {
                enqueued: formatInt(autoMetrics.watchFiles.enqueued || 0),
                duplicate: formatInt(autoMetrics.watchFiles.duplicate || 0),
                error: formatInt(autoMetrics.watchFiles.error || 0),
              },
              "Enqueued: {enqueued} | Duplicate: {duplicate} | Error: {error}"
            ),
          }
        )
      );
      autoCards.appendChild(
        makeMetricCard(
          t("diag.metricAutoRssFeeds", null, "Active RSS Feeds"),
          autoMetrics.rssFeedsActive !== null ? formatInt(autoMetrics.rssFeedsActive) : "--"
        )
      );
      autoCards.appendChild(
        makeMetricCard(
          t("diag.metricAutoRssRules", null, "Active RSS Rules"),
          autoMetrics.rssRulesActive !== null ? formatInt(autoMetrics.rssRulesActive) : "--"
        )
      );
      autoCards.appendChild(
        makeMetricCard(
          t("diag.metricAutoRssPolls", null, "RSS Polls"),
          formatInt(autoMetrics.rssPolls.total),
          {
            wide: true,
            tone: autoMetrics.rssPolls.error > 0 ? "err" : "",
            subText: t(
              "diag.metricAutoRssPollsSub",
              {
                ok: formatInt(autoMetrics.rssPolls.ok || 0),
                notModified: formatInt(autoMetrics.rssPolls.notModified || 0),
                error: formatInt(autoMetrics.rssPolls.error || 0),
              },
              "OK: {ok} | Not Modified: {notModified} | Error: {error}"
            ),
          }
        )
      );
      autoCards.appendChild(
        makeMetricCard(
          t("diag.metricAutoRssItems", null, "RSS Items Processed"),
          formatInt(autoMetrics.rssItems.total),
          {
            wide: true,
            tone: autoMetrics.rssItems.error > 0 ? "err" : "",
            subText: t(
              "diag.metricAutoRssItemsSub",
              {
                enqueued: formatInt(autoMetrics.rssItems.enqueued || 0),
                duplicate: formatInt(autoMetrics.rssItems.duplicate || 0),
                episodeDup: formatInt(autoMetrics.rssItems.episodeDup || 0),
                filtered: formatInt(autoMetrics.rssItems.filtered || 0),
                seeded: formatInt(autoMetrics.rssItems.seeded || 0),
                error: formatInt(autoMetrics.rssItems.error || 0),
              },
              "Enqueued: {enqueued} | Dup: {duplicate} | Ep Dup: {episodeDup} | Filtered: {filtered} | Seeded: {seeded} | Error: {error}"
            ),
          }
        )
      );

      autoGroup.appendChild(autoCards);
      groups.appendChild(autoGroup);
    }

    const goroutines = getMetricScalar(parsed, "kakera_goroutines");
    const memAlloc = getMetricScalar(parsed, "kakera_memory_alloc_bytes");
    const memSys = getMetricScalar(parsed, "kakera_memory_sys_bytes");

    const runtimeGroup = makeEl("div", "metric-group");
    runtimeGroup.appendChild(makeEl("h4", "metric-group-title", t("diag.metricsRuntime", null, "Go Runtime")));
    const runtimeCards = makeEl("div", "metric-cards");
    runtimeCards.appendChild(
      makeMetricCard(t("diag.metricGoroutines", null, "Live Goroutines"), goroutines !== null ? formatInt(goroutines) : "--")
    );
    runtimeCards.appendChild(
      makeMetricCard(t("diag.metricMemAlloc", null, "Heap Allocated"), memAlloc !== null ? formatBytes(memAlloc) : "--")
    );
    runtimeCards.appendChild(
      makeMetricCard(t("diag.metricMemSys", null, "OS Memory (Sys)"), memSys !== null ? formatBytes(memSys) : "--")
    );
    runtimeGroup.appendChild(runtimeCards);
    groups.appendChild(runtimeGroup);

    refs.metricsCard.appendChild(groups);

    const rawDetails = makeEl("details", "diag-raw-metrics");
    rawDetails.open = rawDetailsOpen;
    rawDetails.addEventListener("toggle", () => {
      rawDetailsOpen = rawDetails.open;
    });
    rawDetails.appendChild(
      makeEl("summary", "diag-raw-summary", t("diag.rawMetricsSummary", null, "Raw Prometheus Exposition (/metrics)"))
    );

    const rawBody = makeEl("div", "diag-raw-body");
    const rawToolbar = makeEl("div", "diag-raw-toolbar");
    const lineCount = localState.metrics.rawText ? localState.metrics.rawText.trim().split(/\r?\n/).length : 0;
    rawToolbar.appendChild(
      makeEl(
        "span",
        "diag-kv-label",
        t(
          "diag.rawMetricsLines",
          { count: lineCount, countText: formatInt(lineCount) },
          lineCount === 1 ? formatInt(lineCount) + " line" : formatInt(lineCount) + " lines"
        )
      )
    );

    const btnCopy = makeEl("button", "btn btn-secondary btn-sm", t("diag.copyRawMetrics", null, "Copy Raw Metrics"));
    btnCopy.type = "button";
    btnCopy.addEventListener("click", async () => {
      if (kakera && typeof kakera.copyText === "function") {
        await kakera.copyText(localState.metrics.rawText);
        return;
      }
      try {
        if (navigator.clipboard && navigator.clipboard.writeText) {
          await navigator.clipboard.writeText(localState.metrics.rawText);
          showToast("diag.copySuccess", null, "ok", "Copied raw /metrics to clipboard.");
        }
      } catch (_) {
        showToast("diag.copyFailed", null, "error", "Failed to copy to clipboard.");
      }
    });
    rawToolbar.appendChild(btnCopy);

    const pre = makeEl("pre", "diag-raw-pre", localState.metrics.rawText);
    rawBody.append(rawToolbar, pre);
    rawDetails.appendChild(rawBody);
    refs.metricsCard.appendChild(rawDetails);
  }

  function renderRpcChipsContainer(container) {
    container.replaceChildren();
    const q = localState.rpc.filter.trim().toLowerCase();

    const filteredMethods = q
      ? localState.rpc.methods.filter((m) => m.toLowerCase().includes(q))
      : localState.rpc.methods;
    const filteredNotifs = q
      ? localState.rpc.notifications.filter((n) => n.toLowerCase().includes(q))
      : localState.rpc.notifications;

    const methodSec = makeEl("div", "diag-rpc-section");
    methodSec.appendChild(
      makeEl(
        "h4",
        "diag-rpc-heading",
        t(
          "diag.rpcMethodsHeading",
          { count: filteredMethods.length, total: localState.rpc.methods.length },
          "RPC Methods (" + filteredMethods.length + " / " + localState.rpc.methods.length + ")"
        )
      )
    );
    methodSec.appendChild(
      makeChipList(filteredMethods, "diag-chip--method", t("diag.rpcNoMatch", null, "No matching entries."))
    );

    const notifSec = makeEl("div", "diag-rpc-section");
    notifSec.appendChild(
      makeEl(
        "h4",
        "diag-rpc-heading",
        t(
          "diag.rpcNotifsHeading",
          { count: filteredNotifs.length, total: localState.rpc.notifications.length },
          "WebSocket Push Notifications (" + filteredNotifs.length + " / " + localState.rpc.notifications.length + ")"
        )
      )
    );
    notifSec.appendChild(
      makeChipList(filteredNotifs, "diag-chip--notif", t("diag.rpcNoMatch", null, "No matching entries."))
    );

    container.append(methodSec, notifSec);
  }

  function renderRpcSection() {
    if (!refs.rpcCard) return;
    refs.rpcCard.replaceChildren();

    const head = makeEl("div", "diag-card-head");
    head.appendChild(makeEl("h3", "diag-card-title", t("diag.rpcTitle", null, "JSON-RPC Introspection")));

    const actions = makeEl("div", "diag-card-actions");
    const btnLoad = makeEl(
      "button",
      "btn btn-secondary btn-sm",
      localState.rpc.loading
        ? t("diag.rpcLoading", null, "Loading...")
        : localState.rpc.loaded
          ? t("diag.rpcReload", null, "Reload Methods")
          : t("diag.rpcLoad", null, "Load RPC Methods")
    );
    btnLoad.type = "button";
    btnLoad.disabled = localState.rpc.loading;
    btnLoad.addEventListener("click", loadRpcIntrospection);
    actions.appendChild(btnLoad);
    head.appendChild(actions);
    refs.rpcCard.appendChild(head);

    if (localState.rpc.error) {
      refs.rpcCard.appendChild(
        makeEl("div", "diag-notice diag-notice--error", renderDescriptor(localState.rpc.error))
      );
    }

    if (!localState.rpc.loaded) {
      refs.rpcCard.appendChild(
        makeEl(
          "div",
          "diag-notice",
          t(
            "diag.rpcPrompt",
            null,
            "Click \"Load RPC Methods\" to query system.listMethods and system.listNotifications on demand."
          )
        )
      );
      return;
    }

    const toolbar = makeEl("div", "diag-rpc-toolbar");
    const searchInput = document.createElement("input");
    searchInput.type = "search";
    searchInput.className = "diag-rpc-search";
    searchInput.value = localState.rpc.filter;
    searchInput.placeholder = t("diag.rpcFilterPlaceholder", null, "Filter RPC methods or notifications...");
    searchInput.setAttribute("aria-label", t("diag.rpcFilterAria", null, "Filter RPC methods and notifications"));
    toolbar.appendChild(searchInput);

    const chipsHost = makeEl("div", "diag-rpc-section");
    searchInput.addEventListener("input", () => {
      localState.rpc.filter = searchInput.value;
      renderRpcChipsContainer(chipsHost);
    });

    refs.rpcCard.append(toolbar, chipsHost);
    renderRpcChipsContainer(chipsHost);
  }

  function renderDangerSection() {
    if (!refs.dangerCard) return;
    refs.dangerCard.replaceChildren();

    const head = makeEl("div", "diag-card-head");
    head.appendChild(makeEl("h3", "diag-card-title diag-danger-title", t("diag.dangerTitle", null, "Daemon Controls (Danger Zone)")));
    refs.dangerCard.appendChild(head);

    refs.dangerCard.appendChild(
      makeEl(
        "p",
        "diag-danger-desc",
        t(
          "diag.dangerDesc",
          null,
          "Stopping the Kakera daemon terminates active transfers and disconnects this WebUI. Graceful shutdown waits for in-flight disk writes to flush; force shutdown exits immediately."
        )
      )
    );

    const actions = makeEl("div", "diag-danger-actions");
    const btnGraceful = makeEl("button", "btn btn-danger", t("diag.shutdownBtn", null, "Graceful Shutdown"));
    btnGraceful.type = "button";
    btnGraceful.disabled = shutdownInFlight;
    btnGraceful.addEventListener("click", () => handleShutdown(false));

    const btnForce = makeEl("button", "btn btn-danger", t("diag.forceShutdownBtn", null, "Force Shutdown"));
    btnForce.type = "button";
    btnForce.disabled = shutdownInFlight;
    btnForce.addEventListener("click", () => handleShutdown(true));

    actions.append(btnGraceful, btnForce);
    refs.dangerCard.appendChild(actions);
  }

  function renderAll() {
    if (!isMounted || !rootEl) return;
    renderHeader();
    renderIdentitySection();
    renderTransportSection();
    renderPersistenceSection();
    renderStateBreakdownSection();
    renderMetricsSection();
    renderRpcSection();
    renderDangerSection();
  }

  function mount(apiOrContainer) {
    kakera =
      (apiOrContainer && typeof apiOrContainer.rpcCall === "function" ? apiOrContainer : null) ||
      globalThis.kakera ||
      null;
    rootEl = apiOrContainer instanceof Element ? apiOrContainer : document.getElementById("view-status");
    if (!rootEl) return;

    buildShell();
    isMounted = true;
    const initialCaps = getCapabilities();
    lastHasMetricsCap = Boolean(initialCaps.apiV2 && initialCaps.hasMetrics);
    renderAll();

    if (kakera && kakera.bus && typeof kakera.bus.on === "function") {
      kakera.bus.on("session:reset", () => {
        resetSessionData();
        lastHasMetricsCap = Boolean(getCapabilities().apiV2 && getCapabilities().hasMetrics);
        if (isMounted) {
          renderMetricsSection();
          renderRpcSection();
        }
      });

      kakera.bus.on("auth:changed", () => {
        resetSessionData();
        const caps = getCapabilities();
        lastHasMetricsCap = Boolean(caps.apiV2 && caps.hasMetrics);
        if (isMounted) {
          renderAll();
        }
        if (isActive) {
          checkHealthz();
          if (caps.apiV2 && caps.hasMetrics) {
            fetchMetrics(true);
          }
        }
      });

      kakera.bus.on("state:updated", () => {
        if (!isMounted || !isActive) return;
        renderTransportSection();
        renderStateBreakdownSection();
      });
    }
  }

  function onStateChange() {
    if (!isMounted) return;

    renderIdentitySection();
    renderTransportSection();
    renderStateBreakdownSection();

    const caps = getCapabilities();
    const hasMetricsNow = Boolean(caps.apiV2 && caps.hasMetrics);
    const capKey = String(Boolean(caps.apiV2)) + ":" + String(Boolean(caps.hasMetrics));
    const metricsBecameAvailable = hasMetricsNow && !lastHasMetricsCap;
    lastHasMetricsCap = hasMetricsNow;

    if (metricsBecameAvailable) {
      localState.metrics.error = null;
      if (isActive) {
        fetchMetrics(true);
      } else {
        renderMetricsSection();
      }
    } else if (isActive && hasMetricsNow && !localState.metrics.loaded && !metricsInFlight && !localState.metrics.error) {
      fetchMetrics(false);
    } else if (capKey !== lastMetricsCapKey) {
      if (!hasMetricsNow) {
        resetMetricsState();
      }
      renderMetricsSection();
    }
  }

  function onLocaleChange() {
    if (!isMounted) return;
    renderAll();
  }

  function onViewActivate(view) {
    if (view && view !== "status") {
      isActive = false;
      stopMetricsTimer();
      return;
    }
    isActive = true;
    if (!isMounted) return;
    const caps = getCapabilities();
    lastHasMetricsCap = Boolean(caps.apiV2 && caps.hasMetrics);
    renderAll();
    checkHealthz();
    fetchMetrics(true);
    startMetricsTimer();
  }

  function onViewDeactivate(prevView) {
    if (!prevView || prevView === "status") {
      isActive = false;
      stopMetricsTimer();
    }
  }

  if (globalThis.kakera && typeof globalThis.kakera.register === "function") {
    globalThis.kakera.register("status", {
      mount,
      onStateChange,
      onLocaleChange,
      onViewActivate,
      onViewDeactivate,
      parsePrometheusLine,
      parsePrometheusText,
      extractAutomationMetrics,
    });
  }
})();
