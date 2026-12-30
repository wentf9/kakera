(() => {
  "use strict";

  const V = globalThis.kakeraConfigValidators;
  const W = globalThis.kakeraConfigWidgets;

  const CONFIG_PATH = "/kakera/api/v1/config";
  const RESET_PATH = "/kakera/api/v1/config/reset";
  const RELOAD_PATH = "/kakera/api/v1/config/reload";
  const ROTATION_TIMEOUT_MS = 30000;

  const SECTION_PREFIX = "cfg-";

  // Preferred UX ordering for the 15 known sections; any unknown section from schema.sections is appended automatically.
  const SECTION_ORDER = Object.freeze([
    "download",
    "storage",
    "network",
    "proxy",
    "bt",
    "streaming",
    "schedule",
    "automation",
    "hooks",
    "extproto",
    "compat",
    "server",
    "api",
    "webui",
    "log",
  ]);

  const DANGER_KEYS = new Set([
    "server.secret",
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
  const HIGH_RISK_ENABLE_KEYS = new Set([
    "compat.aria2.allow_shutdown",
  ]);
  const CRITICAL_ENTRY_KEYS = new Set([
    ...DANGER_KEYS,
    ...ENTRY_TOGGLE_KEYS,
    ...HIGH_RISK_ENABLE_KEYS,
  ]);

  const SOURCE_META = Object.freeze({
    default: Object.freeze({ labelKey: "cfg.source.default", label: "Default", cls: "badge-muted" }),
    yaml: Object.freeze({ labelKey: "cfg.source.yaml", label: "YAML", cls: "badge-info" }),
    db: Object.freeze({ labelKey: "cfg.source.db", label: "Saved (DB)", cls: "badge-ok" }),
    env: Object.freeze({ labelKey: "cfg.source.env", label: "Env", cls: "badge-warn" }),
    cli: Object.freeze({ labelKey: "cfg.source.cli", label: "CLI", cls: "badge-warn" }),
    runtime: Object.freeze({ labelKey: "cfg.source.runtime", label: "Runtime", cls: "badge-active" }),
  });

  // UI-only layout subcards for bt.anti_leech.* inside the unified bt section.
  // Any unknown future bt.anti_leech.* key from schema automatically falls into "core".
  const BT_ANTI_LEECH_SUBGROUP_DEFS = Object.freeze([
    Object.freeze({ id: "core", titleKey: "cfg.subgroup.btAntiLeech.core", title: "Core Switch & Mode" }),
    Object.freeze({ id: "download", titleKey: "cfg.subgroup.btAntiLeech.download", title: "Download-Phase Protection" }),
    Object.freeze({ id: "lists", titleKey: "cfg.subgroup.btAntiLeech.lists", title: "IP & Client Allow/Block Lists" }),
    Object.freeze({ id: "progress", titleKey: "cfg.subgroup.btAntiLeech.progress", title: "Progress Cheat Detection" }),
  ]);

  const BT_ANTI_LEECH_SUBGROUPS = Object.freeze({
    "bt.anti_leech.enabled": "core",
    "bt.anti_leech.mode": "core",
    "bt.anti_leech.ban_ttl": "core",
    "bt.anti_leech.persist_bans": "core",
    "bt.anti_leech.use_builtin_rules": "core",
    "bt.anti_leech.ignore_private_ips": "core",
    "bt.anti_leech.strict_tit_for_tat": "download",
    "bt.anti_leech.stall_upload_pause_enabled": "download",
    "bt.anti_leech.stall_upload_timeout": "download",
    "bt.anti_leech.stall_upload_min_bytes": "download",
    "bt.anti_leech.allowed_cidrs": "lists",
    "bt.anti_leech.blocked_cidrs": "lists",
    "bt.anti_leech.allowed_peer_ids": "lists",
    "bt.anti_leech.blocked_peer_ids": "lists",
    "bt.anti_leech.allowed_client_names": "lists",
    "bt.anti_leech.blocked_client_names": "lists",
    "bt.anti_leech.rule_subscribe_urls": "lists",
    "bt.anti_leech.rule_refresh_interval": "lists",
    "bt.anti_leech.progress_cheat_enabled": "progress",
    "bt.anti_leech.min_torrent_size": "progress",
    "bt.anti_leech.min_upload_bytes": "progress",
    "bt.anti_leech.max_unreported_bytes": "progress",
    "bt.anti_leech.max_progress_diff": "progress",
    "bt.anti_leech.max_rewind_diff": "progress",
    "bt.anti_leech.max_upload_ratio": "progress",
  });

  // Lightweight UI-only placeholder/hint decorator map (ZERO schema duplication).
  const UI_DECORATORS = Object.freeze({
    "server.listen_addr": Object.freeze({ placeholder: "127.0.0.1" }),
    "server.listen_port": Object.freeze({ placeholder: "6800" }),
    "server.cors_allow_origin": Object.freeze({ placeholder: "*" }),
    "server.tls_cert": Object.freeze({ placeholder: "/path/to/cert.pem", tlsPair: true }),
    "server.tls_key": Object.freeze({ placeholder: "/path/to/key.pem", tlsPair: true }),
    "webui.dir": Object.freeze({ placeholder: "/path/to/webui" }),
    "compat.aria2.path_prefix": Object.freeze({ placeholder: "/compat/aria2" }),
    "compat.qbittorrent.path_prefix": Object.freeze({ placeholder: "/compat/qbittorrent" }),
    "compat.transmission.path_prefix": Object.freeze({ placeholder: "/compat/transmission" }),
    "proxy.all_proxy": Object.freeze({ placeholder: "http://127.0.0.1:7890" }),
    "proxy.no_proxy": Object.freeze({ placeholder: "localhost\n127.0.0.1\n10.0.0.0/8" }),
    "network.dns_servers": Object.freeze({ placeholder: "1.1.1.1\n8.8.8.8" }),
    "network.doh_url": Object.freeze({ placeholder: "https://dns.google/dns-query" }),
    "download.seed_time": Object.freeze({ placeholder: "unlimited" }),
    "download.referer": Object.freeze({ placeholder: "https://example.com/" }),
    "bt.peer_id_prefix": Object.freeze({ placeholder: "-KK0100-" }),
    "bt.tracker_subscribe_urls": Object.freeze({ placeholder: "https://example.com/trackers_best.txt" }),
  });

  const DOWNLOAD_SUBGROUP_DEFS = Object.freeze([
    Object.freeze({ id: "speed", titleKey: "cfg.subgroup.download.speed", title: "Speed & Bandwidth" }),
    Object.freeze({ id: "connections", titleKey: "cfg.subgroup.download.connections", title: "Concurrency & Segmentation" }),
    Object.freeze({ id: "files", titleKey: "cfg.subgroup.download.files", title: "Files & Resume" }),
    Object.freeze({ id: "network", titleKey: "cfg.subgroup.download.network", title: "HTTP, Headers & TLS" }),
    Object.freeze({ id: "retries", titleKey: "cfg.subgroup.download.retries", title: "Retries & Timeouts" }),
    Object.freeze({ id: "bt", titleKey: "cfg.subgroup.download.bt", title: "BitTorrent Defaults" }),
  ]);

  const CFG_STATUS = Object.freeze({
    IDLE: "idle",
    LOADING: "loading",
    READY: "ready",
    DISABLED: "disabled",
    NOT_IMPLEMENTED: "not_implemented",
    ERROR: "error",
  });

  const CAP_STATE = Object.freeze({
    OK: "ok",
    API_OFF: "api_off",
    NO_RUNTIME_CONFIG: "no_runtime_config",
  });

  const UPDATE_MODE = Object.freeze({
    INPLACE: "inplace",
    RERENDER: "rerender",
    CHECK_PRESERVE: "check_preserve",
  });

  function i18nKey(key) {
    return key;
  }

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function asStringArray(val) {
    return Array.isArray(val) ? val.map((v) => String(v)) : [];
  }

  function humanizeSegment(seg) {
    return String(seg || "")
      .replace(/[._-]+/g, " ")
      .replace(/\b\w/g, (ch) => ch.toUpperCase())
      .trim();
  }

  function humanizeSection(sec) {
    const s = String(sec || "");
    if (s === "api") return "API";
    if (s === "bt") return "BitTorrent";
    if (s === "webui") return "WebUI";
    if (s === "extproto") return "External Protocols";
    if (s === "compat") return "Compatibility";
    return humanizeSegment(s);
  }

  function humanizeKey(key) {
    const parts = String(key || "").split(".");
    const leaf = parts.length > 1 ? parts.slice(1).join(" ") : parts[0];
    return humanizeSegment(leaf);
  }

  function sectionIdFor(secName) {
    const s = String(secName || "");
    return s.startsWith(SECTION_PREFIX) ? s : SECTION_PREFIX + s;
  }

  function sectionNameFromId(id) {
    const s = String(id || "");
    return s.startsWith(SECTION_PREFIX) ? s.slice(SECTION_PREFIX.length) : "";
  }

  function normalizeSnapshot(raw) {
    if (!raw || typeof raw !== "object") return null;
    if (!raw.values || typeof raw.values !== "object" || Array.isArray(raw.values)) return null;
    if (!raw.schema || typeof raw.schema !== "object" || !Array.isArray(raw.schema.fields)) return null;

    const schemaSections = asStringArray(raw.schema.sections);
    const fields = [];
    const fieldByKey = new Map();
    const fieldsBySection = new Map();
    const sectionSet = new Set(schemaSections);

    for (const f of raw.schema.fields) {
      if (!f || typeof f !== "object" || typeof f.key !== "string" || !f.key) continue;
      const sec = typeof f.section === "string" && f.section ? f.section : f.key.split(".")[0];
      sectionSet.add(sec);
      const norm = {
        key: f.key,
        section: sec,
        tier: f.tier === "tier1" ? "tier1" : "tier2",
        value_kind: typeof f.value_kind === "string" ? f.value_kind : "string",
        default: f.default,
        env_var: typeof f.env_var === "string" ? f.env_var : "",
        read_only: Boolean(f.read_only),
        startup_only: Boolean(f.startup_only),
        privileged: Boolean(f.privileged),
        deferred_when_bt_active: Boolean(f.deferred_when_bt_active),
        has_secret: Boolean(f.has_secret),
        secret_kind: typeof f.secret_kind === "string" ? f.secret_kind : "",
        enum_values: Array.isArray(f.enum_values) ? f.enum_values.map(String) : [],
      };
      fields.push(norm);
      fieldByKey.set(norm.key, norm);
      if (!fieldsBySection.has(sec)) fieldsBySection.set(sec, []);
      fieldsBySection.get(sec).push(norm);
    }

    // Order sections: SECTION_ORDER first (if present in schema), then any unknown sections from schema in order.
    const orderedSections = [];
    for (const name of SECTION_ORDER) {
      if (sectionSet.has(name)) orderedSections.push(name);
    }
    for (const name of schemaSections) {
      if (!orderedSections.includes(name)) orderedSections.push(name);
    }
    for (const name of sectionSet) {
      if (!orderedSections.includes(name)) orderedSections.push(name);
    }

    const sources = raw.sources && typeof raw.sources === "object" && !Array.isArray(raw.sources) ? raw.sources : {};
    return {
      values: raw.values,
      sources,
      schema: {
        version: Number(raw.schema.version) || 1,
        sections: orderedSections,
        fields,
        fieldByKey,
        fieldsBySection,
      },
      db_overrides: asStringArray(raw.db_overrides),
      runtime_overrides: asStringArray(raw.runtime_overrides),
      pending_fields: asStringArray(raw.pending_fields),
      bound_addr: typeof raw.bound_addr === "string" ? raw.bound_addr : "",
      config_file: typeof raw.config_file === "string" ? raw.config_file : "",
      has_secret: Boolean(raw.has_secret),
    };
  }

  function getDownloadSubgroup(fieldKey) {
    const leaf = fieldKey.startsWith("download.") ? fieldKey.slice("download.".length) : fieldKey;
    if (leaf === "max_overall_download_limit" || leaf === "max_overall_upload_limit") return "speed";
    if (leaf === "max_concurrent_downloads") return "connections";
    const taskOpts = globalThis.kakeraTaskOptions;
    if (taskOpts && typeof taskOpts.getOptionDef === "function") {
      const def = taskOpts.getOptionDef(leaf);
      if (def && def.category) return def.category;
    }
    return "files";
  }

  function create(host) {
    const kakera = host && host.kakera ? host.kakera : globalThis.kakera;

    const state = {
      status: CFG_STATUS.IDLE,
      loadSeq: 0,
      snapshot: null,
      draftByKey: new Map(),
      secretIntentByKey: new Map(),
      conflictKeys: new Set(),
      fieldErrorByKey: new Map(),
      badInputKeys: new Set(),
      bannerError: null,
      bannerNotice: null,
      urlBanner: null,
      pending409Patch: null,
      temporaryMode: false,
      forceReload: false,
      resetScope: "all",
      searchQuery: "",
      mutating: false,
      capKey: "",
      hadRuntimeConfig: false,
      liveAnnouncement: "",
    };

    const fieldHandles = new Map();
    let activeErrorBannerEl = null;
    let activeLiveRegionEl = null;
    const preserveUiStateByKey = new Map();
    let pendingStagedRelocateRule = null;
    let pendingScrollAnchor = "";
    if (W && typeof W.resetTransientState === "function") {
      W.resetTransientState();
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

    function showToast(key, params, kind, fallback) {
      if (kakera && typeof kakera.showToast === "function") {
        kakera.showToast(key, params, kind, fallback);
      }
    }

    function renderErrDesc(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      if (desc.key) {
        return t(desc.key, desc.params, desc.fallback !== undefined ? desc.fallback : desc.key);
      }
      return desc.fallback ? String(desc.fallback) : "";
    }

    function announceLive(msg) {
      state.liveAnnouncement = String(msg || "");
      if (activeLiveRegionEl) {
        activeLiveRegionEl.textContent = "";
        activeLiveRegionEl.textContent = state.liveAnnouncement;
      }
    }

    function getCapabilities() {
      return (kakera && kakera.state && kakera.state.capabilities) || {};
    }

    function capabilityState() {
      const caps = getCapabilities();
      if (!caps.apiV1) return CAP_STATE.API_OFF;
      if (!caps.hasRuntimeConfig) return CAP_STATE.NO_RUNTIME_CONFIG;
      return CAP_STATE.OK;
    }

    function computeCapKey() {
      const caps = getCapabilities();
      return String(Boolean(caps.apiV1)) + "|" + String(Boolean(caps.hasRuntimeConfig)) + "|" + String(Boolean(caps.hasConfigReload));
    }

    function getSchemaSections() {
      if (state.snapshot && state.snapshot.schema && state.snapshot.schema.sections.length > 0) {
        return state.snapshot.schema.sections;
      }
      return SECTION_ORDER;
    }

    function getSections() {
      return getSchemaSections().map((secName) => ({
        id: sectionIdFor(secName),
        section: secName,
        title: t("cfg.section." + secName + ".title", null, humanizeSection(secName)),
        desc: t("cfg.section." + secName + ".desc", null, ""),
      }));
    }

    function isSectionId(id) {
      const name = sectionNameFromId(id);
      if (!name) return false;
      return getSchemaSections().includes(name);
    }

    function getField(key) {
      return state.snapshot && state.snapshot.schema ? state.snapshot.schema.fieldByKey.get(key) || null : null;
    }

    function getAllFields() {
      return state.snapshot && state.snapshot.schema ? state.snapshot.schema.fields : [];
    }

    function getSectionFields(secName) {
      if (!state.snapshot || !state.snapshot.schema) return [];
      return state.snapshot.schema.fieldsBySection.get(secName) || [];
    }

    function privilegedFieldCount() {
      let count = 0;
      for (const f of getAllFields()) {
        if (f.privileged) count++;
      }
      return count;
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
      return active && isSectionId(host.getActiveSection());
    }

    function sourceOf(key) {
      const snap = state.snapshot;
      const src = snap && snap.sources ? snap.sources[key] : "";
      return Object.prototype.hasOwnProperty.call(SOURCE_META, src) ? src : "default";
    }

    function isReadOnly(field) {
      return Boolean(field && field.read_only);
    }

    function isPrivilegedLocked(field) {
      return Boolean(field && state.snapshot && !state.snapshot.has_secret && field.privileged);
    }

    function isEnvCliLocked(field) {
      const snap = state.snapshot;
      if (!snap || !field || state.temporaryMode) return false;
      if (isReadOnly(field) || isPrivilegedLocked(field) || field.tier === "tier1") return false;
      const src = sourceOf(field.key);
      return src === "env" || src === "cli";
    }

    function isOverridden(key) {
      const snap = state.snapshot;
      if (!snap) return false;
      return snap.db_overrides.includes(key) || snap.runtime_overrides.includes(key);
    }

    function isResettable(field, scope) {
      if (!field || !state.snapshot) return false;
      if (isReadOnly(field) || isPrivilegedLocked(field)) return false;
      const sc = scope || "all";
      const inDb = state.snapshot.db_overrides.includes(field.key);
      const inRt = state.snapshot.runtime_overrides.includes(field.key);
      if (sc === "db") return inDb;
      if (sc === "runtime") return inRt;
      return inDb || inRt;
    }

    function getServerRawValue(key) {
      if (!state.snapshot) return undefined;
      return V.readConfigValue(state.snapshot.values, key);
    }

    function getServerDraftValue(key) {
      const field = getField(key);
      if (!field || !state.snapshot) return undefined;
      return V.toDraftValue(field, getServerRawValue(key));
    }

    function getMergedValue(key) {
      if (state.draftByKey.has(key)) {
        return state.draftByKey.get(key).value;
      }
      return getServerDraftValue(key);
    }

    function describeError(err) {
      const status = err && typeof err.status === "number" ? err.status : 0;
      let titleKey = i18nKey("cfg.err.network");
      let fallback = "Network error";
      if (status === 400) {
        titleKey = i18nKey("cfg.err.badRequest");
        fallback = "The daemon rejected the request";
      } else if (status === 401) {
        titleKey = i18nKey("cfg.err.unauthorized");
        fallback = "Authentication required";
      } else if (status === 403) {
        titleKey = i18nKey("cfg.err.forbidden");
        fallback = "Protected field change rejected (no API secret configured)";
      } else if (status === 404) {
        titleKey = i18nKey("cfg.err.apiDisabled");
        fallback = "Native API v1 is disabled";
      } else if (status === 409) {
        titleKey = i18nKey("cfg.err.configLocked");
        fallback = "Field is locked by an environment variable or CLI flag";
      } else if (status === 501) {
        titleKey = i18nKey("cfg.err.notConfigured");
        fallback = "Runtime configuration API is not available";
      } else if (status === 503) {
        titleKey = i18nKey("cfg.err.unavailable");
        fallback = "Daemon is temporarily unavailable";
      } else if (status === 408 || status === 504) {
        titleKey = i18nKey("cfg.err.timeout");
        fallback = "Request timed out";
      } else if (status >= 500) {
        titleKey = i18nKey("cfg.err.internal");
        fallback = "Daemon internal error";
      } else if (err && err.cfgRotationTimeout) {
        titleKey = i18nKey("cfg.err.rotationTimeout");
        fallback = "Request timed out — the result is unknown. Refresh the page to confirm before retrying.";
      } else if (err && err.cfgInvalidResponse) {
        titleKey = i18nKey("cfg.err.invalidResponse");
        fallback = "Invalid response from daemon";
      }
      let detail = "";
      if (err && !err.cfgInvalidResponse && !err.cfgRotationTimeout) {
        detail = kakera && typeof kakera.formatErrorDetail === "function" ? kakera.formatErrorDetail(err) : String(err.message || "");
      }
      return { titleKey, fallback, detail, status };
    }

    // --- Cross-field validations ---

    function validateStorageBufferVsBlockSize() {
      const budgetKey = "storage.disk_buffer_budget";
      const blockKey = "storage.disk_block_size";
      if (
        (!state.draftByKey.has(budgetKey) && !state.draftByKey.has(blockKey)) ||
        state.fieldErrorByKey.has(budgetKey) ||
        state.fieldErrorByKey.has(blockKey)
      ) {
        return;
      }
      const budgetBytes = V.parseByteSize(String(getMergedValue(budgetKey) ?? "").trim());
      const blockBytes = V.parseByteSize(String(getMergedValue(blockKey) ?? "").trim());
      if (budgetBytes !== null && blockBytes !== null && budgetBytes < blockBytes) {
        const err = V.makeErrDesc(
          i18nKey("cfg.err.bufferBelowBlock"),
          null,
          "Disk buffer budget must be greater than or equal to disk block size."
        );
        if (state.draftByKey.has(budgetKey)) state.fieldErrorByKey.set(budgetKey, err);
        if (state.draftByKey.has(blockKey)) state.fieldErrorByKey.set(blockKey, err);
      }
    }

    function validateTlsCertKeyPair() {
      const certKey = "server.tls_cert";
      const keyKey = "server.tls_key";
      if (
        (!state.draftByKey.has(certKey) && !state.draftByKey.has(keyKey)) ||
        state.fieldErrorByKey.has(certKey) ||
        state.fieldErrorByKey.has(keyKey)
      ) {
        return;
      }
      const hasCert = String(getMergedValue(certKey) ?? "").trim() !== "";
      const hasKey = String(getMergedValue(keyKey) ?? "").trim() !== "";
      if (hasCert !== hasKey) {
        const err = V.makeErrDesc(
          i18nKey("cfg.err.tlsPairRequired"),
          null,
          "TLS certificate and TLS private key must both be set or both be empty."
        );
        if (state.draftByKey.has(certKey)) state.fieldErrorByKey.set(certKey, err);
        if (state.draftByKey.has(keyKey)) state.fieldErrorByKey.set(keyKey, err);
      }
    }

    function validateAutomationDrafts() {
      const defKey = "automation.rss.default_interval";
      const minKey = "automation.rss.min_interval";
      if (
        (!state.draftByKey.has(defKey) && !state.draftByKey.has(minKey)) ||
        state.fieldErrorByKey.has(defKey) ||
        state.fieldErrorByKey.has(minKey)
      ) {
        return;
      }
      const defNs = V.parseGoDurationNs(String(getMergedValue(defKey) ?? "").trim());
      const minNs = V.parseGoDurationNs(String(getMergedValue(minKey) ?? "").trim());
      if (defNs !== null && minNs !== null && defNs < minNs) {
        const err = V.makeErrDesc(
          i18nKey("cfg.err.rssIntervalOrder"),
          null,
          "Default RSS poll interval must be greater than or equal to minimum RSS poll interval."
        );
        if (state.draftByKey.has(defKey)) state.fieldErrorByKey.set(defKey, err);
        if (state.draftByKey.has(minKey)) state.fieldErrorByKey.set(minKey, err);
      }
    }

    function hasEffectiveSecret(key) {
      const val = getMergedValue(key);
      if (V.isRedactedValue(val)) return true;
      return String(val ?? "").trim() !== "";
    }

    function validateCompatDrafts() {
      // 1. Username required when qBittorrent / Transmission enabled.
      const userPairs = [
        ["compat.qbittorrent.enabled", "compat.qbittorrent.username"],
        ["compat.transmission.enabled", "compat.transmission.username"],
      ];
      for (const [enKey, userKey] of userPairs) {
        if (
          (!state.draftByKey.has(enKey) && !state.draftByKey.has(userKey)) ||
          state.fieldErrorByKey.has(enKey) ||
          state.fieldErrorByKey.has(userKey)
        ) {
          continue;
        }
        if (Boolean(getMergedValue(enKey)) && String(getMergedValue(userKey) ?? "").trim() === "") {
          const err = V.makeErrDesc(
            i18nKey("cfg.err.compatUsernameRequired"),
            null,
            "Username must not be empty when this compatibility layer is enabled."
          );
          if (state.draftByKey.has(userKey)) state.fieldErrorByKey.set(userKey, err);
          if (state.draftByKey.has(enKey)) state.fieldErrorByKey.set(enKey, err);
        }
      }

      // 2. All syntactically valid compat prefixes must be pairwise disjoint
      // (matches Go config.validateCompatConfig). Even when 1 of the 3 fields has
      // a syntax error, the remaining 2 valid fields are still checked pairwise.
      const prefixFields = [
        { adapter: "aria2", key: "compat.aria2.path_prefix" },
        { adapter: "qbittorrent", key: "compat.qbittorrent.path_prefix" },
        { adapter: "transmission", key: "compat.transmission.path_prefix" },
      ];
      if (prefixFields.some((pf) => state.draftByKey.has(pf.key))) {
        const validPrefixes = [];
        for (const pf of prefixFields) {
          if (state.fieldErrorByKey.has(pf.key)) continue;
          const rawVal = String(getMergedValue(pf.key) ?? "");
          if (!V.validateCompatPathPrefix(rawVal).ok) continue;
          validPrefixes.push({
            key: pf.key,
            effective: V.compatEffectivePrefix(pf.adapter, rawVal),
          });
        }
        const collisions = [];
        for (let i = 0; i < validPrefixes.length; i++) {
          for (let j = i + 1; j < validPrefixes.length; j++) {
            if (V.compatPrefixesOverlap(validPrefixes[i].effective, validPrefixes[j].effective)) {
              collisions.push([validPrefixes[i].key, validPrefixes[j].key]);
            }
          }
        }
        if (collisions.length > 0) {
          const err = V.makeErrDesc(
            i18nKey("cfg.err.compatPrefixCollision"),
            null,
            "Compatibility adapter routes must be pairwise disjoint."
          );
          for (const [ka, kb] of collisions) {
            const aDraft = state.draftByKey.has(ka);
            const bDraft = state.draftByKey.has(kb);
            if (!aDraft && !bDraft) continue;
            if (aDraft) state.fieldErrorByKey.set(ka, err);
            if (bDraft) state.fieldErrorByKey.set(kb, err);
            if (!aDraft) state.fieldErrorByKey.set(ka, err);
            if (!bDraft) state.fieldErrorByKey.set(kb, err);
          }
        }
      }

      // 3. Non-loopback listen_addr requires independent auth on enabled compat layers.
      const addrKey = "server.listen_addr";
      const listenAddr = String(getMergedValue(addrKey) ?? "").trim();
      if (listenAddr && !V.isLoopbackListenAddr(listenAddr)) {
        const authChecks = [
          {
            enKey: "compat.aria2.enabled",
            secKey: "compat.aria2.secret",
            errKey: i18nKey("cfg.err.compatAria2SecretNonLoopback"),
            fallback: "compat.aria2.secret must be non-empty when listening on a non-loopback address.",
          },
          {
            enKey: "compat.qbittorrent.enabled",
            secKey: "compat.qbittorrent.password",
            errKey: i18nKey("cfg.err.compatPasswordNonLoopback"),
            fallback: "A compatibility password must be set when enabled on a non-loopback address.",
          },
          {
            enKey: "compat.transmission.enabled",
            secKey: "compat.transmission.password",
            errKey: i18nKey("cfg.err.compatPasswordNonLoopback"),
            fallback: "A compatibility password must be set when enabled on a non-loopback address.",
          },
        ];
        for (const chk of authChecks) {
          if (
            !state.draftByKey.has(addrKey) &&
            !state.draftByKey.has(chk.enKey) &&
            !state.draftByKey.has(chk.secKey)
          ) {
            continue;
          }
          if (Boolean(getMergedValue(chk.enKey)) && !hasEffectiveSecret(chk.secKey)) {
            const err = V.makeErrDesc(chk.errKey, null, chk.fallback);
            if (state.draftByKey.has(chk.secKey) && !state.fieldErrorByKey.has(chk.secKey)) {
              state.fieldErrorByKey.set(chk.secKey, err);
            } else if (state.draftByKey.has(chk.enKey) && !state.fieldErrorByKey.has(chk.enKey)) {
              state.fieldErrorByKey.set(chk.enKey, err);
            } else if (state.draftByKey.has(addrKey) && !state.fieldErrorByKey.has(addrKey)) {
              state.fieldErrorByKey.set(addrKey, err);
            }
          }
        }
      }
    }

    function revalidateAllDrafts() {
      state.fieldErrorByKey.clear();
      if (!state.snapshot) return;
      for (const [key, entry] of state.draftByKey.entries()) {
        const field = getField(key);
        if (!field) continue;
        if (state.badInputKeys.has(key)) {
          state.fieldErrorByKey.set(
            key,
            V.makeErrDesc(
              field.value_kind === "int" ? i18nKey("cfg.err.invalidInt") : i18nKey("cfg.err.invalidFloat"),
              null,
              field.value_kind === "int" ? "Enter a whole number." : "Enter a finite decimal number."
            )
          );
          continue;
        }
        const res = V.validateField(field, entry.value, state.snapshot.values);
        if (!res.ok) {
          state.fieldErrorByKey.set(key, res.error);
        }
      }
      validateStorageBufferVsBlockSize();
      validateTlsCertKeyPair();
      validateAutomationDrafts();
      validateCompatDrafts();
    }

    function applySnapshot(nextSnap, opts) {
      const savedKeys = opts && opts.savedKeys instanceof Set ? opts.savedKeys : null;
      if (savedKeys) {
        for (const key of savedKeys) {
          state.draftByKey.delete(key);
          state.secretIntentByKey.delete(key);
          state.conflictKeys.delete(key);
          state.fieldErrorByKey.delete(key);
          state.badInputKeys.delete(key);
        }
      }
      for (const [key, entry] of Array.from(state.draftByKey.entries())) {
        const field = nextSnap.schema.fieldByKey.get(key);
        if (!field) {
          state.draftByKey.delete(key);
          continue;
        }
        const nextServerVal = V.toDraftValue(field, V.readConfigValue(nextSnap.values, key));
        if (!state.badInputKeys.has(key) && V.valuesEqual(field, entry.value, nextServerVal)) {
          state.draftByKey.delete(key);
          state.secretIntentByKey.delete(key);
          state.conflictKeys.delete(key);
          state.fieldErrorByKey.delete(key);
        } else if (!V.valuesEqual(field, entry.base, nextServerVal)) {
          state.conflictKeys.add(key);
        } else {
          state.conflictKeys.delete(key);
        }
      }
      for (const key of Array.from(state.secretIntentByKey.keys())) {
        if (state.draftByKey.has(key)) continue;
        const field = nextSnap.schema.fieldByKey.get(key);
        if (!field) {
          state.secretIntentByKey.delete(key);
          continue;
        }
        const nextServerVal = V.toDraftValue(field, V.readConfigValue(nextSnap.values, key));
        if (!V.isRedactedValue(nextServerVal)) {
          state.secretIntentByKey.delete(key);
        }
      }
      for (const [k, entry] of Array.from(preserveUiStateByKey.entries())) {
        if (!entry || entry.snapRef !== nextSnap) {
          preserveUiStateByKey.delete(k);
        }
      }
      state.snapshot = nextSnap;
      state.status = CFG_STATUS.READY;
      revalidateAllDrafts();
    }

    function resetState() {
      state.loadSeq++;
      state.status = CFG_STATUS.IDLE;
      state.snapshot = null;
      state.draftByKey.clear();
      state.secretIntentByKey.clear();
      state.conflictKeys.clear();
      state.fieldErrorByKey.clear();
      state.badInputKeys.clear();
      state.bannerError = null;
      state.bannerNotice = null;
      state.urlBanner = null;
      state.pending409Patch = null;
      state.temporaryMode = false;
      state.forceReload = false;
      state.resetScope = "all";
      state.mutating = false;
      fieldHandles.clear();
      preserveUiStateByKey.clear();
      pendingStagedRelocateRule = null;
      pendingScrollAnchor = "";
      if (W && typeof W.resetTransientState === "function") {
        W.resetTransientState();
      }
    }

    function isAvailable() {
      return (
        capabilityState() === CAP_STATE.OK &&
        state.status !== CFG_STATUS.DISABLED &&
        state.status !== CFG_STATUS.NOT_IMPLEMENTED
      );
    }

    function suppressRemote(ms) {
      if (host && typeof host.suppressRemoteChange === "function") {
        host.suppressRemoteChange(ms);
      }
    }

    function applyUnavailableStatus(err) {
      if (err && err.status === 404) {
        state.status = CFG_STATUS.DISABLED;
        return true;
      }
      if (err && err.status === 501) {
        state.status = CFG_STATUS.NOT_IMPLEMENTED;
        return true;
      }
      return false;
    }

    async function load(opts) {
      if (!kakera || typeof kakera.apiFetch !== "function" || state.mutating) return false;
      const preserveBanner = Boolean(opts && opts.preserveBanner);
      const seq = ++state.loadSeq;
      if (!state.snapshot) {
        state.status = CFG_STATUS.LOADING;
      }
      if (!preserveBanner) {
        state.bannerError = null;
        state.pending409Patch = null;
      }
      requestRender();
      try {
        const raw = await kakera.apiFetch(CONFIG_PATH, { method: "GET", cache: "no-cache" });
        if (seq !== state.loadSeq) return false;
        const snap = normalizeSnapshot(raw);
        if (!snap) {
          const invalid = new Error("invalid config snapshot");
          invalid.cfgInvalidResponse = true;
          throw invalid;
        }
        applySnapshot(snap);
        if (!preserveBanner) {
          state.urlBanner = null;
        }
        const queuedRule = pendingStagedRelocateRule;
        const anchor = pendingScrollAnchor;
        pendingStagedRelocateRule = null;
        pendingScrollAnchor = "";
        if (!queuedRule || !stageRelocateRuleNow(queuedRule)) {
          requestRender();
          if (anchor) {
            scrollToAnchorNow(anchor);
          }
        }
        return true;
      } catch (err) {
        if (seq !== state.loadSeq) return false;
        pendingStagedRelocateRule = null;
        pendingScrollAnchor = "";
        if (err && err.status === 404) {
          state.status = CFG_STATUS.DISABLED;
        } else if (err && err.status === 501) {
          state.status = CFG_STATUS.NOT_IMPLEMENTED;
        } else {
          if (!state.snapshot) {
            state.status = CFG_STATUS.ERROR;
          }
          if (!preserveBanner) {
            state.bannerError = describeError(err);
          }
        }
        requestRender();
        return false;
      }
    }

    function ensureLoaded(force) {
      if (capabilityState() !== CAP_STATE.OK || state.mutating) return;
      if (
        !force &&
        (state.status === CFG_STATUS.LOADING ||
          state.status === CFG_STATUS.READY ||
          state.status === CFG_STATUS.DISABLED ||
          state.status === CFG_STATUS.NOT_IMPLEMENTED)
      ) {
        return;
      }
      load();
    }

    function onStateChange() {
      const caps = getCapabilities();
      const key = computeCapKey();
      if (key === state.capKey) return;
      const prevHasRt = state.hadRuntimeConfig;
      const nextHasRt = Boolean(caps.apiV1 && caps.hasRuntimeConfig);
      state.capKey = key;
      state.hadRuntimeConfig = nextHasRt;

      if (!nextHasRt) {
        const savedUrl = state.urlBanner;
        const savedNotice = state.bannerNotice;
        resetState();
        state.urlBanner = savedUrl;
        state.bannerNotice = savedNotice;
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

    function onSessionReset(payload) {
      if (payload && payload.skipReconnect) return;
      state.hadRuntimeConfig = false;
      resetState();
    }

    function onAuthChanged(payload) {
      if (payload && payload.skipReconnect) return;
      resetState();
      const caps = getCapabilities();
      state.capKey = computeCapKey();
      state.hadRuntimeConfig = Boolean(caps.apiV1 && caps.hasRuntimeConfig);
      if (isActiveSection()) {
        ensureLoaded(true);
      }
    }

    function getDirtyCount(sectionId) {
      if (!sectionId) return state.draftByKey.size;
      const secName = sectionNameFromId(sectionId);
      if (!secName) return 0;
      let count = 0;
      for (const field of getSectionFields(secName)) {
        if (state.draftByKey.has(field.key)) count++;
      }
      return count;
    }

    function shouldShowWebUIImplicitHint() {
      if (!state.snapshot) return false;
      const dir = String(getMergedValue("webui.dir") ?? "").trim();
      if (!dir) return false;
      return !Boolean(getMergedValue("webui.enabled")) && !state.draftByKey.has("webui.enabled");
    }

    function renderRelocateHints(container) {
      if (!container) return;
      container.textContent = "";
      if (!state.snapshot || typeof V.computeRelocateEditorHints !== "function") {
        container.classList.add("hidden");
        return;
      }
      const key = "automation.relocate.rules";
      const hints = V.computeRelocateEditorHints(getMergedValue(key), getMergedValue, sourceOf(key), {
        temporaryMode: state.temporaryMode,
        hasConfigFile: Boolean(state.snapshot.config_file),
        isDirty: state.draftByKey.has(key),
      });
      const addHint = (kind, cls, text) => {
        const el = makeEl("div", cls, text);
        el.setAttribute("data-cfg-relocate-hint", kind);
        container.appendChild(el);
      };
      if (hints.disabledSwitches.length > 0) {
        addHint(
          "switches",
          "settings-notice settings-notice--warn",
          t("cfg.ui.relocateHintSwitchesOff", { switches: hints.disabledSwitches.join(", ") }, "Auto-relocate will not run until {switches} is enabled.")
        );
      }
      if (hints.yamlShadowRisk) {
        addHint(
          "yaml-shadow",
          "rt-implicit-hint",
          t("cfg.ui.relocateHintYamlShadow", null, "Note: saving rules in WebUI persists the entire automation.relocate.rules array to SQLite (DB), shadowing rules in kakera.yaml on reload until reset.")
        );
      }
      for (const ov of hints.pathOverlaps) {
        addHint(
          "path-overlap",
          "settings-notice settings-notice--warn",
          t("cfg.ui.relocateHintPathOverlap", { rule: ov.ruleId, dest: ov.dest, src: ov.src }, 'Rule "{rule}": target root "{dest}" is inside source prefix "{src}" and will be rejected at runtime.')
        );
      }
      container.classList.toggle("hidden", container.children.length === 0);
    }

    function syncAllFieldHandles() {
      for (const [key, handle] of fieldHandles.entries()) {
        const isDirty = state.draftByKey.has(key);
        const hasConflict = state.conflictKeys.has(key);
        const errText = renderErrDesc(state.fieldErrorByKey.get(key));
        handle.card.classList.toggle("is-dirty", isDirty);
        handle.card.classList.toggle("is-invalid", Boolean(errText));
        handle.card.classList.toggle("is-conflict", hasConflict);
        if (handle.dirtyBadge) handle.dirtyBadge.classList.toggle("hidden", !isDirty);
        if (handle.undoBtn) handle.undoBtn.classList.toggle("hidden", !isDirty);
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
          handle.input.setAttribute("aria-invalid", errText ? "true" : "false");
          const ids = [handle.hintId];
          if (errText) ids.push(handle.errId);
          handle.input.setAttribute("aria-describedby", ids.join(" "));
        }
        if (handle.bytesHint) {
          const field = getField(key);
          const hint = W.formatBytesHint(field, getMergedValue(key), kakera);
          handle.bytesHint.textContent = hint;
          handle.bytesHint.classList.toggle("hidden", !hint);
        }
        if (handle.presetButtons) {
          const curStr = String(getMergedValue(key) ?? "").trim();
          for (const pb of handle.presetButtons) {
            pb.btn.classList.toggle("is-active", pb.value === curStr);
          }
        }
        if (handle.implicitHint) {
          handle.implicitHint.classList.toggle("hidden", !shouldShowWebUIImplicitHint());
        }
        if (handle.relocateHints) {
          renderRelocateHints(handle.relocateHints);
        }
      }
    }

    function clearPending409(removeBannerEl) {
      state.pending409Patch = null;
      if (state.bannerError && state.bannerError.retry409) {
        state.bannerError = null;
        if (removeBannerEl && activeErrorBannerEl && activeErrorBannerEl.parentNode) {
          activeErrorBannerEl.parentNode.removeChild(activeErrorBannerEl);
          activeErrorBannerEl = null;
        }
      }
    }

    function handleSecretInput(field, rawValue) {
      if (!state.snapshot || state.mutating) return;
      const serverVal = getServerDraftValue(field.key);
      const isCompositeString = field.secret_kind === "composite" && field.value_kind === "string";
      const isEmptyInput = isCompositeString ? String(rawValue).trim() === "" : rawValue === "";
      if (
        isEmptyInput &&
        state.secretIntentByKey.get(field.key) === W.SECRET_INTENT.REPLACE &&
        V.isRedactedValue(serverVal)
      ) {
        state.draftByKey.delete(field.key);
        state.conflictKeys.delete(field.key);
        if (state.pending409Patch) clearPending409(true);
        revalidateAllDrafts();
        syncAllFieldHandles();
        requestChromeRender();
        return;
      }
      handleFieldEdit(field, rawValue);
    }

    function handleFieldEdit(field, nextRawValue) {
      if (!state.snapshot || state.mutating || !field) return;
      const serverVal = getServerDraftValue(field.key);
      if (!state.badInputKeys.has(field.key) && V.valuesEqual(field, nextRawValue, serverVal)) {
        state.draftByKey.delete(field.key);
        state.conflictKeys.delete(field.key);
      } else {
        const existing = state.draftByKey.get(field.key);
        const base = existing ? existing.base : V.cloneValue(serverVal);
        state.draftByKey.set(field.key, { value: V.cloneValue(nextRawValue), base });
      }
      if (state.pending409Patch) {
        clearPending409(true);
      }
      revalidateAllDrafts();
      syncAllFieldHandles();
      requestChromeRender();
    }

    function computePreserveSig(key, rows, serverRaw) {
      if (key === "hooks.webhooks") {
        return V.computeWebhookPreserveSig(rows, serverRaw);
      }
      if (key === "automation.relocate.rules" && typeof V.computeRelocatePreserveSig === "function") {
        return V.computeRelocatePreserveSig(rows, serverRaw);
      }
      return "";
    }

    function scrollToAnchorNow(anchor) {
      const target = String(anchor || "");
      if (!target || typeof document === "undefined" || typeof document.querySelector !== "function") return;
      if (state.searchQuery.trim() !== "") {
        state.searchQuery = "";
        requestRender();
      }
      let selector = "";
      let focusId = "";
      if (target === "relocate") {
        selector = '[data-cfg-subgroup="automation-relocate"]';
      } else if (target.startsWith("relocate-row:")) {
        const idx = target.slice("relocate-row:".length);
        selector = '[data-cfg-relocate-rule-row="' + idx + '"]';
        focusId = "cfg-rel-" + idx + "-id";
      }
      if (!selector) return;
      const el = document.querySelector(selector);
      if (el && typeof el.scrollIntoView === "function") {
        el.scrollIntoView({ behavior: "smooth", block: "start" });
      }
      if (focusId && typeof document.getElementById === "function") {
        const focusEl = document.getElementById(focusId);
        if (focusEl && typeof focusEl.focus === "function") focusEl.focus();
      }
    }

    function scrollToSubgroup(anchor) {
      const target = String(anchor || "");
      if (!target) return;
      if (!state.snapshot) {
        if (
          capabilityState() !== CAP_STATE.OK ||
          state.status === CFG_STATUS.DISABLED ||
          state.status === CFG_STATUS.NOT_IMPLEMENTED
        ) {
          return;
        }
        pendingScrollAnchor = target;
        return;
      }
      scrollToAnchorNow(target);
    }

    function stageRelocateRuleNow(wireRule) {
      if (!wireRule || typeof wireRule !== "object" || Array.isArray(wireRule) || !state.snapshot || state.mutating) return false;
      const key = "automation.relocate.rules";
      const field = getField(key);
      if (!field || isReadOnly(field) || isPrivilegedLocked(field) || isEnvCliLocked(field)) {
        showToast("cfg.ui.relocateStageLocked", null, "warn", "Cannot add relocate rule: automation.relocate.rules is locked or read-only.");
        return false;
      }
      const cur = getMergedValue(key);
      let existingDrafts;
      if (typeof cur === "string") {
        let parsed;
        try {
          parsed = JSON.parse(cur);
        } catch (_) {
          showToast("cfg.ui.relocateStageRawJsonInvalid", null, "error", "Fix invalid Raw JSON in automation.relocate.rules before adding a rule from Rule Tester.");
          return false;
        }
        if (!Array.isArray(parsed)) {
          showToast("cfg.ui.relocateStageRawJsonInvalid", null, "error", "Fix invalid Raw JSON in automation.relocate.rules before adding a rule from Rule Tester.");
          return false;
        }
        existingDrafts = V.toRelocateRulesDraft(parsed, getServerRawValue(key));
      } else {
        existingDrafts = Array.isArray(cur) ? V.cloneValue(cur) : [];
      }
      const imp = V.parseRelocateImportJson(JSON.stringify(wireRule), existingDrafts);
      if (!imp.ok) {
        showToast(imp.error.key, imp.error.params, "error", imp.error.fallback);
        return false;
      }
      if (W && typeof W.resetTransientState === "function") {
        W.resetTransientState();
      }
      state.searchQuery = "";
      const nextRows = existingDrafts.concat(imp.rules);
      const addedIdx = nextRows.length - 1;
      const addedId = imp.rules[0].id;
      handlePreserveEdit(field, nextRows, UPDATE_MODE.RERENDER);
      scrollToAnchorNow("relocate-row:" + String(addedIdx));
      showToast("cfg.ui.relocateStagedToast", { id: addedId }, "ok", 'Added rule "{id}" to unsaved configuration draft. Review and click Save & Apply.');
      return true;
    }

    function stageRelocateRule(wireRule) {
      if (!wireRule || typeof wireRule !== "object" || Array.isArray(wireRule) || state.mutating) return false;
      if (!state.snapshot) {
        if (
          capabilityState() !== CAP_STATE.OK ||
          state.status === CFG_STATUS.DISABLED ||
          state.status === CFG_STATUS.NOT_IMPLEMENTED
        ) {
          return false;
        }
        pendingStagedRelocateRule = V.cloneValue(wireRule);
        ensureLoaded(false);
        return true;
      }
      return stageRelocateRuleNow(wireRule);
    }

    function handlePreserveEdit(field, nextRows, mode) {
      if (!field || !state.snapshot || state.mutating) return;
      const serverRaw = V.readConfigValue(state.snapshot.values, field.key);
      const prevEntry = preserveUiStateByKey.get(field.key);
      const prevSig =
        prevEntry && prevEntry.snapRef === state.snapshot
          ? prevEntry.preserveSig
          : computePreserveSig(field.key, getMergedValue(field.key), serverRaw);
      const nextSig = computePreserveSig(field.key, nextRows, serverRaw);
      preserveUiStateByKey.set(field.key, { snapRef: state.snapshot, preserveSig: nextSig });
      handleFieldEdit(field, nextRows);
      if (mode === UPDATE_MODE.RERENDER) {
        requestRender();
      } else if (mode === UPDATE_MODE.CHECK_PRESERVE && prevSig !== nextSig) {
        requestRenderPreservingFocus();
      }
    }

    function undoFieldDraft(key) {
      if (!state.snapshot || state.mutating) return;
      state.draftByKey.delete(key);
      state.secretIntentByKey.delete(key);
      preserveUiStateByKey.delete(key);
      state.conflictKeys.delete(key);
      state.fieldErrorByKey.delete(key);
      state.badInputKeys.delete(key);
      clearPending409(false);
      revalidateAllDrafts();
      requestRender();
    }

    function resolveConflictKeepMine(key) {
      const entry = state.draftByKey.get(key);
      if (!entry || !state.snapshot) return;
      entry.base = V.cloneValue(getServerDraftValue(key));
      state.conflictKeys.delete(key);
      revalidateAllDrafts();
      requestRender();
    }

    function resolveConflictUseServer(key) {
      undoFieldDraft(key);
    }

    function discardAllDrafts() {
      if (state.mutating) return;
      state.draftByKey.clear();
      state.secretIntentByKey.clear();
      preserveUiStateByKey.clear();
      state.conflictKeys.clear();
      state.fieldErrorByKey.clear();
      state.badInputKeys.clear();
      clearPending409(false);
      requestRender();
    }

    function formatResultSummary(result) {
      const applied = asStringArray(result && result.applied);
      const deferred = asStringArray(result && result.deferred_until_idle);
      const restart = asStringArray(result && result.requires_restart);
      const parts = [];
      if (applied.length > 0) {
        parts.push(t("cfg.ui.summaryApplied", { count: applied.length, keys: applied.join(", ") }, applied.length + " applied (" + applied.join(", ") + ")"));
      }
      if (deferred.length > 0) {
        parts.push(t("cfg.ui.summaryDeferred", { count: deferred.length, keys: deferred.join(", ") }, deferred.length + " pending idle (" + deferred.join(", ") + ")"));
      }
      if (restart.length > 0) {
        parts.push(t("cfg.ui.summaryRestart", { count: restart.length, keys: restart.join(", ") }, restart.length + " require restart (" + restart.join(", ") + ")"));
      }
      return parts.join("; ");
    }

    function postMutationFollowUp(includeBTBans) {
      suppressRemote(4000);
      if (kakera && typeof kakera.refreshCapabilities === "function") {
        kakera.refreshCapabilities();
      }
      if (includeBTBans && host && typeof host.refreshBTBans === "function") {
        host.refreshBTBans();
      }
    }

    function buildPatchFromDrafts() {
      revalidateAllDrafts();
      if (state.fieldErrorByKey.size > 0) {
        let firstKey = null;
        let firstSection = null;
        for (const key of state.fieldErrorByKey.keys()) {
          firstKey = key;
          const field = getField(key);
          if (field) firstSection = sectionIdFor(field.section);
          break;
        }
        return { ok: false, patch: null, firstKey, firstSection };
      }
      const patch = {};
      for (const [key, entry] of state.draftByKey.entries()) {
        const field = getField(key);
        if (!field || isReadOnly(field)) continue;
        const check = V.validateField(field, entry.value, state.snapshot.values);
        if (!check.ok) {
          state.fieldErrorByKey.set(key, check.error);
          return { ok: false, patch: null, firstKey: key, firstSection: sectionIdFor(field.section) };
        }
        patch[key] = check.value;
      }
      return { ok: true, patch, firstKey: null, firstSection: null };
    }

    function formatBoundUrl(snap) {
      if (!snap || !snap.bound_addr) return "";
      const hasTLS = Boolean(
        V.readConfigValue(snap.values, "server.tls_cert") && V.readConfigValue(snap.values, "server.tls_key")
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
          timeoutErr.cfgRotationTimeout = true;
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
      if (!kakera || typeof kakera.apiFetch !== "function" || state.mutating || !state.snapshot) return;
      const keys = Object.keys(patch);
      if (keys.length === 0) return;

      const prevSnap = state.snapshot;
      const hasSecretKey = Object.prototype.hasOwnProperty.call(patch, "server.secret");
      const shouldRotate = hasSecretKey && typeof kakera.beginSecretRotation === "function";
      const mutationSeq = ++state.loadSeq;
      state.mutating = true;
      state.bannerError = null;
      state.bannerNotice = null;
      state.pending409Patch = null;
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
        if (mutationSeq !== state.loadSeq) return;
        const nextSnap = normalizeSnapshot(res && res.snapshot);
        if (!nextSnap) {
          const invalid = new Error("invalid config snapshot");
          invalid.cfgInvalidResponse = true;
          throw invalid;
        }
        const applied = asStringArray(res && res.result && res.result.applied);
        const listenerMoved =
          applied.some((k) => LISTENER_KEYS.has(k)) ||
          Boolean(prevSnap && prevSnap.bound_addr && nextSnap.bound_addr && nextSnap.bound_addr !== prevSnap.bound_addr);
        const apiDisabled = V.readConfigValue(nextSnap.values, "api.enabled") === false;
        const webuiDisabled =
          V.readConfigValue(nextSnap.values, "webui.enabled") === false &&
          V.readConfigValue(prevSnap.values, "webui.enabled") !== false;
        skipAbortReconnect = listenerMoved || webuiDisabled;

        state.mutating = false;
        state.temporaryMode = false;
        applySnapshot(nextSnap, { savedKeys: new Set(keys) });

        const summary = formatResultSummary(res && res.result);
        if (summary) {
          showToast("cfg.ui.toastSavedSummary", { summary }, "ok", "Configuration saved: " + summary);
        } else {
          showToast("cfg.ui.toastNoChanges", null, "info", "No configuration changes were applied.");
        }

        if (listenerMoved) {
          const nextUrl = formatBoundUrl(nextSnap);
          state.urlBanner = nextUrl ? { known: true, url: nextUrl } : { known: false, url: "" };
        }
        if (apiDisabled) {
          state.status = CFG_STATUS.DISABLED;
        }
        if (webuiDisabled) {
          state.bannerNotice = V.makeErrDesc(
            i18nKey("cfg.ui.webuiDisabledNotice"),
            null,
            "WebUI has been disabled and will be unavailable after refreshing this page."
          );
        }
        requestRender();

        if (hasSecretKey) {
          const nextSecret = String(patch["server.secret"] ?? "");
          if (nextSecret === "") {
            const count = privilegedFieldCount();
            showToast(
              "cfg.ui.toastSecretCleared",
              { count },
              "warn",
              "API secret cleared. All " + count + " protected settings are now locked until a secret is reconfigured."
            );
          }
          if (typeof kakera.applySessionSecret === "function") {
            rotationEnded = true;
            await kakera.applySessionSecret(nextSecret, {
              skipReconnect: listenerMoved || webuiDisabled,
              silentToast: nextSecret === "",
            });
          }
        }

        if (listenerMoved || webuiDisabled) return;
        if (apiDisabled) {
          if (!hasSecretKey && typeof kakera.refreshCapabilities === "function") {
            kakera.refreshCapabilities();
          }
          return;
        }
        const touchesBT = keys.some((k) => k.startsWith("bt."));
        if (hasSecretKey) {
          suppressRemote(4000);
          if (touchesBT && host && typeof host.refreshBTBans === "function") host.refreshBTBans();
        } else {
          postMutationFollowUp(touchesBT);
        }
      } catch (err) {
        if (mutationSeq !== state.loadSeq) return;
        state.mutating = false;
        suppressRemote(0);
        if (applyUnavailableStatus(err)) {
          requestRender();
          return;
        }
        const desc = describeError(err);
        if (err && err.status === 409) {
          desc.retry409 = true;
          state.pending409Patch = patch;
        }
        state.bannerError = desc;
        requestRender();
        if (err && err.status === 403) {
          load({ preserveBanner: true });
        }
      } finally {
        if (
          shouldRotate &&
          !rotationEnded &&
          mutationSeq === state.loadSeq &&
          typeof kakera.abortSecretRotation === "function"
        ) {
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }
      }
    }

    async function saveDrafts() {
      if (state.mutating || state.draftByKey.size === 0 || state.conflictKeys.size > 0 || !state.snapshot) return;
      const built = buildPatchFromDrafts();
      if (!built.ok) {
        if (
          built.firstSection &&
          !state.searchQuery.trim() &&
          host &&
          typeof host.getActiveSection === "function" &&
          host.getActiveSection() !== built.firstSection &&
          typeof host.navigateSection === "function"
        ) {
          host.navigateSection(built.firstSection);
        }
        requestRender();
        const errCount = state.fieldErrorByKey.size;
        const firstErr = built.firstKey ? renderErrDesc(state.fieldErrorByKey.get(built.firstKey)) : "";
        announceLive(
          t(
            "cfg.ui.validationAnnounce",
            { count: errCount, message: firstErr },
            errCount + " validation error(s): " + firstErr
          )
        );
        if (built.firstKey) {
          const handle = fieldHandles.get(built.firstKey);
          const focusTarget = handle && (handle.focusEl || handle.input);
          if (focusTarget && typeof focusTarget.focus === "function") {
            focusTarget.focus();
          }
        }
        showToast("cfg.ui.validationFailed", null, "error", "Please fix validation errors before saving.");
        return;
      }

      const patch = built.patch;
      const temporary = state.temporaryMode;
      const affected = Object.keys(patch)
        .filter(
          (k) =>
            DANGER_KEYS.has(k) ||
            (ENTRY_TOGGLE_KEYS.has(k) && patch[k] === false) ||
            (HIGH_RISK_ENABLE_KEYS.has(k) && patch[k] === true)
        )
        .sort();
      if (affected.length > 0) {
        const confirmSnap = state.snapshot;
        const clearingSecret = Object.prototype.hasOwnProperty.call(patch, "server.secret") && patch["server.secret"] === "";
        const privCount = privilegedFieldCount();
        const confirmed = await confirmAction(
          clearingSecret
            ? {
                titleKey: "cfg.confirm.saveClearSecretTitle",
                titleFallback: "Clear API Secret & Save Changes?",
                messageKey: "cfg.confirm.saveClearSecretMessage",
                messageParams: { count: privCount, keys: affected.join("\n") },
                messageFallback:
                  "Clearing server.secret will lock all " +
                  privCount +
                  " protected fields until a secret is reconfigured via YAML reload or env/CLI restart. Affected settings:\n" +
                  affected.join("\n"),
                confirmKey: "cfg.confirm.saveCriticalConfirm",
                confirmFallback: "Save & Apply",
                danger: true,
              }
            : {
                titleKey: "cfg.confirm.saveCriticalTitle",
                titleFallback: "Confirm Critical Server Changes?",
                messageKey: "cfg.confirm.saveCriticalMessage",
                messageParams: { keys: affected.join("\n") },
                messageFallback:
                  "These changes affect authentication, listener binding, endpoint availability, or remote shutdown permissions:\n" +
                  affected.join("\n"),
                confirmKey: "cfg.confirm.saveCriticalConfirm",
                confirmFallback: "Save & Apply",
                danger: true,
              }
        );
        if (
          !confirmed ||
          !state.snapshot ||
          state.snapshot !== confirmSnap ||
          state.mutating ||
          state.draftByKey.size === 0 ||
          state.conflictKeys.size > 0
        ) {
          return;
        }
      }
      await submitPatch(patch, temporary);
    }

    async function retryPending409() {
      if (!state.pending409Patch || !state.snapshot || state.mutating) return;
      const patch = state.pending409Patch;
      const allKeys = Object.keys(patch).sort();
      const tier2Keys = allKeys.filter((k) => {
        const f = getField(k);
        return !f || f.tier !== "tier1";
      });
      const listedKeys = tier2Keys.length > 0 ? tier2Keys : allKeys;
      if (kakera && typeof kakera.confirm === "function") {
        const confirmed = await kakera.confirm({
          titleKey: "cfg.confirm.retry409Title",
          titleFallback: "Save as Temporary Override?",
          messageKey: "cfg.confirm.retry409Message",
          messageParams: { keys: listedKeys.join("\n") },
          messageFallback:
            "Temporary override applies to the entire save batch. These Tier 2 settings will only stay active in memory until restart:\n" +
            listedKeys.join("\n"),
          confirmKey: "cfg.confirm.retry409Confirm",
          confirmFallback: "Save Temporarily",
          danger: true,
        });
        if (!confirmed || !state.snapshot || state.pending409Patch !== patch || state.mutating) return;
      }
      await submitPatch(patch, true);
    }

    async function resetKeys(keys, scope) {
      if (!kakera || typeof kakera.apiFetch !== "function" || state.mutating || !state.snapshot) return;
      const effectiveScope = scope === "db" || scope === "runtime" ? scope : "all";
      const allowed = keys.filter((k) => isResettable(getField(k), effectiveScope));
      if (allowed.length === 0) return;

      const critical = allowed.filter((k) => CRITICAL_ENTRY_KEYS.has(k)).sort();
      if (critical.length > 0) {
        const confirmSnap = state.snapshot;
        const confirmed = await confirmAction({
          titleKey: "cfg.confirm.resetCriticalTitle",
          titleFallback: "Confirm Critical Setting Reset?",
          messageKey: "cfg.confirm.resetCriticalMessage",
          messageParams: { keys: critical.join("\n") },
          messageFallback:
            "Resetting these overrides reverts them to YAML/env/CLI defaults and may change the API secret, listener address, or disable API/WebUI:\n" +
            critical.join("\n"),
          confirmKey: "cfg.confirm.resetCriticalConfirm",
          confirmFallback: "Reset",
          danger: true,
        });
        if (!confirmed || !state.snapshot || state.snapshot !== confirmSnap || state.mutating) return;
      }

      const prevSnap = state.snapshot;
      const shouldRotate = allowed.includes("server.secret") && typeof kakera.beginSecretRotation === "function";
      const mutationSeq = ++state.loadSeq;
      state.mutating = true;
      state.bannerError = null;
      state.bannerNotice = null;
      state.pending409Patch = null;
      suppressRemote(4000);
      if (shouldRotate) {
        kakera.beginSecretRotation();
      }
      requestRender();

      let rotationEnded = false;
      let skipAbortReconnect = false;
      try {
        const body = effectiveScope === "all" ? { keys: allowed } : { keys: allowed, scope: effectiveScope };
        const res = await apiFetchWithOptionalTimeout(RESET_PATH, { method: "POST", body }, shouldRotate);
        if (mutationSeq !== state.loadSeq) return;
        const nextSnap = normalizeSnapshot(res && res.snapshot);
        if (!nextSnap) {
          const invalid = new Error("invalid config snapshot");
          invalid.cfgInvalidResponse = true;
          throw invalid;
        }
        const applied = asStringArray(res && res.result && res.result.applied);
        const secretChanged = applied.includes("server.secret");
        const listenerMoved =
          applied.some((k) => LISTENER_KEYS.has(k)) ||
          Boolean(prevSnap && prevSnap.bound_addr && nextSnap.bound_addr && nextSnap.bound_addr !== prevSnap.bound_addr);
        const apiDisabled = V.readConfigValue(nextSnap.values, "api.enabled") === false;
        const webuiDisabled =
          V.readConfigValue(nextSnap.values, "webui.enabled") === false &&
          V.readConfigValue(prevSnap.values, "webui.enabled") !== false;
        skipAbortReconnect = listenerMoved || webuiDisabled || apiDisabled;

        state.mutating = false;
        applySnapshot(nextSnap, { savedKeys: new Set(allowed) });
        const summary = formatResultSummary(res && res.result);
        if (summary) {
          showToast("cfg.ui.toastResetSummary", { summary }, "ok", "Configuration reset: " + summary);
        } else {
          showToast("cfg.ui.toastNoChanges", null, "info", "No configuration changes were applied.");
        }

        if (listenerMoved) {
          const nextUrl = formatBoundUrl(nextSnap);
          state.urlBanner = nextUrl ? { known: true, url: nextUrl } : { known: false, url: "" };
        }
        if (apiDisabled) {
          state.status = CFG_STATUS.DISABLED;
        }
        if (webuiDisabled) {
          state.bannerNotice = V.makeErrDesc(
            i18nKey("cfg.ui.webuiDisabledNotice"),
            null,
            "WebUI has been disabled and will be unavailable after refreshing this page."
          );
        }
        requestRender();

        if (secretChanged) {
          showToast(
            "cfg.ui.toastSecretReverted",
            null,
            "warn",
            "API secret changed on the daemon. Enter the configured API secret in the top bar."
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
        if (listenerMoved || webuiDisabled) return;
        if (apiDisabled) {
          refreshAfterApiDisabled();
          return;
        }
        postMutationFollowUp(allowed.some((k) => k.startsWith("bt.")));
      } catch (err) {
        if (mutationSeq !== state.loadSeq) return;
        state.mutating = false;
        suppressRemote(0);
        if (applyUnavailableStatus(err)) {
          requestRender();
          return;
        }
        state.bannerError = describeError(err);
        requestRender();
        if (err && err.status === 403) {
          load({ preserveBanner: true });
        }
      } finally {
        if (
          shouldRotate &&
          !rotationEnded &&
          mutationSeq === state.loadSeq &&
          typeof kakera.abortSecretRotation === "function"
        ) {
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }
      }
    }

    // POST /kakera/api/v1/config/reload returns ReloadResultDTO directly (NO snapshot wrapper) —
    // MUST follow with GET /kakera/api/v1/config!
    async function reloadFromConfigFile() {
      if (!kakera || typeof kakera.apiFetch !== "function" || state.mutating) return;
      const force = Boolean(state.forceReload);
      if (force && state.snapshot) {
        const critical = state.snapshot.runtime_overrides.filter((k) => CRITICAL_ENTRY_KEYS.has(k)).sort();
        if (critical.length > 0) {
          const confirmSnap = state.snapshot;
          const confirmed = await confirmAction({
            titleKey: "cfg.confirm.reloadForceTitle",
            titleFallback: "Force Reload & Clear Runtime Overrides?",
            messageKey: "cfg.confirm.reloadForceMessage",
            messageParams: { keys: critical.join("\n") },
            messageFallback:
              "Forcing a reload will clear temporary runtime overrides on these critical settings and revert them to YAML/env/CLI:\n" +
              critical.join("\n"),
            confirmKey: "cfg.confirm.reloadForceConfirm",
            confirmFallback: "Force Reload",
            danger: true,
          });
          if (!confirmed || state.snapshot !== confirmSnap || state.mutating) return;
        }
      }

      const prevWebui = state.snapshot ? V.readConfigValue(state.snapshot.values, "webui.enabled") : undefined;
      const shouldRotate = typeof kakera.beginSecretRotation === "function";
      const mutationSeq = ++state.loadSeq;
      state.mutating = true;
      state.bannerError = null;
      state.bannerNotice = null;
      state.pending409Patch = null;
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
        if (mutationSeq !== state.loadSeq) return;
        state.mutating = false;
        state.forceReload = false;

        const applied = asStringArray(result && result.applied);
        const summary = formatResultSummary(result);
        if (result && result.unchanged && !summary) {
          showToast("cfg.ui.toastReloadUnchanged", null, "info", "Config file reloaded: no changes.");
        } else if (summary) {
          showToast("cfg.ui.toastReloadSummary", { summary }, "ok", "Config file reloaded: " + summary);
        } else {
          showToast("cfg.ui.toastReloadUnchanged", null, "info", "Config file reloaded: no changes.");
        }

        const secretChanged = applied.includes("server.secret");
        const listenerMoved = applied.some((k) => LISTENER_KEYS.has(k));
        const apiChanged = applied.includes("api.enabled");
        const webuiChanged = applied.includes("webui.enabled");
        const webuiDisabled = webuiChanged && prevWebui !== false;
        skipAbortReconnect = listenerMoved || webuiDisabled || apiChanged;

        if (listenerMoved) {
          state.urlBanner = { known: false, url: "" };
        }
        if (apiChanged) {
          state.status = CFG_STATUS.DISABLED;
        }
        if (webuiDisabled) {
          state.bannerNotice = V.makeErrDesc(
            i18nKey("cfg.ui.webuiDisabledNotice"),
            null,
            "WebUI has been disabled and will be unavailable after refreshing this page."
          );
        }
        if (secretChanged) {
          showToast(
            "cfg.ui.toastSecretReverted",
            null,
            "warn",
            "API secret changed on the daemon. Enter the configured API secret in the top bar."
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
          postMutationFollowUp(true);
        }
      } catch (err) {
        if (mutationSeq !== state.loadSeq) return;
        state.mutating = false;
        suppressRemote(0);
        if (!applyUnavailableStatus(err)) {
          state.bannerError = describeError(err);
        }
        requestRender();
      } finally {
        if (
          shouldRotate &&
          !rotationEnded &&
          mutationSeq === state.loadSeq &&
          typeof kakera.abortSecretRotation === "function"
        ) {
          kakera.abortSecretRotation({ skipReconnect: skipAbortReconnect });
        }
      }
    }

    async function handleTemporaryToggle(checkbox) {
      if (state.mutating || !state.snapshot) {
        checkbox.checked = state.temporaryMode;
        return;
      }
      const next = Boolean(checkbox.checked);
      if (next) {
        state.temporaryMode = true;
        requestRender();
        return;
      }
      const lockedDraftKeys = Array.from(state.draftByKey.keys())
        .filter((k) => {
          const f = getField(k);
          if (!f || f.tier === "tier1") return false;
          const src = sourceOf(k);
          return src === "env" || src === "cli";
        })
        .sort();
      if (lockedDraftKeys.length > 0) {
        checkbox.checked = true;
        let confirmed = false;
        if (kakera && typeof kakera.confirm === "function") {
          confirmed = await kakera.confirm({
            titleKey: "cfg.confirm.disableTempTitle",
            titleFallback: "Discard Locked Draft Changes?",
            messageKey: "cfg.confirm.disableTempMessage",
            messageParams: { keys: lockedDraftKeys.join("\n") },
            messageFallback:
              "Turning off temporary override will discard unsaved edits to environment/CLI-locked settings:\n" +
              lockedDraftKeys.join("\n"),
            confirmKey: "cfg.confirm.disableTempConfirm",
            confirmFallback: "Discard & Disable",
            danger: true,
          });
        }
        if (!confirmed || !state.snapshot || state.mutating) return;
        for (const k of lockedDraftKeys) {
          state.draftByKey.delete(k);
          state.secretIntentByKey.delete(k);
          state.conflictKeys.delete(k);
          state.fieldErrorByKey.delete(k);
          state.badInputKeys.delete(k);
        }
        clearPending409(false);
        revalidateAllDrafts();
      }
      for (const k of Array.from(state.secretIntentByKey.keys())) {
        const f = getField(k);
        if (f && f.tier !== "tier1") {
          const src = sourceOf(k);
          if (src === "env" || src === "cli") {
            state.secretIntentByKey.delete(k);
          }
        }
      }
      for (const k of Array.from(preserveUiStateByKey.keys())) {
        const pf = getField(k);
        const pSrc = sourceOf(k);
        if (pf && pf.tier !== "tier1" && (pSrc === "env" || pSrc === "cli")) {
          preserveUiStateByKey.delete(k);
        }
      }
      state.temporaryMode = false;
      requestRender();
    }

    // --- Rendering helpers ---

    function formatValuePreview(field, value) {
      if (!field) return String(value ?? "");
      if (field.value_kind === "bool") {
        return value === true ? t("cfg.boolTrue", null, "Enabled (true)") : t("cfg.boolFalse", null, "Disabled (false)");
      }
      if (field.secret_kind === "scalar") {
        return V.isRedactedValue(value)
          ? t("cfg.ui.secretSavedBadge", null, "Saved (hidden)")
          : t("cfg.ui.valueEmpty", null, "(empty)");
      }
      if (field.value_kind === "string_slice") {
        const items = Array.isArray(value) ? value : V.parseStringList(value, false);
        return items.length > 0 ? items.join(", ") : t("cfg.ui.valueEmpty", null, "(empty)");
      }
      if (field.value_kind === "json") {
        const count = Array.isArray(value) ? value.length : 0;
        if (field.key === "proxy.rules") return t("cfg.ui.proxyRuleCount", { count }, count + " rule(s)");
        if (field.key === "schedule.windows") return t("cfg.ui.windowCount", { count }, count + " window(s)");
        if (field.key === "hooks.webhooks") return t("cfg.ui.webhookCount", { count }, count + " webhook(s)");
        if (field.key === "automation.watch.dirs") return t("cfg.ui.watchDirCount", { count }, count + " watch directory(ies)");
        if (field.key === "automation.relocate.rules") {
          let ruleCount = count;
          if (typeof value === "string") {
            try {
              const parsed = JSON.parse(value);
              ruleCount = Array.isArray(parsed) ? parsed.length : 0;
            } catch (_) {
              ruleCount = 0;
            }
          }
          return t("cfg.ui.relocateRuleCount", { count: ruleCount }, ruleCount + " relocate rule(s)");
        }
        return typeof value === "string" ? value : JSON.stringify(value);
      }
      if (value === undefined || value === null || value === "") {
        return t("cfg.ui.valueEmpty", null, "(empty)");
      }
      if (field.value_kind === "byte_size" || field.value_kind === "byte_rate") {
        const hint = W.formatBytesHint(field, value, kakera);
        return hint ? String(value) + " (" + hint + ")" : String(value);
      }
      return String(value);
    }

    function makeSourceBadge(key, envVar) {
      const src = sourceOf(key);
      const meta = SOURCE_META[src];
      const badge = makeEl("span", "badge rt-source-badge " + meta.cls, t(meta.labelKey, null, meta.label));
      badge.setAttribute("data-cfg-source", src);
      if (envVar) {
        badge.title = t("cfg.badge.envVarTitle", { env: envVar }, "Environment variable: " + envVar);
      }
      return badge;
    }

    function buildFieldCard(field) {
      const readOnly = isReadOnly(field);
      const privLocked = isPrivilegedLocked(field);
      const envLocked = isEnvCliLocked(field);
      const disabled = readOnly || privLocked || envLocked || state.mutating;
      const isDirty = state.draftByKey.has(field.key);
      const hasConflict = state.conflictKeys.has(field.key);
      const errText = renderErrDesc(state.fieldErrorByKey.get(field.key));
      const serverVal = getServerDraftValue(field.key);
      const currentVal = getMergedValue(field.key);
      const inputId = "cfg-field-" + field.key;
      const hintId = inputId + "-hint";
      const errId = inputId + "-err";
      const dec = UI_DECORATORS[field.key] || {};

      const card = makeEl(
        "div",
        "opt-card rt-field" +
          (isDirty ? " is-dirty" : "") +
          (errText ? " is-invalid" : "") +
          (hasConflict ? " is-conflict" : "") +
          (readOnly ? " is-readonly" : "")
      );
      card.setAttribute("data-cfg-key", field.key);
      card.setAttribute("data-cfg-kind", field.value_kind);

      const controlResult = W.buildFieldControl({
        field,
        inputId,
        disabled,
        errText,
        serverVal,
        currentVal,
        isDraft: isDirty,
        intent: state.secretIntentByKey.get(field.key) || "",
        placeholder: dec.placeholder || "",
        t,
        kakera,
        getWorkingValue: () => getMergedValue(field.key),
        getServerRawValue: () => getServerRawValue(field.key),
        onEdit: (val) => handleFieldEdit(field, val),
        onEditAndRender: (val) => {
          if (field.key === "hooks.webhooks" || field.key === "automation.relocate.rules") {
            handlePreserveEdit(field, val, UPDATE_MODE.RERENDER);
          } else {
            handleFieldEdit(field, val);
            requestRender();
          }
        },
        onEditCheckPreserve: (val) => handlePreserveEdit(field, val, UPDATE_MODE.CHECK_PRESERVE),
        onTestRelocateRule:
          field.key === "automation.relocate.rules" && host && typeof host.navigateSection === "function"
            ? (testerOpts) => host.navigateSection("automation", { tab: "relocate", tester: testerOpts })
            : null,
        onSecretIntent: (intent, focusId) => {
          if (intent === W.SECRET_INTENT.CLEAR) {
            state.secretIntentByKey.set(field.key, W.SECRET_INTENT.CLEAR);
            state.draftByKey.set(field.key, { value: "", base: serverVal });
            state.conflictKeys.delete(field.key);
            if (state.pending409Patch) clearPending409(false);
            revalidateAllDrafts();
            requestRender();
          } else {
            state.secretIntentByKey.set(field.key, intent);
            requestRender();
            if (focusId) {
              const el = document.getElementById(focusId);
              if (el && typeof el.focus === "function") el.focus();
            }
          }
        },
        onSecretInput: (val) => handleSecretInput(field, val),
        onUndo: () => undoFieldDraft(field.key),
        onBadInput: (isBad) => {
          if (isBad) state.badInputKeys.add(field.key);
          else state.badInputKeys.delete(field.key);
        },
      });

      const head = makeEl("div", "opt-card-head");
      const titleGroup = makeEl("div", "opt-card-title-group");
      // Dynamic i18n prefix via string concatenation ONLY (required by i18n_test.go).
      const labelText = t("cfg.field." + field.key + ".label", null, humanizeKey(field.key));
      const labelEl = controlResult.hasLabelTarget
        ? makeEl("label", "opt-label", labelText)
        : makeEl("span", "opt-label", labelText);
      if (controlResult.hasLabelTarget) {
        labelEl.setAttribute("for", inputId);
      }
      titleGroup.append(labelEl, makeEl("code", "opt-key-code", field.key));

      const badges = makeEl("div", "opt-card-badges");
      badges.appendChild(makeSourceBadge(field.key, field.env_var));

      if (field.env_var) {
        const envChip = makeEl("code", "cfg-env-chip", field.env_var);
        envChip.title = t("cfg.badge.envVarTitle", { env: field.env_var }, "Environment variable: " + field.env_var);
        badges.appendChild(envChip);
      }

      if (field.read_only) {
        badges.appendChild(makeEl("span", "badge badge-muted cfg-badge-readonly", t("cfg.badge.readOnly", null, "Read-only")));
      }
      if (field.startup_only) {
        badges.appendChild(makeEl("span", "badge badge-warn cfg-badge-startup", t("cfg.badge.startupOnly", null, "Startup-only")));
      }
      if (field.tier === "tier1" && !field.read_only) {
        const tierBadge = makeEl("span", "badge badge-muted cfg-badge-tier1", t("cfg.badge.tier1", null, "Tier 1"));
        tierBadge.title = t("cfg.badge.tier1Title", null, "Runtime/YAML/Env/CLI only (never persisted to SQLite)");
        badges.appendChild(tierBadge);
      }
      if (field.privileged) {
        const privBadge = makeEl(
          "span",
          "badge " + (privLocked ? "badge-warn" : "badge-muted") + " cfg-badge-privileged",
          t("cfg.badge.privileged", null, "Privileged")
        );
        privBadge.title = t("cfg.badge.privilegedTitle", null, "Requires server.secret to modify via API");
        badges.appendChild(privBadge);
      }
      if (state.snapshot && state.snapshot.pending_fields.includes(field.key)) {
        const pendingBadge = makeEl("span", "badge badge-info", t("cfg.ui.pendingBadge", null, "Pending Idle"));
        pendingBadge.setAttribute("data-cfg-pending", field.key);
        badges.appendChild(pendingBadge);
      } else if (field.deferred_when_bt_active) {
        const defBadge = makeEl("span", "badge badge-muted cfg-badge-deferred", t("cfg.badge.deferredBt", null, "BT Idle"));
        defBadge.title = t("cfg.badge.deferredBtTitle", null, "Deferred until active BitTorrent sessions are idle");
        badges.appendChild(defBadge);
      }

      const dirtyBadge = makeEl("span", "badge badge-active" + (isDirty ? "" : " hidden"), t("cfg.ui.modifiedBadge", null, "Modified"));
      badges.appendChild(dirtyBadge);

      const undoBtn = makeEl("button", "btn btn-ghost btn-xs" + (isDirty ? "" : " hidden"), t("cfg.ui.undoField", null, "Undo"));
      undoBtn.type = "button";
      undoBtn.disabled = state.mutating;
      undoBtn.setAttribute("data-cfg-undo", field.key);
      undoBtn.addEventListener("click", () => undoFieldDraft(field.key));
      badges.appendChild(undoBtn);

      if (isResettable(field, "all")) {
        const resetBtn = makeEl("button", "btn btn-secondary btn-xs", t("cfg.ui.resetField", null, "Reset"));
        resetBtn.type = "button";
        resetBtn.disabled = state.mutating;
        resetBtn.setAttribute("data-cfg-reset", field.key);
        resetBtn.addEventListener("click", () => resetKeys([field.key], state.resetScope));
        badges.appendChild(resetBtn);
      }

      head.append(titleGroup, badges);
      card.appendChild(head);

      const controlWrap = makeEl("div", "opt-control-wrap");
      if (controlResult.input) {
        controlResult.input.setAttribute("aria-invalid", errText ? "true" : "false");
        controlResult.input.setAttribute("aria-describedby", errText ? hintId + " " + errId : hintId);
      }
      controlWrap.appendChild(controlResult.element);

      // Default comparison chip when effective value differs from schema.default
      if (field.secret_kind !== "scalar" && field.default !== undefined && field.value_kind !== "json") {
        const defaultDraft = V.toDraftValue(field, field.default);
        if (!V.valuesEqual(field, serverVal, defaultDraft)) {
          const defPreview = formatValuePreview(field, field.default);
          controlWrap.appendChild(
            makeEl("div", "cfg-default-diff", t("cfg.ui.defaultValue", { value: defPreview }, "Default: " + defPreview))
          );
        }
      }

      if (dec.tlsPair) {
        controlWrap.appendChild(
          makeEl("div", "cfg-inline-note", t("cfg.ui.tlsPairHint", null, "PEM certificate and private key must both be set or both be empty."))
        );
      }

      let implicitHint = null;
      if (field.key === "webui.dir") {
        implicitHint = makeEl(
          "div",
          "rt-implicit-hint" + (shouldShowWebUIImplicitHint() ? "" : " hidden"),
          t(
            "cfg.ui.webuiDirImplicitEnable",
            null,
            "Note: setting a non-empty WebUI directory implicitly enables webui.enabled unless you explicitly set it to disabled."
          )
        );
        controlWrap.appendChild(implicitHint);
      }

      let relocateHints = null;
      if (field.key === "automation.relocate.rules") {
        relocateHints = makeEl("div", "rt-editor-list");
        relocateHints.setAttribute("data-cfg-relocate-hints", "true");
        renderRelocateHints(relocateHints);
        controlWrap.appendChild(relocateHints);
      }

      card.appendChild(controlWrap);

      let conflictEl = null;
      if (hasConflict) {
        const serverPreview = formatValuePreview(field, serverVal);
        const conflictBox = makeEl("div", "rt-conflict-banner");
        conflictEl = conflictBox;
        conflictBox.setAttribute("role", "alert");
        conflictBox.appendChild(
          makeEl(
            "span",
            "",
            t(
              "cfg.ui.conflictField",
              { value: serverPreview },
              "Changed on the daemon to " + serverPreview + " since you started editing."
            )
          )
        );
        const cActions = makeEl("div", "rt-conflict-actions");
        const btnKeep = makeEl("button", "btn btn-secondary btn-xs", t("cfg.ui.conflictKeepMine", null, "Keep mine"));
        btnKeep.type = "button";
        btnKeep.disabled = state.mutating;
        btnKeep.setAttribute("data-cfg-conflict-keep", field.key);
        btnKeep.addEventListener("click", () => resolveConflictKeepMine(field.key));
        const btnServer = makeEl("button", "btn btn-secondary btn-xs", t("cfg.ui.conflictUseServer", null, "Use server"));
        btnServer.type = "button";
        btnServer.disabled = state.mutating;
        btnServer.setAttribute("data-cfg-conflict-use-server", field.key);
        btnServer.addEventListener("click", () => resolveConflictUseServer(field.key));
        cActions.append(btnKeep, btnServer);
        conflictBox.appendChild(cActions);
        card.appendChild(conflictBox);
      }

      const descText = t("cfg.field." + field.key + ".desc", null, "");
      const hintEl = makeEl("div", "opt-hint", descText);
      hintEl.id = hintId;
      card.appendChild(hintEl);

      if (readOnly) {
        card.appendChild(
          makeEl(
            "div",
            "rt-lock-hint",
            field.startup_only
              ? t("cfg.ui.lockStartupOnly", null, "Startup-only setting: configure via YAML, environment variable, or CLI flag and restart the daemon.")
              : t("cfg.ui.lockReadOnly", null, "Read-only setting: cannot be changed while the daemon is running.")
          )
        );
      } else if (privLocked) {
        card.appendChild(
          makeEl(
            "div",
            "rt-lock-hint",
            t(
              "cfg.ui.lockPrivileged",
              null,
              "Protected field: set server.secret in your YAML config and click Reload, or set it via env/CLI and restart."
            )
          )
        );
      } else if (envLocked) {
        card.appendChild(
          makeEl(
            "div",
            "rt-lock-hint",
            t(
              "cfg.ui.lockEnvCli",
              null,
              "Locked by an environment variable or CLI flag. Enable Temporary override above to edit it for this run only."
            )
          )
        );
      }

      const errorEl = makeEl("div", "opt-error" + (errText ? "" : " hidden"), errText);
      errorEl.id = errId;
      errorEl.setAttribute("role", "alert");
      card.appendChild(errorEl);

      fieldHandles.set(field.key, {
        card,
        input: controlResult.input,
        focusEl: controlResult.focusEl,
        dirtyBadge,
        undoBtn,
        errorEl,
        bytesHint: controlResult.bytesHint || null,
        presetButtons: controlResult.presetButtons || null,
        implicitHint,
        relocateHints,
        conflictEl,
        hintId,
        errId,
      });
      return card;
    }

    function buildSubgroupFieldset(titleText, fields, extraTopEl) {
      const fs = makeEl("fieldset", "cfg-subgroup");
      fs.appendChild(makeEl("legend", "cfg-subgroup-title", titleText));
      if (extraTopEl) fs.appendChild(extraTopEl);
      const list = makeEl("div", "opt-list");
      for (const f of fields) {
        list.appendChild(buildFieldCard(f));
      }
      fs.appendChild(list);
      return fs;
    }

    function renderSectionFields(secName, fields) {
      const container = document.createDocumentFragment();

      if (secName === "bt") {
        const engineFields = [];
        const antiLeechBuckets = new Map(BT_ANTI_LEECH_SUBGROUP_DEFS.map((g) => [g.id, []]));
        for (const f of fields) {
          if (f.key.startsWith("bt.anti_leech.")) {
            const subId = BT_ANTI_LEECH_SUBGROUPS[f.key] || "core";
            antiLeechBuckets.get(subId).push(f);
          } else {
            engineFields.push(f);
          }
        }
        if (engineFields.length > 0) {
          container.appendChild(
            buildSubgroupFieldset(t("cfg.subgroup.bt.engine", null, "Engine & Trackers"), engineFields)
          );
        }
        const alWrap = makeEl("div", "cfg-anti-leech-wrap");
        const alHead = makeEl("div", "cfg-anti-leech-head");
        alHead.appendChild(makeEl("h4", "cfg-anti-leech-title", t("cfg.subgroup.bt.antiLeech", null, "BitTorrent Anti-Leech")));
        const linkBar = makeEl("div", "rt-link-bar");
        const btnBans = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.openBtBans", null, "Open BT Anti-Leech Bans"));
        btnBans.type = "button";
        btnBans.setAttribute("data-cfg-action", "open-bt-bans");
        btnBans.addEventListener("click", () => {
          if (host && typeof host.navigateSection === "function") host.navigateSection("bt-bans");
        });
        linkBar.appendChild(btnBans);
        alHead.appendChild(linkBar);
        alWrap.appendChild(alHead);

        for (const sg of BT_ANTI_LEECH_SUBGROUP_DEFS) {
          const items = antiLeechBuckets.get(sg.id) || [];
          if (items.length === 0) continue;
          const fs = buildSubgroupFieldset(t(sg.titleKey, null, sg.title), items);
          fs.setAttribute("data-cfg-subgroup", sg.id);
          alWrap.appendChild(fs);
        }
        container.appendChild(alWrap);
        return container;
      }

      if (secName === "download") {
        const buckets = new Map(DOWNLOAD_SUBGROUP_DEFS.map((g) => [g.id, []]));
        for (const f of fields) {
          const sgId = getDownloadSubgroup(f.key);
          if (!buckets.has(sgId)) buckets.set(sgId, []);
          buckets.get(sgId).push(f);
        }
        for (const sg of DOWNLOAD_SUBGROUP_DEFS) {
          const items = buckets.get(sg.id) || [];
          if (items.length === 0) continue;
          container.appendChild(buildSubgroupFieldset(t(sg.titleKey, null, sg.title), items));
        }
        return container;
      }

      if (secName === "compat") {
        const groups = [
          { prefix: "compat.aria2.", titleKey: i18nKey("cfg.subgroup.compat.aria2"), fallback: "aria2 JSON-RPC Compatibility" },
          { prefix: "compat.qbittorrent.", titleKey: i18nKey("cfg.subgroup.compat.qbittorrent"), fallback: "qBittorrent Web API Compatibility" },
          { prefix: "compat.transmission.", titleKey: i18nKey("cfg.subgroup.compat.transmission"), fallback: "Transmission RPC Compatibility" },
        ];
        const used = new Set();
        for (const g of groups) {
          const items = fields.filter((f) => f.key.startsWith(g.prefix));
          if (items.length === 0) continue;
          items.forEach((f) => used.add(f.key));
          container.appendChild(buildSubgroupFieldset(t(g.titleKey, null, g.fallback), items));
        }
        const rest = fields.filter((f) => !used.has(f.key));
        if (rest.length > 0) {
          const list = makeEl("div", "opt-list");
          rest.forEach((f) => list.appendChild(buildFieldCard(f)));
          container.appendChild(list);
        }
        return container;
      }

      if (secName === "extproto") {
        const s3 = fields.filter((f) => f.key.startsWith("extproto.s3."));
        const sftp = fields.filter((f) => f.key.startsWith("extproto.sftp."));
        const rest = fields.filter((f) => !f.key.startsWith("extproto.s3.") && !f.key.startsWith("extproto.sftp."));
        if (s3.length > 0) container.appendChild(buildSubgroupFieldset(t("cfg.subgroup.extproto.s3", null, "Amazon S3 / S3-Compatible"), s3));
        if (sftp.length > 0) container.appendChild(buildSubgroupFieldset(t("cfg.subgroup.extproto.sftp", null, "SFTP (SSH File Transfer)"), sftp));
        if (rest.length > 0) {
          const list = makeEl("div", "opt-list");
          rest.forEach((f) => list.appendChild(buildFieldCard(f)));
          container.appendChild(list);
        }
        return container;
      }

      if (secName === "automation") {
        const linkBar = makeEl("div", "rt-link-bar");
        const btnAuto = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.openAutomationPanel", null, "Open Automation Status"));
        btnAuto.type = "button";
        btnAuto.setAttribute("data-cfg-action", "open-automation");
        btnAuto.addEventListener("click", () => {
          if (host && typeof host.navigateSection === "function") host.navigateSection("automation");
        });
        linkBar.appendChild(btnAuto);
        container.appendChild(linkBar);

        const general = fields.filter(
          (f) => !f.key.startsWith("automation.watch.") && !f.key.startsWith("automation.rss.") && !f.key.startsWith("automation.relocate.")
        );
        const watch = fields.filter((f) => f.key.startsWith("automation.watch."));
        const rss = fields.filter((f) => f.key.startsWith("automation.rss."));
        const relocate = fields.filter((f) => f.key.startsWith("automation.relocate."));
        if (general.length > 0) container.appendChild(buildSubgroupFieldset(t("cfg.subgroup.automation.general", null, "General"), general));
        if (watch.length > 0) container.appendChild(buildSubgroupFieldset(t("cfg.subgroup.automation.watch", null, "Watch Directories"), watch));
        if (rss.length > 0) container.appendChild(buildSubgroupFieldset(t("cfg.subgroup.automation.rss", null, "RSS Subscriptions"), rss));
        if (relocate.length > 0) {
          const relLinkBar = makeEl("div", "rt-link-bar");
          const btnRelStatus = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.openRelocateStatus", null, "Open Auto-Relocate Status"));
          btnRelStatus.type = "button";
          btnRelStatus.setAttribute("data-cfg-action", "open-relocate-status");
          btnRelStatus.addEventListener("click", () => {
            if (host && typeof host.navigateSection === "function") {
              host.navigateSection("automation", { tab: "relocate" });
            }
          });
          relLinkBar.appendChild(btnRelStatus);
          const relFs = buildSubgroupFieldset(t("cfg.subgroup.automation.relocate", null, "Auto-Relocate"), relocate, relLinkBar);
          relFs.setAttribute("data-cfg-subgroup", "automation-relocate");
          container.appendChild(relFs);
        }
        return container;
      }

      const list = makeEl("div", "opt-list");
      for (const f of fields) {
        list.appendChild(buildFieldCard(f));
      }
      container.appendChild(list);
      return container;
    }

    function buildSearchResults(query) {
      const needle = query.trim().toLowerCase();
      const matches = [];
      for (const field of getAllFields()) {
        const label = t("cfg.field." + field.key + ".label", null, humanizeKey(field.key)).toLowerCase();
        const desc = t("cfg.field." + field.key + ".desc", null, "").toLowerCase();
        const secTitle = t("cfg.section." + field.section + ".title", null, humanizeSection(field.section)).toLowerCase();
        const hay = field.key.toLowerCase() + " " + label + " " + desc + " " + field.env_var.toLowerCase() + " " + secTitle;
        if (hay.includes(needle)) {
          matches.push(field);
        }
      }

      const frag = document.createDocumentFragment();
      const summary = makeEl(
        "div",
        "cfg-search-summary",
        t(
          "cfg.ui.searchSummary",
          { count: matches.length, total: getAllFields().length },
          "Showing " + matches.length + " of " + getAllFields().length + " settings"
        )
      );
      frag.appendChild(summary);

      if (matches.length === 0) {
        frag.appendChild(makeEl("div", "settings-empty", t("cfg.ui.searchEmpty", null, "No settings match your filter.")));
        return frag;
      }

      const bySection = new Map();
      for (const f of matches) {
        if (!bySection.has(f.section)) bySection.set(f.section, []);
        bySection.get(f.section).push(f);
      }
      for (const secName of getSchemaSections()) {
        const items = bySection.get(secName);
        if (!items || items.length === 0) continue;
        const secTitle = t("cfg.section." + secName + ".title", null, humanizeSection(secName));
        frag.appendChild(buildSubgroupFieldset(secTitle, items));
      }
      return frag;
    }

    function buildToolbar() {
      const snap = state.snapshot;
      const caps = getCapabilities();
      const bar = makeEl("div", "rt-toolbar");

      const topRow = makeEl("div", "cfg-toolbar-top");
      const info = makeEl("div", "rt-toolbar-info");
      if (snap) {
        const fileText = snap.config_file
          ? t("cfg.ui.configFile", { path: snap.config_file }, "Config file: " + snap.config_file)
          : t("cfg.ui.noConfigFile", null, "No config file in use");
        const fileEl = makeEl("span", "rt-toolbar-file", fileText);
        fileEl.setAttribute("dir", "auto");
        info.appendChild(fileEl);
      }

      const actions = makeEl("div", "rt-toolbar-actions");
      if (snap) {
        const tempLabel = makeEl("label", "checkbox-label rt-toolbar-toggle");
        const tempCheck = document.createElement("input");
        tempCheck.type = "checkbox";
        tempCheck.id = "cfg-temporary-toggle";
        tempCheck.checked = state.temporaryMode;
        tempCheck.disabled = state.mutating;
        tempCheck.setAttribute("data-cfg-action", "temporary");
        tempCheck.addEventListener("change", () => handleTemporaryToggle(tempCheck));
        tempLabel.append(tempCheck, makeEl("span", "", t("cfg.ui.temporaryOverride", null, "Temporary override")));
        actions.appendChild(tempLabel);
      }

      if (caps.hasConfigReload) {
        if (snap) {
          const forceLabel = makeEl("label", "checkbox-label rt-toolbar-toggle");
          const forceCheck = document.createElement("input");
          forceCheck.type = "checkbox";
          forceCheck.id = "cfg-force-reload-toggle";
          forceCheck.checked = state.forceReload;
          forceCheck.disabled = state.mutating || state.status === CFG_STATUS.LOADING;
          forceCheck.setAttribute("data-cfg-action", "force-reload");
          forceCheck.addEventListener("change", () => {
            state.forceReload = Boolean(forceCheck.checked);
          });
          forceLabel.append(forceCheck, makeEl("span", "", t("cfg.ui.forceReload", null, "Force clear temporary overrides")));
          actions.appendChild(forceLabel);
        }
        const btnReload = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.reload", null, "Reload from Config File"));
        btnReload.type = "button";
        btnReload.disabled = state.mutating || state.status === CFG_STATUS.LOADING;
        btnReload.setAttribute("data-cfg-action", "reload");
        btnReload.addEventListener("click", () => reloadFromConfigFile());
        actions.appendChild(btnReload);
      }

      const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.refresh", null, "Refresh"));
      btnRefresh.type = "button";
      btnRefresh.disabled = state.mutating || state.status === CFG_STATUS.LOADING;
      btnRefresh.setAttribute("data-cfg-action", "refresh");
      btnRefresh.addEventListener("click", () => ensureLoaded(true));
      actions.appendChild(btnRefresh);

      topRow.append(info, actions);
      bar.appendChild(topRow);

      // Global search landmark across all 163 schema fields
      if (snap) {
        const searchWrap = document.createElement("search");
        searchWrap.className = "cfg-search-bar";
        const searchId = "cfg-global-search";
        const searchIn = document.createElement("input");
        searchIn.type = "search";
        searchIn.id = searchId;
        searchIn.className = "cfg-search-input";
        searchIn.autocomplete = "off";
        searchIn.spellcheck = false;
        searchIn.placeholder = t("cfg.ui.searchPlaceholder", null, "Filter all settings by key, label, description, or env var...");
        searchIn.setAttribute("aria-label", t("cfg.ui.searchAria", null, "Filter all configuration settings"));
        searchIn.setAttribute("data-cfg-search", "");
        searchIn.value = state.searchQuery;
        searchIn.addEventListener("input", () => {
          state.searchQuery = searchIn.value;
          requestRenderPreservingFocus();
        });
        searchWrap.appendChild(searchIn);

        if (state.searchQuery) {
          const btnClear = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.searchClear", null, "Clear"));
          btnClear.type = "button";
          btnClear.setAttribute("data-cfg-search-clear", "");
          btnClear.addEventListener("click", () => {
            state.searchQuery = "";
            requestRender();
          });
          searchWrap.appendChild(btnClear);
        }
        bar.appendChild(searchWrap);
      }

      return bar;
    }

    function buildErrorBanner(desc) {
      const banner = makeEl("div", "settings-notice settings-notice--warn rt-error-banner");
      banner.setAttribute("role", "alert");
      banner.appendChild(makeEl("strong", "", t(desc.titleKey, null, desc.fallback)));
      if (desc.detail) {
        banner.appendChild(makeEl("div", "rt-error-detail", desc.detail));
      }
      if (desc.retry409 && state.pending409Patch) {
        const row = makeEl("div", "rt-error-actions");
        const btnRetry = makeEl("button", "btn btn-primary btn-sm", t("cfg.ui.retry409", null, "Retry as temporary override"));
        btnRetry.type = "button";
        btnRetry.disabled = state.mutating;
        btnRetry.setAttribute("data-cfg-action", "retry-409");
        btnRetry.addEventListener("click", () => retryPending409());
        row.appendChild(btnRetry);
        banner.appendChild(row);
      }
      return banner;
    }

    function renderSection(id) {
      fieldHandles.clear();
      activeErrorBannerEl = null;
      const secName = sectionNameFromId(id);
      const sec = makeEl("section", "settings-section rt-section");
      if (!secName) return sec;
      sec.setAttribute("data-cfg-section", id);

      const liveRegion = makeEl("div", "visually-hidden", state.liveAnnouncement);
      liveRegion.setAttribute("role", "status");
      liveRegion.setAttribute("aria-live", "polite");
      liveRegion.setAttribute("aria-atomic", "true");
      activeLiveRegionEl = liveRegion;
      sec.appendChild(liveRegion);

      const head = makeEl("div", "settings-section-head");
      const titleWrap = makeEl("div", "");
      titleWrap.appendChild(
        makeEl("h3", "settings-section-title", t("cfg.section." + secName + ".title", null, humanizeSection(secName)))
      );
      titleWrap.appendChild(
        makeEl("p", "settings-section-desc", t("cfg.section." + secName + ".desc", null, ""))
      );
      head.appendChild(titleWrap);

      const capState = capabilityState();
      const secFields = getSectionFields(secName);
      if (isAvailable() && state.snapshot) {
        const hasAnyDb = secFields.some((f) => isResettable(f, "db"));
        const hasAnyRt = secFields.some((f) => isResettable(f, "runtime"));
        const resettableKeys = secFields.filter((f) => isResettable(f, state.resetScope)).map((f) => f.key);
        const headActions = makeEl("div", "settings-section-actions");

        if (hasAnyDb && hasAnyRt) {
          const scopeSel = document.createElement("select");
          scopeSel.className = "select-control cfg-reset-scope-select";
          scopeSel.disabled = state.mutating;
          scopeSel.setAttribute("aria-label", t("cfg.reset.scopeAria", null, "Reset scope"));
          scopeSel.setAttribute("data-cfg-reset-scope", "");
          const scopeOpts = [
            { value: "all", key: i18nKey("cfg.reset.scopeAll"), label: "Reset all overrides" },
            { value: "db", key: i18nKey("cfg.reset.scopeDb"), label: "Reset DB overrides" },
            { value: "runtime", key: i18nKey("cfg.reset.scopeRuntime"), label: "Reset runtime overrides" },
          ];
          for (const so of scopeOpts) {
            const opt = document.createElement("option");
            opt.value = so.value;
            opt.textContent = t(so.key, null, so.label);
            if (state.resetScope === so.value) opt.selected = true;
            scopeSel.appendChild(opt);
          }
          scopeSel.addEventListener("change", () => {
            state.resetScope = scopeSel.value;
            requestRender();
          });
          headActions.appendChild(scopeSel);
        }

        const btnResetSec = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.resetSection", null, "Reset Section"));
        btnResetSec.type = "button";
        btnResetSec.disabled = state.mutating || resettableKeys.length === 0;
        btnResetSec.setAttribute("data-cfg-reset-section", id);
        btnResetSec.addEventListener("click", () => resetKeys(resettableKeys, state.resetScope));
        headActions.appendChild(btnResetSec);
        head.appendChild(headActions);
      }
      sec.appendChild(head);

      function appendPostMutationBanners() {
        if (state.urlBanner) {
          const urlEl = makeEl(
            "div",
            "rt-url-hint",
            state.urlBanner.url
              ? t("cfg.ui.listenerMovedUrl", { url: state.urlBanner.url }, "Listener updated. New address: " + state.urlBanner.url)
              : t("cfg.ui.listenerMovedReload", null, "Listener changed per config file. Reconnect using the configured address.")
          );
          urlEl.setAttribute("role", "status");
          sec.appendChild(urlEl);
        }
        if (state.bannerNotice) {
          const noticeEl = makeEl("div", "settings-notice settings-notice--warn", renderErrDesc(state.bannerNotice));
          noticeEl.setAttribute("role", "status");
          sec.appendChild(noticeEl);
        }
      }

      if (capState === CAP_STATE.API_OFF || state.status === CFG_STATUS.DISABLED) {
        appendPostMutationBanners();
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--info",
            t("cfg.ui.apiDisabled", null, "Native API v1 is disabled on this daemon. Enable api.enabled to edit runtime configuration.")
          )
        );
        return sec;
      }

      if (capState === CAP_STATE.NO_RUNTIME_CONFIG || state.status === CFG_STATUS.NOT_IMPLEMENTED) {
        appendPostMutationBanners();
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--info",
            t("cfg.ui.notAvailable", null, "Runtime configuration API is not available on this daemon.")
          )
        );
        return sec;
      }

      sec.appendChild(buildToolbar());
      appendPostMutationBanners();

      if (state.bannerError) {
        activeErrorBannerEl = buildErrorBanner(state.bannerError);
        sec.appendChild(activeErrorBannerEl);
      }

      if (!state.snapshot) {
        if (state.status === CFG_STATUS.ERROR) {
          const retryWrap = makeEl("div", "settings-empty");
          const btnRetry = makeEl("button", "btn btn-primary btn-sm", t("cfg.ui.retryLoad", null, "Retry Loading Configuration"));
          btnRetry.type = "button";
          btnRetry.addEventListener("click", () => ensureLoaded(true));
          retryWrap.appendChild(btnRetry);
          sec.appendChild(retryWrap);
        } else {
          sec.appendChild(makeEl("div", "settings-loading", t("cfg.ui.loading", null, "Loading runtime configuration...")));
        }
        return sec;
      }

      // Privileged-lock notice banner (dynamic count from schema — NEVER hardcoded!)
      if (!state.snapshot.has_secret) {
        const sectionHasPrivileged = secFields.some((f) => f.privileged);
        if (sectionHasPrivileged || state.searchQuery.trim() !== "") {
          const privCount = privilegedFieldCount();
          const privBanner = makeEl(
            "div",
            "settings-notice settings-notice--warn",
            t(
              "cfg.ui.privilegedBanner",
              { count: privCount },
              "No API secret (server.secret) is configured. All " +
                privCount +
                " privileged settings are locked until server.secret is set via YAML reload, env, or CLI."
            )
          );
          sec.appendChild(privBanner);
        }
      }

      if (state.searchQuery.trim() !== "") {
        sec.appendChild(buildSearchResults(state.searchQuery));
      } else {
        sec.appendChild(renderSectionFields(secName, secFields));
      }

      return sec;
    }

    function renderSaveBar(container) {
      if (!container) return;
      container.textContent = "";
      const dirtyCount = state.draftByKey.size;
      if (!isAvailable() || !state.snapshot || dirtyCount === 0) {
        container.classList.add("hidden");
        return;
      }
      container.classList.remove("hidden");

      const bar = makeEl("div", "settings-dirty-bar");
      const info = makeEl("div", "settings-dirty-info");
      info.appendChild(
        makeEl(
          "span",
          "settings-dirty-count",
          t("cfg.ui.unsavedCount", { count: dirtyCount }, dirtyCount + " unsaved change(s)")
        )
      );

      if (state.conflictKeys.size > 0) {
        info.appendChild(
          makeEl(
            "span",
            "badge badge-warn",
            t(
              "cfg.ui.conflictSummary",
              { count: state.conflictKeys.size },
              state.conflictKeys.size + " conflict(s) to resolve"
            )
          )
        );
      }

      if (state.temporaryMode) {
        info.appendChild(
          makeEl("span", "badge badge-info", t("cfg.ui.temporaryBadge", null, "Temporary (memory only)"))
        );
      }

      const keysWrap = makeEl("div", "settings-dirty-keys");
      for (const key of Array.from(state.draftByKey.keys()).slice(0, 6)) {
        keysWrap.appendChild(makeEl("span", "settings-dirty-key-chip", key));
      }
      if (dirtyCount > 6) {
        keysWrap.appendChild(makeEl("span", "settings-dirty-key-chip", "+" + (dirtyCount - 6)));
      }
      info.appendChild(keysWrap);

      const actions = makeEl("div", "settings-dirty-actions");
      const btnDiscard = makeEl("button", "btn btn-ghost btn-sm", t("cfg.ui.discard", null, "Discard"));
      btnDiscard.type = "button";
      btnDiscard.disabled = state.mutating;
      btnDiscard.setAttribute("data-cfg-action", "discard");
      btnDiscard.addEventListener("click", () => discardAllDrafts());

      const btnSave = makeEl(
        "button",
        "btn btn-primary btn-sm",
        state.mutating
          ? t("cfg.ui.saving", null, "Saving...")
          : state.temporaryMode
            ? t("cfg.ui.saveTemporary", null, "Apply Temporarily")
            : t("cfg.ui.save", null, "Save & Apply")
      );
      btnSave.type = "button";
      btnSave.disabled = state.mutating || state.conflictKeys.size > 0;
      btnSave.setAttribute("data-cfg-action", "save");
      btnSave.addEventListener("click", () => saveDrafts());

      actions.append(btnDiscard, btnSave);
      bar.append(info, actions);
      container.appendChild(bar);
    }

    return {
      getSections,
      isSectionId,
      ensureLoaded,
      load,
      onStateChange,
      onSessionReset,
      onAuthChanged,
      getDirtyCount,
      renderSection,
      renderSaveBar,
      hasUnsavedChanges: () => state.draftByKey.size > 0,
      discardAllDrafts,
      stageRelocateRule,
      scrollToSubgroup,
      getSnapshot: () => state.snapshot,
    };
  }

  globalThis.kakeraConfigPanel = Object.freeze({
    SECTION_PREFIX,
    SECTION_ORDER,
    BT_ANTI_LEECH_SUBGROUP_DEFS,
    BT_ANTI_LEECH_SUBGROUPS,
    UI_DECORATORS,
    humanizeKey,
    humanizeSection,
    sectionIdFor,
    sectionNameFromId,
    create,
  });
})();
