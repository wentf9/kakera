(() => {
  "use strict";

  const PRIMARY_OPTION_KEYS = new Set([
    "dir",
    "temp_dir",
    "max_download_limit",
    "max_upload_limit",
    "seed_ratio",
    "seed_time",
    "bt_sequential",
    "proxy_override",
  ]);

  const REDACTED_KEYS = new Set(["referer", "header", "proxy_override"]);
  const SPEED_PRESETS = ["1M", "5M", "10M", "50M"];

  const SECTION_STATUS = Object.freeze({
    IDLE: "idle",
    LOADING: "loading",
    READY: "ready",
    DISABLED: "disabled",
    AUTH: "auth",
    ERROR: "error",
  });

  const CAT_FORM_MODE = Object.freeze({
    CREATE: "create",
    EDIT: "edit",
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

  function makeErrorDesc(key, params, fallback, err) {
    return {
      key: key || "",
      params: params || null,
      err: err || null,
      fallback: fallback !== undefined ? fallback : "",
    };
  }

  function getValidators() {
    return globalThis.kakeraConfigValidators || null;
  }

  function getTaskOptions() {
    return globalThis.kakeraTaskOptions || null;
  }

  function utf8ByteLength(str) {
    const v = getValidators();
    if (v && typeof v.utf8ByteLength === "function") return v.utf8ByteLength(str);
    if (typeof TextEncoder === "function") return new TextEncoder().encode(String(str)).length;
    return String(str).length;
  }

  function hasControlChars(str) {
    const v = getValidators();
    if (v && typeof v.hasControlChars === "function") return v.hasControlChars(str);
    return /[\x00-\x1f\x7f]/.test(String(str || ""));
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

  function validateDirPath(raw) {
    const s = String(raw || "").trim();
    if (!s) return { ok: true, value: "" };
    if (utf8ByteLength(s) > 4096 || hasControlChars(s)) {
      return {
        ok: false,
        error: makeErrorDesc(i18nKey("taxonomySettings.errInvalidPath"), null, "Path must not contain '..' segments or control characters."),
      };
    }
    const segs = s.split(/[\\/]/);
    for (let i = 0; i < segs.length; i++) {
      if (segs[i] === "..") {
        return {
          ok: false,
          error: makeErrorDesc(i18nKey("taxonomySettings.errInvalidPath"), null, "Path must not contain '..' segments or control characters."),
        };
      }
    }
    return { ok: true, value: s };
  }

  function create(host) {
    const kakera = host && host.kakera ? host.kakera : globalThis.kakera;
    let loadSeq = 0;

    const state = {
      status: SECTION_STATUS.IDLE,
      loaded: false,
      refreshing: false,
      categories: [],
      tags: [],
      error: null,
      mutating: false,
      mutatingAction: "",
      catForm: makeDefaultCatForm(),
      tagForm: {
        name: "",
        error: null,
      },
    };

    function makeDefaultCatForm() {
      return {
        open: false,
        mode: CAT_FORM_MODE.CREATE,
        editName: "",
        original: null,
        name: "",
        dir: "",
        tempDir: "",
        maxDownloadLimit: "",
        maxUploadLimit: "",
        seedRatio: "",
        seedTime: "",
        btSequential: "",
        proxyOverride: "",
        hasOrigProxyOverride: false,
        advancedOpen: false,
        advanced: {},
        originalAdvanced: {},
        clearedKeys: new Set(),
        error: null,
      };
    }

    function t(key, params, fallback) {
      if (kakera && typeof kakera.t === "function") {
        return kakera.t(key, params, fallback);
      }
      return fallback !== undefined ? String(fallback) : key;
    }

    function showToast(key, params, kind, fallback) {
      if (kakera && typeof kakera.showToast === "function") {
        kakera.showToast(key, params, kind, fallback);
      }
    }

    function showError(key, params, err, fallback) {
      if (kakera && typeof kakera.showError === "function") {
        kakera.showError(key, params, err, fallback);
      }
    }

    function formatErrorMessage(err) {
      if (kakera && typeof kakera.formatErrorDetail === "function") {
        return kakera.formatErrorDetail(err);
      }
      return err && err.message ? String(err.message) : t("common.unknown", null, "unknown");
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
      return desc.fallback ? String(desc.fallback) : "";
    }

    function getCaps() {
      return (kakera && kakera.state && kakera.state.capabilities) || {};
    }

    function hasCapability() {
      const caps = getCaps();
      return Boolean(caps.apiV1 && (caps.hasCategories || caps.hasTags));
    }

    function requestRender() {
      if (host && typeof host.requestRender === "function") {
        host.requestRender();
      }
    }

    function isActive() {
      return Boolean(host && typeof host.isActive === "function" && host.isActive());
    }

    function getAdvancedDefs() {
      const to = getTaskOptions();
      if (!to || typeof to.getOptionsForScope !== "function") return [];
      const defs = to.getOptionsForScope("category");
      return Array.isArray(defs)
        ? defs.filter((d) => d && d.key && !PRIMARY_OPTION_KEYS.has(d.key))
        : [];
    }

    function resetCategoryForm() {
      state.catForm = makeDefaultCatForm();
    }

    function resetState() {
      loadSeq++;
      state.status = hasCapability() ? SECTION_STATUS.IDLE : SECTION_STATUS.DISABLED;
      state.loaded = false;
      state.refreshing = false;
      state.categories = [];
      state.tags = [];
      state.error = null;
      state.mutating = false;
      state.mutatingAction = "";
      state.catForm = makeDefaultCatForm();
      state.tagForm = { name: "", error: null };
    }

    function openCreateCategoryForm() {
      resetCategoryForm();
      state.catForm.open = true;
      state.catForm.mode = CAT_FORM_MODE.CREATE;
      requestRender();
    }

    function openEditCategoryForm(cat) {
      if (!cat || !cat.name) return;
      resetCategoryForm();
      const f = state.catForm;
      const opts = cat.options && typeof cat.options === "object" ? cat.options : {};
      f.open = true;
      f.mode = CAT_FORM_MODE.EDIT;
      f.editName = String(cat.name);
      f.original = cat;
      f.name = String(cat.name);
      f.dir = opts.dir !== undefined && opts.dir !== null ? String(opts.dir) : "";
      f.tempDir = opts.temp_dir !== undefined && opts.temp_dir !== null ? String(opts.temp_dir) : "";
      f.maxDownloadLimit = opts.max_download_limit !== undefined && opts.max_download_limit !== null
        ? formatEditableByteValue(opts.max_download_limit)
        : "";
      f.maxUploadLimit = opts.max_upload_limit !== undefined && opts.max_upload_limit !== null
        ? formatEditableByteValue(opts.max_upload_limit)
        : "";
      f.seedRatio = opts.seed_ratio !== undefined && opts.seed_ratio !== null ? String(opts.seed_ratio) : "";
      f.seedTime = opts.seed_time !== undefined && opts.seed_time !== null ? String(opts.seed_time) : "";
      f.btSequential = typeof opts.bt_sequential === "boolean" ? (opts.bt_sequential ? "true" : "false") : "";
      f.hasOrigProxyOverride = opts.proxy_override !== undefined && opts.proxy_override !== null && String(opts.proxy_override) !== "";
      f.proxyOverride = f.hasOrigProxyOverride && !String(opts.proxy_override).includes("[REDACTED]")
        ? String(opts.proxy_override)
        : "";

      const advDefs = getAdvancedDefs();
      let anyAdvSet = false;
      for (let i = 0; i < advDefs.length; i++) {
        const def = advDefs[i];
        if (!Object.prototype.hasOwnProperty.call(opts, def.key)) continue;
        const rawVal = opts[def.key];
        if (rawVal === undefined || rawVal === null) continue;
        anyAdvSet = true;
        const isRedacted = Boolean(def.redacted) || REDACTED_KEYS.has(def.key);
        if (isRedacted) {
          f.originalAdvanced[def.key] = Array.isArray(rawVal) ? rawVal.join("\n") : String(rawVal);
          f.advanced[def.key] = "";
        } else if (def.valueKind === "bool") {
          const bStr = rawVal === true || String(rawVal) === "true" ? "true" : "false";
          f.originalAdvanced[def.key] = bStr;
          f.advanced[def.key] = bStr;
        } else if (def.valueKind === "byte_size" || def.valueKind === "byte_rate") {
          const fmt = formatEditableByteValue(rawVal);
          f.originalAdvanced[def.key] = fmt;
          f.advanced[def.key] = fmt;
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
      requestRender();
    }

    function countAdvancedValues(f) {
      let count = 0;
      const advDefs = getAdvancedDefs();
      for (let i = 0; i < advDefs.length; i++) {
        const key = advDefs[i].key;
        const val = String(f.advanced[key] || "").trim();
        const hasOrig = Object.prototype.hasOwnProperty.call(f.originalAdvanced, key);
        if (val !== "" || (hasOrig && !f.clearedKeys.has(key))) {
          count++;
        }
      }
      return count;
    }

    async function loadTaxonomy(force, opts) {
      const preserveError = Boolean(opts && opts.preserveError);
      const caps = getCaps();
      if (!hasCapability() || !kakera || !kakera.taxonomy) {
        state.status = SECTION_STATUS.DISABLED;
        state.loaded = false;
        state.refreshing = false;
        state.categories = [];
        state.tags = [];
        state.error = null;
        if (isActive()) requestRender();
        return;
      }
      if (!force && (state.status === SECTION_STATUS.LOADING || state.refreshing)) return;
      if (state.mutating) return;

      const seq = ++loadSeq;
      state.refreshing = true;
      if (!state.loaded) {
        state.status = SECTION_STATUS.LOADING;
      }
      if (!preserveError) state.error = null;
      if (isActive()) requestRender();

      try {
        const [cats, tags] = await Promise.all([
          caps.hasCategories ? kakera.taxonomy.listCategories() : Promise.resolve([]),
          caps.hasTags ? kakera.taxonomy.listTags() : Promise.resolve([]),
        ]);
        if (seq !== loadSeq) return;
        state.categories = Array.isArray(cats) ? cats : [];
        state.tags = Array.isArray(tags) ? tags : [];
        state.loaded = true;
        state.status = SECTION_STATUS.READY;
        if (!preserveError) state.error = null;
      } catch (err) {
        if (seq !== loadSeq) return;
        if (err && err.status === 401) {
          state.status = SECTION_STATUS.AUTH;
          state.loaded = false;
          state.categories = [];
          state.tags = [];
          state.error = null;
        } else if (err && err.status === 404) {
          state.status = SECTION_STATUS.DISABLED;
          state.loaded = false;
          state.categories = [];
          state.tags = [];
          state.error = null;
        } else {
          state.status = SECTION_STATUS.ERROR;
          state.error = makeErrorDesc(
            i18nKey("taxonomySettings.loadError"),
            null,
            "Failed to load categories and tags: {message}",
            err
          );
        }
      } finally {
        if (seq === loadSeq) {
          state.refreshing = false;
          if (isActive()) requestRender();
        }
      }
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

    function validateTypedOption(key, raw) {
      const to = getTaskOptions();
      if (to && typeof to.validateOption === "function") {
        const res = to.validateOption(key, raw, t);
        if (res && !res.ok) {
          const msg = formatValidationError(res, "Invalid value");
          return {
            ok: false,
            error: makeErrorDesc(
              i18nKey("taxonomySettings.errInvalidOption"),
              { key, message: msg },
              'Invalid value for "' + key + '": ' + msg
            ),
          };
        }
        return { ok: true, value: res && res.value !== undefined ? res.value : raw };
      }
      return { ok: true, value: raw };
    }

    function buildAndValidateCategorySubmission() {
      const f = state.catForm;
      const isEdit = f.mode === CAT_FORM_MODE.EDIT;
      const validators = getValidators();
      const to = getTaskOptions();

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

      const dirCheck = validateDirPath(f.dir);
      if (!dirCheck.ok) return { ok: false, error: dirCheck.error };
      const tempDirCheck = validateDirPath(f.tempDir);
      if (!tempDirCheck.ok) return { ok: false, error: tempDirCheck.error };

      const dlTrim = String(f.maxDownloadLimit || "").trim();
      let dlVal = null;
      if (dlTrim !== "") {
        const res = validateTypedOption("max_download_limit", dlTrim);
        if (!res.ok) return res;
        dlVal = String(res.value);
      }

      const ulTrim = String(f.maxUploadLimit || "").trim();
      let ulVal = null;
      if (ulTrim !== "") {
        const res = validateTypedOption("max_upload_limit", ulTrim);
        if (!res.ok) return res;
        ulVal = String(res.value);
      }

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

      const stTrim = String(f.seedTime || "").trim();
      let seedTimeVal = null;
      if (stTrim !== "") {
        if (validators && typeof validators.validateSeedTime === "function") {
          const stCheck = validators.validateSeedTime(stTrim);
          if (!stCheck.ok) {
            return {
              ok: false,
              error: makeErrorDesc(
                i18nKey("taxonomySettings.errInvalidSeedTime"),
                null,
                "Seed time must be \"unlimited\" or a non-negative Go duration (e.g. 0s, 60m, 2h)."
              ),
            };
          }
          seedTimeVal = stCheck.value !== undefined ? String(stCheck.value) : stTrim;
        } else {
          seedTimeVal = stTrim;
        }
      }

      const proxyTrim = String(f.proxyOverride || "").trim();
      let proxyVal = null;
      if (proxyTrim !== "") {
        if (validators && typeof validators.validateProxyOverride === "function") {
          const pCheck = validators.validateProxyOverride(proxyTrim);
          if (!pCheck.ok) {
            const pMsg = formatValidationError(pCheck, "Invalid proxy override");
            return {
              ok: false,
              error: makeErrorDesc(
                i18nKey("taxonomySettings.errInvalidOption"),
                { key: "proxy_override", message: pMsg },
                'Invalid value for "proxy_override": ' + pMsg
              ),
            };
          }
          proxyVal = pCheck.value !== undefined ? String(pCheck.value) : proxyTrim;
        } else {
          proxyVal = proxyTrim;
        }
      }

      const advDefs = getAdvancedDefs();
      const advValidated = {};
      for (let i = 0; i < advDefs.length; i++) {
        const def = advDefs[i];
        const key = def.key;
        const isRedacted = Boolean(def.redacted) || REDACTED_KEYS.has(key);
        const rawVal = f.advanced[key] === undefined || f.advanced[key] === null ? "" : String(f.advanced[key]);
        const trimmed = rawVal.trim();
        if (isEdit && f.clearedKeys.has(key)) continue;
        if (trimmed === "") continue;
        const res = validateTypedOption(key, def.valueKind === "string_slice" ? rawVal : trimmed);
        if (!res.ok) return res;
        advValidated[key] = { value: res.value, isRedacted, def };
      }

      if (!isEdit) {
        const options = {};
        if (dirCheck.value) options.dir = dirCheck.value;
        if (tempDirCheck.value) options.temp_dir = tempDirCheck.value;
        if (dlVal !== null) options.max_download_limit = dlVal;
        if (ulVal !== null) options.max_upload_limit = ulVal;
        if (seedRatioVal !== null) options.seed_ratio = seedRatioVal;
        if (seedTimeVal !== null) options.seed_time = seedTimeVal;
        if (f.btSequential === "true" || f.btSequential === "false") {
          options.bt_sequential = f.btSequential === "true";
        }
        if (proxyVal !== null) options.proxy_override = proxyVal;
        const advKeys = Object.keys(advValidated);
        for (let i = 0; i < advKeys.length; i++) {
          const k = advKeys[i];
          options[k] = advValidated[k].value;
        }
        const payload = { name: trimmedName };
        if (Object.keys(options).length > 0) {
          payload.options = options;
        }
        return { ok: true, mode: CAT_FORM_MODE.CREATE, name: trimmedName, payload };
      }

      const origOpts = (f.original && f.original.options && typeof f.original.options === "object")
        ? f.original.options
        : {};
      const optionsPatch = {};
      const eq = (key, a, b) => (to && typeof to.valuesEqual === "function" ? to.valuesEqual(key, a, b) : a === b);

      const origDir = origOpts.dir !== undefined && origOpts.dir !== null ? String(origOpts.dir) : "";
      if (f.clearedKeys.has("dir") || dirCheck.value === "") {
        if (origDir !== "") optionsPatch.dir = null;
      } else if (dirCheck.value !== origDir) {
        optionsPatch.dir = dirCheck.value;
      }

      const origTempDir = origOpts.temp_dir !== undefined && origOpts.temp_dir !== null ? String(origOpts.temp_dir) : "";
      if (f.clearedKeys.has("temp_dir") || tempDirCheck.value === "") {
        if (origTempDir !== "") optionsPatch.temp_dir = null;
      } else if (tempDirCheck.value !== origTempDir) {
        optionsPatch.temp_dir = tempDirCheck.value;
      }

      const origDl = origOpts.max_download_limit !== undefined && origOpts.max_download_limit !== null ? String(origOpts.max_download_limit) : "";
      if (f.clearedKeys.has("max_download_limit") || dlVal === null) {
        if (origDl !== "") optionsPatch.max_download_limit = null;
      } else if (origDl === "" || !eq("max_download_limit", dlVal, origDl)) {
        optionsPatch.max_download_limit = dlVal;
      }

      const origUl = origOpts.max_upload_limit !== undefined && origOpts.max_upload_limit !== null ? String(origOpts.max_upload_limit) : "";
      if (f.clearedKeys.has("max_upload_limit") || ulVal === null) {
        if (origUl !== "") optionsPatch.max_upload_limit = null;
      } else if (origUl === "" || !eq("max_upload_limit", ulVal, origUl)) {
        optionsPatch.max_upload_limit = ulVal;
      }

      const hasOrigSR = origOpts.seed_ratio !== undefined && origOpts.seed_ratio !== null;
      if (f.clearedKeys.has("seed_ratio") || seedRatioVal === null) {
        if (hasOrigSR) optionsPatch.seed_ratio = null;
      } else if (!hasOrigSR || Number(origOpts.seed_ratio) !== seedRatioVal) {
        optionsPatch.seed_ratio = seedRatioVal;
      }

      const origST = origOpts.seed_time !== undefined && origOpts.seed_time !== null ? String(origOpts.seed_time) : "";
      if (f.clearedKeys.has("seed_time") || seedTimeVal === null) {
        if (origST !== "") optionsPatch.seed_time = null;
      } else if (seedTimeVal !== origST) {
        optionsPatch.seed_time = seedTimeVal;
      }

      const hasOrigBT = typeof origOpts.bt_sequential === "boolean";
      const origBTStr = hasOrigBT ? (origOpts.bt_sequential ? "true" : "false") : "";
      if (f.clearedKeys.has("bt_sequential") || f.btSequential === "") {
        if (hasOrigBT) optionsPatch.bt_sequential = null;
      } else if (f.btSequential !== origBTStr) {
        optionsPatch.bt_sequential = f.btSequential === "true";
      }

      const origProxy = origOpts.proxy_override !== undefined && origOpts.proxy_override !== null ? String(origOpts.proxy_override) : "";
      const origProxyRedacted = origProxy.includes("[REDACTED]");
      if (f.clearedKeys.has("proxy_override")) {
        if (origProxy !== "") optionsPatch.proxy_override = null;
      } else if (proxyVal === null) {
        if (origProxy !== "" && !origProxyRedacted) {
          optionsPatch.proxy_override = null;
        }
      } else if (origProxyRedacted || proxyVal !== origProxy) {
        optionsPatch.proxy_override = proxyVal;
      }

      for (let i = 0; i < advDefs.length; i++) {
        const def = advDefs[i];
        const key = def.key;
        const isRedacted = Boolean(def.redacted) || REDACTED_KEYS.has(key);
        const hadOrig = Object.prototype.hasOwnProperty.call(f.originalAdvanced, key);

        if (f.clearedKeys.has(key)) {
          if (hadOrig) optionsPatch[key] = null;
          continue;
        }
        if (!Object.prototype.hasOwnProperty.call(advValidated, key)) {
          if (hadOrig && !isRedacted) {
            optionsPatch[key] = null;
          }
          continue;
        }
        const nextVal = advValidated[key].value;
        if (isRedacted || !hadOrig || !eq(key, nextVal, origOpts[key])) {
          optionsPatch[key] = nextVal;
        }
      }

      return {
        ok: true,
        mode: CAT_FORM_MODE.EDIT,
        name: f.editName,
        payload: Object.keys(optionsPatch).length > 0 ? { options: optionsPatch } : {},
      };
    }

    async function submitCategoryForm() {
      if (state.mutating || !kakera || !kakera.taxonomy) return;
      const built = buildAndValidateCategorySubmission();
      if (!built.ok) {
        state.catForm.error = built.error;
        requestRender();
        return;
      }
      if (built.mode === CAT_FORM_MODE.EDIT && Object.keys(built.payload).length === 0) {
        showToast("taxonomySettings.noChanges", null, "info", "No changes to save.");
        resetCategoryForm();
        requestRender();
        return;
      }

      state.mutating = true;
      state.mutatingAction = built.mode === CAT_FORM_MODE.CREATE ? "create-cat" : "save-cat";
      state.catForm.error = null;
      requestRender();

      try {
        if (built.mode === CAT_FORM_MODE.CREATE) {
          await kakera.taxonomy.createCategory(built.payload);
          showToast("taxonomySettings.categoryCreated", { name: built.name }, "ok", 'Created category "' + built.name + '".');
        } else {
          await kakera.taxonomy.patchCategory(built.name, built.payload);
          showToast("taxonomySettings.categoryUpdated", { name: built.name }, "ok", 'Updated category "' + built.name + '".');
        }
        resetCategoryForm();
        state.mutating = false;
        state.mutatingAction = "";
        await loadTaxonomy(true);
        if (typeof kakera.refreshAll === "function") {
          kakera.refreshAll(true);
        }
      } catch (err) {
        state.mutating = false;
        state.mutatingAction = "";
        state.catForm.error = makeErrorDesc(
          i18nKey("taxonomySettings.categorySaveFailed"),
          null,
          "Failed to save category: {message}",
          err
        );
        showError("taxonomySettings.categorySaveFailed", null, err, "Failed to save category: {message}");
        requestRender();
      }
    }

    async function confirmAndDeleteCategory(cat) {
      if (!cat || !cat.name || state.mutating || !kakera || !kakera.taxonomy) return;
      const name = String(cat.name);
      const count = typeof cat.task_count === "number" ? cat.task_count : 0;
      if (typeof kakera.confirm === "function") {
        const ok = await kakera.confirm({
          titleKey: "taxonomySettings.confirmDeleteCatTitle",
          titleFallback: "Delete Category?",
          messageKey: "taxonomySettings.confirmDeleteCatMsg",
          messageParams: { name, count },
          messageFallback: 'Delete category "' + name + '"? ' + count + " task(s) will become uncategorized.",
          confirmKey: "taxonomySettings.delete",
          confirmFallback: "Delete",
          danger: true,
        });
        if (!ok) return;
      }

      state.mutating = true;
      state.mutatingAction = "delete-cat";
      requestRender();

      try {
        const res = await kakera.taxonomy.deleteCategory(name);
        const affected = res && typeof res.affected_tasks === "number" ? res.affected_tasks : count;
        if (state.catForm.open && state.catForm.editName === name) {
          resetCategoryForm();
        }
        showToast(
          "taxonomySettings.categoryDeleted",
          { name, count: affected },
          "ok",
          'Deleted category "' + name + '" (' + affected + " task(s) affected)."
        );
        state.mutating = false;
        state.mutatingAction = "";
        await loadTaxonomy(true);
        if (typeof kakera.refreshAll === "function") {
          kakera.refreshAll(true);
        }
      } catch (err) {
        state.mutating = false;
        state.mutatingAction = "";
        showError("taxonomySettings.categoryDeleteFailed", null, err, "Failed to delete category: {message}");
        requestRender();
      }
    }

    async function submitCreateTagsForm() {
      if (state.mutating || !kakera || !kakera.taxonomy) return;
      const parsed = kakera.taxonomy.parseTagInput(state.tagForm.name);
      if (!parsed.ok) {
        state.tagForm.error = makeErrorDesc(parsed.errorKey, parsed.errorParams, parsed.fallback);
        requestRender();
        return;
      }
      if (parsed.tags.length === 0) {
        state.tagForm.error = makeErrorDesc(i18nKey("taxonomySettings.tagRequired"), null, "Enter at least one tag name.");
        requestRender();
        return;
      }

      state.mutating = true;
      state.mutatingAction = "create-tag";
      state.tagForm.error = null;
      requestRender();

      try {
        await kakera.taxonomy.createTags(parsed.tags);
        state.tagForm.name = "";
        state.tagForm.error = null;
        showToast("taxonomySettings.tagsCreated", { count: parsed.tags.length }, "ok", "Created " + parsed.tags.length + " tag(s).");
        state.mutating = false;
        state.mutatingAction = "";
        await loadTaxonomy(true);
      } catch (err) {
        state.mutating = false;
        state.mutatingAction = "";
        state.tagForm.error = makeErrorDesc(i18nKey("taxonomySettings.tagCreateFailed"), null, "Failed to create tag: {message}", err);
        showError("taxonomySettings.tagCreateFailed", null, err, "Failed to create tag: {message}");
        requestRender();
      }
    }

    async function confirmAndDeleteTag(tag) {
      if (!tag || !tag.name || state.mutating || !kakera || !kakera.taxonomy) return;
      const name = String(tag.name);
      const count = typeof tag.task_count === "number" ? tag.task_count : 0;
      if (typeof kakera.confirm === "function") {
        const ok = await kakera.confirm({
          titleKey: "taxonomySettings.confirmDeleteTagTitle",
          titleFallback: "Delete Tag?",
          messageKey: "taxonomySettings.confirmDeleteTagMsg",
          messageParams: { name, count },
          messageFallback: 'Delete tag "' + name + '" globally? It will be removed from ' + count + " task(s).",
          confirmKey: "taxonomySettings.delete",
          confirmFallback: "Delete",
          danger: true,
        });
        if (!ok) return;
      }

      state.mutating = true;
      state.mutatingAction = "delete-tag";
      requestRender();

      try {
        const res = await kakera.taxonomy.deleteTag(name);
        const affected = res && typeof res.affected_tasks === "number" ? res.affected_tasks : count;
        showToast("taxonomySettings.tagDeleted", { name, count: affected }, "ok", 'Deleted tag "' + name + '" (' + affected + " task(s) affected).");
        state.mutating = false;
        state.mutatingAction = "";
        await loadTaxonomy(true);
        if (typeof kakera.refreshAll === "function") {
          kakera.refreshAll(true);
        }
      } catch (err) {
        state.mutating = false;
        state.mutatingAction = "";
        showError("taxonomySettings.tagDeleteFailed", null, err, "Failed to delete tag: {message}");
        requestRender();
      }
    }

    function renderCategoryFormCard() {
      const f = state.catForm;
      const isEdit = f.mode === CAT_FORM_MODE.EDIT;
      const disabled = state.mutating;
      const origOpts = (f.original && f.original.options && typeof f.original.options === "object")
        ? f.original.options
        : {};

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
        resetCategoryForm();
        requestRender();
      });
      head.appendChild(btnClose);
      form.appendChild(head);

      const grid = makeEl("div", "tax-form-grid");
      let catFormErrEl = null;
      const clearErr = () => {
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
              if (clearKey === "dir") f.dir = origOpts.dir ? String(origOpts.dir) : "";
              else if (clearKey === "temp_dir") f.tempDir = origOpts.temp_dir ? String(origOpts.temp_dir) : "";
              else if (clearKey === "max_download_limit") f.maxDownloadLimit = origOpts.max_download_limit !== undefined ? formatEditableByteValue(origOpts.max_download_limit) : "";
              else if (clearKey === "max_upload_limit") f.maxUploadLimit = origOpts.max_upload_limit !== undefined ? formatEditableByteValue(origOpts.max_upload_limit) : "";
              else if (clearKey === "seed_ratio") f.seedRatio = origOpts.seed_ratio !== undefined ? String(origOpts.seed_ratio) : "";
              else if (clearKey === "seed_time") f.seedTime = origOpts.seed_time ? String(origOpts.seed_time) : "";
              else if (clearKey === "bt_sequential") f.btSequential = typeof origOpts.bt_sequential === "boolean" ? (origOpts.bt_sequential ? "true" : "false") : "";
              else if (clearKey === "proxy_override") f.proxyOverride = origOpts.proxy_override && !String(origOpts.proxy_override).includes("[REDACTED]") ? String(origOpts.proxy_override) : "";
              else if (!REDACTED_KEYS.has(clearKey)) f.advanced[clearKey] = f.originalAdvanced[clearKey] !== undefined ? String(f.originalAdvanced[clearKey]) : "";
            } else {
              f.clearedKeys.add(clearKey);
              if (clearKey === "dir") f.dir = "";
              else if (clearKey === "temp_dir") f.tempDir = "";
              else if (clearKey === "max_download_limit") f.maxDownloadLimit = "";
              else if (clearKey === "max_upload_limit") f.maxUploadLimit = "";
              else if (clearKey === "seed_ratio") f.seedRatio = "";
              else if (clearKey === "seed_time") f.seedTime = "";
              else if (clearKey === "bt_sequential") f.btSequential = "";
              else if (clearKey === "proxy_override") f.proxyOverride = "";
              else f.advanced[clearKey] = "";
            }
            f.error = null;
            requestRender();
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
        clearErr();
      });
      nameField.append(
        nameInput,
        makeEl("span", "field-hint", t("taxonomySettings.fieldNameHint", null, "Supports hierarchical names like movies/4k (max 128 UTF-8 bytes)."))
      );

      const dirField = makeEl("div", "field");
      dirField.appendChild(addFieldHeader(t("taxonomySettings.fieldSaveDir", null, "Save Directory"), "dir", Boolean(origOpts.dir)));
      const dirInput = document.createElement("input");
      dirInput.type = "text";
      dirInput.autocomplete = "off";
      dirInput.spellcheck = false;
      dirInput.setAttribute("data-tax-cat-save-dir", "true");
      dirInput.placeholder = t("taxonomySettings.fieldSaveDirPlaceholder", null, "e.g. /data/movies or movies/4k");
      dirInput.value = f.dir;
      dirInput.disabled = disabled;
      dirInput.addEventListener("input", () => {
        f.dir = dirInput.value;
        if (dirInput.value.trim() !== "") f.clearedKeys.delete("dir");
        clearErr();
      });
      dirField.append(
        dirInput,
        makeEl("span", "field-hint", t("taxonomySettings.fieldSaveDirHint", null, "Absolute path or relative subpath under default download dir. Blank = inherit."))
      );

      const tempDirField = makeEl("div", "field");
      tempDirField.appendChild(addFieldHeader(t("taxonomySettings.fieldTempDir", null, "Temp Directory"), "temp_dir", Boolean(origOpts.temp_dir)));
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
        if (tempDirInput.value.trim() !== "") f.clearedKeys.delete("temp_dir");
        clearErr();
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
          { val: "0", label: t("taxonomy.unlimited", null, "Unlimited") + " (0)" },
        ].concat(SPEED_PRESETS.map((p) => ({ val: p, label: p })));

        const presetBtns = [];
        const syncPresets = (valStr) => {
          const trimmed = String(valStr || "").trim().toUpperCase();
          for (let i = 0; i < presetBtns.length; i++) {
            const pb = presetBtns[i];
            const match = pb.val === "" ? trimmed === "" : trimmed === pb.val.toUpperCase();
            pb.btn.classList.toggle("is-active", match);
          }
        };

        for (let i = 0; i < presetEntries.length; i++) {
          const entry = presetEntries[i];
          const btn = makeEl("button", "opt-preset-btn", entry.label);
          btn.type = "button";
          btn.disabled = disabled;
          btn.addEventListener("click", () => {
            input.value = entry.val;
            onUpdate(entry.val);
            if (entry.val !== "") f.clearedKeys.delete(optKey);
            else if (origSet) f.clearedKeys.add(optKey);
            f.error = null;
            syncPresets(entry.val);
          });
          presetBtns.push({ val: entry.val, btn });
          presetsRow.appendChild(btn);
        }
        syncPresets(currentVal);

        input.addEventListener("input", () => {
          onUpdate(input.value);
          if (input.value.trim() !== "") f.clearedKeys.delete(optKey);
          clearErr();
          syncPresets(input.value);
        });

        field.append(input, presetsRow);
        return field;
      };

      const dlField = buildSpeedLimitField(
        t("taxonomySettings.fieldDlLimit", null, "Max Download Limit"),
        "max_download_limit",
        "data-tax-cat-dl-limit",
        f.maxDownloadLimit,
        origOpts.max_download_limit !== undefined && origOpts.max_download_limit !== null,
        (v) => { f.maxDownloadLimit = v; }
      );

      const ulField = buildSpeedLimitField(
        t("taxonomySettings.fieldUlLimit", null, "Max Upload Limit"),
        "max_upload_limit",
        "data-tax-cat-ul-limit",
        f.maxUploadLimit,
        origOpts.max_upload_limit !== undefined && origOpts.max_upload_limit !== null,
        (v) => { f.maxUploadLimit = v; }
      );

      const srField = makeEl("div", "field");
      srField.appendChild(addFieldHeader(t("taxonomySettings.fieldSeedRatio", null, "Seed Ratio"), "seed_ratio", origOpts.seed_ratio !== undefined && origOpts.seed_ratio !== null));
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
        if (srInput.value.trim() !== "") f.clearedKeys.delete("seed_ratio");
        clearErr();
      });
      srField.appendChild(srInput);

      const stField = makeEl("div", "field");
      stField.appendChild(addFieldHeader(t("taxonomySettings.fieldSeedTime", null, "Seed Time"), "seed_time", Boolean(origOpts.seed_time)));
      const stInput = document.createElement("input");
      stInput.type = "text";
      stInput.autocomplete = "off";
      stInput.setAttribute("data-tax-cat-seed-time", "true");
      stInput.placeholder = t("taxonomySettings.fieldSeedTimePlaceholder", null, "Blank = inherit, unlimited, 0s, 60m, 2h");
      stInput.value = f.seedTime;
      stInput.disabled = disabled;
      stInput.addEventListener("input", () => {
        f.seedTime = stInput.value;
        if (stInput.value.trim() !== "") f.clearedKeys.delete("seed_time");
        clearErr();
      });
      stField.appendChild(stInput);

      const btSeqField = makeEl("div", "field");
      btSeqField.appendChild(addFieldHeader(t("taxonomySettings.fieldBtSeq", null, "BT Sequential Download"), "bt_sequential", typeof origOpts.bt_sequential === "boolean"));
      const btSeqSelect = document.createElement("select");
      btSeqSelect.className = "select-control";
      btSeqSelect.setAttribute("data-tax-cat-bt-seq", "true");
      btSeqSelect.disabled = disabled;
      const boolChoices = [
        { value: "", label: t("taxonomySettings.inherit", null, "Inherit") },
        { value: "true", label: t("taxonomy.on", null, "On") },
        { value: "false", label: t("taxonomy.off", null, "Off") },
      ];
      for (let i = 0; i < boolChoices.length; i++) {
        const o = document.createElement("option");
        o.value = boolChoices[i].value;
        o.textContent = boolChoices[i].label;
        btSeqSelect.appendChild(o);
      }
      btSeqSelect.value = f.btSequential;
      btSeqSelect.addEventListener("change", () => {
        f.btSequential = btSeqSelect.value;
        if (btSeqSelect.value !== "") f.clearedKeys.delete("bt_sequential");
        f.error = null;
      });
      btSeqField.appendChild(btSeqSelect);

      const proxyField = makeEl("div", "field");
      const proxyHeader = addFieldHeader(t("taxonomySettings.fieldProxyOverride", null, "Proxy Override"), "proxy_override", f.hasOrigProxyOverride);
      if (f.hasOrigProxyOverride && String(origOpts.proxy_override || "").includes("[REDACTED]") && !f.clearedKeys.has("proxy_override")) {
        proxyHeader.appendChild(makeEl("span", "badge badge-warn", t("detail.uris.redactedTag", null, "Redacted")));
      }
      proxyField.appendChild(proxyHeader);
      const proxyInput = document.createElement("input");
      proxyInput.type = "text";
      proxyInput.autocomplete = "off";
      proxyInput.spellcheck = false;
      proxyInput.setAttribute("data-tax-cat-proxy-override", "true");
      proxyInput.placeholder = f.hasOrigProxyOverride && String(origOpts.proxy_override || "").includes("[REDACTED]")
        ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
        : t("taxonomySettings.fieldProxyOverridePlaceholder", null, "Blank = inherit, direct, or proxy URL");
      proxyInput.value = f.proxyOverride;
      proxyInput.disabled = disabled || f.clearedKeys.has("proxy_override");
      proxyInput.addEventListener("input", () => {
        f.proxyOverride = proxyInput.value;
        if (proxyInput.value.trim() !== "") f.clearedKeys.delete("proxy_override");
        clearErr();
      });
      proxyField.appendChild(proxyInput);

      grid.append(nameField, dirField, tempDirField, dlField, ulField, srField, stField, btSeqField, proxyField);
      form.appendChild(grid);

      const advDefs = getAdvancedDefs();
      if (advDefs.length > 0) {
        const advWrap = makeEl("div", "tax-adv-wrap");
        const advCount = countAdvancedValues(f);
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
          requestRender();
        });
        advWrap.appendChild(advToggle);

        if (f.advancedOpen) {
          const advGrid = makeEl("div", "tax-adv-grid");
          for (let i = 0; i < advDefs.length; i++) {
            const def = advDefs[i];
            const key = def.key;
            const isRedacted = Boolean(def.redacted) || REDACTED_KEYS.has(key);
            const hadOrig = Object.prototype.hasOwnProperty.call(f.originalAdvanced, key);
            const isCleared = f.clearedKeys.has(key);
            const curVal = f.advanced[key] !== undefined ? String(f.advanced[key]) : "";

            const cell = makeEl("div", "field tax-adv-field");
            const lbl = def.labelKey ? t(def.labelKey, null, key) : key;
            const headerRow = addFieldHeader(lbl, key, hadOrig);
            if (isRedacted && hadOrig && !isCleared) {
              headerRow.appendChild(makeEl("span", "badge badge-warn", t("detail.uris.redactedTag", null, "Redacted")));
            }
            cell.appendChild(headerRow);

            if (def.valueKind === "bool") {
              const sel = document.createElement("select");
              sel.className = "select-control";
              sel.setAttribute("data-tax-adv-key", key);
              sel.disabled = disabled || isCleared;
              for (let j = 0; j < boolChoices.length; j++) {
                const o = document.createElement("option");
                o.value = boolChoices[j].value;
                o.textContent = boolChoices[j].label;
                sel.appendChild(o);
              }
              sel.value = curVal;
              sel.addEventListener("change", () => {
                f.advanced[key] = sel.value;
                if (sel.value !== "") f.clearedKeys.delete(key);
                f.error = null;
              });
              cell.appendChild(sel);
            } else if (def.valueKind === "string_slice" || key === "header") {
              const ta = document.createElement("textarea");
              ta.rows = 2;
              ta.spellcheck = false;
              ta.setAttribute("data-tax-adv-key", key);
              ta.placeholder = isRedacted && hadOrig
                ? t("taxonomySettings.redactedReplacePlaceholder", null, "Enter new value to replace saved secret...")
                : t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ...");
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
        resetCategoryForm();
        requestRender();
      });
      const isSaving = disabled && (state.mutatingAction === "create-cat" || state.mutatingAction === "save-cat");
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

    function renderSection() {
      const sec = makeEl("section", "settings-section tax-settings-section");
      sec.setAttribute("data-taxonomy-status", state.status);

      const head = makeEl("div", "settings-section-head");
      const titleWrap = makeEl("div", "");
      titleWrap.appendChild(makeEl("h3", "settings-section-title", t("taxonomySettings.title", null, "Categories & Tags")));
      titleWrap.appendChild(
        makeEl("p", "settings-section-desc", t("taxonomySettings.subtitle", null, "Manage download categories (save paths, speed limits, seeding rules) and global task tags."))
      );
      const headActions = makeEl("div", "settings-section-actions");
      const caps = getCaps();
      if (hasCapability()) {
        const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("taxonomySettings.refresh", null, "Refresh"));
        btnRefresh.type = "button";
        btnRefresh.setAttribute("data-tax-refresh", "true");
        btnRefresh.disabled = state.status === SECTION_STATUS.LOADING || state.refreshing || state.mutating;
        btnRefresh.addEventListener("click", () => loadTaxonomy(true));
        headActions.appendChild(btnRefresh);
      }
      head.append(titleWrap, headActions);
      sec.appendChild(head);

      if (!hasCapability() || state.status === SECTION_STATUS.DISABLED) {
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--info",
            t("taxonomySettings.apiDisabled", null, "Categories and tags management requires Native API v1 (/kakera/api/v1/categories, /kakera/api/v1/tags), which is currently disabled or unavailable on this daemon.")
          )
        );
        return sec;
      }

      if (state.status === SECTION_STATUS.AUTH) {
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--warn",
            t("taxonomySettings.authRequired", null, "Authentication required to manage categories and tags. Enter your API secret in the top bar and click Refresh.")
          )
        );
        return sec;
      }

      if (state.status === SECTION_STATUS.LOADING && !state.loaded) {
        sec.appendChild(makeEl("div", "settings-loading", t("taxonomySettings.loading", null, "Loading categories and tags...")));
        return sec;
      }

      if (state.error) {
        sec.appendChild(makeEl("div", "settings-notice settings-notice--warn", renderDescriptor(state.error)));
      }

      const inheritLabel = t("taxonomySettings.inherit", null, "Inherit");

      if (caps.hasCategories) {
        const catPanel = makeEl("div", "tax-panel");
        const catHead = makeEl("div", "tax-subhead");
        const catTitleGroup = makeEl("div", "tax-subhead-group");
        catTitleGroup.appendChild(makeEl("h4", "tax-subhead-title", t("taxonomySettings.categoriesTitle", null, "Categories")));
        catTitleGroup.appendChild(makeEl("span", "badge badge-muted", String(state.categories.length)));
        const btnNewCat = makeEl("button", "btn btn-primary btn-sm", t("taxonomySettings.newCategory", null, "+ New Category"));
        btnNewCat.type = "button";
        btnNewCat.setAttribute("data-tax-cat-new", "true");
        btnNewCat.disabled = state.mutating;
        btnNewCat.addEventListener("click", openCreateCategoryForm);
        catHead.append(catTitleGroup, btnNewCat);
        catPanel.appendChild(catHead);

        if (state.catForm.open) {
          catPanel.appendChild(renderCategoryFormCard());
        }

        if (state.categories.length === 0) {
          catPanel.appendChild(
            makeEl("div", "settings-empty", t("taxonomySettings.categoriesEmpty", null, 'No categories configured yet. Click "+ New Category" to create one.'))
          );
        } else {
          const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
          const table = makeEl("table", "table tax-cat-table");
          const thead = document.createElement("thead");
          const headRow = document.createElement("tr");
          const cols = [
            t("taxonomySettings.colName", null, "Name"),
            t("taxonomySettings.colSaveDir", null, "Save Dir"),
            t("taxonomySettings.colLimits", null, "DL / UL Limit"),
            t("taxonomySettings.colSeeding", null, "Seed Ratio / Time"),
            t("taxonomySettings.colTasks", null, "Tasks"),
            t("taxonomySettings.colActions", null, "Actions"),
          ];
          for (let i = 0; i < cols.length; i++) {
            const th = makeEl("th", "", cols[i]);
            th.scope = "col";
            headRow.appendChild(th);
          }
          thead.appendChild(headRow);

          const tbody = document.createElement("tbody");
          for (let i = 0; i < state.categories.length; i++) {
            const cat = state.categories[i];
            const opts = cat.options && typeof cat.options === "object" ? cat.options : {};
            const tr = document.createElement("tr");
            const catName = String(cat.name || "");
            tr.setAttribute("data-tax-cat-row", catName);

            const tdName = document.createElement("td");
            const nameWrap = makeEl("div", "tax-cat-name-cell");
            nameWrap.appendChild(makeEl("span", "tax-cat-name-text", catName));
            const extraOptsCount = Object.keys(opts).filter((k) => !PRIMARY_OPTION_KEYS.has(k) && opts[k] !== null && opts[k] !== undefined).length;
            if (extraOptsCount > 0) {
              nameWrap.appendChild(
                makeEl("span", "badge badge-muted", t("taxonomySettings.extraOptsCount", { count: extraOptsCount }, "+" + extraOptsCount + " opt"))
              );
            }
            tdName.appendChild(nameWrap);

            const tdDir = document.createElement("td");
            if (opts.dir) {
              tdDir.appendChild(makeEl("span", "table-mono", String(opts.dir)));
            } else {
              tdDir.appendChild(makeEl("span", "tax-muted-val", inheritLabel));
            }

            const tdLimits = document.createElement("td");
            const dlStr = opts.max_download_limit !== undefined && opts.max_download_limit !== null
              ? kakera.taxonomy.formatRateDisplay(opts.max_download_limit)
              : "";
            const ulStr = opts.max_upload_limit !== undefined && opts.max_upload_limit !== null
              ? kakera.taxonomy.formatRateDisplay(opts.max_upload_limit)
              : "";
            if (dlStr || ulStr) {
              tdLimits.textContent = (dlStr || inheritLabel) + " / " + (ulStr || inheritLabel);
            } else {
              tdLimits.appendChild(makeEl("span", "tax-muted-val", inheritLabel));
            }

            const tdSeed = document.createElement("td");
            const srStr = opts.seed_ratio !== undefined && opts.seed_ratio !== null ? String(opts.seed_ratio) : "";
            const stStr = opts.seed_time !== undefined && opts.seed_time !== null && opts.seed_time !== "" ? String(opts.seed_time) : "";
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
            btnEdit.disabled = state.mutating;
            btnEdit.addEventListener("click", () => openEditCategoryForm(cat));

            const btnDel = makeEl("button", "btn btn-danger btn-sm", t("taxonomySettings.delete", null, "Delete"));
            btnDel.type = "button";
            btnDel.setAttribute("data-tax-cat-delete", catName);
            btnDel.disabled = state.mutating;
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
        tagTitleGroup.appendChild(makeEl("span", "badge badge-muted", String(state.tags.length)));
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
        tagInput.value = state.tagForm.name;
        tagInput.disabled = state.mutating;
        let tagFormErrEl = null;
        tagInput.addEventListener("input", () => {
          state.tagForm.name = tagInput.value;
          if (state.tagForm.error) {
            state.tagForm.error = null;
            if (tagFormErrEl) {
              tagFormErrEl.textContent = "";
              tagFormErrEl.classList.add("hidden");
            }
          }
        });
        tagField.append(tagLbl, tagInput);

        const isCreatingTag = state.mutating && state.mutatingAction === "create-tag";
        const btnCreateTag = makeEl(
          "button",
          "btn btn-primary btn-sm",
          isCreatingTag ? t("taxonomySettings.creatingTag", null, "Creating...") : t("taxonomySettings.createTagBtn", null, "Create Tag")
        );
        btnCreateTag.type = "submit";
        btnCreateTag.setAttribute("data-tax-tag-submit", "true");
        btnCreateTag.disabled = state.mutating;

        tagRow.append(tagField, btnCreateTag);
        tagForm.appendChild(tagRow);

        tagFormErrEl = makeEl(
          "div",
          "bt-bans-form-error" + (state.tagForm.error ? "" : " hidden"),
          state.tagForm.error ? renderDescriptor(state.tagForm.error) : ""
        );
        tagFormErrEl.setAttribute("role", "alert");
        tagForm.appendChild(tagFormErrEl);
        tagPanel.appendChild(tagForm);

        if (state.tags.length === 0) {
          tagPanel.appendChild(
            makeEl("div", "settings-empty", t("taxonomySettings.tagsEmpty", null, "No tags created yet. Add a tag below or assign tags on any task."))
          );
        } else {
          const tagsGrid = makeEl("div", "chip-group tax-tags-grid");
          for (let i = 0; i < state.tags.length; i++) {
            const tag = state.tags[i];
            const name = String(tag.name || "");
            const count = typeof tag.task_count === "number" ? tag.task_count : 0;

            const pill = makeEl("span", "chip tax-tag-item");
            pill.setAttribute("data-tax-tag-item", name);

            const labelEl = makeEl("span", "tax-tag-name", "#" + name);
            const countEl = makeEl("span", "taxonomy-chip-count", String(count));
            const delBtn = makeEl("button", "tag-chip-remove", "×");
            delBtn.type = "button";
            delBtn.disabled = state.mutating;
            delBtn.setAttribute("data-tax-tag-delete", name);
            delBtn.setAttribute("aria-label", t("taxonomySettings.deleteTagAria", { name }, "Delete tag " + name));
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

    function onActivate(force) {
      if (!hasCapability()) {
        state.status = SECTION_STATUS.DISABLED;
        requestRender();
        return;
      }
      if (force || state.status === SECTION_STATUS.IDLE || state.status === SECTION_STATUS.DISABLED || state.status === SECTION_STATUS.ERROR) {
        loadTaxonomy(Boolean(force));
      }
    }

    function onSessionReset() {
      resetState();
    }

    function onAuthChanged() {
      resetState();
    }

    function onStateChange() {
      const ready = hasCapability();
      if (!ready && state.status !== SECTION_STATUS.DISABLED) {
        loadSeq++;
        state.status = SECTION_STATUS.DISABLED;
        state.loaded = false;
        state.refreshing = false;
        state.categories = [];
        state.tags = [];
        state.error = null;
        if (isActive()) requestRender();
      } else if (ready && state.status === SECTION_STATUS.DISABLED) {
        state.status = SECTION_STATUS.IDLE;
        if (isActive()) loadTaxonomy(true);
      }
    }

    return Object.freeze({
      renderSection,
      onActivate,
      onSessionReset,
      onAuthChanged,
      onStateChange,
      refresh: loadTaxonomy,
    });
  }

  globalThis.kakeraTaxonomyPanel = Object.freeze({ create });
})();
