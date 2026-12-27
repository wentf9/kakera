(() => {
  "use strict";

  const kakera = window.kakera;
  if (!kakera || typeof kakera !== "object") {
    return;
  }

  const MAX_CATEGORY_NAME_BYTES = 128;
  const MAX_TAG_NAME_BYTES = 64;
  const MAX_TAGS_PER_TASK = 64;

  function t(key, params, fallback) {
    return typeof kakera.t === "function"
      ? kakera.t(key, params, fallback)
      : (fallback !== undefined ? fallback : key);
  }

  function i18nKey(key) {
    return typeof kakera.i18nKey === "function" ? kakera.i18nKey(key) : key;
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(String(str)).length;
    }
    return String(str).length;
  }

  function hasControlChars(str) {
    for (let i = 0; i < str.length; i++) {
      const code = str.charCodeAt(i);
      if (code < 0x20 || code === 0x7f) {
        return true;
      }
    }
    return false;
  }

  function encodeCategoryPath(name) {
    return String(name)
      .split("/")
      .map((seg) => encodeURIComponent(seg))
      .join("/");
  }

  function encodeTagPath(name) {
    const encoded = encodeURIComponent(String(name));
    if (encoded === "." || encoded === "..") {
      return encoded.replace(/\./g, "%2E");
    }
    return encoded;
  }

  function validateCategoryName(raw) {
    const s = raw === undefined || raw === null ? "" : String(raw);
    if (!s) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errCategoryEmpty"),
        errorParams: null,
        fallback: "Category name cannot be empty.",
      };
    }
    if (s.trim() !== s) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errCategoryWhitespace"),
        errorParams: null,
        fallback: "Category name must not have leading or trailing whitespace.",
      };
    }
    if (utf8ByteLength(s) > MAX_CATEGORY_NAME_BYTES) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errCategoryTooLong"),
        errorParams: { max: MAX_CATEGORY_NAME_BYTES },
        fallback: "Category name exceeds " + MAX_CATEGORY_NAME_BYTES + " bytes.",
      };
    }
    if (hasControlChars(s) || s.includes("\\")) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errCategoryInvalidChars"),
        errorParams: null,
        fallback: "Category name contains invalid characters (control chars or backslash).",
      };
    }
    if (s.startsWith("/") || s.endsWith("/")) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errCategorySlash"),
        errorParams: null,
        fallback: "Category name must not start/end with '/' or contain '//', '.', or '..'.",
      };
    }
    const segs = s.split("/");
    for (const seg of segs) {
      if (seg === "" || seg === "." || seg === "..") {
        return {
          ok: false,
          errorKey: i18nKey("taxonomy.errCategorySlash"),
          errorParams: null,
          fallback: "Category name must not start/end with '/' or contain '//', '.', or '..'.",
        };
      }
    }
    return { ok: true, value: s };
  }

  function validateTagName(raw) {
    const s = raw === undefined || raw === null ? "" : String(raw);
    if (!s) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errTagEmpty"),
        errorParams: null,
        fallback: "Tag name cannot be empty.",
      };
    }
    if (s.trim() !== s) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errTagWhitespace"),
        errorParams: null,
        fallback: "Tag name must not have leading or trailing whitespace.",
      };
    }
    if (utf8ByteLength(s) > MAX_TAG_NAME_BYTES) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errTagTooLong"),
        errorParams: { max: MAX_TAG_NAME_BYTES },
        fallback: "Tag name exceeds " + MAX_TAG_NAME_BYTES + " bytes.",
      };
    }
    if (hasControlChars(s) || s.includes(",")) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errTagInvalidChars"),
        errorParams: null,
        fallback: "Tag name must not contain commas or control characters.",
      };
    }
    return { ok: true, value: s };
  }

  function parseTagInput(raw, existingTags) {
    const seen = new Set();
    const out = [];
    if (Array.isArray(existingTags)) {
      for (const existing of existingTags) {
        const clean = String(existing || "").trim();
        if (clean && !seen.has(clean)) {
          seen.add(clean);
          out.push(clean);
        }
      }
    }
    const parts = String(raw || "").split(",");
    for (const part of parts) {
      const trimmed = part.trim();
      if (!trimmed) continue;
      const check = validateTagName(trimmed);
      if (!check.ok) {
        return check;
      }
      if (!seen.has(check.value)) {
        seen.add(check.value);
        out.push(check.value);
      }
    }
    if (out.length > MAX_TAGS_PER_TASK) {
      return {
        ok: false,
        errorKey: i18nKey("taxonomy.errTooManyTags"),
        errorParams: { max: MAX_TAGS_PER_TASK },
        fallback: "Maximum of " + MAX_TAGS_PER_TASK + " tags per task exceeded.",
      };
    }
    out.sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
    return { ok: true, tags: out };
  }

  function formatValidationError(res) {
    if (!res || res.ok) return "";
    if (res.errorKey) {
      return t(res.errorKey, res.errorParams || null, res.fallback || res.errorKey);
    }
    return String(res.fallback || "");
  }

  const store = {
    categories: [],
    tags: [],
    categoriesByName: new Map(),
    tagsByName: new Map(),
    loaded: false,
    loading: false,
    lastError: null,
    refreshSeq: 0,
    inFlight: null,
  };

  function hasCategories() {
    const caps = kakera.state && kakera.state.capabilities;
    return Boolean(caps && caps.apiV2 && caps.hasCategories);
  }

  function hasTags() {
    const caps = kakera.state && kakera.state.capabilities;
    return Boolean(caps && caps.apiV2 && caps.hasTags);
  }

  function isAvailable() {
    return hasCategories() || hasTags();
  }

  function emitChanged(detail) {
    if (kakera.bus && typeof kakera.bus.emit === "function") {
      kakera.bus.emit("taxonomy:changed", Object.assign({
        categories: store.categories.slice(),
        tags: store.tags.slice(),
      }, detail || {}));
    }
  }

  function subscribe(fn) {
    if (!kakera.bus || typeof kakera.bus.on !== "function" || typeof fn !== "function") {
      return () => {};
    }
    return kakera.bus.on("taxonomy:changed", fn);
  }

  function setCategoriesCache(items) {
    const list = Array.isArray(items) ? items.slice() : [];
    list.sort((a, b) => {
      const na = String((a && a.name) || "");
      const nb = String((b && b.name) || "");
      return na < nb ? -1 : na > nb ? 1 : 0;
    });
    store.categories = list;
    store.categoriesByName = new Map();
    for (const item of list) {
      if (item && item.name) {
        store.categoriesByName.set(String(item.name), item);
      }
    }
  }

  function setTagsCache(items) {
    const list = Array.isArray(items) ? items.slice() : [];
    list.sort((a, b) => {
      const na = String((a && a.name) || "");
      const nb = String((b && b.name) || "");
      return na < nb ? -1 : na > nb ? 1 : 0;
    });
    store.tags = list;
    store.tagsByName = new Map();
    for (const item of list) {
      if (item && item.name) {
        store.tagsByName.set(String(item.name), item);
      }
    }
  }

  function clear() {
    store.refreshSeq++;
    store.inFlight = null;
    store.loading = false;
    store.loaded = false;
    store.lastError = null;
    store.categories = [];
    store.tags = [];
    store.categoriesByName = new Map();
    store.tagsByName = new Map();
    emitChanged({ reason: "clear" });
  }

  function getCategories() {
    return store.categories.slice();
  }

  function getCategory(name) {
    if (!name) return null;
    return store.categoriesByName.get(String(name)) || null;
  }

  function getTags() {
    return store.tags.slice();
  }

  function getTag(name) {
    if (!name) return null;
    return store.tagsByName.get(String(name)) || null;
  }

  function getTaskTaxonomy(task) {
    let category = "";
    let tags = [];
    if (!task || typeof task !== "object") {
      return { category: category, tags: tags };
    }
    const gid = task.gid ? String(task.gid) : "";
    const byGid = kakera.state && kakera.state.tasks && kakera.state.tasks.v2MetaByGid;
    const meta = gid && byGid
      ? (byGid instanceof Map ? byGid.get(gid) : byGid[gid])
      : null;

    if (meta && typeof meta.category === "string") {
      category = meta.category;
    } else if (typeof task.category === "string") {
      category = task.category;
    }

    if (meta && Array.isArray(meta.tags)) {
      tags = meta.tags.map((tg) => String(tg)).filter(Boolean);
    } else if (Array.isArray(task.tags)) {
      tags = task.tags.map((tg) => String(tg)).filter(Boolean);
    }
    return { category: category, tags: tags };
  }

  function updateCachedTaskMeta(taskDto) {
    if (!taskDto || !taskDto.gid) return;
    const tasksState = kakera.state && kakera.state.tasks;
    if (!tasksState) return;
    const gid = String(taskDto.gid);
    if (!tasksState.v2MetaByGid) {
      tasksState.v2MetaByGid = {};
    }
    const prev =
      tasksState.v2MetaByGid instanceof Map
        ? (tasksState.v2MetaByGid.get(gid) || {})
        : (tasksState.v2MetaByGid[gid] || {});
    const next = Object.assign({}, prev, taskDto);
    next.category = typeof taskDto.category === "string" ? taskDto.category : "";
    next.tags = Array.isArray(taskDto.tags) ? taskDto.tags.slice() : [];
    if (tasksState.v2MetaByGid instanceof Map) {
      tasksState.v2MetaByGid.set(gid, next);
    } else {
      tasksState.v2MetaByGid[gid] = next;
    }
  }

  async function refresh(opts) {
    const force = Boolean(opts && opts.force);
    const wantCats = hasCategories();
    const wantTags = hasTags();
    if (!wantCats && !wantTags) {
      if (store.categories.length > 0 || store.tags.length > 0 || store.loaded) {
        clear();
      }
      return { categories: [], tags: [] };
    }
    if (store.inFlight && !force) {
      return store.inFlight;
    }

    const seq = ++store.refreshSeq;
    store.loading = true;
    const run = (async () => {
      try {
        const [catsRes, tagsRes] = await Promise.allSettled([
          wantCats ? kakera.apiFetch("/api/v2/categories", { cache: "no-cache" }) : Promise.resolve(null),
          wantTags ? kakera.apiFetch("/api/v2/tags", { cache: "no-cache" }) : Promise.resolve(null),
        ]);
        if (seq !== store.refreshSeq) {
          return { categories: store.categories.slice(), tags: store.tags.slice() };
        }
        let firstErr = null;
        if (wantCats) {
          if (catsRes.status === "fulfilled" && catsRes.value && Array.isArray(catsRes.value.items)) {
            setCategoriesCache(catsRes.value.items);
          } else if (catsRes.status === "rejected") {
            firstErr = catsRes.reason;
          }
        } else {
          setCategoriesCache([]);
        }
        if (wantTags) {
          if (tagsRes.status === "fulfilled" && tagsRes.value && Array.isArray(tagsRes.value.items)) {
            setTagsCache(tagsRes.value.items);
          } else if (tagsRes.status === "rejected" && !firstErr) {
            firstErr = tagsRes.reason;
          }
        } else {
          setTagsCache([]);
        }
        store.loaded = true;
        store.lastError = firstErr;
        emitChanged({ reason: "refresh" });
        return { categories: store.categories.slice(), tags: store.tags.slice() };
      } finally {
        if (seq === store.refreshSeq) {
          store.loading = false;
          store.inFlight = null;
        }
      }
    })();

    store.inFlight = run;
    return run;
  }

  async function listCategories() {
    const resp = await kakera.apiFetch("/api/v2/categories", { cache: "no-cache" });
    const items = resp && Array.isArray(resp.items) ? resp.items : [];
    setCategoriesCache(items);
    store.loaded = true;
    emitChanged({ reason: "categories:list" });
    return store.categories.slice();
  }

  async function getCategoryRemote(name) {
    return kakera.apiFetch("/api/v2/categories/" + encodeCategoryPath(name), { cache: "no-cache" });
  }

  async function createCategory(payload) {
    const created = await kakera.apiFetch("/api/v2/categories", {
      method: "POST",
      body: payload,
    });
    await refresh({ force: true }).catch(() => {});
    return created;
  }

  async function updateCategory(name, payload) {
    const updated = await kakera.apiFetch("/api/v2/categories/" + encodeCategoryPath(name), {
      method: "PUT",
      body: payload,
    });
    await refresh({ force: true }).catch(() => {});
    return updated;
  }

  async function patchCategory(name, payload) {
    const updated = await kakera.apiFetch("/api/v2/categories/" + encodeCategoryPath(name), {
      method: "PATCH",
      body: payload,
    });
    await refresh({ force: true }).catch(() => {});
    return updated;
  }

  async function deleteCategory(name) {
    const res = await kakera.apiFetch("/api/v2/categories/" + encodeCategoryPath(name), {
      method: "DELETE",
    });
    await refresh({ force: true }).catch(() => {});
    return res;
  }

  async function listTags() {
    const resp = await kakera.apiFetch("/api/v2/tags", { cache: "no-cache" });
    const items = resp && Array.isArray(resp.items) ? resp.items : [];
    setTagsCache(items);
    store.loaded = true;
    emitChanged({ reason: "tags:list" });
    return store.tags.slice();
  }

  async function createTags(names) {
    const arr = Array.isArray(names) ? names : [names];
    const body = arr.length === 1 ? { name: String(arr[0]) } : { tags: arr.map((s) => String(s)) };
    const res = await kakera.apiFetch("/api/v2/tags", {
      method: "POST",
      body: body,
    });
    await refresh({ force: true }).catch(() => {});
    return res;
  }

  async function deleteTag(name) {
    const res = await kakera.apiFetch("/api/v2/tags/" + encodeTagPath(name), {
      method: "DELETE",
    });
    await refresh({ force: true }).catch(() => {});
    return res;
  }

  async function setTaskCategory(gid, category, opts) {
    const dto = await kakera.apiFetch(
      "/api/v2/tasks/" + encodeURIComponent(String(gid)) + "/category",
      {
        method: "PUT",
        body: { category: category ? String(category) : "" },
      }
    );
    updateCachedTaskMeta(dto);
    if (!opts || opts.refresh !== false) {
      await refresh({ force: true }).catch(() => {});
    }
    return dto;
  }

  async function setTaskTags(gid, tags, opts) {
    const dto = await kakera.apiFetch(
      "/api/v2/tasks/" + encodeURIComponent(String(gid)) + "/tags",
      {
        method: "PUT",
        body: { tags: Array.isArray(tags) ? tags.map((s) => String(s)) : [] },
      }
    );
    updateCachedTaskMeta(dto);
    if (!opts || opts.refresh !== false) {
      await refresh({ force: true }).catch(() => {});
    }
    return dto;
  }

  async function addTaskTags(gid, tags, opts) {
    const dto = await kakera.apiFetch(
      "/api/v2/tasks/" + encodeURIComponent(String(gid)) + "/tags",
      {
        method: "POST",
        body: { tags: Array.isArray(tags) ? tags.map((s) => String(s)) : [] },
      }
    );
    updateCachedTaskMeta(dto);
    if (!opts || opts.refresh !== false) {
      await refresh({ force: true }).catch(() => {});
    }
    return dto;
  }

  async function removeTaskTags(gid, tags, opts) {
    const dto = await kakera.apiFetch(
      "/api/v2/tasks/" + encodeURIComponent(String(gid)) + "/tags",
      {
        method: "DELETE",
        body: { tags: Array.isArray(tags) ? tags.map((s) => String(s)) : [] },
      }
    );
    updateCachedTaskMeta(dto);
    if (!opts || opts.refresh !== false) {
      await refresh({ force: true }).catch(() => {});
    }
    return dto;
  }

  async function removeTaskTag(gid, tagName, opts) {
    const dto = await kakera.apiFetch(
      "/api/v2/tasks/" + encodeURIComponent(String(gid)) + "/tags/" + encodeTagPath(tagName),
      {
        method: "DELETE",
      }
    );
    updateCachedTaskMeta(dto);
    if (!opts || opts.refresh !== false) {
      await refresh({ force: true }).catch(() => {});
    }
    return dto;
  }

  function formatRateDisplay(raw) {
    if (raw === undefined || raw === null || raw === "") return "";
    const str = String(raw).trim();
    if (str === "0") {
      return t("taxonomy.unlimited", null, "Unlimited");
    }
    if (/^\d+$/.test(str) && typeof kakera.formatSpeed === "function") {
      return kakera.formatSpeed(Number(str));
    }
    return str;
  }

  function formatCategorySummary(cat) {
    if (!cat || typeof cat !== "object") return [];
    const parts = [];
    if (cat.save_dir !== undefined && cat.save_dir !== null && cat.save_dir !== "") {
      parts.push(t("taxonomy.previewSaveDir", { dir: String(cat.save_dir) }, "Save Dir: " + cat.save_dir));
    }
    if (cat.temp_dir !== undefined && cat.temp_dir !== null && cat.temp_dir !== "") {
      parts.push(t("taxonomy.previewTempDir", { dir: String(cat.temp_dir) }, "Temp Dir: " + cat.temp_dir));
    }
    if (cat.max_download_limit !== undefined && cat.max_download_limit !== null) {
      const rate = formatRateDisplay(cat.max_download_limit);
      parts.push(t("taxonomy.previewDlLimit", { rate: rate }, "DL Limit: " + rate));
    }
    if (cat.max_upload_limit !== undefined && cat.max_upload_limit !== null) {
      const rate = formatRateDisplay(cat.max_upload_limit);
      parts.push(t("taxonomy.previewUlLimit", { rate: rate }, "UL Limit: " + rate));
    }
    if (cat.seed_ratio !== undefined && cat.seed_ratio !== null) {
      parts.push(t("taxonomy.previewSeedRatio", { ratio: String(cat.seed_ratio) }, "Seed Ratio: " + cat.seed_ratio));
    }
    if (cat.seed_time !== undefined && cat.seed_time !== null && cat.seed_time !== "") {
      parts.push(t("taxonomy.previewSeedTime", { time: String(cat.seed_time) }, "Seed Time: " + cat.seed_time));
    }
    if (typeof cat.bt_sequential === "boolean") {
      const st = cat.bt_sequential
        ? t("taxonomy.on", null, "On")
        : t("taxonomy.off", null, "Off");
      parts.push(t("taxonomy.previewBtSeq", { state: st }, "BT Sequential: " + st));
    }
    return parts;
  }

  function createCategoryBadge(name, opts) {
    const options = opts || {};
    const clickable = typeof options.onClick === "function";
    const el = document.createElement(clickable ? "button" : "span");
    if (clickable) {
      el.type = "button";
      el.addEventListener("click", (evt) => {
        evt.stopPropagation();
        options.onClick(name, evt);
      });
    }
    el.className = "chip task-cat-badge" + (clickable ? " chip-btn" : "") + (options.active ? " chip-active" : "");
    el.setAttribute("data-category", String(name));
    if (options.title) {
      el.title = String(options.title);
    }
    if (options.ariaLabel) {
      el.setAttribute("aria-label", String(options.ariaLabel));
    }
    if (options.ariaPressed !== undefined) {
      el.setAttribute("aria-pressed", String(Boolean(options.ariaPressed)));
    }
    el.textContent = String(name);
    return el;
  }

  function createTagChip(name, opts) {
    const options = opts || {};
    const clickable = typeof options.onClick === "function";
    const removable = typeof options.onRemove === "function";

    if (removable) {
      const wrap = document.createElement("span");
      wrap.className = "chip task-tag-chip task-tag-chip-removable" + (options.extraClass ? " " + options.extraClass : "");
      wrap.setAttribute("data-tag", String(name));

      const textSpan = document.createElement("span");
      textSpan.className = "tag-chip-label";
      textSpan.textContent = "#" + String(name);

      const rmBtn = document.createElement("button");
      rmBtn.type = "button";
      rmBtn.className = "tag-chip-remove";
      rmBtn.textContent = "×";
      rmBtn.disabled = Boolean(options.disabled);
      rmBtn.setAttribute(
        "aria-label",
        options.removeAriaLabel || t("taxonomy.removeTagAria", { name: String(name) }, "Remove tag " + String(name))
      );
      rmBtn.addEventListener("click", (evt) => {
        evt.stopPropagation();
        options.onRemove(name, evt);
      });

      wrap.append(textSpan, rmBtn);
      return wrap;
    }

    const el = document.createElement(clickable ? "button" : "span");
    if (clickable) {
      el.type = "button";
      el.disabled = Boolean(options.disabled);
      el.addEventListener("click", (evt) => {
        evt.stopPropagation();
        options.onClick(name, evt);
      });
    }
    el.className =
      "chip task-tag-chip" +
      (clickable ? " chip-btn" : "") +
      (options.active ? " chip-active" : "") +
      (options.extraClass ? " " + options.extraClass : "");
    el.setAttribute("data-tag", String(name));
    if (options.title) {
      el.title = String(options.title);
    }
    if (options.ariaLabel) {
      el.setAttribute("aria-label", String(options.ariaLabel));
    }
    if (options.ariaPressed !== undefined) {
      el.setAttribute("aria-pressed", String(Boolean(options.ariaPressed)));
    }

    const labelSpan = document.createElement("span");
    labelSpan.textContent = options.plainLabel ? String(name) : "#" + String(name);
    el.appendChild(labelSpan);

    if (typeof options.count === "number") {
      const countSpan = document.createElement("span");
      countSpan.className = "taxonomy-chip-count";
      countSpan.textContent = String(options.count);
      el.appendChild(countSpan);
    }

    return el;
  }

  if (kakera.bus && typeof kakera.bus.on === "function") {
    kakera.bus.on("session:reset", clear);
  }

  kakera.taxonomy = Object.freeze({
    MAX_CATEGORY_NAME_BYTES,
    MAX_TAG_NAME_BYTES,
    MAX_TAGS_PER_TASK,
    encodeCategoryPath,
    encodeTagPath,
    validateCategoryName,
    validateTagName,
    parseTagInput,
    formatValidationError,
    formatRateDisplay,
    formatCategorySummary,
    hasCategories,
    hasTags,
    isAvailable,
    getCategories,
    getCategory,
    getTags,
    getTag,
    getTaskTaxonomy,
    subscribe,
    clear,
    refresh,
    listCategories,
    getCategoryRemote,
    createCategory,
    updateCategory,
    patchCategory,
    deleteCategory,
    listTags,
    createTags,
    deleteTag,
    setTaskCategory,
    setTaskTags,
    addTaskTags,
    removeTaskTags,
    removeTaskTag,
    createCategoryBadge,
    createTagChip,
  });
})();
