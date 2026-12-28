(() => {
  "use strict";

  const V = globalThis.kakeraConfigValidators;

  function i18nKey(key) {
    return key;
  }

  const CATEGORIES = Object.freeze([
    Object.freeze({
      id: "files",
      labelKey: "taskOpt.category.files",
      descKey: "taskOpt.category.filesDesc",
      label: "Directories & Files",
      desc: "Output paths, conflict handling, and resume behavior.",
    }),
    Object.freeze({
      id: "connections",
      labelKey: "taskOpt.category.connections",
      descKey: "taskOpt.category.connectionsDesc",
      label: "Concurrency & Segmentation",
      desc: "Per-server connections and segment splitting.",
    }),
    Object.freeze({
      id: "speed",
      labelKey: "taskOpt.category.speed",
      descKey: "taskOpt.category.speedDesc",
      label: "Speed & Bandwidth",
      desc: "Per-task transfer rate limits and minimum speed thresholds.",
    }),
    Object.freeze({
      id: "network",
      labelKey: "taskOpt.category.network",
      descKey: "taskOpt.category.networkDesc",
      label: "HTTP, Proxy & TLS",
      desc: "User-Agent, referer, custom headers, proxy override, and TLS verification.",
    }),
    Object.freeze({
      id: "retries",
      labelKey: "taskOpt.category.retries",
      descKey: "taskOpt.category.retriesDesc",
      label: "Retries & Timeouts",
      desc: "Retry policy, backoff delay, and network timeouts.",
    }),
    Object.freeze({
      id: "bt",
      labelKey: "taskOpt.category.bt",
      descKey: "taskOpt.category.btDesc",
      label: "BitTorrent & Integrity",
      desc: "Sequential download mode, seeding goals, file selection, and checksum verification.",
    }),
  ]);

  const DOWNLOAD_FIELD_PREFIX = "cfg.field.download.";

  // Helper building a task/category descriptor reusing cfg.field.download.<k> for the 20 shared fields.
  function sharedDownloadOpt(key, category, valueKind, extra) {
    const baseKey = DOWNLOAD_FIELD_PREFIX + key;
    return Object.freeze(
      Object.assign(
        {
          key,
          category,
          scope: "C+T",
          valueKind,
          redacted: false,
          labelKey: baseKey + ".label",
          descKey: baseKey + ".desc",
        },
        extra || {}
      )
    );
  }

  // Exact 26 TaskOptionsViewDTO fields (23 shared with CategoryOptionsViewDTO + 3 task-only).
  const OPTIONS = Object.freeze([
    Object.freeze({
      key: "dir",
      category: "files",
      scope: "C+T",
      valueKind: "string",
      format: "path",
      immutableWhenActive: true,
      redacted: false,
      labelKey: i18nKey("taskOpt.dir.label"),
      descKey: i18nKey("taskOpt.dir.desc"),
      placeholder: "/downloads",
    }),
    Object.freeze({
      key: "temp_dir",
      category: "files",
      scope: "C+T",
      valueKind: "string",
      format: "path",
      immutableWhenActive: true,
      redacted: false,
      labelKey: i18nKey("taskOpt.temp_dir.label"),
      descKey: i18nKey("taskOpt.temp_dir.desc"),
      placeholder: "/tmp/kakera",
    }),
    Object.freeze({
      key: "out",
      category: "files",
      scope: "T",
      valueKind: "string",
      format: "relpath",
      immutableWhenActive: true,
      immutableAfterPartial: true,
      redacted: false,
      labelKey: i18nKey("taskOpt.out.label"),
      descKey: i18nKey("taskOpt.out.desc"),
      placeholder: "archive.tar.gz",
    }),
    sharedDownloadOpt("auto_file_renaming", "files", "bool"),
    sharedDownloadOpt("allow_overwrite", "files", "bool"),
    sharedDownloadOpt("continue", "files", "bool"),

    sharedDownloadOpt("max_connection_per_server", "connections", "int", { min: 1, max: 256, placeholder: "16" }),
    sharedDownloadOpt("split", "connections", "int", { min: 1, max: 256, placeholder: "16" }),
    sharedDownloadOpt("min_split_size", "connections", "byte_size", { placeholder: "2M" }),

    sharedDownloadOpt("max_download_limit", "speed", "byte_rate", { placeholder: "0" }),
    sharedDownloadOpt("max_upload_limit", "speed", "byte_rate", { placeholder: "0" }),
    sharedDownloadOpt("lowest_speed_limit", "speed", "byte_rate", { placeholder: "0" }),

    sharedDownloadOpt("user_agent", "network", "string", { placeholder: "Kakera/0.1.0" }),
    sharedDownloadOpt("referer", "network", "string", { redacted: true, placeholder: "https://example.com/" }),
    sharedDownloadOpt("header", "network", "string_slice", { redacted: true, format: "http_header" }),
    Object.freeze({
      key: "proxy_override",
      category: "network",
      scope: "C+T",
      valueKind: "string",
      format: "proxy_override",
      redacted: true,
      labelKey: i18nKey("taskOpt.proxy_override.label"),
      descKey: i18nKey("taskOpt.proxy_override.desc"),
      placeholder: "direct | http://127.0.0.1:7890",
    }),
    sharedDownloadOpt("check_certificate", "network", "bool"),

    sharedDownloadOpt("max_tries", "retries", "int", { min: 0, max: 1000000, placeholder: "5" }),
    sharedDownloadOpt("retry_wait", "retries", "duration", { placeholder: "5s" }),
    sharedDownloadOpt("timeout", "retries", "duration", { placeholder: "60s" }),
    sharedDownloadOpt("connect_timeout", "retries", "duration", { placeholder: "30s" }),

    sharedDownloadOpt("bt_sequential", "bt", "bool"),
    sharedDownloadOpt("seed_ratio", "bt", "float", { min: 0, placeholder: "1.0" }),
    sharedDownloadOpt("seed_time", "bt", "seed_time", { placeholder: "unlimited" }),
    Object.freeze({
      key: "select_file",
      category: "bt",
      scope: "T",
      valueKind: "string",
      format: "file_selection",
      disallowedStates: Object.freeze(["verifying", "seeding"]),
      redacted: false,
      labelKey: i18nKey("taskOpt.select_file.label"),
      descKey: i18nKey("taskOpt.select_file.desc"),
      placeholder: "0-4,7,8",
    }),
    Object.freeze({
      key: "checksum",
      category: "bt",
      scope: "T",
      valueKind: "string",
      format: "checksum",
      redacted: false,
      labelKey: i18nKey("taskOpt.checksum.label"),
      descKey: i18nKey("taskOpt.checksum.desc"),
      placeholder: "sha-256=...",
    }),
  ]);

  const OPTION_BY_KEY = new Map(OPTIONS.map((o) => [o.key, o]));
  const TASK_OPTION_KEYS = Object.freeze(OPTIONS.map((o) => o.key));
  const CATEGORY_OPTION_KEYS = Object.freeze(OPTIONS.filter((o) => o.scope === "C+T").map((o) => o.key));

  function defaultTranslate(key, params, fallback) {
    if (globalThis.kakera && typeof globalThis.kakera.t === "function") {
      return globalThis.kakera.t(key, params, fallback);
    }
    if (globalThis.kakeraI18n && typeof globalThis.kakeraI18n.t === "function") {
      return globalThis.kakeraI18n.t(key, params, fallback);
    }
    return fallback !== undefined ? String(fallback) : key;
  }

  function getOptionDef(key) {
    return typeof key === "string" ? OPTION_BY_KEY.get(key) || null : null;
  }

  function getOptionsForScope(scope) {
    const s = String(scope || "").toLowerCase();
    if (s === "category" || s === "c") {
      return OPTIONS.filter((o) => o.scope === "C+T");
    }
    return OPTIONS.slice();
  }

  function validateOption(defOrKey, rawValue, translateFn) {
    const def = typeof defOrKey === "string" ? getOptionDef(defOrKey) : defOrKey;
    const t = typeof translateFn === "function" ? translateFn : defaultTranslate;
    const wrap = (res) => {
      if (res.ok) {
        return { ok: true, valid: true, value: res.value, error: null, errorKey: "", errorParams: null, message: "" };
      }
      const err = res.error || { key: "", params: null, fallback: "Invalid value" };
      const msg = err.key ? t(err.key, err.params, err.fallback) : err.fallback;
      return {
        ok: false,
        valid: false,
        value: null,
        error: err,
        errorKey: err.key,
        errorParams: err.params,
        fallback: err.fallback,
        message: msg,
      };
    };

    if (!def) {
      return wrap(V.validateValueKind("string", rawValue, {}));
    }
    if (def.format === "file_selection") {
      return wrap(V.validateFileSelection(rawValue));
    }
    if (def.format === "checksum") {
      return wrap(V.validateChecksum(rawValue));
    }
    if (def.format === "proxy_override") {
      return wrap(V.validateProxyOverride(rawValue));
    }
    if (def.format === "path") {
      const s = String(rawValue === undefined || rawValue === null ? "" : rawValue).trim();
      if (!s) return wrap({ ok: false, value: null, error: V.makeErrDesc(i18nKey("cfg.err.required"), null, "This field is required.") });
      if (V.hasControlChars(s) || V.utf8ByteLength(s) > V.MAX_STRING_BYTES) {
        return wrap({ ok: false, value: null, error: V.makeErrDesc(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.") });
      }
      if (V.hasDotDotSegment(s)) {
        return wrap({ ok: false, value: null, error: V.makeErrDesc(i18nKey("taskOpt.err.invalidPath"), null, "Path must not contain '..' segments.") });
      }
      return wrap({ ok: true, value: s, error: null });
    }
    if (def.format === "relpath") {
      const s = String(rawValue === undefined || rawValue === null ? "" : rawValue).trim();
      if (!s) return wrap({ ok: false, value: null, error: V.makeErrDesc(i18nKey("cfg.err.required"), null, "This field is required.") });
      if (V.hasControlChars(s) || V.utf8ByteLength(s) > V.MAX_STRING_BYTES) {
        return wrap({ ok: false, value: null, error: V.makeErrDesc(i18nKey("cfg.err.controlChars"), null, "Must not contain control characters or line breaks.") });
      }
      if (V.isAbsolutePath(s) || s.startsWith("\\") || V.hasDotDotSegment(s)) {
        return wrap({ ok: false, value: null, error: V.makeErrDesc(i18nKey("taskOpt.err.invalidRelPath"), null, "Must be a relative path without '..' segments.") });
      }
      return wrap({ ok: true, value: s, error: null });
    }
    if (def.format === "http_header") {
      return wrap(V.validateHeadersText(rawValue, { allowRedactedPreserve: false }));
    }

    const hint = V.getFieldHint("download." + def.key, def.valueKind, def.redacted ? "composite" : "");
    return wrap(V.validateValueKind(def.valueKind, rawValue, hint));
  }

  function valuesEqual(defOrKey, a, b) {
    const def = typeof defOrKey === "string" ? getOptionDef(defOrKey) : defOrKey;
    if (!def) return String(a ?? "") === String(b ?? "");
    return V.valuesEqual({ key: "download." + def.key, value_kind: def.valueKind, secret_kind: def.redacted ? "composite" : "" }, a, b);
  }

  // Builds an RFC 7396 PATCH payload (null = clear override to inherited, untouched keys & untouched [REDACTED] omitted).
  function buildPatchPayload(originalOverrides, draftMap, clearedSet) {
    const orig = originalOverrides && typeof originalOverrides === "object" ? originalOverrides : {};
    const cleared = clearedSet instanceof Set ? clearedSet : new Set();
    const patch = {};
    const errors = new Map();

    for (const key of cleared) {
      if (Object.prototype.hasOwnProperty.call(orig, key)) {
        patch[key] = null;
      }
    }

    if (draftMap && typeof draftMap.entries === "function") {
      for (const [key, rawVal] of draftMap.entries()) {
        if (cleared.has(key)) continue;
        const def = getOptionDef(key);
        if (!def) continue;
        const check = validateOption(def, rawVal);
        if (!check.ok) {
          errors.set(key, check.error);
          continue;
        }
        if (Object.prototype.hasOwnProperty.call(orig, key) && valuesEqual(def, check.value, orig[key])) {
          continue;
        }
        patch[key] = check.value;
      }
    }

    return { ok: errors.size === 0, patch, errors };
  }

  function buildOptionField(def, initialValue, opts) {
    const cfg = opts || {};
    const t = typeof cfg.t === "function" ? cfg.t : defaultTranslate;
    const rawPrefix = cfg.idPrefix ? String(cfg.idPrefix) : "task-opt-";
    const idPrefix = rawPrefix.endsWith("-") ? rawPrefix : rawPrefix + "-";
    const fieldId = idPrefix + def.key;
    const hintId = fieldId + "-hint";
    const errId = fieldId + "-err";

    const wrap = document.createElement("div");
    wrap.className = "field opt-field";
    wrap.setAttribute("data-option-key", def.key);
    if (cfg.disabled) wrap.classList.add("field-readonly");

    if (!cfg.hideHeader) {
      const labelRow = document.createElement("div");
      labelRow.className = "field-label-row";
      const labelEl = document.createElement("label");
      labelEl.className = "field-label";
      labelEl.setAttribute("for", fieldId);
      labelEl.textContent = t(def.labelKey, null, def.key);
      labelRow.appendChild(labelEl);

      const tagRow = document.createElement("span");
      tagRow.className = "chip-group";
      const keyTag = document.createElement("code");
      keyTag.className = "field-key-tag";
      keyTag.textContent = def.key;
      tagRow.appendChild(keyTag);

      if (def.redacted) {
        const redChip = document.createElement("span");
        redChip.className = "chip chip-warn";
        redChip.textContent = t("taskOpt.redactedHint", null, "Redacted on read");
        tagRow.appendChild(redChip);
      }
      labelRow.appendChild(tagRow);
      wrap.appendChild(labelRow);
    }

    let control;
    if (def.valueKind === "bool") {
      control = document.createElement("select");
      control.id = fieldId;
      control.className = "select-control";
      const hasEmpty = initialValue === undefined || initialValue === null || initialValue === "";
      if (hasEmpty || cfg.allowInherit) {
        const inheritOpt = document.createElement("option");
        inheritOpt.value = "";
        inheritOpt.textContent = t("taskOpt.boolInherit", null, "Default (inherit)");
        control.appendChild(inheritOpt);
      }
      const trueOpt = document.createElement("option");
      trueOpt.value = "true";
      trueOpt.textContent = t("cfg.boolTrue", null, "Enabled (true)");
      const falseOpt = document.createElement("option");
      falseOpt.value = "false";
      falseOpt.textContent = t("cfg.boolFalse", null, "Disabled (false)");
      control.append(trueOpt, falseOpt);
      if (initialValue === true || initialValue === "true") control.value = "true";
      else if (initialValue === false || initialValue === "false") control.value = "false";
      else control.value = "";
    } else if (def.valueKind === "string_slice") {
      control = document.createElement("textarea");
      control.id = fieldId;
      control.rows = 3;
      control.spellcheck = false;
      control.placeholder = t("cfg.headerPlaceholder", null, "Header-Name: value (one per line)");
      control.value = Array.isArray(initialValue)
        ? initialValue.join("\n")
        : initialValue !== undefined && initialValue !== null
          ? String(initialValue)
          : "";
    } else {
      control = document.createElement("input");
      control.id = fieldId;
      control.autocomplete = "off";
      control.spellcheck = false;
      control.setAttribute("autocorrect", "off");
      control.setAttribute("autocapitalize", "none");
      if (def.valueKind === "int" || def.valueKind === "float") {
        control.type = "number";
        control.step = def.valueKind === "int" ? "1" : "any";
        control.inputMode = def.valueKind === "int" ? "numeric" : "decimal";
        if (typeof def.min === "number") control.min = String(def.min);
        if (typeof def.max === "number") control.max = String(def.max);
        control.addEventListener(
          "wheel",
          (ev) => {
            if (document.activeElement === control) ev.preventDefault();
          },
          { passive: false }
        );
      } else {
        control.type = "text";
      }
      if (def.placeholder) control.placeholder = def.placeholder;
      control.value = initialValue !== undefined && initialValue !== null ? String(initialValue) : "";
    }

    control.setAttribute("aria-invalid", "false");
    if (!cfg.hideHeader) control.setAttribute("aria-describedby", hintId);
    if (cfg.disabled) control.disabled = true;
    wrap.appendChild(control);

    if (!cfg.hideHeader) {
      const hintEl = document.createElement("div");
      hintEl.id = hintId;
      hintEl.className = "field-hint";
      hintEl.textContent = t(def.descKey, null, "");
      wrap.appendChild(hintEl);
    }

    const disabledEl = document.createElement("div");
    disabledEl.className = "field-disabled-note" + (cfg.disabled && cfg.disabledReason ? "" : " hidden");
    disabledEl.textContent = cfg.disabledReason || "";
    wrap.appendChild(disabledEl);

    const errorEl = document.createElement("div");
    errorEl.id = errId;
    errorEl.className = "field-error hidden";
    wrap.appendChild(errorEl);

    function syncDescribedBy(hasErr) {
      const ids = [];
      if (!cfg.hideHeader) ids.push(hintId);
      if (hasErr) ids.push(errId);
      if (ids.length > 0) control.setAttribute("aria-describedby", ids.join(" "));
      else control.removeAttribute("aria-describedby");
    }

    function setError(msg) {
      if (msg) {
        errorEl.textContent = msg;
        errorEl.classList.remove("hidden");
        control.classList.add("field-invalid");
        control.setAttribute("aria-invalid", "true");
        syncDescribedBy(true);
      } else {
        errorEl.textContent = "";
        errorEl.classList.add("hidden");
        control.classList.remove("field-invalid");
        control.setAttribute("aria-invalid", "false");
        syncDescribedBy(false);
      }
    }

    function setDisabled(flag, reason) {
      control.disabled = Boolean(flag);
      wrap.classList.toggle("field-readonly", Boolean(flag));
      if (flag && reason) {
        disabledEl.textContent = reason;
        disabledEl.classList.remove("hidden");
      } else {
        disabledEl.textContent = "";
        disabledEl.classList.add("hidden");
      }
    }

    function setValue(val) {
      if (def.valueKind === "string_slice" && Array.isArray(val)) {
        control.value = val.join("\n");
      } else if (def.valueKind === "bool") {
        if (val === true || val === "true") control.value = "true";
        else if (val === false || val === "false") control.value = "false";
        else control.value = "";
      } else {
        control.value = val !== undefined && val !== null ? String(val) : "";
      }
      setError("");
    }

    const emptyAllowed = Boolean(cfg.allowInherit || cfg.optional || initialValue === "" || initialValue === undefined || initialValue === null);

    function runCheck(showErrors) {
      const val = control.value;
      const res = val === "" && emptyAllowed ? { ok: true, valid: true, value: "", message: "" } : validateOption(def, val, t);
      if (!res.ok) {
        if (showErrors) setError(res.message);
      } else {
        setError("");
      }
      return res;
    }

    let hasBlurred = false;
    const evName = def.valueKind === "bool" ? "change" : "input";
    control.addEventListener(evName, () => {
      const res = runCheck(hasBlurred || def.valueKind === "bool");
      if (typeof cfg.onChange === "function") {
        cfg.onChange(def.key, control.value, res);
      }
    });
    if (def.valueKind !== "bool") {
      control.addEventListener("blur", () => {
        hasBlurred = true;
        runCheck(true);
      });
    }

    wrap.el = wrap;
    wrap.input = control;
    wrap.errorEl = errorEl;
    wrap.getValue = () => control.value;
    wrap.setValue = setValue;
    wrap.setError = setError;
    wrap.setDisabled = setDisabled;
    return wrap;
  }

  globalThis.kakeraTaskOptions = Object.freeze({
    CATEGORIES,
    OPTIONS,
    TASK_OPTION_KEYS,
    CATEGORY_OPTION_KEYS,
    getOptionDef,
    getOptionsForScope,
    validateOption,
    valuesEqual,
    buildPatchPayload,
    buildOptionField,
  });
})();
