(() => {
  "use strict";

  const kakera = globalThis.kakera;
  if (!kakera) return;

  const ACTIVE_STATES = new Set(["active", "resolving", "verifying", "finalizing", "seeding"]);
  const WAITING_STATES = new Set(["pending", "paused"]);
  const STOPPED_STATES = new Set(["completed", "error", "removed"]);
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
  const PROTOCOLS = ["http", "bt", "hls", "dash", "ftp", "sftp", "webdav", "s3"];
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

  const CAT_FILTER_ALL = "__all__";
  const CAT_FILTER_UNCATEGORIZED = "__uncat__";
  const BATCH_CONCURRENCY = 6;

  const uiState = {
    tab: "all",
    search: "",
    protocol: "all",
    exactState: "all",
    sortBy: "queue",
    categoryFilter: CAT_FILTER_ALL,
    tagFilterUntagged: false,
    selectedTags: new Set(),
    selectedIds: new Set(),
    inspectedTaskId: "",
    visibleTasks: [],
    taskById: new Map(),
    cardHandlesById: new Map(),
    lastCatSelectSig: "",
    lastTagBarSig: "",
    emptyEl: null,
    batchModal: null,
    unsubProgress: null,
    unsubSessionReset: null,
    unsubTaxonomy: null,
    unsubDetailActive: null,
  };

  const dom = {};

  function t(key, params, fallback) {
    return kakera.t(key, params, fallback);
  }

  function currentLocale() {
    return kakera.state && kakera.state.locale ? String(kakera.state.locale) : "en";
  }

  function reconcileChildren(parent, desiredNodes) {
    if (typeof kakera.reconcileChildren === "function") {
      kakera.reconcileChildren(parent, desiredNodes);
      return;
    }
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

  function makeEl(tag, className, text) {
    const el = document.createElement(tag);
    if (className) el.className = className;
    if (text !== undefined && text !== null) el.textContent = String(text);
    return el;
  }

  function taskProgress(task) {
    return (task && task.progress) || {};
  }

  function taskMetrics(task) {
    return (task && task.metrics) || {};
  }

  function finiteNum(val) {
    const n = Number(val);
    return Number.isFinite(n) ? n : 0;
  }

  function computeBytePct(completed, total, completedFallback) {
    const n = finiteNum(total);
    const c = finiteNum(completed);
    if (n <= 0) return completedFallback ? 100 : 0;
    if (c <= 0) return 0;
    if (c >= n) return 100;
    return Math.min(99.9, Math.floor((c / n) * 1000) / 10);
  }

  function formatBytePct(completed, total, completedFallback) {
    const n = finiteNum(total);
    const c = finiteNum(completed);
    if (n <= 0) return completedFallback ? "100" : "0";
    if (c <= 0) return "0";
    if (c >= n) return "100";
    return Math.min(99.9, Math.floor((c / n) * 1000) / 10).toFixed(1);
  }

  function getProgressPct(task) {
    const p = taskProgress(task);
    return computeBytePct(p.completed_length, p.total_length, Boolean(task && task.state === "completed"));
  }

  function getVerifyPct(task) {
    const p = taskProgress(task);
    const m = taskMetrics(task);
    return computeBytePct(m.verified_length, p.total_length, false);
  }

  function isLiveRecordingTask(task) {
    if (!task) return false;
    const proto = kakera.normalizeProtocol(task.protocol, task);
    const total = Number(taskProgress(task).total_length) || 0;
    return (proto === "hls" || proto === "dash") && task.state === "active" && total === 0;
  }

  async function runBoundedBatch(items, workerFn) {
    const results = new Array(items.length);
    let cursor = 0;

    async function runner() {
      while (cursor < items.length) {
        const idx = cursor++;
        try {
          const val = await workerFn(items[idx], idx);
          results[idx] = { status: "fulfilled", value: val };
        } catch (err) {
          results[idx] = { status: "rejected", reason: err };
        }
      }
    }

    const workers = [];
    const count = Math.min(BATCH_CONCURRENCY, items.length);
    for (let i = 0; i < count; i++) {
      workers.push(runner());
    }
    await Promise.all(workers);
    return results;
  }

  function summarizeBatchResults(results) {
    let succeeded = 0;
    let failed = 0;
    let firstErr = null;
    for (let i = 0; i < results.length; i++) {
      if (results[i].status === "fulfilled") {
        succeeded++;
      } else {
        failed++;
        if (!firstErr) firstErr = results[i].reason;
      }
    }
    if (failed === 0) {
      kakera.showToast("bulk.batchSuccess", { count: succeeded }, "success", "Applied action to " + succeeded + " task(s).");
    } else if (succeeded > 0) {
      kakera.showToast(
        "bulk.batchPartial",
        { succeeded, failed, message: kakera.formatErrorDetail(firstErr) },
        "warn",
        "Completed " + succeeded + ", " + failed + " failed."
      );
    } else {
      kakera.showError("bulk.batchFailed", { count: failed }, firstErr, "Batch action failed.");
    }
  }

  async function runTaskAction(task, action) {
    if (!task || !task.id) return;
    const id = String(task.id);
    const encId = encodeURIComponent(id);
    const name = kakera.deriveTaskName(task);

    try {
      if (action === "pause") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/pause", { method: "POST" });
        kakera.showToast("toast.actionSuccess", { method: t("task.action.pause", null, "Pause") }, "success");
      } else if (action === "forcePause") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/pause?force=true", { method: "POST" });
        kakera.showToast("toast.actionSuccess", { method: t("task.action.forcePause", null, "Force Pause") }, "success");
      } else if (action === "resume" || action === "retry") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/resume", { method: "POST" });
        kakera.showToast("toast.actionSuccess", { method: t("task.action." + action, null, action) }, "success");
      } else if (action === "recheck") {
        await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/recheck", { method: "POST" });
        kakera.showToast("toast.recheckStarted", null, "info", "Integrity recheck started.");
      } else if (action === "finish") {
        try {
          await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + "/finish", { method: "POST" });
          kakera.showToast("toast.finishRecordingStarted", null, "info", "Finishing live recording and saving file...");
        } catch (err) {
          if (err && (err.status === 409 || err.status === 400)) {
            kakera.showToast("toast.finishRecordingNotLive", null, "warn", "This task is not an active live recording.");
          } else {
            kakera.showError("toast.finishRecordingFailed", null, err, "Failed to finish recording: {message}");
          }
          return;
        }
      } else if (action === "remove") {
        const res = await kakera.confirm({
          titleKey: "detail.confirm.removeTitle",
          messageKey: "detail.confirm.removeMessage",
          messageParams: { name },
          confirmKey: "task.action.remove",
          danger: true,
          showDeleteFiles: true,
        });
        if (!res || !res.confirmed) return;
        const qs = res.deleteFiles ? "?delete_files=true" : "";
        const delResp = await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + qs, { method: "DELETE" });
        if (delResp && Array.isArray(delResp.warnings) && delResp.warnings.length > 0) {
          kakera.showToast("toast.deleteFilesWarnings", { warnings: delResp.warnings.join("; ") }, "warn");
        } else {
          kakera.showToast("toast.actionSuccess", { method: t("task.action.remove", null, "Remove") }, "success");
        }
      } else if (action === "clear") {
        const res = await kakera.confirm({
          titleKey: "detail.confirm.removeResultTitle",
          messageKey: "detail.confirm.removeResultMessage",
          messageParams: { name },
          confirmKey: "task.action.clear",
          danger: true,
          showDeleteFiles: true,
        });
        if (!res || !res.confirmed) return;
        const qs = "?purge=true&only_if_stopped=true" + (res.deleteFiles ? "&delete_files=true" : "");
        const delResp = await kakera.apiFetch("/kakera/api/v1/tasks/" + encId + qs, { method: "DELETE" });
        if (delResp && Array.isArray(delResp.warnings) && delResp.warnings.length > 0) {
          kakera.showToast("toast.deleteFilesWarnings", { warnings: delResp.warnings.join("; ") }, "warn");
        } else {
          kakera.showToast("toast.actionSuccess", { method: t("task.action.clear", null, "Clear") }, "success");
        }
      }
      kakera.refreshAll(true);
    } catch (err) {
      if (action === "recheck") {
        kakera.showError("toast.recheckFailed", null, err, "Failed to start recheck: {message}");
      } else {
        kakera.showError("error.actionFailed", { method: action }, err, action + " failed: {message}");
      }
    }
  }

  async function moveTaskPosition(task, pos, origin) {
    if (!task || !task.id) return;
    try {
      const resp = await kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(task.id) + "/position", {
        method: "POST",
        body: { pos, origin },
      });
      const nextPos = resp && typeof resp.position === "number" ? resp.position : pos;
      kakera.showToast("task.queue.moved", { position: nextPos }, "success", "Moved task to queue position " + nextPos + ".");
      kakera.refreshAll(true);
    } catch (err) {
      kakera.showError("error.actionFailed", { method: "position" }, err, "Queue move failed: {message}");
    }
  }

  async function handleGlobalAction(action) {
    try {
      if (action === "pauseAll") {
        await kakera.apiFetch("/kakera/api/v1/tasks/pause-all", { method: "POST" });
        kakera.showToast("bulk.pauseAllSuccess", null, "success");
      } else if (action === "forcePauseAll") {
        const ok = await kakera.confirm({
          titleKey: "bulk.confirmForcePauseAllTitle",
          messageKey: "bulk.confirmForcePauseAllMessage",
          confirmKey: "bulk.forcePauseAll",
          danger: true,
        });
        if (!ok) return;
        await kakera.apiFetch("/kakera/api/v1/tasks/pause-all?force=true", { method: "POST" });
        kakera.showToast("bulk.forcePauseAllSuccess", null, "success");
      } else if (action === "resumeAll") {
        await kakera.apiFetch("/kakera/api/v1/tasks/resume-all", { method: "POST" });
        kakera.showToast("bulk.resumeAllSuccess", null, "success");
      } else if (action === "purgeStopped") {
        const res = await kakera.confirm({
          titleKey: "bulk.confirmPurgeStoppedTitle",
          messageKey: "bulk.confirmPurgeStoppedMessage",
          confirmKey: "toolbar.purgeStopped",
          danger: true,
          showDeleteFiles: true,
        });
        if (!res || !res.confirmed) return;

        if (!res.deleteFiles) {
          const resp = await kakera.apiFetch("/kakera/api/v1/tasks/purge-stopped", { method: "POST" });
          const count = resp && typeof resp.purged === "number" ? resp.purged : 0;
          kakera.showToast("bulk.purgeSuccess", { count }, "success", "Purged " + count + " stopped download record(s).");
        } else {
          const stoppedPage = await kakera.apiFetch("/kakera/api/v1/tasks?state=completed,error,removed&offset=0&limit=500");
          const stoppedItems = stoppedPage && Array.isArray(stoppedPage.items) ? stoppedPage.items : [];
          if (stoppedItems.length === 0) {
            kakera.showToast("bulk.purgeSuccess", { count: 0 }, "info");
          } else {
            const results = await runBoundedBatch(stoppedItems, (item) =>
              kakera.apiFetch("/kakera/api/v1/tasks/" + encodeURIComponent(item.id) + "?purge=true&delete_files=true&only_if_stopped=true", {
                method: "DELETE",
              })
            );
            let purgedCount = 0;
            const allWarnings = [];
            for (let i = 0; i < results.length; i++) {
              if (results[i].status === "fulfilled") {
                purgedCount++;
                const v = results[i].value;
                if (v && Array.isArray(v.warnings)) {
                  allWarnings.push(...v.warnings);
                }
              }
            }
            if (allWarnings.length > 0) {
              kakera.showToast("toast.deleteFilesWarnings", { warnings: allWarnings.slice(0, 3).join("; ") }, "warn");
            }
            kakera.showToast("bulk.purgeSuccess", { count: purgedCount }, "success", "Purged " + purgedCount + " stopped download record(s).");
          }
        }
      }
      kakera.refreshAll(true);
    } catch (err) {
      if (action === "purgeStopped") {
        kakera.showError("error.purgeFailed", null, err, "Purge failed: {message}");
      } else {
        kakera.showError("error.actionFailed", { method: action }, err);
      }
    }
  }

  async function handleSelectedBulkAction(action) {
    const selectedTasks = [];
    uiState.selectedIds.forEach((id) => {
      const task = uiState.taskById.get(id);
      if (task) selectedTasks.push(task);
    });
    if (selectedTasks.length === 0) return;

    let eligible = [];
    if (action === "pause") {
      eligible = selectedTasks.filter((tk) => tk.state === "active" || tk.state === "pending" || tk.state === "resolving");
    } else if (action === "resume") {
      eligible = selectedTasks.filter((tk) => tk.state === "paused" || tk.state === "error");
    } else if (action === "remove") {
      eligible = selectedTasks.filter((tk) => !STOPPED_STATES.has(tk.state));
    } else if (action === "clear") {
      eligible = selectedTasks.filter((tk) => STOPPED_STATES.has(tk.state));
    }

    if (eligible.length === 0) {
      kakera.showToast("bulk.batchNoEligible", null, "info", "None of the selected tasks support this action.");
      return;
    }

    let deleteFiles = false;
    if (action === "remove" || action === "clear") {
      const res = await kakera.confirm(
        action === "remove"
          ? {
              titleKey: "bulk.confirmRemoveSelectedTitle",
              messageKey: "bulk.confirmRemoveSelectedMessage",
              messageParams: { count: eligible.length },
              confirmKey: "bulk.removeSelected",
              danger: true,
              showDeleteFiles: true,
            }
          : {
              titleKey: "bulk.confirmClearSelectedTitle",
              messageKey: "bulk.confirmClearSelectedMessage",
              messageParams: { count: eligible.length },
              confirmKey: "bulk.clearSelected",
              danger: true,
              showDeleteFiles: true,
            }
      );
      if (!res || !res.confirmed) return;
      deleteFiles = Boolean(res.deleteFiles);
    }

    const results = await runBoundedBatch(eligible, (tk) => {
      const enc = encodeURIComponent(tk.id);
      if (action === "pause") return kakera.apiFetch("/kakera/api/v1/tasks/" + enc + "/pause", { method: "POST" });
      if (action === "resume") return kakera.apiFetch("/kakera/api/v1/tasks/" + enc + "/resume", { method: "POST" });
      if (action === "remove") {
        return kakera.apiFetch("/kakera/api/v1/tasks/" + enc + (deleteFiles ? "?delete_files=true" : ""), { method: "DELETE" });
      }
      return kakera.apiFetch(
        "/kakera/api/v1/tasks/" + enc + "?purge=true&only_if_stopped=true" + (deleteFiles ? "&delete_files=true" : ""),
        { method: "DELETE" }
      );
    });

    summarizeBatchResults(results);
    uiState.selectedIds.clear();
    kakera.refreshAll(true);
  }

  function closeBatchModal() {
    uiState.batchModal = null;
    if (dom.batchModalMount) {
      dom.batchModalMount.replaceChildren();
    }
  }

  function openBatchCategoryModal() {
    if (!kakera.taxonomy || uiState.selectedIds.size === 0 || !dom.batchModalMount) return;
    const ids = Array.from(uiState.selectedIds);

    const dialog = document.createElement("dialog");
    dialog.className = "confirm-dialog batch-taxonomy-dialog";
    dialog.setAttribute("aria-modal", "true");

    const form = makeEl("form", "batch-modal-form");
    form.appendChild(makeEl("h3", "confirm-title", t("bulk.setCategoryTitle", null, "Set Category for Selected Tasks")));
    form.appendChild(makeEl("p", "confirm-message", t("bulk.setCategoryDesc", { count: ids.length }, "Apply category to " + ids.length + " selected task(s).")));

    const field = makeEl("div", "field");
    const lbl = makeEl("label", "field-label", t("bulk.categorySelectLabel", null, "Category"));
    lbl.setAttribute("for", "batch-cat-select");
    const sel = document.createElement("select");
    sel.id = "batch-cat-select";
    sel.className = "select-control";
    const optClear = document.createElement("option");
    optClear.value = "";
    optClear.textContent = t("bulk.clearCategoryOption", null, "Clear category (Uncategorized)");
    sel.appendChild(optClear);
    const cats = kakera.taxonomy.getCategories();
    for (let i = 0; i < cats.length; i++) {
      const o = document.createElement("option");
      o.value = cats[i].name;
      o.textContent = cats[i].name;
      sel.appendChild(o);
    }
    field.append(lbl, sel);
    form.appendChild(field);

    const actions = makeEl("div", "confirm-actions");
    const cancelBtn = makeEl("button", "btn btn-secondary", t("confirm.cancel", null, "Cancel"));
    cancelBtn.type = "button";
    const applyBtn = makeEl("button", "btn btn-primary", t("bulk.applyCategory", null, "Apply Category"));
    applyBtn.type = "submit";
    actions.append(cancelBtn, applyBtn);
    form.appendChild(actions);
    dialog.appendChild(form);
    dom.batchModalMount.replaceChildren(dialog);

    const close = () => {
      try {
        if (typeof dialog.close === "function" && dialog.open) dialog.close();
      } catch (_) {
      }
      closeBatchModal();
    };
    cancelBtn.addEventListener("click", close);
    dialog.addEventListener("cancel", (ev) => { ev.preventDefault(); close(); });

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      applyBtn.disabled = true;
      const targetCat = sel.value || null;
      const results = await runBoundedBatch(ids, (id) =>
        kakera.taxonomy.setTaskCategory(id, targetCat, { refresh: false })
      );
      close();
      let okCount = 0;
      for (let i = 0; i < results.length; i++) {
        if (results[i].status === "fulfilled") okCount++;
      }
      if (okCount === results.length) {
        kakera.showToast("bulk.taxonomySuccess", { count: okCount }, "success");
      } else {
        summarizeBatchResults(results);
      }
      kakera.taxonomy.refresh({ force: true }).catch(() => {});
      kakera.refreshAll(true);
    });

    if (typeof dialog.showModal === "function") dialog.showModal();
    else dialog.setAttribute("open", "");
  }

  function openBatchTagsModal() {
    if (!kakera.taxonomy || uiState.selectedIds.size === 0 || !dom.batchModalMount) return;
    const ids = Array.from(uiState.selectedIds);

    const dialog = document.createElement("dialog");
    dialog.className = "confirm-dialog batch-taxonomy-dialog";
    dialog.setAttribute("aria-modal", "true");

    const form = makeEl("form", "batch-modal-form");
    form.appendChild(makeEl("h3", "confirm-title", t("bulk.editTagsTitle", null, "Edit Tags for Selected Tasks")));
    form.appendChild(makeEl("p", "confirm-message", t("bulk.editTagsDesc", { count: ids.length }, "Modify tags on " + ids.length + " selected task(s).")));

    const modeField = makeEl("div", "field");
    const modeLbl = makeEl("label", "field-label", t("bulk.tagsModeLabel", null, "Action"));
    modeLbl.setAttribute("for", "batch-tags-mode");
    const modeSel = document.createElement("select");
    modeSel.id = "batch-tags-mode";
    modeSel.className = "select-control";
    const modes = [
      { v: "add", l: t("bulk.tagsModeAdd", null, "Add tags") },
      { v: "remove", l: t("bulk.tagsModeRemove", null, "Remove tags") },
      { v: "replace", l: t("bulk.tagsModeReplace", null, "Replace all tags") },
    ];
    for (let i = 0; i < modes.length; i++) {
      const o = document.createElement("option");
      o.value = modes[i].v;
      o.textContent = modes[i].l;
      modeSel.appendChild(o);
    }
    modeField.append(modeLbl, modeSel);

    const inputField = makeEl("div", "field");
    const inpLbl = makeEl("label", "field-label", t("bulk.tagsInputLabel", null, "Tags (comma-separated)"));
    inpLbl.setAttribute("for", "batch-tags-input");
    const inp = document.createElement("input");
    inp.id = "batch-tags-input";
    inp.type = "text";
    inp.placeholder = t("bulk.tagsInputPlaceholder", null, "e.g. 4k, pt, hdr");
    const hint = makeEl("span", "field-hint", t("bulk.tagsReplaceHint", null, "Leave empty in Replace mode to clear all tags."));
    const errEl = makeEl("p", "auth-dialog-error hidden", "");
    errEl.setAttribute("role", "alert");
    inputField.append(inpLbl, inp, hint, errEl);

    form.append(modeField, inputField);

    const actions = makeEl("div", "confirm-actions");
    const cancelBtn = makeEl("button", "btn btn-secondary", t("confirm.cancel", null, "Cancel"));
    cancelBtn.type = "button";
    const applyBtn = makeEl("button", "btn btn-primary", t("bulk.applyTags", null, "Apply Tags"));
    applyBtn.type = "submit";
    actions.append(cancelBtn, applyBtn);
    form.appendChild(actions);
    dialog.appendChild(form);
    dom.batchModalMount.replaceChildren(dialog);

    const close = () => {
      try {
        if (typeof dialog.close === "function" && dialog.open) dialog.close();
      } catch (_) {
      }
      closeBatchModal();
    };
    cancelBtn.addEventListener("click", close);
    dialog.addEventListener("cancel", (ev) => { ev.preventDefault(); close(); });

    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const mode = modeSel.value;
      const parsed = kakera.taxonomy.parseTagInput(inp.value);
      if (!parsed.ok) {
        errEl.textContent = kakera.taxonomy.formatValidationError(parsed);
        errEl.classList.remove("hidden");
        return;
      }
      if (mode !== "replace" && parsed.tags.length === 0) {
        errEl.textContent = t("bulk.tagsRequiredErr", null, "Enter or select at least one tag.");
        errEl.classList.remove("hidden");
        return;
      }
      applyBtn.disabled = true;
      const results = await runBoundedBatch(ids, (id) => {
        if (mode === "add") return kakera.taxonomy.addTaskTags(id, parsed.tags, { refresh: false });
        if (mode === "remove") return kakera.taxonomy.removeTaskTags(id, parsed.tags, { refresh: false });
        return kakera.taxonomy.setTaskTags(id, parsed.tags, { refresh: false });
      });
      close();
      let okCount = 0;
      for (let i = 0; i < results.length; i++) {
        if (results[i].status === "fulfilled") okCount++;
      }
      if (okCount === results.length) {
        kakera.showToast("bulk.taxonomySuccess", { count: okCount }, "success");
      } else {
        summarizeBatchResults(results);
      }
      kakera.taxonomy.refresh({ force: true }).catch(() => {});
      kakera.refreshAll(true);
    });

    if (typeof dialog.showModal === "function") dialog.showModal();
    else dialog.setAttribute("open", "");
    inp.focus();
  }

  function filterAndSortTasks() {
    const allTasks = Array.isArray(kakera.state.tasks) ? kakera.state.tasks : [];
    const q = uiState.search.trim().toLowerCase();

    const filtered = [];
    for (let i = 0; i < allTasks.length; i++) {
      const task = allTasks[i];
      if (!task || !task.id) continue;

      if (uiState.tab === "active" && !ACTIVE_STATES.has(task.state)) continue;
      if (uiState.tab === "waiting" && !WAITING_STATES.has(task.state)) continue;
      if (uiState.tab === "stopped" && !STOPPED_STATES.has(task.state)) continue;

      if (uiState.exactState !== "all" && task.state !== uiState.exactState) continue;

      const proto = kakera.normalizeProtocol(task.protocol, task);
      if (uiState.protocol !== "all" && proto !== uiState.protocol) continue;

      const cat = typeof task.category === "string" ? task.category : "";
      if (uiState.categoryFilter === CAT_FILTER_UNCATEGORIZED) {
        if (cat !== "") continue;
      } else if (uiState.categoryFilter !== CAT_FILTER_ALL) {
        if (cat !== uiState.categoryFilter) continue;
      }

      const tags = Array.isArray(task.tags) ? task.tags : [];
      if (uiState.tagFilterUntagged) {
        if (tags.length > 0) continue;
      } else if (uiState.selectedTags.size > 0) {
        let allMatched = true;
        uiState.selectedTags.forEach((tg) => {
          if (!tags.includes(tg)) allMatched = false;
        });
        if (!allMatched) continue;
      }

      if (q) {
        const localizedState = typeof kakera.formatState === "function" ? kakera.formatState(task.state) : "";
        const localizedProto = typeof kakera.formatProtocol === "function" ? kakera.formatProtocol(proto) : "";
        const localizedErrKind = task.error_kind && typeof kakera.formatErrorKind === "function"
          ? kakera.formatErrorKind(task.error_kind)
          : "";
        const hay = [
          kakera.deriveTaskName(task),
          task.id,
          task.state,
          localizedState,
          proto,
          localizedProto,
          task.error_kind || "",
          localizedErrKind,
          task.error_message || "",
          cat,
          tags.join(" "),
          task.dir || "",
        ].join(" ").toLowerCase();
        if (!hay.includes(q)) continue;
      }

      filtered.push(task);
    }

    if (uiState.sortBy !== "queue") {
      filtered.sort((a, b) => {
        if (uiState.sortBy === "name") {
          const na = kakera.deriveTaskName(a).toLowerCase();
          const nb = kakera.deriveTaskName(b).toLowerCase();
          return na < nb ? -1 : na > nb ? 1 : 0;
        }
        if (uiState.sortBy === "progress") {
          return getProgressPct(b) - getProgressPct(a);
        }
        if (uiState.sortBy === "speed") {
          return (Number(taskMetrics(b).download_speed) || 0) - (Number(taskMetrics(a).download_speed) || 0);
        }
        if (uiState.sortBy === "size") {
          return (Number(taskProgress(b).total_length) || 0) - (Number(taskProgress(a).total_length) || 0);
        }
        return 0;
      });
    }

    return filtered;
  }

  function stateBadgeTone(st) {
    if (st === "active" || st === "resolving" || st === "seeding") return "badge-active";
    if (st === "completed") return "badge-ok";
    if (st === "error") return "badge-err";
    if (st === "paused" || st === "pending" || st === "verifying" || st === "finalizing") return "badge-warn";
    return "badge-muted";
  }

  function createTaskCardHandle(id) {
    const card = makeEl("article", "task-card task-state-unknown");
    card.setAttribute("data-task-id", id);

    // Header row
    const head = makeEl("div", "task-card-head");
    const checkWrap = makeEl("label", "task-select-wrap");
    const checkbox = document.createElement("input");
    checkbox.type = "checkbox";
    checkbox.className = "task-checkbox";
    checkbox.addEventListener("change", () => {
      if (checkbox.checked) uiState.selectedIds.add(id);
      else uiState.selectedIds.delete(id);
      renderBulkBar();
    });
    checkWrap.appendChild(checkbox);

    const titleBtn = makeEl("button", "task-name-btn", "");
    titleBtn.type = "button";
    titleBtn.addEventListener("click", () => {
      kakera.bus.emit("detail:open", { id });
    });

    const badges = makeEl("div", "task-badges");
    const protoBadge = makeEl("span", "badge badge-proto", "");
    const stateBadge = makeEl("span", "badge badge-state badge-muted", "");
    const idChip = makeEl("span", "task-id-chip table-mono", "");
    const taxonomyBadgesWrap = makeEl("span", "task-taxonomy-badges");
    badges.append(protoBadge, stateBadge, idChip, taxonomyBadgesWrap);

    head.append(checkWrap, titleBtn, badges);
    card.appendChild(head);

    // Progress bar
    const progressWrap = makeEl("div", "task-progress-wrap");
    const progressTrack = makeEl("div", "progress-track");
    const progressFill = makeEl("div", "progress-fill");
    progressTrack.appendChild(progressFill);
    const progressPctEl = makeEl("span", "task-progress-pct", "0%");
    progressWrap.append(progressTrack, progressPctEl);
    card.appendChild(progressWrap);

    // Metrics row
    const metaRow = makeEl("div", "task-meta-row");
    const sizeEl = makeEl("span", "task-meta-item", "");
    const dlEl = makeEl("span", "task-meta-item", "");
    const ulEl = makeEl("span", "task-meta-item", "");
    const connEl = makeEl("span", "task-meta-item", "");
    const etaEl = makeEl("span", "task-meta-item", "");

    const btMetaEl = makeEl("span", "task-meta-bt hidden");
    const btSeedersEl = makeEl("span", "task-meta-item", "");
    const btRatioEl = makeEl("span", "task-meta-item hidden", "");
    btMetaEl.append(btSeedersEl, btRatioEl);

    const verifyingEl = makeEl("span", "task-meta-item task-meta-verifying hidden", "");
    metaRow.append(sizeEl, dlEl, ulEl, connEl, etaEl, btMetaEl, verifyingEl);
    card.appendChild(metaRow);

    // Error banner (typed ErrorKind)
    const errorLineEl = makeEl("div", "task-error-line hidden", "");
    card.appendChild(errorLineEl);

    // Actions row
    const actionsRow = makeEl("div", "task-actions-row");
    card.appendChild(actionsRow);

    return {
      id,
      task: null,
      card,
      checkbox,
      titleBtn,
      protoBadge,
      stateBadge,
      idChip,
      taxonomyBadgesWrap,
      progressFill,
      progressPctEl,
      sizeEl,
      dlEl,
      ulEl,
      connEl,
      etaEl,
      btMetaEl,
      btSeedersEl,
      btRatioEl,
      verifyingEl,
      errorLineEl,
      actionsRow,
      state: "",
      protocol: "",
      name: "",
      taxonomyKey: "",
      errorKey: "",
      actionsKey: "",
      locale: "",
      isLiveRecording: false,
      initialized: false,
    };
  }

  function rebuildCardTaxonomyBadges(handle, task) {
    const frag = document.createDocumentFragment();
    if (kakera.taxonomy) {
      if (task.category) {
        const cat = task.category;
        frag.appendChild(
          kakera.taxonomy.createCategoryBadge(cat, {
            title: t("taxonomy.clickFilterCategory", { name: cat }, 'Filter by category "' + cat + '"'),
            onClick: () => {
              uiState.categoryFilter = uiState.categoryFilter === cat ? CAT_FILTER_ALL : cat;
              renderTasks();
            },
          })
        );
      }
      if (Array.isArray(task.tags)) {
        for (let i = 0; i < task.tags.length; i++) {
          const tg = task.tags[i];
          frag.appendChild(
            kakera.taxonomy.createTagChip(tg, {
              title: t("taxonomy.clickFilterTag", { name: tg }, 'Filter by tag "' + tg + '"'),
              onClick: () => {
                uiState.tagFilterUntagged = false;
                if (uiState.selectedTags.has(tg)) uiState.selectedTags.delete(tg);
                else uiState.selectedTags.add(tg);
                renderTasks();
              },
            })
          );
        }
      }
    }
    handle.taxonomyBadgesWrap.replaceChildren(frag);
  }

  function rebuildCardActions(handle, taskState, isLiveRec) {
    const id = handle.id;
    const frag = document.createDocumentFragment();
    const addActBtn = (label, cls, fn) => {
      const b = makeEl("button", "btn btn-sm " + cls, label);
      b.type = "button";
      b.addEventListener("click", fn);
      frag.appendChild(b);
    };

    if (taskState === "active" || taskState === "resolving" || taskState === "pending") {
      addActBtn(t("task.action.pause", null, "Pause"), "btn-secondary", () => runTaskAction(handle.task, "pause"));
      addActBtn(t("task.action.forcePause", null, "Force Pause"), "btn-ghost", () => runTaskAction(handle.task, "forcePause"));
    }
    if (taskState === "paused") {
      addActBtn(t("task.action.resume", null, "Resume"), "btn-primary", () => runTaskAction(handle.task, "resume"));
    }
    if (taskState === "error") {
      addActBtn(t("task.action.retry", null, "Retry"), "btn-primary", () => runTaskAction(handle.task, "retry"));
    }
    if (isLiveRec) {
      addActBtn(t("task.action.finishRecording", null, "Finish Recording"), "btn-secondary", () => runTaskAction(handle.task, "finish"));
    }
    if (taskState === "completed" || taskState === "paused" || taskState === "error" || taskState === "seeding") {
      addActBtn(t("task.action.recheck", null, "Recheck"), "btn-ghost", () => runTaskAction(handle.task, "recheck"));
    }
    if (STOPPED_STATES.has(taskState)) {
      addActBtn(t("task.action.clear", null, "Clear"), "btn-danger", () => runTaskAction(handle.task, "clear"));
    } else if (taskState !== "finalizing") {
      addActBtn(t("task.action.remove", null, "Remove"), "btn-danger", () => runTaskAction(handle.task, "remove"));
    }

    // Queue position controls strictly for pending / paused
    if (WAITING_STATES.has(taskState)) {
      const qGroup = makeEl("div", "task-queue-controls");
      qGroup.setAttribute("role", "group");
      qGroup.setAttribute("aria-label", t("task.queue.groupLabel", null, "Queue position controls"));
      const moves = [
        { label: "⤒", title: t("task.queue.top", null, "Move to top"), pos: 0, origin: "start" },
        { label: "↑", title: t("task.queue.up", null, "Move up"), pos: -1, origin: "current" },
        { label: "↓", title: t("task.queue.down", null, "Move down"), pos: 1, origin: "current" },
        { label: "⤓", title: t("task.queue.bottom", null, "Move to bottom"), pos: 0, origin: "end" },
      ];
      for (let i = 0; i < moves.length; i++) {
        const mv = moves[i];
        const qb = makeEl("button", "btn btn-ghost btn-xs", mv.label);
        qb.type = "button";
        qb.title = mv.title;
        qb.setAttribute("aria-label", mv.title);
        qb.addEventListener("click", () => moveTaskPosition(handle.task, mv.pos, mv.origin));
        qGroup.appendChild(qb);
      }
      frag.appendChild(qGroup);
    }

    addActBtn(t("task.action.details", null, "Details"), "btn-secondary", () => {
      kakera.bus.emit("detail:open", { id });
    });

    handle.actionsRow.replaceChildren(frag);
  }

  function patchTaskCardHandle(handle, task) {
    handle.task = task;
    const id = handle.id;
    const locale = currentLocale();
    const localeChanged = !handle.initialized || handle.locale !== locale;
    const taskState = String(task.state || "unknown");
    const stateChanged = !handle.initialized || handle.state !== taskState;
    const name = kakera.deriveTaskName(task);
    const nameChanged = !handle.initialized || handle.name !== name;
    const proto = kakera.normalizeProtocol(task.protocol, task);
    const protoChanged = !handle.initialized || handle.protocol !== proto;
    const prog = taskProgress(task);
    const met = taskMetrics(task);
    const isVerifying = taskState === "verifying";
    const isLiveRec = isLiveRecordingTask(task);
    const pct = isVerifying ? getVerifyPct(task) : getProgressPct(task);
    const pctText = isVerifying
      ? formatBytePct(met.verified_length, prog.total_length, false)
      : formatBytePct(prog.completed_length, prog.total_length, taskState === "completed");

    if (stateChanged) {
      handle.card.className = "task-card task-state-" + taskState;
    }
    handle.card.classList.toggle("task-card--inspected", uiState.inspectedTaskId === id);

    const isSelected = uiState.selectedIds.has(id);
    if (handle.checkbox.checked !== isSelected) {
      handle.checkbox.checked = isSelected;
    }
    if (nameChanged || localeChanged) {
      handle.checkbox.setAttribute("aria-label", t("task.selectTask", { name }, "Select " + name));
      handle.titleBtn.textContent = name;
      handle.titleBtn.setAttribute("aria-label", t("task.openDetails", { name }, "View details for " + name));
    }

    if (protoChanged || localeChanged) {
      handle.protoBadge.textContent = kakera.formatProtocol(proto) || PROTOCOL_LABELS[proto] || proto;
    }
    if (stateChanged || localeChanged) {
      handle.stateBadge.className = "badge badge-state " + stateBadgeTone(taskState);
      handle.stateBadge.textContent = kakera.formatState(taskState);
    }
    if (localeChanged) {
      handle.idChip.textContent = t("task.id", { id }, "ID: " + id);
    }

    const cat = typeof task.category === "string" ? task.category : "";
    const tags = Array.isArray(task.tags) ? task.tags : [];
    const taxonomyKey = kakera.taxonomy ? "1:" + cat + "\u0000" + tags.join("\u0001") : "0";
    if (!handle.initialized || handle.taxonomyKey !== taxonomyKey || localeChanged) {
      handle.taxonomyKey = taxonomyKey;
      rebuildCardTaxonomyBadges(handle, task);
    }

    handle.progressFill.classList.toggle("progress-fill--verifying", isVerifying);
    handle.progressFill.style.width = pct.toFixed(2) + "%";
    handle.progressPctEl.textContent = pctText + "%";

    const completed = finiteNum(prog.completed_length);
    const total = finiteNum(prog.total_length);
    handle.sizeEl.textContent = kakera.formatBytes(completed) + " / " + kakera.formatBytes(total);
    handle.dlEl.textContent = t("task.meta.download", { speed: kakera.formatSpeed(met.download_speed || 0) }, "DL " + kakera.formatSpeed(met.download_speed || 0));
    handle.ulEl.textContent = t("task.meta.upload", { speed: kakera.formatSpeed(met.upload_speed || 0) }, "UL " + kakera.formatSpeed(met.upload_speed || 0));
    handle.connEl.textContent = t("task.meta.connections", { count: Number(met.connections) || 0 }, "Conn " + (Number(met.connections) || 0));
    const remBytes = Math.max(0, total - completed);
    handle.etaEl.textContent = t("task.meta.eta", { eta: kakera.formatETA(remBytes, met.download_speed || 0) }, "ETA " + kakera.formatETA(remBytes, met.download_speed || 0));

    if (proto === "bt") {
      handle.btMetaEl.classList.remove("hidden");
      handle.btSeedersEl.textContent = t("task.meta.seeders", { count: Number(met.num_seeders) || 0 }, "Seeders " + (Number(met.num_seeders) || 0));
      const upl = finiteNum(prog.uploaded_length);
      if (completed > 0) {
        handle.btRatioEl.textContent = t("task.meta.ratio", { ratio: (upl / completed).toFixed(2) }, "Ratio " + (upl / completed).toFixed(2));
        handle.btRatioEl.classList.remove("hidden");
      } else {
        handle.btRatioEl.textContent = "";
        handle.btRatioEl.classList.add("hidden");
      }
    } else {
      handle.btMetaEl.classList.add("hidden");
      handle.btSeedersEl.textContent = "";
      handle.btRatioEl.textContent = "";
      handle.btRatioEl.classList.add("hidden");
    }

    if (isVerifying) {
      const vLen = finiteNum(met.verified_length);
      handle.verifyingEl.textContent = t(
        "task.meta.verified",
        { verified: kakera.formatBytes(vLen), pct: pctText },
        "Verified " + kakera.formatBytes(vLen) + " (" + pctText + "%)"
      );
      handle.verifyingEl.classList.remove("hidden");
    } else {
      handle.verifyingEl.textContent = "";
      handle.verifyingEl.classList.add("hidden");
    }

    const hasError = taskState === "error" && Boolean(task.error_kind || task.error_message);
    const errorKey = hasError ? String(task.error_kind || "") + "\u0000" + String(task.error_message || "") : "";
    if (!handle.initialized || handle.errorKey !== errorKey || localeChanged) {
      handle.errorKey = errorKey;
      if (hasError) {
        const kindLabel = task.error_kind ? kakera.formatErrorKind(task.error_kind) : "";
        const errText = kindLabel
          ? t("task.errorWithKind", { kind: kindLabel, message: task.error_message || kindLabel }, "Error (" + kindLabel + "): " + (task.error_message || kindLabel))
          : t("task.error", { message: task.error_message || "" }, "Error: " + (task.error_message || ""));
        handle.errorLineEl.textContent = errText;
        handle.errorLineEl.classList.remove("hidden");
      } else {
        handle.errorLineEl.textContent = "";
        handle.errorLineEl.classList.add("hidden");
      }
    }

    const actionsKey = taskState + "|" + (isLiveRec ? "1" : "0") + "|" + locale;
    if (!handle.initialized || handle.actionsKey !== actionsKey) {
      handle.actionsKey = actionsKey;
      rebuildCardActions(handle, taskState, isLiveRec);
    }

    handle.state = taskState;
    handle.protocol = proto;
    handle.name = name;
    handle.locale = locale;
    handle.isLiveRecording = isLiveRec;
    handle.initialized = true;
  }

  function handleDetailActive(payload) {
    const nextId = payload && payload.id ? String(payload.id) : "";
    const prevId = uiState.inspectedTaskId;
    if (nextId === prevId) return;
    uiState.inspectedTaskId = nextId;
    if (prevId) {
      const prevHandle = uiState.cardHandlesById.get(prevId);
      if (prevHandle && prevHandle.card && prevHandle.card.classList) {
        prevHandle.card.classList.remove("task-card--inspected");
      }
    }
    if (nextId) {
      const nextHandle = uiState.cardHandlesById.get(nextId);
      if (nextHandle && nextHandle.card && nextHandle.card.classList) {
        nextHandle.card.classList.add("task-card--inspected");
      }
    }
  }

  function handleLiveProgress(payload) {
    if (!payload || !payload.task_id) return;
    const id = String(payload.task_id);
    const handle = uiState.cardHandlesById.get(id);
    if (!handle) return;
    const prog = payload.progress || {};
    const met = payload.metrics || {};
    const total = finiteNum(prog.total_length);
    const completed = finiteNum(prog.completed_length);
    const pct = computeBytePct(completed, total, false);
    const pctText = formatBytePct(completed, total, false);

    handle.progressFill.style.width = pct.toFixed(2) + "%";
    handle.progressPctEl.textContent = pctText + "%";
    handle.sizeEl.textContent = kakera.formatBytes(completed) + " / " + kakera.formatBytes(total);
    handle.dlEl.textContent = t("task.meta.download", { speed: kakera.formatSpeed(met.download_speed || 0) }, "DL " + kakera.formatSpeed(met.download_speed || 0));
    handle.ulEl.textContent = t("task.meta.upload", { speed: kakera.formatSpeed(met.upload_speed || 0) }, "UL " + kakera.formatSpeed(met.upload_speed || 0));
    handle.connEl.textContent = t("task.meta.connections", { count: Number(met.connections) || 0 }, "Conn " + (Number(met.connections) || 0));
    const rem = Math.max(0, total - completed);
    handle.etaEl.textContent = t("task.meta.eta", { eta: kakera.formatETA(rem, met.download_speed || 0) }, "ETA " + kakera.formatETA(rem, met.download_speed || 0));

    if (handle.protocol === "bt") {
      if (met.num_seeders !== undefined) {
        handle.btSeedersEl.textContent = t(
          "task.meta.seeders",
          { count: Number(met.num_seeders) || 0 },
          "Seeders " + (Number(met.num_seeders) || 0)
        );
      }
      if (prog.uploaded_length !== undefined) {
        const upl = finiteNum(prog.uploaded_length);
        if (completed > 0) {
          handle.btRatioEl.textContent = t(
            "task.meta.ratio",
            { ratio: (upl / completed).toFixed(2) },
            "Ratio " + (upl / completed).toFixed(2)
          );
          handle.btRatioEl.classList.remove("hidden");
        } else {
          handle.btRatioEl.textContent = "";
          handle.btRatioEl.classList.add("hidden");
        }
      }
    }
  }

  function renderCategorySelect() {
    if (!dom.catSelect) return;
    if (typeof document !== "undefined" && document.activeElement === dom.catSelect) {
      return;
    }
    const cats = kakera.taxonomy ? kakera.taxonomy.getCategories() : [];
    const locale = currentLocale();
    const parts = [locale];
    for (let i = 0; i < cats.length; i++) {
      const c = cats[i];
      parts.push(String(c.name || "") + ":" + (typeof c.task_count === "number" ? String(c.task_count) : ""));
    }
    const sig = parts.join("\u0000");

    if (sig !== uiState.lastCatSelectSig) {
      uiState.lastCatSelectSig = sig;
      const frag = document.createDocumentFragment();
      const oAll = document.createElement("option");
      oAll.value = CAT_FILTER_ALL;
      oAll.textContent = t("taxonomy.allCategories", null, "All Categories");
      const oUncat = document.createElement("option");
      oUncat.value = CAT_FILTER_UNCATEGORIZED;
      oUncat.textContent = t("taxonomy.uncategorized", null, "Uncategorized");
      frag.append(oAll, oUncat);
      for (let i = 0; i < cats.length; i++) {
        const o = document.createElement("option");
        o.value = cats[i].name;
        o.textContent = cats[i].name + (typeof cats[i].task_count === "number" ? " (" + cats[i].task_count + ")" : "");
        frag.appendChild(o);
      }
      dom.catSelect.replaceChildren(frag);
    }

    if (dom.catSelect.value !== uiState.categoryFilter) {
      dom.catSelect.value = uiState.categoryFilter;
    }
    if (dom.catSelect.value !== uiState.categoryFilter) {
      uiState.categoryFilter = CAT_FILTER_ALL;
      dom.catSelect.value = CAT_FILTER_ALL;
    }
  }

  function renderTagFilterBar() {
    if (!dom.tagFilterBar) return;
    const hasTags = Boolean(kakera.taxonomy && kakera.taxonomy.hasTags());
    const tags = hasTags ? kakera.taxonomy.getTags() : [];
    const locale = currentLocale();

    if (!hasTags || tags.length === 0) {
      const emptySig = "empty:" + locale;
      if (uiState.lastTagBarSig !== emptySig) {
        uiState.lastTagBarSig = emptySig;
        dom.tagFilterBar.replaceChildren();
        dom.tagFilterBar.classList.add("hidden");
      }
      return;
    }

    const activeTags = Array.from(uiState.selectedTags).sort();
    const parts = [
      locale,
      uiState.tagFilterUntagged ? "1" : "0",
      activeTags.join("\u0001"),
    ];
    for (let i = 0; i < tags.length; i++) {
      const tg = tags[i];
      parts.push(String(tg.name || "") + ":" + (typeof tg.task_count === "number" ? String(tg.task_count) : ""));
    }
    const sig = parts.join("\u0000");
    if (sig === uiState.lastTagBarSig) {
      return;
    }
    uiState.lastTagBarSig = sig;

    dom.tagFilterBar.classList.remove("hidden");
    const frag = document.createDocumentFragment();
    frag.appendChild(makeEl("span", "field-hint", t("taxonomy.tags", null, "Tags") + ":"));

    const allBtn = makeEl(
      "button",
      "chip chip-btn" + (!uiState.tagFilterUntagged && uiState.selectedTags.size === 0 ? " chip-active" : ""),
      t("taxonomy.allTags", null, "All Tags")
    );
    allBtn.type = "button";
    allBtn.addEventListener("click", () => {
      uiState.tagFilterUntagged = false;
      uiState.selectedTags.clear();
      renderTasks();
    });
    frag.appendChild(allBtn);

    const untaggedBtn = makeEl(
      "button",
      "chip chip-btn" + (uiState.tagFilterUntagged ? " chip-active" : ""),
      t("taxonomy.untagged", null, "Untagged")
    );
    untaggedBtn.type = "button";
    untaggedBtn.addEventListener("click", () => {
      uiState.tagFilterUntagged = !uiState.tagFilterUntagged;
      if (uiState.tagFilterUntagged) uiState.selectedTags.clear();
      renderTasks();
    });
    frag.appendChild(untaggedBtn);

    for (let i = 0; i < tags.length; i++) {
      const tg = tags[i];
      const active = uiState.selectedTags.has(tg.name);
      frag.appendChild(
        kakera.taxonomy.createTagChip(tg.name, {
          count: tg.task_count,
          active,
          ariaPressed: active,
          onClick: () => {
            uiState.tagFilterUntagged = false;
            if (uiState.selectedTags.has(tg.name)) uiState.selectedTags.delete(tg.name);
            else uiState.selectedTags.add(tg.name);
            renderTasks();
          },
        })
      );
    }
    dom.tagFilterBar.replaceChildren(frag);
  }

  function renderBulkBar() {
    if (!dom.bulkBar) return;
    const count = uiState.selectedIds.size;
    const hasSelection = count > 0;

    if (dom.selectAllCb) {
      const visCount = uiState.visibleTasks.length;
      dom.selectAllCb.checked = visCount > 0 && count === visCount;
      dom.selectAllCb.indeterminate = count > 0 && count < visCount;
    }
    if (dom.selectedCountEl) {
      dom.selectedCountEl.textContent = t("bulk.selectedCount", { count }, count + " selected");
      dom.selectedCountEl.classList.toggle("hidden", !hasSelection);
    }
    if (dom.selectedActionsWrap) {
      dom.selectedActionsWrap.classList.toggle("hidden", !hasSelection);
    }
    if (dom.loadedTotalEl) {
      dom.loadedTotalEl.textContent = t(
        "toolbar.loadedOfTotal",
        { loaded: uiState.visibleTasks.length, total: kakera.state.tasksTotal || kakera.state.tasks.length },
        "Showing " + uiState.visibleTasks.length + " of " + (kakera.state.tasksTotal || kakera.state.tasks.length)
      );
    }
  }

  function renderTasks() {
    if (!dom.taskList) return;
    renderCategorySelect();
    renderTagFilterBar();

    const visible = filterAndSortTasks();
    uiState.visibleTasks = visible;
    uiState.taskById = new Map();
    const visibleIds = new Set();
    for (let i = 0; i < visible.length; i++) {
      const id = String(visible[i].id);
      uiState.taskById.set(id, visible[i]);
      visibleIds.add(id);
    }
    uiState.selectedIds.forEach((id) => {
      if (!visibleIds.has(id)) uiState.selectedIds.delete(id);
    });

    if (dom.truncationNotice) {
      const loaded = kakera.state.tasks.length;
      const total = kakera.state.tasksTotal || loaded;
      if (total > loaded) {
        dom.truncationNotice.textContent = t("task.truncatedList", { loaded, total }, "Showing " + loaded + " of " + total + " tasks.");
        dom.truncationNotice.classList.remove("hidden");
      } else {
        dom.truncationNotice.classList.add("hidden");
      }
    }

    if (visible.length === 0) {
      const isFiltered =
        uiState.search.trim() !== "" ||
        uiState.protocol !== "all" ||
        uiState.exactState !== "all" ||
        uiState.categoryFilter !== CAT_FILTER_ALL ||
        uiState.tagFilterUntagged ||
        uiState.selectedTags.size > 0;
      const emptyText = isFiltered
        ? t("task.emptyFiltered", null, "No downloads match your filter.")
        : t("task.empty", null, "No downloads in this view.");
      if (!uiState.emptyEl) {
        uiState.emptyEl = makeEl("div", "empty-state", emptyText);
      } else if (uiState.emptyEl.textContent !== emptyText) {
        uiState.emptyEl.textContent = emptyText;
      }
      reconcileChildren(dom.taskList, [uiState.emptyEl]);
    } else {
      const desiredNodes = new Array(visible.length);
      for (let i = 0; i < visible.length; i++) {
        const task = visible[i];
        const id = String(task.id);
        let handle = uiState.cardHandlesById.get(id);
        if (!handle) {
          handle = createTaskCardHandle(id);
          uiState.cardHandlesById.set(id, handle);
        }
        patchTaskCardHandle(handle, task);
        desiredNodes[i] = handle.card;
      }
      reconcileChildren(dom.taskList, desiredNodes);
    }

    uiState.cardHandlesById.forEach((_handle, id) => {
      if (!visibleIds.has(id)) {
        uiState.cardHandlesById.delete(id);
      }
    });

    renderBulkBar();
  }

  function renderStaticLabels() {
    if (!dom.toolbar) return;
    dom.toolbar.setAttribute("aria-label", t("toolbar.ariaLabel", null, "Task filters"));
    dom.tabBtns.all.textContent = t("toolbar.tabAll", null, "All");
    dom.tabBtns.active.textContent = t("toolbar.tabActive", null, "Active");
    dom.tabBtns.waiting.textContent = t("toolbar.tabWaiting", null, "Waiting");
    dom.tabBtns.stopped.textContent = t("toolbar.tabStopped", null, "Stopped");
    dom.searchInput.placeholder = t("toolbar.searchPlaceholder", null, "Filter by name, ID, status...");
    dom.searchInput.setAttribute("aria-label", t("toolbar.searchLabel", null, "Filter tasks"));
    dom.protoSelect.setAttribute("aria-label", t("toolbar.protocolFilterLabel", null, "Filter by protocol"));
    dom.stateSelect.setAttribute("aria-label", t("toolbar.stateFilterLabel", null, "Filter by engine state"));
    dom.sortSelect.setAttribute("aria-label", t("toolbar.sortLabel", null, "Sort tasks"));
    dom.catSelect.setAttribute("aria-label", t("taxonomy.filterByCategoryAria", null, "Filter by category"));
    dom.tagFilterBar.setAttribute("aria-label", t("taxonomy.filterByTagsAria", null, "Filter by tags"));
    dom.bulkBar.setAttribute("aria-label", t("bulk.ariaLabel", null, "Bulk task actions"));

    // Repopulate static select options cleanly
    const curProto = dom.protoSelect.value || "all";
    const protoFrag = document.createDocumentFragment();
    const oProtoAll = document.createElement("option");
    oProtoAll.value = "all";
    oProtoAll.textContent = t("protocol.all", null, "All Protocols");
    protoFrag.appendChild(oProtoAll);
    for (let i = 0; i < PROTOCOLS.length; i++) {
      const p = PROTOCOLS[i];
      const o = document.createElement("option");
      o.value = p;
      o.textContent = kakera.formatProtocol(p);
      protoFrag.appendChild(o);
    }
    dom.protoSelect.replaceChildren(protoFrag);
    dom.protoSelect.value = curProto;

    const curState = dom.stateSelect.value || "all";
    const stateFrag = document.createDocumentFragment();
    const oStateAll = document.createElement("option");
    oStateAll.value = "all";
    oStateAll.textContent = t("toolbar.stateAll", null, "All States");
    stateFrag.appendChild(oStateAll);
    for (let i = 0; i < TEN_STATES.length; i++) {
      const s = TEN_STATES[i];
      const o = document.createElement("option");
      o.value = s;
      o.textContent = kakera.formatState(s);
      stateFrag.appendChild(o);
    }
    dom.stateSelect.replaceChildren(stateFrag);
    dom.stateSelect.value = curState;

    const curSort = dom.sortSelect.value || "queue";
    const sortFrag = document.createDocumentFragment();
    const sortEntries = [
      { v: "queue", l: t("toolbar.sortQueue", null, "Sort: Queue Order") },
      { v: "name", l: t("toolbar.sortName", null, "Sort: Name") },
      { v: "progress", l: t("toolbar.sortProgress", null, "Sort: Progress") },
      { v: "speed", l: t("toolbar.sortSpeed", null, "Sort: Speed") },
      { v: "size", l: t("toolbar.sortSize", null, "Sort: Size") },
    ];
    for (let i = 0; i < sortEntries.length; i++) {
      const o = document.createElement("option");
      o.value = sortEntries[i].v;
      o.textContent = sortEntries[i].l;
      sortFrag.appendChild(o);
    }
    dom.sortSelect.replaceChildren(sortFrag);
    dom.sortSelect.value = curSort;

    dom.selectAllLabel.textContent = t("bulk.selectAll", null, "Select all");
    dom.btnDeselect.textContent = t("bulk.deselect", null, "Deselect");
    dom.btnBulkPause.textContent = t("bulk.pauseSelected", null, "Pause");
    dom.btnBulkResume.textContent = t("bulk.resumeSelected", null, "Resume");
    dom.btnBulkRemove.textContent = t("bulk.removeSelected", null, "Remove");
    dom.btnBulkClear.textContent = t("bulk.clearSelected", null, "Clear");
    dom.btnBulkCategory.textContent = t("bulk.setCategory", null, "Set Category");
    dom.btnBulkTags.textContent = t("bulk.editTags", null, "Edit Tags");
    dom.btnPauseAll.textContent = t("bulk.pauseAll", null, "Pause All");
    dom.btnForcePauseAll.textContent = t("bulk.forcePauseAll", null, "Force Pause All");
    dom.btnResumeAll.textContent = t("bulk.resumeAll", null, "Resume All");
    dom.btnPurgeStopped.textContent = t("toolbar.purgeStopped", null, "Purge Stopped");
  }

  function buildTasksDOM(mountEl) {
    mountEl.replaceChildren();
    uiState.cardHandlesById.clear();
    uiState.emptyEl = null;
    uiState.lastCatSelectSig = "";
    uiState.lastTagBarSig = "";

    dom.toolbar = document.createElement("search");
    dom.toolbar.className = "toolbar";

    const tabsWrap = makeEl("div", "filter-tabs");
    tabsWrap.setAttribute("role", "tablist");
    dom.tabBtns = {};
    const tabIds = ["all", "active", "waiting", "stopped"];
    for (let i = 0; i < tabIds.length; i++) {
      const tid = tabIds[i];
      const btn = makeEl("button", "filter-tab" + (tid === uiState.tab ? " active" : ""), tid);
      btn.type = "button";
      btn.setAttribute("role", "tab");
      btn.setAttribute("aria-selected", tid === uiState.tab ? "true" : "false");
      btn.setAttribute("data-filter-tab", tid);
      btn.addEventListener("click", () => {
        uiState.tab = tid;
        for (let j = 0; j < tabIds.length; j++) {
          const b = dom.tabBtns[tabIds[j]];
          const active = tabIds[j] === tid;
          b.classList.toggle("active", active);
          b.setAttribute("aria-selected", active ? "true" : "false");
        }
        renderTasks();
      });
      dom.tabBtns[tid] = btn;
      tabsWrap.appendChild(btn);
    }

    const controls = makeEl("div", "toolbar-controls");
    dom.searchInput = document.createElement("input");
    dom.searchInput.id = "task-search";
    dom.searchInput.type = "search";
    dom.searchInput.className = "input-control toolbar-search";
    dom.searchInput.addEventListener("input", () => {
      uiState.search = dom.searchInput.value;
      renderTasks();
    });

    dom.protoSelect = document.createElement("select");
    dom.protoSelect.id = "task-protocol-filter";
    dom.protoSelect.className = "select-control";
    dom.protoSelect.addEventListener("change", () => {
      uiState.protocol = dom.protoSelect.value;
      renderTasks();
    });

    dom.stateSelect = document.createElement("select");
    dom.stateSelect.id = "task-state-filter";
    dom.stateSelect.className = "select-control";
    dom.stateSelect.addEventListener("change", () => {
      uiState.exactState = dom.stateSelect.value;
      renderTasks();
    });

    dom.catSelect = document.createElement("select");
    dom.catSelect.id = "task-category-filter";
    dom.catSelect.className = "select-control";
    dom.catSelect.addEventListener("change", () => {
      uiState.categoryFilter = dom.catSelect.value;
      renderTasks();
    });
    dom.catSelect.addEventListener("blur", () => {
      renderCategorySelect();
    });

    dom.sortSelect = document.createElement("select");
    dom.sortSelect.id = "task-sort";
    dom.sortSelect.className = "select-control";
    dom.sortSelect.addEventListener("change", () => {
      uiState.sortBy = dom.sortSelect.value;
      renderTasks();
    });

    controls.append(dom.searchInput, dom.protoSelect, dom.stateSelect, dom.catSelect, dom.sortSelect);
    dom.toolbar.append(tabsWrap, controls);

    dom.tagFilterBar = makeEl("div", "task-tag-filter-bar chip-group hidden");
    dom.tagFilterBar.id = "task-tag-filter-bar";

    // Bulk bar
    dom.bulkBar = makeEl("div", "bulk-bar");
    const bulkLeft = makeEl("div", "bulk-left");
    const selAllWrap = makeEl("label", "checkbox-inline");
    dom.selectAllCb = document.createElement("input");
    dom.selectAllCb.type = "checkbox";
    dom.selectAllCb.addEventListener("change", () => {
      if (dom.selectAllCb.checked) {
        for (let i = 0; i < uiState.visibleTasks.length; i++) {
          uiState.selectedIds.add(uiState.visibleTasks[i].id);
        }
      } else {
        uiState.selectedIds.clear();
      }
      renderTasks();
    });
    dom.selectAllLabel = makeEl("span", "", "");
    selAllWrap.append(dom.selectAllCb, dom.selectAllLabel);

    dom.selectedCountEl = makeEl("span", "badge badge-active hidden", "");
    dom.selectedActionsWrap = makeEl("div", "bulk-selected-actions hidden");

    dom.btnBulkPause = makeEl("button", "btn btn-secondary btn-sm", "");
    dom.btnBulkPause.type = "button";
    dom.btnBulkPause.addEventListener("click", () => handleSelectedBulkAction("pause"));

    dom.btnBulkResume = makeEl("button", "btn btn-secondary btn-sm", "");
    dom.btnBulkResume.type = "button";
    dom.btnBulkResume.addEventListener("click", () => handleSelectedBulkAction("resume"));

    dom.btnBulkRemove = makeEl("button", "btn btn-danger btn-sm", "");
    dom.btnBulkRemove.type = "button";
    dom.btnBulkRemove.addEventListener("click", () => handleSelectedBulkAction("remove"));

    dom.btnBulkClear = makeEl("button", "btn btn-danger btn-sm", "");
    dom.btnBulkClear.type = "button";
    dom.btnBulkClear.addEventListener("click", () => handleSelectedBulkAction("clear"));

    dom.btnBulkCategory = makeEl("button", "btn btn-secondary btn-sm", "");
    dom.btnBulkCategory.id = "btn-bulk-category";
    dom.btnBulkCategory.type = "button";
    dom.btnBulkCategory.addEventListener("click", openBatchCategoryModal);

    dom.btnBulkTags = makeEl("button", "btn btn-secondary btn-sm", "");
    dom.btnBulkTags.id = "btn-bulk-tags";
    dom.btnBulkTags.type = "button";
    dom.btnBulkTags.addEventListener("click", openBatchTagsModal);

    dom.btnDeselect = makeEl("button", "btn btn-ghost btn-sm", "");
    dom.btnDeselect.type = "button";
    dom.btnDeselect.addEventListener("click", () => {
      uiState.selectedIds.clear();
      renderTasks();
    });

    dom.selectedActionsWrap.append(
      dom.btnBulkPause,
      dom.btnBulkResume,
      dom.btnBulkCategory,
      dom.btnBulkTags,
      dom.btnBulkRemove,
      dom.btnBulkClear,
      dom.btnDeselect
    );
    bulkLeft.append(selAllWrap, dom.selectedCountEl, dom.selectedActionsWrap);

    const bulkRight = makeEl("div", "bulk-right");
    dom.loadedTotalEl = makeEl("span", "field-hint", "");

    dom.btnPauseAll = makeEl("button", "btn btn-secondary btn-sm", "");
    dom.btnPauseAll.type = "button";
    dom.btnPauseAll.addEventListener("click", () => handleGlobalAction("pauseAll"));

    dom.btnForcePauseAll = makeEl("button", "btn btn-ghost btn-sm", "");
    dom.btnForcePauseAll.type = "button";
    dom.btnForcePauseAll.addEventListener("click", () => handleGlobalAction("forcePauseAll"));

    dom.btnResumeAll = makeEl("button", "btn btn-secondary btn-sm", "");
    dom.btnResumeAll.type = "button";
    dom.btnResumeAll.addEventListener("click", () => handleGlobalAction("resumeAll"));

    dom.btnPurgeStopped = makeEl("button", "btn btn-danger btn-sm", "");
    dom.btnPurgeStopped.id = "btn-purge-stopped";
    dom.btnPurgeStopped.type = "button";
    dom.btnPurgeStopped.addEventListener("click", () => handleGlobalAction("purgeStopped"));

    bulkRight.append(dom.loadedTotalEl, dom.btnPauseAll, dom.btnForcePauseAll, dom.btnResumeAll, dom.btnPurgeStopped);
    dom.bulkBar.append(bulkLeft, bulkRight);

    dom.truncationNotice = makeEl("div", "task-truncation-notice hidden", "");
    dom.truncationNotice.setAttribute("role", "status");

    dom.taskList = document.createElement("section");
    dom.taskList.id = "task-list";
    dom.taskList.className = "task-list";

    dom.batchModalMount = document.createElement("div");
    dom.batchModalMount.id = "taxonomy-batch-modal-mount";

    mountEl.append(dom.toolbar, dom.tagFilterBar, dom.bulkBar, dom.truncationNotice, dom.taskList, dom.batchModalMount);
  }

  function handleSessionReset() {
    closeBatchModal();
    uiState.categoryFilter = CAT_FILTER_ALL;
    uiState.tagFilterUntagged = false;
    uiState.selectedTags.clear();
    uiState.selectedIds.clear();
    uiState.inspectedTaskId = "";
    uiState.visibleTasks = [];
    uiState.taskById.clear();
    uiState.cardHandlesById.clear();
    uiState.lastCatSelectSig = "";
    uiState.lastTagBarSig = "";
    renderTasks();
  }

  function mount() {
    const mountEl = document.getElementById("tasks-mount");
    if (!mountEl) return;
    dom.root = mountEl;

    buildTasksDOM(mountEl);
    renderStaticLabels();
    renderTasks();

    if (kakera.bus && typeof kakera.bus.on === "function") {
      if (uiState.unsubProgress) uiState.unsubProgress();
      if (uiState.unsubSessionReset) uiState.unsubSessionReset();
      if (uiState.unsubTaxonomy) uiState.unsubTaxonomy();
      if (uiState.unsubDetailActive) uiState.unsubDetailActive();
      uiState.unsubProgress = kakera.bus.on("task:progress", handleLiveProgress);
      uiState.unsubSessionReset = kakera.bus.on("session:reset", handleSessionReset);
      uiState.unsubTaxonomy = kakera.bus.on("taxonomy:changed", () => renderTasks());
      uiState.unsubDetailActive = kakera.bus.on("detail:active", handleDetailActive);
    }
  }

  function onStateChange(_st, meta) {
    if (meta && meta.kind === "stats") return;
    renderTasks();
  }

  function onLocaleChange() {
    renderStaticLabels();
    renderTasks();
  }

  function onViewActivate() {
    renderTasks();
  }

  kakera.register("tasks", {
    mount,
    onStateChange,
    onLocaleChange,
    onViewActivate,
  });
})();
