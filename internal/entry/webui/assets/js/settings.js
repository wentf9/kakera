(() => {
  "use strict";

  const FALLBACK_CATEGORIES = ["files", "connections", "speed", "network", "retries", "bt"];

  const FALLBACK_READONLY_KEYS = [
    { key: "listen-port", defaultValue: "26881", rtKey: "bt.listen_port", rtSection: "rt-bt" },
    { key: "enable-dht", defaultValue: "true", rtKey: "bt.enable_dht", rtSection: "rt-bt" },
    { key: "enable-peer-exchange", defaultValue: "true", rtKey: "bt.enable_pex", rtSection: "rt-bt" },
    { key: "bt-enable-lpd", defaultValue: "false", rtKey: "bt.enable_lpd", rtSection: "rt-bt" },
    { key: "peer-id-prefix", defaultValue: "-KK0100-", rtKey: "bt.peer_id_prefix", rtSection: "rt-bt" },
    { key: "peer-agent", defaultValue: "Kakera/0.1.0", rtKey: "bt.user_agent", rtSection: "rt-bt" },
    { key: "no-proxy", defaultValue: "", rtKey: "proxy.no_proxy", rtSection: "rt-proxy" },
    { key: "log-level", defaultValue: "info", rtKey: "log.level", rtSection: "rt-log" },
  ];

  const FALLBACK_ROUTED_RUNTIME_KEYS = new Set([
    "log",
    "disk-cache",
    "async-dns-server",
    "disable-ipv6",
    "on-download-start",
    "on-download-pause",
    "on-download-stop",
    "on-download-complete",
    "on-download-error",
    "on-bt-download-complete",
  ]);

  const TASK_ONLY_KEYS = new Set(["out", "select-file", "checksum"]);
  const REDACTED_ON_READ_KEYS = new Set(["referer", "header", "all-proxy"]);
  const SPEED_PRESET_KEYS = new Set([
    "max-overall-download-limit",
    "max-overall-upload-limit",
    "max-download-limit",
    "max-upload-limit",
    "lowest-speed-limit",
  ]);
  const SPEED_PRESETS = ["0", "1M", "5M", "10M", "50M"];

  const PROXY_KINDS = ["domain_suffix", "keyword", "cidr", "default"];
  const PROXY_ACTIONS = ["direct", "proxy"];
  const ALLOWED_PROXY_SCHEMES = new Set(["http:", "https:", "socks5:", "socks5h:"]);

  const FALLBACK_STARTUP_GROUPS = [
    {
      id: "storage",
      prefix: "storage.*",
      items: [
        { key: "storage.state_dir", defaultValueKey: i18nKey("opt.startup.valPlatformDefault"), defaultValue: "platform default" },
        { key: "storage.db_name", defaultValue: "kakera.db" },
        { key: "storage.part_suffix", defaultValue: ".part" },
        { key: "storage.auto_resume", defaultValue: "true", startupOnly: true },
      ],
    },
  ];

  let kakera = null;
  let rootEl = null;
  let isMounted = false;
  let isActive = false;
  let suppressRemoteChangeUntil = 0;
  let lastApiV2Cap = null;
  let optionsLoadSeq = 0;
  let proxyLoadSeq = 0;
  let btBansLoadSeq = 0;
  let taxonomyLoadSeq = 0;
  let rtModule = null;
  let automationModule = null;
  let cookiesModule = null;

  const CATEGORY_PRIMARY_OPTION_KEYS = new Set([
    "dir",
    "temp-dir",
    "max-download-limit",
    "max-upload-limit",
    "seed-ratio",
    "seed-time",
    "bt-sequential",
  ]);
  const GLOBAL_ONLY_OPTION_KEYS = new Set([
    "max-overall-download-limit",
    "max-overall-upload-limit",
    "max-concurrent-downloads",
  ]);

  const SECTION_STATUS = Object.freeze({
    IDLE: "idle",
    LOADING: "loading",
    READY: "ready",
    DISABLED: "disabled",
    AUTH: "auth",
    NOT_IMPLEMENTED: "not_implemented",
    ERROR: "error",
  });

  const CAT_FORM_MODE = Object.freeze({
    CREATE: "create",
    EDIT: "edit",
  });

  const localState = {
    activeSection: "files",
    loadingOptions: false,
    optionsLoaded: false,
    optionsError: null,
    savingOptions: false,
    serverOptions: {},
    draftPlane1: new Map(),
    draftCustom: new Map(),
    fieldErrors: new Map(),
    remoteChanged: {
      active: false,
      keys: [],
    },
    customAdd: {
      key: "",
      value: "",
      error: null,
    },
    startupFilter: "",
    startupExpanded: true,
    proxy: {
      status: SECTION_STATUS.IDLE,
      serverRules: [],
      draftRules: [],
      dirty: false,
      saving: false,
      error: null,
      rowErrors: new Map(),
    },
    btBans: {
      status: SECTION_STATUS.IDLE,
      data: null,
      filter: "",
      form: {
        prefix: "",
        ttl: "",
        reason: "",
        error: null,
      },
      error: null,
      mutating: false,
      mutatingAction: "",
      unbanningPrefix: "",
    },
    taxonomy: {
      status: SECTION_STATUS.IDLE,
      categories: [],
      tags: [],
      error: null,
      mutating: false,
      mutatingAction: "",
      catForm: {
        open: false,
        mode: CAT_FORM_MODE.CREATE,
        editName: "",
        original: null,
        name: "",
        saveDir: "",
        tempDir: "",
        maxDownloadLimit: "",
        maxUploadLimit: "",
        seedRatio: "",
        seedTime: "",
        btSequential: "",
        advancedOpen: false,
        advanced: {},
        originalAdvanced: {},
        clearedKeys: new Set(),
        error: null,
      },
      tagForm: {
        name: "",
        error: null,
      },
    },
  };

  const refs = {};
  const btBansRefs = {
    tbody: null,
    tableWrap: null,
    emptyEl: null,
    countEl: null,
    clearBtn: null,
    formErrorEl: null,
  };
  const activeFieldHandles = new Map();

  function getSchema() {
    return globalThis.kakeraOptionsSchema || null;
  }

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

  function formatErrorMessage(err) {
    if (kakera && typeof kakera.formatErrorDetail === "function") {
      return kakera.formatErrorDetail(err);
    }
    return err && err.message ? String(err.message) : t("settings.unknownError", null, "Unknown error");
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

  function isRedactedValue(str) {
    const schema = getSchema();
    if (schema && typeof schema.isRedactedValue === "function") {
      return Boolean(schema.isRedactedValue(str));
    }
    return String(str || "").includes("[REDACTED]");
  }

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder !== "undefined") {
      return new TextEncoder().encode(String(str)).length;
    }
    return unescape(encodeURIComponent(String(str))).length;
  }

  function hasControlChars(str) {
    return /[\x00\r\n]/.test(String(str));
  }

  function getCapabilities() {
    return (kakera && kakera.state && kakera.state.capabilities) || {};
  }

  function getReadOnlyKeySet() {
    const schema = getSchema();
    if (schema && schema.READONLY_KEY_SET instanceof Set) {
      return schema.READONLY_KEY_SET;
    }
    const set = new Set();
    for (const item of FALLBACK_READONLY_KEYS) {
      set.add(item.key);
    }
    return set;
  }

  function getKnownPlane1Set() {
    const schema = getSchema();
    if (schema && schema.KNOWN_PLANE1_SET instanceof Set) {
      return schema.KNOWN_PLANE1_SET;
    }
    const set = new Set();
    const defs = getGlobalOptionDefs();
    for (const def of defs) {
      if (def && def.key) set.add(def.key);
    }
    for (const tk of TASK_ONLY_KEYS) set.add(tk);
    return set;
  }

  function getCategories() {
    const schema = getSchema();
    if (schema && Array.isArray(schema.CATEGORIES) && schema.CATEGORIES.length > 0) {
      return schema.CATEGORIES.map((cat) => {
        if (typeof cat === "string") {
          return { id: cat, labelKey: "", descKey: "" };
        }
        return {
          id: cat.id || cat.key || "",
          labelKey: cat.labelKey || cat.titleKey || "",
          descKey: cat.descKey || "",
          fallbackLabel: cat.label || cat.title || cat.id || cat.key || "",
        };
      }).filter((c) => Boolean(c.id));
    }
    return FALLBACK_CATEGORIES.map((id) => ({ id, labelKey: "", descKey: "", fallbackLabel: id }));
  }

  function getGlobalOptionDefs() {
    const schema = getSchema();
    let list = [];
    if (schema && typeof schema.getOptionsForScope === "function") {
      list = schema.getOptionsForScope("G") || [];
    } else if (schema && Array.isArray(schema.OPTIONS)) {
      list = schema.OPTIONS.filter((o) => o && (o.scope === "G" || o.scope === "G+T"));
    }
    const roSet = getReadOnlyKeySet();
    return list.filter((def) => def && def.key && !TASK_ONLY_KEYS.has(def.key) && !roSet.has(def.key));
  }

  function getOptionsForCategory(catId) {
    return getGlobalOptionDefs().filter((def) => def.category === catId);
  }

  function getOptionDefByKey(key) {
    const schema = getSchema();
    if (schema && typeof schema.getOptionDef === "function") {
      return schema.getOptionDef(key) || null;
    }
    for (const def of getGlobalOptionDefs()) {
      if (def.key === key) return def;
    }
    return null;
  }

  function isRoutedRuntimeKey(key) {
    const schema = getSchema();
    if (schema && typeof schema.isRoutedRuntimeKey === "function") {
      return Boolean(schema.isRoutedRuntimeKey(key));
    }
    return typeof key === "string" && FALLBACK_ROUTED_RUNTIME_KEYS.has(key);
  }

  function hasRuntimeConfigActive() {
    const caps = getCapabilities();
    return Boolean(rtModule && caps.apiV2 && caps.hasRuntimeConfig);
  }

  function sectionNeedsRtSnapshot(secId) {
    return Boolean(rtModule && (rtModule.isSectionId(secId) || secId === "startup" || secId === "readonly"));
  }

  function isValidCustomKey(key) {
    const schema = getSchema();
    if (schema && typeof schema.isValidCustomKey === "function") {
      return Boolean(schema.isValidCustomKey(key));
    }
    if (typeof key !== "string" || key.length === 0 || key.length > 64) return false;
    if (key.startsWith("-")) return false;
    return /^[a-z0-9][a-z0-9-]*$/.test(key);
  }

  function isForbiddenCustomKey(key) {
    const schema = getSchema();
    if (schema && typeof schema.isForbiddenCustomKey === "function") {
      return Boolean(schema.isForbiddenCustomKey(key));
    }
    const k = String(key || "").toLowerCase();
    if (k === "rpc" || k.startsWith("rpc-")) return true;
    const forbiddenSubstrs = [
      "passwd",
      "password",
      "secret",
      "token",
      "passkey",
      "credential",
      "cookie",
      "authorization",
    ];
    for (const sub of forbiddenSubstrs) {
      if (k.includes(sub)) return true;
    }
    const segs = k.split("-");
    for (const seg of segs) {
      if (seg === "key" || seg === "keys" || seg === "user") return true;
    }
    return false;
  }

  function isBoolDef(def) {
    return Boolean(def && (def.type === "bool" || def.type === "boolean"));
  }

  function isHeaderDef(def) {
    return Boolean(def && (def.key === "header" || def.type === "headers" || def.type === "headerList" || def.type === "multiline"));
  }

  function getServerOptionValue(def) {
    const key = def.key;
    if (Object.prototype.hasOwnProperty.call(localState.serverOptions, key)) {
      const raw = localState.serverOptions[key];
      if (isBoolDef(def)) {
        return String(raw) === "true" ? "true" : "false";
      }
      return raw === undefined || raw === null ? "" : String(raw);
    }
    if (isBoolDef(def)) {
      const d = def.defaultValue !== undefined ? def.defaultValue : def.default;
      return d === true || String(d) === "true" ? "true" : "false";
    }
    return "";
  }

  function getEffectiveDraftValue(def) {
    if (localState.draftPlane1.has(def.key)) {
      return localState.draftPlane1.get(def.key);
    }
    return getServerOptionValue(def);
  }

  function normalizeForCompare(def, rawValue) {
    if (isBoolDef(def)) {
      return rawValue === true || String(rawValue) === "true" ? "true" : "false";
    }
    if (isHeaderDef(def)) {
      return String(rawValue || "").replace(/\r\n/g, "\n");
    }
    return rawValue === undefined || rawValue === null ? "" : String(rawValue);
  }

  function valuesEqual(def, a, b) {
    const schema = getSchema();
    if (schema && typeof schema.valuesEqual === "function") {
      return Boolean(schema.valuesEqual(def, a, b));
    }
    const na = normalizeForCompare(def, a);
    const nb = normalizeForCompare(def, b);
    if (na === nb) return true;
    if (def && (def.type === "bytesize" || def.type === "byterate")) {
      const parseFn = schema && typeof schema.parseByteSize === "function" ? schema.parseByteSize : null;
      if (parseFn) {
        const ba = na.trim() === "" ? (def.type === "byterate" ? 0 : null) : parseFn(na);
        const bb = nb.trim() === "" ? (def.type === "byterate" ? 0 : null) : parseFn(nb);
        if (ba !== null && bb !== null) {
          return ba === bb;
        }
      }
    }
    return false;
  }

  function matchesSpeedPreset(def, currentVal, presetVal) {
    if (valuesEqual(def, currentVal, presetVal)) return true;
    const cur = String(currentVal === undefined || currentVal === null ? "" : currentVal).trim().toUpperCase();
    if (presetVal === "0" && (cur === "" || cur === "0" || cur === "0B")) return true;
    return false;
  }

  function interpretValidationError(res) {
    if (res === null || res === undefined || res === true || res === "") {
      return null;
    }
    if (typeof res === "string") {
      return makeErrorDesc("", null, res);
    }
    if (typeof res === "object") {
      if (res.valid === true || res.ok === true) return null;
      const errKey = res.errorKey || res.key || "";
      const errParams = res.errorParams || res.params || null;
      const fallback = res.fallback || res.error || res.message || "Invalid option value";
      if (errKey) {
        return makeErrorDesc(errKey, errParams, fallback);
      }
      if (res.fallback || res.error || res.message) {
        return makeErrorDesc("", null, String(res.fallback || res.error || res.message));
      }
      if (res.valid === false || res.ok === false) {
        return makeErrorDesc(i18nKey("settings.invalidOptionValue"), null, "Invalid option value");
      }
    }
    return null;
  }

  function validatePlane1Value(def, value) {
    const schema = getSchema();
    let normalizedValue = value === undefined || value === null ? "" : String(value);

    if (schema && typeof schema.validateOption === "function") {
      const res = schema.validateOption(def, value);
      const errDesc = interpretValidationError(res);
      if (errDesc) {
        return { ok: false, value: "", error: errDesc };
      }
      if (res && typeof res === "object" && res.value !== undefined && res.value !== null) {
        normalizedValue = String(res.value);
      }
    }

    if ((def.redacted || REDACTED_ON_READ_KEYS.has(def.key)) && isRedactedValue(normalizedValue)) {
      return {
        ok: false,
        value: "",
        error: makeErrorDesc(
          i18nKey("opt.err.redactedNotAllowed"),
          null,
          "Replace redacted placeholder with a real value before saving."
        ),
      };
    }

    if (def.key === "seed-time" && normalizedValue.trim() !== "") {
      const trimmed = normalizedValue.trim();
      const n = Number(trimmed);
      if (!Number.isFinite(n) || n < 0) {
        return {
          ok: false,
          value: "",
          error: makeErrorDesc(i18nKey("settings.errSeedTime"), null, "Seed time must be a non-negative number of minutes."),
        };
      }
      normalizedValue = trimmed;
    }

    if (isHeaderDef(def)) {
      const lines = normalizedValue
        .split(/\r?\n/)
        .map((s) => s.trim())
        .filter(Boolean);
      normalizedValue = lines.join("\n");
    } else if (hasControlChars(normalizedValue)) {
      return {
        ok: false,
        value: "",
        error: makeErrorDesc(
          i18nKey("settings.errControlChars"),
          null,
          "Value must not contain control characters or line breaks."
        ),
      };
    }

    return { ok: true, value: normalizedValue, error: null };
  }

  function validateCustomValue(rawVal) {
    const valStr = String(rawVal === undefined || rawVal === null ? "" : rawVal);
    const schema = getSchema();
    if (schema && typeof schema.validateCustomValue === "function") {
      const res = schema.validateCustomValue(valStr, t);
      const errDesc = interpretValidationError(res);
      if (errDesc) {
        return { ok: false, value: "", error: errDesc };
      }
      if (res && typeof res === "object" && res.value !== undefined && res.value !== null) {
        return { ok: true, value: String(res.value), error: null };
      }
      return { ok: true, value: valStr, error: null };
    }
    if (hasControlChars(valStr) || utf8ByteLength(valStr) > 4096) {
      return {
        ok: false,
        value: "",
        error: makeErrorDesc(
          i18nKey("settings.customErrInvalidValue"),
          null,
          "Value must be <= 4096 bytes and contain no line breaks or control characters."
        ),
      };
    }
    return { ok: true, value: valStr, error: null };
  }

  function categoryFallbackTitle(catId) {
    switch (catId) {
      case "files":
        return t("settings.catFiles", null, "Files & Directories");
      case "connections":
        return t("settings.catConnections", null, "Connections & Splitting");
      case "speed":
        return t("settings.catSpeed", null, "Speed & Bandwidth");
      case "network":
        return t("settings.catNetwork", null, "Network, Proxy & TLS");
      case "retries":
        return t("settings.catRetries", null, "Retries & Timeouts");
      case "bt":
        return t("settings.catBt", null, "BitTorrent & Seeding");
      default:
        return String(catId);
    }
  }

  function categoryFallbackDesc(catId) {
    switch (catId) {
      case "files":
        return t("settings.catFilesDesc", null, "Default download paths, temporary directory, renaming, overwrite, and resume behavior.");
      case "connections":
        return t("settings.catConnectionsDesc", null, "Global concurrency, per-server connection caps, and multi-segment split thresholds.");
      case "speed":
        return t("settings.catSpeedDesc", null, "Live global and per-task bandwidth caps (0 = unlimited). Changes apply immediately to active transfers.");
      case "network":
        return t("settings.catNetworkDesc", null, "Default User-Agent, Referer, custom HTTP headers, global proxy override, and TLS certificate verification.");
      case "retries":
        return t("settings.catRetriesDesc", null, "Retry attempts, backoff delay, and network request timeouts (in seconds).");
      case "bt":
        return t("settings.catBtDesc", null, "Sequential piece mode and seeding stop conditions (seed ratio and seed time in minutes).");
      default:
        return "";
    }
  }

  function resolveCategoryTitle(cat) {
    if (cat.labelKey) {
      return t(cat.labelKey, null, categoryFallbackTitle(cat.id));
    }
    return categoryFallbackTitle(cat.id);
  }

  function resolveCategoryDesc(cat) {
    if (cat.descKey) {
      return t(cat.descKey, null, categoryFallbackDesc(cat.id));
    }
    return categoryFallbackDesc(cat.id);
  }

  function getDirtyCountForCategory(catId) {
    let count = 0;
    for (const def of getOptionsForCategory(catId)) {
      if (localState.draftPlane1.has(def.key)) count++;
    }
    return count;
  }

  function getTotalOptionsDirtyCount() {
    return localState.draftPlane1.size + localState.draftCustom.size;
  }

  function getCustomServerEntries() {
    const plane1 = getKnownPlane1Set();
    const ro = getReadOnlyKeySet();
    const entries = [];
    for (const key of Object.keys(localState.serverOptions).sort()) {
      if (plane1.has(key) || ro.has(key) || isRoutedRuntimeKey(key)) continue;
      entries.push([key, String(localState.serverOptions[key] ?? "")]);
    }
    return entries;
  }

  function getMergedCustomKeys() {
    const keys = new Set();
    for (const [k] of getCustomServerEntries()) {
      keys.add(k);
    }
    for (const k of localState.draftCustom.keys()) {
      keys.add(k);
    }
    return Array.from(keys).sort();
  }

  function resetSessionData() {
    optionsLoadSeq++;
    proxyLoadSeq++;
    btBansLoadSeq++;
    taxonomyLoadSeq++;

    localState.loadingOptions = false;
    localState.optionsLoaded = false;
    localState.optionsError = null;
    localState.savingOptions = false;
    localState.serverOptions = {};
    localState.draftPlane1.clear();
    localState.draftCustom.clear();
    localState.fieldErrors.clear();
    localState.remoteChanged.active = false;
    localState.remoteChanged.keys = [];
    localState.customAdd.key = "";
    localState.customAdd.value = "";
    localState.customAdd.error = null;

    localState.proxy.status = SECTION_STATUS.IDLE;
    localState.proxy.serverRules = [];
    localState.proxy.draftRules = [];
    localState.proxy.dirty = false;
    localState.proxy.saving = false;
    localState.proxy.error = null;
    localState.proxy.rowErrors.clear();

    localState.btBans.status = SECTION_STATUS.IDLE;
    localState.btBans.data = null;
    localState.btBans.filter = "";
    localState.btBans.form.prefix = "";
    localState.btBans.form.ttl = "";
    localState.btBans.form.reason = "";
    localState.btBans.form.error = null;
    localState.btBans.error = null;
    localState.btBans.mutating = false;
    localState.btBans.mutatingAction = "";
    localState.btBans.unbanningPrefix = "";

    localState.taxonomy.status = SECTION_STATUS.IDLE;
    localState.taxonomy.categories = [];
    localState.taxonomy.tags = [];
    localState.taxonomy.error = null;
    localState.taxonomy.mutating = false;
    localState.taxonomy.mutatingAction = "";
    resetCategoryFormState();
    localState.taxonomy.tagForm.name = "";
    localState.taxonomy.tagForm.error = null;
  }

  async function loadGlobalOptions(clearDirty) {
    if (!kakera) return;
    const seq = ++optionsLoadSeq;
    localState.loadingOptions = true;
    localState.optionsError = null;
    renderContent();

    try {
      const opts = await kakera.rpcCall("aria2.getGlobalOption", []);
      if (seq !== optionsLoadSeq) return;
      localState.serverOptions = opts && typeof opts === "object" ? Object.assign({}, opts) : {};
      localState.optionsLoaded = true;
      localState.optionsError = null;
      if (clearDirty) {
        localState.draftPlane1.clear();
        localState.draftCustom.clear();
        localState.fieldErrors.clear();
        localState.remoteChanged.active = false;
        localState.remoteChanged.keys = [];
      } else {
        for (const [k, v] of Array.from(localState.draftPlane1.entries())) {
          const def = getOptionDefByKey(k);
          if (def && valuesEqual(def, v, getServerOptionValue(def))) {
            localState.draftPlane1.delete(k);
            localState.fieldErrors.delete(k);
          }
        }
        for (const [k, v] of Array.from(localState.draftCustom.entries())) {
          if (
            Object.prototype.hasOwnProperty.call(localState.serverOptions, k) &&
            String(localState.serverOptions[k]) === String(v)
          ) {
            localState.draftCustom.delete(k);
            localState.fieldErrors.delete(k);
          }
        }
      }
    } catch (err) {
      if (seq !== optionsLoadSeq) return;
      localState.optionsError = makeErrorDesc(
        i18nKey("settings.loadErrorInline"),
        null,
        "Unable to load global options: {message}",
        err
      );
      showError("settings.loadFailed", null, err, "Failed to load global options: {message}");
    } finally {
      if (seq !== optionsLoadSeq) return;
      localState.loadingOptions = false;
      renderRemoteBanner();
      renderNav();
      renderContent();
      renderDirtyBar();
    }
  }

  function isNotImplementedError(err) {
    if (!err) return false;
    if (err.status === 501 || err.httpStatus === 501) return true;
    if (err.code === "not_configured" || err.apiCode === "not_configured") return true;
    const msg = String(err.message || "");
    return /\b501\b|not_configured|not configured|not implemented/i.test(msg);
  }

  function makeProxyRuleModel(r) {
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
  }

  function cloneProxyRules(rules) {
    if (!Array.isArray(rules)) return [];
    return rules.map((r) => makeProxyRuleModel(r));
  }

  function normalizeProxyKind(kind) {
    const k = String(kind || "").toLowerCase().trim();
    if (k === "domain-suffix") return "domain_suffix";
    if (PROXY_KINDS.includes(k)) return k;
    return "domain_suffix";
  }

  function normalizeProxyAction(action) {
    const a = String(action || "").toLowerCase().trim();
    if (PROXY_ACTIONS.includes(a)) return a;
    return "direct";
  }

  function rulesEqual(a, b) {
    if (a.length !== b.length) return false;
    for (let i = 0; i < a.length; i++) {
      if (
        a[i].kind !== b[i].kind ||
        a[i].pattern !== b[i].pattern ||
        a[i].action !== b[i].action ||
        a[i].proxy_url !== b[i].proxy_url ||
        Boolean(a[i].replacingCredentials) !== Boolean(b[i].replacingCredentials)
      ) {
        return false;
      }
    }
    return true;
  }

  async function loadProxyRules(force) {
    const caps = getCapabilities();
    if (!caps.apiV2) {
      localState.proxy.status = SECTION_STATUS.DISABLED;
      localState.proxy.error = null;
      if (localState.activeSection === "proxy-rules") renderContent();
      return;
    }
    if (!force && localState.proxy.status === SECTION_STATUS.LOADING) return;

    const seq = ++proxyLoadSeq;
    localState.proxy.status = SECTION_STATUS.LOADING;
    localState.proxy.error = null;
    if (localState.activeSection === "proxy-rules") renderContent();

    try {
      const data = await kakera.apiFetch("/api/v2/proxy/rules", { method: "GET" });
      if (seq !== proxyLoadSeq) return;
      const rules = cloneProxyRules(data && Array.isArray(data.rules) ? data.rules : []);
      localState.proxy.serverRules = rules;
      localState.proxy.draftRules = cloneProxyRules(rules);
      localState.proxy.dirty = false;
      localState.proxy.rowErrors.clear();
      localState.proxy.status = SECTION_STATUS.READY;
      localState.proxy.error = null;
    } catch (err) {
      if (seq !== proxyLoadSeq) return;
      if (isNotImplementedError(err)) {
        localState.proxy.status = SECTION_STATUS.NOT_IMPLEMENTED;
        localState.proxy.error = null;
      } else {
        localState.proxy.status = SECTION_STATUS.ERROR;
        localState.proxy.error = makeErrorDesc(i18nKey("proxy.loadError"), null, "Proxy rules error: {message}", err);
      }
    } finally {
      if (seq !== proxyLoadSeq) return;
      renderNav();
      if (localState.activeSection === "proxy-rules") renderContent();
    }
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

    if (hasCompression) {
      return groupCount < 8;
    }
    return groupCount === 8;
  }

  function isValidCIDR(raw) {
    const s = String(raw || "").trim();
    if (!s || /\s/.test(s)) return false;
    const parts = s.split("/");
    if (parts.length !== 2) return false;
    const ipStr = parts[0];
    const prefixStr = parts[1];
    if (!/^(0|[1-9]\d{0,2})$/.test(prefixStr)) return false;
    const prefix = Number(prefixStr);
    if (isValidIPv4(ipStr)) {
      return prefix >= 0 && prefix <= 32;
    }
    if (isValidIPv6(ipStr)) {
      return prefix >= 0 && prefix <= 128;
    }
    return false;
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

  function validateProxyUrlInput(rawUrl) {
    const s = String(rawUrl || "").trim();
    if (!s) {
      return makeErrorDesc(i18nKey("proxy.errProxyUrlRequired"), null, "Proxy URL is required when action is Proxy.");
    }
    if (hasControlChars(s) || /\s/.test(s)) {
      return makeErrorDesc(
        i18nKey("proxy.errInvalidProxyUrl"),
        null,
        "Enter a valid proxy URL with scheme and host (http://, https://, socks5://, or socks5h://)."
      );
    }
    const schemeSep = s.indexOf("://");
    if (schemeSep <= 0) {
      return makeErrorDesc(
        i18nKey("proxy.errInvalidProxyScheme"),
        null,
        "Proxy URL must start with http://, https://, socks5://, or socks5h://."
      );
    }
    const scheme = s.slice(0, schemeSep).toLowerCase() + ":";
    if (!ALLOWED_PROXY_SCHEMES.has(scheme)) {
      return makeErrorDesc(
        i18nKey("proxy.errInvalidProxyScheme"),
        null,
        "Proxy URL must start with http://, https://, socks5://, or socks5h://."
      );
    }

    const afterScheme = s.slice(schemeSep + 3);
    const slashIdx = afterScheme.search(/[/?#]/);
    const authority = slashIdx === -1 ? afterScheme : afterScheme.slice(0, slashIdx);
    const atIdx = authority.lastIndexOf("@");
    if (atIdx !== -1) {
      const rawUserinfo = authority.slice(0, atIdx);
      if (/\[redacted\]|\*\*\*/i.test(rawUserinfo)) {
        return makeErrorDesc(
          i18nKey("proxy.errRedactedUrlNotAllowed"),
          null,
          "Placeholder credentials ([REDACTED] or ***) cannot be saved. Enter the actual proxy URL and credentials."
        );
      }
      try {
        const decodedUserinfo = decodeURIComponent(rawUserinfo);
        if (/\[redacted\]|\*\*\*/i.test(decodedUserinfo)) {
          return makeErrorDesc(
            i18nKey("proxy.errRedactedUrlNotAllowed"),
            null,
            "Placeholder credentials ([REDACTED] or ***) cannot be saved. Enter the actual proxy URL and credentials."
          );
        }
      } catch (_) {
        return makeErrorDesc(
          i18nKey("proxy.errInvalidProxyUrl"),
          null,
          "Enter a valid proxy URL with scheme and host (http://, https://, socks5://, or socks5h://)."
        );
      }
    }
    if (isRedactedValue(s)) {
      return makeErrorDesc(
        i18nKey("proxy.errRedactedUrlNotAllowed"),
        null,
        "Placeholder credentials ([REDACTED] or ***) cannot be saved. Enter the actual proxy URL and credentials."
      );
    }

    const hostPort = atIdx === -1 ? authority : authority.slice(atIdx + 1);
    if (!hostPort || hostPort === "[]") {
      return makeErrorDesc(
        i18nKey("proxy.errInvalidProxyUrl"),
        null,
        "Enter a valid proxy URL with scheme and host (http://, https://, socks5://, or socks5h://)."
      );
    }
    const hostPortMatch = hostPort.startsWith("[")
      ? /^\[[^\]]+\](?::(\d+))?$/.exec(hostPort)
      : /^[^:]+(?::(\d+))?$/.exec(hostPort);
    if (!hostPortMatch) {
      return makeErrorDesc(
        i18nKey("proxy.errInvalidProxyUrl"),
        null,
        "Enter a valid proxy URL with scheme and host (http://, https://, socks5://, or socks5h://)."
      );
    }
    if (hostPortMatch[1] !== undefined) {
      const rawPort = Number(hostPortMatch[1]);
      if (!Number.isInteger(rawPort) || rawPort < 1 || rawPort > 65535) {
        return makeErrorDesc(
          i18nKey("proxy.errInvalidProxyUrl"),
          null,
          "Enter a valid proxy URL with scheme and host (http://, https://, socks5://, or socks5h://)."
        );
      }
    }

    // Substitute http:// so WHATWG URL applies strict special-scheme host/IPv6/port parsing to socks5/socks5h.
    let parsed;
    try {
      parsed = new URL("http://" + afterScheme);
    } catch (_) {
      return makeErrorDesc(
        i18nKey("proxy.errInvalidProxyUrl"),
        null,
        "Enter a valid proxy URL with scheme and host (http://, https://, socks5://, or socks5h://)."
      );
    }
    if (!parsed.hostname) {
      return makeErrorDesc(
        i18nKey("proxy.errInvalidProxyUrl"),
        null,
        "Enter a valid proxy URL with scheme and host (http://, https://, socks5://, or socks5h://)."
      );
    }
    if ((parsed.pathname && parsed.pathname !== "/") || parsed.search || parsed.hash) {
      return makeErrorDesc(
        i18nKey("proxy.errProxyUrlNoPath"),
        null,
        "Proxy URL must not contain a path, query string, or fragment."
      );
    }
    return null;
  }

  function validateProxyRule(rule, opts) {
    const preservingCredentials = Boolean(opts && opts.preservingCredentials);
    if (
      hasControlChars(rule.kind) ||
      hasControlChars(rule.pattern) ||
      hasControlChars(rule.action) ||
      hasControlChars(rule.proxy_url)
    ) {
      return makeErrorDesc(i18nKey("proxy.errControlChars"), null, "Rule fields must not contain control characters or line breaks.");
    }
    if (!PROXY_KINDS.includes(rule.kind)) {
      return makeErrorDesc(i18nKey("proxy.errInvalidKind"), null, "Select a valid rule match type.");
    }
    const trimmedPattern = String(rule.pattern || "").trim();
    if (rule.kind === "default") {
      if (trimmedPattern !== "") {
        return makeErrorDesc(i18nKey("proxy.errDefaultPattern"), null, "Pattern must be empty for a default rule.");
      }
    } else if (trimmedPattern === "") {
      return makeErrorDesc(i18nKey("proxy.errPatternRequired"), null, "Pattern is required for this match type.");
    } else if (rule.kind === "cidr" && !isValidCIDR(trimmedPattern)) {
      return makeErrorDesc(i18nKey("proxy.errInvalidCidr"), null, "Enter a valid CIDR prefix (e.g. 10.0.0.0/8 or 2001:db8::/32).");
    } else if (rule.kind === "domain_suffix" && !isValidDomainSuffix(trimmedPattern)) {
      return makeErrorDesc(i18nKey("proxy.errInvalidDomainSuffix"), null, "Enter a valid domain suffix (e.g. example.com).");
    }
    if (!PROXY_ACTIONS.includes(rule.action)) {
      return makeErrorDesc(i18nKey("proxy.errInvalidAction"), null, "Action must be direct or proxy.");
    }
    const trimmedUrl = String(rule.proxy_url || "").trim();
    if (rule.action === "direct") {
      if (trimmedUrl !== "") {
        return makeErrorDesc(i18nKey("proxy.errDirectUrl"), null, "Proxy URL must be empty when action is Direct.");
      }
      return null;
    }
    if (preservingCredentials) {
      if (!trimmedUrl) {
        return makeErrorDesc(i18nKey("proxy.errProxyUrlRequired"), null, "Proxy URL is required when action is Proxy.");
      }
      return null;
    }
    return validateProxyUrlInput(trimmedUrl);
  }

  async function saveProxyRules() {
    if (localState.proxy.saving || !kakera) return;
    localState.proxy.rowErrors.clear();
    let hasErr = false;

    const payloadRules = localState.proxy.draftRules.map((rule, idx) => {
      const preservingCreds = Boolean(
        rule.action === "proxy" &&
          rule.hasSavedCredentials &&
          !rule.replacingCredentials &&
          rule.savedRedactedUrl &&
          rule.proxy_url === rule.savedRedactedUrl
      );
      const normalized = {
        kind: normalizeProxyKind(rule.kind),
        pattern: rule.kind === "default" ? "" : String(rule.pattern || "").trim(),
        action: normalizeProxyAction(rule.action),
        proxy_url:
          rule.action === "direct"
            ? ""
            : preservingCreds
              ? rule.savedRedactedUrl
              : String(rule.proxy_url || "").trim(),
      };
      const errDesc = validateProxyRule(normalized, { preservingCredentials: preservingCreds });
      if (errDesc) {
        localState.proxy.rowErrors.set(idx, errDesc);
        hasErr = true;
      }
      return normalized;
    });

    if (hasErr) {
      showToast("proxy.validationFailed", null, "error", "Please fix invalid proxy rules before saving.");
      renderContent();
      return;
    }

    localState.proxy.saving = true;
    localState.proxy.error = null;
    renderContent();

    try {
      const data = await kakera.apiFetch("/api/v2/proxy/rules", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ rules: payloadRules }),
      });
      const updated = cloneProxyRules(data && Array.isArray(data.rules) ? data.rules : payloadRules);
      localState.proxy.serverRules = updated;
      localState.proxy.draftRules = cloneProxyRules(updated);
      localState.proxy.dirty = false;
      localState.proxy.rowErrors.clear();
      localState.proxy.error = null;
      showToast("proxy.saveSuccess", null, "ok", "Proxy routing rules updated.");
    } catch (err) {
      if (isNotImplementedError(err)) {
        localState.proxy.status = SECTION_STATUS.NOT_IMPLEMENTED;
        localState.proxy.error = null;
      } else {
        localState.proxy.error = makeErrorDesc(i18nKey("proxy.loadError"), null, "Proxy rules error: {message}", err);
        showError("proxy.saveFailed", null, err, "Failed to save proxy rules: {message}");
      }
    } finally {
      localState.proxy.saving = false;
      renderNav();
      if (localState.activeSection === "proxy-rules") renderContent();
    }
  }

  function syncProxyFooterButtons() {
    if (refs.proxyBtnDiscard) {
      refs.proxyBtnDiscard.classList.toggle("hidden", !localState.proxy.dirty);
      refs.proxyBtnDiscard.disabled = localState.proxy.saving;
    }
    if (refs.proxyBtnSave) {
      refs.proxyBtnSave.disabled = !localState.proxy.dirty || localState.proxy.saving;
    }
  }

  function updateProxyDirty() {
    localState.proxy.dirty = !rulesEqual(localState.proxy.draftRules, localState.proxy.serverRules);
    syncProxyFooterButtons();
    renderNav();
  }

  function handlePlane1Change(def, rawValue) {
    const normalized = normalizeForCompare(def, rawValue);
    const serverVal = getServerOptionValue(def);

    if (valuesEqual(def, normalized, serverVal)) {
      localState.draftPlane1.delete(def.key);
      localState.fieldErrors.delete(def.key);
    } else {
      localState.draftPlane1.set(def.key, normalized);
      const check = validatePlane1Value(def, normalized);
      if (!check.ok) {
        localState.fieldErrors.set(def.key, check.error);
      } else {
        localState.fieldErrors.delete(def.key);
      }
    }

    syncFieldVisualState(def.key);
    renderNav();
    renderDirtyBar();
  }

  function syncFieldVisualState(key) {
    const handle = activeFieldHandles.get(key);
    if (!handle) return;
    const isDirty = localState.draftPlane1.has(key);
    const errText = renderDescriptor(localState.fieldErrors.get(key));
    handle.card.classList.toggle("is-dirty", isDirty);
    handle.card.classList.toggle("is-invalid", Boolean(errText));
    if (handle.dirtyBadge) {
      handle.dirtyBadge.classList.toggle("hidden", !isDirty);
    }
    if (handle.resetBtn) {
      handle.resetBtn.classList.toggle("hidden", !isDirty);
    }
    if (handle.errorEl) {
      handle.errorEl.textContent = errText;
      handle.errorEl.classList.toggle("hidden", !errText);
    }
    if (typeof handle.setError === "function") {
      handle.setError(errText);
    }
    if (handle.presetButtons && handle.presetButtons.length > 0) {
      const def = getOptionDefByKey(key);
      const currentVal = def ? getEffectiveDraftValue(def) : "";
      for (const item of handle.presetButtons) {
        const match = def ? matchesSpeedPreset(def, currentVal, item.value) : false;
        item.button.classList.toggle("is-active", match);
      }
    }
  }

  function discardOptionChanges() {
    localState.draftPlane1.clear();
    localState.draftCustom.clear();
    localState.fieldErrors.clear();
    localState.customAdd.error = null;
    renderNav();
    renderContent();
    renderDirtyBar();
  }

  async function saveGlobalOptionChanges() {
    if (localState.savingOptions || !kakera) return;
    const totalDirty = getTotalOptionsDirtyCount();
    if (totalDirty === 0) return;

    const roSet = getReadOnlyKeySet();
    const plane1Set = getKnownPlane1Set();
    localState.fieldErrors.clear();

    let firstInvalidSection = null;
    const patch = {};

    for (const [key, rawVal] of localState.draftPlane1.entries()) {
      if (roSet.has(key) || TASK_ONLY_KEYS.has(key)) continue;
      const def = getOptionDefByKey(key);
      if (!def) continue;
      const check = validatePlane1Value(def, rawVal);
      if (!check.ok) {
        localState.fieldErrors.set(key, check.error);
        if (!firstInvalidSection) firstInvalidSection = def.category || "files";
        continue;
      }
      patch[key] = check.value;
    }

    for (const [key, rawVal] of localState.draftCustom.entries()) {
      if (roSet.has(key) || plane1Set.has(key)) continue;
      if (isRoutedRuntimeKey(key)) {
        localState.fieldErrors.set(
          key,
          makeErrorDesc(
            i18nKey("settings.customErrRouted"),
            null,
            "This option is managed under Daemon Configuration instead of Custom Passthrough."
          )
        );
        if (!firstInvalidSection) firstInvalidSection = "custom";
        continue;
      }
      if (isForbiddenCustomKey(key)) {
        localState.fieldErrors.set(
          key,
          makeErrorDesc(i18nKey("settings.customErrForbidden"), null, "Forbidden security/RPC key is blocked by the server.")
        );
        if (!firstInvalidSection) firstInvalidSection = "custom";
        continue;
      }
      if (!isValidCustomKey(key)) {
        localState.fieldErrors.set(
          key,
          makeErrorDesc(
            i18nKey("settings.customErrInvalidKey"),
            null,
            "Key must be 1–64 lowercase ASCII letters, digits, or hyphens, and cannot start with '-'."
          )
        );
        if (!firstInvalidSection) firstInvalidSection = "custom";
        continue;
      }
      const valCheck = validateCustomValue(rawVal);
      if (!valCheck.ok) {
        localState.fieldErrors.set(key, valCheck.error);
        if (!firstInvalidSection) firstInvalidSection = "custom";
        continue;
      }
      patch[key] = valCheck.value;
    }

    if (localState.fieldErrors.size > 0) {
      if (firstInvalidSection && localState.activeSection !== firstInvalidSection) {
        localState.activeSection = firstInvalidSection;
      }
      renderNav();
      renderContent();
      showToast("settings.validationFailed", null, "error", "Please fix validation errors before saving.");
      return;
    }

    if (Object.keys(patch).length === 0) {
      discardOptionChanges();
      return;
    }

    localState.savingOptions = true;
    suppressRemoteChangeUntil = Date.now() + 4000;
    renderDirtyBar();

    try {
      await kakera.rpcCall("aria2.changeGlobalOption", [patch]);
      showToast(
        "settings.saveSuccess",
        { count: Object.keys(patch).length },
        "ok",
        "Saved " + Object.keys(patch).length + " global option(s)."
      );
      localState.savingOptions = false;
      await loadGlobalOptions(true);
    } catch (err) {
      localState.savingOptions = false;
      suppressRemoteChangeUntil = 0;
      showError("settings.saveFailed", null, err, "Failed to save global options: {message}");
      renderDirtyBar();
    }
  }

  function buildShell() {
    rootEl.replaceChildren();

    const shell = makeEl("div", "settings-shell");

    const header = makeEl("div", "settings-header");
    const headText = makeEl("div", "settings-header-text");
    refs.title = makeEl("h2", "settings-title");
    refs.subtitle = makeEl("p", "settings-subtitle");
    headText.append(refs.title, refs.subtitle);

    const headActions = makeEl("div", "settings-header-actions");
    refs.btnRefresh = makeEl("button", "btn btn-secondary");
    refs.btnRefresh.type = "button";
    refs.btnRefresh.addEventListener("click", () => {
      loadGlobalOptions(false);
      if (localState.activeSection === "proxy-rules") {
        loadProxyRules(true);
      } else if (localState.activeSection === "bt-bans") {
        loadBTBans(true);
      } else if (localState.activeSection === "taxonomy") {
        loadTaxonomySettings(true);
      } else if (localState.activeSection === "automation" && automationModule) {
        automationModule.refreshCurrentTab(true);
      } else if (localState.activeSection === "http-cookies" && cookiesModule) {
        cookiesModule.refresh(true);
      } else if (sectionNeedsRtSnapshot(localState.activeSection)) {
        rtModule.ensureLoaded(true);
      }
    });
    headActions.appendChild(refs.btnRefresh);
    header.append(headText, headActions);

    refs.remoteBanner = makeEl("div", "settings-remote-banner hidden");
    refs.remoteBanner.setAttribute("role", "status");

    const layout = makeEl("div", "settings-layout");
    refs.nav = makeEl("nav", "settings-nav");
    refs.content = makeEl("div", "settings-content");
    layout.append(refs.nav, refs.content);

    refs.dirtyBar = makeEl("div", "settings-dirty-bar hidden");
    refs.dirtyBar.setAttribute("role", "region");

    refs.rtSaveBar = makeEl("div", "rt-save-bar hidden");
    refs.rtSaveBar.setAttribute("role", "region");

    shell.append(header, refs.remoteBanner, layout, refs.dirtyBar, refs.rtSaveBar);
    rootEl.appendChild(shell);
  }

  function renderHeader() {
    if (!refs.title) return;
    refs.title.textContent = t("settings.title", null, "Global Settings");
    refs.subtitle.textContent = t(
      "settings.subtitle",
      null,
      "Edit live global download defaults (diff-only save), manage proxy routing rules, and inspect startup configuration."
    );
    refs.btnRefresh.textContent = t("settings.refresh", null, "Refresh Settings");
    refs.nav.setAttribute("aria-label", t("settings.navAria", null, "Settings categories"));
    refs.dirtyBar.setAttribute("aria-label", t("settings.dirtyBarAria", null, "Unsaved option changes"));
  }

  function renderRemoteBanner() {
    if (!refs.remoteBanner) return;
    if (!localState.remoteChanged.active) {
      refs.remoteBanner.replaceChildren();
      refs.remoteBanner.classList.add("hidden");
      return;
    }
    refs.remoteBanner.replaceChildren();
    refs.remoteBanner.classList.remove("hidden");

    const msgWrap = makeEl("div", "settings-remote-banner-msg");
    msgWrap.appendChild(
      makeEl(
        "strong",
        "",
        t("settings.remoteChangedTitle", null, "Global options were updated remotely by another client or schedule.")
      )
    );
    if (localState.remoteChanged.keys.length > 0) {
      msgWrap.appendChild(
        makeEl(
          "span",
          "settings-remote-banner-keys",
          t(
            "settings.remoteChangedKeys",
            { keys: localState.remoteChanged.keys.join(", ") },
            "Changed keys: " + localState.remoteChanged.keys.join(", ")
          )
        )
      );
    }

    const actions = makeEl("div", "settings-remote-banner-actions");
    const btnReload = makeEl("button", "btn btn-primary btn-sm", t("settings.remoteReload", null, "Reload Settings"));
    btnReload.type = "button";
    btnReload.addEventListener("click", () => {
      loadGlobalOptions(true);
    });

    const btnDismiss = makeEl("button", "btn btn-secondary btn-sm", t("settings.remoteDismiss", null, "Dismiss"));
    btnDismiss.type = "button";
    btnDismiss.addEventListener("click", () => {
      localState.remoteChanged.active = false;
      localState.remoteChanged.keys = [];
      renderRemoteBanner();
    });

    actions.append(btnReload, btnDismiss);
    refs.remoteBanner.append(msgWrap, actions);
  }

  function makeNavItem(id, label, badgeCount) {
    const btn = makeEl("button", "settings-nav-item" + (localState.activeSection === id ? " is-active" : ""));
    btn.type = "button";
    btn.setAttribute("data-settings-section", id);
    btn.setAttribute("aria-current", localState.activeSection === id ? "true" : "false");

    btn.appendChild(makeEl("span", "settings-nav-label", label));
    if (badgeCount > 0) {
      btn.appendChild(makeEl("span", "settings-nav-badge", String(badgeCount)));
    }
    btn.addEventListener("click", () => {
      if (localState.activeSection === id) return;
      localState.activeSection = id;
      renderNav();
      renderContent();
      renderRtSaveBar();
      if (id === "proxy-rules" && (localState.proxy.status === SECTION_STATUS.IDLE || localState.proxy.status === SECTION_STATUS.ERROR)) {
        loadProxyRules(false);
      }
      if (id === "bt-bans" && (localState.btBans.status === SECTION_STATUS.IDLE || localState.btBans.status === SECTION_STATUS.ERROR)) {
        loadBTBans(false);
      }
      if (id === "taxonomy" && (localState.taxonomy.status === SECTION_STATUS.IDLE || localState.taxonomy.status === SECTION_STATUS.ERROR)) {
        loadTaxonomySettings(false);
      }
      if (id === "automation" && automationModule) {
        automationModule.onActivate();
      }
      if (id === "http-cookies" && cookiesModule) {
        cookiesModule.onActivate();
      }
      if (sectionNeedsRtSnapshot(id)) {
        rtModule.ensureLoaded(false);
      }
    });
    return btn;
  }

  function renderNav() {
    if (!refs.nav) return;
    refs.nav.replaceChildren();

    const g1 = makeEl("div", "settings-nav-group");
    g1.appendChild(makeEl("div", "settings-nav-heading", t("settings.navGroupOptions", null, "Runtime Options")));
    for (const cat of getCategories()) {
      g1.appendChild(makeNavItem(cat.id, resolveCategoryTitle(cat), getDirtyCountForCategory(cat.id)));
    }

    let gDaemon = null;
    if (rtModule) {
      gDaemon = makeEl("div", "settings-nav-group");
      const headRow = makeEl("div", "settings-nav-heading rt-nav-heading-row");
      headRow.appendChild(makeEl("span", "", t("settings.navGroupDaemon", null, "Daemon Configuration")));
      const totalRtDirty = typeof rtModule.getDirtyCount === "function" ? rtModule.getDirtyCount() : 0;
      if (totalRtDirty > 0) {
        headRow.appendChild(makeEl("span", "settings-nav-badge", String(totalRtDirty)));
      }
      gDaemon.appendChild(headRow);
      for (const sec of rtModule.SECTIONS) {
        const secDirty = typeof rtModule.getDirtyCount === "function" ? rtModule.getDirtyCount(sec.id) : 0;
        gDaemon.appendChild(makeNavItem(sec.id, t(sec.titleKey, null, sec.title), secDirty));
      }
    }

    const g2 = makeEl("div", "settings-nav-group");
    g2.appendChild(makeEl("div", "settings-nav-heading", t("settings.navGroupAdvanced", null, "Routing & Inspection")));
    g2.appendChild(
      makeNavItem(
        "automation",
        t("settings.navAutomation", null, "Automation (Watch & RSS)"),
        0
      )
    );
    g2.appendChild(
      makeNavItem(
        "taxonomy",
        t("settings.navTaxonomy", null, "Categories & Tags"),
        0
      )
    );
    g2.appendChild(
      makeNavItem(
        "proxy-rules",
        t("settings.navProxyRules", null, "Proxy Routing Rules"),
        localState.proxy.dirty ? 1 : 0
      )
    );
    g2.appendChild(
      makeNavItem(
        "http-cookies",
        t("settings.navHttpCookies", null, "HTTP Cookies (Memory)"),
        0
      )
    );
    g2.appendChild(
      makeNavItem(
        "bt-bans",
        t("settings.navBtBans", null, "BT Anti-Leech Bans"),
        0
      )
    );
    if (!hasRuntimeConfigActive()) {
      g2.appendChild(makeNavItem("readonly", t("settings.navReadonly", null, "Read-Only Runtime Keys"), 0));
    }
    g2.appendChild(
      makeNavItem("custom", t("settings.navCustom", null, "Custom Passthrough"), localState.draftCustom.size)
    );
    g2.appendChild(makeNavItem("startup", t("settings.navStartup", null, "Startup-Only Reference"), 0));

    refs.nav.append(g1);
    if (gDaemon) {
      refs.nav.appendChild(gDaemon);
    }
    refs.nav.appendChild(g2);
  }

  function buildFallbackInputControl(def, initialValue, onChange) {
    const id = "settings-opt-" + def.key;
    if (isBoolDef(def)) {
      const wrap = makeEl("label", "opt-checkbox-label");
      const input = document.createElement("input");
      input.type = "checkbox";
      input.id = id;
      input.checked = String(initialValue) === "true";
      input.addEventListener("change", () => onChange(input.checked ? "true" : "false"));
      wrap.append(input, makeEl("span", "", t("settings.toggleEnabled", null, "Enabled")));
      return {
        element: wrap,
        input,
        setValue: (v) => {
          input.checked = v === true || String(v) === "true";
        },
      };
    }

    if (isHeaderDef(def)) {
      const ta = document.createElement("textarea");
      ta.id = id;
      ta.rows = 4;
      ta.spellcheck = false;
      ta.value = String(initialValue || "");
      ta.placeholder = t("settings.headerPlaceholder", null, "Header-Name: value (one per line)");
      ta.addEventListener("input", () => onChange(ta.value));
      return {
        element: ta,
        input: ta,
        setValue: (v) => {
          ta.value = String(v ?? "");
        },
      };
    }

    const input = document.createElement("input");
    input.id = id;
    if (def.type === "int" || def.type === "integer" || def.type === "float" || def.type === "number" || def.type === "duration_sec" || def.type === "duration_min") {
      input.type = "text";
      input.inputMode = def.type === "float" || def.type === "duration_min" ? "decimal" : "numeric";
    } else {
      input.type = "text";
    }
    input.spellcheck = false;
    input.value = String(initialValue ?? "");
    if (def.placeholder) {
      input.placeholder = String(def.placeholder);
    }
    input.addEventListener("input", () => onChange(input.value));
    return {
      element: input,
      input,
      setValue: (v) => {
        input.value = String(v ?? "");
      },
    };
  }

  function resolveUnitLabel(def) {
    if (def.key === "seed-time") {
      return t("settings.unitMinutes", null, "minutes");
    }
    if (def.key === "retry-wait" || def.key === "timeout" || def.key === "connect-timeout") {
      return t("settings.unitSeconds", null, "seconds");
    }
    if (def.unitKey) {
      return t(def.unitKey, null, def.unit || "");
    }
    return def.unit ? String(def.unit) : "";
  }

  function extractSchemaFieldHandle(built, def, initialValue, onChange) {
    if (!built) {
      return Object.assign(buildFallbackInputControl(def, initialValue, onChange), {
        schemaRendered: false,
      });
    }
    const element = built instanceof Node ? built : built.root || built.el || built.element || null;
    if (!(element instanceof Node)) {
      return Object.assign(buildFallbackInputControl(def, initialValue, onChange), {
        schemaRendered: false,
      });
    }
    const foundInput =
      built.input ||
      built.control ||
      (element.querySelector ? element.querySelector("input, textarea, select") : null);
    return {
      element,
      input: foundInput,
      setValue:
        typeof built.setValue === "function"
          ? built.setValue
          : (val) => {
              if (!foundInput) return;
              if (foundInput.type === "checkbox") {
                foundInput.checked = val === true || String(val) === "true";
              } else {
                foundInput.value = String(val ?? "");
              }
            },
      setError: typeof built.setError === "function" ? built.setError : null,
      schemaRendered: true,
    };
  }

  function buildOptionCard(def) {
    const schema = getSchema();
    const initialVal = getEffectiveDraftValue(def);
    const isDirty = localState.draftPlane1.has(def.key);
    const errText = renderDescriptor(localState.fieldErrors.get(def.key));

    const card = makeEl("div", "opt-card" + (isDirty ? " is-dirty" : "") + (errText ? " is-invalid" : ""));
    card.setAttribute("data-option-key", def.key);

    const onFieldChange = (valOrKey, maybeVal) => {
      const nextVal = maybeVal !== undefined ? maybeVal : valOrKey;
      handlePlane1Change(def, nextVal);
    };

    let fieldHandle = null;
    if (schema && typeof schema.buildOptionField === "function") {
      try {
        const built = schema.buildOptionField(def, initialVal, {
          idPrefix: "settings-opt",
          scope: "G",
          t: t,
          onChange: onFieldChange,
          disabled: false,
          disabledReason: "",
          optional: Boolean(def.allowEmpty || def.defaultValue === ""),
        });
        fieldHandle = extractSchemaFieldHandle(built, def, initialVal, onFieldChange);
      } catch (_) {
        fieldHandle = Object.assign(buildFallbackInputControl(def, initialVal, onFieldChange), {
          schemaRendered: false,
        });
      }
    } else {
      fieldHandle = Object.assign(buildFallbackInputControl(def, initialVal, onFieldChange), {
        schemaRendered: false,
      });
    }

    const head = makeEl("div", "opt-card-head");
    const leftGroup = makeEl("div", "opt-card-title-group");

    if (!fieldHandle.schemaRendered) {
      const labelText = def.labelKey ? t(def.labelKey, null, def.label || def.key) : (def.label || def.key);
      const labelEl = makeEl("label", "opt-label", labelText);
      labelEl.setAttribute("for", "settings-opt-" + def.key);
      leftGroup.append(labelEl, makeEl("code", "opt-key-code", def.key));
    }

    const scopeLabel =
      def.scope === "G"
        ? t("settings.scopeGlobalOnly", null, "Global Only")
        : t("settings.scopeGlobalDefault", null, "Global Default");
    leftGroup.appendChild(makeEl("span", "badge badge-muted", scopeLabel));

    if (!fieldHandle.schemaRendered) {
      const unitLabel = resolveUnitLabel(def);
      if (unitLabel) {
        leftGroup.appendChild(makeEl("span", "opt-unit-badge", unitLabel));
      }
      if (REDACTED_ON_READ_KEYS.has(def.key)) {
        leftGroup.appendChild(makeEl("span", "opt-redacted-tag", t("settings.redactedTag", null, "Redacted on read")));
      }
    }

    const badges = makeEl("div", "opt-card-badges");
    const dirtyBadge = makeEl("span", "badge badge-active" + (isDirty ? "" : " hidden"), t("settings.modifiedBadge", null, "Modified"));
    badges.appendChild(dirtyBadge);

    const resetBtn = makeEl("button", "btn btn-ghost btn-sm" + (isDirty ? "" : " hidden"), t("settings.resetField", null, "Reset"));
    resetBtn.type = "button";
    badges.appendChild(resetBtn);

    head.append(leftGroup, badges);
    card.appendChild(head);

    const controlWrap = makeEl("div", "opt-control-wrap");
    if (def.key === "seed-time" && !fieldHandle.schemaRendered && fieldHandle.element && fieldHandle.element.tagName === "INPUT") {
      const unitRow = makeEl("div", "opt-input-unit-row");
      unitRow.append(fieldHandle.element, makeEl("span", "opt-unit-suffix", t("settings.unitMinutes", null, "minutes")));
      controlWrap.appendChild(unitRow);
    } else {
      controlWrap.appendChild(fieldHandle.element);
    }

    const presetButtons = [];
    if (SPEED_PRESET_KEYS.has(def.key)) {
      const presetsRow = makeEl("div", "opt-presets");
      presetsRow.appendChild(makeEl("span", "opt-presets-label", t("settings.speedPresetsLabel", null, "Quick presets:")));
      for (const preset of SPEED_PRESETS) {
        const btnLabel = preset === "0" ? t("settings.presetUnlimited", null, "Unlimited (0)") : preset;
        const isMatch = matchesSpeedPreset(def, initialVal, preset);
        const pBtn = makeEl("button", "opt-preset-btn" + (isMatch ? " is-active" : ""), btnLabel);
        pBtn.type = "button";
        pBtn.addEventListener("click", () => {
          fieldHandle.setValue(preset);
          handlePlane1Change(def, preset);
        });
        presetButtons.push({ value: preset, button: pBtn });
        presetsRow.appendChild(pBtn);
      }
      controlWrap.appendChild(presetsRow);
    }

    card.appendChild(controlWrap);

    if (!fieldHandle.schemaRendered) {
      const descText = def.descKey ? t(def.descKey, null, def.desc || "") : (def.desc || "");
      if (descText) {
        card.appendChild(makeEl("div", "opt-hint", descText));
      }
    }

    if (def.key === "seed-time") {
      card.appendChild(
        makeEl(
          "div",
          "opt-hint",
          t("settings.seedTimeUnitHint", null, "Unit: minutes (0 disables seeding immediately upon completion; leave blank to keep unset).")
        )
      );
    }

    let errorEl = null;
    if (typeof fieldHandle.setError === "function") {
      if (errText) {
        fieldHandle.setError(errText);
      }
    } else {
      errorEl = makeEl("div", "opt-error" + (errText ? "" : " hidden"), errText);
      card.appendChild(errorEl);
    }

    resetBtn.addEventListener("click", () => {
      const baseVal = getServerOptionValue(def);
      localState.draftPlane1.delete(def.key);
      localState.fieldErrors.delete(def.key);
      fieldHandle.setValue(baseVal);
      syncFieldVisualState(def.key);
      renderNav();
      renderDirtyBar();
    });

    activeFieldHandles.set(def.key, {
      card,
      dirtyBadge,
      resetBtn,
      errorEl,
      setError: fieldHandle.setError,
      presetButtons,
    });

    return card;
  }

  function renderCategorySection(cat) {
    const sec = makeEl("section", "settings-section");

    const head = makeEl("div", "settings-section-head");
    const titleWrap = makeEl("div", "");
    titleWrap.appendChild(makeEl("h3", "settings-section-title", resolveCategoryTitle(cat)));
    const desc = resolveCategoryDesc(cat);
    if (desc) {
      titleWrap.appendChild(makeEl("p", "settings-section-desc", desc));
    }
    head.appendChild(titleWrap);
    sec.appendChild(head);

    if (localState.loadingOptions && !localState.optionsLoaded) {
      sec.appendChild(makeEl("div", "settings-loading", t("settings.loading", null, "Loading global options...")));
      return sec;
    }

    if (localState.optionsError && !localState.optionsLoaded) {
      sec.appendChild(
        makeEl("div", "settings-notice settings-notice--warn", renderDescriptor(localState.optionsError))
      );
      return sec;
    }

    if (cat.id === "network") {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "settings.networkRedactionNotice",
            null,
            "Sensitive values in referer, header, and all-proxy are redacted by the daemon when read. Unmodified fields are never re-submitted when saving—only options you explicitly change are included in the patch."
          )
        )
      );
    }

    const defs = getOptionsForCategory(cat.id);
    if (defs.length === 0) {
      sec.appendChild(makeEl("div", "settings-empty", t("settings.noOptionsInCategory", null, "No global options registered in this category.")));
      return sec;
    }

    const list = makeEl("div", "opt-list");
    for (const def of defs) {
      list.appendChild(buildOptionCard(def));
    }
    sec.appendChild(list);
    return sec;
  }

  function proxyKindLabel(kind) {
    switch (kind) {
      case "domain_suffix":
        return t("proxy.kindDomainSuffix", null, "Domain Suffix");
      case "keyword":
        return t("proxy.kindKeyword", null, "Keyword");
      case "cidr":
        return t("proxy.kindCidr", null, "CIDR");
      case "default":
        return t("proxy.kindDefault", null, "Default (Catch-All)");
      default:
        return String(kind);
    }
  }

  function proxyActionLabel(action) {
    switch (action) {
      case "direct":
        return t("proxy.actionDirect", null, "Direct");
      case "proxy":
        return t("proxy.actionProxy", null, "Proxy");
      default:
        return String(action);
    }
  }

  function proxyPatternPlaceholder(kind) {
    switch (kind) {
      case "domain_suffix":
        return t("proxy.placeholderDomain", null, "e.g. example.com");
      case "keyword":
        return t("proxy.placeholderKeyword", null, "e.g. cdn");
      case "cidr":
        return t("proxy.placeholderCidr", null, "e.g. 10.0.0.0/8");
      case "default":
        return t("proxy.placeholderDefault", null, "(matches all remaining hosts)");
      default:
        return "";
    }
  }

  function renderProxyRulesSection() {
    const sec = makeEl("section", "settings-section");

    const head = makeEl("div", "settings-section-head");
    const titleWrap = makeEl("div", "");
    titleWrap.appendChild(makeEl("h3", "settings-section-title", t("proxy.title", null, "Proxy Routing Rules (Live API v2)")));
    titleWrap.appendChild(
      makeEl(
        "p",
        "settings-section-desc",
        t("proxy.subtitle", null, "Configure priority-ordered domain, keyword, CIDR, and default proxy routing rules applied live without restarting.")
      )
    );
    const headActions = makeEl("div", "settings-section-actions");
    const caps = getCapabilities();
    if (caps.apiV2) {
      const btnReload = makeEl("button", "btn btn-secondary btn-sm", t("proxy.reload", null, "Reload Rules"));
      btnReload.type = "button";
      btnReload.disabled = localState.proxy.status === SECTION_STATUS.LOADING || localState.proxy.saving;
      btnReload.addEventListener("click", () => loadProxyRules(true));
      headActions.appendChild(btnReload);
    }
    head.append(titleWrap, headActions);
    sec.appendChild(head);

    if (!caps.apiV2 || localState.proxy.status === SECTION_STATUS.DISABLED) {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "proxy.apiV2Disabled",
            null,
            "Live proxy routing rules require Native API v2 (/api/v2/proxy/rules), which is currently disabled on this daemon."
          )
        )
      );
      return sec;
    }

    if (localState.proxy.status === SECTION_STATUS.NOT_IMPLEMENTED) {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "proxy.notConfigured",
            null,
            "Dynamic proxy routing rule store is not enabled on this daemon (501 Not Implemented). Static proxy.all_proxy / proxy.no_proxy settings can still be configured in YAML."
          )
        )
      );
      return sec;
    }

    if (localState.proxy.status === SECTION_STATUS.LOADING) {
      sec.appendChild(makeEl("div", "settings-loading", t("proxy.loading", null, "Loading proxy routing rules...")));
      return sec;
    }

    if (localState.proxy.error) {
      sec.appendChild(
        makeEl("div", "settings-notice settings-notice--warn", renderDescriptor(localState.proxy.error))
      );
    }

    sec.appendChild(
      makeEl(
        "div",
        "settings-notice settings-notice--info",
        t(
          "proxy.orderAndRedactHint",
          null,
          "Rules are evaluated from top to bottom (first match wins). Saved proxy credentials are preserved automatically when reordering or editing other rules; click \"Replace URL\" on a rule to change its credentials."
        )
      )
    );

    const list = makeEl("div", "proxy-list");
    if (localState.proxy.draftRules.length === 0) {
      list.appendChild(makeEl("div", "settings-empty", t("proxy.empty", null, "No proxy routing rules configured. Click \"+ Add Rule\" to create one.")));
    } else {
      localState.proxy.draftRules.forEach((rule, idx) => {
        const rowErrText = renderDescriptor(localState.proxy.rowErrors.get(idx));
        const row = makeEl("div", "proxy-row" + (rowErrText ? " is-invalid" : ""));
        const grid = makeEl("div", "proxy-row-grid");
        const rowErrEl = makeEl("div", "proxy-row-error" + (rowErrText ? "" : " hidden"), rowErrText);

        const clearRowError = () => {
          localState.proxy.rowErrors.delete(idx);
          row.classList.remove("is-invalid");
          rowErrEl.textContent = "";
          rowErrEl.classList.add("hidden");
        };

        grid.appendChild(makeEl("span", "proxy-rank", "#" + (idx + 1)));

        const kindCell = makeEl("div", "proxy-cell");
        const kindId = "proxy-kind-" + idx;
        const kindLbl = makeEl("label", "", t("proxy.colKind", null, "Match Kind"));
        kindLbl.setAttribute("for", kindId);
        const kindSel = document.createElement("select");
        kindSel.id = kindId;
        kindSel.className = "select-control";
        for (const k of PROXY_KINDS) {
          const opt = document.createElement("option");
          opt.value = k;
          opt.textContent = proxyKindLabel(k);
          if (rule.kind === k) opt.selected = true;
          kindSel.appendChild(opt);
        }
        kindSel.addEventListener("change", () => {
          rule.kind = kindSel.value;
          if (rule.kind === "default") {
            rule.pattern = "";
          }
          localState.proxy.rowErrors.delete(idx);
          updateProxyDirty();
          renderContent();
        });
        kindCell.append(kindLbl, kindSel);

        const patCell = makeEl("div", "proxy-cell");
        const patId = "proxy-pattern-" + idx;
        const patLbl = makeEl("label", "", t("proxy.colPattern", null, "Pattern"));
        patLbl.setAttribute("for", patId);
        const patInput = document.createElement("input");
        patInput.type = "text";
        patInput.id = patId;
        patInput.spellcheck = false;
        patInput.disabled = rule.kind === "default";
        patInput.value = rule.kind === "default" ? "" : rule.pattern;
        patInput.placeholder = proxyPatternPlaceholder(rule.kind);
        patInput.addEventListener("input", () => {
          rule.pattern = patInput.value;
          clearRowError();
          updateProxyDirty();
        });
        patCell.append(patLbl, patInput);

        const actCell = makeEl("div", "proxy-cell");
        const actId = "proxy-action-" + idx;
        const actLbl = makeEl("label", "", t("proxy.colAction", null, "Action"));
        actLbl.setAttribute("for", actId);
        const actSel = document.createElement("select");
        actSel.id = actId;
        actSel.className = "select-control";
        for (const a of PROXY_ACTIONS) {
          const opt = document.createElement("option");
          opt.value = a;
          opt.textContent = proxyActionLabel(a);
          if (rule.action === a) opt.selected = true;
          actSel.appendChild(opt);
        }
        actSel.addEventListener("change", () => {
          rule.action = actSel.value;
          if (rule.action === "direct") {
            rule.proxy_url = "";
            rule.replacingCredentials = false;
          } else if (rule.hasSavedCredentials && rule.savedRedactedUrl) {
            rule.proxy_url = rule.savedRedactedUrl;
            rule.replacingCredentials = false;
          }
          localState.proxy.rowErrors.delete(idx);
          updateProxyDirty();
          renderContent();
        });
        actCell.append(actLbl, actSel);

        const urlCell = makeEl("div", "proxy-cell");
        const urlId = "proxy-url-" + idx;
        const isLockedSaved = Boolean(
          rule.action === "proxy" && rule.hasSavedCredentials && !rule.replacingCredentials
        );

        if (isLockedSaved) {
          const urlLbl = makeEl("span", "proxy-cell-label", t("proxy.colProxyUrl", null, "Proxy URL"));
          const lockedBox = makeEl("div", "proxy-locked-box");
          const lockedUrl = makeEl("code", "proxy-locked-url", rule.proxy_url);
          lockedUrl.setAttribute("dir", "ltr");
          lockedUrl.title = rule.proxy_url;

          const lockedMeta = makeEl("div", "proxy-locked-meta");
          const savedBadge = makeEl(
            "span",
            "proxy-saved-badge",
            t("proxy.credentialsSavedBadge", null, "Credentials saved")
          );
          savedBadge.title = t(
            "proxy.redactedUrlHint",
            null,
            "Credentials in this Proxy URL are redacted by the server on read."
          );
          lockedMeta.appendChild(savedBadge);

          const btnReplace = makeEl(
            "button",
            "btn btn-secondary btn-sm proxy-replace-btn",
            t("proxy.replaceUrlBtn", null, "Replace URL")
          );
          btnReplace.type = "button";
          btnReplace.addEventListener("click", () => {
            rule.replacingCredentials = true;
            rule.proxy_url = "";
            localState.proxy.rowErrors.delete(idx);
            updateProxyDirty();
            renderContent();
            if (rootEl) {
              const revealed = rootEl.querySelector("#" + urlId);
              if (revealed && typeof revealed.focus === "function") {
                revealed.focus();
              }
            }
          });
          lockedMeta.appendChild(btnReplace);

          lockedBox.append(lockedUrl, lockedMeta);
          urlCell.append(urlLbl, lockedBox);
        } else {
          const urlLbl = makeEl("label", "", t("proxy.colProxyUrl", null, "Proxy URL"));
          urlLbl.setAttribute("for", urlId);
          const urlInput = document.createElement("input");
          urlInput.type = "text";
          urlInput.id = urlId;
          urlInput.spellcheck = false;
          urlInput.autocomplete = "off";
          urlInput.disabled = rule.action === "direct";
          urlInput.value = rule.action === "direct" ? "" : rule.proxy_url;
          urlInput.placeholder =
            rule.action === "direct"
              ? t("proxy.placeholderDirect", null, "(direct connection)")
              : rule.hasSavedCredentials && rule.replacingCredentials
                ? t("proxy.placeholderReplaceUrl", null, "Enter new proxy URL (e.g. http://user:pass@host:8080)")
                : t("proxy.placeholderProxyUrl", null, "http://127.0.0.1:8080");
          urlInput.addEventListener("input", () => {
            rule.proxy_url = urlInput.value;
            clearRowError();
            updateProxyDirty();
          });

          if (rule.action === "proxy" && rule.hasSavedCredentials && rule.replacingCredentials) {
            const replaceRow = makeEl("div", "proxy-replace-row");
            const btnKeep = makeEl(
              "button",
              "btn btn-ghost btn-sm proxy-keep-btn",
              t("proxy.keepExistingBtn", null, "Keep existing")
            );
            btnKeep.type = "button";
            btnKeep.addEventListener("click", () => {
              rule.replacingCredentials = false;
              rule.proxy_url = rule.savedRedactedUrl;
              localState.proxy.rowErrors.delete(idx);
              updateProxyDirty();
              renderContent();
            });
            replaceRow.append(urlInput, btnKeep);
            urlCell.append(urlLbl, replaceRow);
          } else {
            urlCell.append(urlLbl, urlInput);
          }
        }

        const actionsCell = makeEl("div", "proxy-row-actions");

        const btnUp = makeEl("button", "btn btn-secondary btn-sm", t("proxy.moveUp", null, "Up"));
        btnUp.type = "button";
        btnUp.disabled = idx === 0;
        btnUp.title = t("proxy.moveUpTitle", null, "Move rule up (higher priority)");
        btnUp.addEventListener("click", () => {
          if (idx === 0) return;
          const tmp = localState.proxy.draftRules[idx - 1];
          localState.proxy.draftRules[idx - 1] = localState.proxy.draftRules[idx];
          localState.proxy.draftRules[idx] = tmp;
          localState.proxy.rowErrors.clear();
          updateProxyDirty();
          renderContent();
        });

        const btnDown = makeEl("button", "btn btn-secondary btn-sm", t("proxy.moveDown", null, "Down"));
        btnDown.type = "button";
        btnDown.disabled = idx === localState.proxy.draftRules.length - 1;
        btnDown.title = t("proxy.moveDownTitle", null, "Move rule down (lower priority)");
        btnDown.addEventListener("click", () => {
          if (idx >= localState.proxy.draftRules.length - 1) return;
          const tmp = localState.proxy.draftRules[idx + 1];
          localState.proxy.draftRules[idx + 1] = localState.proxy.draftRules[idx];
          localState.proxy.draftRules[idx] = tmp;
          localState.proxy.rowErrors.clear();
          updateProxyDirty();
          renderContent();
        });

        const btnDel = makeEl("button", "btn btn-danger btn-sm", t("proxy.deleteRule", null, "Delete"));
        btnDel.type = "button";
        btnDel.addEventListener("click", () => {
          localState.proxy.draftRules.splice(idx, 1);
          localState.proxy.rowErrors.clear();
          updateProxyDirty();
          renderContent();
        });

        actionsCell.append(btnUp, btnDown, btnDel);
        grid.append(kindCell, patCell, actCell, urlCell, actionsCell);
        row.appendChild(grid);

        if (rule.action === "proxy" && rule.hasSavedCredentials && rule.replacingCredentials) {
          row.appendChild(
            makeEl(
              "div",
              "proxy-row-hint",
              t(
                "proxy.replaceUrlHint",
                null,
                "Replacing saved credentials for this rule. Click \"Keep existing\" to retain the stored credentials."
              )
            )
          );
        }

        row.appendChild(rowErrEl);

        list.appendChild(row);
      });
    }
    sec.appendChild(list);

    const footer = makeEl("div", "proxy-footer");
    const leftActs = makeEl("div", "settings-section-actions");
    const btnAdd = makeEl("button", "btn btn-secondary", t("proxy.addRule", null, "+ Add Rule"));
    btnAdd.type = "button";
    btnAdd.addEventListener("click", () => {
      localState.proxy.draftRules.push(
        makeProxyRuleModel({
          kind: "domain_suffix",
          pattern: "",
          action: "proxy",
          proxy_url: "",
          hasSavedCredentials: false,
          savedRedactedUrl: "",
          replacingCredentials: false,
        })
      );
      updateProxyDirty();
      renderContent();
    });
    leftActs.appendChild(btnAdd);

    const rightActs = makeEl("div", "settings-section-actions");
    const btnDiscard = makeEl(
      "button",
      "btn btn-secondary" + (localState.proxy.dirty ? "" : " hidden"),
      t("proxy.discard", null, "Discard")
    );
    btnDiscard.type = "button";
    btnDiscard.disabled = localState.proxy.saving;
    btnDiscard.addEventListener("click", () => {
      localState.proxy.draftRules = cloneProxyRules(localState.proxy.serverRules);
      localState.proxy.rowErrors.clear();
      updateProxyDirty();
      renderContent();
    });
    rightActs.appendChild(btnDiscard);

    const btnSave = makeEl(
      "button",
      "btn btn-primary",
      localState.proxy.saving ? t("proxy.saving", null, "Saving...") : t("proxy.save", null, "Save Rules")
    );
    btnSave.type = "button";
    btnSave.disabled = !localState.proxy.dirty || localState.proxy.saving;
    btnSave.addEventListener("click", saveProxyRules);
    rightActs.appendChild(btnSave);

    refs.proxyBtnDiscard = btnDiscard;
    refs.proxyBtnSave = btnSave;

    footer.append(leftActs, rightActs);
    sec.appendChild(footer);
    return sec;
  }

  function getReadOnlyDescriptors() {
    const schema = getSchema();
    if (schema && Array.isArray(schema.READONLY_KEYS) && schema.READONLY_KEYS.length > 0) {
      return schema.READONLY_KEYS.map((item) =>
        typeof item === "string" ? { key: item } : item
      ).filter((item) => item && item.key);
    }
    return FALLBACK_READONLY_KEYS;
  }

  function navigateToSection(id) {
    if (!isValidSectionId(id)) return;
    localState.activeSection = id;
    renderNav();
    renderContent();
    renderRtSaveBar();
    if (id === "proxy-rules" && (localState.proxy.status === SECTION_STATUS.IDLE || localState.proxy.status === SECTION_STATUS.ERROR)) {
      loadProxyRules(false);
    }
    if (id === "bt-bans" && (localState.btBans.status === SECTION_STATUS.IDLE || localState.btBans.status === SECTION_STATUS.ERROR)) {
      loadBTBans(false);
    }
    if (id === "automation" && automationModule) {
      automationModule.onActivate();
    }
    if (id === "http-cookies" && cookiesModule) {
      cookiesModule.onActivate();
    }
    if (sectionNeedsRtSnapshot(id)) {
      rtModule.ensureLoaded(false);
    }
  }

  function renderReadOnlySection() {
    const sec = makeEl("section", "settings-section");

    if (hasRuntimeConfigActive()) {
      sec.setAttribute("data-rt-readonly-guide", "true");
      const head = makeEl("div", "settings-section-head");
      const titleWrap = makeEl("div", "");
      titleWrap.appendChild(makeEl("h3", "settings-section-title", t("settings.readonlyGuideTitle", null, "Read-Only Runtime Keys Moved")));
      titleWrap.appendChild(
        makeEl(
          "p",
          "settings-section-desc",
          t(
            "settings.readonlyGuideDesc",
            null,
            "These 8 settings are now editable live under Daemon Configuration. The legacy read-only list is shown only when Native API v2 runtime configuration is unavailable."
          )
        )
      );
      head.appendChild(titleWrap);
      sec.appendChild(head);

      const list = makeEl("div", "settings-readonly-list");
      for (const item of getReadOnlyDescriptors()) {
        const card = makeEl("div", "settings-readonly-item");
        card.setAttribute("data-rt-readonly-map", item.key);
        const mapRow = makeEl("div", "settings-readonly-map-row");
        mapRow.appendChild(makeEl("code", "opt-key-code", item.key));
        mapRow.appendChild(makeEl("span", "settings-readonly-arrow", "\u2192"));
        mapRow.appendChild(makeEl("code", "opt-key-code", item.rtKey || item.key));
        card.appendChild(mapRow);

        if (item.labelKey) {
          card.appendChild(makeEl("div", "opt-label", t(item.labelKey, null, item.label || item.key)));
        }
        if (item.descKey) {
          card.appendChild(makeEl("div", "opt-hint", t(item.descKey, null, item.desc || "")));
        }

        if (item.rtSection) {
          const actions = makeEl("div", "settings-readonly-actions");
          const btn = makeEl(
            "button",
            "btn btn-secondary btn-xs",
            t("settings.readonlyGuideOpen", null, "Open in Daemon Configuration")
          );
          btn.type = "button";
          btn.setAttribute("data-rt-readonly-jump", item.rtSection);
          btn.addEventListener("click", () => navigateToSection(item.rtSection));
          actions.appendChild(btn);
          card.appendChild(actions);
        }
        list.appendChild(card);
      }
      sec.appendChild(list);
      return sec;
    }

    const head = makeEl("div", "settings-section-head");
    const titleWrap = makeEl("div", "");
    titleWrap.appendChild(makeEl("h3", "settings-section-title", t("settings.readonlyTitle", null, "Read-Only Runtime Keys (Plane 2)")));
    titleWrap.appendChild(
      makeEl(
        "p",
        "settings-section-desc",
        t(
          "settings.readonlySubtitle",
          null,
          "These startup-configured values are exposed by aria2.getGlobalOption for inspection only. They cannot be modified over RPC and are never submitted in option patches."
        )
      )
    );
    head.appendChild(titleWrap);
    sec.appendChild(head);

    if (localState.loadingOptions && !localState.optionsLoaded) {
      sec.appendChild(makeEl("div", "settings-loading", t("settings.loading", null, "Loading global options...")));
      return sec;
    }

    const list = makeEl("div", "settings-readonly-list");
    for (const item of getReadOnlyDescriptors()) {
      const card = makeEl("div", "settings-readonly-item");
      const cardHead = makeEl("div", "settings-readonly-head");
      cardHead.appendChild(makeEl("code", "opt-key-code", item.key));
      const headBadges = makeEl("div", "opt-card-badges");
      if (item.groupKey) {
        headBadges.appendChild(makeEl("span", "badge badge-active", t(item.groupKey, null, item.group || "")));
      }
      headBadges.appendChild(makeEl("span", "badge badge-muted", t("settings.readonlyBadge", null, "Read-Only (Startup Config)")));
      cardHead.appendChild(headBadges);
      card.appendChild(cardHead);

      if (item.labelKey) {
        card.appendChild(makeEl("div", "opt-label", t(item.labelKey, null, item.label || item.key)));
      }
      if (item.descKey) {
        card.appendChild(makeEl("div", "opt-hint", t(item.descKey, null, item.desc || "")));
      }

      const present = Object.prototype.hasOwnProperty.call(localState.serverOptions, item.key);
      const valEl = makeEl(
        "div",
        present ? "settings-readonly-val" : "settings-readonly-val is-unset",
        present ? String(localState.serverOptions[item.key]) : t("settings.readonlyNotEmitted", null, "Not configured / inactive")
      );
      card.appendChild(valEl);
      list.appendChild(card);
    }

    sec.appendChild(list);
    return sec;
  }

  function validateNewCustomEntry(rawKey, rawValue) {
    const key = String(rawKey || "").trim();
    if (!key) {
      return makeErrorDesc(i18nKey("settings.customErrEmptyKey"), null, "Please enter a custom option key.");
    }
    const roSet = getReadOnlyKeySet();
    if (roSet.has(key)) {
      return makeErrorDesc(
        i18nKey("settings.customErrReadonly"),
        null,
        "This key is a read-only startup configuration key and cannot be changed at runtime."
      );
    }
    const plane1Set = getKnownPlane1Set();
    if (plane1Set.has(key)) {
      return makeErrorDesc(
        i18nKey("settings.customErrPlane1"),
        null,
        "This is a built-in Plane-1 option. Please edit it in its standard category instead."
      );
    }
    if (isRoutedRuntimeKey(key)) {
      return makeErrorDesc(
        i18nKey("settings.customErrRouted"),
        null,
        "This option is managed under Daemon Configuration instead of Custom Passthrough."
      );
    }
    if (isForbiddenCustomKey(key)) {
      return makeErrorDesc(
        i18nKey("settings.customErrForbidden"),
        null,
        "Forbidden security/RPC key is blocked by the server."
      );
    }
    if (!isValidCustomKey(key)) {
      return makeErrorDesc(
        i18nKey("settings.customErrInvalidKey"),
        null,
        "Key must be 1–64 lowercase ASCII letters, digits, or hyphens, and cannot start with '-'."
      );
    }
    const valCheck = validateCustomValue(rawValue);
    if (!valCheck.ok) {
      return valCheck.error;
    }
    return null;
  }

  function renderCustomSection() {
    const sec = makeEl("section", "settings-section");

    const head = makeEl("div", "settings-section-head");
    const titleWrap = makeEl("div", "");
    titleWrap.appendChild(makeEl("h3", "settings-section-title", t("settings.customTitle", null, "Custom Passthrough Options (Plane 3)")));
    titleWrap.appendChild(
      makeEl(
        "p",
        "settings-section-desc",
        t(
          "settings.customSubtitle",
          null,
          "Inspect and set safe non-first-class passthrough keys (lowercase [a-z0-9-], max 64 chars). Sensitive credential and rpc-* keys are rejected."
        )
      )
    );
    head.appendChild(titleWrap);
    sec.appendChild(head);

    const addBox = makeEl("form", "settings-custom-add");
    const addRow = makeEl("div", "settings-custom-add-row");

    const keyField = makeEl("div", "settings-custom-field");
    const keyLbl = makeEl("label", "", t("settings.customKeyLabel", null, "Option Key"));
    keyLbl.setAttribute("for", "settings-custom-new-key");
    const keyInput = document.createElement("input");
    keyInput.type = "text";
    keyInput.id = "settings-custom-new-key";
    keyInput.spellcheck = false;
    keyInput.value = localState.customAdd.key;
    keyInput.placeholder = t("settings.customKeyPlaceholder", null, "e.g. my-custom-flag");
    keyField.append(keyLbl, keyInput);

    const valField = makeEl("div", "settings-custom-field");
    const valLbl = makeEl("label", "", t("settings.customValLabel", null, "Value"));
    valLbl.setAttribute("for", "settings-custom-new-val");
    const valInput = document.createElement("input");
    valInput.type = "text";
    valInput.id = "settings-custom-new-val";
    valInput.spellcheck = false;
    valInput.value = localState.customAdd.value;
    valInput.placeholder = t("settings.customValPlaceholder", null, "Value");
    valField.append(valLbl, valInput);

    const btnAdd = makeEl("button", "btn btn-secondary", t("settings.customAddBtn", null, "Stage Option"));
    btnAdd.type = "submit";

    addRow.append(keyField, valField, btnAdd);
    addBox.appendChild(addRow);

    const addErrText = renderDescriptor(localState.customAdd.error);
    const addErrEl = makeEl("div", "opt-error" + (addErrText ? "" : " hidden"), addErrText);
    addBox.appendChild(addErrEl);

    const syncAddError = () => {
      const trimmed = keyInput.value.trim();
      if (trimmed) {
        const liveErr = validateNewCustomEntry(trimmed, valInput.value);
        localState.customAdd.error = liveErr;
        const msg = renderDescriptor(liveErr);
        addErrEl.textContent = msg;
        addErrEl.classList.toggle("hidden", !msg);
      } else {
        localState.customAdd.error = null;
        addErrEl.textContent = "";
        addErrEl.classList.add("hidden");
      }
    };

    keyInput.addEventListener("input", () => {
      localState.customAdd.key = keyInput.value;
      syncAddError();
    });

    valInput.addEventListener("input", () => {
      localState.customAdd.value = valInput.value;
      if (keyInput.value.trim() || localState.customAdd.error) {
        syncAddError();
      }
    });

    addBox.addEventListener("submit", (evt) => {
      evt.preventDefault();
      const key = keyInput.value.trim();
      const val = valInput.value;
      const err = validateNewCustomEntry(key, val);
      if (err) {
        localState.customAdd.error = err;
        addErrEl.textContent = renderDescriptor(err);
        addErrEl.classList.remove("hidden");
        return;
      }
      localState.customAdd.key = "";
      localState.customAdd.value = "";
      localState.customAdd.error = null;
      if (
        Object.prototype.hasOwnProperty.call(localState.serverOptions, key) &&
        String(localState.serverOptions[key]) === val
      ) {
        localState.draftCustom.delete(key);
        localState.fieldErrors.delete(key);
      } else {
        localState.draftCustom.set(key, val);
        localState.fieldErrors.delete(key);
      }
      renderNav();
      renderContent();
      renderDirtyBar();
    });

    sec.appendChild(addBox);

    const keys = getMergedCustomKeys();
    if (keys.length === 0) {
      sec.appendChild(
        makeEl("div", "settings-empty", t("settings.customEmpty", null, "No custom passthrough options currently set."))
      );
      return sec;
    }

    const list = makeEl("div", "settings-custom-list");
    for (const key of keys) {
      const hasServer = Object.prototype.hasOwnProperty.call(localState.serverOptions, key);
      const serverVal = hasServer ? String(localState.serverOptions[key]) : "";
      const isDirty = localState.draftCustom.has(key);
      const curVal = isDirty ? localState.draftCustom.get(key) : serverVal;
      const rowErrText = renderDescriptor(localState.fieldErrors.get(key));

      const row = makeEl("div", "settings-custom-row" + (isDirty ? " is-dirty" : "") + (rowErrText ? " is-invalid" : ""));
      const keyWrap = makeEl("div", "opt-card-title-group");
      keyWrap.appendChild(makeEl("code", "opt-key-code", key));
      if (!hasServer) {
        keyWrap.appendChild(makeEl("span", "badge badge-active", t("settings.customNewBadge", null, "New")));
      } else if (isDirty) {
        keyWrap.appendChild(makeEl("span", "badge badge-active", t("settings.modifiedBadge", null, "Modified")));
      }

      const inputWrap = makeEl("div", "opt-control-wrap");
      const valEdit = document.createElement("input");
      valEdit.type = "text";
      valEdit.spellcheck = false;
      valEdit.value = curVal;
      valEdit.setAttribute("aria-label", key);
      const rowErrEl = makeEl("div", "opt-error" + (rowErrText ? "" : " hidden"), rowErrText);
      valEdit.addEventListener("input", () => {
        const next = valEdit.value;
        if (hasServer && next === serverVal) {
          localState.draftCustom.delete(key);
          localState.fieldErrors.delete(key);
        } else {
          localState.draftCustom.set(key, next);
          const valCheck = validateCustomValue(next);
          if (!valCheck.ok) {
            localState.fieldErrors.set(key, valCheck.error);
          } else {
            localState.fieldErrors.delete(key);
          }
        }
        const liveErrMsg = renderDescriptor(localState.fieldErrors.get(key));
        rowErrEl.textContent = liveErrMsg;
        rowErrEl.classList.toggle("hidden", !liveErrMsg);
        row.classList.toggle("is-dirty", localState.draftCustom.has(key));
        row.classList.toggle("is-invalid", Boolean(liveErrMsg));
        renderNav();
        renderDirtyBar();
      });
      inputWrap.append(valEdit, rowErrEl);

      const rowActs = makeEl("div", "settings-custom-row-actions");
      if (!hasServer) {
        const btnRemove = makeEl("button", "btn btn-danger btn-sm", t("settings.customRemoveStaged", null, "Remove"));
        btnRemove.type = "button";
        btnRemove.addEventListener("click", () => {
          localState.draftCustom.delete(key);
          localState.fieldErrors.delete(key);
          renderNav();
          renderContent();
          renderDirtyBar();
        });
        rowActs.appendChild(btnRemove);
      } else if (isDirty) {
        const btnReset = makeEl("button", "btn btn-secondary btn-sm", t("settings.resetField", null, "Reset"));
        btnReset.type = "button";
        btnReset.addEventListener("click", () => {
          localState.draftCustom.delete(key);
          localState.fieldErrors.delete(key);
          renderNav();
          renderContent();
          renderDirtyBar();
        });
        rowActs.appendChild(btnReset);
      }

      row.append(keyWrap, inputWrap, rowActs);
      list.appendChild(row);
    }

    sec.appendChild(list);
    return sec;
  }

  function getStartupOnlyGroups() {
    const schema = getSchema();
    if (schema && Array.isArray(schema.STARTUP_ONLY_GROUPS) && schema.STARTUP_ONLY_GROUPS.length > 0) {
      return schema.STARTUP_ONLY_GROUPS.map((g, idx) => ({
        id: g.id || g.key || "group-" + idx,
        titleKey: g.titleKey || g.groupKey || g.labelKey || "",
        descKey: g.descKey || "",
        title: g.title || g.label || g.prefix || g.id || ("Group " + (idx + 1)),
        prefix: g.prefix || "",
        desc: g.desc || g.description || "",
        keys:
          Array.isArray(g.items) && g.items.length > 0
            ? g.items
            : Array.isArray(g.keys)
              ? g.keys
              : Array.isArray(g.fields)
                ? g.fields
                : [],
      }));
    }
    return FALLBACK_STARTUP_GROUPS.map((g) => ({
      id: g.id,
      titleKey: "opt.startup.storage.title",
      descKey: "opt.startup.storage.desc",
      title: g.prefix,
      prefix: g.prefix,
      desc: "",
      keys: g.items || g.keys || [],
    }));
  }

  function resolveStartupItemNote(item) {
    let raw = "";
    if (item.defaultValueKey) {
      raw = t(item.defaultValueKey, null, item.defaultValue || "");
    } else {
      raw = item.defaultValue || item.note || item.default || item.desc || "";
    }
    raw = String(raw || "").trim();
    if (raw.length >= 2 && raw.startsWith("(") && raw.endsWith(")")) {
      const inner = raw.slice(1, -1).trim();
      if (inner && !inner.includes("(") && !inner.includes(")")) {
        raw = inner;
      }
    }
    return raw;
  }

  function renderStartupGroupsList(host) {
    host.replaceChildren();
    const q = localState.startupFilter.trim().toLowerCase();
    const groups = getStartupOnlyGroups();
    let matchedCount = 0;

    for (const group of groups) {
      const titleText = group.titleKey ? t(group.titleKey, null, group.title) : group.title;
      const descText = group.descKey ? t(group.descKey, null, group.desc) : group.desc;
      const normalizedItems = group.keys.map((item) => {
        if (typeof item === "string") return { name: item, note: "", rawDefault: "", startupOnly: false };
        if (item && typeof item === "object") {
          return {
            name: item.key || item.name || String(item),
            note: resolveStartupItemNote(item),
            rawDefault: item.defaultValue || item.note || item.default || "",
            startupOnly: Boolean(item.startupOnly),
          };
        }
        return { name: String(item), note: "", rawDefault: "", startupOnly: false };
      });

      const enrichedItems = normalizedItems.map((it) => {
        const live = rtModule && typeof rtModule.getReadOnlyInfo === "function" ? rtModule.getReadOnlyInfo(it.name) : null;
        let liveText = "";
        if (live) {
          if (typeof live.value === "boolean") {
            liveText = live.value ? "true" : "false";
          } else if (live.value === "") {
            liveText =
              it.name === "storage.state_dir"
                ? t("opt.startup.valPlatformDefault", null, "platform default")
                : t("settings.readonlyNotEmitted", null, "Not configured / inactive");
          } else {
            liveText = String(live.value);
          }
        }
        return { item: it, live, liveText };
      });

      const filteredItems = q
        ? enrichedItems.filter(({ item: it, liveText }) => {
            const hay = (titleText + " " + group.prefix + " " + it.name + " " + it.note + " " + it.rawDefault + " " + liveText).toLowerCase();
            return hay.includes(q);
          })
        : enrichedItems;

      if (q && filteredItems.length === 0) continue;
      matchedCount++;

      const details = makeEl("details", "settings-startup-group");
      details.open = localState.startupExpanded || Boolean(q);

      const summary = makeEl("summary", "settings-startup-summary");
      summary.appendChild(makeEl("span", "", titleText));
      const right = makeEl("div", "opt-card-badges");
      if (group.prefix && group.prefix !== titleText) {
        right.appendChild(makeEl("code", "opt-key-code", group.prefix));
      }
      right.appendChild(
        makeEl("span", "badge badge-muted", t("settings.startupRestartBadge", null, "Restart Required"))
      );
      summary.appendChild(right);

      const body = makeEl("div", "settings-startup-body");
      if (descText) {
        body.appendChild(makeEl("p", "settings-startup-desc", descText));
      }
      const itemsList = makeEl("div", "settings-startup-items");
      for (const { item, live, liveText } of filteredItems) {
        const row = makeEl("div", "settings-startup-item");
        row.setAttribute("data-startup-key", item.name);
        const rowHead = makeEl("div", "settings-startup-item-head");
        rowHead.appendChild(makeEl("code", "opt-key-code", item.name));
        const badges = makeEl("div", "opt-card-badges");
        badges.appendChild(
          makeEl(
            "span",
            item.startupOnly ? "badge badge-info" : "badge badge-muted",
            item.startupOnly
              ? t("settings.startupOnlyBadge", null, "Startup Only")
              : t("settings.startupRestartBadge", null, "Restart Required")
          )
        );
        if (live) {
          const srcBadge = makeEl(
            "span",
            "badge rt-source-badge " + live.sourceCls,
            t(live.sourceLabelKey, null, live.sourceLabel)
          );
          srcBadge.setAttribute("data-rt-source", live.source);
          badges.appendChild(srcBadge);
        } else {
          badges.appendChild(makeEl("span", "badge badge-muted", t("settings.startupDefaultBadge", null, "Default")));
        }
        rowHead.appendChild(badges);
        row.appendChild(rowHead);

        const valEl = makeEl(
          "div",
          live ? "settings-startup-val" : "settings-startup-val is-default",
          live
            ? liveText
            : t("settings.startupDefaultValue", { value: item.note }, "Default: " + item.note)
        );
        valEl.setAttribute("dir", "auto");
        row.appendChild(valEl);
        itemsList.appendChild(row);
      }
      body.appendChild(itemsList);
      details.append(summary, body);
      host.appendChild(details);
    }

    if (matchedCount === 0) {
      host.appendChild(
        makeEl("div", "settings-empty", t("settings.startupNoMatch", null, "No startup configuration keys match your filter."))
      );
    }
  }

  function renderStartupSection() {
    const sec = makeEl("section", "settings-section");

    const head = makeEl("div", "settings-section-head");
    const titleWrap = makeEl("div", "");
    titleWrap.appendChild(
      makeEl("h3", "settings-section-title", t("settings.startupTitle", null, "Startup-Only Configuration Reference"))
    );
    titleWrap.appendChild(
      makeEl(
        "p",
        "settings-section-desc",
        t(
          "settings.startupSubtitle",
          null,
          "These settings are configured via YAML config file, KAKERA_* environment variables, or CLI flags and require restarting the daemon."
        )
      )
    );
    head.appendChild(titleWrap);
    sec.appendChild(head);

    const toolbar = makeEl("div", "settings-startup-toolbar");
    const searchInput = document.createElement("input");
    searchInput.type = "search";
    searchInput.className = "settings-startup-search";
    searchInput.value = localState.startupFilter;
    searchInput.placeholder = t("settings.startupSearchPlaceholder", null, "Filter startup keys (e.g. state_dir, db_name, auto_resume)...");
    searchInput.setAttribute("aria-label", t("settings.startupSearchAria", null, "Filter startup configuration keys"));

    const groupsHost = makeEl("div", "settings-startup-groups");

    const btnToggleAll = makeEl(
      "button",
      "btn btn-secondary btn-sm",
      localState.startupExpanded
        ? t("settings.startupCollapseAll", null, "Collapse All")
        : t("settings.startupExpandAll", null, "Expand All")
    );
    btnToggleAll.type = "button";
    btnToggleAll.addEventListener("click", () => {
      localState.startupExpanded = !localState.startupExpanded;
      btnToggleAll.textContent = localState.startupExpanded
        ? t("settings.startupCollapseAll", null, "Collapse All")
        : t("settings.startupExpandAll", null, "Expand All");
      renderStartupGroupsList(groupsHost);
    });

    searchInput.addEventListener("input", () => {
      localState.startupFilter = searchInput.value;
      renderStartupGroupsList(groupsHost);
    });

    toolbar.append(searchInput, btnToggleAll);
    sec.append(toolbar, groupsHost);
    renderStartupGroupsList(groupsHost);
    return sec;
  }

  const BT_BAN_MIN_TTL_NS = 1e9;
  const BT_BAN_MAX_TTL_NS = 720 * 3600e9;
  const BT_BAN_MAX_REASON_BYTES = 128;
  const BT_BAN_DURATION_UNIT_NS = Object.freeze({
    ns: 1,
    us: 1e3,
    "\u00b5s": 1e3,
    "\u03bcs": 1e3,
    ms: 1e6,
    s: 1e9,
    m: 60e9,
    h: 3600e9,
  });

  function hasBTBansControlChar(raw) {
    const str = String(raw);
    for (let i = 0; i < str.length; i++) {
      const code = str.charCodeAt(i);
      if (code < 0x20 || code === 0x7f) return true;
    }
    return false;
  }

  function parseIPv6Groups(ip) {
    const str = String(ip);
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
    if (left.length !== 8) return null;
    return left;
  }

  function isIPv4MappedGroups(groups) {
    return (
      Array.isArray(groups) &&
      groups.length === 8 &&
      groups[0] === 0 &&
      groups[1] === 0 &&
      groups[2] === 0 &&
      groups[3] === 0 &&
      groups[4] === 0 &&
      groups[5] === 0xffff
    );
  }

  function parseBTBanDurationNs(raw) {
    if (typeof raw !== "string") return null;
    const s = raw;
    if (!s || hasBTBansControlChar(s) || s.startsWith("-") || /\s/.test(s)) return null;
    const body = s.startsWith("+") ? s.slice(1) : s;
    if (!body || body === "0") return null;
    const tokenRE = /(\d+(?:\.\d+)?|\.\d+)(ns|us|\u00b5s|\u03bcs|ms|s|m|h)/g;
    let total = 0;
    let lastIndex = 0;
    let match;
    while ((match = tokenRE.exec(body)) !== null) {
      if (match.index !== lastIndex) return null;
      lastIndex = tokenRE.lastIndex;
      const num = Number(match[1]);
      const mult = BT_BAN_DURATION_UNIT_NS[match[2]];
      if (!Number.isFinite(num) || !mult) return null;
      total += num * mult;
    }
    if (lastIndex !== body.length || !Number.isFinite(total)) return null;
    return total;
  }

  function validateManualBanPrefix(raw) {
    if (typeof raw !== "string" || !raw) {
      return makeErrorDesc(i18nKey("btBans.errPrefixRequired"), null, "Enter an IP address or CIDR prefix to ban.");
    }
    if (raw.trim() !== raw || hasBTBansControlChar(raw) || /\s/.test(raw)) {
      return makeErrorDesc(
        i18nKey("btBans.errPrefixPadding"),
        null,
        "Prefix must not have leading/trailing whitespace or control characters."
      );
    }
    if (raw.includes("%")) {
      return makeErrorDesc(i18nKey("btBans.errPrefixZone"), null, "IPv6 zone identifiers are not allowed.");
    }
    const slashIdx = raw.indexOf("/");
    if (slashIdx === -1) {
      if (isValidIPv4(raw) || parseIPv6Groups(raw)) return null;
      return makeErrorDesc(i18nKey("btBans.errPrefixInvalid"), null, "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix.");
    }
    const parts = raw.split("/");
    if (parts.length !== 2 || !/^(0|[1-9]\d{0,2})$/.test(parts[1])) {
      return makeErrorDesc(i18nKey("btBans.errPrefixInvalid"), null, "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix.");
    }
    const ipStr = parts[0];
    const bits = Number(parts[1]);
    if (isValidIPv4(ipStr)) {
      if (bits > 32) {
        return makeErrorDesc(
          i18nKey("btBans.errPrefixInvalid"),
          null,
          "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix."
        );
      }
      if (bits !== 32) {
        return makeErrorDesc(
          i18nKey("btBans.errPrefixRange"),
          null,
          "Manual bans only support a single IP, IPv4 /32, or IPv6 /64-/128. Use Static Blocked CIDRs for broader ranges."
        );
      }
      return null;
    }
    const groups = parseIPv6Groups(ipStr);
    if (!groups) {
      return makeErrorDesc(i18nKey("btBans.errPrefixInvalid"), null, "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix.");
    }
    if (bits > 128) {
      return makeErrorDesc(
        i18nKey("btBans.errPrefixInvalid"),
        null,
        "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix."
      );
    }
    if (isIPv4MappedGroups(groups)) {
      if (bits !== 128) {
        return makeErrorDesc(
          i18nKey("btBans.errPrefixRange"),
          null,
          "Manual bans only support a single IP, IPv4 /32, or IPv6 /64-/128. Use Static Blocked CIDRs for broader ranges."
        );
      }
      return null;
    }
    if (bits < 64) {
      return makeErrorDesc(
        i18nKey("btBans.errPrefixRange"),
        null,
        "Manual bans only support a single IP, IPv4 /32, or IPv6 /64-/128. Use Static Blocked CIDRs for broader ranges."
      );
    }
    return null;
  }

  function validateManualBanForm(form) {
    const prefix = form && typeof form.prefix === "string" ? form.prefix : "";
    const prefixErr = validateManualBanPrefix(prefix);
    if (prefixErr) return { ok: false, payload: null, error: prefixErr };

    const payload = { prefix };

    const ttlRaw = String(form && form.ttl !== undefined && form.ttl !== null ? form.ttl : "").trim();
    if (ttlRaw) {
      if (hasBTBansControlChar(ttlRaw)) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(i18nKey("btBans.errControlChars"), null, "Fields must not contain control characters."),
        };
      }
      const ns = parseBTBanDurationNs(ttlRaw);
      if (ns === null || ns < BT_BAN_MIN_TTL_NS || ns > BT_BAN_MAX_TTL_NS) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(
            i18nKey("btBans.errTtlRange"),
            null,
            "TTL must be a Go duration between 1s and 720h (e.g. 30m, 24h), or blank for default."
          ),
        };
      }
      payload.ttl = ttlRaw;
    }

    const reasonRaw = String(form && form.reason !== undefined && form.reason !== null ? form.reason : "").trim();
    if (reasonRaw) {
      if (hasBTBansControlChar(reasonRaw)) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(i18nKey("btBans.errControlChars"), null, "Fields must not contain control characters."),
        };
      }
      if (utf8ByteLength(reasonRaw) > BT_BAN_MAX_REASON_BYTES) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(
            i18nKey("btBans.errReasonTooLong"),
            { max: BT_BAN_MAX_REASON_BYTES },
            "Reason must be at most " + BT_BAN_MAX_REASON_BYTES + " UTF-8 bytes."
          ),
        };
      }
      payload.reason = reasonRaw;
    }

    return { ok: true, payload, error: null };
  }

  function normalizeBTBansResponse(raw) {
    const toNonNegInt = (v) => {
      const n = Number(v);
      return Number.isFinite(n) && n > 0 ? Math.trunc(n) : 0;
    };
    return {
      bt_enabled: Boolean(raw && raw.bt_enabled),
      anti_leech_enabled: Boolean(raw && raw.anti_leech_enabled),
      mode: raw && typeof raw.mode === "string" ? raw.mode : "",
      static_blocked_count: toNonNegInt(raw && raw.static_blocked_count),
      subscribed_cidr_count: toNonNegInt(raw && raw.subscribed_cidr_count),
      subscribed_peer_id_count: toNonNegInt(raw && raw.subscribed_peer_id_count),
      subscribed_client_name_count: toNonNegInt(raw && raw.subscribed_client_name_count),
      stall_paused_count: toNonNegInt(raw && raw.stall_paused_count),
      bans: raw && Array.isArray(raw.bans) ? raw.bans.filter((b) => b && typeof b === "object") : [],
      rule_subscriptions:
        raw && Array.isArray(raw.rule_subscriptions)
          ? raw.rule_subscriptions.filter((s) => s && typeof s === "object")
          : [],
    };
  }

  function getBTRuleSubStatus(sub) {
    if (sub && sub.last_error) {
      return {
        kind: "error",
        badgeClass: "bt-bans-badge--error",
        label: t("btBans.subs.statusError", null, "Error"),
        errorText: String(sub.last_error),
      };
    }
    if (sub && sub.not_modified) {
      return {
        kind: "not_modified",
        badgeClass: "bt-bans-badge--not-modified",
        label: t("btBans.subs.statusNotModified", null, "Not Modified"),
        errorText: "",
      };
    }
    if (sub && sub.last_success_at) {
      return {
        kind: "ok",
        badgeClass: "bt-bans-badge--ok",
        label: t("btBans.subs.statusOk", null, "OK"),
        errorText: "",
      };
    }
    return {
      kind: "pending",
      badgeClass: "bt-bans-badge--pending",
      label: t("btBans.subs.statusPending", null, "Pending"),
      errorText: "",
    };
  }

  function getBTBanModeLabel(data) {
    if (!data || !data.bt_enabled || !data.mode) return "—";
    if (data.mode === "ban") return t("btBans.modeBan", null, "Ban");
    if (data.mode === "log_only") return t("btBans.modeLogOnly", null, "Log Only");
    return data.mode;
  }

  function getBTBanSourceLabel(src) {
    switch (src) {
      case "auto":
        return t("btBans.source.auto", null, "Auto");
      case "manual":
        return t("btBans.source.manual", null, "Manual");
      default:
        return src ? String(src) : "--";
    }
  }

  function getBTBanReasonLabel(reason) {
    switch (reason) {
      case "peer_id":
        return t("btBans.reason.peerId", null, "Peer ID");
      case "client_name":
        return t("btBans.reason.clientName", null, "Client Name");
      case "progress_rewind":
        return t("btBans.reason.progressRewind", null, "Progress Rewind");
      case "progress_stall":
        return t("btBans.reason.progressStall", null, "Progress Stall");
      case "excessive_upload":
        return t("btBans.reason.excessiveUpload", null, "Excessive Upload");
      case "manual":
        return t("btBans.reason.manual", null, "Manual");
      default:
        return reason ? String(reason) : "--";
    }
  }

  function formatBTBanBytes(bytes) {
    const n = Math.max(0, Number(bytes) || 0);
    if (kakera && typeof kakera.formatBytes === "function") {
      return kakera.formatBytes(n);
    }
    return String(n) + " B";
  }

  function formatBTBanTimestamp(ts) {
    if (!ts) return "--";
    if (kakera && typeof kakera.formatTimestamp === "function") {
      return kakera.formatTimestamp(ts);
    }
    const dt = new Date(String(ts));
    if (Number.isNaN(dt.getTime())) return "--";
    return dt.toISOString();
  }

  function formatRemainingTTL(expiresAtRaw) {
    if (!expiresAtRaw) return { text: "--", title: "", expired: false };
    const raw = String(expiresAtRaw);
    const dt = new Date(raw);
    if (Number.isNaN(dt.getTime())) return { text: "--", title: raw, expired: false };
    const diffMs = dt.getTime() - Date.now();
    if (diffMs <= 0) {
      return { text: t("btBans.expired", null, "Expired"), title: raw, expired: true };
    }
    const totalSec = Math.ceil(diffMs / 1000);
    const days = Math.floor(totalSec / 86400);
    const hours = Math.floor((totalSec % 86400) / 3600);
    const mins = Math.floor((totalSec % 3600) / 60);
    const secs = totalSec % 60;
    let rel;
    if (days > 0) {
      rel = days + "d " + hours + "h";
    } else if (hours > 0) {
      rel = hours + "h " + mins + "m";
    } else if (mins > 0) {
      rel = mins + "m " + secs + "s";
    } else {
      rel = secs + "s";
    }
    return { text: rel + " · " + formatBTBanTimestamp(raw), title: raw, expired: false };
  }

  function truncateInfoHash(hash) {
    const str = hash ? String(hash) : "";
    if (!str) return "--";
    if (str.length <= 16) return str;
    return str.slice(0, 12) + "\u2026";
  }

  function btBanMatchesFilter(entry, queryLower) {
    if (!queryLower) return true;
    const fields = [
      entry.prefix,
      entry.reason,
      entry.rule,
      entry.client_name,
      entry.info_hash,
      entry.peer_id,
    ];
    for (const val of fields) {
      if (val && String(val).toLowerCase().includes(queryLower)) {
        return true;
      }
    }
    return false;
  }

  function applyBTBansErrorStatus(err) {
    if (!err) return false;
    if (err.status === 404) {
      localState.btBans.status = SECTION_STATUS.DISABLED;
      localState.btBans.data = null;
      localState.btBans.error = null;
      return true;
    }
    if (err.status === 401) {
      localState.btBans.status = SECTION_STATUS.AUTH;
      localState.btBans.data = null;
      localState.btBans.error = null;
      return true;
    }
    if (isNotImplementedError(err)) {
      localState.btBans.status = SECTION_STATUS.NOT_IMPLEMENTED;
      localState.btBans.data = null;
      localState.btBans.error = null;
      return true;
    }
    return false;
  }

  async function loadBTBans(force, opts) {
    const preserveError = Boolean(opts && opts.preserveError);
    const caps = getCapabilities();
    if (!caps.apiV2) {
      localState.btBans.status = SECTION_STATUS.DISABLED;
      localState.btBans.data = null;
      localState.btBans.error = null;
      if (localState.activeSection === "bt-bans") renderContent();
      return;
    }
    if (!force && localState.btBans.status === SECTION_STATUS.LOADING) return;
    if (localState.btBans.mutating) return;

    const seq = ++btBansLoadSeq;
    localState.btBans.status = SECTION_STATUS.LOADING;
    if (!preserveError) {
      localState.btBans.error = null;
    }
    if (localState.activeSection === "bt-bans") renderContent();

    try {
      const data = await kakera.apiFetch("/api/v2/bt/bans", { method: "GET" });
      if (seq !== btBansLoadSeq) return;
      localState.btBans.data = normalizeBTBansResponse(data);
      localState.btBans.status = SECTION_STATUS.READY;
      if (!preserveError) {
        localState.btBans.error = null;
      }
    } catch (err) {
      if (seq !== btBansLoadSeq) return;
      if (!applyBTBansErrorStatus(err)) {
        localState.btBans.status = SECTION_STATUS.ERROR;
        localState.btBans.error = makeErrorDesc(
          i18nKey("btBans.loadError"),
          null,
          "Failed to load BT anti-leech bans: {message}",
          err
        );
      }
    } finally {
      if (seq !== btBansLoadSeq) return;
      if (localState.activeSection === "bt-bans") renderContent();
    }
  }

  async function submitManualBTBan() {
    if (localState.btBans.mutating) return;
    const data = localState.btBans.data;
    if (!data || !data.bt_enabled || !data.anti_leech_enabled) return;

    const check = validateManualBanForm(localState.btBans.form);
    if (!check.ok) {
      localState.btBans.form.error = check.error;
      if (btBansRefs.formErrorEl) {
        btBansRefs.formErrorEl.textContent = renderDescriptor(check.error);
        btBansRefs.formErrorEl.classList.remove("hidden");
      } else if (localState.activeSection === "bt-bans") {
        renderContent();
      }
      return;
    }

    const seq = btBansLoadSeq;
    localState.btBans.mutating = true;
    localState.btBans.mutatingAction = "ban";
    localState.btBans.form.error = null;
    localState.btBans.error = null;
    if (localState.activeSection === "bt-bans") renderContent();

    try {
      await kakera.apiFetch("/api/v2/bt/bans", {
        method: "POST",
        body: check.payload,
      });
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      localState.btBans.form.prefix = "";
      localState.btBans.form.ttl = "";
      localState.btBans.form.reason = "";
      localState.btBans.form.error = null;
      showToast("btBans.toastBanned", { prefix: check.payload.prefix }, "ok", "Banned " + check.payload.prefix);
      await loadBTBans(true);
    } catch (err) {
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      if (applyBTBansErrorStatus(err)) {
        if (localState.activeSection === "bt-bans") renderContent();
        return;
      }
      localState.btBans.form.error = makeErrorDesc(
        i18nKey("btBans.banError"),
        null,
        "Manual ban failed: {message}",
        err
      );
      if (err && (err.status === 409 || err.code === "illegal_state")) {
        await loadBTBans(true);
        return;
      }
      if (localState.activeSection === "bt-bans") renderContent();
    }
  }

  async function unbanBTPrefix(prefix) {
    if (localState.btBans.mutating || !prefix) return;
    const seq = btBansLoadSeq;
    localState.btBans.mutating = true;
    localState.btBans.mutatingAction = "unban";
    localState.btBans.unbanningPrefix = prefix;
    localState.btBans.error = null;
    if (localState.activeSection === "bt-bans") renderContent();

    try {
      const res = await kakera.apiFetch("/api/v2/bt/bans?prefix=" + encodeURIComponent(prefix), {
        method: "DELETE",
      });
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      localState.btBans.unbanningPrefix = "";
      if (res && res.removed === false) {
        showToast("btBans.toastAlreadyRemoved", { prefix }, "info", prefix + " was already removed.");
      } else {
        showToast("btBans.toastUnbanned", { prefix }, "ok", "Unbanned " + prefix);
      }
      await loadBTBans(true);
    } catch (err) {
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      localState.btBans.unbanningPrefix = "";
      if (applyBTBansErrorStatus(err)) {
        if (localState.activeSection === "bt-bans") renderContent();
        return;
      }
      localState.btBans.error = makeErrorDesc(
        i18nKey("btBans.unbanError"),
        null,
        "Unban failed: {message}",
        err
      );
      if (err && (err.status === 409 || err.code === "illegal_state")) {
        await loadBTBans(true, { preserveError: true });
        return;
      }
      if (localState.activeSection === "bt-bans") renderContent();
    }
  }

  async function clearAllBTBans() {
    const data = localState.btBans.data;
    if (localState.btBans.mutating || !data || !data.bt_enabled || !data.anti_leech_enabled || data.bans.length === 0) {
      return;
    }
    const seq = btBansLoadSeq;
    let confirmed = false;
    if (kakera && typeof kakera.confirm === "function") {
      confirmed = await kakera.confirm({
        titleKey: "btBans.confirmClearTitle",
        titleFallback: "Clear All Dynamic Bans?",
        messageKey: "btBans.confirmClearMessage",
        messageParams: { count: data.bans.length },
        messageFallback: "This will remove all " + data.bans.length + " active dynamic and manual bans. Static blocked_cidrs remain in effect.",
        confirmKey: "btBans.confirmClearBtn",
        confirmFallback: "Clear All",
        danger: true,
      });
    }
    if (!confirmed || seq !== btBansLoadSeq || localState.btBans.mutating) return;

    localState.btBans.mutating = true;
    localState.btBans.mutatingAction = "clear";
    localState.btBans.error = null;
    if (localState.activeSection === "bt-bans") renderContent();

    try {
      const res = await kakera.apiFetch("/api/v2/bt/bans?all=true", {
        method: "DELETE",
      });
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      const cleared = Math.max(0, Number(res && res.cleared) || 0);
      showToast("btBans.toastCleared", { count: cleared }, "ok", "Cleared " + cleared + " ban(s).");
      await loadBTBans(true);
    } catch (err) {
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      if (applyBTBansErrorStatus(err)) {
        if (localState.activeSection === "bt-bans") renderContent();
        return;
      }
      localState.btBans.error = makeErrorDesc(
        i18nKey("btBans.clearError"),
        null,
        "Clear all bans failed: {message}",
        err
      );
      if (err && (err.status === 409 || err.code === "illegal_state")) {
        await loadBTBans(true, { preserveError: true });
        return;
      }
      if (localState.activeSection === "bt-bans") renderContent();
    }
  }

  async function refreshBTRules() {
    const data = localState.btBans.data;
    if (
      localState.btBans.mutating ||
      !data ||
      !data.bt_enabled ||
      !data.anti_leech_enabled ||
      data.rule_subscriptions.length === 0
    ) {
      return;
    }
    const seq = btBansLoadSeq;
    localState.btBans.mutating = true;
    localState.btBans.mutatingAction = "refresh_rules";
    localState.btBans.error = null;
    if (localState.activeSection === "bt-bans") renderContent();

    try {
      const res = await kakera.apiFetch("/api/v2/bt/rules/refresh", {
        method: "POST",
      });
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      const cidrs = Math.max(0, Number(res && res.subscribed_cidr_count) || 0);
      const patterns =
        Math.max(0, Number(res && res.subscribed_peer_id_count) || 0) +
        Math.max(0, Number(res && res.subscribed_client_name_count) || 0);
      const subs = res && Array.isArray(res.rule_subscriptions) ? res.rule_subscriptions : [];
      const errCount = subs.filter((s) => s && typeof s === "object" && s.last_error).length;
      if (errCount > 0) {
        showToast(
          "btBans.toastRulesRefreshedWarn",
          { cidrs, patterns, errors: errCount },
          "warn",
          "Refreshed rules (" + cidrs + " CIDRs, " + patterns + " patterns; " + errCount + " feed error(s))."
        );
      } else {
        showToast(
          "btBans.toastRulesRefreshed",
          { cidrs, patterns },
          "ok",
          "Refreshed rules (" + cidrs + " CIDRs, " + patterns + " patterns)."
        );
      }
      await loadBTBans(true);
    } catch (err) {
      if (seq !== btBansLoadSeq) return;
      localState.btBans.mutating = false;
      localState.btBans.mutatingAction = "";
      if (applyBTBansErrorStatus(err)) {
        if (localState.activeSection === "bt-bans") renderContent();
        return;
      }
      localState.btBans.error = makeErrorDesc(
        i18nKey("btBans.refreshRulesError"),
        null,
        "Refresh external rules failed: {message}",
        err
      );
      if (err && (err.status === 409 || err.code === "illegal_state")) {
        await loadBTBans(true, { preserveError: true });
        return;
      }
      if (localState.activeSection === "bt-bans") renderContent();
    }
  }

  function renderBTRuleSubscriptionsPanel(data, canMutate) {
    const subs = Array.isArray(data.rule_subscriptions) ? data.rule_subscriptions : [];
    const panel = makeEl("div", "bt-bans-subs");
    panel.setAttribute("data-bt-rule-subs-panel", "true");

    const head = makeEl("div", "bt-bans-subs-head");
    head.appendChild(makeEl("h4", "bt-bans-form-title", t("btBans.subs.title", null, "External Rule Subscriptions")));

    const isRefreshing = localState.btBans.mutating && localState.btBans.mutatingAction === "refresh_rules";
    const btnRefreshRules = makeEl(
      "button",
      "btn btn-secondary btn-sm",
      isRefreshing
        ? t("btBans.refreshingRules", null, "Refreshing...")
        : t("btBans.refreshRules", null, "Refresh Rules")
    );
    btnRefreshRules.type = "button";
    btnRefreshRules.setAttribute("data-bt-rules-refresh", "true");
    btnRefreshRules.disabled = !canMutate || localState.btBans.mutating || subs.length === 0;
    btnRefreshRules.addEventListener("click", () => refreshBTRules());
    head.appendChild(btnRefreshRules);
    panel.appendChild(head);

    if (subs.length === 0) {
      panel.appendChild(
        makeEl(
          "p",
          "bt-bans-subs-empty",
          t("btBans.subs.empty", null, "No external rule subscription URLs configured.")
        )
      );
      return panel;
    }

    const tableWrap = makeEl("div", "table-wrap bt-bans-table-wrap");
    const table = makeEl("table", "bt-bans-table bt-bans-subs-table");
    const thead = document.createElement("thead");
    const headRow = document.createElement("tr");
    const cols = [
      t("btBans.subs.colUrl", null, "Subscription URL"),
      t("btBans.subs.colCidrs", null, "CIDRs"),
      t("btBans.subs.colPeerIds", null, "Peer IDs"),
      t("btBans.subs.colClients", null, "Clients"),
      t("btBans.subs.colLastSync", null, "Last Sync"),
      t("btBans.subs.colStatus", null, "Status"),
    ];
    for (const label of cols) {
      headRow.appendChild(makeEl("th", "", label));
    }
    thead.appendChild(headRow);

    const tbody = document.createElement("tbody");
    for (const sub of subs) {
      const tr = document.createElement("tr");
      const urlRaw = sub.url ? String(sub.url) : "";
      tr.setAttribute("data-bt-rule-sub-row", urlRaw);

      const tdUrl = document.createElement("td");
      const urlEl = makeEl("span", "bt-bans-mono bt-bans-sub-url", urlRaw || "--");
      urlEl.setAttribute("dir", "ltr");
      if (urlRaw) urlEl.title = urlRaw;
      tdUrl.appendChild(urlEl);

      const tdCidrs = document.createElement("td");
      tdCidrs.appendChild(makeEl("span", "bt-bans-num", String(Math.max(0, Number(sub.cidr_count) || 0))));

      const tdPeerIds = document.createElement("td");
      tdPeerIds.appendChild(makeEl("span", "bt-bans-num", String(Math.max(0, Number(sub.peer_id_count) || 0))));

      const tdClients = document.createElement("td");
      tdClients.appendChild(makeEl("span", "bt-bans-num", String(Math.max(0, Number(sub.client_name_count) || 0))));

      const tdLastSync = document.createElement("td");
      const syncRaw = sub.last_success_at ? String(sub.last_success_at) : (sub.last_attempt_at ? String(sub.last_attempt_at) : "");
      const syncEl = makeEl("span", "bt-bans-time", formatBTBanTimestamp(syncRaw));
      if (syncRaw) syncEl.title = syncRaw;
      tdLastSync.appendChild(syncEl);

      const tdStatus = document.createElement("td");
      const st = getBTRuleSubStatus(sub);
      const statusWrap = makeEl("div", "bt-bans-sub-status");
      const badge = makeEl("span", "bt-bans-badge " + st.badgeClass, st.label);
      badge.setAttribute("data-bt-rule-sub-status", st.kind);
      if (st.errorText) badge.title = st.errorText;
      statusWrap.appendChild(badge);
      if (st.errorText) {
        const errEl = makeEl("span", "bt-bans-sub-err", st.errorText);
        errEl.title = st.errorText;
        statusWrap.appendChild(errEl);
      }
      tdStatus.appendChild(statusWrap);

      tr.append(tdUrl, tdCidrs, tdPeerIds, tdClients, tdLastSync, tdStatus);
      tbody.appendChild(tr);
    }

    table.append(thead, tbody);
    tableWrap.appendChild(table);
    panel.appendChild(tableWrap);
    return panel;
  }

  function renderBTBansTableBody() {
    if (!btBansRefs.tbody || !btBansRefs.emptyEl || !btBansRefs.countEl || !btBansRefs.tableWrap) return;
    const data = localState.btBans.data;
    const allBans = data && Array.isArray(data.bans) ? data.bans : [];
    const queryLower = String(localState.btBans.filter || "").trim().toLowerCase();
    const filtered = queryLower ? allBans.filter((entry) => btBanMatchesFilter(entry, queryLower)) : allBans;

    btBansRefs.countEl.textContent = queryLower
      ? t(
          "btBans.filteredCount",
          { shown: filtered.length, total: allBans.length },
          "Showing " + filtered.length + " of " + allBans.length
        )
      : t("btBans.totalCount", { count: allBans.length }, allBans.length + " bans");

    btBansRefs.tbody.replaceChildren();
    if (filtered.length === 0) {
      btBansRefs.tableWrap.classList.add("hidden");
      btBansRefs.emptyEl.classList.remove("hidden");
      btBansRefs.emptyEl.textContent = queryLower
        ? t("btBans.emptyFiltered", null, "No bans match the current filter.")
        : t("btBans.empty", null, "No active dynamic or manual bans.");
      return;
    }

    btBansRefs.tableWrap.classList.remove("hidden");
    btBansRefs.emptyEl.classList.add("hidden");

    for (const entry of filtered) {
      const tr = document.createElement("tr");
      tr.setAttribute("data-bt-ban-row", entry.prefix ? String(entry.prefix) : "");

      const tdPrefix = document.createElement("td");
      const prefixEl = makeEl("span", "bt-bans-mono", entry.prefix ? String(entry.prefix) : "--");
      prefixEl.setAttribute("dir", "ltr");
      tdPrefix.appendChild(prefixEl);

      const tdSource = document.createElement("td");
      const srcRaw = entry.source ? String(entry.source) : "";
      const srcBadge = makeEl(
        "span",
        "bt-bans-badge " + (srcRaw === "manual" ? "bt-bans-badge--manual" : "bt-bans-badge--auto"),
        getBTBanSourceLabel(srcRaw)
      );
      if (srcRaw) srcBadge.title = srcRaw;
      tdSource.appendChild(srcBadge);

      const tdReason = document.createElement("td");
      const reasonRaw = entry.reason ? String(entry.reason) : "";
      const reasonText = getBTBanReasonLabel(reasonRaw);
      const reasonEl = makeEl("span", "", reasonText);
      if (reasonRaw) reasonEl.title = reasonRaw;
      tdReason.appendChild(reasonEl);

      const tdRule = document.createElement("td");
      const ruleRaw = entry.rule ? String(entry.rule) : "";
      const ruleEl = makeEl("span", "bt-bans-rule", ruleRaw || "--");
      if (ruleRaw) ruleEl.title = ruleRaw;
      tdRule.appendChild(ruleEl);

      const tdClient = document.createElement("td");
      const clientName = entry.client_name ? String(entry.client_name) : "";
      const peerID = entry.peer_id ? String(entry.peer_id) : "";
      if (!clientName && !peerID) {
        tdClient.textContent = "--";
      } else {
        const clientWrap = makeEl("div", "bt-bans-client");
        if (clientName) {
          const nameEl = makeEl("span", "bt-bans-client-name", clientName);
          nameEl.title = clientName;
          clientWrap.appendChild(nameEl);
        }
        if (peerID) {
          const pidEl = makeEl("span", "bt-bans-mono bt-bans-peer-id", peerID);
          pidEl.setAttribute("dir", "ltr");
          pidEl.title = peerID;
          clientWrap.appendChild(pidEl);
        }
        tdClient.appendChild(clientWrap);
      }

      const tdHash = document.createElement("td");
      const hashRaw = entry.info_hash ? String(entry.info_hash) : "";
      const hashEl = makeEl("span", hashRaw ? "bt-bans-mono" : "", truncateInfoHash(hashRaw));
      if (hashRaw) {
        hashEl.setAttribute("dir", "ltr");
        hashEl.title = hashRaw;
      }
      tdHash.appendChild(hashEl);

      const tdUploaded = document.createElement("td");
      const uploadedRaw = Math.max(0, Number(entry.uploaded_bytes) || 0);
      const uploadedEl = makeEl("span", "bt-bans-num", formatBTBanBytes(uploadedRaw));
      uploadedEl.title = String(uploadedRaw) + " B";
      tdUploaded.appendChild(uploadedEl);

      const tdBannedAt = document.createElement("td");
      const bannedAtRaw = entry.banned_at ? String(entry.banned_at) : "";
      const bannedAtEl = makeEl("span", "bt-bans-time", formatBTBanTimestamp(bannedAtRaw));
      if (bannedAtRaw) bannedAtEl.title = bannedAtRaw;
      tdBannedAt.appendChild(bannedAtEl);

      const tdExpires = document.createElement("td");
      const exp = formatRemainingTTL(entry.expires_at);
      const expEl = makeEl("span", "bt-bans-time" + (exp.expired ? " bt-bans-expired" : ""), exp.text);
      if (exp.title) expEl.title = exp.title;
      tdExpires.appendChild(expEl);

      const tdActions = document.createElement("td");
      tdActions.className = "bt-bans-actions-cell";
      const prefixVal = entry.prefix ? String(entry.prefix) : "";
      const isRowUnbanning = localState.btBans.mutating && localState.btBans.unbanningPrefix === prefixVal;
      const btnUnban = makeEl(
        "button",
        "btn btn-secondary btn-sm",
        isRowUnbanning ? t("btBans.unbanning", null, "Unbanning...") : t("btBans.unban", null, "Unban")
      );
      btnUnban.type = "button";
      btnUnban.setAttribute("data-bt-ban-unban", prefixVal);
      btnUnban.disabled = localState.btBans.mutating || !prefixVal;
      btnUnban.addEventListener("click", () => unbanBTPrefix(prefixVal));
      tdActions.appendChild(btnUnban);

      tr.append(
        tdPrefix,
        tdSource,
        tdReason,
        tdRule,
        tdClient,
        tdHash,
        tdUploaded,
        tdBannedAt,
        tdExpires,
        tdActions
      );
      btBansRefs.tbody.appendChild(tr);
    }
  }

  function renderBTBansSection() {
    const sec = makeEl("section", "settings-section bt-bans-section");
    sec.setAttribute("data-bt-bans-status", localState.btBans.status);

    const head = makeEl("div", "settings-section-head");
    const titleWrap = makeEl("div", "");
    titleWrap.appendChild(makeEl("h3", "settings-section-title", t("btBans.title", null, "BT Anti-Leech Bans (Live API v2)")));
    titleWrap.appendChild(
      makeEl(
        "p",
        "settings-section-desc",
        t(
          "btBans.subtitle",
          null,
          "Inspect active dynamic and manual peer bans, add temporary manual bans, or clear bans without restarting."
        )
      )
    );
    const headActions = makeEl("div", "settings-section-actions");
    const caps = getCapabilities();
    if (caps.apiV2) {
      const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("btBans.refresh", null, "Refresh"));
      btnRefresh.type = "button";
      btnRefresh.setAttribute("data-bt-ban-refresh", "true");
      btnRefresh.disabled = localState.btBans.status === SECTION_STATUS.LOADING || localState.btBans.mutating;
      btnRefresh.addEventListener("click", () => loadBTBans(true));
      headActions.appendChild(btnRefresh);
    }
    head.append(titleWrap, headActions);
    sec.appendChild(head);

    if (!caps.apiV2 || localState.btBans.status === SECTION_STATUS.DISABLED) {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "btBans.apiV2Disabled",
            null,
            "BT anti-leech ban management requires Native API v2 (/api/v2/bt/bans), which is currently disabled or unavailable on this daemon."
          )
        )
      );
      return sec;
    }

    if (localState.btBans.status === SECTION_STATUS.AUTH) {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--warn",
          t(
            "btBans.authRequired",
            null,
            "Authentication required to access BT anti-leech bans. Enter your RPC secret in the top bar and click Refresh."
          )
        )
      );
      return sec;
    }

    if (localState.btBans.status === SECTION_STATUS.NOT_IMPLEMENTED) {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "btBans.notConfigured",
            null,
            "BT anti-leech ban store is not configured on this daemon (501 Not Implemented)."
          )
        )
      );
      return sec;
    }

    if (localState.btBans.status === SECTION_STATUS.LOADING && !localState.btBans.data) {
      sec.appendChild(makeEl("div", "settings-loading", t("btBans.loading", null, "Loading BT anti-leech bans...")));
      return sec;
    }

    if (localState.btBans.error) {
      sec.appendChild(
        makeEl("div", "settings-notice settings-notice--warn", renderDescriptor(localState.btBans.error))
      );
    }

    if (!localState.btBans.data) {
      const retryWrap = makeEl("div", "bt-bans-retry");
      const btnRetry = makeEl("button", "btn btn-secondary btn-sm", t("btBans.retry", null, "Retry"));
      btnRetry.type = "button";
      btnRetry.addEventListener("click", () => loadBTBans(true));
      retryWrap.appendChild(btnRetry);
      sec.appendChild(retryWrap);
      return sec;
    }

    const data = localState.btBans.data;
    const canMutate = Boolean(data.bt_enabled && data.anti_leech_enabled);

    const summaryBar = makeEl("div", "bt-bans-summary");
    const makeStat = (label, value, toneClass, statKey) => {
      const card = makeEl("div", "bt-bans-stat");
      if (statKey) card.setAttribute("data-bt-stat", statKey);
      card.appendChild(makeEl("div", "bt-bans-stat-label", label));
      card.appendChild(makeEl("div", "bt-bans-stat-value" + (toneClass ? " " + toneClass : ""), value));
      return card;
    };

    const subPatternsCount = data.subscribed_peer_id_count + data.subscribed_client_name_count;
    summaryBar.append(
      makeStat(
        t("btBans.summary.btEngine", null, "BT Engine"),
        data.bt_enabled ? t("btBans.stateEnabled", null, "Enabled") : t("btBans.stateDisabled", null, "Disabled"),
        data.bt_enabled ? "is-ok" : "is-muted"
      ),
      makeStat(
        t("btBans.summary.antiLeech", null, "Anti-Leech"),
        data.anti_leech_enabled ? t("btBans.stateEnabled", null, "Enabled") : t("btBans.stateDisabled", null, "Disabled"),
        data.anti_leech_enabled ? "is-ok" : "is-muted"
      ),
      makeStat(t("btBans.summary.mode", null, "Mode"), getBTBanModeLabel(data), data.mode === "log_only" && data.bt_enabled ? "is-warn" : ""),
      makeStat(t("btBans.summary.activeBans", null, "Active Bans"), String(data.bans.length), ""),
      makeStat(t("btBans.summary.staticBlocked", null, "Static Blocked CIDRs"), String(data.static_blocked_count), ""),
      makeStat(t("btBans.summary.subscribedCidrs", null, "Subscribed CIDRs"), String(data.subscribed_cidr_count), "", "subscribed-cidrs"),
      makeStat(t("btBans.summary.subscribedPatterns", null, "Subscribed Patterns"), String(subPatternsCount), "", "subscribed-patterns"),
      makeStat(t("btBans.summary.stallPaused", null, "Stall-Paused Torrents"), String(data.stall_paused_count), "")
    );

    const configLink = makeEl("a", "btn btn-secondary btn-sm bt-bans-config-link", t("btBans.openConfig", null, "Configure Anti-Leech"));
    configLink.href = "#settings/rt-bt-anti-leech";
    configLink.setAttribute("data-bt-ban-config-link", "true");
    configLink.addEventListener("click", (ev) => {
      ev.preventDefault();
      if (kakera && typeof kakera.navigate === "function") {
        kakera.navigate("settings", "rt-bt-anti-leech");
      } else {
        navigateToSection("rt-bt-anti-leech");
      }
    });
    summaryBar.appendChild(configLink);
    sec.appendChild(summaryBar);

    if (canMutate && data.mode === "log_only") {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "btBans.logOnlyNote",
            null,
            "Anti-leech is in log_only mode: automatic detections and stall upload pause are observed only, while static blocked_cidrs and manual bans remain enforced."
          )
        )
      );
    }

    sec.appendChild(renderBTRuleSubscriptionsPanel(data, canMutate));

    const formCard = makeEl("form", "bt-bans-form");
    formCard.noValidate = true;
    formCard.addEventListener("submit", (ev) => {
      ev.preventDefault();
      submitManualBTBan();
    });

    const formTitle = makeEl("h4", "bt-bans-form-title", t("btBans.formTitle", null, "Add Manual Ban"));
    formCard.appendChild(formTitle);

    if (!canMutate) {
      formCard.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          !data.bt_enabled
            ? t("btBans.disabledBtHint", null, "Manual bans are unavailable while the BitTorrent engine is disabled.")
            : t("btBans.disabledAntiLeechHint", null, "Manual bans are unavailable while BT anti-leech is disabled. Enable it in BitTorrent Anti-Leech settings.")
        )
      );
    }

    const formGrid = makeEl("div", "bt-bans-form-grid");
    const inputsDisabled = !canMutate || localState.btBans.mutating;
    const clearFormErrorInPlace = () => {
      if (localState.btBans.form.error) {
        localState.btBans.form.error = null;
        if (btBansRefs.formErrorEl) {
          btBansRefs.formErrorEl.textContent = "";
          btBansRefs.formErrorEl.classList.add("hidden");
        }
      }
    };

    const prefixField = makeEl("label", "bt-bans-field");
    prefixField.appendChild(makeEl("span", "bt-bans-field-label", t("btBans.fieldPrefix", null, "IP / Prefix")));
    const prefixInput = document.createElement("input");
    prefixInput.type = "text";
    prefixInput.autocomplete = "off";
    prefixInput.spellcheck = false;
    prefixInput.setAttribute("dir", "ltr");
    prefixInput.setAttribute("data-bt-ban-prefix", "true");
    prefixInput.placeholder = t("btBans.fieldPrefixPlaceholder", null, "e.g. 203.0.113.10 or 2001:db8::/64");
    prefixInput.value = localState.btBans.form.prefix;
    prefixInput.disabled = inputsDisabled;
    prefixInput.addEventListener("input", () => {
      localState.btBans.form.prefix = prefixInput.value;
      clearFormErrorInPlace();
    });
    prefixField.appendChild(prefixInput);

    const ttlField = makeEl("label", "bt-bans-field");
    ttlField.appendChild(makeEl("span", "bt-bans-field-label", t("btBans.fieldTtl", null, "TTL (optional)")));
    const ttlInput = document.createElement("input");
    ttlInput.type = "text";
    ttlInput.autocomplete = "off";
    ttlInput.spellcheck = false;
    ttlInput.setAttribute("dir", "ltr");
    ttlInput.setAttribute("data-bt-ban-ttl", "true");
    ttlInput.placeholder = t("btBans.fieldTtlPlaceholder", null, "e.g. 30m, 24h (1s-720h)");
    ttlInput.value = localState.btBans.form.ttl;
    ttlInput.disabled = inputsDisabled;
    ttlInput.addEventListener("input", () => {
      localState.btBans.form.ttl = ttlInput.value;
      clearFormErrorInPlace();
    });
    ttlField.appendChild(ttlInput);

    const reasonField = makeEl("label", "bt-bans-field");
    reasonField.appendChild(makeEl("span", "bt-bans-field-label", t("btBans.fieldReason", null, "Reason (optional)")));
    const reasonInput = document.createElement("input");
    reasonInput.type = "text";
    reasonInput.autocomplete = "off";
    reasonInput.setAttribute("data-bt-ban-reason", "true");
    reasonInput.placeholder = t("btBans.fieldReasonPlaceholder", null, "Max 128 UTF-8 bytes");
    reasonInput.value = localState.btBans.form.reason;
    reasonInput.disabled = inputsDisabled;
    reasonInput.addEventListener("input", () => {
      localState.btBans.form.reason = reasonInput.value;
      clearFormErrorInPlace();
    });
    reasonField.appendChild(reasonInput);

    const submitWrap = makeEl("div", "bt-bans-form-actions");
    const btnBan = makeEl(
      "button",
      "btn btn-primary btn-sm",
      localState.btBans.mutating && localState.btBans.mutatingAction === "ban"
        ? t("btBans.banning", null, "Banning...")
        : t("btBans.banBtn", null, "Ban Prefix")
    );
    btnBan.type = "submit";
    btnBan.setAttribute("data-bt-ban-submit", "true");
    btnBan.disabled = inputsDisabled;
    submitWrap.appendChild(btnBan);

    formGrid.append(prefixField, ttlField, reasonField, submitWrap);
    formCard.appendChild(formGrid);
    formCard.appendChild(
      makeEl(
        "p",
        "bt-bans-form-hint",
        t(
          "btBans.formHint",
          null,
          "Manual bans accept a single IP, IPv4 /32, or IPv6 /64-/128. For broader CIDR ranges, configure Static Blocked IPs / CIDRs."
        )
      )
    );

    const formErrEl = makeEl(
      "div",
      "bt-bans-form-error" + (localState.btBans.form.error ? "" : " hidden"),
      localState.btBans.form.error ? renderDescriptor(localState.btBans.form.error) : ""
    );
    formErrEl.setAttribute("role", "alert");
    btBansRefs.formErrorEl = formErrEl;
    formCard.appendChild(formErrEl);
    sec.appendChild(formCard);

    const toolbar = makeEl("div", "bt-bans-toolbar");
    const filterInput = document.createElement("input");
    filterInput.type = "search";
    filterInput.className = "bt-bans-filter";
    filterInput.setAttribute("data-bt-ban-filter", "true");
    filterInput.placeholder = t("btBans.filterPlaceholder", null, "Filter by prefix, reason, rule, client, peer ID, or info hash...");
    filterInput.value = localState.btBans.filter;
    filterInput.addEventListener("input", () => {
      localState.btBans.filter = filterInput.value;
      renderBTBansTableBody();
    });

    const countEl = makeEl("span", "bt-bans-count", "");
    btBansRefs.countEl = countEl;

    const btnClear = makeEl("button", "btn btn-danger btn-sm", t("btBans.clearAll", null, "Clear All"));
    btnClear.type = "button";
    btnClear.setAttribute("data-bt-ban-clear", "true");
    btnClear.disabled = !canMutate || data.bans.length === 0 || localState.btBans.mutating;
    btnClear.addEventListener("click", () => clearAllBTBans());
    btBansRefs.clearBtn = btnClear;

    toolbar.append(filterInput, countEl, btnClear);
    sec.appendChild(toolbar);

    const tableWrap = makeEl("div", "table-wrap bt-bans-table-wrap");
    const table = makeEl("table", "bt-bans-table");
    const thead = document.createElement("thead");
    const headRow = document.createElement("tr");
    const columns = [
      t("btBans.col.prefix", null, "Prefix"),
      t("btBans.col.source", null, "Source"),
      t("btBans.col.reason", null, "Reason"),
      t("btBans.col.rule", null, "Rule"),
      t("btBans.col.client", null, "Client"),
      t("btBans.col.infoHash", null, "InfoHash"),
      t("btBans.col.uploaded", null, "Uploaded"),
      t("btBans.col.bannedAt", null, "Banned At"),
      t("btBans.col.expires", null, "Expires"),
      t("btBans.col.actions", null, "Actions"),
    ];
    for (const label of columns) {
      headRow.appendChild(makeEl("th", "", label));
    }
    thead.appendChild(headRow);
    const tbody = document.createElement("tbody");
    table.append(thead, tbody);
    tableWrap.appendChild(table);

    const emptyEl = makeEl("div", "settings-empty bt-bans-empty hidden", "");
    btBansRefs.tableWrap = tableWrap;
    btBansRefs.tbody = tbody;
    btBansRefs.emptyEl = emptyEl;

    sec.append(tableWrap, emptyEl);
    renderBTBansTableBody();

    return sec;
  }

  function resetCategoryFormState() {
    const f = localState.taxonomy.catForm;
    f.open = false;
    f.mode = CAT_FORM_MODE.CREATE;
    f.editName = "";
    f.original = null;
    f.name = "";
    f.saveDir = "";
    f.tempDir = "";
    f.maxDownloadLimit = "";
    f.maxUploadLimit = "";
    f.seedRatio = "";
    f.seedTime = "";
    f.btSequential = "";
    f.advancedOpen = false;
    f.advanced = {};
    f.originalAdvanced = {};
    f.clearedKeys = new Set();
    f.error = null;
  }

  function hasTaxonomyCapability() {
    const caps = getCapabilities();
    return Boolean(caps.apiV2 && (caps.hasCategories || caps.hasTags));
  }

  function getCategoryAdvancedOptionDefs() {
    const schema = getSchema();
    const list = schema && Array.isArray(schema.OPTIONS) ? schema.OPTIONS : [];
    const roSet = getReadOnlyKeySet();
    return list.filter(
      (def) =>
        def &&
        def.key &&
        !TASK_ONLY_KEYS.has(def.key) &&
        !GLOBAL_ONLY_OPTION_KEYS.has(def.key) &&
        !CATEGORY_PRIMARY_OPTION_KEYS.has(def.key) &&
        !roSet.has(def.key)
    );
  }

  function formatEditableByteValue(raw) {
    if (raw === undefined || raw === null || raw === "") return "";
    const str = String(raw).trim();
    if (!/^\d+$/.test(str)) return str;
    const n = Number(str);
    if (!Number.isSafeInteger(n) || n === 0) return str;
    const GiB = 1024 * 1024 * 1024;
    const MiB = 1024 * 1024;
    const KiB = 1024;
    if (n % GiB === 0) return String(n / GiB) + "G";
    if (n % MiB === 0) return String(n / MiB) + "M";
    if (n % KiB === 0) return String(n / KiB) + "K";
    return str;
  }

  function parseGoDurationToSeconds(raw) {
    if (raw === undefined || raw === null) return "";
    const s = String(raw).trim();
    if (!s) return "";
    if (/^\d+$/.test(s)) return s;
    const ns = parseBTBanDurationNs(s);
    if (ns === null) return s;
    const secs = ns / 1e9;
    return Number.isInteger(secs) ? String(secs) : s;
  }

  function validateCategoryDirValue(raw) {
    const s = String(raw || "").trim();
    if (!s) return { ok: true, value: "" };
    if (utf8ByteLength(s) > 4096 || hasControlChars(s)) {
      return {
        ok: false,
        error: makeErrorDesc(
          i18nKey("taxonomySettings.errInvalidPath"),
          null,
          "Path must not contain '..' segments or control characters."
        ),
      };
    }
    const segs = s.split(/[\\/]/);
    for (const seg of segs) {
      if (seg === "..") {
        return {
          ok: false,
          error: makeErrorDesc(
            i18nKey("taxonomySettings.errInvalidPath"),
            null,
            "Path must not contain '..' segments or control characters."
          ),
        };
      }
    }
    return { ok: true, value: s };
  }

  function validateCategorySeedTime(raw) {
    const s = String(raw || "").trim();
    if (!s) return { ok: true, value: "" };
    if (hasControlChars(s) || s.startsWith("-")) {
      return {
        ok: false,
        error: makeErrorDesc(
          i18nKey("taxonomySettings.errInvalidSeedTime"),
          null,
          "Seed time must be a non-negative number of minutes or Go duration (e.g. 0, 60, 30m, 2h)."
        ),
      };
    }
    if (/^\d+(?:\.\d+)?$/.test(s)) {
      const n = Number(s);
      if (Number.isFinite(n) && n >= 0) {
        return { ok: true, value: s };
      }
    }
    if (s === "0s" || s === "0m" || s === "0h" || parseBTBanDurationNs(s) !== null) {
      return { ok: true, value: s };
    }
    return {
      ok: false,
      error: makeErrorDesc(
        i18nKey("taxonomySettings.errInvalidSeedTime"),
        null,
        "Seed time must be a non-negative number of minutes or Go duration (e.g. 0, 60, 30m, 2h)."
      ),
    };
  }

  function openCreateCategoryForm() {
    resetCategoryFormState();
    localState.taxonomy.catForm.open = true;
    localState.taxonomy.catForm.mode = CAT_FORM_MODE.CREATE;
    renderContent();
  }

  function openEditCategoryForm(cat) {
    if (!cat || !cat.name) return;
    resetCategoryFormState();
    const f = localState.taxonomy.catForm;
    f.open = true;
    f.mode = CAT_FORM_MODE.EDIT;
    f.editName = String(cat.name);
    f.original = cat;
    f.name = String(cat.name);
    f.saveDir = cat.save_dir !== undefined && cat.save_dir !== null ? String(cat.save_dir) : "";
    f.tempDir = cat.temp_dir !== undefined && cat.temp_dir !== null ? String(cat.temp_dir) : "";
    f.maxDownloadLimit =
      cat.max_download_limit !== undefined && cat.max_download_limit !== null
        ? formatEditableByteValue(cat.max_download_limit)
        : "";
    f.maxUploadLimit =
      cat.max_upload_limit !== undefined && cat.max_upload_limit !== null
        ? formatEditableByteValue(cat.max_upload_limit)
        : "";
    f.seedRatio = cat.seed_ratio !== undefined && cat.seed_ratio !== null ? String(cat.seed_ratio) : "";
    f.seedTime = cat.seed_time !== undefined && cat.seed_time !== null ? String(cat.seed_time) : "";
    f.btSequential = typeof cat.bt_sequential === "boolean" ? (cat.bt_sequential ? "true" : "false") : "";

    const optsMap = cat.options && typeof cat.options === "object" ? cat.options : {};
    const advDefs = getCategoryAdvancedOptionDefs();
    let anyAdvSet = false;
    for (const def of advDefs) {
      if (!Object.prototype.hasOwnProperty.call(optsMap, def.key)) continue;
      const rawVal = optsMap[def.key];
      if (rawVal === undefined || rawVal === null) continue;
      anyAdvSet = true;
      if (REDACTED_ON_READ_KEYS.has(def.key)) {
        f.originalAdvanced[def.key] = Array.isArray(rawVal) ? rawVal.join("\n") : String(rawVal);
        f.advanced[def.key] = "";
      } else if (def.type === "bool") {
        const bStr = rawVal === true || String(rawVal) === "true" ? "true" : "false";
        f.originalAdvanced[def.key] = bStr;
        f.advanced[def.key] = bStr;
      } else if (def.type === "bytesize" || def.type === "byterate") {
        const fmt = formatEditableByteValue(rawVal);
        f.originalAdvanced[def.key] = fmt;
        f.advanced[def.key] = fmt;
      } else if (def.type === "duration_sec") {
        const secStr = parseGoDurationToSeconds(rawVal);
        f.originalAdvanced[def.key] = secStr;
        f.advanced[def.key] = secStr;
      } else if (Array.isArray(rawVal)) {
        const joined = rawVal.join("\n");
        f.originalAdvanced[def.key] = joined;
        f.advanced[def.key] = joined;
      } else {
        const sVal = String(rawVal);
        f.originalAdvanced[def.key] = sVal;
        f.advanced[def.key] = sVal;
      }
    }
    f.advancedOpen = anyAdvSet;
    renderContent();
  }

  function countAdvancedCategoryValues(catForm) {
    let count = 0;
    const advDefs = getCategoryAdvancedOptionDefs();
    for (const def of advDefs) {
      const val = String(catForm.advanced[def.key] || "").trim();
      const hasOrig = Object.prototype.hasOwnProperty.call(catForm.originalAdvanced, def.key);
      if (val !== "" || (hasOrig && !catForm.clearedKeys.has(def.key))) {
        count++;
      }
    }
    return count;
  }

  async function loadTaxonomySettings(force, opts) {
    const preserveError = Boolean(opts && opts.preserveError);
    const caps = getCapabilities();
    if (!hasTaxonomyCapability() || !kakera || !kakera.taxonomy) {
      localState.taxonomy.status = SECTION_STATUS.DISABLED;
      localState.taxonomy.categories = [];
      localState.taxonomy.tags = [];
      localState.taxonomy.error = null;
      if (localState.activeSection === "taxonomy") renderContent();
      return;
    }
    if (!force && localState.taxonomy.status === SECTION_STATUS.LOADING) return;
    if (localState.taxonomy.mutating) return;

    const seq = ++taxonomyLoadSeq;
    localState.taxonomy.status = SECTION_STATUS.LOADING;
    if (!preserveError) {
      localState.taxonomy.error = null;
    }
    if (localState.activeSection === "taxonomy") renderContent();

    try {
      const [cats, tags] = await Promise.all([
        caps.hasCategories ? kakera.taxonomy.listCategories() : Promise.resolve([]),
        caps.hasTags ? kakera.taxonomy.listTags() : Promise.resolve([]),
      ]);
      if (seq !== taxonomyLoadSeq) return;
      localState.taxonomy.categories = Array.isArray(cats) ? cats : [];
      localState.taxonomy.tags = Array.isArray(tags) ? tags : [];
      localState.taxonomy.status = SECTION_STATUS.READY;
      if (!preserveError) {
        localState.taxonomy.error = null;
      }
    } catch (err) {
      if (seq !== taxonomyLoadSeq) return;
      if (err && err.status === 401) {
        localState.taxonomy.status = SECTION_STATUS.AUTH;
        localState.taxonomy.categories = [];
        localState.taxonomy.tags = [];
        localState.taxonomy.error = null;
      } else if (err && err.status === 404) {
        localState.taxonomy.status = SECTION_STATUS.DISABLED;
        localState.taxonomy.categories = [];
        localState.taxonomy.tags = [];
        localState.taxonomy.error = null;
      } else {
        localState.taxonomy.status = SECTION_STATUS.ERROR;
        localState.taxonomy.error = makeErrorDesc(
          i18nKey("taxonomySettings.loadError"),
          null,
          "Failed to load categories and tags: {message}",
          err
        );
      }
    } finally {
      if (seq === taxonomyLoadSeq && localState.activeSection === "taxonomy") {
        renderContent();
      }
    }
  }

  function serializeCategoryAdvancedValue(def, validatedVal) {
    if (def.type === "headers" || def.key === "header") {
      return String(validatedVal || "")
        .split(/\r?\n/)
        .map((line) => line.trim())
        .filter(Boolean);
    }
    if (def.type === "bool") {
      return validatedVal === true || String(validatedVal) === "true";
    }
    if (def.type === "int") {
      return Number(validatedVal);
    }
    return String(validatedVal);
  }

  function buildAndValidateCategorySubmission() {
    const f = localState.taxonomy.catForm;
    const isEdit = f.mode === CAT_FORM_MODE.EDIT;
    const schema = getSchema();

    const trimmedName = f.name.trim();
    if (!isEdit) {
      const nameCheck = kakera.taxonomy.validateCategoryName(trimmedName);
      if (!nameCheck.ok) {
        return {
          ok: false,
          error: makeErrorDesc(nameCheck.errorKey, nameCheck.errorParams, nameCheck.fallback),
        };
      }
    }

    const saveDirCheck = validateCategoryDirValue(f.saveDir);
    if (!saveDirCheck.ok) return { ok: false, error: saveDirCheck.error };
    const tempDirCheck = validateCategoryDirValue(f.tempDir);
    if (!tempDirCheck.ok) return { ok: false, error: tempDirCheck.error };

    const validatePrimaryOpt = (optKey, rawVal) => {
      const trimmed = String(rawVal || "").trim();
      if (!trimmed) return { ok: true, empty: true, value: "" };
      const def = getOptionDefByKey(optKey);
      if (schema && typeof schema.validateOption === "function" && def) {
        const res = schema.validateOption(def, trimmed);
        const errDesc = interpretValidationError(res);
        if (errDesc) {
          return {
            ok: false,
            error: makeErrorDesc(
              i18nKey("taxonomySettings.errInvalidOption"),
              { key: optKey, message: renderDescriptor(errDesc) },
              'Invalid value for "' + optKey + '": ' + renderDescriptor(errDesc)
            ),
          };
        }
        return { ok: true, empty: false, value: res && res.value !== undefined ? String(res.value) : trimmed };
      }
      return { ok: true, empty: false, value: trimmed };
    };

    const dlCheck = validatePrimaryOpt("max-download-limit", f.maxDownloadLimit);
    if (!dlCheck.ok) return { ok: false, error: dlCheck.error };
    const ulCheck = validatePrimaryOpt("max-upload-limit", f.maxUploadLimit);
    if (!ulCheck.ok) return { ok: false, error: ulCheck.error };

    let seedRatioVal = null;
    const srTrim = String(f.seedRatio || "").trim();
    if (srTrim !== "") {
      const srNum = Number(srTrim);
      if (!Number.isFinite(srNum) || srNum < 0) {
        return {
          ok: false,
          error: makeErrorDesc(
            i18nKey("taxonomySettings.errInvalidSeedRatio"),
            null,
            "Seed ratio must be a non-negative number (or blank to inherit)."
          ),
        };
      }
      seedRatioVal = srNum;
    }

    const seedTimeCheck = validateCategorySeedTime(f.seedTime);
    if (!seedTimeCheck.ok) return { ok: false, error: seedTimeCheck.error };

    const advDefs = getCategoryAdvancedOptionDefs();
    const advSetMap = {};
    const advClearList = [];
    for (const def of advDefs) {
      const key = def.key;
      const isRedacted = REDACTED_ON_READ_KEYS.has(key);
      const rawVal = f.advanced[key] === undefined || f.advanced[key] === null ? "" : String(f.advanced[key]);
      const trimmed = rawVal.trim();
      const hadOriginal = Object.prototype.hasOwnProperty.call(f.originalAdvanced, key);

      if (isEdit && f.clearedKeys.has(key)) {
        if (hadOriginal) {
          advClearList.push(key);
        }
        continue;
      }

      if (trimmed === "") {
        if (isEdit && hadOriginal && !isRedacted) {
          advClearList.push(key);
        }
        continue;
      }

      const check = validatePlane1Value(def, def.type === "headers" ? rawVal : trimmed);
      if (!check.ok) {
        const detailMsg = renderDescriptor(check.error);
        return {
          ok: false,
          error: makeErrorDesc(
            i18nKey("taxonomySettings.errInvalidOption"),
            { key: key, message: detailMsg },
            'Invalid value for "' + key + '": ' + detailMsg
          ),
        };
      }

      if (!isEdit || isRedacted || !hadOriginal || !valuesEqual(def, trimmed, f.originalAdvanced[key])) {
        advSetMap[key] = serializeCategoryAdvancedValue(def, check.value);
      }
    }

    if (!isEdit) {
      const payload = { name: trimmedName };
      if (saveDirCheck.value) payload.save_dir = saveDirCheck.value;
      if (tempDirCheck.value) payload.temp_dir = tempDirCheck.value;
      if (!dlCheck.empty) payload.max_download_limit = dlCheck.value;
      if (!ulCheck.empty) payload.max_upload_limit = ulCheck.value;
      if (seedRatioVal !== null) payload.seed_ratio = seedRatioVal;
      if (seedTimeCheck.value) payload.seed_time = seedTimeCheck.value;
      if (f.btSequential === "true" || f.btSequential === "false") {
        payload.bt_sequential = f.btSequential === "true";
      }
      if (Object.keys(advSetMap).length > 0) {
        payload.options = advSetMap;
      }
      return { ok: true, mode: "create", name: trimmedName, payload: payload };
    }

    const orig = f.original || {};
    const patch = {};

    const origSaveDir = orig.save_dir !== undefined && orig.save_dir !== null ? String(orig.save_dir) : "";
    if (f.clearedKeys.has("dir") || saveDirCheck.value === "") {
      if (origSaveDir !== "") patch.save_dir = null;
    } else if (saveDirCheck.value !== origSaveDir) {
      patch.save_dir = saveDirCheck.value;
    }

    const origTempDir = orig.temp_dir !== undefined && orig.temp_dir !== null ? String(orig.temp_dir) : "";
    if (f.clearedKeys.has("temp-dir") || tempDirCheck.value === "") {
      if (origTempDir !== "") patch.temp_dir = null;
    } else if (tempDirCheck.value !== origTempDir) {
      patch.temp_dir = tempDirCheck.value;
    }

    const dlDef = getOptionDefByKey("max-download-limit");
    const origDl = orig.max_download_limit !== undefined && orig.max_download_limit !== null ? String(orig.max_download_limit) : "";
    if (f.clearedKeys.has("max-download-limit") || dlCheck.empty) {
      if (origDl !== "") patch.max_download_limit = null;
    } else if (origDl === "" || !valuesEqual(dlDef, dlCheck.value, origDl)) {
      patch.max_download_limit = dlCheck.value;
    }

    const ulDef = getOptionDefByKey("max-upload-limit");
    const origUl = orig.max_upload_limit !== undefined && orig.max_upload_limit !== null ? String(orig.max_upload_limit) : "";
    if (f.clearedKeys.has("max-upload-limit") || ulCheck.empty) {
      if (origUl !== "") patch.max_upload_limit = null;
    } else if (origUl === "" || !valuesEqual(ulDef, ulCheck.value, origUl)) {
      patch.max_upload_limit = ulCheck.value;
    }

    const hasOrigSR = orig.seed_ratio !== undefined && orig.seed_ratio !== null;
    if (f.clearedKeys.has("seed-ratio") || seedRatioVal === null) {
      if (hasOrigSR) patch.seed_ratio = null;
    } else if (!hasOrigSR || Number(orig.seed_ratio) !== seedRatioVal) {
      patch.seed_ratio = seedRatioVal;
    }

    const origST = orig.seed_time !== undefined && orig.seed_time !== null ? String(orig.seed_time) : "";
    if (f.clearedKeys.has("seed-time") || seedTimeCheck.value === "") {
      if (origST !== "") patch.seed_time = null;
    } else if (seedTimeCheck.value !== origST) {
      patch.seed_time = seedTimeCheck.value;
    }

    const hasOrigBT = typeof orig.bt_sequential === "boolean";
    const origBTStr = hasOrigBT ? (orig.bt_sequential ? "true" : "false") : "";
    if (f.clearedKeys.has("bt-sequential") || f.btSequential === "") {
      if (hasOrigBT) patch.bt_sequential = null;
    } else if (f.btSequential !== origBTStr) {
      patch.bt_sequential = f.btSequential === "true";
    }

    if (Object.keys(advSetMap).length > 0) {
      patch.options = advSetMap;
    }
    if (advClearList.length > 0) {
      patch.clear_keys = advClearList;
    }

    return { ok: true, mode: "edit", name: f.editName, payload: patch };
  }

  async function submitCategoryForm() {
    if (localState.taxonomy.mutating || !kakera || !kakera.taxonomy) return;
    const built = buildAndValidateCategorySubmission();
    if (!built.ok) {
      localState.taxonomy.catForm.error = built.error;
      renderContent();
      return;
    }
    if (built.mode === CAT_FORM_MODE.EDIT && Object.keys(built.payload).length === 0) {
      showToast("taxonomySettings.noChanges", null, "info", "No changes to save.");
      resetCategoryFormState();
      renderContent();
      return;
    }

    localState.taxonomy.mutating = true;
    localState.taxonomy.mutatingAction = built.mode === CAT_FORM_MODE.CREATE ? "create-cat" : "save-cat";
    localState.taxonomy.catForm.error = null;
    renderContent();

    try {
      if (built.mode === CAT_FORM_MODE.CREATE) {
        await kakera.taxonomy.createCategory(built.payload);
        showToast(
          "taxonomySettings.categoryCreated",
          { name: built.name },
          "ok",
          'Created category "' + built.name + '".'
        );
      } else {
        await kakera.taxonomy.patchCategory(built.name, built.payload);
        showToast(
          "taxonomySettings.categoryUpdated",
          { name: built.name },
          "ok",
          'Updated category "' + built.name + '".'
        );
      }
      resetCategoryFormState();
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      await loadTaxonomySettings(true);
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
    } catch (err) {
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      localState.taxonomy.catForm.error = makeErrorDesc(
        i18nKey("taxonomySettings.categorySaveFailed"),
        null,
        "Failed to save category: {message}",
        err
      );
      showError("taxonomySettings.categorySaveFailed", null, err, "Failed to save category: {message}");
      renderContent();
    }
  }

  async function confirmAndDeleteCategory(cat) {
    if (!cat || !cat.name || localState.taxonomy.mutating || !kakera || !kakera.taxonomy) return;
    const name = String(cat.name);
    const count = typeof cat.task_count === "number" ? cat.task_count : 0;
    if (typeof kakera.confirm === "function") {
      const ok = await kakera.confirm({
        titleKey: "taxonomySettings.confirmDeleteCatTitle",
        titleFallback: "Delete Category?",
        messageKey: "taxonomySettings.confirmDeleteCatMsg",
        messageParams: { name: name, count: count },
        messageFallback: 'Delete category "' + name + '"? ' + count + " task(s) will become uncategorized.",
        confirmKey: "taxonomySettings.delete",
        confirmFallback: "Delete",
        danger: true,
      });
      if (!ok) return;
    }

    localState.taxonomy.mutating = true;
    localState.taxonomy.mutatingAction = "delete-cat";
    renderContent();

    try {
      const res = await kakera.taxonomy.deleteCategory(name);
      const affected = res && typeof res.affected_tasks === "number" ? res.affected_tasks : count;
      if (localState.taxonomy.catForm.open && localState.taxonomy.catForm.editName === name) {
        resetCategoryFormState();
      }
      showToast(
        "taxonomySettings.categoryDeleted",
        { name: name, count: affected },
        "ok",
        'Deleted category "' + name + '" (' + affected + " task(s) affected)."
      );
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      await loadTaxonomySettings(true);
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
    } catch (err) {
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      showError("taxonomySettings.categoryDeleteFailed", null, err, "Failed to delete category: {message}");
      renderContent();
    }
  }

  async function submitCreateTagsForm() {
    if (localState.taxonomy.mutating || !kakera || !kakera.taxonomy) return;
    const raw = localState.taxonomy.tagForm.name;
    const parsed = kakera.taxonomy.parseTagInput(raw);
    if (!parsed.ok) {
      localState.taxonomy.tagForm.error = makeErrorDesc(parsed.errorKey, parsed.errorParams, parsed.fallback);
      renderContent();
      return;
    }
    if (parsed.tags.length === 0) {
      localState.taxonomy.tagForm.error = makeErrorDesc(
        i18nKey("taxonomySettings.tagRequired"),
        null,
        "Enter at least one tag name."
      );
      renderContent();
      return;
    }

    localState.taxonomy.mutating = true;
    localState.taxonomy.mutatingAction = "create-tag";
    localState.taxonomy.tagForm.error = null;
    renderContent();

    try {
      await kakera.taxonomy.createTags(parsed.tags);
      localState.taxonomy.tagForm.name = "";
      localState.taxonomy.tagForm.error = null;
      showToast(
        "taxonomySettings.tagsCreated",
        { count: parsed.tags.length },
        "ok",
        "Created " + parsed.tags.length + " tag(s)."
      );
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      await loadTaxonomySettings(true);
    } catch (err) {
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      localState.taxonomy.tagForm.error = makeErrorDesc(
        i18nKey("taxonomySettings.tagCreateFailed"),
        null,
        "Failed to create tag: {message}",
        err
      );
      showError("taxonomySettings.tagCreateFailed", null, err, "Failed to create tag: {message}");
      renderContent();
    }
  }

  async function confirmAndDeleteTag(tag) {
    if (!tag || !tag.name || localState.taxonomy.mutating || !kakera || !kakera.taxonomy) return;
    const name = String(tag.name);
    const count = typeof tag.task_count === "number" ? tag.task_count : 0;
    if (typeof kakera.confirm === "function") {
      const ok = await kakera.confirm({
        titleKey: "taxonomySettings.confirmDeleteTagTitle",
        titleFallback: "Delete Tag?",
        messageKey: "taxonomySettings.confirmDeleteTagMsg",
        messageParams: { name: name, count: count },
        messageFallback: 'Delete tag "' + name + '" globally? It will be removed from ' + count + " task(s).",
        confirmKey: "taxonomySettings.delete",
        confirmFallback: "Delete",
        danger: true,
      });
      if (!ok) return;
    }

    localState.taxonomy.mutating = true;
    localState.taxonomy.mutatingAction = "delete-tag";
    renderContent();

    try {
      const res = await kakera.taxonomy.deleteTag(name);
      const affected = res && typeof res.affected_tasks === "number" ? res.affected_tasks : count;
      showToast(
        "taxonomySettings.tagDeleted",
        { name: name, count: affected },
        "ok",
        'Deleted tag "' + name + '" (' + affected + " task(s) affected)."
      );
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      await loadTaxonomySettings(true);
      if (typeof kakera.refreshAll === "function") {
        kakera.refreshAll();
      }
    } catch (err) {
      localState.taxonomy.mutating = false;
      localState.taxonomy.mutatingAction = "";
      showError("taxonomySettings.tagDeleteFailed", null, err, "Failed to delete tag: {message}");
      renderContent();
    }
  }

  function renderCategoryFormCard() {
    const f = localState.taxonomy.catForm;
    const isEdit = f.mode === CAT_FORM_MODE.EDIT;
    const disabled = localState.taxonomy.mutating;

    const form = makeEl("form", "tax-cat-form");
    form.noValidate = true;
    form.setAttribute("data-tax-cat-form", f.mode);
    form.addEventListener("submit", (ev) => {
      ev.preventDefault();
      submitCategoryForm();
    });

    const head = makeEl("div", "tax-subhead");
    head.appendChild(
      makeEl(
        "h4",
        "tax-subhead-title",
        isEdit
          ? t("taxonomySettings.editTitle", { name: f.editName }, "Edit Category: " + f.editName)
          : t("taxonomySettings.createTitle", null, "Create Category")
      )
    );
    const btnClose = makeEl("button", "btn btn-ghost btn-sm", t("taxonomySettings.cancel", null, "Cancel"));
    btnClose.type = "button";
    btnClose.disabled = disabled;
    btnClose.addEventListener("click", () => {
      resetCategoryFormState();
      renderContent();
    });
    head.appendChild(btnClose);
    form.appendChild(head);

    const grid = makeEl("div", "tax-form-grid");
    const orig = f.original || {};
    let catFormErrEl = null;
    const clearCatFormErrorInPlace = () => {
      if (f.error) {
        f.error = null;
        if (catFormErrEl) {
          catFormErrEl.textContent = "";
          catFormErrEl.classList.add("hidden");
        }
      }
    };

    const addFieldHeader = (labelText, clearKey, showClearBtn) => {
      const row = makeEl("div", "field-label-row");
      row.appendChild(makeEl("span", "field-label", labelText));
      if (isEdit && showClearBtn && clearKey) {
        const isCleared = f.clearedKeys.has(clearKey);
        const btn = makeEl(
          "button",
          "btn btn-ghost btn-xs",
          isCleared ? t("taxonomySettings.undoClear", null, "Keep") : t("taxonomySettings.clearField", null, "Clear")
        );
        btn.type = "button";
        btn.disabled = disabled;
        btn.setAttribute("data-tax-clear-field", clearKey);
        btn.addEventListener("click", () => {
          if (f.clearedKeys.has(clearKey)) {
            f.clearedKeys.delete(clearKey);
            if (clearKey === "dir") f.saveDir = orig.save_dir !== undefined && orig.save_dir !== null ? String(orig.save_dir) : "";
            else if (clearKey === "temp-dir") f.tempDir = orig.temp_dir !== undefined && orig.temp_dir !== null ? String(orig.temp_dir) : "";
            else if (clearKey === "max-download-limit") f.maxDownloadLimit = orig.max_download_limit !== undefined && orig.max_download_limit !== null ? formatEditableByteValue(orig.max_download_limit) : "";
            else if (clearKey === "max-upload-limit") f.maxUploadLimit = orig.max_upload_limit !== undefined && orig.max_upload_limit !== null ? formatEditableByteValue(orig.max_upload_limit) : "";
            else if (clearKey === "seed-ratio") f.seedRatio = orig.seed_ratio !== undefined && orig.seed_ratio !== null ? String(orig.seed_ratio) : "";
            else if (clearKey === "seed-time") f.seedTime = orig.seed_time !== undefined && orig.seed_time !== null ? String(orig.seed_time) : "";
            else if (clearKey === "bt-sequential") f.btSequential = typeof orig.bt_sequential === "boolean" ? (orig.bt_sequential ? "true" : "false") : "";
            else if (!REDACTED_ON_READ_KEYS.has(clearKey)) f.advanced[clearKey] = f.originalAdvanced[clearKey] !== undefined ? String(f.originalAdvanced[clearKey]) : "";
          } else {
            f.clearedKeys.add(clearKey);
            if (clearKey === "dir") f.saveDir = "";
            else if (clearKey === "temp-dir") f.tempDir = "";
            else if (clearKey === "max-download-limit") f.maxDownloadLimit = "";
            else if (clearKey === "max-upload-limit") f.maxUploadLimit = "";
            else if (clearKey === "seed-ratio") f.seedRatio = "";
            else if (clearKey === "seed-time") f.seedTime = "";
            else if (clearKey === "bt-sequential") f.btSequential = "";
            else f.advanced[clearKey] = "";
          }
          f.error = null;
          renderContent();
        });
        row.appendChild(btn);
      }
      return row;
    };

    const nameField = makeEl("div", "field");
    nameField.appendChild(addFieldHeader(t("taxonomySettings.fieldName", null, "Category Name"), "", false));
    const nameInput = document.createElement("input");
    nameInput.type = "text";
    nameInput.autocomplete = "off";
    nameInput.spellcheck = false;
    nameInput.setAttribute("data-tax-cat-name", "true");
    nameInput.placeholder = t("taxonomySettings.fieldNamePlaceholder", null, "e.g. movies or movies/4k");
    nameInput.value = f.name;
    nameInput.disabled = disabled || isEdit;
    nameInput.addEventListener("input", () => {
      f.name = nameInput.value;
      clearCatFormErrorInPlace();
    });
    nameField.append(
      nameInput,
      makeEl(
        "span",
        "field-hint",
        t("taxonomySettings.fieldNameHint", null, "Supports hierarchical names like movies/4k (max 128 UTF-8 bytes).")
      )
    );

    const saveDirField = makeEl("div", "field");
    saveDirField.appendChild(
      addFieldHeader(
        t("taxonomySettings.fieldSaveDir", null, "Save Directory"),
        "dir",
        Boolean(orig.save_dir)
      )
    );
    const saveDirInput = document.createElement("input");
    saveDirInput.type = "text";
    saveDirInput.autocomplete = "off";
    saveDirInput.spellcheck = false;
    saveDirInput.setAttribute("data-tax-cat-save-dir", "true");
    saveDirInput.placeholder = t("taxonomySettings.fieldSaveDirPlaceholder", null, "e.g. /data/movies or movies/4k");
    saveDirInput.value = f.saveDir;
    saveDirInput.disabled = disabled;
    saveDirInput.addEventListener("input", () => {
      f.saveDir = saveDirInput.value;
      if (saveDirInput.value.trim() !== "") f.clearedKeys.delete("dir");
      clearCatFormErrorInPlace();
    });
    saveDirField.append(
      saveDirInput,
      makeEl(
        "span",
        "field-hint",
        t(
          "taxonomySettings.fieldSaveDirHint",
          null,
          "Absolute path or relative subpath under default download dir. Blank = inherit."
        )
      )
    );

    const tempDirField = makeEl("div", "field");
    tempDirField.appendChild(
      addFieldHeader(
        t("taxonomySettings.fieldTempDir", null, "Temp Directory"),
        "temp-dir",
        Boolean(orig.temp_dir)
      )
    );
    const tempDirInput = document.createElement("input");
    tempDirInput.type = "text";
    tempDirInput.autocomplete = "off";
    tempDirInput.spellcheck = false;
    tempDirInput.setAttribute("data-tax-cat-temp-dir", "true");
    tempDirInput.placeholder = t("taxonomySettings.fieldTempDirPlaceholder", null, "e.g. /tmp/movies or tmp/movies");
    tempDirInput.value = f.tempDir;
    tempDirInput.disabled = disabled;
    tempDirInput.addEventListener("input", () => {
      f.tempDir = tempDirInput.value;
      if (tempDirInput.value.trim() !== "") f.clearedKeys.delete("temp-dir");
      clearCatFormErrorInPlace();
    });
    tempDirField.appendChild(tempDirInput);

    const buildSpeedLimitField = (labelText, optKey, dataAttr, currentVal, origSet, onUpdate) => {
      const field = makeEl("div", "field");
      field.appendChild(addFieldHeader(labelText, optKey, origSet));
      const input = document.createElement("input");
      input.type = "text";
      input.autocomplete = "off";
      input.spellcheck = false;
      input.setAttribute(dataAttr, "true");
      input.placeholder = t("taxonomySettings.fieldLimitPlaceholder", null, "Blank = inherit, 0 = unlimited, e.g. 5M");
      input.value = currentVal;
      input.disabled = disabled;

      const presetsRow = makeEl("div", "tax-presets-row");
      const presetEntries = [
        { val: "", label: t("taxonomySettings.presetInherit", null, "Inherit") },
        { val: "0", label: t("settings.presetUnlimited", null, "Unlimited (0)") },
      ].concat(SPEED_PRESETS.filter((p) => p !== "0").map((p) => ({ val: p, label: p })));

      const presetBtns = [];
      const syncPresets = (valStr) => {
        const trimmed = String(valStr || "").trim().toUpperCase();
        for (const pb of presetBtns) {
          const match = pb.val === "" ? trimmed === "" : trimmed === pb.val.toUpperCase();
          pb.btn.classList.toggle("is-active", match);
        }
      };

      for (const entry of presetEntries) {
        const btn = makeEl("button", "opt-preset-btn", entry.label);
        btn.type = "button";
        btn.disabled = disabled;
        btn.addEventListener("click", () => {
          input.value = entry.val;
          onUpdate(entry.val);
          if (entry.val !== "") {
            f.clearedKeys.delete(optKey);
          } else if (origSet) {
            f.clearedKeys.add(optKey);
          }
          f.error = null;
          syncPresets(entry.val);
        });
        presetBtns.push({ val: entry.val, btn: btn });
        presetsRow.appendChild(btn);
      }
      syncPresets(currentVal);

      input.addEventListener("input", () => {
        onUpdate(input.value);
        if (input.value.trim() !== "") f.clearedKeys.delete(optKey);
        clearCatFormErrorInPlace();
        syncPresets(input.value);
      });

      field.append(input, presetsRow);
      return field;
    };

    const dlField = buildSpeedLimitField(
      t("taxonomySettings.fieldDlLimit", null, "Max Download Limit"),
      "max-download-limit",
      "data-tax-cat-dl-limit",
      f.maxDownloadLimit,
      orig.max_download_limit !== undefined && orig.max_download_limit !== null,
      (v) => {
        f.maxDownloadLimit = v;
      }
    );

    const ulField = buildSpeedLimitField(
      t("taxonomySettings.fieldUlLimit", null, "Max Upload Limit"),
      "max-upload-limit",
      "data-tax-cat-ul-limit",
      f.maxUploadLimit,
      orig.max_upload_limit !== undefined && orig.max_upload_limit !== null,
      (v) => {
        f.maxUploadLimit = v;
      }
    );

    const srField = makeEl("div", "field");
    srField.appendChild(
      addFieldHeader(
        t("taxonomySettings.fieldSeedRatio", null, "Seed Ratio"),
        "seed-ratio",
        orig.seed_ratio !== undefined && orig.seed_ratio !== null
      )
    );
    const srInput = document.createElement("input");
    srInput.type = "text";
    srInput.inputMode = "decimal";
    srInput.autocomplete = "off";
    srInput.setAttribute("data-tax-cat-seed-ratio", "true");
    srInput.placeholder = t("taxonomySettings.fieldSeedRatioPlaceholder", null, "Blank = inherit, 0 = unlimited, e.g. 2.0");
    srInput.value = f.seedRatio;
    srInput.disabled = disabled;
    srInput.addEventListener("input", () => {
      f.seedRatio = srInput.value;
      if (srInput.value.trim() !== "") f.clearedKeys.delete("seed-ratio");
      clearCatFormErrorInPlace();
    });
    srField.appendChild(srInput);

    const stField = makeEl("div", "field");
    stField.appendChild(
      addFieldHeader(
        t("taxonomySettings.fieldSeedTime", null, "Seed Time"),
        "seed-time",
        orig.seed_time !== undefined && orig.seed_time !== null
      )
    );
    const stInput = document.createElement("input");
    stInput.type = "text";
    stInput.autocomplete = "off";
    stInput.setAttribute("data-tax-cat-seed-time", "true");
    stInput.placeholder = t("taxonomySettings.fieldSeedTimePlaceholder", null, "Blank = inherit, minutes or duration (e.g. 0, 60, 2h)");
    stInput.value = f.seedTime;
    stInput.disabled = disabled;
    stInput.addEventListener("input", () => {
      f.seedTime = stInput.value;
      if (stInput.value.trim() !== "") f.clearedKeys.delete("seed-time");
      clearCatFormErrorInPlace();
    });
    stField.appendChild(stInput);

    const btSeqField = makeEl("div", "field");
    btSeqField.appendChild(
      addFieldHeader(
        t("taxonomySettings.fieldBtSeq", null, "BT Sequential Download"),
        "bt-sequential",
        typeof orig.bt_sequential === "boolean"
      )
    );
    const btSeqSelect = document.createElement("select");
    btSeqSelect.className = "select-control";
    btSeqSelect.setAttribute("data-tax-cat-bt-seq", "true");
    btSeqSelect.disabled = disabled;
    for (const optDef of [
      { value: "", label: t("opt.boolInherit", null, "Default (inherit)") },
      { value: "true", label: t("opt.boolTrue", null, "Enabled (true)") },
      { value: "false", label: t("opt.boolFalse", null, "Disabled (false)") },
    ]) {
      const o = document.createElement("option");
      o.value = optDef.value;
      o.textContent = optDef.label;
      btSeqSelect.appendChild(o);
    }
    btSeqSelect.value = f.btSequential;
    btSeqSelect.addEventListener("change", () => {
      f.btSequential = btSeqSelect.value;
      if (btSeqSelect.value !== "") f.clearedKeys.delete("bt-sequential");
      f.error = null;
    });
    btSeqField.appendChild(btSeqSelect);

    grid.append(nameField, saveDirField, tempDirField, dlField, ulField, srField, stField, btSeqField);
    form.appendChild(grid);

    const advDefs = getCategoryAdvancedOptionDefs();
    if (advDefs.length > 0) {
      const advWrap = makeEl("div", "tax-adv-wrap");
      const advCount = countAdvancedCategoryValues(f);
      const advToggle = makeEl("button", "tax-adv-toggle");
      advToggle.type = "button";
      advToggle.setAttribute("data-tax-cat-adv-toggle", "true");
      advToggle.setAttribute("aria-expanded", String(f.advancedOpen));
      advToggle.appendChild(makeEl("span", "tax-adv-chevron", f.advancedOpen ? "▾" : "▸"));
      advToggle.appendChild(
        makeEl(
          "span",
          "",
          advCount > 0
            ? t("taxonomySettings.advancedToggleCount", { count: advCount }, "Advanced Category Options (" + advCount + " set)")
            : t("taxonomySettings.advancedToggle", null, "Advanced Category Options")
        )
      );
      advToggle.addEventListener("click", () => {
        f.advancedOpen = !f.advancedOpen;
        renderContent();
      });
      advWrap.appendChild(advToggle);

      if (f.advancedOpen) {
        const advGrid = makeEl("div", "tax-adv-grid");
        for (const def of advDefs) {
          const key = def.key;
          const isRedacted = REDACTED_ON_READ_KEYS.has(key);
          const hadOrig = Object.prototype.hasOwnProperty.call(f.originalAdvanced, key);
          const isCleared = f.clearedKeys.has(key);
          const curVal = f.advanced[key] !== undefined ? String(f.advanced[key]) : "";

          const cell = makeEl("div", "field tax-adv-field");
          const lbl = def.labelKey ? t(def.labelKey, null, def.label || key) : (def.label || key);
          const headerRow = addFieldHeader(lbl, key, hadOrig);
          if (isRedacted && hadOrig && !isCleared) {
            headerRow.appendChild(makeEl("span", "badge badge-warn", t("settings.redactedTag", null, "Redacted on read")));
          }
          cell.appendChild(headerRow);

          if (def.type === "bool") {
            const sel = document.createElement("select");
            sel.className = "select-control";
            sel.setAttribute("data-tax-adv-key", key);
            sel.disabled = disabled || isCleared;
            for (const optDef of [
              { value: "", label: t("opt.boolInherit", null, "Default (inherit)") },
              { value: "true", label: t("opt.boolTrue", null, "Enabled (true)") },
              { value: "false", label: t("opt.boolFalse", null, "Disabled (false)") },
            ]) {
              const o = document.createElement("option");
              o.value = optDef.value;
              o.textContent = optDef.label;
              sel.appendChild(o);
            }
            sel.value = curVal;
            sel.addEventListener("change", () => {
              f.advanced[key] = sel.value;
              if (sel.value !== "") f.clearedKeys.delete(key);
              f.error = null;
            });
            cell.appendChild(sel);
          } else if (def.type === "headers" || key === "header") {
            const ta = document.createElement("textarea");
            ta.rows = 2;
            ta.spellcheck = false;
            ta.setAttribute("data-tax-adv-key", key);
            ta.placeholder = isRedacted && hadOrig
              ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
              : t("settings.headerPlaceholder", null, "Header-Name: value (one per line)");
            ta.value = curVal;
            ta.disabled = disabled || isCleared;
            ta.addEventListener("input", () => {
              f.advanced[key] = ta.value;
              if (ta.value.trim() !== "") f.clearedKeys.delete(key);
              f.error = null;
            });
            cell.appendChild(ta);
          } else {
            const inp = document.createElement("input");
            inp.type = "text";
            inp.spellcheck = false;
            inp.setAttribute("data-tax-adv-key", key);
            inp.placeholder = isRedacted && hadOrig
              ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
              : (def.placeholder ? String(def.placeholder) : "");
            inp.value = curVal;
            inp.disabled = disabled || isCleared;
            inp.addEventListener("input", () => {
              f.advanced[key] = inp.value;
              if (inp.value.trim() !== "") f.clearedKeys.delete(key);
              f.error = null;
            });
            cell.appendChild(inp);
          }

          if (isEdit && isCleared && hadOrig) {
            cell.appendChild(
              makeEl("span", "field-disabled-note", t("taxonomySettings.willClearHint", null, "Marked for removal on save (reverts to inherited value)."))
            );
          }
          advGrid.appendChild(cell);
        }
        advWrap.appendChild(advGrid);
      }
      form.appendChild(advWrap);
    }

    catFormErrEl = makeEl(
      "div",
      "bt-bans-form-error" + (f.error ? "" : " hidden"),
      f.error ? renderDescriptor(f.error) : ""
    );
    catFormErrEl.setAttribute("role", "alert");
    form.appendChild(catFormErrEl);

    const footer = makeEl("div", "tax-form-footer");
    const btnCancel = makeEl("button", "btn btn-secondary btn-sm", t("taxonomySettings.cancel", null, "Cancel"));
    btnCancel.type = "button";
    btnCancel.disabled = disabled;
    btnCancel.addEventListener("click", () => {
      resetCategoryFormState();
      renderContent();
    });
    const isSaving = disabled && (localState.taxonomy.mutatingAction === "create-cat" || localState.taxonomy.mutatingAction === "save-cat");
    const btnSave = makeEl(
      "button",
      "btn btn-primary btn-sm",
      isSaving
        ? t("taxonomySettings.saving", null, "Saving...")
        : isEdit
          ? t("taxonomySettings.saveSubmit", null, "Save Category")
          : t("taxonomySettings.createSubmit", null, "Create Category")
    );
    btnSave.type = "submit";
    btnSave.setAttribute("data-tax-cat-submit", "true");
    btnSave.disabled = disabled;
    footer.append(btnCancel, btnSave);
    form.appendChild(footer);

    return form;
  }

  function renderTaxonomySection() {
    const sec = makeEl("section", "settings-section tax-settings-section");
    sec.setAttribute("data-taxonomy-status", localState.taxonomy.status);

    const head = makeEl("div", "settings-section-head");
    const titleWrap = makeEl("div", "");
    titleWrap.appendChild(
      makeEl("h3", "settings-section-title", t("taxonomySettings.title", null, "Categories & Tags (Live API v2)"))
    );
    titleWrap.appendChild(
      makeEl(
        "p",
        "settings-section-desc",
        t(
          "taxonomySettings.subtitle",
          null,
          "Manage download categories (save paths, speed limits, seeding rules) and global task tags."
        )
      )
    );
    const headActions = makeEl("div", "settings-section-actions");
    const caps = getCapabilities();
    if (hasTaxonomyCapability()) {
      const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("taxonomySettings.refresh", null, "Refresh"));
      btnRefresh.type = "button";
      btnRefresh.setAttribute("data-tax-refresh", "true");
      btnRefresh.disabled = localState.taxonomy.status === SECTION_STATUS.LOADING || localState.taxonomy.mutating;
      btnRefresh.addEventListener("click", () => loadTaxonomySettings(true));
      headActions.appendChild(btnRefresh);
    }
    head.append(titleWrap, headActions);
    sec.appendChild(head);

    if (!hasTaxonomyCapability() || localState.taxonomy.status === SECTION_STATUS.DISABLED) {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "taxonomySettings.apiV2Disabled",
            null,
            "Categories and tags management requires Native API v2 (/api/v2/categories, /api/v2/tags), which is currently disabled or unavailable on this daemon."
          )
        )
      );
      return sec;
    }

    if (localState.taxonomy.status === SECTION_STATUS.AUTH) {
      sec.appendChild(
        makeEl(
          "div",
          "settings-notice settings-notice--warn",
          t(
            "taxonomySettings.authRequired",
            null,
            "Authentication required to manage categories and tags. Enter your RPC secret in the top bar and click Refresh."
          )
        )
      );
      return sec;
    }

    if (localState.taxonomy.status === SECTION_STATUS.LOADING && localState.taxonomy.categories.length === 0 && localState.taxonomy.tags.length === 0) {
      sec.appendChild(makeEl("div", "settings-loading", t("taxonomySettings.loading", null, "Loading categories and tags...")));
      return sec;
    }

    if (localState.taxonomy.error) {
      sec.appendChild(
        makeEl("div", "settings-notice settings-notice--warn", renderDescriptor(localState.taxonomy.error))
      );
    }

    const inheritLabel = t("taxonomySettings.inherit", null, "Inherit");

    if (caps.hasCategories) {
      const catPanel = makeEl("div", "tax-panel");
      const catHead = makeEl("div", "tax-subhead");
      const catTitleGroup = makeEl("div", "tax-subhead-group");
      catTitleGroup.appendChild(makeEl("h4", "tax-subhead-title", t("taxonomySettings.categoriesTitle", null, "Categories")));
      catTitleGroup.appendChild(makeEl("span", "badge badge-muted", String(localState.taxonomy.categories.length)));
      const btnNewCat = makeEl("button", "btn btn-primary btn-sm", t("taxonomySettings.newCategory", null, "+ New Category"));
      btnNewCat.type = "button";
      btnNewCat.setAttribute("data-tax-cat-new", "true");
      btnNewCat.disabled = localState.taxonomy.mutating;
      btnNewCat.addEventListener("click", openCreateCategoryForm);
      catHead.append(catTitleGroup, btnNewCat);
      catPanel.appendChild(catHead);

      if (localState.taxonomy.catForm.open) {
        catPanel.appendChild(renderCategoryFormCard());
      }

      if (localState.taxonomy.categories.length === 0) {
        catPanel.appendChild(
          makeEl(
            "div",
            "settings-empty",
            t("taxonomySettings.categoriesEmpty", null, 'No categories configured yet. Click "+ New Category" to create one.')
          )
        );
      } else {
        const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
        const table = makeEl("table", "table tax-cat-table");
        const thead = document.createElement("thead");
        const headRow = document.createElement("tr");
        for (const colLabel of [
          t("taxonomySettings.colName", null, "Name"),
          t("taxonomySettings.colSaveDir", null, "Save Dir"),
          t("taxonomySettings.colLimits", null, "DL / UL Limit"),
          t("taxonomySettings.colSeeding", null, "Seed Ratio / Time"),
          t("taxonomySettings.colTasks", null, "Tasks"),
          t("taxonomySettings.colActions", null, "Actions"),
        ]) {
          headRow.appendChild(makeEl("th", "", colLabel));
        }
        thead.appendChild(headRow);

        const tbody = document.createElement("tbody");
        for (const cat of localState.taxonomy.categories) {
          const tr = document.createElement("tr");
          const catName = String(cat.name || "");
          tr.setAttribute("data-tax-cat-row", catName);

          const tdName = document.createElement("td");
          const nameWrap = makeEl("div", "tax-cat-name-cell");
          nameWrap.appendChild(makeEl("span", "tax-cat-name-text", catName));
          const extraOptsCount =
            cat.options && typeof cat.options === "object"
              ? Object.keys(cat.options).filter((k) => !CATEGORY_PRIMARY_OPTION_KEYS.has(k)).length
              : 0;
          if (extraOptsCount > 0) {
            nameWrap.appendChild(
              makeEl(
                "span",
                "badge badge-muted",
                t("taxonomySettings.extraOptsCount", { count: extraOptsCount }, "+" + extraOptsCount + " opt")
              )
            );
          }
          tdName.appendChild(nameWrap);

          const tdDir = document.createElement("td");
          if (cat.save_dir) {
            tdDir.appendChild(makeEl("span", "table-mono", String(cat.save_dir)));
          } else {
            tdDir.appendChild(makeEl("span", "tax-muted-val", inheritLabel));
          }

          const tdLimits = document.createElement("td");
          const dlStr =
            cat.max_download_limit !== undefined && cat.max_download_limit !== null
              ? kakera.taxonomy.formatRateDisplay(cat.max_download_limit)
              : "";
          const ulStr =
            cat.max_upload_limit !== undefined && cat.max_upload_limit !== null
              ? kakera.taxonomy.formatRateDisplay(cat.max_upload_limit)
              : "";
          if (dlStr || ulStr) {
            tdLimits.textContent = (dlStr || inheritLabel) + " / " + (ulStr || inheritLabel);
          } else {
            tdLimits.appendChild(makeEl("span", "tax-muted-val", inheritLabel));
          }

          const tdSeed = document.createElement("td");
          const srStr = cat.seed_ratio !== undefined && cat.seed_ratio !== null ? String(cat.seed_ratio) : "";
          const stStr = cat.seed_time !== undefined && cat.seed_time !== null && cat.seed_time !== "" ? String(cat.seed_time) : "";
          if (srStr || stStr) {
            tdSeed.textContent = (srStr || inheritLabel) + " / " + (stStr || inheritLabel);
          } else {
            tdSeed.appendChild(makeEl("span", "tax-muted-val", inheritLabel));
          }

          const tdCount = makeEl("td", "table-num", String(typeof cat.task_count === "number" ? cat.task_count : 0));

          const tdActions = makeEl("td", "tax-actions-cell");
          const btnEdit = makeEl("button", "btn btn-secondary btn-sm", t("taxonomySettings.edit", null, "Edit"));
          btnEdit.type = "button";
          btnEdit.setAttribute("data-tax-cat-edit", catName);
          btnEdit.disabled = localState.taxonomy.mutating;
          btnEdit.addEventListener("click", () => openEditCategoryForm(cat));

          const btnDel = makeEl("button", "btn btn-danger btn-sm", t("taxonomySettings.delete", null, "Delete"));
          btnDel.type = "button";
          btnDel.setAttribute("data-tax-cat-delete", catName);
          btnDel.disabled = localState.taxonomy.mutating;
          btnDel.addEventListener("click", () => confirmAndDeleteCategory(cat));

          tdActions.append(btnEdit, btnDel);
          tr.append(tdName, tdDir, tdLimits, tdSeed, tdCount, tdActions);
          tbody.appendChild(tr);
        }

        table.append(thead, tbody);
        tableWrap.appendChild(table);
        catPanel.appendChild(tableWrap);
      }
      sec.appendChild(catPanel);
    }

    if (caps.hasTags) {
      const tagPanel = makeEl("div", "tax-panel");
      const tagHead = makeEl("div", "tax-subhead");
      const tagTitleGroup = makeEl("div", "tax-subhead-group");
      tagTitleGroup.appendChild(makeEl("h4", "tax-subhead-title", t("taxonomySettings.tagsTitle", null, "Tags")));
      tagTitleGroup.appendChild(makeEl("span", "badge badge-muted", String(localState.taxonomy.tags.length)));
      tagHead.appendChild(tagTitleGroup);
      tagPanel.appendChild(tagHead);

      const tagForm = makeEl("form", "tax-tag-create-form");
      tagForm.noValidate = true;
      tagForm.addEventListener("submit", (ev) => {
        ev.preventDefault();
        submitCreateTagsForm();
      });

      const tagRow = makeEl("div", "tax-tag-create-row");
      const tagField = makeEl("div", "field tax-tag-input-field");
      const tagLbl = makeEl("label", "sr-only", t("taxonomySettings.tagInputLabel", null, "New Tag(s)"));
      tagLbl.setAttribute("for", "settings-tax-tag-input");
      const tagInput = document.createElement("input");
      tagInput.id = "settings-tax-tag-input";
      tagInput.type = "text";
      tagInput.autocomplete = "off";
      tagInput.setAttribute("data-tax-tag-input", "true");
      tagInput.placeholder = t("taxonomySettings.tagInputPlaceholder", null, "Enter tag name(s), comma-separated (e.g. 4k, pt)");
      tagInput.value = localState.taxonomy.tagForm.name;
      tagInput.disabled = localState.taxonomy.mutating;
      let tagFormErrEl = null;
      tagInput.addEventListener("input", () => {
        localState.taxonomy.tagForm.name = tagInput.value;
        if (localState.taxonomy.tagForm.error) {
          localState.taxonomy.tagForm.error = null;
          if (tagFormErrEl) {
            tagFormErrEl.textContent = "";
            tagFormErrEl.classList.add("hidden");
          }
        }
      });
      tagField.append(tagLbl, tagInput);

      const isCreatingTag = localState.taxonomy.mutating && localState.taxonomy.mutatingAction === "create-tag";
      const btnCreateTag = makeEl(
        "button",
        "btn btn-primary btn-sm",
        isCreatingTag
          ? t("taxonomySettings.creatingTag", null, "Creating...")
          : t("taxonomySettings.createTagBtn", null, "Create Tag")
      );
      btnCreateTag.type = "submit";
      btnCreateTag.setAttribute("data-tax-tag-submit", "true");
      btnCreateTag.disabled = localState.taxonomy.mutating;

      tagRow.append(tagField, btnCreateTag);
      tagForm.appendChild(tagRow);

      tagFormErrEl = makeEl(
        "div",
        "bt-bans-form-error" + (localState.taxonomy.tagForm.error ? "" : " hidden"),
        localState.taxonomy.tagForm.error ? renderDescriptor(localState.taxonomy.tagForm.error) : ""
      );
      tagFormErrEl.setAttribute("role", "alert");
      tagForm.appendChild(tagFormErrEl);
      tagPanel.appendChild(tagForm);

      if (localState.taxonomy.tags.length === 0) {
        tagPanel.appendChild(
          makeEl(
            "div",
            "settings-empty",
            t("taxonomySettings.tagsEmpty", null, "No tags created yet. Add a tag below or assign tags on any task.")
          )
        );
      } else {
        const tagsGrid = makeEl("div", "chip-group tax-tags-grid");
        for (const tag of localState.taxonomy.tags) {
          const name = String(tag.name || "");
          const count = typeof tag.task_count === "number" ? tag.task_count : 0;

          const pill = makeEl("span", "chip tax-tag-item");
          pill.setAttribute("data-tax-tag-item", name);

          const labelEl = makeEl("span", "tax-tag-name", "#" + name);
          const countEl = makeEl("span", "taxonomy-chip-count", String(count));
          const delBtn = makeEl("button", "tag-chip-remove", "×");
          delBtn.type = "button";
          delBtn.disabled = localState.taxonomy.mutating;
          delBtn.setAttribute("data-tax-tag-delete", name);
          delBtn.setAttribute(
            "aria-label",
            t("taxonomySettings.deleteTagAria", { name: name }, "Delete tag " + name)
          );
          delBtn.addEventListener("click", () => confirmAndDeleteTag(tag));

          pill.append(labelEl, countEl, delBtn);
          tagsGrid.appendChild(pill);
        }
        tagPanel.appendChild(tagsGrid);
      }

      sec.appendChild(tagPanel);
    }

    return sec;
  }

  function renderContent() {
    if (!refs.content) return;
    refs.content.replaceChildren();
    activeFieldHandles.clear();
    refs.proxyBtnDiscard = null;
    refs.proxyBtnSave = null;
    btBansRefs.tbody = null;
    btBansRefs.tableWrap = null;
    btBansRefs.emptyEl = null;
    btBansRefs.countEl = null;
    btBansRefs.clearBtn = null;
    btBansRefs.formErrorEl = null;

    const section = localState.activeSection;
    if (rtModule && rtModule.isSectionId(section)) {
      refs.content.appendChild(rtModule.renderSection(section));
      return;
    }
    if (section === "automation") {
      if (automationModule) {
        refs.content.appendChild(automationModule.renderSection());
      } else {
        refs.content.appendChild(
          makeEl("div", "settings-empty", t("settings.automationUnavailable", null, "Automation module is unavailable."))
        );
      }
      return;
    }
    if (section === "taxonomy") {
      refs.content.appendChild(renderTaxonomySection());
      return;
    }
    if (section === "proxy-rules") {
      refs.content.appendChild(renderProxyRulesSection());
      return;
    }
    if (section === "http-cookies") {
      if (cookiesModule) {
        refs.content.appendChild(cookiesModule.renderSection());
      } else {
        refs.content.appendChild(
          makeEl("div", "settings-empty", t("settings.cookiesUnavailable", null, "HTTP Cookies module is unavailable."))
        );
      }
      return;
    }
    if (section === "bt-bans") {
      refs.content.appendChild(renderBTBansSection());
      return;
    }
    if (section === "readonly") {
      refs.content.appendChild(renderReadOnlySection());
      return;
    }
    if (section === "custom") {
      refs.content.appendChild(renderCustomSection());
      return;
    }
    if (section === "startup") {
      refs.content.appendChild(renderStartupSection());
      return;
    }

    const categories = getCategories();
    const cat = categories.find((c) => c.id === section) || categories[0];
    if (cat) {
      localState.activeSection = cat.id;
      refs.content.appendChild(renderCategorySection(cat));
    }
  }

  function renderDirtyBar() {
    if (!refs.dirtyBar) return;
    const count = getTotalOptionsDirtyCount();
    if (count === 0) {
      refs.dirtyBar.replaceChildren();
      refs.dirtyBar.classList.add("hidden");
      return;
    }

    refs.dirtyBar.replaceChildren();
    refs.dirtyBar.classList.remove("hidden");

    const info = makeEl("div", "settings-dirty-info");
    info.appendChild(
      makeEl(
        "span",
        "settings-dirty-count",
        t("settings.dirtyCount", { count: count }, count + " unsaved option change(s)")
      )
    );

    const allDirtyKeys = Array.from(localState.draftPlane1.keys()).concat(Array.from(localState.draftCustom.keys()));
    const keysWrap = makeEl("div", "settings-dirty-keys");
    const maxShown = 6;
    for (let i = 0; i < Math.min(allDirtyKeys.length, maxShown); i++) {
      keysWrap.appendChild(makeEl("span", "settings-dirty-key-chip", allDirtyKeys[i]));
    }
    if (allDirtyKeys.length > maxShown) {
      keysWrap.appendChild(
        makeEl("span", "settings-dirty-key-chip", "+" + (allDirtyKeys.length - maxShown))
      );
    }
    info.appendChild(keysWrap);

    const actions = makeEl("div", "settings-dirty-actions");
    const btnDiscard = makeEl("button", "btn btn-secondary", t("settings.discard", null, "Discard"));
    btnDiscard.type = "button";
    btnDiscard.disabled = localState.savingOptions;
    btnDiscard.addEventListener("click", discardOptionChanges);

    const btnSave = makeEl(
      "button",
      "btn btn-primary",
      localState.savingOptions ? t("settings.saving", null, "Saving...") : t("settings.save", null, "Save Changes")
    );
    btnSave.type = "button";
    btnSave.disabled = localState.savingOptions;
    btnSave.addEventListener("click", saveGlobalOptionChanges);

    actions.append(btnDiscard, btnSave);
    refs.dirtyBar.append(info, actions);
  }

  function renderRtSaveBar() {
    if (!refs.rtSaveBar) return;
    if (!rtModule || typeof rtModule.renderSaveBar !== "function") {
      refs.rtSaveBar.replaceChildren();
      refs.rtSaveBar.classList.add("hidden");
      return;
    }
    const visible = Boolean(rtModule.renderSaveBar(refs.rtSaveBar));
    refs.rtSaveBar.classList.toggle("hidden", !visible);
  }

  function renderAll() {
    if (!isMounted || !rootEl) return;
    renderHeader();
    renderRemoteBanner();
    renderNav();
    renderContent();
    renderDirtyBar();
    renderRtSaveBar();
  }

  function createRuntimeConfigModule() {
    const factory = globalThis.kakeraRuntimeConfig;
    if (!factory || typeof factory.create !== "function" || !kakera) {
      return null;
    }
    try {
      return factory.create({
        kakera,
        getActiveSection: () => localState.activeSection,
        isActive: () => isActive,
        requestRender: () => {
          if (!isMounted) return;
          const active = document.activeElement;
          const keepStartupSearch = Boolean(
            localState.activeSection === "startup" && active && active.classList && active.classList.contains("settings-startup-search")
          );
          const selStart = keepStartupSearch && typeof active.selectionStart === "number" ? active.selectionStart : null;
          const selEnd = keepStartupSearch && typeof active.selectionEnd === "number" ? active.selectionEnd : null;
          renderNav();
          if (sectionNeedsRtSnapshot(localState.activeSection)) {
            renderContent();
            if (keepStartupSearch && refs.content) {
              const nextSearch = refs.content.querySelector(".settings-startup-search");
              if (nextSearch && typeof nextSearch.focus === "function") {
                nextSearch.focus();
                if (selStart !== null && typeof nextSearch.setSelectionRange === "function") {
                  try {
                    nextSearch.setSelectionRange(selStart, selEnd === null ? selStart : selEnd);
                  } catch (_) {
                  }
                }
              }
            }
          }
          renderRtSaveBar();
        },
        requestChromeRender: () => {
          if (!isMounted) return;
          renderNav();
          renderRtSaveBar();
        },
        navigateSection: (id) => navigateToSection(id),
        refreshGlobalOptions: () => loadGlobalOptions(false),
        refreshProxyRules: () => loadProxyRules(true),
        refreshBTBans: () => {
          if (localState.btBans.status === SECTION_STATUS.READY || localState.btBans.status === SECTION_STATUS.ERROR) {
            loadBTBans(true);
          }
        },
        suppressRemoteChange: (ms) => {
          suppressRemoteChangeUntil = Date.now() + Math.max(0, Number(ms) || 0);
        },
      });
    } catch (_) {
      return null;
    }
  }

  function createAutomationModule() {
    const factory = globalThis.kakeraAutomation;
    if (!factory || typeof factory.create !== "function" || !kakera) {
      return null;
    }
    try {
      return factory.create({
        kakera,
        isActive: () => isActive && localState.activeSection === "automation",
        requestRender: () => {
          if (!isMounted) return;
          if (localState.activeSection === "automation") {
            renderContent();
          }
        },
        navigateSection: (id) => navigateToSection(id),
        openTaskDetail: (gid) => {
          if (!gid || !kakera) return;
          if (kakera.bus && typeof kakera.bus.emit === "function") {
            kakera.bus.emit("detail:open", { gid: String(gid) });
          }
        },
      });
    } catch (_) {
      return null;
    }
  }

  function createCookiesModule() {
    const factory = globalThis.kakeraCookies;
    if (!factory || typeof factory.create !== "function" || !kakera) {
      return null;
    }
    try {
      return factory.create({
        kakera,
        isActive: () => isActive && localState.activeSection === "http-cookies",
        requestRender: () => {
          if (!isMounted) return;
          if (localState.activeSection === "http-cookies") {
            renderContent();
          }
        },
        navigateSection: (id) => navigateToSection(id),
      });
    } catch (_) {
      return null;
    }
  }

  function mount(apiOrContainer) {
    kakera =
      (apiOrContainer && typeof apiOrContainer.rpcCall === "function" ? apiOrContainer : null) ||
      globalThis.kakera ||
      null;
    rootEl = apiOrContainer instanceof Element ? apiOrContainer : document.getElementById("view-settings");
    if (!rootEl) return;

    buildShell();
    isMounted = true;
    lastApiV2Cap = Boolean(getCapabilities().apiV2);
    rtModule = createRuntimeConfigModule();
    automationModule = createAutomationModule();
    cookiesModule = createCookiesModule();
    renderAll();

    if (kakera && kakera.bus && typeof kakera.bus.on === "function") {
      kakera.bus.on("settings:remote-changed", (payload) => {
        if (Date.now() < suppressRemoteChangeUntil) {
          return;
        }
        const keys = payload && Array.isArray(payload.keys) ? payload.keys.map(String) : [];
        localState.remoteChanged.active = true;
        localState.remoteChanged.keys = keys;
        if (isMounted) {
          renderRemoteBanner();
        }
      });

      kakera.bus.on("session:reset", () => {
        resetSessionData();
        if (rtModule) {
          rtModule.onSessionReset();
        }
        if (automationModule) {
          automationModule.onSessionReset();
        }
        if (cookiesModule) {
          cookiesModule.onSessionReset();
        }
        if (isMounted) {
          renderAll();
        }
      });

      kakera.bus.on("auth:changed", () => {
        resetSessionData();
        if (rtModule) {
          rtModule.onAuthChanged();
        }
        if (automationModule) {
          automationModule.onAuthChanged();
        }
        if (cookiesModule) {
          cookiesModule.onAuthChanged();
        }
        if (isMounted) {
          renderAll();
        }
        if (isActive) {
          loadGlobalOptions(true);
          if (getCapabilities().apiV2) {
            loadProxyRules(true);
            if (localState.activeSection === "bt-bans") {
              loadBTBans(true);
            }
            if (localState.activeSection === "taxonomy") {
              loadTaxonomySettings(true);
            }
            if (localState.activeSection === "automation" && automationModule) {
              automationModule.onActivate(true);
            }
            if (localState.activeSection === "http-cookies" && cookiesModule) {
              cookiesModule.onActivate(true);
            }
          }
        }
      });
    }
  }

  function onStateChange() {
    if (!isMounted) return;
    if (rtModule) {
      rtModule.onStateChange();
    }
    if (automationModule) {
      automationModule.onStateChange();
    }
    if (cookiesModule) {
      cookiesModule.onStateChange();
    }
    const nowApiV2 = Boolean(getCapabilities().apiV2);
    if (nowApiV2 !== lastApiV2Cap) {
      lastApiV2Cap = nowApiV2;
      if (nowApiV2 && isActive && (localState.proxy.status === SECTION_STATUS.DISABLED || localState.proxy.status === SECTION_STATUS.IDLE)) {
        loadProxyRules(true);
      } else if (!nowApiV2) {
        proxyLoadSeq++;
        localState.proxy.status = SECTION_STATUS.DISABLED;
        localState.proxy.serverRules = [];
        localState.proxy.draftRules = [];
        localState.proxy.dirty = false;
        localState.proxy.error = null;
        localState.proxy.rowErrors.clear();
        renderNav();
        if (localState.activeSection === "proxy-rules") {
          renderContent();
        }
      }
      if (nowApiV2) {
        if (
          isActive &&
          localState.activeSection === "bt-bans" &&
          (localState.btBans.status === SECTION_STATUS.DISABLED || localState.btBans.status === SECTION_STATUS.IDLE)
        ) {
          loadBTBans(true);
        } else if (localState.btBans.status === SECTION_STATUS.DISABLED) {
          localState.btBans.status = SECTION_STATUS.IDLE;
        }
      } else {
        btBansLoadSeq++;
        localState.btBans.status = SECTION_STATUS.DISABLED;
        localState.btBans.data = null;
        localState.btBans.error = null;
        localState.btBans.mutating = false;
        localState.btBans.mutatingAction = "";
        localState.btBans.unbanningPrefix = "";
        localState.btBans.form.error = null;
        if (localState.activeSection === "bt-bans") {
          renderContent();
        }
      }
    }
    if (hasTaxonomyCapability()) {
      if (
        isActive &&
        localState.activeSection === "taxonomy" &&
        (localState.taxonomy.status === SECTION_STATUS.DISABLED || localState.taxonomy.status === SECTION_STATUS.IDLE)
      ) {
        loadTaxonomySettings(true);
      } else if (localState.taxonomy.status === SECTION_STATUS.DISABLED) {
        localState.taxonomy.status = SECTION_STATUS.IDLE;
      }
    } else if (localState.taxonomy.status !== SECTION_STATUS.DISABLED) {
      taxonomyLoadSeq++;
      localState.taxonomy.status = SECTION_STATUS.DISABLED;
      localState.taxonomy.categories = [];
      localState.taxonomy.tags = [];
      localState.taxonomy.error = null;
      if (localState.activeSection === "taxonomy") {
        renderContent();
      }
    }
  }

  function onLocaleChange() {
    if (!isMounted) return;
    renderAll();
  }

  function isValidSectionId(secId) {
    if (!secId) return false;
    if (
      secId === "automation" ||
      secId === "taxonomy" ||
      secId === "proxy-rules" ||
      secId === "http-cookies" ||
      secId === "bt-bans" ||
      secId === "readonly" ||
      secId === "custom" ||
      secId === "startup"
    ) {
      return true;
    }
    if (rtModule && rtModule.isSectionId(secId)) {
      return true;
    }
    return getCategories().some((c) => c.id === secId);
  }

  function onViewActivate(view, param) {
    if (view && view !== "settings") {
      isActive = false;
      return;
    }
    isActive = true;
    if (param && isValidSectionId(param)) {
      localState.activeSection = param;
    }
    if (!isMounted) return;
    renderAll();
    loadGlobalOptions(false);
    if (sectionNeedsRtSnapshot(localState.activeSection)) {
      rtModule.ensureLoaded(false);
    }
    if (
      getCapabilities().apiV2 &&
      (localState.proxy.status === SECTION_STATUS.IDLE || localState.proxy.status === SECTION_STATUS.DISABLED || localState.proxy.status === SECTION_STATUS.ERROR)
    ) {
      loadProxyRules(false);
    }
    if (
      localState.activeSection === "bt-bans" &&
      (localState.btBans.status === SECTION_STATUS.IDLE || localState.btBans.status === SECTION_STATUS.DISABLED || localState.btBans.status === SECTION_STATUS.ERROR)
    ) {
      loadBTBans(false);
    }
      if (localState.activeSection === "taxonomy" && !localState.taxonomy.mutating) {
        loadTaxonomySettings(true);
      }
      if (localState.activeSection === "automation" && automationModule) {
        automationModule.onActivate();
      }
      if (localState.activeSection === "http-cookies" && cookiesModule) {
        cookiesModule.onActivate();
      }
  }

  function onViewDeactivate(prevView) {
    if (!prevView || prevView === "settings") {
      isActive = false;
      if (automationModule && typeof automationModule.onDeactivate === "function") {
        automationModule.onDeactivate();
      }
    }
  }

  if (globalThis.kakera && typeof globalThis.kakera.register === "function") {
    globalThis.kakera.register("settings", {
      mount,
      onStateChange,
      onLocaleChange,
      onViewActivate,
      onViewDeactivate,
      validateProxyUrlInput,
    });
  }
})();
