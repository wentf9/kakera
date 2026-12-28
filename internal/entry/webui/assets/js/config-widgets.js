(() => {
  "use strict";

  const V = globalThis.kakeraConfigValidators;

  const RENDERABLE_VALUE_KINDS = Object.freeze([
    "string",
    "bool",
    "int",
    "float",
    "duration",
    "byte_size",
    "byte_rate",
    "seed_time",
    "enum",
    "string_slice",
    "json",
  ]);

  const SECRET_INTENT = Object.freeze({
    REPLACE: "replace",
    CLEAR: "clear",
  });

  const SPEED_PRESETS = Object.freeze(["0", "1M", "5M", "10M", "50M"]);
  const SEED_TIME_PRESETS = Object.freeze(["unlimited", "0s", "30m", "60m", "24h"]);

  function i18nKey(key) {
    return key;
  }

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function disableWheelOnNumberInput(input) {
    input.addEventListener(
      "wheel",
      (ev) => {
        if (document.activeElement === input) {
          ev.preventDefault();
        }
      },
      { passive: false }
    );
  }

  function applyCodeTextAttrs(el, ltr) {
    el.autocomplete = "off";
    el.spellcheck = false;
    el.setAttribute("autocorrect", "off");
    el.setAttribute("autocapitalize", "none");
    if (ltr) el.setAttribute("dir", "ltr");
  }

  function formatBytesHint(field, rawValue, kakera) {
    if (!field || (field.value_kind !== "byte_size" && field.value_kind !== "byte_rate")) return "";
    const parsed = V.parseByteSize(String(rawValue === undefined || rawValue === null ? "" : rawValue).trim());
    if (parsed === null || parsed <= 0 || !kakera || typeof kakera.formatBytes !== "function") return "";
    return kakera.formatBytes(parsed) + (field.value_kind === "byte_rate" ? "/s" : "");
  }

  function buildPasswordVisibilityToggle(input, t, disabled) {
    const btn = makeEl("button", "btn btn-ghost btn-xs cfg-secret-reveal-btn", t("cfg.ui.secretShow", null, "Show"));
    btn.type = "button";
    btn.disabled = Boolean(disabled);
    btn.setAttribute("aria-pressed", "false");
    btn.setAttribute("aria-label", t("cfg.ui.secretShowAria", null, "Show secret value"));
    btn.addEventListener("click", () => {
      const showing = input.type === "text";
      input.type = showing ? "password" : "text";
      btn.setAttribute("aria-pressed", showing ? "false" : "true");
      btn.textContent = showing ? t("cfg.ui.secretShow", null, "Show") : t("cfg.ui.secretHide", null, "Hide");
      btn.setAttribute(
        "aria-label",
        showing
          ? t("cfg.ui.secretShowAria", null, "Show secret value")
          : t("cfg.ui.secretHideAria", null, "Hide secret value")
      );
    });
    return btn;
  }

  function buildScalarSecretControl(ctx) {
    const { field, inputId, disabled, errText, serverVal, currentVal, isDraft, intent, t, onSecretIntent, onSecretInput, onUndo } = ctx;
    const hasSaved = V.isRedactedValue(serverVal);
    const wrap = makeEl("div", "rt-secret-wrap");

    if (hasSaved && intent === "") {
      const box = makeEl("div", "rt-secret-box");
      box.appendChild(makeEl("span", "proxy-saved-badge", t("cfg.ui.secretSavedBadge", null, "Saved (hidden)")));
      const acts = makeEl("div", "rt-secret-actions");
      const btnReplace = makeEl("button", "btn btn-secondary btn-xs", t("cfg.ui.secretReplace", null, "Replace"));
      btnReplace.type = "button";
      btnReplace.disabled = Boolean(disabled);
      btnReplace.setAttribute("data-cfg-secret-replace", field.key);
      btnReplace.addEventListener("click", () => {
        onSecretIntent(SECRET_INTENT.REPLACE, inputId);
      });
      const btnClear = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
      btnClear.type = "button";
      btnClear.disabled = Boolean(disabled);
      btnClear.setAttribute("data-cfg-secret-clear", field.key);
      btnClear.addEventListener("click", () => {
        onSecretIntent(SECRET_INTENT.CLEAR, "");
      });
      acts.append(btnReplace, btnClear);
      box.appendChild(acts);
      wrap.appendChild(box);
      return { element: wrap, input: null, focusEl: btnReplace, hasLabelTarget: false };
    }

    if (hasSaved && intent === SECRET_INTENT.CLEAR) {
      const box = makeEl("div", "rt-secret-box is-clearing");
      box.appendChild(makeEl("span", "badge badge-warn", t("cfg.ui.secretClearingBadge", null, "Will be cleared on save")));
      const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
      btnKeep.type = "button";
      btnKeep.disabled = Boolean(disabled);
      btnKeep.setAttribute("data-cfg-secret-keep", field.key);
      btnKeep.addEventListener("click", () => onUndo());
      box.appendChild(btnKeep);
      wrap.appendChild(box);
      return { element: wrap, input: null, focusEl: btnKeep, hasLabelTarget: false };
    }

    const row = makeEl("div", "rt-secret-row");
    const input = document.createElement("input");
    input.type = "password";
    input.id = inputId;
    input.autocomplete = "new-password";
    input.spellcheck = false;
    input.setAttribute("autocorrect", "off");
    input.setAttribute("autocapitalize", "none");
    input.disabled = Boolean(disabled);
    input.setAttribute("data-cfg-input", field.key);
    input.placeholder = hasSaved
      ? t("cfg.ui.secretReplacePlaceholder", null, "Enter new value (or click Clear to remove)")
      : t("cfg.ui.secretEmptyPlaceholder", null, "Enter value");
    input.value = isDraft ? String(currentVal ?? "") : hasSaved ? "" : String(serverVal ?? "");
    if (errText) input.classList.add("field-invalid");
    input.addEventListener("input", () => onSecretInput(input.value));

    const toggleBtn = buildPasswordVisibilityToggle(input, t, disabled);
    row.append(input, toggleBtn);

    if (hasSaved) {
      const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
      btnKeep.type = "button";
      btnKeep.disabled = Boolean(disabled);
      btnKeep.setAttribute("data-cfg-secret-keep", field.key);
      btnKeep.addEventListener("click", () => onUndo());
      const btnClear = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
      btnClear.type = "button";
      btnClear.disabled = Boolean(disabled);
      btnClear.setAttribute("data-cfg-secret-clear", field.key);
      btnClear.addEventListener("click", () => onSecretIntent(SECRET_INTENT.CLEAR, ""));
      row.append(btnKeep, btnClear);
    }

    wrap.appendChild(row);
    return { element: wrap, input, focusEl: input, hasLabelTarget: true };
  }

  function buildCompositeStringSecretControl(ctx) {
    const { field, inputId, disabled, errText, serverVal, currentVal, isDraft, intent, placeholder, t, onSecretIntent, onSecretInput, onUndo } = ctx;
    const isProxy = field.key === "proxy.all_proxy";
    const hasSaved = V.isRedactedValue(serverVal);
    const wrap = makeEl("div", "rt-secret-wrap");

    if (hasSaved && intent === "") {
      const box = makeEl("div", "rt-secret-box");
      const main = makeEl("div", "rt-secret-box-main");
      const code = makeEl("code", "proxy-locked-url", String(serverVal));
      code.setAttribute("dir", "ltr");
      main.append(
        code,
        makeEl(
          "span",
          "proxy-saved-badge",
          isProxy
            ? t("cfg.ui.proxyCredsSaved", null, "Credentials saved")
            : t("cfg.ui.secretSavedBadge", null, "Saved (hidden)")
        )
      );
      box.appendChild(main);
      const acts = makeEl("div", "rt-secret-actions");
      const btnReplace = makeEl(
        "button",
        "btn btn-secondary btn-xs",
        isProxy ? t("cfg.ui.proxyReplace", null, "Replace URL") : t("cfg.ui.secretReplace", null, "Replace")
      );
      btnReplace.type = "button";
      btnReplace.disabled = Boolean(disabled);
      btnReplace.setAttribute("data-cfg-secret-replace", field.key);
      btnReplace.addEventListener("click", () => onSecretIntent(SECRET_INTENT.REPLACE, inputId));
      const btnClear = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
      btnClear.type = "button";
      btnClear.disabled = Boolean(disabled);
      btnClear.setAttribute("data-cfg-secret-clear", field.key);
      btnClear.addEventListener("click", () => onSecretIntent(SECRET_INTENT.CLEAR, ""));
      acts.append(btnReplace, btnClear);
      box.appendChild(acts);
      wrap.appendChild(box);
      return { element: wrap, input: null, focusEl: btnReplace, hasLabelTarget: false };
    }

    if (hasSaved && intent === SECRET_INTENT.CLEAR) {
      const box = makeEl("div", "rt-secret-box is-clearing");
      box.appendChild(makeEl("span", "badge badge-warn", t("cfg.ui.secretClearingBadge", null, "Will be cleared on save")));
      const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
      btnKeep.type = "button";
      btnKeep.disabled = Boolean(disabled);
      btnKeep.setAttribute("data-cfg-secret-keep", field.key);
      btnKeep.addEventListener("click", () => onUndo());
      box.appendChild(btnKeep);
      wrap.appendChild(box);
      return { element: wrap, input: null, focusEl: btnKeep, hasLabelTarget: false };
    }

    const row = makeEl("div", "rt-secret-row");
    const input = document.createElement("input");
    input.type = "text";
    input.id = inputId;
    applyCodeTextAttrs(input, true);
    input.disabled = Boolean(disabled);
    input.setAttribute("data-cfg-input", field.key);
    input.placeholder = hasSaved
      ? isProxy
        ? t("cfg.ui.proxyReplacePlaceholder", null, "Enter new proxy URL (e.g. http://user:pass@host:7890)")
        : t("cfg.ui.secretReplacePlaceholder", null, "Enter new value (or click Clear to remove)")
      : placeholder || "";
    input.value = isDraft ? String(currentVal ?? "") : hasSaved ? "" : String(serverVal ?? "");
    if (errText) input.classList.add("field-invalid");
    input.addEventListener("input", () => onSecretInput(input.value));
    row.appendChild(input);

    if (hasSaved) {
      const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
      btnKeep.type = "button";
      btnKeep.disabled = Boolean(disabled);
      btnKeep.setAttribute("data-cfg-secret-keep", field.key);
      btnKeep.addEventListener("click", () => onUndo());
      const btnClear = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
      btnClear.type = "button";
      btnClear.disabled = Boolean(disabled);
      btnClear.setAttribute("data-cfg-secret-clear", field.key);
      btnClear.addEventListener("click", () => onSecretIntent(SECRET_INTENT.CLEAR, ""));
      row.append(btnKeep, btnClear);
    }

    wrap.appendChild(row);
    return { element: wrap, input, focusEl: input, hasLabelTarget: true };
  }

  function buildHeaderSliceControl(ctx) {
    const { field, inputId, disabled, errText, serverVal, currentVal, placeholder, t, onEdit } = ctx;
    const wrap = makeEl("div", "rt-secret-wrap");
    const input = document.createElement("textarea");
    input.id = inputId;
    input.rows = 4;
    applyCodeTextAttrs(input, true);
    input.disabled = Boolean(disabled);
    input.setAttribute("data-cfg-input", field.key);
    input.placeholder = placeholder || t("cfg.headerPlaceholder", null, "Header-Name: value (one per line)");
    input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
    if (errText) input.classList.add("field-invalid");
    input.addEventListener("input", () => onEdit(input.value));
    wrap.appendChild(input);

    const hasSavedRedacted = V.isRedactedValue(serverVal);
    if (hasSavedRedacted || String(currentVal || "").trim() !== "") {
      const foot = makeEl("div", "cfg-header-slice-actions");
      if (hasSavedRedacted) {
        foot.appendChild(
          makeEl(
            "span",
            "cfg-inline-note",
            t("cfg.ui.headerRedactedNote", null, "Unmodified [REDACTED] header lines are preserved on save.")
          )
        );
      }
      const btnClear = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.clearAllHeaders", null, "Clear all headers"));
      btnClear.type = "button";
      btnClear.disabled = Boolean(disabled) || String(currentVal || "").trim() === "";
      btnClear.setAttribute("data-cfg-clear-headers", field.key);
      btnClear.addEventListener("click", () => {
        input.value = "";
        onEdit("");
      });
      foot.appendChild(btnClear);
      wrap.appendChild(foot);
    }

    return { element: wrap, input, focusEl: input, hasLabelTarget: true };
  }

  // --- Structured JSON Editors (4 registered json fields + raw JSON fallback) ---

  function buildProxyRulesWidget(ctx) {
    const { field, disabled, t, getWorkingValue, onEdit, onEditAndRender } = ctx;
    const rows = Array.isArray(getWorkingValue()) ? getWorkingValue() : [];
    const wrap = makeEl("div", "rt-editor-list proxy-list");
    wrap.setAttribute("data-cfg-editor", "proxy-rules");

    if (rows.length === 0) {
      wrap.appendChild(makeEl("div", "rt-editor-empty", t("cfg.ui.proxyRulesEmpty", null, "No proxy routing rules configured.")));
    }

    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const card = makeEl("div", "rt-editor-row proxy-row");
      card.setAttribute("data-cfg-proxy-row", String(i));

      const head = makeEl("div", "rt-editor-row-head");
      head.appendChild(makeEl("span", "rt-editor-row-title", t("cfg.ui.proxyRuleRowTitle", { index: i + 1 }, "Rule #" + (i + 1))));
      const acts = makeEl("div", "rt-editor-row-actions");

      const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveUp", null, "Up"));
      btnUp.type = "button";
      btnUp.disabled = Boolean(disabled) || i === 0;
      btnUp.setAttribute("data-cfg-proxy-up", String(i));
      btnUp.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i <= 0 || i >= next.length) return;
        const tmp = next[i - 1];
        next[i - 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveDown", null, "Down"));
      btnDown.type = "button";
      btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
      btnDown.setAttribute("data-cfg-proxy-down", String(i));
      btnDown.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i < 0 || i >= next.length - 1) return;
        const tmp = next[i + 1];
        next[i + 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDel = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
      btnDel.type = "button";
      btnDel.disabled = Boolean(disabled);
      btnDel.setAttribute("data-cfg-proxy-remove", String(i));
      btnDel.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        next.splice(i, 1);
        onEditAndRender(next);
      });

      acts.append(btnUp, btnDown, btnDel);
      head.appendChild(acts);
      card.appendChild(head);

      const grid = makeEl("div", "rt-editor-grid-3");

      // Kind select
      const kindCell = makeEl("div", "rt-editor-cell");
      const kindId = "cfg-proxy-" + i + "-kind";
      const kindLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.proxyKind", null, "Match Kind"));
      kindLbl.setAttribute("for", kindId);
      const kindSel = document.createElement("select");
      kindSel.className = "select-control";
      kindSel.id = kindId;
      kindSel.disabled = Boolean(disabled);
      kindSel.setAttribute("data-cfg-proxy-kind", String(i));
      const kindLabels = {
        domain_suffix: t("cfg.ui.proxyKindDomainSuffix", null, "Domain suffix"),
        keyword: t("cfg.ui.proxyKindKeyword", null, "Keyword"),
        cidr: t("cfg.ui.proxyKindCidr", null, "CIDR"),
        default: t("cfg.ui.proxyKindDefault", null, "Default (fallback)"),
      };
      for (const k of V.PROXY_KINDS) {
        const opt = document.createElement("option");
        opt.value = k;
        opt.textContent = kindLabels[k] || k;
        if (String(row.kind || "domain_suffix") === k) opt.selected = true;
        kindSel.appendChild(opt);
      }
      kindSel.addEventListener("change", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].kind = kindSel.value;
        if (kindSel.value === "default") next[i].pattern = "";
        onEditAndRender(next);
      });
      kindCell.append(kindLbl, kindSel);

      // Pattern input
      const patCell = makeEl("div", "rt-editor-cell");
      const patId = "cfg-proxy-" + i + "-pattern";
      const patLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.proxyPattern", null, "Pattern"));
      patLbl.setAttribute("for", patId);
      const patIn = document.createElement("input");
      patIn.type = "text";
      patIn.id = patId;
      applyCodeTextAttrs(patIn, true);
      const isDefault = row.kind === "default";
      patIn.disabled = Boolean(disabled) || isDefault;
      patIn.placeholder = isDefault
        ? t("cfg.ui.proxyPatternNotUsed", null, "Not used for default rule")
        : row.kind === "cidr"
          ? "10.0.0.0/8"
          : row.kind === "keyword"
            ? "cdn"
            : "example.com";
      patIn.value = isDefault ? "" : String(row.pattern ?? "");
      patIn.setAttribute("data-cfg-proxy-pattern", String(i));
      patIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].pattern = patIn.value;
        onEdit(next);
      });
      patCell.append(patLbl, patIn);

      // Action select
      const actCell = makeEl("div", "rt-editor-cell");
      const actId = "cfg-proxy-" + i + "-action";
      const actLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.proxyAction", null, "Action"));
      actLbl.setAttribute("for", actId);
      const actSel = document.createElement("select");
      actSel.className = "select-control";
      actSel.id = actId;
      actSel.disabled = Boolean(disabled);
      actSel.setAttribute("data-cfg-proxy-action", String(i));
      const actLabels = {
        direct: t("cfg.ui.proxyActionDirect", null, "Direct"),
        proxy: t("cfg.ui.proxyActionProxy", null, "Proxy"),
      };
      for (const a of V.PROXY_ACTIONS) {
        const opt = document.createElement("option");
        opt.value = a;
        opt.textContent = actLabels[a] || a;
        if (String(row.action || "direct") === a) opt.selected = true;
        actSel.appendChild(opt);
      }
      actSel.addEventListener("change", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].action = actSel.value;
        if (actSel.value === "direct") {
          next[i].proxy_url = "";
          next[i].replacingCredentials = false;
        } else if (next[i].hasSavedCredentials && next[i].savedRedactedUrl && !next[i].replacingCredentials) {
          next[i].proxy_url = next[i].savedRedactedUrl;
        }
        onEditAndRender(next);
      });
      actCell.append(actLbl, actSel);

      grid.append(kindCell, patCell, actCell);
      card.appendChild(grid);

      // Proxy URL row (shown when action === "proxy")
      if (row.action === "proxy") {
        const urlCell = makeEl("div", "rt-editor-cell");
        const urlId = "cfg-proxy-" + i + "-url";
        const urlLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.proxyUrl", null, "Proxy URL"));
        urlLbl.setAttribute("for", urlId);
        urlCell.appendChild(urlLbl);

        if (row.hasSavedCredentials && !row.replacingCredentials) {
          const lockedBox = makeEl("div", "proxy-locked-box");
          const code = makeEl("code", "proxy-locked-url", String(row.savedRedactedUrl || row.proxy_url || ""));
          code.setAttribute("dir", "ltr");
          const badge = makeEl("span", "proxy-saved-badge", t("cfg.ui.proxyCredsSaved", null, "Credentials saved"));
          const btnRep = makeEl("button", "btn btn-secondary btn-xs proxy-replace-btn", t("cfg.ui.proxyReplace", null, "Replace URL"));
          btnRep.type = "button";
          btnRep.disabled = Boolean(disabled);
          btnRep.setAttribute("data-cfg-proxy-replace", String(i));
          btnRep.addEventListener("click", () => {
            const next = V.cloneValue(getWorkingValue());
            next[i].replacingCredentials = true;
            next[i].proxy_url = "";
            onEditAndRender(next);
            const el = document.getElementById(urlId);
            if (el && typeof el.focus === "function") el.focus();
          });
          lockedBox.append(code, badge, btnRep);
          urlCell.appendChild(lockedBox);
        } else {
          const uRow = makeEl("div", "rt-secret-row");
          const urlIn = document.createElement("input");
          urlIn.type = "text";
          urlIn.id = urlId;
          applyCodeTextAttrs(urlIn, true);
          urlIn.disabled = Boolean(disabled);
          urlIn.placeholder = "http://127.0.0.1:7890";
          urlIn.value = String(row.proxy_url ?? "");
          urlIn.setAttribute("data-cfg-proxy-url", String(i));
          urlIn.addEventListener("input", () => {
            const next = V.cloneValue(getWorkingValue());
            next[i].proxy_url = urlIn.value;
            onEdit(next);
          });
          uRow.appendChild(urlIn);
          if (row.hasSavedCredentials) {
            const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
            btnKeep.type = "button";
            btnKeep.disabled = Boolean(disabled);
            btnKeep.setAttribute("data-cfg-proxy-keep", String(i));
            btnKeep.addEventListener("click", () => {
              const next = V.cloneValue(getWorkingValue());
              next[i].replacingCredentials = false;
              next[i].proxy_url = next[i].savedRedactedUrl || "";
              onEditAndRender(next);
            });
            uRow.appendChild(btnKeep);
          }
          urlCell.appendChild(uRow);
        }
        card.appendChild(urlCell);
      }

      wrap.appendChild(card);
    }

    const footer = makeEl("div", "rt-editor-footer");
    const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.addProxyRule", null, "Add Rule"));
    btnAdd.type = "button";
    btnAdd.disabled = Boolean(disabled);
    btnAdd.setAttribute("data-cfg-proxy-add", "");
    btnAdd.addEventListener("click", () => {
      const next = V.cloneValue(getWorkingValue());
      next.push({
        kind: "domain_suffix",
        pattern: "",
        action: "proxy",
        proxy_url: "",
        hasSavedCredentials: false,
        savedRedactedUrl: "",
        replacingCredentials: false,
      });
      onEditAndRender(next);
    });
    footer.appendChild(btnAdd);
    wrap.appendChild(footer);
    return { element: wrap, input: null, focusEl: btnAdd, hasLabelTarget: false };
  }

  function buildScheduleWindowsWidget(ctx) {
    const { disabled, t, getWorkingValue, onEdit, onEditAndRender } = ctx;
    const rows = Array.isArray(getWorkingValue()) ? getWorkingValue() : [];
    const wrap = makeEl("div", "rt-editor-list");
    wrap.setAttribute("data-cfg-editor", "windows");

    if (rows.length === 0) {
      wrap.appendChild(makeEl("div", "rt-editor-empty", t("cfg.ui.windowsEmpty", null, "No schedule windows configured.")));
    }

    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || { days: [], start: "", end: "", limit: "" };
      const card = makeEl("div", "rt-editor-row");
      card.setAttribute("data-cfg-window-row", String(i));

      const head = makeEl("div", "rt-editor-row-head");
      head.appendChild(makeEl("span", "rt-editor-row-title", t("cfg.ui.windowRowTitle", { index: i + 1 }, "Window #" + (i + 1))));
      const acts = makeEl("div", "rt-editor-row-actions");

      const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveUp", null, "Up"));
      btnUp.type = "button";
      btnUp.disabled = Boolean(disabled) || i === 0;
      btnUp.setAttribute("data-cfg-window-up", String(i));
      btnUp.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i <= 0 || i >= next.length) return;
        const tmp = next[i - 1];
        next[i - 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveDown", null, "Down"));
      btnDown.type = "button";
      btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
      btnDown.setAttribute("data-cfg-window-down", String(i));
      btnDown.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i < 0 || i >= next.length - 1) return;
        const tmp = next[i + 1];
        next[i + 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDel = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
      btnDel.type = "button";
      btnDel.disabled = Boolean(disabled);
      btnDel.setAttribute("data-cfg-window-remove", String(i));
      btnDel.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        next.splice(i, 1);
        onEditAndRender(next);
      });

      acts.append(btnUp, btnDown, btnDel);
      head.appendChild(acts);
      card.appendChild(head);

      const daysLabel = makeEl("div", "rt-editor-sublabel", t("cfg.ui.windowDays", null, "Days (leave all unchecked for every day)"));
      const daysGrid = makeEl("div", "rt-days-grid");
      const activeDays = new Set(Array.isArray(row.days) ? row.days : []);
      for (const day of V.WEEKDAYS) {
        const lbl = makeEl("label", "checkbox-label rt-day-chip");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = activeDays.has(day.value);
        cb.disabled = Boolean(disabled);
        cb.setAttribute("data-cfg-window-day", i + ":" + day.value);
        cb.addEventListener("change", () => {
          const next = V.cloneValue(getWorkingValue());
          const set = new Set(Array.isArray(next[i].days) ? next[i].days : []);
          if (cb.checked) set.add(day.value);
          else set.delete(day.value);
          next[i].days = Array.from(set);
          onEdit(next);
        });
        lbl.append(cb, makeEl("span", "", t(day.labelKey, null, day.label)));
        daysGrid.appendChild(lbl);
      }
      card.append(daysLabel, daysGrid);

      const grid = makeEl("div", "rt-editor-grid-3");

      const startCell = makeEl("div", "rt-editor-cell");
      const startId = "cfg-win-" + i + "-start";
      const startLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.windowStart", null, "Start (HH:MM)"));
      startLbl.setAttribute("for", startId);
      const startIn = document.createElement("input");
      startIn.type = "text";
      startIn.id = startId;
      applyCodeTextAttrs(startIn, true);
      startIn.placeholder = "00:00";
      startIn.value = String(row.start ?? "");
      startIn.disabled = Boolean(disabled);
      startIn.setAttribute("data-cfg-window-start", String(i));
      startIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].start = startIn.value;
        onEdit(next);
      });
      startCell.append(startLbl, startIn);

      const endCell = makeEl("div", "rt-editor-cell");
      const endId = "cfg-win-" + i + "-end";
      const endLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.windowEnd", null, "End (HH:MM)"));
      endLbl.setAttribute("for", endId);
      const endIn = document.createElement("input");
      endIn.type = "text";
      endIn.id = endId;
      applyCodeTextAttrs(endIn, true);
      endIn.placeholder = "08:00";
      endIn.value = String(row.end ?? "");
      endIn.disabled = Boolean(disabled);
      endIn.setAttribute("data-cfg-window-end", String(i));
      endIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].end = endIn.value;
        onEdit(next);
      });
      endCell.append(endLbl, endIn);

      const limCell = makeEl("div", "rt-editor-cell");
      const limId = "cfg-win-" + i + "-limit";
      const limLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.windowLimit", null, "Download Limit"));
      limLbl.setAttribute("for", limId);
      const limIn = document.createElement("input");
      limIn.type = "text";
      limIn.id = limId;
      applyCodeTextAttrs(limIn, true);
      limIn.placeholder = "5M";
      limIn.value = String(row.limit ?? "");
      limIn.disabled = Boolean(disabled);
      limIn.setAttribute("data-cfg-window-limit", String(i));
      limIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].limit = limIn.value;
        onEdit(next);
      });
      limCell.append(limLbl, limIn);

      grid.append(startCell, endCell, limCell);
      card.appendChild(grid);
      wrap.appendChild(card);
    }

    const footer = makeEl("div", "rt-editor-footer");
    const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.addWindow", null, "Add Window"));
    btnAdd.type = "button";
    btnAdd.disabled = Boolean(disabled);
    btnAdd.setAttribute("data-cfg-window-add", "");
    btnAdd.addEventListener("click", () => {
      const next = V.cloneValue(getWorkingValue());
      next.push({ days: [], start: "00:00", end: "08:00", limit: "0" });
      onEditAndRender(next);
    });
    footer.appendChild(btnAdd);
    wrap.appendChild(footer);
    return { element: wrap, input: null, focusEl: btnAdd, hasLabelTarget: false };
  }

  function buildWebhooksWidget(ctx) {
    const { disabled, t, getWorkingValue, getServerRawValue, onEdit, onEditAndRender, onEditCheckPreserve } = ctx;
    const rows = Array.isArray(getWorkingValue()) ? getWorkingValue() : [];
    const serverWebhooks = Array.isArray(getServerRawValue()) ? getServerRawValue() : [];
    const wrap = makeEl("div", "rt-editor-list");
    wrap.setAttribute("data-cfg-editor", "webhooks");

    if (rows.length === 0) {
      wrap.appendChild(makeEl("div", "rt-editor-empty", t("cfg.ui.webhooksEmpty", null, "No webhooks configured.")));
    }

    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const canPreserve = V.canPreserveWebhookRedacted(row, rows, serverWebhooks);
      const card = makeEl("div", "rt-editor-row");
      card.setAttribute("data-cfg-webhook-row", String(i));

      const head = makeEl("div", "rt-editor-row-head");
      head.appendChild(makeEl("span", "rt-editor-row-title", t("cfg.ui.webhookRowTitle", { index: i + 1 }, "Webhook #" + (i + 1))));
      const acts = makeEl("div", "rt-editor-row-actions");

      const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveUp", null, "Up"));
      btnUp.type = "button";
      btnUp.disabled = Boolean(disabled) || i === 0;
      btnUp.setAttribute("data-cfg-webhook-up", String(i));
      btnUp.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i <= 0 || i >= next.length) return;
        const tmp = next[i - 1];
        next[i - 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveDown", null, "Down"));
      btnDown.type = "button";
      btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
      btnDown.setAttribute("data-cfg-webhook-down", String(i));
      btnDown.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i < 0 || i >= next.length - 1) return;
        const tmp = next[i + 1];
        next[i + 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDel = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
      btnDel.type = "button";
      btnDel.disabled = Boolean(disabled);
      btnDel.setAttribute("data-cfg-webhook-remove", String(i));
      btnDel.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        next.splice(i, 1);
        onEditAndRender(next);
      });

      acts.append(btnUp, btnDown, btnDel);
      head.appendChild(acts);
      card.appendChild(head);

      // URL
      const urlCell = makeEl("div", "rt-editor-cell");
      const urlId = "cfg-wh-" + i + "-url";
      const urlLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.webhookUrl", null, "Endpoint URL"));
      urlLbl.setAttribute("for", urlId);
      const urlIn = document.createElement("input");
      urlIn.type = "text";
      urlIn.id = urlId;
      applyCodeTextAttrs(urlIn, true);
      urlIn.placeholder = "https://example.com/hook";
      urlIn.value = String(row.url ?? "");
      urlIn.disabled = Boolean(disabled);
      urlIn.setAttribute("data-cfg-webhook-url", String(i));
      urlIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].url = urlIn.value;
        onEditCheckPreserve(next);
      });
      urlCell.append(urlLbl, urlIn);
      card.appendChild(urlCell);

      // Secret
      const secCell = makeEl("div", "rt-editor-cell");
      const secId = "cfg-wh-" + i + "-secret";
      const secLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.webhookSecret", null, "HMAC Secret (optional)"));
      secLbl.setAttribute("for", secId);
      secCell.appendChild(secLbl);

      if (row.secretMode === "keep") {
        const box = makeEl("div", "rt-secret-box" + (canPreserve ? "" : " is-clearing"));
        box.appendChild(
          canPreserve
            ? makeEl("span", "proxy-saved-badge", t("cfg.ui.secretSavedBadge", null, "Saved (hidden)"))
            : makeEl("span", "badge badge-warn", t("cfg.ui.webhookReenterBadge", null, "Re-entry required"))
        );
        const sActs = makeEl("div", "rt-secret-actions");
        const btnRep = makeEl("button", "btn btn-secondary btn-xs", t("cfg.ui.secretReplace", null, "Replace"));
        btnRep.type = "button";
        btnRep.disabled = Boolean(disabled);
        btnRep.setAttribute("data-cfg-webhook-secret-replace", String(i));
        btnRep.addEventListener("click", () => {
          const next = V.cloneValue(getWorkingValue());
          next[i].secretMode = "replace";
          next[i].secret = "";
          onEditAndRender(next);
          const el = document.getElementById(secId);
          if (el && typeof el.focus === "function") el.focus();
        });
        const btnClr = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
        btnClr.type = "button";
        btnClr.disabled = Boolean(disabled);
        btnClr.setAttribute("data-cfg-webhook-secret-clear", String(i));
        btnClr.addEventListener("click", () => {
          const next = V.cloneValue(getWorkingValue());
          next[i].secretMode = "clear";
          next[i].secret = "";
          onEditAndRender(next);
        });
        sActs.append(btnRep, btnClr);
        box.appendChild(sActs);
        secCell.appendChild(box);
      } else if (row.secretMode === "clear") {
        const box = makeEl("div", "rt-secret-box is-clearing");
        box.appendChild(makeEl("span", "badge badge-warn", t("cfg.ui.secretClearingBadge", null, "Will be cleared on save")));
        const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
        btnKeep.type = "button";
        btnKeep.disabled = Boolean(disabled);
        btnKeep.setAttribute("data-cfg-webhook-secret-keep", String(i));
        btnKeep.addEventListener("click", () => {
          const next = V.cloneValue(getWorkingValue());
          next[i].secretMode = "keep";
          next[i].secret = "";
          onEditAndRender(next);
        });
        box.appendChild(btnKeep);
        secCell.appendChild(box);
      } else {
        const sRow = makeEl("div", "rt-secret-row");
        const secIn = document.createElement("input");
        secIn.type = "password";
        secIn.id = secId;
        secIn.autocomplete = "new-password";
        secIn.spellcheck = false;
        secIn.placeholder = t("cfg.ui.secretEmptyPlaceholder", null, "Enter value");
        secIn.value = String(row.secret ?? "");
        secIn.disabled = Boolean(disabled);
        secIn.setAttribute("data-cfg-webhook-secret", String(i));
        secIn.addEventListener("input", () => {
          const next = V.cloneValue(getWorkingValue());
          next[i].secret = secIn.value;
          onEdit(next);
        });
        sRow.append(secIn, buildPasswordVisibilityToggle(secIn, t, disabled));
        if (row.origHasSecret) {
          const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
          btnKeep.type = "button";
          btnKeep.disabled = Boolean(disabled);
          btnKeep.setAttribute("data-cfg-webhook-secret-keep", String(i));
          btnKeep.addEventListener("click", () => {
            const next = V.cloneValue(getWorkingValue());
            next[i].secretMode = "keep";
            next[i].secret = "";
            onEditAndRender(next);
          });
          const btnClr = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
          btnClr.type = "button";
          btnClr.disabled = Boolean(disabled);
          btnClr.setAttribute("data-cfg-webhook-secret-clear", String(i));
          btnClr.addEventListener("click", () => {
            const next = V.cloneValue(getWorkingValue());
            next[i].secretMode = "clear";
            next[i].secret = "";
            onEditAndRender(next);
          });
          sRow.append(btnKeep, btnClr);
        }
        secCell.appendChild(sRow);
      }
      card.appendChild(secCell);

      // Events
      const evLbl = makeEl("div", "rt-editor-sublabel", t("cfg.ui.webhookEvents", null, "Events (leave all unchecked for all events)"));
      const evGrid = makeEl("div", "rt-days-grid");
      const activeEvents = new Set(Array.isArray(row.events) ? row.events : []);
      for (const evDef of V.WEBHOOK_EVENTS) {
        const lbl = makeEl("label", "checkbox-label rt-day-chip");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = activeEvents.has(evDef.value);
        cb.disabled = Boolean(disabled);
        cb.setAttribute("data-cfg-webhook-event", i + ":" + evDef.value);
        cb.addEventListener("change", () => {
          const next = V.cloneValue(getWorkingValue());
          const set = new Set(Array.isArray(next[i].events) ? next[i].events : []);
          if (cb.checked) set.add(evDef.value);
          else set.delete(evDef.value);
          next[i].events = Array.from(set);
          onEdit(next);
        });
        lbl.append(cb, makeEl("span", "", t(evDef.labelKey, null, evDef.label)));
        evGrid.appendChild(lbl);
      }
      card.append(evLbl, evGrid);

      // Headers
      const hdrHead = makeEl("div", "rt-editor-row-head");
      hdrHead.appendChild(makeEl("span", "rt-editor-sublabel", t("cfg.ui.webhookHeaders", null, "Custom Headers")));
      const btnAddHdr = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.addHeader", null, "Add Header"));
      btnAddHdr.type = "button";
      btnAddHdr.disabled = Boolean(disabled);
      btnAddHdr.setAttribute("data-cfg-webhook-header-add", String(i));
      btnAddHdr.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (!Array.isArray(next[i].headers)) next[i].headers = [];
        next[i].headers.push({ name: "", origName: "", origRedacted: false, value: "", valueMode: "plain" });
        onEditAndRender(next);
      });
      hdrHead.appendChild(btnAddHdr);
      card.appendChild(hdrHead);

      const headers = Array.isArray(row.headers) ? row.headers : [];
      if (headers.length > 0) {
        const hdrList = makeEl("div", "rt-headers-list");
        for (let j = 0; j < headers.length; j++) {
          const hdr = headers[j] || {};
          const canPreserveHdr = V.canPreserveHeaderRedacted(hdr, headers, row, rows, serverWebhooks);
          const hRow = makeEl("div", "rt-header-row");
          const nameIn = document.createElement("input");
          nameIn.type = "text";
          applyCodeTextAttrs(nameIn, true);
          nameIn.placeholder = t("cfg.ui.headerNamePlaceholder", null, "Header name");
          nameIn.setAttribute("aria-label", t("cfg.ui.headerNamePlaceholder", null, "Header name"));
          nameIn.value = String(hdr.name ?? "");
          nameIn.disabled = Boolean(disabled);
          nameIn.setAttribute("data-cfg-webhook-header-name", i + ":" + j);
          nameIn.addEventListener("input", () => {
            const next = V.cloneValue(getWorkingValue());
            next[i].headers[j].name = nameIn.value;
            onEditCheckPreserve(next);
          });
          hRow.appendChild(nameIn);

          const valWrap = makeEl("div", "rt-header-val");
          const valId = "cfg-wh-" + i + "-hdr-" + j + "-val";
          if (hdr.valueMode === "keep") {
            const box = makeEl("div", "rt-secret-box" + (canPreserveHdr ? "" : " is-clearing"));
            box.appendChild(
              canPreserveHdr
                ? makeEl("span", "proxy-saved-badge", t("cfg.ui.secretSavedBadge", null, "Saved (hidden)"))
                : makeEl("span", "badge badge-warn", t("cfg.ui.webhookReenterBadge", null, "Re-entry required"))
            );
            const hActs = makeEl("div", "rt-secret-actions");
            const btnRep = makeEl("button", "btn btn-secondary btn-xs", t("cfg.ui.secretReplace", null, "Replace"));
            btnRep.type = "button";
            btnRep.disabled = Boolean(disabled);
            btnRep.setAttribute("data-cfg-webhook-header-replace", i + ":" + j);
            btnRep.addEventListener("click", () => {
              const next = V.cloneValue(getWorkingValue());
              next[i].headers[j].valueMode = "replace";
              next[i].headers[j].value = "";
              onEditAndRender(next);
              const el = document.getElementById(valId);
              if (el && typeof el.focus === "function") el.focus();
            });
            const btnClr = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
            btnClr.type = "button";
            btnClr.disabled = Boolean(disabled);
            btnClr.setAttribute("data-cfg-webhook-header-clear", i + ":" + j);
            btnClr.addEventListener("click", () => {
              const next = V.cloneValue(getWorkingValue());
              next[i].headers[j].valueMode = "clear";
              next[i].headers[j].value = "";
              onEditAndRender(next);
            });
            hActs.append(btnRep, btnClr);
            box.appendChild(hActs);
            valWrap.appendChild(box);
          } else if (hdr.valueMode === "clear") {
            const box = makeEl("div", "rt-secret-box is-clearing");
            box.appendChild(makeEl("span", "badge badge-warn", t("cfg.ui.secretClearingBadge", null, "Will be cleared on save")));
            const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
            btnKeep.type = "button";
            btnKeep.disabled = Boolean(disabled);
            btnKeep.setAttribute("data-cfg-webhook-header-keep", i + ":" + j);
            btnKeep.addEventListener("click", () => {
              const next = V.cloneValue(getWorkingValue());
              next[i].headers[j].valueMode = "keep";
              next[i].headers[j].value = "";
              onEditAndRender(next);
            });
            box.appendChild(btnKeep);
            valWrap.appendChild(box);
          } else {
            const vRow = makeEl("div", "rt-secret-row");
            const valIn = document.createElement("input");
            valIn.type = hdr.valueMode === "replace" ? "password" : "text";
            valIn.id = valId;
            valIn.autocomplete = hdr.valueMode === "replace" ? "new-password" : "off";
            valIn.spellcheck = false;
            valIn.placeholder = t("cfg.ui.headerValuePlaceholder", null, "Header value");
            valIn.setAttribute("aria-label", t("cfg.ui.headerValuePlaceholder", null, "Header value"));
            valIn.value = String(hdr.value ?? "");
            valIn.disabled = Boolean(disabled);
            valIn.setAttribute("dir", "ltr");
            valIn.setAttribute("data-cfg-webhook-header-value", i + ":" + j);
            valIn.addEventListener("input", () => {
              const next = V.cloneValue(getWorkingValue());
              next[i].headers[j].value = valIn.value;
              onEdit(next);
            });
            vRow.appendChild(valIn);
            if (hdr.origRedacted) {
              const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
              btnKeep.type = "button";
              btnKeep.disabled = Boolean(disabled);
              btnKeep.setAttribute("data-cfg-webhook-header-keep", i + ":" + j);
              btnKeep.addEventListener("click", () => {
                const next = V.cloneValue(getWorkingValue());
                next[i].headers[j].valueMode = "keep";
                next[i].headers[j].value = "";
                onEditAndRender(next);
              });
              const btnClr = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
              btnClr.type = "button";
              btnClr.disabled = Boolean(disabled);
              btnClr.setAttribute("data-cfg-webhook-header-clear", i + ":" + j);
              btnClr.addEventListener("click", () => {
                const next = V.cloneValue(getWorkingValue());
                next[i].headers[j].valueMode = "clear";
                next[i].headers[j].value = "";
                onEditAndRender(next);
              });
              vRow.append(btnKeep, btnClr);
            }
            valWrap.appendChild(vRow);
          }
          hRow.appendChild(valWrap);

          const btnRemHdr = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
          btnRemHdr.type = "button";
          btnRemHdr.disabled = Boolean(disabled);
          btnRemHdr.setAttribute("data-cfg-webhook-header-remove", i + ":" + j);
          btnRemHdr.addEventListener("click", () => {
            const next = V.cloneValue(getWorkingValue());
            next[i].headers.splice(j, 1);
            onEditAndRender(next);
          });
          hRow.appendChild(btnRemHdr);
          hdrList.appendChild(hRow);
        }
        card.appendChild(hdrList);
      }

      // Timing
      const timingGrid = makeEl("div", "rt-editor-grid-3");

      const tCell = makeEl("div", "rt-editor-cell");
      const tId = "cfg-wh-" + i + "-timeout";
      const tLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.webhookTimeout", null, "Timeout"));
      tLbl.setAttribute("for", tId);
      const tIn = document.createElement("input");
      tIn.type = "text";
      tIn.id = tId;
      applyCodeTextAttrs(tIn, true);
      tIn.placeholder = "10s";
      tIn.value = String(row.timeout ?? "");
      tIn.disabled = Boolean(disabled);
      tIn.setAttribute("data-cfg-webhook-timeout", String(i));
      tIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].timeout = tIn.value;
        onEdit(next);
      });
      tCell.append(tLbl, tIn);

      const rCell = makeEl("div", "rt-editor-cell");
      const rId = "cfg-wh-" + i + "-retries";
      const rLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.webhookMaxRetries", null, "Max Retries (0-100)"));
      rLbl.setAttribute("for", rId);
      const rIn = document.createElement("input");
      rIn.type = "number";
      rIn.inputMode = "numeric";
      rIn.step = "1";
      rIn.min = "0";
      rIn.max = "100";
      rIn.id = rId;
      rIn.placeholder = t("cfg.ui.webhookMaxRetriesPlaceholder", null, "Default (3)");
      rIn.value = String(row.max_retries ?? "");
      rIn.disabled = Boolean(disabled);
      rIn.setAttribute("data-cfg-webhook-max-retries", String(i));
      disableWheelOnNumberInput(rIn);
      rIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].max_retries = rIn.value;
        onEdit(next);
      });
      rCell.append(rLbl, rIn);

      const wCell = makeEl("div", "rt-editor-cell");
      const wId = "cfg-wh-" + i + "-wait";
      const wLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.webhookRetryBaseWait", null, "Retry Base Wait"));
      wLbl.setAttribute("for", wId);
      const wIn = document.createElement("input");
      wIn.type = "text";
      wIn.id = wId;
      applyCodeTextAttrs(wIn, true);
      wIn.placeholder = "500ms";
      wIn.value = String(row.retry_base_wait ?? "");
      wIn.disabled = Boolean(disabled);
      wIn.setAttribute("data-cfg-webhook-retry-base-wait", String(i));
      wIn.addEventListener("input", () => {
        const next = V.cloneValue(getWorkingValue());
        next[i].retry_base_wait = wIn.value;
        onEdit(next);
      });
      wCell.append(wLbl, wIn);

      timingGrid.append(tCell, rCell, wCell);
      card.appendChild(timingGrid);
      wrap.appendChild(card);
    }

    const footer = makeEl("div", "rt-editor-footer");
    const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.addWebhook", null, "Add Webhook"));
    btnAdd.type = "button";
    btnAdd.disabled = Boolean(disabled);
    btnAdd.setAttribute("data-cfg-webhook-add", "");
    btnAdd.addEventListener("click", () => {
      const next = V.cloneValue(getWorkingValue());
      next.push({
        url: "",
        origUrl: "",
        origHasSecret: false,
        secret: "",
        secretMode: "plain",
        headers: [],
        events: [],
        timeout: "10s",
        max_retries: "",
        retry_base_wait: "500ms",
      });
      onEditAndRender(next);
    });
    footer.appendChild(btnAdd);
    wrap.appendChild(footer);
    return { element: wrap, input: null, focusEl: btnAdd, hasLabelTarget: false };
  }

  function buildWatchDirsWidget(ctx) {
    const { disabled, t, getWorkingValue, onEdit, onEditAndRender } = ctx;
    const rows = Array.isArray(getWorkingValue()) ? getWorkingValue() : [];
    const wrap = makeEl("div", "rt-editor-list");
    wrap.setAttribute("data-cfg-editor", "watch-dirs");

    if (rows.length === 0) {
      wrap.appendChild(makeEl("div", "rt-editor-empty", t("cfg.ui.watchDirsEmpty", null, "No watch directories configured.")));
    }

    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const card = makeEl("div", "rt-editor-row");
      card.setAttribute("data-cfg-watch-dir-row", String(i));

      const head = makeEl("div", "rt-editor-row-head");
      head.appendChild(makeEl("span", "rt-editor-row-title", t("cfg.ui.watchDirRowTitle", { index: i + 1 }, "Watch Directory #" + (i + 1))));
      const acts = makeEl("div", "rt-editor-row-actions");

      const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveUp", null, "Up"));
      btnUp.type = "button";
      btnUp.disabled = Boolean(disabled) || i === 0;
      btnUp.setAttribute("data-cfg-watch-dir-up", String(i));
      btnUp.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i <= 0 || i >= next.length) return;
        const tmp = next[i - 1];
        next[i - 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveDown", null, "Down"));
      btnDown.type = "button";
      btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
      btnDown.setAttribute("data-cfg-watch-dir-down", String(i));
      btnDown.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        if (i < 0 || i >= next.length - 1) return;
        const tmp = next[i + 1];
        next[i + 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDel = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
      btnDel.type = "button";
      btnDel.disabled = Boolean(disabled);
      btnDel.setAttribute("data-cfg-watch-dir-remove", String(i));
      btnDel.addEventListener("click", () => {
        const next = V.cloneValue(getWorkingValue());
        next.splice(i, 1);
        onEditAndRender(next);
      });

      acts.append(btnUp, btnDown, btnDel);
      head.appendChild(acts);
      card.appendChild(head);

      function makeTextCell(prop, labelKey, labelFallback, placeholder, ltr) {
        const cell = makeEl("div", "rt-editor-cell");
        const id = "cfg-wd-" + i + "-" + prop;
        const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
        lbl.setAttribute("for", id);
        const inp = document.createElement("input");
        inp.type = "text";
        inp.id = id;
        applyCodeTextAttrs(inp, ltr);
        if (placeholder) inp.placeholder = placeholder;
        inp.value = String(row[prop] ?? "");
        inp.disabled = Boolean(disabled);
        inp.setAttribute("data-cfg-watch-dir-" + prop.replace(/_/g, "-"), String(i));
        inp.addEventListener("input", () => {
          const next = V.cloneValue(getWorkingValue());
          next[i][prop] = inp.value;
          onEdit(next);
        });
        cell.append(lbl, inp);
        return cell;
      }

      function makeSelectCell(prop, labelKey, labelFallback, options) {
        const cell = makeEl("div", "rt-editor-cell");
        const id = "cfg-wd-" + i + "-" + prop;
        const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
        lbl.setAttribute("for", id);
        const sel = document.createElement("select");
        sel.className = "select-control";
        sel.id = id;
        sel.disabled = Boolean(disabled);
        sel.setAttribute("data-cfg-watch-dir-" + prop.replace(/_/g, "-"), String(i));
        for (const optVal of options) {
          const opt = document.createElement("option");
          opt.value = optVal;
          opt.textContent = optVal;
          if (String(row[prop] || "rename") === optVal) opt.selected = true;
          sel.appendChild(opt);
        }
        sel.addEventListener("change", () => {
          const next = V.cloneValue(getWorkingValue());
          next[i][prop] = sel.value;
          onEdit(next);
        });
        cell.append(lbl, sel);
        return cell;
      }

      const primaryGrid = makeEl("div", "rt-editor-grid-3");
      primaryGrid.append(
        makeTextCell("id", i18nKey("cfg.ui.watchDirId"), "ID", "main", true),
        makeTextCell("path", i18nKey("cfg.ui.watchDirPath"), "Directory Path", "/watch/torrents", true),
        makeTextCell("save_dir", i18nKey("cfg.ui.watchDirSaveDir"), "Save Directory (optional)", "/downloads", true)
      );
      card.appendChild(primaryGrid);

      const metaGrid = makeEl("div", "rt-editor-grid-3");
      metaGrid.append(
        makeTextCell("category", i18nKey("cfg.ui.watchDirCategory"), "Category (optional)", "anime", false),
        makeTextCell("tags", i18nKey("cfg.ui.watchDirTags"), "Tags (comma-separated)", "pt, 1080p", false),
        makeTextCell("patterns", i18nKey("cfg.ui.watchDirPatterns"), "File Extensions", ".torrent, .magnet, .urls, .txt", true)
      );
      card.appendChild(metaGrid);

      const policyGrid = makeEl("div", "rt-editor-grid-3");
      policyGrid.append(
        makeSelectCell("on_success", i18nKey("cfg.ui.watchDirOnSuccess"), "On Success", V.WATCH_ON_SUCCESS_OPTIONS),
        makeSelectCell("on_error", i18nKey("cfg.ui.watchDirOnError"), "On Error", V.WATCH_ON_ERROR_OPTIONS)
      );
      card.appendChild(policyGrid);

      const flagsGrid = makeEl("div", "rt-days-grid");
      const flagDefs = [
        { prop: "enabled", labelKey: i18nKey("cfg.ui.watchDirEnabled"), label: "Enabled" },
        { prop: "recursive", labelKey: i18nKey("cfg.ui.watchDirRecursive"), label: "Recursive" },
        { prop: "map_subdirs_to_category", labelKey: i18nKey("cfg.ui.watchDirMapSubdirs"), label: "Map Subdirs to Category" },
        { prop: "auto_create_category", labelKey: i18nKey("cfg.ui.watchDirAutoCreateCat"), label: "Auto-Create Category" },
        { prop: "paused", labelKey: i18nKey("cfg.ui.watchDirPaused"), label: "Add Paused" },
      ];
      for (const fd of flagDefs) {
        const lbl = makeEl("label", "checkbox-label rt-day-chip");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = fd.prop === "enabled" ? row.enabled !== false : Boolean(row[fd.prop]);
        cb.disabled = Boolean(disabled);
        cb.setAttribute("data-cfg-watch-dir-" + fd.prop.replace(/_/g, "-"), String(i));
        cb.addEventListener("change", () => {
          const next = V.cloneValue(getWorkingValue());
          next[i][fd.prop] = Boolean(cb.checked);
          onEdit(next);
        });
        lbl.append(cb, makeEl("span", "", t(fd.labelKey, null, fd.label)));
        flagsGrid.appendChild(lbl);
      }
      card.appendChild(flagsGrid);
      wrap.appendChild(card);
    }

    const footer = makeEl("div", "rt-editor-footer");
    const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.addWatchDir", null, "Add Watch Directory"));
    btnAdd.type = "button";
    btnAdd.disabled = Boolean(disabled);
    btnAdd.setAttribute("data-cfg-watch-dir-add", "");
    btnAdd.addEventListener("click", () => {
      const next = V.cloneValue(getWorkingValue());
      next.push({
        id: "watch-" + (next.length + 1),
        path: "",
        enabled: true,
        recursive: false,
        map_subdirs_to_category: false,
        auto_create_category: false,
        category: "",
        tags: "",
        save_dir: "",
        paused: false,
        on_success: "rename",
        on_error: "rename",
        patterns: V.DEFAULT_WATCH_DIR_PATTERNS.join(", "),
      });
      onEditAndRender(next);
    });
    footer.appendChild(btnAdd);
    wrap.appendChild(footer);
    return { element: wrap, input: null, focusEl: btnAdd, hasLabelTarget: false };
  }

  function buildRawJsonEditor(ctx) {
    const { field, inputId, disabled, errText, currentVal, onEdit } = ctx;
    const input = document.createElement("textarea");
    input.id = inputId;
    input.rows = 5;
    applyCodeTextAttrs(input, true);
    input.disabled = Boolean(disabled);
    input.setAttribute("data-cfg-input", field.key);
    input.value = typeof currentVal === "string" ? currentVal : JSON.stringify(currentVal ?? null, null, 2);
    if (errText) input.classList.add("field-invalid");
    input.addEventListener("input", () => onEdit(input.value));
    return { element: input, input, focusEl: input, hasLabelTarget: true };
  }

  const JSON_WIDGETS = Object.freeze({
    "proxy.rules": buildProxyRulesWidget,
    "schedule.windows": buildScheduleWindowsWidget,
    "hooks.webhooks": buildWebhooksWidget,
    "automation.watch.dirs": buildWatchDirsWidget,
  });

  function buildPresetRow(presets, input, currentVal, disabled, t, onSelect, labelKey, labelFallback) {
    const row = makeEl("div", "opt-presets");
    row.appendChild(makeEl("span", "opt-presets-label", t(labelKey, null, labelFallback)));
    const buttons = [];
    for (const preset of presets) {
      const btn = makeEl("button", "opt-preset-btn", preset === "0" ? t("cfg.ui.presetUnlimited", null, "0 (Unlimited)") : preset);
      btn.type = "button";
      btn.disabled = Boolean(disabled);
      btn.setAttribute("data-cfg-preset", preset);
      if (String(currentVal ?? "").trim() === preset) {
        btn.classList.add("is-active");
      }
      btn.addEventListener("click", () => {
        if (disabled) return;
        input.value = preset;
        onSelect(preset);
      });
      row.appendChild(btn);
      buttons.push({ value: preset, btn });
    }
    return { row, buttons };
  }

  function buildFieldControl(ctx) {
    const { field, inputId, disabled, errText, currentVal, placeholder, t, kakera, onEdit, onBadInput } = ctx;
    const kind = field.value_kind;
    const secretKind = field.secret_kind || "";

    if (kind === "json") {
      const builder = JSON_WIDGETS[field.key];
      if (typeof builder === "function") {
        return builder(ctx);
      }
      return buildRawJsonEditor(ctx);
    }

    if (secretKind === "scalar") {
      return buildScalarSecretControl(ctx);
    }
    if (secretKind === "composite" && kind === "string") {
      return buildCompositeStringSecretControl(ctx);
    }
    if (secretKind === "composite" && kind === "string_slice") {
      return buildHeaderSliceControl(ctx);
    }

    if (kind === "bool") {
      const label = makeEl("label", "cfg-switch-label");
      const input = document.createElement("input");
      input.type = "checkbox";
      input.setAttribute("switch", "");
      input.className = "cfg-switch-input";
      input.id = inputId;
      input.checked = Boolean(currentVal);
      input.disabled = Boolean(disabled);
      input.setAttribute("data-cfg-input", field.key);
      const stateText = makeEl(
        "span",
        "cfg-switch-text",
        input.checked ? t("cfg.boolTrue", null, "Enabled (true)") : t("cfg.boolFalse", null, "Disabled (false)")
      );
      input.addEventListener("change", () => {
        const checked = Boolean(input.checked);
        stateText.textContent = checked
          ? t("cfg.boolTrue", null, "Enabled (true)")
          : t("cfg.boolFalse", null, "Disabled (false)");
        onEdit(checked);
      });
      label.append(input, stateText);
      return { element: label, input, focusEl: input, hasLabelTarget: true };
    }

    if (kind === "enum") {
      const input = document.createElement("select");
      input.className = "select-control";
      input.id = inputId;
      input.disabled = Boolean(disabled);
      input.setAttribute("data-cfg-input", field.key);
      const opts = Array.isArray(field.enum_values) && field.enum_values.length > 0
        ? field.enum_values
        : currentVal !== undefined && currentVal !== null && String(currentVal) !== ""
          ? [String(currentVal)]
          : [];
      for (const optVal of opts) {
        const opt = document.createElement("option");
        opt.value = optVal;
        opt.textContent = optVal;
        if (String(currentVal) === optVal) opt.selected = true;
        input.appendChild(opt);
      }
      if (errText) input.classList.add("field-invalid");
      input.addEventListener("change", () => onEdit(input.value));
      return { element: input, input, focusEl: input, hasLabelTarget: true };
    }

    if (kind === "int" || kind === "float") {
      const hint = V.getFieldHint(field.key, kind, secretKind);
      const input = document.createElement("input");
      input.type = "number";
      input.id = inputId;
      input.inputMode = kind === "int" ? "numeric" : "decimal";
      input.step = kind === "int" ? "1" : typeof hint.step === "string" ? hint.step : "any";
      if (typeof hint.min === "number") input.min = String(hint.min);
      if (typeof hint.max === "number") input.max = String(hint.max);
      if (placeholder) input.placeholder = placeholder;
      input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
      input.disabled = Boolean(disabled);
      input.setAttribute("data-cfg-input", field.key);
      if (errText) input.classList.add("field-invalid");
      disableWheelOnNumberInput(input);
      input.addEventListener("input", () => {
        if (typeof onBadInput === "function") {
          onBadInput(Boolean(input.validity && input.validity.badInput));
        }
        onEdit(input.value);
      });
      return { element: input, input, focusEl: input, hasLabelTarget: true };
    }

    if (kind === "string_slice") {
      const input = document.createElement("textarea");
      input.id = inputId;
      input.rows = 4;
      applyCodeTextAttrs(input, true);
      if (placeholder) input.placeholder = placeholder;
      input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
      input.disabled = Boolean(disabled);
      input.setAttribute("data-cfg-input", field.key);
      if (errText) input.classList.add("field-invalid");
      input.addEventListener("input", () => onEdit(input.value));
      return { element: input, input, focusEl: input, hasLabelTarget: true };
    }

    if (kind === "byte_size" || kind === "byte_rate") {
      const frag = makeEl("div", "cfg-compound-control");
      const input = document.createElement("input");
      input.type = "text";
      input.id = inputId;
      applyCodeTextAttrs(input, true);
      if (placeholder) input.placeholder = placeholder;
      input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
      input.disabled = Boolean(disabled);
      input.setAttribute("data-cfg-input", field.key);
      if (errText) input.classList.add("field-invalid");
      frag.appendChild(input);

      let presetButtons = null;
      if (kind === "byte_rate") {
        const presetBuilt = buildPresetRow(
          SPEED_PRESETS,
          input,
          currentVal,
          disabled,
          t,
          (val) => onEdit(val),
          i18nKey("cfg.ui.speedPresets"),
          "Presets:"
        );
        presetButtons = presetBuilt.buttons;
        frag.appendChild(presetBuilt.row);
      }

      const hintStr = formatBytesHint(field, currentVal, kakera);
      const bytesHint = makeEl("div", "rt-field-meta" + (hintStr ? "" : " hidden"), hintStr);
      frag.appendChild(bytesHint);

      input.addEventListener("input", () => onEdit(input.value));
      return { element: frag, input, focusEl: input, hasLabelTarget: true, bytesHint, presetButtons };
    }

    if (kind === "seed_time") {
      const frag = makeEl("div", "cfg-compound-control");
      const input = document.createElement("input");
      input.type = "text";
      input.id = inputId;
      applyCodeTextAttrs(input, true);
      input.placeholder = placeholder || "unlimited";
      input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
      input.disabled = Boolean(disabled);
      input.setAttribute("data-cfg-input", field.key);
      if (errText) input.classList.add("field-invalid");
      frag.appendChild(input);

      const presetBuilt = buildPresetRow(
        SEED_TIME_PRESETS,
        input,
        currentVal,
        disabled,
        t,
        (val) => onEdit(val),
        i18nKey("cfg.ui.seedTimePresets"),
        "Presets:"
      );
      frag.appendChild(presetBuilt.row);
      input.addEventListener("input", () => onEdit(input.value));
      return {
        element: frag,
        input,
        focusEl: input,
        hasLabelTarget: true,
        presetButtons: presetBuilt.buttons,
      };
    }

    // duration & string
    const input = document.createElement("input");
    input.type = "text";
    input.id = inputId;
    const isCodeField =
      kind === "duration" ||
      field.key.endsWith("_url") ||
      field.key.endsWith("_dir") ||
      field.key.endsWith("_file") ||
      field.key.endsWith("_path") ||
      field.key.endsWith("_prefix") ||
      field.key.endsWith("_addr") ||
      field.key.endsWith("_cert") ||
      field.key.endsWith("_key") ||
      field.key.endsWith(".endpoint") ||
      field.key.endsWith(".referer");
    applyCodeTextAttrs(input, isCodeField);
    if (placeholder) input.placeholder = placeholder;
    input.value = currentVal === undefined || currentVal === null ? "" : String(currentVal);
    input.disabled = Boolean(disabled);
    input.setAttribute("data-cfg-input", field.key);
    if (errText) input.classList.add("field-invalid");
    input.addEventListener("input", () => onEdit(input.value));
    return { element: input, input, focusEl: input, hasLabelTarget: true };
  }

  globalThis.kakeraConfigWidgets = Object.freeze({
    RENDERABLE_VALUE_KINDS,
    JSON_WIDGETS,
    SECRET_INTENT,
    SPEED_PRESETS,
    SEED_TIME_PRESETS,
    formatBytesHint,
    buildFieldControl,
  });
})();
