(() => {
  "use strict";

  const kakera = window.kakera;
  if (!kakera || typeof kakera.register !== "function") {
    return;
  }

  const MIB = 1024 * 1024;
  const DEFAULT_MAX_RPC_BODY_BYTES = 4 * MIB;
  const RPC_ENVELOPE_RESERVE_BYTES = 65536;
  const BASE64_RAW_TO_ENCODED_RATIO = 3 / 4;
  const MAX_TORRENT_RAW_BYTES = Math.floor((DEFAULT_MAX_RPC_BODY_BYTES - RPC_ENVELOPE_RESERVE_BYTES) * BASE64_RAW_TO_ENCODED_RATIO);
  const MAX_METALINK_RAW_BYTES = 2 * MIB;
  const BASIC_OPTION_KEYS = new Set(["out", "dir", "split", "max-download-limit"]);
  const ADD_TAB = Object.freeze({ URI: "uri", TORRENT: "torrent", METALINK: "metalink" });

  function getMaxRpcBodyBytes() {
    if (typeof kakera.MAX_RPC_BODY_BYTES === "number" && kakera.MAX_RPC_BODY_BYTES > RPC_ENVELOPE_RESERVE_BYTES) {
      return kakera.MAX_RPC_BODY_BYTES;
    }
    return DEFAULT_MAX_RPC_BODY_BYTES;
  }

  function getMaxTorrentRawBytes() {
    const maxBody = getMaxRpcBodyBytes();
    if (maxBody === DEFAULT_MAX_RPC_BODY_BYTES) {
      return MAX_TORRENT_RAW_BYTES;
    }
    return Math.floor((maxBody - RPC_ENVELOPE_RESERVE_BYTES) * BASE64_RAW_TO_ENCODED_RATIO);
  }

  function formatTorrentMaxSize() {
    return (getMaxTorrentRawBytes() / MIB).toFixed(2) + " MiB";
  }

  function getMaxMetalinkRawBytes() {
    return Math.min(MAX_METALINK_RAW_BYTES, getMaxTorrentRawBytes());
  }

  function formatMetalinkMaxSize() {
    const mib = getMaxMetalinkRawBytes() / MIB;
    return (Number.isInteger(mib) ? String(mib) : mib.toFixed(2)) + " MiB";
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(str).length;
    }
    return str.length;
  }

  function estimateRpcPayloadBytes(method, params) {
    const callParams = Array.isArray(params) ? params.slice() : [];
    const secret = kakera.state && kakera.state.secret ? String(kakera.state.secret) : "";
    if (secret && String(method).startsWith("aria2.")) {
      callParams.unshift("token:" + secret);
    }
    const envelope = {
      jsonrpc: "2.0",
      id: "ag-999999999",
      method: method,
      params: callParams,
    };
    return utf8ByteLength(JSON.stringify(envelope));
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

  function makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes) {
    const sizeText = formatBytes(payloadBytes);
    const maxText = formatBytes(maxBodyBytes);
    return makeLocalizedError(
      "error.rpcBodyTooLarge",
      { size: sizeText, max: maxText },
      "Request payload (" + sizeText + ") exceeds the " + maxText + " JSON-RPC body limit."
    );
  }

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

  const uiState = {
    activeTab: ADD_TAB.URI,
    advancedOpen: false,
    submitting: false,
    torrentFile: null,
    metalinkFile: null,
    selectedCategory: "",
    selectedTags: [],
    tagError: "",
    editedAdvancedValuesByKey: new Map(),
    advancedFieldHandlesByKey: new Map(),
    unsubOpen: null,
    unsubClose: null,
    unsubTaxonomy: null,
  };

  const dom = {
    panel: null,
    title: null,
    btnClose: null,
    tabsBar: null,
    tabUri: null,
    tabTorrent: null,
    tabMetalink: null,
    form: null,
    paneUri: null,
    protoHints: null,
    urisLabel: null,
    uris: null,
    mirrors: null,
    mirrorsText: null,
    paneTorrent: null,
    torrentLabel: null,
    dropzone: null,
    dropPrompt: null,
    dropHint: null,
    torrentInput: null,
    torrentFileBar: null,
    torrentFileName: null,
    btnTorrentClear: null,
    webSeedsLabel: null,
    webSeeds: null,
    paneMetalink: null,
    metalinkLabel: null,
    metalinkDropzone: null,
    metalinkDropPrompt: null,
    metalinkDropHint: null,
    metalinkInput: null,
    metalinkFileBar: null,
    metalinkFileName: null,
    btnMetalinkClear: null,
    metalinkSelectFileLabel: null,
    metalinkSelectFile: null,
    taxonomyRow: null,
    categoryField: null,
    categoryLabel: null,
    categorySelect: null,
    categoryPreview: null,
    tagsField: null,
    tagsLabel: null,
    tagsSelectedWrap: null,
    tagsInput: null,
    btnAddTag: null,
    tagsError: null,
    tagsQuickPickWrap: null,
    tagsQuickPickLabel: null,
    tagsQuickPickChips: null,
    outField: null,
    outLabel: null,
    out: null,
    dirLabel: null,
    dir: null,
    splitLabel: null,
    split: null,
    limitLabel: null,
    limit: null,
    positionLabel: null,
    position: null,
    advancedToggle: null,
    advancedToggleLabel: null,
    advancedChevron: null,
    btnResetAdvanced: null,
    advancedBody: null,
    pauseLater: null,
    pauseLaterText: null,
    btnCancel: null,
    btnSubmit: null,
  };

  function getSchema() {
    return window.kakeraOptionsSchema || null;
  }

  function hasApiV2() {
    return Boolean(kakera.state && kakera.state.capabilities && kakera.state.capabilities.apiV2);
  }

  function hasCategoriesCap() {
    return Boolean(kakera.taxonomy && typeof kakera.taxonomy.hasCategories === "function" && kakera.taxonomy.hasCategories());
  }

  function hasTagsCap() {
    return Boolean(kakera.taxonomy && typeof kakera.taxonomy.hasTags === "function" && kakera.taxonomy.hasTags());
  }

  function renderCategoryPreview() {
    if (!dom.categoryPreview) return;
    if (!uiState.selectedCategory || !kakera.taxonomy) {
      dom.categoryPreview.textContent = "";
      dom.categoryPreview.classList.add("hidden");
      return;
    }
    const cat = kakera.taxonomy.getCategory(uiState.selectedCategory);
    if (!cat) {
      dom.categoryPreview.textContent = "";
      dom.categoryPreview.classList.add("hidden");
      return;
    }
    const parts = kakera.taxonomy.formatCategorySummary(cat);
    dom.categoryPreview.textContent = parts.length > 0
      ? parts.join("  •  ")
      : t("taxonomy.inheritsDefaults", null, "Inherits global defaults");
    dom.categoryPreview.classList.remove("hidden");
  }

  function renderSelectedTagsChips() {
    if (!dom.tagsSelectedWrap || !kakera.taxonomy) return;
    const frag = document.createDocumentFragment();
    for (const tg of uiState.selectedTags) {
      frag.appendChild(
        kakera.taxonomy.createTagChip(tg, {
          onRemove: () => {
            uiState.selectedTags = uiState.selectedTags.filter((item) => item !== tg);
            renderSelectedTagsChips();
            renderQuickPickTags();
          },
        })
      );
    }
    dom.tagsSelectedWrap.replaceChildren(frag);
    dom.tagsSelectedWrap.classList.toggle("hidden", uiState.selectedTags.length === 0);
  }

  function renderQuickPickTags() {
    if (!dom.tagsQuickPickWrap || !dom.tagsQuickPickChips || !kakera.taxonomy) return;
    const allTags = kakera.taxonomy.getTags();
    if (allTags.length === 0) {
      dom.tagsQuickPickWrap.classList.add("hidden");
      dom.tagsQuickPickChips.replaceChildren();
      return;
    }
    const selectedSet = new Set(uiState.selectedTags);
    const frag = document.createDocumentFragment();
    for (const item of allTags) {
      if (!item || !item.name) continue;
      const name = String(item.name);
      const active = selectedSet.has(name);
      frag.appendChild(
        kakera.taxonomy.createTagChip(name, {
          active: active,
          count: typeof item.task_count === "number" ? item.task_count : undefined,
          ariaPressed: active,
          onClick: () => {
            if (selectedSet.has(name)) {
              uiState.selectedTags = uiState.selectedTags.filter((tg) => tg !== name);
            } else {
              const check = kakera.taxonomy.parseTagInput(name, uiState.selectedTags);
              if (!check.ok) {
                setTagInputError(kakera.taxonomy.formatValidationError(check));
                return;
              }
              uiState.selectedTags = check.tags;
            }
            setTagInputError("");
            renderSelectedTagsChips();
            renderQuickPickTags();
          },
        })
      );
    }
    dom.tagsQuickPickChips.replaceChildren(frag);
    dom.tagsQuickPickWrap.classList.remove("hidden");
  }

  function setTagInputError(msg) {
    uiState.tagError = msg ? String(msg) : "";
    if (!dom.tagsError) return;
    dom.tagsError.textContent = uiState.tagError;
    dom.tagsError.classList.toggle("hidden", !uiState.tagError);
  }

  function commitTagsFromInput() {
    if (!dom.tagsInput || !kakera.taxonomy) return true;
    const raw = dom.tagsInput.value;
    if (!raw.trim()) {
      setTagInputError("");
      return true;
    }
    const parsed = kakera.taxonomy.parseTagInput(raw, uiState.selectedTags);
    if (!parsed.ok) {
      setTagInputError(kakera.taxonomy.formatValidationError(parsed));
      return false;
    }
    uiState.selectedTags = parsed.tags;
    dom.tagsInput.value = "";
    setTagInputError("");
    renderSelectedTagsChips();
    renderQuickPickTags();
    return true;
  }

  function renderTaxonomyControls() {
    if (!dom.taxonomyRow) return;
    const catsEnabled = hasCategoriesCap();
    const tagsEnabled = hasTagsCap();
    const showRow = catsEnabled || tagsEnabled;
    dom.taxonomyRow.classList.toggle("hidden", !showRow);

    if (dom.categoryField && dom.categorySelect) {
      dom.categoryField.classList.toggle("hidden", !catsEnabled);
      if (catsEnabled && kakera.taxonomy) {
        const categories = kakera.taxonomy.getCategories();
        const names = new Set();
        const sigParts = [t("taxonomy.noneOption", null, "No category (global defaults)")];
        for (const cat of categories) {
          if (!cat || !cat.name) continue;
          const name = String(cat.name);
          names.add(name);
          sigParts.push(name);
        }
        const nextSig = sigParts.join("\u0000");
        if (uiState.selectedCategory && !names.has(uiState.selectedCategory)) {
          uiState.selectedCategory = "";
        }
        if (dom.categorySelect.dataset.catSig !== nextSig && document.activeElement !== dom.categorySelect) {
          const frag = document.createDocumentFragment();
          const noneOpt = document.createElement("option");
          noneOpt.value = "";
          noneOpt.textContent = sigParts[0];
          frag.appendChild(noneOpt);
          for (const cat of categories) {
            if (!cat || !cat.name) continue;
            const name = String(cat.name);
            const opt = document.createElement("option");
            opt.value = name;
            opt.textContent = name;
            frag.appendChild(opt);
          }
          dom.categorySelect.replaceChildren(frag);
          dom.categorySelect.dataset.catSig = nextSig;
        }
        dom.categorySelect.value = uiState.selectedCategory;
        renderCategoryPreview();
      } else {
        uiState.selectedCategory = "";
        renderCategoryPreview();
      }
    }

    if (dom.tagsField) {
      dom.tagsField.classList.toggle("hidden", !tagsEnabled);
      if (tagsEnabled) {
        renderSelectedTagsChips();
        renderQuickPickTags();
      } else {
        uiState.selectedTags = [];
        setTagInputError("");
      }
    }
  }

  function formatBytes(bytes) {
    if (typeof kakera.formatBytes === "function") {
      return kakera.formatBytes(bytes);
    }
    return String(bytes) + " B";
  }

  function formatErrorDetail(err) {
    if (typeof kakera.formatErrorDetail === "function") {
      return kakera.formatErrorDetail(err);
    }
    return err && err.message ? String(err.message) : "Unknown error";
  }

  function parseLines(raw) {
    return String(raw || "")
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter(Boolean);
  }

  // Chunked to avoid call-stack overflow on large buffers in String.fromCharCode.
  function arrayBufferToBase64(buffer) {
    const bytes = new Uint8Array(buffer);
    const chunkSize = 0x8000;
    const chunks = [];
    for (let offset = 0; offset < bytes.length; offset += chunkSize) {
      const end = Math.min(offset + chunkSize, bytes.length);
      let piece = "";
      for (let i = offset; i < end; i++) {
        piece += String.fromCharCode(bytes[i]);
      }
      chunks.push(piece);
    }
    return btoa(chunks.join(""));
  }

  async function readFileAsArrayBuffer(file) {
    if (typeof file.arrayBuffer === "function") {
      return file.arrayBuffer();
    }
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(reader.result);
      reader.onerror = () => reject(reader.error || new Error("Failed to read file"));
      reader.readAsArrayBuffer(file);
    });
  }

  function extractFieldNode(built) {
    if (!built) return null;
    if (built instanceof Node) return built;
    if (built.el instanceof Node) return built.el;
    if (built.element instanceof Node) return built.element;
    if (built.root instanceof Node) return built.root;
    return null;
  }

  function isEmptyOptionValue(def, value) {
    if (value === undefined || value === null) return true;
    if (Array.isArray(value)) return value.length === 0;
    if (typeof value === "string") return value.trim() === "";
    return false;
  }

  function checkOptionValidation(schema, def, rawValue) {
    if (!schema || typeof schema.validateOption !== "function" || !def) {
      return { ok: true };
    }
    const res = schema.validateOption(def, rawValue);
    if (res === null || res === undefined || res === true || res === "") {
      return { ok: true };
    }
    if (typeof res === "string") {
      return { ok: false, errorKey: "", errorParams: null, fallback: res, message: res };
    }
    if (typeof res === "object") {
      if (res.valid === false || res.ok === false) {
        const fb = String(res.message || res.error || res.errorKey || def.key);
        const errorKey = res.errorKey ? String(res.errorKey) : "";
        const errorParams = res.errorParams || null;
        const msg = errorKey ? t(errorKey, errorParams, fb) : fb;
        return {
          ok: false,
          errorKey: errorKey,
          errorParams: errorParams,
          fallback: fb,
          message: String(msg),
        };
      }
      return { ok: true, value: res.value };
    }
    return { ok: true };
  }

  function makeOptionCheckError(check) {
    if (check && check.errorKey) {
      return makeLocalizedError(
        check.errorKey,
        check.errorParams || null,
        check.fallback || check.message || check.errorKey
      );
    }
    return new Error((check && check.message) || "Invalid value");
  }

  function serializeOptionValue(def, rawValue) {
    const key = def ? def.key : "";
    if (key === "header" || (def && (def.type === "headers" || def.type === "string[]"))) {
      if (Array.isArray(rawValue)) {
        return rawValue.map((s) => String(s).trim()).filter(Boolean);
      }
      return parseLines(rawValue);
    }
    if (typeof rawValue === "boolean") {
      return rawValue ? "true" : "false";
    }
    if (typeof rawValue === "number") {
      return String(rawValue);
    }
    return String(rawValue).trim();
  }

  function updateAdvancedToggleLabel() {
    if (!dom.advancedToggleLabel) return;
    const count = uiState.editedAdvancedValuesByKey.size;
    if (count > 0) {
      dom.advancedToggleLabel.textContent = t(
        "addPanel.advancedToggleCount",
        { count: count },
        "Advanced Task Options (" + count + " set)"
      );
    } else {
      dom.advancedToggleLabel.textContent = t(
        "addPanel.advancedToggle",
        null,
        "Advanced Task Options"
      );
    }
    if (dom.btnResetAdvanced) {
      dom.btnResetAdvanced.classList.toggle("hidden", count === 0);
    }
  }

  function updateSubmitButtonLabel() {
    if (!dom.btnSubmit) return;
    if (uiState.submitting) {
      dom.btnSubmit.textContent = t("addPanel.submitting", null, "Adding...");
      dom.btnSubmit.disabled = true;
      return;
    }
    dom.btnSubmit.disabled = false;
    if (dom.pauseLater && dom.pauseLater.checked) {
      dom.btnSubmit.textContent = t("addPanel.submitPaused", null, "Add Paused");
    } else {
      dom.btnSubmit.textContent = t("addPanel.submit", null, "Start Download");
    }
  }

  function renderTorrentFileInfo() {
    if (!dom.torrentFileBar || !dom.torrentFileName) return;
    if (!uiState.torrentFile) {
      dom.torrentFileBar.classList.add("hidden");
      dom.torrentFileName.textContent = "";
      return;
    }
    const sizeText = formatBytes(uiState.torrentFile.size);
    dom.torrentFileName.textContent = t(
      "addPanel.torrentSelected",
      { name: uiState.torrentFile.name, size: sizeText },
      uiState.torrentFile.name + " (" + sizeText + ")"
    );
    dom.torrentFileBar.classList.remove("hidden");
  }

  function setTorrentFile(file) {
    if (!file) {
      uiState.torrentFile = null;
      if (dom.torrentInput) {
        dom.torrentInput.value = "";
      }
      renderTorrentFileInfo();
      return;
    }
    if (file.size <= 0) {
      showError("addPanel.torrentEmpty", null, null, "The selected .torrent file is empty.");
      return;
    }
    const maxRawBytes = getMaxTorrentRawBytes();
    if (file.size > maxRawBytes) {
      const sizeText = formatBytes(file.size);
      const maxSizeText = formatTorrentMaxSize();
      showError(
        "addPanel.torrentTooLarge",
        { size: sizeText, maxSize: maxSizeText },
        null,
        ".torrent file exceeds the " + maxSizeText + " maximum raw size (" + sizeText + ")."
      );
      return;
    }
    uiState.torrentFile = file;
    kakera.clearError();
    renderTorrentFileInfo();
  }

  function renderMetalinkFileInfo() {
    if (!dom.metalinkFileBar || !dom.metalinkFileName) return;
    if (!uiState.metalinkFile) {
      dom.metalinkFileBar.classList.add("hidden");
      dom.metalinkFileName.textContent = "";
      return;
    }
    const sizeText = formatBytes(uiState.metalinkFile.size);
    dom.metalinkFileName.textContent = t(
      "addPanel.metalinkSelected",
      { name: uiState.metalinkFile.name, size: sizeText },
      uiState.metalinkFile.name + " (" + sizeText + ")"
    );
    dom.metalinkFileBar.classList.remove("hidden");
  }

  function setMetalinkFile(file) {
    if (!file) {
      uiState.metalinkFile = null;
      if (dom.metalinkInput) {
        dom.metalinkInput.value = "";
      }
      renderMetalinkFileInfo();
      return;
    }
    if (file.size <= 0) {
      showError("addPanel.metalinkEmpty", null, null, "The selected Metalink file is empty.");
      return;
    }
    const maxRawBytes = getMaxMetalinkRawBytes();
    if (file.size > maxRawBytes) {
      const sizeText = formatBytes(file.size);
      const maxSizeText = formatMetalinkMaxSize();
      showError(
        "addPanel.metalinkTooLarge",
        { size: sizeText, maxSize: maxSizeText },
        null,
        "Metalink file exceeds the " + maxSizeText + " maximum raw size (" + sizeText + ")."
      );
      return;
    }
    uiState.metalinkFile = file;
    kakera.clearError();
    renderMetalinkFileInfo();
  }

  function setActiveTab(tab) {
    let nextTab = ADD_TAB.URI;
    if (tab === ADD_TAB.TORRENT) nextTab = ADD_TAB.TORRENT;
    else if (tab === ADD_TAB.METALINK) nextTab = ADD_TAB.METALINK;
    uiState.activeTab = nextTab;

    const isUri = nextTab === ADD_TAB.URI;
    const isTorrent = nextTab === ADD_TAB.TORRENT;
    const isMetalink = nextTab === ADD_TAB.METALINK;
    if (dom.tabUri) {
      dom.tabUri.classList.toggle("active", isUri);
      dom.tabUri.setAttribute("aria-selected", String(isUri));
    }
    if (dom.tabTorrent) {
      dom.tabTorrent.classList.toggle("active", isTorrent);
      dom.tabTorrent.setAttribute("aria-selected", String(isTorrent));
    }
    if (dom.tabMetalink) {
      dom.tabMetalink.classList.toggle("active", isMetalink);
      dom.tabMetalink.setAttribute("aria-selected", String(isMetalink));
    }
    if (dom.paneUri) {
      dom.paneUri.classList.toggle("hidden", !isUri);
    }
    if (dom.paneTorrent) {
      dom.paneTorrent.classList.toggle("hidden", !isTorrent);
    }
    if (dom.paneMetalink) {
      dom.paneMetalink.classList.toggle("hidden", !isMetalink);
    }
    if (dom.outField) {
      dom.outField.classList.toggle("hidden", !isUri);
    }
  }

  function setAdvancedOpen(open) {
    uiState.advancedOpen = Boolean(open);
    if (dom.advancedToggle) {
      dom.advancedToggle.setAttribute("aria-expanded", String(uiState.advancedOpen));
    }
    if (dom.advancedChevron) {
      dom.advancedChevron.textContent = uiState.advancedOpen ? "▾" : "▸";
    }
    if (dom.advancedBody) {
      dom.advancedBody.classList.toggle("hidden", !uiState.advancedOpen);
    }
  }

  function buildAdvancedOptionsDOM() {
    if (!dom.advancedBody) return;
    dom.advancedBody.replaceChildren();
    uiState.advancedFieldHandlesByKey.clear();

    const schema = getSchema();
    if (!schema || typeof schema.getOptionsForScope !== "function") {
      return;
    }

    const taskDefs = schema.getOptionsForScope("T").filter((def) => def && !BASIC_OPTION_KEYS.has(def.key));
    if (taskDefs.length === 0) {
      return;
    }

    const categories = Array.isArray(schema.CATEGORIES) ? schema.CATEGORIES : [];
    const grouped = new Map();
    for (const cat of categories) {
      if (cat && cat.id) {
        grouped.set(cat.id, { meta: cat, defs: [] });
      }
    }
    for (const def of taskDefs) {
      const catId = def.category || "other";
      if (!grouped.has(catId)) {
        grouped.set(catId, { meta: { id: catId, label: catId }, defs: [] });
      }
      grouped.get(catId).defs.push(def);
    }

    const frag = document.createDocumentFragment();
    for (const group of grouped.values()) {
      if (group.defs.length === 0) continue;

      const section = document.createElement("div");
      section.className = "add-advanced-group";

      const heading = document.createElement("h3");
      heading.className = "add-advanced-group-title";
      const catMeta = group.meta;
      heading.textContent = catMeta.labelKey
        ? kakera.t(catMeta.labelKey, null, catMeta.label || catMeta.id)
        : (catMeta.label || catMeta.id);
      section.appendChild(heading);

      const grid = document.createElement("div");
      grid.className = "add-advanced-grid";

      for (const def of group.defs) {
        const hasDirty = uiState.editedAdvancedValuesByKey.has(def.key);
        const initialVal = hasDirty ? uiState.editedAdvancedValuesByKey.get(def.key) : "";

        const onFieldChange = function onFieldChange(arg1, arg2) {
          const val = arguments.length >= 2 && arg1 === def.key ? arg2 : arg1;
          if (isEmptyOptionValue(def, val)) {
            uiState.editedAdvancedValuesByKey.delete(def.key);
          } else {
            uiState.editedAdvancedValuesByKey.set(def.key, val);
          }
          const ctrl = uiState.advancedFieldHandlesByKey.get(def.key);
          if (ctrl && typeof ctrl.setError === "function") {
            if (isEmptyOptionValue(def, val)) {
              ctrl.setError("");
            } else {
              const check = checkOptionValidation(schema, def, val);
              ctrl.setError(check.ok ? "" : check.message);
            }
          }
          updateAdvancedToggleLabel();
        };

        let built = null;
        if (typeof schema.buildOptionField === "function") {
          built = schema.buildOptionField(def, initialVal, {
            idPrefix: "add-opt",
            scope: "T",
            t: kakera.t,
            onChange: onFieldChange,
            disabled: false,
            allowInherit: true,
          });
        }

        const node = extractFieldNode(built) || buildFallbackOptionField(def, initialVal, onFieldChange);
        if (built && typeof built === "object") {
          uiState.advancedFieldHandlesByKey.set(def.key, built);
          if (hasDirty && !isEmptyOptionValue(def, initialVal) && typeof built.setError === "function") {
            const check = checkOptionValidation(schema, def, initialVal);
            built.setError(check.ok ? "" : check.message);
          }
        }
        if (node) {
          grid.appendChild(node);
        }
      }

      section.appendChild(grid);
      frag.appendChild(section);
    }

    dom.advancedBody.appendChild(frag);
    updateAdvancedToggleLabel();
  }

  function buildFallbackOptionField(def, initialVal, onChange) {
    const wrap = document.createElement("div");
    wrap.className = "field add-opt-field";
    const id = "add-opt-" + def.key;

    const label = document.createElement("label");
    label.setAttribute("for", id);
    label.textContent = def.labelKey
      ? kakera.t(def.labelKey, null, def.key)
      : def.key;

    let input;
    if (def.type === "bool") {
      input = document.createElement("select");
      input.className = "select-control";
      const optDefault = document.createElement("option");
      optDefault.value = "";
      optDefault.textContent = "--";
      const optTrue = document.createElement("option");
      optTrue.value = "true";
      optTrue.textContent = "true";
      const optFalse = document.createElement("option");
      optFalse.value = "false";
      optFalse.textContent = "false";
      input.append(optDefault, optTrue, optFalse);
      input.value = initialVal === "" ? "" : String(initialVal);
      input.addEventListener("change", () => onChange(input.value));
    } else if (def.key === "header" || def.type === "headers") {
      input = document.createElement("textarea");
      input.rows = 2;
      input.value = Array.isArray(initialVal) ? initialVal.join("\n") : String(initialVal || "");
      input.addEventListener("input", () => onChange(input.value));
    } else {
      input = document.createElement("input");
      input.type = def.type === "int" || def.type === "float" ? "number" : "text";
      input.value = String(initialVal || "");
      input.addEventListener("input", () => onChange(input.value));
    }
    input.id = id;
    wrap.append(label, input);
    return wrap;
  }

  function renderLabels() {
    if (!dom.panel) return;
    dom.panel.setAttribute("aria-label", t("addPanel.ariaLabel", null, "Add new download"));
    dom.title.textContent = t("addPanel.title", null, "Add Download");
    dom.btnClose.textContent = t("addPanel.close", null, "Close");
    dom.btnClose.setAttribute("aria-label", t("addPanel.closeAriaLabel", null, "Close panel"));

    dom.tabsBar.setAttribute("aria-label", t("addPanel.tabsAriaLabel", null, "Download source type"));
    dom.tabUri.textContent = t("addPanel.tabUri", null, "URI / Multi-Protocol");
    dom.tabTorrent.textContent = t("addPanel.tabTorrent", null, ".torrent File");
    dom.tabMetalink.textContent = t("addPanel.tabMetalink", null, "Metalink (.meta4)");

    dom.protoHints.textContent = t(
      "addPanel.supportedProtocols",
      null,
      "Supported: HTTP/HTTPS, Magnet, HLS (hls+http/m3u8), DASH (.mpd), FTP/FTPS, SFTP, WebDAV, S3"
    );
    dom.urisLabel.textContent = t("addPanel.urisLabel", null, "Download URLs or Magnet URIs (one per line)");
    dom.uris.placeholder = t("addPanel.urisPlaceholder", null, "https://example.com/archive.tar.gz");
    dom.mirrorsText.textContent = t("addPanel.mirrorsLabel", null, "Treat multiple lines as mirrors for one task");

    dom.torrentLabel.textContent = t("addPanel.torrentLabel", null, "BitTorrent Metadata File (.torrent)");
    dom.dropPrompt.textContent = t("addPanel.torrentDropPrompt", null, "Drop a .torrent file here or click to browse");
    const maxSizeText = formatTorrentMaxSize();
    dom.dropHint.textContent = t(
      "addPanel.torrentSizeHint",
      { maxSize: maxSizeText },
      "Maximum file size: " + maxSizeText + " (fits 4 MiB JSON-RPC body after Base64 encoding)"
    );
    dom.btnTorrentClear.textContent = t("addPanel.torrentClear", null, "Remove file");
    dom.webSeedsLabel.textContent = t("addPanel.webSeedsLabel", null, "HTTP/HTTPS WebSeeds (optional, one per line)");
    dom.webSeeds.placeholder = t("addPanel.webSeedsPlaceholder", null, "https://mirror.example.com/files/");
    renderTorrentFileInfo();

    dom.metalinkLabel.textContent = t("addPanel.metalinkLabel", null, "Metalink Metadata File (.meta4 / .metalink)");
    dom.metalinkDropPrompt.textContent = t("addPanel.metalinkDropPrompt", null, "Drop a .meta4 or .metalink file here or click to browse");
    const maxMetalinkText = formatMetalinkMaxSize();
    dom.metalinkDropHint.textContent = t(
      "addPanel.metalinkSizeHint",
      { maxSize: maxMetalinkText },
      "Supports Metalink v4 (RFC 5854) and v3. Maximum file size: " + maxMetalinkText
    );
    dom.btnMetalinkClear.textContent = t("addPanel.metalinkClear", null, "Remove file");
    dom.metalinkSelectFileLabel.textContent = t("addPanel.metalinkSelectFileLabel", null, "Select Files (optional, 1-based indices)");
    dom.metalinkSelectFile.placeholder = t("addPanel.metalinkSelectFilePlaceholder", null, "e.g. 1-3,5");
    renderMetalinkFileInfo();

    if (dom.categoryLabel) {
      dom.categoryLabel.textContent = t("addPanel.categoryLabel", null, "Category (optional)");
    }
    if (dom.tagsLabel) {
      dom.tagsLabel.textContent = t("addPanel.tagsLabel", null, "Tags (optional)");
    }
    if (dom.tagsInput) {
      dom.tagsInput.placeholder = t("addPanel.tagsPlaceholder", null, "Type tag and press Enter, or comma-separated...");
    }
    if (dom.btnAddTag) {
      dom.btnAddTag.textContent = t("addPanel.tagsAddBtn", null, "Add Tag");
    }
    if (dom.tagsQuickPickLabel) {
      dom.tagsQuickPickLabel.textContent = t("addPanel.tagsQuickPick", null, "Quick pick:");
    }
    renderTaxonomyControls();

    dom.outLabel.textContent = t("addPanel.outLabel", null, "Output Filename (optional)");
    dom.out.placeholder = t("addPanel.outPlaceholder", null, "custom-name.bin");
    dom.dirLabel.textContent = t("addPanel.dirLabel", null, "Target Directory (optional)");
    dom.dir.placeholder = t("addPanel.dirPlaceholder", null, "/downloads");
    dom.splitLabel.textContent = t("addPanel.splitLabel", null, "Split Connections (optional)");
    dom.limitLabel.textContent = t("addPanel.limitLabel", null, "Speed Limit (optional)");
    dom.limit.placeholder = t("addPanel.limitPlaceholder", null, "e.g. 10M or 500K");
    dom.positionLabel.textContent = t("addPanel.positionLabel", null, "Queue Position (optional)");
    dom.position.placeholder = t("addPanel.positionPlaceholder", null, "0 = front of queue");

    dom.btnResetAdvanced.textContent = t("addPanel.resetAdvanced", null, "Reset overrides");
    updateAdvancedToggleLabel();

    dom.pauseLaterText.textContent = t("addPanel.downloadLater", null, "Download later (add paused)");
    dom.btnCancel.textContent = t("addPanel.cancel", null, "Cancel");
    updateSubmitButtonLabel();
  }

  function resetFormState() {
    if (dom.form) {
      dom.form.reset();
    }
    uiState.torrentFile = null;
    uiState.metalinkFile = null;
    uiState.selectedCategory = "";
    uiState.selectedTags = [];
    setTagInputError("");
    if (dom.torrentInput) {
      dom.torrentInput.value = "";
    }
    if (dom.metalinkInput) {
      dom.metalinkInput.value = "";
    }
    if (dom.metalinkSelectFile) {
      dom.metalinkSelectFile.value = "";
    }
    if (dom.tagsInput) {
      dom.tagsInput.value = "";
    }
    renderTorrentFileInfo();
    renderMetalinkFileInfo();
    renderTaxonomyControls();
    uiState.editedAdvancedValuesByKey.clear();
    buildAdvancedOptionsDOM();
    updateSubmitButtonLabel();
  }

  function openPanel(payload) {
    if (!dom.panel) return;
    let requestedTab = ADD_TAB.URI;
    if (payload && payload.tab === ADD_TAB.TORRENT) requestedTab = ADD_TAB.TORRENT;
    else if (payload && payload.tab === ADD_TAB.METALINK) requestedTab = ADD_TAB.METALINK;
    setActiveTab(requestedTab);
    renderTaxonomyControls();
    if (kakera.taxonomy && kakera.taxonomy.isAvailable()) {
      kakera.taxonomy.refresh().catch(() => {});
    }
    dom.panel.classList.remove("hidden");
    if (requestedTab === ADD_TAB.URI && dom.uris) {
      dom.uris.focus();
    } else if (requestedTab === ADD_TAB.TORRENT && dom.dropzone) {
      dom.dropzone.focus();
    } else if (requestedTab === ADD_TAB.METALINK && dom.metalinkDropzone) {
      dom.metalinkDropzone.focus();
    }
  }

  function closePanel() {
    if (!dom.panel) return;
    dom.panel.classList.add("hidden");
  }

  function parseOptionalPosition() {
    if (!dom.position) return { ok: true, value: null };
    const raw = dom.position.value.trim();
    if (raw === "") {
      return { ok: true, value: null };
    }
    if (!/^\d+$/.test(raw)) {
      return { ok: false };
    }
    const num = Number(raw);
    if (!Number.isSafeInteger(num) || num < 0) {
      return { ok: false };
    }
    return { ok: true, value: num };
  }

  function collectAndValidateOptions(includeOut) {
    const schema = getSchema();
    const opts = {};

    const basicEntries = [
      { key: "dir", raw: dom.dir ? dom.dir.value.trim() : "" },
      { key: "split", raw: dom.split ? dom.split.value.trim() : "" },
      { key: "max-download-limit", raw: dom.limit ? dom.limit.value.trim() : "" },
    ];
    if (includeOut) {
      basicEntries.unshift({ key: "out", raw: dom.out ? dom.out.value.trim() : "" });
    }

    for (const item of basicEntries) {
      if (!item.raw) continue;
      const def = schema && typeof schema.getOptionDef === "function" ? schema.getOptionDef(item.key) : null;
      const check = checkOptionValidation(schema, def, item.raw);
      if (!check.ok) {
        showError(
          "addPanel.invalidOption",
          { key: item.key },
          makeOptionCheckError(check),
          "Invalid value for " + item.key + ": " + check.message
        );
        return null;
      }
      opts[item.key] = check.value !== undefined ? serializeOptionValue(def, check.value) : item.raw;
    }

    for (const [key, rawVal] of uiState.editedAdvancedValuesByKey.entries()) {
      if (BASIC_OPTION_KEYS.has(key)) continue;
      const def = schema && typeof schema.getOptionDef === "function" ? schema.getOptionDef(key) : null;
      if (isEmptyOptionValue(def, rawVal)) continue;

      const check = checkOptionValidation(schema, def, rawVal);
      if (!check.ok) {
        const ctrl = uiState.advancedFieldHandlesByKey.get(key);
        if (ctrl && typeof ctrl.setError === "function") {
          ctrl.setError(check.message);
        }
        showError(
          "addPanel.invalidOption",
          { key: key },
          makeOptionCheckError(check),
          "Invalid value for " + key + ": " + check.message
        );
        return null;
      }
      const serialized = serializeOptionValue(def, check.value !== undefined ? check.value : rawVal);
      if (!isEmptyOptionValue(def, serialized)) {
        opts[key] = serialized;
      }
    }

    if (dom.pauseLater && dom.pauseLater.checked) {
      opts.pause = "true";
    }

    return opts;
  }

  async function handleSubmit(evt) {
    evt.preventDefault();
    if (uiState.submitting) return;

    if (hasTagsCap() && !commitTagsFromInput()) {
      return;
    }

    const posResult = parseOptionalPosition();
    if (!posResult.ok) {
      showError("addPanel.invalidPosition", null, null, "Queue position must be a non-negative integer.");
      return;
    }

    const startPaused = Boolean(dom.pauseLater && dom.pauseLater.checked);

    if (uiState.activeTab === ADD_TAB.TORRENT) {
      await submitTorrent(posResult.value, startPaused);
    } else if (uiState.activeTab === ADD_TAB.METALINK) {
      await submitMetalink(posResult.value, startPaused);
    } else {
      await submitUris(posResult.value, startPaused);
    }
  }

  function buildV2TaxonomyPayloadBase(opts, position) {
    const payload = {};
    if (hasCategoriesCap() && uiState.selectedCategory) {
      payload.category = uiState.selectedCategory;
    }
    if (hasTagsCap() && uiState.selectedTags.length > 0) {
      payload.tags = uiState.selectedTags.slice();
    }
    if (position !== null) {
      payload.position = position;
    }
    const cleanOpts = Object.assign({}, opts);
    delete cleanOpts.pause;
    if (Object.keys(cleanOpts).length > 0) {
      payload.options = cleanOpts;
    }
    return payload;
  }

  function shouldSubmitViaApiV2() {
    if (!hasApiV2()) return false;
    const hasCat = hasCategoriesCap() && Boolean(uiState.selectedCategory);
    const hasTags = hasTagsCap() && uiState.selectedTags.length > 0;
    return hasCat || hasTags;
  }

  async function pauseCreatedTaskIfRequested(created, startPaused) {
    if (!startPaused || !created || !created.gid) return;
    try {
      await kakera.apiFetch("/api/v2/tasks/" + encodeURIComponent(String(created.gid)) + "/pause", {
        method: "POST",
      });
    } catch (_) {
    }
  }

  async function submitUris(position, startPaused) {
    const lines = parseLines(dom.uris ? dom.uris.value : "");
    if (lines.length === 0) {
      showError("error.emptyUri", null, null, "Please enter at least one download URI.");
      return;
    }

    const opts = collectAndValidateOptions(true);
    if (!opts) return;

    uiState.submitting = true;
    updateSubmitButtonLabel();

    let addedCount = 0;
    const isMirror = Boolean(dom.mirrors && dom.mirrors.checked);
    const remainingLines = isMirror ? lines : lines.slice();
    const useV2 = shouldSubmitViaApiV2();

    try {
      const maxBodyBytes = getMaxRpcBodyBytes();
      if (isMirror) {
        if (useV2) {
          const payload = Object.assign({ uris: lines }, buildV2TaxonomyPayloadBase(opts, position));
          const payloadBytes = utf8ByteLength(JSON.stringify(payload));
          if (payloadBytes > maxBodyBytes) {
            throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
          }
          const created = await kakera.apiFetch("/api/v2/tasks", { method: "POST", body: payload });
          await pauseCreatedTaskIfRequested(created, startPaused);
        } else {
          const params = position !== null ? [lines, opts, position] : [lines, opts];
          const payloadBytes = estimateRpcPayloadBytes("aria2.addUri", params);
          if (payloadBytes > maxBodyBytes) {
            throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
          }
          await kakera.rpcCall("aria2.addUri", params);
        }
        addedCount = 1;
      } else {
        for (let i = 0; i < lines.length; i++) {
          const uri = lines[i];
          const itemPos = position !== null ? position + i : null;
          if (useV2) {
            const payload = Object.assign({ uris: [uri] }, buildV2TaxonomyPayloadBase(opts, itemPos));
            const payloadBytes = utf8ByteLength(JSON.stringify(payload));
            if (payloadBytes > maxBodyBytes) {
              throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
            }
            const created = await kakera.apiFetch("/api/v2/tasks", { method: "POST", body: payload });
            await pauseCreatedTaskIfRequested(created, startPaused);
          } else {
            const params = itemPos !== null ? [[uri], opts, itemPos] : [[uri], opts];
            const payloadBytes = estimateRpcPayloadBytes("aria2.addUri", params);
            if (payloadBytes > maxBodyBytes) {
              throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
            }
            await kakera.rpcCall("aria2.addUri", params);
          }
          addedCount++;
          remainingLines.shift();
        }
      }
      resetFormState();
      closePanel();
      kakera.clearError();
      if (startPaused) {
        showToast(
          "addPanel.addedPausedSuccess",
          { count: addedCount },
          "success",
          "Added " + addedCount + " paused download(s)."
        );
      } else {
        showToast(
          "addPanel.addedSuccess",
          { count: addedCount },
          "success",
          "Added " + addedCount + " download(s)."
        );
      }
      if (useV2 && kakera.taxonomy) {
        await kakera.taxonomy.refresh({ force: true }).catch(() => {});
      }
      await kakera.refreshAll();
    } catch (err) {
      if (!isMirror && addedCount > 0) {
        if (dom.uris) {
          dom.uris.value = remainingLines.join("\n");
        }
        showError(
          "addPanel.partialAddFailed",
          { added: addedCount, remaining: remainingLines.length },
          err,
          "Added " + addedCount + " download(s); " + remainingLines.length + " remaining failed: " + formatErrorDetail(err)
        );
        try {
          await kakera.refreshAll();
        } catch (_) {
        }
      } else if (err && err.i18nKey === "error.rpcBodyTooLarge") {
        showError(err.i18nKey, err.i18nParams || null, null, err.i18nFallback || formatErrorDetail(err));
      } else {
        showError("error.addDownloadFailed", null, err, "Add download failed: " + formatErrorDetail(err));
      }
    } finally {
      uiState.submitting = false;
      updateSubmitButtonLabel();
    }
  }

  async function submitTorrent(position, startPaused) {
    if (!uiState.torrentFile) {
      showError("addPanel.torrentMissing", null, null, "Please select a .torrent file to upload.");
      return;
    }
    if (uiState.torrentFile.size <= 0) {
      showError("addPanel.torrentEmpty", null, null, "The selected .torrent file is empty.");
      return;
    }
    const maxRawBytes = getMaxTorrentRawBytes();
    if (uiState.torrentFile.size > maxRawBytes) {
      const sizeText = formatBytes(uiState.torrentFile.size);
      const maxSizeText = formatTorrentMaxSize();
      showError(
        "addPanel.torrentTooLarge",
        { size: sizeText, maxSize: maxSizeText },
        null,
        ".torrent file exceeds the " + maxSizeText + " maximum raw size (" + sizeText + ")."
      );
      return;
    }

    const opts = collectAndValidateOptions(false);
    if (!opts) return;

    uiState.submitting = true;
    updateSubmitButtonLabel();

    let base64Blob = "";
    try {
      const buffer = await readFileAsArrayBuffer(uiState.torrentFile);
      base64Blob = arrayBufferToBase64(buffer);
    } catch (readErr) {
      uiState.submitting = false;
      updateSubmitButtonLabel();
      showError(
        "addPanel.torrentReadError",
        null,
        readErr,
        "Failed to read .torrent file: " + formatErrorDetail(readErr)
      );
      return;
    }

    const webSeeds = parseLines(dom.webSeeds ? dom.webSeeds.value : "");
    const useV2 = shouldSubmitViaApiV2();

    try {
      const maxBodyBytes = getMaxRpcBodyBytes();
      if (useV2) {
        const payload = Object.assign(
          { torrent_base64: base64Blob },
          buildV2TaxonomyPayloadBase(opts, position)
        );
        if (webSeeds.length > 0) {
          payload.uris = webSeeds;
        }
        const payloadBytes = utf8ByteLength(JSON.stringify(payload));
        if (payloadBytes > maxBodyBytes) {
          throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
        }
        const created = await kakera.apiFetch("/api/v2/tasks/torrent", { method: "POST", body: payload });
        await pauseCreatedTaskIfRequested(created, startPaused);
      } else {
        const params = position !== null
          ? [base64Blob, webSeeds, opts, position]
          : [base64Blob, webSeeds, opts];
        const payloadBytes = estimateRpcPayloadBytes("aria2.addTorrent", params);
        if (payloadBytes > maxBodyBytes) {
          throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
        }
        await kakera.rpcCall("aria2.addTorrent", params);
      }
      resetFormState();
      closePanel();
      kakera.clearError();
      if (startPaused) {
        showToast("addPanel.addedPausedSuccess", { count: 1 }, "success", "Added 1 paused download(s).");
      } else {
        showToast("addPanel.addedSuccess", { count: 1 }, "success", "Added 1 download(s).");
      }
      if (useV2 && kakera.taxonomy) {
        await kakera.taxonomy.refresh({ force: true }).catch(() => {});
      }
      await kakera.refreshAll();
    } catch (err) {
      if (err && err.i18nKey === "error.rpcBodyTooLarge") {
        showError(err.i18nKey, err.i18nParams || null, null, err.i18nFallback || formatErrorDetail(err));
      } else {
        showError("error.addDownloadFailed", null, err, "Add download failed: " + formatErrorDetail(err));
      }
    } finally {
      uiState.submitting = false;
      updateSubmitButtonLabel();
    }
  }

  // 提交 Metalink（.meta4/.metalink）文档：优先走 Native API v2，降级回退 aria2.addMetalink。
  async function submitMetalink(position, startPaused) {
    if (!uiState.metalinkFile) {
      showError("addPanel.metalinkMissing", null, null, "Please select a Metalink file to upload.");
      return;
    }
    if (uiState.metalinkFile.size <= 0) {
      showError("addPanel.metalinkEmpty", null, null, "The selected Metalink file is empty.");
      return;
    }
    const maxRawBytes = getMaxMetalinkRawBytes();
    if (uiState.metalinkFile.size > maxRawBytes) {
      const sizeText = formatBytes(uiState.metalinkFile.size);
      const maxSizeText = formatMetalinkMaxSize();
      showError(
        "addPanel.metalinkTooLarge",
        { size: sizeText, maxSize: maxSizeText },
        null,
        "Metalink file exceeds the " + maxSizeText + " maximum raw size (" + sizeText + ")."
      );
      return;
    }

    const opts = collectAndValidateOptions(false);
    if (!opts) return;

    const rawSelectFile = dom.metalinkSelectFile ? dom.metalinkSelectFile.value.trim() : "";
    if (rawSelectFile) {
      const schema = getSchema();
      const selDef = schema && typeof schema.getOptionDef === "function" ? schema.getOptionDef("select-file") : null;
      const check = checkOptionValidation(schema, selDef, rawSelectFile);
      if (!check.ok) {
        showError(
          "addPanel.invalidOption",
          { key: "select-file" },
          makeOptionCheckError(check),
          "Invalid value for select-file: " + check.message
        );
        return;
      }
      opts["select-file"] = check.value !== undefined ? serializeOptionValue(selDef, check.value) : rawSelectFile;
    }

    uiState.submitting = true;
    updateSubmitButtonLabel();

    let base64Blob = "";
    try {
      const buffer = await readFileAsArrayBuffer(uiState.metalinkFile);
      base64Blob = arrayBufferToBase64(buffer);
    } catch (readErr) {
      uiState.submitting = false;
      updateSubmitButtonLabel();
      showError(
        "addPanel.metalinkReadError",
        null,
        readErr,
        "Failed to read Metalink file: " + formatErrorDetail(readErr)
      );
      return;
    }

    const useV2 = hasApiV2();
    try {
      const maxBodyBytes = getMaxRpcBodyBytes();
      let addedCount = 1;
      if (useV2) {
        const cleanOpts = Object.assign({}, opts);
        delete cleanOpts.pause;
        const payload = { metalink_base64: base64Blob };
        if (cleanOpts.dir) {
          payload.dir = cleanOpts.dir;
          delete cleanOpts.dir;
        }
        if (cleanOpts["select-file"]) {
          payload.select_file = cleanOpts["select-file"];
          delete cleanOpts["select-file"];
        }
        if (cleanOpts["max-download-limit"]) {
          payload.max_download_limit = cleanOpts["max-download-limit"];
          delete cleanOpts["max-download-limit"];
        }
        if (hasCategoriesCap() && uiState.selectedCategory) {
          payload.category = uiState.selectedCategory;
        }
        if (hasTagsCap() && uiState.selectedTags.length > 0) {
          payload.tags = uiState.selectedTags.slice();
        }
        if (position !== null) {
          payload.position = position;
        }
        if (startPaused) {
          payload.paused = true;
        }
        if (Object.keys(cleanOpts).length > 0) {
          payload.options = cleanOpts;
        }
        const payloadBytes = utf8ByteLength(JSON.stringify(payload));
        if (payloadBytes > maxBodyBytes) {
          throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
        }
        const resp = await kakera.apiFetch("/api/v2/tasks/metalink", { method: "POST", body: payload });
        if (resp && Array.isArray(resp.items) && resp.items.length > 0) {
          addedCount = resp.items.length;
        }
      } else {
        const params = position !== null ? [base64Blob, opts, position] : [base64Blob, opts];
        const payloadBytes = estimateRpcPayloadBytes("aria2.addMetalink", params);
        if (payloadBytes > maxBodyBytes) {
          throw makeRpcBodyTooLargeError(payloadBytes, maxBodyBytes);
        }
        const gids = await kakera.rpcCall("aria2.addMetalink", params);
        if (Array.isArray(gids) && gids.length > 0) {
          addedCount = gids.length;
        }
      }
      resetFormState();
      closePanel();
      kakera.clearError();
      if (startPaused) {
        showToast("addPanel.addedPausedSuccess", { count: addedCount }, "success", "Added " + addedCount + " paused download(s).");
      } else {
        showToast("addPanel.addedSuccess", { count: addedCount }, "success", "Added " + addedCount + " download(s).");
      }
      if (useV2 && kakera.taxonomy) {
        await kakera.taxonomy.refresh({ force: true }).catch(() => {});
      }
      await kakera.refreshAll();
    } catch (err) {
      if (err && err.i18nKey === "error.rpcBodyTooLarge") {
        showError(err.i18nKey, err.i18nParams || null, null, err.i18nFallback || formatErrorDetail(err));
      } else {
        showError("error.addDownloadFailed", null, err, "Add download failed: " + formatErrorDetail(err));
      }
    } finally {
      uiState.submitting = false;
      updateSubmitButtonLabel();
    }
  }

  function buildPanelDOM(panel) {
    panel.replaceChildren();

    const header = document.createElement("div");
    header.className = "panel-header add-panel-header";

    const headerLeft = document.createElement("div");
    headerLeft.className = "add-header-left";

    dom.title = document.createElement("h2");
    dom.title.id = "add-panel-title";

    dom.tabsBar = document.createElement("div");
    dom.tabsBar.className = "add-tabs";
    dom.tabsBar.setAttribute("role", "tablist");

    dom.tabUri = document.createElement("button");
    dom.tabUri.type = "button";
    dom.tabUri.className = "add-tab active";
    dom.tabUri.setAttribute("role", "tab");
    dom.tabUri.setAttribute("data-add-tab", "uri");
    dom.tabUri.setAttribute("aria-selected", "true");
    dom.tabUri.addEventListener("click", () => setActiveTab("uri"));

    dom.tabTorrent = document.createElement("button");
    dom.tabTorrent.type = "button";
    dom.tabTorrent.className = "add-tab";
    dom.tabTorrent.setAttribute("role", "tab");
    dom.tabTorrent.setAttribute("data-add-tab", "torrent");
    dom.tabTorrent.setAttribute("aria-selected", "false");
    dom.tabTorrent.addEventListener("click", () => setActiveTab("torrent"));

    dom.tabMetalink = document.createElement("button");
    dom.tabMetalink.type = "button";
    dom.tabMetalink.className = "add-tab";
    dom.tabMetalink.setAttribute("role", "tab");
    dom.tabMetalink.setAttribute("data-add-tab", "metalink");
    dom.tabMetalink.setAttribute("aria-selected", "false");
    dom.tabMetalink.addEventListener("click", () => setActiveTab("metalink"));

    dom.tabsBar.append(dom.tabUri, dom.tabTorrent, dom.tabMetalink);
    headerLeft.append(dom.title, dom.tabsBar);

    dom.btnClose = document.createElement("button");
    dom.btnClose.id = "btn-add-close";
    dom.btnClose.type = "button";
    dom.btnClose.className = "btn btn-ghost";
    dom.btnClose.addEventListener("click", closePanel);

    header.append(headerLeft, dom.btnClose);

    dom.form = document.createElement("form");
    dom.form.id = "add-form";
    dom.form.className = "add-form";
    dom.form.noValidate = true;
    dom.form.addEventListener("submit", handleSubmit);

    dom.paneUri = document.createElement("div");
    dom.paneUri.id = "add-pane-uri";
    dom.paneUri.className = "add-pane";

    dom.protoHints = document.createElement("div");
    dom.protoHints.className = "add-proto-hints";

    const uriField = document.createElement("div");
    uriField.className = "field";
    dom.urisLabel = document.createElement("label");
    dom.urisLabel.setAttribute("for", "add-uris");
    dom.uris = document.createElement("textarea");
    dom.uris.id = "add-uris";
    dom.uris.rows = 4;
    dom.uris.spellcheck = false;
    uriField.append(dom.urisLabel, dom.uris);

    const mirrorsLabel = document.createElement("label");
    mirrorsLabel.className = "checkbox-label add-checkbox-inline";
    dom.mirrors = document.createElement("input");
    dom.mirrors.id = "add-mirrors";
    dom.mirrors.type = "checkbox";
    dom.mirrorsText = document.createElement("span");
    mirrorsLabel.append(dom.mirrors, dom.mirrorsText);

    dom.paneUri.append(dom.protoHints, uriField, mirrorsLabel);

    dom.paneTorrent = document.createElement("div");
    dom.paneTorrent.id = "add-pane-torrent";
    dom.paneTorrent.className = "add-pane hidden";

    const torrentField = document.createElement("div");
    torrentField.className = "field";
    dom.torrentLabel = document.createElement("label");
    dom.torrentLabel.setAttribute("for", "add-torrent-file");

    dom.dropzone = document.createElement("div");
    dom.dropzone.id = "add-torrent-dropzone";
    dom.dropzone.className = "dropzone";
    dom.dropzone.tabIndex = 0;
    dom.dropzone.setAttribute("role", "button");

    dom.torrentInput = document.createElement("input");
    dom.torrentInput.id = "add-torrent-file";
    dom.torrentInput.type = "file";
    dom.torrentInput.accept = ".torrent,application/x-bittorrent";
    dom.torrentInput.className = "dropzone-input";
    dom.torrentInput.tabIndex = -1;
    dom.torrentInput.setAttribute("aria-hidden", "true");

    dom.dropPrompt = document.createElement("div");
    dom.dropPrompt.className = "dropzone-prompt";
    dom.dropHint = document.createElement("div");
    dom.dropHint.className = "dropzone-hint";

    dom.dropzone.append(dom.torrentInput, dom.dropPrompt, dom.dropHint);

    dom.dropzone.addEventListener("click", (evt) => {
      if (evt.target !== dom.torrentInput) {
        dom.torrentInput.click();
      }
    });
    dom.dropzone.addEventListener("keydown", (evt) => {
      if (evt.key === "Enter" || evt.key === " ") {
        evt.preventDefault();
        dom.torrentInput.click();
      }
    });
    dom.torrentInput.addEventListener("change", () => {
      const file = dom.torrentInput.files && dom.torrentInput.files[0] ? dom.torrentInput.files[0] : null;
      if (file) {
        setTorrentFile(file);
      }
    });
    dom.dropzone.addEventListener("dragenter", (evt) => {
      evt.preventDefault();
      dom.dropzone.classList.add("dropzone-active");
    });
    dom.dropzone.addEventListener("dragover", (evt) => {
      evt.preventDefault();
      dom.dropzone.classList.add("dropzone-active");
    });
    dom.dropzone.addEventListener("dragleave", (evt) => {
      if (!dom.dropzone.contains(evt.relatedTarget)) {
        dom.dropzone.classList.remove("dropzone-active");
      }
    });
    dom.dropzone.addEventListener("drop", (evt) => {
      evt.preventDefault();
      dom.dropzone.classList.remove("dropzone-active");
      const files = evt.dataTransfer && evt.dataTransfer.files ? evt.dataTransfer.files : null;
      if (files && files.length > 0) {
        setTorrentFile(files[0]);
      }
    });

    dom.torrentFileBar = document.createElement("div");
    dom.torrentFileBar.className = "dropzone-file hidden";
    dom.torrentFileName = document.createElement("span");
    dom.torrentFileName.className = "dropzone-file-name";
    dom.btnTorrentClear = document.createElement("button");
    dom.btnTorrentClear.type = "button";
    dom.btnTorrentClear.className = "btn btn-sm btn-ghost";
    dom.btnTorrentClear.addEventListener("click", () => setTorrentFile(null));
    dom.torrentFileBar.append(dom.torrentFileName, dom.btnTorrentClear);

    torrentField.append(dom.torrentLabel, dom.dropzone, dom.torrentFileBar);

    const webSeedsField = document.createElement("div");
    webSeedsField.className = "field";
    dom.webSeedsLabel = document.createElement("label");
    dom.webSeedsLabel.setAttribute("for", "add-torrent-webseeds");
    dom.webSeeds = document.createElement("textarea");
    dom.webSeeds.id = "add-torrent-webseeds";
    dom.webSeeds.rows = 2;
    dom.webSeeds.spellcheck = false;
    webSeedsField.append(dom.webSeedsLabel, dom.webSeeds);

    dom.paneTorrent.append(torrentField, webSeedsField);

    dom.paneMetalink = document.createElement("div");
    dom.paneMetalink.id = "add-pane-metalink";
    dom.paneMetalink.className = "add-pane hidden";

    const metalinkField = document.createElement("div");
    metalinkField.className = "field";
    dom.metalinkLabel = document.createElement("label");
    dom.metalinkLabel.setAttribute("for", "add-metalink-file");

    dom.metalinkDropzone = document.createElement("div");
    dom.metalinkDropzone.id = "add-metalink-dropzone";
    dom.metalinkDropzone.className = "dropzone";
    dom.metalinkDropzone.tabIndex = 0;
    dom.metalinkDropzone.setAttribute("role", "button");

    dom.metalinkInput = document.createElement("input");
    dom.metalinkInput.id = "add-metalink-file";
    dom.metalinkInput.type = "file";
    dom.metalinkInput.accept = ".meta4,.metalink,application/metalink4+xml,application/metalink+xml,application/xml,text/xml";
    dom.metalinkInput.className = "dropzone-input";
    dom.metalinkInput.tabIndex = -1;
    dom.metalinkInput.setAttribute("aria-hidden", "true");

    dom.metalinkDropPrompt = document.createElement("div");
    dom.metalinkDropPrompt.className = "dropzone-prompt";
    dom.metalinkDropHint = document.createElement("div");
    dom.metalinkDropHint.className = "dropzone-hint";

    dom.metalinkDropzone.append(dom.metalinkInput, dom.metalinkDropPrompt, dom.metalinkDropHint);

    dom.metalinkDropzone.addEventListener("click", (evt) => {
      if (evt.target !== dom.metalinkInput) {
        dom.metalinkInput.click();
      }
    });
    dom.metalinkDropzone.addEventListener("keydown", (evt) => {
      if (evt.key === "Enter" || evt.key === " ") {
        evt.preventDefault();
        dom.metalinkInput.click();
      }
    });
    dom.metalinkInput.addEventListener("change", () => {
      const file = dom.metalinkInput.files && dom.metalinkInput.files[0] ? dom.metalinkInput.files[0] : null;
      if (file) {
        setMetalinkFile(file);
      }
    });
    dom.metalinkDropzone.addEventListener("dragenter", (evt) => {
      evt.preventDefault();
      dom.metalinkDropzone.classList.add("dropzone-active");
    });
    dom.metalinkDropzone.addEventListener("dragover", (evt) => {
      evt.preventDefault();
      dom.metalinkDropzone.classList.add("dropzone-active");
    });
    dom.metalinkDropzone.addEventListener("dragleave", (evt) => {
      if (!dom.metalinkDropzone.contains(evt.relatedTarget)) {
        dom.metalinkDropzone.classList.remove("dropzone-active");
      }
    });
    dom.metalinkDropzone.addEventListener("drop", (evt) => {
      evt.preventDefault();
      dom.metalinkDropzone.classList.remove("dropzone-active");
      const files = evt.dataTransfer && evt.dataTransfer.files ? evt.dataTransfer.files : null;
      if (files && files.length > 0) {
        setMetalinkFile(files[0]);
      }
    });

    dom.metalinkFileBar = document.createElement("div");
    dom.metalinkFileBar.className = "dropzone-file hidden";
    dom.metalinkFileName = document.createElement("span");
    dom.metalinkFileName.className = "dropzone-file-name";
    dom.btnMetalinkClear = document.createElement("button");
    dom.btnMetalinkClear.type = "button";
    dom.btnMetalinkClear.className = "btn btn-sm btn-ghost";
    dom.btnMetalinkClear.addEventListener("click", () => setMetalinkFile(null));
    dom.metalinkFileBar.append(dom.metalinkFileName, dom.btnMetalinkClear);

    metalinkField.append(dom.metalinkLabel, dom.metalinkDropzone, dom.metalinkFileBar);

    const metalinkSelectField = document.createElement("div");
    metalinkSelectField.className = "field";
    dom.metalinkSelectFileLabel = document.createElement("label");
    dom.metalinkSelectFileLabel.setAttribute("for", "add-metalink-select-file");
    dom.metalinkSelectFile = document.createElement("input");
    dom.metalinkSelectFile.id = "add-metalink-select-file";
    dom.metalinkSelectFile.type = "text";
    dom.metalinkSelectFile.spellcheck = false;
    metalinkSelectField.append(dom.metalinkSelectFileLabel, dom.metalinkSelectFile);

    dom.paneMetalink.append(metalinkField, metalinkSelectField);

    dom.taxonomyRow = document.createElement("div");
    dom.taxonomyRow.id = "add-taxonomy-row";
    dom.taxonomyRow.className = "add-taxonomy-row hidden";

    dom.categoryField = document.createElement("div");
    dom.categoryField.className = "field";
    dom.categoryLabel = document.createElement("label");
    dom.categoryLabel.setAttribute("for", "add-category");
    dom.categorySelect = document.createElement("select");
    dom.categorySelect.id = "add-category";
    dom.categorySelect.className = "select-control";
    dom.categorySelect.addEventListener("change", () => {
      uiState.selectedCategory = dom.categorySelect.value || "";
      renderCategoryPreview();
    });
    dom.categoryPreview = document.createElement("div");
    dom.categoryPreview.id = "add-category-preview";
    dom.categoryPreview.className = "add-category-preview hidden";
    dom.categoryField.append(dom.categoryLabel, dom.categorySelect, dom.categoryPreview);

    dom.tagsField = document.createElement("div");
    dom.tagsField.className = "field";
    dom.tagsLabel = document.createElement("label");
    dom.tagsLabel.setAttribute("for", "add-tags-input");

    dom.tagsSelectedWrap = document.createElement("div");
    dom.tagsSelectedWrap.className = "chip-group add-tags-selected hidden";

    const tagsInputRow = document.createElement("div");
    tagsInputRow.className = "add-tags-input-row";
    dom.tagsInput = document.createElement("input");
    dom.tagsInput.id = "add-tags-input";
    dom.tagsInput.type = "text";
    dom.tagsInput.addEventListener("keydown", (evt) => {
      if (evt.key === "Enter" || evt.key === ",") {
        evt.preventDefault();
        commitTagsFromInput();
      }
    });
    dom.tagsInput.addEventListener("input", () => {
      if (uiState.tagError) {
        setTagInputError("");
      }
    });
    dom.btnAddTag = document.createElement("button");
    dom.btnAddTag.id = "btn-add-tag";
    dom.btnAddTag.type = "button";
    dom.btnAddTag.className = "btn btn-sm btn-secondary";
    dom.btnAddTag.addEventListener("click", () => {
      commitTagsFromInput();
      dom.tagsInput.focus();
    });
    tagsInputRow.append(dom.tagsInput, dom.btnAddTag);

    dom.tagsError = document.createElement("div");
    dom.tagsError.className = "field-error hidden";
    dom.tagsError.setAttribute("role", "alert");

    dom.tagsQuickPickWrap = document.createElement("div");
    dom.tagsQuickPickWrap.className = "taxonomy-quickpick hidden";
    dom.tagsQuickPickLabel = document.createElement("span");
    dom.tagsQuickPickLabel.className = "field-hint";
    dom.tagsQuickPickChips = document.createElement("div");
    dom.tagsQuickPickChips.className = "chip-group";
    dom.tagsQuickPickWrap.append(dom.tagsQuickPickLabel, dom.tagsQuickPickChips);

    dom.tagsField.append(
      dom.tagsLabel,
      dom.tagsSelectedWrap,
      tagsInputRow,
      dom.tagsError,
      dom.tagsQuickPickWrap
    );

    dom.taxonomyRow.append(dom.categoryField, dom.tagsField);

    const basicRow = document.createElement("div");
    basicRow.className = "add-basic-grid";

    dom.outField = document.createElement("div");
    dom.outField.className = "field";
    dom.outLabel = document.createElement("label");
    dom.outLabel.setAttribute("for", "add-out");
    dom.out = document.createElement("input");
    dom.out.id = "add-out";
    dom.out.type = "text";
    dom.outField.append(dom.outLabel, dom.out);

    const dirField = document.createElement("div");
    dirField.className = "field";
    dom.dirLabel = document.createElement("label");
    dom.dirLabel.setAttribute("for", "add-dir");
    dom.dir = document.createElement("input");
    dom.dir.id = "add-dir";
    dom.dir.type = "text";
    dirField.append(dom.dirLabel, dom.dir);

    const splitField = document.createElement("div");
    splitField.className = "field";
    dom.splitLabel = document.createElement("label");
    dom.splitLabel.setAttribute("for", "add-split");
    dom.split = document.createElement("input");
    dom.split.id = "add-split";
    dom.split.type = "number";
    dom.split.min = "1";
    dom.split.max = "256";
    dom.split.placeholder = "16";
    splitField.append(dom.splitLabel, dom.split);

    const limitField = document.createElement("div");
    limitField.className = "field";
    dom.limitLabel = document.createElement("label");
    dom.limitLabel.setAttribute("for", "add-limit");
    dom.limit = document.createElement("input");
    dom.limit.id = "add-limit";
    dom.limit.type = "text";
    limitField.append(dom.limitLabel, dom.limit);

    const posField = document.createElement("div");
    posField.className = "field";
    dom.positionLabel = document.createElement("label");
    dom.positionLabel.setAttribute("for", "add-position");
    dom.position = document.createElement("input");
    dom.position.id = "add-position";
    dom.position.type = "number";
    dom.position.min = "0";
    dom.position.step = "1";
    posField.append(dom.positionLabel, dom.position);

    basicRow.append(dom.outField, dirField, splitField, limitField, posField);

    const advancedWrap = document.createElement("div");
    advancedWrap.className = "add-advanced";

    const advancedHeader = document.createElement("div");
    advancedHeader.className = "add-advanced-header";

    dom.advancedToggle = document.createElement("button");
    dom.advancedToggle.id = "add-advanced-toggle";
    dom.advancedToggle.type = "button";
    dom.advancedToggle.className = "add-advanced-toggle";
    dom.advancedToggle.setAttribute("aria-expanded", "false");
    dom.advancedChevron = document.createElement("span");
    dom.advancedChevron.className = "add-advanced-chevron";
    dom.advancedChevron.setAttribute("aria-hidden", "true");
    dom.advancedChevron.textContent = "▸";
    dom.advancedToggleLabel = document.createElement("span");
    dom.advancedToggle.append(dom.advancedChevron, dom.advancedToggleLabel);
    dom.advancedToggle.addEventListener("click", () => setAdvancedOpen(!uiState.advancedOpen));

    dom.btnResetAdvanced = document.createElement("button");
    dom.btnResetAdvanced.type = "button";
    dom.btnResetAdvanced.className = "btn btn-sm btn-ghost hidden";
    dom.btnResetAdvanced.addEventListener("click", () => {
      uiState.editedAdvancedValuesByKey.clear();
      buildAdvancedOptionsDOM();
    });

    advancedHeader.append(dom.advancedToggle, dom.btnResetAdvanced);

    dom.advancedBody = document.createElement("div");
    dom.advancedBody.id = "add-advanced-body";
    dom.advancedBody.className = "add-advanced-body hidden";

    advancedWrap.append(advancedHeader, dom.advancedBody);

    const formActions = document.createElement("div");
    formActions.className = "add-form-actions";

    const pauseLaterLabel = document.createElement("label");
    pauseLaterLabel.className = "checkbox-label";
    dom.pauseLater = document.createElement("input");
    dom.pauseLater.id = "add-pause-later";
    dom.pauseLater.type = "checkbox";
    dom.pauseLater.addEventListener("change", updateSubmitButtonLabel);
    dom.pauseLaterText = document.createElement("span");
    pauseLaterLabel.append(dom.pauseLater, dom.pauseLaterText);

    const btnRow = document.createElement("div");
    btnRow.className = "button-row";

    dom.btnCancel = document.createElement("button");
    dom.btnCancel.id = "btn-add-cancel";
    dom.btnCancel.type = "button";
    dom.btnCancel.className = "btn btn-secondary";
    dom.btnCancel.addEventListener("click", closePanel);

    dom.btnSubmit = document.createElement("button");
    dom.btnSubmit.id = "btn-add-submit";
    dom.btnSubmit.type = "submit";
    dom.btnSubmit.className = "btn btn-primary";

    btnRow.append(dom.btnCancel, dom.btnSubmit);
    formActions.append(pauseLaterLabel, btnRow);

    dom.form.append(dom.paneUri, dom.paneTorrent, dom.paneMetalink, dom.taxonomyRow, basicRow, advancedWrap, formActions);
    panel.append(header, dom.form);

    panel.addEventListener("keydown", (evt) => {
      if (evt.key === "Escape" && !panel.classList.contains("hidden")) {
        evt.stopPropagation();
        closePanel();
      }
    });
  }

  function mount() {
    const panel = document.getElementById("add-panel");
    if (!panel) return;
    dom.panel = panel;

    buildPanelDOM(panel);
    buildAdvancedOptionsDOM();
    setActiveTab("uri");
    setAdvancedOpen(false);
    renderLabels();

    if (kakera.bus && typeof kakera.bus.on === "function") {
      if (uiState.unsubOpen) uiState.unsubOpen();
      if (uiState.unsubClose) uiState.unsubClose();
      if (uiState.unsubTaxonomy) uiState.unsubTaxonomy();
      uiState.unsubOpen = kakera.bus.on("add:open", openPanel);
      uiState.unsubClose = kakera.bus.on("add:close", closePanel);
      uiState.unsubTaxonomy = kakera.bus.on("taxonomy:changed", renderTaxonomyControls);
    }
  }

  function onStateChange() {
    renderTaxonomyControls();
  }

  function onLocaleChange() {
    renderLabels();
    buildAdvancedOptionsDOM();
  }

  kakera.register("add", {
    mount: mount,
    onStateChange: onStateChange,
    onLocaleChange: onLocaleChange,
  });
})();
