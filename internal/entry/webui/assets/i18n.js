(() => {
  "use strict";

  const DEFAULT_MANIFEST_URL = "/locales/manifest.json";
  const DEFAULT_STORAGE_KEY = "kakera_locale";
  const DEFAULT_QUERY_PARAM = "lang";
  const LOCALE_FILE_PREFIX = "/locales/";
  const PLURAL_CATEGORIES = new Set(["zero", "one", "two", "few", "many", "other"]);
  const FORBIDDEN_KEYS = new Set(["__proto__", "constructor", "prototype"]);

  function normalizeTag(raw) {
    if (typeof raw !== "string") return "";
    const trimmed = raw.trim();
    if (!trimmed || trimmed.length > 35) return "";
    let out = "";
    let prevDash = true;
    for (let i = 0; i < trimmed.length; i++) {
      const code = trimmed.charCodeAt(i);
      if (code >= 65 && code <= 90) {
        out += String.fromCharCode(code + 32);
        prevDash = false;
      } else if ((code >= 97 && code <= 122) || (code >= 48 && code <= 57)) {
        out += trimmed[i];
        prevDash = false;
      } else if (code === 45 || code === 95) {
        if (prevDash) return "";
        out += "-";
        prevDash = true;
      } else {
        return "";
      }
    }
    return prevDash ? "" : out;
  }

  function isPluralObject(val) {
    if (!val || typeof val !== "object" || Array.isArray(val)) return false;
    const keys = Object.keys(val);
    if (keys.length === 0 || !Object.prototype.hasOwnProperty.call(val, "other")) {
      return false;
    }
    for (const k of keys) {
      if (!PLURAL_CATEGORIES.has(k) || typeof val[k] !== "string") {
        return false;
      }
    }
    return true;
  }

  function flattenCatalog(obj, prefix, out) {
    if (!obj || typeof obj !== "object" || Array.isArray(obj)) {
      return out;
    }
    for (const key of Object.keys(obj)) {
      if (FORBIDDEN_KEYS.has(key)) continue;
      const fullKey = prefix ? prefix + "." + key : key;
      const val = obj[key];
      if (typeof val === "string") {
        out.set(fullKey, val);
      } else if (isPluralObject(val)) {
        out.set(fullKey, val);
      } else if (val && typeof val === "object" && !Array.isArray(val)) {
        flattenCatalog(val, fullKey, out);
      }
    }
    return out;
  }

  function interpolate(template, params) {
    if (!params || typeof params !== "object") return String(template);
    return String(template).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) => {
      if (!Object.prototype.hasOwnProperty.call(params, name)) {
        return match;
      }
      const val = params[name];
      return val === undefined || val === null ? "" : String(val);
    });
  }

  function cloneLocaleInfo(loc) {
    if (!loc) return null;
    return {
      code: loc.code,
      name: loc.name,
      nativeName: loc.nativeName,
      dir: loc.dir,
      file: loc.file,
      aliases: Array.isArray(loc.aliases) ? loc.aliases.slice() : [],
    };
  }

  function safeStorageGet(storage, key) {
    if (!storage) return "";
    try {
      return storage.getItem(key) || "";
    } catch (_) {
      return "";
    }
  }

  function safeStorageSet(storage, key, val) {
    if (!storage) return;
    try {
      storage.setItem(key, val);
    } catch (_) {
    }
  }

  function isSafeCatalogFile(file) {
    return (
      typeof file === "string" &&
      file.startsWith(LOCALE_FILE_PREFIX) &&
      file.endsWith(".json") &&
      !file.includes("..") &&
      !file.includes("\\")
    );
  }

  function createI18n(config) {
    const cfg = config || {};
    const manifestUrl = cfg.manifestUrl || DEFAULT_MANIFEST_URL;
    const storageKey = cfg.storageKey || DEFAULT_STORAGE_KEY;
    const queryParam = cfg.queryParam || DEFAULT_QUERY_PARAM;
    const fetchImpl = cfg.fetch || (typeof fetch === "function" ? fetch.bind(globalThis) : null);
    const storage = cfg.storage !== undefined ? cfg.storage : typeof localStorage !== "undefined" ? localStorage : null;
    const doc = cfg.document !== undefined ? cfg.document : typeof document !== "undefined" ? document : null;

    let manifest = null;
    let locales = [];
    const byNormTag = new Map();
    const catalogs = new Map();
    const inFlight = new Map();
    const pluralRulesCache = new Map();
    const timeFormatterCache = new Map();
    const listeners = new Set();

    let fallbackLocale = { code: "en", name: "English", nativeName: "English", dir: "ltr", file: "/locales/en.json", aliases: [] };
    let defaultLocale = fallbackLocale;
    let currentLocale = fallbackLocale;
    let initialized = false;
    let initPromise = null;
    let switchSeq = 0;

    function registerManifest(raw) {
      if (!raw || !Array.isArray(raw.locales) || raw.locales.length === 0) {
        throw new Error("Invalid i18n manifest");
      }
      const parsedLocales = [];
      const tagMap = new Map();
      for (const item of raw.locales) {
        if (!item || typeof item.code !== "string" || !isSafeCatalogFile(item.file)) {
          continue;
        }
        const normCode = normalizeTag(item.code);
        if (!normCode || tagMap.has(normCode)) continue;
        const entry = {
          code: item.code,
          name: typeof item.name === "string" && item.name ? item.name : item.code,
          nativeName: typeof item.nativeName === "string" && item.nativeName ? item.nativeName : item.code,
          dir: item.dir === "rtl" ? "rtl" : "ltr",
          file: item.file,
          aliases: Array.isArray(item.aliases) ? item.aliases.filter((a) => typeof a === "string") : [],
        };
        const idx = parsedLocales.length;
        parsedLocales.push(entry);
        tagMap.set(normCode, idx);
        for (const alias of entry.aliases) {
          const normAlias = normalizeTag(alias);
          if (normAlias && !tagMap.has(normAlias)) {
            tagMap.set(normAlias, idx);
          }
        }
      }
      if (parsedLocales.length === 0) {
        throw new Error("i18n manifest contains no valid locales");
      }
      manifest = raw;
      locales = parsedLocales;
      byNormTag.clear();
      for (const [k, v] of tagMap.entries()) {
        byNormTag.set(k, v);
      }
      fallbackLocale = matchLocaleInternal(raw.fallbackLocale) || parsedLocales[0];
      defaultLocale = matchLocaleInternal(raw.defaultLocale) || fallbackLocale;
    }

    function matchLocaleInternal(rawTag) {
      const norm = normalizeTag(rawTag);
      if (!norm) return null;
      let candidate = norm;
      while (candidate) {
        const idx = byNormTag.get(candidate);
        if (idx !== undefined) {
          return locales[idx];
        }
        const cut = candidate.lastIndexOf("-");
        if (cut <= 0) break;
        candidate = candidate.slice(0, cut);
      }
      return null;
    }

    function readQueryLocale() {
      const search =
        cfg.locationSearch !== undefined
          ? cfg.locationSearch
          : typeof location !== "undefined" && location
            ? location.search
            : "";
      if (!search) return "";
      try {
        const params = new URLSearchParams(search);
        return params.get(queryParam) || "";
      } catch (_) {
        return "";
      }
    }

    function readNavigatorLanguages() {
      if (Array.isArray(cfg.navigatorLanguages)) {
        return cfg.navigatorLanguages;
      }
      if (typeof navigator === "undefined" || !navigator) return [];
      if (Array.isArray(navigator.languages) && navigator.languages.length > 0) {
        return navigator.languages;
      }
      return navigator.language ? [navigator.language] : [];
    }

    function readDocumentDefaultLocale() {
      if (cfg.defaultLocale) return cfg.defaultLocale;
      if (!doc || !doc.documentElement) return "";
      return doc.documentElement.getAttribute("data-default-locale") || "";
    }

    function resolveInitialLocale() {
      const queryMatch = matchLocaleInternal(readQueryLocale());
      if (queryMatch) {
        return { locale: queryMatch, fromQuery: true };
      }
      const storedMatch = matchLocaleInternal(safeStorageGet(storage, storageKey));
      if (storedMatch) {
        return { locale: storedMatch, fromQuery: false };
      }
      for (const lang of readNavigatorLanguages()) {
        const navMatch = matchLocaleInternal(lang);
        if (navMatch) {
          return { locale: navMatch, fromQuery: false };
        }
      }
      const serverDefaultMatch = matchLocaleInternal(readDocumentDefaultLocale());
      if (serverDefaultMatch) {
        return { locale: serverDefaultMatch, fromQuery: false };
      }
      return { locale: defaultLocale, fromQuery: false };
    }

    async function loadCatalog(loc) {
      if (!loc || !isSafeCatalogFile(loc.file)) {
        throw new Error("Invalid locale catalog descriptor");
      }
      if (catalogs.has(loc.code)) {
        return catalogs.get(loc.code);
      }
      if (inFlight.has(loc.code)) {
        return inFlight.get(loc.code);
      }
      if (!fetchImpl) {
        throw new Error("Fetch API unavailable");
      }
      const req = (async () => {
        const resp = await fetchImpl(loc.file, { cache: "no-cache" });
        if (!resp.ok) {
          throw new Error("Locale catalog HTTP " + resp.status);
        }
        const json = await resp.json();
        const flat = flattenCatalog(json, "", new Map());
        catalogs.set(loc.code, flat);
        return flat;
      })();
      inFlight.set(loc.code, req);
      try {
        return await req;
      } finally {
        inFlight.delete(loc.code);
      }
    }

    function selectPluralForm(entry, count) {
      let category = count === 1 ? "one" : "other";
      if (typeof Intl !== "undefined" && typeof Intl.PluralRules === "function") {
        try {
          let pr = pluralRulesCache.get(currentLocale.code);
          if (!pr) {
            pr = new Intl.PluralRules(currentLocale.code);
            pluralRulesCache.set(currentLocale.code, pr);
          }
          category = pr.select(count);
        } catch (_) {
        }
      }
      return Object.prototype.hasOwnProperty.call(entry, category) ? entry[category] : entry.other;
    }

    function lookupEntry(key) {
      if (typeof key !== "string" || !key) return undefined;
      const active = catalogs.get(currentLocale.code);
      if (active && active.has(key)) {
        return active.get(key);
      }
      const fb = catalogs.get(fallbackLocale.code);
      if (fb && fb.has(key)) {
        return fb.get(key);
      }
      return undefined;
    }

    function has(key) {
      return lookupEntry(key) !== undefined;
    }

    function t(key, params, fallback) {
      const entry = lookupEntry(key);
      if (entry === undefined) {
        const rawFallback = fallback !== undefined ? fallback : key;
        return interpolate(rawFallback, params);
      }
      if (typeof entry === "string") {
        return interpolate(entry, params);
      }
      const count = params && typeof params.count === "number" ? params.count : 0;
      const form = selectPluralForm(entry, count);
      return interpolate(form, params);
    }

    function applyDOM(root) {
      const target = root || doc;
      if (!target) return;
      if (target === doc && doc.documentElement) {
        doc.documentElement.setAttribute("lang", currentLocale.code);
        doc.documentElement.setAttribute("dir", currentLocale.dir);
      }
      if (typeof target.querySelectorAll !== "function") return;

      const textNodes = target.querySelectorAll("[data-i18n]");
      for (const node of textNodes) {
        const key = node.getAttribute("data-i18n");
        if (key && has(key)) {
          node.textContent = t(key);
        }
      }

      const attrBindings = [
        ["data-i18n-placeholder", "placeholder"],
        ["data-i18n-title", "title"],
        ["data-i18n-aria-label", "aria-label"],
      ];
      for (const [dataAttr, targetAttr] of attrBindings) {
        const nodes = target.querySelectorAll("[" + dataAttr + "]");
        for (const node of nodes) {
          const key = node.getAttribute(dataAttr);
          if (key && has(key)) {
            node.setAttribute(targetAttr, t(key));
          }
        }
      }
    }

    function notifyListeners() {
      const snapshot = cloneLocaleInfo(currentLocale);
      for (const fn of listeners) {
        try {
          fn(snapshot);
        } catch (_) {
        }
      }
    }

    function clearQueryLocaleParam() {
      if (cfg.locationSearch !== undefined) return;
      if (
        typeof history === "undefined" ||
        !history ||
        typeof history.replaceState !== "function" ||
        typeof location === "undefined" ||
        !location ||
        !location.search
      ) {
        return;
      }
      try {
        const params = new URLSearchParams(location.search);
        if (!params.has(queryParam)) return;
        params.delete(queryParam);
        const search = params.toString();
        const nextUrl = (location.pathname || "/") + (search ? "?" + search : "") + (location.hash || "");
        history.replaceState(null, "", nextUrl);
      } catch (_) {
        // history.replaceState throws in sandboxed/opaque-origin contexts.
      }
    }

    async function setLocale(tag, options) {
      const opts = options || {};
      const matched = matchLocaleInternal(tag);
      if (!matched) return false;
      const seq = ++switchSeq;
      const hadCurrentCatalog = catalogs.has(currentLocale.code);

      const jobs = [];
      if (matched.code !== fallbackLocale.code && !catalogs.has(fallbackLocale.code)) {
        jobs.push(loadCatalog(fallbackLocale).catch(() => null));
      }
      jobs.push(loadCatalog(matched));

      const results = await Promise.allSettled(jobs);
      const matchedOutcome = results[results.length - 1];
      const matchedSucceeded = Boolean(matchedOutcome && matchedOutcome.status === "fulfilled");

      if (seq !== switchSeq) return false;

      if (!matchedSucceeded) {
        if (!hadCurrentCatalog && catalogs.has(fallbackLocale.code)) {
          currentLocale = fallbackLocale;
          applyDOM(doc);
          notifyListeners();
        }
        return false;
      }

      currentLocale = matched;
      if (opts.persist !== false) {
        safeStorageSet(storage, storageKey, matched.code);
        clearQueryLocaleParam();
      }
      applyDOM(doc);
      notifyListeners();
      return true;
    }

    async function init() {
      if (initialized) {
        return currentLocale.code;
      }
      if (initPromise) {
        return initPromise;
      }
      if (!fetchImpl) {
        initialized = true;
        return currentLocale.code;
      }
      initPromise = (async () => {
        try {
          const resp = await fetchImpl(manifestUrl, { cache: "no-cache" });
          if (!resp.ok) {
            throw new Error("Manifest HTTP " + resp.status);
          }
          const rawManifest = await resp.json();
          registerManifest(rawManifest);
          const initial = resolveInitialLocale();
          initialized = true;
          await setLocale(initial.locale.code, { persist: false });
        } catch (_) {
          initialized = true;
        } finally {
          initPromise = null;
        }
        return currentLocale.code;
      })();
      return initPromise;
    }

    function formatTime(date) {
      const dt = date instanceof Date ? date : new Date(date);
      if (Number.isNaN(dt.getTime())) return "";
      if (typeof Intl !== "undefined" && typeof Intl.DateTimeFormat === "function") {
        try {
          let fmt = timeFormatterCache.get(currentLocale.code);
          if (!fmt) {
            fmt = new Intl.DateTimeFormat(currentLocale.code, {
              hour: "2-digit",
              minute: "2-digit",
              second: "2-digit",
            });
            timeFormatterCache.set(currentLocale.code, fmt);
          }
          return fmt.format(dt);
        } catch (_) {
        }
      }
      return dt.toLocaleTimeString();
    }

    function formatNumber(value, options) {
      const num = Number(value);
      if (!Number.isFinite(num)) return "0";
      if (typeof Intl !== "undefined" && typeof Intl.NumberFormat === "function") {
        try {
          return new Intl.NumberFormat(currentLocale.code, options).format(num);
        } catch (_) {
        }
      }
      return String(num);
    }

    function onChange(fn) {
      if (typeof fn !== "function") {
        return () => {};
      }
      listeners.add(fn);
      return () => {
        listeners.delete(fn);
      };
    }

    return {
      storageKey,
      init,
      setLocale,
      t,
      has,
      applyDOM,
      onChange,
      formatTime,
      formatNumber,
      matchLocale: (tag) => cloneLocaleInfo(matchLocaleInternal(tag)),
      getLocale: () => currentLocale.code,
      getLocaleInfo: () => cloneLocaleInfo(currentLocale),
      getAvailableLocales: () => locales.map(cloneLocaleInfo),
      isInitialized: () => initialized,
      hasManifest: () => manifest !== null,
    };
  }

  const defaultInstance = createI18n();
  defaultInstance.createI18n = createI18n;
  defaultInstance.normalizeTag = normalizeTag;
  globalThis.kakeraI18n = defaultInstance;
})();
