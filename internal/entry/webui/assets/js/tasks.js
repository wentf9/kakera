(() => {
  "use strict";

  const kakera = window.kakera;
  if (!kakera || typeof kakera.register !== "function") {
    return;
  }

  const PROTOCOLS = ["http", "bt", "hls", "dash", "ftp", "sftp", "webdav", "s3"];
  const PROTOCOL_FALLBACKS = {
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
  };
  const FINE_STATES = [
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
  const EXTRA_FINE_STATES = new Set(["resolving", "verifying", "finalizing", "seeding"]);
  const TERMINAL_STATUSES = new Set(["complete", "error", "removed"]);
  const CAT_FILTER_ALL = "/all";
  const CAT_FILTER_UNCATEGORIZED = "/uncategorized";

  function t(key, params, fallback) {
    return kakera.t(key, params, fallback);
  }

  function showError(key, params, err, fallback) {
    return kakera.showError(key, params, err, fallback);
  }

  function showToast(key, params, kind, fallback) {
    if (typeof kakera.showToast === "function") {
      return kakera.showToast(key, params, kind, fallback);
    }
    return undefined;
  }

  function i18nKey(key) {
    return typeof kakera.i18nKey === "function" ? kakera.i18nKey(key) : key;
  }

  function parseNum(v) {
    if (typeof kakera.parseNum === "function") {
      return kakera.parseNum(v);
    }
    const n = Number(v);
    return Number.isFinite(n) && n >= 0 ? n : 0;
  }

  function formatBytes(bytes) {
    return typeof kakera.formatBytes === "function" ? kakera.formatBytes(bytes) : String(bytes) + " B";
  }

  function formatSpeed(bps) {
    return typeof kakera.formatSpeed === "function" ? kakera.formatSpeed(bps) : formatBytes(bps) + "/s";
  }

  function formatETA(total, completed, speed) {
    return typeof kakera.formatETA === "function" ? kakera.formatETA(total, completed, speed) : "--";
  }

  function formatStatusLabel(status) {
    return typeof kakera.formatStatusLabel === "function" ? kakera.formatStatusLabel(status) : String(status);
  }

  function formatStateLabel(st) {
    if (typeof kakera.formatStateLabel === "function") {
      return kakera.formatStateLabel(st);
    }
    return formatStatusLabel(st);
  }

  function statusBadgeClass(status) {
    return typeof kakera.statusBadgeClass === "function" ? kakera.statusBadgeClass(status) : "badge badge-muted";
  }

  function taskDisplayName(task) {
    if (typeof kakera.taskDisplayName === "function") {
      return kakera.taskDisplayName(task);
    }
    const gid = task && task.gid ? String(task.gid) : t("common.unknown", null, "unknown");
    return t("task.fallbackName", { gid: gid }, "Task " + gid);
  }

  function formatErrorDetail(err) {
    if (typeof kakera.formatErrorDetail === "function") {
      return kakera.formatErrorDetail(err);
    }
    return err && err.message ? String(err.message) : "Unknown error";
  }

  function normalizeProtocol(raw) {
    const val = String(raw || "").trim().toLowerCase();
    if (!val) return "unknown";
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
    if (typeof kakera.formatProtocolLabel === "function") {
      return kakera.formatProtocolLabel(proto);
    }
    const norm = normalizeProtocol(proto);
    const fb = PROTOCOL_FALLBACKS[norm] || PROTOCOL_FALLBACKS.unknown;
    return t("protocol." + norm, null, fb);
  }

  function makeLocalizedError(key, params, fallback) {
    if (typeof kakera.makeLocalizedError === "function") {
      return kakera.makeLocalizedError(key, params, fallback);
    }
    const err = new Error(t(key, params, fallback));
    err.i18nKey = key;
    err.i18nParams = params || null;
    err.i18nFallback = fallback;
    return err;
  }

  function getV2Meta(gid) {
    const tasksState = kakera.state && kakera.state.tasks;
    const byGid = tasksState && tasksState.v2MetaByGid;
    if (!byGid || !gid) return null;
    if (byGid instanceof Map) {
      return byGid.get(gid) || null;
    }
    return byGid[gid] || null;
  }

  function getTaskProtocol(task) {
    const meta = getV2Meta(task && task.gid);
    if (meta && meta.protocol) {
      return normalizeProtocol(meta.protocol);
    }
    if (typeof kakera.inferProtocol === "function") {
      return normalizeProtocol(kakera.inferProtocol(task));
    }
    if (task && (task.infoHash || task.bittorrent)) {
      return "bt";
    }
    return "http";
  }

  function isBitTorrentTask(task) {
    if (typeof kakera.isBitTorrentTask === "function") {
      return Boolean(kakera.isBitTorrentTask(task));
    }
    return Boolean(task && (task.infoHash || task.bittorrent || getTaskProtocol(task) === "bt"));
  }

  function getVerifiedLengthValue(task) {
    if (task && task.verifiedLength !== undefined && task.verifiedLength !== null && String(task.verifiedLength) !== "") {
      return parseNum(task.verifiedLength);
    }
    if (task && task.verified_length !== undefined && task.verified_length !== null && String(task.verified_length) !== "") {
      return parseNum(task.verified_length);
    }
    const meta = getV2Meta(task && task.gid);
    if (
      meta &&
      String(meta.state || "").toLowerCase() === "verifying" &&
      meta.verified_length !== undefined &&
      meta.verified_length !== null &&
      String(meta.verified_length) !== ""
    ) {
      return parseNum(meta.verified_length);
    }
    return null;
  }

  function getTaskFineState(task) {
    const meta = getV2Meta(task && task.gid);
    if (meta && meta.state) {
      return String(meta.state).toLowerCase();
    }
    if (getVerifiedLengthValue(task) !== null) {
      return "verifying";
    }
    const status = String((task && task.status) || "unknown").toLowerCase();
    if (status === "waiting") return "pending";
    if (status === "complete") return "completed";
    return status;
  }

  function getExtraFineState(task) {
    const meta = getV2Meta(task && task.gid);
    if (meta && meta.state) {
      const st = String(meta.state).toLowerCase();
      if (EXTRA_FINE_STATES.has(st)) {
        return st;
      }
    }
    if (getVerifiedLengthValue(task) !== null) {
      return "verifying";
    }
    return "";
  }

  function formatShareRatio(uploadLength, completedLength) {
    const up = parseNum(uploadLength);
    const done = parseNum(completedLength);
    if (done <= 0) {
      return "0.00";
    }
    const ratio = up / done;
    return Number.isFinite(ratio) ? ratio.toFixed(2) : "0.00";
  }

  function calcProgressPct(status, total, completed) {
    if (total > 0) {
      return Math.min(100, (completed / total) * 100);
    }
    return status === "complete" ? 100 : 0;
  }

  function formatLeftMeta(task, status, total, completed, pct) {
    let text = formatBytes(completed) + " / " + (total > 0 ? formatBytes(total) : "?") + " (" + pct.toFixed(1) + "%)";
    const verified = getVerifiedLengthValue(task);
    if (verified !== null && total > 0) {
      const verPct = Math.min(100, (verified / total) * 100).toFixed(0);
      text += "  |  " + t(
        "task.meta.verified",
        { verified: formatBytes(verified), pct: verPct },
        "Verified " + formatBytes(verified) + " (" + verPct + "%)"
      );
    }
    return text;
  }

  function formatRightMeta(task, status, total, completed, dlSpeed, ulSpeed, conns) {
    const bt = isBitTorrentTask(task);
    const dlText = formatSpeed(dlSpeed);
    const parts = [t("task.meta.download", { speed: dlText }, "DL " + dlText)];

    if (ulSpeed > 0 || (bt && status === "active")) {
      const ulText = formatSpeed(ulSpeed);
      parts.push(t("task.meta.upload", { speed: ulText }, "UL " + ulText));
    }
    if (status === "active") {
      parts.push(t("task.meta.connections", { count: conns }, "Conn " + conns));
      const etaText = formatETA(total, completed, dlSpeed);
      parts.push(t("task.meta.eta", { eta: etaText }, "ETA " + etaText));
    }
    if (bt) {
      if (task.numSeeders !== undefined && task.numSeeders !== null) {
        const seeders = parseNum(task.numSeeders);
        parts.push(t("task.meta.seeders", { count: seeders }, "Seeders " + seeders));
      }
      const ratioStr = formatShareRatio(task.uploadLength, completed);
      parts.push(t("task.meta.ratio", { ratio: ratioStr }, "Ratio " + ratioStr));
    }
    return parts.join("  |  ");
  }

  function getTaskTaxonomy(task) {
    if (kakera.taxonomy && typeof kakera.taxonomy.getTaskTaxonomy === "function") {
      return kakera.taxonomy.getTaskTaxonomy(task);
    }
    const meta = getV2Meta(task && task.gid);
    const category = meta && typeof meta.category === "string"
      ? meta.category
      : (task && typeof task.category === "string" ? task.category : "");
    const rawTags = meta && Array.isArray(meta.tags)
      ? meta.tags
      : (task && Array.isArray(task.tags) ? task.tags : []);
    return {
      category: category,
      tags: rawTags.map((tg) => String(tg)).filter(Boolean),
    };
  }

  function hasCategoriesCap() {
    return Boolean(kakera.taxonomy && typeof kakera.taxonomy.hasCategories === "function" && kakera.taxonomy.hasCategories());
  }

  function hasTagsCap() {
    return Boolean(kakera.taxonomy && typeof kakera.taxonomy.hasTags === "function" && kakera.taxonomy.hasTags());
  }

  const TASK_FILTER = Object.freeze({
    ALL: "all",
    ACTIVE: "active",
    WAITING: "waiting",
    STOPPED: "stopped",
  });

  const TASK_SORT = Object.freeze({
    QUEUE: "queue",
    NAME: "name",
    PROGRESS: "progress",
    SPEED: "speed",
    SIZE: "size",
  });

  function createCardRef(card, checkbox, fill, leftMeta, rightMeta, task) {
    return { card, checkbox, fill, leftMeta, rightMeta, task };
  }

  function createBatchModalState(type, releaseTrap, onKeyDown, prevFocus) {
    return { type, releaseTrap, onKeyDown, prevFocus };
  }

  const uiState = {
    filter: TASK_FILTER.ALL,
    protocolFilter: "all",
    fineStateFilter: "all",
    categoryFilter: CAT_FILTER_ALL,
    tagFilterUntagged: false,
    selectedTags: new Set(),
    sortBy: TASK_SORT.QUEUE,
    search: "",
    selectedGids: new Set(),
    visibleTasks: [],
    taskByGid: new Map(),
    cardRefsByGid: new Map(),
    batchModal: null,
    unsubProgress: null,
    unsubSessionReset: null,
    unsubTaxonomy: null,
  };

  const dom = {
    root: null,
    toolbar: null,
    tabs: {},
    tabLabels: {},
    tabCounts: {},
    searchLabel: null,
    searchInput: null,
    protocolSelect: null,
    categorySelect: null,
    stateSelect: null,
    sortSelect: null,
    tagFilterBar: null,
    tagFilterLabel: null,
    tagFilterChips: null,
    bulkBar: null,
    selectAllCheckbox: null,
    selectAllLabel: null,
    selectedActionsWrap: null,
    selectedCount: null,
    btnBulkPause: null,
    btnBulkResume: null,
    btnBulkRemove: null,
    btnBulkClear: null,
    btnBulkCategory: null,
    btnBulkTags: null,
    btnBulkDeselect: null,
    btnPauseAll: null,
    btnForcePauseAll: null,
    btnResumeAll: null,
    btnPurge: null,
    truncationNotice: null,
    taskList: null,
    batchModalMount: null,
  };

  function getAllTasksGrouped() {
    const tasksObj = (kakera.state && kakera.state.tasks) || {};
    const active = Array.isArray(tasksObj.active) ? tasksObj.active : [];
    const waiting = Array.isArray(tasksObj.waiting) ? tasksObj.waiting : [];
    const stopped = Array.isArray(tasksObj.stopped) ? tasksObj.stopped : [];
    return { active: active, waiting: waiting, stopped: stopped };
  }

  function hasApiV2() {
    return Boolean(kakera.state && kakera.state.capabilities && kakera.state.capabilities.apiV2);
  }

  function syncApiV2Controls() {
    const enabled = hasApiV2();
    if (dom.stateSelect) {
      dom.stateSelect.classList.toggle("hidden", !enabled);
      dom.stateSelect.disabled = !enabled;
      if (!enabled && uiState.fineStateFilter !== "all") {
        uiState.fineStateFilter = "all";
        dom.stateSelect.value = "all";
      }
    }
    const catsEnabled = hasCategoriesCap();
    if (dom.categorySelect) {
      dom.categorySelect.classList.toggle("hidden", !catsEnabled);
      dom.categorySelect.disabled = !catsEnabled;
      if (!catsEnabled && uiState.categoryFilter !== CAT_FILTER_ALL) {
        uiState.categoryFilter = CAT_FILTER_ALL;
        dom.categorySelect.value = CAT_FILTER_ALL;
      }
    }
    const tagsEnabled = hasTagsCap();
    if (dom.tagFilterBar) {
      dom.tagFilterBar.classList.toggle("hidden", !tagsEnabled);
      if (!tagsEnabled && (uiState.tagFilterUntagged || uiState.selectedTags.size > 0)) {
        uiState.tagFilterUntagged = false;
        uiState.selectedTags.clear();
      }
    }
    if (dom.btnBulkCategory) {
      dom.btnBulkCategory.classList.toggle("hidden", !catsEnabled);
    }
    if (dom.btnBulkTags) {
      dom.btnBulkTags.classList.toggle("hidden", !tagsEnabled);
    }
  }

  function renderTaxonomyFilterControls(allTasks) {
    const tasks = Array.isArray(allTasks) ? allTasks : [];
    const catsEnabled = hasCategoriesCap();
    if (dom.categorySelect && catsEnabled) {
      const catCountsFromTasks = new Map();
      let uncatCount = 0;
      for (const task of tasks) {
        const tax = getTaskTaxonomy(task);
        if (!tax.category) {
          uncatCount++;
        } else {
          catCountsFromTasks.set(tax.category, (catCountsFromTasks.get(tax.category) || 0) + 1);
        }
      }
      const cachedCats = kakera.taxonomy ? kakera.taxonomy.getCategories() : [];
      const seenCats = new Set();
      const entries = [
        { value: CAT_FILTER_ALL, label: t("taxonomy.allCategories", null, "All Categories") },
        {
          value: CAT_FILTER_UNCATEGORIZED,
          label: t("taxonomy.uncategorized", null, "Uncategorized") + " (" + uncatCount + ")",
        },
      ];
      for (const cat of cachedCats) {
        if (!cat || !cat.name) continue;
        const name = String(cat.name);
        seenCats.add(name);
        const cnt = typeof cat.task_count === "number" ? cat.task_count : (catCountsFromTasks.get(name) || 0);
        entries.push({ value: name, label: name + " (" + cnt + ")" });
      }
      for (const [name, cnt] of catCountsFromTasks.entries()) {
        if (!seenCats.has(name)) {
          seenCats.add(name);
          entries.push({ value: name, label: name + " (" + cnt + ")" });
        }
      }
      if (
        uiState.categoryFilter !== CAT_FILTER_ALL &&
        uiState.categoryFilter !== CAT_FILTER_UNCATEGORIZED &&
        !seenCats.has(uiState.categoryFilter)
      ) {
        uiState.categoryFilter = CAT_FILTER_ALL;
      }
      const nextCatSig = entries.map((e) => e.value + "=" + e.label).join("\u0000");
      if (dom.categorySelect.dataset.catSig !== nextCatSig && document.activeElement !== dom.categorySelect) {
        renderSelectOptions(dom.categorySelect, entries, uiState.categoryFilter);
        dom.categorySelect.dataset.catSig = nextCatSig;
      } else {
        dom.categorySelect.value = uiState.categoryFilter;
      }
    }

    const tagsEnabled = hasTagsCap();
    if (dom.tagFilterChips && tagsEnabled) {
      const tagCountsFromTasks = new Map();
      let untaggedCount = 0;
      for (const task of tasks) {
        const tax = getTaskTaxonomy(task);
        if (tax.tags.length === 0) {
          untaggedCount++;
        } else {
          for (const tg of tax.tags) {
            tagCountsFromTasks.set(tg, (tagCountsFromTasks.get(tg) || 0) + 1);
          }
        }
      }
      const cachedTags = kakera.taxonomy ? kakera.taxonomy.getTags() : [];
      const seenTags = new Set();
      const tagEntries = [];
      for (const item of cachedTags) {
        if (!item || !item.name) continue;
        const name = String(item.name);
        seenTags.add(name);
        const cnt = typeof item.task_count === "number" ? item.task_count : (tagCountsFromTasks.get(name) || 0);
        tagEntries.push({ name: name, count: cnt });
      }
      for (const [name, cnt] of tagCountsFromTasks.entries()) {
        if (!seenTags.has(name)) {
          seenTags.add(name);
          tagEntries.push({ name: name, count: cnt });
        }
      }
      for (const selTag of Array.from(uiState.selectedTags)) {
        if (!seenTags.has(selTag)) {
          uiState.selectedTags.delete(selTag);
        }
      }
      tagEntries.sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));

      const frag = document.createDocumentFragment();
      const isAllActive = !uiState.tagFilterUntagged && uiState.selectedTags.size === 0;

      const allBtn = document.createElement("button");
      allBtn.type = "button";
      allBtn.className = "chip chip-btn taxonomy-filter-chip" + (isAllActive ? " chip-active" : "");
      allBtn.setAttribute("data-tag-filter", "all");
      allBtn.setAttribute("aria-pressed", String(isAllActive));
      allBtn.textContent = t("taxonomy.allTags", null, "All Tags");
      allBtn.addEventListener("click", () => {
        uiState.tagFilterUntagged = false;
        uiState.selectedTags.clear();
        renderTasks();
      });
      frag.appendChild(allBtn);

      const untaggedBtn = document.createElement("button");
      untaggedBtn.type = "button";
      untaggedBtn.className = "chip chip-btn taxonomy-filter-chip" + (uiState.tagFilterUntagged ? " chip-active" : "");
      untaggedBtn.setAttribute("data-tag-filter", "untagged");
      untaggedBtn.setAttribute("aria-pressed", String(uiState.tagFilterUntagged));
      const untaggedLabel = document.createElement("span");
      untaggedLabel.textContent = t("taxonomy.untagged", null, "Untagged");
      const untaggedCnt = document.createElement("span");
      untaggedCnt.className = "taxonomy-chip-count";
      untaggedCnt.textContent = String(untaggedCount);
      untaggedBtn.append(untaggedLabel, untaggedCnt);
      untaggedBtn.addEventListener("click", () => {
        uiState.tagFilterUntagged = !uiState.tagFilterUntagged;
        if (uiState.tagFilterUntagged) {
          uiState.selectedTags.clear();
        }
        renderTasks();
      });
      frag.appendChild(untaggedBtn);

      for (const item of tagEntries) {
        const active = uiState.selectedTags.has(item.name);
        const chip = kakera.taxonomy.createTagChip(item.name, {
          active: active,
          count: item.count,
          ariaPressed: active,
          extraClass: "taxonomy-filter-chip",
          onClick: () => toggleTagFilter(item.name),
        });
        chip.setAttribute("data-tag-filter-name", item.name);
        frag.appendChild(chip);
      }

      dom.tagFilterChips.replaceChildren(frag);
    }
  }

  function toggleCategoryFilter(catName) {
    if (!hasCategoriesCap() || !catName) return;
    uiState.categoryFilter = uiState.categoryFilter === catName ? CAT_FILTER_ALL : catName;
    if (dom.categorySelect) {
      dom.categorySelect.value = uiState.categoryFilter;
    }
    renderTasks();
  }

  function toggleTagFilter(tagName) {
    if (!hasTagsCap() || !tagName) return;
    uiState.tagFilterUntagged = false;
    if (uiState.selectedTags.has(tagName)) {
      uiState.selectedTags.delete(tagName);
    } else {
      uiState.selectedTags.add(tagName);
    }
    renderTasks();
  }

  function sortTasks(list) {
    if (uiState.sortBy === TASK_SORT.QUEUE) {
      return list;
    }
    const copy = list.slice();
    copy.sort((a, b) => {
      if (uiState.sortBy === TASK_SORT.NAME) {
        return taskDisplayName(a).localeCompare(taskDisplayName(b), undefined, { sensitivity: "base" });
      }
      if (uiState.sortBy === TASK_SORT.PROGRESS) {
        const pctA = calcProgressPct(String(a.status || ""), parseNum(a.totalLength), parseNum(a.completedLength));
        const pctB = calcProgressPct(String(b.status || ""), parseNum(b.totalLength), parseNum(b.completedLength));
        if (pctB !== pctA) return pctB - pctA;
        return taskDisplayName(a).localeCompare(taskDisplayName(b), undefined, { sensitivity: "base" });
      }
      if (uiState.sortBy === TASK_SORT.SPEED) {
        const spA = parseNum(a.downloadSpeed) + parseNum(a.uploadSpeed);
        const spB = parseNum(b.downloadSpeed) + parseNum(b.uploadSpeed);
        if (spB !== spA) return spB - spA;
        const dlDiff = parseNum(b.downloadSpeed) - parseNum(a.downloadSpeed);
        if (dlDiff !== 0) return dlDiff;
        return taskDisplayName(a).localeCompare(taskDisplayName(b), undefined, { sensitivity: "base" });
      }
      if (uiState.sortBy === TASK_SORT.SIZE) {
        const szA = parseNum(a.totalLength);
        const szB = parseNum(b.totalLength);
        if (szB !== szA) return szB - szA;
        const doneDiff = parseNum(b.completedLength) - parseNum(a.completedLength);
        if (doneDiff !== 0) return doneDiff;
        return taskDisplayName(a).localeCompare(taskDisplayName(b), undefined, { sensitivity: "base" });
      }
      return 0;
    });
    return copy;
  }

  function getFilteredTasks() {
    const { active, waiting, stopped } = getAllTasksGrouped();
    const all = active.concat(waiting, stopped);

    uiState.taskByGid.clear();
    for (const task of all) {
      if (task && task.gid) {
        uiState.taskByGid.set(task.gid, task);
      }
    }

    for (const gid of Array.from(uiState.selectedGids)) {
      if (!uiState.taskByGid.has(gid)) {
        uiState.selectedGids.delete(gid);
      }
    }

    const globalStat = (kakera.state && kakera.state.globalStat) || {};
    const totalActive = Math.max(active.length, parseNum(globalStat.numActive));
    const totalWaiting = Math.max(waiting.length, parseNum(globalStat.numWaiting));
    const totalStopped = Math.max(stopped.length, parseNum(globalStat.numStopped));
    const totalAll = totalActive + totalWaiting + totalStopped;

    if (dom.tabCounts.all) dom.tabCounts.all.textContent = String(totalAll);
    if (dom.tabCounts.active) dom.tabCounts.active.textContent = String(totalActive);
    if (dom.tabCounts.waiting) dom.tabCounts.waiting.textContent = String(totalWaiting);
    if (dom.tabCounts.stopped) dom.tabCounts.stopped.textContent = String(totalStopped);

    const waitingTruncated = totalWaiting > waiting.length;
    const stoppedTruncated = totalStopped > stopped.length;
    const allTruncated = waitingTruncated || stoppedTruncated;

    if (dom.tabs.waiting) {
      if (waitingTruncated) {
        dom.tabs.waiting.title = t("toolbar.loadedOfTotal", { loaded: waiting.length, total: totalWaiting }, "Showing " + waiting.length + " of " + totalWaiting);
      } else {
        dom.tabs.waiting.removeAttribute("title");
      }
    }
    if (dom.tabs.stopped) {
      if (stoppedTruncated) {
        dom.tabs.stopped.title = t("toolbar.loadedOfTotal", { loaded: stopped.length, total: totalStopped }, "Showing " + stopped.length + " of " + totalStopped);
      } else {
        dom.tabs.stopped.removeAttribute("title");
      }
    }
    if (dom.tabs.all) {
      if (allTruncated) {
        dom.tabs.all.title = t("toolbar.loadedOfTotal", { loaded: all.length, total: totalAll }, "Showing " + all.length + " of " + totalAll);
      } else {
        dom.tabs.all.removeAttribute("title");
      }
    }

    if (dom.truncationNotice) {
      let noticeText = "";
      if (uiState.filter === TASK_FILTER.WAITING && waitingTruncated) {
        noticeText = t(
          "task.truncatedWaiting",
          { loaded: waiting.length, total: totalWaiting },
          "Showing first " + waiting.length + " of " + totalWaiting + " waiting tasks."
        );
      } else if (uiState.filter === TASK_FILTER.STOPPED && stoppedTruncated) {
        noticeText = t(
          "task.truncatedStopped",
          { loaded: stopped.length, total: totalStopped },
          "Showing latest " + stopped.length + " of " + totalStopped + " stopped tasks."
        );
      } else if (uiState.filter === TASK_FILTER.ALL && allTruncated) {
        noticeText = t(
          "task.truncatedAll",
          { loaded: all.length, total: totalAll },
          "Showing " + all.length + " of " + totalAll + " tasks (waiting and stopped views load up to 100 each)."
        );
      }
      dom.truncationNotice.textContent = noticeText;
      dom.truncationNotice.classList.toggle("hidden", !noticeText);
    }

    let list = all;
    if (uiState.filter === TASK_FILTER.ACTIVE) list = active;
    else if (uiState.filter === TASK_FILTER.WAITING) list = waiting;
    else if (uiState.filter === TASK_FILTER.STOPPED) list = stopped;

    if (uiState.protocolFilter !== "all") {
      list = list.filter((task) => getTaskProtocol(task) === uiState.protocolFilter);
    }

    if (hasApiV2() && uiState.fineStateFilter !== "all") {
      list = list.filter((task) => getTaskFineState(task) === uiState.fineStateFilter);
    }

    if (hasCategoriesCap() && uiState.categoryFilter !== CAT_FILTER_ALL) {
      if (uiState.categoryFilter === CAT_FILTER_UNCATEGORIZED) {
        list = list.filter((task) => !getTaskTaxonomy(task).category);
      } else {
        list = list.filter((task) => getTaskTaxonomy(task).category === uiState.categoryFilter);
      }
    }

    if (hasTagsCap()) {
      if (uiState.tagFilterUntagged) {
        list = list.filter((task) => getTaskTaxonomy(task).tags.length === 0);
      } else if (uiState.selectedTags.size > 0) {
        const requiredTags = Array.from(uiState.selectedTags);
        list = list.filter((task) => {
          const taskTags = getTaskTaxonomy(task).tags;
          for (const reqTag of requiredTags) {
            if (!taskTags.includes(reqTag)) return false;
          }
          return true;
        });
      }
    }

    const q = uiState.search.trim().toLowerCase();
    if (q) {
      list = list.filter((task) => {
        const rawStatus = String(task.status || "");
        const localizedStatus = formatStatusLabel(rawStatus);
        const fineState = getTaskFineState(task);
        const localizedFineState = formatStateLabel(fineState);
        const proto = getTaskProtocol(task);
        const localizedProto = formatProtocolLabel(proto);
        const tax = getTaskTaxonomy(task);
        const hay = [
          taskDisplayName(task),
          task.gid || "",
          task.dir || "",
          rawStatus,
          localizedStatus,
          fineState,
          localizedFineState,
          proto,
          localizedProto,
          tax.category || "",
          tax.tags.join(" "),
        ].join(" ").toLowerCase();
        return hay.includes(q);
      });
    }

    return sortTasks(list);
  }

  function updateBulkBar() {
    if (!dom.bulkBar) return;

    const visibleGids = uiState.visibleTasks.map((task) => task.gid).filter(Boolean);
    let selectedVisibleCount = 0;
    for (const gid of visibleGids) {
      if (uiState.selectedGids.has(gid)) {
        selectedVisibleCount++;
      }
    }

    if (dom.selectAllCheckbox) {
      const hasVisible = visibleGids.length > 0;
      dom.selectAllCheckbox.disabled = !hasVisible;
      dom.selectAllCheckbox.checked = hasVisible && selectedVisibleCount === visibleGids.length;
      dom.selectAllCheckbox.indeterminate = selectedVisibleCount > 0 && selectedVisibleCount < visibleGids.length;
    }

    const totalSelected = uiState.selectedGids.size;
    if (dom.selectedActionsWrap) {
      dom.selectedActionsWrap.classList.toggle("hidden", totalSelected === 0);
    }
    if (dom.selectedCount) {
      dom.selectedCount.textContent = t(
        "bulk.selectedCount",
        { count: totalSelected },
        totalSelected + " selected"
      );
    }

    if (totalSelected > 0) {
      let canPause = false;
      let canResume = false;
      let canRemove = false;
      let canClear = false;
      for (const gid of uiState.selectedGids) {
        const task = uiState.taskByGid.get(gid);
        if (!task) continue;
        const st = String(task.status || "");
        if (st === "active" || st === "waiting") canPause = true;
        if (st === "paused" || st === "error") canResume = true;
        if (!TERMINAL_STATUSES.has(st)) canRemove = true;
        if (TERMINAL_STATUSES.has(st)) canClear = true;
      }
      if (dom.btnBulkPause) dom.btnBulkPause.disabled = !canPause;
      if (dom.btnBulkResume) dom.btnBulkResume.disabled = !canResume;
      if (dom.btnBulkRemove) dom.btnBulkRemove.disabled = !canRemove && !canClear;
      if (dom.btnBulkClear) {
        dom.btnBulkClear.classList.toggle("hidden", !canClear);
        dom.btnBulkClear.disabled = !canClear;
      }
      if (dom.btnBulkCategory) {
        dom.btnBulkCategory.disabled = !hasCategoriesCap();
      }
      if (dom.btnBulkTags) {
        dom.btnBulkTags.disabled = !hasTagsCap();
      }
    }
  }

  function closeBatchModal() {
    if (!uiState.batchModal) return;
    const current = uiState.batchModal;
    uiState.batchModal = null;
    if (current.onKeyDown) {
      document.removeEventListener("keydown", current.onKeyDown);
    }
    if (typeof current.releaseTrap === "function") {
      current.releaseTrap({ restoreFocus: false });
    }
    if (dom.batchModalMount) {
      dom.batchModalMount.replaceChildren();
    }
    if (current.prevFocus && current.prevFocus.isConnected && typeof current.prevFocus.focus === "function") {
      try {
        current.prevFocus.focus();
      } catch (_) {
      }
    }
  }

  function openBatchCategoryModal() {
    if (!hasCategoriesCap() || !dom.batchModalMount || uiState.selectedGids.size === 0) return;
    closeBatchModal();

    const targetGids = Array.from(uiState.selectedGids);
    const categories = kakera.taxonomy ? kakera.taxonomy.getCategories() : [];
    const prevFocus = document.activeElement;

    const backdrop = document.createElement("div");
    backdrop.className = "modal-backdrop";
    backdrop.addEventListener("click", (evt) => {
      if (evt.target === backdrop) closeBatchModal();
    });

    const dialog = document.createElement("div");
    dialog.className = "modal-dialog taxonomy-batch-dialog";
    dialog.setAttribute("role", "dialog");
    dialog.setAttribute("aria-modal", "true");
    dialog.setAttribute("aria-labelledby", "batch-cat-modal-title");

    const header = document.createElement("div");
    header.className = "modal-header";
    const titleEl = document.createElement("h3");
    titleEl.id = "batch-cat-modal-title";
    titleEl.className = "modal-title";
    titleEl.textContent = t("bulk.setCategoryTitle", null, "Set Category for Selected Tasks");
    const closeBtn = document.createElement("button");
    closeBtn.type = "button";
    closeBtn.className = "btn btn-ghost btn-sm";
    closeBtn.textContent = t("common.close", null, "Close");
    closeBtn.addEventListener("click", closeBatchModal);
    header.append(titleEl, closeBtn);

    const body = document.createElement("div");
    body.className = "modal-body taxonomy-modal-body";

    const descEl = document.createElement("p");
    descEl.className = "taxonomy-modal-desc";
    descEl.textContent = t(
      "bulk.setCategoryDesc",
      { count: targetGids.length },
      "Apply category to " + targetGids.length + " selected task(s)."
    );

    const field = document.createElement("div");
    field.className = "field";
    const label = document.createElement("label");
    label.setAttribute("for", "batch-cat-select");
    label.textContent = t("bulk.categorySelectLabel", null, "Category");

    const select = document.createElement("select");
    select.id = "batch-cat-select";
    select.className = "select-control";
    const clearOpt = document.createElement("option");
    clearOpt.value = "";
    clearOpt.textContent = t("bulk.clearCategoryOption", null, "Clear category (Uncategorized)");
    select.appendChild(clearOpt);
    for (const cat of categories) {
      if (!cat || !cat.name) continue;
      const opt = document.createElement("option");
      opt.value = String(cat.name);
      opt.textContent = String(cat.name);
      select.appendChild(opt);
    }

    const previewEl = document.createElement("div");
    previewEl.className = "add-category-preview hidden";
    const updatePreview = () => {
      const val = select.value;
      if (!val || !kakera.taxonomy) {
        previewEl.textContent = "";
        previewEl.classList.add("hidden");
        return;
      }
      const catObj = kakera.taxonomy.getCategory(val);
      const parts = kakera.taxonomy.formatCategorySummary(catObj);
      previewEl.textContent = parts.length > 0
        ? parts.join("  •  ")
        : t("taxonomy.inheritsDefaults", null, "Inherits global defaults");
      previewEl.classList.remove("hidden");
    };
    select.addEventListener("change", updatePreview);

    field.append(label, select, previewEl);
    body.append(descEl, field);

    const footer = document.createElement("div");
    footer.className = "modal-footer";
    const cancelBtn = document.createElement("button");
    cancelBtn.type = "button";
    cancelBtn.className = "btn btn-secondary";
    cancelBtn.textContent = t("confirm.cancel", null, "Cancel");
    cancelBtn.addEventListener("click", closeBatchModal);

    const applyBtn = document.createElement("button");
    applyBtn.type = "button";
    applyBtn.className = "btn btn-primary";
    applyBtn.textContent = t("bulk.applyCategory", null, "Apply Category");

    let submitting = false;
    applyBtn.addEventListener("click", async () => {
      if (submitting) return;
      submitting = true;
      applyBtn.disabled = true;
      cancelBtn.disabled = true;
      const chosen = select.value;
      let okCount = 0;
      let failCount = 0;
      let firstErr = null;
      for (const gid of targetGids) {
        try {
          await kakera.taxonomy.setTaskCategory(gid, chosen, { refresh: false });
          okCount++;
        } catch (err) {
          failCount++;
          if (!firstErr) firstErr = err;
        }
      }
      closeBatchModal();
      await kakera.taxonomy.refresh({ force: true }).catch(() => {});
      if (failCount === 0) {
        kakera.clearError();
        showToast("bulk.taxonomySuccess", { count: okCount }, "success", "Updated " + okCount + " task(s).");
      } else if (okCount > 0) {
        showError(
          "bulk.batchPartial",
          { succeeded: okCount, failed: failCount },
          firstErr,
          "Completed " + okCount + ", " + failCount + " failed: " + formatErrorDetail(firstErr)
        );
      } else {
        showError(
          "bulk.batchFailed",
          { count: failCount },
          firstErr,
          "Batch action failed for " + failCount + " task(s): " + formatErrorDetail(firstErr)
        );
      }
      await kakera.refreshAll();
    });

    footer.append(cancelBtn, applyBtn);
    dialog.append(header, body, footer);
    backdrop.appendChild(dialog);
    dom.batchModalMount.replaceChildren(backdrop);

    const onKeyDown = (evt) => {
      if (evt.key === "Escape") {
        evt.preventDefault();
        closeBatchModal();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    const releaseTrap = typeof kakera.trapFocus === "function" ? kakera.trapFocus(dialog) : null;
    uiState.batchModal = createBatchModalState("category", releaseTrap, onKeyDown, prevFocus);
    select.focus();
  }

  function openBatchTagsModal() {
    if (!hasTagsCap() || !dom.batchModalMount || uiState.selectedGids.size === 0) return;
    closeBatchModal();

    const targetGids = Array.from(uiState.selectedGids);
    const existingTags = kakera.taxonomy ? kakera.taxonomy.getTags() : [];
    const prevFocus = document.activeElement;

    const backdrop = document.createElement("div");
    backdrop.className = "modal-backdrop";
    backdrop.addEventListener("click", (evt) => {
      if (evt.target === backdrop) closeBatchModal();
    });

    const dialog = document.createElement("div");
    dialog.className = "modal-dialog taxonomy-batch-dialog";
    dialog.setAttribute("role", "dialog");
    dialog.setAttribute("aria-modal", "true");
    dialog.setAttribute("aria-labelledby", "batch-tags-modal-title");

    const header = document.createElement("div");
    header.className = "modal-header";
    const titleEl = document.createElement("h3");
    titleEl.id = "batch-tags-modal-title";
    titleEl.className = "modal-title";
    titleEl.textContent = t("bulk.editTagsTitle", null, "Edit Tags for Selected Tasks");
    const closeBtn = document.createElement("button");
    closeBtn.type = "button";
    closeBtn.className = "btn btn-ghost btn-sm";
    closeBtn.textContent = t("common.close", null, "Close");
    closeBtn.addEventListener("click", closeBatchModal);
    header.append(titleEl, closeBtn);

    const body = document.createElement("div");
    body.className = "modal-body taxonomy-modal-body";

    const descEl = document.createElement("p");
    descEl.className = "taxonomy-modal-desc";
    descEl.textContent = t(
      "bulk.editTagsDesc",
      { count: targetGids.length },
      "Modify tags on " + targetGids.length + " selected task(s)."
    );

    const modeField = document.createElement("div");
    modeField.className = "field";
    const modeLabel = document.createElement("label");
    modeLabel.setAttribute("for", "batch-tags-mode");
    modeLabel.textContent = t("bulk.tagsModeLabel", null, "Action");
    const modeSelect = document.createElement("select");
    modeSelect.id = "batch-tags-mode";
    modeSelect.className = "select-control";
    for (const entry of [
      { value: "add", label: t("bulk.tagsModeAdd", null, "Add tags") },
      { value: "remove", label: t("bulk.tagsModeRemove", null, "Remove tags") },
      { value: "replace", label: t("bulk.tagsModeReplace", null, "Replace all tags") },
    ]) {
      const opt = document.createElement("option");
      opt.value = entry.value;
      opt.textContent = entry.label;
      modeSelect.appendChild(opt);
    }
    modeField.append(modeLabel, modeSelect);

    const inputField = document.createElement("div");
    inputField.className = "field";
    const inputLabel = document.createElement("label");
    inputLabel.setAttribute("for", "batch-tags-input");
    inputLabel.textContent = t("bulk.tagsInputLabel", null, "Tags (comma-separated)");
    const tagsInput = document.createElement("input");
    tagsInput.id = "batch-tags-input";
    tagsInput.type = "text";
    tagsInput.placeholder = t("bulk.tagsInputPlaceholder", null, "e.g. 4k, pt, hdr");

    const replaceHint = document.createElement("div");
    replaceHint.className = "field-hint hidden";
    replaceHint.textContent = t("bulk.tagsReplaceHint", null, "Leave empty in Replace mode to clear all tags.");

    const errEl = document.createElement("div");
    errEl.className = "field-error hidden";
    errEl.setAttribute("role", "alert");

    inputField.append(inputLabel, tagsInput, replaceHint, errEl);

    const quickPickWrap = document.createElement("div");
    quickPickWrap.className = "taxonomy-quickpick";
    const chipButtons = new Map();

    const parseInputList = () =>
      tagsInput.value
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);

    const syncChipStates = () => {
      const activeSet = new Set(parseInputList());
      for (const [name, btn] of chipButtons.entries()) {
        const isActive = activeSet.has(name);
        btn.classList.toggle("chip-active", isActive);
        btn.setAttribute("aria-pressed", String(isActive));
      }
    };

    if (existingTags.length > 0) {
      const qpLabel = document.createElement("span");
      qpLabel.className = "field-hint";
      qpLabel.textContent = t("addPanel.tagsQuickPick", null, "Quick pick:");
      quickPickWrap.appendChild(qpLabel);

      const chipRow = document.createElement("div");
      chipRow.className = "chip-group";
      for (const item of existingTags) {
        if (!item || !item.name) continue;
        const name = String(item.name);
        const chip = kakera.taxonomy.createTagChip(name, {
          count: typeof item.task_count === "number" ? item.task_count : undefined,
          ariaPressed: false,
          onClick: () => {
            const list = parseInputList();
            const idx = list.indexOf(name);
            if (idx >= 0) {
              list.splice(idx, 1);
            } else {
              list.push(name);
            }
            tagsInput.value = list.join(", ");
            errEl.textContent = "";
            errEl.classList.add("hidden");
            syncChipStates();
          },
        });
        chipButtons.set(name, chip);
        chipRow.appendChild(chip);
      }
      quickPickWrap.appendChild(chipRow);
    }

    modeSelect.addEventListener("change", () => {
      replaceHint.classList.toggle("hidden", modeSelect.value !== "replace");
      errEl.textContent = "";
      errEl.classList.add("hidden");
    });
    tagsInput.addEventListener("input", () => {
      errEl.textContent = "";
      errEl.classList.add("hidden");
      syncChipStates();
    });

    body.append(descEl, modeField, inputField);
    if (existingTags.length > 0) {
      body.appendChild(quickPickWrap);
    }

    const footer = document.createElement("div");
    footer.className = "modal-footer";
    const cancelBtn = document.createElement("button");
    cancelBtn.type = "button";
    cancelBtn.className = "btn btn-secondary";
    cancelBtn.textContent = t("confirm.cancel", null, "Cancel");
    cancelBtn.addEventListener("click", closeBatchModal);

    const applyBtn = document.createElement("button");
    applyBtn.type = "button";
    applyBtn.className = "btn btn-primary";
    applyBtn.textContent = t("bulk.applyTags", null, "Apply Tags");

    let submitting = false;
    const submitBatchTags = async () => {
      if (submitting) return;
      const mode = modeSelect.value || "add";
      const parsed = kakera.taxonomy.parseTagInput(tagsInput.value);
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

      submitting = true;
      applyBtn.disabled = true;
      cancelBtn.disabled = true;
      let okCount = 0;
      let failCount = 0;
      let firstErr = null;
      for (const gid of targetGids) {
        try {
          if (mode === "add") {
            await kakera.taxonomy.addTaskTags(gid, parsed.tags, { refresh: false });
          } else if (mode === "remove") {
            await kakera.taxonomy.removeTaskTags(gid, parsed.tags, { refresh: false });
          } else {
            await kakera.taxonomy.setTaskTags(gid, parsed.tags, { refresh: false });
          }
          okCount++;
        } catch (err) {
          failCount++;
          if (!firstErr) firstErr = err;
        }
      }
      closeBatchModal();
      await kakera.taxonomy.refresh({ force: true }).catch(() => {});
      if (failCount === 0) {
        kakera.clearError();
        showToast("bulk.taxonomySuccess", { count: okCount }, "success", "Updated " + okCount + " task(s).");
      } else if (okCount > 0) {
        showError(
          "bulk.batchPartial",
          { succeeded: okCount, failed: failCount },
          firstErr,
          "Completed " + okCount + ", " + failCount + " failed: " + formatErrorDetail(firstErr)
        );
      } else {
        showError(
          "bulk.batchFailed",
          { count: failCount },
          firstErr,
          "Batch action failed for " + failCount + " task(s): " + formatErrorDetail(firstErr)
        );
      }
      await kakera.refreshAll();
    };

    applyBtn.addEventListener("click", submitBatchTags);
    tagsInput.addEventListener("keydown", (evt) => {
      if (evt.key === "Enter") {
        evt.preventDefault();
        submitBatchTags();
      }
    });

    footer.append(cancelBtn, applyBtn);
    dialog.append(header, body, footer);
    backdrop.appendChild(dialog);
    dom.batchModalMount.replaceChildren(backdrop);

    const onKeyDown = (evt) => {
      if (evt.key === "Escape") {
        evt.preventDefault();
        closeBatchModal();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    const releaseTrap = typeof kakera.trapFocus === "function" ? kakera.trapFocus(dialog) : null;
    uiState.batchModal = createBatchModalState("tags", releaseTrap, onKeyDown, prevFocus);
    tagsInput.focus();
  }

  function normalizeMulticallFault(entry) {
    if (entry && entry.error) {
      const inner = entry.error;
      if (inner.i18nKey) {
        return inner;
      }
      if (inner.message) {
        const hasCode = inner.code !== undefined && inner.code !== null;
        const msgStr = String(inner.message);
        const fullMsg = hasCode && !msgStr.includes("[" + inner.code + "]")
          ? msgStr + " [" + inner.code + "]"
          : msgStr;
        const err = new Error(fullMsg);
        if (hasCode) err.code = inner.code;
        return err;
      }
      if (inner.code !== undefined && inner.code !== null) {
        return makeLocalizedError("error.rpcGenericWithCode", { code: inner.code }, "RPC error [" + inner.code + "]");
      }
      return makeLocalizedError("error.rpcGeneric", null, "RPC error");
    }
    if (entry && entry.message) {
      const hasCode = entry.code !== undefined && entry.code !== null;
      const msgStr = String(entry.message);
      const fullMsg = hasCode && !msgStr.includes("[" + entry.code + "]")
        ? msgStr + " [" + entry.code + "]"
        : msgStr;
      const err = new Error(fullMsg);
      if (hasCode) err.code = entry.code;
      return err;
    }
    if (entry && entry.code !== undefined && entry.code !== null) {
      return makeLocalizedError("error.rpcGenericWithCode", { code: entry.code }, "RPC error [" + entry.code + "]");
    }
    return makeLocalizedError("error.rpcGeneric", null, "RPC error");
  }

  function summarizeMulticallResults(results) {
    let okCount = 0;
    let failCount = 0;
    let firstErr = null;
    const items = Array.isArray(results) ? results : [];
    for (const entry of items) {
      if (entry && typeof entry === "object" && !Array.isArray(entry)) {
        if (entry.ok === false || entry.code !== undefined || entry.message !== undefined || entry.error) {
          failCount++;
          if (!firstErr) {
            firstErr = normalizeMulticallFault(entry);
          }
          continue;
        }
      }
      okCount++;
    }
    return { okCount: okCount, failCount: failCount, firstErr: firstErr };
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

  async function deleteTasksViaApiV2(entries) {
    let okCount = 0;
    let failCount = 0;
    let firstErr = null;
    const succeededGids = [];
    const warnings = [];
    for (const entry of entries) {
      const query = entry.purge ? "?purge=true&delete_files=true" : "?delete_files=true";
      try {
        const resp = await kakera.apiFetch(
          "/api/v2/tasks/" + encodeURIComponent(entry.gid) + query,
          { method: "DELETE" }
        );
        okCount++;
        succeededGids.push(entry.gid);
        if (resp && Array.isArray(resp.warnings)) {
          for (const w of resp.warnings) {
            if (w) warnings.push(String(w));
          }
        }
      } catch (err) {
        failCount++;
        if (!firstErr) firstErr = err;
      }
    }
    return { okCount, failCount, firstErr, succeededGids, warnings };
  }

  async function fetchAllStoppedGids() {
    const seen = new Set();
    for (const st of ["completed", "error", "removed"]) {
      let offset = 0;
      const limit = 500;
      while (true) {
        const resp = await kakera.apiFetch(
          "/api/v2/tasks?state=" + encodeURIComponent(st) + "&offset=" + offset + "&limit=" + limit,
          { cache: "no-cache" }
        );
        const items = resp && Array.isArray(resp.items) ? resp.items : [];
        for (const item of items) {
          if (item && item.gid) seen.add(String(item.gid));
        }
        const total = resp && typeof resp.total === "number" ? resp.total : items.length;
        offset += items.length;
        if (items.length === 0 || offset >= total) break;
      }
    }
    return Array.from(seen);
  }

  function toastDeleteWarnings(warnings) {
    if (!warnings || warnings.length === 0) return;
    const joined = warnings.join("; ");
    showToast(
      "toast.deleteFilesWarnings",
      { warnings: joined },
      "warn",
      "Removed with warnings: " + joined
    );
  }

  async function executeBatchAction(kind) {
    const calls = [];
    const affectedEntries = [];
    const affectedGids = [];
    for (const gid of uiState.selectedGids) {
      const task = uiState.taskByGid.get(gid);
      if (!task) continue;
      const st = String(task.status || "");
      if (kind === "pause" && (st === "active" || st === "waiting")) {
        calls.push({ methodName: "aria2.pause", params: [gid] });
        affectedGids.push(gid);
      } else if (kind === "resume" && (st === "paused" || st === "error")) {
        calls.push({ methodName: "aria2.unpause", params: [gid] });
        affectedGids.push(gid);
      } else if (kind === "clear" && TERMINAL_STATUSES.has(st)) {
        calls.push({ methodName: "aria2.removeDownloadResult", params: [gid] });
        affectedEntries.push({ gid: gid, purge: true });
        affectedGids.push(gid);
      } else if (kind === "remove") {
        const isTerminal = TERMINAL_STATUSES.has(st);
        if (isTerminal) {
          calls.push({ methodName: "aria2.removeDownloadResult", params: [gid] });
        } else {
          calls.push({ methodName: "aria2.remove", params: [gid] });
        }
        affectedEntries.push({ gid: gid, purge: isTerminal });
        affectedGids.push(gid);
      }
    }

    if (calls.length === 0) {
      showToast("bulk.batchNoEligible", null, "info", "None of the selected tasks support this action.");
      return;
    }

    let deleteFiles = false;
    const checkboxOpt = deleteFilesCheckboxOpt();
    if (kind === "remove" && typeof kakera.confirm === "function") {
      const opts = {
        titleKey: "bulk.confirmRemoveSelectedTitle",
        messageKey: "bulk.confirmRemoveSelectedMessage",
        messageParams: { count: calls.length },
        confirmKey: "bulk.removeSelected",
        danger: true,
      };
      if (checkboxOpt) opts.checkbox = checkboxOpt;
      const res = unwrapConfirmResult(await kakera.confirm(opts), Boolean(checkboxOpt));
      if (!res.confirmed) return;
      deleteFiles = res.checked;
    } else if (kind === "clear" && typeof kakera.confirm === "function") {
      const opts = {
        titleKey: "bulk.confirmClearSelectedTitle",
        titleFallback: "Clear Selected Records?",
        messageKey: "bulk.confirmClearSelectedMessage",
        messageParams: { count: calls.length },
        messageFallback: "Permanently delete " + calls.length + " selected stopped download record(s)?",
        confirmKey: "bulk.clearSelected",
        confirmFallback: "Clear",
        danger: true,
      };
      if (checkboxOpt) opts.checkbox = checkboxOpt;
      const res = unwrapConfirmResult(await kakera.confirm(opts), Boolean(checkboxOpt));
      if (!res.confirmed) return;
      deleteFiles = res.checked;
    }

    try {
      if (deleteFiles && (kind === "remove" || kind === "clear")) {
        const summary = await deleteTasksViaApiV2(affectedEntries);
        for (const gid of summary.succeededGids) {
          uiState.selectedGids.delete(gid);
        }
        if (summary.failCount === 0) {
          kakera.clearError();
          if (summary.warnings.length > 0) {
            toastDeleteWarnings(summary.warnings);
          } else {
            showToast(
              "bulk.batchSuccess",
              { count: summary.okCount },
              "success",
              "Applied action to " + summary.okCount + " task(s)."
            );
          }
        } else if (summary.okCount > 0) {
          const errDetail = formatErrorDetail(summary.firstErr);
          showError(
            "bulk.batchPartial",
            { succeeded: summary.okCount, failed: summary.failCount },
            summary.firstErr,
            "Completed " + summary.okCount + " task(s), " + summary.failCount + " failed: " + errDetail
          );
          toastDeleteWarnings(summary.warnings);
        } else {
          const errDetail = formatErrorDetail(summary.firstErr);
          showError(
            "bulk.batchFailed",
            { count: summary.failCount },
            summary.firstErr,
            "Batch action failed for " + summary.failCount + " task(s): " + errDetail
          );
        }
        await kakera.refreshAll();
        return;
      }
      let results;
      if (typeof kakera.rpcMulticall === "function") {
        results = await kakera.rpcMulticall(calls);
      } else {
        results = [];
        for (const call of calls) {
          try {
            const res = await kakera.rpcCall(call.methodName, call.params);
            results.push([res]);
          } catch (err) {
            results.push({ ok: false, error: err });
          }
        }
      }

      const summary = summarizeMulticallResults(results);
      if (summary.failCount === 0) {
        kakera.clearError();
        if (kind === "remove" || kind === "clear") {
          for (const gid of affectedGids) {
            uiState.selectedGids.delete(gid);
          }
        }
        showToast(
          "bulk.batchSuccess",
          { count: summary.okCount },
          "success",
          "Applied action to " + summary.okCount + " task(s)."
        );
      } else if (summary.okCount > 0) {
        const errDetail = formatErrorDetail(summary.firstErr);
        showError(
          "bulk.batchPartial",
          { succeeded: summary.okCount, failed: summary.failCount },
          summary.firstErr,
          "Completed " + summary.okCount + " task(s), " + summary.failCount + " failed: " + errDetail
        );
      } else {
        const errDetail = formatErrorDetail(summary.firstErr);
        showError(
          "bulk.batchFailed",
          { count: summary.failCount },
          summary.firstErr,
          "Batch action failed for " + summary.failCount + " task(s): " + errDetail
        );
      }
      await kakera.refreshAll();
    } catch (err) {
      showError("error.actionFailed", { method: "system.multicall" }, err, "system.multicall failed: " + formatErrorDetail(err));
    }
  }

  async function runGlobalBulkRpc(method, toastKey, toastFallback, needConfirm) {
    if (needConfirm && typeof kakera.confirm === "function") {
      const confirmed = await kakera.confirm({
        titleKey: "bulk.confirmForcePauseAllTitle",
        messageKey: "bulk.confirmForcePauseAllMessage",
        confirmKey: "bulk.forcePauseAll",
        danger: true,
      });
      if (!confirmed) return;
    }
    try {
      await kakera.rpcCall(method, []);
      kakera.clearError();
      showToast(toastKey, null, "success", toastFallback);
      await kakera.refreshAll();
    } catch (err) {
      showError("error.actionFailed", { method: method }, err, method + " failed: " + formatErrorDetail(err));
    }
  }

  async function handlePurgeStopped() {
    let deleteFiles = false;
    const checkboxOpt = deleteFilesCheckboxOpt();
    if (typeof kakera.confirm === "function") {
      const opts = {
        titleKey: "bulk.confirmPurgeStoppedTitle",
        titleFallback: "Purge All Stopped Records?",
        messageKey: "bulk.confirmPurgeStoppedMessage",
        messageFallback: "Permanently delete all completed, errored, and removed download records from storage?",
        confirmKey: "toolbar.purgeStopped",
        confirmFallback: "Purge Stopped",
        danger: true,
      };
      if (checkboxOpt) opts.checkbox = checkboxOpt;
      const res = unwrapConfirmResult(await kakera.confirm(opts), Boolean(checkboxOpt));
      if (!res.confirmed) return;
      deleteFiles = res.checked;
    }
    try {
      if (deleteFiles) {
        const gids = await fetchAllStoppedGids();
        if (gids.length === 0) {
          kakera.clearError();
          showToast("bulk.purgeSuccess", null, "success", "Purged stopped download records.");
          await kakera.refreshAll();
          return;
        }
        const summary = await deleteTasksViaApiV2(gids.map((gid) => ({ gid: gid, purge: true })));
        for (const gid of summary.succeededGids) {
          uiState.selectedGids.delete(gid);
        }
        if (summary.failCount === 0) {
          kakera.clearError();
          if (summary.warnings.length > 0) {
            toastDeleteWarnings(summary.warnings);
          } else {
            showToast("bulk.purgeSuccess", null, "success", "Purged stopped download records.");
          }
        } else if (summary.okCount > 0) {
          showError(
            "bulk.batchPartial",
            { succeeded: summary.okCount, failed: summary.failCount },
            summary.firstErr,
            "Completed " + summary.okCount + " task(s), " + summary.failCount + " failed: " + formatErrorDetail(summary.firstErr)
          );
          toastDeleteWarnings(summary.warnings);
        } else {
          showError("error.purgeFailed", null, summary.firstErr, "Purge failed: " + formatErrorDetail(summary.firstErr));
        }
        await kakera.refreshAll();
        return;
      }
      await kakera.rpcCall("aria2.purgeDownloadResult", []);
      kakera.clearError();
      showToast("bulk.purgeSuccess", null, "success", "Purged stopped download records.");
      await kakera.refreshAll();
    } catch (err) {
      showError("error.purgeFailed", null, err, "Purge failed: " + formatErrorDetail(err));
    }
  }

  async function handleChangePosition(gid, pos, how) {
    try {
      const newPos = await kakera.rpcCall("aria2.changePosition", [gid, pos, how]);
      kakera.clearError();
      if (typeof newPos === "number" && Number.isFinite(newPos)) {
        showToast(
          "task.queue.moved",
          { position: newPos },
          "info",
          "Moved task to queue position " + newPos + "."
        );
      }
      await kakera.refreshAll();
    } catch (err) {
      showError("error.actionFailed", { method: "aria2.changePosition" }, err, "aria2.changePosition failed: " + formatErrorDetail(err));
    }
  }

  async function handleRecheckTask(gid) {
    if (!hasApiV2() || !gid) return;
    try {
      await kakera.apiFetch("/api/v2/tasks/" + encodeURIComponent(gid) + "/recheck", { method: "POST" });
      showToast("toast.recheckStarted", null, "ok", "Integrity recheck started.");
      if (typeof kakera.refreshAll === "function") {
        await kakera.refreshAll();
      }
    } catch (err) {
      showError("toast.recheckFailed", null, err, "Failed to start recheck: " + formatErrorDetail(err));
    }
  }

  // 触发活跃 HLS 直播录制任务的优雅收尾交付。
  async function handleFinishRecordingTask(gid) {
    if (!hasApiV2() || !gid) return;
    try {
      await kakera.apiFetch("/api/v2/tasks/" + encodeURIComponent(gid) + "/finish", { method: "POST" });
      showToast("toast.finishRecordingStarted", null, "ok", "Finishing live recording and saving file...");
      if (typeof kakera.refreshAll === "function") {
        await kakera.refreshAll();
      }
    } catch (err) {
      if (err && (err.status === 409 || err.code === "illegal_state")) {
        showError("toast.finishRecordingNotLive", null, null, "This task is not an active live recording.");
        return;
      }
      showError("toast.finishRecordingFailed", null, err, "Failed to finish recording: " + formatErrorDetail(err));
    }
  }

  function createActionButton(label, cls, actionKey, onClick) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-sm " + cls;
    btn.textContent = label;
    btn.setAttribute("data-action", actionKey);
    btn.addEventListener("click", onClick);
    return btn;
  }

  function createQueueButton(symbol, label, actionKey, disabled, onClick) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-sm btn-ghost queue-btn";
    btn.textContent = symbol;
    btn.title = label;
    btn.setAttribute("aria-label", label);
    btn.setAttribute("data-action", actionKey);
    btn.disabled = disabled;
    btn.addEventListener("click", onClick);
    return btn;
  }

  function openTaskDetail(gid) {
    if (!gid || !kakera.bus || typeof kakera.bus.emit !== "function") return;
    kakera.bus.emit("detail:open", { gid: gid });
  }

  function buildTaskCard(task, waitingIndexByGid, waitingCount) {
    const gid = String(task.gid || "");
    const status = String(task.status || "unknown");
    const total = parseNum(task.totalLength);
    const completed = parseNum(task.completedLength);
    const dlSpeed = parseNum(task.downloadSpeed);
    const ulSpeed = parseNum(task.uploadSpeed);
    const conns = parseNum(task.connections);
    const pct = calcProgressPct(status, total, completed);
    const displayName = taskDisplayName(task);
    const proto = getTaskProtocol(task);
    const extraFineState = getExtraFineState(task);
    const isSelected = uiState.selectedGids.has(gid);

    const card = document.createElement("article");
    card.className = "task-card" + (isSelected ? " task-card-selected" : "");
    card.setAttribute("data-gid", gid);

    const head = document.createElement("div");
    head.className = "task-head";

    const checkWrap = document.createElement("label");
    checkWrap.className = "task-check-wrap";
    const checkbox = document.createElement("input");
    checkbox.type = "checkbox";
    checkbox.className = "task-checkbox";
    checkbox.checked = isSelected;
    checkbox.setAttribute("data-gid", gid);
    checkbox.setAttribute("data-focus-role", "checkbox");
    checkbox.setAttribute("aria-label", t("task.selectTask", { name: displayName }, "Select " + displayName));
    checkbox.addEventListener("change", () => {
      if (checkbox.checked) {
        uiState.selectedGids.add(gid);
      } else {
        uiState.selectedGids.delete(gid);
      }
      card.classList.toggle("task-card-selected", checkbox.checked);
      updateBulkBar();
    });
    checkWrap.appendChild(checkbox);

    const titleWrap = document.createElement("div");
    titleWrap.className = "task-title-wrap";

    const titleRow = document.createElement("div");
    titleRow.className = "task-title-row";

    const nameBtn = document.createElement("button");
    nameBtn.type = "button";
    nameBtn.className = "task-name task-name-btn";
    nameBtn.textContent = displayName;
    nameBtn.setAttribute("data-focus-role", "title");
    nameBtn.setAttribute("aria-label", t("task.openDetails", { name: displayName }, "View details for " + displayName));
    nameBtn.addEventListener("click", () => openTaskDetail(gid));
    titleRow.appendChild(nameBtn);

    const chipsWrap = document.createElement("span");
    chipsWrap.className = "task-chips";

    const protoChip = document.createElement("span");
    protoChip.className = "chip task-proto-chip task-proto-" + proto;
    protoChip.textContent = formatProtocolLabel(proto);
    chipsWrap.appendChild(protoChip);

    if (extraFineState) {
      const stateChip = document.createElement("span");
      stateChip.className = "chip task-state-chip task-state-" + extraFineState;
      stateChip.textContent = formatStateLabel(extraFineState);
      chipsWrap.appendChild(stateChip);
    }

    const tax = getTaskTaxonomy(task);
    if (tax.category && kakera.taxonomy) {
      chipsWrap.appendChild(
        kakera.taxonomy.createCategoryBadge(tax.category, {
          active: uiState.categoryFilter === tax.category,
          title: t("taxonomy.clickFilterCategory", { name: tax.category }, 'Filter by category "' + tax.category + '"'),
          onClick: () => toggleCategoryFilter(tax.category),
        })
      );
    }
    if (tax.tags.length > 0 && kakera.taxonomy) {
      for (const tg of tax.tags) {
        chipsWrap.appendChild(
          kakera.taxonomy.createTagChip(tg, {
            active: uiState.selectedTags.has(tg),
            title: t("taxonomy.clickFilterTag", { name: tg }, 'Filter by tag "' + tg + '"'),
            onClick: () => toggleTagFilter(tg),
          })
        );
      }
    }

    titleRow.appendChild(chipsWrap);

    const subEl = document.createElement("div");
    subEl.className = "task-sub";
    const gidLabel = t("task.gid", { gid: gid }, "GID: " + gid);
    subEl.textContent = gidLabel + (task.dir ? "  |  " + task.dir : "");

    titleWrap.append(titleRow, subEl);

    const actions = document.createElement("div");
    actions.className = "task-actions";

    const badge = document.createElement("span");
    badge.className = statusBadgeClass(status);
    badge.textContent = formatStatusLabel(status);
    actions.appendChild(badge);

    if (status === "waiting" || status === "paused") {
      const qIdx = waitingIndexByGid.has(gid) ? waitingIndexByGid.get(gid) : -1;
      const atTop = waitingCount <= 1 || qIdx === 0;
      const atBottom = waitingCount <= 1 || (qIdx >= 0 && qIdx === waitingCount - 1);

      const queueGroup = document.createElement("span");
      queueGroup.className = "queue-controls";
      queueGroup.setAttribute("role", "group");
      queueGroup.setAttribute("aria-label", t("task.queue.groupLabel", null, "Queue position controls"));

      queueGroup.append(
        createQueueButton("⤒", t("task.queue.top", null, "Move to top"), "queue-top", atTop, () => handleChangePosition(gid, 0, "POS_SET")),
        createQueueButton("↑", t("task.queue.up", null, "Move up"), "queue-up", atTop, () => handleChangePosition(gid, -1, "POS_CUR")),
        createQueueButton("↓", t("task.queue.down", null, "Move down"), "queue-down", atBottom, () => handleChangePosition(gid, 1, "POS_CUR")),
        createQueueButton("⤓", t("task.queue.bottom", null, "Move to bottom"), "queue-bottom", atBottom, () => handleChangePosition(gid, 0, "POS_END"))
      );
      actions.appendChild(queueGroup);
    }

    if (status === "active" || status === "waiting") {
      if (status === "active" && proto === "hls" && hasApiV2() && getTaskFineState(task) !== "finalizing") {
        actions.appendChild(createActionButton(
          t("task.action.finishRecording", null, "Finish Recording"),
          "btn-primary",
          "finish",
          () => handleFinishRecordingTask(gid)
        ));
      }
      actions.appendChild(createActionButton(
        t("task.action.pause", null, "Pause"),
        "btn-secondary",
        "pause",
        () => kakera.runTaskAction("aria2.pause", gid)
      ));
      actions.appendChild(createActionButton(
        t("task.action.forcePause", null, "Force Pause"),
        "btn-secondary",
        "forcePause",
        () => kakera.runTaskAction("aria2.forcePause", gid)
      ));
      actions.appendChild(createActionButton(
        t("task.action.remove", null, "Remove"),
        "btn-danger",
        "remove",
        () => kakera.runTaskAction("aria2.remove", gid)
      ));
    } else if (status === "paused") {
      actions.appendChild(createActionButton(
        t("task.action.resume", null, "Resume"),
        "btn-primary",
        "resume",
        () => kakera.runTaskAction("aria2.unpause", gid)
      ));
      if (hasApiV2() && getTaskFineState(task) !== "verifying") {
        actions.appendChild(createActionButton(
          t("task.action.recheck", null, "Recheck"),
          "btn-secondary",
          "recheck",
          () => handleRecheckTask(gid)
        ));
      }
      actions.appendChild(createActionButton(
        t("task.action.remove", null, "Remove"),
        "btn-danger",
        "remove",
        () => kakera.runTaskAction("aria2.remove", gid)
      ));
    } else {
      if (status === "error") {
        actions.appendChild(createActionButton(
          t("task.action.retry", null, "Retry"),
          "btn-secondary",
          "retry",
          () => kakera.runTaskAction("aria2.unpause", gid)
        ));
      }
      if (hasApiV2() && (status === "complete" || status === "error") && getTaskFineState(task) !== "verifying") {
        actions.appendChild(createActionButton(
          t("task.action.recheck", null, "Recheck"),
          "btn-secondary",
          "recheck",
          () => handleRecheckTask(gid)
        ));
      }
      actions.appendChild(createActionButton(
        t("task.action.clear", null, "Clear"),
        "btn-danger",
        "clear",
        () => kakera.runTaskAction("aria2.removeDownloadResult", gid)
      ));
    }

    actions.appendChild(createActionButton(
      t("task.action.details", null, "Details"),
      "btn-ghost task-btn-details",
      "details",
      () => openTaskDetail(gid)
    ));

    head.append(checkWrap, titleWrap, actions);

    const track = document.createElement("div");
    track.className = "progress-track task-progress-track";
    const fill = document.createElement("div");
    fill.className = "progress-fill task-progress-fill" + (status === "complete" ? " complete" : status === "error" ? " error" : "");
    fill.style.width = pct.toFixed(1) + "%";
    track.appendChild(fill);

    const meta = document.createElement("div");
    meta.className = "task-meta";
    const leftMeta = document.createElement("span");
    leftMeta.textContent = formatLeftMeta(task, status, total, completed, pct);
    const rightMeta = document.createElement("span");
    rightMeta.textContent = formatRightMeta(task, status, total, completed, dlSpeed, ulSpeed, conns);
    meta.append(leftMeta, rightMeta);

    card.append(head, track, meta);

    if (task.errorMessage) {
      const errEl = document.createElement("div");
      errEl.className = "task-error";
      errEl.textContent = task.errorCode
        ? t("task.errorWithCode", { code: task.errorCode, message: task.errorMessage }, "Error (" + task.errorCode + "): " + task.errorMessage)
        : t("task.error", { message: task.errorMessage }, "Error: " + task.errorMessage);
      card.appendChild(errEl);
    }

    uiState.cardRefsByGid.set(gid, createCardRef(card, checkbox, fill, leftMeta, rightMeta, task));

    return card;
  }

  function captureListFocus() {
    if (!dom.taskList) return null;
    const activeEl = document.activeElement;
    if (!activeEl || !dom.taskList.contains(activeEl)) return null;
    const card = activeEl.closest ? activeEl.closest(".task-card") : null;
    if (!card) return null;
    const gid = card.getAttribute("data-gid");
    if (!gid) return null;
    return {
      gid: gid,
      role: activeEl.getAttribute("data-focus-role") || "",
      action: activeEl.getAttribute("data-action") || "",
    };
  }

  function restoreListFocus(focusInfo) {
    if (!focusInfo || !dom.taskList) return;
    const ref = uiState.cardRefsByGid.get(focusInfo.gid);
    if (!ref || !ref.card) return;
    let target = null;
    if (focusInfo.role && /^[a-zA-Z0-9_-]+$/.test(focusInfo.role)) {
      target = ref.card.querySelector('[data-focus-role="' + focusInfo.role + '"]');
    } else if (focusInfo.action && /^[a-zA-Z0-9_-]+$/.test(focusInfo.action)) {
      target = ref.card.querySelector('[data-action="' + focusInfo.action + '"]');
    }
    if (target && !target.disabled && typeof target.focus === "function") {
      target.focus({ preventScroll: true });
    }
  }

  function renderTasks() {
    if (!dom.taskList) return;
    syncApiV2Controls();

    const prevFocus = captureListFocus();
    const { active, waiting, stopped } = getAllTasksGrouped();
    renderTaxonomyFilterControls(active.concat(waiting, stopped));
    const list = getFilteredTasks();
    uiState.visibleTasks = list;
    uiState.cardRefsByGid.clear();

    const globalStat = (kakera.state && kakera.state.globalStat) || {};
    const totalWaiting = Math.max(waiting.length, parseNum(globalStat.numWaiting));
    const waitingIndexByGid = new Map();
    for (let i = 0; i < waiting.length; i++) {
      if (waiting[i] && waiting[i].gid) {
        waitingIndexByGid.set(waiting[i].gid, i);
      }
    }

    dom.taskList.replaceChildren();
    if (list.length === 0) {
      const hasActiveFilter = Boolean(uiState.search.trim())
        || uiState.protocolFilter !== "all"
        || (hasApiV2() && uiState.fineStateFilter !== "all")
        || (hasCategoriesCap() && uiState.categoryFilter !== CAT_FILTER_ALL)
        || (hasTagsCap() && (uiState.tagFilterUntagged || uiState.selectedTags.size > 0));
      const empty = document.createElement("div");
      empty.className = "empty-state";
      empty.textContent = hasActiveFilter
        ? t("task.emptyFiltered", null, "No downloads match your filter.")
        : t("task.empty", null, "No downloads in this view.");
      dom.taskList.appendChild(empty);
      updateBulkBar();
      return;
    }

    const frag = document.createDocumentFragment();
    for (const task of list) {
      frag.appendChild(buildTaskCard(task, waitingIndexByGid, totalWaiting));
    }
    dom.taskList.appendChild(frag);
    updateBulkBar();
    restoreListFocus(prevFocus);
  }

  function handleLiveProgress(payload) {
    if (!payload || !payload.gid || !payload.progress) return;
    const ref = uiState.cardRefsByGid.get(payload.gid);
    if (!ref) return;

    const p = payload.progress;
    const task = ref.task;
    const status = String((task && task.status) || "active");

    const rawTotal = p.total_length !== undefined ? p.total_length : p.totalLength;
    const rawCompleted = p.completed_length !== undefined ? p.completed_length : p.completedLength;
    const rawUploaded = p.uploaded_length !== undefined
      ? p.uploaded_length
      : (p.uploadLength !== undefined ? p.uploadLength : p.uploadedLength);
    const rawDl = p.download_speed !== undefined ? p.download_speed : p.downloadSpeed;
    const rawUl = p.upload_speed !== undefined ? p.upload_speed : p.uploadSpeed;
    const rawConns = p.connections;
    const rawSeeders = p.num_seeders !== undefined ? p.num_seeders : p.numSeeders;

    if (rawTotal !== undefined) task.totalLength = String(rawTotal);
    if (rawCompleted !== undefined) task.completedLength = String(rawCompleted);
    if (rawUploaded !== undefined) task.uploadLength = String(rawUploaded);
    if (rawDl !== undefined) task.downloadSpeed = String(rawDl);
    if (rawUl !== undefined) task.uploadSpeed = String(rawUl);
    if (rawConns !== undefined) task.connections = String(rawConns);
    if (rawSeeders !== undefined && isBitTorrentTask(task)) task.numSeeders = String(rawSeeders);

    const total = parseNum(task.totalLength);
    const completed = parseNum(task.completedLength);
    const dlSpeed = parseNum(task.downloadSpeed);
    const ulSpeed = parseNum(task.uploadSpeed);
    const conns = parseNum(task.connections);
    const pct = calcProgressPct(status, total, completed);

    ref.fill.style.width = pct.toFixed(1) + "%";
    ref.leftMeta.textContent = formatLeftMeta(task, status, total, completed, pct);
    ref.rightMeta.textContent = formatRightMeta(task, status, total, completed, dlSpeed, ulSpeed, conns);
  }

  function renderSelectOptions(selectEl, entries, currentValue) {
    if (!selectEl) return;
    const frag = document.createDocumentFragment();
    for (const entry of entries) {
      const opt = document.createElement("option");
      opt.value = entry.value;
      opt.textContent = entry.label;
      frag.appendChild(opt);
    }
    selectEl.replaceChildren(frag);
    selectEl.value = currentValue;
  }

  function renderStaticLabels() {
    if (!dom.toolbar) return;

    dom.toolbar.setAttribute("aria-label", t("toolbar.ariaLabel", null, "Task filters"));
    dom.tabLabels.all.textContent = t("toolbar.tabAll", null, "All");
    dom.tabLabels.active.textContent = t("toolbar.tabActive", null, "Active");
    dom.tabLabels.waiting.textContent = t("toolbar.tabWaiting", null, "Waiting");
    dom.tabLabels.stopped.textContent = t("toolbar.tabStopped", null, "Stopped");

    dom.searchLabel.textContent = t("toolbar.searchLabel", null, "Filter tasks");
    dom.searchInput.placeholder = t("toolbar.searchPlaceholder", null, "Filter by name, GID, status...");

    dom.protocolSelect.setAttribute("aria-label", t("toolbar.protocolFilterLabel", null, "Filter by protocol"));
    const protoEntries = [{ value: "all", label: t("protocol.all", null, "All Protocols") }];
    for (const proto of PROTOCOLS) {
      protoEntries.push({ value: proto, label: formatProtocolLabel(proto) });
    }
    renderSelectOptions(dom.protocolSelect, protoEntries, uiState.protocolFilter);

    if (dom.categorySelect) {
      dom.categorySelect.setAttribute("aria-label", t("taxonomy.filterByCategoryAria", null, "Filter by category"));
    }
    if (dom.tagFilterBar) {
      dom.tagFilterBar.setAttribute("aria-label", t("taxonomy.filterByTagsAria", null, "Filter by tags"));
    }
    if (dom.tagFilterLabel) {
      dom.tagFilterLabel.textContent = t("taxonomy.tags", null, "Tags") + ":";
    }

    dom.stateSelect.setAttribute("aria-label", t("toolbar.stateFilterLabel", null, "Filter by engine state"));
    const stateEntries = [{ value: "all", label: t("toolbar.stateAll", null, "All States") }];
    for (const st of FINE_STATES) {
      stateEntries.push({ value: st, label: formatStateLabel(st) });
    }
    renderSelectOptions(dom.stateSelect, stateEntries, uiState.fineStateFilter);

    dom.sortSelect.setAttribute("aria-label", t("toolbar.sortLabel", null, "Sort tasks"));
    renderSelectOptions(dom.sortSelect, [
      { value: "queue", label: t("toolbar.sortQueue", null, "Sort: Queue Order") },
      { value: "name", label: t("toolbar.sortName", null, "Sort: Name") },
      { value: "progress", label: t("toolbar.sortProgress", null, "Sort: Progress") },
      { value: "speed", label: t("toolbar.sortSpeed", null, "Sort: Speed") },
      { value: "size", label: t("toolbar.sortSize", null, "Sort: Size") },
    ], uiState.sortBy);

    dom.bulkBar.setAttribute("aria-label", t("bulk.ariaLabel", null, "Bulk task actions"));
    dom.selectAllLabel.textContent = t("bulk.selectAll", null, "Select all");
    dom.btnBulkPause.textContent = t("bulk.pauseSelected", null, "Pause");
    dom.btnBulkResume.textContent = t("bulk.resumeSelected", null, "Resume");
    dom.btnBulkRemove.textContent = t("bulk.removeSelected", null, "Remove");
    dom.btnBulkClear.textContent = t("bulk.clearSelected", null, "Clear");
    dom.btnBulkCategory.textContent = t("bulk.setCategory", null, "Set Category");
    dom.btnBulkTags.textContent = t("bulk.editTags", null, "Edit Tags");
    dom.btnBulkDeselect.textContent = t("bulk.deselect", null, "Deselect");

    dom.btnPauseAll.textContent = t("bulk.pauseAll", null, "Pause All");
    dom.btnForcePauseAll.textContent = t("bulk.forcePauseAll", null, "Force Pause All");
    dom.btnResumeAll.textContent = t("bulk.resumeAll", null, "Resume All");
    dom.btnPurge.textContent = t("toolbar.purgeStopped", null, "Purge Stopped");

    updateBulkBar();
  }

  function buildTasksDOM(mountEl) {
    mountEl.replaceChildren();

    dom.toolbar = document.createElement("section");
    dom.toolbar.className = "toolbar";

    const tabsWrap = document.createElement("div");
    tabsWrap.className = "tabs";
    tabsWrap.setAttribute("role", "tablist");

    const filterDefs = ["all", "active", "waiting", "stopped"];
    for (const key of filterDefs) {
      const tabBtn = document.createElement("button");
      tabBtn.type = "button";
      tabBtn.className = "tab" + (key === uiState.filter ? " active" : "");
      tabBtn.setAttribute("data-filter", key);
      tabBtn.setAttribute("role", "tab");
      tabBtn.setAttribute("aria-selected", String(key === uiState.filter));

      const labelSpan = document.createElement("span");
      const countSpan = document.createElement("span");
      countSpan.id = "tab-count-" + key;
      countSpan.className = "tab-count";
      countSpan.textContent = "0";

      tabBtn.append(labelSpan, document.createTextNode(" "), countSpan);
      tabBtn.addEventListener("click", () => {
        uiState.filter = key;
        for (const k of filterDefs) {
          const isSelected = k === key;
          dom.tabs[k].classList.toggle("active", isSelected);
          dom.tabs[k].setAttribute("aria-selected", String(isSelected));
        }
        renderTasks();
      });

      dom.tabs[key] = tabBtn;
      dom.tabLabels[key] = labelSpan;
      dom.tabCounts[key] = countSpan;
      tabsWrap.appendChild(tabBtn);
    }

    const toolbarRight = document.createElement("div");
    toolbarRight.className = "toolbar-right";

    dom.searchLabel = document.createElement("label");
    dom.searchLabel.className = "sr-only";
    dom.searchLabel.setAttribute("for", "task-search");

    dom.searchInput = document.createElement("input");
    dom.searchInput.id = "task-search";
    dom.searchInput.type = "search";
    dom.searchInput.className = "toolbar-search";
    dom.searchInput.addEventListener("input", (evt) => {
      uiState.search = evt.target.value;
      renderTasks();
    });

    dom.protocolSelect = document.createElement("select");
    dom.protocolSelect.id = "task-protocol-filter";
    dom.protocolSelect.className = "select-control toolbar-select";
    dom.protocolSelect.addEventListener("change", () => {
      uiState.protocolFilter = dom.protocolSelect.value || "all";
      renderTasks();
    });

    dom.categorySelect = document.createElement("select");
    dom.categorySelect.id = "task-category-filter";
    dom.categorySelect.className = "select-control toolbar-select hidden";
    dom.categorySelect.addEventListener("change", () => {
      uiState.categoryFilter = dom.categorySelect.value || CAT_FILTER_ALL;
      renderTasks();
    });

    dom.stateSelect = document.createElement("select");
    dom.stateSelect.id = "task-state-filter";
    dom.stateSelect.className = "select-control toolbar-select hidden";
    dom.stateSelect.addEventListener("change", () => {
      uiState.fineStateFilter = dom.stateSelect.value || "all";
      renderTasks();
    });

    dom.sortSelect = document.createElement("select");
    dom.sortSelect.id = "task-sort";
    dom.sortSelect.className = "select-control toolbar-select";
    dom.sortSelect.addEventListener("change", () => {
      uiState.sortBy = dom.sortSelect.value || TASK_SORT.QUEUE;
      renderTasks();
    });

    toolbarRight.append(
      dom.searchLabel,
      dom.searchInput,
      dom.protocolSelect,
      dom.categorySelect,
      dom.stateSelect,
      dom.sortSelect
    );

    dom.toolbar.append(tabsWrap, toolbarRight);

    dom.tagFilterBar = document.createElement("section");
    dom.tagFilterBar.id = "task-tag-filter-bar";
    dom.tagFilterBar.className = "taxonomy-filter-bar hidden";
    dom.tagFilterLabel = document.createElement("span");
    dom.tagFilterLabel.className = "taxonomy-filter-label";
    dom.tagFilterChips = document.createElement("div");
    dom.tagFilterChips.className = "chip-group taxonomy-filter-chips";
    dom.tagFilterBar.append(dom.tagFilterLabel, dom.tagFilterChips);

    dom.bulkBar = document.createElement("section");
    dom.bulkBar.className = "bulk-bar";

    const selectGroup = document.createElement("div");
    selectGroup.className = "bulk-select-group";

    const selectAllWrap = document.createElement("label");
    selectAllWrap.className = "checkbox-label bulk-select-all";
    dom.selectAllCheckbox = document.createElement("input");
    dom.selectAllCheckbox.id = "bulk-select-all";
    dom.selectAllCheckbox.type = "checkbox";
    dom.selectAllCheckbox.addEventListener("change", () => {
      const checked = dom.selectAllCheckbox.checked;
      for (const task of uiState.visibleTasks) {
        if (!task || !task.gid) continue;
        if (checked) {
          uiState.selectedGids.add(task.gid);
        } else {
          uiState.selectedGids.delete(task.gid);
        }
        const ref = uiState.cardRefsByGid.get(task.gid);
        if (ref) {
          ref.checkbox.checked = checked;
          ref.card.classList.toggle("task-card-selected", checked);
        }
      }
      updateBulkBar();
    });
    dom.selectAllLabel = document.createElement("span");
    selectAllWrap.append(dom.selectAllCheckbox, dom.selectAllLabel);

    dom.selectedActionsWrap = document.createElement("div");
    dom.selectedActionsWrap.className = "bulk-selected-actions hidden";

    dom.selectedCount = document.createElement("span");
    dom.selectedCount.className = "bulk-selected-count";

    dom.btnBulkPause = document.createElement("button");
    dom.btnBulkPause.id = "btn-bulk-pause";
    dom.btnBulkPause.type = "button";
    dom.btnBulkPause.className = "btn btn-sm btn-secondary";
    dom.btnBulkPause.addEventListener("click", () => executeBatchAction("pause"));

    dom.btnBulkResume = document.createElement("button");
    dom.btnBulkResume.id = "btn-bulk-resume";
    dom.btnBulkResume.type = "button";
    dom.btnBulkResume.className = "btn btn-sm btn-primary";
    dom.btnBulkResume.addEventListener("click", () => executeBatchAction("resume"));

    dom.btnBulkRemove = document.createElement("button");
    dom.btnBulkRemove.id = "btn-bulk-remove";
    dom.btnBulkRemove.type = "button";
    dom.btnBulkRemove.className = "btn btn-sm btn-danger";
    dom.btnBulkRemove.addEventListener("click", () => executeBatchAction("remove"));

    dom.btnBulkClear = document.createElement("button");
    dom.btnBulkClear.id = "btn-bulk-clear";
    dom.btnBulkClear.type = "button";
    dom.btnBulkClear.className = "btn btn-sm btn-danger hidden";
    dom.btnBulkClear.addEventListener("click", () => executeBatchAction("clear"));

    dom.btnBulkCategory = document.createElement("button");
    dom.btnBulkCategory.id = "btn-bulk-category";
    dom.btnBulkCategory.type = "button";
    dom.btnBulkCategory.className = "btn btn-sm btn-secondary hidden";
    dom.btnBulkCategory.addEventListener("click", openBatchCategoryModal);

    dom.btnBulkTags = document.createElement("button");
    dom.btnBulkTags.id = "btn-bulk-tags";
    dom.btnBulkTags.type = "button";
    dom.btnBulkTags.className = "btn btn-sm btn-secondary hidden";
    dom.btnBulkTags.addEventListener("click", openBatchTagsModal);

    dom.btnBulkDeselect = document.createElement("button");
    dom.btnBulkDeselect.id = "btn-bulk-deselect";
    dom.btnBulkDeselect.type = "button";
    dom.btnBulkDeselect.className = "btn btn-sm btn-ghost";
    dom.btnBulkDeselect.addEventListener("click", () => {
      uiState.selectedGids.clear();
      for (const ref of uiState.cardRefsByGid.values()) {
        ref.checkbox.checked = false;
        ref.card.classList.remove("task-card-selected");
      }
      updateBulkBar();
    });

    dom.selectedActionsWrap.append(
      dom.selectedCount,
      dom.btnBulkPause,
      dom.btnBulkResume,
      dom.btnBulkRemove,
      dom.btnBulkClear,
      dom.btnBulkCategory,
      dom.btnBulkTags,
      dom.btnBulkDeselect
    );

    selectGroup.append(selectAllWrap, dom.selectedActionsWrap);

    const globalGroup = document.createElement("div");
    globalGroup.className = "bulk-global-group";

    dom.btnPauseAll = document.createElement("button");
    dom.btnPauseAll.id = "btn-pause-all";
    dom.btnPauseAll.type = "button";
    dom.btnPauseAll.className = "btn btn-sm btn-secondary";
    dom.btnPauseAll.addEventListener("click", () => runGlobalBulkRpc(
      "aria2.pauseAll",
      i18nKey("bulk.pauseAllSuccess"),
      "Paused all active and waiting downloads.",
      false
    ));

    dom.btnForcePauseAll = document.createElement("button");
    dom.btnForcePauseAll.id = "btn-force-pause-all";
    dom.btnForcePauseAll.type = "button";
    dom.btnForcePauseAll.className = "btn btn-sm btn-danger";
    dom.btnForcePauseAll.addEventListener("click", () => runGlobalBulkRpc(
      "aria2.forcePauseAll",
      i18nKey("bulk.forcePauseAllSuccess"),
      "Force-paused all downloads.",
      true
    ));

    dom.btnResumeAll = document.createElement("button");
    dom.btnResumeAll.id = "btn-resume-all";
    dom.btnResumeAll.type = "button";
    dom.btnResumeAll.className = "btn btn-sm btn-secondary";
    dom.btnResumeAll.addEventListener("click", () => runGlobalBulkRpc(
      "aria2.unpauseAll",
      i18nKey("bulk.resumeAllSuccess"),
      "Resumed all paused downloads.",
      false
    ));

    dom.btnPurge = document.createElement("button");
    dom.btnPurge.id = "btn-purge";
    dom.btnPurge.type = "button";
    dom.btnPurge.className = "btn btn-sm btn-secondary";
    dom.btnPurge.addEventListener("click", handlePurgeStopped);

    globalGroup.append(dom.btnPauseAll, dom.btnForcePauseAll, dom.btnResumeAll, dom.btnPurge);
    dom.bulkBar.append(selectGroup, globalGroup);

    dom.truncationNotice = document.createElement("div");
    dom.truncationNotice.className = "task-truncation-notice hidden";
    dom.truncationNotice.setAttribute("role", "status");

    // Intentionally omit aria-live: 2s polling would re-announce the entire list to screen readers.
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
    uiState.selectedGids.clear();
    uiState.visibleTasks = [];
    uiState.taskByGid.clear();
    uiState.cardRefsByGid.clear();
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
      uiState.unsubProgress = kakera.bus.on("task:progress", handleLiveProgress);
      uiState.unsubSessionReset = kakera.bus.on("session:reset", handleSessionReset);
      uiState.unsubTaxonomy = kakera.bus.on("taxonomy:changed", () => renderTasks());
    }
  }

  function onStateChange() {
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
    mount: mount,
    onStateChange: onStateChange,
    onLocaleChange: onLocaleChange,
    onViewActivate: onViewActivate,
  });
})();
