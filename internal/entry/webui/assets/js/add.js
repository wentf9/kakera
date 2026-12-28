(() => {
  "use strict";

  const kakera = globalThis.kakera;
  if (!kakera) return;

  const TABS = Object.freeze({
    URI: "uri",
    TORRENT: "torrent",
    METALINK: "metalink",
  });

  const MAX_BODY_BYTES = 4 * 1024 * 1024;
  const BODY_RESERVE_BYTES = 65536;
  const MAX_TORRENT_RAW_BYTES = Math.floor(((MAX_BODY_BYTES - BODY_RESERVE_BYTES) * 3) / 4);
  const MAX_METALINK_RAW_BYTES = MAX_TORRENT_RAW_BYTES;

  const QUICK_OPTION_KEYS = new Set([
    "out",
    "dir",
    "split",
    "max_download_limit",
    "proxy_override",
    "seed_time",
    "select_file",
  ]);

  const formState = {
    open: false,
    activeTab: TABS.URI,
    submitting: false,
    advancedOpen: false,
    urisText: "",
    mirrorsMode: false,
    paused: false,
    position: "",
    category: "",
    tags: [],
    tagInput: "",
    torrentFile: null,
    torrentBase64: "",
    webSeedsText: "",
    metalinkFile: null,
    metalinkBase64: "",
    quickOpts: {
      out: "",
      dir: "",
      split: "",
      max_download_limit: "",
      proxy_override: "",
      seed_time: "",
      select_file: "",
    },
    advancedOpts: {},
    error: null,
  };

  let panelEl = null;
  let btnOpen = null;
  let unsubTaxonomy = null;
  let unsubSessionReset = null;

  function t(key, params, fallback) {
    return kakera.t(key, params, fallback);
  }

  function i18nKey(key) {
    return typeof kakera.i18nKey === "function" ? kakera.i18nKey(key) : key;
  }

  function getTaskOptions() {
    return globalThis.kakeraTaskOptions || null;
  }

  function getValidators() {
    return globalThis.kakeraConfigValidators || null;
  }

  function makeEl(tag, className, text) {
    const el = document.createElement(tag);
    if (className) el.className = className;
    if (text !== undefined && text !== null) el.textContent = String(text);
    return el;
  }

  function readFileAsBase64(file) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => {
        const result = String(reader.result || "");
        const commaIdx = result.indexOf(",");
        resolve(commaIdx >= 0 ? result.slice(commaIdx + 1) : result);
      };
      reader.onerror = () => reject(reader.error || new Error("File read failed"));
      reader.readAsDataURL(file);
    });
  }

  function parseLines(raw) {
    return String(raw || "")
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter(Boolean);
  }

  function getAdvancedDefs() {
    const to = getTaskOptions();
    if (!to || typeof to.getOptionsForScope !== "function") return [];
    const all = to.getOptionsForScope("task");
    if (!Array.isArray(all)) return [];
    return all.filter((def) => def && def.key && !QUICK_OPTION_KEYS.has(def.key));
  }

  function countAdvancedSet() {
    const defs = getAdvancedDefs();
    let count = 0;
    for (let i = 0; i < defs.length; i++) {
      const val = formState.advancedOpts[defs[i].key];
      if (val !== undefined && val !== null && String(val).trim() !== "") {
        count++;
      }
    }
    return count;
  }

  function resetFormState() {
    formState.activeTab = TABS.URI;
    formState.submitting = false;
    formState.advancedOpen = false;
    formState.urisText = "";
    formState.mirrorsMode = false;
    formState.paused = false;
    formState.position = "";
    formState.category = "";
    formState.tags = [];
    formState.tagInput = "";
    formState.torrentFile = null;
    formState.torrentBase64 = "";
    formState.webSeedsText = "";
    formState.metalinkFile = null;
    formState.metalinkBase64 = "";
    formState.quickOpts = {
      out: "",
      dir: "",
      split: "",
      max_download_limit: "",
      proxy_override: "",
      seed_time: "",
      select_file: "",
    };
    formState.advancedOpts = {};
    formState.error = null;
  }

  function openPanel() {
    formState.open = true;
    formState.error = null;
    if (panelEl) {
      panelEl.classList.remove("hidden");
      renderPanel();
      const firstInput = panelEl.querySelector("textarea, input:not([type='file'])");
      if (firstInput && typeof firstInput.focus === "function") {
        firstInput.focus();
      }
    }
  }

  function closePanel() {
    formState.open = false;
    formState.error = null;
    if (panelEl) {
      panelEl.classList.add("hidden");
    }
  }

  function extractValidationErrorDescriptor(res, fallback) {
    const fb = fallback || "Invalid value";
    if (!res || typeof res !== "object") return fb;
    if (res.error && typeof res.error === "object") {
      if (res.error.key) {
        return {
          key: res.error.key,
          params: res.error.params || null,
          fallback: res.error.fallback || fb,
        };
      }
      if (typeof res.error.fallback === "string" && res.error.fallback) {
        return res.error.fallback;
      }
    }
    if (res.errorKey) {
      return {
        key: res.errorKey,
        params: res.errorParams || null,
        fallback: res.fallback || fb,
      };
    }
    if (typeof res.message === "string" && res.message.trim()) return res.message;
    if (typeof res.error === "string" && res.error) return res.error;
    if (typeof res.fallback === "string" && res.fallback) return res.fallback;
    return fb;
  }

  function taxonomyErrorDescriptor(res) {
    if (res && res.errorKey) {
      return {
        key: res.errorKey,
        params: res.errorParams || null,
        fallback: res.fallback || res.errorKey,
      };
    }
    if (kakera.taxonomy && typeof kakera.taxonomy.formatValidationError === "function") {
      return kakera.taxonomy.formatValidationError(res);
    }
    return String((res && res.fallback) || "");
  }

  function renderErrorDescriptor(desc) {
    if (!desc) return "";
    if (typeof desc === "string") return desc;
    const params = desc.params ? Object.assign({}, desc.params) : {};
    if (desc.nestedMessage) {
      params.message = renderErrorDescriptor(desc.nestedMessage);
    } else if (desc.err && params.message === undefined) {
      params.message = typeof kakera.formatErrorDetail === "function"
        ? kakera.formatErrorDetail(desc.err)
        : String((desc.err && desc.err.message) || desc.err || "");
    }
    const normalized = {
      key: desc.key,
      params,
      fallback: desc.fallback,
    };
    if (typeof kakera.renderMessage === "function") {
      return kakera.renderMessage(normalized);
    }
    if (desc.key) {
      return t(desc.key, params, desc.fallback !== undefined ? desc.fallback : desc.key);
    }
    return desc.fallback !== undefined ? String(desc.fallback) : "";
  }

  function validateAndBuildOptions() {
    const to = getTaskOptions();
    const validators = getValidators();
    const options = {};

    const checkAndAssign = (key, raw) => {
      const str = raw === undefined || raw === null ? "" : String(raw);
      const trimmed = str.trim();
      if (!trimmed) return null;

      if (to && typeof to.validateOption === "function") {
        const res = to.validateOption(key, key === "header" ? str : trimmed, t);
        if (res && !res.ok) {
          return {
            key: i18nKey("addPanel.invalidOption"),
            params: { key },
            nestedMessage: extractValidationErrorDescriptor(res, "Invalid value"),
            fallback: "Invalid value for {key}: {message}",
          };
        }
        options[key] = res && res.value !== undefined ? res.value : trimmed;
        return null;
      }

      if (key === "select_file" && validators && typeof validators.validateFileSelection === "function") {
        const res = validators.validateFileSelection(trimmed);
        if (!res.ok) {
          return {
            key: i18nKey("addPanel.invalidOption"),
            params: { key },
            nestedMessage: extractValidationErrorDescriptor(res, "Invalid selection"),
            fallback: "Invalid value for {key}: {message}",
          };
        }
      }
      if (key === "proxy_override" && validators && typeof validators.validateProxyOverride === "function") {
        const res = validators.validateProxyOverride(trimmed);
        if (!res.ok) {
          return {
            key: i18nKey("addPanel.invalidOption"),
            params: { key },
            nestedMessage: extractValidationErrorDescriptor(res, "Invalid proxy"),
            fallback: "Invalid value for {key}: {message}",
          };
        }
      }
      if (key === "seed_time" && validators && typeof validators.validateSeedTime === "function") {
        const res = validators.validateSeedTime(trimmed);
        if (!res.ok) {
          return {
            key: i18nKey("addPanel.invalidOption"),
            params: { key },
            nestedMessage: extractValidationErrorDescriptor(res, "Invalid seed time"),
            fallback: "Invalid value for {key}: {message}",
          };
        }
      }
      if (key === "split") {
        const n = Number.parseInt(trimmed, 10);
        if (!Number.isFinite(n) || n < 1 || String(n) !== trimmed) {
          return {
            key: i18nKey("addPanel.invalidOption"),
            params: { key, message: "Must be a positive integer" },
            fallback: "Invalid value for {key}: {message}",
          };
        }
        options[key] = n;
        return null;
      }
      if (key === "header") {
        options[key] = parseLines(str);
        return null;
      }
      options[key] = trimmed;
      return null;
    };

    const quickKeys = Object.keys(formState.quickOpts);
    for (let i = 0; i < quickKeys.length; i++) {
      const key = quickKeys[i];
      if (key === "out" && formState.activeTab !== TABS.URI) continue;
      if (key === "select_file" && formState.activeTab === TABS.URI) continue;
      const err = checkAndAssign(key, formState.quickOpts[key]);
      if (err) return { ok: false, error: err };
    }

    const advDefs = getAdvancedDefs();
    for (let i = 0; i < advDefs.length; i++) {
      const key = advDefs[i].key;
      const err = checkAndAssign(key, formState.advancedOpts[key]);
      if (err) return { ok: false, error: err };
    }

    return { ok: true, options };
  }

  function addTagFromInput() {
    if (!kakera.taxonomy || !formState.tagInput.trim()) return;
    const res = kakera.taxonomy.parseTagInput(formState.tagInput, formState.tags);
    if (!res.ok) {
      formState.error = taxonomyErrorDescriptor(res);
      renderPanel();
      return;
    }
    formState.tags = res.tags;
    formState.tagInput = "";
    formState.error = null;
    renderPanel();
  }

  async function handleFileSelection(file, kind) {
    if (!file) return;
    const isTorrent = kind === TABS.TORRENT;
    const maxBytes = isTorrent ? MAX_TORRENT_RAW_BYTES : MAX_METALINK_RAW_BYTES;

    if (file.size <= 0) {
      formState.error = isTorrent
        ? { key: i18nKey("addPanel.torrentEmpty"), fallback: "The selected .torrent file is empty." }
        : { key: i18nKey("addPanel.metalinkEmpty"), fallback: "The selected Metalink file is empty." };
      renderPanel();
      return;
    }
    if (file.size > maxBytes) {
      formState.error = isTorrent
        ? {
            key: i18nKey("addPanel.torrentTooLarge"),
            params: { maxSize: kakera.formatBytes(maxBytes), size: kakera.formatBytes(file.size) },
            fallback: "File too large.",
          }
        : {
            key: i18nKey("addPanel.metalinkTooLarge"),
            params: { maxSize: kakera.formatBytes(maxBytes), size: kakera.formatBytes(file.size) },
            fallback: "File too large.",
          };
      renderPanel();
      return;
    }
    try {
      const b64 = await readFileAsBase64(file);
      if (isTorrent) {
        formState.torrentFile = { name: file.name, size: file.size };
        formState.torrentBase64 = b64;
      } else {
        formState.metalinkFile = { name: file.name, size: file.size };
        formState.metalinkBase64 = b64;
      }
      formState.error = null;
      renderPanel();
    } catch (err) {
      formState.error = isTorrent
        ? { key: i18nKey("addPanel.torrentReadError"), err, fallback: "Failed to read .torrent file." }
        : { key: i18nKey("addPanel.metalinkReadError"), err, fallback: "Failed to read Metalink file." };
      renderPanel();
    }
  }

  async function handleSubmit(ev) {
    ev.preventDefault();
    if (formState.submitting) return;

    if (formState.tagInput.trim() && kakera.taxonomy) {
      const tagRes = kakera.taxonomy.parseTagInput(formState.tagInput, formState.tags);
      if (!tagRes.ok) {
        formState.error = taxonomyErrorDescriptor(tagRes);
        renderPanel();
        return;
      }
      formState.tags = tagRes.tags;
      formState.tagInput = "";
    }

    let positionVal;
    const posTrim = formState.position.trim();
    if (posTrim !== "") {
      if (!/^\d+$/.test(posTrim)) {
        formState.error = { key: i18nKey("addPanel.invalidPosition"), fallback: "Queue position must be a non-negative integer." };
        renderPanel();
        return;
      }
      positionVal = Number.parseInt(posTrim, 10);
    }

    const optRes = validateAndBuildOptions();
    if (!optRes.ok) {
      formState.error = optRes.error;
      renderPanel();
      return;
    }

    const basePayload = {};
    if (formState.paused) basePayload.paused = true;
    if (positionVal !== undefined) basePayload.position = positionVal;
    if (formState.category) basePayload.category = formState.category;
    if (formState.tags.length > 0) basePayload.tags = formState.tags.slice();
    if (Object.keys(optRes.options).length > 0) basePayload.options = optRes.options;

    formState.submitting = true;
    formState.error = null;
    renderPanel();

    try {
      let addedCount = 0;

      if (formState.activeTab === TABS.URI) {
        const lines = parseLines(formState.urisText);
        if (lines.length === 0) {
          formState.submitting = false;
          formState.error = { key: i18nKey("error.emptyUri"), fallback: "Please enter at least one download URI." };
          renderPanel();
          return;
        }
        if (formState.mirrorsMode || lines.length === 1) {
          const payload = Object.assign({ uris: lines }, basePayload);
          await kakera.apiFetch("/kakera/api/v1/tasks", { method: "POST", body: payload, enforceBodyLimit: true });
          addedCount = 1;
        } else {
          for (let i = 0; i < lines.length; i++) {
            const payload = Object.assign({ uris: [lines[i]] }, basePayload);
            try {
              await kakera.apiFetch("/kakera/api/v1/tasks", { method: "POST", body: payload, enforceBodyLimit: true });
              addedCount += 1;
            } catch (err) {
              const remaining = lines.length - addedCount;
              formState.submitting = false;
              formState.error = addedCount > 0
                ? {
                    key: i18nKey("addPanel.partialAddFailed"),
                    params: { added: addedCount, remaining },
                    err,
                    fallback: "Partial add failed.",
                  }
                : { key: i18nKey("error.addDownloadFailed"), err, fallback: "Add download failed." };
              if (addedCount > 0) {
                kakera.refreshAll(true);
              }
              renderPanel();
              return;
            }
          }
        }
      } else if (formState.activeTab === TABS.TORRENT) {
        if (!formState.torrentBase64) {
          formState.submitting = false;
          formState.error = { key: i18nKey("addPanel.torrentMissing"), fallback: "Please select a .torrent file to upload." };
          renderPanel();
          return;
        }
        const payload = Object.assign({ torrent_base64: formState.torrentBase64 }, basePayload);
        const webSeeds = parseLines(formState.webSeedsText);
        if (webSeeds.length > 0) {
          payload.uris = webSeeds;
        }
        await kakera.apiFetch("/kakera/api/v1/tasks/torrent", { method: "POST", body: payload, enforceBodyLimit: true });
        addedCount = 1;
      } else {
        if (!formState.metalinkBase64) {
          formState.submitting = false;
          formState.error = { key: i18nKey("addPanel.metalinkMissing"), fallback: "Please select a Metalink file to upload." };
          renderPanel();
          return;
        }
        const payload = Object.assign({ metalink_base64: formState.metalinkBase64 }, basePayload);
        const resp = await kakera.apiFetch("/kakera/api/v1/tasks/metalink", { method: "POST", body: payload, enforceBodyLimit: true });
        addedCount = resp && Array.isArray(resp.items) ? resp.items.length : 1;
      }

      const wasPaused = formState.paused;
      resetFormState();
      closePanel();
      if (wasPaused) {
        kakera.showToast("addPanel.addedPausedSuccess", { count: addedCount }, "success", "Added " + addedCount + " paused download(s).");
      } else {
        kakera.showToast("addPanel.addedSuccess", { count: addedCount }, "success", "Added " + addedCount + " download(s).");
      }
      kakera.refreshAll(true);
      if (kakera.taxonomy && typeof kakera.taxonomy.refresh === "function") {
        kakera.taxonomy.refresh({ force: true }).catch(() => {});
      }
    } catch (err) {
      formState.submitting = false;
      formState.error = { key: i18nKey("error.addDownloadFailed"), err, fallback: "Add download failed: {message}" };
      renderPanel();
    }
  }

  function renderFileDropzone(kind) {
    const isTorrent = kind === TABS.TORRENT;
    const selectedFile = isTorrent ? formState.torrentFile : formState.metalinkFile;
    const maxBytes = isTorrent ? MAX_TORRENT_RAW_BYTES : MAX_METALINK_RAW_BYTES;

    const wrap = makeEl("div", "field");
    wrap.appendChild(
      makeEl(
        "label",
        "field-label",
        isTorrent
          ? t("addPanel.torrentLabel", null, "BitTorrent Metadata File (.torrent)")
          : t("addPanel.metalinkLabel", null, "Metalink Metadata File (.meta4 / .metalink)")
      )
    );

    const dropzone = makeEl("div", "dropzone");
    dropzone.id = isTorrent ? "add-torrent-dropzone" : "add-metalink-dropzone";
    dropzone.tabIndex = 0;

    const fileInput = document.createElement("input");
    fileInput.type = "file";
    fileInput.className = "sr-only";
    fileInput.accept = isTorrent ? ".torrent,application/x-bittorrent" : ".meta4,.metalink,application/metalink4+xml,application/metalink+xml";
    fileInput.disabled = formState.submitting;
    fileInput.addEventListener("change", () => {
      const f = fileInput.files && fileInput.files[0] ? fileInput.files[0] : null;
      fileInput.value = "";
      handleFileSelection(f, kind);
    });

    dropzone.addEventListener("click", (ev) => {
      if (ev.target && ev.target.closest && ev.target.closest("button")) return;
      if (!formState.submitting) fileInput.click();
    });
    dropzone.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" || ev.key === " ") {
        ev.preventDefault();
        if (!formState.submitting) fileInput.click();
      }
    });
    dropzone.addEventListener("dragover", (ev) => {
      ev.preventDefault();
      dropzone.classList.add("is-dragover");
    });
    dropzone.addEventListener("dragleave", () => {
      dropzone.classList.remove("is-dragover");
    });
    dropzone.addEventListener("drop", (ev) => {
      ev.preventDefault();
      dropzone.classList.remove("is-dragover");
      const f = ev.dataTransfer && ev.dataTransfer.files && ev.dataTransfer.files[0] ? ev.dataTransfer.files[0] : null;
      handleFileSelection(f, kind);
    });

    if (selectedFile) {
      const row = makeEl("div", "dropzone-selected");
      const selText = isTorrent
        ? t("addPanel.torrentSelected", { name: selectedFile.name, size: kakera.formatBytes(selectedFile.size) }, selectedFile.name + " (" + kakera.formatBytes(selectedFile.size) + ")")
        : t("addPanel.metalinkSelected", { name: selectedFile.name, size: kakera.formatBytes(selectedFile.size) }, selectedFile.name + " (" + kakera.formatBytes(selectedFile.size) + ")");
      row.appendChild(makeEl("span", "dropzone-filename", selText));
      const clearLabel = isTorrent
        ? t("addPanel.torrentClear", null, "Remove file")
        : t("addPanel.metalinkClear", null, "Remove file");
      const clearBtn = makeEl("button", "btn btn-ghost btn-xs", clearLabel);
      clearBtn.type = "button";
      clearBtn.disabled = formState.submitting;
      clearBtn.addEventListener("click", () => {
        if (isTorrent) {
          formState.torrentFile = null;
          formState.torrentBase64 = "";
        } else {
          formState.metalinkFile = null;
          formState.metalinkBase64 = "";
        }
        renderPanel();
      });
      row.appendChild(clearBtn);
      dropzone.append(row, fileInput);
    } else {
      dropzone.append(
        makeEl(
          "p",
          "dropzone-prompt",
          isTorrent
            ? t("addPanel.torrentDropPrompt", null, "Drop a .torrent file here or click to browse")
            : t("addPanel.metalinkDropPrompt", null, "Drop a .meta4 or .metalink file here or click to browse")
        ),
        fileInput
      );
    }

    wrap.append(
      dropzone,
      makeEl(
        "span",
        "field-hint",
        isTorrent
          ? t("addPanel.torrentSizeHint", { maxSize: kakera.formatBytes(maxBytes) }, "Maximum file size: " + kakera.formatBytes(maxBytes))
          : t("addPanel.metalinkSizeHint", { maxSize: kakera.formatBytes(maxBytes) }, "Maximum file size: " + kakera.formatBytes(maxBytes))
      )
    );
    return wrap;
  }

  function renderPanel() {
    if (!panelEl || !formState.open) return;

    const caps = kakera.state && kakera.state.capabilities ? kakera.state.capabilities : {};
    const form = makeEl("form", "add-form");
    form.noValidate = true;
    form.addEventListener("submit", handleSubmit);

    const head = makeEl("div", "panel-head");
    head.appendChild(makeEl("h2", "panel-title", t("addPanel.title", null, "Add Download")));
    const closeBtn = makeEl("button", "btn btn-ghost btn-sm", t("addPanel.close", null, "Close"));
    closeBtn.type = "button";
    closeBtn.setAttribute("aria-label", t("addPanel.closeAriaLabel", null, "Close panel"));
    closeBtn.addEventListener("click", closePanel);
    head.appendChild(closeBtn);
    form.appendChild(head);

    // Source tabs
    const tabsBar = makeEl("div", "add-tabs");
    tabsBar.setAttribute("role", "tablist");
    tabsBar.setAttribute("aria-label", t("addPanel.tabsAriaLabel", null, "Download source type"));
    const tabItems = [
      { id: TABS.URI, label: t("addPanel.tabUri", null, "URI / Multi-Protocol") },
      { id: TABS.TORRENT, label: t("addPanel.tabTorrent", null, ".torrent File") },
      { id: TABS.METALINK, label: t("addPanel.tabMetalink", null, "Metalink (.meta4)") },
    ];
    for (let i = 0; i < tabItems.length; i++) {
      const tab = tabItems[i];
      const active = formState.activeTab === tab.id;
      const btn = makeEl("button", "add-tab" + (active ? " active" : ""), tab.label);
      btn.type = "button";
      btn.setAttribute("role", "tab");
      btn.setAttribute("aria-selected", active ? "true" : "false");
      btn.setAttribute("data-add-tab", tab.id);
      btn.disabled = formState.submitting;
      btn.addEventListener("click", () => {
        formState.activeTab = tab.id;
        formState.error = null;
        renderPanel();
      });
      tabsBar.appendChild(btn);
    }
    form.appendChild(tabsBar);

    if (formState.activeTab === TABS.URI) {
      const uriField = makeEl("div", "field");
      const lbl = makeEl("label", "field-label", t("addPanel.urisLabel", null, "Download URLs or Magnet URIs (one per line)"));
      lbl.setAttribute("for", "add-uris");
      const ta = document.createElement("textarea");
      ta.id = "add-uris";
      ta.rows = 3;
      ta.spellcheck = false;
      ta.placeholder = t("addPanel.urisPlaceholder", null, "https://example.com/archive.tar.gz");
      ta.value = formState.urisText;
      ta.disabled = formState.submitting;
      ta.addEventListener("input", () => {
        formState.urisText = ta.value;
      });
      const protoHint = makeEl(
        "span",
        "field-hint",
        t("addPanel.supportedProtocols", null, "Supported: HTTP/HTTPS, Magnet, HLS (hls+http/m3u8), DASH (.mpd), FTP/FTPS, SFTP, WebDAV, S3")
      );
      uriField.append(lbl, ta, protoHint);
      form.appendChild(uriField);

      const mirrorWrap = makeEl("label", "checkbox-inline");
      const mirrorCb = document.createElement("input");
      mirrorCb.id = "add-mirrors";
      mirrorCb.type = "checkbox";
      mirrorCb.checked = formState.mirrorsMode;
      mirrorCb.disabled = formState.submitting;
      mirrorCb.addEventListener("change", () => {
        formState.mirrorsMode = mirrorCb.checked;
      });
      mirrorWrap.append(mirrorCb, makeEl("span", "", t("addPanel.mirrorsLabel", null, "Treat multiple lines as mirrors for one task")));
      form.appendChild(mirrorWrap);
    } else if (formState.activeTab === TABS.TORRENT) {
      form.appendChild(renderFileDropzone(TABS.TORRENT));

      const wsField = makeEl("div", "field");
      const wsLbl = makeEl("label", "field-label", t("addPanel.webSeedsLabel", null, "HTTP/HTTPS WebSeeds (optional, one per line)"));
      wsLbl.setAttribute("for", "add-webseeds");
      const wsTa = document.createElement("textarea");
      wsTa.id = "add-webseeds";
      wsTa.rows = 2;
      wsTa.spellcheck = false;
      wsTa.placeholder = t("addPanel.webSeedsPlaceholder", null, "https://mirror.example.com/files/");
      wsTa.value = formState.webSeedsText;
      wsTa.disabled = formState.submitting;
      wsTa.addEventListener("input", () => {
        formState.webSeedsText = wsTa.value;
      });
      wsField.append(wsLbl, wsTa);
      form.appendChild(wsField);
    } else {
      form.appendChild(renderFileDropzone(TABS.METALINK));
    }

    // Quick options grid
    const grid = makeEl("div", "add-options-grid");

    if (formState.activeTab === TABS.URI) {
      const outF = makeEl("div", "field");
      const outL = makeEl("label", "field-label", t("addPanel.outLabel", null, "Output Filename (optional)"));
      outL.setAttribute("for", "add-out");
      const outI = document.createElement("input");
      outI.id = "add-out";
      outI.type = "text";
      outI.placeholder = t("addPanel.outPlaceholder", null, "custom-name.bin");
      outI.value = formState.quickOpts.out;
      outI.disabled = formState.submitting;
      outI.addEventListener("input", () => { formState.quickOpts.out = outI.value; });
      outF.append(outL, outI);
      grid.appendChild(outF);
    } else {
      const selF = makeEl("div", "field");
      const selL = makeEl("label", "field-label", t("addPanel.metalinkSelectFileLabel", null, "Select Files (optional, 0-based: 0, 1, 2-4)"));
      selL.setAttribute("for", "add-metalink-select-file");
      const selI = document.createElement("input");
      selI.id = "add-metalink-select-file";
      selI.type = "text";
      selI.spellcheck = false;
      selI.placeholder = t("addPanel.metalinkSelectFilePlaceholder", null, "e.g. 0-2,4");
      selI.value = formState.quickOpts.select_file;
      selI.disabled = formState.submitting;
      selI.addEventListener("input", () => { formState.quickOpts.select_file = selI.value; });
      selF.append(selL, selI);
      grid.appendChild(selF);
    }

    const dirF = makeEl("div", "field");
    const dirL = makeEl("label", "field-label", t("addPanel.dirLabel", null, "Target Directory (optional)"));
    dirL.setAttribute("for", "add-dir");
    const dirI = document.createElement("input");
    dirI.id = "add-dir";
    dirI.type = "text";
    dirI.placeholder = t("addPanel.dirPlaceholder", null, "/downloads");
    dirI.value = formState.quickOpts.dir;
    dirI.disabled = formState.submitting;
    dirI.addEventListener("input", () => { formState.quickOpts.dir = dirI.value; });
    dirF.append(dirL, dirI);
    grid.appendChild(dirF);

    const splitF = makeEl("div", "field");
    const splitL = makeEl("label", "field-label", t("addPanel.splitLabel", null, "Split Connections (optional)"));
    splitL.setAttribute("for", "add-split");
    const splitI = document.createElement("input");
    splitI.id = "add-split";
    splitI.type = "number";
    splitI.min = "1";
    splitI.step = "1";
    splitI.value = formState.quickOpts.split;
    splitI.disabled = formState.submitting;
    splitI.addEventListener("wheel", (e) => e.preventDefault(), { passive: false });
    splitI.addEventListener("input", () => { formState.quickOpts.split = splitI.value; });
    splitF.append(splitL, splitI);
    grid.appendChild(splitF);

    const limF = makeEl("div", "field");
    const limL = makeEl("label", "field-label", t("addPanel.limitLabel", null, "Speed Limit (optional)"));
    limL.setAttribute("for", "add-limit");
    const limI = document.createElement("input");
    limI.id = "add-limit";
    limI.type = "text";
    limI.placeholder = t("addPanel.limitPlaceholder", null, "e.g. 10M or 500K");
    limI.value = formState.quickOpts.max_download_limit;
    limI.disabled = formState.submitting;
    limI.addEventListener("input", () => { formState.quickOpts.max_download_limit = limI.value; });
    limF.append(limL, limI);
    grid.appendChild(limF);

    const proxyF = makeEl("div", "field");
    const proxyL = makeEl("label", "field-label", t("addPanel.proxyOverrideLabel", null, "Proxy Override (optional)"));
    proxyL.setAttribute("for", "add-proxy-override");
    const proxyI = document.createElement("input");
    proxyI.id = "add-proxy-override";
    proxyI.type = "text";
    proxyI.spellcheck = false;
    proxyI.placeholder = t("addPanel.proxyOverridePlaceholder", null, "direct or http(s)/socks5://host:port");
    proxyI.value = formState.quickOpts.proxy_override;
    proxyI.disabled = formState.submitting;
    proxyI.addEventListener("input", () => { formState.quickOpts.proxy_override = proxyI.value; });
    proxyF.append(proxyL, proxyI);
    grid.appendChild(proxyF);

    const stF = makeEl("div", "field");
    const stL = makeEl("label", "field-label", t("addPanel.seedTimeLabel", null, "Seed Time (optional)"));
    stL.setAttribute("for", "add-seed-time");
    const stI = document.createElement("input");
    stI.id = "add-seed-time";
    stI.type = "text";
    stI.spellcheck = false;
    stI.placeholder = t("addPanel.seedTimePlaceholder", null, "unlimited, 0s, 60m, 2h");
    stI.value = formState.quickOpts.seed_time;
    stI.disabled = formState.submitting;
    stI.addEventListener("input", () => { formState.quickOpts.seed_time = stI.value; });
    stF.append(stL, stI);
    grid.appendChild(stF);

    const posF = makeEl("div", "field");
    const posL = makeEl("label", "field-label", t("addPanel.positionLabel", null, "Queue Position (optional)"));
    posL.setAttribute("for", "add-position");
    const posI = document.createElement("input");
    posI.id = "add-position";
    posI.type = "number";
    posI.min = "0";
    posI.step = "1";
    posI.placeholder = t("addPanel.positionPlaceholder", null, "0 = front of queue");
    posI.value = formState.position;
    posI.disabled = formState.submitting;
    posI.addEventListener("wheel", (e) => e.preventDefault(), { passive: false });
    posI.addEventListener("input", () => { formState.position = posI.value; });
    posF.append(posL, posI);
    grid.appendChild(posF);

    form.appendChild(grid);

    // Taxonomy pickers (Category & Tags)
    if (kakera.taxonomy && (caps.hasCategories || caps.hasTags)) {
      const taxRow = makeEl("div", "add-taxonomy-row");
      if (caps.hasCategories) {
        const catF = makeEl("div", "field");
        const catL = makeEl("label", "field-label", t("addPanel.categoryLabel", null, "Category (optional)"));
        catL.setAttribute("for", "add-category");
        const catSel = document.createElement("select");
        catSel.id = "add-category";
        catSel.className = "select-control";
        catSel.disabled = formState.submitting;
        const optNone = document.createElement("option");
        optNone.value = "";
        optNone.textContent = t("taxonomy.noneOption", null, "No category (global defaults)");
        catSel.appendChild(optNone);
        const cats = kakera.taxonomy.getCategories();
        for (let i = 0; i < cats.length; i++) {
          const opt = document.createElement("option");
          opt.value = cats[i].name;
          opt.textContent = cats[i].name;
          catSel.appendChild(opt);
        }
        catSel.value = formState.category;
        catSel.addEventListener("change", () => {
          formState.category = catSel.value;
          renderPanel();
        });

        const preview = makeEl("div", "add-category-preview");
        preview.id = "add-category-preview";
        if (formState.category) {
          const catObj = kakera.taxonomy.getCategory(formState.category);
          const summary = kakera.taxonomy.formatCategorySummary(catObj);
          preview.textContent = summary.length > 0
            ? summary.join(" · ")
            : t("taxonomy.inheritsDefaults", null, "Inherits global defaults");
        }
        catF.append(catL, catSel, preview);
        taxRow.appendChild(catF);
      }

      if (caps.hasTags) {
        const tagF = makeEl("div", "field");
        const tagL = makeEl("label", "field-label", t("addPanel.tagsLabel", null, "Tags (optional)"));
        tagL.setAttribute("for", "add-tags-input");
        const tagInputRow = makeEl("div", "add-tags-input-row");
        const tagI = document.createElement("input");
        tagI.id = "add-tags-input";
        tagI.type = "text";
        tagI.placeholder = t("addPanel.tagsPlaceholder", null, "Type tag and press Enter, or comma-separated...");
        tagI.value = formState.tagInput;
        tagI.disabled = formState.submitting;
        tagI.addEventListener("input", () => { formState.tagInput = tagI.value; });
        tagI.addEventListener("keydown", (ev) => {
          if (ev.key === "Enter") {
            ev.preventDefault();
            addTagFromInput();
          }
        });
        const tagAddBtn = makeEl("button", "btn btn-secondary btn-sm", t("addPanel.tagsAddBtn", null, "Add Tag"));
        tagAddBtn.type = "button";
        tagAddBtn.disabled = formState.submitting;
        tagAddBtn.addEventListener("click", addTagFromInput);
        tagInputRow.append(tagI, tagAddBtn);
        tagF.append(tagL, tagInputRow);

        if (formState.tags.length > 0) {
          const chips = makeEl("div", "chip-group");
          for (let i = 0; i < formState.tags.length; i++) {
            const tg = formState.tags[i];
            chips.appendChild(
              kakera.taxonomy.createTagChip(tg, {
                disabled: formState.submitting,
                onRemove: () => {
                  formState.tags = formState.tags.filter((x) => x !== tg);
                  renderPanel();
                },
              })
            );
          }
          tagF.appendChild(chips);
        }

        const knownTags = kakera.taxonomy.getTags().filter((tg) => !formState.tags.includes(tg.name));
        if (knownTags.length > 0) {
          const qp = makeEl("div", "chip-group add-tags-quickpick");
          qp.appendChild(makeEl("span", "field-hint", t("addPanel.tagsQuickPick", null, "Quick pick:")));
          for (let i = 0; i < Math.min(knownTags.length, 12); i++) {
            const name = knownTags[i].name;
            qp.appendChild(
              kakera.taxonomy.createTagChip(name, {
                disabled: formState.submitting,
                onClick: () => {
                  if (!formState.tags.includes(name)) {
                    formState.tags = formState.tags.concat([name]).sort();
                    renderPanel();
                  }
                },
              })
            );
          }
          tagF.appendChild(qp);
        }
        taxRow.appendChild(tagF);
      }
      form.appendChild(taxRow);
    }

    // Download later (paused)
    const pausedWrap = makeEl("label", "checkbox-inline");
    const pausedCb = document.createElement("input");
    pausedCb.id = "add-paused";
    pausedCb.type = "checkbox";
    pausedCb.checked = formState.paused;
    pausedCb.disabled = formState.submitting;
    pausedCb.addEventListener("change", () => {
      formState.paused = pausedCb.checked;
      renderPanel();
    });
    pausedWrap.append(pausedCb, makeEl("span", "", t("addPanel.downloadLater", null, "Download later (add paused)")));
    form.appendChild(pausedWrap);

    // Advanced Task Options collapsible
    const advDefs = getAdvancedDefs();
    if (advDefs.length > 0) {
      const advWrap = makeEl("div", "add-advanced-wrap");
      const advCount = countAdvancedSet();
      const advHead = makeEl("div", "add-advanced-head");
      const advToggle = makeEl(
        "button",
        "btn btn-ghost btn-sm",
        advCount > 0
          ? t("addPanel.advancedToggleCount", { count: advCount }, "Advanced Task Options (" + advCount + " set)")
          : t("addPanel.advancedToggle", null, "Advanced Task Options")
      );
      advToggle.type = "button";
      advToggle.setAttribute("aria-expanded", String(formState.advancedOpen));
      advToggle.addEventListener("click", () => {
        formState.advancedOpen = !formState.advancedOpen;
        renderPanel();
      });
      advHead.appendChild(advToggle);
      if (advCount > 0) {
        const resetBtn = makeEl("button", "btn btn-ghost btn-xs", t("addPanel.resetAdvanced", null, "Reset overrides"));
        resetBtn.type = "button";
        resetBtn.disabled = formState.submitting;
        resetBtn.addEventListener("click", () => {
          formState.advancedOpts = {};
          renderPanel();
        });
        advHead.appendChild(resetBtn);
      }
      advWrap.appendChild(advHead);

      if (formState.advancedOpen) {
        const advGrid = makeEl("div", "add-options-grid add-advanced-grid");
        for (let i = 0; i < advDefs.length; i++) {
          const def = advDefs[i];
          const key = def.key;
          const fEl = makeEl("div", "field");
          const lbl = makeEl("label", "field-label", def.labelKey ? t(def.labelKey, null, key) : key);
          lbl.setAttribute("for", "add-adv-" + key);
          const curVal = formState.advancedOpts[key] !== undefined ? String(formState.advancedOpts[key]) : "";

          if (def.valueKind === "bool") {
            const sel = document.createElement("select");
            sel.id = "add-adv-" + key;
            sel.className = "select-control";
            sel.disabled = formState.submitting;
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
            sel.value = curVal;
            sel.addEventListener("change", () => { formState.advancedOpts[key] = sel.value; });
            fEl.append(lbl, sel);
          } else if (def.valueKind === "string_slice" || key === "header") {
            const ta = document.createElement("textarea");
            ta.id = "add-adv-" + key;
            ta.rows = 2;
            ta.spellcheck = false;
            ta.placeholder = def.placeholder || t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ...");
            ta.value = curVal;
            ta.disabled = formState.submitting;
            ta.addEventListener("input", () => { formState.advancedOpts[key] = ta.value; });
            fEl.append(lbl, ta);
          } else {
            const inp = document.createElement("input");
            inp.id = "add-adv-" + key;
            inp.type = def.valueKind === "int" || def.valueKind === "float" ? "number" : "text";
            if (def.valueKind === "int") inp.step = "1";
            if (def.valueKind === "float") inp.step = "any";
            if (inp.type === "number") {
              inp.addEventListener("wheel", (e) => e.preventDefault(), { passive: false });
            }
            inp.spellcheck = false;
            inp.placeholder = def.placeholder || "";
            inp.value = curVal;
            inp.disabled = formState.submitting;
            inp.addEventListener("input", () => { formState.advancedOpts[key] = inp.value; });
            fEl.append(lbl, inp);
          }
          advGrid.appendChild(fEl);
        }
        advWrap.appendChild(advGrid);
      }
      form.appendChild(advWrap);
    }

    if (formState.error) {
      const errText = renderErrorDescriptor(formState.error);
      if (errText) {
        const errBox = makeEl("div", "alert", errText);
        errBox.setAttribute("role", "alert");
        form.appendChild(errBox);
      }
    }

    const actions = makeEl("div", "panel-actions");
    const cancelBtn = makeEl("button", "btn btn-secondary", t("addPanel.cancel", null, "Cancel"));
    cancelBtn.type = "button";
    cancelBtn.disabled = formState.submitting;
    cancelBtn.addEventListener("click", closePanel);

    const submitLabel = formState.submitting
      ? t("addPanel.submitting", null, "Adding...")
      : formState.paused
        ? t("addPanel.submitPaused", null, "Add Paused")
        : t("addPanel.submit", null, "Start Download");
    const submitBtn = makeEl("button", "btn btn-primary", submitLabel);
    submitBtn.id = "btn-add-submit";
    submitBtn.type = "submit";
    submitBtn.disabled = formState.submitting;

    actions.append(cancelBtn, submitBtn);
    form.appendChild(actions);

    panelEl.replaceChildren(form);
  }

  function mount() {
    panelEl = document.getElementById("add-panel");
    btnOpen = document.getElementById("btn-add-open");
    if (btnOpen) {
      btnOpen.addEventListener("click", () => {
        if (formState.open) {
          closePanel();
        } else {
          if (kakera.state.activeView !== "tasks") {
            kakera.navigate("tasks");
          }
          openPanel();
        }
      });
    }
    if (kakera.bus && typeof kakera.bus.on === "function") {
      if (unsubTaxonomy) unsubTaxonomy();
      if (unsubSessionReset) unsubSessionReset();
      unsubTaxonomy = kakera.bus.on("taxonomy:changed", () => {
        if (formState.open) renderPanel();
      });
      unsubSessionReset = kakera.bus.on("session:reset", () => {
        resetFormState();
        closePanel();
      });
    }
  }

  function onLocaleChange() {
    if (formState.open) renderPanel();
  }

  kakera.register("add", {
    mount,
    onLocaleChange,
    open: openPanel,
    close: closePanel,
  });
})();
