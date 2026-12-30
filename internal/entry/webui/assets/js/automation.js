(() => {
  "use strict";

  const SUBTABS = Object.freeze(["watch", "relocate", "feeds", "rules", "activity"]);
  const PAGE_LIMIT = 25;
  const MAX_HEADERS = 64;
  const MAX_REGEX_BYTES = 1024;
  const MAX_TAGS = 64;
  const MAX_TAG_BYTES = 64;
  const MAX_CATEGORY_BYTES = 128;
  const MAX_SAMPLE_ITEMS = 2000;

  const WATCH_STATUSES = Object.freeze(["enqueued", "duplicate", "partial", "error"]);
  const RSS_ITEM_STATUSES = Object.freeze([
    "enqueued",
    "duplicate",
    "episode_dup",
    "filtered",
    "seeded",
    "error",
  ]);
  const MATCH_FIELD_OPTIONS = Object.freeze(["title", "description", "category", "link"]);

  const PANEL_STATUS = Object.freeze({
    IDLE: "idle",
    LOADING: "loading",
    READY: "ready",
    DISABLED: "disabled",
    UNAUTHORIZED: "unauthorized",
    NOT_CONFIGURED: "not_configured",
    ERROR: "error",
  });

  const DURATION_UNIT_MS = Object.freeze({
    ns: 1e-6,
    us: 1e-3,
    "\u00b5s": 1e-3,
    "\u03bcs": 1e-3,
    ms: 1,
    s: 1000,
    m: 60 * 1000,
    h: 3600 * 1000,
  });

  const SIZE_MULTIPLIERS = Object.freeze({
    "": 1,
    B: 1,
    K: 1024,
    KB: 1000,
    KIB: 1024,
    M: 1024 * 1024,
    MB: 1000 * 1000,
    MIB: 1024 * 1024,
    G: 1024 * 1024 * 1024,
    GB: 1000 * 1000 * 1000,
    GIB: 1024 * 1024 * 1024,
    T: 1024 * 1024 * 1024 * 1024,
    TB: 1000 * 1000 * 1000 * 1000,
    TIB: 1024 * 1024 * 1024 * 1024,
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

  function isValidHeaderName(name) {
    if (!name) return false;
    return /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/.test(name);
  }

  function isRedactedString(str) {
    const s = String(str || "");
    if (/\[REDACTED\]/i.test(s)) return true;
    try {
      const dec = decodeURIComponent(s);
      if (/\[REDACTED\]/i.test(dec)) return true;
    } catch (_) {
    }
    return false;
  }

  function makeErr(key, params, fallback, err) {
    return {
      key: key || "",
      params: params || null,
      fallback: fallback !== undefined ? fallback : "",
      err: err || null,
    };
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

  function parseDurationMs(raw) {
    const s = String(raw === undefined || raw === null ? "" : raw).trim();
    if (!s) return { ok: true, empty: true, ms: 0, value: "" };
    if (hasASCIICtrl(s) || /\s/.test(s) || s.startsWith("-")) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errInvalidDuration"),
          null,
          "Enter a non-negative Go duration (e.g. 5m, 30m, 1h)."
        ),
      };
    }
    const body = s.startsWith("+") ? s.slice(1) : s;
    if (body === "0") {
      return { ok: true, empty: false, ms: 0, value: "0s" };
    }
    const re = /(\d+(?:\.\d+)?|\.\d+)(ns|us|\u00b5s|\u03bcs|ms|s|m|h)/g;
    let total = 0;
    let lastIdx = 0;
    let match;
    while ((match = re.exec(body)) !== null) {
      if (match.index !== lastIdx) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errInvalidDuration"),
            null,
            "Enter a non-negative Go duration (e.g. 5m, 30m, 1h)."
          ),
        };
      }
      lastIdx = re.lastIndex;
      const num = Number(match[1]);
      const mult = DURATION_UNIT_MS[match[2]];
      if (!Number.isFinite(num) || !mult) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errInvalidDuration"),
            null,
            "Enter a non-negative Go duration (e.g. 5m, 30m, 1h)."
          ),
        };
      }
      total += num * mult;
    }
    if (lastIdx !== body.length || !Number.isFinite(total) || total < 0) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errInvalidDuration"),
          null,
          "Enter a non-negative Go duration (e.g. 5m, 30m, 1h)."
        ),
      };
    }
    return { ok: true, empty: false, ms: total, value: s };
  }

  function parseByteSize(raw) {
    const s = String(raw === undefined || raw === null ? "" : raw).trim();
    if (!s) return { ok: true, bytes: 0 };
    const m = /^(\d+(?:\.\d+)?)\s*([a-zA-Z]*)$/.exec(s);
    if (!m) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errInvalidSize"),
          null,
          "Enter a non-negative size (e.g. 500M, 2G, or bytes)."
        ),
      };
    }
    const num = Number(m[1]);
    const unit = m[2].toUpperCase();
    if (!Number.isFinite(num) || num < 0 || !Object.prototype.hasOwnProperty.call(SIZE_MULTIPLIERS, unit)) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errInvalidSize"),
          null,
          "Enter a non-negative size (e.g. 500M, 2G, or bytes)."
        ),
      };
    }
    const bytes = Math.round(num * SIZE_MULTIPLIERS[unit]);
    if (!Number.isSafeInteger(bytes) || bytes < 0) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errInvalidSize"),
          null,
          "Enter a non-negative size (e.g. 500M, 2G, or bytes)."
        ),
      };
    }
    return { ok: true, bytes };
  }

  function formatEditableSize(bytes) {
    const n = Number(bytes);
    if (!Number.isFinite(n) || n <= 0) return "";
    const gib = 1024 * 1024 * 1024;
    const mib = 1024 * 1024;
    const kib = 1024;
    if (n % gib === 0) return String(n / gib) + "G";
    if (n % mib === 0) return String(n / mib) + "M";
    if (n % kib === 0) return String(n / kib) + "K";
    return String(n);
  }

  function parseHeadersText(raw) {
    const text = String(raw === undefined || raw === null ? "" : raw);
    const lines = text.split(/\r?\n/);
    const out = {};
    let count = 0;
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i].trim();
      if (!line) continue;
      const sep = line.indexOf(":");
      if (sep <= 0) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errInvalidHeaderLine"),
            { line: i + 1 },
            "Line {line}: use 'Header-Name: value' format."
          ),
        };
      }
      const name = line.slice(0, sep).trim();
      const val = line.slice(sep + 1).trim();
      if (!isValidHeaderName(name)) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errInvalidHeaderName"),
            { line: i + 1 },
            "Line {line}: invalid HTTP header name."
          ),
        };
      }
      if (hasASCIICtrl(val)) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errControlChars"),
            null,
            "Value must not contain control characters."
          ),
        };
      }
      if (!Object.prototype.hasOwnProperty.call(out, name)) {
        count++;
        if (count > MAX_HEADERS) {
          return {
            ok: false,
            error: makeErr(
              i18nKey("automation.errTooManyHeaders"),
              { max: MAX_HEADERS },
              "Maximum of {max} custom headers exceeded."
            ),
          };
        }
      }
      out[name] = val;
    }
    return { ok: true, headers: out, count };
  }

  function validateCategoryOptional(raw, kakera) {
    const s = String(raw === undefined || raw === null ? "" : raw).trim();
    if (!s) return { ok: true, value: "" };
    if (kakera && kakera.taxonomy && typeof kakera.taxonomy.validateCategoryName === "function") {
      const res = kakera.taxonomy.validateCategoryName(s);
      if (!res.ok) {
        return {
          ok: false,
          error: makeErr(res.errorKey || i18nKey("automation.errInvalidCategory"), res.errorParams || null, res.fallback || "Invalid category name."),
        };
      }
      return { ok: true, value: res.value };
    }
    if (utf8ByteLength(s) > MAX_CATEGORY_BYTES || hasASCIICtrl(s) || s.includes("\\") || s.startsWith("/") || s.endsWith("/")) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errInvalidCategory"), null, "Invalid category name."),
      };
    }
    const segs = s.split("/");
    for (const seg of segs) {
      if (!seg || seg === "." || seg === "..") {
        return {
          ok: false,
          error: makeErr(i18nKey("automation.errInvalidCategory"), null, "Invalid category name."),
        };
      }
    }
    return { ok: true, value: s };
  }

  function parseTagsField(raw, kakera) {
    const text = String(raw === undefined || raw === null ? "" : raw);
    if (kakera && kakera.taxonomy && typeof kakera.taxonomy.parseTagInput === "function") {
      const res = kakera.taxonomy.parseTagInput(text, []);
      if (!res.ok) {
        return {
          ok: false,
          error: makeErr(res.errorKey || i18nKey("automation.errInvalidTag"), res.errorParams || null, res.fallback || "Invalid tag."),
        };
      }
      return { ok: true, tags: res.tags };
    }
    const seen = new Set();
    const tags = [];
    for (const part of text.split(",")) {
      const item = part.trim();
      if (!item) continue;
      if (utf8ByteLength(item) > MAX_TAG_BYTES || hasASCIICtrl(item)) {
        return {
          ok: false,
          error: makeErr(i18nKey("automation.errInvalidTag"), null, "Invalid tag name."),
        };
      }
      if (!seen.has(item)) {
        seen.add(item);
        tags.push(item);
      }
    }
    if (tags.length > MAX_TAGS) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errTooManyTags"), { max: MAX_TAGS }, "Maximum of {max} tags exceeded."),
      };
    }
    tags.sort();
    return { ok: true, tags };
  }

  function validateFeedUrl(raw) {
    const s = String(raw === undefined || raw === null ? "" : raw).trim();
    if (!s || hasASCIICtrl(s)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errFeedUrlRequired"), null, "Enter a valid http:// or https:// RSS feed URL."),
      };
    }
    if (isRedactedString(s)) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errRedactedUrlNotAllowed"),
          null,
          "Replace the redacted URL placeholder with the full feed URL before saving."
        ),
      };
    }
    let parsed;
    try {
      parsed = new URL(s);
    } catch (_) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errFeedUrlRequired"), null, "Enter a valid http:// or https:// RSS feed URL."),
      };
    }
    const proto = String(parsed.protocol || "").toLowerCase();
    if ((proto !== "http:" && proto !== "https:") || !parsed.hostname) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errFeedUrlRequired"), null, "Enter a valid http:// or https:// RSS feed URL."),
      };
    }
    return { ok: true, value: s };
  }

  function arraysEqual(a, b) {
    const la = Array.isArray(a) ? a : [];
    const lb = Array.isArray(b) ? b : [];
    if (la.length !== lb.length) return false;
    for (let i = 0; i < la.length; i++) {
      if (String(la[i]) !== String(lb[i])) return false;
    }
    return true;
  }

  function sortedStringsEqual(a, b) {
    const la = Array.isArray(a) ? a.map(String).sort() : [];
    const lb = Array.isArray(b) ? b.map(String).sort() : [];
    return arraysEqual(la, lb);
  }

  function validateFeedForm(form, kakera) {
    const isEdit = form.mode === "edit";
    const name = String(form.name || "").trim();
    if (!name || hasASCIICtrl(name)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errNameRequired"), null, "Name is required and must not contain control characters."),
      };
    }

    const urlRaw = String(form.url || "").trim();
    const orig = form.original || null;
    const urlChanged = !isEdit || !orig || urlRaw !== String(orig.url || "").trim();
    if (!isEdit || urlChanged) {
      const urlCheck = validateFeedUrl(urlRaw);
      if (!urlCheck.ok) return urlCheck;
    }

    const durCheck = parseDurationMs(form.pollInterval);
    if (!durCheck.ok) return durCheck;

    const ua = String(form.userAgent || "").trim();
    if (hasASCIICtrl(ua)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errControlChars"), null, "Value must not contain control characters."),
      };
    }

    const cookieVal = String(form.cookie || "");
    if (cookieVal && hasASCIICtrl(cookieVal)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errControlChars"), null, "Value must not contain control characters."),
      };
    }
    if (isEdit && form.clearCookie && cookieVal.trim() !== "") {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errCookieClearConflict"),
          null,
          "Cannot set a new cookie and clear the saved cookie at the same time."
        ),
      };
    }

    const hdrText = String(form.headersText || "");
    const hdrCheck = parseHeadersText(hdrText);
    if (!hdrCheck.ok) return hdrCheck;
    if (isEdit && form.clearHeaders && hdrCheck.count > 0) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errHeadersClearConflict"),
          null,
          "Cannot set new custom headers and clear saved headers at the same time."
        ),
      };
    }

    const catCheck = validateCategoryOptional(form.defaultCategory, kakera);
    if (!catCheck.ok) return catCheck;

    const tagsCheck = parseTagsField(form.defaultTagsText, kakera);
    if (!tagsCheck.ok) return tagsCheck;

    if (!isEdit) {
      const payload = {
        name,
        url: urlRaw,
        enabled: Boolean(form.enabled),
        backfill: Boolean(form.backfill),
      };
      if (!durCheck.empty) payload.poll_interval = durCheck.value;
      if (cookieVal.trim() !== "") payload.cookie = cookieVal;
      if (hdrCheck.count > 0) payload.headers = hdrCheck.headers;
      if (ua) payload.user_agent = ua;
      if (catCheck.value) payload.default_category = catCheck.value;
      if (tagsCheck.tags.length > 0) payload.default_tags = tagsCheck.tags;
      return { ok: true, payload };
    }

    const patch = {};
    if (!orig || name !== String(orig.name || "")) patch.name = name;
    if (urlChanged) patch.url = urlRaw;
    if (!orig || Boolean(form.enabled) !== Boolean(orig.enabled)) patch.enabled = Boolean(form.enabled);
    const origInterval = String((orig && orig.poll_interval) || "").trim();
    const nextInterval = durCheck.empty ? "" : durCheck.value;
    if (nextInterval !== origInterval) {
      patch.poll_interval = nextInterval || "0s";
    }
    if (form.clearCookie) {
      patch.clear_cookie = true;
    } else if (cookieVal.trim() !== "") {
      patch.cookie = cookieVal;
    }
    if (form.clearHeaders) {
      patch.clear_headers = true;
    } else if (hdrCheck.count > 0) {
      patch.headers = hdrCheck.headers;
    }
    if (!orig || ua !== String(orig.user_agent || "")) patch.user_agent = ua;
    if (!orig || Boolean(form.backfill) !== Boolean(orig.backfill)) patch.backfill = Boolean(form.backfill);
    if (!orig || catCheck.value !== String(orig.default_category || "")) patch.default_category = catCheck.value;
    const origTags = orig && Array.isArray(orig.default_tags) ? orig.default_tags.slice().sort() : [];
    if (!arraysEqual(tagsCheck.tags, origTags)) patch.default_tags = tagsCheck.tags;

    if (Object.keys(patch).length === 0) {
      return {
        ok: false,
        noChanges: true,
        error: makeErr(i18nKey("automation.errNoChanges"), null, "No changes to save."),
      };
    }
    return { ok: true, payload: patch };
  }

  function validateRuleForm(form, opts, kakera) {
    const requireName = !opts || opts.requireName !== false;
    const isEdit = form.mode === "edit" && requireName;
    const name = String(form.name || "").trim();
    if (requireName && (!name || hasASCIICtrl(name))) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errNameRequired"), null, "Name is required and must not contain control characters."),
      };
    }
    if (!requireName && name && hasASCIICtrl(name)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errControlChars"), null, "Value must not contain control characters."),
      };
    }

    const prioRaw = String(form.priority === undefined || form.priority === null ? "100" : form.priority).trim();
    const prio = prioRaw === "" ? 100 : Number(prioRaw);
    if (!Number.isInteger(prio)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errInvalidPriority"), null, "Priority must be an integer."),
      };
    }

    const inc = String(form.includeRegex || "");
    const exc = String(form.excludeRegex || "");
    if (hasNulByte(inc) || utf8ByteLength(inc) > MAX_REGEX_BYTES) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errRegexTooLong"),
          { max: MAX_REGEX_BYTES },
          "Regex must not contain NUL bytes and must be <= {max} bytes."
        ),
      };
    }
    if (hasNulByte(exc) || utf8ByteLength(exc) > MAX_REGEX_BYTES) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errRegexTooLong"),
          { max: MAX_REGEX_BYTES },
          "Regex must not contain NUL bytes and must be <= {max} bytes."
        ),
      };
    }

    const minCheck = parseByteSize(form.minSizeText);
    if (!minCheck.ok) return minCheck;
    const maxCheck = parseByteSize(form.maxSizeText);
    if (!maxCheck.ok) return maxCheck;
    if (maxCheck.bytes > 0 && minCheck.bytes > maxCheck.bytes) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errSizeBounds"),
          null,
          "Minimum size must not exceed maximum size."
        ),
      };
    }

    const epFilter = String(form.episodeFilter || "").trim();
    if (hasNulByte(epFilter) || hasASCIICtrl(epFilter)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errControlChars"), null, "Value must not contain control characters."),
      };
    }

    const catCheck = validateCategoryOptional(form.category, kakera);
    if (!catCheck.ok) return catCheck;

    const tagsCheck = parseTagsField(form.tagsText, kakera);
    if (!tagsCheck.ok) return tagsCheck;

    const saveDir = String(form.saveDir || "").trim();
    if (hasASCIICtrl(saveDir)) {
      return {
        ok: false,
        error: makeErr(i18nKey("automation.errControlChars"), null, "Value must not contain control characters."),
      };
    }

    const maxPollRaw = String(form.maxDownloadsPerPoll === undefined || form.maxDownloadsPerPoll === null ? "0" : form.maxDownloadsPerPoll).trim();
    const maxPerPoll = maxPollRaw === "" ? 0 : Number(maxPollRaw);
    if (!Number.isInteger(maxPerPoll) || maxPerPoll < 0) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errInvalidMaxPerPoll"),
          null,
          "Max downloads per poll must be a non-negative integer (0 = unlimited)."
        ),
      };
    }

    const feedIds = Array.isArray(form.feedIds) ? form.feedIds.map(String).filter(Boolean) : [];
    const matchFields = Array.isArray(form.matchFields) && form.matchFields.length > 0
      ? form.matchFields.map(String).filter(Boolean)
      : ["title"];

    const fullPayload = {
      enabled: Boolean(form.enabled),
      priority: prio,
      feed_ids: feedIds,
      include_regex: inc,
      exclude_regex: exc,
      case_sensitive: Boolean(form.caseSensitive),
      match_fields: matchFields,
      min_size_bytes: minCheck.bytes,
      max_size_bytes: maxCheck.bytes,
      episode_filter: epFilter,
      smart_episode: Boolean(form.smartEpisode),
      category: catCheck.value,
      auto_create_category: Boolean(form.autoCreateCategory),
      tags: tagsCheck.tags,
      save_dir: saveDir,
      paused: Boolean(form.paused),
      stop_on_match: Boolean(form.stopOnMatch),
      max_downloads_per_poll: maxPerPoll,
    };
    if (name) {
      fullPayload.name = name;
    }

    if (!isEdit) {
      return { ok: true, payload: fullPayload };
    }

    const orig = form.original || null;
    if (!orig) {
      return { ok: true, payload: fullPayload };
    }

    const patch = {};
    if (name !== String(orig.name || "")) patch.name = name;
    if (Boolean(form.enabled) !== Boolean(orig.enabled)) patch.enabled = Boolean(form.enabled);
    if (prio !== Number(orig.priority ?? 100)) patch.priority = prio;
    if (!sortedStringsEqual(feedIds, orig.feed_ids || [])) patch.feed_ids = feedIds;
    if (inc !== String(orig.include_regex || "")) patch.include_regex = inc;
    if (exc !== String(orig.exclude_regex || "")) patch.exclude_regex = exc;
    if (Boolean(form.caseSensitive) !== Boolean(orig.case_sensitive)) patch.case_sensitive = Boolean(form.caseSensitive);
    if (!sortedStringsEqual(matchFields, orig.match_fields && orig.match_fields.length ? orig.match_fields : ["title"])) {
      patch.match_fields = matchFields;
    }
    if (minCheck.bytes !== Number(orig.min_size_bytes || 0)) patch.min_size_bytes = minCheck.bytes;
    if (maxCheck.bytes !== Number(orig.max_size_bytes || 0)) patch.max_size_bytes = maxCheck.bytes;
    if (epFilter !== String(orig.episode_filter || "")) patch.episode_filter = epFilter;
    if (Boolean(form.smartEpisode) !== Boolean(orig.smart_episode)) patch.smart_episode = Boolean(form.smartEpisode);
    if (catCheck.value !== String(orig.category || "")) patch.category = catCheck.value;
    if (Boolean(form.autoCreateCategory) !== Boolean(orig.auto_create_category)) {
      patch.auto_create_category = Boolean(form.autoCreateCategory);
    }
    const origTags = Array.isArray(orig.tags) ? orig.tags.slice().sort() : [];
    if (!arraysEqual(tagsCheck.tags, origTags)) patch.tags = tagsCheck.tags;
    if (saveDir !== String(orig.save_dir || "")) patch.save_dir = saveDir;
    if (Boolean(form.paused) !== Boolean(orig.paused)) patch.paused = Boolean(form.paused);
    if (Boolean(form.stopOnMatch) !== Boolean(orig.stop_on_match)) patch.stop_on_match = Boolean(form.stopOnMatch);
    if (maxPerPoll !== Number(orig.max_downloads_per_poll || 0)) patch.max_downloads_per_poll = maxPerPoll;

    if (Object.keys(patch).length === 0) {
      return {
        ok: false,
        noChanges: true,
        error: makeErr(i18nKey("automation.errNoChanges"), null, "No changes to save."),
      };
    }
    return { ok: true, payload: patch };
  }

  function parseSampleItemsText(raw) {
    const lines = String(raw === undefined || raw === null ? "" : raw).split(/\r?\n/);
    const items = [];
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i].trim();
      if (!line) continue;
      if (hasNulByte(line)) {
        return {
          ok: false,
          error: makeErr(i18nKey("automation.errControlChars"), null, "Value must not contain control characters."),
        };
      }
      let title = line;
      let sizeBytes = 0;
      const pipeIdx = line.lastIndexOf("|");
      if (pipeIdx > 0) {
        const right = line.slice(pipeIdx + 1).trim();
        const szCheck = parseByteSize(right);
        if (szCheck.ok && right !== "") {
          title = line.slice(0, pipeIdx).trim();
          sizeBytes = szCheck.bytes;
        }
      }
      if (!title) continue;
      items.push({ title, size_bytes: sizeBytes });
      if (items.length > MAX_SAMPLE_ITEMS) {
        return {
          ok: false,
          error: makeErr(
            i18nKey("automation.errTooManySamples"),
            { max: MAX_SAMPLE_ITEMS },
            "Maximum of {max} sample items exceeded."
          ),
        };
      }
    }
    if (items.length === 0) {
      return {
        ok: false,
        error: makeErr(
          i18nKey("automation.errSamplesRequired"),
          null,
          "Enter at least one sample item title (one per line)."
        ),
      };
    }
    return { ok: true, items };
  }

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function create(host) {
    const kakera = host && host.kakera ? host.kakera : globalThis.kakera;
    if (!kakera) {
      throw new Error("kakeraAutomation.create requires host.kakera");
    }

    function t(key, params, fallback) {
      if (kakera && typeof kakera.t === "function") {
        return kakera.t(key, params, fallback);
      }
      if (fallback === undefined) return key;
      if (!params) return String(fallback);
      return String(fallback).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (m, name) =>
        Object.prototype.hasOwnProperty.call(params, name) ? String(params[name]) : m
      );
    }

    function showToast(key, params, kind, fallback) {
      if (kakera && typeof kakera.showToast === "function") {
        kakera.showToast(key, params, kind, fallback);
      }
    }

    function formatErrorDetail(err) {
      if (kakera && typeof kakera.formatErrorDetail === "function") {
        return kakera.formatErrorDetail(err);
      }
      return err && err.message ? String(err.message) : t("automation.unknownError", null, "Unknown error");
    }

    function renderErr(desc) {
      if (!desc) return "";
      if (typeof desc === "string") return desc;
      if (kakera && typeof kakera.renderMessage === "function") {
        return kakera.renderMessage(desc);
      }
      const params = desc.params ? Object.assign({}, desc.params) : {};
      if (desc.err) params.message = formatErrorDetail(desc.err);
      if (desc.key) return t(desc.key, params, desc.fallback !== undefined ? desc.fallback : desc.key);
      if (desc.err) return formatErrorDetail(desc.err);
      return desc.fallback !== undefined ? String(desc.fallback) : "";
    }

    function formatBytes(n) {
      if (kakera && typeof kakera.formatBytes === "function") {
        return kakera.formatBytes(n);
      }
      return String(n || 0) + " B";
    }

    function formatTimestamp(ts) {
      if (!ts) return "--";
      if (kakera && typeof kakera.formatTimestamp === "function") {
        return kakera.formatTimestamp(ts);
      }
      return String(ts);
    }

    function getCaps() {
      return (kakera && kakera.state && kakera.state.capabilities) || {};
    }

    function requestRender() {
      if (host && typeof host.requestRender === "function") {
        host.requestRender();
      }
    }

    function makeDefaultFeedForm() {
      return {
        open: false,
        mode: "create",
        editId: "",
        original: null,
        name: "",
        url: "",
        pollInterval: "",
        cookie: "",
        clearCookie: false,
        headersText: "",
        clearHeaders: false,
        userAgent: "",
        defaultCategory: "",
        defaultTagsText: "",
        backfill: false,
        enabled: true,
        error: null,
      };
    }

    function makeDefaultRuleForm() {
      return {
        open: false,
        mode: "create",
        editId: "",
        original: null,
        name: "",
        enabled: true,
        priority: "100",
        feedIds: [],
        includeRegex: "",
        excludeRegex: "",
        caseSensitive: false,
        matchFields: ["title"],
        minSizeText: "",
        maxSizeText: "",
        episodeFilter: "",
        smartEpisode: false,
        category: "",
        autoCreateCategory: false,
        tagsText: "",
        saveDir: "",
        paused: false,
        stopOnMatch: true,
        maxDownloadsPerPoll: "0",
        error: null,
      };
    }

    function makeDefaultDryRun() {
      return {
        open: false,
        ruleSource: "saved",
        ruleId: "",
        inputSource: "samples",
        feedId: "",
        samplesText: "",
        draftInclude: "",
        draftExclude: "",
        draftEpisodeFilter: "",
        draftSmartEpisode: false,
        draftCaseSensitive: false,
        draftMinSize: "",
        draftMaxSize: "",
        loading: false,
        error: null,
        result: null,
      };
    }

    const st = {
      activeTab: "watch",
      lastApiV1: Boolean(getCaps().apiV1),
      categories: [],
      categoriesLoaded: false,

      watch: {
        status: PANEL_STATUS.IDLE,
        data: null,
        refreshing: false,
        error: null,
        scanning: false,
        scanningId: "",
        histStatus: PANEL_STATUS.IDLE,
        histLoaded: false,
        histRefreshing: false,
        histError: null,
        histWatchId: "",
        histFilterStatus: "",
        histOffset: 0,
        histTotal: 0,
        histItems: [],
      },

      feeds: {
        status: PANEL_STATUS.IDLE,
        loaded: false,
        refreshing: false,
        items: [],
        error: null,
        mutating: false,
        refreshingId: "",
        refreshingAll: false,
        form: makeDefaultFeedForm(),
      },

      rules: {
        status: PANEL_STATUS.IDLE,
        loaded: false,
        refreshing: false,
        items: [],
        error: null,
        mutating: false,
        form: makeDefaultRuleForm(),
        dryRun: makeDefaultDryRun(),
      },

      activity: {
        status: PANEL_STATUS.IDLE,
        loaded: false,
        refreshing: false,
        error: null,
        feedId: "",
        ruleId: "",
        filterStatus: "",
        query: "",
        offset: 0,
        total: 0,
        items: [],
      },
    };

    let sessionGen = 0;
    let watchSeq = 0;
    let watchHistSeq = 0;
    let feedsSeq = 0;
    let rulesSeq = 0;
    let activitySeq = 0;
    let dryRunSeq = 0;
    let catSeq = 0;

    function getCategoryOptions(currentVal) {
      const names = [];
      const seen = new Set();
      if (kakera.taxonomy && typeof kakera.taxonomy.getCategories === "function") {
        for (const cat of kakera.taxonomy.getCategories()) {
          if (cat && cat.name && !seen.has(cat.name)) {
            seen.add(cat.name);
            names.push(String(cat.name));
          }
        }
      }
      for (const cat of st.categories) {
        if (cat && cat.name && !seen.has(cat.name)) {
          seen.add(cat.name);
          names.push(String(cat.name));
        }
      }
      names.sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
      if (currentVal && !seen.has(currentVal)) {
        names.unshift(String(currentVal));
      }
      return names;
    }

    async function ensureCategoriesLoaded() {
      const caps = getCaps();
      if (!caps.apiV1) return;
      if (kakera.taxonomy && typeof kakera.taxonomy.getCategories === "function") {
        const existing = kakera.taxonomy.getCategories();
        if (existing.length > 0) {
          st.categories = existing.slice();
          st.categoriesLoaded = true;
          return;
        }
      }
      if (st.categoriesLoaded) return;
      const seq = ++catSeq;
      try {
        if (kakera.taxonomy && typeof kakera.taxonomy.refresh === "function" && kakera.taxonomy.hasCategories()) {
          const res = await kakera.taxonomy.refresh();
          if (seq !== catSeq) return;
          st.categories = res && Array.isArray(res.categories) ? res.categories.slice() : [];
          st.categoriesLoaded = true;
          requestRender();
          return;
        }
        const resp = await kakera.apiFetch("/kakera/api/v1/categories", { cache: "no-cache" });
        if (seq !== catSeq) return;
        st.categories = resp && Array.isArray(resp.items) ? resp.items.slice() : [];
        st.categoriesLoaded = true;
        requestRender();
      } catch (_) {
        if (seq === catSeq) {
          st.categoriesLoaded = true;
        }
      }
    }

    if (kakera.taxonomy && typeof kakera.taxonomy.subscribe === "function") {
      kakera.taxonomy.subscribe((detail) => {
        if (detail && Array.isArray(detail.categories)) {
          st.categories = detail.categories.slice();
          st.categoriesLoaded = true;
          if (host && typeof host.isActive === "function" && host.isActive()) {
            if ((st.activeTab === "feeds" && st.feeds.form.open) || (st.activeTab === "rules" && st.rules.form.open)) {
              requestRender();
            }
          }
        }
      });
    }

    function resetAllData() {
      sessionGen++;
      watchSeq++;
      watchHistSeq++;
      feedsSeq++;
      rulesSeq++;
      activitySeq++;
      dryRunSeq++;
      catSeq++;

      st.categories = [];
      st.categoriesLoaded = false;

      st.watch.status = PANEL_STATUS.IDLE;
      st.watch.data = null;
      st.watch.refreshing = false;
      st.watch.error = null;
      st.watch.scanning = false;
      st.watch.scanningId = "";
      st.watch.histStatus = PANEL_STATUS.IDLE;
      st.watch.histLoaded = false;
      st.watch.histRefreshing = false;
      st.watch.histError = null;
      st.watch.histOffset = 0;
      st.watch.histTotal = 0;
      st.watch.histItems = [];

      st.feeds.status = PANEL_STATUS.IDLE;
      st.feeds.loaded = false;
      st.feeds.refreshing = false;
      st.feeds.items = [];
      st.feeds.error = null;
      st.feeds.mutating = false;
      st.feeds.refreshingId = "";
      st.feeds.refreshingAll = false;
      st.feeds.form = makeDefaultFeedForm();

      st.rules.status = PANEL_STATUS.IDLE;
      st.rules.loaded = false;
      st.rules.refreshing = false;
      st.rules.items = [];
      st.rules.error = null;
      st.rules.mutating = false;
      st.rules.form = makeDefaultRuleForm();
      st.rules.dryRun = makeDefaultDryRun();

      st.activity.status = PANEL_STATUS.IDLE;
      st.activity.loaded = false;
      st.activity.refreshing = false;
      st.activity.error = null;
      st.activity.offset = 0;
      st.activity.total = 0;
      st.activity.items = [];

      if (relocateCtrl) {
        relocateCtrl.reset();
      }
    }

    // ---- Watch API loaders & actions ----

    async function loadWatchStatus(force) {
      if (!getCaps().apiV1) {
        st.watch.status = PANEL_STATUS.DISABLED;
        st.watch.refreshing = false;
        requestRender();
        return;
      }
      if (!force && (st.watch.status === PANEL_STATUS.LOADING || st.watch.refreshing)) return;
      const seq = ++watchSeq;
      const hasData = st.watch.data !== null;
      st.watch.refreshing = true;
      if (!hasData) {
        st.watch.status = PANEL_STATUS.LOADING;
      }
      st.watch.error = null;
      requestRender();
      try {
        const data = await kakera.apiFetch("/kakera/api/v1/watch/status", { cache: "no-cache" });
        if (seq !== watchSeq) return;
        st.watch.data = data && typeof data === "object" ? data : { dirs: [] };
        if (!Array.isArray(st.watch.data.dirs)) st.watch.data.dirs = [];
        st.watch.status = PANEL_STATUS.READY;
        st.watch.error = null;
      } catch (err) {
        if (seq !== watchSeq) return;
        st.watch.status = classifyApiError(err);
        if (st.watch.status === PANEL_STATUS.UNAUTHORIZED || st.watch.status === PANEL_STATUS.NOT_CONFIGURED || st.watch.status === PANEL_STATUS.DISABLED) {
          st.watch.data = null;
        }
        if (st.watch.status === PANEL_STATUS.ERROR) {
          st.watch.error = makeErr(i18nKey("automation.watchLoadFailed"), null, "Failed to load watch status: {message}", err);
        }
      } finally {
        if (seq === watchSeq) {
          st.watch.refreshing = false;
          requestRender();
        }
      }
    }

    async function loadWatchHistory(force) {
      if (!getCaps().apiV1) {
        st.watch.histStatus = PANEL_STATUS.DISABLED;
        st.watch.histLoaded = false;
        st.watch.histRefreshing = false;
        requestRender();
        return;
      }
      if (!force && (st.watch.histStatus === PANEL_STATUS.LOADING || st.watch.histRefreshing)) return;
      const seq = ++watchHistSeq;
      st.watch.histRefreshing = true;
      if (!st.watch.histLoaded) {
        st.watch.histStatus = PANEL_STATUS.LOADING;
      }
      st.watch.histError = null;
      requestRender();

      const params = new URLSearchParams();
      if (st.watch.histWatchId) params.set("watch_id", st.watch.histWatchId);
      if (st.watch.histFilterStatus) params.set("status", st.watch.histFilterStatus);
      params.set("limit", String(PAGE_LIMIT));
      params.set("offset", String(st.watch.histOffset));

      try {
        const page = await kakera.apiFetch("/kakera/api/v1/watch/history?" + params.toString(), { cache: "no-cache" });
        if (seq !== watchHistSeq) return;
        st.watch.histTotal = Number((page && page.total) || 0);
        st.watch.histItems = page && Array.isArray(page.items) ? page.items : [];
        st.watch.histLoaded = true;
        st.watch.histStatus = PANEL_STATUS.READY;
        st.watch.histError = null;
      } catch (err) {
        if (seq !== watchHistSeq) return;
        st.watch.histStatus = classifyApiError(err);
        if (st.watch.histStatus === PANEL_STATUS.UNAUTHORIZED || st.watch.histStatus === PANEL_STATUS.NOT_CONFIGURED || st.watch.histStatus === PANEL_STATUS.DISABLED) {
          st.watch.histLoaded = false;
        }
        if (st.watch.histStatus === PANEL_STATUS.ERROR) {
          st.watch.histError = makeErr(i18nKey("automation.watchHistLoadFailed"), null, "Failed to load watch history: {message}", err);
        }
      } finally {
        if (seq === watchHistSeq) {
          st.watch.histRefreshing = false;
          requestRender();
        }
      }
    }

    async function triggerWatchScan(watchId) {
      if (st.watch.scanning) return;
      const gen = sessionGen;
      st.watch.scanning = true;
      st.watch.scanningId = watchId || "";
      requestRender();
      try {
        const body = watchId ? { watch_id: watchId } : {};
        const res = await kakera.apiFetch("/kakera/api/v1/watch/scan", {
          method: "POST",
          body,
        });
        if (gen !== sessionGen) return;
        const enq = Number((res && res.tasks_enqueued) || 0);
        const seen = Number((res && res.files_seen) || 0);
        const errs = Number((res && res.files_error) || 0);
        showToast(
          "automation.watchScanDone",
          { seen, enqueued: enq, errors: errs },
          errs > 0 ? "warn" : "ok",
          "Scan complete: {seen} seen, {enqueued} tasks enqueued, {errors} errors."
        );
        await Promise.all([loadWatchStatus(true), loadWatchHistory(true)]);
      } catch (err) {
        if (gen !== sessionGen) return;
        const cls = classifyApiError(err);
        if (cls === PANEL_STATUS.UNAUTHORIZED || cls === PANEL_STATUS.NOT_CONFIGURED) {
          st.watch.status = cls;
        } else {
          showToast(
            "automation.watchScanFailed",
            { message: formatErrorDetail(err) },
            "error",
            "Watch scan failed: {message}"
          );
        }
      } finally {
        if (gen === sessionGen) {
          st.watch.scanning = false;
          st.watch.scanningId = "";
          requestRender();
        }
      }
    }

    // ---- RSS Feeds API loaders & actions ----

    async function loadFeeds(force) {
      if (!getCaps().apiV1) {
        st.feeds.status = PANEL_STATUS.DISABLED;
        st.feeds.loaded = false;
        st.feeds.refreshing = false;
        requestRender();
        return;
      }
      if (!force && (st.feeds.status === PANEL_STATUS.LOADING || st.feeds.refreshing)) return;
      const seq = ++feedsSeq;
      st.feeds.refreshing = true;
      if (!st.feeds.loaded) {
        st.feeds.status = PANEL_STATUS.LOADING;
      }
      st.feeds.error = null;
      requestRender();
      try {
        const resp = await kakera.apiFetch("/kakera/api/v1/rss/feeds", { cache: "no-cache" });
        if (seq !== feedsSeq) return;
        st.feeds.items = resp && Array.isArray(resp.items) ? resp.items : [];
        st.feeds.loaded = true;
        st.feeds.status = PANEL_STATUS.READY;
        st.feeds.error = null;
      } catch (err) {
        if (seq !== feedsSeq) return;
        st.feeds.status = classifyApiError(err);
        if (st.feeds.status === PANEL_STATUS.UNAUTHORIZED || st.feeds.status === PANEL_STATUS.NOT_CONFIGURED || st.feeds.status === PANEL_STATUS.DISABLED) {
          st.feeds.loaded = false;
        }
        if (st.feeds.status === PANEL_STATUS.ERROR) {
          st.feeds.error = makeErr(i18nKey("automation.feedsLoadFailed"), null, "Failed to load RSS feeds: {message}", err);
        }
      } finally {
        if (seq === feedsSeq) {
          st.feeds.refreshing = false;
          requestRender();
        }
      }
    }

    function openCreateFeedForm() {
      st.feeds.form = makeDefaultFeedForm();
      st.feeds.form.open = true;
      ensureCategoriesLoaded();
      requestRender();
    }

    function openEditFeedForm(feed) {
      const f = makeDefaultFeedForm();
      f.open = true;
      f.mode = "edit";
      f.editId = String(feed.id || "");
      f.original = feed;
      f.name = String(feed.name || "");
      f.url = String(feed.url || "");
      f.pollInterval = String(feed.poll_interval || "");
      f.userAgent = String(feed.user_agent || "");
      f.defaultCategory = String(feed.default_category || "");
      f.defaultTagsText = Array.isArray(feed.default_tags) ? feed.default_tags.join(", ") : "";
      f.backfill = Boolean(feed.backfill);
      f.enabled = Boolean(feed.enabled);
      st.feeds.form = f;
      ensureCategoriesLoaded();
      requestRender();
    }

    async function submitFeedForm(errEl) {
      if (st.feeds.mutating) return;
      const check = validateFeedForm(st.feeds.form, kakera);
      if (!check.ok) {
        st.feeds.form.error = check.error;
        if (errEl) {
          errEl.textContent = renderErr(check.error);
          errEl.classList.remove("hidden");
        } else {
          requestRender();
        }
        return;
      }
      const isEdit = st.feeds.form.mode === "edit";
      const gen = sessionGen;
      const feedName = st.feeds.form.name.trim();
      st.feeds.mutating = true;
      st.feeds.form.error = null;
      requestRender();
      try {
        if (isEdit) {
          await kakera.apiFetch("/kakera/api/v1/rss/feeds/" + encodeURIComponent(st.feeds.form.editId), {
            method: "PATCH",
            body: check.payload,
          });
          if (gen !== sessionGen) return;
          showToast("automation.feedUpdated", { name: feedName }, "ok", "RSS feed '{name}' updated.");
        } else {
          await kakera.apiFetch("/kakera/api/v1/rss/feeds", {
            method: "POST",
            body: check.payload,
          });
          if (gen !== sessionGen) return;
          showToast("automation.feedCreated", { name: feedName }, "ok", "RSS feed '{name}' created.");
        }
        st.feeds.form = makeDefaultFeedForm();
        await loadFeeds(true);
      } catch (err) {
        if (gen !== sessionGen) return;
        st.feeds.form.error = makeErr(
          isEdit ? i18nKey("automation.feedSaveFailed") : i18nKey("automation.feedCreateFailed"),
          null,
          isEdit ? "Failed to update RSS feed: {message}" : "Failed to create RSS feed: {message}",
          err
        );
      } finally {
        if (gen === sessionGen) {
          st.feeds.mutating = false;
          requestRender();
        }
      }
    }

    async function confirmAndDeleteFeed(feed) {
      if (st.feeds.mutating) return;
      const confirmGen = sessionGen;
      const ok = await kakera.confirm({
        titleKey: "automation.deleteFeedTitle",
        titleFallback: "Delete RSS Feed?",
        messageKey: "automation.deleteFeedMessage",
        messageParams: { name: String(feed.name || feed.id || "") },
        messageFallback: "Delete RSS feed '{name}' and its seen item history? This cannot be undone.",
        confirmKey: "automation.delete",
        confirmFallback: "Delete",
        danger: true,
      });
      if (!ok || confirmGen !== sessionGen || st.feeds.mutating) return;
      const gen = sessionGen;
      st.feeds.mutating = true;
      requestRender();
      try {
        await kakera.apiFetch("/kakera/api/v1/rss/feeds/" + encodeURIComponent(String(feed.id)), {
          method: "DELETE",
        });
        if (gen !== sessionGen) return;
        showToast("automation.feedDeleted", { name: String(feed.name || feed.id) }, "ok", "Deleted RSS feed '{name}'.");
        if (st.feeds.form.open && st.feeds.form.editId === feed.id) {
          st.feeds.form = makeDefaultFeedForm();
        }
        await loadFeeds(true);
      } catch (err) {
        if (gen !== sessionGen) return;
        showToast("automation.feedDeleteFailed", { message: formatErrorDetail(err) }, "error", "Failed to delete RSS feed: {message}");
      } finally {
        if (gen === sessionGen) {
          st.feeds.mutating = false;
          requestRender();
        }
      }
    }

    async function refreshSingleFeed(feed) {
      if (st.feeds.refreshingId || st.feeds.refreshingAll) return;
      const gen = sessionGen;
      st.feeds.refreshingId = String(feed.id || "");
      requestRender();
      try {
        const res = await kakera.apiFetch("/kakera/api/v1/rss/feeds/" + encodeURIComponent(String(feed.id)) + "/refresh", {
          method: "POST",
        });
        if (gen !== sessionGen) return;
        if (res && res.error) {
          showToast(
            "automation.feedRefreshErrSummary",
            { name: String(feed.name || feed.id), error: String(res.error) },
            "warn",
            "Refresh '{name}' error: {error}"
          );
        } else if (res && res.not_modified) {
          showToast("automation.feedRefreshNotMod", { name: String(feed.name || feed.id) }, "info", "Feed '{name}': not modified (304).");
        } else if (res && res.seeded) {
          showToast(
            "automation.feedRefreshSeeded",
            { name: String(feed.name || feed.id), seeded: Number(res.items_seeded || 0) },
            "ok",
            "Feed '{name}' seeded ({seeded} items recorded)."
          );
        } else {
          showToast(
            "automation.feedRefreshDone",
            {
              name: String(feed.name || feed.id),
              fetched: Number((res && res.items_fetched) || 0),
              enqueued: Number((res && res.items_enqueued) || 0),
            },
            "ok",
            "Feed '{name}': {fetched} fetched, {enqueued} enqueued."
          );
        }
        await loadFeeds(true);
      } catch (err) {
        if (gen !== sessionGen) return;
        showToast("automation.feedRefreshFailed", { message: formatErrorDetail(err) }, "error", "Failed to refresh feed: {message}");
      } finally {
        if (gen === sessionGen) {
          st.feeds.refreshingId = "";
          requestRender();
        }
      }
    }

    async function refreshAllFeeds() {
      if (st.feeds.refreshingAll || st.feeds.refreshingId) return;
      const gen = sessionGen;
      st.feeds.refreshingAll = true;
      requestRender();
      try {
        const res = await kakera.apiFetch("/kakera/api/v1/rss/refresh", { method: "POST" });
        if (gen !== sessionGen) return;
        const okCount = Number((res && res.feeds_ok) || 0);
        const notMod = Number((res && res.feeds_not_modified) || 0);
        const errCount = Number((res && res.feeds_error) || 0);
        const enq = Number((res && res.items_enqueued) || 0);
        showToast(
          "automation.feedsRefreshAllDone",
          { ok: okCount, notModified: notMod, errors: errCount, enqueued: enq },
          errCount > 0 ? "warn" : "ok",
          "Refreshed feeds: {ok} ok, {notModified} unchanged, {errors} error, {enqueued} enqueued."
        );
        await loadFeeds(true);
      } catch (err) {
        if (gen !== sessionGen) return;
        showToast("automation.feedRefreshFailed", { message: formatErrorDetail(err) }, "error", "Failed to refresh feeds: {message}");
      } finally {
        if (gen === sessionGen) {
          st.feeds.refreshingAll = false;
          requestRender();
        }
      }
    }

    // ---- RSS Rules API loaders & actions ----

    async function loadRules(force) {
      if (!getCaps().apiV1) {
        st.rules.status = PANEL_STATUS.DISABLED;
        st.rules.loaded = false;
        st.rules.refreshing = false;
        requestRender();
        return;
      }
      if (!force && (st.rules.status === PANEL_STATUS.LOADING || st.rules.refreshing)) return;
      const seq = ++rulesSeq;
      st.rules.refreshing = true;
      if (!st.rules.loaded) {
        st.rules.status = PANEL_STATUS.LOADING;
      }
      st.rules.error = null;
      requestRender();
      try {
        const resp = await kakera.apiFetch("/kakera/api/v1/rss/rules", { cache: "no-cache" });
        if (seq !== rulesSeq) return;
        st.rules.items = resp && Array.isArray(resp.items) ? resp.items : [];
        st.rules.loaded = true;
        st.rules.status = PANEL_STATUS.READY;
        st.rules.error = null;
      } catch (err) {
        if (seq !== rulesSeq) return;
        st.rules.status = classifyApiError(err);
        if (st.rules.status === PANEL_STATUS.UNAUTHORIZED || st.rules.status === PANEL_STATUS.NOT_CONFIGURED || st.rules.status === PANEL_STATUS.DISABLED) {
          st.rules.loaded = false;
        }
        if (st.rules.status === PANEL_STATUS.ERROR) {
          st.rules.error = makeErr(i18nKey("automation.rulesLoadFailed"), null, "Failed to load RSS rules: {message}", err);
        }
      } finally {
        if (seq === rulesSeq) {
          st.rules.refreshing = false;
          requestRender();
        }
      }
    }

    function openCreateRuleForm() {
      st.rules.form = makeDefaultRuleForm();
      st.rules.form.open = true;
      ensureCategoriesLoaded();
      if (st.feeds.status === PANEL_STATUS.IDLE) {
        loadFeeds(false);
      }
      requestRender();
    }

    function openEditRuleForm(rule) {
      const f = makeDefaultRuleForm();
      f.open = true;
      f.mode = "edit";
      f.editId = String(rule.id || "");
      f.original = rule;
      f.name = String(rule.name || "");
      f.enabled = Boolean(rule.enabled);
      f.priority = String(rule.priority ?? 100);
      f.feedIds = Array.isArray(rule.feed_ids) ? rule.feed_ids.map(String) : [];
      f.includeRegex = String(rule.include_regex || "");
      f.excludeRegex = String(rule.exclude_regex || "");
      f.caseSensitive = Boolean(rule.case_sensitive);
      f.matchFields = Array.isArray(rule.match_fields) && rule.match_fields.length > 0
        ? rule.match_fields.map(String)
        : ["title"];
      f.minSizeText = formatEditableSize(rule.min_size_bytes);
      f.maxSizeText = formatEditableSize(rule.max_size_bytes);
      f.episodeFilter = String(rule.episode_filter || "");
      f.smartEpisode = Boolean(rule.smart_episode);
      f.category = String(rule.category || "");
      f.autoCreateCategory = Boolean(rule.auto_create_category);
      f.tagsText = Array.isArray(rule.tags) ? rule.tags.join(", ") : "";
      f.saveDir = String(rule.save_dir || "");
      f.paused = Boolean(rule.paused);
      f.stopOnMatch = Boolean(rule.stop_on_match);
      f.maxDownloadsPerPoll = String(rule.max_downloads_per_poll || 0);
      st.rules.form = f;
      ensureCategoriesLoaded();
      if (st.feeds.status === PANEL_STATUS.IDLE) {
        loadFeeds(false);
      }
      requestRender();
    }

    async function submitRuleForm(errEl) {
      if (st.rules.mutating) return;
      const check = validateRuleForm(st.rules.form, { requireName: true }, kakera);
      if (!check.ok) {
        st.rules.form.error = check.error;
        if (errEl) {
          errEl.textContent = renderErr(check.error);
          errEl.classList.remove("hidden");
        } else {
          requestRender();
        }
        return;
      }
      const isEdit = st.rules.form.mode === "edit";
      const gen = sessionGen;
      const ruleName = st.rules.form.name.trim();
      st.rules.mutating = true;
      st.rules.form.error = null;
      requestRender();
      try {
        if (isEdit) {
          await kakera.apiFetch("/kakera/api/v1/rss/rules/" + encodeURIComponent(st.rules.form.editId), {
            method: "PATCH",
            body: check.payload,
          });
          if (gen !== sessionGen) return;
          showToast("automation.ruleUpdated", { name: ruleName }, "ok", "RSS rule '{name}' updated.");
        } else {
          await kakera.apiFetch("/kakera/api/v1/rss/rules", {
            method: "POST",
            body: check.payload,
          });
          if (gen !== sessionGen) return;
          showToast("automation.ruleCreated", { name: ruleName }, "ok", "RSS rule '{name}' created.");
        }
        st.rules.form = makeDefaultRuleForm();
        await loadRules(true);
      } catch (err) {
        if (gen !== sessionGen) return;
        st.rules.form.error = makeErr(
          isEdit ? i18nKey("automation.ruleSaveFailed") : i18nKey("automation.ruleCreateFailed"),
          null,
          isEdit ? "Failed to update RSS rule: {message}" : "Failed to create RSS rule: {message}",
          err
        );
      } finally {
        if (gen === sessionGen) {
          st.rules.mutating = false;
          requestRender();
        }
      }
    }

    async function confirmAndDeleteRule(rule) {
      if (st.rules.mutating) return;
      const confirmGen = sessionGen;
      const ok = await kakera.confirm({
        titleKey: "automation.deleteRuleTitle",
        titleFallback: "Delete RSS Rule?",
        messageKey: "automation.deleteRuleMessage",
        messageParams: { name: String(rule.name || rule.id || "") },
        messageFallback: "Delete RSS rule '{name}' and its smart episode history?",
        confirmKey: "automation.delete",
        confirmFallback: "Delete",
        danger: true,
      });
      if (!ok || confirmGen !== sessionGen || st.rules.mutating) return;
      const gen = sessionGen;
      st.rules.mutating = true;
      requestRender();
      try {
        await kakera.apiFetch("/kakera/api/v1/rss/rules/" + encodeURIComponent(String(rule.id)), {
          method: "DELETE",
        });
        if (gen !== sessionGen) return;
        showToast("automation.ruleDeleted", { name: String(rule.name || rule.id) }, "ok", "Deleted RSS rule '{name}'.");
        if (st.rules.form.open && st.rules.form.editId === rule.id) {
          st.rules.form = makeDefaultRuleForm();
        }
        if (st.rules.dryRun.ruleId === rule.id) {
          st.rules.dryRun.ruleId = "";
        }
        await loadRules(true);
      } catch (err) {
        if (gen !== sessionGen) return;
        showToast("automation.ruleDeleteFailed", { message: formatErrorDetail(err) }, "error", "Failed to delete RSS rule: {message}");
      } finally {
        if (gen === sessionGen) {
          st.rules.mutating = false;
          requestRender();
        }
      }
    }

    async function confirmAndResetEpisodes(rule) {
      if (st.rules.mutating) return;
      const confirmGen = sessionGen;
      const ok = await kakera.confirm({
        titleKey: "automation.resetEpisodesTitle",
        titleFallback: "Reset Smart Episodes?",
        messageKey: "automation.resetEpisodesMessage",
        messageParams: { name: String(rule.name || rule.id || "") },
        messageFallback: "Clear recorded episode deduplication history for rule '{name}'? Previously downloaded episodes may match again.",
        confirmKey: "automation.resetEpisodesConfirm",
        confirmFallback: "Reset Episodes",
        danger: true,
      });
      if (!ok || confirmGen !== sessionGen || st.rules.mutating) return;
      const gen = sessionGen;
      st.rules.mutating = true;
      requestRender();
      try {
        const res = await kakera.apiFetch("/kakera/api/v1/rss/rules/" + encodeURIComponent(String(rule.id)) + "/episodes", {
          method: "DELETE",
        });
        if (gen !== sessionGen) return;
        const deleted = Number((res && res.deleted) || 0);
        showToast(
          "automation.resetEpisodesDone",
          { name: String(rule.name || rule.id), count: deleted },
          "ok",
          "Cleared {count} recorded episode(s) for '{name}'."
        );
      } catch (err) {
        if (gen !== sessionGen) return;
        showToast(
          "automation.resetEpisodesFailed",
          { message: formatErrorDetail(err) },
          "error",
          "Failed to reset episodes: {message}"
        );
      } finally {
        if (gen === sessionGen) {
          st.rules.mutating = false;
          requestRender();
        }
      }
    }

    function openDryRun(opts) {
      const dr = st.rules.dryRun;
      dr.open = true;
      dr.error = null;
      if (opts && opts.ruleSource) {
        dr.ruleSource = opts.ruleSource;
      }
      if (opts && opts.ruleId !== undefined) {
        dr.ruleId = String(opts.ruleId);
      } else if (dr.ruleSource === "saved" && !dr.ruleId && st.rules.items.length > 0) {
        dr.ruleId = String(st.rules.items[0].id || "");
      }
      if (!dr.feedId && st.feeds.items.length > 0) {
        dr.feedId = String(st.feeds.items[0].id || "");
      }
      if (st.feeds.status === PANEL_STATUS.IDLE) {
        loadFeeds(false);
      }
      requestRender();
    }

    async function runDryRunTest(errEl) {
      const dr = st.rules.dryRun;
      if (dr.loading) return;

      const body = {};
      if (dr.ruleSource === "saved") {
        if (!dr.ruleId) {
          dr.error = makeErr(i18nKey("automation.dryRunSelectRule"), null, "Select a saved rule to test.");
          if (errEl) {
            errEl.textContent = renderErr(dr.error);
            errEl.classList.remove("hidden");
          } else {
            requestRender();
          }
          return;
        }
        body.rule_id = dr.ruleId;
      } else {
        const draftSource = st.rules.form.open
          ? st.rules.form
          : {
              mode: "create",
              name: "",
              enabled: true,
              priority: "100",
              feedIds: [],
              includeRegex: dr.draftInclude,
              excludeRegex: dr.draftExclude,
              caseSensitive: dr.draftCaseSensitive,
              matchFields: ["title"],
              minSizeText: dr.draftMinSize,
              maxSizeText: dr.draftMaxSize,
              episodeFilter: dr.draftEpisodeFilter,
              smartEpisode: dr.draftSmartEpisode,
              category: "",
              autoCreateCategory: false,
              tagsText: "",
              saveDir: "",
              paused: false,
              stopOnMatch: true,
              maxDownloadsPerPoll: "0",
            };
        const ruleCheck = validateRuleForm(draftSource, { requireName: false }, kakera);
        if (!ruleCheck.ok) {
          dr.error = ruleCheck.error;
          if (errEl) {
            errEl.textContent = renderErr(dr.error);
            errEl.classList.remove("hidden");
          } else {
            requestRender();
          }
          return;
        }
        body.rule = ruleCheck.payload;
      }

      if (dr.inputSource === "feed") {
        if (!dr.feedId) {
          dr.error = makeErr(i18nKey("automation.dryRunSelectFeed"), null, "Select an RSS feed to test against.");
          if (errEl) {
            errEl.textContent = renderErr(dr.error);
            errEl.classList.remove("hidden");
          } else {
            requestRender();
          }
          return;
        }
        body.feed_id = dr.feedId;
      } else {
        const sampleCheck = parseSampleItemsText(dr.samplesText);
        if (!sampleCheck.ok) {
          dr.error = sampleCheck.error;
          if (errEl) {
            errEl.textContent = renderErr(dr.error);
            errEl.classList.remove("hidden");
          } else {
            requestRender();
          }
          return;
        }
        body.sample_items = sampleCheck.items;
      }

      const seq = ++dryRunSeq;
      dr.loading = true;
      dr.error = null;
      requestRender();
      try {
        const res = await kakera.apiFetch("/kakera/api/v1/rss/rules/test", {
          method: "POST",
          body,
        });
        if (seq !== dryRunSeq) return;
        dr.result = res && typeof res === "object" ? res : { total_items: 0, matched_items: 0, items: [] };
        if (!Array.isArray(dr.result.items)) dr.result.items = [];
        dr.error = null;
      } catch (err) {
        if (seq !== dryRunSeq) return;
        dr.error = makeErr(i18nKey("automation.dryRunFailed"), null, "Dry-run test failed: {message}", err);
      } finally {
        if (seq === dryRunSeq) {
          dr.loading = false;
          requestRender();
        }
      }
    }

    // ---- RSS Activity API loader ----

    async function loadActivity(force) {
      if (!getCaps().apiV1) {
        st.activity.status = PANEL_STATUS.DISABLED;
        st.activity.loaded = false;
        st.activity.refreshing = false;
        requestRender();
        return;
      }
      if (!force && (st.activity.status === PANEL_STATUS.LOADING || st.activity.refreshing)) return;
      const seq = ++activitySeq;
      st.activity.refreshing = true;
      if (!st.activity.loaded) {
        st.activity.status = PANEL_STATUS.LOADING;
      }
      st.activity.error = null;
      requestRender();

      const params = new URLSearchParams();
      if (st.activity.feedId) params.set("feed_id", st.activity.feedId);
      if (st.activity.ruleId) params.set("rule_id", st.activity.ruleId);
      if (st.activity.filterStatus) params.set("status", st.activity.filterStatus);
      if (st.activity.query.trim()) params.set("q", st.activity.query.trim());
      params.set("limit", String(PAGE_LIMIT));
      params.set("offset", String(st.activity.offset));

      try {
        const page = await kakera.apiFetch("/kakera/api/v1/rss/items?" + params.toString(), { cache: "no-cache" });
        if (seq !== activitySeq) return;
        st.activity.total = Number((page && page.total) || 0);
        st.activity.items = page && Array.isArray(page.items) ? page.items : [];
        st.activity.loaded = true;
        st.activity.status = PANEL_STATUS.READY;
        st.activity.error = null;
      } catch (err) {
        if (seq !== activitySeq) return;
        st.activity.status = classifyApiError(err);
        if (st.activity.status === PANEL_STATUS.UNAUTHORIZED || st.activity.status === PANEL_STATUS.NOT_CONFIGURED || st.activity.status === PANEL_STATUS.DISABLED) {
          st.activity.loaded = false;
        }
        if (st.activity.status === PANEL_STATUS.ERROR) {
          st.activity.error = makeErr(i18nKey("automation.activityLoadFailed"), null, "Failed to load RSS activity: {message}", err);
        }
      } finally {
        if (seq === activitySeq) {
          st.activity.refreshing = false;
          requestRender();
        }
      }
    }

    function ensureTabLoaded(tab, force) {
      if (!getCaps().apiV1) {
        requestRender();
        return;
      }
      if (tab === "watch") {
        if (force || st.watch.status === PANEL_STATUS.IDLE || st.watch.status === PANEL_STATUS.ERROR) {
          loadWatchStatus(force);
        }
        if (force || st.watch.histStatus === PANEL_STATUS.IDLE || st.watch.histStatus === PANEL_STATUS.ERROR) {
          loadWatchHistory(force);
        }
      } else if (tab === "relocate") {
        if (relocateCtrl) {
          relocateCtrl.ensureLoaded(force);
        }
      } else if (tab === "feeds") {
        if (force || st.feeds.status === PANEL_STATUS.IDLE || st.feeds.status === PANEL_STATUS.ERROR) {
          loadFeeds(force);
        }
        ensureCategoriesLoaded();
      } else if (tab === "rules") {
        if (force || st.rules.status === PANEL_STATUS.IDLE || st.rules.status === PANEL_STATUS.ERROR) {
          loadRules(force);
        }
        if (st.feeds.status === PANEL_STATUS.IDLE) {
          loadFeeds(false);
        }
        ensureCategoriesLoaded();
      } else if (tab === "activity") {
        if (force || st.activity.status === PANEL_STATUS.IDLE || st.activity.status === PANEL_STATUS.ERROR) {
          loadActivity(force);
        }
        if (st.feeds.status === PANEL_STATUS.IDLE) loadFeeds(false);
        if (st.rules.status === PANEL_STATUS.IDLE) loadRules(false);
      }
    }

    function selectTab(tab) {
      if (!SUBTABS.includes(tab) || st.activeTab === tab) return;
      st.activeTab = tab;
      requestRender();
      ensureTabLoaded(tab, false);
    }

    // ---- Shared UI builders ----

    function renderStatusBanner(status, errDesc, onRetry) {
      if (status === PANEL_STATUS.DISABLED || !getCaps().apiV1) {
        return makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "automation.apiDisabled",
            null,
            "Automation management requires Native API v1 (/kakera/api/v1/watch/*, /kakera/api/v1/relocate/*, /kakera/api/v1/rss/*), which is currently disabled or unavailable on this daemon."
          )
        );
      }
      if (status === PANEL_STATUS.UNAUTHORIZED) {
        return makeEl(
          "div",
          "settings-notice settings-notice--warn",
          t(
            "automation.authRequired",
            null,
            "Authentication required to manage Watch directories and RSS automation. Enter your API secret in the top bar and click Apply."
          )
        );
      }
      if (status === PANEL_STATUS.NOT_CONFIGURED) {
        const box = makeEl("div", "settings-notice settings-notice--info auto-notice-row");
        box.setAttribute("data-auto-not-configured", "true");
        box.appendChild(
          makeEl(
            "span",
            "",
            t(
              "automation.notConfigured",
              null,
              "Automation service is not configured on this daemon. Enable automation in Daemon Configuration or check your startup config."
            )
          )
        );
        if (getCaps().hasRuntimeConfig && host && typeof host.navigateSection === "function") {
          const cfgBtn = makeEl("button", "btn btn-secondary btn-sm", t("automation.openConfigBtn", null, "Configure Automation"));
          cfgBtn.type = "button";
          cfgBtn.addEventListener("click", () => host.navigateSection("cfg-automation"));
          box.appendChild(cfgBtn);
        }
        return box;
      }
      if (status === PANEL_STATUS.ERROR && errDesc) {
        const box = makeEl("div", "settings-notice settings-notice--warn auto-notice-row");
        box.appendChild(makeEl("span", "", renderErr(errDesc)));
        if (typeof onRetry === "function") {
          const btn = makeEl("button", "btn btn-secondary btn-sm", t("automation.retry", null, "Retry"));
          btn.type = "button";
          btn.addEventListener("click", onRetry);
          box.appendChild(btn);
        }
        return box;
      }
      return null;
    }

    function makeTaskIdButton(taskId) {
      const btn = makeEl("button", "auto-task-link table-mono", String(taskId));
      btn.type = "button";
      btn.setAttribute("data-auto-task-id", String(taskId));
      btn.title = t("automation.inspectTaskTitle", { id: String(taskId) }, "Inspect task {id}");
      btn.addEventListener("click", () => {
        if (host && typeof host.openTaskDetail === "function") {
          host.openTaskDetail(String(taskId));
        }
      });
      return btn;
    }

    function makeWatchStatusBadge(status) {
      const s = String(status || "unknown");
      let cls = "badge badge-muted";
      if (s === "enqueued") cls = "badge badge-ok";
      else if (s === "partial") cls = "badge badge-warn";
      else if (s === "error") cls = "badge badge-err";
      return makeEl("span", cls, t("automation.watchStatus." + s, null, s));
    }

    function makeRssItemStatusBadge(status) {
      const s = String(status || "unknown");
      let cls = "badge badge-muted";
      if (s === "enqueued") cls = "badge badge-ok";
      else if (s === "episode_dup") cls = "badge badge-warn";
      else if (s === "seeded") cls = "badge badge-active";
      else if (s === "error") cls = "badge badge-err";
      return makeEl("span", cls, t("automation.rssStatus." + s, null, s));
    }

    function renderPagination(total, offset, count, onChangeOffset) {
      const bar = makeEl("div", "auto-pagination");
      const start = total === 0 ? 0 : offset + 1;
      const end = Math.min(total, offset + count);
      bar.appendChild(
        makeEl(
          "span",
          "auto-pagination-info",
          t("automation.showingRange", { start, end, total }, "Showing {start}-{end} of {total}")
        )
      );
      const btns = makeEl("div", "auto-pagination-btns");
      const prevBtn = makeEl("button", "btn btn-secondary btn-sm", t("automation.prevPage", null, "Previous"));
      prevBtn.type = "button";
      prevBtn.disabled = offset <= 0;
      prevBtn.addEventListener("click", () => onChangeOffset(Math.max(0, offset - PAGE_LIMIT)));

      const nextBtn = makeEl("button", "btn btn-secondary btn-sm", t("automation.nextPage", null, "Next"));
      nextBtn.type = "button";
      nextBtn.disabled = offset + PAGE_LIMIT >= total;
      nextBtn.addEventListener("click", () => onChangeOffset(offset + PAGE_LIMIT));

      btns.append(prevBtn, nextBtn);
      bar.appendChild(btns);
      return bar;
    }

    function resolveFeedName(feedId) {
      if (!feedId) return "";
      for (const f of st.feeds.items) {
        if (f && f.id === feedId) return String(f.name || f.id);
      }
      return String(feedId);
    }

    function resolveRuleName(ruleId) {
      if (!ruleId) return "";
      for (const r of st.rules.items) {
        if (r && r.id === ruleId) return String(r.name || r.id);
      }
      return String(ruleId);
    }

    const relocateCtrl =
      globalThis.kakeraAutomationRelocate && typeof globalThis.kakeraAutomationRelocate.create === "function"
        ? globalThis.kakeraAutomationRelocate.create({
            kakera,
            host,
            PANEL_STATUS,
            PAGE_LIMIT,
            t,
            showToast,
            formatErrorDetail,
            renderErr,
            formatTimestamp,
            getCaps,
            requestRender,
            renderStatusBanner,
            makeTaskIdButton,
            renderPagination,
            classifyApiError,
          })
        : null;

    // ---- Render Sub-tab 1: Watch Directories ----

    function renderWatchTab() {
      const wrap = makeEl("div", "auto-tab-panel");
      wrap.setAttribute("data-auto-panel", "watch");
      wrap.setAttribute("role", "tabpanel");
      wrap.id = "auto-panel-watch";
      wrap.setAttribute("aria-labelledby", "auto-tab-watch");

      const banner = renderStatusBanner(st.watch.status, st.watch.error, () => {
        loadWatchStatus(true);
        loadWatchHistory(true);
      });
      if (banner) {
        wrap.appendChild(banner);
        if (st.watch.status !== PANEL_STATUS.ERROR) return wrap;
      }

      if (st.watch.status === PANEL_STATUS.LOADING && !st.watch.data) {
        wrap.appendChild(makeEl("div", "settings-loading", t("automation.watchLoading", null, "Loading watch directory status...")));
        return wrap;
      }

      const data = st.watch.data || { dirs: [] };
      const dirs = Array.isArray(data.dirs) ? data.dirs : [];

      const topBar = makeEl("div", "auto-toolbar");
      const badges = makeEl("div", "auto-badge-row");
      badges.appendChild(
        makeEl(
          "span",
          data.enabled && data.watch_enabled ? "badge badge-ok" : "badge badge-muted",
          !data.enabled
            ? t("automation.globalDisabled", null, "Automation Disabled")
            : data.watch_enabled
              ? t("automation.watchGlobalEnabled", null, "Watch Enabled")
              : t("automation.watchGlobalDisabled", null, "Watch Disabled")
        )
      );
      if (data.poll_interval) {
        badges.appendChild(
          makeEl("span", "badge badge-muted", t("automation.watchPollBadge", { interval: data.poll_interval }, "Poll: {interval}"))
        );
      }
      if (data.settle_delay) {
        badges.appendChild(
          makeEl("span", "badge badge-muted", t("automation.watchSettleBadge", { delay: data.settle_delay }, "Settle: {delay}"))
        );
      }
      const actions = makeEl("div", "auto-toolbar-actions");
      const btnScanAll = makeEl(
        "button",
        "btn btn-primary btn-sm",
        st.watch.scanning && !st.watch.scanningId
          ? t("automation.scanning", null, "Scanning...")
          : t("automation.watchScanAll", null, "Scan All")
      );
      btnScanAll.type = "button";
      btnScanAll.setAttribute("data-auto-watch-scan-all", "true");
      btnScanAll.disabled = st.watch.scanning;
      btnScanAll.addEventListener("click", () => triggerWatchScan(""));
      actions.appendChild(btnScanAll);

      if (getCaps().hasRuntimeConfig && host && typeof host.navigateSection === "function") {
        const cfgBtn = makeEl("button", "btn btn-secondary btn-sm", t("automation.configureDirs", null, "Configure Directories"));
        cfgBtn.type = "button";
        cfgBtn.addEventListener("click", () => host.navigateSection("cfg-automation"));
        actions.appendChild(cfgBtn);
      }
      topBar.append(badges, actions);
      wrap.appendChild(topBar);

      const summary = makeEl("div", "auto-summary-grid");
      for (const item of [
        { label: t("automation.statActiveDirs", null, "Active Dirs"), val: String(data.active_dirs || 0) },
        { label: t("automation.statScans", null, "Total Scans"), val: String(data.scans_total || 0) },
        { label: t("automation.statEnqueued", null, "Enqueued"), val: String(data.enqueued_total || 0), tone: "ok" },
        { label: t("automation.statDuplicate", null, "Duplicate"), val: String(data.duplicate_total || 0) },
        { label: t("automation.statErrors", null, "Errors"), val: String(data.error_total || 0), tone: (data.error_total || 0) > 0 ? "err" : "" },
        { label: t("automation.statLastScan", null, "Last Scan"), val: formatTimestamp(data.last_scan_at) },
      ]) {
        const card = makeEl("div", "bt-bans-stat");
        card.appendChild(makeEl("span", "bt-bans-stat-label", item.label));
        const valEl = makeEl("span", "bt-bans-stat-value" + (item.tone ? " is-" + item.tone : ""), item.val);
        card.appendChild(valEl);
        summary.appendChild(card);
      }
      wrap.appendChild(summary);

      if (dirs.length === 0) {
        wrap.appendChild(
          makeEl(
            "div",
            "settings-empty",
            t(
              "automation.watchDirsEmpty",
              null,
              "No watch directories configured yet. Add directories under Daemon Configuration -> Automation."
            )
          )
        );
      } else {
        const cards = makeEl("div", "auto-watch-cards");
        for (const dir of dirs) {
          const card = makeEl("article", "auto-watch-card");
          card.setAttribute("data-auto-watch-dir-id", String(dir.id || ""));

          const cardHead = makeEl("div", "auto-watch-card-head");
          const left = makeEl("div", "auto-badge-row");
          left.appendChild(makeEl("strong", "table-mono", String(dir.id || "")));
          left.appendChild(
            makeEl(
              "span",
              dir.enabled ? "badge badge-ok" : "badge badge-muted",
              dir.enabled ? t("automation.enabled", null, "Enabled") : t("automation.disabled", null, "Disabled")
            )
          );
          if (dir.recursive) {
            left.appendChild(makeEl("span", "badge badge-muted", t("automation.watchRecursive", null, "Recursive")));
          }
          if (dir.paused) {
            left.appendChild(makeEl("span", "badge badge-warn", t("automation.addPaused", null, "Paused")));
          }

          const scanBtn = makeEl(
            "button",
            "btn btn-secondary btn-sm",
            st.watch.scanning && st.watch.scanningId === dir.id
              ? t("automation.scanning", null, "Scanning...")
              : t("automation.watchScanNow", null, "Scan Now")
          );
          scanBtn.type = "button";
          scanBtn.setAttribute("data-auto-watch-scan-dir", String(dir.id || ""));
          scanBtn.disabled = st.watch.scanning;
          scanBtn.addEventListener("click", () => triggerWatchScan(String(dir.id || "")));

          cardHead.append(left, scanBtn);
          card.appendChild(cardHead);

          card.appendChild(makeEl("div", "auto-watch-path table-mono", String(dir.path || "")));

          const metaRow = makeEl("div", "auto-badge-row");
          if (dir.save_dir) {
            metaRow.appendChild(
              makeEl("span", "badge badge-muted table-mono", t("automation.watchSaveDir", { dir: dir.save_dir }, "Dir: {dir}"))
            );
          }
          if (dir.map_subdirs_to_category) {
            metaRow.appendChild(makeEl("span", "badge badge-active", t("automation.watchMapSubdirs", null, "Subdir -> Category")));
          }
          if (dir.category) {
            metaRow.appendChild(makeEl("span", "chip task-cat-badge", String(dir.category)));
          }
          if (Array.isArray(dir.tags)) {
            for (const tg of dir.tags) {
              metaRow.appendChild(makeEl("span", "chip task-tag-chip", "#" + String(tg)));
            }
          }
          if (dir.on_success) {
            metaRow.appendChild(
              makeEl("span", "badge badge-muted", t("automation.watchOnSuccess", { action: dir.on_success }, "Success: {action}"))
            );
          }
          if (dir.on_error) {
            metaRow.appendChild(
              makeEl("span", "badge badge-muted", t("automation.watchOnError", { action: dir.on_error }, "Error: {action}"))
            );
          }
          if (Array.isArray(dir.patterns) && dir.patterns.length > 0) {
            metaRow.appendChild(makeEl("span", "badge badge-muted table-mono", dir.patterns.join(" ")));
          }
          if (metaRow.children.length > 0) {
            card.appendChild(metaRow);
          }

          const stats = makeEl("div", "auto-watch-card-stats");
          const scannedTotal =
            Number(dir.enqueued_total || 0) + Number(dir.duplicate_total || 0) + Number(dir.error_total || 0);
          stats.appendChild(
            makeEl("span", "", t("automation.watchDirStatScanned", { count: scannedTotal }, "Processed: {count}"))
          );
          stats.appendChild(
            makeEl("span", "", t("automation.watchDirStatPending", { count: Number(dir.pending_files || 0) }, "Pending: {count}"))
          );
          stats.appendChild(
            makeEl("span", "", t("automation.watchDirStatEnqueued", { count: Number(dir.enqueued_total || 0) }, "Enqueued: {count}"))
          );
          stats.appendChild(
            makeEl("span", "", t("automation.watchDirStatDup", { count: Number(dir.duplicate_total || 0) }, "Dup: {count}"))
          );
          stats.appendChild(
            makeEl(
              "span",
              (dir.error_total || 0) > 0 ? "auto-text-err" : "",
              t("automation.watchDirStatErr", { count: Number(dir.error_total || 0) }, "Err: {count}")
            )
          );
          stats.appendChild(
            makeEl("span", "", t("automation.watchDirLastScan", { time: formatTimestamp(dir.last_scan_at) }, "Last scan: {time}"))
          );
          card.appendChild(stats);

          if (dir.last_error) {
            card.appendChild(makeEl("div", "auto-inline-error", String(dir.last_error)));
          }

          cards.appendChild(card);
        }
        wrap.appendChild(cards);
      }

      // Watch History panel
      const histPanel = makeEl("div", "tax-panel");
      const histHead = makeEl("div", "tax-subhead");
      const histTitleGroup = makeEl("div", "tax-subhead-group");
      histTitleGroup.appendChild(makeEl("h4", "tax-subhead-title", t("automation.watchHistoryTitle", null, "Watch History")));
      histTitleGroup.appendChild(makeEl("span", "badge badge-muted", String(st.watch.histTotal)));

      const histFilters = makeEl("div", "auto-filter-bar");
      const dirSelect = document.createElement("select");
      dirSelect.className = "select-control";
      dirSelect.setAttribute("data-auto-watch-hist-dir", "true");
      dirSelect.setAttribute("aria-label", t("automation.filterWatchDirAria", null, "Filter by watch directory"));
      const optAllDir = document.createElement("option");
      optAllDir.value = "";
      optAllDir.textContent = t("automation.allWatchDirs", null, "All Directories");
      dirSelect.appendChild(optAllDir);
      for (const d of dirs) {
        const o = document.createElement("option");
        o.value = String(d.id || "");
        o.textContent = String(d.id || "");
        dirSelect.appendChild(o);
      }
      dirSelect.value = st.watch.histWatchId;
      dirSelect.addEventListener("change", () => {
        st.watch.histWatchId = dirSelect.value;
        st.watch.histOffset = 0;
        loadWatchHistory(true);
      });

      const statusSelect = document.createElement("select");
      statusSelect.className = "select-control";
      statusSelect.setAttribute("data-auto-watch-hist-status", "true");
      statusSelect.setAttribute("aria-label", t("automation.filterStatusAria", null, "Filter by status"));
      const optAllSt = document.createElement("option");
      optAllSt.value = "";
      optAllSt.textContent = t("automation.allStatuses", null, "All Statuses");
      statusSelect.appendChild(optAllSt);
      for (const s of WATCH_STATUSES) {
        const o = document.createElement("option");
        o.value = s;
        o.textContent = t("automation.watchStatus." + s, null, s);
        statusSelect.appendChild(o);
      }
      statusSelect.value = st.watch.histFilterStatus;
      statusSelect.addEventListener("change", () => {
        st.watch.histFilterStatus = statusSelect.value;
        st.watch.histOffset = 0;
        loadWatchHistory(true);
      });

      histFilters.append(dirSelect, statusSelect);
      histHead.append(histTitleGroup, histFilters);
      histPanel.appendChild(histHead);

      if (st.watch.histError) {
        histPanel.appendChild(makeEl("div", "settings-notice settings-notice--warn", renderErr(st.watch.histError)));
      }

      if (st.watch.histStatus === PANEL_STATUS.LOADING && !st.watch.histLoaded) {
        histPanel.appendChild(makeEl("div", "settings-loading", t("automation.loadingHistory", null, "Loading watch history...")));
      } else if (st.watch.histItems.length === 0) {
        histPanel.appendChild(makeEl("div", "settings-empty", t("automation.watchHistoryEmpty", null, "No watch ingestion history records found.")));
      } else {
        const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
        const table = makeEl("table", "table auto-table");
        const thead = document.createElement("thead");
        const hr = document.createElement("tr");
        for (const col of [
          t("automation.colTime", null, "Time"),
          t("automation.colDir", null, "Dir"),
          t("automation.colFile", null, "File"),
          t("automation.colStatus", null, "Status"),
          t("automation.colCounts", null, "Enq / Dup / Err"),
          t("automation.colCategory", null, "Category"),
          t("automation.colTasks", null, "Tasks"),
        ]) {
          hr.appendChild(makeEl("th", "", col));
        }
        thead.appendChild(hr);

        const tbody = document.createElement("tbody");
        for (const item of st.watch.histItems) {
          const tr = document.createElement("tr");

          tr.appendChild(makeEl("td", "bt-bans-time", formatTimestamp(item.processed_at)));
          tr.appendChild(makeEl("td", "table-mono", String(item.watch_id || "")));

          const tdFile = document.createElement("td");
          const fileCol = makeEl("div", "auto-cell-stack");
          fileCol.appendChild(makeEl("span", "table-mono auto-truncate", String(item.rel_path || "")));
          const fileMeta = makeEl("div", "auto-badge-row");
          if (item.kind) fileMeta.appendChild(makeEl("span", "badge badge-muted", String(item.kind)));
          if (item.file_size > 0) fileMeta.appendChild(makeEl("span", "auto-muted-sm", formatBytes(item.file_size)));
          fileCol.appendChild(fileMeta);
          if (item.error_message) {
            const errSpan = makeEl("span", "auto-text-err auto-truncate", String(item.error_message));
            errSpan.title = String(item.error_message);
            fileCol.appendChild(errSpan);
          }
          tdFile.appendChild(fileCol);
          tr.appendChild(tdFile);

          const tdStatus = document.createElement("td");
          tdStatus.appendChild(makeWatchStatusBadge(item.status));
          tr.appendChild(tdStatus);

          tr.appendChild(
            makeEl(
              "td",
              "table-num",
              String(item.enqueued_count || 0) + " / " + String(item.duplicate_count || 0) + " / " + String(item.error_count || 0)
            )
          );

          const tdCat = document.createElement("td");
          if (item.category) {
            tdCat.appendChild(makeEl("span", "chip task-cat-badge", String(item.category)));
          } else {
            tdCat.appendChild(makeEl("span", "tax-muted-val", "--"));
          }
          tr.appendChild(tdCat);

          const tdTasks = document.createElement("td");
          const taskIds = Array.isArray(item.task_ids) ? item.task_ids : [];
          if (taskIds.length === 0) {
            tdTasks.appendChild(makeEl("span", "tax-muted-val", "--"));
          } else {
            const idWrap = makeEl("div", "auto-task-list");
            for (const tid of taskIds) {
              idWrap.appendChild(makeTaskIdButton(tid));
            }
            tdTasks.appendChild(idWrap);
          }
          tr.appendChild(tdTasks);

          tbody.appendChild(tr);
        }
        table.append(thead, tbody);
        tableWrap.appendChild(table);
        histPanel.appendChild(tableWrap);
        histPanel.appendChild(
          renderPagination(st.watch.histTotal, st.watch.histOffset, st.watch.histItems.length, (nextOff) => {
            st.watch.histOffset = nextOff;
            loadWatchHistory(true);
          })
        );
      }
      wrap.appendChild(histPanel);

      return wrap;
    }

    // ---- Render Sub-tab 2: RSS Feeds ----

    function renderFeedFormCard() {
      const f = st.feeds.form;
      const isEdit = f.mode === "edit";
      const disabled = st.feeds.mutating;

      const form = makeEl("form", "tax-cat-form auto-form-card");
      form.noValidate = true;
      form.setAttribute("data-auto-feed-form", f.mode);

      let errEl = null;
      form.addEventListener("submit", (ev) => {
        ev.preventDefault();
        submitFeedForm(errEl);
      });

      const head = makeEl("div", "tax-subhead");
      head.appendChild(
        makeEl(
          "h4",
          "tax-subhead-title",
          isEdit
            ? t("automation.editFeedTitle", { name: f.original ? f.original.name : f.editId }, "Edit RSS Feed: {name}")
            : t("automation.newFeedTitle", null, "New RSS Feed")
        )
      );
      form.appendChild(head);

      const grid = makeEl("div", "tax-form-grid");

      // Name
      const fName = makeEl("div", "field");
      const lblName = makeEl("label", "", t("automation.feedNameLabel", null, "Name *"));
      lblName.setAttribute("for", "auto-feed-name");
      const inpName = document.createElement("input");
      inpName.id = "auto-feed-name";
      inpName.type = "text";
      inpName.required = true;
      inpName.setAttribute("data-auto-feed-name", "true");
      inpName.value = f.name;
      inpName.disabled = disabled;
      inpName.placeholder = t("automation.feedNamePlaceholder", null, "e.g. Anime PT Feed");
      inpName.addEventListener("input", () => {
        f.name = inpName.value;
        f.error = null;
      });
      fName.append(lblName, inpName);

      // URL
      const fUrl = makeEl("div", "field");
      const urlLabelRow = makeEl("div", "auto-label-row");
      const lblUrl = makeEl("label", "", t("automation.feedUrlLabel", null, "Feed URL *"));
      lblUrl.setAttribute("for", "auto-feed-url");
      urlLabelRow.appendChild(lblUrl);
      if (isEdit && f.original && isRedactedString(f.original.url)) {
        urlLabelRow.appendChild(makeEl("span", "badge badge-warn", t("detail.uris.redactedTag", null, "Redacted")));
      }
      const inpUrl = document.createElement("input");
      inpUrl.id = "auto-feed-url";
      inpUrl.type = "url";
      inpUrl.spellcheck = false;
      inpUrl.setAttribute("data-auto-feed-url", "true");
      inpUrl.value = f.url;
      inpUrl.disabled = disabled;
      inpUrl.placeholder = "https://tracker.example/rss.xml";
      inpUrl.addEventListener("input", () => {
        f.url = inpUrl.value;
        f.error = null;
      });
      fUrl.append(urlLabelRow, inpUrl);
      if (isEdit && f.original && isRedactedString(f.original.url)) {
        fUrl.appendChild(
          makeEl("span", "opt-hint", t("automation.feedUrlRedactedHint", null, "Leave unchanged to keep the saved URL & passkey."))
        );
      }

      // Poll Interval
      const fInterval = makeEl("div", "field");
      const lblInt = makeEl("label", "", t("automation.feedIntervalLabel", null, "Poll Interval (optional)"));
      lblInt.setAttribute("for", "auto-feed-interval");
      const inpInt = document.createElement("input");
      inpInt.id = "auto-feed-interval";
      inpInt.type = "text";
      inpInt.spellcheck = false;
      inpInt.setAttribute("data-auto-feed-interval", "true");
      inpInt.value = f.pollInterval;
      inpInt.disabled = disabled;
      inpInt.placeholder = t("automation.feedIntervalPlaceholder", null, "e.g. 15m, 1h (blank = default)");
      inpInt.addEventListener("input", () => {
        f.pollInterval = inpInt.value;
        f.error = null;
      });
      fInterval.append(lblInt, inpInt);

      // User-Agent
      const fUA = makeEl("div", "field");
      const lblUA = makeEl("label", "", t("automation.feedUaLabel", null, "User-Agent (optional)"));
      lblUA.setAttribute("for", "auto-feed-ua");
      const inpUA = document.createElement("input");
      inpUA.id = "auto-feed-ua";
      inpUA.type = "text";
      inpUA.spellcheck = false;
      inpUA.setAttribute("data-auto-feed-ua", "true");
      inpUA.value = f.userAgent;
      inpUA.disabled = disabled;
      inpUA.placeholder = "Kakera/0.1.0";
      inpUA.addEventListener("input", () => {
        f.userAgent = inpUA.value;
        f.error = null;
      });
      fUA.append(lblUA, inpUA);

      // Default Category
      const fCat = makeEl("div", "field");
      const lblCat = makeEl("label", "", t("automation.feedCategoryLabel", null, "Default Category"));
      lblCat.setAttribute("for", "auto-feed-category");
      const selCat = document.createElement("select");
      selCat.id = "auto-feed-category";
      selCat.className = "select-control";
      selCat.setAttribute("data-auto-feed-category", "true");
      selCat.disabled = disabled;
      const optNone = document.createElement("option");
      optNone.value = "";
      optNone.textContent = t("automation.categoryNone", null, "None");
      selCat.appendChild(optNone);
      for (const catName of getCategoryOptions(f.defaultCategory)) {
        const o = document.createElement("option");
        o.value = catName;
        o.textContent = catName;
        selCat.appendChild(o);
      }
      selCat.value = f.defaultCategory;
      selCat.addEventListener("change", () => {
        f.defaultCategory = selCat.value;
        f.error = null;
      });
      fCat.append(lblCat, selCat);

      // Default Tags
      const fTags = makeEl("div", "field");
      const lblTags = makeEl("label", "", t("automation.feedTagsLabel", null, "Default Tags (comma-separated)"));
      lblTags.setAttribute("for", "auto-feed-tags");
      const inpTags = document.createElement("input");
      inpTags.id = "auto-feed-tags";
      inpTags.type = "text";
      inpTags.setAttribute("data-auto-feed-tags", "true");
      inpTags.value = f.defaultTagsText;
      inpTags.disabled = disabled;
      inpTags.placeholder = "pt, 1080p";
      inpTags.addEventListener("input", () => {
        f.defaultTagsText = inpTags.value;
        f.error = null;
      });
      fTags.append(lblTags, inpTags);

      // Cookie
      const fCookie = makeEl("div", "field");
      const ckLabelRow = makeEl("div", "auto-label-row");
      const lblCk = makeEl("label", "", t("automation.feedCookieLabel", null, "Cookie (optional)"));
      lblCk.setAttribute("for", "auto-feed-cookie");
      ckLabelRow.appendChild(lblCk);
      if (isEdit && f.original && f.original.has_cookie) {
        ckLabelRow.appendChild(makeEl("span", "badge badge-ok", t("automation.cookieSavedBadge", null, "Cookie saved")));
      }
      const inpCk = document.createElement("input");
      inpCk.id = "auto-feed-cookie";
      inpCk.type = "password";
      inpCk.autocomplete = "off";
      inpCk.spellcheck = false;
      inpCk.setAttribute("data-auto-feed-cookie", "true");
      inpCk.value = f.cookie;
      inpCk.disabled = disabled || f.clearCookie;
      inpCk.placeholder = isEdit && f.original && f.original.has_cookie
        ? t("automation.feedCookieReplacePlaceholder", null, "Enter new cookie to replace saved cookie...")
        : "uid=...; pass=...";
      inpCk.addEventListener("input", () => {
        f.cookie = inpCk.value;
        f.error = null;
      });
      fCookie.append(ckLabelRow, inpCk);
      if (isEdit && f.original && f.original.has_cookie) {
        const clearCkLbl = makeEl("label", "opt-checkbox-label");
        const clearCk = document.createElement("input");
        clearCk.type = "checkbox";
        clearCk.setAttribute("data-auto-feed-clear-cookie", "true");
        clearCk.checked = f.clearCookie;
        clearCk.disabled = disabled;
        clearCk.addEventListener("change", () => {
          f.clearCookie = clearCk.checked;
          if (f.clearCookie) {
            f.cookie = "";
            inpCk.value = "";
          }
          inpCk.disabled = disabled || f.clearCookie;
        });
        clearCkLbl.append(clearCk, makeEl("span", "", t("automation.clearSavedCookie", null, "Clear saved cookie")));
        fCookie.appendChild(clearCkLbl);
      }

      // Custom Headers
      const fHdrs = makeEl("div", "field");
      const hdrLabelRow = makeEl("div", "auto-label-row");
      const lblHdr = makeEl("label", "", t("automation.feedHeadersLabel", null, "Custom Headers (optional)"));
      lblHdr.setAttribute("for", "auto-feed-headers");
      hdrLabelRow.appendChild(lblHdr);
      const savedHeaderKeys = isEdit && f.original && f.original.headers ? Object.keys(f.original.headers) : [];
      if (savedHeaderKeys.length > 0) {
        hdrLabelRow.appendChild(
          makeEl("span", "badge badge-muted", t("automation.savedHeadersCount", { count: savedHeaderKeys.length }, "{count} saved"))
        );
      }
      const taHdr = document.createElement("textarea");
      taHdr.id = "auto-feed-headers";
      taHdr.rows = 3;
      taHdr.spellcheck = false;
      taHdr.setAttribute("data-auto-feed-headers", "true");
      taHdr.value = f.headersText;
      taHdr.disabled = disabled || f.clearHeaders;
      taHdr.placeholder = savedHeaderKeys.length > 0
        ? t("automation.feedHeadersReplacePlaceholder", null, "Header-Name: value (leave blank to keep saved headers)")
        : t("detail.hotswap.headersPlaceholder", null, "Authorization: Bearer ...");
      taHdr.addEventListener("input", () => {
        f.headersText = taHdr.value;
        f.error = null;
      });
      fHdrs.append(hdrLabelRow, taHdr);
      if (savedHeaderKeys.length > 0) {
        const preview = makeEl("div", "auto-saved-headers");
        for (const hk of savedHeaderKeys.sort()) {
          preview.appendChild(makeEl("span", "badge badge-muted table-mono", hk + ": " + String(f.original.headers[hk] || "")));
        }
        fHdrs.appendChild(preview);
        const clearHdrLbl = makeEl("label", "opt-checkbox-label");
        const clearHdr = document.createElement("input");
        clearHdr.type = "checkbox";
        clearHdr.setAttribute("data-auto-feed-clear-headers", "true");
        clearHdr.checked = f.clearHeaders;
        clearHdr.disabled = disabled;
        clearHdr.addEventListener("change", () => {
          f.clearHeaders = clearHdr.checked;
          if (f.clearHeaders) {
            f.headersText = "";
            taHdr.value = "";
          }
          taHdr.disabled = disabled || f.clearHeaders;
        });
        clearHdrLbl.append(clearHdr, makeEl("span", "", t("automation.clearSavedHeaders", null, "Clear saved headers")));
        fHdrs.appendChild(clearHdrLbl);
      }

      grid.append(fName, fUrl, fInterval, fUA, fCat, fTags, fCookie, fHdrs);
      form.appendChild(grid);

      const toggles = makeEl("div", "auto-checkbox-row");
      const enLbl = makeEl("label", "opt-checkbox-label");
      const enChk = document.createElement("input");
      enChk.type = "checkbox";
      enChk.setAttribute("data-auto-feed-enabled", "true");
      enChk.checked = f.enabled;
      enChk.disabled = disabled;
      enChk.addEventListener("change", () => {
        f.enabled = enChk.checked;
      });
      enLbl.append(enChk, makeEl("span", "", t("automation.enabled", null, "Enabled")));

      const bfLbl = makeEl("label", "opt-checkbox-label");
      const bfChk = document.createElement("input");
      bfChk.type = "checkbox";
      bfChk.setAttribute("data-auto-feed-backfill", "true");
      bfChk.checked = f.backfill;
      bfChk.disabled = disabled;
      bfChk.addEventListener("change", () => {
        f.backfill = bfChk.checked;
      });
      bfLbl.append(bfChk, makeEl("span", "", t("automation.feedBackfillLabel", null, "Backfill existing items on first poll")));
      toggles.append(enLbl, bfLbl);
      form.appendChild(toggles);

      errEl = makeEl("div", "bt-bans-form-error" + (f.error ? "" : " hidden"), f.error ? renderErr(f.error) : "");
      errEl.setAttribute("role", "alert");
      form.appendChild(errEl);

      const footer = makeEl("div", "tax-form-footer");
      const btnCancel = makeEl("button", "btn btn-secondary btn-sm", t("automation.cancel", null, "Cancel"));
      btnCancel.type = "button";
      btnCancel.disabled = disabled;
      btnCancel.addEventListener("click", () => {
        st.feeds.form = makeDefaultFeedForm();
        requestRender();
      });
      const btnSubmit = makeEl(
        "button",
        "btn btn-primary btn-sm",
        disabled
          ? t("automation.saving", null, "Saving...")
          : isEdit
            ? t("automation.saveFeed", null, "Save Feed")
            : t("automation.createFeed", null, "Create Feed")
      );
      btnSubmit.type = "submit";
      btnSubmit.setAttribute("data-auto-feed-submit", "true");
      btnSubmit.disabled = disabled;
      footer.append(btnCancel, btnSubmit);
      form.appendChild(footer);

      return form;
    }

    function renderFeedsTab() {
      const wrap = makeEl("div", "auto-tab-panel");
      wrap.setAttribute("data-auto-panel", "feeds");
      wrap.setAttribute("role", "tabpanel");
      wrap.id = "auto-panel-feeds";
      wrap.setAttribute("aria-labelledby", "auto-tab-feeds");

      const banner = renderStatusBanner(st.feeds.status, st.feeds.error, () => loadFeeds(true));
      if (banner) {
        wrap.appendChild(banner);
        if (st.feeds.status !== PANEL_STATUS.ERROR) return wrap;
      }

      const topBar = makeEl("div", "auto-toolbar");
      const titleGroup = makeEl("div", "tax-subhead-group");
      titleGroup.appendChild(makeEl("h4", "tax-subhead-title", t("automation.feedsTitle", null, "RSS Feeds")));
      titleGroup.appendChild(makeEl("span", "badge badge-muted", String(st.feeds.items.length)));

      const actions = makeEl("div", "auto-toolbar-actions");
      const btnRefAll = makeEl(
        "button",
        "btn btn-secondary btn-sm",
        st.feeds.refreshingAll ? t("automation.refreshing", null, "Refreshing...") : t("automation.rssRefreshAll", null, "Refresh All")
      );
      btnRefAll.type = "button";
      btnRefAll.setAttribute("data-auto-rss-refresh-all", "true");
      btnRefAll.disabled = st.feeds.refreshingAll || Boolean(st.feeds.refreshingId) || st.feeds.mutating;
      btnRefAll.addEventListener("click", refreshAllFeeds);

      const btnNew = makeEl("button", "btn btn-primary btn-sm", t("automation.newFeedBtn", null, "+ New Feed"));
      btnNew.type = "button";
      btnNew.setAttribute("data-auto-feed-new", "true");
      btnNew.disabled = st.feeds.mutating;
      btnNew.addEventListener("click", openCreateFeedForm);

      actions.append(btnRefAll, btnNew);
      topBar.append(titleGroup, actions);
      wrap.appendChild(topBar);

      if (st.feeds.form.open) {
        wrap.appendChild(renderFeedFormCard());
      }

      if (st.feeds.status === PANEL_STATUS.LOADING && !st.feeds.loaded) {
        wrap.appendChild(makeEl("div", "settings-loading", t("automation.feedsLoading", null, "Loading RSS feeds...")));
        return wrap;
      }

      if (st.feeds.items.length === 0) {
        wrap.appendChild(
          makeEl("div", "settings-empty", t("automation.feedsEmpty", null, 'No RSS feeds configured yet. Click "+ New Feed" to add one.'))
        );
        return wrap;
      }

      const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
      const table = makeEl("table", "table auto-table");
      const thead = document.createElement("thead");
      const hr = document.createElement("tr");
      for (const col of [
        t("automation.colFeed", null, "Feed"),
        t("automation.colInterval", null, "Interval"),
        t("automation.colPollState", null, "Poll State"),
        t("automation.colItems", null, "Items"),
        t("automation.colActions", null, "Actions"),
      ]) {
        hr.appendChild(makeEl("th", "", col));
      }
      thead.appendChild(hr);

      const tbody = document.createElement("tbody");
      for (const feed of st.feeds.items) {
        const tr = document.createElement("tr");
        tr.setAttribute("data-auto-feed-row", String(feed.id || ""));

        const tdFeed = document.createElement("td");
        const stack = makeEl("div", "auto-cell-stack");
        const headRow = makeEl("div", "auto-badge-row");
        headRow.appendChild(makeEl("strong", "", String(feed.name || feed.id || "")));
        headRow.appendChild(
          makeEl(
            "span",
            feed.enabled ? "badge badge-ok" : "badge badge-muted",
            feed.enabled ? t("automation.enabled", null, "Enabled") : t("automation.disabled", null, "Disabled")
          )
        );
        if (feed.has_cookie) {
          headRow.appendChild(makeEl("span", "badge badge-active", t("automation.hasCookieBadge", null, "Cookie")));
        }
        if (feed.backfill) {
          headRow.appendChild(makeEl("span", "badge badge-muted", t("automation.backfillBadge", null, "Backfill")));
        }
        if (feed.default_category) {
          headRow.appendChild(makeEl("span", "chip task-cat-badge", String(feed.default_category)));
        }
        if (Array.isArray(feed.default_tags)) {
          for (const tg of feed.default_tags) {
            headRow.appendChild(makeEl("span", "chip task-tag-chip", "#" + String(tg)));
          }
        }
        stack.appendChild(headRow);
        const urlEl = makeEl("span", "table-mono auto-url-text", String(feed.url || ""));
        urlEl.title = String(feed.url || "");
        stack.appendChild(urlEl);
        tdFeed.appendChild(stack);

        const tdInterval = makeEl("td", "table-mono", feed.poll_interval ? String(feed.poll_interval) : t("automation.defaultLabel", null, "Default"));

        const tdState = document.createElement("td");
        const stStack = makeEl("div", "auto-cell-stack");
        stStack.appendChild(
          makeEl("span", "auto-muted-sm", t("automation.feedLastSuccess", { time: formatTimestamp(feed.last_success_at) }, "OK: {time}"))
        );
        if (feed.last_attempt_at && feed.last_attempt_at !== feed.last_success_at) {
          stStack.appendChild(
            makeEl("span", "auto-muted-sm", t("automation.feedLastAttempt", { time: formatTimestamp(feed.last_attempt_at) }, "Try: {time}"))
          );
        }
        if (feed.next_poll_at) {
          stStack.appendChild(
            makeEl("span", "auto-muted-sm", t("automation.feedNextPoll", { time: formatTimestamp(feed.next_poll_at) }, "Next: {time}"))
          );
        }
        if (feed.consecutive_failures > 0 || feed.last_error) {
          const errBadgeRow = makeEl("div", "auto-badge-row");
          if (feed.consecutive_failures > 0) {
            errBadgeRow.appendChild(
              makeEl(
                "span",
                "badge badge-err",
                t("automation.failuresBadge", { count: feed.consecutive_failures }, "{count} failure(s)")
              )
            );
          }
          if (feed.last_error) {
            const errMsg = makeEl("span", "auto-text-err auto-truncate", String(feed.last_error));
            errMsg.title = String(feed.last_error);
            errBadgeRow.appendChild(errMsg);
          }
          stStack.appendChild(errBadgeRow);
        }
        tdState.appendChild(stStack);

        const tdItems = makeEl("td", "table-num", String(feed.last_item_count || 0));

        const tdAct = makeEl("td", "tax-actions-cell");
        const isRef = st.feeds.refreshingId === feed.id;
        const btnRef = makeEl(
          "button",
          "btn btn-secondary btn-sm",
          isRef ? t("automation.refreshing", null, "Refreshing...") : t("automation.refresh", null, "Refresh")
        );
        btnRef.type = "button";
        btnRef.setAttribute("data-auto-feed-refresh", String(feed.id || ""));
        btnRef.disabled = st.feeds.refreshingAll || Boolean(st.feeds.refreshingId) || st.feeds.mutating;
        btnRef.addEventListener("click", () => refreshSingleFeed(feed));

        const btnEdit = makeEl("button", "btn btn-secondary btn-sm", t("automation.edit", null, "Edit"));
        btnEdit.type = "button";
        btnEdit.setAttribute("data-auto-feed-edit", String(feed.id || ""));
        btnEdit.disabled = st.feeds.mutating;
        btnEdit.addEventListener("click", () => openEditFeedForm(feed));

        const btnDel = makeEl("button", "btn btn-danger btn-sm", t("automation.delete", null, "Delete"));
        btnDel.type = "button";
        btnDel.setAttribute("data-auto-feed-delete", String(feed.id || ""));
        btnDel.disabled = st.feeds.mutating;
        btnDel.addEventListener("click", () => confirmAndDeleteFeed(feed));

        tdAct.append(btnRef, btnEdit, btnDel);
        tr.append(tdFeed, tdInterval, tdState, tdItems, tdAct);
        tbody.appendChild(tr);
      }

      table.append(thead, tbody);
      tableWrap.appendChild(table);
      wrap.appendChild(tableWrap);
      return wrap;
    }

    // ---- Render Sub-tab 3: RSS Rules + Dry-Run Panel ----

    function renderRuleFormCard() {
      const f = st.rules.form;
      const isEdit = f.mode === "edit";
      const disabled = st.rules.mutating;

      const form = makeEl("form", "tax-cat-form auto-form-card");
      form.noValidate = true;
      form.setAttribute("data-auto-rule-form", f.mode);

      let errEl = null;
      form.addEventListener("submit", (ev) => {
        ev.preventDefault();
        submitRuleForm(errEl);
      });

      const head = makeEl("div", "tax-subhead");
      head.appendChild(
        makeEl(
          "h4",
          "tax-subhead-title",
          isEdit
            ? t("automation.editRuleTitle", { name: f.original ? f.original.name : f.editId }, "Edit RSS Rule: {name}")
            : t("automation.newRuleTitle", null, "New RSS Rule")
        )
      );
      form.appendChild(head);

      const grid = makeEl("div", "tax-form-grid");

      // Name
      const fName = makeEl("div", "field");
      const lblName = makeEl("label", "", t("automation.ruleNameLabel", null, "Rule Name *"));
      lblName.setAttribute("for", "auto-rule-name");
      const inpName = document.createElement("input");
      inpName.id = "auto-rule-name";
      inpName.type = "text";
      inpName.required = true;
      inpName.setAttribute("data-auto-rule-name", "true");
      inpName.value = f.name;
      inpName.disabled = disabled;
      inpName.placeholder = t("automation.ruleNamePlaceholder", null, "e.g. Anime 1080p");
      inpName.addEventListener("input", () => {
        f.name = inpName.value;
        f.error = null;
      });
      fName.append(lblName, inpName);

      // Priority
      const fPrio = makeEl("div", "field");
      const lblPrio = makeEl("label", "", t("automation.rulePriorityLabel", null, "Priority (lower runs first)"));
      lblPrio.setAttribute("for", "auto-rule-priority");
      const inpPrio = document.createElement("input");
      inpPrio.id = "auto-rule-priority";
      inpPrio.type = "text";
      inpPrio.inputMode = "numeric";
      inpPrio.setAttribute("data-auto-rule-priority", "true");
      inpPrio.value = f.priority;
      inpPrio.disabled = disabled;
      inpPrio.addEventListener("input", () => {
        f.priority = inpPrio.value;
        f.error = null;
      });
      fPrio.append(lblPrio, inpPrio);

      // Include Regex
      const fInc = makeEl("div", "field");
      const lblInc = makeEl("label", "", t("automation.ruleIncludeLabel", null, "Include Regex (RE2)"));
      lblInc.setAttribute("for", "auto-rule-include");
      const inpInc = document.createElement("input");
      inpInc.id = "auto-rule-include";
      inpInc.type = "text";
      inpInc.spellcheck = false;
      inpInc.setAttribute("data-auto-rule-include", "true");
      inpInc.value = f.includeRegex;
      inpInc.disabled = disabled;
      inpInc.placeholder = "1080p|2160p";
      inpInc.addEventListener("input", () => {
        f.includeRegex = inpInc.value;
        f.error = null;
      });
      fInc.append(lblInc, inpInc);

      // Exclude Regex
      const fExc = makeEl("div", "field");
      const lblExc = makeEl("label", "", t("automation.ruleExcludeLabel", null, "Exclude Regex (RE2)"));
      lblExc.setAttribute("for", "auto-rule-exclude");
      const inpExc = document.createElement("input");
      inpExc.id = "auto-rule-exclude";
      inpExc.type = "text";
      inpExc.spellcheck = false;
      inpExc.setAttribute("data-auto-rule-exclude", "true");
      inpExc.value = f.excludeRegex;
      inpExc.disabled = disabled;
      inpExc.placeholder = "CAM|TS|Sample";
      inpExc.addEventListener("input", () => {
        f.excludeRegex = inpExc.value;
        f.error = null;
      });
      fExc.append(lblExc, inpExc);

      // Min Size
      const fMinSz = makeEl("div", "field");
      const lblMin = makeEl("label", "", t("automation.ruleMinSizeLabel", null, "Min Size (optional)"));
      lblMin.setAttribute("for", "auto-rule-min-size");
      const inpMin = document.createElement("input");
      inpMin.id = "auto-rule-min-size";
      inpMin.type = "text";
      inpMin.spellcheck = false;
      inpMin.setAttribute("data-auto-rule-min-size", "true");
      inpMin.value = f.minSizeText;
      inpMin.disabled = disabled;
      inpMin.placeholder = "e.g. 200M";
      inpMin.addEventListener("input", () => {
        f.minSizeText = inpMin.value;
        f.error = null;
      });
      fMinSz.append(lblMin, inpMin);

      // Max Size
      const fMaxSz = makeEl("div", "field");
      const lblMax = makeEl("label", "", t("automation.ruleMaxSizeLabel", null, "Max Size (optional)"));
      lblMax.setAttribute("for", "auto-rule-max-size");
      const inpMax = document.createElement("input");
      inpMax.id = "auto-rule-max-size";
      inpMax.type = "text";
      inpMax.spellcheck = false;
      inpMax.setAttribute("data-auto-rule-max-size", "true");
      inpMax.value = f.maxSizeText;
      inpMax.disabled = disabled;
      inpMax.placeholder = "e.g. 10G";
      inpMax.addEventListener("input", () => {
        f.maxSizeText = inpMax.value;
        f.error = null;
      });
      fMaxSz.append(lblMax, inpMax);

      // Episode Filter
      const fEp = makeEl("div", "field");
      const lblEp = makeEl("label", "", t("automation.ruleEpisodeFilterLabel", null, "Episode Filter"));
      lblEp.setAttribute("for", "auto-rule-episode-filter");
      const inpEp = document.createElement("input");
      inpEp.id = "auto-rule-episode-filter";
      inpEp.type = "text";
      inpEp.spellcheck = false;
      inpEp.setAttribute("data-auto-rule-episode-filter", "true");
      inpEp.value = f.episodeFilter;
      inpEp.disabled = disabled;
      inpEp.placeholder = "S01E01-S01E24 or 1-12;15;20-";
      inpEp.addEventListener("input", () => {
        f.episodeFilter = inpEp.value;
        f.error = null;
      });
      fEp.append(lblEp, inpEp);

      // Max downloads per poll
      const fMaxPoll = makeEl("div", "field");
      const lblMaxPoll = makeEl("label", "", t("automation.ruleMaxPerPollLabel", null, "Max Downloads / Poll (0 = unlimited)"));
      lblMaxPoll.setAttribute("for", "auto-rule-max-poll");
      const inpMaxPoll = document.createElement("input");
      inpMaxPoll.id = "auto-rule-max-poll";
      inpMaxPoll.type = "text";
      inpMaxPoll.inputMode = "numeric";
      inpMaxPoll.setAttribute("data-auto-rule-max-per-poll", "true");
      inpMaxPoll.value = f.maxDownloadsPerPoll;
      inpMaxPoll.disabled = disabled;
      inpMaxPoll.addEventListener("input", () => {
        f.maxDownloadsPerPoll = inpMaxPoll.value;
        f.error = null;
      });
      fMaxPoll.append(lblMaxPoll, inpMaxPoll);

      // Category (combobox via datalist so user can pick existing OR type a new name for auto_create_category)
      const fCat = makeEl("div", "field");
      const lblCat = makeEl("label", "", t("automation.ruleCategoryLabel", null, "Target Category"));
      lblCat.setAttribute("for", "auto-rule-category");
      const inpCat = document.createElement("input");
      inpCat.id = "auto-rule-category";
      inpCat.type = "text";
      inpCat.autocomplete = "off";
      inpCat.spellcheck = false;
      inpCat.setAttribute("list", "auto-rule-category-list");
      inpCat.setAttribute("data-auto-rule-category", "true");
      inpCat.disabled = disabled;
      inpCat.value = f.category;
      inpCat.placeholder = t("automation.categoryInheritFeed", null, "Inherit feed default / None");
      inpCat.addEventListener("input", () => {
        f.category = inpCat.value;
        f.error = null;
      });
      const catDatalist = document.createElement("datalist");
      catDatalist.id = "auto-rule-category-list";
      for (const catName of getCategoryOptions(f.category)) {
        const o = document.createElement("option");
        o.value = catName;
        catDatalist.appendChild(o);
      }
      fCat.append(lblCat, inpCat, catDatalist);

      // Tags
      const fTags = makeEl("div", "field");
      const lblTags = makeEl("label", "", t("automation.ruleTagsLabel", null, "Target Tags (comma-separated)"));
      lblTags.setAttribute("for", "auto-rule-tags");
      const inpTags = document.createElement("input");
      inpTags.id = "auto-rule-tags";
      inpTags.type = "text";
      inpTags.setAttribute("data-auto-rule-tags", "true");
      inpTags.value = f.tagsText;
      inpTags.disabled = disabled;
      inpTags.placeholder = "anime, hd";
      inpTags.addEventListener("input", () => {
        f.tagsText = inpTags.value;
        f.error = null;
      });
      fTags.append(lblTags, inpTags);

      // Save Dir
      const fSaveDir = makeEl("div", "field");
      const lblDir = makeEl("label", "", t("automation.ruleSaveDirLabel", null, "Save Directory Override (optional)"));
      lblDir.setAttribute("for", "auto-rule-save-dir");
      const inpDir = document.createElement("input");
      inpDir.id = "auto-rule-save-dir";
      inpDir.type = "text";
      inpDir.spellcheck = false;
      inpDir.setAttribute("data-auto-rule-save-dir", "true");
      inpDir.value = f.saveDir;
      inpDir.disabled = disabled;
      inpDir.placeholder = "/downloads/anime";
      inpDir.addEventListener("input", () => {
        f.saveDir = inpDir.value;
        f.error = null;
      });
      fSaveDir.append(lblDir, inpDir);

      // Match Fields
      const fMatchFields = makeEl("div", "field");
      fMatchFields.appendChild(makeEl("span", "bt-bans-field-label", t("automation.ruleMatchFieldsLabel", null, "Match Fields")));
      const mfRow = makeEl("div", "auto-checkbox-row");
      for (const mf of MATCH_FIELD_OPTIONS) {
        const lbl = makeEl("label", "opt-checkbox-label");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = f.matchFields.includes(mf);
        cb.disabled = disabled;
        cb.addEventListener("change", () => {
          const next = new Set(f.matchFields);
          if (cb.checked) next.add(mf);
          else next.delete(mf);
          f.matchFields = Array.from(next);
        });
        lbl.append(cb, makeEl("span", "", t("automation.matchField." + mf, null, mf)));
        mfRow.appendChild(lbl);
      }
      fMatchFields.appendChild(mfRow);

      grid.append(fName, fPrio, fInc, fExc, fMinSz, fMaxSz, fEp, fMaxPoll, fCat, fTags, fSaveDir, fMatchFields);
      form.appendChild(grid);

      // Feed scope checkboxes
      if (st.feeds.items.length > 0) {
        const scopeBox = makeEl("div", "field");
        scopeBox.appendChild(
          makeEl("span", "bt-bans-field-label", t("automation.ruleFeedsScopeLabel", null, "Apply to Feeds (leave all unchecked for all feeds)"))
        );
        const scopeRow = makeEl("div", "auto-checkbox-row");
        for (const feed of st.feeds.items) {
          const fid = String(feed.id || "");
          const lbl = makeEl("label", "opt-checkbox-label");
          const cb = document.createElement("input");
          cb.type = "checkbox";
          cb.checked = f.feedIds.includes(fid);
          cb.disabled = disabled;
          cb.addEventListener("change", () => {
            const next = new Set(f.feedIds);
            if (cb.checked) next.add(fid);
            else next.delete(fid);
            f.feedIds = Array.from(next);
          });
          lbl.append(cb, makeEl("span", "", String(feed.name || fid)));
          scopeRow.appendChild(lbl);
        }
        scopeBox.appendChild(scopeRow);
        form.appendChild(scopeBox);
      }

      // Boolean switches
      const switches = makeEl("div", "auto-checkbox-row");
      for (const sw of [
        { key: "enabled", attr: "data-auto-rule-enabled", label: t("automation.enabled", null, "Enabled") },
        { key: "smartEpisode", attr: "data-auto-rule-smart-episode", label: t("automation.smartEpisodeLabel", null, "Smart Episode Dedup") },
        { key: "caseSensitive", attr: "data-auto-rule-case-sensitive", label: t("automation.caseSensitiveLabel", null, "Case-Sensitive Regex") },
        { key: "autoCreateCategory", attr: "data-auto-rule-auto-create-cat", label: t("automation.autoCreateCatLabel", null, "Auto-Create Missing Category") },
        { key: "paused", attr: "data-auto-rule-paused", label: t("automation.addPaused", null, "Add Paused") },
        { key: "stopOnMatch", attr: "data-auto-rule-stop-on-match", label: t("automation.stopOnMatchLabel", null, "Stop on Match") },
      ]) {
        const lbl = makeEl("label", "opt-checkbox-label");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.setAttribute(sw.attr, "true");
        cb.checked = Boolean(f[sw.key]);
        cb.disabled = disabled;
        cb.addEventListener("change", () => {
          f[sw.key] = cb.checked;
        });
        lbl.append(cb, makeEl("span", "", sw.label));
        switches.appendChild(lbl);
      }
      form.appendChild(switches);

      errEl = makeEl("div", "bt-bans-form-error" + (f.error ? "" : " hidden"), f.error ? renderErr(f.error) : "");
      errEl.setAttribute("role", "alert");
      form.appendChild(errEl);

      const footer = makeEl("div", "tax-form-footer");
      const btnTestDraft = makeEl("button", "btn btn-secondary btn-sm", t("automation.testDraftBtn", null, "Test Draft"));
      btnTestDraft.type = "button";
      btnTestDraft.setAttribute("data-auto-rule-test-draft", "true");
      btnTestDraft.disabled = disabled;
      btnTestDraft.addEventListener("click", () => openDryRun({ ruleSource: "draft" }));

      const btnCancel = makeEl("button", "btn btn-secondary btn-sm", t("automation.cancel", null, "Cancel"));
      btnCancel.type = "button";
      btnCancel.disabled = disabled;
      btnCancel.addEventListener("click", () => {
        st.rules.form = makeDefaultRuleForm();
        requestRender();
      });

      const btnSubmit = makeEl(
        "button",
        "btn btn-primary btn-sm",
        disabled
          ? t("automation.saving", null, "Saving...")
          : isEdit
            ? t("automation.saveRule", null, "Save Rule")
            : t("automation.createRule", null, "Create Rule")
      );
      btnSubmit.type = "submit";
      btnSubmit.setAttribute("data-auto-rule-submit", "true");
      btnSubmit.disabled = disabled;

      footer.append(btnTestDraft, btnCancel, btnSubmit);
      form.appendChild(footer);

      return form;
    }

    function renderDryRunPanel() {
      const dr = st.rules.dryRun;
      const panel = makeEl("div", "auto-dryrun-panel");
      panel.setAttribute("data-auto-dryrun-panel", "true");

      const head = makeEl("div", "tax-subhead");
      const headLeft = makeEl("div", "tax-subhead-group");
      headLeft.appendChild(makeEl("h4", "tax-subhead-title", t("automation.dryRunTitle", null, "Test Rule (Dry-Run Preview)")));
      headLeft.appendChild(makeEl("span", "badge badge-active", t("automation.dryRunReadOnlyBadge", null, "No downloads added")));

      const btnClose = makeEl("button", "btn btn-secondary btn-sm", t("common.close", null, "Close"));
      btnClose.type = "button";
      btnClose.addEventListener("click", () => {
        dr.open = false;
        requestRender();
      });
      head.append(headLeft, btnClose);
      panel.appendChild(head);

      const controls = makeEl("div", "tax-form-grid");

      // Rule source selector
      const ruleSrcField = makeEl("div", "field");
      const lblRuleSrc = makeEl("label", "", t("automation.dryRunRuleSourceLabel", null, "Rule to Evaluate"));
      lblRuleSrc.setAttribute("for", "auto-dryrun-rule-src");
      const selRuleSrc = document.createElement("select");
      selRuleSrc.id = "auto-dryrun-rule-src";
      selRuleSrc.className = "select-control";
      selRuleSrc.setAttribute("data-auto-dryrun-rule-source", "true");
      for (const opt of [
        { value: "saved", label: t("automation.dryRunSavedRule", null, "Saved Rule") },
        { value: "draft", label: st.rules.form.open ? t("automation.dryRunOpenDraft", null, "Current Unsaved Form Draft") : t("automation.dryRunQuickDraft", null, "Ad-hoc Draft Rule") },
      ]) {
        const o = document.createElement("option");
        o.value = opt.value;
        o.textContent = opt.label;
        selRuleSrc.appendChild(o);
      }
      selRuleSrc.value = dr.ruleSource;
      selRuleSrc.addEventListener("change", () => {
        dr.ruleSource = selRuleSrc.value;
        dr.error = null;
        requestRender();
      });
      ruleSrcField.append(lblRuleSrc, selRuleSrc);

      // Input source selector
      const inputSrcField = makeEl("div", "field");
      const lblInputSrc = makeEl("label", "", t("automation.dryRunInputSourceLabel", null, "Test Against"));
      lblInputSrc.setAttribute("for", "auto-dryrun-input-src");
      const selInputSrc = document.createElement("select");
      selInputSrc.id = "auto-dryrun-input-src";
      selInputSrc.className = "select-control";
      selInputSrc.setAttribute("data-auto-dryrun-input-source", "true");
      for (const opt of [
        { value: "samples", label: t("automation.dryRunSamples", null, "Sample Titles (Paste Below)") },
        { value: "feed", label: t("automation.dryRunLiveFeed", null, "Live RSS Feed") },
      ]) {
        const o = document.createElement("option");
        o.value = opt.value;
        o.textContent = opt.label;
        selInputSrc.appendChild(o);
      }
      selInputSrc.value = dr.inputSource;
      selInputSrc.addEventListener("change", () => {
        dr.inputSource = selInputSrc.value;
        dr.error = null;
        requestRender();
      });
      inputSrcField.append(lblInputSrc, selInputSrc);
      controls.append(ruleSrcField, inputSrcField);

      // Saved rule dropdown OR draft hint/fields
      if (dr.ruleSource === "saved") {
        const savedField = makeEl("div", "field");
        const lbl = makeEl("label", "", t("automation.dryRunSelectRuleLabel", null, "Saved Rule"));
        lbl.setAttribute("for", "auto-dryrun-rule-id");
        const sel = document.createElement("select");
        sel.id = "auto-dryrun-rule-id";
        sel.className = "select-control";
        sel.setAttribute("data-auto-dryrun-rule-id", "true");
        const placeholderOpt = document.createElement("option");
        placeholderOpt.value = "";
        placeholderOpt.textContent = t("automation.selectRulePlaceholder", null, "-- Select a rule --");
        sel.appendChild(placeholderOpt);
        for (const r of st.rules.items) {
          const o = document.createElement("option");
          o.value = String(r.id || "");
          o.textContent = String(r.name || r.id || "");
          sel.appendChild(o);
        }
        sel.value = dr.ruleId;
        sel.addEventListener("change", () => {
          dr.ruleId = sel.value;
          dr.error = null;
        });
        savedField.append(lbl, sel);
        controls.appendChild(savedField);
      } else if (st.rules.form.open) {
        const hint = makeEl(
          "div",
          "settings-notice settings-notice--info",
          t(
            "automation.dryRunUsingFormHint",
            null,
            "Testing the unsaved draft currently open in the rule editor above."
          )
        );
        controls.appendChild(hint);
      }

      if (dr.inputSource === "feed") {
        const feedField = makeEl("div", "field");
        const lbl = makeEl("label", "", t("automation.dryRunFeedLabel", null, "RSS Feed"));
        lbl.setAttribute("for", "auto-dryrun-feed-id");
        const sel = document.createElement("select");
        sel.id = "auto-dryrun-feed-id";
        sel.className = "select-control";
        sel.setAttribute("data-auto-dryrun-feed-id", "true");
        const placeholderOpt = document.createElement("option");
        placeholderOpt.value = "";
        placeholderOpt.textContent = t("automation.selectFeedPlaceholder", null, "-- Select a feed --");
        sel.appendChild(placeholderOpt);
        for (const f of st.feeds.items) {
          const o = document.createElement("option");
          o.value = String(f.id || "");
          o.textContent = String(f.name || f.id || "");
          sel.appendChild(o);
        }
        sel.value = dr.feedId;
        sel.addEventListener("change", () => {
          dr.feedId = sel.value;
          dr.error = null;
        });
        feedField.append(lbl, sel);
        controls.appendChild(feedField);
      }

      panel.appendChild(controls);

      // Ad-hoc draft inputs when rule form is not open
      if (dr.ruleSource === "draft" && !st.rules.form.open) {
        const draftGrid = makeEl("div", "tax-form-grid");

        const incF = makeEl("div", "field");
        const lblInc = makeEl("label", "", t("automation.ruleIncludeLabel", null, "Include Regex (RE2)"));
        const inpInc = document.createElement("input");
        inpInc.type = "text";
        inpInc.spellcheck = false;
        inpInc.value = dr.draftInclude;
        inpInc.placeholder = "1080p|S\\d+E\\d+";
        inpInc.addEventListener("input", () => {
          dr.draftInclude = inpInc.value;
        });
        incF.append(lblInc, inpInc);

        const excF = makeEl("div", "field");
        const lblExc = makeEl("label", "", t("automation.ruleExcludeLabel", null, "Exclude Regex (RE2)"));
        const inpExc = document.createElement("input");
        inpExc.type = "text";
        inpExc.spellcheck = false;
        inpExc.value = dr.draftExclude;
        inpExc.placeholder = "CAM|Sample";
        inpExc.addEventListener("input", () => {
          dr.draftExclude = inpExc.value;
        });
        excF.append(lblExc, inpExc);

        const epF = makeEl("div", "field");
        const lblEp = makeEl("label", "", t("automation.ruleEpisodeFilterLabel", null, "Episode Filter"));
        const inpEp = document.createElement("input");
        inpEp.type = "text";
        inpEp.spellcheck = false;
        inpEp.value = dr.draftEpisodeFilter;
        inpEp.placeholder = "S01E01-S01E24";
        inpEp.addEventListener("input", () => {
          dr.draftEpisodeFilter = inpEp.value;
        });
        epF.append(lblEp, inpEp);

        const minF = makeEl("div", "field");
        const lblMin = makeEl("label", "", t("automation.ruleMinSizeLabel", null, "Min Size (optional)"));
        const inpMin = document.createElement("input");
        inpMin.type = "text";
        inpMin.spellcheck = false;
        inpMin.value = dr.draftMinSize;
        inpMin.placeholder = "e.g. 200M";
        inpMin.addEventListener("input", () => {
          dr.draftMinSize = inpMin.value;
        });
        minF.append(lblMin, inpMin);

        const maxF = makeEl("div", "field");
        const lblMax = makeEl("label", "", t("automation.ruleMaxSizeLabel", null, "Max Size (optional)"));
        const inpMax = document.createElement("input");
        inpMax.type = "text";
        inpMax.spellcheck = false;
        inpMax.value = dr.draftMaxSize;
        inpMax.placeholder = "e.g. 10G";
        inpMax.addEventListener("input", () => {
          dr.draftMaxSize = inpMax.value;
        });
        maxF.append(lblMax, inpMax);

        const swWrap = makeEl("div", "auto-checkbox-row");
        const seLbl = makeEl("label", "opt-checkbox-label");
        const seCb = document.createElement("input");
        seCb.type = "checkbox";
        seCb.checked = dr.draftSmartEpisode;
        seCb.addEventListener("change", () => {
          dr.draftSmartEpisode = seCb.checked;
        });
        seLbl.append(seCb, makeEl("span", "", t("automation.smartEpisodeLabel", null, "Smart Episode Dedup")));

        const csLbl = makeEl("label", "opt-checkbox-label");
        const csCb = document.createElement("input");
        csCb.type = "checkbox";
        csCb.checked = dr.draftCaseSensitive;
        csCb.addEventListener("change", () => {
          dr.draftCaseSensitive = csCb.checked;
        });
        csLbl.append(csCb, makeEl("span", "", t("automation.caseSensitiveLabel", null, "Case-Sensitive Regex")));
        swWrap.append(seLbl, csLbl);

        draftGrid.append(incF, excF, epF, minF, maxF, swWrap);
        panel.appendChild(draftGrid);
      }

      if (dr.inputSource === "samples") {
        const sampField = makeEl("div", "field");
        const lbl = makeEl("label", "", t("automation.dryRunSamplesLabel", null, "Sample Items (one title per line; optional '| size' suffix)"));
        lbl.setAttribute("for", "auto-dryrun-samples");
        const ta = document.createElement("textarea");
        ta.id = "auto-dryrun-samples";
        ta.rows = 4;
        ta.spellcheck = false;
        ta.setAttribute("data-auto-dryrun-samples", "true");
        ta.value = dr.samplesText;
        ta.placeholder = "[SubGroup] Show S01E01 1080p.mkv | 1.2G\n[SubGroup] Show S01E02 720p CAM.mkv | 600M";
        ta.addEventListener("input", () => {
          dr.samplesText = ta.value;
          dr.error = null;
        });
        sampField.append(lbl, ta);
        panel.appendChild(sampField);
      }

      const errEl = makeEl("div", "bt-bans-form-error" + (dr.error ? "" : " hidden"), dr.error ? renderErr(dr.error) : "");
      errEl.setAttribute("role", "alert");
      panel.appendChild(errEl);

      const actRow = makeEl("div", "auto-toolbar-actions");
      const btnRun = makeEl(
        "button",
        "btn btn-primary btn-sm",
        dr.loading ? t("automation.dryRunRunning", null, "Testing...") : t("automation.dryRunRunBtn", null, "Run Dry-Run")
      );
      btnRun.type = "button";
      btnRun.setAttribute("data-auto-dryrun-submit", "true");
      btnRun.disabled = dr.loading;
      btnRun.addEventListener("click", () => runDryRunTest(errEl));
      actRow.appendChild(btnRun);
      panel.appendChild(actRow);

      if (dr.result) {
        const resBox = makeEl("div", "auto-dryrun-results");
        resBox.setAttribute("data-auto-dryrun-results", "true");
        resBox.appendChild(
          makeEl(
            "div",
            "auto-dryrun-summary",
            t(
              "automation.dryRunSummary",
              { matched: Number(dr.result.matched_items || 0), total: Number(dr.result.total_items || 0) },
              "Matched {matched} of {total} item(s)"
            )
          )
        );
        const items = Array.isArray(dr.result.items) ? dr.result.items : [];
        if (items.length === 0) {
          resBox.appendChild(makeEl("div", "settings-empty", t("automation.dryRunNoItems", null, "No items returned for evaluation.")));
        } else {
          const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
          const table = makeEl("table", "table auto-table");
          const thead = document.createElement("thead");
          const hr = document.createElement("tr");
          for (const col of [
            t("automation.colVerdict", null, "Verdict"),
            t("automation.colTitle", null, "Title"),
            t("automation.colReason", null, "Reason"),
            t("automation.colEpisodes", null, "Episodes"),
            t("automation.colDedup", null, "Dedup"),
            t("automation.colTarget", null, "Target"),
          ]) {
            hr.appendChild(makeEl("th", "", col));
          }
          thead.appendChild(hr);

          const tbody = document.createElement("tbody");
          for (const item of items) {
            const tr = document.createElement("tr");

            const tdV = document.createElement("td");
            tdV.appendChild(
              makeEl(
                "span",
                item.matched ? "badge badge-ok" : "badge badge-muted",
                item.matched ? t("automation.verdictMatched", null, "Matched") : t("automation.verdictExcluded", null, "Excluded")
              )
            );
            tr.appendChild(tdV);

            const tdTitle = document.createElement("td");
            const tStack = makeEl("div", "auto-cell-stack");
            tStack.appendChild(makeEl("span", "", String(item.title || "")));
            const tMeta = makeEl("div", "auto-badge-row");
            if (item.size_bytes > 0) {
              tMeta.appendChild(makeEl("span", "auto-muted-sm", formatBytes(item.size_bytes)));
            }
            if (item.download_url_redacted) {
              const uEl = makeEl("span", "table-mono auto-url-text", String(item.download_url_redacted));
              uEl.title = String(item.download_url_redacted);
              tMeta.appendChild(uEl);
            }
            if (tMeta.children.length > 0) tStack.appendChild(tMeta);
            tdTitle.appendChild(tStack);
            tr.appendChild(tdTitle);

            tr.appendChild(makeEl("td", "auto-muted-sm", item.reason ? String(item.reason) : "--"));

            const tdEp = document.createElement("td");
            const eps = Array.isArray(item.episode_keys) ? item.episode_keys : [];
            if (eps.length === 0) {
              tdEp.appendChild(makeEl("span", "tax-muted-val", "--"));
            } else {
              const epRow = makeEl("div", "auto-badge-row");
              for (const ek of eps) {
                epRow.appendChild(makeEl("span", "badge badge-active table-mono", String(ek)));
              }
              tdEp.appendChild(epRow);
            }
            tr.appendChild(tdEp);

            const tdDedup = document.createElement("td");
            if (item.dedup_status) {
              tdDedup.appendChild(makeEl("span", "badge badge-warn", String(item.dedup_status)));
            } else {
              tdDedup.appendChild(makeEl("span", "tax-muted-val", "--"));
            }
            tr.appendChild(tdDedup);

            const tdTarget = document.createElement("td");
            const tgtRow = makeEl("div", "auto-badge-row");
            if (item.category) {
              tgtRow.appendChild(makeEl("span", "chip task-cat-badge", String(item.category)));
            }
            if (Array.isArray(item.tags)) {
              for (const tg of item.tags) {
                tgtRow.appendChild(makeEl("span", "chip task-tag-chip", "#" + String(tg)));
              }
            }
            if (tgtRow.children.length === 0) {
              tdTarget.appendChild(makeEl("span", "tax-muted-val", "--"));
            } else {
              tdTarget.appendChild(tgtRow);
            }
            tr.appendChild(tdTarget);

            tbody.appendChild(tr);
          }

          table.append(thead, tbody);
          tableWrap.appendChild(table);
          resBox.appendChild(tableWrap);
        }
        panel.appendChild(resBox);
      }

      return panel;
    }

    function renderRulesTab() {
      const wrap = makeEl("div", "auto-tab-panel");
      wrap.setAttribute("data-auto-panel", "rules");
      wrap.setAttribute("role", "tabpanel");
      wrap.id = "auto-panel-rules";
      wrap.setAttribute("aria-labelledby", "auto-tab-rules");

      const banner = renderStatusBanner(st.rules.status, st.rules.error, () => loadRules(true));
      if (banner) {
        wrap.appendChild(banner);
        if (st.rules.status !== PANEL_STATUS.ERROR) return wrap;
      }

      const topBar = makeEl("div", "auto-toolbar");
      const titleGroup = makeEl("div", "tax-subhead-group");
      titleGroup.appendChild(makeEl("h4", "tax-subhead-title", t("automation.rulesTitle", null, "RSS Rules")));
      titleGroup.appendChild(makeEl("span", "badge badge-muted", String(st.rules.items.length)));

      const actions = makeEl("div", "auto-toolbar-actions");
      const btnDryRun = makeEl("button", "btn btn-secondary btn-sm", t("automation.testRuleBtn", null, "Test Rule"));
      btnDryRun.type = "button";
      btnDryRun.setAttribute("data-auto-rule-test-open", "true");
      btnDryRun.addEventListener("click", () => {
        openDryRun({ ruleSource: st.rules.items.length > 0 ? "saved" : "draft" });
      });

      const btnNew = makeEl("button", "btn btn-primary btn-sm", t("automation.newRuleBtn", null, "+ New Rule"));
      btnNew.type = "button";
      btnNew.setAttribute("data-auto-rule-new", "true");
      btnNew.disabled = st.rules.mutating;
      btnNew.addEventListener("click", openCreateRuleForm);

      actions.append(btnDryRun, btnNew);
      topBar.append(titleGroup, actions);
      wrap.appendChild(topBar);

      if (st.rules.form.open) {
        wrap.appendChild(renderRuleFormCard());
      }

      if (st.rules.dryRun.open) {
        wrap.appendChild(renderDryRunPanel());
      }

      if (st.rules.status === PANEL_STATUS.LOADING && !st.rules.loaded) {
        wrap.appendChild(makeEl("div", "settings-loading", t("automation.rulesLoading", null, "Loading RSS rules...")));
        return wrap;
      }

      if (st.rules.items.length === 0) {
        wrap.appendChild(
          makeEl("div", "settings-empty", t("automation.rulesEmpty", null, 'No RSS rules configured yet. Click "+ New Rule" to create a filter rule.'))
        );
        return wrap;
      }

      const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
      const table = makeEl("table", "table auto-table");
      const thead = document.createElement("thead");
      const hr = document.createElement("tr");
      for (const col of [
        t("automation.colPriority", null, "Prio"),
        t("automation.colRule", null, "Rule"),
        t("automation.colMatching", null, "Matching"),
        t("automation.colTarget", null, "Target"),
        t("automation.colMatched", null, "Matched"),
        t("automation.colActions", null, "Actions"),
      ]) {
        hr.appendChild(makeEl("th", "", col));
      }
      thead.appendChild(hr);

      const tbody = document.createElement("tbody");
      for (const rule of st.rules.items) {
        const tr = document.createElement("tr");
        tr.setAttribute("data-auto-rule-row", String(rule.id || ""));

        tr.appendChild(makeEl("td", "table-num table-mono", String(rule.priority ?? 100)));

        const tdRule = document.createElement("td");
        const rStack = makeEl("div", "auto-cell-stack");
        const rHead = makeEl("div", "auto-badge-row");
        rHead.appendChild(makeEl("strong", "", String(rule.name || rule.id || "")));
        rHead.appendChild(
          makeEl(
            "span",
            rule.enabled ? "badge badge-ok" : "badge badge-muted",
            rule.enabled ? t("automation.enabled", null, "Enabled") : t("automation.disabled", null, "Disabled")
          )
        );
        if (rule.smart_episode) {
          rHead.appendChild(makeEl("span", "badge badge-active", t("automation.smartEpisodeBadge", null, "Smart Ep")));
        }
        if (rule.paused) {
          rHead.appendChild(makeEl("span", "badge badge-warn", t("automation.addPaused", null, "Paused")));
        }
        if (rule.stop_on_match) {
          rHead.appendChild(makeEl("span", "badge badge-muted", t("automation.stopOnMatchBadge", null, "Stop")));
        }
        rStack.appendChild(rHead);
        const fids = Array.isArray(rule.feed_ids) ? rule.feed_ids : [];
        if (fids.length > 0) {
          rStack.appendChild(
            makeEl(
              "span",
              "auto-muted-sm",
              t("automation.ruleScopeFeeds", { feeds: fids.map(resolveFeedName).join(", ") }, "Feeds: {feeds}")
            )
          );
        } else {
          rStack.appendChild(makeEl("span", "auto-muted-sm", t("automation.ruleScopeAll", null, "All Feeds")));
        }
        tdRule.appendChild(rStack);

        const tdMatch = document.createElement("td");
        const mStack = makeEl("div", "auto-cell-stack");
        if (rule.include_regex) {
          mStack.appendChild(makeEl("span", "table-mono auto-regex-inc", "+ " + String(rule.include_regex)));
        }
        if (rule.exclude_regex) {
          mStack.appendChild(makeEl("span", "table-mono auto-regex-exc", "- " + String(rule.exclude_regex)));
        }
        const mMeta = makeEl("div", "auto-badge-row");
        if (rule.min_size_bytes > 0 || rule.max_size_bytes > 0) {
          const minStr = rule.min_size_bytes > 0 ? formatBytes(rule.min_size_bytes) : "0";
          const maxStr = rule.max_size_bytes > 0 ? formatBytes(rule.max_size_bytes) : "\u221E";
          mMeta.appendChild(makeEl("span", "badge badge-muted", minStr + " - " + maxStr));
        }
        if (rule.episode_filter) {
          mMeta.appendChild(makeEl("span", "badge badge-active table-mono", String(rule.episode_filter)));
        }
        if (mMeta.children.length > 0) mStack.appendChild(mMeta);
        if (mStack.children.length === 0) {
          mStack.appendChild(makeEl("span", "tax-muted-val", t("automation.matchAllItems", null, "Match all")));
        }
        tdMatch.appendChild(mStack);

        const tdTarget = document.createElement("td");
        const tgtRow = makeEl("div", "auto-badge-row");
        if (rule.category) {
          tgtRow.appendChild(makeEl("span", "chip task-cat-badge", String(rule.category)));
        }
        if (Array.isArray(rule.tags)) {
          for (const tg of rule.tags) {
            tgtRow.appendChild(makeEl("span", "chip task-tag-chip", "#" + String(tg)));
          }
        }
        if (rule.max_downloads_per_poll > 0) {
          tgtRow.appendChild(
            makeEl("span", "badge badge-muted", t("automation.maxPerPollBadge", { max: rule.max_downloads_per_poll }, "Max {max}/poll"))
          );
        }
        if (tgtRow.children.length === 0) {
          tdTarget.appendChild(makeEl("span", "tax-muted-val", "--"));
        } else {
          tdTarget.appendChild(tgtRow);
        }

        const tdMatched = document.createElement("td");
        const cntStack = makeEl("div", "auto-cell-stack");
        cntStack.appendChild(makeEl("span", "table-num", String(rule.matched_count || 0)));
        if (rule.last_matched_at) {
          cntStack.appendChild(makeEl("span", "auto-muted-sm", formatTimestamp(rule.last_matched_at)));
        }
        tdMatched.appendChild(cntStack);

        const tdAct = makeEl("td", "tax-actions-cell");
        const btnTest = makeEl("button", "btn btn-secondary btn-sm", t("automation.testBtn", null, "Test"));
        btnTest.type = "button";
        btnTest.setAttribute("data-auto-rule-test", String(rule.id || ""));
        btnTest.addEventListener("click", () => openDryRun({ ruleSource: "saved", ruleId: String(rule.id || "") }));

        const btnEdit = makeEl("button", "btn btn-secondary btn-sm", t("automation.edit", null, "Edit"));
        btnEdit.type = "button";
        btnEdit.setAttribute("data-auto-rule-edit", String(rule.id || ""));
        btnEdit.disabled = st.rules.mutating;
        btnEdit.addEventListener("click", () => openEditRuleForm(rule));

        const btnReset = makeEl("button", "btn btn-secondary btn-sm", t("automation.resetEpisodesBtn", null, "Reset Ep"));
        btnReset.type = "button";
        btnReset.setAttribute("data-auto-rule-reset-ep", String(rule.id || ""));
        btnReset.disabled = st.rules.mutating;
        btnReset.title = t("automation.resetEpisodesTitle", null, "Reset Smart Episodes");
        btnReset.addEventListener("click", () => confirmAndResetEpisodes(rule));

        const btnDel = makeEl("button", "btn btn-danger btn-sm", t("automation.delete", null, "Delete"));
        btnDel.type = "button";
        btnDel.setAttribute("data-auto-rule-delete", String(rule.id || ""));
        btnDel.disabled = st.rules.mutating;
        btnDel.addEventListener("click", () => confirmAndDeleteRule(rule));

        tdAct.append(btnTest, btnEdit, btnReset, btnDel);
        tr.append(tdRule, tdMatch, tdTarget, tdMatched, tdAct);
        tbody.appendChild(tr);
      }

      table.append(thead, tbody);
      tableWrap.appendChild(table);
      wrap.appendChild(tableWrap);
      return wrap;
    }

    // ---- Render Sub-tab 4: RSS Activity ----

    function renderActivityTab() {
      const wrap = makeEl("div", "auto-tab-panel");
      wrap.setAttribute("data-auto-panel", "activity");
      wrap.setAttribute("role", "tabpanel");
      wrap.id = "auto-panel-activity";
      wrap.setAttribute("aria-labelledby", "auto-tab-activity");

      const banner = renderStatusBanner(st.activity.status, st.activity.error, () => loadActivity(true));
      if (banner) {
        wrap.appendChild(banner);
        if (st.activity.status !== PANEL_STATUS.ERROR) return wrap;
      }

      const filterForm = makeEl("form", "auto-filter-bar auto-activity-filters");
      filterForm.addEventListener("submit", (ev) => {
        ev.preventDefault();
        st.activity.offset = 0;
        loadActivity(true);
      });

      const feedSel = document.createElement("select");
      feedSel.className = "select-control";
      feedSel.setAttribute("data-auto-activity-feed", "true");
      feedSel.setAttribute("aria-label", t("automation.filterFeedAria", null, "Filter by RSS feed"));
      const optAllFeed = document.createElement("option");
      optAllFeed.value = "";
      optAllFeed.textContent = t("automation.allFeeds", null, "All Feeds");
      feedSel.appendChild(optAllFeed);
      for (const f of st.feeds.items) {
        const o = document.createElement("option");
        o.value = String(f.id || "");
        o.textContent = String(f.name || f.id || "");
        feedSel.appendChild(o);
      }
      feedSel.value = st.activity.feedId;
      feedSel.addEventListener("change", () => {
        st.activity.feedId = feedSel.value;
        st.activity.offset = 0;
        loadActivity(true);
      });

      const ruleSel = document.createElement("select");
      ruleSel.className = "select-control";
      ruleSel.setAttribute("data-auto-activity-rule", "true");
      ruleSel.setAttribute("aria-label", t("automation.filterRuleAria", null, "Filter by RSS rule"));
      const optAllRule = document.createElement("option");
      optAllRule.value = "";
      optAllRule.textContent = t("automation.allRules", null, "All Rules");
      ruleSel.appendChild(optAllRule);
      for (const r of st.rules.items) {
        const o = document.createElement("option");
        o.value = String(r.id || "");
        o.textContent = String(r.name || r.id || "");
        ruleSel.appendChild(o);
      }
      ruleSel.value = st.activity.ruleId;
      ruleSel.addEventListener("change", () => {
        st.activity.ruleId = ruleSel.value;
        st.activity.offset = 0;
        loadActivity(true);
      });

      const statusSel = document.createElement("select");
      statusSel.className = "select-control";
      statusSel.setAttribute("data-auto-activity-status", "true");
      statusSel.setAttribute("aria-label", t("automation.filterStatusAria", null, "Filter by status"));
      const optAllSt = document.createElement("option");
      optAllSt.value = "";
      optAllSt.textContent = t("automation.allStatuses", null, "All Statuses");
      statusSel.appendChild(optAllSt);
      for (const s of RSS_ITEM_STATUSES) {
        const o = document.createElement("option");
        o.value = s;
        o.textContent = t("automation.rssStatus." + s, null, s);
        statusSel.appendChild(o);
      }
      statusSel.value = st.activity.filterStatus;
      statusSel.addEventListener("change", () => {
        st.activity.filterStatus = statusSel.value;
        st.activity.offset = 0;
        loadActivity(true);
      });

      const searchInp = document.createElement("input");
      searchInp.type = "search";
      searchInp.className = "auto-activity-search";
      searchInp.setAttribute("data-auto-activity-search", "true");
      searchInp.value = st.activity.query;
      searchInp.placeholder = t("automation.activitySearchPlaceholder", null, "Search title or episode...");
      searchInp.setAttribute("aria-label", t("automation.activitySearchAria", null, "Search RSS activity"));
      searchInp.addEventListener("input", () => {
        st.activity.query = searchInp.value;
      });

      const btnSearch = makeEl("button", "btn btn-secondary btn-sm", t("automation.searchBtn", null, "Search"));
      btnSearch.type = "submit";

      filterForm.append(feedSel, ruleSel, statusSel, searchInp, btnSearch);
      wrap.appendChild(filterForm);

      if (st.activity.status === PANEL_STATUS.LOADING && !st.activity.loaded) {
        wrap.appendChild(makeEl("div", "settings-loading", t("automation.activityLoading", null, "Loading RSS activity...")));
        return wrap;
      }

      if (st.activity.items.length === 0) {
        wrap.appendChild(makeEl("div", "settings-empty", t("automation.activityEmpty", null, "No RSS activity records match your filters.")));
        return wrap;
      }

      const tableWrap = makeEl("div", "table-wrap tax-table-wrap");
      const table = makeEl("table", "table auto-table");
      const thead = document.createElement("thead");
      const hr = document.createElement("tr");
      for (const col of [
        t("automation.colTime", null, "Time"),
        t("automation.colStatus", null, "Status"),
        t("automation.colItem", null, "Item"),
        t("automation.colFeedRule", null, "Feed / Rule"),
        t("automation.colEpisode", null, "Episode"),
        t("automation.colTask", null, "Task"),
      ]) {
        hr.appendChild(makeEl("th", "", col));
      }
      thead.appendChild(hr);

      const tbody = document.createElement("tbody");
      for (const item of st.activity.items) {
        const tr = document.createElement("tr");

        tr.appendChild(makeEl("td", "bt-bans-time", formatTimestamp(item.seen_at)));

        const tdSt = document.createElement("td");
        tdSt.appendChild(makeRssItemStatusBadge(item.status));
        tr.appendChild(tdSt);

        const tdItem = document.createElement("td");
        const stack = makeEl("div", "auto-cell-stack");
        stack.appendChild(makeEl("span", "", String(item.title || item.item_key || "")));
        if (item.download_url_redacted) {
          const urlEl = makeEl("span", "table-mono auto-url-text", String(item.download_url_redacted));
          urlEl.title = String(item.download_url_redacted);
          stack.appendChild(urlEl);
        }
        if (item.size_bytes > 0) {
          stack.appendChild(makeEl("span", "auto-muted-sm", formatBytes(item.size_bytes)));
        }
        if (item.error_message) {
          const errEl = makeEl("span", "auto-text-err auto-truncate", String(item.error_message));
          errEl.title = String(item.error_message);
          stack.appendChild(errEl);
        }
        tdItem.appendChild(stack);
        tr.appendChild(tdItem);

        const tdMeta = document.createElement("td");
        const metaStack = makeEl("div", "auto-cell-stack");
        metaStack.appendChild(makeEl("span", "", resolveFeedName(item.feed_id)));
        if (item.rule_id) {
          metaStack.appendChild(makeEl("span", "auto-muted-sm", resolveRuleName(item.rule_id)));
        }
        tdMeta.appendChild(metaStack);
        tr.appendChild(tdMeta);

        const tdEp = document.createElement("td");
        if (item.episode_key) {
          tdEp.appendChild(makeEl("span", "badge badge-active table-mono", String(item.episode_key)));
        } else {
          tdEp.appendChild(makeEl("span", "tax-muted-val", "--"));
        }
        tr.appendChild(tdEp);

        const tdTask = document.createElement("td");
        if (item.task_id) {
          tdTask.appendChild(makeTaskIdButton(item.task_id));
        } else {
          tdTask.appendChild(makeEl("span", "tax-muted-val", "--"));
        }
        tr.appendChild(tdTask);

        tbody.appendChild(tr);
      }

      table.append(thead, tbody);
      tableWrap.appendChild(table);
      wrap.appendChild(tableWrap);
      wrap.appendChild(
        renderPagination(st.activity.total, st.activity.offset, st.activity.items.length, (nextOff) => {
          st.activity.offset = nextOff;
          loadActivity(true);
        })
      );

      return wrap;
    }

    function isActiveTabRefreshing() {
      if (st.activeTab === "watch") {
        return Boolean(
          st.watch.refreshing ||
            st.watch.histRefreshing ||
            st.watch.status === PANEL_STATUS.LOADING ||
            st.watch.histStatus === PANEL_STATUS.LOADING
        );
      }
      if (st.activeTab === "relocate") {
        return Boolean(relocateCtrl && typeof relocateCtrl.isRefreshing === "function" && relocateCtrl.isRefreshing());
      }
      if (st.activeTab === "feeds") {
        return Boolean(st.feeds.refreshing || st.feeds.status === PANEL_STATUS.LOADING);
      }
      if (st.activeTab === "rules") {
        return Boolean(st.rules.refreshing || st.rules.status === PANEL_STATUS.LOADING);
      }
      return Boolean(st.activity.refreshing || st.activity.status === PANEL_STATUS.LOADING);
    }

    // ---- Main Section Render & Lifecycle ----

    function renderSection() {
      const sec = makeEl("section", "settings-section auto-section");
      sec.setAttribute("data-automation-tab", st.activeTab);

      const head = makeEl("div", "settings-section-head");
      const titleWrap = makeEl("div", "");
      titleWrap.appendChild(
        makeEl("h3", "settings-section-title", t("automation.title", null, "Automation (Watch, Relocate & RSS)"))
      );
      titleWrap.appendChild(
        makeEl(
          "p",
          "settings-section-desc",
          t(
            "automation.subtitle",
            null,
            "Monitor watch directories, manage auto-relocate rules and diagnostics, configure RSS feed subscriptions and filter rules, and inspect history."
          )
        )
      );
      const headActions = makeEl("div", "settings-section-actions");
      if (getCaps().apiV1) {
        const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("automation.refresh", null, "Refresh"));
        btnRefresh.type = "button";
        btnRefresh.setAttribute("data-auto-refresh", "true");
        btnRefresh.disabled = isActiveTabRefreshing();
        btnRefresh.addEventListener("click", () => ensureTabLoaded(st.activeTab, true));
        headActions.appendChild(btnRefresh);
      }
      head.append(titleWrap, headActions);
      sec.appendChild(head);

      const tabsBar = makeEl("div", "auto-subtabs");
      tabsBar.setAttribute("role", "tablist");
      tabsBar.setAttribute("aria-label", t("automation.subtabsAria", null, "Automation sections"));
      for (let i = 0; i < SUBTABS.length; i++) {
        const tabId = SUBTABS[i];
        const active = st.activeTab === tabId;
        const btn = makeEl("button", "auto-subtab" + (active ? " is-active" : ""), t("automation.tab." + tabId, null, tabId));
        btn.type = "button";
        btn.id = "auto-tab-" + tabId;
        btn.setAttribute("role", "tab");
        btn.setAttribute("aria-selected", active ? "true" : "false");
        btn.setAttribute("aria-controls", "auto-panel-" + tabId);
        btn.setAttribute("tabindex", active ? "0" : "-1");
        btn.setAttribute("data-auto-tab", tabId);
        btn.addEventListener("click", () => selectTab(tabId));
        btn.addEventListener("keydown", (ev) => {
          const key = ev && ev.key ? ev.key : "";
          let nextIdx = -1;
          if (key === "ArrowRight") nextIdx = (i + 1) % SUBTABS.length;
          else if (key === "ArrowLeft") nextIdx = (i - 1 + SUBTABS.length) % SUBTABS.length;
          else if (key === "Home") nextIdx = 0;
          else if (key === "End") nextIdx = SUBTABS.length - 1;
          if (nextIdx >= 0) {
            if (ev && typeof ev.preventDefault === "function") ev.preventDefault();
            const nextTabId = SUBTABS[nextIdx];
            selectTab(nextTabId);
            if (typeof document !== "undefined" && typeof document.getElementById === "function") {
              const nextBtn = document.getElementById("auto-tab-" + nextTabId);
              if (nextBtn && typeof nextBtn.focus === "function") nextBtn.focus();
            }
          }
        });
        tabsBar.appendChild(btn);
      }
      sec.appendChild(tabsBar);

      if (st.activeTab === "watch") {
        sec.appendChild(renderWatchTab());
      } else if (st.activeTab === "relocate") {
        if (relocateCtrl) {
          sec.appendChild(relocateCtrl.renderTab());
        }
      } else if (st.activeTab === "feeds") {
        sec.appendChild(renderFeedsTab());
      } else if (st.activeTab === "rules") {
        sec.appendChild(renderRulesTab());
      } else {
        sec.appendChild(renderActivityTab());
      }

      return sec;
    }

    function onActivate(force) {
      ensureTabLoaded(st.activeTab, Boolean(force));
    }

    function onDeactivate() {
    }

    function onSessionReset() {
      resetAllData();
    }

    function onAuthChanged() {
      resetAllData();
    }

    function onStateChange() {
      const nowApiV1 = Boolean(getCaps().apiV1);
      if (nowApiV1 !== st.lastApiV1) {
        st.lastApiV1 = nowApiV1;
        if (!nowApiV1) {
          resetAllData();
          st.watch.status = PANEL_STATUS.DISABLED;
          st.feeds.status = PANEL_STATUS.DISABLED;
          st.rules.status = PANEL_STATUS.DISABLED;
          st.activity.status = PANEL_STATUS.DISABLED;
          if (relocateCtrl) {
            relocateCtrl.setDisabled();
          }
          requestRender();
        } else {
          resetAllData();
          if (host && typeof host.isActive === "function" && host.isActive()) {
            ensureTabLoaded(st.activeTab, true);
          }
        }
      }
    }

    function refreshCurrentTab(force) {
      ensureTabLoaded(st.activeTab, Boolean(force));
    }

    return Object.freeze({
      renderSection,
      onActivate,
      onDeactivate,
      onSessionReset,
      onAuthChanged,
      onStateChange,
      refreshCurrentTab,
      selectTab,
      openRelocateTester: (opts) => {
        if (relocateCtrl && typeof relocateCtrl.openTester === "function") {
          relocateCtrl.openTester(opts);
        }
      },
    });
  }

  globalThis.kakeraAutomation = Object.freeze({
    create,
    SUBTABS,
    PANEL_STATUS,
    WATCH_STATUSES,
    RSS_ITEM_STATUSES,
    classifyApiError,
    parseByteSize,
    parseDurationMs,
    parseHeadersText,
    parseSampleItemsText,
    validateFeedForm,
    validateRuleForm,
  });
})();
