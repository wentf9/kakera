(() => {
  "use strict";

  const API_BASE = "/kakera/api/v1";
  const MAX_BODY_BYTES = 4 * 1024 * 1024;
  const SECRET_STORAGE_KEY = "kakera_api_secret";

  class ApiError extends Error {
    constructor(status, code, message, extra) {
      super(message || ("API HTTP " + status));
      this.name = "ApiError";
      this.status = Number(status) || 0;
      this.code = code ? String(code) : "";
      this.body = extra && extra.body !== undefined ? extra.body : null;
      this.isAuth = this.status === 401;
      this.isForbidden = this.status === 403;
      this.isNotFound = this.status === 404;
      this.isNotImplemented = this.status === 501;
      this.isNetwork = Boolean(extra && extra.isNetwork);
      this.isAborted = Boolean(extra && extra.isAborted);
      this.i18nKey = extra && extra.i18nKey ? String(extra.i18nKey) : "";
      this.i18nParams = extra && extra.i18nParams ? extra.i18nParams : null;
    }
  }

  function stripUndefinedPreserveNull(value) {
    if (value === null || value === undefined) {
      return value;
    }
    if (Array.isArray(value)) {
      return value.map((item) => stripUndefinedPreserveNull(item));
    }
    if (typeof value === "object") {
      const out = {};
      const keys = Object.keys(value);
      for (let i = 0; i < keys.length; i++) {
        const key = keys[i];
        const v = value[key];
        if (v !== undefined) {
          out[key] = stripUndefinedPreserveNull(v);
        }
      }
      return out;
    }
    return value;
  }

  function normalizePath(path) {
    const raw = String(path || "").trim();
    if (!raw || !raw.startsWith("/")) {
      throw new ApiError(0, "invalid_path", "API path must be a relative root path");
    }
    if (
      raw === API_BASE ||
      raw.startsWith(API_BASE + "/") ||
      raw === "/healthz" ||
      raw.startsWith("/healthz/") ||
      raw === "/metrics" ||
      raw.startsWith("/metrics/")
    ) {
      return raw;
    }
    return API_BASE + raw;
  }

  function utf8Bytes(str) {
    if (typeof TextEncoder !== "undefined") {
      return new TextEncoder().encode(String(str)).length;
    }
    return String(str).length;
  }

  function parseJsonSafe(rawText) {
    if (!rawText) return { ok: true, value: null };
    try {
      return { ok: true, value: JSON.parse(rawText) };
    } catch (_) {
      return { ok: false, value: null };
    }
  }

  function isAuthError(err) {
    return Boolean(err && (err.isAuth || err.status === 401));
  }

  function isForbiddenError(err) {
    return Boolean(err && (err.isForbidden || err.status === 403));
  }

  function isNotFoundError(err) {
    return Boolean(err && (err.isNotFound || err.status === 404));
  }

  function isNotImplementedError(err) {
    return Boolean(err && (err.isNotImplemented || err.status === 501));
  }

  function create(opts) {
    const cfg = opts || {};
    const getSecretFn = typeof cfg.getSecret === "function" ? cfg.getSecret : () => "";
    const setSecretFn = typeof cfg.setSecret === "function" ? cfg.setSecret : () => {};
    const onUnauthorized = typeof cfg.onUnauthorized === "function" ? cfg.onUnauthorized : null;
    const translate = typeof cfg.translate === "function"
      ? cfg.translate
      : (_k, _p, fb) => (fb !== undefined ? String(fb) : "");

    function buildHeaders(extraHeaders, options) {
      const h = {};
      const optsObj = options || {};
      const accept = optsObj.accept || "application/json";
      h.Accept = accept;
      if (optsObj.jsonContentType) {
        h["Content-Type"] = "application/json";
      }
      if (!optsObj.skipAuth) {
        const sec = optsObj.secretOverride !== undefined ? String(optsObj.secretOverride || "") : String(getSecretFn() || "");
        if (sec) {
          h.Authorization = "Bearer " + sec;
        }
      }
      if (extraHeaders && typeof extraHeaders === "object") {
        const keys = Object.keys(extraHeaders);
        for (let i = 0; i < keys.length; i++) {
          const k = keys[i];
          if (extraHeaders[k] !== undefined && extraHeaders[k] !== null) {
            h[k] = String(extraHeaders[k]);
          }
        }
      }
      return h;
    }

    async function apiFetch(path, init) {
      const options = init || {};
      const url = normalizePath(path);
      const method = String(options.method || "GET").toUpperCase();
      const responseType = options.responseType || "json";

      let payloadBody;
      let hasJsonBody = false;
      if (options.body !== undefined && options.body !== null) {
        if (typeof options.body === "string") {
          payloadBody = options.body;
          hasJsonBody = responseType === "json";
        } else {
          payloadBody = JSON.stringify(stripUndefinedPreserveNull(options.body));
          hasJsonBody = true;
        }
        if (options.enforceBodyLimit && utf8Bytes(payloadBody) > MAX_BODY_BYTES) {
          throw new ApiError(413, "payload_too_large", translate("error.bodyTooLarge", {
            size: String(utf8Bytes(payloadBody)),
            max: "4 MiB",
          }, "Request payload exceeds the 4 MiB maximum limit."), {
            i18nKey: "error.bodyTooLarge",
            i18nParams: { size: String(utf8Bytes(payloadBody)), max: "4 MiB" },
          });
        }
      }

      const headers = buildHeaders(options.headers, {
        accept: responseType === "text" ? "text/plain, */*" : "application/json",
        jsonContentType: hasJsonBody,
        skipAuth: Boolean(options.skipAuth),
        secretOverride: options.secretOverride,
      });

      const fetchInit = {
        method,
        headers,
        cache: "no-store",
      };
      if (payloadBody !== undefined) {
        fetchInit.body = payloadBody;
      }
      if (options.signal) {
        fetchInit.signal = options.signal;
      }

      let resp;
      try {
        resp = await fetch(url, fetchInit);
      } catch (err) {
        const aborted = Boolean(err && (err.name === "AbortError" || (options.signal && options.signal.aborted)));
        throw new ApiError(0, aborted ? "aborted" : "network_error", err && err.message ? err.message : "Network error", {
          isNetwork: !aborted,
          isAborted: aborted,
        });
      }

      if (responseType === "text") {
        const rawText = await resp.text();
        if (!resp.ok) {
          const parsedErr = parseJsonSafe(rawText);
          const errObj = parsedErr.ok && parsedErr.value && typeof parsedErr.value === "object" ? parsedErr.value : null;
          const code = errObj && errObj.code ? String(errObj.code) : "";
          const msg = errObj && errObj.message ? String(errObj.message) : (rawText.trim() || translate("error.apiHttp", { status: resp.status }, "API HTTP " + resp.status));
          const apiErr = new ApiError(resp.status, code, msg, { body: errObj || rawText });
          if (apiErr.isAuth && !options.skipAuthCallback && onUnauthorized) {
            onUnauthorized(apiErr);
          }
          throw apiErr;
        }
        return rawText;
      }

      const rawText = await resp.text();
      const trimmed = rawText.trim();
      const parsed = parseJsonSafe(trimmed);

      if (!resp.ok) {
        const errObj = parsed.ok && parsed.value && typeof parsed.value === "object" ? parsed.value : null;
        const code = errObj && errObj.code ? String(errObj.code) : "";
        const msg = errObj && errObj.message
          ? String(errObj.message)
          : (trimmed || translate("error.apiHttp", { status: resp.status }, "API HTTP " + resp.status));
        const apiErr = new ApiError(resp.status, code, msg, { body: errObj || trimmed });
        if (apiErr.isAuth && !options.skipAuthCallback && onUnauthorized) {
          onUnauthorized(apiErr);
        }
        throw apiErr;
      }

      if (!trimmed || resp.status === 204) {
        return null;
      }
      if (!parsed.ok) {
        throw new ApiError(resp.status, "invalid_json", translate("error.invalidJson", null, "Invalid JSON response"), {
          i18nKey: "error.invalidJson",
        });
      }
      return parsed.value;
    }

    function request(method, path, body, opts) {
      return apiFetch(path, Object.assign({}, opts, { method, body }));
    }

    function get(path, opts) {
      return apiFetch(path, Object.assign({}, opts, { method: "GET" }));
    }

    function post(path, body, opts) {
      return apiFetch(path, Object.assign({}, opts, { method: "POST", body }));
    }

    function patch(path, body, opts) {
      return apiFetch(path, Object.assign({}, opts, { method: "PATCH", body }));
    }

    function put(path, body, opts) {
      return apiFetch(path, Object.assign({}, opts, { method: "PUT", body }));
    }

    function del(path, opts) {
      return apiFetch(path, Object.assign({}, opts, { method: "DELETE" }));
    }

    function getText(path, opts) {
      return apiFetch(path, Object.assign({}, opts, { method: "GET", responseType: "text" }));
    }

    async function probeHealth(opts) {
      const started = Date.now();
      try {
        await apiFetch(API_BASE + "/health", Object.assign({}, opts, {
          method: "GET",
          skipAuth: true,
          skipAuthCallback: true,
        }));
        return { ok: true, disabled: false, latencyMs: Math.max(0, Date.now() - started), error: null };
      } catch (err) {
        return {
          ok: false,
          disabled: isNotFoundError(err),
          latencyMs: Math.max(0, Date.now() - started),
          error: err,
        };
      }
    }

    function getVersion(opts) {
      return get(API_BASE + "/version", opts);
    }

    function getRelocateStatus(opts) {
      return get(API_BASE + "/relocate/status", opts);
    }

    function reconcileRelocate(body, opts) {
      const payload = body !== undefined && body !== null ? body : {};
      return post(API_BASE + "/relocate/reconcile", payload, opts);
    }

    function testRelocateRule(body, opts) {
      const payload = body !== undefined && body !== null ? body : {};
      return post(API_BASE + "/relocate/test", payload, opts);
    }

    function listRelocateHistory(query, opts) {
      let qs = "";
      if (typeof URLSearchParams === "function" && query instanceof URLSearchParams) {
        qs = query.toString();
      } else if (query && typeof query === "object") {
        const params = new URLSearchParams();
        if (query.rule_id !== undefined && query.rule_id !== null && String(query.rule_id) !== "") {
          params.set("rule_id", String(query.rule_id));
        }
        if (query.task_id !== undefined && query.task_id !== null && String(query.task_id) !== "") {
          params.set("task_id", String(query.task_id));
        }
        if (query.action !== undefined && query.action !== null && String(query.action) !== "") {
          params.set("action", String(query.action));
        }
        if (query.limit !== undefined && query.limit !== null && String(query.limit) !== "") {
          params.set("limit", String(query.limit));
        }
        if (query.offset !== undefined && query.offset !== null && String(query.offset) !== "") {
          params.set("offset", String(query.offset));
        }
        qs = params.toString();
      }
      const path = qs ? API_BASE + "/relocate/history?" + qs : API_BASE + "/relocate/history";
      return get(path, opts);
    }

    return Object.freeze({
      API_BASE,
      MAX_BODY_BYTES,
      ApiError,
      apiFetch,
      request,
      get,
      post,
      patch,
      put,
      del,
      getText,
      probeHealth,
      getVersion,
      getRelocateStatus,
      reconcileRelocate,
      testRelocateRule,
      listRelocateHistory,
      getSecret: () => String(getSecretFn() || ""),
      setSecret: (s) => setSecretFn(s),
      hasSecret: () => Boolean(getSecretFn()),
      isAuthError,
      isForbiddenError,
      isNotFoundError,
      isNotImplementedError,
    });
  }

  globalThis.kakeraApiClient = Object.freeze({
    API_BASE,
    MAX_BODY_BYTES,
    SECRET_STORAGE_KEY,
    ApiError,
    stripUndefinedPreserveNull,
    normalizePath,
    isAuthError,
    isForbiddenError,
    isNotFoundError,
    isNotImplementedError,
    create,
  });
})();
