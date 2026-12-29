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

  const TABS = ["overview", "files", "uris", "servers", "peers", "trackers", "pieces", "options"];

  const dState = {
    open: false,
    taskId: "",
    activeTab: "overview",
    loading: false,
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
    renderDeferred: false,
    refreshTimer: null,
  };

  let mountEl = null;
  let backdropEl = null;
  let drawerEl = null;
  let actionBarEl = null;
  let metaBadgesEl = null;
  let unsavedBadgeEl = null;

  function t(key, params, fallback) {
    return kakera.t(key, params, fallback);
  }

  function i18nKey(key) {
    return typeof kakera.i18nKey === "function" ? kakera.i18nKey(key) : key;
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

  function invalidateDrawerAsyncState() {
    dState.loadSeq++;
    dState.drawerEpoch++;
    dState.categorySeq++;
    dState.tagsSeq++;
    dState.filePrioritySeq++;
    dState.filePrioritySeqByIndex = new Map();
    dState.actionBusy = false;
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
    dState.tagInput = "";
    dState.categorySeq++;
    dState.tagsSeq++;
    dState.filePrioritySeq++;
    dState.filePrioritySeqByIndex = new Map();
    dState.renderDeferred = false;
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
      dState.task = kakera.state.tasksById.get(id) || null;
      dState.servers = [];
      dState.peers = [];
      dState.trackers = [];
      dState.optionsEffective = null;
      dState.optionsOverrides = null;
      resetDrafts();
      if (dState.task && typeof dState.task.dir === "string") {
        dState.relocateDir = dState.task.dir;
      }
    }
    renderDrawer();
    loadTaskDetail(false);
    startRefreshTimer();
  }

  function closeDrawer() {
    dState.open = false;
    dState.taskId = "";
    invalidateDrawerAsyncState();
    stopRefreshTimer();
    if (mountEl) {
      mountEl.replaceChildren();
    }
    backdropEl = null;
    drawerEl = null;
    actionBarEl = null;
    metaBadgesEl = null;
    unsavedBadgeEl = null;
  }

  async function loadTaskDetail(silent) {
    if (!dState.open || !dState.taskId) return;
    const seq = ++dState.loadSeq;
    const id = dState.taskId;
    const encId = encodeURIComponent(id);

    if (!silent && !dState.task) {
      dState.loading = true;
      renderDrawer();
    }

    try {
      const dto = await kakera.apiFetch("/kakera/api/v1/tasks/" + encId);
      if (seq !== dState.loadSeq || !dState.open) return;
      dState.task = dto;
      dState.notFound = false;
      dState.error = null;
      dState.loading = false;

      if (!dState.filesDirty && Array.isArray(dto.files)) {
        dState.filesDraftSelected = new Map();
        for (let i = 0; i < dto.files.length; i++) {
          dState.filesDraftSelected.set(dto.files[i].index, Boolean(dto.files[i].selected));
        }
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
      if (shouldDeferDrawerRender()) {
        dState.renderDeferred = true;
        return;
      }
      renderDrawer();
    } catch (err) {
      if (seq !== dState.loadSeq || !dState.open) return;
      dState.loading = false;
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

  function renderTaxonomyEditor(task) {
    const box = makeEl("section", "detail-card detail-taxonomy-editor");
    box.setAttribute("data-detail-taxonomy", "true");
    box.appendChild(makeEl("h4", "detail-card-title", t("detail.taxonomy.title", null, "Category & Tags")));

    const locked = task.state === "finalizing";
    if (locked) {
      box.appendChild(makeEl("div", "detail-notice", t("detail.taxonomy.lockedFinalizing", null, "Category and tags cannot be modified while finalizing.")));
    }

    const taxonomyEditor = makeEl("div", "detail-taxonomy-grid");
    const caps = kakera.state.capabilities || {};

    if (caps.hasCategories && kakera.taxonomy) {
      const catField = makeEl("div", "field");
      const catLbl = makeEl("label", "field-label", t("detail.taxonomy.categoryLabel", null, "Category"));
      catLbl.setAttribute("for", "detail-category-select");
      const sel = document.createElement("select");
      sel.id = "detail-category-select";
      sel.className = "select-control";
      sel.disabled = locked;
      const optNone = document.createElement("option");
      optNone.value = "";
      optNone.textContent = t("taxonomy.noneOption", null, "No category (global defaults)");
      sel.appendChild(optNone);
      const cats = kakera.taxonomy.getCategories();
      for (let i = 0; i < cats.length; i++) {
        const o = document.createElement("option");
        o.value = cats[i].name;
        o.textContent = cats[i].name;
        sel.appendChild(o);
      }
      sel.value = task.category || "";
      sel.addEventListener("change", async () => {
        const nextCat = sel.value || null;
        const targetTaskId = task.id;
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
            dState.loadSeq++;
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
            rollbackMutationRender(sel, (root) => {
              const curSel = findDescendant(root, (el) => el.id === "detail-category-select");
              if (curSel) curSel.value = (dState.task && dState.task.category) || "";
            });
          }
        }
      });
      catField.append(catLbl, sel);
      taxonomyEditor.appendChild(catField);
    }

    if (caps.hasTags && kakera.taxonomy) {
      const tagField = makeEl("div", "field");
      const tagLbl = makeEl("label", "field-label", t("detail.taxonomy.tagsLabel", null, "Tags"));
      tagLbl.setAttribute("for", "detail-tag-input");
      const currentTags = Array.isArray(task.tags) ? task.tags : [];

      const chipRow = makeEl("div", "chip-group");
      if (currentTags.length === 0) {
        chipRow.appendChild(makeEl("span", "field-hint", t("detail.taxonomy.noTags", null, "No tags assigned.")));
      } else {
        for (let i = 0; i < currentTags.length; i++) {
          const tg = currentTags[i];
          chipRow.appendChild(
            kakera.taxonomy.createTagChip(tg, {
              disabled: locked,
              onRemove: async () => {
                const targetTaskId = task.id;
                const epoch = dState.drawerEpoch;
                const tagSeq = ++dState.tagsSeq;
                const catSeqAtStart = dState.categorySeq;
                try {
                  const updated = await kakera.taxonomy.removeTaskTag(targetTaskId, tg);
                  kakera.showToast("detail.taxonomy.tagRemoved", { name: tg }, "info");
                  kakera.refreshAll(true);
                  if (isCurrentDrawer(epoch, targetTaskId) && tagSeq === dState.tagsSeq) {
                    dState.loadSeq++;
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

      const addRow = makeEl("div", "detail-tag-add-row");
      const inp = document.createElement("input");
      inp.id = "detail-tag-input";
      inp.type = "text";
      inp.placeholder = t("detail.taxonomy.addTagPlaceholder", null, "Add tag (press Enter)...");
      inp.value = dState.tagInput;
      inp.disabled = locked;
      inp.addEventListener("input", () => { dState.tagInput = inp.value; });

      const submitAddTags = async (rawText) => {
        const submittedRaw = String(rawText || "");
        const parsed = kakera.taxonomy.parseTagInput(submittedRaw);
        if (!parsed.ok) {
          kakera.toast(kakera.taxonomy.formatValidationError(parsed), "error");
          return;
        }
        if (parsed.tags.length === 0) return;
        const targetTaskId = task.id;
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
              dState.loadSeq++;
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

      inp.addEventListener("keydown", (ev) => {
        if (ev.key === "Enter") {
          ev.preventDefault();
          submitAddTags(inp.value);
        }
      });

      const addBtn = makeEl("button", "btn btn-secondary btn-sm", t("detail.taxonomy.addTagBtn", null, "Add"));
      addBtn.type = "button";
      addBtn.disabled = locked;
      addBtn.addEventListener("click", () => submitAddTags(inp.value));
      addRow.append(inp, addBtn);

      tagField.append(tagLbl, chipRow, addRow);

      const suggestions = kakera.taxonomy.getTags().filter((tg) => !currentTags.includes(tg.name));
      if (!locked && suggestions.length > 0) {
        const sugRow = makeEl("div", "chip-group detail-tag-suggestions");
        sugRow.appendChild(makeEl("span", "field-hint", t("detail.taxonomy.suggestionsLabel", null, "Suggestions:")));
        for (let i = 0; i < Math.min(suggestions.length, 10); i++) {
          const tgName = suggestions[i].name;
          sugRow.appendChild(
            kakera.taxonomy.createTagChip(tgName, {
              onClick: () => submitAddTags(tgName),
            })
          );
        }
        tagField.appendChild(sugRow);
      }

      taxonomyEditor.appendChild(tagField);
    }

    box.appendChild(taxonomyEditor);
    return box;
  }

  function renderRelocateCard(task) {
    const card = makeEl("section", "detail-card detail-relocate-card");
    card.setAttribute("data-detail-relocate", "true");
    card.appendChild(makeEl("h4", "detail-card-title", t("detail.relocate.title", null, "Relocate Directory")));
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
    card.appendChild(descEl);

    const locked = RELOCATE_BLOCKED_STATES.has(task.state);
    const autoResumeRequired = RELOCATE_AUTO_RESUME_REQUIRED_STATES.has(task.state);
    if (locked) {
      card.appendChild(
        makeEl(
          "div",
          "detail-notice",
          t(
            "detail.relocate.lockedReason",
            { state: kakera.formatState(task.state) },
            'Directory cannot be relocated while the task is in "' + task.state + '" state.'
          )
        )
      );
    }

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
    const currentDir = dState.relocateDirty ? dState.relocateDir : String(task.dir || "");
    dirInput.value = currentDir;
    dirInput.disabled = locked || dState.relocateSaving;
    dirField.append(dirLbl, dirInput);

    const optionsWrap = makeEl("div", "detail-relocate-options");

    const moveGroup = makeEl("div", "detail-relocate-option");
    const moveLbl = makeEl("label", "checkbox-label");
    moveLbl.setAttribute("for", "detail-relocate-move-files");
    const moveCb = document.createElement("input");
    moveCb.id = "detail-relocate-move-files";
    moveCb.type = "checkbox";
    moveCb.checked = Boolean(dState.relocateMoveFiles);
    moveCb.disabled = locked || dState.relocateSaving;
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
    resumeCb.checked = autoResumeRequired ? true : Boolean(dState.relocateAutoResume);
    resumeCb.disabled = locked || autoResumeRequired || dState.relocateSaving;
    resumeCb.setAttribute("aria-describedby", resumeHintId);
    resumeCb.addEventListener("change", () => {
      if (autoResumeRequired) {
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
    form.append(dirField, optionsWrap);

    let errBox = null;
    if (dState.relocateError) {
      const errText = renderErrorDescriptor(dState.relocateError);
      if (errText) {
        errBox = makeEl("div", "alert", errText);
        errBox.id = errId;
        errBox.setAttribute("role", "alert");
        form.appendChild(errBox);
      }
    }

    const syncDirA11y = () => {
      const hasErr = Boolean(errBox);
      dirInput.setAttribute("aria-invalid", hasErr ? "true" : "false");
      dirInput.setAttribute("aria-describedby", hasErr ? descId + " " + errId : descId);
    };
    syncDirA11y();

    const actions = makeEl("div", "detail-relocate-actions");
    const submitBtn = makeEl(
      "button",
      "btn btn-primary btn-sm",
      dState.relocateSaving
        ? t("detail.relocate.submitting", null, "Relocating...")
        : t("detail.relocate.submit", null, "Relocate Directory")
    );
    submitBtn.type = "submit";
    submitBtn.setAttribute("data-detail-relocate-submit", "true");

    const syncSubmitDisabled = () => {
      submitBtn.disabled = locked || dState.relocateSaving || String(dirInput.value || "").trim() === "";
    };
    syncSubmitDisabled();

    dirInput.addEventListener("input", () => {
      dState.relocateDir = dirInput.value;
      dState.relocateDirty = dirInput.value !== String(task.dir || "");
      if (dState.relocateError) {
        dState.relocateError = null;
        if (errBox && errBox.parentNode) {
          errBox.parentNode.removeChild(errBox);
          errBox = null;
        }
        syncDirA11y();
      }
      syncSubmitDisabled();
    });

    actions.appendChild(submitBtn);
    form.appendChild(actions);

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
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

      const targetTaskId = task.id;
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

    card.appendChild(form);
    return card;
  }

  function renderOverviewTab(task) {
    const wrap = makeEl("div", "detail-tab-panel");
    const prog = task.progress || {};
    const met = task.metrics || {};
    const proto = kakera.normalizeProtocol(task.protocol, task);
    const total = finiteNum(prog.total_length);
    const completed = finiteNum(prog.completed_length);
    const uploaded = finiteNum(prog.uploaded_length);
    const pct = computeProgressPct(completed, total, task.state === "completed");

    // Error section
    if (task.state === "error" && (task.error_kind || task.error_message)) {
      const errCard = makeEl("section", "detail-card detail-error-card");
      const kindLabel = task.error_kind ? kakera.formatErrorKind(task.error_kind) : "";
      errCard.appendChild(
        makeEl(
          "h4",
          "detail-card-title",
          kindLabel
            ? t("detail.overview.errorTitleWithKind", { kind: kindLabel }, "Task Error (" + kindLabel + ")")
            : t("detail.overview.errorTitle", null, "Task Error")
        )
      );
      errCard.appendChild(makeEl("p", "detail-error-text", task.error_message || kindLabel));
      wrap.appendChild(errCard);
    }

    // Progress card
    const progCard = makeEl("section", "detail-card");
    progCard.appendChild(makeEl("h4", "detail-card-title", t("detail.overview.progress", null, "Transfer Progress")));
    const barTrack = makeEl("div", "progress-track");
    const barFill = makeEl("div", "progress-fill");
    barFill.style.width = pct.toFixed(2) + "%";
    barTrack.appendChild(barFill);
    progCard.appendChild(barTrack);

    if (task.state === "verifying") {
      const vLen = finiteNum(met.verified_length);
      const vPctText = formatProgressPct(vLen, total, false);
      progCard.appendChild(
        makeEl("p", "field-hint", t("detail.overview.verifying", null, "Verifying Integrity") + ": " + kakera.formatBytes(vLen) + " (" + vPctText + "%)")
      );
    }

    const kv = makeEl("div", "detail-kv-grid");
    const addKv = (label, val, mono) => {
      const row = makeEl("div", "detail-kv-item");
      row.appendChild(makeEl("span", "detail-kv-label", label));
      row.appendChild(makeEl("span", "detail-kv-val" + (mono ? " table-mono" : ""), val));
      kv.appendChild(row);
    };
    addKv(t("detail.overview.completedTotal", null, "Downloaded / Total"), kakera.formatBytes(completed) + " / " + kakera.formatBytes(total));
    addKv(t("detail.overview.uploaded", null, "Uploaded"), kakera.formatBytes(uploaded));
    addKv(t("detail.overview.downloadSpeed", null, "Download Speed"), kakera.formatSpeed(met.download_speed || 0));
    addKv(t("detail.overview.uploadSpeed", null, "Upload Speed"), kakera.formatSpeed(met.upload_speed || 0));
    addKv(t("detail.overview.connections", null, "Connections"), String(Number(met.connections) || 0));
    addKv(t("detail.overview.eta", null, "Estimated Time"), kakera.formatETA(Math.max(0, total - completed), met.download_speed || 0));
    progCard.appendChild(kv);
    wrap.appendChild(progCard);

    // Details card
    const infoCard = makeEl("section", "detail-card");
    infoCard.appendChild(makeEl("h4", "detail-card-title", t("detail.overview.details", null, "Task Information")));
    const infoKv = makeEl("div", "detail-kv-grid");
    const addInfo = (label, val, mono) => {
      const row = makeEl("div", "detail-kv-item");
      row.appendChild(makeEl("span", "detail-kv-label", label));
      row.appendChild(makeEl("span", "detail-kv-val" + (mono ? " table-mono" : ""), val));
      infoKv.appendChild(row);
    };
    addInfo(t("detail.overview.protocol", null, "Protocol"), kakera.formatProtocol(proto) || PROTOCOL_LABELS[proto] || proto);
    addInfo(t("detail.overview.exactState", null, "Engine State"), kakera.formatState(task.state));
    if (prog.num_pieces > 0) {
      addInfo(
        t("detail.overview.pieces", null, "Pieces"),
        t("detail.overview.piecesValue", { count: prog.num_pieces, size: kakera.formatBytes(prog.piece_length || 0) }, prog.num_pieces + " × " + kakera.formatBytes(prog.piece_length || 0))
      );
    }
    addInfo(t("detail.overview.dir", null, "Target Directory"), task.dir || "--", true);
    infoCard.appendChild(infoKv);
    wrap.appendChild(infoCard);

    // Relocate directory card
    wrap.appendChild(renderRelocateCard(task));

    // Timestamps card
    const tsCard = makeEl("section", "detail-card");
    tsCard.appendChild(makeEl("h4", "detail-card-title", t("detail.overview.timestamps", null, "Timestamps")));
    const tsKv = makeEl("div", "detail-kv-grid");
    const addTs = (label, val) => {
      const row = makeEl("div", "detail-kv-item");
      row.appendChild(makeEl("span", "detail-kv-label", label));
      row.appendChild(makeEl("span", "detail-kv-val", kakera.formatTimestamp(val)));
      tsKv.appendChild(row);
    };
    addTs(t("detail.overview.createdAt", null, "Created"), task.created_at);
    addTs(t("detail.overview.updatedAt", null, "Last Updated"), task.updated_at);
    if (task.completed_at) {
      addTs(t("detail.overview.completedAt", null, "Completed"), task.completed_at);
    }
    tsCard.appendChild(tsKv);
    wrap.appendChild(tsCard);

    // BitTorrent card
    if (proto === "bt") {
      const btCard = makeEl("section", "detail-card");
      btCard.appendChild(makeEl("h4", "detail-card-title", t("detail.overview.btTitle", null, "BitTorrent Metadata")));
      const btKv = makeEl("div", "detail-kv-grid");

      const hashRow = makeEl("div", "detail-kv-item");
      hashRow.appendChild(makeEl("span", "detail-kv-label", t("detail.overview.infoHash", null, "InfoHash")));
      const hashValWrap = makeEl("span", "detail-kv-val detail-inline-copy");
      hashValWrap.appendChild(makeEl("span", "table-mono", task.info_hash || "--"));
      if (task.info_hash) {
        const cpBtn = makeEl("button", "btn btn-ghost btn-xs", t("detail.copyInfoHash", null, "Copy"));
        cpBtn.type = "button";
        cpBtn.addEventListener("click", () => copyText(task.info_hash));
        hashValWrap.appendChild(cpBtn);
      }
      hashRow.appendChild(hashValWrap);
      btKv.appendChild(hashRow);

      const addBt = (label, val) => {
        const row = makeEl("div", "detail-kv-item");
        row.appendChild(makeEl("span", "detail-kv-label", label));
        row.appendChild(makeEl("span", "detail-kv-val", val));
        btKv.appendChild(row);
      };
      addBt(t("detail.overview.seeder", null, "Seeding"), task.state === "seeding" ? t("detail.overview.yes", null, "Yes") : t("detail.overview.no", null, "No"));
      addBt(t("detail.overview.seeders", null, "Seeders"), String(Number(met.num_seeders) || 0));
      addBt(t("detail.overview.shareRatio", null, "Share Ratio"), completed > 0 ? (uploaded / completed).toFixed(2) : "0.00");

      btCard.appendChild(btKv);
      wrap.appendChild(btCard);
    }

    // Taxonomy editor
    if (kakera.taxonomy && kakera.taxonomy.isAvailable()) {
      wrap.appendChild(renderTaxonomyEditor(task));
    }

    return wrap;
  }

  function renderFilesTab(task) {
    const wrap = makeEl("div", "detail-tab-panel");
    const files = Array.isArray(task.files) ? task.files : [];
    if (files.length === 0) {
      wrap.appendChild(makeEl("div", "empty-state", t("detail.files.empty", null, "No file metadata available for this task yet.")));
      return wrap;
    }

    const proto = kakera.normalizeProtocol(task.protocol, task);
    const isBT = proto === "bt";
    const selectionBlocked = FILE_EDIT_BLOCKED_STATES.has(task.state);
    const priorityAllowed = isBT && !FILE_EDIT_BLOCKED_STATES.has(task.state);

    if (selectionBlocked) {
      wrap.appendChild(
        makeEl(
          "div",
          "detail-notice",
          t("detail.files.disabledReason", { state: kakera.formatState(task.state) }, 'File selection cannot be changed while the task is in "' + task.state + '" state.')
        )
      );
    } else if (!priorityAllowed && isBT) {
      wrap.appendChild(
        makeEl("div", "detail-notice", t("detail.files.priorityDisabledReason", null, "File priorities are only editable for active/waiting BitTorrent tasks."))
      );
    }

    let selectedCount = 0;
    let selectedBytes = 0;
    let totalBytes = 0;
    const selectedIndices = [];
    for (let i = 0; i < files.length; i++) {
      const f = files[i];
      const len = Number(f.length) || 0;
      totalBytes += len;
      const isSel = dState.filesDraftSelected.has(f.index) ? dState.filesDraftSelected.get(f.index) : Boolean(f.selected);
      if (isSel) {
        selectedCount++;
        selectedBytes += len;
        selectedIndices.push(f.index);
      }
    }

    const bar = makeEl("div", "detail-files-toolbar");
    bar.appendChild(
      makeEl(
        "span",
        "field-hint",
        t(
          "detail.files.summary",
          {
            selected: selectedCount,
            total: files.length,
            selectedSize: kakera.formatBytes(selectedBytes),
            totalSize: kakera.formatBytes(totalBytes),
          },
          "Files selected: " + selectedCount + " / " + files.length
        )
      )
    );
    const expr = compressZeroBasedIndices(selectedIndices);
    bar.appendChild(
      makeEl("span", "badge badge-muted table-mono", t("detail.files.exprPreview", { expr: expr || "--" }, "select_file: " + (expr || "--")))
    );

    if (!selectionBlocked) {
      const btns = makeEl("div", "button-row");
      const mkBtn = (lbl, cls, fn, dis) => {
        const b = makeEl("button", "btn btn-sm " + cls, lbl);
        b.type = "button";
        b.disabled = Boolean(dis) || dState.filesSaving;
        b.addEventListener("click", fn);
        btns.appendChild(b);
      };
      mkBtn(t("detail.files.selectAll", null, "Select All"), "btn-ghost", () => {
        for (let i = 0; i < files.length; i++) dState.filesDraftSelected.set(files[i].index, true);
        dState.filesDirty = true;
        renderDrawer();
      });
      mkBtn(t("detail.files.selectNone", null, "Select None"), "btn-ghost", () => {
        for (let i = 0; i < files.length; i++) dState.filesDraftSelected.set(files[i].index, false);
        dState.filesDirty = true;
        renderDrawer();
      });
      mkBtn(t("detail.files.invert", null, "Invert"), "btn-ghost", () => {
        for (let i = 0; i < files.length; i++) {
          const idx = files[i].index;
          dState.filesDraftSelected.set(idx, !dState.filesDraftSelected.get(idx));
        }
        dState.filesDirty = true;
        renderDrawer();
      });
      mkBtn(t("detail.files.reset", null, "Reset"), "btn-secondary", () => {
        for (let i = 0; i < files.length; i++) dState.filesDraftSelected.set(files[i].index, Boolean(files[i].selected));
        dState.filesDirty = false;
        renderDrawer();
      }, !dState.filesDirty);
      mkBtn(t("detail.files.apply", null, "Apply File Selection"), "btn-primary", async () => {
        if (dState.filesSaving) return;
        if (selectedIndices.length === 0) {
          kakera.showToast("detail.files.noneSelectedError", null, "error", "Select at least one file before applying.");
          return;
        }
        const targetTaskId = task.id;
        const epoch = dState.drawerEpoch;
        dState.filesSaving = true;
        renderDrawer();
        try {
          const patchFiles = files.map((f) => ({
            index: f.index,
            selected: Boolean(dState.filesDraftSelected.get(f.index)),
          }));
          const updated = await kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(targetTaskId) + "/files", {
            method: "PATCH",
            body: { files: patchFiles },
          });
          kakera.showToast("detail.files.saved", { expr }, "success", "File selection updated (" + expr + ").");
          kakera.refreshAll(true);
          if (isCurrentDrawer(epoch, targetTaskId)) {
            dState.loadSeq++;
            dState.filePrioritySeq++;
            dState.filePrioritySeqByIndex.clear();
            dState.task = updated || dState.task;
            if (updated && Array.isArray(updated.files)) {
              dState.filesDraftSelected = new Map();
              for (let i = 0; i < updated.files.length; i++) {
                dState.filesDraftSelected.set(updated.files[i].index, Boolean(updated.files[i].selected));
              }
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
      }, !dState.filesDirty);
      bar.appendChild(btns);
    }
    wrap.appendChild(bar);

    const tableWrap = makeEl("div", "table-wrap");
    const table = makeEl("table", "table detail-files-table");
    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    const cols = [
      t("detail.files.colSelect", null, "Select"),
      t("detail.files.colIndex", null, "#"),
      t("detail.files.colPath", null, "Path"),
      t("detail.files.colProgress", null, "Progress"),
      t("detail.files.colSize", null, "Size"),
    ];
    if (isBT) cols.push(t("detail.files.colPriority", null, "Priority"));
    for (let i = 0; i < cols.length; i++) {
      const th = makeEl("th", "", cols[i]);
      th.scope = "col";
      hr.appendChild(th);
    }
    thead.appendChild(hr);

    const tbody = document.createElement("tbody");
    const prioOptions = [
      { v: -1, l: t("detail.files.priorityLow", null, "Low") },
      { v: 0, l: t("detail.files.priorityNormal", null, "Normal") },
      { v: 1, l: t("detail.files.priorityHigh", null, "High") },
      { v: 2, l: t("detail.files.priorityHighest", null, "Highest") },
    ];

    for (let i = 0; i < files.length; i++) {
      const f = files[i];
      const tr = document.createElement("tr");
      tr.setAttribute("data-file-index", String(f.index));

      const tdSel = document.createElement("td");
      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.checked = Boolean(dState.filesDraftSelected.has(f.index) ? dState.filesDraftSelected.get(f.index) : f.selected);
      cb.disabled = selectionBlocked || dState.filesSaving;
      cb.addEventListener("change", () => {
        dState.filesDraftSelected.set(f.index, cb.checked);
        dState.filesDirty = true;
        renderDrawer();
      });
      tdSel.appendChild(cb);

      // Display #1..N while wire index stays strictly 0-based!
      const tdIdx = makeEl("td", "table-num", "#" + String(Number(f.index) + 1));
      const tdPath = makeEl("td", "table-mono", String(f.path || ""));
      const len = finiteNum(f.length);
      const comp = finiteNum(f.completed_length);
      const tdProg = makeEl("td", "table-num", formatProgressPct(comp, len, task.state === "completed") + "%");
      const tdSize = makeEl("td", "table-num", kakera.formatBytes(comp) + " / " + kakera.formatBytes(len));

      tr.append(tdSel, tdIdx, tdPath, tdProg, tdSize);

      if (isBT) {
        const tdPrio = document.createElement("td");
        const pSel = document.createElement("select");
        pSel.className = "select-control select-sm";
        pSel.disabled = !priorityAllowed || dState.filesSaving;
        pSel.setAttribute("data-file-priority-index", String(f.index));
        pSel.setAttribute("aria-label", t("detail.files.priorityAria", { path: f.path || String(f.index) }, "Priority"));
        for (let j = 0; j < prioOptions.length; j++) {
          const o = document.createElement("option");
          o.value = String(prioOptions[j].v);
          o.textContent = prioOptions[j].l;
          pSel.appendChild(o);
        }
        pSel.value = String(Number(f.priority) || 0);
        pSel.addEventListener("change", async () => {
          const nextPrio = Number.parseInt(pSel.value, 10);
          const fileIndex = f.index;
          const targetTaskId = task.id;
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
              dState.loadSeq++;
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
              rollbackMutationRender(pSel, (root) => {
                const curSel = findDescendant(
                  root,
                  (el) => typeof el.getAttribute === "function" && el.getAttribute("data-file-priority-index") === String(fileIndex)
                );
                if (curSel) {
                  const curFile = dState.task && Array.isArray(dState.task.files)
                    ? dState.task.files.find((cf) => cf && cf.index === fileIndex)
                    : null;
                  curSel.value = String(Number(curFile ? curFile.priority : f.priority) || 0);
                }
              });
            }
          }
        });
        tdPrio.appendChild(pSel);
        tr.appendChild(tdPrio);
      }

      tbody.appendChild(tr);
    }

    table.append(thead, tbody);
    tableWrap.appendChild(table);
    wrap.appendChild(tableWrap);
    return wrap;
  }

  function renderUrisTab(task) {
    const wrap = makeEl("div", "detail-tab-panel");
    const uris = Array.isArray(task.uris) ? task.uris : [];

    const curCard = makeEl("section", "detail-card");
    curCard.appendChild(makeEl("h4", "detail-card-title", t("detail.uris.currentTitle", null, "Source URIs")));
    if (uris.length === 0) {
      curCard.appendChild(makeEl("div", "empty-state", t("detail.uris.empty", null, "No source URIs recorded for this task.")));
    } else {
      const list = makeEl("ul", "detail-uri-list");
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
        list.appendChild(li);
      }
      curCard.appendChild(list);
    }
    wrap.appendChild(curCard);

    // Unified Atomic Hot-Swap form (singular `header`!)
    const hsCard = makeEl("section", "detail-card");
    const hsHead = makeEl("div", "detail-card-head");
    hsHead.appendChild(makeEl("h4", "detail-card-title", t("detail.hotswap.title", null, "Atomic Hot-Swap")));
    const blocked = HOTSWAP_BLOCKED_STATES.has(task.state);
    if (!blocked && uris.length > 0) {
      const prefillBtn = makeEl("button", "btn btn-ghost btn-xs", t("detail.hotswap.prefillCurrent", null, "Load Current URIs"));
      prefillBtn.type = "button";
      prefillBtn.addEventListener("click", () => {
        dState.hotswapUris = uris.filter((u) => !String(u).includes("[REDACTED]")).join("\n");
        renderDrawer();
      });
      hsHead.appendChild(prefillBtn);
    }
    hsCard.appendChild(hsHead);
    hsCard.appendChild(makeEl("p", "field-hint", t("detail.hotswap.desc", null, "Atomically replace expired signed URLs and/or HTTP headers without restarting the download.")));

    if (blocked) {
      hsCard.appendChild(
        makeEl("div", "detail-notice", t("detail.uris.disabledReason", { state: kakera.formatState(task.state) }, 'URIs cannot be modified while the task is in "' + task.state + '" state.'))
      );
      hsCard.appendChild(
        makeEl("div", "detail-notice", t("detail.hotswap.disabledReason", { state: kakera.formatState(task.state) }, 'Atomic Hot-Swap cannot run while the task is in "' + task.state + '" state.'))
      );
      wrap.appendChild(hsCard);
      return wrap;
    }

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
    uTa.value = dState.hotswapUris;
    uTa.disabled = dState.hotswapSaving;
    uTa.addEventListener("input", () => { dState.hotswapUris = uTa.value; });
    uField.append(uLbl, uTa);

    const hField = makeEl("div", "field");
    const hLbl = makeEl("label", "field-label", t("detail.hotswap.headersLabel", null, "Replacement Headers (Header: Value, one per line, optional)"));
    hLbl.setAttribute("for", "detail-hotswap-headers");
    const hTa = document.createElement("textarea");
    hTa.id = "detail-hotswap-headers";
    hTa.rows = 2;
    hTa.spellcheck = false;
    hTa.placeholder = t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ...");
    hTa.value = dState.hotswapHeaders;
    hTa.disabled = dState.hotswapSaving;
    hTa.addEventListener("input", () => { dState.hotswapHeaders = hTa.value; });
    hField.append(hLbl, hTa);

    form.append(uField, hField);
    if (dState.hotswapError) {
      const hsErrText = renderErrorDescriptor(dState.hotswapError);
      if (hsErrText) {
        const errBox = makeEl("div", "alert", hsErrText);
        errBox.setAttribute("role", "alert");
        form.appendChild(errBox);
      }
    }

    const submitBtn = makeEl("button", "btn btn-primary btn-sm", t("detail.hotswap.submit", null, "Apply Hot-Swap"));
    submitBtn.type = "submit";
    submitBtn.disabled = dState.hotswapSaving;
    form.appendChild(submitBtn);

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      if (dState.hotswapSaving) return;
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

      const targetTaskId = task.id;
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
          dState.loadSeq++;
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

    hsCard.appendChild(form);
    wrap.appendChild(hsCard);
    return wrap;
  }

  function renderServersTab() {
    const wrap = makeEl("div", "detail-tab-panel");
    if (!dState.servers || dState.servers.length === 0) {
      wrap.appendChild(makeEl("div", "empty-state", t("detail.servers.empty", null, "No active server connections for this task.")));
      return wrap;
    }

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
    for (let i = 0; i < dState.servers.length; i++) {
      const srv = dState.servers[i];
      const tr = document.createElement("tr");
      tr.appendChild(makeEl("td", "table-mono", String(srv.uri || "")));

      const tdCur = document.createElement("td");
      tdCur.appendChild(makeEl("span", "table-mono", String(srv.current_uri || srv.uri || "")));
      if (srv.current_uri && srv.uri && srv.current_uri !== srv.uri) {
        tdCur.appendChild(makeEl("span", "badge badge-active", t("detail.servers.redirected", null, "Redirected")));
      }
      tr.appendChild(tdCur);
      tr.appendChild(makeEl("td", "table-num", kakera.formatSpeed(srv.download_speed || 0)));
      tbody.appendChild(tr);
    }
    table.append(thead, tbody);
    tableWrap.appendChild(table);
    wrap.appendChild(tableWrap);
    return wrap;
  }

  function renderPeersTab() {
    const wrap = makeEl("div", "detail-tab-panel");
    const peers = Array.isArray(dState.peers) ? dState.peers : [];
    if (peers.length === 0) {
      wrap.appendChild(makeEl("div", "empty-state", t("detail.peers.empty", null, "No BitTorrent peers connected.")));
      return wrap;
    }

    let seederCount = 0;
    for (let i = 0; i < peers.length; i++) {
      if (peers[i].seeder) seederCount++;
    }
    const summary = makeEl("div", "detail-summary-row");
    summary.appendChild(makeEl("span", "badge badge-muted", t("detail.peers.totalCount", { count: peers.length }, "Peers: " + peers.length)));
    summary.appendChild(makeEl("span", "badge badge-active", t("detail.peers.seederCount", { count: seederCount }, "Seeders: " + seederCount)));
    wrap.appendChild(summary);

    const tableWrap = makeEl("div", "table-wrap");
    const table = makeEl("table", "table");
    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    const cols = [
      t("detail.peers.colAddress", null, "Address"),
      t("detail.peers.colPeerId", null, "Peer ID"),
      t("detail.peers.colProgress", null, "Progress"),
      t("detail.peers.colRole", null, "Role"),
      t("detail.peers.colFlags", null, "Choke State"),
      t("detail.peers.colDl", null, "DL Speed"),
      t("detail.peers.colUl", null, "UL Speed"),
    ];
    for (let i = 0; i < cols.length; i++) {
      const th = makeEl("th", "", cols[i]);
      th.scope = "col";
      hr.appendChild(th);
    }
    thead.appendChild(hr);

    const numPieces = dState.task && dState.task.progress ? Number(dState.task.progress.num_pieces) || 0 : 0;
    const tbody = document.createElement("tbody");
    for (let i = 0; i < peers.length; i++) {
      const p = peers[i];
      const tr = document.createElement("tr");
      const addr = (p.ip && String(p.ip).includes(":") ? "[" + p.ip + "]" : String(p.ip || "")) + (p.port ? ":" + p.port : "");
      tr.appendChild(makeEl("td", "table-mono", addr));
      tr.appendChild(makeEl("td", "table-mono", String(p.peer_id || "--")));
      tr.appendChild(makeEl("td", "table-num", p.bitfield ? bitfieldProgressPct(p.bitfield, numPieces) + "%" : "--"));
      tr.appendChild(
        makeEl(
          "td",
          "",
          p.seeder ? t("detail.peers.roleSeeder", null, "Seeder") : t("detail.peers.rolePeer", null, "Peer")
        )
      );
      const flags =
        (p.am_choking ? t("detail.peers.amChoking", null, "Me: Choking") : t("detail.peers.amUnchoked", null, "Me: Open")) +
        " / " +
        (p.peer_choking ? t("detail.peers.peerChoking", null, "Peer: Choking") : t("detail.peers.peerUnchoked", null, "Peer: Open"));
      tr.appendChild(makeEl("td", "", flags));
      tr.appendChild(makeEl("td", "table-num", kakera.formatSpeed(p.download_speed || 0)));
      tr.appendChild(makeEl("td", "table-num", kakera.formatSpeed(p.upload_speed || 0)));
      tbody.appendChild(tr);
    }
    table.append(thead, tbody);
    tableWrap.appendChild(table);
    wrap.appendChild(tableWrap);
    return wrap;
  }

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

  function renderTrackersTab(task) {
    const wrap = makeEl("div", "detail-tab-panel");
    const bar = makeEl("div", "detail-trackers-toolbar");
    const btnReannounce = makeEl(
      "button",
      "btn btn-secondary btn-sm",
      dState.reannouncing
        ? t("detail.trackers.reannouncing", null, "Reannouncing...")
        : t("detail.trackers.reannounce", null, "Reannounce Now")
    );
    btnReannounce.type = "button";
    btnReannounce.setAttribute("data-detail-reannounce", "true");
    btnReannounce.disabled = dState.reannouncing || STOPPED_STATES.has(task.state);
    btnReannounce.addEventListener("click", async () => {
      if (dState.reannouncing) return;
      const targetTaskId = task.id;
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
    wrap.appendChild(bar);

    const trackers = sortTrackersForDisplay(Array.isArray(dState.trackers) ? dState.trackers : []);
    if (trackers.length === 0) {
      wrap.appendChild(makeEl("div", "empty-state", t("detail.trackers.empty", null, "No trackers reported for this BitTorrent task.")));
      return wrap;
    }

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
    for (let i = 0; i < trackers.length; i++) {
      const trk = trackers[i];
      const tr = document.createElement("tr");
      tr.appendChild(makeEl("td", "table-num", "T" + String(Number(trk.tier) || 0)));
      tr.appendChild(makeEl("td", "table-mono", String(trk.url || "")));

      const tdStatus = document.createElement("td");
      const st = formatTrackerStatus(trk);
      tdStatus.appendChild(makeEl("span", "badge " + st.cls, st.text));
      tr.appendChild(tdStatus);

      tr.appendChild(
        makeEl(
          "td",
          "table-num",
          String(Number(trk.num_peers) || 0) + " / " + String(Number(trk.num_seeds) || 0) + " / " + String(Number(trk.num_leeches) || 0)
        )
      );

      const tdAnn = document.createElement("td");
      const lastStr = trk.last_announce_at ? kakera.formatTimestamp(trk.last_announce_at) : "--";
      const nextStr = trk.next_announce_at ? t("detail.trackers.nextPrefix", { time: kakera.formatTimestamp(trk.next_announce_at) }, "Next: " + kakera.formatTimestamp(trk.next_announce_at)) : "";
      tdAnn.textContent = nextStr ? lastStr + " · " + nextStr : lastStr;
      tr.appendChild(tdAnn);

      tr.appendChild(makeEl("td", "", String(trk.message || "--")));
      tbody.appendChild(tr);
    }

    table.append(thead, tbody);
    tableWrap.appendChild(table);
    wrap.appendChild(tableWrap);
    return wrap;
  }

  function renderPiecesTab(task) {
    const wrap = makeEl("div", "detail-tab-panel");
    const prog = task.progress || {};
    const numPieces = Number(prog.num_pieces) || 0;
    const pieceLength = Number(prog.piece_length) || 0;
    if (numPieces <= 0 || !prog.bitfield) {
      wrap.appendChild(makeEl("div", "empty-state", t("detail.pieces.empty", null, "Piece map is not available until the download size is known.")));
      return wrap;
    }

    const bits = decodeBitfield(prog.bitfield, numPieces);
    let completed = 0;
    for (let i = 0; i < bits.length; i++) {
      if (bits[i]) completed++;
    }
    const pct = formatPiecePct(completed, numPieces);

    const head = makeEl("div", "detail-pieces-head");
    head.appendChild(makeEl("span", "", t("detail.pieces.completedStats", { completed, total: numPieces, pct }, "Pieces: " + completed + " / " + numPieces + " (" + pct + "%)")));
    head.appendChild(makeEl("span", "field-hint", t("detail.pieces.pieceSize", { size: kakera.formatBytes(pieceLength) }, "Piece size: " + kakera.formatBytes(pieceLength))));
    wrap.appendChild(head);

    const legend = makeEl("div", "detail-pieces-legend");
    legend.append(
      makeEl("span", "piece-legend-item piece-legend-done", t("detail.pieces.legendDone", null, "Completed")),
      makeEl("span", "piece-legend-item piece-legend-todo", t("detail.pieces.legendTodo", null, "Remaining"))
    );
    wrap.appendChild(legend);

    if (numPieces <= 512) {
      const grid = makeEl("div", "piece-grid");
      const frag = document.createDocumentFragment();
      for (let i = 0; i < numPieces; i++) {
        const done = Boolean(bits[i]);
        const cell = makeEl("span", "piece-cell" + (done ? " piece-done" : " piece-todo"));
        cell.title = done
          ? t("detail.pieces.cellTitleDone", { index: i }, "Piece #" + i + " — Completed")
          : t("detail.pieces.cellTitleTodo", { index: i }, "Piece #" + i + " — Remaining");
        frag.appendChild(cell);
      }
      grid.appendChild(frag);
      wrap.appendChild(grid);
    } else {
      const canvas = document.createElement("canvas");
      canvas.className = "piece-canvas";
      const cols = 128;
      const rows = Math.ceil(numPieces / cols);
      canvas.width = cols * 4;
      canvas.height = Math.min(480, Math.max(40, rows * 4));
      const buckets = Math.max(1, Math.ceil(numPieces / (cols * Math.floor(canvas.height / 4))));
      const ctx = canvas.getContext ? canvas.getContext("2d") : null;
      if (ctx) {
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
      const hintEl = makeEl("p", "field-hint", t("detail.pieces.canvasHint", { total: numPieces }, "Hover over the heatmap to inspect piece indices (" + numPieces + " pieces)."));
      canvas.addEventListener("mousemove", (ev) => {
        const rect = canvas.getBoundingClientRect();
        if (rect.width <= 0 || rect.height <= 0) return;
        const x = Math.max(0, Math.min(0.999, (ev.clientX - rect.left) / rect.width));
        const idx = Math.min(numPieces - 1, Math.floor(x * numPieces));
        if (buckets > 1) {
          const rangeStart = Math.floor(idx / buckets) * buckets;
          const rangeEnd = Math.min(numPieces - 1, rangeStart + buckets - 1);
          let doneInRange = 0;
          for (let k = rangeStart; k <= rangeEnd; k++) {
            if (bits[k]) doneInRange++;
          }
          hintEl.textContent = t(
            "detail.pieces.canvasRange",
            { start: rangeStart, end: rangeEnd, done: doneInRange, count: rangeEnd - rangeStart + 1 },
            "Pieces #" + rangeStart + "–#" + rangeEnd + ": " + doneInRange + " / " + (rangeEnd - rangeStart + 1) + " completed"
          );
        } else {
          const stLabel = bits[idx] ? t("detail.pieces.legendDone", null, "Completed") : t("detail.pieces.legendTodo", null, "Remaining");
          hintEl.textContent = t("detail.pieces.canvasSingle", { index: idx, status: stLabel }, "Piece #" + idx + ": " + stLabel);
        }
      });
      wrap.append(canvas, hintEl);
    }

    return wrap;
  }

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

  function renderOptionsTab(task) {
    const wrap = makeEl("div", "detail-tab-panel");
    const to = getTaskOptions();
    const defs = to && typeof to.getOptionsForScope === "function" ? to.getOptionsForScope("task") : [];
    if (!defs || defs.length === 0) {
      wrap.appendChild(makeEl("div", "empty-state", t("detail.options.emptySchema", null, "Task option schema is unavailable.")));
      return wrap;
    }

    const lockedAll = task.state === "finalizing" || STOPPED_STATES.has(task.state);
    if (lockedAll) {
      wrap.appendChild(
        makeEl("div", "detail-notice", t("detail.options.lockedBanner", { state: kakera.formatState(task.state) }, 'Task options are read-only while the task is in "' + task.state + '" state.'))
      );
    }
    wrap.appendChild(
      makeEl("p", "field-hint", t("detail.options.redactedNote", null, "Sensitive fields (referer, header, proxy_override) are redacted on read and are only sent if you enter a new value."))
    );

    const eff = dState.optionsEffective || {};
    const ovr = dState.optionsOverrides || {};

    const form = makeEl("form", "detail-options-form");
    form.noValidate = true;
    form.appendChild(makeEl("h4", "detail-card-title", t("detail.options.categoryFallback", null, "Task Options")));

    let dirtyLabelEl = null;
    let discardBtn = null;
    let saveBtn = null;

    function updateOptionsFooter() {
      const dirtyCount = dState.optionsDraft.size + dState.optionsCleared.size;
      if (dirtyLabelEl) {
        dirtyLabelEl.textContent = dirtyCount > 0
          ? t("detail.options.dirtyCount", { count: dirtyCount }, dirtyCount + " unsaved change(s)")
          : "";
      }
      if (discardBtn) {
        discardBtn.disabled = dirtyCount === 0 || dState.optionsSaving;
      }
      if (saveBtn) {
        saveBtn.disabled = dirtyCount === 0 || dState.optionsSaving;
      }
      const hasAnyUnsaved = dState.filesDirty || dirtyCount > 0;
      if (hasAnyUnsaved) {
        if (!unsavedBadgeEl && metaBadgesEl) {
          unsavedBadgeEl = makeEl("span", "badge badge-warn", t("detail.unsavedChanges", null, "Unsaved changes"));
          metaBadgesEl.appendChild(unsavedBadgeEl);
        }
      } else if (unsavedBadgeEl && unsavedBadgeEl.parentNode) {
        unsavedBadgeEl.parentNode.removeChild(unsavedBadgeEl);
        unsavedBadgeEl = null;
      }
    }

    const list = makeEl("div", "detail-options-grid");
    for (let i = 0; i < defs.length; i++) {
      const def = defs[i];
      const key = def.key;
      const isRedacted = Boolean(def.redacted) || REDACTED_OPT_KEYS.has(key);
      const hasOverride = Object.prototype.hasOwnProperty.call(ovr, key) && ovr[key] !== null && ovr[key] !== undefined;
      const isResetMarked = dState.optionsCleared.has(key);
      const lockReason = getOptionLockReason(task, key);
      const disabled = Boolean(lockReason) || dState.optionsSaving;

      const card = makeEl("div", "field detail-opt-card");
      card.setAttribute("data-task-opt", key);

      const header = makeEl("div", "field-label-row");
      const lbl = makeEl("label", "field-label", def.labelKey ? t(def.labelKey, null, key) : key);
      lbl.setAttribute("for", "detail-opt-" + key);
      header.appendChild(lbl);

      if (isResetMarked) {
        header.appendChild(makeEl("span", "badge badge-warn", t("detail.options.badgeWillReset", null, "Will Reset")));
      } else if (hasOverride) {
        header.appendChild(makeEl("span", "badge badge-active", t("detail.options.badgeOverridden", null, "Overridden")));
      } else {
        header.appendChild(makeEl("span", "badge badge-muted", t("detail.options.badgeInherited", null, "Inherited")));
      }

      if (hasOverride && !disabled) {
        const resetBtn = makeEl(
          "button",
          "btn btn-ghost btn-xs",
          isResetMarked ? t("detail.options.undoReset", null, "Keep") : t("detail.options.resetToInherited", null, "Reset")
        );
        resetBtn.type = "button";
        resetBtn.setAttribute("data-task-opt-reset", key);
        resetBtn.addEventListener("click", () => {
          if (dState.optionsCleared.has(key)) {
            dState.optionsCleared.delete(key);
          } else {
            dState.optionsCleared.add(key);
            dState.optionsDraft.delete(key);
          }
          renderDrawer();
        });
        header.appendChild(resetBtn);
      }
      card.appendChild(header);

      const origVal = hasOverride ? ovr[key] : "";
      const origStr = isRedacted
        ? ""
        : (Array.isArray(origVal)
            ? origVal.join("\n")
            : (origVal === "" || origVal === null || origVal === undefined ? "" : String(origVal)));
      const draftStr = dState.optionsDraft.has(key) ? String(dState.optionsDraft.get(key)) : origStr;

      if (def.valueKind === "bool") {
        const sel = document.createElement("select");
        sel.id = "detail-opt-" + key;
        sel.className = "select-control";
        sel.disabled = disabled || isResetMarked;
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
        sel.value = hasOverride || dState.optionsDraft.has(key) ? draftStr : "";
        sel.addEventListener("change", () => {
          dState.optionsCleared.delete(key);
          if (sel.value === "") {
            if (hasOverride) dState.optionsCleared.add(key);
            dState.optionsDraft.delete(key);
          } else if (sel.value === origStr) {
            dState.optionsDraft.delete(key);
          } else {
            dState.optionsDraft.set(key, sel.value);
          }
          updateOptionsFooter();
          renderDrawer();
        });
        card.appendChild(sel);
      } else if (def.valueKind === "string_slice" || key === "header") {
        const ta = document.createElement("textarea");
        ta.id = "detail-opt-" + key;
        ta.rows = 2;
        ta.spellcheck = false;
        ta.disabled = disabled || isResetMarked;
        ta.placeholder = isRedacted && hasOverride
          ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
          : t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ...");
        ta.value = draftStr;
        const syncTextarea = () => {
          dState.optionsCleared.delete(key);
          if (ta.value === origStr) {
            dState.optionsDraft.delete(key);
          } else {
            dState.optionsDraft.set(key, ta.value);
          }
          updateOptionsFooter();
        };
        ta.addEventListener("input", syncTextarea);
        ta.addEventListener("change", syncTextarea);
        card.appendChild(ta);
      } else {
        const inp = document.createElement("input");
        inp.id = "detail-opt-" + key;
        inp.type = def.valueKind === "int" || def.valueKind === "float" ? "number" : "text";
        if (def.valueKind === "int") inp.step = "1";
        if (def.valueKind === "float") inp.step = "any";
        if (inp.type === "number") {
          inp.addEventListener("wheel", (e) => e.preventDefault(), { passive: false });
        }
        inp.spellcheck = false;
        inp.disabled = disabled || isResetMarked;
        inp.placeholder = isRedacted && hasOverride
          ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
          : (def.placeholder || "");
        inp.value = draftStr;
        const syncInput = () => {
          dState.optionsCleared.delete(key);
          if (inp.value === origStr) {
            dState.optionsDraft.delete(key);
          } else {
            dState.optionsDraft.set(key, inp.value);
          }
          updateOptionsFooter();
        };
        inp.addEventListener("input", syncInput);
        inp.addEventListener("change", syncInput);
        card.appendChild(inp);
      }

      if (Object.prototype.hasOwnProperty.call(eff, key)) {
        card.appendChild(
          makeEl(
            "span",
            "field-hint",
            t("detail.options.effectiveValue", { value: formatOptionDisplayValue(eff[key]) }, "Effective: " + formatOptionDisplayValue(eff[key]))
          )
        );
      }
      if (lockReason) {
        card.appendChild(makeEl("span", "field-disabled-note", lockReason));
      }
      list.appendChild(card);
    }

    form.appendChild(list);

    if (!lockedAll) {
      const footer = makeEl("div", "detail-options-footer");
      dirtyLabelEl = makeEl("span", "field-hint", "");
      footer.appendChild(dirtyLabelEl);
      const btns = makeEl("div", "button-row");
      discardBtn = makeEl("button", "btn btn-secondary btn-sm", t("detail.options.discard", null, "Discard"));
      discardBtn.type = "button";
      discardBtn.addEventListener("click", () => {
        dState.optionsDraft.clear();
        dState.optionsCleared.clear();
        renderDrawer();
      });

      saveBtn = makeEl("button", "btn btn-primary btn-sm", t("detail.options.save", null, "Save Options"));
      saveBtn.type = "submit";
      btns.append(discardBtn, saveBtn);
      footer.appendChild(btns);
      form.appendChild(footer);
      updateOptionsFooter();
    }

    function formatValidationError(res, fallback) {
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

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      if (dState.optionsSaving) return;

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
            const msg = formatValidationError(res, "Invalid value");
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

      const targetTaskId = task.id;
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
          renderDrawer();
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

    wrap.appendChild(form);
    return wrap;
  }

  function stateBadgeTone(st) {
    if (st === "active" || st === "resolving" || st === "seeding") return "badge-active";
    if (st === "completed") return "badge-ok";
    if (st === "error") return "badge-err";
    if (st === "paused" || st === "pending" || st === "verifying" || st === "finalizing") return "badge-warn";
    return "badge-muted";
  }

  function renderDrawer() {
    if (!mountEl || !dState.open) return;
    dState.renderDeferred = false;

    const task = dState.task;
    const proto = task ? kakera.normalizeProtocol(task.protocol, task) : "unknown";
    const isBT = proto === "bt";

    backdropEl = makeEl("div", "detail-backdrop");
    backdropEl.addEventListener("click", (ev) => {
      if (ev.target === backdropEl) closeDrawer();
    });

    drawerEl = document.createElement("aside");
    drawerEl.className = "detail-drawer";
    drawerEl.setAttribute("role", "dialog");
    drawerEl.setAttribute("aria-modal", "true");
    drawerEl.setAttribute("aria-label", t("detail.dialogAriaLabel", null, "Task details"));
    drawerEl.addEventListener("focusout", (ev) => {
      if (!dState.open || !dState.renderDeferred) return;
      const nextTarget = ev && ev.relatedTarget ? ev.relatedTarget : null;
      if (!nextTarget || isNodeInsideDrawer(nextTarget)) return;
      Promise.resolve().then(flushDeferredRenderIfSafe);
    });

    // Drawer header
    const head = makeEl("div", "detail-header");
    const headLeft = makeEl("div", "detail-header-title");
    headLeft.appendChild(makeEl("h3", "detail-title", task ? kakera.deriveTaskName(task) : dState.taskId));
    const metaBadges = makeEl("div", "detail-header-badges");
    metaBadgesEl = metaBadges;
    unsavedBadgeEl = null;
    if (task) {
      metaBadges.appendChild(makeEl("span", "badge badge-state " + stateBadgeTone(task.state), kakera.formatState(task.state)));
      const idChip = makeEl("button", "detail-id-chip table-mono", dState.taskId);
      idChip.type = "button";
      idChip.title = t("detail.copyId", null, "Copy ID");
      idChip.addEventListener("click", () => copyText(dState.taskId));
      metaBadges.appendChild(idChip);
      if (dState.filesDirty || dState.optionsDraft.size + dState.optionsCleared.size > 0) {
        unsavedBadgeEl = makeEl("span", "badge badge-warn", t("detail.unsavedChanges", null, "Unsaved changes"));
        metaBadges.appendChild(unsavedBadgeEl);
      }
    }
    headLeft.appendChild(metaBadges);

    const headRight = makeEl("div", "detail-header-actions");
    const refreshBtn = makeEl("button", "btn btn-secondary btn-sm", t("detail.refresh", null, "Refresh"));
    refreshBtn.type = "button";
    refreshBtn.title = t("detail.refreshTitle", null, "Refresh task details");
    refreshBtn.addEventListener("click", () => loadTaskDetail(false));

    const closeBtn = makeEl("button", "btn btn-ghost btn-sm", t("detail.close", null, "Close"));
    closeBtn.type = "button";
    closeBtn.setAttribute("aria-label", t("detail.closeAriaLabel", null, "Close task details"));
    closeBtn.addEventListener("click", closeDrawer);

    headRight.append(refreshBtn, closeBtn);
    head.append(headLeft, headRight);
    drawerEl.appendChild(head);

    if (dState.notFound) {
      actionBarEl = null;
      drawerEl.appendChild(makeEl("div", "empty-state", t("detail.notFound", null, "This task is no longer available.")));
      backdropEl.appendChild(drawerEl);
      mountEl.replaceChildren(backdropEl);
      return;
    }

    if (dState.loading && !task) {
      actionBarEl = null;
      drawerEl.appendChild(makeEl("div", "empty-state", t("detail.loading", null, "Loading task details...")));
      backdropEl.appendChild(drawerEl);
      mountEl.replaceChildren(backdropEl);
      return;
    }

    if (dState.error && !task) {
      actionBarEl = null;
      drawerEl.appendChild(makeEl("div", "alert", renderErrorDescriptor(dState.error)));
      backdropEl.appendChild(drawerEl);
      mountEl.replaceChildren(backdropEl);
      return;
    }

    if (!task) {
      actionBarEl = null;
      return;
    }

    // Action bar
    const actBar = makeEl("div", "detail-action-bar");
    actionBarEl = actBar;
    const addAct = (label, cls, action) => {
      const b = makeEl("button", "btn btn-sm " + cls, label);
      b.type = "button";
      b.disabled = Boolean(dState.actionBusy);
      b.setAttribute("data-detail-action", action);
      b.addEventListener("click", () => runDetailAction(action));
      actBar.appendChild(b);
    };
    if (task.state === "active" || task.state === "resolving" || task.state === "pending") {
      addAct(t("detail.action.pause", null, "Pause"), "btn-secondary", "pause");
      addAct(t("detail.action.forcePause", null, "Force Pause"), "btn-ghost", "forcePause");
    }
    if (task.state === "paused") {
      addAct(t("detail.action.resume", null, "Resume"), "btn-primary", "resume");
    }
    if (task.state === "error") {
      addAct(t("detail.action.retry", null, "Retry"), "btn-primary", "retry");
    }
    if (isLiveRecording(task)) {
      addAct(t("detail.action.finishRecording", null, "Finish Recording"), "btn-secondary", "finish");
    }
    if (task.state === "completed" || task.state === "paused" || task.state === "error" || task.state === "seeding") {
      addAct(t("detail.action.recheck", null, "Recheck"), "btn-ghost", "recheck");
    }
    if (STOPPED_STATES.has(task.state)) {
      addAct(t("detail.action.removeResult", null, "Remove Result"), "btn-danger", "removeResult");
    } else if (task.state !== "finalizing") {
      addAct(t("detail.action.remove", null, "Remove"), "btn-danger", "remove");
      addAct(t("detail.action.forceRemove", null, "Force Remove"), "btn-ghost", "forceRemove");
      addAct(t("detail.action.purge", null, "Purge"), "btn-danger", "purge");
    }
    drawerEl.appendChild(actBar);

    // Tabs bar
    const visibleTabs = TABS.filter((tabId) => {
      if (tabId === "peers" || tabId === "trackers") return isBT;
      if (tabId === "servers") return !isBT;
      return true;
    });
    if (!visibleTabs.includes(dState.activeTab)) {
      dState.activeTab = "overview";
    }

    const tabsBar = makeEl("div", "detail-tabs");
    tabsBar.setAttribute("role", "tablist");
    tabsBar.setAttribute("aria-label", t("detail.tabsAriaLabel", null, "Task detail sections"));
    for (let i = 0; i < visibleTabs.length; i++) {
      const tabId = visibleTabs[i];
      const active = dState.activeTab === tabId;
      const btn = makeEl("button", "detail-tab" + (active ? " active" : ""), t("detail.tab." + tabId, null, tabId));
      btn.type = "button";
      btn.setAttribute("role", "tab");
      btn.setAttribute("aria-selected", active ? "true" : "false");
      btn.setAttribute("data-detail-tab", tabId);
      btn.addEventListener("click", () => {
        if (dState.activeTab === tabId) return;
        dState.activeTab = tabId;
        renderDrawer();
        loadTaskDetail(true);
      });
      tabsBar.appendChild(btn);
    }
    drawerEl.appendChild(tabsBar);

    // Body
    const body = makeEl("div", "detail-body");
    body.setAttribute("role", "tabpanel");
    if (dState.activeTab === "overview") body.appendChild(renderOverviewTab(task));
    else if (dState.activeTab === "files") body.appendChild(renderFilesTab(task));
    else if (dState.activeTab === "uris") body.appendChild(renderUrisTab(task));
    else if (dState.activeTab === "servers") body.appendChild(renderServersTab());
    else if (dState.activeTab === "peers") body.appendChild(renderPeersTab());
    else if (dState.activeTab === "trackers") body.appendChild(renderTrackersTab(task));
    else if (dState.activeTab === "pieces") body.appendChild(renderPiecesTab(task));
    else if (dState.activeTab === "options") body.appendChild(renderOptionsTab(task));
    drawerEl.appendChild(body);

    backdropEl.appendChild(drawerEl);
    mountEl.replaceChildren(backdropEl);
  }

  function mount() {
    mountEl = document.getElementById("detail-drawer-mount");
    if (kakera.bus && typeof kakera.bus.on === "function") {
      kakera.bus.on("detail:open", (payload) => {
        const id = payload && (payload.id || payload.task_id) ? String(payload.id || payload.task_id) : "";
        if (id) openDrawer(id);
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
    if (typeof document !== "undefined") {
      document.addEventListener("keydown", (ev) => {
        if (ev.key === "Escape" && dState.open) {
          closeDrawer();
        }
      });
    }
  }

  function onLocaleChange() {
    if (dState.open) renderDrawer();
  }

  kakera.register("detail", {
    mount,
    onLocaleChange,
    open: openDrawer,
    close: closeDrawer,
  });
})();
