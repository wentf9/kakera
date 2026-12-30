(() => {
  "use strict";

  const BT_BAN_MIN_TTL_NS = 1e9;
  const BT_BAN_MAX_TTL_NS = 720 * 3600 * 1e9;
  const BT_BAN_MAX_REASON_BYTES = 128;

  const DURATION_UNIT_NS = Object.freeze({
    ns: 1,
    us: 1e3,
    "\u00b5s": 1e3,
    "\u03bcs": 1e3,
    ms: 1e6,
    s: 1e9,
    m: 60 * 1e9,
    h: 3600 * 1e9,
  });

  const SECTION_STATUS = Object.freeze({
    IDLE: "idle",
    LOADING: "loading",
    READY: "ready",
    DISABLED: "disabled",
    AUTH: "auth",
    NOT_IMPLEMENTED: "not_implemented",
    ERROR: "error",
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

  function getValidators() {
    return globalThis.kakeraConfigValidators || null;
  }

  function utf8ByteLength(str) {
    const v = getValidators();
    if (v && typeof v.utf8ByteLength === "function") {
      return v.utf8ByteLength(str);
    }
    if (typeof TextEncoder === "function") {
      return new TextEncoder().encode(String(str)).length;
    }
    return String(str).length;
  }

  function hasControlChar(str) {
    const v = getValidators();
    if (v && typeof v.hasAnyControlChar === "function") {
      return v.hasAnyControlChar(str);
    }
    const s = String(str || "");
    for (let i = 0; i < s.length; i++) {
      const code = s.charCodeAt(i);
      if (code < 0x20 || code === 0x7f) return true;
    }
    return false;
  }

  function isValidIPv4(str) {
    const v = getValidators();
    if (v && typeof v.isValidIPv4 === "function") {
      return v.isValidIPv4(str);
    }
    const parts = String(str || "").split(".");
    if (parts.length !== 4) return false;
    for (let i = 0; i < 4; i++) {
      if (!/^(?:0|[1-9]\d{0,2})$/.test(parts[i])) return false;
      const n = Number(parts[i]);
      if (n < 0 || n > 255) return false;
    }
    return true;
  }

  function parseIPv6Groups(raw) {
    const v = getValidators();
    if (v && typeof v.parseIPv6Groups === "function") {
      return v.parseIPv6Groups(raw);
    }
    if (typeof raw !== "string" || !raw || raw.includes("%")) return null;
    const parts = raw.split("::");
    if (parts.length > 2) return null;

    const parseSide = (side, allowIPv4Tail) => {
      if (!side) return [];
      const segs = side.split(":");
      const out = [];
      for (let i = 0; i < segs.length; i++) {
        const seg = segs[i];
        if (!seg) return null;
        if (allowIPv4Tail && i === segs.length - 1 && seg.includes(".")) {
          if (!isValidIPv4(seg)) return null;
          const octets = seg.split(".").map(Number);
          out.push((octets[0] << 8) | octets[1], (octets[2] << 8) | octets[3]);
        } else {
          if (!/^[0-9a-fA-F]{1,4}$/.test(seg)) return null;
          out.push(Number.parseInt(seg, 16));
        }
      }
      return out;
    };

    const left = parseSide(parts[0], parts.length === 1);
    if (!left) return null;
    if (parts.length === 1) {
      return left.length === 8 ? left : null;
    }
    const right = parseSide(parts[1], true);
    if (!right) return null;
    const missing = 8 - (left.length + right.length);
    if (missing < 1) return null;
    return left.concat(new Array(missing).fill(0), right);
  }

  function isIPv4MappedGroups(groups) {
    return (
      Array.isArray(groups) &&
      groups.length === 8 &&
      groups[0] === 0 &&
      groups[1] === 0 &&
      groups[2] === 0 &&
      groups[3] === 0 &&
      groups[4] === 0 &&
      groups[5] === 0xffff
    );
  }

  function parseDurationNs(raw) {
    const v = getValidators();
    if (v && typeof v.parseGoDurationNs === "function") {
      return v.parseGoDurationNs(raw);
    }
    if (typeof raw !== "string") return null;
    if (!raw || hasControlChar(raw) || raw.startsWith("-") || /\s/.test(raw)) return null;
    const body = raw.startsWith("+") ? raw.slice(1) : raw;
    if (!body || body === "0") return null;
    const tokenRE = /(\d+(?:\.\d+)?|\.\d+)(ns|us|\u00b5s|\u03bcs|ms|s|m|h)/g;
    let total = 0;
    let lastIndex = 0;
    let match;
    while ((match = tokenRE.exec(body)) !== null) {
      if (match.index !== lastIndex) return null;
      lastIndex = tokenRE.lastIndex;
      const num = Number(match[1]);
      const mult = DURATION_UNIT_NS[match[2]];
      if (!Number.isFinite(num) || !mult) return null;
      total += num * mult;
    }
    if (lastIndex !== body.length || !Number.isFinite(total)) return null;
    return total;
  }

  function makeErrorDesc(key, params, fallback, err) {
    return {
      key: key || "",
      params: params || null,
      err: err || null,
      fallback: fallback !== undefined ? fallback : "",
    };
  }

  function validateManualBanPrefix(raw) {
    if (typeof raw !== "string" || !raw) {
      return makeErrorDesc(i18nKey("btBans.errPrefixRequired"), null, "Enter an IP address or CIDR prefix to ban.");
    }
    if (raw.trim() !== raw || hasControlChar(raw) || /\s/.test(raw)) {
      return makeErrorDesc(
        i18nKey("btBans.errPrefixPadding"),
        null,
        "Prefix must not have leading/trailing whitespace or control characters."
      );
    }
    if (raw.includes("%")) {
      return makeErrorDesc(i18nKey("btBans.errPrefixZone"), null, "IPv6 zone identifiers are not allowed.");
    }
    const slashIdx = raw.indexOf("/");
    if (slashIdx === -1) {
      if (isValidIPv4(raw) || parseIPv6Groups(raw)) return null;
      return makeErrorDesc(i18nKey("btBans.errPrefixInvalid"), null, "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix.");
    }
    const parts = raw.split("/");
    if (parts.length !== 2 || !/^(0|[1-9]\d{0,2})$/.test(parts[1])) {
      return makeErrorDesc(i18nKey("btBans.errPrefixInvalid"), null, "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix.");
    }
    const ipStr = parts[0];
    const bits = Number(parts[1]);
    if (isValidIPv4(ipStr)) {
      if (bits > 32) {
        return makeErrorDesc(i18nKey("btBans.errPrefixInvalid"), null, "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix.");
      }
      if (bits !== 32) {
        return makeErrorDesc(
          i18nKey("btBans.errPrefixRange"),
          null,
          "Manual bans only support a single IP, IPv4 /32, or IPv6 /64-/128. Use Static Blocked CIDRs for broader ranges."
        );
      }
      return null;
    }
    const groups = parseIPv6Groups(ipStr);
    if (!groups || bits > 128) {
      return makeErrorDesc(i18nKey("btBans.errPrefixInvalid"), null, "Enter a valid IPv4/IPv6 address, IPv4 /32, or IPv6 /64-/128 prefix.");
    }
    if (isIPv4MappedGroups(groups)) {
      if (bits !== 128) {
        return makeErrorDesc(
          i18nKey("btBans.errPrefixRange"),
          null,
          "Manual bans only support a single IP, IPv4 /32, or IPv6 /64-/128. Use Static Blocked CIDRs for broader ranges."
        );
      }
      return null;
    }
    if (bits < 64) {
      return makeErrorDesc(
        i18nKey("btBans.errPrefixRange"),
        null,
        "Manual bans only support a single IP, IPv4 /32, or IPv6 /64-/128. Use Static Blocked CIDRs for broader ranges."
      );
    }
    return null;
  }

  function validateManualBanForm(form) {
    const prefix = form && typeof form.prefix === "string" ? form.prefix : "";
    const prefixErr = validateManualBanPrefix(prefix);
    if (prefixErr) return { ok: false, payload: null, error: prefixErr };

    const payload = { prefix };

    const ttlRaw = String(form && form.ttl !== undefined && form.ttl !== null ? form.ttl : "").trim();
    if (ttlRaw) {
      if (hasControlChar(ttlRaw)) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(i18nKey("btBans.errControlChars"), null, "Fields must not contain control characters."),
        };
      }
      const ns = parseDurationNs(ttlRaw);
      if (ns === null || ns < BT_BAN_MIN_TTL_NS || ns > BT_BAN_MAX_TTL_NS) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(
            i18nKey("btBans.errTtlRange"),
            null,
            "TTL must be a Go duration between 1s and 720h (e.g. 30m, 24h), or blank for default."
          ),
        };
      }
      payload.ttl = ttlRaw;
    }

    const reasonRaw = String(form && form.reason !== undefined && form.reason !== null ? form.reason : "").trim();
    if (reasonRaw) {
      if (hasControlChar(reasonRaw)) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(i18nKey("btBans.errControlChars"), null, "Fields must not contain control characters."),
        };
      }
      if (utf8ByteLength(reasonRaw) > BT_BAN_MAX_REASON_BYTES) {
        return {
          ok: false,
          payload: null,
          error: makeErrorDesc(
            i18nKey("btBans.errReasonTooLong"),
            { max: BT_BAN_MAX_REASON_BYTES },
            "Reason must be at most " + BT_BAN_MAX_REASON_BYTES + " UTF-8 bytes."
          ),
        };
      }
      payload.reason = reasonRaw;
    }

    return { ok: true, payload, error: null };
  }

  function normalizeBTBansResponse(raw) {
    const toNonNegInt = (v) => {
      const n = Number(v);
      return Number.isFinite(n) && n > 0 ? Math.trunc(n) : 0;
    };
    return {
      bt_enabled: Boolean(raw && raw.bt_enabled),
      anti_leech_enabled: Boolean(raw && raw.anti_leech_enabled),
      mode: raw && typeof raw.mode === "string" ? raw.mode : "",
      static_blocked_count: toNonNegInt(raw && raw.static_blocked_count),
      subscribed_cidr_count: toNonNegInt(raw && raw.subscribed_cidr_count),
      subscribed_peer_id_count: toNonNegInt(raw && raw.subscribed_peer_id_count),
      subscribed_client_name_count: toNonNegInt(raw && raw.subscribed_client_name_count),
      stall_paused_count: toNonNegInt(raw && raw.stall_paused_count),
      bans: raw && Array.isArray(raw.bans) ? raw.bans.filter((b) => b && typeof b === "object") : [],
      rule_subscriptions:
        raw && Array.isArray(raw.rule_subscriptions)
          ? raw.rule_subscriptions.filter((s) => s && typeof s === "object")
          : [],
    };
  }

  function create(host) {
    const kakera = host && host.kakera ? host.kakera : globalThis.kakera;

    let loadSeq = 0;
    const state = {
      status: SECTION_STATUS.IDLE,
      data: null,
      refreshing: false,
      filter: "",
      form: {
        prefix: "",
        ttl: "",
        reason: "",
        error: null,
      },
      error: null,
      mutating: false,
      mutatingAction: "",
      unbanningPrefix: "",
    };

    const refs = {
      tbody: null,
      tableWrap: null,
      emptyEl: null,
      countEl: null,
      clearBtn: null,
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

    function requestRender() {
      if (host && typeof host.requestRender === "function") {
        host.requestRender();
      }
    }

    function isActive() {
      return Boolean(host && typeof host.isActive === "function" && host.isActive());
    }

    function isNotImplementedError(err) {
      if (!err) return false;
      return Boolean(err.status === 501 || err.code === "not_configured" || err.code === "not_implemented");
    }

    function applyErrorStatus(err) {
      if (!err) return false;
      if (err.status === 404) {
        state.status = SECTION_STATUS.DISABLED;
        state.data = null;
        state.error = null;
        return true;
      }
      if (err.status === 401) {
        state.status = SECTION_STATUS.AUTH;
        state.data = null;
        state.error = null;
        return true;
      }
      if (isNotImplementedError(err)) {
        state.status = SECTION_STATUS.NOT_IMPLEMENTED;
        state.data = null;
        state.error = null;
        return true;
      }
      return false;
    }

    function resetState() {
      loadSeq++;
      state.status = getCaps().apiV1 ? SECTION_STATUS.IDLE : SECTION_STATUS.DISABLED;
      state.data = null;
      state.refreshing = false;
      state.error = null;
      state.mutating = false;
      state.mutatingAction = "";
      state.unbanningPrefix = "";
      state.form.error = null;
    }

    async function loadBTBans(force, opts) {
      const preserveError = Boolean(opts && opts.preserveError);
      if (!kakera || !getCaps().apiV1) {
        state.status = SECTION_STATUS.DISABLED;
        state.data = null;
        state.refreshing = false;
        state.error = null;
        if (isActive()) requestRender();
        return;
      }
      if (!force && (state.status === SECTION_STATUS.LOADING || state.refreshing)) return;
      if (state.mutating) return;

      const seq = ++loadSeq;
      const hasData = state.data !== null;
      state.refreshing = true;
      if (!hasData) {
        state.status = SECTION_STATUS.LOADING;
      }
      if (!preserveError) {
        state.error = null;
      }
      if (isActive()) requestRender();

      try {
        const data = await kakera.apiFetch("/kakera/api/v1/bt/bans", { method: "GET" });
        if (seq !== loadSeq) return;
        state.data = normalizeBTBansResponse(data);
        state.status = SECTION_STATUS.READY;
        if (!preserveError) {
          state.error = null;
        }
      } catch (err) {
        if (seq !== loadSeq) return;
        if (!applyErrorStatus(err)) {
          state.status = SECTION_STATUS.ERROR;
          state.error = makeErrorDesc(
            i18nKey("btBans.loadError"),
            null,
            "Failed to load BT anti-leech bans: {message}",
            err
          );
        }
      } finally {
        if (seq === loadSeq) {
          state.refreshing = false;
          if (isActive()) {
            requestRender();
          }
        }
      }
    }

    async function submitManualBTBan() {
      if (state.mutating) return;
      const data = state.data;
      if (!data || !data.bt_enabled || !data.anti_leech_enabled) return;

      const check = validateManualBanForm(state.form);
      if (!check.ok) {
        state.form.error = check.error;
        if (refs.formErrorEl) {
          refs.formErrorEl.textContent = renderDescriptor(check.error);
          refs.formErrorEl.classList.remove("hidden");
        } else if (isActive()) {
          requestRender();
        }
        return;
      }

      const seq = loadSeq;
      state.mutating = true;
      state.mutatingAction = "ban";
      state.form.error = null;
      state.error = null;
      if (isActive()) requestRender();

      try {
        await kakera.apiFetch("/kakera/api/v1/bt/bans", {
          method: "POST",
          body: check.payload,
        });
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        state.form.prefix = "";
        state.form.ttl = "";
        state.form.reason = "";
        state.form.error = null;
        showToast("btBans.toastBanned", { prefix: check.payload.prefix }, "ok", "Banned " + check.payload.prefix);
        await loadBTBans(true);
      } catch (err) {
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        if (applyErrorStatus(err)) {
          if (isActive()) requestRender();
          return;
        }
        state.form.error = makeErrorDesc(
          i18nKey("btBans.banError"),
          null,
          "Manual ban failed: {message}",
          err
        );
        if (err && (err.status === 409 || err.code === "illegal_state")) {
          await loadBTBans(true);
          return;
        }
        if (isActive()) requestRender();
      }
    }

    async function unbanBTPrefix(prefix) {
      if (state.mutating || !prefix) return;
      const seq = loadSeq;
      state.mutating = true;
      state.mutatingAction = "unban";
      state.unbanningPrefix = prefix;
      state.error = null;
      if (isActive()) requestRender();

      try {
        const res = await kakera.apiFetch("/kakera/api/v1/bt/bans?prefix=" + encodeURIComponent(prefix), {
          method: "DELETE",
        });
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        state.unbanningPrefix = "";
        if (res && res.removed === false) {
          showToast("btBans.toastAlreadyRemoved", { prefix }, "info", prefix + " was already removed.");
        } else {
          showToast("btBans.toastUnbanned", { prefix }, "ok", "Unbanned " + prefix);
        }
        await loadBTBans(true);
      } catch (err) {
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        state.unbanningPrefix = "";
        if (applyErrorStatus(err)) {
          if (isActive()) requestRender();
          return;
        }
        state.error = makeErrorDesc(
          i18nKey("btBans.unbanError"),
          null,
          "Unban failed: {message}",
          err
        );
        if (err && (err.status === 409 || err.code === "illegal_state")) {
          await loadBTBans(true, { preserveError: true });
          return;
        }
        if (isActive()) requestRender();
      }
    }

    async function clearAllBTBans() {
      const data = state.data;
      if (state.mutating || !data || !data.bt_enabled || !data.anti_leech_enabled || data.bans.length === 0) {
        return;
      }
      const seq = loadSeq;
      let confirmed = false;
      if (kakera && typeof kakera.confirm === "function") {
        confirmed = await kakera.confirm({
          titleKey: "btBans.confirmClearTitle",
          titleFallback: "Clear All Dynamic Bans?",
          messageKey: "btBans.confirmClearMessage",
          messageParams: { count: data.bans.length },
          messageFallback: "Remove all " + data.bans.length + " active dynamic and manual bans? Static blocked_cidrs remain in effect.",
          confirmKey: "btBans.confirmClearBtn",
          confirmFallback: "Clear All",
          danger: true,
        });
      }
      if (!confirmed || seq !== loadSeq || state.mutating) return;

      state.mutating = true;
      state.mutatingAction = "clear";
      state.error = null;
      if (isActive()) requestRender();

      try {
        const res = await kakera.apiFetch("/kakera/api/v1/bt/bans?all=true", {
          method: "DELETE",
        });
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        const cleared = Math.max(0, Number(res && res.cleared) || 0);
        showToast("btBans.toastCleared", { count: cleared }, "ok", "Cleared " + cleared + " ban(s).");
        await loadBTBans(true);
      } catch (err) {
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        if (applyErrorStatus(err)) {
          if (isActive()) requestRender();
          return;
        }
        state.error = makeErrorDesc(
          i18nKey("btBans.clearError"),
          null,
          "Clear all bans failed: {message}",
          err
        );
        if (err && (err.status === 409 || err.code === "illegal_state")) {
          await loadBTBans(true, { preserveError: true });
          return;
        }
        if (isActive()) requestRender();
      }
    }

    async function refreshBTRules() {
      const data = state.data;
      if (
        state.mutating ||
        !data ||
        !data.bt_enabled ||
        !data.anti_leech_enabled ||
        data.rule_subscriptions.length === 0
      ) {
        return;
      }
      const seq = loadSeq;
      state.mutating = true;
      state.mutatingAction = "refresh_rules";
      state.error = null;
      if (isActive()) requestRender();

      try {
        const res = await kakera.apiFetch("/kakera/api/v1/bt/rules/refresh", {
          method: "POST",
        });
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        const cidrs = Math.max(0, Number(res && res.subscribed_cidr_count) || 0);
        const patterns =
          Math.max(0, Number(res && res.subscribed_peer_id_count) || 0) +
          Math.max(0, Number(res && res.subscribed_client_name_count) || 0);
        const subs = res && Array.isArray(res.rule_subscriptions) ? res.rule_subscriptions : [];
        const errCount = subs.filter((s) => s && typeof s === "object" && s.last_error).length;
        if (errCount > 0) {
          showToast(
            "btBans.toastRulesRefreshedWarn",
            { cidrs, patterns, errors: errCount },
            "warn",
            "Refreshed rules (" + cidrs + " CIDRs, " + patterns + " patterns; " + errCount + " feed error(s))."
          );
        } else {
          showToast(
            "btBans.toastRulesRefreshed",
            { cidrs, patterns },
            "ok",
            "Refreshed rules (" + cidrs + " CIDRs, " + patterns + " patterns)."
          );
        }
        await loadBTBans(true);
      } catch (err) {
        if (seq !== loadSeq) return;
        state.mutating = false;
        state.mutatingAction = "";
        if (applyErrorStatus(err)) {
          if (isActive()) requestRender();
          return;
        }
        state.error = makeErrorDesc(
          i18nKey("btBans.refreshRulesError"),
          null,
          "Refresh external rules failed: {message}",
          err
        );
        if (err && (err.status === 409 || err.code === "illegal_state")) {
          await loadBTBans(true, { preserveError: true });
          return;
        }
        if (isActive()) requestRender();
      }
    }

    function getRuleSubStatus(sub) {
      if (sub && sub.last_error) {
        return {
          kind: "error",
          badgeClass: "bt-bans-badge--error",
          label: t("btBans.subs.statusError", null, "Error"),
          errorText: String(sub.last_error),
        };
      }
      if (sub && sub.not_modified) {
        return {
          kind: "not_modified",
          badgeClass: "bt-bans-badge--not-modified",
          label: t("btBans.subs.statusNotModified", null, "Not Modified"),
          errorText: "",
        };
      }
      if (sub && sub.last_success_at) {
        return {
          kind: "ok",
          badgeClass: "bt-bans-badge--ok",
          label: t("btBans.subs.statusOk", null, "OK"),
          errorText: "",
        };
      }
      return {
        kind: "pending",
        badgeClass: "bt-bans-badge--pending",
        label: t("btBans.subs.statusPending", null, "Pending"),
        errorText: "",
      };
    }

    function getModeLabel(data) {
      if (!data || !data.bt_enabled || !data.mode) return "—";
      if (data.mode === "ban") return t("btBans.modeBan", null, "Ban");
      if (data.mode === "log_only") return t("btBans.modeLogOnly", null, "Log Only");
      return data.mode;
    }

    function getSourceLabel(src) {
      if (src === "auto") return t("btBans.source.auto", null, "Auto");
      if (src === "manual") return t("btBans.source.manual", null, "Manual");
      return src ? String(src) : "--";
    }

    function getReasonLabel(reason) {
      switch (reason) {
        case "peer_id":
          return t("btBans.reason.peerId", null, "Peer ID");
        case "client_name":
          return t("btBans.reason.clientName", null, "Client Name");
        case "progress_rewind":
          return t("btBans.reason.progressRewind", null, "Progress Rewind");
        case "progress_stall":
          return t("btBans.reason.progressStall", null, "Progress Stall");
        case "excessive_upload":
          return t("btBans.reason.excessiveUpload", null, "Excessive Upload");
        case "manual":
          return t("btBans.reason.manual", null, "Manual");
        default:
          return reason ? String(reason) : "--";
      }
    }

    function formatBytes(bytes) {
      const n = Math.max(0, Number(bytes) || 0);
      if (kakera && typeof kakera.formatBytes === "function") {
        return kakera.formatBytes(n);
      }
      return String(n) + " B";
    }

    function formatTimestamp(ts) {
      if (!ts) return "--";
      if (kakera && typeof kakera.formatTimestamp === "function") {
        return kakera.formatTimestamp(ts);
      }
      const dt = new Date(String(ts));
      return Number.isNaN(dt.getTime()) ? "--" : dt.toISOString();
    }

    function formatRemainingTTL(expiresAtRaw) {
      if (!expiresAtRaw) return { text: "--", title: "", expired: false };
      const raw = String(expiresAtRaw);
      const dt = new Date(raw);
      if (Number.isNaN(dt.getTime())) return { text: "--", title: raw, expired: false };
      const diffMs = dt.getTime() - Date.now();
      if (diffMs <= 0) {
        return { text: t("btBans.expired", null, "Expired"), title: raw, expired: true };
      }
      const totalSec = Math.ceil(diffMs / 1000);
      const days = Math.floor(totalSec / 86400);
      const hours = Math.floor((totalSec % 86400) / 3600);
      const mins = Math.floor((totalSec % 3600) / 60);
      const secs = totalSec % 60;
      let rel;
      if (days > 0) rel = days + "d " + hours + "h";
      else if (hours > 0) rel = hours + "h " + mins + "m";
      else if (mins > 0) rel = mins + "m " + secs + "s";
      else rel = secs + "s";
      return { text: rel + " · " + formatTimestamp(raw), title: raw, expired: false };
    }

    function truncateInfoHash(hash) {
      const str = hash ? String(hash) : "";
      if (!str) return "--";
      return str.length <= 16 ? str : str.slice(0, 12) + "\u2026";
    }

    function banMatchesFilter(entry, queryLower) {
      if (!queryLower) return true;
      const fields = [entry.prefix, entry.reason, entry.rule, entry.client_name, entry.info_hash, entry.peer_id];
      for (let i = 0; i < fields.length; i++) {
        if (fields[i] && String(fields[i]).toLowerCase().includes(queryLower)) {
          return true;
        }
      }
      return false;
    }

    function renderRuleSubscriptionsPanel(data, canMutate) {
      const subs = Array.isArray(data.rule_subscriptions) ? data.rule_subscriptions : [];
      const panel = makeEl("div", "bt-bans-subs");
      panel.setAttribute("data-bt-rule-subs-panel", "true");

      const head = makeEl("div", "bt-bans-subs-head");
      head.appendChild(makeEl("h4", "bt-bans-form-title", t("btBans.subs.title", null, "External Rule Subscriptions")));

      const isRefreshing = state.mutating && state.mutatingAction === "refresh_rules";
      const btnRefreshRules = makeEl(
        "button",
        "btn btn-secondary btn-sm",
        isRefreshing
          ? t("btBans.refreshingRules", null, "Refreshing...")
          : t("btBans.refreshRules", null, "Refresh Rules")
      );
      btnRefreshRules.type = "button";
      btnRefreshRules.setAttribute("data-bt-rules-refresh", "true");
      btnRefreshRules.disabled = !canMutate || state.mutating || subs.length === 0;
      btnRefreshRules.addEventListener("click", () => refreshBTRules());
      head.appendChild(btnRefreshRules);
      panel.appendChild(head);

      if (subs.length === 0) {
        panel.appendChild(
          makeEl("p", "bt-bans-subs-empty", t("btBans.subs.empty", null, "No external rule subscription URLs configured."))
        );
        return panel;
      }

      const tableWrap = makeEl("div", "table-wrap bt-bans-table-wrap");
      const table = makeEl("table", "bt-bans-table bt-bans-subs-table");
      const thead = document.createElement("thead");
      const headRow = document.createElement("tr");
      const cols = [
        t("btBans.subs.colUrl", null, "Subscription URL"),
        t("btBans.subs.colCidrs", null, "CIDRs"),
        t("btBans.subs.colPeerIds", null, "Peer IDs"),
        t("btBans.subs.colClients", null, "Clients"),
        t("btBans.subs.colLastSync", null, "Last Sync"),
        t("btBans.subs.colStatus", null, "Status"),
      ];
      for (let i = 0; i < cols.length; i++) {
        const th = makeEl("th", "", cols[i]);
        th.scope = "col";
        headRow.appendChild(th);
      }
      thead.appendChild(headRow);

      const tbody = document.createElement("tbody");
      for (let i = 0; i < subs.length; i++) {
        const sub = subs[i];
        const tr = document.createElement("tr");
        const urlRaw = sub.url ? String(sub.url) : "";
        tr.setAttribute("data-bt-rule-sub-row", urlRaw);

        const tdUrl = document.createElement("td");
        const urlEl = makeEl("span", "bt-bans-mono bt-bans-sub-url", urlRaw || "--");
        urlEl.setAttribute("dir", "ltr");
        if (urlRaw) urlEl.title = urlRaw;
        tdUrl.appendChild(urlEl);

        const tdCidrs = document.createElement("td");
        tdCidrs.appendChild(makeEl("span", "bt-bans-num", String(Math.max(0, Number(sub.cidr_count) || 0))));

        const tdPeerIds = document.createElement("td");
        tdPeerIds.appendChild(makeEl("span", "bt-bans-num", String(Math.max(0, Number(sub.peer_id_count) || 0))));

        const tdClients = document.createElement("td");
        tdClients.appendChild(makeEl("span", "bt-bans-num", String(Math.max(0, Number(sub.client_name_count) || 0))));

        const tdLastSync = document.createElement("td");
        const syncRaw = sub.last_success_at ? String(sub.last_success_at) : (sub.last_attempt_at ? String(sub.last_attempt_at) : "");
        const syncEl = makeEl("span", "bt-bans-time", formatTimestamp(syncRaw));
        if (syncRaw) syncEl.title = syncRaw;
        tdLastSync.appendChild(syncEl);

        const tdStatus = document.createElement("td");
        const st = getRuleSubStatus(sub);
        const statusWrap = makeEl("div", "bt-bans-sub-status");
        const badge = makeEl("span", "bt-bans-badge " + st.badgeClass, st.label);
        badge.setAttribute("data-bt-rule-sub-status", st.kind);
        if (st.errorText) badge.title = st.errorText;
        statusWrap.appendChild(badge);
        if (st.errorText) {
          const errEl = makeEl("span", "bt-bans-sub-err", st.errorText);
          errEl.title = st.errorText;
          statusWrap.appendChild(errEl);
        }
        tdStatus.appendChild(statusWrap);

        tr.append(tdUrl, tdCidrs, tdPeerIds, tdClients, tdLastSync, tdStatus);
        tbody.appendChild(tr);
      }

      table.append(thead, tbody);
      tableWrap.appendChild(table);
      panel.appendChild(tableWrap);
      return panel;
    }

    function renderTableBody() {
      if (!refs.tbody || !refs.emptyEl || !refs.countEl || !refs.tableWrap) return;
      const data = state.data;
      const allBans = data && Array.isArray(data.bans) ? data.bans : [];
      const queryLower = String(state.filter || "").trim().toLowerCase();
      const filtered = queryLower ? allBans.filter((entry) => banMatchesFilter(entry, queryLower)) : allBans;

      refs.countEl.textContent = queryLower
        ? t("btBans.filteredCount", { shown: filtered.length, total: allBans.length }, "Showing " + filtered.length + " of " + allBans.length)
        : t("btBans.totalCount", { count: allBans.length }, allBans.length + " bans");

      if (filtered.length === 0) {
        refs.tbody.replaceChildren();
        refs.tableWrap.classList.add("hidden");
        refs.emptyEl.classList.remove("hidden");
        refs.emptyEl.textContent = queryLower
          ? t("btBans.emptyFiltered", null, "No bans match the current filter.")
          : t("btBans.empty", null, "No active dynamic or manual bans.");
        return;
      }

      refs.tableWrap.classList.remove("hidden");
      refs.emptyEl.classList.add("hidden");

      const rowNodes = [];
      for (let i = 0; i < filtered.length; i++) {
        const entry = filtered[i];
        const tr = document.createElement("tr");
        tr.setAttribute("data-bt-ban-row", entry.prefix ? String(entry.prefix) : "");

        const tdPrefix = document.createElement("td");
        const prefixEl = makeEl("span", "bt-bans-mono", entry.prefix ? String(entry.prefix) : "--");
        prefixEl.setAttribute("dir", "ltr");
        tdPrefix.appendChild(prefixEl);

        const tdSource = document.createElement("td");
        const srcRaw = entry.source ? String(entry.source) : "";
        const srcBadge = makeEl(
          "span",
          "bt-bans-badge " + (srcRaw === "manual" ? "bt-bans-badge--manual" : "bt-bans-badge--auto"),
          getSourceLabel(srcRaw)
        );
        if (srcRaw) srcBadge.title = srcRaw;
        tdSource.appendChild(srcBadge);

        const tdReason = document.createElement("td");
        const reasonRaw = entry.reason ? String(entry.reason) : "";
        const reasonEl = makeEl("span", "", getReasonLabel(reasonRaw));
        if (reasonRaw) reasonEl.title = reasonRaw;
        tdReason.appendChild(reasonEl);

        const tdRule = document.createElement("td");
        const ruleRaw = entry.rule ? String(entry.rule) : "";
        const ruleEl = makeEl("span", "bt-bans-rule", ruleRaw || "--");
        if (ruleRaw) ruleEl.title = ruleRaw;
        tdRule.appendChild(ruleEl);

        const tdClient = document.createElement("td");
        const clientName = entry.client_name ? String(entry.client_name) : "";
        const peerID = entry.peer_id ? String(entry.peer_id) : "";
        if (!clientName && !peerID) {
          tdClient.textContent = "--";
        } else {
          const clientWrap = makeEl("div", "bt-bans-client");
          if (clientName) {
            const nameEl = makeEl("span", "bt-bans-client-name", clientName);
            nameEl.title = clientName;
            clientWrap.appendChild(nameEl);
          }
          if (peerID) {
            const pidEl = makeEl("span", "bt-bans-mono bt-bans-peer-id", peerID);
            pidEl.setAttribute("dir", "ltr");
            pidEl.title = peerID;
            clientWrap.appendChild(pidEl);
          }
          tdClient.appendChild(clientWrap);
        }

        const tdHash = document.createElement("td");
        const hashRaw = entry.info_hash ? String(entry.info_hash) : "";
        const hashEl = makeEl("span", hashRaw ? "bt-bans-mono" : "", truncateInfoHash(hashRaw));
        if (hashRaw) {
          hashEl.setAttribute("dir", "ltr");
          hashEl.title = hashRaw;
        }
        tdHash.appendChild(hashEl);

        const tdUploaded = document.createElement("td");
        const uploadedRaw = Math.max(0, Number(entry.uploaded_bytes) || 0);
        const uploadedEl = makeEl("span", "bt-bans-num", formatBytes(uploadedRaw));
        uploadedEl.title = String(uploadedRaw) + " B";
        tdUploaded.appendChild(uploadedEl);

        const tdBannedAt = document.createElement("td");
        const bannedAtRaw = entry.banned_at ? String(entry.banned_at) : "";
        const bannedAtEl = makeEl("span", "bt-bans-time", formatTimestamp(bannedAtRaw));
        if (bannedAtRaw) bannedAtEl.title = bannedAtRaw;
        tdBannedAt.appendChild(bannedAtEl);

        const tdExpires = document.createElement("td");
        const exp = formatRemainingTTL(entry.expires_at);
        const expEl = makeEl("span", "bt-bans-time" + (exp.expired ? " bt-bans-expired" : ""), exp.text);
        if (exp.title) expEl.title = exp.title;
        tdExpires.appendChild(expEl);

        const tdActions = document.createElement("td");
        tdActions.className = "bt-bans-actions-cell";
        const prefixVal = entry.prefix ? String(entry.prefix) : "";
        const isRowUnbanning = state.mutating && state.unbanningPrefix === prefixVal;
        const btnUnban = makeEl(
          "button",
          "btn btn-secondary btn-sm",
          isRowUnbanning ? t("btBans.unbanning", null, "Unbanning...") : t("btBans.unban", null, "Unban")
        );
        btnUnban.type = "button";
        btnUnban.setAttribute("data-bt-ban-unban", prefixVal);
        btnUnban.disabled = state.mutating || !prefixVal;
        btnUnban.addEventListener("click", () => unbanBTPrefix(prefixVal));
        tdActions.appendChild(btnUnban);

        tr.append(tdPrefix, tdSource, tdReason, tdRule, tdClient, tdHash, tdUploaded, tdBannedAt, tdExpires, tdActions);
        rowNodes.push(tr);
      }
      refs.tbody.replaceChildren(...rowNodes);
    }

    function renderSection() {
      refs.tbody = null;
      refs.tableWrap = null;
      refs.emptyEl = null;
      refs.countEl = null;
      refs.clearBtn = null;
      refs.formErrorEl = null;

      const sec = makeEl("section", "settings-section bt-bans-section");
      sec.setAttribute("data-bt-bans-status", state.status);

      const head = makeEl("div", "settings-section-head");
      const titleWrap = makeEl("div", "");
      titleWrap.appendChild(makeEl("h3", "settings-section-title", t("btBans.title", null, "BT Anti-Leech Bans")));
      titleWrap.appendChild(
        makeEl(
          "p",
          "settings-section-desc",
          t("btBans.subtitle", null, "Inspect active dynamic and manual peer bans, add temporary manual bans, or clear bans without restarting.")
        )
      );
      const headActions = makeEl("div", "settings-section-actions");
      const caps = getCaps();
      if (caps.apiV1) {
        const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("btBans.refresh", null, "Refresh"));
        btnRefresh.type = "button";
        btnRefresh.setAttribute("data-bt-ban-refresh", "true");
        btnRefresh.disabled = state.status === SECTION_STATUS.LOADING || state.refreshing || state.mutating;
        btnRefresh.addEventListener("click", () => loadBTBans(true));
        headActions.appendChild(btnRefresh);
      }
      head.append(titleWrap, headActions);
      sec.appendChild(head);

      if (!caps.apiV1 || state.status === SECTION_STATUS.DISABLED) {
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--info",
            t("btBans.apiDisabled", null, "BT anti-leech ban management requires Native API v1 (/kakera/api/v1/bt/bans), which is currently disabled or unavailable on this daemon.")
          )
        );
        return sec;
      }

      if (state.status === SECTION_STATUS.AUTH) {
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--warn",
            t("btBans.authRequired", null, "Authentication required to access BT anti-leech bans. Enter your API secret in the top bar and click Refresh.")
          )
        );
        return sec;
      }

      if (state.status === SECTION_STATUS.NOT_IMPLEMENTED) {
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--info",
            t("btBans.notConfigured", null, "BT anti-leech ban store is not configured on this daemon (501 Not Implemented).")
          )
        );
        return sec;
      }

      if (state.status === SECTION_STATUS.LOADING && !state.data) {
        sec.appendChild(makeEl("div", "settings-loading", t("btBans.loading", null, "Loading BT anti-leech bans...")));
        return sec;
      }

      if (state.error) {
        sec.appendChild(makeEl("div", "settings-notice settings-notice--warn", renderDescriptor(state.error)));
      }

      if (!state.data) {
        const retryWrap = makeEl("div", "bt-bans-retry");
        const btnRetry = makeEl("button", "btn btn-secondary btn-sm", t("btBans.retry", null, "Retry"));
        btnRetry.type = "button";
        btnRetry.addEventListener("click", () => loadBTBans(true));
        retryWrap.appendChild(btnRetry);
        sec.appendChild(retryWrap);
        return sec;
      }

      const data = state.data;
      const canMutate = Boolean(data.bt_enabled && data.anti_leech_enabled);

      const summaryBar = makeEl("div", "bt-bans-summary");
      const makeStat = (label, value, toneClass, statKey) => {
        const card = makeEl("div", "bt-bans-stat");
        if (statKey) card.setAttribute("data-bt-stat", statKey);
        card.appendChild(makeEl("div", "bt-bans-stat-label", label));
        card.appendChild(makeEl("div", "bt-bans-stat-value" + (toneClass ? " " + toneClass : ""), value));
        return card;
      };

      const subPatternsCount = data.subscribed_peer_id_count + data.subscribed_client_name_count;
      summaryBar.append(
        makeStat(
          t("btBans.summary.btEngine", null, "BT Engine"),
          data.bt_enabled ? t("btBans.stateEnabled", null, "Enabled") : t("btBans.stateDisabled", null, "Disabled"),
          data.bt_enabled ? "is-ok" : "is-muted"
        ),
        makeStat(
          t("btBans.summary.antiLeech", null, "Anti-Leech"),
          data.anti_leech_enabled ? t("btBans.stateEnabled", null, "Enabled") : t("btBans.stateDisabled", null, "Disabled"),
          data.anti_leech_enabled ? "is-ok" : "is-muted"
        ),
        makeStat(t("btBans.summary.mode", null, "Mode"), getModeLabel(data), data.mode === "log_only" && data.bt_enabled ? "is-warn" : ""),
        makeStat(t("btBans.summary.activeBans", null, "Active Bans"), String(data.bans.length), ""),
        makeStat(t("btBans.summary.staticBlocked", null, "Static Blocked CIDRs"), String(data.static_blocked_count), ""),
        makeStat(t("btBans.summary.subscribedCidrs", null, "Subscribed CIDRs"), String(data.subscribed_cidr_count), "", "subscribed-cidrs"),
        makeStat(t("btBans.summary.subscribedPatterns", null, "Subscribed Patterns"), String(subPatternsCount), "", "subscribed-patterns"),
        makeStat(t("btBans.summary.stallPaused", null, "Stall-Paused Torrents"), String(data.stall_paused_count), "")
      );

      const configLink = makeEl("a", "btn btn-secondary btn-sm bt-bans-config-link", t("btBans.openConfig", null, "Configure Anti-Leech"));
      configLink.href = "#settings/cfg-bt";
      configLink.setAttribute("data-bt-ban-config-link", "true");
      configLink.addEventListener("click", (ev) => {
        ev.preventDefault();
        if (host && typeof host.navigateSection === "function") {
          host.navigateSection("cfg-bt");
        } else if (kakera && typeof kakera.navigate === "function") {
          kakera.navigate("settings", "cfg-bt");
        }
      });
      summaryBar.appendChild(configLink);
      sec.appendChild(summaryBar);

      if (canMutate && data.mode === "log_only") {
        sec.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--info",
            t("btBans.logOnlyNote", null, "Anti-leech is in log_only mode: automatic detections and stall upload pause are observed only, while static blocked_cidrs and manual bans remain enforced.")
          )
        );
      }

      sec.appendChild(renderRuleSubscriptionsPanel(data, canMutate));

      const formCard = makeEl("form", "bt-bans-form");
      formCard.noValidate = true;
      formCard.addEventListener("submit", (ev) => {
        ev.preventDefault();
        submitManualBTBan();
      });

      formCard.appendChild(makeEl("h4", "bt-bans-form-title", t("btBans.formTitle", null, "Add Manual Ban")));

      if (!canMutate) {
        formCard.appendChild(
          makeEl(
            "div",
            "settings-notice settings-notice--info",
            !data.bt_enabled
              ? t("btBans.disabledBtHint", null, "Manual bans are unavailable while the BitTorrent engine is disabled.")
              : t("btBans.disabledAntiLeechHint", null, "Manual bans are unavailable while BT anti-leech is disabled. Enable it in BitTorrent Anti-Leech settings.")
          )
        );
      }

      const formGrid = makeEl("div", "bt-bans-form-grid");
      const inputsDisabled = !canMutate || state.mutating;
      const clearFormErrorInPlace = () => {
        if (state.form.error) {
          state.form.error = null;
          if (refs.formErrorEl) {
            refs.formErrorEl.textContent = "";
            refs.formErrorEl.classList.add("hidden");
          }
        }
      };

      const prefixField = makeEl("label", "bt-bans-field");
      prefixField.appendChild(makeEl("span", "bt-bans-field-label", t("btBans.fieldPrefix", null, "IP / Prefix")));
      const prefixInput = document.createElement("input");
      prefixInput.type = "text";
      prefixInput.autocomplete = "off";
      prefixInput.spellcheck = false;
      prefixInput.setAttribute("dir", "ltr");
      prefixInput.setAttribute("data-bt-ban-prefix", "true");
      prefixInput.placeholder = t("btBans.fieldPrefixPlaceholder", null, "e.g. 203.0.113.10 or 2001:db8::/64");
      prefixInput.value = state.form.prefix;
      prefixInput.disabled = inputsDisabled;
      prefixInput.addEventListener("input", () => {
        state.form.prefix = prefixInput.value;
        clearFormErrorInPlace();
      });
      prefixField.appendChild(prefixInput);

      const ttlField = makeEl("label", "bt-bans-field");
      ttlField.appendChild(makeEl("span", "bt-bans-field-label", t("btBans.fieldTtl", null, "TTL (optional)")));
      const ttlInput = document.createElement("input");
      ttlInput.type = "text";
      ttlInput.autocomplete = "off";
      ttlInput.spellcheck = false;
      ttlInput.setAttribute("dir", "ltr");
      ttlInput.setAttribute("data-bt-ban-ttl", "true");
      ttlInput.placeholder = t("btBans.fieldTtlPlaceholder", null, "e.g. 30m, 24h (1s-720h)");
      ttlInput.value = state.form.ttl;
      ttlInput.disabled = inputsDisabled;
      ttlInput.addEventListener("input", () => {
        state.form.ttl = ttlInput.value;
        clearFormErrorInPlace();
      });
      ttlField.appendChild(ttlInput);

      const reasonField = makeEl("label", "bt-bans-field");
      reasonField.appendChild(makeEl("span", "bt-bans-field-label", t("btBans.fieldReason", null, "Reason (optional)")));
      const reasonInput = document.createElement("input");
      reasonInput.type = "text";
      reasonInput.autocomplete = "off";
      reasonInput.setAttribute("data-bt-ban-reason", "true");
      reasonInput.placeholder = t("btBans.fieldReasonPlaceholder", null, "Max 128 UTF-8 bytes");
      reasonInput.value = state.form.reason;
      reasonInput.disabled = inputsDisabled;
      reasonInput.addEventListener("input", () => {
        state.form.reason = reasonInput.value;
        clearFormErrorInPlace();
      });
      reasonField.appendChild(reasonInput);

      const submitWrap = makeEl("div", "bt-bans-form-actions");
      const btnBan = makeEl(
        "button",
        "btn btn-primary btn-sm",
        state.mutating && state.mutatingAction === "ban"
          ? t("btBans.banning", null, "Banning...")
          : t("btBans.banBtn", null, "Ban Prefix")
      );
      btnBan.type = "submit";
      btnBan.setAttribute("data-bt-ban-submit", "true");
      btnBan.disabled = inputsDisabled;
      submitWrap.appendChild(btnBan);

      formGrid.append(prefixField, ttlField, reasonField, submitWrap);
      formCard.appendChild(formGrid);
      formCard.appendChild(
        makeEl(
          "p",
          "bt-bans-form-hint",
          t("btBans.formHint", null, "Manual bans accept a single IP, IPv4 /32, or IPv6 /64-/128. For broader CIDR ranges, configure Static Blocked IPs / CIDRs.")
        )
      );

      const formErrEl = makeEl(
        "div",
        "bt-bans-form-error" + (state.form.error ? "" : " hidden"),
        state.form.error ? renderDescriptor(state.form.error) : ""
      );
      formErrEl.setAttribute("role", "alert");
      refs.formErrorEl = formErrEl;
      formCard.appendChild(formErrEl);
      sec.appendChild(formCard);

      const toolbar = makeEl("div", "bt-bans-toolbar");
      const filterInput = document.createElement("input");
      filterInput.type = "search";
      filterInput.className = "bt-bans-filter";
      filterInput.setAttribute("data-bt-ban-filter", "true");
      filterInput.placeholder = t("btBans.filterPlaceholder", null, "Filter by prefix, reason, rule, client, peer ID, or info hash...");
      filterInput.value = state.filter;
      filterInput.addEventListener("input", () => {
        state.filter = filterInput.value;
        renderTableBody();
      });

      const countEl = makeEl("span", "bt-bans-count", "");
      refs.countEl = countEl;

      const btnClear = makeEl("button", "btn btn-danger btn-sm", t("btBans.clearAll", null, "Clear All"));
      btnClear.type = "button";
      btnClear.setAttribute("data-bt-ban-clear", "true");
      btnClear.disabled = !canMutate || data.bans.length === 0 || state.mutating;
      btnClear.addEventListener("click", () => clearAllBTBans());
      refs.clearBtn = btnClear;

      toolbar.append(filterInput, countEl, btnClear);
      sec.appendChild(toolbar);

      const tableWrap = makeEl("div", "table-wrap bt-bans-table-wrap");
      const table = makeEl("table", "bt-bans-table");
      const thead = document.createElement("thead");
      const headRow = document.createElement("tr");
      const columns = [
        t("btBans.col.prefix", null, "Prefix"),
        t("btBans.col.source", null, "Source"),
        t("btBans.col.reason", null, "Reason"),
        t("btBans.col.rule", null, "Rule"),
        t("btBans.col.client", null, "Client"),
        t("btBans.col.infoHash", null, "InfoHash"),
        t("btBans.col.uploaded", null, "Uploaded"),
        t("btBans.col.bannedAt", null, "Banned At"),
        t("btBans.col.expires", null, "Expires"),
        t("btBans.col.actions", null, "Actions"),
      ];
      for (let i = 0; i < columns.length; i++) {
        const th = makeEl("th", "", columns[i]);
        th.scope = "col";
        headRow.appendChild(th);
      }
      thead.appendChild(headRow);
      const tbody = document.createElement("tbody");
      table.append(thead, tbody);
      tableWrap.appendChild(table);

      const emptyEl = makeEl("div", "settings-empty bt-bans-empty hidden", "");
      refs.tableWrap = tableWrap;
      refs.tbody = tbody;
      refs.emptyEl = emptyEl;

      sec.append(tableWrap, emptyEl);
      renderTableBody();
      return sec;
    }

    function onActivate(force) {
      if (!getCaps().apiV1) {
        state.status = SECTION_STATUS.DISABLED;
        requestRender();
        return;
      }
      if (force || state.status === SECTION_STATUS.IDLE || state.status === SECTION_STATUS.DISABLED || state.status === SECTION_STATUS.ERROR) {
        loadBTBans(Boolean(force));
      }
    }

    function onSessionReset() {
      resetState();
    }

    function onAuthChanged() {
      resetState();
    }

    function onStateChange() {
      const apiReady = Boolean(getCaps().apiV1);
      if (!apiReady && state.status !== SECTION_STATUS.DISABLED) {
        loadSeq++;
        state.status = SECTION_STATUS.DISABLED;
        state.data = null;
        state.refreshing = false;
        state.error = null;
        if (isActive()) requestRender();
      } else if (apiReady && state.status === SECTION_STATUS.DISABLED) {
        state.status = SECTION_STATUS.IDLE;
        if (isActive()) loadBTBans(true);
      }
    }

    return Object.freeze({
      renderSection,
      onActivate,
      onSessionReset,
      onAuthChanged,
      onStateChange,
      refresh: loadBTBans,
    });
  }

  globalThis.kakeraBtBans = Object.freeze({
    create,
    validateManualBanPrefix,
    validateManualBanForm,
  });
})();
