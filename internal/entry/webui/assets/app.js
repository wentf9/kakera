(() => {
  "use strict";

  const RPC_URL = "/jsonrpc";
  const SECRET_KEY = "kakera_rpc_secret";
  const THEME_KEY = "kakera_theme";
  const POLL_NORMAL_MS = 2000;
  const POLL_SSE_RECONCILE_MS = 10000;
  const MAX_MULTICALL_CHUNK = 1024;
  const MAX_RPC_BODY_BYTES = 4 * 1024 * 1024;
  const MAX_TOASTS = 5;
  const BACKOFF_BASE_MS = 1000;
  const BACKOFF_MAX_MS = 30000;
  const SYNC_DEBOUNCE_MS = 250;
  const FOCUSABLE_SELECTOR =
    'a[href], area[href], button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), summary, [tabindex]:not([tabindex="-1"])';
  const PROTOCOL_FALLBACKS = Object.freeze({
    all: "All Protocols",
    http: "HTTP",
    bt: "BT",
    hls: "HLS",
    dash: "DASH",
    ftp: "FTP",
    sftp: "SFTP",
    webdav: "WebDAV",
    s3: "S3",
    unknown: "Other",
  });

  const VALID_VIEWS = new Set(["tasks", "settings", "status"]);
  const KNOWN_STATUSES = new Set([
    "active",
    "waiting",
    "paused",
    "complete",
    "error",
    "removed",
    "unknown",
  ]);
  const KNOWN_STATES = new Set([
    "pending",
    "resolving",
    "active",
    "paused",
    "verifying",
    "finalizing",
    "seeding",
    "completed",
    "complete",
    "error",
    "removed",
    "unknown",
  ]);
  const WS_PUSH_METHODS = new Set([
    "aria2.onDownloadStart",
    "aria2.onDownloadPause",
    "aria2.onDownloadStop",
    "aria2.onDownloadComplete",
    "aria2.onBtDownloadComplete",
    "aria2.onDownloadError",
  ]);
  const RPC_METHODS = Object.freeze({
    getVersion: "aria2.getVersion",
    getGlobalStat: "aria2.getGlobalStat",
    tellActive: "aria2.tellActive",
    tellWaiting: "aria2.tellWaiting",
    tellStopped: "aria2.tellStopped",
    addUri: "aria2.addUri",
    addTorrent: "aria2.addTorrent",
    addMetalink: "aria2.addMetalink",
    pause: "aria2.pause",
    forcePause: "aria2.forcePause",
    unpause: "aria2.unpause",
    remove: "aria2.remove",
    forceRemove: "aria2.forceRemove",
    removeDownloadResult: "aria2.removeDownloadResult",
    purgeDownloadResult: "aria2.purgeDownloadResult",
  });

  const i18n = globalThis.kakeraI18n || null;

  function i18nKey(key) {
    return key;
  }

  function t(key, params, fallback) {
    if (i18n) {
      return i18n.t(key, params, fallback);
    }
    if (fallback !== undefined) {
      return interpolateFallback(fallback, params);
    }
    return key;
  }

  function interpolateFallback(template, params) {
    if (!params || typeof params !== "object") return String(template);
    return String(template).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => {
      if (!Object.prototype.hasOwnProperty.call(params, name)) return match;
      const val = params[name];
      return val === undefined || val === null ? "" : String(val);
    });
  }

  function safeStorageGet(storage, key) {
    try {
      return storage.getItem(key) || "";
    } catch (_) {
      return "";
    }
  }

  function safeStorageSet(storage, key, val) {
    try {
      storage.setItem(key, val);
    } catch (_) {
    }
  }

  function safeStorageRemove(storage, key) {
    try {
      storage.removeItem(key);
    } catch (_) {
    }
  }

  const busListeners = new Map();

  function busOn(ev, fn) {
    if (typeof fn !== "function") return () => {};
    let set = busListeners.get(ev);
    if (!set) {
      set = new Set();
      busListeners.set(ev, set);
    }
    set.add(fn);
    return () => busOff(ev, fn);
  }

  function busOff(ev, fn) {
    const set = busListeners.get(ev);
    if (!set) return;
    set.delete(fn);
    if (set.size === 0) {
      busListeners.delete(ev);
    }
  }

  function busEmit(ev, payload) {
    const set = busListeners.get(ev);
    if (!set || set.size === 0) return;
    for (const fn of Array.from(set)) {
      try {
        fn(payload);
      } catch (_) {
      }
    }
  }

  const bus = Object.freeze({
    on: busOn,
    off: busOff,
    emit: busEmit,
  });

  const state = {
    secret: safeStorageGet(sessionStorage, SECRET_KEY),
    theme: "auto",
    view: "tasks",
    polling: true,
    daemonShuttingDown: false,
    connectionState: "connecting",
    transport: "poll",
    wsState: "closed",
    sseState: "closed",
    versionLoaded: false,
    version: "",
    features: [],
    capabilities: {
      apiV2: false,
      v2Version: "",
      v2Protocols: [],
      v2Features: [],
      hasSSE: false,
      hasHotswap: false,
      hasProxyRules: false,
      hasMetrics: false,
      hasRuntimeConfig: false,
      hasConfigReload: false,
      hasCategories: false,
      hasTags: false,
      hasMetalink: false,
      hasHTTPCookies: false,
      hasHLSLive: false,
    },
    globalStat: {
      downloadSpeed: 0,
      uploadSpeed: 0,
      numActive: 0,
      numWaiting: 0,
      numStopped: 0,
      numStoppedTotal: 0,
      activeConnections: 0,
      stateCounts: null,
    },
    tasks: {
      active: [],
      waiting: [],
      stopped: [],
      v2MetaByGid: {},
    },
    lastUpdatedAt: null,
    error: null,
  };

  let reqId = 1;
  let sessionEpoch = 1;
  let pollTimerId = null;
  let syncDebounceTimer = null;
  let refreshInFlight = null;
  let refreshInFlightEpoch = 0;
  let refreshNextPromise = null;
  let refreshQueued = false;
  let apiV2ProbedEpoch = 0;
  let bootstrapped = false;
  let mountedModules = false;
  let unloading = false;
  let secretRotating = false;

  let wsConn = null;
  let wsReconnectTimer = null;
  let wsBackoffMs = BACKOFF_BASE_MS;
  let wsAuthReqId = "";
  let wsAuthBlocked = false;

  let sseController = null;
  let sseReconnectTimer = null;
  let sseBackoffMs = BACKOFF_BASE_MS;
  let sseAuthBlocked = false;

  const registeredModules = new Map();

  const activeToasts = new Set();
  const focusTrapStack = [];

  let activeConfirm = null;

  const dom = {};

  function resolveDOM() {
    dom.versionBadge = document.getElementById("version-badge");
    dom.transportPill = document.getElementById("transport-pill");
    dom.secretInput = document.getElementById("rpc-secret");
    dom.btnSaveSecret = document.getElementById("btn-save-secret");
    dom.btnAddOpen = document.getElementById("btn-add-open");
    dom.btnRefresh = document.getElementById("btn-refresh");
    dom.btnPoll = document.getElementById("btn-poll");
    dom.btnTheme = document.getElementById("btn-theme");
    dom.localeSelect = document.getElementById("locale-select");
    dom.alertBanner = document.getElementById("alert-banner");
    dom.statDlSpeed = document.getElementById("stat-dl-speed");
    dom.statUlSpeed = document.getElementById("stat-ul-speed");
    dom.statActive = document.getElementById("stat-active");
    dom.statWaiting = document.getElementById("stat-waiting");
    dom.statStopped = document.getElementById("stat-stopped");
    dom.statConnections = document.getElementById("stat-connections");
    dom.addPanel = document.getElementById("add-panel");
    dom.viewTasks = document.getElementById("view-tasks");
    dom.viewSettings = document.getElementById("view-settings");
    dom.viewStatus = document.getElementById("view-status");
    dom.confirmMount = document.getElementById("confirm-dialog-mount");
    dom.toastContainer = document.getElementById("toast-container");
    dom.rpcEndpointLabel = document.getElementById("rpc-endpoint-label");
    dom.featuresLabel = document.getElementById("features-label");
    dom.lastUpdated = document.getElementById("last-updated");
    dom.navTabs = Array.from(document.querySelectorAll(".nav-tab[data-view]"));
  }

  function makeLocalizedError(key, params, fallback) {
    const err = new Error(t(key, params, fallback));
    err.i18nKey = key;
    err.i18nParams = params || null;
    err.i18nFallback = fallback;
    return err;
  }

  function formatErrorDetail(err) {
    if (err && err.i18nKey) {
      return t(err.i18nKey, err.i18nParams, err.i18nFallback);
    }
    if (err && err.message) {
      return err.message;
    }
    return t("error.rpcGeneric", null, "RPC error");
  }

  function renderMessage(desc) {
    if (desc === null || desc === undefined || desc === "") return "";
    if (typeof desc === "string") return desc;
    if (desc instanceof Error) return formatErrorDetail(desc);
    if (typeof desc === "object") {
      const key = desc.key || desc.errorKey || "";
      const baseParams = desc.params || desc.errorParams;
      const params = baseParams && typeof baseParams === "object" ? Object.assign({}, baseParams) : {};
      if (desc.err) {
        params.message = formatErrorDetail(desc.err);
      } else if (typeof params.detailKey === "string" && params.detailKey) {
        const detailFallback = params.detailFallback !== undefined ? params.detailFallback : params.message;
        params.message = t(params.detailKey, params.detailParams || null, detailFallback);
      }
      const fallback =
        desc.fallback !== undefined
          ? desc.fallback
          : desc.error !== undefined
            ? desc.error
            : desc.message;
      if (key) {
        return t(key, params, fallback);
      }
      if (desc.err) {
        return formatErrorDetail(desc.err);
      }
      if (fallback !== undefined && fallback !== null) {
        return String(fallback);
      }
      return "";
    }
    return String(desc);
  }

  function renderErrorBanner() {
    if (!dom.alertBanner) return;
    if (!state.error) {
      dom.alertBanner.textContent = "";
      dom.alertBanner.classList.add("hidden");
      return;
    }
    dom.alertBanner.textContent = renderMessage(state.error);
    dom.alertBanner.classList.remove("hidden");
  }

  function showError(key, params, err, fallback) {
    if (!key) {
      state.error = null;
      renderErrorBanner();
      return;
    }
    if (typeof key === "object") {
      state.error = {
        key: key.key || key.errorKey || "",
        params: key.params || key.errorParams || null,
        err: key.err || null,
        fallback:
          key.fallback !== undefined
            ? key.fallback
            : key.error !== undefined
              ? key.error
              : key.message,
      };
      renderErrorBanner();
      return;
    }
    state.error = {
      key: key,
      params: params || null,
      err: err || null,
      fallback: fallback,
    };
    renderErrorBanner();
  }

  function clearError() {
    showError(null);
  }

  function normalizeToastKind(kind) {
    if (kind === "ok" || kind === "success") return "ok";
    if (kind === "warn" || kind === "warning") return "warn";
    if (kind === "err" || kind === "error") return "err";
    return "info";
  }

  function renderActiveToasts() {
    for (const entry of activeToasts) {
      entry.msgSpan.textContent = renderMessage(entry.desc);
      entry.closeBtn.textContent = t("common.close", null, "Close");
    }
  }

  function showToast(key, params, kind, fallback) {
    if (!dom.toastContainer) return;
    let desc;
    let rawKind = kind;
    if (key && typeof key === "object") {
      desc = {
        key: key.key || key.errorKey || "",
        params: key.params || key.errorParams || null,
        err: key.err || null,
        fallback:
          key.fallback !== undefined
            ? key.fallback
            : key.error !== undefined
              ? key.error
              : key.message,
      };
      if (typeof params === "string" && rawKind === undefined) {
        rawKind = params;
      }
    } else {
      desc = {
        key: key || "",
        params: params || null,
        err: null,
        fallback: fallback,
      };
    }

    const normKind = normalizeToastKind(rawKind);
    const message = renderMessage(desc);
    if (!message) return;

    while (activeToasts.size >= MAX_TOASTS) {
      const oldest = activeToasts.values().next().value;
      if (oldest && typeof oldest.dismiss === "function") {
        oldest.dismiss();
      } else {
        break;
      }
    }
    while (dom.toastContainer.children.length >= MAX_TOASTS) {
      dom.toastContainer.removeChild(dom.toastContainer.firstChild);
    }

    const toastEl = document.createElement("div");
    toastEl.className = "toast toast-" + normKind;
    toastEl.setAttribute("role", normKind === "err" ? "alert" : "status");

    const msgSpan = document.createElement("span");
    msgSpan.className = "toast-message";
    msgSpan.textContent = message;

    const closeBtn = document.createElement("button");
    closeBtn.type = "button";
    closeBtn.className = "btn btn-ghost btn-xs toast-close";
    closeBtn.textContent = t("common.close", null, "Close");

    let dismissed = false;
    const entry = {
      el: toastEl,
      msgSpan: msgSpan,
      closeBtn: closeBtn,
      desc: desc,
      dismiss: null,
      timerId: null,
    };
    const dismiss = () => {
      if (dismissed) return;
      dismissed = true;
      if (entry.timerId !== null) {
        clearTimeout(entry.timerId);
        entry.timerId = null;
      }
      activeToasts.delete(entry);
      if (toastEl.parentNode) {
        toastEl.parentNode.removeChild(toastEl);
      }
    };
    entry.dismiss = dismiss;
    closeBtn.addEventListener("click", dismiss);

    toastEl.append(msgSpan, closeBtn);
    dom.toastContainer.appendChild(toastEl);
    activeToasts.add(entry);

    const durationMs = normKind === "err" ? 6000 : 4000;
    entry.timerId = setTimeout(dismiss, durationMs);
  }

  function getFocusableElements(container) {
    if (!container || typeof container.querySelectorAll !== "function") return [];
    const nodes = Array.from(container.querySelectorAll(FOCUSABLE_SELECTOR));
    return nodes.filter((node) => {
      if (!node || typeof node.focus !== "function") return false;
      if (node.closest && node.closest(".hidden, [hidden], [aria-hidden='true']")) return false;
      if (typeof window !== "undefined" && typeof window.getComputedStyle === "function") {
        const cs = window.getComputedStyle(node);
        if (cs && (cs.display === "none" || cs.visibility === "hidden")) return false;
      }
      return true;
    });
  }

  function trapFocus(container) {
    if (!container || typeof container.querySelectorAll !== "function") {
      return () => {};
    }
    const prevFocus = document.activeElement;
    const trapEntry = { container: container };
    focusTrapStack.push(trapEntry);

    const onKeyDown = (evt) => {
      if (evt.key !== "Tab") return;
      if (focusTrapStack.length === 0 || focusTrapStack[focusTrapStack.length - 1] !== trapEntry) {
        return;
      }
      if (!container.isConnected) return;
      const focusables = getFocusableElements(container);
      if (focusables.length === 0) {
        evt.preventDefault();
        if (typeof container.focus === "function") {
          if (!container.hasAttribute("tabindex")) {
            container.setAttribute("tabindex", "-1");
          }
          container.focus();
        }
        return;
      }
      const first = focusables[0];
      const last = focusables[focusables.length - 1];
      const active = document.activeElement;
      if (evt.shiftKey) {
        if (!container.contains(active) || active === first) {
          evt.preventDefault();
          last.focus();
        }
      } else {
        if (!container.contains(active) || active === last) {
          evt.preventDefault();
          first.focus();
        }
      }
    };

    document.addEventListener("keydown", onKeyDown);
    let released = false;

    return function releaseFocusTrap(opts) {
      if (released) return;
      released = true;
      document.removeEventListener("keydown", onKeyDown);
      const idx = focusTrapStack.lastIndexOf(trapEntry);
      if (idx !== -1) {
        focusTrapStack.splice(idx, 1);
      }
      const shouldRestore = !opts || opts.restoreFocus !== false;
      if (shouldRestore && prevFocus && prevFocus.isConnected && typeof prevFocus.focus === "function") {
        try {
          prevFocus.focus();
        } catch (_) {
        }
      }
    };
  }

  function closeActiveConfirm(result) {
    if (!activeConfirm) return;
    const current = activeConfirm;
    activeConfirm = null;
    document.removeEventListener("keydown", current.onKeyDown);
    if (typeof current.releaseTrap === "function") {
      current.releaseTrap({ restoreFocus: false });
      current.releaseTrap = null;
    }
    if (dom.confirmMount) {
      dom.confirmMount.replaceChildren();
    }
    if (current.prevFocus && current.prevFocus.isConnected && typeof current.prevFocus.focus === "function") {
      try {
        current.prevFocus.focus();
      } catch (_) {
      }
    }
    const checked = Boolean(current.checkboxEl && current.checkboxEl.checked);
    const hasCheckbox = Boolean(current.opts && current.opts.checkbox);
    if (hasCheckbox) {
      current.resolve({ confirmed: Boolean(result), checked: Boolean(result) && checked });
    } else {
      current.resolve(Boolean(result));
    }
  }

  function renderActiveConfirm() {
    if (!activeConfirm || !dom.confirmMount) return;
    if (typeof activeConfirm.releaseTrap === "function") {
      activeConfirm.releaseTrap({ restoreFocus: false });
      activeConfirm.releaseTrap = null;
    }
    const opts = activeConfirm.opts;
    const prevChecked = activeConfirm.checkboxEl
      ? Boolean(activeConfirm.checkboxEl.checked)
      : Boolean(opts.checkbox && opts.checkbox.defaultChecked);
    activeConfirm.checkboxEl = null;
    const titleText = opts.titleKey
      ? t(opts.titleKey, opts.titleParams || null, opts.titleFallback || t("confirm.defaultTitle", null, "Confirm Action"))
      : t("confirm.defaultTitle", null, "Confirm Action");
    const msgText = opts.messageKey
      ? t(opts.messageKey, opts.messageParams || null, opts.messageFallback || t("confirm.defaultMessage", null, "Are you sure you want to continue?"))
      : t("confirm.defaultMessage", null, "Are you sure you want to continue?");
    const confirmText = opts.confirmKey
      ? t(opts.confirmKey, null, opts.confirmFallback || t("confirm.confirm", null, "Confirm"))
      : t("confirm.confirm", null, "Confirm");
    const cancelText = opts.cancelKey
      ? t(opts.cancelKey, null, opts.cancelFallback || t("confirm.cancel", null, "Cancel"))
      : t("confirm.cancel", null, "Cancel");

    const backdrop = document.createElement("div");
    backdrop.className = "modal-backdrop";
    backdrop.addEventListener("click", (evt) => {
      if (evt.target === backdrop) {
        closeActiveConfirm(false);
      }
    });

    const dialog = document.createElement("div");
    dialog.className = "modal-dialog";
    dialog.setAttribute("role", "dialog");
    dialog.setAttribute("aria-modal", "true");
    dialog.setAttribute("aria-labelledby", "confirm-modal-title");

    const header = document.createElement("div");
    header.className = "modal-header";
    const titleEl = document.createElement("h3");
    titleEl.id = "confirm-modal-title";
    titleEl.className = "modal-title";
    titleEl.textContent = titleText;
    const xBtn = document.createElement("button");
    xBtn.type = "button";
    xBtn.className = "btn btn-ghost btn-sm";
    xBtn.textContent = t("common.close", null, "Close");
    xBtn.addEventListener("click", () => closeActiveConfirm(false));
    header.append(titleEl, xBtn);

    const body = document.createElement("div");
    body.className = "modal-body";
    if (opts.checkbox && opts.checkbox.labelKey) {
      const msgEl = document.createElement("div");
      msgEl.textContent = msgText;
      const checkLabel = document.createElement("label");
      checkLabel.className = "checkbox-label modal-checkbox";
      const checkInput = document.createElement("input");
      checkInput.type = "checkbox";
      checkInput.checked = prevChecked;
      const checkText = document.createElement("span");
      checkText.textContent = t(
        opts.checkbox.labelKey,
        null,
        opts.checkbox.labelFallback || opts.checkbox.labelKey
      );
      checkLabel.append(checkInput, checkText);
      body.append(msgEl, checkLabel);
      activeConfirm.checkboxEl = checkInput;
    } else {
      body.textContent = msgText;
    }

    const footer = document.createElement("div");
    footer.className = "modal-footer";
    const cancelBtn = document.createElement("button");
    cancelBtn.type = "button";
    cancelBtn.className = "btn btn-secondary";
    cancelBtn.textContent = cancelText;
    cancelBtn.addEventListener("click", () => closeActiveConfirm(false));

    const confirmBtn = document.createElement("button");
    confirmBtn.type = "button";
    confirmBtn.className = opts.danger ? "btn btn-danger-solid" : "btn btn-primary";
    confirmBtn.textContent = confirmText;
    confirmBtn.addEventListener("click", () => closeActiveConfirm(true));

    footer.append(cancelBtn, confirmBtn);
    dialog.append(header, body, footer);
    backdrop.appendChild(dialog);
    dom.confirmMount.replaceChildren(backdrop);

    activeConfirm.releaseTrap = trapFocus(dialog);

    if (opts.danger) {
      cancelBtn.focus();
    } else {
      confirmBtn.focus();
    }
  }

  function confirmDialog(opts) {
    if (!dom.confirmMount) {
      return Promise.resolve(opts && opts.checkbox ? { confirmed: false, checked: false } : false);
    }
    if (activeConfirm) {
      closeActiveConfirm(false);
    }
    return new Promise((resolve) => {
      const onKeyDown = (evt) => {
        if (evt.key === "Escape") {
          evt.preventDefault();
          closeActiveConfirm(false);
        }
      };
      activeConfirm = {
        opts: opts || {},
        resolve: resolve,
        onKeyDown: onKeyDown,
        prevFocus: document.activeElement,
        releaseTrap: null,
        checkboxEl: null,
      };
      document.addEventListener("keydown", onKeyDown);
      renderActiveConfirm();
    });
  }

  function renderThemeButton() {
    if (!dom.btnTheme) return;
    const modeLabel = t("theme." + state.theme, null, state.theme);
    dom.btnTheme.textContent = t("topbar.theme", { mode: modeLabel }, "Theme: " + modeLabel);
  }

  function applyTheme(theme, persist) {
    if (theme === "dark" || theme === "light") {
      document.documentElement.setAttribute("data-theme", theme);
      state.theme = theme;
      if (persist !== false) {
        safeStorageSet(localStorage, THEME_KEY, theme);
      }
    } else {
      document.documentElement.removeAttribute("data-theme");
      state.theme = "auto";
      if (persist !== false) {
        safeStorageRemove(localStorage, THEME_KEY);
      }
    }
    renderThemeButton();
  }

  function cycleTheme() {
    const next = state.theme === "auto" ? "dark" : state.theme === "dark" ? "light" : "auto";
    applyTheme(next, true);
  }

  function renderPollButton() {
    if (!dom.btnPoll) return;
    dom.btnPoll.textContent = state.polling
      ? t("topbar.liveOn", null, "Live: ON")
      : t("topbar.liveOff", null, "Live: OFF");
    dom.btnPoll.setAttribute("aria-pressed", String(state.polling));
  }

  function computeTransportMode() {
    if (!state.polling || state.daemonShuttingDown) return "paused";
    if (state.sseState === "open") return "sse";
    if (state.wsState === "authed") return "ws";
    return "poll";
  }

  function renderTransportPill() {
    state.transport = computeTransportMode();
    if (!dom.transportPill) return;
    const mode = state.transport;
    const fallbackMap = {
      sse: "SSE",
      ws: "WS",
      poll: "Poll",
      paused: "Paused",
    };
    const label = t("transport." + mode, null, fallbackMap[mode] || mode);
    dom.transportPill.textContent = label;
    dom.transportPill.title = t("transport.title", { mode: label }, "Live transport: " + label);
    let cls = "badge transport-pill ";
    if (mode === "sse" || mode === "ws") cls += "badge-ok";
    else if (mode === "poll") cls += "badge-active";
    else cls += "badge-muted";
    dom.transportPill.className = cls;
  }

  function renderConnectionBadge() {
    if (!dom.versionBadge) return;
    if (state.connectionState === "connected") {
      const verText = state.version || t("common.unknown", null, "unknown");
      dom.versionBadge.textContent = t("status.version", { version: verText }, "v" + verText);
      dom.versionBadge.className = "badge badge-ok";
    } else if (state.connectionState === "disconnected") {
      dom.versionBadge.textContent = t("status.disconnected", null, "Disconnected");
      dom.versionBadge.className = "badge badge-err";
    } else {
      dom.versionBadge.textContent = t("status.connecting", null, "Connecting...");
      dom.versionBadge.className = "badge badge-muted";
    }
  }

  function renderStatsBar() {
    if (dom.statDlSpeed) dom.statDlSpeed.textContent = formatSpeed(state.globalStat.downloadSpeed);
    if (dom.statUlSpeed) dom.statUlSpeed.textContent = formatSpeed(state.globalStat.uploadSpeed);
    if (dom.statActive) dom.statActive.textContent = String(state.globalStat.numActive || 0);
    if (dom.statWaiting) dom.statWaiting.textContent = String(state.globalStat.numWaiting || 0);
    if (dom.statStopped) dom.statStopped.textContent = String(state.globalStat.numStopped || 0);
    if (dom.statConnections) dom.statConnections.textContent = String(state.globalStat.activeConnections || 0);
  }

  function renderFooter() {
    if (dom.rpcEndpointLabel) {
      dom.rpcEndpointLabel.textContent = t("footer.rpcEndpoint", { endpoint: RPC_URL }, "RPC: " + RPC_URL);
    }
    if (dom.featuresLabel) {
      if (state.features.length > 0) {
        const joined = state.features.join(", ");
        dom.featuresLabel.textContent = t("footer.features", { features: joined }, "Features: " + joined);
      } else {
        dom.featuresLabel.textContent = "";
      }
    }
    if (dom.lastUpdated) {
      if (state.lastUpdatedAt) {
        const formatted = i18n ? i18n.formatTime(state.lastUpdatedAt) : state.lastUpdatedAt.toLocaleTimeString();
        dom.lastUpdated.textContent = t("footer.updatedAt", { time: formatted }, "Updated " + formatted);
      } else {
        dom.lastUpdated.textContent = t("footer.neverUpdated", null, "Never updated");
      }
    }
  }

  function populateLocaleSelector() {
    if (!dom.localeSelect || !i18n) return;
    const available = i18n.getAvailableLocales();
    if (available.length > 0) {
      const frag = document.createDocumentFragment();
      for (const loc of available) {
        const opt = document.createElement("option");
        opt.value = loc.code;
        opt.textContent = loc.nativeName;
        frag.appendChild(opt);
      }
      dom.localeSelect.replaceChildren(frag);
    }
    syncLocaleSelector();
  }

  function syncLocaleSelector() {
    if (!dom.localeSelect || !i18n) return;
    const active = i18n.getLocale();
    if (active && dom.localeSelect.value !== active) {
      dom.localeSelect.value = active;
    }
  }

  function invokeModuleHookSafe(mod, methodName, ...args) {
    if (!mod || typeof mod[methodName] !== "function") return;
    try {
      mod[methodName](...args);
    } catch (_) {
    }
  }

  function safeDecodeURIComponent(raw) {
    try {
      return decodeURIComponent(raw);
    } catch (_) {
      return raw;
    }
  }

  function renderDynamicUI() {
    syncLocaleSelector();
    renderThemeButton();
    renderPollButton();
    renderTransportPill();
    renderConnectionBadge();
    renderStatsBar();
    renderFooter();
    renderErrorBanner();
    renderActiveToasts();
    if (activeConfirm) {
      renderActiveConfirm();
    }
    for (const mod of registeredModules.values()) {
      invokeModuleHookSafe(mod, "onLocaleChange", api);
    }
  }

  function notifyStateUpdated() {
    renderTransportPill();
    renderConnectionBadge();
    renderStatsBar();
    renderFooter();
    for (const mod of registeredModules.values()) {
      invokeModuleHookSafe(mod, "onStateChange", state, api);
    }
    busEmit("state:updated", state);
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(str).length;
    }
    return str.length;
  }

  function isUnauthorizedError(err) {
    if (!err || typeof err !== "object") return false;
    return err.rpcCode === 1 || err.code === 1 || err.status === 401 || err.code === "unauthorized";
  }

  // Check data.error before !resp.ok: aria2 returns HTTP 400 on JSON-RPC errors (enforced by webui_test.go).
  async function rpcCall(method, params) {
    const callParams = Array.isArray(params) ? params.slice() : [];
    if (state.secret && method.startsWith("aria2.")) {
      callParams.unshift("token:" + state.secret);
    }
    const payload = {
      jsonrpc: "2.0",
      id: "ag-" + String(reqId++),
      method: method,
      params: callParams,
    };
    const bodyStr = JSON.stringify(payload);
    const bodyBytes = utf8ByteLength(bodyStr);
    if (bodyBytes > MAX_RPC_BODY_BYTES) {
      throw makeLocalizedError(
        "error.rpcBodyTooLarge",
        { size: formatBytes(bodyBytes), max: formatBytes(MAX_RPC_BODY_BYTES) },
        "Request payload (" + formatBytes(bodyBytes) + ") exceeds the " + formatBytes(MAX_RPC_BODY_BYTES) + " maximum limit."
      );
    }
    const resp = await fetch(RPC_URL, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: bodyStr,
    });
    let data = null;
    try {
      data = await resp.json();
    } catch (_) {
      if (!resp.ok) {
        const httpErr = makeLocalizedError("error.rpcHttp", { status: resp.status }, "RPC HTTP " + resp.status);
        httpErr.status = resp.status;
        throw httpErr;
      }
      throw makeLocalizedError("error.invalidJsonRpc", null, "Invalid JSON-RPC response");
    }
    if (data && data.error) {
      const hasCode = data.error.code !== undefined;
      if (data.error.message) {
        const code = hasCode ? " [" + data.error.code + "]" : "";
        const err = new Error(data.error.message + code);
        err.code = data.error.code;
        err.rpcCode = data.error.code;
        err.status = resp.status;
        throw err;
      }
      if (hasCode) {
        const err = makeLocalizedError("error.rpcGenericWithCode", { code: data.error.code }, "RPC error [" + data.error.code + "]");
        err.code = data.error.code;
        err.rpcCode = data.error.code;
        err.status = resp.status;
        throw err;
      }
      const err = makeLocalizedError("error.rpcGeneric", null, "RPC error");
      err.status = resp.status;
      throw err;
    }
    if (!resp.ok) {
      const httpErr = makeLocalizedError("error.rpcHttp", { status: resp.status }, "RPC HTTP " + resp.status);
      httpErr.status = resp.status;
      throw httpErr;
    }
    return data ? data.result : null;
  }

  async function rpcMulticall(calls) {
    if (!Array.isArray(calls) || calls.length === 0) {
      return [];
    }
    const normalized = calls.map((entry) => ({
      methodName: entry.methodName || entry.method || "",
      params: Array.isArray(entry.params) ? entry.params.slice() : [],
    }));
    const combined = [];
    for (let i = 0; i < normalized.length; i += MAX_MULTICALL_CHUNK) {
      const chunk = normalized.slice(i, i + MAX_MULTICALL_CHUNK);
      const outerParams = state.secret ? ["token:" + state.secret, chunk] : [chunk];
      const res = await rpcCall("system.multicall", outerParams);
      if (Array.isArray(res)) {
        for (const item of res) {
          combined.push(item);
        }
      }
    }
    return combined;
  }

  function buildApiHeaders(extraHeaders) {
    const hdrs = new Headers(extraHeaders || undefined);
    if (state.secret && !hdrs.has("Authorization") && !hdrs.has("X-Kakera-Token")) {
      hdrs.set("Authorization", "Bearer " + state.secret);
    }
    return hdrs;
  }

  function isPlainBodyObject(body) {
    if (!body || typeof body !== "object") return false;
    if (typeof FormData === "function" && body instanceof FormData) return false;
    if (typeof Blob === "function" && body instanceof Blob) return false;
    if (typeof URLSearchParams === "function" && body instanceof URLSearchParams) return false;
    if (body instanceof ArrayBuffer || ArrayBuffer.isView(body)) return false;
    return true;
  }

  async function apiFetch(path, init) {
    const reqInit = Object.assign({}, init || {});
    const hdrs = buildApiHeaders(reqInit.headers);
    if (isPlainBodyObject(reqInit.body)) {
      if (!hdrs.has("Content-Type")) {
        hdrs.set("Content-Type", "application/json");
      }
      reqInit.body = JSON.stringify(reqInit.body);
    }
    reqInit.headers = hdrs;
    const resp = await fetch(path, reqInit);
    if (resp.status === 204) {
      return null;
    }
    const ct = (resp.headers.get("content-type") || "").toLowerCase();
    let data = null;
    if (ct.includes("application/json")) {
      try {
        data = await resp.json();
      } catch (_) {
        if (resp.ok) {
          throw makeLocalizedError("error.invalidJson", null, "Invalid JSON response");
        }
      }
    }
    if (!resp.ok) {
      let err;
      if (data && data.message) {
        err = new Error(String(data.message));
      } else {
        err = makeLocalizedError("error.apiHttp", { status: resp.status }, "API HTTP " + resp.status);
      }
      err.status = resp.status;
      err.code = data && data.code ? String(data.code) : "";
      err.data = data;
      throw err;
    }
    if (!ct.includes("application/json")) {
      const err = makeLocalizedError("error.invalidJson", null, "Invalid JSON response");
      err.status = resp.status;
      throw err;
    }
    return data;
  }

  async function apiFetchText(path, init) {
    const reqInit = Object.assign({}, init || {});
    reqInit.headers = buildApiHeaders(reqInit.headers);
    const resp = await fetch(path, reqInit);
    const text = await resp.text();
    if (!resp.ok) {
      const err = makeLocalizedError("error.apiHttp", { status: resp.status }, "API HTTP " + resp.status);
      err.status = resp.status;
      err.body = text;
      throw err;
    }
    return text;
  }

  function resetCapabilities() {
    state.capabilities.apiV2 = false;
    state.capabilities.v2Version = "";
    state.capabilities.v2Protocols = [];
    state.capabilities.v2Features = [];
    state.capabilities.hasSSE = false;
    state.capabilities.hasHotswap = false;
    state.capabilities.hasProxyRules = false;
    state.capabilities.hasMetrics = false;
    state.capabilities.hasRuntimeConfig = false;
    state.capabilities.hasConfigReload = false;
    state.capabilities.hasCategories = false;
    state.capabilities.hasTags = false;
    state.capabilities.hasMetalink = false;
    state.capabilities.hasHTTPCookies = false;
    state.capabilities.hasHLSLive = false;
  }

  function clearV2FeatureFlags() {
    state.capabilities.v2Version = "";
    state.capabilities.v2Protocols = [];
    state.capabilities.v2Features = [];
    state.capabilities.hasSSE = false;
    state.capabilities.hasHotswap = false;
    state.capabilities.hasProxyRules = false;
    state.capabilities.hasMetrics = false;
    state.capabilities.hasRuntimeConfig = false;
    state.capabilities.hasConfigReload = false;
    state.capabilities.hasCategories = false;
    state.capabilities.hasTags = false;
    state.capabilities.hasMetalink = false;
    state.capabilities.hasHTTPCookies = false;
    state.capabilities.hasHLSLive = false;
  }

  function clearSessionData() {
    state.versionLoaded = false;
    state.version = "";
    state.features = [];
    state.globalStat.downloadSpeed = 0;
    state.globalStat.uploadSpeed = 0;
    state.globalStat.numActive = 0;
    state.globalStat.numWaiting = 0;
    state.globalStat.numStopped = 0;
    state.globalStat.numStoppedTotal = 0;
    state.globalStat.activeConnections = 0;
    state.globalStat.stateCounts = null;
    state.tasks.active = [];
    state.tasks.waiting = [];
    state.tasks.stopped = [];
    state.tasks.v2MetaByGid = {};
    state.lastUpdatedAt = null;
  }

  async function probeApiV2(expectedEpoch) {
    const epoch = typeof expectedEpoch === "number" ? expectedEpoch : sessionEpoch;
    try {
      const healthResp = await fetch("/api/v2/health", { cache: "no-cache" });
      if (epoch !== sessionEpoch) return false;
      const ct = (healthResp.headers.get("content-type") || "").toLowerCase();
      if (!healthResp.ok || !ct.includes("application/json")) {
        resetCapabilities();
        state.sseState = "unsupported";
        apiV2ProbedEpoch = epoch;
        return false;
      }
      const health = await healthResp.json();
      if (epoch !== sessionEpoch) return false;
      if (!health || health.status !== "ok") {
        resetCapabilities();
        state.sseState = "unsupported";
        apiV2ProbedEpoch = epoch;
        return false;
      }
      state.capabilities.apiV2 = true;
      try {
        const ver = await apiFetch("/api/v2/version", { cache: "no-cache" });
        if (epoch !== sessionEpoch) return false;
        const v2Features = ver && Array.isArray(ver.features) ? ver.features.slice() : [];
        const v2Protocols = ver && Array.isArray(ver.protocols) ? ver.protocols.slice() : [];
        state.capabilities.v2Version = ver && ver.version ? String(ver.version) : "";
        state.capabilities.v2Protocols = v2Protocols;
        state.capabilities.v2Features = v2Features;
        state.capabilities.hasSSE = v2Features.includes("sse");
        state.capabilities.hasHotswap = v2Features.includes("hotswap");
        state.capabilities.hasProxyRules = v2Features.includes("proxy-rules");
        state.capabilities.hasMetrics = v2Features.includes("metrics");
        state.capabilities.hasRuntimeConfig = v2Features.includes("runtime-config");
        state.capabilities.hasConfigReload = v2Features.includes("config-reload");
        state.capabilities.hasCategories = v2Features.includes("categories");
        state.capabilities.hasTags = v2Features.includes("tags");
        state.capabilities.hasMetalink = v2Features.includes("metalink");
        state.capabilities.hasHTTPCookies = v2Features.includes("http-cookies");
        state.capabilities.hasHLSLive = v2Features.includes("hls-live");
        sseAuthBlocked = false;
      } catch (err) {
        if (epoch !== sessionEpoch) return false;
        if (err && err.status === 401) {
          sseAuthBlocked = true;
        }
        clearV2FeatureFlags();
      }
      apiV2ProbedEpoch = epoch;
      return true;
    } catch (_) {
      if (epoch !== sessionEpoch) return false;
      resetCapabilities();
      state.sseState = "unsupported";
      apiV2ProbedEpoch = epoch;
      return false;
    }
  }

  function reconcileSSETransport() {
    const wantSSE =
      state.polling &&
      !unloading &&
      !secretRotating &&
      !state.daemonShuttingDown &&
      state.capabilities.apiV2 &&
      state.capabilities.hasSSE &&
      !sseAuthBlocked;
    if (wantSSE) {
      if (!sseController) {
        connectSSE();
      }
    } else if (sseController || sseReconnectTimer !== null) {
      disconnectSSE();
    }
  }

  async function refreshCapabilities() {
    const epoch = sessionEpoch;
    if (unloading || secretRotating) return false;
    try {
      await probeApiV2(epoch);
    } catch (_) {
    }
    if (epoch !== sessionEpoch || unloading || secretRotating) return false;
    try {
      await refreshVersion(epoch);
    } catch (_) {
    }
    if (epoch !== sessionEpoch || unloading || secretRotating) return false;
    reconcileSSETransport();
    notifyStateUpdated();
    return true;
  }

  function clearSyncDebounceTimer() {
    if (syncDebounceTimer !== null) {
      clearTimeout(syncDebounceTimer);
      syncDebounceTimer = null;
    }
  }

  function scheduleDebouncedSync() {
    if (unloading || secretRotating || !state.polling || state.daemonShuttingDown) return;
    if (syncDebounceTimer !== null) return;
    const scheduledEpoch = sessionEpoch;
    syncDebounceTimer = setTimeout(() => {
      syncDebounceTimer = null;
      if (!unloading && !secretRotating && state.polling && !state.daemonShuttingDown && scheduledEpoch === sessionEpoch) {
        refreshAll(scheduledEpoch);
      }
    }, SYNC_DEBOUNCE_MS);
  }

  function clearWSReconnectTimer() {
    if (wsReconnectTimer !== null) {
      clearTimeout(wsReconnectTimer);
      wsReconnectTimer = null;
    }
  }

  function disconnectWS() {
    clearWSReconnectTimer();
    if (wsConn) {
      const sock = wsConn;
      wsConn = null;
      sock.onopen = null;
      sock.onmessage = null;
      sock.onerror = null;
      sock.onclose = null;
      try {
        sock.close();
      } catch (_) {
      }
    }
    state.wsState = wsAuthBlocked ? "unauthorized" : "closed";
    renderTransportPill();
  }

  function scheduleWSReconnect() {
    if (unloading || secretRotating || state.daemonShuttingDown || !state.polling || wsAuthBlocked || wsReconnectTimer !== null) return;
    const scheduledEpoch = sessionEpoch;
    const delay = wsBackoffMs;
    wsBackoffMs = Math.min(BACKOFF_MAX_MS, wsBackoffMs * 2);
    wsReconnectTimer = setTimeout(() => {
      wsReconnectTimer = null;
      if (!unloading && !secretRotating && !state.daemonShuttingDown && state.polling && !wsAuthBlocked && scheduledEpoch === sessionEpoch) {
        connectWS();
      }
    }, delay);
  }

  function connectWS() {
    if (unloading || secretRotating || state.daemonShuttingDown || !state.polling || wsAuthBlocked || typeof WebSocket !== "function") return;
    if (wsConn && (wsConn.readyState === WebSocket.OPEN || wsConn.readyState === WebSocket.CONNECTING)) {
      return;
    }
    clearWSReconnectTimer();
    const connEpoch = sessionEpoch;
    const proto = location.protocol === "https:" ? "wss://" : "ws://";
    const url = proto + location.host + RPC_URL;
    let sock;
    try {
      sock = new WebSocket(url);
    } catch (_) {
      state.wsState = "closed";
      renderTransportPill();
      scheduleWSReconnect();
      return;
    }
    wsConn = sock;
    state.wsState = "connecting";
    renderTransportPill();

    sock.onopen = () => {
      if (wsConn !== sock || connEpoch !== sessionEpoch) return;
      wsBackoffMs = BACKOFF_BASE_MS;
      state.wsState = "open";
      wsAuthReqId = "ws-auth-" + String(reqId++);
      const params = state.secret ? ["token:" + state.secret] : [];
      try {
        sock.send(
          JSON.stringify({
            jsonrpc: "2.0",
            id: wsAuthReqId,
            method: RPC_METHODS.getVersion,
            params: params,
          })
        );
      } catch (_) {
      }
      renderTransportPill();
    };

    sock.onmessage = (evt) => {
      if (wsConn !== sock || connEpoch !== sessionEpoch) return;
      let msg;
      try {
        msg = JSON.parse(String(evt.data || ""));
      } catch (_) {
        return;
      }
      if (!msg || typeof msg !== "object") return;
      if (msg.id && msg.id === wsAuthReqId) {
        if (!msg.error) {
          state.wsState = "authed";
          renderTransportPill();
          busEmit("state:updated", state);
        } else {
          wsAuthBlocked = true;
          state.wsState = "unauthorized";
          wsConn = null;
          sock.onopen = null;
          sock.onmessage = null;
          sock.onerror = null;
          sock.onclose = null;
          clearWSReconnectTimer();
          try {
            sock.close();
          } catch (_) {
          }
          renderTransportPill();
          busEmit("state:updated", state);
        }
        return;
      }
      if (state.wsState === "authed" && typeof msg.method === "string" && WS_PUSH_METHODS.has(msg.method)) {
        const firstParam = Array.isArray(msg.params) && msg.params.length > 0 ? msg.params[0] : null;
        const gid = firstParam && firstParam.gid ? String(firstParam.gid) : "";
        busEmit("ws:notification", { method: msg.method, gid: gid });
        busEmit("task:changed", { gid: gid, event: msg.method });
        scheduleDebouncedSync();
      }
    };

    sock.onerror = () => {
      // No-op: WebSocket always follows onerror with onclose, where reconnect runs.
    };

    sock.onclose = () => {
      if (wsConn !== sock || connEpoch !== sessionEpoch) return;
      wsConn = null;
      state.wsState = wsAuthBlocked ? "unauthorized" : "closed";
      renderTransportPill();
      busEmit("state:updated", state);
      if (!wsAuthBlocked) {
        scheduleWSReconnect();
      }
    };
  }

  let sseReader = null;

  function cancelResponseBody(resp) {
    if (resp && resp.body && typeof resp.body.cancel === "function") {
      try {
        const p = resp.body.cancel();
        if (p && typeof p.catch === "function") {
          p.catch(() => {});
        }
      } catch (_) {
      }
    }
  }

  function clearSSEReconnectTimer() {
    if (sseReconnectTimer !== null) {
      clearTimeout(sseReconnectTimer);
      sseReconnectTimer = null;
    }
  }

  function disconnectSSE() {
    clearSSEReconnectTimer();
    if (sseReader) {
      const reader = sseReader;
      sseReader = null;
      try {
        const p = reader.cancel();
        if (p && typeof p.catch === "function") {
          p.catch(() => {});
        }
      } catch (_) {
      }
    }
    if (sseController) {
      const ctrl = sseController;
      sseController = null;
      try {
        ctrl.abort();
      } catch (_) {
      }
    }
    if (state.sseState !== "unsupported") {
      state.sseState = "closed";
    }
    renderTransportPill();
    resetPollTimer();
  }

  function scheduleSSEReconnect() {
    if (
      unloading ||
      secretRotating ||
      state.daemonShuttingDown ||
      !state.polling ||
      sseAuthBlocked ||
      !state.capabilities.apiV2 ||
      !state.capabilities.hasSSE
    ) {
      return;
    }
    if (sseReconnectTimer !== null) return;
    const scheduledEpoch = sessionEpoch;
    const delay = sseBackoffMs;
    sseBackoffMs = Math.min(BACKOFF_MAX_MS, sseBackoffMs * 2);
    sseReconnectTimer = setTimeout(() => {
      sseReconnectTimer = null;
      if (
        !unloading &&
        !secretRotating &&
        !state.daemonShuttingDown &&
        state.polling &&
        state.capabilities.hasSSE &&
        !sseAuthBlocked &&
        scheduledEpoch === sessionEpoch
      ) {
        connectSSE();
      }
    }, delay);
  }

  function patchTaskProgressInPlace(gid, prog) {
    if (!gid || !prog) return;
    const lists = [state.tasks.active, state.tasks.waiting];
    for (const list of lists) {
      for (const task of list) {
        if (task && task.gid === gid) {
          if (prog.total_length !== undefined) task.totalLength = String(prog.total_length);
          if (prog.completed_length !== undefined) task.completedLength = String(prog.completed_length);
          if (prog.uploaded_length !== undefined) task.uploadLength = String(prog.uploaded_length);
          if (prog.download_speed !== undefined) task.downloadSpeed = String(prog.download_speed);
          if (prog.upload_speed !== undefined) task.uploadSpeed = String(prog.upload_speed);
          if (prog.connections !== undefined) task.connections = String(prog.connections);
          if (prog.num_seeders !== undefined && isBitTorrentTask(task)) {
            task.numSeeders = String(prog.num_seeders);
          }
          break;
        }
      }
    }
    if (state.tasks.v2MetaByGid && state.tasks.v2MetaByGid[gid]) {
      const meta = state.tasks.v2MetaByGid[gid];
      if (prog.total_length !== undefined) meta.total_length = prog.total_length;
      if (prog.completed_length !== undefined) meta.completed_length = prog.completed_length;
      if (prog.uploaded_length !== undefined) meta.uploaded_length = prog.uploaded_length;
      if (prog.download_speed !== undefined) meta.download_speed = prog.download_speed;
      if (prog.upload_speed !== undefined) meta.upload_speed = prog.upload_speed;
      if (prog.connections !== undefined) meta.connections = prog.connections;
      if (prog.num_seeders !== undefined) meta.num_seeders = prog.num_seeders;
    }
  }

  function handleSSEFrame(eventName, dataStr) {
    if (!dataStr) return;
    let ev;
    try {
      ev = JSON.parse(dataStr);
    } catch (_) {
      return;
    }
    const kind = eventName || (ev && ev.type) || "";
    if (kind === "dropped") {
      scheduleDebouncedSync();
      return;
    }
    if (!ev || typeof ev !== "object") return;

    switch (kind) {
      case "global_stat_updated":
        if (ev.stat) {
          state.globalStat.downloadSpeed = parseNum(ev.stat.download_speed);
          state.globalStat.uploadSpeed = parseNum(ev.stat.upload_speed);
          state.globalStat.numActive = parseNum(ev.stat.num_active);
          state.globalStat.numWaiting = parseNum(ev.stat.num_waiting);
          state.globalStat.numStopped = parseNum(ev.stat.num_stopped);
          state.globalStat.numStoppedTotal = parseNum(ev.stat.num_stopped_total);
          state.lastUpdatedAt = new Date();
          renderStatsBar();
          renderFooter();
          busEmit("state:updated", state);
        }
        break;
      case "task_progress_updated":
        if (ev.gid && ev.progress) {
          patchTaskProgressInPlace(String(ev.gid), ev.progress);
          busEmit("task:progress", { gid: String(ev.gid), progress: ev.progress });
        }
        break;
      case "task_added":
        busEmit("task:changed", {
          gid: String(ev.gid || ""),
          event: "task_added",
          protocol: ev.protocol || "",
        });
        scheduleDebouncedSync();
        break;
      case "task_state_changed": {
        const gid = String(ev.gid || "");
        if (gid && state.tasks.v2MetaByGid[gid] && ev.to) {
          state.tasks.v2MetaByGid[gid].state = String(ev.to);
        }
        busEmit("task:changed", {
          gid: gid,
          event: "task_state_changed",
          from: ev.from || "",
          to: ev.to || "",
          protocol: ev.protocol || "",
        });
        scheduleDebouncedSync();
        break;
      }
      case "task_completed":
        busEmit("task:changed", { gid: String(ev.gid || ""), event: "task_completed" });
        scheduleDebouncedSync();
        break;
      case "task_errored":
        busEmit("task:changed", {
          gid: String(ev.gid || ""),
          event: "task_errored",
          error_code: ev.error_code || 0,
          message: ev.message || "",
        });
        scheduleDebouncedSync();
        break;
      case "task_removed":
        busEmit("task:changed", { gid: String(ev.gid || ""), event: "task_removed" });
        scheduleDebouncedSync();
        break;
      case "global_options_changed":
        busEmit("settings:remote-changed", {
          keys: Array.isArray(ev.keys) ? ev.keys.slice() : [],
        });
        break;
      default:
        break;
    }
  }

  async function readSSEStream(reader, controller, connEpoch) {
    const decoder = new TextDecoder("utf-8");
    let buffer = "";
    let eventName = "";
    let dataLines = [];

    const dispatchBuffered = () => {
      if (dataLines.length > 0) {
        const payload = dataLines.join("\n");
        const name = eventName;
        eventName = "";
        dataLines = [];
        if (sseController === controller && connEpoch === sessionEpoch && !state.daemonShuttingDown) {
          handleSSEFrame(name, payload);
        }
      } else {
        eventName = "";
      }
    };

    sseReader = reader;
    try {
      while (sseController === controller && connEpoch === sessionEpoch && !state.daemonShuttingDown) {
        const chunk = await reader.read();
        if (chunk.done) break;
        if (sseController !== controller || connEpoch !== sessionEpoch || state.daemonShuttingDown) {
          break;
        }
        buffer += decoder.decode(chunk.value, { stream: true });
        let nlIdx = buffer.indexOf("\n");
        while (nlIdx !== -1) {
          let line = buffer.slice(0, nlIdx);
          buffer = buffer.slice(nlIdx + 1);
          if (line.endsWith("\r")) {
            line = line.slice(0, -1);
          }
          if (line === "") {
            dispatchBuffered();
          } else if (line.startsWith(":")) {
          } else if (line.startsWith("event:")) {
            eventName = line.slice(6).trim();
          } else if (line.startsWith("data:")) {
            const val = line.slice(5);
            dataLines.push(val.startsWith(" ") ? val.slice(1) : val);
          }
          nlIdx = buffer.indexOf("\n");
        }
      }
    } finally {
      if (sseReader === reader) {
        sseReader = null;
      }
      try {
        await reader.cancel();
      } catch (_) {
      }
    }
  }

  async function connectSSE() {
    if (
      unloading ||
      secretRotating ||
      state.daemonShuttingDown ||
      !state.polling ||
      sseAuthBlocked ||
      !state.capabilities.apiV2 ||
      !state.capabilities.hasSSE ||
      typeof AbortController !== "function"
    ) {
      return;
    }
    if (sseController) return;
    clearSSEReconnectTimer();

    const connEpoch = sessionEpoch;
    const controller = new AbortController();
    sseController = controller;
    state.sseState = "connecting";
    renderTransportPill();

    try {
      const hdrs = buildApiHeaders({ Accept: "text/event-stream" });
      const resp = await fetch("/api/v2/events", {
        method: "GET",
        headers: hdrs,
        signal: controller.signal,
        cache: "no-store",
      });
      if (sseController !== controller || connEpoch !== sessionEpoch) {
        cancelResponseBody(resp);
        return;
      }

      if (resp.status === 401) {
        cancelResponseBody(resp);
        sseAuthBlocked = true;
        sseController = null;
        state.sseState = "closed";
        renderTransportPill();
        resetPollTimer();
        busEmit("state:updated", state);
        return;
      }

      const ct = (resp.headers.get("content-type") || "").toLowerCase();
      if (!resp.ok || !ct.includes("text/event-stream") || !resp.body || typeof resp.body.getReader !== "function") {
        cancelResponseBody(resp);
        sseController = null;
        state.sseState = "closed";
        renderTransportPill();
        resetPollTimer();
        scheduleSSEReconnect();
        return;
      }

      sseBackoffMs = BACKOFF_BASE_MS;
      state.sseState = "open";
      renderTransportPill();
      resetPollTimer();
      busEmit("state:updated", state);

      await readSSEStream(resp.body.getReader(), controller, connEpoch);
    } catch (_) {
    }

    if (sseController === controller && connEpoch === sessionEpoch) {
      sseController = null;
      state.sseState = "closed";
      renderTransportPill();
      resetPollTimer();
      busEmit("state:updated", state);
      scheduleSSEReconnect();
    }
  }

  function resetPollTimer() {
    if (pollTimerId !== null) {
      clearInterval(pollTimerId);
      pollTimerId = null;
    }
    if (state.polling && !unloading && !secretRotating && !state.daemonShuttingDown) {
      const intervalMs = state.sseState === "open" ? POLL_SSE_RECONCILE_MS : POLL_NORMAL_MS;
      pollTimerId = setInterval(() => {
        if (!document.hidden && !secretRotating && !state.daemonShuttingDown) {
          refreshAll(sessionEpoch);
        }
      }, intervalMs);
    }
    renderPollButton();
    renderTransportPill();
  }

  function startTransports() {
    if (!state.polling || unloading || secretRotating || state.daemonShuttingDown) return;
    if (!wsAuthBlocked) {
      connectWS();
    }
    if (state.capabilities.apiV2 && state.capabilities.hasSSE && !sseAuthBlocked) {
      connectSSE();
    }
    resetPollTimer();
  }

  function stopTransports() {
    clearSyncDebounceTimer();
    disconnectWS();
    disconnectSSE();
    resetPollTimer();
  }

  function reconnectTransports() {
    stopTransports();
    wsBackoffMs = BACKOFF_BASE_MS;
    sseBackoffMs = BACKOFF_BASE_MS;
    if (state.polling && !secretRotating && !state.daemonShuttingDown) {
      startTransports();
    }
  }

  function beginSecretRotation() {
    sessionEpoch++;
    secretRotating = true;
    refreshQueued = false;
    stopTransports();
  }

  async function applySessionSecret(nextSecret, opts) {
    const value = nextSecret === undefined || nextSecret === null ? "" : String(nextSecret);
    const skipReconnect = Boolean(opts && opts.skipReconnect);
    sessionEpoch++;
    secretRotating = true;
    refreshQueued = false;
    stopTransports();

    state.secret = value;
    if (value) {
      safeStorageSet(sessionStorage, SECRET_KEY, value);
    } else {
      safeStorageRemove(sessionStorage, SECRET_KEY);
    }
    if (dom.secretInput) {
      dom.secretInput.value = value;
    }

    wsAuthBlocked = false;
    sseAuthBlocked = false;
    wsBackoffMs = BACKOFF_BASE_MS;
    sseBackoffMs = BACKOFF_BASE_MS;
    secretRotating = false;
    const epoch = sessionEpoch;

    if (state.error && state.error.key === "error.rpcConnection") {
      clearError();
    }
    if (skipReconnect || unloading || state.daemonShuttingDown) {
      return epoch === sessionEpoch;
    }
    await refreshCapabilities();
    if (epoch === sessionEpoch && !unloading && !state.daemonShuttingDown) {
      if (state.polling) {
        startTransports();
      }
      await refreshAll(epoch);
    }
    return epoch === sessionEpoch;
  }

  function abortSecretRotation(opts) {
    if (!secretRotating) return;
    const skipReconnect = Boolean(opts && opts.skipReconnect);
    sessionEpoch++;
    secretRotating = false;
    refreshQueued = false;
    if (skipReconnect || unloading || state.daemonShuttingDown) {
      return;
    }
    if (state.polling) {
      startTransports();
    }
    refreshAll(sessionEpoch);
  }

  async function transitionSession(reason) {
    const epoch = ++sessionEpoch;
    secretRotating = false;
    stopTransports();
    wsAuthBlocked = false;
    sseAuthBlocked = false;
    wsBackoffMs = BACKOFF_BASE_MS;
    sseBackoffMs = BACKOFF_BASE_MS;
    state.daemonShuttingDown = false;
    clearSessionData();
    resetCapabilities();
    state.connectionState = "connecting";
    state.wsState = "closed";
    state.sseState = "closed";
    apiV2ProbedEpoch = 0;

    busEmit("session:reset", { epoch: epoch, reason: reason || "auth" });
    notifyStateUpdated();

    await probeApiV2(epoch);
    if (epoch !== sessionEpoch || unloading) return false;

    if (state.polling && !state.daemonShuttingDown) {
      startTransports();
    }
    busEmit("auth:changed", { hasSecret: Boolean(state.secret), epoch: epoch });
    await refreshAll(epoch);
    return epoch === sessionEpoch;
  }

  function markDaemonShuttingDown() {
    state.daemonShuttingDown = true;
    secretRotating = false;
    state.polling = false;
    state.versionLoaded = false;
    state.connectionState = "disconnected";
    apiV2ProbedEpoch = 0;
    stopTransports();
    clearError();
    renderPollButton();
    renderTransportPill();
    renderConnectionBadge();
    notifyStateUpdated();
  }

  async function refreshVersion(epoch) {
    const ver = await rpcCall("aria2.getVersion", []);
    if (epoch !== sessionEpoch || unloading) return false;
    state.version = ver && ver.version ? String(ver.version) : "";
    state.features = ver && Array.isArray(ver.enabledFeatures) ? ver.enabledFeatures.slice() : [];
    state.connectionState = "connected";
    state.versionLoaded = true;
    renderConnectionBadge();
    renderFooter();
    return true;
  }

  async function enrichFromApiV2(epoch) {
    if (!state.capabilities.apiV2 || sseAuthBlocked || epoch !== sessionEpoch) return;
    const taxPromise =
      (state.capabilities.hasCategories || state.capabilities.hasTags) &&
      api.taxonomy &&
      typeof api.taxonomy.refresh === "function"
        ? api.taxonomy.refresh({ force: true })
        : Promise.resolve(null);
    const [statsRes, tasksRes] = await Promise.allSettled([
      apiFetch("/api/v2/stats", { cache: "no-cache" }),
      apiFetch("/api/v2/tasks?offset=0&limit=500", { cache: "no-cache" }),
      taxPromise,
    ]);
    if (epoch !== sessionEpoch || unloading) return;

    if (statsRes.status === "fulfilled" && statsRes.value) {
      const st = statsRes.value;
      if (st.active_connections !== undefined) {
        state.globalStat.activeConnections = parseNum(st.active_connections);
      }
      if (st.counts && typeof st.counts === "object") {
        state.globalStat.stateCounts = Object.assign({}, st.counts);
      }
    }
    if (tasksRes.status === "fulfilled" && tasksRes.value && Array.isArray(tasksRes.value.items)) {
      const map = {};
      for (const item of tasksRes.value.items) {
        if (item && item.gid) {
          map[item.gid] = item;
        }
      }
      state.tasks.v2MetaByGid = map;
    }
  }

  async function executeRefreshAll(epoch) {
    try {
      if (!state.versionLoaded) {
        const ok = await refreshVersion(epoch);
        if (!ok || epoch !== sessionEpoch || unloading) return;
      }
      if (apiV2ProbedEpoch !== epoch) {
        await probeApiV2(epoch);
        if (epoch !== sessionEpoch || unloading) return;
        if (
          state.polling &&
          !state.daemonShuttingDown &&
          state.capabilities.apiV2 &&
          state.capabilities.hasSSE &&
          !sseAuthBlocked &&
          !sseController
        ) {
          connectSSE();
        }
      }

      const [stat, active, waiting, stopped] = await Promise.all([
        rpcCall("aria2.getGlobalStat", []),
        rpcCall("aria2.tellActive", []),
        rpcCall("aria2.tellWaiting", [0, 100]),
        rpcCall("aria2.tellStopped", [-1, 100]),
      ]);
      if (epoch !== sessionEpoch || unloading) return;

      const activeList = Array.isArray(active) ? active : [];
      const waitingList = Array.isArray(waiting) ? waiting : [];
      const stoppedList = Array.isArray(stopped) ? stopped : [];

      let sumConns = 0;
      for (const task of activeList) {
        sumConns += parseNum(task && task.connections);
      }

      state.globalStat.downloadSpeed = parseNum(stat && stat.downloadSpeed);
      state.globalStat.uploadSpeed = parseNum(stat && stat.uploadSpeed);
      state.globalStat.numActive = parseNum(stat && stat.numActive);
      state.globalStat.numWaiting = parseNum(stat && stat.numWaiting);
      state.globalStat.numStopped = parseNum(stat && stat.numStopped);
      state.globalStat.numStoppedTotal = parseNum(stat && stat.numStoppedTotal);
      state.globalStat.activeConnections = sumConns;

      state.tasks.active = activeList;
      state.tasks.waiting = waitingList;
      state.tasks.stopped = stoppedList;

      if (state.capabilities.apiV2) {
        await enrichFromApiV2(epoch);
        if (epoch !== sessionEpoch || unloading) return;
      } else {
        state.globalStat.stateCounts = null;
        state.tasks.v2MetaByGid = {};
      }

      state.connectionState = "connected";
      state.lastUpdatedAt = new Date();
      if (state.error && state.error.key === "error.rpcConnection") {
        clearError();
      }
      notifyStateUpdated();
    } catch (err) {
      if (epoch !== sessionEpoch || unloading || state.daemonShuttingDown) {
        return;
      }
      state.versionLoaded = false;
      state.connectionState = "disconnected";
      if (isUnauthorizedError(err)) {
        clearSessionData();
        clearV2FeatureFlags();
        sseAuthBlocked = true;
        disconnectSSE();
        busEmit("session:reset", { epoch: epoch, reason: "unauthorized" });
        notifyStateUpdated();
      } else {
        renderConnectionBadge();
      }
      showError("error.rpcConnection", null, err, "RPC connection error: " + formatErrorDetail(err));
    }
  }

  function refreshAll(expectedEpoch) {
    const reqEpoch = typeof expectedEpoch === "number" ? expectedEpoch : sessionEpoch;
    if (reqEpoch !== sessionEpoch || unloading || secretRotating || state.daemonShuttingDown) {
      return Promise.resolve();
    }
    if (refreshInFlight) {
      if (refreshInFlightEpoch === sessionEpoch) {
        refreshQueued = true;
        return refreshInFlight;
      }
      if (!refreshNextPromise) {
        const prev = refreshInFlight;
        refreshNextPromise = prev
          .catch(() => {})
          .then(() => {
            refreshNextPromise = null;
            if (!unloading && !secretRotating && !state.daemonShuttingDown && reqEpoch === sessionEpoch) {
              return refreshAll(sessionEpoch);
            }
          });
      }
      return refreshNextPromise;
    }
    refreshInFlightEpoch = reqEpoch;
    refreshInFlight = (async () => {
      try {
        await executeRefreshAll(reqEpoch);
      } finally {
        refreshInFlight = null;
        refreshInFlightEpoch = 0;
        if (refreshQueued && !unloading && !secretRotating && !state.daemonShuttingDown && !refreshNextPromise) {
          refreshQueued = false;
          refreshAll(sessionEpoch);
        } else {
          refreshQueued = false;
        }
      }
    })();
    return refreshInFlight;
  }

  async function runTaskAction(method, gid) {
    try {
      await rpcCall(method, [gid]);
      clearError();
      showToast("toast.actionSuccess", { method: method }, "ok", method + " succeeded.");
      await refreshAll();
      return true;
    } catch (err) {
      showError("error.actionFailed", { method: method }, err, method + " failed: " + formatErrorDetail(err));
      return false;
    }
  }

  function parseHashRoute() {
    const raw = (location.hash || "").replace(/^#\/?/, "");
    if (!raw || raw === "tasks" || raw === "downloads") {
      return { view: "tasks", param: "" };
    }
    if (raw === "settings" || raw.startsWith("settings/")) {
      const param = safeDecodeURIComponent(raw.slice("settings/".length));
      return { view: "settings", param: param };
    }
    if (raw === "status" || raw.startsWith("status/")) {
      const param = safeDecodeURIComponent(raw.slice("status/".length));
      return { view: "status", param: param };
    }
    if (raw.startsWith("task/")) {
      let gid = "";
      try {
        gid = decodeURIComponent(raw.slice("task/".length));
      } catch (_) {
        return { view: "tasks", param: "" };
      }
      if (!gid) {
        return { view: "tasks", param: "" };
      }
      return { view: "tasks", param: gid, openDetailGid: gid };
    }
    return { view: "tasks", param: "" };
  }

  function applyViewDOM(view) {
    if (dom.viewTasks) dom.viewTasks.classList.toggle("hidden", view !== "tasks");
    if (dom.viewSettings) dom.viewSettings.classList.toggle("hidden", view !== "settings");
    if (dom.viewStatus) dom.viewStatus.classList.toggle("hidden", view !== "status");
    if (dom.navTabs) {
      for (const btn of dom.navTabs) {
        const active = btn.getAttribute("data-view") === view;
        btn.classList.toggle("active", active);
        if (active) {
          btn.setAttribute("aria-current", "page");
        } else {
          btn.removeAttribute("aria-current");
        }
      }
    }
  }

  function navigate(view, param, opts) {
    const targetView = VALID_VIEWS.has(view) ? view : "tasks";
    const prevView = state.view;
    const options = opts || {};

    if (prevView !== targetView) {
      invokeModuleHookSafe(registeredModules.get(prevView), "onViewDeactivate", prevView, api);
    }

    state.view = targetView;
    applyViewDOM(targetView);

    if (options.updateHash !== false) {
      const nextHash = "#" + targetView + (param && targetView !== "tasks" ? "/" + encodeURIComponent(String(param)) : "");
      if (location.hash !== nextHash && !(targetView === "tasks" && !location.hash && !param)) {
        try {
          history.replaceState(null, "", nextHash);
        } catch (_) {
          location.hash = nextHash;
        }
      }
    }

    invokeModuleHookSafe(registeredModules.get(targetView), "onViewActivate", targetView, param || "", api);

    busEmit("view:changed", {
      view: targetView,
      prevView: prevView,
      param: param || "",
    });
  }

  function parseNum(v) {
    const n = Number(v);
    return Number.isFinite(n) && n >= 0 ? n : 0;
  }

  function formatBytes(bytes) {
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let val = parseNum(bytes);
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    return (idx === 0 ? String(Math.round(val)) : val.toFixed(val >= 100 ? 0 : 1)) + " " + units[idx];
  }

  function formatSpeed(bps) {
    return formatBytes(bps) + "/s";
  }

  function formatETA(total, completed, speed) {
    if (speed <= 0 || total <= 0 || completed >= total) {
      return t("time.etaUnknown", null, "--");
    }
    const secs = Math.ceil((total - completed) / speed);
    if (secs < 60) {
      return t("time.seconds", { s: secs }, secs + "s");
    }
    const mins = Math.floor(secs / 60);
    if (mins < 60) {
      const remSecs = secs % 60;
      return t("time.minutesSeconds", { m: mins, s: remSecs }, mins + "m " + remSecs + "s");
    }
    const hrs = Math.floor(mins / 60);
    const remMins = mins % 60;
    return t("time.hoursMinutes", { h: hrs, m: remMins }, hrs + "h " + remMins + "m");
  }

  function formatStatusLabel(status) {
    const s = String(status || "unknown");
    if (KNOWN_STATUSES.has(s)) {
      return t("status." + s, null, s);
    }
    return s;
  }

  function formatStateLabel(stateName) {
    const s = String(stateName || "unknown");
    if (KNOWN_STATES.has(s)) {
      return t("status." + s, null, s);
    }
    return s;
  }

  function statusBadgeClass(status) {
    switch (status) {
      case "active":
      case "resolving":
      case "verifying":
      case "finalizing":
        return "badge badge-active";
      case "complete":
      case "completed":
      case "seeding":
        return "badge badge-ok";
      case "waiting":
      case "pending":
      case "paused":
        return "badge badge-warn";
      case "error":
        return "badge badge-err";
      default:
        return "badge badge-muted";
    }
  }

  function firstTaskUri(task) {
    if (!task) return "";
    if (Array.isArray(task.uris) && task.uris.length > 0 && typeof task.uris[0] === "string") {
      return task.uris[0];
    }
    if (Array.isArray(task.files) && task.files.length > 0) {
      const f = task.files[0];
      if (f && Array.isArray(f.uris) && f.uris.length > 0 && f.uris[0] && f.uris[0].uri) {
        return String(f.uris[0].uri);
      }
    }
    return "";
  }

  function isBitTorrentTask(task) {
    if (!task || typeof task !== "object") return false;
    if (task.infoHash || task.info_hash || task.bittorrent) return true;
    if (task.protocol === "bt") return true;
    const meta = task.gid ? state.tasks.v2MetaByGid[task.gid] : null;
    if (meta && (meta.protocol === "bt" || meta.info_hash)) return true;
    const uri = firstTaskUri(task).toLowerCase();
    return uri.startsWith("magnet:");
  }

  function normalizeProtocol(raw) {
    const val = String(raw || "").trim().toLowerCase();
    if (!val) return "unknown";
    if (val === "all") return "all";
    if (val === "https" || val === "http") return "http";
    if (val === "bt" || val === "bittorrent" || val === "magnet" || val === "torrent") return "bt";
    if (val === "hls" || val === "hls+http" || val === "hls+https" || val === "m3u8") return "hls";
    if (val === "dash" || val === "dash+http" || val === "dash+https" || val === "mpd") return "dash";
    if (val === "ftp" || val === "ftps") return "ftp";
    if (val === "sftp") return "sftp";
    if (val === "webdav" || val === "webdavs" || val === "dav" || val === "davs") return "webdav";
    if (val === "s3") return "s3";
    return "unknown";
  }

  function formatProtocolLabel(proto) {
    const norm = normalizeProtocol(proto);
    const fb = PROTOCOL_FALLBACKS[norm] || PROTOCOL_FALLBACKS.unknown;
    if (norm === "unknown") {
      return t("protocol.unknown", null, fb);
    }
    return t("protocol." + norm, null, fb);
  }

  function inferProtocol(task) {
    if (!task || typeof task !== "object") return "http";
    if (typeof task.protocol === "string" && task.protocol) {
      return task.protocol.toLowerCase();
    }
    const meta = task.gid ? state.tasks.v2MetaByGid[task.gid] : null;
    if (meta && typeof meta.protocol === "string" && meta.protocol) {
      return meta.protocol.toLowerCase();
    }
    if (isBitTorrentTask(task)) return "bt";
    const rawUri = firstTaskUri(task);
    const lower = rawUri.toLowerCase();
    if (lower.startsWith("magnet:")) return "bt";
    if (lower.startsWith("hls+http://") || lower.startsWith("hls+https://")) return "hls";
    if (lower.startsWith("dash+http://") || lower.startsWith("dash+https://")) return "dash";
    if (lower.startsWith("s3://")) return "s3";
    if (lower.startsWith("sftp://")) return "sftp";
    if (lower.startsWith("ftp://") || lower.startsWith("ftps://")) return "ftp";
    if (lower.startsWith("webdav://") || lower.startsWith("webdavs://")) return "webdav";
    const pathOnly = lower.split(/[?#]/)[0];
    if (pathOnly.endsWith(".m3u8")) return "hls";
    if (pathOnly.endsWith(".mpd")) return "dash";
    return "http";
  }

  function taskDisplayName(task) {
    if (!task) return t("common.unknown", null, "unknown");
    if (task.bittorrent && task.bittorrent.info && task.bittorrent.info.name) {
      return String(task.bittorrent.info.name);
    }
    const meta = task.gid ? state.tasks.v2MetaByGid[task.gid] : null;
    if (meta && meta.name) {
      return String(meta.name);
    }
    if (Array.isArray(task.files) && task.files.length > 0) {
      const first = task.files[0];
      if (first && first.path) {
        const parts = String(first.path).split(/[\\/]/).filter(Boolean);
        if (parts.length > 0) return parts[parts.length - 1];
      }
      if (first && Array.isArray(first.uris) && first.uris.length > 0 && first.uris[0].uri) {
        return String(first.uris[0].uri);
      }
    }
    const gid = task.gid || t("common.unknown", null, "unknown");
    return t("task.fallbackName", { gid: gid }, "Task " + gid);
  }

  function formatTimestamp(ts) {
    if (ts === null || ts === undefined || ts === "") {
      return t("time.etaUnknown", null, "--");
    }
    let dt;
    if (ts instanceof Date) {
      dt = ts;
    } else if (typeof ts === "number") {
      dt = new Date(ts < 1e12 ? ts * 1000 : ts);
    } else {
      dt = new Date(String(ts));
    }
    if (Number.isNaN(dt.getTime())) {
      return t("time.etaUnknown", null, "--");
    }
    const locale = i18n ? i18n.getLocale() : undefined;
    if (typeof Intl !== "undefined" && typeof Intl.DateTimeFormat === "function") {
      try {
        return new Intl.DateTimeFormat(locale, {
          year: "numeric",
          month: "short",
          day: "2-digit",
          hour: "2-digit",
          minute: "2-digit",
          second: "2-digit",
        }).format(dt);
      } catch (_) {
      }
    }
    return dt.toLocaleString();
  }

  async function copyText(text) {
    const str = String(text || "");
    if (!str) return false;
    try {
      if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
        await navigator.clipboard.writeText(str);
        showToast("toast.copied", null, "ok", "Copied to clipboard.");
        return true;
      }
    } catch (_) {
    }
    try {
      const ta = document.createElement("textarea");
      ta.value = str;
      ta.setAttribute("readonly", "readonly");
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      const ok = document.execCommand("copy");
      document.body.removeChild(ta);
      if (ok) {
        showToast("toast.copied", null, "ok", "Copied to clipboard.");
        return true;
      }
    } catch (_) {
    }
    showToast("toast.copyFailed", null, "warn", "Copy failed.");
    return false;
  }

  function appendChildSafe(parent, child) {
    if (child === null || child === undefined || child === false) return;
    if (Array.isArray(child)) {
      for (const item of child) {
        appendChildSafe(parent, item);
      }
      return;
    }
    if (child instanceof Node) {
      parent.appendChild(child);
      return;
    }
    parent.appendChild(document.createTextNode(String(child)));
  }

  const BOOL_PROPS = new Set(["disabled", "checked", "selected", "readOnly", "required", "multiple", "hidden"]);

  function el(tag, attrs, children) {
    const node = document.createElement(tag);
    let actualAttrs = attrs;
    let actualChildren = children;

    if (
      actualChildren === undefined &&
      actualAttrs !== null &&
      actualAttrs !== undefined &&
      (Array.isArray(actualAttrs) || typeof actualAttrs === "string" || typeof actualAttrs === "number" || actualAttrs instanceof Node)
    ) {
      actualChildren = actualAttrs;
      actualAttrs = null;
    }

    if (actualAttrs && typeof actualAttrs === "object") {
      for (const key of Object.keys(actualAttrs)) {
        const val = actualAttrs[key];
        if (val === undefined || val === null) continue;
        if (key === "className" || key === "class") {
          node.className = String(val);
        } else if (key === "text" || key === "textContent") {
          node.textContent = String(val);
        } else if (key === "value") {
          node.value = String(val);
        } else if (key === "dataset" && typeof val === "object") {
          for (const dk of Object.keys(val)) {
            if (val[dk] !== undefined && val[dk] !== null) {
              node.dataset[dk] = String(val[dk]);
            }
          }
        } else if (key === "style" && typeof val === "object") {
          for (const sk of Object.keys(val)) {
            node.style[sk] = val[sk];
          }
        } else if (key === "on" && typeof val === "object") {
          for (const evName of Object.keys(val)) {
            if (typeof val[evName] === "function") {
              node.addEventListener(evName, val[evName]);
            }
          }
        } else if (key.startsWith("on") && typeof val === "function") {
          node.addEventListener(key.slice(2).toLowerCase(), val);
        } else if (BOOL_PROPS.has(key)) {
          node[key] = Boolean(val);
        } else {
          node.setAttribute(key, String(val));
        }
      }
    }

    appendChildSafe(node, actualChildren);
    return node;
  }

  function createButton(label, cls, onClick) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-sm " + (cls || "btn-secondary");
    btn.textContent = label;
    if (typeof onClick === "function") {
      btn.addEventListener("click", onClick);
    }
    return btn;
  }

  function mountModuleSafe(name, mod) {
    invokeModuleHookSafe(mod, "mount", api);
  }

  function register(name, mod) {
    if (!name || !mod || typeof mod !== "object") return;
    registeredModules.set(String(name), mod);
    if (mountedModules) {
      mountModuleSafe(name, mod);
      if (i18n) {
        i18n.applyDOM(document);
      }
      invokeModuleHookSafe(mod, "onLocaleChange", api);
      invokeModuleHookSafe(mod, "onStateChange", state, api);
      if (String(name) === state.view) {
        invokeModuleHookSafe(mod, "onViewActivate", state.view, "", api);
      }
    }
  }

  function bindShellEvents() {
    if (dom.secretInput) {
      dom.secretInput.value = state.secret;
      dom.secretInput.addEventListener("keydown", (evt) => {
        if (evt.key === "Enter") {
          evt.preventDefault();
          if (dom.btnSaveSecret) dom.btnSaveSecret.click();
        }
      });
    }

    if (dom.btnSaveSecret) {
      dom.btnSaveSecret.addEventListener("click", async () => {
        state.secret = dom.secretInput ? dom.secretInput.value : "";
        if (state.secret) {
          safeStorageSet(sessionStorage, SECRET_KEY, state.secret);
          showToast("toast.secretSaved", null, "ok", "RPC secret updated for this session.");
        } else {
          safeStorageRemove(sessionStorage, SECRET_KEY);
          showToast("toast.secretCleared", null, "info", "RPC secret cleared.");
        }
        clearError();
        await transitionSession(state.secret ? "secret-updated" : "secret-cleared");
      });
    }

    if (dom.btnAddOpen) {
      dom.btnAddOpen.addEventListener("click", () => {
        if (state.view !== "tasks") {
          navigate("tasks");
        }
        if (!registeredModules.has("add") && dom.addPanel) {
          dom.addPanel.classList.remove("hidden");
        }
        busEmit("add:open", {});
      });
    }

    if (dom.btnRefresh) {
      dom.btnRefresh.addEventListener("click", () => {
        state.daemonShuttingDown = false;
        clearError();
        refreshAll(sessionEpoch);
      });
    }

    if (dom.btnPoll) {
      dom.btnPoll.addEventListener("click", () => {
        state.polling = !state.polling;
        if (state.polling) {
          state.daemonShuttingDown = false;
          startTransports();
          refreshAll(sessionEpoch);
        } else {
          stopTransports();
        }
        renderPollButton();
        renderTransportPill();
      });
    }

    if (dom.btnTheme) {
      dom.btnTheme.addEventListener("click", cycleTheme);
    }

    if (dom.localeSelect && i18n) {
      dom.localeSelect.addEventListener("change", async () => {
        const ok = await i18n.setLocale(dom.localeSelect.value, { persist: true });
        if (!ok) {
          syncLocaleSelector();
        }
      });
    }

    for (const btn of dom.navTabs || []) {
      btn.addEventListener("click", () => {
        const view = btn.getAttribute("data-view") || "tasks";
        navigate(view);
      });
    }

    window.addEventListener("hashchange", () => {
      const route = parseHashRoute();
      navigate(route.view, route.param, { updateHash: false });
      if (route.openDetailGid) {
        busEmit("detail:open", { gid: route.openDetailGid });
      }
    });

    document.addEventListener("visibilitychange", () => {
      if (!document.hidden && state.polling && !unloading && !secretRotating && !state.daemonShuttingDown) {
        refreshAll(sessionEpoch);
        if (!wsConn && !wsAuthBlocked) connectWS();
        if (state.capabilities.apiV2 && state.capabilities.hasSSE && !sseController && !sseAuthBlocked) {
          connectSSE();
        }
      }
    });

    window.addEventListener("storage", (evt) => {
      if (evt.key === THEME_KEY) {
        applyTheme(evt.newValue, false);
      } else if (i18n && evt.key === i18n.storageKey && evt.newValue) {
        i18n.setLocale(evt.newValue, { persist: false });
      }
    });

    window.addEventListener("beforeunload", () => {
      unloading = true;
      stopTransports();
    });

    const topbarEl = document.querySelector(".topbar");
    if (topbarEl) {
      const syncTopbarHeight = () => {
        const h = Math.ceil(topbarEl.getBoundingClientRect().height);
        if (h > 0) {
          document.documentElement.style.setProperty("--topbar-height", h + "px");
        }
      };
      syncTopbarHeight();
      if (typeof ResizeObserver === "function") {
        const ro = new ResizeObserver(syncTopbarHeight);
        ro.observe(topbarEl);
      } else {
        window.addEventListener("resize", syncTopbarHeight);
      }
    }

    document.addEventListener("keydown", (evt) => {
      if (evt.defaultPrevented || evt.ctrlKey || evt.metaKey || evt.altKey) return;
      if (activeConfirm || focusTrapStack.length > 0) return;
      const target = evt.target;
      if (target && target instanceof Element) {
        const tag = target.tagName;
        if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || target.isContentEditable) {
          return;
        }
      }
      if (evt.key === "/" && state.view === "tasks") {
        const searchEl = document.getElementById("task-search");
        if (searchEl && !searchEl.disabled) {
          evt.preventDefault();
          searchEl.focus();
          searchEl.select();
        }
      } else if (evt.key === "n" && state.view === "tasks" && dom.btnAddOpen) {
        evt.preventDefault();
        dom.btnAddOpen.click();
      } else if (evt.key === "r" && dom.btnRefresh) {
        evt.preventDefault();
        dom.btnRefresh.click();
      } else if (evt.key === "1") {
        navigate("tasks");
      } else if (evt.key === "2") {
        navigate("settings");
      } else if (evt.key === "3") {
        navigate("status");
      }
    });
  }

  async function bootstrap() {
    if (bootstrapped) return;
    bootstrapped = true;

    resolveDOM();
    applyTheme(safeStorageGet(localStorage, THEME_KEY), false);
    bindShellEvents();

    if (i18n) {
      i18n.onChange(renderDynamicUI);
      await i18n.init();
      populateLocaleSelector();
    }

    mountedModules = true;
    for (const [name, mod] of registeredModules.entries()) {
      mountModuleSafe(name, mod);
    }
    if (i18n) {
      i18n.applyDOM(document);
    }

    const initialRoute = parseHashRoute();
    navigate(initialRoute.view, initialRoute.param, { updateHash: false });
    renderDynamicUI();

    const bootEpoch = sessionEpoch;
    await probeApiV2(bootEpoch);
    if (bootEpoch === sessionEpoch && !unloading && !state.daemonShuttingDown) {
      startTransports();
      await refreshAll(bootEpoch);
    }

    if (initialRoute.openDetailGid) {
      busEmit("detail:open", { gid: initialRoute.openDetailGid });
    }
  }

  const api = {
    register,
    state,
    bus,
    RPC_METHODS,
    MAX_RPC_BODY_BYTES,
    rpcCall,
    rpcMulticall,
    apiFetch,
    apiFetchText,
    refreshAll,
    runTaskAction,
    navigate,
    probeApiV2,
    refreshCapabilities,
    beginSecretRotation,
    applySessionSecret,
    abortSecretRotation,
    reconnectTransports,
    transitionSession,
    markDaemonShuttingDown,
    t,
    i18nKey,
    makeLocalizedError,
    formatErrorDetail,
    renderMessage,
    showError,
    clearError,
    showToast,
    confirm: confirmDialog,
    trapFocus,
    parseNum,
    formatBytes,
    formatSpeed,
    formatETA,
    formatStatusLabel,
    formatStateLabel,
    formatProtocolLabel,
    statusBadgeClass,
    taskDisplayName,
    inferProtocol,
    isBitTorrentTask,
    formatTimestamp,
    copyText,
    el,
    createButton,
  };

  globalThis.kakera = api;

  if (document.readyState === "complete") {
    bootstrap();
  } else {
    document.addEventListener(
      "DOMContentLoaded",
      () => {
        bootstrap();
      },
      { once: true }
    );
  }
})();
