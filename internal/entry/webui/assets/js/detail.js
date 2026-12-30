(() => {
  "use strict";

  const kakera = globalThis.kakera;
  if (!kakera) return;

  const PROTOCOL_LABELS = Object.freeze({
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

  const ACTIVE_STATES = new Set(["active", "resolving", "verifying", "finalizing", "seeding"]);
  const STOPPED_STATES = new Set(["completed", "error", "removed"]);
  const FILE_EDIT_BLOCKED_STATES = new Set(["seeding", "verifying", "finalizing", "completed", "removed"]);
  const HOTSWAP_BLOCKED_STATES = new Set(["finalizing", "completed", "removed"]);
  const RELOCATE_BLOCKED_STATES = new Set(["finalizing", "verifying", "removed"]);
  const RELOCATE_AUTO_RESUME_REQUIRED_STATES = new Set(["active", "resolving", "seeding"]);
  const REDACTED_OPT_KEYS = new Set(["referer", "header", "proxy_override"]);
  const DETAIL_REFRESH_MS = 2000;
  const SCROLL_END_FALLBACK_MS = 150;
  const SCROLL_END_SAFETY_MS = 300;
  const DESKTOP_SPLIT_MIN_WIDTH = 1024;
  const DETAIL_MIN_BLOCK_SIZE = 320;

  const TABS = ["overview", "files", "uris", "servers", "peers", "trackers", "pieces", "options"];

  const dState = {
    open: false,
    taskId: "",
    activeTab: "overview",
    loading: false,
    manualRefreshing: false,
    notFound: false,
    error: null,
    task: null,
    servers: [],
    peers: [],
    trackers: [],
    optionsEffective: null,
    optionsOverrides: null,
    optionsDraft: new Map(),
    optionsCleared: new Set(),
    optionsSaving: false,
    filesDraftSelected: new Map(),
    filesDirty: false,
    filesSaving: false,
    hotswapUris: "",
    hotswapHeaders: "",
    hotswapSaving: false,
    hotswapError: null,
    relocateDir: "",
    relocateDirty: false,
    relocateMoveFiles: false,
    relocateAutoResume: true,
    relocateSaving: false,
    relocateError: null,
    reannouncing: false,
    actionBusy: false,
    tagInput: "",
    loadSeq: 0,
    drawerEpoch: 0,
    categorySeq: 0,
    tagsSeq: 0,
    filePrioritySeq: 0,
    filePrioritySeqByIndex: new Map(),
    filePriorityRollingBackIndex: null,
    renderDeferred: false,
    bodyScrolling: false,
    pendingScrollTopReset: false,
    localeVersion: 0,
    refreshTimer: null,
  };

  // Persistent shell DOM refs (mounted once on open, torn down only on close)
  let mountEl = null;
  let rootEl = null;
  let backdropEl = null;
  let drawerEl = null;
  let headerEl = null;
  let titleEl = null;
  let metaBadgesEl = null;
  let stateBadgeEl = null;
  let idChipEl = null;
  let unsavedBadgeEl = null;
  let refreshBtnEl = null;
  let closeBtnEl = null;
  let actionBarEl = null;
  let tabsBarEl = null;
  let bodyEl = null;

  let cachedActionSig = "";
  let cachedTabsSig = "";
  let tabBtnsById = new Map();
  let activeTabCtrl = null;
  let bodyPlaceholderMode = "";
  let bodyPlaceholderEl = null;
  let scrollEndTimer = null;
  let layoutRafId = null;
  let layoutRafScheduled = false;
  let layoutListenersActive = false;
  let layoutResizeObserver = null;

  function t(key, params, fallback) {
    return kakera.t(key, params, fallback);
  }

  function i18nKey(key) {
    return typeof kakera.i18nKey === "function" ? kakera.i18nKey(key) : key;
  }

  function localeSig() {
    let code = "en";
    if (kakera.state && typeof kakera.state.locale === "string" && kakera.state.locale) {
      code = kakera.state.locale;
    } else if (globalThis.kakeraI18n && typeof globalThis.kakeraI18n.getLocale === "function") {
      const loc = globalThis.kakeraI18n.getLocale();
      code = loc && typeof loc === "object" ? String(loc.code || "en") : String(loc || "en");
    }
    return code + ":" + String(dState.localeVersion);
  }

  function reconcileChildren(parent, desiredNodes) {
    if (!parent) return;
    if (typeof kakera.reconcileChildren === "function") {
      kakera.reconcileChildren(parent, desiredNodes);
      return;
    }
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
        if (!desiredSet.has(child) && typeof parent.removeChild === "function") {
          parent.removeChild(child);
        }
      }
      for (let i = 0; i < desired.length; i++) {
        const node = desired[i];
        const ref = parent.children[i] || null;
        if (ref !== node) {
          parent.insertBefore(node, ref);
        }
      }
      return;
    }
    if (typeof parent.replaceChildren === "function") {
      parent.replaceChildren(...desired);
    }
  }

  function setClass(el, className, active) {
    if (!el || !el.classList) return;
    if (typeof el.classList.toggle === "function") {
      el.classList.toggle(className, Boolean(active));
    } else if (active) {
      if (typeof el.classList.add === "function") el.classList.add(className);
    } else if (typeof el.classList.remove === "function") {
      el.classList.remove(className);
    }
  }

  function syncWorkspaceClass(isOpen) {
    if (typeof document === "undefined" || typeof document.getElementById !== "function") return;
    const ws = document.getElementById("tasks-workspace");
    if (ws) {
      setClass(ws, "has-detail", Boolean(isOpen));
    }
  }

  function readRootFontSizePx() {
    if (typeof globalThis === "undefined" || typeof globalThis.getComputedStyle !== "function") {
      return 16;
    }
    if (typeof document === "undefined" || !document.documentElement) return 16;
    try {
      const style = globalThis.getComputedStyle(document.documentElement);
      const raw = style ? parseFloat(style.fontSize) : NaN;
      return Number.isFinite(raw) && raw > 0 ? raw : 16;
    } catch (_) {
      return 16;
    }
  }

  function isDesktopSplitViewport() {
    if (typeof window === "undefined") return false;
    if (typeof window.matchMedia === "function") {
      try {
        return Boolean(window.matchMedia("(min-width: " + DESKTOP_SPLIT_MIN_WIDTH + "px)").matches);
      } catch (_) {
      }
    }
    return Number(window.innerWidth) >= DESKTOP_SPLIT_MIN_WIDTH;
  }

  function clearDesktopViewportFit() {
    if (!rootEl) return;
    if (rootEl.style && typeof rootEl.style.removeProperty === "function") {
      rootEl.style.removeProperty("--detail-sticky-top");
      rootEl.style.removeProperty("--detail-block-size");
    }
    setClass(rootEl, "detail-root--clipped-bottom", false);
  }

  function syncDesktopViewportFit() {
    if (!dState.open || !rootEl) return;
    if (typeof document === "undefined" || typeof window === "undefined") return;
    const docEl = document.documentElement;
    const vpH = Number((docEl && docEl.clientHeight) || window.innerHeight) || 0;
    if (!isDesktopSplitViewport() || vpH <= 0) {
      clearDesktopViewportFit();
      return;
    }
    const ws = typeof document.getElementById === "function" ? document.getElementById("tasks-workspace") : null;
    if (!ws || typeof ws.getBoundingClientRect !== "function") {
      clearDesktopViewportFit();
      return;
    }
    const wsRect = ws.getBoundingClientRect();
    if (!wsRect || !Number.isFinite(wsRect.top) || (wsRect.width === 0 && wsRect.height === 0)) {
      return;
    }

    const rem = readRootFontSizePx();
    const gap = Math.round(0.85 * rem);
    const topbar = typeof document.querySelector === "function" ? document.querySelector(".topbar") : null;
    const topbarRect = topbar && typeof topbar.getBoundingClientRect === "function"
      ? topbar.getBoundingClientRect()
      : null;
    const safeTopbarH = topbarRect && Number.isFinite(topbarRect.height) && topbarRect.height > 0
      ? topbarRect.height
      : 3.65 * rem;
    const stickyTop = Math.ceil(safeTopbarH + gap);
    const maxStickyH = Math.max(180, Math.floor(vpH - stickyTop - gap));
    const minH = Math.min(maxStickyH, DETAIL_MIN_BLOCK_SIZE);

    const scrollY = Number(window.scrollY !== undefined ? window.scrollY : window.pageYOffset) || 0;
    const wsDocTop = wsRect.top + scrollY;
    const initialAvailH = Math.floor(vpH - wsDocTop - gap);
    const baseH = Math.max(minH, Math.min(maxStickyH, initialAvailH));

    const tasksPane = typeof document.getElementById === "function" ? document.getElementById("tasks-mount") : null;
    const tasksRect = tasksPane && typeof tasksPane.getBoundingClientRect === "function"
      ? tasksPane.getBoundingClientRect()
      : null;
    const tasksH = tasksRect && Number.isFinite(tasksRect.height) && tasksRect.height > 0
      ? Math.ceil(tasksRect.height)
      : 0;
    const effectivePaneH = Math.max(tasksH, baseH);
    const effectivePaneBottom = wsRect.top + effectivePaneH;

    const currentTop = Math.max(stickyTop, wsRect.top);
    const visibleBottom = Math.min(vpH - gap, effectivePaneBottom);
    const maxAllowedH = Math.min(maxStickyH, effectivePaneH);
    const targetH = Math.max(minH, Math.min(maxAllowedH, Math.floor(visibleBottom - currentTop)));

    if (rootEl.style && typeof rootEl.style.setProperty === "function") {
      const nextTopVal = stickyTop + "px";
      const nextHeightVal = targetH + "px";
      const prevTopVal = typeof rootEl.style.getPropertyValue === "function"
        ? rootEl.style.getPropertyValue("--detail-sticky-top")
        : "";
      const prevHeightVal = typeof rootEl.style.getPropertyValue === "function"
        ? rootEl.style.getPropertyValue("--detail-block-size")
        : "";
      if (prevTopVal !== nextTopVal) {
        rootEl.style.setProperty("--detail-sticky-top", nextTopVal);
      }
      if (prevHeightVal !== nextHeightVal) {
        rootEl.style.setProperty("--detail-block-size", nextHeightVal);
      }
    }
    setClass(rootEl, "detail-root--clipped-bottom", currentTop + targetH > vpH - 1);
  }

  function scheduleDesktopViewportFit() {
    if (!dState.open || !rootEl) return;
    if (typeof globalThis !== "undefined" && typeof globalThis.requestAnimationFrame === "function") {
      if (layoutRafScheduled) return;
      layoutRafScheduled = true;
      layoutRafId = globalThis.requestAnimationFrame(() => {
        layoutRafScheduled = false;
        layoutRafId = null;
        syncDesktopViewportFit();
      });
      if (!layoutRafScheduled) {
        layoutRafId = null;
      }
      return;
    }
    syncDesktopViewportFit();
  }

  function startLayoutObservers() {
    if (typeof window !== "undefined" && typeof window.addEventListener === "function" && !layoutListenersActive) {
      window.addEventListener("scroll", scheduleDesktopViewportFit, { passive: true });
      window.addEventListener("resize", scheduleDesktopViewportFit, { passive: true });
      layoutListenersActive = true;
    }
    if (!layoutResizeObserver && typeof ResizeObserver === "function" && typeof document !== "undefined") {
      try {
        layoutResizeObserver = new ResizeObserver(scheduleDesktopViewportFit);
        const targets = [
          typeof document.querySelector === "function" ? document.querySelector(".topbar") : null,
          typeof document.getElementById === "function" ? document.getElementById("alert-banner") : null,
          typeof document.querySelector === "function" ? document.querySelector("#view-tasks .stats-grid") : null,
          typeof document.getElementById === "function" ? document.getElementById("add-panel") : null,
          typeof document.getElementById === "function" ? document.getElementById("tasks-mount") : null,
        ];
        for (let i = 0; i < targets.length; i++) {
          if (targets[i]) layoutResizeObserver.observe(targets[i]);
        }
      } catch (_) {
        layoutResizeObserver = null;
      }
    }
    syncDesktopViewportFit();
  }

  function stopLayoutObservers() {
    if (layoutRafId !== null && typeof globalThis !== "undefined" && typeof globalThis.cancelAnimationFrame === "function") {
      globalThis.cancelAnimationFrame(layoutRafId);
    }
    layoutRafId = null;
    layoutRafScheduled = false;
    if (layoutListenersActive && typeof window !== "undefined" && typeof window.removeEventListener === "function") {
      window.removeEventListener("scroll", scheduleDesktopViewportFit);
      window.removeEventListener("resize", scheduleDesktopViewportFit);
    }
    layoutListenersActive = false;
    if (layoutResizeObserver) {
      try {
        layoutResizeObserver.disconnect();
      } catch (_) {
      }
      layoutResizeObserver = null;
    }
  }

  function emitDetailActive(id) {
    if (kakera.bus && typeof kakera.bus.emit === "function") {
      kakera.bus.emit("detail:active", { id: String(id || "") });
    }
  }

  function renderErrorDescriptor(desc) {
    if (!desc) return "";
    if (typeof desc === "string") return desc;
    const params = desc.params ? Object.assign({}, desc.params) : {};
    if (desc.err && params.message === undefined) {
      params.message = typeof kakera.formatErrorDetail === "function"
        ? kakera.formatErrorDetail(desc.err)
        : String((desc.err && desc.err.message) || desc.err || "");
    }
    if (typeof kakera.renderMessage === "function") {
      return kakera.renderMessage({ key: desc.key, params, fallback: desc.fallback });
    }
    if (desc.key) {
      return t(desc.key, params, desc.fallback !== undefined ? desc.fallback : desc.key);
    }
    return desc.fallback !== undefined ? String(desc.fallback) : "";
  }

  function makeEl(tag, className, text) {
    const el = document.createElement(tag);
    if (className) el.className = className;
    if (text !== undefined && text !== null) el.textContent = String(text);
    return el;
  }

  function getTaskOptions() {
    return globalThis.kakeraTaskOptions || null;
  }

  function copyText(text) {
    if (!text) return;
    if (typeof navigator !== "undefined" && navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
      navigator.clipboard.writeText(String(text)).then(
        () => kakera.showToast("toast.copied", null, "success", "Copied to clipboard."),
        () => kakera.showToast("toast.copyFailed", null, "error", "Copy failed.")
      );
    } else {
      kakera.showToast("toast.copyFailed", null, "error", "Copy failed.");
    }
  }

  function stopRefreshTimer() {
    if (dState.refreshTimer !== null) {
      clearInterval(dState.refreshTimer);
      dState.refreshTimer = null;
    }
  }

  function clearScrollEndTimer() {
    if (scrollEndTimer !== null) {
      clearTimeout(scrollEndTimer);
      scrollEndTimer = null;
    }
  }

  function hasNativeScrollEnd() {
    return typeof globalThis !== "undefined" && "onscrollend" in globalThis;
  }

  function onBodyScrollEnd() {
    clearScrollEndTimer();
    if (!dState.bodyScrolling) return;
    dState.bodyScrolling = false;
    flushDeferredRenderIfSafe();
  }

  function isCurrentDrawer(epoch, targetTaskId) {
    return dState.open && !dState.notFound && dState.drawerEpoch === epoch && dState.taskId === targetTaskId;
  }

  function isNodeInsideDrawer(node) {
    if (!node || !drawerEl) return false;
    if (node === drawerEl) return true;
    if (typeof drawerEl.contains === "function") {
      return Boolean(drawerEl.contains(node));
    }
    let cur = node;
    while (cur) {
      if (cur === drawerEl) return true;
      cur = cur.parentNode || null;
    }
    if (typeof node.closest === "function") {
      return Boolean(node.closest(".detail-drawer"));
    }
    return false;
  }

  function hasDrawerTextSelection() {
    if (typeof document === "undefined" || !drawerEl) return false;
    let sel = null;
    if (typeof document.getSelection === "function") {
      sel = document.getSelection();
    } else if (typeof globalThis !== "undefined" && typeof globalThis.getSelection === "function") {
      sel = globalThis.getSelection();
    }
    if (!sel || sel.isCollapsed || !sel.rangeCount) return false;
    const text = typeof sel.toString === "function" ? sel.toString() : "";
    if (!text) return false;
    return isNodeInsideDrawer(sel.anchorNode) || isNodeInsideDrawer(sel.focusNode);
  }

  function isDrawerInteractiveFocus() {
    if (typeof document === "undefined" || !document.activeElement) return false;
    const active = document.activeElement;
    if (active.isConnected === false) return false;
    if (!isNodeInsideDrawer(active)) return false;
    const tag = String(active.tagName || "").toUpperCase();
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || active.isContentEditable) {
      return true;
    }
    if (typeof active.getAttribute === "function" && active.getAttribute("data-detail-relocate-submit") === "true") {
      return true;
    }
    if (typeof active.closest === "function") {
      return Boolean(active.closest('[data-detail-relocate="true"], [data-detail-taxonomy="true"]'));
    }
    let cur = active;
    while (cur && cur !== drawerEl) {
      if (
        typeof cur.getAttribute === "function" &&
        (cur.getAttribute("data-detail-relocate") === "true" || cur.getAttribute("data-detail-taxonomy") === "true")
      ) {
        return true;
      }
      cur = cur.parentNode || null;
    }
    return false;
  }

  function shouldDeferDrawerRender() {
    if (dState.bodyScrolling || hasDrawerTextSelection()) return true;
    if (isDrawerInteractiveFocus()) return true;
    if (dState.activeTab === "overview" && dState.relocateSaving) return true;
    if (dState.activeTab === "options" && dState.optionsSaving) return true;
    if (dState.activeTab === "files" && dState.filesSaving) return true;
    if (dState.activeTab === "uris" && dState.hotswapSaving) return true;
    return false;
  }

  function flushDeferredRenderIfSafe() {
    if (dState.open && !dState.notFound && dState.renderDeferred && !shouldDeferDrawerRender()) {
      dState.renderDeferred = false;
      renderDrawer();
    }
  }

  function startRefreshTimer() {
    stopRefreshTimer();
    dState.refreshTimer = setInterval(() => {
      if (!dState.open || dState.notFound || !dState.taskId || (typeof document !== "undefined" && document.hidden)) return;
      flushDeferredRenderIfSafe();
      if (dState.task && STOPPED_STATES.has(dState.task.state)) return;
      if (shouldDeferDrawerRender()) return;
      if (dState.activeTab === "overview" && dState.relocateDirty) return;
      if (dState.activeTab === "options" && (dState.optionsDraft.size > 0 || dState.optionsCleared.size > 0)) return;
      if (dState.activeTab === "files" && dState.filesDirty) return;
      if (dState.activeTab === "uris" && (dState.hotswapUris || dState.hotswapHeaders)) return;
      loadTaskDetail(true);
    }, DETAIL_REFRESH_MS);
  }

  function supersedeTaskDetailLoad() {
    dState.loadSeq++;
    dState.manualRefreshing = false;
    if (refreshBtnEl) refreshBtnEl.disabled = false;
  }

  function invalidateDrawerAsyncState() {
    dState.loadSeq++;
    dState.drawerEpoch++;
    dState.categorySeq++;
    dState.tagsSeq++;
    dState.filePrioritySeq++;
    dState.filePrioritySeqByIndex = new Map();
    dState.filePriorityRollingBackIndex = null;
    dState.actionBusy = false;
    dState.manualRefreshing = false;
    if (refreshBtnEl) refreshBtnEl.disabled = false;
    dState.renderDeferred = false;
  }

  function findDescendant(root, pred) {
    if (!root) return null;
    if (pred(root)) return root;
    const kids = root.children;
    if (!kids) return null;
    for (let i = 0; i < kids.length; i++) {
      const hit = findDescendant(kids[i], pred);
      if (hit) return hit;
    }
    return null;
  }

  function syncActionBarDisabled() {
    if (!actionBarEl || !actionBarEl.children) return;
    const disabled = Boolean(dState.actionBusy);
    for (let i = 0; i < actionBarEl.children.length; i++) {
      const child = actionBarEl.children[i];
      if (child && String(child.tagName || "").toUpperCase() === "BUTTON") {
        child.disabled = disabled;
      }
    }
  }

  function rollbackMutationRender(sourceEl, fallbackSyncFn) {
    const active = typeof document !== "undefined" ? document.activeElement : null;
    const activeIsSource = Boolean(active && sourceEl && active === sourceEl);
    if (!shouldDeferDrawerRender() || activeIsSource) {
      renderDrawer();
      return;
    }
    dState.renderDeferred = true;
    if (typeof fallbackSyncFn === "function" && drawerEl) {
      fallbackSyncFn(drawerEl);
    }
  }

  function resetDrafts() {
    dState.optionsDraft = new Map();
    dState.optionsCleared = new Set();
    dState.optionsSaving = false;
    dState.filesDraftSelected = new Map();
    dState.filesDirty = false;
    dState.filesSaving = false;
    dState.hotswapUris = "";
    dState.hotswapHeaders = "";
    dState.hotswapSaving = false;
    dState.hotswapError = null;
    dState.relocateDir = "";
    dState.relocateDirty = false;
    dState.relocateMoveFiles = false;
    dState.relocateAutoResume = true;
    dState.relocateSaving = false;
    dState.relocateError = null;
    dState.reannouncing = false;
    dState.actionBusy = false;
    dState.manualRefreshing = false;
    dState.tagInput = "";
    dState.categorySeq++;
    dState.tagsSeq++;
    dState.filePrioritySeq++;
    dState.filePrioritySeqByIndex = new Map();
    dState.filePriorityRollingBackIndex = null;
    dState.renderDeferred = false;
  }

  function seedFilesDraftSelected(files) {
    dState.filesDraftSelected = new Map();
    if (!Array.isArray(files)) return;
    for (let i = 0; i < files.length; i++) {
      if (files[i]) {
        dState.filesDraftSelected.set(files[i].index, Boolean(files[i].selected));
      }
    }
  }

  function isFileDraftSelected(file) {
    if (!file) return false;
    return dState.filesDraftSelected.has(file.index)
      ? Boolean(dState.filesDraftSelected.get(file.index))
      : Boolean(file.selected);
  }

  function openDrawer(taskId) {
    const id = String(taskId || "").trim();
    if (!id) return;
    const isSame = dState.open && !dState.notFound && dState.taskId === id;
    dState.open = true;
    dState.taskId = id;
    dState.notFound = false;
    dState.error = null;
    if (!isSame) {
      dState.drawerEpoch++;
      dState.activeTab = "overview";
      dState.loading = false;
      dState.task = kakera.state.tasksById.get(id) || null;
      dState.servers = [];
      dState.peers = [];
      dState.trackers = [];
      dState.optionsEffective = null;
      dState.optionsOverrides = null;
      resetDrafts();
      if (dState.task && Array.isArray(dState.task.files)) {
        seedFilesDraftSelected(dState.task.files);
      }
      if (dState.task && typeof dState.task.dir === "string") {
        dState.relocateDir = dState.task.dir;
      }
      dState.pendingScrollTopReset = true;
      activeTabCtrl = null;
      bodyPlaceholderMode = "";
      bodyPlaceholderEl = null;
      if (tabsBarEl) {
        tabsBarEl.scrollLeft = 0;
      }
    }
    syncWorkspaceClass(true);
    emitDetailActive(dState.taskId);
    renderDrawer();
    syncDesktopViewportFit();
    loadTaskDetail(false);
    startRefreshTimer();
  }

  function closeDrawer() {
    dState.open = false;
    dState.taskId = "";
    dState.loading = false;
    dState.notFound = false;
    dState.error = null;
    dState.bodyScrolling = false;
    dState.pendingScrollTopReset = false;
    clearScrollEndTimer();
    stopLayoutObservers();
    invalidateDrawerAsyncState();
    stopRefreshTimer();
    syncWorkspaceClass(false);
    emitDetailActive("");
    if (mountEl) {
      mountEl.replaceChildren();
    }
    rootEl = null;
    backdropEl = null;
    drawerEl = null;
    headerEl = null;
    titleEl = null;
    metaBadgesEl = null;
    stateBadgeEl = null;
    idChipEl = null;
    unsavedBadgeEl = null;
    refreshBtnEl = null;
    closeBtnEl = null;
    actionBarEl = null;
    tabsBarEl = null;
    bodyEl = null;
    cachedActionSig = "";
    cachedTabsSig = "";
    tabBtnsById.clear();
    activeTabCtrl = null;
    bodyPlaceholderMode = "";
    bodyPlaceholderEl = null;
  }

  async function loadTaskDetail(silent) {
    if (!dState.open || !dState.taskId) return;
    const seq = ++dState.loadSeq;
    const id = dState.taskId;
    const encId = encodeURIComponent(id);

    if (!silent) {
      dState.manualRefreshing = true;
      if (refreshBtnEl) refreshBtnEl.disabled = true;
      // Only show "Loading..." placeholder on initial load when no task is loaded yet.
      if (!dState.task) {
        dState.loading = true;
        renderDrawer();
      }
    }

    try {
      const dto = await kakera.apiFetch("/kakera/api/v1/tasks/" + encId);
      if (seq !== dState.loadSeq || !dState.open) return;
      dState.task = dto;
      dState.notFound = false;
      dState.error = null;
      dState.loading = false;

      if (!dState.filesDirty && Array.isArray(dto.files)) {
        seedFilesDraftSelected(dto.files);
      }
      if (!dState.relocateDirty) {
        dState.relocateDir = typeof dto.dir === "string" ? dto.dir : "";
      }

      const proto = kakera.normalizeProtocol(dto.protocol, dto);
      const isBT = proto === "bt";
      const subFetches = [];

      if (dState.activeTab === "options" || !dState.optionsEffective) {
        subFetches.push(
          kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/options")
            .then((res) => {
              if (seq !== dState.loadSeq) return;
              dState.optionsEffective = res && res.effective ? res.effective : {};
              dState.optionsOverrides = res && res.overrides ? res.overrides : {};
            })
            .catch(() => {})
        );
      }
      if (!isBT && dState.activeTab === "servers") {
        subFetches.push(
          kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/servers")
            .then((res) => {
              if (seq !== dState.loadSeq) return;
              dState.servers = res && Array.isArray(res.servers) ? res.servers : [];
            })
            .catch(() => {})
        );
      }
      if (isBT && dState.activeTab === "peers") {
        subFetches.push(
          kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/peers")
            .then((res) => {
              if (seq !== dState.loadSeq) return;
              dState.peers = res && Array.isArray(res.peers) ? res.peers : [];
            })
            .catch(() => {})
        );
      }
      if (isBT && dState.activeTab === "trackers") {
        subFetches.push(
          kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/trackers")
            .then((res) => {
              if (seq !== dState.loadSeq) return;
              dState.trackers = res && Array.isArray(res.trackers) ? res.trackers : [];
            })
            .catch(() => {})
        );
      }

      if (subFetches.length > 0) {
        await Promise.all(subFetches);
      }
      if (seq !== dState.loadSeq || !dState.open) return;
      dState.manualRefreshing = false;
      if (refreshBtnEl) refreshBtnEl.disabled = false;
      if (shouldDeferDrawerRender()) {
        dState.renderDeferred = true;
        return;
      }
      renderDrawer();
    } catch (err) {
      if (seq !== dState.loadSeq || !dState.open) return;
      dState.loading = false;
      dState.manualRefreshing = false;
      if (refreshBtnEl) refreshBtnEl.disabled = false;
      if (err && err.status === 404) {
        dState.notFound = true;
        dState.task = null;
        invalidateDrawerAsyncState();
        stopRefreshTimer();
        renderDrawer();
      } else {
        dState.error = { key: i18nKey("detail.loadFailed"), err, fallback: "Failed to load task details." };
        if (dState.task && shouldDeferDrawerRender()) {
          dState.renderDeferred = true;
        } else {
          renderDrawer();
        }
      }
    }
  }

  function finiteNum(val) {
    const n = Number(val);
    return Number.isFinite(n) ? n : 0;
  }

  function decodeBitfield(hexStr, totalPieces) {
    const bits = [];
    const clean = String(hexStr || "").trim();
    const maxPieces = finiteNum(totalPieces);
    if (!clean || maxPieces <= 0) return bits;
    for (let i = 0; i < clean.length && bits.length < maxPieces; i += 2) {
      const byte = Number.parseInt(clean.slice(i, i + 2), 16);
      if (!Number.isFinite(byte)) break;
      for (let b = 7; b >= 0 && bits.length < maxPieces; b--) {
        bits.push(((byte >> b) & 1) === 1);
      }
    }
    return bits;
  }

  function formatPiecePct(completed, total) {
    const n = finiteNum(total);
    const c = finiteNum(completed);
    if (n <= 0 || c <= 0) return "0";
    if (c >= n) return "100";
    return Math.min(99.9, Math.floor((c / n) * 1000) / 10).toFixed(1);
  }

  function computeProgressPct(completed, total, completedFallback) {
    const n = finiteNum(total);
    const c = finiteNum(completed);
    if (n <= 0) return completedFallback ? 100 : 0;
    if (c <= 0) return 0;
    if (c >= n) return 100;
    return Math.min(99.9, Math.floor((c / n) * 1000) / 10);
  }

  function formatProgressPct(completed, total, completedFallback) {
    const n = finiteNum(total);
    const c = finiteNum(completed);
    if (n <= 0) return completedFallback ? "100" : "0";
    return formatPiecePct(c, n);
  }

  function bitfieldProgressPct(hexStr, totalPieces) {
    const clean = String(hexStr || "").trim();
    if (!clean) return "0";
    const parsedLimit = finiteNum(totalPieces);
    const limit = parsedLimit > 0 ? parsedLimit : 0;
    let total = 0;
    let set = 0;
    for (let i = 0; i < clean.length; i++) {
      const nibble = Number.parseInt(clean[i], 16);
      if (!Number.isFinite(nibble)) continue;
      for (let b = 3; b >= 0; b--) {
        if (limit > 0 && total >= limit) break;
        total++;
        if (((nibble >> b) & 1) === 1) set++;
      }
      if (limit > 0 && total >= limit) break;
    }
    const denom = limit > 0 ? limit : total;
    return formatPiecePct(set, denom);
  }

  function compressZeroBasedIndices(indices) {
    const sorted = Array.from(new Set(indices)).sort((a, b) => a - b);
    if (sorted.length === 0) return "";
    const ranges = [];
    let start = sorted[0];
    let prev = sorted[0];
    for (let i = 1; i < sorted.length; i++) {
      if (sorted[i] === prev + 1) {
        prev = sorted[i];
      } else {
        ranges.push(start === prev ? String(start) : start + "-" + prev);
        start = sorted[i];
        prev = sorted[i];
      }
    }
    ranges.push(start === prev ? String(start) : start + "-" + prev);
    return ranges.join(",");
  }

  function isLiveRecording(task) {
    if (!task) return false;
    const proto = kakera.normalizeProtocol(task.protocol, task);
    const total = Number(task.progress && task.progress.total_length) || 0;
    return (proto === "hls" || proto === "dash") && task.state === "active" && total === 0;
  }

  function stateBadgeTone(st) {
    if (st === "active" || st === "resolving" || st === "seeding") return "badge-active";
    if (st === "completed") return "badge-ok";
    if (st === "error") return "badge-err";
    if (st === "paused" || st === "pending" || st === "verifying" || st === "finalizing") return "badge-warn";
    return "badge-muted";
  }

  async function runDetailAction(action) {
    if (dState.actionBusy) return;
    const task = dState.task;
    if (!task || !task.id) return;
    const targetTaskId = task.id;
    const epoch = dState.drawerEpoch;
    const encId = encodeURIComponent(targetTaskId);
    const name = kakera.deriveTaskName(task);

    dState.actionBusy = true;
    syncActionBarDisabled();

    try {
      if (action === "pause") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/pause", { method: "POST" });
        kakera.showToast("detail.actionSuccess", null, "success");
      } else if (action === "forcePause") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/pause?force=true", { method: "POST" });
        kakera.showToast("detail.actionSuccess", null, "success");
      } else if (action === "resume" || action === "retry") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/resume", { method: "POST" });
        kakera.showToast("detail.actionSuccess", null, "success");
      } else if (action === "recheck") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/recheck", { method: "POST" });
        kakera.showToast("toast.recheckStarted", null, "info");
      } else if (action === "finish") {
        try {
          await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/finish", { method: "POST" });
          kakera.showToast("toast.finishRecordingStarted", null, "info");
        } catch (err) {
          if (err && (err.status === 409 || err.status === 400)) {
            kakera.showToast("toast.finishRecordingNotLive", null, "warn");
          } else {
            kakera.showError("toast.finishRecordingFailed", null, err);
          }
          return;
        }
      } else if (action === "remove" || action === "forceRemove" || action === "removeResult" || action === "purge") {
        const cfgMap = {
          remove: { titleKey: "detail.confirm.removeTitle", messageKey: "detail.confirm.removeMessage", confirmKey: "detail.action.remove", qs: "" },
          forceRemove: { titleKey: "detail.confirm.forceRemoveTitle", messageKey: "detail.confirm.forceRemoveMessage", confirmKey: "detail.action.forceRemove", qs: "force=true" },
          removeResult: { titleKey: "detail.confirm.removeResultTitle", messageKey: "detail.confirm.removeResultMessage", confirmKey: "detail.action.removeResult", qs: "purge=true&only_if_stopped=true" },
          purge: { titleKey: "detail.confirm.purgeTitle", messageKey: "detail.confirm.purgeMessage", confirmKey: "detail.action.purge", qs: "purge=true" },
        };
        const cfg = cfgMap[action];
        const res = await kakera.confirm({
          titleKey: cfg.titleKey,
          messageKey: cfg.messageKey,
          messageParams: { name },
          confirmKey: cfg.confirmKey,
          danger: true,
          showDeleteFiles: true,
        });
        if (!res || !res.confirmed) return;
        if (!isCurrentDrawer(epoch, targetTaskId)) return;
        const params = new URLSearchParams(cfg.qs);
        if (res.deleteFiles) params.set("delete_files", "true");
        const query = params.toString() ? "?" + params.toString() : "";
        const delResp = await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + query, { method: "DELETE" });
        if (delResp && Array.isArray(delResp.warnings) && delResp.warnings.length > 0) {
          kakera.showToast("toast.deleteFilesWarnings", { warnings: delResp.warnings.join("; ") }, "warn");
        } else {
          kakera.showToast("detail.actionSuccess", null, "success");
        }
        if (action === "removeResult" || action === "purge") {
          if (isCurrentDrawer(epoch, targetTaskId)) {
            closeDrawer();
          }
          kakera.refreshAll(true);
          return;
        }
      }
      kakera.refreshAll(true);
      if (isCurrentDrawer(epoch, targetTaskId)) {
        loadTaskDetail(true);
      }
    } catch (err) {
      if (action === "recheck") {
        kakera.showError("toast.recheckFailed", null, err);
      } else {
        kakera.showError("error.actionFailed", { method: action }, err);
      }
    } finally {
      if (dState.drawerEpoch === epoch) {
        dState.actionBusy = false;
        syncActionBarDisabled();
      }
    }
  }

  // =========================================================================
  // Persistent Shell (Mount Once on Open, Tear Down Only on Close)
  // =========================================================================
  function ensureShell() {
    if (!mountEl) return false;
    if (rootEl && rootEl.parentNode === mountEl) return true;

    rootEl = makeEl("div", "detail-root detail-open");

    backdropEl = makeEl("div", "detail-backdrop");
    backdropEl.addEventListener("click", (ev) => {
      if (ev.target === backdropEl) closeDrawer();
    });

    drawerEl = document.createElement("aside");
    drawerEl.className = "detail-drawer";
    drawerEl.setAttribute("role", "dialog");
    drawerEl.setAttribute("aria-modal", "false");
    drawerEl.setAttribute("aria-label", t("detail.dialogAriaLabel", null, "Task details"));
    drawerEl.addEventListener("focusout", (ev) => {
      if (!dState.open || !dState.renderDeferred) return;
      const nextTarget = ev && ev.relatedTarget ? ev.relatedTarget : null;
      if (!nextTarget || isNodeInsideDrawer(nextTarget)) return;
      Promise.resolve().then(flushDeferredRenderIfSafe);
    });

    // Header
    headerEl = makeEl("div", "detail-header");
    const headLeft = makeEl("div", "detail-header-title");
    titleEl = makeEl("h3", "detail-title", "");
    metaBadgesEl = makeEl("div", "detail-header-badges");
    stateBadgeEl = makeEl("span", "badge badge-state badge-muted", "");
    idChipEl = makeEl("button", "detail-id-chip table-mono", "");
    idChipEl.type = "button";
    idChipEl.addEventListener("click", () => copyText(dState.taskId));
    unsavedBadgeEl = makeEl("span", "badge badge-warn", "");
    headLeft.append(titleEl, metaBadgesEl);

    const headRight = makeEl("div", "detail-header-actions");
    refreshBtnEl = makeEl("button", "btn btn-secondary btn-sm", "");
    refreshBtnEl.type = "button";
    refreshBtnEl.addEventListener("click", () => loadTaskDetail(false));

    closeBtnEl = makeEl("button", "btn btn-ghost btn-sm", "");
    closeBtnEl.type = "button";
    closeBtnEl.addEventListener("click", closeDrawer);

    headRight.append(refreshBtnEl, closeBtnEl);
    headerEl.append(headLeft, headRight);

    // Action bar
    actionBarEl = makeEl("div", "detail-action-bar");

    // Tabs bar
    tabsBarEl = makeEl("div", "detail-tabs");
    tabsBarEl.setAttribute("role", "tablist");

    // Scrollable body
    bodyEl = makeEl("div", "detail-body");
    bodyEl.setAttribute("role", "tabpanel");
    bodyEl.addEventListener("scroll", () => {
      dState.bodyScrolling = true;
      clearScrollEndTimer();
      const delay = hasNativeScrollEnd() ? SCROLL_END_SAFETY_MS : SCROLL_END_FALLBACK_MS;
      scrollEndTimer = setTimeout(onBodyScrollEnd, delay);
    }, { passive: true });
    if (hasNativeScrollEnd()) {
      bodyEl.addEventListener("scrollend", onBodyScrollEnd, { passive: true });
    }

    drawerEl.append(headerEl, actionBarEl, tabsBarEl, bodyEl);
    rootEl.append(backdropEl, drawerEl);
    mountEl.replaceChildren(rootEl);

    cachedActionSig = "";
    cachedTabsSig = "";
    tabBtnsById.clear();
    activeTabCtrl = null;
    bodyPlaceholderMode = "";
    bodyPlaceholderEl = null;
    startLayoutObservers();
    return true;
  }

  function syncUnsavedBadge() {
    if (!metaBadgesEl) return;
    if (!dState.task || dState.notFound) {
      reconcileChildren(metaBadgesEl, []);
      return;
    }
    const hasAnyUnsaved = dState.filesDirty || (dState.optionsDraft.size + dState.optionsCleared.size > 0);
    if (hasAnyUnsaved) {
      unsavedBadgeEl.textContent = t("detail.unsavedChanges", null, "Unsaved changes");
      reconcileChildren(metaBadgesEl, [stateBadgeEl, idChipEl, unsavedBadgeEl]);
    } else {
      reconcileChildren(metaBadgesEl, [stateBadgeEl, idChipEl]);
    }
  }

  function syncHeader(task) {
    if (!drawerEl) return;
    drawerEl.setAttribute("aria-label", t("detail.dialogAriaLabel", null, "Task details"));
    titleEl.textContent = task ? kakera.deriveTaskName(task) : dState.taskId;
    refreshBtnEl.textContent = t("detail.refresh", null, "Refresh");
    refreshBtnEl.title = t("detail.refreshTitle", null, "Refresh task details");
    refreshBtnEl.disabled = Boolean(dState.manualRefreshing);
    closeBtnEl.textContent = t("detail.close", null, "Close");
    closeBtnEl.setAttribute("aria-label", t("detail.closeAriaLabel", null, "Close task details"));

    if (task && !dState.notFound) {
      stateBadgeEl.className = "badge badge-state " + stateBadgeTone(task.state);
      stateBadgeEl.textContent = kakera.formatState(task.state);
      idChipEl.textContent = dState.taskId;
      idChipEl.title = t("detail.copyId", null, "Copy ID");
      syncUnsavedBadge();
    } else {
      reconcileChildren(metaBadgesEl, []);
    }
  }

  function syncActionBar(task) {
    if (!actionBarEl) return;
    if (!task || dState.notFound) {
      cachedActionSig = "";
      actionBarEl.classList.add("hidden");
      reconcileChildren(actionBarEl, []);
      return;
    }

    const actions = [];
    if (task.state === "active" || task.state === "resolving" || task.state === "pending") {
      actions.push({ label: t("detail.action.pause", null, "Pause"), cls: "btn-secondary", action: "pause" });
      actions.push({ label: t("detail.action.forcePause", null, "Force Pause"), cls: "btn-ghost", action: "forcePause" });
    }
    if (task.state === "paused") {
      actions.push({ label: t("detail.action.resume", null, "Resume"), cls: "btn-primary", action: "resume" });
    }
    if (task.state === "error") {
      actions.push({ label: t("detail.action.retry", null, "Retry"), cls: "btn-primary", action: "retry" });
    }
    if (isLiveRecording(task)) {
      actions.push({ label: t("detail.action.finishRecording", null, "Finish Recording"), cls: "btn-secondary", action: "finish" });
    }
    if (task.state === "completed" || task.state === "paused" || task.state === "error" || task.state === "seeding") {
      actions.push({ label: t("detail.action.recheck", null, "Recheck"), cls: "btn-ghost", action: "recheck" });
    }
    if (STOPPED_STATES.has(task.state)) {
      actions.push({ label: t("detail.action.removeResult", null, "Remove Result"), cls: "btn-danger", action: "removeResult" });
    } else if (task.state !== "finalizing") {
      actions.push({ label: t("detail.action.remove", null, "Remove"), cls: "btn-danger", action: "remove" });
      actions.push({ label: t("detail.action.forceRemove", null, "Force Remove"), cls: "btn-ghost", action: "forceRemove" });
      actions.push({ label: t("detail.action.purge", null, "Purge"), cls: "btn-danger", action: "purge" });
    }

    const sig = actions.map((a) => a.action).join(",") + "|" + localeSig();
    setClass(actionBarEl, "hidden", actions.length === 0);

    if (sig !== cachedActionSig) {
      const nodes = [];
      for (let i = 0; i < actions.length; i++) {
        const spec = actions[i];
        const b = makeEl("button", "btn btn-sm " + spec.cls, spec.label);
        b.type = "button";
        b.disabled = Boolean(dState.actionBusy);
        b.setAttribute("data-detail-action", spec.action);
        b.addEventListener("click", () => runDetailAction(spec.action));
        nodes.push(b);
      }
      reconcileChildren(actionBarEl, nodes);
      cachedActionSig = sig;
    }
    syncActionBarDisabled();
  }

  function syncTabsBar(task, isBT) {
    if (!tabsBarEl) return;
    if (!task || dState.notFound) {
      cachedTabsSig = "";
      tabBtnsById.clear();
      tabsBarEl.classList.add("hidden");
      reconcileChildren(tabsBarEl, []);
      return;
    }

    const visibleTabs = TABS.filter((tabId) => {
      if (tabId === "peers" || tabId === "trackers") return isBT;
      if (tabId === "servers") return !isBT;
      return true;
    });
    if (!visibleTabs.includes(dState.activeTab)) {
      dState.activeTab = "overview";
      dState.pendingScrollTopReset = true;
    }

    tabsBarEl.classList.remove("hidden");
    tabsBarEl.setAttribute("aria-label", t("detail.tabsAriaLabel", null, "Task detail sections"));

    const sig = (isBT ? "bt" : "nonbt") + "|" + localeSig();
    if (sig !== cachedTabsSig) {
      const btns = [];
      tabBtnsById.clear();
      for (let i = 0; i < visibleTabs.length; i++) {
        const tabId = visibleTabs[i];
        const btn = makeEl("button", "detail-tab", t("detail.tab." + tabId, null, tabId));
        btn.type = "button";
        btn.setAttribute("role", "tab");
        btn.setAttribute("data-detail-tab", tabId);
        btn.addEventListener("click", () => {
          if (dState.activeTab === tabId) return;
          dState.activeTab = tabId;
          dState.pendingScrollTopReset = true;
          renderDrawer();
          loadTaskDetail(true);
        });
        tabBtnsById.set(tabId, btn);
        btns.push(btn);
      }
      reconcileChildren(tabsBarEl, btns);
      cachedTabsSig = sig;
    }

    tabBtnsById.forEach((btn, tabId) => {
      const active = dState.activeTab === tabId;
      setClass(btn, "active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
    });
  }

  // =========================================================================
  // Tab 1: Overview Controller (Mount Once + Patch In-Place + Live SSE Patch)
  // =========================================================================
  function createTaxonomySection() {
    const box = makeEl("section", "detail-card detail-taxonomy-editor");
    box.setAttribute("data-detail-taxonomy", "true");
    const titleNode = makeEl("h4", "detail-card-title", t("detail.taxonomy.title", null, "Category & Tags"));
    const lockedNotice = makeEl("div", "detail-notice", t("detail.taxonomy.lockedFinalizing", null, "Category and tags cannot be modified while finalizing."));
    const taxonomyEditor = makeEl("div", "detail-taxonomy-grid");

    // Category field
    const catField = makeEl("div", "field");
    const catLbl = makeEl("label", "field-label", t("detail.taxonomy.categoryLabel", null, "Category"));
    catLbl.setAttribute("for", "detail-category-select");
    const catSel = document.createElement("select");
    catSel.id = "detail-category-select";
    catSel.className = "select-control";
    catSel.addEventListener("change", async () => {
      const curTask = dState.task;
      if (!curTask || !curTask.id) return;
      const nextCat = catSel.value || null;
      const targetTaskId = curTask.id;
      const epoch = dState.drawerEpoch;
      const catSeq = ++dState.categorySeq;
      const tagsSeqAtStart = dState.tagsSeq;
      try {
        const updated = await kakera.taxonomy.setTaskCategory(targetTaskId, nextCat);
        if (nextCat) {
          kakera.showToast("detail.taxonomy.categoryUpdated", { name: nextCat }, "success");
        } else {
          kakera.showToast("detail.taxonomy.categoryCleared", null, "info");
        }
        kakera.refreshAll(true);
        if (isCurrentDrawer(epoch, targetTaskId) && catSeq === dState.categorySeq) {
          supersedeTaskDetailLoad();
          if (updated) {
            dState.task = tagsSeqAtStart !== dState.tagsSeq && dState.task
              ? Object.assign({}, updated, { tags: dState.task.tags })
              : updated;
          }
          renderDrawer();
        }
      } catch (err) {
        kakera.showError("detail.taxonomy.categoryFailed", null, err);
        if (isCurrentDrawer(epoch, targetTaskId) && catSeq === dState.categorySeq) {
          rollbackMutationRender(catSel, (root) => {
            const curSel = findDescendant(root, (el) => el.id === "detail-category-select");
            if (curSel) curSel.value = (dState.task && dState.task.category) || "";
          });
        }
      }
    });
    catField.append(catLbl, catSel);

    // Tags field
    const tagField = makeEl("div", "field");
    const tagLbl = makeEl("label", "field-label", t("detail.taxonomy.tagsLabel", null, "Tags"));
    tagLbl.setAttribute("for", "detail-tag-input");
    const chipRow = makeEl("div", "chip-group");
    const addRow = makeEl("div", "detail-tag-add-row");
    const tagInp = document.createElement("input");
    tagInp.id = "detail-tag-input";
    tagInp.type = "text";
    tagInp.placeholder = t("detail.taxonomy.addTagPlaceholder", null, "Add tag (press Enter)...");
    tagInp.addEventListener("input", () => {
      dState.tagInput = tagInp.value;
    });

    const submitAddTags = async (rawText) => {
      const curTask = dState.task;
      if (!curTask || !curTask.id) return;
      const submittedRaw = String(rawText || "");
      const parsed = kakera.taxonomy.parseTagInput(submittedRaw);
      if (!parsed.ok) {
        kakera.toast(kakera.taxonomy.formatValidationError(parsed), "error");
        return;
      }
      if (parsed.tags.length === 0) return;
      const targetTaskId = curTask.id;
      const epoch = dState.drawerEpoch;
      const tagSeq = ++dState.tagsSeq;
      const catSeqAtStart = dState.categorySeq;
      try {
        const updated = await kakera.taxonomy.addTaskTags(targetTaskId, parsed.tags);
        kakera.showToast("detail.taxonomy.tagsAdded", null, "success");
        kakera.refreshAll(true);
        if (isCurrentDrawer(epoch, targetTaskId)) {
          if (dState.tagInput === submittedRaw) {
            dState.tagInput = "";
          }
          if (tagSeq === dState.tagsSeq) {
            supersedeTaskDetailLoad();
            if (updated) {
              dState.task = catSeqAtStart !== dState.categorySeq && dState.task
                ? Object.assign({}, updated, { category: dState.task.category })
                : updated;
            }
            renderDrawer();
          }
        }
      } catch (err) {
        kakera.showError("detail.taxonomy.tagsFailed", null, err);
        if (isCurrentDrawer(epoch, targetTaskId) && tagSeq === dState.tagsSeq) {
          rollbackMutationRender(null, null);
        }
      }
    };

    tagInp.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter") {
        ev.preventDefault();
        submitAddTags(tagInp.value);
      }
    });

    const addBtn = makeEl("button", "btn btn-secondary btn-sm", t("detail.taxonomy.addTagBtn", null, "Add"));
    addBtn.type = "button";
    addBtn.addEventListener("click", () => submitAddTags(tagInp.value));
    addRow.append(tagInp, addBtn);

    const sugRow = makeEl("div", "chip-group detail-tag-suggestions");

    let lastCatOptsSig = "";
    let lastTagsSig = "";
    let lastSugSig = "";

    function update(task) {
      const locked = task.state === "finalizing";
      const caps = kakera.state.capabilities || {};
      const gridChildren = [];

      if (caps.hasCategories && kakera.taxonomy) {
        const cats = kakera.taxonomy.getCategories();
        const catNames = cats.map((c) => c.name);
        const catOptsSig = JSON.stringify(catNames) + "|" + localeSig();
        const catFocused = typeof document !== "undefined" && document.activeElement === catSel;
        if (catOptsSig !== lastCatOptsSig && !catFocused) {
          const opts = [];
          const optNone = document.createElement("option");
          optNone.value = "";
          optNone.textContent = t("taxonomy.noneOption", null, "No category (global defaults)");
          opts.push(optNone);
          for (let i = 0; i < cats.length; i++) {
            const o = document.createElement("option");
            o.value = cats[i].name;
            o.textContent = cats[i].name;
            opts.push(o);
          }
          catSel.replaceChildren(...opts);
          lastCatOptsSig = catOptsSig;
        }
        catSel.disabled = locked;
        catSel.value = task.category || "";
        gridChildren.push(catField);
      }

      if (caps.hasTags && kakera.taxonomy) {
        const currentTags = Array.isArray(task.tags) ? task.tags : [];
        const tagsSig = JSON.stringify(currentTags) + "|" + (locked ? "1" : "0") + "|" + localeSig();
        if (tagsSig !== lastTagsSig) {
          const chips = [];
          if (currentTags.length === 0) {
            chips.push(makeEl("span", "field-hint", t("detail.taxonomy.noTags", null, "No tags assigned.")));
          } else {
            for (let i = 0; i < currentTags.length; i++) {
              const tg = currentTags[i];
              chips.push(
                kakera.taxonomy.createTagChip(tg, {
                  disabled: locked,
                  onRemove: async () => {
                    const curTask = dState.task;
                    if (!curTask || !curTask.id) return;
                    const targetTaskId = curTask.id;
                    const epoch = dState.drawerEpoch;
                    const tagSeq = ++dState.tagsSeq;
                    const catSeqAtStart = dState.categorySeq;
                    try {
                      const updated = await kakera.taxonomy.removeTaskTag(targetTaskId, tg);
                      kakera.showToast("detail.taxonomy.tagRemoved", { name: tg }, "info");
                      kakera.refreshAll(true);
                      if (isCurrentDrawer(epoch, targetTaskId) && tagSeq === dState.tagsSeq) {
                        supersedeTaskDetailLoad();
                        if (updated) {
                          dState.task = catSeqAtStart !== dState.categorySeq && dState.task
                            ? Object.assign({}, updated, { category: dState.task.category })
                            : updated;
                        }
                        renderDrawer();
                      }
                    } catch (err) {
                      kakera.showError("detail.taxonomy.tagsFailed", null, err);
                      if (isCurrentDrawer(epoch, targetTaskId) && tagSeq === dState.tagsSeq) {
                        rollbackMutationRender(null, null);
                      }
                    }
                  },
                })
              );
            }
          }
          chipRow.replaceChildren(...chips);
          lastTagsSig = tagsSig;
        }

        tagInp.disabled = locked;
        addBtn.disabled = locked;
        if (tagInp.value !== dState.tagInput) {
          tagInp.value = dState.tagInput;
        }

        const suggestions = kakera.taxonomy.getTags().filter((tg) => !currentTags.includes(tg.name));
        const showSug = !locked && suggestions.length > 0;
        if (showSug) {
          const topSugs = suggestions.slice(0, 10).map((s) => s.name);
          const sugSig = JSON.stringify(topSugs) + "|" + localeSig();
          if (sugSig !== lastSugSig) {
            const sugNodes = [makeEl("span", "field-hint", t("detail.taxonomy.suggestionsLabel", null, "Suggestions:"))];
            for (let i = 0; i < topSugs.length; i++) {
              const tgName = topSugs[i];
              sugNodes.push(
                kakera.taxonomy.createTagChip(tgName, {
                  onClick: () => submitAddTags(tgName),
                })
              );
            }
            sugRow.replaceChildren(...sugNodes);
            lastSugSig = sugSig;
          }
        }
        reconcileChildren(tagField, showSug ? [tagLbl, chipRow, addRow, sugRow] : [tagLbl, chipRow, addRow]);
        gridChildren.push(tagField);
      }

      reconcileChildren(taxonomyEditor, gridChildren);
      reconcileChildren(box, locked ? [titleNode, lockedNotice, taxonomyEditor] : [titleNode, taxonomyEditor]);
    }

    return { el: box, update };
  }

  function createRelocateSection() {
    const card = makeEl("section", "detail-card detail-relocate-card");
    card.setAttribute("data-detail-relocate", "true");
    const titleNode = makeEl("h4", "detail-card-title", t("detail.relocate.title", null, "Relocate Directory"));
    const descId = "detail-relocate-desc";
    const errId = "detail-relocate-error";
    const moveHintId = "detail-relocate-move-files-hint";
    const resumeHintId = "detail-relocate-auto-resume-hint";

    const descEl = makeEl(
      "p",
      "field-hint",
      t(
        "detail.relocate.desc",
        null,
        "Point this task to a new target directory or move its files on disk."
      )
    );
    descEl.id = descId;

    const lockedNoticeEl = makeEl("div", "detail-notice", "");

    const form = makeEl("form", "detail-relocate-form");
    form.noValidate = true;

    const dirField = makeEl("div", "field");
    const dirLbl = makeEl("label", "field-label", t("detail.relocate.dirLabel", null, "New Target Directory"));
    dirLbl.setAttribute("for", "detail-relocate-dir");
    const dirInput = document.createElement("input");
    dirInput.id = "detail-relocate-dir";
    dirInput.type = "text";
    dirInput.className = "table-mono";
    dirInput.spellcheck = false;
    dirInput.autocomplete = "off";
    dirInput.placeholder = t("detail.relocate.dirPlaceholder", null, "/path/to/directory");
    dirField.append(dirLbl, dirInput);

    const optionsWrap = makeEl("div", "detail-relocate-options");

    const moveGroup = makeEl("div", "detail-relocate-option");
    const moveLbl = makeEl("label", "checkbox-label");
    moveLbl.setAttribute("for", "detail-relocate-move-files");
    const moveCb = document.createElement("input");
    moveCb.id = "detail-relocate-move-files";
    moveCb.type = "checkbox";
    moveCb.setAttribute("aria-describedby", moveHintId);
    moveCb.addEventListener("change", () => {
      dState.relocateMoveFiles = Boolean(moveCb.checked);
    });
    moveLbl.append(moveCb, makeEl("span", "", t("detail.relocate.moveFilesLabel", null, "Move files on disk")));
    const moveHintEl = makeEl(
      "p",
      "field-hint detail-relocate-hint",
      t(
        "detail.relocate.moveFilesHint",
        null,
        "Leave unchecked to repoint Kakera to files already moved by an external tool or file manager so seeding can continue without duplicating files."
      )
    );
    moveHintEl.id = moveHintId;
    moveGroup.append(moveLbl, moveHintEl);

    const resumeGroup = makeEl("div", "detail-relocate-option");
    const resumeLbl = makeEl("label", "checkbox-label");
    resumeLbl.setAttribute("for", "detail-relocate-auto-resume");
    const resumeCb = document.createElement("input");
    resumeCb.id = "detail-relocate-auto-resume";
    resumeCb.type = "checkbox";
    resumeCb.setAttribute("aria-describedby", resumeHintId);
    resumeCb.addEventListener("change", () => {
      const curTask = dState.task;
      const req = Boolean(curTask && RELOCATE_AUTO_RESUME_REQUIRED_STATES.has(curTask.state));
      if (req) {
        resumeCb.checked = true;
        return;
      }
      dState.relocateAutoResume = Boolean(resumeCb.checked);
    });
    resumeLbl.append(resumeCb, makeEl("span", "", t("detail.relocate.resumeLabel", null, "Resume after relocating")));
    const resumeHintEl = makeEl(
      "p",
      "field-hint detail-relocate-hint",
      t(
        "detail.relocate.resumeHint",
        null,
        "Active, resolving, and seeding tasks always pause temporarily and auto-resume after relocating (pause manually first to relocate without resuming). For paused or errored tasks, controls whether to resume once updated."
      )
    );
    resumeHintEl.id = resumeHintId;
    resumeGroup.append(resumeLbl, resumeHintEl);

    optionsWrap.append(moveGroup, resumeGroup);

    const errBox = makeEl("div", "alert", "");
    errBox.id = errId;
    errBox.setAttribute("role", "alert");

    const actions = makeEl("div", "detail-relocate-actions");
    const submitBtn = makeEl("button", "btn btn-primary btn-sm", t("detail.relocate.submit", null, "Relocate Directory"));
    submitBtn.type = "submit";
    submitBtn.setAttribute("data-detail-relocate-submit", "true");
    actions.appendChild(submitBtn);

    function syncErrorAndA11y() {
      const errText = dState.relocateError ? renderErrorDescriptor(dState.relocateError) : "";
      const hasErr = Boolean(errText);
      if (hasErr) {
        errBox.textContent = errText;
      }
      reconcileChildren(form, hasErr ? [dirField, optionsWrap, errBox, actions] : [dirField, optionsWrap, actions]);
      dirInput.setAttribute("aria-invalid", hasErr ? "true" : "false");
      dirInput.setAttribute("aria-describedby", hasErr ? descId + " " + errId : descId);
    }

    function syncSubmitDisabled() {
      const curTask = dState.task;
      const locked = !curTask || RELOCATE_BLOCKED_STATES.has(curTask.state);
      submitBtn.disabled = locked || dState.relocateSaving || String(dirInput.value || "").trim() === "";
    }

    dirInput.addEventListener("input", () => {
      const curTask = dState.task;
      dState.relocateDir = dirInput.value;
      dState.relocateDirty = dirInput.value !== String((curTask && curTask.dir) || "");
      if (dState.relocateError) {
        dState.relocateError = null;
        syncErrorAndA11y();
      }
      syncSubmitDisabled();
    });

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const curTask = dState.task;
      if (!curTask || !curTask.id) return;
      const locked = RELOCATE_BLOCKED_STATES.has(curTask.state);
      const autoResumeRequired = RELOCATE_AUTO_RESUME_REQUIRED_STATES.has(curTask.state);
      if (locked || dState.relocateSaving) return;
      const nextDir = String(dirInput.value || "").trim();
      if (!nextDir) {
        dState.relocateError = {
          key: i18nKey("detail.relocate.emptyDir"),
          fallback: "Please enter a target directory path.",
        };
        renderDrawer();
        return;
      }

      const wantResume = autoResumeRequired ? true : Boolean(dState.relocateAutoResume);
      const payload = {
        dir: nextDir,
        move_files: Boolean(dState.relocateMoveFiles),
        auto_resume: wantResume,
        resume: wantResume,
      };

      const targetTaskId = curTask.id;
      const epoch = dState.drawerEpoch;
      dState.relocateSaving = true;
      dState.relocateError = null;
      renderDrawer();
      try {
        const updated = await kakera.apiFetch(
          "/kakera/api/v1/tasks/" + encodeURIComponent(targetTaskId) + "/location",
          {
            method: "POST",
            body: payload,
          }
        );
        kakera.showToast("toast.relocateSuccess", null, "success", "Task directory relocated.");
        kakera.refreshAll(true);
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.task = updated || dState.task;
          dState.relocateDir = dState.task && typeof dState.task.dir === "string" ? dState.task.dir : nextDir;
          dState.relocateDirty = false;
          dState.relocateMoveFiles = false;
          dState.relocateAutoResume = true;
          dState.relocateSaving = false;
          dState.relocateError = null;
          dirInput.value = dState.relocateDir;
          renderDrawer();
          loadTaskDetail(true);
        }
      } catch (err) {
        kakera.showError("toast.relocateFailed", null, err, "Failed to relocate directory: {message}");
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.relocateSaving = false;
          dState.relocateError = {
            key: i18nKey("toast.relocateFailed"),
            err,
            fallback: "Failed to relocate directory: {message}",
          };
          renderDrawer();
        }
      }
    });

    function update(task) {
      const locked = RELOCATE_BLOCKED_STATES.has(task.state);
      const autoResumeRequired = RELOCATE_AUTO_RESUME_REQUIRED_STATES.has(task.state);
      if (locked) {
        lockedNoticeEl.textContent = t(
          "detail.relocate.lockedReason",
          { state: kakera.formatState(task.state) },
          'Directory cannot be relocated while the task is in "' + task.state + '" state.'
        );
      }
      reconcileChildren(card, locked ? [titleNode, descEl, lockedNoticeEl, form] : [titleNode, descEl, form]);

      const dirFocused = typeof document !== "undefined" && document.activeElement === dirInput;
      if (!dState.relocateDirty && !dirFocused) {
        const cleanDir = String(task.dir || "");
        if (dirInput.value !== cleanDir) {
          dirInput.value = cleanDir;
        }
      } else if (dState.relocateDirty && !dirFocused && dirInput.value !== dState.relocateDir) {
        dirInput.value = dState.relocateDir;
      }

      dirInput.disabled = locked || dState.relocateSaving;
      moveCb.checked = Boolean(dState.relocateMoveFiles);
      moveCb.disabled = locked || dState.relocateSaving;
      resumeCb.checked = autoResumeRequired ? true : Boolean(dState.relocateAutoResume);
      resumeCb.disabled = locked || autoResumeRequired || dState.relocateSaving;

      submitBtn.textContent = dState.relocateSaving
        ? t("detail.relocate.submitting", null, "Relocating...")
        : t("detail.relocate.submit", null, "Relocate Directory");

      syncErrorAndA11y();
      syncSubmitDisabled();
    }

    return { el: card, update };
  }

  function createOverviewController(initialTask) {
    const wrap = makeEl("div", "detail-tab-panel");

    // 1. Error card (conditional)
    const errCard = makeEl("section", "detail-card detail-error-card");
    const errTitleEl = makeEl("h4", "detail-card-title", "");
    const errTextEl = makeEl("p", "detail-error-text", "");
    errCard.append(errTitleEl, errTextEl);

    // 2. Progress card
    const progCard = makeEl("section", "detail-card");
    const progTitleEl = makeEl("h4", "detail-card-title", t("detail.overview.progress", null, "Transfer Progress"));
    const barTrack = makeEl("div", "progress-track");
    const barFill = makeEl("div", "progress-fill");
    barTrack.appendChild(barFill);
    const verifyingHintEl = makeEl("p", "field-hint", "");

    const kv = makeEl("div", "detail-kv-grid");
    const makeKvItem = (label, mono) => {
      const row = makeEl("div", "detail-kv-item");
      row.appendChild(makeEl("span", "detail-kv-label", label));
      const valEl = makeEl("span", "detail-kv-val" + (mono ? " table-mono" : ""), "");
      row.appendChild(valEl);
      return { row, valEl };
    };
    const kvCompTotal = makeKvItem(t("detail.overview.completedTotal", null, "Downloaded / Total"), false);
    const kvUploaded = makeKvItem(t("detail.overview.uploaded", null, "Uploaded"), false);
    const kvDlSpeed = makeKvItem(t("detail.overview.downloadSpeed", null, "Download Speed"), false);
    const kvUlSpeed = makeKvItem(t("detail.overview.uploadSpeed", null, "Upload Speed"), false);
    const kvConns = makeKvItem(t("detail.overview.connections", null, "Connections"), false);
    const kvEta = makeKvItem(t("detail.overview.eta", null, "Estimated Time"), false);
    kv.append(kvCompTotal.row, kvUploaded.row, kvDlSpeed.row, kvUlSpeed.row, kvConns.row, kvEta.row);

    // 3. Task Information card
    const infoCard = makeEl("section", "detail-card");
    infoCard.appendChild(makeEl("h4", "detail-card-title", t("detail.overview.details", null, "Task Information")));
    const infoKv = makeEl("div", "detail-kv-grid");
    const kvProto = makeKvItem(t("detail.overview.protocol", null, "Protocol"), false);
    const kvState = makeKvItem(t("detail.overview.exactState", null, "Engine State"), false);
    const kvPieces = makeKvItem(t("detail.overview.pieces", null, "Pieces"), false);
    const kvDir = makeKvItem(t("detail.overview.dir", null, "Target Directory"), true);
    infoCard.appendChild(infoKv);

    // 4. Relocate Directory card
    const relocateSec = createRelocateSection();

    // 5. Timestamps card
    const tsCard = makeEl("section", "detail-card");
    tsCard.appendChild(makeEl("h4", "detail-card-title", t("detail.overview.timestamps", null, "Timestamps")));
    const tsKv = makeEl("div", "detail-kv-grid");
    const kvCreated = makeKvItem(t("detail.overview.createdAt", null, "Created"), false);
    const kvUpdated = makeKvItem(t("detail.overview.updatedAt", null, "Last Updated"), false);
    const kvCompleted = makeKvItem(t("detail.overview.completedAt", null, "Completed"), false);
    tsCard.appendChild(tsKv);

    // 6. BitTorrent Metadata card (conditional)
    const btCard = makeEl("section", "detail-card");
    btCard.appendChild(makeEl("h4", "detail-card-title", t("detail.overview.btTitle", null, "BitTorrent Metadata")));
    const btKv = makeEl("div", "detail-kv-grid");
    const hashRow = makeEl("div", "detail-kv-item");
    hashRow.appendChild(makeEl("span", "detail-kv-label", t("detail.overview.infoHash", null, "InfoHash")));
    const hashValWrap = makeEl("span", "detail-kv-val detail-inline-copy");
    const hashTextEl = makeEl("span", "table-mono", "--");
    const hashCopyBtn = makeEl("button", "btn btn-ghost btn-xs", t("detail.copyInfoHash", null, "Copy"));
    hashCopyBtn.type = "button";
    hashCopyBtn.addEventListener("click", () => {
      if (dState.task && dState.task.info_hash) copyText(dState.task.info_hash);
    });
    hashRow.appendChild(hashValWrap);

    const kvBtSeeding = makeKvItem(t("detail.overview.seeder", null, "Seeding"), false);
    const kvBtSeeders = makeKvItem(t("detail.overview.seeders", null, "Seeders"), false);
    const kvBtRatio = makeKvItem(t("detail.overview.shareRatio", null, "Share Ratio"), false);
    btKv.append(hashRow, kvBtSeeding.row, kvBtSeeders.row, kvBtRatio.row);
    btCard.appendChild(btKv);

    // 7. Taxonomy editor card (conditional)
    const taxSec = createTaxonomySection();

    function patchLiveProgress(task) {
      if (!task) return;
      const prog = task.progress || {};
      const met = task.metrics || {};
      const total = finiteNum(prog.total_length);
      const completed = finiteNum(prog.completed_length);
      const uploaded = finiteNum(prog.uploaded_length);
      const pct = computeProgressPct(completed, total, task.state === "completed");

      barFill.style.width = pct.toFixed(2) + "%";

      if (task.state === "verifying") {
        const vLen = finiteNum(met.verified_length);
        const vPctText = formatProgressPct(vLen, total, false);
        verifyingHintEl.textContent =
          t("detail.overview.verifying", null, "Verifying Integrity") +
          ": " + kakera.formatBytes(vLen) + " (" + vPctText + "%)";
        reconcileChildren(progCard, [progTitleEl, barTrack, verifyingHintEl, kv]);
      } else {
        reconcileChildren(progCard, [progTitleEl, barTrack, kv]);
      }

      kvCompTotal.valEl.textContent = kakera.formatBytes(completed) + " / " + kakera.formatBytes(total);
      kvUploaded.valEl.textContent = kakera.formatBytes(uploaded);
      kvDlSpeed.valEl.textContent = kakera.formatSpeed(met.download_speed || 0);
      kvUlSpeed.valEl.textContent = kakera.formatSpeed(met.upload_speed || 0);
      kvConns.valEl.textContent = String(Number(met.connections) || 0);
      kvEta.valEl.textContent = kakera.formatETA(Math.max(0, total - completed), met.download_speed || 0);

      const proto = kakera.normalizeProtocol(task.protocol, task);
      if (proto === "bt") {
        kvBtSeeders.valEl.textContent = String(Number(met.num_seeders) || 0);
        kvBtRatio.valEl.textContent = completed > 0 ? (uploaded / completed).toFixed(2) : "0.00";
      }
    }

    function update(task) {
      if (!task) return;
      const prog = task.progress || {};
      const proto = kakera.normalizeProtocol(task.protocol, task);
      const cards = [];

      // Error card
      if (task.state === "error" && (task.error_kind || task.error_message)) {
        const kindLabel = task.error_kind ? kakera.formatErrorKind(task.error_kind) : "";
        errTitleEl.textContent = kindLabel
          ? t("detail.overview.errorTitleWithKind", { kind: kindLabel }, "Task Error (" + kindLabel + ")")
          : t("detail.overview.errorTitle", null, "Task Error");
        errTextEl.textContent = task.error_message || kindLabel;
        cards.push(errCard);
      }

      // Progress card
      patchLiveProgress(task);
      cards.push(progCard);

      // Info card
      kvProto.valEl.textContent = kakera.formatProtocol(proto) || PROTOCOL_LABELS[proto] || proto;
      kvState.valEl.textContent = kakera.formatState(task.state);
      const infoItems = [kvProto.row, kvState.row];
      if (prog.num_pieces > 0) {
        kvPieces.valEl.textContent = t(
          "detail.overview.piecesValue",
          { count: prog.num_pieces, size: kakera.formatBytes(prog.piece_length || 0) },
          prog.num_pieces + " × " + kakera.formatBytes(prog.piece_length || 0)
        );
        infoItems.push(kvPieces.row);
      }
      kvDir.valEl.textContent = task.dir || "--";
      infoItems.push(kvDir.row);
      reconcileChildren(infoKv, infoItems);
      cards.push(infoCard);

      // Relocate card
      relocateSec.update(task);
      cards.push(relocateSec.el);

      // Timestamps card
      kvCreated.valEl.textContent = kakera.formatTimestamp(task.created_at);
      kvUpdated.valEl.textContent = kakera.formatTimestamp(task.updated_at);
      const tsItems = [kvCreated.row, kvUpdated.row];
      if (task.completed_at) {
        kvCompleted.valEl.textContent = kakera.formatTimestamp(task.completed_at);
        tsItems.push(kvCompleted.row);
      }
      reconcileChildren(tsKv, tsItems);
      cards.push(tsCard);

      // BitTorrent card
      if (proto === "bt") {
        hashTextEl.textContent = task.info_hash || "--";
        reconcileChildren(hashValWrap, task.info_hash ? [hashTextEl, hashCopyBtn] : [hashTextEl]);
        kvBtSeeding.valEl.textContent = task.state === "seeding"
          ? t("detail.overview.yes", null, "Yes")
          : t("detail.overview.no", null, "No");
        cards.push(btCard);
      }

      // Taxonomy card
      if (kakera.taxonomy && kakera.taxonomy.isAvailable()) {
        taxSec.update(task);
        cards.push(taxSec.el);
      }

      reconcileChildren(wrap, cards);
    }

    update(initialTask);
    return {
      key: "overview",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
      patchLiveProgress,
    };
  }

  // =========================================================================
  // Tab 2: Files Controller (Persistent Toolbar + Table + rowsByIndex Map)
  // =========================================================================
  function createFilesController(initialTask) {
    const wrap = makeEl("div", "detail-tab-panel");
    const emptyEl = makeEl("div", "empty-state", t("detail.files.empty", null, "No file metadata available for this task yet."));
    const noticeEl = makeEl("div", "detail-notice", "");

    const toolbarEl = makeEl("div", "detail-files-toolbar");
    const summaryEl = makeEl("span", "field-hint", "");
    const exprBadgeEl = makeEl("span", "badge badge-muted table-mono", "");
    const btnsRow = makeEl("div", "button-row");

    const mkBtn = (lbl, cls, fn) => {
      const b = makeEl("button", "btn btn-sm " + cls, lbl);
      b.type = "button";
      b.addEventListener("click", fn);
      return b;
    };

    const btnSelectAll = mkBtn(t("detail.files.selectAll", null, "Select All"), "btn-ghost", () => {
      const files = dState.task && Array.isArray(dState.task.files) ? dState.task.files : [];
      for (let i = 0; i < files.length; i++) dState.filesDraftSelected.set(files[i].index, true);
      dState.filesDirty = true;
      renderDrawer();
    });
    const btnSelectNone = mkBtn(t("detail.files.selectNone", null, "Select None"), "btn-ghost", () => {
      const files = dState.task && Array.isArray(dState.task.files) ? dState.task.files : [];
      for (let i = 0; i < files.length; i++) dState.filesDraftSelected.set(files[i].index, false);
      dState.filesDirty = true;
      renderDrawer();
    });
    const btnInvert = mkBtn(t("detail.files.invert", null, "Invert"), "btn-ghost", () => {
      const files = dState.task && Array.isArray(dState.task.files) ? dState.task.files : [];
      for (let i = 0; i < files.length; i++) {
        const f = files[i];
        dState.filesDraftSelected.set(f.index, !isFileDraftSelected(f));
      }
      dState.filesDirty = true;
      renderDrawer();
    });
    const btnReset = mkBtn(t("detail.files.reset", null, "Reset"), "btn-secondary", () => {
      const files = dState.task && Array.isArray(dState.task.files) ? dState.task.files : [];
      seedFilesDraftSelected(files);
      dState.filesDirty = false;
      renderDrawer();
    });
    const btnApply = mkBtn(t("detail.files.apply", null, "Apply File Selection"), "btn-primary", async () => {
      if (dState.filesSaving) return;
      const curTask = dState.task;
      if (!curTask || !curTask.id) return;
      const files = Array.isArray(curTask.files) ? curTask.files : [];
      const selectedIndices = [];
      for (let i = 0; i < files.length; i++) {
        const f = files[i];
        if (isFileDraftSelected(f)) selectedIndices.push(f.index);
      }
      if (selectedIndices.length === 0) {
        kakera.showToast("detail.files.noneSelectedError", null, "error", "Select at least one file before applying.");
        return;
      }
      const expr = compressZeroBasedIndices(selectedIndices);
      const targetTaskId = curTask.id;
      const epoch = dState.drawerEpoch;
      dState.filesSaving = true;
      renderDrawer();
      try {
        const patchFiles = files.map((f) => ({
          index: f.index,
          selected: isFileDraftSelected(f),
        }));
        const updated = await kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(targetTaskId) + "/files", {
          method: "PATCH",
          body: { files: patchFiles },
        });
        kakera.showToast("detail.files.saved", { expr }, "success", "File selection updated (" + expr + ").");
        kakera.refreshAll(true);
        if (isCurrentDrawer(epoch, targetTaskId)) {
          supersedeTaskDetailLoad();
          dState.filePrioritySeq++;
          dState.filePrioritySeqByIndex.clear();
          dState.task = updated || dState.task;
          if (updated && Array.isArray(updated.files)) {
            seedFilesDraftSelected(updated.files);
          }
          dState.filesDirty = false;
          dState.filesSaving = false;
          renderDrawer();
        }
      } catch (err) {
        kakera.showError("detail.files.saveFailed", null, err);
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.filesSaving = false;
          renderDrawer();
        }
      }
    });
    btnsRow.append(btnSelectAll, btnSelectNone, btnInvert, btnReset, btnApply);

    const tableWrap = makeEl("div", "table-wrap");
    const table = makeEl("table", "table detail-files-table");
    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    const makeTh = (text) => {
      const th = makeEl("th", "", text);
      th.scope = "col";
      return th;
    };
    const thSelect = makeTh(t("detail.files.colSelect", null, "Select"));
    const thIndex = makeTh(t("detail.files.colIndex", null, "#"));
    const thPath = makeTh(t("detail.files.colPath", null, "Path"));
    const thProgress = makeTh(t("detail.files.colProgress", null, "Progress"));
    const thSize = makeTh(t("detail.files.colSize", null, "Size"));
    const thPriority = makeTh(t("detail.files.colPriority", null, "Priority"));
    thead.appendChild(hr);

    const tbody = document.createElement("tbody");
    table.append(thead, tbody);
    tableWrap.appendChild(table);

    const prioOptions = [
      { v: -1, l: t("detail.files.priorityLow", null, "Low") },
      { v: 0, l: t("detail.files.priorityNormal", null, "Normal") },
      { v: 1, l: t("detail.files.priorityHigh", null, "High") },
      { v: 2, l: t("detail.files.priorityHighest", null, "Highest") },
    ];

    const rowsByIndex = new Map();

    function createRow(fileIndex) {
      const tr = document.createElement("tr");
      tr.setAttribute("data-file-index", String(fileIndex));

      const tdSel = document.createElement("td");
      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.addEventListener("change", () => {
        dState.filesDraftSelected.set(fileIndex, cb.checked);
        dState.filesDirty = true;
        renderDrawer();
      });
      tdSel.appendChild(cb);

      const tdIdx = makeEl("td", "table-num", "#" + String(Number(fileIndex) + 1));
      const tdPath = makeEl("td", "table-mono", "");
      const tdProg = makeEl("td", "table-num", "");
      const tdSize = makeEl("td", "table-num", "");

      const tdPrio = document.createElement("td");
      const pSel = document.createElement("select");
      pSel.className = "select-control select-sm";
      pSel.setAttribute("data-file-priority-index", String(fileIndex));
      for (let j = 0; j < prioOptions.length; j++) {
        const o = document.createElement("option");
        o.value = String(prioOptions[j].v);
        o.textContent = prioOptions[j].l;
        pSel.appendChild(o);
      }
      pSel.addEventListener("change", async () => {
        const curTask = dState.task;
        if (!curTask || !curTask.id) return;
        const nextPrio = Number.parseInt(pSel.value, 10);
        const targetTaskId = curTask.id;
        const epoch = dState.drawerEpoch;
        const prioSeq = ++dState.filePrioritySeq;
        dState.filePrioritySeqByIndex.set(fileIndex, prioSeq);
        try {
          const updated = await kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(targetTaskId) + "/files", {
            method: "PATCH",
            body: { files: [{ index: fileIndex, priority: nextPrio }] },
          });
          kakera.showToast("detail.files.prioritySaved", null, "success", "File priority updated.");
          if (isCurrentDrawer(epoch, targetTaskId) && dState.filePrioritySeqByIndex.get(fileIndex) === prioSeq) {
            supersedeTaskDetailLoad();
            if (updated) {
              if (prioSeq === dState.filePrioritySeq || !dState.task || !Array.isArray(dState.task.files)) {
                dState.task = updated;
              } else {
                const updatedFile = Array.isArray(updated.files)
                  ? updated.files.find((uf) => uf && uf.index === fileIndex)
                  : null;
                const nextFiles = dState.task.files.map((cur) => {
                  if (!cur || cur.index !== fileIndex) return cur;
                  return updatedFile ? updatedFile : Object.assign({}, cur, { priority: nextPrio });
                });
                dState.task = Object.assign({}, dState.task, { files: nextFiles });
              }
            }
            renderDrawer();
          }
        } catch (err) {
          kakera.showError("detail.files.prioritySaveFailed", null, err);
          if (isCurrentDrawer(epoch, targetTaskId) && dState.filePrioritySeqByIndex.get(fileIndex) === prioSeq) {
            dState.filePriorityRollingBackIndex = fileIndex;
            try {
              rollbackMutationRender(pSel, (root) => {
                const curSel = findDescendant(
                  root,
                  (el) => typeof el.getAttribute === "function" && el.getAttribute("data-file-priority-index") === String(fileIndex)
                );
                if (curSel) {
                  const curFile = dState.task && Array.isArray(dState.task.files)
                    ? dState.task.files.find((cf) => cf && cf.index === fileIndex)
                    : null;
                  curSel.value = String(Number(curFile ? curFile.priority : 0) || 0);
                }
              });
            } finally {
              dState.filePriorityRollingBackIndex = null;
            }
          }
        }
      });
      tdPrio.appendChild(pSel);

      return { tr, tdSel, cb, tdIdx, tdPath, tdProg, tdSize, tdPrio, pSel };
    }

    function update(task) {
      if (!task) return;
      const files = Array.isArray(task.files) ? task.files : [];
      if (files.length === 0) {
        reconcileChildren(wrap, [emptyEl]);
        return;
      }

      const proto = kakera.normalizeProtocol(task.protocol, task);
      const isBT = proto === "bt";
      const selectionBlocked = FILE_EDIT_BLOCKED_STATES.has(task.state);
      const priorityAllowed = isBT && !FILE_EDIT_BLOCKED_STATES.has(task.state);

      let showNotice = false;
      if (selectionBlocked) {
        noticeEl.textContent = t(
          "detail.files.disabledReason",
          { state: kakera.formatState(task.state) },
          'File selection cannot be changed while the task is in "' + task.state + '" state.'
        );
        showNotice = true;
      } else if (!priorityAllowed && isBT) {
        noticeEl.textContent = t(
          "detail.files.priorityDisabledReason",
          null,
          "File priorities are only editable for active/waiting BitTorrent tasks."
        );
        showNotice = true;
      }

      let selectedCount = 0;
      let selectedBytes = 0;
      let totalBytes = 0;
      const selectedIndices = [];
      for (let i = 0; i < files.length; i++) {
        const f = files[i];
        const len = Number(f.length) || 0;
        totalBytes += len;
        if (isFileDraftSelected(f)) {
          selectedCount++;
          selectedBytes += len;
          selectedIndices.push(f.index);
        }
      }

      summaryEl.textContent = t(
        "detail.files.summary",
        {
          selected: selectedCount,
          total: files.length,
          selectedSize: kakera.formatBytes(selectedBytes),
          totalSize: kakera.formatBytes(totalBytes),
        },
        "Files selected: " + selectedCount + " / " + files.length
      );
      const expr = compressZeroBasedIndices(selectedIndices);
      exprBadgeEl.textContent = t("detail.files.exprPreview", { expr: expr || "--" }, "select_file: " + (expr || "--"));

      btnSelectAll.disabled = Boolean(dState.filesSaving);
      btnSelectNone.disabled = Boolean(dState.filesSaving);
      btnInvert.disabled = Boolean(dState.filesSaving);
      btnReset.disabled = !dState.filesDirty || Boolean(dState.filesSaving);
      btnApply.disabled = !dState.filesDirty || Boolean(dState.filesSaving);
      reconcileChildren(toolbarEl, selectionBlocked ? [summaryEl, exprBadgeEl] : [summaryEl, exprBadgeEl, btnsRow]);

      reconcileChildren(
        hr,
        isBT
          ? [thSelect, thIndex, thPath, thProgress, thSize, thPriority]
          : [thSelect, thIndex, thPath, thProgress, thSize]
      );

      const seenIndices = new Set();
      const desiredRows = [];
      for (let i = 0; i < files.length; i++) {
        const f = files[i];
        seenIndices.add(f.index);
        let row = rowsByIndex.get(f.index);
        if (!row) {
          row = createRow(f.index);
          rowsByIndex.set(f.index, row);
        }

        row.cb.checked = isFileDraftSelected(f);
        row.cb.disabled = selectionBlocked || dState.filesSaving;

        // Display #1..N while wire index stays strictly 0-based!
        row.tdIdx.textContent = "#" + String(Number(f.index) + 1);
        row.tdPath.textContent = String(f.path || "");
        const len = finiteNum(f.length);
        const comp = finiteNum(f.completed_length);
        row.tdProg.textContent = formatProgressPct(comp, len, task.state === "completed") + "%";
        row.tdSize.textContent = kakera.formatBytes(comp) + " / " + kakera.formatBytes(len);

        if (isBT) {
          row.pSel.disabled = !priorityAllowed || dState.filesSaving;
          row.pSel.setAttribute("aria-label", t("detail.files.priorityAria", { path: f.path || String(f.index) }, "Priority"));
          const isFocused = typeof document !== "undefined" && document.activeElement === row.pSel;
          const isRollingBack = dState.filePriorityRollingBackIndex === f.index;
          if (!isFocused || isRollingBack) {
            row.pSel.value = String(Number(f.priority) || 0);
          }
          reconcileChildren(row.tr, [row.tdSel, row.tdIdx, row.tdPath, row.tdProg, row.tdSize, row.tdPrio]);
        } else {
          reconcileChildren(row.tr, [row.tdSel, row.tdIdx, row.tdPath, row.tdProg, row.tdSize]);
        }

        desiredRows.push(row.tr);
      }

      rowsByIndex.forEach((_val, idx) => {
        if (!seenIndices.has(idx)) rowsByIndex.delete(idx);
      });

      reconcileChildren(tbody, desiredRows);
      reconcileChildren(wrap, showNotice ? [noticeEl, toolbarEl, tableWrap] : [toolbarEl, tableWrap]);
      syncUnsavedBadge();
    }

    update(initialTask);
    return {
      key: "files",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
    };
  }

  // =========================================================================
  // Tab 3: URIs & Hot-Swap Controller (Persistent Form + Cached URI List)
  // =========================================================================
  function createUrisController(initialTask) {
    const wrap = makeEl("div", "detail-tab-panel");

    // Current URIs card
    const curCard = makeEl("section", "detail-card");
    const curTitleEl = makeEl("h4", "detail-card-title", t("detail.uris.currentTitle", null, "Source URIs"));
    const emptyUrisEl = makeEl("div", "empty-state", t("detail.uris.empty", null, "No source URIs recorded for this task."));
    const uriListEl = makeEl("ul", "detail-uri-list");

    // Unified Atomic Hot-Swap card (singular `header`!)
    const hsCard = makeEl("section", "detail-card");
    const hsHead = makeEl("div", "detail-card-head");
    const hsTitleEl = makeEl("h4", "detail-card-title", t("detail.hotswap.title", null, "Atomic Hot-Swap"));
    const prefillBtn = makeEl("button", "btn btn-ghost btn-xs", t("detail.hotswap.prefillCurrent", null, "Load Current URIs"));
    prefillBtn.type = "button";

    const hsDescEl = makeEl(
      "p",
      "field-hint",
      t("detail.hotswap.desc", null, "Atomically replace expired signed URLs and/or HTTP headers without restarting the download.")
    );
    const blockedNotice1 = makeEl("div", "detail-notice", "");
    const blockedNotice2 = makeEl("div", "detail-notice", "");

    const form = makeEl("form", "detail-hotswap-form");
    form.noValidate = true;

    const uField = makeEl("div", "field");
    const uLbl = makeEl("label", "field-label", t("detail.hotswap.urisLabel", null, "Replacement URLs (one per line, optional)"));
    uLbl.setAttribute("for", "detail-hotswap-uris");
    const uTa = document.createElement("textarea");
    uTa.id = "detail-hotswap-uris";
    uTa.rows = 3;
    uTa.spellcheck = false;
    uTa.placeholder = t("detail.hotswap.urisPlaceholder", null, "https://cdn.example.com/file.bin?sig=fresh");
    uTa.addEventListener("input", () => {
      dState.hotswapUris = uTa.value;
    });
    uField.append(uLbl, uTa);

    const hField = makeEl("div", "field");
    const hLbl = makeEl("label", "field-label", t("detail.hotswap.headersLabel", null, "Replacement Headers (Header: Value, one per line, optional)"));
    hLbl.setAttribute("for", "detail-hotswap-headers");
    const hTa = document.createElement("textarea");
    hTa.id = "detail-hotswap-headers";
    hTa.rows = 2;
    hTa.spellcheck = false;
    hTa.placeholder = t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ...");
    hTa.addEventListener("input", () => {
      dState.hotswapHeaders = hTa.value;
    });
    hField.append(hLbl, hTa);

    const errBox = makeEl("div", "alert", "");
    errBox.setAttribute("role", "alert");

    const submitBtn = makeEl("button", "btn btn-primary btn-sm", t("detail.hotswap.submit", null, "Apply Hot-Swap"));
    submitBtn.type = "submit";

    prefillBtn.addEventListener("click", () => {
      const curUris = dState.task && Array.isArray(dState.task.uris) ? dState.task.uris : [];
      dState.hotswapUris = curUris.filter((u) => !String(u).includes("[REDACTED]")).join("\n");
      uTa.value = dState.hotswapUris;
    });

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      if (dState.hotswapSaving) return;
      const curTask = dState.task;
      if (!curTask || !curTask.id) return;
      if (HOTSWAP_BLOCKED_STATES.has(curTask.state)) return;

      const nextUris = dState.hotswapUris.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
      const rawHeaderLines = dState.hotswapHeaders.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);

      if (nextUris.length === 0 && rawHeaderLines.length === 0) {
        dState.hotswapError = { key: i18nKey("detail.hotswap.emptyInput"), fallback: "Provide at least one replacement URL or header." };
        renderDrawer();
        return;
      }
      for (let i = 0; i < rawHeaderLines.length; i++) {
        const idx = rawHeaderLines[i].indexOf(":");
        if (idx <= 0) {
          dState.hotswapError = {
            key: i18nKey("detail.hotswap.invalidHeader"),
            params: { line: i + 1 },
            fallback: 'Invalid header format on line ' + (i + 1) + '. Expected "Name: Value".',
          };
          renderDrawer();
          return;
        }
      }

      const payload = {};
      if (nextUris.length > 0) payload.uris = nextUris;
      if (rawHeaderLines.length > 0) payload.header = rawHeaderLines;

      const targetTaskId = curTask.id;
      const epoch = dState.drawerEpoch;
      dState.hotswapSaving = true;
      dState.hotswapError = null;
      renderDrawer();
      try {
        const updated = await kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(targetTaskId) + "/hotswap", {
          method: "POST",
          body: payload,
        });
        kakera.showToast("detail.hotswap.success", null, "success", "Task URIs / headers hot-swapped.");
        kakera.refreshAll(true);
        if (isCurrentDrawer(epoch, targetTaskId)) {
          supersedeTaskDetailLoad();
          dState.task = updated || dState.task;
          dState.hotswapUris = "";
          dState.hotswapHeaders = "";
          dState.hotswapSaving = false;
          renderDrawer();
        }
      } catch (err) {
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.hotswapSaving = false;
          dState.hotswapError = { key: i18nKey("detail.hotswap.failed"), err, fallback: "Hot-Swap failed." };
          renderDrawer();
        }
      }
    });

    wrap.append(curCard, hsCard);

    let lastUrisSig = "";

    function update(task) {
      if (!task) return;
      const uris = Array.isArray(task.uris) ? task.uris : [];

      if (uris.length === 0) {
        lastUrisSig = "";
        reconcileChildren(curCard, [curTitleEl, emptyUrisEl]);
      } else {
        const urisSig = JSON.stringify(uris) + "|" + localeSig();
        if (urisSig !== lastUrisSig) {
          const rows = [];
          for (let i = 0; i < uris.length; i++) {
            const u = String(uris[i]);
            const li = makeEl("li", "detail-uri-row");
            li.appendChild(makeEl("span", "table-mono detail-uri-text", u));
            if (u.includes("[REDACTED]")) {
              li.appendChild(makeEl("span", "badge badge-warn", t("detail.uris.redactedTag", null, "Redacted")));
            } else {
              const cpBtn = makeEl("button", "btn btn-ghost btn-xs", t("detail.copyUri", null, "Copy"));
              cpBtn.type = "button";
              cpBtn.addEventListener("click", () => copyText(u));
              li.appendChild(cpBtn);
            }
            rows.push(li);
          }
          uriListEl.replaceChildren(...rows);
          lastUrisSig = urisSig;
        }
        reconcileChildren(curCard, [curTitleEl, uriListEl]);
      }

      const blocked = HOTSWAP_BLOCKED_STATES.has(task.state);
      reconcileChildren(hsHead, !blocked && uris.length > 0 ? [hsTitleEl, prefillBtn] : [hsTitleEl]);

      if (blocked) {
        blockedNotice1.textContent = t(
          "detail.uris.disabledReason",
          { state: kakera.formatState(task.state) },
          'URIs cannot be modified while the task is in "' + task.state + '" state.'
        );
        blockedNotice2.textContent = t(
          "detail.hotswap.disabledReason",
          { state: kakera.formatState(task.state) },
          'Atomic Hot-Swap cannot run while the task is in "' + task.state + '" state.'
        );
        reconcileChildren(hsCard, [hsHead, hsDescEl, blockedNotice1, blockedNotice2]);
        return;
      }

      uTa.disabled = dState.hotswapSaving;
      hTa.disabled = dState.hotswapSaving;
      submitBtn.disabled = dState.hotswapSaving;
      if (uTa.value !== dState.hotswapUris) uTa.value = dState.hotswapUris;
      if (hTa.value !== dState.hotswapHeaders) hTa.value = dState.hotswapHeaders;

      const hsErrText = dState.hotswapError ? renderErrorDescriptor(dState.hotswapError) : "";
      if (hsErrText) {
        errBox.textContent = hsErrText;
        reconcileChildren(form, [uField, hField, errBox, submitBtn]);
      } else {
        reconcileChildren(form, [uField, hField, submitBtn]);
      }
      reconcileChildren(hsCard, [hsHead, hsDescEl, form]);
    }

    update(initialTask);
    return {
      key: "uris",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
    };
  }

  // =========================================================================
  // Tab 4: Servers Controller (Persistent Table-Wrap + Keyed Row Pool)
  // =========================================================================
  function createServersController() {
    const wrap = makeEl("div", "detail-tab-panel");
    const emptyEl = makeEl("div", "empty-state", t("detail.servers.empty", null, "No active server connections for this task."));

    const tableWrap = makeEl("div", "table-wrap");
    const table = makeEl("table", "table");
    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    const cols = [
      t("detail.servers.colUri", null, "Original URI"),
      t("detail.servers.colCurrentUri", null, "Current URI"),
      t("detail.servers.colSpeed", null, "Download Speed"),
    ];
    for (let i = 0; i < cols.length; i++) {
      const th = makeEl("th", "", cols[i]);
      th.scope = "col";
      hr.appendChild(th);
    }
    thead.appendChild(hr);
    const tbody = document.createElement("tbody");
    table.append(thead, tbody);
    tableWrap.appendChild(table);

    const rowPool = new Map();

    function createRow() {
      const tr = document.createElement("tr");
      const tdUri = makeEl("td", "table-mono", "");
      const tdCur = document.createElement("td");
      const curSpan = makeEl("span", "table-mono", "");
      const redirBadge = makeEl("span", "badge badge-active", t("detail.servers.redirected", null, "Redirected"));
      const tdSpeed = makeEl("td", "table-num", "");
      tr.append(tdUri, tdCur, tdSpeed);
      return { tr, tdUri, tdCur, curSpan, redirBadge, tdSpeed };
    }

    function update() {
      const servers = Array.isArray(dState.servers) ? dState.servers : [];
      if (servers.length === 0) {
        reconcileChildren(wrap, [emptyEl]);
        return;
      }

      const counts = new Map();
      const seenKeys = new Set();
      const desiredRows = [];
      for (let i = 0; i < servers.length; i++) {
        const srv = servers[i];
        const baseKey = String(srv.uri || "") + "\0" + String(srv.current_uri || "");
        const occ = counts.get(baseKey) || 0;
        counts.set(baseKey, occ + 1);
        const key = baseKey + "\0" + String(occ);
        seenKeys.add(key);

        let row = rowPool.get(key);
        if (!row) {
          row = createRow();
          rowPool.set(key, row);
        }
        row.tdUri.textContent = String(srv.uri || "");
        row.curSpan.textContent = String(srv.current_uri || srv.uri || "");
        const redirected = Boolean(srv.current_uri && srv.uri && srv.current_uri !== srv.uri);
        reconcileChildren(row.tdCur, redirected ? [row.curSpan, row.redirBadge] : [row.curSpan]);
        row.tdSpeed.textContent = kakera.formatSpeed(srv.download_speed || 0);
        desiredRows.push(row.tr);
      }

      rowPool.forEach((_v, k) => {
        if (!seenKeys.has(k)) rowPool.delete(k);
      });

      reconcileChildren(tbody, desiredRows);
      reconcileChildren(wrap, [tableWrap]);
    }

    update();
    return {
      key: "servers",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
    };
  }

  // =========================================================================
  // Tab 5: Peers Controller (Persistent Summary + Table-Wrap + Keyed Row Pool)
  // =========================================================================
  function createPeersController(initialTask) {
    const wrap = makeEl("div", "detail-tab-panel");
    const emptyEl = makeEl("div", "empty-state", t("detail.peers.empty", null, "No BitTorrent peers connected."));

    const summaryEl = makeEl("div", "detail-summary-row");
    const totalBadgeEl = makeEl("span", "badge badge-muted", "");
    const seederBadgeEl = makeEl("span", "badge badge-active", "");
    summaryEl.append(totalBadgeEl, seederBadgeEl);

    const tableWrap = makeEl("div", "table-wrap");
    const table = makeEl("table", "table");
    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    const cols = [
      { label: t("detail.peers.colAddress", null, "Address") },
      { label: t("detail.peers.colPeerId", null, "Peer ID") },
      { label: t("detail.peers.colProgress", null, "Progress") },
      { label: t("detail.peers.colRole", null, "Role") },
      { label: t("detail.peers.colFlags", null, "Choke State") },
      {
        label: t("detail.peers.colDl", null, "DL Speed"),
        title: t("detail.peers.colDlTitle", null, "Speed this peer downloads from you"),
      },
      {
        label: t("detail.peers.colUl", null, "UL Speed"),
        title: t("detail.peers.colUlTitle", null, "Speed this peer uploads to you"),
      },
    ];
    for (let i = 0; i < cols.length; i++) {
      const th = makeEl("th", "", cols[i].label);
      th.scope = "col";
      if (cols[i].title) th.title = cols[i].title;
      hr.appendChild(th);
    }
    thead.appendChild(hr);
    const tbody = document.createElement("tbody");
    table.append(thead, tbody);
    tableWrap.appendChild(table);

    const rowPool = new Map();

    function createRow() {
      const tr = document.createElement("tr");
      const tdAddr = makeEl("td", "table-mono", "");
      const tdPeerId = makeEl("td", "table-mono", "");
      const tdProg = makeEl("td", "table-num", "");
      const tdRole = makeEl("td", "", "");
      const tdFlags = makeEl("td", "", "");
      const tdDl = makeEl("td", "table-num", "");
      const tdUl = makeEl("td", "table-num", "");
      tr.append(tdAddr, tdPeerId, tdProg, tdRole, tdFlags, tdDl, tdUl);
      return { tr, tdAddr, tdPeerId, tdProg, tdRole, tdFlags, tdDl, tdUl };
    }

    function update(task) {
      const peers = Array.isArray(dState.peers) ? dState.peers : [];
      if (peers.length === 0) {
        reconcileChildren(wrap, [emptyEl]);
        return;
      }

      let seederCount = 0;
      for (let i = 0; i < peers.length; i++) {
        if (peers[i].seeder) seederCount++;
      }
      totalBadgeEl.textContent = t("detail.peers.totalCount", { count: peers.length }, "Peers: " + peers.length);
      seederBadgeEl.textContent = t("detail.peers.seederCount", { count: seederCount }, "Seeders: " + seederCount);

      const numPieces = task && task.progress ? Number(task.progress.num_pieces) || 0 : 0;
      const counts = new Map();
      const seenKeys = new Set();
      const desiredRows = [];
      for (let i = 0; i < peers.length; i++) {
        const p = peers[i];
        const addr = (p.ip && String(p.ip).includes(":") ? "[" + p.ip + "]" : String(p.ip || "")) + (p.port ? ":" + p.port : "");
        const baseKey = addr + "\0" + String(p.peer_id || "");
        const occ = counts.get(baseKey) || 0;
        counts.set(baseKey, occ + 1);
        const key = baseKey + "\0" + String(occ);
        seenKeys.add(key);

        let row = rowPool.get(key);
        if (!row) {
          row = createRow();
          rowPool.set(key, row);
        }
        row.tdAddr.textContent = addr;
        row.tdPeerId.textContent = String(p.peer_id || "--");
        row.tdProg.textContent = p.bitfield ? bitfieldProgressPct(p.bitfield, numPieces) + "%" : "--";
        row.tdRole.textContent = p.seeder
          ? t("detail.peers.roleSeeder", null, "Seeder")
          : t("detail.peers.rolePeer", null, "Peer");
        row.tdFlags.textContent =
          (p.am_choking ? t("detail.peers.amChoking", null, "Me: Choking") : t("detail.peers.amUnchoked", null, "Me: Open")) +
          " / " +
          (p.peer_choking ? t("detail.peers.peerChoking", null, "Peer: Choking") : t("detail.peers.peerUnchoked", null, "Peer: Open"));
        // Display speeds from the peer's perspective (matching AriaNg / Aria2 Explorer):
        // API download_speed = bytes/s we obtain from the peer (peer's upload to us);
        // API upload_speed   = bytes/s we send to the peer (peer's download from us).
        row.tdDl.textContent = kakera.formatSpeed(p.upload_speed || 0);
        row.tdUl.textContent = kakera.formatSpeed(p.download_speed || 0);
        desiredRows.push(row.tr);
      }

      rowPool.forEach((_v, k) => {
        if (!seenKeys.has(k)) rowPool.delete(k);
      });

      reconcileChildren(tbody, desiredRows);
      reconcileChildren(wrap, [summaryEl, tableWrap]);
    }

    update(initialTask);
    return {
      key: "peers",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
    };
  }

  // =========================================================================
  // Tab 6: Trackers Controller (Persistent Toolbar + Table-Wrap + Keyed Pool)
  // =========================================================================
  function trackerStatusRank(tr) {
    const raw = String(tr && tr.status ? tr.status : "").toLowerCase();
    if (raw === "working" || raw === "ok" || (raw === "" && tr && tr.announce_success)) {
      return 0;
    }
    if (raw === "updating" || raw === "announcing") {
      return 1;
    }
    if (raw === "not_contacted") {
      return 2;
    }
    if (raw === "not_working" || raw === "error" || (tr && tr.message && !tr.announce_success)) {
      return 3;
    }
    if (raw === "disabled") {
      return 4;
    }
    return 5;
  }

  function sortTrackersForDisplay(trackers) {
    return trackers
      .map((tr, index) => ({ tr, index, rank: trackerStatusRank(tr), tier: Number(tr && tr.tier) || 0 }))
      .sort((a, b) => a.rank - b.rank || a.tier - b.tier || a.index - b.index)
      .map((item) => item.tr);
  }

  function formatTrackerStatus(tr) {
    const raw = String(tr && tr.status ? tr.status : "").toLowerCase();
    if (raw === "working" || raw === "ok" || (raw === "" && tr && tr.announce_success)) {
      return { text: t("detail.trackers.statusOk", null, "OK"), cls: "badge-ok" };
    }
    if (raw === "updating" || raw === "announcing") {
      return { text: t("detail.trackers.statusWorking", null, "Working"), cls: "badge-active" };
    }
    if (raw === "disabled") {
      return { text: t("detail.trackers.statusDisabled", null, "Disabled"), cls: "badge-muted" };
    }
    if (raw === "not_contacted") {
      return { text: t("detail.trackers.statusNotContacted", null, "Not Contacted"), cls: "badge-muted" };
    }
    if (raw === "not_working" || raw === "error" || (tr && tr.message && !tr.announce_success)) {
      return { text: t("detail.trackers.statusError", null, "Error"), cls: "badge-err" };
    }
    return { text: raw || "--", cls: "badge-muted" };
  }

  function createTrackersController(initialTask) {
    const wrap = makeEl("div", "detail-tab-panel");
    const bar = makeEl("div", "detail-trackers-toolbar");
    const btnReannounce = makeEl("button", "btn btn-secondary btn-sm", t("detail.trackers.reannounce", null, "Reannounce Now"));
    btnReannounce.type = "button";
    btnReannounce.setAttribute("data-detail-reannounce", "true");
    btnReannounce.addEventListener("click", async () => {
      if (dState.reannouncing) return;
      const curTask = dState.task;
      if (!curTask || !curTask.id) return;
      const targetTaskId = curTask.id;
      const epoch = dState.drawerEpoch;
      dState.reannouncing = true;
      renderDrawer();
      try {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(targetTaskId) + "/reannounce", { method: "POST" });
        kakera.showToast("toast.reannounceSuccess", null, "success", "Tracker reannounce requested.");
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.reannouncing = false;
          renderDrawer();
          loadTaskDetail(true);
        }
      } catch (err) {
        kakera.showError("toast.reannounceFailed", null, err, "Tracker reannounce failed: {message}");
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.reannouncing = false;
          renderDrawer();
        }
      }
    });
    bar.appendChild(btnReannounce);

    const emptyEl = makeEl("div", "empty-state", t("detail.trackers.empty", null, "No trackers reported for this BitTorrent task."));

    const tableWrap = makeEl("div", "table-wrap");
    const table = makeEl("table", "table detail-trackers-table");
    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    const cols = [
      t("detail.trackers.colTier", null, "Tier"),
      t("detail.trackers.colUrl", null, "Tracker URL"),
      t("detail.trackers.colStatus", null, "Status"),
      t("detail.trackers.colPeers", null, "Peers / Seeds / Leeches"),
      t("detail.trackers.colAnnounce", null, "Last / Next Announce"),
      t("detail.trackers.colMessage", null, "Message"),
    ];
    for (let i = 0; i < cols.length; i++) {
      const th = makeEl("th", "", cols[i]);
      th.scope = "col";
      hr.appendChild(th);
    }
    thead.appendChild(hr);
    const tbody = document.createElement("tbody");
    table.append(thead, tbody);
    tableWrap.appendChild(table);

    const rowPool = new Map();

    function createRow() {
      const tr = document.createElement("tr");
      const tdTier = makeEl("td", "table-num", "");
      const tdUrl = makeEl("td", "table-mono", "");
      const tdStatus = document.createElement("td");
      const statusBadge = makeEl("span", "badge badge-muted", "");
      tdStatus.appendChild(statusBadge);
      const tdPeers = makeEl("td", "table-num", "");
      const tdAnn = document.createElement("td");
      const tdMsg = makeEl("td", "", "");
      tr.append(tdTier, tdUrl, tdStatus, tdPeers, tdAnn, tdMsg);
      return { tr, tdTier, tdUrl, statusBadge, tdPeers, tdAnn, tdMsg };
    }

    function update(task) {
      if (!task) return;
      btnReannounce.textContent = dState.reannouncing
        ? t("detail.trackers.reannouncing", null, "Reannouncing...")
        : t("detail.trackers.reannounce", null, "Reannounce Now");
      btnReannounce.disabled = dState.reannouncing || STOPPED_STATES.has(task.state);

      const trackers = sortTrackersForDisplay(Array.isArray(dState.trackers) ? dState.trackers : []);
      if (trackers.length === 0) {
        reconcileChildren(wrap, [bar, emptyEl]);
        return;
      }

      const counts = new Map();
      const seenKeys = new Set();
      const desiredRows = [];
      for (let i = 0; i < trackers.length; i++) {
        const trk = trackers[i];
        const baseKey = String(trk.url || "") + "\0" + String(Number(trk.tier) || 0);
        const occ = counts.get(baseKey) || 0;
        counts.set(baseKey, occ + 1);
        const key = baseKey + "\0" + String(occ);
        seenKeys.add(key);

        let row = rowPool.get(key);
        if (!row) {
          row = createRow();
          rowPool.set(key, row);
        }
        row.tdTier.textContent = "T" + String(Number(trk.tier) || 0);
        row.tdUrl.textContent = String(trk.url || "");
        const st = formatTrackerStatus(trk);
        row.statusBadge.className = "badge " + st.cls;
        row.statusBadge.textContent = st.text;
        row.tdPeers.textContent =
          String(Number(trk.num_peers) || 0) + " / " +
          String(Number(trk.num_seeds) || 0) + " / " +
          String(Number(trk.num_leeches) || 0);

        const lastStr = trk.last_announce_at ? kakera.formatTimestamp(trk.last_announce_at) : "--";
        const nextStr = trk.next_announce_at
          ? t("detail.trackers.nextPrefix", { time: kakera.formatTimestamp(trk.next_announce_at) }, "Next: " + kakera.formatTimestamp(trk.next_announce_at))
          : "";
        row.tdAnn.textContent = nextStr ? lastStr + " · " + nextStr : lastStr;
        row.tdMsg.textContent = String(trk.message || "--");
        desiredRows.push(row.tr);
      }

      rowPool.forEach((_v, k) => {
        if (!seenKeys.has(k)) rowPool.delete(k);
      });

      reconcileChildren(tbody, desiredRows);
      reconcileChildren(wrap, [bar, tableWrap]);
    }

    update(initialTask);
    return {
      key: "trackers",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
    };
  }

  // =========================================================================
  // Tab 7: Pieces Controller (Persistent Header/Legend + Grid/Canvas In-Place)
  // =========================================================================
  function createPiecesController(initialTask) {
    const wrap = makeEl("div", "detail-tab-panel");
    const emptyEl = makeEl("div", "empty-state", t("detail.pieces.empty", null, "Piece map is not available until the download size is known."));

    const head = makeEl("div", "detail-pieces-head");
    const statsSpan = makeEl("span", "", "");
    const sizeSpan = makeEl("span", "field-hint", "");
    head.append(statsSpan, sizeSpan);

    const legend = makeEl("div", "detail-pieces-legend");
    legend.append(
      makeEl("span", "piece-legend-item piece-legend-done", t("detail.pieces.legendDone", null, "Completed")),
      makeEl("span", "piece-legend-item piece-legend-todo", t("detail.pieces.legendTodo", null, "Remaining"))
    );

    // Small-count DOM grid
    const gridEl = makeEl("div", "piece-grid");
    let gridCells = [];
    let gridDoneState = [];
    let renderedGridCount = 0;

    // Large-count Canvas heatmap (preserves hover state across updates)
    const canvasEl = document.createElement("canvas");
    canvasEl.className = "piece-canvas";
    const hintEl = makeEl("p", "field-hint", "");

    let latestBits = [];
    let latestNumPieces = 0;
    let latestBuckets = 1;
    let hasHovered = false;
    let lastHoverX = -1;

    function renderCanvasHoverText(normX) {
      if (latestNumPieces <= 0) return;
      const idx = Math.min(latestNumPieces - 1, Math.floor(normX * latestNumPieces));
      if (latestBuckets > 1) {
        const rangeStart = Math.floor(idx / latestBuckets) * latestBuckets;
        const rangeEnd = Math.min(latestNumPieces - 1, rangeStart + latestBuckets - 1);
        let doneInRange = 0;
        for (let k = rangeStart; k <= rangeEnd; k++) {
          if (latestBits[k]) doneInRange++;
        }
        hintEl.textContent = t(
          "detail.pieces.canvasRange",
          { start: rangeStart, end: rangeEnd, done: doneInRange, count: rangeEnd - rangeStart + 1 },
          "Pieces #" + rangeStart + "–#" + rangeEnd + ": " + doneInRange + " / " + (rangeEnd - rangeStart + 1) + " completed"
        );
      } else {
        const stLabel = latestBits[idx]
          ? t("detail.pieces.legendDone", null, "Completed")
          : t("detail.pieces.legendTodo", null, "Remaining");
        hintEl.textContent = t("detail.pieces.canvasSingle", { index: idx, status: stLabel }, "Piece #" + idx + ": " + stLabel);
      }
    }

    canvasEl.addEventListener("mousemove", (ev) => {
      if (typeof canvasEl.getBoundingClientRect !== "function" || latestNumPieces <= 0) return;
      const rect = canvasEl.getBoundingClientRect();
      if (rect.width <= 0 || rect.height <= 0) return;
      const x = Math.max(0, Math.min(0.999, (ev.clientX - rect.left) / rect.width));
      hasHovered = true;
      lastHoverX = x;
      renderCanvasHoverText(x);
    });

    function update(task) {
      if (!task) return;
      const prog = task.progress || {};
      const numPieces = Number(prog.num_pieces) || 0;
      const pieceLength = Number(prog.piece_length) || 0;
      if (numPieces <= 0 || !prog.bitfield) {
        reconcileChildren(wrap, [emptyEl]);
        return;
      }

      const bits = decodeBitfield(prog.bitfield, numPieces);
      let completed = 0;
      for (let i = 0; i < bits.length; i++) {
        if (bits[i]) completed++;
      }
      const pct = formatPiecePct(completed, numPieces);

      statsSpan.textContent = t(
        "detail.pieces.completedStats",
        { completed, total: numPieces, pct },
        "Pieces: " + completed + " / " + numPieces + " (" + pct + "%)"
      );
      sizeSpan.textContent = t(
        "detail.pieces.pieceSize",
        { size: kakera.formatBytes(pieceLength) },
        "Piece size: " + kakera.formatBytes(pieceLength)
      );

      if (numPieces <= 512) {
        if (renderedGridCount !== numPieces) {
          gridCells = new Array(numPieces);
          gridDoneState = new Array(numPieces);
          for (let i = 0; i < numPieces; i++) {
            const done = Boolean(bits[i]);
            const cell = makeEl("span", "piece-cell" + (done ? " piece-done" : " piece-todo"));
            cell.title = done
              ? t("detail.pieces.cellTitleDone", { index: i }, "Piece #" + i + " — Completed")
              : t("detail.pieces.cellTitleTodo", { index: i }, "Piece #" + i + " — Remaining");
            gridCells[i] = cell;
            gridDoneState[i] = done;
          }
          gridEl.replaceChildren(...gridCells);
          renderedGridCount = numPieces;
        } else {
          for (let i = 0; i < numPieces; i++) {
            const done = Boolean(bits[i]);
            if (gridDoneState[i] !== done) {
              const cell = gridCells[i];
              setClass(cell, "piece-done", done);
              setClass(cell, "piece-todo", !done);
              cell.title = done
                ? t("detail.pieces.cellTitleDone", { index: i }, "Piece #" + i + " — Completed")
                : t("detail.pieces.cellTitleTodo", { index: i }, "Piece #" + i + " — Remaining");
              gridDoneState[i] = done;
            }
          }
        }
        reconcileChildren(wrap, [head, legend, gridEl]);
      } else {
        const cols = 128;
        const rows = Math.ceil(numPieces / cols);
        const w = cols * 4;
        const h = Math.min(480, Math.max(40, rows * 4));
        if (canvasEl.width !== w) canvasEl.width = w;
        if (canvasEl.height !== h) canvasEl.height = h;
        const buckets = Math.max(1, Math.ceil(numPieces / (cols * Math.floor(h / 4))));

        latestBits = bits;
        latestNumPieces = numPieces;
        latestBuckets = buckets;

        const ctx = canvasEl.getContext ? canvasEl.getContext("2d") : null;
        if (ctx) {
          if (typeof ctx.clearRect === "function") {
            ctx.clearRect(0, 0, w, h);
          }
          const cellRows = Math.ceil(numPieces / (cols * buckets));
          for (let r = 0; r < cellRows; r++) {
            for (let c = 0; c < cols; c++) {
              const start = (r * cols + c) * buckets;
              if (start >= numPieces) break;
              const end = Math.min(numPieces, start + buckets);
              let doneCount = 0;
              for (let k = start; k < end; k++) {
                if (bits[k]) doneCount++;
              }
              const ratio = doneCount / (end - start);
              ctx.fillStyle = ratio >= 1 ? "#22c55e" : ratio > 0 ? "#86efac" : "#334155";
              ctx.fillRect(c * 4, r * 4, 3, 3);
            }
          }
        }

        if (hasHovered && lastHoverX >= 0) {
          renderCanvasHoverText(lastHoverX);
        } else {
          hintEl.textContent = t(
            "detail.pieces.canvasHint",
            { total: numPieces },
            "Hover over the heatmap to inspect piece indices (" + numPieces + " pieces)."
          );
        }
        reconcileChildren(wrap, [head, legend, canvasEl, hintEl]);
      }
    }

    update(initialTask);
    return {
      key: "pieces",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
    };
  }

  // =========================================================================
  // Tab 8: Options Controller (Persistent Form + fieldsByKey Map)
  // =========================================================================
  function hasPartialData(task) {
    if (!task) return false;
    if (task.progress && Number(task.progress.completed_length) > 0) return true;
    if (Array.isArray(task.files) && task.files.length > 0 && Number(task.files[0].completed_length) > 0) return true;
    return false;
  }

  function getOptionLockReason(task, key) {
    if (!task) return "";
    if (task.state === "finalizing" || STOPPED_STATES.has(task.state)) {
      return t("detail.options.disabledTerminal", null, "Task is in a read-only state.");
    }
    if (ACTIVE_STATES.has(task.state) && (key === "dir" || key === "out" || key === "temp_dir")) {
      return t("detail.options.disabledActivePath", null, "Cannot be changed while the task is active.");
    }
    if (key === "out" && hasPartialData(task)) {
      return t("detail.options.disabledOutPartial", null, "Cannot be changed while active or after partial data exists.");
    }
    if (key === "select_file" && (task.state === "seeding" || task.state === "verifying")) {
      return t("detail.options.disabledSelectFileState", null, "Cannot be changed while verifying or seeding.");
    }
    return "";
  }

  function formatOptionDisplayValue(val) {
    if (val === undefined || val === null || val === "") return "--";
    if (Array.isArray(val)) return val.join(", ");
    if (typeof val === "boolean") return val ? t("taxonomy.on", null, "On") : t("taxonomy.off", null, "Off");
    return String(val);
  }

  function formatOptionValidationError(res, fallback) {
    const fb = fallback || "Invalid value";
    if (!res || typeof res !== "object") return fb;
    if (typeof res.message === "string" && res.message.trim()) return res.message;
    if (res.error && typeof res.error === "object") {
      if (kakera && typeof kakera.renderMessage === "function") {
        const rendered = kakera.renderMessage(res.error);
        if (rendered) return rendered;
      }
      if (res.error.key) {
        return t(res.error.key, res.error.params || null, res.error.fallback || fb);
      }
      if (typeof res.error.fallback === "string" && res.error.fallback) {
        return res.error.fallback;
      }
    }
    if (typeof res.error === "string" && res.error) return res.error;
    if (res.errorKey) {
      return t(res.errorKey, res.errorParams || null, res.fallback || fb);
    }
    if (typeof res.fallback === "string" && res.fallback) return res.fallback;
    return fb;
  }

  function createOptionsController(initialTask) {
    const wrap = makeEl("div", "detail-tab-panel");
    const to = getTaskOptions();
    const defs = to && typeof to.getOptionsForScope === "function" ? to.getOptionsForScope("task") : [];
    if (!defs || defs.length === 0) {
      wrap.appendChild(makeEl("div", "empty-state", t("detail.options.emptySchema", null, "Task option schema is unavailable.")));
      return {
        key: "options",
        taskId: dState.taskId,
        localeKey: localeSig(),
        el: wrap,
        update() {},
      };
    }

    const lockedBannerEl = makeEl("div", "detail-notice", "");
    const redactedNoteEl = makeEl(
      "p",
      "field-hint",
      t("detail.options.redactedNote", null, "Sensitive fields (referer, header, proxy_override) are redacted on read and are only sent if you enter a new value.")
    );

    const form = makeEl("form", "detail-options-form");
    form.noValidate = true;
    const formTitleEl = makeEl("h4", "detail-card-title", t("detail.options.categoryFallback", null, "Task Options"));
    const list = makeEl("div", "detail-options-grid");

    const footer = makeEl("div", "detail-options-footer");
    const dirtyLabelEl = makeEl("span", "field-hint", "");
    const btns = makeEl("div", "button-row");
    const discardBtn = makeEl("button", "btn btn-secondary btn-sm", t("detail.options.discard", null, "Discard"));
    discardBtn.type = "button";
    const saveBtn = makeEl("button", "btn btn-primary btn-sm", t("detail.options.save", null, "Save Options"));
    saveBtn.type = "submit";
    btns.append(discardBtn, saveBtn);
    footer.append(dirtyLabelEl, btns);

    function updateOptionsFooter() {
      const dirtyCount = dState.optionsDraft.size + dState.optionsCleared.size;
      dirtyLabelEl.textContent = dirtyCount > 0
        ? t("detail.options.dirtyCount", { count: dirtyCount }, dirtyCount + " unsaved change(s)")
        : "";
      discardBtn.disabled = dirtyCount === 0 || dState.optionsSaving;
      saveBtn.disabled = dirtyCount === 0 || dState.optionsSaving;
      syncUnsavedBadge();
    }

    const fieldsByKey = new Map();

    for (let i = 0; i < defs.length; i++) {
      const def = defs[i];
      const key = def.key;
      const isRedacted = Boolean(def.redacted) || REDACTED_OPT_KEYS.has(key);

      const card = makeEl("div", "field detail-opt-card");
      card.setAttribute("data-task-opt", key);

      const header = makeEl("div", "field-label-row");
      const lbl = makeEl("label", "field-label", def.labelKey ? t(def.labelKey, null, key) : key);
      lbl.setAttribute("for", "detail-opt-" + key);
      const statusBadge = makeEl("span", "badge badge-muted", "");
      const resetBtn = makeEl("button", "btn btn-ghost btn-xs", "");
      resetBtn.type = "button";
      resetBtn.setAttribute("data-task-opt-reset", key);

      let controlEl = null;
      let kind = "input";

      const fh = {
        def,
        key,
        isRedacted,
        kind,
        card,
        header,
        lbl,
        statusBadge,
        resetBtn,
        controlEl: null,
        effHintEl: makeEl("span", "field-hint", ""),
        lockNoteEl: makeEl("span", "field-disabled-note", ""),
        hasOverride: false,
        origStr: "",
      };

      resetBtn.addEventListener("click", () => {
        if (dState.optionsCleared.has(key)) {
          dState.optionsCleared.delete(key);
        } else {
          dState.optionsCleared.add(key);
          dState.optionsDraft.delete(key);
        }
        update(dState.task, { forceSyncKey: key });
      });

      if (def.valueKind === "bool") {
        kind = "bool";
        const sel = document.createElement("select");
        sel.id = "detail-opt-" + key;
        sel.className = "select-control";
        const choices = [
          { v: "", l: t("taxonomySettings.inherit", null, "Inherit") },
          { v: "true", l: t("taxonomy.on", null, "On") },
          { v: "false", l: t("taxonomy.off", null, "Off") },
        ];
        for (let j = 0; j < choices.length; j++) {
          const o = document.createElement("option");
          o.value = choices[j].v;
          o.textContent = choices[j].l;
          sel.appendChild(o);
        }
        sel.addEventListener("change", () => {
          dState.optionsCleared.delete(key);
          if (sel.value === "") {
            if (fh.hasOverride) dState.optionsCleared.add(key);
            dState.optionsDraft.delete(key);
          } else if (sel.value === fh.origStr) {
            dState.optionsDraft.delete(key);
          } else {
            dState.optionsDraft.set(key, sel.value);
          }
          update(dState.task);
        });
        controlEl = sel;
      } else if (def.valueKind === "string_slice" || key === "header") {
        kind = "textarea";
        const ta = document.createElement("textarea");
        ta.id = "detail-opt-" + key;
        ta.rows = 2;
        ta.spellcheck = false;
        const syncTextarea = () => {
          dState.optionsCleared.delete(key);
          if (ta.value === fh.origStr) {
            dState.optionsDraft.delete(key);
          } else {
            dState.optionsDraft.set(key, ta.value);
          }
          updateOptionsFooter();
        };
        ta.addEventListener("input", syncTextarea);
        ta.addEventListener("change", syncTextarea);
        controlEl = ta;
      } else {
        kind = "input";
        const inp = document.createElement("input");
        inp.id = "detail-opt-" + key;
        inp.type = def.valueKind === "int" || def.valueKind === "float" ? "number" : "text";
        if (def.valueKind === "int") inp.step = "1";
        if (def.valueKind === "float") inp.step = "any";
        if (inp.type === "number") {
          inp.addEventListener("wheel", (e) => e.preventDefault(), { passive: false });
        }
        inp.spellcheck = false;
        const syncInput = () => {
          dState.optionsCleared.delete(key);
          if (inp.value === fh.origStr) {
            dState.optionsDraft.delete(key);
          } else {
            dState.optionsDraft.set(key, inp.value);
          }
          updateOptionsFooter();
        };
        inp.addEventListener("input", syncInput);
        inp.addEventListener("change", syncInput);
        controlEl = inp;
      }

      fh.kind = kind;
      fh.controlEl = controlEl;
      fieldsByKey.set(key, fh);
      list.appendChild(card);
    }

    discardBtn.addEventListener("click", () => {
      dState.optionsDraft.clear();
      dState.optionsCleared.clear();
      update(dState.task, { forceSyncControls: true });
    });

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      if (dState.optionsSaving) return;
      const curTask = dState.task;
      if (!curTask || !curTask.id) return;

      const patch = {};
      dState.optionsCleared.forEach((key) => {
        patch[key] = null;
      });

      let firstErr = "";
      dState.optionsDraft.forEach((rawVal, key) => {
        if (firstErr) return;
        const trimmed = String(rawVal || "").trim();
        const isRedacted = REDACTED_OPT_KEYS.has(key);
        if (trimmed === "") {
          if (!isRedacted) patch[key] = null;
          return;
        }
        if (to && typeof to.validateOption === "function") {
          const res = to.validateOption(key, key === "header" ? String(rawVal) : trimmed, t);
          if (res && !res.ok) {
            const msg = formatOptionValidationError(res, "Invalid value");
            firstErr = t("detail.options.validationFailed", { key, message: msg }, 'Option "' + key + '": ' + msg);
            return;
          }
          patch[key] = res && res.value !== undefined ? res.value : trimmed;
        } else {
          patch[key] = trimmed;
        }
      });

      if (firstErr) {
        kakera.toast(firstErr, "error");
        return;
      }
      if (Object.keys(patch).length === 0) return;

      const targetTaskId = curTask.id;
      const epoch = dState.drawerEpoch;
      dState.optionsSaving = true;
      renderDrawer();
      try {
        const res = await kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(targetTaskId) + "/options", {
          method: "PATCH",
          body: patch,
        });
        kakera.showToast("detail.options.saved", null, "success", "Task options updated.");
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.optionsEffective = res && res.effective ? res.effective : dState.optionsEffective;
          dState.optionsOverrides = res && res.overrides ? res.overrides : dState.optionsOverrides;
          dState.optionsDraft.clear();
          dState.optionsCleared.clear();
          dState.optionsSaving = false;
          if (
            activeTabCtrl &&
            activeTabCtrl.key === "options" &&
            activeTabCtrl.taskId === dState.taskId &&
            activeTabCtrl.localeKey === localeSig()
          ) {
            activeTabCtrl.update(dState.task, { forceSyncControls: true });
            syncHeader(dState.task);
          } else {
            renderDrawer();
          }
          loadTaskDetail(true);
        }
      } catch (err) {
        kakera.showError("detail.options.saveFailed", null, err);
        if (isCurrentDrawer(epoch, targetTaskId)) {
          dState.optionsSaving = false;
          renderDrawer();
        }
      }
    });

    function update(task, opts) {
      if (!task) return;
      const forceSyncControls = Boolean(opts && opts.forceSyncControls);
      const forceSyncKey = opts && opts.forceSyncKey ? String(opts.forceSyncKey) : "";
      const lockedAll = task.state === "finalizing" || STOPPED_STATES.has(task.state);
      const eff = dState.optionsEffective || {};
      const ovr = dState.optionsOverrides || {};

      if (lockedAll) {
        lockedBannerEl.textContent = t(
          "detail.options.lockedBanner",
          { state: kakera.formatState(task.state) },
          'Task options are read-only while the task is in "' + task.state + '" state.'
        );
        reconcileChildren(wrap, [lockedBannerEl, redactedNoteEl, form]);
      } else {
        reconcileChildren(wrap, [redactedNoteEl, form]);
      }

      fieldsByKey.forEach((fh) => {
        const key = fh.key;
        const def = fh.def;
        const hasOverride = Object.prototype.hasOwnProperty.call(ovr, key) && ovr[key] !== null && ovr[key] !== undefined;
        const isResetMarked = dState.optionsCleared.has(key);
        const lockReason = getOptionLockReason(task, key);
        const disabled = Boolean(lockReason) || dState.optionsSaving;

        const origVal = hasOverride ? ovr[key] : "";
        const origStr = fh.isRedacted
          ? ""
          : (Array.isArray(origVal)
              ? origVal.join("\n")
              : (origVal === "" || origVal === null || origVal === undefined ? "" : String(origVal)));
        const draftStr = dState.optionsDraft.has(key) ? String(dState.optionsDraft.get(key)) : origStr;

        fh.hasOverride = hasOverride;
        fh.origStr = origStr;

        if (isResetMarked) {
          fh.statusBadge.className = "badge badge-warn";
          fh.statusBadge.textContent = t("detail.options.badgeWillReset", null, "Will Reset");
        } else if (hasOverride) {
          fh.statusBadge.className = "badge badge-active";
          fh.statusBadge.textContent = t("detail.options.badgeOverridden", null, "Overridden");
        } else {
          fh.statusBadge.className = "badge badge-muted";
          fh.statusBadge.textContent = t("detail.options.badgeInherited", null, "Inherited");
        }

        if (hasOverride && !disabled) {
          fh.resetBtn.textContent = isResetMarked
            ? t("detail.options.undoReset", null, "Keep")
            : t("detail.options.resetToInherited", null, "Reset");
          reconcileChildren(fh.header, [fh.lbl, fh.statusBadge, fh.resetBtn]);
        } else {
          reconcileChildren(fh.header, [fh.lbl, fh.statusBadge]);
        }

        fh.controlEl.disabled = disabled || isResetMarked;
        if (fh.kind === "textarea") {
          fh.controlEl.placeholder = fh.isRedacted && hasOverride
            ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
            : t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ...");
        } else if (fh.kind === "input") {
          fh.controlEl.placeholder = fh.isRedacted && hasOverride
            ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
            : (def.placeholder || "");
        }

        const isFocused = typeof document !== "undefined" && document.activeElement === fh.controlEl;
        const shouldSyncVal = forceSyncControls || forceSyncKey === key || (!dState.optionsDraft.has(key) && !isFocused);
        if (shouldSyncVal) {
          const desiredVal = fh.kind === "bool"
            ? (isResetMarked ? "" : (hasOverride || dState.optionsDraft.has(key) ? draftStr : ""))
            : draftStr;
          if (fh.controlEl.value !== desiredVal) {
            fh.controlEl.value = desiredVal;
          }
        }

        const cardNodes = [fh.header, fh.controlEl];
        if (Object.prototype.hasOwnProperty.call(eff, key)) {
          fh.effHintEl.textContent = t(
            "detail.options.effectiveValue",
            { value: formatOptionDisplayValue(eff[key]) },
            "Effective: " + formatOptionDisplayValue(eff[key])
          );
          cardNodes.push(fh.effHintEl);
        }
        if (lockReason) {
          fh.lockNoteEl.textContent = lockReason;
          cardNodes.push(fh.lockNoteEl);
        }
        reconcileChildren(fh.card, cardNodes);
      });

      reconcileChildren(form, lockedAll ? [formTitleEl, list] : [formTitleEl, list, footer]);
      updateOptionsFooter();
    }

    update(initialTask, { forceSyncControls: true });
    return {
      key: "options",
      taskId: dState.taskId,
      localeKey: localeSig(),
      el: wrap,
      update,
    };
  }

  // =========================================================================
  // Master Render Dispatcher (Persistent Shell + Mount-Once Tab Controllers)
  // =========================================================================
  function createTabController(tabId, task) {
    if (tabId === "overview") return createOverviewController(task);
    if (tabId === "files") return createFilesController(task);
    if (tabId === "uris") return createUrisController(task);
    if (tabId === "servers") return createServersController();
    if (tabId === "peers") return createPeersController(task);
    if (tabId === "trackers") return createTrackersController(task);
    if (tabId === "pieces") return createPiecesController(task);
    if (tabId === "options") return createOptionsController(task);
    return createOverviewController(task);
  }

  function renderBodyPlaceholder(mode, className, text) {
    activeTabCtrl = null;
    if (bodyPlaceholderMode !== mode || !bodyPlaceholderEl) {
      bodyPlaceholderMode = mode;
      bodyPlaceholderEl = makeEl("div", className, text);
      bodyEl.replaceChildren(bodyPlaceholderEl);
    } else {
      bodyPlaceholderEl.className = className;
      bodyPlaceholderEl.textContent = text;
    }
  }

  function renderDrawer() {
    if (!mountEl || !dState.open) return;
    dState.renderDeferred = false;

    if (!ensureShell()) return;

    const task = dState.task;
    const proto = task ? kakera.normalizeProtocol(task.protocol, task) : "unknown";
    const isBT = proto === "bt";

    syncHeader(task);

    if (dState.notFound) {
      syncActionBar(null);
      syncTabsBar(null, false);
      renderBodyPlaceholder("notFound", "empty-state", t("detail.notFound", null, "This task is no longer available."));
      return;
    }

    if (dState.loading && !task) {
      syncActionBar(null);
      syncTabsBar(null, false);
      renderBodyPlaceholder("loading", "empty-state", t("detail.loading", null, "Loading task details..."));
      return;
    }

    if (dState.error && !task) {
      syncActionBar(null);
      syncTabsBar(null, false);
      renderBodyPlaceholder("error", "alert", renderErrorDescriptor(dState.error));
      return;
    }

    if (!task) {
      syncActionBar(null);
      syncTabsBar(null, false);
      return;
    }

    syncActionBar(task);
    syncTabsBar(task, isBT);

    const curLocale = localeSig();
    bodyPlaceholderMode = "";
    bodyPlaceholderEl = null;

    if (
      !activeTabCtrl ||
      activeTabCtrl.key !== dState.activeTab ||
      activeTabCtrl.taskId !== dState.taskId ||
      activeTabCtrl.localeKey !== curLocale
    ) {
      activeTabCtrl = createTabController(dState.activeTab, task);
      bodyEl.replaceChildren(activeTabCtrl.el);
      if (dState.pendingScrollTopReset) {
        bodyEl.scrollTop = 0;
        dState.pendingScrollTopReset = false;
      }
    } else {
      activeTabCtrl.update(task);
      if (dState.pendingScrollTopReset) {
        bodyEl.scrollTop = 0;
        dState.pendingScrollTopReset = false;
      }
    }
  }

  function handleLiveTaskProgress(payload) {
    if (!dState.open || dState.notFound || !dState.task || !payload) return;
    const id = String(payload.task_id || "");
    if (!id || id !== dState.taskId) return;

    const prevProg = dState.task.progress || {};
    const prevMet = dState.task.metrics || {};
    const nextProg = payload.progress && typeof payload.progress === "object"
      ? Object.assign({}, prevProg, {
          total_length: payload.progress.total_length !== undefined ? payload.progress.total_length : prevProg.total_length,
          completed_length: payload.progress.completed_length !== undefined ? payload.progress.completed_length : prevProg.completed_length,
          uploaded_length: payload.progress.uploaded_length !== undefined ? payload.progress.uploaded_length : prevProg.uploaded_length,
        })
      : prevProg;
    const nextMet = payload.metrics && typeof payload.metrics === "object"
      ? Object.assign({}, prevMet, {
          download_speed: payload.metrics.download_speed !== undefined ? payload.metrics.download_speed : prevMet.download_speed,
          upload_speed: payload.metrics.upload_speed !== undefined ? payload.metrics.upload_speed : prevMet.upload_speed,
          connections: payload.metrics.connections !== undefined ? payload.metrics.connections : prevMet.connections,
          num_seeders: payload.metrics.num_seeders !== undefined ? payload.metrics.num_seeders : prevMet.num_seeders,
          verified_length: payload.metrics.verified_length !== undefined ? payload.metrics.verified_length : prevMet.verified_length,
        })
      : prevMet;

    dState.task = Object.assign({}, dState.task, { progress: nextProg, metrics: nextMet });

    if (dState.bodyScrolling || hasDrawerTextSelection()) {
      dState.renderDeferred = true;
      return;
    }

    if (activeTabCtrl && activeTabCtrl.key === "overview" && typeof activeTabCtrl.patchLiveProgress === "function") {
      activeTabCtrl.patchLiveProgress(dState.task);
    }
  }

  function handleLiveTaskStateChange(patchFn, payload) {
    if (!dState.open || dState.notFound || !dState.task || !payload) return;
    const id = String(payload.task_id || "");
    if (!id || id !== dState.taskId) return;
    const next = patchFn(dState.task, payload);
    if (!next) return;
    dState.task = next;
    if (shouldDeferDrawerRender()) {
      dState.renderDeferred = true;
    } else {
      renderDrawer();
    }
  }

  function mount() {
    mountEl = document.getElementById("detail-drawer-mount");
    if (kakera.bus && typeof kakera.bus.on === "function") {
      kakera.bus.on("detail:open", (payload) => {
        const id = payload && (payload.id || payload.task_id) ? String(payload.id || payload.task_id) : "";
        if (id) openDrawer(id);
      });
      kakera.bus.on("task:progress", handleLiveTaskProgress);
      kakera.bus.on("task:state", (payload) => {
        handleLiveTaskStateChange((cur, p) => {
          const patch = {};
          if (p.to) patch.state = String(p.to);
          if (p.protocol) patch.protocol = String(p.protocol);
          return Object.assign({}, cur, patch);
        }, payload);
      });
      kakera.bus.on("task:completed", (payload) => {
        handleLiveTaskStateChange((cur) => Object.assign({}, cur, { state: "completed" }), payload);
      });
      kakera.bus.on("task:errored", (payload) => {
        handleLiveTaskStateChange((cur, p) => Object.assign({}, cur, {
          state: "error",
          error_kind: p.error_kind ? String(p.error_kind) : cur.error_kind || "",
          error_message: p.message ? String(p.message) : cur.error_message || "",
        }), payload);
      });
      kakera.bus.on("task:removed", (payload) => {
        if (dState.open && payload && String(payload.task_id) === dState.taskId) {
          dState.notFound = true;
          dState.task = null;
          invalidateDrawerAsyncState();
          stopRefreshTimer();
          renderDrawer();
        }
      });
      kakera.bus.on("session:reset", closeDrawer);
      kakera.bus.on("view:changed", (payload) => {
        const nextView = payload && payload.view ? String(payload.view) : "";
        if (nextView && nextView !== "tasks" && dState.open) {
          closeDrawer();
        }
      });
      kakera.bus.on("taxonomy:changed", () => {
        if (dState.open && !dState.notFound && dState.activeTab === "overview") {
          if (shouldDeferDrawerRender()) {
            dState.renderDeferred = true;
          } else {
            renderDrawer();
          }
        }
      });
    }
    if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
      document.addEventListener("keydown", (ev) => {
        if (ev.key !== "Escape" || !dState.open || ev.defaultPrevented) return;
        if (typeof document.querySelector === "function" && document.querySelector("dialog[open]")) {
          return;
        }
        closeDrawer();
      });
      document.addEventListener("selectionchange", () => {
        if (dState.open && dState.renderDeferred) {
          flushDeferredRenderIfSafe();
        }
      });
    }
  }

  function onLocaleChange() {
    dState.localeVersion++;
    if (!dState.open) return;
    const hasBodyScroll = Boolean(bodyEl && typeof bodyEl.scrollTop === "number");
    const hasTabsScroll = Boolean(tabsBarEl && typeof tabsBarEl.scrollLeft === "number");
    const savedScrollTop = hasBodyScroll ? bodyEl.scrollTop : 0;
    const savedTabsScrollLeft = hasTabsScroll ? tabsBarEl.scrollLeft : 0;
    dState.pendingScrollTopReset = false;
    renderDrawer();
    syncDesktopViewportFit();
    if (hasBodyScroll && bodyEl) bodyEl.scrollTop = savedScrollTop;
    if (hasTabsScroll && tabsBarEl) tabsBarEl.scrollLeft = savedTabsScrollLeft;
  }

  kakera.register("detail", {
    mount,
    onLocaleChange,
    open: openDrawer,
    close: closeDrawer,
  });
})();
