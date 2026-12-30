(() => {
  "use strict";

  const RELOCATE_ACTIONS = Object.freeze([
    "relocated",
    "dry_run",
    "ambiguous",
    "settling",
    "error",
  ]);

  const RELOCATE_DECISIONS = Object.freeze([
    "would_relocate",
    "ambiguous",
    "not_found",
    "skipped",
    "error",
  ]);

  const MAX_RELOCATE_HINTS = 64;

  const EXAMPLE_DRAFT_RULE = Object.freeze({
    id: "external-library-sync",
    enabled: true,
    match: {
      protocols: ["bt"],
      states: ["seeding", "error:not_found"],
      source_prefixes: ["/downloads/incoming"],
    },
    source_check: "any_missing",
    verify_mode: "auto",
    locators: [
      {
        type: "http_json",
        scope: "pass",
        method: "GET",
        url: "https://service.example/transfers/done",
        extract_spec: {
          items_path: "items",
          extract: [{ path: "destination" }],
        },
        path_maps: [{ from: "/remote", to: "/data/library" }],
        strip_file_suffixes: true,
      },
      {
        type: "local_scan",
        roots: ["/data/library"],
        max_depth: 4,
      },
    ],
    action: {
      auto_resume: true,
      resume: true,
      dry_run: false,
    },
  });

  function hasASCIICtrl(str) {
    const s = String(str);
    for (let i = 0; i < s.length; i++) {
      const c = s.charCodeAt(i);
      if (c < 0x20 || c === 0x7f) return true;
    }
    return false;
  }

  function hasNulByte(str) {
    return String(str).indexOf("\u0000") !== -1;
  }

  function isForbiddenApiError(err) {
    if (!err || typeof err !== "object") return false;
    return Boolean(
      err.isForbidden ||
        err.status === 403 ||
        err.httpStatus === 403 ||
        err.code === "forbidden"
    );
  }

  function makeErr(key, params, fallback, err) {
    return {
      key: key || "",
      params: params || null,
      fallback: fallback !== undefined ? fallback : "",
      err: err || null,
    };
  }

  function i18nKey(key) {
    return key;
  }

  function parseRelocateHintsText(raw) {
    const text = String(raw === undefined || raw === null ? "" : raw);
    const lines = text.split(/\r?\n/);
    const hints = [];
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i].trim();
      if (!line) continue;
      if (hasASCIICtrl(line) || hasNulByte(line)) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errControlChars"),
            null,
            "Value must not contain control characters."
          ),
        };
      }
      hints.push(line);
      if (hints.length > MAX_RELOCATE_HINTS) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.relocateErrTooManyHints"),
            { max: MAX_RELOCATE_HINTS },
            "Maximum of {max} hint paths exceeded."
          ),
        };
      }
    }
    return { ok: true, hints };
  }

  function parseRelocateSampleResponse(raw) {
    const text = String(raw === undefined || raw === null ? "" : raw);
    if (hasNulByte(text)) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errControlChars"),
          null,
          "Value must not contain control characters."
        ),
      };
    }
    const trimmed = text.trim();
    if (!trimmed) {
      return { ok: true, empty: true, value: undefined };
    }
    try {
      const parsed = JSON.parse(trimmed);
      return { ok: true, empty: false, value: parsed, format: "json" };
    } catch (_) {
      // Fallback: check NDJSON (each non-empty line must be valid JSON).
      const lines = trimmed.split(/\r?\n/);
      let nonEmptyCount = 0;
      for (let i = 0; i < lines.length; i++) {
        const line = lines[i].trim();
        if (!line) continue;
        nonEmptyCount++;
        try {
          JSON.parse(line);
        } catch (_lineErr) {
          return {
            ok: false,
            error: makeErr(
              i18nKey("automation.relocateErrInvalidSample"),
              null,
              "Sample response must be valid JSON or NDJSON (one valid JSON value per line)."
            ),
          };
        }
      }
      if (nonEmptyCount === 0) {
        return { ok: true, empty: true, value: undefined };
      }
      return { ok: true, empty: false, value: trimmed, format: "ndjson" };
    }
  }

  function buildRelocateTestPayload(form) {
    const f = form || {};
    const mode = f.mode === "draft" ? "draft" : "saved";
    const body = {};

    if (mode === "saved") {
      const ruleId = String(f.ruleId || "").trim();
      if (!ruleId) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.relocateErrSelectRule"),
            null,
            "Select a saved relocate rule to test."
          ),
        };
      }
      if (hasASCIICtrl(ruleId) || hasNulByte(ruleId)) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errControlChars"),
            null,
            "Value must not contain control characters."
          ),
        };
      }
      body.rule_id = ruleId;
    } else {
      const draftRaw = String(f.draftJson || "").trim();
      if (!draftRaw) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.relocateErrDraftRequired"),
            null,
            "Enter a draft relocate rule JSON object."
          ),
        };
      }
      let parsedRule;
      try {
        parsedRule = JSON.parse(draftRaw);
      } catch (err) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.relocateErrDraftInvalidJson"),
            { message: err && err.message ? String(err.message) : "invalid JSON" },
            "Draft rule must be valid JSON: {message}"
          ),
        };
      }
      if (!parsedRule || typeof parsedRule !== "object" || Array.isArray(parsedRule)) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.relocateErrDraftMustBeObject"),
            null,
            "Draft rule JSON must be an object."
          ),
        };
      }
      if (typeof parsedRule.id !== "string" || !parsedRule.id.trim()) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.relocateErrDraftIdRequired"),
            null,
            'Draft rule must specify a non-empty "id".'
          ),
        };
      }
      if (!Array.isArray(parsedRule.locators) || parsedRule.locators.length === 0) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.relocateErrDraftLocatorsRequired"),
            null,
            'Draft rule must include a non-empty "locators" array.'
          ),
        };
      }
      body.rule = parsedRule;
    }

    const taskId = String(f.taskId || "").trim();
    if (taskId) {
      if (hasASCIICtrl(taskId) || hasNulByte(taskId)) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errControlChars"),
            null,
            "Value must not contain control characters."
          ),
        };
      }
      body.task_id = taskId;
    }

    const hintsRes = parseRelocateHintsText(f.hintsText);
    if (!hintsRes.ok) return hintsRes;
    if (hintsRes.hints.length > 0) {
      body.hints = hintsRes.hints;
    }

    const sampleRes = parseRelocateSampleResponse(f.sampleResponseText);
    if (!sampleRes.ok) return sampleRes;
    if (!sampleRes.empty) {
      body.sample_response = sampleRes.value;
    }

    return { ok: true, payload: body };
  }

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function create(deps) {
    const d = deps || {};
    const kakera = d.kakera || globalThis.kakera;
    const host = d.host || null;
    const PANEL_STATUS = d.PANEL_STATUS || {
      IDLE: "idle",
      LOADING: "loading",
      READY: "ready",
      DISABLED: "disabled",
      UNAUTHORIZED: "unauthorized",
      NOT_CONFIGURED: "not_configured",
      ERROR: "error",
    };
    const PAGE_LIMIT = Number(d.PAGE_LIMIT) > 0 ? Number(d.PAGE_LIMIT) : 25;
    const t = typeof d.t === "function" ? d.t : (_k, _p, fb) => String(fb || "");
    const showToast = typeof d.showToast === "function" ? d.showToast : () => {};
    const formatErrorDetail =
      typeof d.formatErrorDetail === "function"
        ? d.formatErrorDetail
        : (err) => String((err && err.message) || "Unknown error");
    const renderErr =
      typeof d.renderErr === "function"
        ? d.renderErr
        : (desc) => (desc && desc.fallback ? String(desc.fallback) : "");
    const formatTimestamp =
      typeof d.formatTimestamp === "function"
        ? d.formatTimestamp
        : (ts) => (ts ? String(ts) : "--");
    const getCaps =
      typeof d.getCaps === "function"
        ? d.getCaps
        : () => (kakera && kakera.state && kakera.state.capabilities) || {};
    const requestRender =
      typeof d.requestRender === "function" ? d.requestRender : () => {};
    const renderStatusBanner =
      typeof d.renderStatusBanner === "function" ? d.renderStatusBanner : () => null;
    const makeTaskIdButton =
      typeof d.makeTaskIdButton === "function"
        ? d.makeTaskIdButton
        : (id) => makeEl("span", "table-mono", String(id));
    const renderPagination =
      typeof d.renderPagination === "function" ? d.renderPagination : () => makeEl("div", "");
    const classifyApiError =
      typeof d.classifyApiError === "function"
        ? d.classifyApiError
        : () => PANEL_STATUS.ERROR;

    function makeDefaultTester() {
      return {
        open: false,
        mode: "saved",
        ruleId: "",
        draftJson: "",
        redactedNotice: false,
        taskId: "",
        hintsText: "",
        sampleResponseText: "",
        loading: false,
        error: null,
        forbidden: false,
        result: null,
      };
    }

    const st = {
      status: PANEL_STATUS.IDLE,
      data: null,
      refreshing: false,
      error: null,
      reconciling: false,
      reconcilingRuleId: "",
      reconcilingDryRun: false,
      lastReconcile: null,
      lastReconcileDryRun: false,

      tester: makeDefaultTester(),

      histStatus: PANEL_STATUS.IDLE,
      histLoaded: false,
      histRefreshing: false,
      histError: null,
      histRuleId: "",
      histTaskId: "",
      histAction: "",
      histOffset: 0,
      histTotal: 0,
      histItems: [],
    };

    let sessionGen = 0;
    let statusSeq = 0;
    let histSeq = 0;
    let testSeq = 0;

    function fetchRelocateStatus() {
      if (kakera && kakera.api && typeof kakera.api.getRelocateStatus === "function") {
        return kakera.api.getRelocateStatus({ cache: "no-cache" });
      }
      return kakera.apiFetch("/kakera/api/v1/relocate/status", { cache: "no-cache" });
    }

    function postRelocateReconcile(body) {
      if (kakera && kakera.api && typeof kakera.api.reconcileRelocate === "function") {
        return kakera.api.reconcileRelocate(body);
      }
      return kakera.apiFetch("/kakera/api/v1/relocate/reconcile", {
        method: "POST",
        body,
      });
    }

    function postRelocateTest(body) {
      if (kakera && kakera.api && typeof kakera.api.testRelocateRule === "function") {
        return kakera.api.testRelocateRule(body);
      }
      return kakera.apiFetch("/kakera/api/v1/relocate/test", {
        method: "POST",
        body,
      });
    }

    function fetchRelocateHistory(query) {
      if (kakera && kakera.api && typeof kakera.api.listRelocateHistory === "function") {
        return kakera.api.listRelocateHistory(query, { cache: "no-cache" });
      }
      const params = new URLSearchParams();
      if (query.rule_id) params.set("rule_id", String(query.rule_id));
      if (query.task_id) params.set("task_id", String(query.task_id));
      if (query.action) params.set("action", String(query.action));
      params.set("limit", String(query.limit));
      params.set("offset", String(query.offset));
      return kakera.apiFetch("/kakera/api/v1/relocate/history?" + params.toString(), {
        cache: "no-cache",
      });
    }

    function reset() {
      sessionGen++;
      statusSeq++;
      histSeq++;
      testSeq++;

      st.status = PANEL_STATUS.IDLE;
      st.data = null;
      st.refreshing = false;
      st.error = null;
      st.reconciling = false;
      st.reconcilingRuleId = "";
      st.reconcilingDryRun = false;
      st.lastReconcile = null;
      st.lastReconcileDryRun = false;

      st.tester = makeDefaultTester();

      st.histStatus = PANEL_STATUS.IDLE;
      st.histLoaded = false;
      st.histRefreshing = false;
      st.histError = null;
      st.histOffset = 0;
      st.histTotal = 0;
      st.histItems = [];
    }

    function setDisabled() {
      reset();
      st.status = PANEL_STATUS.DISABLED;
      st.histStatus = PANEL_STATUS.DISABLED;
    }

    async function loadStatus(force) {
      if (!getCaps().apiV1) {
        st.status = PANEL_STATUS.DISABLED;
        st.refreshing = false;
        requestRender();
        return;
      }
      if (!force && (st.status === PANEL_STATUS.LOADING || st.refreshing)) return;
      const seq = ++statusSeq;
      const hasData = st.data !== null;
      st.refreshing = true;
      if (!hasData) {
        st.status = PANEL_STATUS.LOADING;
      }
      st.error = null;
      requestRender();
      try {
        const data = await fetchRelocateStatus();
        if (seq !== statusSeq) return;
        st.data = data && typeof data === "object" ? data : { rules: [] };
        if (!Array.isArray(st.data.rules)) st.data.rules = [];
        if (st.tester.mode === "saved" && !st.tester.ruleId && st.data.rules.length > 0) {
          st.tester.ruleId = String(st.data.rules[0].id || "");
        }
        st.status = PANEL_STATUS.READY;
        st.error = null;
      } catch (err) {
        if (seq !== statusSeq) return;
        st.status = classifyApiError(err);
        if (st.status === PANEL_STATUS.UNAUTHORIZED || st.status === PANEL_STATUS.NOT_CONFIGURED || st.status === PANEL_STATUS.DISABLED) {
          st.data = null;
        }
        if (st.status === PANEL_STATUS.ERROR) {
          st.error = makeErr(
            i18nKey("automation.relocateLoadFailed"),
            null,
            "Failed to load relocate status: {message}",
            err
          );
        }
      } finally {
        if (seq === statusSeq) {
          st.refreshing = false;
          requestRender();
        }
      }
    }

    async function loadHistory(force) {
      if (!getCaps().apiV1) {
        st.histStatus = PANEL_STATUS.DISABLED;
        st.histLoaded = false;
        st.histRefreshing = false;
        requestRender();
        return;
      }
      if (!force && (st.histStatus === PANEL_STATUS.LOADING || st.histRefreshing)) return;
      const seq = ++histSeq;
      st.histRefreshing = true;
      if (!st.histLoaded) {
        st.histStatus = PANEL_STATUS.LOADING;
      }
      st.histError = null;
      requestRender();

      const query = {
        rule_id: st.histRuleId,
        task_id: st.histTaskId.trim(),
        action: st.histAction,
        limit: PAGE_LIMIT,
        offset: st.histOffset,
      };
      try {
        const page = await fetchRelocateHistory(query);
        if (seq !== histSeq) return;
        st.histTotal = Number((page && page.total) || 0);
        st.histItems = page && Array.isArray(page.items) ? page.items : [];
        st.histLoaded = true;
        st.histStatus = PANEL_STATUS.READY;
        st.histError = null;
      } catch (err) {
        if (seq !== histSeq) return;
        st.histStatus = classifyApiError(err);
        if (st.histStatus === PANEL_STATUS.UNAUTHORIZED || st.histStatus === PANEL_STATUS.NOT_CONFIGURED || st.histStatus === PANEL_STATUS.DISABLED) {
          st.histLoaded = false;
        }
        if (st.histStatus === PANEL_STATUS.ERROR) {
          st.histError = makeErr(
            i18nKey("automation.relocateHistLoadFailed"),
            null,
            "Failed to load relocate history: {message}",
            err
          );
        }
      } finally {
        if (seq === histSeq) {
          st.histRefreshing = false;
          requestRender();
        }
      }
    }

    function ensureLoaded(force) {
      if (!getCaps().apiV1) {
        requestRender();
        return;
      }
      if (force || st.status === PANEL_STATUS.IDLE || st.status === PANEL_STATUS.ERROR) {
        loadStatus(force);
      }
      if (force || st.histStatus === PANEL_STATUS.IDLE || st.histStatus === PANEL_STATUS.ERROR) {
        loadHistory(force);
      }
    }

    async function triggerReconcile(opts) {
      if (st.reconciling) return;
      const cfg = opts || {};
      const ruleId = cfg.ruleId ? String(cfg.ruleId) : "";
      const dryRun = Boolean(cfg.dryRun);
      const gen = sessionGen;

      st.reconciling = true;
      st.reconcilingRuleId = ruleId;
      st.reconcilingDryRun = dryRun;
      requestRender();

      try {
        const body = {};
        if (ruleId) body.rule_id = ruleId;
        if (dryRun) body.dry_run = true;
        const res = await postRelocateReconcile(body);
        if (gen !== sessionGen) return;

        const safeRes = res && typeof res === "object" ? res : {};
        if (!Array.isArray(safeRes.items)) safeRes.items = [];
        st.lastReconcile = safeRes;
        st.lastReconcileDryRun = dryRun;

        const evaluated = Number(safeRes.evaluated || 0);
        const relocated = Number(safeRes.relocated || 0);
        const dryRunCount = Number(safeRes.dry_run || 0);
        const ambiguous = Number(safeRes.ambiguous || 0);
        const settling = Number(safeRes.settling || 0);
        const errors = Number(safeRes.errors || 0);
        const tone = errors > 0 ? "warn" : ambiguous > 0 ? "warn" : "ok";

        if (dryRun) {
          showToast(
            "automation.relocateDryRunDone",
            {
              evaluated,
              wouldRelocate: dryRunCount,
              ambiguous,
              settling,
              errors,
            },
            tone,
            "Dry-run complete: {evaluated} evaluated, {wouldRelocate} would relocate, {ambiguous} ambiguous, {settling} settling, {errors} errors."
          );
        } else {
          showToast(
            "automation.relocateReconcileDone",
            {
              evaluated,
              relocated,
              ambiguous,
              settling,
              errors,
            },
            tone,
            "Reconcile complete: {evaluated} evaluated, {relocated} relocated, {ambiguous} ambiguous, {settling} settling, {errors} errors."
          );
        }
        await Promise.all([loadStatus(true), loadHistory(true)]);
      } catch (err) {
        if (gen !== sessionGen) return;
        const cls = classifyApiError(err);
        if (cls === PANEL_STATUS.UNAUTHORIZED || cls === PANEL_STATUS.NOT_CONFIGURED) {
          st.status = cls;
        } else {
          showToast(
            "automation.relocateReconcileFailed",
            { message: formatErrorDetail(err) },
            "error",
            "Reconcile failed: {message}"
          );
        }
      } finally {
        if (gen === sessionGen) {
          st.reconciling = false;
          st.reconcilingRuleId = "";
          st.reconcilingDryRun = false;
          requestRender();
        }
      }
    }

    function openTester(opts) {
      const cfg = opts || {};
      const ts = st.tester;
      ts.open = true;
      ts.error = null;
      ts.forbidden = false;
      if (cfg.mode === "draft" || cfg.mode === "saved") {
        ts.mode = cfg.mode;
      }
      if (cfg.ruleId !== undefined) {
        ts.ruleId = String(cfg.ruleId || "");
        ts.result = null;
      } else if (ts.mode === "saved" && !ts.ruleId && st.data && Array.isArray(st.data.rules) && st.data.rules.length > 0) {
        ts.ruleId = String(st.data.rules[0].id || "");
      }
      if (cfg.draftJson !== undefined) {
        ts.draftJson = String(cfg.draftJson || "");
        ts.result = null;
      } else if (ts.mode === "draft" && !ts.draftJson) {
        ts.draftJson = JSON.stringify(EXAMPLE_DRAFT_RULE, null, 2);
      }
      ts.redactedNotice = ts.mode === "draft" && Boolean(cfg.redactedNotice);
      requestRender();
    }

    async function runDiagnosticTest(errWrap, errText) {
      const ts = st.tester;
      if (ts.loading) return;

      const built = buildRelocateTestPayload(ts);
      if (!built.ok) {
        const hadForbidden = ts.forbidden;
        ts.error = built.error;
        ts.forbidden = false;
        if (errWrap && errText && !hadForbidden) {
          errText.textContent = renderErr(built.error);
          errWrap.classList.remove("hidden");
        } else {
          requestRender();
        }
        return;
      }

      const seq = ++testSeq;
      ts.loading = true;
      ts.error = null;
      ts.forbidden = false;
      requestRender();

      try {
        const res = await postRelocateTest(built.payload);
        if (seq !== testSeq) return;
        const safe = res && typeof res === "object" ? res : { rule_id: "", tasks: [] };
        if (!Array.isArray(safe.tasks)) safe.tasks = [];
        ts.result = safe;
        ts.error = null;
        ts.forbidden = false;
      } catch (err) {
        if (seq !== testSeq) return;
        if (isForbiddenApiError(err)) {
          ts.forbidden = true;
          ts.error = makeErr(
            i18nKey("automation.relocateTestForbidden"),
            null,
            "Rule testing requires privileged authentication (HTTP 403). Sign in with your server.secret API secret in the top bar and click Apply."
          );
        } else {
          ts.forbidden = false;
          ts.error = makeErr(
            i18nKey("automation.relocateTestFailed"),
            null,
            "Diagnostic test failed: {message}",
            err
          );
        }
      } finally {
        if (seq === testSeq) {
          ts.loading = false;
          requestRender();
        }
      }
    }

    function makeActionBadge(action) {
      const a = String(action || "unknown");
      let cls = "badge badge-muted";
      if (a === "relocated") cls = "badge badge-ok";
      else if (a === "dry_run") cls = "badge badge-active";
      else if (a === "ambiguous" || a === "settling") cls = "badge badge-warn";
      else if (a === "error") cls = "badge badge-err";
      return makeEl("span", cls, t("automation.relocateAction." + a, null, a));
    }

    function makeDecisionBadge(decision) {
      const dec = String(decision || "unknown");
      let cls = "badge badge-muted";
      if (dec === "would_relocate") cls = "badge badge-ok";
      else if (dec === "ambiguous") cls = "badge badge-warn";
      else if (dec === "error") cls = "badge badge-err";
      return makeEl("span", cls, t("automation.relocateDecision." + dec, null, dec));
    }

    function formatLocatorLabel(kind, index) {
      const k = String(kind || "").trim();
      const idx = Number(index);
      if (!k) {
        return Number.isInteger(idx) && idx >= 0 ? "#" + String(idx) : "--";
      }
      if (Number.isInteger(idx) && idx >= 0) {
        return k + " (#" + String(idx) + ")";
      }
      return k;
    }

    function renderLastReconcileCard() {
      const res = st.lastReconcile;
      if (!res) return null;
      const box = makeEl("div", "tax-panel auto-relocate-last-result");
      box.setAttribute("data-auto-relocate-last-result", "true");

      const head = makeEl("div", "tax-subhead");
      const titleGroup = makeEl("div", "tax-subhead-group");
      titleGroup.appendChild(
        makeEl(
          "h4",
          "tax-subhead-title",
          st.lastReconcileDryRun
            ? t("automation.relocateLastDryRunTitle", null, "Latest Dry-Run Result")
            : t("automation.relocateLastResultTitle", null, "Latest Reconcile Result")
        )
      );
      titleGroup.appendChild(
        makeEl("span", "badge badge-muted", String(res.items.length))
      );
      const btnDismiss = makeEl(
        "button",
        "btn btn-secondary btn-sm",
        t("automation.relocateDismiss", null, "Dismiss")
      );
      btnDismiss.type = "button";
      btnDismiss.setAttribute("data-auto-relocate-dismiss-result", "true");
      btnDismiss.addEventListener("click", () => {
        st.lastReconcile = null;
        requestRender();
      });
      head.append(titleGroup, btnDismiss);
      box.appendChild(head);

      if (res.items.length === 0) {
        box.appendChild(
          makeEl(
            "div",
            "auto-muted-sm",
            t("automation.relocateHistoryEmpty", null, "No relocation history records found.")
          )
        );
        return box;
      }

      const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
      const table = makeEl("table", "table auto-table");
      const thead = document.createElement("thead");
      const hr = document.createElement("tr");
      for (const col of [
        t("automation.colRule", null, "Rule"),
        t("automation.colTask", null, "Task"),
        t("automation.relocateColPath", null, "From -> To"),
        t("automation.relocateColLocator", null, "Locator"),
        t("automation.relocateColAction", null, "Action"),
        t("automation.relocateColDetail", null, "Detail"),
      ]) {
        hr.appendChild(makeEl("th", "", col));
      }
      thead.appendChild(hr);

      const tbody = document.createElement("tbody");
      for (const item of res.items) {
        const tr = document.createElement("tr");
        tr.appendChild(makeEl("td", "table-mono", String(item.rule_id || "")));

        const tdTask = document.createElement("td");
        const tStack = makeEl("div", "auto-cell-stack");
        if (item.task_id) tStack.appendChild(makeTaskIdButton(item.task_id));
        if (item.task_name) tStack.appendChild(makeEl("span", "auto-muted-sm", String(item.task_name)));
        tdTask.appendChild(tStack);
        tr.appendChild(tdTask);

        const tdPath = document.createElement("td");
        const pStack = makeEl("div", "auto-cell-stack");
        pStack.appendChild(makeEl("span", "table-mono auto-relocate-path", String(item.from_dir || "--")));
        if (item.to_dir) {
          pStack.appendChild(makeEl("span", "table-mono auto-relocate-path auto-relocate-path--to", "\u2192 " + String(item.to_dir)));
        }
        tdPath.appendChild(pStack);
        tr.appendChild(tdPath);

        tr.appendChild(makeEl("td", "table-mono", formatLocatorLabel(item.locator_kind, item.locator_index)));

        const tdAct = document.createElement("td");
        tdAct.appendChild(makeActionBadge(item.action));
        tr.appendChild(tdAct);

        tr.appendChild(makeEl("td", "auto-muted-sm", item.detail ? String(item.detail) : "--"));
        tbody.appendChild(tr);
      }
      table.append(thead, tbody);
      tableWrap.appendChild(table);
      box.appendChild(tableWrap);
      return box;
    }

    function renderTraceResults(result) {
      const resBox = makeEl("div", "auto-dryrun-results auto-relocate-trace-results");
      resBox.setAttribute("data-auto-relocate-trace-results", "true");

      const tasks = Array.isArray(result.tasks) ? result.tasks : [];
      const sumBar = makeEl("div", "auto-toolbar");
      sumBar.appendChild(
        makeEl(
          "div",
          "auto-dryrun-summary",
          t(
            "automation.relocateTraceSummary",
            { rule: String(result.rule_id || "--"), count: tasks.length },
            "Rule '{rule}': evaluated {count} task(s)"
          )
        )
      );

      const decCounts = Object.create(null);
      for (const task of tasks) {
        const dec = String((task && task.decision) || "unknown");
        decCounts[dec] = (decCounts[dec] || 0) + 1;
      }
      const badgeRow = makeEl("div", "auto-badge-row");
      for (const dec of RELOCATE_DECISIONS) {
        if (decCounts[dec] > 0) {
          const b = makeDecisionBadge(dec);
          b.textContent = b.textContent + ": " + String(decCounts[dec]);
          badgeRow.appendChild(b);
        }
      }
      if (badgeRow.children.length > 0) {
        sumBar.appendChild(badgeRow);
      }
      resBox.appendChild(sumBar);

      const preflightWarnings = Array.isArray(result.preflight_warnings) ? result.preflight_warnings : [];
      if (preflightWarnings.length > 0) {
        const pfBox = makeEl("div", "settings-notice settings-notice--warn");
        pfBox.setAttribute("data-auto-relocate-preflight-warnings", "true");
        pfBox.appendChild(
          makeEl(
            "strong",
            "",
            t("automation.relocatePreflightWarningsTitle", { count: preflightWarnings.length }, "Preflight Warnings ({count})")
          )
        );
        const pfList = makeEl("div", "auto-cell-stack");
        for (const pw of preflightWarnings) {
          if (!pw || typeof pw !== "object") continue;
          const row = makeEl("div", "auto-badge-row");
          row.setAttribute("data-auto-relocate-preflight-item", String(pw.code || ""));
          if (pw.code) {
            row.appendChild(makeEl("span", "badge badge-warn table-mono", String(pw.code)));
          }
          if (typeof pw.locator_index === "number" && Number.isInteger(pw.locator_index) && pw.locator_index >= 0) {
            row.appendChild(makeEl("span", "badge badge-muted table-mono", "locator #" + String(pw.locator_index)));
          }
          if (pw.detail) {
            row.appendChild(makeEl("span", "", String(pw.detail)));
          }
          pfList.appendChild(row);
        }
        pfBox.appendChild(pfList);
        resBox.appendChild(pfBox);
      }

      if (tasks.length === 0) {
        resBox.appendChild(
          makeEl(
            "div",
            "settings-empty",
            t("automation.relocateTraceEmpty", null, "No tasks matched or were returned for diagnostic evaluation.")
          )
        );
        return resBox;
      }

      const cardsWrap = makeEl("div", "auto-relocate-trace-list");
      for (const task of tasks) {
        const card = makeEl("article", "auto-relocate-trace-card");
        card.setAttribute("data-auto-relocate-trace-task", String(task.task_id || ""));

        const cHead = makeEl("div", "auto-relocate-trace-head");
        const left = makeEl("div", "auto-badge-row");
        if (task.task_id) {
          left.appendChild(makeTaskIdButton(task.task_id));
        }
        left.appendChild(makeEl("strong", "", String(task.task_name || task.task_id || "")));
        const right = makeEl("div", "auto-badge-row");
        if (task.verify_mode) {
          right.appendChild(makeEl("span", "badge badge-muted table-mono", String(task.verify_mode)));
        }
        right.appendChild(makeDecisionBadge(task.decision));
        cHead.append(left, right);
        card.appendChild(cHead);

        const pathLine = makeEl("div", "auto-relocate-trace-paths");
        pathLine.appendChild(makeEl("span", "table-mono auto-relocate-path", String(task.from_dir || "--")));
        if (task.selected_dir) {
          pathLine.appendChild(
            makeEl("span", "table-mono auto-relocate-path auto-relocate-path--to", "\u2192 " + String(task.selected_dir))
          );
        }
        card.appendChild(pathLine);

        if (task.detail) {
          card.appendChild(
            makeEl(
              "div",
              task.decision === "error" || task.decision === "ambiguous"
                ? "auto-inline-error"
                : "auto-muted-sm",
              String(task.detail)
            )
          );
        }

        // Stage 1: Match
        const stage1 = makeEl("div", "auto-relocate-stage");
        const s1Head = makeEl("div", "auto-badge-row");
        s1Head.appendChild(makeEl("span", "auto-relocate-stage-title", t("automation.relocateStageMatch", null, "Stage 1: Match")));
        s1Head.appendChild(
          makeEl(
            "span",
            task.matched ? "badge badge-ok" : "badge badge-muted",
            task.matched
              ? t("automation.relocateStageMatched", null, "Matched")
              : t("automation.relocateStageUnmatched", null, "Not Matched")
          )
        );
        if (task.match_reason) {
          s1Head.appendChild(makeEl("span", "auto-muted-sm", String(task.match_reason)));
        }
        stage1.appendChild(s1Head);
        card.appendChild(stage1);

        // Stage 2: Source Check
        if (task.matched || task.source_check || (Array.isArray(task.missing_files) && task.missing_files.length > 0)) {
          const stage2 = makeEl("div", "auto-relocate-stage");
          const s2Head = makeEl("div", "auto-badge-row");
          s2Head.appendChild(makeEl("span", "auto-relocate-stage-title", t("automation.relocateStageSource", null, "Stage 2: Source Check")));
          s2Head.appendChild(
            makeEl(
              "span",
              task.source_ready ? "badge badge-ok" : "badge badge-muted",
              task.source_ready
                ? t("automation.relocateStageSourceReady", null, "Ready")
                : t("automation.relocateStageSourceNotReady", null, "Not Ready")
            )
          );
          if (task.source_check) {
            s2Head.appendChild(makeEl("span", "badge badge-muted table-mono", String(task.source_check)));
          }
          stage2.appendChild(s2Head);

          const missing = Array.isArray(task.missing_files) ? task.missing_files : [];
          if (missing.length > 0) {
            const missRow = makeEl("div", "auto-relocate-kv-row");
            missRow.appendChild(makeEl("span", "auto-muted-sm", t("automation.relocateMissingFilesLabel", null, "Missing files:")));
            const missList = makeEl("div", "auto-badge-row");
            for (const mf of missing) {
              missList.appendChild(makeEl("span", "badge badge-warn table-mono", String(mf)));
            }
            missRow.appendChild(missList);
            stage2.appendChild(missRow);
          }
          card.appendChild(stage2);
        }

        // Stage 3 & 4: Locators & Verification
        const locators = Array.isArray(task.locators) ? task.locators : [];
        if (locators.length > 0) {
          const stage3 = makeEl("div", "auto-relocate-stage");
          stage3.appendChild(
            makeEl("div", "auto-relocate-stage-title", t("automation.relocateStageLocators", null, "Stage 3 & 4: Locators & Verification"))
          );

          const locList = makeEl("div", "auto-relocate-loc-list");
          for (const loc of locators) {
            const locBox = makeEl("div", "auto-relocate-loc-card");
            locBox.setAttribute("data-auto-relocate-trace-locator", String(loc.locator_index ?? ""));

            const locHead = makeEl("div", "auto-badge-row");
            locHead.appendChild(
              makeEl("span", "badge badge-active table-mono", formatLocatorLabel(loc.kind, loc.locator_index))
            );
            locBox.appendChild(locHead);

            if (loc.error) {
              locBox.appendChild(makeEl("div", "auto-inline-error", String(loc.error)));
            }

            const warnings = Array.isArray(loc.warnings) ? loc.warnings : [];
            if (warnings.length > 0) {
              const warnRow = makeEl("div", "auto-relocate-kv-row");
              warnRow.appendChild(makeEl("span", "auto-muted-sm", t("automation.relocateWarningsLabel", null, "Warnings:")));
              const warnList = makeEl("div", "auto-badge-row");
              for (const w of warnings) {
                warnList.appendChild(makeEl("span", "badge badge-warn", String(w)));
              }
              warnRow.appendChild(warnList);
              locBox.appendChild(warnRow);
            }

            const extracted = Array.isArray(loc.extracted) ? loc.extracted : [];
            if (extracted.length > 0) {
              const extRow = makeEl("div", "auto-relocate-kv-row");
              extRow.appendChild(makeEl("span", "auto-muted-sm", t("automation.relocateExtractedLabel", null, "Extracted:")));
              const extList = makeEl("div", "auto-badge-row");
              for (const ex of extracted) {
                extList.appendChild(makeEl("span", "badge badge-muted table-mono", String(ex)));
              }
              extRow.appendChild(extList);
              locBox.appendChild(extRow);
            }

            const mapped = Array.isArray(loc.mapped) ? loc.mapped : [];
            if (mapped.length > 0) {
              const mapRow = makeEl("div", "auto-relocate-kv-row");
              mapRow.appendChild(makeEl("span", "auto-muted-sm", t("automation.relocateMappedLabel", null, "Mapped:")));
              const mapList = makeEl("div", "auto-badge-row");
              for (const mp of mapped) {
                mapList.appendChild(makeEl("span", "badge badge-muted table-mono", String(mp)));
              }
              mapRow.appendChild(mapList);
              locBox.appendChild(mapRow);
            }

            const cands = Array.isArray(loc.candidates) ? loc.candidates : [];
            const candWrap = makeEl("div", "auto-relocate-cands");
            candWrap.appendChild(makeEl("span", "auto-muted-sm", t("automation.relocateCandidatesLabel", null, "Candidates:")));
            if (cands.length === 0) {
              candWrap.appendChild(
                makeEl("span", "tax-muted-val", t("automation.relocateNoCandidates", null, "No candidates produced"))
              );
            } else {
              const candList = makeEl("div", "auto-relocate-cand-list");
              for (const c of cands) {
                const crow = makeEl("div", "auto-relocate-cand-row");
                crow.appendChild(
                  makeEl(
                    "span",
                    c.verified ? "badge badge-ok" : "badge badge-err",
                    c.verified
                      ? t("automation.relocateCandidateVerified", null, "Verified")
                      : t("automation.relocateCandidateRejected", null, "Rejected")
                  )
                );
                crow.appendChild(makeEl("span", "table-mono auto-relocate-path", String(c.dir || "")));
                if (c.detail) {
                  crow.appendChild(makeEl("span", "auto-text-err table-mono", String(c.detail)));
                }
                candList.appendChild(crow);
              }
              candWrap.appendChild(candList);
            }
            locBox.appendChild(candWrap);
            locList.appendChild(locBox);
          }

          stage3.appendChild(locList);
          card.appendChild(stage3);
        }

        cardsWrap.appendChild(card);
      }
      resBox.appendChild(cardsWrap);
      return resBox;
    }

    function renderTesterPanel(rules) {
      const ts = st.tester;
      const panel = makeEl("section", "tax-panel auto-relocate-tester-section");
      panel.setAttribute("data-auto-relocate-tester", "true");

      const head = makeEl("div", "tax-subhead");
      const titleGroup = makeEl("div", "tax-subhead-group");
      titleGroup.appendChild(
        makeEl("h4", "tax-subhead-title", t("automation.relocateTesterTitle", null, "Rule Tester (Diagnostic Trace)"))
      );
      titleGroup.appendChild(
        makeEl("span", "badge badge-active", t("automation.relocateTesterReadOnlyBadge", null, "Read-only diagnostic"))
      );

      const toggleBtn = makeEl(
        "button",
        "btn btn-secondary btn-sm",
        ts.open
          ? t("automation.relocateTesterCloseBtn", null, "Hide Tester")
          : t("automation.relocateTesterOpenBtn", null, "Open Rule Tester")
      );
      toggleBtn.type = "button";
      toggleBtn.setAttribute("aria-expanded", ts.open ? "true" : "false");
      toggleBtn.setAttribute("data-auto-relocate-tester-toggle", "true");
      toggleBtn.addEventListener("click", () => {
        if (ts.open) {
          ts.open = false;
          requestRender();
        } else {
          openTester({ mode: rules.length > 0 ? "saved" : "draft" });
        }
      });
      head.append(titleGroup, toggleBtn);
      panel.appendChild(head);

      if (!ts.open) {
        return panel;
      }

      const bodyWrap = makeEl("div", "auto-dryrun-panel auto-relocate-tester-body");
      bodyWrap.setAttribute("data-auto-relocate-tester-body", "true");

      let errWrap = null;
      let errText = null;
      function clearTesterError() {
        ts.error = null;
        ts.forbidden = false;
        if (errText) errText.textContent = "";
        if (errWrap) errWrap.classList.add("hidden");
      }

      const grid = makeEl("div", "tax-form-grid");

      // Mode selector
      const modeField = makeEl("div", "field");
      const modeLbl = makeEl("label", "", t("automation.relocateTesterModeLabel", null, "Rule Input Mode"));
      modeLbl.setAttribute("for", "auto-relocate-test-mode");
      const modeSel = document.createElement("select");
      modeSel.id = "auto-relocate-test-mode";
      modeSel.className = "select-control";
      modeSel.setAttribute("data-auto-relocate-test-mode", "true");
      modeSel.disabled = ts.loading;
      for (const opt of [
        { val: "saved", lbl: t("automation.relocateTesterModeSaved", null, "Saved Rule (rule_id)") },
        { val: "draft", lbl: t("automation.relocateTesterModeDraft", null, "Draft Rule JSON") },
      ]) {
        const o = document.createElement("option");
        o.value = opt.val;
        o.textContent = opt.lbl;
        modeSel.appendChild(o);
      }
      modeSel.value = ts.mode;
      modeSel.addEventListener("change", () => {
        ts.mode = modeSel.value === "draft" ? "draft" : "saved";
        ts.error = null;
        ts.forbidden = false;
        if (ts.mode !== "draft") {
          ts.redactedNotice = false;
        } else if (!ts.draftJson) {
          ts.draftJson = JSON.stringify(EXAMPLE_DRAFT_RULE, null, 2);
        }
        requestRender();
      });
      modeField.append(modeLbl, modeSel);
      grid.appendChild(modeField);

      // Saved rule select OR optional Task ID alongside mode
      if (ts.mode === "saved") {
        const ruleField = makeEl("div", "field");
        const ruleLbl = makeEl("label", "", t("automation.relocateTesterRuleSelectLabel", null, "Saved Rule"));
        ruleLbl.setAttribute("for", "auto-relocate-test-rule");
        const ruleSel = document.createElement("select");
        ruleSel.id = "auto-relocate-test-rule";
        ruleSel.className = "select-control";
        ruleSel.setAttribute("data-auto-relocate-test-rule", "true");
        ruleSel.disabled = ts.loading;
        const blankOpt = document.createElement("option");
        blankOpt.value = "";
        blankOpt.textContent = t("automation.selectRulePlaceholder", null, "-- Select a rule --");
        ruleSel.appendChild(blankOpt);
        const seenIds = new Set();
        for (const r of rules) {
          const rid = String((r && r.id) || "");
          if (!rid || seenIds.has(rid)) continue;
          seenIds.add(rid);
          const o = document.createElement("option");
          o.value = rid;
          o.textContent = rid;
          ruleSel.appendChild(o);
        }
        if (ts.ruleId && !seenIds.has(ts.ruleId)) {
          const customOpt = document.createElement("option");
          customOpt.value = ts.ruleId;
          customOpt.textContent = ts.ruleId;
          ruleSel.appendChild(customOpt);
        }
        ruleSel.value = ts.ruleId;
        ruleSel.addEventListener("change", () => {
          ts.ruleId = ruleSel.value;
          clearTesterError();
        });
        ruleField.append(ruleLbl, ruleSel);
        grid.appendChild(ruleField);
      }

      // Optional task_id
      const taskField = makeEl("div", "field");
      const taskLbl = makeEl("label", "", t("automation.relocateTesterTaskIdLabel", null, "Task ID (optional)"));
      taskLbl.setAttribute("for", "auto-relocate-test-task-id");
      const taskInp = document.createElement("input");
      taskInp.id = "auto-relocate-test-task-id";
      taskInp.type = "text";
      taskInp.spellcheck = false;
      taskInp.setAttribute("data-auto-relocate-test-task-id", "true");
      taskInp.value = ts.taskId;
      taskInp.disabled = ts.loading;
      taskInp.placeholder = t("automation.relocateTesterTaskIdPlaceholder", null, "16-char hex task ID (blank = all eligible tasks)");
      taskInp.addEventListener("input", () => {
        ts.taskId = taskInp.value;
        clearTesterError();
      });
      taskField.append(taskLbl, taskInp);
      grid.appendChild(taskField);

      bodyWrap.appendChild(grid);

      // Draft Rule JSON textarea
      if (ts.mode === "draft") {
        const draftField = makeEl("div", "field");
        const draftHead = makeEl("div", "auto-label-row");
        const draftLbl = makeEl("label", "", t("automation.relocateTesterDraftLabel", null, "Draft Rule JSON"));
        draftLbl.setAttribute("for", "auto-relocate-test-draft");
        const exampleBtn = makeEl(
          "button",
          "btn btn-secondary btn-xs",
          t("automation.relocateTesterLoadExampleBtn", null, "Load Example")
        );
        exampleBtn.type = "button";
        exampleBtn.disabled = ts.loading;
        exampleBtn.setAttribute("data-auto-relocate-load-example", "true");
        exampleBtn.addEventListener("click", () => {
          ts.draftJson = JSON.stringify(EXAMPLE_DRAFT_RULE, null, 2);
          ts.redactedNotice = false;
          ts.error = null;
          requestRender();
        });
        draftHead.append(draftLbl, exampleBtn);

        const draftTa = document.createElement("textarea");
        draftTa.id = "auto-relocate-test-draft";
        draftTa.className = "table-mono auto-relocate-json-textarea";
        draftTa.rows = 10;
        draftTa.spellcheck = false;
        draftTa.setAttribute("data-auto-relocate-test-draft", "true");
        draftTa.value = ts.draftJson;
        draftTa.disabled = ts.loading;
        draftTa.addEventListener("input", () => {
          ts.draftJson = draftTa.value;
          clearTesterError();
        });
        draftField.append(draftHead, draftTa);
        if (ts.redactedNotice) {
          const redHint = makeEl(
            "div",
            "cfg-inline-note",
            t(
              "automation.relocateTesterRedactedHint",
              null,
              "This draft contains [REDACTED] headers. Paste an Offline Sample Response to test without live HTTP calls, or save the rule / switch to header_env before live testing."
            )
          );
          redHint.setAttribute("data-auto-relocate-redacted-hint", "true");
          draftField.appendChild(redHint);
        }
        bodyWrap.appendChild(draftField);
      }

      // Optional Hints + Offline Sample Response grid
      const ioGrid = makeEl("div", "tax-form-grid");

      const hintsField = makeEl("div", "field");
      const hintsLbl = makeEl(
        "label",
        "",
        t("automation.relocateTesterHintsLabel", null, "Push Hints (optional, one directory path per line)")
      );
      hintsLbl.setAttribute("for", "auto-relocate-test-hints");
      const hintsTa = document.createElement("textarea");
      hintsTa.id = "auto-relocate-test-hints";
      hintsTa.className = "table-mono";
      hintsTa.rows = 4;
      hintsTa.spellcheck = false;
      hintsTa.setAttribute("data-auto-relocate-test-hints", "true");
      hintsTa.value = ts.hintsText;
      hintsTa.disabled = ts.loading;
      hintsTa.placeholder = t("automation.relocateTesterHintsPlaceholder", null, "/data/library/item-a");
      hintsTa.addEventListener("input", () => {
        ts.hintsText = hintsTa.value;
        clearTesterError();
      });
      hintsField.append(hintsLbl, hintsTa);

      const sampleField = makeEl("div", "field");
      const sampleLbl = makeEl(
        "label",
        "",
        t("automation.relocateTesterSampleLabel", null, "Offline Sample Response (optional JSON or NDJSON)")
      );
      sampleLbl.setAttribute("for", "auto-relocate-test-sample");
      const sampleTa = document.createElement("textarea");
      sampleTa.id = "auto-relocate-test-sample";
      sampleTa.className = "table-mono";
      sampleTa.rows = 4;
      sampleTa.spellcheck = false;
      sampleTa.setAttribute("data-auto-relocate-test-sample", "true");
      sampleTa.value = ts.sampleResponseText;
      sampleTa.disabled = ts.loading;
      sampleTa.placeholder = t(
        "automation.relocateTesterSamplePlaceholder",
        null,
        "Paste a JSON object/array or NDJSON lines to test extract_spec offline..."
      );
      sampleTa.addEventListener("input", () => {
        ts.sampleResponseText = sampleTa.value;
        clearTesterError();
      });
      sampleField.append(sampleLbl, sampleTa);

      ioGrid.append(hintsField, sampleField);
      bodyWrap.appendChild(ioGrid);

      // Inline error / 403 privileged-auth guidance
      errWrap = makeEl(
        "div",
        "bt-bans-form-error auto-notice-row" + (ts.error ? "" : " hidden")
      );
      errWrap.setAttribute("role", "alert");
      errWrap.setAttribute("data-auto-relocate-test-error", "true");
      errText = makeEl("span", "", ts.error ? renderErr(ts.error) : "");
      errWrap.appendChild(errText);
      if (ts.forbidden && kakera && typeof kakera.openAuthDialog === "function") {
        const signInBtn = makeEl(
          "button",
          "btn btn-secondary btn-sm",
          t("automation.relocateTesterSignInBtn", null, "Sign In")
        );
        signInBtn.type = "button";
        signInBtn.setAttribute("data-auto-relocate-signin", "true");
        signInBtn.addEventListener("click", () => kakera.openAuthDialog());
        errWrap.appendChild(signInBtn);
      }
      bodyWrap.appendChild(errWrap);

      const actRow = makeEl("div", "auto-toolbar-actions");
      const btnRun = makeEl(
        "button",
        "btn btn-primary btn-sm",
        ts.loading
          ? t("automation.relocateTesterRunning", null, "Running Diagnostic...")
          : t("automation.relocateTesterRunBtn", null, "Run Diagnostic Test")
      );
      btnRun.type = "button";
      btnRun.setAttribute("data-auto-relocate-test-submit", "true");
      btnRun.disabled = ts.loading;
      btnRun.addEventListener("click", () => runDiagnosticTest(errWrap, errText));
      actRow.appendChild(btnRun);
      if (ts.mode === "draft" && getCaps().hasRuntimeConfig && host && typeof host.stageRelocateRule === "function") {
        const btnStage = makeEl(
          "button",
          "btn btn-secondary btn-sm",
          t("automation.relocateStageDraftBtn", null, "Add to Config Draft")
        );
        btnStage.type = "button";
        btnStage.setAttribute("data-auto-relocate-stage-draft", "true");
        btnStage.disabled = ts.loading;
        btnStage.addEventListener("click", () => {
          const built = buildRelocateTestPayload({ mode: "draft", draftJson: ts.draftJson });
          if (!built.ok) {
            const hadForbidden = ts.forbidden;
            ts.error = built.error;
            ts.forbidden = false;
            if (errWrap && errText && !hadForbidden) {
              errText.textContent = renderErr(built.error);
              errWrap.classList.remove("hidden");
            } else {
              requestRender();
            }
            return;
          }
          clearTesterError();
          host.stageRelocateRule(built.payload.rule);
        });
        actRow.appendChild(btnStage);
      }
      bodyWrap.appendChild(actRow);

      if (ts.result) {
        bodyWrap.appendChild(renderTraceResults(ts.result));
      }

      panel.appendChild(bodyWrap);
      return panel;
    }

    function renderHistoryPanel(rules) {
      const histPanel = makeEl("section", "tax-panel");
      histPanel.setAttribute("data-auto-relocate-history", "true");

      const histHead = makeEl("div", "tax-subhead");
      const histTitleGroup = makeEl("div", "tax-subhead-group");
      histTitleGroup.appendChild(
        makeEl("h4", "tax-subhead-title", t("automation.relocateHistoryTitle", null, "Relocation History"))
      );
      histTitleGroup.appendChild(makeEl("span", "badge badge-muted", String(st.histTotal)));

      const filterForm = makeEl("form", "auto-filter-bar");
      filterForm.addEventListener("submit", (ev) => {
        ev.preventDefault();
        st.histOffset = 0;
        loadHistory(true);
      });

      const ruleSelect = document.createElement("select");
      ruleSelect.className = "select-control";
      ruleSelect.setAttribute("data-auto-relocate-hist-rule", "true");
      ruleSelect.setAttribute("aria-label", t("automation.relocateFilterRuleAria", null, "Filter by relocate rule"));
      const optAllRule = document.createElement("option");
      optAllRule.value = "";
      optAllRule.textContent = t("automation.allRules", null, "All Rules");
      ruleSelect.appendChild(optAllRule);
      const seenRuleIds = new Set();
      for (const r of rules) {
        const rid = String((r && r.id) || "");
        if (rid && !seenRuleIds.has(rid)) {
          seenRuleIds.add(rid);
          const o = document.createElement("option");
          o.value = rid;
          o.textContent = rid;
          ruleSelect.appendChild(o);
        }
      }
      for (const it of st.histItems) {
        const rid = String((it && it.rule_id) || "");
        if (rid && !seenRuleIds.has(rid)) {
          seenRuleIds.add(rid);
          const o = document.createElement("option");
          o.value = rid;
          o.textContent = rid;
          ruleSelect.appendChild(o);
        }
      }
      if (st.histRuleId && !seenRuleIds.has(st.histRuleId)) {
        const o = document.createElement("option");
        o.value = st.histRuleId;
        o.textContent = st.histRuleId;
        ruleSelect.appendChild(o);
      }
      ruleSelect.value = st.histRuleId;
      ruleSelect.addEventListener("change", () => {
        st.histRuleId = ruleSelect.value;
        st.histOffset = 0;
        loadHistory(true);
      });

      const actionSelect = document.createElement("select");
      actionSelect.className = "select-control";
      actionSelect.setAttribute("data-auto-relocate-hist-action", "true");
      actionSelect.setAttribute("aria-label", t("automation.relocateFilterActionAria", null, "Filter by relocate action"));
      const optAllAct = document.createElement("option");
      optAllAct.value = "";
      optAllAct.textContent = t("automation.relocateAllActions", null, "All Actions");
      actionSelect.appendChild(optAllAct);
      for (const act of RELOCATE_ACTIONS) {
        const o = document.createElement("option");
        o.value = act;
        o.textContent = t("automation.relocateAction." + act, null, act);
        actionSelect.appendChild(o);
      }
      actionSelect.value = st.histAction;
      actionSelect.addEventListener("change", () => {
        st.histAction = actionSelect.value;
        st.histOffset = 0;
        loadHistory(true);
      });

      const taskInp = document.createElement("input");
      taskInp.type = "search";
      taskInp.className = "auto-activity-search";
      taskInp.spellcheck = false;
      taskInp.setAttribute("data-auto-relocate-hist-task", "true");
      taskInp.value = st.histTaskId;
      taskInp.placeholder = t("automation.relocateFilterTaskPlaceholder", null, "Filter by Task ID...");
      taskInp.setAttribute("aria-label", t("automation.relocateFilterTaskAria", null, "Filter by task ID"));
      taskInp.addEventListener("input", () => {
        st.histTaskId = taskInp.value;
      });

      const btnFilter = makeEl("button", "btn btn-secondary btn-sm", t("automation.searchBtn", null, "Search"));
      btnFilter.type = "submit";

      filterForm.append(ruleSelect, actionSelect, taskInp, btnFilter);
      histHead.append(histTitleGroup, filterForm);
      histPanel.appendChild(histHead);

      if (st.histError) {
        histPanel.appendChild(
          makeEl("div", "settings-notice settings-notice--warn", renderErr(st.histError))
        );
      }

      if (st.histStatus === PANEL_STATUS.LOADING && !st.histLoaded) {
        histPanel.appendChild(
          makeEl("div", "settings-loading", t("automation.relocateHistoryLoading", null, "Loading relocation history..."))
        );
      } else if (st.histItems.length === 0) {
        histPanel.appendChild(
          makeEl("div", "settings-empty", t("automation.relocateHistoryEmpty", null, "No relocation history records found."))
        );
      } else {
        const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
        const table = makeEl("table", "table auto-table");
        const thead = document.createElement("thead");
        const hr = document.createElement("tr");
        for (const col of [
          t("automation.colTime", null, "Time"),
          t("automation.colRule", null, "Rule"),
          t("automation.colTask", null, "Task"),
          t("automation.relocateColPath", null, "From -> To"),
          t("automation.relocateColLocator", null, "Locator"),
          t("automation.relocateColVerify", null, "Verify"),
          t("automation.relocateColAction", null, "Action"),
          t("automation.relocateColDetail", null, "Detail"),
        ]) {
          hr.appendChild(makeEl("th", "", col));
        }
        thead.appendChild(hr);

        const tbody = document.createElement("tbody");
        for (const item of st.histItems) {
          const tr = document.createElement("tr");
          tr.appendChild(makeEl("td", "bt-bans-time", formatTimestamp(item.processed_at)));
          tr.appendChild(makeEl("td", "table-mono", String(item.rule_id || "")));

          const tdTask = document.createElement("td");
          const tStack = makeEl("div", "auto-cell-stack");
          const tTop = makeEl("div", "auto-badge-row");
          if (item.task_id) {
            tTop.appendChild(makeTaskIdButton(item.task_id));
          }
          if (item.protocol) {
            tTop.appendChild(makeEl("span", "badge badge-muted", String(item.protocol)));
          }
          if (tTop.children.length > 0) tStack.appendChild(tTop);
          if (item.task_name) {
            tStack.appendChild(makeEl("span", "auto-muted-sm auto-truncate", String(item.task_name)));
          }
          if (tStack.children.length === 0) {
            tStack.appendChild(makeEl("span", "tax-muted-val", "--"));
          }
          tdTask.appendChild(tStack);
          tr.appendChild(tdTask);

          const tdPath = document.createElement("td");
          const pStack = makeEl("div", "auto-cell-stack");
          pStack.appendChild(makeEl("span", "table-mono auto-relocate-path", String(item.from_dir || "--")));
          if (item.to_dir) {
            pStack.appendChild(
              makeEl("span", "table-mono auto-relocate-path auto-relocate-path--to", "\u2192 " + String(item.to_dir))
            );
          }
          tdPath.appendChild(pStack);
          tr.appendChild(tdPath);

          tr.appendChild(
            makeEl("td", "table-mono", formatLocatorLabel(item.locator_kind, item.locator_index))
          );

          const tdVerify = document.createElement("td");
          if (item.verify_mode) {
            tdVerify.appendChild(makeEl("span", "badge badge-muted table-mono", String(item.verify_mode)));
          } else {
            tdVerify.appendChild(makeEl("span", "tax-muted-val", "--"));
          }
          tr.appendChild(tdVerify);

          const tdAction = document.createElement("td");
          tdAction.appendChild(makeActionBadge(item.action));
          tr.appendChild(tdAction);

          const tdDetail = document.createElement("td");
          if (item.detail) {
            const detEl = makeEl(
              "span",
              item.action === "error" ? "auto-text-err auto-truncate" : "auto-muted-sm auto-truncate",
              String(item.detail)
            );
            detEl.title = String(item.detail);
            tdDetail.appendChild(detEl);
          } else {
            tdDetail.appendChild(makeEl("span", "tax-muted-val", "--"));
          }
          tr.appendChild(tdDetail);

          tbody.appendChild(tr);
        }

        table.append(thead, tbody);
        tableWrap.appendChild(table);
        histPanel.appendChild(tableWrap);
        histPanel.appendChild(
          renderPagination(st.histTotal, st.histOffset, st.histItems.length, (nextOff) => {
            st.histOffset = nextOff;
            loadHistory(true);
          })
        );
      }

      return histPanel;
    }

    function renderTab() {
      const wrap = makeEl("div", "auto-tab-panel");
      wrap.setAttribute("data-auto-panel", "relocate");
      wrap.setAttribute("role", "tabpanel");
      wrap.id = "auto-panel-relocate";
      wrap.setAttribute("aria-labelledby", "auto-tab-relocate");

      const banner = renderStatusBanner(st.status, st.error, () => {
        loadStatus(true);
        loadHistory(true);
      });
      if (banner) {
        wrap.appendChild(banner);
        if (st.status !== PANEL_STATUS.ERROR) return wrap;
      }

      if (st.status === PANEL_STATUS.LOADING && !st.data) {
        wrap.appendChild(
          makeEl("div", "settings-loading", t("automation.relocateLoading", null, "Loading auto-relocate status..."))
        );
        return wrap;
      }

      const data = st.data || { rules: [] };
      const rules = Array.isArray(data.rules) ? data.rules : [];

      // (a) Status & Summary Cards
      const topBar = makeEl("div", "auto-toolbar");
      const badges = makeEl("div", "auto-badge-row");
      const statusBadgeCls = !data.enabled
        ? "badge badge-muted"
        : data.relocate_enabled && data.running
          ? "badge badge-ok"
          : data.relocate_enabled
            ? "badge badge-warn"
            : "badge badge-muted";
      const statusBadgeLabel = !data.enabled
        ? t("automation.globalDisabled", null, "Automation Disabled")
        : data.relocate_enabled && data.running
          ? t("automation.relocateGlobalRunning", null, "Relocate Running")
          : data.relocate_enabled
            ? t("automation.relocateGlobalEnabled", null, "Relocate Enabled")
            : t("automation.relocateGlobalDisabled", null, "Relocate Disabled");
      badges.appendChild(makeEl("span", statusBadgeCls, statusBadgeLabel));

      if (data.poll_interval) {
        badges.appendChild(
          makeEl(
            "span",
            "badge badge-muted",
            t("automation.relocatePollBadge", { interval: data.poll_interval }, "Poll: {interval}")
          )
        );
      }
      if (data.event_debounce) {
        badges.appendChild(
          makeEl(
            "span",
            "badge badge-muted",
            t("automation.relocateDebounceBadge", { delay: data.event_debounce }, "Debounce: {delay}")
          )
        );
      }
      if (data.settle_delay) {
        badges.appendChild(
          makeEl(
            "span",
            "badge badge-muted",
            t("automation.relocateSettleBadge", { delay: data.settle_delay }, "Settle: {delay}")
          )
        );
      }

      const actions = makeEl("div", "auto-toolbar-actions");
      const btnReconcile = makeEl(
        "button",
        "btn btn-primary btn-sm",
        st.reconciling && !st.reconcilingRuleId && !st.reconcilingDryRun
          ? t("automation.relocateReconciling", null, "Reconciling...")
          : t("automation.relocateReconcileNow", null, "Reconcile Now")
      );
      btnReconcile.type = "button";
      btnReconcile.setAttribute("data-auto-relocate-reconcile-all", "true");
      btnReconcile.disabled = st.reconciling;
      btnReconcile.addEventListener("click", () => triggerReconcile({ dryRun: false }));
      actions.appendChild(btnReconcile);

      const btnDryRunAll = makeEl(
        "button",
        "btn btn-secondary btn-sm",
        st.reconciling && !st.reconcilingRuleId && st.reconcilingDryRun
          ? t("automation.relocateDryRunning", null, "Dry-Running...")
          : t("automation.relocateDryRunAll", null, "Dry-Run All")
      );
      btnDryRunAll.type = "button";
      btnDryRunAll.setAttribute("data-auto-relocate-dryrun-all", "true");
      btnDryRunAll.disabled = st.reconciling;
      btnDryRunAll.addEventListener("click", () => triggerReconcile({ dryRun: true }));
      actions.appendChild(btnDryRunAll);

      const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("automation.refresh", null, "Refresh"));
      btnRefresh.type = "button";
      btnRefresh.setAttribute("data-auto-relocate-refresh", "true");
      btnRefresh.disabled = st.reconciling || st.refreshing || st.histRefreshing || st.status === PANEL_STATUS.LOADING;
      btnRefresh.addEventListener("click", () => {
        loadStatus(true);
        loadHistory(true);
      });
      actions.appendChild(btnRefresh);

      if (getCaps().hasRuntimeConfig && host && typeof host.navigateSection === "function") {
        const cfgBtn = makeEl(
          "button",
          "btn btn-secondary btn-sm",
          t("automation.relocateConfigureRules", null, "Configure Rules")
        );
        cfgBtn.type = "button";
        cfgBtn.setAttribute("data-auto-relocate-open-config", "true");
        cfgBtn.addEventListener("click", () => host.navigateSection("cfg-automation", { anchor: "relocate" }));
        actions.appendChild(cfgBtn);
      }
      topBar.append(badges, actions);
      wrap.appendChild(topBar);

      const summary = makeEl("div", "auto-summary-grid");
      for (const item of [
        { label: t("automation.relocateStatActiveRules", null, "Active Rules"), val: String(data.rules_active || 0) },
        { label: t("automation.relocateStatRuns", null, "Total Runs"), val: String(data.runs_total || 0) },
        { label: t("automation.relocateStatRelocated", null, "Relocated"), val: String(data.relocated_total || 0), tone: "ok" },
        {
          label: t("automation.relocateStatAmbiguous", null, "Ambiguous"),
          val: String(data.ambiguous_total || 0),
          tone: (data.ambiguous_total || 0) > 0 ? "warn" : "",
        },
        { label: t("automation.relocateStatSettling", null, "Settling"), val: String(data.settling_total || 0) },
        {
          label: t("automation.relocateStatErrors", null, "Errors"),
          val: String(data.errors_total || 0),
          tone: (data.errors_total || 0) > 0 ? "err" : "",
        },
        { label: t("automation.relocateStatLastRun", null, "Last Run"), val: formatTimestamp(data.last_run_at) },
      ]) {
        const card = makeEl("div", "bt-bans-stat");
        card.appendChild(makeEl("span", "bt-bans-stat-label", item.label));
        card.appendChild(
          makeEl("span", "bt-bans-stat-value" + (item.tone ? " is-" + item.tone : ""), item.val)
        );
        summary.appendChild(card);
      }
      wrap.appendChild(summary);

      const lastResultCard = renderLastReconcileCard();
      if (lastResultCard) {
        wrap.appendChild(lastResultCard);
      }

      // (b) Rules Overview Table
      const rulesPanel = makeEl("section", "tax-panel");
      rulesPanel.setAttribute("data-auto-relocate-rules", "true");
      const rulesHead = makeEl("div", "tax-subhead");
      const rulesTitleGroup = makeEl("div", "tax-subhead-group");
      rulesTitleGroup.appendChild(
        makeEl("h4", "tax-subhead-title", t("automation.relocateRulesTitle", null, "Relocate Rules"))
      );
      rulesTitleGroup.appendChild(makeEl("span", "badge badge-muted", String(rules.length)));
      rulesHead.appendChild(rulesTitleGroup);
      rulesPanel.appendChild(rulesHead);

      if (rules.length === 0) {
        rulesPanel.appendChild(
          makeEl(
            "div",
            "settings-empty",
            t(
              "automation.relocateRulesEmpty",
              null,
              "No auto-relocate rules configured yet. Add rules under Daemon Configuration -> Automation (automation.relocate.rules)."
            )
          )
        );
      } else {
        const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
        const table = makeEl("table", "table auto-table");
        const thead = document.createElement("thead");
        const hr = document.createElement("tr");
        for (const col of [
          t("automation.colRule", null, "Rule"),
          t("automation.relocateColMode", null, "Verify / Source"),
          t("automation.relocateColLocators", null, "Locators"),
          t("automation.relocateColStats", null, "Reloc / Ambig / Settle / Err"),
          t("automation.relocateColLastRun", null, "Last Run"),
          t("automation.colActions", null, "Actions"),
        ]) {
          hr.appendChild(makeEl("th", "", col));
        }
        thead.appendChild(hr);

        const tbody = document.createElement("tbody");
        for (const rule of rules) {
          const rid = String(rule.id || "");
          const tr = document.createElement("tr");
          tr.setAttribute("data-auto-relocate-rule-row", rid);

          const tdRule = document.createElement("td");
          const rRow = makeEl("div", "auto-badge-row");
          rRow.appendChild(makeEl("strong", "table-mono", rid));
          rRow.appendChild(
            makeEl(
              "span",
              rule.enabled ? "badge badge-ok" : "badge badge-muted",
              rule.enabled ? t("automation.enabled", null, "Enabled") : t("automation.disabled", null, "Disabled")
            )
          );
          if (rule.dry_run) {
            rRow.appendChild(makeEl("span", "badge badge-active", t("automation.relocateDryRunBadge", null, "Dry-Run")));
          }
          tdRule.appendChild(rRow);
          tr.appendChild(tdRule);

          const tdMode = document.createElement("td");
          const modeRow = makeEl("div", "auto-badge-row");
          if (rule.verify_mode) {
            modeRow.appendChild(makeEl("span", "badge badge-active table-mono", String(rule.verify_mode)));
          }
          if (rule.source_check) {
            modeRow.appendChild(makeEl("span", "badge badge-muted table-mono", String(rule.source_check)));
          }
          if (modeRow.children.length === 0) {
            modeRow.appendChild(makeEl("span", "tax-muted-val", "--"));
          }
          tdMode.appendChild(modeRow);
          tr.appendChild(tdMode);

          const tdLoc = document.createElement("td");
          const locStack = makeEl("div", "auto-cell-stack");
          locStack.appendChild(
            makeEl(
              "span",
              "badge badge-muted",
              t("automation.relocateLocatorCount", { count: Number(rule.locator_count || 0) }, "{count} locator(s)")
            )
          );
          if (Array.isArray(rule.locator_kinds) && rule.locator_kinds.length > 0) {
            const kindsRow = makeEl("div", "auto-badge-row");
            for (const kind of rule.locator_kinds) {
              kindsRow.appendChild(makeEl("span", "badge badge-muted table-mono", String(kind)));
            }
            locStack.appendChild(kindsRow);
          }
          tdLoc.appendChild(locStack);
          tr.appendChild(tdLoc);

          const tdStats = document.createElement("td");
          const statsStr =
            String(rule.relocated_total || 0) +
            " / " +
            String(rule.ambiguous_total || 0) +
            " / " +
            String(rule.settling_total || 0) +
            " / " +
            String(rule.errors_total || 0);
          tdStats.appendChild(
            makeEl(
              "span",
              "table-num" + ((rule.errors_total || 0) > 0 ? " auto-text-err" : ""),
              statsStr
            )
          );
          tr.appendChild(tdStats);

          const tdLast = document.createElement("td");
          const lastStack = makeEl("div", "auto-cell-stack");
          lastStack.appendChild(makeEl("span", "bt-bans-time", formatTimestamp(rule.last_run_at)));
          if (rule.last_error) {
            const errSpan = makeEl("span", "auto-text-err auto-truncate", String(rule.last_error));
            errSpan.title = String(rule.last_error);
            lastStack.appendChild(errSpan);
          }
          tdLast.appendChild(lastStack);
          tr.appendChild(tdLast);

          const tdAct = makeEl("td", "tax-actions-cell");
          const btnRun = makeEl("button", "btn btn-secondary btn-sm", t("automation.relocateRunRuleBtn", null, "Run"));
          btnRun.type = "button";
          btnRun.setAttribute("data-auto-relocate-rule-run", rid);
          btnRun.disabled = st.reconciling;
          btnRun.addEventListener("click", () => triggerReconcile({ ruleId: rid, dryRun: false }));

          const btnDry = makeEl("button", "btn btn-secondary btn-sm", t("automation.relocateDryRunRuleBtn", null, "Dry-Run"));
          btnDry.type = "button";
          btnDry.setAttribute("data-auto-relocate-rule-dryrun", rid);
          btnDry.disabled = st.reconciling;
          btnDry.addEventListener("click", () => triggerReconcile({ ruleId: rid, dryRun: true }));

          const btnTest = makeEl("button", "btn btn-secondary btn-sm", t("automation.testBtn", null, "Test"));
          btnTest.type = "button";
          btnTest.setAttribute("data-auto-relocate-rule-test", rid);
          btnTest.addEventListener("click", () => openTester({ mode: "saved", ruleId: rid }));

          tdAct.append(btnRun, btnDry, btnTest);
          tr.appendChild(tdAct);
          tbody.appendChild(tr);
        }

        table.append(thead, tbody);
        tableWrap.appendChild(table);
        rulesPanel.appendChild(tableWrap);
      }
      wrap.appendChild(rulesPanel);

      // (c) Interactive Rule Tester Panel
      wrap.appendChild(renderTesterPanel(rules));

      // (d) Durable Relocation History Table
      wrap.appendChild(renderHistoryPanel(rules));

      return wrap;
    }

    return Object.freeze({
      ensureLoaded,
      loadStatus,
      loadHistory,
      triggerReconcile,
      openTester,
      runDiagnosticTest,
      renderTab,
      reset,
      setDisabled,
      isRefreshing: () =>
        Boolean(
          st.refreshing ||
            st.histRefreshing ||
            st.status === PANEL_STATUS.LOADING ||
            st.histStatus === PANEL_STATUS.LOADING
        ),
      getState: () => st,
    });
  }

  globalThis.kakeraAutomationRelocate = Object.freeze({
    create,
    RELOCATE_ACTIONS,
    RELOCATE_DECISIONS,
    MAX_RELOCATE_HINTS,
    EXAMPLE_DRAFT_RULE,
    isForbiddenApiError,
    parseRelocateHintsText,
    parseRelocateSampleResponse,
    buildRelocateTestPayload,
  });
})();
