(() => {
  "use strict";

  const API_BASE = "/kakera/api/v1";
  const SECRET_KEY = "kakera_api_secret";
  const THEME_KEY = "kakera_theme";
  const FALLBACK_POLL_MS = 5000;
  const TASK_LIST_LIMIT = 500;
  const RESYNC_DEBOUNCE_MS = 250;

  const PROTOCOL_LABELS = Object.freeze({
    http: "HTTP",
    https: "HTTP",
    bt: "BT",
    bittorrent: "BT",
    hls: "HLS",
    dash: "DASH",
    ftp: "FTP",
    ftps: "FTP",
    sftp: "SFTP",
    webdav: "WebDAV",
    s3: "S3",
    unknown: "Other",
  });

  const VALID_ERROR_KINDS = new Set([
    "unknown",
    "timeout",
    "not_found",
    "network",
    "source_changed",
    "insufficient_space",
    "file_conflict",
    "disk_io",
    "remote_fatal",
    "auth_failed",
    "protocol",
    "invalid_input",
    "checksum_mismatch",
    "canceled",
  ]);

  const VALID_STATES = new Set([
    "pending",
    "resolving",
    "active",
    "verifying",
    "finalizing",
    "seeding",
    "paused",
    "completed",
    "error",
    "removed",
    "waiting",
    "complete",
    "unknown",
  ]);

  const VALID_PROTOCOLS = new Set([
    "http",
    "bt",
    "hls",
    "dash",
    "ftp",
    "sftp",
    "webdav",
    "s3",
    "unknown",
  ]);

  const modules = new Map();
  const busListeners = new Map();

  const state = {
    connected: false,
    apiAvailable: true,
    authRequired: false,
    secret: "",
    version: "",
    protocols: [],
    features: [],
    capabilities: {
      apiV1: false,
      sse: false,
      hasRuntimeConfig: false,
      hasConfigReload: false,
      hasCategories: false,
      hasTags: false,
      hasMetalink: false,
      hasHTTPCookies: false,
      hasHLSLive: false,
      hasMetrics: false,
      hasTrackers: false,
      hasBT: false,
      features: [],
      protocols: [],
    },
    globalStat: {
      download_speed: 0,
      upload_speed: 0,
      effective_download_limit: 0,
      effective_upload_limit: 0,
      active_connections: 0,
      num_active: 0,
      num_waiting: 0,
      num_stopped: 0,
      num_stopped_total: 0,
      counts: {},
    },
    tasks: [],
    tasksTotal: 0,
    tasksById: new Map(),
    sseState: "idle",
    sseStats: {
      reconnects: 0,
      droppedTotal: 0,
      lastEventAt: null,
      lastEventType: "",
    },
    transportMode: "poll",
    pollEnabled: true,
    lastUpdated: null,
    activeView: "tasks",
    activeViewParam: "",
    theme: "auto",
    locale: "en",
  };

  let apiClient = null;
  let sseClient = null;
  let fallbackPollTimer = null;
  let resyncTimer = null;
  let statsRefreshTimer = null;
  let refreshInFlight = null;
  let secretRotating = false;
  let transportDetached = false;
  let authDialogOpen = false;
  let activeAuthDialog = null;
  let authPromptedForSession = false;
  let alertDescriptor = null;
  let pendingTaskFetches = new Set();
  let taskFetchTimer = null;

  const dom = {};
  let topbarResizeObserver = null;
  let lastTopbarHeightPx = 0;

  function syncTopbarHeightVar() {
    if (typeof document === "undefined" || !document.documentElement || !document.documentElement.style) return;
    if (typeof document.documentElement.style.setProperty !== "function") return;
    const topbar = dom.topbar || (typeof document.querySelector === "function" ? document.querySelector(".topbar") : null);
    if (!topbar || typeof topbar.getBoundingClientRect !== "function") return;
    const rect = topbar.getBoundingClientRect();
    const h = rect && Number.isFinite(rect.height) ? Math.ceil(rect.height) : 0;
    if (h > 0 && h !== lastTopbarHeightPx) {
      lastTopbarHeightPx = h;
      document.documentElement.style.setProperty("--topbar-height", h + "px");
    }
  }

  function i18nKey(key) {
    return key;
  }

  function t(key, params, fallback) {
    const i18n = globalThis.kakeraI18n;
    if (i18n && typeof i18n.t === "function") {
      return i18n.t(key, params, fallback);
    }
    const base = fallback !== undefined ? String(fallback) : String(key);
    if (!params) return base;
    return base.replace(/\{([a-zA-Z0-9_.-]+)\}/g, (m, name) =>
      Object.prototype.hasOwnProperty.call(params, name) ? String(params[name]) : m
    );
  }

  function busOn(eventName, handler) {
    if (!eventName || typeof handler !== "function") {
      return () => {};
    }
    let set = busListeners.get(eventName);
    if (!set) {
      set = new Set();
      busListeners.set(eventName, set);
    }
    set.add(handler);
    return () => {
      const current = busListeners.get(eventName);
      if (current) {
        current.delete(handler);
        if (current.size === 0) {
          busListeners.delete(eventName);
        }
      }
    };
  }

  function busEmit(eventName, payload) {
    const set = busListeners.get(eventName);
    if (!set || set.size === 0) return;
    const copy = Array.from(set);
    for (let i = 0; i < copy.length; i++) {
      try {
        copy[i](payload);
      } catch (_) {
      }
    }
  }

  function readSessionSecret() {
    try {
      if (typeof sessionStorage !== "undefined") {
        return sessionStorage.getItem(SECRET_KEY) || "";
      }
    } catch (_) {
    }
    return "";
  }

  function writeSessionSecret(value) {
    try {
      if (typeof sessionStorage !== "undefined") {
        if (value) {
          sessionStorage.setItem(SECRET_KEY, value);
        } else {
          sessionStorage.removeItem(SECRET_KEY);
        }
      }
    } catch (_) {
    }
  }

  function readSavedTheme() {
    try {
      if (typeof localStorage !== "undefined") {
        const v = localStorage.getItem(THEME_KEY);
        if (v === "dark" || v === "light" || v === "auto") {
          return v;
        }
      }
    } catch (_) {
    }
    return "auto";
  }

  function saveTheme(mode) {
    try {
      if (typeof localStorage !== "undefined") {
        localStorage.setItem(THEME_KEY, mode);
      }
    } catch (_) {
    }
  }

  function applyTheme(mode) {
    state.theme = mode === "dark" || mode === "light" ? mode : "auto";
    if (typeof document !== "undefined" && document.documentElement) {
      if (state.theme === "auto") {
        document.documentElement.removeAttribute("data-theme");
      } else {
        document.documentElement.setAttribute("data-theme", state.theme);
      }
    }
    updateThemeButton();
  }

  function updateThemeButton() {
    if (!dom.btnTheme) return;
    const modeLabel = t("theme." + state.theme, null, state.theme);
    dom.btnTheme.textContent = t("topbar.theme", { mode: modeLabel }, "Theme: " + modeLabel);
  }

  function formatBytes(rawBytes) {
    const num = Number(rawBytes);
    if (!Number.isFinite(num) || num <= 0) return "0 B";
    const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
    let val = num;
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx += 1;
    }
    const decimals = idx === 0 ? 0 : val >= 100 ? 0 : val >= 10 ? 1 : 2;
    return val.toFixed(decimals) + " " + units[idx];
  }

  function formatSpeed(bytesPerSec) {
    return formatBytes(bytesPerSec) + "/s";
  }

  function formatEffectiveLimit(limitBytesPerSec) {
    const num = Number(limitBytesPerSec);
    if (!Number.isFinite(num) || num <= 0) {
      return t("stats.limitUnlimited", null, "Unlimited");
    }
    return formatSpeed(num);
  }

  function formatDuration(totalSeconds) {
    const sec = Math.floor(Number(totalSeconds));
    if (!Number.isFinite(sec) || sec < 0) {
      return t("time.etaUnknown", null, "--");
    }
    if (sec < 60) {
      return t("time.seconds", { s: sec }, sec + "s");
    }
    const mins = Math.floor(sec / 60);
    const remSec = sec % 60;
    if (mins < 60) {
      return t("time.minutesSeconds", { m: mins, s: remSec }, mins + "m " + remSec + "s");
    }
    const hrs = Math.floor(mins / 60);
    const remMin = mins % 60;
    return t("time.hoursMinutes", { h: hrs, m: remMin }, hrs + "h " + remMin + "m");
  }

  function formatETA(remainingBytes, speedBytesPerSec) {
    const rem = Number(remainingBytes);
    const spd = Number(speedBytesPerSec);
    if (!Number.isFinite(rem) || rem <= 0 || !Number.isFinite(spd) || spd <= 0) {
      return t("time.etaUnknown", null, "--");
    }
    const sec = Math.ceil(rem / spd);
    if (sec > 365 * 24 * 3600) {
      return t("time.etaUnknown", null, "--");
    }
    return formatDuration(sec);
  }

  function formatTimestamp(ts) {
    if (!ts) return "--";
    const d = ts instanceof Date ? ts : new Date(ts);
    if (Number.isNaN(d.getTime())) return String(ts);
    try {
      return d.toLocaleString(state.locale || undefined);
    } catch (_) {
      return d.toISOString();
    }
  }

  function formatTimeOnly(ts) {
    if (!ts) return "--";
    const d = ts instanceof Date ? ts : new Date(ts);
    if (Number.isNaN(d.getTime())) return "--";
    try {
      return d.toLocaleTimeString(state.locale || undefined);
    } catch (_) {
      return d.toISOString();
    }
  }

  function formatErrorDetail(err) {
    if (!err) return t("common.unknown", null, "unknown");
    if (typeof err === "string") return err;
    if (err.i18nKey) {
      return t(err.i18nKey, err.i18nParams || null, err.message || err.i18nKey);
    }
    if (err.message) return String(err.message);
    return t("common.unknown", null, "unknown");
  }

  function renderMessage(desc) {
    if (!desc) return "";
    if (typeof desc === "string") return desc;
    const params = desc.params ? Object.assign({}, desc.params) : {};
    if (desc.err) {
      params.message = formatErrorDetail(desc.err);
    }
    if (desc.key) {
      return t(desc.key, params, desc.fallback !== undefined ? desc.fallback : desc.key);
    }
    if (desc.err) {
      return formatErrorDetail(desc.err);
    }
    return desc.fallback !== undefined ? String(desc.fallback) : "";
  }

  function normalizeProtocol(rawProto, task) {
    const p = String(rawProto || "").trim().toLowerCase();
    if (p === "bittorrent" || p === "bt") return "bt";
    if (p === "https" || p === "http") return "http";
    if (p === "ftps" || p === "ftp") return "ftp";
    if (VALID_PROTOCOLS.has(p)) return p;

    const uris = task && Array.isArray(task.uris) ? task.uris : [];
    for (let i = 0; i < uris.length; i++) {
      const u = String(uris[i] || "").toLowerCase();
      if (u.startsWith("dash+http://") || u.startsWith("dash+https://") || /\.mpd(?:[?#]|$)/.test(u)) {
        return "dash";
      }
      if (u.startsWith("hls+http://") || u.startsWith("hls+https://") || /\.m3u8(?:[?#]|$)/.test(u)) {
        return "hls";
      }
      if (u.startsWith("magnet:")) return "bt";
      if (u.startsWith("sftp://")) return "sftp";
      if (u.startsWith("ftp://") || u.startsWith("ftps://")) return "ftp";
      if (u.startsWith("dav://") || u.startsWith("davs://") || u.startsWith("webdav://")) return "webdav";
      if (u.startsWith("s3://")) return "s3";
      if (u.startsWith("http://") || u.startsWith("https://")) return "http";
    }
    return "unknown";
  }

  function formatProtocol(proto) {
    const norm = normalizeProtocol(proto);
    return t("protocol." + norm, null, PROTOCOL_LABELS[norm] || norm);
  }

  function formatState(rawState) {
    const norm = String(rawState || "unknown").trim().toLowerCase();
    const safe = VALID_STATES.has(norm) ? norm : "unknown";
    return t("status." + safe, null, safe);
  }

  function formatErrorKind(rawKind) {
    const kind = String(rawKind || "").trim().toLowerCase();
    if (!kind) return "";
    if (!VALID_ERROR_KINDS.has(kind)) {
      return t("errorKind.unknown", null, kind);
    }
    return t("errorKind." + kind, null, kind);
  }

  function deriveTaskName(task) {
    if (!task) return "";
    if (task.name && String(task.name).trim()) {
      return String(task.name).trim();
    }
    if (Array.isArray(task.files) && task.files.length > 0) {
      const firstPath = String(task.files[0].path || "").trim();
      if (firstPath) {
        const parts = firstPath.split(/[\\/]/).filter(Boolean);
        if (parts.length > 0) {
          return parts[parts.length - 1];
        }
      }
    }
    if (Array.isArray(task.uris) && task.uris.length > 0) {
      const firstUri = String(task.uris[0] || "").trim();
      if (firstUri) {
        try {
          const u = new URL(firstUri);
          const segs = u.pathname.split("/").filter(Boolean);
          if (segs.length > 0) {
            return decodeURIComponent(segs[segs.length - 1]);
          }
        } catch (_) {
        }
        return firstUri;
      }
    }
    return t("task.fallbackName", { id: task.id || "" }, "Task " + (task.id || ""));
  }

  function computeActiveConnectionsFromTasks() {
    let sum = 0;
    for (let i = 0; i < state.tasks.length; i++) {
      const task = state.tasks[i];
      const c = task && task.metrics ? Number(task.metrics.connections) : 0;
      if (Number.isFinite(c) && c > 0) {
        sum += c;
      }
    }
    return sum;
  }

  function showAlert(desc) {
    alertDescriptor = desc || null;
    renderAlert();
  }

  function clearAlert() {
    alertDescriptor = null;
    renderAlert();
  }

  function renderAlert() {
    if (!dom.alertBanner) return;
    if (!alertDescriptor) {
      dom.alertBanner.textContent = "";
      dom.alertBanner.classList.add("hidden");
      return;
    }
    dom.alertBanner.textContent = renderMessage(alertDescriptor);
    dom.alertBanner.classList.remove("hidden");
  }

  function toast(message, kind) {
    if (!dom.toastContainer || !message) return;
    const normKind = kind === "success" ? "ok" : kind === "error" ? "err" : (kind || "info");
    const item = document.createElement("div");
    item.className = "toast toast-" + normKind;
    item.setAttribute("role", normKind === "err" ? "alert" : "status");
    item.textContent = String(message);
    dom.toastContainer.appendChild(item);

    const durationMs = normKind === "err" ? 5500 : 3500;
    setTimeout(() => {
      item.classList.add("toast-leaving");
      setTimeout(() => {
        if (item.parentNode) {
          item.parentNode.removeChild(item);
        }
      }, 220);
    }, durationMs);
  }

  function showToast(key, params, kind, fallback) {
    toast(t(key, params, fallback !== undefined ? fallback : key), kind || "info");
  }

  function showError(key, params, err, fallback) {
    const merged = params ? Object.assign({}, params) : {};
    if (err !== undefined && err !== null) {
      merged.message = formatErrorDetail(err);
    }
    toast(t(key, merged, fallback !== undefined ? fallback : key), "err");
  }

  function buildConfirmDialog(opts) {
    const mount = dom.confirmDialogMount;
    if (!mount) {
      const fallbackResult = false;
      return Promise.resolve(opts && opts.showDeleteFiles ? { confirmed: fallbackResult, deleteFiles: false } : fallbackResult);
    }

    return new Promise((resolve) => {
      const cfg = opts || {};
      const dialog = document.createElement("dialog");
      dialog.className = "confirm-dialog";
      dialog.setAttribute("aria-modal", "true");

      const titleText = cfg.titleKey
        ? t(cfg.titleKey, cfg.titleParams || null, cfg.title || cfg.titleFallback || cfg.titleKey)
        : (cfg.title || cfg.titleFallback || t("confirm.defaultTitle", null, "Confirm Action"));
      const msgText = cfg.messageKey
        ? t(cfg.messageKey, cfg.messageParams || null, cfg.message || cfg.messageFallback || cfg.messageKey)
        : (cfg.message || cfg.messageFallback || t("confirm.defaultMessage", null, "Are you sure you want to continue?"));
      const confirmLabel = cfg.confirmKey
        ? t(cfg.confirmKey, null, cfg.confirmText || cfg.confirmFallback || cfg.confirmKey)
        : (cfg.confirmText || cfg.confirmFallback || t("confirm.confirm", null, "Confirm"));
      const cancelLabel = cfg.cancelKey
        ? t(cfg.cancelKey, null, cfg.cancelText || cfg.cancelFallback || cfg.cancelKey)
        : (cfg.cancelText || cfg.cancelFallback || t("confirm.cancel", null, "Cancel"));

      const heading = document.createElement("h3");
      heading.className = "confirm-title";
      heading.textContent = titleText;

      const body = document.createElement("p");
      body.className = "confirm-message";
      body.textContent = msgText;

      let deleteCheckbox = null;
      let deleteWrap = null;
      if (cfg.showDeleteFiles) {
        deleteWrap = document.createElement("label");
        deleteWrap.className = "confirm-delete-files";
        deleteCheckbox = document.createElement("input");
        deleteCheckbox.type = "checkbox";
        deleteCheckbox.checked = Boolean(cfg.deleteFilesDefault);
        const span = document.createElement("span");
        span.textContent = t("confirm.deleteFilesLabel", null, "Also delete files from disk");
        deleteWrap.append(deleteCheckbox, span);
      }

      const actions = document.createElement("div");
      actions.className = "confirm-actions";

      const cancelBtn = document.createElement("button");
      cancelBtn.type = "button";
      cancelBtn.className = "btn btn-secondary";
      cancelBtn.textContent = cancelLabel;

      const okBtn = document.createElement("button");
      okBtn.type = "button";
      okBtn.className = cfg.danger ? "btn btn-danger" : "btn btn-primary";
      okBtn.textContent = confirmLabel;

      actions.append(cancelBtn, okBtn);
      dialog.append(heading, body);
      if (deleteWrap) {
        dialog.append(deleteWrap);
      }
      dialog.append(actions);
      mount.replaceChildren(dialog);

      let settled = false;
      function finish(confirmed) {
        if (settled) return;
        settled = true;
        const delFiles = Boolean(deleteCheckbox && deleteCheckbox.checked);
        try {
          if (typeof dialog.close === "function" && dialog.open) {
            dialog.close();
          }
        } catch (_) {
        }
        if (dialog.parentNode) {
          dialog.parentNode.removeChild(dialog);
        }
        resolve(cfg.showDeleteFiles ? { confirmed, deleteFiles: delFiles } : confirmed);
      }

      cancelBtn.addEventListener("click", () => finish(false));
      okBtn.addEventListener("click", () => finish(true));
      dialog.addEventListener("cancel", (ev) => {
        ev.preventDefault();
        finish(false);
      });
      dialog.addEventListener("click", (ev) => {
        if (ev.target === dialog) {
          finish(false);
        }
      });

      if (typeof dialog.showModal === "function") {
        dialog.showModal();
      } else {
        dialog.setAttribute("open", "");
      }
      okBtn.focus();
    });
  }

  function closeAuthDialog() {
    authDialogOpen = false;
    const dialog =
      activeAuthDialog ||
      (dom.authDialogMount && typeof dom.authDialogMount.querySelector === "function"
        ? dom.authDialogMount.querySelector("#auth-dialog")
        : null) ||
      (typeof document !== "undefined" && typeof document.getElementById === "function"
        ? document.getElementById("auth-dialog")
        : null);
    activeAuthDialog = null;
    if (dialog) {
      try {
        if (typeof dialog.close === "function" && dialog.open) {
          dialog.close();
        }
      } catch (_) {
      }
      if (typeof dialog.removeAttribute === "function") {
        dialog.removeAttribute("open");
      }
      if (dialog.parentNode && typeof dialog.parentNode.removeChild === "function") {
        dialog.parentNode.removeChild(dialog);
      }
    }
    if (dom.authDialogMount && typeof dom.authDialogMount.replaceChildren === "function") {
      dom.authDialogMount.replaceChildren();
    }
  }

  function openAuthDialog() {
    if (authDialogOpen || !dom.authDialogMount) return;
    authDialogOpen = true;

    const dialog = document.createElement("dialog");
    activeAuthDialog = dialog;
    dialog.id = "auth-dialog";
    dialog.className = "confirm-dialog auth-dialog";
    dialog.setAttribute("aria-modal", "true");

    const form = document.createElement("form");
    form.className = "auth-dialog-form";

    const heading = document.createElement("h3");
    heading.className = "confirm-title";
    heading.textContent = t("topbar.authTitle", null, "Authentication Required");

    const msg = document.createElement("p");
    msg.className = "confirm-message";
    msg.textContent = t("topbar.authMessage", null, "Enter your Kakera API secret to connect.");

    const inputWrap = document.createElement("div");
    inputWrap.className = "auth-dialog-field";
    const label = document.createElement("label");
    label.setAttribute("for", "auth-dialog-secret");
    label.className = "sr-only";
    label.textContent = t("topbar.apiSecretLabel", null, "API Secret");

    const input = document.createElement("input");
    input.id = "auth-dialog-secret";
    input.type = "password";
    input.autocomplete = "current-password";
    input.spellcheck = false;
    input.className = "input-control";
    input.placeholder = t("topbar.apiSecretPlaceholder", null, "API Secret (session)");
    input.value = state.secret || "";

    const errBox = document.createElement("p");
    errBox.className = "auth-dialog-error hidden";
    errBox.setAttribute("role", "alert");

    inputWrap.append(label, input, errBox);

    const actions = document.createElement("div");
    actions.className = "confirm-actions";

    const clearBtn = document.createElement("button");
    clearBtn.type = "button";
    clearBtn.className = "btn btn-secondary";
    clearBtn.textContent = t("topbar.authClear", null, "Clear Secret");

    const cancelBtn = document.createElement("button");
    cancelBtn.type = "button";
    cancelBtn.className = "btn btn-secondary";
    cancelBtn.textContent = t("confirm.cancel", null, "Cancel");

    const submitBtn = document.createElement("button");
    submitBtn.type = "submit";
    submitBtn.className = "btn btn-primary";
    submitBtn.textContent = t("topbar.authSubmit", null, "Connect");

    actions.append(clearBtn, cancelBtn, submitBtn);
    form.append(heading, msg, inputWrap, actions);
    dialog.append(form);
    dom.authDialogMount.replaceChildren(dialog);

    dialog.addEventListener("close", () => {
      if (activeAuthDialog === dialog) {
        closeAuthDialog();
      }
    });

    cancelBtn.addEventListener("click", closeAuthDialog);
    clearBtn.addEventListener("click", () => {
      input.value = "";
      applySessionSecret("", { silentToast: false });
      closeAuthDialog();
    });
    dialog.addEventListener("cancel", (ev) => {
      ev.preventDefault();
      closeAuthDialog();
    });

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const candidate = input.value;
      submitBtn.disabled = true;
      errBox.textContent = "";
      errBox.classList.add("hidden");
      try {
        await apiClient.getVersion({ secretOverride: candidate, skipAuthCallback: true });
        applySessionSecret(candidate, { silentToast: false });
        closeAuthDialog();
      } catch (err) {
        errBox.textContent = formatErrorDetail(err);
        errBox.classList.remove("hidden");
        submitBtn.disabled = false;
        input.focus();
      }
    });

    if (typeof dialog.showModal === "function") {
      dialog.showModal();
    } else {
      dialog.setAttribute("open", "");
    }
    input.focus();
  }

  function updateTransportMode() {
    if (!state.pollEnabled || transportDetached) {
      state.transportMode = "paused";
    } else if (state.sseState === "connected") {
      state.transportMode = "sse";
    } else {
      state.transportMode = "poll";
    }
    syncFallbackPollTimer();
    renderChrome();
  }

  function syncFallbackPollTimer() {
    const needsFallback =
      state.pollEnabled &&
      state.apiAvailable &&
      !state.authRequired &&
      !secretRotating &&
      !transportDetached &&
      state.sseState !== "connected";

    if (!needsFallback) {
      if (fallbackPollTimer !== null) {
        clearInterval(fallbackPollTimer);
        fallbackPollTimer = null;
      }
      return;
    }
    if (fallbackPollTimer === null) {
      fallbackPollTimer = setInterval(() => {
        if (typeof document !== "undefined" && document.hidden) return;
        if (state.sseState === "connected" || !state.pollEnabled || state.authRequired || secretRotating || transportDetached) {
          syncFallbackPollTimer();
          return;
        }
        refreshAll(true);
      }, FALLBACK_POLL_MS);
    }
  }

  function renderChrome() {
    if (dom.versionBadge) {
      dom.versionBadge.className = "badge";
      if (!state.apiAvailable) {
        dom.versionBadge.classList.add("badge-err");
        dom.versionBadge.textContent = t("status.apiDisabled", null, "API Disabled");
      } else if (state.authRequired) {
        dom.versionBadge.classList.add("badge-warn");
        dom.versionBadge.textContent = t("status.authRequired", null, "Auth Required");
      } else if (state.connected && state.version) {
        dom.versionBadge.classList.add("badge-ok");
        const cleanVersion = String(state.version).replace(/^v/i, "");
        dom.versionBadge.textContent = t("status.version", { version: cleanVersion }, "v" + cleanVersion);
      } else if (state.connected) {
        dom.versionBadge.classList.add("badge-ok");
        dom.versionBadge.textContent = t("status.active", null, "Active");
      } else if (state.lastUpdated === null && !alertDescriptor) {
        dom.versionBadge.classList.add("badge-muted");
        dom.versionBadge.textContent = t("status.connecting", null, "Connecting...");
      } else {
        dom.versionBadge.classList.add("badge-err");
        dom.versionBadge.textContent = t("status.disconnected", null, "Disconnected");
      }
    }

    if (dom.transportPill) {
      dom.transportPill.className = "badge transport-pill";
      let modeText = "";
      if (!state.apiAvailable) {
        dom.transportPill.classList.add("badge-err");
        modeText = t("transport.offline", null, "Offline");
      } else if (state.authRequired) {
        dom.transportPill.classList.add("badge-warn");
        modeText = t("transport.authRequired", null, "Auth");
      } else if (!state.pollEnabled || transportDetached) {
        dom.transportPill.classList.add("badge-muted");
        modeText = t("transport.paused", null, "Paused");
      } else if (state.sseState === "connected") {
        dom.transportPill.classList.add("badge-ok");
        modeText = t("transport.sse", null, "SSE");
      } else {
        dom.transportPill.classList.add("badge-muted");
        modeText = t("transport.poll", null, "Poll");
      }
      dom.transportPill.textContent = modeText;
      dom.transportPill.title = t("transport.title", { mode: modeText }, "Live transport: " + modeText);
    }

    if (dom.btnPoll) {
      dom.btnPoll.setAttribute("aria-pressed", state.pollEnabled ? "true" : "false");
      dom.btnPoll.textContent = state.pollEnabled
        ? t("topbar.liveOn", null, "Live: ON")
        : t("topbar.liveOff", null, "Live: OFF");
    }

    renderStats();
    renderFooter();
  }

  function renderStats() {
    const gs = state.globalStat || {};
    if (dom.statDlSpeed) {
      dom.statDlSpeed.textContent = formatSpeed(gs.download_speed || 0);
    }
    if (dom.statUlSpeed) {
      dom.statUlSpeed.textContent = formatSpeed(gs.upload_speed || 0);
    }
    if (dom.statDlLimit) {
      if (state.connected) {
        const dlText = formatEffectiveLimit(gs.effective_download_limit);
        dom.statDlLimit.textContent = t("stats.limitBadge", { limit: dlText }, "Limit: " + dlText);
        dom.statDlLimit.classList.remove("hidden");
      } else {
        dom.statDlLimit.classList.add("hidden");
      }
    }
    if (dom.statUlLimit) {
      if (state.connected) {
        const ulText = formatEffectiveLimit(gs.effective_upload_limit);
        dom.statUlLimit.textContent = t("stats.limitBadge", { limit: ulText }, "Limit: " + ulText);
        dom.statUlLimit.classList.remove("hidden");
      } else {
        dom.statUlLimit.classList.add("hidden");
      }
    }
    if (dom.statActive) {
      dom.statActive.textContent = String(Number(gs.num_active) || 0);
    }
    if (dom.statWaiting) {
      dom.statWaiting.textContent = String(Number(gs.num_waiting) || 0);
    }
    if (dom.statStopped) {
      dom.statStopped.textContent = String(Number(gs.num_stopped) || 0);
    }
    if (dom.statConnections) {
      const conns = Number.isFinite(Number(gs.active_connections))
        ? Number(gs.active_connections)
        : computeActiveConnectionsFromTasks();
      dom.statConnections.textContent = String(conns);
    }
  }

  function renderFooter() {
    if (dom.apiEndpointLabel) {
      dom.apiEndpointLabel.textContent = t("footer.apiEndpoint", { endpoint: API_BASE }, "API: " + API_BASE);
    }
    if (dom.featuresLabel) {
      if (state.protocols.length > 0) {
        dom.featuresLabel.textContent = t("footer.features", { features: state.protocols.join(", ") }, "Features: " + state.protocols.join(", "));
      } else {
        dom.featuresLabel.textContent = "";
      }
    }
    if (dom.lastUpdated) {
      if (state.lastUpdated) {
        dom.lastUpdated.textContent = t("footer.updatedAt", { time: formatTimeOnly(state.lastUpdated) }, "Updated " + formatTimeOnly(state.lastUpdated));
      } else {
        dom.lastUpdated.textContent = t("footer.neverUpdated", null, "Never updated");
      }
    }
  }

  function reconcileChildren(parent, desiredNodes) {
    if (!parent) return;
    const desired = Array.isArray(desiredNodes) ? desiredNodes : [];
    const existing = parent.children || [];
    if (existing.length === desired.length) {
      let same = true;
      for (let i = 0; i < desired.length; i++) {
        if (existing[i] !== desired[i]) {
          same = false;
          break;
        }
      }
      if (same) return;
    }

    if (typeof parent.insertBefore === "function") {
      const desiredSet = new Set(desired);
      for (let i = existing.length - 1; i >= 0; i--) {
        const child = existing[i];
        if (!desiredSet.has(child)) {
          parent.removeChild(child);
        }
      }
      for (let i = 0; i < desired.length; i++) {
        const node = desired[i];
        const current = parent.children[i] || null;
        if (current !== node) {
          parent.insertBefore(node, current);
        }
      }
      return;
    }

    if (typeof parent.replaceChildren === "function") {
      parent.replaceChildren(...desired);
    }
  }

  function notifyModulesStateChange(meta) {
    const info = meta && typeof meta === "object" ? meta : { kind: "full" };
    renderChrome();
    modules.forEach((mod) => {
      if (mod && typeof mod.onStateChange === "function") {
        try {
          mod.onStateChange(state, info);
        } catch (_) {
        }
      }
    });
  }

  function notifyModulesLocaleChange() {
    updateThemeButton();
    renderAlert();
    renderChrome();
    syncTopbarHeightVar();
    modules.forEach((mod) => {
      if (mod && typeof mod.onLocaleChange === "function") {
        try {
          mod.onLocaleChange(state.locale);
        } catch (_) {
        }
      }
    });
  }

  function updateCapabilitiesFromVersion(ver) {
    const versionStr = ver && ver.version ? String(ver.version) : "";
    const protocols = ver && Array.isArray(ver.protocols) ? ver.protocols.map(String) : [];
    const features = ver && Array.isArray(ver.features) ? ver.features.map(String) : [];
    const featSet = new Set(features);
    const protoSet = new Set(protocols.map((p) => p.toLowerCase()));

    state.version = versionStr;
    state.protocols = protocols;
    state.features = features;
    state.capabilities = {
      apiV1: true,
      sse: featSet.has("sse") || true,
      hasRuntimeConfig: featSet.has("runtime-config"),
      hasConfigReload: featSet.has("config-reload"),
      hasCategories: featSet.has("categories"),
      hasTags: featSet.has("tags"),
      hasMetalink: featSet.has("metalink"),
      hasHTTPCookies: featSet.has("http-cookies"),
      hasHLSLive: featSet.has("hls-live"),
      hasMetrics: featSet.has("metrics"),
      hasTrackers: featSet.has("trackers"),
      hasBT: protoSet.has("bt") || protoSet.has("bittorrent"),
      features,
      protocols,
    };
  }

  function resetCapabilities() {
    state.version = "";
    state.protocols = [];
    state.features = [];
    state.capabilities = {
      apiV1: false,
      sse: false,
      hasRuntimeConfig: false,
      hasConfigReload: false,
      hasCategories: false,
      hasTags: false,
      hasMetalink: false,
      hasHTTPCookies: false,
      hasHLSLive: false,
      hasMetrics: false,
      hasTrackers: false,
      hasBT: false,
      features: [],
      protocols: [],
    };
  }

  function handleUnauthorized() {
    if (secretRotating) return;
    state.authRequired = true;
    state.connected = false;
    if (sseClient) {
      sseClient.disconnect();
    }
    syncFallbackPollTimer();
    showAlert({ key: i18nKey("error.authRequired"), fallback: "Authentication required. Enter your API secret to connect." });
    notifyModulesStateChange({ kind: "full" });
    if (!authPromptedForSession) {
      authPromptedForSession = true;
      openAuthDialog();
    }
  }

  function replaceTaskList(items, total) {
    const nextList = Array.isArray(items) ? items : [];
    const nextMap = new Map();
    for (let i = 0; i < nextList.length; i++) {
      const task = nextList[i];
      if (task && task.id) {
        nextMap.set(String(task.id), task);
      }
    }
    state.tasks = nextList;
    state.tasksTotal = Number.isFinite(Number(total)) ? Number(total) : nextList.length;
    state.tasksById = nextMap;
  }

  function upsertTask(dto) {
    if (!dto || !dto.id) return;
    const id = String(dto.id);
    const existing = state.tasksById.get(id);
    state.tasksById.set(id, dto);
    if (existing) {
      const idx = state.tasks.findIndex((item) => item && item.id === id);
      if (idx >= 0) {
        state.tasks[idx] = dto;
      } else {
        state.tasks.push(dto);
      }
    } else {
      state.tasks.push(dto);
      state.tasksTotal = Math.max(state.tasksTotal + 1, state.tasks.length);
    }
  }

  function removeTaskFromStore(taskId) {
    const id = String(taskId || "");
    if (!id || !state.tasksById.has(id)) return;
    state.tasksById.delete(id);
    state.tasks = state.tasks.filter((item) => item && item.id !== id);
    state.tasksTotal = Math.max(0, state.tasksTotal - 1);
  }

  function scheduleFullResync() {
    if (resyncTimer !== null) return;
    resyncTimer = setTimeout(() => {
      resyncTimer = null;
      if (transportDetached || secretRotating) return;
      refreshAll(true);
    }, RESYNC_DEBOUNCE_MS);
  }

  function scheduleStatsRefresh() {
    if (statsRefreshTimer !== null) return;
    statsRefreshTimer = setTimeout(async () => {
      statsRefreshTimer = null;
      if (!state.apiAvailable || state.authRequired || secretRotating || transportDetached) return;
      try {
        const statsData = await apiClient.get("/kakera/api/v1/stats");
        if (statsData && typeof statsData === "object") {
          state.globalStat = Object.assign({}, state.globalStat, statsData);
          state.lastUpdated = Date.now();
          notifyModulesStateChange({ kind: "stats" });
        }
      } catch (_) {
      }
    }, RESYNC_DEBOUNCE_MS);
  }

  function scheduleSingleTaskFetch(taskId) {
    const id = String(taskId || "");
    if (!id) return;
    pendingTaskFetches.add(id);
    if (taskFetchTimer !== null) return;
    taskFetchTimer = setTimeout(async () => {
      taskFetchTimer = null;
      const ids = Array.from(pendingTaskFetches);
      pendingTaskFetches = new Set();
      if (ids.length > 8) {
        scheduleFullResync();
        return;
      }
      for (let i = 0; i < ids.length; i++) {
        const targetId = ids[i];
        try {
          const dto = await apiClient.get("/kakera/api/v1/tasks/" + encodeURIComponent(targetId));
          if (dto && dto.id) {
            upsertTask(dto);
          }
        } catch (err) {
          if (apiClient.isNotFoundError(err)) {
            removeTaskFromStore(targetId);
          }
        }
      }
      state.lastUpdated = Date.now();
      notifyModulesStateChange({ kind: "tasks" });
    }, 120);
  }

  function handleSSEEvent(eventType, payload) {
    if (!payload || typeof payload !== "object") return;
    state.sseStats = sseClient ? sseClient.getStats() : state.sseStats;

    if (eventType === "task_progress_updated") {
      const id = String(payload.task_id || "");
      if (!id) return;
      const existing = state.tasksById.get(id);
      if (existing) {
        if (payload.progress && typeof payload.progress === "object") {
          existing.progress = Object.assign({}, existing.progress || {}, {
            total_length: payload.progress.total_length,
            completed_length: payload.progress.completed_length,
            uploaded_length: payload.progress.uploaded_length,
          });
        }
        if (payload.metrics && typeof payload.metrics === "object") {
          existing.metrics = Object.assign({}, existing.metrics || {}, {
            download_speed: payload.metrics.download_speed,
            upload_speed: payload.metrics.upload_speed,
            connections: payload.metrics.connections,
            num_seeders: payload.metrics.num_seeders,
          });
        }
      }
      state.globalStat.active_connections = computeActiveConnectionsFromTasks();
      state.lastUpdated = Date.now();
      renderStats();
      renderFooter();
      busEmit("task:progress", payload);
      return;
    }

    if (eventType === "global_stat_updated") {
      const stat = payload.stat && typeof payload.stat === "object" ? payload.stat : null;
      if (stat) {
        state.globalStat = Object.assign({}, state.globalStat, {
          download_speed: Number(stat.download_speed) || 0,
          upload_speed: Number(stat.upload_speed) || 0,
          effective_download_limit: Number(stat.effective_download_limit) || 0,
          effective_upload_limit: Number(stat.effective_upload_limit) || 0,
          num_active: Number(stat.num_active) || 0,
          num_waiting: Number(stat.num_waiting) || 0,
          num_stopped: Number(stat.num_stopped) || 0,
          num_stopped_total: Number(stat.num_stopped_total) || 0,
          active_connections: computeActiveConnectionsFromTasks(),
        });
        state.lastUpdated = Date.now();
        notifyModulesStateChange({ kind: "stats" });
      }
      return;
    }

    if (eventType === "task_added") {
      const id = String(payload.task_id || "");
      busEmit("task:added", payload);
      if (id) {
        scheduleSingleTaskFetch(id);
      } else {
        scheduleFullResync();
      }
      scheduleStatsRefresh();
      return;
    }

    if (eventType === "task_state_changed") {
      const id = String(payload.task_id || "");
      const existing = id ? state.tasksById.get(id) : null;
      if (existing && payload.to) {
        existing.state = String(payload.to);
        if (payload.protocol) {
          existing.protocol = String(payload.protocol);
        }
        notifyModulesStateChange({ kind: "tasks" });
      }
      busEmit("task:state", payload);
      if (id) {
        scheduleSingleTaskFetch(id);
      }
      scheduleStatsRefresh();
      return;
    }

    if (eventType === "task_completed") {
      const id = String(payload.task_id || "");
      const existing = id ? state.tasksById.get(id) : null;
      if (existing) {
        existing.state = "completed";
        notifyModulesStateChange({ kind: "tasks" });
      }
      busEmit("task:completed", payload);
      if (id) {
        scheduleSingleTaskFetch(id);
      }
      scheduleStatsRefresh();
      return;
    }

    if (eventType === "task_errored") {
      const id = String(payload.task_id || "");
      const existing = id ? state.tasksById.get(id) : null;
      if (existing) {
        existing.state = "error";
        existing.error_kind = payload.error_kind ? String(payload.error_kind) : existing.error_kind || "";
        existing.error_message = payload.message ? String(payload.message) : existing.error_message || "";
        notifyModulesStateChange({ kind: "tasks" });
      }
      busEmit("task:errored", payload);
      if (id) {
        scheduleSingleTaskFetch(id);
      }
      scheduleStatsRefresh();
      return;
    }

    if (eventType === "task_removed") {
      const id = String(payload.task_id || "");
      if (id) {
        removeTaskFromStore(id);
      }
      busEmit("task:removed", payload);
      notifyModulesStateChange({ kind: "tasks" });
      scheduleStatsRefresh();
      return;
    }

    if (eventType === "global_config_changed") {
      const keys = Array.isArray(payload.keys) ? payload.keys.map(String) : [];
      busEmit("settings:remote-changed", { keys });
      scheduleStatsRefresh();
    }
  }

  async function refreshCapabilities() {
    const health = await apiClient.probeHealth();
    if (!health.ok) {
      if (health.disabled) {
        state.apiAvailable = false;
        state.connected = false;
        resetCapabilities();
        if (sseClient) sseClient.disconnect();
        showAlert({
          key: i18nKey("error.apiDisabled"),
          fallback: "Native API v1 is disabled on this server (404 on /kakera/api/v1/health).",
        });
        notifyModulesStateChange({ kind: "full" });
        return false;
      }
      state.connected = false;
      showAlert({
        key: i18nKey("error.apiConnection"),
        err: health.error,
        fallback: "API connection error: {message}",
      });
      notifyModulesStateChange({ kind: "full" });
      return false;
    }

    state.apiAvailable = true;
    try {
      const ver = await apiClient.getVersion();
      state.authRequired = false;
      authPromptedForSession = false;
      state.connected = true;
      closeAuthDialog();
      updateCapabilitiesFromVersion(ver);
      clearAlert();
      notifyModulesStateChange({ kind: "capabilities" });
      return true;
    } catch (err) {
      if (apiClient.isAuthError(err)) {
        return false;
      }
      state.connected = false;
      showAlert({
        key: i18nKey("error.apiConnection"),
        err,
        fallback: "API connection error: {message}",
      });
      notifyModulesStateChange({ kind: "full" });
      return false;
    }
  }

  async function refreshAll(silent) {
    if (refreshInFlight) {
      return refreshInFlight;
    }
    const run = (async () => {
      try {
        let capsChanged = false;
        if (!state.capabilities.apiV1) {
          const ok = await refreshCapabilities();
          if (!ok) return false;
          capsChanged = true;
        }
        const results = await Promise.all([
          apiClient.get("/kakera/api/v1/stats"),
          apiClient.get("/kakera/api/v1/tasks?offset=0&limit=" + TASK_LIST_LIMIT),
        ]);
        const statsData = results[0];
        const tasksData = results[1];

        const wasDisconnected = !state.connected || state.authRequired;
        state.connected = true;
        state.authRequired = false;
        authPromptedForSession = false;
        closeAuthDialog();
        clearAlert();

        if (statsData && typeof statsData === "object") {
          state.globalStat = Object.assign({}, state.globalStat, statsData);
        }
        if (tasksData && typeof tasksData === "object") {
          replaceTaskList(tasksData.items, tasksData.total);
        }
        state.lastUpdated = Date.now();
        notifyModulesStateChange({ kind: capsChanged || wasDisconnected ? "full" : "tasks" });
        return true;
      } catch (err) {
        if (apiClient.isAuthError(err)) {
          return false;
        }
        state.connected = false;
        showAlert({
          key: "error.apiConnection",
          err,
          fallback: "API connection error: {message}",
        });
        if (!silent) {
          showError("error.apiConnection", null, err, "API connection error: {message}");
        }
        notifyModulesStateChange({ kind: "full" });
        return false;
      } finally {
        refreshInFlight = null;
      }
    })();
    refreshInFlight = run;
    return run;
  }

  function reconnectTransports() {
    if (!sseClient) {
      updateTransportMode();
      return;
    }
    if (state.pollEnabled && state.apiAvailable && !state.authRequired && !secretRotating && !transportDetached) {
      sseClient.reconnectNow();
    } else {
      sseClient.disconnect();
    }
    updateTransportMode();
  }

  function beginSecretRotation() {
    secretRotating = true;
    if (sseClient) {
      sseClient.disconnect();
    }
    syncFallbackPollTimer();
  }

  function abortSecretRotation(opts) {
    const skipReconnect = Boolean(opts && opts.skipReconnect);
    secretRotating = false;
    if (skipReconnect) {
      transportDetached = true;
      if (sseClient) {
        sseClient.disconnect();
      }
      updateTransportMode();
      return;
    }
    transportDetached = false;
    reconnectTransports();
  }

  function applySessionSecret(nextSecret, opts) {
    const skipReconnect = Boolean(opts && opts.skipReconnect);
    const clean = String(nextSecret || "");
    const changed = clean !== state.secret;
    secretRotating = false;
    transportDetached = skipReconnect;
    state.secret = clean;
    state.authRequired = false;
    authPromptedForSession = false;
    closeAuthDialog();
    writeSessionSecret(clean);
    if (dom.secretInput && dom.secretInput.value !== clean) {
      dom.secretInput.value = clean;
    }

    if (changed) {
      replaceTaskList([], 0);
      if (!skipReconnect) {
        resetCapabilities();
      }
      busEmit("session:reset", { skipReconnect });
    }
    busEmit("auth:changed", { skipReconnect });

    if (!opts || !opts.silentToast) {
      if (clean) {
        showToast("toast.secretSaved", null, "ok", "API secret updated for this session.");
      } else {
        showToast("toast.secretCleared", null, "info", "API secret cleared.");
      }
    }

    if (skipReconnect) {
      if (sseClient) {
        sseClient.disconnect();
      }
      updateTransportMode();
      return Promise.resolve(false);
    }

    return refreshCapabilities().then((ok) => {
      if (!ok) return false;
      const refreshPromise = refreshAll(true);
      if (globalThis.kakera && globalThis.kakera.taxonomy && typeof globalThis.kakera.taxonomy.refresh === "function") {
        globalThis.kakera.taxonomy.refresh().catch(() => {});
      }
      if (state.pollEnabled && sseClient && !transportDetached) {
        sseClient.connect();
      }
      updateTransportMode();
      return refreshPromise;
    });
  }

  function navigate(view, param) {
    const target = view === "settings" || view === "status" ? view : "tasks";
    const prev = state.activeView;
    const prevMod = modules.get(prev);
    if (prev !== target && prevMod && typeof prevMod.onViewDeactivate === "function") {
      try {
        prevMod.onViewDeactivate(prev);
      } catch (_) {
      }
    }
    state.activeView = target;
    state.activeViewParam = param ? String(param) : "";

    const views = ["tasks", "settings", "status"];
    for (let i = 0; i < views.length; i++) {
      const name = views[i];
      const section = document.getElementById("view-" + name);
      const navBtn = document.getElementById("nav-" + name);
      const active = name === target;
      if (section) {
        section.classList.toggle("hidden", !active);
      }
      if (navBtn) {
        navBtn.classList.toggle("active", active);
        if (active) {
          navBtn.setAttribute("aria-current", "page");
        } else {
          navBtn.removeAttribute("aria-current");
        }
      }
    }

    const nextMod = modules.get(target);
    if (nextMod && typeof nextMod.onViewActivate === "function") {
      try {
        nextMod.onViewActivate(target, state.activeViewParam);
      } catch (_) {
      }
    }

    busEmit("view:changed", { view: target, prev });
  }

  function register(name, mod) {
    if (!name || !mod) return;
    modules.set(String(name), mod);
    if (dom.booted && typeof mod.mount === "function") {
      try {
        mod.mount(publicApi);
      } catch (_) {
      }
    }
  }

  function setupI18nSelector() {
    const i18n = globalThis.kakeraI18n;
    if (!dom.localeSelect || !i18n) return;

    function resolveLocaleCode(candidate) {
      const code = candidate && typeof candidate === "object" ? candidate.code : candidate;
      const fromI18n = typeof i18n.getLocale === "function" ? i18n.getLocale() : "en";
      const fallbackCode = fromI18n && typeof fromI18n === "object" ? fromI18n.code : fromI18n;
      return String(code || fallbackCode || "en");
    }

    function populateLocales(nextLocale) {
      const locales =
        typeof i18n.getAvailableLocales === "function"
          ? i18n.getAvailableLocales()
          : typeof i18n.getLocales === "function"
            ? i18n.getLocales()
            : [];
      state.locale = resolveLocaleCode(nextLocale);
      if (Array.isArray(locales) && locales.length > 0) {
        const frag = document.createDocumentFragment();
        for (let i = 0; i < locales.length; i++) {
          const loc = locales[i];
          if (!loc || !loc.code) continue;
          const opt = document.createElement("option");
          opt.value = loc.code;
          opt.textContent = loc.nativeName || loc.name || loc.code;
          if (loc.code === state.locale) {
            opt.selected = true;
          }
          frag.appendChild(opt);
        }
        dom.localeSelect.replaceChildren(frag);
      }
      if (dom.localeSelect) {
        dom.localeSelect.value = state.locale;
      }
    }

    dom.localeSelect.addEventListener("change", async () => {
      const chosen = dom.localeSelect.value;
      if (typeof i18n.setLocale === "function") {
        await i18n.setLocale(chosen);
      }
    });

    if (typeof i18n.onChange === "function") {
      i18n.onChange((nextLocale) => {
        const code = nextLocale && typeof nextLocale === "object" ? nextLocale.code : nextLocale;
        state.locale = String(code || (typeof i18n.getLocale === "function" ? i18n.getLocale() : "en") || "en");
        populateLocales(state.locale);
        if (dom.localeSelect) {
          dom.localeSelect.value = state.locale;
        }
        if (typeof i18n.applyDOM === "function") {
          i18n.applyDOM(document);
        }
        notifyModulesLocaleChange();
      });
    }

    if (typeof i18n.init === "function") {
      i18n.init().then(() => {
        populateLocales();
        if (typeof i18n.applyDOM === "function") {
          i18n.applyDOM(document);
        }
        notifyModulesLocaleChange();
      }).catch(() => {});
    } else {
      populateLocales();
    }
  }

  function initTransports() {
    const apiFactory = globalThis.kakeraApiClient;
    const sseFactory = globalThis.kakeraSseClient;

    apiClient = apiFactory.create({
      getSecret: () => state.secret,
      setSecret: (s) => applySessionSecret(s),
      onUnauthorized: () => handleUnauthorized(),
      translate: t,
    });

    sseClient = sseFactory.create({
      url: API_BASE + "/events",
      getSecret: () => state.secret,
      onStateChange: (nextState, nextStats) => {
        state.sseState = nextState;
        state.sseStats = nextStats;
        updateTransportMode();
        if (nextState === "connected") {
          scheduleFullResync();
        }
      },
      onEvent: handleSSEEvent,
      onDropped: () => {
        state.sseStats = sseClient.getStats();
        scheduleFullResync();
      },
      onUnauthorized: () => handleUnauthorized(),
      onUnavailable: () => {
        state.sseState = "unavailable";
        updateTransportMode();
      },
    });
  }

  function bindDOM() {
    dom.topbar = typeof document.querySelector === "function" ? document.querySelector(".topbar") : null;
    dom.versionBadge = document.getElementById("version-badge");
    dom.transportPill = document.getElementById("transport-pill");
    dom.secretInput = document.getElementById("api-secret");
    dom.btnSaveSecret = document.getElementById("btn-save-secret");
    dom.btnAddOpen = document.getElementById("btn-add-open");
    dom.btnRefresh = document.getElementById("btn-refresh");
    dom.btnPoll = document.getElementById("btn-poll");
    dom.btnTheme = document.getElementById("btn-theme");
    dom.localeSelect = document.getElementById("locale-select");
    dom.alertBanner = document.getElementById("alert-banner");
    dom.statDlSpeed = document.getElementById("stat-dl-speed");
    dom.statUlSpeed = document.getElementById("stat-ul-speed");
    dom.statDlLimit = document.getElementById("stat-dl-limit");
    dom.statUlLimit = document.getElementById("stat-ul-limit");
    dom.statActive = document.getElementById("stat-active");
    dom.statWaiting = document.getElementById("stat-waiting");
    dom.statStopped = document.getElementById("stat-stopped");
    dom.statConnections = document.getElementById("stat-connections");
    dom.apiEndpointLabel = document.getElementById("api-endpoint-label");
    dom.featuresLabel = document.getElementById("features-label");
    dom.lastUpdated = document.getElementById("last-updated");
    dom.confirmDialogMount = document.getElementById("confirm-dialog-mount");
    dom.authDialogMount = document.getElementById("auth-dialog-mount");
    dom.toastContainer = document.getElementById("toast-container");

    const navButtons = document.querySelectorAll(".nav-tab[data-view]");
    for (let i = 0; i < navButtons.length; i++) {
      const btn = navButtons[i];
      btn.addEventListener("click", () => {
        navigate(btn.getAttribute("data-view") || "tasks");
      });
    }

    if (dom.secretInput) {
      dom.secretInput.value = state.secret;
      dom.secretInput.addEventListener("keydown", (ev) => {
        if (ev.key === "Enter") {
          ev.preventDefault();
          applySessionSecret(dom.secretInput.value);
        }
      });
    }
    if (dom.btnSaveSecret) {
      dom.btnSaveSecret.addEventListener("click", () => {
        applySessionSecret(dom.secretInput ? dom.secretInput.value : "");
      });
    }
    if (dom.btnRefresh) {
      dom.btnRefresh.addEventListener("click", () => {
        transportDetached = false;
        refreshAll(false);
        if (publicApi.taxonomy && typeof publicApi.taxonomy.refresh === "function") {
          publicApi.taxonomy.refresh().catch(() => {});
        }
      });
    }
    if (dom.btnPoll) {
      dom.btnPoll.addEventListener("click", () => {
        state.pollEnabled = !state.pollEnabled;
        if (state.pollEnabled) {
          transportDetached = false;
          if (state.apiAvailable && !state.authRequired && sseClient) {
            sseClient.connect();
          }
          refreshAll(true);
        } else if (sseClient) {
          sseClient.disconnect();
        }
        updateTransportMode();
      });
    }
    if (dom.btnTheme) {
      dom.btnTheme.addEventListener("click", () => {
        const order = ["auto", "dark", "light"];
        const next = order[(order.indexOf(state.theme) + 1) % order.length];
        saveTheme(next);
        applyTheme(next);
      });
    }

    if (typeof window !== "undefined") {
      window.addEventListener("online", () => {
        if (transportDetached || secretRotating) return;
        if (state.pollEnabled && !state.authRequired && sseClient) {
          sseClient.reconnectNow();
        }
        refreshAll(true);
      });
      if (typeof window.addEventListener === "function") {
        window.addEventListener("resize", syncTopbarHeightVar, { passive: true });
      }
    }
    if (dom.topbar && typeof ResizeObserver === "function") {
      try {
        topbarResizeObserver = new ResizeObserver(syncTopbarHeightVar);
        topbarResizeObserver.observe(dom.topbar);
      } catch (_) {
        topbarResizeObserver = null;
      }
    }
    syncTopbarHeightVar();
  }

  async function boot() {
    if (dom.booted) return;
    dom.booted = true;
    state.secret = readSessionSecret();
    applyTheme(readSavedTheme());
    bindDOM();
    setupI18nSelector();

    modules.forEach((mod) => {
      if (mod && typeof mod.mount === "function") {
        try {
          mod.mount(publicApi);
        } catch (_) {
        }
      }
    });

    navigate("tasks");
    renderChrome();

    const ok = await refreshCapabilities();
    if (!ok) {
      updateTransportMode();
      return;
    }

    await refreshAll(true);
    if (publicApi.taxonomy && typeof publicApi.taxonomy.refresh === "function") {
      publicApi.taxonomy.refresh().catch(() => {});
    }
    if (state.pollEnabled && sseClient) {
      sseClient.connect();
    }
    updateTransportMode();
  }

  initTransports();

  const publicApi = {
    API_BASE,
    PROTOCOL_LABELS,
    state,
    api: apiClient,
    apiFetch: (path, init) => apiClient.apiFetch(path, init),
    apiRequest: (method, path, body, opts) => apiClient.request(method, path, body, opts),
    bus: Object.freeze({
      on: busOn,
      emit: busEmit,
    }),
    fmt: Object.freeze({
      bytes: formatBytes,
      speed: formatSpeed,
      duration: formatDuration,
      eta: formatETA,
      timestamp: formatTimestamp,
      timeOnly: formatTimeOnly,
      effectiveLimit: formatEffectiveLimit,
    }),
    register,
    navigate,
    t,
    i18nKey,
    toast,
    showToast,
    showError,
    confirm: buildConfirmDialog,
    openAuthDialog,
    closeAuthDialog,
    formatBytes,
    formatSpeed,
    formatDuration,
    formatETA,
    formatTimestamp,
    formatTimeOnly,
    formatEffectiveLimit,
    formatErrorDetail,
    renderMessage,
    normalizeProtocol,
    formatProtocol,
    formatState,
    formatErrorKind,
    deriveTaskName,
    reconcileChildren,
    refreshAll,
    refreshCapabilities,
    reconnectTransports,
    beginSecretRotation,
    applySessionSecret,
    abortSecretRotation,
    getSSEStats: () => (sseClient ? sseClient.getStats() : state.sseStats),
    taxonomy: null,
  };

  globalThis.kakera = publicApi;

  if (typeof document !== "undefined") {
    if (document.readyState === "loading") {
      document.addEventListener("DOMContentLoaded", boot);
    } else {
      boot();
    }
  }
})();
