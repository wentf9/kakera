(() => {
  "use strict";

  const OP_PANELS = Object.freeze([
    Object.freeze({
      id: "automation",
      globalName: "kakeraAutomation",
      labelKey: "settings.navAutomation",
      label: "Watch, Relocate & RSS",
    }),
    Object.freeze({
      id: "taxonomy",
      globalName: "kakeraTaxonomyPanel",
      labelKey: "settings.navTaxonomy",
      label: "Categories & Tags",
    }),
    Object.freeze({
      id: "http-cookies",
      globalName: "kakeraCookies",
      labelKey: "settings.navCookies",
      label: "HTTP Cookies",
    }),
    Object.freeze({
      id: "bt-bans",
      globalName: "kakeraBtBans",
      labelKey: "settings.navBtBans",
      label: "BT Anti-Leech Bans",
    }),
  ]);
  const OP_PANEL_IDS = new Set(OP_PANELS.map((p) => p.id));

  let kakera = null;
  let rootEl = null;
  let isMounted = false;
  let isActive = false;
  let suppressRemoteChangeUntil = 0;

  let configPanel = null;
  const opModules = new Map();

  const localState = {
    activeSection: "cfg-download",
    remoteChanged: {
      active: false,
      keys: [],
    },
  };

  const refs = {};
  const navCache = {
    sig: "",
    itemsById: new Map(),
  };

  function getCurrentLocaleKey() {
    if (globalThis.kakeraI18n && typeof globalThis.kakeraI18n.getLocale === "function") {
      const loc = globalThis.kakeraI18n.getLocale();
      if (typeof loc === "string" && loc) return loc;
      if (loc && typeof loc.code === "string" && loc.code) return loc.code;
    }
    if (kakera && kakera.state && typeof kakera.state.locale === "string" && kakera.state.locale) {
      return kakera.state.locale;
    }
    return "en";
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

  function makeEl(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function suppressRemoteChange(ms) {
    const dur = Number(ms);
    if (!Number.isFinite(dur) || dur <= 0) {
      suppressRemoteChangeUntil = 0;
      return;
    }
    suppressRemoteChangeUntil = Math.max(suppressRemoteChangeUntil, Date.now() + dur);
  }

  function isConfigSection(id) {
    return Boolean(configPanel && typeof configPanel.isSectionId === "function" && configPanel.isSectionId(id));
  }

  function resolveSectionId(rawId) {
    const s = String(rawId || "").trim();
    if (!s) return "";
    if (OP_PANEL_IDS.has(s)) return s;
    if (isConfigSection(s)) return s;
    const prefixed = "cfg-" + s;
    if (isConfigSection(prefixed)) return prefixed;
    return "";
  }

  function initSubModules() {
    if (!configPanel && globalThis.kakeraConfigPanel && typeof globalThis.kakeraConfigPanel.create === "function") {
      configPanel = globalThis.kakeraConfigPanel.create({
        kakera,
        isActive: () => isActive,
        getActiveSection: () => localState.activeSection,
        requestRender: () => {
          if (isMounted && isActive) render();
        },
        requestChromeRender: () => {
          if (isMounted && isActive) renderChrome();
        },
        navigateSection,
        suppressRemoteChange,
        refreshBTBans: () => {
          const mod = opModules.get("bt-bans");
          if (mod && typeof mod.refresh === "function") mod.refresh(true);
        },
      });
    }

    for (const def of OP_PANELS) {
      if (opModules.has(def.id)) continue;
      const factory = globalThis[def.globalName];
      if (!factory || typeof factory.create !== "function") continue;
      const mod = factory.create({
        kakera,
        isActive: () => isActive && localState.activeSection === def.id,
        requestRender: () => {
          if (isMounted && isActive) render();
        },
        requestChromeRender: () => {
          if (isMounted && isActive) renderChrome();
        },
        navigateSection,
        stageRelocateRule: (wireRule) => {
          initSubModules();
          navigateSection("cfg-automation", { anchor: "relocate" });
          if (configPanel && typeof configPanel.stageRelocateRule === "function") {
            return configPanel.stageRelocateRule(wireRule);
          }
          return false;
        },
        openTaskDetail: (id) => {
          if (kakera && kakera.bus && typeof kakera.bus.emit === "function") {
            kakera.bus.emit("detail:open", { id });
          }
        },
        suppressRemoteChange,
      });
      opModules.set(def.id, mod);
    }
  }

  function ensureActiveSectionValid() {
    if (OP_PANEL_IDS.has(localState.activeSection)) return;
    if (isConfigSection(localState.activeSection)) return;
    const secs = configPanel && typeof configPanel.getSections === "function" ? configPanel.getSections() : [];
    localState.activeSection = secs.length > 0 ? secs[0].id : "cfg-download";
  }

  function activateCurrentSection() {
    ensureActiveSectionValid();
    const sec = localState.activeSection;
    if (isConfigSection(sec)) {
      if (configPanel && typeof configPanel.ensureLoaded === "function") {
        configPanel.ensureLoaded(false);
      }
      return;
    }
    const mod = opModules.get(sec);
    if (mod && typeof mod.onActivate === "function") {
      mod.onActivate();
    }
  }

  function deactivateSection(prevSec) {
    const mod = opModules.get(prevSec);
    if (mod && typeof mod.onDeactivate === "function") {
      mod.onDeactivate();
    }
  }

  function navigateSection(targetId, opts) {
    initSubModules();
    const resolved = resolveSectionId(targetId);
    if (!resolved) return false;
    const navOpts = opts && typeof opts === "object" ? opts : null;
    const prev = localState.activeSection;
    if (prev !== resolved) {
      deactivateSection(prev);
      localState.activeSection = resolved;
    }
    if (resolved === "automation" && navOpts) {
      const autoMod = opModules.get("automation");
      if (autoMod) {
        if (navOpts.tab && typeof autoMod.selectTab === "function") {
          autoMod.selectTab(navOpts.tab);
        }
        if (navOpts.tester && typeof autoMod.openRelocateTester === "function") {
          autoMod.openRelocateTester(navOpts.tester);
        }
      }
    }
    if (isActive) {
      activateCurrentSection();
      if (isMounted) render();
    }
    if (isConfigSection(resolved) && navOpts && navOpts.anchor && configPanel && typeof configPanel.scrollToSubgroup === "function") {
      configPanel.scrollToSubgroup(navOpts.anchor);
    }
    return true;
  }

  function buildShell() {
    navCache.sig = "";
    navCache.itemsById.clear();

    const shell = makeEl("div", "settings-shell");

    const header = makeEl("div", "settings-header");
    const headerText = makeEl("div", "settings-header-text");
    const title = makeEl("h2", "settings-title", t("settings.title", null, "Settings"));
    const subtitle = makeEl(
      "p",
      "settings-subtitle",
      t("settings.subtitle", null, "Manage runtime configuration, automation, categories, cookies, and BitTorrent protection.")
    );
    headerText.append(title, subtitle);
    const headerActions = makeEl("div", "settings-header-actions");
    const btnRefresh = makeEl("button", "btn btn-secondary btn-sm", t("cfg.ui.refresh", null, "Refresh"));
    btnRefresh.type = "button";
    btnRefresh.setAttribute("data-settings-refresh", "");
    btnRefresh.addEventListener("click", () => refreshCurrentSection());
    headerActions.appendChild(btnRefresh);
    header.append(headerText, headerActions);
    shell.appendChild(header);

    const remoteBanner = makeEl("div", "settings-remote-banner hidden");
    remoteBanner.setAttribute("role", "status");
    shell.appendChild(remoteBanner);

    const layout = makeEl("div", "settings-layout");
    const nav = makeEl("nav", "settings-nav");
    nav.setAttribute("aria-label", t("settings.navAria", null, "Settings sections"));
    const content = makeEl("div", "settings-content");
    const sectionHost = makeEl("div", "settings-section-host");
    const saveBarHost = makeEl("div", "settings-save-bar-host hidden");
    content.append(sectionHost, saveBarHost);
    layout.append(nav, content);
    shell.appendChild(layout);

    rootEl.replaceChildren(shell);
    refs.title = title;
    refs.subtitle = subtitle;
    refs.refreshBtn = btnRefresh;
    refs.remoteBanner = remoteBanner;
    refs.nav = nav;
    refs.sectionHost = sectionHost;
    refs.saveBarHost = saveBarHost;
  }

  function renderRemoteBanner() {
    if (!refs.remoteBanner) return;
    if (!localState.remoteChanged.active) {
      refs.remoteBanner.classList.add("hidden");
      refs.remoteBanner.replaceChildren();
      return;
    }

    const msgWrap = makeEl("div", "settings-remote-banner-msg");
    msgWrap.appendChild(
      makeEl(
        "strong",
        "",
        t("settings.remoteChangedTitle", null, "Configuration was updated by another client or reload.")
      )
    );
    if (localState.remoteChanged.keys.length > 0) {
      msgWrap.appendChild(
        makeEl("div", "settings-remote-banner-keys", localState.remoteChanged.keys.join(", "))
      );
    }

    const actions = makeEl("div", "settings-remote-banner-actions");
    const btnReload = makeEl("button", "btn btn-primary btn-xs", t("settings.remoteReload", null, "Reload"));
    btnReload.type = "button";
    btnReload.addEventListener("click", () => {
      localState.remoteChanged.active = false;
      localState.remoteChanged.keys = [];
      if (configPanel && typeof configPanel.ensureLoaded === "function") {
        configPanel.ensureLoaded(true);
      }
      renderRemoteBanner();
    });
    const btnDismiss = makeEl("button", "btn btn-ghost btn-xs", t("settings.remoteDismiss", null, "Dismiss"));
    btnDismiss.type = "button";
    btnDismiss.addEventListener("click", () => {
      localState.remoteChanged.active = false;
      localState.remoteChanged.keys = [];
      renderRemoteBanner();
    });
    actions.append(btnReload, btnDismiss);
    refs.remoteBanner.replaceChildren(msgWrap, actions);
    refs.remoteBanner.classList.remove("hidden");
  }

  function renderNav() {
    if (!refs.nav) return;
    ensureActiveSectionValid();

    const cfgSections = configPanel && typeof configPanel.getSections === "function" ? configPanel.getSections() : [];
    const localeKey = getCurrentLocaleKey();
    const navSig =
      localeKey +
      "|" +
      cfgSections.map((s) => s.id + ":" + s.title).join(",") +
      "|" +
      OP_PANELS.map((p) => p.id + ":" + t(p.labelKey, null, p.label)).join(",");

    if (navCache.sig !== navSig) {
      const prevScrollTop = typeof refs.nav.scrollTop === "number" ? refs.nav.scrollTop : null;
      refs.nav.setAttribute("aria-label", t("settings.navAria", null, "Settings sections"));
      navCache.itemsById.clear();

      // Group 1: Configuration (15 schema sections)
      const cfgGroup = makeEl("div", "settings-nav-group");
      cfgGroup.appendChild(makeEl("div", "settings-nav-heading", t("settings.groupConfig", null, "Configuration")));
      for (const sec of cfgSections) {
        const btn = makeEl("button", "settings-nav-item");
        btn.type = "button";
        btn.setAttribute("data-settings-section", sec.id);
        btn.setAttribute("data-settings-nav", sec.id);
        btn.appendChild(makeEl("span", "settings-nav-label", sec.title));
        btn.addEventListener("click", () => navigateSection(sec.id));
        cfgGroup.appendChild(btn);
        navCache.itemsById.set(sec.id, { btn, badgeEl: null, isConfig: true });
      }

      // Group 2: Operations (4 operational sub-panels)
      const opGroup = makeEl("div", "settings-nav-group");
      opGroup.appendChild(makeEl("div", "settings-nav-heading", t("settings.groupOperations", null, "Operations")));
      for (const def of OP_PANELS) {
        const btn = makeEl("button", "settings-nav-item");
        btn.type = "button";
        btn.setAttribute("data-settings-section", def.id);
        btn.setAttribute("data-settings-nav", def.id);
        btn.appendChild(makeEl("span", "settings-nav-label", t(def.labelKey, null, def.label)));
        btn.addEventListener("click", () => navigateSection(def.id));
        opGroup.appendChild(btn);
        navCache.itemsById.set(def.id, { btn, badgeEl: null, isConfig: false });
      }

      refs.nav.replaceChildren(cfgGroup, opGroup);
      navCache.sig = navSig;
      if (prevScrollTop !== null) {
        refs.nav.scrollTop = prevScrollTop;
      }
    }

    for (const [secId, item] of navCache.itemsById.entries()) {
      const active = localState.activeSection === secId;
      item.btn.classList.toggle("is-active", active);
      if (active) {
        item.btn.setAttribute("aria-current", "page");
      } else {
        item.btn.removeAttribute("aria-current");
      }
      if (item.isConfig) {
        const dirty =
          configPanel && typeof configPanel.getDirtyCount === "function" ? configPanel.getDirtyCount(secId) : 0;
        if (dirty > 0) {
          if (!item.badgeEl) {
            item.badgeEl = makeEl("span", "settings-nav-badge", String(dirty));
            item.btn.appendChild(item.badgeEl);
          } else if (item.badgeEl.textContent !== String(dirty)) {
            item.badgeEl.textContent = String(dirty);
          }
        } else if (item.badgeEl) {
          if (typeof item.btn.removeChild === "function") {
            item.btn.removeChild(item.badgeEl);
          } else if (typeof item.badgeEl.remove === "function") {
            item.badgeEl.remove();
          }
          item.badgeEl = null;
        }
      }
    }
  }

  function renderSaveBar() {
    if (!refs.saveBarHost) return;
    if (isConfigSection(localState.activeSection) && configPanel && typeof configPanel.renderSaveBar === "function") {
      const staging = document.createElement("div");
      configPanel.renderSaveBar(staging);
      const isHidden = staging.classList.contains("hidden");
      const nextChildren = Array.from(staging.children || []);
      if (isHidden || nextChildren.length === 0) {
        refs.saveBarHost.classList.add("hidden");
        refs.saveBarHost.replaceChildren();
      } else {
        refs.saveBarHost.replaceChildren(...nextChildren);
        refs.saveBarHost.classList.remove("hidden");
      }
    } else {
      refs.saveBarHost.classList.add("hidden");
      refs.saveBarHost.replaceChildren();
    }
  }

  function renderChrome() {
    renderRemoteBanner();
    renderNav();
    renderSaveBar();
  }

  function render() {
    if (!isMounted || !refs.sectionHost) return;
    initSubModules();
    ensureActiveSectionValid();

    if (refs.title) refs.title.textContent = t("settings.title", null, "Settings");
    if (refs.subtitle) {
      refs.subtitle.textContent = t(
        "settings.subtitle",
        null,
        "Manage runtime configuration, automation, categories, cookies, and BitTorrent protection."
      );
    }
    if (refs.refreshBtn) refs.refreshBtn.textContent = t("cfg.ui.refresh", null, "Refresh");

    renderChrome();

    const sec = localState.activeSection;
    let nextNode = null;
    if (isConfigSection(sec) && configPanel && typeof configPanel.renderSection === "function") {
      nextNode = configPanel.renderSection(sec);
    } else {
      const opMod = opModules.get(sec);
      if (opMod && typeof opMod.renderSection === "function") {
        nextNode = opMod.renderSection();
      } else {
        nextNode = makeEl("div", "settings-empty", t("settings.panelUnavailable", null, "This settings panel is not available."));
      }
    }

    if (nextNode) {
      refs.sectionHost.replaceChildren(nextNode);
    } else {
      refs.sectionHost.replaceChildren();
    }
  }

  function refreshCurrentSection() {
    ensureActiveSectionValid();
    const sec = localState.activeSection;
    if (isConfigSection(sec)) {
      if (configPanel && typeof configPanel.ensureLoaded === "function") {
        configPanel.ensureLoaded(true);
      }
      return;
    }
    const mod = opModules.get(sec);
    if (mod && typeof mod.refresh === "function") {
      mod.refresh(true);
    } else if (mod && typeof mod.onActivate === "function") {
      mod.onActivate(true);
    }
  }

  function mount(containerOrApi, ctx) {
    if (containerOrApi && containerOrApi.nodeType === 1) {
      rootEl = containerOrApi;
      kakera = ctx || globalThis.kakera;
    } else {
      kakera = containerOrApi || ctx || globalThis.kakera;
      rootEl = typeof document !== "undefined" ? document.getElementById("view-settings") : null;
    }
    if (!rootEl) return;
    initSubModules();
    buildShell();
    isMounted = true;

    if (kakera && kakera.bus && typeof kakera.bus.on === "function") {
      kakera.bus.on("settings:remote-changed", (payload) => {
        if (Date.now() < suppressRemoteChangeUntil) return;
        const keys = payload && Array.isArray(payload.keys) ? payload.keys.map(String) : [];
        localState.remoteChanged.active = true;
        localState.remoteChanged.keys = keys;
        if (isMounted && isActive) {
          renderRemoteBanner();
        }
      });

      kakera.bus.on("session:reset", (payload) => {
        localState.remoteChanged.active = false;
        localState.remoteChanged.keys = [];
        suppressRemoteChangeUntil = 0;
        if (configPanel && typeof configPanel.onSessionReset === "function") {
          configPanel.onSessionReset(payload);
        }
        for (const mod of opModules.values()) {
          if (mod && typeof mod.onSessionReset === "function") mod.onSessionReset(payload);
        }
        if (isMounted && isActive) render();
      });

      kakera.bus.on("auth:changed", (payload) => {
        if (configPanel && typeof configPanel.onAuthChanged === "function") {
          configPanel.onAuthChanged(payload);
        }
        for (const mod of opModules.values()) {
          if (mod && typeof mod.onAuthChanged === "function") mod.onAuthChanged(payload);
        }
        if (isMounted && isActive) render();
      });
    }

    if (isActive) {
      activateCurrentSection();
      render();
    }
  }

  function onActivate(sectionId) {
    initSubModules();
    isActive = true;
    if (sectionId) {
      const resolved = resolveSectionId(sectionId);
      if (resolved) localState.activeSection = resolved;
    }
    activateCurrentSection();
    if (isMounted) render();
  }

  function onDeactivate() {
    isActive = false;
    deactivateSection(localState.activeSection);
  }

  function onStateChange(_st, meta) {
    const kind = meta && typeof meta.kind === "string" ? meta.kind : "full";
    if (kind === "stats") return;

    initSubModules();
    if (configPanel && typeof configPanel.onStateChange === "function") {
      configPanel.onStateChange(_st, meta);
    }
    for (const mod of opModules.values()) {
      if (mod && typeof mod.onStateChange === "function") mod.onStateChange(_st, meta);
    }
    if (isMounted && isActive) {
      renderChrome();
    }
  }

  function onViewActivate(_view, param) {
    onActivate(param);
  }

  function onViewDeactivate() {
    onDeactivate();
  }

  function onLocaleChange() {
    if (isMounted && isActive) {
      render();
    }
  }

  const api = {
    mount,
    onActivate,
    onDeactivate,
    onViewActivate,
    onViewDeactivate,
    onStateChange,
    onLocaleChange,
    navigateSection,
    refreshCurrentSection,
    getActiveSection: () => localState.activeSection,
  };

  if (globalThis.kakera && typeof globalThis.kakera.register === "function") {
    globalThis.kakera.register("settings", api);
  }
  globalThis.kakeraSettings = api;
})();
