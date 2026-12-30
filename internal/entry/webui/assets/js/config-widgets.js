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

  let relocateRawJsonMode = false;
  let relocateImportOpen = false;
  let relocateImportText = "";
  let relocateImportError = "";

  function resetTransientState() {
    relocateRawJsonMode = false;
    relocateImportOpen = false;
    relocateImportText = "";
    relocateImportError = "";
  }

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

  function buildRelocateRulesWidget(ctx) {
    const { field, inputId, disabled, errText, t, getWorkingValue, getServerRawValue, onEdit, onEditAndRender, onEditCheckPreserve, onTestRelocateRule } = ctx;
    const onPreserveEdit = typeof onEditCheckPreserve === "function" ? onEditCheckPreserve : onEdit;
    const rawWorking = getWorkingValue();
    const serverRules = Array.isArray(getServerRawValue()) ? getServerRawValue() : [];
    const wrap = makeEl("div", "rt-editor-list");
    wrap.setAttribute("data-cfg-editor", "relocate-rules");

    const modeBar = makeEl("div", "rt-editor-row-head");
    const modeGroup = makeEl("div", "rt-editor-row-actions");
    const btnCards = makeEl(
      "button",
      "btn btn-xs " + (!relocateRawJsonMode ? "btn-primary" : "btn-secondary"),
      t("cfg.ui.relocateModeCards", null, "Structured Editor")
    );
    btnCards.type = "button";
    btnCards.disabled = Boolean(disabled);
    btnCards.setAttribute("data-cfg-relocate-mode", "cards");
    btnCards.addEventListener("click", () => {
      if (!relocateRawJsonMode) return;
      relocateImportError = "";
      const cur = getWorkingValue();
      if (typeof cur === "string") {
        try {
          const parsed = JSON.parse(cur);
          if (!Array.isArray(parsed)) {
            onEditAndRender(cur);
            return;
          }
          relocateRawJsonMode = false;
          onEditAndRender(V.toRelocateRulesDraft(parsed, serverRules));
          return;
        } catch (_) {
          onEditAndRender(cur);
          return;
        }
      }
      relocateRawJsonMode = false;
      onEditAndRender(cur);
    });

    const btnJson = makeEl(
      "button",
      "btn btn-xs " + (relocateRawJsonMode ? "btn-primary" : "btn-secondary"),
      t("cfg.ui.relocateModeRawJson", null, "Raw JSON")
    );
    btnJson.type = "button";
    btnJson.disabled = Boolean(disabled);
    btnJson.setAttribute("data-cfg-relocate-mode", "json");
    btnJson.addEventListener("click", () => {
      if (relocateRawJsonMode) return;
      relocateImportError = "";
      relocateRawJsonMode = true;
      onEditAndRender(getWorkingValue());
    });
    modeGroup.append(btnCards, btnJson);

    const importGroup = makeEl("div", "rt-editor-row-actions");
    const btnImport = makeEl("button", "btn btn-xs " + (relocateImportOpen ? "btn-primary" : "btn-secondary"), t("cfg.ui.relocateImportJsonBtn", null, "Import JSON"));
    btnImport.type = "button";
    btnImport.disabled = Boolean(disabled);
    btnImport.setAttribute("data-cfg-relocate-import-toggle", "true");
    btnImport.setAttribute("aria-expanded", relocateImportOpen ? "true" : "false");
    btnImport.addEventListener("click", () => {
      relocateImportOpen = !relocateImportOpen;
      relocateImportError = "";
      onEditAndRender(getWorkingValue());
    });
    importGroup.appendChild(btnImport);
    modeBar.append(modeGroup, importGroup);
    wrap.appendChild(modeBar);

    if (relocateImportOpen) {
      const impPanel = makeEl("div", "rt-editor-row");
      impPanel.setAttribute("data-cfg-relocate-import-panel", "true");
      const impTa = document.createElement("textarea");
      impTa.rows = 5;
      applyCodeTextAttrs(impTa, true);
      impTa.disabled = Boolean(disabled);
      impTa.setAttribute("data-cfg-relocate-import-input", "true");
      impTa.placeholder = t("cfg.ui.relocateImportJsonPlaceholder", null, "Paste a single rule JSON object or array to append...");
      impTa.value = relocateImportText;
      const impErrEl = makeEl("div", "opt-error" + (relocateImportError ? "" : " hidden"), relocateImportError);
      impErrEl.setAttribute("role", "alert");
      impErrEl.setAttribute("data-cfg-relocate-import-error", "true");
      const showImportError = (msg) => {
        relocateImportError = String(msg || "");
        impErrEl.textContent = relocateImportError;
        impErrEl.classList.toggle("hidden", !relocateImportError);
      };
      const closeImport = (nextVal) => {
        relocateImportOpen = false;
        relocateImportText = "";
        relocateImportError = "";
        onEditAndRender(nextVal);
      };
      impTa.addEventListener("input", () => {
        relocateImportText = impTa.value;
        if (relocateImportError) showImportError("");
      });
      const impActs = makeEl("div", "rt-editor-row-actions");
      const btnApplyImp = makeEl("button", "btn btn-primary btn-xs", t("cfg.ui.relocateImportJsonApply", null, "Append Rules"));
      btnApplyImp.type = "button";
      btnApplyImp.disabled = Boolean(disabled);
      btnApplyImp.setAttribute("data-cfg-relocate-import-apply", "true");
      btnApplyImp.addEventListener("click", () => {
        const cur = getWorkingValue();
        let existingList;
        if (relocateRawJsonMode) {
          const curStr = typeof cur === "string" ? cur : V.serializeRelocateDraftToJson(cur);
          try {
            existingList = JSON.parse(curStr);
          } catch (_) {
            showImportError(t("cfg.err.invalidJson", null, "Enter valid JSON."));
            return;
          }
          if (!Array.isArray(existingList)) {
            showImportError(t("cfg.err.relocateRulesMustBeArray", null, "Relocate rules must be a JSON array."));
            return;
          }
        } else {
          existingList = Array.isArray(cur) ? V.cloneValue(cur) : [];
        }
        const parsedRes = V.parseRelocateImportJson(relocateImportText, existingList);
        if (!parsedRes.ok) {
          showImportError(t(parsedRes.error.key, parsedRes.error.params, parsedRes.error.fallback));
          return;
        }
        closeImport(
          relocateRawJsonMode
            ? JSON.stringify(existingList.concat(parsedRes.wireRules), null, 2)
            : existingList.concat(parsedRes.rules)
        );
      });
      const btnCancelImp = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.relocateImportJsonCancel", null, "Cancel"));
      btnCancelImp.type = "button";
      btnCancelImp.disabled = Boolean(disabled);
      btnCancelImp.setAttribute("data-cfg-relocate-import-cancel", "true");
      btnCancelImp.addEventListener("click", () => closeImport(getWorkingValue()));
      impActs.append(btnApplyImp, btnCancelImp);
      impPanel.append(impTa, impErrEl, impActs);
      wrap.appendChild(impPanel);
    }

    if (relocateRawJsonMode) {
      const ta = document.createElement("textarea");
      ta.id = inputId;
      ta.rows = 12;
      applyCodeTextAttrs(ta, true);
      ta.disabled = Boolean(disabled);
      ta.setAttribute("data-cfg-input", field.key);
      ta.setAttribute("data-cfg-relocate-raw-json", "");
      ta.value = typeof rawWorking === "string" ? rawWorking : V.serializeRelocateDraftToJson(rawWorking);
      if (errText) ta.classList.add("field-invalid");
      ta.addEventListener("input", () => onEdit(ta.value));
      wrap.appendChild(ta);
      wrap.appendChild(
        makeEl(
          "div",
          "cfg-inline-note",
          t(
            "cfg.ui.relocateRawJsonNote",
            null,
            "Unmodified [REDACTED] sensitive headers on existing rules (matched by rule ID and locator index) are preserved on save."
          )
        )
      );
      return { element: wrap, input: ta, focusEl: ta, hasLabelTarget: true };
    }

    const rows = Array.isArray(rawWorking) ? rawWorking : [];
    if (rows.length === 0) {
      wrap.appendChild(makeEl("div", "rt-editor-empty", t("cfg.ui.relocateRulesEmpty", null, "No auto-relocate rules configured.")));
    }

    function cloneRules() {
      const cur = getWorkingValue();
      return Array.isArray(cur) ? V.cloneValue(cur) : [];
    }

    function buildKVSection(titleText, addBtnText, rowsArr, keyPlaceholder, valPlaceholder, attrPrefix, onChangeRows, isEnv) {
      const sec = makeEl("div", "rt-editor-cell");
      const hdr = makeEl("div", "rt-editor-row-head");
      hdr.appendChild(makeEl("span", "rt-editor-sublabel", titleText));
      const btnAdd = makeEl("button", "btn btn-ghost btn-xs", addBtnText);
      btnAdd.type = "button";
      btnAdd.disabled = Boolean(disabled);
      btnAdd.setAttribute("data-cfg-" + attrPrefix + "-add", "");
      btnAdd.addEventListener("click", () => {
        const next = V.cloneValue(rowsArr);
        next.push({ key: "", value: "" });
        onChangeRows(next, true);
      });
      hdr.appendChild(btnAdd);
      sec.appendChild(hdr);
      if (rowsArr.length > 0) {
        const list = makeEl("div", "rt-headers-list");
        for (let k = 0; k < rowsArr.length; k++) {
          const item = rowsArr[k] || {};
          const rowEl = makeEl("div", "rt-header-row");
          const kIn = document.createElement("input");
          kIn.type = "text";
          applyCodeTextAttrs(kIn, true);
          kIn.placeholder = keyPlaceholder;
          kIn.setAttribute("aria-label", keyPlaceholder);
          kIn.value = String(item.key ?? "");
          kIn.disabled = Boolean(disabled);
          kIn.setAttribute("data-cfg-" + attrPrefix + "-key", String(k));
          kIn.addEventListener("input", () => {
            const next = V.cloneValue(rowsArr);
            next[k].key = kIn.value;
            onChangeRows(next, false);
          });

          const vIn = document.createElement("input");
          vIn.type = "text";
          applyCodeTextAttrs(vIn, true);
          vIn.placeholder = valPlaceholder;
          vIn.setAttribute("aria-label", valPlaceholder);
          vIn.value = String(item.value ?? "");
          vIn.disabled = Boolean(disabled);
          vIn.setAttribute("data-cfg-" + attrPrefix + "-val", String(k));
          if (isEnv) vIn.setAttribute("data-cfg-relocate-env-input", "true");
          vIn.addEventListener("input", () => {
            const next = V.cloneValue(rowsArr);
            next[k].value = vIn.value;
            onChangeRows(next, false);
          });

          const btnDel = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
          btnDel.type = "button";
          btnDel.disabled = Boolean(disabled);
          btnDel.setAttribute("data-cfg-" + attrPrefix + "-remove", String(k));
          btnDel.addEventListener("click", () => {
            const next = V.cloneValue(rowsArr);
            next.splice(k, 1);
            onChangeRows(next, true);
          });
          rowEl.append(kIn, vIn, btnDel);
          list.appendChild(rowEl);
        }
        sec.appendChild(list);
      }
      return sec;
    }

    for (let i = 0; i < rows.length; i++) {
      const row = rows[i] || {};
      const card = makeEl("div", "rt-editor-row");
      card.setAttribute("data-cfg-relocate-rule-row", String(i));

      const head = makeEl("div", "rt-editor-row-head");
      head.appendChild(
        makeEl("span", "rt-editor-row-title", t("cfg.ui.relocateRuleRowTitle", { index: i + 1 }, "Relocate Rule #" + (i + 1)))
      );
      const acts = makeEl("div", "rt-editor-row-actions");

      if (typeof onTestRelocateRule === "function") {
        const btnTest = makeEl("button", "btn btn-secondary btn-xs", t("cfg.ui.relocateTestRuleBtn", null, "Test"));
        btnTest.type = "button";
        btnTest.disabled = Boolean(disabled);
        btnTest.setAttribute("data-cfg-relocate-rule-test", String(i));
        btnTest.addEventListener("click", () => {
          const curRows = cloneRules();
          const curRow = curRows[i];
          if (!curRow) return;
          const id = String(curRow.id ?? "").trim();
          const srv = id ? serverRules.find((sr) => sr && String(sr.id || "") === id) : null;
          if (srv && V.valuesEqual(field, [curRow], [srv])) {
            onTestRelocateRule({ mode: "saved", ruleId: id });
            return;
          }
          const wire = V.draftRuleToWire(curRow, true);
          onTestRelocateRule({
            mode: "draft",
            draftJson: JSON.stringify(wire, null, 2),
            redactedNotice: V.hasRelocateRedactedHeaders(wire),
          });
        });
        acts.appendChild(btnTest);
      }

      const btnUp = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveUp", null, "Up"));
      btnUp.type = "button";
      btnUp.disabled = Boolean(disabled) || i === 0;
      btnUp.setAttribute("data-cfg-relocate-rule-up", String(i));
      btnUp.addEventListener("click", () => {
        const next = cloneRules();
        if (i <= 0 || i >= next.length) return;
        const tmp = next[i - 1];
        next[i - 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDown = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveDown", null, "Down"));
      btnDown.type = "button";
      btnDown.disabled = Boolean(disabled) || i === rows.length - 1;
      btnDown.setAttribute("data-cfg-relocate-rule-down", String(i));
      btnDown.addEventListener("click", () => {
        const next = cloneRules();
        if (i < 0 || i >= next.length - 1) return;
        const tmp = next[i + 1];
        next[i + 1] = next[i];
        next[i] = tmp;
        onEditAndRender(next);
      });

      const btnDel = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
      btnDel.type = "button";
      btnDel.disabled = Boolean(disabled);
      btnDel.setAttribute("data-cfg-relocate-rule-remove", String(i));
      btnDel.addEventListener("click", () => {
        const next = cloneRules();
        next.splice(i, 1);
        onEditAndRender(next);
      });
      acts.append(btnUp, btnDown, btnDel);
      head.appendChild(acts);
      card.appendChild(head);

      function makeRuleTextCell(prop, labelKey, labelFallback, placeholder, ltr) {
        const cell = makeEl("div", "rt-editor-cell");
        const id = "cfg-rel-" + i + "-" + prop;
        const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
        lbl.setAttribute("for", id);
        const inp = document.createElement("input");
        inp.type = "text";
        inp.id = id;
        applyCodeTextAttrs(inp, ltr);
        if (placeholder) inp.placeholder = placeholder;
        inp.value = String(row[prop] ?? "");
        inp.disabled = Boolean(disabled);
        inp.setAttribute("data-cfg-relocate-rule-" + prop.replace(/_/g, "-"), String(i));
        inp.addEventListener("input", () => {
          const next = cloneRules();
          next[i][prop] = inp.value;
          if (prop === "id") onPreserveEdit(next);
          else onEdit(next);
        });
        cell.append(lbl, inp);
        return cell;
      }

      function makeRuleSelectCell(prop, labelKey, labelFallback, options, defVal) {
        const cell = makeEl("div", "rt-editor-cell");
        const id = "cfg-rel-" + i + "-" + prop;
        const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
        lbl.setAttribute("for", id);
        const sel = document.createElement("select");
        sel.className = "select-control";
        sel.id = id;
        sel.disabled = Boolean(disabled);
        sel.setAttribute("data-cfg-relocate-rule-" + prop.replace(/_/g, "-"), String(i));
        for (const optVal of options) {
          const opt = document.createElement("option");
          opt.value = optVal;
          opt.textContent = optVal;
          if (String(row[prop] || defVal) === optVal) opt.selected = true;
          sel.appendChild(opt);
        }
        sel.addEventListener("change", () => {
          const next = cloneRules();
          next[i][prop] = sel.value;
          onEdit(next);
        });
        cell.append(lbl, sel);
        return cell;
      }

      const topGrid = makeEl("div", "rt-editor-grid-3");
      topGrid.append(
        makeRuleTextCell("id", i18nKey("cfg.ui.relocateRuleId"), "Rule ID", "media-sync", true),
        makeRuleSelectCell("source_check", i18nKey("cfg.ui.relocateSourceCheck"), "Source Check", V.RELOCATE_SOURCE_CHECKS, "any_missing"),
        makeRuleSelectCell("verify_mode", i18nKey("cfg.ui.relocateVerifyMode"), "Verify Mode", V.RELOCATE_VERIFY_MODES, "auto")
      );
      card.appendChild(topGrid);

      const metaGrid = makeEl("div", "rt-editor-grid-3");
      metaGrid.append(
        makeRuleTextCell("categories", i18nKey("cfg.ui.relocateMatchCategories"), "Categories (comma-separated, optional)", "movies, tv", false),
        makeRuleTextCell("tags", i18nKey("cfg.ui.relocateMatchTags"), "Tags (comma-separated, optional)", "4k, archive", false),
        makeRuleTextCell("settle_delay", i18nKey("cfg.ui.relocateSettleDelay"), "Settle Delay Override (optional)", "0s", true)
      );
      card.appendChild(metaGrid);

      const prefCell = makeEl("div", "rt-editor-cell");
      const prefId = "cfg-rel-" + i + "-source-prefixes";
      const prefLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.relocateMatchSourcePrefixes", null, "Source Directory Prefixes (one per line)"));
      prefLbl.setAttribute("for", prefId);
      const prefTa = document.createElement("textarea");
      prefTa.id = prefId;
      prefTa.rows = 2;
      applyCodeTextAttrs(prefTa, true);
      prefTa.placeholder = "/downloads/completed";
      prefTa.value = String(row.source_prefixes ?? "");
      prefTa.disabled = Boolean(disabled);
      prefTa.setAttribute("data-cfg-relocate-rule-source-prefixes", String(i));
      prefTa.addEventListener("input", () => {
        const next = cloneRules();
        next[i].source_prefixes = prefTa.value;
        onEdit(next);
      });
      prefCell.append(prefLbl, prefTa);
      card.appendChild(prefCell);

      const protoLbl = makeEl("div", "rt-editor-sublabel", t("cfg.ui.relocateMatchProtocols", null, "Protocols (default: bt)"));
      const protoGrid = makeEl("div", "rt-days-grid");
      const activeProtos = new Set(Array.isArray(row.protocols) ? row.protocols : ["bt"]);
      for (const p of V.RELOCATE_MATCH_PROTOCOLS) {
        const lbl = makeEl("label", "checkbox-label rt-day-chip");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = activeProtos.has(p);
        cb.disabled = Boolean(disabled);
        cb.setAttribute("data-cfg-relocate-rule-protocol", i + ":" + p);
        cb.addEventListener("change", () => {
          const next = cloneRules();
          const set = new Set(Array.isArray(next[i].protocols) ? next[i].protocols : []);
          if (cb.checked) set.add(p);
          else set.delete(p);
          next[i].protocols = Array.from(set);
          onEdit(next);
        });
        lbl.append(cb, makeEl("span", "", p));
        protoGrid.appendChild(lbl);
      }
      card.append(protoLbl, protoGrid);

      const stateLbl = makeEl("div", "rt-editor-sublabel", t("cfg.ui.relocateMatchStates", null, "Task States (default: seeding, error:not_found)"));
      const stateGrid = makeEl("div", "rt-days-grid");
      const activeStates = new Set(Array.isArray(row.states) ? row.states : ["seeding", "error:not_found"]);
      for (const st of V.RELOCATE_MATCH_STATES) {
        const lbl = makeEl("label", "checkbox-label rt-day-chip");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = activeStates.has(st);
        cb.disabled = Boolean(disabled);
        cb.setAttribute("data-cfg-relocate-rule-state", i + ":" + st);
        cb.addEventListener("change", () => {
          const next = cloneRules();
          const set = new Set(Array.isArray(next[i].states) ? next[i].states : []);
          if (cb.checked) set.add(st);
          else set.delete(st);
          next[i].states = Array.from(set);
          onEdit(next);
        });
        lbl.append(cb, makeEl("span", "", st));
        stateGrid.appendChild(lbl);
      }
      card.append(stateLbl, stateGrid);

      const actionFlags = makeEl("div", "rt-days-grid");
      const ruleFlagDefs = [
        { prop: "enabled", labelKey: i18nKey("cfg.ui.relocateRuleEnabled"), label: "Enabled", defTrue: true },
        { prop: "auto_resume", labelKey: i18nKey("cfg.ui.relocateActionAutoResume"), label: "Auto Resume", defTrue: true },
        { prop: "resume", labelKey: i18nKey("cfg.ui.relocateActionResume"), label: "Resume After Move", defTrue: true },
        { prop: "dry_run", labelKey: i18nKey("cfg.ui.relocateActionDryRun"), label: "Dry Run", defTrue: false },
      ];
      for (const fd of ruleFlagDefs) {
        const lbl = makeEl("label", "checkbox-label rt-day-chip");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = fd.defTrue ? row[fd.prop] !== false : Boolean(row[fd.prop]);
        cb.disabled = Boolean(disabled);
        cb.setAttribute("data-cfg-relocate-rule-" + fd.prop.replace(/_/g, "-"), String(i));
        cb.addEventListener("change", () => {
          const next = cloneRules();
          next[i][fd.prop] = Boolean(cb.checked);
          onEdit(next);
        });
        lbl.append(cb, makeEl("span", "", t(fd.labelKey, null, fd.label)));
        actionFlags.appendChild(lbl);
      }
      card.appendChild(actionFlags);

      const locHead = makeEl("div", "rt-editor-row-head");
      locHead.appendChild(makeEl("span", "rt-editor-sublabel", t("cfg.ui.relocateLocatorsTitle", null, "Locators")));
      const btnAddLoc = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.relocateAddLocator", null, "Add Locator"));
      btnAddLoc.type = "button";
      btnAddLoc.disabled = Boolean(disabled);
      btnAddLoc.setAttribute("data-cfg-relocate-locator-add", String(i));
      btnAddLoc.addEventListener("click", () => {
        const next = cloneRules();
        if (!Array.isArray(next[i].locators)) next[i].locators = [];
        next[i].locators.push(V.makeEmptyRelocateLocator("local_scan"));
        onEditAndRender(next);
      });
      locHead.appendChild(btnAddLoc);
      card.appendChild(locHead);

      const locators = Array.isArray(row.locators) ? row.locators : [];
      for (let j = 0; j < locators.length; j++) {
        const loc = locators[j] || {};
        const locType = String(loc.type || "local_scan");
        const locCard = makeEl("div", "rt-editor-row");
        locCard.setAttribute("data-cfg-relocate-locator-row", i + ":" + j);

        const lh = makeEl("div", "rt-editor-row-head");
        lh.appendChild(
          makeEl("span", "rt-editor-row-title", t("cfg.ui.relocateLocatorRowTitle", { index: j + 1 }, "Locator #" + (j + 1)))
        );
        const lActs = makeEl("div", "rt-editor-row-actions");

        const btnLocUp = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveUp", null, "Up"));
        btnLocUp.type = "button";
        btnLocUp.disabled = Boolean(disabled) || j === 0;
        btnLocUp.setAttribute("data-cfg-relocate-locator-up", i + ":" + j);
        btnLocUp.addEventListener("click", () => {
          const next = cloneRules();
          const arr = next[i].locators;
          if (j <= 0 || j >= arr.length) return;
          const tmp = arr[j - 1];
          arr[j - 1] = arr[j];
          arr[j] = tmp;
          onEditAndRender(next);
        });

        const btnLocDown = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.moveDown", null, "Down"));
        btnLocDown.type = "button";
        btnLocDown.disabled = Boolean(disabled) || j === locators.length - 1;
        btnLocDown.setAttribute("data-cfg-relocate-locator-down", i + ":" + j);
        btnLocDown.addEventListener("click", () => {
          const next = cloneRules();
          const arr = next[i].locators;
          if (j < 0 || j >= arr.length - 1) return;
          const tmp = arr[j + 1];
          arr[j + 1] = arr[j];
          arr[j] = tmp;
          onEditAndRender(next);
        });

        const btnLocDel = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
        btnLocDel.type = "button";
        btnLocDel.disabled = Boolean(disabled);
        btnLocDel.setAttribute("data-cfg-relocate-locator-remove", i + ":" + j);
        btnLocDel.addEventListener("click", () => {
          const next = cloneRules();
          next[i].locators.splice(j, 1);
          onEditAndRender(next);
        });
        lActs.append(btnLocUp, btnLocDown, btnLocDel);
        lh.appendChild(lActs);
        locCard.appendChild(lh);

        const typeCell = makeEl("div", "rt-editor-cell");
        const typeId = "cfg-rel-" + i + "-loc-" + j + "-type";
        const typeLbl = makeEl("label", "rt-editor-sublabel", t("cfg.ui.relocateLocatorType", null, "Locator Type"));
        typeLbl.setAttribute("for", typeId);
        const typeSel = document.createElement("select");
        typeSel.className = "select-control";
        typeSel.id = typeId;
        typeSel.disabled = Boolean(disabled);
        typeSel.setAttribute("data-cfg-relocate-locator-type", i + ":" + j);
        for (const lt of V.RELOCATE_LOCATOR_TYPES) {
          const opt = document.createElement("option");
          opt.value = lt;
          opt.textContent = lt;
          if (locType === lt) opt.selected = true;
          typeSel.appendChild(opt);
        }
        typeSel.addEventListener("change", () => {
          const next = cloneRules();
          const fresh = V.makeEmptyRelocateLocator(typeSel.value);
          fresh.allowed_roots = next[i].locators[j].allowed_roots || "";
          next[i].locators[j] = fresh;
          onEditAndRender(next);
        });
        typeCell.append(typeLbl, typeSel);
        locCard.appendChild(typeCell);

        function makeLocInput(prop, labelKey, labelFallback, placeholder, isTextarea, rowsCount) {
          const cell = makeEl("div", "rt-editor-cell");
          const id = "cfg-rel-" + i + "-loc-" + j + "-" + prop;
          const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
          lbl.setAttribute("for", id);
          const el = document.createElement(isTextarea ? "textarea" : "input");
          if (!isTextarea) el.type = "text";
          else el.rows = rowsCount || 3;
          el.id = id;
          applyCodeTextAttrs(el, true);
          if (placeholder) el.placeholder = placeholder;
          el.value = String(loc[prop] ?? "");
          el.disabled = Boolean(disabled);
          el.setAttribute("data-cfg-relocate-loc-" + prop.replace(/_/g, "-"), i + ":" + j);
          el.addEventListener("input", () => {
            const next = cloneRules();
            next[i].locators[j][prop] = el.value;
            if (prop === "url") onPreserveEdit(next);
            else onEdit(next);
          });
          cell.append(lbl, el);
          return cell;
        }

        function makeLocSelect(prop, labelKey, labelFallback, options, defVal, rerender) {
          const cell = makeEl("div", "rt-editor-cell");
          const id = "cfg-rel-" + i + "-loc-" + j + "-" + prop;
          const lbl = makeEl("label", "rt-editor-sublabel", t(labelKey, null, labelFallback));
          lbl.setAttribute("for", id);
          const sel = document.createElement("select");
          sel.className = "select-control";
          sel.id = id;
          sel.disabled = Boolean(disabled);
          sel.setAttribute("data-cfg-relocate-loc-" + prop.replace(/_/g, "-"), i + ":" + j);
          for (const optVal of options) {
            const opt = document.createElement("option");
            opt.value = optVal;
            opt.textContent = optVal;
            if (String(loc[prop] || defVal) === optVal) opt.selected = true;
            sel.appendChild(opt);
          }
          sel.addEventListener("change", () => {
            const next = cloneRules();
            next[i].locators[j][prop] = sel.value;
            if (prop === "method" && String(sel.value).toUpperCase() !== "POST") {
              next[i].locators[j].body_json_text = "";
            }
            if (rerender) onEditAndRender(next);
            else onEdit(next);
          });
          cell.append(lbl, sel);
          return cell;
        }

        function appendExtractTail() {
          locCard.appendChild(
            makeLocInput("extract_spec_text", i18nKey("cfg.ui.relocateExtractSpec"), "Extract Spec (JSON)", '{"extract":[{"path":"destination"}]}', true, 4)
          );
          const pmRows = Array.isArray(loc.path_maps) ? loc.path_maps.map((m) => ({ key: m.from || "", value: m.to || "" })) : [];
          locCard.appendChild(
            buildKVSection(
              t("cfg.ui.relocatePathMaps", null, "Virtual-to-Local Path Maps"),
              t("cfg.ui.relocateAddPathMap", null, "Add Path Map"),
              pmRows,
              t("cfg.ui.relocatePathMapFrom", null, "Virtual Prefix (e.g. /remote)"),
              t("cfg.ui.relocatePathMapTo", null, "Local Root (e.g. /data)"),
              "relocate-pm-" + i + "-" + j,
              (updated, rerender) => {
                const next = cloneRules();
                next[i].locators[j].path_maps = updated.map((u) => ({ from: u.key, to: u.value }));
                if (rerender) onEditAndRender(next);
                else onEdit(next);
              },
              false
            )
          );
          locCard.appendChild(makeLocInput("allowed_roots", i18nKey("cfg.ui.relocateAllowedRoots"), "Allowed Sandbox Roots (one per line)", "/data/media", true, 2));
          const stripLbl = makeEl("label", "checkbox-label rt-day-chip");
          const stripCb = document.createElement("input");
          stripCb.type = "checkbox";
          stripCb.checked = loc.strip_file_suffixes !== false;
          stripCb.disabled = Boolean(disabled);
          stripCb.setAttribute("data-cfg-relocate-loc-strip-suffixes", i + ":" + j);
          stripCb.addEventListener("change", () => {
            const next = cloneRules();
            next[i].locators[j].strip_file_suffixes = Boolean(stripCb.checked);
            onEdit(next);
          });
          stripLbl.append(stripCb, makeEl("span", "", t("cfg.ui.relocateStripFileSuffixes", null, "Strip File Suffixes")));
          locCard.appendChild(stripLbl);
        }

        if (locType === "path_rewrite") {
          const g1 = makeEl("div", "rt-editor-grid-3");
          g1.append(
            makeLocInput("from_prefix", i18nKey("cfg.ui.relocateFromPrefix"), "From Prefix", "/downloads/src", false),
            makeLocInput("to_prefix", i18nKey("cfg.ui.relocateToPrefix"), "To Prefix", "/data/dst", false),
            makeLocInput("match_regex", i18nKey("cfg.ui.relocateMatchRegex"), "Match Regex (optional)", "^/downloads/(.+)$", false)
          );
          locCard.appendChild(g1);
          locCard.appendChild(makeLocInput("replace", i18nKey("cfg.ui.relocateReplace"), "Replace Template (optional)", "/data/${1}", false));
          locCard.appendChild(makeLocInput("dirs", i18nKey("cfg.ui.relocateDirs"), "Candidate Directories (one per line, optional)", "/data/{{task.category}}", true, 2));
          locCard.appendChild(makeLocInput("allowed_roots", i18nKey("cfg.ui.relocateAllowedRoots"), "Allowed Sandbox Roots (one per line)", "/data/dst", true, 2));
        } else if (locType === "http_json") {
          const g1 = makeEl("div", "rt-editor-grid-3");
          g1.append(
            makeLocSelect("scope", i18nKey("cfg.ui.relocateHttpScope"), "HTTP Scope", V.RELOCATE_HTTP_SCOPES, "pass", false),
            makeLocSelect("method", i18nKey("cfg.ui.relocateHttpMethod"), "HTTP Method", V.RELOCATE_HTTP_METHODS, "GET", true),
            makeLocInput("timeout", i18nKey("cfg.ui.relocateHttpTimeout"), "HTTP Timeout Override (optional)", "15s", false)
          );
          locCard.appendChild(g1);
          locCard.appendChild(makeLocInput("url", i18nKey("cfg.ui.relocateHttpUrl"), "Endpoint URL", "https://api.example.local/v1/transfers", false));

          const g2 = makeEl("div", "rt-editor-grid-3");
          g2.append(
            makeLocInput("max_response_bytes", i18nKey("cfg.ui.relocateHttpMaxRespBytes"), "Max Response Bytes (optional)", "4194304", false),
            makeLocInput("max_requests_per_pass", i18nKey("cfg.ui.relocateHttpMaxReqs"), "Max Requests / Pass (optional)", "50", false)
          );
          const redirLbl = makeEl("label", "checkbox-label rt-day-chip");
          const redirCb = document.createElement("input");
          redirCb.type = "checkbox";
          redirCb.checked = Boolean(loc.allow_redirects);
          redirCb.disabled = Boolean(disabled);
          redirCb.setAttribute("data-cfg-relocate-loc-allow-redirects", i + ":" + j);
          redirCb.addEventListener("change", () => {
            const next = cloneRules();
            next[i].locators[j].allow_redirects = Boolean(redirCb.checked);
            onEdit(next);
          });
          redirLbl.append(redirCb, makeEl("span", "", t("cfg.ui.relocateHttpAllowRedirects", null, "Allow Redirects")));
          g2.appendChild(redirLbl);
          locCard.appendChild(g2);

          locCard.appendChild(
            buildKVSection(
              t("cfg.ui.relocateHeaderEnv", null, "Header Secret Env Vars"),
              t("cfg.ui.relocateAddHeaderEnv", null, "Add Header Env"),
              Array.isArray(loc.header_env) ? loc.header_env : [],
              t("cfg.ui.headerNamePlaceholder", null, "Header name"),
              t("cfg.ui.relocateEnvVarPlaceholder", null, "KAKERA_RELOCATE_SECRET_API"),
              "relocate-hdrenv-" + i + "-" + j,
              (updated, rerender) => {
                const next = cloneRules();
                next[i].locators[j].header_env = updated;
                if (rerender) onEditAndRender(next);
                else onEdit(next);
              },
              true
            )
          );
          const hdrSafetyNote = makeEl(
            "div",
            "cfg-inline-note",
            t("cfg.ui.relocateHeaderEnvSafetyNote", null, "Prefer Header Secret Env Vars (KAKERA_RELOCATE_SECRET_*) to keep tokens out of SQLite. Plaintext HTTP Headers are saved in SQLite and must be re-entered if you change the URL, rule ID, or locator order.")
          );
          hdrSafetyNote.setAttribute("data-cfg-relocate-header-env-note", "true");
          locCard.appendChild(hdrSafetyNote);

          const hdrHead = makeEl("div", "rt-editor-row-head");
          hdrHead.appendChild(makeEl("span", "rt-editor-sublabel", t("cfg.ui.relocateHeaders", null, "HTTP Headers")));
          const btnAddHdr = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.addHeader", null, "Add Header"));
          btnAddHdr.type = "button";
          btnAddHdr.disabled = Boolean(disabled);
          btnAddHdr.setAttribute("data-cfg-relocate-hdr-add", i + ":" + j);
          btnAddHdr.addEventListener("click", () => {
            const next = cloneRules();
            if (!Array.isArray(next[i].locators[j].headers)) next[i].locators[j].headers = [];
            next[i].locators[j].headers.push({ name: "", origName: "", origRedacted: false, value: "", valueMode: "plain" });
            onEditAndRender(next);
          });
          hdrHead.appendChild(btnAddHdr);
          locCard.appendChild(hdrHead);

          const hdrs = Array.isArray(loc.headers) ? loc.headers : [];
          if (hdrs.length > 0) {
            const hdrList = makeEl("div", "rt-headers-list");
            for (let hIdx = 0; hIdx < hdrs.length; hIdx++) {
              const hdr = hdrs[hIdx] || {};
              const canPreserveHdr = V.canPreserveRelocateHeaderRedacted(hdr.name, j, locType, row.id, rows, serverRules, loc.url);
              const hRow = makeEl("div", "rt-header-row");
              const nameIn = document.createElement("input");
              nameIn.type = "text";
              nameIn.id = "cfg-rel-" + i + "-loc-" + j + "-hdr-" + hIdx + "-name";
              applyCodeTextAttrs(nameIn, true);
              nameIn.placeholder = t("cfg.ui.headerNamePlaceholder", null, "Header name");
              nameIn.setAttribute("aria-label", t("cfg.ui.headerNamePlaceholder", null, "Header name"));
              nameIn.value = String(hdr.name ?? "");
              nameIn.disabled = Boolean(disabled);
              nameIn.setAttribute("data-cfg-relocate-hdr-name", i + ":" + j + ":" + hIdx);
              nameIn.addEventListener("input", () => {
                const next = cloneRules();
                next[i].locators[j].headers[hIdx].name = nameIn.value;
                onPreserveEdit(next);
              });
              hRow.appendChild(nameIn);

              const valWrap = makeEl("div", "rt-header-val");
              const valId = "cfg-rel-" + i + "-loc-" + j + "-hdr-" + hIdx;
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
                btnRep.setAttribute("data-cfg-relocate-hdr-replace", i + ":" + j + ":" + hIdx);
                btnRep.addEventListener("click", () => {
                  const next = cloneRules();
                  next[i].locators[j].headers[hIdx].valueMode = "replace";
                  next[i].locators[j].headers[hIdx].value = "";
                  onEditAndRender(next);
                });
                const btnClr = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.secretClear", null, "Clear"));
                btnClr.type = "button";
                btnClr.disabled = Boolean(disabled);
                btnClr.setAttribute("data-cfg-relocate-hdr-clear", i + ":" + j + ":" + hIdx);
                btnClr.addEventListener("click", () => {
                  const next = cloneRules();
                  next[i].locators[j].headers[hIdx].valueMode = "clear";
                  next[i].locators[j].headers[hIdx].value = "";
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
                btnKeep.setAttribute("data-cfg-relocate-hdr-keep", i + ":" + j + ":" + hIdx);
                btnKeep.addEventListener("click", () => {
                  const next = cloneRules();
                  next[i].locators[j].headers[hIdx].valueMode = "keep";
                  next[i].locators[j].headers[hIdx].value = "";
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
                valIn.setAttribute("data-cfg-relocate-hdr-value", i + ":" + j + ":" + hIdx);
                valIn.addEventListener("input", () => {
                  const next = cloneRules();
                  next[i].locators[j].headers[hIdx].value = valIn.value;
                  onEdit(next);
                });
                vRow.appendChild(valIn);
                if (hdr.origRedacted) {
                  const btnKeep = makeEl("button", "btn btn-ghost btn-xs", t("cfg.ui.secretKeep", null, "Keep existing"));
                  btnKeep.type = "button";
                  btnKeep.disabled = Boolean(disabled);
                  btnKeep.setAttribute("data-cfg-relocate-hdr-keep", i + ":" + j + ":" + hIdx);
                  btnKeep.addEventListener("click", () => {
                    const next = cloneRules();
                    next[i].locators[j].headers[hIdx].valueMode = "keep";
                    next[i].locators[j].headers[hIdx].value = "";
                    onEditAndRender(next);
                  });
                  vRow.appendChild(btnKeep);
                }
                valWrap.appendChild(vRow);
              }
              hRow.appendChild(valWrap);

              const btnRemHdr = makeEl("button", "btn btn-danger btn-xs", t("cfg.ui.remove", null, "Remove"));
              btnRemHdr.type = "button";
              btnRemHdr.disabled = Boolean(disabled);
              btnRemHdr.setAttribute("data-cfg-relocate-hdr-remove", i + ":" + j + ":" + hIdx);
              btnRemHdr.addEventListener("click", () => {
                const next = cloneRules();
                next[i].locators[j].headers.splice(hIdx, 1);
                onEditAndRender(next);
              });
              hRow.appendChild(btnRemHdr);
              hdrList.appendChild(hRow);
            }
            locCard.appendChild(hdrList);
          }
          locCard.appendChild(
            buildKVSection(
              t("cfg.ui.relocateQuery", null, "Query Parameters"),
              t("cfg.ui.relocateAddQuery", null, "Add Query"),
              Array.isArray(loc.query) ? loc.query : [],
              t("cfg.ui.relocateQueryKeyPlaceholder", null, "Parameter name"),
              t("cfg.ui.relocateQueryValPlaceholder", null, "Parameter value"),
              "relocate-qry-" + i + "-" + j,
              (updated, rerender) => {
                const next = cloneRules();
                next[i].locators[j].query = updated;
                if (rerender) onEditAndRender(next);
                else onEdit(next);
              },
              false
            )
          );
          locCard.appendChild(
            buildKVSection(
              t("cfg.ui.relocateQueryEnv", null, "Query Secret Env Vars"),
              t("cfg.ui.relocateAddQueryEnv", null, "Add Query Env"),
              Array.isArray(loc.query_env) ? loc.query_env : [],
              t("cfg.ui.relocateQueryKeyPlaceholder", null, "Parameter name"),
              t("cfg.ui.relocateEnvVarPlaceholder", null, "KAKERA_RELOCATE_SECRET_API"),
              "relocate-qryenv-" + i + "-" + j,
              (updated, rerender) => {
                const next = cloneRules();
                next[i].locators[j].query_env = updated;
                if (rerender) onEditAndRender(next);
                else onEdit(next);
              },
              true
            )
          );
          if (String(loc.method || "GET").toUpperCase() === "POST") {
            locCard.appendChild(makeLocInput("body_json_text", i18nKey("cfg.ui.relocateBodyJson"), "POST Body JSON (optional)", '{"hash":"{{task.info_hash}}"}', true, 3));
          }
          appendExtractTail();
        } else if (locType === "file_json") {
          const g1 = makeEl("div", "rt-editor-grid-3");
          g1.append(
            makeLocInput("path", i18nKey("cfg.ui.relocateFilePath"), "Manifest File Path", "/data/manifests/moves.jsonl", false),
            makeLocSelect("format", i18nKey("cfg.ui.relocateFileFormat"), "File Format", V.RELOCATE_FILE_FORMATS, "json", false),
            makeLocInput("max_lines", i18nKey("cfg.ui.relocateFileMaxLines"), "Max NDJSON Lines (optional)", "1000", false)
          );
          locCard.appendChild(g1);
          locCard.appendChild(makeLocInput("max_bytes", i18nKey("cfg.ui.relocateFileMaxBytes"), "Max File Bytes (optional)", "4194304", false));
          appendExtractTail();
        } else {
          locCard.appendChild(makeLocInput("roots", i18nKey("cfg.ui.relocateScanRoots"), "Scan Roots (one per line)", "/data/media", true, 2));
          const g1 = makeEl("div", "rt-editor-grid-3");
          g1.append(
            makeLocInput("max_depth", i18nKey("cfg.ui.relocateScanMaxDepth"), "Max Scan Depth (0-32)", "6", false),
            makeLocInput("ignore_dirs", i18nKey("cfg.ui.relocateScanIgnoreDirs"), "Ignore Directory Names (comma-separated)", "@eaDir, .git", false)
          );
          locCard.appendChild(g1);
        }

        card.appendChild(locCard);
      }

      wrap.appendChild(card);
    }

    const footer = makeEl("div", "rt-editor-footer");
    const btnAdd = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.addRelocateRule", null, "Add Relocate Rule"));
    btnAdd.type = "button";
    btnAdd.disabled = Boolean(disabled);
    btnAdd.setAttribute("data-cfg-relocate-rule-add", "");
    btnAdd.addEventListener("click", () => {
      const next = cloneRules();
      next.push(V.makeEmptyRelocateRule(next.length));
      onEditAndRender(next);
    });
    footer.appendChild(btnAdd);

    const presetRow = makeEl("div", "opt-presets");
    presetRow.setAttribute("data-cfg-relocate-presets", "true");
    presetRow.appendChild(makeEl("span", "opt-presets-label", t("cfg.ui.relocatePresetsLabel", null, "Insert preset (dry-run):")));
    for (const pd of [
      { id: "local_scan", key: i18nKey("cfg.ui.relocatePresetScan"), fallback: "Local Scan" },
      { id: "path_rewrite", key: i18nKey("cfg.ui.relocatePresetRewrite"), fallback: "Path Rewrite" },
      { id: "http_fallback_scan", key: i18nKey("cfg.ui.relocatePresetHttpFallback"), fallback: "HTTP + Scan Fallback" },
    ]) {
      const pBtn = makeEl("button", "opt-preset-btn", t(pd.key, null, pd.fallback));
      pBtn.type = "button";
      pBtn.disabled = Boolean(disabled);
      pBtn.setAttribute("data-cfg-relocate-preset", pd.id);
      pBtn.addEventListener("click", () => {
        const next = cloneRules();
        next.push(V.makeRelocatePresetRule(pd.id, next));
        onEditAndRender(next);
      });
      presetRow.appendChild(pBtn);
    }
    footer.appendChild(presetRow);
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
    "automation.relocate.rules": buildRelocateRulesWidget,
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
    resetTransientState,
  });
})();
