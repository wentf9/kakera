(() => {
  "use strict";

  const MIB = 1024 * 1024;
  const DEFAULT_MAX_BODY_BYTES = 4 * MIB;
  const BODY_RESERVE_BYTES = 65536;

  const PANEL_STATUS = Object.freeze({
    IDLE: "idle",
    LOADING: "loading",
    READY: "ready",
    DISABLED: "disabled",
    UNAUTHORIZED: "unauthorized",
    NOT_CONFIGURED: "not_configured",
    ERROR: "error",
  });

  function i18nKey(key) {
    return key;
  }

  function utf8ByteLength(str) {
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(String(str)).length;
    }
    return unescape(encodeURIComponent(String(str))).length;
  }

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function classifyApiError(err) {
    if (!err || typeof err !== "object") return PANEL_STATUS.ERROR;
    if (err.status === 401 || err.httpStatus === 401 || err.code === "unauthorized") {
      return PANEL_STATUS.UNAUTHORIZED;
    }
    if (err.status === 501 || err.httpStatus === 501 || err.code === "not_configured") {
      return PANEL_STATUS.NOT_CONFIGURED;
    }
    const msg = String(err.message || "");
    if (/\b501\b|not_configured|not configured|not implemented/i.test(msg)) {
      return PANEL_STATUS.NOT_CONFIGURED;
    }
    return PANEL_STATUS.ERROR;
  }

  function normalizeSummary(raw) {
    const domains = raw && Array.isArray(raw.domains) ? raw.domains : [];
    return {
      file_count: Math.max(0, Number(raw && raw.file_count) || 0),
      runtime_count: Math.max(0, Number(raw && raw.runtime_count) || 0),
      total_count: Math.max(0, Number(raw && raw.total_count) || 0),
      domains: domains.map((d) => ({
        domain: d && d.domain ? String(d.domain) : "",
        count: Math.max(0, Number(d && d.count) || 0),
        secure_count: Math.max(0, Number(d && d.secure_count) || 0),
        http_only_count: Math.max(0, Number(d && d.http_only_count) || 0),
        session_count: Math.max(0, Number(d && d.session_count) || 0),
        expired_count: Math.max(0, Number(d && d.expired_count) || 0),
        sources: d && Array.isArray(d.sources) ? d.sources.map(String) : [],
        names: d && Array.isArray(d.names) ? d.names.map(String) : [],
      })),
    };
  }

  function readFileAsText(file) {
    if (typeof file.text === "function") {
      return file.text();
    }
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(String(reader.result || ""));
      reader.onerror = () => reject(reader.error || new Error("Failed to read file"));
      reader.readAsText(file);
    });
  }

  // 创建 HTTP Cookie 运行时内存管理模块（仅展示脱敏元数据，绝不回显明文 Cookie 值）。
  function create(host) {
    const kakera = host && host.kakera ? host.kakera : null;

    const state = {
      sessionGen: 0,
      loadSeq: 0,
      status: PANEL_STATUS.IDLE,
      loaded: false,
      refreshing: false,
      summary: normalizeSummary(null),
      errorDesc: null,
      filterText: "",
      importContent: "",
      importMode: "merge",
      importErrorDesc: null,
      mutating: false,
      clearingDomain: "",
    };

    const tableRefs = {
      tbody: null,
      tableWrap: null,
      emptyEl: null,
      countEl: null,
      formErrorEl: null,
    };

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

    function formatErr(err) {
      if (kakera && typeof kakera.formatErrorDetail === "function") {
        return kakera.formatErrorDetail(err);
      }
      return err && err.message ? String(err.message) : t("common.unknown", null, "unknown");
    }

    function renderErrDesc(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      const params = desc.params ? Object.assign({}, desc.params) : {};
      if (desc.err) {
        params.message = formatErr(desc.err);
      }
      if (desc.key) {
        return t(desc.key, params, desc.fallback || desc.key);
      }
      return desc.fallback ? String(desc.fallback) : "";
    }

    function formatBytes(bytes) {
      if (kakera && typeof kakera.formatBytes === "function") {
        return kakera.formatBytes(bytes);
      }
      return String(bytes) + " B";
    }

    function getMaxBodyBytes() {
      if (kakera && kakera.api && typeof kakera.api.MAX_BODY_BYTES === "number" && kakera.api.MAX_BODY_BYTES > BODY_RESERVE_BYTES) {
        return kakera.api.MAX_BODY_BYTES;
      }
      return DEFAULT_MAX_BODY_BYTES;
    }

    function getCaps() {
      return (kakera && kakera.state && kakera.state.capabilities) || {};
    }

    function hasApiV1() {
      return Boolean(getCaps().apiV1);
    }

    function requestRender() {
      if (host && typeof host.requestRender === "function") {
        host.requestRender();
      }
    }

    function resetState() {
      state.sessionGen++;
      state.loadSeq++;
      state.status = hasApiV1() ? PANEL_STATUS.IDLE : PANEL_STATUS.DISABLED;
      state.loaded = false;
      state.refreshing = false;
      state.summary = normalizeSummary(null);
      state.errorDesc = null;
      state.importContent = "";
      state.importErrorDesc = null;
      state.mutating = false;
      state.clearingDomain = "";
    }

    async function loadSummary(force) {
      if (!kakera) return;
      if (!hasApiV1()) {
        state.status = PANEL_STATUS.DISABLED;
        state.loaded = false;
        state.refreshing = false;
        state.summary = normalizeSummary(null);
        state.errorDesc = null;
        requestRender();
        return;
      }
      if (!force && (state.status === PANEL_STATUS.LOADING || state.refreshing)) return;
      const seq = ++state.loadSeq;
      const gen = state.sessionGen;
      state.refreshing = true;
      if (!state.loaded) {
        state.status = PANEL_STATUS.LOADING;
      }
      state.errorDesc = null;
      requestRender();

      try {
        const res = await kakera.apiFetch("/kakera/api/v1/http/cookies", { cache: "no-cache" });
        if (seq !== state.loadSeq || gen !== state.sessionGen) return;
        state.summary = normalizeSummary(res);
        state.loaded = true;
        state.status = PANEL_STATUS.READY;
        state.errorDesc = null;
      } catch (err) {
        if (seq !== state.loadSeq || gen !== state.sessionGen) return;
        const kind = classifyApiError(err);
        state.status = kind;
        if (kind === PANEL_STATUS.UNAUTHORIZED || kind === PANEL_STATUS.NOT_CONFIGURED || kind === PANEL_STATUS.DISABLED) {
          state.loaded = false;
        }
        state.errorDesc = {
          key: i18nKey("cookies.loadError"),
          params: null,
          err: err,
          fallback: "Failed to load HTTP cookie summary: {message}",
        };
      } finally {
        if (seq === state.loadSeq && gen === state.sessionGen) {
          state.refreshing = false;
          requestRender();
        }
      }
    }

    function setFormError(desc) {
      state.importErrorDesc = desc;
      if (tableRefs.formErrorEl) {
        const text = renderErrDesc(desc);
        tableRefs.formErrorEl.textContent = text;
        tableRefs.formErrorEl.classList.toggle("hidden", !text);
      }
    }

    async function handleImportSubmit(evt) {
      evt.preventDefault();
      if (state.mutating || !kakera) return;

      const content = state.importContent;
      if (!content || !content.trim()) {
        setFormError({
          key: i18nKey("cookies.errEmptyContent"),
          fallback: "Paste Netscape cookies.txt or JSON cookie content, or choose a local file first.",
        });
        return;
      }

      const mode = state.importMode === "replace" ? "replace" : "merge";
      const payload = { content: content, mode: mode };
      const maxBody = getMaxBodyBytes();
      const bodyBytes = utf8ByteLength(JSON.stringify(payload));
      if (bodyBytes > maxBody) {
        setFormError({
          key: i18nKey("cookies.errTooLarge"),
          params: { size: formatBytes(bodyBytes), max: formatBytes(maxBody) },
          fallback: "Cookie payload ({size}) exceeds the {max} limit.",
        });
        return;
      }

      const gen = state.sessionGen;
      state.mutating = true;
      setFormError(null);
      requestRender();

      try {
        const res = await kakera.apiFetch("/kakera/api/v1/http/cookies/import", {
          method: "POST",
          body: payload,
        });
        if (gen !== state.sessionGen) return;
        const imported = Math.max(0, Number(res && res.imported) || 0);
        if (res && res.summary) {
          state.summary = normalizeSummary(res.summary);
          state.loaded = true;
        }
        // 导入成功后立即清空输入框，防止明文 Cookie 长期停留在页面 DOM/内存中。
        state.importContent = "";
        state.importErrorDesc = null;
        state.status = PANEL_STATUS.READY;
        showToast(
          "cookies.importSuccess",
          { count: imported },
          "success",
          "Imported " + imported + " cookie(s) into memory."
        );
      } catch (err) {
        if (gen !== state.sessionGen) return;
        const kind = classifyApiError(err);
        if (kind === PANEL_STATUS.UNAUTHORIZED || kind === PANEL_STATUS.NOT_CONFIGURED) {
          state.status = kind;
        } else {
          state.importErrorDesc = {
            key: i18nKey("cookies.importFailed"),
            err: err,
            fallback: "Failed to import cookies: {message}",
          };
          showError("cookies.importFailed", null, err, "Failed to import cookies: " + formatErr(err));
        }
      } finally {
        if (gen === state.sessionGen) {
          state.mutating = false;
          requestRender();
        }
      }
    }

    async function handleClearCookies(domain) {
      if (state.mutating || !kakera) return;
      const isDomain = Boolean(domain);
      const confirmOpts = isDomain
        ? {
            titleKey: "cookies.confirmClearDomainTitle",
            titleFallback: "Clear Runtime Cookies for Domain?",
            messageKey: "cookies.confirmClearDomainMessage",
            messageParams: { domain: domain },
            messageFallback: 'Remove all in-memory cookies for "' + domain + '"? File-loaded cookies will remain untouched.',
            confirmKey: "cookies.clearDomainAction",
            confirmFallback: "Clear Domain",
            danger: true,
          }
        : {
            titleKey: "cookies.confirmClearAllTitle",
            titleFallback: "Clear All In-Memory Cookies?",
            messageKey: "cookies.confirmClearAllMessage",
            messageFallback: "Remove all cookies imported via WebUI/API from memory? Cookies loaded from network.cookies_file will remain intact.",
            confirmKey: "cookies.clearAllAction",
            confirmFallback: "Clear All Runtime",
            danger: true,
          };

      const confirmed = typeof kakera.confirm === "function" ? await kakera.confirm(confirmOpts) : true;
      if (!confirmed) return;

      const gen = state.sessionGen;
      state.mutating = true;
      state.clearingDomain = domain || "";
      requestRender();

      try {
        const endpoint = isDomain
          ? "/kakera/api/v1/http/cookies?domain=" + encodeURIComponent(domain)
          : "/kakera/api/v1/http/cookies";
        const res = await kakera.apiFetch(endpoint, { method: "DELETE" });
        if (gen !== state.sessionGen) return;
        const cleared = Math.max(0, Number(res && res.cleared) || 0);
        if (res && res.summary) {
          state.summary = normalizeSummary(res.summary);
          state.loaded = true;
        }
        state.status = PANEL_STATUS.READY;
        if (isDomain) {
          showToast(
            "cookies.clearDomainSuccess",
            { count: cleared, domain: domain },
            "success",
            "Cleared " + cleared + " runtime cookie(s) for " + domain + "."
          );
        } else {
          showToast(
            "cookies.clearAllSuccess",
            { count: cleared },
            "success",
            "Cleared " + cleared + " runtime cookie(s) from memory."
          );
        }
      } catch (err) {
        if (gen !== state.sessionGen) return;
        const kind = classifyApiError(err);
        if (kind === PANEL_STATUS.UNAUTHORIZED || kind === PANEL_STATUS.NOT_CONFIGURED) {
          state.status = kind;
        } else {
          showError("cookies.clearFailed", null, err, "Failed to clear cookies: " + formatErr(err));
        }
      } finally {
        if (gen === state.sessionGen) {
          state.mutating = false;
          state.clearingDomain = "";
          requestRender();
        }
      }
    }

    function filterDomains() {
      const all = state.summary.domains || [];
      const q = state.filterText.trim().toLowerCase();
      if (!q) return all;
      return all.filter((d) => {
        if (d.domain.toLowerCase().includes(q)) return true;
        return d.names.some((name) => name.toLowerCase().includes(q));
      });
    }

    function renderDomainTableRows() {
      if (!tableRefs.tbody) return;
      const rows = filterDomains();
      const totalDomains = (state.summary.domains || []).length;

      if (tableRefs.countEl) {
        tableRefs.countEl.textContent = t(
          "cookies.domainCount",
          { shown: rows.length, total: totalDomains },
          "Showing " + rows.length + " of " + totalDomains + " domain(s)"
        );
      }

      if (rows.length === 0) {
        tableRefs.tbody.replaceChildren();
        if (tableRefs.tableWrap) tableRefs.tableWrap.classList.add("hidden");
        if (tableRefs.emptyEl) {
          tableRefs.emptyEl.textContent = totalDomains === 0
            ? t("cookies.emptyDomains", null, "No HTTP cookies are currently loaded in file or memory layers.")
            : t("cookies.emptyFiltered", null, "No domains match your filter.");
          tableRefs.emptyEl.classList.remove("hidden");
        }
        return;
      }

      if (tableRefs.tableWrap) tableRefs.tableWrap.classList.remove("hidden");
      if (tableRefs.emptyEl) tableRefs.emptyEl.classList.add("hidden");

      const rowNodes = [];
      for (const item of rows) {
        const tr = document.createElement("tr");
        tr.setAttribute("data-cookie-domain-row", item.domain);

        const tdDomain = document.createElement("td");
        tdDomain.appendChild(makeEl("span", "cookies-domain-mono", item.domain || "--"));

        const tdSources = document.createElement("td");
        const srcWrap = makeEl("div", "cookies-badges");
        for (const src of item.sources) {
          const isRuntime = src === "runtime";
          const label = isRuntime
            ? t("cookies.sourceRuntime", null, "Runtime")
            : t("cookies.sourceFile", null, "File");
          srcWrap.appendChild(
            makeEl(
              "span",
              "cookies-source-badge " + (isRuntime ? "cookies-source-badge--runtime" : "cookies-source-badge--file"),
              label
            )
          );
        }
        tdSources.appendChild(srcWrap);

        const tdCount = document.createElement("td");
        tdCount.textContent = String(item.count);

        const tdFlags = document.createElement("td");
        tdFlags.appendChild(
          makeEl(
            "span",
            "cookies-flags-text",
            t(
              "cookies.flagsSummary",
              {
                secure: item.secure_count,
                httpOnly: item.http_only_count,
                session: item.session_count,
                expired: item.expired_count,
              },
              "Secure: " + item.secure_count + " · HttpOnly: " + item.http_only_count + " · Session: " + item.session_count + " · Expired: " + item.expired_count
            )
          )
        );

        const tdNames = document.createElement("td");
        const namesWrap = makeEl("div", "cookies-names-list");
        if (item.names.length === 0) {
          namesWrap.appendChild(makeEl("span", "field-hint", "--"));
        } else {
          for (const name of item.names) {
            const chip = makeEl("span", "cookies-name-chip", name);
            chip.title = name;
            namesWrap.appendChild(chip);
          }
        }
        tdNames.appendChild(namesWrap);

        const tdAction = document.createElement("td");
        const hasRuntime = item.sources.includes("runtime");
        if (hasRuntime) {
          const btnClear = makeEl("button", "btn btn-sm btn-danger", t("cookies.clearDomainBtn", null, "Clear Runtime"));
          btnClear.type = "button";
          btnClear.setAttribute("data-cookies-clear-domain", item.domain);
          btnClear.disabled = state.mutating;
          btnClear.addEventListener("click", () => handleClearCookies(item.domain));
          tdAction.appendChild(btnClear);
        } else {
          tdAction.appendChild(makeEl("span", "field-hint", t("cookies.fileLayerOnly", null, "File only")));
        }

        tr.append(tdDomain, tdSources, tdCount, tdFlags, tdNames, tdAction);
        rowNodes.push(tr);
      }
      tableRefs.tbody.replaceChildren(...rowNodes);
    }

    function renderSection() {
      tableRefs.tbody = null;
      tableRefs.tableWrap = null;
      tableRefs.emptyEl = null;
      tableRefs.countEl = null;
      tableRefs.formErrorEl = null;

      const sec = makeEl("section", "settings-section cookies-section");
      sec.setAttribute("data-cookies-status", state.status);

      const head = makeEl("div", "settings-section-head");
      const titleWrap = makeEl("div", "");
      titleWrap.appendChild(makeEl("h3", "settings-section-title", t("cookies.title", null, "HTTP Cookies (In-Memory)")));
      titleWrap.appendChild(
        makeEl(
          "p",
          "settings-section-desc",
          t(
            "cookies.subtitle",
            null,
            "Inspect domain metadata summaries across file and runtime layers, import Netscape or JSON cookies into memory, or clear runtime entries. Plaintext cookie values are never returned."
          )
        )
      );
      const headActions = makeEl("div", "button-row");
      if (getCaps().hasRuntimeConfig && host && typeof host.navigateSection === "function") {
        const cfgBtn = makeEl("button", "btn btn-secondary btn-sm", t("cookies.openNetworkConfig", null, "Configure cookies_file"));
        cfgBtn.type = "button";
        cfgBtn.setAttribute("data-cookies-open-config", "true");
        cfgBtn.addEventListener("click", () => host.navigateSection("cfg-network"));
        headActions.appendChild(cfgBtn);
      }
      const refreshBtn = makeEl("button", "btn btn-secondary btn-sm", t("cookies.refresh", null, "Refresh"));
      refreshBtn.type = "button";
      refreshBtn.setAttribute("data-cookies-refresh", "true");
      refreshBtn.disabled = state.status === PANEL_STATUS.LOADING || state.refreshing || state.mutating;
      refreshBtn.addEventListener("click", () => loadSummary(true));
      headActions.appendChild(refreshBtn);

      head.append(titleWrap, headActions);
      sec.appendChild(head);

      const notice = makeEl("div", "cookies-ephemeral-banner");
      notice.setAttribute("data-cookies-ephemeral-notice", "true");
      notice.appendChild(
        makeEl(
          "span",
          "",
          t(
            "cookies.memoryOnlyNotice",
            null,
            "Cookies imported here are stored in memory only and cleared automatically when Kakera restarts. For persistent cookies, configure network.cookies_file."
          )
        )
      );
      sec.appendChild(notice);

      if (state.status === PANEL_STATUS.DISABLED) {
        sec.appendChild(makeEl("div", "settings-empty", t("cookies.apiUnavailable", null, "Native API v1 is unavailable. HTTP cookie management requires Native API v1.")));
        return sec;
      }
      if (state.status === PANEL_STATUS.UNAUTHORIZED) {
        sec.appendChild(makeEl("div", "settings-empty", t("cookies.unauthorized", null, "Authentication required. Apply a valid API Secret in the top bar to manage HTTP cookies.")));
        return sec;
      }
      if (state.status === PANEL_STATUS.NOT_CONFIGURED) {
        sec.appendChild(makeEl("div", "settings-empty", t("cookies.notConfigured", null, "HTTP cookie store is not configured on this daemon.")));
        return sec;
      }
      if (state.status === PANEL_STATUS.LOADING && !state.loaded) {
        sec.appendChild(makeEl("div", "settings-empty", t("cookies.loading", null, "Loading HTTP cookie summary...")));
        return sec;
      }
      if (state.status === PANEL_STATUS.ERROR) {
        if (!state.loaded) {
          const errWrap = makeEl("div", "settings-empty");
          errWrap.appendChild(makeEl("p", "", renderErrDesc(state.errorDesc)));
          const retryBtn = makeEl("button", "btn btn-secondary btn-sm", t("cookies.retry", null, "Retry"));
          retryBtn.type = "button";
          retryBtn.addEventListener("click", () => loadSummary(true));
          errWrap.appendChild(retryBtn);
          sec.appendChild(errWrap);
          return sec;
        }
        const errNotice = makeEl("div", "settings-notice settings-notice--warn auto-notice-row");
        errNotice.appendChild(makeEl("span", "", renderErrDesc(state.errorDesc)));
        const retryBtn = makeEl("button", "btn btn-secondary btn-sm", t("cookies.retry", null, "Retry"));
        retryBtn.type = "button";
        retryBtn.addEventListener("click", () => loadSummary(true));
        errNotice.appendChild(retryBtn);
        sec.appendChild(errNotice);
      }

      // 顶部统计摘要卡片。
      const statsGrid = makeEl("div", "cookies-summary-grid");
      const statItems = [
        [t("cookies.statFileCount", null, "File Layer"), String(state.summary.file_count)],
        [t("cookies.statRuntimeCount", null, "Memory Layer"), String(state.summary.runtime_count)],
        [t("cookies.statTotalCount", null, "Total Cookies"), String(state.summary.total_count)],
        [t("cookies.statDomains", null, "Domains"), String(state.summary.domains.length)],
      ];
      for (const [label, val] of statItems) {
        const card = makeEl("div", "cookies-stat-card");
        card.appendChild(makeEl("span", "cookies-stat-label", label));
        card.appendChild(makeEl("strong", "cookies-stat-value", val));
        statsGrid.appendChild(card);
      }
      sec.appendChild(statsGrid);

      // 在线导入表单（支持粘贴文本或加载本地文件）。
      const importForm = makeEl("form", "cookies-import-card");
      importForm.setAttribute("data-cookies-import-form", "true");
      importForm.noValidate = true;
      importForm.addEventListener("submit", handleImportSubmit);

      const importHead = makeEl("div", "cookies-import-head");
      importHead.appendChild(makeEl("h4", "cookies-import-title", t("cookies.importTitle", null, "Import Cookies into Memory")));

      const fileInput = document.createElement("input");
      fileInput.type = "file";
      fileInput.className = "cookies-file-input";
      fileInput.accept = ".txt,.json,text/plain,application/json";
      fileInput.setAttribute("data-cookies-file-input", "true");

      const chooseFileBtn = makeEl("button", "btn btn-secondary btn-sm", t("cookies.chooseFile", null, "Load from File..."));
      chooseFileBtn.type = "button";
      chooseFileBtn.disabled = state.mutating;
      chooseFileBtn.addEventListener("click", () => fileInput.click());

      const textarea = document.createElement("textarea");
      textarea.className = "cookies-textarea";
      textarea.id = "cookies-import-content";
      textarea.setAttribute("data-cookies-content", "true");
      textarea.spellcheck = false;
      textarea.placeholder = t(
        "cookies.importPlaceholder",
        null,
        "Paste Netscape cookies.txt lines (including #HttpOnly_) or browser-exported JSON array..."
      );
      textarea.value = state.importContent;
      textarea.disabled = state.mutating;
      textarea.addEventListener("input", () => {
        state.importContent = textarea.value;
        if (state.importErrorDesc) {
          setFormError(null);
        }
      });

      fileInput.addEventListener("change", async () => {
        const file = fileInput.files && fileInput.files[0] ? fileInput.files[0] : null;
        fileInput.value = "";
        if (!file) return;
        if (file.size <= 0) {
          setFormError({
            key: i18nKey("cookies.errFileEmpty"),
            fallback: "The selected cookie file is empty.",
          });
          return;
        }
        const maxBytes = getMaxBodyBytes() - BODY_RESERVE_BYTES;
        if (file.size > maxBytes) {
          setFormError({
            key: i18nKey("cookies.errTooLarge"),
            params: { size: formatBytes(file.size), max: formatBytes(maxBytes) },
            fallback: "Cookie payload ({size}) exceeds the {max} limit.",
          });
          return;
        }
        try {
          const text = await readFileAsText(file);
          state.importContent = text;
          textarea.value = text;
          setFormError(null);
        } catch (readErr) {
          setFormError({
            key: i18nKey("cookies.errFileRead"),
            err: readErr,
            fallback: "Failed to read cookie file: {message}",
          });
        }
      });

      importHead.append(chooseFileBtn, fileInput);

      const controls = makeEl("div", "cookies-import-controls");
      const leftCtrl = makeEl("div", "cookies-import-left");
      const modeLabel = makeEl("label", "field-hint", t("cookies.modeLabel", null, "Import mode:"));
      modeLabel.setAttribute("for", "cookies-import-mode");

      const modeSelect = document.createElement("select");
      modeSelect.id = "cookies-import-mode";
      modeSelect.className = "select-control";
      modeSelect.setAttribute("data-cookies-mode", "true");
      modeSelect.disabled = state.mutating;
      const optMerge = document.createElement("option");
      optMerge.value = "merge";
      optMerge.textContent = t("cookies.modeMerge", null, "Merge (update matching, keep existing)");
      const optReplace = document.createElement("option");
      optReplace.value = "replace";
      optReplace.textContent = t("cookies.modeReplace", null, "Replace (overwrite memory layer)");
      modeSelect.append(optMerge, optReplace);
      modeSelect.value = state.importMode;
      modeSelect.addEventListener("change", () => {
        state.importMode = modeSelect.value === "replace" ? "replace" : "merge";
      });
      leftCtrl.append(modeLabel, modeSelect);

      const rightCtrl = makeEl("div", "cookies-import-right");
      const importBtn = makeEl(
        "button",
        "btn btn-primary btn-sm",
        state.mutating ? t("cookies.importing", null, "Importing...") : t("cookies.importBtn", null, "Import to Memory")
      );
      importBtn.type = "submit";
      importBtn.setAttribute("data-cookies-submit", "true");
      importBtn.disabled = state.mutating;
      rightCtrl.appendChild(importBtn);

      controls.append(leftCtrl, rightCtrl);

      const formErrEl = makeEl(
        "div",
        "cookies-error-inline" + (state.importErrorDesc ? "" : " hidden"),
        renderErrDesc(state.importErrorDesc)
      );
      formErrEl.setAttribute("role", "alert");
      tableRefs.formErrorEl = formErrEl;

      importForm.append(importHead, textarea, controls, formErrEl);
      sec.appendChild(importForm);

      // 域名摘要过滤与一键清空工具栏。
      const toolbar = makeEl("div", "cookies-toolbar");
      const filterInput = document.createElement("input");
      filterInput.type = "search";
      filterInput.className = "cookies-filter-input";
      filterInput.setAttribute("data-cookies-filter", "true");
      filterInput.placeholder = t("cookies.filterPlaceholder", null, "Filter by domain or cookie name...");
      filterInput.value = state.filterText;
      filterInput.addEventListener("input", () => {
        state.filterText = filterInput.value;
        renderDomainTableRows();
      });

      const rightBar = makeEl("div", "button-row");
      const countEl = makeEl("span", "field-hint", "");
      tableRefs.countEl = countEl;

      const clearAllBtn = makeEl("button", "btn btn-danger btn-sm", t("cookies.clearAllBtn", null, "Clear All Memory Cookies"));
      clearAllBtn.type = "button";
      clearAllBtn.setAttribute("data-cookies-clear-all", "true");
      clearAllBtn.disabled = state.mutating || state.summary.runtime_count === 0;
      clearAllBtn.addEventListener("click", () => handleClearCookies(""));

      rightBar.append(countEl, clearAllBtn);
      toolbar.append(filterInput, rightBar);
      sec.appendChild(toolbar);

      // 按域名脱敏摘要表。
      const tableWrap = makeEl("div", "table-wrap cookies-table-wrap");
      const table = makeEl("table", "cookies-table");
      table.setAttribute("data-cookies-table", "true");

      const thead = document.createElement("thead");
      const headRow = document.createElement("tr");
      const cols = [
        t("cookies.colDomain", null, "Domain"),
        t("cookies.colSources", null, "Sources"),
        t("cookies.colCount", null, "Count"),
        t("cookies.colAttributes", null, "Attributes"),
        t("cookies.colNames", null, "Cookie Names"),
        t("cookies.colActions", null, "Actions"),
      ];
      for (const colTitle of cols) {
        const th = document.createElement("th");
        th.scope = "col";
        th.textContent = colTitle;
        headRow.appendChild(th);
      }
      thead.appendChild(headRow);

      const tbody = document.createElement("tbody");
      table.append(thead, tbody);
      tableWrap.appendChild(table);

      const emptyEl = makeEl("div", "settings-empty hidden", "");
      tableRefs.tbody = tbody;
      tableRefs.tableWrap = tableWrap;
      tableRefs.emptyEl = emptyEl;

      sec.append(tableWrap, emptyEl);
      renderDomainTableRows();

      return sec;
    }

    function onActivate(force) {
      if (!hasApiV1()) {
        state.status = PANEL_STATUS.DISABLED;
        requestRender();
        return;
      }
      if (force || state.status === PANEL_STATUS.IDLE || state.status === PANEL_STATUS.DISABLED || state.status === PANEL_STATUS.ERROR) {
        loadSummary(Boolean(force));
      }
    }

    function onSessionReset() {
      resetState();
    }

    function onAuthChanged() {
      resetState();
    }

    function onStateChange() {
      const apiReady = hasApiV1();
      if (!apiReady && state.status !== PANEL_STATUS.DISABLED) {
        state.loadSeq++;
        state.status = PANEL_STATUS.DISABLED;
        state.loaded = false;
        state.refreshing = false;
        state.summary = normalizeSummary(null);
        if (host && typeof host.isActive === "function" && host.isActive()) {
          requestRender();
        }
      } else if (apiReady && state.status === PANEL_STATUS.DISABLED) {
        state.status = PANEL_STATUS.IDLE;
        if (host && typeof host.isActive === "function" && host.isActive()) {
          loadSummary(true);
        }
      }
    }

    return {
      renderSection,
      onActivate,
      onSessionReset,
      onAuthChanged,
      onStateChange,
      refresh: loadSummary,
    };
  }

  globalThis.kakeraCookies = Object.freeze({ create });
})();
